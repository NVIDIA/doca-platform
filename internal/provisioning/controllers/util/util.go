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

package util

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	"github.com/nvidia/doca-platform/internal/release"
	"github.com/nvidia/doca-platform/internal/utils/tracing"
	"github.com/nvidia/doca-platform/pkg/dpucluster"

	"github.com/fluxcd/pkg/runtime/patch"
	"google.golang.org/grpc/metadata"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// DPUProvisioningLabelPrefix is the prefix for all DPU provisioning labels and annotations.
	DPUProvisioningPrefix = "provisioning.dpu.nvidia.com/"
	// DPUNodeRebootMethodLabel is the label that specify the reboot method
	DPUNodeRebootMethodLabel = DPUProvisioningPrefix + "reboot-method"
	// DPUNodeAdditionalDPURebootLabel is the label that should be added to a DPUNode to trigger an additional DPU reboot
	// after the BFB is installed.
	DPUNodeAdditionalDPURebootLabel = DPUProvisioningPrefix + "dpu-reboot-after-install"
	// DPUNodeScriptNameLabel is the label that specify the script name for the custom script reboot method.
	DPUNodeScriptNameLabel = DPUProvisioningPrefix + "script-name"
	// DPUSetNameLabel is the label that indicates the name of the DPUSet.
	DPUSetNameLabel = DPUProvisioningPrefix + "dpuset-name"
	// DPUSetNamespaceLabel is the label that indicates the namespace of the DPUSet.
	DPUSetNamespaceLabel = DPUProvisioningPrefix + "dpuset-namespace"
	// DPUSetInPlaceReconfigAnnotation starts one in-place reconfig round when its
	// value is "true" (only DPUs marked OutdatedDPUFlavorConfig) or "force" (all
	// eligible non-disruptive DPUs). Any other value is ignored and left in place.
	DPUSetInPlaceReconfigAnnotation = DPUProvisioningPrefix + "inplace-reconfig"
	// DPUReconfigCompletedReason is set on DPUReconfiguring=False once a DPU
	// returns to Ready after an in-place reconfiguration round.
	DPUReconfigCompletedReason = "ReconfigCompleted"
	// DPUSetCollisionLabelPrefix is the label that indicates that the DPU has a collision with another DPUSet.
	// Full key format: provisioning.dpu.nvidia.com/collision-dpuset-<dpuSetName>
	DPUSetCollisionLabelPrefix = DPUProvisioningPrefix + "collision-dpuset-"
	// DPUDeviceNameLabel is the label that indicates the name of the DPUDevice the DPU is associated with.
	DPUDeviceNameLabel = DPUProvisioningPrefix + "dpudevice-name"
	// DPUDevicePCIAddressLabel is the label that indicates the PCI address of the DPU device.
	DPUDevicePCIAddressLabel = DPUProvisioningPrefix + "dpudevice-pciAddress"
	// DPUDevicePSIDLabel is the label that indicates the PSID of the DPU device.
	DPUDevicePSIDLabel = DPUProvisioningPrefix + "dpudevice-psid"
	// DPUDeviceOPNLabel is the label that indicates the OPN of the DPU device.
	DPUDeviceOPNLabel = DPUProvisioningPrefix + "dpudevice-opn"
	// DPUDeviceNumOfPFsLabel is the label that indicates the number of PFs on the DPU device.
	DPUDeviceNumOfPFsLabel = DPUProvisioningPrefix + "dpudevice-num-of-pfs"
	// DPUDevicePF0NameLabel is the label that indicates the name of the PF0 on the DPU device.
	DPUDevicePF0NameLabel = DPUProvisioningPrefix + "dpudevice-pf0-name"
	// DPUDeviceBMCIPLabel is the label that indicates the BMC IP of the DPU device.
	DPUDeviceBMCIPLabel = DPUProvisioningPrefix + "dpudevice-bmc-ip"
	// DPUDeviceHostlessLabel marks a manually onboarded DPUDevice that has no physical host node.
	DPUDeviceHostlessLabel = DPUProvisioningPrefix + "hostless"
	// DPUOOBBridgeConfiguredLabel is the label that indicates that the DPU OOB bridge is configured.
	DPUOOBBridgeConfiguredLabel = "dpu-oob-bridge-configured"
	// NodeFeatureDiscoveryLabelPrefix is the prefix for all NodeFeatureDiscovery labels.
	NodeFeatureDiscoveryLabelPrefix = "feature.node.kubernetes.io/"
	// NodeSelectorLabel is a label for linking Node with DPU.
	NodeSelectorLabel = NodeFeatureDiscoveryLabelPrefix + "dpu-enabled"
	// DPUSetDPUTemplateSpecHashLabelKey is the label for the hash of the DPU template spec from the DPUSet.
	DPUSetDPUTemplateSpecHashLabelKey = DPUProvisioningPrefix + "dpuset-dpu-template-spec-hash"

	// GeneratedByLabel marks a DPUFlavor that was generated from a DPUFlavorTemplate.
	GeneratedByLabel = DPUProvisioningPrefix + "generated-by"
	// GeneratedByDPUFlavorTemplate is the value of GeneratedByLabel for template-generated flavors.
	GeneratedByDPUFlavorTemplate = "dpuflavortemplate"
	// DPUFlavorTemplateNameLabel records, on a template-mode DPU and its generated DPUFlavor, the
	// name of the source DPUFlavorTemplate.
	DPUFlavorTemplateNameLabel = DPUProvisioningPrefix + "dpuflavortemplate-name"
	// DPUFlavorTemplateHashLabel records, on a template-mode DPU, a short hash of the render inputs
	// (template body + dpuResources + systemReservedResources).
	DPUFlavorTemplateHashLabel = DPUProvisioningPrefix + "dpuflavortemplate-hash"
	// DPUDeviceValuesHashLabel records, on a template-mode DPU, a short hash of DPUDevice.spec.values.
	DPUDeviceValuesHashLabel = DPUProvisioningPrefix + "dpudevice-values-hash"

	// GeneratedDPUFlavorFinalizer is owned by the DPU controller: it is added to the generated
	// DPUFlavor the DPU consumes (preventing accidental external deletion while in use) and removed
	// by that same controller during the DPU's Deleting().
	GeneratedDPUFlavorFinalizer = DPUProvisioningPrefix + "generated-dpuflavor-protection"

	// RenderFailedReasonAnnotation carries the reason a DPUFlavorTemplate render/admission failed.
	RenderFailedReasonAnnotation = DPUProvisioningPrefix + "render-failed-reason"
	// RenderFailedMessageAnnotation carries the human-readable message for a render/admission failure.
	RenderFailedMessageAnnotation = DPUProvisioningPrefix + "render-failed-message"
	// RenderFailedOnCreate is the reason value used when a render/admission failure happens while
	// creating a new template-mode DPU. The DPU is blocked in Error.
	RenderFailedOnCreate = "RenderFailedOnCreate"
	// RenderFailedOnUpdate is the reason value used when a render/admission failure happens while
	// re-evaluating an existing template-mode DPU. The DPU is NOT disrupted.
	RenderFailedOnUpdate = "RenderFailedOnUpdate"

	// LastAppliedLabelsOnDPUKey is the key for the last applied labels.
	LastAppliedLabelsOnDPUKey = DPUProvisioningPrefix + "last-applied-labels-on-dpu"
	// LastAppliedAnnotationsOnDPUKey is the key for the last applied annotations on the cluster node.
	LastAppliedAnnotationsOnDPUKey = DPUProvisioningPrefix + "last-applied-annotations-on-dpu"
	// LastAppliedDisruptiveLabelsOnDPUKey is the key for the last applied disruptive labels on the cluster
	// node. It is tracked separately from LastAppliedLabelsOnDPUKey so that updating these labels never
	// removes or rewrites the labels tracked there, and vice versa.
	LastAppliedDisruptiveLabelsOnDPUKey = DPUProvisioningPrefix + "last-applied-disruptive-labels-on-dpu"
	// LastAppliedDisruptiveAnnotationsOnDPUKey is the key for the last applied disruptive annotations on the
	// cluster node. It is tracked separately from LastAppliedAnnotationsOnDPUKey for the same reason.
	LastAppliedDisruptiveAnnotationsOnDPUKey = DPUProvisioningPrefix + "last-applied-disruptive-annotations-on-dpu"
	// ProvisioningComponentLabelKey is the label for the component of the DPU.
	ProvisioningComponentLabelKey = DPUProvisioningPrefix + "component"
	// HostNameDPULabelKey is the label added to the DPU Kubernetes Node that indicates the hostname
	// of the host that this DPU belongs to.
	// Deprecated: This field is deprecated and will be removed with v31.0.0. Use provisioningv1.DPUNodeNameLabel and
	// provisioningv1.DPUNodeNamespaceLabel instead.
	HostNameDPULabelKey = DPUProvisioningPrefix + "host"
	// SkipDpuProvisioningLabel is the label used to skip DPU provisioning
	SkipDpuProvisioningLabel = DPUProvisioningPrefix + "skip-dpu-provisioning"

	// OverrideDMSPodNameAnnotationKey is the key for the override DMS pod name annotation.
	OverrideDMSPodNameAnnotationKey = DPUProvisioningPrefix + "override-dms-pod-name"
	// LastAppliedAdditionalRequestorsOnDPUPrefix is the prefix of the annotation key for the last applied node maintenance additional requestors per DPU.
	LastAppliedAdditionalRequestorsOnDPUPrefix = DPUProvisioningPrefix + "last-applied-additional-requestors-on-"
	// HoldNodeEffectKey is the key for the hold node effect annotation.
	HoldNodeEffectKey = DPUProvisioningPrefix + "wait-for-external-nodeeffect"
	// Deprecated: honored only when both function lists are empty; ignored from v27.x.
	// Use spec.scalableFunctions with options.trusted: true.
	TrustedSFCount = DPUProvisioningPrefix + "num-of-trusted-sfs"
	// SkipBFCFGSizeCheck is the annotation key to skip the bf.cfg size check.
	SkipBFCFGSizeCheck = DPUProvisioningPrefix + "skip-bfcfg-size-check"

	// TolerationNotReadyKey is the key for the NotReady taint.
	TolerationNotReadyKey = "node.kubernetes.io/not-ready"
	// TolerationUnreachableKey is the key for the Unreachable taint.
	TolerationUnreachableKey = "node.kubernetes.io/unreachable"
	// TolerationUnschedulableKey is the key for the Unschedulable taint.
	TolerationUnschedulableKey = "node.kubernetes.io/unschedulable"
	// TolerationOVNKubernetesNetworkUnavailableKey is the key for the OVN Kubernetes NotReady taint.
	TolerationOVNKubernetesNetworkUnavailableKey = "k8s.ovn.org/network-unavailable"

	// RequeueInterval is the interval to requeue the request.
	RequeueInterval = 5 * time.Second
	// RebootSyncInterval is the interval to requeue the request for waiting all DPUs get into non-provisioning phase.
	RebootSyncInterval = 30 * time.Second
	// NodeMaintenanceRequestorID is the requestor ID used for NodeMaintenance CRs
	NodeMaintenanceRequestorID = "dpu.nvidia.com"
	// ProvisioningGroupName is the provisioning group, used to identify provisioning as
	// additional Requestors in NodeMaintenance CR.
	ProvisioningGroupName = "provisioning.dpu.nvidia.com"
	// PCIAddressTargetKey is the key for the PCI address in the metadata context.
	PCIAddressTargetKey = "target"
	// KubernetesVersion is the version used by the DPUCluster.
	// It has a one-to-one relationship with the DPF Operator version and needs to be updated with each minor release.
	KubernetesVersion = "v1.37.4"
	// MaxNameLength is the maximum length of the name of the K8s resource.
	MaxNameLength = validation.DNS1123SubdomainMaxLength // 253
	// HostPowerCycleRequireKey is the key for the host power cycle required annotation.
	HostPowerCycleRequireKey = DPUProvisioningPrefix + "host-power-cycle-required"
	// DPUForceFwUpdateAnnotation whether to force firmware update (including downgrade).
	DPUForceFwUpdateAnnotation = DPUProvisioningPrefix + "force-fw-update"

	// AgentCondRebootMethodDiscovery is set True when the device-query reboot path is active.
	// Reason is the resolved RebootMethodType (e.g. SystemLevelReset, NoAction); Message holds mlxfwreset JSON when reset is needed.
	AgentCondRebootMethodDiscovery = "RebootMethodDiscovery"
	// AgentCondEWNicFirmwareInstalled is set based on the E/W NIC firmware installation result in NIC provisioning.
	AgentCondEWNicFirmwareInstalled = "EWNicFirmwareInstalled"
	// AgentCondEWNICNVConfigApplied is set based on the E/W NIC NV config apply result in NIC provisioning.
	AgentCondEWNICNVConfigApplied = "EWNICNVConfigApplied"
	// AgentAnnotationAllowFirmwareResetReboot is the DPU annotation key used to allow RebootMethodFirmwareReset from mlxfwreset.
	AgentAnnotationAllowFirmwareResetReboot = DPUProvisioningPrefix + "allow-firmware-reset-reboot"

	// ReasonDPFOperatorUpgradeInProgress is set on DPUCondPending or DPUCondNodeEffectReady while the
	// DPU controller holds the DPU in the Pending or Node Effect phase for the duration of a DPF upgrade.
	ReasonDPFOperatorUpgradeInProgress = "DPFOperatorUpgradeInProgress"

	// Script-reboot reasons the DPUNode controller writes to DPU.Status.RebootStatus,
	// which the DPU reconciler maps onto DPUCondRebooted.
	ReasonRebootScriptWaiting           = "RebootScriptWaiting"
	ReasonRebootScriptFailed            = "RebootScriptFailed"
	ReasonRebootScriptFailedToCreateJob = "RebootScriptFailedToCreateJob"

	// ReasonDPUClockUnsynchronized is set while a DPU is waiting for agent contact that a skewed DPU
	// clock is preventing.
	ReasonDPUClockUnsynchronized = "DPUClockUnsynchronized"

	// ReasonHostPowerCycleRequired is the DPU condition reason when host PF NVConfig changes require a host power cycle.
	ReasonHostPowerCycleRequired = "HostPowerCycleRequired"
	// ReasonHostPFVFLimitNotConfigured is the DPU condition reason when sriov_numvfs is missing because host PF VF limits are unset.
	ReasonHostPFVFLimitNotConfigured = "HostPFVFLimitNotConfigured"
	// ReasonHostNVConfigPowerCycleCompleted is the Rebooted condition reason when the reboot requested to apply
	// host PF NVConfig has completed. It tells Host Network Configuration apart from the first reboot DPUConfig requests.
	ReasonHostNVConfigPowerCycleCompleted = "HostNVConfigPowerCycleCompleted"
	// ReasonHostNVConfigUnsupportedParam is the DPU condition reason when a host PF does not support a requested NVConfig parameter.
	ReasonHostNVConfigUnsupportedParam = "HostNVConfigUnsupportedParam"

	// DefaultNumOfVFs is the VF count the host agent uses when a DPUFlavor does not declare NUM_OF_VFS.
	DefaultNumOfVFs = 16

	// MaxDPUClockSkew is how far the DPU clock may sit from the host clock before it is treated as
	// unsynchronized. It matches the BMC threshold applied to DPUDevices. DPU time is reported with
	// one-second resolution, so a tighter tolerance would report normal jitter as skew.
	MaxDPUClockSkew = time.Minute
)

