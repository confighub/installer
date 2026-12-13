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
