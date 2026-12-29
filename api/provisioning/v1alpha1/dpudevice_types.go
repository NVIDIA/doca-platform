/*
Copyright 2025 NVIDIA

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
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/nvidia/doca-platform/pkg/conditions"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

const (
	// DPUDeviceKind is the kind of the DPUDevice object
	DPUDeviceKind = "DPUDevice"

	// DPUDeviceFinalizer is the finalizer used to prevent DpuDevice deletion
	// while DPU is using it
	DPUDeviceFinalizer = DPUProvisioningPrefix + "dpudevice-protection"

	// BMCCredentialFinalizer protects per-device BMC credential Secrets and
	// holds DPUDevice deletion until credential cleanup completes.
	BMCCredentialFinalizer = DPUProvisioningPrefix + "bmc-credential"

	// DPUDeviceLabelSkipHWProvisioning indicates the device should skip
	// hardware-specific provisioning steps (install, FW config, reboot).
	DPUDeviceLabelSkipHWProvisioning = DPUProvisioningPrefix + "skip-hw-provisioning"

	// SPIFFEDeregistrationFinalizer is added to a SPIFFE-mode DPUDevice and
	// held until its per-DPU SPIRE ClusterStaticEntry CR has been removed from
	// the K8s API. It enforces the deletion-ordering invariant that the
	// ClusterStaticEntry is GC'd before the DPUDevice, so a reflashed DPU
	// cannot race a stale identity entry.
	SPIFFEDeregistrationFinalizer = DPUProvisioningPrefix + "spiffe-deregistration"

	// RotateBMCServerCertificateAnnotation requests a manual rotation of the
	// DPU BMC mTLS server certificate. The annotation value is an opaque token
	// (any non-empty string; a timestamp or UUID is recommended). Rotation is
	// triggered when the value differs from
	// status.bmcServerCertificate.observedManualTrigger; after a successful
	// rotation the controller copies the value into observedManualTrigger so
	// the same trigger is not processed twice.
	RotateBMCServerCertificateAnnotation = DPUProvisioningPrefix + "rotate-bmc-server-certificate"

	// BMCFactoryResetRejectedPasswordAnnotationPrefix is the annotation key
	// prefix on the BMC credential Secret. The full key is this prefix plus the
	// DPUDevice UID, and the value is the hex SHA-256 of the Secret password
	// the BMC rejected while a factory reset was being confirmed. It lives on
	// the Secret, which a DPUDevice reader cannot get, so the marker is not a
	// password oracle. A shared Secret records one rejection per device. Set
	// the annotation to "retry" after an out-of-band reset that did not change
	// the password; absence alone is not a retry.
	//
	// The name segment stays within the 63-character annotation limit for a
	// UUID UID: "fr-rejected-" is 12 characters and a UID is 36.
	BMCFactoryResetRejectedPasswordAnnotationPrefix = DPUProvisioningPrefix + "fr-rejected-"

	// BMCFactoryResetRetryAnnotationValue requests another completion probe
	// without changing the password.
	BMCFactoryResetRetryAnnotationValue = "retry"
)

// DPUDeviceGroupVersionKind is the GroupVersionKind of the DPUDevice object
var DPUDeviceGroupVersionKind = GroupVersion.WithKind(DPUDeviceKind)

// DPUDevice condition types
const (
	// ConditionDpuDeviceDiscovered indicates that the DPU has been discovered
	ConditionDpuDeviceDiscovered conditions.ConditionType = "Discovered"
	// ConditionDpuDeviceNodeAttached indicates that the DPU is attached to
	// a node
	ConditionDpuDeviceNodeAttached conditions.ConditionType = "NodeAttached"
	// ConditionDpuDeviceBMCFactoryResetReady indicates that the BMC factory
	// reset step of initialization has finished, either because the BMC was
	// reset and came back or because the policy said not to reset it. The
	// reason distinguishes the two.
	ConditionDpuDeviceBMCFactoryResetReady conditions.ConditionType = "BMCFactoryResetReady"
	// ConditionDpuDeviceInitialized indicates that the DPU interface has
	// been initialized
	ConditionDpuDeviceInitialized conditions.ConditionType = "Initialized"
	// ConditionDpuDeviceReady indicates that the DPUDevice is ready
	ConditionDpuDeviceReady conditions.ConditionType = "Ready"
	// ConditionBMCCredentialsReady reports the health of BMC
	// credential resolution.
	ConditionBMCCredentialsReady conditions.ConditionType = "BMCCredentialsReady"
	// ConditionSPIFFEEntryReady reports whether the per-DPU SPIRE
	// ClusterStaticEntry has been registered and rendered (L1 composite mirror
	// of the upstream entry status).
	ConditionSPIFFEEntryReady conditions.ConditionType = "SPIFFEEntryReady"
	// ConditionDpuDeviceBMCServerCertificateReady indicates the BMC mTLS server
	// certificate is installed, valid, and not within its renew-before window.
	ConditionDpuDeviceBMCServerCertificateReady conditions.ConditionType = "BMCServerCertificateReady"
	// ConditionDpuDeviceCATrustBundleReady indicates whether the desired CA
	// trust bundle has been reconciled to the device BMC truststore.
	ConditionDpuDeviceCATrustBundleReady conditions.ConditionType = "CATrustBundleReady"
	// ConditionDpuDeviceUEFIPasswordReady reports whether the DPU UEFI menu
	// password matches the uefiPassword key of the BMC credential Secret, as
	// far as DPF can tell. While a change waits for the DPU's next reboot it is
	// Unknown with reason Pending. It is not an input to Ready.
	ConditionDpuDeviceUEFIPasswordReady conditions.ConditionType = "UEFIPasswordReady"
)

// UEFIPasswordReady condition reasons. A change that waits for the DPU's next
// reboot, or for the UEFI to boot once after a BMC factory reset, is reported
// with the generic reason Pending.
const (
	// ReasonUEFIPasswordApplied indicates the UEFI applied the last change DPF
	// staged: the BMC showed a boot after the change was staged. A BF3 BMC
	// reports a change the UEFI refused at boot exactly like an applied one,
	// so on BF3 the condition message says that a refusal cannot be detected.
	ReasonUEFIPasswordApplied = "UEFIPasswordApplied"
	// ReasonUEFIPasswordSkipped indicates DPF does not manage the UEFI password
	// of this device: the BMC credential Secret has no uefiPassword key, the
	// install interface is not Redfish, the deployment is not zero-trust, the
	// device has the skip-hw-provisioning label, or it is a BlueField-4 CMX.
	ReasonUEFIPasswordSkipped = "UEFIPasswordSkipped"
	// ReasonUEFIPasswordRejected indicates the BMC refused the change (BF4):
	// the current password DPF sent is wrong, or the new password breaks the
	// BMC's rules (length, ASCII). The BMC answers both alike.
	ReasonUEFIPasswordRejected = "UEFIPasswordRejected"
	// ReasonUEFIPasswordUnsupported indicates the BMC firmware cannot change
	// the UEFI password over Redfish.
	ReasonUEFIPasswordUnsupported = "UEFIPasswordUnsupported"
	// ReasonUEFIPasswordSecretNotFound indicates the Secret that holds the
	// current or the new UEFI password is gone.
	ReasonUEFIPasswordSecretNotFound = "UEFIPasswordSecretNotFound"
	// ReasonUEFIPasswordInvalid indicates DPF does not send the uefiPassword:
	// it has a character that is not printable ASCII, such as a line break at
	// its end, or it is only spaces. DPF checks nothing else; the BMC (BF4) or
	// the UEFI (BF3) applies the platform's password rules.
	ReasonUEFIPasswordInvalid = "UEFIPasswordInvalid"
	// ReasonUEFIPasswordChangeFailed indicates any other failure. The message
	// carries the HTTP status and the Redfish error code, never the BMC's text.
	ReasonUEFIPasswordChangeFailed = "UEFIPasswordChangeFailed"
)

// BMCServerCertificateReady condition reasons
const (
	// ReasonBMCServerCertificateRotationPending indicates a rotation was
	// requested and its condition is being persisted before the controller
	// replaces the CertificateRequest.
	ReasonBMCServerCertificateRotationPending = "BMCServerCertificateRotationPending"
	// ReasonBMCServerCertificateRotating indicates a rotation is in progress
	// (CSR generated / CR pending).
	ReasonBMCServerCertificateRotating = "BMCServerCertificateRotating"
	// ReasonBMCServerCertificateRotationFailed indicates the last rotation
	// attempt failed.
	ReasonBMCServerCertificateRotationFailed = "BMCServerCertificateRotationFailed"
	// ReasonBMCServerCertificateUntrusted indicates the BMC presents a server
	// certificate that does not chain to the current DPF CA (or fails identity
	// pinning). The controller re-runs setUpMTLS over basic auth without
	// clearing Initialized.
	ReasonBMCServerCertificateUntrusted = "BMCServerCertificateUntrusted"
	// ReasonBMCIPChanged indicates the BMC IP changed and the controller is
	// re-issuing the IP-bound BMC server certificate before declaring the
	// DPUDevice ready again.
	ReasonBMCIPChanged = "BMCIPChanged"
	// ReasonRedfishClientCertStale indicates the controller's Redfish client
	// certificate does not chain to the current DPF CA. The controller forces
	// cert-manager to reissue it.
	ReasonRedfishClientCertStale = "RedfishClientCertStale"
)

// BMCCredentialsReady condition reasons
const (
	// ReasonCATrustBundleSynced indicates CA trust bundle is successfully
	// synced to BMC.
	ReasonCATrustBundleSynced = "CATrustBundleSynced"
	// ReasonCATrustBundleSyncing indicates CA trust bundle sync is in progress.
	ReasonCATrustBundleSyncing = "CATrustBundleSyncing"
	// ReasonCredentialsSecretNotFound indicates the referenced secret
	// does not exist.
	ReasonCredentialsSecretNotFound = "CredentialsSecretNotFound"
	// ReasonCredentialsSecretInvalid indicates the secret exists but
	// is malformed.
	ReasonCredentialsSecretInvalid = "CredentialsSecretInvalid"
	// ReasonBMCAuthenticationFailed indicates the password was rejected by
	// the BMC.
	ReasonBMCAuthenticationFailed = "BMCAuthenticationFailed"
	// ReasonModeSwitchNotAllowed indicates an attempt to switch from per-device
	// to shared mode.
	ReasonModeSwitchNotAllowed = "ModeSwitchNotAllowed"
	// ReasonSharedCredentialSecretNotAllowed indicates a per-device BMC
	// credential secret is already referenced by another DPUDevice and must not
	// be shared.
	ReasonSharedCredentialSecretNotAllowed = "SharedCredentialSecretNotAllowed"
	// ReasonCATrustBundleSyncFailed indicates CA trust bundle sync to
	// BMC failed.
	ReasonCATrustBundleSyncFailed = "CATrustBundleSyncFailed"
	// ReasonCATrustBundleUnavailable indicates desired CA trust bundle is
	// unavailable or invalid.
	ReasonCATrustBundleUnavailable = "CATrustBundleUnavailable"
)

// BMCFactoryResetReady condition reasons
const (
	// ReasonFactoryResetInProgress indicates ResetToDefaults was accepted by
	// the BMC and DPF is waiting for the BMC to come back.
	ReasonFactoryResetInProgress = "FactoryResetInProgress"
	// ReasonFactoryResetAwaitingCompletion indicates the BMC still accepts its
	// pre-reset credential after accepting ResetToDefaults. DPF keeps checking
	// that credential until the delayed reset starts, without repeatedly
	// trying the rejected factory-default credential.
	ReasonFactoryResetAwaitingCompletion = "FactoryResetAwaitingCompletion"
	// ReasonFactoryResetCredentialRejected indicates the pre-reset credential
	// Secret password was rejected while a delayed factory reset was being
	// confirmed. Later passes try only the factory default password unless the
	// Secret password changes, so a timeout cannot cause that rejected password
	// to be sent again.
	ReasonFactoryResetCredentialRejected = "FactoryResetCredentialRejected"
	// ReasonFactoryResetCredentialRecordFailed indicates the rejected password
	// could not be recorded on the Secret. Completion probes pause until an
	// explicit retry is requested.
	ReasonFactoryResetCredentialRecordFailed = "FactoryResetCredentialRecordFailed"
	// ReasonFactoryResetFailed indicates the factory reset step failed. Before
	// ResetToDefaults is accepted, submission is retried with backoff. After a
	// request time is set, both completion-probe passwords were rejected. The
	// rejected Secret password is not sent again until it changes. A retry
	// after that change sends the factory default again, so a BMC put back on
	// the factory default out of band can complete. Set the rejection
	// annotation on the credential Secret to "retry" to retry without changing
	// the password.
	ReasonFactoryResetFailed = "FactoryResetFailed"
	// ReasonFactoryResetCompleted indicates the BMC came back from the factory
	// reset and initialization may continue.
	ReasonFactoryResetCompleted = "FactoryResetCompleted"
	// ReasonFactoryResetSkipped indicates no reset was performed, because the
	// policy is Never, because the device was already managed by DPF before
	// this feature existed, or because the install interface is not Redfish.
	ReasonFactoryResetSkipped = "FactoryResetSkipped"
)

// BMCFactoryResetPolicy controls whether DPF resets a DPU BMC to factory
// defaults while initializing the DPUDevice. The enum and default are declared
// on each field that uses it, so they show up in the CRD schema at that field.
type BMCFactoryResetPolicy string

const (
	// BMCFactoryResetPolicyOnInitialization resets the BMC to factory defaults
	// once, while the DPUDevice is being initialized.
	BMCFactoryResetPolicyOnInitialization BMCFactoryResetPolicy = "OnInitialization"
	// BMCFactoryResetPolicyNever never resets the BMC.
	BMCFactoryResetPolicyNever BMCFactoryResetPolicy = "Never"
	// BMCFactoryResetPolicyDefault is the policy that applies when the field is
	// left unset. It must stay in step with fields of this type that use API
	// server defaulting.
	BMCFactoryResetPolicyDefault = BMCFactoryResetPolicyOnInitialization
)

// GetBMCFactoryResetPolicy resolves an optional policy field. An object that
// bypassed API server defaulting — a unit test fixture, anything built in
// memory — carries no value, and reads here as whatever the CRD default would
// have written.
func GetBMCFactoryResetPolicy(policy BMCFactoryResetPolicy) BMCFactoryResetPolicy {
	if policy == "" {
		return BMCFactoryResetPolicyDefault
	}
	return policy
}

var (
	// DPUDeviceConditions are seeded on every DPUDevice by its controller.
	DPUDeviceConditions = []conditions.ConditionType{
		ConditionDpuDeviceReady,
	}

	// DPUDeviceOwnedConditions are all conditions the DPUDevice controller is
	// authoritative for. The step conditions are owned but not seeded: each
	// is written by the step that evaluates it, and the steps that run
	// differ by install interface.
	DPUDeviceOwnedConditions = append(slices.Clone(DPUDeviceConditions),
		ConditionDpuDeviceDiscovered,
		ConditionDpuDeviceBMCFactoryResetReady,
		ConditionDpuDeviceNodeAttached,
		ConditionDpuDeviceInitialized,
		ConditionBMCCredentialsReady,
		ConditionSPIFFEEntryReady,
		ConditionDpuDeviceBMCServerCertificateReady,
		ConditionDpuDeviceCATrustBundleReady,
		ConditionDpuDeviceUEFIPasswordReady,
	)
)

// DPUDeviceSpec defines the content of DPUDevice
type DPUDeviceSpec struct {
	// PSID is the Product Serial ID of the device.
	// It's used to track the device's lifecycle and for inventory management.
	// This value is immutable and should not be changed once set.
	// Example: "MT_0001234567", "MT25066004C7"
	//
	// Deprecated: This field is deprecated and will be removed in a future
	// version. Use status.psid instead.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="PSID is immutable"
	// +optional
	PSID *string `json:"psid,omitempty"`

	// SerialNumber is the serial number of the device.
	// If not provided, the controller reads it from the BMC and records it in
	// status.serialNumber.
	// It cannot be changed or removed once set.
	// Example: "MT_0001234567", "MT25066004C7"
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Serial Number is immutable"
	// +kubebuilder:validation:MinLength=1
	// +optional
	SerialNumber string `json:"serialNumber,omitempty"`

	// OPN is the Ordering Part Number of the device. It's used to track the
	// device's compatibility with different software versions. This value is
	// immutable and should not be changed once set.
	// Example: "900-9D3B4-00SV-EA0"
	//
	// Deprecated: This field is deprecated and will be removed in a future
	// version. Use status.opn instead.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="OPN is immutable"
	// +optional
	OPN *string `json:"opn,omitempty"`

	// BMCIP is the IP address of the BMC (Base Management Controller) on the
	// device. This is used for remote management and monitoring of the device.
	// When this value changes, the controller re-establishes secure
	// communication with the BMC and re-issues the IP-bound BMC server
	// certificate without reprovisioning the DPU.
	// It is an IPv4 address, or a global or unique-local IPv6 address in
	// canonical form, which needs ipFamilyPolicy IPv6 or DualStack. DPF
	// reaches the BMC in this address's family, and a change keeps the family.
	// Example: "10.1.2.3" or "fd00:10:110::201"
	// +kubebuilder:validation:XValidation:rule="self.contains(':') ? (isIP(self) && ip.isCanonical(self) && ip(self).isGlobalUnicast()) : isIP(self)",message="bmcIp must be an IPv4 address, or a global or unique-local IPv6 address in canonical form, for example fd00:10:110::201"
	// +optional
	BMCIP *string `json:"bmcIp,omitempty"`

	// BMCPort is the port number of the BMC (Base Management Controller) on the
	// device. This is used for remote management and monitoring of the device.
	// This value is immutable and should not be changed once set.
	// Example: 443
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="BMCPort is immutable"
	// +kubebuilder:default=443
	// +optional
	BMCPort *uint32 `json:"bmcPort,omitempty"`

	// NumberOfPFs is the number of PFs on the device.
	// This value is immutable and should not be changed once set.
	// Example: 1
	// +kubebuilder:default:=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Number of PFs is immutable"
	// +optional
	NumberOfPFs *int `json:"numberOfPFs,omitempty"`

	// NICDeviceCount is the expected number of NIC devices used by dpu-agent
	// provisioning. Valid range is 1 to 8. When unspecified, it defaults to 8.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=8
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="NICDeviceCount is immutable"
	// +optional
	NICDeviceCount *int `json:"nicDeviceCount,omitempty"`

	// PF0Name is the name of the PF0 on the device.
	// This value is immutable and should not be changed once set.
	// Example: "eth0"
	//
	// Deprecated: This field is deprecated and will be removed in a future
	// version. Use status.pf0Name instead.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="PF0 Name is immutable"
	// +optional
	PF0Name *string `json:"pf0Name,omitempty"`

	// BMCCredentialSecretName is the name of a Secret in the same namespace
	// containing per-device BMC credentials. The secret must contain a
	// "password" key with the BMC credential value. If specified, this password
	// takes precedence over the shared bmc-shared-password secret.
	// The Secret may also contain a "uefiPassword" key: DPF then sets the DPU
	// UEFI menu password to its value, and the DPU's next reboot applies it.
	// Without that key, or with an empty value, DPF does not change the UEFI
	// password. The same applies to the shared bmc-shared-password secret.
	// +optional
	BMCCredentialSecretName *string `json:"bmcCredentialSecretName,omitempty"`

	// BMCFactoryResetPolicy controls whether DPF resets this DPU BMC to factory
	// defaults while initializing the DPUDevice. The reset clears all BMC
	// configuration, including network settings, so the BMC must obtain its
	// address via DHCP.
	// - OnInitialization (default): reset the BMC once, while the DPUDevice is
	//   initialized.
	// - Never: never reset.
	// The value is honored only until the factory reset step finishes; changing
	// it after BMCFactoryResetReady is True has no effect. The policy applies
	// only when the install interface is Redfish. Other install interfaces
	// never reset the BMC; BMCFactoryResetReady reports FactoryResetSkipped
	// unless a reset was already recorded under Redfish.
	// +kubebuilder:validation:Enum=OnInitialization;Never
	// +kubebuilder:default=OnInitialization
	// +optional
	BMCFactoryResetPolicy BMCFactoryResetPolicy `json:"bmcFactoryResetPolicy,omitempty"`

	// Specifies details on the K8S cluster to join
	// +optional
	Cluster *DPUDeviceClusterSpec `json:"cluster,omitempty"`

	// Values contains free-form per-device values used to render a
	// DPUFlavorTemplate into a concrete generated DPUFlavor for this device.
	// +optional
	Values *runtime.RawExtension `json:"values,omitempty"`
}

// DPUDeviceClusterSpec holds node labels and annotations propagated from
// DPUDevice to the DPU and cluster node.
type DPUDeviceClusterSpec struct {
	// NodeLabels specifies labels to be added to the DPU cluster node for
	// this device. They are applied immediately, with the same rules as
	// DPUSet cluster.nodeLabels.
	// +optional
	NodeLabels map[string]string `json:"nodeLabels,omitempty"`
	// NodeAnnotations specifies annotations to be added to the DPU cluster node
	// for this device.
	// +optional
	NodeAnnotations map[string]string `json:"nodeAnnotations,omitempty"`
}

type DPUDeviceStatus struct {
	// PSID is the Product Serial ID of the device.
	// It's used to track the device's lifecycle and for inventory management.
	// This value is discovered and should not be changed once set.
	// Example: "MT_0001234567", "MT25066004C7"
	// +optional
	PSID *string `json:"psid,omitempty"`

	// SerialNumber is the serial number of the device.
	// It's used to track the device's lifecycle and for inventory management.
	// This value is discovered and should not be changed once set.
	// Example: "MT_0001234567", "MT25066004C7"
	// +optional
	SerialNumber *string `json:"serialNumber,omitempty"`

	// OPN is the Ordering Part Number of the device. It's used to track the
	// device's compatibility with different software versions. This value is
	// discovered and should not be changed once set.
	// Example: "900-9D3B4-00SV-EA0"
	// +optional
	OPN *string `json:"opn,omitempty"`

	// BMCIP is the IP address of the BMC (Base Management Controller) on the
	// device. This is used for remote management and monitoring of the device.
	// The controller synchronizes this value from spec.bmcIp after reconciling
	// an address change.
	// Example: "10.1.2.3" or "fd00:10:110::201"
	// +optional
	BMCIP *string `json:"bmcIp,omitempty"`

	// BMCPort is the port number of the BMC (Base Management Controller) on the
	// device. This is used for remote management and monitoring of the device.
	// This value is immutable and should not be changed once set.
	// Example: 443
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=443
	// +optional
	BMCPort *uint32 `json:"bmcPort,omitempty"`

	// PCIAddress is the PCI address of the device in the host system.
	// Example: "0000-03-00", "03-00"
	// +optional
	PCIAddress *string `json:"pciAddress,omitempty"`

	// PF0Name is the name of the PF0 on the device.
	// Example: "eth0"
	// +optional
	PF0Name *string `json:"pf0Name,omitempty"`

	// PF0MAC is the MAC address of the PF0 on the device.
	// Example: "00:00:00:00:00:00"
	// +kubebuilder:validation:Pattern=`^([0-9A-Fa-f]{2}[:-]){5}([0-9A-Fa-f]{2})$`
	// +optional
	PF0MAC *string `json:"pf0Mac,omitempty"`

	// DPUType is the type of the DPU.
	// +kubebuilder:validation:Enum=Unknown;BlueField2;BlueField3;BlueField4;BlueField4CMX
	// +kubebuilder:default=Unknown
	// +optional
	DPUType DPUType `json:"dpuType,omitempty"`

	// NICs is one entry per ConnectX chassis on the node, ordered by
	// LocationOrdinalValue. A BlueField4CMX node reports both CX9s here.
	// Firmware versions are stored on the DPU, not on these entries.
	// Optional, so BlueField3 and BlueField4 objects are unchanged.
	// +listType=map
	// +listMapKey=id
	// +optional
	NICs []DPUDeviceNIC `json:"nics,omitempty"`

	// DPUMode is the mode of the DPU.
	// +kubebuilder:default=dpu
	// +optional
	DPUMode DpuModeType `json:"dpuMode,omitempty"`

	// SecureBoot indicates the current UEFI Secure Boot state.
	// +optional
	SecureBoot *SecureBootStatus `json:"secureBoot,omitempty"`

	// BMCCredentialSecretName is the name of the Secret last used successfully
	// for BMC authentication.
	// +optional
	BMCCredentialSecretName *string `json:"bmcCredentialSecretName,omitempty"`

	// BMCFactoryResetRequestTime is when DPF submitted ResetToDefaults to the
	// BMC. It is nil until the request has been accepted, and once set it is
	// never cleared: it is what keeps the BMC from being reset again for
	// this DPUDevice.
	// +optional
	BMCFactoryResetRequestTime *metav1.Time `json:"bmcFactoryResetRequestTime,omitempty"`

	// BMCServerCertificate reports the BMC mTLS server certificate
	// rotation state.
	// +optional
	BMCServerCertificate *CertificateStatus `json:"bmcServerCertificate,omitempty"`
	// CATrustBundle stores trust bundle reconciliation progress
	// for the DPUDevice.
	// +optional
	CATrustBundle *TrustBundleStatus `json:"caTrustBundle,omitempty"`

	// UEFIPasswordSecretName names the BMC credential Secret whose
	// uefiPassword the DPU UEFI holds, as far as DPF knows. It is empty until
	// DPF has set the UEFI password: the UEFI then still has its factory
	// password. Status holds Secret names only, never a password.
	// +optional
	UEFIPasswordSecretName *string `json:"uefiPasswordSecretName,omitempty"`

	// UEFIPasswordStagedSecretName names the BMC credential Secret whose
	// uefiPassword DPF has sent to the BMC and the DPU UEFI has not applied
	// yet. DPF records it before it sends the change, keeps it when the BMC
	// accepts the change or the BMC's answer is lost, and takes it back when
	// the BMC does not take the change. The DPU's next reboot applies it. It is
	// empty when no change is waiting.
	// +optional
	UEFIPasswordStagedSecretName *string `json:"uefiPasswordStagedSecretName,omitempty"`

	// UEFIPasswordStagedLastBootTime is the DPU's last boot time, on the
	// DPU's own clock, when DPF sent the change named by
	// uefiPasswordStagedSecretName: BootProgress.LastStateTime on
	// BlueField-4, and the BIOS DateTime on BlueField-3. The boot that
	// applies the change gives the DPU another boot time, so DPF compares
	// the DPU's clock only with itself. It is empty when the DPU reported no
	// boot time then; any boot time it reports later shows a boot since.
	// +optional
	UEFIPasswordStagedLastBootTime *metav1.Time `json:"uefiPasswordStagedLastBootTime,omitempty"`

	// +optional
	Conditions []metav1.Condition `json:"conditions"`
}

// CertificateStatus reports the rotation state of a DPF-managed certificate.
type CertificateStatus struct {
	// NotAfter is the expiry time of the certificate currently installed. It is
	// taken from the issued certificate at rotation time.
	// +optional
	NotAfter *metav1.Time `json:"notAfter,omitempty"`

	// IssuedForBMCIP is the BMC address the installed certificate was issued
	// for. When it differs from status.bmcIp, the identity bound into the
	// certificate no longer matches the address the controller talks to and
	// the certificate must be re-established. It is empty on devices
	// provisioned before this field existed; the controller records it on the
	// next successful rotation or expiry backfill.
	// +optional
	IssuedForBMCIP *string `json:"issuedForBMCIP,omitempty"`

	// LastRotationTime is the time DPF last successfully rotated
	// the certificate.
	// +optional
	LastRotationTime *metav1.Time `json:"lastRotationTime,omitempty"`

	// ObservedManualTrigger records the value of the manual rotation annotation
	// that was last honored, so the same trigger is not processed twice.
	// +optional
	ObservedManualTrigger *string `json:"observedManualTrigger,omitempty"`
}

// TrustBundleStatus reports reconciliation progress for a CA trust bundle.
type TrustBundleStatus struct {
	// ObservedBundleHash records the last successfully applied bundle hash.
	// +optional
	ObservedBundleHash *string `json:"observedBundleHash,omitempty"`
	// LastUpdateTime is when the last successful reconciliation completed.
	// +optional
	LastUpdateTime *metav1.Time `json:"lastUpdateTime,omitempty"`
}

// SecureBootStatus represents the UEFI Secure Boot configuration status on
// the DPU.
type SecureBootStatus struct {
	// Enabled indicates whether UEFI Secure Boot is currently enabled on
	// the DPU.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
}

// DPUDeviceNIC is one ConnectX on the node.
type DPUDeviceNIC struct {
	// ID is the Redfish chassis id, for example CX_0. A BlueField chassis id
	// is Card1 or BlueField_0.
	// +kubebuilder:validation:MinLength=1
	// +required
	ID string `json:"id,omitempty"`

	// SerialNumber is the serial number of the ConnectX.
	// +kubebuilder:validation:MinLength=1
	// +optional
	SerialNumber string `json:"serialNumber,omitempty"`

	// OPN is the Ordering Part Number of the ConnectX.
	// +kubebuilder:validation:MinLength=1
	// +optional
	OPN string `json:"opn,omitempty"`

	// Model is the ConnectX product name, for example
	// "ConnectX-9 800GE 2P NIC".
	// +kubebuilder:validation:MinLength=1
	// +optional
	Model string `json:"model,omitempty"`
}

type DPUType string

const (
	DPUTypeUnknown       DPUType = "Unknown"
	DPUTypeBlueField2    DPUType = "BlueField2"
	DPUTypeBlueField3    DPUType = "BlueField3"
	DPUTypeBlueField4    DPUType = "BlueField4"
	DPUTypeBlueField4CMX DPUType = "BlueField4CMX"
)

// IsBF4Family reports whether t is provisioned like a BlueField-4:
// from a BlueFieldSoftware with an OS ISO and a PLDM firmware bundle,
// instead of a BFB.
func (t DPUType) IsBF4Family() bool {
	return t == DPUTypeBlueField4 || t == DPUTypeBlueField4CMX
}

var _ conditions.GetSet = &DPUDevice{}

// GetConditions returns the conditions of the DPUDevice.
func (d *DPUDevice) GetConditions() []metav1.Condition {
	if d.Status.Conditions == nil {
		return []metav1.Condition{}
	}
	return d.Status.Conditions
}

// SetConditions sets the conditions of the DPUDevice.
func (d *DPUDevice) SetConditions(conditions []metav1.Condition) {
	d.Status.Conditions = conditions
}

// ResolvedSerialNumber returns spec.serialNumber if set, otherwise the serial
// number discovered from the BMC. It is empty until one of them is known.
func (d *DPUDevice) ResolvedSerialNumber() string {
	if d.Spec.SerialNumber != "" {
		return d.Spec.SerialNumber
	}
	if d.Status.SerialNumber != nil {
		return *d.Status.SerialNumber
	}
	return ""
}

// BMCAddress returns the base URL of the BMC's Redfish service, for example
// https://10.0.110.121:443 or https://[fd00:10:110::201]:443. It returns ""
// until status records the BMC address and port.
func (d *DPUDevice) BMCAddress() string {
	if d.Status.BMCIP == nil || d.Status.BMCPort == nil {
		return ""
	}

	port := strconv.FormatUint(uint64(*d.Status.BMCPort), 10)
	return "https://" + net.JoinHostPort(*d.Status.BMCIP, port)
}

// BMCIPLabelValue returns the value of the
// provisioning.dpu.nvidia.com/dpudevice-bmc-ip label for a BMC address. A
// label value can't hold ":", so an IPv6 address is written in full, eight
// groups of four lowercase hex digits joined by "-", the format NICo uses for
// its carbide.nvidia.com/host-bmc-ip label. Replacing "-" with ":" gives the
// address back. An IPv4 address is unchanged. For example, fd00:10:110::201
// is fd00-0010-0110-0000-0000-0000-0000-0201.
func BMCIPLabelValue(addr netip.Addr) string {
	addr = addr.Unmap().WithZone("")
	if addr.Is4() {
		return addr.String()
	}
	return strings.ReplaceAll(addr.StringExpanded(), ":", "-")
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:metadata:annotations=helm.sh/resource-policy=keep
// TODO: Add e2e test when we add scenarios that include creating our own
// DPUNode and DPUDevice objects
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63", message="name length can't be bigger than 63 chars"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.spec) || !has(oldSelf.spec.serialNumber) || (has(self.spec) && has(self.spec.serialNumber))",message="spec.serialNumber cannot be removed once set"
// +kubebuilder:validation:XValidation:rule="!has(self.spec) || !has(self.spec.serialNumber) || !has(self.status) || !has(self.status.serialNumber) || self.spec.serialNumber == self.status.serialNumber",message="spec.serialNumber must match the serial number discovered from the BMC"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=`.status.conditions[?(@.type=='Ready')].status`
// +kubebuilder:printcolumn:name="BMC IP",type="string",JSONPath=".spec.bmcIp"
// +kubebuilder:printcolumn:name="Serial Number",type="string",JSONPath=".status.serialNumber"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// DPUDevice is the Schema for the dpudevices API
type DPUDevice struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DPUDeviceSpec   `json:"spec,omitempty"`
	Status DPUDeviceStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// DPUDeviceList contains a list of DPUDevices
type DPUDeviceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DPUDevice `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DPUDevice{}, &DPUDeviceList{})
}
