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

package discovery

import (
	"context"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestPreloadExistingDPUDevicesKnowsDiscoveredSerialNumbers checks that the serial number of a
// DPUDevice created without one is known once it is discovered, so the scan does not create a
// second DPUDevice for the same DPU.
func TestPreloadExistingDPUDevicesKnowsDiscoveredSerialNumbers(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&provisioningv1.DPUDevice{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "from-spec",
				Namespace: "ns",
			},
			Spec: provisioningv1.DPUDeviceSpec{
				SerialNumber: "MT0001",
			},
		},
		&provisioningv1.DPUDevice{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "discovered",
				Namespace: "ns",
			},
			Status: provisioningv1.DPUDeviceStatus{
				SerialNumber: ptr.To("MT0002"),
			},
		},
		&provisioningv1.DPUDevice{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "not-discovered-yet",
				Namespace: "ns",
			},
		},
	).Build()
	crawler := NewCrawlerService(c, "ns", 1, false, provisioningv1.BMCFactoryResetPolicyNever)

	_, serialNumbers, err := crawler.preloadExistingDPUDevices(context.Background())
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(serialNumbers).To(Equal(map[string]bool{
		"MT0001": true,
		"MT0002": true,
	}))
}
