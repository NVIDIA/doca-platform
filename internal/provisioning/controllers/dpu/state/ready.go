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

package state

import (
	"context"
	"fmt"
	"reflect"
	"strconv"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/pkg/conditions"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func Ready(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx)
	state := dpu.Status.DeepCopy()

	// Check deletion condition
	if !dpu.DeletionTimestamp.IsZero() {
		state.Phase = provisioningv1.DPUDeleting
		return *state, nil
	}

	// Coming back to Ready ends DPUReconfiguring for this round. The round in the
	// message stops a following reconcile from jumping while inProgress is still true.
	if _, cond := cutil.GetDPUCondition(state, provisioningv1.DPUCondReconfiguring.String()); cond != nil && cond.Status == metav1.ConditionTrue {
		cutil.SetDPUCondition(state, &metav1.Condition{
			Type:    provisioningv1.DPUCondReconfiguring.String(),
			Status:  metav1.ConditionFalse,
			Reason:  reconfigCompletedReason,
			Message: strconv.FormatInt(int64(reconfigRound(dpu)), 10),
		})
	}

	health := &statusConditions{
		status:     state,
		generation: dpu.Generation,
	}
	nodeReady := conditions.ConditionType(provisioningv1.DPUCondNodeReady)
	ewNICsReady := conditions.ConditionType(provisioningv1.DPUCondEWNICsReady)

	// Post-provisioning E/W NIC runtime config can fail on every device after the DPU
	// already reached Ready. Stay in Ready phase but report it on EWNICsReady until the
	// agent reports at least one configured E/W NIC again. It is evaluated before the Node,
	// from the agent status alone, so a Node failure below does not leave it stale.
	ewNICsConfigured := true
	if agentStatus := dpu.Status.AgentStatus; agentStatus != nil {
		if ready, reason, message := ewnicRuntimeConfigReady(agentStatus.EWNICRuntimeConfig); !ready {
			logger.Info("E/W NIC runtime configuration is not ready", "dpu", dpu.Name, "namespace", dpu.Namespace, "reason", reason)
			conditions.AddFalse(health, ewNICsReady, conditions.ConditionReason(reason), conditions.ConditionMessage(message))
			ewNICsConfigured = false
		}
	}
	if ewNICsConfigured {
		conditions.AddTrue(health, ewNICsReady)
	}

	node, err := cutil.GetNodeFromDPUCluster(ctx, ctrlCtx.Client, dpu)
	if err != nil {
		conditions.AddFalse(health, nodeReady, "GetNodeFromDPUClusterError", conditions.ConditionMessage(err.Error()))
		return *state, err
	}

	if !reflect.DeepEqual(state.Addresses, node.Status.Addresses) {
		state.Addresses = make([]corev1.NodeAddress, len(node.Status.Addresses))
		copy(state.Addresses, node.Status.Addresses)
	}

	if !cutil.IsNodeReady(node) {
		err = fmt.Errorf("DPU's Node %s is not Ready", node.Name)
		conditions.AddFalse(health, nodeReady, "NodeNotReady", conditions.ConditionMessage(err.Error()))
		return *state, err
	}
	conditions.AddTrue(health, nodeReady)

	// Evaluate OOBNetworkReady using the Node's current addresses. A False or Unknown
	// OOBNetworkReady makes the Ready summary False but does not itself change the DPU
	// phase. Network issues may require manual intervention, so they must not block
	// cluster metadata updates.
	SetOOBNetworkReady(state, dpu.Generation)
	if _, cond := cutil.GetDPUCondition(state, provisioningv1.DPUCondOOBNetworkReady.String()); cond != nil && cond.Status == metav1.ConditionFalse {
		logger.Info("oob_net0 is not ready", "dpu", dpu.Name, "namespace", dpu.Namespace, "reason", cond.Reason)
	}

	if !ewNICsConfigured {
		return *state, nil
	}

	// An in-place round still has inProgress set. Cluster metadata stays where it
	// is until DPUSet clears that flag, so this reconcile does not start another
	// Node Effect before the round is done.
	if !reconfigInProgress(dpu) {
		return reconcileReadyClusterMetadata(ctx, dpu, state, node)
	}
	return *state, nil
}

// reconcileReadyClusterMetadata starts Node Effect or Cluster Config when the
// DPU cluster node labels or annotations differ from the DPU spec. Ready calls
// it only when no in-place round is in progress.
func reconcileReadyClusterMetadata(ctx context.Context, dpu *provisioningv1.DPU, state *provisioningv1.DPUStatus, node *corev1.Node) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx)
	ann := dpu.Spec.Cluster.NodeAnnotations
	if ann == nil {
		ann = map[string]string{}
	}
	needUpdateLabels, err := cutil.NeedUpdateLabelsOnNodeInDPUCluster(node, dpu.Spec.Cluster.NodeLabels)
	if err != nil {
		return *state, err
	}
	needUpdateAnn, err := cutil.NeedUpdateAnnotationsOnNodeInDPUCluster(node, ann)
	if err != nil {
		return *state, err
	}
	if needUpdateLabels || needUpdateAnn {
		// Check if applyOnLabelChange is enabled
		if dpu.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange != nil && *dpu.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange {
			// Set status field to trigger node effect
			state.PostProvisioningNodeEffect = ptr.To(true)
			// Transition to nodeEffect state instead of DPUClusterConfig
			state.Phase = provisioningv1.DPUNodeEffect
			logger.V(3).Info(fmt.Sprintf("node %s needs to update cluster node metadata, triggering node effect", node.Name))
			return *state, nil
		}
		state.Phase = provisioningv1.DPUClusterConfig
		logger.V(3).Info(fmt.Sprintf("node %s needs to update cluster node labels or annotations", node.Name))
		return *state, nil
	}
	return *state, nil
}
