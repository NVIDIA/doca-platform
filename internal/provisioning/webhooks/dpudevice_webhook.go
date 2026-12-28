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

package webhooks

import (
	"context"
	"fmt"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/internal/provisioning/utils/netaddr"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// +kubebuilder:webhook:path=/validate-provisioning-dpu-nvidia-com-v1alpha1-dpudevice,mutating=false,failurePolicy=fail,sideEffects=None,groups=provisioning.dpu.nvidia.com,resources=dpudevices,verbs=create;update,versions=v1alpha1,name=vdpudevice.kb.io,admissionReviewVersions=v1

// DPUDevice implements a webhook for the DPUDevice object.
type DPUDevice struct {
	Client client.Client
	// Reader reads DPFOperatorConfig for its ipFamilyPolicy when bmcIp is set or changes. With no
	// Reader, the policy is IPv4.
	Reader client.Reader
}

var _ webhook.CustomValidator = &DPUDevice{}

// log is for logging in this package.
var dpudevicelog = logf.Log.WithName("dpudevice-resource")

// SetupWebhookWithManager will setup the manager to manage the webhooks
func (r *DPUDevice) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr).
		For(&provisioningv1.DPUDevice{}).
		WithValidator(r).
		Complete()
}

// ValidateCreate implements webhook.Validator so a webhook will be registered for the type
func (r *DPUDevice) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	dpuDevice, ok := obj.(*provisioningv1.DPUDevice)
	if !ok {
		return admission.Warnings{}, apierrors.NewBadRequest(fmt.Sprintf("invalid object type expected DPUDevice got %s", obj.GetObjectKind().GroupVersionKind().String()))
	}

	dpudevicelog.V(4).Info("validate create", "name", dpuDevice.Name)

	errs := field.ErrorList{}
	specPath := field.NewPath("spec")

	// Validate serial number uniqueness
	if err := r.validateSerialNumberUniqueness(ctx, dpuDevice); err != nil {
		errs = append(errs, field.Duplicate(specPath.Child("serialNumber"), dpuDevice.Spec.SerialNumber))
	}

	warnings, bmcIPErr := r.validateBMCIPFamily(ctx, nil, dpuDevice.Spec.BMCIP)
	if bmcIPErr != nil {
		errs = append(errs, bmcIPErr)
	}

	if len(errs) != 0 {
		return warnings, apierrors.NewInvalid(schema.GroupKind{Group: "provisioning.dpu.nvidia.com", Kind: "DPUDevice"},
			dpuDevice.Name,
			errs)
	}

	return warnings, nil
}

// ValidateUpdate implements webhook.Validator so a webhook will be registered for the type
func (r *DPUDevice) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	dpuDevice, ok := newObj.(*provisioningv1.DPUDevice)
	if !ok {
		return admission.Warnings{}, apierrors.NewBadRequest(fmt.Sprintf("invalid object type expected DPUDevice got %s", newObj.GetObjectKind().GroupVersionKind().String()))
	}

	dpudevicelog.V(4).Info("validate update", "name", dpuDevice.Name)

	errs := field.ErrorList{}
	specPath := field.NewPath("spec")

	// Validate serial number uniqueness only if it has changed
	oldDpuDevice, ok := oldObj.(*provisioningv1.DPUDevice)
	if !ok {
		return admission.Warnings{}, apierrors.NewBadRequest(fmt.Sprintf("invalid old object type expected DPUDevice got %s", oldObj.GetObjectKind().GroupVersionKind().String()))
	}

	// Only check uniqueness if the serial number has changed
	if oldDpuDevice.Spec.SerialNumber != dpuDevice.Spec.SerialNumber {
		if err := r.validateSerialNumberUniqueness(ctx, dpuDevice); err != nil {
			errs = append(errs, field.Duplicate(specPath.Child("serialNumber"), dpuDevice.Spec.SerialNumber))
		}
	}

	// Check the BMC address only when it changes, so an existing device keeps working.
	var warnings admission.Warnings
	if ptr.Deref(oldDpuDevice.Spec.BMCIP, "") != ptr.Deref(dpuDevice.Spec.BMCIP, "") {
		var bmcIPErr *field.Error
		warnings, bmcIPErr = r.validateBMCIPFamily(ctx, oldDpuDevice.Spec.BMCIP, dpuDevice.Spec.BMCIP)
		if bmcIPErr != nil {
			errs = append(errs, bmcIPErr)
		}
	}

	if len(errs) != 0 {
		return warnings, apierrors.NewInvalid(schema.GroupKind{Group: "provisioning.dpu.nvidia.com", Kind: "DPUDevice"},
			dpuDevice.Name,
			errs)
	}

	return warnings, nil
}

