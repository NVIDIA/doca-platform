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
	"os"
	"path/filepath"
	"testing"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	butil "github.com/nvidia/doca-platform/internal/provisioning/controllers/bluefieldsoftware/util"
	"github.com/nvidia/doca-platform/pkg/conditions"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestNodeLocalDownloadingRejectsDifferentReplicaPaths(t *testing.T) {
	bfs := nodeLocalTestBlueFieldSoftware()
	replicas := []corev1.Pod{
		nodeLocalRegistryPod(t, "registry-b", bfs, readyBlueFieldSoftwareComponents(
			"/bfb/b-os.iso", "/bfb/components/b-cx9.bin", "/bfb/components/b-platform.fwpkg",
		)),
		nodeLocalRegistryPod(t, "registry-a", bfs, readyBlueFieldSoftwareComponents(
			"/bfb/a-os.iso", "/bfb/components/a-cx9.bin", "/bfb/components/a-platform.fwpkg",
		)),
	}

	state := &blueFieldSoftwareNodeLocalDownloadingState{
		bfs:             bfs,
		recorder:        record.NewFakeRecorder(10),
		servingReplicas: replicas,
	}
	err := state.Handle(context.Background(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "serving registry Pods report different paths")
	assert.Equal(t, provisioningv1.BlueFieldSoftwareDownloading, bfs.Status.Phase)
	assert.Empty(t, bfs.Status.DownloadedComponents.OsIso)
	assert.Empty(t, bfs.Status.DownloadedComponents.NicFw)
}

func TestNodeLocalDownloadingUsesCommonReplicaPaths(t *testing.T) {
	bfs := nodeLocalTestBlueFieldSoftware()
	components := readyBlueFieldSoftwareComponents(
		"/bfb/os.iso", "/bfb/components/cx9.bin", "/bfb/components/platform.fwpkg",
	)
	replicas := []corev1.Pod{
		nodeLocalRegistryPod(t, "registry-b", bfs, components),
		nodeLocalRegistryPod(t, "registry-a", bfs, components),
	}

	state := &blueFieldSoftwareNodeLocalDownloadingState{
		bfs:             bfs,
		recorder:        record.NewFakeRecorder(10),
		servingReplicas: replicas,
	}
	require.NoError(t, state.Handle(context.Background(), nil))
	assert.Equal(t, provisioningv1.BlueFieldSoftwareExtracting, bfs.Status.Phase)
	assert.Equal(t, "/bfb/os.iso", bfs.Status.DownloadedComponents.OsIso)
	assert.Equal(t, "/bfb/components/cx9.bin", bfs.Status.DownloadedComponents.NicFw)
	assert.Equal(t, "/bfb/components/platform.fwpkg",
		bfs.Status.DownloadedComponents.PlatformPldmFwBundle)
	require.NotNil(t, bfs.Status.Versions)
	assert.Equal(t, "82.48.1680", bfs.Status.Versions.EWNicFwVersion)
}

func TestNodeLocalDownloadingWaitsForEveryServingReplica(t *testing.T) {
	bfs := nodeLocalTestBlueFieldSoftware()
	replicas := []corev1.Pod{
		nodeLocalRegistryPod(t, "registry-a", bfs, readyBlueFieldSoftwareComponents(
			"/bfb/os.iso", "/bfb/components/cx9.bin", "/bfb/components/platform.fwpkg",
		)),
		{ObjectMeta: metav1.ObjectMeta{Name: "registry-b"}},
	}

	state := &blueFieldSoftwareNodeLocalDownloadingState{
		bfs:             bfs,
		recorder:        record.NewFakeRecorder(10),
		servingReplicas: replicas,
	}
	require.NoError(t, state.Handle(context.Background(), nil))

	assert.Equal(t, provisioningv1.BlueFieldSoftwareDownloading, bfs.Status.Phase)
	downloaded := conditions.Get(bfs, provisioningv1.BlueFieldSoftwareCondDownloaded)
	require.NotNil(t, downloaded)
	assert.Equal(t, string(conditions.ReasonPending), downloaded.Reason)
}

func TestNodeLocalDownloadingWaitsForRecoverableReplicaFailures(t *testing.T) {
	bfs := nodeLocalTestBlueFieldSoftware()
	failed := map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus{
		bfbregistry.BlueFieldSoftwareComponentOSISO: {
			State:       bfbregistry.FileStateFailed,
			Recoverable: true,
			Message:     "connection refused",
		},
	}
	replicas := []corev1.Pod{
		nodeLocalRegistryPod(t, "registry-a", bfs, failed),
		nodeLocalRegistryPod(t, "registry-b", bfs, failed),
	}

	state := &blueFieldSoftwareNodeLocalDownloadingState{
		bfs:             bfs,
		recorder:        record.NewFakeRecorder(10),
		servingReplicas: replicas,
	}
	require.NoError(t, state.Handle(context.Background(), nil))

	assert.Equal(t, provisioningv1.BlueFieldSoftwareDownloading, bfs.Status.Phase)
	downloaded := conditions.Get(bfs, provisioningv1.BlueFieldSoftwareCondDownloaded)
	require.NotNil(t, downloaded)
	assert.Equal(t, string(conditions.ReasonPending), downloaded.Reason)
}

func TestNodeLocalDownloadingReportsAnyTerminalReplicaFailure(t *testing.T) {
	bfs := nodeLocalTestBlueFieldSoftware()
	terminalFailure := map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus{
		bfbregistry.BlueFieldSoftwareComponentOSISO: {
			State:   bfbregistry.FileStateFailed,
			Message: "invalid image",
		},
	}
	replicas := []corev1.Pod{
		nodeLocalRegistryPod(t, "registry-a", bfs, terminalFailure),
		nodeLocalRegistryPod(t, "registry-b", bfs, readyBlueFieldSoftwareComponents(
			"/bfb/os.iso", "/bfb/components/cx9.bin", "/bfb/components/platform.fwpkg",
		)),
		{ObjectMeta: metav1.ObjectMeta{Name: "registry-c"}},
	}

	state := &blueFieldSoftwareNodeLocalDownloadingState{
		bfs:             bfs,
		recorder:        record.NewFakeRecorder(10),
		servingReplicas: replicas,
	}
	require.NoError(t, state.Handle(context.Background(), nil))

	assert.Equal(t, provisioningv1.BlueFieldSoftwareError, bfs.Status.Phase)
	downloaded := conditions.Get(bfs, provisioningv1.BlueFieldSoftwareCondDownloaded)
	require.NotNil(t, downloaded)
	assert.Equal(t, string(conditions.ReasonFailure), downloaded.Reason)
	assert.Contains(t, downloaded.Message, "registry-a: invalid image")
}

func TestNodeLocalReadyPreservesReplicaStatusWhenReportDisappears(t *testing.T) {
	bfs := nodeLocalTestBlueFieldSoftware()
	bfs.Status.Phase = provisioningv1.BlueFieldSoftwareReady
	bfs.Status.DownloadedComponents.OsIso = "/bfb/os.iso"
	bfs.Status.DownloadedComponents.NicFw = "/bfb/components/cx9.bin"
	bfs.Status.DownloadedComponents.PlatformPldmFwBundle = "/bfb/components/platform.fwpkg"
	bfs.Status.Versions = &provisioningv1.BluefieldSoftwareVersions{EWNicFwVersion: "82.48.1680"}

	state := &blueFieldSoftwareNodeLocalReadyState{
		bfs:             bfs,
		recorder:        record.NewFakeRecorder(10),
		servingReplicas: []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "registry-a"}}},
	}
	require.NoError(t, state.Handle(context.Background(), nil))

	assert.Equal(t, provisioningv1.BlueFieldSoftwareDownloading, bfs.Status.Phase)
	assert.Equal(t, "/bfb/os.iso", bfs.Status.DownloadedComponents.OsIso)
	assert.Equal(t, "/bfb/components/cx9.bin", bfs.Status.DownloadedComponents.NicFw)
	assert.Equal(t, "82.48.1680", bfs.Status.Versions.EWNicFwVersion)
	downloaded := conditions.Get(bfs, provisioningv1.BlueFieldSoftwareCondDownloaded)
	require.NotNil(t, downloaded)
	assert.Equal(t, metav1.ConditionUnknown, downloaded.Status)
	assert.Equal(t, string(conditions.ReasonPending), downloaded.Reason)
	extracted := conditions.Get(bfs, provisioningv1.BlueFieldSoftwareCondExtracted)
	require.NotNil(t, extracted)
	assert.Equal(t, metav1.ConditionFalse, extracted.Status)
	assert.Equal(t, string(conditions.ReasonPending), extracted.Reason)
}

