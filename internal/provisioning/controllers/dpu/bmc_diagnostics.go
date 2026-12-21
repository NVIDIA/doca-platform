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
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	rfclient "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	dpfutils "github.com/nvidia/doca-platform/internal/utils"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// BMC diagnostics collection (FR5220717). A zero-trust DPU gets a Job that runs `dpfctl dump bmc`
// against its BMC, for one of two reasons: the DPU entered the Error phase, or a user set the
// collect-bmc-diagnostics annotation. Both use one lifecycle, shown by the BMCDiagnostics condition:
//
//	Unknown/Waiting    the collection is accepted and its Job name is stored; the Job is not created yet
//	Unknown/Pending    the Job exists and has not finished
//	True/Succeeded     the Job's result; it stays until a new request
//	False/Failed
//
// Everything is stored on the DPU, so a DPU never has two collections at once and a collection never
// has two Jobs, across controller restarts and the Job's own deletion. Nothing in provisioning reads
// the condition, and no error here fails the DPU's reconcile.
const (
	bmcDiagnosticsLabel       = "provisioning.dpu.nvidia.com/bmc-diagnostics"
	bmcDiagnosticsSerialLabel = "provisioning.dpu.nvidia.com/dpu-serial"
	// bmcDiagnosticsDPUAnnotation names, on the Job, the DPU it collects for.
	bmcDiagnosticsDPUAnnotation = "provisioning.dpu.nvidia.com/dpu"

	// maxBMCDiagnosticsJobs bounds the collections that run at once. The dumps are small, so the
	// bound is on pods on the controller's node and on logins to BMCs, not on storage. It is counted
	// in the cache, so DPUs that take the last slots in the same moment can exceed it by a few.
	maxBMCDiagnosticsJobs = 50

	// The deadline allows a 10-minute wait for each of the two dumps and a BMC reboot in between.
	// The command is told to stop a minute earlier, so its result line is always printed.
	bmcDiagnosticsDeadline = 25 * time.Minute
	bmcDiagnosticsStopAt   = bmcDiagnosticsDeadline - time.Minute
	// bmcDiagnosticsTTL keeps `kubectl logs` available for a day.
	bmcDiagnosticsTTL = 24 * time.Hour

	bmcDiagnosticsDir = bfbregistry.BMCDiagnosticsDir
	// A dedicated volume holds no OS images to protect; this is room for one collection.
	bmcDiagnosticsPVCMinFree = "200Mi"
	bmcDiagnosticsUID        = int64(65532)

	bmcDiagnosticsTriggerFailure = "failure"
	bmcDiagnosticsTriggerRequest = "request"

	bmcDiagnosticsReasonWaiting   = "Waiting"
	bmcDiagnosticsReasonPending   = "Pending"
	bmcDiagnosticsReasonSucceeded = "Succeeded"
	bmcDiagnosticsReasonFailed    = "Failed"
)

// bmcDiagnosticsWait is what a collection waits for before its Job can be created. It is returned
// as an error, so every check is a single return, but it is a state of the collection, not a failure.
type bmcDiagnosticsWait string

func (w bmcDiagnosticsWait) Error() string { return string(w) }

func bmcDiagnosticsWaitf(format string, args ...any) error {
	return bmcDiagnosticsWait(fmt.Sprintf(format, args...))
}

// reconcileBMCDiagnostics moves the collection of one DPU forward by at most one stored step. Each
// step is written before the next one is taken, and a write wakes the controller again.
func (r *DPUReconciler) reconcileBMCDiagnostics(ctx context.Context, dpu *provisioningv1.DPU) {
	if dpu.Status.DeploymentMode != provisioningv1.DeploymentModeZeroTrust {
		return
	}
	if err := r.stepBMCDiagnostics(ctx, dpu); err != nil {
		log.FromContext(ctx).Error(err, "BMC diagnostics collection")
	}
}

