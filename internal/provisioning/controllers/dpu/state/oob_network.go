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

package state

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// oobNetworkNodeFamiliesMismatch is the OOBNetworkReady reason when the DPU's Node has other
// families than the DPU, or another order.
const oobNetworkNodeFamiliesMismatch = "NodeFamiliesMismatch"

// SetOOBNetworkReady sets OOBNetworkReady from the agent's oob_net0 report
// (agentStatus.oobNetwork) and the Node's addresses (status.addresses) once
// the OSInstalled condition exists.
//
// IPv6 and DualStack require a report. For IPv4 (including an empty policy), even
// an empty oobNetwork object signals that the agent supports reporting. Older
// IPv4 agents omit the field, so their DPUs can stay Ready without this condition.
//
// Where it exists, the condition is part of the DPU's Ready summary, so it carries the DPU's
// generation like the health conditions: the summary treats a condition from another generation
// as stale.
func SetOOBNetworkReady(status *provisioningv1.DPUStatus, generation int64) {
	policy := status.IPFamilyPolicy
	hasOOBStatus := status.AgentStatus != nil && status.AgentStatus.OOBNetwork != nil
	if !policy.UsesIPv6() && !hasOOBStatus {
		return
	}
	if _, osInstalled := cutil.GetDPUCondition(status, provisioningv1.DPUCondOSInstalled.String()); osInstalled == nil {
		return
	}
	condition := oobNetworkCondition(status, policy.Families())
	condition.ObservedGeneration = generation
	cutil.SetDPUCondition(status, condition)
}

// oobNetworkCondition returns OOBNetworkReady for a DPU with families, preferred first.
func oobNetworkCondition(status *provisioningv1.DPUStatus, families []corev1.IPFamily) *metav1.Condition {
	condition := &metav1.Condition{Type: provisioningv1.DPUCondOOBNetworkReady.String()}
	var report *provisioningv1.OOBNetworkStatus
	if status.AgentStatus != nil {
		report = status.AgentStatus.OOBNetwork
	}
	// Readiness treats both a nil report and the agent's startup placeholder as pending.
	if reason, message := report.Readiness(families); reason != provisioningv1.OOBNetworkFamiliesReady {
		if reason == provisioningv1.OOBNetworkAgentNotReporting {
			condition.Status = metav1.ConditionUnknown
		} else {
			condition.Status = metav1.ConditionFalse
		}
		condition.Reason = string(reason)
		condition.Message = message
		return condition
	}

	nodeFamilies := internalIPFamilies(status.Addresses)
	if len(nodeFamilies) > 0 && !slices.Equal(nodeFamilies, families) {
		condition.Status = metav1.ConditionFalse
		condition.Reason = oobNetworkNodeFamiliesMismatch
		condition.Message = fmt.Sprintf("node families are %v, want %v", nodeFamilies, families)
		return condition
	}
	condition.Status = metav1.ConditionTrue
	condition.Reason = string(provisioningv1.OOBNetworkFamiliesReady)
	condition.Message = "oob_net0 has " + describeOOBAddresses(*report.Addresses)
	// The Node's families are known once the DPU is Ready, which copies the Node's addresses.
	if len(nodeFamilies) > 0 {
		condition.Message += fmt.Sprintf("; node families are %v", nodeFamilies)
	}
	return condition
}

// internalIPFamilies returns the families of a Node's InternalIP addresses, in their order.
func internalIPFamilies(addresses []corev1.NodeAddress) []corev1.IPFamily {
	var families []corev1.IPFamily
	for _, address := range addresses {
		if address.Type != corev1.NodeInternalIP {
			continue
		}
		ip, err := netip.ParseAddr(address.Address)
		if err != nil {
			continue
		}
		family := corev1.IPv6Protocol
		if ip.Unmap().Is4() {
			family = corev1.IPv4Protocol
		}
		if !slices.Contains(families, family) {
			families = append(families, family)
		}
	}
	return families
}

// describeOOBAddresses lists the reported addresses by family, for example
// "IPv6 fd00:10:110::211 and IPv4 10.0.110.211".
func describeOOBAddresses(addresses []provisioningv1.OOBAddress) string {
	var families []corev1.IPFamily
	byFamily := map[corev1.IPFamily][]string{}
	for _, address := range addresses {
		if _, ok := byFamily[address.Family]; !ok {
			families = append(families, address.Family)
		}
		byFamily[address.Family] = append(byFamily[address.Family], address.Address)
	}
	parts := make([]string, 0, len(families))
	for _, family := range families {
		parts = append(parts, fmt.Sprintf("%s %s", family, strings.Join(byFamily[family], ", ")))
	}
	return strings.Join(parts, " and ")
}
