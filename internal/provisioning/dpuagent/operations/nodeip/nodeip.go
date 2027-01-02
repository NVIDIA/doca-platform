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

// Package nodeip reports the state of oob_net0 and sets kubelet's --node-ip on DPUs that use IPv6.
package nodeip

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/oobnet"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/dns"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/statusmanager"
	dpuutil "github.com/nvidia/doca-platform/internal/provisioning/dpuagent/util"
	"github.com/nvidia/doca-platform/internal/provisioning/utils/bash"
	"github.com/nvidia/doca-platform/internal/provisioning/utils/filesystem"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

const (
	// defaultKubeletDefaultsFile is read by the kubelet drop-in that DPF writes.
	defaultKubeletDefaultsFile = "/etc/default/kubelet"
	defaultProcDir             = "/proc"
	extraArgsPrefix            = "KUBELET_EXTRA_ARGS="
	nodeIPPrefix               = "--node-ip="
	// kubeletPIDCommand prints the PID of the running kubelet, and 0 when kubelet doesn't run.
	kubeletPIDCommand = "systemctl show --property=MainPID --value kubelet"
)

// ReportIPv4OOBNetwork reports oob_net0 on IPv4-only DPUs and waits for a usable IPv4
// address, a default route and an IPv4 DNS server. It leaves kubelet's --node-ip
// unchanged. SetNodeIP handles IPv6 and DualStack DPUs.
type ReportIPv4OOBNetwork struct {
	ResolvConf string
	run        bash.RunFunc
}

func (r *ReportIPv4OOBNetwork) Name() string {
	return "Report IPv4 OOB Network"
}

func (r *ReportIPv4OOBNetwork) ConditionType() string {
	return "IPv4OOBNetworkReported"
}

func (r *ReportIPv4OOBNetwork) ShouldSkip(ctx *operations.Context) bool {
	return !ctx.Options.ZeroTrustMode || dpuutil.IsCMX(ctx.Options.DPUType) ||
		ctx.Options.GetIPFamilyPolicy() != provisioningv1.IPFamilyPolicyIPv4
}

func (r *ReportIPv4OOBNetwork) ShouldUpdateStatusBeforeContinue(ctx *operations.Context) bool {
	return true
}

func (r *ReportIPv4OOBNetwork) Execute(_ context.Context, optCtx *operations.Context) error {
	resolvConf, err := resolvConfPath(r.ResolvConf)
	if err != nil {
		return err
	}
	if r.run == nil {
		r.run = bash.Run
	}
	families := optCtx.Options.GetIPFamilyPolicy().Families()
	_, report, err := reportOOBNetwork(optCtx.Status, families, r.run, resolvConf)
	if err != nil {
		return err
	}
	// Retry incomplete reports so a late address, default route or DNS server
	// is picked up without requiring another agent run.
	if reason, message := report.Readiness(families); reason != provisioningv1.OOBNetworkFamiliesReady {
		return fmt.Errorf("waiting for IPv4 OOB network readiness: %s", message)
	}
	return nil
}

// SetNodeIP checks oob_net0 in every family of the DPU and reports it in agentStatus.oobNetwork.
// It waits until each family has a usable global address and a default route and the DPU has a
// DNS server, then sets kubelet's --node-ip to those addresses, IPv6 first. It runs before the
// DPU joins its cluster and before every kubelet start. It keeps an address while it is still on
// oob_net0, and otherwise picks the lowest one. When the addresses change it restarts kubelet; if
// that fails, it puts the old file back, so that the next attempt restarts kubelet again. When the
// file is already up to date but a running kubelet uses other addresses, because the agent stopped
// between writing the file and the restart, it restarts kubelet too. When the agent re-applies its
// configuration on a running DPU, it also starts a kubelet that doesn't run, because Start Kubelet
// is skipped then. An IPv4 DPU keeps kubelet's default.
type SetNodeIP struct {
	defaultsFile string
	ResolvConf   string
	procDir      string
	run          bash.RunFunc
}

func (s *SetNodeIP) Name() string {
	return "Set Kubelet Node IP"
}

func (s *SetNodeIP) ConditionType() string {
	return "KubeletNodeIPSet"
}

func (s *SetNodeIP) ShouldSkip(ctx *operations.Context) bool {
	return !ctx.Options.UsesIPv6() || ctx.Options.SkipConfigureKubelet
}

// ShouldUpdateStatusBeforeContinue sends the oob_net0 report right away.
func (s *SetNodeIP) ShouldUpdateStatusBeforeContinue(ctx *operations.Context) bool {
	return true
}

