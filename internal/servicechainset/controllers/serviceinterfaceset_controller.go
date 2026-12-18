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
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	vpcv1 "github.com/nvidia/doca-platform/api/vpc/v1alpha1"
	"github.com/nvidia/doca-platform/internal/digest"
	"github.com/nvidia/doca-platform/internal/features"
	"github.com/nvidia/doca-platform/internal/servicechainset/predicates"
	"github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/internal/utils/tracing"
	"github.com/nvidia/doca-platform/pkg/conditions"

	"github.com/fluxcd/pkg/runtime/patch"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	ServiceInterfaceSetNameLabel      = dpuservicev1.SvcDpuGroupName + "/serviceinterfaceset-name"
	ServiceInterfaceSetNamespaceLabel = dpuservicev1.SvcDpuGroupName + "/serviceinterfaceset-namespace"
	ServiceInterfaceServiceIDLabel    = dpuservicev1.SvcDpuGroupName + "/service-id"
	ServiceInterfaceSetControllerName = "service-interface-set-controller"
	nodeFieldKey                      = "spec.node"

	// representorsNotCheckedMessage is the message of the RepresentorsPresent condition of a VPC set. Its
	// interfaces are connected by the VPC provisioner, which does not report whether their representors exist.
	representorsNotCheckedMessage = "The representor of an interface with a virtualNetwork is not checked."

	// nsiNodeLabel is stamped on every NodeServiceInterfaces object to record the node
	// it belongs to, enabling label-based lookup independent of the object name.
	nsiNodeLabel = dpuservicev1.SvcDpuGroupName + "/node"
	// nsiTypeLabel is stamped on every NodeServiceInterfaces object to record its NSI type shard.
	nsiTypeLabel = dpuservicev1.SvcDpuGroupName + "/nsi-type"

	// interfaceModeAnnotation records whether a ServiceInterfaceSet uses the legacy
	// ServiceInterface path or NodeServiceInterfaces. SFC sets are forced to nsi
	// (including flipping a prior legacy stamp on upgrade). VPC sets keep sticky mode.
	interfaceModeAnnotation = dpuservicev1.SvcDpuGroupName + "/interface-mode"
	interfaceModeLegacy     = "legacy"
	interfaceModeNSI        = "nsi"
)

var _ serviceSetReconciler = &ServiceInterfaceSetReconciler{}

// nsiEntryBatchPeriod delays a set reconcile after a change of its NSI entries, if the set was queued within the
// period. A set has an entry on every node and reads all of them per reconcile, so the changes of many nodes are
// reported together.
var nsiEntryBatchPeriod = 5 * time.Second

// ServiceInterfaceSetReconciler reconciles a ServiceInterfaceSet object. In NSI mode the NodeServiceInterfaces
// controller writes its entries, the reconciler reports their status and holds the finalizer until they are gone.
type ServiceInterfaceSetReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// MaxConcurrentReconciles is how many sets are reconciled at once. A reconcile writes only its own set.
	MaxConcurrentReconciles int
}

// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=serviceinterfacesets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=serviceinterfacesets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=serviceinterfacesets/finalizers,verbs=update
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=serviceinterfaces,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=serviceinterfaces/finalizers,verbs=update
// +kubebuilder:rbac:groups=svc.dpu.nvidia.com,resources=nodeserviceinterfaces,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
//nolint:dupl
func (r *ServiceInterfaceSetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	log := ctrllog.FromContext(ctx)
	log.Info("Reconciling")
	serviceInterfaceSet := &dpuservicev1.ServiceInterfaceSet{}
	if err := r.Client.Get(ctx, req.NamespacedName, serviceInterfaceSet); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	ctx, endSpan := tracing.ReconcileSpan(ctx, ServiceInterfaceSetControllerName, serviceInterfaceSet)
	defer endSpan(&reterr)

	patcher := patch.NewSerialPatcher(serviceInterfaceSet, r.Client)

	// Defer a patch call to always patch the object when Reconcile exits.
	defer func() {
		log.Info("Patching")

		mode := serviceInterfaceSet.GetAnnotations()[interfaceModeAnnotation]
		var summaryErr error
		if mode == interfaceModeNSI {
			summaryErr = r.updateSummaryNSI(ctx, serviceInterfaceSet)
		} else {
			summaryErr = updateSummary(ctx, r, r.Client, dpuservicev1.ConditionServiceInterfacesReady, serviceInterfaceSet,
				conditions.ExcludeFromSummary(dpuservicev1.ConditionRepresentorsPresent))
			// Only a VPC set stays in legacy mode, see ensureInterfaceMode. Its representors are not checked,
			// see updateSummaryNSI. Any other set gets here only before its mode is set.
			if serviceInterfaceSet.Spec.Template.Spec.GetVirtualNetworkName() != "" {
				conditions.AddUnknown(serviceInterfaceSet, dpuservicev1.ConditionRepresentorsPresent, conditions.ReasonPending, representorsNotCheckedMessage)
			}
		}
		if summaryErr != nil {
			reterr = kerrors.NewAggregate([]error{reterr, summaryErr})
		}

		if err := patcher.Patch(ctx, serviceInterfaceSet,
			patch.WithFieldOwner(ServiceInterfaceSetControllerName),
			patch.WithStatusObservedGeneration{},
			patch.WithOwnedConditions{Conditions: conditions.TypesAsStrings(dpuservicev1.ServiceInterfaceSetConditions)},
		); err != nil {
			reterr = kerrors.NewAggregate([]error{reterr, err})
		}
	}()

	conditions.EnsureConditions(serviceInterfaceSet, dpuservicev1.ServiceInterfaceSetConditions)

	if !serviceInterfaceSet.ObjectMeta.DeletionTimestamp.IsZero() {
		mode := serviceInterfaceSet.Annotations[interfaceModeAnnotation]
		if mode == interfaceModeNSI {
			numChildren, err := r.reconcileDeleteNSI(ctx, serviceInterfaceSet)
			if err != nil {
				return ctrl.Result{}, err
			}
			if numChildren > 0 {
				conditions.AddFalse(
					serviceInterfaceSet,
					dpuservicev1.ConditionServiceInterfacesReconciled,
					conditions.ReasonAwaitingDeletion,
					conditions.ConditionMessage(fmt.Sprintf("%d NSI entries still awaiting resource release", numChildren)),
				)
				return ctrl.Result{RequeueAfter: defaultRequeueAfter}, nil
			}
			return ctrl.Result{}, nil
		}
		// Legacy path
		numChildren, err := reconcileDelete(ctx, serviceInterfaceSet, r.Client, r, dpuservicev1.ServiceInterfaceSetFinalizer)
		if err != nil {
			return ctrl.Result{}, err
		}
		if numChildren > 0 {
			conditions.AddFalse(
				serviceInterfaceSet,
				dpuservicev1.ConditionServiceInterfacesReconciled,
				conditions.ReasonAwaitingDeletion,
				conditions.ConditionMessage(fmt.Sprintf("%d child `ServiceInterface`s still exist in DPU cluster", numChildren)),
			)
			log.Info("child `ServiceInterface`s still exist, requeueing", "children", numChildren)
			return ctrl.Result{RequeueAfter: defaultRequeueAfter}, nil
		}
		return ctrl.Result{}, nil
	}

	// Add finalizer if not set.
	if !controllerutil.ContainsFinalizer(serviceInterfaceSet, dpuservicev1.ServiceInterfaceSetFinalizer) {
		log.Info("Adding finalizer")
		controllerutil.AddFinalizer(serviceInterfaceSet, dpuservicev1.ServiceInterfaceSetFinalizer)
		return ctrl.Result{}, nil
	}

	return r.reconcile(ctx, serviceInterfaceSet)
}

func (r *ServiceInterfaceSetReconciler) reconcile(ctx context.Context, serviceInterfaceSet *dpuservicev1.ServiceInterfaceSet) (ctrl.Result, error) {
	mode, err := r.ensureInterfaceMode(ctx, serviceInterfaceSet)
	if err != nil {
		conditions.AddFalse(
			serviceInterfaceSet,
			dpuservicev1.ConditionServiceInterfacesReconciled,
			conditions.ReasonError,
			conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
		)
		return ctrl.Result{}, err
	}

	var res ctrl.Result
	if mode == interfaceModeNSI {
		nodeList, err := getNodeList(ctx, r.Client, serviceInterfaceSet.Spec.NodeSelector)
		if err != nil {
			conditions.AddFalse(
				serviceInterfaceSet,
				dpuservicev1.ConditionServiceInterfacesReconciled,
				conditions.ReasonError,
				conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
			)
			return ctrl.Result{}, fmt.Errorf("get node list: %w", err)
		}

		missing, err := r.nodesWithoutNSIEntry(ctx, serviceInterfaceSet, nodeList)
		if err != nil {
			conditions.AddFalse(
				serviceInterfaceSet,
				dpuservicev1.ConditionServiceInterfacesReconciled,
				conditions.ReasonError,
				conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
			)
			return ctrl.Result{}, err
		}
		if len(missing) > 0 {
			// The NodeServiceInterfaces controller writes the entries, the set is reconciled once all are there.
			conditions.AddFalse(
				serviceInterfaceSet,
				dpuservicev1.ConditionServiceInterfacesReconciled,
				conditions.ReasonPending,
				conditions.ConditionMessage(conditions.ReadyConditionMessage("NSI entries not written yet for nodes", missing)),
			)
			return ctrl.Result{RequeueAfter: defaultRequeueAfter}, nil
		}

		legacyServiceInterfaceMap, err := r.legacyChildMap(ctx, serviceInterfaceSet)
		if err != nil {
			conditions.AddFalse(
				serviceInterfaceSet,
				dpuservicev1.ConditionServiceInterfacesReconciled,
				conditions.ReasonError,
				conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
			)
			return ctrl.Result{}, err
		}
		if len(legacyServiceInterfaceMap) > 0 {
			unready, err := r.deleteLegacyChildrenWithReadyEntries(ctx, serviceInterfaceSet, legacyServiceInterfaceMap, nodeList)
			if err != nil {
				conditions.AddFalse(
					serviceInterfaceSet,
					dpuservicev1.ConditionServiceInterfacesReconciled,
					conditions.ReasonError,
					conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
				)
				return ctrl.Result{}, err
			}
			if len(unready) > 0 {
				conditions.AddFalse(
					serviceInterfaceSet,
					dpuservicev1.ConditionServiceInterfacesReconciled,
					conditions.ReasonPending,
					conditions.ConditionMessage(conditions.ReadyConditionMessage("NSI entries not ready before deleting legacy ServiceInterfaces", unready)),
				)
				return ctrl.Result{RequeueAfter: defaultRequeueAfter}, nil
			}
		}
	} else {
		res, err = reconcileSet(ctx, serviceInterfaceSet, r.Client, serviceInterfaceSet.Spec.NodeSelector, r)
		if err != nil {
			conditions.AddFalse(
				serviceInterfaceSet,
				dpuservicev1.ConditionServiceInterfacesReconciled,
				conditions.ReasonError,
				conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())),
			)
			return ctrl.Result{}, err
		}
	}
	conditions.AddTrue(serviceInterfaceSet, dpuservicev1.ConditionServiceInterfacesReconciled)
	return res, nil
}

