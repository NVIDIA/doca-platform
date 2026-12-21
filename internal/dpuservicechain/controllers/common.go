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

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/internal/utils/tracing"
	"github.com/nvidia/doca-platform/pkg/conditions"
	"github.com/nvidia/doca-platform/pkg/dpucluster"

	"go.opentelemetry.io/otel/attribute"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// namespacedNameInCluster is a struct that points to a particular object within a cluster
type namespacedNameInCluster struct {
	Object  types.NamespacedName
	Cluster provisioningv1.DPUCluster
}

func (n *namespacedNameInCluster) String() string {
	return fmt.Sprintf("Cluster: %s/%s\n  Object: %s/%s", n.Cluster.Namespace, n.Cluster.Name, n.Object.Namespace, n.Object.Name)
}

// objectsInDPUClustersReconciler is an interface that enables host cluster reconcilers to reconcile objects in the DPU
// clusters in a standardized way.
type objectsInDPUClustersReconciler interface {
	// calculateDPUServiceObjectStateBasedOnStatus calculates the expected state of the DPUServiceObject after this
	// reconciliation is done. It does so before committing any changes on the underlying DPUClusters. In case the state
	// has changed, the common reconcile functions will exit early by enqueueing the request again in order to ensure
	// that the status is committed first before modifying objects in the underlying clusters.
	// Returns true if the status was mutated and needs to be committed before proceeding.
	calculateDPUServiceObjectStateBasedOnStatus(targetDPUClusterConfigs []*dpucluster.Config, dpuServiceObject dpuservicev1.DPUServiceObject) (bool, error)
	// getObjectsInDPUCluster is the method called by the reconcileObjectDeletionInDPUClusters function which deletes
	// objects in the DPU cluster related to the given parentObject. The implementation should get the created objects
	// in the DPU cluster.
	getObjectsInDPUCluster(ctx context.Context, dpuClusterClient client.Client, parentObject dpuservicev1.DPUServiceObject) ([]unstructured.Unstructured, error)
	// createOrUpdateObjectsInDPUCluster is the method called by the reconcileObjectsInDPUClusters function which applies changes to
	// the DPU clusters based on the given parentObject. The implementation should create and update objects in the DPU
	// cluster.
	createOrUpdateObjectsInDPUCluster(ctx context.Context, dpuClusterClient client.Client, dpuClusterKey types.NamespacedName, parentObject dpuservicev1.DPUServiceObject) error
	// deleteObjectsInDPUCluster is the method called by the reconcileObjectDeletionInDPUClusters function which deletes
	// objects in the DPU cluster related to the given parentObject. The implementation should delete objects in the
	// DPU cluster.
	deleteObjectsInDPUCluster(ctx context.Context, dpuClusterClient client.Client, parentObject dpuservicev1.DPUServiceObject) error
	// getUnreadyObjects is the method called by reconcileReadinessOfObjectsInDPUClusters function which returns whether
	// objects in the DPU cluster are ready. The input to the function is a list of objects that exist in a particular
	// cluster.
	getUnreadyObjects(objects []unstructured.Unstructured) ([]types.NamespacedName, error)
	// registerKindToWatcher is the method which starts watching the objects in the DPU clusters.
	registerKindToWatcher(ctx context.Context, dpuClusterKey types.NamespacedName) error
}

// objectsInDPUClusterObserver can be implemented by an objectsInDPUClustersReconciler that reports more about the
// objects in the DPU clusters than their readiness.
type objectsInDPUClusterObserver interface {
	// observeObjectsInDPUCluster is the method called by the reconcileReadinessOfObjectsInDPUClusters function with
	// the objects that exist in a particular cluster, after getUnreadyObjects.
	observeObjectsInDPUCluster(dpuCluster *provisioningv1.DPUCluster, objects []unstructured.Unstructured) error
	// observeObjectsNotFoundInDPUCluster is the method called by the reconcileReadinessOfObjectsInDPUClusters function
	// with the error of a DPU cluster in which an object does not exist.
	observeObjectsNotFoundInDPUCluster(dpuCluster *provisioningv1.DPUCluster, err error)
}

// longOperationError is an error returned by the functions below that indicates that an event should be requeued. This
// error is returned when we know an operation that was triggered will take time to complete.
type longOperationError struct {
	err error
}

