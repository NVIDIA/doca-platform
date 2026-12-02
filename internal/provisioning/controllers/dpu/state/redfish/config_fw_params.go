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

package redfish

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rc "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	waitingForBMCRShimReason      = "WaitingForBMCRShim"
	bmcRShimWaitTimeoutReason     = "BMCRShimWaitTimeout"
	armPowerOnTimeoutReason       = "DPUArmPowerOnTimeout"
	lowPowerStandbyReason         = "BMCRShimUnavailableLowPowerStandby"
	waitingForHostPrivilegeReason = "WaitingForHostPrivilegeVerification"

	bmcRShimWaitTimeout           = 10 * time.Minute
	hostPrivilegeMaxRetries int32 = 2
)

var (
	// hostPrivilegeVerifyDelay is how long we wait after an accepted HostPrivilegeConfig PATCH
	// before reading the pending value back. The BMC samples the NIC every 30s, so an earlier
	// read can still return the old value; 40s gives a safety buffer.
	hostPrivilegeVerifyDelay = 40 * time.Second
	hostPrivilegeNow         = time.Now
)

func ConfigFWParameters(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx)
	state := dpu.Status.DeepCopy()

	if !dpu.DeletionTimestamp.IsZero() {
		state.Phase = provisioningv1.DPUDeleting
		return *state, nil
	}

	device := &provisioningv1.DPUDevice{}
	if err := ctrlCtx.Get(ctx, types.NamespacedName{Namespace: dpu.Namespace, Name: dpu.Spec.DPUDeviceName}, device); err != nil {
		cutil.SetDPUCondition(state,
			cutil.NewCondition(
				provisioningv1.DPUCondFWConfigured.String(),
				err,
				"FailedToGetDPUDevice",
				err.Error()))

		return *state, err
	}

	if device.Labels[provisioningv1.DPUDeviceLabelSkipHWProvisioning] == "true" {
		logger.Info("skip-hw-provisioning label set - skipping firmware configuration")
		state.Phase = provisioningv1.DPUPrepareBFB
		cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondFWConfigured, "", ""))
		return *state, nil
	}

	if cutil.PreInstallAgentReported(dpu) && !cutil.PreInstallNVConfigReported(dpu) {
		// This phase waits on the agent with no timeout, so its RBAC has to be re-ensured on
		// every reconcile: a Role/RoleBinding garbage-collected with the previous DPUSet
		// generation would otherwise leave the agent 403-denied and the DPU stuck here forever.
		if err := cutil.EnsureDPUAgentRole(ctx, ctrlCtx.Client, dpu, device, ctrlCtx.Options.CATrustBundleConfigMapName); err != nil {
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToEnsureAgentRBAC", err.Error()))
			return *state, err
		}
		logger.V(2).Info("reprovision: waiting for agent preInstall NVConfigApplied before Config FW Parameters (Redfish)")
		return *state, nil
	}

	readCtx, cancelRead := rc.ReadContext(ctx)
	defer cancelRead()
	client, err := ctrlCtx.RedfishProvider().AcquireForDevice(readCtx, dpu.Namespace, device)
	if err != nil {
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToCreateClient", err.Error()))
		return *state, err
	}

	if dpu.Status.DPUType == provisioningv1.DPUTypeBlueField4 {
		return configureBF4HostPrivilege(ctx, client, state)
	}

	flavor := &provisioningv1.DPUFlavor{}
	if err := ctrlCtx.Get(ctx, types.NamespacedName{Namespace: dpu.Namespace, Name: dpu.Spec.DPUFlavor}, flavor); err != nil {
		if apierrors.IsNotFound(err) {
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "DPUFlavorNotFound", err.Error()))
			return *state, err
		}
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToGetDpuFlavor", err.Error()))
		return *state, err
	}

	_, system, err := client.GetSystem(readCtx)
	if err != nil {
		err = fmt.Errorf("failed to get system: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToGetSystem", err.Error()))
		return *state, err
	}
	if isDPUArmPoweredOff(system) {
		// A powered-off Arm invalidates any earlier BMC RShim request.
		removeCondition(state, provisioningv1.DPUCondFWBMCRShimRequested)
		_, armCond := cutil.GetDPUCondition(state, provisioningv1.DPUCondFWArmRestarted.String())
		timeout := ctrlCtx.Options.BF3ArmPowerOnTimeout
		switch {
		case armCond == nil || armCond.Status != metav1.ConditionTrue:
			if _, err := client.ForceRestartDPUArm(ctx); err != nil {
				err = fmt.Errorf("failed to reset DPU Arm: %w", err)
				cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToResetDPUArm", err.Error()))
				return *state, err
			}
			logger.Info("successfully reset DPU Arm. Waiting for DPU Arm to become powered on...")
			cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondFWArmRestarted, "", ""))
		case timeout > 0 && time.Since(armCond.LastTransitionTime.Time) > timeout:
			// Not terminal: an operator chassis reset must let provisioning continue by itself.
			reason := armPowerOnTimeoutReason
			msg := fmt.Sprintf("DPU Arm did not power on within %s after ForceRestart (PowerState %q, Status.State %q)",
				timeout, system.PowerState, system.Status.State)
			// LowPowerStandby is a BF3-only state; BF4 returns before this phase's RShim logic.
			if isLowPowerStandby(system) {
				reason = lowPowerStandbyReason
				msg += "; BMC RShim cannot attach in LowPowerStandby. Collect a BMC dump, then run 'ipmitool chassis power reset' on the DPU BMC; provisioning resumes automatically"
			}
			markStalled(ctx, state, dpu, ctrlCtx, reason, msg)
			return *state, nil
		}
		clearArmPowerOnStall(state)
		// Keep the message empty/stable so LastTransitionTime stays anchored for the timeout.
		waitErr := fmt.Errorf("waiting for DPU Arm to power on after ForceRestart")
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), waitErr, "WaitingForDPUArmPowerOn", ""))
		return *state, nil
	}

	// The marker gates the ownership-changing calls (once per request) and anchors the wait timer.
	_, requested := cutil.GetDPUCondition(state, provisioningv1.DPUCondFWBMCRShimRequested.String())
	if requested == nil {
		// Note: this does NOT terminate running rshim on host
		resp, _, err := client.DisableHostRshim(ctx)
		if err != nil {
			err = fmt.Errorf("failed to disable host Rshim: %w", err)
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToDisableHostRshim", err.Error()))
			return *state, err
		} else if resp.StatusCode() != http.StatusOK {
			err = fmt.Errorf("status code: %d is not OK", resp.StatusCode())
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToDisableHostRshim", err.Error()))
			return *state, err
		}
		logger.Info("successfully disabled host RShim")

		resp, _, err = client.EnableBMCRShim(ctx)
		if err != nil {
			err = fmt.Errorf("failed to enable BMC Rshim: %w", err)
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToEnableBMCRshim", err.Error()))
			return *state, err
		} else if resp.StatusCode() != http.StatusOK {
			err = fmt.Errorf("status code: %d is not OK", resp.StatusCode())
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToEnableBMCRshim", err.Error()))
			return *state, err
		}
		cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondFWBMCRShimRequested, "", ""))
		_, requested = cutil.GetDPUCondition(state, provisioningv1.DPUCondFWBMCRShimRequested.String())
	}

	enabled, _, err := client.GetBMCRShimEnabled(ctx)
	if err != nil {
		err = fmt.Errorf("failed to get BMC RShim status: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToGetBMCRShim", err.Error()))
		return *state, err
	}
	if !enabled {
		// BMC enable is asynchronous: PATCH success does not mean BmcRShimEnabled is true yet.
		if time.Since(requested.LastTransitionTime.Time) > bmcRShimWaitTimeout {
			markStalled(ctx, state, dpu, ctrlCtx, bmcRShimWaitTimeoutReason,
				fmt.Sprintf("BMC RShim not enabled %s after the request (PowerState %q, Status.State %q, OemLastState %q); see the Zero Trust RShim troubleshooting guide",
					bmcRShimWaitTimeout, system.PowerState, system.Status.State, system.BootProgress.OemLastState))
			return *state, nil
		}
		waitErr := fmt.Errorf("waiting for BMC RShim to become enabled")
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), waitErr, waitingForBMCRShimReason, ""))
		return *state, nil
	}
	logger.Info("BMC RShim is enabled")
	// Reset the per-attempt markers so a reprovision starts clean (a stale ArmRestarted would skip the ForceRestart).
	for _, t := range []provisioningv1.DPUConditionType{provisioningv1.DPUCondFWBMCRShimStalled, provisioningv1.DPUCondFWBMCRShimRequested, provisioningv1.DPUCondFWArmRestarted} {
		removeCondition(state, t)
	}

	state.Phase = provisioningv1.DPUPrepareBFB
	cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondFWConfigured, "", ""))
	return *state, nil
}

