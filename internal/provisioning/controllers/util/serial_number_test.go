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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("FindDPUDeviceBySerialNumber", func() {
	devices := []provisioningv1.DPUDevice{
		{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns",
				Name:      "spec",
			},
			Spec: provisioningv1.DPUDeviceSpec{
				SerialNumber: "A",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns",
				Name:      "discovered",
			},
			Status: provisioningv1.DPUDeviceStatus{
				SerialNumber: ptr.To("B"),
			},
		},
	}

	It("finds a device by its spec or its discovered serial number", func() {
		Expect(FindDPUDeviceBySerialNumber(devices, "A", client.ObjectKey{}).Name).To(Equal("spec"))
		Expect(FindDPUDeviceBySerialNumber(devices, "B", client.ObjectKey{}).Name).To(Equal("discovered"))
	})

	It("skips the excluded device and finds nothing for an unknown serial number", func() {
		excluded := client.ObjectKey{
			Namespace: "ns",
			Name:      "spec",
		}
		Expect(FindDPUDeviceBySerialNumber(devices, "A", excluded)).To(BeNil())
		Expect(FindDPUDeviceBySerialNumber(devices, "C", client.ObjectKey{})).To(BeNil())
	})
})
