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
	"fmt"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("DPU IP family status validation", func() {
	var testNs *corev1.Namespace

	BeforeEach(func() {
		testNs = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-dpu-ipfamily-"}}
		Expect(testClient.Create(ctx, testNs)).To(Succeed())
		DeferCleanup(testClient.Delete, ctx, testNs)
	})

	// createDPU creates a minimal DPU and deletes it when the case ends.
	createDPU := func() *provisioningv1.DPU {
		GinkgoHelper()
		dpu := getMinimalDPU(testNs.Name)
		Expect(testClient.Create(ctx, dpu)).To(Succeed())
		DeferCleanup(testClient.Delete, ctx, dpu)
		return dpu
	}

	Context("status.ipFamilyPolicy", func() {
		const immutableMessage = "ipFamilyPolicy is immutable once set"

		It("can be set once, and then neither changed nor cleared", func() {
			dpu := createDPU()
			dpu.Status.IPFamilyPolicy = provisioningv1.IPFamilyPolicyIPv6
			Expect(testClient.Status().Update(ctx, dpu)).To(Succeed())

			dpu.Status.IPFamilyPolicy = provisioningv1.IPFamilyPolicyDualStack
			Expect(testClient.Status().Update(ctx, dpu)).To(MatchError(ContainSubstring(immutableMessage)))

			dpu.Status.IPFamilyPolicy = ""
			Expect(testClient.Status().Update(ctx, dpu)).To(MatchError(ContainSubstring(immutableMessage)))
		})

		It("lets a DPU without it keep updating its status", func() {
			dpu := createDPU()
			dpu.Status.Phase = provisioningv1.DPUInitializing
			Expect(testClient.Status().Update(ctx, dpu)).To(Succeed())
		})

		It("rejects a value other than IPv4, IPv6 or DualStack", func() {
			dpu := createDPU()
			dpu.Status.IPFamilyPolicy = provisioningv1.IPFamilyPolicy("IPv5")
			Expect(testClient.Status().Update(ctx, dpu)).To(MatchError(ContainSubstring("Unsupported value")))
		})
	})

	DescribeTable("validates status.agentStatus.oobNetwork",
		func(oobNetwork provisioningv1.OOBNetworkStatus, errorMessage string) {
			dpu := createDPU()
			dpu.Status.AgentStatus = &provisioningv1.AgentStatus{OOBNetwork: &oobNetwork}
			err := testClient.Status().Update(ctx, dpu)
			if errorMessage == "" {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(MatchError(ContainSubstring(errorMessage)))
		},
		Entry("accepts a DualStack report", provisioningv1.OOBNetworkStatus{
			Addresses: &[]provisioningv1.OOBAddress{
				{
					Address:      "fd00:10:110::211",
					Family:       corev1.IPv6Protocol,
					DefaultRoute: ptr.To(true),
				},
				{
					Address:      "10.0.110.211",
					Family:       corev1.IPv4Protocol,
					DefaultRoute: ptr.To(false),
				},
			},
			DNSServers: []string{"fd00:10:110::53", "10.0.110.53"},
		}, ""),
		Entry("rejects an address of an unknown family", provisioningv1.OOBNetworkStatus{
			Addresses: &[]provisioningv1.OOBAddress{
				{
					Address:      "fd00:10:110::211",
					Family:       corev1.IPFamily("IPv5"),
					DefaultRoute: ptr.To(true),
				},
			},
		}, "Unsupported value"),
		Entry("rejects an address entry without an address", provisioningv1.OOBNetworkStatus{
			Addresses: &[]provisioningv1.OOBAddress{
				{
					Family:       corev1.IPv6Protocol,
					DefaultRoute: ptr.To(true),
				},
			},
		}, "Required value"),
		Entry("rejects more than 16 addresses", provisioningv1.OOBNetworkStatus{
			Addresses: ptr.To(ipv6OOBAddresses(17)),
		}, "Too many"),
		Entry("rejects an empty DNS server", provisioningv1.OOBNetworkStatus{
			DNSServers: []string{""},
		}, "at least 1 chars long"),
		Entry("rejects more than 16 DNS servers", provisioningv1.OOBNetworkStatus{
			DNSServers: dnsServers(17),
		}, "Too many"),
	)

	It("keeps absent, pending and completed OOB reports distinct across status merge patches", func() {
		dpu := createDPU()
		key := client.ObjectKeyFromObject(dpu)
		patchAndRead := func(report *provisioningv1.OOBNetworkStatus) *provisioningv1.OOBNetworkStatus {
			GinkgoHelper()
			patch := client.MergeFrom(dpu.DeepCopy())
			dpu.Status.IPFamilyPolicy = provisioningv1.IPFamilyPolicyIPv4
			if dpu.Status.AgentStatus == nil {
				dpu.Status.AgentStatus = &provisioningv1.AgentStatus{LastStartupTime: ptr.To(metav1.Now())}
			}
			dpu.Status.AgentStatus.OOBNetwork = report.DeepCopy()
			Expect(testClient.Status().Patch(ctx, dpu, patch)).To(Succeed())

			// Read into a fresh object so omitted fields cannot retain their local values.
			dpu = &provisioningv1.DPU{}
			Expect(testClient.Get(ctx, key, dpu)).To(Succeed())
			Expect(dpu.Status.AgentStatus).NotTo(BeNil())
			return dpu.Status.AgentStatus.OOBNetwork
		}

		By("leaving oobNetwork absent for an older IPv4 agent")
		Expect(patchAndRead(nil)).To(BeNil())

		By("distinguishing the startup placeholder from a check that found no addresses")
		pending := &provisioningv1.OOBNetworkStatus{}
		empty := &provisioningv1.OOBNetworkStatus{Addresses: &[]provisioningv1.OOBAddress{}}
		Expect(patchAndRead(pending)).To(Equal(pending))
		Expect(patchAndRead(empty)).To(Equal(empty))

		By("clearing previous addresses and DNS servers when a later check finds none")
		ready := &provisioningv1.OOBNetworkStatus{
			Addresses:  &[]provisioningv1.OOBAddress{{Address: "10.0.110.211", Family: corev1.IPv4Protocol, DefaultRoute: ptr.To(true)}},
			DNSServers: []string{"10.0.110.53"},
		}
		Expect(patchAndRead(ready)).To(Equal(ready))
		Expect(patchAndRead(empty)).To(Equal(empty))
	})
})

// ipv6OOBAddresses returns n different IPv6 oob_net0 addresses.
func ipv6OOBAddresses(n int) []provisioningv1.OOBAddress {
	addresses := make([]provisioningv1.OOBAddress, 0, n)
	for i := range n {
		addresses = append(addresses, provisioningv1.OOBAddress{
			Address:      fmt.Sprintf("fd00:10:110::%x", i+1),
			Family:       corev1.IPv6Protocol,
			DefaultRoute: ptr.To(true),
		})
	}
	return addresses
}

// dnsServers returns n different DNS server addresses.
func dnsServers(n int) []string {
	servers := make([]string, 0, n)
	for i := range n {
		servers = append(servers, fmt.Sprintf("fd00:10:110::%x", 0x50+i))
	}
	return servers
}
