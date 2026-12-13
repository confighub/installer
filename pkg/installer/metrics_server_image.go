// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package installer

import "context"

const (
	metricsServerPackage = "metrics-server-metrics-server"
	metricsServerImage   = "registry.k8s.io/metrics-server/metrics-server"
	metricsServerSHA080  = metricsServerImage + "@sha256:89258156d0e9af60403eafd44da9676fd66f600c7934d468ccc17e42b199aee2"
	metricsServerSHA081  = metricsServerImage + "@sha256:b2d2efaf5ac3b366ed0f839d2412a2c4279d4fc2a2a733f12c52133faed36c41"
)

// MetricsServerImagePatch is a Deployment image change for the Metrics Server
// package.
type MetricsServerImagePatch = DeploymentImagePatch

// PlanMetricsServerImagePatch previews the pinned v0.8.1 image update for the
// Metrics Server Deployment, accepting either supported v0.8.0 image spelling.
func (i *Installer) PlanMetricsServerImagePatch(ctx context.Context, space, namespace string) (*MetricsServerImagePatch, error) {
	return i.planDeploymentImagePatch(ctx, space, namespace, metricsServerPackage, "metrics-server", "metrics-server",
		metricsServerSHA081, metricsServerImage+":v0.8.0", metricsServerSHA080)
}

// ApplyMetricsServerImagePatch applies a previewed Metrics Server image update.
func (i *Installer) ApplyMetricsServerImagePatch(ctx context.Context, plan *MetricsServerImagePatch) error {
	return i.ApplyDeploymentImagePatch(ctx, plan)
}
