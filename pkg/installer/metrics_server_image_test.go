// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package installer

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/confighub/sdk/core/cubapi"
	goclientnew "github.com/confighub/sdk/core/openapi/goclient-new"
	"github.com/google/uuid"
)

func metricsDeploymentData(image string) string {
	return `apiVersion: apps/v1
kind: Deployment
metadata:
  name: metrics-server
  namespace: observability
  annotations:
    previous-image: ` + metricsServerSHA080 + `
spec:
  replicas: 2
  template:
    spec:
      containers:
      - name: sidecar
        image: ` + metricsServerSHA080 + `
      - {name: metrics-server, image: '` + image + `', args: ['--secure-port=10250']} # équipe
`
}

func TestPatchMetricsServerImage(t *testing.T) {
	base := metricsDeploymentData(metricsServerSHA080)
	current, updated, err := patchDeploymentImage(base, "observability", "metrics-server", "metrics-server", metricsServerSHA081, metricsServerSHA080)
	want := metricsDeploymentData(metricsServerSHA081)
	if err != nil || current != metricsServerSHA080 || updated != want {
		t.Fatalf("patch = %q, %q, %v; want %q, %q", current, updated, err, metricsServerSHA080, want)
	}

	for name, data := range map[string]string{
		"custom image":         metricsDeploymentData("example.com/metrics-server:v0.8.0"),
		"wrong namespace":      strings.Replace(base, "observability", "default", 1),
		"multiple resources":   base + "---\n" + base,
		"ambiguous containers": base + "      - {name: metrics-server, image: '" + metricsServerSHA080 + "'}\n",
		"ambiguous YAML keys":  base + "  replicas: 3\n",
		"shared scalar":        strings.Replace(base, "image: '"+metricsServerSHA080+"'", "image: &shared '"+metricsServerSHA080+"'", 1),
		"aliased container name": strings.Replace(base, "replicas: 2", "replicas: 2\n  ignored: &ms metrics-server", 1) +
			"      - {name: *ms, image: '" + metricsServerSHA080 + "'}\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := patchDeploymentImage(data, "observability", "metrics-server", "metrics-server", metricsServerSHA081, metricsServerSHA080); err == nil {
				t.Fatal("patch accepted unsupported Deployment data")
			}
		})
	}
}

