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
	"fmt"
	"os"
	"path/filepath"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/pkg/conditions"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// BlueFieldSoftwareReconciler downloads the BlueFieldSoftware artifacts served by this
// registry replica. The BlueFieldSoftware controller remains the sole owner of resource status.
type BlueFieldSoftwareReconciler struct {
	client.Client

	artifactFiles     *blueFieldSoftwareFiles
	podAnnotations    *PodAnnotationStore
	startup           *StartupState
	osISODownloads    *downloadTaskManager
	firmwareDownloads *downloadTaskManager
	unpacker          PLDMUnpacker
}

// NewBlueFieldSoftwareReconciler creates a reconciler that prepares this registry replica's
// BlueFieldSoftware artifacts and publishes their state through Pod annotations.
func NewBlueFieldSoftwareReconciler(
	kubeClient client.Client,
	rootFiles *FileStore,
	podAnnotations *PodAnnotationStore,
	startup *StartupState,
	downloader Downloader,
	unpacker PLDMUnpacker,
) *BlueFieldSoftwareReconciler {
	artifactFiles := newBlueFieldSoftwareFiles(rootFiles)
	return &BlueFieldSoftwareReconciler{
		Client:         kubeClient,
		artifactFiles:  artifactFiles,
		podAnnotations: podAnnotations,
		startup:        startup,
		osISODownloads: newDownloadTaskManager(
			artifactFiles.root,
			downloader,
			"BlueFieldSoftware OS ISO",
		),
		firmwareDownloads: newDownloadTaskManager(
			artifactFiles.components,
			downloader,
			"BlueFieldSoftware firmware",
		),
		unpacker: unpacker,
	}
}

// Reconcile downloads and unpacks the requested BlueFieldSoftware artifacts on this replica,
// or releases them after deletion is authorized by the provisioning controller.
func (r *BlueFieldSoftwareReconciler) Reconcile(
	ctx context.Context,
	req ctrl.Request,
) (ctrl.Result, error) {
	if !r.startup.Complete() {
		return periodicResult(), nil
	}
	if err := r.podAnnotations.Refresh(ctx, false); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.artifactFiles.ensureDirectories(); err != nil {
		return ctrl.Result{}, err
	}

	bfs := &provisioningv1.BlueFieldSoftware{}
	if err := r.Get(ctx, req.NamespacedName, bfs); err != nil {
		if apierrors.IsNotFound(err) {
			return r.reconcileNotFound(ctx, req.NamespacedName)
		}
		return ctrl.Result{}, fmt.Errorf("get BlueFieldSoftware %s: %w", req.NamespacedName, err)
	}
	if !bfs.DeletionTimestamp.IsZero() {
		return r.reconcileDeleting(ctx, bfs)
	}
	if bfs.Status.Phase == provisioningv1.BlueFieldSoftwareError {
		return periodicResult(), nil
	}

	components := map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus{}
	expected := 0

	if isHTTPURL(bfs.Spec.OsIso) {
		expected++
		status, ready, err := r.reconcileDownload(
			ctx,
			bfs,
			bfbregistry.BlueFieldSoftwareComponentOSISO,
			softwareComponentOSISO,
			bfs.Spec.OsIso,
			r.osISODownloads,
			r.artifactFiles.root,
		)
		if err != nil {
			return ctrl.Result{}, err
		}
		if ready {
			components[bfbregistry.BlueFieldSoftwareComponentOSISO] = status
		}
	}

	if nicURL := ptr.Deref(bfs.Spec.NicFw, ""); isHTTPURL(nicURL) {
		expected++
		status, ready, err := r.reconcileDownload(
			ctx,
			bfs,
			bfbregistry.BlueFieldSoftwareComponentNicFw,
			softwareComponentNICFW,
			nicURL,
			r.firmwareDownloads,
			r.artifactFiles.components,
		)
		if err != nil {
			return ctrl.Result{}, err
		}
		if ready {
			components[bfbregistry.BlueFieldSoftwareComponentNicFw] = status
		}
	}

	if platformURL := ptr.Deref(bfs.Spec.PlatformPldmFwBundle, ""); platformURL != "" {
		expected++
		status, ready, err := r.reconcilePlatformBundle(ctx, bfs, platformURL)
		if err != nil {
			return ctrl.Result{}, err
		}
		if ready {
			components[bfbregistry.BlueFieldSoftwareComponentNicFw] = status
		}
	}

	if err := r.publish(ctx, bfs, components, expected == 0); err != nil {
		return ctrl.Result{}, err
	}
	return periodicResult(), nil
}

