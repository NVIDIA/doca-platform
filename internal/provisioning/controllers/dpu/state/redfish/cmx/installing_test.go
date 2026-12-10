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

package cmx

import (
	"os"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	rc "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	redfishmock "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/mock"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const testBFCFGFile = "/bfb/bfcfg/dpf-operator-system_dpu-config"

var _ = Describe("Installing", func() {
	Context("BlueField 4 CMX OS installation via installOs", func() {
		const (
			cmxDPUName      = "dpu-cmx-installing-test"
			cmxSoftwareName = "cmx-software-installing-test"
			testOsIso       = "bfb/os/dpf-operator-system.iso"
		)

		setupCMXInstall := func() (*redfishmock.RedfishMockServer, *provisioningv1.DPU, *dutil.ControllerContext) {
			mockServer := redfishmock.NewRedfishMockServer("BF-26.04", "password")
			mockServer.SetDpuVersion(redfishmock.CMX)
			mockServer.Start()
			DeferCleanup(mockServer.Stop)

			bfs := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cmxSoftwareName,
					Namespace: testNS.Name,
				},
				Spec: provisioningv1.BlueFieldSpec{OsIso: "https://test.com/" + testOsIso},
			}
			createObject(bfs)
			bfsPatch := client.MergeFrom(bfs.DeepCopy())
			bfs.Status.Phase = provisioningv1.BlueFieldSoftwareReady
			bfs.Status.DownloadedComponents = provisioningv1.DownloadedComponents{OsIso: testOsIso}
			Expect(k8sClient.Status().Patch(ctx, bfs, bfsPatch)).To(Succeed())

			dpuDevice := dpuDeviceObj(cmxDPUName + "-device")
			dpuDevice.Spec.BMCIP = ptr.To(mockServer.GetIPAddress())
			dpuDevice.Spec.BMCPort = ptr.To(uint32(mockServer.GetPort()))
			createObject(dpuDevice)
			patch := client.MergeFrom(dpuDevice.DeepCopy())
			dpuDevice.Status.BMCIP = dpuDevice.Spec.BMCIP
			dpuDevice.Status.BMCPort = dpuDevice.Spec.BMCPort
			dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX
			Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())

			dpu := dpuObj(cmxDPUName)
			dpu.Spec.DPUDeviceName = dpuDevice.Name
			dpu.Spec.BFB = nil
			dpu.Spec.BlueFieldSoftware = ptr.To(cmxSoftwareName)
			createObject(dpu)
			patch = client.MergeFrom(dpu.DeepCopy())
			dpu.Status.Phase = provisioningv1.DPUOSInstalling
			dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX
			dpu.Status.BFCFGFile = testBFCFGFile
			Expect(k8sClient.Status().Patch(ctx, dpu, patch)).To(Succeed())

			prevNS := os.Getenv("POD_NAMESPACE")
			Expect(os.Setenv("POD_NAMESPACE", testNS.Name)).To(Succeed())
			DeferCleanup(func() { _ = os.Setenv("POD_NAMESPACE", prevNS) })
			bfbRegistrySvc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bfbregistry.PodName,
					Namespace: testNS.Name,
				},
				Spec: corev1.ServiceSpec{
					Type: corev1.ServiceTypeNodePort,
					Ports: []corev1.ServicePort{{
						Name:       "http",
						Port:       int32(bfbregistry.ContainerPort),
						TargetPort: intstr.FromInt32(bfbregistry.ContainerPort),
					}},
				},
			}
			Expect(k8sClient.Create(ctx, bfbRegistrySvc)).To(Succeed())

			ctrlCtx := &dutil.ControllerContext{
				Client:               k8sClient,
				Options:              dutil.DPUOptions{BFBRegistry: "10.0.110.1"},
				DPUInProvisioningMap: dutil.NewDPUInProvisioningMap(10),
			}
			return mockServer, dpu, ctrlCtx
		}

		It("should not reset the system when the USB boot override is not armed for one boot", func() {
			mockServer, dpu, ctrlCtx := setupCMXInstall()
			mockServer.SetIgnoreBootOverrideEnabled(true)

			status, err := Installing(ctx, dpu, ctrlCtx)
			Expect(err).To(HaveOccurred())
			Expect(mockServer.GetLastResetType()).To(BeEmpty())
			_, bootCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondChangeBootTarget))
			Expect(bootCond).NotTo(BeNil())
			Expect(bootCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(bootCond.Reason).To(Equal("BootTargetNotApplied"))
			Expect(bootCond.Message).To(ContainSubstring("not enabled for one boot"))
		})

		It("should insert both images on remote virtual media, boot from USB once and reset the system", func() {
			mockServer, dpu, ctrlCtx := setupCMXInstall()

			By("Step 1: insert the images, set the boot override and reset the system")
			status, err := Installing(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(mockServer.GetVirtualMediaImage(rc.CMXVirtualMediaOS)).To(And(HavePrefix("https://10.0.110.1"), HaveSuffix(testOsIso)))
			Expect(mockServer.GetVirtualMediaImage(rc.CMXVirtualMediaSeed)).To(And(HavePrefix("https://10.0.110.1"), HaveSuffix(testBFCFGFile)))
			Expect(mockServer.GetLastResetType()).To(Equal("ForceRestart"))
			_, vmCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondVirtualMediaInserted))
			Expect(vmCond).NotTo(BeNil())
			Expect(vmCond.Status).To(Equal(metav1.ConditionTrue))
			_, bootCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondChangeBootTarget))
			Expect(bootCond).NotTo(BeNil())
			Expect(bootCond.Status).To(Equal(metav1.ConditionTrue))

			By("Step 2: wait for the OS instead of remounting media")
			dpu.Status = status
			status, err = Installing(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
			_, osCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondOSInstalled))
			Expect(osCond).NotTo(BeNil())
			Expect(osCond.Reason).To(Equal("OSNotRunning"))
		})
	})

	DescribeTable("remoteImageURI",
		func(addr, file, expected string) {
			uri, err := remoteImageURI(addr, file)
			Expect(err).NotTo(HaveOccurred())
			Expect(uri).To(Equal(expected))
		},
		Entry("adds https to a bare address", "10.0.110.1:8080", "/bfb/os.iso", "https://10.0.110.1:8080/bfb/os.iso"),
		Entry("keeps an http scheme", "http://10.0.110.1:8080", "bfb/os.iso", "http://10.0.110.1:8080/bfb/os.iso"),
		Entry("keeps an https scheme", "https://registry.example", "/bfb/os.iso", "https://registry.example/bfb/os.iso"),
		Entry("ignores a trailing slash on the address", "https://registry.example/", "/bfb/os.iso", "https://registry.example/bfb/os.iso"),
		Entry("escapes a fragment character in the name", "10.0.110.1:8080", "/bfb/os#rev.iso", "https://10.0.110.1:8080/bfb/os%23rev.iso"),
		Entry("escapes a query character in the name", "10.0.110.1:8080", "/bfb/os?x.iso", "https://10.0.110.1:8080/bfb/os%3Fx.iso"),
		Entry("escapes a percent sign in the name", "10.0.110.1:8080", "/bfb/os%rev.iso", "https://10.0.110.1:8080/bfb/os%25rev.iso"),
		Entry("keeps the slash separators of a nested name", "https://registry.example", "/bfb/a b/os.iso", "https://registry.example/bfb/a%20b/os.iso"),
	)
})
