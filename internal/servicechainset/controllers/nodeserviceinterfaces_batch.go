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
	"slices"
	"sync"
	"time"

	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// requestBatcher enqueues a request right away when it was not enqueued within the last period, so a single change
// is handled without delay. A request enqueued again within the period waits for the period, and the queue keeps it
// only once. So the first change of a burst is reconciled right away, and the rest of the burst is reconciled once, one
// period later.
type requestBatcher struct {
	period time.Duration
	clock  clock.PassiveClock

	// lock protects lastEnqueued and pruned.
	lock sync.Mutex
	// lastEnqueued holds when a request was last enqueued. Older requests are dropped by prune.
	lastEnqueued map[reconcile.Request]time.Time
	pruned       time.Time
}

// newRequestBatcher returns a requestBatcher that batches the requests enqueued within period.
func newRequestBatcher(period time.Duration) *requestBatcher {
	return &requestBatcher{
		period:       period,
		clock:        clock.RealClock{},
		lastEnqueued: map[reconcile.Request]time.Time{},
	}
}

// eventHandler enqueues the requests mapFn returns for the objects of an event.
func (b *requestBatcher) eventHandler(mapFn handler.MapFunc) handler.EventHandler {
	addAll := func(q workqueue.TypedRateLimitingInterface[reconcile.Request], reqs []reconcile.Request) {
		for _, req := range reqs {
			b.add(q, req)
		}
	}
	return handler.Funcs{
		CreateFunc: func(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			addAll(q, mapFn(ctx, e.Object))
		},
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			// A request of both the old and the new object is one change, enqueued twice it would count as a burst.
			reqs := mapFn(ctx, e.ObjectNew)
			for _, req := range mapFn(ctx, e.ObjectOld) {
				if !slices.Contains(reqs, req) {
					reqs = append(reqs, req)
				}
			}
			addAll(q, reqs)
		},
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			addAll(q, mapFn(ctx, e.Object))
		},
	}
}

// add enqueues req right away if it was quiet for a period, and after the period otherwise.
func (b *requestBatcher) add(q workqueue.TypedRateLimitingInterface[reconcile.Request], req reconcile.Request) {
	if b.batched(req) {
		// The queue keeps the earliest time of a request, later changes do not postpone it.
		q.AddAfter(req, b.period)
		return
	}
	q.Add(req)
}

// batched records that req is enqueued now and reports whether it was enqueued within the last period.
func (b *requestBatcher) batched(req reconcile.Request) bool {
	b.lock.Lock()
	defer b.lock.Unlock()

	now := b.clock.Now()
	b.prune(now)
	last, ok := b.lastEnqueued[req]
	b.lastEnqueued[req] = now
	return ok && now.Sub(last) < b.period
}

// prune drops the requests last enqueued a period or more ago. They give the same answer as a request never
// enqueued, so the map holds at most the requests of the last two periods instead of every node ever seen. It runs
// at most once per period. The lock must be held.
func (b *requestBatcher) prune(now time.Time) {
	if now.Sub(b.pruned) < b.period {
		return
	}
	for req, last := range b.lastEnqueued {
		if now.Sub(last) >= b.period {
			delete(b.lastEnqueued, req)
		}
	}
	b.pruned = now
}