func (r *BlueFieldSoftwareReconciler) reconcileDownload(
	ctx context.Context,
	bfs *provisioningv1.BlueFieldSoftware,
	reportComponent bfbregistry.BlueFieldSoftwareComponent,
	componentType softwareComponentType,
	componentURL string,
	tasks *downloadTaskManager,
	store *FileStore,
) (bfbregistry.BlueFieldSoftwareComponentStatus, bool, error) {
	fileName := r.artifactFiles.fileName(bfs, componentType, componentURL)
	info, exists, err := store.stat(fileName)
	if err != nil {
		return bfbregistry.BlueFieldSoftwareComponentStatus{}, false,
			fmt.Errorf("stat %s of BlueFieldSoftware %s/%s: %w",
				reportComponent, bfs.Namespace, bfs.Name, err)
	}
	if exists {
		// Normally the task is removed when reconcile publishes the final file.
		// Cancel it defensively in case the final file appeared externally while
		// the task was still downloading to a temporary file.
		stopped, err := tasks.cancelAndWait(bfs.UID)
		if err != nil {
			return bfbregistry.BlueFieldSoftwareComponentStatus{}, false, err
		}
		if !stopped {
			return bfbregistry.BlueFieldSoftwareComponentStatus{}, false, nil
		}
		return bfbregistry.BlueFieldSoftwareComponentStatus{
			State: bfbregistry.FileStateReady,
			Path:  r.artifactFiles.path(componentType, fileName),
			Size:  info.Size(),
		}, true, nil
	}

	task := tasks.get(bfs.UID)
	if task == nil {
		log.FromContext(ctx).Info("starting BlueFieldSoftware component download",
			"blueFieldSoftware", client.ObjectKeyFromObject(bfs),
			"component", reportComponent)
		tasks.start(ctx, bfs.UID, client.ObjectKeyFromObject(bfs), fileName, componentURL)
		return bfbregistry.BlueFieldSoftwareComponentStatus{}, false, nil
	}
	if task.exhausted && task.recoverable {
		if tasks.restartAfterFailure(ctx, bfs.UID) {
			log.FromContext(ctx).Info("restarting BlueFieldSoftware component download after failure",
				"blueFieldSoftware", client.ObjectKeyFromObject(bfs),
				"component", reportComponent)
		}
		return bfbregistry.BlueFieldSoftwareComponentStatus{}, false, nil
	}

	outcome := tasks.poll(ctx, task)
	switch outcome.state {
	case taskRunning:
		return bfbregistry.BlueFieldSoftwareComponentStatus{}, false, nil
	case taskCanceled:
		tasks.delete(bfs.UID)
		return bfbregistry.BlueFieldSoftwareComponentStatus{}, false, nil
	case taskSucceeded:
		artifactPath := r.artifactFiles.path(componentType, fileName)
		owner := newRegistryArtifactOwner(provisioningv1.BlueFieldKind, bfs)
		if err := r.artifactFiles.inventory.recordFile(
			owner,
			string(reportComponent),
			artifactPath,
		); err != nil {
			return bfbregistry.BlueFieldSoftwareComponentStatus{}, false,
				fmt.Errorf("record ownership of %s for BlueFieldSoftware %s/%s: %w",
					reportComponent, bfs.Namespace, bfs.Name, err)
		}
		if err := store.publish(fileName, outcome.temporaryPath); err != nil {
			return bfbregistry.BlueFieldSoftwareComponentStatus{}, false,
				fmt.Errorf("publish %s of BlueFieldSoftware %s/%s: %w",
					reportComponent, bfs.Namespace, bfs.Name, err)
		}
		tasks.delete(bfs.UID)
		info, exists, err := store.stat(fileName)
		if err != nil || !exists {
			return bfbregistry.BlueFieldSoftwareComponentStatus{}, false,
				fmt.Errorf("stat published %s of BlueFieldSoftware %s/%s: %w",
					reportComponent, bfs.Namespace, bfs.Name, err)
		}
		return bfbregistry.BlueFieldSoftwareComponentStatus{
			State: bfbregistry.FileStateReady,
			Path:  artifactPath,
			Size:  info.Size(),
		}, true, nil
	case taskFailed:
		return bfbregistry.BlueFieldSoftwareComponentStatus{
			State:       bfbregistry.FileStateFailed,
			Recoverable: outcome.recoverable,
			Message:     outcome.message,
		}, true, nil
	default:
		return bfbregistry.BlueFieldSoftwareComponentStatus{}, false,
			fmt.Errorf("unknown download state for %s", reportComponent)
	}
}

