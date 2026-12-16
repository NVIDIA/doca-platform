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
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	"k8s.io/utils/ptr"
)

// TestParseMLXConfigQueryHandlesSeparateAsterisk verifies that a leading standalone "*" marker does not shift the parsed parameter name or columns.
func TestParseMLXConfigQueryHandlesSeparateAsterisk(t *testing.T) {
	out := `
Configurations:                              Default         Current         Next Boot
       * PF_NUM_OF_VF_VALID                  False(0)        True(1)         True(1)
       * PF_NUM_OF_VF                        0               8               8
`
	entries := parseMLXConfigQuery(out)
	if got := entries["PF_NUM_OF_VF_VALID"]; got.current != "True(1)" || got.nextBoot != "True(1)" {
		t.Fatalf("unexpected PF_NUM_OF_VF_VALID entry: %+v", got)
	}
	if got := entries["PF_NUM_OF_VF"]; got.current != "8" || got.nextBoot != "8" {
		t.Fatalf("unexpected PF_NUM_OF_VF entry: %+v", got)
	}
}

// TestApplyHostNVConfigAlreadyActive verifies that ApplyHostNVConfig is a no-op when Current and Next Boot values match desired.
func TestApplyHostNVConfigAlreadyActive(t *testing.T) {
	origRun := runMLXConfig
	t.Cleanup(func() { runMLXConfig = origRun })

	var calls [][]string
	runMLXConfig = func(args ...string) (string, error) {
		calls = append(calls, args)
		return `
Configurations:                              Default         Current         Next Boot
         PF_NUM_OF_VF_VALID                  False(0)        True(1)         True(1)
         PF_NUM_OF_VF                        0               8               8
`, nil
	}

	portConfigs := []PortConfig{
		{
			PortNumber: 0,
			NVConfig: &provisioningv1.NVConfig{
				Parameters: []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=8"},
			},
		},
	}

	changed, err := ApplyHostNVConfig("0000:89:00", portConfigs)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if changed {
		t.Fatalf("expected changed=false when current values already match")
	}
	if len(calls) != 1 {
		t.Fatalf("expected 1 mlxconfig query call, got %d: %v", len(calls), calls)
	}
	if !slices.Contains(calls[0], "-e") {
		t.Fatalf("expected query to request extended output with -e, got %v", calls[0])
	}
}

// TestApplyHostNVConfigCorrectsStaleNextBootWithoutPowerCycle verifies that a Next Boot value that differs from desired is staged even when Current matches, without requiring a power cycle.
func TestApplyHostNVConfigCorrectsStaleNextBootWithoutPowerCycle(t *testing.T) {
	origRun := runMLXConfig
	t.Cleanup(func() { runMLXConfig = origRun })

	var calls [][]string
	runMLXConfig = func(args ...string) (string, error) {
		calls = append(calls, args)
		if slices.Contains(args, "q") {
			return `
Configurations:                              Default         Current         Next Boot
         PF_NUM_OF_VF_VALID                  False(0)        True(1)         True(1)
         PF_NUM_OF_VF                        0               8               4
`, nil
		}
		return "Applying... Done!", nil
	}

	portConfigs := []PortConfig{
		{
			PortNumber: 0,
			NVConfig: &provisioningv1.NVConfig{
				Parameters: []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=8"},
			},
		},
	}

	changed, err := ApplyHostNVConfig("0000:89:00", portConfigs)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if changed {
		t.Fatalf("expected changed=false when Current already matches and only Next Boot is corrected")
	}
	if len(calls) != 2 {
		t.Fatalf("expected 2 mlxconfig calls (query + set), got %d: %v", len(calls), calls)
	}
	setCmd := strings.Join(calls[1], " ")
	if !strings.Contains(setCmd, "PF_NUM_OF_VF=8") {
		t.Fatalf("expected stale Next Boot PF_NUM_OF_VF=8 to be staged, got: %s", setCmd)
	}
	if strings.Contains(setCmd, "PF_NUM_OF_VF_VALID") {
		t.Fatalf("expected PF_NUM_OF_VF_VALID to be left alone when Current and Next Boot both match, got: %s", setCmd)
	}
}

