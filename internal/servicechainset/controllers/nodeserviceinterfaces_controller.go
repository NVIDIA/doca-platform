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
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/internal/servicechainset/predicates"
	"github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/internal/utils/tracing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// NodeServiceInterfacesControllerName is the name of the NodeServiceInterfaces controller and its field manager.
	NodeServiceInterfacesControllerName = "nodeserviceinterfaces-syncer"

	// nsiEntryNameField indexes NodeServiceInterfaces by the names of their entries.
	nsiEntryNameField = "nsi.spec.interfaces.name"

	// legacyNSIFieldManagerPrefix starts the per-set field managers older releases wrote entries with.
	legacyNSIFieldManagerPrefix = "serviceinterfaceset_"

	// nsiMaxEntries is the most entries the controller puts into a slice, below the API cap of 256. Every entry
	// change rewrites the whole slice, so smaller slices keep each write small. Fuller slices from older releases
	// keep their entries and only take no new ones.
	nsiMaxEntries = 64
)

// nsiSyncBatchPeriod delays a node sync after a set or NSI change of a node synced within the period, so changes
// that come in together are written at once, like the batch period of the EndpointSlice controller.
var nsiSyncBatchPeriod = time.Second

// NodeServiceInterfacesReconciler is the only writer of the NodeServiceInterfaces entries of a node. For every node
// and type it computes the entries of all ServiceInterfaceSets that select the node and writes only the slices that
// changed, so many set changes become one write per slice, like the EndpointSlice controller does for a Service.
type NodeServiceInterfacesReconciler struct {
	client.Client
	// APIReader reads a slice again right after the controller deleted it, the cache would still return the deleted one.
	APIReader client.Reader
	// MaxConcurrentReconciles is how many nodes are synced at once. A sync touches only its own node.
	MaxConcurrentReconciles int

	// tracker guards the cached list of a node's slices: a sync on a cache that misses a slice the controller just
	// wrote would write it a second time.
	tracker nsiTracker
}

// nsiEntrySet holds the entries of one node and type by entry name, like the EndpointSet of the EndpointSlice
// controller.
type nsiEntrySet map[string]dpuservicev1.InterfaceEntry

// nsiPlan holds the writes planNSISlices computed for the slices of one node and type.
type nsiPlan struct {
	// updated are copies of existing slices with their new entries.
	updated []*dpuservicev1.NodeServiceInterfaces
	// deleted are existing slices left without entries.
	deleted []*dpuservicev1.NodeServiceInterfaces
	// created holds the entries of each new slice.
	created [][]dpuservicev1.InterfaceEntry
}

// nsiSliceDraft is an existing slice with the entries planNSISlices writes it with.
type nsiSliceDraft struct {
	nsi     *dpuservicev1.NodeServiceInterfaces
	entries []dpuservicev1.InterfaceEntry
}

// changed reports whether the slice has to be written with the entries of the draft.
func (d *nsiSliceDraft) changed() bool {
	return !equality.Semantic.DeepEqual(d.entries, d.nsi.Spec.Interfaces)
}

// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=nodeserviceinterfaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=serviceinterfacesets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch

// SetupWithManager sets up the controller with the Manager. Requests are keyed by node name. It needs the index of
// utils.SetupNSINodeIndexer.
func (r *NodeServiceInterfacesReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	// Set and NSI changes both sync a node, so they share one batch.
	batch := newRequestBatcher(nsiSyncBatchPeriod)
	nsiHandler, nsiPredicate := r.nsiWatch(batch)
	return ctrl.NewControllerManagedBy(mgr).
		Named(NodeServiceInterfacesControllerName).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Watches(&dpuservicev1.NodeServiceInterfaces{}, nsiHandler, builder.WithPredicates(nsiPredicate)).
		Watches(&corev1.Node{},
			&handler.EnqueueRequestForObject{},
			builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Watches(&dpuservicev1.ServiceInterfaceSet{},
			batch.eventHandler(r.serviceInterfaceSetToNodes),
			builder.WithPredicates(predicates.ServiceInterfaceSetEntriesChangedPredicate())).
		Complete(r)
}

// Reconcile brings the NodeServiceInterfaces of one node in line with the ServiceInterfaceSets that select it.
func (r *NodeServiceInterfacesReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	nodeName := req.Name
	nsis, wait, err := r.cachedNodeNSIs(ctx, nodeName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}

	node := &corev1.Node{}
	if err := r.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("get node %s: %w", nodeName, err)
		}
		return ctrl.Result{}, r.reconcileDelete(ctx, nsis)
	}
	return ctrl.Result{}, r.reconcile(ctx, node, nsis)
}

