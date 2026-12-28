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
	"path"
	"strings"
	"sync"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rc "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/diag"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	"github.com/go-logr/logr"
	"github.com/go-resty/resty/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	types "k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	exceptionTaskState = "Exception"

	// reasonNoRegistryAddressForFamily marks OSInstalled when DPF has no bfb-registry address in
	// the IP family of the BMC.
	reasonNoRegistryAddressForFamily = "NoRegistryAddressForFamily"

	// osNotRunningReason marks the OSInstalled condition while the DPU is waiting for the OS and
	// dpu-agent. Its message doubles as the store for the last BootProgress read from the BMC.
	osNotRunningReason = "OSNotRunning"

	// bootProgressProbeInterval throttles the BMC BootProgress read. Reconciles run every
	// cutil.RequeueInterval (5s) for as long as the install takes.
	bootProgressProbeInterval = time.Minute
)

func Installing(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx)
	state := dpu.Status.DeepCopy()

	cutil.ConfirmDPUCondition(state, provisioningv1.DPUCondBFBPrepared)

	// Check if DPU deletion is requested during OS installation
	if !dpu.DeletionTimestamp.IsZero() {
		logger.Info("DPU deletion requested while in Installing state, cannot delete DPU during OS installation")
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), nil, "CannotDeleteWhileInstalling", "Cannot delete DPU during OS installation. Wait for completion or timeout."))
	}

	device := &provisioningv1.DPUDevice{}
	if err := ctrlCtx.Get(ctx, types.NamespacedName{Namespace: dpu.Namespace, Name: dpu.Spec.DPUDeviceName}, device); err != nil {
		logger.Error(err, "Failed to get DPUDevice")
		return *state, err
	}

	if err := verifyFirmwareAfterReboot(ctx, dpu, ctrlCtx, device, state); err != nil {
		return *state, err
	}

	// Check for installation timeout
	if err := dutil.CheckInstallationTimeout(state, ctrlCtx.Options.OSInstallTimeout); err != nil {
		logger.Info("OS installation timeout exceeded", "timeout", ctrlCtx.Options.OSInstallTimeout, "error", err)
		// Best-effort: append a SEL rail hint so an operator can spot
		// ATX/PCIe power drops. No client is constructed yet here, so pass
		// nil and let the helper build one. Hint is folded into err because
		// cutil.NewCondition uses err.Error() as the condition message.
		if hint := bestEffortRailHint(ctx, dpu, ctrlCtx, logger, nil); hint != "" {
			err = fmt.Errorf("%s. %s", err.Error(), hint)
		}
		if last := lastReportedWaitMessage(state); last != "" {
			err = fmt.Errorf("%s. Last reported: %s", err.Error(), last)
		}
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), err, "InstallationTimeout", err.Error()))
		clearInstallState(dpu.UID)
		state.Phase = provisioningv1.DPUError
		return *state, nil
	}

	if device.Labels[provisioningv1.DPUDeviceLabelSkipHWProvisioning] == "true" {
		logger.Info("skip-hw-provisioning label set - skipping BFB installation")
		cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondBFBTransferred, "", ""))
		cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondOSInstalled, "", ""))
		ctrlCtx.DPUInProvisioningMap.Remove(dutil.DPUID(dpu.UID))
		state.Phase = provisioningv1.DPURebooting
		return *state, nil
	}

	if dpu.Status.AgentStatus != nil && dpu.Status.AgentStatus.LastStartupTime != nil {
		if dpu.Status.DPUType != provisioningv1.DPUTypeBlueField4 {
			// The dpu-agent only starts once the BFB is installed and the new OS has booted, so the
			// install task must already have completed. The BMC may have rebooted after the task
			// finished and dropped it before we observed the final state, so mark the transfer as
			// done here and stop tracking the task.
			if dpu.Status.RedfishTaskID != nil {
				logger.Info("dpu-agent reported startup while a BFB install task was still being tracked; treating the task as completed", "taskID", *dpu.Status.RedfishTaskID)
			}
			cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondBFBTransferred, "", ""))
			state.RedfishTaskID = nil
		}

		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), nil, "OsInstalled", "OS installed, waiting for the DPU agent to start"))
		clearInstallState(dpu.UID)
		ctrlCtx.DPUInProvisioningMap.Remove(dutil.DPUID(dpu.UID))
		state.Phase = provisioningv1.DPUConfig
		logger.Info("installation finished")
		return *state, nil
	}

	msg := "Waiting for DPU OS to finish booting and start dpu-agent"
	if dpu.Status.DPUType == provisioningv1.DPUTypeBlueField4 {
		_, cond := cutil.GetDPUCondition(state, string(provisioningv1.DPUCondChangeBootTarget))
		if cond == nil || cond.Status != metav1.ConditionTrue {
			return installWithRetry(ctx, dpu, ctrlCtx, device, installOsBf4)
		}
	} else {
		_, cond := cutil.GetDPUCondition(state, string(provisioningv1.DPUCondBFBTransferred))
		if cond == nil || cond.Status != metav1.ConditionTrue {
			return installWithRetry(ctx, dpu, ctrlCtx, device, submitAndMonitorBfbInstallTask)
		}
	}

	if bootProgress := bootProgressState(ctx, dpu, ctrlCtx, logger); bootProgress != "" {
		msg = fmt.Sprintf("%s (BootProgress %s)", msg, bootProgress)
	} else if last := lastReportedWaitMessage(state); last != "" {
		// Throttled or unreadable this time round: keep reporting what was last read rather than
		// dropping back to the bare message, which would rewrite the condition on every reconcile.
		msg = last
	}

	logger.Info(msg)
	cond := cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), nil, osNotRunningReason, msg)
	cond.Status = metav1.ConditionFalse
	cutil.SetDPUCondition(state, cond)
	return *state, nil
}

