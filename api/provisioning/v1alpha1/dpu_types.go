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
	"fmt"
	"net/netip"
	"slices"

	"github.com/nvidia/doca-platform/pkg/conditions"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// DPUKind is the kind of the DPU object
	DPUKind = "DPU"

	// DPUAgentConditionNVConfigApplied is reported when mlxconfig has been
	// applied for the current boot. It may appear on agentStatus.conditions
	// (DPU Config phase) or agentStatus.preInstall.conditions (best-effort
	// Config FW Parameters phase during reprovision).
	DPUAgentConditionNVConfigApplied = "NVConfigApplied"

	// DPUAgentConditionSPIREWorkloadAttestorEnabled is reported on SPIFFE DPUs
	// once the SPIRE Kubernetes workload attestor is configured, which is what
	// lets the SPIRE agent issue SVIDs to pods.
	DPUAgentConditionSPIREWorkloadAttestorEnabled = "SPIREWorkloadAttestorEnabled"
)

// DPUGroupVersionKind is the GroupVersionKind of the DPU object
var DPUGroupVersionKind = GroupVersion.WithKind(DPUKind)

// DPUPhase describes current state of DPU.
// Only one of the following state may be specified.
// Default is Initializing.
// +kubebuilder:validation:Enum="Initializing";"Node Effect";"Pending";"Update Firmware";"Config FW Parameters";"Prepare BFB";"OS Installing";"Upgrade";"DPU Config";"DPU Cluster Config";"Host Network Configuration";"Service Readiness";"Ready";"Error";"Deleting";"Rebooting";"Perform ARM Force Restart";"BMC Force Restart";"Initialize Interface";"Node Effect Removal";"Checking Host Reboot Required"
type DPUPhase string

// These are the valid statuses of DPU.
const (
	DPUFinalizer = "provisioning.dpu.nvidia.com/dpu-protection"

	// AnnotationArmRestartTracker stores ARM restart tracking state for
	// Secure Boot configuration
	AnnotationArmRestartTracker = "provisioning.dpu.nvidia.com/arm-restart-tracker"

	// AnnotationCollectBMCDiagnostics requests a BMC diagnostics collection for
	// a zero-trust DPU. Its presence is the request; the value is not read.
	// The DPU controller removes it once the request is accepted.
	AnnotationCollectBMCDiagnostics = "provisioning.dpu.nvidia.com/collect-bmc-diagnostics"
	// AnnotationNodeJoinTokenRenewNotBefore, set on the DPU's kubeadm-join
	// Secret, records (RFC3339) when the renewal step next considers rotating
	// the referenced node-join bootstrap token. Controller-internal pacing
	// state; not a user-facing knob.
	AnnotationNodeJoinTokenRenewNotBefore = "provisioning.dpu.nvidia.com/node-join-token-renew-not-before"

	// DPUInitializing is the first phase after the DPU is created.
	DPUInitializing DPUPhase = "Initializing"
	// DPUNodeEffect means the controller will handle the node effect
	// provided by the user.
	DPUNodeEffect DPUPhase = "Node Effect"
	// DPUPending means the controller is waiting for the BFB to be ready.
	DPUPending DPUPhase = "Pending"
	// DPUPrepareBFB means the controller is preparing the BFB and bf.cfg to
	// be installed to DPU
	DPUPrepareBFB DPUPhase = "Prepare BFB"
	// DPUUpdateFirmware means the controller will update the DPU firmware
	// for BlueField4.
	DPUUpdateFirmware DPUPhase = "Update Firmware"
	// DPUUpgrade means the controller is upgrading the DPU agent on the DPU
	// without reprovisioning.
	DPUUpgrade DPUPhase = "Upgrade"
	// DPUConfig means the DPU agent will configure the DPU
	DPUConfig DPUPhase = "DPU Config"
	// DPUConfigFWParameters means the controller will manipulate DPU firmware,
	// e.g., set DPU mode, check firmware version
	DPUConfigFWParameters DPUPhase = "Config FW Parameters"
	// DPUInitializeInterface means the controller will intitialize the
	// interface used to provision the DPUs, e.g., create the DMS pod, set up
	// RedFish account.
	DPUInitializeInterface DPUPhase = "Initialize Interface"
	// DPUOSInstalling means the controller will provision the DPU through
	// the DMS gNOI interface.
	DPUOSInstalling DPUPhase = "OS Installing"
	// DPUClusterConfig  means the node configuration and Kubernetes Node join
	// procedure are in progress .
	DPUClusterConfig DPUPhase = "DPU Cluster Config"
	// DPUHostNetworkConfiguration means the host network configuration
	// is running.
	DPUHostNetworkConfiguration DPUPhase = "Host Network Configuration"
	// DPUServiceReadiness waits for DPU services to become ready before the DPU
	// is put into service. When the flavor configures a gate the phase blocks
	// on it; it also waits for the DPU agent to release a host OS init hold
	// when one was requested.
	DPUServiceReadiness DPUPhase = "Service Readiness"
	// DPUNodeEffectRemoval means the controller will remove the node effect
	// from the DPU.
	DPUNodeEffectRemoval DPUPhase = "Node Effect Removal"
	// DPUReady means the DPU is ready to use.
	DPUReady DPUPhase = "Ready"
	// DPUError means error occurred.
	DPUError DPUPhase = "Error"
	// DPUDeleting means the DPU CR will be deleted, controller will do
	// some cleanup works.
	DPUDeleting DPUPhase = "Deleting"
	// DPURebooting means the host of DPU is rebooting.
	DPURebooting DPUPhase = "Rebooting"
	// DPUPerformArmForceRestart means ARM ForceRestart operations are in
	// progress for Secure Boot configuration.
	DPUPerformArmForceRestart DPUPhase = "Perform ARM Force Restart"
	// DPUBMCForceRestart means the controller restarts the BMC after a
	// BlueField4 PLDM bundle activation and waits for it to come back.
	DPUBMCForceRestart DPUPhase = "BMC Force Restart"
)

type DPUConditionType string

