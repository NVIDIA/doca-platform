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

package webhooks

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	hostutil "github.com/nvidia/doca-platform/internal/provisioning/hostagent/util"
	dpfutils "github.com/nvidia/doca-platform/internal/utils"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// +kubebuilder:webhook:path=/mutate-provisioning-dpu-nvidia-com-v1alpha1-dpuflavor,mutating=true,failurePolicy=fail,sideEffects=None,groups=provisioning.dpu.nvidia.com,resources=dpuflavors,verbs=create,versions=v1alpha1,name=mdpuflavor.kb.io,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-provisioning-dpu-nvidia-com-v1alpha1-dpuflavor,mutating=false,failurePolicy=fail,sideEffects=None,groups=provisioning.dpu.nvidia.com,resources=dpuflavors,verbs=create;update;delete,versions=v1alpha1,name=vdpuflavor.kb.io,admissionReviewVersions=v1

// DPUFlavor implements a webhook for the DPUFlavor object.
type DPUFlavor struct{}

var _ webhook.CustomDefaulter = &DPUFlavor{}
var _ webhook.CustomValidator = &DPUFlavor{}

// log is for logging in this package.
var (
	dpuflavorlog = logf.Log.WithName("dpuflavor-resource")
	manager      ctrl.Manager
)

// SetupWebhookWithManager will setup the manager to manage the webhooks
func (r *DPUFlavor) SetupWebhookWithManager(mgr ctrl.Manager) error {
	manager = mgr
	return ctrl.NewWebhookManagedBy(mgr).
		For(&provisioningv1.DPUFlavor{}).
		WithDefaulter(r).
		WithValidator(r).
		Complete()
}

// Default implements webhook.CustomDefaulter so a webhook will be registered for the type
func (r *DPUFlavor) Default(ctx context.Context, obj runtime.Object) error {
	dpuFlavor, ok := obj.(*provisioningv1.DPUFlavor)
	if !ok {
		return apierrors.NewBadRequest(fmt.Sprintf("invalid object type expected DPUFlavor got %s", obj.GetObjectKind().GroupVersionKind().String()))
	}

	dpuflavorlog.V(4).Info("default", "name", dpuFlavor.Name)
	return nil
}

// ValidateCreate implements webhook.Validator so a webhook will be registered for the type
func (r *DPUFlavor) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	dpuFlavor, ok := obj.(*provisioningv1.DPUFlavor)
	if !ok {
		return admission.Warnings{}, apierrors.NewBadRequest(fmt.Sprintf("invalid object type expected DPUFlavor got %s", obj.GetObjectKind().GroupVersionKind().String()))
	}

	dpuflavorlog.V(4).Info("validate create", "name", dpuFlavor.Name)

	if err := validateDPUFlavorSpec(dpuFlavor); err != nil {
		return admission.Warnings{}, err
	}

	// NVConfig syntax and enum validation is handled by CEL in the CRD schema; cross-field VF limits are checked here.
	if violations := hostVFLimitViolations(dpuFlavor); len(violations) > 0 {
		return admission.Warnings{}, apierrors.NewBadRequest(fmt.Sprintf("host VF limits are misconfigured: %s", strings.Join(vfLimitViolationMessages(violations), "; ")))
	}

	return deprecationWarnings(dpuFlavor), nil
}

// ValidateUpdate implements webhook.Validator so a webhook will be registered for the type
func (r *DPUFlavor) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	oldFlavor, ok := oldObj.(*provisioningv1.DPUFlavor)
	if !ok {
		return admission.Warnings{}, apierrors.NewBadRequest(fmt.Sprintf("invalid object type expected DPUFlavor got %s", oldObj.GetObjectKind().GroupVersionKind().String()))
	}
	dpuFlavor, ok := newObj.(*provisioningv1.DPUFlavor)
	if !ok {
		return admission.Warnings{}, apierrors.NewBadRequest(fmt.Sprintf("invalid object type expected DPUFlavor got %s", newObj.GetObjectKind().GroupVersionKind().String()))
	}
	dpuflavorlog.V(4).Info("validate update", "name", dpuFlavor.Name)

	if err := validateImmutableDPUFlavorFields(oldFlavor, dpuFlavor); err != nil {
		return admission.Warnings{}, apierrors.NewBadRequest(err.Error())
	}

	if err := validateDPUFlavorSpec(dpuFlavor); err != nil {
		return admission.Warnings{}, err
	}

	// Only violations introduced or worsened by this update are rejected. Pre-existing violations
	// that remain unchanged or are reduced are reported as warnings so unrelated or corrective edits keep working.
	var warnings admission.Warnings
	existing := make(map[string]vfLimitViolation)
	for _, v := range hostVFLimitViolations(oldFlavor) {
		existing[v.key] = v
	}
	var introduced []string
	for _, v := range hostVFLimitViolations(dpuFlavor) {
		if old, ok := existing[v.key]; ok && (v.class < old.class || (v.class == old.class && v.severity <= old.severity)) {
			warnings = append(warnings, fmt.Sprintf("existing host VF limit violation kept or reduced: %s", v.message))
			continue
		}
		introduced = append(introduced, v.message)
	}
	if len(introduced) > 0 {
		return admission.Warnings{}, apierrors.NewBadRequest(fmt.Sprintf("host VF limits are misconfigured: %s", strings.Join(introduced, "; ")))
	}

	// Annotations are mutable, hence the deprecation check.
	return append(warnings, deprecationWarnings(dpuFlavor)...), nil
}

