// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package installer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/confighub/sdk/core/cubapi"
	goclientnew "github.com/confighub/sdk/core/openapi/goclient-new"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/uuid"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/confighub/installer/internal/hubclient"
)

// DeploymentImagePatch describes an image-only change to a package-owned
// Deployment Unit. It can be applied by the Installer that planned it.
type DeploymentImagePatch struct {
	Space, Unit, Namespace     string
	SpaceID, UnitID            string
	CurrentImage, DesiredImage string
	HeadRevisionNum            int64

	client                           *cubapi.Client
	unit                             goclientnew.Unit
	etag                             string
	updated                          string
	namespace, packageName, workload string
}

// Changed reports whether the plan would change the Unit's image.
func (p *DeploymentImagePatch) Changed() bool { return p.updated != "" }

// PlanDeploymentImagePatch previews a digest-pinned image change to one named
// container in an existing Deployment Unit owned by the named package. The
// current image must exactly match baseline or desired. Planning does not
// update Unit data, and an already-matching desired image is a no-op.
func (i *Installer) PlanDeploymentImagePatch(ctx context.Context, space, namespace, packageName, workload, container, baseline, desired string) (*DeploymentImagePatch, error) {
	return i.planDeploymentImagePatch(ctx, space, namespace, packageName, workload, container, desired, baseline)
}

// VerifyDeploymentImage reads the current package-owned Deployment Unit and
// requires its image to already match the requested digest. It cannot preview
// or apply an update.
func (i *Installer) VerifyDeploymentImage(ctx context.Context, space, namespace, packageName, workload, container, desired string) (*DeploymentImagePatch, error) {
	return i.planDeploymentImagePatch(ctx, space, namespace, packageName, workload, container, desired)
}

func (i *Installer) planDeploymentImagePatch(ctx context.Context, space, namespace, packageName, workload, container, desired string, baselines ...string) (*DeploymentImagePatch, error) {
	if strings.TrimSpace(space) == "" || strings.TrimSpace(packageName) == "" {
		return nil, errors.New("the Deployment image patch requires a Space and package name")
	}
	if len(validation.IsDNS1123Label(namespace)) != 0 {
		return nil, fmt.Errorf("invalid Deployment namespace %q", namespace)
	}
	if len(validation.IsDNS1123Subdomain(workload)) != 0 {
		return nil, fmt.Errorf("invalid Deployment name %q", workload)
	}
	if len(validation.IsDNS1123Label(container)) != 0 {
		return nil, fmt.Errorf("invalid container name %q", container)
	}
	for _, baseline := range baselines {
		if _, err := name.ParseReference(baseline); err != nil {
			return nil, fmt.Errorf("invalid baseline image %q: %w", baseline, err)
		}
	}
	if _, err := name.NewDigest(desired); err != nil {
		return nil, fmt.Errorf("the desired image must be pinned by digest: %w", err)
	}

	c, err := i.verifiedClient(ctx)
	if err != nil {
		return nil, err
	}
	selected, err := hubclient.ExistingSpace(ctx, c, space)
	if err != nil {
		return nil, err
	}
	if selected == nil {
		return nil, fmt.Errorf("Space %s does not exist", space)
	}

	if selected.SpaceID == uuid.Nil || selected.Slug == "" {
		return nil, fmt.Errorf("Space %s has incomplete identity", space)
	}
	unit, err := findDeploymentUnit(ctx, c, selected.SpaceID, namespace, packageName, workload)
	if err != nil {
		return nil, err
	}

	res, err := c.API.DownloadUnitDataWithResponse(ctx, unit.SpaceID, unit.UnitID)
	if err != nil {
		return nil, fmt.Errorf("read Unit %s/%s: %w", space, unit.Slug, err)
	}
	if res.StatusCode() != http.StatusOK {
		return nil, fmt.Errorf("read Unit %s/%s: %w", space, unit.Slug, cubapi.InterpretErrorGeneric(nil, res))
	}

	current, updated, err := patchDeploymentImage(string(res.Body), namespace, workload, container, desired, baselines...)
	if err != nil {
		return nil, fmt.Errorf("Unit %s/%s: %w", space, unit.Slug, err)
	}
	plan := &DeploymentImagePatch{
		Space: selected.Slug, Unit: unit.Slug, Namespace: namespace,
		SpaceID: unit.SpaceID.String(), UnitID: unit.UnitID.String(),
		CurrentImage: current, DesiredImage: desired, HeadRevisionNum: unit.HeadRevisionNum,
		client: c, unit: *unit, updated: updated, namespace: namespace, packageName: packageName, workload: workload,
	}
	wantETag := fmt.Sprintf("%x", sha256.Sum256(res.Body))
	if (len(baselines) == 0 || unit.DataHash != "") && unit.DataHash != wantETag {
		return nil, fmt.Errorf("Unit %s/%s changed during inspection; plan again", space, unit.Slug)
	}
	if len(baselines) == 0 || !plan.Changed() {
		return plan, nil
	}
	etag := res.HTTPResponse.Header.Get("ETag")
	if etag != wantETag && etag != `"`+wantETag+`"` {
		return nil, fmt.Errorf("Unit %s/%s did not return an ETag matching its configuration", space, unit.Slug)
	}
	plan.etag = etag
	if err := plan.write(ctx, true); err != nil {
		return nil, fmt.Errorf("preview Unit %s/%s: %w", space, unit.Slug, err)
	}
	return plan, nil
}

