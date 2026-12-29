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

package controllers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/digest"
	dpfutils "github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/internal/utils/tracing"
	"github.com/nvidia/doca-platform/pkg/conditions"

	"github.com/Masterminds/semver/v3"
	"github.com/fluxcd/pkg/runtime/patch"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	DPUDeploymentControllerName = "dpudeploymentcontroller"
	// dpuServiceChainVersionLabelKey is the key for the DPUServiceChain version that is used as labels on DPUSets and NodeSelector in DPUServiceChains.
	// It is also used to discover the most current DPUServiceChain as annotations on DPUServiceChain objects.
	dpuServiceChainVersionLabelAnnotationKey = "svc.dpu.nvidia.com/dpuservicechain-version"

	// ServiceInterfaceInterfaceNameLabel label identifies a specific interface of a DPUService.
	ServiceInterfaceInterfaceNameLabel = "svc.dpu.nvidia.com/interface"
	// dpuServiceVersionAnnotationKey is the key for the version of the DPUService object used to discover the most current DPUService.
	dpuServiceVersionAnnotationKey = "svc.dpu.nvidia.com/dpuservice-version"
	// dpuServiceDependenciesAnnotationKey records direct dependency names and their DPUService revision names.
	dpuServiceDependenciesAnnotationKey = "svc.dpu.nvidia.com/dependency-revisions"
	// inClusterDPUServiceVersionLabelKeyPrefix is the prefix of the label key for an in-cluster DPUService version.
	inClusterDPUServiceVersionLabelKeyPrefix = "svc.dpu.nvidia.com/dpuservice-in-cluster-version"

	// resourceNameGeneratedSuffixLength is the length of the random string used to generate unique names
	resourceNameGeneratedSuffixLength = 5

	// skipDPUServiceChainRequestorAnnotationKey is the key that determines whether the DPUServiceChain requestor should
	// be skipped in the DPUNodeMaintenance to allow DPUServiceChains that do not become ready due to uninitialized
	// DPUServiceInterfaces to unblock the DPUs and make them Ready.
	// TODO: Remove after implementing lazy loading for DPUServiceInterfaces
	skipDPUServiceChainRequestorAnnotationKey = "svc.dpu.nvidia.com/dpudeployment-skip-chain-requestor"

	// errMarkDependencyFmt is the wrap format used when marking a dependency fails.
	errMarkDependencyFmt = "unable to mark dependency %s %s: %w"
	// errUnmarkDependencyFmt is the wrap format used when unmarking a dependency fails.
	errUnmarkDependencyFmt = "unable to unmark dependency %s %s: %w"
)

// pauseDPUDeploymentReconciler pauses the DPUDeployment Reconciler by doing noop reconciliation loops. This is helpful
// to make tests faster and less complex
var pauseDPUDeploymentReconciler atomic.Bool

// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=dpudeployments,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=dpudeployments/finalizers,verbs=update
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=dpudeployments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=bfbs;dpuflavors;dpuflavortemplates;bluefieldsoftwares,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=bfbs/finalizers;dpuflavors/finalizers;dpuflavortemplates/finalizers;bluefieldsoftwares/finalizers,verbs=update
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=dpuserviceconfigurations;dpuservicetemplates,verbs=get;list;watch;update;patch

// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=dpusets,verbs=get;list;watch;create;update;patch;delete;deletecollection
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=dpuservicechains;dpuserviceinterfaces,verbs=get;list;watch;create;update;patch;delete;deletecollection
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=dpuservices,verbs=get;list;watch;create;update;patch;delete;deletecollection

// DPUDeploymentReconciler reconciles a DPUDeployment object
type DPUDeploymentReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

var reconcileRequeueDuration atomic.Int64

func init() {
	reconcileRequeueDuration.Store(int64(30 * time.Second))
}

// SetupWithManager sets up the controller with the Manager.
func (r *DPUDeploymentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&dpuservicev1.DPUDeployment{}).
		// Dependencies
		Watches(&provisioningv1.BFB{}, handler.EnqueueRequestsFromMapFunc(r.BFBToDPUDeployment)).
		Watches(&provisioningv1.BlueFieldSoftware{}, handler.EnqueueRequestsFromMapFunc(r.BlueFieldSoftwareToDPUDeployment)).
		Watches(&provisioningv1.DPUFlavor{}, handler.EnqueueRequestsFromMapFunc(r.DPUFlavorToDPUDeployment)).
		Watches(&provisioningv1.DPUFlavorTemplate{}, handler.EnqueueRequestsFromMapFunc(r.DPUFlavorTemplateToDPUDeployment)).
		Watches(&dpuservicev1.DPUServiceConfiguration{}, handler.EnqueueRequestsFromMapFunc(r.DPUServiceConfigurationToDPUDeployment)).
		Watches(&dpuservicev1.DPUServiceTemplate{}, handler.EnqueueRequestsFromMapFunc(r.DPUServiceTemplateToDPUDeployment)).
		// Child objects
		Owns(&dpuservicev1.DPUService{}).
		Owns(&dpuservicev1.DPUServiceChain{}).
		Owns(&dpuservicev1.DPUServiceInterface{}).
		Owns(&provisioningv1.DPUSet{}).
		Complete(r)
}

// DPUServiceConfigurationToDPUDeployment returns the DPUDeployments associated with a DPUServiceConfiguration
func (r *DPUDeploymentReconciler) DPUServiceConfigurationToDPUDeployment(ctx context.Context, o client.Object) []ctrl.Request {
	result := []ctrl.Request{}
	dpuDeploymentList := &dpuservicev1.DPUDeploymentList{}
	if err := r.Client.List(ctx, dpuDeploymentList, client.InNamespace(o.GetNamespace())); err != nil {
		return nil
	}

	for _, dpuDeployment := range dpuDeploymentList.Items {
		for _, opt := range dpuDeployment.Spec.Services {
			if opt.ServiceConfiguration == o.GetName() {
				result = append(result, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&dpuDeployment)})
				break
			}
		}
	}

	return result
}

// DPUServiceTemplateToDPUDeployment returns the DPUDeployments associated with a DPUServiceTemplate
func (r *DPUDeploymentReconciler) DPUServiceTemplateToDPUDeployment(ctx context.Context, o client.Object) []ctrl.Request {
	result := []ctrl.Request{}
	dpuDeploymentList := &dpuservicev1.DPUDeploymentList{}
	if err := r.Client.List(ctx, dpuDeploymentList, client.InNamespace(o.GetNamespace())); err != nil {
		return nil
	}

	for _, dpuDeployment := range dpuDeploymentList.Items {
		for _, opt := range dpuDeployment.Spec.Services {
			if opt.ServiceTemplate == o.GetName() {
				result = append(result, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&dpuDeployment)})
				break
			}
		}
	}

	return result
}

// BFBToDPUDeployment returns the DPUDeployments associated with a BFB
func (r *DPUDeploymentReconciler) BFBToDPUDeployment(ctx context.Context, o client.Object) []ctrl.Request {
	result := []ctrl.Request{}
	dpuDeploymentList := &dpuservicev1.DPUDeploymentList{}
	if err := r.Client.List(ctx, dpuDeploymentList, client.InNamespace(o.GetNamespace())); err != nil {
		return nil
	}

	for _, dpuDeployment := range dpuDeploymentList.Items {
		if dpuDeployment.Spec.DPUs.BFB != nil && *dpuDeployment.Spec.DPUs.BFB == o.GetName() {
			result = append(result, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&dpuDeployment)})
		}
	}

	return result
}

// BlueFieldSoftwareToDPUDeployment returns the DPUDeployments associated with a BlueFieldSoftware
func (r *DPUDeploymentReconciler) BlueFieldSoftwareToDPUDeployment(ctx context.Context, o client.Object) []ctrl.Request {
	result := []ctrl.Request{}
	dpuDeploymentList := &dpuservicev1.DPUDeploymentList{}
	if err := r.Client.List(ctx, dpuDeploymentList, client.InNamespace(o.GetNamespace())); err != nil {
		return nil
	}

	for _, dpuDeployment := range dpuDeploymentList.Items {
		if dpuDeployment.Spec.DPUs.BlueFieldSoftware != nil && *dpuDeployment.Spec.DPUs.BlueFieldSoftware == o.GetName() {
			result = append(result, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&dpuDeployment)})
		}
	}

	return result
}

// DPUFlavorToDPUDeployment returns the DPUDeployments associated with a DPUFlavor
func (r *DPUDeploymentReconciler) DPUFlavorToDPUDeployment(ctx context.Context, o client.Object) []ctrl.Request {
	result := []ctrl.Request{}
	dpuDeploymentList := &dpuservicev1.DPUDeploymentList{}
	if err := r.Client.List(ctx, dpuDeploymentList, client.InNamespace(o.GetNamespace())); err != nil {
		return nil
	}

	for _, dpuDeployment := range dpuDeploymentList.Items {
		if dpuDeployment.Spec.DPUs.Flavor != nil && *dpuDeployment.Spec.DPUs.Flavor == o.GetName() {
			result = append(result, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&dpuDeployment)})
		}
	}

	return result
}

