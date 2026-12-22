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
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	"github.com/nvidia/doca-platform/pkg/conditions"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type downloadFunc func(context.Context, string, string) error

func (f downloadFunc) Download(ctx context.Context, source, destination string) error {
	return f(ctx, source, destination)
}

type removeErrorFileSystem struct {
	FileSystem
	err error
}

func (f removeErrorFileSystem) Remove(string) error {
	return f.err
}

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := provisioningv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func testObjects() (*corev1.Pod, *provisioningv1.BFB) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "dpf-operator-system",
		Name:      "bfb-registry-node-a",
	}}
	fileName := "bundle.bfb"
	bfb := &provisioningv1.BFB{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant-a",
			Name:      "bundle",
			UID:       types.UID("bfb-uid"),
		},
		Spec: provisioningv1.BFBSpec{
			URL:      "https://example.test/bundle.bfb",
			FileName: &fileName,
			Versions: &provisioningv1.BFBVersions{BSP: "1", DOCA: "2", UEFI: "3", ATF: "4"},
		},
		Status: provisioningv1.BFBStatus{
			FileName: fileName,
			Phase:    provisioningv1.BFBDownloading,
		},
	}
	return pod, bfb
}

func newTestReconciler(
	t *testing.T,
	objects []client.Object,
	downloader Downloader,
) (*BFBReconciler, client.Client, *PodAnnotationStore, string) {
	t.Helper()
	kubeClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build()
	podObject := objects[0].(*corev1.Pod)
	podAnnotations := NewPodAnnotationStore(kubeClient, client.ObjectKeyFromObject(podObject))
	if err := podAnnotations.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files := NewFileStore(dir)
	startup := &StartupState{}
	startup.complete.Store(true)
	reconciler := NewBFBReconciler(kubeClient, files, podAnnotations, startup, downloader)
	return reconciler, kubeClient, podAnnotations, dir
}

func reconcileRequest(bfb *provisioningv1.BFB) ctrl.Request {
	return ctrl.Request{NamespacedName: client.ObjectKeyFromObject(bfb)}
}

func annotationFromPod(
	t *testing.T,
	podAnnotations *PodAnnotationStore,
	uid types.UID,
) *bfbregistry.BFBAnnotation {
	t.Helper()
	value, ok := podAnnotations.Value(bfbregistry.AnnotationKey(uid))
	if !ok {
		return nil
	}
	annotation, err := bfbregistry.DecodeBFBAnnotation(value)
	if err != nil {
		t.Fatal(err)
	}
	return annotation
}

func TestReconcilePublishesExistingFile(t *testing.T) {
	podObject, bfb := testObjects()
	var downloads atomic.Int32
	reconciler, _, pod, dir := newTestReconciler(t, []client.Object{podObject, bfb},
		downloadFunc(func(context.Context, string, string) error {
			downloads.Add(1)
			return nil
		}))
	content := []byte("existing BFB")
	if err := os.WriteFile(filepath.Join(dir, bfb.Status.FileName), content, 0644); err != nil {
		t.Fatal(err)
	}

	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
		t.Fatal(err)
	}
	annotation := annotationFromPod(t, pod, bfb.UID)
	if annotation == nil || annotation.State != bfbregistry.FileStateReady {
		t.Fatalf("expected ready annotation, got %#v", annotation)
	}
	if annotation.Size != int64(len(content)) || annotation.Versions.BSP != "1" {
		t.Fatalf("unexpected annotation: %#v", annotation)
	}
	if downloads.Load() != 0 {
		t.Fatalf("existing file triggered %d downloads", downloads.Load())
	}
	inventory, exists, err := reconciler.inventory.load(bfb.UID)
	if err != nil {
		t.Fatal(err)
	}
	if !exists || inventory.Owner.Kind != provisioningv1.BFBKind ||
		len(inventory.Artifacts) != 1 {
		t.Fatalf("existing BFB was not migrated into inventory: %#v", inventory)
	}
}

