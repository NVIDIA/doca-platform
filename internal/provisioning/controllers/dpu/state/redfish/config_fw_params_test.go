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

package redfish

import (
	"context"
	"errors"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rc "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	redfishmock "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/mock"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// failingRedfishProvider is a Redfish client provider that never returns a client.
type failingRedfishProvider struct{}

var _ rc.ClientProvider = &failingRedfishProvider{}

// AcquireForDevice always fails, as if the BMC client could not be created.
func (failingRedfishProvider) AcquireForDevice(context.Context, string, *provisioningv1.DPUDevice) (*rc.Client, error) {
	return nil, errors.New("no BMC client")
}

// RetireEndpoint does nothing: the provider holds no clients.
func (failingRedfishProvider) RetireEndpoint(string) {}

var _ = Describe("ConfigFWParameters", func() {
	const (
		defaultDPUName       = "dpu-config-fw-test"
		defaultDPUDeviceName = "dpu-device-config-fw-test"
	)

	var fakeNow time.Time

	BeforeEach(func() {
		fakeNow = time.Now().Truncate(time.Second)
		origNow := hostPrivilegeNow
		hostPrivilegeNow = func() time.Time { return fakeNow }
		DeferCleanup(func() {
			hostPrivilegeNow = origNow
		})
	})

	createMockRedfishServer := func(version redfishmock.DpuVersion) *redfishmock.RedfishMockServer {
		bmcVersion := "BF-24.10-17"
		if version == redfishmock.BF4 {
			bmcVersion = "BF-26.04"
		}
		server := redfishmock.NewRedfishMockServer(bmcVersion, "password")
		server.SetDpuVersion(version)
		server.Start()
		return server
	}

	createBMCAndMTLSSecrets := func(mockServer *redfishmock.RedfishMockServer, clientSecretName string) {
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "bmc-shared-password", Namespace: testNS.Name},
			Data:       map[string][]byte{"password": []byte("password")},
		})).To(Succeed())

		_, clientCrt, clientKey, _, _ := testutils.CreateMTLSCerts(mockServer.GetIPAddress())
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "dpf-provisioning-ca-secret", Namespace: testNS.Name},
			Data:       map[string][]byte{"tls.crt": mockServer.GetServerCertPEM()},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: clientSecretName, Namespace: testNS.Name},
			Data:       map[string][]byte{"tls.crt": clientCrt, "tls.key": clientKey},
		})).To(Succeed())
	}

	prepareDPUDevice := func(mockServer *redfishmock.RedfishMockServer, dpuType provisioningv1.DPUType) *provisioningv1.DPUDevice {
		dpuDevice := dpuDeviceObj(defaultDPUDeviceName)
		dpuDevice.Spec.BMCIP = ptr.To(mockServer.GetIPAddress())
		dpuDevice.Spec.BMCPort = ptr.To(uint32(mockServer.GetPort()))
		createObject(dpuDevice)

		patch := client.MergeFrom(dpuDevice.DeepCopy())
		dpuDevice.Status.BMCIP = dpuDevice.Spec.BMCIP
		dpuDevice.Status.BMCPort = dpuDevice.Spec.BMCPort
		dpuDevice.Status.DPUType = dpuType
		dpuDevice.Status.Conditions = []metav1.Condition{{
			Type:               string(provisioningv1.ConditionDpuDeviceReady),
			Status:             metav1.ConditionTrue,
			Reason:             "Ready",
			Message:            "DPUDevice is ready",
			LastTransitionTime: metav1.Now(),
			ObservedGeneration: dpuDevice.Generation,
		}}
		Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())
		return dpuDevice
	}

	prepareBF3Fixture := func() (*redfishmock.RedfishMockServer, *provisioningv1.DPU) {
		mockServer := createMockRedfishServer(redfishmock.BF3)
		createBMCAndMTLSSecrets(mockServer, "dpf-provisioning-redfish-client-secret")
		dpuDevice := prepareDPUDevice(mockServer, provisioningv1.DPUTypeBlueField3)
		createObject(dpuFlavorObj("dpu-flavor"))
		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = dpuDevice.Name
		dpu.Status.Phase = provisioningv1.DPUConfigFWParameters
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField3
		return mockServer, dpu
	}

	prepareBF4Fixture := func() (*redfishmock.RedfishMockServer, *provisioningv1.DPU) {
		mockServer := createMockRedfishServer(redfishmock.BF4)
		createBMCAndMTLSSecrets(mockServer, "dpf-provisioning-redfish-client-secret-bf4")
		dpuDevice := prepareDPUDevice(mockServer, provisioningv1.DPUTypeBlueField4)
		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = dpuDevice.Name
		dpu.Status.Phase = provisioningv1.DPUConfigFWParameters
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		return mockServer, dpu
	}

	It("should transition to DPUDeleting when DPU is being deleted", func() {
		now := metav1.Now()
		dpu := dpuObj(defaultDPUName)
		dpu.DeletionTimestamp = &now
		dpu.Status.Phase = provisioningv1.DPUConfigFWParameters
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4

		status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUDeleting))
	})

	It("should set host privilege to restricted for BF4 and advance to Firmware Update after verification delay", func() {
		mockServer, dpu := prepareBF4Fixture()
		defer mockServer.Stop()

		// First reconcile sends PATCH and waits 40s before verifying via GET.
		status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
		Expect(status.HostPrivilegeConfig).NotTo(BeNil())
		Expect(status.HostPrivilegeConfig.Attempts).To(Equal(int32(1)))
		Expect(status.HostPrivilegeConfig.LastPatchTime).NotTo(BeNil())
		Expect(status.HostPrivilegeConfig.LastPatchTime.Time).To(Equal(fakeNow))
		Expect(mockServer.GetHostPrivilegePatchCount()).To(Equal(1))
		Expect(mockServer.GetHostPrivilegeGetCount()).To(Equal(0))
		Expect(mockServer.GetHostPrivilegeMode()).To(Equal("Restricted"))
		_, cond := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(waitingForHostPrivilegeReason))

		// Within the 40s wait window, reconciles make no BMC calls.
		fakeNow = fakeNow.Add(hostPrivilegeVerifyDelay - time.Second)
		dpu.Status = status
		status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
		Expect(mockServer.GetHostPrivilegePatchCount()).To(Equal(1))
		Expect(mockServer.GetHostPrivilegeGetCount()).To(Equal(0))

		// Once 40s have elapsed, GET verifies Restricted and advances to Firmware Update.
		fakeNow = fakeNow.Add(time.Second)
		dpu.Status = status
		status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
		Expect(mockServer.GetHostPrivilegePatchCount()).To(Equal(1))
		Expect(mockServer.GetHostPrivilegeGetCount()).To(Equal(1))
		_, cond = cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
	})

	It("should report a failed BMC client on FWConfigured", func() {
		dpuDevice := dpuDeviceObj(defaultDPUDeviceName)
		createObject(dpuDevice)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = dpuDevice.Name
		dpu.Status.Phase = provisioningv1.DPUConfigFWParameters
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField3

		status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{
			Client:         k8sClient,
			RedfishClients: failingRedfishProvider{},
		})
		Expect(err).To(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
		Expect(status.Conditions).To(HaveLen(1))
		_, cond := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal("FailedToCreateClient"))
	})

	It("should clear a left-over Redfish task ID and PLDM update markers when advancing BF4 to Firmware Update", func() {
		mockServer, dpu := prepareBF4Fixture()
		defer mockServer.Stop()
		dpu.Status.RedfishTaskID = ptr.To("stale-task")
		cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), nil, "Submitting", "Submitting PLDM Firmware"))
		cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleArmShutdown.String(), nil, "ArmShutdown", "Arming DPU for shutdown"))
		cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleActivated.String(), nil, "Activated", "Activated Pending Bundle"))

		// The PATCH reconcile stays in the phase; the verify reconcile advances.
		status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
		fakeNow = fakeNow.Add(hostPrivilegeVerifyDelay)
		dpu.Status = status
		status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
		Expect(status.RedfishTaskID).To(BeNil(), "PLDM gate must not inherit a task ID from an earlier phase")
		Expect(status.Conditions).NotTo(ContainElement(HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String())),
			"a stale Submitted would skip the PLDM submit")
		Expect(status.Conditions).NotTo(ContainElement(HaveField("Type", provisioningv1.DPUCondFwBundleArmShutdown.String())))
		Expect(status.Conditions).NotTo(ContainElement(HaveField("Type", provisioningv1.DPUCondFwBundleActivated.String())),
			"a stale Activated would skip activating the new bundle")
	})

	It("should fail when BF4 host privilege endpoint returns error", func() {
		mockServer, dpu := prepareBF4Fixture()
		defer mockServer.Stop()
		mockServer.SetHostPrivilegeError(true)

		status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).To(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
		Expect(status.HostPrivilegeConfig).To(BeNil())
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFWConfigured.String()),
				HaveField("Reason", "FailedToSetHostPrivilege"),
			),
		))
	})

	It("re-creates the per-DPU agent RBAC while waiting for the agent to apply NVConfig", func() {
		createObject(dpuFlavorObj("dpu-flavor"))
		dpuDevice := dpuDeviceObj(defaultDPUDeviceName)
		createObject(dpuDevice)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = dpuDevice.Name
		createObject(dpu)
		dpu.Status.Phase = provisioningv1.DPUConfigFWParameters
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		dpu.Status.AgentStatus = &provisioningv1.AgentStatus{
			PreInstall: &provisioningv1.AgentPreInstallStatus{AgentReported: ptr.To(metav1.Now())},
		}

		// The DPUSet generation that owned the previous RBAC was deleted, so garbage
		// collection took the Role and RoleBinding with it.
		rbacKey := client.ObjectKey{Name: "da-" + dpu.Name, Namespace: testNS.Name}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, rbacKey, &rbacv1.Role{}))).To(BeTrue())

		status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
		Expect(k8sClient.Get(ctx, rbacKey, &rbacv1.Role{})).To(Succeed())
		Expect(k8sClient.Get(ctx, rbacKey, &rbacv1.RoleBinding{})).To(Succeed())
	})

	Context("BmcRShim poll (BF3)", func() {
		It("stays in ConfigFW with WaitingForBMCRShim when enable PATCH succeeds but flag is still false", func() {
			mockServer, dpu := prepareBF3Fixture()
			defer mockServer.Stop()

			status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
			_, cond := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(waitingForBMCRShimReason))
		})

		It("advances to PrepareBFB on a later reconcile once BmcRShimEnabled is true", func() {
			mockServer, dpu := prepareBF3Fixture()
			defer mockServer.Stop()

			status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))

			mockServer.SetBMCRShimEnabled(true)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUPrepareBFB))
			_, cond := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		})

		It("advances in the same reconcile when BmcRShimEnabled is already true", func() {
			mockServer, dpu := prepareBF3Fixture()
			defer mockServer.Stop()
			mockServer.SetBMCRShimEnabled(true)

			status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUPrepareBFB))
		})

		It("force-restarts the DPU Arm when PowerState is Paused and advances once it powers on", func() {
			mockServer, dpu := prepareBF3Fixture()
			defer mockServer.Stop()
			mockServer.SetSystemPowerState("Paused")
			mockServer.SetBMCRShimEnabled(true)

			status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
			Expect(mockServer.GetLastResetType()).To(Equal("ForceRestart"))
			_, cond := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWArmRestarted.String())
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))

			mockServer.SetSystemPowerState("")
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUPrepareBFB))
		})

		expireCond := func(dpu *provisioningv1.DPU, t provisioningv1.DPUConditionType, age time.Duration) {
			// SetDPUCondition always stamps LastTransitionTime with now, so expired
			// conditions have to be injected directly.
			dpu.Status.Conditions = append(dpu.Status.Conditions, metav1.Condition{
				Type:               t.String(),
				Status:             metav1.ConditionTrue,
				Reason:             t.String(),
				LastTransitionTime: metav1.NewTime(time.Now().Add(-age)),
			})
		}

		DescribeTable("clears a reported Arm power-on stall when the timeout changes", func(newTimeout time.Duration) {
			mockServer, dpu := prepareBF3Fixture()
			defer mockServer.Stop()
			mockServer.SetSystemPowerState("Paused")
			expireCond(dpu, provisioningv1.DPUCondFWArmRestarted, 2*time.Minute)
			ctrlCtx := &dutil.ControllerContext{
				Client:  k8sClient,
				Options: dutil.DPUOptions{BF3ArmPowerOnTimeout: time.Minute},
			}
			status, err := ConfigFWParameters(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			_, cond := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal(armPowerOnTimeoutReason))
			Expect(cond.Message).To(ContainSubstring("within 1m0s"))
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))

			dpu.Status = status
			ctrlCtx.Options.BF3ArmPowerOnTimeout = newTimeout
			status, err = ConfigFWParameters(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			_, stalled := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWBMCRShimStalled.String())
			Expect(stalled).To(BeNil())
			_, cond = cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("WaitingForDPUArmPowerOn"))
			Expect(mockServer.GetLastResetType()).To(BeEmpty())
		},
			Entry("extended beyond the elapsed wait", 10*time.Minute),
			Entry("disabled", time.Duration(0)),
		)

		DescribeTable("keeps waiting past five minutes", func(timeout time.Duration) {
			mockServer, dpu := prepareBF3Fixture()
			defer mockServer.Stop()
			mockServer.SetSystemPowerState("Paused")
			expireCond(dpu, provisioningv1.DPUCondFWArmRestarted, 6*time.Minute)
			status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{
				Client:  k8sClient,
				Options: dutil.DPUOptions{BF3ArmPowerOnTimeout: timeout},
			})
			Expect(err).NotTo(HaveOccurred())
			_, cond := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("WaitingForDPUArmPowerOn"))
			Expect(mockServer.GetLastResetType()).To(BeEmpty())
		},
			Entry("with a longer Arm power-on timeout", 10*time.Minute),
			Entry("with the Arm power-on timeout disabled", time.Duration(0)),
		)

		It("stalls without leaving the phase when the Arm does not power on within the timeout", func() {
			mockServer, dpu := prepareBF3Fixture()
			defer mockServer.Stop()
			mockServer.SetSystemPowerState("Paused")
			expireCond(dpu, provisioningv1.DPUCondFWArmRestarted, 2*dutil.DefaultBF3ArmPowerOnTimeout)
			expireCond(dpu, provisioningv1.DPUCondFWBMCRShimRequested, 2*bmcRShimWaitTimeout)

			status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{
				Client:  k8sClient,
				Options: dutil.DPUOptions{BF3ArmPowerOnTimeout: dutil.DefaultBF3ArmPowerOnTimeout},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
			_, cond := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal(armPowerOnTimeoutReason))
			_, requested := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWBMCRShimRequested.String())
			Expect(requested).To(BeNil(), "a powered-off Arm invalidates the earlier RShim request")
			_, stalled := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWBMCRShimStalled.String())
			Expect(stalled).NotTo(BeNil())
			Expect(stalled.Status).To(Equal(metav1.ConditionTrue))
		})

		It("reports LowPowerStandby after the restart timeout and recovers once the Arm is powered", func() {
			mockServer, dpu := prepareBF3Fixture()
			defer mockServer.Stop()
			mockServer.SetSystemPowerState("Paused")
			mockServer.SetOemLastState("LowPowerStandby")
			expireCond(dpu, provisioningv1.DPUCondFWArmRestarted, 2*dutil.DefaultBF3ArmPowerOnTimeout)

			recorder := record.NewFakeRecorder(10)
			ctrlCtx := &dutil.ControllerContext{
				Client:   k8sClient,
				Recorder: recorder,
				Options:  dutil.DPUOptions{BF3ArmPowerOnTimeout: dutil.DefaultBF3ArmPowerOnTimeout},
			}
			status, err := ConfigFWParameters(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
			Expect(mockServer.GetLastResetType()).To(BeEmpty(), "no second ForceRestart")
			Expect(recorder.Events).To(Receive(ContainSubstring(lowPowerStandbyReason)))
			_, cond := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
			Expect(cond.Reason).To(Equal(lowPowerStandbyReason))
			Expect(cond.Message).To(ContainSubstring("chassis power reset"))

			// Operator chassis reset: the Arm boots (still StandbyOffline, other boot state), then is On.
			mockServer.SetOemLastState("OSStart")
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
			Expect(mockServer.GetLastResetType()).To(BeEmpty())

			mockServer.SetSystemPowerState("")
			mockServer.SetBMCRShimEnabled(true)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUPrepareBFB))
			for _, t := range []provisioningv1.DPUConditionType{provisioningv1.DPUCondFWBMCRShimStalled, provisioningv1.DPUCondFWBMCRShimRequested, provisioningv1.DPUCondFWArmRestarted} {
				_, c := cutil.GetDPUCondition(&status, t.String())
				Expect(c).To(BeNil(), t.String())
			}
		})

		It("requests BMC RShim once and never re-sends it, even after a transient read failure", func() {
			mockServer, dpu := prepareBF3Fixture()
			defer mockServer.Stop()

			status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(mockServer.GetBMCRShimPatchCount()).To(Equal(1))

			mockServer.SetBMCRShimGetError(true)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).To(HaveOccurred())

			mockServer.SetBMCRShimGetError(false)
			dpu.Status = status
			_, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(mockServer.GetBMCRShimPatchCount()).To(Equal(1))
		})

		It("stalls a prolonged BMC RShim wait without re-sending, and advances once enabled", func() {
			mockServer, dpu := prepareBF3Fixture()
			defer mockServer.Stop()
			expireCond(dpu, provisioningv1.DPUCondFWBMCRShimRequested, 2*bmcRShimWaitTimeout)

			status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
			Expect(mockServer.GetBMCRShimPatchCount()).To(BeZero())
			_, cond := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
			Expect(cond.Reason).To(Equal(bmcRShimWaitTimeoutReason))
			_, stalled := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWBMCRShimStalled.String())
			Expect(stalled).NotTo(BeNil())

			mockServer.SetBMCRShimEnabled(true)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUPrepareBFB))
			_, stalled = cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWBMCRShimStalled.String())
			Expect(stalled).To(BeNil())
		})

		It("returns FailedToGetBMCRShim when GET Oem/Nvidia fails while waiting", func() {
			mockServer, dpu := prepareBF3Fixture()
			defer mockServer.Stop()

			status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))

			mockServer.SetBMCRShimGetError(true)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).To(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
			_, cond := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("FailedToGetBMCRShim"))
		})
	})

	Context("BF4 HostPrivilege verification and retry", func() {
		It("retries PATCH immediately after verification mismatch up to max retries and advances on the 3rd attempt", func() {
			mockServer, dpu := prepareBF4Fixture()
			defer mockServer.Stop()
			mockServer.SetHostPrivilegeIgnorePatchCount(2)

			// Attempt 1 PATCH returns 200 but does not take effect.
			status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
			Expect(status.HostPrivilegeConfig).NotTo(BeNil())
			Expect(status.HostPrivilegeConfig.Attempts).To(Equal(int32(1)))
			Expect(status.HostPrivilegeConfig.LastPatchTime.Time).To(Equal(fakeNow))
			Expect(mockServer.GetHostPrivilegePatchCount()).To(Equal(1))
			Expect(mockServer.GetHostPrivilegeGetCount()).To(Equal(0))

			// Verify 1 fails (mode still Privileged) -> immediately retries PATCH 2 in the same reconcile.
			fakeNow = fakeNow.Add(hostPrivilegeVerifyDelay)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
			Expect(status.HostPrivilegeConfig).NotTo(BeNil())
			Expect(status.HostPrivilegeConfig.Attempts).To(Equal(int32(2)))
			Expect(status.HostPrivilegeConfig.LastPatchTime).NotTo(BeNil())
			Expect(status.HostPrivilegeConfig.LastPatchTime.Time).To(Equal(fakeNow))
			Expect(mockServer.GetHostPrivilegePatchCount()).To(Equal(2))
			Expect(mockServer.GetHostPrivilegeGetCount()).To(Equal(1))
			_, cond := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal(waitingForHostPrivilegeReason))

			// Within the second 40s wait window, reconciles make zero BMC calls.
			fakeNow = fakeNow.Add(hostPrivilegeVerifyDelay - time.Second)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
			Expect(mockServer.GetHostPrivilegePatchCount()).To(Equal(2))
			Expect(mockServer.GetHostPrivilegeGetCount()).To(Equal(1))

			// Verify 2 fails -> immediately retries PATCH 3 (final allowed retry).
			fakeNow = fakeNow.Add(time.Second)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
			Expect(status.HostPrivilegeConfig).NotTo(BeNil())
			Expect(status.HostPrivilegeConfig.Attempts).To(Equal(int32(3)))
			Expect(status.HostPrivilegeConfig.LastPatchTime.Time).To(Equal(fakeNow))
			Expect(mockServer.GetHostPrivilegePatchCount()).To(Equal(3))
			Expect(mockServer.GetHostPrivilegeGetCount()).To(Equal(2))

			// Verify 3 succeeds -> advance to Firmware Update.
			fakeNow = fakeNow.Add(hostPrivilegeVerifyDelay)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
			Expect(mockServer.GetHostPrivilegePatchCount()).To(Equal(3))
			Expect(mockServer.GetHostPrivilegeGetCount()).To(Equal(3))
		})

		// Every pass through the phase must send its own PATCH: after an install the DPU agent
		// resets the host privilege NV parameters, so the pending mode reads Custom again. Retry
		// state left over from an earlier pass would be verified without a new PATCH and would
		// use up the retry budget across passes.
		It("starts every pass with a new PATCH and a full retry budget", func() {
			mockServer, dpu := prepareBF4Fixture()
			defer mockServer.Stop()

			for pass := 1; pass <= int(hostPrivilegeMaxRetries)+2; pass++ {
				mockServer.SetHostPrivilegeMode("Custom")
				dpu.Status.Phase = provisioningv1.DPUConfigFWParameters

				status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
				Expect(err).NotTo(HaveOccurred())
				Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
				Expect(status.HostPrivilegeConfig).NotTo(BeNil())
				Expect(status.HostPrivilegeConfig.Attempts).To(Equal(int32(1)))
				Expect(status.HostPrivilegeConfig.LastPatchTime.Time).To(Equal(fakeNow))
				Expect(mockServer.GetHostPrivilegePatchCount()).To(Equal(pass))

				fakeNow = fakeNow.Add(hostPrivilegeVerifyDelay)
				dpu.Status = status
				status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
				Expect(err).NotTo(HaveOccurred())
				Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
				Expect(status.HostPrivilegeConfig).To(BeNil())
				Expect(mockServer.GetHostPrivilegeGetCount()).To(Equal(pass))

				// The next pass comes much later than the verify delay.
				fakeNow = fakeNow.Add(time.Hour)
				dpu.Status = status
			}
		})

		It("transitions to DPUError when all 3 attempts fail verification", func() {
			mockServer, dpu := prepareBF4Fixture()
			defer mockServer.Stop()
			mockServer.SetHostPrivilegeIgnorePatchCount(3)

			// Attempt 1 PATCH.
			status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))

			// Verify 1 fails -> PATCH 2.
			fakeNow = fakeNow.Add(hostPrivilegeVerifyDelay)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))

			// Verify 2 fails -> PATCH 3.
			fakeNow = fakeNow.Add(hostPrivilegeVerifyDelay)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))

			// Verify 3 fails -> exhausted -> DPUError with nil error.
			fakeNow = fakeNow.Add(hostPrivilegeVerifyDelay)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUError))
			Expect(status.HostPrivilegeConfig).To(BeNil(), "a later pass must start with a full retry budget")
			Expect(mockServer.GetHostPrivilegePatchCount()).To(Equal(3))
			Expect(mockServer.GetHostPrivilegeGetCount()).To(Equal(3))
			_, cond := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("FailedToSetHostPrivilege"))
		})

		It("does not consume retry budget or add another 40s wait when verification GET fails", func() {
			mockServer, dpu := prepareBF4Fixture()
			defer mockServer.Stop()

			// Attempt 1 PATCH succeeds.
			initialPatchTime := fakeNow
			status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))

			// After 40s, GET returns 500.
			fakeNow = fakeNow.Add(hostPrivilegeVerifyDelay)
			mockServer.SetHostPrivilegeGetError(true)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).To(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
			Expect(status.HostPrivilegeConfig).NotTo(BeNil())
			Expect(status.HostPrivilegeConfig.Attempts).To(Equal(int32(1)))
			Expect(status.HostPrivilegeConfig.LastPatchTime).NotTo(BeNil())
			Expect(status.HostPrivilegeConfig.LastPatchTime.Time).To(Equal(initialPatchTime))
			Expect(mockServer.GetHostPrivilegePatchCount()).To(Equal(1))
			Expect(mockServer.GetHostPrivilegeGetCount()).To(Equal(1))
			_, cond := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("FailedToGetHostPrivilege"))

			// Once GET recovers, next reconcile immediately verifies without another 40s wait or re-PATCH.
			mockServer.SetHostPrivilegeGetError(false)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
			Expect(mockServer.GetHostPrivilegePatchCount()).To(Equal(1))
			Expect(mockServer.GetHostPrivilegeGetCount()).To(Equal(2))
		})

		It("does not consume retry budget when immediate retry PATCH fails", func() {
			mockServer, dpu := prepareBF4Fixture()
			defer mockServer.Stop()
			mockServer.SetHostPrivilegeIgnorePatchCount(1)

			// Attempt 1 PATCH returns 200 but does not take effect.
			initialPatchTime := fakeNow
			status, err := ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))

			// After 40s, GET returns Privileged and immediate retry PATCH returns 500.
			fakeNow = fakeNow.Add(hostPrivilegeVerifyDelay)
			mockServer.SetHostPrivilegeError(true)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).To(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
			Expect(status.HostPrivilegeConfig).NotTo(BeNil())
			Expect(status.HostPrivilegeConfig.Attempts).To(Equal(int32(1)))
			Expect(status.HostPrivilegeConfig.LastPatchTime).NotTo(BeNil())
			Expect(status.HostPrivilegeConfig.LastPatchTime.Time).To(Equal(initialPatchTime))
			Expect(mockServer.GetHostPrivilegePatchCount()).To(Equal(2))
			Expect(mockServer.GetHostPrivilegeGetCount()).To(Equal(1))
			_, cond := cutil.GetDPUCondition(&status, provisioningv1.DPUCondFWConfigured.String())
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("FailedToSetHostPrivilege"))

			// Once PATCH recovers, next reconcile re-verifies via GET and retries PATCH without another 40s wait.
			mockServer.SetHostPrivilegeError(false)
			dpu.Status = status
			status, err = ConfigFWParameters(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfigFWParameters))
			Expect(status.HostPrivilegeConfig).NotTo(BeNil())
			Expect(status.HostPrivilegeConfig.Attempts).To(Equal(int32(2)))
			Expect(status.HostPrivilegeConfig.LastPatchTime).NotTo(BeNil())
			Expect(status.HostPrivilegeConfig.LastPatchTime.Time).To(Equal(fakeNow))
			Expect(mockServer.GetHostPrivilegePatchCount()).To(Equal(3))
			Expect(mockServer.GetHostPrivilegeGetCount()).To(Equal(2))
		})
	})
})
