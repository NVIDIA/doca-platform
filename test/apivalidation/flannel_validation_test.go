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

package apivalidation_test

import (
	"strings"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const flannelValidationLabel = "flannel-validation"

var _ = Describe("Flannel address family validation", func() {
	var (
		ns     *corev1.Namespace
		config *operatorv1.DPFOperatorConfig
	)
	BeforeEach(func() {
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "flannel-validation-"}}
		Expect(testClient.Create(ctx, ns)).To(Succeed())
		config = getMinimalDPFOperatorConfig(ns.Name)
		config.Labels = map[string]string{flannelValidationLabel: ns.Name}
	})
	AfterEach(func() {
		Expect(testutils.CleanupWithLabelAndWait(ctx, testClient, labels.SelectorFromSet(map[string]string{flannelValidationLabel: ns.Name}), &operatorv1.DPFOperatorConfigList{})).To(Succeed())
		Expect(testClient.Delete(ctx, ns)).To(Succeed())
	})
	DescribeTable("validate IPv4 pod ranges with the shipping CRD", func(podCIDR, podCIDRv6 *string, wantErr string) {
		config.Spec.Flannel = &operatorv1.FlannelConfiguration{
			PodCIDR:   podCIDR,
			PodCIDRv6: podCIDRv6,
		}
		err := testClient.Create(ctx, config)
		if wantErr != "" {
			Expect(err).To(MatchError(ContainSubstring(wantErr)))
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
	},
		Entry("default IPv4", nil, nil, ""),
		Entry("explicit IPv4", ptr.To("10.244.0.0/16"), nil, ""),
		Entry("longest IPv4 CIDR", ptr.To("255.255.255.255/32"), nil, ""),
		Entry("long invalid IPv4 range", ptr.To(strings.Repeat("1", 19)), nil, "canonical IPv4 CIDR"),
		Entry("canonical IPv4 /14 used by the e2e update", ptr.To("10.252.0.0/14"), nil, ""),
		Entry("zero-padded IPv4 prefix", ptr.To("10.244.0.0/014"), nil, "canonical IPv4 CIDR"),
		Entry("IPv4 /14 with host bits", ptr.To("10.255.0.0/14"), nil, "canonical IPv4 CIDR"),
		Entry("empty pod range", ptr.To(""), nil, "canonical IPv4 CIDR"),
		Entry("invalid pod range", ptr.To("bad"), nil, "canonical IPv4 CIDR"),
		Entry("host bits", ptr.To("10.244.0.1/16"), nil, "canonical IPv4 CIDR"),
		Entry("IPv6 in podCIDR", ptr.To("fd00::/52"), nil, "canonical IPv4 CIDR"),
		Entry("IPv4 policy forbids podCIDRv6", nil, ptr.To("fd00::/52"), "only allowed for IPv6 and DualStack"),
	)
	It("allows unrelated updates to a valid IPv4 config", func() {
		config.Spec.Flannel = &operatorv1.FlannelConfiguration{PodCIDR: ptr.To("10.244.0.0/16")}
		config.Spec.Networking = &operatorv1.Networking{
			IPFamilyPolicy:  operatorv1.IPFamilyPolicyIPv4,
			ControlPlaneMTU: ptr.To(1500),
		}
		Expect(testClient.Create(ctx, config)).To(Succeed())
		original := config.DeepCopy()
		config.Labels["test-update"] = "true"
		Expect(testClient.Patch(ctx, config, client.MergeFrom(original))).To(Succeed())
		original = config.DeepCopy()
		config.Spec.Networking.ControlPlaneMTU = ptr.To(1400)
		Expect(testClient.Patch(ctx, config, client.MergeFrom(original))).To(Succeed())
	})
})
