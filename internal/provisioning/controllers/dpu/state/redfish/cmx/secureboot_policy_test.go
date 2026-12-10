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
	"context"
	"testing"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	redfishmock "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/mock"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// TestCMXSecureBootResetPolicy verifies that CMX stages a single ARM restart for both enabling
// and disabling Secure Boot.
func TestCMXSecureBootResetPolicy(t *testing.T) {
	for _, desired := range []bool{false, true} {
		name := "CMX/disable"
		if desired {
			name = "CMX/enable"
		}
		t.Run(name, func(t *testing.T) {
			server := redfishmock.NewRedfishMockServer("BF-26.10", "password")
			server.SetDpuVersion(redfishmock.CMX)
			server.SetSecureBootEnable(!desired)
			server.SetSecureBootCurrentBoot(!desired)
			server.Start()
			t.Cleanup(server.Stop)

			tlsClient, err := server.GetClient()
			if err != nil {
				t.Fatalf("GetClient: %v", err)
			}
			dpu := &provisioningv1.DPU{
				Spec: provisioningv1.DPUSpec{
					SecureBoot: ptr.To(desired),
				},
			}
			state := &dpu.Status

			done, err := detectAndStageSecureBoot(context.Background(), dpu, state, tlsClient)
			if err != nil || !done {
				t.Fatalf("stage: done=%v err=%v", done, err)
			}
			tracker, err := dutil.LoadArmRestartTracker(dpu)
			if err != nil || tracker == nil {
				t.Fatalf("tracker=%+v err=%v", tracker, err)
			}
			if tracker.MaxAttempts != 1 {
				t.Fatalf("MaxAttempts = %d, want 1", tracker.MaxAttempts)
			}
		})
	}
}

// TestCMXSecureBootVerificationPolicy verifies that CMX uses the 12-minute BF4 verification
// window after ARM restart before marking Secure Boot verification terminal.
func TestCMXSecureBootVerificationPolicy(t *testing.T) {
	cases := []struct {
		name         string
		age          time.Duration
		wantTerminal bool
	}{
		{
			name: "CMX waits past four minutes",
			age:  7 * time.Minute,
		},
		{
			name:         "CMX expires after twelve minutes",
			age:          12*time.Minute + time.Second,
			wantTerminal: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := redfishmock.NewRedfishMockServer("BF-26.10", "password")
			server.SetDpuVersion(redfishmock.CMX)
			server.SetSecureBootEnable(false)
			server.SetSecureBootCurrentBoot(false)
			server.Start()
			t.Cleanup(server.Stop)

			tlsClient, err := server.GetClient()
			if err != nil {
				t.Fatalf("GetClient: %v", err)
			}
			dpu := &provisioningv1.DPU{
				Spec: provisioningv1.DPUSpec{
					SecureBoot: ptr.To(true),
				},
			}
			state := &provisioningv1.DPUStatus{
				Phase: provisioningv1.DPUInitializeInterface,
				Conditions: []metav1.Condition{
					{
						Type:               provisioningv1.DPUCondArmForceRestarted.String(),
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(time.Now().Add(-tc.age)),
					},
				},
			}

			_, err = verifySecureBootAfterRestarts(context.Background(), dpu, state, tlsClient, &dutil.ArmRestartTracker{}, 0)
			if tc.wantTerminal {
				if state.Phase != provisioningv1.DPUError {
					t.Fatalf("phase = %q, want %q (err=%v)", state.Phase, provisioningv1.DPUError, err)
				}
			} else {
				if state.Phase == provisioningv1.DPUError {
					t.Fatalf("expected non-terminal wait, got DPUError (err=%v)", err)
				}
			}
		})
	}
}
