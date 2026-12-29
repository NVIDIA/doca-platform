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
	"errors"
	"fmt"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	butil "github.com/nvidia/doca-platform/internal/provisioning/controllers/bluefieldsoftware/util"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/events"
	"github.com/nvidia/doca-platform/pkg/conditions"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type blueFieldSoftwareNodeLocalDownloadingState struct {
	bfs             *provisioningv1.BlueFieldSoftware
	recorder        record.EventRecorder
	servingReplicas []corev1.Pod
}

// Handle downloads controller-owned DPU PLDM bundles and waits for every serving registry
// replica to report its registry-managed components before moving to Extracting.
func (st *blueFieldSoftwareNodeLocalDownloadingState) Handle(
	ctx context.Context,
	_ client.Client,
) error {
	if isDeleting(st.bfs) {
		if !cancelDownloadsForUnits(st.bfs, dpuPLDMComponentUnits(st.bfs)) {
			return errDownloadsStopping
		}
		st.bfs.Status.Phase = provisioningv1.BlueFieldSoftwareDeleting
		markBlueFieldSoftwareAwaitingDeletion(st.bfs)
		return nil
	}

	downloadingState := &blueFieldSoftwareDownloadingState{
		bfs:      st.bfs,
		recorder: st.recorder,
	}
	componentsToDownload := downloadingState.componentsToDownload(
		dpuPLDMComponentUnits(st.bfs),
	)
	controllerDownloadsComplete := len(componentsToDownload) == 0
	if !controllerDownloadsComplete {
		var err error
		controllerDownloadsComplete, err = downloadingState.reconcileComponentDownloads(
			ctx,
			componentsToDownload,
		)
		if err != nil {
			return err
		}
	}

	summary := summarizeBlueFieldSoftwareReplicas(ctx, st.bfs, st.servingReplicas)
	if summary.failedComponent != "" {
		msg := fmt.Sprintf("A serving registry replica failed to prepare component %s",
			summary.failedComponent)
		if summary.failureMessage != "" {
			msg += ": " + summary.failureMessage
		}
		st.bfs.Status.Phase = provisioningv1.BlueFieldSoftwareError
		conditions.AddFalse(st.bfs, provisioningv1.BlueFieldSoftwareCondDownloaded,
			conditions.ReasonFailure, conditions.ConditionMessage(msg))
		st.recorder.Event(st.bfs, corev1.EventTypeWarning, events.EventFailedDownloadBFBReason, msg)
		log.FromContext(ctx).Info("BlueFieldSoftware component failed on a serving registry replica",
			"component", summary.failedComponent,
			"servingReplicas", summary.serving)
		return nil
	}

	if controllerDownloadsComplete && summary.allReady() {
		if err := applyReplicaComponentStatus(st.bfs, st.servingReplicas); err != nil {
			return err
		}
		return downloadingState.markAllComponentsReady()
	}

	msg := fmt.Sprintf(
		"Waiting for BlueFieldSoftware components: controllerDownloadsComplete=%t, %d of %d serving registry replicas ready",
		controllerDownloadsComplete, summary.ready, summary.serving)
	// Record ordinary waiting when Downloaded is first created, but preserve an existing
	// recoverable Error so its LastTransitionTime remains the start of the retry window.
	downloaded := conditions.Get(st.bfs, provisioningv1.BlueFieldSoftwareCondDownloaded)
	if downloaded == nil || downloaded.Reason != string(conditions.ReasonError) {
		conditions.AddFalse(st.bfs, provisioningv1.BlueFieldSoftwareCondDownloaded,
			conditions.ReasonPending, conditions.ConditionMessage(msg))
	}
	log.FromContext(ctx).V(1).Info("Waiting for BlueFieldSoftware components",
		"controllerDownloadsComplete", controllerDownloadsComplete,
		"servingReplicas", summary.serving,
		"readyReplicas", summary.ready)
	return nil
}

