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

// Package oobnet reads the IP state of oob_net0, the DPU's out-of-band management port, and
// reports it in agentStatus.oobNetwork.
package oobnet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/utils/bash"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

const (
	// Interface is the DPU's out-of-band management port.
	Interface = "oob_net0"
	// maxReportedAddresses is the most addresses agentStatus.oobNetwork takes.
	maxReportedAddresses = 16
	// maxReportedDNSServers is the most DNS servers agentStatus.oobNetwork takes.
	maxReportedDNSServers = 16
)

// State is the IP state of oob_net0.
type State struct {
	// Addresses are the global addresses a node can use: not temporary (privacy), not in or
	// failed by duplicate address detection, and not deprecated. They are sorted, IPv4 first.
	Addresses []netip.Addr
	// DefaultRoute tells which families have a default route on oob_net0.
	DefaultRoute map[corev1.IPFamily]bool
}

// AddressesOf returns the addresses of one family, lowest first.
func (s State) AddressesOf(family corev1.IPFamily) []netip.Addr {
	var addresses []netip.Addr
	for _, address := range s.Addresses {
		if FamilyOf(address) == family {
			addresses = append(addresses, address)
		}
	}
	return addresses
}

// FamilyOf returns the IP family of an address.
func FamilyOf(address netip.Addr) corev1.IPFamily {
	if address.Is4() {
		return corev1.IPv4Protocol
	}
	return corev1.IPv6Protocol
}

// Report returns the agentStatus.oobNetwork of a DPU with families, preferred first, and the
// DNS servers dnsServers: the addresses of those families and the DNS servers, as facts. Each
// family gets an equal share of the addresses it can list, so that a family with many addresses
// can't push another out. Whether that is enough for the DPU, the agent and the DPU controller
// both tell from the report with its Readiness.
func (s State) Report(families []corev1.IPFamily, dnsServers []netip.Addr) provisioningv1.OOBNetworkStatus {
	// A completed check with no usable addresses must report [] rather than omit the field.
	reportedAddresses := []provisioningv1.OOBAddress{}
	perFamily := maxReportedAddresses
	if len(families) > 0 {
		perFamily = maxReportedAddresses / len(families)
	}
	for _, family := range families {
		addresses := s.AddressesOf(family)
		if len(addresses) > perFamily {
			addresses = addresses[:perFamily]
		}
		for _, address := range addresses {
			reportedAddresses = append(reportedAddresses, provisioningv1.OOBAddress{
				Address:      address.String(),
				Family:       family,
				DefaultRoute: ptr.To(s.DefaultRoute[family]),
			})
		}
	}
	report := provisioningv1.OOBNetworkStatus{Addresses: &reportedAddresses}
	// The DNS servers of the DPU's families come first, so that the cap can't push out the only
	// one the DPU can use.
	for _, inFamilies := range []bool{true, false} {
		for _, server := range dnsServers {
			if len(report.DNSServers) == maxReportedDNSServers {
				break
			}
			if slices.Contains(families, FamilyOf(server)) == inFamilies {
				report.DNSServers = append(report.DNSServers, server.String())
			}
		}
	}
	return report
}

// DNSServers returns the nameserver addresses in a resolv.conf file. A missing file has none.
func DNSServers(path string) ([]netip.Addr, error) {
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the DNS servers: %w", err)
	}
	var servers []netip.Addr
	for _, line := range strings.Split(string(content), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		if server, err := netip.ParseAddr(fields[1]); err == nil {
			servers = append(servers, server.Unmap())
		}
	}
	return servers, nil
}

// Read reads the state of oob_net0 with ip(8).
func Read(run bash.RunFunc) (State, error) {
	stdout, stderr, err := run("ip -j addr show dev " + Interface)
	if err != nil {
		return State{}, fmt.Errorf("reading the addresses of %s: %w, stderr: %s", Interface, err, stderr.String())
	}
	addresses, err := parseAddresses(stdout.Bytes())
	if err != nil {
		return State{}, err
	}
	state := State{
		Addresses:    addresses,
		DefaultRoute: map[corev1.IPFamily]bool{},
	}
	for family, flag := range map[corev1.IPFamily]string{corev1.IPv4Protocol: "-4", corev1.IPv6Protocol: "-6"} {
		stdout, stderr, err := run(fmt.Sprintf("ip -j %s route show default dev %s", flag, Interface))
		if err != nil {
			return State{}, fmt.Errorf("reading the %s default route of %s: %w, stderr: %s", family, Interface, err, stderr.String())
		}
		hasRoute, err := hasRoute(stdout.Bytes())
		if err != nil {
			return State{}, err
		}
		state.DefaultRoute[family] = hasRoute
	}
	return state, nil
}

// ipLink is the part of an `ip -j addr show` entry that Read uses. ip(8) prints each address
// flag as a boolean member.
type ipLink struct {
	AddrInfo []struct {
		Local      string `json:"local"`
		Scope      string `json:"scope"`
		Temporary  bool   `json:"temporary"`
		Tentative  bool   `json:"tentative"`
		DADFailed  bool   `json:"dadfailed"`
		Deprecated bool   `json:"deprecated"`
	} `json:"addr_info"`
}

func parseAddresses(output []byte) ([]netip.Addr, error) {
	var links []ipLink
	if err := json.Unmarshal(output, &links); err != nil {
		return nil, fmt.Errorf("parsing the addresses of %s: %w", Interface, err)
	}
	var addresses []netip.Addr
	for _, link := range links {
		for _, info := range link.AddrInfo {
			if info.Scope != "global" || info.Temporary || info.Tentative || info.DADFailed || info.Deprecated {
				continue
			}
			address, err := netip.ParseAddr(info.Local)
			if err != nil {
				return nil, fmt.Errorf("parsing an address of %s: %w", Interface, err)
			}
			addresses = append(addresses, address.Unmap())
		}
	}
	slices.SortFunc(addresses, func(a, b netip.Addr) int { return a.Compare(b) })
	return slices.Compact(addresses), nil
}

func hasRoute(output []byte) (bool, error) {
	output = bytes.TrimSpace(output)
	if len(output) == 0 {
		return false, nil
	}
	var routes []json.RawMessage
	if err := json.Unmarshal(output, &routes); err != nil {
		return false, fmt.Errorf("parsing the default routes of %s: %w", Interface, err)
	}
	return len(routes) > 0, nil
}
