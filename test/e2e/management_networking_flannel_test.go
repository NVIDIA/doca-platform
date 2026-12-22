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

package e2e

import (
	"net/netip"
	"testing"

	. "github.com/onsi/gomega"
)

// TestNodePodRanges checks that the traffic probes use the Flannel address space.
func TestNodePodRanges(t *testing.T) {
	flannel := map[string]netip.Prefix{
		"4": netip.MustParsePrefix("10.244.0.0/14"),
		"6": netip.MustParsePrefix("fd00:10:244::/48"),
	}
	for _, tt := range []struct {
		name     string
		cidrs    []string
		families []string
		wantErr  string
	}{
		{
			name:     "IPv4 allocation",
			cidrs:    []string{"10.244.1.0/24"},
			families: []string{"4"},
		},
		{
			name:     "IPv6 allocation",
			cidrs:    []string{"fd00:10:244:1::/64"},
			families: []string{"6"},
		},
		{
			name:     "dual-stack allocations",
			cidrs:    []string{"fd00:10:244:1::/64", "10.244.1.0/24"},
			families: []string{"6", "4"},
		},
		{
			name:     "IPv4 allocation outside Flannel",
			cidrs:    []string{"10.240.1.0/24"},
			families: []string{"4"},
			wantErr:  "must fit the IPv4 Flannel range",
		},
		{
			name:     "IPv6 allocation wider than Flannel",
			cidrs:    []string{"fd00:10:244::/47"},
			families: []string{"6"},
			wantErr:  "must fit the IPv6 Flannel range",
		},
		{
			name:     "dual-stack allocations in the wrong order",
			cidrs:    []string{"10.244.1.0/24", "fd00:10:244:1::/64"},
			families: []string{"6", "4"},
			wantErr:  "must fit the IPv6 Flannel range",
		},
		{
			name:     "missing allocation",
			cidrs:    []string{"fd00:10:244:1::/64"},
			families: []string{"6", "4"},
			wantErr:  "expected one pod range per family",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ranges, err := nodePodRanges(tt.cidrs, tt.families, flannel)
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			for i, family := range tt.families {
				g.Expect(ranges[family]).To(Equal(netip.MustParsePrefix(tt.cidrs[i])))
			}
		})
	}
}
