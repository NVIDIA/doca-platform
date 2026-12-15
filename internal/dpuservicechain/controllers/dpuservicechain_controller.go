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

//nolint:dupl
package controllers

import (
	"context"
	"errors"
	"fmt"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	dpfutils "github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/internal/utils/tracing"
	"github.com/nvidia/doca-platform/pkg/conditions"
	"github.com/nvidia/doca-platform/pkg/dpucluster"
	"github.com/nvidia/doca-platform/pkg/utils/predicates"

	"github.com/fluxcd/pkg/runtime/patch"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var _ objectsInDPUClustersReconciler = &DPUServiceChainReconciler{}

func (r *DPUServiceChainReconciler) calculateDPUServiceObjectStateBasedOnStatus(_ []*dpucluster.Config, _ dpuservicev1.DPUServiceObject) (bool, error) {
	return false, nil
}

// DPUServiceChainReconciler reconciles a DPUServiceChain object
type DPUServiceChainReconciler struct {
	client.Client
	Scheme      *runtime.Scheme
	controller  controller.Controller
	RemoteCache *dpucluster.RemoteCache
}

const (
	DPUServiceChainControllerName = "dpuservicechaincontroller"
)

// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=dpuservicechains,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=dpuservicechains/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=dpuservicechains/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kamaji.clastix.io,resources=tenantcontrolplanes,verbs=get;list;watch

// Reconcile reconciles changes in a DPUServiceChain.
//
//nolint:dupl
func (r *DPUServiceChainReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	log := ctrllog.FromContext(ctx)
	log.Info("Reconciling")

	dpuServiceChain := &dpuservicev1.DPUServiceChain{}
	if err := r.Client.Get(ctx, req.NamespacedName, dpuServiceChain); err != nil {
		if apierrors.IsNotFound(err) {
			// Return early if the object is not found.
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	ctx, endSpan := tracing.ReconcileSpan(ctx, DPUServiceChainControllerName, dpuServiceChain)
	defer endSpan(&reterr)

	patcher := patch.NewSerialPatcher(dpuServiceChain, r.Client)

	// Defer a patch call to always patch the object when Reconcile exits.
	defer func() {
		log.Info("Patching")

		if err := updateSummaryWithRepresentorsPresent(ctx, r, r.Client, dpuservicev1.ConditionServiceChainSetReady, dpuServiceChain); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, err})
		}
		if err := patcher.Patch(ctx, dpuServiceChain,
			patch.WithFieldOwner(DPUServiceChainControllerName),
			patch.WithStatusObservedGeneration{},
			patch.WithOwnedConditions{Conditions: conditions.TypesAsStrings(dpuservicev1.DPUServiceChainConditions)},
		); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, err})
		}
	}()

	conditions.EnsureConditions(dpuServiceChain, dpuservicev1.DPUServiceChainConditions)

	// Handle deletion reconciliation loop.
	if !dpuServiceChain.ObjectMeta.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, dpuServiceChain)
	}

	// Add finalizer if not set.
	if !controllerutil.ContainsFinalizer(dpuServiceChain, dpuservicev1.DPUServiceChainFinalizer) {
		log.Info("Adding finalizer")
		controllerutil.AddFinalizer(dpuServiceChain, dpuservicev1.DPUServiceChainFinalizer)
		return ctrl.Result{}, nil
	}

	return r.reconcile(ctx, dpuServiceChain)
}

