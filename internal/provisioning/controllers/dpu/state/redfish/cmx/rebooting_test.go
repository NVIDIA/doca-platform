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
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rc "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	redfishmock "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/mock"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Rebooting", func() {
	It("should ComputerSystem.Reset ForceRestart for a hostless CMX node", func() {
		mockServer := redfishmock.NewRedfishMockServer("BF-26.04", "password")
		mockServer.SetDpuVersion(redfishmock.CMX)
		mockServer.Start()
		DeferCleanup(mockServer.Stop)

		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bmc-shared-password",
				Namespace: testNS.Name,
			},
			Data: map[string][]byte{
				"password": []byte("password"),
			},
		})).To(Succeed())

		_, clientCrt, clientKey, _, _ := testutils.CreateMTLSCerts(mockServer.GetIPAddress())
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dpf-provisioning-ca-secret",
				Namespace: testNS.Name,
			},
			Data: map[string][]byte{
				"tls.crt": mockServer.GetServerCertPEM(),
			},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dpf-provisioning-redfish-client-secret",
				Namespace: testNS.Name,
			},
			Data: map[string][]byte{
				"tls.crt": clientCrt,
				"tls.key": clientKey,
			},
		})).To(Succeed())

		dpuDevice := dpuDeviceObj("dpu-device-cmx-reboot-test")
		dpuDevice.Spec.BMCIP = ptr.To(mockServer.GetIPAddress())
		dpuDevice.Spec.BMCPort = ptr.To(uint32(mockServer.GetPort()))
		createObject(dpuDevice)

		patch := client.MergeFrom(dpuDevice.DeepCopy())
		dpuDevice.Status.BMCIP = dpuDevice.Spec.BMCIP
		dpuDevice.Status.BMCPort = dpuDevice.Spec.BMCPort
		dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX
		Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())

		dpuNode := &provisioningv1.DPUNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dpu-node-cmx-reboot-test",
				Namespace: testNS.Name,
			},
			Spec: provisioningv1.DPUNodeSpec{
				NodeRebootMethod: &provisioningv1.NodeRebootMethod{
					None: &provisioningv1.None{},
				},
			},
		}
		createObject(dpuNode)

		method := provisioningv1.RebootMethodPowerCycle
		now := metav1.Now()
		dpu := cmxTestDPU(testNS.Name, dpuNode.Name)
		dpu.Spec.DPUDeviceName = dpuDevice.Name
		dpu.Status.Hostless = true
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX
		dpu.Status.Conditions = []metav1.Condition{
			{
				Type:               string(provisioningv1.DPUCondInterfaceInitialized),
				Status:             metav1.ConditionTrue,
				Reason:             "Initialized",
				LastTransitionTime: metav1.Now(),
			},
		}
		dpu.Status.RebootStatus = &provisioningv1.RebootStatus{
			Phase:              provisioningv1.RebootStatusPending,
			Method:             &method,
			Reason:             "RebootRequested",
			Message:            "hostless DPU reboot requested",
			LastTransitionTime: &now,
		}
		// The reconcile's copy is older than the API server, as if the agent restarted after the
		// cache was read. The baseline must come from the API server.
		cachedStartup := metav1.NewTime(time.Now().Add(-time.Minute))
		// The API server stores times at one-second precision, so the stored value is truncated too.
		agentStartup := metav1.NewTime(time.Now().Truncate(time.Second))
		dpu.Status.AgentStatus = &provisioningv1.AgentStatus{
			LastStartupTime: &cachedStartup,
		}
		storedDPU := dpuObj(dpu.Name)
		storedDPU.Spec.DPUDeviceName = dpu.Spec.DPUDeviceName
		storedDPU.Spec.DPUNodeName = dpu.Spec.DPUNodeName
		storedDPU.Status = *dpu.Status.DeepCopy()
		storedDPU.Status.AgentStatus = &provisioningv1.AgentStatus{
			LastStartupTime: &agentStartup,
		}
		createDPUWithStatus(storedDPU)

		ctrlCtx := &dutil.ControllerContext{
			Client: k8sClient,
			Options: dutil.DPUOptions{
				DPUInstallInterface: string(provisioningv1.InstallViaRedFish),
			},
		}

		status, err := Rebooting(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(mockServer.GetLastResetType()).To(Equal("ForceRestart"))
		Expect(status.RebootStatus).NotTo(BeNil())
		Expect(status.RebootStatus.Phase).To(Equal(provisioningv1.RebootStatusPending))
		Expect(status.RebootStatus.Reason).To(Equal(hostlessSystemResetTriggered))
		By("taking the agent startup the API server holds at the reset as the baseline")
		Expect(status.AgentLastStartupTime).NotTo(BeNil())
		Expect(status.AgentLastStartupTime.Equal(&agentStartup)).To(BeTrue())

		By("waiting for a fresh DPU agent startup once the node reports the OS running")
		mockServer.SetOemLastState(dpuOSRunningState)
		dpu.Status = status
		dpu.Status.AgentStatus = &provisioningv1.AgentStatus{LastStartupTime: &agentStartup}
		status, err = Rebooting(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(mockServer.GetLastResetType()).To(Equal("ForceRestart"))
		Expect(status.RebootStatus.Reason).To(Equal(hostlessRebootWaitingForAgent))
	})
})

var _ = Describe("hostlessOSRunning", func() {
	DescribeTable("reports whether the CMX BMC reports the OS as running",
		func(lastState, oemLastState string, expected bool) {
			system := &rc.SystemInfo{}
			system.BootProgress.LastState = lastState
			system.BootProgress.OemLastState = oemLastState
			Expect(hostlessOSRunning(system)).To(Equal(expected))
		},
		Entry("CMX OEM OsIsRunning", "OEM", dpuOSRunningState, true),
		Entry("CMX standard OSRunning", "OSRunning", "", true),
		Entry("CMX still booting", "SystemHardwareInitializationComplete", "", false),
	)
})

var _ = Describe("hostlessBootState", func() {
	DescribeTable("reports the boot state shown in the CMX reboot wait message",
		func(lastState, oemLastState, expected string) {
			system := &rc.SystemInfo{}
			system.BootProgress.LastState = lastState
			system.BootProgress.OemLastState = oemLastState
			Expect(hostlessBootState(system)).To(Equal(expected))
		},
		Entry("OEM state", "", "OsStarting", "OsStarting"),
		Entry("the OEM state wins when both are set", "OSStarting", "OsStarting", "OsStarting"),
		Entry("CMX standard state when the OEM state is empty", "OSStarting", "", "OSStarting"),
		Entry("no state reported", "", "", ""),
	)
})
