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

package dpudevice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rfclient "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	"github.com/nvidia/doca-platform/pkg/conditions"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// uefiPasswordWaitInterval is how often DPF looks for the boot that applies a staged UEFI
	// password change, and retries a change the BMC refused. It is the controller's default resync
	// period, requested explicitly so that the checks do not depend on how that period is set.
	uefiPasswordWaitInterval = 10 * time.Minute
	// uefiPasswordSyncInterval is how often DPF retries while the BMC accepts a change only after
	// the UEFI has booted once, as after a BMC factory reset.
	uefiPasswordSyncInterval = 3 * time.Minute
	// uefiPasswordBMCRetryInterval is how soon DPF tries again when it could not read the BMC or a
	// Secret.
	uefiPasswordBMCRetryInterval = time.Minute
	// uefiPasswordConflictRetryInterval is how soon DPF tries again when the device changed after
	// this reconcile read it, so that the change was neither recorded nor sent.
	uefiPasswordConflictRetryInterval = 5 * time.Second
	// uefiPasswordRestoreTimeout bounds how long DPF tries to put back the record of a change the BMC
	// did not take.
	uefiPasswordRestoreTimeout = 30 * time.Second
	// eventReasonUEFIPasswordStaged is the reason of the Normal Event recorded when the BMC accepts
	// a UEFI password change.
	eventReasonUEFIPasswordStaged = "UEFIPasswordStaged"
	// eventReasonUEFIPasswordOutcomeUnknown is the reason of the Warning Event recorded when the
	// BMC's answer to a UEFI password change is lost, and DPF assumes that the BMC took the change.
	eventReasonUEFIPasswordOutcomeUnknown = "UEFIPasswordOutcomeUnknown"
	// eventReasonUEFIPasswordRecordNotRestored is the reason of the Warning Event recorded when DPF
	// cannot take back its record of a change the BMC did not take, so that the record still says
	// that the change waits for the DPU's next reboot.
	eventReasonUEFIPasswordRecordNotRestored = "UEFIPasswordRecordNotRestored"
)

// errHeldUEFIPasswordMissing reports that the Secret the UEFI password came from no longer has a
// uefiPassword, so DPF does not know the UEFI's current password.
var errHeldUEFIPasswordMissing = errors.New("the Secret no longer has the uefiPassword the UEFI holds")

// stagedUEFIPasswordState is what the BMC shows about a staged UEFI password change.
type stagedUEFIPasswordState int

const (
	// stagedUEFIPasswordWaiting means no boot has applied the change yet.
	stagedUEFIPasswordWaiting stagedUEFIPasswordState = iota
	// stagedUEFIPasswordApplied means a boot after the change was staged applied it.
	stagedUEFIPasswordApplied
	// stagedUEFIPasswordDropped means the change is gone without a boot that consumed it (BF3), as
	// after a BMC factory reset. DPF stages it again.
	stagedUEFIPasswordDropped
)

// clockNow returns the current time. Tests replace r.now to control it.
func (r *DPUDeviceReconciler) clockNow() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

// syncUEFIPassword moves the DPU UEFI menu password toward the uefiPassword key of the Secret in
// status.bmcCredentialSecretName, and returns when reconcile should run again for it.
//
// The UEFI password lives on the DPU's Arm. DPF only stages a change through the BMC, and the
// DPU's next reboot applies it; DPF never reboots the DPU for it. Status records which Secret's
// uefiPassword the UEFI holds (uefiPasswordSecretName) and which one waits for that reboot
// (uefiPasswordStagedSecretName, uefiPasswordStagedLastBootTime),
// because the UEFI password cannot be read back and every change has to send the current one. DPF
// records a change before it sends it, and never sends it again once the BMC may have taken it
// (see stageUEFIPassword).
//
// It never fails reconcile: every outcome goes to the UEFIPasswordReady condition, a log line and,
// when it changes, an Event.
func (r *DPUDeviceReconciler) syncUEFIPassword(ctx context.Context, dpuDevice *provisioningv1.DPUDevice) ctrl.Result {
	// The UEFI password record is written with an optimistic lock, and each write moves the
	// resourceVersion of dpuDevice along, so that one reconcile can record a boot and stage the next
	// change. The patch at the end of reconcile must carry no precondition: put the version back.
	readVersion := dpuDevice.ResourceVersion
	defer func() { dpuDevice.ResourceVersion = readVersion }()

	if dpuDevice.Status.DPUType == provisioningv1.DPUTypeBlueField4CMX {
		setUEFIPasswordSkipped(dpuDevice, "DPF does not manage the UEFI password of a BlueField-4 CMX")
		return ctrl.Result{}
	}
	target := ptr.Deref(dpuDevice.Status.BMCCredentialSecretName, "")
	if target == "" {
		// The BMC credential is not settled yet. A later reconcile handles the UEFI password.
		return ctrl.Result{}
	}
	if ptr.Deref(dpuDevice.Status.UEFIPasswordStagedSecretName, "") == "" &&
		ptr.Deref(dpuDevice.Status.UEFIPasswordSecretName, "") == target {
		// The UEFI already holds this Secret's uefiPassword. DPF compares Secret names, so it does
		// not notice an in-place edit of the shared Secret, as for the BMC password.
		r.setUEFIPasswordApplied(dpuDevice, target)
		return ctrl.Result{}
	}
	if ptr.Deref(dpuDevice.Status.UEFIPasswordStagedSecretName, "") == "" {
		// With no change waiting, a target DPF does not send needs no BMC: a device whose Secrets
		// have no uefiPassword, or an invalid one, never opens a BMC session for its UEFI password.
		if _, result, done := r.targetUEFIPassword(ctx, dpuDevice, target); done {
			return result
		}
	}

	readCtx, cancel := rfclient.ReadContext(ctx)
	bmc, err := r.RedfishClients.AcquireForDevice(readCtx, dpuDevice.Namespace, dpuDevice)
	cancel()
	if err != nil {
		// The BMC connection is recovered by the steps that own it; the condition keeps its value.
		log.FromContext(ctx).V(3).Info("Cannot reach the BMC for the UEFI password, retrying", "error", err.Error())
		return ctrl.Result{RequeueAfter: uefiPasswordBMCRetryInterval}
	}

	if ptr.Deref(dpuDevice.Status.UEFIPasswordStagedSecretName, "") != "" {
		if result, done := r.checkStagedUEFIPassword(ctx, dpuDevice, bmc); done {
			return result
		}
	}
	return r.moveUEFIPasswordToTarget(ctx, dpuDevice, bmc, target)
}