// IsInPlaceReconfigInProgress reports whether DPUSet has set dpuReconfig.inProgress.
// A nil status or a nil pointer is not in progress.
func IsInPlaceReconfigInProgress(dpu *provisioningv1.DPU) bool {
	status := dpu.Status.DPUReconfig
	return status != nil && status.InProgress != nil && *status.InProgress
}

// DPUClockSkewMessage explains a DPU clock that sits further than MaxDPUClockSkew from the host
// clock. It returns an empty string when no comparison was recorded or the two clocks agree.
func DPUClockSkewMessage(agentStatus *provisioningv1.AgentStatus) string {
	if agentStatus == nil || agentStatus.Clock == nil {
		return ""
	}
	dpuTime, hostTime := agentStatus.Clock.DPUTime, agentStatus.Clock.HostTime
	skew := dpuTime.Sub(hostTime.Time)
	if skew.Abs() <= MaxDPUClockSkew {
		return ""
	}
	direction := "ahead of"
	if skew < 0 {
		direction = "behind"
	}
	return fmt.Sprintf("DPU clock is %s %s the host clock (DPU %s, host %s), which breaks client certificate bootstrap",
		skew.Abs().Round(time.Second), direction,
		dpuTime.UTC().Format(time.RFC3339), hostTime.UTC().Format(time.RFC3339))
}

