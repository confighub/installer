// Copyright (C) ConfigHub, Inc.
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type readHealthResource func(context.Context, string, any) error

func verifyMetricsHealth(ctx context.Context, kubeContext, namespace string) error {
	if strings.TrimSpace(kubeContext) == "" || strings.TrimSpace(namespace) == "" {
		return fmt.Errorf("select a nonempty Kubernetes context and namespace")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return observeMetricsHealth(ctx, namespace, kubectlHealthReader(kubeContext), time.Now)
}

func kubectlHealthReader(kubeContext string) readHealthResource {
	return func(ctx context.Context, path string, into any) error {
		out, err := exec.CommandContext(ctx, "kubectl", "--context="+kubeContext,
			"--request-timeout=10s", "get", "--raw", path).Output()
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		if err := json.Unmarshal(out, into); err != nil {
			return fmt.Errorf("decode %s: %w", path, err)
		}
		return nil
	}
}

func observeMetricsHealth(ctx context.Context, namespace string, get readHealthResource, now func() time.Time) error {
	const apiName = "v1beta1.metrics.k8s.io"
	workload := healthWorkload{namespace: namespace, deployment: "metrics-server", container: "metrics-server", image: metricsPatch}
	deploymentUID, err := observeHealthDeployment(ctx, workload, get)
	if err != nil {
		return err
	}

	var registration struct {
		Spec struct {
			Service *struct {
				Namespace, Name string
				Port            *int32
			}
		}
		Status struct{ Conditions []metav1.Condition }
	}
	if err := get(ctx, "/apis/apiregistration.k8s.io/v1/apiservices/"+apiName, &registration); err != nil {
		return err
	}
	ref := registration.Spec.Service
	if ref == nil || ref.Name == "" || ref.Namespace != namespace ||
		!slices.ContainsFunc(registration.Status.Conditions, func(c metav1.Condition) bool {
			return c.Type == "Available" && c.Status == metav1.ConditionTrue
		}) {
		return fmt.Errorf("APIService %s is not available with a backing Service in %s", apiName, namespace)
	}
	servicePort := int32(443)
	if ref.Port != nil {
		servicePort = *ref.Port
	}
	backend, err := observeHealthBackend(ctx, workload, deploymentUID, ref.Name, servicePort, get)
	if err != nil {
		return err
	}
	pod, container := backend.pod, backend.container
	var node corev1.Node
	if err := get(ctx, "/api/v1/nodes/"+url.PathEscape(pod.Spec.NodeName), &node); err != nil {
		return err
	}
	if !metricsRuntimeImageMatches(container.ImageID, node.Status.NodeInfo.OperatingSystem, node.Status.NodeInfo.Architecture) {
		return fmt.Errorf("Pod %s/%s is running an unverified Metrics Server image ID %q", namespace, pod.Name, container.ImageID)
	}

	var metric struct {
		Timestamp time.Time
		Usage     map[string]string
	}
	if err := get(ctx, "/apis/metrics.k8s.io/v1beta1/nodes/"+url.PathEscape(pod.Spec.NodeName), &metric); err != nil {
		return err
	}
	start := container.State.Running.StartedAt.Time
	if pod.Status.StartTime != nil && pod.Status.StartTime.After(start) {
		start = pod.Status.StartTime.Time
	}
	age := now().Sub(metric.Timestamp)
	if !metric.Timestamp.After(start) || age > time.Minute || age < 0 ||
		metric.Usage["cpu"] == "" || metric.Usage["memory"] == "" {
		return fmt.Errorf("node %s did not return recent CPU and memory metrics sampled after the serving container started", pod.Spec.NodeName)
	}
	return nil
}

type healthWorkload struct {
	namespace, deployment, container, image string
}

type healthBackend struct {
	pod         corev1.Pod
	container   corev1.ContainerStatus
	servicePort corev1.ServicePort
	podPort     int32
}

func observeHealthDeployment(ctx context.Context, workload healthWorkload, get readHealthResource) (types.UID, error) {
	nsPath := "/namespaces/" + url.PathEscape(workload.namespace)
	appsPath := "/apis/apps/v1" + nsPath

	var deployment appsv1.Deployment
	if err := get(ctx, appsPath+"/deployments/"+url.PathEscape(workload.deployment), &deployment); err != nil {
		return "", err
	}
	if !slices.ContainsFunc(deployment.Spec.Template.Spec.Containers, func(c corev1.Container) bool {
		return c.Name == workload.container && samePinnedImage(c.Image, workload.image)
	}) {
		return "", fmt.Errorf("Deployment %s/%s does not specify the requested digest", workload.namespace, workload.deployment)
	}
	status := deployment.Status
	if deployment.UID == "" || deployment.DeletionTimestamp != nil || deployment.Generation <= 0 || status.ObservedGeneration != deployment.Generation ||
		deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 1 || status.Replicas != 1 ||
		status.UpdatedReplicas != 1 || status.ReadyReplicas != 1 || status.AvailableReplicas != 1 ||
		!slices.ContainsFunc(status.Conditions, func(c appsv1.DeploymentCondition) bool {
			return c.Type == appsv1.DeploymentAvailable && c.Status == corev1.ConditionTrue
		}) {
		return "", fmt.Errorf("Deployment %s/%s does not have a current, available single-replica rollout", workload.namespace, workload.deployment)
	}

	return deployment.UID, nil
}

func observeHealthBackend(ctx context.Context, workload healthWorkload, deploymentUID types.UID, serviceName string, servicePort int32, get readHealthResource) (healthBackend, error) {
	namespace := workload.namespace
	nsPath := "/namespaces/" + url.PathEscape(namespace)
	appsPath := "/apis/apps/v1" + nsPath
	corePath := "/api/v1" + nsPath

	var service corev1.Service
	if err := get(ctx, corePath+"/services/"+url.PathEscape(serviceName), &service); err != nil {
		return healthBackend{}, err
	}
	portIndex := slices.IndexFunc(service.Spec.Ports, func(p corev1.ServicePort) bool {
		return p.Port == servicePort && p.Protocol == corev1.ProtocolTCP
	})
	if service.UID == "" || portIndex < 0 || len(service.Spec.Selector) == 0 ||
		service.Spec.PublishNotReadyAddresses || service.DeletionTimestamp != nil {
		return healthBackend{}, fmt.Errorf("Service %s/%s has no verified TCP backend port and selector", namespace, serviceName)
	}

	var endpointSlices discoveryv1.EndpointSliceList
	query := url.Values{"labelSelector": {discoveryv1.LabelServiceName + "=" + serviceName}}
	if err := get(ctx, "/apis/discovery.k8s.io/v1"+nsPath+"/endpointslices?"+query.Encode(), &endpointSlices); err != nil {
		return healthBackend{}, err
	}
	port := service.Spec.Ports[portIndex]
	podRef, podAddresses, backendPort, err := healthServingPod(endpointSlices, &service, port.Name, namespace)
	if err != nil {
		return healthBackend{}, err
	}
	var pod corev1.Pod
	if err := get(ctx, corePath+"/pods/"+url.PathEscape(podRef.Name), &pod); err != nil {
		return healthBackend{}, err
	}
	replicaOwner := metav1.GetControllerOf(&pod)
	if pod.UID != podRef.UID || pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning ||
		pod.Spec.NodeName == "" || !slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	}) || replicaOwner == nil || replicaOwner.Kind != "ReplicaSet" || replicaOwner.APIVersion != "apps/v1" {
		return healthBackend{}, fmt.Errorf("Service backend Pod %s/%s is not a ready ReplicaSet member", namespace, podRef.Name)
	}
	for label, value := range service.Spec.Selector {
		if actual, ok := pod.Labels[label]; !ok || actual != value {
			return healthBackend{}, fmt.Errorf("Service backend Pod %s/%s does not match its Service selector", namespace, pod.Name)
		}
	}
	for _, address := range podAddresses {
		if !slices.ContainsFunc(pod.Status.PodIPs, func(ip corev1.PodIP) bool { return ip.IP == address }) {
			return healthBackend{}, fmt.Errorf("Service backend address %s does not belong to Pod %s/%s", address, namespace, pod.Name)
		}
	}
	var replicaSet appsv1.ReplicaSet
	if err := get(ctx, appsPath+"/replicasets/"+url.PathEscape(replicaOwner.Name), &replicaSet); err != nil {
		return healthBackend{}, err
	}
	if replicaOwner.UID == "" || replicaSet.UID != replicaOwner.UID || replicaSet.DeletionTimestamp != nil ||
		!hasHealthController(&replicaSet, "apps/v1", "Deployment", deploymentUID) {
		return healthBackend{}, fmt.Errorf("Service backend Pod %s/%s is not controlled by the verified Deployment", namespace, pod.Name)
	}
	specIndex := slices.IndexFunc(pod.Spec.Containers, func(c corev1.Container) bool {
		return c.Name == workload.container && samePinnedImage(c.Image, workload.image)
	})
	if specIndex < 0 {
		return healthBackend{}, fmt.Errorf("Service backend Pod %s/%s does not specify the requested digest", namespace, pod.Name)
	}
	if !slices.ContainsFunc(pod.Spec.Containers[specIndex].Ports, func(p corev1.ContainerPort) bool {
		if p.Protocol != corev1.ProtocolTCP || p.ContainerPort != backendPort {
			return false
		}
		if port.TargetPort.StrVal != "" {
			return p.Name == port.TargetPort.StrVal
		}
		targetPort := port.TargetPort.IntVal
		if targetPort == 0 {
			targetPort = port.Port
		}
		return p.ContainerPort == targetPort
	}) {
		return healthBackend{}, fmt.Errorf("Service backend port does not match container %s in Pod %s/%s", workload.container, namespace, pod.Name)
	}
	containerIndex := slices.IndexFunc(pod.Status.ContainerStatuses, func(c corev1.ContainerStatus) bool {
		return c.Name == workload.container && c.Ready && c.State.Running != nil && !c.State.Running.StartedAt.IsZero()
	})
	if containerIndex < 0 {
		return healthBackend{}, fmt.Errorf("Pod %s/%s does not have a ready container %s with a known start time", namespace, pod.Name, workload.container)
	}
	container := pod.Status.ContainerStatuses[containerIndex]
	return healthBackend{pod: pod, container: container, servicePort: port, podPort: backendPort}, nil
}