// verifyFirmwareAfterReboot verifies the installed BF4 firmware after an OS-install reboot.
// It retries when the inventory cannot be read and moves the DPU to the error phase on a version mismatch.
func verifyFirmwareAfterReboot(
	ctx context.Context,
	dpu *provisioningv1.DPU,
	ctrlCtx *dutil.ControllerContext,
	device *provisioningv1.DPUDevice,
	state *provisioningv1.DPUStatus,
) error {
	_, cond := cutil.GetDPUCondition(state, string(provisioningv1.DPUCondFwBundleVerified))
	if dpu.Status.DPUType != provisioningv1.DPUTypeBlueField4 ||
		(cond != nil && cond.Status == metav1.ConditionTrue) ||
		dpu.Status.PreviousPhase != provisioningv1.DPURebooting {
		return nil
	}

	// Activation already triggered this reboot. Drop it so a later install pass does not reboot again.
	// installOsBf4 copies dpu.Status, so clear both the returned status and the object it reads.
	meta.RemoveStatusCondition(&state.Conditions, provisioningv1.DPUCondFwBundleActivated.String())
	meta.RemoveStatusCondition(&dpu.Status.Conditions, provisioningv1.DPUCondFwBundleActivated.String())
	meta.RemoveStatusCondition(&dpu.Status.Conditions, provisioningv1.DPUCondBFBPrepared.String())
	meta.RemoveStatusCondition(&state.Conditions, provisioningv1.DPUCondBFBPrepared.String())

	blueFieldSoftware := &provisioningv1.BlueFieldSoftware{}
	if err := ctrlCtx.Get(ctx, types.NamespacedName{Namespace: dpu.Namespace, Name: ptr.Deref(dpu.Spec.BlueFieldSoftware, "")}, blueFieldSoftware); err != nil {
		if apierrors.IsNotFound(err) {
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleVerified.String(), err, "BlueFieldSoftwareNotFound", err.Error()))
			return err
		}
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), err, "FailedToGetBlueFieldSoftware", err.Error()))
		return err
	}

	psid := ptr.Deref(device.Status.PSID, "")
	if psid == "" {
		err := fmt.Errorf("PSID is not set")
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleVerified.String(), err, "PSIDNotSet", err.Error()))
		return err
	}

	// Verify only when a PLDM bundle applies to this PSID.
	if _, ok := lookupByPSID(blueFieldSoftware.Spec.PldmFwBundle, psid); !ok {
		err := fmt.Errorf("PSID %s is not found in the PLDM bundle", psid)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleVerified.String(), err, "PSIDNotFoundInPLDMBundle", err.Error()))
		return err
	}

	readCtx, cancelRead := rc.ReadContext(ctx)
	defer cancelRead()

	client, err := ctrlCtx.RedfishProvider().AcquireForDevice(readCtx, dpu.Namespace, device)
	if err != nil {
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleVerified.String(), err, "FailedToCreateClient", err.Error()))
		return err
	}

	switch err := CheckFirmwareVersions(readCtx, client, blueFieldSoftware, psid); {
	case errors.Is(err, errVersionMismatch):
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleVerified.String(), err, "FirmwareVersionsMismatch", err.Error()))
		state.Phase = provisioningv1.DPUError
		return err
	case err != nil:
		log.FromContext(ctx).Info("post-reboot firmware verification failed, retrying", "reason", err.Error())
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleVerified.String(), err, "FirmwareVerificationFailed", err.Error()))
		return err
	default:
		log.FromContext(ctx).Info("firmware update completed successfully")
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleVerified.String(), nil, "FirmwareVerified", "Firmware verified successfully"))
		return nil
	}
}

// lastReportedWaitMessage returns the OSInstalled message previously recorded while waiting, or ""
// when the DPU has not been through the wait yet.
func lastReportedWaitMessage(state *provisioningv1.DPUStatus) string {
	_, cond := cutil.GetDPUCondition(state, string(provisioningv1.DPUCondOSInstalled))
	if cond == nil || cond.Reason != osNotRunningReason {
		return ""
	}
	return cond.Message
}

// bootProgressState renders the DPU Arm boot progress the BMC reports as the Redfish fields it
// came from, or "" when nothing was read — either because the probe is still throttled or because
// the BMC could not be reached. Callers treat the two the same: they fall back to the reading
// already recorded in the OSInstalled condition, so a BMC hiccup costs only the extra detail and
// never changes the condition the DPU would otherwise report.
//
// Both fields are reported because which one carries the answer varies, and not only by platform:
//
//	BF4 (Systems/BlueField_0) names the milestone in LastState ("OSRunning" once the OS is up),
//	    omitting OemLastState — except for codes it has no name for, where LastState is "OEM" and
//	    the raw 9-byte postcode lands in OemLastState instead.
//	BF3 (Systems/Bluefield) names its states in OemLastState ("OsIsRunning", "OsStarting", "UEFI",
//	    "BootRom", the crash-dump states, ...).
//
// Printing whichever are set keeps that split out of the control flow, and both arrive in the same
// GET, so the second field is free.
func bootProgressState(
	ctx context.Context,
	dpu *provisioningv1.DPU,
	ctrlCtx *dutil.ControllerContext,
	logger logr.Logger,
) string {
	if !checkInstallProgressState(dpu.UID) {
		return ""
	}
	readCtx, cancel := rc.ReadContext(ctx)
	defer cancel()
	dpuDevice := &provisioningv1.DPUDevice{}
	if err := ctrlCtx.Get(readCtx, types.NamespacedName{Namespace: dpu.Namespace, Name: dpu.Spec.DPUDeviceName}, dpuDevice); err != nil {
		logger.V(1).Info("boot progress probe: failed to fetch DPUDevice", "err", err)
		return ""
	}
	client, err := ctrlCtx.RedfishProvider().AcquireForDevice(readCtx, dpu.Namespace, dpuDevice)
	if err != nil {
		logger.V(1).Info("boot progress probe: failed to acquire client", "err", err)
		return ""
	}
	_, system, err := client.GetSystem(readCtx)
	if err != nil || system == nil {
		logger.V(1).Info("boot progress probe: failed to get Redfish system", "err", err)
		return ""
	}
	var fields []string
	if s := system.BootProgress.LastState; s != "" {
		fields = append(fields, fmt.Sprintf("LastState=%q", s))
	}
	if s := system.BootProgress.OemLastState; s != "" {
		fields = append(fields, fmt.Sprintf("OemLastState=%q", s))
	}
	return strings.Join(fields, " ")
}

