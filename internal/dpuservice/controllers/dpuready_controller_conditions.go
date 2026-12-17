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

//nolint:dupl
package controllers

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	sfcsetcontroller "github.com/nvidia/doca-platform/internal/servicechainset/controllers"
	"github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/pkg/conditions"

	"github.com/fluxcd/pkg/runtime/patch"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// maxUnreadyItemsInMessage is the maximum number of unready items (pods, interfaces, chains) to include
	// in a condition message before truncating with "... (X more)"
	maxUnreadyItemsInMessage = 5

	// stateDeletion indicates the DPU or its node is being actively deleted.
	stateDeletion = "deletion"
	// statePending indicates the node has not yet joined the cluster (normal provisioning flow).
	statePending = "pending"
	// stateMissing indicates the node was deleted after having joined the cluster (error condition).
	stateMissing = "missing"
	// stateProvisioning indicates the DPU has not reached a phase where operational state is meaningful.
	stateProvisioning = "provisioning"
	// stateError indicates the DPU is in the terminal Error phase, its operational state is not assessed.
	stateError = "error"
)

// operationalConditionsApply reports whether operational conditions are evaluated in the given DPU phase.
// Earlier phases (including reboots and reprovisioning) may still see a stale Node in the DPU cluster.
func operationalConditionsApply(phase provisioningv1.DPUPhase) bool {
	switch phase {
	case provisioningv1.DPUServiceReadiness,
		provisioningv1.DPUNodeEffectRemoval,
		provisioningv1.DPUReady:
		return true
	default:
		return false
	}
}

func (r *DPUReadyReconciler) reconcileDPUOperationalConditions(ctx context.Context, scope *reconcileScope) error {
	log := ctrllog.FromContext(ctx)

	var errs []error
	for _, dpu := range scope.dpus {
		// Fetch common cluster data once
		dpuClusterClient, node, err := r.getDPUClusterData(ctx, dpu)
		if err != nil {
			errs = append(errs, fmt.Errorf("fetch cluster data for DPU %s: %w", dpu.Name, err))
			continue
		}

		var operationalConditions []metav1.Condition
		// Check if DPU or Node is being deleted
		dpuBeingDeleted := !dpu.DeletionTimestamp.IsZero()
		nodeBeingDeleted := node != nil && !node.DeletionTimestamp.IsZero()
		dpuIsReady := dpu.Status.Phase == provisioningv1.DPUReady

		if dpuBeingDeleted || nodeBeingDeleted {
			// Set operational conditions to Unknown during deletion
			operationalConditions = setAllOperationalConditions(stateDeletion)
		} else if dpu.Status.Phase == provisioningv1.DPUError {
			// A node left over from before the failure must not make a failed DPU look ready
			operationalConditions = setAllOperationalConditions(stateError)
		} else if node == nil {
			if dpuIsReady {
				// Node was deleted after joining - error condition
				operationalConditions = setAllOperationalConditions(stateMissing)
			} else {
				// Node hasn't joined yet - normal provisioning
				operationalConditions = setAllOperationalConditions(statePending)
			}
		} else if !operationalConditionsApply(dpu.Status.Phase) {
			// The Node may be left over from before a reboot or reprovision, its state is not trustworthy yet
			operationalConditions = setAllOperationalConditions(stateProvisioning)
		} else {
			// Normal case: node exists and is not being deleted
			operationalConditions, err = r.aggregateOperationalConditions(ctx, dpuClusterClient, node, dpu, scope.dpuServiceList)
			if err != nil {
				log.Error(err, "Errors during condition aggregation, some conditions set to Unknown", "dpu", dpu.Name)
				errs = append(errs, fmt.Errorf("aggregate operational conditions for DPU %s: %w", dpu.Name, err))
			}
		}

		// Always update conditions, even if there were errors during aggregation
		if err := r.updateDPUOperationalConditions(ctx, dpu, operationalConditions); err != nil {
			errs = append(errs, fmt.Errorf("update operational conditions for DPU %s: %w", dpu.Name, err))
			continue
		}

		log.V(1).Info("Successfully updated operational conditions", "dpu", dpu.Name)
	}
	return kerrors.NewAggregate(errs)
}

type operationalConditionSpec struct {
	status   metav1.ConditionStatus
	reason   string
	messages map[string]string
}