// reconcile writes the slices of every type of node with the entries of all sets that select it.
func (r *NodeServiceInterfacesReconciler) reconcile(ctx context.Context, node *corev1.Node, nsis []dpuservicev1.NodeServiceInterfaces) error {
	desiredEntriesByType, setsByEntryName, err := r.desiredEntries(ctx, node)
	if err != nil {
		return err
	}

	existingSlicesByType := slicesToSync(desiredEntriesByType, nsis)
	var errs []error
	for _, nsiType := range slices.Sorted(maps.Keys(existingSlicesByType)) {
		if err := r.syncType(ctx, node.Name, nsiType, existingSlicesByType[nsiType], desiredEntriesByType[nsiType], setsByEntryName); err != nil {
			errs = append(errs, fmt.Errorf("sync %s NodeServiceInterfaces of node %s: %w", nsiType, node.Name, err))
		}
	}
	return kerrors.NewAggregate(errs)
}

// reconcileDelete deletes the NSIs of a node that is gone and releases the finalizer of the sfc-controller, as
// nothing on the node can release an entry or remove the finalizer anymore.
func (r *NodeServiceInterfacesReconciler) reconcileDelete(ctx context.Context, nsis []dpuservicev1.NodeServiceInterfaces) error {
	var errs []error
	for i := range nsis {
		nsi := &nsis[i]
		if nsi.DeletionTimestamp.IsZero() {
			if err := r.deleteUnchanged(ctx, nsi); err != nil {
				errs = append(errs, err)
				continue
			}
			// Read again: the deletion bumped the resourceVersion, so the finalizer patch, which is guarded by it,
			// would fail with a conflict on the copy read before.
			latest := &dpuservicev1.NodeServiceInterfaces{}
			if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(nsi), latest); err != nil {
				if !apierrors.IsNotFound(err) {
					errs = append(errs, fmt.Errorf("get NodeServiceInterfaces %s: %w", nsi.Name, err))
				}
				continue
			}
			nsi = latest
		}
		if err := releaseFinalizers(ctx, r.Client, nsi, dpuservicev1.NodeServiceInterfacesFinalizer); err != nil {
			errs = append(errs, err)
		}
	}
	return kerrors.NewAggregate(errs)
}