// BFB installs, BF4 ARM transfers and PLDM firmware updates are all long-running Redfish tasks
// polled the same way
const (
	msgTaskSubmitted = "redfish task submitted"
	msgTaskProgress  = "redfish task progress"

	opBFBInstall     = "bfb-install"
	opBF4ArmTransfer = "bf4-arm-transfer"
	opPLDMFirmware   = "pldm-firmware-update"
)

// taskSubmittedFields describes a newly accepted Redfish task.
func taskSubmittedFields(operation string, taskInfo *rc.TaskInfo) []any {
	return []any{
		"operation", operation,
		"taskID", taskInfo.ID,
		"taskState", taskInfo.TaskState,
		"taskStatus", taskInfo.TaskStatus,
	}
}

// taskProgressFields describes one progress poll of a Redfish task. The BMC pulls the image
// itself.
func taskProgressFields(operation, taskID string, prog *rc.TaskProgress) []any {
	return []any{
		"operation", operation,
		"taskID", taskID,
		"percentComplete", prog.PercentComplete,
		"taskState", prog.TaskState,
		"taskStatus", prog.TaskStatus,
	}
}

// withInstallElapsed appends how long the OS installation has been running. It shares the anchor
// used by dutil.CheckInstallationTimeout, so a progress line and a timeout error report the same
// interval and a reader can see how close a slow transfer is to being failed.
func withInstallElapsed(fields []any, state *provisioningv1.DPUStatus) []any {
	if elapsed, ok := dutil.InstallElapsed(state); ok {
		return append(fields, "installElapsed", elapsed.Round(time.Second))
	}
	return fields
}

type installBFOSFn func(context.Context, *provisioningv1.DPU, *dutil.ControllerContext, *provisioningv1.DPUDevice) (provisioningv1.DPUStatus, error)

// installWithRetry runs one OS install attempt per reconcile. Failures wrapped
// as restartOSInstallError stay in OS Installing (controller RequeueAfter
// retries later) until Options.OSInstallRetries is exhausted, then transition
// to Error. Other errors are returned as-is. The retry counter is not cleared
// on nil: install helpers also return nil while in progress (task polls,
// waiting on another update). It is cleared when OSInstallRetries is exhausted,
// or when installation finishes successfully.
//
// A failed run costs one retry, and only once its failed task is released. Counting before the
// release would spend a retry on a release that then fails, and the next reconcile would count the
// same failed task again. A release that finds the task already gone from the API means an earlier
// reconcile handled this failure, so it is not counted again.
func installWithRetry(
	ctx context.Context,
	dpu *provisioningv1.DPU,
	ctrlCtx *dutil.ControllerContext,
	dpuDevice *provisioningv1.DPUDevice,
	fn installBFOSFn,
) (provisioningv1.DPUStatus, error) {
	state, err := fn(ctx, dpu, ctrlCtx, dpuDevice)
	if err == nil {
		return state, nil
	}
	if !isRestartOSInstallError(err) {
		return state, err
	}

	logger := log.FromContext(ctx)
	state.Phase = provisioningv1.DPUOSInstalling
	if id := state.RedfishTaskID; id != nil {
		// The failure condition fn set no longer marks the step in flight; drop the task id in one
		// write, so the retry submits a new task instead of polling the failed one. If the write
		// fails, return its error without counting: the next reconcile releases the task again.
		if releaseErr := releaseTask(ctx, ctrlCtx, dpu, &state, *id, nil); releaseErr != nil {
			return state, releaseErr
		}
		// releaseTask clears the working copy only after a write that landed. If the id is still
		// there, the API no longer held this task: another reconcile already released it and
		// counted the failure.
		if state.RedfishTaskID != nil {
			logger.Info("failed Redfish task was already released; not counting the failure again", "taskID", *id)
			return state, err
		}
	}

	maxRuns := osInstallRetries(ctrlCtx.Options)
	// Start a new OS install run up to maxRuns times.
	count := incrementInstallRetryCounter(dpu.UID)
	if count >= maxRuns {
		logger.Info("max number of OS installation runs reached", "maxRuns", maxRuns, "lastError", err)
		clearInstallState(dpu.UID)
		state.Phase = provisioningv1.DPUError
		return state, nil
	}

	logger.Info("installation failed, will retry", "attempt", count, "maxRuns", maxRuns, "error", err)
	return state, err
}

func osInstallRetries(opts dutil.DPUOptions) int {
	if opts.OSInstallRetries > 0 {
		return int(opts.OSInstallRetries)
	}
	return int(dutil.DefaultOSInstallRetries)
}

