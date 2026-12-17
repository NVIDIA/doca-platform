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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// VolumeAttachmentKind is the kind of the VolumeAttachment object
	VolumeAttachmentKind = "VolumeAttachment"
)

// VolumeAttachmentGroupVersionKind is the GroupVersionKind of the
// VolumeAttachment object
var VolumeAttachmentGroupVersionKind = GroupVersion.WithKind(VolumeAttachmentKind)

// VolumeSource references to the NV-Volume object
type VolumeSource struct {
	// Reference to the NV-Volume object
	VolumeRef *ObjectRef `json:"volumeRef,omitempty"`
}

// VolumeAttachmentStatusDPU describe the information of DPU volume
// +kubebuilder:validation:XValidation:rule="!has(self.attached) || !self.attached || !has(self.pciDevices) || self.pciDevices.all(d, has(d.bdevAttrs) != has(d.fsdevAttrs))",message="every pciDevices entry of an attached volume must set exactly one of bdevAttrs and fsdevAttrs"
type VolumeAttachmentStatusDPU struct {
	// Indicates the volume is successfully attached to the DPU node
	Attached bool `json:"attached,omitempty"`
	// PCIDevices lists the emulated functions the volume is exposed on, one per
	// host PCI controller (link). An entry of a volume that is not attached yet
	// can be partial: it records what a failed attempt created, so it can be
	// cleaned up.
	// +optional
	// +listType=map
	// +listMapKey=pciController
	PCIDevices []PCIDevice `json:"pciDevices,omitempty"`
	// PCI device address in the following format: (bus:device.function)
	//
	// Deprecated: This field is deprecated and will be removed with v32.0.0.
	// Use pciDevices instead. The node driver still writes it from the primary
	// pciDevices entry, so components that read only this field keep working
	// during a rolling upgrade or a rollback.
	PCIDeviceAddress string `json:"pciDeviceAddress,omitempty"`
	// The name of the device that was created by the storage vendor plugin
	//
	// Deprecated: This field is deprecated and will be removed with v32.0.0.
	// Use pciDevices instead. The node driver still writes it from the primary
	// pciDevices entry, so components that read only this field keep working
	// during a rolling upgrade or a rollback.
	DeviceName string `json:"deviceName,omitempty"`
	// The VUID of the emulated function. For a VF, this is the parent PF VUID.
	//
	// Deprecated: This field is deprecated and will be removed with v32.0.0.
	// Use pciDevices instead. The node driver still writes it from the primary
	// pciDevices entry, so components that read only this field keep working
	// during a rolling upgrade or a rollback.
	FuncVUID string `json:"funcVUID,omitempty"`
	// +optional
	// The attributes of the underlying block device
	//
	// Deprecated: This field is deprecated and will be removed with v32.0.0.
	// Use pciDevices instead. The node driver still writes it from the primary
	// pciDevices entry, so components that read only this field keep working
	// during a rolling upgrade or a rollback.
	BdevAttrs BdevAttrs `json:"bdevAttrs,omitempty"`
	// +optional
	// The attributes of the underlying filesystem device
	//
	// Deprecated: This field is deprecated and will be removed with v32.0.0.
	// Use pciDevices instead. The node driver still writes it from the primary
	// pciDevices entry, so components that read only this field keep working
	// during a rolling upgrade or a rollback.
	FSdevAttrs FSdevAttrs `json:"fsdevAttrs,omitempty"`
}

