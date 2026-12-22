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

package opts

import (
	"fmt"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	provisioningconstants "github.com/nvidia/doca-platform/internal/provisioning/constants"
)

const (
	DPUAgentDir                = "/var/lib/dpf/dpuagent"
	DefaultCertDir             = DPUAgentDir + "/pki"
	DefaultKubeconfig          = DPUAgentDir + "/kubeconfig"
	DefaultNodeLabelScriptsDir = DPUAgentDir + "/node-label-scripts"
	// StateDir is where the agent keeps its own state across restarts, one subdirectory per DPU UID.
	StateDir              = DPUAgentDir + "/state"
	DefaultNICDeviceCount = provisioningconstants.DefaultNICDeviceCount
)

type Options struct {
	ZeroTrustMode              bool
	SpiffeMode                 bool
	ControlPlaneMTU            int32
	Kubeconfig                 string
	BootstrapKubeconfig        string
	TokenFilePath              string
	CertDir                    string
	DPUName                    string
	DPUNamespace               string
	DPUUID                     string
	DPUType                    string
	DPUFlavor                  string
	KubeadmSecretName          string
	KubeadmSecretNamespace     string
	BFBRegistryURL             string
	CATrustBundleConfigMapName string
	NodeLabelScriptsDir        string
	AstraEnabled               bool
	NICDeviceCount             int
	SkipSysctl                 bool
	SkipNetworkConfig          bool
	SkipDNSConfig              bool
	SkipContainerdConfigration bool
	SkipSFConfig               bool
	SkipVFConfig               bool
	SkipVFMac                  bool
	SkipOVSRawScript           bool
	SkipKernelCmdLine          bool
	SkipRemoveBuiltinKubelet   bool
	SkipConfigureKubelet       bool
	SkipCleanPluginRegistry    bool
	SkipStartKubelet           bool
	SkipRebootMethodDiscovery  bool
	SkipNodeLabeling           bool
	SkipAstra                  bool
	SkipDPUMode                bool
	SkipNVConfig               bool
	SkipReboot                 bool
	// IPFamilyPolicy is the IP family of oob_net0 that cloud-init passes: IPv6 or DualStack.
	// Empty means IPv4, for which cloud-init passes nothing.
	IPFamilyPolicy string
}

// GetIPFamilyPolicy returns the IP family policy, IPv4 when it is empty.
func (o Options) GetIPFamilyPolicy() provisioningv1.IPFamilyPolicy {
	if o.IPFamilyPolicy == "" {
		return provisioningv1.IPFamilyPolicyIPv4
	}
	return provisioningv1.IPFamilyPolicy(o.IPFamilyPolicy)
}

// UsesIPv6 tells whether oob_net0 has IPv6, which it has with IPv6 and DualStack.
func (o Options) UsesIPv6() bool {
	return o.GetIPFamilyPolicy().UsesIPv6()
}

func (o Options) Validate() error {
	if o.SpiffeMode {
		if o.BootstrapKubeconfig != "" {
			return fmt.Errorf("bootstrap-kubeconfig cannot be used with SPIFFE mode")
		}
		if o.Kubeconfig == "" {
			return fmt.Errorf("kubeconfig is required in SPIFFE mode")
		}
		if o.TokenFilePath == "" {
			return fmt.Errorf("token-file-path is required in SPIFFE mode")
		}
	} else if o.Kubeconfig == "" && o.BootstrapKubeconfig == "" {
		return fmt.Errorf("kubeconfig or bootstrap-kubeconfig is required")
	}
	if o.BootstrapKubeconfig != "" && o.CertDir == "" {
		return fmt.Errorf("cert-dir is required when bootstrap-kubeconfig is set")
	}
	if o.ControlPlaneMTU < 0 {
		return fmt.Errorf("control plane MTU must be greater than 0: %d", o.ControlPlaneMTU)
	}
	if o.DPUName == "" {
		return fmt.Errorf("dpu name is required")
	}
	if o.DPUUID == "" {
		return fmt.Errorf("dpu uid is required")
	}
	if !o.SkipConfigureKubelet && o.KubeadmSecretName == "" {
		return fmt.Errorf("kubeadm secret name is required")
	}
	if o.NICDeviceCount < provisioningconstants.MinNICDeviceCount || o.NICDeviceCount > provisioningconstants.MaxNICDeviceCount {
		return fmt.Errorf("nic device count must be in range [%d, %d]: %d",
			provisioningconstants.MinNICDeviceCount, provisioningconstants.MaxNICDeviceCount, o.NICDeviceCount)
	}
	switch o.GetIPFamilyPolicy() {
	case provisioningv1.IPFamilyPolicyIPv4:
	case provisioningv1.IPFamilyPolicyIPv6, provisioningv1.IPFamilyPolicyDualStack:
		if !o.ZeroTrustMode {
			return fmt.Errorf("ip-family-policy %s requires zero-trust mode", o.IPFamilyPolicy)
		}
		// Set Kubelet Node IP sets kubelet's --node-ip and reports oob_net0. Without it, kubelet
		// picks its own address and the DPU's OOBNetworkReady never leaves AgentNotReporting.
		if o.SkipConfigureKubelet {
			return fmt.Errorf("ip-family-policy %s requires the agent to configure kubelet, which sets its --node-ip", o.IPFamilyPolicy)
		}
	default:
		return fmt.Errorf("ip-family-policy must be IPv4, IPv6 or DualStack: %q", o.IPFamilyPolicy)
	}
	return nil
}