// GetRebootMethodPriority returns the host-reboot priority of m, where
// lower numbers are more disruptive. Chain: PowerCycle > SystemLevelReset >
// SystemReboot > FirmwareReset > DPUWarmReboot > NoAction > Unknown.
// Unknown / unrecognized never beats a known method.
func GetRebootMethodPriority(m provisioningv1.RebootMethodType) int {
	switch m {
	case provisioningv1.RebootMethodPowerCycle:
		return 0
	case provisioningv1.RebootMethodSystemLevelReset:
		return 1
	case provisioningv1.RebootMethodSystemReboot:
		return 2
	case provisioningv1.RebootMethodFirmwareReset:
		return 3
	case provisioningv1.RebootMethodDPUWarmReboot:
		return 4
	case provisioningv1.RebootMethodNoAction:
		return 5
	default:
		return 6
	}
}

var (
	// Location of BFB binary files
	BFBBaseDir        = "bfb"
	KubeconfigBaseDir = "kubeconfig"
)

// GenerateDPUSetCollisionLabelKey returns the collision label key for a given DPUSet name.
// Format: provisioning.dpu.nvidia.com/collision-dpuset-<dpuSetName>
func GenerateDPUSetCollisionLabelKey(dpuSetName string) string {
	return DPUSetCollisionLabelPrefix + dpuSetName
}

func GenerateBFBTaskName(bfb provisioningv1.BFB) string {
	// Include UID to avoid task collisions when a BFB is deleted and re-created
	// with the same namespace/name but different spec (e.g. updated URL).
	return fmt.Sprintf("%s-%s-%s", bfb.Namespace, bfb.Name, bfb.UID)
}

func GenerateBFBFilePath(filename string) string {
	return string(os.PathSeparator) + BFBBaseDir + string(os.PathSeparator) + filename
}

func GenerateBFBTMPFilePath(uid string) string {
	return string(os.PathSeparator) + BFBBaseDir + string(os.PathSeparator) + fmt.Sprintf("bfb-%s", uid)
}

// GenerateDMSPodName creates a name for the DMS pod based off the name of the passed object.
// This allows the passed object to be either a DPUNode or a corev1.Node.
func GenerateDMSPodName(dpuNode crclient.Object) string {
	if v, ok := dpuNode.GetAnnotations()[OverrideDMSPodNameAnnotationKey]; ok {
		return v
	}
	return fmt.Sprintf("%s-%s", dpuNode.GetName(), "dms")
}

func GenerateHostAgentPodName(dpuNode crclient.Object) string {
	return GenerateDMSPodName(dpuNode)
}

func GenerateDMSServerCertName(dpuName string) string {
	return fmt.Sprintf("%s-%s", dpuName, "dms-server-cert")
}

func GenerateDMSServerSecretName(dpuName string) string {
	return fmt.Sprintf("%s-%s", dpuName, "server-secret")
}

func GenerateNodeName(dpu *provisioningv1.DPU) string {
	return dpu.Name
}

func KubeadmJoinSecretName(dpuName string) string {
	return fmt.Sprintf("%s-kubeadm-join", dpuName)
}

func IsNodeReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// AddLabelsToObject adds the given labels to any Kubernetes object implementing metav1.Object
func AddLabelsToObject(ctx context.Context, client crclient.Client, obj metav1.Object, labels map[string]string) error {
	patcher := patch.NewSerialPatcher(obj.(crclient.Object), client)
	if obj.GetLabels() == nil {
		obj.SetLabels(make(map[string]string))
	}

	changed := false
	for key, value := range labels {
		if current, ok := obj.GetLabels()[key]; !ok || current != value {
			obj.GetLabels()[key] = value
			changed = true
		}
	}
	if changed {
		tracing.InjectIntoObject(ctx, obj.(crclient.Object))
	}

	if err := patcher.Patch(ctx, obj.(crclient.Object)); err != nil {
		return err
	}

	return nil
}

// UpdateLabelsToNode updates the labels of the given node.
// It will add the new labels and remove the labels that are not in the new labels.
// It will also update the last applied labels annotation.
func UpdateLabelsToNode(ctx context.Context, client crclient.Client, node *corev1.Node, labels map[string]string) error {
	ensureNodeMaps(node)
	if err := applyMapToNode(node.Labels, node.Annotations, labels, LastAppliedLabelsOnDPUKey, nil); err != nil {
		return err
	}
	return client.Update(ctx, node)
}

// UpdateLabelsAndAnnotationsToNode sets the immediate labels and annotations on the node and removes the ones
// that were applied last time but are no longer desired. What was applied is recorded in
// LastAppliedLabelsOnDPUKey and LastAppliedAnnotationsOnDPUKey.
//
// disruptiveLabels and disruptiveAnnotations are the keys gated by Node Effect. A key that is still desired
// there is not deleted, so a key that moves from the immediate to the disruptive map is not removed before
// the Node Effect that should come first. Those keys are dropped from this record and are owned by
// ApplyDisruptiveLabelsToNode and ApplyDisruptiveAnnotationsToNode.
func UpdateLabelsAndAnnotationsToNode(ctx context.Context, client crclient.Client, node *corev1.Node, labels, annotations, disruptiveLabels, disruptiveAnnotations map[string]string) error {
	patchBase := node.DeepCopy()
	ensureNodeMaps(node)

	if err := applyMapToNode(node.Labels, node.Annotations, labels, LastAppliedLabelsOnDPUKey, disruptiveLabels); err != nil {
		return err
	}
	if err := applyMapToNode(node.Annotations, node.Annotations, annotations, LastAppliedAnnotationsOnDPUKey, disruptiveAnnotations); err != nil {
		return err
	}
	return client.Patch(ctx, node, crclient.MergeFrom(patchBase))
}

// NeedUpdateLabelsAndAnnotationsOnNodeInDPUCluster returns true if UpdateLabelsAndAnnotationsToNode would change
// the node. A key that is still desired in the disruptive maps is not counted as a removal.
func NeedUpdateLabelsAndAnnotationsOnNodeInDPUCluster(node *corev1.Node, labels, annotations, disruptiveLabels, disruptiveAnnotations map[string]string) (bool, error) {
	needLabels, err := needUpdateManagedMap(node.Labels, node.Annotations, labels, disruptiveLabels, LastAppliedLabelsOnDPUKey)
	if err != nil || needLabels {
		return needLabels, err
	}
	return needUpdateManagedMap(node.Annotations, node.Annotations, annotations, disruptiveAnnotations, LastAppliedAnnotationsOnDPUKey)
}

// ApplyDisruptiveLabelsToNode sets the disruptive labels on the node and removes the ones that were applied
// last time but are no longer desired. It only manages the labels it applied itself, recorded in
// LastAppliedDisruptiveLabelsOnDPUKey. Labels managed by UpdateLabelsAndAnnotationsToNode are left untouched,
// so a key must not be desired by both (the DPUSet and DPU validation enforce this).
//
// regularLabels are the labels desired through UpdateLabelsAndAnnotationsToNode. A key that moved from the
// disruptive labels to the regular labels is still recorded as applied by this function, but the regular
// labels now own it. It is dropped from the record without deleting it from the node, which would
// otherwise remove a label that is desired and that the regular labels record already tracks.
func ApplyDisruptiveLabelsToNode(ctx context.Context, client crclient.Client, node *corev1.Node, labels, regularLabels map[string]string) error {
	patchBase := node.DeepCopy()
	ensureNodeMaps(node)

	if err := applyMapToNode(node.Labels, node.Annotations, labels, LastAppliedDisruptiveLabelsOnDPUKey, regularLabels); err != nil {
		return err
	}
	return client.Patch(ctx, node, crclient.MergeFrom(patchBase))
}

// ApplyDisruptiveAnnotationsToNode is the annotation counterpart of ApplyDisruptiveLabelsToNode. It uses
// LastAppliedDisruptiveAnnotationsOnDPUKey and regularAnnotations for the same reasons.
func ApplyDisruptiveAnnotationsToNode(ctx context.Context, client crclient.Client, node *corev1.Node, annotations, regularAnnotations map[string]string) error {
	patchBase := node.DeepCopy()
	ensureNodeMaps(node)

	if err := applyMapToNode(node.Annotations, node.Annotations, annotations, LastAppliedDisruptiveAnnotationsOnDPUKey, regularAnnotations); err != nil {
		return err
	}
	return client.Patch(ctx, node, crclient.MergeFrom(patchBase))
}