// PCIDevice describes the emulated function a volume is exposed on through one
// host PCI controller (link)
// +kubebuilder:validation:XValidation:rule="!has(self.bdevAttrs) || !has(self.fsdevAttrs)",message="bdevAttrs and fsdevAttrs are mutually exclusive"
type PCIDevice struct {
	// PCIController is the host PCI controller (link) the function is on, or 0
	// when the link is not known: a function other than an NVMe block or KV
	// function, whose link is not read, or one recorded by an older node driver
	// +required
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=2
	PCIController *int32 `json:"pciController,omitempty"`
	// FuncType is the type of the emulated function
	// +required
	// +kubebuilder:validation:Enum=pf;vf
	FuncType FunctionType `json:"funcType,omitempty"`
	// HotplugFunc indicates the emulated function was hotplugged
	// +required
	HotplugFunc *bool `json:"hotplugFunc,omitempty"`
	// PCI device address in the following format: (bus:device.function)
	// +optional
	PCIDeviceAddress string `json:"pciDeviceAddress,omitempty"`
	// The name of the device that was created by the storage vendor plugin
	// +optional
	DeviceName string `json:"deviceName,omitempty"`
	// The VUID of the emulated function. For a VF, this is the parent PF VUID.
	// +optional
	FuncVUID string `json:"funcVUID,omitempty"`
	// The attributes of the underlying block device
	// +optional
	BdevAttrs BdevAttrs `json:"bdevAttrs,omitempty,omitzero"`
	// The attributes of the underlying filesystem device
	// +optional
	FSdevAttrs FSdevAttrs `json:"fsdevAttrs,omitempty,omitzero"`
	// Parameters are the publish parameters of the VolumeAttachment the
	// function was exposed with
	// +optional
	Parameters map[string]string `json:"parameters,omitempty"`
}

// PrimaryPCIDevice returns the first entry of PCIDevices. Without one, it
// returns the device recorded in the deprecated fields, which is empty when the
// volume is not exposed on any function yet. It assumes the node driver records
// a single entry. PCIDevices is keyed by pciController, so its order means
// nothing once it has more than one entry, and callers then have to pick the
// entry by its pciController.
func (s *VolumeAttachmentStatusDPU) PrimaryPCIDevice() PCIDevice {
	if len(s.PCIDevices) == 0 {
		return s.LegacyPCIDevice()
	}
	return s.PCIDevices[0]
}

// LegacyPCIDevice returns the device recorded in the deprecated fields. Only
// those fields are filled; the caller adds the ones taken from the spec.
func (s *VolumeAttachmentStatusDPU) LegacyPCIDevice() PCIDevice {
	return PCIDevice{
		PCIDeviceAddress: s.PCIDeviceAddress,
		DeviceName:       s.DeviceName,
		FuncVUID:         s.FuncVUID,
		BdevAttrs:        s.BdevAttrs,
		FSdevAttrs:       s.FSdevAttrs,
	}
}

// HasLegacyPCIDevice reports whether the deprecated fields record a device.
func (s *VolumeAttachmentStatusDPU) HasLegacyPCIDevice() bool {
	return s.PCIDeviceAddress != "" || s.DeviceName != "" || s.FuncVUID != "" ||
		s.BdevAttrs != BdevAttrs{} || s.FSdevAttrs != FSdevAttrs{}
}

// SyncLegacyPCIDevice writes the primary entry of PCIDevices into the
// deprecated fields and reports whether that changed them. Without an entry,
// it leaves them unchanged.
func (s *VolumeAttachmentStatusDPU) SyncLegacyPCIDevice() bool {
	if len(s.PCIDevices) == 0 {
		return false
	}
	primary := s.PCIDevices[0]
	if s.PCIDeviceAddress == primary.PCIDeviceAddress && s.DeviceName == primary.DeviceName &&
		s.FuncVUID == primary.FuncVUID && s.BdevAttrs == primary.BdevAttrs && s.FSdevAttrs == primary.FSdevAttrs {
		return false
	}
	s.PCIDeviceAddress = primary.PCIDeviceAddress
	s.DeviceName = primary.DeviceName
	s.FuncVUID = primary.FuncVUID
	s.BdevAttrs = primary.BdevAttrs
	s.FSdevAttrs = primary.FSdevAttrs
	return true
}

// ClearLegacyPCIDevice empties the deprecated fields.
func (s *VolumeAttachmentStatusDPU) ClearLegacyPCIDevice() {
	s.PCIDeviceAddress = ""
	s.DeviceName = ""
	s.FuncVUID = ""
	s.BdevAttrs = BdevAttrs{}
	s.FSdevAttrs = FSdevAttrs{}
}

