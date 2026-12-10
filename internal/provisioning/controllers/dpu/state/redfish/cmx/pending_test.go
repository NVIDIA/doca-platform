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
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("CMX Pending", func() {
	It("uses BlueFieldSoftware and no BFB for BlueField4CMX", func() {
		bfs := &provisioningv1.BlueFieldSoftware{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bfs-pending-cmx",
				Namespace: testNS.Name,
			},
		}
		bfs.Spec.OsIso = "https://example.com/os.iso"
		createObject(bfs)
		patch := client.MergeFrom(bfs.DeepCopy())
		bfs.Status.Phase = provisioningv1.BlueFieldSoftwareReady
		Expect(k8sClient.Status().Patch(ctx, bfs, patch)).To(Succeed())

		flavor := &provisioningv1.DPUFlavor{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "flavor-pending-cmx",
				Namespace: testNS.Name,
			},
		}
		createObject(flavor)

		device := &provisioningv1.DPUDevice{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "device-pending-cmx",
				Namespace: testNS.Name,
			},
			Spec: provisioningv1.DPUDeviceSpec{
				SerialNumber: "MT25066004C7",
			},
		}
		createObject(device)
		devPatch := client.MergeFrom(device.DeepCopy())
		device.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX
		Expect(k8sClient.Status().Patch(ctx, device, devPatch)).To(Succeed())

		dpu := &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dpu-pending-cmx",
				Namespace: testNS.Name,
			},
			Spec: provisioningv1.DPUSpec{
				BlueFieldSoftware: ptr.To(bfs.Name),
				DPUFlavor:         flavor.Name,
				DPUDeviceName:     device.Name,
			},
			Status: provisioningv1.DPUStatus{
				Phase:   provisioningv1.DPUPending,
				DPUType: provisioningv1.DPUTypeBlueField4CMX,
			},
		}

		status, err := PendingPhase(ctx, dpu, &dutil.ControllerContext{
			Client: k8sClient,
			Options: dutil.DPUOptions{
				DPUInstallInterface: string(provisioningv1.InstallViaRedFish),
			},
			DPUInProvisioningMap: dutil.NewDPUInProvisioningMap(1),
		})
		Expect(err).To(Succeed())
		Expect(status.Phase).To(Equal(provisioningv1.DPUNodeEffect))
		Expect(status.Conditions).Should(ContainElement(And(
			HaveField("Type", provisioningv1.DPUCondBlueFieldSoftwareReady.String()),
			HaveField("Status", metav1.ConditionTrue),
		)))
		Expect(status.BFBFile).To(BeEmpty())
	})
})