// checkStagedUEFIPassword looks for the boot that applies the staged change. When the BMC shows
// one, it records the change as applied. When a BF3 change is gone without a boot, it forgets it,
// so that moveUEFIPasswordToTarget stages it again. done tells the caller to return result.
func (r *DPUDeviceReconciler) checkStagedUEFIPassword(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, bmc *rfclient.Client) (ctrl.Result, bool) {
	log := log.FromContext(ctx)
	staged := ptr.Deref(dpuDevice.Status.UEFIPasswordStagedSecretName, "")
	state, err := stagedUEFIPasswordStateOf(ctx, bmc, dpuDevice.Status.UEFIPasswordStagedLastBootTime)
	if err != nil {
		log.Info("Cannot read the BMC's view of the staged UEFI password change, retrying", "secret", staged, "error", err.Error())
		return ctrl.Result{RequeueAfter: uefiPasswordBMCRetryInterval}, true
	}
	switch state {
	case stagedUEFIPasswordApplied:
		if result, done := r.recordStagedUEFIPasswordApplied(ctx, dpuDevice); done {
			return result, true
		}
		log.Info("The DPU UEFI applied the staged password", "secret", staged)
	case stagedUEFIPasswordDropped:
		log.Info("The staged UEFI password change is gone without a boot that applied it, staging it again", "secret", staged)
		dropped := dpuDevice.DeepCopy()
		dropped.Status.UEFIPasswordStagedSecretName = nil
		dropped.Status.UEFIPasswordStagedLastBootTime = nil
		if err := r.releaseUEFIPasswordSecret(ctx, dropped, staged); err != nil {
			// Keep the record until the Secret is released: once nothing names it, nothing would
			// release it.
			log.Error(err, "Cannot release the Secret of the dropped UEFI password change, retrying", "secret", staged)
			return ctrl.Result{RequeueAfter: uefiPasswordBMCRetryInterval}, true
		}
		if result, done := r.writeUEFIPasswordRecord(ctx, dpuDevice, dpuDevice.Status.UEFIPasswordSecretName, nil, nil); done {
			return result, true
		}
	}
	return ctrl.Result{}, false
}

// stagedUEFIPasswordStateOf reads what the BMC shows about a staged change, when the DPU reported
// bootTime as its last boot before DPF sent it.
//
// DPF compares the DPU's boot time only with itself: the boot that applies the change gives the DPU
// another boot time, whatever the offset between the DPU's clock and the controller's.
//   - BF4: a boot is seen when BootProgress.LastStateTime differs from bootTime. The BMC already
//     treats the new password as current; the boot makes the UEFI apply it.
//   - BF3: the change is applied when it is no longer pending and the UEFI synced its BIOS attributes
//     since bootTime, which changes the Bios DateTime. A change that is gone without such a sync was
//     dropped.
//
// Without bootTime, the DPU reported no boot time when DPF sent the change, so any boot time it
// reports later shows a boot since.
func stagedUEFIPasswordStateOf(ctx context.Context, bmc *rfclient.Client, bootTime *metav1.Time) (stagedUEFIPasswordState, error) {
	if bmc.IsBF4() {
		_, system, err := bmc.GetSystem(ctx)
		if err != nil {
			return stagedUEFIPasswordWaiting, err
		}
		if bootedSince(redfishBootTime(system.BootProgress.LastStateTime), bootTime) {
			return stagedUEFIPasswordApplied, nil
		}
		return stagedUEFIPasswordWaiting, nil
	}

	pending, err := bmc.BF3UEFIPasswordPending(ctx)
	if err != nil {
		return stagedUEFIPasswordWaiting, err
	}
	if pending {
		return stagedUEFIPasswordWaiting, nil
	}
	_, bios, err := bmc.GetBios(ctx)
	if err != nil {
		return stagedUEFIPasswordWaiting, err
	}
	if bootedSince(redfishBootTime(bios.Attributes.DateTime), bootTime) {
		return stagedUEFIPasswordApplied, nil
	}
	return stagedUEFIPasswordDropped, nil
}

// bootedSince reports whether bootedAt, the boot time the DPU reports now, shows a boot since
// bootTime, the one it reported when DPF sent the change: a different time, or any time when it
// reported none then.
func bootedSince(bootedAt, bootTime *metav1.Time) bool {
	return bootedAt != nil && (bootTime == nil || !bootedAt.Equal(bootTime))
}