const (
	DPUCondInitialized            DPUConditionType = "Initialized"
	DPUCondPending                DPUConditionType = "Pending"
	DPUCondBFBReady               DPUConditionType = "BFBReady"
	DPUCondBlueFieldSoftwareReady DPUConditionType = "BlueFieldSoftwareReady"
	DPUCondDPUFlavorExists        DPUConditionType = "DPUFlavorExists"
	DPUCondDPUFlavorRendered      DPUConditionType = "DPUFlavorRendered"
	DPUCondNodeEffectReady        DPUConditionType = "NodeEffectReady"
	DPUCondBFBPrepared            DPUConditionType = "BFBPrepared"
	DPUCondInterfaceInitialized   DPUConditionType = "InterfaceInitialized"
	DPUCondFWConfigured           DPUConditionType = "FWConfigured"
	DPUCondFWArmRestarted         DPUConditionType = "FWArmRestarted"
	DPUCondFWBMCRShimRequested    DPUConditionType = "FWBMCRShimRequested"
	DPUCondFWBMCRShimStalled      DPUConditionType = "FWBMCRShimStalled"
	DPUCondFwBundleSubmitted      DPUConditionType = "FwBundleSubmitted"
	DPUCondFwBundleUpdated        DPUConditionType = "FwBundleUpdated"
	DPUCondFwBundleActivated      DPUConditionType = "FwBundleActivated"
	DPUCondFwBundleArmShutdown    DPUConditionType = "FwBundleArmShutdown"
	DPUCondFwBundleVerified       DPUConditionType = "FwBundleVerified"
	DPUCondBFBTransferred         DPUConditionType = "BFBTransferred"
	DPUCondIsoTransferred         DPUConditionType = "IsoTransferred"
	DPUCondConfigTransferred      DPUConditionType = "ConfigTransferred"
	DPUCondVirtualMediaInserted   DPUConditionType = "VirtualMediaInserted"
	DPUCondChangeBootTarget       DPUConditionType = "ChangeBootTarget"
	DPUCondChassisReset           DPUConditionType = "ChassisReset"
	DPUCondOSInstalled            DPUConditionType = "OSInstalled"
	DPUCondRebooted               DPUConditionType = "Rebooted"
	DPUCondHostNetworkReady       DPUConditionType = "HostNetworkReady"
	DPUCondOOBNetworkReady        DPUConditionType = "OOBNetworkReady"
	DPUCondDPUClusterReady        DPUConditionType = "DPUClusterReady"
	DPUCondDPUConfig              DPUConditionType = "DPUConfig"
	DPUCondServiceReadiness       DPUConditionType = "ServiceReadiness"
	DPUCondNodeEffectRemoved      DPUConditionType = "NodeEffectRemoved"
	DPUCondDeleting               DPUConditionType = "Deleting"
	DPUCondReady                  DPUConditionType = "Ready"
	DPUCondError                  DPUConditionType = "Error"
	DPUCondArmForceRestarted      DPUConditionType = "ArmForceRestarted"
	DPUCondBMCForceRestarted      DPUConditionType = "BMCForceRestarted"
	DPUCondReconfiguring          DPUConditionType = "DPUReconfiguring"
	DPUCondBMCDiagnostics         DPUConditionType = "BMCDiagnostics"
	DPUCondUpgraded               DPUConditionType = "Upgraded"
	// DPUCondProvisioned mirrors the phase: it is True while the DPU is in
	// the Ready phase, whatever the health of its Node.
	DPUCondProvisioned DPUConditionType = "Provisioned"
	// DPUCondNodeReady is True while the Node of a provisioned DPU is Ready
	// in the DPUCluster.
	DPUCondNodeReady DPUConditionType = "NodeReady"
	// DPUCondEWNICsReady is True while a provisioned DPU has at least one
	// E/W NIC configured, or has none to configure.
	DPUCondEWNICsReady DPUConditionType = "EWNICsReady"
)

var (
	// DPUHealthConditions report the health of a provisioned DPU. The Ready
	// phase evaluates them.
	DPUHealthConditions = []conditions.ConditionType{
		conditions.ConditionType(DPUCondNodeReady),
		conditions.ConditionType(DPUCondEWNICsReady),
	}

	// DPUSummaryConditions lists the conditions that contribute to Ready.
	// Provisioned and the health conditions are seeded for every DPU.
	// OOBNetworkReady counts only when present. It is not seeded because
	// older IPv4 agents do not report agentStatus.oobNetwork.
	DPUSummaryConditions = append(append([]conditions.ConditionType{
		conditions.ConditionType(DPUCondProvisioned),
	}, DPUHealthConditions...), conditions.ConditionType(DPUCondOOBNetworkReady))

	// DPUConditions are seeded on every DPU: Ready, Provisioned and the health
	// conditions.
	DPUConditions = append([]conditions.ConditionType{
		conditions.ConditionType(DPUCondReady),
		conditions.ConditionType(DPUCondProvisioned),
	}, DPUHealthConditions...)

	// DPUOwnedConditions are all conditions the DPU controller is
	// authoritative for. The step conditions are owned but not seeded: each
	// is written by the phase that completes the step. OSInstalled,
	// InterfaceInitialized, HostNetworkReady, FWConfigured and Error are
	// reported by the install interface and are not owned. BMCDiagnostics
	// is stored by its own patch under an optimistic lock and is not owned.
	DPUOwnedConditions = append(append([]conditions.ConditionType{}, DPUConditions...),
		conditions.ConditionType(DPUCondInitialized),
		conditions.ConditionType(DPUCondPending),
		conditions.ConditionType(DPUCondBFBReady),
		conditions.ConditionType(DPUCondBlueFieldSoftwareReady),
		conditions.ConditionType(DPUCondDPUFlavorExists),
		conditions.ConditionType(DPUCondDPUFlavorRendered),
		conditions.ConditionType(DPUCondNodeEffectReady),
		conditions.ConditionType(DPUCondBFBPrepared),
		conditions.ConditionType(DPUCondFWArmRestarted),
		conditions.ConditionType(DPUCondFWBMCRShimRequested),
		conditions.ConditionType(DPUCondFWBMCRShimStalled),
		conditions.ConditionType(DPUCondFwBundleSubmitted),
		conditions.ConditionType(DPUCondFwBundleUpdated),
		conditions.ConditionType(DPUCondFwBundleActivated),
		conditions.ConditionType(DPUCondFwBundleArmShutdown),
		conditions.ConditionType(DPUCondFwBundleVerified),
		conditions.ConditionType(DPUCondBFBTransferred),
		conditions.ConditionType(DPUCondIsoTransferred),
		conditions.ConditionType(DPUCondConfigTransferred),
		conditions.ConditionType(DPUCondVirtualMediaInserted),
		conditions.ConditionType(DPUCondChangeBootTarget),
		conditions.ConditionType(DPUCondChassisReset),
		conditions.ConditionType(DPUCondRebooted),
		conditions.ConditionType(DPUCondDPUClusterReady),
		conditions.ConditionType(DPUCondUpgraded),
		conditions.ConditionType(DPUCondDPUConfig),
		conditions.ConditionType(DPUCondServiceReadiness),
		conditions.ConditionType(DPUCondNodeEffectRemoved),
		conditions.ConditionType(DPUCondDeleting),
		conditions.ConditionType(DPUCondArmForceRestarted),
		conditions.ConditionType(DPUCondBMCForceRestarted),
		conditions.ConditionType(DPUCondReconfiguring),
		conditions.ConditionType(DPUCondOOBNetworkReady),
	)
)

// DPUOperationalConditionType represents operational readiness condition types
type DPUOperationalConditionType string

const (
	// DPUOperationalCondReady is the summary condition indicating overall
	// operational readiness
	DPUOperationalCondReady DPUOperationalConditionType = "OperationalReady"
	// DPUOperationalCondNodeProblemsReady indicates whether the DPU node has
	// problems reported by node-problem-detector
	DPUOperationalCondNodeProblemsReady DPUOperationalConditionType = "NodeProblemsReady"
	// DPUOperationalCondDPUServiceCriticalPodsReady indicates whether critical
	// DPU service pods are ready
	DPUOperationalCondDPUServiceCriticalPodsReady DPUOperationalConditionType = "DPUServiceCriticalPodsReady"
	// DPUOperationalCondDPUServiceNonCriticalPodsReady indicates whether
	// non-critical DPU service pods are ready
	DPUOperationalCondDPUServiceNonCriticalPodsReady DPUOperationalConditionType = "DPUServiceNonCriticalPodsReady"
	// DPUOperationalCondDPUServiceInterfacesReady indicates whether DPU
	// service interfaces are ready
	DPUOperationalCondDPUServiceInterfacesReady DPUOperationalConditionType = "DPUServiceInterfacesReady"
	// DPUOperationalCondDPUServiceChainsReady indicates whether DPU service
	// chains are ready
	DPUOperationalCondDPUServiceChainsReady DPUOperationalConditionType = "DPUServiceChainsReady"
)