// DPUFlavorTemplateToDPUDeployment returns the DPUDeployments associated with a DPUFlavorTemplate
func (r *DPUDeploymentReconciler) DPUFlavorTemplateToDPUDeployment(ctx context.Context, o client.Object) []ctrl.Request {
	dpuFlavorTemplate, ok := o.(*provisioningv1.DPUFlavorTemplate)
	if !ok {
		return nil
	}

	result := []ctrl.Request{}
	dpuDeploymentList := &dpuservicev1.DPUDeploymentList{}
	if r.Client.List(ctx, dpuDeploymentList, client.InNamespace(dpuFlavorTemplate.GetNamespace())) != nil {
		return nil
	}

	for _, dpuDeployment := range dpuDeploymentList.Items {
		if dpuDeployment.Spec.DPUs.FlavorTemplate != nil && *dpuDeployment.Spec.DPUs.FlavorTemplate == dpuFlavorTemplate.GetName() {
			result = append(result, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&dpuDeployment)})
		}
	}

	return result
}

// dpuDeploymentDependencies is a struct that holds the parsed dependencies a DPUDeployment has.
// Exactly one of DPUFlavor or DPUFlavorTemplate is set, mirroring the mutually exclusive
// spec.dpus.flavor / spec.dpus.flavorTemplate fields.
type dpuDeploymentDependencies struct {
	BFB                      *provisioningv1.BFB
	BlueFieldSoftware        *provisioningv1.BlueFieldSoftware
	DPUFlavor                *provisioningv1.DPUFlavor
	DPUFlavorTemplate        *provisioningv1.DPUFlavorTemplate
	DPUServiceConfigurations map[string]*dpuservicev1.DPUServiceConfiguration
	DPUServiceTemplates      map[string]*dpuservicev1.DPUServiceTemplate
}

// flavorResources returns the resource-fitting fields from whichever flavor source is set. For a
// DPUFlavorTemplate these are the structured (non-templated) sibling fields read directly off the
// template, so resource fitting needs no rendering or per-DPU context.
func (d *dpuDeploymentDependencies) flavorResources() (dpuResources, systemReservedResources corev1.ResourceList) {
	if d.DPUFlavorTemplate != nil {
		return d.DPUFlavorTemplate.Spec.DPUResources, d.DPUFlavorTemplate.Spec.SystemReservedResources
	}
	if d.DPUFlavor != nil {
		return d.DPUFlavor.Spec.DPUResources, d.DPUFlavor.Spec.SystemReservedResources
	}
	return nil, nil
}

// getDOCAVersionFromDPUOSProvisioningObject returns the formatted DOCA version from the BFB or
// BlueFieldSoftware dependency, or an empty string when neither carries one.
func (d *dpuDeploymentDependencies) getDOCAVersionFromDPUOSProvisioningObject() string {
	if d.BFB != nil {
		return d.BFB.Status.Versions.DOCA
	}
	if d.BlueFieldSoftware != nil && d.BlueFieldSoftware.Status.Versions != nil {
		return d.BlueFieldSoftware.Status.Versions.DOCA
	}
	return ""
}

// getDPUOSProvisioningObjectType returns a label for the provisioning dependency used in error messages.
func (d *dpuDeploymentDependencies) getDPUOSProvisioningObjectType() string {
	if d.BFB != nil {
		return "BFB"
	}
	return "BlueFieldSoftware"
}

// Reconcile reconciles changes in a DPUDeployment object
func (r *DPUDeploymentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	log := ctrllog.FromContext(ctx)
	if pauseDPUDeploymentReconciler.Load() {
		log.Info("noop reconciliation")
		return ctrl.Result{}, nil
	}

	log.Info("Reconciling")

	dpuDeployment := &dpuservicev1.DPUDeployment{}
	if err := r.Client.Get(ctx, req.NamespacedName, dpuDeployment); err != nil {
		if apierrors.IsNotFound(err) {
			// Return early if the object is not found.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	ctx, endSpan := tracing.ReconcileSpan(ctx, DPUDeploymentControllerName, dpuDeployment, tracing.WorkflowRoot(),
		tracing.Revision(tracingRevision(ctx, r.Client, dpuDeployment)))
	defer endSpan(&reterr)

	patcher := patch.NewSerialPatcher(dpuDeployment, r.Client)

	// Defer a patch call to always patch the object when Reconcile exits.
	defer func() {
		log.Info("Patching")

		if err := r.updateSummary(ctx, dpuDeployment); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, err})
		}

		// The status still holds the previous generation until the patch below, so a new generation is not ready yet.
		// A deletion is reported too, it ends the rollout and is the root of its own trace.
		tracing.ObserveRollout(ctx, DPUDeploymentControllerName, dpuDeployment,
			conditions.IsTrue(dpuDeployment, conditions.TypeReady) && dpuDeployment.Status.ObservedGeneration == dpuDeployment.Generation)

		if err := patcher.Patch(ctx, dpuDeployment,
			patch.WithFieldOwner(DPUDeploymentControllerName),
			patch.WithStatusObservedGeneration{},
			patch.WithOwnedConditions{Conditions: conditions.TypesAsStrings(dpuservicev1.DPUDeploymentConditions)},
		); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, err})
		}
	}()

	conditions.EnsureConditions(dpuDeployment, dpuservicev1.DPUDeploymentConditions)

	// Handle deletion reconciliation loop.
	if !dpuDeployment.ObjectMeta.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, dpuDeployment)
	}

	// Add finalizer if not set.
	if !controllerutil.ContainsFinalizer(dpuDeployment, dpuservicev1.DPUDeploymentFinalizer) {
		log.Info("Adding finalizer")
		controllerutil.AddFinalizer(dpuDeployment, dpuservicev1.DPUDeploymentFinalizer)
		return ctrl.Result{}, nil
	}

	return r.reconcile(ctx, dpuDeployment)
}

// reconcile handles the main reconciliation loop
// TODO: Remove nolint if we ever return different result
//
//nolint:unparam
func (r *DPUDeploymentReconciler) reconcile(ctx context.Context, dpuDeployment *dpuservicev1.DPUDeployment) (ctrl.Result, error) {
	// dpuNodeLabels is the set of labels that will be applied to the nodes in the DPU cluster that this DPUDeployment
	// adds. This map is supposed to be mutated by the functions that consume it.
	// These labels are needed to perform the upgrade synchronization logic across the child objects the DPUDeployment
	// creates.
	dpuNodeLabels := make(map[string]string)
	deps, err := prepareDependencies(ctx, r.Client, dpuDeployment)
	if err != nil {
		conditions.AddFalse(
			dpuDeployment,
			dpuservicev1.ConditionPreReqsReady,
			conditions.ReasonPending,
			conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
		)
		return ctrl.Result{}, fmt.Errorf("error while preparing the DPUDeployment dependencies: %w", err)
	}
	conditions.AddTrue(dpuDeployment, dpuservicev1.ConditionPreReqsReady)

	if err := verifyVersionMatching(deps); err != nil {
		conditions.AddFalse(
			dpuDeployment,
			dpuservicev1.ConditionVersionMatchingReady,
			conditions.ReasonError,
			conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
		)
		return ctrl.Result{}, fmt.Errorf("error while verifying that versions are matching: %w", err)
	}
	conditions.AddTrue(dpuDeployment, dpuservicev1.ConditionVersionMatchingReady)

	if err := verifyResourceFitting(deps); err != nil {
		conditions.AddFalse(
			dpuDeployment,
			dpuservicev1.ConditionResourceFittingReady,
			// We add failure as state here because we need the user to create new DPUFlavor or DPUServiceTemplate
			// (which are immutable) to fit the resources and update the DPUDeployment accordingly. The system won't
			// be able to recover on its own if it's in that state.
			conditions.ReasonFailure,
			conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
		)
		return ctrl.Result{}, fmt.Errorf("error while verifying that resources can fit: %w", err)
	}
	conditions.AddTrue(dpuDeployment, dpuservicev1.ConditionResourceFittingReady)

	requeue, patchedDPUServices, hasDisruptiveServices, err := reconcileDPUServices(ctx, r.Client, dpuDeployment, deps, dpuNodeLabels)
	if err != nil {
		conditions.AddFalse(
			dpuDeployment,
			dpuservicev1.ConditionDPUServicesReconciled,
			conditions.ReasonError,
			conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
		)
		return ctrl.Result{}, fmt.Errorf("error while reconciling the DPUServices: %w", err)
	}
	conditions.AddTrue(dpuDeployment, dpuservicev1.ConditionDPUServicesReconciled)

	req, hasDisruptiveInterfaces, err := reconcileDPUServiceInterfaces(ctx, r.Client, r.Scheme, dpuDeployment, deps, dpuNodeLabels, patchedDPUServices)
	if err != nil {
		conditions.AddFalse(
			dpuDeployment,
			dpuservicev1.ConditionDPUServiceInterfacesReconciled,
			conditions.ReasonError,
			conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
		)
		return ctrl.Result{}, fmt.Errorf("error while reconciling the DPUServiceInterfaces: %w", err)
	}
	conditions.AddTrue(dpuDeployment, dpuservicev1.ConditionDPUServiceInterfacesReconciled)

	if !req.IsZero() {
		requeue = req
	}

	req, hasDisruptiveChains, err := reconcileDPUServiceChain(ctx, r.Client, dpuDeployment, dpuNodeLabels, patchedDPUServices)
	if err != nil {
		conditions.AddFalse(
			dpuDeployment,
			dpuservicev1.ConditionDPUServiceChainsReconciled,
			conditions.ReasonError,
			conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
		)
		return ctrl.Result{}, fmt.Errorf("error while reconciling the DPUServiceChain: %w", err)
	}
	conditions.AddTrue(dpuDeployment, dpuservicev1.ConditionDPUServiceChainsReconciled)

	if !req.IsZero() {
		requeue = req
	}

	// Aggregate disruptive changes from all object types
	hasDisruptiveChanges := hasDisruptiveServices || hasDisruptiveInterfaces || hasDisruptiveChains

	if err := reconcileDPUSets(ctx, r.Client, dpuDeployment, dpuNodeLabels, hasDisruptiveChanges); err != nil {
		conditions.AddFalse(
			dpuDeployment,
			dpuservicev1.ConditionDPUSetsReconciled,
			conditions.ReasonError,
			conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
		)
		return ctrl.Result{}, fmt.Errorf("error while reconciling the DPUSets: %w", err)
	}
	conditions.AddTrue(dpuDeployment, dpuservicev1.ConditionDPUSetsReconciled)

	return requeue, nil
}