// TestNodeLocalReadySetsExtracted checks that the Ready handler sets the Extracted milestone,
// which the Extracting handler leaves open in the reconcile that sets the Ready phase.
func TestNodeLocalReadySetsExtracted(t *testing.T) {
	bfs := nodeLocalTestBlueFieldSoftware()
	bfs.Status.Phase = provisioningv1.BlueFieldSoftwareReady
	bfs.Status.DownloadedComponents.OsIso = "/bfb/os.iso"
	bfs.Status.DownloadedComponents.NicFw = "/bfb/components/cx9.bin"
	bfs.Status.DownloadedComponents.PlatformPldmFwBundle = "/bfb/components/platform.fwpkg"
	bfs.Status.Versions = &provisioningv1.BluefieldSoftwareVersions{EWNicFwVersion: "82.48.1680"}
	replica := nodeLocalRegistryPod(t, "registry-a", bfs, readyBlueFieldSoftwareComponents(
		"/bfb/os.iso",
		"/bfb/components/cx9.bin",
		"/bfb/components/platform.fwpkg",
	))
	state := &blueFieldSoftwareNodeLocalReadyState{
		bfs:             bfs,
		recorder:        record.NewFakeRecorder(10),
		servingReplicas: []corev1.Pod{replica},
	}

	require.NoError(t, state.Handle(context.Background(), nil))

	assert.Equal(t, provisioningv1.BlueFieldSoftwareReady, bfs.Status.Phase)
	assert.True(t, conditions.IsTrue(bfs, provisioningv1.BlueFieldSoftwareCondExtracted))
}