// HandOverMovedKeys reconciles the last-applied records for keys that moved between the immediate and the
// disruptive maps, and records newly managed keys whose value already matches the node. No label or annotation
// value is changed.
//
// A moved key is transferred from its previous owner's record to its new owner's record even when its desired
// value differs from the live value on the node: the live-value comparison still triggers Node Effect when
// needed, and if the key is removed before the new map applies it, the new owner still removes the old value
// from the node. A newly managed key that already matches the node is recorded without triggering an apply or
// Node Effect, so a later removal still deletes it.
func HandOverMovedKeys(ctx context.Context, client crclient.Client, node *corev1.Node, labels, annotations, disruptiveLabels, disruptiveAnnotations map[string]string) error {
	patchBase := node.DeepCopy()
	ensureNodeMaps(node)

	changedLabels, err := handOverMovedKeys(node.Labels, node.Annotations, labels, disruptiveLabels, LastAppliedLabelsOnDPUKey, LastAppliedDisruptiveLabelsOnDPUKey)
	if err != nil {
		return err
	}
	changedAnnotations, err := handOverMovedKeys(node.Annotations, node.Annotations, annotations, disruptiveAnnotations, LastAppliedAnnotationsOnDPUKey, LastAppliedDisruptiveAnnotationsOnDPUKey)
	if err != nil {
		return err
	}
	if !changedLabels && !changedAnnotations {
		return nil
	}
	return client.Patch(ctx, node, crclient.MergeFromWithOptions(patchBase, crclient.MergeFromWithOptimisticLock{}))
}

// handOverMovedKeys rewrites the immediate and disruptive records stored in nodeAnnotations for one kind
// (labels or annotations), whose live values are current. It reports whether a record changed.
func handOverMovedKeys(current, nodeAnnotations, immediate, disruptive map[string]string, immediateKey, disruptiveKey string) (bool, error) {
	immediateRecord, err := lastAppliedFromAnnotations(nodeAnnotations, immediateKey)
	if err != nil {
		return false, err
	}
	disruptiveRecord, err := lastAppliedFromAnnotations(nodeAnnotations, disruptiveKey)
	if err != nil {
		return false, err
	}

	records := []struct {
		key            string
		previous, next map[string]string
	}{
		{immediateKey, immediateRecord, handOverRecord(immediateRecord, disruptiveRecord, immediate, disruptive, current)},
		{disruptiveKey, disruptiveRecord, handOverRecord(disruptiveRecord, immediateRecord, disruptive, immediate, current)},
	}
	changed := false
	for _, r := range records {
		if maps.Equal(r.previous, r.next) {
			continue
		}
		encoded, err := MarshalJSON(r.next)
		if err != nil {
			return false, fmt.Errorf("failed to marshal %s: %w", r.key, err)
		}
		nodeAnnotations[r.key] = encoded
		changed = true
	}
	return changed, nil
}

// handOverRecord returns record without the keys the other map desires, plus:
//   - any key of otherRecord that desired now holds, keeping the previously applied value so ownership is not
//     lost if the key is removed before the new map applies it;
//   - any unrecorded key of desired whose value already matches current on the node, so a later removal still
//     deletes it without requiring an apply or Node Effect now.
//
// desired and otherDesired must not share a key, which the DPU CEL validation enforces. A shared key would
// move from one record to the other on every call.
func handOverRecord(record, otherRecord, desired, otherDesired, current map[string]string) map[string]string {
	out := maps.Clone(record)
	for key := range otherDesired {
		delete(out, key)
	}
	for key, value := range otherRecord {
		if _, ok := desired[key]; ok {
			out[key] = value
		}
	}
	for key, value := range desired {
		if _, recorded := out[key]; recorded {
			continue
		}
		if live, ok := current[key]; ok && live == value {
			out[key] = value
		}
	}
	return out
}

// ensureNodeMaps makes sure the labels and annotations maps of the node can be written to.
func ensureNodeMaps(node *corev1.Node) {
	if node.Labels == nil {
		node.Labels = make(map[string]string)
	}
	if node.Annotations == nil {
		node.Annotations = make(map[string]string)
	}
}

// applyMapToNode writes desired into target and deletes the entries of target that were recorded under
// lastAppliedKey in nodeAnnotations but are no longer in desired. It then records desired under lastAppliedKey.
// target is either the labels or the annotations of the node. A nil desired is the same as an empty one.
// Entries whose key is in keep are not deleted, even when they are no longer in desired.
func applyMapToNode(target, nodeAnnotations, desired map[string]string, lastAppliedKey string, keep map[string]string) error {
	if desired == nil {
		desired = map[string]string{}
	}
	lastApplied, err := lastAppliedFromAnnotations(nodeAnnotations, lastAppliedKey)
	if err != nil {
		return err
	}
	removed := GetRemovedLabels(lastApplied, desired)
	for key, value := range desired {
		target[key] = value
	}
	for _, key := range removed {
		if _, ok := keep[key]; ok {
			continue
		}
		delete(target, key)
	}
	encoded, err := MarshalJSON(desired)
	if err != nil {
		return fmt.Errorf("failed to marshal %s: %w", lastAppliedKey, err)
	}
	nodeAnnotations[lastAppliedKey] = encoded
	return nil
}

// lastAppliedFromAnnotations returns the map recorded as JSON under key. A missing key gives an empty map.
// Unlike GetStringMapFromAnnotation, invalid JSON is an error.
func lastAppliedFromAnnotations(annotations map[string]string, key string) (map[string]string, error) {
	lastApplied := map[string]string{}
	if raw, ok := annotations[key]; ok {
		if err := json.Unmarshal([]byte(raw), &lastApplied); err != nil {
			return nil, err
		}
	}
	if lastApplied == nil {
		lastApplied = map[string]string{}
	}
	return lastApplied, nil
}

// GetRemovedLabels returns the labels that are present in oldLabels but not in newLabels
func GetRemovedLabels(oldLabels, newLabels map[string]string) []string {
	var removedLabels []string
	for key := range oldLabels {
		if _, ok := newLabels[key]; !ok {
			removedLabels = append(removedLabels, key)
		}
	}
	return removedLabels
}

// MergeDPUClusterNodeMetadata merges the immediate cluster metadata of the DPUSet template with the DPUDevice's.
// Template and device must agree on values for any shared label or annotation key.
//
// disruptiveLabels and disruptiveAnnotations are the template's nodeEffect.nodeLabels and
// nodeEffect.nodeAnnotations. They are not merged with the device, because the DPUDevice has no
// nodeEffect. They are only checked against the merged immediate maps.
func MergeDPUClusterNodeMetadata(template *provisioningv1.ClusterSpec, disruptiveLabels, disruptiveAnnotations map[string]string, device *provisioningv1.DPUDeviceClusterSpec) (labels, annotations map[string]string, err error) {
	labels = map[string]string{}
	annotations = map[string]string{}

	if template != nil {
		maps.Copy(labels, template.NodeLabels)
		maps.Copy(annotations, template.NodeAnnotations)
	}

	if device != nil {
		for k, v := range device.NodeLabels {
			if existing, ok := labels[k]; ok && existing != v {
				return nil, nil, fmt.Errorf("label key %q: DPUSet template and DPUDevice disagree (%q vs %q)", k, existing, v)
			}
			labels[k] = v
		}
		for k, v := range device.NodeAnnotations {
			if existing, ok := annotations[k]; ok && existing != v {
				return nil, nil, fmt.Errorf("annotation key %q: DPUSet template and DPUDevice disagree (%q vs %q)", k, existing, v)
			}
			annotations[k] = v
		}
	}

	if err := validateDPUClusterNodeMetadata(labels, annotations, disruptiveLabels, disruptiveAnnotations); err != nil {
		return nil, nil, err
	}
	return labels, annotations, nil
}

// reservedDPUClusterNodeLabelKeys are the labels the DPUSet controller sets on every DPU cluster node itself.
// They must not be set by users, because the controller's value would silently replace theirs.
var reservedDPUClusterNodeLabelKeys = []string{
	provisioningv1.DPUNodeNameLabel,
	provisioningv1.DPUNodeNamespaceLabel,
	release.DPFVersionLabelKey,
}

var reservedDPUClusterNodeAnnotationKeys = []string{
	LastAppliedLabelsOnDPUKey,
	LastAppliedAnnotationsOnDPUKey,
	LastAppliedDisruptiveLabelsOnDPUKey,
	LastAppliedDisruptiveAnnotationsOnDPUKey,
}

