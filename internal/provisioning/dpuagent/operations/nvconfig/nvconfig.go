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

package nvconfig

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations"
	"github.com/nvidia/doca-platform/internal/provisioning/utils/bash"
	nvconfigutil "github.com/nvidia/doca-platform/internal/provisioning/utils/nvconfig"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

const CondNVConfigApplied = "NVConfigApplied"

type nvParam struct {
	name  string
	value string
}

type ConfigureNVConfig struct {
	runBash func(cmd string) (bytes.Buffer, bytes.Buffer, error)
}

// pciParams is one PCI function paired with its resolved apply plan.
type pciParams struct {
	pci string
	operations.NVConfigParams
}

func (n *ConfigureNVConfig) Name() string {
	return "NVConfig"
}

func (n *ConfigureNVConfig) ConditionType() string {
	return CondNVConfigApplied
}

func (n *ConfigureNVConfig) ShouldSkip(ctx *operations.Context) bool {
	if ctx.Options.SkipNVConfig {
		return true
	}
	// In-process reconfig must apply the live flavor even when a previous Run()
	// already reported NVConfigApplied=True. So must a pipeline restarted on a
	// flavor update: the leftover condition was recorded against the old flavor.
	// After an OS reboot both flags are false, so the same-boot skip below still
	// avoids a redundant mlxconfig set.
	if ctx.ReapplyConfig || ctx.FlavorUpdated {
		return false
	}
	if ctx.LatestDPU == nil {
		klog.Error("Latest DPU not retrieved, will return error during execution. (this should never happen)")
		return false
	}
	if ctx.LatestDPU.Status.AgentStatus == nil {
		klog.Infof("NVConfig execute: no prior agent status condition found")
		return false
	}
	cond := meta.FindStatusCondition(ctx.LatestDPU.Status.AgentStatus.Conditions, CondNVConfigApplied)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		return false
	}
	// Legacy boot-ID path always skips once NVConfigApplied is True.
	// The device-query path must re-run while the DPU is still in DPU Config, so multi-pass
	// deferred parameters can converge across reboots. Once the DPU has passed DPU Config,
	// skip it so ARM boots do not run --with_default and clobber host PF NVConfig.
	if !ctx.RebootMethodDiscovery || nvConfigCompletedPhase(ctx.LatestDPU.Status) {
		klog.Infof("NVConfig skip: already configured (phase=%s previousPhase=%s reason=%s lastTransition=%s)",
			ctx.LatestDPU.Status.Phase, ctx.LatestDPU.Status.PreviousPhase,
			cond.Reason, cond.LastTransitionTime.Format(time.RFC3339))
		return true
	}
	return false
}

// nvConfigCompletedPhase reports whether the DPU has already passed DPU Config, so DPU-side
// NVConfig has converged. A DPURebooting entered from Host Network Configuration is the
// host NVConfig power cycle, which also means DPU Config is complete.
func nvConfigCompletedPhase(status provisioningv1.DPUStatus) bool {
	switch status.Phase {
	case provisioningv1.DPUHostNetworkConfiguration,
		provisioningv1.DPUClusterConfig,
		provisioningv1.DPUServiceReadiness,
		provisioningv1.DPUNodeEffectRemoval,
		provisioningv1.DPUReady:
		return true
	case provisioningv1.DPURebooting:
		return status.PreviousPhase == provisioningv1.DPUHostNetworkConfiguration
	default:
		return false
	}
}

func (n *ConfigureNVConfig) ShouldUpdateStatusBeforeContinue(ctx *operations.Context) bool {
	// Must update status before continuing, because the condition is used to check if the NVConfig has been configured.
	return true
}

