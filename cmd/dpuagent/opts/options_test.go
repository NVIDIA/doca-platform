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

package opts

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestOpts(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "dpuagent opts")
}

var _ = Describe("Options.Validate SPIFFE mode", func() {
	// validSpiffe returns Options that pass Validate, so each case can mutate a
	// single field to drive exactly one failure branch.
	validSpiffe := func() Options {
		return Options{
			SpiffeMode:        true,
			Kubeconfig:        DefaultKubeconfig,
			TokenFilePath:     "/var/lib/dpf/dpuagent/spiffe/token",
			DPUName:           "dpu",
			DPUUID:            "uid",
			DPUFlavor:         "/tmp/flavor.yaml",
			KubeadmSecretName: "secret",
			NICDeviceCount:    DefaultNICDeviceCount,
		}
	}

	DescribeTable("rejects invalid SPIFFE option combinations",
		func(mutate func(*Options), wantErr string) {
			o := validSpiffe()
			mutate(&o)
			Expect(o.Validate()).To(MatchError(ContainSubstring(wantErr)))
		},
		Entry("bootstrap-kubeconfig set with SPIFFE", func(o *Options) {
			o.BootstrapKubeconfig = "/tmp/bootstrap"
		}, "bootstrap-kubeconfig cannot be used with SPIFFE mode"),
		Entry("kubeconfig empty in SPIFFE mode", func(o *Options) {
			o.Kubeconfig = ""
		}, "kubeconfig is required in SPIFFE mode"),
		Entry("token-file-path empty in SPIFFE mode", func(o *Options) {
			o.TokenFilePath = ""
		}, "token-file-path is required in SPIFFE mode"),
	)

	It("does not require --dpuflavor", func() {
		o := validSpiffe()
		o.DPUFlavor = ""
		Expect(o.Validate()).To(Succeed())
	})

	It("accepts SpiffeMode combined with ZeroTrustMode", func() {
		o := validSpiffe()
		o.ZeroTrustMode = true
		Expect(o.Validate()).To(Succeed())
		Expect(o.SpiffeMode).To(BeTrue())
		Expect(o.ZeroTrustMode).To(BeTrue())
	})
})

var _ = Describe("Options IP family policy", func() {
	// validZeroTrust returns Options that pass Validate in zero-trust mode.
	validZeroTrust := func() Options {
		return Options{
			ZeroTrustMode:       true,
			BootstrapKubeconfig: "/var/lib/dpf/dpuagent/bootstrap-kubeconfig",
			CertDir:             "/var/lib/dpf/dpuagent/certs",
			DPUName:             "dpu",
			DPUUID:              "uid",
			KubeadmSecretName:   "secret",
			NICDeviceCount:      DefaultNICDeviceCount,
		}
	}

	DescribeTable("validates --ip-family-policy",
		func(zeroTrust bool, policy, wantErr string) {
			o := validZeroTrust()
			o.ZeroTrustMode = zeroTrust
			o.IPFamilyPolicy = policy
			if wantErr == "" {
				Expect(o.Validate()).To(Succeed())
				return
			}
			Expect(o.Validate()).To(MatchError(ContainSubstring(wantErr)))
		},
		Entry("unset, as cloud-init leaves it for IPv4", true, "", ""),
		Entry("IPv4", true, "IPv4", ""),
		Entry("IPv6 in zero-trust mode", true, "IPv6", ""),
		Entry("DualStack in zero-trust mode", true, "DualStack", ""),
		Entry("IPv6 outside zero-trust mode", false, "IPv6", "requires zero-trust mode"),
		Entry("an unknown value", true, "IPv5", "must be IPv4, IPv6 or DualStack"),
		Entry("a lowercase value", true, "ipv6", "must be IPv4, IPv6 or DualStack"),
	)

	DescribeTable("lets only IPv4 skip kubelet configuration",
		func(policy, wantErr string) {
			o := validZeroTrust()
			o.IPFamilyPolicy = policy
			o.SkipConfigureKubelet = true
			if wantErr == "" {
				Expect(o.Validate()).To(Succeed())
				return
			}
			Expect(o.Validate()).To(MatchError(ContainSubstring(wantErr)))
		},
		Entry("IPv4", "IPv4", ""),
		Entry("IPv6", "IPv6", "requires the agent to configure kubelet"),
		Entry("DualStack", "DualStack", "requires the agent to configure kubelet"),
	)

	DescribeTable("reports the policy, IPv4 when unset, and whether oob_net0 has IPv6",
		func(policy, wantPolicy string, wantIPv6 bool) {
			o := Options{IPFamilyPolicy: policy}
			Expect(string(o.GetIPFamilyPolicy())).To(Equal(wantPolicy))
			Expect(o.UsesIPv6()).To(Equal(wantIPv6))
		},
		Entry("unset", "", "IPv4", false),
		Entry("IPv4", "IPv4", "IPv4", false),
		Entry("IPv6", "IPv6", "IPv6", true),
		Entry("DualStack", "DualStack", "DualStack", true),
	)
})