// tracingRevision identifies the inputs of the DPUDeployment as the UID and generation of the
// objects it references. A change of one of them is a change of the DPUDeployment for tracing,
// although its own generation stays. The UID is included so an input deleted and recreated under
// the same name starts a new trace when its generation matches the old one. Objects that cannot be
// read are left out, so readiness does not matter.
func tracingRevision(ctx context.Context, c client.Client, dpuDeployment *dpuservicev1.DPUDeployment) string {
	var refs []client.Object
	add := func(ref client.Object, name string) {
		ref.SetNamespace(dpuDeployment.Namespace)
		ref.SetName(name)
		refs = append(refs, ref)
	}
	if dpuDeployment.Spec.DPUs.BFB != nil {
		add(&provisioningv1.BFB{}, *dpuDeployment.Spec.DPUs.BFB)
	}
	if dpuDeployment.Spec.DPUs.BlueFieldSoftware != nil {
		add(&provisioningv1.BlueFieldSoftware{}, *dpuDeployment.Spec.DPUs.BlueFieldSoftware)
	}
	if dpuDeployment.Spec.DPUs.FlavorTemplate != nil {
		add(&provisioningv1.DPUFlavorTemplate{}, *dpuDeployment.Spec.DPUs.FlavorTemplate)
	} else if dpuDeployment.Spec.DPUs.Flavor != nil {
		add(&provisioningv1.DPUFlavor{}, *dpuDeployment.Spec.DPUs.Flavor)
	}
	for _, service := range dpuDeployment.Spec.Services {
		add(&dpuservicev1.DPUServiceTemplate{}, service.ServiceTemplate)
		add(&dpuservicev1.DPUServiceConfiguration{}, service.ServiceConfiguration)
	}

	generations := make([]string, 0, len(refs))
	for _, ref := range refs {
		if err := c.Get(ctx, client.ObjectKeyFromObject(ref), ref); err != nil {
			continue
		}
		generations = append(generations, fmt.Sprintf("%T/%s/%s/%d", ref, ref.GetName(), ref.GetUID(), ref.GetGeneration()))
	}
	slices.Sort(generations)
	return digest.Short(digest.FromObjects(generations), 12)
}

// prepareDependencies prepares the DPUDeployment dependencies and returns them for the rest of the reconciliation loop
// to take effect
func prepareDependencies(ctx context.Context, c client.Client, dpuDeployment *dpuservicev1.DPUDeployment) (*dpuDeploymentDependencies, error) {
	deps, err := getDependencies(ctx, c, dpuDeployment)
	if err != nil {
		return nil, fmt.Errorf("error while getting the DPUDeployment dependencies: %w", err)
	}

	if err := updateDependencies(ctx, c, dpuDeployment, deps); err != nil {
		return nil, fmt.Errorf("error while marking DPUDeployment dependencies: %w", err)
	}

	return deps, nil
}

// updateDependencies marks the dependencies with a label and a finalizer to ensure that they are not deleted until the
// DPUDeployment is deleted. It also takes care of cleaning up stale dependencies so that they can be removed.
func updateDependencies(ctx context.Context, c client.Client, dpuDeployment *dpuservicev1.DPUDeployment, deps *dpuDeploymentDependencies) error {
	if err := markAllCurrentDependencies(ctx, c, dpuDeployment, deps); err != nil {
		return fmt.Errorf("error while marking all current DPUDeployment dependencies: %w", err)
	}

	if err := cleanAllStaleDependencies(ctx, c, dpuDeployment, deps); err != nil {
		return fmt.Errorf("error while cleaning up identifiers from all stale DPUDeployment dependencies: %w", err)
	}

	return nil
}

// markAllCurrentDependencies marks all the current dependencies with the correct identifiers
func markAllCurrentDependencies(ctx context.Context, c client.Client, dpuDeployment *dpuservicev1.DPUDeployment, deps *dpuDeploymentDependencies) error {
	if deps.BFB != nil {
		if err := markDependency(ctx, c, deps.BFB, dpuDeployment); err != nil {
			return fmt.Errorf(errMarkDependencyFmt, deps.BFB.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(deps.BFB), err)
		}
	}
	if deps.BlueFieldSoftware != nil {
		if err := markDependency(ctx, c, deps.BlueFieldSoftware, dpuDeployment); err != nil {
			return fmt.Errorf(errMarkDependencyFmt, deps.BlueFieldSoftware.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(deps.BlueFieldSoftware), err)
		}
	}

	if deps.DPUFlavorTemplate != nil {
		if err := markDependency(ctx, c, deps.DPUFlavorTemplate, dpuDeployment); err != nil {
			return fmt.Errorf(errMarkDependencyFmt, deps.DPUFlavorTemplate.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(deps.DPUFlavorTemplate), err)
		}
	} else if deps.DPUFlavor != nil {
		if err := markDependency(ctx, c, deps.DPUFlavor, dpuDeployment); err != nil {
			return fmt.Errorf(errMarkDependencyFmt, deps.DPUFlavor.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(deps.DPUFlavor), err)
		}
	}

	for _, serviceConfig := range deps.DPUServiceConfigurations {
		if err := markDependency(ctx, c, serviceConfig, dpuDeployment); err != nil {
			return fmt.Errorf(errMarkDependencyFmt, serviceConfig.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(serviceConfig), err)
		}
	}
	for _, serviceTemplate := range deps.DPUServiceTemplates {
		if err := markDependency(ctx, c, serviceTemplate, dpuDeployment); err != nil {
			return fmt.Errorf(errMarkDependencyFmt, serviceTemplate.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(serviceTemplate), err)
		}
	}
	return nil
}

