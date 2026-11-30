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

package redfish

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

// TestSecureBootResetPolicy counts real reset requests for each family and direction.
func TestSecureBootResetPolicy(t *testing.T) {
	for _, family := range []redfishmock.DpuVersion{redfishmock.BF3, redfishmock.BF4} {
		for _, desired := range []bool{false, true} {
			name := "BF3"
			if family == redfishmock.BF4 {
				name = "BF4"
			}
			if desired {
				name += "/enable"
			} else {
				name += "/disable"
			}
			t.Run(name, func(t *testing.T) {
				server := redfishmock.NewRedfishMockServer("BF-26.10", "password")
				server.SetDpuVersion(family)
				server.SetSecureBootEnable(!desired)
				server.SetSecureBootCurrentBoot(!desired)
				server.Start()
				t.Cleanup(server.Stop)
				client, err := server.GetClient()
				if err != nil {
					t.Fatal(err)
				}
				dpu := &provisioningv1.DPU{Spec: provisioningv1.DPUSpec{SecureBoot: ptr.To(desired)}}
				state := &dpu.Status
				done, err := detectAndStageSecureBoot(context.Background(), dpu, state, client)
				if err != nil || !done {
					t.Fatalf("stage: done=%v err=%v", done, err)
				}
				tracker, err := dutil.LoadArmRestartTracker(dpu)
				if err != nil || tracker == nil {
					t.Fatalf("tracker=%+v err=%v", tracker, err)
				}
				want := 2
				if family == redfishmock.BF4 {
					want = 1
				}
				if tracker.MaxAttempts != want {
					t.Fatalf("reset count=%d want=%d", tracker.MaxAttempts, want)
				}
				for attempt := 0; attempt < want; attempt++ {
					if attempt > 0 {
						tracker.LastRestartTime = time.Now().Add(-MinRestartInterval - time.Second)
					}
					_, err = executeRestartStateMachine(context.Background(), dpu, state, tracker, client)
					if err != nil || tracker.Attempt != attempt+1 {
						t.Fatalf("reset: tracker=%+v err=%v", tracker, err)
					}
				}
				if got := server.GetArmResetRequests(); got != want {
					t.Fatalf("actual reset requests=%d want=%d", got, want)
				}
				acceptedAt := tracker.LastRestartTime
				_, err = executeRestartStateMachine(context.Background(), dpu, state, tracker, client)
				if err != nil || state.Phase != provisioningv1.DPUInitializeInterface || tracker.Attempt != want || tracker.LastRestartTime != acceptedAt {
					t.Fatalf("completed resets replayed: tracker=%+v state=%+v err=%v", tracker, state, err)
				}
				if got := server.GetArmResetRequests(); got != want {
					t.Fatalf("completed reconcile sent another reset: requests=%d want=%d", got, want)
				}
			})
		}
	}
}

