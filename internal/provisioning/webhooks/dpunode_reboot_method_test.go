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

package webhooks

import (
	"context"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// Both cases must be allowed: the rule guards a change of reboot method, so
// gating it on anything wider rejects ordinary updates for as long as a DPU is
// not ready, which is how the == bug took a DPUNode out of service mid-reboot.
// Only "unrelated spec change" is unique here; the envtest specs in
// dpunode_test.go already cover the equal-methods case, and this file keeps it
// because it isolates the pointer comparison from the rest of the Spec.
// The deny direction is covered end to end by "should reject nodeRebootMethod
// update when DPU is not Ready" and its siblings.
func TestValidateUpdateNodeRebootMethod(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := provisioningv1.AddToScheme(scheme); err != nil {
		t.Fatalf("failed to build scheme: %v", err)
	}

	notReadyDPU := &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dpu-1",
			Namespace: "default",
			Labels:    map[string]string{cutil.DPUDeviceNameLabel: "dpu-1"},
		},
		Status: provisioningv1.DPUStatus{Phase: provisioningv1.DPURebooting},
	}

	script := func() *provisioningv1.NodeRebootMethod {
		return &provisioningv1.NodeRebootMethod{Script: &provisioningv1.Script{Name: "reboot-script"}}
	}
	dpuNodeWith := func(method *provisioningv1.NodeRebootMethod) *provisioningv1.DPUNode {
		return &provisioningv1.DPUNode{
			ObjectMeta: metav1.ObjectMeta{Name: "node-1", Namespace: "default"},
			Spec: provisioningv1.DPUNodeSpec{
				NodeRebootMethod: method,
				DPUs:             []provisioningv1.DPURef{{Name: "dpu-1"}},
			},
		}
	}

	tests := []struct {
		name   string
		mutate func(*provisioningv1.DPUNode)
	}{
		{
			// Two separately decoded objects never share pointers, and every field
			// of NodeRebootMethod is one, so == compared addresses and reported a
			// change that did not happen.
			name: "equal methods from distinct pointers",
		},
		{
			// A comparison of the whole Spec would fire here, with the method
			// untouched.
			name: "unrelated spec change, method unchanged",
			mutate: func(dpuNode *provisioningv1.DPUNode) {
				dpuNode.Spec.NodeDMSAddress = &provisioningv1.DMSAddress{}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &DPUNode{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(notReadyDPU).Build()}
			updated := dpuNodeWith(script())
			if tt.mutate != nil {
				tt.mutate(updated)
			}
			errs := r.validateUpdateNodeRebootMethod(context.Background(), dpuNodeWith(script()), updated)
			if len(errs) != 0 {
				t.Fatalf("the reboot method did not change, want no errors, got %d: %v", len(errs), errs)
			}
		})
	}
}