func (s *SetNodeIP) Execute(_ context.Context, optCtx *operations.Context) error {
	if s.defaultsFile == "" {
		s.defaultsFile = defaultKubeletDefaultsFile
	}
	resolvConf, err := resolvConfPath(s.ResolvConf)
	if err != nil {
		return err
	}
	if s.procDir == "" {
		s.procDir = defaultProcDir
	}
	if s.run == nil {
		s.run = bash.Run
	}
	families := optCtx.Options.GetIPFamilyPolicy().Families()

	state, report, err := reportOOBNetwork(optCtx.Status, families, s.run, resolvConf)
	if err != nil {
		return err
	}
	// The DPU controller tells OOBNetworkReady from the same report, so the agent waits exactly
	// while the DPU shows a problem with oob_net0.
	if reason, message := report.Readiness(families); reason != provisioningv1.OOBNetworkFamiliesReady {
		return fmt.Errorf("waiting before kubelet starts: %s", message)
	}

	content, err := os.ReadFile(s.defaultsFile)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("reading %s: %w", s.defaultsFile, err)
	}
	existed := err == nil
	current := nodeIPs(string(content))
	chosen := make([]string, 0, len(families))
	for _, family := range families {
		chosen = append(chosen, pick(state.AddressesOf(family), current).String())
	}

	value := strings.Join(chosen, ",")
	optCtx.CondMessage = nodeIPPrefix + value
	updated := withNodeIP(string(content), value)
	if updated == string(content) {
		return s.restartIfStale(optCtx, value)
	}
	if err := os.MkdirAll(filepath.Dir(s.defaultsFile), 0755); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Dir(s.defaultsFile), err)
	}
	// The file is replaced in one step, so a failed write leaves the previous file for the next
	// attempt instead of an empty or partial one.
	if err := filesystem.AtomicWrite(s.defaultsFile, []byte(updated), 0644); err != nil {
		return fmt.Errorf("writing %s: %w", s.defaultsFile, err)
	}
	klog.Infof("Set kubelet %s%s in %s", nodeIPPrefix, value, s.defaultsFile)
	// A running kubelet reads the file only when it starts.
	if _, stderr, err := s.run(restartKubeletCommand(optCtx)); err != nil {
		// Put the old file back, so that the next attempt sees the new address as a change and
		// restarts kubelet again, instead of finding the file up to date and skipping the restart.
		if restoreErr := s.restore(content, existed); restoreErr != nil {
			klog.Errorf("Failed to restore %s after the failed kubelet restart: %v", s.defaultsFile, restoreErr)
		}
		return fmt.Errorf("restarting kubelet for the new node IP: %w, stderr: %s", err, stderr.String())
	}
	return nil
}

// resolvConfPath returns the operation's explicit path, or the resolver file for this OS.
func resolvConfPath(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	return dns.ResolvConfPath()
}

// reportOOBNetwork records the OOB state without deciding whether kubelet can start.
// It returns the same snapshot so SetNodeIP can choose addresses without reading oob_net0 again.
func reportOOBNetwork(
	manager *statusmanager.Manager, families []corev1.IPFamily, run bash.RunFunc, resolvConf string,
) (oobnet.State, *provisioningv1.OOBNetworkStatus, error) {
	state, err := oobnet.Read(run)
	if err != nil {
		return oobnet.State{}, nil, err
	}
	dnsServers, err := oobnet.DNSServers(resolvConf)
	if err != nil {
		return oobnet.State{}, nil, err
	}
	report := state.Report(families, dnsServers)
	manager.UpdateLocal(func(status *provisioningv1.AgentStatus) {
		status.OOBNetwork = report.DeepCopy()
	})
	return state, &report, nil
}

// restartKubeletCommand returns the command that makes kubelet read the new node IPs. On the agent's
// first run, Start Kubelet starts kubelet later, so the command restarts kubelet only if it already
// runs. When the agent re-applies its configuration on a running DPU, Start Kubelet is skipped, so the
// command restarts kubelet in any case, which also starts a kubelet that an earlier failed restart left
// stopped.
func restartKubeletCommand(optCtx *operations.Context) string {
	if optCtx.ReapplyConfig {
		return "systemctl restart kubelet"
	}
	return "systemctl try-restart kubelet"
}

