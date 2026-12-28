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
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("validateIPRange", func() {
	ctx := context.Background()
	validate := func(reader client.Reader, start, end string, checkIPv6 bool) error {
		return (&DPUDiscoveryValidator{Reader: reader}).validateIPRange(ctx, provisioningv1.IPRange{StartIP: start, EndIP: end}, checkIPv6)
	}

	It("rejects when startIP > endIP", func() {
		err := validate(nil, "10.0.110.125", "10.0.110.120", true)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("startIP must be less than or equal to endIP"))
	})

	It("allows when startIP == endIP", func() {
		Expect(validate(nil, "10.0.110.120", "10.0.110.120", true)).To(Succeed())
	})

	It("allows when startIP < endIP", func() {
		Expect(validate(nil, "10.0.110.120", "10.0.110.125", true)).To(Succeed())
	})

	It("rejects invalid IPs", func() {
		Expect(validate(nil, "not-an-ip", "10.0.110.125", true)).NotTo(Succeed())
	})

	It("never reads the policy for an IPv4 range", func() {
		Expect(validate(failingReader{}, "10.0.110.120", "10.0.110.125", true)).To(Succeed())
	})

	DescribeTable("IPv6 ranges",
		func(policy operatorv1.IPFamilyPolicy, start, end string, checkIPv6 bool, wantErr string) {
			err := validate(readerWithPolicy(policy, ""), start, end, checkIPv6)
			if wantErr == "" {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(MatchError(ContainSubstring(wantErr)))
		},
		Entry("allowed under DualStack", operatorv1.IPFamilyPolicyDualStack, "fd00:10:110::201", "fd00:10:110::204", true, ""),
		Entry("allowed under IPv6", operatorv1.IPFamilyPolicyIPv6, "fd00:10:110::201", "fd00:10:110::204", true, ""),
		Entry("rejected under IPv4", operatorv1.IPFamilyPolicyIPv4, "fd00:10:110::201", "fd00:10:110::204", true,
			"an IPv6 discovery range needs ipFamilyPolicy IPv6 or DualStack"),
		Entry("rejected with no DPFOperatorConfig, which is IPv4", operatorv1.IPFamilyPolicy(""), "fd00:10:110::201", "fd00:10:110::204", true,
			"needs ipFamilyPolicy IPv6 or DualStack"),
		Entry("the largest one, a /112", operatorv1.IPFamilyPolicyDualStack, "fd00:10:110::", "fd00:10:110::ffff", true, ""),
		Entry("one address more than a /112", operatorv1.IPFamilyPolicyDualStack, "fd00:10:110::", "fd00:10:110::1:0", true,
			"an IPv6 range can hold at most 65536 addresses"),
		Entry("a /64", operatorv1.IPFamilyPolicyDualStack, "fd00:10:110::", "fd00:10:110::ffff:ffff:ffff:ffff", true,
			"an IPv6 range can hold at most 65536 addresses"),
		Entry("startIP after endIP", operatorv1.IPFamilyPolicyDualStack, "fd00:10:110::204", "fd00:10:110::201", true,
			"startIP must be less than or equal to endIP"),
		Entry("mixed families", operatorv1.IPFamilyPolicyDualStack, "10.0.110.120", "fd00:10:110::201", true,
			"startIP and endIP must be in the same IP family"),
		Entry("an unchanged range isn't checked again", operatorv1.IPFamilyPolicyIPv4, "fd00:10:110::201", "fd00:10:110::204", false, ""),
	)

	It("fails an IPv6 range when the policy can't be read", func() {
		Expect(validate(failingReader{}, "fd00:10:110::201", "fd00:10:110::204", true)).To(MatchError(ContainSubstring("the API server is unavailable")))
	})
})

