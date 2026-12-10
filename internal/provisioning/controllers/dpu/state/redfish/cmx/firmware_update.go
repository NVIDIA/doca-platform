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
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rc "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/diag"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	msgTaskSubmitted = "redfish task submitted"
	msgTaskProgress  = "redfish task progress"
	opPLDMFirmware   = "pldm-firmware-update"
)

// FirmwareUpdate runs the UpdateFirmware phase for BlueField4CMX DPUs.
func FirmwareUpdate(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx)
	state := dpu.Status.DeepCopy()
	logger.Info("updating firmware")

	// Check for installation timeout.
	if err := checkFirmwareUpdateTimeout(state, ctrlCtx.Options.FirmwareUpdateTimeout); err != nil {
		logger.Error(err, "Firmware update timeout exceeded")
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondFwBundleUpdated), err, "FirmwareUpdateTimeout", err.Error()))
		state.Phase = provisioningv1.DPUError
		return *state, nil
	}

	blueFieldSoftware := &provisioningv1.BlueFieldSoftware{}
	if err := ctrlCtx.Get(ctx, types.NamespacedName{Namespace: dpu.Namespace, Name: ptr.Deref(dpu.Spec.BlueFieldSoftware, "")}, blueFieldSoftware); err != nil {
		if apierrors.IsNotFound(err) {
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), err, "BlueFieldSoftwareNotFound", err.Error()))
			return *state, err
		}
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), err, "FailedToGetBlueFieldSoftware", err.Error()))
		return *state, err
	}

	if len(blueFieldSoftware.Spec.PldmFwBundle) == 0 {
		logger.Info("no PLDM firmware bundle provided - skipping firmware update")
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), nil, "NoPldmFwBundle", "no PLDM firmware bundle provided - skipping firmware update"))
		state.Phase = provisioningv1.DPUPrepareBFB
		return *state, nil
	}

	dpuDevice := &provisioningv1.DPUDevice{}
	if err := ctrlCtx.Get(ctx, types.NamespacedName{Namespace: dpu.Namespace, Name: dpu.Spec.DPUDeviceName}, dpuDevice); err != nil {
		if apierrors.IsNotFound(err) {
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), err, "DPUDeviceNotFound", err.Error()))
			return *state, err
		}
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), err, "FailedToGetDPUDevice", err.Error()))
		return *state, err
	}

	logger = logger.WithValues("bmc", dpuDevice.BMCAddress())
	ctx = log.IntoContext(ctx, logger)

	specKey, ok := resolveBundleKey(blueFieldSoftware.Spec.PldmFwBundle, rc.CMXPldmFwBundleKey)
	if !ok {
		msg := fmt.Sprintf("no PLDM firmware bundle configured for bundle key %s - skipping firmware update", rc.CMXPldmFwBundleKey)
		logger.Info(msg)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), nil, "NoPldmFwBundleForPSID", msg))
		state.Phase = provisioningv1.DPUPrepareBFB
		return *state, nil
	}
	pldmFwBundlePath := blueFieldSoftware.Status.DownloadedComponents.PldmFwBundle[specKey]
	if pldmFwBundlePath == "" {
		err := fmt.Errorf("waiting for PLDM firmware bundle download (BlueFieldSoftware phase %s)", blueFieldSoftware.Status.Phase)
		logger.Info(err.Error())
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), err, "WaitingForPldmFwBundle", err.Error()))
		return *state, err
	}

	readCtx, cancelRead := rc.ReadContext(ctx)
	defer cancelRead()
	client, err := ctrlCtx.RedfishProvider().AcquireForDevice(readCtx, dpu.Namespace, dpuDevice)
	if err != nil {
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), err, "FailedToCreateClient", err.Error()))
		return *state, err
	}

	return updateFirmware(ctx, dpu, ctrlCtx, client, blueFieldSoftware, pldmFwBundlePath)
}

