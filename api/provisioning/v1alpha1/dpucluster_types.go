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
	// ConditionEndpointReady indicates the management cluster serves the IP
	// families of the cluster, so the API Service of the cluster exists.
	ConditionEndpointReady ConditionType = "EndpointReady"
)

const (
	// ReasonFamilyUnavailable is the EndpointReady reason when the management
	// cluster doesn't serve an IP family the cluster uses. Nothing else is
	// created for the cluster until it does.
	ReasonFamilyUnavailable = "FamilyUnavailable"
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
		conditions.ConditionType(ConditionEndpointReady),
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

// IPFamilies returns the IP families of a DPU cluster with this spec,
// preferred first: [IPv4] without serviceCIDRv6, [IPv6] with serviceCIDRv6
// only, and [IPv6, IPv4] with serviceCIDRv6 and serviceCIDR.
func (s *DPUClusterSpec) IPFamilies() []corev1.IPFamily {
	switch {
	case s.ServiceCIDRv6 == "":
		return []corev1.IPFamily{corev1.IPv4Protocol}
	case s.ServiceCIDR == "":
		return []corev1.IPFamily{corev1.IPv6Protocol}
	}
	return []corev1.IPFamily{corev1.IPv6Protocol, corev1.IPv4Protocol}
}

// ServiceIPFamilies returns the ipFamilyPolicy and ipFamilies that DPF gives
// the Services of an IPv6 or DualStack cluster: SingleStack [IPv6], or
// RequireDualStack [IPv6, IPv4]. kube-proxy opens a NodePort only in the
// families of its Service. An IPv4 cluster gets nil for both, so its Services
// keep the management cluster's default, as before.
func (s *DPUClusterSpec) ServiceIPFamilies() (*corev1.IPFamilyPolicy, []corev1.IPFamily) {
	families := s.IPFamilies()
	if families[0] != corev1.IPv6Protocol {
		return nil, nil
	}
	policy := corev1.IPFamilyPolicySingleStack
	if len(families) > 1 {
		policy = corev1.IPFamilyPolicyRequireDualStack
	}
	return &policy, families
}

// DPUClusterSpec defines the desired state of DPUCluster. The IP family of the
// cluster comes from its Service ranges: IPv4 without serviceCIDRv6, IPv6 with
// serviceCIDRv6 only, DualStack with serviceCIDRv6 and serviceCIDR.
// +kubebuilder:validation:XValidation:rule="!has(self.dataStore) || self.type == 'kamaji'",message="dataStore can only be set for clusters of type kamaji"
// +kubebuilder:validation:XValidation:rule="has(self.dataStore) == has(oldSelf.dataStore) && (!has(self.dataStore) || self.dataStore == oldSelf.dataStore)",message="dataStore is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.clusterEndpoint) || !has(self.clusterEndpoint.keepalived) || (has(self.serviceCIDRv6) && !has(self.serviceCIDR)) || has(self.clusterEndpoint.keepalived.vip) || (oldSelf.hasValue() && has(oldSelf.value().clusterEndpoint) && has(oldSelf.value().clusterEndpoint.keepalived) && !(has(oldSelf.value().clusterEndpoint.keepalived.vip) && size(oldSelf.value().clusterEndpoint.keepalived.vip) != 0))",optionalOldSelf=true,message="IPv4 and DualStack DPU clusters require keepalived.vip"
// +kubebuilder:validation:XValidation:rule="!has(self.clusterEndpoint) || !has(self.clusterEndpoint.keepalived) || !has(self.clusterEndpoint.keepalived.vip) || !has(self.serviceCIDRv6) || has(self.serviceCIDR)",message="keepalived.vip is only allowed for IPv4 and DualStack DPU clusters"
// +kubebuilder:validation:XValidation:rule="!has(self.clusterEndpoint) || !has(self.clusterEndpoint.keepalived) || !has(self.serviceCIDRv6) || has(self.clusterEndpoint.keepalived.vipv6)",message="IPv6 and DualStack DPU clusters require keepalived.vipv6"
// +kubebuilder:validation:XValidation:rule="!has(self.clusterEndpoint) || !has(self.clusterEndpoint.keepalived) || !has(self.clusterEndpoint.keepalived.vipv6) || has(self.serviceCIDRv6)",message="keepalived.vipv6 is only allowed for IPv6 and DualStack DPU clusters, which set serviceCIDRv6"
// +kubebuilder:validation:XValidation:rule="has(self.serviceCIDR) == has(oldSelf.serviceCIDR) && (!has(self.serviceCIDR) || self.serviceCIDR == oldSelf.serviceCIDR)",message="serviceCIDR is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.serviceCIDRv6) == has(oldSelf.serviceCIDRv6) && (!has(self.serviceCIDRv6) || self.serviceCIDRv6 == oldSelf.serviceCIDRv6)",message="serviceCIDRv6 is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.serviceCIDRv6) || (has(self.clusterEndpoint) && has(self.clusterEndpoint.keepalived)) == (has(oldSelf.clusterEndpoint) && has(oldSelf.clusterEndpoint.keepalived))",message="clusterEndpoint.keepalived can't be added or removed after the DPUCluster is created"
// +kubebuilder:validation:XValidation:rule="!has(self.serviceCIDRv6) || !has(self.clusterEndpoint) || !has(self.clusterEndpoint.keepalived) || !has(oldSelf.clusterEndpoint) || !has(oldSelf.clusterEndpoint.keepalived) || (has(self.clusterEndpoint.keepalived.vip) == has(oldSelf.clusterEndpoint.keepalived.vip) && (!has(self.clusterEndpoint.keepalived.vip) || self.clusterEndpoint.keepalived.vip == oldSelf.clusterEndpoint.keepalived.vip))",message="vip is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.clusterEndpoint) || !has(self.clusterEndpoint.keepalived) || !has(oldSelf.clusterEndpoint) || !has(oldSelf.clusterEndpoint.keepalived) || (has(self.clusterEndpoint.keepalived.vipv6) == has(oldSelf.clusterEndpoint.keepalived.vipv6) && (!has(self.clusterEndpoint.keepalived.vipv6) || self.clusterEndpoint.keepalived.vipv6 == oldSelf.clusterEndpoint.keepalived.vipv6))",message="vipv6 is immutable"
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

	// ServiceCIDRv6 is the IPv6 Service range of an IPv6 or DualStack DPU
	// cluster, /108 to /120. Setting it makes the cluster IPv6, or DualStack
	// together with serviceCIDR. Immutable.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 6 && string(cidr(self).masked()) == self && cidr(self).prefixLength() >= 108 && cidr(self).prefixLength() <= 120",message="serviceCIDRv6 must be a canonical IPv6 CIDR with no host bits, /108 to /120"
	// +optional
	ServiceCIDRv6 string `json:"serviceCIDRv6,omitempty"`

	// ServiceCIDR is the IPv4 Service range of an IPv4 or DualStack DPU
	// cluster, /12 to /24. Required for DualStack, together with serviceCIDRv6.
	// An IPv4 DPU cluster without it uses 10.96.0.0/16, as before. Immutable.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=18
	// +kubebuilder:validation:XValidation:rule="isCIDR(self) && cidr(self).ip().family() == 4 && string(cidr(self).masked()) == self && cidr(self).prefixLength() >= 12 && cidr(self).prefixLength() <= 24",message="serviceCIDR must be a canonical IPv4 CIDR with no host bits, /12 to /24"
	// +optional
	ServiceCIDR string `json:"serviceCIDR,omitempty"`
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
	// [IPv4], [IPv6] or [IPv6, IPv4].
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
	// VIP is the IPv4 virtual IP owned by the keepalived instances: the API
	// address of an IPv4 DPU cluster, and the IPv4 address of a DualStack one.
	// Required for IPv4 and DualStack DPU clusters, and not allowed for IPv6
	// ones. Immutable in DualStack DPU clusters.
	// For backward compatibility, the API allows changing this field in
	// IPv4-only DPU clusters.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=15
	// +optional
	VIP string `json:"vip,omitempty"`

	// VIPv6 is the IPv6 virtual IP owned by the keepalived instances: the API
	// address of an IPv6 or DualStack DPU cluster. Required for those, and not
	// allowed for IPv4 ones. In DualStack, vip and vipv6 are in one VRRP
	// instance, so they always move together. Immutable.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=39
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 6 && ip.isCanonical(self) && ip(self).isGlobalUnicast()",message="vipv6 must be a canonical global or unique-local IPv6 address"
	// +optional
	VIPv6 string `json:"vipv6,omitempty"`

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
