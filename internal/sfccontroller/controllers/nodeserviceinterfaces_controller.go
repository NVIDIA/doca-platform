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
	"errors"
	"fmt"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/internal/features"
	"github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/internal/utils/tracing"
	"github.com/nvidia/doca-platform/pkg/conditions"
	"github.com/nvidia/doca-platform/pkg/ecpf"
	"github.com/nvidia/doca-platform/pkg/ovsutils"
	predicateutils "github.com/nvidia/doca-platform/pkg/utils/predicates"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const (
	NodeServiceInterfacesController = "nodeserviceinterfacescontroller"

	// representorNotCheckedMessage is the message of the RepresentorPresent condition of an interface whose
	// representor lookup failed.
	representorNotCheckedMessage = "Cannot tell whether the representor exists because the lookup failed."

	// representorNotFoundMessage is the message of the RepresentorPresent condition of an interface whose
	// representor does not exist, while it is not the representor of a VF, which can be created later.
	representorNotFoundMessage = "Representor does not exist."

	// requeueIntervalMissingRepresentor is the interval for checking again whether a tolerated VF representor
	// exists. The representor can appear at any time without an event.
	requeueIntervalMissingRepresentor = 20 * time.Second
)

// NodeServiceInterfacesReconciler reconciles SFC-owned NodeServiceInterfaces objects.
type NodeServiceInterfacesReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	NodeName    string
	OVS         ovsutils.API
	ECPFManager ecpf.ECPFManager
}

// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=nodeserviceinterfaces,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=nodeserviceinterfaces/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=nodeserviceinterfaces/finalizers,verbs=update

func setFalseNodeServiceInterfacesReconciledCondition(err error, nsi *dpuservicev1.NodeServiceInterfaces) {
	conditions.AddFalse(
		nsi,
		dpuservicev1.NodeServiceInterfacesReconciled,
		conditions.ReasonError,
		conditions.ConditionMessage(fmt.Sprintf("Error occurred: %v", err)),
	)
}

func setTrueNodeServiceInterfacesReconciledCondition(nsi *dpuservicev1.NodeServiceInterfaces) {
	conditions.AddTrue(
		nsi,
		dpuservicev1.NodeServiceInterfacesReconciled,
	)
}

// ensureEntryStatus returns the named InterfaceEntryStatus, creating it if absent.
func ensureEntryStatus(nsi *dpuservicev1.NodeServiceInterfaces, name string) *dpuservicev1.InterfaceEntryStatus {
	if status := nsi.FindInterfaceEntryStatus(name); status != nil {
		return status
	}
	nsi.Status.InterfaceStatuses = append(nsi.Status.InterfaceStatuses, dpuservicev1.InterfaceEntryStatus{Name: name})
	return nsi.FindInterfaceEntryStatus(name)
}

// pruneOrphanedEntryStatuses drops status entries whose spec entry was already removed.
func pruneOrphanedEntryStatuses(nsi *dpuservicev1.NodeServiceInterfaces) {
	live := make(map[string]bool, len(nsi.Spec.Interfaces))
	for _, entry := range nsi.Spec.Interfaces {
		live[entry.Name] = true
	}

	kept := nsi.Status.InterfaceStatuses[:0]
	for _, status := range nsi.Status.InterfaceStatuses {
		if live[status.Name] {
			kept = append(kept, status)
		}
	}
	nsi.Status.InterfaceStatuses = kept
}

