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

package predicates

import (
	"slices"
	"testing"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

var ready, released = string(conditions.TypeReady), string(dpuservicev1.ResourceReleased)

// testStatus returns an entry status with spec hash and the given conditions set to true.
func testStatus(hash string, conds ...string) dpuservicev1.InterfaceEntryStatus {
	s := dpuservicev1.InterfaceEntryStatus{Name: "ns_set", ObservedSpecHash: hash}
	for _, c := range conds {
		s.Conditions = append(s.Conditions, metav1.Condition{Type: c, Status: metav1.ConditionTrue})
	}
	return s
}

// testNSI returns an NSI with generation and the given entry statuses.
func testNSI(generation int64, statuses ...dpuservicev1.InterfaceEntryStatus) *dpuservicev1.NodeServiceInterfaces {
	return &dpuservicev1.NodeServiceInterfaces{
		ObjectMeta: metav1.ObjectMeta{Generation: generation},
		Status:     dpuservicev1.NodeServiceInterfacesStatus{InterfaceStatuses: statuses},
	}
}

func TestNSIReleasedPredicate(t *testing.T) {
	status, nsi := testStatus, testNSI
	tests := []struct {
		name     string
		old, new *dpuservicev1.NodeServiceInterfaces
		want     bool
	}{
		{name: "spec change", old: nsi(1), new: nsi(2), want: false},
		{name: "entry becomes ready", old: nsi(1, status("h1")), new: nsi(1, status("h1", ready)), want: false},
		{name: "entry is released", old: nsi(1, status("h1", ready)), new: nsi(1, status("h1", released)), want: true},
		{name: "new entry status already released", old: nsi(1), new: nsi(1, status("h1", released)), want: true},
		{name: "released for a new hash", old: nsi(1, status("h1", released)), new: nsi(1, status("h2", released)), want: true},
		{name: "still released", old: nsi(1, status("h1", released)), new: nsi(1, status("h1", released)), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := (NSIReleasedPredicate{}).Update(event.UpdateEvent{ObjectOld: tt.old, ObjectNew: tt.new}); got != tt.want {
				t.Errorf("Update() = %v, want %v", got, tt.want)
			}
		})
	}

	if (NSIReleasedPredicate{}).Create(event.CreateEvent{Object: nsi(1)}) {
		t.Error("Create() = true, want false")
	}
	if !(NSIReleasedPredicate{}).Delete(event.DeleteEvent{Object: nsi(1)}) {
		t.Error("Delete() = false, want true")
	}
}

func TestNSIsFromUpdate(t *testing.T) {
	oldNSI, newNSI := testNSI(1), testNSI(2)
	if gotOld, gotNew, ok := NSIsFromUpdate(event.UpdateEvent{ObjectOld: oldNSI, ObjectNew: newNSI}); !ok || gotOld != oldNSI || gotNew != newNSI {
		t.Errorf("NSIsFromUpdate() = %v, %v, %v, want both NSIs and true", gotOld, gotNew, ok)
	}
	if _, _, ok := NSIsFromUpdate(event.UpdateEvent{ObjectOld: oldNSI, ObjectNew: &dpuservicev1.ServiceInterfaceSet{}}); ok {
		t.Error("NSIsFromUpdate() ok = true for another type, want false")
	}
}