func (r *BlueFieldSoftwareReconciler) reconcilePlatformBundle(
	ctx context.Context,
	bfs *provisioningv1.BlueFieldSoftware,
	componentURL string,
) (bfbregistry.BlueFieldSoftwareComponentStatus, bool, error) {
	extractionDir := r.artifactFiles.extractionDir(bfs)
	bundle := r.resolvePlatformBundle(bfs, componentURL)
	preStagedBundleExists := false
	if !bundle.downloadedByAgent && !filepath.IsAbs(componentURL) {
		_, exists, err := r.artifactFiles.statPath(bundle.path)
		if err != nil {
			return bfbregistry.BlueFieldSoftwareComponentStatus{}, false,
				fmt.Errorf("stat pre-staged platform bundle of BlueFieldSoftware %s/%s: %w",
					bfs.Namespace, bfs.Name, err)
		}
		preStagedBundleExists = exists
		if !preStagedBundleExists {
			legacyPath := r.artifactFiles.path(
				softwareComponentPlatformFWBundle,
				legacyComponentTaskName(*bfs, softwareComponentPlatformFWBundle),
			)
			_, preStagedBundleExists, err = r.artifactFiles.statPath(legacyPath)
			if err != nil {
				return bfbregistry.BlueFieldSoftwareComponentStatus{}, false,
					fmt.Errorf("stat legacy pre-staged platform bundle of BlueFieldSoftware %s/%s: %w",
						bfs.Namespace, bfs.Name, err)
			}
			if preStagedBundleExists {
				bundle.path = legacyPath
			}
		}
	}

	status, restored, err := r.restorePlatformBundle(bfs, bundle, extractionDir)
	if err != nil || restored {
		return status, restored, err
	}

	if bundle.downloadedByAgent {
		bundleStatus, bundleReady, err := r.reconcileDownload(
			ctx,
			bfs,
			bfbregistry.BlueFieldSoftwareComponentNicFw,
			softwareComponentPlatformFWBundle,
			componentURL,
			r.firmwareDownloads,
			r.artifactFiles.components,
		)
		if err != nil {
			return bfbregistry.BlueFieldSoftwareComponentStatus{}, false, err
		}
		if !bundleReady {
			return bundleStatus, false, nil
		}
		if bundleStatus.State == bfbregistry.FileStateFailed {
			bundleStatus.PlatformBundlePath = bundle.path
			bundleStatus.PlatformBundleDownloadedByAgent = true
			return bundleStatus, true, nil
		}
	} else {
		if filepath.IsAbs(componentURL) {
			_, preStagedBundleExists, err = r.artifactFiles.statPath(bundle.path)
			if err != nil {
				return bfbregistry.BlueFieldSoftwareComponentStatus{}, false,
					fmt.Errorf("stat pre-staged platform bundle of BlueFieldSoftware %s/%s: %w",
						bfs.Namespace, bfs.Name, err)
			}
		}
		if !preStagedBundleExists {
			return bfbregistry.BlueFieldSoftwareComponentStatus{}, false, nil
		}
	}

	return r.unpackAndPublishPlatformBundle(ctx, bfs, bundle, extractionDir)
}

// platformBundleSource describes where a platform bundle is stored and who owns it.
type platformBundleSource struct {
	path              string
	downloadedByAgent bool
}

// resolvePlatformBundle returns the local path and ownership of a platform bundle.
func (r *BlueFieldSoftwareReconciler) resolvePlatformBundle(
	bfs *provisioningv1.BlueFieldSoftware,
	componentURL string,
) platformBundleSource {
	bundle := platformBundleSource{
		path:              componentURL,
		downloadedByAgent: isHTTPURL(componentURL),
	}
	if bundle.downloadedByAgent || !filepath.IsAbs(componentURL) {
		bundleName := r.artifactFiles.fileName(
			bfs,
			softwareComponentPlatformFWBundle,
			componentURL,
		)
		bundle.path = r.artifactFiles.path(softwareComponentPlatformFWBundle, bundleName)
	}
	return bundle
}

