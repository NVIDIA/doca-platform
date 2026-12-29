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
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestIsKnownDPUTypeRecognizesBlueField4CMX verifies that CMX Initializing recognizes
// BlueField4CMX as a known DPU type while still rejecting empty and Unknown types.
func TestIsKnownDPUTypeRecognizesBlueField4CMX(t *testing.T) {
	cases := []struct {
		name    string
		dpuType provisioningv1.DPUType
		want    bool
	}{
		{
			name:    "BlueField4CMX is known",
			dpuType: provisioningv1.DPUTypeBlueField4CMX,
			want:    true,
		},
		{
			name:    "BlueField4 is rejected by CMX handler",
			dpuType: provisioningv1.DPUTypeBlueField4,
			want:    false,
		},
		{
			name:    "Unknown is rejected",
			dpuType: provisioningv1.DPUTypeUnknown,
			want:    false,
		},
		{
			name:    "Empty is rejected",
			dpuType: "",
			want:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isKnownDPUType(tc.dpuType); got != tc.want {
				t.Fatalf("isKnownDPUType(%q) = %v, want %v", tc.dpuType, got, tc.want)
			}
		})
	}
}

// TestIPFamilyPolicyForSupportsOnlyIPv4 verifies that a BF4-CMX DPU takes the IPv4 policy of its DPU
// cluster, waits while the cluster hasn't reported its families, and is refused IPv6 and DualStack,
// also when its policy is already set.
func TestIPFamilyPolicyForSupportsOnlyIPv4(t *testing.T) {
	cluster := func(families ...corev1.IPFamily) *provisioningv1.DPUCluster {
		c := &provisioningv1.DPUCluster{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns",
				Name:      "c",
			},
		}
		c.Status.IPFamilies = families
		return c
	}
	cases := []struct {
		name       string
		stamped    provisioningv1.IPFamilyPolicy
		cluster    *provisioningv1.DPUCluster
		wantPolicy provisioningv1.IPFamilyPolicy
		wantReason string
	}{
		{
			name:       "an IPv4 cluster gives IPv4",
			cluster:    cluster(corev1.IPv4Protocol),
			wantPolicy: provisioningv1.IPFamilyPolicyIPv4,
		},
		{
			name:       "an IPv4 policy that is already set stays",
			stamped:    provisioningv1.IPFamilyPolicyIPv4,
			cluster:    cluster(),
			wantPolicy: provisioningv1.IPFamilyPolicyIPv4,
		},
		{
			name:       "waits while the cluster reports no families",
			cluster:    cluster(),
			wantReason: "DPUClusterIPFamiliesUnknown",
		},
		{
			name:       "refuses an IPv6 cluster",
			cluster:    cluster(corev1.IPv6Protocol),
			wantReason: "IPFamilyNotSupported",
		},
		{
			name:       "refuses a DualStack cluster",
			cluster:    cluster(corev1.IPv6Protocol, corev1.IPv4Protocol),
			wantReason: "IPFamilyNotSupported",
		},
		{
			name:       "refuses an IPv6 policy that is already set",
			stamped:    provisioningv1.IPFamilyPolicyIPv6,
			cluster:    cluster(corev1.IPv6Protocol),
			wantReason: "IPFamilyNotSupported",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			policy, reason, err := ipFamilyPolicyFor(tc.stamped, tc.cluster)
			if policy != tc.wantPolicy || reason != tc.wantReason || (err != nil) != (tc.wantReason != "") {
				t.Fatalf("ipFamilyPolicyFor(%q, %v) = %q, %q, %v; want %q, %q",
					tc.stamped, tc.cluster.Status.IPFamilies, policy, reason, err, tc.wantPolicy, tc.wantReason)
			}
		})
	}
}
