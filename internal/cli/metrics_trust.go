// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package cli

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/confighub/installer/pkg/installer"
)

const metricsTLSSecret = "metrics-server-tls"

func usesExternalMetricsTLS(rec *installer.InstalledRecord) bool {
	return rec != nil && rec.Version() == "3.13.0" &&
		rec.Record.Selection != nil && rec.Record.Selection.Base == "external-tls-ca"
}

func assessMetricsTrust(ctx context.Context, r *installAssessment, api apiRegistration) {
	// Do not return Secret values to the installer or print kubectl's raw
	// output. Only a successful --ignore-not-found read can establish absence.
	const keyCheck = `{{with .data}}{{if and (index . "tls.crt") (index . "tls.key")}}present{{else}}incomplete{{end}}{{else}}incomplete{{end}}`
	r.Update = "The external TLS preset requires a separate review before changing the image."
	secretCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(secretCtx, "kubectl", "--context="+r.Context, "--request-timeout=10s",
		"--namespace="+r.Namespace, "get", "secret", metricsTLSSecret, "--ignore-not-found",
		"-o", "go-template="+keyCheck).Output()
	if err != nil {
		r.Decision = "target-unavailable"
		r.Found = "Could not read the serving Secret."
		r.Next = "Check connectivity and permission to read the serving Secret in the selected context."
		return
	}
	secret := r.Namespace + "/" + metricsTLSSecret
	switch string(out) {
	case "":
		r.Decision = "missing-serving-secret"
		r.Found = "Serving Secret " + secret + " was not found."
		r.Next = "Provision the serving Secret in the selected namespace and check again."
		return
	case "incomplete":
		r.Decision = "incomplete-serving-secret"
		r.Found = "Serving Secret " + secret + " lacks tls.crt or tls.key."
		r.Next = "Supply both serving TLS fields in the Secret and check again."
		return
	case "present":
	default:
		r.Decision = "target-unavailable"
		r.Found = "Could not determine whether the serving Secret has the required keys."
		r.Next = "Check the selected context and kubectl installation."
		return
	}

	ref := api.Spec.Service
	if ref == nil || len(validation.IsDNS1035Label(ref.Name)) != 0 || len(validation.IsDNS1123Label(ref.Namespace)) != 0 {
		r.Next = "Identify the Service registered by the Metrics Server APIService."
		return
	}
	host := ref.Name + "." + ref.Namespace + ".svc"
	roots := x509.NewCertPool()
	if api.Spec.InsecureSkipTLSVerify || !roots.AppendCertsFromPEM(api.Spec.CABundle) {
		r.Decision = "invalid-serving-trust"
		r.Found = "The Metrics Server APIService has no usable CA bundle with TLS verification enabled."
		r.Next = "Configure the APIService with the serving CA and enable TLS verification."
		return
	}
	port := 443
	if ref.Port != nil {
		port = int(*ref.Port)
	}
	err = probeMetricsTLS(ctx, r.Context, ref.Namespace, ref.Name, port, &tls.Config{
		ServerName: host, RootCAs: roots, MinVersion: tls.VersionTLS12,
	})
	var hostname x509.HostnameError
	var authority x509.UnknownAuthorityError
	var certificate *tls.CertificateVerificationError
	switch {
	case err == nil:
		r.Found = "A fresh TLS connection verified the serving certificate for " + host + " against the live APIService CA bundle."
		r.Next = "Review the external TLS preset before making an image change."
	case errors.As(err, &hostname):
		r.Decision = "serving-hostname-mismatch"
		r.Found = "The serving certificate does not cover " + host + "."
		r.Next = "Use a serving certificate with the registered Service DNS name and check again."
	case errors.As(err, &authority):
		r.Decision = "serving-ca-mismatch"
		r.Found = "The live APIService CA bundle does not trust the certificate chain served by " + host + "."
		r.Next = "Check the serving certificate chain and deliver the CA bundle that trusts it, then check again."
	case errors.As(err, &certificate):
		r.Decision = "invalid-serving-certificate"
		r.Found = "The certificate served by " + host + " failed TLS validation."
		r.Next = "Check the serving certificate validity and permitted usage."
	default:
		r.Decision = "serving-probe-unavailable"
		r.Found = "Could not complete a fresh TLS connection to " + host + "."
		r.Next = "Check the Service backend, connectivity and permission to port-forward in the selected context."
	}
}

// Let kubectl bind a free loopback port and forward to the registered Service
// port. The TLS connection still uses the DNS name the aggregator verifies.
func probeMetricsTLS(ctx context.Context, kubeContext, namespace, service string, port int, config *tls.Config) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", "--context="+kubeContext, "--namespace="+namespace,
		"port-forward", "--address=127.0.0.1", "--pod-running-timeout=10s", "service/"+service, fmt.Sprintf(":%d", port))
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	addresses := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(addresses)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line, ok := strings.CutPrefix(scanner.Text(), "Forwarding from 127.0.0.1:")
			if !ok {
				continue
			}
			localPort, _, _ := strings.Cut(line, " -> ")
			if p, err := strconv.ParseUint(localPort, 10, 16); err == nil && p != 0 {
				addresses <- net.JoinHostPort("127.0.0.1", localPort)
				break
			}
		}
		for scanner.Scan() {
		}
	}()
	defer func() {
		cancel()
		_ = stdout.Close()
		<-done
		_ = cmd.Wait()
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case address, ok := <-addresses:
		if !ok {
			return errors.New("kubectl did not establish a port-forward")
		}
		dialer := tls.Dialer{Config: config}
		conn, err := dialer.DialContext(ctx, "tcp", address)
		if err != nil {
			return err
		}
		_ = conn.Close()
		return nil
	}
}
