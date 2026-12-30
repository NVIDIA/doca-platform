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

package v1alpha1

import (
	"github.com/nvidia/doca-platform/pkg/conditions"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	// DPUSetKind is the kind of the DPUSet object
	DPUSetKind = "DPUSet"
	// DPUSetListKind is the kind of the DPUSetList object
	DPUSetListKind = "DPUSetList"
)

const (
	NodeEffectDrain        = "Drain"
	NodeEffectCustomAction = "CustomAction"
	NodeEffectHold         = "Hold"
	NodeEffectTaint        = "Taint"
	NodeEffectCustomLabel  = "CustomLabel"
	NodeEffectNoEffect     = "NoEffect"
	NodeEffectUnknown      = "Unknown"
)

const (
	// ConditionDPUSetReconciled is the condition type that indicates that the
	// DPUSet is reconciled.
	ConditionDPUSetReconciled conditions.ConditionType = "DPUSetPrereqsReconciled"
	// ConditionDPUsReady is the condition type that indicates that the DPUs
	// of the DPUSet are provisioned from its current template.
	ConditionDPUsReady conditions.ConditionType = "DPUsReady"
	// ConditionDPUFlavorTemplateExists indicates whether the
	// DPUFlavorTemplate referenced by a template-mode DPUSet exists. It is
	// only meaningful for template-mode DPUSets, so it is owned but NOT
	// ensured: it is set on demand (and cleared when the DPUSet reverts to a
	// static DPUFlavor) rather than pre-seeded as Unknown on every DPUSet.
	ConditionDPUFlavorTemplateExists conditions.ConditionType = "DPUFlavorTemplateExists"
)

var (
	DPUSetConditions = []conditions.ConditionType{
		conditions.TypeReady,
		ConditionDPUSetReconciled,
		ConditionDPUsReady,
	}

	DPUSetOwnedConditions = append(append([]conditions.ConditionType{}, DPUSetConditions...),
		ConditionDPUFlavorTemplateExists)
)

var _ conditions.GetSet = &DPUSet{}

func (c *DPUSet) GetConditions() []metav1.Condition {
	return c.Status.Conditions
}

func (c *DPUSet) SetConditions(conditions []metav1.Condition) {
	c.Status.Conditions = conditions
}

// DPUSetGroupVersionKind is the GroupVersionKind of the DPUSet object
var DPUSetGroupVersionKind = GroupVersion.WithKind(DPUSetKind)

// StrategyType describes strategy to use to reprovision existing DPUs.
// +kubebuilder:validation:Enum=OnDelete;RollingUpdate
type StrategyType string

const (
	DPUSetFinalizer = "provisioning.dpu.nvidia.com/dpuset-protection"

	// New DPU CR will only be created when you manually delete old DPU CR.
	OnDeleteStrategyType StrategyType = "OnDelete"

	// Gradually scale down the old DPUs and scale up the new one.
	RollingUpdateStrategyType StrategyType = "RollingUpdate"
)

type DPUSetStrategy struct {
	// Can be "OnDelete" or "RollingUpdate".
	// +required
	Type StrategyType `json:"type"`

	// Rolling update config params. Present only if StrategyType =
	// RollingUpdate.
	// +optional
	RollingUpdate *RollingUpdateDPU `json:"rollingUpdate,omitempty"`
}

// RollingUpdateDPU is the rolling update strategy for a DPUSet.
type RollingUpdateDPU struct {
	// MaxUnavailable is the maximum number of DPUs that can be unavailable
	// during the update.
	//
	// Deprecated: This field is deprecated and will be removed with v31.0.0.
	// +optional
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`
}

// BlueFieldSoftwareReference is a reference to a specific BlueFieldSoftware
type BlueFieldSoftwareReference struct {
	// Specifies name of the BlueFieldSoftware CR to use for this DPU
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name,omitempty"`
}

// BFBReference is a reference to a specific BFB
type BFBReference struct {
	// Specifies name of the bfb CR to use for this DPU
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name,omitempty"`
}

