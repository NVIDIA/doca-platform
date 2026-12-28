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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// bmcPolicyConfigs holds the DPFOperatorConfig that the DPUDevice and DPUDiscovery webhooks of the
// envtest read for the policy of BMC addresses. It starts empty, which is policy IPv4.
var bmcPolicyConfigs client.Client

// newBMCPolicyConfigs returns a fake client that can hold a DPFOperatorConfig.
func newBMCPolicyConfigs() client.Client {
	scheme := runtime.NewScheme()
	Expect(operatorv1.AddToScheme(scheme)).To(Succeed())
	return fake.NewClientBuilder().WithScheme(scheme).Build()
}

// bmcPolicyConfig returns a DPFOperatorConfig with policy, and with ipv4VIP as
// overrides.kubernetesAPIServerVIP unless it's empty.
func bmcPolicyConfig(policy operatorv1.IPFamilyPolicy, ipv4VIP string) *operatorv1.DPFOperatorConfig {
	config := &operatorv1.DPFOperatorConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "dpfoperatorconfig", Namespace: "dpf-operator-system"},
		Spec:       operatorv1.DPFOperatorConfigSpec{Networking: &operatorv1.Networking{IPFamilyPolicy: policy}},
	}
	if ipv4VIP != "" {
		config.Spec.Overrides = &operatorv1.Overrides{KubernetesAPIServerVIP: ptr.To(ipv4VIP)}
	}
	return config
}

// useDualStackForBMCs makes the envtest webhooks see a DualStack DPFOperatorConfig until the spec
// ends. ipv4VIP is its overrides.kubernetesAPIServerVIP, or none when empty.
func useDualStackForBMCs(ipv4VIP string) {
	config := bmcPolicyConfig(operatorv1.IPFamilyPolicyDualStack, ipv4VIP)
	Expect(bmcPolicyConfigs.Create(context.Background(), config)).To(Succeed())
	DeferCleanup(func() {
		Expect(bmcPolicyConfigs.Delete(context.Background(), config)).To(Succeed())
	})
}

// readerWithPolicy returns a reader that holds one DPFOperatorConfig with policy, or none when
// policy is empty.
func readerWithPolicy(policy operatorv1.IPFamilyPolicy, ipv4VIP string) client.Reader {
	reader := newBMCPolicyConfigs()
	if policy != "" {
		Expect(reader.Create(context.Background(), bmcPolicyConfig(policy, ipv4VIP))).To(Succeed())
	}
	return reader
}

// failingReader is a reader whose every read fails.
type failingReader struct{ client.Reader }

func (failingReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("the API server is unavailable")
}

var _ = Describe("ipv6BMCsAllowed", func() {
	DescribeTable("allows IPv6 BMC addresses under IPv6 and DualStack only",
		func(config *operatorv1.DPFOperatorConfig, want bool) {
			Expect(ipv6BMCsAllowed(config)).To(Equal(want))
		},
		Entry("no DPFOperatorConfig", nil, false),
		Entry("no policy set, which is IPv4", &operatorv1.DPFOperatorConfig{}, false),
		Entry("IPv4", bmcPolicyConfig(operatorv1.IPFamilyPolicyIPv4, ""), false),
		Entry("IPv6", bmcPolicyConfig(operatorv1.IPFamilyPolicyIPv6, ""), true),
		Entry("DualStack", bmcPolicyConfig(operatorv1.IPFamilyPolicyDualStack, ""), true),
	)
})

var _ = Describe("dpfOperatorConfigForBMCs", func() {
	It("returns no config without a reader, which is policy IPv4", func() {
		Expect(dpfOperatorConfigForBMCs(context.Background(), nil)).To(BeNil())
	})
	It("rejects more than one DPFOperatorConfig", func() {
		reader := readerWithPolicy(operatorv1.IPFamilyPolicyDualStack, "")
		second := bmcPolicyConfig(operatorv1.IPFamilyPolicyIPv4, "")
		second.Name = "second"
		Expect(reader.(client.Client).Create(context.Background(), second)).To(Succeed())
		_, err := dpfOperatorConfigForBMCs(context.Background(), reader)
		Expect(err).To(MatchError(ContainSubstring("exactly one DPFOperatorConfig must exist")))
	})
})