// isLowPowerStandby matches the signature seen when the BMC cannot attach rshim (redmine 5261461/5263635).
// It is a diagnostic-only subset of isDPUArmPoweredOff (no behavior depends on it) and only runs for BF3: BF4 returns before this phase's rshim logic.
func isLowPowerStandby(system *rc.SystemInfo) bool {
	return system != nil && system.PowerState == "Paused" && system.Status.State == "StandbyOffline" &&
		system.BootProgress.OemLastState == "LowPowerStandby"
}

// clearArmPowerOnStall removes a previous power-on warning when the Arm can keep waiting.
func clearArmPowerOnStall(state *provisioningv1.DPUStatus) {
	_, stalled := cutil.GetDPUCondition(state, provisioningv1.DPUCondFWBMCRShimStalled.String())
	if stalled != nil && (stalled.Reason == armPowerOnTimeoutReason || stalled.Reason == lowPowerStandbyReason) {
		removeCondition(state, provisioningv1.DPUCondFWBMCRShimStalled)
	}
}

// removeCondition removes every condition of the given type from the DPU status.
func removeCondition(state *provisioningv1.DPUStatus, condType provisioningv1.DPUConditionType) {
	state.Conditions = slices.DeleteFunc(state.Conditions, func(c metav1.Condition) bool { return c.Type == condType.String() })
}

