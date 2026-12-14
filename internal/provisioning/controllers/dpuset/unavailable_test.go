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

package dpuset

import (
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// TestIsUnavailable checks which DPUs the rollout counts as unavailable.
func TestIsUnavailable(t *testing.T) {
	// dpuWithReady returns a DPU whose Ready condition has the given status.
	dpuWithReady := func(status metav1.ConditionStatus) *provisioningv1.DPU {
		return &provisioningv1.DPU{
			Status: provisioningv1.DPUStatus{
				Conditions: []metav1.Condition{
					{
						Type:   provisioningv1.DPUCondReady.String(),
						Status: status,
					},
				},
			},
		}
	}

	t.Run("a DPU without a Ready condition is unavailable", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(isUnavailable(&provisioningv1.DPU{})).To(BeTrue())
	})

	t.Run("a DPU with Ready False is unavailable", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(isUnavailable(dpuWithReady(metav1.ConditionFalse))).To(BeTrue())
	})

	t.Run("a DPU with Ready Unknown is unavailable", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(isUnavailable(dpuWithReady(metav1.ConditionUnknown))).To(BeTrue())
	})

	t.Run("a DPU with Ready True is available", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(isUnavailable(dpuWithReady(metav1.ConditionTrue))).To(BeFalse())
	})

	t.Run("a DPU with Ready True that is being deleted is unavailable", func(t *testing.T) {
		g := NewWithT(t)
		dpu := dpuWithReady(metav1.ConditionTrue)
		dpu.DeletionTimestamp = ptr.To(metav1.Now())
		g.Expect(isUnavailable(dpu)).To(BeTrue())
	})
}
