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

package dpucluster

import (
	"context"
	"fmt"
	"sync"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/allocator"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/internal/utils/tracing"
	"github.com/nvidia/doca-platform/pkg/conditions"

	"github.com/fluxcd/pkg/runtime/patch"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// DPUClusterControllerName is the controllers name that will be used when reporting events
const DPUClusterControllerName = "dpucluster"

// reasonHealthCheckFailed is the reason of ControlPlaneReady when the API server of the cluster
// does not answer.
const reasonHealthCheckFailed conditions.ConditionReason = "HealthCheckFailed"

var (
	// excludedFromSummary keeps the rotation conditions out of Ready. Their healthy steady state is
	// False.
	excludedFromSummary = conditions.ExcludeFromSummary(
		conditions.ConditionType(provisioningv1.ConditionEtcdEncryptionRotationInProgress),
		conditions.ConditionType(provisioningv1.ConditionEtcdEncryptionRotationBlocked),
	)

	patchOptions = []patch.Option{
		patch.WithFieldOwner(DPUClusterControllerName),
		patch.WithOwnedConditions{
			Conditions: conditions.TypesAsStrings(provisioningv1.DPUClusterConditions),
		},
	}
)

// DPUClusterReconciler reconciles a DPUCluster object
type DPUClusterReconciler struct {
	client.Client
	Scheme       *runtime.Scheme
	Recorder     record.EventRecorder
	adminClients sync.Map
	Allocator    allocator.Allocator
}

// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=dpuclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=dpuclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=dpuclusters/finalizers,verbs=update

func (r *DPUClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconcile")

	dc := &provisioningv1.DPUCluster{}
	if err := r.Client.Get(ctx, req.NamespacedName, dc); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get DPUCluster %w", err)
	}

	ctx, endSpan := tracing.ReconcileSpan(ctx, DPUClusterControllerName, dc)
	defer endSpan(&reterr)

	if !dc.DeletionTimestamp.IsZero() {
		controlPlaneReady := conditions.Get(dc, conditions.ConditionType(provisioningv1.ConditionControlPlaneReady))
		if controlPlaneReady == nil || controlPlaneReady.Reason != string(conditions.ReasonAwaitingDeletion) {
			// The allocator learns about the deletion before the status is patched, so no DPU is
			// assigned to this cluster while the patch and the next reconcile are on their way.
			if controllerutil.ContainsFinalizer(dc, provisioningv1.FinalizerInternalCleanUp) {
				r.Allocator.SaveCluster(dc)
			}
			// Patched here and not in a defer: removing the last finalizer deletes the object.
			patcher := patch.NewSerialPatcher(dc, r.Client)
			conditions.AddFalse(dc, conditions.ConditionType(provisioningv1.ConditionControlPlaneReady),
				conditions.ReasonAwaitingDeletion, "DPUCluster is being deleted")
			conditions.SetSummary(dc, excludedFromSummary)
			if err := patcher.Patch(ctx, dc, patchOptions...); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to patch DPUCluster %w", err)
			}
			// The patch changes the resourceVersion. The event it produces reconciles the deletion
			// with a fresh object.
			return ctrl.Result{}, nil
		}
		// The cluster manager holds its own finalizer. Nothing is left to do here once this
		// controller's finalizer is removed.
		if !controllerutil.ContainsFinalizer(dc, provisioningv1.FinalizerInternalCleanUp) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, r.reconcileDelete(ctx, dc)
	}

	// The finalizer is written with Update on purpose: the cluster manager adds its own finalizer
	// to the same object, and a patch would replace the whole list.
	if !controllerutil.ContainsFinalizer(dc, provisioningv1.FinalizerInternalCleanUp) {
		logger.Info(fmt.Sprintf("add finalizer %s", provisioningv1.FinalizerInternalCleanUp))
		controllerutil.AddFinalizer(dc, provisioningv1.FinalizerInternalCleanUp)
		if err := r.Client.Update(ctx, dc); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to add finalizer %w", err)
		}
	}

	patcher := patch.NewSerialPatcher(dc, r.Client)
	defer func() {
		conditions.SetSummary(dc, excludedFromSummary)
		if err := patcher.Patch(ctx, dc, patchOptions...); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, err})
		}
	}()
	conditions.EnsureConditions(dc, provisioningv1.DPUClusterConditions)

	r.Allocator.SaveCluster(dc)
	dc.Status.NodesCount = r.Allocator.GetDPUsCount(dc)
	logger.V(3).Info(fmt.Sprintf("NodesCount: %d", dc.Status.NodesCount))
	// A cluster's families will come from its own Service ranges. DPU clusters don't
	// have Service ranges of their own yet, so every cluster is IPv4.
	dc.Status.IPFamilies = []corev1.IPFamily{corev1.IPv4Protocol}

	if dc.Status.Phase == provisioningv1.PhasePending {
		dc.Status.Phase = provisioningv1.PhaseCreating
		logger.Info("Start creating cluster")
		return ctrl.Result{}, nil
	}

	allTrue, isCreated := true, false
	for _, cond := range dc.Status.Conditions {
		if isDPUClusterReadinessAggregationIgnoredCondition(provisioningv1.ConditionType(cond.Type)) {
			continue
		}
		allTrue = allTrue && (cond.Status == metav1.ConditionTrue)
		if cond.Type == string(provisioningv1.ConditionCreated) {
			isCreated = cond.Status == metav1.ConditionTrue
		}
	}
	allTrue = allTrue && isCreated

	var errList []error
	if allTrue {
		var healthCheckErr error
		var healthCheckMsg string

		adminClient, err := r.getOrCreateClient(ctx, dc)
		if err != nil {
			healthCheckErr = err
			healthCheckMsg = "failed to get admin client"
		} else if serverVersion, err := adminClient.ServerVersion(); err != nil {
			healthCheckErr = err
			healthCheckMsg = "health check failed"
		} else {
			dc.Status.Version = serverVersion.GitVersion
		}

		if healthCheckErr != nil {
			conditions.AddFalse(dc, conditions.ConditionType(provisioningv1.ConditionControlPlaneReady),
				reasonHealthCheckFailed, conditions.ConditionMessage(healthCheckErr.Error()))
			dc.Status.Phase = provisioningv1.PhaseNotReady
			errList = append(errList, fmt.Errorf("%s, err: %v", healthCheckMsg, healthCheckErr))
		} else {
			logger.Info("Cluster is Ready")
			conditions.AddTrue(dc, conditions.ConditionType(provisioningv1.ConditionControlPlaneReady))
			dc.Status.Phase = provisioningv1.PhaseReady
		}
	} else {
		conditions.AddUnknown(dc, conditions.ConditionType(provisioningv1.ConditionControlPlaneReady),
			conditions.ReasonPending, "Waiting for the cluster manager conditions")
		switch dc.Status.Phase {
		case provisioningv1.PhaseReady, provisioningv1.PhaseNotReady:
			logger.Info("Cluster is not Ready")
			dc.Status.Phase = provisioningv1.PhaseNotReady
		default: // no-op
		}
	}
	return ctrl.Result{}, kerrors.NewAggregate(errList)
}

