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

package nodeip

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/cmd/dpuagent/opts"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/statusmanager"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/utils/ptr"
)

// fakeDPU stands in for oob_net0, the DNS servers, systemctl and /proc: the global addresses on
// oob_net0, the families with a default route, the DNS servers, the PID systemctl reports for
// kubelet ("" means 0: kubelet doesn't run), kubelet's command line under /proc (nil means no
// entry), how often kubelet was restarted, the restart commands run, and the error a restart
// returns, if any. A failed restart leaves kubelet stopped, as a failed systemctl restart can.
type fakeDPU struct {
	addresses       []string
	ipv4Route       bool
	ipv6Route       bool
	dnsServers      []string
	kubeletPID      string
	kubeletArgs     []string
	restarts        int
	restartCommands []string
	restartErr      error
}

// healthy returns a DPU whose oob_net0 has addresses, a default route in both families and an
// IPv6 DNS server.
func healthy(addresses ...string) fakeDPU {
	return fakeDPU{addresses: addresses, ipv4Route: true, ipv6Route: true, dnsServers: []string{"fd00:10:110::53"}}
}

// withKubelet returns d with a running kubelet that started with args.
func (d fakeDPU) withKubelet(args ...string) fakeDPU {
	d.kubeletPID = "4242"
	d.kubeletArgs = args
	return d
}

func (d *fakeDPU) run(cmd string) (bytes.Buffer, bytes.Buffer, error) {
	route := func(has bool) *bytes.Buffer {
		if has {
			return bytes.NewBufferString(`[{"dst":"default","gateway":"fe80::1","protocol":"ra"}]`)
		}
		return bytes.NewBufferString("[]")
	}
	switch cmd {
	case "ip -j addr show dev oob_net0":
		infos := make([]string, 0, len(d.addresses))
		for _, address := range d.addresses {
			infos = append(infos, fmt.Sprintf(`{"local":%q,"scope":"global","dynamic":true}`, address))
		}
		return *bytes.NewBufferString(`[{"ifname":"oob_net0","addr_info":[` + strings.Join(infos, ",") + `]}]`), bytes.Buffer{}, nil
	case "ip -j -4 route show default dev oob_net0":
		return *route(d.ipv4Route), bytes.Buffer{}, nil
	case "ip -j -6 route show default dev oob_net0":
		return *route(d.ipv6Route), bytes.Buffer{}, nil
	case "systemctl show --property=MainPID --value kubelet":
		pid := d.kubeletPID
		if pid == "" {
			pid = "0"
		}
		return *bytes.NewBufferString(pid + "\n"), bytes.Buffer{}, nil
	case "systemctl try-restart kubelet", "systemctl restart kubelet":
		d.restartCommands = append(d.restartCommands, cmd)
		if d.restartErr != nil {
			d.kubeletPID, d.kubeletArgs = "", nil
			return bytes.Buffer{}, *bytes.NewBufferString("Job for kubelet.service failed"), d.restartErr
		}
		d.restarts++
		return bytes.Buffer{}, bytes.Buffer{}, nil
	}
	return bytes.Buffer{}, bytes.Buffer{}, errors.New("unexpected command: " + cmd)
}

// result is what one SetNodeIP run leaves: the kubelet defaults file, the condition message and
// the oob_net0 report.
type result struct {
	content string
	message string
	report  *provisioningv1.OOBNetworkStatus
}

// execute runs SetNodeIP for policy with a kubelet defaults file that starts as initial ("" means
// no file), as on the agent's first run.
func execute(policy, initial string, dpu *fakeDPU) (result, error) {
	file, resolvConf := setup(initial, dpu)
	return executeOn(policy, file, resolvConf, false, dpu)
}