func TestReconcileDownloadsToTemporaryFileAndPublishes(t *testing.T) {
	podObject, bfb := testObjects()
	reconciler, _, pod, dir := newTestReconciler(t, []client.Object{podObject, bfb},
		downloadFunc(func(_ context.Context, _ string, destination string) error {
			return os.WriteFile(destination, []byte("downloaded BFB"), 0600)
		}))

	deadline := time.Now().Add(2 * time.Second)
	for annotationFromPod(t, pod, bfb.UID) == nil && time.Now().Before(deadline) {
		if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	annotation := annotationFromPod(t, pod, bfb.UID)
	if annotation == nil || annotation.State != bfbregistry.FileStateReady {
		t.Fatalf("expected ready annotation, got %#v", annotation)
	}
	data, err := os.ReadFile(filepath.Join(dir, bfb.Status.FileName))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "downloaded BFB" {
		t.Fatalf("unexpected final file %q", data)
	}
	matches, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("temporary files remain: %v", matches)
	}
	inventory, exists, err := reconciler.inventory.load(bfb.UID)
	if err != nil {
		t.Fatal(err)
	}
	if !exists || inventory.Owner.Kind != provisioningv1.BFBKind ||
		len(inventory.Artifacts) != 1 ||
		inventory.Artifacts[0].Path != filepath.Join(dir, bfb.Status.FileName) {
		t.Fatalf("unexpected BFB artifact inventory: %#v", inventory)
	}
}

func TestReconcileRedownloadsDeletedFile(t *testing.T) {
	podObject, bfb := testObjects()
	bfb.Status.Phase = provisioningv1.BFBReady
	var downloads atomic.Int32
	reconciler, _, pod, dir := newTestReconciler(t, []client.Object{podObject, bfb},
		downloadFunc(func(_ context.Context, _ string, destination string) error {
			downloads.Add(1)
			return os.WriteFile(destination, []byte("redownloaded BFB"), 0600)
		}))
	finalPath := filepath.Join(dir, bfb.Status.FileName)
	if err := os.WriteFile(finalPath, []byte("original BFB"), 0644); err != nil {
		t.Fatal(err)
	}

	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
		t.Fatal(err)
	}
	if annotation := annotationFromPod(t, pod, bfb.UID); annotation == nil ||
		annotation.State != bfbregistry.FileStateReady {
		t.Fatalf("expected initial ready annotation, got %#v", annotation)
	}

	if err := os.Remove(finalPath); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
		t.Fatal(err)
	}
	if annotation := annotationFromPod(t, pod, bfb.UID); annotation != nil {
		t.Fatalf("annotation was not removed after file deletion: %#v", annotation)
	}
	if downloads.Load() != 0 {
		t.Fatalf("download started before stale annotation was removed")
	}

	deadline := time.Now().Add(2 * time.Second)
	for annotationFromPod(t, pod, bfb.UID) == nil && time.Now().Before(deadline) {
		if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	annotation := annotationFromPod(t, pod, bfb.UID)
	if annotation == nil || annotation.State != bfbregistry.FileStateReady {
		t.Fatalf("expected ready annotation after re-download, got %#v", annotation)
	}
	if downloads.Load() != 1 {
		t.Fatalf("downloads = %d, want 1", downloads.Load())
	}
	content, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "redownloaded BFB" {
		t.Fatalf("unexpected final file %q", content)
	}
	matches, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("temporary files remain: %v", matches)
	}
}

func TestReconcileReportsRecoverableFailureAfterRetryBudget(t *testing.T) {
	podObject, bfb := testObjects()
	var attempts atomic.Int32
	reconciler, _, pod, _ := newTestReconciler(t, []client.Object{podObject, bfb},
		downloadFunc(func(context.Context, string, string) error {
			attempts.Add(1)
			return &url.Error{Op: "Get", URL: bfb.Spec.URL, Err: errors.New("connection refused")}
		}))

	deadline := time.Now().Add(2 * time.Second)
	var annotation *bfbregistry.BFBAnnotation
	for time.Now().Before(deadline) {
		if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
			t.Fatal(err)
		}
		annotation = annotationFromPod(t, pod, bfb.UID)
		if annotation != nil && annotation.State == bfbregistry.FileStateFailed {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if annotation == nil || !annotation.Recoverable || annotation.Message == "" {
		t.Fatalf("expected recoverable failed annotation, got %#v", annotation)
	}
	if attempts.Load() != maxDownloadAttempts {
		t.Fatalf("expected %d attempts, got %d", maxDownloadAttempts, attempts.Load())
	}
}

func TestReconcileReportsTerminalVersionFailure(t *testing.T) {
	podObject, bfb := testObjects()
	bfb.Spec.Versions = nil
	reconciler, _, pod, dir := newTestReconciler(t, []client.Object{podObject, bfb},
		downloadFunc(func(context.Context, string, string) error { return nil }))
	reconciler.version = func(string) (*provisioningv1.BFBVersions, error) {
		return nil, errors.New("invalid BFB")
	}
	if err := os.WriteFile(filepath.Join(dir, bfb.Status.FileName), []byte("invalid"), 0644); err != nil {
		t.Fatal(err)
	}

	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
		t.Fatal(err)
	}
	annotation := annotationFromPod(t, pod, bfb.UID)
	if annotation == nil || annotation.State != bfbregistry.FileStateFailed {
		t.Fatalf("expected failed annotation, got %#v", annotation)
	}
	if annotation.Recoverable {
		t.Fatalf("expected terminal failure, got %#v", annotation)
	}
	if annotation.Message == "" {
		t.Fatalf("expected failure message, got %#v", annotation)
	}
}