func (r *ServiceInterfaceSetReconciler) ensureInterfaceMode(ctx context.Context, set *dpuservicev1.ServiceInterfaceSet) (string, error) {
	if set.Spec.Template.Spec.GetVirtualNetworkName() != "" {
		return r.ensureVPCInterfaceMode(ctx, set)
	}

	// SFC: always NSI (overwrite legacy stamp from pre-upgrade sticky mode).
	if set.GetAnnotations() == nil {
		set.SetAnnotations(map[string]string{})
	}
	set.Annotations[interfaceModeAnnotation] = interfaceModeNSI
	return interfaceModeNSI, nil
}

// ensureVPCInterfaceMode returns the sticky interface mode for a VPC set.
// Once stamped, the annotation is kept; otherwise the mode is chosen from existing
// legacy children and the NSIPathForVPC feature gate.
func (r *ServiceInterfaceSetReconciler) ensureVPCInterfaceMode(ctx context.Context, set *dpuservicev1.ServiceInterfaceSet) (string, error) {
	if mode, ok := set.GetAnnotations()[interfaceModeAnnotation]; ok {
		return mode, nil
	}
	existing, err := r.legacyChildMap(ctx, set)
	if err != nil {
		return "", fmt.Errorf("checking for existing ServiceInterface children: %w", err)
	}
	mode := interfaceModeNSI
	if len(existing) > 0 || !features.Gates.Enabled(features.NSIPathForVPC) {
		mode = interfaceModeLegacy
	}
	if set.GetAnnotations() == nil {
		set.SetAnnotations(map[string]string{})
	}
	set.Annotations[interfaceModeAnnotation] = mode
	return mode, nil
}

func (r *ServiceInterfaceSetReconciler) getChildMap(ctx context.Context, set client.Object) (map[string]client.Object, error) {
	return r.legacyChildMap(ctx, set.(*dpuservicev1.ServiceInterfaceSet))
}

func (r *ServiceInterfaceSetReconciler) legacyChildMap(ctx context.Context, set *dpuservicev1.ServiceInterfaceSet) (map[string]client.Object, error) {
	serviceInterfaceMap := make(map[string]client.Object)
	serviceInterfaceList := &dpuservicev1.ServiceInterfaceList{}
	if err := r.List(ctx, serviceInterfaceList,
		client.MatchingLabels{
			ServiceInterfaceSetNameLabel:      set.GetName(),
			ServiceInterfaceSetNamespaceLabel: set.GetNamespace(),
		},
		client.InNamespace(set.GetNamespace()),
	); err != nil {
		return serviceInterfaceMap, err
	}
	for _, serviceInterface := range serviceInterfaceList.Items {
		if serviceInterface.Spec.Node == nil {
			return nil, fmt.Errorf("serviceInterface %s/%s has no node", serviceInterface.Namespace, serviceInterface.Name)
		}
		serviceInterfaceMap[*serviceInterface.Spec.Node] = &serviceInterface
	}
	return serviceInterfaceMap, nil
}

