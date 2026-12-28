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

package util

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/internal/provisioning/utils/netaddr"

	corev1 "k8s.io/api/core/v1"
)

// ErrNoRegistryAddressForFamily means that DPF has no BFB registry address in the IP family of a
// client: neither the load balancer address nor the API server VIP of that family is set.
var ErrNoRegistryAddressForFamily = errors.New("no BFB registry address")

// BFBRegistryURL returns the URL of the BFB registry for the clients of an IP family: that
// family's load balancer address when it is set, otherwise that family's API server VIP with the
// registry's NodePort. A client never gets the URL of the other family.
//
// The IPv4 addresses come from the controller options, as before: registry.loadBalancerAddress
// and kubernetesAPIServerVIP. The IPv6 ones come from DPFOperatorConfig:
// registry.loadBalancerAddressv6 and overrides.kubernetesAPIServerVIPv6.
func (c *ControllerContext) BFBRegistryURL(ctx context.Context, family corev1.IPFamily) (string, error) {
	loadBalancer, base := c.Options.BFBRegistryLoadBalancer, c.Options.BFBRegistry
	fields := "registry.loadBalancerAddress or overrides.kubernetesAPIServerVIP"
	if family == corev1.IPv6Protocol {
		var err error
		if loadBalancer, base, err = c.ipv6BFBRegistryAddresses(); err != nil {
			return "", err
		}
		fields = "registry.loadBalancerAddressv6 or overrides.kubernetesAPIServerVIPv6"
	}
	if loadBalancer != "" {
		return loadBalancer, nil
	}
	if base == "" {
		return "", fmt.Errorf("%w for %s clients: set %s in DPFOperatorConfig", ErrNoRegistryAddressForFamily, family, fields)
	}
	return cutil.GetBFBRegistryAddressWithPort(ctx, c.Client, os.Getenv("POD_NAMESPACE"), base)
}

// BMCIPFamily returns the IP family DPF reaches a BMC in, the family of its address
// (status.bmcIp). The BMC downloads the BFB from the registry URL of that family. A device without
// an IP address in status is IPv4, as before.
func BMCIPFamily(dpuDevice *provisioningv1.DPUDevice) corev1.IPFamily {
	if dpuDevice != nil && dpuDevice.Status.BMCIP != nil {
		if family, err := netaddr.FamilyOf(*dpuDevice.Status.BMCIP); err == nil {
			return family
		}
	}
	return corev1.IPv4Protocol
}

// ipv6BFBRegistryAddresses returns registry.loadBalancerAddressv6, and the registry base URL
// from overrides.kubernetesAPIServerVIPv6 with the host in brackets. Each is empty when unset.
func (c *ControllerContext) ipv6BFBRegistryAddresses() (loadBalancer, base string, err error) {
	config := c.DPFOperatorConfig
	if config == nil {
		return "", "", nil
	}
	if provisioning := config.Spec.ProvisioningController; provisioning != nil && provisioning.Registry != nil &&
		provisioning.Registry.LoadBalancerAddressv6 != nil {
		loadBalancer = *provisioning.Registry.LoadBalancerAddressv6
	}
	if overrides := config.Spec.Overrides; overrides != nil && overrides.KubernetesAPIServerVIPv6 != nil &&
		*overrides.KubernetesAPIServerVIPv6 != "" {
		vip := *overrides.KubernetesAPIServerVIPv6
		host, err := netaddr.URLHost(strings.ToLower(vip))
		if err != nil {
			return "", "", fmt.Errorf("KubernetesAPIServerVIPv6 %q: %w", vip, err)
		}
		base = "https://" + host
	}
	return loadBalancer, base, nil
}