// TestApplyHostNVConfigSetsAndRequiresPowerCycle verifies that ApplyHostNVConfig stages changes and returns HostPowerCycleRequiredError.
func TestApplyHostNVConfigSetsAndRequiresPowerCycle(t *testing.T) {
	origRun := runMLXConfig
	t.Cleanup(func() { runMLXConfig = origRun })

	var calls [][]string
	runMLXConfig = func(args ...string) (string, error) {
		calls = append(calls, args)
		if slices.Contains(args, "q") {
			return `
Configurations:                              Default         Current         Next Boot
         PF_NUM_OF_VF_VALID                  False(0)        False(0)        False(0)
         PF_NUM_OF_VF                        0               0               0
`, nil
		}
		return "Applying... Done!", nil
	}

	portConfigs := []PortConfig{
		{
			PortNumber: 0,
			NVConfig: &provisioningv1.NVConfig{
				Force:      ptr.To(true),
				Parameters: []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=8"},
			},
		},
	}

	changed, err := ApplyHostNVConfig("0000:89:00", portConfigs)
	if !changed {
		t.Fatalf("expected changed=true")
	}
	var powerCycleErr *HostPowerCycleRequiredError
	if !errors.As(err, &powerCycleErr) {
		t.Fatalf("expected HostPowerCycleRequiredError, got %v", err)
	}
	if len(calls) != 2 {
		t.Fatalf("expected 2 mlxconfig calls (query + set), got %d: %v", len(calls), calls)
	}
	setCmd := strings.Join(calls[1], " ")
	if !strings.Contains(setCmd, "PF_NUM_OF_VF_VALID=1") || !strings.Contains(setCmd, "PF_NUM_OF_VF=8") {
		t.Fatalf("unexpected mlxconfig set command: %s", setCmd)
	}
	if strings.Contains(setCmd, "--force") {
		t.Fatalf("expected Force to be ignored for host NVConfig, got: %s", setCmd)
	}
}

// TestQueryHostPFVFLimitReturnsNumWhenValidIsOff verifies that QueryHostPFVFLimit returns PF_NUM_OF_VF even when PF_NUM_OF_VF_VALID is off.
func TestQueryHostPFVFLimitReturnsNumWhenValidIsOff(t *testing.T) {
	origRun := runMLXConfig
	t.Cleanup(func() { runMLXConfig = origRun })

	runMLXConfig = func(args ...string) (string, error) {
		return `
Configurations:                              Default         Current         Next Boot
         PF_NUM_OF_VF_VALID                  False(0)        False(0)        False(0)
         PF_NUM_OF_VF                        0               8               8
`, nil
	}

	sriovEnabled, valid, num, err := QueryHostPFVFLimit("0000:89:00.0")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if !sriovEnabled {
		t.Fatalf("expected SRIOV_EN to default to enabled when omitted")
	}
	if valid {
		t.Fatalf("expected PF_NUM_OF_VF_VALID to be reported off")
	}
	if num != 8 {
		t.Fatalf("expected PF_NUM_OF_VF=8 to be returned even when validity is off, got %d", num)
	}
}

// TestSetNumOfVFsReportsOnlyUnsetVFLimitParam verifies that when PF_NUM_OF_VF is set but PF_NUM_OF_VF_VALID is off, only PF_NUM_OF_VF_VALID is reported as unset.
func TestSetNumOfVFsReportsOnlyUnsetVFLimitParam(t *testing.T) {
	origQuery := queryHostPFVFLimit
	t.Cleanup(func() { queryHostPFVFLimit = origQuery })

	queryHostPFVFLimit = func(pfPCI string) (bool, bool, int, error) {
		return true, false, 8, nil
	}

	tmpDir := t.TempDir()
	pfDir := filepath.Join(tmpDir, sysPCIDevicesDir, "0000:89:00.0")
	if err := os.MkdirAll(pfDir, 0755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}

	helper := NewPCIHelper("0000:89:00").SetSysFS(tmpDir).PF(0)
	err := helper.SetNumOfVFs(8)
	var vfLimitErr *HostPFVFLimitNotConfiguredError
	if !errors.As(err, &vfLimitErr) {
		t.Fatalf("expected HostPFVFLimitNotConfiguredError, got %v", err)
	}
	if len(vfLimitErr.UnsetParams) != 1 || vfLimitErr.UnsetParams[0] != "PF_NUM_OF_VF_VALID" {
		t.Fatalf("expected only PF_NUM_OF_VF_VALID to be reported unset, got %v", vfLimitErr.UnsetParams)
	}
}