// ValidateDelete implements webhook.Validator so a webhook will be registered for the type
func (r *DPUDevice) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	// No validation needed for delete operations
	return nil, nil
}

// validateBMCIPFamily checks the IP family of a new or changed bmcIp. An IPv6 address needs
// ipFamilyPolicy IPv6 or DualStack. A change keeps the family of the old address, because changing
// a BMC's family isn't supported. An IPv4 address is allowed under every policy; under IPv6 or
// DualStack it gets a warning when DPFOperatorConfig gives IPv4 BMCs no registry address. Text that
// isn't an IP address is left to the API's own validation.
func (r *DPUDevice) validateBMCIPFamily(ctx context.Context, oldBMCIP, bmcIP *string) (admission.Warnings, *field.Error) {
	path := field.NewPath("spec", "bmcIp")
	family, err := netaddr.FamilyOf(ptr.Deref(bmcIP, ""))
	if err != nil {
		return nil, nil
	}
	if oldFamily, err := netaddr.FamilyOf(ptr.Deref(oldBMCIP, "")); err == nil && oldFamily != family {
		return nil, field.Forbidden(path, fmt.Sprintf("bmcIp can change only within its IP family (%s); changing a BMC's family isn't supported in this release", oldFamily))
	}

	config, err := dpfOperatorConfigForBMCs(ctx, r.Reader)
	if family == corev1.IPv4Protocol {
		// An IPv4 address is admitted under every policy, even when DPFOperatorConfig can't be read.
		if err == nil && ipv6BMCsAllowed(config) && !ipv4BMCRegistryAddressSet(config) {
			return admission.Warnings{"an IPv4 BMC downloads the BFB over IPv4: set overrides.kubernetesAPIServerVIP or provisioningController.registry.loadBalancerAddress in DPFOperatorConfig"}, nil
		}
		return nil, nil
	}
	if err != nil {
		return nil, field.InternalError(path, err)
	}
	if !ipv6BMCsAllowed(config) {
		return nil, field.Forbidden(path, "an IPv6 bmcIp "+ipv6BMCPolicyHint)
	}
	return nil, nil
}

// validateSerialNumberUniqueness checks if the serial number is unique across all DPUDevice resources
func (r *DPUDevice) validateSerialNumberUniqueness(ctx context.Context, dpuDevice *provisioningv1.DPUDevice) error {
	// Without a serial number there is nothing to compare; the controller checks the one it discovers.
	if dpuDevice.Spec.SerialNumber == "" {
		return nil
	}
	// List all DPUDevice resources
	var dpuDeviceList provisioningv1.DPUDeviceList
	if err := r.Client.List(ctx, &dpuDeviceList); err != nil {
		dpudevicelog.Error(err, "failed to list DPUDevice resources")
		return fmt.Errorf("failed to validate serial number uniqueness: %w", err)
	}

	if existing := cutil.FindDPUDeviceBySerialNumber(dpuDeviceList.Items, dpuDevice.Spec.SerialNumber, client.ObjectKeyFromObject(dpuDevice)); existing != nil {
		return fmt.Errorf("serial number %s is already in use by DPUDevice %s/%s",
			dpuDevice.Spec.SerialNumber, existing.Namespace, existing.Name)
	}

	return nil
}
