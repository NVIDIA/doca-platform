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
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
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
)

// nsiSyncBatchPeriod delays a node sync after a set or NSI change of a node synced within the period, so changes
// that come in together are written at once, like the batch period of the EndpointSlice controller.
var nsiSyncBatchPeriod = time.Second

// NodeServiceInterfacesReconciler is the only writer of the NodeServiceInterfaces entries of a node. For every node
// and type it computes the entries of all ServiceInterfaceSets that select the node and writes the NSI only when
// they changed, so many set changes become one write, like the EndpointSlice controller does for a Service.
type NodeServiceInterfacesReconciler struct {
	client.Client
	// APIReader lists the node's NSIs from the API server instead of the cache. A sync right after a write would
	// otherwise see the old NSI from the cache and fail on a conflict, or on AlreadyExists for an NSI it just created.
	APIReader client.Reader
	// MaxConcurrentReconciles is how many nodes are synced at once. A sync touches only its own node.
	MaxConcurrentReconciles int

	// tracker holds the slices of the controller's own writes, so only changes by others sync the node again.
	tracker nsiTracker
}

// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=nodeserviceinterfaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=serviceinterfacesets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch

// SetupWithManager sets up the controller with the Manager. Requests are keyed by node name.
func (r *NodeServiceInterfacesReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(ctx, &dpuservicev1.NodeServiceInterfaces{}, nsiEntryNameField, nsiEntryNames); err != nil {
		return fmt.Errorf("index NodeServiceInterfaces by entry name: %w", err)
	}

	// Set and NSI changes both sync a node, so they share one batch.
	batch := newRequestBatcher(nsiSyncBatchPeriod)
	return ctrl.NewControllerManagedBy(mgr).
		Named(NodeServiceInterfacesControllerName).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Watches(&dpuservicev1.NodeServiceInterfaces{},
			batch.eventHandler(nsiToNode),
			builder.WithPredicates(predicate.Or[client.Object](predicates.NSIReleasedPredicate{}, r.changedByOthers()))).
		Watches(&corev1.Node{},
			&handler.EnqueueRequestForObject{},
			builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Watches(&dpuservicev1.ServiceInterfaceSet{},
			batch.eventHandler(r.serviceInterfaceSetToNodes),
			builder.WithPredicates(predicates.ServiceInterfaceSetEntriesChangedPredicate())).
		Complete(r)
}

// changedByOthers fires when a slice is created or its spec changed by anyone but the controller itself, for example
// a slice edited by hand. The controller's own writes would only sync the node again for nothing.
func (r *NodeServiceInterfacesReconciler) changedByOthers() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return r.shouldSync(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() && r.shouldSync(e.ObjectNew)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// shouldSync reports whether obj is not in the state of the controller's own last write.
func (r *NodeServiceInterfacesReconciler) shouldSync(obj client.Object) bool {
	nsi, ok := obj.(*dpuservicev1.NodeServiceInterfaces)
	return !ok || r.tracker.shouldSync(nsi)
}

// Reconcile brings the NodeServiceInterfaces of one node in line with the ServiceInterfaceSets that select it.
func (r *NodeServiceInterfacesReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	nodeName := req.Name
	nsis, err := r.listNodeNSIs(ctx, nodeName)
	if err != nil {
		return ctrl.Result{}, err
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

// listNodeNSIs lists the NodeServiceInterfaces of nodeName from the API server. An NSI of the node with another name
// than the one the controller gives it is skipped.
func (r *NodeServiceInterfacesReconciler) listNodeNSIs(ctx context.Context, nodeName string) ([]*dpuservicev1.NodeServiceInterfaces, error) {
	list := &dpuservicev1.NodeServiceInterfacesList{}
	if err := r.APIReader.List(ctx, list,
		client.InNamespace(utils.NSIObjectsNamespace),
		client.MatchingFields{utils.NSINodeFieldKey: nodeName},
	); err != nil {
		return nil, fmt.Errorf("list NodeServiceInterfaces of node %s from the API server: %w", nodeName, err)
	}
	nsis := make([]*dpuservicev1.NodeServiceInterfaces, 0, len(list.Items))
	for i := range list.Items {
		if list.Items[i].Name == nsiName(nodeName, list.Items[i].Spec.Type) {
			nsis = append(nsis, &list.Items[i])
		}
	}
	return nsis, nil
}

// reconcile writes the NSI of every type of node with the entries of all sets that select it.
func (r *NodeServiceInterfacesReconciler) reconcile(ctx context.Context, node *corev1.Node, nsis []*dpuservicev1.NodeServiceInterfaces) error {
	desiredByType, setsByEntryName, err := r.desiredEntries(ctx, node)
	if err != nil {
		return err
	}

	// currentByType holds the NSI to sync per type, nil if it does not exist yet. A type whose NSI is being deleted
	// is skipped, its name is taken until it is gone, and its delete event syncs the node again.
	currentByType := make(map[string]*dpuservicev1.NodeServiceInterfaces, len(desiredByType))
	for nsiType := range desiredByType {
		currentByType[nsiType] = nil
	}
	for _, nsi := range nsis {
		if nsi.DeletionTimestamp.IsZero() {
			currentByType[nsi.Spec.Type] = nsi
		} else {
			delete(currentByType, nsi.Spec.Type)
		}
	}

	var errs []error
	for _, nsiType := range slices.Sorted(maps.Keys(currentByType)) {
		if err := r.syncType(ctx, node.Name, nsiType, currentByType[nsiType], desiredByType[nsiType], setsByEntryName); err != nil {
			errs = append(errs, fmt.Errorf("sync %s NodeServiceInterfaces of node %s: %w", nsiType, node.Name, err))
		}
	}
	return kerrors.NewAggregate(errs)
}

// reconcileDelete deletes the NSIs of a node that is gone and releases the finalizer of the sfc-controller, as
// nothing on the node can release an entry or remove the finalizer anymore.
func (r *NodeServiceInterfacesReconciler) reconcileDelete(ctx context.Context, nsis []*dpuservicev1.NodeServiceInterfaces) error {
	var errs []error
	for _, nsi := range nsis {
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
func (r *NodeServiceInterfacesReconciler) desiredEntries(ctx context.Context, node *corev1.Node) (map[string]map[string]dpuservicev1.InterfaceEntry, map[string]*dpuservicev1.ServiceInterfaceSet, error) {
	setList := &dpuservicev1.ServiceInterfaceSetList{}
	if err := r.List(ctx, setList); err != nil {
		return nil, nil, fmt.Errorf("list ServiceInterfaceSets: %w", err)
	}

	desiredByType := map[string]map[string]dpuservicev1.InterfaceEntry{}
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
		if desiredByType[nsiType] == nil {
			desiredByType[nsiType] = map[string]dpuservicev1.InterfaceEntry{}
		}
		desiredByType[nsiType][name] = buildInterfaceEntry(set, name, node.Name)
	}
	return desiredByType, setsByEntryName, nil
}

// syncType writes the NSI of one node and type. current is nil if it does not exist yet.
func (r *NodeServiceInterfacesReconciler) syncType(ctx context.Context, nodeName, nsiType string, current *dpuservicev1.NodeServiceInterfaces, desired map[string]dpuservicev1.InterfaceEntry, setsByEntryName map[string]*dpuservicev1.ServiceInterfaceSet) error {
	next := nextNSIEntries(current, desired)
	switch {
	case current == nil:
		if len(next) == 0 {
			return nil
		}
		return r.createNSI(ctx, nodeName, nsiType, next, nsiWriteTrigger(nil, next, setsByEntryName))
	case len(next) == 0:
		deleted := current.DeepCopy()
		injectNSITrace(deleted, nsiWriteTrigger(current.Spec.Interfaces, next, setsByEntryName))
		return r.deleteNSI(ctx, deleted)
	case !equality.Semantic.DeepEqual(next, current.Spec.Interfaces):
		updated := current.DeepCopy()
		updated.Spec.Interfaces = next
		injectNSITrace(updated, nsiWriteTrigger(current.Spec.Interfaces, next, setsByEntryName))
		return r.updateNSI(ctx, updated)
	}
	return nil
}

// createNSI creates the NSI of nodeName and nsiType, in the trace of trigger.
func (r *NodeServiceInterfacesReconciler) createNSI(ctx context.Context, nodeName, nsiType string, entries []dpuservicev1.InterfaceEntry, trigger *dpuservicev1.ServiceInterfaceSet) error {
	nsi := &dpuservicev1.NodeServiceInterfaces{
		ObjectMeta: metav1.ObjectMeta{
			Name:      nsiName(nodeName, nsiType),
			Namespace: utils.NSIObjectsNamespace,
			Labels:    map[string]string{nsiNodeLabel: nodeName, nsiTypeLabel: nsiType},
		},
		Spec: dpuservicev1.NodeServiceInterfacesSpec{
			Node:       nodeName,
			Type:       nsiType,
			Interfaces: entries,
		},
	}
	injectNSITrace(nsi, trigger)
	if err := r.Create(ctx, nsi, client.FieldOwner(NodeServiceInterfacesControllerName)); err != nil {
		return fmt.Errorf("create NodeServiceInterfaces for node %s: %w", nodeName, err)
	}
	r.tracker.update(nsi)
	ctrllog.FromContext(ctx).V(2).Info("Created NodeServiceInterfaces", "NodeServiceInterfaces", klog.KObj(nsi), "entries", len(entries))
	return nil
}

// updateNSI writes the entries of nsi. The update fails on a conflict if the NSI changed since it was read.
func (r *NodeServiceInterfacesReconciler) updateNSI(ctx context.Context, nsi *dpuservicev1.NodeServiceInterfaces) error {
	if nsi.Labels == nil {
		nsi.Labels = map[string]string{}
	}
	nsi.Labels[nsiNodeLabel] = nsi.Spec.Node
	nsi.Labels[nsiTypeLabel] = nsi.Spec.Type
	if hasLegacyFieldManagers(nsi) {
		// The per-set managers of older releases are dropped on the first update: a single empty entry makes
		// the API server drop all managedFields.
		nsi.SetManagedFields([]metav1.ManagedFieldsEntry{{}})
	}
	if err := r.Update(ctx, nsi, client.FieldOwner(NodeServiceInterfacesControllerName)); err != nil {
		return fmt.Errorf("update NodeServiceInterfaces %s: %w", nsi.Name, err)
	}
	r.tracker.update(nsi)
	ctrllog.FromContext(ctx).V(2).Info("Updated NodeServiceInterfaces", "NodeServiceInterfaces", klog.KObj(nsi), "entries", len(nsi.Spec.Interfaces))
	return nil
}

// deleteNSI deletes an NSI left without entries. Released entries still in it are removed first, so the
// sfc-controller only sees an empty NSI being deleted.
func (r *NodeServiceInterfacesReconciler) deleteNSI(ctx context.Context, nsi *dpuservicev1.NodeServiceInterfaces) error {
	if len(nsi.Spec.Interfaces) > 0 {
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
	if err := client.IgnoreNotFound(r.Delete(ctx, nsi, preconditions)); err != nil {
		return fmt.Errorf("delete NodeServiceInterfaces %s: %w", nsi.Name, err)
	}
	r.tracker.handleDeletion(nsi)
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

// nextNSIEntries computes the entries of one NSI. current is nil if it does not exist yet, desired holds the entries
// by name. Entries keep their place and are updated in place, new ones are added sorted by name. An entry that is not
// desired anymore is marked Terminating and removed once its node released it.
func nextNSIEntries(current *dpuservicev1.NodeServiceInterfaces, desired map[string]dpuservicev1.InterfaceEntry) []dpuservicev1.InterfaceEntry {
	var next []dpuservicev1.InterfaceEntry
	placed := make(map[string]bool, len(desired))
	if current != nil {
		for _, entry := range current.Spec.Interfaces {
			if want, ok := desired[entry.Name]; ok {
				next = append(next, want)
				placed[entry.Name] = true
				continue
			}
			if drained, keep := drainEntry(current, entry); keep {
				next = append(next, drained)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(desired)) {
		if !placed[name] {
			next = append(next, desired[name])
		}
	}
	return next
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

// nsiWriteTrigger returns the set whose entry changed between the old and next entries of an NSI, the first by entry
// name that still exists, so the write continues the trace of that set. It returns nil if there is none.
func nsiWriteTrigger(old, next []dpuservicev1.InterfaceEntry, setsByEntryName map[string]*dpuservicev1.ServiceInterfaceSet) *dpuservicev1.ServiceInterfaceSet {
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

// injectNSITrace passes the trace of trigger on to nsi, so the sfc-controller reconcile of nsi joins the trace of the
// set that changed it. Without a trigger, or one without a trace, the trace of an earlier change is removed.
func injectNSITrace(nsi *dpuservicev1.NodeServiceInterfaces, trigger *dpuservicev1.ServiceInterfaceSet) {
	if trigger == nil || !tracing.InjectFromObject(trigger, nsi) {
		tracing.RemoveFromObject(nsi)
	}
}