type DPUInfoConditionType string

const (
	ReadyForReboot DPUInfoConditionType = "ReadyForReboot"
)

type DPUConditionMessage string

const (
	// DPUCondMessageModeUpdate is the message for updating the DPU mode in
	// gNOI interface
	DPUCondMessageModeUpdate DPUConditionMessage = "DPU switches from NIC mode to DPU mode"
	// DPUCondMessageRebootFinishedForModeUpdate is the message for rebooting
	// the DPU for mode update
	DPUCondMessageRebootFinishedForModeUpdate DPUConditionMessage = "Reboot finished for DPU mode update"
)

// Keep in sync with
// deploy/charts/dpu-networking/charts/node-problem-detector/templates/configmap.yaml
const (
	// NPDConditionKernelDeadlock indicates the node is in a kernel
	// deadlock state.
	NPDConditionKernelDeadlock corev1.NodeConditionType = "KernelDeadlock"
	// NPDConditionReadonlyFilesystem indicates the filesystem is read-only.
	NPDConditionReadonlyFilesystem corev1.NodeConditionType = "ReadonlyFilesystem"
	// NPDConditionOVSvSwitchdHealthy indicates the ovs-vswitchd service
	// is running
	NPDConditionOVSvSwitchdHealthy corev1.NodeConditionType = "OVSvSwitchdHealthy"
	// NPDConditionOVSDBHealthy indicates the ovsdb-server service is running
	NPDConditionOVSDBHealthy corev1.NodeConditionType = "OVSDBHealthy"
	// NPDConditionOVSHealthy indicates OVS processes have not been OOM
	// killed recently
	NPDConditionOVSHealthy corev1.NodeConditionType = "OVSHealthy"
	// NPDConditionUplinkHealthy indicates the physical uplink interface is up
	NPDConditionUplinkHealthy corev1.NodeConditionType = "UplinkHealthy"
	// NPDConditionPFRepresentorsHealthy indicates host PF representors are
	// present on the DPU eswitch
	NPDConditionPFRepresentorsHealthy corev1.NodeConditionType = "PFRepresentorsHealthy"
	// NPDConditionMTUConfigured indicates network MTU is correctly configured
	NPDConditionMTUConfigured corev1.NodeConditionType = "MTUConfigured"
)

// GetNodeProblemDetectorConditions returns all expected
// node-problem-detector condition types that should be present on DPUCluster
// nodes for health monitoring.
func GetNodeProblemDetectorConditions() []string {
	return []string{
		string(NPDConditionKernelDeadlock),
		string(NPDConditionReadonlyFilesystem),
		string(NPDConditionOVSvSwitchdHealthy),
		string(NPDConditionOVSDBHealthy),
		string(NPDConditionOVSHealthy),
		string(NPDConditionUplinkHealthy),
		string(NPDConditionPFRepresentorsHealthy),
		string(NPDConditionMTUConfigured),
	}
}

type DPUInstallInterfaceType string

const (
	InstallViaGNOI      DPUInstallInterfaceType = "gNOI"
	InstallViaHostAgent DPUInstallInterfaceType = "hostAgent"
	InstallViaRedFish   DPUInstallInterfaceType = "redfish"
	InstallViaMock      DPUInstallInterfaceType = "mock"
)

// DeploymentMode describes the cluster deployment model for provisioning
// (zero-trust vs host-trusted). This type is intentionally duplicated from
// operator/v1alpha1.DeploymentMode: the provisioning API must not import the
// operator API group. Keep values and semantics aligned with
// DPFOperatorConfig.spec.deploymentMode.
type DeploymentMode string

const (
	DeploymentModeZeroTrust   DeploymentMode = "zero-trust"
	DeploymentModeHostTrusted DeploymentMode = "host-trusted"
)

func (ct DPUConditionType) String() string {
	return string(ct)
}

var _ conditions.GetSet = &DPU{}

// GetConditions returns the conditions of the DPUService.
func (s *DPU) GetConditions() []metav1.Condition {
	return s.Status.Conditions
}

// SetConditions sets the conditions of the DPUService.
func (s *DPU) SetConditions(conditions []metav1.Condition) {
	s.Status.Conditions = conditions
}

type K8sCluster struct {
	// Name is the name of the DPUs Kubernetes cluster
	// +kubebuilder:validation:XValidation:rule="self==oldSelf", message="Value is immutable"
	// +optional
	Name string `json:"name,omitempty"`
	// Namespace is the tenants namespace name where the Kubernetes cluster
	// will be deployed
	// +kubebuilder:validation:XValidation:rule="self==oldSelf", message="Value is immutable"
	// +optional
	Namespace string `json:"namespace,omitempty"`

	ClusterSpec `json:",inline"`
}

// DPUSpec defines the desired state of DPU
// +kubebuilder:validation:XValidation:rule="has(self.bfb) != has(self.blueFieldSoftware)",message="exactly one of bfb or blueFieldSoftware must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.cluster) || !has(self.cluster.nodeLabels) || !has(self.nodeEffect.nodeLabels) || self.nodeEffect.nodeLabels.all(k, !(k in self.cluster.nodeLabels))",message="a label key must not be set in both cluster.nodeLabels and nodeEffect.nodeLabels"
// +kubebuilder:validation:XValidation:rule="!has(self.cluster) || !has(self.cluster.nodeAnnotations) || !has(self.nodeEffect.nodeAnnotations) || self.nodeEffect.nodeAnnotations.all(k, !(k in self.cluster.nodeAnnotations))",message="an annotation key must not be set in both cluster.nodeAnnotations and nodeEffect.nodeAnnotations"
type DPUSpec struct {
	// Specifies the DPUNode this DPU belongs to
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="Value is immutable"
	// +required
	DPUNodeName string `json:"dpuNodeName"`

	// Specifies the name of the DPUDevice this DPU is associated with
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="Value is immutable"
	// +kubebuilder:validation:MinLength=1
	// +required
	DPUDeviceName string `json:"dpuDeviceName"`

	// Specifies name of the bfb CR to use for this DPU
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	BFB *string `json:"bfb,omitempty"`

	// Specifies the name of the BlueFieldSoftware CR to use for this DPU
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	BlueFieldSoftware *string `json:"blueFieldSoftware,omitempty"`

	// The serial number of the DPU
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="Value is immutable"
	// +kubebuilder:validation:MinLength=1
	// +required
	SerialNumber string `json:"serialNumber"`

	// The PCI device related DPU
	// Example: "0000-03-00", "03-00"
	// +kubebuilder:validation:Pattern=`^([0-9a-fA-F]{4}[-])?[0-9a-fA-F]{2}[-][0-9a-fA-F]{2}$`
	// +optional
	PCIAddress *string `json:"pciAddress,omitempty"`

	// Specifies how changes to the DPU should affect the Node
	// +required
	NodeEffect NodeEffect `json:"nodeEffect"`

	// Specifies details on the K8S cluster to join
	// +optional
	Cluster K8sCluster `json:"cluster,omitempty"`

	// DPUFlavor is the name of the DPUFlavor that will be used to
	// deploy the DPU.
	// +kubebuilder:validation:XValidation:rule="self==oldSelf", message="Value is immutable"
	// +kubebuilder:validation:MinLength=1
	// +required
	DPUFlavor string `json:"dpuFlavor"`

	// AstraEnabled indicates whether E/W NIC configuration (Astra) is enabled
	// +optional
	AstraEnabled *bool `json:"astraEnabled,omitempty"`

	// SecureBoot specifies whether UEFI Secure Boot should be enabled.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf", message="Value is immutable"
	SecureBoot *bool `json:"secureBoot,omitempty"`

	// BMCIP is the ip address of the DPU BMC
	//
	// Deprecated: Use BMCIP from DPUDevice instead.
	// +optional
	BMCIP string `json:"bmcIP,omitempty"`
}

