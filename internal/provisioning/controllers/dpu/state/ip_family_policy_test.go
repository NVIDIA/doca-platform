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

package state_test

import (
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

var _ = Describe("StampIPFamilyPolicy", func() {
	const (
		dpuName        = "dpu-ip-family-policy-test"
		dpuClusterName = "dpu-cluster-ip-family-policy-test"
	)

	// readyDPU returns a DPU past Initializing, assigned to the test DPU cluster.
	readyDPU := func() *provisioningv1.DPU {
		dpu := dpuObj(dpuName)
		dpu.Spec.Cluster.Namespace = testNS.Name
		dpu.Spec.Cluster.Name = dpuClusterName
		dpu.Status.Phase = provisioningv1.DPUReady
		return dpu
	}

	// createCluster creates the test DPU cluster, reporting families when any are given.
	createCluster := func(families ...corev1.IPFamily) {
		GinkgoHelper()
		dpuCluster := &provisioningv1.DPUCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      dpuClusterName,
				Namespace: testNS.Name,
			},
			Spec: provisioningv1.DPUClusterSpec{
				Type:       string(provisioningv1.StaticCluster),
				Kubeconfig: dpuClusterName + "-admin-kubeconfig",
			},
		}
		createObject(dpuCluster)
		if len(families) > 0 {
			setDPUClusterFamilies(dpuCluster, families...)
		}
	}

	It("gives a DPU from before the field its cluster's family", func() {
		createCluster(corev1.IPv4Protocol)
		dpu := readyDPU()
		next := dpu.Status.DeepCopy()

		Expect(state.StampIPFamilyPolicy(ctx, k8sClient, dpu, next)).To(Succeed())
		Expect(next.IPFamilyPolicy).To(Equal(provisioningv1.IPFamilyPolicyIPv4))
	})

	It("leaves it unset while the cluster hasn't reported its families", func() {
		createCluster()
		dpu := readyDPU()
		next := dpu.Status.DeepCopy()

		Expect(state.StampIPFamilyPolicy(ctx, k8sClient, dpu, next)).To(Succeed())
		Expect(next.IPFamilyPolicy).To(BeEmpty())
	})

	It("leaves it unset for a DPU whose cluster is gone or that has no cluster", func() {
		dpu := readyDPU()
		next := dpu.Status.DeepCopy()
		Expect(state.StampIPFamilyPolicy(ctx, k8sClient, dpu, next)).To(Succeed())
		Expect(next.IPFamilyPolicy).To(BeEmpty())

		dpu.Spec.Cluster.Name = ""
		Expect(state.StampIPFamilyPolicy(ctx, k8sClient, dpu, next)).To(Succeed())
		Expect(next.IPFamilyPolicy).To(BeEmpty())
	})

	It("keeps the DPU's policy when the handler's status doesn't carry it", func() {
		createCluster(corev1.IPv4Protocol)
		dpu := readyDPU()
		dpu.Status.IPFamilyPolicy = provisioningv1.IPFamilyPolicyIPv6
		next := &provisioningv1.DPUStatus{Phase: provisioningv1.DPUReady}

		Expect(state.StampIPFamilyPolicy(ctx, k8sClient, dpu, next)).To(Succeed())
		Expect(next.IPFamilyPolicy).To(Equal(provisioningv1.IPFamilyPolicyIPv6))
	})

	It("doesn't stamp a DPU that is being deleted", func() {
		createCluster(corev1.IPv4Protocol)
		dpu := readyDPU()
		dpu.DeletionTimestamp = ptr.To(metav1.Now())
		next := dpu.Status.DeepCopy()

		Expect(state.StampIPFamilyPolicy(ctx, k8sClient, dpu, next)).To(Succeed())
		Expect(next.IPFamilyPolicy).To(BeEmpty())
	})
})
