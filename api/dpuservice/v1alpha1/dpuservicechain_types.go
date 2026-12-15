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

//nolint:dupl
package v1alpha1

import (
	"github.com/nvidia/doca-platform/pkg/conditions"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	DPUServiceChainFinalizer = "svc.dpu.nvidia.com/dpuservicechain"
	DPUServiceChainKind      = "DPUServiceChain"
	DPUServiceChainListKind  = "DPUServiceChainList"
)

var DPUServiceChainGroupVersionKind = GroupVersion.WithKind(DPUServiceChainKind)

// Status related variables
const (
	ConditionServiceChainSetReconciled conditions.ConditionType = "ServiceChainSetReconciled"
	ConditionServiceChainSetReady      conditions.ConditionType = "ServiceChainSetReady"
)

var (
	DPUServiceChainConditions = []conditions.ConditionType{
		conditions.TypeReady,
		ConditionServiceChainSetReconciled,
		ConditionServiceChainSetReady,
		ConditionRepresentorsPresent,
	}
)

var _ conditions.GetSet = &DPUServiceChain{}
var _ DPUServiceObject = &DPUServiceChain{}

func (c *DPUServiceChain) GetConditions() []metav1.Condition {
	return c.Status.Conditions
}

func (c *DPUServiceChain) SetConditions(conditions []metav1.Condition) {
	c.Status.Conditions = conditions
}

// SetServiceChainSetLabelSelector sets the label selector for the
// ServiceChainSet
func (c *DPUServiceChain) SetServiceChainSetLabelSelector(selector *metav1.LabelSelector) {
	c.Spec.Template.Spec.NodeSelector = selector
}

// GetServiceChainSetLabelSelector returns the label selector for the
// ServiceChainSet
func (c *DPUServiceChain) GetServiceChainSetLabelSelector() *metav1.LabelSelector {
	return c.Spec.Template.Spec.NodeSelector
}

// GetDPUClusterSelector returns the DPUCluster selector of the
// DPUServiceChain
func (c *DPUServiceChain) GetDPUClusterSelector() *metav1.LabelSelector {
	return c.Spec.DPUClusterSelector
}

// DPUServiceChainSpec defines the desired state of DPUServiceChainSpec
type DPUServiceChainSpec struct {
	// Select the Clusters with specific labels, ServiceChainSet CRs will be
	// created only for these Clusters
	//
	// Deprecated: This field is deprecated and will be removed with v31.0.0.
	// Use DPUClusterSelector instead.
	// +optional
	ClusterSelector *metav1.LabelSelector `json:"clusterSelector,omitempty"`
	// DPUClusterSelector determines in which clusters the DPUServiceChain
	// controller should apply the configuration.
	// +optional
	DPUClusterSelector *metav1.LabelSelector `json:"dpuClusterSelector,omitempty"`
	// Template describes the ServiceChainSet that will be created for each
	// selected Cluster.
	Template ServiceChainSetSpecTemplate `json:"template"`
}

// ServiceChainSetSpecTemplate describes the data a ServiceChainSet should have
// when created from a template.
type ServiceChainSetSpecTemplate struct {
	Spec       ServiceChainSetSpec `json:"spec"`
	ObjectMeta `json:"metadata,omitempty"`
}

// DPUServiceChainStatus defines the observed state of DPUServiceChain
type DPUServiceChainStatus struct {
	// Conditions reflect the status of the object
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// ObservedGeneration records the Generation observed on the object the last
	// time it was patched.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:metadata:annotations=helm.sh/resource-policy=keep
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=`.status.conditions[?(@.type=='Ready')].status`
// +kubebuilder:printcolumn:name="Reason",type="string",JSONPath=`.status.conditions[?(@.type=='Ready')].reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63", message="name length can't be bigger than 63 chars"

// DPUServiceChain is the Schema for the DPUServiceChain API
type DPUServiceChain struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DPUServiceChainSpec   `json:"spec,omitempty"`
	Status DPUServiceChainStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// DPUServiceChainList contains a list of DPUServiceChain
type DPUServiceChainList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DPUServiceChain `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DPUServiceChain{}, &DPUServiceChainList{})
}
