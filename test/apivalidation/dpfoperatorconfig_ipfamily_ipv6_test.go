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
	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
)

// Example values for the IPv6 and DualStack cases. The IPv6 ones are unique-local addresses.
const (
	exampleVIPv6     = "fd00:10:110::10"
	exampleVIPv4     = "10.0.110.10"
	examplePodCIDRv6 = "fd00:10:244::/56"
	examplePodCIDR   = "10.244.0.0/16"
)

var _ = Describe("DPFOperatorConfig IP family validation with IPv6 and DualStack", func() {
	const (
		ipv4      = operatorv1.IPFamilyPolicyIPv4
		ipv6      = operatorv1.IPFamilyPolicyIPv6
		dualStack = operatorv1.IPFamilyPolicyDualStack

		zeroTrustMessage     = "ipFamilyPolicy IPv6 and DualStack require deploymentMode zero-trust"
		vipMessage           = "kubernetesAPIServerVIP must be a canonical global or private IPv4 address, or a DNS name"
		vipv6Message         = "kubernetesAPIServerVIPv6 must be a canonical global or unique-local IPv6 address, or a DNS name"
		vipv6NeededMessage   = "IPv6 and DualStack require kubernetesAPIServerVIPv6"
		changedFamilyMessage = "ipFamilyPolicy can't be changed after DPFOperatorConfig is created"
		changedCIDRv6Message = "podCIDRv6 is immutable in IPv6 and DualStack"
	)

	var testNs *corev1.Namespace

	BeforeEach(func() {
		testNs = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-ip-family-v6-"}}
		Expect(testClient.Create(ctx, testNs)).To(Succeed())
	})

	AfterEach(func() {
		selector := labels.SelectorFromSet(map[string]string{ipFamilyCleanupLabel: testNs.Name})
		Expect(testutils.CleanupWithLabelAndWait(ctx, testClient, selector, &operatorv1.DPFOperatorConfigList{})).To(Succeed())
		Expect(testClient.Delete(ctx, testNs)).To(Succeed())
	})

	DescribeTable("on create",
		func(policy operatorv1.IPFamilyPolicy, change func(*operatorv1.DPFOperatorConfig), errorMessage string) {
			config := ipFamilyConfig(testNs.Name, policy)
			change(config)
			createConfig(config, errorMessage)
		},
		Entry("accepts IPv6", ipv6, keepConfig, ""),
		Entry("accepts IPv6 with an IPv4 VIP for BMCs reached over IPv4", ipv6, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Overrides.KubernetesAPIServerVIP = ptr.To(exampleVIPv4)
		}, ""),
		Entry("accepts DualStack with an IPv4 VIP", dualStack, keepConfig, ""),
		Entry("accepts DualStack without an IPv4 VIP", dualStack, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Overrides.KubernetesAPIServerVIP = nil
		}, ""),
		Entry("accepts a DNS name as the IPv6 VIP", ipv6, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Overrides.KubernetesAPIServerVIPv6 = ptr.To("api.example.com")
		}, ""),
		Entry("rejects IPv6 in host-trusted mode", ipv6, toHostTrusted, zeroTrustMessage),
		Entry("rejects DualStack in host-trusted mode", dualStack, toHostTrusted, zeroTrustMessage),
		Entry("rejects an IPv6 address in kubernetesAPIServerVIP", ipv6, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Overrides.KubernetesAPIServerVIP = ptr.To(exampleVIPv6)
		}, vipMessage),
		Entry("rejects an IPv4 address in kubernetesAPIServerVIPv6", dualStack, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Overrides.KubernetesAPIServerVIPv6 = ptr.To(exampleVIPv4)
		}, vipv6Message),
		Entry("rejects IPv6 without a VIP", ipv6, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Overrides = nil
		}, vipv6NeededMessage),
		Entry("rejects DualStack with only the IPv4 VIP", dualStack, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Overrides.KubernetesAPIServerVIPv6 = nil
		}, vipv6NeededMessage),
		Entry("rejects an IPv6 VIP not in canonical form", ipv6, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Overrides.KubernetesAPIServerVIPv6 = ptr.To("FD00:10:110::10")
		}, vipv6Message),
		Entry("rejects a link-local VIP", ipv6, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Overrides.KubernetesAPIServerVIPv6 = ptr.To("fe80::10")
		}, vipv6Message),
		Entry("rejects the unspecified address as the VIP", ipv6, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Overrides.KubernetesAPIServerVIPv6 = ptr.To("::")
		}, vipv6Message),

		Entry("accepts an IPv6 spireServerAddress", ipv6, withSPIREServerAddress("[fd00:10:100::20]:8081"), ""),
		Entry("accepts an IPv6 spireServerAddress in uppercase hex", ipv6, withSPIREServerAddress("[FD00:10:100::20]:8081"), ""),
		Entry("accepts a DNS name as spireServerAddress with IPv6", ipv6, withSPIREServerAddress("spire-server.spire-system.svc:8081"), ""),
		Entry("accepts an IPv4 spireServerAddress with DualStack", dualStack, withSPIREServerAddress("10.0.100.20:8081"), ""),
		Entry("rejects an IPv4 spireServerAddress with IPv6", ipv6, withSPIREServerAddress("10.0.100.20:8081"),
			"an IPv4 spireServerAddress needs ipFamilyPolicy IPv4 or DualStack"),

		Entry("rejects IPv6 without flannel.podCIDRv6", ipv6, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Flannel = nil
		}, "IPv6 and DualStack require flannel.podCIDRv6"),
		Entry("rejects DualStack without flannel.podCIDR", dualStack, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Flannel.PodCIDR = nil
		}, "DualStack requires flannel.podCIDR"),
		Entry("rejects flannel.podCIDR with IPv6", ipv6, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Flannel.PodCIDR = ptr.To(examplePodCIDR)
		}, "flannel.podCIDR is only allowed for IPv4 and DualStack"),
		Entry("accepts a /48 podCIDRv6", ipv6, withPodCIDRv6("fd00:10::/48"), ""),
		Entry("accepts a /60 podCIDRv6", dualStack, withPodCIDRv6("fd00:10:244::/60"), ""),
		Entry("rejects a /64 podCIDRv6", ipv6, withPodCIDRv6("fd00:10:244::/64"), "podCIDRv6 must be /48 to /60"),
		Entry("rejects a podCIDRv6 with host bits", ipv6, withPodCIDRv6("fd00:10:244::1/56"),
			"podCIDRv6 must be a canonical IPv6 CIDR with no host bits"),
		Entry("accepts a controlPlaneMTU of 1350", ipv6, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Networking.ControlPlaneMTU = ptr.To(1350)
		}, ""),
		Entry("rejects a controlPlaneMTU below 1350", dualStack, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Networking.ControlPlaneMTU = ptr.To(1349)
		}, "controlPlaneMTU must be at least 1350"),

		Entry("accepts an IPv6 address in loadBalancerAddressv6", ipv6,
			withRegistry(&operatorv1.RegistryConfiguration{LoadBalancerAddressv6: ptr.To("https://[fd00:10:110::20]:30443")}), ""),
		Entry("accepts a DNS name in loadBalancerAddressv6", dualStack,
			withRegistry(&operatorv1.RegistryConfiguration{LoadBalancerAddressv6: ptr.To("https://lb.example.com")}), ""),
		Entry("accepts both load balancer addresses with DualStack", dualStack,
			withRegistry(&operatorv1.RegistryConfiguration{
				LoadBalancerAddress:   ptr.To("https://10.0.110.20:30443"),
				LoadBalancerAddressv6: ptr.To("https://[fd00:10:110::20]:30443"),
			}), ""),
		Entry("rejects an IPv4 address in loadBalancerAddressv6", ipv6,
			withRegistry(&operatorv1.RegistryConfiguration{LoadBalancerAddressv6: ptr.To("https://10.0.110.20:30443")}),
			"loadBalancerAddressv6 is for IPv6; put an IPv4 address in loadBalancerAddress"),
		Entry("rejects an IPv6 address in loadBalancerAddress with IPv6", ipv6,
			withRegistry(&operatorv1.RegistryConfiguration{LoadBalancerAddress: ptr.To("https://[fd00:10:110::20]:30443")}),
			"with ipFamilyPolicy IPv6 and DualStack, loadBalancerAddress is for IPv4 clients; put an IPv6 address in loadBalancerAddressv6"),
		Entry("rejects an IPv6 address after user info in loadBalancerAddress with DualStack", dualStack,
			withRegistry(&operatorv1.RegistryConfiguration{LoadBalancerAddress: ptr.To("https://user@[fd00:10:110::20]")}),
			"with ipFamilyPolicy IPv6 and DualStack, loadBalancerAddress is for IPv4 clients; put an IPv6 address in loadBalancerAddressv6"),
		Entry("accepts a DNS name in loadBalancerAddress with DualStack", dualStack,
			withRegistry(&operatorv1.RegistryConfiguration{LoadBalancerAddress: ptr.To("https://lb.example.com")}), ""),
	)

	DescribeTable("on update",
		func(from operatorv1.IPFamilyPolicy, change func(*operatorv1.DPFOperatorConfig), errorMessage string) {
			config := ipFamilyConfig(testNs.Name, from)
			createConfig(config, "")

			change(config)
			err := testClient.Update(ctx, config)
			if errorMessage == "" {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(MatchError(ContainSubstring(errorMessage)))
		},
		Entry("accepts a change that keeps IPv6", ipv6, func(c *operatorv1.DPFOperatorConfig) {
			c.Labels["changed"] = "true"
		}, ""),
		Entry("accepts a controlPlaneMTU change in DualStack", dualStack, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Networking.ControlPlaneMTU = ptr.To(1400)
		}, ""),
		Entry("rejects IPv4 to IPv6", ipv4, toIPFamilyPolicy(ipv6), changedFamilyMessage),
		Entry("rejects IPv4 to DualStack", ipv4, toIPFamilyPolicy(dualStack), changedFamilyMessage),
		Entry("rejects IPv6 to DualStack", ipv6, toIPFamilyPolicy(dualStack), changedFamilyMessage),
		Entry("rejects IPv6 to IPv4", ipv6, toIPFamilyPolicy(ipv4), changedFamilyMessage),
		Entry("rejects DualStack to IPv6", dualStack, toIPFamilyPolicy(ipv6), changedFamilyMessage),
		Entry("rejects a podCIDR change in DualStack", dualStack, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Flannel.PodCIDR = ptr.To("10.245.0.0/16")
		}, "podCIDR is immutable in DualStack"),
		Entry("rejects a podCIDRv6 change in IPv6", ipv6, withPodCIDRv6("fd00:10:245::/56"), changedCIDRv6Message),
		Entry("rejects a podCIDRv6 change in DualStack", dualStack, withPodCIDRv6("fd00:10:245::/56"), changedCIDRv6Message),
		Entry("rejects removing podCIDRv6 in DualStack", dualStack, func(c *operatorv1.DPFOperatorConfig) {
			c.Spec.Flannel.PodCIDRv6 = nil
		}, "IPv6 and DualStack require flannel.podCIDRv6"),
	)

	It("rejects IPv6 on a config created without ipFamilyPolicy", func() {
		config := ipFamilyConfig(testNs.Name, ipv4)
		config.Spec.Networking = nil
		createConfig(config, "")
		Expect(config.Spec.Networking.IPFamilyPolicy).To(BeEmpty())
		Expect(config.Spec.Networking.GetIPFamilyPolicy()).To(Equal(ipv4))

		toIPFamilyPolicy(ipv6)(config)
		Expect(testClient.Update(ctx, config)).To(MatchError(ContainSubstring(changedFamilyMessage)))
	})
})