func TestReconcileRecoversWhenFileDisappearsDuringVersionExtraction(t *testing.T) {
	podObject, bfb := testObjects()
	bfb.Spec.Versions = nil
	var downloads atomic.Int32
	reconciler, _, pod, dir := newTestReconciler(t, []client.Object{podObject, bfb},
		downloadFunc(func(_ context.Context, _ string, destination string) error {
			downloads.Add(1)
			return os.WriteFile(destination, []byte("downloaded BFB"), 0600)
		}))
	var removed atomic.Bool
	reconciler.version = func(path string) (*provisioningv1.BFBVersions, error) {
		if removed.CompareAndSwap(false, true) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			return nil, os.ErrNotExist
		}
		return &provisioningv1.BFBVersions{}, nil
	}
	if err := os.WriteFile(filepath.Join(dir, bfb.Status.FileName), []byte("BFB"), 0644); err != nil {
		t.Fatal(err)
	}

	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
		t.Fatal(err)
	}
	if annotation := annotationFromPod(t, pod, bfb.UID); annotation != nil {
		t.Fatalf("missing file was reported as a terminal failure: %#v", annotation)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
			t.Fatal(err)
		}
		annotation := annotationFromPod(t, pod, bfb.UID)
		if annotation != nil && annotation.State == bfbregistry.FileStateReady {
			break
		}
		time.Sleep(time.Millisecond)
	}
	annotation := annotationFromPod(t, pod, bfb.UID)
	if annotation == nil || annotation.State != bfbregistry.FileStateReady {
		t.Fatalf("BFB did not recover: %#v", annotation)
	}
	if downloads.Load() != 1 {
		t.Fatalf("downloads = %d, want 1", downloads.Load())
	}
}

func TestReconcileRetriesAfterBFBLeavesError(t *testing.T) {
	podObject, bfb := testObjects()
	var attempts atomic.Int32
	fail := atomic.Bool{}
	fail.Store(true)
	reconciler, kubeClient, pod, _ := newTestReconciler(t, []client.Object{podObject, bfb},
		downloadFunc(func(_ context.Context, _ string, destination string) error {
			attempts.Add(1)
			if fail.Load() {
				return &url.Error{Op: "Get", URL: bfb.Spec.URL, Err: errors.New("connection refused")}
			}
			return os.WriteFile(destination, []byte("downloaded BFB"), 0600)
		}))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
			t.Fatal(err)
		}
		annotation := annotationFromPod(t, pod, bfb.UID)
		if annotation != nil && annotation.State == bfbregistry.FileStateFailed {
			break
		}
		time.Sleep(time.Millisecond)
	}

	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
		t.Fatal(err)
	}
	if task := reconciler.tasks.get(bfb.UID); task == nil || !task.exhausted {
		t.Fatalf("exhausted task restarted before the BFB controller authorized a retry: %#v", task)
	}
	if attempts.Load() != maxDownloadAttempts {
		t.Fatalf("attempts = %d before retry authorization, want %d", attempts.Load(), maxDownloadAttempts)
	}

	current := &provisioningv1.BFB{}
	if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(bfb), current); err != nil {
		t.Fatal(err)
	}
	current.Status.Phase = provisioningv1.BFBDownloading
	conditions.AddFalse(current, provisioningv1.BFBCondDownloaded,
		conditions.ReasonRetryRequested, "retry requested")
	if err := kubeClient.Update(context.Background(), current); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
		t.Fatal(err)
	}
	annotation := annotationFromPod(t, pod, bfb.UID)
	if annotation == nil || annotation.State != bfbregistry.FileStateRetryAcknowledged {
		t.Fatalf("expected retry acknowledgment, got %#v", annotation)
	}
	if task := reconciler.tasks.get(bfb.UID); task == nil || !task.exhausted {
		t.Fatalf("task restarted before the controller accepted the acknowledgment: %#v", task)
	}

	fail.Store(false)
	conditions.AddFalse(current, provisioningv1.BFBCondDownloaded,
		conditions.ReasonRetrying, "retrying")
	if err := kubeClient.Update(context.Background(), current); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
			t.Fatal(err)
		}
		annotation := annotationFromPod(t, pod, bfb.UID)
		if annotation != nil && annotation.State == bfbregistry.FileStateReady {
			break
		}
		time.Sleep(time.Millisecond)
	}

	annotation = annotationFromPod(t, pod, bfb.UID)
	if annotation == nil || annotation.State != bfbregistry.FileStateReady {
		t.Fatalf("expected ready annotation after Error recovery, got %#v", annotation)
	}
	if attempts.Load() != maxDownloadAttempts+1 {
		t.Fatalf("expected %d attempts, got %d", maxDownloadAttempts+1, attempts.Load())
	}
}

