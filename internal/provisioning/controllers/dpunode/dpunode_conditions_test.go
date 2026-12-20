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

package dpunode

import (
	"context"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"

	"github.com/fluxcd/pkg/runtime/patch"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var _ = Describe("DPUNodeReconciler conditions", func() {
	const (
		namespace   = "test-namespace"
		dpuNodeName = "test-dpunode"
		generation  = int64(3)
	)

	var (
		ctx    context.Context
		scheme *runtime.Scheme
	)

	BeforeEach(func() {
		ctx = context.Background()
		scheme = runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
		Expect(batchv1.AddToScheme(scheme)).To(Succeed())
	})

	// newDPUNode returns a DPUNode without DPUs that the controller has already initialized, so a
	// reconcile reaches the Ready evaluation.
	newDPUNode := func(conds ...metav1.Condition) *provisioningv1.DPUNode {
		return &provisioningv1.DPUNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:       dpuNodeName,
				Namespace:  namespace,
				Generation: generation,
				Finalizers: []string{provisioningv1.DPUNodeFinalizer},
			},
			Spec: provisioningv1.DPUNodeSpec{
				NodeRebootMethod: &provisioningv1.NodeRebootMethod{},
			},
			Status: provisioningv1.DPUNodeStatus{
				Conditions:          conds,
				DPUInstallInterface: ptr.To(string(provisioningv1.DPUNodeInstallIntrefaceRedfish)),
			},
		}
	}

	// newCondition returns a condition as a writer that does not report a generation stores it.
	newCondition := func(conditionType provisioningv1.DPUNodeConditionType, status metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{
			Type:               conditionType.String(),
			Status:             status,
			Reason:             reason,
			LastTransitionTime: metav1.Now(),
		}
	}

	// newMaintenance returns a DPUNodeMaintenance for the DPUNode under test.
	newMaintenance := func() *provisioningv1.DPUNodeMaintenance {
		return &provisioningv1.DPUNodeMaintenance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-maintenance",
				Namespace: namespace,
				Labels: map[string]string{
					provisioningv1.DPUNodeNameLabel: dpuNodeName,
				},
			},
		}
	}

	// newClient returns a fake client holding the objects. afterFirstGet, when set, runs once
	// right after the first read of the DPUNode, to act as another writer between the read and
	// the patch of the caller.
	newClient := func(afterFirstGet func(c client.Client), objs ...client.Object) client.Client {
		firstGetDone := false
		funcs := interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if _, ok := obj.(*provisioningv1.DPUNode); ok && !firstGetDone && afterFirstGet != nil {
					firstGetDone = true
					afterFirstGet(c)
				}
				return nil
			},
		}
		return fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(objs...).
			WithStatusSubresource(&provisioningv1.DPUNode{}).
			WithInterceptorFuncs(funcs).
			Build()
	}

	// writeCondition stores the condition on the DPUNode the way another writer does.
	writeCondition := func(c client.Client, cond metav1.Condition) {
		stored := &provisioningv1.DPUNode{}
		Expect(c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: dpuNodeName}, stored)).To(Succeed())
		orig := stored.DeepCopy()
		conds := []metav1.Condition{}
		for _, existing := range stored.Status.Conditions {
			if existing.Type != cond.Type {
				conds = append(conds, existing)
			}
		}
		stored.Status.Conditions = append(conds, cond)
		Expect(c.Status().Patch(ctx, stored, client.MergeFrom(orig))).To(Succeed())
	}

	// reconcile runs one reconcile of the DPUNode and returns its error.
	reconcile := func(c client.Client) error {
		r := &DPUNodeReconciler{
			Client:              c,
			DPUInstallInterface: ptr.To(string(provisioningv1.DPUNodeInstallIntrefaceRedfish)),
		}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: dpuNodeName}})
		return err
	}

	// storedCondition returns the condition as it is stored on the DPUNode.
	storedCondition := func(c client.Client, conditionType provisioningv1.DPUNodeConditionType) *metav1.Condition {
		stored := &provisioningv1.DPUNode{}
		Expect(c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: dpuNodeName}, stored)).To(Succeed())
		return conditions.Get(stored, conditions.ConditionType(conditionType))
	}

	It("should seed Ready on a new DPUNode when a reconcile fails before it is evaluated", func() {
		dpuNode := &provisioningv1.DPUNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:       dpuNodeName,
				Namespace:  namespace,
				Generation: generation,
			},
			Spec: provisioningv1.DPUNodeSpec{
				NodeRebootMethod: &provisioningv1.NodeRebootMethod{},
			},
		}
		c := newClient(nil, dpuNode)
		// A reconciler without an install interface fails before Ready is evaluated.
		r := &DPUNodeReconciler{
			Client: c,
		}

		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: dpuNodeName}})
		Expect(err).To(HaveOccurred())

		ready := storedCondition(c, provisioningv1.DPUNodeConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionUnknown))
		Expect(ready.Reason).To(Equal(string(conditions.ReasonPending)))
		Expect(ready.ObservedGeneration).To(Equal(generation))
	})

	It("should report Ready True with the generation it was evaluated at", func() {
		c := newClient(nil, newDPUNode())

		Expect(reconcile(c)).To(Succeed())

		ready := storedCondition(c, provisioningv1.DPUNodeConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		Expect(ready.Reason).To(Equal(string(conditions.ReasonSuccess)))
		Expect(ready.ObservedGeneration).To(Equal(generation))
	})

	It("should report Ready False with reason Pending while a node effect is in progress", func() {
		dpuNode := newDPUNode(newCondition(provisioningv1.DPUNodeConditionNodeEffectInProgress, metav1.ConditionTrue, "NodeEffectInProgress"))
		c := newClient(nil, dpuNode, newMaintenance())

		Expect(reconcile(c)).To(Succeed())

		ready := storedCondition(c, provisioningv1.DPUNodeConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(string(conditions.ReasonPending)))
		Expect(ready.Message).To(Equal("node effect is in progress"))
		Expect(ready.ObservedGeneration).To(Equal(generation))
	})

	It("should keep Ready True on a DPUNode written by an earlier release", func() {
		dpuNode := newDPUNode(newCondition(provisioningv1.DPUNodeConditionReady, metav1.ConditionTrue, "Ready"))
		c := newClient(nil, dpuNode)

		Expect(reconcile(c)).To(Succeed())

		ready := storedCondition(c, provisioningv1.DPUNodeConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		Expect(ready.Reason).To(Equal(string(conditions.ReasonSuccess)))
		Expect(ready.ObservedGeneration).To(Equal(generation))
	})

	It("should evaluate Ready while it waits for the host agent upgrade", func() {
		dpuNode := newDPUNode(newCondition(provisioningv1.DPUNodeConditionReady, metav1.ConditionTrue, "Ready"))
		// A host agent DPUNode of another release waits for the user to upgrade the host agent.
		dpuNode.Status.DPUInstallInterface = ptr.To(string(provisioningv1.DPUNodeInstallInterfaceHostAgent))
		c := newClient(nil, dpuNode)

		Expect(reconcile(c)).To(Succeed())

		Expect(storedCondition(c, provisioningv1.DPUNodeConditionNeedHostAgentUpgrade)).NotTo(BeNil())
		ready := storedCondition(c, provisioningv1.DPUNodeConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		Expect(ready.Reason).To(Equal(string(conditions.ReasonSuccess)))
		Expect(ready.ObservedGeneration).To(Equal(generation))
	})

	It("should report Ready False while the reboot script of the host runs", func() {
		const deviceName = "device-1"
		dpuNode := newDPUNode(
			newCondition(provisioningv1.DPUNodeConditionReady, metav1.ConditionTrue, "Ready"),
			newCondition(provisioningv1.DPUNodeConditionRebootInProgress, metav1.ConditionTrue, "RebootInProgress"),
		)
		dpuNode.Spec.NodeRebootMethod.Script = &provisioningv1.Script{
			Name: "reboot-script",
		}
		dpuNode.Spec.DPUs = []provisioningv1.DPURef{{
			Name: deviceName,
		}}
		dpu := &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{
				Name:      dpuNodeName + "-" + deviceName,
				Namespace: namespace,
			},
			Status: provisioningv1.DPUStatus{
				Phase: provisioningv1.DPURebooting,
			},
		}
		// The Job has not finished, so the reconcile asks for a requeue and waits.
		job := &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:      dpuNodeName + scriptJobNameSuffix,
				Namespace: namespace,
			},
		}
		c := newClient(nil, dpuNode, dpu, job)
		r := &DPUNodeReconciler{
			Client:              c,
			DPUInstallInterface: ptr.To(string(provisioningv1.DPUNodeInstallIntrefaceRedfish)),
		}

		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: dpuNodeName}})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).NotTo(BeZero())

		ready := storedCondition(c, provisioningv1.DPUNodeConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(string(conditions.ReasonPending)))
		Expect(ready.Message).To(Equal("reboot is in progress"))
		Expect(ready.ObservedGeneration).To(Equal(generation))
	})

	It("should report Ready False while a DPU is in the Rebooting phase and RebootInProgress is not set", func() {
		const deviceName = "device-1"
		// The default reboot method is the host agent, which never sets RebootInProgress.
		dpuNode := newDPUNode(newCondition(provisioningv1.DPUNodeConditionReady, metav1.ConditionTrue, "Ready"))
		dpuNode.Spec.DPUs = []provisioningv1.DPURef{{
			Name: deviceName,
		}}
		dpu := &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{
				Name:      dpuNodeName + "-" + deviceName,
				Namespace: namespace,
			},
			Status: provisioningv1.DPUStatus{
				Phase: provisioningv1.DPURebooting,
			},
		}
		c := newClient(nil, dpuNode, dpu)

		Expect(reconcile(c)).To(Succeed())

		Expect(storedCondition(c, provisioningv1.DPUNodeConditionRebootInProgress)).To(BeNil())
		ready := storedCondition(c, provisioningv1.DPUNodeConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(string(conditions.ReasonPending)))
		Expect(ready.Message).To(Equal("reboot is in progress"))
		Expect(ready.ObservedGeneration).To(Equal(generation))
	})

	It("should report AwaitingDeletion while a deleting DPUNode waits for its DPUDevices", func() {
		dpuNode := newDPUNode(newCondition(provisioningv1.DPUNodeConditionReady, metav1.ConditionTrue, "Ready"))
		dpuNode.DeletionTimestamp = ptr.To(metav1.Now())
		dpuDevice := &provisioningv1.DPUDevice{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-dpudevice",
				Namespace: namespace,
				Labels: map[string]string{
					provisioningv1.DPUNodeNameLabel: dpuNodeName,
				},
				// Keep the DPUDevice around after the delete call so the DPUNode still waits.
				Finalizers: []string{"test-finalizer"},
			},
		}
		c := newClient(nil, dpuNode, dpuDevice)

		Expect(reconcile(c)).To(Succeed())

		ready := storedCondition(c, provisioningv1.DPUNodeConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal(string(conditions.ReasonAwaitingDeletion)))
		Expect(ready.ObservedGeneration).To(Equal(generation))
	})

	It("should keep the conditions other writers store between its read and its patch", func() {
		bridge := newCondition(provisioningv1.DPUNodeConditionBridgeConfigured, metav1.ConditionTrue, "BridgeConfigured")
		nodeEffect := newCondition(provisioningv1.DPUNodeConditionNodeEffectInProgress, metav1.ConditionTrue, "NodeEffectInProgress")
		c := newClient(func(c client.Client) {
			writeCondition(c, bridge)
			writeCondition(c, nodeEffect)
		}, newDPUNode(), newMaintenance())

		Expect(reconcile(c)).To(Succeed())

		By("writing its own verdict from the state it read")
		ready := storedCondition(c, provisioningv1.DPUNodeConditionReady)
		Expect(ready).NotTo(BeNil())
		Expect(ready.Status).To(Equal(metav1.ConditionTrue))

		By("leaving the conditions of the host agent and of the DPUNodeMaintenance controller")
		for _, written := range []metav1.Condition{bridge, nodeEffect} {
			stored := storedCondition(c, provisioningv1.DPUNodeConditionType(written.Type))
			Expect(stored).NotTo(BeNil())
			Expect(stored.Status).To(Equal(written.Status))
			Expect(stored.Reason).To(Equal(written.Reason))
		}
	})

	It("should fail without removing a node effect condition that changed after its read", func() {
		// Without a DPUNodeMaintenance the controller removes the condition it read.
		dpuNode := newDPUNode(newCondition(provisioningv1.DPUNodeConditionNodeEffectInProgress, metav1.ConditionFalse, "NodeEffectDone"))
		admitted := newCondition(provisioningv1.DPUNodeConditionNodeEffectInProgress, metav1.ConditionTrue, "NodeEffectInProgress")
		c := newClient(func(c client.Client) {
			writeCondition(c, admitted)
		}, dpuNode)

		Expect(reconcile(c)).To(MatchError(ContainSubstring("RemoveCondition conflict")))

		stored := storedCondition(c, provisioningv1.DPUNodeConditionNodeEffectInProgress)
		Expect(stored).NotTo(BeNil())
		Expect(stored.Status).To(Equal(metav1.ConditionTrue))
		Expect(stored.Reason).To(Equal(admitted.Reason))
	})

	It("should store the generation on an owned condition the controller writes without one", func() {
		dpuNode := newDPUNode()
		c := newClient(nil, dpuNode)
		r := &DPUNodeReconciler{
			Client: c,
		}

		patcher := patch.NewSerialPatcher(dpuNode, c)
		r.updateDPUNodeStatusConditions(dpuNode, provisioningv1.DPUNodeConditionRebootInProgress, metav1.ConditionTrue, "", "")
		Expect(patcher.Patch(ctx, dpuNode,
			patch.WithOwnedConditions{Conditions: conditions.TypesAsStrings(provisioningv1.DPUNodeOwnedConditions)},
		)).To(Succeed())

		rebootInProgress := storedCondition(c, provisioningv1.DPUNodeConditionRebootInProgress)
		Expect(rebootInProgress).NotTo(BeNil())
		Expect(rebootInProgress.Status).To(Equal(metav1.ConditionTrue))
		Expect(rebootInProgress.ObservedGeneration).To(Equal(generation))
	})
})
