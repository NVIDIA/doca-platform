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
	"slices"

	"github.com/nvidia/doca-platform/pkg/conditions"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	DPUClusterKind = "DPUCluster"
)

var DPUClusterGroupVersionKind = GroupVersion.WithKind(DPUClusterKind)

type ClusterType string

type ConditionType string

const (
	StaticCluster ClusterType = "static"
	KamajiCluster ClusterType = "kamaji"
)

// DefaultDataStore is the Kamaji DataStore used by Kamaji DPUClusters that do
// not set spec.dataStore.
const DefaultDataStore = "default"

const (
	ConditionCreated  ConditionType = "Created"
	ConditionReady    ConditionType = "Ready"
	ConditionUpgraded ConditionType = "Upgraded"
	// ConditionControlPlaneReady indicates the API server of the cluster
	// answers the health check of the provisioning controller.
	ConditionControlPlaneReady ConditionType = "ControlPlaneReady"
	// ConditionKeepalivedReady indicates the keepalived instances of the
	// cluster control-plane are deployed.
	ConditionKeepalivedReady ConditionType = "KeepalivedReady"
	// ConditionEtcdEncryptionRotationInProgress indicates static key rotation
	// is in progress.
	ConditionEtcdEncryptionRotationInProgress ConditionType = "EtcdEncryptionRotationInProgress"
	// ConditionEtcdEncryptionRotationBlocked indicates static key rotation is
	// blocked.
	ConditionEtcdEncryptionRotationBlocked ConditionType = "EtcdEncryptionRotationBlocked"
)

// ClusterPhase describes current state of DPUCluster.
// Only one of the following state may be specified.
// Default is Pending.
// +kubebuilder:validation:Enum="Pending";"Creating";"Ready";"NotReady";"Failed"
type ClusterPhase string

const (
	PhasePending  ClusterPhase = "Pending"
	PhaseCreating ClusterPhase = "Creating"
	PhaseReady    ClusterPhase = "Ready"
	PhaseNotReady ClusterPhase = "NotReady"
	PhaseFailed   ClusterPhase = "Failed"
)

var (
	// DPUClusterConditions are seeded on every DPUCluster by the provisioning
	// controller, which is authoritative for them.
	DPUClusterConditions = []conditions.ConditionType{
		conditions.TypeReady,
		conditions.ConditionType(ConditionControlPlaneReady),
	}

	// DPUClusterManagerConditions are seeded on every DPUCluster by the
	// cluster manager.
	DPUClusterManagerConditions = []conditions.ConditionType{
		conditions.ConditionType(ConditionCreated),
	}

	// DPUClusterManagerOwnedConditions are all conditions the cluster manager
	// is authoritative for. Ready is owned by the provisioning controller.
	DPUClusterManagerOwnedConditions = append(
		slices.Clone(DPUClusterManagerConditions),
		conditions.ConditionType(ConditionUpgraded),
		conditions.ConditionType(ConditionKeepalivedReady),
		conditions.ConditionType(ConditionEtcdEncryptionRotationInProgress),
		conditions.ConditionType(ConditionEtcdEncryptionRotationBlocked),
	)
)

var _ conditions.GetSet = &DPUCluster{}

// GetConditions returns the conditions of the DPUService.
func (s *DPUCluster) GetConditions() []metav1.Condition {
	return s.Status.Conditions
}

// SetConditions sets the conditions of the DPUService.
func (s *DPUCluster) SetConditions(conditions []metav1.Condition) {
	s.Status.Conditions = conditions
}

// DataStoreName returns the Kamaji DataStore the control plane of a Kamaji
// DPUCluster uses.
func (s *DPUCluster) DataStoreName() string {
	if s.Spec.DataStore != "" {
		return s.Spec.DataStore
	}
	return DefaultDataStore
}

