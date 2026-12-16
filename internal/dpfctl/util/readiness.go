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
	"fmt"

	"github.com/nvidia/doca-platform/pkg/conditions"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The functions in this file read the readiness of a provisioning object that an earlier release
// may have written. Such an object can have no Ready condition, or one without a generation, until
// the controllers of this release reconcile it. The handling of both cases is kept for one release.

// IsReady reports whether obj is ready. It reads the Ready condition and requires it to be observed
// at the generation of the object. A Ready condition without a generation is trusted by its status.
// phaseReady, the readiness the phase of the object tells, is used when there is no Ready condition.
func IsReady(obj conditions.GetSet, phaseReady bool) bool {
	ready := conditions.Get(obj, conditions.TypeReady)
	switch {
	case ready == nil:
		return phaseReady
	case ready.ObservedGeneration == 0:
		return ready.Status == metav1.ConditionTrue
	default:
		return conditions.IsTrue(obj, conditions.TypeReady)
	}
}

// NotReadyReason says why IsReady reports that obj is not ready: the Ready condition it read, or the
// phase when there is no Ready condition.
func NotReadyReason(obj conditions.GetSet, phase string) string {
	ready := conditions.Get(obj, conditions.TypeReady)
	switch {
	case ready == nil:
		return fmt.Sprintf("phase: %s", phase)
	case ready.Status != metav1.ConditionTrue:
		return fmt.Sprintf("Ready: %s, reason: %s", ready.Status, ready.Reason)
	default:
		return fmt.Sprintf("Ready observed at generation %d, the object is at generation %d",
			ready.ObservedGeneration, obj.GetGeneration())
	}
}

// ReadyFromPhase returns the Ready condition to show for an object that has none. The phase of the
// object is its reason, and since is its transition time.
func ReadyFromPhase(phase string, phaseReady bool, since metav1.Time) metav1.Condition {
	status := metav1.ConditionFalse
	if phaseReady {
		status = metav1.ConditionTrue
	}
	return metav1.Condition{
		Type:               string(conditions.TypeReady),
		Status:             status,
		Reason:             phase,
		LastTransitionTime: since,
	}
}