// FSdevAttrs represents the attributes of the underlying filesystem device
type FSdevAttrs struct {
	// Filesystem tag identified by SNAP on the host (used for the mount).
	// Relevant for volume of type filesystem
	FilesystemTag string `json:"filesystemTag,omitempty"`
}

// BdevAttrs represents the attributes of the underlying block device
type BdevAttrs struct {
	// The namespace ID within the NVME controller
	NVMeNsID int64 `json:"nvmeNsID,omitempty"`
	// The nvme namespace UUID
	NVMeUUID string `json:"nvmeUUID,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:metadata:annotations=helm.sh/resource-policy=keep

// VolumeAttachment captures the intent to attach/detach the specified NV-Volume
// to/from the specified node. VolumeAttachment is an internal API, it is not
// intended to be used by users.
type VolumeAttachment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              VolumeAttachmentSpec   `json:"spec"`
	Status            VolumeAttachmentStatus `json:"status,omitempty"`
}

// pciControllers is checked for immutability on the spec, since a rule on the
// field itself does not run when the field is added or removed. An omitted and
// an empty list both request no specific link and are interchangeable.
// +kubebuilder:validation:XValidation:rule="(has(self.pciControllers) ? size(self.pciControllers) : 0) == (has(oldSelf.pciControllers) ? size(oldSelf.pciControllers) : 0) && (!has(self.pciControllers) || !has(oldSelf.pciControllers) || self.pciControllers == oldSelf.pciControllers)",message="pciControllers field is immutable"

// VolumeAttachmentSpec defines the desired state of VolumeAttachment
type VolumeAttachmentSpec struct {
	// The name of the node that the volume should be attached to
	NodeName string `json:"nodeName,omitempty"`
	// Reference to the NV-Volume object
	Source VolumeSource `json:"source,omitempty"`
	// Reference to the SV-VolumeAttachment object
	VolumeAttachmentRef *ObjectRef `json:"volumeAttachmentRef,omitempty"`
	// Opaque static publish properties of the volume returned by the plugin
	Parameters map[string]string `json:"parameters,omitempty"`
	// FunctionTypeConfig is the configuration for the emulated function that
	// should be used to attach the volume
	FunctionTypeConfig `json:",inline"`
	// PCIControllers lists the host PCI controllers (links) the volume should
	// be attached through, counting from 1. Only one controller is supported:
	// the volume is attached through a single function on that link. Omitting
	// the field, or an empty list, requests no specific link: the volume is
	// attached through a single function on whichever link SNAP picks.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=1
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=2
	PCIControllers []int32 `json:"pciControllers,omitempty"`
}

// ParsePCIControllers returns the host PCI controller pciControllers requests,
// counting from 1, or 0 when it requests no specific controller.
func ParsePCIControllers(pciControllers []int32) (int32, error) {
	switch {
	case len(pciControllers) == 0:
		return 0, nil
	case len(pciControllers) > 1:
		return 0, fmt.Errorf("invalid pciControllers %v: only one PCI controller is supported", pciControllers)
	case pciControllers[0] < 1 || pciControllers[0] > 2:
		return 0, fmt.Errorf("invalid pciControllers %v: the PCI controller must be 1 or 2", pciControllers)
	}
	return pciControllers[0], nil
}

// VolumeAttachmentStatus defines the observed state of VolumeAttachment
type VolumeAttachmentStatus struct {
	// Indicates the volume is successfully attached to the target storage
	// system
	// +optional
	StorageAttached bool `json:"storageAttached,omitempty"`
	// The last error encountered during the attach operation, if any
	// +optional
	Message string `json:"message,omitempty"`
	// Details about the DPU attachment
	// +optional
	DPU VolumeAttachmentStatusDPU `json:"dpu,omitempty"`
}

// +kubebuilder:object:root=true

// VolumeAttachmentList contains a list of VolumeAttachment
type VolumeAttachmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VolumeAttachment `json:"items"`
}

func init() {
	SchemeBuilder.Register(&VolumeAttachment{}, &VolumeAttachmentList{})
}