type blueFieldSoftwareNodeLocalReadyState struct {
	bfs             *provisioningv1.BlueFieldSoftware
	recorder        record.EventRecorder
	servingReplicas []corev1.Pod
}

// Handle keeps Ready while controller-owned files exist and every serving registry replica
// reports ready. Replica loss returns to Downloading without clearing registry-managed status.
func (st *blueFieldSoftwareNodeLocalReadyState) Handle(
	ctx context.Context,
	_ client.Client,
) error {
	if isDeleting(st.bfs) {
		st.bfs.Status.Phase = provisioningv1.BlueFieldSoftwareDeleting
		markBlueFieldSoftwareAwaitingDeletion(st.bfs)
		return nil
	}

	readyState := &blueFieldSoftwareReadyState{
		bfs:      st.bfs,
		recorder: st.recorder,
	}
	missingComponents := readyState.checkMissingComponentUnits(dpuPLDMComponentUnits(st.bfs))
	if len(missingComponents) > 0 {
		for _, unit := range missingComponents {
			readyState.clearComponentStatus(unit)
		}
		st.bfs.Status.Phase = provisioningv1.BlueFieldSoftwareDownloading
		msg := fmt.Sprintf("Controller-managed component files missing: %v, triggering re-download",
			missingComponents)
		markBlueFieldSoftwarePendingRedownload(st.bfs, msg)
		st.recorder.Event(st.bfs, corev1.EventTypeWarning, events.EventBFBFileNotFoundReason, msg)
		return nil
	}

	summary := summarizeBlueFieldSoftwareReplicas(ctx, st.bfs, st.servingReplicas)
	if summary.allReady() {
		if err := ensureServingReplicasUsePublishedComponentPaths(st.bfs, st.servingReplicas); err != nil {
			st.bfs.Status.Phase = provisioningv1.BlueFieldSoftwareDownloading
			msg := fmt.Sprintf("Serving registry replica cannot serve a published component path: %v", err)
			markBlueFieldSoftwarePendingRedownload(st.bfs, msg)
			st.recorder.Event(st.bfs, corev1.EventTypeWarning, events.EventBFBFileNotFoundReason, msg)
			log.FromContext(ctx).Info(
				"BlueFieldSoftware returned to Downloading because a published path is unavailable",
				"error", err)
			return nil
		}
		// Ready itself is computed by the controller's summary.
		conditions.AddTrue(st.bfs, provisioningv1.BlueFieldSoftwareCondExtracted)
		return nil
	}

	st.bfs.Status.Phase = provisioningv1.BlueFieldSoftwareDownloading
	msg := fmt.Sprintf(
		"BlueFieldSoftware is no longer available on every serving registry replica: %d ready, %d total",
		summary.ready, summary.serving)
	markBlueFieldSoftwarePendingRedownload(st.bfs, msg)
	st.recorder.Event(st.bfs, corev1.EventTypeWarning, events.EventBFBFileNotFoundReason, msg)
	log.FromContext(ctx).Info(
		"BlueFieldSoftware returned to Downloading because serving replicas are missing components",
		"servingReplicas", summary.serving,
		"readyReplicas", summary.ready)
	return nil
}

// ensureServingReplicasUsePublishedComponentPaths checks the paths already exposed in status.
func ensureServingReplicasUsePublishedComponentPaths(
	bfs *provisioningv1.BlueFieldSoftware,
	replicas []corev1.Pod,
) error {
	selected := &bfbregistry.BlueFieldSoftwareAnnotation{
		Components: map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus{
			bfbregistry.BlueFieldSoftwareComponentOSISO: {
				Path: bfs.Status.DownloadedComponents.OsIso,
			},
			bfbregistry.BlueFieldSoftwareComponentNicFw: {
				Path: bfs.Status.DownloadedComponents.NicFw,
			},
		},
	}
	return ensureServingReplicasUseSameComponentPaths(bfs, replicas, selected)
}