// deleteLegacyChildrenWithReadyEntries migrates SFC sets onto NSI node by node: the legacy
// ServiceInterface child of a node is deleted as soon as that node's owned NSI entry is Ready
// for the current entry spec (ObservedSpecHash match), so a node lagging behind does not hold
// back the nodes that are already served by NSI.
// A child whose node has no owned entry and is not selected is treated as an orphan and
// deleted immediately, rather than waiting for a Ready entry that will never appear.
// It returns the descriptors of the entries still awaited, keyed as <nsi>/<node>/<entry>, with the NSI type
// in place of the NSI while no slice holds the entry yet.
func (r *ServiceInterfaceSetReconciler) deleteLegacyChildrenWithReadyEntries(ctx context.Context, set *dpuservicev1.ServiceInterfaceSet, children map[string]client.Object, nodeList *corev1.NodeList) ([]string, error) {
	owned, err := listNSIEntriesForServiceInterfaceSet(ctx, r.Client, set)
	if err != nil {
		return nil, fmt.Errorf("list owned NSI entries: %w", err)
	}
	byNode := make(map[string]ownedNSIEntry, len(owned))
	for _, o := range owned {
		byNode[o.NSI.Spec.Node] = o
	}

	nsiType := nsiTypeForSet(set)
	entryName := interfaceEntryName(set.Namespace, set.Name)
	var unready []string
	var errs []error
	for nodeName, child := range children {
		owned, ok := byNode[nodeName]
		if !ok {
			if nodeInList(nodeList, nodeName) {
				// Entry not visible yet; wait rather than deleting the SI before NSI is programmed.
				unready = append(unready, fmt.Sprintf("%s/%s/%s", nsiType, nodeName, entryName))
				continue
			}
			if err := deleteChild(ctx, r.Client, child, nodeName); err != nil {
				errs = append(errs, fmt.Errorf("delete orphaned legacy ServiceInterface for node %s: %w", nodeName, err))
			}
			continue
		}
		entry := owned.Entry
		if entry.Terminating || !owned.NSI.IsEntryReady(&entry) {
			unready = append(unready, fmt.Sprintf("%s/%s/%s", owned.NSI.Name, nodeName, owned.Entry.Name))
			continue
		}
		if err := deleteChild(ctx, r.Client, child, nodeName); err != nil {
			errs = append(errs, fmt.Errorf("delete legacy ServiceInterface for node %s: %w", nodeName, err))
		}
	}
	if len(errs) > 0 {
		return nil, kerrors.NewAggregate(errs)
	}

	// Children are iterated in map order, so sort to keep the condition message stable.
	slices.Sort(unready)
	return unready, nil
}

func getServiceInterfaceForNode(ctx context.Context, cl client.Client, set *dpuservicev1.ServiceInterfaceSet, nodeName string) (*dpuservicev1.ServiceInterface, error) { //nolint:dupl
	serviceInterfaceList := &dpuservicev1.ServiceInterfaceList{}
	if err := cl.List(ctx, serviceInterfaceList,
		client.MatchingLabels(map[string]string{
			ServiceInterfaceSetNameLabel:      set.GetName(),
			ServiceInterfaceSetNamespaceLabel: set.GetNamespace(),
		}),
		client.MatchingFields{nodeFieldKey: nodeName},
	); err != nil {
		return nil, err
	}
	switch len(serviceInterfaceList.Items) {
	case 0:
		return nil, nil
	case 1:
		return &serviceInterfaceList.Items[0], nil
	default:
		return nil, fmt.Errorf("more than one ServiceInterface found for ServiceInterfaceSet %s and node: %s", set.GetName(), nodeName)
	}
}

func serviceInterfaceUpToDate(cached, desired *dpuservicev1.ServiceInterface) bool {
	return childMetadataUpToDate(cached, desired) && equality.Semantic.DeepEqual(cached.Spec, desired.Spec)
}

func (r *ServiceInterfaceSetReconciler) createOrUpdateChild(ctx context.Context, set client.Object, nodeName string) error {
	log := ctrllog.FromContext(ctx)

	serviceInterfaceSet := set.(*dpuservicev1.ServiceInterfaceSet)
	defaultLabels := map[string]string{
		ServiceInterfaceSetNameLabel:      serviceInterfaceSet.Name,
		ServiceInterfaceSetNamespaceLabel: serviceInterfaceSet.Namespace,
	}
	if serviceInterfaceSet.Spec.Template.Spec.Service != nil {
		defaultLabels[ServiceInterfaceServiceIDLabel] = serviceInterfaceSet.Spec.Template.Spec.Service.ServiceID
	}

	si, err := getServiceInterfaceForNode(ctx, r.Client, serviceInterfaceSet, nodeName)
	if err != nil {
		return err
	}

	siName := digest.GenerateName(serviceInterfaceSet.Name, nodeName)
	siLabels := map[string]string{}
	siAnnotations := map[string]string{}
	if si != nil {
		siName = si.Name
		siLabels = si.Labels
		siAnnotations = si.Annotations
	}
	// merge labels and annotation from ServiceInterface if exists
	finalLabels := mergeMaps(siLabels, defaultLabels, serviceInterfaceSet.Spec.Template.ObjectMeta.Labels)
	finalAnnotations := mergeMaps(siAnnotations, serviceInterfaceSet.Spec.Template.ObjectMeta.Annotations)

	owner := metav1.NewControllerRef(serviceInterfaceSet, dpuservicev1.GroupVersion.WithKind("ServiceInterfaceSet"))

	serviceInterface := &dpuservicev1.ServiceInterface{
		ObjectMeta: metav1.ObjectMeta{
			Name:            siName,
			Namespace:       serviceInterfaceSet.Namespace,
			Labels:          finalLabels,
			Annotations:     finalAnnotations,
			OwnerReferences: []metav1.OwnerReference{*owner},
		},
		Spec: dpuservicev1.ServiceInterfaceSpec{
			Node:          ptr.To(nodeName),
			InterfaceType: serviceInterfaceSet.Spec.Template.Spec.InterfaceType,
		},
	}

	if serviceInterfaceSet.Spec.Template.Spec.Physical != nil {
		serviceInterface.Spec.Physical = serviceInterfaceSet.Spec.Template.Spec.Physical.DeepCopy()
	}
	if serviceInterfaceSet.Spec.Template.Spec.Vlan != nil {
		serviceInterface.Spec.Vlan = serviceInterfaceSet.Spec.Template.Spec.Vlan.DeepCopy()
		serviceInterface.Spec.Vlan.ParentInterfaceRef = serviceInterface.Spec.Vlan.ParentInterfaceRef + "-" + nodeName
	}
	if serviceInterfaceSet.Spec.Template.Spec.VF != nil {
		serviceInterface.Spec.VF = serviceInterfaceSet.Spec.Template.Spec.VF.DeepCopy()
		if serviceInterfaceSet.Spec.Template.Spec.VF.ParentInterfaceRef != nil {
			serviceInterface.Spec.VF.ParentInterfaceRef = ptr.To(*serviceInterfaceSet.Spec.Template.Spec.VF.ParentInterfaceRef + "-" + nodeName)
		}
	}
	if serviceInterfaceSet.Spec.Template.Spec.PF != nil {
		serviceInterface.Spec.PF = serviceInterfaceSet.Spec.Template.Spec.PF.DeepCopy()
	}
	if serviceInterfaceSet.Spec.Template.Spec.Service != nil {
		serviceInterface.Spec.Service = serviceInterfaceSet.Spec.Template.Spec.Service.DeepCopy()
	}
	if serviceInterfaceSet.Spec.Template.Spec.OVN != nil {
		serviceInterface.Spec.OVN = serviceInterfaceSet.Spec.Template.Spec.OVN.DeepCopy()
	}
	if serviceInterfaceSet.Spec.Template.Spec.Patch != nil {
		serviceInterface.Spec.Patch = serviceInterfaceSet.Spec.Template.Spec.Patch.DeepCopy()
	}
	serviceInterface.SetManagedFields(nil)
	serviceInterface.SetGroupVersionKind(dpuservicev1.GroupVersion.WithKind("ServiceInterface"))
	// Propagate this reconcile's trace context onto the ServiceInterface so a future SDN-owned
	// controller span for it continues this trace instead of starting an unparented one.
	// Before the up-to-date check, so a new trace context is written to an existing child.
	tracing.InjectIntoObject(ctx, serviceInterface)
	if si != nil && serviceInterfaceUpToDate(si, serviceInterface) {
		return nil
	}
	if err := r.Client.Patch(ctx, serviceInterface, client.Apply, client.ForceOwnership, client.FieldOwner(ServiceInterfaceSetControllerName)); err != nil {
		return err
	}

	log.Info("ServiceInterface is updated/created", "ServiceInterface", serviceInterface)
	return nil
}

