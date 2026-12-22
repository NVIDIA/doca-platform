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

package registryagent

import (
	"context"
	"errors"
	"fmt"
	"os"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	butil "github.com/nvidia/doca-platform/internal/provisioning/controllers/bfb/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/pkg/conditions"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// BFBReconciler watches BFB resources and reconciles each BFB into a local file
// and an annotation on this registry Pod. It does not update BFB status; the
// provisioning BFB controller owns that state. MaxConcurrentReconciles is one:
// only downloader goroutines run concurrently, and they write temporary files only.
type BFBReconciler struct {
	client.Client

	files          *FileStore
	inventory      *registryArtifactInventory
	podAnnotations *PodAnnotationStore
	tasks          *downloadTaskManager
	startup        *StartupState
	version        func(string) (*provisioningv1.BFBVersions, error)
}

// NewBFBReconciler creates a reconciler that maintains this registry replica's local BFB
// files and publishes their state through Pod annotations.
func NewBFBReconciler(
	kubeClient client.Client,
	files *FileStore,
	podAnnotations *PodAnnotationStore,
	startup *StartupState,
	downloader Downloader,
) *BFBReconciler {
	return &BFBReconciler{
		Client:         kubeClient,
		files:          files,
		inventory:      newRegistryArtifactInventory(files),
		podAnnotations: podAnnotations,
		tasks:          newDownloadTaskManager(files, downloader, "BFB"),
		startup:        startup,
		version:        butil.VersionFromBFBFile,
	}
}

// Reconcile makes the requested BFB available locally, reports download state, and removes
// local artifacts after the provisioning controller authorizes their release.
func (r *BFBReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if !r.startup.Complete() {
		return ctrl.Result{RequeueAfter: cutil.RequeueInterval}, nil
	}
	if err := r.podAnnotations.Refresh(ctx, false); err != nil {
		return ctrl.Result{}, err
	}

	bfb := &provisioningv1.BFB{}
	if err := r.Get(ctx, req.NamespacedName, bfb); err != nil {
		if apierrors.IsNotFound(err) {
			return r.reconcileNotFound(ctx, req.NamespacedName)
		}
		return ctrl.Result{}, fmt.Errorf("get BFB %s: %w", req.NamespacedName, err)
	}

	if !bfb.DeletionTimestamp.IsZero() {
		return r.reconcileDeleting(ctx, bfb)
	}
	if bfb.Status.FileName == "" {
		return periodicResult(), nil
	}

	if bfb.Status.Phase == provisioningv1.BFBError {
		return periodicResult(), nil
	}

	info, exists, err := r.files.stat(bfb.Status.FileName)
	if err != nil {
		return ctrl.Result{}, r.publishFailed(ctx, bfb, false, fmt.Sprintf("stat BFB file: %v", err))
	}
	if exists {
		return r.reconcileExisting(ctx, bfb, info.Size())
	}
	return r.reconcileMissing(ctx, bfb)
}

func (r *BFBReconciler) reconcileNotFound(
	ctx context.Context,
	key types.NamespacedName,
) (ctrl.Result, error) {
	// A deleted BFB may still have a download running before it has published an annotation.
	// Cancel it by resource key and wait for the worker to exit so it cannot write files after
	// the cleanup below. Requeue while cancellation is still in progress.
	stopped, err := r.tasks.cancelAndWaitForResource(key)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("cancel download of deleted BFB %s: %w", key, err)
	}
	if !stopped {
		return periodicResult(), nil
	}
	type reportToRelease struct {
		key        string
		annotation *bfbregistry.BFBAnnotation
	}
	reports := []reportToRelease{}
	for annotationKey, value := range r.podAnnotations.Annotations() {
		uid, ok := bfbregistry.UIDFromAnnotationKey(annotationKey)
		if !ok {
			continue
		}
		annotation, err := bfbregistry.DecodeBFBAnnotation(value)
		if err != nil || annotation.Namespace != key.Namespace || annotation.Name != key.Name {
			continue
		}

		stopped, err := r.tasks.cancelAndWait(uid)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("cancel download of deleted BFB %s: %w", key, err)
		}
		if !stopped {
			return periodicResult(), nil
		}
		if err := r.markReleasing(ctx, annotationKey, annotation); err != nil {
			return ctrl.Result{}, err
		}
		reports = append(reports, reportToRelease{key: annotationKey, annotation: annotation})
	}
	protectedPaths, err := liveBFBArtifactPaths(ctx, r.Client, r.files)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.inventory.releaseResourcePreserving(
		provisioningv1.BFBKind,
		key,
		protectedPaths,
	); err != nil {
		return ctrl.Result{}, fmt.Errorf("remove inventoried artifacts of deleted BFB %s: %w", key, err)
	}
	for _, report := range reports {
		if err := removeBFBArtifactsPreserving(
			r.files,
			report.annotation.FileName,
			protectedPaths,
		); err != nil {
			return ctrl.Result{}, fmt.Errorf("remove artifacts of deleted BFB %s: %w", key, err)
		}
		if err := r.podAnnotations.Delete(ctx, report.key); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *BFBReconciler) reconcileDeleting(
	ctx context.Context,
	bfb *provisioningv1.BFB,
) (ctrl.Result, error) {
	stopped, err := r.tasks.cancelAndWait(bfb.UID)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("cancel download of releasing BFB %s/%s: %w", bfb.Namespace, bfb.Name, err)
	}
	if !stopped {
		return periodicResult(), nil
	}
	deleted := conditions.Get(bfb, provisioningv1.BFBCondDeleted)
	if deleted == nil || deleted.Reason != string(provisioningv1.BFBReasonReleasingFiles) {
		return periodicResult(), nil
	}

	key := bfbregistry.AnnotationKey(bfb.UID)
	if value, exists := r.podAnnotations.Value(key); exists {
		annotation, err := bfbregistry.DecodeBFBAnnotation(value)
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.markReleasing(ctx, key, annotation); err != nil {
			return ctrl.Result{}, err
		}
	}
	protectedPaths, err := liveBFBArtifactPaths(ctx, r.Client, r.files)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.inventory.releaseUIDPreserving(bfb.UID, protectedPaths); err != nil {
		return ctrl.Result{}, fmt.Errorf("remove inventoried artifacts of releasing BFB %s/%s: %w",
			bfb.Namespace, bfb.Name, err)
	}
	if bfb.Status.FileName != "" {
		if err := removeBFBArtifactsPreserving(
			r.files,
			bfb.Status.FileName,
			protectedPaths,
		); err != nil {
			return ctrl.Result{}, fmt.Errorf("remove artifacts of releasing BFB %s/%s: %w", bfb.Namespace, bfb.Name, err)
		}
	}
	if _, exists := r.podAnnotations.Value(key); exists {
		if err := r.podAnnotations.Delete(ctx, key); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

func liveBFBArtifactPaths(
	ctx context.Context,
	reader client.Reader,
	files *FileStore,
) (map[string]struct{}, error) {
	list := &provisioningv1.BFBList{}
	if err := reader.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list live BFB artifact owners: %w", err)
	}
	liveOwners := make(map[types.UID]types.NamespacedName, len(list.Items))
	for i := range list.Items {
		bfb := &list.Items[i]
		if !bfb.DeletionTimestamp.IsZero() {
			continue
		}
		liveOwners[bfb.UID] = client.ObjectKeyFromObject(bfb)
	}
	records, err := newRegistryArtifactInventory(files).list()
	if err != nil {
		return nil, fmt.Errorf("list BFB artifact ownership records: %w", err)
	}
	paths := map[string]struct{}{}
	for _, record := range records {
		if record.Owner.Kind != provisioningv1.BFBKind {
			continue
		}
		key, live := liveOwners[record.Owner.UID]
		if !live ||
			key.Namespace != record.Owner.Namespace ||
			key.Name != record.Owner.Name {
			continue
		}
		for _, artifact := range record.Artifacts {
			paths[artifact.Path] = struct{}{}
		}
	}
	return paths, nil
}