// stepBMCDiagnostics takes the step the condition calls for: accept a collection, create its Job,
// or record the Job's result.
func (r *DPUReconciler) stepBMCDiagnostics(ctx context.Context, dpu *provisioningv1.DPU) error {
	cond := apimeta.FindStatusCondition(dpu.Status.Conditions, provisioningv1.DPUCondBMCDiagnostics.String())
	if cond == nil || cond.Status != metav1.ConditionUnknown {
		return r.acceptBMCDiagnostics(ctx, dpu)
	}
	// A request made now is answered by the collection that is stored.
	if err := r.removeBMCDiagnosticsRequest(ctx, dpu); err != nil {
		return err
	}
	if dpu.Status.BMCDiagnostics == nil || dpu.Status.BMCDiagnostics.Job == "" {
		return r.patchBMCDiagnostics(ctx, dpu, metav1.ConditionFalse, bmcDiagnosticsReasonFailed, "The collection has no Job name", nil)
	}
	if cond.Reason == bmcDiagnosticsReasonWaiting {
		return r.startBMCDiagnosticsJob(ctx, dpu)
	}
	return r.recordBMCDiagnosticsResult(ctx, dpu)
}

// acceptBMCDiagnostics stores a new collection, with the name of its Job, when one was requested
// or a recorded failure has none yet.
func (r *DPUReconciler) acceptBMCDiagnostics(ctx context.Context, dpu *provisioningv1.DPU) error {
	_, requested := dpu.Annotations[provisioningv1.AnnotationCollectBMCDiagnostics]
	failed := dpu.Status.Phase == provisioningv1.DPUError
	// Only a failure that markBMCDiagnosticsFailure recorded: a DPU that was already in the Error
	// phase when this controller version started, or when the collection was enabled, has no record
	// and is collected from on request only.
	var failureCollected *bool
	if dpu.Status.BMCDiagnostics != nil {
		failureCollected = dpu.Status.BMCDiagnostics.FailureCollected
	}
	failureDue := failed && failureCollected != nil && !*failureCollected
	if !requested && !failureDue {
		return nil
	}
	state := &provisioningv1.BMCDiagnosticsStatus{
		Job:              fmt.Sprintf("bmc-diag-%s-%s", dpu.UID, utilrand.String(5)),
		Trigger:          bmcDiagnosticsTriggerRequest,
		FailureCollected: failureCollected,
	}
	// A collection that would have started without the request is a failure collection.
	if failureDue {
		state.Trigger = bmcDiagnosticsTriggerFailure
	}
	// A collection of a failed DPU holds the failure, whatever started it. A healthy DPU keeps no
	// record: only markBMCDiagnosticsFailure says that a failure waits for its collection.
	if failed {
		state.FailureCollected = ptr.To(true)
	}
	return r.patchBMCDiagnostics(ctx, dpu, metav1.ConditionUnknown, bmcDiagnosticsReasonWaiting, "The collection is accepted", state)
}

// removeBMCDiagnosticsRequest removes the request annotation. It is removed before the Job is
// created, so the collection cannot finish first and be requested a second time.
func (r *DPUReconciler) removeBMCDiagnosticsRequest(ctx context.Context, dpu *provisioningv1.DPU) error {
	if _, requested := dpu.Annotations[provisioningv1.AnnotationCollectBMCDiagnostics]; !requested {
		return nil
	}
	base := dpu.DeepCopy()
	delete(dpu.Annotations, provisioningv1.AnnotationCollectBMCDiagnostics)
	if err := r.ctrlCtx.Client.Patch(ctx, dpu, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("removing the %s annotation: %w", provisioningv1.AnnotationCollectBMCDiagnostics, err)
	}
	return nil
}

