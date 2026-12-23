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

package nvidia

import (
	"errors"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	testutils "github.com/nvidia/doca-platform/test/utils"
	kamajiv1 "github.com/nvidia/doca-platform/third_party/forked/github.com/clastix/kamaji/api/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("Kamaji Handler - EndpointReady", func() {
	// endpointCluster returns a kamaji DPUCluster of the families the Service ranges give, with
	// Keepalived and the VIPs those families need.
	endpointCluster := func(namespace, name, serviceCIDRv6, serviceCIDR, vip, vipv6 string) *provisioningv1.DPUCluster {
		return &provisioningv1.DPUCluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: provisioningv1.DPUClusterSpec{
				Type:          string(provisioningv1.KamajiCluster),
				MaxNodes:      100,
				ServiceCIDRv6: serviceCIDRv6,
				ServiceCIDR:   serviceCIDR,
				ClusterEndpoint: &provisioningv1.ClusterEndpointSpec{Keepalived: &provisioningv1.KeepalivedSpec{
					VIP:             vip,
					VIPv6:           vipv6,
					VirtualRouterID: 126,
					Interface:       "br0",
				}},
			},
		}
	}

	// The test API server serves IPv4 only, as a management cluster without IPv6 does.
	DescribeTable("reports FamilyUnavailable when the management cluster can't serve a new cluster's families",
		func(serviceCIDR, vip, wantMessage string) {
			testNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
			Expect(k8sClient.Create(ctx, testNS)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, testNS)
			dc := endpointCluster(testNS.Name, "endpoint-cluster", "fd00:10:96::/108", serviceCIDR, vip, "fd00:10:110::200")
			Expect(k8sClient.Create(ctx, dc)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, k8sClient, dc)
			handler := &clusterHandler{
				Client:           k8sClient,
				Scheme:           scheme.Scheme,
				requeueScheduler: &noopRequeueScheduler{},
			}

			_, conds, err := handler.ReconcileCluster(ctx, dc)

			By("Verifying the reconcile fails, so it is retried until the families are served")
			Expect(err).To(HaveOccurred())
			cond := meta.FindStatusCondition(conds, string(provisioningv1.ConditionEndpointReady))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(provisioningv1.ReasonFamilyUnavailable))
			Expect(cond.Message).To(ContainSubstring(wantMessage))

			By("Verifying the cluster gets no API Service, no ConfigMaps and no control plane")
			key := client.ObjectKeyFromObject(dc)
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Service{}))).To(BeTrue())
			for _, suffix := range []string{"-audit-policy", "-eventratelimit"} {
				cmKey := client.ObjectKey{Namespace: dc.Namespace, Name: kamajiTCPName(dc).Name + suffix}
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, cmKey, &corev1.ConfigMap{}))).To(BeTrue())
			}
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &kamajiv1.TenantControlPlane{}))).To(BeTrue())
		},
		Entry("IPv6", "", "",
			`the management cluster doesn't serve the IP families [IPv6] of this DPU cluster: Service "endpoint-cluster" is invalid: spec.ipFamilies[0]: Invalid value: "IPv6": not configured on this cluster`),
		Entry("DualStack", "10.97.0.0/16", "10.0.110.200", "this cluster is not configured for dual-stack services"),
	)

	Context("endpointReadyCondition", func() {
		// handlerWith returns a handler whose client holds objs.
		handlerWith := func(objs ...client.Object) *clusterHandler {
			return &clusterHandler{Client: fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objs...).Build()}
		}
		ipv6 := func() *provisioningv1.DPUCluster {
			return endpointCluster("ns", "c", "fd00:10:96::/108", "", "", "fd00:10:110::200")
		}

		It("is True once the cluster's API Service exists", func() {
			dc := ipv6()
			svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: dc.Name, Namespace: dc.Namespace}}

			cond := handlerWith(svc).endpointReadyCondition(ctx, dc, nil)

			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal("FamiliesServed"))
		})

		It("stays as it is after another failure before the Service exists", func() {
			Expect(handlerWith().endpointReadyCondition(ctx, ipv6(), errors.New("timeout"))).To(BeNil())
		})

		It("is True on an IPv4 cluster once its API Service exists", func() {
			dc := endpointCluster("ns", "c", "", "", "10.0.110.200", "")
			svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: dc.Name, Namespace: dc.Namespace}}

			cond := handlerWith(svc).endpointReadyCondition(ctx, dc, nil)

			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal("FamiliesServed"))
			Expect(handlerWith().endpointReadyCondition(ctx, dc, nil)).To(BeNil())
		})
	})

	DescribeTable("isFamilyNotServed",
		func(err error, want bool) {
			Expect(isFamilyNotServed(err)).To(Equal(want))
		},
		Entry("a family the cluster isn't configured for", invalidService(field.NewPath("spec", "ipFamilies").Index(0)), true),
		Entry("a cluster that isn't dual-stack", invalidService(field.NewPath("spec", "ipFamilyPolicy")), true),
		Entry("another invalid field", invalidService(field.NewPath("spec", "ports").Index(0)), false),
		Entry("an error that isn't Invalid", apierrors.NewNotFound(schema.GroupResource{Resource: "services"}, "c"), false),
		Entry("no error", nil, false),
	)
})

// invalidService returns the error the API server gives for a Service with an invalid value at path.
func invalidService(path *field.Path) error {
	return apierrors.NewInvalid(schema.GroupKind{Kind: "Service"}, "c", field.ErrorList{
		field.Invalid(path, "IPv6", "not configured on this cluster"),
	})
}
