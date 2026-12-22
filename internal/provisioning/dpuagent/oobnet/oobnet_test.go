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

package oobnet

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/utils/bash"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

// addrOutput is `ip -j addr show dev oob_net0` on a DualStack DPU: an IPv4 lease, a DHCPv6
// address, and addresses Read must leave out (temporary, tentative, failed duplicate-address
// detection, deprecated, link-local).
const addrOutput = `[{"ifindex":3,"ifname":"oob_net0","flags":["BROADCAST","MULTICAST","UP","LOWER_UP"],"mtu":1500,"addr_info":[
{"family":"inet","local":"10.0.110.211","prefixlen":24,"scope":"global","dynamic":true,"label":"oob_net0"},
{"family":"inet6","local":"fd00:10:110::211","prefixlen":128,"scope":"global","dynamic":true,"noprefixroute":true},
{"family":"inet6","local":"fd00:10:110:0:aaaa:bbbb:cccc:dddd","prefixlen":64,"scope":"global","temporary":true,"dynamic":true},
{"family":"inet6","local":"fd00:10:110::212","prefixlen":128,"scope":"global","tentative":true},
{"family":"inet6","local":"fd00:10:110::213","prefixlen":128,"scope":"global","tentative":true,"dadfailed":true},
{"family":"inet6","local":"fd00:10:110::214","prefixlen":128,"scope":"global","deprecated":true,"dynamic":true},
{"family":"inet6","local":"fe80::5aa2:e1ff:fe73:6936","prefixlen":64,"scope":"link"}]}]`

// raDefaultRoute is `ip -j -6 route show default dev oob_net0` with a default route from a router
// advertisement.
const raDefaultRoute = `[{"dst":"default","gateway":"fe80::1","dev":"oob_net0","protocol":"ra","metric":1024,"flags":[],"pref":"medium"}]`

// fakeRunner answers the ip(8) commands of Read from outputs, and fails any other command.
func fakeRunner(outputs map[string]string) bash.RunFunc {
	return func(cmd string) (bytes.Buffer, bytes.Buffer, error) {
		output, ok := outputs[cmd]
		if !ok {
			return bytes.Buffer{}, *bytes.NewBufferString("unexpected command"), errors.New("unexpected command: " + cmd)
		}
		return *bytes.NewBufferString(output), bytes.Buffer{}, nil
	}
}

var _ = Describe("Read", func() {
	It("keeps the usable global addresses and reports the default route of each family", func() {
		state, err := Read(fakeRunner(map[string]string{
			"ip -j addr show dev oob_net0":             addrOutput,
			"ip -j -4 route show default dev oob_net0": "[]",
			"ip -j -6 route show default dev oob_net0": raDefaultRoute,
		}))
		Expect(err).NotTo(HaveOccurred())
		Expect(state.Addresses).To(Equal([]netip.Addr{
			netip.MustParseAddr("10.0.110.211"),
			netip.MustParseAddr("fd00:10:110::211"),
		}))
		Expect(state.AddressesOf(corev1.IPv6Protocol)).To(Equal([]netip.Addr{netip.MustParseAddr("fd00:10:110::211")}))
		Expect(state.AddressesOf(corev1.IPv4Protocol)).To(Equal([]netip.Addr{netip.MustParseAddr("10.0.110.211")}))
		Expect(state.DefaultRoute).To(Equal(map[corev1.IPFamily]bool{
			corev1.IPv4Protocol: false,
			corev1.IPv6Protocol: true,
		}))
	})

	It("sorts the addresses and drops duplicates", func() {
		addresses, err := parseAddresses([]byte(`[{"addr_info":[
{"local":"fd00::300","scope":"global"},{"local":"fd00::100","scope":"global"},{"local":"fd00::100","scope":"global"}]}]`))
		Expect(err).NotTo(HaveOccurred())
		Expect(addresses).To(Equal([]netip.Addr{netip.MustParseAddr("fd00::100"), netip.MustParseAddr("fd00::300")}))
	})

	DescribeTable("finds a default route",
		func(output string, want bool) {
			got, err := hasRoute([]byte(output))
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(want))
		},
		Entry("in a route list", raDefaultRoute, true),
		Entry("not in an empty list", "[]", false),
		Entry("not in empty output", "\n", false),
	)

	It("returns an error when ip(8) fails or prints something it can't parse", func() {
		_, err := Read(fakeRunner(map[string]string{}))
		Expect(err).To(MatchError(ContainSubstring("reading the addresses of oob_net0")))

		_, err = Read(fakeRunner(map[string]string{"ip -j addr show dev oob_net0": "not json"}))
		Expect(err).To(MatchError(ContainSubstring("parsing the addresses of oob_net0")))
	})
})