func (e *longOperationError) Error() string {
	return e.err.Error()
}

// staleStatusError is an error returned when the object status must be committed before mutations are applied to the
// underlying DPU clusters. The caller should patch the status and requeue immediately.
type staleStatusError struct{}

func (e *staleStatusError) Error() string {
	return "status is stale, must commit before modifying underlying resources"
}

// watchObjectsInDPUClusters watches objects in the DPU clusters. It is called by the reconciler to start
// watching the objects in the DPU clusters.
func watchObjectsInDPUClusters(ctx context.Context, k8sClient client.Client, r objectsInDPUClustersReconciler) error {
	dpuClusters := &provisioningv1.DPUClusterList{}
	err := k8sClient.List(ctx, dpuClusters)
	if err != nil {
		return fmt.Errorf("error while listing DPU clusters: %w", err)
	}

	var errs []error
	for _, dpuCluster := range dpuClusters.Items {
		// This is a no-op if the watch is already registered
		if err := r.registerKindToWatcher(ctx, client.ObjectKey{Namespace: dpuCluster.Namespace, Name: dpuCluster.Name}); err != nil {
			// if err happens, most likely the connection is unhealthy and we should requeue
			errs = append(errs, err)
		}
	}
	return kerrors.NewAggregate(errs)
}

// reconcileObjectDeletionInDPUClusters handles the delete reconciliation loop for objects in the DPU clusters. It
// ensures that objects are completely removed from the DPU clusters. It returns ShouldRequeue error if the request
// should be requeued.
//
//nolint:unparam
func reconcileObjectDeletionInDPUClusters(ctx context.Context,
	r objectsInDPUClustersReconciler,
	k8sClient client.Client,
	dpuServiceObject dpuservicev1.DPUServiceObject,
) error {

	// Get the list of all DPUClusters as we need to ensure that no leftover resource across any cluster
	dpuClusterConfigs, err := dpucluster.GetConfigs(ctx, k8sClient)
	if err != nil {
		// TODO: Adjust error handling here to do as much work as possible with clusters we managed to rerieve, report
		// error back to the controller logs and update status accordingly
		return err
	}
	var existingObjs int
	for _, dpuClusterConfig := range dpuClusterConfigs {
		objs, err := deleteObjectsInDPUCluster(ctx, dpuClusterConfig, r, dpuServiceObject)
		if err != nil {
			return err
		}
		existingObjs += len(objs)
	}

	if existingObjs > 0 {
		return &longOperationError{err: fmt.Errorf("%d objects still exist across all DPU clusters", existingObjs)}
	}

	return nil
}