// Reasons reported on DPUStatus.Outdated.Reason. Exactly one of these is set
// at a time, corresponding to the first-precedence diverged field.
// The first four indicate disruptive drift requiring reprovisioning;
// DPUOutdatedReasonDPUFlavorConfig indicates config-only DPUFlavor spec drift
// that can be applied via in-place reconfiguration.
const (
	DPUOutdatedReasonBFB               = "OutdatedBFB"
	DPUOutdatedReasonDPUFlavor         = "OutdatedDPUFlavor"
	DPUOutdatedReasonSecureBoot        = "OutdatedSecureBoot"
	DPUOutdatedReasonBlueFieldSoftware = "OutdatedBlueFieldSoftware"
	DPUOutdatedReasonDPUFlavorConfig   = "OutdatedDPUFlavorConfig"
)

// DPUReasonWaitingForBFBRegistry is the reason of the BFBPrepared condition
// while a serving bfb-registry replica of the node-local layout does not
// have the files of the DPU yet.
const DPUReasonWaitingForBFBRegistry = "WaitingForBFBRegistry"

// DPUOutdated reports that the DPU has drifted from its owning DPUSet's
// DPUTemplate or its referenced DPUFlavor's spec. The struct is presence-based:
// when the DPU matches the template and applied flavor generation,
// DPUStatus.Outdated is nil. The DPUSet controller is the sole writer.
type DPUOutdated struct {
	// TimeStamp records when this drift was first observed for the current
	// Reason. It is preserved across reconciles as long as Reason is unchanged.
	// +required
	TimeStamp metav1.Time `json:"timeStamp"`

	// Reason is the machine-readable drift code (e.g. OutdatedBFB or
	// OutdatedDPUFlavorConfig). When more than one field has drifted, Reason
	// reports the first in fixed precedence order: BFB -> DPUFlavor ->
	// SecureBoot -> BlueFieldSoftware -> DPUFlavorConfig.
	// +required
	Reason string `json:"reason"`

	// Message is a human-readable summary that lists the detected drift,
	// e.g. "DPU template has changed (BFB: bfb-v1 -> bfb-v2, DPUFlavor: ...)"
	// or "DPUFlavor spec has changed (generation 1 -> 2).".
	// +required
	Message string `json:"message"`
}

// DPUReconfigStatus is the in-place reconfig state of one DPU.
// DPUSet is the only writer.
type DPUReconfigStatus struct {
	// InProgress permits the DPU controller to jump to Node Effect. It is
	// cleared when this DPU is Ready again for this round. Do not set it
	// together with a disruptive Outdated reason.
	// +optional
	InProgress *bool `json:"inProgress,omitempty"`

	// Round is the DPUSet round assigned when InProgress was set.
	// Zero means InProgress has not been set for a round.
	// +optional
	// +kubebuilder:validation:Minimum=1
	Round int32 `json:"round,omitempty"`

	// CompletedRound is the last round that reached Ready. Zero means this DPU
	// has not finished an in-place round. While it equals DPUSet
	// status.dpuReconfig.round, this DPU is not started again for the
	// same annotation.
	// +optional
	// +kubebuilder:validation:Minimum=1
	CompletedRound int32 `json:"completedRound,omitempty"`
}

