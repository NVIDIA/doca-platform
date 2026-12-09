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

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestRequestBatcher(t *testing.T) {
	const period = time.Second
	a := reconcile.Request{NamespacedName: types.NamespacedName{Name: "a"}}
	b := reconcile.Request{NamespacedName: types.NamespacedName{Name: "b"}}
	newBatcher := func() (*requestBatcher, *clocktesting.FakePassiveClock) {
		clock := clocktesting.NewFakePassiveClock(time.Now())
		batch := newRequestBatcher(period)
		batch.clock = clock
		return batch, clock
	}

	t.Run("a quiet request is not batched, a repeated one is", func(t *testing.T) {
		g := NewWithT(t)
		batch, _ := newBatcher()
		g.Expect(batch.batched(a)).To(BeFalse())
		g.Expect(batch.batched(a)).To(BeTrue())
	})

	t.Run("requests are batched apart", func(t *testing.T) {
		g := NewWithT(t)
		batch, _ := newBatcher()
		batch.batched(a)
		g.Expect(batch.batched(b)).To(BeFalse())
	})

	t.Run("a request quiet for a period is not batched again", func(t *testing.T) {
		g := NewWithT(t)
		batch, clock := newBatcher()
		batch.batched(a)
		clock.SetTime(clock.Now().Add(period))
		g.Expect(batch.batched(a)).To(BeFalse())
	})

	t.Run("a request quiet for a period is pruned, a recent one is kept", func(t *testing.T) {
		g := NewWithT(t)
		batch, clock := newBatcher()
		batch.batched(a)
		clock.SetTime(clock.Now().Add(period / 2))
		batch.batched(b)
		clock.SetTime(clock.Now().Add(period / 2))
		g.Expect(batch.batched(b)).To(BeTrue())
		g.Expect(batch.lastEnqueued).To(HaveLen(1))
		g.Expect(batch.lastEnqueued).To(HaveKey(b))
	})

	// byName maps an object to the request of its name.
	byName := func(_ context.Context, obj client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: obj.GetName()}}}
	}
	object := func(name string) client.Object {
		return &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}

	t.Run("an update of one request enqueues it once right away", func(t *testing.T) {
		g := NewWithT(t)
		batch, _ := newBatcher()
		q := &recordingQueue{}
		batch.eventHandler(byName).Update(context.Background(), event.UpdateEvent{ObjectOld: object("a"), ObjectNew: object("a")}, q)
		g.Expect(q.added).To(ConsistOf(a))
		g.Expect(q.addedAfter).To(BeEmpty())
	})

	t.Run("an update enqueues the requests of the old and the new object", func(t *testing.T) {
		g := NewWithT(t)
		batch, _ := newBatcher()
		q := &recordingQueue{}
		batch.eventHandler(byName).Update(context.Background(), event.UpdateEvent{ObjectOld: object("a"), ObjectNew: object("b")}, q)
		g.Expect(q.added).To(ConsistOf(a, b))
		g.Expect(q.addedAfter).To(BeEmpty())
	})
}

// recordingQueue records the requests added right away and after a delay.
type recordingQueue struct {
	workqueue.TypedRateLimitingInterface[reconcile.Request]
	added, addedAfter []reconcile.Request
}

func (q *recordingQueue) Add(req reconcile.Request) { q.added = append(q.added, req) }

func (q *recordingQueue) AddAfter(req reconcile.Request, _ time.Duration) {
	q.addedAfter = append(q.addedAfter, req)
}