func (r *ServiceInterfaceSetReconciler) getObjectsInDPUCluster(ctx context.Context, k8sClient client.Client, dpuObject client.Object) ([]unstructured.Unstructured, error) {
	serviceInterfaceList := &unstructured.UnstructuredList{}
	serviceInterfaceList.SetGroupVersionKind(dpuservicev1.ServiceInterfaceGroupVersionKind)
	key := client.ObjectKey{Namespace: dpuObject.GetNamespace(), Name: dpuObject.GetName()}
	err := k8sClient.List(ctx, serviceInterfaceList, client.MatchingLabelsSelector{
		Selector: labels.SelectorFromSet(map[string]string{
			ServiceInterfaceSetNameLabel:      dpuObject.GetName(),
			ServiceInterfaceSetNamespaceLabel: dpuObject.GetNamespace(),
		}),
	})
	if err != nil {
		return nil, fmt.Errorf("error while getting %s %s: %w", serviceInterfaceList.GetObjectKind().GroupVersionKind().String(), key.String(), err)
	}

	return serviceInterfaceList.Items, nil
}

func (r *ServiceInterfaceSetReconciler) getUnreadyObjects(objects []unstructured.Unstructured) ([]types.NamespacedName, error) {
	unreadyObjs := []types.NamespacedName{}
	for _, o := range objects {
		serviceInterface := &dpuservicev1.ServiceInterface{}
		err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &serviceInterface)
		if err != nil {
			return nil, fmt.Errorf("convert unstructured to %T: %w", serviceInterface, err)
		}
		if meta.IsStatusConditionTrue(serviceInterface.GetConditions(), string(conditions.TypeReady)) {
			continue
		}
		unreadyObjs = append(unreadyObjs, types.NamespacedName{Name: o.GetName(), Namespace: o.GetNamespace()})
	}
	return unreadyObjs, nil
}

func (r *ServiceInterfaceSetReconciler) setReadyStatus(serviceSet client.Object, numberApplied, numberReady int32) {
	obj := serviceSet.(*dpuservicev1.ServiceInterfaceSet)
	// TODO add NumberReady state as soon as we have the state of a ServiceInterface
	obj.Status.NumberApplied = numberApplied
}

// ownedNSIEntry holds an NSI object and the specific interface entry within it
// that is owned by a given ServiceInterfaceSet.
type ownedNSIEntry struct {
	// NSI shares memory with the cache, it is listed without a deep copy. Read it only.
	NSI   *dpuservicev1.NodeServiceInterfaces
	Entry dpuservicev1.InterfaceEntry
}

// interfaceEntryName returns the entry name for the given ServiceInterfaceSet namespace
// and name.
func interfaceEntryName(namespace, name string) string {
	return namespace + "_" + name
}