var _ = Describe("DPUDiscovery IP range validation", func() {
	ctx := context.Background()

	It("rejects create when startIP is greater than endIP", func() {
		obj := &provisioningv1.DPUDiscovery{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "invalid-range",
				Namespace: "default",
			},
			Spec: provisioningv1.DPUDiscoverySpec{
				IPRangeSpec: provisioningv1.IPRangeValidationSpec{
					IPRange: provisioningv1.IPRange{
						StartIP: "10.0.110.125",
						EndIP:   "10.0.110.120",
					},
				},
			},
		}
		err := k8sClient.Create(ctx, obj)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("startIP must be less than or equal to endIP"))
	})

	It("allows create when startIP equals endIP", func() {
		obj := &provisioningv1.DPUDiscovery{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "valid-single-ip",
				Namespace: "default",
			},
			Spec: provisioningv1.DPUDiscoverySpec{
				IPRangeSpec: provisioningv1.IPRangeValidationSpec{
					IPRange: provisioningv1.IPRange{
						StartIP: "10.0.110.120",
						EndIP:   "10.0.110.120",
					},
				},
			},
		}
		err := k8sClient.Create(ctx, obj)
		Expect(err).NotTo(HaveOccurred())
	})

	It("allows create when startIP is less than endIP", func() {
		obj := &provisioningv1.DPUDiscovery{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "valid-range",
				Namespace: "default",
			},
			Spec: provisioningv1.DPUDiscoverySpec{
				IPRangeSpec: provisioningv1.IPRangeValidationSpec{
					IPRange: provisioningv1.IPRange{
						StartIP: "10.0.110.120",
						EndIP:   "10.0.110.125",
					},
				},
			},
		}
		err := k8sClient.Create(ctx, obj)
		Expect(err).NotTo(HaveOccurred())
	})
})

var _ = Describe("DPUDiscovery IPv6 ranges", func() {
	ctx := context.Background()
	discovery := func(name, start, end string) *provisioningv1.DPUDiscovery {
		return &provisioningv1.DPUDiscovery{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: provisioningv1.DPUDiscoverySpec{
				IPRangeSpec: provisioningv1.IPRangeValidationSpec{
					IPRange: provisioningv1.IPRange{StartIP: start, EndIP: end},
				},
			},
		}
	}
	create := func(obj *provisioningv1.DPUDiscovery) error {
		err := k8sClient.Create(ctx, obj)
		if err == nil {
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, obj)).To(Succeed()) })
		}
		return err
	}

	It("creates an IPv6 range under DualStack", func() {
		useDualStackForBMCs("")
		Expect(create(discovery("ipv6-dualstack", "fd00:10:110::201", "fd00:10:110::204"))).To(Succeed())
	})

	It("rejects an IPv6 range under IPv4", func() {
		Expect(create(discovery("ipv6-ipv4", "fd00:10:110::201", "fd00:10:110::204"))).To(MatchError(ContainSubstring(
			"an IPv6 discovery range needs ipFamilyPolicy IPv6 or DualStack")))
	})

	It("rejects an IPv6 range larger than a /112", func() {
		useDualStackForBMCs("")
		Expect(create(discovery("ipv6-too-large", "fd00:10:110::", "fd00:10:110::1:0"))).To(MatchError(ContainSubstring(
			"an IPv6 range can hold at most 65536 addresses")))
	})

	It("keeps an IPv6 range that is updated without changing the range", func() {
		useDualStackForBMCs("")
		obj := discovery("ipv6-update", "fd00:10:110::201", "fd00:10:110::204")
		Expect(create(obj)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		obj.Spec.ScanInterval = metav1.Duration{Duration: 30 * time.Minute}
		Expect(k8sClient.Update(ctx, obj)).To(Succeed())
	})

	DescribeTable("the API rejects IPv6 text that isn't a canonical global or unique-local address",
		func(start, end, wantErr string) {
			useDualStackForBMCs("")
			Expect(create(discovery("ipv6-cel", start, end))).To(MatchError(ContainSubstring(wantErr)))
		},
		Entry("not in canonical form", "fd00:10:110:0::201", "fd00:10:110::204", "an IPv6 startIP must be a global or unique-local address in canonical form"),
		Entry("upper case", "FD00:10:110::201", "fd00:10:110::204", "startIP in body should match"),
		Entry("link-local", "fe80::1", "fe80::4", "an IPv6 startIP must be a global or unique-local address in canonical form"),
		Entry("an IPv6 endIP that isn't canonical", "fd00:10:110::201", "fd00:10:110:0::204", "an IPv6 endIP must be a global or unique-local address in canonical form"),
		Entry("mixed families", "10.0.110.120", "fd00:10:110::204", "startIP and endIP must be in the same IP family"),
	)
})
