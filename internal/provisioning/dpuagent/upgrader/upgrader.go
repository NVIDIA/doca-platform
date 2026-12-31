//go:build linux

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

package upgrader

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/nvidia/doca-platform/internal/provisioning/constants"
	"github.com/nvidia/doca-platform/internal/provisioning/utils/filesystem"
)

const (
	systemctl    = "/usr/bin/systemctl"
	agentService = "dpu-agent.service"
	// ExtraFiles[0] is fd 3 in the child. dpkg can reopen the DEB inside
	// the chroot without staging it on the DPU.
	packageFD = "/proc/self/fd/3"
)

type hostCommand func(ctx context.Context, pkg *os.File, path string, args ...string) error

// Run installs the bundled dpu-agent DEB on an Ubuntu DPU.
func Run(ctx context.Context, flags []string) error {
	return upgrade(ctx, flags, "/bundle/dpu-agent.deb", constants.DPUAgentUpgradeHostRoot, runOnHost)
}

func upgrade(ctx context.Context, flags []string, packagePath, hostRoot string, run hostCommand) error {
	if len(flags) == 0 {
		return fmt.Errorf("no dpuagent flags provided")
	}

	pkg, err := os.Open(packagePath)
	if err != nil {
		return fmt.Errorf("open bundled package: %w", err)
	}
	defer func() { _ = pkg.Close() }()

	// Once the service is stopped, use the Pod's termination grace period to
	// finish installation and restart it even if the Pod is being replaced.
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	if err := run(ctx, nil, systemctl, "stop", agentService); err != nil {
		return fmt.Errorf("stop %s: %w", agentService, err)
	}
	if err := run(ctx, pkg, "/usr/bin/dpkg", "--install", packageFD); err != nil {
		return fmt.Errorf("install dpu-agent.deb: %w", err)
	}

	// Only an in-place upgrade should trigger reconfiguration on the next start.
	conf := filepath.Join(hostRoot, "/opt/dpf/dpuagent.conf")
	if err := filesystem.AtomicWrite(conf, []byte(strings.Join(flags, "\n")+"\n"), 0600); err != nil {
		return fmt.Errorf("write dpuagent.conf: %w", err)
	}
	runDir := filepath.Join(hostRoot, constants.DPUAgentRunDir)
	if err := os.MkdirAll(runDir, 0755); err != nil {
		return fmt.Errorf("create agent run directory: %w", err)
	}
	if err := filesystem.AtomicWrite(filepath.Join(runDir, constants.DPUAgentReconfigMarkerFileName), nil, 0600); err != nil {
		return fmt.Errorf("create reconfig marker: %w", err)
	}
	// Older packages disable the unit in their removal script, even on
	// upgrades. Enable reloads the installed unit before starting it.
	if err := run(ctx, nil, systemctl, "enable", "--now", agentService); err != nil {
		return fmt.Errorf("enable and start %s: %w", agentService, err)
	}
	return nil
}

func runOnHost(ctx context.Context, pkg *os.File, path string, args ...string) error {
	if path == systemctl {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: constants.DPUAgentUpgradeHostRoot}
	cmd.Dir = "/"
	cmd.Env = []string{
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin",
		"HOME=/root",
		"DEBIAN_FRONTEND=noninteractive",
		"SYSTEMD_IGNORE_CHROOT=1",
	}
	if pkg != nil {
		cmd.ExtraFiles = []*os.File{pkg}
	}
	_, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) != 0 {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exit.Stderr)))
	}
	return err
}