// startBMCDiagnosticsJob creates the Job of the stored collection, or stores what it waits for.
func (r *DPUReconciler) startBMCDiagnosticsJob(ctx context.Context, dpu *provisioningv1.DPU) error {
	job, err := r.bmcDiagnosticsJob(ctx, dpu)
	if err == nil {
		err = r.createBMCDiagnosticsJob(ctx, job)
	}
	var wait bmcDiagnosticsWait
	if errors.As(err, &wait) {
		return r.patchBMCDiagnostics(ctx, dpu, metav1.ConditionUnknown, bmcDiagnosticsReasonWaiting, "Waiting: "+string(wait), nil)
	}
	if err != nil {
		return err
	}
	return r.patchBMCDiagnostics(ctx, dpu, metav1.ConditionUnknown, bmcDiagnosticsReasonPending,
		fmt.Sprintf("Job %s is collecting", job.Name), nil)
}

// createBMCDiagnosticsJob creates the Job. A refusal is waited out, not failed on.
func (r *DPUReconciler) createBMCDiagnosticsJob(ctx context.Context, job *batchv1.Job) error {
	err := r.ctrlCtx.Client.Create(ctx, job)
	// "Already exists" is this collection's Job, created by a step that could not be stored.
	if err == nil || apierrors.IsAlreadyExists(err) {
		return nil
	}
	// The condition names the kind of refusal only. The text of the error can change with every
	// attempt, and each change would be a write that starts the next attempt.
	log.FromContext(ctx).Error(err, "Creating the BMC diagnostics Job", "job", job.Name)
	return bmcDiagnosticsWaitf("Kubernetes refused the Job (%s)", apierrors.ReasonForError(err))
}

// recordBMCDiagnosticsResult stores the result of the collection's Job once it has one.
func (r *DPUReconciler) recordBMCDiagnosticsResult(ctx context.Context, dpu *provisioningv1.DPU) error {
	jobName := dpu.Status.BMCDiagnostics.Job
	job := &batchv1.Job{}
	key := client.ObjectKey{Namespace: dpu.Namespace, Name: jobName}
	err := r.ctrlCtx.Client.Get(ctx, key, job)
	if apierrors.IsNotFound(err) {
		// The cache can be behind a Job that was just created; only the API server says it is gone.
		err = r.ctrlCtx.UncachedReader().Get(ctx, key, job)
	}
	if apierrors.IsNotFound(err) {
		return r.patchBMCDiagnostics(ctx, dpu, metav1.ConditionFalse, bmcDiagnosticsReasonFailed,
			fmt.Sprintf("Job %s no longer exists", jobName), nil)
	}
	if err != nil {
		return fmt.Errorf("getting Job %s: %w", jobName, err)
	}
	switch bmcDiagnosticsJobResult(job) {
	case batchv1.JobComplete:
		return r.patchBMCDiagnostics(ctx, dpu, metav1.ConditionTrue, bmcDiagnosticsReasonSucceeded,
			fmt.Sprintf("Job %s collected the BMC diagnostics", jobName), nil)
	case batchv1.JobFailed:
		return r.patchBMCDiagnostics(ctx, dpu, metav1.ConditionFalse, bmcDiagnosticsReasonFailed,
			fmt.Sprintf("Job %s failed; what it collected is in its logs", jobName), nil)
	}
	return nil
}

// bmcDiagnosticsJobResult returns JobComplete or JobFailed for a finished Job, and "" for a running one.
func bmcDiagnosticsJobResult(job *batchv1.Job) batchv1.JobConditionType {
	for _, c := range job.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue {
			return c.Type
		}
	}
	return ""
}

// patchBMCDiagnostics stores one step: the condition and, when given, the collection's state. The
// write carries an optimistic lock, so a step taken on a stale read is refused instead of starting
// a second collection.
func (r *DPUReconciler) patchBMCDiagnostics(ctx context.Context, dpu *provisioningv1.DPU, status metav1.ConditionStatus,
	reason, message string, state *provisioningv1.BMCDiagnosticsStatus) error {
	base := dpu.DeepCopy()
	if state != nil {
		dpu.Status.BMCDiagnostics = state
	}
	changed := apimeta.SetStatusCondition(&dpu.Status.Conditions, metav1.Condition{
		Type:    provisioningv1.DPUCondBMCDiagnostics.String(),
		Status:  status,
		Reason:  reason,
		Message: message,
	})
	// Nothing to write for a collection that still waits. It is tried again when a collection Job
	// changes and on the cache resync (--sync-period), which sends an update event for every DPU.
	if !changed && state == nil {
		return nil
	}
	if err := r.ctrlCtx.Client.Status().Patch(ctx, dpu,
		client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}),
		client.FieldOwner(DPUControllerName),
	); err != nil {
		dpu.Status = base.Status
		return fmt.Errorf("storing the BMC diagnostics state %s: %w", reason, err)
	}
	return nil
}

