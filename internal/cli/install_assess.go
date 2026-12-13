// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"

	"github.com/confighub/installer/pkg/installer"
)

const metricsPackage = "metrics-server-metrics-server"
const metricsImage = "registry.k8s.io/metrics-server/metrics-server"
const metricsPatch = metricsImage + "@sha256:b2d2efaf5ac3b366ed0f839d2412a2c4279d4fc2a2a733f12c52133faed36c41"

type installAssessment struct {
	Context   string `json:"context"`
	Space     string `json:"space"`
	Namespace string `json:"namespace"`
	Record    string `json:"record"`
	Found     string `json:"found"`
	Decision  string `json:"decision"`
	Update    string `json:"update"`
	Next      string `json:"next"`
}

type objectMeta struct {
	Name        string
	Namespace   string
	Labels      map[string]string
	Annotations map[string]string
}

type metricService struct {
	Metadata objectMeta
	Spec     struct{ Selector map[string]string }
}

type metricDeployment struct {
	Metadata objectMeta
	Spec     struct {
		Template struct {
			Metadata objectMeta
			Spec     struct {
				Containers []struct{ Name, Image string }
			}
		}
	}
}

type apiRegistration struct {
	Metadata objectMeta
	Spec     struct {
		Service *struct{ Name, Namespace string }
	}
}

type readObject func(context.Context, string, string, string, any) (bool, error)

// The empty successful response comes only from --ignore-not-found. Transport,
// authorization and decode failures leave the target state unknown.
func targetReader(kubeContext string) readObject {
	return func(ctx context.Context, namespace, kind, name string, into any) (bool, error) {
		args := []string{"--context=" + kubeContext, "--request-timeout=10s"}
		if namespace != "" {
			args = append(args, "--namespace="+namespace)
		}
		args = append(args, "get", kind, name, "--ignore-not-found", "-o", "json")
		out, err := exec.CommandContext(ctx, "kubectl", args...).Output()
		if err != nil {
			return false, fmt.Errorf("read %s/%s: %w", kind, name, err)
		}
		if len(out) == 0 {
			return false, nil
		}
		return true, json.Unmarshal(out, into)
	}
}

func newInstallAssessCmd() *cobra.Command {
	var space, kubeContext, namespace string
	var asJSON bool
	cmd := &cobra.Command{
		Use: "assess metrics-server", Short: "Inspect an existing Metrics Server installation before the v0.8.1 image patch (read-only)",
		Long: "Reads the Metrics Server installer record in the selected Space and Kubernetes objects in the explicit context. Assesses only the 3.13.0 default preset and its v0.8.0 to v0.8.1 image patch. No setup, upload, adoption or release is performed.",
		Args: cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs), ValidArgs: []string{"metrics-server"},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(space) == "" || strings.TrimSpace(kubeContext) == "" {
				return fmt.Errorf("select a nonempty --space and --kube-context")
			}
			ctx := commandContext(cmd)
			inst, err := newInstaller(ctx, false)
			if err != nil {
				return err
			}
			rec, lookup := inst.FindRecord(ctx, space, metricsPackage)
			result := installAssessment{Context: kubeContext, Space: space, Namespace: namespace, Update: "Unknown.", Next: "Check the selected target and its delivery owner."}
			switch {
			case lookup == nil:
				result.Record = fmt.Sprintf("%s %s", rec.Package(), rec.Version())
			case errors.Is(lookup, installer.ErrNoInstallerRecord):
				result.Record = "No matching record in this Space."
			default:
				result.Record = "Could not verify the installer record."
			}
			if err := assessMetrics(ctx, &result, rec, targetReader(kubeContext)); err != nil {
				result.Update = "Unknown. Target inspection was incomplete."
				result.Next = fmt.Sprintf("Check read access and connectivity to %s (%s).", kubeContext, err)
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(result)
			}
			return writeAssessment(cmd.OutOrStdout(), result)
		},
	}
	cmd.Flags().StringVar(&space, "space", "", "ConfigHub Space to inspect (required)")
	cmd.Flags().StringVar(&kubeContext, "kube-context", "", "Kubernetes context to inspect (required)")
	cmd.Flags().StringVar(&namespace, "namespace", "", "Namespace if the APIService and install record do not identify it (defaults to kube-system)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the observations and recommendation as JSON")
	_ = cmd.MarkFlagRequired("space")
	_ = cmd.MarkFlagRequired("kube-context")
	return cmd
}

func writeAssessment(w io.Writer, r installAssessment) error {
	_, err := fmt.Fprintf(w, "Found on %s: %s\nConfigHub Space %s: %s\nUpdate without reinstalling: %s\nNext: %s\n", r.Context, r.Found, r.Space, r.Record, r.Update, r.Next)
	return err
}

