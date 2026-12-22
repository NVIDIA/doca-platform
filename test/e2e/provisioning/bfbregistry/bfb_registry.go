/*
Copyright 2026 NVIDIA

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package bfbregistry

import (
	"context"
	"path/filepath"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	registryreport "github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	"github.com/nvidia/doca-platform/test/utils/netutils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const registryContainerName = "bfb-registry"

// DPUArtifact identifies one per-DPU artifact to verify after DPU deletion.
type DPUArtifact struct {
	dpuName string
	path    string
}

// ValidateProvisioningImageOnRegistryReplicas verifies that every registry replica has the BFB or
// BlueFieldSoftware OS image before any DPU starts provisioning. In the node-local layout, it also
// verifies the ready report written by each registry-agent.
func ValidateProvisioningImageOnRegistryReplicas(
	ctx context.Context,
	c client.Client,
	restClient *rest.RESTClient,
	restConfig *rest.Config,
	namespace string,
	bfb *provisioningv1.BFB,
	bfs *provisioningv1.BlueFieldSoftware,
) {
	Expect(bfb == nil).NotTo(Equal(bfs == nil), "exactly one provisioning image must be set")
	By("Verifying the provisioning image on every BFB registry replica")
	Eventually(func(g Gomega) {
		pods := listBFBRegistryPods(ctx, g, c, namespace)

		if bfb != nil {
			current := &provisioningv1.BFB{}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(bfb), current)).To(Succeed())
			g.Expect(current.Status.FileName).NotTo(BeEmpty())
			for i := range pods {
				pod := &pods[i]
				expectFileInRegistryPod(g, restClient, restConfig, pod,
					filepath.Join("/bfb", current.Status.FileName))
				if podHasContainer(pod, "registry-agent") {
					expectReadyBFBRegistryReport(g, pod, current)
				}
			}
			return
		}

		current := &provisioningv1.BlueFieldSoftware{}
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(bfs), current)).To(Succeed())
		g.Expect(current.Status.DownloadedComponents.OsIso).NotTo(BeEmpty())
		for i := range pods {
			pod := &pods[i]
			expectFileInRegistryPod(
				g, restClient, restConfig, pod, current.Status.DownloadedComponents.OsIso)
			if podHasContainer(pod, "registry-agent") {
				expectReadyBlueFieldSoftwareRegistryReport(g, pod, current)
			}
		}
	}).WithTimeout(2 * time.Minute).WithPolling(time.Second).Should(Succeed())
}

// CollectDPUArtifacts records the per-DPU artifacts that must be removed with their DPUs.
func CollectDPUArtifacts(ctx context.Context, c client.Client) []DPUArtifact {
	dpus := &provisioningv1.DPUList{}
	Expect(c.List(ctx, dpus)).To(Succeed())
	Expect(dpus.Items).NotTo(BeEmpty(), "no DPU objects found")

	artifacts := make([]DPUArtifact, 0, len(dpus.Items))
	for i := range dpus.Items {
		dpu := &dpus.Items[i]
		Expect(dpu.Status.BFCFGFile).NotTo(BeEmpty(), "DPU %s has no per-DPU artifact path", dpu.Name)
		artifactPath := dpu.Status.BFCFGFile
		if dpu.Status.DPUType == provisioningv1.DPUTypeBlueField4 {
			artifactPath = filepath.Dir(artifactPath)
		}
		artifacts = append(artifacts, DPUArtifact{dpuName: dpu.Name, path: artifactPath})
	}
	return artifacts
}

// ValidateDPUArtifactsRemoved verifies that DPU deletion removes its private artifacts from every
// registry replica.
func ValidateDPUArtifactsRemoved(
	ctx context.Context,
	c client.Client,
	restClient *rest.RESTClient,
	restConfig *rest.Config,
	namespace string,
	artifacts []DPUArtifact,
) {
	By("Verifying per-DPU files are removed from every BFB registry replica")
	Eventually(func(g Gomega) {
		pods := listBFBRegistryPods(ctx, g, c, namespace)
		for i := range pods {
			pod := &pods[i]
			for _, artifact := range artifacts {
				output, err := netutils.ExecInContainerOnce(
					restClient,
					restConfig,
					pod.Namespace,
					pod.Name,
					registryContainerName,
					[]string{"test", "!", "-e", artifact.path},
				)
				g.Expect(err).NotTo(HaveOccurred(),
					"DPU %s artifact %s still exists in registry Pod %s: %s",
					artifact.dpuName, artifact.path, pod.Name, output)
			}
		}
	}).WithTimeout(2 * time.Minute).WithPolling(time.Second).Should(Succeed())
}

func listBFBRegistryPods(
	ctx context.Context,
	g Gomega,
	c client.Client,
	namespace string,
) []corev1.Pod {
	daemonSet := &appsv1.DaemonSet{}
	g.Expect(c.Get(ctx, client.ObjectKey{
		Namespace: namespace,
		Name:      "bfb-registry",
	}, daemonSet)).To(Succeed())
	g.Expect(daemonSet.Status.DesiredNumberScheduled).To(BeNumerically(">", 0))
	g.Expect(daemonSet.Status.NumberReady).To(Equal(daemonSet.Status.DesiredNumberScheduled))

	pods := &corev1.PodList{}
	g.Expect(c.List(
		ctx,
		pods,
		client.InNamespace(namespace),
		client.MatchingLabels{"dpu.nvidia.com/component": "bfb-registry"},
	)).To(Succeed())
	g.Expect(pods.Items).To(HaveLen(int(daemonSet.Status.DesiredNumberScheduled)))
	return pods.Items
}

func expectFileInRegistryPod(
	g Gomega,
	restClient *rest.RESTClient,
	restConfig *rest.Config,
	pod *corev1.Pod,
	path string,
) {
	output, err := netutils.ExecInContainerOnce(
		restClient,
		restConfig,
		pod.Namespace,
		pod.Name,
		registryContainerName,
		[]string{"test", "-f", path},
	)
	g.Expect(err).NotTo(HaveOccurred(), "file %s is missing from registry Pod %s: %s", path, pod.Name, output)
}

func expectReadyBFBRegistryReport(g Gomega, pod *corev1.Pod, bfb *provisioningv1.BFB) {
	report, err := registryreport.GetBFBAnnotation(pod, bfb.UID)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(report).NotTo(BeNil(), "registry Pod %s has no report for BFB %s", pod.Name, bfb.Name)
	if report == nil {
		return
	}
	g.Expect(report.State).To(Equal(registryreport.FileStateReady))
	g.Expect(report.FileName).To(Equal(bfb.Status.FileName))
}

func expectReadyBlueFieldSoftwareRegistryReport(
	g Gomega,
	pod *corev1.Pod,
	bfs *provisioningv1.BlueFieldSoftware,
) {
	report, err := registryreport.GetBlueFieldSoftwareAnnotation(pod, bfs.UID)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(report).NotTo(BeNil(), "registry Pod %s has no report for BlueFieldSoftware %s", pod.Name, bfs.Name)
	if report == nil {
		return
	}
	g.Expect(report.HasReadyComponents(registryreport.BlueFieldSoftwareComponentOSISO)).To(BeTrue(),
		"OS ISO is not ready on registry Pod %s", pod.Name)
	g.Expect(report.Components).NotTo(BeEmpty())
	for component, status := range report.Components {
		g.Expect(status.State).To(Equal(registryreport.FileStateReady),
			"component %s is not ready on registry Pod %s", component, pod.Name)
	}
}

func podHasContainer(pod *corev1.Pod, name string) bool {
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == name {
			return true
		}
	}
	return false
}