// bmcDiagnosticsConfig returns the provisioning controller's configuration, or nil when there is none.
func (r *DPUReconciler) bmcDiagnosticsConfig(ctx context.Context) (*operatorv1.ProvisioningControllerConfiguration, error) {
	config, err := dpfutils.GetDPFOperatorConfig(ctx, r.ctrlCtx.Client)
	if errors.Is(err, dpfutils.ErrDPFOperatorConfigNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return config.Spec.ProvisioningController, nil
}

// markBMCDiagnosticsFailure records, in the status a reconcile is about to write, that the DPU
// enters the Error phase and its failure has no collection yet. It is recorded with the phase
// change itself, so only failures that happen under this controller, while the collection is
// enabled, start one.
func markBMCDiagnosticsFailure(dpu *provisioningv1.DPU, next *provisioningv1.DPUStatus, config *operatorv1.DPFOperatorConfig) {
	entersError := next.Phase == provisioningv1.DPUError && dpu.Status.Phase != provisioningv1.DPUError
	if !entersError || next.DeploymentMode != provisioningv1.DeploymentModeZeroTrust {
		return
	}
	// A DPU fails once: a failure that is already recorded keeps what is recorded.
	if next.BMCDiagnostics != nil && next.BMCDiagnostics.FailureCollected != nil {
		return
	}
	if config != nil && config.Spec.ProvisioningController != nil && ptr.Deref(config.Spec.ProvisioningController.DisableBMCDiagnosticsOnFailure, false) {
		return
	}
	// The state of an earlier requested collection is kept. It is copied, because the status the
	// DPU still holds must not change under the reconcile that compares the two.
	state := &provisioningv1.BMCDiagnosticsStatus{}
	if next.BMCDiagnostics != nil {
		state = next.BMCDiagnostics.DeepCopy()
	}
	state.FailureCollected = ptr.To(false)
	next.BMCDiagnostics = state
}

// runningBMCDiagnosticsJobs returns the collection Jobs that have not finished, without the one named.
func runningBMCDiagnosticsJobs(jobs []batchv1.Job, except string) []batchv1.Job {
	return slices.DeleteFunc(jobs, func(job batchv1.Job) bool { return job.Name == except || bmcDiagnosticsJobResult(&job) != "" })
}

// bmcDiagnosticsBusy returns what the DPU's stored collection waits for among the running
// collections: a free slot, or the collection that runs against the same BMC.
func (r *DPUReconciler) bmcDiagnosticsBusy(ctx context.Context, dpu *provisioningv1.DPU, serial string) error {
	jobs := &batchv1.JobList{}
	if err := r.ctrlCtx.Client.List(ctx, jobs, client.InNamespace(dpu.Namespace), client.MatchingLabels{bmcDiagnosticsLabel: "true"}); err != nil {
		return err
	}
	// This collection's own Job, created by a step that could not be stored, is not in its way.
	others := runningBMCDiagnosticsJobs(jobs.Items, dpu.Status.BMCDiagnostics.Job)
	if len(others) >= maxBMCDiagnosticsJobs {
		// The same text whatever the count: a text that changes is a write for every waiting DPU.
		return bmcDiagnosticsWaitf("the limit of %d running collections is reached", maxBMCDiagnosticsJobs)
	}
	// A Job outlives the DPU it was started for, so a new DPU of the same device can find one. One
	// BMC is never collected from twice at once.
	for i := range others {
		if others[i].Labels[bmcDiagnosticsSerialLabel] == serial {
			return bmcDiagnosticsWaitf("Job %s is still collecting from the same BMC", others[i].Name)
		}
	}
	return nil
}

// bmcDiagnosticsSerial returns the device's serial number as it is used in a label and in a
// directory name. The API does not validate the serial, so one that does not fit is replaced.
func bmcDiagnosticsSerial(device *provisioningv1.DPUDevice) string {
	serial := device.ResolvedSerialNumber()
	if serial == "" || len(validation.IsValidLabelValue(serial)) > 0 {
		return string(device.UID)
	}
	return serial
}

// bmcDiagnosticsSecret returns the name of the Secret with the BMC password: the one the BMC last
// accepted, which during a rotation is not the configured one yet. A BMC that never accepted a
// login has none recorded, and then the configured one is all there is.
func (r *DPUReconciler) bmcDiagnosticsSecret(ctx context.Context, device *provisioningv1.DPUDevice) (string, error) {
	name := rfclient.BMCPasswordSecret
	for _, candidate := range []*string{device.Status.BMCCredentialSecretName, device.Spec.BMCCredentialSecretName} {
		if ptr.Deref(candidate, "") != "" {
			name = *candidate
			break
		}
	}
	secret := &corev1.Secret{}
	if err := r.ctrlCtx.Client.Get(ctx, client.ObjectKey{Namespace: device.Namespace, Name: name}, secret); err != nil && !apierrors.IsNotFound(err) {
		return "", err
	}
	if len(secret.Data[rfclient.BMCSharedPasswordKey]) == 0 {
		return "", bmcDiagnosticsWaitf("the BMC credentials in Secret %s are not ready", name)
	}
	return name, nil
}

// bmcDiagnosticsCABundle returns the name of the ConfigMap with the CA bundle that the controller's
// own BMC connections trust.
func (r *DPUReconciler) bmcDiagnosticsCABundle(ctx context.Context, namespace string) (string, error) {
	name := rfclient.CATrustBundleConfigMapName()
	bundle := &corev1.ConfigMap{}
	if err := r.ctrlCtx.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, bundle); err != nil && !apierrors.IsNotFound(err) {
		return "", err
	}
	if bundle.Data[rfclient.CATrustBundleKey] == "" {
		return "", bmcDiagnosticsWaitf("the CA certificate in ConfigMap %s is not ready", name)
	}
	return name, nil
}