// restartIfStale restarts kubelet when the file already has value, the addresses to use, but
// kubelet doesn't use them:
//   - a running kubelet whose --node-ip differs from value, because the agent stopped after it wrote
//     the file but before it restarted kubelet;
//   - when the agent re-applies its configuration, a kubelet that doesn't run, for example after a
//     failed restart, because Start Kubelet is skipped then.
//
// On the agent's first run, a kubelet that doesn't run reads the file when Start Kubelet starts it.
func (s *SetNodeIP) restartIfStale(optCtx *operations.Context, value string) error {
	running, ok, err := s.runningNodeIP()
	if err != nil {
		return err
	}
	switch {
	case ok && running == value:
		return nil
	case !ok && !optCtx.ReapplyConfig:
		return nil
	case ok:
		klog.Infof("Kubelet runs with %s%s, but %s has %s%s: restarting it", nodeIPPrefix, running, s.defaultsFile, nodeIPPrefix, value)
	default:
		klog.Infof("Kubelet doesn't run while the agent re-applies its configuration: starting it with %s%s", nodeIPPrefix, value)
	}
	if _, stderr, err := s.run(restartKubeletCommand(optCtx)); err != nil {
		return fmt.Errorf("restarting kubelet for the new node IP: %w, stderr: %s", err, stderr.String())
	}
	return nil
}

// runningNodeIP returns the --node-ip value the running kubelet started with ("" when it has
// none), and false when kubelet doesn't run. systemd expands KUBELET_EXTRA_ARGS into kubelet's
// command line, so the value is there.
func (s *SetNodeIP) runningNodeIP() (string, bool, error) {
	stdout, stderr, err := s.run(kubeletPIDCommand)
	if err != nil {
		return "", false, fmt.Errorf("reading the PID of kubelet: %w, stderr: %s", err, stderr.String())
	}
	pid := strings.TrimSpace(stdout.String())
	if pid == "" || pid == "0" {
		return "", false, nil
	}
	cmdline, err := os.ReadFile(filepath.Join(s.procDir, pid, "cmdline"))
	if os.IsNotExist(err) {
		// kubelet stopped after systemctl answered, and reads the file when it starts again.
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("reading the command line of kubelet: %w", err)
	}
	value := ""
	for _, arg := range strings.Split(string(cmdline), "\x00") {
		for _, field := range strings.Fields(arg) {
			if v, ok := strings.CutPrefix(field, nodeIPPrefix); ok {
				// The last --node-ip wins, as in kubelet's flag parsing.
				value = v
			}
		}
	}
	return value, true, nil
}

// restore puts back the kubelet defaults file as it was before this run: content when the file
// existed, and no file otherwise.
func (s *SetNodeIP) restore(content []byte, existed bool) error {
	if !existed {
		return os.Remove(s.defaultsFile)
	}
	return filesystem.AtomicWrite(s.defaultsFile, content, 0644)
}

// pick keeps a current address that is still usable, and otherwise returns the lowest one.
func pick(addresses, current []netip.Addr) netip.Addr {
	for _, address := range current {
		if slices.Contains(addresses, address) {
			return address
		}
	}
	return addresses[0]
}

// extraArgs returns the arguments of a KUBELET_EXTRA_ARGS line and the quote around them, if any.
func extraArgs(line string) (args []string, quote string, ok bool) {
	value, ok := strings.CutPrefix(strings.TrimSpace(line), extraArgsPrefix)
	if !ok {
		return nil, "", false
	}
	if n := len(value); n >= 2 && (value[0] == '"' || value[0] == '\'') && value[n-1] == value[0] {
		quote, value = value[:1], value[1:n-1]
	}
	return strings.Fields(value), quote, true
}

// nodeIPs returns the --node-ip addresses in a kubelet defaults file.
func nodeIPs(content string) []netip.Addr {
	var addresses []netip.Addr
	for _, line := range strings.Split(content, "\n") {
		args, _, ok := extraArgs(line)
		if !ok {
			continue
		}
		for _, arg := range args {
			value, ok := strings.CutPrefix(arg, nodeIPPrefix)
			if !ok {
				continue
			}
			for _, ip := range strings.Split(value, ",") {
				if address, err := netip.ParseAddr(ip); err == nil {
					addresses = append(addresses, address)
				}
			}
		}
	}
	return addresses
}

// withNodeIP sets --node-ip in KUBELET_EXTRA_ARGS and keeps every other argument, the quotes and
// every other line.
func withNodeIP(content, value string) string {
	var lines []string
	if content != "" {
		lines = strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	}
	found := false
	for i, line := range lines {
		args, quote, ok := extraArgs(line)
		if !ok {
			continue
		}
		args = slices.DeleteFunc(args, func(arg string) bool {
			return strings.HasPrefix(arg, nodeIPPrefix)
		})
		args = append(args, nodeIPPrefix+value)
		lines[i] = extraArgsPrefix + quote + strings.Join(args, " ") + quote
		found = true
	}
	if !found {
		lines = append(lines, extraArgsPrefix+nodeIPPrefix+value)
	}
	return strings.Join(lines, "\n") + "\n"
}
