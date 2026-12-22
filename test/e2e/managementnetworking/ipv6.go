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

package managementnetworking

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// IPv6NodeAddresses requires global or unique-local IPv6 node addresses.
func IPv6NodeAddresses(node corev1.Node) ([]netip.Addr, error) {
	var addresses []netip.Addr
	for _, address := range node.Status.Addresses {
		if address.Type != corev1.NodeInternalIP && address.Type != corev1.NodeExternalIP {
			continue
		}
		ip, err := netip.ParseAddr(address.Address)
		if err != nil || !ip.Is6() || ip.Is4In6() || !ip.IsGlobalUnicast() {
			return nil, fmt.Errorf("node %s has a non-global-IPv6 %s", node.Name, address.Type)
		}
		if address.Type == corev1.NodeInternalIP {
			addresses = append(addresses, ip)
		}
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("node %s has no IPv6 InternalIP", node.Name)
	}
	return addresses, nil
}

// ValidateIPv6OOB rejects IPv4 and unusable node addresses on the OOB interface.
func ValidateIPv6OOB(data []byte, nodeIPs []netip.Addr) error {
	var links []struct {
		AddrInfo []struct {
			Local     string `json:"local"`
			Tentative bool   `json:"tentative"`
			DADFailed bool   `json:"dadfailed"`
			Temporary bool   `json:"temporary"`
		} `json:"addr_info"`
	}
	if err := json.Unmarshal(data, &links); err != nil {
		return fmt.Errorf("decode OOB addresses: %w", err)
	}
	usable := map[netip.Addr]struct{}{}
	for _, link := range links {
		for _, address := range link.AddrInfo {
			ip, err := netip.ParseAddr(address.Local)
			if err != nil || ip.Is4() || ip.Is4In6() {
				return fmt.Errorf("oob_net0 has an invalid or IPv4 address")
			}
			if ip.IsGlobalUnicast() && !address.Tentative && !address.DADFailed && !address.Temporary {
				usable[ip] = struct{}{}
			}
		}
	}
	for _, ip := range nodeIPs {
		if _, found := usable[ip]; !found {
			return fmt.Errorf("a node InternalIP is missing or not usable on oob_net0")
		}
	}
	return nil
}

// HasIPv6APIConnection finds an established OOB connection to an external API endpoint.
func HasIPv6APIConnection(table string, nodeIPs []netip.Addr, endpoints []netip.AddrPort) bool {
	for _, line := range strings.Split(table, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[3] != "01" { // TCP_ESTABLISHED
			continue
		}
		local, _, _ := strings.Cut(fields[1], ":")
		for _, nodeIP := range nodeIPs {
			if local != procIPv6Address(nodeIP) {
				continue
			}
			for _, endpoint := range endpoints {
				remote := fmt.Sprintf("%s:%04X", procIPv6Address(endpoint.Addr()), endpoint.Port())
				if fields[2] == remote {
					return true
				}
			}
		}
	}
	return false
}

// procIPv6Address writes Linux tcp6 words for little-endian DPU platforms.
func procIPv6Address(ip netip.Addr) string {
	b := ip.As16()
	return fmt.Sprintf("%08X%08X%08X%08X", binary.LittleEndian.Uint32(b[0:4]), binary.LittleEndian.Uint32(b[4:8]),
		binary.LittleEndian.Uint32(b[8:12]), binary.LittleEndian.Uint32(b[12:16]))
}