// validateDPUClusterNodeMetadata checks the merged user metadata: no label or annotation key may be
// reserved for the controller, and no key may be set in both an immediate map and a disruptive map.
func validateDPUClusterNodeMetadata(labels, annotations, disruptiveLabels, disruptiveAnnotations map[string]string) error {
	for _, key := range reservedDPUClusterNodeLabelKeys {
		if _, ok := labels[key]; ok {
			return fmt.Errorf("label key %q in nodeLabels is reserved and set by the controller", key)
		}
		if _, ok := disruptiveLabels[key]; ok {
			return fmt.Errorf("label key %q in nodeEffect.nodeLabels is reserved and set by the controller", key)
		}
	}
	for _, key := range reservedDPUClusterNodeAnnotationKeys {
		if _, ok := annotations[key]; ok {
			return fmt.Errorf("annotation key %q in nodeAnnotations is reserved and set by the controller", key)
		}
		if _, ok := disruptiveAnnotations[key]; ok {
			return fmt.Errorf("annotation key %q in nodeEffect.nodeAnnotations is reserved and set by the controller", key)
		}
	}
	if err := checkKeysDisjoint("label", "nodeLabels", "nodeEffect.nodeLabels", labels, disruptiveLabels); err != nil {
		return err
	}
	return checkKeysDisjoint("annotation", "nodeAnnotations", "nodeEffect.nodeAnnotations", annotations, disruptiveAnnotations)
}

// checkKeysDisjoint returns an error if a key is in both immediate and disruptive. The CRD validation only
// catches this within a single object, so it is checked again once the DPUSet template and the DPUDevice are
// merged. Both maps are tracked separately on the node, so a shared key would be fought over.
func checkKeysDisjoint(kind, immediateField, disruptiveField string, immediate, disruptive map[string]string) error {
	shared := sets.List(sets.KeySet(disruptive).Intersection(sets.KeySet(immediate)))
	if len(shared) > 0 {
		return fmt.Errorf("%s keys %q must not be set in both %s and %s", kind, shared, immediateField, disruptiveField)
	}
	return nil
}

// GetStringMapFromAnnotation unmarshals annotations[key] as a JSON object into map[string]string.
// Missing key, empty value, invalid JSON, or JSON null yields an empty map (never nil).
func GetStringMapFromAnnotation(annotations map[string]string, key string) map[string]string {
	if annotations == nil {
		return map[string]string{}
	}
	s, ok := annotations[key]
	if !ok || s == "" {
		return map[string]string{}
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return map[string]string{}
	}
	if m == nil {
		return map[string]string{}
	}
	return m
}

// SetAnnotationFromStringMap sets meta.Annotations[key] to the JSON encoding of data.
func SetAnnotationFromStringMap(meta *metav1.ObjectMeta, key string, data map[string]string) error {
	if meta.Annotations == nil {
		meta.Annotations = make(map[string]string)
	}
	if data == nil {
		data = map[string]string{}
	}
	encoded, err := MarshalJSON(data)
	if err != nil {
		return err
	}
	meta.Annotations[key] = encoded
	return nil
}

func DeleteObjects(ctx context.Context, client crclient.Client, objs ...crclient.Object) error {
	var errs []error
	for _, obj := range objs {
		if err := client.Delete(ctx, obj); crclient.IgnoreNotFound(err) != nil {
			errs = append(errs, fmt.Errorf("deleting error %s %s : %s err: %w",
				obj.GetObjectKind().GroupVersionKind().String(), obj.GetNamespace(), obj.GetName(), err))
			continue
		}
	}
	// Return nil in case error array is empty
	return kerrors.NewAggregate(errs)
}

func GetObjects(ctx context.Context, client crclient.Client, objects []crclient.Object) (existObjects []crclient.Object, err error) {
	for _, obj := range objects {
		nn := types.NamespacedName{
			Namespace: obj.GetNamespace(),
			Name:      obj.GetName(),
		}
		if err := client.Get(ctx, nn, obj); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return existObjects, err
		}
		existObjects = append(existObjects, obj)
	}

	return existObjects, nil
}

func GetDPUCondition(status *provisioningv1.DPUStatus, conditionType string) (int, *metav1.Condition) {
	if status == nil {
		return -1, nil
	}
	conditions := status.Conditions
	if conditions == nil {
		return -1, nil
	}
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return i, &conditions[i]
		}
	}
	return -1, nil
}

func DPUCondition(condType provisioningv1.DPUConditionType, reason, message string) *metav1.Condition {
	cond := &metav1.Condition{
		Type:    condType.String(),
		Status:  metav1.ConditionTrue,
		Message: message,
	}
	if reason != "" {
		cond.Reason = reason
	} else {
		cond.Reason = condType.String()
	}
	return cond
}

func GetDPUDeviceCondition(dpuDevice *provisioningv1.DPUDevice, conditionType string) (int, *metav1.Condition) {
	conditions := dpuDevice.GetConditions()

	if conditions == nil {
		return -1, nil
	}

	for i := range conditions {
		if conditions[i].Type == conditionType {
			return i, &conditions[i]
		}
	}
	return -1, nil
}

func SetDPUDeviceCondition(dpuDevice *provisioningv1.DPUDevice, condition *metav1.Condition) bool {

	condition.LastTransitionTime = metav1.Now()
	// Try to find this condition.
	conditionIndex, oldCondition := GetDPUDeviceCondition(dpuDevice, condition.Type)

	if oldCondition == nil {
		// We are adding new condition.
		dpuDevice.SetConditions(append(dpuDevice.GetConditions(), *condition))
		return true
	}

	// We are updating an existing condition, so we need to check if it has changed.
	if condition.Status == oldCondition.Status {
		condition.LastTransitionTime = oldCondition.LastTransitionTime
	}

	isEqual := condition.Status == oldCondition.Status &&
		condition.Reason == oldCondition.Reason &&
		condition.Message == oldCondition.Message &&
		condition.LastTransitionTime.Equal(&oldCondition.LastTransitionTime)

	if isEqual {
		return false
	}

	conditions := dpuDevice.GetConditions()
	conditions[conditionIndex] = *condition
	dpuDevice.SetConditions(conditions)
	// Return true if one of the fields have changed.
	return !isEqual
}

// maxDPUConditionMessageLen bounds DPU condition messages. Errors are copied into them verbatim, and a
// raw response body or tool output would otherwise grow the DPU object, which is a single etcd object.
const maxDPUConditionMessageLen = 4096

// truncateDPUConditionMessage trims msg to maxDPUConditionMessageLen bytes by keeping its start and its end
// with "…" between them, since a wrapped error carries its context first and its cause last. It never splits
// a UTF-8 character. Invalid UTF-8 is replaced with U+FFFD per byte, as JSON encoding does, so the message
// compares equal to the one read back from the API server.
func truncateDPUConditionMessage(msg string) string {
	const ellipsis = "…"
	if !utf8.ValidString(msg) {
		msg = string([]rune(msg))
	}
	if len(msg) <= maxDPUConditionMessageLen {
		return msg
	}
	keep := maxDPUConditionMessageLen - len(ellipsis)
	head := keep / 2
	for head > 0 && !utf8.RuneStart(msg[head]) {
		head--
	}
	tail := len(msg) - (keep - keep/2)
	for tail < len(msg) && !utf8.RuneStart(msg[tail]) {
		tail++
	}
	return msg[:head] + ellipsis + msg[tail:]
}

func SetDPUCondition(status *provisioningv1.DPUStatus, condition *metav1.Condition) bool {
	condition.Message = truncateDPUConditionMessage(condition.Message)
	condition.LastTransitionTime = metav1.Now()
	// Try to find this condition.
	conditionIndex, oldCondition := GetDPUCondition(status, condition.Type)

	if oldCondition == nil {
		// We are adding new condition.
		status.Conditions = append(status.Conditions, *condition)
		return true
	}
	// We are updating an existing condition, so we need to check if it has changed.
	if condition.Status == oldCondition.Status {
		condition.LastTransitionTime = oldCondition.LastTransitionTime
	}

	isEqual := condition.Status == oldCondition.Status &&
		condition.Reason == oldCondition.Reason &&
		condition.Message == oldCondition.Message &&
		condition.LastTransitionTime.Equal(&oldCondition.LastTransitionTime)

	status.Conditions[conditionIndex] = *condition
	// Return true if one of the fields have changed.
	return !isEqual
}

