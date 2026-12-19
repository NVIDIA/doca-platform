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

// Package cmx holds the BlueField4CMX-specific parts of the DPU agent. CMX defines its own
// operation pipeline using the shared operation implementations, omitting steps that do not apply
// to a hostless node with ConnectX-9 NICs. Nothing here runs for BlueField2, BlueField3, or BlueField4.
package cmx

import (
	"context"

	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/checkbridge"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/containerd"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/devicepluginregistry"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/dns"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/getdpu"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/grub"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/hostosinit"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/kernelmodule"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/kubelet"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/laststartuptime"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/netplan"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/nodelabels"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/nvconfig"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/ovsscript"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/packages"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/reboot"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/runtimeworkers"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/sriovconfig"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/staticfiles"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/sysctl"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/systemd"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/underlaymtu"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/vfmac"
)

// Operations returns the ordered operation pipeline for BlueField4CMX.
//
// Unlike the BlueField2/3/4 pipeline, CMX omits NIC provisioning and Ensure DPU Mode:
//   - NIC provisioning manages Astra-enabled BlueField-4 NICs; on CMX, ConnectX-9 N/S uplinks are
//     configured by the shared NVConfig operation instead. CMX N/S ConnectX-9 NICs report PCI
//     device ID 0xa2df (BlueField4DeviceID), not 0x1025 (E/W ConnectX-9), so the shared
//     NSPorts() / NSPortFilter discovery already includes every CMX N/S function without
//     modifying nsNICDeviceIDs.
//   - Ensure DPU Mode runs mlxprivhost and is omitted because the CMX design does not define a
//     host-privilege setting. Whether Redfish configureHostPrivilege (Restricted) requires
//     mlxprivhost before nvconfig writes on CMX hardware is tracked separately from this code.
func Operations(startNIC, startSPIRE func(context.Context)) []operations.Operation {
	return []operations.Operation{
		&kernelmodule.LoadModule{},
		&netplan.ConfigureNetwork{},
		&netplan.CheckNetwork{},
		&laststartuptime.ReportLastStartupTime{},
		&getdpu.GetLatestDPU{},
		&dns.ConfigureDNS{},
		&staticfiles.VerifyStaticFiles{},
		&packages.InstallPackages{},
		&systemd.ManageServices{},
		&kubelet.RemoveBuiltinKubelet{},
		&sysctl.SetParams{},
		&sysctl.CheckParams{},
		&grub.ConfigureKernelCmdLine{},
		&containerd.ConfigureContainerd{},
		&nvconfig.ConfigureNVConfig{},
		&reboot.HandleReboot{},
		&grub.CheckKernelCmdLine{},
		&sriovconfig.ReconcileSF{}, // ReconcileSF should run before ReconcileVF (to enable hostless switchdev).
		&sriovconfig.ReconcileVF{},
		&vfmac.SetVFMac{},
		&ovsscript.RunOVSScript{},
		&underlaymtu.SetNetplanUnderlayMTU{},
		&checkbridge.CheckBridge{},
		&kubelet.ConfigureKubelet{},
		&devicepluginregistry.CleanPluginRegistry{},
		&kubelet.StartKubelet{},
		&nodelabels.ReportNodeLabels{},
		&runtimeworkers.StartRuntimeWorkers{
			// StartNIC is a no-op on CMX (no NICProvisioning op);
			StartNIC:   startNIC,
			StartSPIRE: startSPIRE,
		},
		&hostosinit.ReleaseHostOSInit{},
	}
}