// reconcileObjectsInDPUClusters handles the main reconciliation loop for objects in the DPU clusters.
// Returns staleStatusError when calculateDPUServiceObjectStateBasedOnStatus signals that the
// status must be committed before mutations are applied to the underlying clusters.
//
//nolint:unparam
func reconcileObjectsInDPUClusters(ctx context.Context,
	r objectsInDPUClustersReconciler,
	k8sClient client.Client,
	dpuServiceObject dpuservicev1.DPUServiceObject,
) error {

	// Get the list of all DPUClusters
	allDPUClusterConfigs, err := dpucluster.GetConfigs(ctx, k8sClient)
	if err != nil {
		// TODO: Adjust error handling here to do as much work as possible with clusters we managed to rerieve, report
		// error back to the controller logs and update status accordingly
		return err
	}

	// Create a map for all DPUClusters that need to be processed
	unprocessedDPUClusters := make(map[string]*dpucluster.Config, len(allDPUClusterConfigs))
	for i, dpuClusterConfig := range allDPUClusterConfigs {
		unprocessedDPUClusters[client.ObjectKeyFromObject(dpuClusterConfig.Cluster).String()] = allDPUClusterConfigs[i]
	}

	// Get the list of the DPUClusters the resource is targeting
	targetDPUClusterConfigs, err := utils.GetMatchingDPUClusters(allDPUClusterConfigs, dpuServiceObject.GetDPUClusterSelector())
	if err != nil {
		return err
	}

	// Check whether the state of the DPUServiceObject must be committed before proceeding with mutations.
	changed, err := r.calculateDPUServiceObjectStateBasedOnStatus(targetDPUClusterConfigs, dpuServiceObject)
	if err != nil {
		return err
	}
	if changed {
		return &staleStatusError{}
	}

	// Create and update objects in each targeted cluster
	for _, dpuClusterConfig := range targetDPUClusterConfigs {
		if err := applyObjectsInDPUCluster(ctx, r, dpuClusterConfig, dpuServiceObject); err != nil {
			return err
		}

		// Remove the cluster from the map to keep only clusters where resources need to be deleted
		delete(unprocessedDPUClusters, client.ObjectKeyFromObject(dpuClusterConfig.Cluster).String())
	}

	// Delete leftover resources in clusters that are no longer selected
	var existingObjsNN []namespacedNameInCluster
	for _, dpuClusterConfig := range unprocessedDPUClusters {
		objs, err := deleteObjectsInDPUCluster(ctx, dpuClusterConfig, r, dpuServiceObject)
		if err != nil {
			return err
		}
		for _, obj := range objs {
			existingObjsNN = append(existingObjsNN, namespacedNameInCluster{
				Object:  client.ObjectKeyFromObject(&obj),
				Cluster: *dpuClusterConfig.Cluster,
			})
		}
	}

	if len(existingObjsNN) > 0 {
		objMessages := []string{}
		for _, objNN := range existingObjsNN {
			objMessages = append(objMessages, objNN.String())
		}
		message := conditions.ReadyConditionMessage("Stale objects still exist across non matching DPUClusters", objMessages)
		return &longOperationError{err: fmt.Errorf("%s", message)}
	}

	return nil
}

// applyObjectsInDPUCluster ensures the namespace of the object in the given DPUCluster and applies the objects there.
// It is a remote call to the DPU cluster, so it has its own span.
func applyObjectsInDPUCluster(ctx context.Context, r objectsInDPUClustersReconciler, dpuClusterConfig *dpucluster.Config, dpuServiceObject dpuservicev1.DPUServiceObject) (reterr error) {
	ctx, span := tracing.StartSpan(ctx, "dpucluster.apply", attribute.String("dpucluster.name", dpuClusterConfig.Cluster.Name))
	defer func() { tracing.EndSpan(span, reterr) }()
	dpuClusterClient, err := dpuClusterConfig.Client(ctx, dpucluster.ClientOptionInClusterEndpoint{Enabled: true})
	if err != nil {
		return err
	}
	if err := utils.EnsureNamespace(ctx, dpuClusterClient, dpuServiceObject.GetNamespace()); err != nil {
		return err
	}
	return r.createOrUpdateObjectsInDPUCluster(ctx, dpuClusterClient, client.ObjectKeyFromObject(dpuClusterConfig.Cluster), dpuServiceObject)
}

// reconcileReadinessOfObjectsInDPUClusters handles the readiness reconciliation loop for objects in the DPU clusters
//
//nolint:unparam
func reconcileReadinessOfObjectsInDPUClusters(ctx context.Context,
	r objectsInDPUClustersReconciler,
	k8sClient client.Client,
	dpuServiceObject dpuservicev1.DPUServiceObject,
) ([]namespacedNameInCluster, error) {

	// Get the list of clusters this DPUServiceObject targets.
	dpuClusterConfigs, err := dpucluster.GetConfigs(ctx, k8sClient)
	if err != nil {
		// TODO: Adjust error handling here to do as much work as possible with clusters we managed to retrieve, report
		// error back to the controller logs and update status accordingly
		return nil, err
	}

	// Get the list of the DPUClusters the resource is targeting
	targetDPUClusterConfigs, err := utils.GetMatchingDPUClusters(dpuClusterConfigs, dpuServiceObject.GetDPUClusterSelector())
	if err != nil {
		return nil, err
	}

	// A DPU cluster whose objects cannot be read does not keep the other DPU clusters from being read, so that an
	// objectsInDPUClusterObserver observes all the objects that can be read.
	var errs []error
	unreadyObjsNN := []namespacedNameInCluster{}
	for _, dpuClusterConfig := range targetDPUClusterConfigs {
		unreadyObjs, err := getUnreadyObjectsInDPUCluster(ctx, r, dpuClusterConfig, dpuServiceObject)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, unreadyObj := range unreadyObjs {
			unreadyObjsNN = append(unreadyObjsNN, namespacedNameInCluster{Object: unreadyObj, Cluster: *dpuClusterConfig.Cluster})
		}

	}
	if len(errs) > 0 {
		return nil, kerrors.NewAggregate(errs)
	}
	return unreadyObjsNN, nil
}