// cleanAllStaleDependencies cleans all the identifiers from the stale DPUDeployment dependencies
func cleanAllStaleDependencies(ctx context.Context, c client.Client, dpuDeployment *dpuservicev1.DPUDeployment, deps *dpuDeploymentDependencies) error {
	for _, obj := range []client.ObjectList{
		&dpuservicev1.DPUServiceConfigurationList{},
		&dpuservicev1.DPUServiceTemplateList{},
		&provisioningv1.BFBList{},
		&provisioningv1.BlueFieldSoftwareList{},
		&provisioningv1.DPUFlavorList{},
		&provisioningv1.DPUFlavorTemplateList{},
	} {
		if err := c.List(ctx,
			obj,
			client.InNamespace(dpuDeployment.Namespace),
			client.MatchingLabels{
				dpuDeployment.GetDependentLabelKey(): dpuservicev1.DependentDPUDeploymentLabelValue,
			},
		); err != nil {
			return fmt.Errorf("error while listing %T: %w", obj, err)
		}

		switch t := obj.(type) {
		case *dpuservicev1.DPUServiceConfigurationList:
			objs := obj.(*dpuservicev1.DPUServiceConfigurationList).Items
			for _, dpuServiceConfiguration := range objs {
				if currentDPUServiceConfigurationDependency, ok := deps.DPUServiceConfigurations[dpuServiceConfiguration.Spec.DeploymentServiceName]; ok {
					if currentDPUServiceConfigurationDependency.Name == dpuServiceConfiguration.Name {
						continue
					}
				}
				if err := unmarkDependency(ctx, c, &dpuServiceConfiguration, dpuDeployment); err != nil {
					return fmt.Errorf(errUnmarkDependencyFmt, dpuServiceConfiguration.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(&dpuServiceConfiguration), err)
				}
			}
		case *dpuservicev1.DPUServiceTemplateList:
			objs := obj.(*dpuservicev1.DPUServiceTemplateList).Items
			for _, dpuServiceTemplate := range objs {
				if currentDPUServiceTemplateDependency, ok := deps.DPUServiceTemplates[dpuServiceTemplate.Spec.DeploymentServiceName]; ok {
					if currentDPUServiceTemplateDependency.Name == dpuServiceTemplate.Name {
						continue
					}
				}
				if err := unmarkDependency(ctx, c, &dpuServiceTemplate, dpuDeployment); err != nil {
					return fmt.Errorf(errUnmarkDependencyFmt, dpuServiceTemplate.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(&dpuServiceTemplate), err)
				}
			}
		case *provisioningv1.BFBList:
			objs := obj.(*provisioningv1.BFBList).Items
			for _, bfb := range objs {
				if deps.BFB != nil && bfb.Name == deps.BFB.Name {
					continue
				}
				if err := unmarkDependency(ctx, c, &bfb, dpuDeployment); err != nil {
					return fmt.Errorf(errUnmarkDependencyFmt, bfb.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(&bfb), err)
				}
			}
		case *provisioningv1.BlueFieldSoftwareList:
			objs := obj.(*provisioningv1.BlueFieldSoftwareList).Items
			for _, bfs := range objs {
				if deps.BlueFieldSoftware != nil && bfs.Name == deps.BlueFieldSoftware.Name {
					continue
				}
				if err := unmarkDependency(ctx, c, &bfs, dpuDeployment); err != nil {
					return fmt.Errorf(errUnmarkDependencyFmt, bfs.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(&bfs), err)
				}
			}
		case *provisioningv1.DPUFlavorList:
			objs := obj.(*provisioningv1.DPUFlavorList).Items
			for _, dpuFlavor := range objs {
				if deps.DPUFlavor != nil && dpuFlavor.Name == deps.DPUFlavor.Name {
					continue
				}
				if err := unmarkDependency(ctx, c, &dpuFlavor, dpuDeployment); err != nil {
					return fmt.Errorf(errUnmarkDependencyFmt, dpuFlavor.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(&dpuFlavor), err)
				}
			}
		case *provisioningv1.DPUFlavorTemplateList:
			if err := cleanStaleDPUFlavorTemplates(ctx, c, dpuDeployment, t.Items, deps.DPUFlavorTemplate); err != nil {
				return err
			}
		default:
			panic(fmt.Sprintf("type %v not handled", t))
		}
	}
	return nil
}

// cleanStaleDPUFlavorTemplates unmarks every DPUFlavorTemplate in items that is no longer the current
// dependency of the DPUDeployment.
func cleanStaleDPUFlavorTemplates(ctx context.Context, c client.Client, dpuDeployment *dpuservicev1.DPUDeployment, items []provisioningv1.DPUFlavorTemplate, current *provisioningv1.DPUFlavorTemplate) error {
	for _, dpuFlavorTemplate := range items {
		if current != nil && dpuFlavorTemplate.Name == current.Name {
			continue
		}
		if err := unmarkDependency(ctx, c, &dpuFlavorTemplate, dpuDeployment); err != nil {
			return fmt.Errorf(errUnmarkDependencyFmt, dpuFlavorTemplate.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(&dpuFlavorTemplate), err)
		}
	}
	return nil
}

