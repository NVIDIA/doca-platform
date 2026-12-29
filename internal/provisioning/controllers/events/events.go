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

package events

// Define events for DPU provisioning resources.
const (
	// EventFailedCreateDPUReason indicates that DPU create execution failed.
	EventFailedCreateDPUReason = "FailedCreate"
	// EventSuccessfulCreateDPUReason indicates that DPU is successfully created.
	EventSuccessfulCreateDPUReason = "SuccessfulCreate"
	// EventFailedDeleteDPUReason indicates that DPU delete execution failed.
	EventFailedDeleteDPUReason = "FailedDelete"
	// EventSuccessfulDeleteDPUReason indicates that DPU is successfully deleted.
	EventSuccessfulDeleteDPUReason = "SuccessfulDelete"

	// EventFailedDeleteBFBReason indicates that BFB delete execution failed.
	EventFailedDeleteBFBReason = "FailedDelete"
	// EventFailedDeleteBlueFieldSoftwareReason indicates that BlueFieldSoftware delete execution failed.
	EventFailedDeleteBlueFieldSoftwareReason = "FailedDeleteBlueFieldSoftware"
	// EventFailedDownloadBFBReason indicates that BFB download execution failed.
	EventFailedDownloadBFBReason = "FailedDownload"
	// EventSuccessfulDownloadBFBReason indicates that BFB is successfully downloaded.
	EventSuccessfulDownloadBFBReason = "SuccessfulDownload"
	// EventBFBFileNotFoundReason indicates that BFB file was not found in cache.
	EventBFBFileNotFoundReason = "BFBFileNotFound"
	// EventFailedExtractBFBReason indicates that component extraction failed.
	EventFailedExtractBFBReason = "FailedExtract"
	// EventSuccessfulExtractBFBReason indicates that component extraction succeeded.
	EventSuccessfulExtractBFBReason = "SuccessfulExtract"
	// EventClusterMetadataConflictReason indicates DPUSet template and DPUDevice cluster metadata disagree.
	EventClusterMetadataConflictReason = "ClusterMetadataConflict"
	// EventClusterSelectorChangePendingReason indicates a DPU's DPUCluster no longer matches the
	// DPUSet's cluster selector; under OnDelete the delete is left to the user.
	EventClusterSelectorChangePendingReason = "ClusterSelectorChangePending"

	// EventSPIFFEEntryRegisteredReason indicates the per-DPU SPIRE ClusterStaticEntry was created or updated.
	EventSPIFFEEntryRegisteredReason = "SPIFFEEntryRegistered"
	// EventSPIFFEEntryRegistrationFailedReason indicates the ClusterStaticEntry could not be created/updated
	// (e.g. invalid serial, CRD missing, RBAC denial, transient API error).
	EventSPIFFEEntryRegistrationFailedReason = "SPIFFEEntryRegistrationFailed"
	// EventSPIFFEEntryMaskedReason indicates another ClusterStaticEntry shadows DPF's per-DPU entry.
	EventSPIFFEEntryMaskedReason = "SPIFFEEntryMasked"
	// EventSPIFFEEntryDeleteRequestedReason indicates DPF issued a delete for the ClusterStaticEntry during deprovisioning.
	EventSPIFFEEntryDeleteRequestedReason = "SPIFFEEntryDeleteRequested"
	// EventSPIFFEEntrySpecDriftReconciledReason indicates an out-of-band ClusterStaticEntry spec edit was reclaimed.
	EventSPIFFEEntrySpecDriftReconciledReason = "SPIFFEEntrySpecDriftReconciled"
	// EventSPIFFEDuplicateDPUReason indicates more than one SPIFFE-mode DPU is bound to a single DPUDevice.
	EventSPIFFEDuplicateDPUReason = "SPIFFEDuplicateDPU"

	// EventNodeJoinTokenRenewedReason indicates the DPU's kubeadm node-join
	// bootstrap token was rotated to a fresh token.
	EventNodeJoinTokenRenewedReason = "NodeJoinTokenRenewed"
	// EventNodeJoinTokenRenewalFailedReason indicates an automatic node-join
	// bootstrap token rotation attempt failed; the reconcile keeps running and
	// the DPU is no worse off than without renewal.
	EventNodeJoinTokenRenewalFailedReason = "NodeJoinTokenRenewalFailed"

	// EventNodeMetadataApplyFailedReason indicates the cluster.nodeLabels and
	// cluster.nodeAnnotations of a joined DPU could not be applied to its
	// DPU-cluster node; the DPU does not progress until they are.
	EventNodeMetadataApplyFailedReason = "NodeMetadataApplyFailed"
)