var operationalConditionTypes = []string{
	string(provisioningv1.DPUOperationalCondNodeProblemsReady),
	string(provisioningv1.DPUOperationalCondDPUServiceCriticalPodsReady),
	string(provisioningv1.DPUOperationalCondDPUServiceNonCriticalPodsReady),
	string(provisioningv1.DPUOperationalCondDPUServiceInterfacesReady),
	string(provisioningv1.DPUOperationalCondDPUServiceChainsReady),
	string(provisioningv1.DPUOperationalCondReady),
}

var operationalConditionSpecs = map[string]operationalConditionSpec{
	stateDeletion: {
		status: metav1.ConditionUnknown,
		reason: string(conditions.ReasonAwaitingDeletion),
		messages: map[string]string{
			string(provisioningv1.DPUOperationalCondNodeProblemsReady):              "Cannot assess node health: node is being deleted",
			string(provisioningv1.DPUOperationalCondDPUServiceCriticalPodsReady):    "Cannot assess critical pods: node is being deleted",
			string(provisioningv1.DPUOperationalCondDPUServiceNonCriticalPodsReady): "Cannot assess non-critical pods: node is being deleted",
			string(provisioningv1.DPUOperationalCondDPUServiceInterfacesReady):      "Cannot assess service interfaces: node is being deleted",
			string(provisioningv1.DPUOperationalCondDPUServiceChainsReady):          "Cannot assess service chains: node is being deleted",
			string(provisioningv1.DPUOperationalCondReady):                          "Cannot assess operational readiness: node is being deleted",
		},
	},
	statePending: {
		status: metav1.ConditionUnknown,
		reason: string(conditions.ReasonPending),
		messages: map[string]string{
			string(provisioningv1.DPUOperationalCondNodeProblemsReady):              "Node has not joined the cluster yet",
			string(provisioningv1.DPUOperationalCondDPUServiceCriticalPodsReady):    "Waiting for node to join before assessing critical pods",
			string(provisioningv1.DPUOperationalCondDPUServiceNonCriticalPodsReady): "Waiting for node to join before assessing non-critical pods",
			string(provisioningv1.DPUOperationalCondDPUServiceInterfacesReady):      "Waiting for node to join before assessing service interfaces",
			string(provisioningv1.DPUOperationalCondDPUServiceChainsReady):          "Waiting for node to join before assessing service chains",
			string(provisioningv1.DPUOperationalCondReady):                          "Waiting for node to join the cluster",
		},
	},
	stateProvisioning: {
		status: metav1.ConditionUnknown,
		reason: string(conditions.ReasonPending),
		messages: map[string]string{
			string(provisioningv1.DPUOperationalCondNodeProblemsReady):              "Waiting for DPU provisioning to finish before assessing node health",
			string(provisioningv1.DPUOperationalCondDPUServiceCriticalPodsReady):    "Waiting for DPU provisioning to finish before assessing critical pods",
			string(provisioningv1.DPUOperationalCondDPUServiceNonCriticalPodsReady): "Waiting for DPU provisioning to finish before assessing non-critical pods",
			string(provisioningv1.DPUOperationalCondDPUServiceInterfacesReady):      "Waiting for DPU provisioning to finish before assessing service interfaces",
			string(provisioningv1.DPUOperationalCondDPUServiceChainsReady):          "Waiting for DPU provisioning to finish before assessing service chains",
			string(provisioningv1.DPUOperationalCondReady):                          "Waiting for DPU provisioning to finish",
		},
	},
	stateError: {
		status: metav1.ConditionFalse,
		reason: string(conditions.ReasonError),
		messages: map[string]string{
			string(provisioningv1.DPUOperationalCondNodeProblemsReady):              "Node health not assessed: DPU is in Error phase",
			string(provisioningv1.DPUOperationalCondDPUServiceCriticalPodsReady):    "Critical pods not assessed: DPU is in Error phase",
			string(provisioningv1.DPUOperationalCondDPUServiceNonCriticalPodsReady): "Non-critical pods not assessed: DPU is in Error phase",
			string(provisioningv1.DPUOperationalCondDPUServiceInterfacesReady):      "Service interfaces not assessed: DPU is in Error phase",
			string(provisioningv1.DPUOperationalCondDPUServiceChainsReady):          "Service chains not assessed: DPU is in Error phase",
			string(provisioningv1.DPUOperationalCondReady):                          "DPU is in Error phase",
		},
	},
	stateMissing: {
		status: metav1.ConditionFalse,
		reason: string(conditions.ReasonError),
		messages: map[string]string{
			string(provisioningv1.DPUOperationalCondNodeProblemsReady):              "Cannot assess node health: node is missing from cluster",
			string(provisioningv1.DPUOperationalCondDPUServiceCriticalPodsReady):    "Cannot assess critical pods: node is missing from cluster",
			string(provisioningv1.DPUOperationalCondDPUServiceNonCriticalPodsReady): "Cannot assess non-critical pods: node is missing from cluster",
			string(provisioningv1.DPUOperationalCondDPUServiceInterfacesReady):      "Cannot assess service interfaces: node is missing from cluster",
			string(provisioningv1.DPUOperationalCondDPUServiceChainsReady):          "Cannot assess service chains: node is missing from cluster",
			string(provisioningv1.DPUOperationalCondReady):                          "Node is missing from cluster",
		},
	},
}