func TestReconcileRestartsAcknowledgedDownloadAfterReplicaReturns(t *testing.T) {
	tests := []struct {
		name          string
		phase         provisioningv1.BFBPhase
		reason        conditions.ConditionReason
		wantRestarted bool
	}{
		{
			name:          "BFB is ready",
			phase:         provisioningv1.BFBReady,
			wantRestarted: true,
		},
		{
			name:          "controller detected returning replica",
			phase:         provisioningv1.BFBDownloading,
			reason:        conditions.ReasonError,
			wantRestarted: true,
		},
		{
			name:          "normal retry is still collecting acknowledgments",
			phase:         provisioningv1.BFBDownloading,
			reason:        conditions.ReasonRetryRequested,
			wantRestarted: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			podObject, bfb := testObjects()
			bfb.Status.Phase = tt.phase
			if tt.reason != "" {
				conditions.AddFalse(bfb, provisioningv1.BFBCondDownloaded, tt.reason, "test")
			}
			acknowledged := &bfbregistry.BFBAnnotation{
				Namespace: bfb.Namespace,
				Name:      bfb.Name,
				FileName:  bfb.Status.FileName,
				State:     bfbregistry.FileStateRetryAcknowledged,
			}
			value, err := acknowledged.Encode()
			if err != nil {
				t.Fatal(err)
			}
			podObject.Annotations = map[string]string{bfbregistry.AnnotationKey(bfb.UID): value}

			downloaded := make(chan struct{})
			reconciler, _, pod, _ := newTestReconciler(t, []client.Object{podObject, bfb},
				downloadFunc(func(_ context.Context, _ string, destination string) error {
					defer close(downloaded)
					return os.WriteFile(destination, []byte("downloaded BFB"), 0600)
				}))
			reconciler.tasks.tasks[bfb.UID] = &downloadTask{
				uid:         bfb.UID,
				resource:    client.ObjectKeyFromObject(bfb),
				fileName:    bfb.Status.FileName,
				url:         bfb.Spec.URL,
				exhausted:   true,
				recoverable: true,
			}

			if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
				t.Fatal(err)
			}
			task := reconciler.tasks.get(bfb.UID)
			if task == nil {
				t.Fatal("download task was removed")
			}
			wantExhausted := !tt.wantRestarted
			if task.exhausted != wantExhausted {
				t.Fatalf("task exhausted = %t, want %t", task.exhausted, wantExhausted)
			}
			annotation := annotationFromPod(t, pod, bfb.UID)
			if tt.wantRestarted {
				if annotation != nil {
					t.Fatalf("retry acknowledgment was not removed: %#v", annotation)
				}
				<-downloaded
				return
			}
			if annotation == nil || annotation.State != bfbregistry.FileStateRetryAcknowledged {
				t.Fatalf("retry acknowledgment changed before authorization: %#v", annotation)
			}
		})
	}
}

