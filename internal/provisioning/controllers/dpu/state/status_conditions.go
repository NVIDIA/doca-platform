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

package state

import (
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// statusConditions lets pkg/conditions write to the status copy a phase handler works on, with
// the generation of the DPU the handler evaluates.
type statusConditions struct {
	status     *provisioningv1.DPUStatus
	generation int64
}

var _ conditions.GetSet = &statusConditions{}

// GetConditions returns the conditions of the status copy.
func (s *statusConditions) GetConditions() []metav1.Condition {
	return s.status.Conditions
}

// SetConditions replaces the conditions of the status copy.
func (s *statusConditions) SetConditions(conds []metav1.Condition) {
	s.status.Conditions = conds
}

// GetGeneration returns the generation of the DPU the handler evaluates.
func (s *statusConditions) GetGeneration() int64 {
	return s.generation
}