// markDependency adds the DPUDeploymentFinalizer and a per-owner dependent label to obj via a patch.
// The label key is derived from the DPUDeployment GVK and namespaced name, allowing multiple
// DPUDeployments to each claim the object independently.
func markDependency(ctx context.Context, c client.Client, obj client.Object, dpuDeployment *dpuservicev1.DPUDeployment) error {
	dependentLabelKey := dpuDeployment.GetDependentLabelKey()
	objLabels := obj.GetLabels()
	_, hasLabel := objLabels[dependentLabelKey]
	if controllerutil.ContainsFinalizer(obj, dpuservicev1.DPUDeploymentFinalizer) && hasLabel {
		return nil
	}

	ctrllog.FromContext(ctx).WithValues(
		"gvk", obj.GetObjectKind().GroupVersionKind(),
		"object", client.ObjectKeyFromObject(obj),
		"finalizer", dpuservicev1.DPUDeploymentFinalizer,
		"label", dependentLabelKey).Info("Adding finalizer and associated label to dependent object")
	base := obj.DeepCopyObject().(client.Object)
	controllerutil.AddFinalizer(obj, dpuservicev1.DPUDeploymentFinalizer)
	if objLabels == nil {
		objLabels = make(map[string]string)
	}
	objLabels[dependentLabelKey] = dpuservicev1.DependentDPUDeploymentLabelValue
	obj.SetLabels(objLabels)
	return c.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// unmarkDependency removes the per-owner dependent label from obj and, if no other DPUDeployment
// labels remain, also removes the DPUDeploymentFinalizer via a patch.
func unmarkDependency(ctx context.Context, c client.Client, obj client.Object, dpuDeployment *dpuservicev1.DPUDeployment) error {
	dependentLabelKey := dpuDeployment.GetDependentLabelKey()
	objLabels := obj.GetLabels()
	_, hasLabel := objLabels[dependentLabelKey]
	if !hasLabel && !controllerutil.ContainsFinalizer(obj, dpuservicev1.DPUDeploymentFinalizer) {
		return nil
	}

	base := obj.DeepCopyObject().(client.Object)
	delete(objLabels, dependentLabelKey)
	obj.SetLabels(objLabels)

	var othersExist bool
	for k := range objLabels {
		if strings.HasPrefix(k, dpuservicev1.DependentDPUDeploymentLabelKeyPrefix) {
			othersExist = true
			break
		}
	}

	log := ctrllog.FromContext(ctx).WithValues(
		"gvk", obj.GetObjectKind().GroupVersionKind(),
		"object", client.ObjectKeyFromObject(obj))
	if !othersExist {
		log.Info("Removing finalizer from dependent object", "finalizer", dpuservicev1.DPUDeploymentFinalizer)
		controllerutil.RemoveFinalizer(obj, dpuservicev1.DPUDeploymentFinalizer)
	}

	log.Info("Removing associated label from dependent object", "label", dependentLabelKey)
	return c.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// verifyResourceFitting verifies that the user provided resources for DPUServices can fit the resources defined in the
// DPUFlavor
func verifyResourceFitting(dependencies *dpuDeploymentDependencies) error {
	dpuResources, systemReservedResources := dependencies.flavorResources()
	availableResources, err := dpfutils.GetAllocatableResources(dpuResources, systemReservedResources)
	if err != nil {
		return fmt.Errorf("can't calculate available DPU resources: %w", err)
	}

	if availableResources == nil {
		return nil
	}

	requestedResources := make(corev1.ResourceList)
	for _, dpuServiceTemplate := range dependencies.DPUServiceTemplates {
		for resourceName, requiredQuantity := range dpuServiceTemplate.Spec.ResourceRequirements {
			requestedResource := resource.Quantity{}
			if resource, ok := requestedResources[resourceName]; ok {
				requestedResource = resource
			}

			requestedResource.Add(requiredQuantity)
			requestedResources[resourceName] = requestedResource
		}
	}

	_, err = dpfutils.GetAllocatableResources(availableResources, requestedResources)
	if err != nil {
		e := &dpfutils.ResourcesExceedError{}
		if errors.As(err, &e) {
			return fmt.Errorf("there are not enough resources for DPUServices to fit in this DPUDeployment:  Additional resources needed: %v", e.AdditionalResourcesRequired)
		}
		return fmt.Errorf("can't calculate if requested resources fit: %w", err)
	}

	return nil
}

// verifyVersionMatching verifies that the provisioning software and DPUServiceTemplates have matching versions.
func verifyVersionMatching(dependencies *dpuDeploymentDependencies) error {
	provObjectType := dependencies.getDPUOSProvisioningObjectType()

	var errs []error
	for _, dpuServiceTemplate := range dependencies.DPUServiceTemplates {
		for dpuServiceVersionKey, provisioningVersionFunc := range GetServiceVersionKeyToProvisioningVersionValue() {
			if err := checkVersionConstraint(dpuServiceTemplate, dpuServiceVersionKey, provisioningVersionFunc(dependencies), provObjectType); err != nil {
				errs = append(errs, err)
			}
		}
	}

	return kerrors.NewAggregate(errs)
}

// checkVersionConstraint verifies a single DPUServiceTemplate version constraint against the
// version resolved from the provisioning dependency. It returns nil when the template declares no
// constraint for the key or when the constraint is satisfied.
func checkVersionConstraint(dpuServiceTemplate *dpuservicev1.DPUServiceTemplate, dpuServiceVersionKey, provisioningVersion, source string) error {
	if dpuServiceTemplate.Status.Versions == nil {
		return nil
	}

	serviceVersionConstraint, ok := dpuServiceTemplate.Status.Versions[dpuServiceVersionKey]
	if !ok {
		return nil
	}

	if provisioningVersion == "" {
		return fmt.Errorf("version constraint for '%s' found in DPUServiceTemplate '%s' cannot be checked: %s has no version for '%s'",
			dpuServiceVersionKey, dpuServiceTemplate.Name, source, dpuServiceVersionKey)
	}

	provisioningValue, err := semver.NewVersion(provisioningVersion)
	if err != nil {
		return fmt.Errorf("version '%s' found in %s is not parsable: %w", provisioningVersion, source, err)
	}

	dpuServiceTemplateValue, err := semver.NewConstraint(serviceVersionConstraint)
	if err != nil {
		return fmt.Errorf("version constraint '%s' found in DPUServiceTemplate '%s' is not parsable: %w", serviceVersionConstraint, dpuServiceTemplate.Name, err)
	}

	if !dpuServiceTemplateValue.Check(provisioningValue) {
		return fmt.Errorf("version constraint for '%s' found in DPUServiceTemplate '%s' is not satisfied by the version '%s' found in the given %s",
			dpuServiceVersionKey, dpuServiceTemplate.Name, provisioningVersion, source)
	}

	return nil
}

// getDependencies gets the DPUDeployment dependencies from the Kubernetes API Server.
func getDependencies(ctx context.Context, c client.Client, dpuDeployment *dpuservicev1.DPUDeployment) (*dpuDeploymentDependencies, error) {
	deps := &dpuDeploymentDependencies{
		DPUServiceConfigurations: make(map[string]*dpuservicev1.DPUServiceConfiguration),
		DPUServiceTemplates:      make(map[string]*dpuservicev1.DPUServiceTemplate),
	}

	if dpuDeployment.Spec.DPUs.BFB != nil {
		bfb := &provisioningv1.BFB{}
		key := client.ObjectKey{Namespace: dpuDeployment.Namespace, Name: *dpuDeployment.Spec.DPUs.BFB}
		if err := c.Get(ctx, key, bfb); err != nil {
			return deps, fmt.Errorf("error while getting %s %s: %w", provisioningv1.BFBGroupVersionKind.String(), key.String(), err)
		}
		if !conditions.IsTrue(bfb, conditions.TypeReady) {
			return deps, errors.New("BFB is not ready yet")
		}
		deps.BFB = bfb
	} else {
		blueFieldSoftware := &provisioningv1.BlueFieldSoftware{}
		key := client.ObjectKey{Namespace: dpuDeployment.Namespace, Name: *dpuDeployment.Spec.DPUs.BlueFieldSoftware}
		if err := c.Get(ctx, key, blueFieldSoftware); err != nil {
			return deps, fmt.Errorf("error while getting %s %s: %w", provisioningv1.BlueFieldGroupVersionKind.String(), key.String(), err)
		}
		if !conditions.IsTrue(blueFieldSoftware, conditions.TypeReady) {
			return deps, errors.New("BlueFieldSoftware is not ready yet")
		}
		deps.BlueFieldSoftware = blueFieldSoftware
	}

	if dpuDeployment.Spec.DPUs.FlavorTemplate != nil {
		dpuFlavorTemplate := &provisioningv1.DPUFlavorTemplate{}
		key := client.ObjectKey{Namespace: dpuDeployment.Namespace, Name: *dpuDeployment.Spec.DPUs.FlavorTemplate}
		if err := c.Get(ctx, key, dpuFlavorTemplate); err != nil {
			return deps, fmt.Errorf("error while getting %s %s: %w", provisioningv1.DPUFlavorTemplateGroupVersionKind.String(), key.String(), err)
		}
		deps.DPUFlavorTemplate = dpuFlavorTemplate
	} else if dpuDeployment.Spec.DPUs.Flavor != nil {
		dpuFlavor := &provisioningv1.DPUFlavor{}
		key := client.ObjectKey{Namespace: dpuDeployment.Namespace, Name: *dpuDeployment.Spec.DPUs.Flavor}
		if err := c.Get(ctx, key, dpuFlavor); err != nil {
			return deps, fmt.Errorf("error while getting %s %s: %w", provisioningv1.DPUFlavorGroupVersionKind.String(), key.String(), err)
		}
		deps.DPUFlavor = dpuFlavor
	} else {
		return deps, errors.New("exactly one of flavor or flavorTemplate must be set")
	}

	for service, config := range dpuDeployment.Spec.Services {
		serviceTemplate := &dpuservicev1.DPUServiceTemplate{}
		key := client.ObjectKey{Namespace: dpuDeployment.Namespace, Name: config.ServiceTemplate}
		if err := c.Get(ctx, key, serviceTemplate); err != nil {
			return deps, fmt.Errorf("error while getting %s %s: %w", dpuservicev1.DPUServiceTemplateGroupVersionKind.String(), key.String(), err)
		}
		if serviceTemplate.Spec.DeploymentServiceName != service {
			return deps, fmt.Errorf("service in DPUServiceTemplate %s doesn't match requested service in DPUDeployment", key.String())
		}
		// We can't check against the ObservedGeneration of the individual Ready condition because flux patcher patches
		// first the status conditions, then the spec and then the status of an object, meaning that we may have a
		// race condition where the conditions are updated, the versions in status field is outdated => version matching
		// passes on the first reconcile => service is updated => disruption.
		if !conditions.IsTrue(serviceTemplate, conditions.TypeReady) || serviceTemplate.Generation != serviceTemplate.Status.ObservedGeneration {
			return deps, fmt.Errorf("DPUServiceTemplate %s is not ready yet", key.String())
		}
		deps.DPUServiceTemplates[service] = serviceTemplate

		serviceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
		key = client.ObjectKey{Namespace: dpuDeployment.Namespace, Name: config.ServiceConfiguration}
		if err := c.Get(ctx, key, serviceConfiguration); err != nil {
			return deps, fmt.Errorf("error while getting %s %s: %w", dpuservicev1.DPUServiceConfigurationGroupVersionKind.String(), key.String(), err)
		}
		if serviceConfiguration.Spec.DeploymentServiceName != service {
			return deps, fmt.Errorf("service in DPUServiceConfiguration %s doesn't match requested service in DPUDeployment", key.String())
		}
		deps.DPUServiceConfigurations[service] = serviceConfiguration
	}

	return deps, nil
}

// reconcileDPUSets reconciles the DPUSets created by the DPUDeployment
// As part of this flow, we try to find existing DPUSets and update them to match the DPUDeployment spec instead of
// creating new ones. The reason behind that is so that we can minimize the mutations on DPU objects that impose infra
// changes (provisioning of BFB) that may be disruptive and take a lot of time.
func reconcileDPUSets(ctx context.Context, c client.Client, dpuDeployment *dpuservicev1.DPUDeployment, dpuNodeLabels map[string]string, hasDisruptiveChanges bool) error {
	owner := metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)

	// Grab existing DPUSets
	existingDPUSets := &provisioningv1.DPUSetList{}
	if err := c.List(ctx,
		existingDPUSets,
		client.MatchingLabels{
			dpuservicev1.ParentDPUDeploymentNameLabel: getParentDPUDeploymentLabelValue(client.ObjectKeyFromObject(dpuDeployment)),
		},
		client.InNamespace(dpuDeployment.Namespace)); err != nil {
		return fmt.Errorf("error while listing dpusets : %w", err)
	}

	dpuSetsToBeCreated := make([]*provisioningv1.DPUSet, 0)
	for _, dpuSetOption := range dpuDeployment.Spec.DPUs.DPUSets {
		newDPUSet := generateDPUSet(client.ObjectKeyFromObject(dpuDeployment),
			owner,
			&dpuSetOption,
			dpuDeployment,
			dpuNodeLabels,
			hasDisruptiveChanges)

		if i := matchDPUSetIndex(newDPUSet, existingDPUSets.Items); i >= 0 {
			// patch the existing dpuset
			tracing.InjectIntoObject(ctx, newDPUSet)
			if err := c.Patch(ctx, newDPUSet, client.Apply, client.ForceOwnership, client.FieldOwner(DPUDeploymentControllerName)); err != nil {
				return fmt.Errorf("error while patching %s %s: %w", newDPUSet.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(newDPUSet), err)
			}
			existingDPUSets.Items = deleteElementOrNil(existingDPUSets.Items, i, i+1)
			continue
		}
		dpuSetsToBeCreated = append(dpuSetsToBeCreated, newDPUSet)
	}

	// Create DPUSets to match what is defined in the DPUDeployment
	for _, dpuSet := range dpuSetsToBeCreated {
		tracing.InjectIntoObject(ctx, dpuSet)
		if err := c.Patch(ctx, dpuSet, client.Apply, client.ForceOwnership, client.FieldOwner(DPUDeploymentControllerName)); err != nil {
			return fmt.Errorf("error while patching %s %s: %w", dpuSet.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(dpuSet), err)
		}
	}

	// Cleanup the remaining stale DPUSets
	for _, dpuSet := range existingDPUSets.Items {
		if err := c.Delete(ctx, &dpuSet); err != nil {
			return fmt.Errorf("error while deleting %s %s: %w", dpuSet.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(&dpuSet), err)
		}
	}

	return nil
}

// matchDPUSetIndex tries to find a DPUSet that matches the expected input from a list and returns the index
func matchDPUSetIndex(expected *provisioningv1.DPUSet, existing []provisioningv1.DPUSet) int {
	// If the name is the same, we can assume that the DPUSet is the same
	// no need to check the spec
	for i, existingDPUSet := range existing {
		if existingDPUSet.Name == expected.Name {
			return i
		}
	}

	return -1
}

// generateDPUSet generates a DPUSet according to the DPUDeployment
func generateDPUSet(dpuDeploymentNamespacedName types.NamespacedName,
	owner *metav1.OwnerReference,
	dpuSetSettings *dpuservicev1.DPUSet,
	dpuDeployment *dpuservicev1.DPUDeployment,
	dpuNodeLabels map[string]string,
	hasDisruptiveChanges bool,
) *provisioningv1.DPUSet {
	dpuSet := &provisioningv1.DPUSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-%s", dpuDeploymentNamespacedName.Name, dpuSetSettings.NameSuffix),
			Namespace: dpuDeploymentNamespacedName.Namespace,
			Labels: map[string]string{
				dpuservicev1.ParentDPUDeploymentNameLabel: getParentDPUDeploymentLabelValue(dpuDeploymentNamespacedName),
			},
		},
		Spec: provisioningv1.DPUSetSpec{
			Strategy: dpuDeployment.Spec.DPUs.DPUSetStrategy,
			DPUTemplate: provisioningv1.DPUTemplate{
				Annotations: dpuSetSettings.DPUAnnotations,
				Spec: provisioningv1.DPUTemplateSpec{
					DPUFlavor:         dpuDeployment.Spec.DPUs.Flavor,
					DPUFlavorTemplate: dpuDeployment.Spec.DPUs.FlavorTemplate,
					SecureBoot:        dpuDeployment.Spec.DPUs.SecureBoot,
					AstraEnabled:      dpuDeployment.Spec.DPUs.AstraEnabled,
				},
			},
		},
	}

	if dpuDeployment.Spec.DPUs.BFB != nil {
		dpuSet.Spec.DPUTemplate.Spec.BFB = &provisioningv1.BFBReference{Name: *dpuDeployment.Spec.DPUs.BFB}
	} else if dpuDeployment.Spec.DPUs.BlueFieldSoftware != nil {
		dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware = &provisioningv1.BlueFieldSoftwareReference{Name: *dpuDeployment.Spec.DPUs.BlueFieldSoftware}
	}

	// Set DPUNodeSelector and DPUDeviceSelector accordingly preferring the new field over the deprecated one
	dpuSet.Spec.DPUNodeSelector = dpuSetSettings.DPUNodeSelector
	if dpuSet.Spec.DPUNodeSelector == nil {
		//nolint:staticcheck // Intentionally using deprecated field for backward compatibility
		dpuSet.Spec.DPUNodeSelector = dpuSetSettings.NodeSelector
	}

	dpuSet.Spec.DPUDeviceSelector = dpuSetSettings.DPUDeviceSelector
	//nolint:staticcheck // Intentionally using deprecated field for backward compatibility
	if dpuSet.Spec.DPUDeviceSelector == nil && dpuSetSettings.DPUSelector != nil && len(dpuSetSettings.DPUSelector) > 0 {
		// Convert deprecated map[string]string to *metav1.LabelSelector
		//nolint:staticcheck // Intentionally using deprecated field for backward compatibility
		dpuSet.Spec.DPUDeviceSelector = &metav1.LabelSelector{
			MatchLabels: dpuSetSettings.DPUSelector,
		}
	}

	dpuSet.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{Action: dpuDeployment.Spec.DPUs.NodeEffect}

	// Create a slice of NodeMaintenanceAdditionalRequestors
	// Each DPUService and DPUServiceChain has a NodeMaintenanceAdditionalRequestor.
	// This is needed because the DPUReadyController and the DPUDeployment Node Controller will need to remove those
	// requestors when those DPUServices and DPUServiceChains are ready.
	// Always populate this list regardless of whether changes are disruptive
	dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = make([]string, 0)
	_, skipChainRequestor := dpuDeployment.Annotations[skipDPUServiceChainRequestorAnnotationKey]
	for labelKey, revision := range dpuNodeLabels {
		// Skip DPUServiceChain requestor in case the relevant annotation is present
		if labelKey == dpuServiceChainVersionLabelAnnotationKey && skipChainRequestor {
			continue
		}
		requestor := getRequestorForDPUObjectVersion(getParentDPUDeploymentLabelValue(dpuDeploymentNamespacedName), revision)
		if !slices.Contains(dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors, requestor) {
			dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = append(dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors, requestor)
		}
	}
	slices.Sort(dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors)

	// The DPU version labels are routed by whether this rollout is disruptive. A disruptive value is applied
	// only after the configured Node Effect completes, whichever one it is. Otherwise it is applied immediately,
	// so a non-disruptive update never triggers a Node Effect.
	nodeLabels := map[string]string{
		dpuservicev1.ParentDPUDeploymentNameLabel: getParentDPUDeploymentLabelValue(dpuDeploymentNamespacedName),
	}
	var nodeEffectLabels map[string]string
	if hasDisruptiveChanges {
		nodeEffectLabels = maps.Clone(dpuNodeLabels)
	} else {
		maps.Copy(nodeLabels, dpuNodeLabels)
	}
	dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels = nodeEffectLabels

	dpuSet.Spec.DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{
		NodeLabels: nodeLabels,
	}

	// Set the DPUClusterSelector if it is set
	if dpuSetSettings.DPUClusterSelector != nil {
		dpuSet.Spec.DPUTemplate.Spec.Cluster.Selector = &metav1.LabelSelector{
			MatchLabels: dpuSetSettings.DPUClusterSelector,
		}
	}

	dpuSet.SetOwnerReferences([]metav1.OwnerReference{*owner})
	dpuSet.ObjectMeta.ManagedFields = nil
	dpuSet.SetGroupVersionKind(provisioningv1.DPUSetGroupVersionKind)

	return dpuSet
}