// bmcDiagnosticsControllerPod returns the controller's own pod. The Job runs its image on its
// node, which holds the BFB volume.
func (r *DPUReconciler) bmcDiagnosticsControllerPod(ctx context.Context, fallbackNamespace string) (*corev1.Pod, error) {
	namespace := os.Getenv("POD_NAMESPACE")
	if namespace == "" {
		namespace = fallbackNamespace
	}
	pod := &corev1.Pod{}
	if err := r.ctrlCtx.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: os.Getenv("POD_NAME")}, pod); apierrors.IsNotFound(err) {
		return nil, bmcDiagnosticsWaitf("the controller's own pod is not known")
	} else if err != nil {
		return nil, err
	}
	return pod, nil
}

// bmcDiagnosticsImage returns the image of the controller's manager container.
func bmcDiagnosticsImage(controller *corev1.Pod) string {
	for _, container := range controller.Spec.Containers {
		if container.Name == "manager" {
			return container.Image
		}
	}
	return controller.Spec.Containers[0].Image
}

// bmcDiagnosticsArchive is where a collection stores its archive.
type bmcDiagnosticsArchive struct {
	volume corev1.Volume
	mount  corev1.VolumeMount
	// args are the command arguments that go with the volume.
	args []string
}

// bmcDiagnosticsArchiveVolume returns the dedicated claim when one is configured, and the
// diagnostics directory of the BFB volume otherwise.
func (r *DPUReconciler) bmcDiagnosticsArchiveVolume(ctx context.Context, namespace string) (*bmcDiagnosticsArchive, error) {
	config, err := r.bmcDiagnosticsConfig(ctx)
	if err != nil {
		return nil, err
	}
	archive := &bmcDiagnosticsArchive{
		volume: corev1.Volume{Name: "archive"},
		mount:  corev1.VolumeMount{Name: "archive", MountPath: "/" + bmcDiagnosticsDir},
	}
	if config == nil || ptr.Deref(config.BMCDiagnosticsPVCName, "") == "" {
		// Only the diagnostics directory of the BFB volume, so the Job cannot touch the OS images.
		// The controller creates it: Kubernetes would create it as root, and the Job could not write.
		bfbregistry.EnsureBMCDiagnosticsDir(ctx)
		archive.mount.SubPath = bmcDiagnosticsDir
		archive.volume.HostPath = &corev1.HostPathVolumeSource{Path: bfbregistry.BFBHostPath, Type: ptr.To(corev1.HostPathDirectory)}
		if r.ctrlCtx.Options.BFBPVC != "" {
			archive.volume.VolumeSource = corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: r.ctrlCtx.Options.BFBPVC},
			}
		}
		return archive, nil
	}

	pvcName := *config.BMCDiagnosticsPVCName
	pvc := &corev1.PersistentVolumeClaim{}
	// Read from the API server: a cached read would watch every claim in the cluster for this one.
	// A pod mounts claims of its own namespace only, so that is where the claim is read.
	if err := r.ctrlCtx.UncachedReader().Get(ctx, client.ObjectKey{Namespace: namespace, Name: pvcName}, pvc); err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	// The pod is bound to its node directly, which skips the scheduler, and it is the scheduler
	// that binds a WaitForFirstConsumer claim. So the claim has to be bound already.
	if pvc.Status.Phase != corev1.ClaimBound {
		return nil, bmcDiagnosticsWaitf("PersistentVolumeClaim %s does not exist or is not bound", pvcName)
	}
	archive.volume.PersistentVolumeClaim = &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvcName}
	archive.args = []string{"--archive-min-free", bmcDiagnosticsPVCMinFree}
	return archive, nil
}