func removeBFBArtifactsPreserving(
	files *FileStore,
	fileName string,
	protectedPaths map[string]struct{},
) error {
	path, err := files.finalPath(fileName)
	if err != nil {
		return err
	}
	if _, protected := protectedPaths[path]; protected {
		return nil
	}
	return files.removeArtifacts(fileName)
}

func (r *BFBReconciler) markReleasing(
	ctx context.Context,
	annotationKey string,
	annotation *bfbregistry.BFBAnnotation,
) error {
	if annotation.State == bfbregistry.FileStateReleasing {
		return nil
	}
	releasing := *annotation
	releasing.State = bfbregistry.FileStateReleasing
	releasing.Recoverable = false
	releasing.Message = ""
	value, err := releasing.Encode()
	if err != nil {
		return err
	}
	return r.podAnnotations.Set(ctx, annotationKey, value)
}

func (r *BFBReconciler) reconcileExisting(
	ctx context.Context,
	bfb *provisioningv1.BFB,
	size int64,
) (ctrl.Result, error) {
	stopped, err := r.tasks.cancelAndWait(bfb.UID)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("cancel redundant download of BFB %s/%s: %w", bfb.Namespace, bfb.Name, err)
	}
	if !stopped {
		return periodicResult(), nil
	}
	if err := r.recordFileOwnership(bfb); err != nil {
		return ctrl.Result{}, fmt.Errorf("record ownership of existing BFB file %q: %w",
			bfb.Status.FileName, err)
	}
	return r.reportExistingFile(ctx, bfb, size)
}

