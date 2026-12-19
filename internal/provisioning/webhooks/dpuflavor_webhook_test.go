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

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("DPUFlavor", func() {

	var (
		DefaultGrub   = []string{`hugepagesz=2048kB`, `cgroup_no_v1=net_prio`}
		DefaultSysctl = []string{`net.mc_forwarding=2048kB`}
	)

	var getObjKey = func(obj *provisioningv1.DPUFlavor) types.NamespacedName {
		return types.NamespacedName{
			Name:      obj.Name,
			Namespace: obj.Namespace,
		}
	}

	var createObj = func(name string) *provisioningv1.DPUFlavor {
		return &provisioningv1.DPUFlavor{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
			},
			Spec: provisioningv1.DPUFlavorSpec{},
		}
	}

	BeforeEach(func() {
		// Add any setup steps that needs to be executed before each test
	})

	AfterEach(func() {
		// Add any teardown steps that needs to be executed after each test
	})

	Context("obj test context", func() {
		ctx := context.Background()

		It("create and get object", func() {
			obj := createObj("obj-1")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched).To(Equal(obj))
		})

		It("delete object", func() {
			obj := createObj("obj-2")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Delete(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Get(ctx, getObjKey(obj), obj)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("update object", func() {
			obj := createObj("obj-3")
			obj.Spec.Grub.KernelParameters = DefaultGrub
			obj.Spec.Sysctl.Parameters = DefaultSysctl
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched).To(Equal(obj))
		})

		It("update object with not default data", func() {
			obj := createObj("obj-4")
			obj.Spec.Grub.KernelParameters = DefaultGrub
			obj.Spec.Sysctl.Parameters = DefaultSysctl
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched).To(Equal(obj))
		})

		It("check default settings", func() {
			obj := createObj("obj-5")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched).To(Equal(obj))
			Expect(objFetched.Spec.Grub.KernelParameters).To(BeEmpty())
			Expect(objFetched.Spec.Sysctl.Parameters).To(BeEmpty())
			Expect(objFetched.Spec.NVConfig).To(BeEmpty())
			Expect(objFetched.Spec.OVS.RawConfigScript).To(BeEmpty())
			Expect(objFetched.Spec.BFCfgParameters).To(BeEmpty())
			Expect(objFetched.Spec.ConfigFiles).To(BeEmpty())
			Expect(objFetched.Spec.ContainerdConfig.RegistryEndpoint).To(BeEmpty())
			Expect(objFetched.Spec.HostNetworkInterfaceConfigs).To(BeEmpty())
		})

		It("spec.grub is mutable", func() {
			obj := createObj("obj-6")
			obj.Spec.Grub.KernelParameters = DefaultGrub
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.Grub.KernelParameters = []string{`isolcpus=2-7`}
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.Grub.KernelParameters).To(Equal([]string{`isolcpus=2-7`}))
		})

		It("spec.sysctl is mutable", func() {
			obj := createObj("obj-7")
			obj.Spec.Sysctl.Parameters = DefaultSysctl
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.Sysctl.Parameters = []string{`net.ipv4.ip_forward=1`}
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.Sysctl.Parameters).To(Equal([]string{`net.ipv4.ip_forward=1`}))
		})

		It("spec.nvconfig is mutable", func() {
			refValue := []string{`PF_BAR2_ENABLE=0`, `PER_PF_NUM_SF=1`}
			newValue := []string{`PF_BAR2_ENABLE=1`}

			obj := createObj("obj-8")
			obj.Spec.NVConfig = []provisioningv1.NVConfig{
				{Parameters: refValue},
			}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.NVConfig[0].Parameters = newValue
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.NVConfig[0].Parameters).To(Equal(newValue))
		})

		It("spec.ovs is mutable", func() {
			obj := createObj("obj-9")
			obj.Spec.OVS.RawConfigScript = `ovs-vsctl add-br br-hbn`
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.OVS.RawConfigScript = `ovs-vsctl add-br br-sfc`
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.OVS.RawConfigScript).To(Equal(`ovs-vsctl add-br br-sfc`))
		})

		It("spec.bfcfgParameters is immutable", func() {
			refValue := []string{`PF_BAR2_ENABLE=0`, `PER_PF_NUM_SF=1`}
			newValue := []string{`spec.bfcfgParameters`}

			obj := createObj("obj-10")
			obj.Spec.BFCfgParameters = refValue
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.BFCfgParameters = newValue
			err = k8sClient.Update(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("bfcfgParameters is immutable"))

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.BFCfgParameters[0]).To(Equal(refValue[0]))
		})

		It("cloud-init configFiles are immutable", func() {
			refValue := `/etc/dummy.cfg`
			newValue := `/etc/other.cfg`

			obj := createObj("obj-11")
			obj.Spec.ConfigFiles = []provisioningv1.ConfigFile{
				{Path: refValue, Raw: ptr.To("")},
			}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.ConfigFiles[0].Path = newValue
			err = k8sClient.Update(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("configFiles with type cloud-init (the default) are immutable"))

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.ConfigFiles[0].Path).To(Equal(refValue))
		})

		It("agent-applied configFiles are mutable", func() {
			fileType := provisioningv1.ConfigFileTypeAgentApplied
			obj := createObj("obj-11-agent")
			obj.Spec.ConfigFiles = []provisioningv1.ConfigFile{
				{
					Type: &fileType,
					Path: "/etc/doca/profile.conf",
					ContentFrom: &provisioningv1.ConfigFileContentSource{
						ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: "profile-cm"},
							Key:                  "profile.conf",
						},
					},
				},
			}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.ConfigFiles[0].Path = "/etc/doca/profile-updated.conf"
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.ConfigFiles[0].Path).To(Equal("/etc/doca/profile-updated.conf"))
		})

		It("allows updating agent-applied configFiles when cloud-init files are unchanged", func() {
			agentType := provisioningv1.ConfigFileTypeAgentApplied
			obj := createObj("obj-11-mixed-files")
			obj.Spec.ConfigFiles = []provisioningv1.ConfigFile{
				{Path: "/etc/cloud-init.cfg", Raw: ptr.To("keep")},
				{
					Type: &agentType,
					Path: "/etc/doca/profile.conf",
					ContentFrom: &provisioningv1.ConfigFileContentSource{
						ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: "profile-cm"},
							Key:                  "profile.conf",
						},
					},
				},
			}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.ConfigFiles[1].Path = "/etc/doca/profile-updated.conf"
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.ConfigFiles[0].Path).To(Equal("/etc/cloud-init.cfg"))
			Expect(objFetched.Spec.ConfigFiles[1].Path).To(Equal("/etc/doca/profile-updated.conf"))
		})

		It("spec.containerdConfig is mutable", func() {
			obj := createObj("obj-12")
			obj.Spec.ContainerdConfig.RegistryEndpoint = `127.0.0.1:8001`
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.ContainerdConfig.RegistryEndpoint = `127.0.0.1:8002`
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.ContainerdConfig.RegistryEndpoint).To(Equal(`127.0.0.1:8002`))
		})

		It("spec.packages is mutable", func() {
			obj := createObj("obj-packages")
			obj.Spec.Packages = []provisioningv1.PackageSpec{{Name: "doca-ofed"}}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.Packages = []provisioningv1.PackageSpec{{Name: "doca-ofed"}, {Name: "mlnx-tools"}}
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.Packages).To(HaveLen(2))
		})

		It("spec.systemdServices is mutable", func() {
			obj := createObj("obj-systemd")
			obj.Spec.SystemdServices = []provisioningv1.SystemdServiceSpec{
				{Name: "openvswitch-switch", Operation: provisioningv1.SystemdServiceEnableAndStart},
			}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.SystemdServices = append(obj.Spec.SystemdServices, provisioningv1.SystemdServiceSpec{
				Name: "kubelet", Operation: provisioningv1.SystemdServiceEnable,
			})
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.SystemdServices).To(HaveLen(2))
		})

		It("spec.serviceReadiness is mutable", func() {
			obj := createObj("obj-service-readiness")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.ServiceReadiness = &provisioningv1.ServiceReadiness{Gate: provisioningv1.GateOperationalReady}
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.ServiceReadiness.Gate).To(Equal(provisioningv1.GateOperationalReady))
		})

		It("spec.ewNicConfigurations is mutable", func() {
			obj := createObj("obj-ewnic")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.EWNicConfigurations = []provisioningv1.NicConfiguration{
				{
					NumVfs:   1,
					LinkType: provisioningv1.LinkTypeEthernet,
				},
			}
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.EWNicConfigurations).To(HaveLen(1))
			Expect(objFetched.Spec.EWNicConfigurations[0].NumVfs).To(Equal(1))
		})

		It("spec.nicConfigurations is mutable", func() {
			obj := createObj("obj-nic-configs")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			orig := obj.DeepCopy()
			obj.Spec.NicConfigurations = []provisioningv1.NicConfiguration{
				{
					Selector: provisioningv1.NicSelector{
						Role: provisioningv1.NicRoleEW,
					},
					NumVfs:   4,
					LinkType: provisioningv1.LinkTypeEthernet,
				},
			}
			err = k8sClient.Patch(ctx, obj, client.MergeFrom(orig))
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.NicConfigurations).To(HaveLen(1))
			Expect(objFetched.Spec.NicConfigurations[0].NumVfs).To(Equal(4))
		})

		It("spec.dmsBlueprint is write-once and supports in-place upgrade from spectrumXOptimized", func() {
			obj := createObj("obj-dmsblueprint-write-once")
			obj.Spec.EWNicConfigurations = []provisioningv1.NicConfiguration{
				{
					NumVfs:   1,
					LinkType: provisioningv1.LinkTypeEthernet,
					SpectrumXOptimized: &provisioningv1.SpectrumXOptimizedSpec{
						Enabled: true,
						Version: "RA2.2",
					},
				},
			}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			// One-time unset -> set transition while migrating from ewNicConfigurations to nicConfigurations.
			orig := obj.DeepCopy()
			obj.Spec.EWNicConfigurations = nil
			obj.Spec.DMSBlueprint = provisioningv1.DMSBlueprintSpec{
				BlueprintRef: provisioningv1.BlueprintConfigMapRef{
					Name: "spcx-blueprints-r1",
				},
				Profile: "ra22-SPX_Multiplane",
				Parameters: map[string]string{
					"planes": "2",
				},
			}
			obj.Spec.NicConfigurations = []provisioningv1.NicConfiguration{
				{
					Selector: provisioningv1.NicSelector{
						Role: provisioningv1.NicRoleEW,
					},
					NumVfs:   4,
					LinkType: provisioningv1.LinkTypeEthernet,
				},
			}
			err = k8sClient.Patch(ctx, obj, client.MergeFrom(orig))
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.DMSBlueprint.IsZero()).To(BeFalse())
			Expect(objFetched.Spec.DMSBlueprint.BlueprintRef.Key).To(BeEmpty())

			// Subsequent update to dmsBlueprint must be rejected.
			origFetched := objFetched.DeepCopy()
			objFetched.Spec.DMSBlueprint.Parameters["planes"] = "4"
			err = k8sClient.Patch(ctx, objFetched, client.MergeFrom(origFetched))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("dmsBlueprint is immutable once set"))

			// Clearing dmsBlueprint must also be rejected.
			objFetched = origFetched.DeepCopy()
			objFetched.Spec.DMSBlueprint = provisioningv1.DMSBlueprintSpec{}
			err = k8sClient.Patch(ctx, objFetched, client.MergeFrom(origFetched))
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("dmsBlueprint is immutable once set"))
		})

		It("spec.dma is mutable", func() {
			obj := createObj("obj-dma")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.DMA = &provisioningv1.DPUFlavorDMA{Enabled: ptr.To(true)}
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.DMAEnabled()).To(BeTrue())
		})

		It("spec.dpuMode is immutable", func() {
			obj := createObj("obj-dpumode")
			obj.Spec.DpuMode = provisioningv1.DpuMode
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.DpuMode = provisioningv1.NicMode
			err = k8sClient.Update(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("dpuMode is immutable"))
		})

		It("spec.dpuResources is immutable", func() {
			obj := createObj("obj-dpuresources")
			obj.Spec.DPUResources = corev1.ResourceList{"cpu": resource.MustParse("5")}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.DPUResources = corev1.ResourceList{"cpu": resource.MustParse("8")}
			err = k8sClient.Update(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("dpuResources is immutable"))
		})

		It("spec.systemReservedResources is immutable", func() {
			obj := createObj("obj-reserved")
			obj.Spec.DPUResources = corev1.ResourceList{"cpu": resource.MustParse("5")}
			obj.Spec.SystemReservedResources = corev1.ResourceList{"cpu": resource.MustParse("1")}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.SystemReservedResources = corev1.ResourceList{"cpu": resource.MustParse("2")}
			err = k8sClient.Update(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("systemReservedResources is immutable"))
		})

		It("spec.hostNetworkInterfaceConfigs is immutable", func() {
			obj := createObj("obj-hostnic")
			obj.Spec.HostNetworkInterfaceConfigs = []provisioningv1.NetworkInterfaceConfig{{
				PortNumber: 0,
				MTU:        ptr.To(int32(1500)),
			}}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.HostNetworkInterfaceConfigs[0].MTU = ptr.To(int32(9000))
			err = k8sClient.Update(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("hostNetworkInterfaceConfigs is immutable"))
		})

		It("spec.scalableFunctions is immutable", func() {
			obj := createObj("obj-sf-mut")
			obj.Spec.ScalableFunctions = []provisioningv1.ScalableFunction{{
				Count: ptr.To(int32(2)),
			}}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.ScalableFunctions[0].Count = ptr.To(int32(4))
			err = k8sClient.Update(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("scalableFunctions is immutable"))

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(*objFetched.Spec.ScalableFunctions[0].Count).To(Equal(int32(2)))
		})

		It("spec.virtualFunctions is mutable", func() {
			obj := createObj("obj-vf-mut")
			obj.Spec.VirtualFunctions = []provisioningv1.VirtualFunction{{
				Count: ptr.To(int32(2)),
			}}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.VirtualFunctions[0].Count = ptr.To(int32(4))
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(*objFetched.Spec.VirtualFunctions[0].Count).To(Equal(int32(4)))
		})

		It("rejects updating virtualFunctions to share a pool with scalableFunctions", func() {
			obj := createObj("obj-sf-vf-pool-update")
			obj.Spec.ScalableFunctions = []provisioningv1.ScalableFunction{
				{Count: ptr.To(int32(2)), PoolName: ptr.To("sf-pool")},
			}
			obj.Spec.VirtualFunctions = []provisioningv1.VirtualFunction{
				{Count: ptr.To(int32(2)), PoolName: ptr.To("vf-pool")},
			}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.VirtualFunctions[0].PoolName = ptr.To("sf-pool")
			err = k8sClient.Update(ctx, obj)
			Expect(err).To(MatchError(ContainSubstring("holds one device type")))
		})

		It("rejects an update that mixes config-only and immutable field changes", func() {
			obj := createObj("obj-mixed")
			obj.Spec.NVConfig = []provisioningv1.NVConfig{
				{Parameters: []string{`PF_BAR2_ENABLE=0`}},
			}
			obj.Spec.DPUResources = corev1.ResourceList{"cpu": resource.MustParse("5")}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.NVConfig[0].Parameters = []string{`PF_BAR2_ENABLE=1`}
			obj.Spec.DPUResources = corev1.ResourceList{"cpu": resource.MustParse("8")}
			err = k8sClient.Update(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("dpuResources is immutable"))

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.NVConfig[0].Parameters).To(Equal([]string{`PF_BAR2_ENABLE=0`}))
			Expect(objFetched.Spec.DPUResources["cpu"].Equal(resource.MustParse("5"))).To(BeTrue())
		})

		It("rejects a host Scalable Function group that names a pool", func() {
			obj := createObj("obj-host-pool")
			obj.Spec.ScalableFunctions = []provisioningv1.ScalableFunction{{
				Count:      ptr.To(int32(2)),
				HostDevice: ptr.To(true),
				PoolName:   ptr.To("bf_sf"),
			}}
			err := k8sClient.Create(ctx, obj)
			Expect(err).To(MatchError(ContainSubstring("poolName must not be set when hostDevice is true")))
		})

		It("accepts a host Scalable Function group without a pool", func() {
			obj := createObj("obj-host-no-pool")
			obj.Spec.ScalableFunctions = []provisioningv1.ScalableFunction{{
				Count:      ptr.To(int32(2)),
				HostDevice: ptr.To(true),
			}}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		})

		It("accepts sfNumStart on a group of more than one Scalable Function", func() {
			obj := createObj("obj-sfnumstart")
			obj.Spec.ScalableFunctions = []provisioningv1.ScalableFunction{{
				Count:    ptr.To(int32(4)),
				PoolName: ptr.To("bf_sf_trusted"),
				Options: &provisioningv1.ScalableFunctionOptions{
					Trusted:    ptr.To(true),
					SFNumStart: ptr.To(int32(101)),
				},
			}}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		})

		It("still requires count == 1 to pin a MAC address", func() {
			obj := createObj("obj-mac-multi")
			obj.Spec.ScalableFunctions = []provisioningv1.ScalableFunction{{
				Count:   ptr.To(int32(2)),
				Options: &provisioningv1.ScalableFunctionOptions{MACAddress: ptr.To("02:40:51:7c:e3:0f")},
			}}
			err := k8sClient.Create(ctx, obj)
			Expect(err).To(MatchError(ContainSubstring("options.macAddress requires count == 1")))
		})

		It("rejects a pool shared by a Scalable Function and a Virtual Function group", func() {
			obj := createObj("obj-pool-both-kinds")
			obj.Spec.ScalableFunctions = []provisioningv1.ScalableFunction{
				{Count: ptr.To(int32(2)), PoolName: ptr.To("shared")},
			}
			obj.Spec.VirtualFunctions = []provisioningv1.VirtualFunction{
				{Count: ptr.To(int32(2)), PoolName: ptr.To("shared")},
			}
			err := k8sClient.Create(ctx, obj)
			Expect(err).To(MatchError(ContainSubstring("holds one device type")))
		})

		It("rejects pinned sfnum runs that overlap on the same device", func() {
			obj := createObj("obj-sfnum-overlap")
			obj.Spec.ScalableFunctions = []provisioningv1.ScalableFunction{
				{
					Count:   ptr.To(int32(4)),
					Device:  ptr.To("p0"),
					Options: &provisioningv1.ScalableFunctionOptions{SFNumStart: ptr.To(int32(10))},
				},
				{
					Count:   ptr.To(int32(2)),
					Device:  ptr.To("p0"),
					Options: &provisioningv1.ScalableFunctionOptions{SFNumStart: ptr.To(int32(12))},
				},
			}
			err := k8sClient.Create(ctx, obj)
			Expect(err).To(MatchError(ContainSubstring("overlapping the 10-13 pinned by scalableFunctions[0]")))
		})

		It("accepts pinned runs whose overlap depends on the discovered ports", func() {
			obj := createObj("obj-sfnum-cross-selector")
			obj.Spec.ScalableFunctions = []provisioningv1.ScalableFunction{
				{
					Count:   ptr.To(int32(2)),
					Device:  ptr.To("p0"),
					Options: &provisioningv1.ScalableFunctionOptions{SFNumStart: ptr.To(int32(10))},
				},
				{
					Count:   ptr.To(int32(2)),
					Device:  ptr.To("p1"),
					Options: &provisioningv1.ScalableFunctionOptions{SFNumStart: ptr.To(int32(10))},
				},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		})

		It("create from yaml", func() {
			yml := []byte(`
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUFlavor
metadata:
  name: obj-13
  namespace: default
spec:
  grub:
    kernelParameters:
      - console=hvc0
      - console=ttyAMA0
      - earlycon=pl011,0x13010000
      - net.ifnames=0
      - biosdevname=0
      - iommu.passthrough=1
      - cgroup_no_v1=net_prio,net_cls
      - hugepagesz=2048kB
      - hugepages=250
  sysctl:
    parameters:
    - net.ipv4.ip_forward=1
    - net.ipv4.ip_forward_update_priority=0
  nvconfig:
    - device: "*"
      parameters:
        - PF_BAR2_ENABLE=0
        - PER_PF_NUM_SF=1
        - PF_TOTAL_SF=40
        - PF_SF_BAR_SIZE=10
        - NUM_PF_MSIX_VALID=0
        - PF_NUM_PF_MSIX_VALID=1
        - PF_NUM_PF_MSIX=228
        - INTERNAL_CPU_MODEL=1
        - SRIOV_EN=1
        - NUM_OF_VFS=30
        - LAG_RESOURCE_ALLOCATION=1
        - LINK_TYPE_P1=ETH
        - LINK_TYPE_P2=ETH
  ovs:
    rawConfigScript: |
      ovs-vsctl set Open_vSwitch . other_config:doca-init=true
      ovs-vsctl set Open_vSwitch . other_config:dpdk-max-memzones="50000"
      ovs-vsctl set Open_vSwitch . other_config:hw-offload="true"
      ovs-vsctl set Open_vSwitch . other_config:pmd-quiet-idle=true
      ovs-vsctl set Open_vSwitch . other_config:max-idle=20000
      ovs-vsctl set Open_vSwitch . other_config:max-revalidator=5000
  bfcfgParameters:
    - ubuntu_PASSWORD=$1$rvRv4qpw$mS6kYODr8oMxORt.TkiTB0
    - WITH_NIC_FW_UPDATE=yes
    - ENABLE_SFC_HBN=no
  configFiles:
  - path: /etc/bla/blabla.cfg
    operation: append
    raw: |
        CREATE_OVS_BRIDGES="no"
        CREATE_OVS_BRIDGES="no"
    permissions: "0755"
`)
			obj := &provisioningv1.DPUFlavor{}
			err := yaml.UnmarshalStrict(yml, obj)
			Expect(err).To(Succeed())
			err = k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("create from yaml minimal", func() {
			yml := []byte(`
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUFlavor
metadata:
  name: obj-14
  namespace: default
`)
			obj := &provisioningv1.DPUFlavor{}
			err := yaml.UnmarshalStrict(yml, obj)
			Expect(err).To(Succeed())
			err = k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("validates host network interface config fields", func() {
			obj := createObj("network-config-test")
			mtu1500 := int32(1500)
			dhcpTrue := true
			port0 := int32(0)
			port1 := int32(1)

			obj.Spec.HostNetworkInterfaceConfigs = []provisioningv1.NetworkInterfaceConfig{
				{
					PortNumber: port0,
					MTU:        &mtu1500,
					DHCP:       &dhcpTrue,
				},
				{
					PortNumber: port1,
					MTU:        &mtu1500,
					DHCP:       &dhcpTrue,
				},
			}

			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.HostNetworkInterfaceConfigs).To(HaveLen(2))

			// Find P0 config (port 0)
			var p0Config *provisioningv1.NetworkInterfaceConfig
			for i := range objFetched.Spec.HostNetworkInterfaceConfigs {
				if objFetched.Spec.HostNetworkInterfaceConfigs[i].PortNumber == 0 {
					p0Config = &objFetched.Spec.HostNetworkInterfaceConfigs[i]
					break
				}
			}
			Expect(p0Config).ToNot(BeNil())
			Expect(*p0Config.MTU).To(Equal(int32(1500)))
			Expect(*p0Config.DHCP).To(BeTrue())

			// Find P1 config (port 1)
			var p1Config *provisioningv1.NetworkInterfaceConfig
			for i := range objFetched.Spec.HostNetworkInterfaceConfigs {
				if objFetched.Spec.HostNetworkInterfaceConfigs[i].PortNumber == 1 {
					p1Config = &objFetched.Spec.HostNetworkInterfaceConfigs[i]
					break
				}
			}
			Expect(p1Config).ToNot(BeNil())
			Expect(*p1Config.MTU).To(Equal(int32(1500)))
			Expect(*p1Config.DHCP).To(BeTrue())
		})

		It("rejects duplicate port numbers", func() {
			obj := createObj("duplicate-port-test")
			mtu1500 := int32(1500)
			dhcpTrue := true
			port0 := int32(0)

			obj.Spec.HostNetworkInterfaceConfigs = []provisioningv1.NetworkInterfaceConfig{
				{
					PortNumber: port0,
					MTU:        &mtu1500,
					DHCP:       &dhcpTrue,
				},
				{
					PortNumber: port0, // Duplicate port number
					MTU:        &mtu1500,
					DHCP:       &dhcpTrue,
				},
			}

			err := k8sClient.Create(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("duplicate port number 0"))
		})

		It("rejects configs with no configuration options", func() {
			obj := createObj("empty-config-test")
			port0 := int32(0)

			obj.Spec.HostNetworkInterfaceConfigs = []provisioningv1.NetworkInterfaceConfig{
				{
					PortNumber: port0,
					// No MTU, DHCP, or NVConfig specified
				},
			}

			err := k8sClient.Create(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("has no configuration options specified"))
		})

		It("supports multi-port configurations", func() {
			obj := createObj("multi-port-test")
			mtu1500 := int32(1500)
			port0 := int32(0)
			port1 := int32(1)

			obj.Spec.HostNetworkInterfaceConfigs = []provisioningv1.NetworkInterfaceConfig{
				{
					PortNumber: port0,
					MTU:        &mtu1500,
				},
				{
					PortNumber: port1,
					MTU:        &mtu1500,
				},
			}

			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("handles mixed NVConfig scenarios", func() {
			obj := createObj("mixed-nvconfig-test")
			mtu1500 := int32(1500)
			port0 := int32(0)
			port1 := int32(1)

			// Global NVConfig
			obj.Spec.NVConfig = []provisioningv1.NVConfig{
				{
					Parameters: []string{"GLOBAL_PARAM=global_value", "ANOTHER_GLOBAL=value"},
				},
			}

			// Mixed per-interface configs: some with NVConfig, some without
			obj.Spec.HostNetworkInterfaceConfigs = []provisioningv1.NetworkInterfaceConfig{
				{
					PortNumber: port0,
					MTU:        &mtu1500,
					// No NVConfig - should be fine
				},
				{
					PortNumber: port1,
					MTU:        &mtu1500,
					NVConfig: &provisioningv1.NVConfig{
						Parameters: []string{"PORT1_SPECIFIC=value"},
					},
				},
			}

			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})
		DescribeTable("MTU validation works as expected",
			func(mtu int32, expectError bool) {
				obj := &provisioningv1.DPUFlavor{
					ObjectMeta: metav1.ObjectMeta{
						GenerateName: "mtu-validation-",
						Namespace:    "default",
					},
					Spec: provisioningv1.DPUFlavorSpec{},
				}
				port0 := int32(0)
				obj.Spec.HostNetworkInterfaceConfigs = []provisioningv1.NetworkInterfaceConfig{
					{
						PortNumber: port0,
						MTU:        &mtu,
					},
				}
				err := k8sClient.Create(ctx, obj)
				if expectError {
					Expect(err).To(HaveOccurred())
				} else {
					Expect(err).NotTo(HaveOccurred())
				}
			},
			Entry("valid MTU 1500", int32(1500), false),
			Entry("valid MTU 9000", int32(9000), false),
			Entry("valid MTU 1280 (minimum)", int32(1280), false),
			Entry("valid MTU 9216 (maximum)", int32(9216), false),
			Entry("invalid MTU too low", int32(999), true),
			Entry("invalid MTU too high", int32(9217), true),
		)

		DescribeTable("port number validation works as expected", func(portNumber int32, expectError bool) {
			obj := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: "port-number-validation-",
					Namespace:    "default",
				},
				Spec: provisioningv1.DPUFlavorSpec{},
			}
			mtu1500 := int32(1500)
			obj.Spec.HostNetworkInterfaceConfigs = []provisioningv1.NetworkInterfaceConfig{
				{
					PortNumber: portNumber,
					MTU:        &mtu1500,
				},
			}
			err := k8sClient.Create(ctx, obj)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
		},
			Entry("valid port number 0", int32(0), false),
			Entry("valid port number 1", int32(1), false),
			Entry("invalid port number too low", int32(-1), true),
			Entry("invalid port number too high", int32(2), true),
		)

		It("create from yaml with network interface config", func() {
			yml := []byte(`
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUFlavor
metadata:
  name: network-config-yaml
  namespace: default
spec:
  hostNetworkInterfaceConfigs:
  - portNumber: 0
    mtu: 9000
    dhcp: true
  - portNumber: 1
    mtu: 1500
    dhcp: false
`)
			obj := &provisioningv1.DPUFlavor{}
			err := yaml.UnmarshalStrict(yml, obj)
			Expect(err).To(Succeed())
			err = k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUFlavor{}
			err = k8sClient.Get(ctx, types.NamespacedName{Name: "network-config-yaml", Namespace: "default"}, objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.HostNetworkInterfaceConfigs).To(HaveLen(2))

			// Find P0 config (port 0)
			var p0Config *provisioningv1.NetworkInterfaceConfig
			for i := range objFetched.Spec.HostNetworkInterfaceConfigs {
				if objFetched.Spec.HostNetworkInterfaceConfigs[i].PortNumber == 0 {
					p0Config = &objFetched.Spec.HostNetworkInterfaceConfigs[i]
					break
				}
			}
			Expect(p0Config).ToNot(BeNil())
			Expect(*p0Config.MTU).To(Equal(int32(9000)))
			Expect(*p0Config.DHCP).To(BeTrue())

			// Find P1 config (port 1)
			var p1Config *provisioningv1.NetworkInterfaceConfig
			for i := range objFetched.Spec.HostNetworkInterfaceConfigs {
				if objFetched.Spec.HostNetworkInterfaceConfigs[i].PortNumber == 1 {
					p1Config = &objFetched.Spec.HostNetworkInterfaceConfigs[i]
					break
				}
			}
			Expect(p1Config).ToNot(BeNil())
			Expect(*p1Config.MTU).To(Equal(int32(1500)))
			Expect(*p1Config.DHCP).To(BeFalse())
		})

		DescribeTable("resource validation works as expected", func(dpuResources corev1.ResourceList, systemReservedResources corev1.ResourceList, expectError bool) {
			obj := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: "resources",
					Namespace:    "default",
				},
				Spec: provisioningv1.DPUFlavorSpec{
					DPUResources:            dpuResources,
					SystemReservedResources: systemReservedResources,
				},
			}
			err := k8sClient.Create(ctx, obj)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("nothing specified",
				nil,
				nil,
				false),
			Entry("dpuResources specified",
				corev1.ResourceList{"cpu": resource.MustParse("5")},
				nil,
				false),
			Entry("dpuResources and systemReservedResources specified",
				corev1.ResourceList{"cpu": resource.MustParse("5")},
				corev1.ResourceList{"cpu": resource.MustParse("5")},
				false),
			Entry("systemReservedResources specified",
				nil,
				corev1.ResourceList{"cpu": resource.MustParse("5")},
				true),
			Entry("dpuResources and systemReservedResources specified - missing resource in dpuResource",
				corev1.ResourceList{"cpu": resource.MustParse("5")},
				corev1.ResourceList{"cpu": resource.MustParse("5"), "memory": resource.MustParse("5Gi")},
				true),
			Entry("dpuResources and systemReservedResources specified - missing resource in systemReservedResources",
				corev1.ResourceList{"cpu": resource.MustParse("5"), "memory": resource.MustParse("5Gi")},
				corev1.ResourceList{"cpu": resource.MustParse("5")},
				false),
			Entry("dpuResources and systemReservedResources specified - resource in dpuResource exceeds resource in systemReservedResources",
				corev1.ResourceList{"cpu": resource.MustParse("7")},
				corev1.ResourceList{"cpu": resource.MustParse("5")},
				false),
			Entry("dpuResources and systemReservedResources specified - resource in systemReservedResources exceeds resource in dpuResource",
				corev1.ResourceList{"cpu": resource.MustParse("5")},
				corev1.ResourceList{"cpu": resource.MustParse("7")},
				true),
		)
	})

	// Unit tests - direct webhook method calls
	Context("webhook unit tests", func() {
		ctx := context.Background()

		It("ValidateDelete should return nil", func() {
			webhook := &DPUFlavor{}
			warnings, err := webhook.ValidateDelete(ctx, &provisioningv1.DPUFlavor{ObjectMeta: metav1.ObjectMeta{Name: "non-existent-flavor", Namespace: "default"}})
			Expect(warnings).To(BeEmpty()) // Empty slice, not nil
			Expect(err).ToNot(HaveOccurred())
		})

		It("ValidateDelete should skip the reference check for generated flavors", func() {
			webhook := &DPUFlavor{}
			generated := &provisioningv1.DPUFlavor{ObjectMeta: metav1.ObjectMeta{
				Name:      "generated-flavor",
				Namespace: "default",
				Labels:    map[string]string{cutil.GeneratedByLabel: cutil.GeneratedByDPUFlavorTemplate},
			}}
			_, err := webhook.ValidateDelete(ctx, generated)
			Expect(err).ToNot(HaveOccurred())
		})

		It("warns about the deprecated trusted SF annotation", func() {
			webhook := &DPUFlavor{}
			obj := &provisioningv1.DPUFlavor{ObjectMeta: metav1.ObjectMeta{
				Name:        "legacy-trusted-flavor",
				Namespace:   "default",
				Annotations: legacyTrustedSFCountAnnotation("5"),
			}}

			warnings, err := webhook.ValidateCreate(ctx, obj)
			Expect(err).ToNot(HaveOccurred())
			Expect(warnings).To(HaveLen(1))
			Expect(warnings[0]).To(ContainSubstring(legacyTrustedSFCountKey()))
			Expect(warnings[0]).To(ContainSubstring("bf_sf_trusted"))

			warnings, err = webhook.ValidateUpdate(ctx, obj, obj)
			Expect(err).ToNot(HaveOccurred())
			Expect(warnings).To(HaveLen(1))
		})

		// Direct webhook calls cover SR-IOV overlap/pool checks on update without
		// requiring a prior Create through the API server.
		Context("SR-IOV validation on update", func() {
			webhook := &DPUFlavor{}

			flavorWithSpec := func(spec provisioningv1.DPUFlavorSpec) *provisioningv1.DPUFlavor {
				return &provisioningv1.DPUFlavor{
					ObjectMeta: metav1.ObjectMeta{Name: "flavor", Namespace: "default"},
					Spec:       spec,
				}
			}

			It("rejects a pool shared by a Scalable Function and a Virtual Function group", func() {
				obj := flavorWithSpec(provisioningv1.DPUFlavorSpec{
					ScalableFunctions: []provisioningv1.ScalableFunction{
						{Count: ptr.To(int32(2)), PoolName: ptr.To("shared")},
					},
					VirtualFunctions: []provisioningv1.VirtualFunction{
						{Count: ptr.To(int32(2)), PoolName: ptr.To("shared")},
					},
				})

				_, err := webhook.ValidateUpdate(ctx, obj, obj)
				Expect(err).To(MatchError(ContainSubstring("holds one device type")))
			})

			It("rejects pinned sfnum runs that overlap on the same device", func() {
				obj := flavorWithSpec(provisioningv1.DPUFlavorSpec{
					ScalableFunctions: []provisioningv1.ScalableFunction{
						{
							Count:   ptr.To(int32(4)),
							Device:  ptr.To("p0"),
							Options: &provisioningv1.ScalableFunctionOptions{SFNumStart: ptr.To(int32(10))},
						},
						{
							Count:   ptr.To(int32(2)),
							Device:  ptr.To("p0"),
							Options: &provisioningv1.ScalableFunctionOptions{SFNumStart: ptr.To(int32(12))},
						},
					},
				})

				_, err := webhook.ValidateUpdate(ctx, obj, obj)
				Expect(err).To(MatchError(ContainSubstring("overlapping the 10-13 pinned by scalableFunctions[0]")))
			})

			It("accepts a well-formed SR-IOV spec", func() {
				obj := flavorWithSpec(provisioningv1.DPUFlavorSpec{
					ScalableFunctions: []provisioningv1.ScalableFunction{
						{Count: ptr.To(int32(4)), Device: ptr.To("p0"), PoolName: ptr.To("bf_sf")},
					},
					VirtualFunctions: []provisioningv1.VirtualFunction{
						{Count: ptr.To(int32(2)), Device: ptr.To("p0"), PoolName: ptr.To("bf_vf")},
					},
				})

				warnings, err := webhook.ValidateUpdate(ctx, obj, obj)
				Expect(err).ToNot(HaveOccurred())
				Expect(warnings).To(BeEmpty())
			})
		})

		It("does not warn when the trusted SF annotation is absent", func() {
			webhook := &DPUFlavor{}
			obj := &provisioningv1.DPUFlavor{ObjectMeta: metav1.ObjectMeta{Name: "flavor", Namespace: "default"}}

			warnings, err := webhook.ValidateCreate(ctx, obj)
			Expect(err).ToNot(HaveOccurred())
			Expect(warnings).To(BeEmpty())

			warnings, err = webhook.ValidateUpdate(ctx, obj, obj)
			Expect(err).ToNot(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		})

		It("Default should succeed without mutating spec", func() {
			webhook := &DPUFlavor{}
			dpuFlavor := &provisioningv1.DPUFlavor{Spec: provisioningv1.DPUFlavorSpec{}}
			err := webhook.Default(ctx, dpuFlavor)
			Expect(err).ToNot(HaveOccurred())
		})

		It("Default should return error for invalid object type", func() {
			webhook := &DPUFlavor{}
			err := webhook.Default(ctx, &provisioningv1.DPU{}) // Wrong type
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid object type"))
		})

		// Tests for type assertion error handling (!ok branches)
		It("ValidateCreate should return error for invalid object type", func() {
			webhook := &DPUFlavor{}
			_, err := webhook.ValidateCreate(ctx, &provisioningv1.DPU{}) // Wrong type
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid object type"))
		})

		It("ValidateUpdate should return error for invalid object type", func() {
			webhook := &DPUFlavor{}
			_, err := webhook.ValidateUpdate(ctx, &provisioningv1.DPUFlavor{}, &provisioningv1.DPU{}) // Wrong newObj type
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid object type"))
		})

		It("ValidateUpdate should return error for invalid old object type", func() {
			webhook := &DPUFlavor{}
			_, err := webhook.ValidateUpdate(ctx, &provisioningv1.DPU{}, &provisioningv1.DPUFlavor{})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid object type"))
		})

		It("ValidateDelete should return error for invalid object type", func() {
			webhook := &DPUFlavor{}
			_, err := webhook.ValidateDelete(ctx, &provisioningv1.DPU{}) // Wrong type
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid object type"))
		})

		It("ValidateCreate should reject empty configMapKeyRef name", func() {
			webhook := &DPUFlavor{}
			fileType := provisioningv1.ConfigFileTypeAgentApplied
			obj := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{Name: "invalid-configmap-name", Namespace: "default"},
				Spec: provisioningv1.DPUFlavorSpec{
					ConfigFiles: []provisioningv1.ConfigFile{
						{
							Type: &fileType,
							Path: "/etc/doca/profile.conf",
							ContentFrom: &provisioningv1.ConfigFileContentSource{
								ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
									Key: "profile.conf",
								},
							},
						},
					},
				},
			}

			_, err := webhook.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("configFiles[0].contentFrom.configMapKeyRef.name must be non-empty"))
		})

		It("ValidateCreate should reject empty configMapKeyRef key", func() {
			webhook := &DPUFlavor{}
			fileType := provisioningv1.ConfigFileTypeAgentApplied
			obj := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{Name: "invalid-configmap-key", Namespace: "default"},
				Spec: provisioningv1.DPUFlavorSpec{
					ConfigFiles: []provisioningv1.ConfigFile{
						{
							Type: &fileType,
							Path: "/etc/doca/profile.conf",
							ContentFrom: &provisioningv1.ConfigFileContentSource{
								ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
									LocalObjectReference: corev1.LocalObjectReference{Name: "profile-cm"},
								},
							},
						},
					},
				},
			}

			_, err := webhook.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("configFiles[0].contentFrom.configMapKeyRef.key must be non-empty"))
		})

		It("ValidateCreate should reject type=agent-applied with operation=append", func() {
			webhook := &DPUFlavor{}
			fileType := provisioningv1.ConfigFileTypeAgentApplied
			obj := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{Name: "invalid-agent-append", Namespace: "default"},
				Spec: provisioningv1.DPUFlavorSpec{
					ConfigFiles: []provisioningv1.ConfigFile{
						{
							Type:      &fileType,
							Path:      "/etc/doca/profile.conf",
							Operation: provisioningv1.FileAppend,
							ContentFrom: &provisioningv1.ConfigFileContentSource{
								ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
									LocalObjectReference: corev1.LocalObjectReference{Name: "profile-cm"},
									Key:                  "profile.conf",
								},
							},
						},
					},
				},
			}

			_, err := webhook.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("type=agent-applied with operation=append"))
		})

		It("ValidateUpdate should reject empty configMapKeyRef name", func() {
			webhook := &DPUFlavor{}
			fileType := provisioningv1.ConfigFileTypeAgentApplied
			old := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{Name: "invalid-configmap-name-update", Namespace: "default"},
				Spec: provisioningv1.DPUFlavorSpec{
					ConfigFiles: []provisioningv1.ConfigFile{
						{
							Type: &fileType,
							Path: "/etc/doca/profile.conf",
							ContentFrom: &provisioningv1.ConfigFileContentSource{
								ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
									LocalObjectReference: corev1.LocalObjectReference{Name: "profile-cm"},
									Key:                  "profile.conf",
								},
							},
						},
					},
				},
			}
			updated := old.DeepCopy()
			updated.Spec.ConfigFiles[0].ContentFrom.ConfigMapKeyRef.Name = ""

			_, err := webhook.ValidateUpdate(ctx, old, updated)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("configFiles[0].contentFrom.configMapKeyRef.name must be non-empty"))
		})

		It("ValidateUpdate should reject type=agent-applied with operation=append", func() {
			webhook := &DPUFlavor{}
			fileType := provisioningv1.ConfigFileTypeAgentApplied
			old := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{Name: "invalid-agent-append-update", Namespace: "default"},
				Spec: provisioningv1.DPUFlavorSpec{
					ConfigFiles: []provisioningv1.ConfigFile{
						{
							Type: &fileType,
							Path: "/etc/doca/profile.conf",
							ContentFrom: &provisioningv1.ConfigFileContentSource{
								ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
									LocalObjectReference: corev1.LocalObjectReference{Name: "profile-cm"},
									Key:                  "profile.conf",
								},
							},
						},
					},
				},
			}
			updated := old.DeepCopy()
			updated.Spec.ConfigFiles[0].Operation = provisioningv1.FileAppend

			_, err := webhook.ValidateUpdate(ctx, old, updated)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("type=agent-applied with operation=append"))
		})

		It("ValidateCreate emits deprecation warnings for ewNicConfigurations and spectrumXOptimized", func() {
			webhook := &DPUFlavor{}
			obj := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "legacy-ew-flavor",
					Namespace: "default",
				},
				Spec: provisioningv1.DPUFlavorSpec{
					EWNicConfigurations: []provisioningv1.NicConfiguration{
						{
							NumVfs:   1,
							LinkType: provisioningv1.LinkTypeEthernet,
							SpectrumXOptimized: &provisioningv1.SpectrumXOptimizedSpec{
								Enabled: true,
								Version: "RA2.2",
							},
						},
					},
				},
			}

			warnings, err := webhook.ValidateCreate(ctx, obj)
			Expect(err).ToNot(HaveOccurred())
			Expect(warnings).To(ContainElement(ContainSubstring("spec.ewNicConfigurations is deprecated")))
			Expect(warnings).To(ContainElement(ContainSubstring("spectrumXOptimized is deprecated")))
		})

		It("ValidateCreate rejects blank dmsBlueprint fields, deployment_mode parameter, and blank rawNvConfig name", func() {
			webhook := &DPUFlavor{}

			blankName := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "blank-bp-name",
					Namespace: "default",
				},
				Spec: provisioningv1.DPUFlavorSpec{
					DMSBlueprint: provisioningv1.DMSBlueprintSpec{
						BlueprintRef: provisioningv1.BlueprintConfigMapRef{
							Name: "   ",
						},
						Profile: "ra22-SPX_Multiplane",
					},
				},
			}
			_, err := webhook.ValidateCreate(ctx, blankName)
			Expect(err).To(MatchError(ContainSubstring("blueprintRef.name must not be blank")))

			blankKey := blankName.DeepCopy()
			blankKey.Spec.DMSBlueprint.BlueprintRef.Name = "spcx-blueprints-r1"
			blankKey.Spec.DMSBlueprint.BlueprintRef.Key = "   "
			_, err = webhook.ValidateCreate(ctx, blankKey)
			Expect(err).To(MatchError(ContainSubstring("blueprintRef.key must not be blank")))

			blankProfile := blankName.DeepCopy()
			blankProfile.Spec.DMSBlueprint.BlueprintRef.Name = "spcx-blueprints-r1"
			blankProfile.Spec.DMSBlueprint.Profile = "  "
			_, err = webhook.ValidateCreate(ctx, blankProfile)
			Expect(err).To(MatchError(ContainSubstring("profile must not be blank")))

			blankPlatform := blankProfile.DeepCopy()
			blankPlatform.Spec.DMSBlueprint.Profile = "ra22-SPX_Multiplane"
			blankPlatform.Spec.DMSBlueprint.PlatformType = "   "
			_, err = webhook.ValidateCreate(ctx, blankPlatform)
			Expect(err).To(MatchError(ContainSubstring("platformType must not be blank")))

			reservedParam := blankProfile.DeepCopy()
			reservedParam.Spec.DMSBlueprint.Profile = "ra22-SPX_Multiplane"
			reservedParam.Spec.DMSBlueprint.Parameters = map[string]string{
				"deployment_mode": "bare-metal",
			}
			_, err = webhook.ValidateCreate(ctx, reservedParam)
			Expect(err).To(MatchError(ContainSubstring("deployment_mode")))

			blankRaw := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "blank-raw-param",
					Namespace: "default",
				},
				Spec: provisioningv1.DPUFlavorSpec{
					NicConfigurations: []provisioningv1.NicConfiguration{
						{
							Selector: provisioningv1.NicSelector{
								Role: provisioningv1.NicRoleEW,
							},
							NumVfs:   1,
							LinkType: provisioningv1.LinkTypeEthernet,
							RawNvConfig: []provisioningv1.NvConfigParam{
								{
									Name:  "   ",
									Value: "1",
								},
							},
						},
					},
				},
			}
			_, err = webhook.ValidateCreate(ctx, blankRaw)
			Expect(err).To(MatchError(ContainSubstring("nicConfigurations[0].rawNvConfig[0].name must not be blank")))

			blankLegacyRaw := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "blank-legacy-raw-param",
					Namespace: "default",
				},
				Spec: provisioningv1.DPUFlavorSpec{
					EWNicConfigurations: []provisioningv1.NicConfiguration{
						{
							NumVfs:   1,
							LinkType: provisioningv1.LinkTypeEthernet,
							RawNvConfig: []provisioningv1.NvConfigParam{
								{
									Name:  "   ",
									Value: "1",
								},
							},
						},
					},
				},
			}
			_, err = webhook.ValidateCreate(ctx, blankLegacyRaw)
			Expect(err).To(MatchError(ContainSubstring("ewNicConfigurations[0].rawNvConfig[0].name must not be blank")))
		})

		It("ValidateUpdate enforces write-once semantics on dmsBlueprint", func() {
			webhook := &DPUFlavor{}
			old := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bp-write-once-unit",
					Namespace: "default",
				},
			}
			withBP := old.DeepCopy()
			withBP.Spec.DMSBlueprint = provisioningv1.DMSBlueprintSpec{
				BlueprintRef: provisioningv1.BlueprintConfigMapRef{
					Name: "spcx-blueprints-r1",
				},
				Profile: "ra22-SPX_Multiplane",
			}

			warnings, err := webhook.ValidateUpdate(ctx, old, withBP)
			Expect(err).ToNot(HaveOccurred())
			Expect(warnings).To(BeEmpty())

			changed := withBP.DeepCopy()
			changed.Spec.DMSBlueprint.Profile = "other-profile"
			_, err = webhook.ValidateUpdate(ctx, withBP, changed)
			Expect(err).To(MatchError(ContainSubstring("dmsBlueprint is immutable once set")))
		})

		It("validates VF limits on CMX port name selectors without misclassifying them as PCI addresses", func() {
			Expect(isPortNameSelector("p0")).To(BeTrue())
			Expect(isPortNameSelector("b11p0")).To(BeTrue())
			Expect(isPCIAddressSelector("b11p0")).To(BeFalse())
			Expect(isPortNameSelector("b11")).To(BeFalse())
			Expect(isPortNameSelector("bp0")).To(BeFalse())
			Expect(isPortNameSelector("b11p")).To(BeFalse())
			Expect(isPCIAddressSelector("0000:03:00.0")).To(BeTrue())

			webhook := &DPUFlavor{}
			validCMX := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "cmx-vf-limit-valid",
					Namespace: "default",
				},
				Spec: provisioningv1.DPUFlavorSpec{
					NVConfig: []provisioningv1.NVConfig{
						{Device: ptr.To("B11p0"), Parameters: []string{"SRIOV_EN=1", "NUM_OF_VFS=8"}},
					},
					VirtualFunctions: []provisioningv1.VirtualFunction{
						{Count: ptr.To(int32(4)), Device: ptr.To("B11p0"), PoolName: ptr.To("bf_vf")},
					},
				},
			}
			_, err := webhook.ValidateCreate(ctx, validCMX)
			Expect(err).ToNot(HaveOccurred())

			exceedingCMX := validCMX.DeepCopy()
			exceedingCMX.Name = "cmx-vf-limit-exceeded"
			exceedingCMX.Spec.VirtualFunctions[0].Count = ptr.To(int32(9))
			_, err = webhook.ValidateCreate(ctx, exceedingCMX)
			Expect(err).To(MatchError(ContainSubstring("exceeds firmware VF limit")))
		})
	})
})
