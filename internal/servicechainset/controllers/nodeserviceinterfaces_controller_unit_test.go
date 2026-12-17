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
	"fmt"
	"testing"
	"time"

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

func TestSlicesToSync(t *testing.T) {
	slice := func(name, nsiType string, entries ...string) dpuservicev1.NodeServiceInterfaces {
		nsi := dpuservicev1.NodeServiceInterfaces{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       dpuservicev1.NodeServiceInterfacesSpec{Type: nsiType},
		}
		for _, e := range entries {
			nsi.Spec.Interfaces = append(nsi.Spec.Interfaces, dpuservicev1.InterfaceEntry{Name: e})
		}
		return nsi
	}
	deleting := func(nsi dpuservicev1.NodeServiceInterfaces) dpuservicev1.NodeServiceInterfaces {
		nsi.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		nsi.Finalizers = []string{dpuservicev1.NodeServiceInterfacesFinalizer}
		return nsi
	}
	names := func(byType map[string][]dpuservicev1.NodeServiceInterfaces) map[string][]string {
		out := map[string][]string{}
		for nsiType, nsis := range byType {
			out[nsiType] = []string{}
			for _, nsi := range nsis {
				out[nsiType] = append(out[nsiType], nsi.Name)
			}
		}
		return out
	}
	desired := map[string]map[string]dpuservicev1.InterfaceEntry{dpuservicev1.NSITypeSFC: {}}

	t.Run("a desired type without a slice gets none", func(t *testing.T) {
		NewWithT(t).Expect(names(slicesToSync(desired, nil))).To(Equal(map[string][]string{dpuservicev1.NSITypeSFC: {}}))
	})

	t.Run("a slice the controller deleted is left out", func(t *testing.T) {
		nsis := []dpuservicev1.NodeServiceInterfaces{slice("live", dpuservicev1.NSITypeSFC, "ns_a"), deleting(slice("empty", dpuservicev1.NSITypeSFC))}
		NewWithT(t).Expect(names(slicesToSync(desired, nsis))).To(Equal(map[string][]string{dpuservicev1.NSITypeSFC: {"live"}}))
	})

	t.Run("a type waits while a slice deleted by others holds entries", func(t *testing.T) {
		nsis := []dpuservicev1.NodeServiceInterfaces{
			slice("live", dpuservicev1.NSITypeSFC, "ns_a"),
			deleting(slice("deleted", dpuservicev1.NSITypeSFC, "ns_b")),
			slice("other", "other-type", "ns_c"),
		}
		NewWithT(t).Expect(names(slicesToSync(desired, nsis))).To(Equal(map[string][]string{"other-type": {"other"}}))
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

func testSlice(name string, entries int, age time.Duration) dpuservicev1.NodeServiceInterfaces {
	nsi := dpuservicev1.NodeServiceInterfaces{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			CreationTimestamp: metav1.NewTime(time.Unix(1_000_000, 0).Add(-age)),
		},
		Spec: dpuservicev1.NodeServiceInterfacesSpec{Node: "node1", Type: dpuservicev1.NSITypeSFC},
	}
	for i := range entries {
		nsi.Spec.Interfaces = append(nsi.Spec.Interfaces, dpuservicev1.InterfaceEntry{Name: fmt.Sprintf("ns_%s-%d", name, i)})
	}
	return nsi
}

func TestPlanNSISlices(t *testing.T) {
	entry := func(name string) dpuservicev1.InterfaceEntry {
		e := testInterfaceEntry()
		e.Name = name
		return e
	}
	terminating := func(e dpuservicev1.InterfaceEntry) dpuservicev1.InterfaceEntry {
		e.Terminating = true
		return e
	}
	slice := func(name string, age time.Duration, entries ...dpuservicev1.InterfaceEntry) dpuservicev1.NodeServiceInterfaces {
		nsi := testSlice(name, 0, age)
		nsi.Spec.Interfaces = entries
		return nsi
	}
	// withCondition marks entryName in nsi with a fresh condition, as sfc-controller does.
	withCondition := func(nsi dpuservicev1.NodeServiceInterfaces, entryName string, condType conditions.ConditionType) dpuservicev1.NodeServiceInterfaces {
		for i := range nsi.Spec.Interfaces {
			if nsi.Spec.Interfaces[i].Name != entryName {
				continue
			}
			status := dpuservicev1.InterfaceEntryStatus{
				Name:       entryName,
				Conditions: []metav1.Condition{{Type: string(condType), Status: metav1.ConditionTrue, Reason: "Success"}},
			}
			status.SetObservedSpecHash(&nsi.Spec.Interfaces[i])
			nsi.Status.InterfaceStatuses = append(nsi.Status.InterfaceStatuses, status)
		}
		return nsi
	}
	entries := func(prefix string, n int) []dpuservicev1.InterfaceEntry {
		list := make([]dpuservicev1.InterfaceEntry, 0, n)
		for i := range n {
			list = append(list, entry(fmt.Sprintf("%s_%03d", prefix, i)))
		}
		return list
	}
	desiredOf := func(lists ...[]dpuservicev1.InterfaceEntry) map[string]dpuservicev1.InterfaceEntry {
		desired := map[string]dpuservicev1.InterfaceEntry{}
		for _, list := range lists {
			for _, e := range list {
				desired[e.Name] = e
			}
		}
		return desired
	}
	relabeled := entry("ns_a")
	relabeled.Labels = map[string]string{"a": "2"}

	tests := []struct {
		name    string
		current []dpuservicev1.NodeServiceInterfaces
		desired map[string]dpuservicev1.InterfaceEntry
		// wantUpdated maps the updated slices to their new entries, written as name or name(terminating).
		wantUpdated map[string][]string
		wantDeleted []string
		// wantCreated holds the number of entries of each new slice.
		wantCreated []int
	}{
		{
			name:    "nothing to change, nothing to write",
			current: []dpuservicev1.NodeServiceInterfaces{slice("a", 0, entry("ns_a"))},
			desired: desiredOf([]dpuservicev1.InterfaceEntry{entry("ns_a")}),
		},
		{
			name:        "a new entry goes into the oldest slice with room",
			current:     []dpuservicev1.NodeServiceInterfaces{slice("newer", time.Hour, entry("ns_a")), slice("older", 2*time.Hour, entry("ns_b")), slice("full", 3*time.Hour, entries("full", nsiMaxEntries)...)},
			desired:     desiredOf(entries("full", nsiMaxEntries), []dpuservicev1.InterfaceEntry{entry("ns_a"), entry("ns_b"), entry("ns_new")}),
			wantUpdated: map[string][]string{"older": {"ns_b", "ns_new"}},
		},
		{
			name:        "a new entry goes into a slice written anyway before an older unchanged one",
			current:     []dpuservicev1.NodeServiceInterfaces{slice("newer", time.Hour, entry("ns_a")), slice("older", 2*time.Hour, entry("ns_b"))},
			desired:     desiredOf([]dpuservicev1.InterfaceEntry{relabeled, entry("ns_b"), entry("ns_new")}),
			wantUpdated: map[string][]string{"newer": {"ns_a", "ns_new"}},
		},
		{
			name:        "a slice above the cap from an older release keeps its entries and takes no new one",
			current:     []dpuservicev1.NodeServiceInterfaces{slice("legacy", time.Hour, entries("old", nsiMaxEntries+10)...)},
			desired:     desiredOf(entries("old", nsiMaxEntries+10), []dpuservicev1.InterfaceEntry{entry("ns_new")}),
			wantCreated: []int{1},
		},
		{
			name:        "new entries beyond the cap go into new slices",
			desired:     desiredOf(entries("new", 2*nsiMaxEntries+2)),
			wantCreated: []int{nsiMaxEntries, nsiMaxEntries, 2},
		},
		{
			name:        "a changed entry is updated in place",
			current:     []dpuservicev1.NodeServiceInterfaces{slice("a", 0, entry("ns_a"))},
			desired:     desiredOf([]dpuservicev1.InterfaceEntry{relabeled}),
			wantUpdated: map[string][]string{"a": {"ns_a"}},
		},
		{
			name:        "an entry not desired anymore is marked Terminating",
			current:     []dpuservicev1.NodeServiceInterfaces{slice("a", 0, entry("ns_a"), entry("ns_b"))},
			desired:     desiredOf([]dpuservicev1.InterfaceEntry{entry("ns_b")}),
			wantUpdated: map[string][]string{"a": {"ns_a(terminating)", "ns_b"}},
		},
		{
			name:    "a Terminating entry waits for its release",
			current: []dpuservicev1.NodeServiceInterfaces{slice("a", 0, terminating(entry("ns_a")))},
		},
		{
			name:        "a released entry is removed and the empty slice deleted",
			current:     []dpuservicev1.NodeServiceInterfaces{withCondition(slice("a", 0, terminating(entry("ns_a"))), "ns_a", dpuservicev1.ResourceReleased)},
			wantDeleted: []string{"a"},
		},
		{
			name:        "a Terminating entry desired again is revived",
			current:     []dpuservicev1.NodeServiceInterfaces{slice("a", 0, terminating(entry("ns_a")))},
			desired:     desiredOf([]dpuservicev1.InterfaceEntry{entry("ns_a")}),
			wantUpdated: map[string][]string{"a": {"ns_a"}},
		},
		{
			name: "a Ready copy of a duplicate is kept",
			current: []dpuservicev1.NodeServiceInterfaces{
				slice("older", 2*time.Hour, entry("ns_a"), entry("ns_b")),
				withCondition(slice("newer", time.Hour, entry("ns_a"), entry("ns_c")), "ns_a", conditions.TypeReady),
			},
			desired:     desiredOf([]dpuservicev1.InterfaceEntry{entry("ns_a"), entry("ns_b"), entry("ns_c")}),
			wantUpdated: map[string][]string{"older": {"ns_b"}},
		},
		{
			name: "the oldest copy of a duplicate is kept and a slice left empty deleted",
			current: []dpuservicev1.NodeServiceInterfaces{
				slice("newer", time.Hour, entry("ns_a")),
				slice("older", 2*time.Hour, entry("ns_a")),
			},
			desired:     desiredOf([]dpuservicev1.InterfaceEntry{entry("ns_a")}),
			wantDeleted: []string{"newer"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			plan := planNSISlices(tt.current, tt.desired)

			updated := map[string][]string{}
			for _, nsi := range plan.updated {
				for _, e := range nsi.Spec.Interfaces {
					name := e.Name
					if e.Terminating {
						name += "(terminating)"
					}
					updated[nsi.Name] = append(updated[nsi.Name], name)
				}
			}
			if tt.wantUpdated == nil {
				g.Expect(updated).To(BeEmpty())
			} else {
				g.Expect(updated).To(Equal(tt.wantUpdated))
			}

			deleted := make([]string, 0, len(plan.deleted))
			for _, nsi := range plan.deleted {
				deleted = append(deleted, nsi.Name)
			}
			g.Expect(deleted).To(ConsistOf(tt.wantDeleted))

			created := make([]int, 0, len(plan.created))
			for _, list := range plan.created {
				created = append(created, len(list))
			}
			g.Expect(created).To(HaveExactElements(tt.wantCreated))
		})
	}
}