// reportExistingFile extracts the file metadata and publishes this replica's
// ready annotation. The caller has already established that the final file exists.
func (r *BFBReconciler) reportExistingFile(
	ctx context.Context,
	bfb *provisioningv1.BFB,
	size int64,
) (ctrl.Result, error) {
	versions := bfb.Spec.Versions
	if versions == nil {
		path, err := r.files.finalPath(bfb.Status.FileName)
		if err != nil {
			return ctrl.Result{}, err
		}
		versions, err = r.version(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return r.reconcileMissing(ctx, bfb)
			}
			return ctrl.Result{}, r.publishFailed(ctx, bfb, false, fmt.Sprintf("extract BFB versions: %v", err))
		}
	}
	annotation := &bfbregistry.BFBAnnotation{
		Namespace: bfb.Namespace,
		Name:      bfb.Name,
		FileName:  bfb.Status.FileName,
		Size:      size,
		State:     bfbregistry.FileStateReady,
		Versions:  versions,
	}
	if err := r.publish(ctx, bfb.UID, annotation); err != nil {
		return ctrl.Result{}, err
	}
	return periodicResult(), nil
}

func (r *BFBReconciler) reconcileMissing(
	ctx context.Context,
	bfb *provisioningv1.BFB,
) (ctrl.Result, error) {
	annotationKey := bfbregistry.AnnotationKey(bfb.UID)
	task := r.tasks.get(bfb.UID)
	if value, exists := r.podAnnotations.Value(annotationKey); exists {
		return r.reconcileAnnotationWithoutFile(ctx, bfb, annotationKey, value, task)
	}

	if task == nil {
		r.startDownloadIfAllowed(ctx, bfb)
		return periodicResult(), nil
	}

	return r.reconcileDownloadTask(ctx, bfb, task)
}

func (r *BFBReconciler) reconcileAnnotationWithoutFile(
	ctx context.Context,
	bfb *provisioningv1.BFB,
	annotationKey, value string,
	task *downloadTask,
) (ctrl.Result, error) {
	annotation, err := bfbregistry.DecodeBFBAnnotation(value)
	if err == nil && task != nil && task.exhausted {
		switch annotation.State {
		case bfbregistry.FileStateFailed:
			// A new replica may fail while downloading an already Ready BFB to local storage.
			// It retries by itself. A normal BFB retry waits for the controller's request.
			if bfb.Status.Phase == provisioningv1.BFBReady {
				if r.tasks.restartAfterFailure(ctx, bfb.UID) {
					if err := r.podAnnotations.Delete(ctx, annotationKey); err != nil {
						return ctrl.Result{}, err
					}
				}
				return periodicResult(), nil
			}
			if annotation.Recoverable && bfbRetryRequested(bfb) {
				// Tell the controller that this replica saw the retry request. The task is
				// restarted only after the controller sees every acknowledgment.
				annotation.State = bfbregistry.FileStateRetryAcknowledged
				annotation.Recoverable = false
				annotation.Message = ""
				if err := r.publish(ctx, bfb.UID, annotation); err != nil {
					return ctrl.Result{}, err
				}
			}
			return periodicResult(), nil
		case bfbregistry.FileStateRetryAcknowledged:
			if bfbAcknowledgedDownloadCanRestart(bfb) &&
				r.tasks.restartAfterFailure(ctx, bfb.UID) {
				if err := r.podAnnotations.Delete(ctx, annotationKey); err != nil {
					return ctrl.Result{}, err
				}
			}
			return periodicResult(), nil
		}
	}
	if err := r.podAnnotations.Delete(ctx, annotationKey); err != nil {
		return ctrl.Result{}, err
	}
	return periodicResult(), nil
}

// bfbRetryRequested reports whether the controller is waiting for failed replicas to
// acknowledge its retry request.
func bfbRetryRequested(bfb *provisioningv1.BFB) bool {
	downloaded := conditions.Get(bfb, provisioningv1.BFBCondDownloaded)
	return bfb.Status.Phase == provisioningv1.BFBDownloading &&
		downloaded != nil &&
		downloaded.Status == metav1.ConditionFalse &&
		downloaded.Reason == string(conditions.ReasonRetryRequested)
}

// bfbRetryCanStart reports whether the controller received all replica acknowledgments
// and the new download attempt can start.
func bfbRetryCanStart(bfb *provisioningv1.BFB) bool {
	downloaded := conditions.Get(bfb, provisioningv1.BFBCondDownloaded)
	return bfb.Status.Phase == provisioningv1.BFBDownloading &&
		downloaded != nil &&
		downloaded.Status == metav1.ConditionFalse &&
		downloaded.Reason == string(conditions.ReasonRetrying)
}