// updateFirmware runs one reconcile of the BlueField4CMX firmware update. The complete PLDM
// package is uploaded without Targets, the task is polled, the activation recorded in
// status.pendingFirmwareRebootType is performed, and the FirmwareInventory is read back and verified.
// A CMX BMC has no ERoT BackgroundCopyStatus, no BlueField Arm and no Pending_Bundle, so none of
// the BF4 steps around those run.
func updateFirmware(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext, client *rc.Client, bfs *provisioningv1.BlueFieldSoftware, pldmFwBundlePath string) (provisioningv1.DPUStatus, error) {
	state := dpu.Status.DeepCopy()
	components := bundleComponents(bfs)

	if conditionIsTrue(&dpu.Status, provisioningv1.DPUCondFwBundleUpdated) {
		state.Phase = provisioningv1.DPUPrepareBFB
		return *state, nil
	}

	if !conditionIsTrue(&dpu.Status, provisioningv1.DPUCondFwBundleSubmitted) {
		if state.RedfishTaskID == nil {
			return submitFirmwareUpdate(ctx, dpu, ctrlCtx, state, client, components, pldmFwBundlePath)
		}
		// A recorded task id means the BMC accepted the package, even when the condition was
		// saved as not submitted, for example after a failed persist. Resume that task.
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), nil, "Submitting", "PLDM firmware task already accepted; resuming progress"))
	}

	if state.RedfishTaskID != nil {
		completed, err := monitorTask(ctx, dpu, ctrlCtx, state, client)
		if err != nil || !completed {
			return *state, err
		}
	}

	if state.PendingFirmwareRebootType != "" {
		return activateFirmware(ctx, state, client)
	}

	if state.BMCLastResetTimeBeforeRestart != nil && !bmcBackAfterACPowerCycle(ctx, state, client) {
		return *state, nil
	}

	return verifyFirmware(ctx, state, client, components)
}

// conditionIsTrue reports whether the DPU condition condType is present and True.
func conditionIsTrue(status *provisioningv1.DPUStatus, condType provisioningv1.DPUConditionType) bool {
	_, cond := cutil.GetDPUCondition(status, condType.String())
	return cond != nil && cond.Status == metav1.ConditionTrue
}

// forceFwUpdateRequested reports whether the DPU is annotated to force the firmware update.
func forceFwUpdateRequested(dpu *provisioningv1.DPU) bool {
	force, err := strconv.ParseBool(dpu.Annotations[cutil.DPUForceFwUpdateAnnotation])
	if err != nil {
		return false
	}
	return force
}

// lookupByKey returns the map value for key. Exact match wins; otherwise the lowest-sorting key
// that matches case-insensitively is used.
func lookupByKey[V any](m map[string]V, key string) (V, bool) {
	var zero V
	if v, ok := m[key]; ok {
		return v, true
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if strings.EqualFold(k, key) {
			return m[k], true
		}
	}
	return zero, false
}

// bundleComponents returns the FirmwareInventory id to version map recorded for the
// CMX package under the "CMX" key. It is nil when that record is absent or every field is unset.
func bundleComponents(bfs *provisioningv1.BlueFieldSoftware) map[string]string {
	if bfs.Status.Versions == nil {
		return nil
	}
	versions, ok := lookupByKey(bfs.Status.Versions.BluefieldSoftwareVersions, rc.CMXPldmFwBundleKey)
	if !ok {
		return nil
	}
	return versionsByFirmwareID(versions)
}

// versionsByFirmwareID maps the set CMX fields of a package record to FirmwareInventory ids.
// An unset field is left out, so a package that does not ship that member is not compared.
// BFNicFwVersion is not a CMX member and is ignored.
func versionsByFirmwareID(versions provisioningv1.BluefieldDeviceVersions) map[string]string {
	components := make(map[string]string)
	set := func(id, version string) {
		if version != "" {
			components[id] = version
		}
	}
	set(rc.CMXFirmwareBMC, versions.BMCVersion)
	set(rc.CMXFirmwareERoT, versions.BMCErotVersion)
	set(rc.CMXFirmwareSBIOS, versions.SBIOSVersion)
	set(rc.CMXFirmwareSBIOSFMC, versions.SBIOSFMCVersion)
	set(rc.CMXFirmwareCX0, versions.CX0Version)
	set(rc.CMXFirmwareCX1, versions.CX1Version)
	set(rc.CMXFirmwareCPLD, versions.CPLDVersion)
	set(rc.CMXFirmwareMCU0, versions.MCU0Version)
	set(rc.CMXFirmwareMCU1, versions.MCU1Version)
	set(rc.CMXFirmwareMCUHPM, versions.MCUHPMVersion)
	set(rc.CMXFirmwareMCUOSFP, versions.MCUOSFPVersion)
	set(rc.CMXFirmwareProcMod, versions.ProcessorModuleSMAVersion)
	if len(components) == 0 {
		return nil
	}
	return components
}