// DPUStatus defines the observed state of DPU
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.identityMode) || (has(self.identityMode) && self.identityMode == oldSelf.identityMode)",message="identityMode is immutable once set: can only transition from unset to a value"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.ipFamilyPolicy) || (has(self.ipFamilyPolicy) && self.ipFamilyPolicy == oldSelf.ipFamilyPolicy)",message="ipFamilyPolicy is immutable once set: can only transition from unset to a value"
type DPUStatus struct {
	// The current state of DPU.
	// +kubebuilder:default=Initializing
	// +optional
	Phase DPUPhase `json:"phase,omitempty"`

	// PreviousPhase is the last non-empty Phase before the current Phase, set
	// by the controller when Phase transitions. It may be unset during early
	// initialization (empty Phase) or until the first transition from a
	// non-empty Phase. Internal controller tracking only.
	// +optional
	PreviousPhase DPUPhase `json:"previousPhase,omitempty"`

	// Outdated, when present, indicates the DPU has drifted from its owning
	// DPUSet's DPUTemplate (disruptive, needs reprovisioning) or from its
	// referenced DPUFlavor's spec (OutdatedDPUFlavorConfig, needs in-place
	// reconfiguration). Set by the DPUSet controller; absent when up to date.
	// +optional
	Outdated *DPUOutdated `json:"outdated,omitempty"`

	// Conditions represents the provisioning lifecycle conditions.
	// +optional
	Conditions []metav1.Condition `json:"conditions"`

	// OperationalConditions represents aggregated operational readiness
	// conditions. These conditions reflect the runtime health and readiness of
	// DPU services and node health, separate from the provisioning lifecycle
	// represented by Conditions.
	// +listType=map
	// +listMapKey=type
	// +optional
	OperationalConditions []metav1.Condition `json:"operationalConditions,omitempty"`

	// BFBFile is the path to the BFB file
	// +optional
	BFBFile string `json:"bfbFile,omitempty"`

	// BFCFGFile is the path to the bf.cfg
	// +optional
	BFCFGFile string `json:"bfCFGFile,omitempty"`

	// bfb version of this DPU
	// +optional
	BFBVersion string `json:"bfbVersion,omitempty"`

	// DPF version used to install this DPU
	// +kubebuilder:validation:XValidation:rule="self==oldSelf", message="Value is immutable"
	// +optional
	DPFVersion *string `json:"dpfVersion,omitempty"`

	// pci device information of this DPU
	// +optional
	PCIDevice string `json:"pciDevice,omitempty"`

	// whether require reset of DPU
	// +optional
	RequiredReset *bool `json:"requiredReset,omitempty"`

	// the firmware information of DPU
	// +optional
	Firmware Firmware `json:"firmware,omitempty"`

	// The DPU node's IP addresses
	// +optional
	Addresses []corev1.NodeAddress `json:"addresses,omitempty"`

	// IPFamilyPolicy is the IP family this DPU runs with: IPv4, IPv6 or
	// DualStack. The provisioning controller sets it from the status.ipFamilies
	// of the DPU's cluster, not from DPFOperatorConfig, once the DPU has a
	// cluster. It never changes. Empty means IPv4.
	// +optional
	IPFamilyPolicy IPFamilyPolicy `json:"ipFamilyPolicy,omitempty"`

	// the name of the interface which will be used to install the bfb image,
	// and communicate with DPU, can be one of hostAgent,redfish
	// +kubebuilder:validation:Enum=gNOI;hostAgent;redfish
	// +optional
	DPUInstallInterface *string `json:"dpuInstallInterface,omitempty"`

	// Indicates that node effect was triggered by
	// post-provisioning label changes
	// +optional
	PostProvisioningNodeEffect *bool `json:"postProvisioningNodeEffect,omitempty"`

	// PostProvisioningDPUConfig must be set before entering Node Effect for an
	// in-place flavor reconfig, so Node Effect exits to Upgrade (and then DPU
	// Config) instead of Initialize Interface. The DPU controller owns this
	// field. If both this and PostProvisioningNodeEffect would be set, only
	// this one is set.
	// +optional
	PostProvisioningDPUConfig *bool `json:"postProvisioningDPUConfig,omitempty"`

	// DPUReconfig is the in-place reconfig round state for this DPU. DPUSet
	// writes it. The DPU controller reads inProgress and does not write these
	// fields. Nil means no round has been assigned.
	// +optional
	DPUReconfig *DPUReconfigStatus `json:"dpuReconfig,omitempty,omitzero"`

	// ObservedGeneration records the Generation observed on the object
	// the last time it was patched.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// The type of the DPU
	// +kubebuilder:validation:Enum=Unknown;BlueField2;BlueField3;BlueField4;BlueField4CMX
	// +kubebuilder:default=Unknown
	// +optional
	DPUType DPUType `json:"dpuType,omitempty"`

	// AgentLastStartupTime is the time when the DPU agent was last started.
	// This is copied from agentStatus.lastStartupTime.
	// +optional
	AgentLastStartupTime *metav1.Time `json:"agentLastStartupTime,omitempty"`

	// AgentStatus contains the information reported from inside the DPU
	// +optional
	AgentStatus *AgentStatus `json:"agentStatus,omitempty"`

	// RebootStatus contains host reboot progress.
	// DPU controller derives user-facing DPUCondRebooted from this status.
	// +optional
	RebootStatus *RebootStatus `json:"rebootStatus,omitempty"`

	// The mode of the DPU
	// +kubebuilder:default=dpu
	// +optional
	DPUMode DpuModeType `json:"dpuMode,omitempty"`

	// DeploymentMode is copied from DPFOperatorConfig.spec.deploymentMode by
	// the controller. This field is read-only for users.
	// +kubebuilder:validation:Enum=zero-trust;host-trusted
	// +optional
	DeploymentMode DeploymentMode `json:"deploymentMode,omitempty"`

	// Hostless indicates that the DPU is attached to a system-managed synthetic
	// DPUNode rather than a physical host.
	// +optional
	Hostless bool `json:"hostless,omitempty"`

	// SecureBoot indicates the current UEFI Secure Boot state.
	// +optional
	SecureBoot *SecureBootStatus `json:"secureBoot,omitempty"`

	// IdentityMode records which authentication mechanism the DPU Agent uses to
	// reach the management-cluster kube-apiserver. Stamped exactly once by
	// the DPU controller during phase Initializing (nil guard); immutable
	// thereafter. Pre-SPIFFE legacy DPUs have IdentityMode unset (nil) which
	// consumers MUST treat semantically as bootstrap-token.
	// +kubebuilder:validation:Enum=spiffe;bootstrap-token
	// +optional
	IdentityMode *IdentityMode `json:"identityMode,omitempty"`

	// The task ID of the last task performed on the DPU BMC
	// +optional
	RedfishTaskID *string `json:"redfishTaskId,omitempty"`

	// PendingFirmwareRebootType is the reboot still owed for firmware the BMC
	// has staged. It is raised in the same status update that stores
	// redfishTaskId and is never lowered from ACPowerCycle to HostReset. It is
	// cleared only when the action it names succeeds. Set only on
	// BlueField4CMX.
	// +kubebuilder:validation:Enum=HostReset;ACPowerCycle
	// +optional
	PendingFirmwareRebootType FirmwareRebootType `json:"pendingFirmwareRebootType,omitempty"`

	// BMCLastResetTimeBeforeRestart is the Manager LastResetTime read right
	// before the BMC accepted a restart request: the BMC Force Restart phase
	// on BlueField4, or the Node AC cycle of the firmware update on
	// BlueField4CMX. It is set only once the request is accepted, so a set
	// value means the restart was requested. It is not kept up to date; the
	// controller treats a different value reported by the BMC as the sign
	// that the restart has completed.
	// +optional
	BMCLastResetTimeBeforeRestart *string `json:"bmcLastResetTimeBeforeRestart,omitempty"`

	// HostPrivilegeConfig tracks BF4 HostPrivilegeConfig PATCH verification
	// and retry progress during Config FW Parameters. It is cleared when the
	// DPU leaves that phase.
	// +optional
	HostPrivilegeConfig *HostPrivilegeConfigStatus `json:"hostPrivilegeConfig,omitempty"`

	// BMCDiagnostics is the state of BMC diagnostics collection for this DPU.
	// +optional
	BMCDiagnostics *BMCDiagnosticsStatus `json:"bmcDiagnostics,omitempty"`
}

// HostPrivilegeConfigStatus tracks BF4 HostPrivilegeConfig PATCH verification
// and retry progress while the DPU is in Config FW Parameters.
type HostPrivilegeConfigStatus struct {
	// Attempts is the number of HostPrivilegeConfig PATCH requests accepted
	// (HTTP 200) by the BMC during the current Config FW Parameters pass.
	// +optional
	// +kubebuilder:validation:Minimum=1
	Attempts int32 `json:"attempts,omitempty"`

	// LastPatchTime is when the last accepted HostPrivilegeConfig PATCH was
	// sent. The controller waits before reading the pending value back,
	// because the BMC samples the NIC only every 30 seconds.
	// +optional
	LastPatchTime *metav1.Time `json:"lastPatchTime,omitempty"`
}

// BMCDiagnosticsStatus is the state of BMC diagnostics collection for a DPU.
// The progress and the result of the collection are in the BMCDiagnostics
// condition.
type BMCDiagnosticsStatus struct {
	// Job is the name of the current or last collection Job, in the namespace
	// of the DPU.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Job string `json:"job,omitempty"`
	// Trigger is what started that collection: failure, when the DPU entered
	// the Error phase, or request, when a user set the
	// collect-bmc-diagnostics annotation.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Trigger string `json:"trigger,omitempty"`
	// FailureCollected is false from the moment the DPU enters the Error
	// phase until a collection is accepted for that failure, and true from
	// then on. It is not set for a DPU that has not failed.
	// +optional
	FailureCollected *bool `json:"failureCollected,omitempty"`
}

// FirmwareRebootType is the reboot that promotes staged firmware.
type FirmwareRebootType string

const (
	// FirmwareRebootTypeHostReset is ComputerSystem.Reset on the host system.
	FirmwareRebootTypeHostReset FirmwareRebootType = "HostReset"
	// FirmwareRebootTypeACPowerCycle is the Node AC cycle. It promotes every
	// staged image, including the ones a host reset promotes.
	FirmwareRebootTypeACPowerCycle FirmwareRebootType = "ACPowerCycle"
)