func validateDPUFlavorSpec(flavor *provisioningv1.DPUFlavor) error {
	if err := validateResources(flavor); err != nil {
		return apierrors.NewBadRequest(fmt.Sprintf("resources are misconfigured: %s", err.Error()))
	}
	if err := validateHostNetworkInterfaceConfigs(flavor); err != nil {
		return apierrors.NewBadRequest(fmt.Sprintf("host network interface configs are misconfigured: %s", err.Error()))
	}
	if err := validateConfigFileContentRefs(flavor); err != nil {
		return apierrors.NewBadRequest(fmt.Sprintf("config files are misconfigured: %s", err.Error()))
	}
	if err := validateSRIOVFunctions(flavor); err != nil {
		return apierrors.NewBadRequest(err.Error())
	}
	if err := validateDMSBlueprint(flavor); err != nil {
		return apierrors.NewBadRequest(fmt.Sprintf("dmsBlueprint is misconfigured: %s", err.Error()))
	}
	if err := validateNicConfigParams(flavor); err != nil {
		return apierrors.NewBadRequest(fmt.Sprintf("nicConfigurations is misconfigured: %s", err.Error()))
	}
	return nil
}

func validateImmutableDPUFlavorFields(oldFlavor, newFlavor *provisioningv1.DPUFlavor) error {
	oldSpec, newSpec := oldFlavor.Spec, newFlavor.Spec
	if oldSpec.DpuMode != newSpec.DpuMode {
		return errors.New("dpuMode is immutable")
	}
	if !equality.Semantic.DeepEqual(oldSpec.BFCfgParameters, newSpec.BFCfgParameters) {
		return errors.New("bfcfgParameters is immutable")
	}
	if !equality.Semantic.DeepEqual(oldSpec.DPUResources, newSpec.DPUResources) {
		return errors.New("dpuResources is immutable")
	}
	if !equality.Semantic.DeepEqual(oldSpec.SystemReservedResources, newSpec.SystemReservedResources) {
		return errors.New("systemReservedResources is immutable")
	}
	if !equality.Semantic.DeepEqual(oldSpec.HostNetworkInterfaceConfigs, newSpec.HostNetworkInterfaceConfigs) {
		return errors.New("hostNetworkInterfaceConfigs is immutable")
	}
	if !equality.Semantic.DeepEqual(cloudInitConfigFiles(oldSpec.ConfigFiles), cloudInitConfigFiles(newSpec.ConfigFiles)) {
		return errors.New("configFiles with type cloud-init (the default) are immutable")
	}
	if !equality.Semantic.DeepEqual(oldSpec.ScalableFunctions, newSpec.ScalableFunctions) {
		return errors.New("scalableFunctions is immutable")
	}
	if !oldSpec.DMSBlueprint.IsZero() && !equality.Semantic.DeepEqual(oldSpec.DMSBlueprint, newSpec.DMSBlueprint) {
		return errors.New("dmsBlueprint is immutable once set")
	}
	return nil
}

func cloudInitConfigFiles(files []provisioningv1.ConfigFile) []provisioningv1.ConfigFile {
	out := make([]provisioningv1.ConfigFile, 0, len(files))
	for _, f := range files {
		if f.Type == nil || *f.Type == provisioningv1.ConfigFileTypeCloudInit {
			out = append(out, f)
		}
	}
	return out
}