// bmcDiagnosticsCommand returns the `dpfctl dump bmc` command of the DPU's stored collection.
func bmcDiagnosticsCommand(dpu *provisioningv1.DPU, device *provisioningv1.DPUDevice, serial string, archive *bmcDiagnosticsArchive) []string {
	command := []string{
		"/dpfctl", "dump", "bmc",
		"--bmc-address", strings.TrimPrefix(device.BMCAddress(), "https://"),
		"--password-file", "/bmc-credential/" + rfclient.BMCSharedPasswordKey,
		"--ca-cert-file", "/bmc-ca/" + rfclient.CATrustBundleKey,
		"--archive-dir", archive.mount.MountPath,
		"--serial", serial,
		"--dpu-uid", string(dpu.UID),
		"--print-logs",
		"--stop-at", time.Now().Add(bmcDiagnosticsStopAt).UTC().Format(time.RFC3339),
	}
	command = append(command, archive.args...)
	command = append(command,
		"--header", "trigger="+dpu.Status.BMCDiagnostics.Trigger,
		"--header", "dpu="+dpu.Name,
		"--header", "dpudevice="+device.Name)
	if failed := newestFailedCondition(dpu); failed != nil {
		command = append(command,
			"--header", "failed_condition="+failed.Type,
			"--header", "failed_reason="+failed.Reason,
			"--header", "failed_at="+failed.LastTransitionTime.UTC().Format(time.RFC3339))
	}
	return command
}

