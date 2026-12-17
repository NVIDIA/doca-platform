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
	"testing"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestNSITracker(t *testing.T) {
	slice := func(uid string, gen int64) dpuservicev1.NodeServiceInterfaces {
		return dpuservicev1.NodeServiceInterfaces{
			ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Generation: gen},
			Spec:       dpuservicev1.NodeServiceInterfacesSpec{Node: "node-1"},
		}
	}

	t.Run("a slice nobody wrote syncs", func(t *testing.T) {
		g := NewWithT(t)
		var tr nsiTracker
		a := slice("a", 1)
		g.Expect(tr.shouldSync(&a)).To(BeTrue())
	})

	t.Run("the written generation does not sync, a later one does", func(t *testing.T) {
		g := NewWithT(t)
		var tr nsiTracker
		a := slice("a", 1)
		tr.update(&a)
		g.Expect(tr.shouldSync(&a)).To(BeFalse())
		changed := slice("a", 2)
		g.Expect(tr.shouldSync(&changed)).To(BeTrue())
	})

	t.Run("a deleted slice syncs again", func(t *testing.T) {
		g := NewWithT(t)
		var tr nsiTracker
		a := slice("a", 1)
		tr.update(&a)
		g.Expect(tr.handleDeletion(&a)).To(BeFalse(), "a slice deleted by others was not expected")
		g.Expect(tr.shouldSync(&a)).To(BeTrue())
		g.Expect(tr.staleSlices("node-1", nil)).To(BeFalse())
		g.Expect(tr.generationsByNode).To(BeEmpty(), "the node is dropped with its last slice")
	})

	t.Run("a write response after the delete event does not track the slice again", func(t *testing.T) {
		g := NewWithT(t)
		var tr nsiTracker
		a := slice("a", 1)
		tr.update(&a)
		tr.handleDeletion(&a)
		written := slice("a", 2)
		tr.update(&written)
		g.Expect(tr.staleSlices("node-1", nil)).To(BeFalse())
		g.Expect(tr.generationsByNode).To(BeEmpty())
	})

	t.Run("slices of other nodes are kept apart", func(t *testing.T) {
		g := NewWithT(t)
		var tr nsiTracker
		a := slice("a", 1)
		b := slice("b", 1)
		b.Spec.Node = "node-2"
		tr.update(&a)
		tr.update(&b)
		tr.handleDeletion(&a)
		g.Expect(tr.shouldSync(&b)).To(BeFalse())
	})

	t.Run("an expected deletion drops the slice without a sync", func(t *testing.T) {
		g := NewWithT(t)
		var tr nsiTracker
		a := slice("a", 1)
		tr.expectDeletion(&a)
		g.Expect(tr.handleDeletion(&a)).To(BeTrue())
		g.Expect(tr.generationsByNode).To(BeEmpty(), "a deleted node would never sync to drop it")
		g.Expect(tr.handleDeletion(&a)).To(BeFalse(), "a slice no longer tracked")
	})

	t.Run("nothing written is never stale", func(t *testing.T) {
		var tr nsiTracker
		NewWithT(t).Expect(tr.staleSlices("node-1", nil)).To(BeFalse())
	})

	t.Run("created slice missing from the cache is stale", func(t *testing.T) {
		g := NewWithT(t)
		var tr nsiTracker
		a := slice("a", 1)
		tr.update(&a)
		g.Expect(tr.staleSlices("node-1", nil)).To(BeTrue())
		g.Expect(tr.staleSlices("node-1", []dpuservicev1.NodeServiceInterfaces{a})).To(BeFalse(), "once cached")
		g.Expect(tr.staleSlices("node-2", nil)).To(BeFalse(), "for another node")
	})

	t.Run("cached slice older than the last update is stale", func(t *testing.T) {
		g := NewWithT(t)
		var tr nsiTracker
		a := slice("a", 3)
		tr.update(&a)
		g.Expect(tr.staleSlices("node-1", []dpuservicev1.NodeServiceInterfaces{slice("a", 2)})).To(BeTrue())
		g.Expect(tr.staleSlices("node-1", []dpuservicev1.NodeServiceInterfaces{slice("a", 4)})).To(BeFalse(), "for a newer generation")
	})

	t.Run("deleted slice still in the cache is stale", func(t *testing.T) {
		g := NewWithT(t)
		var tr nsiTracker
		a := slice("a", 1)
		tr.expectDeletion(&a)
		g.Expect(tr.staleSlices("node-1", []dpuservicev1.NodeServiceInterfaces{a})).To(BeTrue())
		g.Expect(tr.staleSlices("node-1", nil)).To(BeFalse(), "once gone")
	})

	t.Run("deleted slice held by a finalizer is not stale", func(t *testing.T) {
		g := NewWithT(t)
		var tr nsiTracker
		a := slice("a", 1)
		tr.expectDeletion(&a)
		deleting := slice("a", 1)
		deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		deleting.Finalizers = []string{dpuservicev1.NodeServiceInterfacesFinalizer}
		g.Expect(tr.staleSlices("node-1", []dpuservicev1.NodeServiceInterfaces{deleting})).To(BeFalse())
		g.Expect(tr.shouldSync(&a)).To(BeTrue(), "a deleted slice syncs")
	})

	t.Run("retries of a stale node back off until it caught up", func(t *testing.T) {
		g := NewWithT(t)
		var tr nsiTracker
		tr.caughtUp("node-1")
		want := nsiStaleCacheRequeue
		for range 3 {
			g.Expect(tr.retryAfter("node-1")).To(Equal(want))
			want *= 2
		}
		g.Expect(tr.retryAfter("node-2")).To(Equal(nsiStaleCacheRequeue), "for another node")
		for range 20 {
			tr.retryAfter("node-1")
		}
		g.Expect(tr.retryAfter("node-1")).To(Equal(nsiStaleCacheMaxRequeue), "capped")
		tr.caughtUp("node-1")
		g.Expect(tr.retryAfter("node-1")).To(Equal(nsiStaleCacheRequeue), "after caughtUp")
	})
}