func installOsBf4(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext, dpuDevice *provisioningv1.DPUDevice) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx).WithValues("bmc", dpuDevice.BMCAddress())
	ctx = log.IntoContext(ctx, logger)
	state := dpu.Status.DeepCopy()
	logger.Info("installing OS for BlueField 4")

	bfbRegistryAddr, err := getBFBRegistryAddress(ctx, ctrlCtx, dpuDevice)
	if err != nil {
		err = fmt.Errorf("failed to get bfb-registry address: %w", err)
		setBFBRegistryAddressFailure(state, provisioningv1.DPUCondOSInstalled, err)
		return *state, err
	}

	bluefieldSoftware := &provisioningv1.BlueFieldSoftware{}
	if err := ctrlCtx.Get(ctx, types.NamespacedName{Namespace: dpu.Namespace, Name: ptr.Deref(dpu.Spec.BlueFieldSoftware, "")}, bluefieldSoftware); err != nil {
		err = fmt.Errorf("failed to get bluefield software: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), err, "FailToGetBlueFieldSoftware", err.Error()))
		return *state, err
	}

	if bluefieldSoftware.Status.Phase != provisioningv1.BlueFieldSoftwareReady {
		err = fmt.Errorf("bluefield software is not ready")
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), err, "BlueFieldSoftwareIsNotReady", err.Error()))
		return *state, err
	}

	schemes := []string{"http://", "https://"}
	for _, prefix := range schemes {
		bfbRegistryAddr = strings.TrimPrefix(bfbRegistryAddr, prefix)
	}

	readCtx, cancelRead := rc.ReadContext(ctx)
	defer cancelRead()
	client, err := ctrlCtx.RedfishProvider().AcquireForDevice(readCtx, dpu.Namespace, dpuDevice)
	if err != nil {
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), err, "FailedToCreateClient", err.Error()))
		return *state, err
	}

	if _, err := client.CheckOSImage(readCtx); err != nil {
		err = fmt.Errorf("failed to check OS image: %w", err)
		logger.Error(err, "Failed to check OS image")
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), err, "FailToCheckOSImage", err.Error()))
		return *state, err
	}

	imageURI := path.Join(bfbRegistryAddr, bluefieldSoftware.Status.DownloadedComponents.OsIso)
	if err := reconcileBf4ArmTransfer(ctx, logger, dpu, state, client, ctrlCtx, provisioningv1.DPUCondIsoTransferred, imageURI, client.InstallBluefieldArmImage, "ISO"); err != nil {
		logger.Error(err, "ISO transfer step failed")
		return *state, err
	}
	// A finished ISO step has already persisted IsoTransferred with its task id cleared, so the
	// config step below can submit in the same reconcile without inheriting the ISO task id.
	if _, c := cutil.GetDPUCondition(state, string(provisioningv1.DPUCondIsoTransferred)); c == nil || c.Status != metav1.ConditionTrue {
		return *state, nil
	}

	osImage, err := client.CheckOSImage(ctx)
	if err != nil {
		err = fmt.Errorf("failed to check OS image: %w", err)
		logger.Error(err, "Failed to check OS image")
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), err, "FailToCheckOSImage", err.Error()))
		return *state, err
	}
	logger.Info("ISO transferred, starting to install config", "osImage", osImage.Version)

	if _, err := client.CheckConfigImage(ctx); err != nil {
		err = fmt.Errorf("failed to check config image: %w", err)
		logger.Error(err, "Failed to check config image")
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), err, "FailToCheckConfigImage", err.Error()))
		return *state, err
	}

	configURI := path.Join(bfbRegistryAddr, dpu.Status.BFCFGFile)
	if err := reconcileBf4ArmTransfer(ctx, logger, dpu, state, client, ctrlCtx, provisioningv1.DPUCondConfigTransferred, configURI, client.InstallBluefieldArmConfig, "config"); err != nil {
		logger.Error(err, "Config transfer step failed")
		return *state, err
	}
	if _, c := cutil.GetDPUCondition(state, string(provisioningv1.DPUCondConfigTransferred)); c == nil || c.Status != metav1.ConditionTrue {
		return *state, nil
	}

	configImage, err := client.CheckConfigImage(ctx)
	if err != nil {
		err = fmt.Errorf("failed to check config image: %w", err)
		logger.Error(err, "Failed to check config image")
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), err, "FailToCheckConfigImage", err.Error()))
		return *state, err
	}

	logger.Info("Config transferred, starting to insert virtual media", "configImage", configImage.Version)

	_, err = client.InsertVirtualMediaImage(ctx)
	if err != nil {
		err = fmt.Errorf("failed to insert virtual media image: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondVirtualMediaInserted), err, "FailToInsertVirtualMediaImage", "Failed to insert virtual media image"))
		return *state, newRestartOSInstallError(err)
	}

	_, err = client.InsertVirtualMediaConfig(ctx)
	if err != nil {
		err = fmt.Errorf("failed to insert virtual media config: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondVirtualMediaInserted), err, "FailToInsertVirtualMediaConfig", "Failed to insert virtual media config"))
		return *state, newRestartOSInstallError(err)
	}

	_, err = client.SetBootTarget(ctx, "None", false)
	if err != nil {
		err = fmt.Errorf("failed to set boot target: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondChangeBootTarget), err, "FailToSetBootTarget", "Failed to set boot target to None"))
		return *state, newRestartOSInstallError(err)
	}

	_, settings, err := client.GetSettingsForBootMutation(ctx)
	if err != nil {
		err = fmt.Errorf("failed to get settings: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondChangeBootTarget), err, "FailToGetSettings", "Failed to get settings"))
		return *state, newRestartOSInstallError(err)
	}

	if settings.Boot.BootSourceOverrideTarget != "None" {
		err = fmt.Errorf("boot source override target is not None")
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondChangeBootTarget), err, "BootTargetNotApplied", fmt.Sprintf("Boot source override target is not None: %s", settings.Boot.BootSourceOverrideTarget)))
		return *state, newRestartOSInstallError(err)
	}

	_, err = client.SetBootTarget(ctx, "Usb", true)
	if err != nil {
		err = fmt.Errorf("failed to set boot target: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondChangeBootTarget), err, "FailToSetBootTarget", "Failed to set boot target to USB"))
		return *state, newRestartOSInstallError(err)
	}

	_, settings, err = client.GetSettingsForBootMutation(ctx)
	if err != nil {
		err = fmt.Errorf("failed to get settings: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondChangeBootTarget), err, "FailToGetSettings", "Failed to get settings"))
		return *state, newRestartOSInstallError(err)
	}

	if settings.Boot.BootSourceOverrideTarget != "Usb" {
		err = fmt.Errorf("boot source override target is not Usb")
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondChangeBootTarget), err, "BootTargetNotApplied", fmt.Sprintf("Boot source override target is not Usb: %s", settings.Boot.BootSourceOverrideTarget)))
		return *state, newRestartOSInstallError(err)
	}

	state.RedfishTaskID = nil

	vmCond := cutil.NewCondition(string(provisioningv1.DPUCondVirtualMediaInserted), nil, "", "Virtual media inserted")
	vmCond.Status = metav1.ConditionTrue
	cutil.SetDPUCondition(state, vmCond)

	bootCond := cutil.NewCondition(string(provisioningv1.DPUCondChangeBootTarget), nil, "", "Boot target changed to USB, chassis reset.")
	bootCond.Status = metav1.ConditionTrue
	cutil.SetDPUCondition(state, bootCond)

	_, activatedCond := cutil.GetDPUCondition(&dpu.Status, string(provisioningv1.DPUCondFwBundleActivated))
	if activatedCond != nil && activatedCond.Status == metav1.ConditionTrue {
		logger.Info("FW bundle activated, moving to Rebooting phase")
		state.Phase = provisioningv1.DPURebooting
		if err := dutil.InitializeDPURebootStatus(ctx, dpu, state, ctrlCtx, provisioningv1.DPUOSInstalling); err != nil {
			return *state, err
		}
	} else {
		logger.Info("No pending FW update, resetting chassis")
		_, err = client.ChassisReset(ctx)
		if err != nil {
			err = fmt.Errorf("failed to reset chassis: %w", err)
			cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondChassisReset), err, "FailToResetChassis", "Failed to reset chassis"))
			return *state, newRestartOSInstallError(err)
		}

		logger.Info("Chassis reset, waiting for the DPU agent to start")
	}

	return *state, nil
}

