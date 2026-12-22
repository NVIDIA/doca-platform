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

package bfb

import (
	"context"
	"fmt"
	"slices"
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/bfb/state"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/internal/utils/tracing"
	"github.com/nvidia/doca-platform/pkg/conditions"

	"github.com/fluxcd/pkg/runtime/patch"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	// controller name that will be used when reporting events
	BFBControllerName = "bfb"

	// legacyErrorCondition is the condition type earlier releases set while a BFB was in the
	// Error phase. The failure is reported on the Downloaded condition instead.
	legacyErrorCondition = "Error"
)

// BFBReconciler reconciles a BFB object
type BFBReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// BFBRegistryNodeLocal makes BFB status depend on the serving registry
	// replicas instead of files mounted into the provisioning controller.
	BFBRegistryNodeLocal bool
	// BFBRegistryNamespace is the namespace that contains the registry Pods.
	BFBRegistryNamespace string
}

// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=bfbs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=bfbs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=bfbs/finalizers,verbs=update

func (r *BFBReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconcile")

	bfb := &provisioningv1.BFB{}
	if err := r.Get(ctx, req.NamespacedName, bfb); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get BFB %w", err)
	}

	ctx, endSpan := tracing.ReconcileSpan(ctx, BFBControllerName, bfb)
	defer endSpan(&reterr)

	patcher := patch.NewSerialPatcher(bfb, r.Client)
	defer func() {
		logger.Info("Patching")
		// Ready is derived from the seeded conditions on every exit path. Deleted is
		// abnormal-true and stays out of the summary.
		conditions.SetSummary(bfb, conditions.ExcludeFromSummary(provisioningv1.BFBCondDeleted))
		if err := patcher.Patch(ctx, bfb,
			patch.WithFieldOwner(BFBControllerName),
			patch.WithStatusObservedGeneration{},
			patch.WithOwnedConditions{Conditions: conditions.TypesAsStrings(provisioningv1.BFBOwnedConditions)},
		); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, err})
		}
	}()
	conditions.EnsureConditions(bfb, provisioningv1.BFBConditions)
	// Drop the entry an upgrade leaves behind, so it cannot read True beside a True Ready.
	meta.RemoveStatusCondition(&bfb.Status.Conditions, legacyErrorCondition)

	// Add finalizer if not set and BFB is not currently deleting.
	if !controllerutil.ContainsFinalizer(bfb, provisioningv1.BFBFinalizer) && bfb.DeletionTimestamp.IsZero() {
		controllerutil.AddFinalizer(bfb, provisioningv1.BFBFinalizer)
		return ctrl.Result{}, nil
	}

	var replicas *bfbregistry.Replicas
	if r.BFBRegistryNodeLocal {
		var err error
		replicas, err = bfbregistry.ListReplicas(ctx, r.Client, r.BFBRegistryNamespace)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("list node-local BFB registry replicas: %w", err)
		}
		logger.V(1).Info("Evaluated node-local registry replicas",
			"servingReplicas", len(replicas.Serving),
			"reachableReplicas", len(replicas.Reachable))
	}

	currentState := state.GetBFBState(bfb, r.Recorder, replicas)
	if err := currentState.Handle(ctx, r.Client); err != nil {
		logger.Error(err, "BFB state handle error", "phase", bfb.Status.Phase)
		// Return error immediately to trigger exponential backoff
		return ctrl.Result{}, err
	}

	// Status modified in-place by state handlers
	// Always requeue to monitor state, even in Error phase to avoid getting stuck
	logger.Info(fmt.Sprintf("Requeue in %s", cutil.RequeueInterval), "current phase", bfb.Status.Phase)
	return ctrl.Result{RequeueAfter: cutil.RequeueInterval}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *BFBReconciler) SetupWithManager(mgr ctrl.Manager) error {
	controllerBuilder := ctrl.NewControllerManagedBy(mgr).
		For(&provisioningv1.BFB{})
	if !r.BFBRegistryNodeLocal {
		return controllerBuilder.Complete(r)
	}
	if r.BFBRegistryNamespace == "" {
		return fmt.Errorf("BFB registry namespace is required for the node-local layout")
	}
	return controllerBuilder.
		Watches(
			&corev1.Pod{},
			handler.EnqueueRequestsFromMapFunc(r.registryPodToBFBRequests),
			builder.WithPredicates(registryPodPredicate{namespace: r.BFBRegistryNamespace})).
		Complete(r)
}

func (r *BFBReconciler) registryPodToBFBRequests(
	ctx context.Context,
	obj client.Object,
) []reconcile.Request {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}
	requests := requestsFromAnnotations(pod.Annotations)
	log.FromContext(ctx).V(1).Info("Enqueued BFBs from registry Pod",
		"registryPod", client.ObjectKeyFromObject(pod),
		"bfbs", len(requests))
	return requests
}

func requestsFromAnnotations(annotations map[string]string) []reconcile.Request {
	keys := map[types.NamespacedName]struct{}{}
	for annotationKey, value := range annotations {
		if _, ok := bfbregistry.UIDFromAnnotationKey(annotationKey); !ok {
			continue
		}
		annotation, err := bfbregistry.DecodeBFBAnnotation(value)
		if err != nil {
			continue
		}
		keys[types.NamespacedName{Namespace: annotation.Namespace, Name: annotation.Name}] = struct{}{}
	}

	requests := make([]reconcile.Request, 0, len(keys))
	for key := range keys {
		requests = append(requests, reconcile.Request{NamespacedName: key})
	}
	slices.SortFunc(requests, func(a, b reconcile.Request) int {
		return strings.Compare(a.NamespacedName.String(), b.NamespacedName.String())
	})
	return requests
}

type registryPodPredicate struct {
	namespace string
}

func (p registryPodPredicate) Create(e event.CreateEvent) bool {
	return isRegistryPod(e.Object, p.namespace)
}

func (p registryPodPredicate) Delete(e event.DeleteEvent) bool {
	return isRegistryPod(e.Object, p.namespace)
}

func (p registryPodPredicate) Update(e event.UpdateEvent) bool {
	return isRegistryPod(e.ObjectOld, p.namespace) || isRegistryPod(e.ObjectNew, p.namespace)
}

func (p registryPodPredicate) Generic(e event.GenericEvent) bool {
	return isRegistryPod(e.Object, p.namespace)
}

func isRegistryPod(obj client.Object, namespace string) bool {
	if obj.GetNamespace() != namespace {
		return false
	}
	for key, value := range bfbregistry.RegistryPodLabels() {
		if obj.GetLabels()[key] != value {
			return false
		}
	}
	return true
}
