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
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const testEntryBatchPeriod = 50 * time.Millisecond

// expectQueued takes the only request of q and fails unless it is want.
func expectQueued(g Gomega, q workqueue.TypedRateLimitingInterface[reconcile.Request], want reconcile.Request) {
	g.ExpectWithOffset(1, q.Len()).To(Equal(1))
	got, _ := q.Get()
	q.Done(got)
	g.ExpectWithOffset(1, got).To(Equal(want))
}

func TestNSIEntryHandlerDelete(t *testing.T) {
	g := NewWithT(t)
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()

	set := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "a"}}
	h := nsiEntryHandler(func(context.Context, client.Object) []reconcile.Request { return []reconcile.Request{set} }, testEntryBatchPeriod)
	// The slices of many nodes go away together: the first deletion reconciles the set right away, the others once
	// more after the batch period.
	for range 3 {
		h.Delete(context.Background(), event.DeleteEvent{Object: &dpuservicev1.NodeServiceInterfaces{}}, q)
	}
	expectQueued(g, q, set)

	time.Sleep(4 * testEntryBatchPeriod)
	expectQueued(g, q, set)
}

func TestNSIEntryHandlerUpdate(t *testing.T) {
	nsi := func(readySets ...string) *dpuservicev1.NodeServiceInterfaces {
		n := &dpuservicev1.NodeServiceInterfaces{ObjectMeta: metav1.ObjectMeta{Generation: 1}}
		for _, name := range []string{"ns_a", "ns_b", "ns_c"} {
			n.Spec.Interfaces = append(n.Spec.Interfaces, dpuservicev1.InterfaceEntry{Name: name, InterfaceType: "pf"})
			s := dpuservicev1.InterfaceEntryStatus{Name: name, ObservedSpecHash: "h1"}
			for _, r := range readySets {
				if r == name {
					s.Conditions = []metav1.Condition{{Type: string(conditions.TypeReady), Status: metav1.ConditionTrue}}
				}
			}
			n.Status.InterfaceStatuses = append(n.Status.InterfaceStatuses, s)
		}
		return n
	}

	g := NewWithT(t)
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	defer q.ShutDown()

	h := nsiEntryHandler(nil, testEntryBatchPeriod)
	update := event.UpdateEvent{ObjectOld: nsi("ns_a"), ObjectNew: nsi("ns_a", "ns_b")}
	want := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "b"}}

	// Only the set whose entry changed is queued, right away as it was quiet.
	h.Update(context.Background(), update, q)
	expectQueued(g, q, want)

	// A second change within the batch period waits for it.
	h.Update(context.Background(), update, q)
	g.Expect(q.Len()).To(BeZero(), "before the batch period")
	time.Sleep(4 * testEntryBatchPeriod)
	expectQueued(g, q, want)
}