type Firmware struct {
	// BMC is the used BMC firmware version
	BMC string `json:"bmc,omitempty"`
	// NIC is the used NIC firmware version
	NIC string `json:"nic,omitempty"`
	// UEFI is the used UEFI firmware version
	UEFI string `json:"uefi,omitempty"`
}

// RebootMethodType is the type of reset/reboot required after NVConfig or
// firmware changes. Set by the DPU agent. Most values align with NVIDIA
// BlueField Reset and Reboot Procedures (mlxfwreset levels).
// +kubebuilder:validation:Enum=Unknown;NoAction;PowerCycle;SystemReboot;SystemLevelReset;FirmwareReset;DPUWarmReboot
type RebootMethodType string

const (
	// RebootMethodUnknown is the initial value set by the DPU agent on startup
	// before HandleReboot determines the actual method. It prevents the
	// controller from acting on a stale RebootMethod left over from a previous
	// agent session.
	RebootMethodUnknown RebootMethodType = "Unknown"
	// RebootMethodNoAction indicates no reset or reboot is required.
	RebootMethodNoAction RebootMethodType = "NoAction"
	// RebootMethodPowerCycle indicates a full server power cycle (cold boot)
	// is required.
	RebootMethodPowerCycle RebootMethodType = "PowerCycle"
	// RebootMethodSystemReboot firmware update without full server power cycle.
	RebootMethodSystemReboot RebootMethodType = "SystemReboot"
	// RebootMethodSystemLevelReset firmware configuration changes to
	// take effect.
	RebootMethodSystemLevelReset RebootMethodType = "SystemLevelReset"
	// RebootMethodFirmwareReset driver restart and PCI reset.
	RebootMethodFirmwareReset RebootMethodType = "FirmwareReset"
	// RebootMethodDPUWarmReboot indicates the DPU OS is rebooting itself to
	// apply configuration changes (e.g. grub kernel parameters) that do not
	// originate from firmware or NVConfig. The provisioning controller should
	// stay in the current phase and wait for the agent to come back.
	RebootMethodDPUWarmReboot RebootMethodType = "DPUWarmReboot"
)

type AgentStatus struct {
	// LastStartupTime is the time when the DPU was last started
	// +optional
	LastStartupTime *metav1.Time `json:"lastStartupTime,omitempty"`

	// InitialBootID is the boot ID of the DPU OS during the first boot
	//
	// Deprecated: the DPU agent keeps this on the DPU and no longer
	// reports it. Kept only for older agents.
	InitialBootID *string `json:"initialBootID,omitempty"`

	// RebootMethod is the type of reset/reboot set by the DPU agent
	// See enum values in RebootMethodType.
	// No default is set intentionally: nil means "check not run or not
	// applicable" (e.g. legacy flow, or agent has not run the check yet); a
	// non-nil value means the check ran and this is the result.
	// +optional
	RebootMethod *RebootMethodType `json:"rebootMethod,omitempty"`

	// LastObservedPendingNVConfig stores the last pending NVConfig parameters
	// seen during reboot-method discovery on this boot. It is used on the next
	// boot to ignore repeated parameters that remained unchanged across boots.
	//
	// Deprecated: the DPU agent keeps this on the DPU and no longer
	// reports it. Kept only for older agents.
	// +optional
	LastObservedPendingNVConfig *PendingNVConfigState `json:"lastObservedPendingNvconfig,omitempty"`

	// RebootSequenceCount is the length of the current non-NoAction
	// RebootMethod sequence: it counts the consecutive DPU boots on which the
	// agent concluded a RebootMethod other than NoAction, and resets to 0 when
	// the agent concludes NoAction. Repeated agent runs in the same boot do
	// not increment it. Used with RebootMethod to bound host reboot loops.
	// +optional
	// +kubebuilder:validation:Minimum=0
	RebootSequenceCount *int32 `json:"rebootSequenceCount,omitempty"`

	// KubeletVersion represents the kubelet version running on the DPU.
	KubeletVersion *string `json:"kubeletVersion,omitempty"`

	// Version is set by an agent that can GET the live DPUFlavor and start a
	// second Run(). Empty means an old agent; do not start in-place reconfig
	// for this DPU.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Version string `json:"version,omitempty"`

	// AppliedFlavorGeneration is the metadata.generation of the DPUFlavor this
	// Run() applied. Generation advances only with the spec, so it identifies
	// the applied spec, not metadata-only writes. Used by the DPUSet controller
	// to detect config-only flavor drift (OutdatedDPUFlavorConfig). Zero means
	// the agent has not reported an applied flavor yet.
	// +optional
	// +kubebuilder:validation:Minimum=1
	AppliedFlavorGeneration int64 `json:"appliedFlavorGeneration,omitempty"`

	// PreInstall holds agent-reported status for work done before OS install
	// in the reprovisioning process.
	// +optional
	PreInstall *AgentPreInstallStatus `json:"preInstall,omitempty"`
	// TrustBundleHash is the bundle-hash value last applied by the DPU agent.
	// +optional
	TrustBundleHash *string `json:"trustBundleHash,omitempty"`

	// TrustBundleLastUpdateTime is when the trust bundle was last updated by
	// the DPU agent.
	// +optional
	TrustBundleLastUpdateTime *metav1.Time `json:"trustBundleLastUpdateTime,omitempty"`

	// Clock is the DPU clock compared against the host clock, recorded while
	// the DPU agent was acquiring its identity. A DPU whose clock is skewed
	// cannot verify the API server certificate, so it never obtains the
	// identity it would need to report this itself. Set by the host agent, in
	// trusted-host mode only.
	// +optional
	Clock *ClockStatus `json:"clock,omitempty"`

	// Conditions contains the conditions reported from inside the DPU
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Spiffe contains the SPIFFE heartbeat status reported by the DPU Agent
	// when running in SPIFFE identity mode.
	// +optional
	Spiffe *SpiffeStatus `json:"spiffe,omitempty"`

	// hostOSInit reports terminal host OS init release status from the DPU
	// agent. Unset while the agent is polling or has not
	// reached ReleaseHostOSInit.
	// +optional
	HostOSInit *HostOSInitStatus `json:"hostOSInit,omitempty"`

	// ewnicRuntimeConfig reports E/W NIC runtime configuration on this boot.
	// The DPU agent sets it when NIC provisioning starts; when set, the
	// controller waits for runtime configuration before leaving DPU Config.
	// Unset means runtime configuration is not required.
	// +optional
	EWNICRuntimeConfig *EWNICRuntimeConfigStatus `json:"ewnicRuntimeConfig,omitempty"`

	// OOBNetwork reports the addresses and default routes on oob_net0 and
	// the DPU's DNS servers. The controller uses it to set OOBNetworkReady.
	//
	//   - Omitted: no report received. IPv4 allows this for compatibility
	//     with older agents. IPv6 and DualStack require a report.
	//   - {}: the agent has started but its first check is still pending.
	//   - {"addresses": []}: the check found no usable addresses.
	//
	// On agent restart, the last completed report remains in place until
	// the agent reports new results.
	// +optional
	OOBNetwork *OOBNetworkStatus `json:"oobNetwork,omitempty"`
}

// IPFamilyPolicy is the IP family of a DPU: IPv4, IPv6 or DualStack.
// +kubebuilder:validation:Enum=IPv4;IPv6;DualStack
type IPFamilyPolicy string