// desiredEntries returns the entries of all sets in NSI mode that select node, by NSI type and entry name.
// A set gets entries once it has its finalizer, so its deletion can wait for them, and none while it is deleted.
// It also returns every set by its entry name, to trace a write back to the set that caused it.
func (r *NodeServiceInterfacesReconciler) desiredEntries(ctx context.Context, node *corev1.Node) (map[string]nsiEntrySet, map[string]*dpuservicev1.ServiceInterfaceSet, error) {
	setList := &dpuservicev1.ServiceInterfaceSetList{}
	if err := r.List(ctx, setList); err != nil {
		return nil, nil, fmt.Errorf("list ServiceInterfaceSets: %w", err)
	}

	desiredEntriesByType := map[string]nsiEntrySet{}
	setsByEntryName := make(map[string]*dpuservicev1.ServiceInterfaceSet, len(setList.Items))
	for i := range setList.Items {
		set := &setList.Items[i]
		name := interfaceEntryName(set.Namespace, set.Name)
		setsByEntryName[name] = set
		if set.GetAnnotations()[interfaceModeAnnotation] != interfaceModeNSI || !set.DeletionTimestamp.IsZero() ||
			!controllerutil.ContainsFinalizer(set, dpuservicev1.ServiceInterfaceSetFinalizer) {
			continue
		}
		selector, err := utils.LabelSelectorAsSelector(set.Spec.NodeSelector)
		if err != nil {
			// The set's own reconcile reports the invalid selector.
			ctrllog.FromContext(ctx).Error(err, "Skipping ServiceInterfaceSet with an invalid node selector", "ServiceInterfaceSet", klog.KObj(set))
			continue
		}
		if !selector.Matches(labels.Set(node.Labels)) {
			continue
		}
		nsiType := nsiTypeForSet(set)
		if desiredEntriesByType[nsiType] == nil {
			desiredEntriesByType[nsiType] = nsiEntrySet{}
		}
		desiredEntriesByType[nsiType][name] = buildInterfaceEntry(set, name, node.Name)
	}
	return desiredEntriesByType, setsByEntryName, nil
}

// syncType writes the slices of one node and type. current are its slices that are not being deleted.
func (r *NodeServiceInterfacesReconciler) syncType(ctx context.Context, nodeName, nsiType string, current []dpuservicev1.NodeServiceInterfaces, desired nsiEntrySet, setsByEntryName map[string]*dpuservicev1.ServiceInterfaceSet) error {
	plan := planNSISlices(current, desired)
	old := make(map[string][]dpuservicev1.InterfaceEntry, len(current))
	for i := range current {
		old[current[i].Name] = current[i].Spec.Interfaces
	}
	for _, nsi := range plan.deleted {
		traceInjectIntoNSI(nsi, traceNSIWriteTrigger(nsi.Spec.Interfaces, nil, setsByEntryName))
		if err := r.deleteNSI(ctx, nsi); err != nil {
			return err
		}
	}
	for _, nsi := range plan.updated {
		traceInjectIntoNSI(nsi, traceNSIWriteTrigger(old[nsi.Name], nsi.Spec.Interfaces, setsByEntryName))
		if err := r.updateNSI(ctx, nsi); err != nil {
			return err
		}
	}
	for _, entries := range plan.created {
		if err := r.createNSI(ctx, nodeName, nsiType, entries, traceNSIWriteTrigger(nil, entries, setsByEntryName)); err != nil {
			return err
		}
	}
	return nil
}

// createNSI creates a slice of nodeName and nsiType with a generated name, like an EndpointSlice, in the trace of
// trigger.
func (r *NodeServiceInterfacesReconciler) createNSI(ctx context.Context, nodeName, nsiType string, entries []dpuservicev1.InterfaceEntry, trigger *dpuservicev1.ServiceInterfaceSet) error {
	nsi := &dpuservicev1.NodeServiceInterfaces{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: nodeName + "-" + nsiType + "-",
			Namespace:    utils.NSIObjectsNamespace,
			Labels:       map[string]string{nsiNodeLabel: nodeName, nsiTypeLabel: nsiType},
		},
		Spec: dpuservicev1.NodeServiceInterfacesSpec{
			Node:       nodeName,
			Type:       nsiType,
			Interfaces: entries,
		},
	}
	traceInjectIntoNSI(nsi, trigger)
	if err := r.nsiWriter().create(ctx, nsi, client.FieldOwner(NodeServiceInterfacesControllerName)); err != nil {
		return fmt.Errorf("create NodeServiceInterfaces for node %s: %w", nodeName, err)
	}
	ctrllog.FromContext(ctx).V(2).Info("Created NodeServiceInterfaces", "NodeServiceInterfaces", klog.KObj(nsi), "entries", len(entries))
	return nil
}

