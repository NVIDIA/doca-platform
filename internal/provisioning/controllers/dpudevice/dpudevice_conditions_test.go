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

package dpudevice

import (
	"context"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rfclient "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("DPUDevice conditions", func() {
	const (
		namespace  = "dpf-operator-system"
		deviceName = "device-1"
		generation = int64(2)
	)

	var (
		ctx           context.Context
		statusPatches int
	)

	BeforeEach(func() {
		ctx = context.Background()
		statusPatches = 0
	})

	// newTrueCondition returns a True condition as the controller stores it on the DPUDevice.
	newTrueCondition := func(conditionType conditions.ConditionType) metav1.Condition {
		return metav1.Condition{
			Type:               string(conditionType),
			Status:             metav1.ConditionTrue,
			Reason:             string(conditions.ReasonSuccess),
			ObservedGeneration: generation,
			LastTransitionTime: metav1.Now(),
		}
	}

	// newDevice returns a DPUDevice that no DPUNode is attached to, with the given conditions.
	newDevice := func(stored ...metav1.Condition) *provisioningv1.DPUDevice {
		return &provisioningv1.DPUDevice{
			ObjectMeta: metav1.ObjectMeta{
				Name:       deviceName,
				Namespace:  namespace,
				Generation: generation,
			},
			Spec: provisioningv1.DPUDeviceSpec{
				SerialNumber: "MT2616606M28",
			},
			Status: provisioningv1.DPUDeviceStatus{
				Conditions: stored,
			},
		}
	}

	// newReconciler returns a reconciler on a fake API server that holds the device and counts the
	// status patches it receives.
	newReconciler := func(device *provisioningv1.DPUDevice) (*DPUDeviceReconciler, client.Client) {
		scheme := runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
		Expect(operatorv1.AddToScheme(scheme)).To(Succeed())
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		funcs := interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				statusPatches++
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(device).
			WithStatusSubresource(&provisioningv1.DPUDevice{}).
			WithInterceptorFuncs(funcs).
			Build()
		r := &DPUDeviceReconciler{
			Client:         c,
			RedfishClients: rfclient.NewProvider(c),
		}
		return r, c
	}

	// reconcile runs one reconcile of the device and returns the stored DPUDevice.
	reconcile := func(r *DPUDeviceReconciler, c client.Client) *provisioningv1.DPUDevice {
		key := client.ObjectKey{
			Namespace: namespace,
			Name:      deviceName,
		}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		stored := &provisioningv1.DPUDevice{}
		Expect(c.Get(ctx, key, stored)).To(Succeed())
		return stored
	}

	It("should seed Ready on a DPUDevice before any step has evaluated it", func() {
		r, c := newReconciler(newDevice())

		stored := reconcile(r, c)

		ready := conditions.Get(stored, provisioningv1.ConditionDpuDeviceReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionUnknown))
		Expect(ready.Reason).To(Equal(string(conditions.ReasonPending)))
		Expect(ready.ObservedGeneration).To(Equal(generation))
	})

	It("should keep a stored Ready and remove the Error condition of an earlier release", func() {
		r, c := newReconciler(newDevice(
			newTrueCondition(provisioningv1.ConditionDpuDeviceReady),
			newTrueCondition(legacyErrorCondition),
		))

		stored := reconcile(r, c)

		Expect(conditions.Get(stored, legacyErrorCondition)).To(BeNil())
		Expect(conditions.IsTrue(stored, provisioningv1.ConditionDpuDeviceReady)).To(BeTrue())
	})

	It("should report AwaitingDeletion once while a deleting DPUDevice waits for its DPU", func() {
		device := newDevice(
			newTrueCondition(provisioningv1.ConditionDpuDeviceReady),
			newTrueCondition(provisioningv1.ConditionDpuDeviceNodeAttached),
		)
		// The DPU holds its protection finalizer, so the SPIFFE cleanup and the deletion wait.
		device.Finalizers = []string{
			provisioningv1.DPUDeviceFinalizer,
			provisioningv1.SPIFFEDeregistrationFinalizer,
		}
		r, c := newReconciler(device)
		Expect(c.Delete(ctx, device)).To(Succeed())

		stored := reconcile(r, c)

		By("reporting the deletion on Ready and leaving the other conditions")
		ready := conditions.Get(stored, provisioningv1.ConditionDpuDeviceReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(string(conditions.ReasonAwaitingDeletion)))
		Expect(ready.ObservedGeneration).To(Equal(stored.Generation))
		Expect(conditions.IsTrue(stored, provisioningv1.ConditionDpuDeviceNodeAttached)).To(BeTrue())
		Expect(stored.Finalizers).To(ContainElement(provisioningv1.DPUDeviceFinalizer))
		Expect(statusPatches).To(BeNumerically(">", 0))

		By("not patching the status again on the next reconcile")
		reported := statusPatches
		reconcile(r, c)
		Expect(statusPatches).To(Equal(reported))
	})
})
