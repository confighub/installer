// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
	"oras.land/oras-go/v2/registry/remote/retry"
)

type httpWorkloadHealth struct {
	Namespace, Deployment, Container, Image, Service, Path, BodySHA256 string
	Port                                                               int32
	deploymentVersion, serviceVersion                                  string
}

func (probe httpWorkloadHealth) validate() error {
	for _, field := range []struct {
		option, value string
		validate      func(string) []string
	}{
		{"namespace", probe.Namespace, validation.IsDNS1123Label},
		{"deployment", probe.Deployment, validation.IsDNS1123Subdomain},
		{"container", probe.Container, validation.IsDNS1123Label},
		{"service", probe.Service, validation.IsDNS1123Label},
	} {
		if errs := field.validate(field.value); len(errs) > 0 {
			return fmt.Errorf("invalid %s %q: %s", field.option, field.value, strings.Join(errs, ", "))
		}
	}
	if probe.Port < 1 || probe.Port > 65535 {
		return fmt.Errorf("HTTP Service port must be between 1 and 65535")
	}
	if _, err := name.NewDigest(probe.Image); err != nil {
		return fmt.Errorf("HTTP verification requires an image pinned by digest: %w", err)
	}
	path, err := url.ParseRequestURI(probe.Path)
	if err != nil || path.IsAbs() || !strings.HasPrefix(path.Path, "/") || strings.HasPrefix(path.Path, "//") ||
		strings.Contains(probe.Path, "#") || strings.Contains(path.Path, "\\") || slices.Contains(strings.Split(path.Path, "/"), "..") ||
		slices.Contains(strings.Split(path.Path, "/"), ".") {
		return fmt.Errorf("HTTP path must be an absolute path on the named Service without dot segments")
	}
	if err := probe.bodyDigest().Validate(); err != nil {
		return fmt.Errorf("HTTP body checksum must be a SHA-256 digest: %w", err)
	}
	return nil
}

func (probe httpWorkloadHealth) bodyDigest() digest.Digest {
	return digest.Digest("sha256:" + strings.TrimPrefix(probe.BodySHA256, "sha256:"))
}

func verifyHTTPWorkloadHealth(ctx context.Context, kubeContext string, probe httpWorkloadHealth) error {
	if strings.TrimSpace(kubeContext) == "" {
		return fmt.Errorf("select a nonempty Kubernetes context")
	}
	if err := probe.validate(); err != nil {
		return err
	}

	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{CurrentContext: kubeContext},
	).ClientConfig()
	if err != nil {
		return fmt.Errorf("load Kubernetes context: %w", err)
	}
	server, _, err := rest.DefaultServerUrlFor(config)
	if err != nil {
		return err
	}
	config.Timeout = 10 * time.Second
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		return err
	}
	// Keep the proof tied to the selected Service even if it returns a redirect.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return observeHTTPWorkloadHealth(ctx, probe, kubectlHealthReader(kubeContext), readHealthImageIndex,
		func(ctx context.Context, rawPath string) (digest.Digest, error) {
			return readHealthHTTPDigest(ctx, client, strings.TrimRight(server.String(), "/")+rawPath)
		})
}

type readHealthIndex func(context.Context, name.Digest) (*ocispec.Index, error)
type readHealthBodyDigest func(context.Context, string) (digest.Digest, error)

func observeHTTPWorkloadHealth(ctx context.Context, probe httpWorkloadHealth, get readHealthResource, getIndex readHealthIndex, getBodyDigest readHealthBodyDigest) error {
	// Keep managed verification tied to the objects whose origin and tracking
	// metadata were inspected, including when they are replaced mid-check.
	if probe.deploymentVersion != "" {
		read := get
		get = func(ctx context.Context, path string, into any) error {
			if err := read(ctx, path, into); err != nil {
				return err
			}
			switch obj := into.(type) {
			case *appsv1.Deployment:
				if obj.ResourceVersion != probe.deploymentVersion {
					return fmt.Errorf("Deployment changed during verification")
				}
			case *corev1.Service:
				if obj.ResourceVersion != probe.serviceVersion {
					return fmt.Errorf("Service changed during verification")
				}
			}
			return nil
		}
	}
	workload := healthWorkload{namespace: probe.Namespace, deployment: probe.Deployment, container: probe.Container, image: probe.Image}
	deploymentUID, err := observeHealthDeployment(ctx, workload, get)
	if err != nil {
		return err
	}
	backend, err := observeHealthBackend(ctx, workload, deploymentUID, probe.Service, probe.Port, get)
	if err != nil {
		return err
	}
	pinned, err := name.NewDigest(probe.Image)
	if err != nil {
		return err
	}
	if err := verifyHealthImageID(ctx, pinned, backend, get, getIndex); err != nil {
		return err
	}
	corePath := "/api/v1/namespaces/" + url.PathEscape(probe.Namespace)
	var endpoints corev1.Endpoints
	if err := get(ctx, corePath+"/endpoints/"+url.PathEscape(probe.Service), &endpoints); err != nil {
		return err
	}
	if err := verifyHealthProxyBackend(probe.Namespace, probe.Service, endpoints, backend); err != nil {
		return err
	}

	// The API chooses a core Endpoints port by Service port name. The empty
	// name is valid for a Service with a single, unnamed port.
	proxyPath := corePath + "/services/http:" + url.PathEscape(probe.Service) + ":" +
		url.PathEscape(backend.servicePort.Name) + "/proxy" + probe.Path
	got, err := getBodyDigest(ctx, proxyPath)
	if err != nil {
		return fmt.Errorf("read HTTP response from Service %s/%s: %w", probe.Namespace, probe.Service, err)
	}
	if want := probe.bodyDigest(); got != want {
		return fmt.Errorf("Service %s/%s response body digest was %s, expected %s", probe.Namespace, probe.Service, got, want)
	}
	return nil
}

