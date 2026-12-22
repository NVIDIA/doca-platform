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
	"fmt"
	"testing"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/internal/utils/tracing"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestDPUNodeMaintenanceController(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "DPUNodeMaintenance Controller Suite")
}

var _ = Describe("DPUNodeMaintenanceReconciler", func() {
	const (
		namespace   = "dpf-operator-system"
		dpuNodeName = "dpu-node-mt2403xz04tt"
		objName     = "dpu-node-mt2403xz04tt-noeffect"
		requestor   = "dpu-node-mt2403xz04tt-mt2403xz04tt"
	)

	var (
		ctx context.Context
	)

	BeforeEach(func() {
		ctx = context.Background()
	})

	orphanedNoEffectDPUNodeMaintenance := func() *provisioningv1.DPUNodeMaintenance {
		now := metav1.Now()
		return &provisioningv1.DPUNodeMaintenance{
			ObjectMeta: metav1.ObjectMeta{
				Name:              objName,
				Namespace:         namespace,
				DeletionTimestamp: &now,
				Finalizers:        []string{provisioningv1.DPUNodeMaintenanceFinalizer},
				Generation:        2,
			},
			Spec: provisioningv1.DPUNodeMaintenanceSpec{
				DPUNodeName: dpuNodeName,
				NodeEffect: &provisioningv1.NodeEffect{
					Action: provisioningv1.Action{
						NoEffect: ptr.To(true),
					},
				},
				Requestor: []string{requestor},
			},
			Status: provisioningv1.DPUNodeMaintenanceStatus{
				Conditions: []metav1.Condition{
					{
						Type:               string(provisioningv1.ConditionNodeEffectApplied),
						Status:             metav1.ConditionTrue,
						Reason:             "Success",
						ObservedGeneration: 1,
						LastTransitionTime: now,
					},
				},
				MaxUnavailableDPUNodes:         ptr.To(int32(50)),
				MultiDPUOperationsSyncWaitTime: &metav1.Duration{Duration: 30 * time.Second},
			},
		}
	}

	newReconciler := func(objects ...client.Object) (*DPUNodeMaintenanceReconciler, client.Client) {
		scheme := runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())

		fakeClient := fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(objects...).
			WithStatusSubresource(&provisioningv1.DPUNodeMaintenance{}, &provisioningv1.DPUNode{}).
			Build()

		return &DPUNodeMaintenanceReconciler{
			Client: fakeClient,
			Options: DPUNodeMaintenanceOptions{
				MultiDPUOperationsSyncWaitTime: 30 * time.Second,
				MaxUnavailableDPUNodes:         50,
			},
			Recorder: record.NewFakeRecorder(10),
		}, fakeClient
	}

	// noEffectDPUNodeMaintenance returns a DPUNodeMaintenance with a NoEffect node effect and one
	// requestor, as the DPU controller creates it, with the finalizer already set.
	noEffectDPUNodeMaintenance := func() *provisioningv1.DPUNodeMaintenance {
		return &provisioningv1.DPUNodeMaintenance{
			ObjectMeta: metav1.ObjectMeta{
				Name:       objName,
				Namespace:  namespace,
				Finalizers: []string{provisioningv1.DPUNodeMaintenanceFinalizer},
				Generation: 1,
			},
			Spec: provisioningv1.DPUNodeMaintenanceSpec{
				DPUNodeName: dpuNodeName,
				NodeEffect: &provisioningv1.NodeEffect{
					Action: provisioningv1.Action{
						NoEffect: ptr.To(true),
					},
				},
				Requestor: []string{requestor},
			},
		}
	}

	// dpuNodeNamed returns a DPUNode with no status.
	dpuNodeNamed := func(name string) *provisioningv1.DPUNode {
		return &provisioningv1.DPUNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
		}
	}

	// reconciled reconciles obj once and returns it as stored.
	reconciled := func(reconciler *DPUNodeMaintenanceReconciler, fakeClient client.Client, obj *provisioningv1.DPUNodeMaintenance) *provisioningv1.DPUNodeMaintenance {
		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: client.ObjectKeyFromObject(obj),
		})
		Expect(err).NotTo(HaveOccurred())
		got := &provisioningv1.DPUNodeMaintenance{}
		Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(obj), got)).To(Succeed())
		return got
	}

	// expectCondition checks the status and the reason of a condition observed at the generation
	// of the object.
	expectCondition := func(obj *provisioningv1.DPUNodeMaintenance, conditionType conditions.ConditionType, status metav1.ConditionStatus, reason conditions.ConditionReason) {
		condition := conditions.Get(obj, conditionType)
		Expect(condition).NotTo(BeNil(), string(conditionType))
		Expect(condition.Status).To(Equal(status), string(conditionType))
		Expect(condition.Reason).To(Equal(string(reason)), string(conditionType))
		Expect(condition.ObservedGeneration).To(Equal(obj.Generation), string(conditionType))
	}

	It("reports Ready False on a new object until the node effect is applied", func() {
		obj := noEffectDPUNodeMaintenance()
		obj.Finalizers = nil
		reconciler, fakeClient := newReconciler(obj, dpuNodeNamed(dpuNodeName))

		got := reconciled(reconciler, fakeClient, obj)

		Expect(got.Finalizers).To(ContainElement(provisioningv1.DPUNodeMaintenanceFinalizer))
		expectCondition(got, provisioningv1.ConditionNodeEffectApplied, metav1.ConditionUnknown, conditions.ReasonPending)
		expectCondition(got, conditions.TypeReady, metav1.ConditionFalse, conditions.ReasonPending)
	})

	It("reports Ready True once the node effect is applied", func() {
		obj := noEffectDPUNodeMaintenance()
		reconciler, fakeClient := newReconciler(obj, dpuNodeNamed(dpuNodeName))

		got := reconciled(reconciler, fakeClient, obj)

		expectCondition(got, provisioningv1.ConditionNodeEffectApplied, metav1.ConditionTrue, conditions.ReasonSuccess)
		expectCondition(got, conditions.TypeReady, metav1.ConditionTrue, conditions.ReasonSuccess)
	})

	It("holds the node effect of a new object while too many DPUNodes are unavailable", func() {
		obj := noEffectDPUNodeMaintenance()
		obj.Spec.NodeEffect.Force = ptr.To(false)
		obj.Status.MaxUnavailableDPUNodes = ptr.To(int32(1))
		reconciler, fakeClient := newReconciler(obj, dpuNodeNamed(dpuNodeName), dpuNodeNamed("other-dpu-node"))

		got := reconciled(reconciler, fakeClient, obj)

		expectCondition(got, provisioningv1.ConditionNodeEffectApplied, metav1.ConditionFalse, conditions.ReasonPending)
		Expect(conditions.Get(got, provisioningv1.ConditionNodeEffectApplied).Message).To(ContainSubstring("would exceed maxUnavailableDPUNodes"))
		expectCondition(got, conditions.TypeReady, metav1.ConditionFalse, conditions.ReasonPending)
	})

	It("leaves the conditions of a deleting object that a requestor still holds as they are", func() {
		obj := orphanedNoEffectDPUNodeMaintenance()
		stored := obj.DeepCopy().Status.Conditions
		reconciler, fakeClient := newReconciler(obj, dpuNodeNamed(dpuNodeName))

		got := reconciled(reconciler, fakeClient, obj)

		Expect(got.Finalizers).To(ContainElement(provisioningv1.DPUNodeMaintenanceFinalizer))
		Expect(got.Status.Conditions).To(HaveLen(len(stored)))
		Expect(conditions.Get(got, provisioningv1.ConditionNodeEffectApplied).Status).To(Equal(metav1.ConditionTrue))
		Expect(conditions.Get(got, provisioningv1.ConditionNodeEffectApplied).ObservedGeneration).To(Equal(stored[0].ObservedGeneration))
	})

	It("finalizes orphaned NoEffect DPUNodeMaintenance when DPUNode was deleted out-of-band", func() {
		obj := orphanedNoEffectDPUNodeMaintenance()
		reconciler, fakeClient := newReconciler(obj)

		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: client.ObjectKeyFromObject(obj),
		})
		Expect(err).NotTo(HaveOccurred())

		got := &provisioningv1.DPUNodeMaintenance{}
		err = fakeClient.Get(ctx, client.ObjectKeyFromObject(obj), got)
		if apierrors.IsNotFound(err) {
			// Object was finalized and removed from the API.
		} else {
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Finalizers).To(BeEmpty())
			Expect(got.Spec.Requestor).To(BeEmpty())
		}
	})

	It("does not re-add the finalizer while the object is being deleted", func() {
		now := metav1.Now()
		obj := &provisioningv1.DPUNodeMaintenance{
			ObjectMeta: metav1.ObjectMeta{
				Name:              objName,
				Namespace:         namespace,
				DeletionTimestamp: &now,
				// A placeholder finalizer keeps the object in the fake API after the protection
				// finalizer has been stripped, as the operator does on DPFOperatorConfig teardown.
				Finalizers: []string{"test.nvidia.com/keep"},
			},
			Spec: provisioningv1.DPUNodeMaintenanceSpec{
				DPUNodeName: dpuNodeName,
				NodeEffect: &provisioningv1.NodeEffect{
					Action: provisioningv1.Action{
						NoEffect: ptr.To(true),
					},
				},
			},
		}
		reconciler, fakeClient := newReconciler(obj)

		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: client.ObjectKeyFromObject(obj),
		})
		Expect(err).NotTo(HaveOccurred())

		got := &provisioningv1.DPUNodeMaintenance{}
		Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(obj), got)).To(Succeed())
		Expect(got.Finalizers).NotTo(ContainElement(provisioningv1.DPUNodeMaintenanceFinalizer))
	})

	It("keeps finalizer when requestor is set and DPUNode still exists", func() {
		obj := orphanedNoEffectDPUNodeMaintenance()
		dpuNode := &provisioningv1.DPUNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      dpuNodeName,
				Namespace: namespace,
			},
		}
		reconciler, fakeClient := newReconciler(obj, dpuNode)

		_, err := reconciler.Reconcile(ctx, ctrl.Request{
			NamespacedName: client.ObjectKeyFromObject(obj),
		})
		Expect(err).NotTo(HaveOccurred())

		got := &provisioningv1.DPUNodeMaintenance{}
		Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(obj), got)).To(Succeed())
		Expect(got.Finalizers).To(ContainElement(provisioningv1.DPUNodeMaintenanceFinalizer))
		Expect(got.Spec.Requestor).To(Equal([]string{requestor}))
	})
})