const (
	// IPFamilyPolicyIPv4 is IPv4 only.
	IPFamilyPolicyIPv4 IPFamilyPolicy = "IPv4"
	// IPFamilyPolicyIPv6 is IPv6 only.
	IPFamilyPolicyIPv6 IPFamilyPolicy = "IPv6"
	// IPFamilyPolicyDualStack is IPv6 and IPv4, with IPv6 preferred.
	IPFamilyPolicyDualStack IPFamilyPolicy = "DualStack"
)

// IPFamilyPolicyFor returns the policy of a DPU cluster from its families,
// preferred first: IPv4 for [IPv4], IPv6 for [IPv6] and DualStack for
// [IPv6, IPv4]. It reports false for an empty or any other list.
func IPFamilyPolicyFor(families []corev1.IPFamily) (IPFamilyPolicy, bool) {
	v4, v6 := corev1.IPv4Protocol, corev1.IPv6Protocol
	switch {
	case slices.Equal(families, []corev1.IPFamily{v4}):
		return IPFamilyPolicyIPv4, true
	case slices.Equal(families, []corev1.IPFamily{v6}):
		return IPFamilyPolicyIPv6, true
	case slices.Equal(families, []corev1.IPFamily{v6, v4}):
		return IPFamilyPolicyDualStack, true
	}
	return "", false
}

// Families returns the IP families of the policy, preferred first: [IPv4],
// [IPv6] or [IPv6, IPv4]. An empty policy is IPv4.
func (p IPFamilyPolicy) Families() []corev1.IPFamily {
	switch p {
	case IPFamilyPolicyIPv6:
		return []corev1.IPFamily{corev1.IPv6Protocol}
	case IPFamilyPolicyDualStack:
		return []corev1.IPFamily{corev1.IPv6Protocol, corev1.IPv4Protocol}
	}
	return []corev1.IPFamily{corev1.IPv4Protocol}
}

// UsesIPv6 reports whether the policy brings up IPv6 on oob_net0: IPv6 and
// DualStack do, IPv4 and an empty policy don't.
func (p IPFamilyPolicy) UsesIPv6() bool {
	return p == IPFamilyPolicyIPv6 || p == IPFamilyPolicyDualStack
}

// OOBNetworkStatus is the state of oob_net0 that the DPU agent reports.
type OOBNetworkStatus struct {
	// Addresses are the global addresses on oob_net0. Temporary (privacy)
	// addresses, and addresses still in duplicate address detection, are left
	// out. An omitted list means the check is pending. An empty list means
	// the agent completed the check and found no usable addresses.
	// +kubebuilder:validation:MinItems=0
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Addresses *[]OOBAddress `json:"addresses,omitempty"`

	// DNSServers are the DNS servers the DPU uses, in canonical text form.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=64
	// +listType=atomic
	// +optional
	DNSServers []string `json:"dnsServers,omitempty"`
}

// Readiness returns AgentNotReporting until the agent completes a check.
// An explicit empty address list is a completed check and yields FamilyMissing.
// Each required family needs a global address and a default route. A DNS
// server in any one of those families is sufficient.
func (s *OOBNetworkStatus) Readiness(families []corev1.IPFamily) (OOBNetworkReason, string) {
	if s == nil || s.Addresses == nil {
		return OOBNetworkAgentNotReporting, "the DPU agent hasn't reported oob_net0 yet"
	}
	for _, family := range families {
		hasAddress, hasRoute := false, false
		for _, address := range *s.Addresses {
			if address.Family == family {
				hasAddress = true
				hasRoute = hasRoute || (address.DefaultRoute != nil && *address.DefaultRoute)
			}
		}
		switch {
		case !hasAddress:
			return OOBNetworkFamilyMissing, fmt.Sprintf("oob_net0 has no usable %s address", family)
		case !hasRoute:
			return OOBNetworkNoDefaultRoute, fmt.Sprintf("oob_net0 has no %s default route", family)
		}
	}
	for _, server := range s.DNSServers {
		if address, err := netip.ParseAddr(server); err == nil && slices.Contains(families, ipFamilyOf(address)) {
			return OOBNetworkFamiliesReady, ""
		}
	}
	if len(families) == 1 {
		return OOBNetworkNoDNSServer, fmt.Sprintf("the DPU has no %s DNS server", families[0])
	}
	return OOBNetworkNoDNSServer, "the DPU has no DNS server"
}

// ipFamilyOf returns the IP family of an address.
func ipFamilyOf(address netip.Addr) corev1.IPFamily {
	if address.Unmap().Is4() {
		return corev1.IPv4Protocol
	}
	return corev1.IPv6Protocol
}

// OOBAddress is a global address on oob_net0.
type OOBAddress struct {
	// Address is the address in canonical text form.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=39
	// +required
	Address string `json:"address,omitempty"`

	// Family is the IP family of the address.
	// +kubebuilder:validation:Enum=IPv4;IPv6
	// +required
	Family corev1.IPFamily `json:"family,omitempty"`

	// DefaultRoute tells whether oob_net0 has a default route in this family.
	// +required
	DefaultRoute *bool `json:"defaultRoute,omitempty"`
}

// OOBNetworkReason is a reason of the DPU's OOBNetworkReady condition that
// comes from agentStatus.oobNetwork.
type OOBNetworkReason string

const (
	// OOBNetworkAgentNotReporting means the agent has not yet reported
	// the result of an OOB network check.
	OOBNetworkAgentNotReporting OOBNetworkReason = "AgentNotReporting"
	// OOBNetworkFamiliesReady means that every family of the policy has a
	// global address on oob_net0 and a default route, and that DNS is set.
	OOBNetworkFamiliesReady OOBNetworkReason = "FamiliesReady"
	// OOBNetworkFamilyMissing means that a family of the policy has no global
	// address on oob_net0.
	OOBNetworkFamilyMissing OOBNetworkReason = "FamilyMissing"
	// OOBNetworkNoDefaultRoute means that a family has an address on oob_net0
	// but no default route.
	OOBNetworkNoDefaultRoute OOBNetworkReason = "NoDefaultRoute"
	// OOBNetworkNoDNSServer means that the DPU has no DNS server.
	OOBNetworkNoDNSServer OOBNetworkReason = "NoDNSServer"
)

// EWNICRuntimeConfigStatus reports the result of E/W NIC runtime configuration.
// configuredDevices + len(failedDevices) < discoveredDevices means the first
// runtime configuration pass over all devices has not finished yet. An unset
// count means 0.
type EWNICRuntimeConfigStatus struct {
	// discoveredDevices is the number of E/W NIC devices found on this boot.
	// +optional
	DiscoveredDevices *int32 `json:"discoveredDevices,omitempty"`

	// configuredDevices is the number of devices whose last runtime
	// configuration apply succeeded.
	// +optional
	ConfiguredDevices *int32 `json:"configuredDevices,omitempty"`

	// failedDevices lists devices whose last runtime configuration
	// apply failed.
	// +optional
	FailedDevices []EWNICDeviceFailure `json:"failedDevices,omitempty"`
}