func (n *ConfigureNVConfig) Execute(execCtx context.Context, optCtx *operations.Context) error {
	if optCtx.LatestDPU == nil {
		klog.Error("Latest DPU not retrieved. This should never happen.")
		return fmt.Errorf("latest DPU not retrieved")
	}

	if n.runBash == nil {
		n.runBash = bash.Run
	}
	klog.Infof("NVConfig start: dpu=%s/%s phase=%s rebootMethodDiscovery=%t flavorNVConfigCount=%d",
		optCtx.LatestDPU.Namespace, optCtx.LatestDPU.Name, optCtx.LatestDPU.Status.Phase, optCtx.RebootMethodDiscovery, len(optCtx.DPUFlavor.Spec.NVConfig))

	// 1–2. Resolve PCI → NVConfig params once (shared with ReleaseHostOSInit).
	resolved, err := EnsureResolved(optCtx)
	if err != nil {
		return fmt.Errorf("get devices from devlink: %w", err)
	}
	// Outside zero-trust the agent reaches the kube-apiserver through the host agent, which cannot
	// run while the host is held, so the hold could never be released. Guarded here rather than in
	// resolve so ReleaseHostOSInit can still clear a hold that is already programmed.
	if resolved.HostOSInitRequired && !optCtx.Options.ZeroTrustMode {
		return fmt.Errorf("%s requires zero-trust mode", nvconfigutil.DelayHostOSInitParam)
	}
	pciToParams := resolved.PCIToParams
	if len(pciToParams) == 0 {
		return fmt.Errorf("no physical ports found from devlink")
	}
	klog.Infof("NVConfig desired params by PCI: %v", pciToParams)

	// 3. Build a deterministic PCI order and group reset-only devices first.
	// In legacy flow, we reset all devices first, then apply set per device.
	ordered := make([]pciParams, 0, len(pciToParams))
	pciKeys := make([]string, 0, len(pciToParams))
	for pci := range pciToParams {
		pciKeys = append(pciKeys, pci)
	}
	sort.Strings(pciKeys)
	for _, pci := range pciKeys {
		if pciToParams[pci].Params == "" {
			ordered = append(ordered, pciParams{pci: pci, NVConfigParams: pciToParams[pci]})
		}
	}
	for _, pci := range pciKeys {
		if pciToParams[pci].Params != "" {
			ordered = append(ordered, pciParams{pci: pci, NVConfigParams: pciToParams[pci]})
		}
	}

	// 4. Execute mlxconfig.
	// RebootMethodDiscovery is set at agent start (see dpuagent MFT version probe logs).
	// false (legacy): reset all target PCI devices, then set the full flavor list per PCI.
	// true (device-query): --with_default set only; filterParamsForSet queries mlxconfig before each set.
	if !optCtx.RebootMethodDiscovery {
		return n.applyLegacy(ordered)
	}
	if err := n.applyDeviceQuery(optCtx, ordered); err != nil {
		return err
	}
	klog.Infof("NVConfig done: dpu=%s/%s condMessage=%q", optCtx.LatestDPU.Namespace, optCtx.LatestDPU.Name, optCtx.CondMessage)
	return nil
}

// applyLegacy resets every target PCI device, then sets the full flavor list per device.
// It never queries the device, so there is no deferred list to build.
func (n *ConfigureNVConfig) applyLegacy(ordered []pciParams) error {
	for _, pair := range ordered {
		if err := n.runMlxconfig(pair.pci, "reset", ""); err != nil {
			return err
		}
	}
	for _, pair := range ordered {
		pci, params := pair.pci, pair.Params
		if params == "" {
			continue
		}
		klog.Infof("Setting NVConfig params on device %s: %s", pci, params)
		if err := n.runMlxconfig(pci, setOp(false, pair.Force), params); err != nil {
			return err
		}
	}
	return nil
}