// getRequestorForDPUObjectVersion returns the requestor that should be added in the DPUNodeMaintenance for the given
// DPU* version.
func getRequestorForDPUObjectVersion(parentDPUDeploymentNameLabelValue string, version string) string {
	return fmt.Sprintf("%s_%s", parentDPUDeploymentNameLabelValue, version)
}

// reconcileDelete handles the deletion reconciliation loop.
func (r *DPUDeploymentReconciler) reconcileDelete(ctx context.Context, dpuDeployment *dpuservicev1.DPUDeployment) (ctrl.Result, error) {
	log := ctrllog.FromContext(ctx)
	log.Info("Reconciling delete")

	// We first remove the DPUServiceChain, DPUServiceInterface and DPUService and then the DPUSet to ensure that the
	// controllers running on the DPU cluster are able to run the deletion reconciliation loop and remove the
	// finalizers. If we don't do so, there is a deadlock if all the DPUs in the DPU Cluster are added by this very
	// same DPUDeployment.
	for _, obj := range []client.Object{
		&dpuservicev1.DPUServiceChain{},
		&dpuservicev1.DPUServiceInterface{},
		&dpuservicev1.DPUService{},
	} {
		if err := r.Client.DeleteAllOf(ctx,
			obj,
			client.InNamespace(dpuDeployment.Namespace),
			client.MatchingLabels{
				dpuservicev1.ParentDPUDeploymentNameLabel: getParentDPUDeploymentLabelValue(client.ObjectKeyFromObject(dpuDeployment)),
			},
		); err != nil {
			return ctrl.Result{}, fmt.Errorf("error while removing %T: %w", obj, err)
		}
	}

	var dpuServiceChainItems, dpuServiceInterfaceItems, dpuServiceItems, dpuSetItems int
	for obj, conditionType := range map[client.ObjectList]conditions.ConditionType{
		&dpuservicev1.DPUServiceChainList{}:     dpuservicev1.ConditionDPUServiceChainsReconciled,
		&dpuservicev1.DPUServiceInterfaceList{}: dpuservicev1.ConditionDPUServiceInterfacesReconciled,
		&dpuservicev1.DPUServiceList{}:          dpuservicev1.ConditionDPUServicesReconciled,
		&provisioningv1.DPUSetList{}:            dpuservicev1.ConditionDPUSetsReconciled,
	} {
		if err := r.Client.List(ctx,
			obj,
			client.InNamespace(dpuDeployment.Namespace),
			client.MatchingLabels{
				dpuservicev1.ParentDPUDeploymentNameLabel: getParentDPUDeploymentLabelValue(client.ObjectKeyFromObject(dpuDeployment)),
			},
		); err != nil {
			return ctrl.Result{}, fmt.Errorf("error while listing %T: %w", obj, err)
		}
		var msg string
		switch t := obj.(type) {
		case *dpuservicev1.DPUServiceChainList:
			dpuServiceChainItems += len(obj.(*dpuservicev1.DPUServiceChainList).Items)
			if dpuServiceChainItems > 0 {
				msg = fmt.Sprintf("There are still %d DPUServiceChains that are not completely deleted", dpuServiceChainItems)
				break
			}
			msg = "All DPUServiceChains are deleted"

		case *dpuservicev1.DPUServiceInterfaceList:
			dpuServiceInterfaceItems += len(obj.(*dpuservicev1.DPUServiceInterfaceList).Items)
			if dpuServiceInterfaceItems > 0 {
				msg = fmt.Sprintf("There are still %d DPUServiceInterfaces that are not completely deleted", dpuServiceInterfaceItems)
				break
			}
			msg = "All DPUServiceInterfaces are deleted"
		case *dpuservicev1.DPUServiceList:
			dpuServiceList := obj.(*dpuservicev1.DPUServiceList)
			dpuServiceItems += len(dpuServiceList.Items)

			// We need to unpause all the DPUServices because there might be stale DPUServices if the DPUDeployment
			// was deleted in the middle of a disruptive upgrade.
			// DPUService controller won't remove the finalizer if the DPUService is paused.
			for _, dpuService := range dpuServiceList.Items {
				if !dpuService.IsPaused() {
					continue
				}

				dpuService.Spec.Paused = ptr.To(false)
				dpuService.SetManagedFields(nil)
				dpuService.SetGroupVersionKind(dpuservicev1.DPUServiceGroupVersionKind)
				tracing.InjectIntoObject(ctx, &dpuService)
				if err := r.Client.Patch(ctx, &dpuService, client.Apply, client.ForceOwnership, client.FieldOwner(DPUDeploymentControllerName)); err != nil {
					if !apierrors.IsNotFound(err) {
						return ctrl.Result{}, fmt.Errorf("error while patching %s %s: %w", dpuService.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(&dpuService), err)
					}
				}
			}

			if dpuServiceItems > 0 {
				msg = fmt.Sprintf("There are still %d DPUServices that are not completely deleted", dpuServiceItems)
				break
			}
			msg = "All DPUServices are deleted"
		case *provisioningv1.DPUSetList:
			dpuSetItems += len(obj.(*provisioningv1.DPUSetList).Items)
			if dpuSetItems > 0 {
				msg = fmt.Sprintf("There are still %d DPUSets that are not completely deleted", dpuSetItems)
				break
			}
			msg = "All DPUSets are deleted"
		default:
			panic(fmt.Sprintf("type %v not handled", t))
		}
		conditions.AddFalse(
			dpuDeployment,
			conditionType,
			conditions.ReasonAwaitingDeletion,
			conditions.ConditionMessage(msg),
		)
	}

	if dpuServiceChainItems > 0 || dpuServiceInterfaceItems > 0 || dpuServiceItems > 0 {
		existingObjs := dpuServiceChainItems + dpuServiceInterfaceItems + dpuServiceItems + dpuSetItems
		log.Info(fmt.Sprintf("There are still %d child objects that are not completely deleted, requeueing before removing the finalizer.", existingObjs),
			"dpuservicechains", dpuServiceChainItems,
			"dpuserviceinterfaces", dpuServiceInterfaceItems,
			"dpuservices", dpuServiceItems,
			"dpusets", dpuSetItems,
		)
		return ctrl.Result{RequeueAfter: time.Duration(reconcileRequeueDuration.Load())}, nil
	}

	if err := r.Client.DeleteAllOf(ctx,
		&provisioningv1.DPUSet{},
		client.InNamespace(dpuDeployment.Namespace),
		client.MatchingLabels{
			dpuservicev1.ParentDPUDeploymentNameLabel: getParentDPUDeploymentLabelValue(client.ObjectKeyFromObject(dpuDeployment)),
		},
	); err != nil {
		return ctrl.Result{}, fmt.Errorf("error while removing %T: %w", &provisioningv1.DPUSet{}, err)
	}

	dpuSetList := &provisioningv1.DPUSetList{}
	if err := r.Client.List(ctx,
		dpuSetList,
		client.InNamespace(dpuDeployment.Namespace),
		client.MatchingLabels{
			dpuservicev1.ParentDPUDeploymentNameLabel: getParentDPUDeploymentLabelValue(client.ObjectKeyFromObject(dpuDeployment)),
		},
	); err != nil {
		return ctrl.Result{}, fmt.Errorf("error while listing %T: %w", dpuSetList, err)
	}
	dpuSetItems = len(dpuSetList.Items)
	var msg string
	if dpuSetItems > 0 {
		msg = fmt.Sprintf("There are still %d DPUSets that are not completely deleted", dpuSetItems)
	} else {
		msg = "All DPUSets are deleted"
	}
	conditions.AddFalse(
		dpuDeployment,
		dpuservicev1.ConditionDPUSetsReconciled,
		conditions.ReasonAwaitingDeletion,
		conditions.ConditionMessage(msg),
	)

	if dpuSetItems > 0 {
		log.Info(fmt.Sprintf("There are still %d child objects that are not completely deleted, requeueing before removing the finalizer.", dpuSetItems),
			"dpuservicechains", dpuServiceChainItems,
			"dpuserviceinterfaces", dpuServiceInterfaceItems,
			"dpuservices", dpuServiceItems,
			"dpusets", dpuSetItems,
		)
		return ctrl.Result{RequeueAfter: time.Duration(reconcileRequeueDuration.Load())}, nil
	}

	if err := releaseAllDependencies(ctx, r.Client, dpuDeployment); err != nil {
		return ctrl.Result{}, fmt.Errorf("error while releasing dependencies: %w", err)
	}

	log.Info("Removing finalizer")
	controllerutil.RemoveFinalizer(dpuDeployment, dpuservicev1.DPUDeploymentFinalizer)
	return ctrl.Result{}, nil
}

