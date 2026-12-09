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
	"sync"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"

	"k8s.io/apimachinery/pkg/types"
)

// generationsBySlice tracks the generations the controller wrote, by NodeServiceInterfaces UID.
type generationsBySlice map[types.UID]int64

// nsiTracker tracks the NodeServiceInterfaces the controller wrote and their generation, to tell the controller's own
// writes apart from others'. It is copied from the EndpointSliceTracker of the EndpointSlice controller and adjusted:
// https://github.com/kubernetes/kubernetes/blob/eb180eecb22eff4ba46879744d439853c657f74f/staging/src/k8s.io/endpointslice/util/endpointslice_tracker.go
// The slices are tracked per node instead of per Service.
type nsiTracker struct {
	// lock protects generationsByNode.
	lock sync.Mutex
	// generationsByNode tracks the generations of the NodeServiceInterfaces of each node.
	generationsByNode map[string]generationsBySlice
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

// update adds or updates the generation in the tracker for the provided NodeServiceInterfaces.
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
	gfs[nsi.UID] = nsi.Generation
}

// handleDeletion removes the generation in the tracker for the provided NodeServiceInterfaces, and the node once it
// has none left. Unlike upstream, it does not report whether the deletion was expected.
func (t *nsiTracker) handleDeletion(nsi *dpuservicev1.NodeServiceInterfaces) {
	t.lock.Lock()
	defer t.lock.Unlock()

	gfs, ok := t.generationsForSliceUnsafe(nsi)
	if !ok {
		return
	}
	delete(gfs, nsi.UID)
	if len(gfs) == 0 {
		delete(t.generationsByNode, nsi.Spec.Node)
	}
}

// generationsForSliceUnsafe returns the generations for the node of the provided NodeServiceInterfaces, and a bool
// to indicate if it exists. A lock must be applied before calling this function.
func (t *nsiTracker) generationsForSliceUnsafe(nsi *dpuservicev1.NodeServiceInterfaces) (generationsBySlice, bool) {
	generations, ok := t.generationsByNode[nsi.Spec.Node]
	return generations, ok
}
