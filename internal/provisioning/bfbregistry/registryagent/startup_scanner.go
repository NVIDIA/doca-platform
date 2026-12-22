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
	"sync/atomic"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// StartupState is the barrier shared by startup, reconciliation, and readiness.
// Reconciliation does not mutate files and readiness does not succeed until the
// startup scan has validated the replica's persisted state.
type StartupState struct {
	complete atomic.Bool
}

// Complete reports whether startup recovery finished successfully.
func (s *StartupState) Complete() bool {
	return s.complete.Load()
}

// StartupScanner repairs replica-local state that cannot always be reached from
// BFB or BlueFieldSoftware watch events. A resource deleted while this agent is
// down is absent from the informer's initial list, so no reconcile request is
// generated when the agent returns. The surviving Pod report is then the only
// mapping from the deleted resource to its local files.
//
// After the cache has synchronized, the scanner reads the agent's own Pod and
// removes reports and files for resources that no longer exist or whose UID
// changed. It also removes a ready report when a file is missing, allowing normal
// reconciliation to restore it. Only after this scan does it release the
// StartupState barrier. Running independently of resource events is also
// necessary when the cluster contains no BFB or BlueFieldSoftware resources.
type StartupScanner struct {
	cache          cache.Cache
	client         client.Client
	podAnnotations *PodAnnotationStore
	files          *FileStore
	state          *StartupState
}

// NewStartupScanner creates the startup recovery runnable for replica-local reports and files.
func NewStartupScanner(
	cache cache.Cache,
	kubeClient client.Client,
	podAnnotations *PodAnnotationStore,
	files *FileStore,
	state *StartupState,
) *StartupScanner {
	return &StartupScanner{
		cache:          cache,
		client:         kubeClient,
		podAnnotations: podAnnotations,
		files:          files,
		state:          state,
	}
}

// Start waits for cache synchronization, repairs persisted replica state, and then releases
// the shared startup barrier. It returns when recovery fails or the context is canceled.
func (s *StartupScanner) Start(ctx context.Context) error {
	if !s.cache.WaitForCacheSync(ctx) {
		return fmt.Errorf("wait for registry-agent cache sync")
	}
	if err := s.podAnnotations.Refresh(ctx, true); err != nil {
		return err
	}
	if err := s.scan(ctx); err != nil {
		return err
	}
	s.state.complete.Store(true)
	log.FromContext(ctx).Info("registry-agent startup scan completed")
	<-ctx.Done()
	return nil
}

func (s *StartupScanner) scan(ctx context.Context) error {
	softwareFiles := newBlueFieldSoftwareFiles(s.files)
	if err := softwareFiles.ensureDirectories(); err != nil {
		return err
	}
	if err := softwareFiles.inventory.removeTemporary(); err != nil {
		return err
	}
	if err := softwareFiles.root.removeAllTemporary(); err != nil {
		return fmt.Errorf("remove stale BFB downloads: %w", err)
	}
	if err := softwareFiles.components.removeAllTemporary(); err != nil {
		return fmt.Errorf("remove stale component downloads: %w", err)
	}
	if err := softwareFiles.removeAllExtractionTemporary(); err != nil {
		return fmt.Errorf("remove stale extraction directories: %w", err)
	}
	for annotationKey, value := range s.podAnnotations.Annotations() {
		if _, ok := bfbregistry.UIDFromAnnotationKey(annotationKey); !ok {
			continue
		}
		annotation, err := bfbregistry.DecodeBFBAnnotation(value)
		if err == nil {
			if err := s.scanBFB(ctx, annotationKey, annotation); err != nil {
				return err
			}
			continue
		}
		softwareAnnotation, err := bfbregistry.DecodeBlueFieldSoftwareAnnotation(value)
		if err == nil {
			if err := s.scanBlueFieldSoftware(
				ctx,
				annotationKey,
				softwareAnnotation,
				softwareFiles,
			); err != nil {
				return err
			}
		}
	}
	if err := s.scanRegistryArtifactInventory(ctx, softwareFiles.inventory); err != nil {
		return err
	}
	return nil
}

// scanRegistryArtifactInventory removes owned artifacts whose resource no longer exists
// or has been recreated with a different UID.
func (s *StartupScanner) scanRegistryArtifactInventory(
	ctx context.Context,
	inventory *registryArtifactInventory,
) error {
	records, err := inventory.list()
	if err != nil {
		return err
	}
	protectedBFBPaths, err := liveBFBArtifactPaths(ctx, s.client, s.files)
	if err != nil {
		return err
	}
	for _, record := range records {
		key := types.NamespacedName{
			Namespace: record.Owner.Namespace,
			Name:      record.Owner.Name,
		}
		var live bool
		var getErr error
		switch record.Owner.Kind {
		case provisioningv1.BFBKind:
			bfb := &provisioningv1.BFB{}
			getErr = s.client.Get(ctx, key, bfb)
			live = getErr == nil && bfb.UID == record.Owner.UID
		case provisioningv1.BlueFieldKind:
			bfs := &provisioningv1.BlueFieldSoftware{}
			getErr = s.client.Get(ctx, key, bfs)
			live = getErr == nil && bfs.UID == record.Owner.UID
		}
		if getErr != nil && !apierrors.IsNotFound(getErr) {
			return fmt.Errorf("get inventoried %s %s: %w", record.Owner.Kind, key, getErr)
		}
		if live {
			continue
		}
		var protectedPaths map[string]struct{}
		if record.Owner.Kind == provisioningv1.BFBKind {
			protectedPaths = protectedBFBPaths
		}
		if err := inventory.releasePreserving(record, protectedPaths); err != nil {
			return fmt.Errorf("remove stale inventoried %s artifacts %s: %w",
				record.Owner.Kind, key, err)
		}
	}
	return nil
}