// ConfirmDPUCondition flips a condition left at False back to True, keeping LastTransitionTime.
//
// Conditions and the rest of the status are persisted as separate patches, so the reconcile that
// completes a step lands condition=True slightly before the phase advance that went with it.
// Reconciles for one DPU are serialized, but each reads the informer cache: a following reconcile
// can land in that window, see the condition with the old phase, redo the step, and on a transient
// failure patch the condition back to False while leaving the phase alone, as its own view never
// had the new one. The handler owning the condition is then never re-entered to clear it, and the
// False follows the DPU to Ready.
//
// Callers must prove the step succeeded, as this discards the recorded failure.
func ConfirmDPUCondition(status *provisioningv1.DPUStatus, condType provisioningv1.DPUConditionType) {
	_, condition := GetDPUCondition(status, condType.String())
	if condition == nil || condition.Status == metav1.ConditionTrue {
		return
	}
	condition.Status = metav1.ConditionTrue
	condition.Reason = condType.String()
	condition.Message = ""
}

// ReplaceDaemonSetPodNodeNameNodeAffinity replaces the RequiredDuringSchedulingIgnoredDuringExecution
// NodeAffinity of the given affinity with a new NodeAffinity that selects the given nodeName.
// Note that this function assumes that no NodeAffinity conflicts with the selected nodeName.
//
// This method is copied from https://github.com/kubernetes/kubernetes/blob/dbc2b0a5c7acc349ea71a14e49913661eaf708d2/pkg/controller/daemon/util/daemonset_util.go#L176
func ReplaceDaemonSetPodNodeNameNodeAffinity(affinity *corev1.Affinity, nodename string) *corev1.Affinity {
	nodeSelReq := corev1.NodeSelectorRequirement{
		Key:      metav1.ObjectNameField,
		Operator: corev1.NodeSelectorOpIn,
		Values:   []string{nodename},
	}

	nodeSelector := &corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{
			{
				MatchFields: []corev1.NodeSelectorRequirement{nodeSelReq},
			},
		},
	}

	if affinity == nil {
		return &corev1.Affinity{
			NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: nodeSelector,
			},
		}
	}

	if affinity.NodeAffinity == nil {
		affinity.NodeAffinity = &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: nodeSelector,
		}
		return affinity
	}

	nodeAffinity := affinity.NodeAffinity

	if nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = nodeSelector
		return affinity
	}

	// Replace node selector with the new one.
	nodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms = []corev1.NodeSelectorTerm{
		{
			MatchFields: []corev1.NodeSelectorRequirement{nodeSelReq},
		},
	}

	return affinity
}

func GetNamespacedName(obj metav1.Object) types.NamespacedName {
	return types.NamespacedName{
		Namespace: obj.GetNamespace(),
		Name:      obj.GetName(),
	}
}

// NewCondition creates a new metav1.Condition with the given parameters.
// todo: merge with DPUCondition()
func NewCondition(condType string, err error, reason, message string) *metav1.Condition {
	cond := &metav1.Condition{
		Type: condType,
	}
	if reason != "" {
		cond.Reason = reason
	} else {
		cond.Reason = condType
	}
	if err != nil {
		cond.Status = metav1.ConditionFalse
		cond.Message = err.Error()
	} else {
		cond.Status = metav1.ConditionTrue
		cond.Message = message
	}
	return cond
}

// NeedUpdateLabels compares two labels.
// If label 2 does not contain all the key-value pairs of label 1, then return true.
// otherwise return false
func NeedUpdateLabels(label1 map[string]string, label2 map[string]string) bool {
	for k, v := range label1 {
		if w, ok := label2[k]; !ok || w != v {
			return true
		}
	}
	return false
}

// GetClientset uses the kubeconfig endpoint unless the caller opts into a Service.
func GetClientset(ctx context.Context, client crclient.Client, dc *provisioningv1.DPUCluster, opts ...dpucluster.ClientOption) (*kubernetes.Clientset, []byte, error) {
	scrtCtx, scrtCancel := context.WithTimeout(ctx, 10*time.Second)
	defer scrtCancel()

	clientSet, kubeConfig, err := dpucluster.NewConfig(client, dc).Clientset(scrtCtx, opts...)
	if err != nil {
		return nil, nil, err
	}
	return clientSet, kubeConfig, nil
}

// CopyLabelsOrAnnotations merges source labels/annotations into target. If target is nil, it will be initialized.
func CopyLabelsOrAnnotations(target, source map[string]string) map[string]string {
	if target == nil {
		target = make(map[string]string)
	}
	for key, value := range source {
		target[key] = value
	}
	return target
}

// IsDPUInProvisioningPhase returns true if the phase is between Pending (exclusive) and OSInstalling
func IsDPUInProvisioningPhase(phase provisioningv1.DPUPhase) bool {
	switch phase {
	case provisioningv1.DPUNodeEffect,
		provisioningv1.DPUInitializeInterface,
		provisioningv1.DPUConfigFWParameters,
		provisioningv1.DPUPrepareBFB,
		provisioningv1.DPUOSInstalling:
		return true
	default:
		return false
	}
}

func IsDPUBeforeProvisioningPhase(phase provisioningv1.DPUPhase) bool {
	switch phase {
	case "",
		provisioningv1.DPUInitializing,
		provisioningv1.DPUPending:
		return true
	default:
		return false
	}
}

// IsDPUHeldForUpgrade reports whether the DPU controller confirmed it is holding the DPU in the
// Pending or Node Effect phase because a DPF upgrade is in progress. Only such a DPU is known to not
// make progress while the upgrade is running.
func IsDPUHeldForUpgrade(status *provisioningv1.DPUStatus) bool {
	if status == nil {
		return false
	}
	var condType provisioningv1.DPUConditionType
	switch status.Phase {
	case provisioningv1.DPUPending:
		condType = provisioningv1.DPUCondPending
	case provisioningv1.DPUNodeEffect:
		condType = provisioningv1.DPUCondNodeEffectReady
	default:
		return false
	}
	_, condition := GetDPUCondition(status, condType.String())
	return condition != nil &&
		condition.Status == metav1.ConditionFalse &&
		condition.Reason == ReasonDPFOperatorUpgradeInProgress
}

// IsDPUHeldInPendingForUpgrade reports whether the DPU controller confirmed it is holding the DPU in
// the Pending phase because a DPF upgrade is in progress. Such a DPU is not provisioned yet, so it
// does not have a Node in the DPU cluster and does not get one before the upgrade completed.
// A check which needs the Node of a DPU has to use this instead of IsDPUHeldForUpgrade to skip a DPU:
// a DPU held in Node Effect is expected to already have a Node, so such a check must still look at
// it and may only tolerate that the Node is missing.
func IsDPUHeldInPendingForUpgrade(status *provisioningv1.DPUStatus) bool {
	return status != nil && status.Phase == provisioningv1.DPUPending && IsDPUHeldForUpgrade(status)
}

func IsDPUAfterProvisioningPhase(phase provisioningv1.DPUPhase) bool {
	switch phase {
	case provisioningv1.DPUUpgrade,
		provisioningv1.DPUConfig,
		provisioningv1.DPURebooting,
		provisioningv1.DPUReady,
		provisioningv1.DPUError,
		provisioningv1.DPUClusterConfig,
		provisioningv1.DPUHostNetworkConfiguration,
		provisioningv1.DPUDeleting:
		return true
	default:
		return false
	}
}

func GenerateDPUName(dpuNodeName string, dpuDeviceName string) string {
	maxPrefix := MaxNameLength - (len(dpuDeviceName) + 1) // +1 for the hyphen
	if len(dpuNodeName) > maxPrefix {
		dpuNodeName = dpuNodeName[:maxPrefix]
	}
	return fmt.Sprintf("%s-%s", dpuNodeName, dpuDeviceName)
}

// GenerateBMCServerCertRequestName returns the fixed, deterministic name of the cert-manager
// CertificateRequest used for a DPUDevice's BMC mTLS server certificate. Bootstrap, rotation, and
// the DPU delete path all use this name so there is a single, consistent server-cert-CR lifecycle.
func GenerateBMCServerCertRequestName(dpuDeviceName string) string {
	return fmt.Sprintf("%s-server", dpuDeviceName)
}

func MarshalJSON(obj interface{}) (string, error) {
	json, err := json.Marshal(obj)
	if err != nil {
		return "", err
	}
	return string(json), nil
}

