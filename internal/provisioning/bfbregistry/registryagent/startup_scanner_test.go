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
	"os"
	"path/filepath"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestStartupScanRemovesStateForDeletedBFB(t *testing.T) {
	pod, bfb := testObjects()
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
	pod.Annotations = map[string]string{
		annotationKey:           value,
		"example.com/unrelated": `{"namespace":"tenant-a","name":"bundle","fileName":"other"}`,
	}

	kubeClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(pod).Build()
	podAnnotations := NewPodAnnotationStore(kubeClient, client.ObjectKeyFromObject(pod))
	if err := podAnnotations.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, bfb.Status.FileName)
	if err := os.WriteFile(path, []byte("BFB"), 0644); err != nil {
		t.Fatal(err)
	}
	scanner := &StartupScanner{
		client:         kubeClient,
		podAnnotations: podAnnotations,
		files:          NewFileStore(dir),
	}

	if err := scanner.scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, exists := podAnnotations.Value(annotationKey); exists {
		t.Fatal("stale BFB annotation was not removed")
	}
	if _, exists := podAnnotations.Value("example.com/unrelated"); !exists {
		t.Fatal("unrelated annotation was removed")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stale BFB file was not removed: %v", err)
	}
}

func TestStartupScanRemovesAnnotationForMissingFile(t *testing.T) {
	pod, bfb := testObjects()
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
	pod.Annotations = map[string]string{annotationKey: value}

	kubeClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(pod, bfb).Build()
	podAnnotations := NewPodAnnotationStore(kubeClient, client.ObjectKeyFromObject(pod))
	if err := podAnnotations.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	scanner := &StartupScanner{
		client:         kubeClient,
		podAnnotations: podAnnotations,
		files:          NewFileStore(t.TempDir()),
	}

	if err := scanner.scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, exists := podAnnotations.Value(annotationKey); exists {
		t.Fatal("annotation for missing file was not removed")
	}
}

func TestStartupScanCompletesInterruptedBFBRelease(t *testing.T) {
	pod, bfb := testObjects()
	now := metav1.Now()
	bfb.DeletionTimestamp = &now
	bfb.Finalizers = []string{provisioningv1.BFBFinalizer}
	annotation := &bfbregistry.BFBAnnotation{
		Namespace: bfb.Namespace,
		Name:      bfb.Name,
		FileName:  bfb.Status.FileName,
		State:     bfbregistry.FileStateReleasing,
	}
	value, err := annotation.Encode()
	if err != nil {
		t.Fatal(err)
	}
	annotationKey := bfbregistry.AnnotationKey(bfb.UID)
	pod.Annotations = map[string]string{annotationKey: value}

	kubeClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(pod, bfb).Build()
	podAnnotations := NewPodAnnotationStore(kubeClient, client.ObjectKeyFromObject(pod))
	if err := podAnnotations.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, bfb.Status.FileName)
	if err := os.WriteFile(path, []byte("BFB"), 0644); err != nil {
		t.Fatal(err)
	}
	scanner := &StartupScanner{
		client:         kubeClient,
		podAnnotations: podAnnotations,
		files:          NewFileStore(dir),
	}

	if err := scanner.scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, exists := podAnnotations.Value(annotationKey); exists {
		t.Fatal("releasing annotation was not removed")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file from interrupted release was not removed: %v", err)
	}
}

func TestStartupScanRemovesStateForRecreatedBFB(t *testing.T) {
	pod, bfb := testObjects()
	oldUID := bfb.UID
	bfb.UID = types.UID("new-bfb-uid")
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
	annotationKey := bfbregistry.AnnotationKey(oldUID)
	pod.Annotations = map[string]string{annotationKey: value}

	kubeClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace:   pod.Namespace,
			Name:        pod.Name,
			Annotations: pod.Annotations,
		}},
		bfb,
	).Build()
	podAnnotations := NewPodAnnotationStore(kubeClient, client.ObjectKeyFromObject(pod))
	if err := podAnnotations.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, bfb.Status.FileName)
	if err := os.WriteFile(path, []byte("old BFB"), 0644); err != nil {
		t.Fatal(err)
	}
	scanner := &StartupScanner{
		client:         kubeClient,
		podAnnotations: podAnnotations,
		files:          NewFileStore(dir),
	}

	if err := scanner.scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, exists := podAnnotations.Value(annotationKey); exists {
		t.Fatal("annotation for old BFB UID was not removed")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file for old BFB UID was not removed: %v", err)
	}
}

