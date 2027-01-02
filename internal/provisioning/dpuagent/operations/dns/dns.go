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

package dns

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations"
	"github.com/nvidia/doca-platform/internal/provisioning/utils/bash"
	"github.com/nvidia/doca-platform/internal/provisioning/utils/osrelease"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
)

const (
	CondDNSConfigured = "DNSConfigured"

	defaultRootFS       = "/"
	hostsPath           = "/etc/hosts"
	localhostIPv4       = "127.0.0.1"
	localhostName       = "localhost"
	localhostEntry      = "127.0.0.1\tlocalhost\n"
	resolvConfPath      = "/etc/resolv.conf"
	resolvConfBakPath   = "/etc/resolv.conf.bak"
	ResolvConfTarget    = "/var/run/systemd/resolve/resolv.conf"
	resolvedConfPath    = "/etc/systemd/resolved.conf.d/01-dpf.conf"
	nmConfPath          = "/etc/NetworkManager/conf.d/90-dpf.conf"
	resolvedConfContent = `[Resolve]
DNSStubListener=no
`
	nmConfContent = `[main]
dns=none
`
)

// ResolvConfPath returns the resolver file for this OS.
func ResolvConfPath() (string, error) {
	info, err := osrelease.Load(os.ReadFile, nil)
	if err != nil {
		return "", err
	}
	return resolvConfForOS(info)
}

func resolvConfForOS(info osrelease.Info) (string, error) {
	for _, id := range info.IDs() {
		switch id {
		case "rhel", "centos", "fedora":
			return resolvConfPath, nil
		case "debian", "ubuntu":
			return ResolvConfTarget, nil
		}
	}
	return "", fmt.Errorf("no resolver configuration for OS %v", info.IDs())
}

type ConfigureDNS struct {
	rootFS  string
	runBash func(cmd string) (bytes.Buffer, bytes.Buffer, error)
}

func (d *ConfigureDNS) Name() string {
	return "Configure DNS"
}

func (d *ConfigureDNS) ConditionType() string {
	return CondDNSConfigured
}

func (d *ConfigureDNS) ShouldSkip(ctx *operations.Context) bool {
	if ctx.Options.SkipDNSConfig {
		return true
	}

	if ctx.LatestDPU == nil {
		klog.Error("Latest DPU not retrieved, will return error during execution. (this should never happen)")
		return false
	}
	if ctx.LatestDPU.Status.AgentStatus == nil {
		return false
	}
	cond := meta.FindStatusCondition(ctx.LatestDPU.Status.AgentStatus.Conditions, CondDNSConfigured)
	if cond != nil && cond.Status == metav1.ConditionTrue {
		klog.Infof("DNS already configured, skip")
		return true
	}
	return false
}

func (d *ConfigureDNS) ShouldUpdateStatusBeforeContinue(ctx *operations.Context) bool {
	return true
}

// Execute configures local DNS files, ensures /etc/hosts resolves localhost to 127.0.0.1
// before pointing /etc/resolv.conf away from the local stub listener, and masks dnsmasq.
func (d *ConfigureDNS) Execute(execCtx context.Context, optCtx *operations.Context) error {
	if optCtx.LatestDPU == nil {
		return fmt.Errorf("latest DPU not retrieved")
	}

	if d.rootFS == "" {
		d.rootFS = defaultRootFS
	}
	if d.runBash == nil {
		d.runBash = bash.Run
	}

	// Step 1: Ensure /etc/hosts maps localhost to 127.0.0.1 while preserving existing entries.
	// Do this before bypassing the systemd-resolved stub listener so localhost never falls through to upstream DNS.
	if err := ensureLocalhostInHosts(filepath.Join(d.rootFS, hostsPath)); err != nil {
		return fmt.Errorf("failed to ensure localhost in %s: %w", hostsPath, err)
	}

	// Step 2: Create /etc/systemd/resolved.conf.d/01-dpf.conf - Disables DNSStubListener
	if err := ensureFile(filepath.Join(d.rootFS, resolvedConfPath), resolvedConfContent); err != nil {
		return fmt.Errorf("failed to ensure file %s: %w", resolvedConfPath, err)
	}

	// Step 3: Create /etc/NetworkManager/conf.d/90-dpf.conf - Disables NetworkManager DNS
	if err := ensureFile(filepath.Join(d.rootFS, nmConfPath), nmConfContent); err != nil {
		return fmt.Errorf("failed to ensure file %s: %w", nmConfPath, err)
	}

	// Step 4: Rename /etc/resolv.conf to /etc/resolv.conf.bak
	resolvConf := filepath.Join(d.rootFS, resolvConfPath)
	resolvConfBak := filepath.Join(d.rootFS, resolvConfBakPath)
	if err := os.Rename(resolvConf, resolvConfBak); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to backup %s to %s: %w", resolvConfPath, resolvConfBakPath, err)
	}
	klog.Infof("Backed up %s to %s", resolvConfPath, resolvConfBakPath)

	// Step 5: ln -s /var/run/systemd/resolve/resolv.conf /etc/resolv.conf
	if err := os.Symlink(ResolvConfTarget, resolvConf); err != nil {
		return fmt.Errorf("failed to create symlink %s -> %s: %w", resolvConfPath, ResolvConfTarget, err)
	}
	klog.Infof("Created symlink %s -> %s", resolvConfPath, ResolvConfTarget)

	// Step 6: systemctl mask dnsmasq
	if stdout, stderr, err := d.runBash("systemctl mask dnsmasq"); err != nil {
		return fmt.Errorf("failed to mask dnsmasq: %w, stdout: %s, stderr: %s", err, stdout.String(), stderr.String())
	}
	klog.Infof("Successfully masked dnsmasq service")

	return nil
}

// hasLocalhostEntry reports whether content maps 127.0.0.1 to localhost,
// ignoring comments and blank lines.
func hasLocalhostEntry(content []byte) bool {
	for _, line := range strings.Split(string(content), "\n") {
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != localhostIPv4 {
			continue
		}
		for _, host := range fields[1:] {
			if strings.EqualFold(host, localhostName) {
				return true
			}
		}
	}
	return false
}

// ensureLocalhostInHosts ensures path contains a 127.0.0.1 localhost entry while
// preserving all existing entries. It replaces the file atomically when a write is needed.
func ensureLocalhostInHosts(path string) error {
	var existing []byte
	mode := os.FileMode(0644)

	info, err := os.Stat(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("failed to stat %s: %w", path, err)
		}
	} else {
		mode = info.Mode().Perm()
		existing, err = os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("failed to read %s: %w", path, err)
		}
		if hasLocalhostEntry(existing) {
			return nil
		}
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}

	updated := make([]byte, 0, len(localhostEntry)+len(existing))
	updated = append(updated, localhostEntry...)
	updated = append(updated, existing...)

	tmpFile, err := os.CreateTemp(dir, ".hosts.tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create temp file in %s: %w", dir, err)
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmpFile.Write(updated); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to write temp hosts file %s: %w", tmpPath, err)
	}
	if err := tmpFile.Chmod(mode); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to chmod temp hosts file %s: %w", tmpPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("failed to sync temp hosts file %s: %w", tmpPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close temp hosts file %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("failed to replace %s: %w", path, err)
	}
	cleanup = false
	klog.Infof("Added 127.0.0.1 localhost entry to %s", path)
	return nil
}

func ensureFile(path string, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dir, err)
	}

	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		return fmt.Errorf("failed to write file %s: %w", path, err)
	}
	klog.Infof("Successfully created %s", path)
	return nil
}
