// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package render

import "testing"

// A Secret is kept out of the upload only when it holds values. One with no
// data and no stringData, as charts create for a controller to fill in on the
// cluster, goes to out/manifests/ and is uploaded like any other resource.
func TestSplitForUnits_SecretsWithValuesAreSensitive(t *testing.T) {
	stream := []byte(`apiVersion: v1
kind: Secret
metadata:
  name: webhook-tls
  namespace: app
---
apiVersion: v1
kind: Secret
metadata:
  name: db
  namespace: app
stringData:
  password: hunter2
---
apiVersion: v1
kind: Secret
metadata:
  name: generated
  namespace: app
data:
  key: dmFsdWU=
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: settings
  namespace: app
data:
  level: debug
`)
	files, err := splitForUnits(stream)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"webhook-tls": false, "db": true, "generated": true, "settings": false}
	if len(files) != len(want) {
		t.Fatalf("got %d files, want %d", len(files), len(want))
	}
	for _, f := range files {
		if f.Sensitive != want[f.Name] {
			t.Errorf("%s %s: Sensitive = %v, want %v", f.Kind, f.Name, f.Sensitive, want[f.Name])
		}
	}
}