func assessMetrics(ctx context.Context, r *installAssessment, rec *installer.InstalledRecord, get readObject) error {
	r.Decision = "inspect"
	r.Found = "Target not yet verified."
	var api apiRegistration
	registered, err := get(ctx, "", "apiservice", "v1beta1.metrics.k8s.io", &api)
	if err != nil {
		return err
	}
	recordNS := ""
	if rec != nil && rec.Record.Inputs != nil {
		recordNS = rec.Record.Inputs.Namespace
	}
	serviceName := "metrics-server"
	if registered {
		ref := api.Spec.Service
		r.Found = "The metrics API is registered."
		if ref == nil || ref.Name == "" || ref.Namespace == "" {
			r.Next = "Inspect the APIService; it has no usable Service reference."
			return nil
		}
		if (r.Namespace != "" && r.Namespace != ref.Namespace) || (recordNS != "" && recordNS != ref.Namespace) {
			r.Next = "Resolve the namespace mismatch with the registered metrics API before choosing an installation."
			return nil
		}
		r.Namespace = ref.Namespace
		serviceName = ref.Name
	}
	if r.Namespace == "" {
		r.Namespace = recordNS
	}
	if r.Namespace == "" {
		r.Namespace = "kube-system"
	}
	if recordNS != "" && r.Namespace != recordNS {
		r.Next = "Resolve the namespace mismatch with the installer record."
		return nil
	}
	var svc metricService
	hasService, err := get(ctx, r.Namespace, "service", serviceName, &svc)
	if err != nil {
		return err
	}
	var dep metricDeployment
	hasDeploy, err := get(ctx, r.Namespace, "deployment", "metrics-server", &dep)
	if err != nil {
		return err
	}
	if !hasDeploy {
		if registered || hasService || rec != nil {
			r.Found = "Installation evidence exists, but the expected Deployment was not found in " + r.Namespace + "."
			r.Next = "Locate the serving workload and its owner before planning an install."
		} else {
			r.Found = "No registered metrics API or standard Metrics Server objects found in " + r.Namespace + "."
			r.Next = "Verify the intended Space and namespace and check for other installations before previewing a fresh install."
		}
		return nil
	}
	var image string
	for _, c := range dep.Spec.Template.Spec.Containers {
		if c.Name == "metrics-server" {
			image = c.Image
			break
		}
	}
	r.Found = fmt.Sprintf("Deployment %s/metrics-server exists; configured image: %s.", r.Namespace, image)
	if image == "" {
		r.Found = "Deployment exists without the expected metrics-server container."
		r.Next = "Inspect the workload identity."
		return nil
	}
	if !registered || !hasService || len(svc.Spec.Selector) == 0 {
		r.Next = "Inspect the missing API registration, Service or selector before planning an update."
		return nil
	}
	for k, v := range svc.Spec.Selector {
		actual, ok := dep.Spec.Template.Metadata.Labels[k]
		if !ok || actual != v {
			r.Next = "Identify the backend the registered Service actually selects."
			return nil
		}
	}
	// Recognized tracking markers are hints. They alone cannot grant authority
	// or demonstrate that this workload was delivered from the selected Space.
	m := dep.Metadata
	var owners []string
	if m.Labels["kustomize.toolkit.fluxcd.io/name"] != "" || m.Labels["helm.toolkit.fluxcd.io/name"] != "" {
		owners = append(owners, "Flux")
	}
	if m.Annotations["argocd.argoproj.io/tracking-id"] != "" || m.Labels["argocd.argoproj.io/instance"] != "" {
		owners = append(owners, "Argo CD")
	}
	if m.Annotations["meta.helm.sh/release-name"] != "" {
		owners = append(owners, "Helm")
	}
	if len(owners) > 0 {
		r.Found += " Tracking metadata names " + strings.Join(owners, ", ") + "."
		r.Decision = "trace-owner"
		r.Next = "Trace the owning source or release and preview the image change there."
		return nil
	}
	if rec == nil || rec.Version() != "3.13.0" || rec.Record.Selection == nil || rec.Record.Selection.Base != "default" {
		r.Next = "Identify the installation record, preset and owning source for this workload."
		return nil
	}
	switch image {
	case metricsPatch:
		r.Decision = "verify-running-version"
		r.Update = "The requested digest is already configured."
		r.Next = "Verify the running image and fresh node metrics before calling it up to date."
	case metricsImage + ":v0.8.0", metricsImage + "@sha256:89258156d0e9af60403eafd44da9676fd66f600c7934d468ccc17e42b199aee2":
		r.Decision = "preview-candidate"
		r.Update = "An image-only update is a candidate for an in-place rollout."
		r.Next = "Confirm the delivery owner and target prerequisites before previewing the v0.8.1 image update."
	default:
		r.Next = "Review the installed image against the supported v0.8.0 baseline."
	}
	return nil
}