// setAllOperationalConditions creates all operational conditions with the specified state.
func setAllOperationalConditions(state string) []metav1.Condition {
	spec, ok := operationalConditionSpecs[state]
	if !ok {
		return nil
	}

	conds := make([]metav1.Condition, 0, len(operationalConditionTypes))
	for _, condType := range operationalConditionTypes {
		conds = append(conds, conditions.NewCondition(
			condType,
			spec.reason,
			spec.messages[condType],
			spec.status,
		))
	}

	return conds
}

func (r *DPUReadyReconciler) aggregateOperationalConditions(ctx context.Context, dpuClusterClient client.Client, node *corev1.Node, dpu provisioningv1.DPU, dpuServiceList *dpuservicev1.DPUServiceList) ([]metav1.Condition, error) {
	// 1. Node Problems condition from node-problem-detector
	nodeProblemsCondition := r.aggregateNodeProblemsCondition(node)
	result := []metav1.Condition{nodeProblemsCondition}

	var errs []error
	// 2. & 3. DPU Service Pods conditions (critical and non-critical) - fetch pods once
	criticalPodsCondition, nonCriticalPodsCondition, err := r.aggregateDPUServicePodsConditions(ctx, dpu, node, dpuServiceList, dpuClusterClient)
	if err != nil {
		errs = append(errs, fmt.Errorf("aggregate DPUService Pods conditions: %w", err))
		// Set both pod conditions to Unknown
		criticalPodsCondition = conditions.NewUnknownCondition(
			string(provisioningv1.DPUOperationalCondDPUServiceCriticalPodsReady),
			string(conditions.ReasonError),
			"Failed to list or aggregate DPU service pods",
		)
		nonCriticalPodsCondition = conditions.NewUnknownCondition(
			string(provisioningv1.DPUOperationalCondDPUServiceNonCriticalPodsReady),
			string(conditions.ReasonError),
			"Failed to list or aggregate DPUServices or Pods",
		)
	}
	result = append(result, criticalPodsCondition, nonCriticalPodsCondition)

	// 4. DPU Service Interfaces condition
	interfacesCondition, err := r.aggregateDPUServiceInterfacesCondition(ctx, dpuClusterClient, dpu, node)
	if err != nil {
		errs = append(errs, fmt.Errorf("aggregate DPUServiceInterfaces condition: %w", err))
		// Set interfaces condition to Unknown
		interfacesCondition = conditions.NewUnknownCondition(
			string(provisioningv1.DPUOperationalCondDPUServiceInterfacesReady),
			string(conditions.ReasonError),
			"Failed to list or aggregate ServiceInterfaces",
		)
	}
	result = append(result, interfacesCondition)

	// 5. DPU Service Chains condition
	chainsCondition, err := r.aggregateDPUServiceChainsCondition(ctx, dpuClusterClient, dpu, node)
	if err != nil {
		errs = append(errs, fmt.Errorf("aggregate DPUServiceChains condition: %w", err))
		// Set chains condition to Unknown
		chainsCondition = conditions.NewUnknownCondition(
			string(provisioningv1.DPUOperationalCondDPUServiceChainsReady),
			string(conditions.ReasonError),
			"Failed to list or aggregate ServiceChains",
		)
	}
	result = append(result, chainsCondition)

	// 6. Summary OperationalReady condition - aggregate all conditions
	summaryCondition := r.aggregateOperationalReadySummary(result)
	result = append([]metav1.Condition{summaryCondition}, result...)

	return result, kerrors.NewAggregate(errs)
}