// updateNSI writes the entries, labels and trace of nsi. The controller is the only writer of the spec, so a merge
// patch writes it without an optimistic lock. An update carries the resourceVersion of the cached copy, which every
// status write of sfc-controller moves without moving the generation the staleness check compares.
func (r *NodeServiceInterfacesReconciler) updateNSI(ctx context.Context, nsi *dpuservicev1.NodeServiceInterfaces) error {
	metadata := map[string]any{
		"labels":      map[string]string{nsiNodeLabel: nsi.Spec.Node, nsiTypeLabel: nsi.Spec.Type},
		"annotations": traceNSIPatch(nsi),
	}
	if hasLegacyFieldManagers(nsi) {
		// The per-set managers of older releases are dropped once: a single empty entry makes the API server
		// drop all managedFields.
		metadata["managedFields"] = []metav1.ManagedFieldsEntry{{}}
	}
	// A merge patch replaces the whole entry list, and leaves out what the cache does not hold anyway.
	patch, err := json.Marshal(map[string]any{
		"metadata": metadata,
		"spec":     map[string]any{"interfaces": nsi.Spec.Interfaces},
	})
	if err != nil {
		return fmt.Errorf("build the patch of NodeServiceInterfaces %s: %w", nsi.Name, err)
	}
	if err := r.nsiWriter().patch(ctx, nsi, client.RawPatch(types.MergePatchType, patch), client.FieldOwner(NodeServiceInterfacesControllerName)); err != nil {
		return fmt.Errorf("patch NodeServiceInterfaces %s: %w", nsi.Name, err)
	}
	ctrllog.FromContext(ctx).V(2).Info("Updated NodeServiceInterfaces", "NodeServiceInterfaces", klog.KObj(nsi), "entries", len(nsi.Spec.Interfaces))
	return nil
}

// deleteNSI deletes a slice left without entries.
// Entries that are not released yet are removed first: sfc-controller cleans up the entries of a deleted slice, which
// would break a duplicate's kept copy.
// A slice whose entries are all released is deleted right away, sfc-controller skips released entries, so the extra
// write is saved.
func (r *NodeServiceInterfacesReconciler) deleteNSI(ctx context.Context, nsi *dpuservicev1.NodeServiceInterfaces) error {
	if !allEntriesReleased(nsi) {
		nsi.Spec.Interfaces = nil
		if err := r.updateNSI(ctx, nsi); err != nil {
			return err
		}
	}
	return r.deleteUnchanged(ctx, nsi)
}

// deleteUnchanged deletes nsi unless it changed since it was read.
func (r *NodeServiceInterfacesReconciler) deleteUnchanged(ctx context.Context, nsi *dpuservicev1.NodeServiceInterfaces) error {
	preconditions := client.Preconditions{UID: &nsi.UID, ResourceVersion: &nsi.ResourceVersion}
	if err := r.nsiWriter().delete(ctx, nsi, preconditions); err != nil {
		return fmt.Errorf("delete NodeServiceInterfaces %s: %w", nsi.Name, err)
	}
	ctrllog.FromContext(ctx).V(2).Info("Deleted NodeServiceInterfaces", "NodeServiceInterfaces", klog.KObj(nsi))
	return nil
}

// serviceInterfaceSetToNodes maps a set to the nodes it selects and the nodes it still has entries on.
func (r *NodeServiceInterfacesReconciler) serviceInterfaceSetToNodes(ctx context.Context, obj client.Object) []reconcile.Request {
	set, ok := obj.(*dpuservicev1.ServiceInterfaceSet)
	if !ok {
		return nil
	}
	log := ctrllog.FromContext(ctx)
	nodes := map[string]struct{}{}

	nodeList, err := getNodeList(ctx, r.Client, set.Spec.NodeSelector)
	if err != nil {
		log.Error(err, "Failed to list the nodes of a ServiceInterfaceSet", "ServiceInterfaceSet", klog.KObj(set))
	} else {
		for _, node := range nodeList.Items {
			nodes[node.Name] = struct{}{}
		}
	}

	nsis := &dpuservicev1.NodeServiceInterfacesList{}
	if err := r.List(ctx, nsis,
		client.InNamespace(utils.NSIObjectsNamespace),
		client.MatchingFields{nsiEntryNameField: interfaceEntryName(set.Namespace, set.Name)},
		// Only the node is read, copying the slices of every node per set change costs seconds at scale.
		client.UnsafeDisableDeepCopy,
	); err != nil {
		log.Error(err, "Failed to list the NodeServiceInterfaces of a ServiceInterfaceSet", "ServiceInterfaceSet", klog.KObj(set))
	} else {
		for _, nsi := range nsis.Items {
			nodes[nsi.Spec.Node] = struct{}{}
		}
	}

	requests := make([]reconcile.Request, 0, len(nodes))
	for _, name := range slices.Sorted(maps.Keys(nodes)) {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
	}
	return requests
}

