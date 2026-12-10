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

package osrelease

import (
	"os"
	"slices"
	"testing"
)

func fakeReadFile(files map[string]string) func(string) ([]byte, error) {
	return func(name string) ([]byte, error) {
		content, ok := files[name]
		if !ok {
			return nil, os.ErrNotExist
		}
		return []byte(content), nil
	}
}

func TestParse(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantIDs []string
		wantErr bool
	}{
		{
			name:    "ubuntu",
			content: "NAME=\"Ubuntu\"\nID=ubuntu\nID_LIKE=debian\n",
			wantIDs: []string{"ubuntu", "debian"},
		},
		{
			name:    "rhcos with comments and CRLF line endings",
			content: "# generated file\nID=\"rhcos\"\nID_LIKE=\"rhel fedora\"\r\n",
			wantIDs: []string{"rhcos", "rhel", "fedora"},
		},
		{
			name:    "fedora without ID_LIKE",
			content: "ID=fedora\n",
			wantIDs: []string{"fedora"},
		},
		{
			name:    "single quoted value",
			content: "ID='debian'\n",
			wantIDs: []string{"debian"},
		},
		{
			name:    "unrecognized distribution",
			content: "ID=arch\n",
			wantIDs: []string{"arch"},
		},
		{
			name:    "missing ID is an error",
			content: "NAME=Foo\n",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			info, err := Parse([]byte(tc.content))
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if got := info.IDs(); !slices.Equal(got, tc.wantIDs) {
				t.Fatalf("IDs()=%v want %v", got, tc.wantIDs)
			}
		})
	}
}

// TestParseFixtures parses real os-release files captured from distributions.
func TestParseFixtures(t *testing.T) {
	tests := []struct {
		name    string
		file    string
		wantIDs []string
	}{
		{
			name:    "fedora 42 container image",
			file:    "testdata/fedora.os-release",
			wantIDs: []string{"fedora"},
		},
		{
			name:    "ubuntu 22.04",
			file:    "testdata/ubuntu.os-release",
			wantIDs: []string{"ubuntu", "debian"},
		},
		{
			name:    "rhcos on a DPU",
			file:    "testdata/rhcos-dpu.os-release",
			wantIDs: []string{"rhel", "centos", "fedora"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			content, err := os.ReadFile(tc.file)
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}

			info, err := Parse(content)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if got := info.IDs(); !slices.Equal(got, tc.wantIDs) {
				t.Fatalf("IDs()=%v want %v", got, tc.wantIDs)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	const (
		etcUbuntu = "ID=ubuntu\nID_LIKE=debian\n"
		usrRHCOS  = "ID=rhcos\nID_LIKE=\"rhel fedora\"\n"
	)

	t.Run("prefers /etc/os-release", func(t *testing.T) {
		info, err := Load(fakeReadFile(map[string]string{
			"/etc/os-release":     etcUbuntu,
			"/usr/lib/os-release": usrRHCOS,
		}), DefaultPaths)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if want := []string{"ubuntu", "debian"}; !slices.Equal(info.IDs(), want) {
			t.Fatalf("IDs()=%v want %v", info.IDs(), want)
		}
	})

	t.Run("falls back to /usr/lib/os-release", func(t *testing.T) {
		info, err := Load(fakeReadFile(map[string]string{
			"/usr/lib/os-release": usrRHCOS,
		}), nil)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if want := []string{"rhcos", "rhel", "fedora"}; !slices.Equal(info.IDs(), want) {
			t.Fatalf("IDs()=%v want %v", info.IDs(), want)
		}
	})

	t.Run("skips an unparsable /etc/os-release", func(t *testing.T) {
		info, err := Load(fakeReadFile(map[string]string{
			"/etc/os-release":     "NAME=broken\n",
			"/usr/lib/os-release": usrRHCOS,
		}), DefaultPaths)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if want := []string{"rhcos", "rhel", "fedora"}; !slices.Equal(info.IDs(), want) {
			t.Fatalf("IDs()=%v want %v", info.IDs(), want)
		}
	})

	t.Run("error when no file is usable", func(t *testing.T) {
		if _, err := Load(fakeReadFile(nil), DefaultPaths); err == nil {
			t.Fatal("expected error")
		}
	})
}
