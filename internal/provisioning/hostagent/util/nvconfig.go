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

package util

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"k8s.io/klog/v2"
)

// HostPowerCycleRequiredError indicates that host PF NVConfig changes were staged and require a host power cycle.
type HostPowerCycleRequiredError struct {
	Ports []int32
}

// Error implements the error interface.
func (e *HostPowerCycleRequiredError) Error() string {
	return fmt.Sprintf("host PF NVConfig changes staged on ports %v; host power cycle required before creating host VFs", e.Ports)
}

// HostPFVFLimitNotConfiguredError indicates that sriov_numvfs is missing because PF_NUM_OF_VF_VALID or PF_NUM_OF_VF is unset on the host PF.
type HostPFVFLimitNotConfiguredError struct {
	PFPath      string
	UnsetParams []string
}

// Error implements the error interface.
func (e *HostPFVFLimitNotConfiguredError) Error() string {
	return fmt.Sprintf(
		"cannot configure SR-IOV on PF %s: sriov_numvfs sysfs missing because host PF NVConfig parameters %v are not active; "+
			"configure them via spec.hostNetworkInterfaceConfigs[].nvconfig or mlxconfig and power cycle the host",
		e.PFPath, e.UnsetParams,
	)
}

// HostNVConfigUnsupportedParamError indicates that a host PF does not support a requested NVConfig parameter.
type HostNVConfigUnsupportedParamError struct {
	PF    string
	Param string
	Err   error
}

// Error implements the error interface.
func (e *HostNVConfigUnsupportedParamError) Error() string {
	if e.Param != "" {
		return fmt.Sprintf("host PF %s does not support NVConfig parameter %s", e.PF, e.Param)
	}
	return fmt.Sprintf("host PF %s does not support requested NVConfig parameter: %v", e.PF, e.Err)
}

// Unwrap returns the underlying error when present.
func (e *HostNVConfigUnsupportedParamError) Unwrap() error {
	return e.Err
}

type mlxConfigEntry struct {
	current  string
	nextBoot string
}

