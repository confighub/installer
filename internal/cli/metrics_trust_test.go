// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package cli

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMetricsExternalTrustCommands(t *testing.T) {
	newEnv(t)
	seedMetricsTrustRecord(t)
	const hostname = "metrics-server.kube-system.svc"
	good, ca := metricsTLSServer(t, hostname)
	rotated, rotatedCA := metricsTLSServer(t, hostname)
	wrongName, wrongNameCA := metricsTLSServer(t, "other.kube-system.svc")

	dir := t.TempDir()
	write := func(file, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0755); err != nil {
			t.Fatal(err)
		}
	}
	write("kubectl", `#!/bin/sh
case "$*" in
  '--context=trial --request-timeout=10s get apiservice v1beta1.metrics.k8s.io --ignore-not-found -o json')
    [ "${TARGET_STATE}" != unreachable ] || exit 1
    cat "${APISERVICE_FILE}"
    ;;
  '--context=trial --request-timeout=10s --namespace=kube-system get secret metrics-server-tls --ignore-not-found -o go-template='*)
    case "$SECRET_STATE" in
      inaccessible) echo secret-sentinel >&2; exit 1;;
      missing) exit 0;;
      *) printf '%s' "$SECRET_STATE";;
    esac
    ;;
  '--context=trial --namespace=kube-system port-forward --address=127.0.0.1 --pod-running-timeout=10s service/metrics-server :6443')
    [ -n "$TLS_PORT" ] || exit 1
    printf 'Forwarding from 127.0.0.1:%s -> 10250\n' "$TLS_PORT"
    exec sleep 20
    ;;
  *) printf 'unexpected arguments %s\n' "$*" >&2; exit 91;;
esac
`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("APISERVICE_FILE", filepath.Join(dir, "apiservice.json"))

	args := []string{"--space", "metrics", "--kube-context", "trial"}
	for _, tc := range []struct {
		name, target, secret, port string
		bundle                     []byte
		decision, message          string
	}{
		{"healthy", "", "present", good, ca, "inspect", "A fresh TLS connection verified"},
		{"rotated CA", "", "present", rotated, ca, "serving-ca-mismatch", "does not trust the certificate chain"},
		{"updated bundle", "", "present", rotated, rotatedCA, "inspect", "A fresh TLS connection verified"},
		{"wrong hostname", "", "present", wrongName, wrongNameCA, "serving-hostname-mismatch", "does not cover " + hostname},
		{"missing Secret", "", "missing", "", ca, "missing-serving-secret", "was not found"},
		{"incomplete Secret", "", "incomplete", "", ca, "incomplete-serving-secret", "lacks tls.crt or tls.key"},
		{"unreachable target", "unreachable", "missing", "", ca, "target-unavailable", "inspection was incomplete"},
		{"inaccessible Secret", "", "inaccessible", "", ca, "target-unavailable", "Could not read the serving Secret"},
		{"invalid CA bundle", "", "present", "", []byte("invalid"), "invalid-serving-trust", "no usable CA bundle"},
		{"unavailable backend", "", "present", "", ca, "serving-probe-unavailable", "Could not complete a fresh TLS connection"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TARGET_STATE", tc.target)
			t.Setenv("SECRET_STATE", tc.secret)
			t.Setenv("TLS_PORT", tc.port)
			write("apiservice.json", fmt.Sprintf(`{"spec":{"service":{"name":"metrics-server","namespace":"kube-system","port":6443},"caBundle":%q},"status":{"conditions":[{"type":"Available","status":"True"}]}}`, base64.StdEncoding.EncodeToString(tc.bundle)))
			r := mustRun(t, append([]string{"check", "metrics-server", "--json"}, args...)...)
			var got installAssessment
			if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
				t.Fatal(err)
			}
			if got.Decision != tc.decision || !strings.Contains(got.Found+got.Update, tc.message) {
				t.Fatalf("assessment: %+v", got)
			}
			installArgs := []string{"install", metricsPatchPackage, "--set-image", metricsImage + "=" + metricsPatch}
			refused := mustFail(t, append(installArgs, args...)...)
			if !strings.Contains(refused.stdout, tc.message) ||
				!strings.Contains(refused.stderr, "has not completed: "+tc.decision) {
				t.Fatalf("install guard: %+v", refused)
			}
			for _, output := range []string{r.stdout, r.stderr, refused.stdout, refused.stderr} {
				if strings.Contains(output, "secret-sentinel") || strings.Contains(output, base64.StdEncoding.EncodeToString(tc.bundle)) {
					t.Fatalf("check leaked credential material: %s", output)
				}
			}
		})
	}
	for _, request := range hub.Requests() {
		if request.Method != http.MethodGet {
			t.Fatalf("unexpected ConfigHub write: %+v", request)
		}
	}
}

func seedMetricsTrustRecord(t *testing.T) {
	t.Helper()
	const record = `configHub:
  configSchema: InstallerRecord
  configName: installer
package:
  name: metrics-server-metrics-server
  installerMetadata:
    version: 3.13.0
selection:
  base: external-tls-ca
inputs:
  namespace: kube-system
`
	payload := fmt.Sprintf(`{"components":[{"name":"metrics","space":"metrics","sourceName":%q}],"files":[{"path":"installer-record.yaml","content":%q}]}`, metricsPackage, record)
	response, err := http.Post(hub.URL+"/api/upload", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatal(response.Status)
	}
	hub.ClearRequests()
}

func metricsTLSServer(t *testing.T, hostname string) (port string, ca []byte) {
	t.Helper()
	newKey := func() *ecdsa.PrivateKey {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	create := func(cert, parent *x509.Certificate, publicKey, signer *ecdsa.PrivateKey) []byte {
		t.Helper()
		der, err := x509.CreateCertificate(rand.Reader, cert, parent, &publicKey.PublicKey, signer)
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	now := time.Now()
	root := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	rootKey := newKey()
	ca = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: create(root, root, rootKey, rootKey)})
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: root.NotBefore, NotAfter: root.NotAfter,
		DNSNames: []string{hostname}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafKey := newKey()
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{create(leaf, root, leafKey, rootKey)}, PrivateKey: leafKey}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port, ca
}
