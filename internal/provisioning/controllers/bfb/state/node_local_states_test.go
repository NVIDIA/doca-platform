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
	"testing"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	"github.com/nvidia/doca-platform/pkg/conditions"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func nodeLocalBFB(phase provisioningv1.BFBPhase) *provisioningv1.BFB {
	return &provisioningv1.BFB{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  "tenant-a",
			Name:       "bundle",
			UID:        types.UID("bfb-uid"),
			Finalizers: []string{provisioningv1.BFBFinalizer},
		},
		Spec: provisioningv1.BFBSpec{URL: "https://example.test/bundle.bfb"},
		Status: provisioningv1.BFBStatus{
			Phase:    phase,
			FileName: "bundle.bfb",
		},
	}
}

func replicaPod(
	t *testing.T,
	name string,
	bfb *provisioningv1.BFB,
	state bfbregistry.FileState,
	recoverable bool,
	versions *provisioningv1.BFBVersions,
) corev1.Pod {
	t.Helper()
	annotation := &bfbregistry.BFBAnnotation{
		Namespace:   bfb.Namespace,
		Name:        bfb.Name,
		FileName:    bfb.Status.FileName,
		State:       state,
		Recoverable: recoverable,
		Message:     "download failed",
		Versions:    versions,
	}
	value, err := annotation.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:        name,
		Annotations: map[string]string{bfbregistry.AnnotationKey(bfb.UID): value},
	}}
}