// TestSetNumOfVFsReturnsHostPFVFLimitNotConfigured verifies that missing sriov_numvfs with unset PF VF limits returns HostPFVFLimitNotConfiguredError.
func TestSetNumOfVFsReturnsHostPFVFLimitNotConfigured(t *testing.T) {
	origQuery := queryHostPFVFLimit
	t.Cleanup(func() { queryHostPFVFLimit = origQuery })

	queryHostPFVFLimit = func(pfPCI string) (bool, bool, int, error) {
		return true, false, 0, nil
	}

	tmpDir := t.TempDir()
	pfDir := filepath.Join(tmpDir, sysPCIDevicesDir, "0000:89:00.0")
	if err := os.MkdirAll(pfDir, 0755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}

	helper := NewPCIHelper("0000:89:00").SetSysFS(tmpDir).PF(0)
	err := helper.SetNumOfVFs(8)
	var vfLimitErr *HostPFVFLimitNotConfiguredError
	if !errors.As(err, &vfLimitErr) {
		t.Fatalf("expected HostPFVFLimitNotConfiguredError, got %v", err)
	}
	if len(vfLimitErr.UnsetParams) != 2 {
		t.Fatalf("expected 2 unset params, got %v", vfLimitErr.UnsetParams)
	}
}

// TestSetNumOfVFsSkipsVFLimitErrorWhenSRIOVDisabled verifies that missing sriov_numvfs does not report HostPFVFLimitNotConfiguredError when SRIOV_EN=0.
func TestSetNumOfVFsSkipsVFLimitErrorWhenSRIOVDisabled(t *testing.T) {
	origQuery := queryHostPFVFLimit
	t.Cleanup(func() { queryHostPFVFLimit = origQuery })

	queryHostPFVFLimit = func(pfPCI string) (bool, bool, int, error) {
		return false, false, 0, nil
	}

	tmpDir := t.TempDir()
	pfDir := filepath.Join(tmpDir, sysPCIDevicesDir, "0000:89:00.0")
	if err := os.MkdirAll(pfDir, 0755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}

	helper := NewPCIHelper("0000:89:00").SetSysFS(tmpDir).PF(0)
	err := helper.SetNumOfVFs(8)
	if err == nil {
		t.Fatalf("expected error for missing sriov_numvfs")
	}
	var vfLimitErr *HostPFVFLimitNotConfiguredError
	if errors.As(err, &vfLimitErr) {
		t.Fatalf("expected generic SR-IOV error when SRIOV_EN=0, got HostPFVFLimitNotConfiguredError: %v", err)
	}
}

// TestQueryHostPFVFLimitReturnsParseError verifies that QueryHostPFVFLimit returns an error when PF_NUM_OF_VF is not parseable as an integer.
func TestQueryHostPFVFLimitReturnsParseError(t *testing.T) {
	origRun := runMLXConfig
	t.Cleanup(func() { runMLXConfig = origRun })

	runMLXConfig = func(args ...string) (string, error) {
		return `
Configurations:                              Default         Current         Next Boot
         PF_NUM_OF_VF_VALID                  False(0)        True(1)         True(1)
         PF_NUM_OF_VF                        0               N/A             N/A
`, nil
	}

	_, _, _, err := QueryHostPFVFLimit("0000:89:00.0")
	if err == nil {
		t.Fatalf("expected parse error for non-integer PF_NUM_OF_VF, got nil")
	}
}

// TestApplyHostNVConfigTwoPassGatedParam verifies that PF_NUM_OF_VF hidden while PF_NUM_OF_VF_VALID=0 is staged in two passes without --force.
func TestApplyHostNVConfigTwoPassGatedParam(t *testing.T) {
	origRun := runMLXConfig
	t.Cleanup(func() { runMLXConfig = origRun })

	var calls [][]string
	queryCount := 0
	runMLXConfig = func(args ...string) (string, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) >= 4 && args[3] == "q" {
			queryCount++
			if queryCount == 1 {
				return `
Configurations:                              Default         Current         Next Boot
         PF_NUM_OF_VF_VALID                  False(0)        False(0)        False(0)
`, nil
			}
			return `
Configurations:                              Default         Current         Next Boot
*        PF_NUM_OF_VF_VALID                  False(0)        False(0)        True(1)
*        PF_NUM_OF_VF                        0               8               0
`, nil
		}
		return "Applying... Done!", nil
	}

	portConfigs := []PortConfig{
		{
			PortNumber: 0,
			NVConfig: &provisioningv1.NVConfig{
				Parameters: []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=16"},
			},
		},
	}

	needsReboot, err := ApplyHostNVConfig("0000:89:00", portConfigs)
	if !needsReboot {
		t.Fatalf("expected power cycle to be required")
	}
	var powerCycleErr *HostPowerCycleRequiredError
	if !errors.As(err, &powerCycleErr) {
		t.Fatalf("expected HostPowerCycleRequiredError, got %v", err)
	}
	if len(calls) != 4 {
		t.Fatalf("expected 4 mlxconfig calls (q, set pass1, q, set pass2), got %d: %v", len(calls), calls)
	}
	wantPass1 := []string{"-d", "0000:89:00.0", "-y", "set", "PF_NUM_OF_VF_VALID=1"}
	wantPass2 := []string{"-d", "0000:89:00.0", "-y", "set", "PF_NUM_OF_VF=16"}
	if strings.Join(calls[1], " ") != strings.Join(wantPass1, " ") {
		t.Fatalf("unexpected pass 1 args: got %v, want %v", calls[1], wantPass1)
	}
	if strings.Join(calls[3], " ") != strings.Join(wantPass2, " ") {
		t.Fatalf("unexpected pass 2 args: got %v, want %v", calls[3], wantPass2)
	}
	for _, c := range calls {
		for _, arg := range c {
			if arg == "--force" {
				t.Fatalf("unexpected --force flag in mlxconfig call: %v", c)
			}
		}
	}
}