var _ = Describe("Node writes continue the DPUNodeMaintenance trace", func() {
	const maintenanceTraceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	taint := corev1.Taint{Key: "dpu-maintenance", Effect: corev1.TaintEffectNoSchedule}
	var (
		ctx         context.Context
		k8sClient   client.Client
		maintenance *provisioningv1.DPUNodeMaintenance
	)

	// storedNode creates node in the fake client and returns it as read back, so later writes have
	// a resourceVersion to work with.
	storedNode := func(node *corev1.Node) *corev1.Node {
		Expect(k8sClient.Create(context.Background(), node)).To(Succeed())
		got := &corev1.Node{}
		Expect(k8sClient.Get(context.Background(), client.ObjectKeyFromObject(node), got)).To(Succeed())
		return got
	}
	// nodeTraceparent returns the generated traceparent annotation on the stored Node named name.
	nodeTraceparent := func(name string) string {
		got := &corev1.Node{}
		Expect(k8sClient.Get(context.Background(), client.ObjectKey{Name: name}, got)).To(Succeed())
		return got.Annotations[tracing.GeneratedTraceParentAnnotation]
	}

	BeforeEach(func() {
		DeferCleanup(tracing.EnableForTest())
		scheme := runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		k8sClient = fake.NewClientBuilder().WithScheme(scheme).Build()
		maintenance = &provisioningv1.DPUNodeMaintenance{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "maintenance",
				Namespace:   "ns",
				UID:         "maintenance-uid",
				Annotations: map[string]string{tracing.TraceParentAnnotation: maintenanceTraceparent},
			},
			Spec: provisioningv1.DPUNodeMaintenanceSpec{
				DPUNodeName: "dpu-node",
				NodeEffect:  &provisioningv1.NodeEffect{Action: provisioningv1.Action{Taint: &taint}},
			},
		}
		var endSpan func(*error)
		ctx, endSpan = tracing.ReconcileSpan(context.Background(), DPUNodeMaintenanceControllerName, maintenance)
		endSpan(nil)
	})

	It("stamps the Node when it adds the taint", func() {
		node := storedNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}})
		r := &DPUNodeMaintenanceReconciler{Client: k8sClient}

		Expect(r.reconcileTaint(ctx, maintenance, node)).To(Succeed())

		Expect(nodeTraceparent("node")).To(Equal(maintenanceTraceparent))
	})

	It("stamps the Node when it removes the taint", func() {
		node := storedNode(&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node"},
			Spec:       corev1.NodeSpec{Taints: []corev1.Taint{taint}},
		})

		Expect(removeNodeEffectTaint(ctx, k8sClient, node, maintenance.Spec.NodeEffect)).To(Succeed())

		Expect(nodeTraceparent("node")).To(Equal(maintenanceTraceparent))
	})

	It("does not stamp the Node when there is no taint to remove", func() {
		node := storedNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}})

		Expect(removeNodeEffectTaint(ctx, k8sClient, node, maintenance.Spec.NodeEffect)).To(Succeed())

		Expect(nodeTraceparent("node")).To(BeEmpty())
	})

	DescribeTable("removing custom labels stamps the Node and DPUNode only when a label is removed",
		func(nodeLabels map[string]string, wantTraceparent string) {
			node := storedNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Labels: nodeLabels}})
			nodeEffect := &provisioningv1.NodeEffect{Action: provisioningv1.Action{CustomLabel: map[string]string{"maintenance": "true"}}}
			dpuNode := &provisioningv1.DPUNode{ObjectMeta: metav1.ObjectMeta{Name: "dpu-node", Namespace: "ns", Labels: nodeLabels}}
			Expect(k8sClient.Create(context.Background(), dpuNode)).To(Succeed())

			Expect(removeNodeEffectCustomLabel(ctx, k8sClient, node, dpuNode, nodeEffect)).To(Succeed())

			Expect(nodeTraceparent("node")).To(Equal(wantTraceparent))
			gotDPUNode := &provisioningv1.DPUNode{}
			Expect(k8sClient.Get(context.Background(), client.ObjectKeyFromObject(dpuNode), gotDPUNode)).To(Succeed())
			Expect(gotDPUNode.Annotations[tracing.GeneratedTraceParentAnnotation]).To(Equal(wantTraceparent))
		},
		Entry("label present", map[string]string{"maintenance": "true"}, maintenanceTraceparent),
		Entry("label absent", map[string]string{"other": "kept"}, ""),
	)
})

