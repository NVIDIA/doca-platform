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
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

var _ = Describe("SetOOBNetworkReady", func() {
	ipv4, ipv6, dualStack := provisioningv1.IPFamilyPolicyIPv4, provisioningv1.IPFamilyPolicyIPv6, provisioningv1.IPFamilyPolicyDualStack
	osInstalled := metav1.Condition{Type: provisioningv1.DPUCondOSInstalled.String(), Status: metav1.ConditionTrue, Reason: "OsInstalled"}
	waitingForOS := metav1.Condition{Type: provisioningv1.DPUCondOSInstalled.String(), Status: metav1.ConditionFalse, Reason: "OSNotRunning"}
	ipv6Address := provisioningv1.OOBAddress{Address: "fd00:10:110::211", Family: corev1.IPv6Protocol, DefaultRoute: ptr.To(true)}
	ipv4Address := provisioningv1.OOBAddress{Address: "10.0.110.211", Family: corev1.IPv4Protocol, DefaultRoute: ptr.To(true)}
	ipv4AddressWithoutRoute := provisioningv1.OOBAddress{Address: "10.0.110.211", Family: corev1.IPv4Protocol, DefaultRoute: ptr.To(false)}
	dnsServers := []string{"fd00:10:110::53"}
	// A completed check always reports an address list, even if it is empty.
	report := func(dnsServers []string, addresses ...provisioningv1.OOBAddress) *provisioningv1.OOBNetworkStatus {
		if addresses == nil {
			addresses = []provisioningv1.OOBAddress{}
		}
		return &provisioningv1.OOBNetworkStatus{Addresses: &addresses, DNSServers: dnsServers}
	}
	pending := &provisioningv1.OOBNetworkStatus{}
	noAddresses := report(nil)
	ipv4Ready := report([]string{"10.0.110.53"}, ipv4Address)
	ipv6Ready := report(dnsServers, ipv6Address)
	dualStackReady := report(dnsServers, ipv6Address, ipv4Address)
	// node returns the addresses of a Node with InternalIP addresses, and a host name that must
	// not count.
	node := func(internalIPs ...string) []corev1.NodeAddress {
		addresses := make([]corev1.NodeAddress, 0, 1+len(internalIPs))
		addresses = append(addresses, corev1.NodeAddress{Type: corev1.NodeHostName, Address: "dpu"})
		for _, address := range internalIPs {
			addresses = append(addresses, corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: address})
		}
		return addresses
	}
	dpuStatus := func(policy provisioningv1.IPFamilyPolicy, report *provisioningv1.OOBNetworkStatus, addresses []corev1.NodeAddress, conditions ...metav1.Condition) *provisioningv1.DPUStatus {
		status := &provisioningv1.DPUStatus{IPFamilyPolicy: policy, Addresses: addresses, Conditions: conditions}
		if report != nil {
			status.AgentStatus = &provisioningv1.AgentStatus{OOBNetwork: report}
		}
		return status
	}

	DescribeTable("sets no condition",
		func(status *provisioningv1.DPUStatus) {
			state.SetOOBNetworkReady(status, 7)
			_, condition := cutil.GetDPUCondition(status, provisioningv1.DPUCondOOBNetworkReady.String())
			Expect(condition).To(BeNil())
		},
		Entry("before the IPv4 agent makes contact", dpuStatus(ipv4, nil, nil, osInstalled)),
		Entry("for an older IPv4 agent that omits oobNetwork",
			&provisioningv1.DPUStatus{IPFamilyPolicy: ipv4, AgentStatus: &provisioningv1.AgentStatus{}, Conditions: []metav1.Condition{osInstalled}}),
		Entry("without a policy or an OOB report", dpuStatus("", nil, nil, osInstalled)),
		Entry("before OSInstalled exists even with an IPv4 report", dpuStatus(ipv4, ipv4Ready, nil)),
		Entry("before DPF waits for the installed OS", dpuStatus(ipv6, nil, nil)),
	)

	DescribeTable("sets the condition from the OOB report and Node addresses",
		func(status *provisioningv1.DPUStatus, wantStatus metav1.ConditionStatus, wantReason, wantMessage string) {
			state.SetOOBNetworkReady(status, 7)
			_, condition := cutil.GetDPUCondition(status, provisioningv1.DPUCondOOBNetworkReady.String())
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(wantStatus))
			Expect(condition.Reason).To(Equal(wantReason))
			Expect(condition.Message).To(Equal(wantMessage))
			// It is part of the Ready summary, which treats a condition from another generation as stale.
			Expect(condition.ObservedGeneration).To(Equal(int64(7)))
		},
		Entry("Unknown while DPF waits for the OS and its agent", dpuStatus(ipv6, nil, nil, waitingForOS),
			metav1.ConditionUnknown, "AgentNotReporting", "the DPU agent hasn't reported oob_net0 yet"),
		Entry("Unknown while the agent runs but hasn't reported oob_net0",
			&provisioningv1.DPUStatus{IPFamilyPolicy: ipv6, AgentStatus: &provisioningv1.AgentStatus{}, Conditions: []metav1.Condition{osInstalled}},
			metav1.ConditionUnknown, "AgentNotReporting", "the DPU agent hasn't reported oob_net0 yet"),
		Entry("Unknown for DualStack without an OOB report", dpuStatus(dualStack, nil, nil, osInstalled),
			metav1.ConditionUnknown, "AgentNotReporting", "the DPU agent hasn't reported oob_net0 yet"),
		Entry("Unknown while the first IPv4 check is pending", dpuStatus(ipv4, pending, nil, osInstalled),
			metav1.ConditionUnknown, "AgentNotReporting", "the DPU agent hasn't reported oob_net0 yet"),
		Entry("Unknown while the first IPv6 check is pending", dpuStatus(ipv6, pending, nil, osInstalled),
			metav1.ConditionUnknown, "AgentNotReporting", "the DPU agent hasn't reported oob_net0 yet"),
		Entry("Unknown while the first DualStack check is pending", dpuStatus(dualStack, pending, nil, osInstalled),
			metav1.ConditionUnknown, "AgentNotReporting", "the DPU agent hasn't reported oob_net0 yet"),
		Entry("False when the IPv4 check found no usable addresses", dpuStatus(ipv4, noAddresses, nil, osInstalled),
			metav1.ConditionFalse, "FamilyMissing", "oob_net0 has no usable IPv4 address"),
		Entry("False when the IPv6 check found no usable addresses", dpuStatus(ipv6, noAddresses, nil, osInstalled),
			metav1.ConditionFalse, "FamilyMissing", "oob_net0 has no usable IPv6 address"),
		Entry("False when the DualStack check found no usable addresses", dpuStatus(dualStack, noAddresses, nil, osInstalled),
			metav1.ConditionFalse, "FamilyMissing", "oob_net0 has no usable IPv6 address"),
		Entry("False with FamilyMissing when a DualStack DPU has no IPv4 address", dpuStatus(dualStack, report(dnsServers, ipv6Address), nil, osInstalled),
			metav1.ConditionFalse, "FamilyMissing", "oob_net0 has no usable IPv4 address"),
		Entry("False with NoDefaultRoute when the IPv4 address has no default route", dpuStatus(dualStack, report(dnsServers, ipv6Address, ipv4AddressWithoutRoute), nil, osInstalled),
			metav1.ConditionFalse, "NoDefaultRoute", "oob_net0 has no IPv4 default route"),
		Entry("False with NoDNSServer when no DNS server is in the DPU's family", dpuStatus(ipv6, report([]string{"10.0.110.53"}, ipv6Address), nil, osInstalled),
			metav1.ConditionFalse, "NoDNSServer", "the DPU has no IPv6 DNS server"),
		Entry("True for IPv4 when the Node has the DPU's family", dpuStatus(ipv4, ipv4Ready, node("10.0.110.211"), osInstalled),
			metav1.ConditionTrue, "FamiliesReady", "oob_net0 has IPv4 10.0.110.211; node families are [IPv4]"),
		Entry("True with an IPv4 report and an empty policy", dpuStatus("", ipv4Ready, nil, osInstalled),
			metav1.ConditionTrue, "FamiliesReady", "oob_net0 has IPv4 10.0.110.211"),
		Entry("True before the Node registers", dpuStatus(ipv6, ipv6Ready, nil, osInstalled),
			metav1.ConditionTrue, "FamiliesReady", "oob_net0 has IPv6 fd00:10:110::211"),
		Entry("True when the Node has the DPU's family", dpuStatus(ipv6, ipv6Ready, node("fd00:10:110::211"), osInstalled),
			metav1.ConditionTrue, "FamiliesReady", "oob_net0 has IPv6 fd00:10:110::211; node families are [IPv6]"),
		Entry("True for DualStack with IPv6 first", dpuStatus(dualStack, dualStackReady, node("fd00:10:110::211", "10.0.110.211"), osInstalled),
			metav1.ConditionTrue, "FamiliesReady", "oob_net0 has IPv6 fd00:10:110::211 and IPv4 10.0.110.211; node families are [IPv6 IPv4]"),
		Entry("False when the Node registered with IPv4", dpuStatus(ipv6, ipv6Ready, node("10.0.110.211"), osInstalled),
			metav1.ConditionFalse, "NodeFamiliesMismatch", "node families are [IPv4], want [IPv6]"),
		Entry("False when a DualStack Node has IPv4 first", dpuStatus(dualStack, dualStackReady, node("10.0.110.211", "fd00:10:110::211"), osInstalled),
			metav1.ConditionFalse, "NodeFamiliesMismatch", "node families are [IPv4 IPv6], want [IPv6 IPv4]"),
		Entry("False when a DualStack Node has only IPv6", dpuStatus(dualStack, dualStackReady, node("fd00:10:110::211"), osInstalled),
			metav1.ConditionFalse, "NodeFamiliesMismatch", "node families are [IPv6], want [IPv6 IPv4]"),
	)
})