const (
	FinalizerCleanUp         = "provisioning.dpu.nvidia.com/cluster-manager-clean-up"
	FinalizerInternalCleanUp = "provisioning.dpu.nvidia.com/cluster-manager-internal-clean-up"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags
// for the fields to be serialized.

// DPUClusterSpec defines the desired state of DPUCluster
// +kubebuilder:validation:XValidation:rule="!has(self.dataStore) || self.type == 'kamaji'",message="dataStore can only be set for clusters of type kamaji"
// +kubebuilder:validation:XValidation:rule="has(self.dataStore) == has(oldSelf.dataStore) && (!has(self.dataStore) || self.dataStore == oldSelf.dataStore)",message="dataStore is immutable"
type DPUClusterSpec struct {
	// Type of the cluster with few supported values
	// static - existing cluster that is deployed by user. For DPUCluster of
	// this type, the kubeconfig field must be set.
	// kamaji - DPF managed cluster. The kamaji-cluster-manager will create a
	// DPU cluster on behalf of this CR.
	// $(others) - any string defined by ISVs, such type names must start with
	// a prefix.
	// +kubebuilder:validation:Pattern="kamaji|static|[^/]+/.*"
	// +required
	Type string `json:"type"`

	// MaxNodes is the max amount of node in the cluster
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3000
	// +kubebuilder:default=1000
	// +optional
	MaxNodes int `json:"maxNodes,omitempty"`

	// Kubeconfig is the secret that contains the admin kubeconfig
	// +kubebuilder:validation:XValidation:rule="oldSelf==\"\"||self==oldSelf",message="kubeconfig is immutable"
	// +optional
	Kubeconfig string `json:"kubeconfig,omitempty"`

	// ClusterEndpoint contains configurations of the cluster entry point
	// +optional
	ClusterEndpoint *ClusterEndpointSpec `json:"clusterEndpoint,omitempty"`

	// DataStore is the name of the Kamaji DataStore that stores the control
	// plane data of this cluster. DPF does not create the DataStore, it must
	// already exist. When unset, the "default" DataStore is used. Only applies
	// to clusters of type kamaji. The field is immutable after creation.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +optional
	DataStore string `json:"dataStore,omitempty"`
}

// DPUClusterStatus defines the observed state of DPUCluster
type DPUClusterStatus struct {
	// +kubebuilder:default="Pending"
	// +optional
	Phase ClusterPhase `json:"phase,omitempty"`

	// Version is the K8s control-plane version of the cluster
	// +optional
	Version string `json:"version"`

	// NodesCount is the number of DPUs assigned to the cluster
	// +kubebuilder:validation:Minimum=0
	// +optional
	NodesCount int `json:"nodesCount"`

	// EtcdEncryptionAtRest exposes the observed encryption-at-rest state for
	// the cluster.
	// +optional
	EtcdEncryptionAtRest *DPUClusterEtcdEncryptionAtRestStatus `json:"etcdEncryptionAtRest,omitempty"`

	// +optional
	Conditions []metav1.Condition `json:"conditions"`

	// IPFamilies are the IP families the cluster runs with, preferred first:
	// [IPv4], [IPv6] or [IPv6, IPv4]. The DPUCluster controller sets them on
	// every reconcile, and they never change. Today every DPU cluster is IPv4.
	// +kubebuilder:validation:MaxItems=2
	// +optional
	IPFamilies []corev1.IPFamily `json:"ipFamilies,omitempty"`
}

// DPUClusterEtcdEncryptionAtRestStatus defines the observed
// encryption-at-rest state for a DPUCluster.
type DPUClusterEtcdEncryptionAtRestStatus struct {
	// Provider is the committed encryption-at-rest provider for the cluster.
	// +kubebuilder:validation:Enum=staticKey;vaultKMS
	// +required
	Provider string `json:"provider,omitempty"`

	// StaticKey exposes staticKey-specific observed state.
	// +optional
	StaticKey *DPUClusterStaticKeyEncryptionStatus `json:"staticKey,omitempty"`
}

// DPUClusterStaticKeyEncryptionStatus defines observed staticKey
// encryption-at-rest state.
type DPUClusterStaticKeyEncryptionStatus struct {
	// ActiveKeyRef is the source Secret observed for the currently active key.
	// This field is informational and must not be used by controllers to
	// select desired key material.
	// +optional
	ActiveKeyRef *ObservedSecretKeyRef `json:"activeKeyRef,omitempty"`
}

// ObservedSecretKeyRef identifies an observed source Secret version.
type ObservedSecretKeyRef struct {
	// Name is the name of the Secret.
	// +kubebuilder:validation:MinLength=1
	// +required
	Name string `json:"name,omitempty"`

	// Key is the key within the Secret data.
	// +kubebuilder:validation:MinLength=1
	// +required
	Key string `json:"key,omitempty"`

	// Namespace is the namespace of the Secret.
	// +kubebuilder:validation:MinLength=1
	// +required
	Namespace string `json:"namespace,omitempty"`

	// UID is the UID of the Secret.
	// +kubebuilder:validation:MinLength=1
	// +required
	UID string `json:"uid,omitempty"`

	// ResourceVersion is the resourceVersion of the Secret.
	// +kubebuilder:validation:MinLength=1
	// +required
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

type ClusterEndpointSpec struct {
	// Keepalived configures the keepalived that will be deployed for the
	// cluster control-plane
	// +optional
	Keepalived *KeepalivedSpec `json:"keepalived,omitempty"`
}

type KeepalivedSpec struct {
	// VIP is the virtual IP owned by the keepalived instances
	VIP string `json:"vip"`

	// VirtualRouterID is the virtual_router_id in keepalived.conf
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=255
	VirtualRouterID int `json:"virtualRouterID"`

	// Interface specifies on which interface the VIP should be assigned
	// +kubebuilder:validation:MinLength=1
	Interface string `json:"interface"`

	// NodeSelector is used to specify a subnet of control plane nodes to
	// deploy keepalived instances.
	// Note: keepalived instances are always deployed on control plane nodes
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:metadata:annotations=helm.sh/resource-policy=keep
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=`.status.conditions[?(@.type=='Ready')].status`
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase",description="phase of the cluster"
// +kubebuilder:printcolumn:name="Type",type="string",JSONPath=".spec.type",description="type of the cluster"
// +kubebuilder:printcolumn:name="MaxNodes",type="integer",JSONPath=".spec.maxNodes",description="max amount of nodes"
// +kubebuilder:printcolumn:name="Version",type="string",JSONPath=".status.version",description="Kubernetes control-plane version"
// +kubebuilder:printcolumn:name="NodesCount",type="integer",JSONPath=".status.nodesCount",description="number of assigned DPUs"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63", message="name length can't be bigger than 63 chars"
// The DPUCluster name is used as a prefix for Service names created for its
// DPUServices, which must be valid DNS-1035 labels (start with a lowercase
// letter). This is enforced on create only. Clusters that already exist with
// a non-compliant name are exempt (the name is immutable), so their status
// and finalizers can still be updated.
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$') || (oldSelf.hasValue() && oldSelf.value().metadata.name == self.metadata.name)",optionalOldSelf=true,message="name must be a DNS-1035 label: start with a lowercase letter, contain only lowercase alphanumerics or '-', and end with an alphanumeric"

// DPUCluster is the Schema for the dpuclusters API
type DPUCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec DPUClusterSpec `json:"spec,omitempty"`

	// +kubebuilder:default={phase: Pending}
	// +optional
	Status DPUClusterStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// DPUClusterList contains a list of DPUCluster
type DPUClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DPUCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DPUCluster{}, &DPUClusterList{})
}

const (
	// DPUClusterNameLabelKey is the key of the label linking objects to a
	// specific DPU Cluster. The value should be the namespace of the
	// DPUCluster.
	DPUClusterNameLabelKey = "dpu.nvidia.com/cluster"
	// DPUClusterNamespaceLabelKey is the key of the label linking objects to
	// a specific DPU Cluster. The value should be the namespace of the
	// DPUCluster.
	DPUClusterNamespaceLabelKey = "dpu.nvidia.com/cluster-namespace"
)