// ClusterSpec holds the node labels and annotations that the DPUs of a DPUSet
// apply to their node in the DPU cluster, and the selector of the DPUClusters
// they join.
type ClusterSpec struct {
	// NodeLabels specifies the labels to be added to the DPU cluster node.
	// They are applied as soon as they change, once the DPU has joined the
	// DPU cluster and its node is Ready. A change never triggers Node Effect.
	// Labels that should trigger Node Effect go in
	// nodeEffect.nodeLabels instead. A key must not be set in both.
	// +optional
	NodeLabels map[string]string `json:"nodeLabels,omitempty"`
	// NodeAnnotations specifies the annotations to be added to the DPU cluster
	// node. They are applied with the same rule as NodeLabels. Annotations that
	// should trigger Node Effect go in nodeEffect.nodeAnnotations.
	// +optional
	NodeAnnotations map[string]string `json:"nodeAnnotations,omitempty"`
	// Selector defines the selector of the DPUClusters the produced DPUs
	// should join
	// +optional
	Selector *metav1.LabelSelector `json:"selector,omitempty"`
}

// DPUTemplateSpec defines the desired provisioning template for DPUs.
// +kubebuilder:validation:XValidation:rule="(has(self.bfb) && has(self.bfb.name) ? 1 : 0) + (has(self.blueFieldSoftware) && has(self.blueFieldSoftware.name) ? 1 : 0) == 1",message="exactly one of bfb or blueFieldSoftware must be set"
// +kubebuilder:validation:XValidation:rule="has(self.dpuFlavor) != has(self.dpuFlavorTemplate)",message="exactly one of dpuFlavor or dpuFlavorTemplate must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.cluster) || !has(self.cluster.nodeLabels) || !has(self.nodeEffect.nodeLabels) || self.nodeEffect.nodeLabels.all(k, !(k in self.cluster.nodeLabels))",message="a label key must not be set in both cluster.nodeLabels and nodeEffect.nodeLabels"
// +kubebuilder:validation:XValidation:rule="!has(self.cluster) || !has(self.cluster.nodeAnnotations) || !has(self.nodeEffect.nodeAnnotations) || self.nodeEffect.nodeAnnotations.all(k, !(k in self.cluster.nodeAnnotations))",message="an annotation key must not be set in both cluster.nodeAnnotations and nodeEffect.nodeAnnotations"
type DPUTemplateSpec struct {
	// Specifies a BFB CR
	// +optional
	BFB *BFBReference `json:"bfb,omitempty"`
	// Specifies a BlueFieldSoftware CR
	// +optional
	BlueFieldSoftware *BlueFieldSoftwareReference `json:"blueFieldSoftware,omitempty"`
	// Specifies how changes to the DPU should affect the Node
	// +required
	NodeEffect NodeEffect `json:"nodeEffect"`
	// Specifies details on the K8S cluster to join
	// +optional
	Cluster *ClusterSpec `json:"cluster,omitempty"`
	// DPUFlavor is the name of the DPUFlavor that will be used to deploy the
	// DPU. Mutually exclusive with DPUFlavorTemplate.
	// +kubebuilder:validation:MinLength=1
	// +optional
	DPUFlavor *string `json:"dpuFlavor,omitempty"`
	// DPUFlavorTemplate is the name of a DPUFlavorTemplate that is rendered
	// per-DPU (against DPUDevice.spec.values) into a generated DPUFlavor.
	// Mutually exclusive with DPUFlavor.
	// +kubebuilder:validation:MinLength=1
	// +optional
	DPUFlavorTemplate *string `json:"dpuFlavorTemplate,omitempty"`
	// AstraEnabled indicates whether E/W NIC configuration (Astra) is enabled
	// +optional
	AstraEnabled *bool `json:"astraEnabled,omitempty"`
	// SecureBoot specifies whether UEFI Secure Boot should be enabled.
	// +optional
	SecureBoot *bool `json:"secureBoot,omitempty"`
}

// DPUTemplate is a template for DPU
type DPUTemplate struct {
	// Annotations specifies annotations which are added to the DPU.
	Annotations map[string]string `json:"annotations,omitempty"`
	// Spec specifies the DPU specification.
	Spec DPUTemplateSpec `json:"spec,omitempty"`
}

// NodeEffect is the effect the DPU has on Nodes during provisioning.
// Only one of Taint, NoEffect, CustomLabel, Drain, CustomAction, Hold can be
// set.
type NodeEffect struct {
	Action        `json:",inline"`
	UpgradePolicy `json:",inline"`
}