// getDPUClusterData fetches commonly used data from the DPU cluster once
func (r *DPUReadyReconciler) getDPUClusterData(ctx context.Context, dpu provisioningv1.DPU) (client.Client, *corev1.Node, error) {
	clusterKey := client.ObjectKey{
		Namespace: dpu.Spec.Cluster.Namespace,
		Name:      dpu.Spec.Cluster.Name,
	}
	dpuClusterClient, err := r.RemoteCache.GetClient(clusterKey)
	if err != nil {
		return nil, nil, fmt.Errorf("could not get cached client for dpucluster: %w", err)
	}

	node := &corev1.Node{}
	if err := dpuClusterClient.Get(ctx, types.NamespacedName{Name: dpu.Name}, node); err != nil {
		if apierrors.IsNotFound(err) {
			return dpuClusterClient, nil, nil
		}
		return nil, nil, fmt.Errorf("failed to get the dpu node %s: %w", dpu.Name, err)
	}

	return dpuClusterClient, node, nil
}

// aggregateOperationalReadySummary creates a summary condition based on all operational conditions
func (r *DPUReadyReconciler) aggregateOperationalReadySummary(operationalConditions []metav1.Condition) metav1.Condition {
	condType := string(provisioningv1.DPUOperationalCondReady)

	var notReadyConditions []string
	var unknownConditions []string

	for _, cond := range operationalConditions {
		switch cond.Status {
		case metav1.ConditionFalse:
			notReadyConditions = append(notReadyConditions, cond.Type)
		case metav1.ConditionUnknown:
			unknownConditions = append(unknownConditions, cond.Type)
		}
	}

	reason := "AllReady"
	message := "All operational conditions are ready"
	status := metav1.ConditionTrue

	switch {
	case len(notReadyConditions) > 0 && len(unknownConditions) > 0:
		reason = "NotReadyAndUnknown"
		message = fmt.Sprintf("Not ready conditions: %s, Unknown conditions: %s", strings.Join(notReadyConditions, ", "), strings.Join(unknownConditions, ", "))
		status = metav1.ConditionFalse
	case len(notReadyConditions) > 0:
		reason = "NotReady"
		message = fmt.Sprintf("Not ready conditions: %s", strings.Join(notReadyConditions, ", "))
		status = metav1.ConditionFalse
	case len(unknownConditions) > 0:
		reason = "Unknown"
		message = fmt.Sprintf("Unknown conditions: %s", strings.Join(unknownConditions, ", "))
		status = metav1.ConditionUnknown
	}
	return conditions.NewCondition(condType, reason, message, status)
}

func (r *DPUReadyReconciler) aggregateNodeProblemsCondition(node *corev1.Node) metav1.Condition {
	expectedConditions := provisioningv1.GetNodeProblemDetectorConditions()
	nodeConditionsMap := make(map[string]corev1.NodeCondition, len(node.Status.Conditions))
	for _, condition := range node.Status.Conditions {
		nodeConditionsMap[string(condition.Type)] = condition
	}

	problematicConditions := []string{}
	for _, expectedType := range expectedConditions {
		condition, exists := nodeConditionsMap[expectedType]
		// Following Kubernetes Node convention: False means healthy, True means there's a problem
		if condition.Status == corev1.ConditionFalse {
			continue
		}

		reason := condition.Reason
		if !exists {
			reason = "Unknown"
		}
		problematicConditions = append(problematicConditions, fmt.Sprintf("%s=%s", expectedType, reason))
	}

	if len(problematicConditions) > 0 {
		return conditions.NewFalseCondition(
			string(provisioningv1.DPUOperationalCondNodeProblemsReady),
			"NodeProblemDetectorNotReady",
			fmt.Sprintf("Node problems detected (%d/%d Conditions): %s",
				len(expectedConditions)-len(problematicConditions),
				len(expectedConditions),
				strings.Join(problematicConditions, ", "),
			),
		)
	}

	return conditions.NewTrueCondition(
		string(provisioningv1.DPUOperationalCondNodeProblemsReady),
		"NoProblemsDetected",
		fmt.Sprintf("All node health checks passing (%d Conditions)", len(expectedConditions)),
	)
}

