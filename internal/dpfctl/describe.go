/*
Copyright 2025 NVIDIA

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

package dpfctl

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	storagev1 "github.com/nvidia/doca-platform/api/storage/v1alpha1"
	dpfctlutil "github.com/nvidia/doca-platform/internal/dpfctl/util"
	operatorcontroller "github.com/nvidia/doca-platform/internal/operator/controllers"
	"github.com/nvidia/doca-platform/internal/operator/inventory"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/pkg/conditions"
	"github.com/nvidia/doca-platform/third_party/forked/argoproj/argo-cd/pkg/apis/application"
	argov1 "github.com/nvidia/doca-platform/third_party/forked/argoproj/argo-cd/pkg/apis/application/v1alpha1"
	argohealth "github.com/nvidia/doca-platform/third_party/forked/argoproj/gitops-engine/pkg/health"
	kamajiv1 "github.com/nvidia/doca-platform/third_party/forked/github.com/clastix/kamaji/api/v1alpha1"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const all = "all"

const tenantControlPlaneKind = "TenantControlPlane"

type objectScope struct {
	client client.Client
	tree   ObjectTree
	opts   ObjectTreeOptions
	// dpuSets are the DPUSets that the discovery added to the tree, also the ones that the tree then
	// folds into a group. Their BFB and BlueFieldSoftware are not listed as standalone. A DPUSet that
	// is left out, because of the resource filter or because its DPUDeployment is gone, is not here.
	// The copies of the scope share this map.
	dpuSets map[types.NamespacedName]*provisioningv1.DPUSet
}

type funcs func(context.Context, *ObjectTree, objectScope, *operatorv1.DPFOperatorConfig, func(map[string]string) bool) (*ObjectTree, error)

var funcMap = map[string][]funcs{
	"all": {
		DiscoverDPUServices,
		DiscoverDPUDeployments,
		DiscoverDPUSets,
		DiscoverDPUClusters,
		DiscoverDPUVPCs,
		DiscoverStorage,
	},
	"dpuservices": {
		DiscoverDPUServices,
	},
	"dpudeployments": {
		DiscoverDPUDeployments,
	},
	"dpusets": {
		DiscoverDPUSets,
	},
	"dpuclusters": {
		DiscoverDPUClusters,
	},
	"dpuvpcs": {
		DiscoverDPUVPCs,
	},
	"storage": {
		DiscoverStorage,
	},
}

func Discover(ctx context.Context, c client.Client, opts ObjectTreeOptions, subCmd string) (*ObjectTree, error) {
	dpfOperatorConfig, err := getDPFOperatorConfig(ctx, c)
	if err != nil {
		return nil, err
	}

	tree := NewObjectTree(dpfOperatorConfig, opts)

	// We have to default to all to show all resources.
	// This is necessary for our unit tests as well as for the CI output.
	if opts.ShowResources == "" {
		opts.ShowResources = all
	}
	// We need to alwaysshow storage resources if the subCmd is "storage".
	if subCmd == "storage" {
		opts.ShowStorage = true
	}

	scope := objectScope{
		client:  c,
		tree:    *tree,
		opts:    opts,
		dpuSets: map[types.NamespacedName]*provisioningv1.DPUSet{},
	}

	// Only use skipFunc when showing all resources
	var skipFunc func(map[string]string) bool
	if subCmd == "all" {
		skipFunc = func(labels map[string]string) bool {
			return labels[dpuservicev1.ParentDPUDeploymentNameLabel] != ""
		}
	}

	if fs, ok := funcMap[subCmd]; ok {
		for _, f := range fs {
			if tree, err = f(ctx, tree, scope, dpfOperatorConfig, skipFunc); err != nil {
				return nil, err
			}
		}
		return tree, nil
	}
	return nil, fmt.Errorf("unknown object type %q", subCmd)
}

// DiscoverDPUServices returns a tree of objects representing the DPF status.
func DiscoverDPUServices(ctx context.Context, tree *ObjectTree, scope objectScope, dpfOperatorConfig *operatorv1.DPFOperatorConfig, skipFunc func(map[string]string) bool) (*ObjectTree, error) {
	// Add system component DPUServices first
	if err := addSystemComponentDPUServices(ctx, scope, dpfOperatorConfig); err != nil {
		return nil, err
	}

	// Add regular DPUServices
	if err := addDPUServices(ctx, scope, dpfOperatorConfig, nil, skipFunc); err != nil {
		return nil, err
	}

	if err := addDPUServiceCredentialRequests(ctx, scope, dpfOperatorConfig, nil, nil); err != nil {
		return nil, err
	}

	return tree, nil
}

// addSystemComponentDPUServices adds system component DPUServices to the tree.
func addSystemComponentDPUServices(ctx context.Context, o objectScope, root client.Object) error {
	if !showResource(o.opts, dpuservicev1.DPUServiceKind) {
		return nil
	}

	// Get system component DPUServices
	dpuServiceList := &dpuservicev1.DPUServiceList{}
	if err := o.client.List(ctx, dpuServiceList, client.HasLabels{
		operatorv1.DPFComponentLabelKey,
	}); err != nil {
		return err
	}

	addToTree := []client.Object{}
	for _, dpuService := range dpuServiceList.Items {
		if !isObjDebug(&dpuService, o.opts.ShowResources) {
			continue
		}

		dpuService.TypeMeta = metav1.TypeMeta{
			Kind:       dpuservicev1.DPUServiceKind,
			APIVersion: dpuservicev1.GroupVersion.String(),
		}
		addToTree = append(addToTree, &dpuService)

		// Return early if we should not expand DPUServices.
		if meta.IsStatusConditionTrue(dpuService.GetConditions(), string(conditions.TypeReady)) && !isObjDebug(&dpuService, o.opts.ExpandResources) {
			continue
		}
		if err := addArgoApplication(ctx, o, dpuService); err != nil {
			return fmt.Errorf("get application information: %w", err)
		}
	}

	if len(addToTree) == 0 {
		return nil
	}

	// Create a virtual object for system components
	systemComponents := VirtualObject(root.GetNamespace(), "SystemComponents", "System Components")
	addAnnotation(systemComponents, ObjectMetaNameAnnotation, "System Components")
	o.tree.Add(root, systemComponents)

	o.tree.AddMultipleWithHeader(systemComponents, addToTree, "DPUServices", GroupingObject(true))
	return nil
}

// getEnabledSystemComponents returns a map of system component names that can be DPUServices.
func getEnabledSystemComponents() map[string]bool {
	components := map[string]bool{}
	for _, component := range inventory.New().SystemDPUServices() {
		components[component.Name().String()] = true
	}
	// Add servicechainset-rbac-and-crds as separate component.
	// It is deployed via the servicechainset-controller helm chart.
	components[operatorv1.ServiceChainSetCRDsName.String()] = true
	return components
}

// DiscoverDPUDeployments returns a tree of objects representing the DPF status.
func DiscoverDPUDeployments(ctx context.Context, tree *ObjectTree, scope objectScope, dpfOperatorConfig *operatorv1.DPFOperatorConfig, _ func(map[string]string) bool) (*ObjectTree, error) {
	if err := addDPUDeployments(ctx, scope, dpfOperatorConfig); err != nil {
		return nil, err
	}

	return tree, nil
}

// DiscoverDPUSets returns a tree of objects representing the DPF status.
func DiscoverDPUSets(ctx context.Context, tree *ObjectTree, scope objectScope, dpfOperatorConfig *operatorv1.DPFOperatorConfig, skipFunc func(map[string]string) bool) (*ObjectTree, error) {
	if err := addDPUSets(ctx, scope, dpfOperatorConfig, nil, skipFunc); err != nil {
		return nil, err
	}

	skipDPUSetFunc := func(labels map[string]string) bool {
		return labels[util.DPUSetNameLabel] != ""
	}

	if err := addDPUs(ctx, scope, dpfOperatorConfig, nil, skipDPUSetFunc); err != nil {
		return nil, err
	}

	if err := addDPUServiceChains(ctx, scope, dpfOperatorConfig, nil, skipFunc); err != nil {
		return nil, err
	}

	if err := addDPUServiceInterfaces(ctx, scope, dpfOperatorConfig, nil, skipFunc); err != nil {
		return nil, err
	}

	if err := addDPUServiceIPAMs(ctx, scope, dpfOperatorConfig, nil, nil); err != nil {
		return nil, err
	}

	if err := addDPUServiceNADs(ctx, scope, dpfOperatorConfig, nil, nil); err != nil {
		return nil, err
	}

	// Add standalone BFBs that are not referenced by any DPUSet
	if err := addStandaloneBFBs(ctx, scope, dpfOperatorConfig); err != nil {
		return nil, err
	}
	if err := addStandaloneBlueFieldSoftware(ctx, scope, dpfOperatorConfig); err != nil {
		return nil, err
	}

	return tree, nil
}

// DiscoverDPUClusters returns a tree of objects representing the DPF status.
func DiscoverDPUClusters(ctx context.Context, tree *ObjectTree, scope objectScope, dpfOperatorConfig *operatorv1.DPFOperatorConfig, _ func(map[string]string) bool) (*ObjectTree, error) {
	if err := addDPUClusters(ctx, scope, dpfOperatorConfig); err != nil {
		return nil, err
	}

	return tree, nil
}

// DiscoverStorage returns a tree of objects representing the storage resources status.
func DiscoverStorage(ctx context.Context, tree *ObjectTree, scope objectScope, dpfOperatorConfig *operatorv1.DPFOperatorConfig, _ func(map[string]string) bool) (*ObjectTree, error) {
	if !scope.opts.ShowStorage {
		return tree, nil
	}

	storageResources := VirtualObject(dpfOperatorConfig.GetNamespace(), "StorageResources", "Storage Resources")
	scope.tree.Add(dpfOperatorConfig, storageResources)

	if err := addDPUVolumes(ctx, scope, storageResources, nil, nil); err != nil {
		return nil, err
	}

	if err := addDPUVolumeAttachments(ctx, scope, storageResources, nil, nil); err != nil {
		return nil, err
	}

	if err := addDPUStoragePolicies(ctx, scope, storageResources, nil, nil); err != nil {
		return nil, err
	}

	if err := addDPUStorageVendors(ctx, scope, storageResources, nil, nil); err != nil {
		return nil, err
	}

	return tree, nil
}

func getDPFOperatorConfig(ctx context.Context, c client.Client) (*operatorv1.DPFOperatorConfig, error) {
	dpfOperatorConfigList := &operatorv1.DPFOperatorConfigList{}
	if err := c.List(ctx, dpfOperatorConfigList); err != nil {
		return nil, err
	}
	if len(dpfOperatorConfigList.Items) == 0 || len(dpfOperatorConfigList.Items) > 1 {
		return nil, apierrors.NewNotFound(schema.GroupResource{
			Group:    operatorv1.DPFOperatorConfigGroupVersionKind.Group,
			Resource: operatorv1.DPFOperatorConfigGroupVersionKind.Kind,
		}, operatorcontroller.DefaultDPFOperatorConfigSingletonName)
	}
	dpfOperatorConfig := dpfOperatorConfigList.Items[0].DeepCopy()
	dpfOperatorConfig.TypeMeta = metav1.TypeMeta{
		Kind:       operatorv1.DPFOperatorConfigKind,
		APIVersion: operatorv1.GroupVersion.String(),
	}
	return dpfOperatorConfig, nil
}

func addDPUClusters(ctx context.Context, o objectScope, root client.Object) error {
	if !showResource(o.opts, provisioningv1.DPUClusterKind) {
		return nil
	}

	dpuClusterList := &provisioningv1.DPUClusterList{}
	if err := o.client.List(ctx, dpuClusterList); err != nil {
		return err
	}

	addToTree := []client.Object{}
	for _, dpuCluster := range dpuClusterList.Items {
		if !isObjDebug(&dpuCluster, o.opts.ShowResources) {
			continue
		}

		dpuCluster.TypeMeta = metav1.TypeMeta{
			Kind:       provisioningv1.DPUClusterKind,
			APIVersion: provisioningv1.GroupVersion.String(),
		}
		addToTree = append(addToTree, &dpuCluster)

		// Continue if it's a static cluster. We cannot add more resources to the tree
		// because we are not aware of the resources that are part of the static cluster.
		if dpuCluster.Spec.Type == string(provisioningv1.StaticCluster) {
			continue
		}

		if err := addKamajisTenantControlPlane(ctx, o, dpuCluster.DeepCopy(), client.MatchingLabels{
			provisioningv1.DPUClusterNameLabelKey: dpuCluster.Name,
		}); err != nil {
			return err
		}
	}

	o.tree.AddMultipleWithHeader(root, addToTree, "DPUClusters")
	return nil
}

func addKamajisTenantControlPlane(ctx context.Context, o objectScope, root client.Object, matchLabels client.MatchingLabels) error {
	if !showResource(o.opts, tenantControlPlaneKind) {
		return nil
	}

	tcps := &kamajiv1.TenantControlPlaneList{}
	if err := o.client.List(ctx, tcps, matchLabels); err != nil {
		return err
	}

	addToTree := []client.Object{}
	for _, tcp := range tcps.Items {
		if !isObjDebug(&tcp, o.opts.ShowResources) {
			continue
		}

		conds := kamajisTenantControlPlaneStatusConditions(tcp)
		fakeTCP := VirtualObjectForVisualization(&tcp, tenantControlPlaneKind)
		fakeTCP.Object["status"] = map[string]interface{}{
			"conditions": conds,
		}
		addToTree = append(addToTree, fakeTCP)
	}

	for _, tcp := range addToTree {
		o.tree.Add(root, tcp)
	}
	return nil
}

func kamajisTenantControlPlaneStatusConditions(tcp kamajiv1.TenantControlPlane) []metav1.Condition {
	conds := make([]metav1.Condition, 0, len(tcp.Status.Kubernetes.Service.Conditions)+len(tcp.Status.Kubernetes.Deployment.Conditions)+1)
	allConditionsReady := true
	// The Service conditions are already metav1.Condition, we can start with them directly.
	for _, cond := range tcp.Status.Kubernetes.Service.Conditions {
		cond.Type = fmt.Sprintf("Service/%s", cond.Type)
		conds = append(conds, cond)
		if cond.Status != metav1.ConditionTrue {
			allConditionsReady = false
		}
	}

	// The Deployment conditions are not metav1.Condition, we need to convert them.
	for _, cond := range tcp.Status.Kubernetes.Deployment.Conditions {
		conds = append(conds, metav1.Condition{
			Type:               fmt.Sprintf("Deployment/%s", string(cond.Type)),
			Status:             metav1.ConditionStatus(cond.Status),
			LastTransitionTime: cond.LastTransitionTime,
			Reason:             cond.Reason,
			Message:            cond.Message,
		})
		if metav1.ConditionStatus(cond.Status) != metav1.ConditionTrue {
			allConditionsReady = false
		}
	}

	// Create Ready condition based on the overall status of the TenantControlPlane.
	readyCondition := metav1.Condition{
		Type:               string(conditions.TypeReady),
		Status:             metav1.ConditionFalse,
		LastTransitionTime: tcp.ObjectMeta.GetCreationTimestamp(),
		Reason:             "Unknown",
		Message:            "The TenantControlPlane is not ready",
	}
	if allConditionsReady {
		readyCondition.Status = metav1.ConditionTrue
		readyCondition.Reason = "Ready"
		readyCondition.Message = ""
	}
	conds = append(conds, readyCondition)
	return conds
}

func addDPUSets(ctx context.Context, o objectScope, root client.Object, matchLabels client.MatchingLabels, skipFunc func(map[string]string) bool) error {
	if !showResource(o.opts, provisioningv1.DPUSetKind) {
		return nil
	}

	// Override the ShowResources option to show all the resources recursively.
	// If the ShowResources option is set to show DPUDeployment, then we should not skip resources owned by DPUDeployment.
	showDPUDeployment := showResource(o.opts, dpuservicev1.DPUDeploymentKind)
	o.opts.ShowChildResources = true

	dpuSetList := &provisioningv1.DPUSetList{}
	if err := o.client.List(ctx, dpuSetList, matchLabels); err != nil {
		return err
	}

	addToTree := []client.Object{}
	for _, dpuSet := range dpuSetList.Items {
		if !isObjDebug(&dpuSet, o.opts.ShowResources) {
			continue
		}

		// Continue if the resource is a child of a DPUDeployment and the matchLabels are nil.
		if showDPUDeployment && skipFunc != nil && skipFunc(dpuSet.GetLabels()) {
			continue
		}
		dpuSet.TypeMeta = metav1.TypeMeta{
			Kind:       provisioningv1.DPUSetKind,
			APIVersion: provisioningv1.GroupVersion.String(),
		}
		addToTree = append(addToTree, &dpuSet)
		o.dpuSets[client.ObjectKeyFromObject(&dpuSet)] = dpuSet.DeepCopy()

		// Add DPUNodes (and their children) under this DPUSet
		if err := addDPUNodesForDPUSet(ctx, o, dpuSet.DeepCopy()); err != nil {
			return err
		}

		if dpuSet.Spec.DPUTemplate.Spec.BFB != nil && dpuSet.Spec.DPUTemplate.Spec.BFB.Name != "" {
			// Add BFB to the tree.
			bfb := &provisioningv1.BFB{
				ObjectMeta: metav1.ObjectMeta{
					Name:      dpuSet.Spec.DPUTemplate.Spec.BFB.Name,
					Namespace: dpuSet.Namespace,
				},
			}
			bfbExists := true
			if err := o.client.Get(ctx, client.ObjectKeyFromObject(bfb), bfb); err != nil {
				if !apierrors.IsNotFound(err) {
					return err
				}
				bfbExists = false
			}

			if bfbExists {
				virtBfb := createBFBVirtualObject(bfb)
				o.tree.Add(dpuSet.DeepCopy(), virtBfb)
			}
		}

		if dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware != nil && dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware.Name != "" {
			software := &provisioningv1.BlueFieldSoftware{}
			key := client.ObjectKey{
				Namespace: dpuSet.Namespace,
				Name:      dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware.Name,
			}
			err := o.client.Get(ctx, key, software)
			if err != nil && !apierrors.IsNotFound(err) {
				return err
			}
			if err == nil {
				o.tree.Add(dpuSet.DeepCopy(), createBlueFieldSoftwareVirtualObject(software))
			}
		}

		if err := addDPUs(ctx, o, dpuSet.DeepCopy(), client.MatchingLabels{
			util.DPUSetNameLabel:      dpuSet.Name,
			util.DPUSetNamespaceLabel: dpuSet.Namespace,
		}, nil); err != nil {
			return err
		}
	}

	o.tree.AddMultipleWithHeader(root, addToTree, "DPUSets")
	return nil
}

// conditionedObject is an object that reports status conditions.
type conditionedObject interface {
	client.Object
	GetConditions() []metav1.Condition
}

// createBFBVirtualObject returns the BFB as it is shown in the tree, with its file and DOCA version.
func createBFBVirtualObject(bfb *provisioningv1.BFB) *unstructured.Unstructured {
	message := fmt.Sprintf("File: %s", filepath.Base(bfb.Spec.URL))
	if bfb.Status.Versions.DOCA != "" {
		message += fmt.Sprintf(", DOCA: %s", bfb.Status.Versions.DOCA)
	}
	return createSoftwareVirtualObject(bfb, provisioningv1.BFBKind,
		string(bfb.Status.Phase), bfb.Status.Phase == provisioningv1.BFBReady, message)
}

// createBlueFieldSoftwareVirtualObject returns the BlueFieldSoftware as it is shown in the tree,
// with its DOCA version.
func createBlueFieldSoftwareVirtualObject(software *provisioningv1.BlueFieldSoftware) *unstructured.Unstructured {
	message := ""
	if software.Status.Versions != nil && software.Status.Versions.DOCA != "" {
		message = fmt.Sprintf("DOCA: %s", software.Status.Versions.DOCA)
	}
	return createSoftwareVirtualObject(software, provisioningv1.BlueFieldKind,
		string(software.Status.Phase), software.Status.Phase == provisioningv1.BlueFieldSoftwareReady, message)
}

// createSoftwareVirtualObject returns obj as it is shown in the tree: with its conditions, and with
// message on a Ready condition that is True and has no message of its own. An object that an
// earlier release left without a Ready condition gets one from its phase.
func createSoftwareVirtualObject(obj conditionedObject, kind string, phase string, phaseReady bool, message string) *unstructured.Unstructured {
	virtObj := VirtualObjectForVisualization(obj, kind)
	conds := slices.Clone(obj.GetConditions())
	ready := slices.IndexFunc(conds, func(c metav1.Condition) bool {
		return c.Type == string(conditions.TypeReady)
	})
	if ready < 0 {
		conds = append(conds, dpfctlutil.ReadyFromPhase(phase, phaseReady, obj.GetCreationTimestamp()))
		ready = len(conds) - 1
	}
	if conds[ready].Status == metav1.ConditionTrue && conds[ready].Message == "" {
		conds[ready].Message = message
	}
	virtObj.Object["status"] = map[string]interface{}{
		"conditions": conds,
	}
	return virtObj
}

// addStandaloneBFBs adds the BFBs that are not shown as part of a DPUSet.
func addStandaloneBFBs(ctx context.Context, o objectScope, root client.Object) error {
	if !showResource(o.opts, provisioningv1.BFBKind) {
		return nil
	}

	// Get all BFBs
	bfbList := &provisioningv1.BFBList{}
	if err := o.client.List(ctx, bfbList); err != nil {
		return err
	}

	// Build a set of the BFBs that are shown with the DPUSets that the discovery added
	referencedBFBs := make(map[types.NamespacedName]struct{})
	for _, dpuSet := range o.dpuSets {
		if dpuSet.Spec.DPUTemplate.Spec.BFB != nil && dpuSet.Spec.DPUTemplate.Spec.BFB.Name != "" {
			nn := types.NamespacedName{
				Name:      dpuSet.Spec.DPUTemplate.Spec.BFB.Name,
				Namespace: dpuSet.Namespace,
			}
			referencedBFBs[nn] = struct{}{}
		}
	}

	// Add BFBs that are not referenced or have no matching DPUSet
	addToTree := []client.Object{}
	for _, bfb := range bfbList.Items {
		if !isObjDebug(&bfb, o.opts.ShowResources) {
			continue
		}

		// Skip BFBs that are already shown as part of a DPUSet
		if _, ok := referencedBFBs[client.ObjectKeyFromObject(&bfb)]; ok {
			continue
		}

		virtBfb := createBFBVirtualObject(&bfb)
		addToTree = append(addToTree, virtBfb)
	}

	o.tree.AddMultipleWithHeader(root, addToTree, "BFBs", GroupingObject(true))
	return nil
}

// addStandaloneBlueFieldSoftware adds the BlueFieldSoftware objects that are not shown as part of a DPUSet.
func addStandaloneBlueFieldSoftware(ctx context.Context, o objectScope, root client.Object) error {
	if !showResource(o.opts, provisioningv1.BlueFieldKind) {
		return nil
	}

	softwareList := &provisioningv1.BlueFieldSoftwareList{}
	if err := o.client.List(ctx, softwareList); err != nil {
		return err
	}

	referenced := make(map[types.NamespacedName]struct{})
	for _, dpuSet := range o.dpuSets {
		if dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware != nil && dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware.Name != "" {
			nn := types.NamespacedName{
				Name:      dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware.Name,
				Namespace: dpuSet.Namespace,
			}
			referenced[nn] = struct{}{}
		}
	}

	addToTree := []client.Object{}
	for _, software := range softwareList.Items {
		if !isObjDebug(&software, o.opts.ShowResources) {
			continue
		}
		// Skip the ones that are already shown as part of a DPUSet.
		if _, ok := referenced[client.ObjectKeyFromObject(&software)]; ok {
			continue
		}
		addToTree = append(addToTree, createBlueFieldSoftwareVirtualObject(&software))
	}

	o.tree.AddMultipleWithHeader(root, addToTree, "BlueFieldSoftwares", GroupingObject(true))
	return nil
}

// TODO: add servicechainsets and servicechains from DPU cluster
// TODO: add serviceinterfacesets and serviceinterfaces from DPU cluster
// TODO: add cidrpools and ippools from DPU cluster
func addDPUs(ctx context.Context, o objectScope, root client.Object, matchLabels client.MatchingLabels, skipFunc func(map[string]string) bool) error {
	if !showResource(o.opts, provisioningv1.DPUKind) && !showResource(o.opts, provisioningv1.DPUSetKind) {
		return nil
	}

	// If the ShowResources option is set to show DPUDeployment, then we should not skip resources owned by DPUDeployment.
	showDPUSets := showResource(o.opts, provisioningv1.DPUSetKind)

	dpuList := &provisioningv1.DPUList{}
	if err := o.client.List(ctx, dpuList, matchLabels); err != nil {
		return err
	}

	addToTree := []client.Object{}
	for _, dpu := range dpuList.Items {
		if !isObjDebug(&dpu, o.opts.ShowResources) && !isObjDebug(root, o.opts.ShowResources) {
			continue
		}
		if showDPUSets && skipFunc != nil && skipFunc(dpu.Labels) {
			continue
		}

		dpu.TypeMeta = metav1.TypeMeta{
			Kind:       provisioningv1.DPUKind,
			APIVersion: provisioningv1.GroupVersion.String(),
		}

		conds := addAdditionalDPUConditions(dpu)

		if conditions.Get(&dpu, conditions.TypeReady) != nil {
			dpu.SetConditions(conds)
			addToTree = append(addToTree, &dpu)
			continue
		}

		// An earlier release leaves a DPU without a Ready condition until it reaches the Ready phase.
		// Show one from the phase, with the most recent lastTransitionTime of its conditions as the Age.
		newestLastTransitionTime := metav1.NewTime(time.Time{})
		for _, c := range conds {
			if c.LastTransitionTime.After(newestLastTransitionTime.Time) {
				newestLastTransitionTime = c.LastTransitionTime
			}
		}
		if !dpu.DeletionTimestamp.IsZero() && dpu.DeletionTimestamp.Time.After(newestLastTransitionTime.Time) {
			newestLastTransitionTime = *dpu.DeletionTimestamp
		}
		conds = append(conds, dpfctlutil.ReadyFromPhase(string(dpu.Status.Phase),
			dpu.Status.Phase == provisioningv1.DPUReady, newestLastTransitionTime))
		dpu.SetConditions(conds)
		addToTree = append(addToTree, &dpu)
	}

	o.tree.AddMultipleWithHeader(root, addToTree, "DPUs", GroupingObject(true))

	return nil
}

// addAdditionalDPUConditions processes and modifies the DPU's operational and agent conditions,
// returning an updated list of conditions.
func addAdditionalDPUConditions(dpu provisioningv1.DPU) []metav1.Condition {
	// Add operational conditions
	for i := range dpu.Status.OperationalConditions {
		dpu.Status.OperationalConditions[i].Type = fmt.Sprintf("Operational/%s", dpu.Status.OperationalConditions[i].Type)
	}
	conds := append(dpu.GetConditions(), dpu.Status.OperationalConditions...)

	// Add dpuagent conditions
	if dpu.Status.AgentStatus != nil {
		for i := range dpu.Status.AgentStatus.Conditions {
			dpu.Status.AgentStatus.Conditions[i].Type = fmt.Sprintf("Agent/%s", dpu.Status.AgentStatus.Conditions[i].Type)
		}
		conds = append(conds, dpu.Status.AgentStatus.Conditions...)
	}

	return conds
}

func addDPUServices(ctx context.Context, o objectScope, root client.Object, matchLabels client.MatchingLabels, skipFunc func(map[string]string) bool) error {
	if !showResource(o.opts, dpuservicev1.DPUServiceKind) {
		return nil
	}

	// Override the ShowResources option to show all the resources recursively.
	// If the ShowResources option is set to show DPUDeployment, then we should not skip resources owned by DPUDeployment.
	showDPUDeployment := showResource(o.opts, dpuservicev1.DPUDeploymentKind)
	o.opts.ShowChildResources = true

	dpuServiceList := &dpuservicev1.DPUServiceList{}
	if err := o.client.List(ctx, dpuServiceList, matchLabels); err != nil {
		return err
	}

	// Get enabled system components to skip them
	enabledSystemComponents := getEnabledSystemComponents()

	addToTree := []client.Object{}
	for _, dpuService := range dpuServiceList.Items {
		if !isObjDebug(&dpuService, o.opts.ShowResources) {
			continue
		}

		// Skip enabled system components only if we're dealing with DPFOperatorConfig
		if enabledSystemComponents != nil {
			componentName, ok := dpuService.GetLabels()[operatorv1.DPFComponentLabelKey]
			if ok && enabledSystemComponents[componentName] {
				continue
			}
		}

		// Continue if the resource is a child of a DPUDeployment and the matchLabels are nil.
		if showDPUDeployment && skipFunc != nil && skipFunc(dpuService.GetLabels()) {
			continue
		}

		dpuService.TypeMeta = metav1.TypeMeta{
			Kind:       dpuservicev1.DPUServiceKind,
			APIVersion: dpuservicev1.GroupVersion.String(),
		}
		addToTree = append(addToTree, &dpuService)

		// Return early if we should not expand DPUServices.
		if meta.IsStatusConditionTrue(dpuService.GetConditions(), string(conditions.TypeReady)) && !isObjDebug(&dpuService, o.opts.ExpandResources) {
			continue
		}
		if err := addArgoApplication(ctx, o, dpuService); err != nil {
			return fmt.Errorf("get application information: %w", err)
		}
	}

	o.tree.AddMultipleWithHeader(root, addToTree, "DPUServices", GroupingObject(true))
	return nil
}

func addArgoApplication(ctx context.Context, o objectScope, dpuService dpuservicev1.DPUService) error {
	if !showResource(o.opts, application.ApplicationKind) {
		return nil
	}

	applications := argov1.ApplicationList{}
	if err := o.client.List(ctx, &applications, dpuService.MatchLabels()); err != nil {
		return err
	}
	for _, appObj := range applications.Items {
		virtApp := VirtualObjectForVisualization(&appObj, application.ApplicationKind)
		conditions := argoStatusResourcesToConditions(appObj.Status)
		// The conditions are not part of the ArgoCD Application object.
		// We need this workaround to be able to add conditions to the tree.
		virtApp.Object["status"] = map[string]interface{}{
			"conditions": conditions,
		}
		o.tree.Add(dpuService.DeepCopy(), virtApp)
	}
	return nil
}

// argoStatusResourcesToConditions converts the argo status resources to metav1 conditions.
func argoStatusResourcesToConditions(status argov1.ApplicationStatus) []metav1.Condition {
	conds := []metav1.Condition{}
	lastTransitionTime := status.ReconciledAt
	if lastTransitionTime == nil {
		lastTransitionTime = &metav1.Time{Time: time.Now()}
	}

	// Add ArgoCD's own conditions
	notReadyConditions := make([]string, 0, len(status.Conditions))
	for _, c := range status.Conditions {
		// ArgoCD conditions only have Type, Message, and LastTransitionTime
		// We'll set Status to False since any condition indicates a problem
		// and use the Type as the Reason
		conds = append(conds, metav1.Condition{
			Type:               c.Type,
			Status:             metav1.ConditionFalse,
			LastTransitionTime: *lastTransitionTime,
			Reason:             c.Type,
			Message:            c.Message,
		})
		notReadyConditions = append(notReadyConditions, c.Type)
	}

	// Add resource conditions
	for _, c := range status.Resources {
		if !isWorkloadKind(c.Kind) {
			continue
		}
		var cStatus, message string
		if c.Health != nil {
			cStatus = string(c.Health.Status)
			message = c.Health.Message
		}
		conds = append(conds, metav1.Condition{
			Type:               fmt.Sprintf("%s/%s", c.Kind, c.Name),
			Status:             metav1.ConditionStatus(c.Status),
			LastTransitionTime: *lastTransitionTime,
			Reason:             cStatus,
			Message:            message,
		})
	}

	// Add ready condition - false if there are any conditions or if health status is not healthy
	cond := metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionTrue,
		LastTransitionTime: *lastTransitionTime,
		Reason:             "Success",
	}
	if status.Health.Status != argohealth.HealthStatusHealthy || len(status.Conditions) > 0 {
		cond.Status = metav1.ConditionFalse
		cond.Reason = string(status.Health.Status)
		if len(status.Conditions) > 0 {
			cond.Message = conditions.ReadyConditionMessage(conditions.MessageNotReady, notReadyConditions)
		}
	}
	conds = append(conds, cond)
	return conds
}

func addDPUServiceChains(ctx context.Context, o objectScope, root client.Object, matchLabels client.MatchingLabels, skipFunc func(map[string]string) bool) error {
	return addResourceByGVK(ctx, o, root, dpuservicev1.DPUServiceChainGroupVersionKind, matchLabels, skipFunc)
}

func addDPUServiceInterfaces(ctx context.Context, o objectScope, root client.Object, matchLabels client.MatchingLabels, skipFunc func(map[string]string) bool) error {
	return addResourceByGVK(ctx, o, root, dpuservicev1.DPUServiceInterfaceGroupVersionKind, matchLabels, skipFunc)
}

func addDPUServiceIPAMs(ctx context.Context, o objectScope, root client.Object, matchLabels client.MatchingLabels, skipFunc func(map[string]string) bool) error {
	return addResourceByGVK(ctx, o, root, dpuservicev1.DPUServiceIPAMGroupVersionKind, matchLabels, skipFunc)
}

func addDPUServiceCredentialRequests(ctx context.Context, o objectScope, root client.Object, matchLabels client.MatchingLabels, skipFunc func(map[string]string) bool) error {
	return addResourceByGVK(ctx, o, root, dpuservicev1.DPUServiceCredentialRequestGroupVersionKind, matchLabels, skipFunc)
}

func addDPUServiceNADs(ctx context.Context, o objectScope, root client.Object, matchLabels client.MatchingLabels, skipFunc func(map[string]string) bool) error {
	return addResourceByGVK(ctx, o, root, dpuservicev1.DPUServiceNADGroupVersionKind, matchLabels, skipFunc)
}

func addResourceByGVK(ctx context.Context, o objectScope, root client.Object, gvk schema.GroupVersionKind, matchLabels client.MatchingLabels, skipFunc func(map[string]string) bool) error {
	if !showResource(o.opts, gvk.Kind) {
		return nil
	}

	resourceList := &unstructured.UnstructuredList{}
	resourceList.SetGroupVersionKind(gvk)
	if err := o.client.List(ctx, resourceList, matchLabels); err != nil {
		return err
	}

	addToTree := []client.Object{}
	for _, resource := range resourceList.Items {
		if skipFunc != nil && skipFunc(resource.GetLabels()) {
			continue
		}
		addToTree = append(addToTree, &resource)
	}

	o.tree.AddMultipleWithHeader(root, addToTree, gvk.Kind, GroupingObject(true))
	return nil
}

func addDPUServiceTemplate(ctx context.Context, o objectScope, root client.Object, nsn types.NamespacedName) error {
	return addResourceByGVKAndNSN(ctx, o, root, dpuservicev1.DPUServiceTemplateGroupVersionKind, nsn)
}

func addResourceByGVKAndNSN(ctx context.Context, o objectScope, root client.Object, gvk schema.GroupVersionKind, nsn types.NamespacedName) error {
	if !showResource(o.opts, gvk.Kind) {
		return nil
	}

	resource := &unstructured.Unstructured{}
	resource.SetGroupVersionKind(gvk)
	resource.SetNamespace(nsn.Namespace)
	resource.SetName(nsn.Name)

	if err := o.client.Get(ctx, nsn, resource); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}

	o.tree.Add(root, resource)
	return nil
}

func addDPUDeployments(ctx context.Context, o objectScope, root client.Object) error {
	if !showResource(o.opts, dpuservicev1.DPUDeploymentKind) {
		return nil
	}

	// Override the ShowResources option to show all the resources recursively.
	o.opts.ShowChildResources = true

	dpuDeploymentsList := &dpuservicev1.DPUDeploymentList{}
	if err := o.client.List(ctx, dpuDeploymentsList); err != nil {
		return err
	}
	if len(dpuDeploymentsList.Items) == 0 {
		return nil
	}

	addToTree := []client.Object{}
	for _, dpuDeployment := range dpuDeploymentsList.Items {
		dpuDeployment.TypeMeta = metav1.TypeMeta{
			Kind:       dpuservicev1.DPUDeploymentKind,
			APIVersion: dpuservicev1.GroupVersion.String(),
		}

		// If it is requested to show all the conditions for the root, add
		// the ShowObjectConditionsAnnotation to signal this to the presentation layer.
		if isObjDebug(root, o.opts.ShowOtherConditions) {
			addAnnotation(root, ShowObjectConditionsAnnotation, "True")
		}

		addToTree = append(addToTree, &dpuDeployment)
		parentDPUName := fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName())

		if err := addDPUSets(ctx, o, &dpuDeployment, client.MatchingLabels{
			dpuservicev1.ParentDPUDeploymentNameLabel: parentDPUName,
		}, nil); err != nil {
			return err
		}

		if err := addDPUServiceChains(ctx, o, &dpuDeployment, client.MatchingLabels{
			dpuservicev1.ParentDPUDeploymentNameLabel: parentDPUName,
		}, nil); err != nil {
			return err
		}

		if err := addDPUServiceInterfaces(ctx, o, &dpuDeployment, client.MatchingLabels{
			dpuservicev1.ParentDPUDeploymentNameLabel: parentDPUName,
		}, nil); err != nil {
			return err
		}

		servicesObj := VirtualObject("", "Services", "Services")
		o.tree.Add(&dpuDeployment, servicesObj)

		templatesObj := VirtualObject("", "DPUServiceTemplates", "DPUServiceTemplates")
		o.tree.Add(servicesObj, templatesObj)
		for _, svc := range dpuDeployment.Spec.Services {
			if err := addDPUServiceTemplate(ctx, o, templatesObj, types.NamespacedName{Namespace: dpuDeployment.GetNamespace(), Name: svc.ServiceTemplate}); err != nil {
				return err
			}
		}

		if err := addDPUServices(ctx, o, servicesObj, client.MatchingLabels{
			dpuservicev1.ParentDPUDeploymentNameLabel: parentDPUName,
		}, nil); err != nil {
			return err
		}
	}

	o.tree.AddMultipleWithHeader(root, addToTree, "DPUDeployments", GroupingObject(true))
	return nil
}

// addDPUVolumes adds DPUVolumes to the tree.
func addDPUVolumes(ctx context.Context, o objectScope, root client.Object, matchLabels client.MatchingLabels, skipFunc func(map[string]string) bool) error {
	return addResourceByGVK(ctx, o, root, storagev1.DPUVolumeGroupVersionKind, matchLabels, skipFunc)
}

// addDPUVolumeAttachments adds DPUVolumeAttachments to the tree.
func addDPUVolumeAttachments(ctx context.Context, o objectScope, root client.Object, matchLabels client.MatchingLabels, skipFunc func(map[string]string) bool) error {
	return addResourceByGVK(ctx, o, root, storagev1.DPUVolumeAttachmentGroupVersionKind, matchLabels, skipFunc)
}

// addDPUStoragePolicies adds DPUStoragePolicies to the tree.
func addDPUStoragePolicies(ctx context.Context, o objectScope, root client.Object, matchLabels client.MatchingLabels, skipFunc func(map[string]string) bool) error {
	return addResourceByGVK(ctx, o, root, storagev1.DPUStoragePolicyGroupVersionKind, matchLabels, skipFunc)
}

// addDPUStorageVendors adds DPUStorageVendors to the tree.
func addDPUStorageVendors(ctx context.Context, o objectScope, root client.Object, matchLabels client.MatchingLabels, skipFunc func(map[string]string) bool) error {
	return addResourceByGVK(ctx, o, root, storagev1.DPUStorageVendorGroupVersionKind, matchLabels, skipFunc)
}

// addDPUNodesForDPUSet adds DPUNodes (and their children) that belong to a DPUSet.
func addDPUNodesForDPUSet(ctx context.Context, o objectScope, dpuSet *provisioningv1.DPUSet) error {
	if !showResource(o.opts, provisioningv1.DPUNodeKind) {
		return nil
	}

	// Get all DPUs for this DPUSet to find their DPUNodes
	dpuList := &provisioningv1.DPUList{}
	if err := o.client.List(ctx, dpuList, client.MatchingLabels{
		util.DPUSetNameLabel:      dpuSet.Name,
		util.DPUSetNamespaceLabel: dpuSet.Namespace,
	}); err != nil {
		return err
	}

	// Collect unique DPUNode names from DPUs
	dpuNodeNames := make(map[string]bool)
	for _, dpu := range dpuList.Items {
		if dpu.Spec.DPUNodeName != "" {
			dpuNodeNames[dpu.Spec.DPUNodeName] = true
		}
	}

	if len(dpuNodeNames) == 0 {
		return nil
	}

	dpuNodesToAdd := []client.Object{}
	for nodeName := range dpuNodeNames {
		dpuNode := &provisioningv1.DPUNode{}
		if err := o.client.Get(ctx, client.ObjectKey{
			Namespace: dpuSet.Namespace,
			Name:      nodeName,
		}, dpuNode); err != nil {
			if !apierrors.IsNotFound(err) {
				return err
			}
			continue
		}

		// Create a COPY of the DPUNode so each DPUSet has its own instance with unique UID in the tree
		// This prevents children from one DPUSet appearing under the same node in another DPUSet
		dpuNodeCopy := dpuNode.DeepCopy()
		dpuNodeCopy.TypeMeta = metav1.TypeMeta{
			Kind:       provisioningv1.DPUNodeKind,
			APIVersion: provisioningv1.GroupVersion.String(),
		}
		// Generate a new UID to make this a distinct instance in the tree
		// Format: original-uid_dpuset-namespace_dpuset-name to make it unique per DPUSet context
		newUID := fmt.Sprintf("%s_%s_%s", dpuNode.GetUID(), dpuSet.GetNamespace(), dpuSet.GetName())
		dpuNodeCopy.SetUID(types.UID(newUID))

		// Add the DPUNode copy to the tree under the DPUNodes header
		dpuNodesToAdd = append(dpuNodesToAdd, dpuNodeCopy)

		// Add DPUDevices for this DPUNode (use the copy so children are added to the right instance)
		if err := addDPUDevicesForNode(ctx, o, dpuNodeCopy, dpuList.Items); err != nil {
			return err
		}

		// Add DPUNodeMaintenances for this DPUNode, filtered by DPUSet context
		if err := addDPUNodeMaintenancesForNode(ctx, o, dpuNodeCopy, dpuSet, dpuList.Items); err != nil {
			return err
		}
	}

	if len(dpuNodesToAdd) > 0 {
		o.tree.AddMultipleWithHeader(dpuSet, dpuNodesToAdd, "DPUNodes", GroupingObject(true))
	}

	return nil
}

// addDPUDevicesForNode adds DPUDevices that are referenced by DPUs on a specific node.
func addDPUDevicesForNode(ctx context.Context, o objectScope, dpuNode *provisioningv1.DPUNode, dpuList []provisioningv1.DPU) error {
	if !showResource(o.opts, provisioningv1.DPUDeviceKind) {
		return nil
	}

	// Collect DPUDevice names from DPUs on this node
	dpuDeviceNames := make(map[string]bool)
	for _, dpu := range dpuList {
		if dpu.Spec.DPUNodeName == dpuNode.Name && dpu.Spec.DPUDeviceName != "" {
			dpuDeviceNames[dpu.Spec.DPUDeviceName] = true
		}
	}

	if len(dpuDeviceNames) == 0 {
		return nil
	}

	// Fetch and add DPUDevices
	dpuDevicesToAdd := []client.Object{}
	for deviceName := range dpuDeviceNames {
		dpuDevice := &provisioningv1.DPUDevice{}
		if err := o.client.Get(ctx, client.ObjectKey{
			Namespace: dpuNode.Namespace,
			Name:      deviceName,
		}, dpuDevice); err != nil {
			if !apierrors.IsNotFound(err) {
				return err
			}
			continue
		}

		dpuDevice.TypeMeta = metav1.TypeMeta{
			Kind:       provisioningv1.DPUDeviceKind,
			APIVersion: provisioningv1.GroupVersion.String(),
		}
		dpuDevicesToAdd = append(dpuDevicesToAdd, dpuDevice)
	}

	if len(dpuDevicesToAdd) > 0 {
		o.tree.AddMultipleWithHeader(dpuNode, dpuDevicesToAdd, "DPUDevices", GroupingObject(true))
	}

	return nil
}

// addDPUNodeMaintenancesForNode adds DPUNodeMaintenances that target a specific DPUNode.
// It filters requestors to only show those relevant to the given DPUSet context.
func addDPUNodeMaintenancesForNode(ctx context.Context, o objectScope, dpuNode *provisioningv1.DPUNode, dpuSet *provisioningv1.DPUSet, dpusInSet []provisioningv1.DPU) error {
	if !showResource(o.opts, provisioningv1.DPUNodeMaintenanceKind) {
		return nil
	}

	dpuNodeMaintenanceList := &provisioningv1.DPUNodeMaintenanceList{}
	if err := o.client.List(ctx, dpuNodeMaintenanceList, client.InNamespace(dpuNode.Namespace)); err != nil {
		return err
	}

	// Build a set of DPU names in this DPUSet
	dpuNamesInSet := make(map[string]bool)
	for _, dpu := range dpusInSet {
		dpuNamesInSet[dpu.Name] = true
	}

	// Get the parent DPUDeployment label from the DPUSet (if it exists)
	// The label value format is: namespace_dpudeployment
	parentDPUDeploymentPrefix := ""
	if dpuSet.Labels != nil {
		// ParentDPUDeploymentNameLabel = "svc.dpu.nvidia.com/owned-by-dpudeployment"
		if parentLabel, ok := dpuSet.Labels[dpuservicev1.ParentDPUDeploymentNameLabel]; ok {
			parentDPUDeploymentPrefix = parentLabel
		}
	}

	// Filter for maintenances targeting this node
	addToTree := []client.Object{}
	for _, dpuNodeMaintenance := range dpuNodeMaintenanceList.Items {
		if dpuNodeMaintenance.Spec.DPUNodeName != dpuNode.Name {
			continue
		}

		// Create a COPY of the maintenance object so we don't modify the original
		// (same DPUNode can be in multiple DPUSets with different filtered requestors)
		maintenanceCopy := dpuNodeMaintenance.DeepCopy()
		maintenanceCopy.TypeMeta = metav1.TypeMeta{
			Kind:       provisioningv1.DPUNodeMaintenanceKind,
			APIVersion: provisioningv1.GroupVersion.String(),
		}
		// Generate a new UID to make this a distinct instance in the tree
		// Format: original-uid_dpuset-namespace_dpuset-name to make it unique per DPUSet context
		newUID := fmt.Sprintf("%s_%s_%s", dpuNodeMaintenance.GetUID(), dpuSet.GetNamespace(), dpuSet.GetName())
		maintenanceCopy.SetUID(types.UID(newUID))

		// Filter requestors to only show those relevant to this DPUSet
		relevantRequestors := filterRequestorsForDPUSet(dpuNodeMaintenance.Spec.Requestor, parentDPUDeploymentPrefix, dpuNamesInSet)

		// Skip this maintenance if no relevant requestors for this DPUSet
		if len(relevantRequestors) == 0 {
			maintenanceCopy.Status.Conditions = []metav1.Condition{}
			conditions.AddTrue(maintenanceCopy, conditions.TypeReady)
			addToTree = append(addToTree, maintenanceCopy)
			continue
		}

		// Create fake conditions for each relevant requestor
		// Start with empty conditions - we only want to show conditions for relevant requestors
		conds := []metav1.Condition{}

		for _, requestor := range relevantRequestors {
			// Parse requestor name: if it's <namespace>_<dpudeployment>_<object name> format it nicely
			var condType, message string
			parts := strings.Split(requestor, "_")
			if len(parts) >= 3 {
				// Format: namespace_dpudeployment_objectname (DPUService/DPUServiceChain requestor)
				condType = fmt.Sprintf("Requestor/%s/%s/%s", parts[0], parts[1], strings.Join(parts[2:], "_"))
				message = fmt.Sprintf("Maintenance requested by %s/%s", parts[0], strings.Join(parts[2:], "_"))
			} else {
				// Treat as DPU name
				condType = fmt.Sprintf("Requestor/DPU/%s", requestor)
				message = fmt.Sprintf("Maintenance requested by DPU %s", requestor)
			}

			// Use the creation timestamp for the condition age
			newestLastTransitionTime := maintenanceCopy.ObjectMeta.GetCreationTimestamp()

			conds = append(conds, metav1.Condition{
				Type:               condType,
				Status:             metav1.ConditionFalse,
				LastTransitionTime: newestLastTransitionTime,
				Reason:             "MaintenanceInProgress",
				Message:            message,
			})
		}
		maintenanceCopy.SetConditions(conds)
		addToTree = append(addToTree, maintenanceCopy)
	}

	for _, dpuNodeMaintenance := range addToTree {
		o.tree.Add(dpuNode, dpuNodeMaintenance)
	}

	return nil
}

// filterRequestorsForDPUSet filters requestors to only show those relevant to a specific DPUSet.
// It returns requestors that either:
// 1. Match DPU names in the DPUSet (for DPU requestors)
// 2. Start with the parent DPUDeployment prefix (for DPUService/DPUServiceChain requestors)
func filterRequestorsForDPUSet(requestors []string, parentDPUDeploymentPrefix string, dpuNamesInSet map[string]bool) []string {
	var relevantRequestors []string
	for _, requestor := range requestors {
		parts := strings.Split(requestor, "_")
		if len(parts) >= 3 {
			// This is a DPUService/DPUServiceChain requestor: namespace_dpudeployment_objectname
			// Check if it matches the parent DPUDeployment
			// Format: dpf-operator-system_ovn-hbn_dts-wbwp7
			requestorPrefix := fmt.Sprintf("%s_%s", parts[0], parts[1])

			// If no parent prefix (standalone DPUSet), show all requestors
			// Otherwise only show requestors matching this DPUDeployment
			if parentDPUDeploymentPrefix == "" || requestorPrefix == parentDPUDeploymentPrefix {
				relevantRequestors = append(relevantRequestors, requestor)
			}
		} else {
			// This is a DPU requestor - check if it's in our DPUSet
			// If no DPUs in set, it means we're showing a standalone DPUSet, so include all
			if len(dpuNamesInSet) == 0 || dpuNamesInSet[requestor] {
				relevantRequestors = append(relevantRequestors, requestor)
			}
		}
	}
	return relevantRequestors
}