// validateSRIOVFunctions rejects the SR-IOV misconfigurations the dpu-agent would
// otherwise only reach while reconciling, where it is too late.
func validateSRIOVFunctions(flavor *provisioningv1.DPUFlavor) error {
	// Reject poolnames overlapping device types
	if err := cutil.ValidatePoolNames(flavor); err != nil {
		return fmt.Errorf("SR-IOV pools are misconfigured: %w", err)
	}

	if err := cutil.ValidateScalableFunctions(flavor); err != nil {
		return fmt.Errorf("scalable functions are misconfigured: %w", err)
	}

	return nil
}

// deprecationWarnings are admission warnings for still-honored legacy flavor knobs.
//
//nolint:staticcheck // SA1019: TrustedSFCount remains supported for deprecation warnings.
func deprecationWarnings(flavor *provisioningv1.DPUFlavor) admission.Warnings {
	var warnings admission.Warnings
	if _, ok := flavor.Annotations[cutil.TrustedSFCount]; ok {
		warnings = append(warnings, fmt.Sprintf("annotation %q is deprecated and will be ignored in a future release in v27.x: declare a spec.scalableFunctions group with options.trusted: true and poolName: bf_sf_trusted instead", cutil.TrustedSFCount))
	}
	if len(flavor.Spec.EWNicConfigurations) > 0 {
		warnings = append(warnings, `spec.ewNicConfigurations is deprecated: use spec.nicConfigurations with selector.role="ew" instead`)
		for _, cfg := range flavor.Spec.EWNicConfigurations {
			if cfg.SpectrumXOptimized != nil {
				warnings = append(warnings, "spec.ewNicConfigurations[].spectrumXOptimized is deprecated: use top-level spec.dmsBlueprint instead")
				break
			}
		}
	}
	return warnings
}

// validateDMSBlueprint rejects blank blueprint references, blank profiles or
// platformTypes, and reserved deployment_mode parameters on spec.dmsBlueprint.
func validateDMSBlueprint(flavor *provisioningv1.DPUFlavor) error {
	bp := flavor.Spec.DMSBlueprint
	if bp.IsZero() {
		return nil
	}
	if strings.TrimSpace(bp.BlueprintRef.Name) == "" {
		return errors.New("blueprintRef.name must not be blank")
	}
	if bp.BlueprintRef.Key != "" && strings.TrimSpace(bp.BlueprintRef.Key) == "" {
		return errors.New("blueprintRef.key must not be blank")
	}
	if strings.TrimSpace(bp.Profile) == "" {
		return errors.New("profile must not be blank")
	}
	if bp.PlatformType != "" && strings.TrimSpace(bp.PlatformType) == "" {
		return errors.New("platformType must not be blank")
	}
	if _, exists := bp.Parameters["deployment_mode"]; exists {
		return errors.New("parameters must not contain deployment_mode (set automatically by dpu-agent)")
	}
	return nil
}

// validateNicConfigParams rejects blank rawNvConfig parameter names on both
// spec.nicConfigurations and deprecated spec.ewNicConfigurations.
func validateNicConfigParams(flavor *provisioningv1.DPUFlavor) error {
	for i, cfg := range flavor.Spec.NicConfigurations {
		for j, p := range cfg.RawNvConfig {
			if strings.TrimSpace(p.Name) == "" {
				return fmt.Errorf("nicConfigurations[%d].rawNvConfig[%d].name must not be blank", i, j)
			}
		}
	}
	for i, cfg := range flavor.Spec.EWNicConfigurations {
		for j, p := range cfg.RawNvConfig {
			if strings.TrimSpace(p.Name) == "" {
				return fmt.Errorf("ewNicConfigurations[%d].rawNvConfig[%d].name must not be blank", i, j)
			}
		}
	}
	return nil
}