// aggregateDPUServicePodsConditions fetches pods once and returns both critical and non-critical conditions
func (r *DPUReadyReconciler) aggregateDPUServicePodsConditions(ctx context.Context, dpu provisioningv1.DPU, node *corev1.Node, dpuServiceList *dpuservicev1.DPUServiceList, dpuClusterClient client.Client) (metav1.Condition, metav1.Condition, error) {
	dpuName := dpu.Name
	// Build service ID criticality map
	serviceIDCriticalityMap := make(map[string]bool, len(dpuServiceList.Items))
	for i := range dpuServiceList.Items {
		dpuService := &dpuServiceList.Items[i]
		if dpuService.Spec.ServiceID != nil {
			_, isCritical := dpuService.Labels[dpuservicev1.DPUServiceCriticalLabelKey]
			serviceIDCriticalityMap[*dpuService.Spec.ServiceID] = isCritical
		}
	}

	// List all pods with service ID label once
	podList := &corev1.PodList{}
	if err := dpuClusterClient.List(ctx, podList,
		client.HasLabels{dpuservicev1.DPFServiceIDLabelKey},
		client.MatchingFields{nodeNameField: dpuName},
	); err != nil {
		return metav1.Condition{}, metav1.Condition{}, fmt.Errorf("failed to list pods: %w", err)
	}

	// Separate pods by criticality in a single pass
	var criticalPodCount, nonCriticalPodCount int
	var criticalNotReadyPods, nonCriticalNotReadyPods []string
	servicesWithPod := make(map[string]struct{}, len(podList.Items))

	for i := range podList.Items {
		pod := &podList.Items[i]
		serviceID := pod.Labels[dpuservicev1.DPFServiceIDLabelKey]
		servicesWithPod[serviceID] = struct{}{}

		podIsCritical, serviceExists := serviceIDCriticalityMap[serviceID]
		if !serviceExists {
			continue
		}

		isReady := isPodRunning(pod)

		if podIsCritical {
			criticalPodCount++
			if !isReady {
				criticalNotReadyPods = append(criticalNotReadyPods, pod.Name)
			}
		} else {
			nonCriticalPodCount++
			if !isReady {
				nonCriticalNotReadyPods = append(nonCriticalNotReadyPods, pod.Name)
			}
		}
	}

	// A critical service that should run on this node but has no pod yet is not ready. Without this,
	// the empty pod list right after the node joins reads as "all pods ready". Non-critical services
	// are not checked, they may legitimately have no pod on this node.
	var dpuCluster *provisioningv1.DPUCluster
	var criticalServicesWithoutPod []string
	for i := range dpuServiceList.Items {
		dpuService := &dpuServiceList.Items[i]
		if _, isCritical := dpuService.Labels[dpuservicev1.DPUServiceCriticalLabelKey]; !isCritical {
			continue
		}
		// Same match as getServicesStatusPerDPU. An empty Status.ServiceID matches no pod, so a service
		// that is not reconciled yet counts as having no pod.
		if _, hasPod := servicesWithPod[dpuService.Status.ServiceID]; hasPod && dpuService.Status.ServiceID != "" {
			continue
		}
		if dpuCluster == nil {
			dpuCluster = &provisioningv1.DPUCluster{}
			key := client.ObjectKey{Namespace: dpu.Spec.Cluster.Namespace, Name: dpu.Spec.Cluster.Name}
			// A missing DPUCluster is an error too, otherwise absent critical services would read as ready.
			if err := r.Client.Get(ctx, key, dpuCluster); err != nil {
				return metav1.Condition{}, metav1.Condition{}, fmt.Errorf("failed to get DPUCluster: %w", err)
			}
		}
		expected, err := dpuServiceExpectedOnNode(dpuService, dpuCluster, node)
		if err != nil {
			return metav1.Condition{}, metav1.Condition{}, fmt.Errorf("failed to evaluate selectors of DPUService %s: %w", dpuService.Name, err)
		}
		if !expected {
			continue
		}
		criticalServicesWithoutPod = append(criticalServicesWithoutPod, dpuService.Name+" (no pod yet)")
	}

	var criticalCondition metav1.Condition
	var nonCriticalCondition metav1.Condition
	// Build critical condition
	if len(criticalNotReadyPods)+len(criticalServicesWithoutPod) > 0 {
		criticalCondition = conditions.NewFalseCondition(
			string(provisioningv1.DPUOperationalCondDPUServiceCriticalPodsReady),
			"PodsNotReady",
			fmt.Sprintf("Critical Pods not ready (%d/%d): %s",
				criticalPodCount-len(criticalNotReadyPods),
				criticalPodCount+len(criticalServicesWithoutPod),
				formatUnreadyItems(slices.Concat(criticalNotReadyPods, criticalServicesWithoutPod))),
		)
	} else {
		criticalCondition = conditions.NewTrueCondition(
			string(provisioningv1.DPUOperationalCondDPUServiceCriticalPodsReady),
			"AllPodsReady",
			fmt.Sprintf("All critical Pods are ready (%d)", criticalPodCount),
		)
	}

	// Build non-critical condition
	if len(nonCriticalNotReadyPods) > 0 {
		nonCriticalCondition = conditions.NewFalseCondition(
			string(provisioningv1.DPUOperationalCondDPUServiceNonCriticalPodsReady),
			"PodsNotReady",
			fmt.Sprintf("Pods not ready (%d/%d): %s",
				nonCriticalPodCount-len(nonCriticalNotReadyPods),
				nonCriticalPodCount,
				formatUnreadyItems(nonCriticalNotReadyPods)),
		)
	} else {
		nonCriticalCondition = conditions.NewTrueCondition(
			string(provisioningv1.DPUOperationalCondDPUServiceNonCriticalPodsReady),
			"AllPodsReady",
			fmt.Sprintf("All Pods are ready (%d)", nonCriticalPodCount),
		)
	}

	return criticalCondition, nonCriticalCondition, nil
}

