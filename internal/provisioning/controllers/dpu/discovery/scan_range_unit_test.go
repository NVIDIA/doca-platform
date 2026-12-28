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

package discovery

import (
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	. "github.com/onsi/gomega"
	"k8s.io/utils/ptr"
)

// TestScanRange checks the addresses a scan walks: both families, the IPv6 size limit, and ranges
// it can't scan.
func TestScanRange(t *testing.T) {
	tests := []struct {
		name       string
		start, end string
		wantSize   uint64
		wantErr    string
	}{
		{name: "IPv4, as before", start: "10.0.110.120", end: "10.0.110.125", wantSize: 6},
		{name: "IPv4 up to the last address", start: "255.255.255.254", end: "255.255.255.255", wantSize: 2},
		{name: "IPv6", start: "fd00:10:110::201", end: "fd00:10:110::204", wantSize: 4},
		{name: "the largest IPv6 range, a /112", start: "fd00:10:110::", end: "fd00:10:110::ffff", wantSize: 65536},
		{name: "an IPv6 range one address larger than a /112", start: "fd00:10:110::", end: "fd00:10:110::1:0", wantErr: "holds more than 65536 addresses"},
		{name: "mixed families", start: "10.0.110.120", end: "fd00:10:110::201", wantErr: "one IP family"},
		{name: "start after end", start: "fd00:10:110::204", end: "fd00:10:110::201", wantErr: "not after endIP"},
		{name: "not an address", start: "bmc", end: "10.0.110.125", wantErr: "invalid startIP"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			start, end, size, err := scanRange(provisioningv1.IPRange{StartIP: tt.start, EndIP: tt.end})
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(size).To(Equal(tt.wantSize))
			g.Expect(start.String()).To(Equal(tt.start))
			g.Expect(end.String()).To(Equal(tt.end))

			// Walking from start to end visits exactly size addresses, and stops at end.
			count := uint64(0)
			for ip := start; ; ip = ip.Next() {
				count++
				if ip == end {
					break
				}
			}
			g.Expect(count).To(Equal(size))
		})
	}
}

// TestScanWorkers checks explicit worker counts and the default of one per 255 addresses.
func TestScanWorkers(t *testing.T) {
	tests := []struct {
		name       string
		start, end string
		workers    *int
		want       int
		wantErr    string
	}{
		{name: "explicit worker count", start: "10.0.0.1", end: "10.0.0.8", workers: ptr.To(4), want: 4},
		{name: "zero workers", start: "10.0.0.1", end: "10.0.0.8", workers: ptr.To(0), wantErr: "workers must be positive"},
		{name: "negative workers", start: "10.0.0.1", end: "10.0.0.8", workers: ptr.To(-1), wantErr: "workers must be positive"},
		{name: "one IPv4 address", start: "10.0.110.122", end: "10.0.110.122", want: 1},
		{name: "IPv4, 255 addresses", start: "10.0.110.1", end: "10.0.110.255", want: 1},
		{name: "IPv4, 256 addresses", start: "10.0.110.0", end: "10.0.110.255", want: 2},
		{name: "IPv4 /16", start: "10.0.0.0", end: "10.0.255.255", want: 258},
		{name: "IPv6, 4 addresses", start: "fd00:10:110::201", end: "fd00:10:110::204", want: 1},
		{name: "IPv6 /112, the same as an IPv4 /16", start: "fd00:10:110::", end: "fd00:10:110::ffff", want: 258},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			spec := provisioningv1.DPUDiscoverySpec{
				Workers: tt.workers,
				IPRangeSpec: provisioningv1.IPRangeValidationSpec{
					IPRange: provisioningv1.IPRange{StartIP: tt.start, EndIP: tt.end},
				},
			}
			got, err := scanWorkers(spec)
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(got).To(Equal(tt.want))
		})
	}
}