// reconcile handles the main reconciliation loop
//
//nolint:unparam
func (r *DPUServiceChainReconciler) reconcile(ctx context.Context, dpuServiceChain *dpuservicev1.DPUServiceChain) (ctrl.Result, error) {
	if err := reconcileObjectsInDPUClusters(ctx, r, r.Client, dpuServiceChain); err != nil {
		e := &longOperationError{}
		conditions.AddFalse(
			dpuServiceChain,
			dpuservicev1.ConditionServiceChainSetReconciled,
			conditions.ReasonError,
			conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
		)
		// We enqueue without exponential backoff if the error is a longOperationError because this
		// error is returned when we know an operation that was triggered will take time to complete
		if errors.As(err, &e) {
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	conditions.AddTrue(
		dpuServiceChain,
		dpuservicev1.ConditionServiceChainSetReconciled,
	)

	// start watching the ServiceChainSet in the DPU clusters
	if err := watchObjectsInDPUClusters(ctx, r.Client, r); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

func (r *DPUServiceChainReconciler) reconcileDelete(ctx context.Context, dpuServiceChain *dpuservicev1.DPUServiceChain) (ctrl.Result, error) {
	log := ctrllog.FromContext(ctx)
	log.Info("Reconciling delete")
	if err := reconcileObjectDeletionInDPUClusters(ctx, r, r.Client, dpuServiceChain); err != nil {
		e := &longOperationError{}
		if errors.As(err, &e) {
			log.Info(fmt.Sprintf("Requeueing because %s", err.Error()))
			conditions.AddFalse(
				dpuServiceChain,
				dpuservicev1.ConditionServiceChainSetReconciled,
				conditions.ReasonAwaitingDeletion,
				conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
			)
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		return ctrl.Result{}, fmt.Errorf("error while reconciling deletion of objects in DPU clusters: %w", err)
	}

	log.Info("Removing finalizer")
	controllerutil.RemoveFinalizer(dpuServiceChain, dpuservicev1.DPUServiceChainFinalizer)
	return ctrl.Result{}, nil
}

func (r *DPUServiceChainReconciler) getObjectsInDPUCluster(ctx context.Context, k8sClient client.Client, dpuObject dpuservicev1.DPUServiceObject) ([]unstructured.Unstructured, error) {
	scs := &unstructured.Unstructured{}
	scs.SetGroupVersionKind(dpuservicev1.ServiceChainSetGroupVersionKind)
	key := client.ObjectKey{Namespace: dpuObject.GetNamespace(), Name: dpuObject.GetName()}
	err := k8sClient.Get(ctx, key, scs)
	if err != nil {
		return nil, fmt.Errorf("error while getting %s %s: %w", scs.GetObjectKind().GroupVersionKind().String(), key.String(), err)
	}

	return []unstructured.Unstructured{*scs}, nil
}

func (r *DPUServiceChainReconciler) createOrUpdateObjectsInDPUCluster(ctx context.Context, k8sClient client.Client, _ types.NamespacedName, dpuObject dpuservicev1.DPUServiceObject) error {
	dpuServiceChain := dpuObject.(*dpuservicev1.DPUServiceChain)
	scs := &dpuservicev1.ServiceChainSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        dpuServiceChain.Name,
			Namespace:   dpuServiceChain.Namespace,
			Labels:      dpuServiceChain.Spec.Template.Labels,
			Annotations: dpuServiceChain.Spec.Template.Annotations,
		},
		Spec: *dpuServiceChain.Spec.Template.Spec.DeepCopy(),
	}
	scs.ObjectMeta.ManagedFields = nil
	scs.SetGroupVersionKind(dpuservicev1.GroupVersion.WithKind("ServiceChainSet"))

	// TODO NOAM: Remove this line once the podrestart controller is implemented
	if err := validateMTUValueInSwitches(r.Client, ctx, scs.Spec.Template.Spec.Switches); err != nil {
		return err
	}

	// Propagate this reconcile's trace context onto the ServiceChainSet so its own controller's
	// span continues this trace instead of starting an unparented one.
	tracing.InjectIntoObject(ctx, scs)
	return k8sClient.Patch(ctx, scs, client.Apply, client.ForceOwnership, client.FieldOwner(DPUServiceChainControllerName))
}

func (r *DPUServiceChainReconciler) deleteObjectsInDPUCluster(ctx context.Context, k8sClient client.Client, dpuObject dpuservicev1.DPUServiceObject) error {
	dpuServiceChain := dpuObject.(*dpuservicev1.DPUServiceChain)
	scs := &dpuservicev1.ServiceChainSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dpuServiceChain.Name,
			Namespace: dpuServiceChain.Namespace,
		},
	}
	return k8sClient.Delete(ctx, scs)
}