// TestSecureBootVerificationPolicy checks defaults, overrides, recovery anchors, and successful verification.
func TestSecureBootVerificationPolicy(t *testing.T) {
	for _, tt := range []struct {
		name             string
		family           redfishmock.DpuVersion
		age              time.Duration
		override         time.Duration
		trackerAge       time.Duration
		missingCondition bool
		desired          bool
		matching         bool
		wantTerminal     bool
	}{
		{
			name:   "BF3 waits before four minutes",
			family: redfishmock.BF3,
			age:    3 * time.Minute,
		},
		{
			name:         "BF3 retains four-minute limit",
			family:       redfishmock.BF3,
			age:          5 * time.Minute,
			wantTerminal: true,
		},
		{
			name:   "BF4 waits past four minutes",
			family: redfishmock.BF4,
			age:    7 * time.Minute,
		},
		{
			name:   "BF4 waits before twelve minutes",
			family: redfishmock.BF4,
			age:    12*time.Minute - time.Second,
		},
		{
			name:         "BF4 expires after twelve minutes",
			family:       redfishmock.BF4,
			age:          12*time.Minute + time.Second,
			wantTerminal: true,
		},
		{
			name:     "override extends BF3 window",
			family:   redfishmock.BF3,
			age:      15*time.Minute - 30*time.Second,
			override: 15 * time.Minute,
		},
		{
			name:         "override expires for BF3",
			family:       redfishmock.BF3,
			age:          15*time.Minute + time.Second,
			override:     15 * time.Minute,
			wantTerminal: true,
		},
		{
			name:     "override extends BF4 window",
			family:   redfishmock.BF4,
			age:      15*time.Minute - 30*time.Second,
			override: 15 * time.Minute,
		},
		{
			name:         "override can shorten BF4 window",
			family:       redfishmock.BF4,
			age:          8*time.Minute + time.Second,
			override:     8 * time.Minute,
			wantTerminal: true,
		},
		{
			name:       "recovery keeps persisted condition anchor",
			family:     redfishmock.BF4,
			age:        3 * time.Minute,
			override:   5 * time.Minute,
			trackerAge: 30 * time.Minute,
		},
		{
			name:             "missing condition ignores override and keeps stale tracker fallback",
			family:           redfishmock.BF3,
			age:              15 * time.Minute,
			override:         5 * time.Minute,
			missingCondition: true,
		},
		{
			name:             "missing condition expires stale tracker fallback",
			family:           redfishmock.BF4,
			age:              21 * time.Minute,
			override:         30 * time.Minute,
			missingCondition: true,
			wantTerminal:     true,
		},
		{
			name:     "BF4 enable clears tracker on matching state",
			family:   redfishmock.BF4,
			override: 15 * time.Minute,
			desired:  true,
			matching: true,
		},
		{
			name:     "BF4 disable clears tracker on matching state",
			family:   redfishmock.BF4,
			override: 15 * time.Minute,
			matching: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := redfishmock.NewRedfishMockServer("BF-26.10", "password")
			server.SetDpuVersion(tt.family)
			server.SetSecureBootCurrentBoot(!tt.desired)
			server.SetSecureBootEnable(tt.desired)
			if tt.matching {
				server.SetSecureBootCurrentBoot(tt.desired)
			}
			server.Start()
			t.Cleanup(server.Stop)
			client, err := server.GetClient()
			if err != nil {
				t.Fatal(err)
			}
			dpu := &provisioningv1.DPU{Spec: provisioningv1.DPUSpec{SecureBoot: ptr.To(tt.desired)}}
			dpu.Status.Phase = provisioningv1.DPUInitializeInterface
			dpu.Status.Conditions = []metav1.Condition{{
				Type:               provisioningv1.DPUCondArmForceRestarted.String(),
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.NewTime(time.Now().Add(-tt.age)),
			}}
			if tt.missingCondition {
				dpu.Status.Conditions = nil
			}
			trackerAge := tt.age
			if tt.trackerAge != 0 {
				trackerAge = tt.trackerAge
			}
			tracker := &dutil.ArmRestartTracker{
				Attempt:         1,
				MaxAttempts:     1,
				LastRestartTime: time.Now().Add(-trackerAge),
			}
			if err := dutil.SaveArmRestartTracker(dpu, tracker); err != nil {
				t.Fatal(err)
			}
			original := dpu.Annotations[provisioningv1.AnnotationArmRestartTracker]
			done, err := reconcileSecureBoot(context.Background(), dpu, &dpu.Status, client, tt.override)
			wantPhase := provisioningv1.DPUInitializeInterface
			if tt.wantTerminal {
				wantPhase = provisioningv1.DPUError
			}
			if err != nil || done == tt.matching || dpu.Status.Phase != wantPhase {
				t.Fatalf("done=%v phase=%s err=%v wantTerminal=%v", done, dpu.Status.Phase, err, tt.wantTerminal)
			}
			if tt.matching {
				if _, exists := dpu.Annotations[provisioningv1.AnnotationArmRestartTracker]; exists || dpu.Status.SecureBoot == nil || dpu.Status.SecureBoot.Enabled == nil || *dpu.Status.SecureBoot.Enabled != tt.desired {
					t.Fatal("matching state did not clear tracker and record Secure Boot status")
				}
			} else if dpu.Annotations[provisioningv1.AnnotationArmRestartTracker] != original {
				t.Fatal("verification changed the restart tracker")
			}
			if server.GetArmResetRequests() != 0 {
				t.Fatal("verification changed the reset sequence")
			}
		})
	}
}
