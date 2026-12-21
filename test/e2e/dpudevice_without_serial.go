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

package e2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// RecreateDPUDeviceWithoutSerialNumber replaces one DPUDevice that DPUDiscovery created with one
// created by hand: the same name and BMC address, and no serial number. It waits until the
// controller records the serial number of the BMC, so that the rest of the suite provisions a
// DPU from a device that never had spec.serialNumber. The BMC is initialized a second time.
func RecreateDPUDeviceWithoutSerialNumber(ctx context.Context, c client.Client) {
	devices := &provisioningv1.DPUDeviceList{}
	Expect(c.List(ctx, devices, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
	// A CMX node keeps spec.serialNumber required.
	candidates := slices.DeleteFunc(devices.Items, func(device provisioningv1.DPUDevice) bool {
		return device.Labels[cutil.DPUDeviceHostlessLabel] == "true"
	})
	Expect(candidates).NotTo(BeEmpty(), "no DPUDevice without the hostless label to recreate without a serial number")
	slices.SortFunc(candidates, func(a, b provisioningv1.DPUDevice) int {
		return strings.Compare(a.Name, b.Name)
	})
	discovered := &candidates[0]
	serialNumber := discovered.Spec.SerialNumber
	Expect(serialNumber).NotTo(BeEmpty(), "DPUDiscovery created DPUDevice %s without a serial number", discovered.Name)
	key := client.ObjectKeyFromObject(discovered)
	replacement := &provisioningv1.DPUDevice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      discovered.Name,
			Namespace: discovered.Namespace,
		},
		Spec: provisioningv1.DPUDeviceSpec{
			BMCIP:                   discovered.Spec.BMCIP,
			BMCPort:                 discovered.Spec.BMCPort,
			BMCCredentialSecretName: discovered.Spec.BMCCredentialSecretName,
			BMCFactoryResetPolicy:   discovered.Spec.BMCFactoryResetPolicy,
		},
	}

	// The BMC is left alone until the first initialization finished, so that the second one
	// does not start in the middle of it.
	By(fmt.Sprintf("Waiting for DPUDevice %s to be Ready before recreating it", discovered.Name))
	Eventually(func(g Gomega) {
		current := &provisioningv1.DPUDevice{}
		g.Expect(c.Get(ctx, key, current)).To(Succeed())
		g.Expect(conditions.IsTrue(current, provisioningv1.ConditionDpuDeviceReady)).To(BeTrue(),
			"DPUDevice %s not Ready: %+v", current.Name, current.Status.Conditions)
	}).WithTimeout(bmcFactoryResetTimeout).WithPolling(time.Second).Should(Succeed())

	By(fmt.Sprintf("Recreating DPUDevice %s without a serial number", discovered.Name))
	Expect(c.Delete(ctx, discovered)).To(Succeed())
	Eventually(func(g Gomega) {
		err := c.Create(ctx, replacement.DeepCopy())
		if apierrors.IsAlreadyExists(err) {
			// The discovered device is still terminating, or DPUDiscovery created it again.
			_ = c.Delete(ctx, replacement.DeepCopy())
		}
		g.Expect(err).NotTo(HaveOccurred())
	}).WithTimeout(2 * time.Minute).WithPolling(time.Second).Should(Succeed())

	By(fmt.Sprintf("Waiting for DPUDevice %s to record serial number %s from its BMC", discovered.Name, serialNumber))
	Eventually(func(g Gomega) {
		current := &provisioningv1.DPUDevice{}
		g.Expect(c.Get(ctx, key, current)).To(Succeed())
		g.Expect(current.Spec.SerialNumber).To(BeEmpty(), "DPUDevice %s has a spec serial number", current.Name)
		g.Expect(conditions.IsTrue(current, provisioningv1.ConditionDpuDeviceDiscovered)).To(BeTrue(),
			"DPUDevice %s not Discovered: %+v", current.Name, current.Status.Conditions)
		g.Expect(current.Status.SerialNumber).To(HaveValue(Equal(serialNumber)))
	}).WithTimeout(bmcFactoryResetTimeout).WithPolling(time.Second).Should(Succeed())
}