// bfbAcknowledgedDownloadCanRestart reports whether an acknowledged task may restart.
func bfbAcknowledgedDownloadCanRestart(bfb *provisioningv1.BFB) bool {
	// RetryAcknowledged + ReasonRetryRequested: wait while the controller collects acknowledgments.
	if bfbRetryRequested(bfb) {
		return false
	}
	// RetryAcknowledged + ReasonRetrying: start the normal coordinated retry.
	if bfbRetryCanStart(bfb) {
		return true
	}
	// RetryAcknowledged + Ready: catch up after this replica returns to the serving set.
	if bfb.Status.Phase == provisioningv1.BFBReady {
		return true
	}
	downloaded := conditions.Get(bfb, provisioningv1.BFBCondDownloaded)
	// RetryAcknowledged + Downloading/ReasonError: restart the download. The controller
	// set this state after the replica returned without the BFB file.
	return bfb.Status.Phase == provisioningv1.BFBDownloading &&
		downloaded != nil &&
		downloaded.Status == metav1.ConditionFalse &&
		downloaded.Reason == string(conditions.ReasonError)
}

func (r *BFBReconciler) startDownloadIfAllowed(ctx context.Context, bfb *provisioningv1.BFB) {
	if bfb.Status.Phase == provisioningv1.BFBDownloading || bfb.Status.Phase == provisioningv1.BFBReady {
		r.tasks.start(ctx, bfb.UID, client.ObjectKeyFromObject(bfb), bfb.Status.FileName, bfb.Spec.URL)
	}
}

func (r *BFBReconciler) reconcileDownloadTask(
	ctx context.Context,
	bfb *provisioningv1.BFB,
	task *downloadTask,
) (ctrl.Result, error) {
	outcome := r.tasks.poll(ctx, task)
	switch outcome.state {
	case taskRunning:
		return periodicResult(), nil
	case taskCanceled:
		r.tasks.delete(bfb.UID)
		return periodicResult(), nil
	case taskFailed:
		return periodicResult(), r.publishFailed(ctx, bfb, outcome.recoverable, outcome.message)
	case taskSucceeded:
		if err := r.recordFileOwnership(bfb); err != nil {
			return ctrl.Result{}, fmt.Errorf("record ownership of BFB file %q: %w",
				bfb.Status.FileName, err)
		}
		if err := r.files.publish(bfb.Status.FileName, outcome.temporaryPath); err != nil {
			return ctrl.Result{}, fmt.Errorf("publish BFB file %q: %w", bfb.Status.FileName, err)
		}
		r.tasks.delete(bfb.UID)
		info, exists, err := r.files.stat(bfb.Status.FileName)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !exists {
			return ctrl.Result{}, fmt.Errorf("published BFB file %q is missing", bfb.Status.FileName)
		}
		return r.reportExistingFile(ctx, bfb, info.Size())
	default:
		return ctrl.Result{}, fmt.Errorf("unknown download task state %d", outcome.state)
	}
}

// recordFileOwnership persists the BFB file owner before the file is reported or published.
// Recording an existing file provides a one-time migration for caches created before the
// persistent inventory was introduced.
func (r *BFBReconciler) recordFileOwnership(bfb *provisioningv1.BFB) error {
	artifactPath, err := r.files.finalPath(bfb.Status.FileName)
	if err != nil {
		return err
	}
	owner := newRegistryArtifactOwner(provisioningv1.BFBKind, bfb)
	if err := r.inventory.recordFile(owner, "bfb", artifactPath); err != nil {
		return err
	}
	return nil
}

func (r *BFBReconciler) publishFailed(
	ctx context.Context,
	bfb *provisioningv1.BFB,
	recoverable bool,
	message string,
) error {
	annotation := &bfbregistry.BFBAnnotation{
		Namespace:   bfb.Namespace,
		Name:        bfb.Name,
		FileName:    bfb.Status.FileName,
		State:       bfbregistry.FileStateFailed,
		Recoverable: recoverable,
		Message:     truncateMessage(message),
	}
	return r.publish(ctx, bfb.UID, annotation)
}

func (r *BFBReconciler) publish(
	ctx context.Context,
	uid types.UID,
	annotation *bfbregistry.BFBAnnotation,
) error {
	value, err := annotation.Encode()
	if err != nil {
		return err
	}
	key := bfbregistry.AnnotationKey(uid)
	if current, exists := r.podAnnotations.Value(key); exists && current == value {
		return nil
	}
	if err := r.podAnnotations.Set(ctx, key, value); err != nil {
		return err
	}
	log.FromContext(ctx).Info("updated BFB file annotation", "uid", uid, "state", annotation.State)
	return nil
}

func periodicResult() ctrl.Result {
	return ctrl.Result{RequeueAfter: cutil.RequeueInterval}
}

// SetupWithManager registers the BFB reconciler with single-threaded resource reconciliation.
func (r *BFBReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&provisioningv1.BFB{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}
