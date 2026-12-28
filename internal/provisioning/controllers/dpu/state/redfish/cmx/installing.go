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
	"net/url"
	"strings"
	"sync"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rc "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/diag"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	httputils "github.com/nvidia/doca-platform/internal/provisioning/utils/http"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// osNotRunningReason marks the OSInstalled condition while the DPU is waiting for the OS and
	// dpu-agent. Its message doubles as the store for the last BootProgress read from the BMC.
	osNotRunningReason = "OSNotRunning"

	// bootProgressProbeInterval throttles the BMC BootProgress read. Reconciles run every
	// cutil.RequeueInterval (5s) for as long as the install takes.
	bootProgressProbeInterval = time.Minute

	// railHintProbeTimeout caps the best-effort BMC SEL probe so a slow/unreachable BMC cannot
	// delay the failure path.
	railHintProbeTimeout = 2 * time.Second

	// railHintMaxEntries caps how many of the most recent SEL entries we scan for a low-rail event.
	railHintMaxEntries = 20
)

// Installing runs the OS Installing phase for BlueField4CMX DPUs.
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

	// Check for installation timeout.
	if err := dutil.CheckInstallationTimeout(state, ctrlCtx.Options.OSInstallTimeout); err != nil {
		logger.Info("OS installation timeout exceeded", "timeout", ctrlCtx.Options.OSInstallTimeout, "error", err)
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

	if device.Labels[provisioningv1.DPUDeviceLabelSkipHWProvisioning] == labelValueTrue {
		logger.Info("skip-hw-provisioning label set - skipping BFB installation")
		cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondBFBTransferred, "", ""))
		cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondOSInstalled, "", ""))
		ctrlCtx.DPUInProvisioningMap.Remove(dutil.DPUID(dpu.UID))
		state.Phase = provisioningv1.DPURebooting
		return *state, nil
	}

	if dpu.Status.AgentStatus != nil && dpu.Status.AgentStatus.LastStartupTime != nil {
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), nil, "OsInstalled", "OS installed, waiting for the DPU agent to start"))
		clearInstallState(dpu.UID)
		ctrlCtx.DPUInProvisioningMap.Remove(dutil.DPUID(dpu.UID))
		state.Phase = provisioningv1.DPUConfig
		logger.Info("installation finished")
		return *state, nil
	}

	msg := "Waiting for DPU OS to finish booting and start dpu-agent"
	// CMX: remote virtual media, USB boot override, system reset. No BFB transfer.
	_, cond := cutil.GetDPUCondition(state, string(provisioningv1.DPUCondChangeBootTarget))
	if cond == nil || cond.Status != metav1.ConditionTrue {
		return installWithRetry(ctx, dpu, ctrlCtx, device, installOs)
	}

	if bootProgress := bootProgressState(ctx, dpu, ctrlCtx, logger); bootProgress != "" {
		msg = fmt.Sprintf("%s (BootProgress %s)", msg, bootProgress)
	} else if last := lastReportedWaitMessage(state); last != "" {
		msg = last
	}

	logger.Info(msg)
	cond = cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), nil, osNotRunningReason, msg)
	cond.Status = metav1.ConditionFalse
	cutil.SetDPUCondition(state, cond)
	return *state, nil
}

