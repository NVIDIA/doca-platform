/*
Copyright 2026 NVIDIA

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
	"net/netip"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/utils/netaddr"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// +kubebuilder:webhook:path=/validate-provisioning-dpu-nvidia-com-v1alpha1-dpudiscovery,mutating=false,failurePolicy=fail,sideEffects=None,groups=provisioning.dpu.nvidia.com,resources=dpudiscoveries,verbs=create;update,versions=v1alpha1,name=vdpudiscovery.kb.io,admissionReviewVersions=v1

// DPUDiscoveryValidator validates DPUDiscovery objects: startIP <= endIP, and for an IPv6 range its
// size and the ipFamilyPolicy.
type DPUDiscoveryValidator struct {
	// Reader reads DPFOperatorConfig for its ipFamilyPolicy, only for an IPv6 range. With no
	// Reader, the policy is IPv4.
	Reader client.Reader
}

var _ webhook.CustomValidator = &DPUDiscoveryValidator{}

var dpudiscoverylog = logf.Log.WithName("dpudiscovery-resource")

// SetupWebhookWithManager registers the webhook with the manager.
func (v *DPUDiscoveryValidator) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr).
		For(&provisioningv1.DPUDiscovery{}).
		WithValidator(v).
		Complete()
}

// ValidateCreate validates the DPUDiscovery object on creation.
func (v *DPUDiscoveryValidator) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	dpuDiscovery, ok := obj.(*provisioningv1.DPUDiscovery)
	if !ok {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("expected a DPUDiscovery but got a %T", obj))
	}
	dpudiscoverylog.V(4).Info("validate create", "name", dpuDiscovery.Name)
	return nil, v.validateIPRange(ctx, dpuDiscovery.Spec.IPRangeSpec.IPRange, true)
}

// ValidateUpdate validates the DPUDiscovery object on update. The checks of an IPv6 range run only
// when the range changes, so a range that was valid when it was set keeps working.
func (v *DPUDiscoveryValidator) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	dpuDiscovery, ok := newObj.(*provisioningv1.DPUDiscovery)
	if !ok {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("expected a DPUDiscovery but got a %T", newObj))
	}
	oldDPUDiscovery, ok := oldObj.(*provisioningv1.DPUDiscovery)
	if !ok {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("expected a DPUDiscovery but got a %T", oldObj))
	}
	dpudiscoverylog.V(4).Info("validate update", "name", dpuDiscovery.Name)
	newRange, oldRange := dpuDiscovery.Spec.IPRangeSpec.IPRange, oldDPUDiscovery.Spec.IPRangeSpec.IPRange
	rangeChanged := newRange.StartIP != oldRange.StartIP || newRange.EndIP != oldRange.EndIP
	return nil, v.validateIPRange(ctx, newRange, rangeChanged)
}

// ValidateDelete validates the DPUDiscovery object on deletion (no-op).
func (v *DPUDiscoveryValidator) ValidateDelete(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

// validateIPRange checks that both ends are IP addresses of one family and that startIP isn't after
// endIP. With checkIPv6, it also checks an IPv6 range: it holds at most
// MaxIPv6DiscoveryRangeAddresses addresses, and the ipFamilyPolicy allows IPv6 BMCs.
func (v *DPUDiscoveryValidator) validateIPRange(ctx context.Context, ipRange provisioningv1.IPRange, checkIPv6 bool) error {
	start, err := netip.ParseAddr(ipRange.StartIP)
	if err != nil {
		return fmt.Errorf("startIP and endIP must be valid IP addresses")
	}
	end, err := netip.ParseAddr(ipRange.EndIP)
	if err != nil {
		return fmt.Errorf("startIP and endIP must be valid IP addresses")
	}
	start, end = start.Unmap(), end.Unmap()
	if start.Is4() != end.Is4() {
		return errors.New("startIP and endIP must be in the same IP family")
	}
	if start.Compare(end) > 0 {
		return fmt.Errorf("startIP must be less than or equal to endIP (got startIP %s, endIP %s)", ipRange.StartIP, ipRange.EndIP)
	}
	if !checkIPv6 || start.Is4() {
		return nil
	}
	if size, ok := netaddr.RangeSize(start, end); !ok || size > provisioningv1.MaxIPv6DiscoveryRangeAddresses {
		return fmt.Errorf("an IPv6 range can hold at most %d addresses, for example a /112; a larger range such as a /64 can't be scanned",
			provisioningv1.MaxIPv6DiscoveryRangeAddresses)
	}
	config, err := dpfOperatorConfigForBMCs(ctx, v.Reader)
	if err != nil {
		return apierrors.NewInternalError(err)
	}
	if !ipv6BMCsAllowed(config) {
		return fmt.Errorf("an IPv6 discovery range %s", ipv6BMCPolicyHint)
	}
	return nil
}