func TestDeploymentImagePatchConfigHub(t *testing.T) {
	for _, tc := range []struct {
		name, wantError                                                 string
		alreadyPatched, noETag, duplicate, previewDrift, concurrentEdit bool
		useMetrics, legacyPath, collision, unpinned, changedChangeSet   bool
		verifyOnly, noDataHash                                          bool
	}{
		{name: "preview and apply"},
		{name: "Metrics compatibility with tag", useMetrics: true},
		{name: "legacy manifest", legacyPath: true},
		{name: "ambiguous legacy manifest", collision: true, wantError: "ambiguous Deployment"},
		{name: "unpinned target", unpinned: true, wantError: "pinned by digest"},
		{name: "moved Unit ChangeSet", changedChangeSet: true, wantError: "ChangeSet changed after preview"},
		{name: "already pinned", alreadyPatched: true},
		{name: "verify current image without a preview", verifyOnly: true, alreadyPatched: true},
		{name: "refuse different current image without a preview", verifyOnly: true, wantError: "expected one of"},
		{name: "refuse unverified head content", verifyOnly: true, alreadyPatched: true, noDataHash: true, wantError: "changed during inspection"},
		{name: "missing ETag", noETag: true, wantError: "ETag"},
		{name: "duplicate Unit", duplicate: true, wantError: "found 2"},
		{name: "unexpected preview diff", previewDrift: true, wantError: "different from the image-only change"},
		{name: "concurrent edit", concurrentEdit: true, wantError: "config data changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spaceID, unitID, changeSetID := uuid.New(), uuid.New(), uuid.New()
			packageName, workload, container := "dashboard-chart", "dashboard.v2", "frontend"
			baseline, desired := "example.com/frontend:1", "example.com/frontend@sha256:"+strings.Repeat("a", 64)
			if tc.useMetrics {
				packageName, workload, container = metricsServerPackage, "metrics-server", "metrics-server"
				baseline, desired = metricsServerImage+":v0.8.0", metricsServerSHA081
			}
			resource := "apps/Deployment/observability/" + workload
			legacyStem := "file/manifests/deployment-observability-" + strings.ReplaceAll(workload, ".", "-")
			if tc.legacyPath {
				resource = legacyStem + ".yaml"
			}
			deployment := func(image string) string {
				data := strings.Replace(metricsDeploymentData(image), "name: metrics-server", "name: "+workload, 1)
				return strings.Replace(data, "{name: metrics-server", "{name: "+container, 1)
			}
			unit := &goclientnew.Unit{
				SpaceID: spaceID, UnitID: unitID, Slug: "custom-slug", ChangeSetID: &changeSetID, HeadRevisionNum: 3,
				Labels:      map[string]string{"UploadSource": packageName},
				Annotations: map[string]string{"UploadResource": resource},
			}
			data := deployment(baseline)
			want := deployment(desired)
			if tc.alreadyPatched {
				data = want
			}
			if tc.verifyOnly && !tc.noDataHash {
				unit.DataHash = fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
			}
			etag := func() string { return fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(data))) }
			lists, previews, writes := 0, 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				unitPath := "/space/" + spaceID.String() + "/unit/" + unitID.String() + "/data"
				w.Header().Set("Content-Type", "application/json")
				var body any
				switch route := strings.TrimPrefix(r.URL.Path, "/api"); {
				case r.Method == http.MethodGet && route == "/me":
					body = goclientnew.OrganizationMember{}
				case r.Method == http.MethodGet && route == "/space":
					body = []goclientnew.ExtendedSpace{{Space: &goclientnew.Space{SpaceID: spaceID, Slug: "test"}}}
				case r.Method == http.MethodGet && route == "/unit":
					lists++
					if got := r.URL.Query().Get("where"); got != fmt.Sprintf("SpaceID = '%s' AND Labels.UploadSource = '%s'", spaceID, packageName) {
						t.Errorf("Unit query = %q", got)
					}
					if tc.changedChangeSet && lists > 1 {
						newChangeSetID := uuid.New()
						unit.ChangeSetID = &newChangeSetID
					}
					other := *unit
					other.Labels = map[string]string{"UploadSource": "other"}
					nearMatch := *unit
					nearMatch.UnitID = uuid.New()
					nearMatch.Annotations = map[string]string{"UploadResource": legacyStem + "-worker.yaml"}
					matches := []goclientnew.ExtendedUnit{{Unit: unit}, {Unit: &other}, {Unit: &nearMatch}}
					if tc.duplicate || tc.collision {
						duplicate := nearMatch
						suffix := ".yaml"
						if tc.collision {
							suffix = "-00ff.yaml"
						}
						duplicate.Annotations = map[string]string{"UploadResource": legacyStem + suffix}
						matches = append(matches, goclientnew.ExtendedUnit{Unit: &duplicate})
					}
					body = matches
				case r.Method == http.MethodGet && route == unitPath:
					w.Header().Set("Content-Type", "application/octet-stream")
					if !tc.noETag {
						w.Header().Set("ETag", etag())
					}
					_, _ = io.WriteString(w, data)
					return
				case r.Method == http.MethodPut && route == unitPath:
					raw, _ := io.ReadAll(r.Body)
					if string(raw) != want || r.URL.Query().Get("change_set_id") != changeSetID.String() {
						t.Errorf("unexpected data write %s: %s", r.URL.RawQuery, raw)
					}
					result := want
					if r.URL.Query().Get("dry_run") == "true" {
						previews++
						if tc.previewDrift {
							result = strings.Replace(result, "replicas: 2", "replicas: 3", 1)
						}
					} else {
						writes++
						if tc.concurrentEdit {
							data = strings.Replace(data, "replicas: 2", "replicas: 3", 1)
						}
					}
					if r.Header.Get("If-Match") != etag() {
						w.WriteHeader(http.StatusConflict)
						_, _ = io.WriteString(w, `{"Message":"config data changed"}`)
						return
					}
					if r.URL.Query().Get("dry_run") != "true" {
						data = result
					}
					body = goclientnew.UnitCreateOrUpdateResponse{Unit: unit, ConfigData: result}
				default:
					t.Errorf("unexpected request %s %s", r.Method, route)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if err := json.NewEncoder(w).Encode(body); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()

			client, err := cubapi.NewClient(cubapi.ClientOptions{ServerURL: server.URL, Token: "test"})
			if err != nil {
				t.Fatal(err)
			}
			inst, err := New(Options{ConfigHub: client})
			if err != nil {
				t.Fatal(err)
			}
			if tc.unpinned {
				desired = baseline
			}
			var p *DeploymentImagePatch
			if tc.verifyOnly {
				p, err = inst.VerifyDeploymentImage(t.Context(), "test", "observability", packageName, workload, container, desired)
			} else if tc.useMetrics {
				p, err = inst.PlanMetricsServerImagePatch(t.Context(), "test", "observability")
			} else {
				p, err = inst.PlanDeploymentImagePatch(t.Context(), "test", "observability", packageName, workload, container, baseline, desired)
			}
			if err == nil {
				if p.Changed() == tc.alreadyPatched || p.UnitID != unitID.String() || p.SpaceID != spaceID.String() || p.HeadRevisionNum != 3 {
					t.Fatalf("plan = %#v", p)
				}
				if writes != 0 {
					t.Fatal("plan wrote Unit data")
				}
				if tc.useMetrics {
					err = inst.ApplyMetricsServerImagePatch(t.Context(), p)
				} else {
					err = inst.ApplyDeploymentImagePatch(t.Context(), p)
				}
			}
			switch {
			case tc.wantError == "" && err != nil:
				t.Fatal(err)
			case tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)):
				t.Fatalf("got %v, want %q", err, tc.wantError)
			}

			wantPreviews, wantWrites, wantLists := 0, 0, 1
			switch {
			case tc.unpinned:
				wantLists = 0
			case !tc.verifyOnly && !tc.alreadyPatched && !tc.noETag && !tc.duplicate && !tc.collision:
				wantPreviews = 1
				if !tc.previewDrift {
					wantLists++
					if !tc.changedChangeSet {
						wantWrites++
					}
				}
			}
			if previews != wantPreviews || writes != wantWrites || lists != wantLists {
				t.Fatalf("previews/writes/lists = %d/%d/%d, want %d/%d/%d", previews, writes, lists, wantPreviews, wantWrites, wantLists)
			}
		})
	}
}