// reconcileDelete cleans up every spec entry from OVS regardless of its terminating flag, since the object is disappearing before the controller managing it can drain it.
// Released entries are skipped: they are cleaned up already, and their interface may belong to a new entry by now.
func (r *NodeServiceInterfacesReconciler) reconcileDelete(ctx context.Context, nsi *dpuservicev1.NodeServiceInterfaces) (ctrl.Result, error) {
	log := ctrllog.FromContext(ctx)
	log.Info("Reconciling delete")

	var errs []error
	for i := range nsi.Spec.Interfaces {
		entry := &nsi.Spec.Interfaces[i]
		if nsi.IsEntryResourceReleased(entry) {
			continue
		}
		if err := deleteInterfacesFromOvsTraced(ctx, r.OVS, r.ECPFManager, entry, entry.Name); err != nil {
			log.Error(err, "failed to delete interface from OVS", "entry", entry.Name)
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		err := kerrors.NewAggregate(errs)
		setFalseNodeServiceInterfacesReconciledCondition(err, nsi)
		tracing.Fail(ctx, err)
		return requeueError()
	}

	controllerutil.RemoveFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
	return requeueDone()
}

// reconcileEntry reconciles a single interface entry in OVS and updates its status condition.
func (r *NodeServiceInterfacesReconciler) reconcileEntry(ctx context.Context, nsi *dpuservicev1.NodeServiceInterfaces, entry *dpuservicev1.InterfaceEntry) error {
	log := ctrllog.FromContext(ctx)
	entryStatus := ensureEntryStatus(nsi, entry.Name)
	condView := entryStatus.AsGetSet()

	if entry.Terminating {
		if nsi.IsEntryResourceReleased(entry) {
			return nil
		}
		if err := deleteInterfacesFromOvsTraced(ctx, r.OVS, r.ECPFManager, entry, entry.Name); err != nil {
			log.Error(err, "failed to release interface", "entry", entry.Name)
			return err
		}
		conditions.AddTrue(condView, dpuservicev1.ResourceReleased)
		entryStatus.SetObservedSpecHash(entry)
		return nil
	}

	// An entry that is Ready without its representor is not connected yet.
	connected := nsi.IsEntryReady(entry) && !nsi.IsVFEntryReadyWithoutRepresentor(entry)
	err := addInterfacesToOvsTraced(ctx, r.OVS, r.ECPFManager, entry, entry.Name, connected)
	setRepresentorPresentCondition(condView, entry, err)
	if err != nil {
		vfRepresentorMissing := isVFRepresentorMissing(entry, err)
		if vfRepresentorMissing && toleratesMissingRepresentor(entry) {
			log.V(2).Info("VF representor does not exist yet, which is tolerated", "entry", entry.Name, "details", err.Error())
			// The entry is Ready although its interface is not connected. RepresentorPresent tells that.
			conditions.AddTrue(condView, conditions.TypeReady)
			entryStatus.SetObservedSpecHash(entry)
			return &vfRepresentorMissingError{entry: entry.Name}
		}
		log.Error(err, "failed to reconcile interface", "entry", entry.Name)
		message := conditions.ConditionMessage(fmt.Sprintf("Error occurred: %v", err))
		if vfRepresentorMissing {
			// The lookup error lists every ECPF candidate. It is logged above. The status tells what is missing
			// instead, in the entry and in the conditions of the NodeServiceInterfaces.
			message = conditions.ConditionMessage(vfRepresentorMissingMessage(entry.GetVF()))
			err = fmt.Errorf("entry %s: %s", entry.Name, message)
		}
		conditions.AddFalse(condView, conditions.TypeReady, conditions.ReasonError, message)
		entryStatus.SetObservedSpecHash(entry)
		return err
	}
	conditions.AddTrue(condView, conditions.TypeReady)
	entryStatus.SetObservedSpecHash(entry)
	return nil
}

// Reconcile moves the current state of the cluster closer to the desired state.
func (r *NodeServiceInterfacesReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	log := ctrllog.FromContext(ctx)
	log.V(4).Info("reconciling")
	if req.Namespace != utils.NSIObjectsNamespace {
		return requeueDone()
	}
	nsi := &dpuservicev1.NodeServiceInterfaces{}

	if err := r.Client.Get(ctx, req.NamespacedName, nsi); err != nil {
		if apierrors.IsNotFound(err) {
			return requeueDone()
		}
		log.Error(err, "failed to get NodeServiceInterfaces")
		return requeueError()
	}

	ctx, endSpan := tracing.ReconcileSpan(ctx, NodeServiceInterfacesController, nsi)
	defer endSpan(&reterr)

	orig := nsi.DeepCopy()
	conditions.EnsureConditions(nsi, dpuservicev1.NodeServiceInterfacesConditions)
	// Defer a patch call to always patch the object when Reconcile exits.
	defer func() {
		log.V(4).Info("Patching")
		if err := r.patch(ctx, orig, nsi); err != nil && !apierrors.IsNotFound(err) {
			// Removing the last finalizer can race the object's deletion, so a NotFound here is expected, not a failure.
			reterr = kerrors.NewAggregate([]error{reterr, err})
		}
	}()

	if !nsi.ObjectMeta.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, nsi)
	}

	// Add finalizer if not set.
	if !controllerutil.ContainsFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer) {
		controllerutil.AddFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
		return ctrl.Result{}, nil
	}

	pruneOrphanedEntryStatuses(nsi)

	var errs []error
	for i := range nsi.Spec.Interfaces {
		entry := &nsi.Spec.Interfaces[i]
		if err := r.reconcileEntry(ctx, nsi, entry); err != nil {
			errs = append(errs, err)
		}
	}

	missing, errs := splitVFRepresentorMissingErrors(errs)
	if len(errs) > 0 {
		err := kerrors.NewAggregate(errs)
		setFalseNodeServiceInterfacesReconciledCondition(err, nsi)
		tracing.Fail(ctx, err)
		return requeueError()
	}

	setTrueNodeServiceInterfacesReconciledCondition(nsi)
	if len(missing) > 0 {
		// A tolerated VF representor is still missing. Its representor can appear at any time without an event, so
		// keep re-checking.
		return ctrl.Result{RequeueAfter: requeueIntervalMissingRepresentor}, nil
	}
	return requeueSuccess()
}

