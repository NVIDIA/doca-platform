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

package redfish

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	rc "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	redfishmock "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/mock"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	testBFBFile     = "/bfb/dpf-operator-system-bfb-bundle.bfb"
	testBFCFGFile   = "/bfb/bfcfg/dpf-operator-system_dpu-config"
	testBFBRegistry = "10.0.110.1:8080"
)

// installingTestEnv bundles the boilerplate needed for the install-flow tests:
// mock Redfish server, BMC + mTLS secrets, DPUDevice with status, DPU CR, and
// the bfb-registry Service. Returned objects are leak-cleaned by AfterEach.
type installingTestEnv struct {
	mockServer *redfishmock.RedfishMockServer
	dpu        *provisioningv1.DPU
	dpuDevice  *provisioningv1.DPUDevice
	ctrlCtx    *dutil.ControllerContext
	prevPodNS  string
}

// setupInstallingEnv prepares the env for a single Installing test. The dpuName
// must be unique per test to avoid envtest namespace collisions across cases.
func setupInstallingEnv(dpuName string) *installingTestEnv {
	mockServer, err := redfishmock.CreateMockRedfishServer("BF-24.10", "password")
	Expect(err).NotTo(HaveOccurred())
	mockServer.SetNicMode("DpuMode")

	bmcSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bmc-shared-password", Namespace: testNS.Name},
		Data:       map[string][]byte{"password": []byte("password")},
	}
	Expect(k8sClient.Create(ctx, bmcSecret)).To(Succeed())

	_, clientCrt, clientKey, _, _ := testutils.CreateMTLSCerts(mockServer.GetIPAddress())
	caSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "dpf-provisioning-ca-secret", Namespace: testNS.Name},
		Data:       map[string][]byte{"tls.crt": mockServer.GetServerCertPEM()},
	}
	Expect(k8sClient.Create(ctx, caSecret)).To(Succeed())
	clientSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "dpf-provisioning-redfish-client-secret", Namespace: testNS.Name},
		Data:       map[string][]byte{"tls.crt": clientCrt, "tls.key": clientKey},
	}
	Expect(k8sClient.Create(ctx, clientSecret)).To(Succeed())

	dpuDevice := dpuDeviceObj(dpuName + "-device")
	dpuDevice.Spec.BMCIP = ptr.To(mockServer.GetIPAddress())
	dpuDevice.Spec.BMCPort = ptr.To(uint32(mockServer.GetPort()))
	createObject(dpuDevice)
	patch := client.MergeFrom(dpuDevice.DeepCopy())
	dpuDevice.Status.BMCIP = ptr.To(mockServer.GetIPAddress())
	dpuDevice.Status.BMCPort = ptr.To(uint32(mockServer.GetPort()))
	Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())

	dpu := dpuObj(dpuName)
	dpu.Spec.DPUDeviceName = dpuDevice.Name
	dpu.Status.Phase = provisioningv1.DPUOSInstalling
	dpu.Status.BFBFile = testBFBFile
	dpu.Status.BFCFGFile = testBFCFGFile
	taskID := "0"
	dpu.Status.RedfishTaskID = &taskID
	createObject(dpu)
	patch = client.MergeFrom(dpu.DeepCopy())
	dpu.Status.Phase = provisioningv1.DPUOSInstalling
	dpu.Status.RedfishTaskID = &taskID
	Expect(k8sClient.Status().Patch(ctx, dpu, patch)).To(Succeed())

	prevNS := os.Getenv("POD_NAMESPACE")
	Expect(os.Setenv("POD_NAMESPACE", testNS.Name)).To(Succeed())
	bfbRegistrySvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: bfbregistry.PodName, Namespace: testNS.Name},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{{Name: "http", Port: int32(bfbregistry.ContainerPort), TargetPort: intstr.FromInt32(bfbregistry.ContainerPort)}},
		},
	}
	Expect(k8sClient.Create(ctx, bfbRegistrySvc)).To(Succeed())

	return &installingTestEnv{
		mockServer: mockServer,
		dpu:        dpu,
		dpuDevice:  dpuDevice,
		ctrlCtx: &dutil.ControllerContext{
			Client:               k8sClient,
			Options:              dutil.DPUOptions{BFBRegistry: testBFBRegistry},
			DPUInProvisioningMap: dutil.NewDPUInProvisioningMap(10),
		},
		prevPodNS: prevNS,
	}
}

func (e *installingTestEnv) teardown() {
	if e.dpu != nil {
		clearInstallState(e.dpu.UID)
	}
	if e.mockServer != nil {
		e.mockServer.Stop()
	}
	_ = os.Setenv("POD_NAMESPACE", e.prevPodNS)
}

// seedInstallRetriesNearExhaustion leaves one attempt so the next failed
// OS install run transitions to DPUError.
func seedInstallRetriesNearExhaustion(dpuUID types.UID) {
	installRetryCounter.Store(dpuUID, int(dutil.DefaultOSInstallRetries)-1)
}

// atxLowSELEntry returns a synthetic SEL entry mimicking the documented BMC
// example for a 12V_ATX low-threshold event.
func atxLowSELEntry() rc.SELEntry {
	return rc.SELEntry{
		ID:          "1",
		Created:     "2026-04-29T10:00:00+00:00",
		Severity:    "Critical",
		Message:     "12V_ATX sensor crossed a warning low threshold going low. Reading=6.048000 Threshold=10.400000.",
		MessageID:   "OpenBMC.0.1.SensorThresholdWarningLowGoingLow",
		MessageArgs: []string{"12V_ATX", "6.048000", "10.400000"},
		Resolution:  "Check the sensor or subsystem for errors.",
	}
}

func pcieLowSELEntry() rc.SELEntry {
	return rc.SELEntry{
		ID:          "2",
		Created:     "2026-04-29T10:00:00+00:00",
		Severity:    "Critical",
		Message:     "12V_PCIe sensor crossed a warning low threshold going low.",
		MessageID:   "OpenBMC.0.1.SensorThresholdWarningLowGoingLow",
		MessageArgs: []string{"12V_PCIe", "5.0", "10.0"},
	}
}

