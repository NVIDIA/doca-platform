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

package dpu

import (
	"context"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
)

// TestPhaseHandlerForDispatchesCMXToIsolatedHandlers verifies BlueField4CMX DPUs use cmxHandlers
// while BF3 and BF4 DPUs continue to use the default handlers map.
func TestPhaseHandlerForDispatchesCMXToIsolatedHandlers(t *testing.T) {
	called := ""
	defaultHandler := func(context.Context, *provisioningv1.DPU, *util.ControllerContext) (provisioningv1.DPUStatus, error) {
		called = "default"
		return provisioningv1.DPUStatus{}, nil
	}
	cmxHandler := func(context.Context, *provisioningv1.DPU, *util.ControllerContext) (provisioningv1.DPUStatus, error) {
		called = "cmx"
		return provisioningv1.DPUStatus{}, nil
	}

	reconciler := &DPUReconciler{
		handlers: map[provisioningv1.DPUPhase]PhaseHandlerFunc{
			provisioningv1.DPUUpdateFirmware: defaultHandler,
		},
		cmxHandlers: map[provisioningv1.DPUPhase]PhaseHandlerFunc{
			provisioningv1.DPUUpdateFirmware: cmxHandler,
		},
	}

	cases := []struct {
		name    string
		dpuType provisioningv1.DPUType
		want    string
	}{
		{
			name:    "BlueField3 uses default handler",
			dpuType: provisioningv1.DPUTypeBlueField3,
			want:    "default",
		},
		{
			name:    "BlueField4 uses default handler",
			dpuType: provisioningv1.DPUTypeBlueField4,
			want:    "default",
		},
		{
			name:    "BlueField4CMX uses CMX handler",
			dpuType: provisioningv1.DPUTypeBlueField4CMX,
			want:    "cmx",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called = ""
			dpu := &provisioningv1.DPU{
				Status: provisioningv1.DPUStatus{
					DPUType: tc.dpuType,
					Phase:   provisioningv1.DPUUpdateFirmware,
				},
			}
			h := reconciler.phaseHandlerFor(context.Background(), dpu)
			if h == nil {
				t.Fatalf("expected non-nil handler for %s", tc.dpuType)
			}
			if _, err := h(context.Background(), dpu, nil); err != nil {
				t.Fatalf("handler returned unexpected error: %v", err)
			}
			if called != tc.want {
				t.Fatalf("called = %q, want %q", called, tc.want)
			}
		})
	}
}