func TestNodeLocalReadyReturnsToDownloadingWhenReplicaPathDiffersFromPublished(t *testing.T) {
	bfs := nodeLocalTestBlueFieldSoftware()
	bfs.Status.Phase = provisioningv1.BlueFieldSoftwareReady
	bfs.Status.DownloadedComponents.OsIso = "/bfb/os.iso"
	bfs.Status.DownloadedComponents.NicFw = "/bfb/components/published-cx9.bin"
	bfs.Status.DownloadedComponents.PlatformPldmFwBundle = "/bfb/components/platform.fwpkg"
	bfs.Status.Versions = &provisioningv1.BluefieldSoftwareVersions{EWNicFwVersion: "82.48.1680"}
	replica := nodeLocalRegistryPod(t, "registry-a", bfs, readyBlueFieldSoftwareComponents(
		"/bfb/os.iso",
		"/bfb/components/local-cx9.bin",
		"/bfb/components/platform.fwpkg",
	))
	state := &blueFieldSoftwareNodeLocalReadyState{
		bfs:             bfs,
		recorder:        record.NewFakeRecorder(10),
		servingReplicas: []corev1.Pod{replica},
	}

	require.NoError(t, state.Handle(context.Background(), nil))

	assert.Equal(t, provisioningv1.BlueFieldSoftwareDownloading, bfs.Status.Phase)
	assert.Equal(t, "/bfb/components/published-cx9.bin", bfs.Status.DownloadedComponents.NicFw)
	downloaded := conditions.Get(bfs, provisioningv1.BlueFieldSoftwareCondDownloaded)
	require.NotNil(t, downloaded)
	assert.Equal(t, metav1.ConditionUnknown, downloaded.Status)
	assert.Equal(t, string(conditions.ReasonPending), downloaded.Reason)
}