// installOs installs the OS on a CMX node. The BMC streams both images from the bfb-registry:
// the OS ISO on VirtualMedia USB1 and the per-DPU config ISO on USB2. A one-time USB boot override
// and ComputerSystem.Reset on System_0 then boot the installer. CMX has no BMC-side image staging
// and no BlueField Arm chassis reset.
func installOs(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext, dpuDevice *provisioningv1.DPUDevice) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx).WithValues("bmc", dpuDevice.BMCAddress())
	ctx = log.IntoContext(ctx, logger)
	state := dpu.Status.DeepCopy()
	logger.Info("installing OS for BlueField 4 CMX")

	bfbRegistryAddr, err := getBFBRegistryAddress(ctx, ctrlCtx, dpuDevice)
	if err != nil {
		err = fmt.Errorf("failed to get bfb-registry address: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), err, "FailToGetBFBRegistryAddress", err.Error()))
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

	readCtx, cancelRead := rc.ReadContext(ctx)
	defer cancelRead()
	client, err := ctrlCtx.RedfishProvider().AcquireForDevice(readCtx, dpu.Namespace, dpuDevice)
	if err != nil {
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondOSInstalled), err, "FailedToCreateClient", err.Error()))
		return *state, err
	}

	osImageURI, err := remoteImageURI(bfbRegistryAddr, bluefieldSoftware.Status.DownloadedComponents.OsIso)
	if err != nil {
		err = fmt.Errorf("failed to build the OS image URL: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondVirtualMediaInserted), err, "InvalidImageURL", err.Error()))
		return *state, newRestartOSInstallError(err)
	}
	if _, err := client.InsertRemoteVirtualMedia(ctx, rc.CMXVirtualMediaOS, osImageURI); err != nil {
		err = fmt.Errorf("failed to insert OS image into virtual media %s: %w", rc.CMXVirtualMediaOS, err)
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondVirtualMediaInserted), err, "FailToInsertVirtualMediaImage", err.Error()))
		return *state, newRestartOSInstallError(err)
	}

	configURI, err := remoteImageURI(bfbRegistryAddr, dpu.Status.BFCFGFile)
	if err != nil {
		err = fmt.Errorf("failed to build the config image URL: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondVirtualMediaInserted), err, "InvalidImageURL", err.Error()))
		return *state, newRestartOSInstallError(err)
	}
	if _, err := client.InsertRemoteVirtualMedia(ctx, rc.CMXVirtualMediaSeed, configURI); err != nil {
		err = fmt.Errorf("failed to insert config image into virtual media %s: %w", rc.CMXVirtualMediaSeed, err)
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondVirtualMediaInserted), err, "FailToInsertVirtualMediaConfig", err.Error()))
		return *state, newRestartOSInstallError(err)
	}
	logger.Info("virtual media inserted", "osImage", osImageURI, "config", configURI)

	if _, err := client.SetBootTarget(ctx, "Usb", true); err != nil {
		err = fmt.Errorf("failed to set boot target: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondChangeBootTarget), err, "FailToSetBootTarget", "Failed to set boot target to USB"))
		return *state, newRestartOSInstallError(err)
	}

	_, settings, err := client.GetSettingsForBootMutation(ctx)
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
	// The override must apply to one boot. Disabled lets the node boot normally, and Continuous
	// keeps the USB override after the install.
	if settings.Boot.BootSourceOverrideEnabled != "Once" {
		err = fmt.Errorf("boot source override is not enabled for one boot")
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondChangeBootTarget), err, "BootTargetNotApplied", fmt.Sprintf("Boot source override enabled is not Once: %s", settings.Boot.BootSourceOverrideEnabled)))
		return *state, newRestartOSInstallError(err)
	}

	// ComputerSystem.Reset also activates staged SBIOS and CX9 firmware.
	if _, err := client.ForceRestartDPUArm(ctx); err != nil {
		err = fmt.Errorf("failed to reset system: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondChassisReset), err, "FailToResetSystem", "Failed to reset system"))
		return *state, newRestartOSInstallError(err)
	}

	state.RedfishTaskID = nil

	vmCond := cutil.NewCondition(string(provisioningv1.DPUCondVirtualMediaInserted), nil, "", "Virtual media inserted")
	vmCond.Status = metav1.ConditionTrue
	cutil.SetDPUCondition(state, vmCond)

	bootCond := cutil.NewCondition(string(provisioningv1.DPUCondChangeBootTarget), nil, "", "Boot target changed to USB, system reset.")
	bootCond.Status = metav1.ConditionTrue
	cutil.SetDPUCondition(state, bootCond)

	logger.Info("System reset, waiting for the DPU agent to start")
	return *state, nil
}