func GenerateDPUNodeMaintenanceObjectName(dpuNodeName string, nodeEffect provisioningv1.NodeEffect) (string, error) {
	switch {
	case nodeEffect.IsCustomAction():
		return fmt.Sprintf("%s-custom-action-%s", dpuNodeName, *nodeEffect.CustomAction), nil
	case nodeEffect.IsDrain():
		return fmt.Sprintf("%s-k8sdrain", dpuNodeName), nil
	case nodeEffect.IsHold():
		return fmt.Sprintf("%s-hold", dpuNodeName), nil
	case nodeEffect.IsTaint():
		data, err := json.Marshal(nodeEffect.Taint)
		if err != nil {
			return "", fmt.Errorf("failed to marshal taint: %w", err)
		}
		hash := sha256.Sum256(data)
		return fmt.Sprintf("%s-taint-%s", dpuNodeName, fmt.Sprintf("%x", hash)[:8]), nil
	case nodeEffect.IsCustomLabel():
		data, err := json.Marshal(nodeEffect.CustomLabel)
		if err != nil {
			return "", fmt.Errorf("failed to marshal custom label: %w", err)
		}
		hash := sha256.Sum256(data)
		return fmt.Sprintf("%s-cl-%s", dpuNodeName, fmt.Sprintf("%x", hash)[:8]), nil
	case nodeEffect.IsNoEffect():
		return fmt.Sprintf("%s-noeffect", dpuNodeName), nil
	}
	return "", fmt.Errorf("invalid node effect type: %v", nodeEffect.String())
}

func IsNodeEffectApplied(dpunodemaintenance *provisioningv1.DPUNodeMaintenance) bool {
	if condition := meta.FindStatusCondition(dpunodemaintenance.Status.Conditions, string(provisioningv1.ConditionNodeEffectApplied)); condition != nil {
		return condition.Status == metav1.ConditionTrue
	}
	return false
}

// ReasonWaitingForExternalNodeEffect is the NodeEffectApplied reason while a hold waits for an external release.
// A DPUNodeMaintenance in this state does not use a maxUnavailableDPUNodes slot.
const ReasonWaitingForExternalNodeEffect = "WaitingForExternalNodeEffect"

func GetDPUPhases(ctx context.Context, client crclient.Client, dpuNode *provisioningv1.DPUNode, dpuPhases map[string]struct{}) (err error) {
	for _, dpuDevice := range dpuNode.Spec.DPUs {
		dpu := &provisioningv1.DPU{}
		if err := client.Get(ctx, types.NamespacedName{Namespace: dpuNode.Namespace, Name: GenerateDPUName(dpuNode.Name, dpuDevice.Name)}, dpu); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		dpuPhases[string(dpu.Status.Phase)] = struct{}{}
	}
	return nil
}

// GetDPUPhasesByName returns the phase of every DPU listed in dpuNode.Spec.DPUs,
// keyed by DPU name. A DPU whose object does not exist maps to an empty phase:
// the device is still in the host, so it must not be dropped.
func GetDPUPhasesByName(ctx context.Context, client crclient.Client, dpuNode *provisioningv1.DPUNode) (map[string]provisioningv1.DPUPhase, error) {
	phases := make(map[string]provisioningv1.DPUPhase, len(dpuNode.Spec.DPUs))
	for _, dpuDevice := range dpuNode.Spec.DPUs {
		name := GenerateDPUName(dpuNode.Name, dpuDevice.Name)
		dpu := &provisioningv1.DPU{}
		if err := client.Get(ctx, types.NamespacedName{Namespace: dpuNode.Namespace, Name: name}, dpu); err != nil {
			if apierrors.IsNotFound(err) {
				phases[name] = ""
				continue
			}
			return nil, err
		}
		phases[name] = dpu.Status.Phase
	}
	return phases, nil
}

func GetDPUsWithPhase(ctx context.Context, client crclient.Client, dpuNode *provisioningv1.DPUNode, phase provisioningv1.DPUPhase) ([]*provisioningv1.DPU, error) {
	dpus := make([]*provisioningv1.DPU, 0)
	for _, dpuDevice := range dpuNode.Spec.DPUs {
		dpu := &provisioningv1.DPU{}
		if err := client.Get(ctx, types.NamespacedName{Namespace: dpuNode.Namespace, Name: GenerateDPUName(dpuNode.Name, dpuDevice.Name)}, dpu); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		if string(dpu.Status.Phase) == string(phase) {
			dpus = append(dpus, dpu.DeepCopy())
		}
	}
	return dpus, nil
}

func ContainsDPUPhase(phases map[string]struct{}, phase provisioningv1.DPUPhase) bool {
	_, exist := phases[string(phase)]
	return exist
}

func ContainsDPUPhases(phases map[string]struct{}, subPhases map[string]struct{}) bool {
	for phase := range subPhases {
		if _, exist := phases[phase]; exist {
			return true
		}
	}
	return false
}

func BuildContextWithTargetPCIAddress(ctx context.Context, pciAddressFromDPUObject string) context.Context {
	md := metadata.Pairs(
		PCIAddressTargetKey, strings.ReplaceAll(pciAddressFromDPUObject, "-", ":"),
	)
	return metadata.NewOutgoingContext(ctx, md)
}

func GenerateLastAppliedAdditionalRequestorsOnDPUAnnotationKey(dpuName string) string {
	dpuNamehash := sha256.Sum256([]byte(dpuName))
	return fmt.Sprintf("%s%s", LastAppliedAdditionalRequestorsOnDPUPrefix, fmt.Sprintf("%x", dpuNamehash[:8]))
}

// RemoveDuplicates removes duplicates from an array.
func RemoveDuplicates(arr []string) []string {
	seen := make(map[string]struct{})
	result := make([]string, 0, len(arr))

	for _, item := range arr {
		if _, exists := seen[item]; !exists {
			seen[item] = struct{}{}
			result = append(result, item)
		}
	}

	return result
}

// GetNodeFromDPUCluster returns the DPU's Node in the DPUCluster it belongs to.
func GetNodeFromDPUCluster(ctx context.Context, client crclient.Client, dpu *provisioningv1.DPU) (*corev1.Node, error) {
	node, _, err := GetNodeAndClientFromDPUCluster(ctx, client, dpu)
	if err != nil {
		return nil, err
	}
	return node, nil
}

// GetNodeAndClientFromDPUCluster returns the DPU's Node together with the client of the DPUCluster it lives in.
// Use the returned client, not the management cluster one, to write to the Node.
func GetNodeAndClientFromDPUCluster(ctx context.Context, client crclient.Client, dpu *provisioningv1.DPU) (*corev1.Node, crclient.Client, error) {
	tenantNamespace := dpu.Spec.Cluster.Namespace
	tenantName := dpu.Spec.Cluster.Name

	dpuCluster := &provisioningv1.DPUCluster{}
	err := client.Get(ctx, types.NamespacedName{Namespace: tenantNamespace, Name: tenantName}, dpuCluster)
	if err != nil {
		return nil, nil, err
	}
	newClient, err := dpucluster.NewConfig(client, dpuCluster).Client(ctx, dpucluster.ClientOptionInClusterEndpoint{Enabled: true})
	if err != nil {
		return nil, nil, err
	}
	node := &corev1.Node{}
	if err := newClient.Get(ctx, types.NamespacedName{Namespace: tenantNamespace, Name: dpu.Name}, node); err != nil {
		return nil, nil, err
	}
	return node, newClient, nil
}

// ShouldSkipHWProvisioning checks whether the DPUDevice associated with the given DPU
// has the skip-hw-provisioning label set to "true".
func ShouldSkipHWProvisioning(ctx context.Context, c crclient.Reader, dpu *provisioningv1.DPU) (bool, error) {
	if c == nil {
		return false, fmt.Errorf("client is nil")
	}
	dpuDevice := &provisioningv1.DPUDevice{}
	if err := c.Get(ctx, crclient.ObjectKey{Namespace: dpu.Namespace, Name: dpu.Spec.DPUDeviceName}, dpuDevice); err != nil {
		return false, fmt.Errorf("failed to get DPUDevice %s: %w", dpu.Spec.DPUDeviceName, err)
	}
	return dpuDevice.Labels[provisioningv1.DPUDeviceLabelSkipHWProvisioning] == "true", nil
}

