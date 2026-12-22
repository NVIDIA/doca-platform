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
	"context"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// StampIPFamilyPolicy keeps status.ipFamilyPolicy in next, and sets it for a DPU that doesn't
// have one yet from the families its DPU cluster reports. New DPUs get it in Initializing; this
// covers DPUs created before the field existed. It sets nothing while the DPU has no cluster,
// is being deleted, or its cluster hasn't reported supported families.
func StampIPFamilyPolicy(ctx context.Context, c client.Reader, dpu *provisioningv1.DPU, next *provisioningv1.DPUStatus) error {
	// The field can't be cleared once set, so a phase handler that returns a fresh status must
	// not drop it.
	if next.IPFamilyPolicy == "" {
		next.IPFamilyPolicy = dpu.Status.IPFamilyPolicy
	}
	if next.IPFamilyPolicy != "" || dpu.Spec.Cluster.Name == "" || !dpu.DeletionTimestamp.IsZero() {
		return nil
	}
	cluster := &provisioningv1.DPUCluster{}
	key := types.NamespacedName{Namespace: dpu.Spec.Cluster.Namespace, Name: dpu.Spec.Cluster.Name}
	if err := c.Get(ctx, key, cluster); err != nil {
		return client.IgnoreNotFound(err)
	}
	if policy, ok := provisioningv1.IPFamilyPolicyFor(cluster.Status.IPFamilies); ok {
		next.IPFamilyPolicy = policy
	}
	return nil
}
