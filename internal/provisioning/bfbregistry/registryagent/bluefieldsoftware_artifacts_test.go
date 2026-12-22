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
	"strings"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestBlueFieldSoftwareArtifactPaths(t *testing.T) {
	bfs := &provisioningv1.BlueFieldSoftware{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "operator",
			Name:      "bf4",
			UID:       "4db129be-45ed-4bee-a065-3f7c424500c1",
		},
	}
	isoURL := "https://example.com/images/bf4-os-doca-bundle-3.3.0.iso"
	isoName := componentDownloadFilename(bfs, softwareComponentOSISO, isoURL)
	owner := componentOwnerName(*bfs)
	if isoName != owner+"-bf4-os-doca-bundle-3.3.0.iso" {
		t.Fatalf("ISO filename = %q", isoName)
	}
	if !strings.Contains(owner, "-uid-") {
		t.Fatalf("owner %q has no managed UID marker", owner)
	}
	if got := componentPath("bfb", softwareComponentOSISO, isoName); got != "/bfb/"+isoName {
		t.Fatalf("ISO path = %q", got)
	}

	platformName := componentDownloadFilename(
		bfs,
		softwareComponentPlatformFWBundle,
		"https://example.com/fw/platform.fwpkg",
	)
	wantPlatformPath := filepath.Join("/bfb/components", platformName)
	if got := componentPath(
		"bfb",
		softwareComponentPlatformFWBundle,
		platformName,
	); got != wantPlatformPath {
		t.Fatalf("platform bundle path = %q, want %q", got, wantPlatformPath)
	}
	if got := componentExtractionDir(
		"bfb",
		bfs,
	); got != "/bfb/components/"+owner+"-platformpldmfwbundle-extracted" {
		t.Fatalf("platform extraction directory = %q", got)
	}
}

func TestBlueFieldSoftwareArtifactPathsKeepResourceIdentityUnambiguous(t *testing.T) {
	first := &provisioningv1.BlueFieldSoftware{
		ObjectMeta: metav1.ObjectMeta{Namespace: "a-b", Name: "c", UID: "first-uid"},
	}
	second := &provisioningv1.BlueFieldSoftware{
		ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "b-c", UID: "second-uid"},
	}
	const componentURL = "https://example.test/image.iso"

	firstName := componentDownloadFilename(first, softwareComponentOSISO, componentURL)
	secondName := componentDownloadFilename(second, softwareComponentOSISO, componentURL)
	if firstName == secondName {
		t.Fatalf("distinct resources share filename %q", firstName)
	}
	if componentExtractionDir("bfb", first) ==
		componentExtractionDir("bfb", second) {
		t.Fatal("distinct resources share extraction directory")
	}
}

func TestBlueFieldSoftwareArtifactPathsAreStableOnlyForSameUID(t *testing.T) {
	first := &provisioningv1.BlueFieldSoftware{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "bf4", UID: "first-uid"},
	}
	sameObject := first.DeepCopy()
	recreated := first.DeepCopy()
	recreated.UID = "second-uid"
	const componentURL = "https://example.test/image.iso"

	firstName := componentDownloadFilename(first, softwareComponentOSISO, componentURL)
	if got := componentDownloadFilename(sameObject, softwareComponentOSISO, componentURL); got != firstName {
		t.Fatalf("same UID produced filenames %q and %q", firstName, got)
	}
	if got := componentDownloadFilename(recreated, softwareComponentOSISO, componentURL); got == firstName {
		t.Fatalf("different UIDs share filename %q", got)
	}
}