// redfishBootTime returns a boot time the DPU reported, to the second as status stores it, or nil
// when the value is not a Redfish date-time.
func redfishBootTime(value string) *metav1.Time {
	t, ok := parseRedfishTime(value)
	if !ok {
		return nil
	}
	return ptr.To(metav1.NewTime(t.UTC().Truncate(time.Second)))
}

// parseRedfishTime parses a Redfish date-time such as "2026-11-24T21:20:40Z" or
// "2026-11-24T21:20:40.315230+00:00".
func parseRedfishTime(value string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, value)
	return t, err == nil
}

// recordStagedUEFIPasswordApplied records that the UEFI holds the staged Secret's uefiPassword. It
// first releases the Secret of the previous one, judged by the record as it will be, so that a failed
// release leaves the record as it was and the next reconcile records the change again. Then it writes
// the record with an optimistic lock (see writeUEFIPasswordRecord). done tells the caller to return
// result.
func (r *DPUDeviceReconciler) recordStagedUEFIPasswordApplied(ctx context.Context, dpuDevice *provisioningv1.DPUDevice) (ctrl.Result, bool) {
	previous := ptr.Deref(dpuDevice.Status.UEFIPasswordSecretName, "")
	staged := ptr.Deref(dpuDevice.Status.UEFIPasswordStagedSecretName, "")
	applied := dpuDevice.DeepCopy()
	applied.Status.UEFIPasswordSecretName = ptr.To(staged)
	applied.Status.UEFIPasswordStagedSecretName = nil
	applied.Status.UEFIPasswordStagedLastBootTime = nil
	if err := r.releaseUEFIPasswordSecret(ctx, applied, previous); err != nil {
		log.FromContext(ctx).Error(err, "Cannot release the Secret of the previous UEFI password, retrying", "secret", previous)
		return ctrl.Result{RequeueAfter: uefiPasswordBMCRetryInterval}, true
	}
	if result, done := r.writeUEFIPasswordRecord(ctx, dpuDevice, ptr.To(staged), nil, nil); done {
		return result, true
	}
	r.emitEvent(dpuDevice, corev1.EventTypeNormal, provisioningv1.ReasonUEFIPasswordApplied,
		fmt.Sprintf("The DPU UEFI applied the uefiPassword of Secret %q", staged))
	return ctrl.Result{}, false
}