// EffectiveClusterMetadata returns the immediate and disruptive label and annotation maps for a DPU.
//
// The deprecated ApplyOnLabelChange is synced from the DPUSet template to the DPU by UpdateDPUs, so it is
// only trusted for a DPU that is on the old form, meaning it sets no disruptive labels or annotations. For such
// a DPU, cluster.nodeLabels and cluster.nodeAnnotations are treated as disruptive, as before. A DPU that sets
// disruptive fields is on the new model, and ApplyOnLabelChange is ignored for it.
func EffectiveClusterMetadata(dpu *provisioningv1.DPU) (immediateLabels, immediateAnn, disruptiveLabels, disruptiveAnn map[string]string) {
	up := dpu.Spec.NodeEffect.UpgradePolicy
	if IsLegacyClusterMetadata(dpu) {
		return nil, nil, dpu.Spec.Cluster.NodeLabels, dpu.Spec.Cluster.NodeAnnotations
	}
	return dpu.Spec.Cluster.NodeLabels, dpu.Spec.Cluster.NodeAnnotations, up.NodeLabels, up.NodeAnnotations
}

// IsLegacyClusterMetadata reports whether the DPU is on the old form that the deprecated ApplyOnLabelChange describes:
// the flag is true and the DPU sets no disruptive labels or annotations. See EffectiveClusterMetadata.
func IsLegacyClusterMetadata(dpu *provisioningv1.DPU) bool {
	up := dpu.Spec.NodeEffect.UpgradePolicy
	return up.ApplyOnLabelChange != nil && *up.ApplyOnLabelChange && len(up.NodeLabels) == 0 && len(up.NodeAnnotations) == 0 //nolint:staticcheck
}

// HandOverLegacyImmediateRecords moves every key recorded in the immediate records of the node labels and annotations
// into the matching disruptive records. It is for a legacy DPU (see IsLegacyClusterMetadata), where all of
// cluster.nodeLabels and cluster.nodeAnnotations are disruptive. Without it, a key that was applied immediately before
// the DPU became legacy would be removed from the node at once when it leaves the spec, without Node Effect. With it,
// the removal waits for Node Effect, as it does for any disruptive key. A key already recorded as disruptive keeps its
// disruptive value. Once the immediate records are empty, the function does nothing, so it is safe to call on every
// reconcile.
func HandOverLegacyImmediateRecords(ctx context.Context, client crclient.Client, node *corev1.Node) error {
	patchBase := node.DeepCopy()
	ensureNodeMaps(node)

	changed := false
	for _, keys := range []struct{ immediateKey, disruptiveKey string }{
		{LastAppliedLabelsOnDPUKey, LastAppliedDisruptiveLabelsOnDPUKey},
		{LastAppliedAnnotationsOnDPUKey, LastAppliedDisruptiveAnnotationsOnDPUKey},
	} {
		immediate, err := lastAppliedFromAnnotations(node.Annotations, keys.immediateKey)
		if err != nil {
			return err
		}
		if len(immediate) == 0 {
			continue
		}
		disruptive, err := lastAppliedFromAnnotations(node.Annotations, keys.disruptiveKey)
		if err != nil {
			return err
		}
		merged := maps.Clone(immediate)
		maps.Copy(merged, disruptive)
		encodedMerged, err := MarshalJSON(merged)
		if err != nil {
			return fmt.Errorf("failed to marshal %s: %w", keys.disruptiveKey, err)
		}
		encodedEmpty, err := MarshalJSON(map[string]string{})
		if err != nil {
			return fmt.Errorf("failed to marshal %s: %w", keys.immediateKey, err)
		}
		node.Annotations[keys.disruptiveKey] = encodedMerged
		node.Annotations[keys.immediateKey] = encodedEmpty
		changed = true
	}
	if !changed {
		return nil
	}
	return client.Patch(ctx, node, crclient.MergeFrom(patchBase))
}

// NeedUpdateDisruptiveLabelsOnNodeInDPUCluster returns true if the disruptive labels need Node Effect. See
// needUpdateManagedMap for the rules.
func NeedUpdateDisruptiveLabelsOnNodeInDPUCluster(dpuNode *corev1.Node, disruptiveLabels, regularLabels map[string]string) (bool, error) {
	return needUpdateManagedMap(dpuNode.Labels, dpuNode.Annotations, disruptiveLabels, regularLabels, LastAppliedDisruptiveLabelsOnDPUKey)
}

// NeedUpdateDisruptiveAnnotationsOnNodeInDPUCluster returns true if the disruptive annotations need Node Effect.
// See needUpdateManagedMap for the rules.
func NeedUpdateDisruptiveAnnotationsOnNodeInDPUCluster(dpuNode *corev1.Node, disruptiveAnnotations, regularAnnotations map[string]string) (bool, error) {
	return needUpdateManagedMap(dpuNode.Annotations, dpuNode.Annotations, disruptiveAnnotations, regularAnnotations, LastAppliedDisruptiveAnnotationsOnDPUKey)
}

// needUpdateManagedMap decides whether a map that is applied to the node needs to change. desired is the map.
// other is the map of the other kind (immediate or disruptive) that owns keys the record may still contain. It
// returns true when:
//   - a desired entry differs from the value on the node now (a new key or a changed value). The live value
//     is compared, not the record, so a label already on the node with the desired value does not trigger
//     Node Effect, for example for a migrated manifest after an upgrade.
//   - a key this controller applied last time is in neither desired nor other. This is a removal from both
//     maps, and it is the only case where the record is read.
//
// A move of a key between the two maps with the same value on the node needs no change.
func needUpdateManagedMap(current, nodeAnnotations, desired, other map[string]string, lastAppliedKey string) (bool, error) {
	for k, v := range desired {
		if cur, ok := current[k]; !ok || cur != v {
			return true, nil
		}
	}
	lastApplied, err := lastAppliedFromAnnotations(nodeAnnotations, lastAppliedKey)
	if err != nil {
		return false, err
	}
	for k := range lastApplied {
		if _, ok := desired[k]; ok {
			continue
		}
		if _, ok := other[k]; ok {
			continue
		}
		return true, nil
	}
	return false, nil
}

// GetBFBRegistryAddressWithPort returns the full bfb-registry address with port
func GetBFBRegistryAddressWithPort(ctx context.Context, c crclient.Client, namespace, hostOnlyBase string) (string, error) {
	base := strings.TrimSuffix(hostOnlyBase, "/")
	if base == "" {
		return "", fmt.Errorf("bfb-registry base address is empty")
	}
	u, err := parseURLWithOptionalScheme(base)
	if err != nil {
		return "", fmt.Errorf("bfb-registry address: %w", err)
	}
	if u.Port() != "" {
		return "", fmt.Errorf("bfb-registry address must not contain a port (got %q)", hostOnlyBase)
	}
	svc := &corev1.Service{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: bfbregistry.PodName}, svc); err != nil {
		return "", fmt.Errorf("get bfb-registry Service %s/%s: %w", namespace, bfbregistry.PodName, err)
	}
	if len(svc.Spec.Ports) == 0 {
		return "", fmt.Errorf("bfb-registry Service %s/%s has no ports", svc.Namespace, svc.Name)
	}
	nodePort := svc.Spec.Ports[0].NodePort
	if nodePort == 0 {
		return "", fmt.Errorf("bfb-registry Service %s/%s has no NodePort allocated yet", svc.Namespace, svc.Name)
	}
	return base + ":" + strconv.Itoa(int(nodePort)), nil
}

func parseURLWithOptionalScheme(s string) (*url.URL, error) {
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	return url.Parse(s)
}

// UpdateDPURebootStatus writes status.rebootStatus with conflict-safe Patch semantics shared by
// DPUNodeReconciler and the hostagent reboot Handler.
func UpdateDPURebootStatus(ctx context.Context, c crclient.Client, dpu *provisioningv1.DPU, phase provisioningv1.RebootStatusPhase, reason, message string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.Get(ctx, crclient.ObjectKeyFromObject(dpu), dpu); err != nil {
			return err
		}
		now := metav1.Now()
		var rebootMethod *provisioningv1.RebootMethodType
		rebootReason := reason
		rebootMessage := message

		if dpu.Status.RebootStatus != nil {
			rebootMethod = dpu.Status.RebootStatus.Method
			if rebootReason == "" {
				rebootReason = dpu.Status.RebootStatus.Reason
			}
			if rebootMessage == "" {
				rebootMessage = dpu.Status.RebootStatus.Message
			}
		}

		if phase == provisioningv1.RebootStatusSucceeded && reason == "" && message == "" {
			rebootReason = ""
			rebootMessage = ""
		}

		base := dpu.DeepCopy()
		dpu.Status.RebootStatus = &provisioningv1.RebootStatus{
			Phase:              phase,
			Method:             rebootMethod,
			Reason:             rebootReason,
			Message:            rebootMessage,
			LastTransitionTime: &now,
		}
		patch := crclient.MergeFrom(base)
		return c.Status().Patch(ctx, dpu, patch)
	})
}