// dpuServiceExpectedOnNode reports whether the DPUService targets the node's DPUCluster and, when it
// restricts its DaemonSet by node selector, that selector matches the node.
func dpuServiceExpectedOnNode(dpuService *dpuservicev1.DPUService, dpuCluster *provisioningv1.DPUCluster, node *corev1.Node) (bool, error) {
	clusterSelector, err := utils.LabelSelectorAsSelector(dpuService.Spec.DPUClusterSelector)
	if err != nil {
		return false, err
	}
	if !clusterSelector.Matches(labels.Set(dpuCluster.Labels)) {
		return false, nil
	}
	if dpuService.Spec.ServiceDaemonSet == nil {
		return true, nil
	}
	return nodeMatchesNodeSelector(node, dpuService.Spec.ServiceDaemonSet.NodeSelector)
}

// aggregateDPUServiceInterfacesCondition aggregates the interfaces condition.
// It collects readiness from both the legacy ServiceInterface objects and the new
// NodeServiceInterfaces objects, merging them into a single readiness map keyed by
// "<setNamespace>/<setName>".
func (r *DPUReadyReconciler) aggregateDPUServiceInterfacesCondition(ctx context.Context, dpuClusterClient client.Client, dpu provisioningv1.DPU, node *corev1.Node) (metav1.Condition, error) {
	// Get all DPUServiceInterfaces from management cluster
	dpuServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
	if err := r.Client.List(ctx, dpuServiceInterfaceList,
		client.HasLabels{dpuservicev1.ParentDPUDeploymentNameLabel},
	); err != nil {
		return metav1.Condition{}, fmt.Errorf("failed to list DPUServiceInterfaces: %w", err)
	}

	serviceInterfaceReadiness := make(map[string]bool)

	// Legacy path: ServiceInterface objects
	serviceInterfaceList := &dpuservicev1.ServiceInterfaceList{}
	if err := dpuClusterClient.List(ctx, serviceInterfaceList,
		client.MatchingFields{nodeNameField: dpu.Name},
	); err != nil {
		return metav1.Condition{}, fmt.Errorf("failed to list ServiceInterfaces: %w", err)
	}
	for _, si := range serviceInterfaceList.Items {
		setName := si.Labels[sfcsetcontroller.ServiceInterfaceSetNameLabel]
		setNamespace := si.Labels[sfcsetcontroller.ServiceInterfaceSetNamespaceLabel]
		if setName == "" || setNamespace == "" {
			continue
		}
		key := setNamespace + "/" + setName
		serviceInterfaceReadiness[key] = conditions.IsTrue(&si, conditions.TypeReady)
	}

	// NSI path: NodeServiceInterfaces objects
	nsiList := &dpuservicev1.NodeServiceInterfacesList{}
	if err := dpuClusterClient.List(ctx, nsiList,
		client.MatchingFields{nodeNameField: dpu.Name},
	); err != nil {
		return metav1.Condition{}, fmt.Errorf("failed to list NodeServiceInterfaces: %w", err)
	}
	// A node can have several slices per type, an entry counts once, in the copy the NSI controller keeps.
	for nsi, entry := range utils.UniqueNSIEntries(nsiList.Items) {
		// Terminating entries can still carry Ready=True after the hash is
		// restamped for release; they must not keep the interface ready.
		if entry.Terminating {
			continue
		}
		setNamespace, setName := entry.GetNamespacedName()
		if setNamespace == "" || setName == "" {
			continue
		}
		key := setNamespace + "/" + setName
		// Only record a readiness value if this set hasn't already been reported
		// by the legacy path (avoids downgrading a ready=true from a legacy SI).
		if _, alreadySet := serviceInterfaceReadiness[key]; alreadySet {
			continue
		}
		serviceInterfaceReadiness[key] = nsi.IsEntryReady(&entry)
	}

	// Build and return condition
	return buildServiceInterfacesCondition(ctrllog.FromContext(ctx), dpuServiceInterfaceList.Items, serviceInterfaceReadiness, node), nil
}