// nsiType returns the NSI type for the given set, defaulting to "sfc".
func nsiTypeForSet(set *dpuservicev1.ServiceInterfaceSet) string {
	// if the set has a virtual network, it is a VPC set
	if vn := set.Spec.Template.Spec.GetVirtualNetworkName(); vn != "" {
		// get IsolationClass name from the labels
		if provisioner, ok := set.GetLabels()[vpcv1.ProvisionerNameLabel]; ok {
			return fmt.Sprintf("%s-%s", dpuservicev1.NSITypeVPC, provisioner)
		}
		return dpuservicev1.NSITypeVPC
	}
	return dpuservicev1.NSITypeSFC
}

// nodesWithoutNSIEntry returns the selected nodes that have no active, up to date entry of set yet, sorted. An entry
// of an older template doesn't count, so the set isn't reported Ready on the old entries before the new ones are written.
func (r *ServiceInterfaceSetReconciler) nodesWithoutNSIEntry(ctx context.Context, set *dpuservicev1.ServiceInterfaceSet, nodeList *corev1.NodeList) ([]string, error) {
	owned, err := listNSIEntriesForServiceInterfaceSet(ctx, r.Client, set)
	if err != nil {
		return nil, fmt.Errorf("list owned NSI entries: %w", err)
	}
	nsiType := nsiTypeForSet(set)
	// active holds the nodes that already have an up to date entry of set, one is enough per node.
	active := make(map[string]struct{}, len(owned))
	for _, o := range owned {
		if o.NSI.Spec.Type == nsiType && !o.Entry.Terminating &&
			equality.Semantic.DeepEqual(o.Entry, buildInterfaceEntry(set, o.Entry.Name, o.NSI.Spec.Node)) {
			active[o.NSI.Spec.Node] = struct{}{}
		}
	}
	// The selected nodes not in active still miss their entry.
	var missing []string
	for _, node := range nodeList.Items {
		if _, ok := active[node.Name]; !ok {
			missing = append(missing, node.Name)
		}
	}
	slices.Sort(missing)
	return missing, nil
}

// reconcileDeleteNSI handles the NSI path when the ServiceInterfaceSet is being deleted. The NodeServiceInterfaces
// controller drains the entries of a deleted set, so the finalizer stays until they are gone.
// Returns the count of entries still waiting for resource release.
func (r *ServiceInterfaceSetReconciler) reconcileDeleteNSI(ctx context.Context, set *dpuservicev1.ServiceInterfaceSet) (int, error) {
	if err := deleteSet(ctx, set, r.Client, r); err != nil {
		return 0, fmt.Errorf("delete legacy ServiceInterface children: %w", err)
	}
	ownedEntries, err := listNSIEntriesForServiceInterfaceSet(ctx, r.Client, set)
	if err != nil {
		return 0, fmt.Errorf("list owned NSI entries: %w", err)
	}
	if len(ownedEntries) == 0 {
		controllerutil.RemoveFinalizer(set, dpuservicev1.ServiceInterfaceSetFinalizer)
	}
	return len(ownedEntries), nil
}

// listNSIEntriesForServiceInterfaceSet lists all NSI entries in the DPF-owned namespace that are owned by
// this ServiceInterfaceSet (identified by entry.Name == interfaceEntryName(ns, name)). It lists only the slices
// that hold the entry, through the entry name index of the NSI controller: listing all slices costs seconds at scale.
// The returned NSIs are the cached objects, not copies, so callers must not change them.
func listNSIEntriesForServiceInterfaceSet(ctx context.Context, c client.Reader, set *dpuservicev1.ServiceInterfaceSet) ([]ownedNSIEntry, error) {
	entryName := interfaceEntryName(set.Namespace, set.Name)
	nsiList := &dpuservicev1.NodeServiceInterfacesList{}
	if err := c.List(ctx, nsiList,
		client.InNamespace(utils.NSIObjectsNamespace),
		client.MatchingFields{nsiEntryNameField: entryName},
		// A set has an entry on every node, copying thousands of slices per reconcile costs seconds.
		client.UnsafeDisableDeepCopy,
	); err != nil {
		return nil, err
	}

	holders := map[string][]dpuservicev1.NodeServiceInterfaces{}
	for _, nsi := range nsiList.Items {
		key := nsi.Spec.Node + "/" + nsi.Spec.Type
		holders[key] = append(holders[key], nsi)
	}
	owned := make([]ownedNSIEntry, 0, len(holders))
	for _, key := range slices.Sorted(maps.Keys(holders)) {
		owned = append(owned, keptNSIEntry(holders[key], entryName))
	}
	return owned, nil
}

// keptNSIEntry returns the copy of entry name the NSI controller keeps, from the slices of one node and type that
// hold it. An entry can be in two slices for a short time.
func keptNSIEntry(nsis []dpuservicev1.NodeServiceInterfaces, name string) ownedNSIEntry {
	// Mostly one slice holds the entry, so only a duplicate needs the copy rule.
	if len(nsis) > 1 {
		for nsi, entry := range utils.UniqueNSIEntries(nsis) {
			if entry.Name == name {
				return ownedNSIEntry{NSI: nsi, Entry: entry}
			}
		}
	}
	// One slice, or only slices being deleted hold the entry, the first one stands for them.
	for _, entry := range nsis[0].Spec.Interfaces {
		if entry.Name == name {
			return ownedNSIEntry{NSI: &nsis[0], Entry: entry}
		}
	}
	return ownedNSIEntry{NSI: &nsis[0]}
}

