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
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

// TestDPUClusterSpecIPFamilies checks the families a DPU cluster gets from its
// Service ranges, preferred first.
func TestDPUClusterSpecIPFamilies(t *testing.T) {
	v4, v6 := corev1.IPv4Protocol, corev1.IPv6Protocol
	tests := []struct {
		name string
		spec DPUClusterSpec
		want []corev1.IPFamily
	}{
		{
			name: "IPv4 without Service ranges",
			spec: DPUClusterSpec{},
			want: []corev1.IPFamily{v4},
		},
		{
			name: "IPv6 with serviceCIDRv6 only",
			spec: DPUClusterSpec{
				ServiceCIDRv6: "fd00:10:96::/108",
			},
			want: []corev1.IPFamily{v6},
		},
		{
			name: "DualStack with both ranges, IPv6 first",
			spec: DPUClusterSpec{
				ServiceCIDRv6: "fd00:10:96::/108",
				ServiceCIDR:   "10.96.0.0/16",
			},
			want: []corev1.IPFamily{v6, v4},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			NewWithT(t).Expect(tt.spec.IPFamilies()).To(Equal(tt.want))
		})
	}
}

// TestDPUClusterSpecServiceIPFamilies checks the Service families of each
// kind of cluster: none for IPv4, so its Services stay as before.
func TestDPUClusterSpecServiceIPFamilies(t *testing.T) {
	v4, v6 := corev1.IPv4Protocol, corev1.IPv6Protocol
	tests := []struct {
		name         string
		spec         DPUClusterSpec
		wantPolicy   *corev1.IPFamilyPolicy
		wantFamilies []corev1.IPFamily
	}{
		{
			name: "IPv4",
			spec: DPUClusterSpec{},
		},
		{
			name: "IPv6",
			spec: DPUClusterSpec{
				ServiceCIDRv6: "fd00:10:96::/112",
			},
			wantPolicy:   ptr.To(corev1.IPFamilyPolicySingleStack),
			wantFamilies: []corev1.IPFamily{v6},
		},
		{
			name: "DualStack",
			spec: DPUClusterSpec{
				ServiceCIDRv6: "fd00:10:96::/112",
				ServiceCIDR:   "10.96.0.0/16",
			},
			wantPolicy:   ptr.To(corev1.IPFamilyPolicyRequireDualStack),
			wantFamilies: []corev1.IPFamily{v6, v4},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			policy, families := tt.spec.ServiceIPFamilies()
			g.Expect(policy).To(Equal(tt.wantPolicy))
			g.Expect(families).To(Equal(tt.wantFamilies))
		})
	}
}