type blueFieldSoftwareNodeLocalDeletingState struct {
	bfs             *provisioningv1.BlueFieldSoftware
	recorder        record.EventRecorder
	servingReplicas []corev1.Pod
}

// Handle waits for references to disappear, removes controller-owned files, signals
// ReleasingFiles, and removes the finalizer after serving replicas drop their annotations.
func (st *blueFieldSoftwareNodeLocalDeletingState) Handle(
	ctx context.Context,
	kubeClient client.Client,
) error {
	markBlueFieldSoftwareAwaitingDeletion(st.bfs)

	referenceCheck := &blueFieldSoftwareDeletingState{
		bfs:      st.bfs,
		recorder: st.recorder,
	}
	if err := referenceCheck.blockedByDPUSet(ctx, kubeClient); err != nil {
		return err
	}
	if err := referenceCheck.blockedByDPU(ctx, kubeClient); err != nil {
		return err
	}

	units := dpuPLDMComponentUnits(st.bfs)
	cleanupErr := errors.Join(
		cleanupNodeLocalInFlightComponentArtifacts(st.bfs),
		cleanupCompletedComponentFilesForUnits(st.bfs, units),
	)
	if cleanupErr != nil {
		return fmt.Errorf("clean controller-owned BlueFieldSoftware artifacts during deletion: %w", cleanupErr)
	}

	deleted := conditions.Get(st.bfs, provisioningv1.BlueFieldSoftwareCondDeleted)
	if deleted == nil ||
		deleted.Reason != string(provisioningv1.BlueFieldSoftwareReasonReleasingFiles) {
		conditions.AddFalse(st.bfs, provisioningv1.BlueFieldSoftwareCondDeleted,
			provisioningv1.BlueFieldSoftwareReasonReleasingFiles,
			"Waiting for serving registry replicas to release BlueFieldSoftware files")
		log.FromContext(ctx).Info("Signaled registry replicas to release BlueFieldSoftware files",
			"servingReplicas", len(st.servingReplicas))
		return nil
	}

	annotationKey := bfbregistry.AnnotationKey(st.bfs.UID)
	for i := range st.servingReplicas {
		if _, exists := st.servingReplicas[i].Annotations[annotationKey]; exists {
			log.FromContext(ctx).V(1).Info(
				"Waiting for registry replica to release BlueFieldSoftware files",
				"registryPod", st.servingReplicas[i].Name)
			return nil
		}
	}

	conditions.AddTrue(st.bfs, provisioningv1.BlueFieldSoftwareCondDeleted)
	controllerutil.RemoveFinalizer(st.bfs, provisioningv1.BlueFieldSoftwareFinalizer)
	log.FromContext(ctx).Info("All serving registry replicas released BlueFieldSoftware files")
	return nil
}

func markBlueFieldSoftwareAwaitingDeletion(bfs *provisioningv1.BlueFieldSoftware) {
	conditions.AddFalse(bfs, provisioningv1.BlueFieldSoftwareCondDownloaded,
		conditions.ReasonAwaitingDeletion, "BlueFieldSoftware is being deleted")
	conditions.AddFalse(bfs, provisioningv1.BlueFieldSoftwareCondExtracted,
		conditions.ReasonAwaitingDeletion, "BlueFieldSoftware is being deleted")
}

// markBlueFieldSoftwarePendingRedownload prevents condition summarization from keeping
// Ready true while a missing artifact or replica report is recovered.
func markBlueFieldSoftwarePendingRedownload(
	bfs *provisioningv1.BlueFieldSoftware,
	message string,
) {
	conditions.AddUnknown(bfs, provisioningv1.BlueFieldSoftwareCondDownloaded,
		conditions.ReasonPending, conditions.ConditionMessage(message))
	conditions.AddFalse(bfs, provisioningv1.BlueFieldSoftwareCondExtracted,
		conditions.ReasonPending, "Waiting for re-download")
}