// restorePlatformBundle reports firmware from an extraction completed by an earlier reconcile.
func (r *BlueFieldSoftwareReconciler) restorePlatformBundle(
	bfs *provisioningv1.BlueFieldSoftware,
	bundle platformBundleSource,
	extractionDir string,
) (bfbregistry.BlueFieldSoftwareComponentStatus, bool, error) {
	nicPath, version, size, found, err := r.artifactFiles.loadUnpackedNicFirmwareInfo(extractionDir)
	if err != nil {
		return bfbregistry.BlueFieldSoftwareComponentStatus{}, false,
			fmt.Errorf("restore unpacked NIC firmware of BlueFieldSoftware %s/%s: %w",
				bfs.Namespace, bfs.Name, err)
	}
	if !found {
		return bfbregistry.BlueFieldSoftwareComponentStatus{}, false, nil
	}
	stopped, err := r.firmwareDownloads.cancelAndWait(bfs.UID)
	if err != nil {
		return bfbregistry.BlueFieldSoftwareComponentStatus{}, false, err
	}
	if !stopped {
		return bfbregistry.BlueFieldSoftwareComponentStatus{}, false, nil
	}
	return bfbregistry.BlueFieldSoftwareComponentStatus{
		State:                           bfbregistry.FileStateReady,
		Path:                            nicPath,
		Size:                            size,
		Version:                         version,
		PlatformBundlePath:              bundle.path,
		PlatformBundleDownloadedByAgent: bundle.downloadedByAgent,
	}, true, nil
}

// unpackAndPublishPlatformBundle extracts a bundle and publishes its firmware atomically.
func (r *BlueFieldSoftwareReconciler) unpackAndPublishPlatformBundle(
	ctx context.Context,
	bfs *provisioningv1.BlueFieldSoftware,
	bundle platformBundleSource,
	extractionDir string,
) (bfbregistry.BlueFieldSoftwareComponentStatus, bool, error) {
	log.FromContext(ctx).Info("starting platform PLDM bundle unpack",
		"blueFieldSoftware", client.ObjectKeyFromObject(bfs),
		"bundle", bundle.path)
	result, err := r.unpackPlatformBundle(ctx, bundle.path, extractionDir)
	if err != nil {
		return bfbregistry.BlueFieldSoftwareComponentStatus{
			State:                           bfbregistry.FileStateFailed,
			Recoverable:                     cutil.IsRecoverableIOError(err),
			Message:                         truncateMessage(err.Error()),
			PlatformBundlePath:              bundle.path,
			PlatformBundleDownloadedByAgent: bundle.downloadedByAgent,
		}, true, nil
	}
	defer func() { _ = os.RemoveAll(result.temporaryDir) }()
	owner := newRegistryArtifactOwner(provisioningv1.BlueFieldKind, bfs)
	if err := r.artifactFiles.inventory.recordExtraction(
		owner,
		string(bfbregistry.BlueFieldSoftwareComponentNicFw),
		extractionDir,
	); err != nil {
		return bfbregistry.BlueFieldSoftwareComponentStatus{}, false,
			fmt.Errorf("record ownership of platform bundle extraction for BlueFieldSoftware %s/%s: %w",
				bfs.Namespace, bfs.Name, err)
	}
	if err := r.artifactFiles.publishExtraction(result.temporaryDir, extractionDir); err != nil {
		return bfbregistry.BlueFieldSoftwareComponentStatus{}, false,
			fmt.Errorf("publish unpacked platform bundle of BlueFieldSoftware %s/%s: %w",
				bfs.Namespace, bfs.Name, err)
	}
	nicPath := filepath.Join(extractionDir, result.firmwareFile)
	info, exists, err := r.artifactFiles.statPath(nicPath)
	if err != nil || !exists {
		return bfbregistry.BlueFieldSoftwareComponentStatus{}, false,
			fmt.Errorf("stat unpacked NIC firmware of BlueFieldSoftware %s/%s: %w",
				bfs.Namespace, bfs.Name, err)
	}
	return bfbregistry.BlueFieldSoftwareComponentStatus{
		State:                           bfbregistry.FileStateReady,
		Path:                            nicPath,
		Size:                            info.Size(),
		Version:                         result.version,
		PlatformBundlePath:              bundle.path,
		PlatformBundleDownloadedByAgent: bundle.downloadedByAgent,
	}, true, nil
}

type platformBundleUnpackResult struct {
	temporaryDir string
	firmwareFile string
	version      string
}

