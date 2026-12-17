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
	"sync"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/internal/servicechainset/predicates"
	"github.com/nvidia/doca-platform/internal/utils"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// nsiDeletionExpected marks a NodeServiceInterfaces the controller deleted and the cache may still hold.
	nsiDeletionExpected int64 = -1

	// nsiStaleCacheRequeue is how long a sync first waits for the cache to catch up with the controller's writes.
	// Every further wait of the same node doubles, up to nsiStaleCacheMaxRequeue.
	nsiStaleCacheRequeue    = 100 * time.Millisecond
	nsiStaleCacheMaxRequeue = 10 * time.Second
)

// generationsBySlice tracks the generations the controller wrote, by NodeServiceInterfaces UID. A value of
// nsiDeletionExpected (-1) indicates that the controller expects this NodeServiceInterfaces to be deleted.
type generationsBySlice map[types.UID]int64

// nsiTracker tracks the NodeServiceInterfaces the controller wrote and their generation, to tell the controller's own
// writes apart from others' and whether the cache already holds them. It is copied from the EndpointSliceTracker of
// the EndpointSlice controller and adjusted:
// https://github.com/kubernetes/kubernetes/blob/eb180eecb22eff4ba46879744d439853c657f74f/staging/src/k8s.io/endpointslice/util/endpointslice_tracker.go
// The slices are tracked per node instead of per Service. Where upstream returns an error for a stale cache, the
// controller requeues the node itself with retryAfter.
type nsiTracker struct {
	// lock protects generationsByNode and backoff.
	lock sync.Mutex
	// generationsByNode tracks the generations of the NodeServiceInterfaces of each node.
	generationsByNode map[string]generationsBySlice
	// backoff spaces the retries of a node whose cached slices miss the controller's writes.
	backoff workqueue.TypedRateLimiter[string]
}

// nsiWriter writes NodeServiceInterfaces and records every write in the tracker.
type nsiWriter struct {
	client  client.Writer
	tracker *nsiTracker
}

// shouldSync returns true if the tracker does not have a generation for the provided NodeServiceInterfaces or it
// differs from the tracked one. Unlike upstream, a lower generation syncs too.
func (t *nsiTracker) shouldSync(nsi *dpuservicev1.NodeServiceInterfaces) bool {
	t.lock.Lock()
	defer t.lock.Unlock()

	gfs, ok := t.generationsForSliceUnsafe(nsi)
	if !ok {
		return true
	}
	g, ok := gfs[nsi.UID]
	return !ok || nsi.Generation != g
}

// staleSlices returns true if the cached NodeServiceInterfaces of node appear to lag behind the controller's writes.
// Specifically, it returns true if any of the following are true:
//  1. One or more of the provided NodeServiceInterfaces have older generations than the corresponding tracked ones.
//  2. The tracker expects one or more of the provided NodeServiceInterfaces to be deleted and they have no deletion
//     timestamp yet. A slice with a deletion timestamp counts as deleted, it only waits for the finalizer of
//     sfc-controller. Once it is gone from the cache, it is dropped from the tracker, and the node with its last
//     slice. Upstream leaves out slices being deleted before this check and keeps their marks.
//  3. The tracker is tracking NodeServiceInterfaces that have not been provided.
func (t *nsiTracker) staleSlices(node string, nsis []dpuservicev1.NodeServiceInterfaces) bool {
	t.lock.Lock()
	defer t.lock.Unlock()

	for uid, generation := range t.generationsByNode[node] {
		var found *dpuservicev1.NodeServiceInterfaces
		for i := range nsis {
			if nsis[i].UID == uid {
				found = &nsis[i]
				break
			}
		}
		switch {
		case generation == nsiDeletionExpected:
			if found != nil && found.DeletionTimestamp.IsZero() {
				return true
			}
			if found == nil {
				delete(t.generationsByNode[node], uid)
			}
		case found == nil || found.Generation < generation:
			return true
		}
	}
	if gfs, ok := t.generationsByNode[node]; ok && len(gfs) == 0 {
		delete(t.generationsByNode, node)
	}
	return false
}