// writeUEFIPasswordRecord writes the UEFI password record, held and the change staged when the DPU's
// last boot was at bootTime, to the device's status with an optimistic lock, and copies it to
// dpuDevice only once the write succeeded. When the device changed after this reconcile read it, as
// when another reconcile already recorded the same boot and staged the next change, the write fails
// with a conflict and dpuDevice is left as it was, so that the patch at the end of reconcile does not
// undo the newer record. done tells the caller to return result.
func (r *DPUDeviceReconciler) writeUEFIPasswordRecord(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, held, staged *string, bootTime *metav1.Time) (ctrl.Result, bool) {
	log := log.FromContext(ctx)
	written := dpuDevice.DeepCopy()
	written.Status.UEFIPasswordSecretName = held
	written.Status.UEFIPasswordStagedSecretName = staged
	written.Status.UEFIPasswordStagedLastBootTime = bootTime
	patch := client.MergeFromWithOptions(dpuDevice.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if err := r.Client.Status().Patch(ctx, written, patch); err != nil {
		if apierrors.IsConflict(err) {
			log.V(3).Info("The DPUDevice changed after this reconcile read it; recording the UEFI password later")
			return ctrl.Result{RequeueAfter: uefiPasswordConflictRetryInterval}, true
		}
		log.Info("Cannot record the UEFI password, retrying", "error", err.Error())
		return ctrl.Result{RequeueAfter: uefiPasswordBMCRetryInterval}, true
	}
	dpuDevice.ResourceVersion = written.ResourceVersion
	dpuDevice.Status.UEFIPasswordSecretName = held
	dpuDevice.Status.UEFIPasswordStagedSecretName = staged
	dpuDevice.Status.UEFIPasswordStagedLastBootTime = bootTime
	return ctrl.Result{}, false
}

// moveUEFIPasswordToTarget compares the uefiPassword of target with the one the UEFI holds or the
// one that waits for a reboot, and stages a change when they differ.
func (r *DPUDeviceReconciler) moveUEFIPasswordToTarget(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, bmc *rfclient.Client, target string) ctrl.Result {
	targetPassword, result, done := r.targetUEFIPassword(ctx, dpuDevice, target)
	if done {
		return result
	}

	if ptr.Deref(dpuDevice.Status.UEFIPasswordStagedSecretName, "") != "" {
		return r.restageUEFIPassword(ctx, dpuDevice, bmc, target, targetPassword)
	}

	heldPassword, err := r.heldUEFIPassword(ctx, dpuDevice, bmc)
	if err != nil {
		return r.recordUEFIPasswordSecretError(ctx, dpuDevice, ptr.Deref(dpuDevice.Status.UEFIPasswordSecretName, ""), err)
	}
	if heldPassword == targetPassword {
		// The new Secret holds the password the UEFI already has: only the record changes.
		previous := dpuDevice.Status.UEFIPasswordSecretName
		dpuDevice.Status.UEFIPasswordSecretName = ptr.To(target)
		if err := r.releaseUEFIPasswordSecret(ctx, dpuDevice, ptr.Deref(previous, "")); err != nil {
			dpuDevice.Status.UEFIPasswordSecretName = previous
			log.FromContext(ctx).Error(err, "Cannot release the Secret of the previous UEFI password, retrying", "secret", ptr.Deref(previous, ""))
			return ctrl.Result{RequeueAfter: uefiPasswordBMCRetryInterval}
		}
		r.setUEFIPasswordApplied(dpuDevice, target)
		return ctrl.Result{}
	}
	return r.stageUEFIPassword(ctx, dpuDevice, bmc, heldPassword, targetPassword, target)
}

// targetUEFIPassword reads the uefiPassword of target, the Secret DPF moves the UEFI password to. done
// tells the caller to return result instead: the Secret cannot be read, it has no uefiPassword, or
// DPF does not send its uefiPassword (see invalidUEFIPassword).
func (r *DPUDeviceReconciler) targetUEFIPassword(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, target string) (string, ctrl.Result, bool) {
	staged := ptr.Deref(dpuDevice.Status.UEFIPasswordStagedSecretName, "")
	waiting := ""
	if staged != "" {
		waiting = fmt.Sprintf("; the change staged from Secret %q still waits for the DPU's next reboot", staged)
	}

	targetPassword, err := rfclient.UEFIPasswordOf(ctx, dpuDevice.Namespace, target, r.Client)
	if err != nil {
		return "", r.recordUEFIPasswordSecretError(ctx, dpuDevice, target, err), true
	}
	if targetPassword == "" {
		setUEFIPasswordSkipped(dpuDevice, noUEFIPasswordKeyMessage(target)+waiting)
		if staged != "" {
			return "", ctrl.Result{RequeueAfter: uefiPasswordWaitInterval}, true
		}
		return "", ctrl.Result{}, true
	}
	// DPF checked the uefiPassword of a Secret its record names before it sent it, and it does not
	// notice an in-place edit of such a Secret (see syncUEFIPassword).
	if !namesUEFIPasswordSecret(dpuDevice, target) {
		if problem := invalidUEFIPassword(targetPassword); problem != "" {
			r.setUEFIPasswordFailed(dpuDevice, provisioningv1.ReasonUEFIPasswordInvalid, fmt.Sprintf(
				"The uefiPassword of Secret %q %s, so DPF does not send it: a UEFI password must be printable ASCII, from space to ~, and not only spaces%s", target, problem, waiting))
			return "", ctrl.Result{RequeueAfter: uefiPasswordWaitInterval}, true
		}
	}
	return targetPassword, ctrl.Result{}, false
}

// invalidUEFIPassword returns why DPF does not send password as a UEFI password, or "". The UEFI menu
// takes printable ASCII only, so a password the UEFI took with any other character, such as the line
// break that echo adds, could never be typed and would lock the menu. A password of only spaces is a
// mistake. DPF checks nothing else: the BMC (BF4) or the UEFI (BF3) applies the platform's password
// rules. The result never holds any part of password.
func invalidUEFIPassword(password string) string {
	if strings.HasSuffix(password, "\n") {
		return "ends with a line break"
	}
	for i := 0; i < len(password); i++ {
		if password[i] < ' ' || password[i] > '~' {
			return "has a character that is not printable ASCII"
		}
	}
	if strings.Trim(password, " ") == "" {
		return "has only spaces"
	}
	return ""
}

// restageUEFIPassword handles a new target while a change still waits for a reboot. A target with
// the staged password only renames the staged Secret. On BF3, DPF stages the new password over the
// waiting change, with the password the UEFI still holds as the old one. On BF4 it sends nothing
// until the reboot applied the waiting change: a BF4 BMC that refuses a change while another one
// waits also cancels the waiting one, and DPF would then record a change the UEFI never gets.
func (r *DPUDeviceReconciler) restageUEFIPassword(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, bmc *rfclient.Client, target, targetPassword string) ctrl.Result {
	staged := ptr.Deref(dpuDevice.Status.UEFIPasswordStagedSecretName, "")
	if staged == target {
		cond := meta.FindStatusCondition(dpuDevice.GetConditions(), string(provisioningv1.ConditionDpuDeviceUEFIPasswordReady))
		if changeToFailed(cond, target) {
			// The change failed, and DPF could not take back its record of it (see stageUEFIPassword):
			// keep the failure in view instead of reporting the change as waiting.
			return ctrl.Result{RequeueAfter: uefiPasswordWaitInterval}
		}
		message := fmt.Sprintf("The uefiPassword of Secret %q is staged; the DPU's next reboot applies it", target)
		if cond != nil &&
			cond.Reason == string(conditions.ReasonPending) && strings.Contains(cond.Message, fmt.Sprintf("%q", target)) {
			// Keep the message of the staging: it says whether the BMC's answer was lost.
			message = cond.Message
		}
		setUEFIPasswordPending(dpuDevice, message)
		return ctrl.Result{RequeueAfter: uefiPasswordWaitInterval}
	}

	stagedPassword, err := rfclient.UEFIPasswordOf(ctx, dpuDevice.Namespace, staged, r.Client)
	if err != nil {
		return r.recordUEFIPasswordSecretError(ctx, dpuDevice, staged, err)
	}
	if stagedPassword == targetPassword {
		dpuDevice.Status.UEFIPasswordStagedSecretName = ptr.To(target)
		if err := r.releaseUEFIPasswordSecret(ctx, dpuDevice, staged); err != nil {
			dpuDevice.Status.UEFIPasswordStagedSecretName = ptr.To(staged)
			log.FromContext(ctx).Error(err, "Cannot release the Secret of the replaced UEFI password change, retrying", "secret", staged)
			return ctrl.Result{RequeueAfter: uefiPasswordBMCRetryInterval}
		}
		setUEFIPasswordPending(dpuDevice, fmt.Sprintf("The uefiPassword of Secret %q is staged; the DPU's next reboot applies it", target))
		return ctrl.Result{RequeueAfter: uefiPasswordWaitInterval}
	}

	if bmc.IsBF4() {
		setUEFIPasswordPending(dpuDevice, fmt.Sprintf(
			"The uefiPassword of Secret %q waits for the DPU's next reboot; DPF changes the UEFI password to the uefiPassword of Secret %q after that reboot", staged, target))
		return ctrl.Result{RequeueAfter: uefiPasswordWaitInterval}
	}
	oldPassword, err := r.heldUEFIPassword(ctx, dpuDevice, bmc)
	if err != nil {
		return r.recordUEFIPasswordSecretError(ctx, dpuDevice, ptr.Deref(dpuDevice.Status.UEFIPasswordSecretName, ""), err)
	}
	return r.stageUEFIPassword(ctx, dpuDevice, bmc, oldPassword, targetPassword, target)
}

// heldUEFIPassword returns the password the UEFI holds as far as DPF knows: the uefiPassword of
// status.uefiPasswordSecretName, or the platform's factory password before DPF has set one.
func (r *DPUDeviceReconciler) heldUEFIPassword(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, bmc *rfclient.Client) (string, error) {
	held := ptr.Deref(dpuDevice.Status.UEFIPasswordSecretName, "")
	if held == "" {
		if bmc.IsBF4() {
			// A BlueField-4 ships without a UEFI password, and accepts its first one with an
			// empty old password.
			return "", nil
		}
		return rfclient.BF3UEFIFactoryPassword, nil
	}
	password, err := rfclient.UEFIPasswordOf(ctx, dpuDevice.Namespace, held, r.Client)
	if err != nil {
		return "", err
	}
	if password == "" {
		return "", errHeldUEFIPasswordMissing
	}
	return password, nil
}

// stageUEFIPassword records the change, sends it to the BMC and records the outcome.
//
// From its 200 on, a BF4 BMC treats the new password as current and refuses the same change sent
// again, and such a refused resend can cancel the change that waits for the reboot. So DPF never
// sends a change again once the BMC may have taken it:
//   - It writes the change to the device's status before it sends it, with an optimistic lock. A
//     reconcile that started from an outdated copy of the device, as from a lagging cache, gets a
//     conflict and sends nothing.
//   - When the BMC takes the change, the record stays.
//   - When the BMC's answer is lost (ErrUEFIPasswordOutcomeUnknown), DPF assumes that the BMC took
//     the change: the record stays, and a Warning Event says so.
//   - When the BMC refused the change, or it was not sent, DPF puts the record back as it was, and
//     sends the change again only after the wait the condition announces (see uefiPasswordRetries).
func (r *DPUDeviceReconciler) stageUEFIPassword(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, bmc *rfclient.Client, oldPassword, newPassword, secretName string) ctrl.Result {
	log := log.FromContext(ctx)
	if wait := r.uefiRetries.wait(dpuDevice.UID, secretName, r.clockNow()); wait > 0 {
		log.V(3).Info("The UEFI password change could not be staged a moment ago; trying again later", "secret", secretName, "in", wait.String())
		return ctrl.Result{RequeueAfter: wait}
	}
	// The DPU's last boot time before the change: the boot that applies it gives the DPU another one
	// (see stagedUEFIPasswordStateOf).
	var bootTime *metav1.Time
	switch {
	case bmc.IsBF4():
		_, system, err := bmc.GetSystem(ctx)
		if err != nil {
			log.Info("Cannot read the DPU's last boot before staging the UEFI password, retrying", "error", err.Error())
			return ctrl.Result{RequeueAfter: uefiPasswordBMCRetryInterval}
		}
		bootTime = redfishBootTime(system.BootProgress.LastStateTime)
	case dpuDevice.Status.DPUType == provisioningv1.DPUTypeBlueField3:
		// After a BMC factory reset the BF3 BMC lists no UEFI password attribute until the UEFI has
		// booted once. Wait for it before sending any password.
		_, bios, err := bmc.GetBios(ctx)
		if err != nil {
			log.Info("Cannot read the BIOS attributes before staging the UEFI password, retrying", "error", err.Error())
			return ctrl.Result{RequeueAfter: uefiPasswordBMCRetryInterval}
		}
		if !bool(bios.Attributes.UefiPasswordListed) {
			return r.retryUEFIPasswordLater(dpuDevice, secretName,
				r.recordUEFIPasswordChangeError(ctx, dpuDevice, secretName, &rfclient.UEFIPasswordError{Reason: rfclient.ErrUEFIPasswordNeedsSync}))
		}
		bootTime = redfishBootTime(bios.Attributes.DateTime)
	}

	replaced, replacedBootTime := dpuDevice.Status.UEFIPasswordStagedSecretName, dpuDevice.Status.UEFIPasswordStagedLastBootTime
	if err := r.writeStagedUEFIPassword(ctx, dpuDevice, ptr.To(secretName), bootTime, true); err != nil {
		if apierrors.IsConflict(err) {
			log.V(3).Info("The DPUDevice changed after this reconcile read it; sending the UEFI password change later", "secret", secretName)
			return ctrl.Result{RequeueAfter: uefiPasswordConflictRetryInterval}
		}
		log.Info("Cannot record the UEFI password change before sending it, retrying", "secret", secretName, "error", err.Error())
		return ctrl.Result{RequeueAfter: uefiPasswordBMCRetryInterval}
	}

	var err error
	if bmc.IsBF4() {
		err = bmc.ChangeBF4UEFIPassword(ctx, oldPassword, newPassword)
	} else {
		err = bmc.StageBF3UEFIPassword(ctx, oldPassword, newPassword)
	}
	switch {
	case err == nil:
		r.uefiRetries.forget(dpuDevice.UID)
		return r.recordUEFIPasswordStaged(ctx, dpuDevice, secretName, ptr.Deref(replaced, ""), nil)
	case errors.Is(err, rfclient.ErrUEFIPasswordOutcomeUnknown):
		r.uefiRetries.forget(dpuDevice.UID)
		return r.recordUEFIPasswordStaged(ctx, dpuDevice, secretName, ptr.Deref(replaced, ""), err)
	default:
		if restoreErr := r.restoreStagedUEFIPassword(ctx, dpuDevice, replaced, replacedBootTime); restoreErr != nil {
			log.Error(restoreErr, "Cannot take back the record of a UEFI password change the BMC did not take; DPF treats the change as staged", "secret", secretName)
			r.emitEvent(dpuDevice, corev1.EventTypeWarning, eventReasonUEFIPasswordRecordNotRestored, fmt.Sprintf(
				"DPF could not take back its record of the change to the uefiPassword of Secret %q, which the BMC did not take, so the record says that the change waits for the DPU's next reboot. The UEFI keeps its previous password: keep that password, even if DPF reports UEFIPasswordApplied after the reboot", secretName))
		}
		return r.retryUEFIPasswordLater(dpuDevice, secretName, r.recordUEFIPasswordChangeError(ctx, dpuDevice, secretName, err))
	}
}

// uefiPasswordRetries remembers, per device, when DPF may send again a UEFI password change it could
// not stage. An attempt writes the staged fields and puts them back after a refusal, and each status
// write triggers a reconcile, which would otherwise send the refused change again at once, in a
// loop. It lives in the controller process: after a restart, DPF tries once right away.
type uefiPasswordRetries struct {
	mu   sync.Mutex
	next map[types.UID]uefiPasswordRetry
}

// uefiPasswordRetry is when DPF may send again a change toward secretName.
type uefiPasswordRetry struct {
	secretName string
	notBefore  time.Time
}

// wait returns how long DPF still waits before it sends again a change toward secretName, or 0. A
// change toward another Secret, as after a new rotation, does not wait.
func (t *uefiPasswordRetries) wait(uid types.UID, secretName string, now time.Time) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	retry, ok := t.next[uid]
	if !ok || retry.secretName != secretName || !now.Before(retry.notBefore) {
		return 0
	}
	return retry.notBefore.Sub(now)
}

