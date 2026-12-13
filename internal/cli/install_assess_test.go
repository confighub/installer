// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/confighub/installer/pkg/api"
	"github.com/confighub/installer/pkg/installer"
)

func TestMetricsInstallAssessment(t *testing.T) {
	record := &installer.InstalledRecord{Record: &api.Record{Package: api.RecordPackage{Name: metricsPackage, InstallerMetadata: api.InstallerMetadata{Version: "3.13.0"}}, Selection: &api.SelectionSpec{Base: "default"}, Inputs: &api.InputsSpec{Namespace: "observability"}}}
	for _, tc := range []struct {
		name, image, owner string
		record             *installer.InstalledRecord
		want               string
	}{
		{"old image", metricsImage + ":v0.8.0", "", record, "candidate for an in-place rollout"},
		{"digest already configured", metricsPatch, "", record, "already configured"},
		{"missing record", metricsPatch, "", nil, "Identify the installation record"},
		{"other executable", "another/image:v0.8.0", "", record, "Review the installed image"},
		{"flux", metricsImage + ":v0.8.0", "flux", nil, "Tracking metadata names Flux"},
		{"argo", metricsImage + ":v0.8.0", "argo", record, "Tracking metadata names Argo CD"},
		{"helm", metricsImage + ":v0.8.0", "helm", record, "Tracking metadata names Helm"},
		{"conflicting namespace", metricsPatch, "", record, "namespace mismatch"},
		{"missing service", metricsPatch, "", record, "missing API registration"},
		{"wrong selector", metricsPatch, "", record, "backend the registered Service"},
		{"missing deployment", metricsPatch, "", record, "expected Deployment was not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := installAssessment{Update: "Unknown."}
			if tc.name == "conflicting namespace" {
				r.Namespace = "elsewhere"
			}
			reader := func(_ context.Context, ns, kind, name string, dst any) (bool, error) {
				switch kind {
				case "apiservice":
					if ns != "" || name != "v1beta1.metrics.k8s.io" {
						t.Fatal(ns, name)
					}
					return true, json.Unmarshal([]byte(`{"spec":{"service":{"name":"custom-service","namespace":"observability"}}}`), dst)
				case "service":
					if ns != "observability" || name != "custom-service" {
						t.Fatal(ns, name)
					}
					if tc.name == "missing service" {
						return false, nil
					}
					dst.(*observedService).Spec.Selector = map[string]string{"app": "metrics"}
				case "deployment":
					if ns != "observability" || name != "metrics-server" {
						t.Fatal(ns, name)
					}
					if tc.name == "missing deployment" {
						return false, nil
					}
					dep := dst.(*observedDeployment)
					dep.Spec.Template.Metadata.Labels = map[string]string{"app": "metrics"}
					if tc.name == "wrong selector" {
						dep.Spec.Template.Metadata.Labels = nil
					}
					dep.Spec.Template.Spec.Containers = []struct{ Name, Image string }{{"metrics-server", tc.image}}
					switch tc.owner {
					case "flux":
						dep.Metadata.Labels = map[string]string{"kustomize.toolkit.fluxcd.io/name": "fleet"}
					case "argo":
						dep.Metadata.Annotations = map[string]string{"argocd.argoproj.io/tracking-id": "app"}
					case "helm":
						dep.Metadata.Annotations = map[string]string{"meta.helm.sh/release-name": "metrics"}
					}
				default:
					t.Fatal(kind)
				}
				return true, nil
			}
			if err := assessMetrics(t.Context(), &r, tc.record, reader); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(r.Found+r.Update+r.Next, tc.want) {
				t.Fatalf("got %+v; want %q", r, tc.want)
			}
		})
	}
}

func TestCheckCommandCannotInstall(t *testing.T) {
	newEnv(t)
	dir := t.TempDir()
	stub := filepath.Join(dir, "kubectl")
	script := "#!/bin/sh\ncase \" $* \" in *' get '*' --ignore-not-found '*) exit 0;; *) exit 91;; esac\n"
	if err := os.WriteFile(stub, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	args := []string{"check", "metrics-server", "--space", "uninstalled", "--kube-context", "trial", "--json"}
	check := func(expected string) {
		t.Helper()
		r := mustRun(t, args...)
		var a installAssessment
		if err := json.Unmarshal([]byte(r.stdout), &a); err != nil {
			t.Fatal(err, r.stdout)
		}
		if a.Decision != "inspect" || !strings.Contains(a.Update, expected) || !strings.Contains(a.Record, "No matching record") {
			t.Fatalf("%+v", a)
		}
	}
	check("Unknown.")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	check("inspection was incomplete")
	for _, req := range hub.Requests() {
		if req.Method != "GET" {
			t.Fatalf("unexpected request: %+v", req)
		}
	}
	mustFail(t, "check", "other", "--space", "demo", "--kube-context", "trial")
	mustFail(t, "check", "metrics-server", "--space", "demo")
}

func TestAssessReadFailure(t *testing.T) {
	sentinel := errors.New("unavailable")
	err := assessMetrics(t.Context(), &installAssessment{}, nil, func(context.Context, string, string, string, any) (bool, error) { return false, sentinel })
	if !errors.Is(err, sentinel) {
		t.Fatalf("got %v", err)
	}
}

func TestAutomaticMetricsCheckStopsBeforeSetup(t *testing.T) {
	newEnv(t)
	dir := t.TempDir()
	stub := filepath.Join(dir, "kubectl")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, image := range []string{metricsPatch, metricsImage + ":v0.8.1"} {
		args := []string{"install", metricsPatchPackage, "--space", "test", "--set-image", metricsImage + "=" + image}
		if r := mustFail(t, args...); !strings.Contains(r.stderr, "select the existing installation") {
			t.Fatal(r)
		}
		args = append(args, "--kube-context", "test")
		if r := mustFail(t, args...); !strings.Contains(r.stdout, "Found on test") || !strings.Contains(r.stderr, "has not completed") {
			t.Fatal(r)
		}
		if r := mustFail(t, append(args, "--input", "other=true")...); !strings.Contains(r.stderr, "cannot also apply") {
			t.Fatal(r)
		}
	}
	for _, request := range hub.Requests() {
		if request.Method != "GET" {
			t.Fatalf("unexpected mutation: %+v", request)
		}
	}
}