// submitFirmwareUpdate reads the FirmwareInventory, skips the update when every bundle
// component already matches, and otherwise uploads the complete package. The task id and the
// raised pendingFirmwareRebootType are returned in the same status.
func submitFirmwareUpdate(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext, state *provisioningv1.DPUStatus, client *rc.Client, components map[string]string, pldmFwBundlePath string) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx)

	inventory, err := readFirmwareInventory(ctx, client)
	if err != nil {
		err = fmt.Errorf("failed to read firmware inventory: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), err, "FirmwareVersionCheckFailed", err.Error()))
		return *state, err
	}
	for _, member := range inventory {
		if member.InactiveVersion() != "" {
			logger.V(1).Info("firmware member has a staged inactive version", "member", member.ID, "inactiveVersion", member.InactiveVersion())
		}
	}

	force := forceFwUpdateRequested(dpu)
	// An owed activation is cleared only by the reset it names, so it keeps the update going.
	// The shortcut needs a record that names every inventory member. With a partial record the
	// package is uploaded, and the reset is chosen conservatively from the staged members.
	if !force && componentsCoverInventory(inventory, components) && state.PendingFirmwareRebootType == "" {
		mismatched := mismatchedMembers(inventory, components)
		if len(mismatched) == 0 {
			logger.Info("firmware versions match with PLDM bundle - skipping firmware update")
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), nil, "FirmwareVersionsMatch", "Firmware versions match - skipping firmware update"))
			state.Phase = provisioningv1.DPUPrepareBFB
			return *state, nil
		}
		logger.Info("firmware version mismatch with PLDM bundle - updating firmware", "reason", strings.Join(mismatched, "; "))
	}

	// The cached DPU can predate a task another reconcile already recorded, so check the API copy
	// right before the upload.
	if free, err := isTaskSlotFree(ctx, ctrlCtx.UncachedReader(), dpu, conditionTrue(provisioningv1.DPUCondFwBundleSubmitted)); err != nil || !free {
		return *state, err
	}

	// Failures before the BMC accepts the package are recorded on FwBundleSubmitted, the condition
	// of the step that failed. FWConfigured belongs to an earlier phase and is not rewritten here.
	fwFile, err := os.Open(pldmFwBundlePath)
	if err != nil {
		err = fmt.Errorf("failed to open %s: %w", pldmFwBundlePath, err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), err, "FailedToOpenComponent", err.Error()))
		return *state, err
	}
	defer func() { _ = fwFile.Close() }()

	// The package is uploaded without Targets. The owed reboot is chosen separately, from the
	// members the BMC will stage from it.
	staged := stagedMemberIDs(inventory, components, force)
	resp, taskInfo, err := client.UpdateCMXFirmware(ctx, fwFile, force, nil)
	if err != nil {
		err = fmt.Errorf("failed to update PLDM firmware: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), err, "FailedToUpdatePldmFwBundle", err.Error()))
		return *state, err
	}
	if resp.StatusCode() != http.StatusAccepted {
		err = fmt.Errorf("status code: %d is not Accepted", resp.StatusCode())
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), err, "FailedToUpdatePldmFwBundle", err.Error()))
		return *state, err
	}
	// An accepted upload without a task id cannot be polled. Nothing is recorded, so the next
	// reconcile uploads again; the BMC skips members that already match.
	if taskInfo == nil || taskInfo.ID == "" {
		err = errors.New("the BMC accepted the PLDM firmware update but returned no task id")
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), err, "FailedToUpdatePldmFwBundle", err.Error()))
		return *state, err
	}

	// The owed reset is raised from the status it is applied to, so an ACPowerCycle already owed
	// on the API copy is kept.
	owe := func(s *provisioningv1.DPUStatus) {
		s.PendingFirmwareRebootType = provisioningv1.FirmwareRebootType(
			rc.CMXRaiseFirmwareActivation(rc.CMXFirmwareActivation(s.PendingFirmwareRebootType), staged))
	}
	// Record the task id, FwBundleSubmitted and the owed reset in one write right away, so a crash
	// or a failed deferred status patch cannot lose the accepted update or the reset it needs.
	cond := cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), nil, "Submitting", "Submitting PLDM Firmware")
	err = recordTaskSubmittedWith(ctx, ctrlCtx, dpu, state, cond, taskInfo.ID, owe)
	logger.Info(msgTaskSubmitted, append(taskSubmittedFields(opPLDMFirmware, taskInfo), "pendingFirmwareRebootType", state.PendingFirmwareRebootType)...)
	return *state, err
}