// ValidateDelete implements webhook.Validator so a webhook will be registered for the type
func (r *DPUFlavor) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	dpuFlavor, ok := obj.(*provisioningv1.DPUFlavor)
	if !ok {
		return admission.Warnings{}, apierrors.NewBadRequest(fmt.Sprintf("invalid object type expected DPUFlavor got %s", obj.GetObjectKind().GroupVersionKind().String()))
	}

	dpuflavorlog.V(4).Info("validate delete", "name", dpuFlavor.Name)

	// Generated DPUFlavors are cleaned up by the DPU deletion flow, so skip the reference check to
	// avoid blocking that cleanup; user-authored flavors are unaffected. The label is intentionally
	// the only gate (an accidental-deletion guard, not a security boundary): also gating on the
	// ownerRef/finalizer can deadlock cleanup when a crash skips the ownership patch before deletion.
	if dpuFlavor.Labels[cutil.GeneratedByLabel] == cutil.GeneratedByDPUFlavorTemplate {
		return nil, nil
	}

	dpuSetList := &provisioningv1.DPUSetList{}
	if err := manager.GetClient().List(ctx, dpuSetList, &client.ListOptions{Namespace: dpuFlavor.Namespace}); err != nil {
		return nil, fmt.Errorf("list DPUSets failed, err: %v", err)
	}
	var ref []string
	for _, ds := range dpuSetList.Items {
		if ptr.Deref(ds.Spec.DPUTemplate.Spec.DPUFlavor, "") == dpuFlavor.Name {
			ref = append(ref, ds.Name)
		}
	}
	if len(ref) > 0 {
		return nil, fmt.Errorf("DPUFlavor is being referred to by DPUSet(s) %s, you must delete the DPUSet(s) first", ref)
	}

	dpuList := &provisioningv1.DPUList{}
	if err := manager.GetClient().List(ctx, dpuList, &client.ListOptions{Namespace: dpuFlavor.Namespace}); err != nil {
		return nil, fmt.Errorf("list DPUs failed, err: %v", err)
	}
	for _, dpu := range dpuList.Items {
		if dpu.Spec.DPUFlavor == dpuFlavor.Name {
			ref = append(ref, dpu.Name)
		}
	}
	if len(ref) > 0 {
		return nil, fmt.Errorf("DPUFlavor is being refferred to by DPU(s) %s, you must delete the DPU(s) first", ref)
	}
	return nil, nil
}

func validateHostNetworkInterfaceConfigs(flavor *provisioningv1.DPUFlavor) error {
	if len(flavor.Spec.HostNetworkInterfaceConfigs) == 0 {
		return nil
	}

	// Track duplicate port numbers
	portNumbers := make(map[int32]bool)

	for i, config := range flavor.Spec.HostNetworkInterfaceConfigs {
		portNumber := config.PortNumber

		// Check for duplicate port numbers
		if portNumbers[portNumber] {
			return fmt.Errorf("duplicate port number %d found at index %d", portNumber, i)
		}
		portNumbers[portNumber] = true

		// Validate that at least one configuration option is provided
		if config.MTU == nil && config.DHCP == nil && config.NVConfig == nil {
			return fmt.Errorf("host network interface config at index %d (port %d) has no configuration options specified", i, portNumber)
		}
	}

	return nil
}

// vfLimitViolation represents one VF limit contradiction, keyed by target and kind so updates
// can compare class and severity without rejecting reductions in an already-grandfathered violation.
type vfLimitViolation struct {
	key      string
	class    int
	severity int
	message  string
}

// vfLimitViolationMessages extracts the human-readable messages from a slice of violations.
func vfLimitViolationMessages(violations []vfLimitViolation) []string {
	msgs := make([]string, len(violations))
	for i, v := range violations {
		msgs[i] = v.message
	}
	return msgs
}

// hostVFLimitViolations returns one entry per VF limit contradiction in the flavor.
// Create rejects every violation; update rejects only violations that the update introduces or worsens.
func hostVFLimitViolations(flavor *provisioningv1.DPUFlavor) []vfLimitViolation {
	var violations []vfLimitViolation
	hasHostNVConfig := false
	for _, config := range flavor.Spec.HostNetworkInterfaceConfigs {
		if config.NVConfig != nil {
			hasHostNVConfig = true
			break
		}
	}
	if hasHostNVConfig {
		// The host agent applies one VF count to every host PF, so NUM_OF_VFS must have a single value
		// when host interface NVConfig is configured.
		distinct := distinctNUMOfVFs(flavor.Spec.NVConfig)
		if len(distinct) > 1 {
			violations = append(violations, vfLimitViolation{
				key:      "global:num-of-vfs-mismatch",
				severity: len(distinct),
				message:  fmt.Sprintf("NUM_OF_VFS must have one value across spec.nvconfig entries, found %v; the host agent applies one VF count to all host PFs", distinct),
			})
		}
		// Use the first matching NUM_OF_VFS, the same value the host agent applies, so the host
		// comparison matches what is applied even when the mismatch above is reported.
		numOfVFs, hasNumOfVFs := cutil.ExtractNVConfigIntParam(flavor.Spec.NVConfig, "NUM_OF_VFS")
		if !hasNumOfVFs {
			numOfVFs = cutil.DefaultNumOfVFs
		}
		for _, config := range flavor.Spec.HostNetworkInterfaceConfigs {
			if config.NVConfig == nil {
				continue
			}
			violations = append(violations, validateHostPortNVConfig(config.PortNumber, config.NVConfig, numOfVFs)...)
		}
	}
	violations = append(violations, dpuVirtualFunctionLimitViolations(flavor)...)
	return violations
}

