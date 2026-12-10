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
	"net/http"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rc "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	dpuOSRunningState                   string = "OsIsRunning"
	cmxOSRunningState                   string = "OSRunning"
	hostlessSystemResetTriggered        string = "RedfishSystemResetTriggered"
	hostlessSOCForceResetTriggered      string = "RedfishSOCForceResetTriggered"
	hostlessRebootWaiting               string = "WaitingForDPUOSRunning"
	hostlessRebootWaitingForAgent       string = "WaitingForDPUAgentRestarted"
	hostlessRebootTriggeredLegacy       string = "RedfishGracefulRestartTriggered"
	hostlessForceRestartTriggeredLegacy string = "RedfishForceRestartTriggered"

	// armShutdownWaitTimeout bounds how long we wait for the DPU Arm to report a powered-off state
	// after a System Level Reset shutdown.
	armShutdownWaitTimeout = 5 * time.Minute
)

// Rebooting runs the Rebooting phase for BlueField4CMX DPUs.
func Rebooting(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx)

	state, dpuNode, done, err := dutil.StartRebooting(ctx, dpu, ctrlCtx)
	if done || err != nil {
		return *state, err
	}

	if dpu.Status.Hostless {
		return reconcileHostlessReboot(ctx, dpu, state, ctrlCtx)
	}

	skipHW, err := cutil.ShouldSkipHWProvisioning(ctx, ctrlCtx.Client, dpu)
	if err != nil {
		logger.V(3).Info("Failed to check skip-hw-provisioning label, assuming real hardware", "error", err)
	}
	if skipHW {
		logger.Info("skip-hw-provisioning label set - skipping power cycle")
		cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondRebooted, "", ""))
		state.Phase = provisioningv1.DPUClusterConfig
		return *state, nil
	}

	switch {
	case dpuNode.Spec.NodeRebootMethod == nil:
		err := fmt.Errorf("DPUNode %s has no node reboot method", dpuNode.Name)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondRebooted.String(), err, "NodeRebootMethodNotProvided", err.Error()))
		state.Phase = provisioningv1.DPUError
		return *state, nil
	case dpuNode.Spec.NodeRebootMethod.GNOI != nil || dpuNode.Spec.NodeRebootMethod.HostAgent != nil: //nolint:staticcheck // GNOI is deprecated but invalid for Redfish.
		err := fmt.Errorf("DPUNode %s uses a host-agent reboot method, which is not supported by the Redfish reboot handler", dpuNode.Name)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondRebooted.String(), err, "HostAgentRebootMethodNotSupported", err.Error()))
		state.Phase = provisioningv1.DPUError
		return *state, nil
	case dpuNode.Spec.NodeRebootMethod.External != nil || dpuNode.Spec.NodeRebootMethod.Script != nil:
		if state.RebootStatus != nil && state.RebootStatus.Phase == provisioningv1.RebootStatusWaitForShutdown {
			return reconcileWaitForArmShutdown(ctx, dpu, state, ctrlCtx)
		}
		return dutil.CompleteRebooting(ctx, dpu, state, ctrlCtx.Options.ZeroTrustProvisioningFlow()), nil
	case dpuNode.Spec.NodeRebootMethod.None != nil:
		err := fmt.Errorf("DPUNode %s uses nodeRebootMethod none, but DPU %s is not marked hostless", dpuNode.Name, dpu.Name)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondRebooted.String(), err, "HostlessStatusNotSet", err.Error()))
		state.Phase = provisioningv1.DPUError
		return *state, nil
	default:
		err := fmt.Errorf("DPUNode %s has an unsupported node reboot method", dpuNode.Name)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondRebooted.String(), err, "UnsupportedNodeRebootMethod", err.Error()))
		state.Phase = provisioningv1.DPUError
		return *state, nil
	}
}