var _ = Describe("Report", func() {
	v4, v6 := corev1.IPv4Protocol, corev1.IPv6Protocol
	ipv4Only, ipv6Only, dualStack := []corev1.IPFamily{v4}, []corev1.IPFamily{v6}, []corev1.IPFamily{v6, v4}
	ipv6DNS, ipv4DNS := netip.MustParseAddr("fd00:10:110::53"), netip.MustParseAddr("10.0.110.53")
	state := func(ipv4Route, ipv6Route bool, addresses ...string) State {
		s := State{DefaultRoute: map[corev1.IPFamily]bool{v4: ipv4Route, v6: ipv6Route}}
		for _, address := range addresses {
			s.Addresses = append(s.Addresses, netip.MustParseAddr(address))
		}
		return s
	}

	DescribeTable("reports an explicit empty address list when no usable address matches the policy",
		func(s State, families []corev1.IPFamily) {
			report := s.Report(families, nil)
			data, err := json.Marshal(report)
			Expect(err).NotTo(HaveOccurred())
			Expect(data).To(MatchJSON(`{"addresses":[]}`))
			reason, _ := report.Readiness(families)
			Expect(reason).To(Equal(provisioningv1.OOBNetworkFamilyMissing))
		},
		Entry("IPv4 with only an IPv6 address", state(false, true, "fd00:10:110::211"), ipv4Only),
		Entry("IPv6 with only an IPv4 address", state(true, false, "10.0.110.211"), ipv6Only),
		Entry("DualStack with no addresses", state(false, false), dualStack),
	)

	It("lists the addresses of the DPU's families, preferred first, with their default route", func() {
		report := state(false, true, "10.0.110.211", "fd00:10:110::211").Report(dualStack, []netip.Addr{ipv6DNS})
		Expect(report.Addresses).To(Equal(&[]provisioningv1.OOBAddress{
			{Address: "fd00:10:110::211", Family: v6, DefaultRoute: ptr.To(true)},
			{Address: "10.0.110.211", Family: v4, DefaultRoute: ptr.To(false)},
		}))
	})

	It("leaves out the addresses of a family the DPU doesn't use", func() {
		report := state(true, true, "10.0.110.211", "fd00:10:110::211").Report(ipv6Only, []netip.Addr{ipv6DNS})
		Expect(report.Addresses).To(Equal(&[]provisioningv1.OOBAddress{
			{Address: "fd00:10:110::211", Family: v6, DefaultRoute: ptr.To(true)},
		}))
	})

	It("lists at most 16 addresses", func() {
		s := state(true, true)
		for i := range 20 {
			s.Addresses = append(s.Addresses, netip.AddrFrom16([16]byte{0xfd, 15: byte(i + 1)}))
		}
		Expect(s.Report(ipv6Only, []netip.Addr{ipv6DNS}).Addresses).To(HaveValue(HaveLen(16)))
	})

	It("keeps room for each family of a DualStack DPU", func() {
		s := state(true, true, "10.0.110.211")
		for i := range 20 {
			s.Addresses = append(s.Addresses, netip.AddrFrom16([16]byte{0xfd, 15: byte(i + 1)}))
		}
		report := s.Report(dualStack, []netip.Addr{ipv6DNS})
		Expect(report.Addresses).To(HaveValue(HaveLen(9)))
		Expect((*report.Addresses)[8]).To(Equal(provisioningv1.OOBAddress{Address: "10.0.110.211", Family: v4, DefaultRoute: ptr.To(true)}))
		reason, _ := report.Readiness(dualStack)
		Expect(reason).To(Equal(provisioningv1.OOBNetworkFamiliesReady))
	})

	It("lists the DNS servers, at most 16, and no verdict", func() {
		Expect(state(false, true, "fd00:10:110::211").Report(ipv6Only, []netip.Addr{ipv6DNS, ipv4DNS})).To(Equal(provisioningv1.OOBNetworkStatus{
			Addresses:  &[]provisioningv1.OOBAddress{{Address: "fd00:10:110::211", Family: v6, DefaultRoute: ptr.To(true)}},
			DNSServers: []string{"fd00:10:110::53", "10.0.110.53"},
		}))
		servers := make([]netip.Addr, 0, 20)
		for i := range 20 {
			servers = append(servers, netip.AddrFrom4([4]byte{10, 0, 110, byte(i + 1)}))
		}
		Expect(state(false, true, "fd00:10:110::211").Report(ipv6Only, servers).DNSServers).To(HaveLen(16))
	})

	It("keeps a DNS server of the DPU's families when it caps the list", func() {
		servers := make([]netip.Addr, 0, 17)
		for i := range 16 {
			servers = append(servers, netip.AddrFrom4([4]byte{10, 0, 110, byte(i + 1)}))
		}
		servers = append(servers, ipv6DNS)
		report := state(false, true, "fd00:10:110::211").Report(ipv6Only, servers)
		Expect(report.DNSServers).To(HaveLen(16))
		Expect(report.DNSServers[0]).To(Equal("fd00:10:110::53"))
		reason, _ := report.Readiness(ipv6Only)
		Expect(reason).To(Equal(provisioningv1.OOBNetworkFamiliesReady))
	})

	DescribeTable("lets Readiness give the first problem, family by family, then DNS",
		func(s State, families []corev1.IPFamily, dnsServers []netip.Addr, wantReason provisioningv1.OOBNetworkReason, wantMessage string) {
			report := s.Report(families, dnsServers)
			reason, message := report.Readiness(families)
			Expect(reason).To(Equal(wantReason))
			Expect(message).To(Equal(wantMessage))
		},
		Entry("IPv4 ready", state(true, false, "10.0.110.211"), ipv4Only, []netip.Addr{ipv4DNS},
			provisioningv1.OOBNetworkFamiliesReady, ""),
		Entry("IPv4 without an IPv4 default route", state(false, true, "10.0.110.211"), ipv4Only, []netip.Addr{ipv4DNS},
			provisioningv1.OOBNetworkNoDefaultRoute, "oob_net0 has no IPv4 default route"),
		Entry("IPv4 with only an IPv6 DNS server", state(true, false, "10.0.110.211"), ipv4Only, []netip.Addr{ipv6DNS},
			provisioningv1.OOBNetworkNoDNSServer, "the DPU has no IPv4 DNS server"),
		Entry("IPv6 ready", state(false, true, "fd00:10:110::211"), ipv6Only, []netip.Addr{ipv6DNS},
			provisioningv1.OOBNetworkFamiliesReady, ""),
		Entry("DualStack ready with an IPv4 DNS server", state(true, true, "10.0.110.211", "fd00:10:110::211"), dualStack, []netip.Addr{ipv4DNS},
			provisioningv1.OOBNetworkFamiliesReady, ""),
		Entry("IPv6 without an IPv6 address", state(true, true, "10.0.110.211"), ipv6Only, []netip.Addr{ipv6DNS},
			provisioningv1.OOBNetworkFamilyMissing, "oob_net0 has no usable IPv6 address"),
		Entry("IPv6 without an IPv6 default route", state(true, false, "fd00:10:110::211"), ipv6Only, []netip.Addr{ipv6DNS},
			provisioningv1.OOBNetworkNoDefaultRoute, "oob_net0 has no IPv6 default route"),
		Entry("DualStack without an IPv4 address", state(true, true, "fd00:10:110::211"), dualStack, []netip.Addr{ipv6DNS},
			provisioningv1.OOBNetworkFamilyMissing, "oob_net0 has no usable IPv4 address"),
		Entry("DualStack without an IPv4 default route", state(false, true, "10.0.110.211", "fd00:10:110::211"), dualStack, []netip.Addr{ipv6DNS},
			provisioningv1.OOBNetworkNoDefaultRoute, "oob_net0 has no IPv4 default route"),
		Entry("IPv6 problems first in DualStack", state(false, false, "10.0.110.211"), dualStack, nil,
			provisioningv1.OOBNetworkFamilyMissing, "oob_net0 has no usable IPv6 address"),
		Entry("IPv6 without a DNS server", state(false, true, "fd00:10:110::211"), ipv6Only, nil,
			provisioningv1.OOBNetworkNoDNSServer, "the DPU has no IPv6 DNS server"),
		Entry("IPv6 with only an IPv4 DNS server", state(false, true, "fd00:10:110::211"), ipv6Only, []netip.Addr{ipv4DNS},
			provisioningv1.OOBNetworkNoDNSServer, "the DPU has no IPv6 DNS server"),
		Entry("DualStack without a DNS server", state(true, true, "10.0.110.211", "fd00:10:110::211"), dualStack, nil,
			provisioningv1.OOBNetworkNoDNSServer, "the DPU has no DNS server"),
	)
})

var _ = Describe("DNSServers", func() {
	It("returns the nameserver addresses", func() {
		path := filepath.Join(GinkgoT().TempDir(), "resolv.conf")
		Expect(os.WriteFile(path, []byte(`# This is /run/systemd/resolve/resolv.conf managed by man:systemd-resolved(8).
nameserver fd00:10:110::53
nameserver 10.0.110.53
nameserver fe80::1%oob_net0
nameserver not-an-address
search example.com
`), 0644)).To(Succeed())
		servers, err := DNSServers(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(servers).To(Equal([]netip.Addr{
			netip.MustParseAddr("fd00:10:110::53"),
			netip.MustParseAddr("10.0.110.53"),
			netip.MustParseAddr("fe80::1%oob_net0"),
		}))
	})

	It("returns none when the file is missing", func() {
		servers, err := DNSServers(filepath.Join(GinkgoT().TempDir(), "missing"))
		Expect(err).NotTo(HaveOccurred())
		Expect(servers).To(BeEmpty())
	})
})