// markStalled flags a wait that exceeded its bound without leaving the phase, and emits a Warning event once per reason.
func markStalled(ctx context.Context, state *provisioningv1.DPUStatus, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext, reason, msg string) {
	_, prev := cutil.GetDPUCondition(state, provisioningv1.DPUCondFWBMCRShimStalled.String())
	isNew := prev == nil || prev.Reason != reason
	cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondFWBMCRShimStalled, reason, msg))
	err := errors.New(msg)
	cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, reason, msg))
	if isNew {
		log.FromContext(ctx).Error(err, "Config FW Parameters stalled", "reason", reason)
		if ctrlCtx.Recorder != nil {
			ctrlCtx.Recorder.Event(dpu, corev1.EventTypeWarning, reason, msg)
		}
	}
}

// setHostPrivilegeWaitingCondition reports on FWConfigured that the handler waits to verify
// the given HostPrivilegeConfig PATCH attempt.
func setHostPrivilegeWaitingCondition(state *provisioningv1.DPUStatus, attempt int32) {
	msg := fmt.Sprintf("waiting %s to verify host privilege mode is %s (attempt %d/%d)",
		hostPrivilegeVerifyDelay, rc.HostPrivilegeModeRestricted, attempt, hostPrivilegeMaxRetries+1)
	cutil.SetDPUCondition(state, cutil.NewCondition(
		provisioningv1.DPUCondFWConfigured.String(),
		errors.New(msg),
		waitingForHostPrivilegeReason,
		msg))
}