// applyDeviceQuery sets each device with --with_default, consulting mlxconfig q first so that
// parameters firmware does not expose yet are deferred rather than rejected.
func (n *ConfigureNVConfig) applyDeviceQuery(optCtx *operations.Context, ordered []pciParams) error {
	optCtx.DeferredNVConfigParams = nil
	for _, pair := range ordered {
		pci, params := pair.pci, pair.Params
		klog.Infof("Passed NVConfig params on device %s: %s", pci, params)
		if params == "" {
			// Avoid mlxconfig reset (which always forces a device reset). Use --with_default set
			// with a parameter that equals its default (e.g. BOOT_DBG_LOG=0), so the config is
			// unchanged but no reset is triggered when current configuration equal to default.
			if err := n.runMlxconfig(pci, setOp(true, false), "BOOT_DBG_LOG=0"); err != nil {
				return err
			}
			continue
		}
		if pair.Force {
			// Forced batches skip the mlxconfig q filter entirely, so nothing is deferred and
			// filterParamsForSet's plan log never runs. Log the batch here instead, otherwise a
			// forced apply leaves no record of what was sent.
			forced := joinParamEntries(parseParamEntries(params))
			klog.Infof("NVConfig forced plan for device %s: requested=%s (mlxconfig q filter skipped)", pci, forced)
			klog.Infof("Setting NVConfig params on device %s: %s", pci, forced)
			if err := n.runMlxconfig(pci, setOp(true, true), forced); err != nil {
				return err
			}
			continue
		}
		resolved, resolveErr := n.filterParamsForSet(optCtx, pci, params)
		if resolveErr != nil {
			return resolveErr
		}
		klog.Infof("Setting NVConfig params on device %s: %s", pci, resolved)
		if resolved == "" {
			if err := n.runMlxconfig(pci, setOp(true, false), "BOOT_DBG_LOG=0"); err != nil {
				return err
			}
			continue
		}
		if err := n.runMlxconfig(pci, setOp(true, false), resolved); err != nil {
			return err
		}
	}
	return nil
}

// Possible nvconfigs input (per DPUFlavor CRD validation):
//   - Empty: [] — no config; every PCI gets "" (reset-only).
//   - Single wildcard: [{ Device: "*", Parameters: [...] }] or [{ Parameters: [...] }] — same params for all devices.
//   - Single port: [{ Device: "p0", ... }] or [{ Device: "B11p0", ... }] — only that port gets params; others get "".
//   - Per-port entries: [{ Device: "p0", ... }, { Device: "p1", ... }] (or B<n>p0/B<n>p1 on CMX) — each gets its own params.
//
// Note:
// 1. Wildcard and per-device cannot be mixed.
// 2. Device values are unique and case-insensitive (e.g. p0, P0, p1, B11p0).
// See DPUFlavor CRD validation for more details.
func pciToNVConfig(nvconfigs []provisioningv1.NVConfig, pciToNetdev map[string]string) map[string]operations.NVConfigParams {
	out := make(map[string]operations.NVConfigParams, len(pciToNetdev))
	for pci, netdev := range pciToNetdev {
		resolved := operations.NVConfigParams{}
		for _, nc := range nvconfigs {
			device := "*"
			if nc.Device != nil {
				device = strings.ToLower(strings.TrimSpace(*nc.Device))
			}
			joined := strings.Join(nc.Parameters, " ")
			if strings.EqualFold(device, netdev) {
				resolved = operations.NVConfigParams{Params: joined, Force: ptr.Deref(nc.Force, false)}
				break
			}
			if device == "*" {
				resolved = operations.NVConfigParams{Params: joined, Force: ptr.Deref(nc.Force, false)}
			}
		}
		out[pci] = resolved
	}
	return out
}

func (n *ConfigureNVConfig) pciToNetdevMap(optCtx *operations.Context) (map[string]string, error) {
	ports, err := optCtx.NSPorts()
	if err != nil {
		return nil, err
	}
	return portsToPCINetdev(ports), nil
}

// appendCondMessage adds msg to the operation condition message, which dpuagent truncates and
// writes to the operation condition on success.
func appendCondMessage(optCtx *operations.Context, msg string) {
	if optCtx.CondMessage != "" {
		optCtx.CondMessage += " "
	}
	optCtx.CondMessage += msg
}

// setOp builds the mlxconfig set operation, ordering flags as
// `mlxconfig -d <dev> -y [--with_default] [--force] set ...` to match the NIC configuration
// operator's invocation for the equivalent east/west path.
func setOp(withDefault, force bool) string {
	op := ""
	if withDefault {
		op = "--with_default "
	}
	if force {
		op += "--force "
	}
	return op + "set"
}

// runMlxconfig runs an mlxconfig command via bash and returns a wrapped error on failure.
func (n *ConfigureNVConfig) runMlxconfig(dev, op, args string) error {
	cmd := strings.TrimSpace(fmt.Sprintf("mlxconfig -d %s -y %s %s", dev, op, args))
	_, stderr, err := n.runBash(cmd)
	if err != nil {
		return fmt.Errorf("%s: %w (stderr: %s)", cmd, err, stderr.String())
	}
	return nil
}

