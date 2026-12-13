// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package installer

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"

	"github.com/confighub/sdk/core/cubapi"
	goclientnew "github.com/confighub/sdk/core/openapi/goclient-new"
	"github.com/google/uuid"
	"gopkg.in/yaml.v3"

	"github.com/confighub/installer/internal/hubclient"
)

const (
	metricsServerPackage = "metrics-server-metrics-server"
	metricsServerImage   = "registry.k8s.io/metrics-server/metrics-server"
	metricsServerSHA080  = metricsServerImage + "@sha256:89258156d0e9af60403eafd44da9676fd66f600c7934d468ccc17e42b199aee2"
	metricsServerSHA081  = metricsServerImage + "@sha256:b2d2efaf5ac3b366ed0f839d2412a2c4279d4fc2a2a733f12c52133faed36c41"
)

// MetricsServerImagePatch describes an image-only change to a package-owned
// Deployment Unit. It can be applied by the Installer that planned it.
type MetricsServerImagePatch struct {
	Space, Unit, Namespace     string
	SpaceID, UnitID            string
	CurrentImage, DesiredImage string
	HeadRevisionNum            int64

	client    *cubapi.Client
	unit      goclientnew.Unit
	etag      string
	updated   string
	namespace string
}

// Changed reports whether the plan would change the Unit's image.
func (p *MetricsServerImagePatch) Changed() bool { return p.updated != "" }