var _ = Describe("Installing", func() {
	It("increments install retries safely from concurrent reconciles", func() {
		const workers = 25
		dpuUID := types.UID("concurrent-install-retries")
		clearInstallState(dpuUID)
		DeferCleanup(clearInstallState, dpuUID)

		var wg sync.WaitGroup
		results := make(chan int, workers)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results <- incrementInstallRetryCounter(dpuUID)
			}()
		}
		wg.Wait()
		close(results)

		seen := map[int]struct{}{}
		for result := range results {
			seen[result] = struct{}{}
		}
		Expect(seen).To(HaveLen(workers))
		for expected := 1; expected <= workers; expected++ {
			Expect(seen).To(HaveKey(expected))
		}
	})

	Context("restartOSInstallError", func() {
		It("marks wrapped errors as a failed OS install run and leaves plain errors alone", func() {
			base := errors.New("boom")

			restartErr := newRestartOSInstallError(base)
			Expect(isRestartOSInstallError(restartErr)).To(BeTrue())
			Expect(restartErr.Error()).To(Equal("boom"))
			Expect(errors.Is(restartErr, base)).To(BeTrue())

			plain := fmt.Errorf("plain: %w", base)
			Expect(isRestartOSInstallError(plain)).To(BeFalse())
			Expect(newRestartOSInstallError(nil)).To(Succeed())
		})
	})

	Context("concatBFBAndBFCFGPath", func() {
		It("should return the correct path", func() {
			registry := testBFBRegistry
			bfbFile := testBFBFile
			bfcfgFile := "/bfb/bfcfg/dpf-operator-system_dpu-node-mt25066004be-mt25066004be_ea091a0e-f0ae-4033-9db3-2ecf9a1dfe61"
			expected := testBFBRegistry + "/bfb/??dpf-operator-system-bfb-bundle.bfb,bfcfg/dpf-operator-system_dpu-node-mt25066004be-mt25066004be_ea091a0e-f0ae-4033-9db3-2ecf9a1dfe61?/bfb-to-install"

			Expect(concatBFBAndBFCFGPath(registry, bfbFile, bfcfgFile)).To(Equal(expected))
			Expect(concatBFBAndBFCFGPath("http://"+registry, bfbFile, bfcfgFile)).To(Equal(expected))
			Expect(concatBFBAndBFCFGPath("https://"+registry, bfbFile, bfcfgFile)).To(Equal(expected))
		})

		It("keeps a bracketed IPv6 registry host", func() {
			registry := "[fd00:10:110::10]:30443"
			bfcfgFile := "/bfb/bfcfg/dpu.cfg"
			expected := registry + "/bfb/??dpf-operator-system-bfb-bundle.bfb,bfcfg/dpu.cfg?/bfb-to-install"

			Expect(concatBFBAndBFCFGPath(registry, testBFBFile, bfcfgFile)).To(Equal(expected))
			Expect(concatBFBAndBFCFGPath("https://"+registry, testBFBFile, bfcfgFile)).To(Equal(expected))
		})
	})

	It("should submit and monitor BFB installation task", func() {
		By("prepare mock Redfish server")
		mockServer, err := redfishmock.CreateMockRedfishServer("BF-24.10", "password")
		mockServer.SetNicMode("DpuMode")
		Expect(err).NotTo(HaveOccurred())
		defer mockServer.Stop()

		By("create BMC credentials secret")
		bmcSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bmc-shared-password",
				Namespace: testNS.Name,
			},
			Data: map[string][]byte{
				"password": []byte("password"),
			},
		}
		Expect(k8sClient.Create(ctx, bmcSecret)).To(Succeed())

		By("create CA and client certificate secrets for mTLS")
		// Generate mTLS certificates for testing
		_, clientCrt, clientKey, _, _ := testutils.CreateMTLSCerts(mockServer.GetIPAddress())

		// Create CA certificate secret. The verified mTLS client validates the served cert, so the
		// CA secret must trust the cert the mock actually serves (its httptest leaf with the IP SAN).
		caSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dpf-provisioning-ca-secret",
				Namespace: testNS.Name,
			},
			Data: map[string][]byte{
				"tls.crt": mockServer.GetServerCertPEM(),
			},
		}
		Expect(k8sClient.Create(ctx, caSecret)).To(Succeed())

		// Create client certificate secret
		clientSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dpf-provisioning-redfish-client-secret",
				Namespace: testNS.Name,
			},
			Data: map[string][]byte{
				"tls.crt": clientCrt,
				"tls.key": clientKey,
			},
		}
		Expect(k8sClient.Create(ctx, clientSecret)).To(Succeed())

		By("prepare DPUDevice CR with Redfish BMC")
		dpuDevice := dpuDeviceObj("dpu-device-installing-test")
		dpuDevice.Spec.BMCIP = ptr.To(mockServer.GetIPAddress())
		dpuDevice.Spec.BMCPort = ptr.To(uint32(mockServer.GetPort()))
		createObject(dpuDevice)
		patch := client.MergeFrom(dpuDevice.DeepCopy())
		dpuDevice.Status.BMCIP = ptr.To(mockServer.GetIPAddress())
		dpuDevice.Status.BMCPort = ptr.To(uint32(mockServer.GetPort()))
		Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())

		By("prepare DPU CR in Installing phase")
		dpu := dpuObj("dpu-installing-test")
		dpu.Spec.DPUDeviceName = dpuDevice.Name
		dpu.Status.Phase = provisioningv1.DPUOSInstalling
		dpu.Status.BFBFile = testBFBFile
		dpu.Status.BFCFGFile = testBFCFGFile
		createObject(dpu)
		// Update the status separately
		patch = client.MergeFrom(dpu.DeepCopy())
		dpu.Status.Phase = provisioningv1.DPUOSInstalling
		Expect(k8sClient.Status().Patch(ctx, dpu, patch)).To(Succeed())

		By("set POD_NAMESPACE and create bfb-registry Service for getBFBRegistryAddress")
		prevNS := os.Getenv("POD_NAMESPACE")
		Expect(os.Setenv("POD_NAMESPACE", testNS.Name)).To(Succeed())
		defer func() { _ = os.Setenv("POD_NAMESPACE", prevNS) }()
		bfbRegistrySvc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      bfbregistry.PodName,
				Namespace: testNS.Name,
			},
			Spec: corev1.ServiceSpec{
				Type: corev1.ServiceTypeNodePort,
				Ports: []corev1.ServicePort{
					{Name: "http", Port: int32(bfbregistry.ContainerPort), TargetPort: intstr.FromInt32(bfbregistry.ContainerPort)},
				},
			},
		}
		Expect(k8sClient.Create(ctx, bfbRegistrySvc)).To(Succeed())

		By("Step 1: Call Installing to submit BFB install task")
		ctrlCtx := &dutil.ControllerContext{
			Client: k8sClient,
			Options: dutil.DPUOptions{
				BFBRegistry: "10.0.110.1",
			},
			DPUInProvisioningMap: dutil.NewDPUInProvisioningMap(10),
		}

		status, err := Installing(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
		Expect(status.RedfishTaskID).NotTo(BeNil())

		By("Step 2: Verify taskId was checkpointed on the API immediately after BMC accept")
		// checkpointRedfishTaskID patches status.redfishTaskId before returning; do not require
		// the caller to copy returned status first.
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dpu), dpu)).To(Succeed())
		Expect(dpu.Status.RedfishTaskID).NotTo(BeNil(), "taskId should already be on the API after InstallBFB accept")
		Expect(*dpu.Status.RedfishTaskID).To(Equal("0"))

		// Keep local object aligned for the progress poll step.
		patch = client.MergeFrom(dpu.DeepCopy())
		dpu.Status = status
		Expect(k8sClient.Status().Patch(ctx, dpu, patch)).To(Succeed())

		By("Step 3: Call Installing again to check progress")
		dpu.Status = status
		status, err = Installing(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))

		// Update DPU status with the returned status after task completion
		patch = client.MergeFrom(dpu.DeepCopy())
		dpu.Status = status
		Expect(k8sClient.Status().Patch(ctx, dpu, patch)).To(Succeed())

		By("Step 4: Verify BFB transfer condition is set to true")
		_, cond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))

		By("Step 5: Verify taskId is cleared from DPU Status after task completion")
		err = k8sClient.Get(ctx, client.ObjectKeyFromObject(dpu), dpu)
		Expect(err).NotTo(HaveOccurred())
		Expect(dpu.Status.RedfishTaskID).To(BeNil(), "taskId should be cleared from DPU after task completion")
	})

	It("should handle Exception task state during BFB installation", func() {
		By("prepare mock Redfish server")
		mockServer, err := redfishmock.CreateMockRedfishServer("BF-24.10", "password")
		mockServer.SetNicMode("DpuMode")
		Expect(err).NotTo(HaveOccurred())
		defer mockServer.Stop()

		By("create BMC credentials secret")
		bmcSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bmc-shared-password",
				Namespace: testNS.Name,
			},
			Data: map[string][]byte{
				"password": []byte("password"),
			},
		}
		Expect(k8sClient.Create(ctx, bmcSecret)).To(Succeed())

		By("create CA and client certificate secrets for mTLS")
		// Generate mTLS certificates for testing
		_, clientCrt, clientKey, _, _ := testutils.CreateMTLSCerts(mockServer.GetIPAddress())

		// Create CA certificate secret. The verified mTLS client validates the served cert, so the
		// CA secret must trust the cert the mock actually serves (its httptest leaf with the IP SAN).
		caSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dpf-provisioning-ca-secret",
				Namespace: testNS.Name,
			},
			Data: map[string][]byte{
				"tls.crt": mockServer.GetServerCertPEM(),
			},
		}
		Expect(k8sClient.Create(ctx, caSecret)).To(Succeed())

		// Create client certificate secret
		clientSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dpf-provisioning-redfish-client-secret",
				Namespace: testNS.Name,
			},
			Data: map[string][]byte{
				"tls.crt": clientCrt,
				"tls.key": clientKey,
			},
		}
		Expect(k8sClient.Create(ctx, clientSecret)).To(Succeed())

		By("prepare DPUDevice CR with Redfish BMC")
		dpuDevice := dpuDeviceObj("dpu-device-exception-test")
		dpuDevice.Spec.BMCIP = ptr.To(mockServer.GetIPAddress())
		dpuDevice.Spec.BMCPort = ptr.To(uint32(mockServer.GetPort()))
		createObject(dpuDevice)
		patch := client.MergeFrom(dpuDevice.DeepCopy())
		dpuDevice.Status.BMCIP = ptr.To(mockServer.GetIPAddress())
		dpuDevice.Status.BMCPort = ptr.To(uint32(mockServer.GetPort()))
		Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())

		By("prepare DPU CR in Installing phase with task ID")
		dpu := dpuObj("dpu-exception-test")
		dpu.Spec.DPUDeviceName = dpuDevice.Name
		dpu.Status.Phase = provisioningv1.DPUOSInstalling
		dpu.Status.BFBFile = testBFBFile
		dpu.Status.BFCFGFile = testBFCFGFile
		taskID := "0"
		dpu.Status.RedfishTaskID = &taskID
		createObject(dpu)
		// Update the status separately
		patch = client.MergeFrom(dpu.DeepCopy())
		dpu.Status.Phase = provisioningv1.DPUOSInstalling
		dpu.Status.RedfishTaskID = &taskID
		Expect(k8sClient.Status().Patch(ctx, dpu, patch)).To(Succeed())

		By("Configure mock server to return Exception task state and fail resubmit")
		mockServer.SetTaskState("Exception")
		mockServer.SetTaskMessages([]map[string]interface{}{
			{
				"Message":   "Installation failed due to network error",
				"MessageId": "Base.1.0.GeneralError",
				"Severity":  "Critical",
			},
		})
		mockServer.SetInstallBFBResponse(http.StatusInternalServerError, `{"error":"resubmit failed"}`)

		By("Call Installing to check progress and handle Exception")
		ctrlCtx := &dutil.ControllerContext{
			Client: k8sClient,
			Options: dutil.DPUOptions{
				BFBRegistry:             testBFBRegistry,
				BFBRegistryLoadBalancer: testBFBRegistry,
				OSInstallRetries:        2,
			},
			DPUInProvisioningMap: dutil.NewDPUInProvisioningMap(10),
		}
		defer clearInstallState(dpu.UID)

		status, err := Installing(ctx, dpu, ctrlCtx)
		Expect(isRestartOSInstallError(err)).To(BeTrue())

		By("Verify first failed install run stays in OS Installing for RequeueAfter")
		Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
		Expect(status.RedfishTaskID).To(BeNil())
		stored := &provisioningv1.DPU{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dpu), stored)).To(Succeed())
		Expect(stored.Status.RedfishTaskID).To(BeNil(), "the failed task id must be released on the API right away, so the retry can submit")
		_, cond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal("FailToInstall"))
		Expect(cond.Message).To(ContainSubstring("Exception state"))
		Expect(cond.Message).To(ContainSubstring("Installation failed due to network error"))

		By("Simulate controller requeue — second failed install run exhausts OSInstallRetries")
		dpu.Status = status
		status, err = Installing(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUError))
		_, cond = cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal("FailToInstall"))
	})

	Context("BFB installation via Redfish transient failures", func() {
		var (
			mockServer *redfishmock.RedfishMockServer
			dpuDevice  *provisioningv1.DPUDevice
			ctrlCtx    *dutil.ControllerContext
		)

		BeforeEach(func() {
			By("prepare mock Redfish server")
			var err error
			mockServer, err = redfishmock.CreateMockRedfishServer("BF-24.10", "password")
			Expect(err).NotTo(HaveOccurred())
			mockServer.SetNicMode("DpuMode")
			DeferCleanup(mockServer.Stop)

			By("create BMC credentials secret")
			bmcSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bmc-shared-password",
					Namespace: testNS.Name,
				},
				Data: map[string][]byte{
					"password": []byte("password"),
				},
			}
			Expect(k8sClient.Create(ctx, bmcSecret)).To(Succeed())

			By("create CA and client certificate secrets for mTLS")
			_, clientCrt, clientKey, _, _ := testutils.CreateMTLSCerts(mockServer.GetIPAddress())
			caSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpf-provisioning-ca-secret",
					Namespace: testNS.Name,
				},
				Data: map[string][]byte{
					"tls.crt": mockServer.GetServerCertPEM(),
				},
			}
			Expect(k8sClient.Create(ctx, caSecret)).To(Succeed())
			clientSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpf-provisioning-redfish-client-secret",
					Namespace: testNS.Name,
				},
				Data: map[string][]byte{
					"tls.crt": clientCrt,
					"tls.key": clientKey,
				},
			}
			Expect(k8sClient.Create(ctx, clientSecret)).To(Succeed())

			By("prepare DPUDevice CR with Redfish BMC")
			dpuDevice = dpuDeviceObj("dpu-device-transient-test")
			dpuDevice.Spec.BMCIP = ptr.To(mockServer.GetIPAddress())
			dpuDevice.Spec.BMCPort = ptr.To(uint32(mockServer.GetPort()))
			createObject(dpuDevice)
			patch := client.MergeFrom(dpuDevice.DeepCopy())
			dpuDevice.Status.BMCIP = ptr.To(mockServer.GetIPAddress())
			dpuDevice.Status.BMCPort = ptr.To(uint32(mockServer.GetPort()))
			Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())

			ctrlCtx = &dutil.ControllerContext{
				Client: k8sClient,
				Options: dutil.DPUOptions{
					BFBRegistry: "10.0.110.1",
				},
				DPUInProvisioningMap: dutil.NewDPUInProvisioningMap(10),
			}
		})

		It("should stay in OSInstalling when Redfish returns 400 'Another update is in progress' and succeed after the concurrent update completes", func() {
			mockServer.SetConcurrentUpdateBusy(2)

			By("prepare DPU CR in Installing phase")
			dpu := dpuObj("dpu-concurrent-update-test")
			dpu.Spec.DPUDeviceName = dpuDevice.Name
			dpu.Status.Phase = provisioningv1.DPUOSInstalling
			dpu.Status.BFBFile = testBFBFile
			dpu.Status.BFCFGFile = testBFCFGFile
			createObject(dpu)
			patch := client.MergeFrom(dpu.DeepCopy())
			dpu.Status.Phase = provisioningv1.DPUOSInstalling
			Expect(k8sClient.Status().Patch(ctx, dpu, patch)).To(Succeed())

			By("set POD_NAMESPACE and create bfb-registry Service for getBFBRegistryAddress")
			prevNS := os.Getenv("POD_NAMESPACE")
			Expect(os.Setenv("POD_NAMESPACE", testNS.Name)).To(Succeed())
			defer func() { _ = os.Setenv("POD_NAMESPACE", prevNS) }()
			bfbRegistrySvc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bfbregistry.PodName,
					Namespace: testNS.Name,
				},
				Spec: corev1.ServiceSpec{
					Type: corev1.ServiceTypeNodePort,
					Ports: []corev1.ServicePort{
						{Name: "http", Port: int32(bfbregistry.ContainerPort), TargetPort: intstr.FromInt32(bfbregistry.ContainerPort)},
					},
				},
			}
			Expect(k8sClient.Create(ctx, bfbRegistrySvc)).To(Succeed())

			By("Step 1: First call — mock returns HTTP 400 'Another update is in progress'")
			status, err := Installing(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling),
				"DPU should remain in OSInstalling, not transition to DPUError")
			Expect(status.RedfishTaskID).To(BeNil(),
				"No task should be created when a concurrent update blocks the request")
			Expect(mockServer.GetConcurrentUpdateBusyServed()).To(Equal(1),
				"Mock should have served exactly one HTTP 400 busy response")

			By("Step 2: Verify no BFBTransferred error condition was set")
			_, cond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
			if cond != nil {
				Expect(cond.Reason).NotTo(Equal("FailToInstall"),
					"BFBTransferred condition should not indicate a terminal failure")
			}

			By("Step 3: Second call — mock still returns busy (remaining=1)")
			status, err = Installing(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(mockServer.GetConcurrentUpdateBusyServed()).To(Equal(2),
				"Mock should have served two HTTP 400 busy responses total")

			By("Step 4: Third call — concurrent update finished, install proceeds normally")
			status, err = Installing(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
			Expect(status.RedfishTaskID).NotTo(BeNil(),
				"A Redfish task should be created once the concurrent update clears")
			Expect(*status.RedfishTaskID).To(Equal("0"))
			Expect(mockServer.GetConcurrentUpdateBusyServed()).To(Equal(2),
				"No additional busy responses should have been served on the successful call")

			By("Step 5: Fourth call — check task progress completes")
			patch = client.MergeFrom(dpu.DeepCopy())
			dpu.Status = status
			Expect(k8sClient.Status().Patch(ctx, dpu, patch)).To(Succeed())

			dpu.Status = status
			status, err = Installing(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))

			_, cond = cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue),
				"BFB transfer should complete successfully after the concurrent update clears")
		})

		It("should stay in OSInstalling when CheckTaskProgress returns error and recover when BMC is reachable again", func() {
			By("prepare DPU CR in Installing phase with an active task (BFB transfer in progress)")
			dpu := dpuObj("dpu-taskprogress-error-test")
			dpu.Spec.DPUDeviceName = dpuDevice.Name
			dpu.Status.Phase = provisioningv1.DPUOSInstalling
			dpu.Status.BFBFile = testBFBFile
			dpu.Status.BFCFGFile = testBFCFGFile
			taskID := "0"
			dpu.Status.RedfishTaskID = &taskID
			createObject(dpu)
			patch := client.MergeFrom(dpu.DeepCopy())
			dpu.Status.Phase = provisioningv1.DPUOSInstalling
			dpu.Status.RedfishTaskID = &taskID
			Expect(k8sClient.Status().Patch(ctx, dpu, patch)).To(Succeed())

			By("Step 1: Simulate BMC task progress endpoint failure")
			mockServer.SetTaskProgressError(true)
			status, err := Installing(ctx, dpu, ctrlCtx)
			Expect(err).To(HaveOccurred(), "should return error to trigger controller-runtime requeue")
			Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling),
				"DPU should stay in OSInstalling, not transition to DPUError")
			Expect(status.RedfishTaskID).NotTo(BeNil(),
				"Task ID should be preserved so progress can be checked on next reconcile")
			_, failCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
			Expect(failCond).NotTo(BeNil())
			Expect(failCond.Reason).To(Equal("FailToCheckProgress"))

			By("Step 2: Restore BMC task progress endpoint")
			mockServer.SetTaskProgressError(false)

			By("Step 3: Call Installing again — CheckTaskProgress succeeds, BFB transfer completes")
			dpu.Status = status
			status, err = Installing(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
			_, transferCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
			Expect(transferCond).NotTo(BeNil())
			Expect(transferCond.Status).To(Equal(metav1.ConditionTrue),
				"BFB transfer should complete after BMC recovers")
		})
	})

	Context("error-message enrichment", func() {
		It("HTTP 404 from CheckTaskProgress + SEL has 12V_ATX low: classified hint, taskID, rail hint, no DPUError", func() {
			env := setupInstallingEnv("dpu-404-test")
			defer env.teardown()
			env.mockServer.SetTaskHTTPResponse(http.StatusNotFound, `{"error":"task gone"}`)
			env.mockServer.SetSELEntries([]rc.SELEntry{atxLowSELEntry()})

			status, err := Installing(ctx, env.dpu, env.ctrlCtx)
			Expect(err).To(HaveOccurred()) // non-200 returns err so the controller retries
			Expect(status.Phase).NotTo(Equal(provisioningv1.DPUError))

			_, cond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("FailToCheckProgress"))
			// Backward-compat: the historical "is not OK" prefix must still be present.
			Expect(cond.Message).To(ContainSubstring("is not OK"))
			Expect(cond.Message).To(ContainSubstring("404"))
			Expect(cond.Message).To(ContainSubstring("taskID=0"))
			Expect(cond.Message).To(ContainSubstring("Redfish task no longer exists on the BMC"))
			// Rail hint comes from the best-effort SEL probe (404 triggers ShouldProbeRails).
			Expect(cond.Message).To(ContainSubstring("12V_ATX low"))
			Expect(cond.Message).To(ContainSubstring("check power cable"))
		})

		It("dpu-agent reports startup after the BFB install task was dropped by a BMC reboot: treats BFB as transferred and hands off to DPUConfig", func() {
			env := setupInstallingEnv("dpu-404-agent-recovers-test")
			defer env.teardown()
			env.dpu.Status.DPUType = provisioningv1.DPUTypeBlueField3
			env.mockServer.SetTaskHTTPResponse(http.StatusNotFound, `{"error":"task gone"}`)

			By("Step 1: no AgentStatus yet -> CheckTaskProgress 404 is a plain error, phase stays OSInstalling")
			status, err := Installing(ctx, env.dpu, env.ctrlCtx)
			Expect(err).To(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
			Expect(status.RedfishTaskID).NotTo(BeNil())

			_, failCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
			Expect(failCond).NotTo(BeNil())
			Expect(failCond.Reason).To(Equal("FailToCheckProgress"))

			By("Step 2: dpu-agent reports startup -> BFBTransferred is treated as done and Installing hands off to DPUConfig")
			env.dpu.Status = status
			now := metav1.Now()
			env.dpu.Status.AgentStatus = &provisioningv1.AgentStatus{LastStartupTime: &now}

			status, err = Installing(ctx, env.dpu, env.ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfig))
			Expect(status.RedfishTaskID).To(BeNil())

			_, bfbCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
			Expect(bfbCond).NotTo(BeNil())
			Expect(bfbCond.Status).To(Equal(metav1.ConditionTrue))
			Expect(bfbCond.Reason).To(Equal("BFBTransferred"))

			_, osCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondOSInstalled))
			Expect(osCond).NotTo(BeNil())
			Expect(osCond.Status).To(Equal(metav1.ConditionTrue))
			Expect(osCond.Reason).To(Equal("OsInstalled"))
		})

		It("HTTP 404 from InstallBFB submit surfaces the BMC message in the condition (rshim not owned by BMC)", func() {
			env := setupInstallingEnv("dpu-installbfb-404-test")
			defer env.teardown()

			// Submit path: no Redfish task created yet.
			env.dpu.Status.RedfishTaskID = nil
			syncStatusToAPI(env.dpu)
			// Use the load-balancer override so getBFBRegistryAddress returns
			// directly, keeping this test focused on the submit failure path.
			env.ctrlCtx.Options.BFBRegistryLoadBalancer = testBFBRegistry
			seedInstallRetriesNearExhaustion(env.dpu.UID)

			// Real BMC error envelope seen when rshim is not owned by the BMC.
			body := `{
  "error": {
    "@Message.ExtendedInfo": [
      {
        "@odata.type": "#Message.v1_1_1.Message",
        "Message": "The requested resource of type Targets named '/dev/rshim0/boot' was not found.",
        "MessageArgs": ["Targets", "/dev/rshim0/boot"],
        "MessageId": "Base.1.18.1.ResourceNotFound",
        "MessageSeverity": "Critical",
        "Resolution": "Provide a valid resource identifier and resubmit the request."
      }
    ],
    "code": "Base.1.18.1.ResourceNotFound",
    "message": "The requested resource of type Targets named '/dev/rshim0/boot' was not found."
  }
}`
			env.mockServer.SetInstallBFBResponse(http.StatusNotFound, body)

			status, err := Installing(ctx, env.dpu, env.ctrlCtx)
			// Submit failure transitions to Error and returns nil so the next
			// reconcile is driven by the UPDATE event, not a retry.
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUError))

			_, cond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("FailToInstall"))
			// Backward-compat: the historical "get status: <status>" prefix is kept.
			Expect(cond.Message).To(ContainSubstring("get status: 404"))
			// The Redfish error envelope is translated: the BMC's own message,
			// MessageId, and Resolution now reach the condition (previously only
			// in the log), so the actual cause is visible to the operator.
			Expect(cond.Message).To(ContainSubstring("The requested resource of type Targets named '/dev/rshim0/boot' was not found."))
			Expect(cond.Message).To(ContainSubstring("(Base.1.18.1.ResourceNotFound)"))
			Expect(cond.Message).To(ContainSubstring("BMC Resolution: Provide a valid resource identifier and resubmit the request."))
			// The translated form replaces the raw body dump.
			Expect(cond.Message).NotTo(ContainSubstring("body:"))
		})

		It("valid-JSON non-Redfish body from InstallBFB submit falls back to the raw (truncated) body", func() {
			env := setupInstallingEnv("dpu-installbfb-rawbody-test")
			defer env.teardown()

			env.dpu.Status.RedfishTaskID = nil
			syncStatusToAPI(env.dpu)
			env.ctrlCtx.Options.BFBRegistryLoadBalancer = testBFBRegistry
			seedInstallRetriesNearExhaustion(env.dpu.UID)

			// Valid JSON, but not a Redfish error envelope. It decodes cleanly in
			// do[TaskInfo] (so we reach buildInstallBFBError), yet rc.ErrorMessages
			// finds no error.message/@Message.ExtendedInfo, so we fall back to the body.
			env.mockServer.SetInstallBFBResponse(http.StatusInternalServerError, `{"unexpected":"payload"}`)

			status, err := Installing(ctx, env.dpu, env.ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUError))

			_, cond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("FailToInstall"))
			Expect(cond.Message).To(ContainSubstring("get status: 500"))
			Expect(cond.Message).To(ContainSubstring(`body: {"unexpected":"payload"}`))
		})

		It("HTTP 500 + SEL has 12V_PCIe low: rail hint is appended; phase unchanged", func() {
			env := setupInstallingEnv("dpu-500-sel-test")
			defer env.teardown()
			env.mockServer.SetTaskHTTPResponse(http.StatusInternalServerError, `{"error":"boom"}`)
			env.mockServer.SetSELEntries([]rc.SELEntry{pcieLowSELEntry()})

			status, err := Installing(ctx, env.dpu, env.ctrlCtx)
			Expect(err).To(HaveOccurred())
			Expect(status.Phase).NotTo(Equal(provisioningv1.DPUError))

			_, cond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("FailToCheckProgress"))
			Expect(cond.Message).To(ContainSubstring("is not OK"))
			Expect(cond.Message).To(ContainSubstring("500"))
			Expect(cond.Message).To(ContainSubstring("12V_PCIe low"))
		})

		It("Exception state with documented MessageId (Update.1.0.TransferFailed): hint + Resolution surfaced", func() {
			env := setupInstallingEnv("dpu-exception-translated-test")
			defer env.teardown()
			env.mockServer.SetTaskState("Exception")
			env.mockServer.SetTaskMessages([]map[string]interface{}{
				{
					"Message":    "Transfer of image failed.",
					"MessageId":  "Update.1.0.TransferFailed",
					"Resolution": "Check the network and retry.",
					"Severity":   "Critical",
				},
			})

			// Inspect the restart-OS-install Exception path directly so enrichment
			// is not overwritten by a subsequent OSInstallRetries resubmit failure.
			status, err := submitAndMonitorBfbInstallTask(ctx, env.dpu, env.ctrlCtx, env.dpuDevice)
			Expect(isRestartOSInstallError(err)).To(BeTrue())
			Expect(status.Phase).NotTo(Equal(provisioningv1.DPUError))

			_, cond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("FailToInstall"))
			Expect(cond.Message).To(ContainSubstring("is in Exception state")) // backward-compat prefix
			Expect(cond.Message).To(ContainSubstring("BMC failed to fetch the BFB image"))
			Expect(cond.Message).To(ContainSubstring("MessageId=Update.1.0.TransferFailed"))
			Expect(cond.Message).To(ContainSubstring("BMC Resolution: Check the network and retry."))
		})

		It("marks BFB transferred when the task finished after a client failure replaced the in-flight condition", func() {
			env := setupInstallingEnv("dpu-bfb-client-failure-done")
			defer env.teardown()

			By("the API holds the running task, but its condition says the client could not be created")
			cutil.SetDPUCondition(&env.dpu.Status, cutil.NewCondition(string(provisioningv1.DPUCondBFBTransferred),
				errors.New("client failed"), "FailedToCreateClient", "client failed"))
			syncStatusToAPI(env.dpu)

			status, err := submitAndMonitorBfbInstallTask(ctx, env.dpu, env.ctrlCtx, env.dpuDevice)
			Expect(err).NotTo(HaveOccurred())
			_, cond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue), "a finished BFB task must not be treated as foreign")
			Expect(status.RedfishTaskID).To(BeNil())
		})

		It("does not submit the BFB again when the cached DPU predates the recorded task", func() {
			env := setupInstallingEnv("dpu-bfb-stale-cache")
			defer env.teardown()
			env.ctrlCtx.Options.BFBRegistryLoadBalancer = testBFBRegistry

			By("the API holds the recorded task")
			cutil.SetDPUCondition(&env.dpu.Status, inFlightCondition(provisioningv1.DPUCondBFBTransferred, "0"))
			syncStatusToAPI(env.dpu)

			By("the cached DPU still shows an empty slot")
			cached := env.dpu.DeepCopy()
			cached.Status.RedfishTaskID = nil
			cached.Status.Conditions = nil
			before := env.mockServer.GetSimpleUpdatePOSTs()
			_, err := submitAndMonitorBfbInstallTask(ctx, cached, env.ctrlCtx, env.dpuDevice)
			Expect(err).NotTo(HaveOccurred())
			Expect(env.mockServer.GetSimpleUpdatePOSTs()).To(Equal(before), "the BFB must not be submitted twice")
		})

		It("Exception state with unknown MessageId + SEL has 12V_PCIe low: raw body kept, rail hint appended", func() {
			env := setupInstallingEnv("dpu-exception-unknown-sel-test")
			defer env.teardown()
			env.mockServer.SetTaskState("Exception")
			env.mockServer.SetTaskMessages([]map[string]interface{}{
				{
					"Message":   "Some unknown problem",
					"MessageId": "Vendor.1.0.SomethingNew",
					"Severity":  "Critical",
				},
			})
			env.mockServer.SetSELEntries([]rc.SELEntry{pcieLowSELEntry()})

			status, err := submitAndMonitorBfbInstallTask(ctx, env.dpu, env.ctrlCtx, env.dpuDevice)
			Expect(isRestartOSInstallError(err)).To(BeTrue())
			Expect(status.Phase).NotTo(Equal(provisioningv1.DPUError))

			_, cond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondBFBTransferred))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("FailToInstall"))
			Expect(cond.Message).To(ContainSubstring("is in Exception state"))
			// Unknown MessageId path keeps the raw messages dump (no regression).
			Expect(cond.Message).To(ContainSubstring("Some unknown problem"))
			Expect(cond.Message).To(ContainSubstring("12V_PCIe low"))
		})

		It("OSInstallTimeout + SEL has 12V_ATX low: timeout message is enriched", func() {
			env := setupInstallingEnv("dpu-timeout-sel-test")
			defer env.teardown()
			env.mockServer.SetSELEntries([]rc.SELEntry{atxLowSELEntry()})

			// Force timeout: backdate the BFBPrepared condition past the configured limit.
			patch := client.MergeFrom(env.dpu.DeepCopy())
			env.dpu.Status.Conditions = []metav1.Condition{
				{
					Type:               string(provisioningv1.DPUCondBFBPrepared),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Time{Time: time.Now().Add(-50 * time.Minute)},
					Reason:             "Prepared",
				},
			}
			Expect(k8sClient.Status().Patch(ctx, env.dpu, patch)).To(Succeed())
			env.ctrlCtx.Options.OSInstallTimeout = 45 * time.Minute

			status, err := Installing(ctx, env.dpu, env.ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUError))

			_, cond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondOSInstalled))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("InstallationTimeout"))
			Expect(cond.Message).To(ContainSubstring("OS installation timeout exceeded"))
			Expect(cond.Message).To(ContainSubstring("12V_ATX low"))
		})
	})

	Context("BlueField 4 OS installation via installOsBf4", func() {
		const (
			bf4DPUName       = "dpu-bf4-installing-test"
			bf4DPUDeviceName = "dpu-device-bf4-installing-test"
			bf4SoftwareName  = "bf4-software-installing-test"
			testOsIso        = "bfb/os/dpf-operator-system.iso"
		)

		createBF4InstallingMockServer := func() *redfishmock.RedfishMockServer {
			server := redfishmock.NewRedfishMockServer("BF-26.04", "password")
			server.SetDpuVersion(redfishmock.BF4)
			server.SetNicMode("DpuMode")
			server.Start()
			return server
		}

		createBF4InstallingSecrets := func(mockServer *redfishmock.RedfishMockServer) {
			bmcSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "bmc-shared-password", Namespace: testNS.Name},
				Data:       map[string][]byte{"password": []byte("password")},
			}
			Expect(k8sClient.Create(ctx, bmcSecret)).To(Succeed())

			_, clientCrt, clientKey, _, _ := testutils.CreateMTLSCerts(mockServer.GetIPAddress())
			caSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "dpf-provisioning-ca-secret", Namespace: testNS.Name},
				Data:       map[string][]byte{"tls.crt": mockServer.GetServerCertPEM()},
			}
			Expect(k8sClient.Create(ctx, caSecret)).To(Succeed())
			clientSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "dpf-provisioning-redfish-client-secret-bf4", Namespace: testNS.Name},
				Data:       map[string][]byte{"tls.crt": clientCrt, "tls.key": clientKey},
			}
			Expect(k8sClient.Create(ctx, clientSecret)).To(Succeed())
		}

		// psid, when set, is the device PSID whose bundle the post-reboot check compares.
		// The mock's ARM install handler reports 24.10-17 for every inventory member.
		createReadyBlueFieldSoftware := func(psid string) {
			spec := provisioningv1.BlueFieldSpec{
				OsIso: "https://test.com/" + testOsIso,
			}
			if psid != "" {
				spec.PldmFwBundle = map[string]string{psid: "https://test.com/fw.fwpkg"}
			}
			bfs := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{Name: bf4SoftwareName, Namespace: testNS.Name},
				Spec:       spec,
			}
			createObject(bfs)
			patch := client.MergeFrom(bfs.DeepCopy())
			bfs.Status.Phase = provisioningv1.BlueFieldSoftwareReady
			bfs.Status.DownloadedComponents = provisioningv1.DownloadedComponents{
				OsIso: testOsIso,
			}
			if psid != "" {
				const mockFW = "24.10-17"
				bfs.Status.Versions = &provisioningv1.BluefieldSoftwareVersions{
					BluefieldSoftwareVersions: map[string]provisioningv1.BluefieldDeviceVersions{
						psid: {
							BMCVersion:     mockFW,
							BMCErotVersion: mockFW,
							SBIOSVersion:   mockFW,
							BFNicFwVersion: mockFW,
						},
					},
				}
			}
			Expect(k8sClient.Status().Patch(ctx, bfs, patch)).To(Succeed())
		}

		// prepareBF4Install creates a BF4 DPU in OS Installing with everything installOsBf4 needs.
		// psid, when set, is recorded on the DPUDevice and used for the bundle versions. The returned
		// cleanup stops the mock and restores POD_NAMESPACE.
		prepareBF4Install := func(psid string) (*redfishmock.RedfishMockServer, *provisioningv1.DPU, *dutil.ControllerContext, func()) {
			mockServer := createBF4InstallingMockServer()

			createBF4InstallingSecrets(mockServer)
			createReadyBlueFieldSoftware(psid)

			dpuDevice := dpuDeviceObj(bf4DPUDeviceName)
			dpuDevice.Spec.BMCIP = ptr.To(mockServer.GetIPAddress())
			dpuDevice.Spec.BMCPort = ptr.To(uint32(mockServer.GetPort()))
			createObject(dpuDevice)
			patch := client.MergeFrom(dpuDevice.DeepCopy())
			dpuDevice.Status.BMCIP = dpuDevice.Spec.BMCIP
			dpuDevice.Status.BMCPort = dpuDevice.Spec.BMCPort
			dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField4
			if psid != "" {
				dpuDevice.Status.PSID = ptr.To(psid)
			}
			Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())

			dpu := dpuObj(bf4DPUName)
			dpu.Spec.DPUDeviceName = dpuDevice.Name
			dpu.Spec.BFB = nil
			dpu.Spec.BlueFieldSoftware = ptr.To(bf4SoftwareName)
			dpu.Status.Phase = provisioningv1.DPUOSInstalling
			dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
			dpu.Status.BFCFGFile = testBFCFGFile
			createObject(dpu)
			patch = client.MergeFrom(dpu.DeepCopy())
			dpu.Status.Phase = provisioningv1.DPUOSInstalling
			dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
			dpu.Status.BFCFGFile = testBFCFGFile
			Expect(k8sClient.Status().Patch(ctx, dpu, patch)).To(Succeed())

			prevNS := os.Getenv("POD_NAMESPACE")
			Expect(os.Setenv("POD_NAMESPACE", testNS.Name)).To(Succeed())
			bfbRegistrySvc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: bfbregistry.PodName, Namespace: testNS.Name},
				Spec: corev1.ServiceSpec{
					Type:  corev1.ServiceTypeNodePort,
					Ports: []corev1.ServicePort{{Name: "http", Port: int32(bfbregistry.ContainerPort), TargetPort: intstr.FromInt32(bfbregistry.ContainerPort)}},
				},
			}
			Expect(k8sClient.Create(ctx, bfbRegistrySvc)).To(Succeed())

			ctrlCtx := &dutil.ControllerContext{
				Client:               k8sClient,
				Options:              dutil.DPUOptions{BFBRegistry: "10.0.110.1"},
				DPUInProvisioningMap: dutil.NewDPUInProvisioningMap(10),
			}
			cleanup := func() {
				mockServer.Stop()
				_ = os.Setenv("POD_NAMESPACE", prevNS)
			}
			return mockServer, dpu, ctrlCtx, cleanup
		}

		// installOsBf4 enters Rebooting only when FwBundleActivated is true (firmware was
		// activated during FwUpdate). Otherwise it resets the chassis and stays in OS Installing.
		runBF4VirtualMediaInstall := func(fwActivated bool) {
			psid := ""
			if fwActivated {
				psid = redfishmock.DpuPSID74
			}
			_, dpu, ctrlCtx, cleanup := prepareBF4Install(psid)
			defer cleanup()

			By("Step 1: submit ISO install task")
			status, err := Installing(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
			Expect(status.RedfishTaskID).NotTo(BeNil())
			Expect(*status.RedfishTaskID).To(Equal("0"))
			_, isoCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondIsoTransferred))
			if isoCond != nil {
				Expect(isoCond.Status).NotTo(Equal(metav1.ConditionTrue))
			}

			By("Step 2: complete ISO transfer and submit config install task in the same reconcile")
			var writes []provisioningv1.DPUStatus
			recordingCtx := *ctrlCtx
			recordingCtx.Client = statusWriteRecorder{Client: k8sClient, writes: &writes}
			dpu.Status = status
			status, err = Installing(ctx, dpu, &recordingCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
			_, isoCond = cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondIsoTransferred))
			Expect(isoCond).NotTo(BeNil())
			Expect(isoCond.Status).To(Equal(metav1.ConditionTrue))
			Expect(status.RedfishTaskID).NotTo(BeNil(), "the config task id must be tracked")
			_, cfgCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondConfigTransferred))
			if cfgCond != nil {
				Expect(cfgCond.Status).NotTo(Equal(metav1.ConditionTrue))
			}

			By("Step 2a: IsoTransferred was persisted with the ISO task id cleared before the config task id was checkpointed")
			Expect(writes).To(HaveLen(2), "expected the ISO completion write, then the config checkpoint")
			_, firstIso := cutil.GetDPUCondition(&writes[0], string(provisioningv1.DPUCondIsoTransferred))
			Expect(firstIso).NotTo(BeNil())
			Expect(firstIso.Status).To(Equal(metav1.ConditionTrue))
			Expect(writes[0].RedfishTaskID).To(BeNil(), "the ISO task id must be cleared in the same write as IsoTransferred")
			_, secondIso := cutil.GetDPUCondition(&writes[1], string(provisioningv1.DPUCondIsoTransferred))
			Expect(secondIso).NotTo(BeNil())
			Expect(secondIso.Status).To(Equal(metav1.ConditionTrue))
			Expect(writes[1].RedfishTaskID).NotTo(BeNil(), "the config checkpoint must follow the ISO completion")

			dpu.Status = status
			if fwActivated {
				By("Step 3: firmware was activated at FwUpdate, so mount virtual media and request a reboot")
				cutil.SetDPUCondition(&dpu.Status, cutil.DPUCondition(provisioningv1.DPUCondFwBundleActivated, "Activated", "Activated Pending Bundle"))
			} else {
				By("Step 3: firmware was not activated, so mount virtual media and reset the chassis in place")
			}
			status, err = Installing(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.RedfishTaskID).To(BeNil())
			if fwActivated {
				Expect(status.Phase).To(Equal(provisioningv1.DPURebooting))
			} else {
				Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
			}

			_, cfgCond = cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondConfigTransferred))
			Expect(cfgCond).NotTo(BeNil())
			Expect(cfgCond.Status).To(Equal(metav1.ConditionTrue))

			_, vmCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondVirtualMediaInserted))
			Expect(vmCond).NotTo(BeNil())
			Expect(vmCond.Status).To(Equal(metav1.ConditionTrue))
			Expect(vmCond.Message).To(ContainSubstring("Virtual media inserted"))
			if fwActivated {
				Expect(status.RebootStatus).NotTo(BeNil())
				Expect(status.RebootStatus.Phase).To(Equal(provisioningv1.RebootStatusPending))
				Expect(status.RebootStatus.Method).NotTo(BeNil())
				Expect(*status.RebootStatus.Method).To(Equal(provisioningv1.RebootMethodPowerCycle))
			} else {
				Expect(status.RebootStatus).To(BeNil())
			}

			if fwActivated {
				By("Step 4: after the firmware reboot, OSInstalling waits for the DPU OS instead of remounting media")
				dpu.Status = status
				dpu.Status.Phase = provisioningv1.DPUOSInstalling
				dpu.Status.PreviousPhase = provisioningv1.DPURebooting
				cutil.SetDPUCondition(&dpu.Status, cutil.DPUCondition(provisioningv1.DPUCondBFBPrepared, "", ""))
			} else {
				By("Step 4: after the chassis reset, OSInstalling waits for the DPU OS instead of remounting media")
				dpu.Status = status
			}
			status, err = Installing(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
			_, osCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondOSInstalled))
			Expect(osCond).NotTo(BeNil())
			Expect(osCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(osCond.Reason).To(Equal("OSNotRunning"))
			Expect(osCond.Message).To(ContainSubstring("Waiting for DPU OS to finish booting"))
			if fwActivated {
				_, activated := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondFwBundleActivated))
				Expect(activated).To(BeNil())
				_, activated = cutil.GetDPUCondition(&dpu.Status, string(provisioningv1.DPUCondFwBundleActivated))
				Expect(activated).To(BeNil())
				_, prepared := cutil.GetDPUCondition(&dpu.Status, string(provisioningv1.DPUCondBFBPrepared))
				Expect(prepared).To(BeNil())
			}
		}

		It("should mount virtual media and reset the chassis when firmware was not activated at FwUpdate", func() {
			runBF4VirtualMediaInstall(false)
		})

		It("should move to Rebooting after virtual media when firmware was activated at FwUpdate", func() {
			runBF4VirtualMediaInstall(true)
		})

		// isoDoneStatus returns status with IsoTransferred done and the given task id in the slot.
		isoDoneStatus := func(status provisioningv1.DPUStatus, taskID *string) provisioningv1.DPUStatus {
			out := *status.DeepCopy()
			out.RedfishTaskID = taskID
			done := cutil.NewCondition(string(provisioningv1.DPUCondIsoTransferred), nil, "", "")
			done.Status = metav1.ConditionTrue
			cutil.SetDPUCondition(&out, done)
			return out
		}

		It("should not mark config transferred from a stale cached ISO task, and submit config from fresh data", func() {
			mockServer, dpu, ctrlCtx, cleanup := prepareBF4Install("")
			defer cleanup()

			By("the API holds the real state: ISO done, slot empty")
			dpu.Status = isoDoneStatus(dpu.Status, nil)
			syncStatusToAPI(dpu)

			By("the cached DPU still shows the finished ISO task in the slot (the CI failure)")
			cached := dpu.DeepCopy()
			cached.Status.RedfishTaskID = ptr.To("0")
			before := mockServer.GetSimpleUpdatePOSTs()
			status, err := Installing(ctx, cached, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			_, cfgCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondConfigTransferred))
			if cfgCond != nil {
				Expect(cfgCond.Status).NotTo(Equal(metav1.ConditionTrue), "the ISO task must not complete the config step")
			}
			_, vmCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondVirtualMediaInserted))
			Expect(vmCond).To(BeNil(), "virtual media must not be inserted before config is transferred")

			By("the next reconcile reads fresh data and submits config exactly once")
			stored := &provisioningv1.DPU{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dpu), stored)).To(Succeed())
			status, err = Installing(ctx, stored, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(mockServer.GetSimpleUpdatePOSTs()).To(Equal(before+1), "config must be submitted once")
			Expect(status.RedfishTaskID).NotTo(BeNil())
			Expect(ownsTask(&status, provisioningv1.DPUCondConfigTransferred)).To(BeTrue())
		})

		It("should not submit config again when the cached DPU predates the recorded config task", func() {
			mockServer, dpu, ctrlCtx, cleanup := prepareBF4Install("")
			defer cleanup()

			By("the API holds the recorded config task")
			cached := dpu.DeepCopy()
			cached.Status = isoDoneStatus(cached.Status, nil)
			dpu.Status = isoDoneStatus(dpu.Status, ptr.To("0"))
			cutil.SetDPUCondition(&dpu.Status, inFlightCondition(provisioningv1.DPUCondConfigTransferred, "0"))
			syncStatusToAPI(dpu)

			By("the cached DPU still shows an empty slot and no config task")
			before := mockServer.GetSimpleUpdatePOSTs()
			status, err := Installing(ctx, cached, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(mockServer.GetSimpleUpdatePOSTs()).To(Equal(before), "config must not be submitted twice")
			_, cfgCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondConfigTransferred))
			if cfgCond != nil {
				Expect(cfgCond.Status).NotTo(Equal(metav1.ConditionTrue))
			}
		})

		It("should not mark config transferred when the API kept the ISO task id after IsoTransferred landed", func() {
			mockServer, dpu, ctrlCtx, cleanup := prepareBF4Install("")
			defer cleanup()

			By("the API holds a half-saved status: ISO done, ISO task id still in the slot, config never marked")
			dpu.Status = isoDoneStatus(dpu.Status, ptr.To("0"))
			syncStatusToAPI(dpu)

			before := mockServer.GetSimpleUpdatePOSTs()
			status, err := Installing(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			_, cfgCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondConfigTransferred))
			if cfgCond != nil {
				Expect(cfgCond.Status).NotTo(Equal(metav1.ConditionTrue), "the ISO task must not complete the config step")
			}
			Expect(status.RedfishTaskID).To(BeNil(), "the leftover ISO task id must be cleared")
			stored := &provisioningv1.DPU{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dpu), stored)).To(Succeed())
			Expect(stored.Status.RedfishTaskID).To(BeNil(), "the leftover ISO task id must be cleared on the API")

			By("the next reconcile submits config")
			status, err = Installing(ctx, stored, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(mockServer.GetSimpleUpdatePOSTs()).To(Equal(before+1), "config must be submitted once")
			Expect(ownsTask(&status, provisioningv1.DPUCondConfigTransferred)).To(BeTrue())
		})

		// Post-reboot firmware verification must run before the timeout and skip-hw-provisioning
		// shortcuts, otherwise a stale BFBPrepared anchor or the label would bypass it.
		DescribeTable("verifies firmware after reboot before other checks",
			func(name string, prepare func(dpu *provisioningv1.DPU, device *provisioningv1.DPUDevice, ctrlCtx *dutil.ControllerContext)) {
				device := dpuDeviceObj(name + "-device")
				dpu := dpuObj(name)
				dpu.Spec.DPUDeviceName = device.Name
				dpu.Spec.BlueFieldSoftware = ptr.To("missing-bfs")
				dpu.Status.Phase = provisioningv1.DPUOSInstalling
				dpu.Status.PreviousPhase = provisioningv1.DPURebooting
				dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
				ctrlCtx := &dutil.ControllerContext{Client: k8sClient, DPUInProvisioningMap: dutil.NewDPUInProvisioningMap(10)}
				prepare(dpu, device, ctrlCtx)
				createObject(device)

				status, err := Installing(ctx, dpu, ctrlCtx)
				Expect(err).To(HaveOccurred())
				Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
				_, verified := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondFwBundleVerified))
				Expect(verified).NotTo(BeNil())
				Expect(verified.Reason).To(Equal("BlueFieldSoftwareNotFound"))
			},
			Entry("before the installation timeout", "dpu-bf4-verify-before-timeout",
				func(dpu *provisioningv1.DPU, _ *provisioningv1.DPUDevice, ctrlCtx *dutil.ControllerContext) {
					dpu.Status.Conditions = []metav1.Condition{{
						Type:               string(provisioningv1.DPUCondBFBPrepared),
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.Time{Time: time.Now().Add(-50 * time.Minute)},
						Reason:             "Prepared",
					}}
					ctrlCtx.Options.OSInstallTimeout = 45 * time.Minute
				}),
			Entry("before the skip-hw-provisioning shortcut", "dpu-bf4-verify-before-skip-hw",
				func(_ *provisioningv1.DPU, device *provisioningv1.DPUDevice, _ *dutil.ControllerContext) {
					device.Labels = map[string]string{provisioningv1.DPUDeviceLabelSkipHWProvisioning: "true"}
				}),
		)
	})

	Context("OSInstalled condition semantics", func() {
		var (
			mockServer *redfishmock.RedfishMockServer
			dpuDevice  *provisioningv1.DPUDevice
			ctrlCtx    *dutil.ControllerContext
		)

		// setupBMCAndCerts creates the BMC password, CA, and client mTLS secrets
		// the Redfish client needs to talk to the mock server.
		setupBMCAndCerts := func() {
			bmcSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "bmc-shared-password", Namespace: testNS.Name},
				Data:       map[string][]byte{"password": []byte("password")},
			}
			Expect(k8sClient.Create(ctx, bmcSecret)).To(Succeed())

			_, clientCrt, clientKey, _, _ := testutils.CreateMTLSCerts(mockServer.GetIPAddress())
			caSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "dpf-provisioning-ca-secret", Namespace: testNS.Name},
				Data:       map[string][]byte{"tls.crt": mockServer.GetServerCertPEM()},
			}
			Expect(k8sClient.Create(ctx, caSecret)).To(Succeed())
			clientSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "dpf-provisioning-redfish-client-secret", Namespace: testNS.Name},
				Data:       map[string][]byte{"tls.crt": clientCrt, "tls.key": clientKey},
			}
			Expect(k8sClient.Create(ctx, clientSecret)).To(Succeed())
		}

		BeforeEach(func() {
			By("prepare mock Redfish server")
			var err error
			mockServer, err = redfishmock.CreateMockRedfishServer("BF-24.10", "password")
			Expect(err).NotTo(HaveOccurred())
			mockServer.SetNicMode("DpuMode")
			DeferCleanup(mockServer.Stop)

			By("create BMC and mTLS secrets")
			setupBMCAndCerts()

			By("prepare DPUDevice CR pointing at the mock BMC")
			dpuDevice = dpuDeviceObj("dpu-device-osinstalled-test")
			dpuDevice.Spec.BMCIP = ptr.To(mockServer.GetIPAddress())
			dpuDevice.Spec.BMCPort = ptr.To(uint32(mockServer.GetPort()))
			createObject(dpuDevice)
			patch := client.MergeFrom(dpuDevice.DeepCopy())
			dpuDevice.Status.BMCIP = ptr.To(mockServer.GetIPAddress())
			dpuDevice.Status.BMCPort = ptr.To(uint32(mockServer.GetPort()))
			Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())

			ctrlCtx = &dutil.ControllerContext{
				Client:               k8sClient,
				Options:              dutil.DPUOptions{BFBRegistry: "10.0.110.1"},
				DPUInProvisioningMap: dutil.NewDPUInProvisioningMap(10),
			}
		})

		// dpuWithBFBTransferred returns a DPU pre-seeded with BFBTransferred=True so the
		// Installing reconcile skips submitAndMonitorBfbInstallTask and exercises the
		// post-install OSInstalled / OemLastState branch directly.
		dpuWithBFBTransferred := func(name string) *provisioningv1.DPU {
			dpu := dpuObj(name)
			dpu.Spec.DPUDeviceName = dpuDevice.Name
			dpu.Status.Phase = provisioningv1.DPUOSInstalling
			dpu.Status.DPUType = provisioningv1.DPUTypeBlueField3
			cutil.SetDPUCondition(&dpu.Status, cutil.DPUCondition(provisioningv1.DPUCondBFBTransferred, "", ""))
			return dpu
		}

		It("should report OSInstalled=False while booting and flip to True (resetting LastTransitionTime) when the DPU agent starts", func() {
			By("Step 1: OS still booting -> OSInstalled=False with descriptive message")
			dpu := dpuWithBFBTransferred("dpu-osinstalled-flip-test")

			status, err := Installing(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))

			_, falseCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondOSInstalled))
			Expect(falseCond).NotTo(BeNil())
			Expect(falseCond.Status).To(Equal(metav1.ConditionFalse), "OSInstalled must be False while the DPU OS has not finished booting")
			Expect(falseCond.Reason).To(Equal("OSNotRunning"))
			Expect(falseCond.Message).To(ContainSubstring("Waiting for DPU OS to finish booting"))

			By("Step 2: backdate the False transition so we can verify the True transition resets it forward")
			for i := range status.Conditions {
				if status.Conditions[i].Type == string(provisioningv1.DPUCondOSInstalled) {
					status.Conditions[i].LastTransitionTime = metav1.Time{Time: time.Now().Add(-30 * time.Minute)}
				}
			}
			t1 := time.Now().Add(-30 * time.Minute)
			dpu.Status = status

			By("Step 3: DPU agent reports startup -> OSInstalled flips to True with fresh LastTransitionTime")
			now := metav1.Now()
			dpu.Status.AgentStatus = &provisioningv1.AgentStatus{LastStartupTime: &now}
			status, err = Installing(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUConfig), "Installing should hand off to DPUConfig once the DPU agent has started")

			_, trueCond := cutil.GetDPUCondition(&status, string(provisioningv1.DPUCondOSInstalled))
			Expect(trueCond).NotTo(BeNil())
			Expect(trueCond.Status).To(Equal(metav1.ConditionTrue))
			Expect(trueCond.Reason).To(Equal("OsInstalled"))
			Expect(trueCond.LastTransitionTime.After(t1)).To(BeTrue(), "LastTransitionTime must advance on the False->True transition to anchor the agent-startup timer")
		})

	})
})