// planNSISlices computes the writes for the slices of one node and type. current are the slices that are not
// being deleted, desired the entries by name. Entries stay in their slice and are updated in place. An entry that
// is not desired anymore is marked Terminating and removed once its node released it. A second copy of an entry is
// removed. New entries fill the slices with fewer than nsiMaxEntries entries, the rest go into new slices.
func planNSISlices(current []dpuservicev1.NodeServiceInterfaces, desired nsiEntrySet) nsiPlan {
	drafts := draftNSISlices(current, desired)
	leftover := fillNSISlices(drafts, unplacedEntries(drafts, desired))
	return planFromDrafts(drafts, leftover)
}

// draftNSISlices returns the slices oldest first with the entries they keep. A desired entry is updated in place, one
// not desired anymore is drained, and a second copy of an entry is dropped.
func draftNSISlices(current []dpuservicev1.NodeServiceInterfaces, desired nsiEntrySet) []nsiSliceDraft {
	ordered := make([]*dpuservicev1.NodeServiceInterfaces, 0, len(current))
	for i := range current {
		ordered = append(ordered, &current[i])
	}
	slices.SortFunc(ordered, utils.CompareNSIAge)
	kept := utils.KeptNSIEntryCopies(ordered)

	drafts := make([]nsiSliceDraft, 0, len(ordered))
	for _, nsi := range ordered {
		draft := nsiSliceDraft{nsi: nsi}
		for _, entry := range nsi.Spec.Interfaces {
			if kept[entry.Name] != nsi {
				// A duplicate: the kept copy serves the interface, so it is removed without the handshake.
				continue
			}
			if want, ok := desired[entry.Name]; ok {
				draft.entries = append(draft.entries, want)
			} else if drained, keep := drainEntry(nsi, entry); keep {
				draft.entries = append(draft.entries, drained)
			}
		}
		drafts = append(drafts, draft)
	}
	return drafts
}

// drainEntry returns how an entry that is not desired anymore stays in nsi, and false once it can be removed.
func drainEntry(nsi *dpuservicev1.NodeServiceInterfaces, entry dpuservicev1.InterfaceEntry) (dpuservicev1.InterfaceEntry, bool) {
	switch {
	case !entry.Terminating:
		entry.Terminating = true
		return entry, true
	case nsi.IsEntryResourceReleased(&entry):
		return entry, false
	default:
		return entry, true
	}
}

// unplacedEntries returns the desired entries no slice holds yet, sorted by name.
func unplacedEntries(drafts []nsiSliceDraft, desired nsiEntrySet) []dpuservicev1.InterfaceEntry {
	placed := make(map[string]bool, len(desired))
	for _, draft := range drafts {
		for _, entry := range draft.entries {
			placed[entry.Name] = true
		}
	}
	var entries []dpuservicev1.InterfaceEntry
	for _, name := range slices.Sorted(maps.Keys(desired)) {
		if !placed[name] {
			entries = append(entries, desired[name])
		}
	}
	return entries
}

