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
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nvidia/doca-platform/internal/provisioning/utils/bash"
	"github.com/nvidia/doca-platform/internal/provisioning/utils/filesystem"
	"github.com/nvidia/doca-platform/internal/provisioning/utils/osrelease"

	"k8s.io/klog/v2"
)

const (
	// DefaultBundleFileName is the default local trust anchor filename.
	DefaultBundleFileName = "dpf-ca.crt"
)

// Backend describes an OS CA trust store implementation.
type Backend struct {
	Name         string
	IDs          []string // os-release IDs and ID_LIKE entries served by this backend
	DetectBinary string
	AnchorDir    string
	RefreshCmd   string
}

// AnchorPath returns the full path where fileName is installed for this backend.
func (b Backend) AnchorPath(fileName string) string {
	return filepath.Join(b.AnchorDir, fileName)
}

var (
	// BackendRHEL is the trust store backend for RHEL-family distributions (RHEL, RHCOS, Fedora).
	BackendRHEL = Backend{
		Name:         "rhel",
		IDs:          []string{"rhel", "fedora"},
		DetectBinary: "update-ca-trust",
		AnchorDir:    "/etc/pki/ca-trust/source/anchors",
		RefreshCmd:   "update-ca-trust extract",
	}

	// BackendDebian is the trust store backend for Debian-family distributions (Debian, Ubuntu).
	BackendDebian = Backend{
		Name:         "debian",
		IDs:          []string{"debian"},
		DetectBinary: "update-ca-certificates",
		AnchorDir:    "/usr/local/share/ca-certificates",
		RefreshCmd:   "update-ca-certificates",
	}

	// DefaultBackends is the ordered list of trust store backends probed during auto-detection.
	DefaultBackends = []Backend{
		BackendRHEL,
		BackendDebian,
	}
)

// Store installs CA trust bundles into the OS trust store using the backend for this OS.
type Store struct {
	Backends       []Backend
	LookPath       func(string) (string, error)
	RunCommand     func(string) (bytes.Buffer, bytes.Buffer, error)
	ReadFile       func(string) ([]byte, error)
	OSReleasePaths []string
}

// NewDefaultStore returns a Store configured with DefaultBackends, exec.LookPath, bash.Run, and the
// os-release files read from the filesystem.
func NewDefaultStore() *Store {
	backends := make([]Backend, len(DefaultBackends))
	copy(backends, DefaultBackends)
	return &Store{
		Backends:       backends,
		LookPath:       exec.LookPath,
		RunCommand:     bash.Run,
		ReadFile:       filesystem.ReadFile,
		OSReleasePaths: osrelease.DefaultPaths,
	}
}

var defaultStore = NewDefaultStore()

// DetectBackend selects the backend for this OS. It matches the os-release identifiers, in order of
// precedence, against each backend's IDs, and the matched backend's DetectBinary must be on PATH.
// Matching by identifier avoids picking the wrong backend on a host that has both tools installed.
// When os-release is unavailable or matches no backend, it falls back to probing, which succeeds only
// if exactly one backend's DetectBinary is on PATH.
func (s *Store) DetectBackend() (Backend, error) {
	info, err := osrelease.Load(s.ReadFile, s.OSReleasePaths)
	if err != nil {
		return s.probeBackend()
	}
	for _, id := range info.IDs() {
		if b, ok := s.backendForID(id); ok {
			return s.requireBinary(b, id)
		}
	}
	return s.probeBackend()
}

func (s *Store) backendForID(id string) (Backend, bool) {
	for _, b := range s.Backends {
		if slices.Contains(b.IDs, id) {
			return b, true
		}
	}
	return Backend{}, false
}

func (s *Store) requireBinary(b Backend, id string) (Backend, error) {
	if _, err := s.LookPath(b.DetectBinary); err != nil {
		return Backend{}, fmt.Errorf("OS %s uses %s, which is not on PATH: %w", id, b.DetectBinary, err)
	}
	return b, nil
}

// probeBackend returns the only backend whose DetectBinary is on PATH. It fails when none is present,
// and when several are, because the OS cannot be told apart from the tools alone.
func (s *Store) probeBackend() (Backend, error) {
	checked := make([]string, 0, len(s.Backends))
	var found []Backend
	for _, b := range s.Backends {
		checked = append(checked, b.DetectBinary)
		if _, err := s.LookPath(b.DetectBinary); err == nil {
			found = append(found, b)
		}
	}

	switch len(found) {
	case 0:
		return Backend{}, fmt.Errorf("no supported CA trust store command found (checked %s)", strings.Join(checked, ", "))
	case 1:
		return found[0], nil
	default:
		names := make([]string, 0, len(found))
		for _, b := range found {
			names = append(names, b.DetectBinary)
		}
		return Backend{}, fmt.Errorf("cannot choose a CA trust store: %s are all on PATH and the OS could not be identified from os-release", strings.Join(names, ", "))
	}
}

// Apply writes bundlePEM to fileName in the detected backend's anchor directory and refreshes the trust store.
func (s *Store) Apply(fileName, bundlePEM string) error {
	if fileName == "" || fileName == "." || fileName == ".." || filepath.Base(fileName) != fileName {
		return fmt.Errorf("invalid trust bundle filename %q", fileName)
	}

	backend, err := s.DetectBackend()
	if err != nil {
		return err
	}

	path := backend.AnchorPath(fileName)
	if err := filesystem.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create trust bundle directory: %w", err)
	}
	if err := filesystem.AtomicWrite(path, []byte(bundlePEM), 0o644); err != nil {
		return fmt.Errorf("write trust bundle file %s: %w", path, err)
	}
	klog.Infof("CA trust bundle: wrote %s (backend=%s)", path, backend.Name)

	stdout, stderr, err := s.RunCommand(backend.RefreshCmd)
	if err != nil {
		return fmt.Errorf("run %s: %w, stdout: %s, stderr: %s", backend.RefreshCmd, err, stdout.String(), stderr.String())
	}
	return nil
}

// Apply writes bundlePEM to fileName in the OS-specific anchor path and refreshes the system trust store.
func Apply(fileName, bundlePEM string) error {
	return defaultStore.Apply(fileName, bundlePEM)
}