func TestNodeLocalDownloadingMarksMilestonesAwaitingDeletion(t *testing.T) {
	bfs := nodeLocalTestBlueFieldSoftware()
	now := metav1.Now()
	bfs.DeletionTimestamp = &now

	state := &blueFieldSoftwareNodeLocalDownloadingState{bfs: bfs}
	require.NoError(t, state.Handle(context.Background(), nil))

	assert.Equal(t, provisioningv1.BlueFieldSoftwareDeleting, bfs.Status.Phase)
	for _, conditionType := range []conditions.ConditionType{
		provisioningv1.BlueFieldSoftwareCondDownloaded,
		provisioningv1.BlueFieldSoftwareCondExtracted,
	} {
		condition := conditions.Get(bfs, conditionType)
		require.NotNil(t, condition)
		assert.Equal(t, metav1.ConditionFalse, condition.Status)
		assert.Equal(t, string(conditions.ReasonAwaitingDeletion), condition.Reason)
	}
}

func TestNodeLocalReadyMarksMilestonesAwaitingDeletion(t *testing.T) {
	bfs := nodeLocalTestBlueFieldSoftware()
	bfs.Status.Phase = provisioningv1.BlueFieldSoftwareReady
	now := metav1.Now()
	bfs.DeletionTimestamp = &now

	state := &blueFieldSoftwareNodeLocalReadyState{bfs: bfs}
	require.NoError(t, state.Handle(context.Background(), nil))

	assert.Equal(t, provisioningv1.BlueFieldSoftwareDeleting, bfs.Status.Phase)
	for _, conditionType := range []conditions.ConditionType{
		provisioningv1.BlueFieldSoftwareCondDownloaded,
		provisioningv1.BlueFieldSoftwareCondExtracted,
	} {
		condition := conditions.Get(bfs, conditionType)
		require.NotNil(t, condition)
		assert.Equal(t, metav1.ConditionFalse, condition.Status)
		assert.Equal(t, string(conditions.ReasonAwaitingDeletion), condition.Reason)
	}
}

func TestNodeLocalExtractingSkipsPlatformBundle(t *testing.T) {
	bfs := nodeLocalTestBlueFieldSoftware()
	bfs.Status.Phase = provisioningv1.BlueFieldSoftwareExtracting

	state := &blueFieldSoftwareExtractingState{
		bfs:      bfs,
		recorder: record.NewFakeRecorder(10),
		servingReplicas: []corev1.Pod{nodeLocalRegistryPod(
			t,
			"registry-a",
			bfs,
			readyBlueFieldSoftwareComponents(
				"/bfb/os.iso",
				"/bfb/components/cx9.bin",
				"/bfb/components/platform.fwpkg",
			),
		)},
		nodeLocal: true,
	}
	require.NoError(t, state.Handle(context.Background(), nil))
	assert.Equal(t, provisioningv1.BlueFieldSoftwareReady, bfs.Status.Phase)
}

func TestNodeLocalErrorCleansOnlyControllerOwnedArtifacts(t *testing.T) {
	defer withTestBFBBaseDir(t)()

	bfs := bfsInErrorWithDownloadedCondition(conditions.ReasonFailure, time.Now())
	bfs.Spec.PldmFwBundle = map[string]string{testPldmFwBundlePSID: testPldmFwBundleURL}
	dpuBundlePath := writeCompletedFwBundle(t, bfs)

	osISOUnit := componentInfo{
		URL:           bfs.Spec.OsIso,
		ComponentType: butil.ComponentTypeOSISO,
	}
	osISOPath := componentDestinationPath(osISOUnit.ComponentType, componentFileName(bfs, osISOUnit))
	require.NoError(t, os.MkdirAll(filepath.Dir(osISOPath), 0755))
	require.NoError(t, os.WriteFile(osISOPath, []byte("registry-owned OS ISO"), 0644))

	state := &blueFieldSoftwareErrorState{bfs: bfs, nodeLocal: true}
	require.NoError(t, state.Handle(context.Background(), nil))

	assert.FileExists(t, osISOPath)
	_, err := os.Stat(dpuBundlePath)
	assert.True(t, os.IsNotExist(err), "controller-owned DPU bundle should be removed")
}