// updateSummaryNSI computes ServiceInterfaceSet readiness from per-entry NSI status conditions. It also reports
// in RepresentorsPresent whether the representors of the entries exist, which does not affect readiness. The
// representors of a VPC set are not checked.
func (r *ServiceInterfaceSetReconciler) updateSummaryNSI(ctx context.Context, set *dpuservicev1.ServiceInterfaceSet) error {
	defer conditions.SetSummary(set, conditions.ExcludeFromSummary(dpuservicev1.ConditionRepresentorsPresent))

	// The interfaces of a VPC set are connected by the VPC provisioner, which does not report whether their
	// representors exist.
	isVPCSet := set.Spec.Template.Spec.GetVirtualNetworkName() != ""

	var representors utils.RepresentorsPresentSummary
	interfaceEntries, err := listNSIEntriesForServiceInterfaceSet(ctx, r.Client, set)
	if err != nil {
		message := conditions.ConditionMessage(fmt.Sprintf("Error getting NSI entries: %s", err))
		conditions.AddFalse(set, dpuservicev1.ConditionServiceInterfacesReady, conditions.ReasonPending, message)
		if isVPCSet {
			// Unknown for a VPC set, also if its entries cannot be read: nothing reports whether its
			// representors exist.
			conditions.AddUnknown(set, dpuservicev1.ConditionRepresentorsPresent, conditions.ReasonPending, representorsNotCheckedMessage)
		} else {
			representors.SetCondition(set, utils.RepresentorsScopeInterfaces, err)
		}
		return err
	}

	set.Status.NumberApplied = int32(len(interfaceEntries))

	var unreadyNames []string
	for _, interfaceEntry := range interfaceEntries {
		if interfaceEntry.Entry.Terminating {
			continue
		}
		entry := interfaceEntry.Entry
		name := fmt.Sprintf("%s/%s", interfaceEntry.NSI.Name, interfaceEntry.Entry.Name)
		if !interfaceEntry.NSI.IsEntryReady(&entry) {
			unreadyNames = append(unreadyNames, name)
		}
		representors.Add(utils.NSIEntrySourceName(interfaceEntry.NSI.Name, entry.Name), interfaceEntry.NSI.EntryRepresentorPresent(&entry))
	}
	if isVPCSet {
		// Unknown for a VPC set: its entries do not report whether their representors exist.
		conditions.AddUnknown(set, dpuservicev1.ConditionRepresentorsPresent, conditions.ReasonPending, representorsNotCheckedMessage)
	} else {
		representors.SetCondition(set, utils.RepresentorsScopeInterfaces, nil)
	}

	if len(unreadyNames) > 0 {
		conditions.AddFalse(
			set,
			dpuservicev1.ConditionServiceInterfacesReady,
			conditions.ReasonPending,
			conditions.ConditionMessage(conditions.ReadyConditionMessage("NSI entries not ready", unreadyNames)),
		)
		return nil
	}
	conditions.AddTrue(set, dpuservicev1.ConditionServiceInterfacesReady)
	return nil
}

// buildInterfaceEntry constructs an InterfaceEntry from a ServiceInterfaceSet template.
// The entry carries the same labels a legacy ServiceInterface would carry.
func buildInterfaceEntry(set *dpuservicev1.ServiceInterfaceSet, name, nodeName string) dpuservicev1.InterfaceEntry {
	tmpl := set.Spec.Template

	entryLabels := mergeMaps(tmpl.ObjectMeta.Labels, map[string]string{
		ServiceInterfaceSetNameLabel:      set.Name,
		ServiceInterfaceSetNamespaceLabel: set.Namespace,
	})
	if tmpl.Spec.Service != nil {
		entryLabels[ServiceInterfaceServiceIDLabel] = tmpl.Spec.Service.ServiceID
	}

	entry := dpuservicev1.InterfaceEntry{
		Name:          name,
		Labels:        entryLabels,
		Annotations:   tmpl.ObjectMeta.Annotations,
		InterfaceType: tmpl.Spec.InterfaceType,
	}

	switch tmpl.Spec.InterfaceType {
	case dpuservicev1.InterfaceTypePhysical:
		entry.Physical = &dpuservicev1.Physical{InterfaceName: tmpl.Spec.Physical.InterfaceName}
	case dpuservicev1.InterfaceTypeVLAN:
		entry.Vlan = &dpuservicev1.VLAN{
			VlanID:             tmpl.Spec.Vlan.VlanID,
			ParentInterfaceRef: tmpl.Spec.Vlan.ParentInterfaceRef + "-" + nodeName,
		}
	case dpuservicev1.InterfaceTypeVF:
		entry.VF = &dpuservicev1.VF{
			NICSelector:              tmpl.Spec.VF.NICSelector.DeepCopy(),
			VFID:                     tmpl.Spec.VF.VFID,
			PFID:                     tmpl.Spec.VF.PFID,
			VirtualNetwork:           tmpl.Spec.VF.VirtualNetwork,
			MissingRepresentorPolicy: tmpl.Spec.VF.MissingRepresentorPolicy,
		}
		if tmpl.Spec.VF.ParentInterfaceRef != nil {
			entry.VF.ParentInterfaceRef = ptr.To(*tmpl.Spec.VF.ParentInterfaceRef + "-" + nodeName)
		}
	case dpuservicev1.InterfaceTypePF:
		entry.PF = &dpuservicev1.PF{
			ID:             tmpl.Spec.PF.ID,
			NICSelector:    tmpl.Spec.PF.NICSelector.DeepCopy(),
			VirtualNetwork: tmpl.Spec.PF.VirtualNetwork,
		}
	case dpuservicev1.InterfaceTypeService:
		entry.Service = &dpuservicev1.ServiceDef{
			ServiceID:      tmpl.Spec.Service.ServiceID,
			Network:        tmpl.Spec.Service.Network,
			InterfaceName:  tmpl.Spec.Service.InterfaceName,
			VirtualNetwork: tmpl.Spec.Service.VirtualNetwork,
		}
	case dpuservicev1.InterfaceTypeOVN:
		if tmpl.Spec.OVN != nil {
			entry.OVN = &dpuservicev1.OVN{ExternalBridge: tmpl.Spec.OVN.ExternalBridge}
		}
	case dpuservicev1.InterfaceTypePatch:
		entry.Patch = &dpuservicev1.PatchDef{
			PeerBridge:      tmpl.Spec.Patch.PeerBridge,
			PeerPatchName:   tmpl.Spec.Patch.PeerPatchName,
			PeerExternalIDs: tmpl.Spec.Patch.PeerExternalIDs,
		}
	}
	return entry
}