func TestBlueFieldSoftwareArtifactFilenameLeavesRoomForTemporarySuffix(t *testing.T) {
	bfs := &provisioningv1.BlueFieldSoftware{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: strings.Repeat("n", 63),
			Name:      strings.Repeat("r", 187),
			UID:       "4db129be-45ed-4bee-a065-3f7c424500c1",
		},
	}
	base := strings.Repeat("image", 60) + ".iso"
	name := componentDownloadFilename(
		bfs,
		softwareComponentOSISO,
		"https://example.test/"+base,
	)

	if len(name) > maxManagedArtifactNameLength {
		t.Fatalf("managed filename has %d bytes, want at most %d: %q",
			len(name), maxManagedArtifactNameLength, name)
	}
	if len(name+"-1234567890.tmp") > 255 {
		t.Fatalf("temporary filename exceeds filesystem limit: %q", name)
	}
	if filepath.Ext(name) != ".iso" {
		t.Fatalf("bounded filename lost extension: %q", name)
	}
}

func TestParseUnpackOutputAndGetNICFirmwareInfo(t *testing.T) {
	stdout := `{
		"FirmwareDeviceRecords": [{
			"Components": [
				{"ComponentVersionString":"BF4-26.01-4","FWImage":"/tmp/BMC_BF4_image.bin"},
				{"ComponentVersionString":"82.48.1680","FWImage":"/tmp/CX9_MT_0000001774_82.48.1680_image.bin"},
				{"ComponentVersionString":"82.48.1680","FWImage":"/tmp/CX9_MT_0000001774_82.48.1680_image.bin"}
			]
		}]
	}`
	components, err := parseUnpackOutput(stdout)
	if err != nil {
		t.Fatalf("parse unpack output: %v", err)
	}
	if len(components) != 2 {
		t.Fatalf("components = %d, want 2 unique components", len(components))
	}
	path, version, found := getNICFirmwareInfo(components)
	if !found || path != "/tmp/CX9_MT_0000001774_82.48.1680_image.bin" ||
		version != "82.48.1680" {
		t.Fatalf("NIC firmware = (%q, %q, %t)", path, version, found)
	}
}

func TestParseUnpackOutputRejectsInvalidJSON(t *testing.T) {
	if _, err := parseUnpackOutput("not-json"); err == nil {
		t.Fatal("invalid unpack output was accepted")
	}
}

func TestRemoveReportedArtifactsCleansExtractionWithEmptyVersion(t *testing.T) {
	for _, owned := range []bool{false, true} {
		t.Run(map[bool]string{false: "pre-staged", true: "agent-owned"}[owned], func(t *testing.T) {
			files := newBlueFieldSoftwareFiles(NewFileStore(t.TempDir()))
			if err := files.ensureDirectories(); err != nil {
				t.Fatal(err)
			}
			extractionDir := filepath.Join(files.components.dir, "operator-bf4-platform-extracted")
			if err := os.MkdirAll(extractionDir, 0755); err != nil {
				t.Fatal(err)
			}
			firmwarePath := filepath.Join(extractionDir, "nic.bin")
			bundlePath := filepath.Join(files.components.dir, "platform.fwpkg")
			for path, content := range map[string][]byte{
				firmwarePath: []byte("firmware"),
				bundlePath:   []byte("bundle"),
			} {
				if err := os.WriteFile(path, content, 0600); err != nil {
					t.Fatal(err)
				}
			}
			annotation := &bfbregistry.BlueFieldSoftwareAnnotation{
				Components: map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus{
					bfbregistry.BlueFieldSoftwareComponentNicFw: {
						Path:                            firmwarePath,
						Version:                         "",
						PlatformBundlePath:              bundlePath,
						PlatformBundleDownloadedByAgent: owned,
					},
				},
			}

			if err := files.removeReportedArtifacts(annotation); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(extractionDir); !os.IsNotExist(err) {
				t.Fatalf("generated extraction directory was not removed: %v", err)
			}
			_, err := os.Stat(bundlePath)
			if owned && !os.IsNotExist(err) {
				t.Fatalf("agent-owned bundle was not removed: %v", err)
			}
			if !owned && err != nil {
				t.Fatalf("pre-staged bundle was removed: %v", err)
			}
		})
	}
}
