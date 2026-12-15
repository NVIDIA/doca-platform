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
	"maps"
	"slices"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/pkg/conditions"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

// nodeAgentFinalizers are the finalizers that the per-node sfc-controller sets on the objects of its node.
var nodeAgentFinalizers = []string{
	dpuservicev1.SvcDpuGroupName + "/ServiceChain-finalizer",
	dpuservicev1.SvcDpuGroupName + "/ServiceInterface-finalizer",
}

type serviceSetReconciler interface {
	// getObjectsInDPUCluster is the method called by the reconcileReadinessOfObjectsInDPUCluster function which deletes
	// objects in the DPU cluster related to the given parentObject. The implementation should get the created objects
	// in the DPU cluster.
	getObjectsInDPUCluster(ctx context.Context, k8sClient client.Client, dpuObject client.Object) ([]unstructured.Unstructured, error)
	// getChildMap creates a map of ServiceChains for every node inside the cluster called by reconcileSet
	// and reconcileDelete.
	getChildMap(context.Context, client.Object) (map[string]client.Object, error)
	// createOrUpdateChild is the method called by the reconcileSet function which applies changes to
	// the DPU clusters based on the given parentObject. The implementation should create and update objects in the DPU
	// cluster.
	createOrUpdateChild(context.Context, client.Object, string) error
	// getUnreadyObjects is the method called by reconcileReadinessOfObjectsInDPUCluster function which returns whether
	// objects in the DPU cluster are ready. The input to the function is a list of objects that exist in a particular
	// cluster.
	getUnreadyObjects(objects []unstructured.Unstructured) ([]types.NamespacedName, error)
	// setReadyStatus sets the status for ready objects called by reconcileReadinessOfObjectsInDPUCluster function
	// which mutates that status ob the serviceSet.
	setReadyStatus(serviceSet client.Object, numberApplied, numberReady int32)
}

//nolint:unparam
func reconcileSet(
	ctx context.Context,
	set client.Object,
	k8sClient client.Client,
	selector *metav1.LabelSelector,
	reconciler serviceSetReconciler,
) (ctrl.Result, error) {
	log := ctrllog.FromContext(ctx)

	// Get node list by nodeSelector
	nodeList, err := getNodeList(ctx, k8sClient, selector)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get Node list: %w", err)
	}

	// Get Childs map (node->child) which are owned by Set
	childMap, err := reconciler.getChildMap(ctx, set)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get Child list: %w", err)
	}

	// create or update Child for the node
	for _, node := range nodeList.Items {
		if err = reconciler.createOrUpdateChild(ctx, set, node.Name); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to create or update Child: %w", err)
		}
		delete(childMap, node.Name)
	}

	// delete Child if node does not exist
	for nodeName, child := range childMap {
		if err := deleteChild(ctx, k8sClient, child, nodeName); err != nil {
			return ctrl.Result{}, err
		}
		log.Info("Child is deleted", "nodename", nodeName, "child", child)
	}

	return ctrl.Result{}, nil
}

func deleteSet(ctx context.Context, set client.Object, k8sClient client.Client,
	reconciler serviceSetReconciler) error {
	log := ctrllog.FromContext(ctx)

	// Get Childs map (node->child) which are owned by Set
	childMap, err := reconciler.getChildMap(ctx, set)
	if err != nil {
		return fmt.Errorf("failed to get Child list: %w", err)
	}

	// delete Child if node does not exist
	for nodeName, child := range childMap {
		if err := deleteChild(ctx, k8sClient, child, nodeName); err != nil {
			return err
		}
		log.Info("Child is deleted", "nodename", nodeName, "child", child)
	}

	return nil
}

// deleteChild deletes a child of a set. If its node is gone, the sfc-controller that would remove the child's
// finalizers is gone too, so they are released after triggering the deletion, to avoid being stuck in AwaitingDeletion.
func deleteChild(ctx context.Context, k8sClient client.Client, child client.Object, nodeName string) error {
	if child.GetDeletionTimestamp().IsZero() {
		if err := client.IgnoreNotFound(k8sClient.Delete(ctx, child)); err != nil {
			return fmt.Errorf("failed to delete child : %w", err)
		}
	}
	gone, err := isNodeGone(ctx, k8sClient, nodeName)
	if err != nil || !gone {
		return err
	}
	// Re-read the child: the deletion changed it, which would fail the optimistic lock on a stale copy.
	latest := child.DeepCopyObject().(client.Object)
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(child), latest); err != nil {
		return client.IgnoreNotFound(err)
	}
	return releaseFinalizers(ctx, k8sClient, latest, nodeAgentFinalizers...)
}

// isNodeGone returns true if the Node doesn't exist in the DPU cluster.
func isNodeGone(ctx context.Context, k8sClient client.Client, nodeName string) (bool, error) {
	err := k8sClient.Get(ctx, types.NamespacedName{Name: nodeName}, &corev1.Node{})
	switch {
	case err == nil:
		return false, nil
	case apierrors.IsNotFound(err):
		return true, nil
	default:
		return false, fmt.Errorf("failed to get Node %s: %w", nodeName, err)
	}
}