func TestStartupScanRemovesInventoriedBFBWithoutPodAnnotation(t *testing.T) {
	for _, test := range []struct {
		name      string
		recreated bool
	}{
		{name: "resource deleted"},
		{name: "resource recreated", recreated: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			pod, oldBFB := testObjects()
			objects := []client.Object{pod}
			if test.recreated {
				recreated := oldBFB.DeepCopy()
				recreated.UID = types.UID("replacement-bfb-uid")
				objects = append(objects, recreated)
			}
			kubeClient := fake.NewClientBuilder().
				WithScheme(testScheme(t)).
				WithObjects(objects...).
				Build()
			podAnnotations := NewPodAnnotationStore(
				kubeClient,
				client.ObjectKeyFromObject(pod),
			)
			if err := podAnnotations.Refresh(context.Background(), true); err != nil {
				t.Fatal(err)
			}
			root := NewFileStore(t.TempDir())
			files := newBlueFieldSoftwareFiles(root)
			if err := files.ensureDirectories(); err != nil {
				t.Fatal(err)
			}
			artifactPath := filepath.Join(root.dir, oldBFB.Status.FileName)
			if err := os.WriteFile(artifactPath, []byte("BFB"), 0o644); err != nil {
				t.Fatal(err)
			}
			owner := newRegistryArtifactOwner(provisioningv1.BFBKind, oldBFB)
			if err := files.inventory.recordFile(owner, "bfb", artifactPath); err != nil {
				t.Fatal(err)
			}
			scanner := &StartupScanner{
				client:         kubeClient,
				podAnnotations: podAnnotations,
				files:          root,
			}

			if err := scanner.scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(artifactPath); !os.IsNotExist(err) {
				t.Fatalf("inventoried BFB was not removed: %v", err)
			}
			if _, exists, err := files.inventory.load(oldBFB.UID); err != nil || exists {
				t.Fatalf("stale BFB inventory still exists: exists=%t err=%v", exists, err)
			}
		})
	}
}

func TestStartupScanPreservesFileOwnedByLiveBFB(t *testing.T) {
	for _, withStaleReport := range []bool{false, true} {
		name := "stale inventory"
		if withStaleReport {
			name = "stale report"
		}
		t.Run(name, func(t *testing.T) {
			pod, deleted := testObjects()
			replacement := deleted.DeepCopy()
			replacement.Name = "replacement"
			replacement.UID = types.UID("replacement-bfb-uid")
			annotationKey := bfbregistry.AnnotationKey(deleted.UID)
			if withStaleReport {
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
				pod.Annotations = map[string]string{annotationKey: value}
			}

			kubeClient := fake.NewClientBuilder().
				WithScheme(testScheme(t)).
				WithObjects(pod, replacement).
				Build()
			podAnnotations := NewPodAnnotationStore(
				kubeClient,
				client.ObjectKeyFromObject(pod),
			)
			if err := podAnnotations.Refresh(context.Background(), true); err != nil {
				t.Fatal(err)
			}
			root := NewFileStore(t.TempDir())
			files := newBlueFieldSoftwareFiles(root)
			if err := files.ensureDirectories(); err != nil {
				t.Fatal(err)
			}
			artifactPath := filepath.Join(root.dir, deleted.Status.FileName)
			if err := os.WriteFile(artifactPath, []byte("BFB"), 0o644); err != nil {
				t.Fatal(err)
			}
			for _, bfb := range []*provisioningv1.BFB{deleted, replacement} {
				owner := newRegistryArtifactOwner(provisioningv1.BFBKind, bfb)
				if err := files.inventory.recordFile(owner, "bfb", artifactPath); err != nil {
					t.Fatal(err)
				}
			}
			scanner := &StartupScanner{
				client:         kubeClient,
				podAnnotations: podAnnotations,
				files:          root,
			}

			if err := scanner.scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(artifactPath); err != nil {
				t.Fatalf("file owned by live BFB was removed: %v", err)
			}
			if _, exists, err := files.inventory.load(deleted.UID); err != nil || exists {
				t.Fatalf("stale inventory remains: exists=%t err=%v", exists, err)
			}
			if _, exists, err := files.inventory.load(replacement.UID); err != nil || !exists {
				t.Fatalf("live inventory missing: exists=%t err=%v", exists, err)
			}
			if _, exists := podAnnotations.Value(annotationKey); exists {
				t.Fatal("stale annotation remains")
			}
		})
	}
}