// getUnreadyObjectsInDPUCluster returns the objects in the given DPUCluster that are not ready. It is a remote call to
// the DPU cluster, so it has its own span.
func getUnreadyObjectsInDPUCluster(ctx context.Context, r objectsInDPUClustersReconciler, dpuClusterConfig *dpucluster.Config, dpuServiceObject dpuservicev1.DPUServiceObject) (_ []types.NamespacedName, reterr error) {
	ctx, span := tracing.StartSpan(ctx, "dpucluster.readiness", attribute.String("dpucluster.name", dpuClusterConfig.Cluster.Name))
	defer func() { tracing.EndSpan(span, reterr) }()
	dpuClusterClient, err := dpuClusterConfig.Client(ctx, dpucluster.ClientOptionInClusterEndpoint{Enabled: true})
	if err != nil {
		return nil, err
	}
	objs, err := r.getObjectsInDPUCluster(ctx, dpuClusterClient, dpuServiceObject)
	if err != nil {
		if observer, ok := r.(objectsInDPUClusterObserver); ok && apierrors.IsNotFound(err) {
			observer.observeObjectsNotFoundInDPUCluster(dpuClusterConfig.Cluster, err)
		}
		return nil, err
	}
	unreadyObjs, err := r.getUnreadyObjects(objs)
	if err != nil {
		return nil, err
	}
	if observer, ok := r.(objectsInDPUClusterObserver); ok {
		if err := observer.observeObjectsInDPUCluster(dpuClusterConfig.Cluster, objs); err != nil {
			return nil, err
		}
	}
	tracing.AddAttributes(ctx, attribute.Int("objects.count", len(objs)), attribute.Int("objects.unready", len(unreadyObjs)))
	return unreadyObjs, nil
}

// updateSummaryWithRepresentorsPresent calls updateSummary and sets the RepresentorsPresent condition from the
// objects that it reads from the DPU clusters. RepresentorsPresent reports a fact and is not part of the Ready
// summary. If the objects cannot be read, RepresentorsPresent is False with the reason Error. A DPU cluster in
// which an object does not exist yet counts as a DPU cluster that does not report whether the representors exist.
func updateSummaryWithRepresentorsPresent(ctx context.Context,
	r objectsInDPUClustersReconciler,
	k8sClient client.Client,
	objReadyCondition conditions.ConditionType,
	dpuServiceObject dpuservicev1.DPUServiceObject,
) error {
	observer := &representorsPresentObserver{objectsInDPUClustersReconciler: r}
	err := updateSummary(ctx, observer, k8sClient, objReadyCondition, dpuServiceObject,
		conditions.ExcludeFromSummary(dpuservicev1.ConditionRepresentorsPresent))

	objAsGetSet, ok := dpuServiceObject.(conditions.GetSet)
	if !ok {
		return err
	}
	observer.setCondition(objAsGetSet, err)
	return err
}

// updateSummary updates the status conditions in the object. The summaryOpts are passed to conditions.SetSummary.
//
//nolint:unparam
func updateSummary(ctx context.Context,
	r objectsInDPUClustersReconciler,
	k8sClient client.Client,
	objReadyCondition conditions.ConditionType,
	dpuServiceObject dpuservicev1.DPUServiceObject,
	summaryOpts ...conditions.SetSummaryOption,
) error {

	objAsGetSet, ok := dpuServiceObject.(conditions.GetSet)
	if !ok {
		return fmt.Errorf("error while converting object to conditions.GetSet")
	}

	defer conditions.SetSummary(objAsGetSet, summaryOpts...)
	unreadyObjs, err := reconcileReadinessOfObjectsInDPUClusters(ctx, r, k8sClient, dpuServiceObject)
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
	} else {
		conditions.AddTrue(
			objAsGetSet,
			objReadyCondition,
		)
	}

	return nil
}