// reconcileHostlessReboot reboots a hostless CMX node with ComputerSystem.Reset ForceRestart on
// System_0 and waits until the BMC reports the OS running and the dpu-agent has restarted.
func reconcileHostlessReboot(ctx context.Context, dpu *provisioningv1.DPU, state *provisioningv1.DPUStatus, ctrlCtx *dutil.ControllerContext) (provisioningv1.DPUStatus, error) {
	readCtx, cancelRead := rc.ReadContext(ctx)
	defer cancelRead()
	client, err := redfishClientForDPU(readCtx, dpu, ctrlCtx)
	if err != nil {
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondRebooted.String(), err, "FailedToCreateClient", err.Error()))
		return *state, err
	}

	if state.RebootStatus == nil {
		now := metav1.Now()
		method := provisioningv1.RebootMethodPowerCycle
		state.RebootStatus = &provisioningv1.RebootStatus{
			Phase:              provisioningv1.RebootStatusPending,
			Method:             &method,
			Reason:             "RebootRequested",
			Message:            "hostless DPU reboot requested",
			LastTransitionTime: &now,
		}
	}

	if state.RebootStatus.Phase != provisioningv1.RebootStatusPending {
		return dutil.CompleteRebooting(ctx, dpu, state, ctrlCtx.Options.ZeroTrustProvisioningFlow()), nil
	}

	if !hostlessRebootStarted(state.RebootStatus.Reason) {
		// Capture the agent startup baseline before the reset is sent. The read goes to the API
		// server because the reconcile's copy can lag the agent. A startup reported after the reset
		// must not be absorbed into the baseline, or the reboot would wait for a restart that never
		// comes.
		if startup, err := agentStartupTimeFromAPI(ctx, dpu, ctrlCtx); err != nil {
			log.FromContext(ctx).Info("could not read the DPU agent startup time, keeping the reconcile's copy", "error", err.Error())
			if state.AgentStatus != nil && state.AgentStatus.LastStartupTime != nil {
				state.AgentLastStartupTime = state.AgentStatus.LastStartupTime.DeepCopy()
			}
		} else if startup != nil {
			state.AgentLastStartupTime = startup
		}
		if _, err := client.ForceRestartDPUArm(ctx); err != nil {
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondRebooted.String(), err, "FailedToTriggerRedfishSystemReset", err.Error()))
			return *state, err
		}
		dutil.UpdateRebootStatus(state, provisioningv1.RebootStatusPending, hostlessSystemResetTriggered,
			"Redfish ComputerSystem.Reset ForceRestart triggered for hostless CMX node")
		setHostlessRebootPendingCondition(state, state.RebootStatus.Reason, state.RebootStatus.Message)
		return *state, nil
	}

	resp, system, err := client.GetSystem(readCtx)
	if err != nil {
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondRebooted.String(), err, "FailedToGetSystem", err.Error()))
		return *state, err
	}
	if resp == nil || resp.StatusCode() != http.StatusOK || system == nil {
		err := fmt.Errorf("unexpected Redfish GetSystem response while waiting for hostless reboot")
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondRebooted.String(), err, "UnexpectedRedfishSystemStatus", err.Error()))
		return *state, err
	}
	if !hostlessOSRunning(system) {
		dutil.UpdateRebootStatus(state, provisioningv1.RebootStatusPending, hostlessRebootWaiting,
			fmt.Sprintf("waiting for DPU OS to report %q or %q, current state is %q", dpuOSRunningState, cmxOSRunningState, hostlessBootState(system)))
		setHostlessRebootPendingCondition(state, hostlessRebootWaiting, state.RebootStatus.Message)
		return *state, nil
	}

	if !hasFreshDPUAgentStartup(dpu) {
		dutil.UpdateRebootStatus(state, provisioningv1.RebootStatusPending, hostlessRebootWaitingForAgent,
			"waiting for DPU agent to report a fresh startup after Redfish reboot")
		setHostlessRebootPendingCondition(state, hostlessRebootWaitingForAgent, state.RebootStatus.Message)
		return *state, nil
	}

	dutil.UpdateRebootStatus(state, provisioningv1.RebootStatusSucceeded, "", "")
	cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondRebooted, "", ""))
	return dutil.CompleteRebooting(ctx, dpu, state, ctrlCtx.Options.ZeroTrustProvisioningFlow()), nil
}

// reconcileWaitForArmShutdown holds the External/Script host reboot until the DPU reports powered
// off or armShutdownWaitTimeout elapses.
func reconcileWaitForArmShutdown(ctx context.Context, dpu *provisioningv1.DPU, state *provisioningv1.DPUStatus, ctrlCtx *dutil.ControllerContext) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx)

	readCtx, cancelRead := rc.ReadContext(ctx)
	defer cancelRead()
	client, err := redfishClientForDPU(readCtx, dpu, ctrlCtx)
	if err != nil {
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondRebooted.String(), err, "FailedToCreateClient", err.Error()))
		return *state, err
	}

	resp, system, err := client.GetSystem(readCtx)
	if err != nil {
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondRebooted.String(), err, "FailedToGetRedfishSystem", err.Error()))
		return *state, err
	}
	if resp.StatusCode() != http.StatusOK {
		err := fmt.Errorf("failed to get Redfish system status: %s", resp.Status())
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondRebooted.String(), err, "UnexpectedRedfishSystemStatus", err.Error()))
		return *state, err
	}

	if !isDPUArmPoweredOff(system) {
		logger.V(3).Info("waiting for DPU Arm to power off", "dpu", dpu.Name,
			"powerState", system.PowerState, "statusState", system.Status.State)
		timedOut := state.RebootStatus != nil && state.RebootStatus.LastTransitionTime != nil &&
			time.Since(state.RebootStatus.LastTransitionTime.Time) > armShutdownWaitTimeout
		if timedOut {
			logger.Info("timed out waiting for DPU Arm to report a powered-off state; proceeding with host reboot",
				"severity", "warning", "dpu", dpu.Name, "powerState", system.PowerState,
				"statusState", system.Status.State, "timeout", armShutdownWaitTimeout.String())
			dutil.UpdateRebootStatus(state, provisioningv1.RebootStatusPending, "DPUArmShutdownWaitTimeout",
				fmt.Sprintf("timed out after %s waiting for DPU Arm to power off (last PowerState %q, Status.State %q); proceeding with host reboot",
					armShutdownWaitTimeout, system.PowerState, system.Status.State))
			return *state, nil
		}
		waitErr := fmt.Errorf("waiting for DPU Arm to power off after System Level Reset shutdown")
		dutil.UpdateRebootStatus(state, provisioningv1.RebootStatusWaitForShutdown, "WaitingForDPUArmShutdown", waitErr.Error())
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondRebooted.String(), waitErr, "WaitingForDPUArmShutdown", ""))
		return *state, nil
	}

	logger.Info("DPU Arm reported powered off; releasing host reboot gate", "dpu", dpu.Name,
		"powerState", system.PowerState, "statusState", system.Status.State)
	dutil.UpdateRebootStatus(state, provisioningv1.RebootStatusPending, "DPUArmPoweredOff",
		"DPU Arm reported powered off; releasing host reboot")
	return *state, nil
}