// TestApplyHostNVConfigTwoPassSkipsSetWhenNextBootMatches verifies that pass 2 skips mlxconfig set when the newly exposed parameter already has the desired Next Boot value.
func TestApplyHostNVConfigTwoPassSkipsSetWhenNextBootMatches(t *testing.T) {
	origRun := runMLXConfig
	t.Cleanup(func() { runMLXConfig = origRun })

	var calls [][]string
	queryCount := 0
	runMLXConfig = func(args ...string) (string, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) >= 4 && args[3] == "q" {
			queryCount++
			if queryCount == 1 {
				return `
Configurations:                              Default         Current         Next Boot
         PF_NUM_OF_VF_VALID                  False(0)        False(0)        False(0)
`, nil
			}
			return `
Configurations:                              Default         Current         Next Boot
*        PF_NUM_OF_VF_VALID                  False(0)        False(0)        True(1)
*        PF_NUM_OF_VF                        0               8               16
`, nil
		}
		return "Applying... Done!", nil
	}

	portConfigs := []PortConfig{
		{
			PortNumber: 0,
			NVConfig: &provisioningv1.NVConfig{
				Parameters: []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=16"},
			},
		},
	}

	needsReboot, err := ApplyHostNVConfig("0000:89:00", portConfigs)
	if !needsReboot {
		t.Fatalf("expected power cycle to be required")
	}
	var powerCycleErr *HostPowerCycleRequiredError
	if !errors.As(err, &powerCycleErr) {
		t.Fatalf("expected HostPowerCycleRequiredError, got %v", err)
	}
	if len(calls) != 3 {
		t.Fatalf("expected 3 mlxconfig calls (q, set pass1, q) with pass 2 skipped, got %d: %v", len(calls), calls)
	}
}

// TestApplyHostNVConfigTwoPassStillUnsupportedAfterPass1 verifies that a deferred parameter still absent after pass 1 and re-query returns HostNVConfigUnsupportedParamError.
func TestApplyHostNVConfigTwoPassStillUnsupportedAfterPass1(t *testing.T) {
	origRun := runMLXConfig
	t.Cleanup(func() { runMLXConfig = origRun })

	queryCount := 0
	runMLXConfig = func(args ...string) (string, error) {
		if len(args) >= 4 && args[3] == "q" {
			queryCount++
			if queryCount == 1 {
				return `
Configurations:                              Default         Current         Next Boot
         PF_NUM_OF_VF_VALID                  False(0)        False(0)        False(0)
`, nil
			}
			return `
Configurations:                              Default         Current         Next Boot
*        PF_NUM_OF_VF_VALID                  False(0)        False(0)        True(1)
`, nil
		}
		return "Applying... Done!", nil
	}

	portConfigs := []PortConfig{
		{
			PortNumber: 0,
			NVConfig: &provisioningv1.NVConfig{
				Parameters: []string{"PF_NUM_OF_VF_VALID=1", "BOGUS_PARAM=1"},
			},
		},
	}

	_, err := ApplyHostNVConfig("0000:89:00", portConfigs)
	var unsupportedErr *HostNVConfigUnsupportedParamError
	if !errors.As(err, &unsupportedErr) {
		t.Fatalf("expected HostNVConfigUnsupportedParamError, got %v", err)
	}
	if unsupportedErr.Param != "BOGUS_PARAM" {
		t.Fatalf("expected Param=BOGUS_PARAM, got %q", unsupportedErr.Param)
	}
}