// patch writes the status and the finalizer of nsi, return early if nothing has changed.
func (r *NodeServiceInterfacesReconciler) patch(ctx context.Context, orig, nsi *dpuservicev1.NodeServiceInterfaces) error {
	conditions.SetSummary(nsi)
	nsi.Status.ObservedGeneration = nsi.Generation
	hasFinalizer := controllerutil.ContainsFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
	// A deleted slice without other finalizers is gone once ours is removed, nobody reads its status anymore.
	if !nsi.DeletionTimestamp.IsZero() && len(nsi.Finalizers) == 0 {
		return r.patchFinalizer(ctx, orig, false)
	}

	stored, err := r.patchStatus(ctx, orig, nsi)
	if err != nil {
		return err
	}
	return r.patchFinalizer(ctx, stored, hasFinalizer)
}

// patchStatus writes the status of nsi if it changed and returns the latest stored object it knows.
// sfc-controller is the only writer of the status, so the patch has no optimistic lock. With a lock every status
// write raced the spec writes of servicechainset, and its retries read the same stale cache.
func (r *NodeServiceInterfacesReconciler) patchStatus(ctx context.Context, orig, nsi *dpuservicev1.NodeServiceInterfaces) (*dpuservicev1.NodeServiceInterfaces, error) {
	if equality.Semantic.DeepEqual(orig.Status, nsi.Status) {
		return orig, nil
	}
	if err := r.Client.Status().Patch(ctx, nsi, client.MergeFrom(orig), client.FieldOwner(NodeServiceInterfacesController)); err != nil {
		return nil, fmt.Errorf("failed to patch status: %w", err)
	}
	return nsi, nil
}

// patchFinalizer adds or removes the controller's finalizer on the stored object.
// The merge patch replaces the whole list, so the optimistic lock keeps the finalizers of others.
func (r *NodeServiceInterfacesReconciler) patchFinalizer(ctx context.Context, stored *dpuservicev1.NodeServiceInterfaces, add bool) error {
	nsi := stored.DeepCopy()
	var changed bool
	if add {
		changed = controllerutil.AddFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
	} else {
		changed = controllerutil.RemoveFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
	}
	if !changed {
		return nil
	}
	patch := client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{})
	if err := r.Client.Patch(ctx, nsi, patch, client.FieldOwner(NodeServiceInterfacesController)); err != nil {
		return fmt.Errorf("failed to patch finalizers: %w", err)
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
// The controller is only registered when the NSIPathForSFC feature gate is enabled.
func (r *NodeServiceInterfacesReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Register the spec.node index unconditionally: the stale remover filters NSI objects
	// by node even when the feature gate (and this controller) are disabled.
	if err := utils.SetupNSINodeIndexer(context.Background(), mgr); err != nil {
		return err
	}

	if !features.Gates.Enabled(features.NSIPathForSFC) {
		return nil
	}

	nsiPredicate := predicate.NewPredicateFuncs(func(o client.Object) bool {
		nsi, ok := o.(*dpuservicev1.NodeServiceInterfaces)
		if !ok {
			return false
		}

		return isSFCNodeShard(nsi, r.NodeName)
	})

	return ctrl.NewControllerManagedBy(mgr).
		For(
			&dpuservicev1.NodeServiceInterfaces{},
			// Own status writes would reconcile the slice again, against a cache that may not have them yet. Entry
			// state on the DPU is checked again by the periodic requeue. The start of the deletion moves the
			// generation.
			builder.WithPredicates(nsiPredicate,
				predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, predicateutils.FinalizersChanged())),
		).
		Complete(r)
}