func verifyHealthProxyBackend(namespace, service string, endpoints corev1.Endpoints, backend healthBackend) error {
	// The Service proxy consumes core Endpoints rather than EndpointSlices.
	// Verify every address it could select belongs to the same Pod and port.
	found := false
	for _, subset := range endpoints.Subsets {
		for _, port := range subset.Ports {
			if port.Name != backend.servicePort.Name {
				continue
			}
			for _, address := range subset.Addresses {
				ref := address.TargetRef
				if port.Protocol != corev1.ProtocolTCP || port.Port != backend.podPort ||
					ref == nil || ref.Kind != "Pod" || ref.Namespace != namespace ||
					ref.Name != backend.pod.Name || ref.UID != backend.pod.UID ||
					!slices.ContainsFunc(backend.pod.Status.PodIPs, func(ip corev1.PodIP) bool { return ip.IP == address.IP }) {
					return fmt.Errorf("Service %s/%s proxy Endpoints include an unverified Pod or port", namespace, service)
				}
				found = true
			}
		}
	}
	if !found {
		return fmt.Errorf("Service %s/%s proxy Endpoints have no ready verified backend", namespace, service)
	}
	return nil
}

func samePinnedImage(first, second string) bool {
	a, err := name.NewDigest(first)
	if err != nil {
		return false
	}
	b, err := name.NewDigest(second)
	return err == nil && a.Name() == b.Name()
}

func verifyHealthImageID(ctx context.Context, pinned name.Digest, backend healthBackend, get readHealthResource, getIndex readHealthIndex) error {
	imageID := healthRuntimeImageID(backend.container.ImageID)
	runtimeDigest := digest.Digest(imageID)
	if strings.Contains(imageID, "@") {
		ref, err := name.NewDigest(imageID)
		if err != nil || ref.Context().Name() != pinned.Context().Name() {
			return fmt.Errorf("Pod %s has unverified image ID %q for %s", backend.pod.Name, imageID, pinned.Name())
		}
		runtimeDigest = digest.Digest(ref.DigestStr())
	}
	if err := runtimeDigest.Validate(); err != nil {
		return fmt.Errorf("Pod %s has unverified image ID %q for %s", backend.pod.Name, imageID, pinned.Name())
	}
	if runtimeDigest.String() == pinned.DigestStr() {
		return nil
	}

	var node corev1.Node
	if err := get(ctx, "/api/v1/nodes/"+url.PathEscape(backend.pod.Spec.NodeName), &node); err != nil {
		return err
	}
	platform := node.Status.NodeInfo
	index, err := getIndex(ctx, pinned)
	if err != nil {
		return fmt.Errorf("verify running image ID %s against %s: %w", runtimeDigest, pinned.Name(), err)
	}
	if platform.OperatingSystem != "" && platform.Architecture != "" &&
		slices.ContainsFunc(index.Manifests, func(entry ocispec.Descriptor) bool {
			return (entry.MediaType == ocispec.MediaTypeImageManifest ||
				entry.MediaType == "application/vnd.docker.distribution.manifest.v2+json") &&
				entry.Digest == runtimeDigest &&
				entry.Platform != nil && entry.Platform.OS == platform.OperatingSystem &&
				entry.Platform.Architecture == platform.Architecture
		}) {
		return nil
	}
	return fmt.Errorf("Pod %s image ID %s is not a verified %s/%s manifest of %s",
		backend.pod.Name, runtimeDigest, platform.OperatingSystem, platform.Architecture, pinned.Name())
}

func readHealthImageIndex(ctx context.Context, pinned name.Digest) (*ocispec.Index, error) {
	registry := pinned.RegistryStr()
	if registry == name.DefaultRegistry {
		registry = "docker.io"
	}
	repository, err := remote.NewRepository(registry + "/" + pinned.RepositoryStr())
	if err != nil {
		return nil, err
	}
	store, err := credentials.NewStoreFromDocker(credentials.StoreOptions{AllowPlaintextPut: true})
	if err != nil {
		return nil, err
	}
	repository.Client = &auth.Client{Client: retry.DefaultClient, Cache: auth.NewCache(), Credential: credentials.Credential(store)}

	descriptor, reader, err := repository.FetchReference(ctx, pinned.DigestStr())
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	if descriptor.Digest.String() != pinned.DigestStr() {
		return nil, fmt.Errorf("registry returned %s for pinned index %s", descriptor.Digest, pinned.DigestStr())
	}
	if descriptor.MediaType != ocispec.MediaTypeImageIndex &&
		descriptor.MediaType != "application/vnd.docker.distribution.manifest.list.v2+json" {
		return nil, fmt.Errorf("pinned image is not an image index")
	}
	// ReadAll validates the hash and size of the actual body before decoding it.
	body, err := content.ReadAll(reader, descriptor)
	if err != nil {
		return nil, err
	}
	var index ocispec.Index
	if err := json.Unmarshal(body, &index); err != nil {
		return nil, fmt.Errorf("decode pinned image index: %w", err)
	}
	return &index, nil
}

func readHealthHTTPDigest(ctx context.Context, client *http.Client, endpoint string) (digest.Digest, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("Kubernetes Service proxy returned HTTP %d", resp.StatusCode)
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, resp.Body); err != nil {
		return "", err
	}
	return digest.NewDigest(digest.SHA256, hash), nil
}
