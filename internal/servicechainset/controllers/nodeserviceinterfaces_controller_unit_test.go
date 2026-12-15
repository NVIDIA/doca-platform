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

package controller

import (
	"context"
	"testing"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// TestNSIEventHandlerForgetsDeletedSlices covers a slice deleted by anyone but the controller. Its tracker entry
// would otherwise hold its node back as stale until a restart.
func TestNSIEventHandlerForgetsDeletedSlices(t *testing.T) {
	g := NewWithT(t)
	r := &NodeServiceInterfacesReconciler{}
	nsi := &dpuservicev1.NodeServiceInterfaces{
		ObjectMeta: metav1.ObjectMeta{Name: "slice", Namespace: utils.NSIObjectsNamespace, UID: "a", Generation: 1},
		Spec:       dpuservicev1.NodeServiceInterfacesSpec{Node: "node-1", Type: dpuservicev1.NSITypeSFC},
	}
	r.tracker.update(nsi)
	g.Expect(r.tracker.staleSlices("node-1", nil)).To(BeTrue())

	deleted := event.DeleteEvent{Object: nsi}
	nsiHandler, nsiPredicate := r.nsiWatch(newRequestBatcher(nsiSyncBatchPeriod))
	// The handler only sees the deletions the predicate of the watch lets through.
	g.Expect(nsiPredicate.Delete(deleted)).To(BeTrue())
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()
	nsiHandler.Delete(context.Background(), deleted, q)

	g.Expect(r.tracker.shouldSync(nsi)).To(BeTrue())
	g.Expect(r.tracker.staleSlices("node-1", nil)).To(BeFalse())
}

// TestUpdateNSIWithAStaleResourceVersion covers the write the controller makes from its cached copy. sfc-controller
// moves the resourceVersion of that copy with every status write, so a write carrying it would be refused.
func TestUpdateNSIWithAStaleResourceVersion(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(dpuservicev1.AddToScheme(scheme)).To(Succeed())
	entry := func(name string) dpuservicev1.InterfaceEntry {
		return dpuservicev1.InterfaceEntry{Name: name, InterfaceType: dpuservicev1.InterfaceTypeVF}
	}
	stored := &dpuservicev1.NodeServiceInterfaces{
		ObjectMeta: metav1.ObjectMeta{Name: "slice", Namespace: "ns"},
		Spec: dpuservicev1.NodeServiceInterfacesSpec{
			Node: "node-1", Type: dpuservicev1.NSITypeSFC,
			Interfaces: []dpuservicev1.InterfaceEntry{entry("ns_a")},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).Build()
	ctx := context.Background()

	cached := &dpuservicev1.NodeServiceInterfaces{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(stored), cached)).To(Succeed())

	// Another writer moves the stored resourceVersion, like a status write of sfc-controller.
	byOthers := cached.DeepCopy()
	byOthers.Labels = map[string]string{"bumped": "true"}
	g.Expect(c.Update(ctx, byOthers)).To(Succeed())

	r := &NodeServiceInterfacesReconciler{Client: c}
	cached.Spec.Interfaces = append(cached.Spec.Interfaces, entry("ns_b"))
	g.Expect(r.updateNSI(ctx, cached)).To(Succeed())

	got := &dpuservicev1.NodeServiceInterfaces{}
	g.Expect(c.Get(ctx, client.ObjectKeyFromObject(stored), got)).To(Succeed())
	g.Expect(got.Spec.Interfaces).To(HaveLen(2))
	// The write of the other owner is kept, the labels of the controller are added.
	g.Expect(got.Labels).To(HaveKeyWithValue("bumped", "true"))
	g.Expect(got.Labels).To(HaveKeyWithValue(nsiNodeLabel, "node-1"))
}

func TestAllEntriesReleased(t *testing.T) {
	entry := func(name string) dpuservicev1.InterfaceEntry {
		return dpuservicev1.InterfaceEntry{Name: name, Terminating: true, InterfaceType: dpuservicev1.InterfaceTypeVF}
	}
	release := func(nsi *dpuservicev1.NodeServiceInterfaces, e dpuservicev1.InterfaceEntry) {
		nsi.Status.InterfaceStatuses = append(nsi.Status.InterfaceStatuses, dpuservicev1.InterfaceEntryStatus{Name: e.Name})
		conditions.AddTrue(nsi.GetEntryStatus(e.Name), dpuservicev1.ResourceReleased)
		nsi.FindInterfaceEntryStatus(e.Name).SetObservedSpecHash(&e)
	}
	a, b := entry("ns_a"), entry("ns_b")

	t.Run("a slice without entries", func(t *testing.T) {
		NewWithT(t).Expect(allEntriesReleased(&dpuservicev1.NodeServiceInterfaces{})).To(BeTrue())
	})

	t.Run("all entries released", func(t *testing.T) {
		nsi := &dpuservicev1.NodeServiceInterfaces{Spec: dpuservicev1.NodeServiceInterfacesSpec{Interfaces: []dpuservicev1.InterfaceEntry{a, b}}}
		release(nsi, a)
		release(nsi, b)
		NewWithT(t).Expect(allEntriesReleased(nsi)).To(BeTrue())
	})

	t.Run("one entry not released", func(t *testing.T) {
		nsi := &dpuservicev1.NodeServiceInterfaces{Spec: dpuservicev1.NodeServiceInterfacesSpec{Interfaces: []dpuservicev1.InterfaceEntry{a, b}}}
		release(nsi, a)
		NewWithT(t).Expect(allEntriesReleased(nsi)).To(BeFalse())
	})

	t.Run("released for an older spec", func(t *testing.T) {
		nsi := &dpuservicev1.NodeServiceInterfaces{Spec: dpuservicev1.NodeServiceInterfacesSpec{Interfaces: []dpuservicev1.InterfaceEntry{a}}}
		release(nsi, a)
		nsi.Spec.Interfaces[0].Labels = map[string]string{"changed": "true"}
		NewWithT(t).Expect(allEntriesReleased(nsi)).To(BeFalse())
	})
}

func TestTransformNSIForCache(t *testing.T) {
	fields := &metav1.FieldsV1{Raw: []byte(`{"f:spec":{}}`)}
	nsi := func(managers ...string) *dpuservicev1.NodeServiceInterfaces {
		n := &dpuservicev1.NodeServiceInterfaces{}
		for _, m := range managers {
			n.ManagedFields = append(n.ManagedFields, metav1.ManagedFieldsEntry{Manager: m, FieldsV1: fields})
		}
		return n
	}
	transform := TransformNSIForCache()

	t.Run("drops all managedFields without legacy managers", func(t *testing.T) {
		g := NewWithT(t)
		out, err := transform(nsi(NodeServiceInterfacesControllerName, "nodeserviceinterfacescontroller"))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out.(*dpuservicev1.NodeServiceInterfaces).ManagedFields).To(BeEmpty())
	})

	t.Run("keeps only the names of legacy managers", func(t *testing.T) {
		g := NewWithT(t)
		out, err := transform(nsi(NodeServiceInterfacesControllerName, legacyNSIFieldManagerPrefix+"ns-set"))
		g.Expect(err).NotTo(HaveOccurred())
		got := out.(*dpuservicev1.NodeServiceInterfaces)
		g.Expect(got.ManagedFields).To(Equal([]metav1.ManagedFieldsEntry{{Manager: legacyNSIFieldManagerPrefix + "ns-set"}}))
		g.Expect(hasLegacyFieldManagers(got)).To(BeTrue())
	})

	t.Run("ignores other types", func(t *testing.T) {
		g := NewWithT(t)
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "x"}}}}
		out, err := transform(pod)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(out.(*corev1.Pod).ManagedFields).To(HaveLen(1))
	})
}