// reconcileBf4ArmTransfer submits or polls a single BlueField ARM install Redfish task (ISO or config)
// and updates state. It reads state.RedfishTaskID, the working copy of the task id for this step.
// Submitting, recording and completing the task go through the task_persist helpers, so the shared
// task id slot is re-checked on the API and every change of it is saved in one write.
func reconcileBf4ArmTransfer(
	ctx context.Context,
	logger logr.Logger,
	dpu *provisioningv1.DPU,
	state *provisioningv1.DPUStatus,
	client *rc.Client,
	ctrlCtx *dutil.ControllerContext,
	condType provisioningv1.DPUConditionType,
	uri string,
	install func(context.Context, string) (*resty.Response, *rc.TaskInfo, error),
	installDesc string,
) error {
	_, cond := cutil.GetDPUCondition(state, string(condType))
	if cond != nil && cond.Status == metav1.ConditionTrue {
		return nil
	}

	condKey := string(condType)

	if state.RedfishTaskID == nil {
		if free, err := isTaskSlotFree(ctx, ctrlCtx.UncachedReader(), dpu, conditionTrue(condType)); err != nil || !free {
			return err
		}
		resp, taskInfo, err := install(ctx, uri)
		if err != nil {
			err = fmt.Errorf("failed to install %s: %w", installDesc, err)
			cutil.SetDPUCondition(state, cutil.NewCondition(condKey, err, reasonFailToInstall, err.Error()))
			return newRestartOSInstallError(err)
		}
		if resp.StatusCode() == http.StatusBadRequest && strings.Contains(resp.String(), "Another update is in progress") {
			logger.Info("another update is in progress, waiting for it to finish", "dpuName", dpu.Name)
			return nil
		}
		if resp.StatusCode() != http.StatusAccepted {
			err = fmt.Errorf("get status: %s", resp.Status())
			logger.Error(err, "Failed to install component", "component", installDesc, "status", resp.Status(), "body", resp.String())
			cutil.SetDPUCondition(state, cutil.NewCondition(condKey, err, reasonFailToInstall, resp.String()))
			return newRestartOSInstallError(fmt.Errorf("%w: %s", err, resp.String()))
		}
		logger.Info(msgTaskSubmitted, append(taskSubmittedFields(opBF4ArmTransfer, taskInfo), "component", installDesc)...)
		// Record the accepted task right away, so a crash or a failed deferred status patch cannot
		// lose it and trigger a duplicate SimpleUpdate on restart.
		return recordTaskSubmitted(ctx, ctrlCtx, dpu, state, inFlightCondition(condType, taskInfo.ID), taskInfo.ID)
	}

	// A task id that this step does not own is a leftover of another step (for example the finished
	// ISO task seen by the config step). Drop it before polling: a progress or error condition
	// written for it would make this step look like the owner on the next reconcile.
	if !ownsTask(state, condType) {
		logger.Info("Redfish task id does not belong to this step; releasing it before submitting", "taskID", *state.RedfishTaskID, "step", condType)
		return releaseTask(ctx, ctrlCtx, dpu, state, *state.RedfishTaskID, nil)
	}

	resp, prog, err := client.CheckTaskProgress(ctx, *state.RedfishTaskID)
	if err != nil {
		// Keep RedfishTaskID: observation failure must not look like "no task" and resubmit.
		err = fmt.Errorf("failed to check task progress: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(condKey, err, reasonFailToCheckProgress, err.Error()))
		return err
	}
	if resp.StatusCode() != http.StatusOK {
		// Non-OK progress (including 404) is not proof the install never started; retain task id.
		err = fmt.Errorf("get status: %s", resp.Status())
		logger.Error(err, "Failed to check task progress", "status", resp.Status(), "body", resp.String())
		cutil.SetDPUCondition(state, cutil.NewCondition(condKey, err, reasonFailToCheckProgress, resp.String()))
		return fmt.Errorf("%w: %s", err, resp.String())
	}
	if prog.TaskState == exceptionTaskState {
		taskErr := fmt.Errorf("task %s is in Exception state: %v", *state.RedfishTaskID, prog.Messages)
		cutil.SetDPUCondition(state, cutil.NewCondition(condKey, taskErr, reasonFailToInstall, fmt.Sprintf("Task %s is in Exception state: %v", *state.RedfishTaskID, prog.Messages)))
		return newRestartOSInstallError(taskErr)
	}
	logger.Info(msgTaskProgress, append(withInstallElapsed(
		taskProgressFields(opBF4ArmTransfer, *state.RedfishTaskID, prog), state), "component", installDesc)...)
	if prog.PercentComplete < 100 {
		taskProgress := fmt.Sprintf("install task %d%% complete", prog.PercentComplete)
		c := cutil.NewCondition(condKey, nil, reasonTaskProgress, taskProgress)
		c.Status = metav1.ConditionFalse
		cutil.SetDPUCondition(state, c)
		return nil
	}

	// ISO and config share the task id slot. The step is done only if the API still holds this
	// task for this step; a finished task of another step is cleared, never counted here.
	done := cutil.NewCondition(condKey, nil, "", "")
	done.Status = metav1.ConditionTrue
	_, err = completeTaskStep(ctx, ctrlCtx, dpu, state, *state.RedfishTaskID, done)
	return err
}

func submitAndMonitorBfbInstallTask(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext, dpuDevice *provisioningv1.DPUDevice) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx).WithValues("bmc", dpuDevice.BMCAddress())
	ctx = log.IntoContext(ctx, logger)
	state := dpu.Status.DeepCopy()

	readCtx, cancelRead := rc.ReadContext(ctx)
	defer cancelRead()
	client, err := ctrlCtx.RedfishProvider().AcquireForDevice(readCtx, dpu.Namespace, dpuDevice)
	if err != nil {
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondBFBTransferred), err, "FailedToCreateClient", err.Error()))
		return *state, err
	}

	if dpu.Status.RedfishTaskID == nil {
		if free, err := isTaskSlotFree(ctx, ctrlCtx.UncachedReader(), dpu, conditionTrue(provisioningv1.DPUCondBFBTransferred)); err != nil || !free {
			return *state, err
		}
		bfbRegistryAddr, err := getBFBRegistryAddress(ctx, ctrlCtx, dpuDevice)
		if err != nil {
			err = fmt.Errorf("failed to get bfb-registry address: %w", err)
			setBFBRegistryAddressFailure(state, provisioningv1.DPUCondBFBTransferred, err)
			return *state, err
		}
		logger.Info("submit BFB install task", "will use bfbRegistry", bfbRegistryAddr, "bfbFile", dpu.Status.BFBFile, "bfcfgFile", dpu.Status.BFCFGFile)
		resp, taskInfo, err := client.InstallBFB(ctx, concatBFBAndBFCFGPath(bfbRegistryAddr, dpu.Status.BFBFile, dpu.Status.BFCFGFile))
		if err != nil {
			err = fmt.Errorf("failed to install BFB: %w", err)
			cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondBFBTransferred), err, reasonFailToInstall, err.Error()))
			return *state, newRestartOSInstallError(err)
		} else if resp.StatusCode() == http.StatusBadRequest && strings.Contains(resp.String(), "Another update is in progress") {
			logger.Info("another update is in progress, waiting for it to finish", "dpuName", dpu.Name)
			return *state, nil
		} else if resp.StatusCode() != http.StatusAccepted {
			err = buildInstallBFBError(logger, resp.Status(), resp.String())
			cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondBFBTransferred), err, reasonFailToInstall, err.Error()))
			return *state, newRestartOSInstallError(err)
		}
		logger.Info(msgTaskSubmitted, taskSubmittedFields(opBFBInstall, taskInfo)...)
		// Record the accepted task right away, so a crash or a failed deferred status patch cannot
		// lose it and trigger a duplicate SimpleUpdate on restart.
		err = recordTaskSubmitted(ctx, ctrlCtx, dpu, state, inFlightCondition(provisioningv1.DPUCondBFBTransferred, taskInfo.ID), taskInfo.ID)
		return *state, err
	}

	resp, prog, err := client.CheckTaskProgress(readCtx, *dpu.Status.RedfishTaskID)
	if err != nil {
		if resp != nil && rc.HasHTTPStatus(err, resp.StatusCode()) {
			err = fmt.Errorf("%v: %w", buildNon200ProgressError(ctx, dpu, ctrlCtx, logger, client, resp), err)
		}
		err = fmt.Errorf("failed to check task progress: %w", err)
		// state is a copy of dpu.Status and still holds RedfishTaskID; do not clear it on observe failure.
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondBFBTransferred), err, reasonFailToCheckProgress, err.Error()))
		return *state, err
	}
	if prog.TaskState == exceptionTaskState {
		taskErr := buildExceptionTaskError(ctx, dpu, ctrlCtx, logger, client, resp, prog)
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondBFBTransferred), taskErr, reasonFailToInstall, taskErr.Error()))
		return *state, newRestartOSInstallError(taskErr)
	}

	logger.Info(msgTaskProgress, withInstallElapsed(
		taskProgressFields(opBFBInstall, *dpu.Status.RedfishTaskID, prog), state)...)
	if prog.PercentComplete < 100 {
		taskProgress := fmt.Sprintf("install task %d%% complete", prog.PercentComplete)
		cond := cutil.NewCondition(string(provisioningv1.DPUCondBFBTransferred), nil, reasonTaskProgress, taskProgress)
		cond.Status = metav1.ConditionFalse
		cutil.SetDPUCondition(state, cond)
		return *state, nil
	}

	cond := cutil.NewCondition(string(provisioningv1.DPUCondBFBTransferred), nil, "", "")
	cond.Status = metav1.ConditionTrue
	_, err = completeTaskStep(ctx, ctrlCtx, dpu, state, *dpu.Status.RedfishTaskID, cond)
	return *state, err
}