func TestReconcileRetriesRecoverableCatchUpWhileBFBReady(t *testing.T) {
	podObject, bfb := testObjects()
	bfb.Status.Phase = provisioningv1.BFBReady
	var attempts atomic.Int32
	fail := atomic.Bool{}
	fail.Store(true)
	reconciler, _, pod, _ := newTestReconciler(t, []client.Object{podObject, bfb},
		downloadFunc(func(_ context.Context, _ string, destination string) error {
			attempts.Add(1)
			if fail.Load() {
				return &url.Error{
					Op:  "Get",
					URL: bfb.Spec.URL,
					Err: errors.New("connection refused"),
				}
			}
			return os.WriteFile(destination, []byte("downloaded BFB"), 0600)
		}))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
			t.Fatal(err)
		}
		annotation := annotationFromPod(t, pod, bfb.UID)
		if annotation != nil && annotation.State == bfbregistry.FileStateFailed {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if attempts.Load() != maxDownloadAttempts {
		t.Fatalf("attempts = %d before catch-up retry, want %d", attempts.Load(), maxDownloadAttempts)
	}

	fail.Store(false)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
			t.Fatal(err)
		}
		annotation := annotationFromPod(t, pod, bfb.UID)
		if annotation != nil && annotation.State == bfbregistry.FileStateReady {
			break
		}
		time.Sleep(time.Millisecond)
	}

	annotation := annotationFromPod(t, pod, bfb.UID)
	if annotation == nil || annotation.State != bfbregistry.FileStateReady {
		t.Fatalf("expected ready annotation after catch-up retry, got %#v", annotation)
	}
	if attempts.Load() != maxDownloadAttempts+1 {
		t.Fatalf("attempts = %d after catch-up, want %d", attempts.Load(), maxDownloadAttempts+1)
	}
}

func TestReconcileNotFoundRemovesOnlyMatchingRegistryAnnotation(t *testing.T) {
	podObject, bfb := testObjects()
	annotation := &bfbregistry.BFBAnnotation{
		Namespace: bfb.Namespace,
		Name:      bfb.Name,
		FileName:  bfb.Status.FileName,
		State:     bfbregistry.FileStateReady,
	}
	value, err := annotation.Encode()
	if err != nil {
		t.Fatal(err)
	}
	annotationKey := bfbregistry.AnnotationKey(bfb.UID)
	podObject.Annotations = map[string]string{
		annotationKey:           value,
		"example.com/unrelated": value,
	}
	reconciler, _, pod, dir := newTestReconciler(t, []client.Object{podObject},
		downloadFunc(func(context.Context, string, string) error { return nil }))
	path := filepath.Join(dir, bfb.Status.FileName)
	if err := os.WriteFile(path, []byte("BFB"), 0644); err != nil {
		t.Fatal(err)
	}

	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
		t.Fatal(err)
	}
	if _, exists := pod.Value(annotationKey); exists {
		t.Fatal("annotation of deleted BFB was not removed")
	}
	if _, exists := pod.Value("example.com/unrelated"); !exists {
		t.Fatal("unrelated annotation was removed")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file of deleted BFB was not removed: %v", err)
	}
}

func TestReconcileNotFoundRemovesInventoriedBFBWithoutAnnotation(t *testing.T) {
	podObject, bfb := testObjects()
	reconciler, _, pod, dir := newTestReconciler(t, []client.Object{podObject},
		downloadFunc(func(context.Context, string, string) error { return nil }))
	path := filepath.Join(dir, bfb.Status.FileName)
	if err := os.WriteFile(path, []byte("BFB"), 0o644); err != nil {
		t.Fatal(err)
	}
	owner := newRegistryArtifactOwner(provisioningv1.BFBKind, bfb)
	if err := reconciler.inventory.recordFile(owner, "bfb", path); err != nil {
		t.Fatal(err)
	}

	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("inventoried BFB was not removed: %v", err)
	}
	if _, exists, err := reconciler.inventory.load(bfb.UID); err != nil || exists {
		t.Fatalf("BFB inventory still exists: exists=%t err=%v", exists, err)
	}
	if annotation := annotationFromPod(t, pod, bfb.UID); annotation != nil {
		t.Fatalf("unexpected BFB annotation: %#v", annotation)
	}
}