var _ = Describe("DPUNodeMaintenanceReconciler hold node effect", func() {
	const namespace = "dpf-operator-system"

	var (
		ctx        context.Context
		k8sClient  client.Client
		reconciler *DPUNodeMaintenanceReconciler
	)

	// newHoldReconciler builds a reconciler on a fake client holding objects, with the given
	// maxUnavailableDPUNodes budget.
	newHoldReconciler := func(maxUnavailable int32, objects ...client.Object) {
		scheme := runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
		k8sClient = fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(objects...).
			WithStatusSubresource(&provisioningv1.DPUNodeMaintenance{}, &provisioningv1.DPUNode{}).
			Build()
		reconciler = &DPUNodeMaintenanceReconciler{
			Client:   k8sClient,
			Recorder: record.NewFakeRecorder(1000),
			Options: DPUNodeMaintenanceOptions{
				MultiDPUOperationsSyncWaitTime: 30 * time.Second,
				MaxUnavailableDPUNodes:         maxUnavailable,
			},
		}
	}

	// holdMaintenance returns a hold DPUNodeMaintenance for the DPUNode nodeName. The annotation is
	// left unset when holdAnnotation is empty.
	holdMaintenance := func(nodeName, holdAnnotation string, force bool) *provisioningv1.DPUNodeMaintenance {
		annotations := map[string]string{}
		if holdAnnotation != "" {
			annotations[cutil.HoldNodeEffectKey] = holdAnnotation
		}
		return &provisioningv1.DPUNodeMaintenance{
			ObjectMeta: metav1.ObjectMeta{
				Name:        nodeName + "-hold",
				Namespace:   namespace,
				Finalizers:  []string{provisioningv1.DPUNodeMaintenanceFinalizer},
				Annotations: annotations,
				Labels:      map[string]string{provisioningv1.DPUNodeNameLabel: nodeName},
			},
			Spec: provisioningv1.DPUNodeMaintenanceSpec{
				DPUNodeName: nodeName,
				NodeEffect: &provisioningv1.NodeEffect{
					Action: provisioningv1.Action{
						Hold:  ptr.To(true),
						Force: ptr.To(force),
					},
				},
				Requestor: []string{"dpu-" + nodeName},
			},
		}
	}

	// dpuNode returns a Ready DPUNode. When inProgress is true it also carries the
	// NodeEffectInProgress condition, which uses a maxUnavailableDPUNodes slot.
	dpuNode := func(name string, inProgress bool) *provisioningv1.DPUNode {
		node := &provisioningv1.DPUNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			Status: provisioningv1.DPUNodeStatus{
				Conditions: []metav1.Condition{{
					Type:               provisioningv1.DPUNodeConditionReady.String(),
					Status:             metav1.ConditionTrue,
					Reason:             "Ready",
					LastTransitionTime: metav1.Now(),
				}},
			},
		}
		if inProgress {
			node.Status.Conditions = append(node.Status.Conditions, metav1.Condition{
				Type:               provisioningv1.DPUNodeConditionNodeEffectInProgress.String(),
				Status:             metav1.ConditionTrue,
				Reason:             "NodeEffectInProgress",
				LastTransitionTime: metav1.Now(),
			})
		}
		return node
	}

	// key returns the object key of the object named name in the test namespace.
	key := func(name string) client.ObjectKey {
		return client.ObjectKey{
			Namespace: namespace,
			Name:      name,
		}
	}

	// reconcileMaintenance runs one reconcile for the DPUNodeMaintenance named name.
	reconcileMaintenance := func(name string) ctrl.Result {
		result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key(name)})
		Expect(err).NotTo(HaveOccurred())
		return result
	}

	// getMaintenance returns the stored DPUNodeMaintenance named name.
	getMaintenance := func(name string) *provisioningv1.DPUNodeMaintenance {
		got := &provisioningv1.DPUNodeMaintenance{}
		Expect(k8sClient.Get(ctx, key(name), got)).To(Succeed())
		return got
	}

	// nodeEffectApplied returns the NodeEffectApplied condition of the stored DPUNodeMaintenance named name.
	nodeEffectApplied := func(name string) *metav1.Condition {
		condition := meta.FindStatusCondition(getMaintenance(name).Status.Conditions, string(provisioningv1.ConditionNodeEffectApplied))
		Expect(condition).NotTo(BeNil())
		return condition
	}

	// inProgress reports whether the stored DPUNode named name has the NodeEffectInProgress condition set to true.
	inProgress := func(name string) bool {
		got := &provisioningv1.DPUNode{}
		Expect(k8sClient.Get(ctx, key(name), got)).To(Succeed())
		condition := meta.FindStatusCondition(got.Status.Conditions, provisioningv1.DPUNodeConditionNodeEffectInProgress.String())
		return condition != nil && condition.Status == metav1.ConditionTrue
	}

	// release patches the hold annotation of the stored DPUNodeMaintenance named name to false, as an
	// external system does when it releases a host.
	release := func(name string) {
		got := getMaintenance(name)
		patch := client.MergeFrom(got.DeepCopy())
		got.Annotations[cutil.HoldNodeEffectKey] = "false"
		Expect(k8sClient.Patch(ctx, got, patch)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("while the hold is not released", func() {
		It("sets the annotation and does not use a slot when the budget is exhausted", func() {
			newHoldReconciler(1,
				holdMaintenance("node-a", "", false), dpuNode("node-a", false),
				dpuNode("node-busy", true),
			)

			result := reconcileMaintenance("node-a-hold")

			Expect(result.RequeueAfter).To(BeZero())
			Expect(getMaintenance("node-a-hold").Annotations).To(HaveKeyWithValue(cutil.HoldNodeEffectKey, "true"))
			Expect(nodeEffectApplied("node-a-hold").Reason).To(Equal(cutil.ReasonWaitingForExternalNodeEffect))
			Expect(inProgress("node-a")).To(BeFalse())
		})

		It("keeps waiting for the release when force is set", func() {
			newHoldReconciler(1,
				holdMaintenance("node-a", "true", true), dpuNode("node-a", false),
			)

			result := reconcileMaintenance("node-a-hold")

			Expect(result.RequeueAfter).To(BeZero())
			Expect(nodeEffectApplied("node-a-hold").Status).To(Equal(metav1.ConditionFalse))
			Expect(inProgress("node-a")).To(BeFalse())
		})

		It("clears a slot left by an earlier version", func() {
			newHoldReconciler(1,
				holdMaintenance("node-a", "true", false), dpuNode("node-a", true),
			)

			reconcileMaintenance("node-a-hold")

			Expect(inProgress("node-a")).To(BeFalse())
		})

		It("keeps the slot when another DPUNodeMaintenance exists for the same DPUNode", func() {
			drain := holdMaintenance("node-a", "true", false)
			drain.Name = "node-a-drain"
			drain.Spec.NodeEffect = &provisioningv1.NodeEffect{Action: provisioningv1.Action{Drain: ptr.To(true)}}
			newHoldReconciler(1,
				holdMaintenance("node-a", "true", false), drain, dpuNode("node-a", true),
			)

			reconcileMaintenance("node-a-hold")

			Expect(inProgress("node-a")).To(BeTrue())
		})

		It("clears the slot when the only other DPUNodeMaintenance belongs to a different DPUNode", func() {
			other := holdMaintenance("node-b", "true", false)
			newHoldReconciler(1,
				holdMaintenance("node-a", "true", false), other, dpuNode("node-a", true), dpuNode("node-b", false),
			)

			reconcileMaintenance("node-a-hold")

			Expect(inProgress("node-a")).To(BeFalse())
		})
	})

	Context("after the hold is released", func() {
		It("is admitted when the budget has room", func() {
			newHoldReconciler(2,
				holdMaintenance("node-a", "false", false), dpuNode("node-a", false),
				dpuNode("node-busy", true),
			)

			result := reconcileMaintenance("node-a-hold")

			Expect(result.RequeueAfter).To(BeZero())
			Expect(nodeEffectApplied("node-a-hold").Status).To(Equal(metav1.ConditionTrue))
			Expect(inProgress("node-a")).To(BeTrue())
		})

		It("is not recorded as applied when taking the slot fails", func() {
			newHoldReconciler(2,
				holdMaintenance("node-a", "false", false), dpuNode("node-a", false),
				dpuNode("node-busy", true),
			)
			base, ok := k8sClient.(client.WithWatch)
			Expect(ok).To(BeTrue())
			reconciler.Client = interceptor.NewClient(base, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if _, isDPUNode := obj.(*provisioningv1.DPUNode); isDPUNode {
						return errors.New("simulated conflict")
					}
					return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
				},
			})

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key("node-a-hold")})

			Expect(err).To(HaveOccurred())
			applied := meta.FindStatusCondition(getMaintenance("node-a-hold").Status.Conditions, string(provisioningv1.ConditionNodeEffectApplied))
			Expect(applied == nil || applied.Status != metav1.ConditionTrue).To(BeTrue())
			Expect(inProgress("node-a")).To(BeFalse())
		})

		It("waits for the budget when it is exhausted and keeps the release", func() {
			newHoldReconciler(1,
				holdMaintenance("node-a", "false", false), dpuNode("node-a", false),
				dpuNode("node-busy", true),
			)

			result := reconcileMaintenance("node-a-hold")

			Expect(result.RequeueAfter).To(Equal(30 * time.Second))
			Expect(getMaintenance("node-a-hold").Annotations).To(HaveKeyWithValue(cutil.HoldNodeEffectKey, "false"))
			Expect(nodeEffectApplied("node-a-hold").Reason).To(Equal(string(conditions.ReasonPending)))
			Expect(inProgress("node-a")).To(BeFalse())
		})

		It("is admitted ignoring the budget when force is set", func() {
			newHoldReconciler(1,
				holdMaintenance("node-a", "false", true), dpuNode("node-a", false),
				dpuNode("node-busy", true),
			)

			reconcileMaintenance("node-a-hold")

			Expect(nodeEffectApplied("node-a-hold").Status).To(Equal(metav1.ConditionTrue))
			Expect(inProgress("node-a")).To(BeTrue())
		})

		It("keeps the slot of a hold admitted by an earlier version", func() {
			admitted := holdMaintenance("node-a", "false", false)
			admitted.Status.Conditions = []metav1.Condition{{
				Type:               string(provisioningv1.ConditionNodeEffectApplied),
				Status:             metav1.ConditionFalse,
				Reason:             "NodeEffectIsProcessing",
				LastTransitionTime: metav1.Now(),
			}}
			newHoldReconciler(1,
				admitted, dpuNode("node-a", true),
				dpuNode("node-busy", true),
			)

			reconcileMaintenance("node-a-hold")

			Expect(nodeEffectApplied("node-a-hold").Status).To(Equal(metav1.ConditionTrue))
			Expect(inProgress("node-a")).To(BeTrue())
		})
	})

	It("annotates every DPU first and lets only maxUnavailableDPUNodes of them progress", func() {
		const hosts = 5
		const maxUnavailable = 2
		var objects []client.Object
		for i := 0; i < hosts; i++ {
			name := fmt.Sprintf("node-%d", i)
			objects = append(objects, holdMaintenance(name, "", false), dpuNode(name, false))
		}
		newHoldReconciler(maxUnavailable, objects...)
		maintenanceName := func(i int) string { return fmt.Sprintf("node-%d-hold", i) }
		nodeName := func(i int) string { return fmt.Sprintf("node-%d", i) }

		// Every DPU gets the annotation and none of them uses a slot.
		for i := 0; i < hosts; i++ {
			reconcileMaintenance(maintenanceName(i))
			Expect(getMaintenance(maintenanceName(i)).Annotations).To(HaveKeyWithValue(cutil.HoldNodeEffectKey, "true"))
			Expect(inProgress(nodeName(i))).To(BeFalse())
		}

		// The external system releases every host. Only maxUnavailable of them are admitted.
		for i := 0; i < hosts; i++ {
			release(maintenanceName(i))
		}
		for i := 0; i < hosts; i++ {
			reconcileMaintenance(maintenanceName(i))
		}
		for i := 0; i < hosts; i++ {
			admitted := i < maxUnavailable
			Expect(inProgress(nodeName(i))).To(Equal(admitted), "host %d", i)
		}

		// A slot frees up when the first host finishes, and the next released host takes it.
		finished := &provisioningv1.DPUNode{}
		Expect(k8sClient.Get(ctx, key(nodeName(0)), finished)).To(Succeed())
		statusPatch := client.MergeFrom(finished.DeepCopy())
		meta.SetStatusCondition(&finished.Status.Conditions, metav1.Condition{
			Type:   provisioningv1.DPUNodeConditionNodeEffectInProgress.String(),
			Status: metav1.ConditionFalse,
			Reason: "NodeEffectRemoved",
		})
		Expect(k8sClient.Status().Patch(ctx, finished, statusPatch)).To(Succeed())
		reconcileMaintenance(maintenanceName(maxUnavailable))
		Expect(inProgress(nodeName(maxUnavailable))).To(BeTrue())
		reconcileMaintenance(maintenanceName(maxUnavailable + 1))
		Expect(inProgress(nodeName(maxUnavailable + 1))).To(BeFalse())
	})
})