// getBFBRegistryAddress returns the full bfb-registry address the BMC downloads from, in the BMC's
// IP family: the IPv4 address for an IPv4 BMC, the IPv6 address for an IPv6 one.
func getBFBRegistryAddress(ctx context.Context, ctrlCtx *dutil.ControllerContext, dpuDevice *provisioningv1.DPUDevice) (string, error) {
	return ctrlCtx.BFBRegistryURL(ctx, dutil.BMCIPFamily(dpuDevice))
}

// setBFBRegistryAddressFailure records a failure to get the bfb-registry address before an
// install. No address in the BMC's IP family is OSInstalled=False/NoRegistryAddressForFamily on
// BF3 and BF4. Any other failure sets condType to False/FailToGetBFBRegistryAddress, as before.
func setBFBRegistryAddressFailure(state *provisioningv1.DPUStatus, condType provisioningv1.DPUConditionType, err error) {
	if errors.Is(err, dutil.ErrNoRegistryAddressForFamily) {
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), err, reasonNoRegistryAddressForFamily, err.Error()))
		return
	}
	cutil.SetDPUCondition(state, cutil.NewCondition(string(condType), err, "FailToGetBFBRegistryAddress", err.Error()))
}

// concatBFBAndBFCFGPath returns the bfb-registry path of concatenated bfbFile and bfcfgFile
// Given bfbFile is /bfb/file.bfb and bfcfgFile is /bfb/bfcfg/file.cfg,
// it returns /bfb/??file.bfb,bfcfg/file.cfg?/bfb-to-install
func concatBFBAndBFCFGPath(bfbRegistry string, bfbFile string, bfcfgFile string) string {
	schemes := []string{"http://", "https://"}
	for _, prefix := range schemes {
		bfbRegistry = strings.TrimPrefix(bfbRegistry, prefix)
	}
	bfCfg := strings.TrimPrefix(bfcfgFile, "/"+cutil.BFBBaseDir+"/")
	return path.Join(bfbRegistry, cutil.BFBBaseDir, fmt.Sprintf("??%s,%s?", path.Base(bfbFile), bfCfg), "bfb-to-install")
}