// setRepresentorPresentCondition sets the RepresentorPresent condition of obj from the result of connecting the
// interface of entry. The condition is only False for a problem with the representor: a failure in OVS does not
// change it, and is reported in the condition that tells whether the interface is reconciled.
func setRepresentorPresentCondition(obj conditions.GetSet, entry interfaceEntrySpec, err error) {
	var lookupErr *representorLookupError
	switch {
	case !errors.As(err, &lookupErr):
		// The interface is connected, or it failed in OVS. In both cases the lookup found the representor, or
		// the interface type has no representor lookup.
		conditions.AddTrue(obj, dpuservicev1.RepresentorPresent)
	case isVFRepresentorMissing(entry, err):
		conditions.AddFalse(obj, dpuservicev1.RepresentorPresent, conditions.ReasonPending, conditions.ConditionMessage(vfRepresentorMissingMessage(entry.GetVF())))
	case errors.Is(err, ecpf.ErrRepresentorNotFound):
		// The lookup worked and found no representor. Nothing creates it later, so this is an error.
		conditions.AddFalse(obj, dpuservicev1.RepresentorPresent, conditions.ReasonError, representorNotFoundMessage)
	default:
		// The lookup itself failed, so it does not tell whether the representor exists.
		conditions.AddFalse(obj, dpuservicev1.RepresentorPresent, conditions.ReasonError, representorNotCheckedMessage)
	}
}

// toleratesMissingRepresentor reports whether the VF entry is Ready although its representor does not exist
// yet. The setting comes from the DPUServiceInterface.
func toleratesMissingRepresentor(entry *dpuservicev1.InterfaceEntry) bool {
	return isVFInterface(entry) && entry.GetVF().MissingRepresentorPolicy == dpuservicev1.MissingRepresentorPolicyTolerate
}

// isVFInterface reports whether entry is a VF, whose representor can appear later: it only exists once the VF
// is created. The controller number of the VF does not matter. It cannot tell reliably whether the host or the
// DPU creates the VF, because the controller numbers differ between devices.
// The entry is a NodeServiceInterfaces entry or a legacy ServiceInterface.
func isVFInterface(entry interfaceEntrySpec) bool {
	return entry.GetInterfaceType() == dpuservicev1.InterfaceTypeVF && entry.GetVF() != nil
}

// vfRepresentorMissingMessage returns the message of the RepresentorPresent condition of a VF whose representor
// does not exist yet. It is the message of the condition that fails because of that as well: Ready of a
// NodeServiceInterfaces entry, and ServiceInterfaceReconciled of a legacy ServiceInterface. It names the VF,
// because a wrong pfID, vfID or controllerNumber looks the same as a VF that is not created yet.
func vfRepresentorMissingMessage(vf *dpuservicev1.VF) string {
	return fmt.Sprintf("Representor (controller %d, PF %d, VF %d) does not exist yet.",
		vf.NICSelector.GetControllerNumber(), vf.PFID, vf.VFID)
}

// isVFRepresentorMissing reports whether err means that the representor of a VF entry does not exist yet.
// For every other entry a missing representor is an error.
func isVFRepresentorMissing(entry interfaceEntrySpec, err error) bool {
	return isVFInterface(entry) && errors.Is(err, ecpf.ErrRepresentorNotFound)
}

// vfRepresentorMissingError marks a VF interface entry whose representor does not exist on the DPU yet, while
// the entry tolerates that. The entry is Ready, so this is not a failure.
type vfRepresentorMissingError struct {
	entry string
}

func (e *vfRepresentorMissingError) Error() string {
	return fmt.Sprintf("NodeServiceInterfaces entry %s is waiting for its VF representor", e.entry)
}

// splitVFRepresentorMissingErrors separates the entries whose missing VF representor is tolerated from real errors.
func splitVFRepresentorMissingErrors(errs []error) (missing []string, remaining []error) {
	for _, err := range errs {
		var missingErr *vfRepresentorMissingError
		if errors.As(err, &missingErr) {
			missing = append(missing, missingErr.entry)
			continue
		}
		remaining = append(remaining, err)
	}
	return missing, remaining
}