// Action defines the mutually exclusive node effect applied during
// provisioning. Exactly one of taint, noEffect=true, drain=true, non-empty
// customLabel, non-empty customAction, or hold=true must be set.
// +kubebuilder:validation:XValidation:rule="(has(self.taint) ? 1 : 0) + ((has(self.noEffect) && self.noEffect) ? 1 : 0) + ((has(self.customLabel) && size(self.customLabel) > 0) ? 1 : 0) + ((has(self.drain) && self.drain) ? 1 : 0) + ((has(self.customAction) && size(self.customAction) > 0) ? 1 : 0) + ((has(self.hold) && self.hold) ? 1 : 0) == 1", message="exactly one of taint, noEffect=true, drain=true, non-empty customLabel, non-empty customAction, hold=true must be set"
type Action struct {
	// Add specify taint on the DPU node
	// +optional
	Taint *corev1.Taint `json:"taint,omitempty"`

	// Do not do any action on the DPU node
	// +optional
	NoEffect *bool `json:"noEffect,omitempty"`

	// Add specify labels on the DPU node
	// +optional
	CustomLabel map[string]string `json:"customLabel,omitempty"`

	// Drain the K8s host node by NodeMaintenance operator
	// +optional
	Drain *bool `json:"drain,omitempty"`

	// Name of a config map which contains a pod yaml definition to run which
	// will apply the nodeEffect. The pod is expected to exit when node effect
	// is done, if pod terminates with error then DPU would move to an error
	// phase. The DPUNode's name will be exported as an environment variable,
	// named as DPUNODE_NAME, to each container and init container in the pod.
	// The labels and annotations of DPUNode will be exported in
	// `/etc/dpu/dpf-pod-info/labels` and `/etc/dpu/dpf-pod-info/annotations`
	// accordingly; the volume name `dpf-pod-info` is used to mount the labels
	// and annotations. If any name confliction for env or volume, the
	// controller will not export the name or labels/annotations of DPUNode
	// accordingly.
	// +optional
	CustomAction *string `json:"customAction,omitempty"`

	// Places annotation `wait-for-external-nodeeffect` and waits for it to be
	// removed this is the default behavior in a non K8S environment
	// +optional
	Hold *bool `json:"hold,omitempty"`

	// Force is the flag to indicate if the node effect should be applied
	// immediately. If true, dpfOperatorConfig.multiDPUOperationsSyncWaitTime
	// and dpfOperatorConfig.maxUnavailableDPUNodes will be ignored when
	// applying node effect for DPUNodeMaintenance CR
	// +kubebuilder:default=false
	// +optional
	Force *bool `json:"force,omitempty"`
}

// UpgradePolicy is the policy for the upgrade of the DPUSet.
type UpgradePolicy struct {
	// ApplyOnLabelChange makes cluster.nodeLabels and cluster.nodeAnnotations
	// trigger Node Effect when they change. It is only honored when neither
	// nodeEffect.nodeLabels nor nodeEffect.nodeAnnotations is set, and is
	// ignored otherwise.
	//
	// Deprecated: This field is deprecated and will be removed with v31.0.0.
	// Use nodeEffect.nodeLabels and nodeEffect.nodeAnnotations instead.
	// +optional
	ApplyOnLabelChange *bool `json:"applyOnLabelChange,omitempty"`
	// NodeLabels are labels applied to the DPU cluster node that
	// trigger Node Effect when they change. A change in Ready state runs the
	// configured Node Effect (for example, draining the node when drain: true),
	// then the labels are applied in ClusterConfig.
	// A key must not be set in both cluster.nodeLabels and this field.
	// +optional
	NodeLabels map[string]string `json:"nodeLabels,omitempty"`
	// NodeAnnotations are annotations applied to the DPU cluster node
	// that trigger Node Effect when they change, with the same rules as
	// NodeLabels. A key must not be set in both
	// cluster.nodeAnnotations and this field.
	// +optional
	NodeAnnotations map[string]string `json:"nodeAnnotations,omitempty"`
	// Additional requestors to be added to the NvidiaNodeMaintenance CR when
	// Drain is selected
	// +optional
	NodeMaintenanceAdditionalRequestors []string `json:"nodeMaintenanceAdditionalRequestors,omitempty"`
}

func (n *NodeEffect) String() string {
	if n.IsTaint() {
		return NodeEffectTaint
	}
	if n.IsNoEffect() {
		return NodeEffectNoEffect
	}
	if n.IsCustomLabel() {
		return NodeEffectCustomLabel
	}
	if n.IsDrain() {
		return NodeEffectDrain
	}
	if n.IsCustomAction() {
		return NodeEffectCustomAction
	}
	if n.IsHold() {
		return NodeEffectHold
	}
	return NodeEffectUnknown
}

func (n *NodeEffect) IsHold() bool {
	if n.Hold == nil {
		return false
	}
	return *n.Hold
}

func (n *NodeEffect) IsCustomAction() bool {
	return n.CustomAction != nil && len(*n.CustomAction) > 0
}

