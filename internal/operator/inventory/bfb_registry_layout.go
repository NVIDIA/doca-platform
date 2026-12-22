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

package inventory

import (
	"slices"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"

	corev1 "k8s.io/api/core/v1"
)

// BFBRegistryLayout is where the replicas of the bfb-registry DaemonSet keep
// the files.
type BFBRegistryLayout string

const (
	// BFBRegistryLayoutNodeLocal is the layout where every registry Pod keeps
	// its own copy of the files in a hostPath on its node. It is used without
	// a ReadWriteMany BFB PVC. This is the zero value.
	BFBRegistryLayoutNodeLocal BFBRegistryLayout = ""
	// BFBRegistryLayoutSharedVolume is the layout where every registry Pod mounts
	// the ReadWriteMany BFB PVC read-only.
	BFBRegistryLayoutSharedVolume BFBRegistryLayout = "shared-volume"
)

// pvcHasReadWriteMany reports whether spec.accessModes contains ReadWriteMany.
// Phase (Bound / Pending) is not part of the decision.
func pvcHasReadWriteMany(pvc *corev1.PersistentVolumeClaim) bool {
	return slices.Contains(pvc.Spec.AccessModes, corev1.ReadWriteMany)
}

// ClassifyBFBRegistryLayout selects the layout from the named BFB PVC. Only a
// live claim with ReadWriteMany selects the shared-volume layout; pvc is nil
// when no PVC is configured or the configured one does not exist. Any other
// case selects the node-local layout. volumeClaim is the PVC name the registry
// mounts, and is empty unless the layout is shared-volume.
func ClassifyBFBRegistryLayout(pvcName *string, pvc *corev1.PersistentVolumeClaim) (layout BFBRegistryLayout, volumeClaim string) {
	if pvcName != nil && *pvcName != "" && pvc != nil && pvcHasReadWriteMany(pvc) {
		return BFBRegistryLayoutSharedVolume, *pvcName
	}
	return BFBRegistryLayoutNodeLocal, ""
}

// BFBRegistryDisabled reports whether the bfb-registry is disabled. No registry Pod runs then:
// the Operator does not emit the DaemonSet, and the provisioning controller does not create a
// registry Pod either.
func BFBRegistryDisabled(vars Variables) bool {
	if vars.DisableSystemComponents[operatorv1.BFBRegistryName] {
		return true
	}
	ii := vars.DPFProvisioningController.InstallInterface
	if ii != nil && ii.InstallViaRedfish != nil && ii.InstallViaRedfish.BFBRegistry != nil {
		return ii.InstallViaRedfish.BFBRegistry.Disabled()
	}
	return false
}

// BFBRegistryNodeLocal reports whether the Operator runs the registry DaemonSet
// in the node-local layout. The provisioning controller then gets
// --bfb-registry-node-local=true.
func BFBRegistryNodeLocal(vars Variables) bool {
	return vars.DPFProvisioningController.BFBRegistryLayout == BFBRegistryLayoutNodeLocal && !BFBRegistryDisabled(vars)
}