// TestApplyHostNVConfigUnsupportedParam verifies that a parameter absent even after pass 1 returns HostNVConfigUnsupportedParamError.
func TestApplyHostNVConfigUnsupportedParam(t *testing.T) {
	origRun := runMLXConfig
	t.Cleanup(func() { runMLXConfig = origRun })

	runMLXConfig = func(args ...string) (string, error) {
		return `
Configurations:                              Default         Current         Next Boot
         PF_NUM_OF_VF_VALID                  False(0)        False(0)        False(0)
`, nil
	}

	portConfigs := []PortConfig{
		{
			PortNumber: 0,
			NVConfig: &provisioningv1.NVConfig{
				Parameters: []string{"NON_EXISTENT_PARAM=1"},
			},
		},
	}

	_, err := ApplyHostNVConfig("0000:89:00", portConfigs)
	var unsupportedErr *HostNVConfigUnsupportedParamError
	if !errors.As(err, &unsupportedErr) {
		t.Fatalf("expected HostNVConfigUnsupportedParamError, got %v", err)
	}
	if unsupportedErr.Param != "NON_EXISTENT_PARAM" {
		t.Fatalf("expected Param=NON_EXISTENT_PARAM, got %q", unsupportedErr.Param)
	}
}

// TestApplyHostNVConfigDeferredParamAlreadyActiveNoReboot verifies that when PF_NUM_OF_VF is hidden only because
// PF_NUM_OF_VF_VALID has a stale Next Boot=0 while Current=1, correcting Next Boot and finding PF_NUM_OF_VF
// Current==desired does not request another host power cycle.
func TestApplyHostNVConfigDeferredParamAlreadyActiveNoReboot(t *testing.T) {
	origRun := runMLXConfig
	t.Cleanup(func() { runMLXConfig = origRun })

	queryCount := 0
	runMLXConfig = func(args ...string) (string, error) {
		if len(args) >= 4 && args[3] == "q" {
			queryCount++
			if queryCount == 1 {
				return `
Configurations:                              Default         Current         Next Boot
         PF_NUM_OF_VF_VALID                  False(0)        True(1)         False(0)
`, nil
			}
			return `
Configurations:                              Default         Current         Next Boot
*        PF_NUM_OF_VF_VALID                  False(0)        True(1)         True(1)
         PF_NUM_OF_VF                        0               8               8
`, nil
		}
		return "Applying... Done!", nil
	}

	portConfigs := []PortConfig{
		{
			PortNumber: 0,
			NVConfig: &provisioningv1.NVConfig{
				Parameters: []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=8"},
			},
		},
	}

	needsReboot, err := ApplyHostNVConfig("0000:89:00", portConfigs)
	if err != nil {
		t.Fatalf("expected no error when Current already matches after correcting stale Next Boot, got %v", err)
	}
	if needsReboot {
		t.Fatalf("expected needsReboot=false when Current already matches")
	}
}

// TestMLXValuesEqual verifies that equivalent integer formats (decimal, 0x hex, leading-zero octal)
// compare equal while preserving named-value comparisons.
func TestMLXValuesEqual(t *testing.T) {
	cases := []struct {
		name     string
		reported string
		desired  string
		want     bool
	}{
		{name: "decimal matches 0x hex", reported: "16", desired: "0x10", want: true},
		{name: "decimal matches 0X hex", reported: "16", desired: "0X10", want: true},
		{name: "decimal matches leading-zero octal", reported: "16", desired: "020", want: true},
		{name: "named enum matches hex", reported: "ENABLE_USER(3)", desired: "0x3", want: true},
		{name: "boolean enum matches octal", reported: "True(1)", desired: "01", want: true},
		{name: "boolean enum matches name", reported: "True(1)", desired: "true", want: true},
		{name: "different hex value does not match", reported: "16", desired: "0x11", want: false},
		{name: "different octal value does not match", reported: "16", desired: "010", want: false},
		{name: "invalid octal does not match", reported: "9", desired: "09", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mlxValuesEqual(tc.reported, tc.desired); got != tc.want {
				t.Fatalf("mlxValuesEqual(%q, %q) = %v, want %v", tc.reported, tc.desired, got, tc.want)
			}
		})
	}
}
