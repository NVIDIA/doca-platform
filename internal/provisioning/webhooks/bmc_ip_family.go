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

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	dpfutils "github.com/nvidia/doca-platform/internal/utils"

	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A BMC address can be IPv4 under every ipFamilyPolicy, and IPv6 only under IPv6 or DualStack:
// with IPv4 the BFB registry has no IPv6 address, so an IPv6 BMC couldn't download the BFB. The
// DPUDiscovery and DPUDevice webhooks check this. Admitting an IPv4 address never depends on
// reading DPFOperatorConfig: DPUDiscovery reads it only for an IPv6 range, and DPUDevice reads it
// for an IPv4 bmcIp only to warn, and admits the address when the read fails.

// ipv6BMCPolicyHint is the end of the message for an IPv6 BMC address the policy doesn't allow.
const ipv6BMCPolicyHint = "needs ipFamilyPolicy IPv6 or DualStack in DPFOperatorConfig"

// dpfOperatorConfigForBMCs returns the DPFOperatorConfig, or nil when there is none or no reader;
// then the policy is IPv4.
func dpfOperatorConfigForBMCs(ctx context.Context, reader client.Reader) (*operatorv1.DPFOperatorConfig, error) {
	if reader == nil {
		return nil, nil
	}
	config, err := dpfutils.GetDPFOperatorConfig(ctx, reader)
	if errors.Is(err, dpfutils.ErrDPFOperatorConfigNotFound) {
		return nil, nil
	}
	return config, err
}

// ipv6BMCsAllowed reports whether the ipFamilyPolicy of config allows IPv6 BMC addresses. IPv6 and
// DualStack do. IPv4 doesn't, and neither does a missing DPFOperatorConfig.
func ipv6BMCsAllowed(config *operatorv1.DPFOperatorConfig) bool {
	if config == nil {
		return false
	}
	switch config.Spec.Networking.GetIPFamilyPolicy() {
	case operatorv1.IPFamilyPolicyIPv6, operatorv1.IPFamilyPolicyDualStack:
		return true
	}
	return false
}

// ipv4BMCRegistryAddressSet reports whether config gives IPv4 BMCs an address to download the BFB
// from: registry.loadBalancerAddress, or overrides.kubernetesAPIServerVIP with the registry NodePort.
func ipv4BMCRegistryAddressSet(config *operatorv1.DPFOperatorConfig) bool {
	if provisioning := config.Spec.ProvisioningController; provisioning != nil && provisioning.Registry != nil &&
		ptr.Deref(provisioning.Registry.LoadBalancerAddress, "") != "" {
		return true
	}
	return config.Spec.Overrides != nil && ptr.Deref(config.Spec.Overrides.KubernetesAPIServerVIP, "") != ""
}
