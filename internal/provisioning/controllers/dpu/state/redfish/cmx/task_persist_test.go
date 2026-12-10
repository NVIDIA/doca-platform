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

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// newTaskScheme returns a scheme with the provisioning types registered.
func newTaskScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := provisioningv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

// newTaskDPU returns a DPU in UpdateFirmware with the given task id.
func newTaskDPU(name string, taskID *string) *provisioningv1.DPU {
	return &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
		Status: provisioningv1.DPUStatus{
			Phase:         provisioningv1.DPUUpdateFirmware,
			RedfishTaskID: taskID,
		},
	}
}

// TestRecordTaskSubmittedKeepsRebootOwedOnAPI verifies a stale cached DPU with no owed reboot does not
// replace an ACPowerCycle already saved on the API copy with the weaker HostReset, on the API or in state.
func TestRecordTaskSubmittedKeepsRebootOwedOnAPI(t *testing.T) {
	step := provisioningv1.DPUCondFwBundleSubmitted
	stored := newTaskDPU("dpu-reboot-owed", nil)
	stored.Status.PendingFirmwareRebootType = provisioningv1.FirmwareRebootTypeACPowerCycle
	c := fake.NewClientBuilder().WithScheme(newTaskScheme(t)).WithStatusSubresource(stored).WithObjects(stored.DeepCopy()).Build()
	ctrlCtx := &dutil.ControllerContext{Client: c, APIReader: c}

	dpu := newTaskDPU(stored.Name, nil)
	state := dpu.Status.DeepCopy()
	raise := func(s *provisioningv1.DPUStatus) {
		if s.PendingFirmwareRebootType != provisioningv1.FirmwareRebootTypeACPowerCycle {
			s.PendingFirmwareRebootType = provisioningv1.FirmwareRebootTypeHostReset
		}
	}

	if err := recordTaskSubmittedWith(context.Background(), ctrlCtx, dpu, state, inFlightCondition(step, "fw-1"), "fw-1", raise); err != nil {
		t.Fatal(err)
	}
	got := &provisioningv1.DPU{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(dpu), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.PendingFirmwareRebootType != provisioningv1.FirmwareRebootTypeACPowerCycle {
		t.Fatalf("API reboot = %q, want ACPowerCycle kept", got.Status.PendingFirmwareRebootType)
	}
	if state.PendingFirmwareRebootType != provisioningv1.FirmwareRebootTypeACPowerCycle {
		t.Fatalf("state reboot = %q, want ACPowerCycle returned for the deferred patch", state.PendingFirmwareRebootType)
	}
}