// configureBF4HostPrivilege sets the pending BF4 host privilege mode to Restricted and advances
// to Update Firmware once the BMC reports it. The BMC can answer the PATCH with HTTP 200 and
// still store only part of the mode, so each PATCH is verified after hostPrivilegeVerifyDelay
// and repeated up to hostPrivilegeMaxRetries times. The retry state is cleared on leaving the
// phase.
func configureBF4HostPrivilege(ctx context.Context, client *rc.Client, state *provisioningv1.DPUStatus) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx)
	hp := state.HostPrivilegeConfig

	if hp != nil && hp.LastPatchTime != nil && hostPrivilegeNow().Sub(hp.LastPatchTime.Time) < hostPrivilegeVerifyDelay {
		setHostPrivilegeWaitingCondition(state, hp.Attempts)
		return *state, nil
	}

	// If we have a pending PATCH whose verification delay has elapsed, verify it via GET.
	if hp != nil && hp.LastPatchTime != nil {
		_, cfg, err := client.GetHostPrivilegeConfigSettings(ctx)
		if err != nil {
			err = fmt.Errorf("failed to get host privilege config: %w", err)
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToGetHostPrivilege", err.Error()))
			return *state, err
		}
		if cfg.PrivilegeMode == rc.HostPrivilegeModeRestricted {
			logger.Info("successfully verified host privilege is restricted via BMC", "attempts", hp.Attempts)
			state.Phase = provisioningv1.DPUUpdateFirmware
			state.HostPrivilegeConfig = nil
			// The PLDM submit gate treats any RedfishTaskID as an accepted update; only IDs
			// checkpointed inside DPUUpdateFirmware may count. Drop this run's per-update markers too,
			// so a stale Submitted cannot skip the submit and a stale Activated cannot skip activating
			// the new bundle.
			state.RedfishTaskID = nil
			removeCondition(state, provisioningv1.DPUCondFwBundleSubmitted)
			removeCondition(state, provisioningv1.DPUCondFwBundleArmShutdown)
			removeCondition(state, provisioningv1.DPUCondFwBundleActivated)
			cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondFWConfigured, "", ""))
			return *state, nil
		}

		if hp.Attempts > hostPrivilegeMaxRetries {
			err := fmt.Errorf("host privilege mode remained %q after %d attempts", cfg.PrivilegeMode, hp.Attempts)
			logger.Error(err, "failed to verify host privilege restricted after max retries")
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToSetHostPrivilege", err.Error()))
			state.Phase = provisioningv1.DPUError
			state.HostPrivilegeConfig = nil
			return *state, nil
		}

		logger.Info("host privilege mode not restricted after verification delay, retrying immediately",
			"privilegeMode", cfg.PrivilegeMode, "attempt", hp.Attempts, "maxAttempts", hostPrivilegeMaxRetries+1)
	}

	resp, _, err := client.SetHostPrivilegeRestricted(ctx)
	if err != nil {
		err = fmt.Errorf("failed to set host privilege to restricted: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToSetHostPrivilege", err.Error()))
		return *state, err
	} else if resp.StatusCode() != http.StatusOK {
		err = fmt.Errorf("status code: %d is not OK", resp.StatusCode())
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToSetHostPrivilege", err.Error()))
		return *state, err
	}

	if hp == nil {
		hp = &provisioningv1.HostPrivilegeConfigStatus{}
		state.HostPrivilegeConfig = hp
	}
	hp.Attempts++
	now := metav1.NewTime(hostPrivilegeNow())
	hp.LastPatchTime = &now
	logger.Info("set host privilege to restricted via BMC; waiting before verifying",
		"attempt", hp.Attempts, "maxAttempts", hostPrivilegeMaxRetries+1, "verifyDelay", hostPrivilegeVerifyDelay)
	setHostPrivilegeWaitingCondition(state, hp.Attempts)
	return *state, nil
}