// SetupWithManager sets up the controller with the Manager.
func (r *ServiceInterfaceSetReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(
		ctx,
		&dpuservicev1.ServiceInterface{},
		nodeFieldKey,
		func(o client.Object) []string {
			if si, ok := o.(*dpuservicev1.ServiceInterface); ok && si.Spec.Node != nil {
				return []string{*si.Spec.Node}
			}
			return nil
		},
	); err != nil {
		return err
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&dpuservicev1.ServiceInterfaceSet{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Owns(&dpuservicev1.ServiceInterface{}).
		Watches(&dpuservicev1.NodeServiceInterfaces{},
			nsiEntryHandler(r.nsiToServiceInterfaceSetReq, nsiEntryBatchPeriod),
			builder.WithPredicates(predicates.NSIPredicate{})).
		Watches(&corev1.Node{},
			handler.EnqueueRequestsFromMapFunc(r.nodeToServiceInterfaceSetReq),
			builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Complete(r)
}

// nsiToServiceInterfaceSetReq maps a NodeServiceInterfaces change to reconcile requests for
// all ServiceInterfaceSets that own entries in it, decoded from entry names.
func (r *ServiceInterfaceSetReconciler) nsiToServiceInterfaceSetReq(ctx context.Context, obj client.Object) []reconcile.Request {
	nsi, ok := obj.(*dpuservicev1.NodeServiceInterfaces)
	if !ok {
		return nil
	}

	seen := make(map[types.NamespacedName]bool)
	requests := make([]reconcile.Request, 0, len(nsi.Spec.Interfaces))
	for _, entry := range nsi.Spec.Interfaces {
		ns, name := entry.GetNamespacedName()
		if ns == "" || name == "" {
			continue
		}
		nn := types.NamespacedName{Namespace: ns, Name: name}
		if seen[nn] {
			continue
		}
		seen[nn] = true
		requests = append(requests, reconcile.Request{NamespacedName: nn})
	}
	return requests
}

func (r *ServiceInterfaceSetReconciler) nodeToServiceInterfaceSetReq(ctx context.Context, resource client.Object) []reconcile.Request {
	serviceInterfaceSetList := &dpuservicev1.ServiceInterfaceSetList{}
	if err := r.List(ctx, serviceInterfaceSetList); err != nil {
		return nil
	}

	requests := []reconcile.Request{}
	for _, item := range serviceInterfaceSetList.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      item.GetName(),
				Namespace: item.GetNamespace(),
			}})
	}
	return requests
}

// nsiEntryHandler enqueues the sets of a changed slice, batched over period, on an update only the sets whose
// entries changed. A slice holds entries of many sets, requeueing all of them on every change starves new sets in
// the queue and writes the status of each set again. sets maps a slice to the sets with an entry in it.
func nsiEntryHandler(sets handler.MapFunc, period time.Duration) handler.EventHandler {
	batch := newRequestBatcher(period)
	enqueue := batch.eventHandler(sets)
	return handler.Funcs{
		CreateFunc: enqueue.Create,
		DeleteFunc: enqueue.Delete,
		UpdateFunc: func(_ context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			oldNSI, newNSI, ok := predicates.NSIsFromUpdate(e)
			if !ok {
				return
			}
			for _, name := range predicates.ChangedNSIEntries(oldNSI, newNSI) {
				ns, setName := (&dpuservicev1.InterfaceEntry{Name: name}).GetNamespacedName()
				batch.add(q, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: setName}})
			}
		},
	}
}
