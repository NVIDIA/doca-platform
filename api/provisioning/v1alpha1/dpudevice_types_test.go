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

package v1alpha1

import (
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	"k8s.io/utils/ptr"
)

// TestBMCAddress checks the BMC base URL: an IPv4 address as before, an IPv6
// address in brackets, and "" until status records the address and port.
func TestBMCAddress(t *testing.T) {
	tests := []struct {
		name string
		ip   *string
		port *uint32
		want string
	}{
		{
			name: "no address yet",
			port: ptr.To(uint32(443)),
			want: "",
		},
		{
			name: "no port yet",
			ip:   ptr.To("10.0.110.121"),
			want: "",
		},
		{
			name: "IPv4 as before",
			ip:   ptr.To("10.0.110.121"),
			port: ptr.To(uint32(443)),
			want: "https://10.0.110.121:443",
		},
		{
			name: "IPv6 in brackets",
			ip:   ptr.To("fd00:10:110::201"),
			port: ptr.To(uint32(443)),
			want: "https://[fd00:10:110::201]:443",
		},
		{
			name: "IPv6 with another port",
			ip:   ptr.To("fd00:10:110::201"),
			port: ptr.To(uint32(8443)),
			want: "https://[fd00:10:110::201]:8443",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			device := &DPUDevice{
				Status: DPUDeviceStatus{
					BMCIP:   tt.ip,
					BMCPort: tt.port,
				},
			}
			got := device.BMCAddress()
			g.Expect(got).To(Equal(tt.want))
			if tt.want == "" {
				return
			}

			// The URL reads back as the same host and port.
			u, err := url.Parse(got)
			g.Expect(err).ToNot(HaveOccurred())
			g.Expect(u.Hostname()).To(Equal(*tt.ip))
			wantPort := strconv.FormatUint(uint64(*tt.port), 10)
			g.Expect(u.Port()).To(Equal(wantPort))
		})
	}
}

// TestDPUTypeIsBF4Family checks that only BlueField-4 and BlueField-4 CMX
// are provisioned like a BlueField-4.
func TestDPUTypeIsBF4Family(t *testing.T) {
	for dpuType, want := range map[DPUType]bool{
		DPUTypeBlueField3:    false,
		DPUTypeBlueField4:    true,
		DPUTypeBlueField4CMX: true,
		"":                   false,
	} {
		if got := dpuType.IsBF4Family(); got != want {
			t.Errorf("DPUType(%q).IsBF4Family() = %v, want %v", dpuType, got, want)
		}
	}
}

// TestBMCIPLabelValue checks the BMC IP label value: IPv4 unchanged, IPv6
// in full with "-" for ":", and the address back when "-" is replaced by ":".
func TestBMCIPLabelValue(t *testing.T) {
	tests := []struct {
		addr string
		want string
	}{
		{addr: "10.1.2.3", want: "10.1.2.3"},
		{addr: "fd00:10:110::201", want: "fd00-0010-0110-0000-0000-0000-0000-0201"},
		{addr: "2001:db8:1:2:3:4::", want: "2001-0db8-0001-0002-0003-0004-0000-0000"},
		{addr: "FD00:10:110::201", want: "fd00-0010-0110-0000-0000-0000-0000-0201"},
		{addr: "::ffff:10.1.2.3", want: "10.1.2.3"},
	}
	for _, tt := range tests {
		t.Run(tt.addr, func(t *testing.T) {
			g := NewWithT(t)
			addr := netip.MustParseAddr(tt.addr)
			got := BMCIPLabelValue(addr)
			g.Expect(got).To(Equal(tt.want))
			back, err := netip.ParseAddr(strings.ReplaceAll(got, "-", ":"))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(back).To(Equal(addr.Unmap()))
		})
	}
}