// setup writes the kubelet defaults file, unless initial is empty, and a resolv.conf with the
// DNS servers of dpu, and returns their paths.
func setup(initial string, dpu *fakeDPU) (file, resolvConf string) {
	dir := GinkgoT().TempDir()
	file = filepath.Join(dir, "default", "kubelet")
	if initial != "" {
		Expect(os.MkdirAll(filepath.Dir(file), 0755)).To(Succeed())
		Expect(os.WriteFile(file, []byte(initial), 0644)).To(Succeed())
	}
	resolvConf = filepath.Join(dir, "resolv.conf")
	var servers strings.Builder
	for _, server := range dpu.dnsServers {
		servers.WriteString("nameserver " + server + "\n")
	}
	Expect(os.WriteFile(resolvConf, []byte(servers.String()), 0644)).To(Succeed())
	return file, resolvConf
}

// executeOn runs SetNodeIP for policy once on file: on the agent's first run, or, with reapply,
// when the agent re-applies its configuration on a running DPU.
func executeOn(policy, file, resolvConf string, reapply bool, dpu *fakeDPU) (result, error) {
	optCtx := &operations.Context{
		Options:       opts.Options{ZeroTrustMode: true, IPFamilyPolicy: policy},
		Status:        statusmanager.New(nil, "", "", ""),
		ReapplyConfig: reapply,
	}
	procDir := GinkgoT().TempDir()
	if dpu.kubeletArgs != nil {
		dir := filepath.Join(procDir, dpu.kubeletPID)
		Expect(os.MkdirAll(dir, 0755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.Join(dpu.kubeletArgs, "\x00")+"\x00"), 0444)).To(Succeed())
	}
	err := (&SetNodeIP{defaultsFile: file, resolvConf: resolvConf, procDir: procDir, run: dpu.run}).Execute(context.Background(), optCtx)
	data, readErr := os.ReadFile(file)
	if !os.IsNotExist(readErr) {
		Expect(readErr).NotTo(HaveOccurred())
	}
	return result{content: string(data), message: optCtx.CondMessage, report: optCtx.Status.GetLocal().OOBNetwork}, err
}