func (r *DPUServiceChainReconciler) getUnreadyObjects(objects []unstructured.Unstructured) ([]types.NamespacedName, error) {
	unreadyObjs := []types.NamespacedName{}
	for _, o := range objects {
		serviceChainSet := &dpuservicev1.ServiceChainSet{}
		err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &serviceChainSet)
		if err != nil {
			return nil, fmt.Errorf("convert unstructured to %T: %w", serviceChainSet, err)
		}
		if meta.IsStatusConditionTrue(serviceChainSet.GetConditions(), string(conditions.TypeReady)) {
			continue
		}
		unreadyObjs = append(unreadyObjs, types.NamespacedName{Name: o.GetName(), Namespace: o.GetNamespace()})
	}
	return unreadyObjs, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *DPUServiceChainReconciler) SetupWithManager(mgr ctrl.Manager) error {
	c, err := ctrl.NewControllerManagedBy(mgr).
		For(&dpuservicev1.DPUServiceChain{}).
		Watches(&provisioningv1.DPUCluster{}, handler.EnqueueRequestsFromMapFunc(r.DPUClusterToDPUServiceChain)).
		Build(r)

	if err != nil {
		return err
	}

	r.controller = c
	return nil
}

// DPUClusterToDPUServiceChain ensures all DPUServiceChains are updated each time there is an update to a DPUCluster.
func (r *DPUServiceChainReconciler) DPUClusterToDPUServiceChain(ctx context.Context, o client.Object) []ctrl.Request {
	result := []ctrl.Request{}
	dpuServiceList := &dpuservicev1.DPUServiceChainList{}
	if err := r.Client.List(ctx, dpuServiceList); err != nil {
		return nil
	}
	for _, m := range dpuServiceList.Items {
		name := client.ObjectKey{Namespace: m.Namespace, Name: m.Name}
		result = append(result, ctrl.Request{NamespacedName: name})
	}
	return result
}

// registerKindToWatcher registers the ServiceChainSet kind to the remote cache watcher
// so that the DPUServiceChain controller can watch for changes in the ServiceChainSet objects
// in the DPU clusters. This is used to trigger reconciliation of the DPUServiceChain
// when a ServiceChainSet is created, updated, or deleted in any of the DPU clusters.
func (r *DPUServiceChainReconciler) registerKindToWatcher(ctx context.Context, dpuCluster client.ObjectKey) error {
	return r.RemoteCache.Watch(ctx, dpuCluster, dpucluster.NewWatcher(dpucluster.WatcherOptions{
		Name:         "dpuservicechain-watch-servicechainset",
		Watcher:      r.controller,
		Kind:         &dpuservicev1.ServiceChainSet{},
		EventHandler: handler.EnqueueRequestsFromMapFunc(r.serviceChainSetToDPUServiceChain),
		Predicates:   []predicate.TypedPredicate[client.Object]{predicates.TypedResourceIsChanged[client.Object]()},
	}))
}

func (r *DPUServiceChainReconciler) serviceChainSetToDPUServiceChain(ctx context.Context, o client.Object) []reconcile.Request {
	log := ctrllog.FromContext(ctx)
	set, ok := o.(*dpuservicev1.ServiceChainSet)
	if !ok {
		log.Error(fmt.Errorf("expected a ServiceChainSet but got a %T", o), "Failed to convert object")
		return nil
	}

	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: set.Namespace, Name: set.Name}}}
}

// validateMTUValueInSwitches ensures MTU values defined in the switches are valid. Returns error if any of them is
// invalid.
func validateMTUValueInSwitches(r client.Client, ctx context.Context, switches []dpuservicev1.Switch) error {
	if len(switches) == 0 {
		return nil
	}

	highSpeedMTU, err := getHighSpeedMTU(r, ctx)
	if err != nil {
		return err
	}

	var errs []error
	for _, s := range switches {
		if *s.ServiceMTU > *highSpeedMTU {
			errs = append(errs, fmt.Errorf("MTU %d can't be bigger than the high speed MTU %d", *s.ServiceMTU, *highSpeedMTU))
		}

	}
	return kerrors.NewAggregate(errs)
}

// getHighSpeedMTU gets the high speed MTU from the DPFOperatorConfig
func getHighSpeedMTU(r client.Client, ctx context.Context) (*int, error) {
	dpfOperatorConfig, err := dpfutils.GetDPFOperatorConfig(ctx, r)
	if err != nil {
		return nil, err
	}

	return dpfOperatorConfig.Spec.Networking.HighSpeedMTU, nil
}