type blueFieldSoftwareReplicaSummary struct {
	serving         int
	ready           int
	failedComponent bfbregistry.BlueFieldSoftwareComponent
	failureMessage  string
}

func (s blueFieldSoftwareReplicaSummary) allReady() bool {
	return s.serving > 0 && s.ready == s.serving
}

// summarizeBlueFieldSoftwareReplicas aggregates the reports from serving registry Pods.
// A replica is ready only when all components managed by registry-agent are ready. A component
// failure is returned as soon as any serving replica reports it as nonrecoverable.
func summarizeBlueFieldSoftwareReplicas(
	ctx context.Context,
	bfs *provisioningv1.BlueFieldSoftware,
	replicas []corev1.Pod,
) blueFieldSoftwareReplicaSummary {
	requiredComponents := registryManagedComponents(bfs)
	summary := blueFieldSoftwareReplicaSummary{serving: len(replicas)}
	annotations := make([]*bfbregistry.BlueFieldSoftwareAnnotation, len(replicas))
	for i := range replicas {
		annotation, err := bfbregistry.GetBlueFieldSoftwareAnnotation(&replicas[i], bfs.UID)
		if err != nil {
			log.FromContext(ctx).Error(err, "Ignoring invalid BlueFieldSoftware annotation",
				"registryPod", replicas[i].Name,
				"blueFieldSoftware", client.ObjectKeyFromObject(bfs))
			continue
		}
		annotations[i] = annotation
		if annotation != nil && annotation.HasReadyComponents(requiredComponents...) {
			summary.ready++
		}
	}

	for _, component := range requiredComponents {
		for i, annotation := range annotations {
			if annotation == nil {
				continue
			}
			status := annotation.Components[component]
			if status.State != bfbregistry.FileStateFailed || status.Recoverable {
				continue
			}
			summary.failedComponent = component
			summary.failureMessage = replicas[i].Name
			if status.Message != "" {
				summary.failureMessage += ": " + status.Message
			}
			return summary
		}
	}
	return summary
}

// registryManagedComponents returns the report components expected from registry-agent for this
// BlueFieldSoftware. DPU PLDM bundles are excluded because the provisioning controller owns them.
func registryManagedComponents(
	bfs *provisioningv1.BlueFieldSoftware,
) []bfbregistry.BlueFieldSoftwareComponent {
	components := make([]bfbregistry.BlueFieldSoftwareComponent, 0, 2)
	if isURL(bfs.Spec.OsIso) {
		components = append(components, bfbregistry.BlueFieldSoftwareComponentOSISO)
	}
	if nicFw := ptr.Deref(bfs.Spec.NicFw, ""); isURL(nicFw) {
		components = append(components, bfbregistry.BlueFieldSoftwareComponentNicFw)
	} else if platformBundle := ptr.Deref(bfs.Spec.PlatformPldmFwBundle, ""); platformBundle != "" {
		components = append(components, bfbregistry.BlueFieldSoftwareComponentNicFw)
	}
	return components
}