// isDPUArmPoweredOff reports whether the Redfish system state indicates the DPU has powered off.
func isDPUArmPoweredOff(system *rc.SystemInfo) bool {
	if system == nil {
		return false
	}
	switch system.PowerState {
	case "Paused", "Off":
		return true
	}
	return system.Status.State == "StandbyOffline"
}

// hostlessOSRunning reports whether the CMX BMC reports the OS as running.
func hostlessOSRunning(system *rc.SystemInfo) bool {
	return system.BootProgress.OemLastState == dpuOSRunningState || system.BootProgress.LastState == cmxOSRunningState
}

// hostlessBootState is the boot state shown in the CMX reboot wait message.
func hostlessBootState(system *rc.SystemInfo) string {
	if system.BootProgress.OemLastState != "" {
		return system.BootProgress.OemLastState
	}
	return system.BootProgress.LastState
}

// hostlessRebootStarted reports whether a hostless CMX reboot has already been triggered.
func hostlessRebootStarted(reason string) bool {
	return reason == hostlessSystemResetTriggered ||
		reason == hostlessSOCForceResetTriggered ||
		reason == hostlessForceRestartTriggeredLegacy ||
		reason == hostlessRebootTriggeredLegacy ||
		reason == hostlessRebootWaiting ||
		reason == hostlessRebootWaitingForAgent
}

// setHostlessRebootPendingCondition records the in-progress hostless reboot status on DPUCondRebooted.
func setHostlessRebootPendingCondition(state *provisioningv1.DPUStatus, reason, message string) {
	cutil.SetDPUCondition(state, &metav1.Condition{
		Type:    provisioningv1.DPUCondRebooted.String(),
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})
}

// hasFreshDPUAgentStartup reports whether the DPU agent has reported a startup newer than the
// baseline recorded in AgentLastStartupTime.
func hasFreshDPUAgentStartup(dpu *provisioningv1.DPU) bool {
	if dpu.Status.AgentLastStartupTime == nil ||
		dpu.Status.AgentStatus == nil ||
		dpu.Status.AgentStatus.LastStartupTime == nil {
		return false
	}
	return dpu.Status.AgentStatus.LastStartupTime.After(dpu.Status.AgentLastStartupTime.Time)
}

// agentStartupTimeFromAPI returns the DPU agent LastStartupTime read from the API server, bypassing
// the cache, or nil when the agent has not reported one.
func agentStartupTimeFromAPI(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext) (*metav1.Time, error) {
	latest := &provisioningv1.DPU{}
	if err := ctrlCtx.UncachedReader().Get(ctx, types.NamespacedName{Namespace: dpu.Namespace, Name: dpu.Name}, latest); err != nil {
		return nil, err
	}
	if latest.Status.AgentStatus == nil || latest.Status.AgentStatus.LastStartupTime == nil {
		return nil, nil
	}
	return latest.Status.AgentStatus.LastStartupTime.DeepCopy(), nil
}

// redfishClientForDPU fetches the DPUDevice for dpu and acquires a Redfish client for it.
func redfishClientForDPU(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext) (*rc.Client, error) {
	dpuDevice := &provisioningv1.DPUDevice{}
	if err := ctrlCtx.Get(ctx, types.NamespacedName{Namespace: dpu.Namespace, Name: dpu.Spec.DPUDeviceName}, dpuDevice); err != nil {
		return nil, err
	}
	return ctrlCtx.RedfishProvider().AcquireForDevice(ctx, dpu.Namespace, dpuDevice)
}
