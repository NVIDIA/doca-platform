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

package configfw

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	hostutil "github.com/nvidia/doca-platform/internal/provisioning/hostagent/util"

	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// fakeFlint is a stand-in for the flint tool. It prints the firmware release
// date that the test passes in FAKE_FW_RELEASE_DATE.
const fakeFlint = `#!/bin/sh
echo "FW Release Date:       ${FAKE_FW_RELEASE_DATE}"
`

// TestHandleReportsThePhaseToTheController checks that the handler never
// changes the phase of the DPU. A firmware that is too old is reported on
// the FWConfigured and Error conditions, and the DPU controller turns the
// Error condition into the Error phase. A release date that cannot be read
// is retried, so it is reported on FWConfigured only.
func TestHandleReportsThePhaseToTheController(t *testing.T) {
	const (
		namespace    = "dpf-operator-system"
		deviceName   = "device-1"
		serialNumber = "MT0000X00000"
	)

	binDir := t.TempDir()
	g := NewWithT(t)
	g.Expect(os.WriteFile(filepath.Join(binDir, "flint"), []byte(fakeFlint),
		0o755)).To(Succeed())
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	tests := []struct {
		name            string
		fwReleaseDate   string
		wantErr         bool
		wantFWStatus    metav1.ConditionStatus
		wantFWReason    string
		wantErrorIsTrue bool
	}{
		{
			name:            "firmware older than April 2024",
			fwReleaseDate:   "1.6.2023",
			wantErr:         true,
			wantFWStatus:    metav1.ConditionFalse,
			wantFWReason:    unsupportedFWVersionReason,
			wantErrorIsTrue: true,
		},
		{
			name:            "unreadable firmware release date",
			fwReleaseDate:   "not-a-date",
			wantErr:         true,
			wantFWStatus:    metav1.ConditionFalse,
			wantFWReason:    "FailedToGetFWReleaseDate",
			wantErrorIsTrue: false,
		},
		{
			name:            "supported firmware",
			fwReleaseDate:   "1.6.2025",
			wantErr:         false,
			wantFWStatus:    metav1.ConditionTrue,
			wantFWReason:    condition,
			wantErrorIsTrue: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			t.Setenv("FAKE_FW_RELEASE_DATE", tt.fwReleaseDate)

			scheme := runtime.NewScheme()
			g.Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
			device := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      deviceName,
					Namespace: namespace,
				},
			}
			handler := NewHandler(
				fake.NewClientBuilder().WithScheme(scheme).
					WithObjects(device).Build(),
				// getDevice returns the PCI device of the DPU under test.
				func(string) (hostutil.Device, bool) {
					return hostutil.Device{
						Address:      "0000:4d:00",
						SerialNumber: serialNumber,
					}, true
				},
			)
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu-1",
					Namespace: namespace,
				},
				Spec: provisioningv1.DPUSpec{
					DPUDeviceName: deviceName,
					SerialNumber:  serialNumber,
				},
				Status: provisioningv1.DPUStatus{
					Phase:          provisioningv1.DPUConfigFWParameters,
					DeploymentMode: provisioningv1.DeploymentModeHostTrusted,
				},
			}

			status, _, err := handler.Handle(context.Background(), dpu)

			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}
			g.Expect(status.Phase).To(
				Equal(provisioningv1.DPUConfigFWParameters),
				"the handler does not change the phase")

			fwConfigured := meta.FindStatusCondition(status.Conditions,
				condition)
			g.Expect(fwConfigured).NotTo(BeNil())
			g.Expect(fwConfigured.Status).To(Equal(tt.wantFWStatus))
			g.Expect(fwConfigured.Reason).To(Equal(tt.wantFWReason))

			errorCondition := meta.FindStatusCondition(status.Conditions,
				string(provisioningv1.DPUCondError))
			if !tt.wantErrorIsTrue {
				g.Expect(errorCondition).To(BeNil())
				return
			}
			g.Expect(errorCondition).NotTo(BeNil())
			g.Expect(errorCondition.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(errorCondition.Reason).To(
				Equal(unsupportedFWVersionReason))
			g.Expect(errorCondition.Message).To(
				Equal(fwConfigured.Message))
		})
	}
}
