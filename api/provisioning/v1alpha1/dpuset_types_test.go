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

import "testing"

// TestIsAstraEnabledForNonBlueField4 checks that an Astra-enabled DPUSet
// rejects every device that is not a BlueField4, including a BlueField4CMX
// device. The DPU agent does not provision CMX NICs yet, so Astra stays gated
// to BlueField4.
func TestIsAstraEnabledForNonBlueField4(t *testing.T) {
	astra := func(enabled *bool) *DPUSet {
		set := &DPUSet{}
		set.Spec.DPUTemplate.Spec.AstraEnabled = enabled
		return set
	}
	enabled, disabled := true, false

	for name, tc := range map[string]struct {
		set     *DPUSet
		dpuType DPUType
		want    bool
	}{
		"astra on, BlueField3": {
			set:     astra(&enabled),
			dpuType: DPUTypeBlueField3,
			want:    true,
		},
		"astra on, unknown type": {
			set:     astra(&enabled),
			dpuType: "",
			want:    true,
		},
		"astra on, BlueField4": {
			set:     astra(&enabled),
			dpuType: DPUTypeBlueField4,
			want:    false,
		},
		"astra on, BlueField4CMX": {
			set:     astra(&enabled),
			dpuType: DPUTypeBlueField4CMX,
			want:    true,
		},
		"astra off, BlueField4CMX": {
			set:     astra(&disabled),
			dpuType: DPUTypeBlueField4CMX,
			want:    false,
		},
		"astra off, BlueField3": {
			set:     astra(&disabled),
			dpuType: DPUTypeBlueField3,
			want:    false,
		},
		"astra unset, BlueField3": {
			set:     astra(nil),
			dpuType: DPUTypeBlueField3,
			want:    false,
		},
	} {
		device := DPUDevice{
			Status: DPUDeviceStatus{
				DPUType: tc.dpuType,
			},
		}
		if got := tc.set.IsAstraEnabledForNonBlueField4(device); got != tc.want {
			t.Errorf("%s: IsAstraEnabledForNonBlueField4() = %v, want %v", name, got, tc.want)
		}
	}
}
