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

package dpudevice

import (
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// TestBMCIPLabelValueText checks the BMC IP label written for a BMC address: IPv4 as before, IPv6
// in the label form, and text that isn't an address as before.
func TestBMCIPLabelValueText(t *testing.T) {
	g := NewWithT(t)
	g.Expect(bmcIPLabelValue("10.0.110.122")).To(Equal("10.0.110.122"))
	g.Expect(bmcIPLabelValue("fd00:10:110::201")).To(Equal("fd00-0010-0110-0000-0000-0000-0000-0201"))
	g.Expect(bmcIPLabelValue("not-an-ip")).To(Equal("not-an-ip"))
}

// TestBMCServerCertNeedsInvalidationIPv6 checks the "BMC IP change already handled" marker: the label
// matches status.bmcIp when it holds the label form of the address.
func TestBMCServerCertNeedsInvalidationIPv6(t *testing.T) {
	device := func(bmcIP, label string) *provisioningv1.DPUDevice {
		return &provisioningv1.DPUDevice{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{cutil.DPUDeviceBMCIPLabel: label}},
			Status:     provisioningv1.DPUDeviceStatus{BMCIP: ptr.To(bmcIP)},
		}
	}
	tests := []struct {
		name  string
		dev   *provisioningv1.DPUDevice
		stale bool
	}{
		{name: "IPv4, label matches", dev: device("10.0.110.122", "10.0.110.122"), stale: false},
		{name: "IPv4, label of the old address", dev: device("10.0.110.123", "10.0.110.122"), stale: true},
		{name: "IPv6, label in the label form", dev: device("fd00:10:110::201", "fd00-0010-0110-0000-0000-0000-0000-0201"), stale: false},
		{name: "IPv6, label of the old address", dev: device("fd00:10:110::202", "fd00-0010-0110-0000-0000-0000-0000-0201"), stale: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			NewWithT(t).Expect(bmcServerCertNeedsInvalidation(tt.dev)).To(Equal(tt.stale))
		})
	}
}
