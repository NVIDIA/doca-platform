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
	"net/netip"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// TestIPv6OnlyNodeAddresses rejects node addresses that hide IPv4 fallback.
func TestIPv6OnlyNodeAddresses(t *testing.T) {
	for _, tt := range []struct {
		name      string
		addresses []corev1.NodeAddress
		wantError bool
	}{
		{
			name: "IPv6 with hostname",
			addresses: []corev1.NodeAddress{
				{
					Type:    corev1.NodeHostName,
					Address: "dpu-one",
				}, {
					Type:    corev1.NodeInternalIP,
					Address: "fd00::1",
				}},
		},
		{
			name:      "missing InternalIP",
			wantError: true,
		},
		{
			name: "IPv4 node",
			addresses: []corev1.NodeAddress{{
				Type:    corev1.NodeInternalIP,
				Address: "10.0.0.1",
			}},
			wantError: true,
		},
		{
			name: "dual-stack node",
			addresses: []corev1.NodeAddress{
				{
					Type:    corev1.NodeInternalIP,
					Address: "fd00::1",
				}, {
					Type:    corev1.NodeInternalIP,
					Address: "10.0.0.1",
				}},
			wantError: true,
		},
		{
			name: "IPv4 external address",
			addresses: []corev1.NodeAddress{
				{
					Type:    corev1.NodeInternalIP,
					Address: "fd00::1",
				}, {
					Type:    corev1.NodeExternalIP,
					Address: "10.0.0.1",
				}},
			wantError: true,
		},
		{
			name: "link-local node",
			addresses: []corev1.NodeAddress{{
				Type:    corev1.NodeInternalIP,
				Address: "fe80::1",
			}},
			wantError: true,
		},
		{
			name: "mapped IPv4",
			addresses: []corev1.NodeAddress{{
				Type:    corev1.NodeInternalIP,
				Address: "::ffff:10.0.0.1",
			}},
			wantError: true,
		},
		{
			name: "invalid node address",
			addresses: []corev1.NodeAddress{{
				Type:    corev1.NodeInternalIP,
				Address: "invalid",
			}},
			wantError: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := IPv6NodeAddresses(corev1.Node{
				Status: corev1.NodeStatus{
					Addresses: tt.addresses,
				},
			})
			if (err != nil) != tt.wantError {
				t.Fatalf("error = %v, want error = %t", err, tt.wantError)
			}
		})
	}
}

// TestIPv6OnlyOOB checks address-family, DAD and privacy-address failures.
func TestIPv6OnlyOOB(t *testing.T) {
	for _, tt := range []struct {
		name      string
		data      string
		wantError bool
	}{
		{
			name: "IPv6 with link-local",
			data: `[{"addr_info":[{"local":"fd00::1"},{"local":"fe80::1"}]}]`,
		},
		{
			name:      "IPv4 fallback",
			data:      `[{"addr_info":[{"local":"fd00::1"},{"local":"10.0.0.1"}]}]`,
			wantError: true,
		},
		{
			name:      "IPv4 link-local",
			data:      `[{"addr_info":[{"local":"fd00::1"},{"local":"169.254.1.1"}]}]`,
			wantError: true,
		},
		{
			name:      "mapped IPv4",
			data:      `[{"addr_info":[{"local":"fd00::1"},{"local":"::ffff:10.0.0.1"}]}]`,
			wantError: true,
		},
		{
			name:      "no OOB interface",
			data:      `[]`,
			wantError: true,
		},
		{
			name:      "link-local only",
			data:      `[{"addr_info":[{"local":"fe80::1"}]}]`,
			wantError: true,
		},
		{
			name:      "wrong node address",
			data:      `[{"addr_info":[{"local":"fd00::2"}]}]`,
			wantError: true,
		},
		{
			name:      "tentative node address",
			data:      `[{"addr_info":[{"local":"fd00::1","tentative":true}]}]`,
			wantError: true,
		},
		{
			name:      "failed DAD",
			data:      `[{"addr_info":[{"local":"fd00::1","dadfailed":true}]}]`,
			wantError: true,
		},
		{
			name:      "temporary node address",
			data:      `[{"addr_info":[{"local":"fd00::1","temporary":true}]}]`,
			wantError: true,
		},
		{
			name:      "invalid address",
			data:      `[{"addr_info":[{"local":"invalid"}]}]`,
			wantError: true,
		},
		{
			name:      "malformed output",
			data:      `invalid`,
			wantError: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateIPv6OOB([]byte(tt.data), []netip.Addr{netip.MustParseAddr("fd00::1")})
			if (err != nil) != tt.wantError {
				t.Fatalf("error = %v, want error = %t", err, tt.wantError)
			}
		})
	}
}

// TestIPv6OnlyAPIConnection checks Linux socket encoding and external API matching.
func TestIPv6OnlyAPIConnection(t *testing.T) {
	// Linux tcp6 rows for fd00::1 -> [fd00::200]:30367. Keep these literals
	// independent of procIPv6Address to catch byte-order mistakes.
	const local = "000000FD000000000000000001000000:C350"
	const remote = "000000FD000000000000000000020000:769F"
	for _, tt := range []struct {
		name  string
		table string
		want  bool
	}{
		{
			name:  "established IPv6 API",
			table: "0: " + local + " " + remote + " 01",
			want:  true,
		},
		{
			name:  "API reconnecting",
			table: "0: " + local + " " + remote + " 02",
		},
		{
			name:  "wrong API port",
			table: "0: " + local + " 000000FD000000000000000000020000:01BB 01",
		},
		{
			name:  "tenant Service instead of external API",
			table: "0: " + local + " 000000FD000000000000000001000000:769F 01",
		},
		{
			name:  "connection from another interface",
			table: "0: 000000FD000000000000000002000000:C350 " + remote + " 01",
		},
		{
			name:  "IPv4-mapped connection",
			table: "0: " + local + " 0000000000000000FFFF00000100000A:769F 01",
		},
		{
			name:  "IPv4 only or no sockets",
			table: "sl local_address remote_address st\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := HasIPv6APIConnection(tt.table, []netip.Addr{netip.MustParseAddr("fd00::1")},
				[]netip.AddrPort{netip.MustParseAddrPort("[fd00::200]:30367")})
			if got != tt.want {
				t.Fatalf("has IPv6 API connection = %t, want %t", got, tt.want)
			}
		})
	}
}