// fillNSISlices adds entries to the slices with room and returns the ones left over. Slices that are written anyway
// come first, so new entries cost no extra write. Each group is filled oldest first.
func fillNSISlices(drafts []nsiSliceDraft, entries []dpuservicev1.InterfaceEntry) []dpuservicev1.InterfaceEntry {
	var changed, unchanged []*nsiSliceDraft
	for i := range drafts {
		if drafts[i].changed() {
			changed = append(changed, &drafts[i])
		} else {
			unchanged = append(unchanged, &drafts[i])
		}
	}
	for _, draft := range slices.Concat(changed, unchanged) {
		// The free space of the slice, but no more than the entries left.
		take := min(nsiMaxEntries-len(draft.entries), len(entries))
		if take <= 0 {
			continue
		}
		draft.entries = append(draft.entries, entries[:take]...)
		entries = entries[take:]
	}
	return entries
}

// planFromDrafts returns the writes that turn the slices into their drafts, plus new slices for the leftover entries.
func planFromDrafts(drafts []nsiSliceDraft, leftover []dpuservicev1.InterfaceEntry) nsiPlan {
	var plan nsiPlan
	for _, draft := range drafts {
		switch {
		case len(draft.entries) == 0:
			plan.deleted = append(plan.deleted, draft.nsi.DeepCopy())
		case draft.changed():
			updated := draft.nsi.DeepCopy()
			updated.Spec.Interfaces = draft.entries
			plan.updated = append(plan.updated, updated)
		}
	}
	plan.created = slices.Collect(slices.Chunk(leftover, nsiMaxEntries))
	return plan
}

// slicesToSync returns the slices to sync per type, none if the type has no slice yet. Slices being deleted are left
// out, their entries are gone from the node's view. A slice deleted by others can still hold entries the
// sfc-controller cleans up by name. Its type waits until they are released, so a new slice with the same names does
// not lose its ports to that cleanup.
func slicesToSync(desiredEntriesByType map[string]nsiEntrySet, nsis []dpuservicev1.NodeServiceInterfaces) map[string][]dpuservicev1.NodeServiceInterfaces {
	existingSlicesByType := make(map[string][]dpuservicev1.NodeServiceInterfaces, len(desiredEntriesByType))
	for nsiType := range desiredEntriesByType {
		existingSlicesByType[nsiType] = nil
	}
	typesWaitingForRelease := map[string]bool{}
	for i := range nsis {
		nsi := &nsis[i]
		switch {
		case nsi.DeletionTimestamp.IsZero():
			existingSlicesByType[nsi.Spec.Type] = append(existingSlicesByType[nsi.Spec.Type], *nsi)
		case !allEntriesReleased(nsi):
			// Any slice of the type, also a new one, can get the names of these entries.
			typesWaitingForRelease[nsi.Spec.Type] = true
		}
	}
	for nsiType := range typesWaitingForRelease {
		delete(existingSlicesByType, nsiType)
	}
	return existingSlicesByType
}

// allEntriesReleased reports whether every entry of nsi is released for its current spec, true for a slice without
// entries.
func allEntriesReleased(nsi *dpuservicev1.NodeServiceInterfaces) bool {
	for i := range nsi.Spec.Interfaces {
		if !nsi.IsEntryResourceReleased(&nsi.Spec.Interfaces[i]) {
			return false
		}
	}
	return true
}

// hasLegacyFieldManagers reports whether nsi still lists the per-set field managers of older releases.
func hasLegacyFieldManagers(nsi *dpuservicev1.NodeServiceInterfaces) bool {
	return slices.ContainsFunc(nsi.ManagedFields, func(entry metav1.ManagedFieldsEntry) bool {
		return strings.HasPrefix(entry.Manager, legacyNSIFieldManagerPrefix)
	})
}

// nsiEntryNames returns the entry names of a NodeServiceInterfaces for the nsiEntryNameField index.
func nsiEntryNames(obj client.Object) []string {
	nsi, ok := obj.(*dpuservicev1.NodeServiceInterfaces)
	if !ok {
		return nil
	}
	names := make([]string, 0, len(nsi.Spec.Interfaces))
	for _, entry := range nsi.Spec.Interfaces {
		names = append(names, entry.Name)
	}
	return names
}

