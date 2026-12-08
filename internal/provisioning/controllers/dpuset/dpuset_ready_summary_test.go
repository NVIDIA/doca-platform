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

package dpuset

import (
	"context"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("DPUSetReconciler Ready summary on a failed reconcile", func() {
	// trueAtGeneration1 returns a True condition observed at generation 1.
	trueAtGeneration1 := func(conditionType conditions.ConditionType) metav1.Condition {
		return metav1.Condition{
			Type:               string(conditionType),
			Status:             metav1.ConditionTrue,
			Reason:             string(conditions.ReasonSuccess),
			ObservedGeneration: 1,
			LastTransitionTime: metav1.Now(),
		}
	}

	// reconcileWithFailedList reconciles, as many times as attempts, a DPUSet that was Ready at
	// generation 1 and whose reconcile fails before the DPUs are evaluated. It returns the DPUSet
	// as it was patched and the number of status patches the last attempt sent.
	reconcileWithFailedList := func(generation int64, attempts int) (*provisioningv1.DPUSet, int) {
		dpuSet := &provisioningv1.DPUSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test-dpuset",
				Namespace:  testNamespace,
				Generation: generation,
				Finalizers: []string{provisioningv1.DPUSetFinalizer},
			},
			Status: provisioningv1.DPUSetStatus{
				Conditions: []metav1.Condition{
					trueAtGeneration1(conditions.TypeReady),
					trueAtGeneration1(provisioningv1.ConditionDPUSetReconciled),
					trueAtGeneration1(provisioningv1.ConditionDPUsReady),
				},
			},
		}
		statusPatches := 0
		funcs := interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*provisioningv1.DPUClusterList); ok {
					return apierrors.NewServiceUnavailable("boom")
				}
				return c.List(ctx, list, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				statusPatches++
				return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
			},
		}
		ctx := context.Background()
		scheme := tmplScheme()
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(dpuSet).
			WithStatusSubresource(dpuSet).
			WithInterceptorFuncs(funcs).
			Build()
		r := &DPUSetReconciler{
			Client: c,
			Scheme: scheme,
		}

		for attempt := range attempts {
			if attempt > 0 {
				// Transition times are stored in seconds. Move them back, so a condition that is
				// rewritten in the same second as the previous attempt still shows as a change.
				stored := &provisioningv1.DPUSet{}
				Expect(c.Get(ctx, client.ObjectKeyFromObject(dpuSet), stored)).To(Succeed())
				orig := stored.DeepCopy()
				for i := range stored.Status.Conditions {
					stored.Status.Conditions[i].LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour))
				}
				Expect(c.Status().Patch(ctx, stored, client.MergeFrom(orig))).To(Succeed())
			}
			statusPatches = 0
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dpuSet)})
			Expect(err).To(HaveOccurred())
		}

		patched := &provisioningv1.DPUSet{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(dpuSet), patched)).To(Succeed())
		Expect(patched.Generation).To(Equal(generation))
		return patched, statusPatches
	}

	// expectNotReadyWithError checks that the failed reconcile is reported on DPUSetReconciled
	// and that Ready follows it.
	expectNotReadyWithError := func(dpuSet *provisioningv1.DPUSet) {
		reconciled := conditions.Get(dpuSet, provisioningv1.ConditionDPUSetReconciled)
		Expect(reconciled).NotTo(BeNil())
		Expect(reconciled.Status).To(Equal(metav1.ConditionFalse))
		Expect(reconciled.Reason).To(Equal(string(conditions.ReasonError)))
		Expect(reconciled.Message).To(ContainSubstring("boom"))
		Expect(reconciled.ObservedGeneration).To(Equal(dpuSet.Generation))

		ready := conditions.Get(dpuSet, conditions.TypeReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Message).To(ContainSubstring(string(provisioningv1.ConditionDPUSetReconciled)))
	}

	It("reports the error and Ready False when the reconcile fails on an unchanged spec", func() {
		dpuSet, _ := reconcileWithFailedList(1, 1)

		expectNotReadyWithError(dpuSet)
	})

	It("reports the error and Ready False when the reconcile fails on a new generation", func() {
		dpuSet, _ := reconcileWithFailedList(2, 1)

		expectNotReadyWithError(dpuSet)
		By("leaving DPUsReady as the verdict on the previous generation")
		dpusReady := conditions.Get(dpuSet, provisioningv1.ConditionDPUsReady)
		Expect(dpusReady).NotTo(BeNil())
		Expect(dpusReady.Status).To(Equal(metav1.ConditionTrue))
		Expect(dpusReady.ObservedGeneration).To(Equal(int64(1)))
	})

	It("does not patch the status again when the reconcile fails with the same error", func() {
		dpuSet, statusPatches := reconcileWithFailedList(1, 2)

		expectNotReadyWithError(dpuSet)
		Expect(statusPatches).To(BeZero())
	})
})