// failed records that a change toward secretName could not be staged, and that DPF may send it again
// at notBefore.
func (t *uefiPasswordRetries) failed(uid types.UID, secretName string, notBefore time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.next == nil {
		t.next = map[types.UID]uefiPasswordRetry{}
	}
	t.next[uid] = uefiPasswordRetry{secretName: secretName, notBefore: notBefore}
}

// forget drops what was recorded for the device, once a change is staged.
func (t *uefiPasswordRetries) forget(uid types.UID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.next, uid)
}

// retryUEFIPasswordLater records that the change toward secretName could not be staged, so that DPF
// sends it again only after result.RequeueAfter, and returns result.
func (r *DPUDeviceReconciler) retryUEFIPasswordLater(dpuDevice *provisioningv1.DPUDevice, secretName string, result ctrl.Result) ctrl.Result {
	r.uefiRetries.failed(dpuDevice.UID, secretName, r.clockNow().Add(result.RequeueAfter))
	return result
}

// writeStagedUEFIPassword writes the staged fields, and the held Secret as dpuDevice has it, to the
// device's status in the API server, and then the staged fields to dpuDevice. With lock, the write
// fails with a conflict when the device changed after dpuDevice was read. After a write, dpuDevice
// carries the written resourceVersion, so that a later locked write of this reconcile, such as the
// change staged right after a recorded boot, does not conflict with this one; syncUEFIPassword puts
// the version back before the patch at the end of reconcile, which must carry no precondition.
func (r *DPUDeviceReconciler) writeStagedUEFIPassword(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, secretName *string, bootTime *metav1.Time, lock bool) error {
	base := dpuDevice.DeepCopy()
	// The patch also carries the held Secret as dpuDevice has it.
	base.Status.UEFIPasswordSecretName = nil
	patch := client.MergeFrom(base)
	if lock {
		patch = client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})
	}
	written := dpuDevice.DeepCopy()
	written.Status.UEFIPasswordStagedSecretName = secretName
	written.Status.UEFIPasswordStagedLastBootTime = bootTime
	if err := r.Client.Status().Patch(ctx, written, patch); err != nil {
		return err
	}
	dpuDevice.ResourceVersion = written.ResourceVersion
	dpuDevice.Status.UEFIPasswordStagedSecretName = secretName
	dpuDevice.Status.UEFIPasswordStagedLastBootTime = bootTime
	return nil
}