// releaseAllDependencies unmarks all the dependencies so that they can be deleted if needed
func releaseAllDependencies(ctx context.Context, c client.Client, dpuDeployment *dpuservicev1.DPUDeployment) error {
	for _, obj := range []client.ObjectList{
		&dpuservicev1.DPUServiceConfigurationList{},
		&dpuservicev1.DPUServiceTemplateList{},
		&provisioningv1.BFBList{},
		&provisioningv1.BlueFieldSoftwareList{},
		&provisioningv1.DPUFlavorList{},
		&provisioningv1.DPUFlavorTemplateList{},
	} {
		if err := c.List(ctx,
			obj,
			client.InNamespace(dpuDeployment.Namespace),
			client.MatchingLabels{
				dpuDeployment.GetDependentLabelKey(): dpuservicev1.DependentDPUDeploymentLabelValue,
			},
		); err != nil {
			return fmt.Errorf("error while listing %T: %w", obj, err)
		}
		switch t := obj.(type) {
		case *dpuservicev1.DPUServiceConfigurationList:
			objs := obj.(*dpuservicev1.DPUServiceConfigurationList).Items
			for _, o := range objs {
				if err := unmarkDependency(ctx, c, &o, dpuDeployment); err != nil {
					return fmt.Errorf(errUnmarkDependencyFmt, o.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(&o), err)
				}
			}
		case *dpuservicev1.DPUServiceTemplateList:
			objs := obj.(*dpuservicev1.DPUServiceTemplateList).Items
			for _, o := range objs {
				if err := unmarkDependency(ctx, c, &o, dpuDeployment); err != nil {
					return fmt.Errorf(errUnmarkDependencyFmt, o.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(&o), err)
				}
			}
		case *provisioningv1.BFBList:
			objs := obj.(*provisioningv1.BFBList).Items
			for _, o := range objs {
				if err := unmarkDependency(ctx, c, &o, dpuDeployment); err != nil {
					return fmt.Errorf(errUnmarkDependencyFmt, o.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(&o), err)
				}
			}
		case *provisioningv1.BlueFieldSoftwareList:
			objs := obj.(*provisioningv1.BlueFieldSoftwareList).Items
			for _, o := range objs {
				if err := unmarkDependency(ctx, c, &o, dpuDeployment); err != nil {
					return fmt.Errorf(errUnmarkDependencyFmt, o.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(&o), err)
				}
			}
		case *provisioningv1.DPUFlavorList:
			objs := obj.(*provisioningv1.DPUFlavorList).Items
			for _, o := range objs {
				if err := unmarkDependency(ctx, c, &o, dpuDeployment); err != nil {
					return fmt.Errorf(errUnmarkDependencyFmt, o.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(&o), err)
				}
			}
		case *provisioningv1.DPUFlavorTemplateList:
			objs := obj.(*provisioningv1.DPUFlavorTemplateList).Items
			for _, o := range objs {
				if err := unmarkDependency(ctx, c, &o, dpuDeployment); err != nil {
					return fmt.Errorf(errUnmarkDependencyFmt, o.GetObjectKind().GroupVersionKind().String(), client.ObjectKeyFromObject(&o), err)
				}
			}
		default:
			panic(fmt.Sprintf("type %v not handled", t))
		}
	}
	return nil
}

