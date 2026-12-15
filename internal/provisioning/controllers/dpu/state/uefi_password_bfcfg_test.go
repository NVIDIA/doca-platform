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

package state

import (
	"context"
	"slices"
	"strings"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rfclient "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestFlavorForUEFIPassword checks which DPUFlavor bf.cfg parameters DPF leaves out: every parameter that
// names a UEFI password key, in any shell form, only when DPF sets the device's UEFI password. Other
// parameters, such as UPDATE_ATF_UEFI, stay.
func TestFlavorForUEFIPassword(t *testing.T) {
	const namespace = "dpf-operator-system"
	flavorParams := []string{
		"ubuntu_PASSWORD=$1$hash",
		"UEFI_PASSWORD=bluefield",
		"WITH_NIC_FW_UPDATE=yes",
		" NEW_UEFI_PASSWORD = Value=With=Equals ",
		"CTL_DELETE_UEFI_PASSWORD=no",
		"export NEW_UEFI_PASSWORD=Exported-Value-1x",
		"readonly NEW_UEFI_PASSWORD=Readonly-Value-1x",
		"export -- NEW_UEFI_PASSWORD=Export-Dashes-1x",
		"A=1; UEFI_PASSWORD=Statement-Value-1x",
		"B=2\nCTL_DELETE_UEFI_PASSWORD=yes",
		"UPDATE_ATF_UEFI=yes",
		"UEFI_PASSWORD_HINT=kept",
	}
	keptParams := []string{"ubuntu_PASSWORD=$1$hash", "WITH_NIC_FW_UPDATE=yes", "UPDATE_ATF_UEFI=yes", "UEFI_PASSWORD_HINT=kept"}

	secret := func(name, uefiPassword string) *corev1.Secret {
		data := map[string][]byte{rfclient.BMCSharedPasswordKey: []byte("bmc-password")}
		if uefiPassword != "" {
			data[rfclient.UEFIPasswordKey] = []byte(uefiPassword)
		}
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Data: data}
	}

	for _, tc := range []struct {
		name             string
		installInterface provisioningv1.DPUInstallInterfaceType
		deploymentMode   provisioningv1.DeploymentMode
		dpuType          provisioningv1.DPUType
		specSecret       string
		heldSecret       string
		stagedSecret     string
		wantErr          bool
		params           []string
		deviceSecret     string
		secrets          []client.Object
		wantParams       []string
		wantEvent        bool
	}{
		{
			name:             "DPF manages the UEFI password: the keys are left out",
			installInterface: provisioningv1.InstallViaRedFish,
			params:           flavorParams,
			deviceSecret:     "dpu-1-bmc-v1",
			secrets:          []client.Object{secret("dpu-1-bmc-v1", "Dpf-Uefi-Test-1x")},
			wantParams:       keptParams,
			wantEvent:        true,
		},
		{
			name:             "a zero-trust deployment: the keys are left out",
			installInterface: provisioningv1.InstallViaRedFish,
			deploymentMode:   provisioningv1.DeploymentModeZeroTrust,
			params:           flavorParams,
			deviceSecret:     "dpu-1-bmc-v1",
			secrets:          []client.Object{secret("dpu-1-bmc-v1", "Dpf-Uefi-Test-1x")},
			wantParams:       keptParams,
			wantEvent:        true,
		},
		{
			name:             "a host-trusted deployment: the keys stay, whatever the install interface",
			installInterface: provisioningv1.InstallViaRedFish,
			deploymentMode:   provisioningv1.DeploymentModeHostTrusted,
			params:           flavorParams,
			deviceSecret:     "dpu-1-bmc-v1",
			secrets:          []client.Object{secret("dpu-1-bmc-v1", "Dpf-Uefi-Test-1x")},
			wantParams:       flavorParams,
		},
		{
			name:             "the shared Secret has uefiPassword",
			installInterface: provisioningv1.InstallViaRedFish,
			params:           flavorParams,
			secrets:          []client.Object{secret(rfclient.BMCPasswordSecret, "Dpf-Uefi-Test-1x")},
			wantParams:       keptParams,
			wantEvent:        true,
		},
		{
			name:             "the Secret has no uefiPassword: the keys stay",
			installInterface: provisioningv1.InstallViaRedFish,
			params:           flavorParams,
			deviceSecret:     "dpu-1-bmc-v1",
			secrets:          []client.Object{secret("dpu-1-bmc-v1", "")},
			wantParams:       flavorParams,
		},
		{
			name:             "the Secret the device names is gone: an error, so that the BFB waits for it",
			installInterface: provisioningv1.InstallViaRedFish,
			params:           flavorParams,
			deviceSecret:     "dpu-1-bmc-v1",
			wantErr:          true,
		},
		{
			name:             "the device names no Secret and the shared Secret is gone: the keys stay",
			installInterface: provisioningv1.InstallViaRedFish,
			params:           flavorParams,
			wantParams:       flavorParams,
		},
		{
			name:             "a rotation to a Secret with uefiPassword: the keys are left out",
			installInterface: provisioningv1.InstallViaRedFish,
			params:           flavorParams,
			deviceSecret:     "dpu-1-bmc-v1",
			specSecret:       "dpu-1-bmc-v2",
			secrets: []client.Object{
				secret("dpu-1-bmc-v1", ""),
				secret("dpu-1-bmc-v2", "Dpf-Uefi-Test-1x"),
			},
			wantParams: keptParams,
			wantEvent:  true,
		},
		{
			name:             "a rotation away from a Secret with uefiPassword: the keys are left out",
			installInterface: provisioningv1.InstallViaRedFish,
			params:           flavorParams,
			deviceSecret:     "dpu-1-bmc-v1",
			specSecret:       "dpu-1-bmc-v2",
			secrets: []client.Object{
				secret("dpu-1-bmc-v1", "Dpf-Uefi-Test-1x"),
				secret("dpu-1-bmc-v2", ""),
			},
			wantParams: keptParams,
			wantEvent:  true,
		},
		{
			name:             "DPF holds the UEFI password, although no Secret has uefiPassword now: the keys are left out",
			installInterface: provisioningv1.InstallViaRedFish,
			params:           flavorParams,
			deviceSecret:     "dpu-1-bmc-v2",
			heldSecret:       "dpu-1-bmc-v1",
			secrets:          []client.Object{secret("dpu-1-bmc-v2", "")},
			wantParams:       keptParams,
			wantEvent:        true,
		},
		{
			name:             "a UEFI password change waits for a reboot: the keys are left out",
			installInterface: provisioningv1.InstallViaRedFish,
			params:           flavorParams,
			deviceSecret:     "dpu-1-bmc-v3",
			stagedSecret:     "dpu-1-bmc-v2",
			secrets:          []client.Object{secret("dpu-1-bmc-v3", "")},
			wantParams:       keptParams,
			wantEvent:        true,
		},
		{
			name:             "a BlueField-4 CMX, whose UEFI password DPF does not set: the keys stay",
			installInterface: provisioningv1.InstallViaRedFish,
			dpuType:          provisioningv1.DPUTypeBlueField4CMX,
			params:           flavorParams,
			deviceSecret:     "dpu-1-bmc-v1",
			secrets:          []client.Object{secret("dpu-1-bmc-v1", "Dpf-Uefi-Test-1x")},
			wantParams:       flavorParams,
		},
		{
			name:             "a host agent install: the keys stay",
			installInterface: provisioningv1.InstallViaHostAgent,
			params:           flavorParams,
			deviceSecret:     "dpu-1-bmc-v1",
			secrets:          []client.Object{secret("dpu-1-bmc-v1", "Dpf-Uefi-Test-1x")},
			wantParams:       flavorParams,
		},
		{
			name:             "no UEFI password keys: nothing is read or changed",
			installInterface: provisioningv1.InstallViaRedFish,
			params:           keptParams,
			deviceSecret:     "dpu-1-bmc-v1",
			wantParams:       keptParams,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatalf("building scheme: %v", err)
			}
			recorder := record.NewFakeRecorder(10)
			ctrlCtx := &dutil.ControllerContext{
				Client:   fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc.secrets...).Build(),
				Options:  dutil.DPUOptions{DPUInstallInterface: string(tc.installInterface), DeploymentMode: string(tc.deploymentMode)},
				Recorder: recorder,
			}
			dpu := &provisioningv1.DPU{ObjectMeta: metav1.ObjectMeta{Name: "dpu-1", Namespace: namespace}}
			dpuDevice := &provisioningv1.DPUDevice{ObjectMeta: metav1.ObjectMeta{Name: "dpu-1", Namespace: namespace}}
			dpuDevice.Status.DPUType = tc.dpuType
			if tc.deviceSecret != "" {
				dpuDevice.Status.BMCCredentialSecretName = ptr.To(tc.deviceSecret)
			}
			if tc.specSecret != "" {
				dpuDevice.Spec.BMCCredentialSecretName = ptr.To(tc.specSecret)
			}
			if tc.heldSecret != "" {
				dpuDevice.Status.UEFIPasswordSecretName = ptr.To(tc.heldSecret)
			}
			if tc.stagedSecret != "" {
				dpuDevice.Status.UEFIPasswordStagedSecretName = ptr.To(tc.stagedSecret)
			}
			flavor := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{Name: "flavor-1", Namespace: namespace},
				Spec:       provisioningv1.DPUFlavorSpec{BFCfgParameters: slices.Clone(tc.params)},
			}

			got, err := flavorForUEFIPassword(context.Background(), ctrlCtx, dpu, dpuDevice, flavor)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("flavorForUEFIPassword = %q, want an error", got.Spec.BFCfgParameters)
				}
				return
			}
			if err != nil {
				t.Fatalf("flavorForUEFIPassword: %v", err)
			}
			if !slices.Equal(got.Spec.BFCfgParameters, tc.wantParams) {
				t.Fatalf("bfcfgParameters = %q, want %q", got.Spec.BFCfgParameters, tc.wantParams)
			}
			if !slices.Equal(flavor.Spec.BFCfgParameters, tc.params) {
				t.Fatalf("the DPUFlavor itself changed to %q", flavor.Spec.BFCfgParameters)
			}

			var events []string
			for len(recorder.Events) > 0 {
				events = append(events, <-recorder.Events)
			}
			if !tc.wantEvent {
				if len(events) != 0 {
					t.Fatalf("events = %q, want none", events)
				}
				return
			}
			if len(events) != 1 || !strings.HasPrefix(events[0], "Warning "+ReasonUEFIPasswordBFCfgKeysRemoved) {
				t.Fatalf("events = %q, want one %s Warning", events, ReasonUEFIPasswordBFCfgKeysRemoved)
			}
			for _, key := range uefiPasswordBFCfgKeys {
				if !strings.Contains(events[0], key) {
					t.Fatalf("event %q does not name %s", events[0], key)
				}
			}
			for _, value := range []string{"bluefield", "Value=With=Equals", "Exported-Value-1x", "Readonly-Value-1x", "Export-Dashes-1x", "Statement-Value-1x"} {
				if strings.Contains(events[0], value) {
					t.Fatalf("event %q contains the value %q", events[0], value)
				}
			}
		})
	}
}