// ApplyDeploymentImagePatch applies a previewed change to Unit data using
// the ETag from that preview. It creates no Release.
func (i *Installer) ApplyDeploymentImagePatch(ctx context.Context, plan *DeploymentImagePatch) error {
	if plan == nil || plan.client == nil || plan.client != i.opts.ConfigHub {
		return errors.New("the Deployment image patch requires a plan from this Installer")
	}
	if !plan.Changed() {
		return nil
	}
	unit, err := findDeploymentUnit(ctx, plan.client, plan.unit.SpaceID, plan.namespace, plan.packageName, plan.workload)
	if err != nil {
		return err
	}
	if unit.UnitID != plan.unit.UnitID || unit.HeadRevisionNum != plan.unit.HeadRevisionNum ||
		!reflect.DeepEqual(unit.ChangeSetID, plan.unit.ChangeSetID) {
		return errors.New("the Deployment Unit or its ChangeSet changed after preview; plan again")
	}
	if err := plan.write(ctx, false); err != nil {
		return fmt.Errorf("update Unit %s/%s: %w", plan.Space, plan.Unit, err)
	}
	return nil
}

func findDeploymentUnit(ctx context.Context, c *cubapi.Client, spaceID goclientnew.UUID, namespace, packageName, workload string) (*goclientnew.Unit, error) {
	// ConfigHub records resource identity on current uploads. Older uploads
	// recorded the deterministic manifest path used by the installer.
	resource := "apps/Deployment/" + namespace + "/" + workload
	file := "file/manifests/deployment-" + namespace + "-" + strings.ReplaceAll(workload, ".", "-")
	where := cubapi.Where{}.SpaceID(spaceID).Eq("Labels.UploadSource", packageName)
	units, err := cubapi.ListUnits(ctx, c, where, cubapi.ListOpts{IncludeHidden: "*"})
	if err != nil {
		return nil, fmt.Errorf("find Deployment Unit %s/%s: %w", namespace, workload, err)
	}
	var matches []*goclientnew.Unit
	for _, entry := range units {
		if entry == nil || entry.Unit == nil {
			return nil, errors.New("ConfigHub returned a Unit with missing metadata while finding the Deployment")
		}
		u := entry.Unit
		if u.SpaceID != spaceID || u.Labels["UploadSource"] != packageName {
			continue
		}
		annotation := u.Annotations["UploadResource"]
		if annotation == resource || annotation == file+".yaml" {
			matches = append(matches, u)
			continue
		}
		// The renderer appends a four-character hash on filename collisions.
		// Refuse to choose when one of those files could be the same Deployment.
		if suffix, ok := strings.CutPrefix(annotation, file+"-"); ok && len(suffix) == len("0000.yaml") && strings.HasSuffix(suffix, ".yaml") {
			hash := strings.TrimSuffix(suffix, ".yaml")
			if _, err := hex.DecodeString(hash); err == nil {
				return nil, fmt.Errorf("ambiguous Deployment manifest %q in the selected Space", annotation)
			}
		}
	}
	if len(matches) != 1 {
		return nil, fmt.Errorf("expected one Deployment Unit for %s/%s owned by %s in the selected Space, found %d", namespace, workload, packageName, len(matches))
	}
	unit := matches[0]
	if unit.UnitID == uuid.Nil || unit.Slug == "" || unit.HiddenReason != "" {
		return nil, errors.New("the Deployment Unit is hidden or has incomplete identity")
	}
	return unit, nil
}

func (p *DeploymentImagePatch) write(ctx context.Context, dryRun bool) error {
	include := "ConfigData"
	description := "Update Deployment image to the requested digest"
	params := &goclientnew.UploadUnitDataParams{
		ChangeSetId:           p.unit.ChangeSetID,
		DryRun:                &dryRun,
		IfMatch:               &p.etag,
		Include:               &include,
		LastChangeDescription: &description,
	}
	res, err := p.client.API.UploadUnitDataWithBodyWithResponse(ctx, p.unit.SpaceID, p.unit.UnitID, params,
		"application/octet-stream", strings.NewReader(p.updated))
	if cubapi.IsAPIError(err, res) {
		return cubapi.InterpretErrorGeneric(err, res)
	}
	result := res.JSON200
	if result == nil || result.Unit == nil || result.Unit.UnitID != p.unit.UnitID || result.Unit.SpaceID != p.unit.SpaceID ||
		result.Error != nil || (result.Conflicts != nil && len(*result.Conflicts) != 0) {
		return errors.New("ConfigHub did not report a successful image-only change for the selected Unit")
	}
	// ConfigHub may reformat YAML. Compare the complete document as data.
	var want, got map[string]any
	if err := yaml.Unmarshal([]byte(p.updated), &want); err != nil {
		return err
	}
	decoder := yaml.NewDecoder(strings.NewReader(result.ConfigData))
	if err := decoder.Decode(&got); err != nil {
		return fmt.Errorf("read the resulting configuration: %w", err)
	}
	if !reflect.DeepEqual(got, want) || decoder.Decode(new(yaml.Node)) != io.EOF {
		return errors.New("ConfigHub returned configuration different from the image-only change")
	}
	return nil
}