var _ = Describe("ReportIPv4OOBNetwork", func() {
	var optCtx *operations.Context

	BeforeEach(func() {
		optCtx = &operations.Context{
			Options: opts.Options{ZeroTrustMode: true},
			Status:  statusmanager.New(nil, "", "", ""),
		}
		optCtx.Status.UpdateLocal(func(s *provisioningv1.AgentStatus) { s.OOBNetwork = &provisioningv1.OOBNetworkStatus{} })
	})

	DescribeTable("runs only for non-CMX Zero Trust IPv4 DPUs",
		func(options opts.Options, wantSkip bool) {
			optCtx.Options = options
			Expect((&ReportIPv4OOBNetwork{}).ShouldSkip(optCtx)).To(Equal(wantSkip))
		},
		Entry("implicit IPv4", opts.Options{ZeroTrustMode: true}, false),
		Entry("explicit IPv4", opts.Options{ZeroTrustMode: true, IPFamilyPolicy: "IPv4"}, false),
		Entry("IPv4 without kubelet configuration", opts.Options{ZeroTrustMode: true, SkipConfigureKubelet: true}, false),
		Entry("host-trusted", opts.Options{}, true),
		Entry("BlueField4CMX", opts.Options{ZeroTrustMode: true, DPUType: string(provisioningv1.DPUTypeBlueField4CMX)}, true),
		Entry("IPv6", opts.Options{ZeroTrustMode: true, IPFamilyPolicy: "IPv6"}, true),
		Entry("DualStack", opts.Options{ZeroTrustMode: true, IPFamilyPolicy: "DualStack"}, true),
	)

	It("succeeds on the first attempt when IPv4 is already ready", func() {
		dpu := fakeDPU{addresses: []string{"10.0.110.211"}, ipv4Route: true, dnsServers: []string{"10.0.110.53"}}
		_, resolvConf := setup("", &dpu)
		op := &ReportIPv4OOBNetwork{resolvConf: resolvConf, run: dpu.run}
		Expect(op.Execute(context.Background(), optCtx)).To(Succeed())
		reason, _ := optCtx.Status.GetLocal().OOBNetwork.Readiness(optCtx.Options.GetIPFamilyPolicy().Families())
		Expect(reason).To(Equal(provisioningv1.OOBNetworkFamiliesReady))
	})

	DescribeTable("refreshes the IPv4 report on retry without changing kubelet",
		func(dpu fakeDPU, wantReason provisioningv1.OOBNetworkReason) {
			const initial = "KUBELET_EXTRA_ARGS=--v=2\n"
			file, resolvConf := setup(initial, &dpu)
			report := &ReportIPv4OOBNetwork{resolvConf: resolvConf, run: dpu.run}
			Expect(report.ShouldUpdateStatusBeforeContinue(optCtx)).To(BeTrue())

			// The controller must see what is missing even though the operation will retry.
			err := report.Execute(context.Background(), optCtx)
			reason, message := optCtx.Status.GetLocal().OOBNetwork.Readiness(optCtx.Options.GetIPFamilyPolicy().Families())
			Expect(reason).To(Equal(wantReason))
			Expect(err).To(MatchError("waiting for IPv4 OOB network readiness: " + message))
			Expect(os.ReadFile(file)).To(Equal([]byte(initial)))
			Expect(dpu.restartCommands).To(BeEmpty())

			// Complete the network configuration between attempts on the same operation.
			dpu.addresses = []string{"10.0.110.211", "fd00:10:110::211"}
			dpu.ipv4Route = true
			Expect(os.WriteFile(resolvConf, []byte("nameserver 10.0.110.53\n"), 0644)).To(Succeed())
			for _, op := range []operations.Operation{
				report,
				&SetNodeIP{defaultsFile: file, resolvConf: resolvConf, run: dpu.run},
			} {
				if !op.ShouldSkip(optCtx) {
					Expect(op.Execute(context.Background(), optCtx)).To(Succeed())
				}
			}
			Expect(optCtx.Status.GetLocal().OOBNetwork).To(Equal(&provisioningv1.OOBNetworkStatus{
				Addresses:  &[]provisioningv1.OOBAddress{{Address: "10.0.110.211", Family: "IPv4", DefaultRoute: ptr.To(true)}},
				DNSServers: []string{"10.0.110.53"},
			}))
			Expect(os.ReadFile(file)).To(Equal([]byte(initial)))
			Expect(dpu.restartCommands).To(BeEmpty())
		},
		Entry("late IPv4 address", fakeDPU{ipv4Route: true, dnsServers: []string{"10.0.110.53"}},
			provisioningv1.OOBNetworkFamilyMissing),
		Entry("late default route", fakeDPU{addresses: []string{"10.0.110.211"}, dnsServers: []string{"10.0.110.53"}},
			provisioningv1.OOBNetworkNoDefaultRoute),
		Entry("late DNS server", fakeDPU{addresses: []string{"10.0.110.211"}, ipv4Route: true},
			provisioningv1.OOBNetworkNoDNSServer),
	)

	It("returns collection errors for retry and keeps the placeholder until the check completes", func() {
		dpu := fakeDPU{}
		_, resolvConf := setup("", &dpu)
		ipErr := errors.New("ip failed")
		op := &ReportIPv4OOBNetwork{
			resolvConf: resolvConf,
			run:        func(string) (bytes.Buffer, bytes.Buffer, error) { return bytes.Buffer{}, bytes.Buffer{}, ipErr },
		}
		Expect(op.Execute(context.Background(), optCtx)).To(MatchError(ipErr))
		Expect(optCtx.Status.GetLocal().OOBNetwork).To(Equal(&provisioningv1.OOBNetworkStatus{}))

		op.run = dpu.run
		op.resolvConf = GinkgoT().TempDir() // Reading a directory fails; a missing file just means no DNS.
		Expect(op.Execute(context.Background(), optCtx)).To(MatchError(ContainSubstring("reading the DNS servers")))
		Expect(optCtx.Status.GetLocal().OOBNetwork).To(Equal(&provisioningv1.OOBNetworkStatus{}))

		op.resolvConf = resolvConf
		Expect(op.Execute(context.Background(), optCtx)).To(MatchError(ContainSubstring("no usable IPv4 address")))
		Expect(optCtx.Status.GetLocal().OOBNetwork).To(Equal(&provisioningv1.OOBNetworkStatus{Addresses: &[]provisioningv1.OOBAddress{}}))
	})
})