var _ = Describe("countOtherNotReadyDPUNodes", func() {
	const (
		namespace  = "dpf-operator-system"
		ownNode    = "dpu-node-own"
		otherNode  = "dpu-node-other"
		generation = int64(3)
	)

	// readyCondition returns a Ready condition with the given status, observed at observedGeneration.
	readyCondition := func(status metav1.ConditionStatus, observedGeneration int64) metav1.Condition {
		return metav1.Condition{
			Type:               provisioningv1.DPUNodeConditionReady.String(),
			Status:             status,
			Reason:             string(conditions.ReasonSuccess),
			ObservedGeneration: observedGeneration,
			LastTransitionTime: metav1.Now(),
		}
	}

	// nodeEffectInProgress returns a NodeEffectInProgress condition that is True.
	nodeEffectInProgress := func() metav1.Condition {
		return metav1.Condition{
			Type:               provisioningv1.DPUNodeConditionNodeEffectInProgress.String(),
			Status:             metav1.ConditionTrue,
			Reason:             "NodeEffectInProgress",
			ObservedGeneration: generation,
			LastTransitionTime: metav1.Now(),
		}
	}

	// dpuNode returns a DPUNode at the test generation with the given conditions.
	dpuNode := func(name string, nodeConditions ...metav1.Condition) *provisioningv1.DPUNode {
		return &provisioningv1.DPUNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:       name,
				Namespace:  namespace,
				Generation: generation,
			},
			Status: provisioningv1.DPUNodeStatus{
				Conditions: nodeConditions,
			},
		}
	}

	DescribeTable("counts the other DPUNodes that use a maxUnavailableDPUNodes slot",
		func(otherConditions []metav1.Condition, expected int32) {
			scheme := runtime.NewScheme()
			Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
			// The DPUNode of the DPUNodeMaintenance itself is not ready and must not be counted.
			own := dpuNode(ownNode, readyCondition(metav1.ConditionFalse, generation))
			other := dpuNode(otherNode, otherConditions...)
			reconciler := &DPUNodeMaintenanceReconciler{
				Client: fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(own, other).
					Build(),
			}
			maintenance := &provisioningv1.DPUNodeMaintenance{
				ObjectMeta: metav1.ObjectMeta{
					Name:      ownNode + "-hold",
					Namespace: namespace,
				},
				Spec: provisioningv1.DPUNodeMaintenanceSpec{
					DPUNodeName: ownNode,
				},
			}

			count, err := reconciler.countOtherNotReadyDPUNodes(context.Background(), maintenance)
			Expect(err).NotTo(HaveOccurred())
			Expect(count).To(Equal(expected))
		},
		Entry("Ready True at the current generation is not counted",
			[]metav1.Condition{readyCondition(metav1.ConditionTrue, generation)}, int32(0)),
		Entry("Ready True from an older generation is counted",
			[]metav1.Condition{readyCondition(metav1.ConditionTrue, generation-1)}, int32(1)),
		Entry("Ready False is counted",
			[]metav1.Condition{readyCondition(metav1.ConditionFalse, generation)}, int32(1)),
		Entry("no Ready condition is counted",
			[]metav1.Condition{}, int32(1)),
		Entry("Ready True with a node effect in progress is counted",
			[]metav1.Condition{readyCondition(metav1.ConditionTrue, generation), nodeEffectInProgress()}, int32(1)),
	)
})

var _ = Describe("removeNodeEffectCustomAction", func() {
	It("deletes a custom action Job that the cache does not hold yet", func() {
		ctx := context.Background()
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dpu-node-custom-action",
				Namespace: "dpf-operator-system",
			},
		}
		base := fake.NewClientBuilder().WithObjects(job).Build()
		// The manager client reads Jobs from the informer cache, which can lag behind a Job that was just created.
		staleCache := interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isJob := obj.(*batchv1.Job); isJob {
					return apierrors.NewNotFound(batchv1.Resource("jobs"), key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})

		Expect(removeNodeEffectCustomAction(ctx, staleCache, job.Name, job.Namespace)).To(Succeed())

		err := base.Get(ctx, client.ObjectKeyFromObject(job), &batchv1.Job{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the custom action Job must be deleted, got: %v", err)
	})
})
