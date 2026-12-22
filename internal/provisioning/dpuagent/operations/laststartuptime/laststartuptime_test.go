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

package laststartuptime

import (
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/cmd/dpuagent/opts"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/statusmanager"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("ReportLastStartupTime Operation", func() {
	It("should never be skipped", func() {
		operation := &ReportLastStartupTime{}
		Expect(operation.ShouldSkip(&operations.Context{})).To(BeFalse())
	})

	It("should always update status before continue", func() {
		operation := &ReportLastStartupTime{}
		Expect(operation.ShouldUpdateStatusBeforeContinue(&operations.Context{})).To(BeTrue())
	})

	DescribeTable("sets LastStartupTime and announces OOB reporting only on supported DPUs",
		func(options opts.Options, wantOOB bool) {
			optCtx := &operations.Context{
				Options: options,
				Status:  statusmanager.New(nil, "", "", ""),
			}
			Expect((&ReportLastStartupTime{}).Execute(ctx, optCtx)).To(Succeed())
			status := optCtx.Status.GetLocal()
			Expect(status.LastStartupTime).NotTo(BeNil())
			if wantOOB {
				Expect(status.OOBNetwork).To(Equal(&provisioningv1.OOBNetworkStatus{}))
			} else {
				Expect(status.OOBNetwork).To(BeNil())
			}
		},
		Entry("Zero Trust with implicit IPv4", opts.Options{ZeroTrustMode: true}, true),
		Entry("Zero Trust IPv4 on BlueField4", opts.Options{ZeroTrustMode: true, IPFamilyPolicy: "IPv4", DPUType: string(provisioningv1.DPUTypeBlueField4)}, true),
		Entry("Zero Trust IPv4 without kubelet configuration", opts.Options{ZeroTrustMode: true, SkipConfigureKubelet: true}, true),
		Entry("Zero Trust IPv6", opts.Options{ZeroTrustMode: true, IPFamilyPolicy: "IPv6"}, true),
		Entry("Zero Trust DualStack", opts.Options{ZeroTrustMode: true, IPFamilyPolicy: "DualStack"}, true),
		Entry("host-trusted", opts.Options{}, false),
		Entry("Zero Trust on BlueField4CMX", opts.Options{ZeroTrustMode: true, DPUType: string(provisioningv1.DPUTypeBlueField4CMX)}, false),
	)

	It("keeps a completed local OOB check even when it found no addresses", func() {
		optCtx := &operations.Context{
			Options: opts.Options{ZeroTrustMode: true},
			Status:  statusmanager.New(nil, "", "", ""),
		}
		report := &provisioningv1.OOBNetworkStatus{Addresses: &[]provisioningv1.OOBAddress{}}
		optCtx.Status.UpdateLocal(func(s *provisioningv1.AgentStatus) { s.OOBNetwork = report.DeepCopy() })

		Expect((&ReportLastStartupTime{}).Execute(ctx, optCtx)).To(Succeed())
		status := optCtx.Status.GetLocal()
		Expect(status.LastStartupTime).NotTo(BeNil())
		Expect(status.OOBNetwork).To(Equal(report))
	})
})