// aggregateDPUServiceChainsCondition aggregates the chains condition
func (r *DPUReadyReconciler) aggregateDPUServiceChainsCondition(ctx context.Context, dpuClusterClient client.Client, dpu provisioningv1.DPU, node *corev1.Node) (metav1.Condition, error) {
	// Get all DPUServiceChains from management cluster
	dpuServiceChainList := &dpuservicev1.DPUServiceChainList{}
	if err := r.Client.List(ctx, dpuServiceChainList,
		client.HasLabels{dpuservicev1.ParentDPUDeploymentNameLabel},
	); err != nil {
		return metav1.Condition{}, fmt.Errorf("failed to list DPUServiceChains: %w", err)
	}

	// Fetch ServiceChains from DPU cluster
	serviceChainList := &dpuservicev1.ServiceChainList{}
	if err := dpuClusterClient.List(ctx, serviceChainList,
		client.MatchingFields{nodeNameField: dpu.Name},
	); err != nil {
		return metav1.Condition{}, fmt.Errorf("failed to list ServiceChains: %w", err)
	}

	serviceChainReadiness := make(map[string]bool, len(serviceChainList.Items))
	for _, sc := range serviceChainList.Items {
		setName := sc.Labels[sfcsetcontroller.ServiceChainSetNameLabel]
		setNamespace := sc.Labels[sfcsetcontroller.ServiceChainSetNamespaceLabel]
		if setName == "" || setNamespace == "" {
			continue
		}
		key := setNamespace + "/" + setName
		serviceChainReadiness[key] = conditions.IsTrue(&sc, conditions.TypeReady)
	}

	// Build and return condition
	return buildServiceChainsCondition(dpuServiceChainList.Items, serviceChainReadiness, node), nil
}

// buildServiceInterfacesCondition constructs the ServiceInterface condition.
// True: the ServiceInterfaces created by the associated DPUServiceInterface exist and are ready.
// False: the ServiceInterface created by the associated DPUServiceInterface is either absent or not ready on this node.
func buildServiceInterfacesCondition(log logr.Logger, dpuServiceInterfaces []dpuservicev1.DPUServiceInterface, readinessMap map[string]bool, node *corev1.Node) metav1.Condition {
	var notReadyInterfaces []string
	var applicableCount int

	for _, iface := range dpuServiceInterfaces {
		// Check if this interface should be created on this node
		matches, err := nodeMatchesLabelSelector(node, iface.Spec.Template.Spec.NodeSelector)
		if err != nil || !matches {
			log.Error(err, "Failed to evaluate node selector for ServiceInterface, skipping in condition calculation", "interface", iface.Name)
			continue
		}

		applicableCount++

		key := iface.GetNamespace() + "/" + iface.GetName()
		isReady, exists := readinessMap[key]

		if !exists || !isReady {
			notReadyInterfaces = append(notReadyInterfaces, iface.Name)
		}
	}

	condType := string(provisioningv1.DPUOperationalCondDPUServiceInterfacesReady)
	if len(notReadyInterfaces) > 0 {
		return conditions.NewFalseCondition(
			condType,
			"ServiceInterfacesNotReady",
			fmt.Sprintf("ServiceInterfaces not ready (%d/%d): %s",
				applicableCount-len(notReadyInterfaces),
				applicableCount,
				formatUnreadyItems(notReadyInterfaces)),
		)
	}

	return conditions.NewTrueCondition(
		condType,
		"AllServiceInterfacesReady",
		fmt.Sprintf("All ServiceInterfaces are ready (%d)", applicableCount),
	)
}