func (r *BlueFieldSoftwareReconciler) unpackPlatformBundle(
	ctx context.Context,
	bundlePath, extractionDir string,
) (platformBundleUnpackResult, error) {
	temporaryDir, err := r.artifactFiles.createExtractionTemporary(extractionDir)
	if err != nil {
		return platformBundleUnpackResult{}, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(temporaryDir)
		}
	}()

	components, err := r.unpacker.Unpack(ctx, bundlePath, temporaryDir)
	if err != nil {
		return platformBundleUnpackResult{}, err
	}
	firmwarePath, version, found := getNICFirmwareInfo(components)
	if !found {
		return platformBundleUnpackResult{},
			fmt.Errorf("platform PLDM bundle contains no CX9 firmware")
	}
	firmwareFile := filepath.Base(firmwarePath)
	if _, err := os.Stat(filepath.Join(temporaryDir, firmwareFile)); err != nil {
		return platformBundleUnpackResult{},
			fmt.Errorf("stat unpacked CX9 firmware: %w", err)
	}
	if err := r.artifactFiles.writeUnpackMetadata(temporaryDir, firmwarePath, version); err != nil {
		return platformBundleUnpackResult{}, err
	}
	cleanup = false
	return platformBundleUnpackResult{
		temporaryDir: temporaryDir,
		firmwareFile: firmwareFile,
		version:      version,
	}, nil
}

func (r *BlueFieldSoftwareReconciler) publish(
	ctx context.Context,
	bfs *provisioningv1.BlueFieldSoftware,
	components map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus,
	publishEmpty bool,
) error {
	key := bfbregistry.AnnotationKey(bfs.UID)
	if len(components) == 0 && !publishEmpty {
		if _, exists := r.podAnnotations.Value(key); exists {
			return r.podAnnotations.Delete(ctx, key)
		}
		return nil
	}
	annotation := &bfbregistry.BlueFieldSoftwareAnnotation{
		Kind:       provisioningv1.BlueFieldKind,
		Namespace:  bfs.Namespace,
		Name:       bfs.Name,
		Components: components,
	}
	value, err := annotation.Encode()
	if err != nil {
		return err
	}
	if current, exists := r.podAnnotations.Value(key); exists && current == value {
		return nil
	}
	if err := r.podAnnotations.Set(ctx, key, value); err != nil {
		return err
	}
	log.FromContext(ctx).Info("updated BlueFieldSoftware replica report",
		"blueFieldSoftware", client.ObjectKeyFromObject(bfs),
		"components", components)
	return nil
}