// dpuVirtualFunctionLimitViolations checks that each device's summed virtualFunctions count
// does not exceed the DPU-side firmware VF limit declared in spec.nvconfig. A wildcard VF group
// expands to every port, so its demand is added to each device that has a firmware entry, each
// device that has an explicit VF group, and the wildcard fallback that covers all other ports.
func dpuVirtualFunctionLimitViolations(flavor *provisioningv1.DPUFlavor) []vfLimitViolation {
	if len(flavor.Spec.VirtualFunctions) == 0 || len(flavor.Spec.NVConfig) == 0 {
		return nil
	}

	// Sums use int64 so groups with large per-group counts cannot wrap past the firmware limit.
	wildcardCount := int64(0)
	perDeviceCount := make(map[string]int64)
	for _, vf := range flavor.Spec.VirtualFunctions {
		if vf.Count == nil || *vf.Count <= 0 {
			continue
		}
		dev := normalizeNVConfigDevice(vf.Device)
		if dev == "*" {
			wildcardCount += int64(*vf.Count)
		} else {
			perDeviceCount[dev] += int64(*vf.Count)
		}
	}

	if wildcardCount == 0 && len(perDeviceCount) == 0 {
		return nil
	}

	// Ports that a wildcard can reach: explicit VF groups, explicit firmware entries, and the
	// wildcard fallback itself, which covers any port without a more specific entry.
	devices := map[string]struct{}{"*": {}}
	hasPortNameVFSelector := false
	for dev := range perDeviceCount {
		devices[dev] = struct{}{}
		if isPortNameSelector(dev) {
			hasPortNameVFSelector = true
		}
	}
	hasPortSpecificFirmwareLimit := false
	hasAnyFirmwareLimit := false
	for i := range flavor.Spec.NVConfig {
		dev := normalizeNVConfigDevice(flavor.Spec.NVConfig[i].Device)
		if dev != "*" {
			devices[dev] = struct{}{}
		}
		if _, ok := dpuFirmwareVFLimitForDevice(flavor.Spec.NVConfig[i:i+1], dev); ok {
			hasAnyFirmwareLimit = true
			if dev != "*" {
				hasPortSpecificFirmwareLimit = true
			}
		}
	}

	// Admission cannot tell which port a PCI address maps to, so the PCI demand is summed once and
	// charged to every candidate port by pciVFWorstCaseViolations.
	pciTotal := int64(0)
	for dev, count := range perDeviceCount {
		if isPCIAddressSelector(dev) {
			pciTotal += count
		}
	}

	var violations []vfLimitViolation
	for _, dev := range slices.Sorted(maps.Keys(devices)) {
		total := perDeviceCount[dev] + wildcardCount
		if isPCIAddressSelector(dev) && perDeviceCount[dev] > 0 && (hasPortSpecificFirmwareLimit || (hasAnyFirmwareLimit && hasPortNameVFSelector)) {
			violations = append(violations, pciVFWorstCaseViolations(flavor.Spec.NVConfig, dev, wildcardCount, perDeviceCount, pciTotal)...)
			continue
		}
		limit, ok := dpuFirmwareVFLimitForDevice(flavor.Spec.NVConfig, dev)
		if !ok || total == 0 {
			continue
		}
		// A negative limit is invalid input. Reject it here so the overage subtraction cannot overflow.
		if limit < 0 {
			violations = append(violations, vfLimitViolation{
				key:      fmt.Sprintf("dpu-vf-limit-negative:%s", dev),
				severity: 1,
				message:  fmt.Sprintf("firmware VF limit on device %s is negative (%d)", dev, limit),
			})
			continue
		}
		if total > int64(limit) {
			violations = append(violations, vfLimitViolation{
				key:      fmt.Sprintf("dpu-vf:%s", dev),
				severity: int(total - int64(limit)),
				message:  fmt.Sprintf("virtualFunctions count (%d) on device %s exceeds firmware VF limit (%d)", total, dev, limit),
			})
		}
	}
	return violations
}

// portNameSelectorRe matches the port-name branch of the DPUFlavor CRD device pattern
// (e.g. "p0", "P1", "B11p0", "b11p1"), excluding "*" and PCI addresses.
var portNameSelectorRe = regexp.MustCompile(`^([bB][0-9]+)?[pP][0-9]+$`)