// applyReplicaComponentStatus copies registry-managed paths and versions into status after every
// serving replica is ready. When replicas report different values, the report from the Pod with
// the lowest name is used to keep the result deterministic.
func applyReplicaComponentStatus(
	bfs *provisioningv1.BlueFieldSoftware,
	replicas []corev1.Pod,
) error {
	annotation := lowestNamedReadyBlueFieldSoftwareAnnotation(bfs, replicas)
	if annotation == nil {
		return fmt.Errorf("serving registry replicas have no ready report for BlueFieldSoftware %s/%s",
			bfs.Namespace, bfs.Name)
	}
	if err := ensureServingReplicasUseSameComponentPaths(bfs, replicas, annotation); err != nil {
		return err
	}

	if isURL(bfs.Spec.OsIso) {
		bfs.Status.DownloadedComponents.OsIso =
			annotation.Components[bfbregistry.BlueFieldSoftwareComponentOSISO].Path
	} else if bfs.Spec.OsIso != "" {
		unit := componentInfo{URL: bfs.Spec.OsIso, ComponentType: butil.ComponentTypeOSISO}
		bfs.Status.DownloadedComponents.OsIso =
			componentDestinationPath(unit.ComponentType, componentFileName(bfs, unit))
	}

	nicFw := ptr.Deref(bfs.Spec.NicFw, "")
	platformBundle := ptr.Deref(bfs.Spec.PlatformPldmFwBundle, "")
	switch {
	case isURL(nicFw):
		bfs.Status.DownloadedComponents.NicFw =
			annotation.Components[bfbregistry.BlueFieldSoftwareComponentNicFw].Path
	case platformBundle != "":
		status := annotation.Components[bfbregistry.BlueFieldSoftwareComponentNicFw]
		bfs.Status.DownloadedComponents.NicFw = status.Path
		bfs.Status.DownloadedComponents.PlatformPldmFwBundle = status.PlatformBundlePath
		if bfs.Status.Versions == nil {
			bfs.Status.Versions = &provisioningv1.BluefieldSoftwareVersions{}
		}
		bfs.Status.Versions.EWNicFwVersion = status.Version
	case nicFw != "":
		unit := componentInfo{URL: nicFw, ComponentType: butil.ComponentTypeNicFw}
		bfs.Status.DownloadedComponents.NicFw =
			componentDestinationPath(unit.ComponentType, componentFileName(bfs, unit))
	}
	return nil
}

// ensureServingReplicasUseSameComponentPaths verifies that a component path selected for
// BlueFieldSoftware status can be served by every registry Pod behind the Service.
func ensureServingReplicasUseSameComponentPaths(
	bfs *provisioningv1.BlueFieldSoftware,
	replicas []corev1.Pod,
	selected *bfbregistry.BlueFieldSoftwareAnnotation,
) error {
	requiredComponents := registryManagedComponents(bfs)
	for i := range replicas {
		annotation, err := bfbregistry.GetBlueFieldSoftwareAnnotation(&replicas[i], bfs.UID)
		if err != nil {
			return fmt.Errorf("decode BlueFieldSoftware report from registry Pod %s: %w",
				replicas[i].Name, err)
		}
		if annotation == nil || !annotation.HasReadyComponents(requiredComponents...) {
			return fmt.Errorf("registry Pod %s has no ready report for BlueFieldSoftware %s/%s",
				replicas[i].Name, bfs.Namespace, bfs.Name)
		}
		for _, component := range requiredComponents {
			selectedPath := selected.Components[component].Path
			replicaPath := annotation.Components[component].Path
			if replicaPath != selectedPath {
				return fmt.Errorf(
					"serving registry Pods report different paths for BlueFieldSoftware component %s: selected %q, Pod %s reports %q",
					component, selectedPath, replicas[i].Name, replicaPath)
			}
		}
	}
	return nil
}

// lowestNamedReadyBlueFieldSoftwareAnnotation returns the ready report from the lexicographically
// lowest named serving Pod.
func lowestNamedReadyBlueFieldSoftwareAnnotation(
	bfs *provisioningv1.BlueFieldSoftware,
	replicas []corev1.Pod,
) *bfbregistry.BlueFieldSoftwareAnnotation {
	requiredComponents := registryManagedComponents(bfs)
	var selected *bfbregistry.BlueFieldSoftwareAnnotation
	selectedPodName := ""
	for i := range replicas {
		annotation, err := bfbregistry.GetBlueFieldSoftwareAnnotation(&replicas[i], bfs.UID)
		if err != nil || annotation == nil || !annotation.HasReadyComponents(requiredComponents...) {
			continue
		}
		if selected == nil || replicas[i].Name < selectedPodName {
			selected = annotation
			selectedPodName = replicas[i].Name
		}
	}
	return selected
}
