/*
Copyright 2024 NVIDIA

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

package dpuset

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/digest"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/events"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/util/reboot"
	"github.com/nvidia/doca-platform/internal/release"
	"github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/internal/utils/tracing"
	"github.com/nvidia/doca-platform/pkg/conditions"

	"github.com/fluxcd/pkg/runtime/patch"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// controller name that will be used when
	DPUSetControllerName = "dpuset"
)

type DPUSetOptions struct {
	DPUInstallInterface    string
	MaxUnavailableDPUNodes int32
}

// DPUSetReconciler reconciles a DPUSet object
type DPUSetReconciler struct {
	client.Client
	// APIReader bypasses the informer cache for targeted freshness checks
	// (e.g. confirming whether a cached DPUFlavor generation lags behind a
	// DPU's AppliedFlavorGeneration). Populated automatically in SetupWithManager.
	APIReader client.Reader
	Options   DPUSetOptions
	Scheme    *runtime.Scheme
	Recorder  record.EventRecorder
}

// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=dpusets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=dpusets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=dpusets/finalizers,verbs=update
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=dpuflavors,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=dpuflavortemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=dpudevices,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=dpunodes,verbs=get;list;watch

func (r *DPUSetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconcile")

	dpuSet := &provisioningv1.DPUSet{}
	if err := r.Get(ctx, req.NamespacedName, dpuSet); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get DPUSet %w", err)
	}

	ctx, endSpan := tracing.ReconcileSpan(ctx, DPUSetControllerName, dpuSet)
	defer endSpan(&reterr)
	ctx = tracing.WithTriggers(ctx, dpuSet, traceOptionsOf)

	patcher := patch.NewSerialPatcher(dpuSet, r.Client)
	// Defer a patch call to always patch the object when Reconcile exits.
	defer func() {
		logger.Info("Patching")
		// DPUFlavorTemplateExists is reported for visibility, the DPUs already provisioned keep the
		// DPUSet Ready.
		conditions.SetSummary(dpuSet, conditions.ExcludeFromSummary(provisioningv1.ConditionDPUFlavorTemplateExists))
		if err := patcher.Patch(ctx, dpuSet,
			patch.WithFieldOwner(DPUSetControllerName),
			patch.WithStatusObservedGeneration{},
			patch.WithOwnedConditions{Conditions: conditions.TypesAsStrings(provisioningv1.DPUSetOwnedConditions)},
		); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, err})
		}
	}()

	conditions.EnsureConditions(dpuSet, provisioningv1.DPUSetConditions)

	if !dpuSet.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.reconcileDelete(ctx, dpuSet)
	}

	return r.Handle(ctx, dpuSet)
}

// validateDPUSet runs the pre-checks the controller requires before it manages DPUs for the
// DPUSet, reporting a failed check on ConditionDPUSetReconciled. Every check here must be
// decidable from the DPUSet spec and the controller's own configuration, so that a failure
// is user-actionable and cannot be resolved by retrying.
//
// Checks that parse part of the spec return what they parsed, so the rest of the reconcile
// reuses it instead of parsing again.
func (r *DPUSetReconciler) validateDPUSet(dpuSet *provisioningv1.DPUSet) (dpuSetSelectors, error) {
	if r.Options.DPUInstallInterface == string(provisioningv1.InstallViaRedFish) {
		if dpuSet.Spec.DPUTemplate.Spec.NodeEffect.IsCustomLabel() || dpuSet.Spec.DPUTemplate.Spec.NodeEffect.IsTaint() || dpuSet.Spec.DPUTemplate.Spec.NodeEffect.IsDrain() {
			message := fmt.Sprintf("NodeEffect is not allowed to be %s when using RedFish Install Interface", dpuSet.Spec.DPUTemplate.Spec.NodeEffect.String())
			conditions.AddFalse(dpuSet, provisioningv1.ConditionDPUSetReconciled, conditions.ReasonError, conditions.ConditionMessage(message))
			return dpuSetSelectors{}, fmt.Errorf("invalid NodeEffect: %s", message)
		}
	}

	selectors, err := parseDPUSetSelectors(dpuSet)
	if err != nil {
		conditions.AddFalse(dpuSet, provisioningv1.ConditionDPUSetReconciled, conditions.ReasonError, conditions.ConditionMessage(err.Error()))
		return dpuSetSelectors{}, err
	}

	return selectors, nil
}

// reconcileDelete deletes the DPUs of the DPUSet and reports the ones that still exist on
// ConditionDPUSetReconciled. The DPUSet finalizer is removed once none is left.
func (r *DPUSetReconciler) reconcileDelete(ctx context.Context, dpuSet *provisioningv1.DPUSet) error {
	logger := log.FromContext(ctx)
	logger.Info("Reconcile Delete DPUSet")

	dpuList := &provisioningv1.DPUList{}
	if err := r.List(ctx, dpuList, client.MatchingLabels{
		cutil.DPUSetNameLabel:      dpuSet.Name,
		cutil.DPUSetNamespaceLabel: dpuSet.Namespace,
	}); err != nil {
		return fmt.Errorf("failed to list DPUs %w", err)
	}

	// Processing logic:
	// - Iterate over all DPUs.
	// - If a DPU is already in deletion, log the event and skip it.
	// - Otherwise, initiate deletion.
	// - After the loop, report the DPUs that still exist. The DPU watch triggers the next reconcile.
	for _, dpu := range dpuList.Items {
		if !dpu.DeletionTimestamp.IsZero() {
			logger.Info("Waiting for DPU deletion", "DPU", dpu.Name)
			continue
		}

		// A DPU that is not found is already gone.
		if err := r.Delete(ctx, &dpu); client.IgnoreNotFound(err) != nil {
			logger.Error(err, "Failed to delete DPU", "DPU", dpu.Name)
			conditions.AddFalse(dpuSet, provisioningv1.ConditionDPUSetReconciled, conditions.ReasonAwaitingDeletion,
				conditions.ConditionMessage(fmt.Sprintf("Failed to delete DPU %s: %s", dpu.Name, err.Error())))
			return fmt.Errorf("failed to delete DPU %w", err)
		}

		logger.Info("Delete DPU", "DPU", dpu.Name)
	}
	if remaining := len(dpuList.Items); remaining > 0 {
		conditions.AddFalse(dpuSet, provisioningv1.ConditionDPUSetReconciled, conditions.ReasonAwaitingDeletion,
			conditions.ConditionMessage(fmt.Sprintf("%d DPU(s) still exist", remaining)))
		return nil
	}

	// All owned DPUs are gone, so release this DPUSet's protection finalizer from
	// any BlueFieldSoftware that still carries it.
	if err := r.removeBlueFieldSoftwareFinalizer(ctx, dpuSet, nil); err != nil {
		return err
	}

	if err := r.cleanupCollisionLabels(ctx, dpuSet); err != nil {
		return fmt.Errorf("failed to clean up collision labels: %w", err)
	}

	controllerutil.RemoveFinalizer(dpuSet, provisioningv1.DPUSetFinalizer)

	return nil
}

// addBlueFieldSoftwareFinalizer places this DPUSet's protection finalizer on the
// referenced BlueFieldSoftware. No-op when no BlueFieldSoftware is referenced.
func (r *DPUSetReconciler) addBlueFieldSoftwareFinalizer(ctx context.Context, dpuSet *provisioningv1.DPUSet) error {
	if dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware == nil || dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware.Name == "" {
		return nil
	}
	bfsName := dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware.Name
	finalizer := provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)

	bluefieldSoftware := &provisioningv1.BlueFieldSoftware{}
	if err := r.Get(ctx, types.NamespacedName{
		Name:      bfsName,
		Namespace: dpuSet.Namespace,
	}, bluefieldSoftware); err != nil {
		return fmt.Errorf("failed to get BlueFieldSoftware: %w", err)
	}
	if controllerutil.AddFinalizer(bluefieldSoftware, finalizer) {
		if err := r.Update(ctx, bluefieldSoftware); err != nil {
			return fmt.Errorf("failed to update BlueFieldSoftware: %w", err)
		}
	}
	return nil
}

// removeBlueFieldSoftwareFinalizer releases this DPUSet's protection finalizer from
// BlueFieldSoftware objects in the namespace, skipping every name in keep.
// NotFound on an individual update is ignored so callers are not blocked when an
// object is already gone.
func (r *DPUSetReconciler) removeBlueFieldSoftwareFinalizer(ctx context.Context, dpuSet *provisioningv1.DPUSet, keep map[string]struct{}) error {
	finalizer := provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)

	bfsList := &provisioningv1.BlueFieldSoftwareList{}
	if err := r.List(ctx, bfsList, client.InNamespace(dpuSet.Namespace)); err != nil {
		return fmt.Errorf("failed to list BlueFieldSoftware: %w", err)
	}
	for i := range bfsList.Items {
		bfs := &bfsList.Items[i]
		if _, ok := keep[bfs.Name]; ok {
			continue
		}
		if controllerutil.RemoveFinalizer(bfs, finalizer) {
			if err := r.Update(ctx, bfs); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return fmt.Errorf("failed to update BlueFieldSoftware %s: %w", bfs.Name, err)
			}
		}
	}
	return nil
}

// cleanupCollisionLabels removes this DPUSet's collision label from all DPUs that have it.
func (r *DPUSetReconciler) cleanupCollisionLabels(ctx context.Context, dpuSet *provisioningv1.DPUSet) error {
	collisionKey := cutil.GenerateDPUSetCollisionLabelKey(dpuSet.Name)
	dpuList := &provisioningv1.DPUList{}
	if err := r.List(ctx, dpuList, client.InNamespace(dpuSet.Namespace), client.MatchingLabels{
		collisionKey: "true",
	}); err != nil {
		return fmt.Errorf("failed to list DPUs with collision label for DPUSet %s: %w", dpuSet.Name, err)
	}
	for i := range dpuList.Items {
		if err := r.removeCollisionLabel(ctx, &dpuList.Items[i], collisionKey); err != nil {
			return fmt.Errorf("failed to remove collision label from DPU %s: %w", dpuList.Items[i].Name, err)
		}
	}
	return nil
}

// Handle reconciles a DPUSet that is not being deleted. A failure is reported on
// ConditionDPUSetReconciled.
func (r *DPUSetReconciler) Handle(ctx context.Context, dpuSet *provisioningv1.DPUSet) (_ ctrl.Result, reterr error) {
	logger := log.FromContext(ctx)

	// DPUsReady may still hold the verdict on the previous spec. Report the failure, so Ready
	// is not True for a spec whose DPUs were not checked.
	defer func() {
		if reterr != nil {
			conditions.AddFalse(dpuSet, provisioningv1.ConditionDPUSetReconciled, conditions.ReasonError,
				conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", reterr.Error())))
		}
	}()

	selectors, err := r.validateDPUSet(dpuSet)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to validate DPUSet %w", err)
	}

	dpuClusterList := &provisioningv1.DPUClusterList{}
	if err := r.List(ctx, dpuClusterList); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to list DPUClusters %w", err)
	}

	setDPUTemplateSpecHashLabel(dpuSet)

	// Add the DPUSet finalizer in memory and return so the deferred patch persists
	// it before anything else. Do not attach the BlueFieldSoftware finalizer on
	// this pass: that update is written immediately, and a failed DPUSet patch
	// would leave it on BlueFieldSoftware without the DPUSet finalizer. The next
	// reconcile, once the DPUSet finalizer is present, attaches it below before
	// getDPUDeviceMap, cluster-metadata validation, and GetDPUsMap: those can
	// return early, and a metadata conflict returns success so a later attempt
	// would not be retried.
	if !controllerutil.ContainsFinalizer(dpuSet, provisioningv1.DPUSetFinalizer) {
		controllerutil.AddFinalizer(dpuSet, provisioningv1.DPUSetFinalizer)
		return ctrl.Result{}, nil
	}
	if err := r.addBlueFieldSoftwareFinalizer(ctx, dpuSet); err != nil {
		return ctrl.Result{}, err
	}

	// Get dpuDevice map by dpuNodeSelector and dpuSelector
	dpuDeviceMap, err := r.getDPUDeviceMap(ctx, dpuSet, selectors)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get DPUDevice map %w", err)
	}
	logger.Info(fmt.Sprintf("DPUSet %s/%s selected %d DPUDevices", dpuSet.Namespace, dpuSet.Name, len(dpuDeviceMap)))

	if err := r.validateDPUClusterMetadata(dpuSet, dpuDeviceMap); err != nil {
		conditions.AddFalse(dpuSet, provisioningv1.ConditionDPUSetReconciled,
			conditions.ConditionReason("ClusterMetadataConflict"), conditions.ConditionMessage(err.Error()))
		r.Recorder.Eventf(dpuSet, corev1.EventTypeWarning, events.EventClusterMetadataConflictReason, "%v", err)
		return ctrl.Result{}, nil
	}

	// Get dpu map which are owned by dpuset
	dpuMap, err := r.GetDPUsMap(ctx, dpuSet)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get DPU map %w", err)
	}

	// Drop stale finalizers left on a previously referenced BlueFieldSoftware after an edit.
	// The current reference was protected above, before steps that can return early.
	// Software still named by an owned DPU stays protected: OnDelete keeps old DPUs
	// indefinitely, and RollingUpdate keeps them until each one is replaced.
	keepBFS := make(map[string]struct{}, len(dpuMap)+1)
	if dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware != nil {
		keepBFS[dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware.Name] = struct{}{}
	}
	for _, dpu := range dpuMap {
		if name := ptr.Deref(dpu.Spec.BlueFieldSoftware, ""); name != "" {
			keepBFS[name] = struct{}{}
		}
	}
	if err := r.removeBlueFieldSoftwareFinalizer(ctx, dpuSet, keepBFS); err != nil {
		return ctrl.Result{}, err
	}

	// Template mode: surface whether the referenced DPUFlavorTemplate exists on
	// ConditionDPUFlavorTemplateExists.
	if err := r.reconcileDPUFlavorTemplateCondition(ctx, dpuSet); err != nil {
		return ctrl.Result{}, err
	}

	dpusCreated, dpusOwnedByOtherDPUSet, err := r.createMissingDPUs(ctx, dpuSet, dpuDeviceMap, dpuMap)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.removeStaleCollisionLabels(ctx, dpuSet, dpuDeviceMap); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.deleteStaleDPUs(ctx, dpuSet, dpuDeviceMap, dpuMap); err != nil {
		return ctrl.Result{}, err
	}

	// handle rolling update
	dpuMap, err = r.GetDPUsMap(ctx, dpuSet)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get DPUs %w", err)
	}

	// Template mode: evaluate every template-mode DPU once and share the result across the
	// strategy and outdated-status passes below. templateEvals (not dpuMap labels) is the source
	// of truth for template decisions this reconcile; see evalTemplateDPUs. Nil for static flavors.
	templateEvals := r.evalTemplateDPUs(ctx, dpuSet, dpuMap)

	// Template mode: patch stale hash labels for unchanged renders and record
	// non-disruptive render-failure annotations. Disruptive divergence is handled
	// by the strategy below via computeDPUDrift.
	if err := r.reconcileTemplateDPUs(ctx, dpuSet, dpuMap, templateEvals); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to reconcile template DPUs %w", err)
	}

	// Devices this DPUSet will not own a DPU for are not missing CRs. Counting them
	// would fill MaxUnavailableDPUNodes and block both deletes and in-place marks.
	provisionableDPUs := provisionableDPUCount(dpuSet, dpuDeviceMap, dpusOwnedByOtherDPUSet)

	switch dpuSet.Spec.Strategy.Type {
	case provisioningv1.OnDeleteStrategyType:
		r.onDelete(ctx, dpuSet, dpuMap, dpuClusterList.Items)
	case provisioningv1.RollingUpdateStrategyType:
		if err := r.rolloutRolling(ctx, dpuSet, dpuMap, provisionableDPUs, dpuClusterList.Items, templateEvals); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to rollout DPU %w", err)
		}
	default:
		return ctrl.Result{}, fmt.Errorf("unsupported strategy type %q", dpuSet.Spec.Strategy.Type)
	}

	dpusUpdated, err := r.UpdateDPUs(ctx, dpuSet, dpuMap, dpuDeviceMap)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update DPUs %w", err)
	}

	outdatedStatus, err := r.reconcileDPUOutdatedStatus(ctx, dpuSet, dpuMap, dpuClusterList.Items, templateEvals)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to reconcile DPU Outdated status: %w", err)
	}

	// After strategy deletes and outdated writes, so a disruptive DPU is not also
	// marked in-place and the unavailable count includes DPUs removed this pass.
	if err := r.reconcileInPlaceReconfig(ctx, dpuSet, provisionableDPUs, outdatedStatus); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to reconcile in-place reconfig: %w", err)
	}

	// Check if any DPU changes were made (created or updated)
	dpusChanged := dpusCreated || dpusUpdated

	if err := r.UpdateDPUSetStatus(ctx, dpuSet, dpusChanged, len(dpuDeviceMap), dpusOwnedByOtherDPUSet, devicesWithoutSerialNumber(dpuSet, dpuDeviceMap)); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update DPUSet status: %w", err)
	}

	// Set last, so a reconcile that keeps failing leaves the condition False and does not
	// patch the status on every attempt.
	conditions.AddTrue(dpuSet, provisioningv1.ConditionDPUSetReconciled)
	return ctrl.Result{}, nil
}

// reconcileDPUOutdatedStatus writes (or clears) dpu.status.outdated on each DPU
// owned by the DPUSet and returns the resulting outdated status per DPU name so
// downstream passes in the same reconcile (notably reconcileInPlaceReconfig) do
// not observe stale status from a lagging informer cache. The struct is set
// whenever a disruptive template field has diverged (regardless of strategy) or
// a DPU's referenced DPUFlavor spec generation differs from what the DPU agent
// last applied; it is cleared when the DPU matches the template and applied
// flavor generation (or only the cluster-selector has drifted).
//
// The dpuMap argument is a snapshot captured earlier in the same reconcile,
// so entries can be stale by the time this method runs (e.g. rolloutRolling
// may have just deleted a DPU). We skip entries already marked
// for deletion in the snapshot, and tolerate NotFound on the status patch for
// DPUs that have been deleted since — there's nothing to update on the API
// server, and treating it as fatal would fail the whole reconcile.
func (r *DPUSetReconciler) reconcileDPUOutdatedStatus(ctx context.Context, dpuSet *provisioningv1.DPUSet,
	dpuMap map[string]provisioningv1.DPU, dpuClusters []provisioningv1.DPUCluster,
	templateEvals map[string]templateEval) (map[string]*provisioningv1.DPUOutdated, error) {
	logger := log.FromContext(ctx)
	flavorGenerations := make(map[string]int64)
	refreshedFlavors := make(map[string]struct{})
	// When inplace-reconfig=true is set, read flavor generations directly from
	// APIReader so a lagging informer cache cannot miss a recent DPUFlavor edit
	// and prematurely remove the one-shot annotation.
	forceFlavorRefresh := getInPlaceReconfigMode(dpuSet) == inPlaceReconfigModeOutdated
	outdatedStatus := make(map[string]*provisioningv1.DPUOutdated, len(dpuMap))
	for i := range dpuMap {
		dpu := dpuMap[i]
		if !dpu.DeletionTimestamp.IsZero() {
			continue
		}

		var appliedGen int64
		if dpu.Status.AgentStatus != nil {
			appliedGen = dpu.Status.AgentStatus.AppliedFlavorGeneration
		}
		flavorGen, err := r.getDPUFlavorGeneration(ctx, dpu.Namespace, dpu.Spec.DPUFlavor, appliedGen, forceFlavorRefresh, flavorGenerations, refreshedFlavors)
		if err != nil {
			return nil, fmt.Errorf("failed to get DPUFlavor (%s/%s) for outdated status: %w", dpu.Namespace, dpu.Spec.DPUFlavor, err)
		}
		eval := templateEvals[dpu.Name]
		if eval.updatedFlavorGeneration > flavorGen {
			flavorGen = eval.updatedFlavorGeneration
		}

		outdated, reason, msg := r.detectOutdated(*dpuSet, dpu, dpuClusters, eval, flavorGen)

		var desired *provisioningv1.DPUOutdated
		if outdated {
			desired = &provisioningv1.DPUOutdated{Reason: reason, Message: msg}
		}
		if !outdatedNeedsUpdate(dpu.Status.Outdated, desired) {
			outdatedStatus[dpu.Name] = dpu.Status.Outdated.DeepCopy()
			continue
		}

		if desired != nil {
			// Preserve TimeStamp across reconciles when Reason is unchanged so
			// it reflects when the current drift was first observed.
			if dpu.Status.Outdated != nil && dpu.Status.Outdated.Reason == desired.Reason {
				desired.TimeStamp = dpu.Status.Outdated.TimeStamp
			} else {
				desired.TimeStamp = metav1.Now()
			}
		}

		patched := dpu.DeepCopy()
		patched.Status.Outdated = desired

		logger.V(2).Info("Updating DPU Outdated status",
			"DPU", fmt.Sprintf("%s/%s", dpu.Namespace, dpu.Name),
			"outdated", outdated, "reason", reason)
		err = r.Status().Patch(ctx, patched, client.MergeFrom(&dpu), client.FieldOwner(DPUSetControllerName))
		switch {
		case err == nil:
			outdatedStatus[dpu.Name] = desired.DeepCopy()
		case apierrors.IsNotFound(err):
			// The DPU was deleted (likely by rolloutRolling or the user earlier
			// in this same reconcile) after we took the dpuMap snapshot.
			// Nothing to update; carry on with the remaining DPUs.
			logger.V(2).Info("Skipping DPU Outdated status patch; DPU no longer exists",
				"DPU", fmt.Sprintf("%s/%s", dpu.Namespace, dpu.Name))
		default:
			return nil, fmt.Errorf("failed to patch DPU (%s/%s) outdated status: %w", dpu.Namespace, dpu.Name, err)
		}
	}
	return outdatedStatus, nil
}

// getDPUFlavorGeneration returns metadata.generation for flavorName in
// namespace, memoized per reconcile in cache. Missing flavors return 0.
// When forceRefresh is true (e.g. an open inplace-reconfig=true request) or the
// cached generation is strictly less than minExpectedGen (e.g. a DPU already
// reported AppliedFlavorGeneration=2 before the DPUFlavor watch cache caught
// up) and APIReader is configured, it reads once from the API server so a
// lagging flavor cache cannot either miss a recent flavor edit or falsely flag
// an up-to-date DPU, while still detecting recreated flavors at a lower
// generation.
func (r *DPUSetReconciler) getDPUFlavorGeneration(ctx context.Context, namespace, flavorName string, minExpectedGen int64, forceRefresh bool, cache map[string]int64, refreshed map[string]struct{}) (int64, error) {
	if flavorName == "" {
		return 0, nil
	}
	key := types.NamespacedName{
		Namespace: namespace,
		Name:      flavorName,
	}
	gen, ok := cache[flavorName]
	if !ok {
		flavor := &provisioningv1.DPUFlavor{}
		reader := client.Reader(r.Client)
		if forceRefresh && r.APIReader != nil {
			reader = r.APIReader
			refreshed[flavorName] = struct{}{}
		}
		if err := reader.Get(ctx, key, flavor); err != nil {
			if apierrors.IsNotFound(err) {
				cache[flavorName] = 0
				return 0, nil
			}
			return 0, err
		}
		gen = flavor.Generation
		cache[flavorName] = gen
	}
	if _, alreadyRefreshed := refreshed[flavorName]; gen > 0 && gen < minExpectedGen && r.APIReader != nil && !alreadyRefreshed {
		refreshed[flavorName] = struct{}{}
		flavor := &provisioningv1.DPUFlavor{}
		if err := r.APIReader.Get(ctx, key, flavor); err != nil {
			if apierrors.IsNotFound(err) {
				cache[flavorName] = 0
				return 0, nil
			}
			return 0, err
		}
		gen = flavor.Generation
		cache[flavorName] = gen
	}
	return gen, nil
}

// outdatedNeedsUpdate reports whether dpu.status.outdated must be patched to
// reach the desired state. It returns true iff exactly one of curr/desired is
// nil, or both are non-nil with a different Reason or Message. TimeStamp is
// intentionally not compared because it is derived from Reason continuity.
func outdatedNeedsUpdate(curr, desired *provisioningv1.DPUOutdated) bool {
	if (curr == nil) != (desired == nil) {
		return true
	}
	if curr == nil {
		return false
	}
	return curr.Reason != desired.Reason || curr.Message != desired.Message
}

// SetupWithManager sets up the controller with the Manager.
func (r *DPUSetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&provisioningv1.DPUSet{}).
		Owns(&provisioningv1.DPU{}, builder.WithPredicates(tracing.IgnoreTraceOnlyUpdates())).
		Watches(&provisioningv1.DPUDevice{},
			handler.EnqueueRequestsFromMapFunc(r.resourceToDPUSetReq),
			builder.WithPredicates(tracing.IgnoreTraceOnlyUpdates())).
		Watches(&provisioningv1.DPUNode{},
			handler.EnqueueRequestsFromMapFunc(r.resourceToDPUSetReq)).
		Watches(&provisioningv1.DPUFlavor{},
			handler.EnqueueRequestsFromMapFunc(r.flavorToDPUSetReq)).
		Watches(&provisioningv1.DPUFlavorTemplate{},
			handler.EnqueueRequestsFromMapFunc(r.templateToDPUSetReq)).
		Watches(&provisioningv1.DPUCluster{},
			handler.EnqueueRequestsFromMapFunc(r.resourceToDPUSetReq)).
		Complete(r)
}

func (r *DPUSetReconciler) resourceToDPUSetReq(ctx context.Context, resource client.Object) []reconcile.Request {
	requests := make([]reconcile.Request, 0)
	dpuSetList := &provisioningv1.DPUSetList{}
	if err := r.List(ctx, dpuSetList); err == nil {
		for _, item := range dpuSetList.Items {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      item.GetName(),
					Namespace: item.GetNamespace(),
				}})
		}
	}
	return requests
}

func (r *DPUSetReconciler) flavorToDPUSetReq(ctx context.Context, resource client.Object) []reconcile.Request {
	flavor := resource.(*provisioningv1.DPUFlavor)
	dpuSetList := &provisioningv1.DPUSetList{}
	if err := r.List(ctx, dpuSetList); err != nil {
		return nil
	}
	ownerSetName := flavor.Labels[cutil.DPUSetNameLabel]
	ownerSetNS := flavor.Labels[cutil.DPUSetNamespaceLabel]
	if ownerSetNS == "" {
		ownerSetNS = flavor.Namespace
	}
	requests := []reconcile.Request{}
	for _, item := range dpuSetList.Items {
		staticMatch := ptr.Deref(item.Spec.DPUTemplate.Spec.DPUFlavor, "") == flavor.Name
		generatedMatch := ownerSetName != "" && item.Name == ownerSetName && item.Namespace == ownerSetNS
		if !staticMatch && !generatedMatch {
			continue
		}
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      item.GetName(),
				Namespace: item.GetNamespace(),
			},
		})
	}
	return requests
}

// dpuSetSelectors holds the label selectors parsed from a DPUSet's selector fields.
type dpuSetSelectors struct {
	node   labels.Selector
	device labels.Selector
}

// parseDPUSetSelectors converts the DPUSet's node and device selectors into label selectors.
// A failure means the spec carries a malformed selector, which retrying cannot fix, so it is
// reported on ConditionDPUSetReconciled by the caller.
func parseDPUSetSelectors(dpuSet *provisioningv1.DPUSet) (dpuSetSelectors, error) {
	// 1. Construct the label selector if dpuNodeSelector is specified
	nodeSelector := labels.Everything()
	if dpuSet.Spec.DPUNodeSelector != nil {
		var err error
		nodeSelector, err = metav1.LabelSelectorAsSelector(dpuSet.Spec.DPUNodeSelector)
		if err != nil {
			return dpuSetSelectors{}, fmt.Errorf("invalid dpuNodeSelector: %w", err)
		}
	}

	// 2. Construct the selector from dpuDeviceSelector (or deprecated dpuSelector) if it is specified
	deviceSelector := labels.Everything()
	// Prefer the new field, but fall back to deprecated field for backward compatibility
	if dpuSet.Spec.DPUDeviceSelector != nil {
		var err error
		deviceSelector, err = metav1.LabelSelectorAsSelector(dpuSet.Spec.DPUDeviceSelector)
		if err != nil {
			return dpuSetSelectors{}, fmt.Errorf("invalid dpuDeviceSelector: %w", err)
		}
	} else {
		//nolint:staticcheck // Intentionally using deprecated field for backward compatibility
		for key, value := range dpuSet.Spec.DPUSelector {
			req, err := labels.NewRequirement(key, selection.Equals, []string{value})
			if err != nil {
				return dpuSetSelectors{}, fmt.Errorf("invalid requirement for key %s: %w", key, err)
			}
			// Add the requirement to the selector
			deviceSelector = deviceSelector.Add(*req)
		}
	}

	return dpuSetSelectors{node: nodeSelector, device: deviceSelector}, nil
}

func (r *DPUSetReconciler) getDPUDeviceMap(ctx context.Context, dpuSet *provisioningv1.DPUSet, selectors dpuSetSelectors) (map[string]provisioningv1.DPUDevice, error) {
	dpuDeviceMap := make(map[string]provisioningv1.DPUDevice)

	dpuNodeList := &provisioningv1.DPUNodeList{}
	if err := r.List(ctx, dpuNodeList, &client.ListOptions{
		Namespace:     dpuSet.Namespace,
		LabelSelector: selectors.node,
	}); err != nil {
		return nil, fmt.Errorf("failed to list DPUNodes: %w", err)
	}

	// 3. List DPUDevices based on the constructed label selector
	for _, node := range dpuNodeList.Items {
		// Skip nodes that are being deleted
		if !node.DeletionTimestamp.IsZero() {
			continue
		}
		selector := selectors.device.DeepCopySelector()
		// Select DPUDevices belonging to the given DPUNode
		// DPUNodeNameLabel is required. Lack of it means many other labels are also missing, creating DPU for such DPUDevice ends up with failure
		nodeReq, err := labels.NewRequirement(provisioningv1.DPUNodeNameLabel, selection.Equals, []string{node.Name})
		if err != nil {
			return nil, fmt.Errorf("invalid requirement for key %s: %w", provisioningv1.DPUNodeNameLabel, err)
		}
		selector = selector.Add(*nodeReq)
		listOptions := client.ListOptions{
			Namespace:     dpuSet.Namespace,
			LabelSelector: selector,
		}
		dpuDeviceList := &provisioningv1.DPUDeviceList{}
		if err := r.List(ctx, dpuDeviceList, &listOptions); err != nil {
			return nil, fmt.Errorf("failed to list DPUDevices: %w", err)
		}
		// 4. Populate the device map
		for _, dpuDevice := range dpuDeviceList.Items {
			dpuDeviceMap[dpuDevice.Name] = dpuDevice
		}
	}
	return dpuDeviceMap, nil
}

func (r *DPUSetReconciler) GetDPUsMap(ctx context.Context, dpuSet *provisioningv1.DPUSet) (map[string]provisioningv1.DPU, error) {
	dpuMap := make(map[string]provisioningv1.DPU)
	dpuList := &provisioningv1.DPUList{}
	if err := r.List(ctx, dpuList, client.MatchingLabels{
		cutil.DPUSetNameLabel:      dpuSet.Name,
		cutil.DPUSetNamespaceLabel: dpuSet.Namespace,
	}); err != nil {
		return dpuMap, err
	}
	for _, dpu := range dpuList.Items {
		dpuMap[dpu.Spec.DPUDeviceName] = dpu
	}
	return dpuMap, nil
}

func (r *DPUSetReconciler) createDPU(ctx context.Context, dpuSet *provisioningv1.DPUSet, dpuDevice *provisioningv1.DPUDevice) error {
	logger := log.FromContext(ctx)
	dpuNodeName, ok := dpuDevice.Labels[provisioningv1.DPUNodeNameLabel]
	if !ok {
		return fmt.Errorf("missing label %s on DPUDevice %s", provisioningv1.DPUNodeNameLabel, dpuDevice.Name)
	}
	labels := map[string]string{
		cutil.DPUSetNameLabel:           dpuSet.Name,
		cutil.DPUSetNamespaceLabel:      dpuSet.Namespace,
		cutil.DPUDeviceNameLabel:        dpuDevice.Name,
		provisioningv1.DPUNodeNameLabel: dpuNodeName,
	}
	maps.Copy(labels, dpuSet.Labels)
	maps.Copy(labels, dpuDevice.Labels)
	owner := metav1.NewControllerRef(dpuSet, provisioningv1.GroupVersion.WithKind(provisioningv1.DPUSetKind))

	disruptiveLabels, disruptiveAnnotations := templateDisruptiveMaps(dpuSet)
	userLabels, userAnnotations, err := cutil.MergeDPUClusterNodeMetadata(dpuSet.Spec.DPUTemplate.Spec.Cluster, disruptiveLabels, disruptiveAnnotations, dpuDevice.Spec.Cluster)
	if err != nil {
		return fmt.Errorf("merge cluster metadata for DPUDevice %s: %w", dpuDevice.Name, err)
	}
	clusterNodeLabels := buildDPUClusterNodeLabels(userLabels, dpuNodeName, dpuDevice.Namespace)
	clusterSpec := provisioningv1.ClusterSpec{
		NodeLabels:      clusterNodeLabels,
		NodeAnnotations: copyStringMapIfNonEmpty(userAnnotations),
	}

	dpu := &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Name:            cutil.GenerateDPUName(dpuNodeName, dpuDevice.Name),
			Namespace:       dpuSet.Namespace,
			Labels:          labels,
			Annotations:     make(map[string]string),
			OwnerReferences: []metav1.OwnerReference{*owner},
		},
		Spec: provisioningv1.DPUSpec{
			DPUNodeName:   dpuNodeName,
			DPUDeviceName: dpuDevice.Name,
			NodeEffect:    dpuSet.Spec.DPUTemplate.Spec.NodeEffect,
			Cluster: provisioningv1.K8sCluster{
				ClusterSpec: clusterSpec,
			},
			DPUFlavor:    ptr.Deref(dpuSet.Spec.DPUTemplate.Spec.DPUFlavor, ""),
			AstraEnabled: dpuSet.Spec.DPUTemplate.Spec.AstraEnabled,
			SecureBoot:   dpuSet.Spec.DPUTemplate.Spec.SecureBoot,
			SerialNumber: dpuDevice.ResolvedSerialNumber(),
			PCIAddress:   dpuDevice.Status.PCIAddress,
		},
	}

	if dpuSet.Spec.DPUTemplate.Spec.BFB != nil && dpuSet.Spec.DPUTemplate.Spec.BFB.Name != "" {
		dpu.Spec.BFB = ptr.To(dpuSet.Spec.DPUTemplate.Spec.BFB.Name)
	}
	if dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware != nil && dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware.Name != "" {
		dpu.Spec.BlueFieldSoftware = ptr.To(dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware.Name)
	}

	if dpuSet.Spec.DPUTemplate.Spec.Cluster != nil && dpuSet.Spec.DPUTemplate.Spec.Cluster.Selector != nil {
		dpu.Spec.Cluster.Selector = dpuSet.Spec.DPUTemplate.Spec.Cluster.Selector.DeepCopy()
	}

	// do we really need this?
	for k, v := range dpuSet.Spec.DPUTemplate.Annotations {
		dpu.Annotations[k] = v
	}
	if v, ok := dpuSet.Spec.DPUTemplate.Annotations[reboot.HostPowerCycleRequireKey]; ok {
		dpu.Annotations[reboot.HostPowerCycleRequireKey] = v
	}
	// Set last applied labels and annotations on DPU
	err = cutil.SetAnnotationFromStringMap(&dpu.ObjectMeta, cutil.LastAppliedLabelsOnDPUKey, userLabels)
	if err != nil {
		return fmt.Errorf("failed to set last applied labels on DPU (%s/%s): %w", dpu.Namespace, dpu.Name, err)
	}
	err = cutil.SetAnnotationFromStringMap(&dpu.ObjectMeta, cutil.LastAppliedAnnotationsOnDPUKey, userAnnotations)
	if err != nil {
		return fmt.Errorf("failed to set last applied annotations on DPU (%s/%s): %w", dpu.Namespace, dpu.Name, err)
	}
	// After the template annotation copy, so a template traceparent cannot replace the device's
	// trace. A rollout stamps the cause of a recreate onto the device before deleting the DPU.
	tracing.InjectTrigger(ctx, dpu)
	if isTemplateMode(dpuSet) {
		if err := r.createTemplateModeDPU(ctx, dpuSet, dpuDevice, dpu); err != nil {
			return err
		}
	} else if err := r.Create(ctx, dpu); err != nil {
		return err
	}
	msg := fmt.Sprintf("Created DPU: (%s/%s)", dpu.Namespace, dpu.Name)
	logger.V(2).Info(msg)
	r.Recorder.Eventf(dpuSet, corev1.EventTypeNormal, events.EventSuccessfulCreateDPUReason, msg)

	return nil
}

func (r *DPUSetReconciler) updatePCIAddress(ctx context.Context, dpu *provisioningv1.DPU, dpuDevice *provisioningv1.DPUDevice) error {
	if dpuDevice.Status.PCIAddress == nil ||
		(dpu.Spec.PCIAddress != nil && *dpu.Spec.PCIAddress == *dpuDevice.Status.PCIAddress) {
		return nil
	}
	log.FromContext(ctx).Info(fmt.Sprintf("Updating PCI address of DPU(%s/%s) to %s", dpu.Namespace, dpu.Name, *dpuDevice.Status.PCIAddress))
	patcher := patch.NewSerialPatcher(dpu, r.Client)
	dpu.Spec.PCIAddress = dpuDevice.Status.PCIAddress
	tracing.RecordTrigger(ctx, dpu, dpuDevice)
	tracing.InjectTrigger(ctx, dpu)
	return patcher.Patch(ctx, dpu)
}

// maxReportedDPUs caps how many DPU names the cluster-selector drift event lists; the V(3) log
// carries the full list.
const maxReportedDPUs = 3

// onDelete reports cluster-selector drift and deletes nothing. A DPU keeps its DPUCluster for
// life (one is allocated only while spec.cluster.Name is empty, see dpu/state/initializing.go),
// so deleting here would reprovision the whole set at once, which is what OnDelete prevents.
func (r *DPUSetReconciler) onDelete(ctx context.Context, dpuSet *provisioningv1.DPUSet, dpuMap map[string]provisioningv1.DPU, dpuClusters []provisioningv1.DPUCluster) {
	if dpuSet.Spec.DPUTemplate.Spec.Cluster == nil {
		return
	}
	var stuck []string
	for _, dpu := range dpuMap {
		if !dpu.DeletionTimestamp.IsZero() {
			continue
		}
		if !matchDPUClusterSelector(dpuSet.Spec.DPUTemplate.Spec.Cluster.Selector, dpu.Spec.Cluster, dpuClusters) {
			stuck = append(stuck, fmt.Sprintf("%s (DPUCluster %s/%s)", dpu.Name, dpu.Spec.Cluster.Namespace, dpu.Spec.Cluster.Name))
		}
	}
	if len(stuck) == 0 {
		return
	}
	// Sorted, and reported once per reconcile: dpuMap iteration order varies, and the recorder
	// throttles Warnings per object, so one event per DPU would drop most of them and starve
	// every other Warning on this DPUSet.
	slices.Sort(stuck)
	msg := fmt.Sprintf("%d DPU(s) no longer satisfy the cluster selector (their DPUCluster stopped matching it, or is gone); delete them to move them: ", len(stuck))
	log.FromContext(ctx).V(3).Info(msg + strings.Join(stuck, ", "))
	if len(stuck) > maxReportedDPUs {
		stuck = append(stuck[:maxReportedDPUs:maxReportedDPUs], fmt.Sprintf("and %d more", len(stuck)-maxReportedDPUs))
	}
	r.Recorder.Eventf(dpuSet, corev1.EventTypeWarning, events.EventClusterSelectorChangePendingReason, "%s", msg+strings.Join(stuck, ", "))
}

// rolloutRolling deletes drifted DPUs so they can be recreated from the DPUSet
// template. Concurrency is MaxUnavailableDPUNodes (minimum 1, capped at
// totalDPUDevices). totalDPUDevices counts only devices this DPUSet is expected
// to own. Unavailable slots are those devices with no CR, CRs that are not Ready
// or already deleting, and Ready CRs already marked inProgress. That mark still
// shows Ready until the DPU controller leaves the phase, and it shares this
// budget with deletes. Disruptive drift on that DPU reuses its slot.
func (r *DPUSetReconciler) rolloutRolling(ctx context.Context, dpuSet *provisioningv1.DPUSet,
	dpuMap map[string]provisioningv1.DPU, totalDPUDevices int, dpuClusters []provisioningv1.DPUCluster,
	templateEvals map[string]templateEval) error {
	maxUnavailable := int(r.Options.MaxUnavailableDPUNodes)
	if maxUnavailable < 1 {
		maxUnavailable = 1
	} else if maxUnavailable > totalDPUDevices {
		maxUnavailable = totalDPUDevices
	}

	// The DPUs that have deleted should be considered as unavailable DPUs.
	// A Ready DPU marked inProgress occupies a slot as well: its Ready condition
	// stays True until the DPU controller takes it out of service.
	// The count can exceed totalDPUDevices when an excluded device, such as an
	// Astra-incompatible one, still has an owned DPU. Those extra DPUs are not
	// free slots.
	unavailable := totalDPUDevices - len(dpuMap)
	if unavailable < 0 {
		unavailable = 0
	}
	for _, dpu := range dpuMap {
		if isUnavailable(&dpu) || inProgressStillReady(&dpu) {
			unavailable++
		}
	}

	for _, dpu := range dpuMap {
		drift := r.computeDPUDrift(*dpuSet, dpu, dpuClusters, templateEvals[dpu.Name])
		if drift.empty() {
			continue
		}
		tracing.RecordTrigger(ctx, deviceOfDPU(&dpu), rolloutTraceSource(dpuSet, &dpu, dpuClusters, drift, templateEvals[dpu.Name]))

		// inProgressStillReady already contributes to unavailable, so deleting it
		// does not take a second slot.
		alreadyUnavailable := isUnavailable(&dpu) || inProgressStillReady(&dpu)
		if !alreadyUnavailable && unavailable >= maxUnavailable {
			continue
		}

		failedMsg := fmt.Sprintf("Failed to Delete DPU: (%s/%s) from DPUNode %s", dpu.Namespace, dpu.Name, dpu.Spec.DPUNodeName)
		successMsg := fmt.Sprintf("Delete DPU: (%s/%s) from DPUNode %s", dpu.Namespace, dpu.Name, dpu.Spec.DPUNodeName)
		if err := r.stampDeviceTrace(ctx, &dpu); err != nil {
			return err
		}
		if err := r.Delete(ctx, &dpu); err != nil {
			r.Recorder.Eventf(dpuSet, corev1.EventTypeNormal, events.EventFailedDeleteDPUReason, failedMsg)
			return err
		}
		r.Recorder.Eventf(dpuSet, corev1.EventTypeNormal, events.EventSuccessfulDeleteDPUReason, successMsg)
		if !alreadyUnavailable {
			unavailable++
		}
	}
	return nil
}

// rolloutTraceSource returns the object whose trace the DPU recreated for drift continues. A
// drift caused only by the generated DPUFlavor continues the changed DPUFlavorTemplate's trace,
// or returns nil for a DPUDevice.spec.values change, which keeps the DPUDevice's own trace. A
// drift caused only by the cluster selector is resolved by clusterSelectorTraceSource. Every other
// rollout continues the DPUSet's trace.
func rolloutTraceSource(dpuSet *provisioningv1.DPUSet, dpu *provisioningv1.DPU, dpuClusters []provisioningv1.DPUCluster, drift dpuDrift, eval templateEval) client.Object {
	switch {
	case slices.Equal(drift.Reasons, []dpuDriftReason{driftReasonDPUFlavor}):
		switch {
		case eval.valuesOnly:
			return nil
		case eval.changedTemplate != nil:
			return eval.changedTemplate
		}
	case slices.Equal(drift.Reasons, []dpuDriftReason{driftReasonClusterSelector}):
		return clusterSelectorTraceSource(dpuSet, dpu, dpuClusters)
	}
	return dpuSet
}

// clusterSelectorTraceSource returns the object whose change made the DPUCluster dpu is assigned to
// stop matching the DPUSet's cluster selector. It must be called before UpdateDPUs copies the
// template's selector onto dpu. The DPUSet changed the selector when dpu still carries a different
// one, or when dpu's template hash lags the DPUSet's; otherwise the assigned DPUCluster's labels
// changed. The DPUSet is returned when the assigned DPUCluster no longer exists.
func clusterSelectorTraceSource(dpuSet *provisioningv1.DPUSet, dpu *provisioningv1.DPU, dpuClusters []provisioningv1.DPUCluster) client.Object {
	var selector *metav1.LabelSelector
	if cluster := dpuSet.Spec.DPUTemplate.Spec.Cluster; cluster != nil {
		selector = cluster.Selector
	}
	if !reflect.DeepEqual(dpu.Spec.Cluster.Selector, selector) ||
		dpu.Labels[cutil.DPUSetDPUTemplateSpecHashLabelKey] != dpuSet.Labels[cutil.DPUSetDPUTemplateSpecHashLabelKey] {
		return dpuSet
	}
	for i := range dpuClusters {
		if dpuClusters[i].Name == dpu.Spec.Cluster.Name && dpuClusters[i].Namespace == dpu.Spec.Cluster.Namespace {
			return &dpuClusters[i]
		}
	}
	return dpuSet
}

// stampDeviceTrace copies the trace of the trigger recorded for the DPUDevice of dpu onto that
// device before dpu is deleted, so the DPU createDPU recreates for it continues that trace. When
// the trigger has no trace to hand on, the device's trace is removed instead, so the recreated DPU
// continues the device's own workflow rather than an earlier, unrelated one. The patch is retried
// on a fresh read when the device changed since it was read, so a trace another writer set in the
// meantime is never removed unseen; dpu must not be deleted when it fails. The device's resulting
// trace is then copied onto dpu, see stampDeletedDPUTrace. No-op when no trigger was recorded or
// the device is gone.
func (r *DPUSetReconciler) stampDeviceTrace(ctx context.Context, dpu *provisioningv1.DPU) error {
	if !tracing.HasTrigger(ctx, deviceOfDPU(dpu)) {
		return nil
	}
	// The trigger is forgotten once injected, so its trace is resolved once and applied to each read.
	stamp := deviceOfDPU(dpu)
	causeTraced := tracing.InjectTrigger(ctx, stamp)
	var dpuDevice *provisioningv1.DPUDevice
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		dpuDevice = &provisioningv1.DPUDevice{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(stamp), dpuDevice); err != nil {
			if apierrors.IsNotFound(err) {
				dpuDevice = nil
				return nil
			}
			return err
		}
		original := dpuDevice.DeepCopy()
		if causeTraced {
			tracing.InjectFromObject(stamp, dpuDevice)
		} else {
			tracing.RemoveFromObject(dpuDevice)
		}
		if maps.Equal(original.Annotations, dpuDevice.Annotations) {
			return nil
		}
		return r.Patch(ctx, dpuDevice, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
	if err != nil {
		return fmt.Errorf("failed to stamp trace context on DPUDevice %s/%s: %w", stamp.Namespace, stamp.Name, err)
	}
	if dpuDevice != nil {
		r.stampDeletedDPUTrace(ctx, dpu, dpuDevice)
	}
	return nil
}

// stampDeletedDPUTrace copies the trace of dpuDevice onto dpu before dpu is deleted, the way createDPU
// copies it onto the DPU it recreates, so the reconciles that clean dpu up land in the same trace as
// its replacement. A DPU already being deleted keeps the trace its cleanup started in. It is best
// effort: a failure is logged and dpu is deleted anyway, as it only leaves the cleanup in its old trace.
func (r *DPUSetReconciler) stampDeletedDPUTrace(ctx context.Context, dpu *provisioningv1.DPU, dpuDevice *provisioningv1.DPUDevice) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &provisioningv1.DPU{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(dpu), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if !current.DeletionTimestamp.IsZero() {
			return nil
		}
		original := current.DeepCopy()
		if !tracing.InjectFromObject(dpuDevice, current, tracing.WorkflowRoot()) {
			tracing.RemoveFromObject(current)
		}
		if maps.Equal(original.Annotations, current.Annotations) {
			return nil
		}
		return r.Patch(ctx, current, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to stamp trace context on DPU before deleting it", "DPU", client.ObjectKeyFromObject(dpu))
	}
}

// traceOptionsOf returns the options the provisioning controller of trigger passes to
// tracing.ReconcileSpan, for tracing.WithTriggers: the DPUDevice controller exports the workflow it
// derives for a device without a trace, so only a DPUDevice trigger without one is followed.
func traceOptionsOf(trigger client.Object) []tracing.ReconcileOption {
	if _, ok := trigger.(*provisioningv1.DPUDevice); ok {
		return []tracing.ReconcileOption{tracing.WorkflowRoot()}
	}
	return nil
}

// deviceOfDPU returns a reference to the DPUDevice dpu was created for, for recording that
// device's trace trigger before it is read.
func deviceOfDPU(dpu *provisioningv1.DPU) *provisioningv1.DPUDevice {
	return &provisioningv1.DPUDevice{ObjectMeta: metav1.ObjectMeta{Name: dpu.Spec.DPUDeviceName, Namespace: dpu.Namespace}}
}

// dpuForDevice returns a reference to the DPU that createDPU creates for dpuDevice, for recording
// that DPU's trace trigger before it exists.
func dpuForDevice(dpuSet *provisioningv1.DPUSet, dpuDevice *provisioningv1.DPUDevice) *provisioningv1.DPU {
	return &provisioningv1.DPU{ObjectMeta: metav1.ObjectMeta{
		Name:      cutil.GenerateDPUName(dpuDevice.Labels[provisioningv1.DPUNodeNameLabel], dpuDevice.Name),
		Namespace: dpuSet.Namespace,
	}}
}

func isUnavailable(dpu *provisioningv1.DPU) bool {
	_, cond := cutil.GetDPUCondition(&dpu.Status, provisioningv1.DPUCondReady.String())
	return cond == nil || cond.Status != metav1.ConditionTrue || !dpu.DeletionTimestamp.IsZero()
}

// needDisruptDPU reports whether the DPU's spec has diverged from the owning
// DPUSet's DPUTemplate in any way that requires recreating the DPU (used by
// rolloutRolling). It is a thin wrapper over computeDPUDrift, which both
// callers use to evaluate field-level drift in a single place.
func (r *DPUSetReconciler) needDisruptDPU(dpuSet provisioningv1.DPUSet, dpu provisioningv1.DPU, dpuClusters []provisioningv1.DPUCluster, eval templateEval) bool {
	return !r.computeDPUDrift(dpuSet, dpu, dpuClusters, eval).empty()
}

func (r *DPUSetReconciler) collectDPUStatistics(dpuMap map[string]provisioningv1.DPU) map[provisioningv1.DPUPhase]int {
	dpuStatistics := make(map[provisioningv1.DPUPhase]int)
	for _, dpu := range dpuMap {
		// Skip DPUs that are being deleted
		if !dpu.DeletionTimestamp.IsZero() {
			continue
		}
		switch dpu.Status.Phase {
		case "":
			dpuStatistics[provisioningv1.DPUInitializing]++
		default:
			dpuStatistics[dpu.Status.Phase]++
		}
	}
	return dpuStatistics
}

// UpdateDPUSetStatus sets the DPU statistics and the DPUsReady condition.
// The set is not ready while a selected device waits for its serial number,
// because that device has no DPU yet.
func (r *DPUSetReconciler) UpdateDPUSetStatus(ctx context.Context, dpuSet *provisioningv1.DPUSet, dpusChanged bool, totalSelectedDPUs int, dpusOwnedByOtherDPUSet int, dpusWithoutSerialNumber int) error {
	dpuMap, err := r.GetDPUsMap(ctx, dpuSet)
	if err != nil {
		return fmt.Errorf("failed to get DPU map from cache: %w", err)
	}

	dpuStatistics := r.collectDPUStatistics(dpuMap)
	if !reflect.DeepEqual(dpuStatistics, dpuSet.Status.DPUStatistics) {
		dpuSet.Status.DPUStatistics = dpuStatistics
	}

	if dpusChanged {
		// DPUs were just created, deleted, or updated - they won't be ready until they reconcile
		// The DPU watch will trigger a new reconcile when they update their status
		conditions.AddFalse(dpuSet, provisioningv1.ConditionDPUsReady, conditions.ReasonPending, "DPUs are being reconciled")
		return nil
	}

	// Check readiness conditions
	dpuSetReady := true
	for _, dpu := range dpuMap {
		// Skip DPUs that are being deleted - they shouldn't block DPUSet readiness
		if !dpu.DeletionTimestamp.IsZero() {
			continue
		}

		if dpu.Status.ObservedGeneration != dpu.Generation {
			dpuSetReady = false
		}

		// Simply comparing the dpu metadata generation and observed generation is not sufficient, because if the DPU is not updated in the dpuset controller cache at this time,
		// the DPU observed generation will be the same as the generation, but the DPU is stale.
		// So we introduce the dpu template spec hash to the label of the DPU, and compare it with the dpu set template spec hash, to ensure the DPU is up to date.
		if dpu.Status.Phase != provisioningv1.DPUReady {
			dpuSetReady = false
		}
		if hash, exists := dpu.GetLabels()[cutil.DPUSetDPUTemplateSpecHashLabelKey]; exists && hash != dpuSet.GetLabels()[cutil.DPUSetDPUTemplateSpecHashLabelKey] {
			dpuSetReady = false
		}
	}

	switch {
	case dpuSetReady && dpusOwnedByOtherDPUSet == 0 && dpusWithoutSerialNumber == 0:
		conditions.AddTrue(dpuSet, provisioningv1.ConditionDPUsReady)
	case dpusOwnedByOtherDPUSet > 0:
		dpusOwnedMsg := fmt.Sprintf("%d/%d DPU(s) cannot be provisioned, owned by another DPUSet. To identify the conflicting DPUs, filter the DPUs by the label: %s",
			dpusOwnedByOtherDPUSet, totalSelectedDPUs, cutil.GenerateDPUSetCollisionLabelKey(dpuSet.Name))
		conditions.AddFalse(dpuSet, provisioningv1.ConditionDPUsReady, conditions.ReasonPending,
			conditions.ConditionMessage(dpusOwnedMsg))
	case dpusWithoutSerialNumber > 0:
		conditions.AddFalse(dpuSet, provisioningv1.ConditionDPUsReady, conditions.ReasonPending,
			conditions.ConditionMessage(fmt.Sprintf("%d/%d DPUDevice(s) have no serial number yet", dpusWithoutSerialNumber, totalSelectedDPUs)))
	default:
		conditions.AddFalse(dpuSet, provisioningv1.ConditionDPUsReady, conditions.ReasonPending, "Some DPUs are not ready")
	}

	return nil
}

// devicesWithoutSerialNumber counts the selected devices that get a DPU once their serial number
// is known. A device already discovered as Astra-incompatible gets none, so it is not counted;
// one whose type is not discovered yet, or Unknown, is.
func devicesWithoutSerialNumber(dpuSet *provisioningv1.DPUSet, dpuDeviceMap map[string]provisioningv1.DPUDevice) int {
	count := 0
	for _, device := range dpuDeviceMap {
		typeKnown := device.Status.DPUType != "" && device.Status.DPUType != provisioningv1.DPUTypeUnknown
		astraIncompatible := typeKnown && dpuSet.IsAstraEnabledForNonBlueField4(device)
		if device.ResolvedSerialNumber() == "" && !astraIncompatible {
			count++
		}
	}
	return count
}

// provisionableDPUCount is the number of selected devices this DPUSet is expected
// to own a DPU for. Astra-incompatible devices and devices whose DPU belongs to
// another DPUSet are excluded. A selected device that should have a CR but does
// not, including one whose DPU was deleted, still counts.
func provisionableDPUCount(dpuSet *provisioningv1.DPUSet, dpuDeviceMap map[string]provisioningv1.DPUDevice, dpusOwnedByOtherDPUSet int) int {
	excluded := dpusOwnedByOtherDPUSet
	for _, device := range dpuDeviceMap {
		if dpuSet.IsAstraEnabledForNonBlueField4(device) || device.ResolvedSerialNumber() == "" {
			excluded++
		}
	}
	total := len(dpuDeviceMap) - excluded
	if total < 0 {
		return 0
	}
	return total
}

func (r *DPUSetReconciler) createMissingDPUs(ctx context.Context, dpuSet *provisioningv1.DPUSet, dpuDeviceMap map[string]provisioningv1.DPUDevice, dpuMap map[string]provisioningv1.DPU) (bool, int, error) {
	dpusCreated := false
	dpusOwnedByOtherDPUSet := 0
	logger := log.FromContext(ctx)
	for dpuDeviceName, dpuDevice := range dpuDeviceMap {
		var err error
		if dpu, exists := dpuMap[dpuDeviceName]; exists {
			err = r.updatePCIAddress(ctx, &dpu, &dpuDevice)
		} else {
			if dpuDevice.ResolvedSerialNumber() == "" {
				// The serial number is not discovered yet. The DPUDevice update that records it triggers this DPUSet again.
				logger.V(1).Info("Skipping DPU creation for DPUDevice without a serial number", "dpuDevice", dpuDevice.Name)
				continue
			}
			if dpuSet.IsAstraEnabledForNonBlueField4(dpuDevice) {
				msg := fmt.Sprintf("Skipping DPU creation for DPUDevice (%s/%s): astraEnabled requires DPUType=BlueField4, current DPUType=%s",
					dpuDevice.Namespace, dpuDevice.Name, dpuDevice.Status.DPUType)
				logger.Info(msg)
				r.Recorder.Eventf(dpuSet, corev1.EventTypeWarning, events.EventFailedCreateDPUReason, msg)
				continue
			}
			tracing.RecordTrigger(ctx, dpuForDevice(dpuSet, &dpuDevice), &dpuDevice)
			err = r.createDPU(ctx, dpuSet, &dpuDevice)
			if err == nil {
				dpusCreated = true
			} else if apierrors.IsAlreadyExists(err) {
				owned, labelErr := r.isDPUOwnedByOtherDPUSet(ctx, dpuSet, &dpuDevice)
				if labelErr != nil {
					return dpusCreated, dpusOwnedByOtherDPUSet, labelErr
				}
				if owned {
					dpusOwnedByOtherDPUSet++
				}
				continue
			}
		}
		if err != nil {
			return dpusCreated, dpusOwnedByOtherDPUSet, err
		}
	}
	return dpusCreated, dpusOwnedByOtherDPUSet, nil
}

func (r *DPUSetReconciler) isDPUOwnedByOtherDPUSet(ctx context.Context, dpuSet *provisioningv1.DPUSet, dpuDevice *provisioningv1.DPUDevice) (bool, error) {
	logger := log.FromContext(ctx)
	existingDPU := &provisioningv1.DPU{}
	dpuName := cutil.GenerateDPUName(dpuDevice.Labels[provisioningv1.DPUNodeNameLabel], dpuDevice.Name)
	if err := r.Get(ctx, types.NamespacedName{Name: dpuName, Namespace: dpuSet.Namespace}, existingDPU); err != nil {
		return false, nil
	}
	ownerDPUSetName := existingDPU.Labels[cutil.DPUSetNameLabel]
	if ownerDPUSetName == dpuSet.Name {
		return false, nil
	}

	if err := r.addCollisionLabel(ctx, existingDPU, dpuSet.Name); err != nil {
		return false, fmt.Errorf("failed to add collision label to DPU %s/%s: %w", existingDPU.Namespace, existingDPU.Name, err)
	}

	if ownerDPUSetName == "" {
		logger.Info(fmt.Sprintf("DPU %s/%s exists but has no owner label - cannot be managed by this DPUSet",
			existingDPU.Namespace, existingDPU.Name))
	} else {
		logger.Info(fmt.Sprintf("DPU %s/%s already owned by DPUSet %s",
			existingDPU.Namespace, existingDPU.Name, ownerDPUSetName))
	}
	return true, nil
}

// addCollisionLabel adds the dpuset-collision label to a DPU to indicate that
// another DPUSet attempted to claim it.
func (r *DPUSetReconciler) addCollisionLabel(ctx context.Context, dpu *provisioningv1.DPU, dpuSetName string) error {
	collisionKey := cutil.GenerateDPUSetCollisionLabelKey(dpuSetName)
	if dpu.Labels[collisionKey] == "true" {
		return nil
	}
	patcher := patch.NewSerialPatcher(dpu, r.Client)
	if dpu.Labels == nil {
		dpu.Labels = make(map[string]string)
	}
	dpu.Labels[collisionKey] = "true"
	return patcher.Patch(ctx, dpu)
}

// removeCollisionLabel removes the given collision label key from a DPU.
func (r *DPUSetReconciler) removeCollisionLabel(ctx context.Context, dpu *provisioningv1.DPU, collisionKey string) error {
	if _, exists := dpu.Labels[collisionKey]; !exists {
		return nil
	}
	patcher := patch.NewSerialPatcher(dpu, r.Client)
	delete(dpu.Labels, collisionKey)
	return patcher.Patch(ctx, dpu)
}

// removeStaleCollisionLabels removes this DPUSet's collision label from DPUs whose
// DPUDevice is no longer targeted by this DPUSet (e.g. selector changed).
func (r *DPUSetReconciler) removeStaleCollisionLabels(ctx context.Context, dpuSet *provisioningv1.DPUSet, dpuDeviceMap map[string]provisioningv1.DPUDevice) error {
	collisionKey := cutil.GenerateDPUSetCollisionLabelKey(dpuSet.Name)
	dpuList := &provisioningv1.DPUList{}
	if err := r.List(ctx, dpuList, client.InNamespace(dpuSet.Namespace), client.MatchingLabels{
		collisionKey: "true",
	}); err != nil {
		return fmt.Errorf("failed to list DPUs with collision label for DPUSet %s: %w", dpuSet.Name, err)
	}
	for i := range dpuList.Items {
		dpu := &dpuList.Items[i]
		if _, targeted := dpuDeviceMap[dpu.Spec.DPUDeviceName]; !targeted {
			if err := r.removeCollisionLabel(ctx, dpu, collisionKey); err != nil {
				return fmt.Errorf("failed to remove collision label from DPU %s: %w", dpu.Name, err)
			}
		}
	}
	return nil
}

func (r *DPUSetReconciler) deleteStaleDPUs(ctx context.Context, dpuSet *provisioningv1.DPUSet, dpuDeviceMap map[string]provisioningv1.DPUDevice, dpuMap map[string]provisioningv1.DPU) error {
	logger := log.FromContext(ctx)
	for dpuDeviceName, dpu := range dpuMap {
		if _, exists := dpuDeviceMap[dpuDeviceName]; !exists {
			logger.Info(fmt.Sprintf("Deleting DPU: (%s/%s) for DPUNode %s", dpu.Namespace, dpu.Name, dpu.Spec.DPUNodeName))
			if err := r.Delete(ctx, &dpu); err != nil {
				return fmt.Errorf("failed to delete DPU: (%s/%s) for DPUNode %s: %w", dpu.Namespace, dpu.Name, dpu.Spec.DPUNodeName, err)
			}
			msg := fmt.Sprintf("Deleted DPU: (%s/%s) for DPUNode %s", dpu.Namespace, dpu.Name, dpu.Spec.DPUNodeName)
			logger.V(2).Info(msg)
			r.Recorder.Eventf(dpuSet, corev1.EventTypeNormal, events.EventSuccessfulDeleteDPUReason, msg)
		}
	}
	return nil
}

func (r *DPUSetReconciler) validateDPUClusterMetadata(dpuSet *provisioningv1.DPUSet, dpuDeviceMap map[string]provisioningv1.DPUDevice) error {
	disruptiveLabels, disruptiveAnnotations := templateDisruptiveMaps(dpuSet)
	for name, dd := range dpuDeviceMap {
		if _, _, err := cutil.MergeDPUClusterNodeMetadata(dpuSet.Spec.DPUTemplate.Spec.Cluster, disruptiveLabels, disruptiveAnnotations, dd.Spec.Cluster); err != nil {
			return fmt.Errorf("DPUDevice %q: %w", name, err)
		}
	}
	return nil
}

// templateDisruptiveMaps returns the DPUSet template's nodeEffect.nodeLabels and
// nodeEffect.nodeAnnotations. Only the template sets them, never a DPUDevice.
func templateDisruptiveMaps(dpuSet *provisioningv1.DPUSet) (labels, annotations map[string]string) {
	upgrade := dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy
	return upgrade.NodeLabels, upgrade.NodeAnnotations
}

// UpdateDPUs updates the DPUs in the DPUSet.
// in this function, it will:
// 1. update merged immediate cluster node labels and annotations on DPUs (template + DPUDevice)
// 2. update the NodeEffect Action fields for DPUs
// 3. update the disruptive node labels and annotations on DPUs (template only)
// 4. update the NodeMaintenanceAdditionalRequestors field for DPUs
// 5. stamp the DPU template hash label once DPU spec has converged and is Ready
// Returns true if any DPUs were updated, false otherwise.
func (r *DPUSetReconciler) UpdateDPUs(ctx context.Context, dpuSet *provisioningv1.DPUSet, dpuMap map[string]provisioningv1.DPU, dpuDeviceMap map[string]provisioningv1.DPUDevice) (bool, error) {
	anyUpdated := false
	desiredTemplateSpecHash := dpuSet.GetLabels()[cutil.DPUSetDPUTemplateSpecHashLabelKey]
	disruptiveLabels, disruptiveAnnotations := templateDisruptiveMaps(dpuSet)
	for i := range dpuMap {
		dpu := dpuMap[i]
		dpuDevice, ok := dpuDeviceMap[dpu.Spec.DPUDeviceName]
		if !ok {
			continue
		}
		userLabels, userAnn, mergeErr := cutil.MergeDPUClusterNodeMetadata(dpuSet.Spec.DPUTemplate.Spec.Cluster, disruptiveLabels, disruptiveAnnotations, dpuDevice.Spec.Cluster)
		if mergeErr != nil {
			return false, mergeErr
		}
		update := false
		patcher := patch.NewSerialPatcher(&dpu, r.Client)
		// 1. update the merged immediate cluster node labels and annotations for DPU
		if updateLabelsAndAnnotationsForDPU(ctx, &dpu, dpuSet, userLabels, userAnn) {
			update = true
			// A change the DPUSet caused was recorded during the update and wins over this one.
			tracing.RecordTrigger(ctx, &dpu, &dpuDevice)
		}
		// 2. update the NodeEffect Action fields for DPU
		templateUpdate := updateNodeEffectAction(ctx, dpuSet, &dpu)
		// 3. update the disruptive node labels and annotations for DPU
		if updateDisruptiveMetadataForDPU(ctx, dpuSet, &dpu) {
			templateUpdate = true
		}
		// 3b. sync the deprecated ApplyOnLabelChange from the DPUSet template
		if updateNodeEffectApplyOnLabelChange(ctx, dpuSet, &dpu) {
			templateUpdate = true
		}
		// 4. update the NodeMaintenanceAdditionalRequestors field for DPU
		expectedRequestors := dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors
		if updateNodeMaintenanceAdditionalRequestors(ctx, &dpu, expectedRequestors) {
			templateUpdate = true
		}
		// Steps 2-4 come only from the DPUSet template.
		if templateUpdate {
			update = true
			tracing.RecordTrigger(ctx, &dpu, dpuSet)
		}

		currentTemplateSpecHash := dpu.GetLabels()[cutil.DPUSetDPUTemplateSpecHashLabelKey]
		hashNeedsSync := currentTemplateSpecHash != desiredTemplateSpecHash
		// 5. hash is a freshness stamp: only move it forward after DPU is already reconciled
		// and Ready with the latest spec. If this reconcile updated DPU spec fields, keep
		// the old hash and let a follow-up reconcile stamp the new hash after DPU catches up.
		dpuReconciledAndReady := dpu.Status.ObservedGeneration == dpu.Generation && dpu.Status.Phase == provisioningv1.DPUReady
		shouldSyncHash := !update && hashNeedsSync && dpuReconciledAndReady
		if shouldSyncHash {
			update = true
			if dpu.Labels == nil {
				dpu.Labels = make(map[string]string)
			}
			dpu.GetLabels()[cutil.DPUSetDPUTemplateSpecHashLabelKey] = desiredTemplateSpecHash
		}

		if update {
			tracing.InjectTrigger(ctx, &dpu)
			if err := patcher.Patch(ctx, &dpu); err != nil {
				return false, fmt.Errorf("failed to patch DPU (%s/%s): %w", dpu.Namespace, dpu.Name, err)
			}
			anyUpdated = true
		}
	}

	return anyUpdated, nil
}

func buildDPUClusterNodeLabels(userLabels map[string]string, dpuNodeName, dpuDeviceNamespace string) map[string]string {
	out := make(map[string]string)
	maps.Copy(out, userLabels)
	out[provisioningv1.DPUNodeNameLabel] = dpuNodeName
	out[provisioningv1.DPUNodeNamespaceLabel] = dpuDeviceNamespace
	out[release.DPFVersionLabelKey] = release.DPFVersion()
	return out
}

func copyStringMapIfNonEmpty(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	maps.Copy(out, m)
	return out
}

func normalizeStringMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func isNodeLabelUpdateNeeded(dpu *provisioningv1.DPU, mergedUserLabels map[string]string) (needUpdate bool, newLabels map[string]string, removedLabels []string) {
	newLabels = normalizeStringMap(mergedUserLabels)
	lastLabels := cutil.GetStringMapFromAnnotation(dpu.Annotations, cutil.LastAppliedLabelsOnDPUKey)
	if reflect.DeepEqual(newLabels, lastLabels) {
		return false, nil, nil
	}
	return true, newLabels, cutil.GetRemovedLabels(lastLabels, newLabels)
}

func isNodeAnnotationUpdateNeeded(dpu *provisioningv1.DPU, mergedUserAnnotations map[string]string) (needUpdate bool, newAnnotations map[string]string, removedAnnotations []string) {
	newAnnotations = normalizeStringMap(mergedUserAnnotations)
	lastAnnotations := cutil.GetStringMapFromAnnotation(dpu.Annotations, cutil.LastAppliedAnnotationsOnDPUKey)
	if reflect.DeepEqual(newAnnotations, lastAnnotations) {
		return false, nil, nil
	}
	return true, newAnnotations, cutil.GetRemovedLabels(lastAnnotations, newAnnotations)
}

func updateNodeLabelsForDPU(ctx context.Context, dpu *provisioningv1.DPU, newLabels map[string]string, removedLabels []string) {
	logger := log.FromContext(ctx)
	if dpu.Spec.Cluster.NodeLabels == nil {
		dpu.Spec.Cluster.NodeLabels = make(map[string]string)
	}
	for k, v := range newLabels {
		dpu.Spec.Cluster.NodeLabels[k] = v
	}
	for _, k := range removedLabels {
		delete(dpu.Spec.Cluster.NodeLabels, k)
	}
	err := cutil.SetAnnotationFromStringMap(&dpu.ObjectMeta, cutil.LastAppliedLabelsOnDPUKey, newLabels)
	if err != nil {
		logger.V(3).Info(fmt.Sprintf("failed to set last applied labels on DPU (%s/%s): %v", dpu.Namespace, dpu.Name, err))
	}
}

func updateNodeAnnotationsForDPU(ctx context.Context, dpu *provisioningv1.DPU, newAnnotations map[string]string, removedAnnotations []string) {
	logger := log.FromContext(ctx)
	if dpu.Spec.Cluster.NodeAnnotations == nil {
		dpu.Spec.Cluster.NodeAnnotations = make(map[string]string)
	}
	for k, v := range newAnnotations {
		dpu.Spec.Cluster.NodeAnnotations[k] = v
	}
	for _, k := range removedAnnotations {
		delete(dpu.Spec.Cluster.NodeAnnotations, k)
	}
	if len(dpu.Spec.Cluster.NodeAnnotations) == 0 {
		dpu.Spec.Cluster.NodeAnnotations = nil
	}
	err := cutil.SetAnnotationFromStringMap(&dpu.ObjectMeta, cutil.LastAppliedAnnotationsOnDPUKey, newAnnotations)
	if err != nil {
		logger.V(3).Info(fmt.Sprintf("failed to set last applied annotations on DPU (%s/%s): %v", dpu.Namespace, dpu.Name, err))
	}
}

// updateDisruptiveMetadataForDPU copies the template's nodeEffect.nodeLabels and
// nodeEffect.nodeAnnotations to the DPU spec. The DPUSet template is the only source, and the copy
// runs in every DPU phase, so a DPU that is not Ready receives the new values with its other fields. The DPU
// controller decides when they are applied: a change is only applied after Node Effect.
func updateDisruptiveMetadataForDPU(ctx context.Context, dpuSet *provisioningv1.DPUSet, dpu *provisioningv1.DPU) bool {
	logger := log.FromContext(ctx)
	expectedLabels, expectedAnnotations := templateDisruptiveMaps(dpuSet)
	current := &dpu.Spec.NodeEffect.UpgradePolicy

	changed := false
	if !maps.Equal(current.NodeLabels, expectedLabels) {
		logger.V(3).Info(fmt.Sprintf("Updating disruptive node labels for DPU (%s/%s)", dpu.Namespace, dpu.Name))
		current.NodeLabels = copyStringMapIfNonEmpty(expectedLabels)
		changed = true
	}
	if !maps.Equal(current.NodeAnnotations, expectedAnnotations) {
		logger.V(3).Info(fmt.Sprintf("Updating disruptive node annotations for DPU (%s/%s)", dpu.Namespace, dpu.Name))
		current.NodeAnnotations = copyStringMapIfNonEmpty(expectedAnnotations)
		changed = true
	}
	if changed {
		tracing.RecordTrigger(ctx, dpu, dpuSet)
	}
	return changed
}

// updateLabelsAndAnnotationsForDPU updates the immediate node labels and annotations on the DPU spec and the
// DPU's last-applied records.
func updateLabelsAndAnnotationsForDPU(ctx context.Context, dpu *provisioningv1.DPU, dpuSet *provisioningv1.DPUSet, mergedUserLabels, mergedUserAnnotations map[string]string) bool {
	needUpdateLabels, newLabels, removedLabels := isNodeLabelUpdateNeeded(dpu, mergedUserLabels)
	needUpdateAnnotations, newAnnotations, removedAnnotations := isNodeAnnotationUpdateNeeded(dpu, mergedUserAnnotations)

	var templateLabels, templateAnnotations map[string]string
	if tmpl := dpuSet.Spec.DPUTemplate.Spec.Cluster; tmpl != nil {
		templateLabels, templateAnnotations = tmpl.NodeLabels, tmpl.NodeAnnotations
	}

	changed := false
	if needUpdateLabels {
		if isTemplateMetadataChange(dpu, dpuSet, cutil.LastAppliedLabelsOnDPUKey, newLabels, removedLabels, templateLabels) {
			tracing.RecordTrigger(ctx, dpu, dpuSet)
		}
		updateNodeLabelsForDPU(ctx, dpu, newLabels, removedLabels)
		changed = true
	}
	if needUpdateAnnotations {
		if isTemplateMetadataChange(dpu, dpuSet, cutil.LastAppliedAnnotationsOnDPUKey, newAnnotations, removedAnnotations, templateAnnotations) {
			tracing.RecordTrigger(ctx, dpu, dpuSet)
		}
		updateNodeAnnotationsForDPU(ctx, dpu, newAnnotations, removedAnnotations)
		changed = true
	}
	if dpuSet.Spec.DPUTemplate.Spec.Cluster != nil && dpuSet.Spec.DPUTemplate.Spec.Cluster.Selector != nil {
		sel := dpuSet.Spec.DPUTemplate.Spec.Cluster.Selector.DeepCopy()
		if !reflect.DeepEqual(dpu.Spec.Cluster.Selector, sel) {
			dpu.Spec.Cluster.Selector = sel
			changed = true
			tracing.RecordTrigger(ctx, dpu, dpuSet)
		}
	} else if dpu.Spec.Cluster.Selector != nil {
		dpu.Spec.Cluster.Selector = nil
		changed = true
		tracing.RecordTrigger(ctx, dpu, dpuSet)
	}
	return changed
}

// isTemplateMetadataChange reports whether the DPUSet template caused a change from the DPU's last
// applied node labels or annotations, stored under lastAppliedKey, to desired. It must be called
// before the last applied value is overwritten. A changed key the template sets comes from the
// template. A removed key is set by neither source anymore, so it is attributed to the template
// while the DPU's template hash lags the DPUSet's. Any other change comes from the DPUDevice.
func isTemplateMetadataChange(dpu *provisioningv1.DPU, dpuSet *provisioningv1.DPUSet, lastAppliedKey string, desired map[string]string, removed []string, template map[string]string) bool {
	if len(removed) > 0 && dpu.Labels[cutil.DPUSetDPUTemplateSpecHashLabelKey] != dpuSet.Labels[cutil.DPUSetDPUTemplateSpecHashLabelKey] {
		return true
	}
	lastApplied := cutil.GetStringMapFromAnnotation(dpu.Annotations, lastAppliedKey)
	for k, v := range desired {
		if last, ok := lastApplied[k]; ok && last == v {
			continue
		}
		if _, ok := template[k]; ok {
			return true
		}
	}
	return false
}

// updateNodeMaintenanceAdditionalRequestors updates the NodeMaintenanceAdditionalRequestors field for existing DPUs when the DPUSet template changes.
// This function ensures that changes to the NodeMaintenanceAdditionalRequestors field are propagated to existing DPUs without requiring recreation.
func updateNodeMaintenanceAdditionalRequestors(ctx context.Context, dpu *provisioningv1.DPU, expectedRequestors []string) bool {
	logger := log.FromContext(ctx)
	sort.Strings(expectedRequestors)
	currentRequestors := dpu.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors

	sort.Strings(currentRequestors)

	if !slices.Equal(currentRequestors, expectedRequestors) {
		dpu.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = expectedRequestors
		logger.V(3).Info(fmt.Sprintf("Updating NodeMaintenanceAdditionalRequestors: %v for DPU (%s/%s)", expectedRequestors, dpu.Namespace, dpu.Name))
		return true
	}

	return false
}

// updateNodeEffectAction updates the NodeEffect Action fields (Taint, Drain, NoEffect, etc.) for existing DPUs when the DPUSet template changes.
// This function ensures that changes to the Action fields are propagated to existing DPUs without requiring recreation.
func updateNodeEffectAction(ctx context.Context, dpuSet *provisioningv1.DPUSet, dpu *provisioningv1.DPU) bool {
	logger := log.FromContext(ctx)

	if dpu.Status.Phase != provisioningv1.DPUReady {
		return false
	}

	// Get the expected Action from the DPUSet template
	expectedAction := dpuSet.Spec.DPUTemplate.Spec.NodeEffect.Action

	// Get current Action from DPU
	currentAction := dpu.Spec.NodeEffect.Action

	// Check if Action has changed
	if !reflect.DeepEqual(currentAction, expectedAction) {
		logger.V(3).Info(fmt.Sprintf("Updating NodeEffect Action for DPU (%s/%s)", dpu.Namespace, dpu.Name))
		dpu.Spec.NodeEffect.Action = expectedAction
		return true
	}

	return false
}

// updateNodeEffectApplyOnLabelChange syncs the deprecated ApplyOnLabelChange from the DPUSet template to existing DPUs.
// Only the effective value is compared, so nil and false are equal and do not patch a DPU.
func updateNodeEffectApplyOnLabelChange(ctx context.Context, dpuSet *provisioningv1.DPUSet, dpu *provisioningv1.DPU) bool {
	logger := log.FromContext(ctx)

	expected := dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange //nolint:staticcheck // deprecated field is synced to legacy DPUs
	current := dpu.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange                      //nolint:staticcheck // deprecated field is synced to legacy DPUs

	if effectiveApplyOnLabelChange(current) == effectiveApplyOnLabelChange(expected) {
		return false
	}
	logger.V(3).Info(fmt.Sprintf("Updating ApplyOnLabelChange for DPU (%s/%s)", dpu.Namespace, dpu.Name))
	dpu.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange = expected //nolint:staticcheck // deprecated field is synced to legacy DPUs
	return true
}

// effectiveApplyOnLabelChange returns the value the controller reads: a nil flag is the same as false.
func effectiveApplyOnLabelChange(v *bool) bool {
	return v != nil && *v
}

// setDPUTemplateSpecHashLabel sets the label that holds the digest of the DPU template spec.
// The digest is computed only when the label is missing or the spec has changed.
func setDPUTemplateSpecHashLabel(dpuSet *provisioningv1.DPUSet) {
	if dpuSet.GetLabels() == nil {
		dpuSet.SetLabels(make(map[string]string))
	}
	if _, exists := dpuSet.GetLabels()[cutil.DPUSetDPUTemplateSpecHashLabelKey]; exists && dpuSet.Status.ObservedGeneration == dpuSet.Generation {
		return
	}
	dpuSet.GetLabels()[cutil.DPUSetDPUTemplateSpecHashLabelKey] = calculateDPUTemplateSpecDigest(&dpuSet.Spec.DPUTemplate.Spec)
}

// calculateDPUTemplateSpecDigest calculates the digest of the DPU template spec.
func calculateDPUTemplateSpecDigest(spec *provisioningv1.DPUTemplateSpec) string {
	config := spec.DeepCopy()
	return digest.Short(digest.FromObjects(config), 10)
}

// matchDPUClusterSelector checks if the DPU cluster selector updated and matches the current cluster.
func matchDPUClusterSelector(selectorFromDPUSet *metav1.LabelSelector, dpuK8sCluster provisioningv1.K8sCluster, clusterList []provisioningv1.DPUCluster) bool {
	// if the DPU is not assigned to a cluster, we consider it as a match.
	if dpuK8sCluster.Name == "" || dpuK8sCluster.Namespace == "" {
		return true
	}

	if selector, err := utils.LabelSelectorAsSelector(selectorFromDPUSet); err == nil {
		for _, cluster := range clusterList {
			if selector.Matches(labels.Set(cluster.Labels)) {
				if dpuK8sCluster.Name == cluster.Name && dpuK8sCluster.Namespace == cluster.Namespace {
					return true
				}
			}
		}
	}
	return false
}