// restoreStagedUEFIPassword puts the staged fields back as they were before a change the BMC did not
// take. It retries briefly, because until it succeeds the record says that the change was staged. It
// runs even when the reconcile's context has ended, as when the controller stops right after DPF
// recorded the change: the change was then not sent, and the record must not say that it waits.
func (r *DPUDeviceReconciler) restoreStagedUEFIPassword(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, secretName *string, bootTime *metav1.Time) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), uefiPasswordRestoreTimeout)
	defer cancel()
	return retry.OnError(retry.DefaultBackoff, func(error) bool { return true }, func() error {
		return r.writeStagedUEFIPassword(ctx, dpuDevice, secretName, bootTime, false)
	})
}

// recordUEFIPasswordStaged reports a change whose record stays: the BMC took it, or its answer was
// lost (lost is that error) and DPF assumes that the BMC took it. It releases the Secret of a change
// the new one replaced; the new change is on the BMC, so status moves on even when the release fails.
func (r *DPUDeviceReconciler) recordUEFIPasswordStaged(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, secretName, replaced string, lost error) ctrl.Result {
	log := log.FromContext(ctx)
	if err := r.releaseUEFIPasswordSecret(ctx, dpuDevice, replaced); err != nil {
		log.Error(err, "Cannot release the Secret of the replaced UEFI password change; remove its finalizer by hand once it is unused", "secret", replaced)
	}
	if lost != nil {
		log.Info("The BMC's answer to the UEFI password change was lost; DPF assumes that the BMC took it, and does not send it again", "secret", secretName, "error", lost.Error())
		r.emitEvent(dpuDevice, corev1.EventTypeWarning, eventReasonUEFIPasswordOutcomeUnknown, fmt.Sprintf(
			"The BMC's answer to the change to the uefiPassword of Secret %q was lost (%v). DPF assumes that the BMC took the change, and does not send it again. If the UEFI menu does not accept the new password after the DPU's next reboot, the BMC did not take it: the UEFI still has its previous password", secretName, lost))
		setUEFIPasswordPending(dpuDevice, fmt.Sprintf(
			"The uefiPassword of Secret %q is assumed staged: the BMC's answer to the change was lost, so DPF does not send it again. The DPU's next reboot applies it", secretName))
		return ctrl.Result{RequeueAfter: uefiPasswordWaitInterval}
	}
	log.Info("The BMC accepted the UEFI password change; the DPU's next reboot applies it", "secret", secretName)
	r.emitEvent(dpuDevice, corev1.EventTypeNormal, eventReasonUEFIPasswordStaged,
		fmt.Sprintf("Staged the uefiPassword of Secret %q; the DPU's next reboot applies it", secretName))
	setUEFIPasswordPending(dpuDevice, fmt.Sprintf("The uefiPassword of Secret %q is staged; the DPU's next reboot applies it", secretName))
	return ctrl.Result{RequeueAfter: uefiPasswordWaitInterval}
}

