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

package utils

import (
	"slices"
	"testing"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// nsiSlice builds a slice created at created with the given entries, Ready when ready is true.
func nsiSlice(name string, created time.Time, ready bool, entries ...dpuservicev1.InterfaceEntry) *dpuservicev1.NodeServiceInterfaces {
	nsi := nsiObject(name, dpuservicev1.NSITypeSFC, entries...)
	nsi.CreationTimestamp = metav1.NewTime(created)
	status := metav1.ConditionFalse
	if ready {
		status = metav1.ConditionTrue
	}
	for i := range entries {
		entryStatus := dpuservicev1.InterfaceEntryStatus{
			Name:       entries[i].Name,
			Conditions: []metav1.Condition{{Type: string(conditions.TypeReady), Status: status, Reason: "Test"}},
		}
		entryStatus.SetObservedSpecHash(&entries[i])
		nsi.Status.InterfaceStatuses = append(nsi.Status.InterfaceStatuses, entryStatus)
	}
	return nsi
}

func TestCompareNSIAge(t *testing.T) {
	g := NewWithT(t)
	now := time.Now().Truncate(time.Second)
	newer := nsiSlice("a", now.Add(time.Second), true)
	older := nsiSlice("z", now, true)
	sameSecond := nsiSlice("b", now.Add(time.Second), true)

	ordered := []*dpuservicev1.NodeServiceInterfaces{sameSecond, newer, older}
	slices.SortFunc(ordered, CompareNSIAge)
	g.Expect(ordered).To(Equal([]*dpuservicev1.NodeServiceInterfaces{older, newer, sameSecond}))
}

func TestKeptNSIEntryCopies(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	entry := dpuservicev1.InterfaceEntry{Name: "ns_a"}
	other := dpuservicev1.InterfaceEntry{Name: "ns_b"}

	tests := []struct {
		name    string
		ordered func() []*dpuservicev1.NodeServiceInterfaces
		want    int
	}{
		{
			name: "keeps the oldest copy when no copy is Ready",
			ordered: func() []*dpuservicev1.NodeServiceInterfaces {
				return []*dpuservicev1.NodeServiceInterfaces{
					nsiSlice("old", now, false, entry), nsiSlice("new", now.Add(time.Second), false, entry),
				}
			},
			want: 0,
		},
		{
			name: "keeps the oldest Ready copy",
			ordered: func() []*dpuservicev1.NodeServiceInterfaces {
				return []*dpuservicev1.NodeServiceInterfaces{
					nsiSlice("old", now, false, entry),
					nsiSlice("mid", now.Add(time.Second), true, entry),
					nsiSlice("new", now.Add(2*time.Second), true, entry),
				}
			},
			want: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ordered := tt.ordered()
			kept := KeptNSIEntryCopies(ordered)
			g.Expect(kept).To(HaveLen(1))
			g.Expect(kept["ns_a"]).To(BeIdenticalTo(ordered[tt.want]))
		})
	}

	t.Run("keeps every unique entry in its own slice", func(t *testing.T) {
		g := NewWithT(t)
		first, second := nsiSlice("first", now, true, entry), nsiSlice("second", now, true, other)
		kept := KeptNSIEntryCopies([]*dpuservicev1.NodeServiceInterfaces{first, second})
		g.Expect(kept).To(HaveLen(2))
		g.Expect(kept["ns_a"]).To(BeIdenticalTo(first))
		g.Expect(kept["ns_b"]).To(BeIdenticalTo(second))
	})

	t.Run("returns an empty map without slices", func(t *testing.T) {
		NewWithT(t).Expect(KeptNSIEntryCopies(nil)).To(BeEmpty())
	})
}

func TestUniqueNSIEntries(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	entryA := dpuservicev1.InterfaceEntry{Name: "ns_a"}
	entryB := dpuservicev1.InterfaceEntry{Name: "ns_b"}
	deleting := func(nsi *dpuservicev1.NodeServiceInterfaces) *dpuservicev1.NodeServiceInterfaces {
		nsi.DeletionTimestamp = &metav1.Time{Time: now}
		return nsi
	}
	ofType := func(nsiType string, nsi *dpuservicev1.NodeServiceInterfaces) *dpuservicev1.NodeServiceInterfaces {
		nsi.Spec.Type = nsiType
		return nsi
	}

	tests := []struct {
		name string
		nsis []*dpuservicev1.NodeServiceInterfaces
		// want lists the yielded pairs in order, as "<slice>/<entry>".
		want []string
	}{
		{name: "yields nothing without slices"},
		{
			name: "yields every entry of one slice with the slice",
			nsis: []*dpuservicev1.NodeServiceInterfaces{nsiSlice("one", now, false, entryA, entryB)},
			want: []string{"one/ns_a", "one/ns_b"},
		},
		{
			name: "yields slices oldest first",
			nsis: []*dpuservicev1.NodeServiceInterfaces{
				nsiSlice("new", now.Add(time.Second), false, entryB), nsiSlice("old", now, false, entryA),
			},
			want: []string{"old/ns_a", "new/ns_b"},
		},
		{
			name: "a duplicate yields only the oldest Ready copy",
			nsis: []*dpuservicev1.NodeServiceInterfaces{
				nsiSlice("old", now, false, entryA, entryB), nsiSlice("new", now.Add(time.Second), true, entryA),
			},
			want: []string{"old/ns_b", "new/ns_a"},
		},
		{
			name: "a duplicate without a Ready copy yields the oldest",
			nsis: []*dpuservicev1.NodeServiceInterfaces{
				nsiSlice("new", now.Add(time.Second), false, entryA), nsiSlice("old", now, false, entryA),
			},
			want: []string{"old/ns_a"},
		},
		{
			name: "leaves out slices being deleted, even with a Ready copy",
			nsis: []*dpuservicev1.NodeServiceInterfaces{
				deleting(nsiSlice("deleting", now, true, entryA, entryB)), nsiSlice("live", now.Add(time.Second), false, entryA),
			},
			want: []string{"live/ns_a"},
		},
		{
			name: "keeps the same name in each type, types in order",
			nsis: []*dpuservicev1.NodeServiceInterfaces{
				ofType("vpc", nsiSlice("vpc", now, false, entryA)), nsiSlice("sfc", now, false, entryA),
			},
			want: []string{"sfc/ns_a", "vpc/ns_a"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			nsis := make([]dpuservicev1.NodeServiceInterfaces, 0, len(tt.nsis))
			for _, nsi := range tt.nsis {
				nsis = append(nsis, *nsi)
			}
			var got []string
			for nsi, entry := range UniqueNSIEntries(nsis) {
				got = append(got, nsi.Name+"/"+entry.Name)
			}
			g.Expect(got).To(Equal(tt.want))
		})
	}

	t.Run("stops when the caller stops", func(t *testing.T) {
		g := NewWithT(t)
		var got []string
		for _, entry := range UniqueNSIEntries([]dpuservicev1.NodeServiceInterfaces{*nsiSlice("one", now, false, entryA, entryB)}) {
			got = append(got, entry.Name)
			break
		}
		g.Expect(got).To(Equal([]string{"ns_a"}))
	})
}
