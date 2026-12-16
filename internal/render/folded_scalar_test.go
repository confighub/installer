// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package render_test

import (
	"context"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	ipkg "github.com/confighub/installer/internal/pkg"
	"github.com/confighub/installer/internal/render"
	"github.com/confighub/installer/internal/wizard"
)

// A folded block scalar with a more-indented line keeps its value through
// rendering. go.yaml.in/yaml/v3 before the fork that go.mod replaces it with
// wrote such a value back with a blank line before the more-indented line,
// which changes the string.
func TestFoldedScalarWithAMoreIndentedLineKeepsItsValue(t *testing.T) {
	const want = "(!has(object.spec.containers) || object.spec.containers.all(c,\n" +
		"  !has(c.securityContext))) &&\ntrue"

	pkgDir := t.TempDir()
	writeFile(t, filepath.Join(pkgDir, "installer.yaml"), `apiVersion: installer.confighub.com/v1alpha1
kind: Package
metadata:
  name: folded
installerMetadata:
  version: 0.0.1
spec:
  bases:
    - name: default
      path: bases/default
      default: true
`)
	writeFile(t, filepath.Join(pkgDir, "bases/default/kustomization.yaml"), `apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - configmap.yaml
`)
	writeFile(t, filepath.Join(pkgDir, "bases/default/configmap.yaml"), `apiVersion: v1
kind: ConfigMap
metadata:
  name: folded
data:
  expression: >-
    (!has(object.spec.containers) || object.spec.containers.all(c,
      !has(c.securityContext))) &&
    true
`)

	loaded, err := ipkg.Load(pkgDir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	outDir := filepath.Join(t.TempDir(), "out")
	wres, err := wizard.Run(context.Background(), loaded.Package, wizard.RawAnswers{Namespace: "demo"}, loaded.Root, outDir)
	if err != nil {
		t.Fatalf("wizard.Run: %v", err)
	}
	result, err := render.Render(context.Background(), render.Options{
		Loaded:    loaded,
		Selection: wres.Selection,
		Inputs:    wres.Inputs,
	}, outDir)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}

	for _, f := range result.Manifests {
		if f.Kind != "ConfigMap" {
			continue
		}
		var cm struct {
			Data map[string]string `yaml:"data"`
		}
		if err := yaml.Unmarshal(f.Body, &cm); err != nil {
			t.Fatalf("parse %s: %v", f.Filename, err)
		}
		if got := cm.Data["expression"]; got != want {
			t.Errorf("expression changed in rendering:\ngot  %q\nwant %q\n%s", got, want, f.Body)
		}
		return
	}
	t.Fatalf("no ConfigMap rendered, got %v", filenames(result.Manifests))
}