func TestReconcileNotFoundPreservesFileOwnedByLiveBFB(t *testing.T) {
	podObject, deleted := testObjects()
	replacement := deleted.DeepCopy()
	replacement.Name = "replacement"
	replacement.UID = types.UID("replacement-uid")
	annotation := &bfbregistry.BFBAnnotation{
		Namespace: deleted.Namespace,
		Name:      deleted.Name,
		FileName:  deleted.Status.FileName,
		State:     bfbregistry.FileStateReady,
	}
	value, err := annotation.Encode()
	if err != nil {
		t.Fatal(err)
	}
	annotationKey := bfbregistry.AnnotationKey(deleted.UID)
	podObject.Annotations = map[string]string{annotationKey: value}

	reconciler, _, pod, dir := newTestReconciler(
		t,
		[]client.Object{podObject, replacement},
		downloadFunc(func(context.Context, string, string) error { return nil }),
	)
	path := filepath.Join(dir, deleted.Status.FileName)
	if err := os.WriteFile(path, []byte("BFB"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, bfb := range []*provisioningv1.BFB{deleted, replacement} {
		owner := newRegistryArtifactOwner(provisioningv1.BFBKind, bfb)
		if err := reconciler.inventory.recordFile(owner, "bfb", path); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(deleted)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file owned by live BFB was removed: %v", err)
	}
	if _, exists, err := reconciler.inventory.load(deleted.UID); err != nil || exists {
		t.Fatalf("deleted BFB inventory remains: exists=%t err=%v", exists, err)
	}
	if _, exists, err := reconciler.inventory.load(replacement.UID); err != nil || !exists {
		t.Fatalf("live BFB inventory missing: exists=%t err=%v", exists, err)
	}
	if _, exists := pod.Value(annotationKey); exists {
		t.Fatal("deleted BFB annotation remains")
	}
}

func TestReconcileDeletesOnlyAfterReleasingFiles(t *testing.T) {
	podObject, bfb := testObjects()
	now := metav1.Now()
	bfb.DeletionTimestamp = &now
	bfb.Finalizers = []string{provisioningv1.BFBFinalizer}
	ready := &bfbregistry.BFBAnnotation{
		Namespace: bfb.Namespace,
		Name:      bfb.Name,
		FileName:  bfb.Status.FileName,
		State:     bfbregistry.FileStateReady,
	}
	value, err := ready.Encode()
	if err != nil {
		t.Fatal(err)
	}
	podObject.Annotations = map[string]string{bfbregistry.AnnotationKey(bfb.UID): value}
	reconciler, kubeClient, pod, dir := newTestReconciler(t, []client.Object{podObject, bfb},
		downloadFunc(func(context.Context, string, string) error { return nil }))
	path := filepath.Join(dir, bfb.Status.FileName)
	if err := os.WriteFile(path, []byte("BFB"), 0644); err != nil {
		t.Fatal(err)
	}

	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file removed before ReleasingFiles: %v", err)
	}

	current := &provisioningv1.BFB{}
	if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(bfb), current); err != nil {
		t.Fatal(err)
	}
	conditions.AddFalse(current, provisioningv1.BFBCondDeleted,
		provisioningv1.BFBReasonReleasingFiles, "release local files")
	if err := kubeClient.Update(context.Background(), current); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file was not removed: %v", err)
	}
	if annotationFromPod(t, pod, bfb.UID) != nil {
		t.Fatal("annotation was not removed")
	}
}

func TestReconcileKeepsReleasingAnnotationWhenCleanupFails(t *testing.T) {
	podObject, bfb := testObjects()
	now := metav1.Now()
	bfb.DeletionTimestamp = &now
	bfb.Finalizers = []string{provisioningv1.BFBFinalizer}
	conditions.AddFalse(bfb, provisioningv1.BFBCondDeleted,
		provisioningv1.BFBReasonReleasingFiles, "release local files")
	ready := &bfbregistry.BFBAnnotation{
		Namespace: bfb.Namespace,
		Name:      bfb.Name,
		FileName:  bfb.Status.FileName,
		State:     bfbregistry.FileStateReady,
	}
	value, err := ready.Encode()
	if err != nil {
		t.Fatal(err)
	}
	podObject.Annotations = map[string]string{bfbregistry.AnnotationKey(bfb.UID): value}
	reconciler, _, pod, dir := newTestReconciler(t, []client.Object{podObject, bfb},
		downloadFunc(func(context.Context, string, string) error { return nil }))
	path := filepath.Join(dir, bfb.Status.FileName)
	if err := os.WriteFile(path, []byte("BFB"), 0644); err != nil {
		t.Fatal(err)
	}

	removeErr := errors.New("injected remove failure")
	reconciler.files = newFileStore(dir, removeErrorFileSystem{
		FileSystem: osFileSystem{},
		err:        removeErr,
	})
	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); !errors.Is(err, removeErr) {
		t.Fatalf("cleanup error = %v, want %v", err, removeErr)
	}
	annotation := annotationFromPod(t, pod, bfb.UID)
	if annotation == nil || annotation.State != bfbregistry.FileStateReleasing {
		t.Fatalf("cleanup inventory was not retained as releasing: %#v", annotation)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file changed after cleanup failure: %v", err)
	}

	reconciler.files = NewFileStore(dir)
	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
		t.Fatal(err)
	}
	if annotationFromPod(t, pod, bfb.UID) != nil {
		t.Fatal("releasing annotation was not removed after cleanup succeeded")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file was not removed after retry: %v", err)
	}
}