// releaseFinalizers removes the given finalizers from the object. The patch fails with a conflict if the object
// changed since it was read, so a finalizer added in the meantime is not dropped.
func releaseFinalizers(ctx context.Context, k8sClient client.Client, obj client.Object, finalizers ...string) error {
	original := obj.DeepCopyObject().(client.Object)
	changed := false
	for _, finalizer := range finalizers {
		changed = controllerutil.RemoveFinalizer(obj, finalizer) || changed
	}
	if !changed {
		return nil
	}
	if err := k8sClient.Patch(ctx, obj, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to release finalizers of %T %s: %w", obj, client.ObjectKeyFromObject(obj), err)
	}
	return nil
}

func getNodeList(ctx context.Context, k8sClient client.Client, selector *metav1.LabelSelector) (*corev1.NodeList, error) {
	nodeList := &corev1.NodeList{}
	nodeSelector, err := utils.LabelSelectorAsSelector(selector)
	if err != nil {
		return nil, err
	}
	listOptions := client.ListOptions{
		LabelSelector: nodeSelector,
	}

	if err := k8sClient.List(ctx, nodeList, &listOptions); err != nil {
		return nil, err
	}

	return nodeList, nil
}

func nodeInList(nodeList *corev1.NodeList, nodeName string) bool {
	for _, node := range nodeList.Items {
		if node.Name == nodeName {
			return true
		}
	}
	return false
}

// reconcileDelete reconciles the deletion of a set.
//
//nolint:unparam
func reconcileDelete(ctx context.Context, set client.Object, k8sClient client.Client,
	reconciler serviceSetReconciler, finalizerStr string) (int, error) {

	if err := deleteSet(ctx, set, k8sClient, reconciler); err != nil {
		return 0, err
	}

	children, err := reconciler.getChildMap(ctx, set)
	if err != nil {
		return 0, err
	}
	if len(children) > 0 {
		return len(children), nil
	}

	controllerutil.RemoveFinalizer(set, finalizerStr)

	return 0, nil
}

// reconcileReadinessOfObjectsInDPUCluster handles the readiness reconciliation loop for objects in a specific DPU cluster.
func reconcileReadinessOfObjectsInDPUCluster(
	ctx context.Context,
	r serviceSetReconciler,
	k8sClient client.Client,
	serviceSet client.Object,
) ([]types.NamespacedName, error) {
	objs, err := r.getObjectsInDPUCluster(ctx, k8sClient, serviceSet)
	if err != nil {
		return nil, err
	}
	unreadyObjs, err := r.getUnreadyObjects(objs)
	if err != nil {
		return nil, err
	}

	unreadyObjsNN := []types.NamespacedName{}
	for _, unreadyObj := range unreadyObjs {
		unreadyObjsNN = append(unreadyObjsNN, types.NamespacedName{
			Namespace: unreadyObj.Namespace,
			Name:      unreadyObj.Name,
		})
	}

	// Set the status of applied and ready objects.
	numberApplied := int32(len(objs))
	numberReady := numberApplied - int32(len(unreadyObjsNN))
	r.setReadyStatus(serviceSet, numberApplied, numberReady)

	return unreadyObjsNN, nil
}

// updateSummary updates the status conditions in the object. The summaryOpts are passed to conditions.SetSummary.
func updateSummary(
	ctx context.Context,
	r serviceSetReconciler,
	k8sClient client.Client,
	objReadyCondition conditions.ConditionType,
	serviceSet client.Object,
	summaryOpts ...conditions.SetSummaryOption,
) error {
	objAsGetSet, ok := serviceSet.(conditions.GetSet)
	if !ok {
		return fmt.Errorf("error while converting object to conditions.GetSet")
	}

	defer conditions.SetSummary(objAsGetSet, summaryOpts...)
	unreadyObjs, err := reconcileReadinessOfObjectsInDPUCluster(ctx, r, k8sClient, serviceSet)
	if err != nil {
		conditions.AddFalse(
			objAsGetSet,
			objReadyCondition,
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
			objAsGetSet,
			objReadyCondition,
			conditions.ReasonPending,
			conditions.ConditionMessage(message),
		)
		return nil
	} else {
		// If all objects are ready, we set the condition to true.
		// This is done after the unready check to ensure that we only set it to true
		// when there are no unready objects.
		conditions.AddTrue(
			objAsGetSet,
			objReadyCondition,
		)
	}
	return nil
}

// mergeMaps merges multiple maps into a single map.
// keys (and values) in the later maps will override keys in the earlier maps.
// nil or empty maps are ignored.
func mergeMaps(ms ...map[string]string) map[string]string {
	result := make(map[string]string)
	for _, m := range ms {
		maps.Copy(result, m)
	}
	return result
}

// childMetadataUpToDate reports whether cached carries the labels, annotations and owner references
// of desired. Callers build desired's labels and annotations by merging over cached's, so map
// equality means every key we set is present with our value.
func childMetadataUpToDate(cached, desired metav1.Object) bool {
	if !maps.Equal(cached.GetLabels(), desired.GetLabels()) ||
		!maps.Equal(cached.GetAnnotations(), desired.GetAnnotations()) {
		return false
	}
	for _, ref := range desired.GetOwnerReferences() {
		if !hasOwnerReference(cached.GetOwnerReferences(), ref) {
			return false
		}
	}
	return true
}

func hasOwnerReference(refs []metav1.OwnerReference, want metav1.OwnerReference) bool {
	return slices.ContainsFunc(refs, func(ref metav1.OwnerReference) bool {
		return equality.Semantic.DeepEqual(ref, want)
	})
}
