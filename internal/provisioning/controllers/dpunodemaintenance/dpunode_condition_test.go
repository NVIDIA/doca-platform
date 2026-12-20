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

package dpunodemaintenance

import (
	"context"
	"errors"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("DPUNodeMaintenanceReconciler DPUNode node effect condition", func() {
	const (
		namespace   = "test-namespace"
		dpuNodeName = "test-dpunode"
		generation  = int64(2)
	)

	// newCondition returns a condition as its writer stores it on the DPUNode.
	newCondition := func(conditionType provisioningv1.DPUNodeConditionType, status metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{
			Type:               conditionType.String(),
			Status:             status,
			Reason:             reason,
			LastTransitionTime: metav1.Now(),
		}
	}

	It("should patch its condition and keep what other writers store between its read and its patch", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())

		dpuNode := &provisioningv1.DPUNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:       dpuNodeName,
				Namespace:  namespace,
				Generation: generation,
			},
			Status: provisioningv1.DPUNodeStatus{
				Conditions: []metav1.Condition{
					newCondition(provisioningv1.DPUNodeConditionReady, metav1.ConditionTrue, "Success"),
				},
			},
		}
		// The DPUNode controller and the host agent write after the read of the DPUNode.
		concurrent := []metav1.Condition{
			newCondition(provisioningv1.DPUNodeConditionReady, metav1.ConditionFalse, "Pending"),
			newCondition(provisioningv1.DPUNodeConditionBridgeConfigured, metav1.ConditionTrue, "BridgeConfigured"),
		}
		firstGetDone := false
		funcs := interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if _, ok := obj.(*provisioningv1.DPUNode); !ok || firstGetDone {
					return nil
				}
				firstGetDone = true
				stored := &provisioningv1.DPUNode{}
				if err := c.Get(ctx, key, stored); err != nil {
					return err
				}
				orig := stored.DeepCopy()
				stored.Status.Conditions = concurrent
				return c.Status().Patch(ctx, stored, client.MergeFrom(orig))
			},
			SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				return errors.New("the DPUNode status must be patched, not updated")
			},
		}
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(dpuNode).
			WithStatusSubresource(&provisioningv1.DPUNode{}).
			WithInterceptorFuncs(funcs).
			Build()
		r := &DPUNodeMaintenanceReconciler{
			Client: c,
		}

		Expect(r.updateDPUNodeEffectInProgress(ctx, namespace, dpuNodeName, metav1.ConditionTrue, "NodeEffectInProgress", "node effect is in progress")).To(Succeed())

		stored := &provisioningv1.DPUNode{}
		Expect(c.Get(ctx, client.ObjectKeyFromObject(dpuNode), stored)).To(Succeed())

		By("storing its own condition with the generation of the DPUNode")
		nodeEffect := conditions.Get(stored, conditions.ConditionType(provisioningv1.DPUNodeConditionNodeEffectInProgress))
		Expect(nodeEffect).NotTo(BeNil())
		Expect(nodeEffect.Status).To(Equal(metav1.ConditionTrue))
		Expect(nodeEffect.Reason).To(Equal("NodeEffectInProgress"))
		Expect(nodeEffect.ObservedGeneration).To(Equal(generation))

		By("leaving the conditions of the DPUNode controller and of the host agent")
		for _, written := range concurrent {
			kept := conditions.Get(stored, conditions.ConditionType(written.Type))
			Expect(kept).NotTo(BeNil())
			Expect(kept.Status).To(Equal(written.Status))
			Expect(kept.Reason).To(Equal(written.Reason))
		}
	})

	It("should not patch the DPUNode when its condition is already stored", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())

		// The condition as the patcher stored it on an earlier reconcile.
		stored := newCondition(provisioningv1.DPUNodeConditionNodeEffectInProgress, metav1.ConditionTrue, "NodeEffectInProgress")
		stored.ObservedGeneration = generation
		dpuNode := &provisioningv1.DPUNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:       dpuNodeName,
				Namespace:  namespace,
				Generation: generation,
			},
			Status: provisioningv1.DPUNodeStatus{
				Conditions: []metav1.Condition{
					stored,
				},
			},
		}
		funcs := interceptor.Funcs{
			SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
				return errors.New("an unchanged condition must not be patched")
			},
			SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
				return errors.New("the DPUNode status must be patched, not updated")
			},
		}
		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(dpuNode).
			WithStatusSubresource(&provisioningv1.DPUNode{}).
			WithInterceptorFuncs(funcs).
			Build()
		r := &DPUNodeMaintenanceReconciler{
			Client: c,
		}

		Expect(r.updateDPUNodeEffectInProgress(ctx, namespace, dpuNodeName, metav1.ConditionTrue, "NodeEffectInProgress", "")).To(Succeed())
	})
})
