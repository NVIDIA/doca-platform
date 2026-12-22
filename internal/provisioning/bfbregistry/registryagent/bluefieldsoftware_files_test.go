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
)

func TestLoadUnpackedNicFirmwareInfoTreatsInvalidCacheAsMissing(t *testing.T) {
	tests := []struct {
		name     string
		metadata string
		prepare  func(t *testing.T, extractionDir string)
	}{
		{
			name:     "malformed metadata",
			metadata: `{"firmwareFile":`,
		},
		{
			name:     "empty firmware name",
			metadata: `{}`,
		},
		{
			name:     "firmware name is not a basename",
			metadata: `{"firmwareFile":"../firmware.bin"}`,
		},
		{
			name:     "firmware is a directory",
			metadata: `{"firmwareFile":"firmware.bin"}`,
			prepare: func(t *testing.T, extractionDir string) {
				t.Helper()
				if err := os.Mkdir(filepath.Join(extractionDir, "firmware.bin"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:     "firmware is a symlink",
			metadata: `{"firmwareFile":"firmware.bin"}`,
			prepare: func(t *testing.T, extractionDir string) {
				t.Helper()
				target := filepath.Join(extractionDir, "target.bin")
				if err := os.WriteFile(target, []byte("firmware"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(extractionDir, "firmware.bin")); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := newBlueFieldSoftwareFiles(NewFileStore(t.TempDir()))
			if err := files.ensureDirectories(); err != nil {
				t.Fatal(err)
			}
			extractionDir := filepath.Join(files.components.dir, "test-extracted")
			if err := os.Mkdir(extractionDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(
				filepath.Join(extractionDir, unpackMetadataFile),
				[]byte(tt.metadata),
				0o644,
			); err != nil {
				t.Fatal(err)
			}
			if tt.prepare != nil {
				tt.prepare(t, extractionDir)
			}

			path, version, size, found, err := files.loadUnpackedNicFirmwareInfo(extractionDir)
			if err != nil {
				t.Fatal(err)
			}
			if found || path != "" || version != "" || size != 0 {
				t.Fatalf("invalid cache was restored: path=%q version=%q size=%d found=%t",
					path, version, size, found)
			}
		})
	}
}

func TestLoadUnpackedNicFirmwareInfoReturnsIOError(t *testing.T) {
	files := newBlueFieldSoftwareFiles(NewFileStore(t.TempDir()))
	if err := files.ensureDirectories(); err != nil {
		t.Fatal(err)
	}
	extractionDir := filepath.Join(files.components.dir, "test-extracted")
	metadataPath := filepath.Join(extractionDir, unpackMetadataFile)
	if err := os.MkdirAll(metadataPath, 0o755); err != nil {
		t.Fatal(err)
	}

	if _, _, _, _, err := files.loadUnpackedNicFirmwareInfo(extractionDir); err == nil {
		t.Fatal("expected metadata read error")
	}
}