func TestNodeLocalDeletingWaitsForReplicaRelease(t *testing.T) {
	bfs := nodeLocalTestBlueFieldSoftware()
	now := metav1.Now()
	bfs.DeletionTimestamp = &now
	bfs.Status.Phase = provisioningv1.BlueFieldSoftwareDeleting
	bfs.Finalizers = []string{provisioningv1.BlueFieldSoftwareFinalizer}
	replica := nodeLocalRegistryPod(t, "registry-a", bfs, readyBlueFieldSoftwareComponents(
		"/bfb/os.iso", "/bfb/components/cx9.bin", "/bfb/components/platform.fwpkg",
	))

	scheme := runtime.NewScheme()
	require.NoError(t, provisioningv1.AddToScheme(scheme))
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	state := &blueFieldSoftwareNodeLocalDeletingState{
		bfs:             bfs,
		recorder:        record.NewFakeRecorder(10),
		servingReplicas: []corev1.Pod{replica},
	}

	require.NoError(t, state.Handle(context.Background(), kubeClient))
	deleted := conditions.Get(bfs, provisioningv1.BlueFieldSoftwareCondDeleted)
	require.NotNil(t, deleted)
	assert.Equal(t, string(provisioningv1.BlueFieldSoftwareReasonReleasingFiles), deleted.Reason)
	assert.Contains(t, bfs.Finalizers, provisioningv1.BlueFieldSoftwareFinalizer)
	for _, conditionType := range []conditions.ConditionType{
		provisioningv1.BlueFieldSoftwareCondDownloaded,
		provisioningv1.BlueFieldSoftwareCondExtracted,
	} {
		condition := conditions.Get(bfs, conditionType)
		require.NotNil(t, condition)
		assert.Equal(t, metav1.ConditionFalse, condition.Status)
		assert.Equal(t, string(conditions.ReasonAwaitingDeletion), condition.Reason)
	}

	require.NoError(t, state.Handle(context.Background(), kubeClient))
	assert.Contains(t, bfs.Finalizers, provisioningv1.BlueFieldSoftwareFinalizer)

	state.servingReplicas = nil
	require.NoError(t, state.Handle(context.Background(), kubeClient))
	assert.NotContains(t, bfs.Finalizers, provisioningv1.BlueFieldSoftwareFinalizer)
	assert.Equal(t, metav1.ConditionTrue,
		conditions.Get(bfs, provisioningv1.BlueFieldSoftwareCondDeleted).Status)
}

func nodeLocalTestBlueFieldSoftware() *provisioningv1.BlueFieldSoftware {
	return &provisioningv1.BlueFieldSoftware{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant-a",
			Name:      "bf4",
			UID:       types.UID("bf4-uid"),
		},
		Spec: provisioningv1.BlueFieldSpec{
			OsIso:                "https://example.test/bf4-os-doca-bundle-3.3.0-1.iso",
			PlatformPldmFwBundle: ptr.To("https://example.test/platform.fwpkg"),
		},
		Status: provisioningv1.BlueFieldSoftwareStatus{
			Phase: provisioningv1.BlueFieldSoftwareDownloading,
		},
	}
}

func readyBlueFieldSoftwareComponents(
	osISOPath, nicFirmwarePath, platformBundlePath string,
) map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus {
	return map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus{
		bfbregistry.BlueFieldSoftwareComponentOSISO: {
			State: bfbregistry.FileStateReady,
			Path:  osISOPath,
		},
		bfbregistry.BlueFieldSoftwareComponentNicFw: {
			State:              bfbregistry.FileStateReady,
			Path:               nicFirmwarePath,
			Version:            "82.48.1680",
			PlatformBundlePath: platformBundlePath,
		},
	}
}

func nodeLocalRegistryPod(
	t *testing.T,
	name string,
	bfs *provisioningv1.BlueFieldSoftware,
	components map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus,
) corev1.Pod {
	t.Helper()
	annotation := &bfbregistry.BlueFieldSoftwareAnnotation{
		Kind:       provisioningv1.BlueFieldKind,
		Namespace:  bfs.Namespace,
		Name:       bfs.Name,
		Components: components,
	}
	value, err := annotation.Encode()
	require.NoError(t, err)
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Annotations: map[string]string{
				bfbregistry.AnnotationKey(bfs.UID): value,
			},
		},
	}
}