func hasHealthController(obj metav1.Object, apiVersion, kind string, uid types.UID) bool {
	ref := metav1.GetControllerOf(obj)
	return ref != nil && ref.APIVersion == apiVersion && ref.Kind == kind && ref.UID == uid
}

func healthServingPod(list discoveryv1.EndpointSliceList, service *corev1.Service, portName, namespace string) (corev1.ObjectReference, []string, int32, error) {
	var podRef corev1.ObjectReference
	var addresses []string
	var backendPort int32
	for _, slice := range list.Items {
		portIndex := slices.IndexFunc(slice.Ports, func(port discoveryv1.EndpointPort) bool {
			name := ""
			if port.Name != nil {
				name = *port.Name
			}
			return name == portName && port.Port != nil && *port.Port > 0 &&
				port.Protocol != nil && *port.Protocol == corev1.ProtocolTCP
		})
		if portIndex < 0 {
			continue
		}
		port := *slice.Ports[portIndex].Port
		for _, endpoint := range slice.Endpoints {
			if endpoint.Conditions.Ready != nil && !*endpoint.Conditions.Ready {
				continue
			}
			if slice.Labels[discoveryv1.LabelServiceName] != service.Name ||
				!hasHealthController(&slice, "v1", "Service", service.UID) ||
				endpoint.Conditions.Ready == nil ||
				(endpoint.Conditions.Serving != nil && !*endpoint.Conditions.Serving) ||
				(endpoint.Conditions.Terminating != nil && *endpoint.Conditions.Terminating) {
				return podRef, nil, 0, fmt.Errorf("Service %s/%s has an unverified ready endpoint", namespace, service.Name)
			}
			ref := endpoint.TargetRef
			if ref == nil || ref.Kind != "Pod" || ref.Namespace != namespace || ref.Name == "" || ref.UID == "" ||
				len(endpoint.Addresses) == 0 ||
				(podRef.UID != "" && (podRef.UID != ref.UID || podRef.Name != ref.Name || backendPort != port)) {
				return podRef, nil, 0, fmt.Errorf("Service %s/%s does not have a single verified Pod backend", namespace, service.Name)
			}
			podRef = *ref
			backendPort = port
			addresses = append(addresses, endpoint.Addresses...)
		}
	}
	if podRef.UID == "" {
		return podRef, nil, 0, fmt.Errorf("Service %s/%s has no ready Pod backend", namespace, service.Name)
	}
	return podRef, addresses, backendPort, nil
}

func metricsRuntimeImageMatches(imageID, os, arch string) bool {
	// A CRI may report a bare digest or a repository-qualified pullable image ID.
	// Accept only an exact digest from the pinned index or its verified platform manifest.
	imageID = healthRuntimeImageID(imageID)
	indexDigest := strings.TrimPrefix(metricsPatch, metricsImage+"@")
	digest := strings.TrimPrefix(imageID, metricsImage+"@")
	if digest == indexDigest {
		return true
	}
	if os != "linux" {
		return false
	}
	switch arch {
	case "arm64":
		return digest == "sha256:9ece07f21cfaf3c2398bd4e0de1f127cfad23ec40d29ceffd8323b4f34744eb8"
	case "amd64":
		return digest == "sha256:6231fb0a1ffab76c92ab880f51a0d11b290f688373647bcedff85af025dfd8a9"
	default:
		return false
	}
}

func healthRuntimeImageID(imageID string) string {
	for _, prefix := range []string{"docker-pullable://", "docker://", "containerd://", "cri-o://"} {
		if strings.HasPrefix(imageID, prefix) {
			return strings.TrimPrefix(imageID, prefix)
		}
	}
	return imageID
}
