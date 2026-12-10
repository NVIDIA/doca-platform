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

package cmx

import (
	"context"
	"fmt"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	reasonTaskSubmitted       = "TaskSubmitted"
	reasonFailToPersistTaskID = "FailToPersistTaskID"
)

// inFlightCondition returns step's condition for a task the BMC just accepted.
func inFlightCondition(step provisioningv1.DPUConditionType, taskID string) *metav1.Condition {
	c := cutil.NewCondition(string(step), nil, reasonTaskSubmitted, fmt.Sprintf("Redfish task %s accepted", taskID))
	c.Status = metav1.ConditionFalse
	return c
}

// isTaskSlotFree re-reads the DPU from the API and reports whether step may submit a new Redfish
// task: the DPU is still in the phase the caller runs for, the slot is empty and step is not done.
func isTaskSlotFree(ctx context.Context, reader client.Reader, dpu *provisioningv1.DPU, done func(*provisioningv1.DPUStatus) bool) (bool, error) {
	latest := &provisioningv1.DPU{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(dpu), latest); err != nil {
		return false, fmt.Errorf("re-read DPU before submitting a Redfish task: %w", err)
	}
	if err := checkSameDPU(latest, dpu); err != nil {
		return false, err
	}
	if latest.Status.Phase != dpu.Status.Phase {
		log.FromContext(ctx).Info("cached DPU phase is behind the API; not submitting a Redfish task this reconcile",
			"cachedPhase", dpu.Status.Phase, "apiPhase", latest.Status.Phase)
		return false, nil
	}
	if latest.Status.RedfishTaskID != nil || done(&latest.Status) {
		log.FromContext(ctx).Info("cached DPU is behind the API; not submitting a Redfish task this reconcile",
			"apiTaskID", latest.Status.RedfishTaskID)
		return false, nil
	}
	return true, nil
}

// checkSameDPU fails when the DPU read from the API is not the object the reconcile started with.
// A cached DPU without a UID (tests) is not checked.
func checkSameDPU(latest, dpu *provisioningv1.DPU) error {
	if dpu.UID != "" && latest.UID != dpu.UID {
		return fmt.Errorf("DPU %s/%s was replaced (UID %s, expected %s)", dpu.Namespace, dpu.Name, latest.UID, dpu.UID)
	}
	return nil
}

// conditionTrue returns a done check for conditions that are True once their step finished.
func conditionTrue(step provisioningv1.DPUConditionType) func(*provisioningv1.DPUStatus) bool {
	return func(s *provisioningv1.DPUStatus) bool {
		_, c := cutil.GetDPUCondition(s, string(step))
		return c != nil && c.Status == metav1.ConditionTrue
	}
}

// patchLatestStatus re-reads the DPU from the API, lets mutate change it, and writes the change
// with an optimistic lock, retrying on conflict.
func patchLatestStatus(ctx context.Context, ctrlCtx *dutil.ControllerContext, dpu *provisioningv1.DPU, mutate func(latest *provisioningv1.DPU) (bool, error)) error {
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &provisioningv1.DPU{}
		if err := ctrlCtx.UncachedReader().Get(ctx, client.ObjectKeyFromObject(dpu), latest); err != nil {
			return err
		}
		if err := checkSameDPU(latest, dpu); err != nil {
			return err
		}
		base := latest.DeepCopy()
		apply, err := mutate(latest)
		if err != nil || !apply {
			return err
		}
		return ctrlCtx.Status().Patch(ctx, latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
}

// recordTaskSubmittedWith persists a task the BMC just accepted: redfishTaskId, cond, and any
// extra status changes in one write, only while the slot is empty.
//
// extra may raise PendingFirmwareRebootType. The API copy can already owe a stronger reboot than the
// cached DPU showed, and extra keeps it there. After a successful write, state takes the reboot the
// API now holds, so the deferred status patch does not replace it with the weaker value computed from
// the stale cache.
func recordTaskSubmittedWith(ctx context.Context, ctrlCtx *dutil.ControllerContext, dpu *provisioningv1.DPU, state *provisioningv1.DPUStatus, cond *metav1.Condition, taskID string, extra func(*provisioningv1.DPUStatus)) error {
	if taskID == "" {
		return fmt.Errorf("record Redfish task: empty task id")
	}
	id := taskID
	state.RedfishTaskID = &id
	cutil.SetDPUCondition(state, cond.DeepCopy())
	if extra != nil {
		extra(state)
	}

	var persistedReboot provisioningv1.FirmwareRebootType
	err := patchLatestStatus(ctx, ctrlCtx, dpu, func(latest *provisioningv1.DPU) (bool, error) {
		if cur := latest.Status.RedfishTaskID; cur != nil && *cur != taskID {
			return false, fmt.Errorf("task slot already holds Redfish task %s", *cur)
		}
		latest.Status.RedfishTaskID = &id
		cutil.SetDPUCondition(&latest.Status, cond.DeepCopy())
		if extra != nil {
			extra(&latest.Status)
		}
		persistedReboot = latest.Status.PendingFirmwareRebootType
		return true, nil
	})
	if err != nil {
		err = fmt.Errorf("record Redfish task %s: %w", taskID, err)
		log.FromContext(ctx).Error(err, "BMC accepted the task but recording it failed; keeping it for the deferred status patch")
		failed := cutil.NewCondition(cond.Type, err, reasonFailToPersistTaskID, err.Error())
		cutil.SetDPUCondition(state, failed)
		return err
	}
	if extra != nil {
		state.PendingFirmwareRebootType = persistedReboot
	}
	return nil
}

// releaseTask persists giving up task taskID: redfishTaskId cleared and, when cond is set, the
// failure condition, in one write, and only while the slot still holds taskID.
func releaseTask(ctx context.Context, ctrlCtx *dutil.ControllerContext, dpu *provisioningv1.DPU, state *provisioningv1.DPUStatus, taskID string, cond *metav1.Condition) error {
	released := false
	err := patchLatestStatus(ctx, ctrlCtx, dpu, func(latest *provisioningv1.DPU) (bool, error) {
		released = false
		if cur := latest.Status.RedfishTaskID; cur == nil || *cur != taskID {
			return false, nil
		}
		latest.Status.RedfishTaskID = nil
		if cond != nil {
			cutil.SetDPUCondition(&latest.Status, cond.DeepCopy())
		}
		released = true
		return true, nil
	})
	if err != nil {
		err = fmt.Errorf("release Redfish task %s: %w", taskID, err)
		log.FromContext(ctx).Error(err, "Could not persist releasing the Redfish task; keeping it and retrying next reconcile")
		return err
	}
	if released {
		state.RedfishTaskID = nil
		if cond != nil {
			cutil.SetDPUCondition(state, cond.DeepCopy())
		}
	}
	return nil
}