// responseBodyMaxChars trims a Redfish response body so we don't blow up the
// condition message field. ~1 KiB is enough to capture MessageId + a small
// JSON snippet; the full body is always logged at Error level for forensics.
const responseBodyMaxChars = 1024

// truncateForCondition trims a Redfish response body to responseBodyMaxChars.
func truncateForCondition(body string) string {
	if len(body) <= responseBodyMaxChars {
		return body
	}
	return body[:responseBodyMaxChars] + "...(truncated)"
}

// buildInstallBFBError formats a non-202 response to the BFB submit
// (UpdateService.SimpleUpdate) into a condition error. It keeps the legacy
// "get status: %s" prefix and folds in the Redfish error message(s), falling
// back to the raw (truncated) body when the response is not a parseable
// Redfish error envelope.
func buildInstallBFBError(logger logr.Logger, status, body string) error {
	parts := []string{fmt.Sprintf("get status: %s", status)}
	if msgs := rc.ErrorMessages(body); len(msgs) > 0 {
		parts = append(parts, strings.Join(msgs, "; "))
	} else if body != "" {
		parts = append(parts, "body: "+truncateForCondition(body))
	}
	err := fmt.Errorf("%s", strings.Join(parts, ". "))
	logger.Error(err, "Failed to install BFB", "status", status, "body", body)
	return err
}

// buildNon200ProgressError formats the enriched error for a non-200 response
// from CheckTaskProgress. Preserves the legacy "get status: ... is not OK"
// prefix for tools grepping on it; appends taskID, classified hint, optional
// rail hint (only on power-related statuses). Do not emit arbitrary error bodies.
func buildNon200ProgressError(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext, logger logr.Logger, client *rc.Client, resp *resty.Response) error {
	status := resp.Status()
	body := resp.String()
	parts := []string{
		fmt.Sprintf("get status: %s is not OK", status),
		fmt.Sprintf("taskID=%s", *dpu.Status.RedfishTaskID),
	}
	if hint := diag.ClassifyHTTPStatus(resp.StatusCode(), body); hint != "" {
		parts = append(parts, "Hint: "+hint)
	}
	if diag.ShouldProbeRails(resp.StatusCode()) {
		if rh := bestEffortRailHint(ctx, dpu, ctrlCtx, logger, client); rh != "" {
			parts = append(parts, rh)
		}
	}
	enrichedErr := fmt.Errorf("%s", strings.Join(parts, ". "))
	logger.Error(enrichedErr, "CheckTaskProgress returned non-OK status",
		"taskID", *dpu.Status.RedfishTaskID,
		"status", status)
	return enrichedErr
}

// buildExceptionTaskError formats the enriched error for a Redfish task that
// ended in TaskState=Exception. Preserves the legacy "Task X is in Exception
// state" prefix; appends a translated MessageId hint (with BMC Resolution
// when present) or the raw messages dump for unknown MessageIds, and a
// best-effort SEL rail hint (ATX-off can land in any MessageId). Also emits
// the full forensic detail to the logger.
func buildExceptionTaskError(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext, logger logr.Logger, client *rc.Client, resp *resty.Response, prog *rc.TaskProgress) error {
	baseMsg := fmt.Sprintf("Task %s is in Exception state", *dpu.Status.RedfishTaskID)
	var trailers []string
	if translated, found := diag.TranslateTaskMessages(prog.Messages); found {
		trailers = append(trailers, fmt.Sprintf("Hint: %s (MessageId=%s)", translated.Hint, translated.MessageID))
		if translated.Resolution != "" {
			trailers = append(trailers, "BMC Resolution: "+translated.Resolution)
		}
	} else {
		// Unknown MessageId - keep raw-messages shape so we never regress
		// for messages we have not cataloged yet.
		trailers = append(trailers, fmt.Sprintf("messages=%v", prog.Messages))
	}
	if rh := bestEffortRailHint(ctx, dpu, ctrlCtx, logger, client); rh != "" {
		trailers = append(trailers, rh)
	}
	taskErr := fmt.Errorf("%s: %s", baseMsg, strings.Join(trailers, ". "))
	logger.Error(taskErr, "Failed to install BFB",
		"taskID", *dpu.Status.RedfishTaskID,
		"messages", prog.Messages,
		"body", resp.String())
	return taskErr
}

