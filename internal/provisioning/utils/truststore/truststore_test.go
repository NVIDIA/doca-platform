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

package truststore

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nvidia/doca-platform/internal/provisioning/utils/osrelease"
)

const (
	ubuntuOSRelease = "NAME=\"Ubuntu\"\nID=ubuntu\nID_LIKE=debian\n"
	rhcosOSRelease  = "ID=\"rhcos\"\nID_LIKE=\"rhel fedora\"\n"
	archOSRelease   = "ID=arch\n"
)

// fakeOSRelease returns a ReadFile that serves content for any os-release path. An empty content
// makes every path look missing, so detection falls back to probing binaries.
func fakeOSRelease(content string) func(string) ([]byte, error) {
	return func(string) ([]byte, error) {
		if content == "" {
			return nil, os.ErrNotExist
		}
		return []byte(content), nil
	}
}

func onlyBinaries(names ...string) func(string) (string, error) {
	return func(file string) (string, error) {
		for _, n := range names {
			if file == n {
				return "/usr/bin/" + file, nil
			}
		}
		return "", errors.New("not found")
	}
}

// TestDetectBackendRHCOSDPUFixture checks that a real RHCOS DPU os-release selects the RHEL backend,
// even though its ID_LIKE lists the other families too.
func TestDetectBackendRHCOSDPUFixture(t *testing.T) {
	content, err := os.ReadFile("../osrelease/testdata/rhcos-dpu.os-release")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	store := NewDefaultStore()
	store.LookPath = onlyBinaries("update-ca-trust", "update-ca-certificates")
	store.ReadFile = fakeOSRelease(string(content))

	got, err := store.DetectBackend()
	if err != nil {
		t.Fatalf("DetectBackend: %v", err)
	}
	if got.Name != BackendRHEL.Name {
		t.Fatalf("backend=%q want %q", got.Name, BackendRHEL.Name)
	}
}

func TestDetectBackend(t *testing.T) {
	tests := []struct {
		name      string
		osRelease string
		look      func(string) (string, error)
		want      string
		wantErr   bool
	}{
		{
			name: "prefers rhel when update-ca-trust is present",
			look: onlyBinaries("update-ca-trust"),
			want: BackendRHEL.Name,
		},
		{
			name: "debian when only update-ca-certificates is present",
			look: onlyBinaries("update-ca-certificates"),
			want: BackendDebian.Name,
		},
		{
			name:    "error when neither is present",
			look:    onlyBinaries(),
			wantErr: true,
		},
		{
			name:      "ubuntu with update-ca-trust installed uses debian",
			osRelease: ubuntuOSRelease,
			look:      onlyBinaries("update-ca-trust", "update-ca-certificates"),
			want:      BackendDebian.Name,
		},
		{
			name:      "rhcos uses rhel from os-release",
			osRelease: rhcosOSRelease,
			look:      onlyBinaries("update-ca-trust", "update-ca-certificates"),
			want:      BackendRHEL.Name,
		},
		{
			name:      "ubuntu without update-ca-certificates is an error",
			osRelease: ubuntuOSRelease,
			look:      onlyBinaries("update-ca-trust"),
			wantErr:   true,
		},
		{
			name:      "unrecognized distribution falls back to probing",
			osRelease: archOSRelease,
			look:      onlyBinaries("update-ca-certificates"),
			want:      BackendDebian.Name,
		},
		{
			name:    "error when both tools are present and os-release is missing",
			look:    onlyBinaries("update-ca-trust", "update-ca-certificates"),
			wantErr: true,
		},
		{
			name:      "error when both tools are present and os-release matches no backend",
			osRelease: archOSRelease,
			look:      onlyBinaries("update-ca-trust", "update-ca-certificates"),
			wantErr:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := NewDefaultStore()
			store.LookPath = tc.look
			store.ReadFile = fakeOSRelease(tc.osRelease)

			got, err := store.DetectBackend()
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("DetectBackend: %v", err)
			}
			if got.Name != tc.want {
				t.Fatalf("backend=%q want %q", got.Name, tc.want)
			}
		})
	}
}

func TestApply(t *testing.T) {
	dir := t.TempDir()
	rhelDir := filepath.Join(dir, "rhel")
	debianDir := filepath.Join(dir, "debian")

	newTestStore := func(look func(string) (string, error), ran *string) *Store {
		rhel := BackendRHEL
		rhel.AnchorDir = rhelDir
		debian := BackendDebian
		debian.AnchorDir = debianDir
		return &Store{
			Backends: []Backend{rhel, debian},
			LookPath: look,
			RunCommand: func(cmdStr string) (stdout, stderr bytes.Buffer, err error) {
				*ran = cmdStr
				return stdout, stderr, nil
			},
			ReadFile:       fakeOSRelease(""),
			OSReleasePaths: osrelease.DefaultPaths,
		}
	}

	pem := "-----BEGIN CERTIFICATE-----\nabc\n-----END CERTIFICATE-----\n"

	t.Run("rhel", func(t *testing.T) {
		var ran string
		store := newTestStore(onlyBinaries("update-ca-trust"), &ran)

		if err := store.Apply(DefaultBundleFileName, pem); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if ran != "update-ca-trust extract" {
			t.Fatalf("refresh command=%q", ran)
		}
		data, err := os.ReadFile(filepath.Join(rhelDir, DefaultBundleFileName))
		if err != nil {
			t.Fatalf("read anchor: %v", err)
		}
		if string(data) != pem {
			t.Fatalf("anchor content mismatch")
		}
	})

	t.Run("debian", func(t *testing.T) {
		var ran string
		store := newTestStore(onlyBinaries("update-ca-certificates"), &ran)

		if err := store.Apply("custom-ca.crt", pem); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		if ran != "update-ca-certificates" {
			t.Fatalf("refresh command=%q", ran)
		}
		data, err := os.ReadFile(filepath.Join(debianDir, "custom-ca.crt"))
		if err != nil {
			t.Fatalf("read anchor: %v", err)
		}
		if string(data) != pem {
			t.Fatalf("anchor content mismatch")
		}
	})

	t.Run("rejects invalid filename", func(t *testing.T) {
		var ran string
		store := newTestStore(onlyBinaries("update-ca-trust"), &ran)

		for _, name := range []string{"", ".", "..", "../escape.crt", "sub/ca.crt"} {
			if err := store.Apply(name, pem); err == nil {
				t.Fatalf("expected error for filename %q", name)
			}
		}
	})
}
