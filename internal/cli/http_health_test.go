// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestObserveHTTPWorkloadHealth(t *testing.T) {
	const apps = "/apis/apps/v1/namespaces/demo"
	const core = "/api/v1/namespaces/demo"
	const deployment = apps + "/deployments/web"
	const service = core + "/services/frontend"
	const slices = "/apis/discovery.k8s.io/v1/namespaces/demo/endpointslices?labelSelector=kubernetes.io%2Fservice-name%3Dfrontend"
	const pod = core + "/pods/web-pod"
	const replicaSet = apps + "/replicasets/web-rs"
	const endpoints = core + "/endpoints/frontend"
	const node = "/api/v1/nodes/worker"
	const proxy = core + "/services/http:frontend:web/proxy/index.html?format=text"
	indexDigest := digest.FromString("index")
	manifestDigest := digest.FromString("manifest")
	wantBody := digest.FromString("expected response bytes\n")
	probe := httpWorkloadHealth{
		Namespace: "demo", Deployment: "web", Container: "app",
		Image: "docker.io/example/web:v1@" + indexDigest.String(), Service: "frontend", Port: 80,
		Path: "/index.html?format=text", BodySHA256: wantBody.Encoded(),
		deploymentVersion: "17", serviceVersion: "19",
	}
	runtime := "docker-pullable://index.docker.io/example/web@" + manifestDigest.String()
	fixture := map[string]string{
		deployment: fmt.Sprintf(
			`{"metadata":{"name":"web","uid":"d","resourceVersion":"17","generation":2},
				"spec":{"replicas":1,"template":{"spec":{"containers":[{"name":"app","image":%q}]}}},
				"status":{"replicas":1,"readyReplicas":1,"updatedReplicas":1,"availableReplicas":1,"observedGeneration":2,
					"conditions":[{"type":"Available","status":"True"}]}}`, "example/web@"+indexDigest.String()),
		service: `{"metadata":{"name":"frontend","uid":"s","resourceVersion":"19"},"spec":{"selector":{"app":"web"},
			"ports":[{"name":"web","port":80,"protocol":"TCP","targetPort":8080}]}}`,
		slices: `{"items":[{"metadata":{"labels":{"kubernetes.io/service-name":"frontend"},
			"ownerReferences":[{"apiVersion":"v1","kind":"Service","name":"frontend","uid":"s","controller":true}]},
			"ports":[{"name":"web","port":8080,"protocol":"TCP"}],
			"endpoints":[{"addresses":["10.0.0.2"],"conditions":{"ready":true,"serving":true},
				"targetRef":{"kind":"Pod","namespace":"demo","name":"web-pod","uid":"p"}}]}]}`,
		pod: fmt.Sprintf(
			`{"metadata":{"name":"web-pod","uid":"p","labels":{"app":"web"},
				"ownerReferences":[{"apiVersion":"apps/v1","kind":"ReplicaSet","name":"web-rs","uid":"r","controller":true}]},
				"spec":{"nodeName":"worker","containers":[{"name":"app","image":%q,"ports":[{"containerPort":8080,"protocol":"TCP"}]}]},
				"status":{"phase":"Running","podIPs":[{"ip":"10.0.0.2"}],"conditions":[{"type":"Ready","status":"True"}],
					"containerStatuses":[{"name":"app","imageID":%q,"ready":true,
						"state":{"running":{"startedAt":"2026-12-13T12:00:00Z"}}}]}}`, probe.Image, runtime),
		replicaSet: `{"metadata":{"uid":"r","ownerReferences":[
			{"apiVersion":"apps/v1","kind":"Deployment","name":"web","uid":"d","controller":true}]}}`,
		node: `{"status":{"nodeInfo":{"architecture":"arm64","operatingSystem":"linux"}}}`,
		endpoints: `{"subsets":[{"addresses":[{"ip":"10.0.0.2","targetRef":{"kind":"Pod","namespace":"demo","name":"web-pod","uid":"p"}}],
			"ports":[{"name":"web","port":8080,"protocol":"TCP"}]}]}`,
	}
	tests := []struct {
		name, path, before, after string
		body                      digest.Digest
		wantError                 string
		useIndex                  bool
	}{
		{name: "verified child manifest and proxy body", useIndex: true, body: wantBody},
		{name: "index digest requires no registry read", path: pod, before: runtime, after: indexDigest.String(), body: wantBody},
		{name: "different repository", path: pod, before: runtime, after: "other.example/web@" + manifestDigest.String(), wantError: "unverified image ID"},
		{name: "different platform", path: node, before: "arm64", after: "amd64", useIndex: true, wantError: "not a verified linux/amd64 manifest"},
		{name: "different manifest", path: pod, before: runtime, after: digest.FromString("foreign manifest").String(), useIndex: true, wantError: "not a verified linux/arm64 manifest"},
		{name: "proxy routes to a different Pod", path: endpoints, before: `"uid":"p"`, after: `"uid":"foreign"`, useIndex: true, wantError: "proxy Endpoints include an unverified Pod or port"},
		{name: "proxy routes to a different port", path: endpoints, before: `"port":8080`, after: `"port":9090`, useIndex: true, wantError: "proxy Endpoints include an unverified Pod or port"},
		{name: "Deployment changed after origin inspection", path: deployment, before: `"resourceVersion":"17"`, after: `"resourceVersion":"18"`, wantError: "Deployment changed during verification"},
		{name: "Service changed after origin inspection", path: service, before: `"resourceVersion":"19"`, after: `"resourceVersion":"20"`, wantError: "Service changed during verification"},
		{name: "unexpected response body", useIndex: true, body: digest.FromString("wrong response bytes\n"), wantError: "response body digest was"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			get := func(_ context.Context, path string, into any) error {
				raw, ok := fixture[path]
				if !ok {
					t.Fatalf("unexpected resource read %s", path)
				}
				if tc.path == path {
					if !strings.Contains(raw, tc.before) {
						t.Fatalf("missing fixture text %q", tc.before)
					}
					raw = strings.Replace(raw, tc.before, tc.after, 1)
				}
				return json.Unmarshal([]byte(raw), into)
			}
			getIndex := func(_ context.Context, ref name.Digest) (*ocispec.Index, error) {
				if !tc.useIndex || ref.Name() != "index.docker.io/example/web@"+indexDigest.String() {
					t.Fatalf("unexpected index lookup %s", ref)
				}
				return &ocispec.Index{Manifests: []ocispec.Descriptor{{
					Digest: manifestDigest, MediaType: ocispec.MediaTypeImageManifest,
					Platform: &ocispec.Platform{OS: "linux", Architecture: "arm64"},
				}}}, nil
			}
			getBody := func(_ context.Context, path string) (digest.Digest, error) {
				if tc.body == "" || path != proxy {
					t.Fatalf("unexpected Service proxy request %q", path)
				}
				return tc.body, nil
			}
			err := observeHTTPWorkloadHealth(context.Background(), probe, get, getIndex, getBody)
			if tc.wantError == "" && err != nil {
				t.Fatal(err)
			}
			if tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("expected error containing %q, got %v", tc.wantError, err)
			}
		})
	}
}