func TestServiceInterfaceSetEntriesChangedPredicate(t *testing.T) {
	set := func(change func(*dpuservicev1.ServiceInterfaceSet)) *dpuservicev1.ServiceInterfaceSet {
		s := &dpuservicev1.ServiceInterfaceSet{ObjectMeta: metav1.ObjectMeta{Generation: 1}}
		change(s)
		return s
	}
	unchanged := func(*dpuservicev1.ServiceInterfaceSet) {}

	tests := []struct {
		name   string
		change func(*dpuservicev1.ServiceInterfaceSet)
		want   bool
	}{
		{name: "nothing changed", change: unchanged, want: false},
		{name: "status changed", change: func(s *dpuservicev1.ServiceInterfaceSet) { s.Status.ObservedGeneration = 1 }, want: false},
		{name: "spec changed", change: func(s *dpuservicev1.ServiceInterfaceSet) { s.Generation = 2 }, want: true},
		{name: "labels changed", change: func(s *dpuservicev1.ServiceInterfaceSet) { s.Labels = map[string]string{"a": "b"} }, want: true},
		{name: "annotations changed", change: func(s *dpuservicev1.ServiceInterfaceSet) { s.Annotations = map[string]string{"a": "b"} }, want: true},
		{name: "finalizers changed", change: func(s *dpuservicev1.ServiceInterfaceSet) { s.Finalizers = []string{"a"} }, want: true},
		{name: "deletion started", change: func(s *dpuservicev1.ServiceInterfaceSet) { s.DeletionTimestamp = ptr.To(metav1.Now()) }, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := event.UpdateEvent{ObjectOld: set(unchanged), ObjectNew: set(tt.change)}
			if got := ServiceInterfaceSetEntriesChangedPredicate().Update(e); got != tt.want {
				t.Errorf("Update() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestChangedNSIEntries(t *testing.T) {
	entry := func(name, interfaceType string) dpuservicev1.InterfaceEntry {
		return dpuservicev1.InterfaceEntry{Name: name, InterfaceType: interfaceType}
	}
	status := func(name, hash string, conds ...string) dpuservicev1.InterfaceEntryStatus {
		s := dpuservicev1.InterfaceEntryStatus{Name: name, ObservedSpecHash: hash}
		for _, c := range conds {
			s.Conditions = append(s.Conditions, metav1.Condition{Type: c, Status: metav1.ConditionTrue})
		}
		return s
	}
	nsi := func(generation int64, entries []dpuservicev1.InterfaceEntry, statuses ...dpuservicev1.InterfaceEntryStatus) *dpuservicev1.NodeServiceInterfaces {
		return &dpuservicev1.NodeServiceInterfaces{
			ObjectMeta: metav1.ObjectMeta{Generation: generation},
			Spec:       dpuservicev1.NodeServiceInterfacesSpec{Interfaces: entries},
			Status:     dpuservicev1.NodeServiceInterfacesStatus{InterfaceStatuses: statuses},
		}
	}
	ab := []dpuservicev1.InterfaceEntry{entry("ns_a", "pf"), entry("ns_b", "pf")}

	tests := []struct {
		name     string
		old, new *dpuservicev1.NodeServiceInterfaces
		want     []string
	}{
		{name: "nothing changed", old: nsi(1, ab, status("ns_a", "h1", ready)), new: nsi(1, ab, status("ns_a", "h1", ready))},
		{name: "entry added", old: nsi(1, ab[:1]), new: nsi(2, ab), want: []string{"ns_b"}},
		{name: "entry removed", old: nsi(1, ab), new: nsi(2, ab[1:]), want: []string{"ns_a"}},
		{
			name: "entry changed",
			old:  nsi(1, ab),
			new:  nsi(2, []dpuservicev1.InterfaceEntry{entry("ns_a", "pf"), entry("ns_b", "vf")}),
			want: []string{"ns_b"},
		},
		{name: "entry becomes ready", old: nsi(1, ab, status("ns_a", "h1"), status("ns_b", "h1")), new: nsi(1, ab, status("ns_a", "h1"), status("ns_b", "h1", ready)), want: []string{"ns_b"}},
		{name: "entry observed a new hash", old: nsi(1, ab, status("ns_a", "h1")), new: nsi(1, ab, status("ns_a", "h2")), want: []string{"ns_a"}},
		{name: "entry is released", old: nsi(1, ab, status("ns_a", "h1")), new: nsi(1, ab, status("ns_a", "h1", released))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ChangedNSIEntries(tt.old, tt.new); !slices.Equal(got, tt.want) {
				t.Errorf("ChangedNSIEntries() = %v, want %v", got, tt.want)
			}
			if got := (NSIPredicate{}).Update(event.UpdateEvent{ObjectOld: tt.old, ObjectNew: tt.new}); got != (len(tt.want) > 0) {
				t.Errorf("NSIPredicate.Update() = %v, want %v", got, len(tt.want) > 0)
			}
		})
	}
}

// TestNSIPredicateUpdateRepresentorPresent checks that the ServiceInterfaceSet is reconciled when the
// RepresentorPresent condition of an entry changes while its Ready condition stays the same.
func TestNSIPredicateUpdateRepresentorPresent(t *testing.T) {
	ready := metav1.Condition{Type: string(conditions.TypeReady), Status: metav1.ConditionTrue, Reason: string(conditions.ReasonSuccess)}
	representorPresent := func(status metav1.ConditionStatus, reason conditions.ConditionReason, message string) metav1.Condition {
		return metav1.Condition{Type: string(dpuservicev1.RepresentorPresent), Status: status, Reason: string(reason), Message: message}
	}
	nsi := func(conds ...metav1.Condition) *dpuservicev1.NodeServiceInterfaces {
		return &dpuservicev1.NodeServiceInterfaces{
			Status: dpuservicev1.NodeServiceInterfacesStatus{
				InterfaceStatuses: []dpuservicev1.InterfaceEntryStatus{{Name: "entry", ObservedSpecHash: "hash", Conditions: conds}},
			},
		}
	}

	missing := representorPresent(metav1.ConditionFalse, conditions.ReasonPending, "missing")
	failed := representorPresent(metav1.ConditionFalse, conditions.ReasonError, "failed")
	present := representorPresent(metav1.ConditionTrue, conditions.ReasonSuccess, "")

	tests := []struct {
		name     string
		old, new *dpuservicev1.NodeServiceInterfaces
		want     bool
	}{
		{name: "condition unchanged", old: nsi(ready, missing), new: nsi(ready, missing), want: false},
		{
			name: "only the message changed",
			old:  nsi(ready, missing),
			new:  nsi(ready, representorPresent(metav1.ConditionFalse, conditions.ReasonPending, "still missing")),
			want: false,
		},
		{name: "condition added", old: nsi(ready), new: nsi(ready, present), want: true},
		{name: "condition removed", old: nsi(ready, present), new: nsi(ready), want: true},
		{name: "status changed", old: nsi(ready, missing), new: nsi(ready, present), want: true},
		{name: "reason changed", old: nsi(ready, missing), new: nsi(ready, failed), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(NSIPredicate{}.Update(event.UpdateEvent{ObjectOld: tt.old, ObjectNew: tt.new})).To(Equal(tt.want))
		})
	}
}
