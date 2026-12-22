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
	"os"
	"path/filepath"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"

	"k8s.io/apimachinery/pkg/types"
)

func TestRegistryArtifactInventoryPersistsAndReleasesOwnedArtifacts(t *testing.T) {
	bfs := testBlueFieldSoftware()
	files := newBlueFieldSoftwareFiles(NewFileStore(t.TempDir()))
	if err := files.ensureDirectories(); err != nil {
		t.Fatal(err)
	}
	owner := newRegistryArtifactOwner(provisioningv1.BlueFieldKind, bfs)
	osPath := filepath.Join(files.root.dir, "owned.iso")
	extractionDir := filepath.Join(files.components.dir, "owned-extracted")
	if err := os.WriteFile(osPath, []byte("iso"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(extractionDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := files.inventory.recordFile(
		owner,
		string(bfbregistry.BlueFieldSoftwareComponentOSISO),
		osPath,
	); err != nil {
		t.Fatal(err)
	}
	if err := files.inventory.recordExtraction(
		owner,
		string(bfbregistry.BlueFieldSoftwareComponentNicFw),
		extractionDir,
	); err != nil {
		t.Fatal(err)
	}

	record, exists, err := files.inventory.load(bfs.UID)
	if err != nil {
		t.Fatal(err)
	}
	if !exists || len(record.Artifacts) != 2 {
		t.Fatalf("inventory = %#v, exists = %t", record, exists)
	}

	if err := files.inventory.release(record); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{osPath, extractionDir} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("owned artifact %q was not removed: %v", path, err)
		}
	}
	if _, exists, err := files.inventory.load(bfs.UID); err != nil || exists {
		t.Fatalf("inventory still exists after release: exists=%t err=%v", exists, err)
	}
}

func TestRegistryArtifactInventoryRejectsPathsOutsideRegistry(t *testing.T) {
	bfs := testBlueFieldSoftware()
	files := newBlueFieldSoftwareFiles(NewFileStore(t.TempDir()))
	if err := files.ensureDirectories(); err != nil {
		t.Fatal(err)
	}
	owner := newRegistryArtifactOwner(provisioningv1.BlueFieldKind, bfs)
	outside := filepath.Join(t.TempDir(), "outside.iso")

	if err := files.inventory.recordFile(
		owner,
		string(bfbregistry.BlueFieldSoftwareComponentOSISO),
		outside,
	); err == nil {
		t.Fatal("inventory accepted an artifact outside the registry directory")
	}
	if _, exists, err := files.inventory.load(bfs.UID); err != nil || exists {
		t.Fatalf("invalid inventory was persisted: exists=%t err=%v", exists, err)
	}
}

func TestRegistryArtifactInventoryRetainsRecordAfterCleanupFailure(t *testing.T) {
	bfs := testBlueFieldSoftware()
	files := newBlueFieldSoftwareFiles(NewFileStore(t.TempDir()))
	if err := files.ensureDirectories(); err != nil {
		t.Fatal(err)
	}
	owner := newRegistryArtifactOwner(provisioningv1.BlueFieldKind, bfs)
	filePath := filepath.Join(files.root.dir, "owned.iso")
	if err := os.MkdirAll(filePath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filePath, "child"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := files.inventory.recordFile(
		owner,
		string(bfbregistry.BlueFieldSoftwareComponentOSISO),
		filePath,
	); err != nil {
		t.Fatal(err)
	}

	if err := files.inventory.releaseUID(bfs.UID); err == nil {
		t.Fatal("cleanup unexpectedly succeeded for a non-empty directory recorded as a file")
	}
	if _, exists, err := files.inventory.load(bfs.UID); err != nil || !exists {
		t.Fatalf("inventory was not retained after cleanup failure: exists=%t err=%v", exists, err)
	}

	if err := os.RemoveAll(filePath); err != nil {
		t.Fatal(err)
	}
	if err := files.inventory.releaseUID(bfs.UID); err != nil {
		t.Fatal(err)
	}
	if _, exists, err := files.inventory.load(bfs.UID); err != nil || exists {
		t.Fatalf("inventory still exists after retry: exists=%t err=%v", exists, err)
	}
}

func TestRegistryArtifactInventoryRejectsSymlinkedParentDuringCleanup(t *testing.T) {
	bfs := testBlueFieldSoftware()
	files := newBlueFieldSoftwareFiles(NewFileStore(t.TempDir()))
	if err := files.ensureDirectories(); err != nil {
		t.Fatal(err)
	}
	owner := newRegistryArtifactOwner(provisioningv1.BlueFieldKind, bfs)
	artifactPath := filepath.Join(files.components.dir, "owned.bin")
	if err := files.inventory.recordFile(
		owner,
		string(bfbregistry.BlueFieldSoftwareComponentNicFw),
		artifactPath,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(files.components.dir); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	outsideArtifact := filepath.Join(outside, filepath.Base(artifactPath))
	if err := os.WriteFile(outsideArtifact, []byte("outside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, files.components.dir); err != nil {
		t.Fatal(err)
	}

	if err := files.inventory.releaseUID(bfs.UID); err == nil {
		t.Fatal("cleanup followed a symlinked artifact parent")
	}
	if _, err := os.Stat(outsideArtifact); err != nil {
		t.Fatalf("outside artifact was removed: %v", err)
	}
	inventoryPath, err := files.inventory.path(bfs.UID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(inventoryPath); err != nil {
		t.Fatalf("inventory was removed after unsafe cleanup was rejected: %v", err)
	}
}

func TestRegistryArtifactInventoryRemovesInterruptedWrites(t *testing.T) {
	files := newBlueFieldSoftwareFiles(NewFileStore(t.TempDir()))
	if err := files.ensureDirectories(); err != nil {
		t.Fatal(err)
	}
	temporaryPath := filepath.Join(files.inventory.dir, "resource.json-stale.tmp")
	if err := os.WriteFile(temporaryPath, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := files.inventory.removeTemporary(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(temporaryPath); !os.IsNotExist(err) {
		t.Fatalf("temporary inventory was not removed: %v", err)
	}
}

func TestRegistryArtifactInventorySeparatesResourceKinds(t *testing.T) {
	bfs := testBlueFieldSoftware()
	_, bfb := testObjects()
	bfb.Namespace = bfs.Namespace
	bfb.Name = bfs.Name
	files := newBlueFieldSoftwareFiles(NewFileStore(t.TempDir()))
	if err := files.ensureDirectories(); err != nil {
		t.Fatal(err)
	}
	bfsPath := filepath.Join(files.root.dir, "software.iso")
	bfbPath := filepath.Join(files.root.dir, "bundle.bfb")
	for _, path := range []string{bfsPath, bfbPath} {
		if err := os.WriteFile(path, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := files.inventory.recordFile(
		newRegistryArtifactOwner(provisioningv1.BlueFieldKind, bfs),
		string(bfbregistry.BlueFieldSoftwareComponentOSISO),
		bfsPath,
	); err != nil {
		t.Fatal(err)
	}
	if err := files.inventory.recordFile(
		newRegistryArtifactOwner(provisioningv1.BFBKind, bfb),
		"bfb",
		bfbPath,
	); err != nil {
		t.Fatal(err)
	}

	key := types.NamespacedName{Namespace: bfb.Namespace, Name: bfb.Name}
	if err := files.inventory.releaseResource(provisioningv1.BFBKind, key); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bfbPath); !os.IsNotExist(err) {
		t.Fatalf("BFB artifact was not removed: %v", err)
	}
	if _, err := os.Stat(bfsPath); err != nil {
		t.Fatalf("BlueFieldSoftware artifact was removed: %v", err)
	}
	if _, exists, err := files.inventory.load(bfs.UID); err != nil || !exists {
		t.Fatalf("BlueFieldSoftware inventory was removed: exists=%t err=%v", exists, err)
	}
}
