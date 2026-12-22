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
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	"github.com/nvidia/doca-platform/pkg/conditions"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type unpackFunc func(context.Context, string, string) ([]unpackedComponent, error)

func (f unpackFunc) Unpack(
	ctx context.Context,
	packagePath, outputDir string,
) ([]unpackedComponent, error) {
	return f(ctx, packagePath, outputDir)
}

func testBlueFieldSoftware() *provisioningv1.BlueFieldSoftware {
	return &provisioningv1.BlueFieldSoftware{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant-a",
			Name:      "bf4",
			UID:       types.UID("bluefieldsoftware-uid"),
		},
		Spec: provisioningv1.BlueFieldSpec{
			OsIso:                "https://example.test/bf4.iso",
			PlatformPldmFwBundle: ptr.To("https://example.test/platform.fwpkg"),
		},
		Status: provisioningv1.BlueFieldSoftwareStatus{
			Phase: provisioningv1.BlueFieldSoftwareDownloading,
		},
	}
}

func newBlueFieldSoftwareTestReconciler(
	t *testing.T,
	podObject *corev1.Pod,
	bfs *provisioningv1.BlueFieldSoftware,
	downloader Downloader,
	unpacker PLDMUnpacker,
) (*BlueFieldSoftwareReconciler, *PodAnnotationStore, string) {
	t.Helper()
	kubeClient := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(podObject, bfs).
		Build()
	podAnnotations := NewPodAnnotationStore(kubeClient, client.ObjectKeyFromObject(podObject))
	if err := podAnnotations.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	startup := &StartupState{}
	startup.complete.Store(true)
	reconciler := NewBlueFieldSoftwareReconciler(
		kubeClient,
		NewFileStore(dir),
		podAnnotations,
		startup,
		downloader,
		unpacker,
	)
	return reconciler, podAnnotations, dir
}

func blueFieldSoftwareRequest(bfs *provisioningv1.BlueFieldSoftware) ctrl.Request {
	return ctrl.Request{NamespacedName: client.ObjectKeyFromObject(bfs)}
}

func blueFieldSoftwareAnnotation(
	t *testing.T,
	podAnnotations *PodAnnotationStore,
	uid types.UID,
) *bfbregistry.BlueFieldSoftwareAnnotation {
	t.Helper()
	value, exists := podAnnotations.Value(bfbregistry.AnnotationKey(uid))
	if !exists {
		return nil
	}
	annotation, err := bfbregistry.DecodeBlueFieldSoftwareAnnotation(value)
	if err != nil {
		t.Fatal(err)
	}
	return annotation
}