func (n *ConfigureNVConfig) queryMlxconfig(dev string) (string, error) {
	cmd := fmt.Sprintf("mlxconfig -d %s q", dev)
	stdout, stderr, err := n.runBash(cmd)
	if err != nil {
		return "", fmt.Errorf("%s: %w (stderr: %s)", cmd, err, stderr.String())
	}
	return stdout.String(), nil
}

// filterParamsForSet queries mlxconfig and returns only parameters to apply on this pass.
// Used only when RebootMethodDiscovery is true. Parameters not listed in mlxconfig q output
// are deferred (partial apply succeeds) and recorded in optCtx.CondMessage.
func (n *ConfigureNVConfig) filterParamsForSet(optCtx *operations.Context, dev, params string) (string, error) {
	if strings.TrimSpace(params) == "" {
		return params, nil
	}
	entries := parseParamEntries(params)
	if len(entries) == 0 {
		return "", nil
	}
	queryOut, err := n.queryMlxconfig(dev)
	if err != nil {
		return "", err
	}
	available := parseMlxconfigQuery(queryOut)
	toSet, deferred := planParamApply(entries, available)
	klog.Infof("NVConfig plan for device %s: requested=%s toSet=%s deferred=%s",
		dev, joinParamEntries(entries), joinParamEntries(toSet), joinParamEntries(deferred))
	if len(deferred) > 0 {
		deferredParams := joinParamEntries(deferred)
		optCtx.DeferredNVConfigParams = append(optCtx.DeferredNVConfigParams, operations.DeferredNVConfigParam{
			Device: dev,
			Params: deferredParams,
		})
		msg := fmt.Sprintf(
			"device=%s deferred NVConfig params (not exposed by mlxconfig q on this pass): [%s]",
			dev,
			deferredParams,
		)
		klog.Info(msg)
		appendCondMessage(optCtx, msg)
	}
	return joinParamEntries(toSet), nil
}

func planParamApply(desired []nvParam, available map[string]struct{}) (toSet, deferred []nvParam) {
	for _, entry := range desired {
		// mlxconfig q lists array parameters once by base name, while set addresses each element.
		name, _, _ := strings.Cut(entry.name, "[")
		if _, ok := available[name]; !ok {
			deferred = append(deferred, entry)
			continue
		}
		toSet = append(toSet, entry)
	}
	return toSet, deferred
}

func parseMlxconfigQuery(output string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Configurations:") {
			// Lines before the Configurations header describe the device, not parameters.
			clear(out)
			continue
		}
		if line == "" || strings.HasPrefix(line, "-E-") || strings.HasPrefix(line, "The '*'") {
			continue
		}
		// mlxconfig marks parameters whose next boot value differs from default with '*'.
		line = strings.TrimPrefix(line, "*")
		name, ok := parseMlxconfigQueryLine(line)
		if !ok {
			continue
		}
		out[strings.ToUpper(name)] = struct{}{}
	}
	return out
}

func parseMlxconfigQueryLine(line string) (name string, ok bool) {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return "", false
	}
	name, _, _ = strings.Cut(fields[0], "[")
	if name == "" || name[0] < 'A' || name[0] > 'Z' {
		return "", false
	}
	for _, c := range name {
		if c != '_' && !unicode.IsLetter(c) && !unicode.IsDigit(c) {
			return "", false
		}
	}
	return name, true
}

func parseParamEntries(params string) []nvParam {
	parts := strings.Fields(strings.TrimSpace(params))
	out := make([]nvParam, 0, len(parts))
	for _, part := range parts {
		name, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		out = append(out, nvParam{
			name:  strings.ToUpper(strings.TrimSpace(name)),
			value: strings.TrimSpace(value),
		})
	}
	return out
}

func joinParamEntries(entries []nvParam) string {
	if len(entries) == 0 {
		return ""
	}
	parts := make([]string, len(entries))
	for i, entry := range entries {
		parts[i] = entry.name + "=" + entry.value
	}
	return strings.Join(parts, " ")
}