func (n *NodeEffect) IsCustomLabel() bool {
	return len(n.CustomLabel) != 0
}

func (n *NodeEffect) IsTaint() bool {
	return n.Taint != nil
}

func (n *NodeEffect) IsDrain() bool {
	if n.Drain == nil {
		return false
	}
	return *n.Drain
}

func (n *NodeEffect) IsNoEffect() bool {
	if n.NoEffect == nil {
		return false
	}
	return *n.NoEffect
}

// +kubebuilder:validation:XValidation:rule="!(has(self.dpuSelector) && has(self.dpuDeviceSelector))", message="only one of dpuSelector or dpuDeviceSelector can be specified"

// DPUSetSpec defines the desired state of DPUSet
type DPUSetSpec struct {
	// The rolling update strategy to use to updating existing DPUs with new
	// ones.
	// +required
	Strategy DPUSetStrategy `json:"strategy"`

	// Select the DPUNodes with specific labels
	// +optional
	DPUNodeSelector *metav1.LabelSelector `json:"dpuNodeSelector,omitempty"`

	// Select the DPU with specific labels
	//
	// Deprecated: This field is deprecated and will be removed with v31.0.0.
	// Use DPUDeviceSelector instead.
	// +optional
	DPUSelector map[string]string `json:"dpuSelector,omitempty"`

	// DPUDeviceSelector defines the selector for DPUDevices that the DPUSet
	// should target and should create a DPU for.
	// +optional
	DPUDeviceSelector *metav1.LabelSelector `json:"dpuDeviceSelector,omitempty"`

	// Object that describes the DPU that will be created if insufficient
	// replicas are detected
	// +required
	DPUTemplate DPUTemplate `json:"dpuTemplate"`
}

// DPUSetStatus defines the observed state of DPUSet
type DPUSetStatus struct {
	// DPUStatistics is a map of DPUPhase to the number of DPUs in that phase.
	// +optional
	DPUStatistics map[DPUPhase]int `json:"dpuStatistics,omitempty"`
	// Conditions reflect the status of the object
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// ObservedGeneration records the Generation observed on the object the
	// last time it was patched.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// DPUReconfig is the in-place reconfig round owned by the DPUSet
	// controller. The user starts a round with annotation
	// provisioning.dpu.nvidia.com/inplace-reconfig=true (reconfigures DPUs
	// marked OutdatedDPUFlavorConfig) or
	// provisioning.dpu.nvidia.com/inplace-reconfig=force (reconfigures all
	// eligible non-disruptive DPUs). Nil means no round has started.
	// +optional
	DPUReconfig *DPUSetReconfigStatus `json:"dpuReconfig,omitempty,omitzero"`
}

// DPUSetReconfigStatus is one annotation round of in-place DPU reconfig.
// A nil DPUSetStatus.DPUReconfig means no round has started. The controller
// sets round, active, and startedAt together.
type DPUSetReconfigStatus struct {
	// Round identifies the current or last round. It increases by one when a
	// new annotation round starts and is not reset when the annotation is
	// removed. Zero means no round has started.
	// +optional
	// +kubebuilder:validation:Minimum=1
	Round int32 `json:"round,omitempty"`

	// Active is true while this annotation round is not finished.
	// +optional
	Active *bool `json:"active,omitempty"`

	// StartedAt is when this round became active. It distinguishes a DPU that
	// was already Ready before the round from one that first becomes Ready
	// during it. The controller sets it with round and active, and never
	// leaves it zero.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:metadata:annotations=helm.sh/resource-policy=keep
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=`.status.conditions[?(@.type=='Ready')].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63", message="name length can't be bigger than 63 chars"

// DPUSet is the Schema for the dpusets API
type DPUSet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DPUSetSpec   `json:"spec,omitempty"`
	Status DPUSetStatus `json:"status,omitempty"`
}

// IsAstraEnabledForNonBlueField4 returns true if Astra is enabled on this
// DPUSet and the target DPUDevice is not a BlueField4.
func (c *DPUSet) IsAstraEnabledForNonBlueField4(dpuDevice DPUDevice) bool {
	return c.Spec.DPUTemplate.Spec.AstraEnabled != nil &&
		*c.Spec.DPUTemplate.Spec.AstraEnabled &&
		dpuDevice.Status.DPUType != DPUTypeBlueField4
}

// +kubebuilder:object:root=true

// DPUSetList contains a list of DPUSet
type DPUSetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DPUSet `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DPUSet{}, &DPUSetList{})
}