func TestHTTPHealthProbeValidation(t *testing.T) {
	pinned := digest.FromString("an image").String()
	valid := httpWorkloadHealth{
		Namespace: "test", Deployment: "web", Container: "app", Image: "busybox:stable@" + pinned,
		Service: "frontend", Port: 80, Path: "/healthz", BodySHA256: digest.FromString("ready").String(),
	}
	if err := valid.validate(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"//remote.example/path", "http://remote.example/path", "/../pods", "/%2e%2e/pods", "/path#other"} {
		probe := valid
		probe.Path = path
		if probe.validate() == nil {
			t.Errorf("accepted invalid proxy path %q", path)
		}
	}
	if !samePinnedImage("docker.io/busybox@"+pinned, "index.docker.io/library/busybox:stable@"+pinned) ||
		!samePinnedImage("busybox@"+pinned, "docker.io/library/busybox@"+pinned) {
		t.Fatal("equivalent Docker Hub forms identified as different images")
	}
}

type healthRoundTripper func(*http.Request) (*http.Response, error)

func (f healthRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestReadHealthHTTPDigest(t *testing.T) {
	const body = "expected response bytes\n"
	for _, status := range []int{http.StatusOK, http.StatusFound, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			client := &http.Client{Transport: healthRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.RequestURI() != "/api/v1/namespaces/demo/services/http:frontend:web/proxy/" {
					t.Fatalf("unexpected proxy request %s %s", req.Method, req.URL)
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			got, err := readHealthHTTPDigest(context.Background(), client, "https://cluster.example/api/v1/namespaces/demo/services/http:frontend:web/proxy/")
			if status != http.StatusOK {
				if err == nil {
					t.Fatalf("accepted HTTP %d", status)
				}
				return
			}
			if err != nil || got != digest.FromString(body) {
				t.Fatalf("body digest = %s, error = %v", got, err)
			}
		})
	}
}