// EWNICDeviceFailure describes an E/W NIC device whose runtime
// configuration apply failed.
type EWNICDeviceFailure struct {
	// pciAddress is the device's PCI address without the function number
	// (Domain:Bus:Device, e.g. 0000:03:00), shared by all ports of the device.
	// +required
	PCIAddress *string `json:"pciAddress,omitempty"`

	// reason is a CamelCase reason for the failure,
	// e.g. NoCarrier or ApplyFailed.
	// +required
	Reason *string `json:"reason,omitempty"`

	// message is the error returned for the device, truncated by the DPU agent.
	// +optional
	Message *string `json:"message,omitempty"`
}

// ClockStatus holds two readings of the same instant, taken on the DPU and
// on the host.
type ClockStatus struct {
	// dpuTime is the DPU clock as reported by the DPU agent.
	DPUTime metav1.Time `json:"dpuTime"`

	// hostTime is the host clock when that report arrived. The host is the
	// trusted side of the comparison, so a difference is attributed to the DPU.
	HostTime metav1.Time `json:"hostTime"`
}

// HostOSInitStatus is the agent-reported terminal status for host OS
// init release.
// +kubebuilder:validation:XValidation:rule="(has(self.skipped) ? 1 : 0) + (has(self.succeeded) ? 1 : 0) == 1",message="exactly one of skipped or succeeded must be set"
type HostOSInitStatus struct {
	// skipped indicates release was not required for this DPU.
	// +optional
	Skipped *HostOSInitSkipped `json:"skipped,omitempty"`
	// succeeded indicates host OS init was released or was already cleared.
	// +optional
	Succeeded *HostOSInitSucceeded `json:"succeeded,omitempty"`
}

// HostOSInitSkipped reports that host OS init release was not required.
type HostOSInitSkipped struct {
	// reason is a stable machine-readable outcome code.
	// +optional
	Reason *string `json:"reason,omitempty"`
	// message is a human-readable explanation.
	// +optional
	Message *string `json:"message,omitempty"`
}

// HostOSInitSucceeded reports successful host OS init release.
type HostOSInitSucceeded struct {
	// gate echoes the effective gate used for release.
	// +optional
	Gate ServiceReadinessGate `json:"gate,omitempty"`
}

// IdentityMode records which authentication mechanism the DPU Agent uses to
// reach the management-cluster kube-apiserver. It is immutable once set
// (see DPUStatus.IdentityMode).
type IdentityMode string

const (
	// IdentityModeSpiffe indicates the DPU Agent authenticates with a
	// SPIFFE-issued JWT-SVID.
	IdentityModeSpiffe IdentityMode = "spiffe"
	// IdentityModeBootstrapToken indicates the DPU Agent authenticates with a
	// kubeadm bootstrap token. An unset (nil) IdentityMode is treated
	// semantically as bootstrap-token; no sentinel is declared for the unset
	// case deliberately, to force explicit handling by consumers.
	IdentityModeBootstrapToken IdentityMode = "bootstrap-token"
)

// SpiffeStatus is the DPU Agent's SPIFFE heartbeat sub-status.
type SpiffeStatus struct {
	// LastProbeTime is the wall-clock timestamp the DPU Agent recorded on its
	// most recent successful status report. It is informational and subject to
	// DPU clock skew, so it is not a precise liveness signal on its own.
	// +optional
	LastProbeTime *metav1.Time `json:"lastProbeTime,omitempty"`

	// LastProbeMessage is a structured one-line diagnostic for the most recent
	// self-probe. Unset in the steady-state happy path. Bounded to 256 chars
	// (truncated agent-side).
	// +kubebuilder:validation:MaxLength=256
	// +optional
	LastProbeMessage *string `json:"lastProbeMessage,omitempty"`
}

// AgentPreInstallStatus is agent status for reprovisioning.
type AgentPreInstallStatus struct {
	// AgentReported is set with a timestamp when dpu-agent detects a new DPU
	// CR is created for reprovisioning.
	// +optional
	AgentReported *metav1.Time `json:"agentReported,omitempty"`

	// Conditions contains pre-install conditions (e.g. NVConfigApplied for
	// reprovisioning).
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// PendingNVConfigState is the type of AgentStatus.LastObservedPendingNVConfig.
//
// Deprecated: the DPU agent no longer reports it. Kept only for older agents.
type PendingNVConfigState struct {
	BootID  string                  `json:"bootID,omitempty"`
	Devices []PendingNVConfigDevice `json:"devices,omitempty"`
}

// PendingNVConfigDevice is one device of PendingNVConfigState.
//
// Deprecated: the DPU agent no longer reports it. Kept only for older agents.
type PendingNVConfigDevice struct {
	Device  string                 `json:"device,omitempty"`
	Entries []PendingNVConfigEntry `json:"entries"`
}

// PendingNVConfigEntry is one pending parameter of PendingNVConfigDevice.
//
// Deprecated: the DPU agent no longer reports it. Kept only for older agents.
type PendingNVConfigEntry struct {
	Name    string `json:"name,omitempty"`
	Default string `json:"default,omitempty"`
	Current string `json:"current,omitempty"`
	// NextBoot uses the "next_boot" so this type can be reused for parsing
	// mlxfwrest output
	NextBoot string `json:"next_boot,omitempty"`
}

// RebootStatusPhase is the host reboot progress phase.
// +kubebuilder:validation:Enum=WaitForShutdown;Pending;Succeeded;Failed;Unknown
type RebootStatusPhase string

const (
	// RebootStatusWaitForShutdown means the host reboot is held until the DPU
	// has completed its graceful shutdown. Used in Zero Trust mode for a System
	// Level Reset so the External/Script host reboot is not triggered while the
	// Arm OS is still shutting down.
	RebootStatusWaitForShutdown RebootStatusPhase = "WaitForShutdown"
	// RebootStatusPending means reboot is requested but execution has not
	// started yet (for example, waiting for a manual external reboot trigger).
	RebootStatusPending RebootStatusPhase = "Pending"
	// RebootStatusSucceeded means reboot completed successfully.
	RebootStatusSucceeded RebootStatusPhase = "Succeeded"
	// RebootStatusFailed means reboot execution failed.
	RebootStatusFailed RebootStatusPhase = "Failed"
	// RebootStatusUnknown means reboot execution state cannot be determined.
	RebootStatusUnknown RebootStatusPhase = "Unknown"
)

// RebootStatus stores the host reboot execution status.
type RebootStatus struct {
	// Phase is the current host reboot progress.
	Phase RebootStatusPhase `json:"phase,omitempty"`
	// Method is the recommended reboot method.
	// +optional
	Method *RebootMethodType `json:"method,omitempty"`
	// Reason indicates machine-readable reason for current phase.
	// +optional
	Reason string `json:"reason,omitempty"`
	// Message provides human-readable details for current phase.
	// +optional
	Message string `json:"message,omitempty"`
	// LastTransitionTime is the last update time for reboot status.
	// +optional
	LastTransitionTime *metav1.Time `json:"lastTransitionTime,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:metadata:annotations=helm.sh/resource-policy=keep
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=`.status.conditions[?(@.type=='Ready')].status`
// +kubebuilder:printcolumn:name="Operational",type="string",JSONPath=`.status.operationalConditions[?(@.type=='OperationalReady')].status`
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase",description="phase of the dpu"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// DPU is the Schema for the dpus API
type DPU struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec DPUSpec `json:"spec,omitempty"`

	// +kubebuilder:default={phase: Initializing}
	// +optional
	Status DPUStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// DPUList contains a list of DPU
type DPUList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DPU `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DPU{}, &DPUList{})
}
