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

package util

import (
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestIsReady checks the Ready condition of this release and the two forms an earlier release leaves.
func TestIsReady(t *testing.T) {
	const generation = int64(3)

	// newReady returns a Ready condition observed at the given generation.
	newReady := func(status metav1.ConditionStatus, observedGeneration int64) []metav1.Condition {
		return []metav1.Condition{{
			Type:               string(conditions.TypeReady),
			Status:             status,
			ObservedGeneration: observedGeneration,
		}}
	}

	tests := []struct {
		name       string
		conditions []metav1.Condition
		phaseReady bool
		want       bool
	}{
		{
			name:       "no Ready condition and the phase is Ready",
			phaseReady: true,
			want:       true,
		},
		{
			name:       "no Ready condition and the phase is not Ready",
			phaseReady: false,
			want:       false,
		},
		{
			name:       "Ready True without a generation",
			conditions: newReady(metav1.ConditionTrue, 0),
			phaseReady: false,
			want:       true,
		},
		{
			name:       "Ready False without a generation, the phase is not used",
			conditions: newReady(metav1.ConditionFalse, 0),
			phaseReady: true,
			want:       false,
		},
		{
			name:       "Ready True at the generation of the object",
			conditions: newReady(metav1.ConditionTrue, generation),
			phaseReady: false,
			want:       true,
		},
		{
			name:       "Ready True at an earlier generation",
			conditions: newReady(metav1.ConditionTrue, generation-1),
			phaseReady: true,
			want:       false,
		},
		{
			name:       "Ready False at the generation of the object, the phase is not used",
			conditions: newReady(metav1.ConditionFalse, generation),
			phaseReady: true,
			want:       false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			dpuCluster := &provisioningv1.DPUCluster{
				ObjectMeta: metav1.ObjectMeta{
					Generation: generation,
				},
				Status: provisioningv1.DPUClusterStatus{
					Conditions: tt.conditions,
				},
			}
			g.Expect(IsReady(dpuCluster, tt.phaseReady)).To(Equal(tt.want))
		})
	}
}

// TestNotReadyReason checks that the reason names what IsReady read.
func TestNotReadyReason(t *testing.T) {
	g := NewWithT(t)
	dpuCluster := &provisioningv1.DPUCluster{
		ObjectMeta: metav1.ObjectMeta{
			Generation: 3,
		},
	}
	g.Expect(NotReadyReason(dpuCluster, "Creating")).To(Equal("phase: Creating"))

	dpuCluster.Status.Conditions = []metav1.Condition{{
		Type:               string(conditions.TypeReady),
		Status:             metav1.ConditionFalse,
		Reason:             "HealthCheckFailed",
		ObservedGeneration: 3,
	}}
	g.Expect(NotReadyReason(dpuCluster, "Ready")).To(Equal("Ready: False, reason: HealthCheckFailed"))

	dpuCluster.Status.Conditions[0].Status = metav1.ConditionTrue
	dpuCluster.Status.Conditions[0].ObservedGeneration = 2
	g.Expect(NotReadyReason(dpuCluster, "Ready")).To(Equal("Ready observed at generation 2, the object is at generation 3"))
}

// TestReadyFromPhase checks the Ready condition that stands in for a missing one.
func TestReadyFromPhase(t *testing.T) {
	g := NewWithT(t)
	since := metav1.Now()

	ready := ReadyFromPhase("Ready", true, since)
	g.Expect(ready.Type).To(Equal(string(conditions.TypeReady)))
	g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(ready.Reason).To(Equal("Ready"))
	g.Expect(ready.LastTransitionTime).To(Equal(since))

	notReady := ReadyFromPhase("OS Installing", false, since)
	g.Expect(notReady.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(notReady.Reason).To(Equal("OS Installing"))
}