func TestStartupScanKeepsBFBReleaseAcknowledgmentUntilInventoryCleanup(t *testing.T) {
	pod, bfb := testObjects()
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
	pod.Annotations = map[string]string{annotationKey: value}
	kubeClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(pod).Build()
	podAnnotations := NewPodAnnotationStore(kubeClient, client.ObjectKeyFromObject(pod))
	if err := podAnnotations.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	root := NewFileStore(t.TempDir())
	files := newBlueFieldSoftwareFiles(root)
	if err := files.ensureDirectories(); err != nil {
		t.Fatal(err)
	}
	artifactPath := filepath.Join(root.dir, bfb.Status.FileName)
	if err := os.MkdirAll(artifactPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artifactPath, "child"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	owner := newRegistryArtifactOwner(provisioningv1.BFBKind, bfb)
	if err := files.inventory.recordFile(owner, "bfb", artifactPath); err != nil {
		t.Fatal(err)
	}
	scanner := &StartupScanner{
		client:         kubeClient,
		podAnnotations: podAnnotations,
		files:          root,
	}

	if err := scanner.scan(context.Background()); err == nil {
		t.Fatal("cleanup unexpectedly succeeded")
	}
	releasingValue, exists := podAnnotations.Value(annotationKey)
	if !exists {
		t.Fatal("BFB report was removed before inventory cleanup succeeded")
	}
	releasing, err := bfbregistry.DecodeBFBAnnotation(releasingValue)
	if err != nil {
		t.Fatal(err)
	}
	if releasing.State != bfbregistry.FileStateReleasing {
		t.Fatalf("BFB report state = %q, want releasing", releasing.State)
	}
}

func TestStartupScanRemovesStateForDeletedBlueFieldSoftware(t *testing.T) {
	pod, _ := testObjects()
	uid := types.UID("bluefieldsoftware-uid")
	dir := t.TempDir()
	componentsDir := filepath.Join(dir, "components")
	extractionDir := filepath.Join(componentsDir, "tenant-a-bf4-platformpldmfwbundle-extracted")
	if err := os.MkdirAll(extractionDir, 0755); err != nil {
		t.Fatal(err)
	}
	temporaryExtractionDir := extractionDir + "-stale.tmp"
	if err := os.MkdirAll(temporaryExtractionDir, 0755); err != nil {
		t.Fatal(err)
	}
	rootTemporary := filepath.Join(dir, "orphan-download.tmp")
	componentTemporary := filepath.Join(componentsDir, "orphan-component-download.tmp")
	osPath := filepath.Join(dir, "tenant-a-bf4-bf4.iso")
	bundlePath := filepath.Join(componentsDir, "tenant-a-bf4-platform.fwpkg")
	nicPath := filepath.Join(extractionDir, "CX9_image.bin")
	for _, path := range []string{
		osPath,
		bundlePath,
		nicPath,
		rootTemporary,
		componentTemporary,
	} {
		if err := os.WriteFile(path, []byte("data"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	annotation := &bfbregistry.BlueFieldSoftwareAnnotation{
		Kind:      provisioningv1.BlueFieldKind,
		Namespace: "tenant-a",
		Name:      "bf4",
		Components: map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus{
			bfbregistry.BlueFieldSoftwareComponentOSISO: {
				State: bfbregistry.FileStateReady,
				Path:  osPath,
			},
			bfbregistry.BlueFieldSoftwareComponentNicFw: {
				State:                           bfbregistry.FileStateReady,
				Path:                            nicPath,
				Version:                         "1.2.3",
				PlatformBundlePath:              bundlePath,
				PlatformBundleDownloadedByAgent: true,
			},
		},
	}
	value, err := annotation.Encode()
	if err != nil {
		t.Fatal(err)
	}
	annotationKey := bfbregistry.AnnotationKey(uid)
	pod.Annotations = map[string]string{annotationKey: value}

	kubeClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(pod).Build()
	podAnnotations := NewPodAnnotationStore(kubeClient, client.ObjectKeyFromObject(pod))
	if err := podAnnotations.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	scanner := &StartupScanner{
		client:         kubeClient,
		podAnnotations: podAnnotations,
		files:          NewFileStore(dir),
	}
	if err := scanner.scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, exists := podAnnotations.Value(annotationKey); exists {
		t.Fatal("stale BlueFieldSoftware replica report was not removed")
	}
	for _, path := range []string{
		osPath,
		bundlePath,
		extractionDir,
		temporaryExtractionDir,
		rootTemporary,
		componentTemporary,
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("artifact %q was not removed: %v", path, err)
		}
	}
}

func TestStartupScanRemovesInventoriedArtifactsWithoutPodAnnotation(t *testing.T) {
	for _, test := range []struct {
		name      string
		recreated bool
	}{
		{name: "resource deleted"},
		{name: "resource recreated", recreated: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			pod, _ := testObjects()
			oldBFS := testBlueFieldSoftware()
			objects := []client.Object{pod}
			if test.recreated {
				recreated := oldBFS.DeepCopy()
				recreated.UID = types.UID("replacement-bluefieldsoftware-uid")
				objects = append(objects, recreated)
			}
			kubeClient := fake.NewClientBuilder().
				WithScheme(testScheme(t)).
				WithObjects(objects...).
				Build()
			podAnnotations := NewPodAnnotationStore(
				kubeClient,
				client.ObjectKeyFromObject(pod),
			)
			if err := podAnnotations.Refresh(context.Background(), true); err != nil {
				t.Fatal(err)
			}
			files := newBlueFieldSoftwareFiles(NewFileStore(t.TempDir()))
			if err := files.ensureDirectories(); err != nil {
				t.Fatal(err)
			}
			artifactPath := filepath.Join(files.root.dir, "owned.iso")
			if err := os.WriteFile(artifactPath, []byte("iso"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := files.inventory.recordFile(
				newRegistryArtifactOwner(provisioningv1.BlueFieldKind, oldBFS),
				string(bfbregistry.BlueFieldSoftwareComponentOSISO),
				artifactPath,
			); err != nil {
				t.Fatal(err)
			}
			scanner := &StartupScanner{
				client:         kubeClient,
				podAnnotations: podAnnotations,
				files:          files.root,
			}

			if err := scanner.scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(artifactPath); !os.IsNotExist(err) {
				t.Fatalf("inventoried artifact was not removed: %v", err)
			}
			if _, exists, err := files.inventory.load(oldBFS.UID); err != nil || exists {
				t.Fatalf("stale inventory still exists: exists=%t err=%v", exists, err)
			}
		})
	}
}

func TestStartupScanKeepsInventoryForLiveBlueFieldSoftware(t *testing.T) {
	pod, _ := testObjects()
	bfs := testBlueFieldSoftware()
	kubeClient := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(pod, bfs).
		Build()
	podAnnotations := NewPodAnnotationStore(kubeClient, client.ObjectKeyFromObject(pod))
	if err := podAnnotations.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	files := newBlueFieldSoftwareFiles(NewFileStore(t.TempDir()))
	if err := files.ensureDirectories(); err != nil {
		t.Fatal(err)
	}
	artifactPath := filepath.Join(files.root.dir, "owned.iso")
	if err := os.WriteFile(artifactPath, []byte("iso"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := files.inventory.recordFile(
		newRegistryArtifactOwner(provisioningv1.BlueFieldKind, bfs),
		string(bfbregistry.BlueFieldSoftwareComponentOSISO),
		artifactPath,
	); err != nil {
		t.Fatal(err)
	}
	scanner := &StartupScanner{
		client:         kubeClient,
		podAnnotations: podAnnotations,
		files:          files.root,
	}

	if err := scanner.scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(artifactPath); err != nil {
		t.Fatalf("live resource artifact was removed: %v", err)
	}
	if _, exists, err := files.inventory.load(bfs.UID); err != nil || !exists {
		t.Fatalf("live resource inventory was removed: exists=%t err=%v", exists, err)
	}
}
