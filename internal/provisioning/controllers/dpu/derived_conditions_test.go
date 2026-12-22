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

package dpu

import (
	"testing"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

const testDPUGeneration = int64(3)

// newConditionsTestDPU returns a DPU at the test generation in the given phase with the given
// conditions.
func newConditionsTestDPU(phase provisioningv1.DPUPhase, conds ...metav1.Condition) *provisioningv1.DPU {
	return &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Generation: testDPUGeneration,
		},
		Status: provisioningv1.DPUStatus{
			Phase:      phase,
			Conditions: conds,
		},
	}
}

// testCondition returns a condition observed at the test generation.
func testCondition(condType provisioningv1.DPUConditionType, status metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{
		Type:               condType.String(),
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: testDPUGeneration,
		LastTransitionTime: metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
	}
}

// expectCondition checks the status, the reason and the generation of a condition on the DPU and
// returns the condition.
func expectCondition(g *WithT, dpu *provisioningv1.DPU, condType provisioningv1.DPUConditionType, status metav1.ConditionStatus, reason string) *metav1.Condition {
	cond := meta.FindStatusCondition(dpu.Status.Conditions, condType.String())
	g.Expect(cond).ToNot(BeNil(), "condition %s", condType)
	g.Expect(cond.Status).To(Equal(status), "status of %s", condType)
	g.Expect(cond.Reason).To(Equal(reason), "reason of %s", condType)
	g.Expect(cond.ObservedGeneration).To(Equal(testDPUGeneration), "generation of %s", condType)
	return cond
}

// TestSeedDPUHealthConditions checks which DPUs from a previous release get the health conditions.
func TestSeedDPUHealthConditions(t *testing.T) {
	// previousReleaseReady returns a Ready condition as the previous release wrote it, for an
	// older generation.
	previousReleaseReady := func(status metav1.ConditionStatus, reason string) metav1.Condition {
		cond := testCondition(provisioningv1.DPUCondReady, status, reason, "")
		cond.ObservedGeneration = testDPUGeneration - 1
		return cond
	}
	// expectNoHealthConditions checks that the DPU has none of the health conditions.
	expectNoHealthConditions := func(g *WithT, dpu *provisioningv1.DPU) {
		for _, conditionType := range provisioningv1.DPUHealthConditions {
			g.Expect(meta.FindStatusCondition(dpu.Status.Conditions, string(conditionType))).To(BeNil(), string(conditionType))
		}
	}

	t.Run("sets the health conditions True on a DPU the previous release left Ready and healthy", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUReady,
			previousReleaseReady(metav1.ConditionTrue, "DPUReady"))

		seedDPUHealthConditions(dpu)

		expectCondition(g, dpu, provisioningv1.DPUCondNodeReady, metav1.ConditionTrue, "Success")
		expectCondition(g, dpu, provisioningv1.DPUCondEWNICsReady, metav1.ConditionTrue, "Success")
	})

	t.Run("adds nothing to a new DPU", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU("")

		seedDPUHealthConditions(dpu)

		expectNoHealthConditions(g, dpu)
	})

	t.Run("adds nothing to a DPU the previous release left Ready and unhealthy", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUReady,
			previousReleaseReady(metav1.ConditionFalse, "NodeNotReady"))

		seedDPUHealthConditions(dpu)

		expectNoHealthConditions(g, dpu)
	})

	t.Run("does not trust a Ready left True on a DPU outside the Ready phase", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUError,
			previousReleaseReady(metav1.ConditionTrue, "DPUReady"))

		seedDPUHealthConditions(dpu)

		expectNoHealthConditions(g, dpu)
	})

	t.Run("leaves a health condition that is already set", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUReady,
			testCondition(provisioningv1.DPUCondReady, metav1.ConditionTrue, "Success", ""),
			testCondition(provisioningv1.DPUCondNodeReady, metav1.ConditionFalse, "NodeNotReady", "DPU's Node worker1 is not Ready"))

		seedDPUHealthConditions(dpu)

		cond := expectCondition(g, dpu, provisioningv1.DPUCondNodeReady, metav1.ConditionFalse, "NodeNotReady")
		g.Expect(cond.Message).To(Equal("DPU's Node worker1 is not Ready"))
	})
}

