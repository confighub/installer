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

// releaseOrigin is written on each Kubernetes object in a ConfigHub release.
type releaseOrigin struct {
	SpaceID     string
	UnitID      string
	RevisionNum int64
}

type installAssessment struct {
	origin    releaseOrigin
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
	Name            string
	Namespace       string
	ResourceVersion string
	Labels          map[string]string
	Annotations     map[string]string
}

type observedService struct {
	Metadata objectMeta
	Spec     struct{ Selector map[string]string }
}

type observedDeployment struct {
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
		Service *struct {
			Name, Namespace string
			Port            *int32
		}
		CABundle              []byte
		InsecureSkipTLSVerify bool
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
		args = append(args, "get", kind)
		if name != "" {
			args = append(args, name)
		}
		args = append(args, "--ignore-not-found", "-o", "json")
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

func newCheckCmd() *cobra.Command {
	var space, kubeContext, namespace string
	var asJSON bool
	var images []string
	var httpCheck httpCheckOptions
	cmd := &cobra.Command{
		Use: "check <package>", Short: "Check the installed package and its serving workload",
		Long: "Inspect the installed Unit and the selected Kubernetes target. For an HTTP service, supply the pinned image change and expected page checksum. The metrics-server shortcut checks external serving TLS or assesses the supported default-preset image patch.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(space) == "" || strings.TrimSpace(kubeContext) == "" {
				return fmt.Errorf("select a nonempty --space and --kube-context")
			}
			ctx := commandContext(cmd)
			inst, err := newInstaller(ctx, false)
			if err != nil {
				return err
			}
			result, _, err := assessImageRequest(ctx, inst, space, kubeContext, namespace, args[0], images, httpCheck)
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(result)
			}
			return writeAssessment(cmd.OutOrStdout(), result)
		},
	}
	httpCheck.register(cmd)
	cmd.Flags().StringArrayVar(&images, "set-image", nil, "one image change, written as repository=repository@sha256:digest")
	cmd.Flags().StringVar(&space, "space", "", "ConfigHub Space to inspect (required)")
	cmd.Flags().StringVar(&kubeContext, "kube-context", "", "Kubernetes context to inspect (required)")
	cmd.Flags().StringVar(&namespace, "namespace", "", "Namespace if the APIService and install record do not identify it (defaults to kube-system)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the observations and recommendation as JSON")
	_ = cmd.MarkFlagRequired("space")
	_ = cmd.MarkFlagRequired("kube-context")
	return cmd
}

// checkMetricsInstall is shared by the read-only check and install. Only a
// ConfigHub release naming the selected Unit can qualify for an update.
func checkMetricsInstall(ctx context.Context, inst *cliInstaller, space, kubeContext, namespace string) (installAssessment, *installer.MetricsServerImagePatch) {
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
		if usesExternalMetricsTLS(rec) {
			result.Decision = "target-unavailable"
		}
		result.Update = "Unknown. Target inspection was incomplete."
		result.Next = fmt.Sprintf("Check read access and connectivity to %s (%s).", kubeContext, err)
	}

	if result.Decision != "preview-candidate" && result.Decision != "verify-running-version" {
		return result, nil
	}
	return decideImagePatch(result, func() (*installer.DeploymentImagePatch, error) {
		return inst.PlanMetricsServerImagePatch(ctx, space, result.Namespace)
	}, func() error { return verifyMetricsHealth(ctx, kubeContext, result.Namespace) }, "The v0.8.1 image is running and serving fresh node metrics.")
}

func decideImagePatch(result installAssessment, getPlan func() (*installer.DeploymentImagePatch, error), verifyHealth func() error, success string) (installAssessment, *installer.DeploymentImagePatch) {
	if result.origin.UnitID == "" || result.origin.SpaceID == "" || result.origin.RevisionNum < 1 {
		result.Decision = "inspect"
		result.Update = "The deployed workload has no verifiable ConfigHub release origin."
		result.Next = "Identify the source of this Deployment before changing the selected Space."
		return result, nil
	}
	plan, err := getPlan()
	if err != nil {
		result.Decision = "inspect"
		result.Update = "Could not verify the desired Deployment in ConfigHub."
		result.Next = err.Error()
		return result, nil
	}
	if result.origin.SpaceID != plan.SpaceID || result.origin.UnitID != plan.UnitID {
		result.Decision = "inspect"
		result.Update = "The cluster Deployment belongs to another Space or Unit."
		result.Next = "Select the Space and target that own the same Deployment."
		return result, nil
	}
	if result.origin.RevisionNum != int64(plan.HeadRevisionNum) {
		result.Decision = "await-delivery"
		result.Update = "The cluster is on a different Unit revision."
		result.Next = "Check the current release and its delivery before retrying install."
		return result, nil
	}
	if result.Decision == "verify-running-version" && !plan.Changed() {
		if err := verifyHealth(); err != nil {
			result.Next = "Check rollout health: " + err.Error()
			return result, nil
		}
		result.Decision = "up-to-date"
		result.Update = "Already up to date. " + success
		result.Next = "No action needed."
		return result, nil
	}
	if result.Decision != "preview-candidate" || !plan.Changed() {
		result.Decision = "inspect"
		result.Update = "The configured images in ConfigHub and the cluster disagree."
		result.Next = "Inspect the change to the deployed Unit before retrying."
		return result, nil
	}
	result.Next = "Update the image in the existing ConfigHub Unit, then deliver its release."
	return result, plan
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
	if usesExternalMetricsTLS(rec) {
		assessMetricsTrust(ctx, r, api)
		return nil
	}
	var svc observedService
	hasService, err := get(ctx, r.Namespace, "service", serviceName, &svc)
	if err != nil {
		return err
	}
	var dep observedDeployment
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
	if !inspectDeliveryOrigin(r, dep.Metadata) {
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

func inspectDeliveryOrigin(r *installAssessment, m objectMeta) bool {
	if raw := m.Annotations["confighub.com/origin"]; raw != "" {
		var origin releaseOrigin
		if json.Unmarshal([]byte(raw), &origin) == nil {
			r.origin = origin
		}
	}
	var owners []string
	if m.Labels["kustomize.toolkit.fluxcd.io/name"] != "" || m.Labels["helm.toolkit.fluxcd.io/name"] != "" ||
		m.Labels["kustomize.toolkit.fluxcd.io/namespace"] != "" || m.Labels["helm.toolkit.fluxcd.io/namespace"] != "" {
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
		return false
	}
	return true
}