// monitorTask polls the update task. A task in Exception, or one the BMC no longer has, marks
// the submit incomplete so the next reconcile uploads the complete package again; the BMC skips
// components that already match. pendingFirmwareRebootType is kept, since an earlier attempt may have
// staged images. Releasing the task id and marking FwBundleSubmitted incomplete is one write
// through releaseTask. Any other error is recorded on FwBundleUpdated and keeps the task id, so
// the next reconcile polls the same task. A task that completed with Critical status is a failure
// that resubmitting would repeat, so the DPU moves to Error. A completed task clears redfishTaskId.
func monitorTask(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext, state *provisioningv1.DPUStatus, client *rc.Client) (bool, error) {
	readCtx, cancel := rc.ReadContext(ctx)
	defer cancel()

	taskID := *state.RedfishTaskID
	completed, err := monitorRedfishTask(readCtx, client, taskID)
	if err != nil {
		var taskCritical pldmTaskCriticalError
		if errors.As(err, &taskCritical) {
			log.FromContext(ctx).Error(err, "PLDM firmware update task completed with Critical status", "taskID", taskID)
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), err, "PldmTaskCompletedWithCriticalStatus", err.Error()))
			state.RedfishTaskID = nil
			state.Phase = provisioningv1.DPUError
			return false, nil
		}
		var taskException taskTerminalError
		var lostTask pldmTaskNotFoundError
		if errors.As(err, &taskException) || errors.As(err, &lostTask) {
			cond := cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), err, "FailedToUpdatePldmFwBundle", err.Error())
			if relErr := releaseTask(ctx, ctrlCtx, dpu, state, taskID, cond); relErr != nil {
				// state keeps the task id, so the next reconcile polls it again.
				log.FromContext(ctx).Error(relErr, "could not release the failed PLDM firmware task; will retry next reconcile", "taskID", taskID)
			}
		} else {
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), err, "FailedToUpdatePldmFwBundle", err.Error()))
		}
		return false, fmt.Errorf("failed to update PLDM firmware: %w", err)
	}
	if completed {
		state.RedfishTaskID = nil
	}
	return completed, nil
}