// buildServiceChainsCondition constructs the ServiceChains condition.
// True: the ServiceChains created by the associated DPUServiceChain exist and are ready.
// False: the ServiceChain created by the associated DPUServiceChain is either absent or not ready on this node.
func buildServiceChainsCondition(dpuServiceChains []dpuservicev1.DPUServiceChain, readinessMap map[string]bool, node *corev1.Node) metav1.Condition {
	var notReadyChains []string
	var applicableCount int

	for _, chain := range dpuServiceChains {
		// Check if this chain should be created on this node
		matches, err := nodeMatchesLabelSelector(node, chain.Spec.Template.Spec.NodeSelector)
		if err != nil || !matches {
			continue
		}

		applicableCount++

		key := chain.GetNamespace() + "/" + chain.GetName()
		isReady, exists := readinessMap[key]

		if !exists || !isReady {
			notReadyChains = append(notReadyChains, chain.Name)
		}
	}

	condType := string(provisioningv1.DPUOperationalCondDPUServiceChainsReady)
	if len(notReadyChains) > 0 {
		return conditions.NewFalseCondition(
			condType,
			"ServiceChainsNotReady",
			fmt.Sprintf("ServiceChains not ready (%d/%d): %s",
				applicableCount-len(notReadyChains),
				applicableCount,
				formatUnreadyItems(notReadyChains)),
		)
	}

	return conditions.NewTrueCondition(
		condType,
		"AllServiceChainsReady",
		fmt.Sprintf("All ServiceChains are ready (%d)", applicableCount),
	)
}

func (r *DPUReadyReconciler) updateDPUOperationalConditions(ctx context.Context, dpu provisioningv1.DPU, operationalConditions []metav1.Condition) error {
	// Get the latest DPU object to avoid conflicts
	latestDPU := &provisioningv1.DPU{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(&dpu), latestDPU); err != nil {
		return fmt.Errorf("failed to get latest DPU: %w", err)
	}

	patcher := patch.NewSerialPatcher(latestDPU, r.Client)
	for _, condition := range operationalConditions {
		meta.SetStatusCondition(&latestDPU.Status.OperationalConditions, condition)
	}

	return patcher.Patch(ctx, latestDPU, patch.WithFieldOwner(dpureadyControllerName))
}

// nodeConditionsEqual compares two slices of node conditions for equality
func nodeConditionsEqual(a, b []corev1.NodeCondition) bool {
	if len(a) != len(b) {
		return false
	}

	aMap := make(map[corev1.NodeConditionType]corev1.NodeCondition)
	for _, cond := range a {
		aMap[cond.Type] = cond
	}

	for _, condB := range b {
		condA, exists := aMap[condB.Type]
		if !exists {
			return false
		}
		// Compare key fields (ignore LastTransitionTime and LastHeartbeatTime for comparison)
		if condA.Status != condB.Status || condA.Reason != condB.Reason || condA.Message != condB.Message {
			return false
		}
	}

	return true
}

// formatUnreadyItems formats a list of unready item names into a message string.
// If the list exceeds maxUnreadyItemsInMessage, it truncates with "and X more".
func formatUnreadyItems(items []string) string {
	if len(items) == 0 {
		return ""
	}

	sort.Strings(items)
	if len(items) > maxUnreadyItemsInMessage {
		return fmt.Sprintf("%s, ... (%d more)",
			strings.Join(items[:maxUnreadyItemsInMessage], ", "), len(items)-maxUnreadyItemsInMessage)
	}

	return strings.Join(items, ", ")
}