func (s *StartupScanner) scanBFB(
	ctx context.Context,
	annotationKey string,
	annotation *bfbregistry.BFBAnnotation,
) error {
	key := types.NamespacedName{Namespace: annotation.Namespace, Name: annotation.Name}
	bfb := &provisioningv1.BFB{}
	err := s.client.Get(ctx, key, bfb)
	live := err == nil && bfbregistry.AnnotationKey(bfb.UID) == annotationKey
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("get annotated BFB %s: %w", key, err)
	}
	if !live || annotation.State == bfbregistry.FileStateReleasing {
		return s.releaseBFB(ctx, annotationKey, annotation)
	}

	_, exists, err := s.files.stat(annotation.FileName)
	if err != nil {
		return fmt.Errorf("stat annotated BFB file %q: %w", annotation.FileName, err)
	}
	if !exists {
		return s.podAnnotations.Delete(ctx, annotationKey)
	}
	return nil
}

func (s *StartupScanner) scanBlueFieldSoftware(
	ctx context.Context,
	annotationKey string,
	annotation *bfbregistry.BlueFieldSoftwareAnnotation,
	files *blueFieldSoftwareFiles,
) error {
	key := types.NamespacedName{Namespace: annotation.Namespace, Name: annotation.Name}
	bfs := &provisioningv1.BlueFieldSoftware{}
	err := s.client.Get(ctx, key, bfs)
	live := err == nil && bfbregistry.AnnotationKey(bfs.UID) == annotationKey
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("get annotated BlueFieldSoftware %s: %w", key, err)
	}
	if !live || blueFieldSoftwareAnnotationReleasing(annotation) {
		return s.releaseBlueFieldSoftware(ctx, annotationKey, annotation, files)
	}

	for _, component := range annotation.Components {
		if component.State != bfbregistry.FileStateReady {
			continue
		}
		_, exists, err := files.statPath(component.Path)
		if err != nil {
			return fmt.Errorf("stat BlueFieldSoftware component %q: %w", component.Path, err)
		}
		if !exists {
			return s.podAnnotations.Delete(ctx, annotationKey)
		}
	}
	return nil
}

func (s *StartupScanner) releaseBFB(
	ctx context.Context,
	annotationKey string,
	annotation *bfbregistry.BFBAnnotation,
) error {
	if annotation.State != bfbregistry.FileStateReleasing {
		releasing := *annotation
		releasing.State = bfbregistry.FileStateReleasing
		releasing.Recoverable = false
		releasing.Message = ""
		value, err := releasing.Encode()
		if err != nil {
			return err
		}
		if err := s.podAnnotations.Set(ctx, annotationKey, value); err != nil {
			return err
		}
	}
	uid, ok := bfbregistry.UIDFromAnnotationKey(annotationKey)
	if !ok {
		return fmt.Errorf("invalid BFB annotation key %q", annotationKey)
	}
	protectedPaths, err := liveBFBArtifactPaths(ctx, s.client, s.files)
	if err != nil {
		return err
	}
	if err := newRegistryArtifactInventory(s.files).releaseUIDPreserving(
		uid,
		protectedPaths,
	); err != nil {
		return fmt.Errorf("remove inventoried BFB artifacts %q: %w", annotation.FileName, err)
	}
	if err := removeBFBArtifactsPreserving(
		s.files,
		annotation.FileName,
		protectedPaths,
	); err != nil {
		return fmt.Errorf("remove stale BFB artifacts %q: %w", annotation.FileName, err)
	}
	return s.podAnnotations.Delete(ctx, annotationKey)
}

func (s *StartupScanner) releaseBlueFieldSoftware(
	ctx context.Context,
	annotationKey string,
	annotation *bfbregistry.BlueFieldSoftwareAnnotation,
	files *blueFieldSoftwareFiles,
) error {
	if !blueFieldSoftwareAnnotationReleasing(annotation) {
		releasing := *annotation
		releasing.Components = make(
			map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus,
			len(annotation.Components),
		)
		for component, status := range annotation.Components {
			status.State = bfbregistry.FileStateReleasing
			status.Recoverable = false
			status.Message = ""
			releasing.Components[component] = status
		}
		value, err := releasing.Encode()
		if err != nil {
			return err
		}
		if err := s.podAnnotations.Set(ctx, annotationKey, value); err != nil {
			return err
		}
	}
	uid, ok := bfbregistry.UIDFromAnnotationKey(annotationKey)
	if !ok {
		return fmt.Errorf("invalid BlueFieldSoftware annotation key %q", annotationKey)
	}
	if err := files.inventory.releaseUID(uid); err != nil {
		return fmt.Errorf("remove inventoried BlueFieldSoftware artifacts %s/%s: %w",
			annotation.Namespace, annotation.Name, err)
	}
	if err := files.removeReportedArtifacts(annotation); err != nil {
		return fmt.Errorf("remove stale BlueFieldSoftware artifacts %s/%s: %w",
			annotation.Namespace, annotation.Name, err)
	}
	return s.podAnnotations.Delete(ctx, annotationKey)
}

func blueFieldSoftwareAnnotationReleasing(
	annotation *bfbregistry.BlueFieldSoftwareAnnotation,
) bool {
	if annotation == nil || len(annotation.Components) == 0 {
		return false
	}
	for _, status := range annotation.Components {
		if status.State != bfbregistry.FileStateReleasing {
			return false
		}
	}
	return true
}
