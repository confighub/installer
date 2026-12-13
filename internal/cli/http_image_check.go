// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/labels"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/confighub/installer/pkg/api"
	"github.com/confighub/installer/pkg/installer"
)

// The operator supplies the outcome. The installed Service identifies the
// workload, and the package record identifies the expected release and namespace.
type httpCheckOptions struct {
	service, path, body string
	port                int32
}

func (o *httpCheckOptions) register(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringVar(&o.service, "http-service", "", "Service serving the page to check before and after an image update")
	f.Int32Var(&o.port, "http-port", 80, "HTTP Service port")
	f.StringVar(&o.path, "http-path", "/", "HTTP page path")
	f.StringVar(&o.body, "expect-body-sha256", "", "expected SHA-256 of the HTTP response body")
}
func (o httpCheckOptions) requested(cmd *cobra.Command) bool {
	for _, f := range []string{"http-service", "http-port", "http-path", "expect-body-sha256"} {
		if cmd.Flags().Changed(f) {
			return true
		}
	}
	return false
}

func assessImageRequest(ctx context.Context, inst *cliInstaller, space, kubeContext, namespace, ref string, images []string, httpCheck httpCheckOptions) (installAssessment, *installer.DeploymentImagePatch, error) {
	if httpCheck.service == "" && httpCheck.body == "" && httpCheck.path == "/" && httpCheck.port == 80 && (ref == "metrics-server" && len(images) == 0 || metricsPatchRequested(ref, images)) {
		r, p := checkMetricsInstall(ctx, inst, space, kubeContext, namespace)
		return r, p, nil
	}
	pkg, version, ok := strings.Cut(ref, ":")
	if !ok || len(validation.IsDNS1123Subdomain(pkg)) > 0 || version == "" || strings.ContainsAny(version, "/:@ ") {
		return installAssessment{}, nil, fmt.Errorf("select the installed package by name:version")
	}
	if len(images) != 1 {
		return installAssessment{}, nil, fmt.Errorf("specify one --set-image repository=repository@sha256:digest")
	}
	repository, desired, ok := strings.Cut(images[0], "=")
	repo, err := name.NewRepository(repository)
	digest, derr := name.NewDigest(desired)
	if !ok || err != nil || derr != nil || repo.Name() != digest.Context().Name() {
		return installAssessment{}, nil, fmt.Errorf("select a digest-pinned image from the same repository")
	}
	checksum, err := hex.DecodeString(strings.TrimPrefix(httpCheck.body, "sha256:"))
	if len(validation.IsDNS1035Label(httpCheck.service)) > 0 || err != nil || len(checksum) != 32 || httpCheck.port <= 0 || httpCheck.port > 65535 || !strings.HasPrefix(httpCheck.path, "/") {
		return installAssessment{}, nil, fmt.Errorf("select an HTTP Service, port, page path, and expected SHA-256")
	}
	r := installAssessment{Context: kubeContext, Space: space, Namespace: namespace, Decision: "inspect", Found: "Target not yet verified.", Update: "Unknown."}
	rec, err := inst.FindRecord(ctx, space, pkg)
	if err != nil {
		r.Record = "Could not verify the installer record."
		r.Next = err.Error()
		return r, nil, nil
	}
	r.Record = rec.Package() + " " + rec.Version()
	if rec.Package() != pkg || rec.Version() != version || !simpleImagePreset(rec.Record) {
		r.Next = "Check the installed version, preset and setup prerequisites before taking an image-only path."
		return r, nil, nil
	}
	recorded := rec.Record.Inputs.Namespace
	if len(validation.IsDNS1123Label(recorded)) != 0 || namespace != "" && namespace != recorded {
		r.Next = "Resolve the namespace against the installation record."
		return r, nil, nil
	}
	r.Namespace = recorded
	get := targetReader(kubeContext)
	var svc observedService
	present, err := get(ctx, recorded, "service", httpCheck.service, &svc)
	if err != nil || !present || len(svc.Spec.Selector) == 0 {
		r.Next = "Check read access and the selected Service and its selector."
		return r, nil, nil
	}
	var deps struct{ Items []observedDeployment }
	if _, err = get(ctx, recorded, "deployments", "", &deps); err != nil {
		r.Next = err.Error()
		return r, nil, nil
	}
	dep, container, baseline, err := servingDeployment(svc, deps.Items, repo)
	if err != nil {
		r.Next = err.Error()
		return r, nil, nil
	}
	r.Found = fmt.Sprintf("Deployment %s/%s configures %s for container %s.", recorded, dep.Metadata.Name, baseline, container)
	if !inspectDeliveryOrigin(&r, dep.Metadata) {
		return r, nil, nil
	}
	var serviceOrigin releaseOrigin
	if json.Unmarshal([]byte(svc.Metadata.Annotations["confighub.com/origin"]), &serviceOrigin) != nil || serviceOrigin.SpaceID == "" || serviceOrigin.SpaceID != r.origin.SpaceID {
		r.Next = "Verify that the Service and Deployment came from the same released Space."
		return r, nil, nil
	}
	_, err = name.NewDigest(baseline)
	if err != nil {
		r.Next = "Pin the running baseline image by digest before using this check."
		return r, nil, nil
	}
	probe := httpWorkloadHealth{Namespace: recorded, Deployment: dep.Metadata.Name, Container: container, Image: baseline, Service: httpCheck.service, Path: httpCheck.path, Port: httpCheck.port, BodySHA256: httpCheck.body}
	health := func() error { return verifyHTTPWorkloadHealth(ctx, kubeContext, probe) }
	if baseline == desired {
		r.Decision = "verify-running-version"
		r.Update = "The requested image is configured."
	} else {
		r.Decision = "preview-candidate"
		r.Update = "An image-only update is a candidate for an in-place rollout."
	}
	r, plan := decideImagePatch(r, func() (*installer.DeploymentImagePatch, error) {
		return inst.PlanDeploymentImagePatch(ctx, space, recorded, pkg, dep.Metadata.Name, container, baseline, desired)
	}, health, "The requested image is serving the expected HTTP page.")
	if plan != nil {
		if err := health(); err != nil {
			r.Decision = "inspect"
			r.Update = "The installed workload did not pass its baseline HTTP check."
			r.Next = err.Error()
			return r, nil, nil
		}
	}
	return r, plan, nil
}

