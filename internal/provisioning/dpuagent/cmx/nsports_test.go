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

package cmx

import (
	"fmt"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/nvconfig"
	pciutil "github.com/nvidia/doca-platform/internal/provisioning/utils/pci"
)

// cx9Ports returns the N/S ports of cards ConnectX-9 cards, each with two ECPF functions.
// On CMX, N/S ConnectX-9 NICs report PCI device ID 0xa2df (BlueField4DeviceID), not 0x1025.
// Netdev names follow the CMX rule B<domain><bus><port> from 85-CMX-BF4-naming.rules, so
// card 0 at 0001:01 gets B11p0/B11p1. The PCI addresses are fixtures, not the real CMX layout.
func cx9Ports(cards int) []pciutil.NICPort {
	ports := make([]pciutil.NICPort, 0, 2*cards)
	for card := 0; card < cards; card++ {
		for fn := 0; fn < 2; fn++ {
			ports = append(ports, pciutil.NICPort{
				Netdev:     fmt.Sprintf("B%d1p%d", 1+2*card, fn),
				PCIAddress: fmt.Sprintf("000%d:01:00.%d", 1+2*card, fn),
				DeviceID:   pciutil.BlueField4DeviceID,
			})
		}
	}
	return ports
}

// resolveNVConfig runs the shared nvconfig resolution against ports with the given flavor
// NVConfig entries and returns the per-PCI plan. Fixture ports are filtered through
// pciutil.NSPortFilter so the test exercises production N/S device-ID filtering rather than
// bypassing it.
func resolveNVConfig(t *testing.T, ports []pciutil.NICPort, nvconfigs []provisioningv1.NVConfig) map[string]operations.NVConfigParams {
	t.Helper()
	optCtx := &operations.Context{}
	optCtx.DiscoverPorts = func(scope pciutil.PortScope) ([]pciutil.NICPort, error) {
		if scope != pciutil.PortScopeNS {
			return nil, fmt.Errorf("unexpected port scope %q", scope)
		}
		filtered := make([]pciutil.NICPort, 0, len(ports))
		for _, p := range ports {
			if pciutil.NSPortFilter(&p) {
				filtered = append(filtered, p)
			}
		}
		return filtered, nil
	}
	optCtx.DPUFlavor.Spec.NVConfig = nvconfigs
	resolved, err := nvconfig.EnsureResolved(optCtx)
	if err != nil {
		t.Fatalf("EnsureResolved: %v", err)
	}
	return resolved.PCIToParams
}

// TestNVConfigWildcardAppliesToEveryCX9Function checks that a wildcard NVConfig reaches every
// N/S function for one ConnectX-9 card and for two, with no fixed card count.
func TestNVConfigWildcardAppliesToEveryCX9Function(t *testing.T) {
	for _, cards := range []int{1, 2} {
		ports := cx9Ports(cards)
		got := resolveNVConfig(t, ports, []provisioningv1.NVConfig{
			{
				Parameters: []string{"A=1", "B=2"},
			},
		})
		if len(got) != len(ports) {
			t.Fatalf("cards=%d: resolved %d functions, want %d", cards, len(got), len(ports))
		}
		for _, port := range ports {
			pci := pciutil.NormalizeAddress(port.PCIAddress)
			if got[pci].Params != "A=1 B=2" {
				t.Errorf("cards=%d: %s params=%q, want %q", cards, pci, got[pci].Params, "A=1 B=2")
			}
		}
	}
}

// TestNVConfigPerPortTargetsOnlyThatFunction checks that a per-port NVConfig entry reaches only
// the matching netdev for one ConnectX-9 card and for two.
func TestNVConfigPerPortTargetsOnlyThatFunction(t *testing.T) {
	port := "B11p1"
	for _, cards := range []int{1, 2} {
		ports := cx9Ports(cards)
		got := resolveNVConfig(t, ports, []provisioningv1.NVConfig{
			{
				Device:     &port,
				Parameters: []string{"A=1"},
			},
		})
		for _, p := range ports {
			pci := pciutil.NormalizeAddress(p.PCIAddress)
			want := ""
			if p.Netdev == port {
				want = "A=1"
			}
			if got[pci].Params != want {
				t.Errorf("cards=%d: %s (%s) params=%q, want %q", cards, pci, p.Netdev, got[pci].Params, want)
			}
		}
	}
}

// TestNVConfigExcludesEWConnectX9Ports checks that pciutil.NSPortFilter includes CMX N/S
// ConnectX-9 ports (0xa2df / BlueField4DeviceID) and excludes E/W ConnectX-9 ports (0x1025).
func TestNVConfigExcludesEWConnectX9Ports(t *testing.T) {
	nsPorts := cx9Ports(2)
	ewPort := pciutil.NICPort{
		Netdev:     "ew0",
		PCIAddress: "0005:01:00.0",
		DeviceID:   "0x1025",
	}
	allPorts := make([]pciutil.NICPort, 0, len(nsPorts)+1)
	allPorts = append(allPorts, nsPorts[:2]...)
	allPorts = append(allPorts, ewPort)
	allPorts = append(allPorts, nsPorts[2:]...)

	got := resolveNVConfig(t, allPorts, []provisioningv1.NVConfig{
		{
			Parameters: []string{"A=1"},
		},
	})
	if len(got) != len(nsPorts) {
		t.Fatalf("resolved %d functions, want %d (E/W 0x1025 port must be excluded)", len(got), len(nsPorts))
	}
	ewPCI := pciutil.NormalizeAddress(ewPort.PCIAddress)
	if _, ok := got[ewPCI]; ok {
		t.Errorf("unexpected NVConfig entry for E/W 0x1025 port %s", ewPCI)
	}
	for _, port := range nsPorts {
		pci := pciutil.NormalizeAddress(port.PCIAddress)
		if got[pci].Params != "A=1" {
			t.Errorf("%s params=%q, want %q", pci, got[pci].Params, "A=1")
		}
	}
}