// isPortNameSelector reports whether a normalized device selector is a port name
// such as "p0"/"p1" (BlueField-2/3/4) or "b11p0"/"b11p1" (BlueField-4 CMX).
func isPortNameSelector(dev string) bool {
	return portNameSelectorRe.MatchString(dev)
}

// isPCIAddressSelector reports whether a normalized device selector is a PCI address (neither "*" nor a port name).
func isPCIAddressSelector(dev string) bool {
	return dev != "*" && !isPortNameSelector(dev)
}

// dpuFirmwareVFLimitForDevice returns the effective firmware VF limit from spec.nvconfig for dev.
// When PF_NUM_OF_VF_VALID is enabled on the matching entry, PF_NUM_OF_VF is authoritative; otherwise NUM_OF_VFS is used.
func dpuFirmwareVFLimitForDevice(nvconfigs []provisioningv1.NVConfig, dev string) (int, bool) {
	matched := matchNVConfigForDevice(nvconfigs, dev)
	if matched == nil {
		return 0, false
	}

	single := []provisioningv1.NVConfig{*matched}
	if pfValid, hasPFValid := extractNVConfigBoolParam(single, "PF_NUM_OF_VF_VALID"); hasPFValid && pfValid {
		pfNum, hasPFNum := cutil.ExtractNVConfigIntParam(single, "PF_NUM_OF_VF")
		if !hasPFNum {
			return 0, true
		}
		return pfNum, true
	}
	return cutil.ExtractNVConfigIntParam(single, "NUM_OF_VFS")
}

// pciUnverifiableClass ranks an unverifiable PCI-address group above any bounded overage (class 0),
// while keeping raw demand comparable within the unverifiable class so demand increases are still rejected.
const pciUnverifiableClass = 1

// pciVFWorstCaseViolations bounds a PCI-address VF group against every port it could map to. Each candidate
// port is charged the wildcard demand, its own port-name demand, and the whole PCI-address demand, so the
// result holds whichever port the address resolves to. It returns one overage when any candidate port could
// exceed its limit, and nothing when every candidate port fits. When a candidate port has no known limit, the
// worst case cannot be bounded and the group is reported as unverifiable.
func pciVFWorstCaseViolations(nvconfigs []provisioningv1.NVConfig, dev string, wildcardCount int64, perDeviceCount map[string]int64, pciTotal int64) []vfLimitViolation {
	worstOverage := int64(0)
	var worstPort string
	var worstTotal int64
	var worstLimit int
	for _, port := range pciVFCandidatePorts(nvconfigs, perDeviceCount) {
		limit, ok := dpuFirmwareVFLimitForDevice(nvconfigs, port)
		if !ok || limit < 0 {
			return []vfLimitViolation{{
				key:      fmt.Sprintf("dpu-vf-pci:%s", dev),
				class:    pciUnverifiableClass,
				severity: int(perDeviceCount[dev] + wildcardCount),
				message:  fmt.Sprintf("virtualFunctions device %s uses a PCI address that cannot be verified: the firmware VF limit of port %s is unknown at admission", dev, port),
			}}
		}
		total := wildcardCount + perDeviceCount[port] + pciTotal
		if overage := total - int64(limit); overage > worstOverage {
			worstOverage, worstPort, worstTotal, worstLimit = overage, port, total, limit
		}
	}
	if worstOverage == 0 {
		return nil
	}
	// Both outcomes share the key "dpu-vf-pci:<dev>" so an update of a flavor admitted before this check
	// existed is grandfathered by the same record, not rejected as a new violation.
	return []vfLimitViolation{{
		key:      fmt.Sprintf("dpu-vf-pci:%s", dev),
		severity: int(worstOverage),
		message:  fmt.Sprintf("virtualFunctions device %s may map to port %s, which would then carry %d VFs against its firmware VF limit (%d)", dev, worstPort, worstTotal, worstLimit),
	}}
}