// PlanMetricsServerImagePatch previews the pinned v0.8.1 image update for the
// Metrics Server Deployment owned by the Metrics Server package in space. It
// writes nothing and succeeds without a change when the Unit already has that
// digest. The caller verifies that this is the installation it intends to edit.
func (i *Installer) PlanMetricsServerImagePatch(ctx context.Context, space, namespace string) (*MetricsServerImagePatch, error) {
	if strings.TrimSpace(space) == "" || strings.TrimSpace(namespace) == "" {
		return nil, errors.New("the Metrics Server image patch requires a Space and Deployment namespace")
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

	unit, err := findMetricsServerUnit(ctx, c, selected.SpaceID, namespace)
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

	current, updated, err := patchMetricsServerImage(string(res.Body), namespace)
	if err != nil {
		return nil, fmt.Errorf("Unit %s/%s: %w", space, unit.Slug, err)
	}
	plan := &MetricsServerImagePatch{
		Space: selected.Slug, Unit: unit.Slug, Namespace: namespace,
		SpaceID: unit.SpaceID.String(), UnitID: unit.UnitID.String(),
		CurrentImage: current, DesiredImage: metricsServerSHA081, HeadRevisionNum: unit.HeadRevisionNum,
		client: c, unit: *unit, updated: updated, namespace: namespace,
	}
	wantETag := fmt.Sprintf("%x", sha256.Sum256(res.Body))
	if unit.DataHash != "" && unit.DataHash != wantETag {
		return nil, fmt.Errorf("Unit %s/%s changed during inspection; plan again", space, unit.Slug)
	}
	if !plan.Changed() {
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

// ApplyMetricsServerImagePatch applies a previewed change to Unit data using
// the ETag from that preview. It creates no Release.
func (i *Installer) ApplyMetricsServerImagePatch(ctx context.Context, plan *MetricsServerImagePatch) error {
	if plan == nil || plan.client == nil || plan.client != i.opts.ConfigHub {
		return errors.New("the Metrics Server image patch requires a plan from this Installer")
	}
	if !plan.Changed() {
		return nil
	}
	unit, err := findMetricsServerUnit(ctx, plan.client, plan.unit.SpaceID, plan.namespace)
	if err != nil {
		return err
	}
	if unit.UnitID != plan.unit.UnitID || unit.HeadRevisionNum != plan.unit.HeadRevisionNum ||
		!reflect.DeepEqual(unit.ChangeSetID, plan.unit.ChangeSetID) {
		return errors.New("the Metrics Server Unit or its ChangeSet changed after preview; plan again")
	}
	if err := plan.write(ctx, false); err != nil {
		return fmt.Errorf("update Unit %s/%s: %w", plan.Space, plan.Unit, err)
	}
	return nil
}

func findMetricsServerUnit(ctx context.Context, c *cubapi.Client, spaceID goclientnew.UUID, namespace string) (*goclientnew.Unit, error) {
	// ConfigHub records resource identity on current uploads. Older uploads
	// recorded the deterministic manifest path used by the installer.
	resource := "apps/Deployment/" + namespace + "/metrics-server"
	file := "file/manifests/deployment-" + namespace + "-metrics-server"
	where := cubapi.Where{}.SpaceID(spaceID).Eq("Labels.UploadSource", metricsServerPackage)
	units, err := cubapi.ListUnits(ctx, c, where, cubapi.ListOpts{IncludeHidden: "*"})
	if err != nil {
		return nil, fmt.Errorf("find Metrics Server Deployment Unit: %w", err)
	}
	var matches []*goclientnew.Unit
	for _, entry := range units {
		if entry == nil || entry.Unit == nil {
			return nil, errors.New("ConfigHub returned a Unit with missing metadata while finding Metrics Server")
		}
		u := entry.Unit
		if u.SpaceID != spaceID || u.Labels["UploadSource"] != metricsServerPackage {
			continue
		}
		switch annotation := u.Annotations["UploadResource"]; {
		case annotation == resource || annotation == file+".yaml":
			matches = append(matches, u)
		case strings.HasPrefix(annotation, file+"-") && strings.HasSuffix(annotation, ".yaml"):
			// A suffixed manifest can be a second resource with the same identity.
			return nil, fmt.Errorf("ambiguous Metrics Server Deployment manifest %q in the selected Space", annotation)
		}
	}
	if len(matches) != 1 {
		return nil, fmt.Errorf("expected one Deployment Unit for %s/metrics-server owned by %s in the selected Space, found %d", namespace, metricsServerPackage, len(matches))
	}
	unit := matches[0]
	if unit.UnitID == uuid.Nil || unit.Slug == "" || unit.HiddenReason != "" {
		return nil, errors.New("the Metrics Server Deployment Unit is hidden or has incomplete identity")
	}
	return unit, nil
}

func (p *MetricsServerImagePatch) write(ctx context.Context, dryRun bool) error {
	include := "ConfigData"
	description := "Update Metrics Server image to the v0.8.1 digest"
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
	if result.Unit == nil || result.Unit.UnitID != p.unit.UnitID || result.Unit.SpaceID != p.unit.SpaceID ||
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

func patchMetricsServerImage(data, namespace string) (current, updated string, err error) {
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
		scalarValue(yamlField(obj, "metadata", "name")) != "metrics-server" ||
		scalarValue(yamlField(obj, "metadata", "namespace")) != namespace {
		return "", "", fmt.Errorf("the Unit does not contain Deployment %s/metrics-server", namespace)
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
		if name != "metrics-server" {
			continue
		}
		if image != nil {
			return "", "", errors.New("the Unit contains more than one metrics-server container")
		}
		image = yamlField(container, "image")
		if scalarValue(image) == "" {
			return "", "", errors.New("expected an explicit metrics-server container image")
		}
	}

	switch current := scalarValue(image); current {
	case metricsServerSHA081:
		return current, "", nil
	case metricsServerImage + ":v0.8.0", metricsServerSHA080:
		updated, err := replaceImageScalar(data, image)
		return current, updated, err
	default:
		return "", "", fmt.Errorf("expected the Metrics Server v0.8.0 baseline or the pinned v0.8.1 digest, found %q", current)
	}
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
func replaceImageScalar(data string, image *yaml.Node) (string, error) {
	lines := strings.Split(data, "\n")
	if image.Line > 0 && image.Line <= len(lines) && image.Column > 0 {
		line := []rune(lines[image.Line-1])
		col := image.Column - 1
		if col < len(line) {
			before, after := string(line[:col]), string(line[col:])
			for _, quote := range []string{"", "'", `"`} {
				if tail, ok := strings.CutPrefix(after, quote+image.Value+quote); ok {
					lines[image.Line-1] = before + quote + metricsServerSHA081 + quote + tail
					return strings.Join(lines, "\n"), nil
				}
			}
		}
	}
	return "", errors.New("expected a single-line literal metrics-server image")
}