// recordUEFIPasswordChangeError reports a change that was not staged. The error carries the HTTP
// status and the Redfish error code, never a password or the BMC's text.
func (r *DPUDeviceReconciler) recordUEFIPasswordChangeError(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, secretName string, err error) ctrl.Result {
	log.FromContext(ctx).Info("The UEFI password change was not staged", "secret", secretName, "error", err.Error())
	switch {
	case errors.Is(err, rfclient.ErrUEFIPasswordNeedsSync):
		setUEFIPasswordPending(dpuDevice, fmt.Sprintf(
			"The uefiPassword of Secret %q is not staged yet: the BMC accepts a UEFI password change only after the UEFI has booted once, as after a BMC factory reset. DPF retries every few minutes", secretName))
		return ctrl.Result{RequeueAfter: uefiPasswordSyncInterval}
	case errors.Is(err, rfclient.ErrUEFIPasswordRejected):
		r.setUEFIPasswordFailed(dpuDevice, provisioningv1.ReasonUEFIPasswordRejected, fmt.Sprintf(
			"The BMC refused the UEFI password change to the uefiPassword of Secret %q: either the current UEFI password DPF sent is wrong, because the UEFI password was changed outside DPF, or the uefiPassword is not 15 to 25 ASCII characters (%v)", secretName, err))
	case errors.Is(err, rfclient.ErrUEFIPasswordUnsupported):
		r.setUEFIPasswordFailed(dpuDevice, provisioningv1.ReasonUEFIPasswordUnsupported, fmt.Sprintf(
			"The BMC firmware cannot change the UEFI password over Redfish (%v)", err))
	default:
		r.setUEFIPasswordFailed(dpuDevice, provisioningv1.ReasonUEFIPasswordChangeFailed, fmt.Sprintf(
			"The UEFI password change to the uefiPassword of Secret %q failed: %v", secretName, err))
	}
	return ctrl.Result{RequeueAfter: uefiPasswordWaitInterval}
}

// recordUEFIPasswordSecretError reports a Secret DPF could not read a UEFI password from.
func (r *DPUDeviceReconciler) recordUEFIPasswordSecretError(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, secretName string, err error) ctrl.Result {
	switch {
	case apierrors.IsNotFound(err):
		r.setUEFIPasswordFailed(dpuDevice, provisioningv1.ReasonUEFIPasswordSecretNotFound, fmt.Sprintf(
			"Secret %q, which holds a UEFI password DPF needs, is not found", secretName))
		return ctrl.Result{RequeueAfter: uefiPasswordWaitInterval}
	case errors.Is(err, errHeldUEFIPasswordMissing):
		r.setUEFIPasswordFailed(dpuDevice, provisioningv1.ReasonUEFIPasswordSecretNotFound, fmt.Sprintf(
			"Secret %q no longer has the uefiPassword the UEFI holds, so DPF cannot change the UEFI password", secretName))
		return ctrl.Result{RequeueAfter: uefiPasswordWaitInterval}
	default:
		log.FromContext(ctx).Info("Cannot read a UEFI password Secret, retrying", "secret", secretName, "error", err.Error())
		return ctrl.Result{RequeueAfter: uefiPasswordBMCRetryInterval}
	}
}

