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
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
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

	// NVConfig validation is fully handled by CEL in the CRD schema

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

	// Annotations are mutable, hence the deprecation check.
	return deprecationWarnings(dpuFlavor), nil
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
