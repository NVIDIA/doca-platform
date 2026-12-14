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
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// FindDPUDeviceBySerialNumber returns the DPUDevice other than the one at exclude that has the
// serial number, either in its spec or discovered in its status, or nil when there is none.
func FindDPUDeviceBySerialNumber(devices []provisioningv1.DPUDevice, serialNumber string, exclude client.ObjectKey) *provisioningv1.DPUDevice {
	for i := range devices {
		if client.ObjectKeyFromObject(&devices[i]) != exclude && devices[i].ResolvedSerialNumber() == serialNumber {
			return &devices[i]
		}
	}
	return nil
}