// pciVFCandidatePorts returns the sorted DPU ports a PCI-address VF group could map to: p0 and p1, plus every
// port-name selector named in spec.nvconfig or in a VF group.
func pciVFCandidatePorts(nvconfigs []provisioningv1.NVConfig, perDeviceCount map[string]int64) []string {
	// CMX names its ports B<n>p<m>, which admission cannot map to PCI addresses, so they are not candidates here.
	// Bare p0 and p1 stay as conservative candidates, so a CMX PCI group is unverifiable unless p0 and p1 have a firmware limit.
	ports := map[string]struct{}{"p0": {}, "p1": {}}
	for i := range nvconfigs {
		if dev := normalizeNVConfigDevice(nvconfigs[i].Device); isPortNameSelector(dev) {
			ports[dev] = struct{}{}
		}
	}
	for dev := range perDeviceCount {
		if isPortNameSelector(dev) {
			ports[dev] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(ports))
}

// matchNVConfigForDevice returns the NVConfig entry that applies to dev: an exact device match if one exists, otherwise the wildcard entry, or nil when neither exists.
func matchNVConfigForDevice(nvconfigs []provisioningv1.NVConfig, dev string) *provisioningv1.NVConfig {
	var wildcard *provisioningv1.NVConfig
	for i := range nvconfigs {
		entryDev := normalizeNVConfigDevice(nvconfigs[i].Device)
		if entryDev == dev {
			return &nvconfigs[i]
		}
		if entryDev == "*" && wildcard == nil {
			wildcard = &nvconfigs[i]
		}
	}
	return wildcard
}

// distinctNUMOfVFs returns the sorted, distinct NUM_OF_VFS values declared across nvconfigs.
func distinctNUMOfVFs(nvconfigs []provisioningv1.NVConfig) []int {
	seen := make(map[int]struct{})
	for i := range nvconfigs {
		if n, ok := cutil.ExtractNVConfigIntParam([]provisioningv1.NVConfig{nvconfigs[i]}, "NUM_OF_VFS"); ok {
			seen[n] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// normalizeNVConfigDevice normalizes a device selector to lower-case, defaulting nil/empty to "*".
func normalizeNVConfigDevice(dev *string) string {
	if dev == nil || strings.TrimSpace(*dev) == "" {
		return "*"
	}
	return strings.ToLower(strings.TrimSpace(*dev))
}

// validateHostPortNVConfig validates VF limit consistency for a host port's NVConfig.
func validateHostPortNVConfig(portNumber int32, nvcfg *provisioningv1.NVConfig, numOfVFs int) []vfLimitViolation {
	pfValid, hasPFValid := extractNVConfigBoolParam([]provisioningv1.NVConfig{*nvcfg}, "PF_NUM_OF_VF_VALID")
	pfNumOfVF, hasPFNumOfVF := cutil.ExtractNVConfigIntParam([]provisioningv1.NVConfig{*nvcfg}, "PF_NUM_OF_VF")

	var violations []vfLimitViolation
	pfValidEnabled := hasPFValid && pfValid
	if pfValidEnabled && (!hasPFNumOfVF || pfNumOfVF <= 0) {
		violations = append(violations, vfLimitViolation{
			key:      fmt.Sprintf("host-port:%d:pf-valid", portNumber),
			severity: 0,
			message:  fmt.Sprintf("host port %d enables PF_NUM_OF_VF_VALID without a positive PF_NUM_OF_VF", portNumber),
		})
	}
	// Firmware ignores PF_NUM_OF_VF until PF_NUM_OF_VF_VALID=1 is active, so a count without the flag
	// leaves the host PF without a VF limit and sriov_numvfs missing on the host. A zero count is
	// flagged too when PF_NUM_OF_VF_VALID is not set explicitly, since the flag then comes from the
	// previous config. An explicit PF_NUM_OF_VF_VALID=0 with PF_NUM_OF_VF=0 is still allowed.
	if hasPFNumOfVF && !pfValidEnabled && (pfNumOfVF > 0 || !hasPFValid) {
		violations = append(violations, vfLimitViolation{
			key:      fmt.Sprintf("host-port:%d:pf-valid-unset", portNumber),
			severity: 0,
			message:  fmt.Sprintf("host port %d sets PF_NUM_OF_VF without PF_NUM_OF_VF_VALID=1, so the host PF VF limit stays disabled", portNumber),
		})
	}
	// A negative PF_NUM_OF_VF is invalid input. Reject it here so the NUM_OF_VFS comparison below cannot overflow.
	if hasPFNumOfVF && pfNumOfVF < 0 {
		violations = append(violations, vfLimitViolation{
			key:      fmt.Sprintf("host-port:%d:pf-num-of-vf-negative", portNumber),
			severity: 1,
			message:  fmt.Sprintf("host port %d PF_NUM_OF_VF is negative (%d)", portNumber, pfNumOfVF),
		})
	}
	// Compare NUM_OF_VFS against PF_NUM_OF_VF only while a host VF limit is in effect: PF_NUM_OF_VF_VALID=1, or a
	// positive PF_NUM_OF_VF (which is already reported as pf-valid-unset). When PF_NUM_OF_VF_VALID=0 and
	// PF_NUM_OF_VF=0, the host PF uses NUM_OF_VFS and has no PF_NUM_OF_VF limit to exceed, so no violation is reported.
	if hasPFNumOfVF && pfNumOfVF >= 0 && (pfValidEnabled || pfNumOfVF > 0) && numOfVFs > pfNumOfVF {
		violations = append(violations, vfLimitViolation{
			key:      fmt.Sprintf("host-port:%d:num-of-vfs", portNumber),
			severity: numOfVFs - pfNumOfVF,
			message:  fmt.Sprintf("NUM_OF_VFS (%d) exceeds host port %d PF_NUM_OF_VF (%d)", numOfVFs, portNumber, pfNumOfVF),
		})
	}
	// NUM_OF_VFS is device-wide; setting a different value in hostNetworkInterfaceConfigs[].nvconfig causes the
	// DPU agent and host agent to overwrite each other's Next Boot value and can exceed sriov_totalvfs.
	if hostNumOfVFs, hasHostNumOfVFs := cutil.ExtractNVConfigIntParam([]provisioningv1.NVConfig{*nvcfg}, "NUM_OF_VFS"); hasHostNumOfVFs && hostNumOfVFs != numOfVFs {
		diff := numOfVFs - hostNumOfVFs
		if diff < 0 {
			diff = -diff
		}
		violations = append(violations, vfLimitViolation{
			key:      fmt.Sprintf("host-port:%d:host-num-of-vfs", portNumber),
			severity: diff,
			message:  fmt.Sprintf("host port %d NUM_OF_VFS (%d) must match spec.nvconfig NUM_OF_VFS (%d)", portNumber, hostNumOfVFs, numOfVFs),
		})
	}
	return violations
}

// extractNVConfigBoolParam returns the boolean value of the first matching KEY=VALUE parameter across nvconfigs.
func extractNVConfigBoolParam(nvconfigs []provisioningv1.NVConfig, key string) (bool, bool) {
	for _, nc := range nvconfigs {
		for _, param := range nc.Parameters {
			name, val, ok := strings.Cut(param, "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(name), key) {
				continue
			}
			v := strings.TrimSpace(val)
			if strings.EqualFold(v, "true") {
				return true, true
			}
			if strings.EqualFold(v, "false") {
				return false, true
			}
			if n, err := hostutil.ParseNVConfigInt(v); err == nil {
				if n == 1 {
					return true, true
				}
				if n == 0 {
					return false, true
				}
			}
		}
	}
	return false, false
}

// validateResources validates the resource related fields
func validateResources(flavor *provisioningv1.DPUFlavor) error {
	if flavor.Spec.SystemReservedResources != nil && flavor.Spec.DPUResources == nil {
		return errors.New("spec.systemReservedResources must not be specified if spec.dpuResources are not specified")
	}

	_, err := dpfutils.GetAllocatableResources(flavor.Spec.DPUResources, flavor.Spec.SystemReservedResources)
	if err != nil {
		e := &dpfutils.ResourcesExceedError{}
		if errors.As(err, &e) {
			return fmt.Errorf("reserved resource specified in spec.systemReservedResources exceed the ones defined in spec.dpuResources: Additional resources needed in spec.dpuResources: %v", e.AdditionalResourcesRequired)
		}
		return err
	}
	return nil
}

func validateConfigFileContentRefs(flavor *provisioningv1.DPUFlavor) error {
	for i, file := range flavor.Spec.ConfigFiles {
		if file.Type != nil && *file.Type == provisioningv1.ConfigFileTypeAgentApplied && file.Operation == provisioningv1.FileAppend {
			return fmt.Errorf("configFiles[%d] uses unsupported combination: type=agent-applied with operation=append", i)
		}

		if file.ContentFrom == nil || file.ContentFrom.ConfigMapKeyRef == nil {
			continue
		}
		ref := file.ContentFrom.ConfigMapKeyRef
		if ref.Name == "" {
			return fmt.Errorf("configFiles[%d].contentFrom.configMapKeyRef.name must be non-empty", i)
		}
		if ref.Key == "" {
			return fmt.Errorf("configFiles[%d].contentFrom.configMapKeyRef.key must be non-empty", i)
		}
	}
	return nil
}
