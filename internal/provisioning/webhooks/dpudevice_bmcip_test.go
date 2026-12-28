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

package webhooks

import (
	"context"
	"errors"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("DPUDevice validateBMCIPFamily", func() {
	ctx := context.Background()
	validate := func(reader client.Reader, oldIP, newIP *string) ([]string, error) {
		warnings, fieldErr := (&DPUDevice{Reader: reader}).validateBMCIPFamily(ctx, oldIP, newIP)
		if fieldErr != nil {
			return warnings, errors.New(fieldErr.Error())
		}
		return warnings, nil
	}

	It("admits an IPv4 BMC under every policy, even when the policy can't be read", func() {
		for _, reader := range []client.Reader{nil, failingReader{}, readerWithPolicy(operatorv1.IPFamilyPolicyIPv4, "")} {
			warnings, err := validate(reader, nil, ptr.To("10.0.110.122"))
			Expect(err).NotTo(HaveOccurred())
			Expect(warnings).To(BeEmpty())
		}
	})

	It("warns about an IPv4 BMC under DualStack when IPv4 BMCs have no registry address", func() {
		warnings, err := validate(readerWithPolicy(operatorv1.IPFamilyPolicyDualStack, ""), nil, ptr.To("10.0.110.122"))
		Expect(err).NotTo(HaveOccurred())
		Expect(warnings).To(ConsistOf(ContainSubstring("an IPv4 BMC downloads the BFB over IPv4")))
	})

	It("doesn't warn about an IPv4 BMC under DualStack when the IPv4 VIP is set", func() {
		warnings, err := validate(readerWithPolicy(operatorv1.IPFamilyPolicyDualStack, "10.0.110.10"), nil, ptr.To("10.0.110.122"))
		Expect(err).NotTo(HaveOccurred())
		Expect(warnings).To(BeEmpty())
	})

	DescribeTable("IPv6 BMCs",
		func(policy operatorv1.IPFamilyPolicy, oldIP, newIP *string, wantErr string) {
			_, err := validate(readerWithPolicy(policy, ""), oldIP, newIP)
			if wantErr == "" {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(MatchError(ContainSubstring(wantErr)))
		},
		Entry("allowed under DualStack", operatorv1.IPFamilyPolicyDualStack, nil, ptr.To("fd00:10:110::201"), ""),
		Entry("allowed under IPv6", operatorv1.IPFamilyPolicyIPv6, nil, ptr.To("fd00:10:110::201"), ""),
		Entry("rejected under IPv4", operatorv1.IPFamilyPolicyIPv4, nil, ptr.To("fd00:10:110::201"),
			"an IPv6 bmcIp needs ipFamilyPolicy IPv6 or DualStack"),
		Entry("rejected with no DPFOperatorConfig, which is IPv4", operatorv1.IPFamilyPolicy(""), nil, ptr.To("fd00:10:110::201"),
			"an IPv6 bmcIp needs ipFamilyPolicy IPv6 or DualStack"),
		Entry("a change within IPv6", operatorv1.IPFamilyPolicyDualStack, ptr.To("fd00:10:110::201"), ptr.To("fd00:10:110::202"), ""),
		Entry("a change from IPv4 to IPv6", operatorv1.IPFamilyPolicyDualStack, ptr.To("10.0.110.122"), ptr.To("fd00:10:110::201"),
			"bmcIp can change only within its IP family (IPv4)"),
		Entry("a change from IPv6 to IPv4", operatorv1.IPFamilyPolicyDualStack, ptr.To("fd00:10:110::201"), ptr.To("10.0.110.122"),
			"bmcIp can change only within its IP family (IPv6)"),
	)

	It("fails an IPv6 BMC when the policy can't be read", func() {
		_, err := validate(failingReader{}, nil, ptr.To("fd00:10:110::201"))
		Expect(err).To(MatchError(ContainSubstring("the API server is unavailable")))
	})
})

var _ = Describe("DPUDevice IPv6 bmcIp", func() {
	ctx := context.Background()
	device := func(name, bmcIP string) *provisioningv1.DPUDevice {
		return &provisioningv1.DPUDevice{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       provisioningv1.DPUDeviceSpec{SerialNumber: name, BMCIP: ptr.To(bmcIP)},
		}
	}
	create := func(obj *provisioningv1.DPUDevice) error {
		err := k8sClient.Create(ctx, obj)
		if err == nil {
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, obj)).To(Succeed()) })
		}
		return err
	}

	It("creates a device with an IPv6 bmcIp under DualStack", func() {
		useDualStackForBMCs("10.0.110.10")
		Expect(create(device("ipv6bmc1", "fd00:10:110::201"))).To(Succeed())
	})

	It("rejects an IPv6 bmcIp under IPv4", func() {
		Expect(create(device("ipv6bmc2", "fd00:10:110::201"))).To(MatchError(ContainSubstring(
			"an IPv6 bmcIp needs ipFamilyPolicy IPv6 or DualStack")))
	})

	It("rejects a change of the BMC's family, and allows a change within it", func() {
		useDualStackForBMCs("10.0.110.10")
		obj := device("ipv6bmc3", "fd00:10:110::201")
		Expect(create(obj)).To(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		obj.Spec.BMCIP = ptr.To("10.0.110.122")
		Expect(k8sClient.Update(ctx, obj)).To(MatchError(ContainSubstring("bmcIp can change only within its IP family (IPv6)")))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		obj.Spec.BMCIP = ptr.To("fd00:10:110::202")
		Expect(k8sClient.Update(ctx, obj)).To(Succeed())
	})

	DescribeTable("the API rejects a bmcIp that isn't an IPv4 address or a canonical global or unique-local IPv6 address",
		func(bmcIP string) {
			useDualStackForBMCs("10.0.110.10")
			Expect(create(device("ipv6bmc4", bmcIP))).To(MatchError(ContainSubstring(
				"bmcIp must be an IPv4 address, or a global or unique-local IPv6 address in canonical form")))
		},
		Entry("IPv6 not in canonical form", "fd00:10:110:0::201"),
		Entry("IPv6 in upper case", "FD00:10:110::201"),
		Entry("IPv6 link-local", "fe80::1"),
		Entry("IPv4-mapped IPv6", "::ffff:10.0.110.122"),
		Entry("not an address", "bmc-1"),
	)
})
