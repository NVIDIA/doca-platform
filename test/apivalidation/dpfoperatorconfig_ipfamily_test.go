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
	"strings"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ipFamilyCleanupLabel marks the DPFOperatorConfigs these cases create, with their namespace as
// the value, so that AfterEach can delete them by label.
const ipFamilyCleanupLabel = "ip-family-validation"

// These cases cover IPv4. The IPv6 and DualStack cases are in dpfoperatorconfig_ipfamily_ipv6_test.go.
var _ = Describe("DPFOperatorConfig IP family validation with IPv4", func() {
	const (
		vipMessage            = "kubernetesAPIServerVIP must be a canonical global or private IPv4 address, or a DNS name"
		loadBalancerMessage   = "write an IPv6 address in brackets, for example https://[fd00:10:110::20]:30443"
		loadBalancerv6Message = "loadBalancerAddressv6 is only allowed for IPv6 and DualStack"
	)

	var testNs *corev1.Namespace

	BeforeEach(func() {
		testNs = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-ip-family-"}}
		Expect(testClient.Create(ctx, testNs)).To(Succeed())
	})

	AfterEach(func() {
		selector := labels.SelectorFromSet(map[string]string{ipFamilyCleanupLabel: testNs.Name})
		Expect(testutils.CleanupWithLabelAndWait(ctx, testClient, selector, &operatorv1.DPFOperatorConfigList{})).To(Succeed())
		Expect(testClient.Delete(ctx, testNs)).To(Succeed())
	})

	DescribeTable("keeps an omitted policy unset and treats it as IPv4",
		func(networking *operatorv1.Networking) {
			config := getMinimalDPFOperatorConfig(testNs.Name)
			config.Spec.Networking = networking
			createConfig(config, "")

			stored := &operatorv1.DPFOperatorConfig{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(config), stored)).To(Succeed())
			Expect(stored.Spec.Networking).NotTo(BeNil())
			Expect(stored.Spec.Networking.IPFamilyPolicy).To(BeEmpty())
			Expect(stored.Spec.Networking.GetIPFamilyPolicy()).To(Equal(operatorv1.IPFamilyPolicyIPv4))
			Expect(stored.Spec.Networking.ControlPlaneMTU).To(HaveValue(Equal(1500)))
		},
		Entry("without spec.networking", nil),
		Entry("with other networking fields", &operatorv1.Networking{HighSpeedMTU: ptr.To(9000)}),
	)

	// IPv6 and DualStack need more fields; dpfoperatorconfig_ipfamily_ipv6_test.go covers them.
	DescribeTable("validates the ipFamilyPolicy value",
		func(policy operatorv1.IPFamilyPolicy, errorMessage string) {
			config := getZeroTrustDPFOperatorConfig(testNs.Name)
			config.Spec.Networking = &operatorv1.Networking{IPFamilyPolicy: policy}
			createConfig(config, errorMessage)
		},
		Entry("accepts IPv4", operatorv1.IPFamilyPolicyIPv4, ""),
		Entry("rejects an unknown value", operatorv1.IPFamilyPolicy("IPv5"), "Unsupported value"),
		Entry("rejects a lowercase value", operatorv1.IPFamilyPolicy("ipv6"), "Unsupported value"),
	)

	It("accepts IPv4 set explicitly on a config created without it", func() {
		config := getMinimalDPFOperatorConfig(testNs.Name)
		createConfig(config, "")

		config.Spec.Networking.IPFamilyPolicy = operatorv1.IPFamilyPolicyIPv4
		Expect(testClient.Update(ctx, config)).To(Succeed())
	})

	DescribeTable("validates kubernetesAPIServerVIP",
		func(vip string, errorMessage string) {
			config := getMinimalDPFOperatorConfig(testNs.Name)
			config.Spec.Overrides = &operatorv1.Overrides{KubernetesAPIServerVIP: ptr.To(vip)}
			createConfig(config, errorMessage)
		},
		Entry("accepts an IPv4 address", "10.0.110.10", ""),
		Entry("accepts a private IPv4 address", "192.168.1.1", ""),
		Entry("accepts a DNS name", "api.example.com", ""),
		Entry("accepts a DNS name with uppercase letters", "API.Example.com", ""),
		Entry("rejects a name that isn't a DNS name", "api_vip", vipMessage),
		Entry("rejects a loopback address", "127.0.0.1", vipMessage),
		Entry("rejects a link-local address", "169.254.10.10", vipMessage),
		Entry("rejects the unspecified address", "0.0.0.0", vipMessage),
		Entry("accepts a DNS label of 63 characters", strings.Repeat("a", 63)+".example.com", ""),
		Entry("rejects a DNS label longer than 63 characters", strings.Repeat("a", 64)+".example.com", vipMessage),
		Entry("rejects a name longer than 253 characters", strings.Repeat("a.", 127), "Too long"),
		Entry("rejects an IPv6 address, which belongs in kubernetesAPIServerVIPv6", "fd00:10:110::10", vipMessage),
	)

	DescribeTable("rejects kubernetesAPIServerVIPv6 with IPv4",
		func(vip string) {
			config := getMinimalDPFOperatorConfig(testNs.Name)
			config.Spec.Overrides = &operatorv1.Overrides{KubernetesAPIServerVIPv6: ptr.To(vip)}
			createConfig(config, "kubernetesAPIServerVIPv6 is only allowed for IPv6 and DualStack")
		},
		Entry("an IPv6 address", "fd00:10:110::10"),
		Entry("a DNS name", "api.example.com"),
	)

	DescribeTable("validates spireServerAddress",
		func(address string, errorMessage string) {
			config := getZeroTrustDPFOperatorConfig(testNs.Name)
			spiffe := getValidSPIFFEConfiguration()
			spiffe.SPIREServerAddress = address
			setSPIFFEConfig(config, spiffe)
			createConfig(config, errorMessage)
		},
		Entry("accepts a DNS name and a port", "spire-server.spire-system.svc:8081", ""),
		Entry("accepts an IPv4 address and a port", "10.0.100.20:8081", ""),
		Entry("rejects an IPv6 address with IPv4", "[fd00:10:100::20]:8081",
			"an IPv6 spireServerAddress needs ipFamilyPolicy IPv6 or DualStack"),
		Entry("rejects an IPv6 address without brackets", "fd00:10:100::20:8081", "spireServerAddress must be host:port"),
		Entry("rejects text in brackets that isn't an IPv6 address", "[fd00:10:100::zz]:8081", "spireServerAddress must be host:port"),
		Entry("rejects an IPv4 address in brackets", "[10.0.100.20]:8081", "spireServerAddress must be host:port"),
		Entry("rejects a port above 65535 after an IPv6 address", "[fd00:10:100::20]:70000", "spireServerAddress port must be in 1-65535"),
	)

	DescribeTable("validates registry.loadBalancerAddress",
		func(address string, errorMessage string) {
			config := getMinimalDPFOperatorConfig(testNs.Name)
			config.Spec.ProvisioningController.Registry = &operatorv1.RegistryConfiguration{LoadBalancerAddress: ptr.To(address)}
			createConfig(config, errorMessage)
		},
		Entry("accepts an IPv4 address with a port", "https://10.0.110.20:30443", ""),
		Entry("accepts an IPv4 address after user info", "https://user@10.0.110.20:30443", ""),
		Entry("accepts a DNS name", "https://lb.example.com", ""),
		Entry("accepts an IPv6 address in brackets", "https://[fd00:10:110::20]", ""),
		Entry("accepts an IPv6 address in brackets with a port", "https://[fd00:10:110::20]:30443", ""),
		Entry("rejects an IPv6 address without brackets", "https://fd00:10:110::20", loadBalancerMessage),
		Entry("rejects an IPv6 address and a port without brackets", "https://fd00:10:110::20:30443", loadBalancerMessage),
		Entry("accepts an address of 2048 characters", "https://"+strings.Repeat("a", 2040), ""),
		Entry("rejects an address longer than 2048 characters", "https://"+strings.Repeat("a", 2041), "Too long"),
	)

	// With IPv4, every loadBalancerAddressv6 is rejected. A value that also has the wrong form gets
	// the message of its form.
	DescribeTable("rejects registry.loadBalancerAddressv6 with IPv4, and checks its form",
		func(address string, errorMessage string) {
			config := getMinimalDPFOperatorConfig(testNs.Name)
			config.Spec.ProvisioningController.Registry = &operatorv1.RegistryConfiguration{LoadBalancerAddressv6: ptr.To(address)}
			createConfig(config, errorMessage)
		},
		Entry("an IPv6 address in brackets with a port", "https://[fd00:10:110::20]:30443", loadBalancerv6Message),
		Entry("an IPv6 address in brackets", "https://[fd00:10:110::20]", loadBalancerv6Message),
		Entry("a DNS name", "https://lb.example.com", loadBalancerv6Message),
		Entry("an IPv6 address without brackets", "https://fd00:10:110::20:30443",
			"write an IPv6 address in brackets, for example https://[fd00:10:110::20]:30443"),
		Entry("an IPv4 address with a port", "https://10.0.110.20:30443",
			"loadBalancerAddressv6 is for IPv6; put an IPv4 address in loadBalancerAddress"),
		Entry("an IPv4 address", "https://10.0.110.20",
			"loadBalancerAddressv6 is for IPv6; put an IPv4 address in loadBalancerAddress"),
		Entry("an address without a scheme", "[fd00:10:110::20]:30443", "should match '^https?://'"),
		Entry("an address longer than 2048 characters", "https://"+strings.Repeat("a", 2041), "Too long"),
	)

	It("accepts host-trusted mode with IPv4", func() {
		config := getMinimalDPFOperatorConfig(testNs.Name)
		config.Spec.Networking = &operatorv1.Networking{IPFamilyPolicy: operatorv1.IPFamilyPolicyIPv4}
		createConfig(config, "")
	})
})

// createConfig labels config for cleanup and creates it. It expects the create to fail with
// errorMessage, or to succeed when errorMessage is empty.
func createConfig(config *operatorv1.DPFOperatorConfig, errorMessage string) {
	GinkgoHelper()
	if config.Labels == nil {
		config.Labels = map[string]string{}
	}
	config.Labels[ipFamilyCleanupLabel] = config.Namespace
	err := testClient.Create(ctx, config)
	if errorMessage == "" {
		Expect(err).NotTo(HaveOccurred())
		return
	}
	Expect(err).To(MatchError(ContainSubstring(errorMessage)))
}