// bmcDiagnosticsJob builds the Job of the DPU's stored collection, or returns what the collection
// waits for. Everything the pod mounts is checked first: a pod that cannot start is not a failure
// to Kubernetes, so the Job would sit until its deadline.
func (r *DPUReconciler) bmcDiagnosticsJob(ctx context.Context, dpu *provisioningv1.DPU) (*batchv1.Job, error) {
	device := &provisioningv1.DPUDevice{}
	if err := r.ctrlCtx.Client.Get(ctx, client.ObjectKey{Namespace: dpu.Namespace, Name: dpu.Spec.DPUDeviceName}, device); apierrors.IsNotFound(err) {
		return nil, bmcDiagnosticsWaitf("DPUDevice %s does not exist", dpu.Spec.DPUDeviceName)
	} else if err != nil {
		return nil, err
	}
	serial := bmcDiagnosticsSerial(device)
	// First, and on cached reads only: every waiting DPU comes here whenever a slot frees, and
	// most of them find that there is still none.
	if err := r.bmcDiagnosticsBusy(ctx, dpu, serial); err != nil {
		return nil, err
	}
	if device.BMCAddress() == "" {
		return nil, bmcDiagnosticsWaitf("DPUDevice %s has no BMC address yet", device.Name)
	}
	secretName, err := r.bmcDiagnosticsSecret(ctx, device)
	if err != nil {
		return nil, err
	}
	bundleName, err := r.bmcDiagnosticsCABundle(ctx, dpu.Namespace)
	if err != nil {
		return nil, err
	}
	controller, err := r.bmcDiagnosticsControllerPod(ctx, dpu.Namespace)
	if err != nil {
		return nil, err
	}
	archive, err := r.bmcDiagnosticsArchiveVolume(ctx, dpu.Namespace)
	if err != nil {
		return nil, err
	}

	labels := map[string]string{bmcDiagnosticsLabel: "true", bmcDiagnosticsSerialLabel: serial}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:        dpu.Status.BMCDiagnostics.Job,
			Namespace:   dpu.Namespace,
			Labels:      labels,
			Annotations: map[string]string{bmcDiagnosticsDPUAnnotation: dpu.Name},
			// The device, not the DPU: deleting the failed DPU must not kill the collection.
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: provisioningv1.GroupVersion.String(),
				Kind:       provisioningv1.DPUDeviceKind,
				Name:       device.Name,
				UID:        device.UID,
			}},
		},
		Spec: batchv1.JobSpec{
			// A failed collection is not run again: that would add dump entries and logins on a BMC
			// that may be unhealthy. A pod that Kubernetes removed says nothing about the BMC and is
			// replaced.
			BackoffLimit: ptr.To(int32(0)),
			PodFailurePolicy: &batchv1.PodFailurePolicy{Rules: []batchv1.PodFailurePolicyRule{{
				Action:          batchv1.PodFailurePolicyActionIgnore,
				OnPodConditions: []batchv1.PodFailurePolicyOnPodConditionsPattern{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue}},
			}}},
			ActiveDeadlineSeconds:   ptr.To(int64(bmcDiagnosticsDeadline.Seconds())),
			TTLSecondsAfterFinished: ptr.To(int32(bmcDiagnosticsTTL.Seconds())),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					NodeName:                     controller.Spec.NodeName,
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: ptr.To(false),
					ImagePullSecrets:             controller.Spec.ImagePullSecrets,
					Tolerations:                  controller.Spec.Tolerations,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsUser:    ptr.To(bmcDiagnosticsUID),
						RunAsGroup:   ptr.To(bmcDiagnosticsUID),
						FSGroup:      ptr.To(bmcDiagnosticsUID),
						RunAsNonRoot: ptr.To(true),
					},
					Containers: []corev1.Container{{
						Name:    "bmc-diagnostics",
						Image:   bmcDiagnosticsImage(controller),
						Command: bmcDiagnosticsCommand(dpu, device, serial, archive),
						SecurityContext: &corev1.SecurityContext{
							Privileged:               ptr.To(false),
							AllowPrivilegeEscalation: ptr.To(false),
							Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
						VolumeMounts: []corev1.VolumeMount{
							archive.mount,
							{Name: "bmc-credential", MountPath: "/bmc-credential", ReadOnly: true},
							{Name: "bmc-ca", MountPath: "/bmc-ca", ReadOnly: true},
						},
					}},
					Volumes: []corev1.Volume{
						archive.volume,
						{Name: "bmc-credential", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
							SecretName: secretName,
							Items:      []corev1.KeyToPath{{Key: rfclient.BMCSharedPasswordKey, Path: rfclient.BMCSharedPasswordKey}},
						}}},
						{Name: "bmc-ca", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{Name: bundleName},
							Items:                []corev1.KeyToPath{{Key: rfclient.CATrustBundleKey, Path: rfclient.CATrustBundleKey}},
						}}},
					},
				},
			},
		},
	}, nil
}