// remoteImageURI returns the absolute URL a BMC fetches a bfb-registry file from. A registry address
// without a scheme is served over HTTPS, the same default the cloud-init URLs use, and an explicit
// http:// or https:// scheme is kept. The segments of file are percent-encoded one by one and then
// joined to the address by url.JoinPath, which unescapes what it is given. A name with a reserved
// character such as "#", "?" or "%" therefore stays part of the path. It fails when the registry
// address is not a valid URL.
func remoteImageURI(bfbRegistryAddr, file string) (string, error) {
	segments := strings.Split(file, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	base := httputils.EnsureHTTPSScheme(strings.TrimRight(bfbRegistryAddr, "/"))
	return url.JoinPath(base, segments...)
}

type installOSFn func(context.Context, *provisioningv1.DPU, *dutil.ControllerContext, *provisioningv1.DPUDevice) (provisioningv1.DPUStatus, error)

// installWithRetry runs one OS install attempt per reconcile. Failures wrapped as
// restartOSInstallError stay in OS Installing until Options.OSInstallRetries is exhausted, then
// transition to Error. Other errors are returned as-is.
func installWithRetry(
	ctx context.Context,
	dpu *provisioningv1.DPU,
	ctrlCtx *dutil.ControllerContext,
	dpuDevice *provisioningv1.DPUDevice,
	fn installOSFn,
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
		if releaseErr := releaseTask(ctx, ctrlCtx, dpu, &state, *id, nil); releaseErr != nil {
			return state, releaseErr
		}
		if state.RedfishTaskID != nil {
			logger.Info("failed Redfish task was already released; not counting the failure again", "taskID", *id)
			return state, err
		}
	}

	maxRuns := osInstallRetries(ctrlCtx.Options)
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

// osInstallRetries returns the configured retry cap or the default when unset.
func osInstallRetries(opts dutil.DPUOptions) int {
	if opts.OSInstallRetries > 0 {
		return int(opts.OSInstallRetries)
	}
	return int(dutil.DefaultOSInstallRetries)
}

// getBFBRegistryAddress returns the full bfb-registry address the BMC downloads from, in the BMC's
// IP family, as on BF3 and BF4: the IPv4 address for an IPv4 BMC, the IPv6 address for an IPv6 one.
func getBFBRegistryAddress(ctx context.Context, ctrlCtx *dutil.ControllerContext, dpuDevice *provisioningv1.DPUDevice) (string, error) {
	return ctrlCtx.BFBRegistryURL(ctx, dutil.BMCIPFamily(dpuDevice))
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

// bootProgressState renders the boot progress the BMC reports as the Redfish fields it came from,
// or "" when nothing was read (probe throttled or BMC unreachable).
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

// bestEffortRailHint queries the BMC SEL for a recent low-rail event on the monitored power rails
// and returns a short operator hint if one is found. All errors are silently swallowed.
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

// probeRailHint executes the SEL fetch and scan against an already-constructed Redfish client.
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

// installProgressProbedAt records when BootProgress was last read from the BMC, per DPU UID.
var installProgressProbedAt sync.Map

// checkInstallProgressState reports whether this DPU is due a BMC read of its install progress.
func checkInstallProgressState(dpuUID types.UID) bool {
	if v, ok := installProgressProbedAt.Load(dpuUID); ok && time.Since(v.(time.Time)) < bootProgressProbeInterval {
		return false
	}
	installProgressProbedAt.Store(dpuUID, time.Now())
	return true
}

// installRetryCounter tracks failed retryable OS install attempts per DPU UID across reconciles.
var installRetryCounter sync.Map

// incrementInstallRetryCounter atomically increments and returns the retry count for dpuUID.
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

// restartOSInstallError marks a failed OS install run that should count toward OSInstallRetries.
type restartOSInstallError struct {
	err error
}

// Error returns the wrapped error message.
func (e *restartOSInstallError) Error() string {
	if e == nil || e.err == nil {
		return ""
	}
	return e.err.Error()
}

// Unwrap returns the underlying error.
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

// isRestartOSInstallError reports whether err is a failed OS install run that Installing should
// count toward OSInstallRetries.
func isRestartOSInstallError(err error) bool {
	var ie *restartOSInstallError
	return errors.As(err, &ie)
}