// TestSetDPUReadySummary checks Provisioned and Ready in each phase.
func TestSetDPUReadySummary(t *testing.T) {
	// healthy returns the health conditions of a DPU whose Node and E/W NICs are ready.
	healthy := func() []metav1.Condition {
		return []metav1.Condition{
			testCondition(provisioningv1.DPUCondNodeReady, metav1.ConditionTrue, "Success", ""),
			testCondition(provisioningv1.DPUCondEWNICsReady, metav1.ConditionTrue, "Success", ""),
		}
	}

	t.Run("reports the phase on Provisioned and Ready False while the DPU is progressing", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUOSInstalling)
		conditions.EnsureConditions(dpu, provisioningv1.DPUConditions)

		setDPUReadySummary(dpu)

		provisioned := expectCondition(g, dpu, provisioningv1.DPUCondProvisioned, metav1.ConditionFalse, "Pending")
		g.Expect(provisioned.Message).To(Equal(string(provisioningv1.DPUOSInstalling)))
		ready := expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionFalse, "Pending")
		g.Expect(ready.Message).To(ContainSubstring("* Provisioned"))
	})

	t.Run("sets Ready True in the Ready phase when the DPU is healthy", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUReady, healthy()...)

		setDPUReadySummary(dpu)

		expectCondition(g, dpu, provisioningv1.DPUCondProvisioned, metav1.ConditionTrue, "Success")
		expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionTrue, "Success")
	})

	t.Run("keeps Provisioned True and sets Ready False in the Ready phase when the Node is not Ready", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUReady,
			testCondition(provisioningv1.DPUCondNodeReady, metav1.ConditionFalse, "NodeNotReady", "DPU's Node worker1 is not Ready"),
			testCondition(provisioningv1.DPUCondEWNICsReady, metav1.ConditionTrue, "Success", ""))

		setDPUReadySummary(dpu)

		expectCondition(g, dpu, provisioningv1.DPUCondProvisioned, metav1.ConditionTrue, "Success")
		ready := expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionFalse, "Pending")
		g.Expect(ready.Message).To(Equal("The following conditions are not ready:\n* NodeReady"))
	})

	t.Run("counts OOBNetworkReady for IPv4 once the agent announces OOB reporting", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUReady, append(healthy(),
			testCondition(provisioningv1.DPUCondOSInstalled, metav1.ConditionTrue, "OsInstalled", ""))...)
		dpu.Status.IPFamilyPolicy = provisioningv1.IPFamilyPolicyIPv4
		dpu.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.110.211"}}
		conditions.EnsureConditions(dpu, provisioningv1.DPUConditions)
		updateReady := func(report *provisioningv1.OOBNetworkStatus) {
			dpu.Status.AgentStatus = &provisioningv1.AgentStatus{OOBNetwork: report}
			state.SetOOBNetworkReady(&dpu.Status, dpu.Generation)
			setDPUReadySummary(dpu)
		}

		// An older IPv4 agent never reports oob_net0.
		updateReady(nil)
		g.Expect(meta.FindStatusCondition(dpu.Status.Conditions, provisioningv1.DPUCondOOBNetworkReady.String())).To(BeNil())
		expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionTrue, "Success")

		updateReady(&provisioningv1.OOBNetworkStatus{})
		expectCondition(g, dpu, provisioningv1.DPUCondOOBNetworkReady, metav1.ConditionUnknown, "AgentNotReporting")
		ready := expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionFalse, "Pending")
		g.Expect(ready.Message).To(Equal("The following conditions are not ready:\n* OOBNetworkReady"))

		updateReady(&provisioningv1.OOBNetworkStatus{Addresses: &[]provisioningv1.OOBAddress{}})
		expectCondition(g, dpu, provisioningv1.DPUCondOOBNetworkReady, metav1.ConditionFalse, "FamilyMissing")
		expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionFalse, "Pending")

		updateReady(&provisioningv1.OOBNetworkStatus{
			Addresses:  &[]provisioningv1.OOBAddress{{Address: "10.0.110.211", Family: corev1.IPv4Protocol, DefaultRoute: ptr.To(true)}},
			DNSServers: []string{"10.0.110.53"},
		})
		expectCondition(g, dpu, provisioningv1.DPUCondOOBNetworkReady, metav1.ConditionTrue, "FamiliesReady")
		expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionTrue, "Success")
	})

	t.Run("sets Ready False in the Ready phase when the oob_net0 of an IPv6 DPU is not ready", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUReady, append(healthy(),
			testCondition(provisioningv1.DPUCondOOBNetworkReady, metav1.ConditionFalse, "NodeFamiliesMismatch", "node families are [IPv4], want [IPv6]"))...)

		setDPUReadySummary(dpu)

		expectCondition(g, dpu, provisioningv1.DPUCondProvisioned, metav1.ConditionTrue, "Success")
		ready := expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionFalse, "Pending")
		g.Expect(ready.Message).To(Equal("The following conditions are not ready:\n* OOBNetworkReady"))
	})

	t.Run("sets Ready True in the Ready phase when the oob_net0 of an IPv6 DPU is ready", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUReady, append(healthy(),
			testCondition(provisioningv1.DPUCondOOBNetworkReady, metav1.ConditionTrue, "FamiliesReady", "oob_net0 has IPv6 fd00:10:110::211; node families are [IPv6]"))...)

		setDPUReadySummary(dpu)

		expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionTrue, "Success")
	})

	t.Run("keeps Ready True on a DPU the previous release left Ready and healthy", func(t *testing.T) {
		g := NewWithT(t)
		previous := testCondition(provisioningv1.DPUCondReady, metav1.ConditionTrue, "DPUReady", "")
		previous.ObservedGeneration = testDPUGeneration - 1
		dpu := newConditionsTestDPU(provisioningv1.DPUReady, previous)
		seedDPUHealthConditions(dpu)
		conditions.EnsureConditions(dpu, provisioningv1.DPUConditions)

		setDPUReadySummary(dpu)

		expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionTrue, "Success")
	})

	t.Run("reports the error the install interface reported in the Error phase", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUError, append(healthy(),
			testCondition(provisioningv1.DPUCondError, metav1.ConditionTrue, "InstallationTerminated", "bfb-install failed"))...)

		setDPUReadySummary(dpu)

		provisioned := expectCondition(g, dpu, provisioningv1.DPUCondProvisioned, metav1.ConditionFalse, "Failure")
		g.Expect(provisioned.Message).To(Equal("bfb-install failed"))
		expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionFalse, "Failure")
	})

	t.Run("reports the Error phase when no error was reported", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUError, healthy()...)

		setDPUReadySummary(dpu)

		provisioned := expectCondition(g, dpu, provisioningv1.DPUCondProvisioned, metav1.ConditionFalse, "Failure")
		g.Expect(provisioned.Message).To(Equal(dpuErrorPhaseMessage))
		expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionFalse, "Failure")
	})

	t.Run("reports the deletion in the Deleting phase", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUDeleting, healthy()...)

		setDPUReadySummary(dpu)

		provisioned := expectCondition(g, dpu, provisioningv1.DPUCondProvisioned, metav1.ConditionFalse, "AwaitingDeletion")
		g.Expect(provisioned.Message).To(Equal(dpuDeletingMessage))
		expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionFalse, "AwaitingDeletion")
	})

	t.Run("reports the deletion as soon as the DPU is marked for deletion", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUReady, healthy()...)
		dpu.DeletionTimestamp = ptr.To(metav1.Now())

		setDPUReadySummary(dpu)

		expectCondition(g, dpu, provisioningv1.DPUCondProvisioned, metav1.ConditionFalse, "AwaitingDeletion")
		expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionFalse, "AwaitingDeletion")
	})

	t.Run("sets the health conditions Unknown outside the Ready phase", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUNodeEffect, healthy()...)

		setDPUReadySummary(dpu)

		for _, conditionType := range []provisioningv1.DPUConditionType{provisioningv1.DPUCondNodeReady, provisioningv1.DPUCondEWNICsReady} {
			cond := expectCondition(g, dpu, conditionType, metav1.ConditionUnknown, "Pending")
			g.Expect(cond.Message).To(Equal(dpuNotInReadyPhaseMessage))
		}
		expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionFalse, "Pending")
	})

	t.Run("does not report a DPU that returns to the Ready phase as Ready before the Ready handler has run", func(t *testing.T) {
		g := NewWithT(t)
		dpu := newConditionsTestDPU(provisioningv1.DPUNodeEffectRemoval, healthy()...)
		setDPUReadySummary(dpu)

		// The Node Effect Removal handler moves the DPU to the Ready phase.
		dpu.Status.Phase = provisioningv1.DPUReady
		setDPUReadySummary(dpu)

		expectCondition(g, dpu, provisioningv1.DPUCondProvisioned, metav1.ConditionTrue, "Success")
		expectCondition(g, dpu, provisioningv1.DPUCondNodeReady, metav1.ConditionUnknown, "Pending")
		expectCondition(g, dpu, provisioningv1.DPUCondEWNICsReady, metav1.ConditionUnknown, "Pending")
		ready := expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionFalse, "Pending")
		g.Expect(ready.Message).To(Equal("The following conditions are not ready:\n* NodeReady\n* EWNICsReady"))

		// The Ready handler finds the DPU healthy.
		for _, conditionType := range provisioningv1.DPUHealthConditions {
			conditions.AddTrue(dpu, conditionType)
		}
		setDPUReadySummary(dpu)

		expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionTrue, "Success")
	})

	t.Run("does not let a step condition hold Ready back and leaves it as it is", func(t *testing.T) {
		g := NewWithT(t)
		reconfiguring := testCondition(provisioningv1.DPUCondReconfiguring, metav1.ConditionFalse, "ReconfigCompleted", "1")
		reconfiguring.ObservedGeneration = 0
		hostNetwork := testCondition(provisioningv1.DPUCondHostNetworkReady, metav1.ConditionFalse, "HostNetworkNotReady", "")
		hostNetwork.ObservedGeneration = 0
		dpu := newConditionsTestDPU(provisioningv1.DPUReady, append(healthy(), reconfiguring, hostNetwork)...)

		setDPUReadySummary(dpu)

		expectCondition(g, dpu, provisioningv1.DPUCondReady, metav1.ConditionTrue, "Success")
		g.Expect(dpu.Status.Conditions).To(ContainElements(reconfiguring, hostNetwork))
	})
}