// newestFailedCondition returns what the DPU last failed on, for the header of the collection: the
// DPU does not store the phase it failed in. Ready only sums up the others and Provisioned mirrors
// the phase. A DPU that has not failed has none: a step in progress also has a False condition.
// A failed DPU that is being deleted has left the Error phase, so the record of the collection
// counts too.
func newestFailedCondition(dpu *provisioningv1.DPU) *metav1.Condition {
	collectsFailure := dpu.Status.BMCDiagnostics != nil && ptr.Deref(dpu.Status.BMCDiagnostics.FailureCollected, false)
	if dpu.Status.Phase != provisioningv1.DPUError && !collectsFailure {
		return nil
	}
	var newest *metav1.Condition
	for i := range dpu.Status.Conditions {
		c := &dpu.Status.Conditions[i]
		failed := c.Status == metav1.ConditionFalse &&
			c.Type != provisioningv1.DPUCondBMCDiagnostics.String() && c.Type != provisioningv1.DPUCondReady.String() &&
			c.Type != provisioningv1.DPUCondProvisioned.String()
		// An unrecoverable failure reported by the DPU agent is the Error condition being True.
		failed = failed || (c.Type == provisioningv1.DPUCondError.String() && c.Status == metav1.ConditionTrue)
		if failed && (newest == nil || c.LastTransitionTime.After(newest.LastTransitionTime.Time)) {
			newest = c
		}
	}
	return newest
}

// isBMCDiagnosticsJob reports whether the object is a collection Job, by its label.
func (r *DPUReconciler) isBMCDiagnosticsJob(obj client.Object) bool {
	return obj.GetLabels()[bmcDiagnosticsLabel] == "true"
}

// bmcDiagnosticsJobToDPUs wakes, on a change to a collection Job, the DPU the Job collects for, so
// its result is recorded, and, when a slot is free, every waiting DPU. All of them, because one
// that waits for something else than a slot must not keep the slot from the others; a woken DPU
// that still has to wait writes nothing.
func (r *DPUReconciler) bmcDiagnosticsJobToDPUs(ctx context.Context, obj client.Object) []reconcile.Request {
	namespace := obj.GetNamespace()
	var requests []reconcile.Request
	if name := obj.GetAnnotations()[bmcDiagnosticsDPUAnnotation]; name != "" {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: name}})
	}
	jobs := &batchv1.JobList{}
	err := r.ctrlCtx.Client.List(ctx, jobs, client.InNamespace(namespace), client.MatchingLabels{bmcDiagnosticsLabel: "true"})
	if err != nil || len(runningBMCDiagnosticsJobs(jobs.Items, "")) >= maxBMCDiagnosticsJobs {
		return requests
	}
	dpus := &provisioningv1.DPUList{}
	if err := r.ctrlCtx.Client.List(ctx, dpus, client.InNamespace(namespace)); err != nil {
		return requests
	}
	for i := range dpus.Items {
		cond := apimeta.FindStatusCondition(dpus.Items[i].Status.Conditions, provisioningv1.DPUCondBMCDiagnostics.String())
		if cond != nil && cond.Status == metav1.ConditionUnknown && cond.Reason == bmcDiagnosticsReasonWaiting {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: namespace, Name: dpus.Items[i].Name}})
		}
	}
	return requests
}
