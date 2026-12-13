// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestObserveMetricsHealth(t *testing.T) {
	const apps = "/apis/apps/v1/namespaces/monitoring"
	const core = "/api/v1/namespaces/monitoring"
	const deploy = apps + "/deployments/metrics-server"
	const api = "/apis/apiregistration.k8s.io/v1/apiservices/v1beta1.metrics.k8s.io"
	const svc = core + "/services/monitor"
	const endpoints = "/apis/discovery.k8s.io/v1/namespaces/monitoring/endpointslices?labelSelector=kubernetes.io%2Fservice-name%3Dmonitor"
	const pod = core + "/pods/monitor-pod"
	const rs = apps + "/replicasets/monitor-rs"
	const node = "/api/v1/nodes/test-node"
	const metrics = "/apis/metrics.k8s.io/v1beta1/nodes/test-node"
	const started = "2026-12-13T12:00:00Z"
	const sampled = "2026-12-13T12:00:20Z"
	now, err := time.Parse(time.RFC3339, "2026-12-13T12:00:30Z")
	if err != nil {
		t.Fatal(err)
	}

	fixture := map[string]string{
		deploy: fmt.Sprintf(`{
			"metadata":{"name":"metrics-server","uid":"deploy-uid","generation":2},
			"spec":{"replicas":1,"template":{"spec":{"containers":[{"name":"metrics-server","image":%q}]}}},
			"status":{"replicas":1,"readyReplicas":1,"updatedReplicas":1,"availableReplicas":1,
				"observedGeneration":2,"conditions":[{"type":"Available","status":"True"}]}
		}`, metricsPatch),
		api: `{
			"spec":{"service":{"name":"monitor","namespace":"monitoring"}},
			"status":{"conditions":[{"type":"Available","status":"True"}]}
		}`,
		svc: `{
			"metadata":{"name":"monitor","uid":"svc-uid"},
			"spec":{"selector":{"app":"metrics"},"ports":[{"name":"https","port":443,"protocol":"TCP","targetPort":"https"}]}
		}`,
		endpoints: `{"items":[{
			"metadata":{"labels":{"kubernetes.io/service-name":"monitor"},"ownerReferences":[
				{"apiVersion":"v1","kind":"Service","name":"monitor","uid":"svc-uid","controller":true}]},
			"ports":[{"name":"https","port":10250,"protocol":"TCP"}],
			"endpoints":[{"addresses":["10.0.0.2"],"conditions":{"ready":true,"serving":true,"terminating":false},
				"targetRef":{"kind":"Pod","namespace":"monitoring","name":"monitor-pod","uid":"pod-uid"}}]
		}]}`,
		pod: fmt.Sprintf(`{
			"metadata":{"name":"monitor-pod","uid":"pod-uid","labels":{"app":"metrics"},"ownerReferences":[
				{"apiVersion":"apps/v1","kind":"ReplicaSet","name":"monitor-rs","uid":"rs-uid","controller":true}]},
			"spec":{"nodeName":"test-node","containers":[{"name":"metrics-server","image":%q,
				"ports":[{"name":"https","containerPort":10250,"protocol":"TCP"}]}]},
			"status":{"phase":"Running","podIPs":[{"ip":"10.0.0.2"}],"conditions":[{"type":"Ready","status":"True"}],
				"containerStatuses":[{"name":"metrics-server","imageID":%q,"ready":true,
					"state":{"running":{"startedAt":%q}}}]}
		}`, metricsPatch, metricsPatch, started),
		rs: `{"metadata":{"uid":"rs-uid","ownerReferences":[
			{"apiVersion":"apps/v1","kind":"Deployment","name":"metrics-server","uid":"deploy-uid","controller":true}]}}`,
		node:    `{"status":{"nodeInfo":{"architecture":"arm64","operatingSystem":"linux"}}}`,
		metrics: fmt.Sprintf(`{"timestamp":%q,"usage":{"cpu":"3m","memory":"12Mi"}}`, sampled),
	}
	tests := []struct {
		name, path, before, after, wantError string
	}{
		{name: "healthy"},
		{"old desired image", deploy, metricsPatch, metricsImage + ":v0.8.0", "does not specify"},
		{"stale deployment generation", deploy, `"observedGeneration":2`, `"observedGeneration":1`, "current, available"},
		{"deployment has old replicas", deploy, `"readyReplicas":1`, `"readyReplicas":2`, "current, available"},
		{"unavailable APIService", api, `"status":"True"`, `"status":"False"`, "not available"},
		{"APIService points to another namespace", api, `"namespace":"monitoring"`, `"namespace":"other"`, "backing Service"},
		{"wrong Service port", svc, `"port":443`, `"port":8443`, "backend port"},
		{"unready endpoints", endpoints, `"ready":true`, `"ready":false`, "no ready Pod backend"},
		{"wrong EndpointSlice owner", endpoints, `"uid":"svc-uid"`, `"uid":"foreign-svc"`, "unverified ready endpoint"},
		{"endpoint points at wrong container port", endpoints, `"port":10250`, `"port":8443`, "port does not match"},
		{"ready but terminating endpoint", endpoints, `"terminating":false`, `"terminating":true`, "unverified ready endpoint"},
		{"extra ready backend", endpoints, `"endpoints":[`, `"endpoints":[{"addresses":["10.0.0.3"],"conditions":{"ready":true},
			"targetRef":{"kind":"Pod","namespace":"monitoring","name":"foreign-pod","uid":"foreign-uid"}},`, "single verified Pod"},
		{"pod replaced after endpoint update", pod, `"uid":"pod-uid"`, `"uid":"new-pod-uid"`, "ready ReplicaSet member"},
		{"endpoint IP not present on the target Pod", pod, "10.0.0.2", "10.0.0.3", "does not belong"},
		{"pod has different selector labels", pod, `"app":"metrics"`, `"app":"other"`, "Service selector"},
		{"replica set controlled by another deployment", rs, "deploy-uid", "different-deploy-uid", "not controlled"},
		{"runtime shows a tag", pod, `"imageID":"` + metricsPatch, `"imageID":"` + metricsImage + ":v0.8.1", "unverified Metrics Server image"},
		{"container not ready yet", pod, `"ready":true`, `"ready":false`, "known start time"},
		{"metrics older than a minute", metrics, sampled, "2026-12-13T11:59:29Z", "recent CPU and memory"},
		{"metrics precede pod startup", metrics, sampled, "2026-12-13T11:59:59Z", "recent CPU and memory"},
		{"metrics timestamp is in the future", metrics, sampled, "2026-12-13T12:00:31Z", "recent CPU and memory"},
		{"node metrics read fails", metrics, "", "", "forbidden"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			get := func(_ context.Context, path string, into any) error {
				body, ok := fixture[path]
				if !ok {
					t.Fatalf("unexpected resource read %s", path)
				}
				if path == tc.path {
					if tc.before == "" {
						return errors.New("forbidden")
					}
					if !strings.Contains(body, tc.before) {
						t.Fatalf("fixture for %s does not contain %s", path, tc.before)
					}
					body = strings.Replace(body, tc.before, tc.after, 1)
				}
				return json.Unmarshal([]byte(body), into)
			}
			err := observeMetricsHealth(context.Background(), "monitoring", get, func() time.Time { return now })
			if tc.wantError == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("expected error containing %q, got %v", tc.wantError, err)
			}
		})
	}
}

func TestMetricsRuntimeImageMatches(t *testing.T) {
	const arm = "sha256:9ece07f21cfaf3c2398bd4e0de1f127cfad23ec40d29ceffd8323b4f34744eb8"
	const amd = "sha256:6231fb0a1ffab76c92ab880f51a0d11b290f688373647bcedff85af025dfd8a9"
	tests := []struct {
		image, os, arch string
		want            bool
	}{
		{"containerd://" + metricsPatch, "linux", "arm64", true},
		{"docker-pullable://" + metricsImage + "@" + amd, "linux", "amd64", true},
		{arm, "linux", "arm64", true},
		{arm, "linux", "amd64", false},
		{amd, "windows", "amd64", false},
		{amd, "", "", false},
		{amd + "0", "linux", "amd64", false},
		{"registry.example.org/metrics-server@" + amd, "linux", "amd64", false},
		{metricsImage + ":v0.8.1", "linux", "arm64", false},
	}
	for _, tc := range tests {
		if got := metricsRuntimeImageMatches(tc.image, tc.os, tc.arch); got != tc.want {
			t.Errorf("metricsRuntimeImageMatches(%q, %q, %q) = %v, want %v", tc.image, tc.os, tc.arch, got, tc.want)
		}
	}
}