// activateFirmware commits the staged images with NvidiaUpdateService.CommitImage, so the
// inactive slots are pending activation, then performs the reset named by pendingFirmwareRebootType.
// The field is cleared only when that reset is accepted, and a refused commit leaves it set without
// resetting. Before the Node AC cycle the Manager LastResetTime is recorded so later reconciles can
// tell when the BMC is back.
func activateFirmware(ctx context.Context, state *provisioningv1.DPUStatus, client *rc.Client) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx)

	if _, err := client.CommitImage(ctx); err != nil {
		err = fmt.Errorf("failed to commit the staged firmware images: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), err, "FailedToCommitImage", err.Error()))
		return *state, err
	}

	switch state.PendingFirmwareRebootType {
	case provisioningv1.FirmwareRebootTypeHostReset:
		if _, err := client.ForceRestartDPUArm(ctx); err != nil {
			err = fmt.Errorf("failed to reset the host to activate firmware: %w", err)
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), err, "FailedToResetHost", err.Error()))
			return *state, err
		}
		logger.Info("host reset requested to activate the staged firmware")
		state.PendingFirmwareRebootType = ""
		return *state, nil
	case provisioningv1.FirmwareRebootTypeACPowerCycle:
		_, manager, err := client.GetBmcManager(ctx)
		if err != nil {
			err = fmt.Errorf("failed to read the BMC manager before the AC power cycle: %w", err)
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), err, "FailedToGetBMCManager", err.Error()))
			return *state, err
		}
		if _, err := client.ACPowerCycle(ctx); err != nil {
			err = fmt.Errorf("failed to AC power cycle the node to activate firmware: %w", err)
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), err, "FailedToACPowerCycle", err.Error()))
			return *state, err
		}
		// The BMC restarts with the node, and nothing answers on a connection opened before that.
		client.CloseIdleConnections()
		logger.Info("AC power cycle requested to activate the staged firmware, waiting for the BMC to come back", "lastResetTime", manager.LastResetTime)
		state.PendingFirmwareRebootType = ""
		state.BMCLastResetTimeBeforeRestart = ptr.To(manager.LastResetTime)
		return *state, nil
	default:
		err := fmt.Errorf("unknown pending firmware reboot type %q", state.PendingFirmwareRebootType)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), err, "UnknownPendingFirmwareRebootType", err.Error()))
		return *state, err
	}
}

// bmcBackAfterACPowerCycle reports whether the BMC answers with a LastResetTime different from
// the one recorded before the AC power cycle. It clears that record once the BMC is back and
// returns false without error while the BMC is still away, so the reconcile requeues.
func bmcBackAfterACPowerCycle(ctx context.Context, state *provisioningv1.DPUStatus, client *rc.Client) bool {
	logger := log.FromContext(ctx)

	_, manager, err := client.GetBmcManager(ctx)
	if err != nil {
		logger.Info("BMC is not answering after the AC power cycle, waiting", "error", err.Error())
		return false
	}
	// A response without LastResetTime decodes to "", which differs from the recorded value but
	// does not show that the BMC restarted.
	if manager.LastResetTime == "" || manager.LastResetTime == *state.BMCLastResetTimeBeforeRestart {
		logger.Info("BMC has not restarted after the AC power cycle yet, waiting", "lastResetTime", manager.LastResetTime)
		return false
	}
	// The restarted BMC never answers on a connection opened before the restart.
	client.CloseIdleConnections()
	logger.Info("BMC is back after the AC power cycle", "lastResetTime", manager.LastResetTime)
	state.BMCLastResetTimeBeforeRestart = nil
	return true
}

// verifyFirmware reads the FirmwareInventory back and compares it with the bundle component
// versions. A mismatch keeps the DPU in this phase and is verified again on the next reconcile,
// until the firmware update timeout moves the DPU to Error. When the bundle record has no
// component versions, the inventory is read without comparison and FwBundleVerified is left unset:
// an unset field is not compared, and the unpacker cannot identify CMX FirmwareInventory members.
func verifyFirmware(ctx context.Context, state *provisioningv1.DPUStatus, client *rc.Client, components map[string]string) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx)

	inventory, err := readFirmwareInventory(ctx, client)
	if err != nil {
		err = fmt.Errorf("failed to read firmware inventory: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleVerified.String(), err, "FirmwareVerificationFailed", err.Error()))
		return *state, err
	}

	if len(components) == 0 {
		logger.Info("PLDM bundle component versions are unknown - firmware inventory read without comparison")
		meta.RemoveStatusCondition(&state.Conditions, provisioningv1.DPUCondFwBundleVerified.String())
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), nil, "BundleVersionsUnknown",
			"PLDM bundle component versions are unknown; firmware inventory read without comparison"))
	} else if mismatched := mismatchedMembers(inventory, components); len(mismatched) > 0 {
		err := fmt.Errorf("firmware does not match the PLDM bundle: %s", strings.Join(mismatched, "; "))
		logger.Info("firmware verification failed, retrying", "reason", err.Error())
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleVerified.String(), err, "FirmwareVersionsMismatch", err.Error()))
		return *state, nil
	} else {
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleVerified.String(), nil, "FirmwareVerified", "Firmware verified successfully"))
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), nil, "Updated", "PLDM Firmware Updated"))
	}

	meta.RemoveStatusCondition(&state.Conditions, provisioningv1.DPUCondFwBundleSubmitted.String())
	state.Phase = provisioningv1.DPUPrepareBFB
	return *state, nil
}

