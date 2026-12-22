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
	"errors"
	"fmt"
	"os/exec"
	"time"
)

const (
	defaultPLDMUnpackScript = "/opt/pldm-unpack/fwpkg_unpack.py"
	pldmUnpackTimeout       = 2 * time.Minute
)

// PLDMUnpacker unpacks one platform PLDM firmware bundle.
type PLDMUnpacker interface {
	Unpack(ctx context.Context, packagePath, outputDir string) ([]unpackedComponent, error)
}

// CommandPLDMUnpacker runs the unpack script shipped in the registry image.
type CommandPLDMUnpacker struct {
	ScriptPath string
}

// Unpack runs the configured unpack script with a bounded execution time and parses its
// component inventory.
func (u CommandPLDMUnpacker) Unpack(
	ctx context.Context,
	packagePath, outputDir string,
) ([]unpackedComponent, error) {
	scriptPath := u.ScriptPath
	if scriptPath == "" {
		scriptPath = defaultPLDMUnpackScript
	}
	unpackCtx, cancel := context.WithTimeout(ctx, pldmUnpackTimeout)
	defer cancel()

	output, err := exec.CommandContext(
		unpackCtx,
		"python3",
		scriptPath,
		"--unpack",
		"--outdir",
		outputDir,
		packagePath,
	).Output()
	if err != nil {
		if unpackCtx.Err() != nil {
			return nil, fmt.Errorf("unpack platform PLDM bundle: %w", unpackCtx.Err())
		}
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			return nil, fmt.Errorf("unpack platform PLDM bundle: %w: %s", err, exitError.Stderr)
		}
		return nil, fmt.Errorf("unpack platform PLDM bundle: %w", err)
	}
	components, err := parseUnpackOutput(string(output))
	if err != nil {
		return nil, err
	}
	return components, nil
}