// ipFamilyConfig returns a valid zero-trust DPFOperatorConfig with policy, and the API server
// VIPs and Flannel pod ranges that policy needs.
func ipFamilyConfig(namespace string, policy operatorv1.IPFamilyPolicy) *operatorv1.DPFOperatorConfig {
	config := getZeroTrustDPFOperatorConfig(namespace)
	config.Spec.Networking = &operatorv1.Networking{IPFamilyPolicy: policy}
	switch policy {
	case operatorv1.IPFamilyPolicyIPv6:
		config.Spec.Overrides = &operatorv1.Overrides{
			KubernetesAPIServerVIPv6: ptr.To(exampleVIPv6),
			KubernetesAPIServerPort:  ptr.To(6443),
		}
		config.Spec.Flannel = &operatorv1.FlannelConfiguration{PodCIDRv6: ptr.To(examplePodCIDRv6)}
	case operatorv1.IPFamilyPolicyDualStack:
		config.Spec.Overrides = &operatorv1.Overrides{
			KubernetesAPIServerVIP:   ptr.To(exampleVIPv4),
			KubernetesAPIServerVIPv6: ptr.To(exampleVIPv6),
			KubernetesAPIServerPort:  ptr.To(6443),
		}
		config.Spec.Flannel = &operatorv1.FlannelConfiguration{
			PodCIDR:   ptr.To(examplePodCIDR),
			PodCIDRv6: ptr.To(examplePodCIDRv6),
		}
	}
	return config
}

