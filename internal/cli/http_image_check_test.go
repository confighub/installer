// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package cli

import (
	"testing"

	"github.com/confighub/installer/pkg/api"
	"github.com/google/go-containerregistry/pkg/name"
)

func TestServingDeploymentRequiresUniqueWorkloadAndContainer(t *testing.T) {
	var svc observedService
	svc.Spec.Selector = map[string]string{"tier": "web"}
	var dep observedDeployment
	dep.Metadata.Name = "frontend"
	dep.Spec.Template.Metadata.Labels = map[string]string{"tier": "web", "env": "dev"}
	dep.Spec.Template.Spec.Containers = []struct{ Name, Image string }{{"http", "registry.example.org/web/server:1"}}
	repo, err := name.NewRepository("registry.example.org/web/server")
	if err != nil {
		t.Fatal(err)
	}
	found, container, _, err := servingDeployment(svc, []observedDeployment{dep}, repo)
	if err != nil || found.Metadata.Name != "frontend" || container != "http" {
		t.Fatal(found, container, err)
	}
	if _, _, _, err := servingDeployment(svc, []observedDeployment{dep, dep}, repo); err == nil {
		t.Fatal("accepted overlapping Deployments")
	}
	dep.Spec.Template.Spec.Containers = append(dep.Spec.Template.Spec.Containers, struct{ Name, Image string }{"worker", "registry.example.org/web/server:2"})
	if _, _, _, err := servingDeployment(svc, []observedDeployment{dep}, repo); err == nil {
		t.Fatal("accepted two matching containers")
	}
}

func TestSimpleImagePresetHonorsPrerequisites(t *testing.T) {
	rec := api.Record{Selection: &api.SelectionSpec{Base: "default"}, Inputs: &api.InputsSpec{Namespace: "web"}}
	rec.Package.Spec.Bases = []api.Base{{Name: "default", Default: true}}
	if !simpleImagePreset(&rec) {
		t.Fatal("expected a simple default preset")
	}
	rec.Package.Spec.Bases[0].ExternalRequires = []api.ExternalRequire{{Name: "certificate"}}
	if simpleImagePreset(&rec) {
		t.Fatal("accepted an unchecked prerequisite")
	}
}

func TestSameHTTPDeliveryOwner(t *testing.T) {
	const namespace = "web"
	for _, tc := range []struct {
		name   string
		mutate func(deploy, service *objectMeta)
		want   bool
	}{
		{"same Flux source", func(_, _ *objectMeta) {}, true},
		{"different Flux sources", func(_, svc *objectMeta) {
			svc.Labels["kustomize.toolkit.fluxcd.io/name"] = "other"
		}, false},
		{"incomplete Flux identity", func(dep, _ *objectMeta) {
			delete(dep.Labels, "kustomize.toolkit.fluxcd.io/namespace")
		}, false},
		{"two Flux sources", func(dep, _ *objectMeta) {
			dep.Labels["helm.toolkit.fluxcd.io/name"] = "release"
			dep.Labels["helm.toolkit.fluxcd.io/namespace"] = namespace
		}, false},
		{"Flux and Helm", func(dep, _ *objectMeta) {
			dep.Annotations["meta.helm.sh/release-name"] = "release"
		}, false},
		{"Flux and Argo", func(dep, _ *objectMeta) {
			dep.Annotations["argocd.argoproj.io/tracking-id"] = "app:apps/Deployment:web/frontend"
		}, false},
		{"same Argo Application", func(dep, svc *objectMeta) {
			dep.Labels, svc.Labels = nil, nil
			dep.Annotations["argocd.argoproj.io/tracking-id"] = "app:apps/Deployment:web/frontend"
			svc.Annotations["argocd.argoproj.io/tracking-id"] = "app:/Service:web/frontend"
		}, true},
		{"copied Argo tracking", func(dep, svc *objectMeta) {
			dep.Labels, svc.Labels = nil, nil
			dep.Annotations["argocd.argoproj.io/tracking-id"] = "app:apps/Deployment:web/frontend"
			svc.Annotations["argocd.argoproj.io/tracking-id"] = "app:apps/Deployment:web/frontend"
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := func() objectMeta {
				return objectMeta{
					Name: "frontend", Namespace: namespace, Annotations: map[string]string{},
					Labels: map[string]string{
						"kustomize.toolkit.fluxcd.io/name":      "source",
						"kustomize.toolkit.fluxcd.io/namespace": "flux-system",
					},
				}
			}
			deploy, service := meta(), meta()
			tc.mutate(&deploy, &service)
			if got := sameHTTPDeliveryOwner(deploy, service, namespace); got != tc.want {
				t.Fatalf("same owner = %t, want %t", got, tc.want)
			}
		})
	}
}