// nsiToNode maps a NodeServiceInterfaces to its node.
func nsiToNode(_ context.Context, obj client.Object) []reconcile.Request {
	nsi, ok := obj.(*dpuservicev1.NodeServiceInterfaces)
	if !ok || nsi.Namespace != utils.NSIObjectsNamespace || nsi.Spec.Node == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: nsi.Spec.Node}}}
}

// traceNSIWriteTrigger returns the set whose entry changed between the old and next entries of an NSI, the first by
// entry name that still exists, so the write continues the trace of that set. It returns nil if there is none.
func traceNSIWriteTrigger(old, next []dpuservicev1.InterfaceEntry, setsByEntryName map[string]*dpuservicev1.ServiceInterfaceSet) *dpuservicev1.ServiceInterfaceSet {
	removed := make(map[string]dpuservicev1.InterfaceEntry, len(old))
	for _, entry := range old {
		removed[entry.Name] = entry
	}
	changed := sets.New[string]()
	for _, entry := range next {
		if before, ok := removed[entry.Name]; !ok || !equality.Semantic.DeepEqual(before, entry) {
			changed.Insert(entry.Name)
		}
		delete(removed, entry.Name)
	}
	changed.Insert(slices.Collect(maps.Keys(removed))...)
	for _, name := range sets.List(changed) {
		if set, ok := setsByEntryName[name]; ok {
			return set
		}
	}
	return nil
}

// SetupNSIEntryNameIndex registers the entry name index of NodeServiceInterfaces, which the controller and the
// ServiceInterfaceSet reconciler list by. Call it once per manager.
func SetupNSIEntryNameIndex(ctx context.Context, mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(ctx, &dpuservicev1.NodeServiceInterfaces{}, nsiEntryNameField, nsiEntryNames); err != nil {
		return fmt.Errorf("index NodeServiceInterfaces by entry name: %w", err)
	}
	return nil
}

// TransformNSIForCache returns a cache transform that drops the managedFields of NodeServiceInterfaces, they are
// about half of a slice. Only the names of the legacy per-set managers are kept, the controller removes those.
func TransformNSIForCache() toolscache.TransformFunc {
	return func(in any) (any, error) {
		nsi, ok := in.(*dpuservicev1.NodeServiceInterfaces)
		if !ok {
			return in, nil
		}
		// TODO: drop the legacy managers after v30.1.0, only upgrades from v30.0 still carry them.
		var legacy []metav1.ManagedFieldsEntry
		for _, entry := range nsi.ManagedFields {
			if strings.HasPrefix(entry.Manager, legacyNSIFieldManagerPrefix) {
				legacy = append(legacy, metav1.ManagedFieldsEntry{Manager: entry.Manager})
			}
		}
		nsi.ManagedFields = legacy
		return nsi, nil
	}
}

// traceNSIPatch returns the trace annotations of nsi for a merge patch, null for the ones it does not carry, so the
// patch also removes the trace of an earlier change. Only the ones tracing.RemoveFromObject removes are written, the
// others are kept whether the cache holds them or not.
func traceNSIPatch(nsi *dpuservicev1.NodeServiceInterfaces) map[string]any {
	patch := map[string]any{}
	for _, key := range tracing.RemovedAnnotations() {
		if value, ok := nsi.Annotations[key]; ok {
			patch[key] = value
		} else {
			patch[key] = nil
		}
	}
	return patch
}

// traceInjectIntoNSI passes the trace of trigger on to nsi, so the sfc-controller reconcile of nsi joins the trace of
// the set that changed it. Without a trigger, or one without a trace, the trace of an earlier change is removed.
func traceInjectIntoNSI(nsi *dpuservicev1.NodeServiceInterfaces, trigger *dpuservicev1.ServiceInterfaceSet) {
	if trigger == nil || !tracing.InjectFromObject(trigger, nsi) {
		tracing.RemoveFromObject(nsi)
	}
}