// statusWriteRecorder wraps a client and records the stored DPU status after each status write, so
// tests can assert the order in which status changes reach the API.
type statusWriteRecorder struct {
	client.Client
	writes *[]provisioningv1.DPUStatus
}

// Status returns a status writer that records every successful patch.
func (r statusWriteRecorder) Status() client.SubResourceWriter {
	return recordingStatusWriter{SubResourceWriter: r.Client.Status(), reader: r.Client, writes: r.writes}
}

// recordingStatusWriter appends the stored DPU status after each successful status patch.
type recordingStatusWriter struct {
	client.SubResourceWriter
	reader client.Reader
	writes *[]provisioningv1.DPUStatus
}

// Patch applies the status patch and records the resulting stored DPU status.
func (w recordingStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if err := w.SubResourceWriter.Patch(ctx, obj, patch, opts...); err != nil {
		return err
	}
	stored := &provisioningv1.DPU{}
	if err := w.reader.Get(ctx, client.ObjectKeyFromObject(obj), stored); err != nil {
		return err
	}
	*w.writes = append(*w.writes, *stored.Status.DeepCopy())
	return nil
}

var _ = Describe("setBFBRegistryAddressFailure", func() {
	It("sets OSInstalled=False/NoRegistryAddressForFamily on BF3 and BF4 when the BMC's family has no address", func() {
		_, err := (&dutil.ControllerContext{}).BFBRegistryURL(context.Background(), corev1.IPv4Protocol)
		err = fmt.Errorf("failed to get bfb-registry address: %w", err)
		// BF3 records registry failures on BFBTransferred, BF4 on OSInstalled.
		for _, condType := range []provisioningv1.DPUConditionType{provisioningv1.DPUCondBFBTransferred, provisioningv1.DPUCondOSInstalled} {
			state := &provisioningv1.DPUStatus{}
			setBFBRegistryAddressFailure(state, condType, err)
			_, osInstalled := cutil.GetDPUCondition(state, provisioningv1.DPUCondOSInstalled.String())
			Expect(osInstalled).NotTo(BeNil())
			Expect(osInstalled.Status).To(Equal(metav1.ConditionFalse))
			Expect(osInstalled.Reason).To(Equal("NoRegistryAddressForFamily"))
			Expect(osInstalled.Message).To(Equal("failed to get bfb-registry address: no BFB registry address for IPv4 clients: " +
				"set registry.loadBalancerAddress or overrides.kubernetesAPIServerVIP in DPFOperatorConfig"))
			_, transferred := cutil.GetDPUCondition(state, provisioningv1.DPUCondBFBTransferred.String())
			Expect(transferred).To(BeNil())
		}
	})

	It("keeps the step's condition for any other failure", func() {
		state := &provisioningv1.DPUStatus{}
		err := errors.New("failed to get bfb-registry address: the bfb-registry Service has no NodePort allocated yet")
		setBFBRegistryAddressFailure(state, provisioningv1.DPUCondBFBTransferred, err)
		_, transferred := cutil.GetDPUCondition(state, provisioningv1.DPUCondBFBTransferred.String())
		Expect(transferred).NotTo(BeNil())
		Expect(transferred.Status).To(Equal(metav1.ConditionFalse))
		Expect(transferred.Reason).To(Equal("FailToGetBFBRegistryAddress"))
		_, osInstalled := cutil.GetDPUCondition(state, provisioningv1.DPUCondOSInstalled.String())
		Expect(osInstalled).To(BeNil())
	})
})