// railHintProbeTimeout caps the best-effort BMC SEL probe so a slow/unreachable
// BMC cannot delay the failure path. Propagated into the HTTP layer via the
// request context, so a blackholed BMC cannot keep the call alive past this
// budget.
const railHintProbeTimeout = 2 * time.Second

// railHintMaxEntries caps how many of the most recent SEL entries we scan for
// a low-rail event. Sensor threshold events are emitted only on crossings, so
// the relevant 12V_ATX / 12V_PCIe event for the current install attempt is
// almost always within the last few entries; 20 is a conservative window.
const railHintMaxEntries = 20

// bestEffortRailHint queries the BMC SEL for a recent low-rail event on the
// monitored power rails (12V_ATX, 12V_PCIe) and returns a short operator hint
// if one is found. All errors (DPUDevice fetch, client construction, Redfish
// call, missing fields) are silently swallowed - this is supplemental
// diagnostic context, never a hard requirement.
//
// If existingClient is non-nil, reuse the caller's client directly. Otherwise
// this gets its own from the provider. The diagnostic budget includes
// acquisition when needed.
// Callers in branches that already have a validated client (non-200,
// Exception) should pass it; the timeout branch passes nil.
func bestEffortRailHint(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext, logger logr.Logger, existingClient *rc.Client) string {
	if ctx.Err() != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, railHintProbeTimeout)
	defer cancel()
	cl := existingClient
	if cl == nil {
		device := &provisioningv1.DPUDevice{}
		if err := ctrlCtx.Get(ctx, types.NamespacedName{Namespace: dpu.Namespace, Name: dpu.Spec.DPUDeviceName}, device); err != nil {
			logger.V(1).Info("rail hint probe: failed to fetch DPUDevice", "err", err)
			return ""
		}
		var err error
		cl, err = ctrlCtx.RedfishProvider().AcquireForDevice(ctx, dpu.Namespace, device)
		if err != nil {
			logger.V(1).Info("rail hint probe: failed to acquire client", "err", err)
			return ""
		}
	}
	return probeRailHint(ctx, cl, logger)
}

// probeRailHint executes the SEL fetch + scan against an already-constructed
// Redfish client. Split out from bestEffortRailHint so tests can inject a
// mock client directly without going through the controller-runtime cache.
// Bounded by ctx (propagated into the HTTP layer via SetContext).
func probeRailHint(ctx context.Context, client *rc.Client, logger logr.Logger) string {
	resp, entries, err := client.GetSELEntries(ctx)
	if err != nil || entries == nil {
		var status string
		if resp != nil {
			status = resp.Status()
		}
		logger.V(1).Info("rail hint probe: GetSELEntries failed", "err", err, "status", status)
		return ""
	}

	// Walk entries newest-last (BMC returns oldest-first); cap scan window so
	// a long-lived BMC with thousands of entries cannot stall us.
	members := entries.Members
	start := 0
	if len(members) > railHintMaxEntries {
		start = len(members) - railHintMaxEntries
	}
	for i := len(members) - 1; i >= start; i-- {
		e := members[i]
		if e.MessageID != diag.SensorThresholdLowMessageID {
			continue
		}
		if len(e.MessageArgs) == 0 {
			continue
		}
		rail := e.MessageArgs[0]
		if _, ok := diag.PowerRailHints[rail]; !ok {
			continue
		}
		var reading, threshold string
		if len(e.MessageArgs) > 1 {
			reading = e.MessageArgs[1]
		}
		if len(e.MessageArgs) > 2 {
			threshold = e.MessageArgs[2]
		}
		return diag.FormatRailHint(rail, reading, threshold)
	}
	return ""
}

// installProgressProbedAt records when BootProgress was last read from the BMC, per DPU UID, so the
// probe can be throttled across reconciles.
var installProgressProbedAt sync.Map

// checkInstallProgressState reports whether this DPU is due a BMC read of its install progress.
func checkInstallProgressState(dpuUID types.UID) bool {
	if v, ok := installProgressProbedAt.Load(dpuUID); ok && time.Since(v.(time.Time)) < bootProgressProbeInterval {
		return false
	}
	installProgressProbedAt.Store(dpuUID, time.Now())
	return true
}

// installRetryCounter tracks failed retryable OS install attempts per DPU UID across reconciles
var installRetryCounter sync.Map

func incrementInstallRetryCounter(dpuUID types.UID) int {
	for {
		v, loaded := installRetryCounter.Load(dpuUID)
		if !loaded {
			if _, existed := installRetryCounter.LoadOrStore(dpuUID, 1); !existed {
				return 1
			}
			continue
		}
		count := v.(int) + 1
		if installRetryCounter.CompareAndSwap(dpuUID, v, count) {
			return count
		}
	}
}

// clearInstallState drops every piece of per-DPU install state this file keeps across reconciles.
func clearInstallState(dpuUID types.UID) {
	installRetryCounter.Delete(dpuUID)
	installProgressProbedAt.Delete(dpuUID)
}

// restartOSInstallError marks a failed OS install run that should count toward
// OSInstallRetries and start a new install (clear RedfishTaskID) on the next
// reconcile. Other errors still requeue while the phase is OS Installing; they
// just do not start a new run.
type restartOSInstallError struct {
	err error
}

func (e *restartOSInstallError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e *restartOSInstallError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// newRestartOSInstallError wraps err as a failed OS install run.
func newRestartOSInstallError(err error) error {
	if err == nil {
		return nil
	}
	return &restartOSInstallError{err: err}
}

// isRestartOSInstallError reports whether err is a failed OS install run that
// Installing should count toward OSInstallRetries.
func isRestartOSInstallError(err error) bool {
	var ie *restartOSInstallError
	return errors.As(err, &ie)
}