func patchDeploymentImage(data, namespace, workload, containerName, desired string, baselines ...string) (current, updated string, err error) {
	decoder := yaml.NewDecoder(strings.NewReader(data))
	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil {
		return "", "", fmt.Errorf("read the Deployment: %w", err)
	}
	if len(doc.Content) != 1 || decoder.Decode(new(yaml.Node)) != io.EOF {
		return "", "", errors.New("the Deployment Unit must contain exactly one YAML object")
	}
	obj := doc.Content[0]
	var fields map[string]any
	if err := obj.Decode(&fields); err != nil {
		return "", "", fmt.Errorf("validate the Deployment: %w", err)
	}
	if scalarValue(yamlField(obj, "apiVersion")) != "apps/v1" ||
		scalarValue(yamlField(obj, "kind")) != "Deployment" ||
		scalarValue(yamlField(obj, "metadata", "name")) != workload ||
		scalarValue(yamlField(obj, "metadata", "namespace")) != namespace {
		return "", "", fmt.Errorf("the Unit does not contain Deployment %s/%s", namespace, workload)
	}
	containers := yamlField(obj, "spec", "template", "spec", "containers")
	if containers == nil || containers.Kind != yaml.SequenceNode || containers.Anchor != "" {
		return "", "", errors.New("expected an explicit Deployment container list")
	}
	var image *yaml.Node
	for _, container := range containers.Content {
		if container.Kind != yaml.MappingNode || container.Anchor != "" {
			return "", "", errors.New("expected explicit container mappings")
		}
		name := scalarValue(yamlField(container, "name"))
		if name == "" {
			return "", "", errors.New("expected an explicit name for each container")
		}
		if name != containerName {
			continue
		}
		if image != nil {
			return "", "", fmt.Errorf("the Unit contains more than one container named %q", containerName)
		}
		image = yamlField(container, "image")
		if scalarValue(image) == "" {
			return "", "", fmt.Errorf("expected an explicit image for container %q", containerName)
		}
	}

	current = scalarValue(image)
	if current == desired {
		return current, "", nil
	}
	if !slices.Contains(baselines, current) {
		return "", "", fmt.Errorf("container %q has image %q; expected one of %q or the desired image %q", containerName, current, baselines, desired)
	}
	updated, err = replaceImageScalar(data, image, desired)
	if err != nil {
		return "", "", err
	}
	// Check that the byte-preserving replacement decodes to exactly the
	// original document with the selected image node changed.
	image.Value = desired
	var expected map[string]any
	if err := obj.Decode(&expected); err != nil {
		return "", "", fmt.Errorf("validate the expected Deployment: %w", err)
	}
	var patched map[string]any
	decoder = yaml.NewDecoder(strings.NewReader(updated))
	if err := decoder.Decode(&patched); err != nil {
		return "", "", fmt.Errorf("validate the updated Deployment: %w", err)
	}
	if !reflect.DeepEqual(patched, expected) || decoder.Decode(new(yaml.Node)) != io.EOF {
		return "", "", errors.New("the local patch changed more than the selected image")
	}
	return current, updated, nil
}

func yamlField(node *yaml.Node, path ...string) *yaml.Node {
	for _, field := range path {
		if node == nil || node.Kind != yaml.MappingNode || node.Anchor != "" {
			return nil
		}
		var child *yaml.Node
		for k := 0; k < len(node.Content); k += 2 {
			key := node.Content[k]
			if scalarValue(key) == "" {
				return nil
			}
			if key.Value == field {
				child = node.Content[k+1]
			}
		}
		node = child
	}
	return node
}

func scalarValue(node *yaml.Node) string {
	if node == nil || node.Kind != yaml.ScalarNode || node.Tag != "!!str" || node.Anchor != "" {
		return ""
	}
	return node.Value
}

// replaceImageScalar changes the validated scalar in place so the submitted
// configuration retains every other byte, including comments and formatting.
func replaceImageScalar(data string, image *yaml.Node, desired string) (string, error) {
	lines := strings.Split(data, "\n")
	if image.Line > 0 && image.Line <= len(lines) && image.Column > 0 {
		line := []rune(lines[image.Line-1])
		col := image.Column - 1
		if col < len(line) {
			before, after := string(line[:col]), string(line[col:])
			for _, quote := range []string{"", "'", `"`} {
				if tail, ok := strings.CutPrefix(after, quote+image.Value+quote); ok {
					lines[image.Line-1] = before + quote + desired + quote + tail
					return strings.Join(lines, "\n"), nil
				}
			}
		}
	}
	return "", errors.New("expected a single-line literal container image")
}
