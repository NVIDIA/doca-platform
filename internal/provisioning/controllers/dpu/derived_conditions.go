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
	"slices"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	dpuDeletingMessage        = "DPU is being deleted"
	dpuErrorPhaseMessage      = "DPU is in the Error phase"
	dpuNotInReadyPhaseMessage = "DPU is not in the Ready phase"
	dpuNotProvisionedMessage  = "DPU provisioning is not complete"
)

// seedDPUHealthConditions sets the health conditions True on a DPU that an earlier release left
// in the Ready phase with Ready True and without them, so Ready does not drop before the Ready
// handler has run.
func seedDPUHealthConditions(dpu *provisioningv1.DPU) {
	if dpu.Status.Phase != provisioningv1.DPUReady ||
		!meta.IsStatusConditionTrue(dpu.Status.Conditions, provisioningv1.DPUCondReady.String()) {
		return
	}
	for _, conditionType := range provisioningv1.DPUHealthConditions {
		if conditions.Get(dpu, conditionType) == nil {
			conditions.AddTrue(dpu, conditionType)
		}
	}
}

// setDPUReadySummary derives Provisioned from the DPU phase. Ready summarizes
// Provisioned, the health conditions, and OOBNetworkReady when present.
// Step conditions are reported separately and do not contribute to Ready.
//
// The health conditions are the verdict of the Ready handler. Outside the Ready phase nothing
// evaluates them, so they are set to Unknown: a DPU that returns to the Ready phase is not Ready
// before the handler has run.
func setDPUReadySummary(dpu *provisioningv1.DPU) {
	setProvisionedCondition(dpu)
	if dpu.Status.Phase != provisioningv1.DPUReady {
		for _, conditionType := range provisioningv1.DPUHealthConditions {
			conditions.AddUnknown(dpu, conditionType, conditions.ReasonPending, dpuNotInReadyPhaseMessage)
		}
	}
	conditions.SetSummary(dpu, conditions.ExcludeFromSummary(conditionsOutsideSummary(dpu)...))
}

// setProvisionedCondition mirrors the phase on Provisioned.
func setProvisionedCondition(dpu *provisioningv1.DPU) {
	provisioned := conditions.ConditionType(provisioningv1.DPUCondProvisioned)
	phase := dpu.Status.Phase

	switch {
	case !dpu.DeletionTimestamp.IsZero() || phase == provisioningv1.DPUDeleting:
		conditions.AddFalse(dpu, provisioned, conditions.ReasonAwaitingDeletion, dpuDeletingMessage)
	case phase == provisioningv1.DPUError:
		conditions.AddFalse(dpu, provisioned, conditions.ReasonFailure, conditions.ConditionMessage(dpuErrorMessage(dpu)))
	case phase == provisioningv1.DPUReady:
		conditions.AddTrue(dpu, provisioned)
	default:
		conditions.AddFalse(dpu, provisioned, conditions.ReasonPending, dpuNotProvisionedMessage)
	}
}

// conditionsOutsideSummary returns the conditions on the DPU that Ready is not the summary of.
func conditionsOutsideSummary(dpu *provisioningv1.DPU) []conditions.ConditionType {
	var outside []conditions.ConditionType
	for _, condition := range dpu.Status.Conditions {
		conditionType := conditions.ConditionType(condition.Type)
		if !slices.Contains(provisioningv1.DPUSummaryConditions, conditionType) {
			outside = append(outside, conditionType)
		}
	}
	return outside
}

// dpuErrorMessage returns the error the install interface reported on the Error condition, or a
// generic message when the DPU reached the Error phase another way.
func dpuErrorMessage(dpu *provisioningv1.DPU) string {
	cond := meta.FindStatusCondition(dpu.Status.Conditions, provisioningv1.DPUCondError.String())
	if cond != nil && cond.Status == metav1.ConditionTrue && cond.Message != "" {
		return cond.Message
	}
	return dpuErrorPhaseMessage
}