func TestBlueFieldSoftwareReconcilerDownloadsAndUnpacksComponents(t *testing.T) {
	podObject, _ := testObjects()
	bfs := testBlueFieldSoftware()
	var downloads atomic.Int32
	reconciler, pod, dir := newBlueFieldSoftwareTestReconciler(
		t,
		podObject,
		bfs,
		downloadFunc(func(_ context.Context, source, destination string) error {
			downloads.Add(1)
			return os.WriteFile(destination, []byte(source), 0600)
		}),
		unpackFunc(func(
			_ context.Context,
			_ string,
			outputDir string,
		) ([]unpackedComponent, error) {
			path := filepath.Join(outputDir, "CX9_MT_0000001774_image.bin")
			if err := os.WriteFile(path, []byte("nic firmware"), 0644); err != nil {
				return nil, err
			}
			return []unpackedComponent{{
				FWImage:                path,
				ComponentVersionString: "82.48.1680",
			}}, nil
		}),
	)

	deadline := time.Now().Add(3 * time.Second)
	var annotation *bfbregistry.BlueFieldSoftwareAnnotation
	for time.Now().Before(deadline) {
		if _, err := reconciler.Reconcile(
			context.Background(),
			blueFieldSoftwareRequest(bfs),
		); err != nil {
			t.Fatal(err)
		}
		annotation = blueFieldSoftwareAnnotation(t, pod, bfs.UID)
		if annotation != nil && annotation.HasReadyComponents(
			bfbregistry.BlueFieldSoftwareComponentOSISO,
			bfbregistry.BlueFieldSoftwareComponentNicFw,
		) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if annotation == nil || !annotation.HasReadyComponents(
		bfbregistry.BlueFieldSoftwareComponentOSISO,
		bfbregistry.BlueFieldSoftwareComponentNicFw,
	) {
		t.Fatalf("components did not become ready: %#v", annotation)
	}
	nic := annotation.Components[bfbregistry.BlueFieldSoftwareComponentNicFw]
	if nic.Version != "82.48.1680" || nic.PlatformBundlePath == "" || !nic.PlatformBundleDownloadedByAgent {
		t.Fatalf("unexpected NIC firmware report: %#v", nic)
	}
	if !strings.HasPrefix(nic.Path, filepath.Join(dir, "components")) {
		t.Fatalf("NIC firmware path %q is outside component directory", nic.Path)
	}
	if downloads.Load() != 2 {
		t.Fatalf("downloads = %d, want OS ISO and platform bundle", downloads.Load())
	}
	inventory, exists, err := reconciler.artifactFiles.inventory.load(bfs.UID)
	if err != nil {
		t.Fatal(err)
	}
	if !exists || len(inventory.Artifacts) != 3 {
		t.Fatalf("owned artifact inventory = %#v, exists = %t", inventory, exists)
	}
}

func TestBlueFieldSoftwareReconcilerUsesLocalPlatformBundle(t *testing.T) {
	podObject, _ := testObjects()
	bfs := testBlueFieldSoftware()

	var downloads atomic.Int32
	var unpackSource string
	reconciler, pod, dir := newBlueFieldSoftwareTestReconciler(
		t,
		podObject,
		bfs,
		downloadFunc(func(_ context.Context, source, destination string) error {
			downloads.Add(1)
			return os.WriteFile(destination, []byte(source), 0600)
		}),
		unpackFunc(func(_ context.Context, source, outputDir string) ([]unpackedComponent, error) {
			unpackSource = source
			path := filepath.Join(outputDir, "CX9_image.bin")
			if err := os.WriteFile(path, []byte("nic firmware"), 0644); err != nil {
				return nil, err
			}
			return []unpackedComponent{{FWImage: path, ComponentVersionString: "1.2.3"}}, nil
		}),
	)
	localBundle := filepath.Join(dir, "platform.fwpkg")
	if err := os.WriteFile(localBundle, []byte("bundle"), 0600); err != nil {
		t.Fatal(err)
	}
	bfs.Spec.PlatformPldmFwBundle = ptr.To(localBundle)
	if err := reconciler.Update(context.Background(), bfs); err != nil {
		t.Fatal(err)
	}
	extractionDir := reconciler.artifactFiles.extractionDir(bfs)
	if err := os.MkdirAll(extractionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(extractionDir, unpackMetadataFile),
		[]byte(`{"firmwareFile":`),
		0o644,
	); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	var annotation *bfbregistry.BlueFieldSoftwareAnnotation
	for time.Now().Before(deadline) {
		if _, err := reconciler.Reconcile(context.Background(), blueFieldSoftwareRequest(bfs)); err != nil {
			t.Fatal(err)
		}
		annotation = blueFieldSoftwareAnnotation(t, pod, bfs.UID)
		if annotation != nil && annotation.HasReadyComponents(
			bfbregistry.BlueFieldSoftwareComponentOSISO,
			bfbregistry.BlueFieldSoftwareComponentNicFw,
		) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if annotation == nil || !annotation.HasReadyComponents(
		bfbregistry.BlueFieldSoftwareComponentOSISO,
		bfbregistry.BlueFieldSoftwareComponentNicFw,
	) {
		t.Fatalf("local platform bundle did not become ready: %#v", annotation)
	}
	if unpackSource != localBundle {
		t.Fatalf("unpack source = %q, want %q", unpackSource, localBundle)
	}
	if downloads.Load() != 1 {
		t.Fatalf("downloads = %d, want only OS ISO", downloads.Load())
	}
	nic := annotation.Components[bfbregistry.BlueFieldSoftwareComponentNicFw]
	if nic.PlatformBundlePath != localBundle {
		t.Fatalf("platform bundle path = %q, want %q", nic.PlatformBundlePath, localBundle)
	}
	if nic.PlatformBundleDownloadedByAgent {
		t.Fatalf("pre-staged platform bundle was reported as agent-owned: %#v", nic)
	}
	if _, err := os.Stat(localBundle); err != nil {
		t.Fatalf("pre-staged platform bundle was removed: %v", err)
	}
	inventory, exists, err := reconciler.artifactFiles.inventory.load(bfs.UID)
	if err != nil {
		t.Fatal(err)
	}
	if !exists || len(inventory.Artifacts) != 2 {
		t.Fatalf("owned artifact inventory = %#v, exists = %t", inventory, exists)
	}
	for _, artifact := range inventory.Artifacts {
		if artifact.Path == localBundle {
			t.Fatalf("pre-staged platform bundle was adopted into inventory: %#v", artifact)
		}
	}

	now := metav1.Now()
	bfs.DeletionTimestamp = &now
	conditions.AddFalse(
		bfs,
		provisioningv1.BlueFieldSoftwareCondDeleted,
		provisioningv1.BlueFieldSoftwareReasonReleasingFiles,
		conditions.ConditionMessage("releasing files"),
	)
	if _, err := reconciler.reconcileDeleting(context.Background(), bfs); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(localBundle); err != nil {
		t.Fatalf("pre-staged platform bundle was removed during release: %v", err)
	}
	if _, exists, err := reconciler.artifactFiles.inventory.load(bfs.UID); err != nil || exists {
		t.Fatalf("inventory still exists after release: exists=%t err=%v", exists, err)
	}
}

func TestBlueFieldSoftwareReconcilerUsesLegacyRelativePlatformBundleAsFallback(t *testing.T) {
	for _, tc := range []struct {
		name                string
		createCurrent       bool
		wantCurrentLocation bool
	}{
		{
			name: "legacy location is used when current location is absent",
		},
		{
			name:                "current location remains preferred",
			createCurrent:       true,
			wantCurrentLocation: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			podObject, _ := testObjects()
			bfs := testBlueFieldSoftware()
			bfs.Spec.PlatformPldmFwBundle = ptr.To("platform.fwpkg")

			var unpackSource string
			var unpacks atomic.Int32
			reconciler, _, _ := newBlueFieldSoftwareTestReconciler(
				t,
				podObject,
				bfs,
				nil,
				unpackFunc(func(_ context.Context, source, outputDir string) ([]unpackedComponent, error) {
					unpacks.Add(1)
					unpackSource = source
					firmwarePath := filepath.Join(outputDir, "CX9_image.bin")
					if err := os.WriteFile(firmwarePath, []byte("nic firmware"), 0644); err != nil {
						return nil, err
					}
					return []unpackedComponent{{
						FWImage:                firmwarePath,
						ComponentVersionString: "1.2.3",
					}}, nil
				}),
			)
			if err := reconciler.artifactFiles.ensureDirectories(); err != nil {
				t.Fatal(err)
			}

			legacyPath := reconciler.artifactFiles.path(
				softwareComponentPlatformFWBundle,
				legacyComponentTaskName(*bfs, softwareComponentPlatformFWBundle),
			)
			if err := os.WriteFile(legacyPath, []byte("legacy bundle"), 0600); err != nil {
				t.Fatal(err)
			}
			currentPath := reconciler.resolvePlatformBundle(
				bfs,
				*bfs.Spec.PlatformPldmFwBundle,
			).path
			if tc.createCurrent {
				if err := os.WriteFile(currentPath, []byte("current bundle"), 0600); err != nil {
					t.Fatal(err)
				}
			}

			wantPath := legacyPath
			if tc.wantCurrentLocation {
				wantPath = currentPath
			}
			for attempt := range 2 {
				status, ready, err := reconciler.reconcilePlatformBundle(
					context.Background(),
					bfs,
					*bfs.Spec.PlatformPldmFwBundle,
				)
				if err != nil {
					t.Fatal(err)
				}
				if !ready {
					t.Fatalf("platform bundle did not become ready on attempt %d", attempt+1)
				}
				if status.PlatformBundlePath != wantPath {
					t.Fatalf("reported bundle path on attempt %d = %q, want %q",
						attempt+1, status.PlatformBundlePath, wantPath)
				}
				if status.PlatformBundleDownloadedByAgent {
					t.Fatal("pre-staged platform bundle was reported as agent-owned")
				}
			}
			if unpackSource != wantPath {
				t.Fatalf("unpack source=%q, want %q", unpackSource, wantPath)
			}
			if unpacks.Load() != 1 {
				t.Fatalf("unpacks = %d, want 1", unpacks.Load())
			}
		})
	}
}

func TestBlueFieldSoftwareReconcilerRestoresUnpackedFirmware(t *testing.T) {
	podObject, _ := testObjects()
	bfs := testBlueFieldSoftware()
	var unpacks atomic.Int32
	reconciler, pod, _ := newBlueFieldSoftwareTestReconciler(
		t,
		podObject,
		bfs,
		downloadFunc(func(_ context.Context, source, destination string) error {
			return os.WriteFile(destination, []byte(source), 0600)
		}),
		unpackFunc(func(
			_ context.Context,
			_ string,
			outputDir string,
		) ([]unpackedComponent, error) {
			unpacks.Add(1)
			path := filepath.Join(outputDir, "CX9_image.bin")
			if err := os.WriteFile(path, []byte("nic"), 0644); err != nil {
				return nil, err
			}
			return []unpackedComponent{{
				FWImage: path, ComponentVersionString: "1.2.3",
			}}, nil
		}),
	)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := reconciler.Reconcile(
			context.Background(),
			blueFieldSoftwareRequest(bfs),
		); err != nil {
			t.Fatal(err)
		}
		annotation := blueFieldSoftwareAnnotation(t, pod, bfs.UID)
		if annotation != nil && annotation.HasReadyComponents(
			bfbregistry.BlueFieldSoftwareComponentOSISO,
			bfbregistry.BlueFieldSoftwareComponentNicFw,
		) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if unpacks.Load() != 1 {
		t.Fatalf("initial unpacks = %d", unpacks.Load())
	}
	initialAnnotation := blueFieldSoftwareAnnotation(t, pod, bfs.UID)
	if initialAnnotation == nil ||
		!initialAnnotation.HasReadyComponents(bfbregistry.BlueFieldSoftwareComponentNicFw) {
		t.Fatalf("initial unpacked firmware is not ready: %#v", initialAnnotation)
	}
	initialStatus := initialAnnotation.Components[bfbregistry.BlueFieldSoftwareComponentNicFw]
	if err := pod.Delete(context.Background(), bfbregistry.AnnotationKey(bfs.UID)); err != nil {
		t.Fatal(err)
	}
	if _, err := reconciler.Reconcile(
		context.Background(),
		blueFieldSoftwareRequest(bfs),
	); err != nil {
		t.Fatal(err)
	}
	restoredAnnotation := blueFieldSoftwareAnnotation(t, pod, bfs.UID)
	if restoredAnnotation == nil ||
		!restoredAnnotation.HasReadyComponents(bfbregistry.BlueFieldSoftwareComponentNicFw) {
		t.Fatalf("unpacked firmware was not restored: %#v", restoredAnnotation)
	}
	restoredStatus := restoredAnnotation.Components[bfbregistry.BlueFieldSoftwareComponentNicFw]
	if restoredStatus.Path != initialStatus.Path ||
		restoredStatus.Size != initialStatus.Size ||
		restoredStatus.Version != initialStatus.Version ||
		restoredStatus.PlatformBundlePath != initialStatus.PlatformBundlePath ||
		restoredStatus.PlatformBundleDownloadedByAgent != initialStatus.PlatformBundleDownloadedByAgent {
		t.Fatalf("restored status = %#v, want %#v", restoredStatus, initialStatus)
	}
	if unpacks.Load() != 1 {
		t.Fatalf("restart restoration triggered another unpack")
	}
}

func TestBlueFieldSoftwareReconcilerReportsInvalidPlatformBundle(t *testing.T) {
	podObject, _ := testObjects()
	bfs := testBlueFieldSoftware()
	reconciler, pod, _ := newBlueFieldSoftwareTestReconciler(
		t,
		podObject,
		bfs,
		downloadFunc(func(_ context.Context, source, destination string) error {
			return os.WriteFile(destination, []byte(source), 0600)
		}),
		unpackFunc(func(
			context.Context,
			string,
			string,
		) ([]unpackedComponent, error) {
			return nil, errors.New("invalid platform bundle")
		}),
	)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := reconciler.Reconcile(
			context.Background(),
			blueFieldSoftwareRequest(bfs),
		); err != nil {
			t.Fatal(err)
		}
		annotation := blueFieldSoftwareAnnotation(t, pod, bfs.UID)
		if annotation == nil {
			time.Sleep(time.Millisecond)
			continue
		}
		status := annotation.Components[bfbregistry.BlueFieldSoftwareComponentNicFw]
		if status.State == bfbregistry.FileStateFailed {
			if status.Recoverable || !strings.Contains(status.Message, "invalid platform bundle") {
				t.Fatalf("unexpected failed component report: %#v", status)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("invalid platform bundle was not reported")
}

func TestBlueFieldSoftwareReconcilerRetriesRecoverableDownload(t *testing.T) {
	podObject, _ := testObjects()
	bfs := testBlueFieldSoftware()
	bfs.Spec.PlatformPldmFwBundle = nil
	var attempts atomic.Int32
	reconciler, pod, _ := newBlueFieldSoftwareTestReconciler(
		t,
		podObject,
		bfs,
		downloadFunc(func(context.Context, string, string) error {
			attempts.Add(1)
			return &url.Error{Op: "Get", URL: bfs.Spec.OsIso, Err: errors.New("connection refused")}
		}),
		unpackFunc(func(context.Context, string, string) ([]unpackedComponent, error) {
			return nil, nil
		}),
	)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := reconciler.Reconcile(
			context.Background(),
			blueFieldSoftwareRequest(bfs),
		); err != nil {
			t.Fatal(err)
		}
		if task := reconciler.osISODownloads.get(bfs.UID); task != nil && task.exhausted {
			break
		}
		time.Sleep(time.Millisecond)
	}
	task := reconciler.osISODownloads.get(bfs.UID)
	if task == nil || !task.exhausted || !task.recoverable {
		t.Fatalf("download did not exhaust a recoverable cycle: %#v", task)
	}
	annotation := blueFieldSoftwareAnnotation(t, pod, bfs.UID)
	if annotation == nil {
		t.Fatal("recoverable failure was not published")
	}
	status := annotation.Components[bfbregistry.BlueFieldSoftwareComponentOSISO]
	if status.State != bfbregistry.FileStateFailed || !status.Recoverable || status.Message == "" {
		t.Fatalf("recoverable failure was not reported: %#v", annotation)
	}

	if _, err := reconciler.Reconcile(
		context.Background(),
		blueFieldSoftwareRequest(bfs),
	); err != nil {
		t.Fatal(err)
	}
	if task.exhausted {
		t.Fatal("download cycle was not restarted after Error")
	}
	if annotation := blueFieldSoftwareAnnotation(t, pod, bfs.UID); annotation != nil {
		t.Fatalf("failed report was not removed after restart: %#v", annotation)
	}
	for time.Now().Before(deadline) {
		stopped, err := reconciler.osISODownloads.cancelAndWait(bfs.UID)
		if err != nil {
			t.Fatal(err)
		}
		if stopped {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("restarted download task did not stop")
}

func TestBlueFieldSoftwareReconcilerDeletesOwnedArtifacts(t *testing.T) {
	podObject, _ := testObjects()
	bfs := testBlueFieldSoftware()
	now := metav1.Now()
	bfs.DeletionTimestamp = &now
	bfs.Finalizers = []string{provisioningv1.BlueFieldSoftwareFinalizer}
	conditions.AddFalse(
		bfs,
		provisioningv1.BlueFieldSoftwareCondDeleted,
		provisioningv1.BlueFieldSoftwareReasonReleasingFiles,
		conditions.ConditionMessage("releasing files"),
	)
	reconciler, pod, _ := newBlueFieldSoftwareTestReconciler(
		t,
		podObject,
		bfs,
		downloadFunc(func(context.Context, string, string) error { return nil }),
		unpackFunc(func(context.Context, string, string) ([]unpackedComponent, error) {
			return nil, nil
		}),
	)
	osPath := reconciler.artifactFiles.path(
		softwareComponentOSISO,
		reconciler.artifactFiles.fileName(
			bfs,
			softwareComponentOSISO,
			bfs.Spec.OsIso,
		),
	)
	bundleURL := ptr.Deref(bfs.Spec.PlatformPldmFwBundle, "")
	bundlePath := reconciler.artifactFiles.path(
		softwareComponentPlatformFWBundle,
		reconciler.artifactFiles.fileName(
			bfs,
			softwareComponentPlatformFWBundle,
			bundleURL,
		),
	)
	legacyOSPath := filepath.Join(reconciler.artifactFiles.root.dir, "tenant-a-bf4-bf4.iso")
	extractionDir := reconciler.artifactFiles.extractionDir(bfs)
	if err := os.MkdirAll(extractionDir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{osPath, legacyOSPath, bundlePath} {
		if err := os.WriteFile(path, []byte("data"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	annotation := &bfbregistry.BlueFieldSoftwareAnnotation{
		Kind:      provisioningv1.BlueFieldKind,
		Namespace: bfs.Namespace,
		Name:      bfs.Name,
		Components: map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus{
			bfbregistry.BlueFieldSoftwareComponentOSISO: {
				State: bfbregistry.FileStateReady, Path: legacyOSPath,
			},
		},
	}
	if err := reconciler.publish(context.Background(), bfs, annotation.Components, false); err != nil {
		t.Fatal(err)
	}

	removeErr := errors.New("injected remove failure")
	reconciler.artifactFiles.root.fs = removeErrorFileSystem{
		FileSystem: osFileSystem{},
		err:        removeErr,
	}
	if _, err := reconciler.reconcileDeleting(context.Background(), bfs); !errors.Is(err, removeErr) {
		t.Fatalf("cleanup error = %v, want %v", err, removeErr)
	}
	releasing := blueFieldSoftwareAnnotation(t, pod, bfs.UID)
	if !blueFieldSoftwareAnnotationReleasing(releasing) {
		t.Fatalf("cleanup inventory was not retained as releasing: %#v", releasing)
	}
	reconciler.artifactFiles.root.fs = osFileSystem{}
	if _, err := reconciler.reconcileDeleting(context.Background(), bfs); err != nil {
		t.Fatal(err)
	}
	if _, exists := pod.Value(bfbregistry.AnnotationKey(bfs.UID)); exists {
		t.Fatal("replica report was not removed")
	}
	for _, path := range []string{osPath, legacyOSPath, bundlePath, extractionDir} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("artifact %q was not removed: %v", path, err)
		}
	}
}

func TestBlueFieldSoftwareReconcilerDeletesInventoriedArtifactWithoutReport(t *testing.T) {
	podObject, _ := testObjects()
	bfs := testBlueFieldSoftware()
	reconciler, pod, _ := newBlueFieldSoftwareTestReconciler(
		t,
		podObject,
		bfs,
		downloadFunc(func(context.Context, string, string) error { return nil }),
		unpackFunc(func(context.Context, string, string) ([]unpackedComponent, error) {
			return nil, nil
		}),
	)
	artifactPath := filepath.Join(reconciler.artifactFiles.root.dir, "owned.iso")
	if err := os.WriteFile(artifactPath, []byte("iso"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.artifactFiles.inventory.recordFile(
		newRegistryArtifactOwner(provisioningv1.BlueFieldKind, bfs),
		string(bfbregistry.BlueFieldSoftwareComponentOSISO),
		artifactPath,
	); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.Delete(context.Background(), bfs); err != nil {
		t.Fatal(err)
	}

	if _, err := reconciler.Reconcile(context.Background(), blueFieldSoftwareRequest(bfs)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(artifactPath); !os.IsNotExist(err) {
		t.Fatalf("inventoried artifact was not removed: %v", err)
	}
	if _, exists, err := reconciler.artifactFiles.inventory.load(bfs.UID); err != nil || exists {
		t.Fatalf("inventory still exists after NotFound cleanup: exists=%t err=%v", exists, err)
	}
	if annotation := blueFieldSoftwareAnnotation(t, pod, bfs.UID); annotation != nil {
		t.Fatalf("unexpected replica report: %#v", annotation)
	}
}

func TestBlueFieldSoftwareNotFoundMarksReportReleasingBeforeInventoryCleanup(t *testing.T) {
	podObject, _ := testObjects()
	bfs := testBlueFieldSoftware()
	reconciler, pod, _ := newBlueFieldSoftwareTestReconciler(
		t,
		podObject,
		bfs,
		downloadFunc(func(context.Context, string, string) error { return nil }),
		unpackFunc(func(context.Context, string, string) ([]unpackedComponent, error) {
			return nil, nil
		}),
	)
	artifactPath := filepath.Join(reconciler.artifactFiles.root.dir, "owned.iso")
	if err := os.MkdirAll(artifactPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artifactPath, "child"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.artifactFiles.inventory.recordFile(
		newRegistryArtifactOwner(provisioningv1.BlueFieldKind, bfs),
		string(bfbregistry.BlueFieldSoftwareComponentOSISO),
		artifactPath,
	); err != nil {
		t.Fatal(err)
	}
	components := map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus{
		bfbregistry.BlueFieldSoftwareComponentOSISO: {
			State: bfbregistry.FileStateReady,
			Path:  artifactPath,
		},
	}
	if err := reconciler.publish(context.Background(), bfs, components, false); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.Delete(context.Background(), bfs); err != nil {
		t.Fatal(err)
	}

	if _, err := reconciler.Reconcile(context.Background(), blueFieldSoftwareRequest(bfs)); err == nil {
		t.Fatal("cleanup unexpectedly succeeded")
	}
	report := blueFieldSoftwareAnnotation(t, pod, bfs.UID)
	if !blueFieldSoftwareAnnotationReleasing(report) {
		t.Fatalf("report was not marked releasing before cleanup: %#v", report)
	}
}