// runMLXConfig executes mlxconfig with the given arguments. Overridden in unit tests.
var runMLXConfig = func(args ...string) (string, error) {
	out, err := exec.Command("mlxconfig", args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("mlxconfig %s failed: %w (output: %s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// ApplyHostNVConfig applies host PF NVConfig parameters from portConfigs via mlxconfig.
// It returns true if any parameter's current value differs from the desired value and a host power cycle is required.
func ApplyHostNVConfig(pciAddress string, portConfigs []PortConfig) (bool, error) {
	pciHelper := NewPCIHelper(pciAddress)
	var changedPorts []int32

	for _, pc := range portConfigs {
		if pc.NVConfig == nil || len(pc.NVConfig.Parameters) == 0 {
			continue
		}

		pfPCI := filepath.Base(pciHelper.PF(int(pc.PortNumber)).Path())
		desired := make([]struct{ name, value string }, 0, len(pc.NVConfig.Parameters))
		for _, raw := range pc.NVConfig.Parameters {
			name, val, ok := strings.Cut(raw, "=")
			if !ok {
				return false, fmt.Errorf("invalid NVConfig parameter %q for port %d: expected KEY=VALUE", raw, pc.PortNumber)
			}
			name = strings.TrimSpace(name)
			val = strings.TrimSpace(val)
			desired = append(desired, struct{ name, value string }{
				name:  name,
				value: val,
			})
		}

		// Query without explicit parameter names so gated parameters (e.g. PF_NUM_OF_VF while PF_NUM_OF_VF_VALID=0)
		// do not fail the query. -e requests extended output with Default, Current and Next Boot columns.
		queryOut, err := runMLXConfig("-d", pfPCI, "-e", "q")
		if err != nil {
			return false, fmt.Errorf("failed to query host PF %s NVConfig: %w", pfPCI, err)
		}
		entries := parseMLXConfigQuery(queryOut)

		// Apply parameters in up to two passes without --force so gated parameters can be staged in one reboot:
		// firmware hides gated parameters (such as PF_NUM_OF_VF) until their enabling flag (PF_NUM_OF_VF_VALID=1)
		// is staged. Pass 1 sets all currently visible parameters; if any requested parameters were absent, we
		// re-query so newly exposed parameters appear, then stage them in pass 2 (or report them unsupported).
		var pass1Set []string
		var deferred []struct{ name, value string }
		portNeedsReboot := false
		for _, p := range desired {
			entry, exists := entries[strings.ToUpper(p.name)]
			if !exists {
				// Parameter is currently hidden or unsupported. Defer it to pass 2 after pass 1 runs
				// (e.g. setting PF_NUM_OF_VF_VALID=1 exposes PF_NUM_OF_VF without requiring --force).
				// Do not set portNeedsReboot yet: evaluate Current vs desired after the re-query.
				klog.Infof("Host PF %s (port %d) NVConfig %s: not visible in initial query (desired=%s), deferring to pass 2",
					pfPCI, pc.PortNumber, p.name, p.value)
				deferred = append(deferred, p)
				continue
			}
			klog.Infof("Host PF %s (port %d) NVConfig %s (pass 1): current=%s nextBoot=%s desired=%s",
				pfPCI, pc.PortNumber, p.name, entry.current, entry.nextBoot, p.value)
			if mlxValuesEqual(entry.current, p.value) {
				// Current already matches, so no power cycle is needed. A stale Next Boot value would
				// take effect on the next reset, so correct it without marking the port as changed.
				if !mlxValuesEqual(entry.nextBoot, p.value) {
					pass1Set = append(pass1Set, fmt.Sprintf("%s=%s", p.name, p.value))
				}
				continue
			}
			portNeedsReboot = true
			if mlxValuesEqual(entry.nextBoot, p.value) {
				continue
			}
			pass1Set = append(pass1Set, fmt.Sprintf("%s=%s", p.name, p.value))
		}

		if len(pass1Set) > 0 {
			if err := setHostPFNVConfig(pfPCI, pc.PortNumber, "pass 1", pass1Set); err != nil {
				return false, err
			}
		}

		if len(deferred) > 0 {
			if len(pass1Set) > 0 {
				// Re-query after pass 1 so newly exposed gated parameters (e.g. PF_NUM_OF_VF) appear.
				queryOut, err = runMLXConfig("-d", pfPCI, "-e", "q")
				if err != nil {
					return false, fmt.Errorf("failed to re-query host PF %s NVConfig: %w", pfPCI, err)
				}
				entries = parseMLXConfigQuery(queryOut)
			}

			var pass2Set []string
			for _, p := range deferred {
				entry, exists := entries[strings.ToUpper(p.name)]
				if !exists {
					return false, &HostNVConfigUnsupportedParamError{PF: pfPCI, Param: p.name}
				}
				klog.Infof("Host PF %s (port %d) NVConfig %s (pass 2): current=%s nextBoot=%s desired=%s",
					pfPCI, pc.PortNumber, p.name, entry.current, entry.nextBoot, p.value)
				if mlxValuesEqual(entry.current, p.value) {
					if !mlxValuesEqual(entry.nextBoot, p.value) {
						pass2Set = append(pass2Set, fmt.Sprintf("%s=%s", p.name, p.value))
					}
					continue
				}
				portNeedsReboot = true
				if mlxValuesEqual(entry.nextBoot, p.value) {
					continue
				}
				pass2Set = append(pass2Set, fmt.Sprintf("%s=%s", p.name, p.value))
			}

			if len(pass2Set) > 0 {
				if err := setHostPFNVConfig(pfPCI, pc.PortNumber, "pass 2", pass2Set); err != nil {
					return false, err
				}
			}
		}

		if portNeedsReboot {
			changedPorts = append(changedPorts, pc.PortNumber)
		}
	}

	if len(changedPorts) > 0 {
		return true, &HostPowerCycleRequiredError{Ports: changedPorts}
	}
	return false, nil
}

// setHostPFNVConfig applies KEY=VALUE parameters to a host PF via mlxconfig without --force.
func setHostPFNVConfig(pfPCI string, portNumber int32, pass string, params []string) error {
	// Force is documented as ignored under spec.hostNetworkInterfaceConfigs[].nvconfig, so --force is never passed here.
	setArgs := make([]string, 0, 4+len(params))
	setArgs = append(setArgs, "-d", pfPCI, "-y", "set")
	setArgs = append(setArgs, params...)
	klog.Infof("Applying host PF NVConfig on %s (port %d, %s): %v", pfPCI, portNumber, pass, params)
	if out, err := runMLXConfig(setArgs...); err != nil {
		if strings.Contains(out, "doesn't support") {
			return &HostNVConfigUnsupportedParamError{PF: pfPCI, Err: err}
		}
		return fmt.Errorf("failed to set host PF %s NVConfig: %w", pfPCI, err)
	}
	return nil
}

// QueryHostPFVFLimit queries SRIOV_EN, PF_NUM_OF_VF_VALID and PF_NUM_OF_VF on a host PF via mlxconfig.
func QueryHostPFVFLimit(pfPCI string) (bool, bool, int, error) {
	out, err := runMLXConfig("-d", pfPCI, "-e", "q")
	if err != nil {
		return false, false, 0, err
	}
	entries := parseMLXConfigQuery(out)
	sriovEnabled := true
	if sriovEntry, ok := entries["SRIOV_EN"]; ok {
		sriovEnabled = isMLXTruthy(sriovEntry.current)
	}
	// Report PF_NUM_OF_VF even when the validity flag is off, so callers can tell which parameter is unset.
	valid := false
	if validEntry, ok := entries["PF_NUM_OF_VF_VALID"]; ok {
		valid = isMLXTruthy(validEntry.current)
	}
	numEntry, hasNum := entries["PF_NUM_OF_VF"]
	if !hasNum {
		return sriovEnabled, valid, 0, nil
	}
	n, err := parseMLXInt(numEntry.current)
	if err != nil {
		return sriovEnabled, valid, 0, fmt.Errorf("failed to parse PF_NUM_OF_VF value %q on %s: %w", numEntry.current, pfPCI, err)
	}
	return sriovEnabled, valid, n, nil
}

// parseMLXConfigQuery parses the tabular output of `mlxconfig -d <dev> -e q` into a map keyed by upper-case parameter name.
func parseMLXConfigQuery(output string) map[string]mlxConfigEntry {
	result := make(map[string]mlxConfigEntry)
	hasHeader := strings.Contains(output, "Configurations:")
	inSection := !hasHeader
	for _, line := range strings.Split(output, "\n") {
		if !inSection {
			if strings.HasPrefix(strings.TrimSpace(line), "Configurations:") {
				inSection = true
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == "*" {
			fields = fields[1:]
		}
		if len(fields) < 4 {
			continue
		}
		name := strings.TrimPrefix(fields[0], "*")
		// mlxconfig table columns: Name, Default, Current, Next Boot
		result[strings.ToUpper(name)] = mlxConfigEntry{
			current:  fields[2],
			nextBoot: fields[3],
		}
	}
	return result
}

// mlxValuesEqual compares an mlxconfig reported value (e.g. "True(1)" or "8") against a desired value (e.g. "1" or "8").
// mlxValuesEqual compares an mlxconfig-reported value (e.g. "True(1)", "16", "0x10") against a desired value.
// Numeric values are compared by their integer value using mlxconfig rules (decimal, 0x hex, leading-zero octal),
// while named values keep case-insensitive string matching.
func mlxValuesEqual(reported, desired string) bool {
	if strings.EqualFold(reported, desired) {
		return true
	}
	// Handle mlxconfig "True(1)" / "False(0)" format.
	if openIdx := strings.Index(reported, "("); openIdx >= 0 && strings.HasSuffix(reported, ")") {
		inner := reported[openIdx+1 : len(reported)-1]
		if strings.EqualFold(inner, desired) {
			return true
		}
		prefix := reported[:openIdx]
		if strings.EqualFold(prefix, desired) {
			return true
		}
	}
	if repInt, err := parseMLXInt(reported); err == nil {
		if desInt, err := parseMLXInt(desired); err == nil {
			return repInt == desInt
		}
	}
	return false
}

// isMLXTruthy reports whether an mlxconfig value represents boolean true / 1.
func isMLXTruthy(val string) bool {
	return mlxValuesEqual(val, "1") || mlxValuesEqual(val, "True")
}

// parseMLXInt parses an integer from an mlxconfig value, supporting "Name(N)" and plain integers
// in decimal, 0x/0X hex, or leading-zero octal format.
func parseMLXInt(val string) (int, error) {
	if n, err := ParseNVConfigInt(val); err == nil {
		return n, nil
	}
	if openIdx := strings.Index(val, "("); openIdx >= 0 && strings.HasSuffix(val, ")") {
		return ParseNVConfigInt(val[openIdx+1 : len(val)-1])
	}
	return 0, fmt.Errorf("not an integer: %q", val)
}

// ParseNVConfigInt parses an NVConfig integer value the way mlxconfig reads it: a 0x or 0X prefix
// is hex, a leading zero (for example 010) is octal, and anything else is decimal. An optional
// leading minus sign applies to any of these. Values that are not valid in their base (for example
// 09) return an error.
func ParseNVConfigInt(val string) (int, error) {
	val = strings.TrimSpace(val)
	// The sign stays attached to the digits so strconv.ParseInt can accept the minimum int, whose magnitude overflows.
	sign := ""
	body := val
	if rest, ok := strings.CutPrefix(body, "-"); ok {
		sign = "-"
		body = rest
	}
	base := 10
	switch {
	case len(body) > 2 && (strings.HasPrefix(body, "0x") || strings.HasPrefix(body, "0X")):
		base, body = 16, body[2:]
	case len(body) > 1 && body[0] == '0':
		base = 8
	}
	n, err := strconv.ParseInt(sign+body, base, 0)
	return int(n), err
}
