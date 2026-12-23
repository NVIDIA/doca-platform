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

package apivalidation_test

import (
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("DPUCluster IP family validation", func() {
	const (
		ipv4VIP = "10.0.110.200"
		ipv6VIP = "fd00:10:110::200"
		ipv6Svc = "fd00:10:96::/108"
		ipv4Svc = "10.96.0.0/16"
	)
	var testNs *corev1.Namespace

	BeforeEach(func() {
		testNs = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-dpucluster-ipfamily-"}}
		Expect(testClient.Create(ctx, testNs)).To(Succeed())
		DeferCleanup(testClient.Delete, ctx, testNs)
	})

	// cluster returns a kamaji DPUCluster with Keepalived, the Service ranges and the VIPs given
	// ("" leaves one out). create puts it in the test namespace.
	cluster := func(name, serviceCIDRv6, serviceCIDR, vip, vipv6 string) *provisioningv1.DPUCluster {
		return &provisioningv1.DPUCluster{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: provisioningv1.DPUClusterSpec{
				Type:          string(provisioningv1.KamajiCluster),
				ServiceCIDRv6: serviceCIDRv6,
				ServiceCIDR:   serviceCIDR,
				ClusterEndpoint: &provisioningv1.ClusterEndpointSpec{
					Keepalived: &provisioningv1.KeepalivedSpec{
						VIP:             vip,
						VIPv6:           vipv6,
						VirtualRouterID: 126,
						Interface:       "br0",
					},
				},
			},
		}
	}
	// create creates obj in the test namespace and expects errorMessage, or success when it is
	// empty.
	create := func(obj *provisioningv1.DPUCluster, errorMessage string) {
		GinkgoHelper()
		obj.Namespace = testNs.Name
		err := testClient.Create(ctx, obj)
		if errorMessage == "" {
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(testClient.Delete, ctx, obj)
			return
		}
		Expect(err).To(MatchError(ContainSubstring(errorMessage)))
	}
	// update applies change to a fresh copy of obj and expects errorMessage, or success when it is
	// empty.
	update := func(obj *provisioningv1.DPUCluster, change func(*provisioningv1.DPUCluster), errorMessage string) {
		GinkgoHelper()
		fetched := &provisioningv1.DPUCluster{}
		Expect(testClient.Get(ctx, client.ObjectKeyFromObject(obj), fetched)).To(Succeed())
		change(fetched)
		err := testClient.Update(ctx, fetched)
		if errorMessage == "" {
			Expect(err).NotTo(HaveOccurred())
			return
		}
		Expect(err).To(MatchError(ContainSubstring(errorMessage)))
	}

	DescribeTable("takes the family from the Service ranges and requires its VIPs",
		func(obj *provisioningv1.DPUCluster, errorMessage string) {
			create(obj, errorMessage)
		},
		Entry("IPv4 with vip", cluster("fam-ipv4", "", "", ipv4VIP, ""), ""),
		Entry("IPv4 without vip", cluster("fam-ipv4-no-vip", "", "", "", ""), "IPv4 and DualStack DPU clusters require keepalived.vip"),
		Entry("IPv4 with vipv6", cluster("fam-ipv4-vipv6", "", "", ipv4VIP, ipv6VIP),
			"keepalived.vipv6 is only allowed for IPv6 and DualStack DPU clusters, which set serviceCIDRv6"),
		Entry("IPv6 with vipv6", cluster("fam-ipv6", ipv6Svc, "", "", ipv6VIP), ""),
		Entry("IPv6 without vipv6", cluster("fam-ipv6-no-vipv6", ipv6Svc, "", "", ""), "IPv6 and DualStack DPU clusters require keepalived.vipv6"),
		Entry("IPv6 with vip", cluster("fam-ipv6-vip", ipv6Svc, "", ipv4VIP, ipv6VIP), "keepalived.vip is only allowed for IPv4 and DualStack DPU clusters"),
		Entry("DualStack with both ranges and both VIPs", cluster("fam-dual", ipv6Svc, ipv4Svc, ipv4VIP, ipv6VIP), ""),
		Entry("DualStack without vip", cluster("fam-dual-no-vip", ipv6Svc, ipv4Svc, "", ipv6VIP), "IPv4 and DualStack DPU clusters require keepalived.vip"),
		Entry("DualStack without vipv6", cluster("fam-dual-no-vipv6", ipv6Svc, ipv4Svc, ipv4VIP, ""), "IPv6 and DualStack DPU clusters require keepalived.vipv6"),
		Entry("IPv4 with its own serviceCIDR", cluster("fam-v4-range", "", ipv4Svc, ipv4VIP, ""), ""),
	)

	It("asks for no VIP when the cluster has no Keepalived", func() {
		obj := cluster("fam-ipv6-static", ipv6Svc, "", "", "")
		obj.Spec.Type = string(provisioningv1.StaticCluster)
		obj.Spec.ClusterEndpoint = nil
		create(obj, "")
	})

	DescribeTable("checks the Service ranges and vipv6",
		func(obj *provisioningv1.DPUCluster, errorMessage string) {
			create(obj, errorMessage)
		},
		Entry("a /120 IPv6 range", cluster("form-v6-120", "fd00:10:96::/120", "", "", ipv6VIP), ""),
		Entry("an IPv6 range with host bits", cluster("form-v6-host", "fd00:10:96::1/108", "", "", ipv6VIP),
			"serviceCIDRv6 must be a canonical IPv6 CIDR with no host bits, /108 to /120"),
		Entry("an IPv6 range larger than /108", cluster("form-v6-64", "fd00:10:96::/64", "", "", ipv6VIP),
			"serviceCIDRv6 must be a canonical IPv6 CIDR with no host bits, /108 to /120"),
		Entry("an IPv6 range that isn't canonical", cluster("form-v6-case", "FD00:10:96::/108", "", "", ipv6VIP),
			"serviceCIDRv6 must be a canonical IPv6 CIDR with no host bits, /108 to /120"),
		Entry("an IPv4 range as serviceCIDRv6", cluster("form-v6-v4", ipv4Svc, "", "", ipv6VIP),
			"serviceCIDRv6 must be a canonical IPv6 CIDR with no host bits, /108 to /120"),
		Entry("an IPv4 range larger than /12", cluster("form-v4-8", ipv6Svc, "10.0.0.0/8", ipv4VIP, ipv6VIP),
			"serviceCIDR must be a canonical IPv4 CIDR with no host bits, /12 to /24"),
		Entry("an IPv4 range with host bits", cluster("form-v4-host", ipv6Svc, "10.96.0.1/16", ipv4VIP, ipv6VIP),
			"serviceCIDR must be a canonical IPv4 CIDR with no host bits, /12 to /24"),
		Entry("an IPv4 range larger than /12 in an IPv4 cluster", cluster("form-v4-only-8", "", "10.0.0.0/8", ipv4VIP, ""),
			"serviceCIDR must be a canonical IPv4 CIDR with no host bits, /12 to /24"),
		Entry("an IPv4 address as vipv6", cluster("form-vip6-v4", ipv6Svc, "", "", "10.0.110.201"),
			"vipv6 must be a canonical global or unique-local IPv6 address"),
		Entry("a link-local vipv6", cluster("form-vip6-ll", ipv6Svc, "", "", "fe80::200"),
			"vipv6 must be a canonical global or unique-local IPv6 address"),
		Entry("a vipv6 that isn't canonical", cluster("form-vip6-long", ipv6Svc, "", "", "fd00:10:110:0:0:0:0:200"),
			"vipv6 must be a canonical global or unique-local IPv6 address"),
	)

	DescribeTable("checks the length of vip, even when a client sends an empty one",
		func(vip, errorMessage string) {
			obj := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": provisioningv1.GroupVersion.String(),
				"kind":       "DPUCluster",
				"metadata":   map[string]interface{}{"generateName": "form-vip-", "namespace": testNs.Name},
				"spec": map[string]interface{}{
					"type":     string(provisioningv1.KamajiCluster),
					"maxNodes": int64(10),
					"clusterEndpoint": map[string]interface{}{"keepalived": map[string]interface{}{
						"vip": vip, "virtualRouterID": int64(126), "interface": "br0",
					}},
				},
			}}
			Expect(testClient.Create(ctx, obj)).To(MatchError(ContainSubstring(errorMessage)))
		},
		Entry("an empty vip", "", "at least 1 chars long"),
		Entry("a vip longer than an IPv4 address", "10.0.110.2000000", "Too long"),
	)

	Context("after create", func() {
		It("keeps the Service ranges", func() {
			obj := cluster("imm-ranges", ipv6Svc, "", "", ipv6VIP)
			create(obj, "")
			update(obj, func(c *provisioningv1.DPUCluster) { c.Spec.ServiceCIDRv6 = "fd00:10:97::/108" }, "serviceCIDRv6 is immutable")
			update(obj, func(c *provisioningv1.DPUCluster) { c.Spec.ServiceCIDR = ipv4Svc }, "serviceCIDR is immutable")
		})

		It("keeps the family", func() {
			ipv4 := cluster("imm-ipv4-to-ipv6", "", "", ipv4VIP, "")
			create(ipv4, "")
			update(ipv4, func(c *provisioningv1.DPUCluster) { c.Spec.ServiceCIDRv6 = ipv6Svc }, "serviceCIDRv6 is immutable")
			update(ipv4, func(c *provisioningv1.DPUCluster) { c.Spec.ServiceCIDR = ipv4Svc }, "serviceCIDR is immutable")

			dual := cluster("imm-dual-to-ipv6", ipv6Svc, ipv4Svc, ipv4VIP, ipv6VIP)
			create(dual, "")
			update(dual, func(c *provisioningv1.DPUCluster) { c.Spec.ServiceCIDR = "" }, "serviceCIDR is immutable")
		})

		It("keeps the VIPs of IPv6 and DualStack clusters", func() {
			dual := cluster("imm-vip", ipv6Svc, ipv4Svc, ipv4VIP, ipv6VIP)
			create(dual, "")
			update(dual, func(c *provisioningv1.DPUCluster) { c.Spec.ClusterEndpoint.Keepalived.VIP = "10.0.110.201" }, "vip is immutable")

			ipv6 := cluster("imm-vipv6", ipv6Svc, "", "", ipv6VIP)
			create(ipv6, "")
			update(ipv6, func(c *provisioningv1.DPUCluster) { c.Spec.ClusterEndpoint.Keepalived.VIPv6 = "fd00:10:110::201" }, "vipv6 is immutable")
		})

		It("doesn't let Keepalived be added to or removed from IPv6 and DualStack clusters", func() {
			withKeepalived := cluster("imm-keepalived", ipv6Svc, "", "", ipv6VIP)
			create(withKeepalived, "")
			update(withKeepalived, func(c *provisioningv1.DPUCluster) { c.Spec.ClusterEndpoint = nil },
				"clusterEndpoint.keepalived can't be added or removed after the DPUCluster is created")

			without := cluster("imm-no-keepalived", ipv6Svc, "", "", "")
			without.Spec.Type = string(provisioningv1.StaticCluster)
			without.Spec.ClusterEndpoint = nil
			create(without, "")
			update(without, func(c *provisioningv1.DPUCluster) {
				c.Spec.ClusterEndpoint = &provisioningv1.ClusterEndpointSpec{Keepalived: &provisioningv1.KeepalivedSpec{
					VIPv6:           ipv6VIP,
					VirtualRouterID: 126,
					Interface:       "br0",
				}}
			}, "clusterEndpoint.keepalived can't be added or removed after the DPUCluster is created")
		})

		It("leaves the VIP and Keepalived of IPv4 clusters as in earlier releases", func() {
			obj := cluster("imm-ipv4", "", "", ipv4VIP, "")
			create(obj, "")
			update(obj, func(c *provisioningv1.DPUCluster) { c.Spec.ClusterEndpoint.Keepalived.VIP = "10.0.110.201" }, "")
			update(obj, func(c *provisioningv1.DPUCluster) { c.Spec.ClusterEndpoint = nil }, "")
			// As in earlier releases, Keepalived added to an IPv4 cluster needs its vip.
			update(obj, func(c *provisioningv1.DPUCluster) {
				c.Spec.ClusterEndpoint = &provisioningv1.ClusterEndpointSpec{Keepalived: &provisioningv1.KeepalivedSpec{
					VirtualRouterID: 126,
					Interface:       "br0",
				}}
			}, "IPv4 and DualStack DPU clusters require keepalived.vip")
			update(obj, func(c *provisioningv1.DPUCluster) {
				c.Spec.ClusterEndpoint = &provisioningv1.ClusterEndpointSpec{Keepalived: &provisioningv1.KeepalivedSpec{
					VIP:             ipv4VIP,
					VirtualRouterID: 126,
					Interface:       "br0",
				}}
			}, "")
		})

		It("still accepts other changes", func() {
			obj := cluster("imm-other", ipv6Svc, ipv4Svc, ipv4VIP, ipv6VIP)
			create(obj, "")
			update(obj, func(c *provisioningv1.DPUCluster) { c.Spec.MaxNodes = 10 }, "")
		})
	})
})
