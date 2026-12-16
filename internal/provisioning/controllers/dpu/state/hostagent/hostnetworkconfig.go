/*
Copyright 2025 NVIDIA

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

package hostagent

import (
	"context"
	"fmt"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// hostNVConfigPostRebootGracePeriod is how long SetupNetwork waits for the host agent to re-verify host PF NVConfig
// after a host NVConfig power cycle before failing the DPU to DPUError.
const hostNVConfigPostRebootGracePeriod = time.Minute

// SetupNetwork advances a DPU from Host Network Configuration once host networking is ready,
// or coordinates a host power cycle when host PF NVConfig changes require one.
func SetupNetwork(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext) (provisioningv1.DPUStatus, error) {
	state := dpu.Status.DeepCopy()
	if !dpu.DeletionTimestamp.IsZero() {
		state.Phase = provisioningv1.DPUDeleting
		return *state, nil
	}
	_, condition := cutil.GetDPUCondition(&dpu.Status, string(provisioningv1.DPUCondHostNetworkReady))
	if condition != nil && condition.Status == metav1.ConditionTrue {
		state.Phase = provisioningv1.DPUClusterConfig
		return *state, nil
	}
	if condition != nil && condition.Status == metav1.ConditionFalse && condition.Reason == cutil.ReasonHostPowerCycleRequired {
		if hostNVConfigRebootCompleted(dpu) {
			// Allow the host agent a few retry ticks (up to hostNVConfigPostRebootGracePeriod) after rebooting
			// before failing, in case the first post-reboot query races firmware readiness or stale Next Boot state.
			if !condition.LastTransitionTime.IsZero() && time.Since(condition.LastTransitionTime.Time) < hostNVConfigPostRebootGracePeriod {
				return *state, nil
			}
			err := fmt.Errorf("host PF NVConfig still requires a power cycle after rebooting")
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondHostNetworkReady.String(), err, cutil.ReasonHostPowerCycleRequired, err.Error()))
			state.Phase = provisioningv1.DPUError
			return *state, nil
		}
		// Only Drain drains the host before the power cycle. Every other nodeEffect (NoEffect, customLabel,
		// taint, customAction, hold) would power-cycle a live host, so fail those DPUs to Error.
		if cutil.IsInPlaceReconfigInProgress(dpu) && !dpu.Spec.NodeEffect.IsDrain() {
			err := fmt.Errorf("host PF NVConfig requires a host power cycle during in-place reconfiguration, which is only allowed with nodeEffect Drain; use Drain instead")
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondHostNetworkReady.String(), err, cutil.ReasonHostPowerCycleRequired, err.Error()))
			state.Phase = provisioningv1.DPUError
			return *state, nil
		}
		if err := dutil.InitializeDPURebootStatus(ctx, dpu, state, ctrlCtx, provisioningv1.DPUHostNetworkConfiguration); err != nil {
			err = fmt.Errorf("failed to initialize reboot status: %w", err)
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondHostNetworkReady.String(), err, cutil.ReasonHostPowerCycleRequired, err.Error()))
			return *state, nil
		}
		meta.RemoveStatusCondition(&state.Conditions, string(provisioningv1.DPUCondHostNetworkReady))
		state.Phase = provisioningv1.DPURebooting
	}
	return *state, nil
}

// hostNVConfigRebootCompleted reports whether the DPU has just returned from a reboot that was requested to apply
// host PF NVConfig. The first reboot DPUConfig requests also returns to this phase, so the reboot's source is checked too.
func hostNVConfigRebootCompleted(dpu *provisioningv1.DPU) bool {
	if dpu.Status.PreviousPhase != provisioningv1.DPURebooting {
		return false
	}
	_, rebooted := cutil.GetDPUCondition(&dpu.Status, provisioningv1.DPUCondRebooted.String())
	return rebooted != nil && rebooted.Status == metav1.ConditionTrue && rebooted.Reason == cutil.ReasonHostNVConfigPowerCycleCompleted
}