// retryAfter returns how long a sync of node waits for the cache, twice as long after every stale sync in a row.
// A cache far behind would otherwise be polled by every waiting node and fall further behind.
func (t *nsiTracker) retryAfter(node string) time.Duration {
	t.lock.Lock()
	defer t.lock.Unlock()

	if t.backoff == nil {
		t.backoff = workqueue.NewTypedItemExponentialFailureRateLimiter[string](nsiStaleCacheRequeue, nsiStaleCacheMaxRequeue)
	}
	return t.backoff.When(node)
}

// caughtUp resets the wait of node once its cached slices hold the controller's writes.
func (t *nsiTracker) caughtUp(node string) {
	t.lock.Lock()
	defer t.lock.Unlock()

	if t.backoff != nil {
		t.backoff.Forget(node)
	}
}

// update adds or updates the generation in the tracker for the provided NodeServiceInterfaces. Unlike upstream, a
// slice marked deleted stays marked: a write response that arrives after the delete event must not track it again.
func (t *nsiTracker) update(nsi *dpuservicev1.NodeServiceInterfaces) {
	t.lock.Lock()
	defer t.lock.Unlock()

	gfs, ok := t.generationsForSliceUnsafe(nsi)
	if !ok {
		gfs = generationsBySlice{}
		if t.generationsByNode == nil {
			t.generationsByNode = map[string]generationsBySlice{}
		}
		t.generationsByNode[nsi.Spec.Node] = gfs
	}
	if gfs[nsi.UID] == nsiDeletionExpected {
		return
	}
	gfs[nsi.UID] = nsi.Generation
}

// expectDeletion sets the generation to nsiDeletionExpected in the tracker for the provided NodeServiceInterfaces.
func (t *nsiTracker) expectDeletion(nsi *dpuservicev1.NodeServiceInterfaces) {
	t.lock.Lock()
	defer t.lock.Unlock()

	t.expectDeletionUnsafe(nsi)
}

// handleDeletion drops the provided NodeServiceInterfaces from the tracker and returns true if the controller deleted
// it. Its node does not sync again, so nothing else would drop it. A slice deleted by others is marked deleted
// instead, so a write response that arrives after the delete event does not track it again and hold its node back as
// stale forever. Its node syncs, and staleSlices drops the mark. Unlike upstream, an untracked slice returns false,
// so a slice deleted by others after a restart still syncs its node.
func (t *nsiTracker) handleDeletion(nsi *dpuservicev1.NodeServiceInterfaces) bool {
	t.lock.Lock()
	defer t.lock.Unlock()

	gfs, ok := t.generationsForSliceUnsafe(nsi)
	if ok && gfs[nsi.UID] == nsiDeletionExpected {
		delete(gfs, nsi.UID)
		if len(gfs) == 0 {
			delete(t.generationsByNode, nsi.Spec.Node)
		}
		return true
	}
	t.expectDeletionUnsafe(nsi)
	return false
}

// expectDeletionUnsafe sets the generation to nsiDeletionExpected for the provided NodeServiceInterfaces. A lock must
// be applied before calling this function.
func (t *nsiTracker) expectDeletionUnsafe(nsi *dpuservicev1.NodeServiceInterfaces) {
	gfs, ok := t.generationsForSliceUnsafe(nsi)
	if !ok {
		gfs = generationsBySlice{}
		if t.generationsByNode == nil {
			t.generationsByNode = map[string]generationsBySlice{}
		}
		t.generationsByNode[nsi.Spec.Node] = gfs
	}
	gfs[nsi.UID] = nsiDeletionExpected
}