func simpleImagePreset(rec *api.Record) bool {
	if rec.Selection == nil || rec.Inputs == nil || len(rec.Selection.Components) > 0 {
		return false
	}
	s := rec.Package.Spec
	// This first reusable path qualifies simple packages. A package with setup
	// dependencies or executable hooks needs an explicit review of those steps.
	if len(s.ExternalRequires)+len(s.Dependencies)+len(s.ExternalManifests)+len(s.Phases)+len(s.Transformers)+len(s.Validators) > 0 || s.Collector != nil {
		return false
	}
	for _, b := range s.Bases {
		if b.Default && b.Name == rec.Selection.Base && len(b.ExternalRequires) == 0 {
			return true
		}
	}
	return false
}

func servingDeployment(svc observedService, deps []observedDeployment, repository name.Repository) (*observedDeployment, string, string, error) {
	var match *observedDeployment
	selector := labels.SelectorFromSet(svc.Spec.Selector)
	if selector.Empty() {
		return nil, "", "", fmt.Errorf("the Service has no selector")
	}
	for i := range deps {
		if !selector.Matches(labels.Set(deps[i].Spec.Template.Metadata.Labels)) {
			continue
		}
		if match != nil {
			return nil, "", "", fmt.Errorf("the Service selects multiple Deployments")
		}
		match = &deps[i]
	}
	if match == nil {
		return nil, "", "", fmt.Errorf("no Deployment matches the Service selector")
	}
	var container, image string
	for _, c := range match.Spec.Template.Spec.Containers {
		current, err := name.ParseReference(c.Image)
		if err == nil && current.Context().Name() == repository.Name() {
			if container != "" {
				return nil, "", "", fmt.Errorf("multiple containers use the requested repository")
			}
			container, image = c.Name, c.Image
		}
	}
	if container == "" {
		return nil, "", "", fmt.Errorf("no serving container uses the requested repository")
	}
	return match, container, image, nil
}
