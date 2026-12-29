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

package state

import (
	"context"
	"fmt"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/events"
	"github.com/nvidia/doca-platform/pkg/conditions"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type bfbNodeLocalDownloadingState struct {
	bfb             *provisioningv1.BFB
	recorder        record.EventRecorder
	servingReplicas []corev1.Pod
}

func (st *bfbNodeLocalDownloadingState) Handle(ctx context.Context, _ client.Client) error {
	if isDeleting(st.bfb) {
		st.bfb.Status.Phase = provisioningv1.BFBDeleting
		conditions.AddFalse(st.bfb, provisioningv1.BFBCondDownloaded,
			conditions.ReasonAwaitingDeletion, "BFB is being deleted")
		return nil
	}

	summary := summarizeReplicaFiles(ctx, st.bfb, st.servingReplicas)
	if summary.allReady() {
		return st.markDownloadReady(ctx, summary)
	}

	if bfbRetryRequested(st.bfb) {
		st.handleRetryRequest(ctx, summary)
		return nil
	}

	if summary.completedWithFailures() {
		st.markDownloadFailed(ctx, summary)
		return nil
	}

	st.markDownloadPending(ctx, summary)
	return nil
}

func (st *bfbNodeLocalDownloadingState) markDownloadReady(
	ctx context.Context,
	summary replicaFileSummary,
) error {
	if err := setVersionsFromReplicas(st.bfb, st.servingReplicas); err != nil {
		return err
	}
	// Downloaded is set True by the Ready handler on the next reconcile. The conditions are
	// stored before the phase and the versions, so setting it here would store Ready True
	// on a BFB that is still in the Downloading phase and has no versions.
	st.bfb.Status.Phase = provisioningv1.BFBReady
	msg := fmt.Sprintf("BFB is available on all %d serving registry replicas", summary.serving)
	st.recorder.Event(st.bfb, corev1.EventTypeNormal, events.EventSuccessfulDownloadBFBReason, msg)
	log.FromContext(ctx).Info("BFB download completed on serving registry replicas",
		"servingReplicas", summary.serving)
	return nil
}

func (st *bfbNodeLocalDownloadingState) handleRetryRequest(
	ctx context.Context,
	summary replicaFileSummary,
) {
	if summary.allServingReplicasReported() && summary.hasNonRecoverableFailure() {
		st.markDownloadFailed(ctx, summary)
		return
	}

	// Keep the retry request open until every failed replica explicitly acknowledges it.
	// This prevents old failure reports from immediately returning the BFB to Error.
	if summary.allFailedReplicasAcknowledgedRetry() {
		conditions.AddFalse(st.bfb, provisioningv1.BFBCondDownloaded,
			conditions.ReasonRetrying,
			"Registry replicas acknowledged the retry; waiting for the new download attempt")
	}
	log.FromContext(ctx).V(1).Info("Waiting for registry replicas to acknowledge BFB retry",
		"servingReplicas", summary.serving,
		"failedReplicas", summary.failed,
		"acknowledgedReplicas", summary.retryAcknowledged)
}

func (st *bfbNodeLocalDownloadingState) markDownloadFailed(
	ctx context.Context,
	summary replicaFileSummary,
) {
	reason := conditions.ReasonFailure
	if summary.allFailuresRecoverable {
		reason = conditions.ReasonError
		// LastTransitionTime changes only when the Condition status changes. Recreate a
		// previous False/Pending condition so the retry window starts at the first actual
		// recoverable failure, rather than including time spent waiting for replicas.
		downloaded := conditions.Get(st.bfb, provisioningv1.BFBCondDownloaded)
		if downloaded != nil &&
			downloaded.Reason != string(conditions.ReasonError) &&
			downloaded.Reason != string(conditions.ReasonRetrying) {
			current := st.bfb.GetConditions()
			meta.RemoveStatusCondition(&current, string(provisioningv1.BFBCondDownloaded))
			st.bfb.SetConditions(current)
		}
	}
	msg := fmt.Sprintf("%d of %d serving registry replicas failed to download the BFB",
		summary.failed, summary.serving)
	if summary.failureMessage != "" {
		msg += ": " + summary.failureMessage
	}
	st.bfb.Status.Phase = provisioningv1.BFBError
	conditions.AddFalse(st.bfb, provisioningv1.BFBCondDownloaded,
		reason, conditions.ConditionMessage(msg))
	st.recorder.Event(st.bfb, corev1.EventTypeWarning, events.EventFailedDownloadBFBReason, msg)
	log.FromContext(ctx).Info("BFB download failed on serving registry replicas",
		"servingReplicas", summary.serving,
		"failedReplicas", summary.failed,
		"recoverable", summary.allFailuresRecoverable)
}

func (st *bfbNodeLocalDownloadingState) markDownloadPending(
	ctx context.Context,
	summary replicaFileSummary,
) {
	msg := fmt.Sprintf("Waiting for BFB on serving registry replicas: %d ready, %d failed, %d total",
		summary.ready, summary.failed, summary.serving)
	// Record ordinary waiting when Downloaded is first created, but preserve an existing
	// recoverable Error so its LastTransitionTime remains the start of the retry window.
	downloaded := conditions.Get(st.bfb, provisioningv1.BFBCondDownloaded)
	if downloaded == nil ||
		(downloaded.Reason != string(conditions.ReasonError) &&
			downloaded.Reason != string(conditions.ReasonRetrying)) {
		conditions.AddFalse(st.bfb, provisioningv1.BFBCondDownloaded,
			conditions.ReasonPending, conditions.ConditionMessage(msg))
	}
	log.FromContext(ctx).V(1).Info("Waiting for BFB on serving registry replicas",
		"servingReplicas", summary.serving,
		"readyReplicas", summary.ready,
		"failedReplicas", summary.failed)
}

type bfbNodeLocalReadyState struct {
	bfb             *provisioningv1.BFB
	recorder        record.EventRecorder
	servingReplicas []corev1.Pod
}

func (st *bfbNodeLocalReadyState) Handle(ctx context.Context, _ client.Client) error {
	if isDeleting(st.bfb) {
		st.bfb.Status.Phase = provisioningv1.BFBDeleting
		conditions.AddFalse(st.bfb, provisioningv1.BFBCondDownloaded,
			conditions.ReasonAwaitingDeletion, "BFB is being deleted")
		return nil
	}

	summary := summarizeReplicaFiles(ctx, st.bfb, st.servingReplicas)
	if summary.allReady() {
		// Re-asserting Initialized heals a conditions patch that failed in an earlier reconcile.
		// Ready itself is computed by the controller's summary.
		conditions.AddTrue(st.bfb, provisioningv1.BFBCondInitialized)
		conditions.AddTrue(st.bfb, provisioningv1.BFBCondDownloaded)
		return nil
	}

	st.bfb.Status.Phase = provisioningv1.BFBDownloading
	msg := fmt.Sprintf("BFB is no longer available on every serving registry replica: %d ready, %d total",
		summary.ready, summary.serving)
	conditions.AddFalse(st.bfb, provisioningv1.BFBCondDownloaded,
		conditions.ReasonError, conditions.ConditionMessage(msg))
	st.recorder.Event(st.bfb, corev1.EventTypeWarning, events.EventBFBFileNotFoundReason, msg)
	log.FromContext(ctx).Info("BFB returned to Downloading because serving replicas are missing the file",
		"servingReplicas", summary.serving,
		"readyReplicas", summary.ready)
	return nil
}

type bfbNodeLocalDeletingState struct {
	bfb             *provisioningv1.BFB
	servingReplicas []corev1.Pod
}

func (st *bfbNodeLocalDeletingState) Handle(ctx context.Context, kubeClient client.Client) error {
	conditions.AddFalse(st.bfb, provisioningv1.BFBCondDownloaded,
		conditions.ReasonAwaitingDeletion, "BFB is being deleted")

	if err := ensureBFBHasNoReferences(ctx, kubeClient, st.bfb); err != nil {
		return err
	}

	deleted := conditions.Get(st.bfb, provisioningv1.BFBCondDeleted)
	if deleted == nil || deleted.Reason != string(provisioningv1.BFBReasonReleasingFiles) {
		conditions.AddFalse(st.bfb, provisioningv1.BFBCondDeleted,
			provisioningv1.BFBReasonReleasingFiles,
			"Waiting for serving registry replicas to release the BFB file")
		log.FromContext(ctx).Info("Signaled registry replicas to release BFB files",
			"servingReplicas", len(st.servingReplicas))
		return nil
	}

	annotationKey := bfbregistry.AnnotationKey(st.bfb.UID)
	for i := range st.servingReplicas {
		if _, exists := st.servingReplicas[i].Annotations[annotationKey]; exists {
			log.FromContext(ctx).V(1).Info("Waiting for registry replica to release BFB file",
				"registryPod", st.servingReplicas[i].Name)
			return nil
		}
	}

	conditions.AddTrue(st.bfb, provisioningv1.BFBCondDeleted)
	controllerutil.RemoveFinalizer(st.bfb, provisioningv1.BFBFinalizer)
	log.FromContext(ctx).Info("All serving registry replicas released the BFB file")
	return nil
}

func bfbRetryRequested(bfb *provisioningv1.BFB) bool {
	downloaded := conditions.Get(bfb, provisioningv1.BFBCondDownloaded)
	return downloaded != nil &&
		downloaded.Reason == string(conditions.ReasonRetryRequested)
}

type replicaFileSummary struct {
	serving                int
	ready                  int
	failed                 int
	retryAcknowledged      int
	allFailuresRecoverable bool
	failureMessage         string
}

func (s replicaFileSummary) allReady() bool {
	return s.serving > 0 && s.ready == s.serving
}

// completedWithFailures reports that every serving replica has either completed
// the download or failed, and at least one replica failed.
func (s replicaFileSummary) completedWithFailures() bool {
	return s.serving > 0 && s.failed > 0 && s.ready+s.failed == s.serving
}

func (s replicaFileSummary) hasNonRecoverableFailure() bool {
	return s.failed > 0 && !s.allFailuresRecoverable
}

func (s replicaFileSummary) allServingReplicasReported() bool {
	return s.serving > 0 && s.ready+s.failed+s.retryAcknowledged == s.serving
}

func (s replicaFileSummary) allFailedReplicasAcknowledgedRetry() bool {
	return s.retryAcknowledged > 0 && s.ready+s.retryAcknowledged == s.serving
}

func summarizeReplicaFiles(
	ctx context.Context,
	bfb *provisioningv1.BFB,
	replicas []corev1.Pod,
) replicaFileSummary {
	summary := replicaFileSummary{
		serving:                len(replicas),
		allFailuresRecoverable: true,
	}
	for i := range replicas {
		pod := &replicas[i]
		annotation, err := bfbregistry.GetBFBAnnotation(pod, bfb.UID)
		if err != nil {
			log.FromContext(ctx).Error(err, "Ignoring invalid BFB annotation",
				"registryPod", pod.Name,
				"bfb", client.ObjectKeyFromObject(bfb))
			continue
		}
		if annotation == nil || annotation.FileName != bfb.Status.FileName {
			continue
		}
		switch annotation.State {
		case bfbregistry.FileStateReady:
			summary.ready++
		case bfbregistry.FileStateFailed:
			summary.failed++
			summary.allFailuresRecoverable = summary.allFailuresRecoverable && annotation.Recoverable
			if summary.failureMessage == "" && annotation.Message != "" {
				summary.failureMessage = fmt.Sprintf("%s: %s", pod.Name, annotation.Message)
			}
		case bfbregistry.FileStateRetryAcknowledged:
			summary.retryAcknowledged++
		}
	}
	return summary
}

func setVersionsFromReplicas(bfb *provisioningv1.BFB, replicas []corev1.Pod) error {
	if bfb.Spec.Versions != nil {
		bfb.Status.Versions = *bfb.Spec.Versions
		return nil
	}
	annotation := bfbregistry.LowestNamedBFBAnnotation(
		replicas, bfb.UID, bfb.Status.FileName)
	if annotation == nil || annotation.Versions == nil {
		return fmt.Errorf("serving registry replicas have no versions for BFB %s/%s",
			bfb.Namespace, bfb.Name)
	}
	bfb.Status.Versions = *annotation.Versions
	return nil
}