// generationsForSliceUnsafe returns the generations for the node of the provided NodeServiceInterfaces, and a bool
// to indicate if it exists. A lock must be applied before calling this function.
func (t *nsiTracker) generationsForSliceUnsafe(nsi *dpuservicev1.NodeServiceInterfaces) (generationsBySlice, bool) {
	generations, ok := t.generationsByNode[nsi.Spec.Node]
	return generations, ok
}

// create creates nsi and records its generation.
func (w nsiWriter) create(ctx context.Context, nsi *dpuservicev1.NodeServiceInterfaces, opts ...client.CreateOption) error {
	if err := w.client.Create(ctx, nsi, opts...); err != nil {
		return err
	}
	w.tracker.update(nsi)
	return nil
}

// patch patches nsi and records its new generation.
func (w nsiWriter) patch(ctx context.Context, nsi *dpuservicev1.NodeServiceInterfaces, patch client.Patch, opts ...client.PatchOption) error {
	if err := w.client.Patch(ctx, nsi, patch, opts...); err != nil {
		return err
	}
	w.tracker.update(nsi)
	return nil
}

// delete deletes nsi and records that the cache still has to drop it. A slice that is gone already counts as deleted.
func (w nsiWriter) delete(ctx context.Context, nsi *dpuservicev1.NodeServiceInterfaces, opts ...client.DeleteOption) error {
	if err := client.IgnoreNotFound(w.client.Delete(ctx, nsi, opts...)); err != nil {
		return err
	}
	w.tracker.expectDeletion(nsi)
	return nil
}

// nsiWatch returns the handler and the predicate of the NodeServiceInterfaces watch. The predicate passes released
// entries and changes by others, for example a slice edited by hand, but not the controller's own writes. The handler
// syncs the node through batch and marks a deleted slice in the tracker: the delete event is the proof that the
// deletion reached the cache. The controller's own deletions do not sync the node again.
func (r *NodeServiceInterfacesReconciler) nsiWatch(batch *requestBatcher) (handler.EventHandler, predicate.Predicate) {
	batchEventHandler := batch.eventHandler(nsiToNode)
	nsiHandler := handler.Funcs{
		CreateFunc: batchEventHandler.Create,
		UpdateFunc: batchEventHandler.Update,
		DeleteFunc: func(ctx context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			if nsi, ok := e.Object.(*dpuservicev1.NodeServiceInterfaces); ok && r.tracker.handleDeletion(nsi) {
				return
			}
			batchEventHandler.Delete(ctx, e, q)
		},
	}

	notOwnWrite := func(obj client.Object) bool {
		nsi, ok := obj.(*dpuservicev1.NodeServiceInterfaces)
		return !ok || r.tracker.shouldSync(nsi)
	}
	changedByOthers := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return notOwnWrite(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() && notOwnWrite(e.ObjectNew)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
	return nsiHandler, predicate.Or[client.Object](predicates.NSIReleasedPredicate{}, changedByOthers)
}

// cachedNodeNSIs lists the slices of node from the cache. While the cache misses one of the controller's own writes,
// it returns how long to wait instead, the watch event will be there shortly.
func (r *NodeServiceInterfacesReconciler) cachedNodeNSIs(ctx context.Context, node string) ([]dpuservicev1.NodeServiceInterfaces, time.Duration, error) {
	list := &dpuservicev1.NodeServiceInterfacesList{}
	if err := r.List(ctx, list,
		client.InNamespace(utils.NSIObjectsNamespace),
		client.MatchingFields{utils.NSINodeFieldKey: node},
	); err != nil {
		return nil, 0, fmt.Errorf("list NodeServiceInterfaces of node %s: %w", node, err)
	}
	if r.tracker.staleSlices(node, list.Items) {
		return nil, r.tracker.retryAfter(node), nil
	}
	r.tracker.caughtUp(node)
	return list.Items, 0, nil
}

// nsiWriter returns the writer all NodeServiceInterfaces writes of the controller go through.
func (r *NodeServiceInterfacesReconciler) nsiWriter() nsiWriter {
	return nsiWriter{client: r.Client, tracker: &r.tracker}
}
