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

package controller

import (
	"context"
	"fmt"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"

	"github.com/fluxcd/pkg/runtime/patch"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// dpuClusterManagerControllerName is the field owner of the cluster manager's patches.
const dpuClusterManagerControllerName = "dpuclustermanager"

var (
	watches    []*watchItem
	rawWatches []*rawWatchItem
)

type watchItem struct {
	object  client.Object
	handler handler.EventHandler
	opts    []builder.WatchesOption
}

type rawWatchItem struct {
	source source.TypedSource[reconcile.Request]
}

func RegisterWatch(object client.Object, eventHandler handler.EventHandler, opts ...builder.WatchesOption) {
	log.FromContext(context.Background()).V(1).Info("RegisterWatch start")
	watches = append(watches, &watchItem{object: object, handler: eventHandler, opts: opts})
	log.FromContext(context.Background()).V(1).Info("RegisterWatch end", "watch", watches)
}

// RegisterRawWatch registers a typed source watch.
func RegisterRawWatch(src source.TypedSource[reconcile.Request]) {
	log.FromContext(context.Background()).V(1).Info("RegisterRawWatch start")
	rawWatches = append(rawWatches, &rawWatchItem{source: src})
	log.FromContext(context.Background()).V(1).Info("RegisterRawWatch end", "watch", rawWatches)
}

type ClusterHandler interface {
	ReconcileCluster(context.Context, *provisioningv1.DPUCluster) (string, []metav1.Condition, error)
	CleanUpCluster(context.Context, *provisioningv1.DPUCluster) (bool, error)
	DPFOperatorConfigToDPUClusters(ctx context.Context, o client.Object) []reconcile.Request
	Type() string
}

// DPUClusterReconciler reconciles a DPUCluster object
type DPUClusterReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	ClusterHandler
}

// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=dpuclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=dpuclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=dpuclusters/finalizers,verbs=update
// +kubebuilder:rbac:groups=operator.dpu.nvidia.com,resources=dpfoperatorconfigs,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the DPUCluster object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.16.3/pkg/reconcile
func (r *DPUClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	logger := log.FromContext(ctx)

	dc := &provisioningv1.DPUCluster{}
	if err := r.Client.Get(ctx, req.NamespacedName, dc); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if dc.Spec.Type != r.ClusterHandler.Type() {
		logger.Info(fmt.Sprintf("skip non-match type %s, expect %s", dc.Spec.Type, r.ClusterHandler.Type()))
		return ctrl.Result{}, nil
	}

	if !dc.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(dc, provisioningv1.FinalizerCleanUp) {
			return ctrl.Result{}, nil
		}
		done, err := r.ClusterHandler.CleanUpCluster(ctx, dc)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to clean up, err: %v", err)
		} else if !done {
			return ctrl.Result{}, nil
		}
		controllerutil.RemoveFinalizer(dc, provisioningv1.FinalizerCleanUp)
		if err := r.Client.Update(ctx, dc); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to remove finalizer, err: %v", err)
		}
		return ctrl.Result{}, nil
	}

	if !controllerutil.ContainsFinalizer(dc, provisioningv1.FinalizerCleanUp) {
		logger.V(3).Info(fmt.Sprintf("add finalizer %s", provisioningv1.FinalizerCleanUp))
		controllerutil.AddFinalizer(dc, provisioningv1.FinalizerCleanUp)
		if err := r.Client.Update(ctx, dc); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to add finalizer, err: %v", err)
		}
	}

	switch dc.Status.Phase {
	case provisioningv1.PhaseCreating, provisioningv1.PhaseReady, provisioningv1.PhaseNotReady:
		// The finalizer above is written with Update on purpose: the provisioning controller adds
		// its own finalizer to the same object, and a patch would replace the whole list.
		patcher := patch.NewSerialPatcher(dc, r.Client)
		defer func() {
			if err := patcher.Patch(ctx, dc,
				patch.WithFieldOwner(dpuClusterManagerControllerName),
				patch.WithOwnedConditions{
					Conditions: conditions.TypesAsStrings(provisioningv1.DPUClusterManagerOwnedConditions),
				},
			); err != nil {
				reterr = kerrors.NewAggregate([]error{reterr, err})
			}
		}()
		conditions.EnsureConditions(dc, provisioningv1.DPUClusterManagerConditions)

		kubeconfig, conds, recErr := r.ClusterHandler.ReconcileCluster(ctx, dc)
		if recErr != nil {
			// For a better debugability, we will update the conditions even if the ReconcileCluster() returns an error
			logger.Error(fmt.Errorf("failed to reconcile cluster, err: %v", recErr), "")
		}
		if kubeconfig != "" && dc.Spec.Kubeconfig == "" {
			// Setting the kubeconfig changes the generation. The conditions are published on the
			// next reconcile, so they carry the generation they were evaluated for.
			logger.V(3).Info(fmt.Sprintf("set kubeconfig as %s", kubeconfig))
			dc.Spec.Kubeconfig = kubeconfig
			return ctrl.Result{}, recErr
		}

		for _, c := range conds {
			c.ObservedGeneration = dc.Generation
			meta.SetStatusCondition(&dc.Status.Conditions, c)
		}
		return ctrl.Result{}, recErr
	case "", provisioningv1.PhasePending, provisioningv1.PhaseFailed:
		logger.Info(fmt.Sprintf("skip %s cluster", dc.Status.Phase))
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, fmt.Errorf("unsupported phase %q", dc.Status.Phase)
}

// SetupWithManager sets up the controller with the Manager.
func (r *DPUClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&provisioningv1.DPUCluster{}).
		Watches(&operatorv1.DPFOperatorConfig{},
			handler.EnqueueRequestsFromMapFunc(r.DPFOperatorConfigToDPUClusters))
	for _, w := range watches {
		b.Watches(w.object, w.handler, w.opts...)
	}
	for _, w := range rawWatches {
		b.WatchesRawSource(w.source)
	}
	return b.Complete(r)
}
