/*
Copyright 2024 NVIDIA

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

package controller

import (
	"context"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
)

var _ = Describe("DPUCluster", func() {

	const (
		DefaultNode = "dpf-provisioning-dpucluster-controller-node-test"
	)

	var (
		testNS   *corev1.Namespace
		testNode *corev1.Node
	)

	var getObjKey = func(obj *provisioningv1.DPUCluster) types.NamespacedName {
		return types.NamespacedName{
			Name:      obj.Name,
			Namespace: obj.Namespace,
		}
	}

	var createObj = func(name string) *provisioningv1.DPUCluster {
		return &provisioningv1.DPUCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: testNS.Name,
			},
			Spec:   provisioningv1.DPUClusterSpec{},
			Status: provisioningv1.DPUClusterStatus{},
		}
	}

	var createNode = func(ctx context.Context, name string, labels map[string]string) *corev1.Node {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
		Expect(k8sClient.Create(ctx, node)).NotTo(HaveOccurred())
		return node
	}

	BeforeEach(func() {
		By("creating the namespace")
		// Notes:
		// 1. Namespace usage limitation:
		// EnvTest does not support namespace deletion. Deleting a namespace will seem to succeed,
		// but the namespace will just be put in a Terminating state, and never actually be reclaimed.
		// See: https://book.kubebuilder.io/reference/envtest.html#namespace-usage-limitation
		// 2. the value in GenerateName is not defined as a constant intentionally,
		// because it shouldn't be referenced directly.
		// 3. testNS is the only way to reference the namespace in the test.
		// 4. always create a new namespace for each test, never reuse an existing namespace
		testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "dpucluster-controller-test"}}
		Eventually(func() error {
			return k8sClient.Create(ctx, testNS)
		}).WithTimeout(10 * time.Second).Should(Succeed())

		By("creating the node")
		testNode = createNode(ctx, DefaultNode, make(map[string]string))
	})

	AfterEach(func() {
		By("deleting the namespace")
		Expect(k8sClient.Delete(ctx, testNS)).To(Succeed())

		By("Cleaning the node")
		Expect(k8sClient.Delete(ctx, testNode)).To(Succeed())
	})

	Context("obj test context", func() {
		ctx := context.Background()

		It("create and destroy", func() {
			By("creating the obj")
			obj := createObj("obj-dpucluster")
			obj.Spec.Type = "static"
			obj.Spec.MaxNodes = 10
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			objFetched := &provisioningv1.DPUCluster{}

			By("checking the finalizer")
			Eventually(func(g Gomega) []string {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				return objFetched.Finalizers
			}).WithTimeout(10 * time.Second).Should(ConsistOf([]string{provisioningv1.FinalizerInternalCleanUp}))
			time.Sleep(10 * time.Second)
		})

		It("create from yaml", func() {
			yml := []byte(`
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUCluster
metadata:
  name: dpucluster-1
  namespace: default
spec:
  maxNodes: 10
  type: static
  clusterEndpoint:
    keepalived:
      vip: 10.10.10.10
      virtualRouterID: 1
      interface: br-dpu
`)
			obj := &provisioningv1.DPUCluster{}
			err := yaml.UnmarshalStrict(yml, obj)
			Expect(err).To(Succeed())
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			objFetched := &provisioningv1.DPUCluster{}

			By("checking the finalizer")
			Eventually(func(g Gomega) []string {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				return objFetched.Finalizers
			}).WithTimeout(10 * time.Second).Should(ConsistOf([]string{provisioningv1.FinalizerInternalCleanUp}))
		})

		DescribeTable("sets status.ipFamilies from the Service ranges",
			func(name, clusterType, serviceCIDRv6, serviceCIDR string, policy operatorv1.IPFamilyPolicy, want []corev1.IPFamily) {
				useIPFamilyPolicy(policy)
				obj := createObj("obj-dpucluster-families-" + name)
				obj.Spec.Type = clusterType
				obj.Spec.MaxNodes = 10
				obj.Spec.ServiceCIDRv6 = serviceCIDRv6
				obj.Spec.ServiceCIDR = serviceCIDR
				Expect(k8sClient.Create(ctx, obj)).To(Succeed())
				DeferCleanup(k8sClient.Delete, ctx, obj)

				objFetched := &provisioningv1.DPUCluster{}
				Eventually(func(g Gomega) []corev1.IPFamily {
					g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
					return objFetched.Status.IPFamilies
				}).WithTimeout(10 * time.Second).Should(Equal(want))
			},
			Entry("IPv4 on a static cluster", "static", "static", "", "", operatorv1.IPFamilyPolicyIPv4,
				[]corev1.IPFamily{corev1.IPv4Protocol}),
			Entry("IPv4 on a kamaji cluster", "kamaji", "kamaji", "", "", operatorv1.IPFamilyPolicyIPv4,
				[]corev1.IPFamily{corev1.IPv4Protocol}),
			Entry("IPv6", "ipv6", "static", "fd00:10:96::/108", "", operatorv1.IPFamilyPolicyIPv6,
				[]corev1.IPFamily{corev1.IPv6Protocol}),
			Entry("DualStack, IPv6 first", "dualstack", "static", "fd00:10:96::/108", "10.96.0.0/16", operatorv1.IPFamilyPolicyDualStack,
				[]corev1.IPFamily{corev1.IPv6Protocol, corev1.IPv4Protocol}),
		)

		It("sets status.ipFamilies on a cluster whose status doesn't have it, as after an upgrade", func() {
			obj := createObj("obj-dpucluster-families-upgrade")
			obj.Spec.Type = "static"
			obj.Spec.MaxNodes = 10
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			objFetched := &provisioningv1.DPUCluster{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(objFetched.Status.IPFamilies).NotTo(BeEmpty())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("removing status.ipFamilies, as a status written by the previous release has none")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				objFetched.Status.IPFamilies = nil
				g.Expect(k8sClient.Status().Update(ctx, objFetched)).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			Eventually(func(g Gomega) []corev1.IPFamily {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				return objFetched.Status.IPFamilies
			}).WithTimeout(10 * time.Second).Should(Equal([]corev1.IPFamily{corev1.IPv4Protocol}))
		})
	})
})