// toIPFamilyPolicy returns a change to policy that keeps the config otherwise valid for it, so
// the update fails only because the family changes.
func toIPFamilyPolicy(policy operatorv1.IPFamilyPolicy) func(*operatorv1.DPFOperatorConfig) {
	return func(c *operatorv1.DPFOperatorConfig) {
		want := ipFamilyConfig(c.Namespace, policy)
		if c.Spec.Networking == nil {
			c.Spec.Networking = &operatorv1.Networking{}
		}
		c.Spec.Networking.IPFamilyPolicy = policy
		c.Spec.Overrides = want.Spec.Overrides
		c.Spec.Flannel = want.Spec.Flannel
	}
}

// toHostTrusted switches a config to host-trusted mode.
func toHostTrusted(c *operatorv1.DPFOperatorConfig) {
	c.Spec.DeploymentMode = operatorv1.DeploymentModeHostTrusted
	c.Spec.ProvisioningController.InstallInterface = nil
}

// keepConfig leaves a config as it is.
func keepConfig(*operatorv1.DPFOperatorConfig) {}

// withSPIREServerAddress sets a valid SPIFFE configuration with the given SPIRE server address.
func withSPIREServerAddress(address string) func(*operatorv1.DPFOperatorConfig) {
	return func(c *operatorv1.DPFOperatorConfig) {
		spiffe := getValidSPIFFEConfiguration()
		spiffe.SPIREServerAddress = address
		setSPIFFEConfig(c, spiffe)
	}
}

// withPodCIDRv6 sets the Flannel IPv6 pod range.
func withPodCIDRv6(podCIDRv6 string) func(*operatorv1.DPFOperatorConfig) {
	return func(c *operatorv1.DPFOperatorConfig) {
		c.Spec.Flannel.PodCIDRv6 = ptr.To(podCIDRv6)
	}
}

// withRegistry sets the BFB registry configuration.
func withRegistry(registry *operatorv1.RegistryConfiguration) func(*operatorv1.DPFOperatorConfig) {
	return func(c *operatorv1.DPFOperatorConfig) {
		c.Spec.ProvisioningController.Registry = registry
	}
}
