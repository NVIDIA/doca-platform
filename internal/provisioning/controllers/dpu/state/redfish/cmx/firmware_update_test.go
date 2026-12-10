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
	"errors"
	"net/http"
	"os"
	"path/filepath"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rc "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	redfishmock "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/mock"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("FirmwareUpdate", func() {
	const (
		defaultDPUName         = "dpu-firmware-update-test"
		defaultDPUDeviceName   = "dpu-device-firmware-update-test"
		defaultBlueFieldSWName = "bluefield-software-firmware-update-test"
		targetBMCVersion       = "BF-26.04"
		targetBMCErotVersion   = "01.04.0000.0000"
		targetSBIOSVersion     = "3.20.00"
		targetBFNicFwVersion   = "32.44.1014"
	)

	createMockRedfishServer := func() *redfishmock.RedfishMockServer {
		server := redfishmock.NewRedfishMockServer(targetBMCVersion, "password")
		server.SetDpuVersion(redfishmock.CMX)
		server.SetFirmwareVersions(
			targetBMCVersion,
			targetBMCErotVersion,
			targetSBIOSVersion,
			targetBFNicFwVersion,
		)
		server.Start()
		return server
	}

	createBMCAndMTLSSecrets := func(mockServer *redfishmock.RedfishMockServer) {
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
				Name:      "dpf-provisioning-redfish-client-secret-bf4",
				Namespace: testNS.Name,
			},
			Data: map[string][]byte{
				"tls.crt": clientCrt,
				"tls.key": clientKey,
			},
		}
		Expect(k8sClient.Create(ctx, clientSecret)).To(Succeed())
	}

	prepareCMXDPUDevice := func(mockServer *redfishmock.RedfishMockServer) {
		dpuDevice := dpuDeviceObj(defaultDPUDeviceName)
		dpuDevice.Spec.BMCIP = ptr.To(mockServer.GetIPAddress())
		dpuDevice.Spec.BMCPort = ptr.To(uint32(mockServer.GetPort()))
		createObject(dpuDevice)

		patch := client.MergeFrom(dpuDevice.DeepCopy())
		dpuDevice.Status.BMCIP = dpuDevice.Spec.BMCIP
		dpuDevice.Status.BMCPort = dpuDevice.Spec.BMCPort
		dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX
		dpuDevice.Status.Conditions = []metav1.Condition{
			{
				Type:               string(provisioningv1.ConditionDpuDeviceReady),
				Status:             metav1.ConditionTrue,
				Reason:             "Ready",
				Message:            "DPUDevice is ready",
				LastTransitionTime: metav1.Now(),
				ObservedGeneration: dpuDevice.Generation,
			},
		}
		Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())
	}

	createTempPldmFwBundle := func() string {
		tmpFile, err := os.CreateTemp("", "pldm-fw-bundle-*.tar.gz")
		Expect(err).NotTo(HaveOccurred())
		_, err = tmpFile.Write([]byte("test-pldm-fw-bundle"))
		Expect(err).NotTo(HaveOccurred())
		Expect(tmpFile.Close()).To(Succeed())
		return tmpFile.Name()
	}

	Context("BlueField4CMX", func() {
		cmxVersions := &provisioningv1.BluefieldDeviceVersions{
			BMCVersion:   "bmc-new",
			SBIOSVersion: "sbios-new",
			CX0Version:   "cx-new",
		}

		createCMXBlueFieldSoftware := func(bundlePath string, versions *provisioningv1.BluefieldDeviceVersions) {
			bfs := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:      defaultBlueFieldSWName,
					Namespace: testNS.Name,
				},
				Spec: provisioningv1.BlueFieldSpec{
					OsIso:        "https://test.com/os.iso",
					PldmFwBundle: map[string]string{rc.CMXPldmFwBundleKey: "https://test.com/fw-cmx.fwpkg"},
				},
			}
			createObject(bfs)
			patch := client.MergeFrom(bfs.DeepCopy())
			bfs.Status.Phase = provisioningv1.BlueFieldSoftwareReady
			if bundlePath != "" {
				bfs.Status.DownloadedComponents.PldmFwBundle = map[string]string{rc.CMXPldmFwBundleKey: bundlePath}
			}
			if versions != nil {
				bfs.Status.Versions = &provisioningv1.BluefieldSoftwareVersions{
					BluefieldSoftwareVersions: map[string]provisioningv1.BluefieldDeviceVersions{
						rc.CMXPldmFwBundleKey: *versions,
					},
				}
			}
			Expect(k8sClient.Status().Patch(ctx, bfs, patch)).To(Succeed())
		}

		cmxDPU := func() *provisioningv1.DPU {
			dpu := dpuObj(defaultDPUName)
			dpu.Spec.DPUDeviceName = defaultDPUDeviceName
			dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
			dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
			dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX
			return dpu
		}

		It("should upload the whole CMX package with no Targets and skip the ERoT gate", func() {
			mockServer := createMockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetErotChassisError(true)
			mockServer.SetErotBackgroundCopyStatusPresent(false)
			mockServer.SetCMXFirmware(map[string]redfishmock.CMXFirmwareMember{
				rc.CMXFirmwareBMC: {
					Version: "bmc-old",
				},
				rc.CMXFirmwareSBIOS: {
					Version:         "sbios-old",
					InactiveVersion: "sbios-staged",
				},
			})

			createBMCAndMTLSSecrets(mockServer)
			prepareCMXDPUDevice(mockServer)
			pldmPath := createTempPldmFwBundle()
			defer func() { _ = os.Remove(pldmPath) }()
			Expect(os.WriteFile(pldmPath, []byte("cmx-bundle"), 0o600)).To(Succeed())
			createCMXBlueFieldSoftware(pldmPath, nil)

			dpu := cmxDPU()
			dpu.Annotations = map[string]string{cutil.DPUForceFwUpdateAnnotation: "true"}
			createDPUWithStatus(dpu)

			status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.RedfishTaskID).To(HaveValue(Equal("0")))
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String()),
				HaveField("Status", metav1.ConditionTrue),
			)))
			stored := &provisioningv1.DPU{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dpu), stored)).To(Succeed())
			Expect(stored.Status.RedfishTaskID).To(HaveValue(Equal("0")))
			Expect(status.Firmware).To(Equal(provisioningv1.Firmware{}))
			Expect(mockServer.GetLastForceUpdate()).To(BeTrue())
			Expect(mockServer.GetLastUpdateParameters()).To(Equal(`{"ForceUpdate":true}`))
			Expect(mockServer.GetLastUpdateFile()).To(Equal([]byte("cmx-bundle")))
			Expect(mockServer.GetArmShutdownRequests()).To(Equal(0))
			Expect(mockServer.GetBMCResetRequests()).To(Equal(0))
			Expect(mockServer.GetAuxPowerResetRequests()).To(Equal(0))
		})

		submitCMXPackage := func(members map[string]redfishmock.CMXFirmwareMember, versions *provisioningv1.BluefieldDeviceVersions, force bool) provisioningv1.DPUStatus {
			mockServer := createMockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetCMXFirmware(members)

			createBMCAndMTLSSecrets(mockServer)
			prepareCMXDPUDevice(mockServer)
			pldmPath := createTempPldmFwBundle()
			defer func() { _ = os.Remove(pldmPath) }()
			createCMXBlueFieldSoftware(pldmPath, versions)

			dpu := cmxDPU()
			if force {
				dpu.Annotations = map[string]string{cutil.DPUForceFwUpdateAnnotation: "true"}
			}
			createDPUWithStatus(dpu)
			status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.RedfishTaskID).To(HaveValue(Equal("0")))
			Expect(mockServer.GetLastUpdateParameters()).NotTo(ContainSubstring("Targets"))
			stored := &provisioningv1.DPU{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dpu), stored)).To(Succeed())
			Expect(stored.Status.RedfishTaskID).To(HaveValue(Equal("0")))
			Expect(stored.Status.PendingFirmwareRebootType).To(Equal(status.PendingFirmwareRebootType))
			return status
		}

		It("should owe only a host reset when the members the BMC stages all activate on it", func() {
			status := submitCMXPackage(map[string]redfishmock.CMXFirmwareMember{
				rc.CMXFirmwareBMC: {
					Version: "bmc-new",
				},
				rc.CMXFirmwareSBIOS: {
					Version: "sbios-old",
				},
				rc.CMXFirmwareCX0: {
					Version: "cx-old",
				},
			}, cmxVersions, false)
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeHostReset))
		})

		It("should owe the AC power cycle when a member the BMC stages needs it", func() {
			status := submitCMXPackage(map[string]redfishmock.CMXFirmwareMember{
				rc.CMXFirmwareBMC: {
					Version: "bmc-old",
				},
				rc.CMXFirmwareSBIOS: {
					Version: "sbios-old",
				},
				rc.CMXFirmwareCX0: {
					Version: "cx-new",
				},
			}, cmxVersions, false)
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))
		})

		It("should owe the AC power cycle when the bundle versions are unknown", func() {
			status := submitCMXPackage(map[string]redfishmock.CMXFirmwareMember{
				rc.CMXFirmwareSBIOS: {
					Version: "sbios-old",
				},
			}, nil, false)
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))
		})

		It("should owe the AC power cycle when the recorded versions do not name every member the BMC reports", func() {
			status := submitCMXPackage(map[string]redfishmock.CMXFirmwareMember{
				rc.CMXFirmwareBMC: {
					Version: "bmc-old",
				},
				rc.CMXFirmwareSBIOS: {
					Version: "sbios-old",
				},
				rc.CMXFirmwareCX0: {
					Version: "cx-old",
				},
			}, &provisioningv1.BluefieldDeviceVersions{CX0Version: "cx-new"}, false)
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))
		})

		It("should upload the package when a partial record matches the running versions", func() {
			status := submitCMXPackage(map[string]redfishmock.CMXFirmwareMember{
				rc.CMXFirmwareBMC: {
					Version: "bmc-old",
				},
				rc.CMXFirmwareSBIOS: {
					Version: "sbios-old",
				},
				rc.CMXFirmwareCX0: {
					Version: "cx-new",
				},
			}, &provisioningv1.BluefieldDeviceVersions{CX0Version: "cx-new"}, false)
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))
		})

		It("should skip the upload when the record names every member and all of them match", func() {
			mockServer := createMockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetCMXFirmware(map[string]redfishmock.CMXFirmwareMember{
				rc.CMXFirmwareBMC: {
					Version: "bmc-new",
				},
				rc.CMXFirmwareSBIOS: {
					Version: "sbios-new",
				},
				rc.CMXFirmwareCX0: {
					Version: "cx-new",
				},
			})

			createBMCAndMTLSSecrets(mockServer)
			prepareCMXDPUDevice(mockServer)
			pldmPath := createTempPldmFwBundle()
			defer func() { _ = os.Remove(pldmPath) }()
			createCMXBlueFieldSoftware(pldmPath, cmxVersions)

			status, err := FirmwareUpdate(ctx, cmxDPU(), &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUPrepareBFB))
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(status.PendingFirmwareRebootType).To(BeEmpty())
			Expect(mockServer.GetLastUpdateParameters()).To(BeEmpty())
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Reason", "FirmwareVersionsMatch"),
				HaveField("Status", metav1.ConditionTrue),
			)))
		})

		It("should owe the AC power cycle when the update is forced, whatever the recorded versions", func() {
			status := submitCMXPackage(map[string]redfishmock.CMXFirmwareMember{
				rc.CMXFirmwareSBIOS: {
					Version: "sbios-old",
				},
			}, &provisioningv1.BluefieldDeviceVersions{SBIOSVersion: "sbios-new"}, true)
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))
		})

		It("should keep pendingFirmwareRebootType while the task is polled and resubmitted", func() {
			mockServer := createMockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetTaskState("Running")
			mockServer.SetTaskPercentComplete(40)
			mockServer.SetCMXFirmware(map[string]redfishmock.CMXFirmwareMember{
				rc.CMXFirmwareBMC: {
					Version: "bmc-new",
				},
				rc.CMXFirmwareSBIOS: {
					Version: "sbios-old",
				},
				rc.CMXFirmwareCX0: {
					Version: "cx-old",
				},
			})

			createBMCAndMTLSSecrets(mockServer)
			prepareCMXDPUDevice(mockServer)
			pldmPath := createTempPldmFwBundle()
			defer func() { _ = os.Remove(pldmPath) }()
			createCMXBlueFieldSoftware(pldmPath, cmxVersions)

			dpu := cmxDPU()
			dpu.Status.PendingFirmwareRebootType = provisioningv1.FirmwareRebootTypeACPowerCycle
			ctrlCtx := &dutil.ControllerContext{Client: k8sClient}
			createDPUWithStatus(dpu)

			By("recording the task id without lowering ACPowerCycle")
			status, err := FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.RedfishTaskID).To(HaveValue(Equal("0")))
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))

			By("leaving both fields in place while the task is still running")
			dpu.Status = status
			syncStatusToAPI(dpu)
			status, err = FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.RedfishTaskID).To(HaveValue(Equal("0")))
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))
			Expect(mockServer.GetAuxPowerResetRequests()).To(Equal(0))

			By("dropping the failed task and keeping the activation, then posting the package again")
			mockServer.SetTaskPercentComplete(100)
			mockServer.SetTaskState("Exception")
			dpu.Status = status
			syncStatusToAPI(dpu)
			status, err = FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).To(HaveOccurred())
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String()),
				HaveField("Status", metav1.ConditionFalse),
			)))
			Expect(status.Conditions).NotTo(ContainElement(
				HaveField("Type", provisioningv1.DPUCondFWConfigured.String()),
			))

			mockServer.SetTaskState("Completed")
			dpu.Status = status
			syncStatusToAPI(dpu)
			status, err = FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.RedfishTaskID).To(HaveValue(Equal("0")))
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))
		})

		It("should resubmit the whole package when the CMX task is gone", func() {
			mockServer := createMockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetTaskHTTPResponse(http.StatusNotFound, `{"error":{"code":"Base.1.0.ResourceMissingAtURI"}}`)

			createBMCAndMTLSSecrets(mockServer)
			prepareCMXDPUDevice(mockServer)
			pldmPath := createTempPldmFwBundle()
			defer func() { _ = os.Remove(pldmPath) }()
			createCMXBlueFieldSoftware(pldmPath, nil)

			dpu := cmxDPU()
			cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), nil, "Submitting", "Submitting PLDM Firmware"))
			dpu.Status.RedfishTaskID = ptr.To("lost-task")
			dpu.Status.PendingFirmwareRebootType = provisioningv1.FirmwareRebootTypeACPowerCycle
			ctrlCtx := &dutil.ControllerContext{Client: k8sClient}
			createDPUWithStatus(dpu)

			status, err := FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).To(MatchError(ContainSubstring("firmware update task lost-task was not found")))
			Expect(err.Error()).NotTo(ContainSubstring("pending"))
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String()),
				HaveField("Status", metav1.ConditionFalse),
			)))

			mockServer.SetTaskHTTPResponse(0, "")
			dpu.Status = status
			syncStatusToAPI(dpu)
			status, err = FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.RedfishTaskID).To(HaveValue(Equal("0")))
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))
			Expect(mockServer.GetLastUpdateParameters()).To(Equal(`{}`))
		})

		It("should clear HostReset only when the host reset is accepted", func() {
			mockServer := createMockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetResetSystemError(true)

			createBMCAndMTLSSecrets(mockServer)
			prepareCMXDPUDevice(mockServer)
			pldmPath := createTempPldmFwBundle()
			defer func() { _ = os.Remove(pldmPath) }()
			createCMXBlueFieldSoftware(pldmPath, nil)

			dpu := cmxDPU()
			cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), nil, "Submitting", "Submitting PLDM Firmware"))
			dpu.Status.PendingFirmwareRebootType = provisioningv1.FirmwareRebootTypeHostReset
			ctrlCtx := &dutil.ControllerContext{Client: k8sClient}

			status, err := FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).To(HaveOccurred())
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeHostReset))
			Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))

			mockServer.SetResetSystemError(false)
			dpu.Status = status
			status, err = FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.PendingFirmwareRebootType).To(BeEmpty())
			Expect(mockServer.GetLastResetType()).To(Equal("ForceRestart"))
			Expect(mockServer.GetAuxPowerResetRequests()).To(Equal(0))
			Expect(mockServer.GetArmShutdownRequests()).To(Equal(0))
		})

		It("should clear ACPowerCycle only when the AC cycle is accepted", func() {
			mockServer := createMockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetAuxPowerResetStatus(http.StatusInternalServerError)
			mockServer.SetCMXFirmware(map[string]redfishmock.CMXFirmwareMember{
				rc.CMXFirmwareBMC: {
					Version: "bmc-new",
				},
				rc.CMXFirmwareSBIOS: {
					Version: "sbios-new",
				},
				rc.CMXFirmwareCX0: {
					Version: "cx-new",
				},
			})

			createBMCAndMTLSSecrets(mockServer)
			prepareCMXDPUDevice(mockServer)
			pldmPath := createTempPldmFwBundle()
			defer func() { _ = os.Remove(pldmPath) }()
			createCMXBlueFieldSoftware(pldmPath, cmxVersions)

			dpu := cmxDPU()
			cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), nil, "Submitting", "Submitting PLDM Firmware"))
			dpu.Status.PendingFirmwareRebootType = provisioningv1.FirmwareRebootTypeACPowerCycle
			ctrlCtx := &dutil.ControllerContext{Client: k8sClient}

			By("keeping ACPowerCycle when the cycle is refused, without resetting the host")
			status, err := FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).To(HaveOccurred())
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))
			Expect(mockServer.GetLastResetType()).To(BeEmpty())
			Expect(mockServer.GetBMCResetRequests()).To(Equal(0))

			By("clearing ACPowerCycle once the cycle is accepted and waiting for the BMC")
			mockServer.SetAuxPowerResetStatus(0)
			dpu.Status = status
			resetBefore := mockServer.GetBMCLastResetTime()
			status, err = FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.PendingFirmwareRebootType).To(BeEmpty())
			Expect(status.BMCLastResetTimeBeforeRestart).To(HaveValue(Equal(resetBefore)))
			Expect(mockServer.GetLastAuxPowerResetType()).To(Equal(rc.CMXResetAuxPowerCycle))
			Expect(mockServer.GetLastResetType()).To(BeEmpty())
			Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))

			By("not verifying while the BMC has not come back")
			dpu.Status = status
			status, err = FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
			Expect(status.BMCLastResetTimeBeforeRestart).NotTo(BeNil())

			By("not treating a manager response without LastResetTime as a restart")
			mockServer.SetBMCLastResetTime("")
			dpu.Status = status
			status, err = FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
			Expect(status.BMCLastResetTimeBeforeRestart).To(HaveValue(Equal(resetBefore)))

			By("verifying the inventory and moving to PrepareBFB once the BMC is back")
			mockServer.SetBMCLastResetTime(resetBefore)
			mockServer.BumpBMCLastResetTime()
			dpu.Status = status
			status, err = FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUPrepareBFB))
			Expect(status.BMCLastResetTimeBeforeRestart).To(BeNil())
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleVerified.String()),
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Reason", "FirmwareVerified"),
			)))
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Reason", "Updated"),
			)))
		})

		It("should commit the staged images before resetting and keep the activation when the commit is refused", func() {
			mockServer := createMockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetCommitImageStatus(http.StatusInternalServerError)

			createBMCAndMTLSSecrets(mockServer)
			prepareCMXDPUDevice(mockServer)
			pldmPath := createTempPldmFwBundle()
			defer func() { _ = os.Remove(pldmPath) }()
			createCMXBlueFieldSoftware(pldmPath, nil)

			dpu := cmxDPU()
			cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), nil, "Submitting", "Submitting PLDM Firmware"))
			dpu.Status.PendingFirmwareRebootType = provisioningv1.FirmwareRebootTypeACPowerCycle
			ctrlCtx := &dutil.ControllerContext{Client: k8sClient}

			By("not resetting while the commit is refused")
			status, err := FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).To(HaveOccurred())
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))
			Expect(mockServer.GetCommitImageRequests()).To(Equal(0))
			Expect(mockServer.GetAuxPowerResetRequests()).To(Equal(0))
			Expect(mockServer.GetLastResetType()).To(BeEmpty())
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", "FailedToCommitImage"),
			)))

			By("committing once and then resetting when the BMC accepts the commit")
			mockServer.SetCommitImageStatus(0)
			dpu.Status = status
			status, err = FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(mockServer.GetCommitImageRequests()).To(Equal(1))
			Expect(mockServer.GetAuxPowerResetRequests()).To(Equal(1))
			Expect(status.PendingFirmwareRebootType).To(BeEmpty())
		})

		It("should record inventory without marking firmware verified when bundle versions are unknown", func() {
			mockServer := createMockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetCMXFirmware(map[string]redfishmock.CMXFirmwareMember{
				rc.CMXFirmwareBMC: {
					Version: "bmc-old",
				},
			})

			createBMCAndMTLSSecrets(mockServer)
			prepareCMXDPUDevice(mockServer)
			pldmPath := createTempPldmFwBundle()
			defer func() { _ = os.Remove(pldmPath) }()
			createCMXBlueFieldSoftware(pldmPath, nil)

			dpu := cmxDPU()
			cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleVerified.String(), nil, "FirmwareVerified", "Firmware verified successfully"))
			cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), nil, "Submitting", "Submitting PLDM Firmware"))

			status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUPrepareBFB))
			Expect(status.Conditions).NotTo(ContainElement(
				HaveField("Type", provisioningv1.DPUCondFwBundleVerified.String()),
			))
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Reason", "BundleVersionsUnknown"),
			)))
		})

		It("should name each firmware member that does not match the bundle", func() {
			mockServer := createMockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetCMXFirmware(map[string]redfishmock.CMXFirmwareMember{
				rc.CMXFirmwareBMC: {
					Version: "bmc-new",
				},
				rc.CMXFirmwareSBIOS: {
					Version: "sbios-old",
				},
				rc.CMXFirmwareCX0: {
					Version: "cx-old",
				},
			})

			createBMCAndMTLSSecrets(mockServer)
			prepareCMXDPUDevice(mockServer)
			pldmPath := createTempPldmFwBundle()
			defer func() { _ = os.Remove(pldmPath) }()
			createCMXBlueFieldSoftware(pldmPath, cmxVersions)

			dpu := cmxDPU()
			cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), nil, "Submitting", "Submitting PLDM Firmware"))

			status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleVerified.String()),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", "FirmwareVersionsMismatch"),
				HaveField("Message", ContainSubstring(rc.CMXFirmwareSBIOS+" version sbios-old is not equal to sbios-new")),
				HaveField("Message", ContainSubstring(rc.CMXFirmwareCX0+" version cx-old is not equal to cx-new")),
			)))
		})

		It("should install the CMX package when the spec also carries PSID keys", func() {
			mockServer := createMockRedfishServer()
			defer mockServer.Stop()

			createBMCAndMTLSSecrets(mockServer)
			prepareCMXDPUDevice(mockServer)
			dpuDevice := &provisioningv1.DPUDevice{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: defaultDPUDeviceName}, dpuDevice)).To(Succeed())
			patch := client.MergeFrom(dpuDevice.DeepCopy())
			dpuDevice.Status.PSID = ptr.To(redfishmock.DpuPSID74)
			Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())

			cmxPath := createTempPldmFwBundle()
			psidPath := createTempPldmFwBundle()
			defer func() {
				_ = os.Remove(cmxPath)
				_ = os.Remove(psidPath)
			}()
			Expect(os.WriteFile(cmxPath, []byte("cmx-bundle"), 0o600)).To(Succeed())
			Expect(os.WriteFile(psidPath, []byte("psid-bundle"), 0o600)).To(Succeed())

			bfs := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:      defaultBlueFieldSWName,
					Namespace: testNS.Name,
				},
				Spec: provisioningv1.BlueFieldSpec{
					OsIso: "https://test.com/os.iso",
					PldmFwBundle: map[string]string{
						"cmx":                 "https://test.com/fw-cmx.fwpkg",
						redfishmock.DpuPSID74: "https://test.com/fw-bf4.fwpkg",
					},
				},
			}
			createObject(bfs)
			bfsPatch := client.MergeFrom(bfs.DeepCopy())
			bfs.Status.Phase = provisioningv1.BlueFieldSoftwareReady
			bfs.Status.DownloadedComponents.PldmFwBundle = map[string]string{
				"cmx":                 cmxPath,
				redfishmock.DpuPSID74: psidPath,
			}
			Expect(k8sClient.Status().Patch(ctx, bfs, bfsPatch)).To(Succeed())

			dpu := cmxDPU()
			createDPUWithStatus(dpu)
			status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.RedfishTaskID).To(HaveValue(Equal("0")))
			Expect(mockServer.GetLastUpdateFile()).To(Equal([]byte("cmx-bundle")))
		})

		It("should not upload again when the API already holds a task", func() {
			mockServer := createMockRedfishServer()
			defer mockServer.Stop()

			createBMCAndMTLSSecrets(mockServer)
			prepareCMXDPUDevice(mockServer)
			pldmPath := createTempPldmFwBundle()
			defer func() { _ = os.Remove(pldmPath) }()
			createCMXBlueFieldSoftware(pldmPath, nil)

			stored := cmxDPU()
			stored.Status.RedfishTaskID = ptr.To("recorded-task")
			createDPUWithStatus(stored)

			cached := cmxDPU()
			cached.Name = stored.Name
			cached.UID = stored.UID
			status, err := FirmwareUpdate(ctx, cached, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(mockServer.GetLastUpdateParameters()).To(BeEmpty())
		})

		It("should not record a task when the BMC accepts the upload without a task id", func() {
			mockServer := createMockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetUpdateTaskID("")

			createBMCAndMTLSSecrets(mockServer)
			prepareCMXDPUDevice(mockServer)
			pldmPath := createTempPldmFwBundle()
			defer func() { _ = os.Remove(pldmPath) }()
			createCMXBlueFieldSoftware(pldmPath, nil)

			dpu := cmxDPU()
			createDPUWithStatus(dpu)
			status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).To(MatchError(ContainSubstring("no task id")))
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(status.PendingFirmwareRebootType).To(BeEmpty())
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String()),
				HaveField("Status", metav1.ConditionFalse),
			)))
			stored := &provisioningv1.DPU{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dpu), stored)).To(Succeed())
			Expect(stored.Status.RedfishTaskID).To(BeNil())
		})

		newCMXMock := func(versions *provisioningv1.BluefieldDeviceVersions) *redfishmock.RedfishMockServer {
			mockServer := createMockRedfishServer()
			DeferCleanup(mockServer.Stop)
			createBMCAndMTLSSecrets(mockServer)
			prepareCMXDPUDevice(mockServer)
			pldmPath := createTempPldmFwBundle()
			DeferCleanup(func() { _ = os.Remove(pldmPath) })
			createCMXBlueFieldSoftware(pldmPath, versions)
			return mockServer
		}

		It("should keep an ACPowerCycle the API already owes when the upload owes less", func() {
			mockServer := newCMXMock(cmxVersions)
			mockServer.SetCMXFirmware(map[string]redfishmock.CMXFirmwareMember{
				rc.CMXFirmwareBMC: {
					Version: "bmc-new",
				},
				rc.CMXFirmwareSBIOS: {
					Version: "sbios-old",
				},
				rc.CMXFirmwareCX0: {
					Version: "cx-new",
				},
			})

			stored := cmxDPU()
			stored.Status.PendingFirmwareRebootType = provisioningv1.FirmwareRebootTypeACPowerCycle
			createDPUWithStatus(stored)
			cached := cmxDPU()
			cached.Name = stored.Name
			cached.UID = stored.UID

			status, err := FirmwareUpdate(ctx, cached, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.RedfishTaskID).To(HaveValue(Equal("0")))
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))

			latest := &provisioningv1.DPU{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(stored), latest)).To(Succeed())
			Expect(latest.Status.RedfishTaskID).To(HaveValue(Equal("0")))
			Expect(latest.Status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))
		})

		It("should resume a recorded task whose Submitted condition is not true", func() {
			mockServer := newCMXMock(nil)

			dpu := cmxDPU()
			dpu.Status.RedfishTaskID = ptr.To("0")
			dpu.Status.PendingFirmwareRebootType = provisioningv1.FirmwareRebootTypeHostReset
			cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(),
				errors.New("persist failed"), "FailToPersistTaskID", "persist failed"))
			createDPUWithStatus(dpu)

			status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(mockServer.GetPldmMultipartPOSTs()).To(Equal(0))
			Expect(mockServer.GetCommitImageRequests()).To(Equal(1))
			Expect(mockServer.GetLastResetType()).To(Equal("ForceRestart"))
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(status.PendingFirmwareRebootType).To(BeEmpty())
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String()),
				HaveField("Status", metav1.ConditionTrue),
			)))
		})

		It("should keep polling a task that reports 100 percent while it is still Running", func() {
			mockServer := newCMXMock(nil)
			mockServer.SetTaskState("Running")
			mockServer.SetTaskPercentComplete(100)

			dpu := cmxDPU()
			dpu.Status.RedfishTaskID = ptr.To("0")
			dpu.Status.PendingFirmwareRebootType = provisioningv1.FirmwareRebootTypeHostReset
			cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), nil, "Submitting", "Submitting PLDM Firmware"))
			createDPUWithStatus(dpu)

			status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.RedfishTaskID).To(HaveValue(Equal("0")))
			Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeHostReset))
			Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
			Expect(mockServer.GetCommitImageRequests()).To(Equal(0))
			Expect(mockServer.GetAuxPowerResetRequests()).To(Equal(0))
		})

		It("should activate when the task is Completed without a percentage", func() {
			mockServer := newCMXMock(nil)
			mockServer.SetTaskState("Completed")
			mockServer.SetTaskPercentComplete(0)

			dpu := cmxDPU()
			dpu.Status.RedfishTaskID = ptr.To("0")
			dpu.Status.PendingFirmwareRebootType = provisioningv1.FirmwareRebootTypeHostReset
			cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), nil, "Submitting", "Submitting PLDM Firmware"))
			createDPUWithStatus(dpu)

			status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(mockServer.GetCommitImageRequests()).To(Equal(1))
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(status.PendingFirmwareRebootType).To(BeEmpty())
		})

		DescribeTable("should recover a task that ended without completing",
			func(taskState string) {
				mockServer := newCMXMock(nil)
				mockServer.SetTaskState(taskState)
				mockServer.SetTaskPercentComplete(100)

				dpu := cmxDPU()
				dpu.Status.RedfishTaskID = ptr.To("0")
				dpu.Status.PendingFirmwareRebootType = provisioningv1.FirmwareRebootTypeACPowerCycle
				cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), nil, "Submitting", "Submitting PLDM Firmware"))
				createDPUWithStatus(dpu)

				status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
				Expect(err).To(MatchError(ContainSubstring("is in " + taskState + " state")))
				Expect(mockServer.GetCommitImageRequests()).To(Equal(0))
				Expect(mockServer.GetAuxPowerResetRequests()).To(Equal(0))
				Expect(status.RedfishTaskID).To(BeNil())
				Expect(status.PendingFirmwareRebootType).To(Equal(provisioningv1.FirmwareRebootTypeACPowerCycle))
				Expect(status.Conditions).To(ContainElement(And(
					HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String()),
					HaveField("Status", metav1.ConditionFalse),
				)))
			},
			Entry("Cancelled", "Cancelled"), //nolint:misspell // Redfish TaskState value
			Entry("Killed", "Killed"),
		)

		It("should move a CMX node to Error when the task completed with Critical status", func() {
			mockServer := newCMXMock(nil)
			mockServer.SetTaskState("Completed")
			mockServer.SetTaskStatus("Critical")
			mockServer.SetTaskPercentComplete(100)

			dpu := cmxDPU()
			dpu.Status.RedfishTaskID = ptr.To("0")
			dpu.Status.PendingFirmwareRebootType = provisioningv1.FirmwareRebootTypeHostReset
			cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), nil, "Submitting", "Submitting PLDM Firmware"))
			createDPUWithStatus(dpu)

			status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUError))
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(mockServer.GetCommitImageRequests()).To(Equal(0))
			Expect(mockServer.GetAuxPowerResetRequests()).To(Equal(0))
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", "PldmTaskCompletedWithCriticalStatus"),
			)))
		})

		It("should record an upload failure on FwBundleSubmitted", func() {
			mockServer := createMockRedfishServer()
			defer mockServer.Stop()

			createBMCAndMTLSSecrets(mockServer)
			prepareCMXDPUDevice(mockServer)
			createCMXBlueFieldSoftware(filepath.Join(GinkgoT().TempDir(), "missing.fwpkg"), nil)

			dpu := cmxDPU()
			createDPUWithStatus(dpu)
			status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).To(HaveOccurred())
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String()),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", "FailedToOpenComponent"),
			)))
			Expect(status.Conditions).NotTo(ContainElement(
				HaveField("Type", provisioningv1.DPUCondFWConfigured.String()),
			))
		})

		It("should skip firmware update when the spec has no CMX key", func() {
			dpuDevice := dpuDeviceObj(defaultDPUDeviceName)
			createObject(dpuDevice)
			patch := client.MergeFrom(dpuDevice.DeepCopy())
			dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX
			dpuDevice.Status.PSID = ptr.To(redfishmock.DpuPSID74)
			Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())

			bfs := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:      defaultBlueFieldSWName,
					Namespace: testNS.Name,
				},
				Spec: provisioningv1.BlueFieldSpec{
					OsIso: "https://test.com/os.iso",
					PldmFwBundle: map[string]string{
						redfishmock.DpuPSID74: "https://test.com/fw-a.fwpkg",
						redfishmock.DpuPSID75: "https://test.com/fw-b.fwpkg",
					},
				},
			}
			createObject(bfs)

			status, err := FirmwareUpdate(ctx, cmxDPU(), &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUPrepareBFB))
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Reason", "NoPldmFwBundleForPSID"),
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Message", ContainSubstring("key "+rc.CMXPldmFwBundleKey)),
			)))
		})

		It("should wait when the CMX package has not been downloaded", func() {
			dpuDevice := dpuDeviceObj(defaultDPUDeviceName)
			createObject(dpuDevice)
			patch := client.MergeFrom(dpuDevice.DeepCopy())
			dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX
			Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())
			createCMXBlueFieldSoftware("", nil)

			status, err := FirmwareUpdate(ctx, cmxDPU(), &dutil.ControllerContext{Client: k8sClient})
			Expect(err).To(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Reason", "WaitingForPldmFwBundle"),
				HaveField("Status", metav1.ConditionFalse),
			)))
		})

		It("should wait for the package of the spec key it matched, not one that differs in case", func() {
			dpuDevice := dpuDeviceObj(defaultDPUDeviceName)
			createObject(dpuDevice)
			patch := client.MergeFrom(dpuDevice.DeepCopy())
			dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX
			Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())

			bfs := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:      defaultBlueFieldSWName,
					Namespace: testNS.Name,
				},
				Spec: provisioningv1.BlueFieldSpec{
					OsIso: "https://test.com/os.iso",
					PldmFwBundle: map[string]string{
						"CMX": "https://test.com/fw-upper.fwpkg",
						"cmx": "https://test.com/fw-lower.fwpkg",
					},
				},
			}
			createObject(bfs)
			bfsPatch := client.MergeFrom(bfs.DeepCopy())
			bfs.Status.Phase = provisioningv1.BlueFieldSoftwareReady
			bfs.Status.DownloadedComponents.PldmFwBundle = map[string]string{"cmx": "/tmp/fw-lower.fwpkg"}
			Expect(k8sClient.Status().Patch(ctx, bfs, bfsPatch)).To(Succeed())

			status, err := FirmwareUpdate(ctx, cmxDPU(), &dutil.ControllerContext{Client: k8sClient})
			Expect(err).To(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Reason", "WaitingForPldmFwBundle"),
			)))
		})
	})
})
