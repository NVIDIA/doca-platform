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
	"net/http"
	"os"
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

	createBF4MockRedfishServer := func() *redfishmock.RedfishMockServer {
		server := redfishmock.NewRedfishMockServer(targetBMCVersion, "password")
		server.SetDpuVersion(redfishmock.BF4)
		server.SetFirmwareVersions(
			targetBMCVersion,
			targetBMCErotVersion,
			targetSBIOSVersion,
			targetBFNicFwVersion,
		)
		server.Start()
		return server
	}

	createBMCAndMTLSSecretsForBF4 := func(mockServer *redfishmock.RedfishMockServer) {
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
		// The verified mTLS client validates the server cert, so the CA secret must trust the
		// cert the mock server actually serves (its httptest leaf, which carries the 127.0.0.1 SAN).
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

	prepareBF4DPUDevice := func(mockServer *redfishmock.RedfishMockServer) {
		dpuDevice := dpuDeviceObj(defaultDPUDeviceName)
		dpuDevice.Spec.BMCIP = ptr.To(mockServer.GetIPAddress())
		dpuDevice.Spec.BMCPort = ptr.To(uint32(mockServer.GetPort()))
		createObject(dpuDevice)

		patch := client.MergeFrom(dpuDevice.DeepCopy())
		dpuDevice.Status.BMCIP = dpuDevice.Spec.BMCIP
		dpuDevice.Status.BMCPort = dpuDevice.Spec.BMCPort
		dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField4
		dpuDevice.Status.PSID = ptr.To(redfishmock.DpuPSID74)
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

	prepareDPUDevicePSID := func() {
		dpuDevice := dpuDeviceObj(defaultDPUDeviceName)
		createObject(dpuDevice)

		patch := client.MergeFrom(dpuDevice.DeepCopy())
		dpuDevice.Status.PSID = ptr.To(redfishmock.DpuPSID74)
		Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())
	}

	createBlueFieldSoftware := func(pldmFwBundlePath string, withVersions bool) {
		spec := provisioningv1.BlueFieldSpec{
			OsIso: "https://test.com/os.iso",
		}
		if pldmFwBundlePath != "" {
			spec.PldmFwBundle = map[string]string{
				redfishmock.DpuPSID74: "https://test.com/fw.fwpkg",
			}
		}

		bfs := &provisioningv1.BlueFieldSoftware{
			ObjectMeta: metav1.ObjectMeta{
				Name:      defaultBlueFieldSWName,
				Namespace: testNS.Name,
			},
			Spec: spec,
		}
		createObject(bfs)

		patch := client.MergeFrom(bfs.DeepCopy())
		bfs.Status.Phase = provisioningv1.BlueFieldSoftwareReady
		if pldmFwBundlePath != "" {
			bfs.Status.DownloadedComponents.PldmFwBundle = map[string]string{redfishmock.DpuPSID74: pldmFwBundlePath}
		}
		if withVersions {
			bfs.Status.Versions = &provisioningv1.BluefieldSoftwareVersions{
				BluefieldSoftwareVersions: map[string]provisioningv1.BluefieldDeviceVersions{
					redfishmock.DpuPSID74: {
						BMCVersion:     targetBMCVersion,
						BMCErotVersion: targetBMCErotVersion,
						SBIOSVersion:   targetSBIOSVersion,
						BFNicFwVersion: targetBFNicFwVersion,
					},
				},
			}
		}
		Expect(k8sClient.Status().Patch(ctx, bfs, patch)).To(Succeed())
	}

	createTempPldmFwBundle := func() string {
		tmpFile, err := os.CreateTemp("", "pldm-fw-bundle-*.tar.gz")
		Expect(err).NotTo(HaveOccurred())
		_, err = tmpFile.Write([]byte("test-pldm-fw-bundle"))
		Expect(err).NotTo(HaveOccurred())
		Expect(tmpFile.Close()).To(Succeed())
		return tmpFile.Name()
	}

	It("should advance to PrepareBFB when no PLDM firmware bundle is configured", func() {
		createBlueFieldSoftware("", false)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUPrepareBFB))
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Reason", "NoPldmFwBundle"),
				HaveField("Status", metav1.ConditionTrue),
			),
		))
	})

	It("should skip firmware update when no PLDM bundle is configured for the DPUDevice PSID", func() {
		bfs := &provisioningv1.BlueFieldSoftware{
			ObjectMeta: metav1.ObjectMeta{
				Name:      defaultBlueFieldSWName,
				Namespace: testNS.Name,
			},
			Spec: provisioningv1.BlueFieldSpec{
				OsIso: "https://test.com/os.iso",
				PldmFwBundle: map[string]string{
					redfishmock.DpuPSID75: "https://test.com/fw.fwpkg",
				},
			},
		}
		createObject(bfs)
		prepareDPUDevicePSID()

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUPrepareBFB))
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Reason", "NoPldmFwBundleForPSID"),
				HaveField("Status", metav1.ConditionTrue),
			),
		))
	})

	It("should match PLDM bundle keys case-insensitively against the DPUDevice PSID", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)

		pldmPath := createTempPldmFwBundle()
		defer func() { _ = os.Remove(pldmPath) }()

		specPSID := "mt_0000001774"
		bfs := &provisioningv1.BlueFieldSoftware{
			ObjectMeta: metav1.ObjectMeta{
				Name:      defaultBlueFieldSWName,
				Namespace: testNS.Name,
			},
			Spec: provisioningv1.BlueFieldSpec{
				OsIso: "https://test.com/os.iso",
				PldmFwBundle: map[string]string{
					specPSID: "https://test.com/fw.fwpkg",
				},
			},
		}
		createObject(bfs)

		patch := client.MergeFrom(bfs.DeepCopy())
		bfs.Status.Phase = provisioningv1.BlueFieldSoftwareReady
		bfs.Status.DownloadedComponents.PldmFwBundle = map[string]string{specPSID: pldmPath}
		bfs.Status.Versions = &provisioningv1.BluefieldSoftwareVersions{
			BluefieldSoftwareVersions: map[string]provisioningv1.BluefieldDeviceVersions{
				specPSID: {
					BMCVersion:     targetBMCVersion,
					BMCErotVersion: targetBMCErotVersion,
					SBIOSVersion:   targetSBIOSVersion,
					BFNicFwVersion: targetBFNicFwVersion,
				},
			},
		}
		Expect(k8sClient.Status().Patch(ctx, bfs, patch)).To(Succeed())

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUPrepareBFB))
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Reason", "FirmwareVersionsMatch"),
				HaveField("Status", metav1.ConditionTrue),
			),
		))
	})

	It("should wait when DPUDevice PSID is unset", func() {
		createBlueFieldSoftware(createTempPldmFwBundle(), true)

		dpuDevice := dpuDeviceObj(defaultDPUDeviceName)
		createObject(dpuDevice)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).To(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Reason", "WaitingForPSID"),
				HaveField("Status", metav1.ConditionFalse),
			),
		))
	})

	It("should wait when PLDM is configured but BlueFieldSoftware is re-downloading", func() {
		bfs := &provisioningv1.BlueFieldSoftware{
			ObjectMeta: metav1.ObjectMeta{
				Name:      defaultBlueFieldSWName,
				Namespace: testNS.Name,
			},
			Spec: provisioningv1.BlueFieldSpec{
				OsIso: "https://test.com/os.iso",
				PldmFwBundle: map[string]string{
					redfishmock.DpuPSID74: "https://test.com/fw.fwpkg",
				},
			},
		}
		createObject(bfs)

		patch := client.MergeFrom(bfs.DeepCopy())
		bfs.Status.Phase = provisioningv1.BlueFieldSoftwareDownloading
		Expect(k8sClient.Status().Patch(ctx, bfs, patch)).To(Succeed())
		prepareDPUDevicePSID()

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).To(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Reason", "WaitingForPldmFwBundle"),
				HaveField("Status", metav1.ConditionFalse),
			),
		))
	})

	It("should wait when PLDM is configured, BlueFieldSoftware is Ready, but downloaded path is empty", func() {
		bfs := &provisioningv1.BlueFieldSoftware{
			ObjectMeta: metav1.ObjectMeta{
				Name:      defaultBlueFieldSWName,
				Namespace: testNS.Name,
			},
			Spec: provisioningv1.BlueFieldSpec{
				OsIso: "https://test.com/os.iso",
				PldmFwBundle: map[string]string{
					redfishmock.DpuPSID74: "https://test.com/fw.fwpkg",
				},
			},
		}
		createObject(bfs)

		patch := client.MergeFrom(bfs.DeepCopy())
		bfs.Status.Phase = provisioningv1.BlueFieldSoftwareReady
		Expect(k8sClient.Status().Patch(ctx, bfs, patch)).To(Succeed())
		prepareDPUDevicePSID()

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).To(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Reason", "WaitingForPldmFwBundle"),
				HaveField("Status", metav1.ConditionFalse),
			),
		))
	})

	It("should advance to PrepareBFB when firmware versions already match", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)

		pldmPath := createTempPldmFwBundle()
		defer func() { _ = os.Remove(pldmPath) }()
		createBlueFieldSoftware(pldmPath, true)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUPrepareBFB))
		Expect(status.Conditions).To(ContainElement(
			HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
		))
	})

	It("should not carry a left-over PLDM task id into PrepareBFB when FwBundleUpdated already landed", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)

		pldmPath := createTempPldmFwBundle()
		defer func() { _ = os.Remove(pldmPath) }()
		createBlueFieldSoftware(pldmPath, true)

		// FwBundleUpdated landed through the conditions write, but the status write that clears the
		// task id and moves to PrepareBFB did not.
		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		dpu.Status.RedfishTaskID = ptr.To("pldm-finished")
		cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), nil, "Updated", "PLDM Firmware Updated"))

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUPrepareBFB))
		Expect(status.RedfishTaskID).To(BeNil(), "OS install would poll the PLDM task as its own")
	})

	It("should return error when BlueFieldSoftware is not found", func() {
		dpu := dpuObj(defaultDPUName)
		dpu.Spec.BlueFieldSoftware = ptr.To("missing-bluefield-software")
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).To(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Reason", "BlueFieldSoftwareNotFound"),
			),
		))
	})

	It("should transition to DPUError when firmware update timeout is exceeded", func() {
		createBlueFieldSoftware("", false)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		dpu.Status.Conditions = []metav1.Condition{
			{
				Type:               provisioningv1.DPUCondInterfaceInitialized.String(),
				Status:             metav1.ConditionTrue,
				Reason:             provisioningv1.DPUCondInterfaceInitialized.String(),
				LastTransitionTime: metav1.NewTime(time.Now().Add(-2 * time.Hour)),
			},
			// A BMC task Exception refreshed FWConfigured moments ago; the deadline still applies.
			{
				Type:               provisioningv1.DPUCondFWConfigured.String(),
				Status:             metav1.ConditionFalse,
				Reason:             "FailedToUpdatePldmFwBundle",
				Message:            "task 410 is in Exception state",
				LastTransitionTime: metav1.NewTime(time.Now()),
			},
		}

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{
			Client: k8sClient,
			Options: dutil.DPUOptions{
				FirmwareUpdateTimeout: time.Hour,
			},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUError))
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Reason", "FirmwareUpdateTimeout"),
			),
		))
	})

	It("should submit PLDM firmware update when versions mismatch", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()
		mockServer.SetFirmwareVersions("old-bmc", "old-erot", "old-sbios", "old-nic")

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)

		pldmPath := createTempPldmFwBundle()
		defer func() { _ = os.Remove(pldmPath) }()
		createBlueFieldSoftware(pldmPath, true)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		createDPUWithStatus(dpu)

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.RedfishTaskID).NotTo(BeNil())
		Expect(*status.RedfishTaskID).To(Equal("0"))
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String()),
				HaveField("Reason", "Submitting"),
			),
		))
		Expect(mockServer.GetLastForceUpdate()).To(BeFalse())
	})

	It("should update using the PLDM bundle matching the DPUDevice PSID when multiple are configured", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()
		mockServer.SetFirmwareVersions("old-bmc", "old-erot", "old-sbios", "old-nic")

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)

		matchingPath := createTempPldmFwBundle()
		otherPath := createTempPldmFwBundle()
		defer func() {
			_ = os.Remove(matchingPath)
			_ = os.Remove(otherPath)
		}()

		bfs := &provisioningv1.BlueFieldSoftware{
			ObjectMeta: metav1.ObjectMeta{
				Name:      defaultBlueFieldSWName,
				Namespace: testNS.Name,
			},
			Spec: provisioningv1.BlueFieldSpec{
				OsIso: "https://test.com/os.iso",
				PldmFwBundle: map[string]string{
					redfishmock.DpuPSID74: "https://test.com/fw-bf4.fwpkg",
					redfishmock.DpuPSID75: "https://test.com/fw-other.fwpkg",
				},
			},
		}
		createObject(bfs)

		patch := client.MergeFrom(bfs.DeepCopy())
		bfs.Status.Phase = provisioningv1.BlueFieldSoftwareReady
		bfs.Status.DownloadedComponents.PldmFwBundle = map[string]string{
			redfishmock.DpuPSID74: matchingPath,
			redfishmock.DpuPSID75: otherPath,
		}
		bfs.Status.Versions = &provisioningv1.BluefieldSoftwareVersions{
			BluefieldSoftwareVersions: map[string]provisioningv1.BluefieldDeviceVersions{
				redfishmock.DpuPSID74: {
					BMCVersion:     targetBMCVersion,
					BMCErotVersion: targetBMCErotVersion,
					SBIOSVersion:   targetSBIOSVersion,
					BFNicFwVersion: targetBFNicFwVersion,
				},
				// Other PSID versions match the installed firmware. Using this
				// entry by mistake would skip the update instead of submitting it.
				redfishmock.DpuPSID75: {
					BMCVersion:     "old-bmc",
					BMCErotVersion: "old-erot",
					SBIOSVersion:   "old-sbios",
					BFNicFwVersion: "old-nic",
				},
			},
		}
		Expect(k8sClient.Status().Patch(ctx, bfs, patch)).To(Succeed())

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		createDPUWithStatus(dpu)

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.RedfishTaskID).NotTo(BeNil())
		Expect(*status.RedfishTaskID).To(Equal("0"))
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String()),
				HaveField("Reason", "Submitting"),
			),
		))
	})

	It("should force the PLDM firmware update when the DPU is annotated and versions mismatch", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()
		mockServer.SetFirmwareVersions("old-bmc", "old-erot", "old-sbios", "old-nic")

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)

		pldmPath := createTempPldmFwBundle()
		defer func() { _ = os.Remove(pldmPath) }()
		createBlueFieldSoftware(pldmPath, true)

		dpu := dpuObj(defaultDPUName)
		dpu.Annotations = map[string]string{cutil.DPUForceFwUpdateAnnotation: "true"}
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		createDPUWithStatus(dpu)

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.RedfishTaskID).NotTo(BeNil())
		Expect(mockServer.GetLastForceUpdate()).To(BeTrue())
	})

	It("should continue to PrepareBFB after PLDM firmware activation", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()
		mockServer.SetFirmwareVersions("old-bmc", "old-erot", "old-sbios", "old-nic")

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)

		pldmPath := createTempPldmFwBundle()
		defer func() { _ = os.Remove(pldmPath) }()
		createBlueFieldSoftware(pldmPath, true)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		createDPUWithStatus(dpu)

		ctrlCtx := &dutil.ControllerContext{Client: k8sClient}

		By("submitting PLDM firmware update")
		status, err := FirmwareUpdate(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.RedfishTaskID).NotTo(BeNil())

		By("monitoring task, activating pending bundle and shutting down the DPU Arm")
		dpu.Status = status
		status, err = FirmwareUpdate(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))

		By("moving to BMC Force Restart once the DPU Arm is powered off")
		dpu.Status = status
		status, err = FirmwareUpdate(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUBMCForceRestart))
		Expect(status.RedfishTaskID).To(BeNil())
		Expect(mockServer.GetBMCResetRequests()).To(Equal(0), "the firmware update itself must not touch Manager.Reset")
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Reason", "Updated"),
			),
		))
	})

	It("should clear per-update conditions before continuing to BMC Force Restart", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()
		mockServer.SetFirmwareVersions("old-bmc", "old-erot", "old-sbios", "old-nic")

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)

		pldmPath := createTempPldmFwBundle()
		defer func() { _ = os.Remove(pldmPath) }()
		createBlueFieldSoftware(pldmPath, true)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		createDPUWithStatus(dpu)

		ctrlCtx := &dutil.ControllerContext{Client: k8sClient}
		reconcile := func() provisioningv1.DPUStatus {
			status, _ := FirmwareUpdate(ctx, dpu, ctrlCtx)
			dpu.Status = status
			return status
		}

		By("running the update cycle through to BMC Force Restart")
		reconcile() // submit
		reconcile() // task complete, ArmShutdown
		status := reconcile()
		Expect(status.Phase).To(Equal(provisioningv1.DPUBMCForceRestart))
		Expect(mockServer.GetArmShutdownRequests()).To(Equal(1))

		By("clearing the per-cycle guards, keeping FwBundleActivated for the OS-install reboot")
		for _, cond := range []provisioningv1.DPUConditionType{
			provisioningv1.DPUCondFwBundleSubmitted,
			provisioningv1.DPUCondFwBundleArmShutdown,
		} {
			Expect(status.Conditions).NotTo(ContainElement(HaveField("Type", cond.String())),
				"%s must not survive the update cycle", cond)
		}
		Expect(status.Conditions).To(ContainElement(And(
			HaveField("Type", provisioningv1.DPUCondFwBundleActivated.String()),
			HaveField("Status", metav1.ConditionTrue),
			HaveField("Reason", "Activated"),
		)))
	})

	It("should not submit a firmware update when the BMC reports no installed version", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()
		// The BMC firmware inventory answers 200 with an empty Version, as it does while its
		// MCTP/PLDM version query is failing. Every other component matches the bundle.
		mockServer.SetFirmwareVersions("", targetBMCErotVersion, targetSBIOSVersion, targetBFNicFwVersion)

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)

		pldmPath := createTempPldmFwBundle()
		defer func() { _ = os.Remove(pldmPath) }()
		createBlueFieldSoftware(pldmPath, true)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(Equal("failed to check BMC firmware: firmware inventory entry has no version"))
		Expect(status.RedfishTaskID).To(BeNil())
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Reason", "FirmwareVersionCheckFailed"),
			),
		))
	})

	It("should retry OS installation when post-reboot verification cannot read a version", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()
		// The update landed - the device runs the bundle versions - but the BMC read comes
		// back empty because MCTP/PLDM is still flaking after the power cycle.
		mockServer.SetFirmwareVersions("", targetBMCErotVersion, targetSBIOSVersion, targetBFNicFwVersion)

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)

		pldmPath := createTempPldmFwBundle()
		defer func() { _ = os.Remove(pldmPath) }()
		createBlueFieldSoftware(pldmPath, true)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUOSInstalling
		dpu.Status.PreviousPhase = provisioningv1.DPURebooting
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(
			provisioningv1.DPUCondFwBundleUpdated.String(),
			nil,
			"Updated",
			"PLDM Firmware Updated",
		))

		ctrlCtx := &dutil.ControllerContext{Client: k8sClient}

		By("requeueing instead of treating the empty read as a mismatch")
		status, err := Installing(ctx, dpu, ctrlCtx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(Equal("failed to check BMC firmware: firmware inventory entry has no version"))
		Expect(status.RedfishTaskID).To(BeNil())
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Reason", "Updated"),
				HaveField("Status", metav1.ConditionTrue),
			),
		))

		By("retrying verification on the following reconcile")
		dpu.Status = status
		status, err = Installing(ctx, dpu, ctrlCtx)
		Expect(err).To(HaveOccurred())
		Expect(status.RedfishTaskID).To(BeNil())
		Expect(mockServer.GetArmShutdownRequests()).To(BeZero())
	})

	It("should report FirmwareVersionsMismatch from OSInstalling after reboot", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()
		mockServer.SetFirmwareVersions("old-bmc", "old-erot", "old-sbios", "old-nic")

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)

		pldmPath := createTempPldmFwBundle()
		defer func() { _ = os.Remove(pldmPath) }()
		createBlueFieldSoftware(pldmPath, true)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUOSInstalling
		dpu.Status.PreviousPhase = provisioningv1.DPURebooting
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(
			provisioningv1.DPUCondFwBundleUpdated.String(),
			nil,
			"Updated",
			"PLDM Firmware Updated",
		))

		status, err := Installing(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).To(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUError))
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleVerified.String()),
				HaveField("Reason", "FirmwareVersionsMismatch"),
			),
		))
	})

	It("should verify firmware versions before completing OSInstalling after reboot", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)

		pldmPath := createTempPldmFwBundle()
		defer func() { _ = os.Remove(pldmPath) }()
		createBlueFieldSoftware(pldmPath, true)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUOSInstalling
		dpu.Status.PreviousPhase = provisioningv1.DPURebooting
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		dpu.Status.AgentStatus = &provisioningv1.AgentStatus{LastStartupTime: ptr.To(metav1.Now())}
		cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(
			provisioningv1.DPUCondFwBundleActivated.String(),
			nil,
			"Activated",
			"Activated Pending Bundle",
		))

		status, err := Installing(ctx, dpu, &dutil.ControllerContext{
			Client:               k8sClient,
			DPUInProvisioningMap: dutil.NewDPUInProvisioningMap(1),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUConfig))
		Expect(status.Conditions).NotTo(ContainElement(HaveField("Type", provisioningv1.DPUCondFwBundleActivated.String())))
		Expect(dpu.Status.Conditions).NotTo(ContainElement(HaveField("Type", provisioningv1.DPUCondFwBundleActivated.String())))
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleVerified.String()),
				HaveField("Reason", "FirmwareVerified"),
				HaveField("Status", metav1.ConditionTrue),
			),
		))
	})

	It("should transition to PrepareBFB when bundle was activated on another reconcile", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)

		pldmPath := createTempPldmFwBundle()
		defer func() { _ = os.Remove(pldmPath) }()
		createBlueFieldSoftware(pldmPath, true)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(
			provisioningv1.DPUCondFwBundleUpdated.String(),
			nil,
			"Updated",
			"PLDM Firmware Updated",
		))

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUPrepareBFB))
		Expect(status.RebootStatus).To(BeNil())
	})

	It("should move to BMC Force Restart when a stale reconcile sees the finished update with the bundle activated", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)
		createBlueFieldSoftware(createTempPldmFwBundle(), true)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		// The conditions of a transition whose phase PATCH has not reached the cache yet.
		cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleUpdated.String(), nil, "Updated", "PLDM Firmware Updated"))
		cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleActivated.String(), nil, "Activated", "Activated Pending Bundle"))

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUBMCForceRestart))
		Expect(mockServer.GetBMCResetRequests()).To(Equal(0))
	})

	It("should move to BMC Force Restart when the bundle was activated on another reconcile", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()
		mockServer.SetFirmwareVersions("old-bmc", "old-erot", "old-sbios", "old-nic")

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)
		createBlueFieldSoftware(createTempPldmFwBundle(), true)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleSubmitted.String(), nil, "Submitting", "Submitting PLDM Firmware"))
		cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(provisioningv1.DPUCondFwBundleActivated.String(), nil, "Activated", "Activated Pending Bundle"))

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUBMCForceRestart))
		Expect(status.Conditions).NotTo(ContainElement(HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String())))
		Expect(status.Conditions).To(ContainElement(And(
			HaveField("Type", provisioningv1.DPUCondFwBundleActivated.String()),
			HaveField("Status", metav1.ConditionTrue),
		)))
	})

	It("should resubmit PLDM firmware update when the task is in Exception", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()
		mockServer.SetFirmwareVersions("old-bmc", "old-erot", "old-sbios", "old-nic")
		mockServer.SetTaskState("Exception")
		mockServer.SetTaskMessages([]map[string]interface{}{
			{
				"Message":         "The task with Id '0' has completed with errors.",
				"MessageId":       "TaskEvent.1.0.3.TaskAborted",
				"MessageSeverity": "Critical",
				"Resolution":      "None.",
			},
			{
				"Message":    "Transfer of image '26.08-0005' to 'BlueField_FW_CPU_0' failed.",
				"MessageId":  "Update.1.0.TransferFailed",
				"Resolution": "None.",
				"Severity":   "Critical",
			},
			{
				"Message":    "The resource property 'BlueField_FW_CPU_0' has detected errors of type 'Cannot execute command because device performing other critical tasks'.",
				"MessageId":  "ResourceEvent.1.0.ResourceErrorsDetected",
				"Resolution": "Retry firmware update operation",
				"Severity":   "Critical",
			},
		})

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)

		pldmPath := createTempPldmFwBundle()
		defer func() { _ = os.Remove(pldmPath) }()
		createBlueFieldSoftware(pldmPath, true)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(
			provisioningv1.DPUCondFwBundleSubmitted.String(),
			nil,
			"Submitting",
			"Submitting PLDM Firmware",
		))
		taskID := "0"
		dpu.Status.RedfishTaskID = &taskID

		ctrlCtx := &dutil.ControllerContext{Client: k8sClient}
		// The release of the failed task is written to the API, so the DPU must be stored.
		createDPUWithStatus(dpu)

		By("Exception drops the finished BMC task so firmware update can be POSTed again")
		status, err := FirmwareUpdate(ctx, dpu, ctrlCtx)
		Expect(err).To(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
		Expect(status.RedfishTaskID).To(BeNil())
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String()),
				HaveField("Status", metav1.ConditionFalse),
			),
		))
		exceptionMsg := "task 0 is in Exception state: The task with Id '0' has completed with errors.; Transfer of image '26.08-0005' to 'BlueField_FW_CPU_0' failed.; The resource property 'BlueField_FW_CPU_0' has detected errors of type 'Cannot execute command because device performing other critical tasks'."
		Expect(err).To(MatchError(ContainSubstring(exceptionMsg)))
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFWConfigured.String()),
				HaveField("Reason", "FailedToUpdatePldmFwBundle"),
				HaveField("Message", ContainSubstring(exceptionMsg)),
			),
		))

		By("next reconcile submits a new PLDM update")
		mockServer.SetTaskState("Completed")
		dpu.Status = status
		syncStatusToAPI(dpu)
		status, err = FirmwareUpdate(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
		Expect(status.RedfishTaskID).NotTo(BeNil())
	})

	It("should fail the firmware update without resubmitting when the task completed with Critical status", func() {
		mockServer := createBF4MockRedfishServer()
		defer mockServer.Stop()
		mockServer.SetFirmwareVersions("old-bmc", "old-erot", "old-sbios", "old-nic")
		mockServer.SetTaskState("Completed")
		mockServer.SetTaskStatus("Critical")
		mockServer.SetTaskMessages([]map[string]interface{}{
			{
				"Message":         "The task with Id '0' has completed with errors.",
				"MessageId":       "TaskEvent.1.0.3.TaskCompletedWarning",
				"MessageSeverity": "Critical",
				"Resolution":      "None.",
			},
			{
				"Message":    "Component image is identical.",
				"MessageId":  "Update.1.0.ComponentImageIsIdentical",
				"Resolution": "None.",
				"Severity":   "OK",
			},
			{
				"Message":    "Verification of image '26.11-0012' at 'BlueField_FW_CPU_0' failed.",
				"MessageId":  "Update.1.0.VerificationFailed",
				"Resolution": "None.",
				"Severity":   "Critical",
			},
		})

		createBMCAndMTLSSecretsForBF4(mockServer)
		prepareBF4DPUDevice(mockServer)

		pldmPath := createTempPldmFwBundle()
		defer func() { _ = os.Remove(pldmPath) }()
		createBlueFieldSoftware(pldmPath, true)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUDeviceName = defaultDPUDeviceName
		dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
		dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
		cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(
			provisioningv1.DPUCondFwBundleSubmitted.String(),
			nil,
			"Submitting",
			"Submitting PLDM Firmware",
		))
		taskID := "0"
		dpu.Status.RedfishTaskID = &taskID

		status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUError))
		Expect(status.RedfishTaskID).To(BeNil())
		criticalMsg := "task 0 completed with Critical status: The task with Id '0' has completed with errors.; Verification of image '26.11-0012' at 'BlueField_FW_CPU_0' failed."
		Expect(status.Conditions).To(ContainElement(
			And(
				HaveField("Type", provisioningv1.DPUCondFwBundleUpdated.String()),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", "PldmTaskCompletedWithCriticalStatus"),
				HaveField("Message", criticalMsg),
			),
		))
		Expect(mockServer.GetArmShutdownRequests()).To(Equal(0))
		Expect(mockServer.GetPldmMultipartPOSTs()).To(Equal(0))
	})

	Context("submitted firmware update task", func() {
		const lostTaskID = "lost-task"

		// prepareSubmittedUpdate puts the DPU where updatePldmFwBundle polls the BMC task it
		// submitted on an earlier reconcile.
		prepareSubmittedUpdate := func(mockServer *redfishmock.RedfishMockServer) *provisioningv1.DPU {
			mockServer.SetFirmwareVersions("old-bmc", "old-erot", "old-sbios", "old-nic")
			createBMCAndMTLSSecretsForBF4(mockServer)
			prepareBF4DPUDevice(mockServer)
			createBlueFieldSoftware(createTempPldmFwBundle(), true)

			dpu := dpuObj(defaultDPUName)
			dpu.Spec.DPUDeviceName = defaultDPUDeviceName
			dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
			dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
			dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
			cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(
				provisioningv1.DPUCondFwBundleSubmitted.String(),
				nil,
				"Submitting",
				"Submitting PLDM Firmware",
			))
			dpu.Status.RedfishTaskID = ptr.To(lostTaskID)
			return dpu
		}

		respondTaskNotFound := func(mockServer *redfishmock.RedfishMockServer) {
			mockServer.SetTaskHTTPResponse(404, `{"error":{"code":"Base.1.0.ResourceMissingAtURI"}}`)
		}

		It("should continue activation when the task is gone but the bundle is staged", func() {
			mockServer := createBF4MockRedfishServer()
			defer mockServer.Stop()

			dpu := prepareSubmittedUpdate(mockServer)
			mockServer.SetPendingFirmwareVersions(targetBMCVersion, targetBMCErotVersion, targetSBIOSVersion, targetBFNicFwVersion)
			respondTaskNotFound(mockServer)

			status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
			Expect(status.RedfishTaskID).To(HaveValue(Equal(lostTaskID)))
			Expect(status.Conditions).To(ContainElement(
				And(
					HaveField("Type", provisioningv1.DPUCondFwBundleArmShutdown.String()),
					HaveField("Status", metav1.ConditionTrue),
				),
			))
		})

		It("should resubmit the update when the task is gone and the staged firmware mismatches", func() {
			mockServer := createBF4MockRedfishServer()
			defer mockServer.Stop()

			dpu := prepareSubmittedUpdate(mockServer)
			mockServer.SetPendingFirmwareVersions("old-bmc", "old-erot", "old-sbios", "old-nic")
			respondTaskNotFound(mockServer)

			ctrlCtx := &dutil.ControllerContext{Client: k8sClient}
			// The release of the lost task is written to the API, so the DPU must be stored.
			createDPUWithStatus(dpu)
			status, err := FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).To(MatchError(ContainSubstring("firmware update task lost-task was not found")))
			Expect(err).To(MatchError(ContainSubstring("pending BMC firmware version old-bmc is not equal to " + targetBMCVersion)))
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(status.Conditions).To(ContainElement(
				And(
					HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String()),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", "FailedToUpdatePldmFwBundle"),
				),
			))

			By("submitting a replacement task on the next reconcile")
			mockServer.SetTaskHTTPResponse(0, "")
			dpu.Status = status
			syncStatusToAPI(dpu)
			status, err = FirmwareUpdate(ctx, dpu, ctrlCtx)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.RedfishTaskID).NotTo(BeNil())
		})

		It("should keep the task when it is gone and the BMC publishes no staged firmware", func() {
			mockServer := createBF4MockRedfishServer()
			defer mockServer.Stop()

			// No SetPendingFirmwareVersions: the BMC answers the _pending members with a
			// Redfish error, as one that does not implement them does.
			dpu := prepareSubmittedUpdate(mockServer)
			respondTaskNotFound(mockServer)

			status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).To(MatchError(ContainSubstring("failed to check pending BMC firmware")))
			Expect(status.RedfishTaskID).To(HaveValue(Equal(lostTaskID)))
			Expect(status.Conditions).To(ContainElement(
				And(
					HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String()),
					HaveField("Status", metav1.ConditionTrue),
				),
			))
		})

		It("should keep the task when the BMC fails the task query", func() {
			mockServer := createBF4MockRedfishServer()
			defer mockServer.Stop()

			dpu := prepareSubmittedUpdate(mockServer)
			mockServer.SetPendingFirmwareVersions(targetBMCVersion, targetBMCErotVersion, targetSBIOSVersion, targetBFNicFwVersion)
			mockServer.SetTaskHTTPResponse(500, `{"error":{"code":"Base.1.0.InternalError"}}`)

			status, err := FirmwareUpdate(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(rc.HasHTTPStatus(err, http.StatusInternalServerError)).To(BeTrue(), "expected a completed HTTP 500 task-query failure: %v", err)
			Expect(status.RedfishTaskID).To(HaveValue(Equal(lostTaskID)))
			Expect(status.Conditions).To(ContainElement(
				And(
					HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String()),
					HaveField("Status", metav1.ConditionTrue),
				),
			))
		})
	})

	Context("ERoT background copy status", func() {
		preparePldmUpdate := func(mockServer *redfishmock.RedfishMockServer) (*provisioningv1.DPU, string) {
			createBMCAndMTLSSecretsForBF4(mockServer)
			prepareBF4DPUDevice(mockServer)

			pldmPath := createTempPldmFwBundle()
			dpu := dpuObj(defaultDPUName)
			dpu.Spec.DPUDeviceName = defaultDPUDeviceName
			// updatePldmFwBundle does not need BlueFieldSoftware, but Create requires exactly one of
			// bfb/blueFieldSoftware; clear BFB via createDPUWithStatus by setting a software ref.
			dpu.Spec.BlueFieldSoftware = ptr.To(defaultBlueFieldSWName)
			dpu.Status.Phase = provisioningv1.DPUUpdateFirmware
			dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
			createDPUWithStatus(dpu)
			return dpu, pldmPath
		}

		It("should wait when ERoT background copy is not completed", func() {
			mockServer := createBF4MockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetErotBackgroundCopyStatus("InProgress")

			dpu, pldmPath := preparePldmUpdate(mockServer)
			defer func() { _ = os.Remove(pldmPath) }()

			status, err := updatePldmFwBundle(ctx, dpu, &dutil.ControllerContext{Client: k8sClient}, pldmPath, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(status.Phase).To(Equal(provisioningv1.DPUUpdateFirmware))
		})

		It("should submit PLDM update when ERoT background copy is completed", func() {
			mockServer := createBF4MockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetErotBackgroundCopyStatus("Completed")

			dpu, pldmPath := preparePldmUpdate(mockServer)
			defer func() { _ = os.Remove(pldmPath) }()

			status, err := updatePldmFwBundle(ctx, dpu, &dutil.ControllerContext{Client: k8sClient}, pldmPath, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.RedfishTaskID).NotTo(BeNil())
			Expect(status.Conditions).To(ContainElement(
				And(
					HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String()),
					HaveField("Reason", "Submitting"),
				),
			))
		})

		It("should not resubmit when redfishTaskId is durable but FwBundleSubmitted is missing", func() {
			// Simulates: BMC accepted multipart, immediate task-id persist succeeded, process
			// crashed before deferred Submitted condition landed.
			mockServer := createBF4MockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetErotBackgroundCopyStatus("Completed")
			mockServer.SetTaskState("Running")

			dpu, pldmPath := preparePldmUpdate(mockServer)
			defer func() { _ = os.Remove(pldmPath) }()
			dpu.Status.RedfishTaskID = ptr.To("already-accepted")
			// No FwBundleSubmitted condition — the old gate would POST again.

			before := mockServer.GetPldmMultipartPOSTs()
			status, err := updatePldmFwBundle(ctx, dpu, &dutil.ControllerContext{Client: k8sClient}, pldmPath, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(mockServer.GetPldmMultipartPOSTs()).To(Equal(before), "must poll existing task, not multipart POST again")
			Expect(status.RedfishTaskID).To(HaveValue(Equal("already-accepted")))
			Expect(status.Conditions).To(ContainElement(
				And(
					HaveField("Type", provisioningv1.DPUCondFwBundleSubmitted.String()),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Message", ContainSubstring("already accepted")),
				),
			))
		})

		It("should return error when ERoT chassis cannot be retrieved", func() {
			mockServer := createBF4MockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetErotChassisError(true)

			dpu, pldmPath := preparePldmUpdate(mockServer)
			defer func() { _ = os.Remove(pldmPath) }()

			status, err := updatePldmFwBundle(ctx, dpu, &dutil.ControllerContext{Client: k8sClient}, pldmPath, false)
			Expect(err).To(HaveOccurred())
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(status.Conditions).To(ContainElement(
				And(
					HaveField("Type", provisioningv1.DPUCondFWConfigured.String()),
					HaveField("Reason", "FailedToGetErotChassis"),
				),
			))
		})

		It("should return error when ERoT chassis Nvidia OEM is not found", func() {
			mockServer := createBF4MockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetErotChassisOemPresent(false)

			dpu, pldmPath := preparePldmUpdate(mockServer)
			defer func() { _ = os.Remove(pldmPath) }()

			status, err := updatePldmFwBundle(ctx, dpu, &dutil.ControllerContext{Client: k8sClient}, pldmPath, false)
			Expect(err).To(MatchError("ERoT chassis is not found"))
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(status.Conditions).To(ContainElement(
				And(
					HaveField("Type", provisioningv1.DPUCondFWConfigured.String()),
					HaveField("Reason", "ERoTChassisNotFound"),
				),
			))
		})

		It("should return error when ERoT background copy status is not found", func() {
			mockServer := createBF4MockRedfishServer()
			defer mockServer.Stop()
			mockServer.SetErotBackgroundCopyStatusPresent(false)

			dpu, pldmPath := preparePldmUpdate(mockServer)
			defer func() { _ = os.Remove(pldmPath) }()

			status, err := updatePldmFwBundle(ctx, dpu, &dutil.ControllerContext{Client: k8sClient}, pldmPath, false)
			Expect(err).To(MatchError("ERoT background copy status is not found"))
			Expect(status.RedfishTaskID).To(BeNil())
			Expect(status.Conditions).To(ContainElement(
				And(
					HaveField("Type", provisioningv1.DPUCondFWConfigured.String()),
					HaveField("Reason", "ERoTBackgroundCopyStatusNotFound"),
				),
			))
		})
	})

	Context("checkFirmwareUpdateTimeout", func() {
		It("should return nil when timeout is zero", func() {
			state := &provisioningv1.DPUStatus{}
			Expect(checkFirmwareUpdateTimeout(state, 0)).NotTo(HaveOccurred())
		})

		It("should return nil when InterfaceInitialized condition is missing", func() {
			state := &provisioningv1.DPUStatus{}
			cutil.SetDPUCondition(state, cutil.NewCondition(string(provisioningv1.DPUCondFWConfigured), nil, "Configured", ""))
			Expect(checkFirmwareUpdateTimeout(state, time.Hour)).NotTo(HaveOccurred())
		})

		It("should return nil when timeout has not been exceeded", func() {
			state := &provisioningv1.DPUStatus{}
			cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondInterfaceInitialized, "", ""))
			Expect(checkFirmwareUpdateTimeout(state, time.Hour)).NotTo(HaveOccurred())
		})

		It("should return error when timeout has been exceeded", func() {
			state := &provisioningv1.DPUStatus{
				Conditions: []metav1.Condition{
					{
						Type:               string(provisioningv1.DPUCondInterfaceInitialized),
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.Time{Time: time.Now().Add(-2 * time.Hour)},
						Reason:             string(provisioningv1.DPUCondInterfaceInitialized),
					},
				},
			}
			err := checkFirmwareUpdateTimeout(state, time.Hour)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("firmware update timeout exceeded"))
		})

		It("should return error when an in-phase PLDM failure keeps refreshing FWConfigured", func() {
			state := &provisioningv1.DPUStatus{
				Conditions: []metav1.Condition{
					{
						Type:               string(provisioningv1.DPUCondInterfaceInitialized),
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.Time{Time: time.Now().Add(-2 * time.Hour)},
						Reason:             string(provisioningv1.DPUCondInterfaceInitialized),
					},
					{
						Type:               string(provisioningv1.DPUCondFWConfigured),
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.Time{Time: time.Now().Add(-2 * time.Hour)},
						Reason:             string(provisioningv1.DPUCondFWConfigured),
					},
				},
			}

			// Each BMC task Exception flips FWConfigured to false, which rewrites its
			// LastTransitionTime. The deadline must survive an unbounded retry loop.
			for range 3 {
				cutil.SetDPUCondition(state, cutil.NewCondition(
					string(provisioningv1.DPUCondFWConfigured),
					pldmTaskExceptionError{taskID: "410"},
					"FailedToUpdatePldmFwBundle", ""))
				cutil.SetDPUCondition(state, cutil.NewCondition(
					string(provisioningv1.DPUCondFWConfigured), nil, "Activated", "Activated Pending Bundle"))
			}

			_, refreshed := cutil.GetDPUCondition(state, string(provisioningv1.DPUCondFWConfigured))
			Expect(refreshed.LastTransitionTime.Time).To(BeTemporally("~", time.Now(), time.Minute))

			err := checkFirmwareUpdateTimeout(state, time.Hour)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("firmware update timeout exceeded"))
		})
	})

	Context("lookupByPSID", func() {
		const (
			upperPSID = "MT_0000001774"
			lowerPSID = "mt_0000001774"
		)

		It("should prefer an exact match over a key differing only in case", func() {
			bundles := map[string]string{upperPSID: "upper", lowerPSID: "lower"}

			value, ok := lookupByPSID(bundles, lowerPSID)
			Expect(ok).To(BeTrue())
			Expect(value).To(Equal("lower"))

			value, ok = lookupByPSID(bundles, upperPSID)
			Expect(ok).To(BeTrue())
			Expect(value).To(Equal("upper"))
		})

		It("should resolve a key differing from the reported PSID only in case", func() {
			value, ok := lookupByPSID(map[string]string{lowerPSID: "bundle"}, upperPSID)
			Expect(ok).To(BeTrue())
			Expect(value).To(Equal("bundle"))
		})

		It("should resolve to the same key on every call when no key matches exactly", func() {
			// Neither key matches "Mt_0000001774" exactly and both match it case-insensitively,
			// so the fallback picks one. Repeated because ranging the map directly would return
			// either key at random, which would flash a different bundle across reconciles.
			bundles := map[string]string{upperPSID: "upper", lowerPSID: "lower"}
			for range 50 {
				value, ok := lookupByPSID(bundles, "Mt_0000001774")
				Expect(ok).To(BeTrue())
				Expect(value).To(Equal("upper"))
			}
		})

		It("should report a PSID that is absent", func() {
			_, ok := lookupByPSID(map[string]string{upperPSID: "upper"}, "MT_9999999999")
			Expect(ok).To(BeFalse())
		})

		It("should report a PSID against a nil map", func() {
			var bundles map[string]string
			_, ok := lookupByPSID(bundles, upperPSID)
			Expect(ok).To(BeFalse())
		})
	})
})