// readFirmwareInventory reads every FirmwareInventory member from the BMC.
func readFirmwareInventory(ctx context.Context, client *rc.Client) ([]rc.FirmwareInventoryMember, error) {
	ctx, cancel := rc.ReadContext(ctx)
	defer cancel()
	return client.ListFirmwareInventory(ctx)
}

// stagedMemberIDs lists, sorted, the FirmwareInventory ids the BMC will stage from an upload
// without Targets: the recorded bundle components whose running version differs, because the BMC
// skips members that already match. It returns nil when the bundle versions are unknown or force
// is set. Those uploads install members that are not listed here, so the caller must assume the
// whole package, and CMXRaiseFirmwareActivation then owes the AC power cycle. It also returns nil when
// the recorded components do not name every FirmwareInventory member, since a member left out of the
// record could be staged too.
func stagedMemberIDs(inventory []rc.FirmwareInventoryMember, components map[string]string, force bool) []string {
	if force || !componentsCoverInventory(inventory, components) {
		return nil
	}
	running := make(map[string]string, len(inventory))
	for _, entry := range inventory {
		running[entry.ID] = entry.Version
	}
	var staged []string
	for id, version := range components {
		if current, ok := running[id]; !ok || current != version {
			staged = append(staged, id)
		}
	}
	slices.Sort(staged)
	return staged
}

// componentsCoverInventory reports whether the recorded bundle components name every
// FirmwareInventory member. A record that leaves a member out cannot show that the package holds
// nothing new for it, so a match on the recorded members alone is not a match on the package.
func componentsCoverInventory(inventory []rc.FirmwareInventoryMember, components map[string]string) bool {
	if len(components) == 0 {
		return false
	}
	for _, entry := range inventory {
		if _, ok := components[entry.ID]; !ok {
			return false
		}
	}
	return true
}

