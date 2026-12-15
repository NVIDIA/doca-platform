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

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// NSIPredicate fires only on NSI changes the ServiceInterfaceSet
// reconciler needs to act on, avoiding spurious reconciles for unrelated changes.
//
// It fires on UPDATE when:
//   - spec changed (entries added, removed, or modified by any manager)
//   - any status.interfaceStatuses entry Ready condition changed
//     (downstream reconcilers update SIS readiness from NSI entry status)
//   - any status.interfaceStatuses entry RepresentorPresent condition changed
//     (the SIS reports it in its RepresentorsPresent condition)
//   - any status.interfaceStatuses entry ObservedSpecHash changed
//     (entry status was re-reconciled against a new entry spec)
//
// A released entry is removed by the NodeServiceInterfaces controller, which the spec change above covers.
//
// It always fires on Create and Delete.
type NSIPredicate struct {
	predicate.Funcs
}

func (NSIPredicate) Update(e event.UpdateEvent) bool {
	oldNSI, newNSI, ok := NSIsFromUpdate(e)
	if !ok {
		return true
	}
	return len(ChangedNSIEntries(oldNSI, newNSI)) > 0
}

// ChangedNSIEntries returns the names of the entries NSIPredicate fires on, so a handler can enqueue only the sets
// that own them instead of every set with an entry in the slice.
func ChangedNSIEntries(oldNSI, newNSI *dpuservicev1.NodeServiceInterfaces) []string {
	changed := sets.New[string]()
	if oldNSI.GetGeneration() != newNSI.GetGeneration() {
		removed := make(map[string]*dpuservicev1.InterfaceEntry, len(oldNSI.Spec.Interfaces))
		for i := range oldNSI.Spec.Interfaces {
			removed[oldNSI.Spec.Interfaces[i].Name] = &oldNSI.Spec.Interfaces[i]
		}
		for i := range newNSI.Spec.Interfaces {
			entry := &newNSI.Spec.Interfaces[i]
			if old, ok := removed[entry.Name]; !ok || !equality.Semantic.DeepEqual(old, entry) {
				changed.Insert(entry.Name)
			}
			delete(removed, entry.Name)
		}
		for name := range removed {
			changed.Insert(name)
		}
	}

	for _, newStatus := range newNSI.Status.InterfaceStatuses {
		old := findInterfaceEntryStatus(oldNSI, newStatus.Name)
		if nsiEntryReadyChanged(old, &newStatus) || nsiEntryRepresentorPresentChanged(old, &newStatus) ||
			nsiEntrySpecHashChanged(old, &newStatus) {
			changed.Insert(newStatus.Name)
		}
	}
	return sets.List(changed)
}

// NSIReleasedPredicate fires on the NSI status changes the NodeServiceInterfaces controller has to act on: an entry
// was released, or a slice was deleted. Ready changes would only sync the node again for nothing. The controller
// covers spec changes by others with its own predicate.
type NSIReleasedPredicate struct {
	predicate.Funcs
}

// Create skips new slices, the controller created them itself.
func (NSIReleasedPredicate) Create(event.CreateEvent) bool { return false }

// Update fires when an entry reports ResourceReleased=True for the first time or for a new spec hash.
func (NSIReleasedPredicate) Update(e event.UpdateEvent) bool {
	oldNSI, newNSI, ok := NSIsFromUpdate(e)
	if !ok {
		return true
	}
	for _, newStatus := range newNSI.Status.InterfaceStatuses {
		if !meta.IsStatusConditionTrue(newStatus.Conditions, string(dpuservicev1.ResourceReleased)) {
			continue
		}
		old := findInterfaceEntryStatus(oldNSI, newStatus.Name)
		if old == nil || !meta.IsStatusConditionTrue(old.Conditions, string(dpuservicev1.ResourceReleased)) ||
			nsiEntrySpecHashChanged(old, &newStatus) {
			return true
		}
	}
	return false
}

// Generic skips generic events.
func (NSIReleasedPredicate) Generic(event.GenericEvent) bool { return false }

// ServiceInterfaceSetEntriesChangedPredicate passes the set changes that can change its NSI entries: spec, labels
// (the NSI type), annotations (the interface mode), finalizers and the start of the deletion. Status updates are
// skipped.
func ServiceInterfaceSetEntriesChangedPredicate() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.LabelChangedPredicate{},
		predicate.AnnotationChangedPredicate{},
		predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
			return !slices.Equal(e.ObjectOld.GetFinalizers(), e.ObjectNew.GetFinalizers()) ||
				e.ObjectOld.GetDeletionTimestamp().IsZero() != e.ObjectNew.GetDeletionTimestamp().IsZero()
		}},
	)
}

// NSIsFromUpdate returns the old and new NodeServiceInterfaces of e, ok is false if either is of another type.
func NSIsFromUpdate(e event.UpdateEvent) (oldNSI, newNSI *dpuservicev1.NodeServiceInterfaces, ok bool) {
	oldNSI, okOld := e.ObjectOld.(*dpuservicev1.NodeServiceInterfaces)
	newNSI, okNew := e.ObjectNew.(*dpuservicev1.NodeServiceInterfaces)
	return oldNSI, newNSI, okOld && okNew
}

func nsiEntryReadyChanged(old, new *dpuservicev1.InterfaceEntryStatus) bool {
	oldReady := old != nil && meta.IsStatusConditionTrue(old.Conditions, string(conditions.TypeReady))
	newReady := meta.IsStatusConditionTrue(new.Conditions, string(conditions.TypeReady))
	return oldReady != newReady
}

// nsiEntryRepresentorPresentChanged compares the status and the reason of the condition, because the
// ServiceInterfaceSet reports both.
func nsiEntryRepresentorPresentChanged(old, new *dpuservicev1.InterfaceEntryStatus) bool {
	var oldCondition *metav1.Condition
	if old != nil {
		oldCondition = meta.FindStatusCondition(old.Conditions, string(dpuservicev1.RepresentorPresent))
	}
	newCondition := meta.FindStatusCondition(new.Conditions, string(dpuservicev1.RepresentorPresent))
	if oldCondition == nil || newCondition == nil {
		return oldCondition != newCondition
	}
	return oldCondition.Status != newCondition.Status || oldCondition.Reason != newCondition.Reason
}

func nsiEntrySpecHashChanged(old, new *dpuservicev1.InterfaceEntryStatus) bool {
	oldHash := ""
	if old != nil {
		oldHash = old.ObservedSpecHash
	}
	return oldHash != new.ObservedSpecHash
}

func findInterfaceEntryStatus(nsi *dpuservicev1.NodeServiceInterfaces, name string) *dpuservicev1.InterfaceEntryStatus {
	for _, status := range nsi.Status.InterfaceStatuses {
		if status.Name == name {
			return &status
		}
	}
	return nil
}