func (r *BlueFieldSoftwareReconciler) reconcileDeleting(
	ctx context.Context,
	bfs *provisioningv1.BlueFieldSoftware,
) (ctrl.Result, error) {
	stopped, err := r.cancelTasks(bfs.UID)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !stopped {
		return periodicResult(), nil
	}
	deleted := conditions.Get(bfs, provisioningv1.BlueFieldSoftwareCondDeleted)
	if deleted == nil || deleted.Reason != string(provisioningv1.BlueFieldSoftwareReasonReleasingFiles) {
		return periodicResult(), nil
	}

	key := bfbregistry.AnnotationKey(bfs.UID)
	var annotation *bfbregistry.BlueFieldSoftwareAnnotation
	if value, exists := r.podAnnotations.Value(key); exists {
		annotation, err = bfbregistry.DecodeBlueFieldSoftwareAnnotation(value)
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.markReleasing(ctx, key, annotation); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.artifactFiles.inventory.releaseUID(bfs.UID); err != nil {
		return ctrl.Result{}, fmt.Errorf("remove inventoried files of releasing BlueFieldSoftware %s/%s: %w",
			bfs.Namespace, bfs.Name, err)
	}
	if annotation != nil {
		if err := r.artifactFiles.removeReportedArtifacts(annotation); err != nil {
			return ctrl.Result{}, fmt.Errorf("remove reported files of releasing BlueFieldSoftware %s/%s: %w",
				bfs.Namespace, bfs.Name, err)
		}
	}
	if err := r.removeArtifacts(bfs); err != nil {
		return ctrl.Result{}, fmt.Errorf("remove files of releasing BlueFieldSoftware %s/%s: %w",
			bfs.Namespace, bfs.Name, err)
	}
	if _, exists := r.podAnnotations.Value(key); exists {
		if err := r.podAnnotations.Delete(ctx, key); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *BlueFieldSoftwareReconciler) reconcileNotFound(
	ctx context.Context,
	key types.NamespacedName,
) (ctrl.Result, error) {
	osISOStopped, err := r.osISODownloads.cancelAndWaitForResource(key)
	if err != nil {
		return ctrl.Result{}, err
	}
	firmwareStopped, err := r.firmwareDownloads.cancelAndWaitForResource(key)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !osISOStopped || !firmwareStopped {
		return periodicResult(), nil
	}
	type reportToRelease struct {
		key        string
		annotation *bfbregistry.BlueFieldSoftwareAnnotation
	}
	reports := []reportToRelease{}
	for annotationKey, value := range r.podAnnotations.Annotations() {
		uid, ok := bfbregistry.UIDFromAnnotationKey(annotationKey)
		if !ok {
			continue
		}
		annotation, err := bfbregistry.DecodeBlueFieldSoftwareAnnotation(value)
		if err != nil || annotation.Namespace != key.Namespace || annotation.Name != key.Name {
			continue
		}
		stopped, err := r.cancelTasks(uid)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !stopped {
			return periodicResult(), nil
		}
		if err := r.markReleasing(ctx, annotationKey, annotation); err != nil {
			return ctrl.Result{}, err
		}
		reports = append(reports, reportToRelease{key: annotationKey, annotation: annotation})
	}
	if err := r.artifactFiles.inventory.releaseResource(provisioningv1.BlueFieldKind, key); err != nil {
		return ctrl.Result{}, fmt.Errorf("remove inventoried files of deleted BlueFieldSoftware %s: %w",
			key, err)
	}
	for _, report := range reports {
		if err := r.artifactFiles.removeReportedArtifacts(report.annotation); err != nil {
			return ctrl.Result{}, fmt.Errorf("remove files of deleted BlueFieldSoftware %s: %w", key, err)
		}
		if err := r.podAnnotations.Delete(ctx, report.key); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

func (r *BlueFieldSoftwareReconciler) markReleasing(
	ctx context.Context,
	annotationKey string,
	annotation *bfbregistry.BlueFieldSoftwareAnnotation,
) error {
	releasing := *annotation
	releasing.Components = make(
		map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus,
		len(annotation.Components),
	)
	changed := false
	for component, status := range annotation.Components {
		if status.State != bfbregistry.FileStateReleasing {
			changed = true
		}
		status.State = bfbregistry.FileStateReleasing
		status.Recoverable = false
		status.Message = ""
		releasing.Components[component] = status
	}
	if !changed {
		return nil
	}
	value, err := releasing.Encode()
	if err != nil {
		return err
	}
	return r.podAnnotations.Set(ctx, annotationKey, value)
}

func (r *BlueFieldSoftwareReconciler) cancelTasks(uid types.UID) (bool, error) {
	osISOStopped, err := r.osISODownloads.cancelAndWait(uid)
	if err != nil {
		return false, err
	}
	firmwareStopped, err := r.firmwareDownloads.cancelAndWait(uid)
	if err != nil {
		return false, err
	}
	return osISOStopped && firmwareStopped, nil
}

func (r *BlueFieldSoftwareReconciler) removeArtifacts(bfs *provisioningv1.BlueFieldSoftware) error {
	if isHTTPURL(bfs.Spec.OsIso) {
		fileName := r.artifactFiles.fileName(bfs, softwareComponentOSISO, bfs.Spec.OsIso)
		if err := r.artifactFiles.root.removeArtifacts(fileName); err != nil {
			return err
		}
	}
	if nicURL := ptr.Deref(bfs.Spec.NicFw, ""); isHTTPURL(nicURL) {
		fileName := r.artifactFiles.fileName(bfs, softwareComponentNICFW, nicURL)
		if err := r.artifactFiles.components.removeArtifacts(fileName); err != nil {
			return err
		}
	}
	if platformURL := ptr.Deref(bfs.Spec.PlatformPldmFwBundle, ""); platformURL != "" {
		if isHTTPURL(platformURL) {
			fileName := r.artifactFiles.fileName(
				bfs,
				softwareComponentPlatformFWBundle,
				platformURL,
			)
			if err := r.artifactFiles.components.removeArtifacts(fileName); err != nil {
				return err
			}
		}
		if err := r.artifactFiles.removeExtraction(r.artifactFiles.extractionDir(bfs)); err != nil {
			return err
		}
	}
	return nil
}

// SetupWithManager registers the BlueFieldSoftware reconciler with single-threaded resource
// reconciliation.
func (r *BlueFieldSoftwareReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&provisioningv1.BlueFieldSoftware{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Complete(r)
}