// representorsPresentObserver wraps an objectsInDPUClustersReconciler for a single reconcile. While updateSummary
// reads the objects from the DPU clusters, it collects their RepresentorsPresent conditions.
type representorsPresentObserver struct {
	objectsInDPUClustersReconciler
	representors utils.RepresentorsPresentSummary
	// objectsNotFound are the errors of the DPU clusters in which an object does not exist.
	objectsNotFound []error
}

var _ objectsInDPUClusterObserver = &representorsPresentObserver{}

// observeObjectsInDPUCluster records the RepresentorsPresent condition of the objects of a DPU cluster, under the
// name of the DPU cluster and of the object. An object does not have the condition while its
// servicechainset-controller runs an older version.
func (o *representorsPresentObserver) observeObjectsInDPUCluster(dpuCluster *provisioningv1.DPUCluster, objects []unstructured.Unstructured) error {
	for _, obj := range objects {
		name := fmt.Sprintf("Cluster: %s\n  %s: %s", client.ObjectKeyFromObject(dpuCluster), obj.GetKind(), client.ObjectKeyFromObject(&obj))
		condition, err := utils.RepresentorsPresentConditionFromUnstructured(obj)
		if err != nil {
			return err
		}
		o.representors.Add(name, condition)
	}
	return nil
}

// observeObjectsNotFoundInDPUCluster records a DPU cluster in which an object does not exist as a source that does
// not report whether the representors exist.
func (o *representorsPresentObserver) observeObjectsNotFoundInDPUCluster(dpuCluster *provisioningv1.DPUCluster, err error) {
	o.objectsNotFound = append(o.objectsNotFound, err)
	o.representors.Add(fmt.Sprintf("Cluster: %s", client.ObjectKeyFromObject(dpuCluster)), nil)
}

// setCondition sets the RepresentorsPresent condition of obj from the observed objects. The err is the error of
// reading the objects from the DPU clusters. An object is not created yet in a DPU cluster on the first reconcile.
// That is not a failed read, so only the other errors make the condition False with the reason Error.
func (o *representorsPresentObserver) setCondition(obj conditions.GetSet, err error) {
	readErr := kerrors.FilterOut(err, o.isObjectsNotFound)
	o.representors.SetCondition(obj, utils.RepresentorsScopeDPUClusters, readErr)
}

// isObjectsNotFound returns true if err is the error of a DPU cluster in which an object does not exist.
func (o *representorsPresentObserver) isObjectsNotFound(err error) bool {
	for _, notFoundErr := range o.objectsNotFound {
		if errors.Is(err, notFoundErr) {
			return true
		}
	}
	return false
}

// deleteObjectsInDPUCluster deletes objects in the given DPUCluster and returns the amount of objects that still exist
// in that cluster but should not exist.
func deleteObjectsInDPUCluster(ctx context.Context, dpuClusterConfig *dpucluster.Config, r objectsInDPUClustersReconciler, dpuServiceObject dpuservicev1.DPUServiceObject) (_ []unstructured.Unstructured, reterr error) {
	ctx, span := tracing.StartSpan(ctx, "dpucluster.delete", attribute.String("dpucluster.name", dpuClusterConfig.Cluster.Name))
	defer func() { tracing.EndSpan(span, reterr) }()
	dpuClusterClient, err := dpuClusterConfig.Client(ctx, dpucluster.ClientOptionInClusterEndpoint{Enabled: true})
	if err != nil {
		return nil, err
	}
	if err := r.deleteObjectsInDPUCluster(ctx, dpuClusterClient, dpuServiceObject); err != nil && !isObjectUnavailable(err) {
		return nil, err
	}
	objs, err := r.getObjectsInDPUCluster(ctx, dpuClusterClient, dpuServiceObject)
	if err != nil && !isObjectUnavailable(err) {
		return nil, err
	}
	return objs, nil
}

// isObjectUnavailable returns true when an object type cannot be addressed in the API server.
// NoMatch means the API server does not serve this GVK (for example CRD not installed), so
// there cannot be objects of this type to delete.
func isObjectUnavailable(err error) bool {
	return apierrors.IsNotFound(err) || meta.IsNoMatchError(err)
}