// updateSummary updates the status field of the DPUDeployment
func (r *DPUDeploymentReconciler) updateSummary(ctx context.Context, dpuDeployment *dpuservicev1.DPUDeployment) error {
	defer conditions.SetSummary(dpuDeployment)

	for objGVK, conditionType := range map[schema.GroupVersionKind]conditions.ConditionType{
		provisioningv1.GroupVersion.WithKind(provisioningv1.DPUSetListKind):          dpuservicev1.ConditionDPUSetsReady,
		dpuservicev1.GroupVersion.WithKind(dpuservicev1.DPUServiceChainListKind):     dpuservicev1.ConditionDPUServiceChainsReady,
		dpuservicev1.GroupVersion.WithKind(dpuservicev1.DPUServiceInterfaceListKind): dpuservicev1.ConditionDPUServiceInterfacesReady,
		dpuservicev1.GroupVersion.WithKind(dpuservicev1.DPUServiceListKind):          dpuservicev1.ConditionDPUServicesReady,
	} {
		objs := &unstructured.UnstructuredList{}
		objs.SetGroupVersionKind(objGVK)
		if err := r.Client.List(ctx,
			objs,
			client.MatchingLabels{
				dpuservicev1.ParentDPUDeploymentNameLabel: getParentDPUDeploymentLabelValue(client.ObjectKeyFromObject(dpuDeployment)),
			},
			client.InNamespace(dpuDeployment.Namespace),
		); err != nil {
			return fmt.Errorf("error while listing objects: %w", err)
		}

		var unreadyObjs []types.NamespacedName
		var err error

		unreadyObjs, err = getNotReadyUnstructuredObjects(objs)
		if err != nil {
			conditions.AddFalse(
				dpuDeployment,
				conditionType,
				conditions.ReasonPending,
				conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
			)
			return err
		}

		if len(unreadyObjs) > 0 {
			unreadyMessages := []string{}
			for _, unreadyObj := range unreadyObjs {
				unreadyMessages = append(unreadyMessages, unreadyObj.String())
			}
			message := conditions.ReadyConditionMessage("Objects are not ready", unreadyMessages)
			conditions.AddFalse(
				dpuDeployment,
				conditionType,
				conditions.ReasonPending,
				conditions.ConditionMessage(message),
			)
		} else {
			conditions.AddTrue(dpuDeployment, conditionType)
		}
	}

	return nil
}

// getNotReadyUnstructuredObjects returns a list of objects from a given list that are not in Ready state. This function
// works under the assumption that these objects implement the standard DPF conditions.
func getNotReadyUnstructuredObjects(objs *unstructured.UnstructuredList) ([]types.NamespacedName, error) {
	unreadyObjs := []types.NamespacedName{}
	for _, o := range objs.Items {
		conds, exists, err := unstructured.NestedSlice(o.Object, "status", "conditions")
		if err != nil {
			return nil, err
		}

		if !exists || len(conds) == 0 {
			unreadyObjs = append(unreadyObjs, types.NamespacedName{Name: o.GetName(), Namespace: o.GetNamespace()})
			continue
		}

		var isReady bool
		for _, condition := range conds {
			c := condition.(map[string]interface{})
			conditionType, exists, err := unstructured.NestedString(c, "type")
			if err != nil {
				return nil, err
			}
			if !exists {
				continue
			}
			if conditionType != string(conditions.TypeReady) {
				continue
			}

			conditionStatus, exists, err := unstructured.NestedString(c, "status")
			if err != nil {
				return nil, err
			}
			if !exists {
				continue
			}

			isReady = conditionStatus == string(metav1.ConditionTrue)
		}

		if !isReady {
			unreadyObjs = append(unreadyObjs, types.NamespacedName{Name: o.GetName(), Namespace: o.GetNamespace()})
		}
	}

	return unreadyObjs, nil
}

// getNotReadyDPUSets returns a list of DPUSets from a given list that are not ready.
// In the context of DPUDeployment, a DPUSet is ready when its Ready condition is true, its observed generation matches
// its generation, and its spec contains the expected label to be applied on the corev1.Nodes in the DPUCluster that
// represent the DPUs the DPUDeployment manages.
func getNotReadyDPUSets(dpuSets []provisioningv1.DPUSet, dpuNodeLabelKey, dpuNodeLabelValue string) []types.NamespacedName {
	unreadyObjs := []types.NamespacedName{}
	for _, dpuSet := range dpuSets {
		if conditions.IsTrue(&dpuSet, conditions.TypeReady) &&
			// This is important because in case the DPUSet failed to apply for whatever reason (e.g. webhook is down),
			// or in case the internal cache is not up to date, we might end up considering the DPUSet as ready which
			// is not really true.
			dpuSetHasExpectedDPUNodeLabel(&dpuSet, dpuNodeLabelKey, dpuNodeLabelValue) {
			continue
		}

		unreadyObjs = append(unreadyObjs, types.NamespacedName{Name: dpuSet.GetName(), Namespace: dpuSet.GetNamespace()})
	}

	return unreadyObjs
}

// dpuSetHasExpectedDPUNodeLabel reports whether the DPUSet template carries key=value. DPUDeployment routes its
// version labels to nodeEffect.nodeLabels for a disruptive rollout and to cluster.nodeLabels otherwise,
// so both maps are checked.
func dpuSetHasExpectedDPUNodeLabel(dpuSet *provisioningv1.DPUSet, key, value string) bool {
	if v, ok := dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels[key]; ok && v == value {
		return true
	}
	if cluster := dpuSet.Spec.DPUTemplate.Spec.Cluster; cluster != nil {
		if v, ok := cluster.NodeLabels[key]; ok && v == value {
			return true
		}
	}
	return false
}

func getParentDPUDeploymentLabelValue(dpuDeploymentNamespacedName types.NamespacedName) string {
	return fmt.Sprintf("%s_%s", dpuDeploymentNamespacedName.Namespace, dpuDeploymentNamespacedName.Name)
}

// deleteElementOrNil deletes an element from a slice or returns nil if this is the last element in the slice
func deleteElementOrNil[S ~[]E, E any](s S, i, j int) S {
	if len(s) == 1 {
		s = nil
	} else {
		s = slices.Delete(s, i, j)
	}
	return s
}

// getAggregatedDPUClusterSelector aggregates all DPUClusterSelectors from all DPUSet related settings
// found in the DPUDeployment and combines them with OR logic. This is used as a DPUClusterSelector
// for the DPUService* objects the DPUDeployment creates.
//
// The aggregation works as follows:
// - If any DPUSet has a nil/empty selector, returns nil (DPUService* objects match all clusters)
// - For each label key, aggregates all values from all DPUSets into an IN expression
// - Creates a LabelSelector that matches clusters targeted by ANY DPUSet
//
// Limitation: When DPUSets have different key combinations (e.g., set1={region:us-west,env:prod},
// set2={region:us-east,env:dev}), this creates a superset that matches ANY combination of the values.
func getAggregatedDPUClusterSelector(dpuDeployment *dpuservicev1.DPUDeployment) *metav1.LabelSelector {
	if len(dpuDeployment.Spec.DPUs.DPUSets) == 0 {
		return nil
	}

	// Map from key to slice of values for that key across all DPUSets
	keyToValues := make(map[string][]string)

	// Collect all DPUClusterSelectors from all DPUSets
	for _, dpuSet := range dpuDeployment.Spec.DPUs.DPUSets {
		// If any DPUSet has a nil/empty selector, services should match all clusters
		if len(dpuSet.DPUClusterSelector) == 0 {
			return nil
		}

		// Collect all label key-value pairs from this DPUSet
		for key, value := range dpuSet.DPUClusterSelector {
			keyToValues[key] = append(keyToValues[key], value)
		}
	}

	// Convert aggregated values into MatchExpressions with IN operator
	allMatchExpressions := make([]metav1.LabelSelectorRequirement, 0, len(keyToValues))
	for key, values := range keyToValues {
		// Deduplicate and sort for deterministic output
		uniqueValues := slices.Compact(slices.Sorted(slices.Values(values)))

		allMatchExpressions = append(allMatchExpressions, metav1.LabelSelectorRequirement{
			Key:      key,
			Operator: metav1.LabelSelectorOpIn,
			Values:   uniqueValues,
		})
	}

	// Sort expressions by key for deterministic output
	slices.SortFunc(allMatchExpressions, func(a, b metav1.LabelSelectorRequirement) int {
		return strings.Compare(a.Key, b.Key)
	})

	return &metav1.LabelSelector{
		MatchExpressions: allMatchExpressions,
	}
}