func isDPUClusterReadinessAggregationIgnoredCondition(conditionType provisioningv1.ConditionType) bool {
	switch conditionType {
	case provisioningv1.ConditionReady, provisioningv1.ConditionControlPlaneReady:
		// Written by this controller from the conditions it aggregates here.
		return true
	case provisioningv1.ConditionEtcdEncryptionRotationInProgress,
		provisioningv1.ConditionEtcdEncryptionRotationBlocked:
		// Rotation conditions describe encryption-at-rest progress. Their healthy
		// steady state is False, so they must not gate DPUCluster readiness.
		return true
	default:
		return false
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *DPUClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&provisioningv1.DPUCluster{}).
		Watches(&provisioningv1.DPU{},
			handler.EnqueueRequestsFromMapFunc(r.dpuToDPUClusterReq),
			builder.WithPredicates(tracing.IgnoreTraceOnlyUpdates())).
		Complete(r)
}

func (r *DPUClusterReconciler) dpuToDPUClusterReq(ctx context.Context, obj client.Object) []reconcile.Request {
	dpu := obj.(*provisioningv1.DPU)
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{
			Name:      dpu.Spec.Cluster.Name,
			Namespace: dpu.Spec.Cluster.Namespace,
		},
	}}
}

func (r *DPUClusterReconciler) reconcileDelete(ctx context.Context, dc *provisioningv1.DPUCluster) error {
	r.Allocator.SaveCluster(dc)

	dpuList := &provisioningv1.DPUList{}
	if err := r.Client.List(ctx, dpuList); err != nil {
		return fmt.Errorf("failed to list DPUs %w", err)
	}

	dpuCountOfCluster := 0
	for _, dpu := range dpuList.Items {
		if dpu.Spec.Cluster.Name == dc.Name && dpu.Spec.Cluster.Namespace == dc.Namespace {
			dpuCountOfCluster += 1
		}
	}

	if dpuCountOfCluster != 0 {
		return fmt.Errorf("there are still DPUs in the cluster")
	}

	r.Allocator.RemoveCluster(dc)
	r.adminClients.Delete(dc.UID)
	controllerutil.RemoveFinalizer(dc, provisioningv1.FinalizerInternalCleanUp)

	if err := r.Client.Update(ctx, dc); err != nil {
		return fmt.Errorf("failed to update DPUCluster %w", err)
	}

	// Waiting for existing DPUs to trigger finalizer removal again.
	return nil
}

func (r *DPUClusterReconciler) getOrCreateClient(ctx context.Context, dc *provisioningv1.DPUCluster) (*kubernetes.Clientset, error) {
	if dc == nil {
		return nil, fmt.Errorf("dc is nil")
	}
	if value, ok := r.adminClients.Load(dc.UID); ok {
		return value.(*kubernetes.Clientset), nil
	}

	clientSet, _, err := cutil.GetClientset(ctx, r.Client, dc)
	if err != nil {
		return nil, err
	}
	r.adminClients.Store(dc.UID, clientSet)
	return clientSet, nil
}
