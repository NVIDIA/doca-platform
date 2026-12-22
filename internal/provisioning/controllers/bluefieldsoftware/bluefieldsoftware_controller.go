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

package bluefieldsoftware

import (
	"context"
	"fmt"
	"slices"
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/bluefieldsoftware/state"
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
	BlueFieldSoftwareControllerName = "bluefieldsoftware"

	// legacyErrorCondition is the condition type earlier releases set while a BlueFieldSoftware
	// was in the Error phase. The failure is reported on the failing milestone instead.
	legacyErrorCondition = "Error"
)

// BlueFieldSoftwareReconciler reconciles a BlueFieldSoftware object
type BlueFieldSoftwareReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	// BFBRegistryNodeLocal makes BlueFieldSoftware status depend on the
	// components reported by serving registry replicas.
	BFBRegistryNodeLocal bool
	// BFBRegistryNamespace is the namespace that contains the registry Pods.
	BFBRegistryNamespace string
}

// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=bluefieldsoftwares,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=bluefieldsoftwares/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=provisioning.dpu.nvidia.com,resources=bluefieldsoftwares/finalizers,verbs=update

func (r *BlueFieldSoftwareReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	logger := log.FromContext(ctx)
	logger.Info("Reconcile")

	bfs := &provisioningv1.BlueFieldSoftware{}
	if err := r.Get(ctx, req.NamespacedName, bfs); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get BlueFieldSoftware %w", err)
	}

	ctx, endSpan := tracing.ReconcileSpan(ctx, BlueFieldSoftwareControllerName, bfs)
	defer endSpan(&reterr)

	patcher := patch.NewSerialPatcher(bfs, r.Client)
	defer func() {
		logger.Info("Patching")
		// Ready is derived from the seeded conditions on every exit path. Deleted is
		// abnormal-true and stays out of the summary.
		conditions.SetSummary(bfs, conditions.ExcludeFromSummary(provisioningv1.BlueFieldSoftwareCondDeleted))
		if err := patcher.Patch(ctx, bfs,
			patch.WithFieldOwner(BlueFieldSoftwareControllerName),
			patch.WithStatusObservedGeneration{},
			patch.WithOwnedConditions{Conditions: conditions.TypesAsStrings(provisioningv1.BlueFieldSoftwareOwnedConditions)},
		); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, err})
		}
	}()
	conditions.EnsureConditions(bfs, provisioningv1.BlueFieldSoftwareConditions)
	// Drop the entry an upgrade leaves behind, so it cannot read True beside a True Ready.
	meta.RemoveStatusCondition(&bfs.Status.Conditions, legacyErrorCondition)

	// Add cleanup finalizer if not set and BlueFieldSoftware is not currently deleting.
	// Per-DPUSet protection finalizers (bfs-dpuset-*) are owned by the DPUSet controller.
	if !controllerutil.ContainsFinalizer(bfs, provisioningv1.BlueFieldSoftwareFinalizer) && bfs.DeletionTimestamp.IsZero() {
		controllerutil.AddFinalizer(bfs, provisioningv1.BlueFieldSoftwareFinalizer)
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

	currentState := state.GetBlueFieldSoftwareState(bfs, r.Recorder, replicas)
	if err := currentState.Handle(ctx, r.Client); err != nil {
		logger.Error(err, "BlueFieldSoftware state handle error", "phase", bfs.Status.Phase)
		// Return error immediately to trigger exponential backoff
		return ctrl.Result{}, err
	}

	// Status modified in-place by state handlers
	// Always requeue to monitor state, even in Error phase to avoid getting stuck
	logger.Info(fmt.Sprintf("Requeue in %s", cutil.RequeueInterval), "current phase", bfs.Status.Phase)
	return ctrl.Result{RequeueAfter: cutil.RequeueInterval}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *BlueFieldSoftwareReconciler) SetupWithManager(mgr ctrl.Manager) error {
	controllerBuilder := ctrl.NewControllerManagedBy(mgr).
		For(&provisioningv1.BlueFieldSoftware{})
	if !r.BFBRegistryNodeLocal {
		return controllerBuilder.Complete(r)
	}
	if r.BFBRegistryNamespace == "" {
		return fmt.Errorf("BFB registry namespace is required for the node-local layout")
	}
	return controllerBuilder.
		Watches(
			&corev1.Pod{},
			handler.EnqueueRequestsFromMapFunc(r.registryPodToBlueFieldSoftwareRequests),
			builder.WithPredicates(blueFieldSoftwareRegistryPodPredicate{
				namespace: r.BFBRegistryNamespace,
			})).
		Complete(r)
}

func (r *BlueFieldSoftwareReconciler) registryPodToBlueFieldSoftwareRequests(
	ctx context.Context,
	obj client.Object,
) []reconcile.Request {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}

	keys := map[types.NamespacedName]struct{}{}
	for annotationKey, value := range pod.Annotations {
		if _, ok := bfbregistry.UIDFromAnnotationKey(annotationKey); !ok {
			continue
		}
		annotation, err := bfbregistry.DecodeBlueFieldSoftwareAnnotation(value)
		if err != nil {
			continue
		}
		keys[types.NamespacedName{
			Namespace: annotation.Namespace,
			Name:      annotation.Name,
		}] = struct{}{}
	}

	requests := make([]reconcile.Request, 0, len(keys))
	for key := range keys {
		requests = append(requests, reconcile.Request{NamespacedName: key})
	}
	slices.SortFunc(requests, func(a, b reconcile.Request) int {
		return strings.Compare(a.NamespacedName.String(), b.NamespacedName.String())
	})
	log.FromContext(ctx).V(1).Info("Enqueued BlueFieldSoftware resources from registry Pod",
		"registryPod", client.ObjectKeyFromObject(pod),
		"blueFieldSoftwareResources", len(requests))
	return requests
}

type blueFieldSoftwareRegistryPodPredicate struct {
	namespace string
}

func (p blueFieldSoftwareRegistryPodPredicate) Create(e event.CreateEvent) bool {
	return isBlueFieldSoftwareRegistryPod(e.Object, p.namespace)
}

func (p blueFieldSoftwareRegistryPodPredicate) Delete(e event.DeleteEvent) bool {
	return isBlueFieldSoftwareRegistryPod(e.Object, p.namespace)
}

func (p blueFieldSoftwareRegistryPodPredicate) Update(e event.UpdateEvent) bool {
	return isBlueFieldSoftwareRegistryPod(e.ObjectOld, p.namespace) ||
		isBlueFieldSoftwareRegistryPod(e.ObjectNew, p.namespace)
}

func (p blueFieldSoftwareRegistryPodPredicate) Generic(e event.GenericEvent) bool {
	return isBlueFieldSoftwareRegistryPod(e.Object, p.namespace)
}

func isBlueFieldSoftwareRegistryPod(obj client.Object, namespace string) bool {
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
