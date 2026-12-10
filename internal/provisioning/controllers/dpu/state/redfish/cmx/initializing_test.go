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