func TestNodeLocalDownloadingWaitsForEveryServingReplica(t *testing.T) {
	bfb := nodeLocalBFB(provisioningv1.BFBDownloading)
	versions := &provisioningv1.BFBVersions{BSP: "1", DOCA: "2", UEFI: "3", ATF: "4"}
	replicas := []corev1.Pod{
		replicaPod(t, "registry-a", bfb, bfbregistry.FileStateReady, false, versions),
		{ObjectMeta: metav1.ObjectMeta{Name: "registry-b"}},
		replicaPod(t, "registry-c", bfb, bfbregistry.FileStateFailed, false, nil),
	}
	state := &bfbNodeLocalDownloadingState{
		bfb:             bfb,
		recorder:        record.NewFakeRecorder(10),
		servingReplicas: replicas,
	}

	if err := state.Handle(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if bfb.Status.Phase != provisioningv1.BFBDownloading {
		t.Fatalf("expected Downloading, got %s", bfb.Status.Phase)
	}
	downloaded := conditions.Get(bfb, provisioningv1.BFBCondDownloaded)
	if downloaded == nil || downloaded.Reason != string(conditions.ReasonPending) {
		t.Fatalf("expected pending Downloaded condition, got %#v", downloaded)
	}
}

func TestNodeLocalDownloadingBecomesReadyWithStableVersions(t *testing.T) {
	bfb := nodeLocalBFB(provisioningv1.BFBDownloading)
	lowestVersions := &provisioningv1.BFBVersions{BSP: "lowest", DOCA: "2", UEFI: "3", ATF: "4"}
	otherVersions := &provisioningv1.BFBVersions{BSP: "other", DOCA: "2", UEFI: "3", ATF: "4"}
	replicas := []corev1.Pod{
		replicaPod(t, "registry-b", bfb, bfbregistry.FileStateReady, false, otherVersions),
		replicaPod(t, "registry-a", bfb, bfbregistry.FileStateReady, false, lowestVersions),
	}
	state := &bfbNodeLocalDownloadingState{
		bfb:             bfb,
		recorder:        record.NewFakeRecorder(10),
		servingReplicas: replicas,
	}

	if err := state.Handle(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if bfb.Status.Phase != provisioningv1.BFBReady {
		t.Fatalf("expected Ready, got %s", bfb.Status.Phase)
	}
	if bfb.Status.Versions.BSP != "lowest" {
		t.Fatalf("expected versions from lowest named Pod, got %#v", bfb.Status.Versions)
	}
}

func TestNodeLocalDownloadingUsesSpecVersions(t *testing.T) {
	bfb := nodeLocalBFB(provisioningv1.BFBDownloading)
	specVersions := &provisioningv1.BFBVersions{BSP: "spec", DOCA: "2", UEFI: "3", ATF: "4"}
	bfb.Spec.Versions = specVersions
	replicas := []corev1.Pod{
		replicaPod(t, "registry-a", bfb, bfbregistry.FileStateReady, false, nil),
	}
	state := &bfbNodeLocalDownloadingState{
		bfb:             bfb,
		recorder:        record.NewFakeRecorder(10),
		servingReplicas: replicas,
	}

	if err := state.Handle(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if bfb.Status.Versions.BSP != "spec" {
		t.Fatalf("expected spec versions, got %#v", bfb.Status.Versions)
	}
}

func TestNodeLocalDownloadingAggregatesFailures(t *testing.T) {
	tests := []struct {
		name           string
		ready          int
		recoverable    []bool
		expectedReason conditions.ConditionReason
	}{
		{
			name:           "all failures are recoverable",
			recoverable:    []bool{true, true},
			expectedReason: conditions.ReasonError,
		},
		{
			name:           "one failure is terminal",
			recoverable:    []bool{true, false},
			expectedReason: conditions.ReasonFailure,
		},
		{
			name:           "ready replica and terminal failure",
			ready:          1,
			recoverable:    []bool{false},
			expectedReason: conditions.ReasonFailure,
		},
		{
			name:           "ready replica and recoverable failure",
			ready:          1,
			recoverable:    []bool{true},
			expectedReason: conditions.ReasonError,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bfb := nodeLocalBFB(provisioningv1.BFBDownloading)
			pendingAt := metav1.NewTime(time.Now().Add(-7 * time.Hour))
			conditions.AddFalse(bfb, provisioningv1.BFBCondDownloaded,
				conditions.ReasonPending, "waiting for replicas")
			for i := range bfb.Status.Conditions {
				if bfb.Status.Conditions[i].Type == string(provisioningv1.BFBCondDownloaded) {
					bfb.Status.Conditions[i].LastTransitionTime = pendingAt
				}
			}
			replicas := make([]corev1.Pod, 0, len(test.recoverable))
			for i, recoverable := range test.recoverable {
				replicas = append(replicas, replicaPod(
					t,
					"registry-"+string(rune('a'+i)),
					bfb,
					bfbregistry.FileStateFailed,
					recoverable,
					nil,
				))
			}
			for i := 0; i < test.ready; i++ {
				replicas = append(replicas, replicaPod(
					t,
					"ready-"+string(rune('a'+i)),
					bfb,
					bfbregistry.FileStateReady,
					false,
					&provisioningv1.BFBVersions{},
				))
			}
			state := &bfbNodeLocalDownloadingState{
				bfb:             bfb,
				recorder:        record.NewFakeRecorder(10),
				servingReplicas: replicas,
			}

			if err := state.Handle(context.Background(), nil); err != nil {
				t.Fatal(err)
			}
			if bfb.Status.Phase != provisioningv1.BFBError {
				t.Fatalf("expected Error, got %s", bfb.Status.Phase)
			}
			downloaded := conditions.Get(bfb, provisioningv1.BFBCondDownloaded)
			if downloaded == nil || downloaded.Reason != string(test.expectedReason) {
				t.Fatalf("expected reason %s, got %#v", test.expectedReason, downloaded)
			}
			if test.expectedReason == conditions.ReasonError &&
				!downloaded.LastTransitionTime.After(pendingAt.Time) {
				t.Fatalf("first failure did not reset retry-window timestamp: %#v", downloaded)
			}
		})
	}
}

func TestNodeLocalDownloadingWaitsForRetryAcknowledgment(t *testing.T) {
	bfb := nodeLocalBFB(provisioningv1.BFBDownloading)
	conditions.AddFalse(bfb, provisioningv1.BFBCondDownloaded,
		conditions.ReasonRetryRequested, "retry requested")
	state := &bfbNodeLocalDownloadingState{
		bfb:      bfb,
		recorder: record.NewFakeRecorder(10),
		servingReplicas: []corev1.Pod{
			replicaPod(t, "registry-a", bfb, bfbregistry.FileStateReady, false,
				&provisioningv1.BFBVersions{}),
			replicaPod(t, "registry-b", bfb, bfbregistry.FileStateFailed, true, nil),
		},
	}

	if err := state.Handle(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	downloaded := conditions.Get(bfb, provisioningv1.BFBCondDownloaded)
	if bfb.Status.Phase != provisioningv1.BFBDownloading ||
		downloaded.Reason != string(conditions.ReasonRetryRequested) {
		t.Fatalf("retry authorization closed before acknowledgment: phase=%s condition=%#v",
			bfb.Status.Phase, downloaded)
	}

	state.servingReplicas[1] = replicaPod(
		t, "registry-b", bfb, bfbregistry.FileStateRetryAcknowledged, false, nil)
	if err := state.Handle(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	downloaded = conditions.Get(bfb, provisioningv1.BFBCondDownloaded)
	if bfb.Status.Phase != provisioningv1.BFBDownloading ||
		downloaded.Reason != string(conditions.ReasonRetrying) {
		t.Fatalf("retry was not started after acknowledgment: phase=%s condition=%#v",
			bfb.Status.Phase, downloaded)
	}

	retryWindowStart := downloaded.LastTransitionTime
	state.servingReplicas[1] = replicaPod(
		t, "registry-b", bfb, bfbregistry.FileStateFailed, true, nil)
	if err := state.Handle(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	downloaded = conditions.Get(bfb, provisioningv1.BFBCondDownloaded)
	if bfb.Status.Phase != provisioningv1.BFBError ||
		downloaded.Reason != string(conditions.ReasonError) {
		t.Fatalf("new attempt failure was not reported: phase=%s condition=%#v",
			bfb.Status.Phase, downloaded)
	}
	if !downloaded.LastTransitionTime.Equal(&retryWindowStart) {
		t.Fatalf("new attempt reset the retry window: before=%s after=%s",
			retryWindowStart, downloaded.LastTransitionTime)
	}
}

func TestNodeLocalDownloadingReportsTerminalFailureDuringRetryRequest(t *testing.T) {
	bfb := nodeLocalBFB(provisioningv1.BFBDownloading)
	conditions.AddFalse(bfb, provisioningv1.BFBCondDownloaded,
		conditions.ReasonRetryRequested, "retry requested")
	state := &bfbNodeLocalDownloadingState{
		bfb:      bfb,
		recorder: record.NewFakeRecorder(10),
		servingReplicas: []corev1.Pod{
			replicaPod(t, "registry-a", bfb,
				bfbregistry.FileStateRetryAcknowledged, false, nil),
			replicaPod(t, "registry-b", bfb, bfbregistry.FileStateFailed, false, nil),
		},
	}

	if err := state.Handle(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	downloaded := conditions.Get(bfb, provisioningv1.BFBCondDownloaded)
	if bfb.Status.Phase != provisioningv1.BFBError ||
		downloaded.Reason != string(conditions.ReasonFailure) {
		t.Fatalf("terminal failure was hidden by retry request: phase=%s condition=%#v",
			bfb.Status.Phase, downloaded)
	}
}

// TestNodeLocalDownloadingLeavesDownloadedToTheReadyHandler checks that the reconcile that
// moves the BFB to the Ready phase and sets its versions does not set Downloaded True, and
// that the Ready handler sets it on the next reconcile.
func TestNodeLocalDownloadingLeavesDownloadedToTheReadyHandler(t *testing.T) {
	bfb := nodeLocalBFB(provisioningv1.BFBDownloading)
	versions := &provisioningv1.BFBVersions{BSP: "1", DOCA: "2", UEFI: "3", ATF: "4"}
	replicas := []corev1.Pod{
		replicaPod(t, "registry-a", bfb, bfbregistry.FileStateReady, false, versions),
	}
	downloading := &bfbNodeLocalDownloadingState{
		bfb:             bfb,
		recorder:        record.NewFakeRecorder(10),
		servingReplicas: replicas,
	}

	if err := downloading.Handle(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if bfb.Status.Phase != provisioningv1.BFBReady {
		t.Fatalf("expected Ready, got %s", bfb.Status.Phase)
	}
	if bfb.Status.Versions != *versions {
		t.Fatalf("expected versions %#v, got %#v", *versions, bfb.Status.Versions)
	}
	if conditions.IsTrue(bfb, provisioningv1.BFBCondDownloaded) {
		t.Fatal("Downloaded must not be True in the reconcile that sets the Ready phase")
	}

	ready := &bfbNodeLocalReadyState{
		bfb:             bfb,
		recorder:        record.NewFakeRecorder(10),
		servingReplicas: replicas,
	}
	if err := ready.Handle(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if bfb.Status.Phase != provisioningv1.BFBReady {
		t.Fatalf("expected Ready, got %s", bfb.Status.Phase)
	}
	if !conditions.IsTrue(bfb, provisioningv1.BFBCondDownloaded) {
		t.Fatal("expected the Ready handler to set Downloaded True")
	}
}

func TestNodeLocalReadyHealsInitialized(t *testing.T) {
	bfb := nodeLocalBFB(provisioningv1.BFBReady)
	conditions.EnsureConditions(bfb, provisioningv1.BFBConditions)
	state := &bfbNodeLocalReadyState{
		bfb:      bfb,
		recorder: record.NewFakeRecorder(10),
		servingReplicas: []corev1.Pod{
			replicaPod(t, "registry-a", bfb, bfbregistry.FileStateReady, false, nil),
		},
	}

	if err := state.Handle(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	conditions.SetSummary(bfb, conditions.ExcludeFromSummary(provisioningv1.BFBCondDeleted))
	if !conditions.IsTrue(bfb, provisioningv1.BFBCondReady) {
		t.Fatalf("expected Ready True after a lost Initialized condition, got %#v", bfb.Status.Conditions)
	}
}

func TestNodeLocalReadyReturnsToDownloading(t *testing.T) {
	bfb := nodeLocalBFB(provisioningv1.BFBReady)
	conditions.AddTrue(bfb, provisioningv1.BFBCondInitialized)
	conditions.AddTrue(bfb, provisioningv1.BFBCondDownloaded)
	conditions.SetSummary(bfb, conditions.ExcludeFromSummary(provisioningv1.BFBCondDeleted))
	state := &bfbNodeLocalReadyState{
		bfb:             bfb,
		recorder:        record.NewFakeRecorder(10),
		servingReplicas: nil,
	}

	if err := state.Handle(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if bfb.Status.Phase != provisioningv1.BFBDownloading {
		t.Fatalf("expected Downloading, got %s", bfb.Status.Phase)
	}
	downloaded := conditions.Get(bfb, provisioningv1.BFBCondDownloaded)
	if downloaded == nil || downloaded.Status != metav1.ConditionFalse {
		t.Fatalf("expected false Downloaded condition, got %#v", downloaded)
	}
	conditions.SetSummary(bfb, conditions.ExcludeFromSummary(provisioningv1.BFBCondDeleted))
	ready := conditions.Get(bfb, provisioningv1.BFBCondReady)
	if ready == nil || ready.Status != metav1.ConditionFalse {
		t.Fatalf("expected false Ready condition, got %#v", ready)
	}
}

func TestNodeLocalDeletingWaitsForReplicaAnnotations(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := provisioningv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	bfb := nodeLocalBFB(provisioningv1.BFBDeleting)
	replica := replicaPod(t, "registry-a", bfb, bfbregistry.FileStateReady, false, nil)
	state := &bfbNodeLocalDeletingState{
		bfb:             bfb,
		servingReplicas: []corev1.Pod{replica},
	}

	if err := state.Handle(context.Background(), kubeClient); err != nil {
		t.Fatal(err)
	}
	deleted := conditions.Get(bfb, provisioningv1.BFBCondDeleted)
	if deleted == nil || deleted.Reason != string(provisioningv1.BFBReasonReleasingFiles) {
		t.Fatalf("expected ReleasingFiles, got %#v", deleted)
	}
	if len(bfb.Finalizers) == 0 {
		t.Fatal("finalizer was removed before replicas released the file")
	}
	downloaded := conditions.Get(bfb, provisioningv1.BFBCondDownloaded)
	if downloaded == nil ||
		downloaded.Status != metav1.ConditionFalse ||
		downloaded.Reason != string(conditions.ReasonAwaitingDeletion) {
		t.Fatalf("expected Downloaded AwaitingDeletion, got %#v", downloaded)
	}

	if err := state.Handle(context.Background(), kubeClient); err != nil {
		t.Fatal(err)
	}
	if len(bfb.Finalizers) == 0 {
		t.Fatal("finalizer was removed while a serving replica still had the annotation")
	}

	state.servingReplicas[0].Annotations = nil
	if err := state.Handle(context.Background(), kubeClient); err != nil {
		t.Fatal(err)
	}
	if len(bfb.Finalizers) != 0 {
		t.Fatalf("finalizer was not removed: %v", bfb.Finalizers)
	}
	deleted = conditions.Get(bfb, provisioningv1.BFBCondDeleted)
	if deleted == nil || deleted.Status != metav1.ConditionTrue {
		t.Fatalf("expected successful deletion, got %#v", deleted)
	}
}