// releaseUEFIPasswordSecret removes DPF's finalizer from a Secret the UEFI fields stopped naming,
// unless the Secret is still referenced: by this device's BMC spec or status, by its UEFI fields,
// or by another DPUDevice. The shared Secret never has the finalizer.
func (r *DPUDeviceReconciler) releaseUEFIPasswordSecret(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, secretName string) error {
	if secretName == "" || secretName == rfclient.BMCPasswordSecret {
		return nil
	}
	for _, name := range []*string{
		dpuDevice.Spec.BMCCredentialSecretName,
		dpuDevice.Status.BMCCredentialSecretName,
		dpuDevice.Status.UEFIPasswordSecretName,
		dpuDevice.Status.UEFIPasswordStagedSecretName,
	} {
		if ptr.Deref(name, "") == secretName {
			return nil
		}
	}
	inUse, err := r.isCredentialSecretInUseByOtherDevice(ctx, dpuDevice, secretName)
	if err != nil || inUse {
		return err
	}
	return r.removeCredentialFinalizer(ctx, dpuDevice.Namespace, secretName)
}

// namesUEFIPasswordSecret reports whether the device's UEFI fields name the Secret: the UEFI holds
// its uefiPassword, or the change to it waits for a reboot.
func namesUEFIPasswordSecret(dpuDevice *provisioningv1.DPUDevice, secretName string) bool {
	return secretName != "" &&
		(ptr.Deref(dpuDevice.Status.UEFIPasswordSecretName, "") == secretName ||
			ptr.Deref(dpuDevice.Status.UEFIPasswordStagedSecretName, "") == secretName)
}

// setUEFIPasswordApplied reports that the UEFI holds the uefiPassword of secretName. A BF3 BMC
// shows a change the UEFI refused at boot exactly like an applied one, so the BF3 message says so.
func (r *DPUDeviceReconciler) setUEFIPasswordApplied(dpuDevice *provisioningv1.DPUDevice, secretName string) {
	message := fmt.Sprintf("The DPU UEFI holds the uefiPassword of Secret %q", secretName)
	if dpuDevice.Status.DPUType == provisioningv1.DPUTypeBlueField3 {
		message += ", as far as DPF can tell: a BlueField-3 BMC reports a change the UEFI refused at boot like an applied one"
	}
	setUEFIPasswordCondition(dpuDevice, metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordApplied, message)
}

// changeToFailed reports whether cond says that the BMC did not take the change to the uefiPassword of
// target: it refused it, failed it, or cannot change the UEFI password at all.
func changeToFailed(cond *metav1.Condition, target string) bool {
	if cond == nil || cond.Status != metav1.ConditionFalse {
		return false
	}
	switch cond.Reason {
	case provisioningv1.ReasonUEFIPasswordUnsupported:
		return true
	case provisioningv1.ReasonUEFIPasswordRejected, provisioningv1.ReasonUEFIPasswordChangeFailed:
		return strings.Contains(cond.Message, fmt.Sprintf("%q", target))
	}
	return false
}

// noUEFIPasswordKeyMessage is the Skipped message for a target Secret without uefiPassword.
func noUEFIPasswordKeyMessage(target string) string {
	return fmt.Sprintf("Secret %q has no uefiPassword key, so DPF does not change the UEFI password", target)
}

// setUEFIPasswordSkipped reports that DPF does not manage the UEFI password of the device.
func setUEFIPasswordSkipped(dpuDevice *provisioningv1.DPUDevice, message string) {
	setUEFIPasswordCondition(dpuDevice, metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordSkipped, message)
}

// setUEFIPasswordPending reports a change that waits: for the DPU's next reboot, or for the UEFI to
// boot once before the BMC accepts it. It uses the generic reason Pending, so dpfctl treats it as
// a normal waiting state rather than an issue.
func setUEFIPasswordPending(dpuDevice *provisioningv1.DPUDevice, message string) {
	setUEFIPasswordCondition(dpuDevice, metav1.ConditionUnknown, string(conditions.ReasonPending), message)
}

// setUEFIPasswordFailed reports a failure, and records a Warning Event when it is new.
func (r *DPUDeviceReconciler) setUEFIPasswordFailed(dpuDevice *provisioningv1.DPUDevice, reason, message string) {
	if setUEFIPasswordCondition(dpuDevice, metav1.ConditionFalse, reason, message) {
		r.emitEvent(dpuDevice, corev1.EventTypeWarning, reason, message)
	}
}

// setUEFIPasswordCondition sets the UEFIPasswordReady condition, and reports whether it changed. It
// does not use conditions.AddTrue, which always writes the reason Success.
func setUEFIPasswordCondition(dpuDevice *provisioningv1.DPUDevice, status metav1.ConditionStatus, reason, message string) bool {
	conditionsList := dpuDevice.GetConditions()
	changed := meta.SetStatusCondition(&conditionsList, metav1.Condition{
		Type:               string(provisioningv1.ConditionDpuDeviceUEFIPasswordReady),
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: dpuDevice.GetGeneration(),
	})
	dpuDevice.SetConditions(conditionsList)
	return changed
}