var _ = Describe("SetNodeIP", func() {
	DescribeTable("writes --node-ip once every family has an address and a default route",
		func(policy, initial string, dpu fakeDPU, want string, wantRestarts int) {
			got, err := execute(policy, initial, &dpu)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.content).To(Equal(want))
			Expect(dpu.restarts).To(Equal(wantRestarts))
		},
		Entry("IPv6: the IPv6 address, in a new file", "IPv6", "",
			healthy("fd00:10:110::211"),
			"KUBELET_EXTRA_ARGS=--node-ip=fd00:10:110::211\n", 1),
		Entry("DualStack: IPv6 first, then IPv4", "DualStack", "",
			healthy("10.0.110.211", "fd00:10:110::211"),
			"KUBELET_EXTRA_ARGS=--node-ip=fd00:10:110::211,10.0.110.211\n", 1),
		Entry("into the empty KUBELET_EXTRA_ARGS of the kubelet package", "IPv6", "KUBELET_EXTRA_ARGS=\n",
			healthy("fd00:10:110::211"),
			"KUBELET_EXTRA_ARGS=--node-ip=fd00:10:110::211\n", 1),
		Entry("keeping the current address while it is on oob_net0", "IPv6", "KUBELET_EXTRA_ARGS=--node-ip=fd00::300\n",
			healthy("fd00::100", "fd00::300"),
			"KUBELET_EXTRA_ARGS=--node-ip=fd00::300\n", 0),
		Entry("picking the lowest address once the current one is gone", "IPv6", "KUBELET_EXTRA_ARGS=--node-ip=fd00::300\n",
			healthy("fd00::200", "fd00::100"),
			"KUBELET_EXTRA_ARGS=--node-ip=fd00::100\n", 1),
		Entry("keeping the other arguments, the quotes and the other lines", "IPv6",
			"# set by the image\nKUBELET_EXTRA_ARGS=\"--v=2 --node-ip=10.0.0.1\"\nOTHER=1\n",
			healthy("fd00:10:110::211"),
			"# set by the image\nKUBELET_EXTRA_ARGS=\"--v=2 --node-ip=fd00:10:110::211\"\nOTHER=1\n", 1),
	)

	DescribeTable("reports oob_net0 and waits, without touching the file, until the network is ready",
		func(policy string, dpu fakeDPU, wantReason provisioningv1.OOBNetworkReason, wantMessage string) {
			got, err := execute(policy, "KUBELET_EXTRA_ARGS=\n", &dpu)
			Expect(err).To(MatchError("waiting before kubelet starts: " + wantMessage))
			// The report holds only facts; the DPU controller reads the same verdict from it.
			Expect(got.report).NotTo(BeNil())
			reason, message := got.report.Readiness(provisioningv1.IPFamilyPolicy(policy).Families())
			Expect(reason).To(Equal(wantReason))
			Expect(message).To(Equal(wantMessage))
			Expect(got.content).To(Equal("KUBELET_EXTRA_ARGS=\n"))
			Expect(dpu.restarts).To(BeZero())
		},
		Entry("IPv6 without an IPv6 address", "IPv6",
			healthy("10.0.110.211"),
			provisioningv1.OOBNetworkFamilyMissing, "oob_net0 has no usable IPv6 address"),
		Entry("IPv6 without an IPv6 default route", "IPv6",
			fakeDPU{addresses: []string{"fd00:10:110::211"}, dnsServers: []string{"fd00:10:110::53"}},
			provisioningv1.OOBNetworkNoDefaultRoute, "oob_net0 has no IPv6 default route"),
		Entry("DualStack without an IPv4 address", "DualStack",
			healthy("fd00:10:110::211"),
			provisioningv1.OOBNetworkFamilyMissing, "oob_net0 has no usable IPv4 address"),
		Entry("DualStack without an IPv4 default route", "DualStack",
			fakeDPU{addresses: []string{"10.0.110.211", "fd00:10:110::211"}, ipv6Route: true, dnsServers: []string{"fd00:10:110::53"}},
			provisioningv1.OOBNetworkNoDefaultRoute, "oob_net0 has no IPv4 default route"),
		Entry("IPv6 without a DNS server", "IPv6",
			fakeDPU{addresses: []string{"fd00:10:110::211"}, ipv6Route: true},
			provisioningv1.OOBNetworkNoDNSServer, "the DPU has no IPv6 DNS server"),
	)

	It("reports the addresses and the DNS servers, and the node IPs in its condition message", func() {
		dpu := healthy("10.0.110.211", "fd00:10:110::211")
		got, err := execute("DualStack", "", &dpu)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.report).To(Equal(&provisioningv1.OOBNetworkStatus{
			Addresses: &[]provisioningv1.OOBAddress{
				{Address: "fd00:10:110::211", Family: "IPv6", DefaultRoute: ptr.To(true)},
				{Address: "10.0.110.211", Family: "IPv4", DefaultRoute: ptr.To(true)},
			},
			DNSServers: []string{"fd00:10:110::53"},
		}))
		Expect(got.message).To(Equal("--node-ip=fd00:10:110::211,10.0.110.211"))
	})

	DescribeTable("restarts kubelet only if it runs on the agent's first run, and in any case when the agent re-applies its configuration",
		func(reapply bool, wantCommand string) {
			dpu := healthy("fd00:10:110::211")
			file, resolvConf := setup("", &dpu)
			_, err := executeOn("IPv6", file, resolvConf, reapply, &dpu)
			Expect(err).NotTo(HaveOccurred())
			Expect(dpu.restartCommands).To(Equal([]string{wantCommand}))
		},
		Entry("first run: Start Kubelet starts kubelet later", false, "systemctl try-restart kubelet"),
		Entry("re-applied configuration: Start Kubelet is skipped, so a stopped kubelet starts too", true, "systemctl restart kubelet"),
	)

	It("puts the old file back when the restart fails, so that the next attempt restarts kubelet again", func() {
		dpu := healthy("fd00:10:110::211")
		dpu.restartErr = errors.New("exit status 1")
		file, resolvConf := setup("KUBELET_EXTRA_ARGS=--node-ip=fd00::300\n", &dpu)

		got, err := executeOn("IPv6", file, resolvConf, true, &dpu)
		Expect(err).To(MatchError("restarting kubelet for the new node IP: exit status 1, stderr: Job for kubelet.service failed"))
		Expect(got.content).To(Equal("KUBELET_EXTRA_ARGS=--node-ip=fd00::300\n"))
		Expect(dpu.restarts).To(BeZero())

		dpu.restartErr = nil
		got, err = executeOn("IPv6", file, resolvConf, true, &dpu)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.content).To(Equal("KUBELET_EXTRA_ARGS=--node-ip=fd00:10:110::211\n"))
		Expect(dpu.restarts).To(Equal(1))
		Expect(dpu.restartCommands).To(Equal([]string{"systemctl restart kubelet", "systemctl restart kubelet"}))
	})

	DescribeTable("restarts a running kubelet that uses other addresses than the file already has",
		func(dpu fakeDPU, wantCommands []string) {
			const file = "KUBELET_EXTRA_ARGS=--node-ip=fd00:10:110::211,10.0.110.211\n"
			got, err := execute("DualStack", file, &dpu)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.content).To(Equal(file))
			Expect(dpu.restartCommands).To(Equal(wantCommands))
		},
		Entry("the agent stopped between writing the file and the restart",
			healthy("10.0.110.211", "fd00:10:110::211").withKubelet("/usr/bin/kubelet", "--kubeconfig=/etc/kubernetes/kubelet.conf", "--node-ip=fd00::300,10.0.110.9"),
			[]string{"systemctl try-restart kubelet"}),
		Entry("kubelet started before the file had --node-ip",
			healthy("10.0.110.211", "fd00:10:110::211").withKubelet("/usr/bin/kubelet", "--kubeconfig=/etc/kubernetes/kubelet.conf"),
			[]string{"systemctl try-restart kubelet"}),
		Entry("not when kubelet already uses the addresses",
			healthy("10.0.110.211", "fd00:10:110::211").withKubelet("/usr/bin/kubelet", "--node-ip=fd00:10:110::211,10.0.110.211"),
			nil),
		Entry("not when kubelet doesn't run: it reads the file when it starts",
			healthy("10.0.110.211", "fd00:10:110::211"),
			nil),
		Entry("not when kubelet stops before its command line is read",
			fakeDPU{addresses: []string{"10.0.110.211", "fd00:10:110::211"}, ipv4Route: true, ipv6Route: true, dnsServers: []string{"fd00:10:110::53"}, kubeletPID: "4242"},
			nil),
	)

	It("starts kubelet on the next attempt when the restart of a kubelet that uses other addresses fails and leaves it stopped", func() {
		dpu := healthy("fd00:10:110::211").withKubelet("/usr/bin/kubelet", "--node-ip=fd00::300")
		dpu.restartErr = errors.New("exit status 1")
		file, resolvConf := setup("KUBELET_EXTRA_ARGS=--node-ip=fd00:10:110::211\n", &dpu)

		_, err := executeOn("IPv6", file, resolvConf, true, &dpu)
		Expect(err).To(MatchError("restarting kubelet for the new node IP: exit status 1, stderr: Job for kubelet.service failed"))

		dpu.restartErr = nil
		got, err := executeOn("IPv6", file, resolvConf, true, &dpu)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.content).To(Equal("KUBELET_EXTRA_ARGS=--node-ip=fd00:10:110::211\n"))
		Expect(dpu.restarts).To(Equal(1))
		Expect(dpu.restartCommands).To(Equal([]string{"systemctl restart kubelet", "systemctl restart kubelet"}))
	})

	DescribeTable("when kubelet doesn't run and the file already has the addresses",
		func(reapply bool, wantCommands []string) {
			const content = "KUBELET_EXTRA_ARGS=--node-ip=fd00:10:110::211\n"
			dpu := healthy("fd00:10:110::211")
			file, resolvConf := setup(content, &dpu)
			got, err := executeOn("IPv6", file, resolvConf, reapply, &dpu)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.content).To(Equal(content))
			Expect(dpu.restartCommands).To(Equal(wantCommands))
		},
		Entry("leaves it to Start Kubelet on the agent's first run", false, nil),
		Entry("starts it when the agent re-applies its configuration, because Start Kubelet is skipped then",
			true, []string{"systemctl restart kubelet"}),
	)

	It("replaces the file in one step, without leaving a temporary file next to it", func() {
		dpu := healthy("fd00:10:110::211")
		file, resolvConf := setup("KUBELET_EXTRA_ARGS=--v=2\n", &dpu)
		got, err := executeOn("IPv6", file, resolvConf, false, &dpu)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.content).To(Equal("KUBELET_EXTRA_ARGS=--v=2 --node-ip=fd00:10:110::211\n"))
		entries, err := os.ReadDir(filepath.Dir(file))
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].Name()).To(Equal("kubelet"))
		info, err := os.Stat(file)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0644)))
	})

	It("removes the file it created when the restart fails", func() {
		dpu := healthy("fd00:10:110::211")
		dpu.restartErr = errors.New("exit status 1")
		file, resolvConf := setup("", &dpu)

		_, err := executeOn("IPv6", file, resolvConf, true, &dpu)
		Expect(err).To(HaveOccurred())
		Expect(file).NotTo(BeAnExistingFile())
	})

	DescribeTable("runs only for a DPU with IPv6 whose kubelet DPF configures",
		func(options opts.Options, wantSkip bool) {
			Expect((&SetNodeIP{}).ShouldSkip(&operations.Context{Options: options})).To(Equal(wantSkip))
		},
		Entry("IPv4, which cloud-init leaves unset", opts.Options{}, true),
		Entry("IPv4", opts.Options{IPFamilyPolicy: "IPv4"}, true),
		Entry("IPv6", opts.Options{IPFamilyPolicy: "IPv6"}, false),
		Entry("DualStack", opts.Options{IPFamilyPolicy: "DualStack"}, false),
		Entry("IPv6 when kubelet configuration is skipped", opts.Options{IPFamilyPolicy: "IPv6", SkipConfigureKubelet: true}, true),
	)
})