// mismatchedMembers describes, sorted by id, each bundle component whose FirmwareInventory
// member is missing or runs a different version.
func mismatchedMembers(inventory []rc.FirmwareInventoryMember, components map[string]string) []string {
	running := make(map[string]string, len(inventory))
	for _, entry := range inventory {
		running[entry.ID] = entry.Version
	}
	ids := make([]string, 0, len(components))
	for id := range components {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var mismatched []string
	for _, id := range ids {
		version, ok := running[id]
		switch {
		case !ok:
			mismatched = append(mismatched, fmt.Sprintf("%s is not in the firmware inventory", id))
		case version != components[id]:
			mismatched = append(mismatched, fmt.Sprintf("%s version %s is not equal to %s", id, version, components[id]))
		}
	}
	return mismatched
}

// resolveBundleKey returns the key of m matching target: the exact key, else the first key,
// in sorted order, that matches it ignoring case.
func resolveBundleKey[V any](m map[string]V, target string) (string, bool) {
	if _, ok := m[target]; ok {
		return target, true
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.EqualFold(k, target) {
			return k, true
		}
	}
	return "", false
}

// taskTerminalError is a CMX Redfish firmware-update task that ended without completing:
// Exception, Killed, or Canceled.
type taskTerminalError struct {
	taskID   string
	state    string
	messages []map[string]interface{}
}

// Error describes the terminal task state and any critical BMC messages.
func (e taskTerminalError) Error() string {
	state := e.state
	if state == "" {
		state = "Exception"
	}
	if cause := diag.JoinCriticalMessages(e.messages); cause != "" {
		return fmt.Sprintf("task %s is in %s state: %s", e.taskID, state, cause)
	}
	return fmt.Sprintf("task %s is in %s state", e.taskID, state)
}

// pldmTaskCriticalError is a Redfish firmware-update task that reached Completed with
// TaskStatus Critical: the BMC finished the task but rejected components of the bundle.
type pldmTaskCriticalError struct {
	taskID   string
	messages []map[string]interface{}
}

// Error returns the task failure and any critical BMC messages.
func (e pldmTaskCriticalError) Error() string {
	if cause := diag.JoinCriticalMessages(e.messages); cause != "" {
		return fmt.Sprintf("task %s completed with Critical status: %s", e.taskID, cause)
	}
	return fmt.Sprintf("task %s completed with Critical status", e.taskID)
}

// pldmTaskNotFoundError means the BMC no longer has the task record.
type pldmTaskNotFoundError struct {
	taskID string
}

// Error returns a description of the missing firmware update task.
func (e pldmTaskNotFoundError) Error() string {
	return fmt.Sprintf("firmware update task %s was not found", e.taskID)
}

// monitorRedfishTask polls one CMX PLDM firmware-update task. Exception, Killed, and Canceled
// are terminal failures; Completed with TaskStatus Critical returns pldmTaskCriticalError; Completed
// without Critical succeeds even if PercentComplete is omitted. Any other state keeps polling, even
// when PercentComplete reports 100, because activation must wait for the task to reach Completed.
func monitorRedfishTask(ctx context.Context, client *rc.Client, taskID string) (bool, error) {
	logger := log.FromContext(ctx)

	_, prog, err := client.CheckTaskProgress(ctx, taskID)
	if rc.HasHTTPStatus(err, http.StatusNotFound) {
		return false, pldmTaskNotFoundError{taskID: taskID}
	}
	if err != nil {
		return false, err
	}

	logger.V(1).Info(msgTaskProgress, taskProgressFields(opPLDMFirmware, taskID, prog)...)

	// nolint:goconst
	switch prog.TaskState {
	case "Exception", "Killed", "Cancelled": //nolint:misspell // Redfish TaskState value
		return false, taskTerminalError{taskID: taskID, state: prog.TaskState, messages: prog.Messages}
	case "Completed":
		if prog.TaskStatus == "Critical" {
			return false, pldmTaskCriticalError{
				taskID:   taskID,
				messages: prog.Messages,
			}
		}
		return true, nil
	}

	// Any other state is still in progress, whatever PercentComplete reports.
	return false, nil
}

// checkFirmwareUpdateTimeout checks whether the firmware update has exceeded timeout since
// InterfaceInitialized transitioned.
func checkFirmwareUpdateTimeout(state *provisioningv1.DPUStatus, timeout time.Duration) error {
	if timeout <= 0 {
		return nil
	}

	_, startCond := cutil.GetDPUCondition(state, string(provisioningv1.DPUCondInterfaceInitialized))
	if startCond == nil {
		return nil
	}

	elapsed := time.Since(startCond.LastTransitionTime.Time)
	if elapsed <= timeout {
		return nil
	}

	return fmt.Errorf("firmware update timeout exceeded: %v > %v", elapsed, timeout)
}

// taskSubmittedFields describes a newly accepted Redfish task.
func taskSubmittedFields(operation string, taskInfo *rc.TaskInfo) []any {
	return []any{
		"operation", operation,
		"taskID", taskInfo.ID,
		"taskState", taskInfo.TaskState,
		"taskStatus", taskInfo.TaskStatus,
	}
}

// taskProgressFields describes one progress poll of a Redfish task.
func taskProgressFields(operation, taskID string, prog *rc.TaskProgress) []any {
	return []any{
		"operation", operation,
		"taskID", taskID,
		"percentComplete", prog.PercentComplete,
		"taskState", prog.TaskState,
		"taskStatus", prog.TaskStatus,
	}
}
