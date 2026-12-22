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

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestReadinessIncludesReadyBlueFieldSoftware(t *testing.T) {
	podObject, _ := testObjects()
	bfs := testBlueFieldSoftware()
	bfs.Status.Phase = provisioningv1.BlueFieldSoftwareReady
	dir := t.TempDir()
	osPath := filepath.Join(dir, "bf4.iso")
	nicPath := filepath.Join(dir, "nic.bin")
	if err := os.WriteFile(osPath, []byte("iso"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nicPath, []byte("nic"), 0644); err != nil {
		t.Fatal(err)
	}
	bfs.Status.DownloadedComponents.OsIso = osPath
	bfs.Status.DownloadedComponents.NicFw = nicPath
	annotation := &bfbregistry.BlueFieldSoftwareAnnotation{
		Kind:      provisioningv1.BlueFieldKind,
		Namespace: bfs.Namespace,
		Name:      bfs.Name,
		Components: map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus{
			bfbregistry.BlueFieldSoftwareComponentOSISO: {
				State: bfbregistry.FileStateReady,
				Path:  osPath,
				Size:  3,
			},
			bfbregistry.BlueFieldSoftwareComponentNicFw: {
				State: bfbregistry.FileStateReady,
				Path:  nicPath,
				Size:  3,
			},
		},
	}
	value, err := annotation.Encode()
	if err != nil {
		t.Fatal(err)
	}
	podObject.Annotations = map[string]string{
		bfbregistry.AnnotationKey(bfs.UID): value,
	}
	kubeClient := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(podObject, bfs).
		Build()
	podAnnotations := NewPodAnnotationStore(kubeClient, client.ObjectKeyFromObject(podObject))
	if err := podAnnotations.Refresh(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	startup := &StartupState{}
	startup.complete.Store(true)
	readiness := NewReadiness(kubeClient, NewFileStore(dir), podAnnotations, startup)

	if err := readiness.Check(nil); err != nil {
		t.Fatalf("ready check failed: %v", err)
	}
}

func TestReadinessRejectsReplicaComponentPathDifferentFromPublishedPath(t *testing.T) {
	bfs := testBlueFieldSoftware()
	localPath := filepath.Join(t.TempDir(), "new-firmware.bin")
	if err := os.WriteFile(localPath, []byte("nic"), 0o644); err != nil {
		t.Fatal(err)
	}
	annotation := &bfbregistry.BlueFieldSoftwareAnnotation{
		Components: map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus{
			bfbregistry.BlueFieldSoftwareComponentNicFw: {
				State: bfbregistry.FileStateReady,
				Path:  localPath,
				Size:  3,
			},
		},
	}
	readiness := &Readiness{files: NewFileStore(filepath.Dir(localPath))}

	err := readiness.readySoftwareComponent(
		bfs,
		annotation,
		bfbregistry.BlueFieldSoftwareComponentNicFw,
		filepath.Join(filepath.Dir(localPath), "published-firmware.bin"),
	)
	if err == nil {
		t.Fatal("readiness accepted a replica that cannot serve the published path")
	}
}
