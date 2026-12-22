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
)

// TestIPFamilyPolicyFor checks the policy a DPU gets from its cluster's
// families, and that any list other than the three supported ones has none.
func TestIPFamilyPolicyFor(t *testing.T) {
	v4, v6 := corev1.IPv4Protocol, corev1.IPv6Protocol
	tests := []struct {
		name     string
		families []corev1.IPFamily
		want     IPFamilyPolicy
		wantOK   bool
	}{
		{
			name:     "IPv4",
			families: []corev1.IPFamily{v4},
			want:     IPFamilyPolicyIPv4,
			wantOK:   true,
		},
		{
			name:     "IPv6",
			families: []corev1.IPFamily{v6},
			want:     IPFamilyPolicyIPv6,
			wantOK:   true,
		},
		{
			name:     "DualStack, IPv6 first",
			families: []corev1.IPFamily{v6, v4},
			want:     IPFamilyPolicyDualStack,
			wantOK:   true,
		},
		{
			name: "no families reported yet",
		},
		{
			name:     "IPv4 first is not supported",
			families: []corev1.IPFamily{v4, v6},
		},
		{
			name:     "duplicate family",
			families: []corev1.IPFamily{v6, v6},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			got, ok := IPFamilyPolicyFor(tt.families)
			g.Expect(ok).To(Equal(tt.wantOK))
			g.Expect(got).To(Equal(tt.want))
		})
	}
}

// TestIPFamilyPolicyFamilies checks the families of each policy, preferred
// first, that an empty policy is IPv4, and that IPFamilyPolicyFor maps the
// families back to the policy.
func TestIPFamilyPolicyFamilies(t *testing.T) {
	v4, v6 := corev1.IPv4Protocol, corev1.IPv6Protocol
	tests := []struct {
		name       string
		policy     IPFamilyPolicy
		want       []corev1.IPFamily
		wantPolicy IPFamilyPolicy
	}{
		{name: "empty", policy: "", want: []corev1.IPFamily{v4}, wantPolicy: IPFamilyPolicyIPv4},
		{name: "IPv4", policy: IPFamilyPolicyIPv4, want: []corev1.IPFamily{v4}, wantPolicy: IPFamilyPolicyIPv4},
		{name: "IPv6", policy: IPFamilyPolicyIPv6, want: []corev1.IPFamily{v6}, wantPolicy: IPFamilyPolicyIPv6},
		{name: "DualStack", policy: IPFamilyPolicyDualStack, want: []corev1.IPFamily{v6, v4}, wantPolicy: IPFamilyPolicyDualStack},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(tt.policy.Families()).To(Equal(tt.want))
			policy, ok := IPFamilyPolicyFor(tt.policy.Families())
			g.Expect(ok).To(BeTrue())
			g.Expect(policy).To(Equal(tt.wantPolicy))
		})
	}
}

// TestIPFamilyPolicyUsesIPv6 checks which policies bring up IPv6 on oob_net0.
func TestIPFamilyPolicyUsesIPv6(t *testing.T) {
	g := NewWithT(t)
	g.Expect(IPFamilyPolicy("").UsesIPv6()).To(BeFalse())
	g.Expect(IPFamilyPolicyIPv4.UsesIPv6()).To(BeFalse())
	g.Expect(IPFamilyPolicyIPv6.UsesIPv6()).To(BeTrue())
	g.Expect(IPFamilyPolicyDualStack.UsesIPv6()).To(BeTrue())
}