func TestReconcileWaitsForCanceledDownloadBeforeCleanup(t *testing.T) {
	podObject, bfb := testObjects()
	bfb.Finalizers = []string{provisioningv1.BFBFinalizer}
	started := make(chan struct{})
	release := make(chan struct{})
	testAborted := make(chan struct{})
	t.Cleanup(func() { close(testAborted) })
	reconciler, kubeClient, _, dir := newTestReconciler(t, []client.Object{podObject, bfb},
		downloadFunc(func(ctx context.Context, _ string, destination string) error {
			close(started)
			select {
			case <-ctx.Done():
			case <-testAborted:
				return context.Canceled
			}
			select {
			case <-release:
			case <-testAborted:
				return context.Canceled
			}
			if err := os.WriteFile(destination, []byte("late temporary data"), 0600); err != nil {
				return err
			}
			return ctx.Err()
		}))

	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("download did not start")
	}

	current := &provisioningv1.BFB{}
	if err := kubeClient.Get(context.Background(), client.ObjectKeyFromObject(bfb), current); err != nil {
		t.Fatal(err)
	}
	conditions.AddFalse(current, provisioningv1.BFBCondDeleted,
		provisioningv1.BFBReasonReleasingFiles, "release local files")
	if err := kubeClient.Update(context.Background(), current); err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Delete(context.Background(), current); err != nil {
		t.Fatal(err)
	}

	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
		t.Fatal(err)
	}
	if reconciler.tasks.get(bfb.UID) == nil {
		t.Fatal("task was discarded before the downloader stopped")
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for reconciler.tasks.get(bfb.UID) != nil && time.Now().Before(deadline) {
		if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	if reconciler.tasks.get(bfb.UID) != nil {
		t.Fatal("canceled task was not removed")
	}
	matches, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("temporary files remain after cancellation: %v", matches)
	}
}

func TestReadinessLatchesAfterCatchUp(t *testing.T) {
	podObject, bfb := testObjects()
	bfb.Status.Phase = provisioningv1.BFBReady
	reconciler, kubeClient, pod, dir := newTestReconciler(t, []client.Object{podObject, bfb},
		downloadFunc(func(context.Context, string, string) error { return nil }))
	content := []byte("BFB")
	if err := os.WriteFile(filepath.Join(dir, bfb.Status.FileName), content, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(context.Background(), reconcileRequest(bfb)); err != nil {
		t.Fatal(err)
	}

	readiness := NewReadiness(kubeClient, reconciler.files, pod, reconciler.startup)
	if err := readiness.Check(httptest.NewRequest("GET", "/readyz", nil)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, bfb.Status.FileName)); err != nil {
		t.Fatal(err)
	}
	if err := readiness.Check(httptest.NewRequest("GET", "/readyz", nil)); err != nil {
		t.Fatalf("latched readiness failed after file removal: %v", err)
	}
}

func TestReadinessSucceedsWithNoBFBsAfterStartup(t *testing.T) {
	podObject, _ := testObjects()
	kubeClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(podObject).Build()
	pod := NewPodAnnotationStore(kubeClient, client.ObjectKeyFromObject(podObject))
	if err := pod.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	startup := &StartupState{}
	readiness := NewReadiness(kubeClient, NewFileStore(t.TempDir()), pod, startup)

	if err := readiness.Check(httptest.NewRequest("GET", "/readyz", nil)); err == nil {
		t.Fatal("readiness succeeded before startup completed")
	}
	startup.complete.Store(true)
	if err := readiness.Check(httptest.NewRequest("GET", "/readyz", nil)); err != nil {
		t.Fatalf("readiness failed with no BFBs: %v", err)
	}
}
