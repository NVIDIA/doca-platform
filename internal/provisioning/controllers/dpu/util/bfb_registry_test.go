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

package util

import (
	"context"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("BFBRegistryURL", func() {
	const namespace = "dpf-operator-system"
	v4, v6 := corev1.IPv4Protocol, corev1.IPv6Protocol
	ipv4 := DPUOptions{BFBRegistryLoadBalancer: "https://10.0.110.20:30443", BFBRegistry: "https://10.0.110.10"}

	// newControllerContext returns a context whose client has the registry Service with NodePort
	// 30443.
	newControllerContext := func(options DPUOptions, config *operatorv1.DPFOperatorConfig) *ControllerContext {
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		service := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: bfbregistry.PodName, Namespace: namespace},
			Spec: corev1.ServiceSpec{
				Type:  corev1.ServiceTypeNodePort,
				Ports: []corev1.ServicePort{{Name: "https", Port: 8443, NodePort: 30443}},
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(service).Build()
		return &ControllerContext{Client: c, Options: options, DPFOperatorConfig: config}
	}
	// ipv6Config returns a DPFOperatorConfig with the IPv6 load balancer address and VIP, each
	// left out when nil.
	ipv6Config := func(loadBalancer, vip *string) *operatorv1.DPFOperatorConfig {
		return &operatorv1.DPFOperatorConfig{Spec: operatorv1.DPFOperatorConfigSpec{
			Overrides: &operatorv1.Overrides{KubernetesAPIServerVIPv6: vip},
			ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{
				Registry: &operatorv1.RegistryConfiguration{LoadBalancerAddressv6: loadBalancer},
			},
		}}
	}

	BeforeEach(func() {
		GinkgoT().Setenv("POD_NAMESPACE", namespace)
	})

	DescribeTable("returns the URL of the client's family",
		func(options DPUOptions, config *operatorv1.DPFOperatorConfig, family corev1.IPFamily, want string) {
			got, err := newControllerContext(options, config).BFBRegistryURL(context.Background(), family)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(want))
		},
		Entry("IPv4: the load balancer address", ipv4, nil, v4, "https://10.0.110.20:30443"),
		Entry("IPv4: the VIP and the NodePort", DPUOptions{BFBRegistry: "https://10.0.110.10"}, nil, v4,
			"https://10.0.110.10:30443"),
		Entry("IPv6: loadBalancerAddressv6", ipv4,
			ipv6Config(ptr.To("https://[fd00:10:110::20]:30443"), ptr.To("fd00:10:110::10")), v6,
			"https://[fd00:10:110::20]:30443"),
		Entry("IPv6: kubernetesAPIServerVIPv6 in brackets and the NodePort", ipv4,
			ipv6Config(nil, ptr.To("fd00:10:110::10")), v6, "https://[fd00:10:110::10]:30443"),
		Entry("IPv6: a DNS name as kubernetesAPIServerVIPv6, lowercased", ipv4,
			ipv6Config(nil, ptr.To("API6.Example.com")), v6, "https://api6.example.com:30443"),
	)

	DescribeTable("never gives the other family's URL",
		func(options DPUOptions, config *operatorv1.DPFOperatorConfig, family corev1.IPFamily, wantMessage string) {
			_, err := newControllerContext(options, config).BFBRegistryURL(context.Background(), family)
			Expect(err).To(MatchError(ErrNoRegistryAddressForFamily))
			Expect(err).To(MatchError(wantMessage))
		},
		Entry("IPv4 with only the IPv6 addresses", DPUOptions{},
			ipv6Config(ptr.To("https://[fd00:10:110::20]:30443"), ptr.To("fd00:10:110::10")), v4,
			"no BFB registry address for IPv4 clients: set registry.loadBalancerAddress or overrides.kubernetesAPIServerVIP in DPFOperatorConfig"),
		Entry("IPv6 with only the IPv4 addresses", ipv4, ipv6Config(nil, nil), v6,
			"no BFB registry address for IPv6 clients: set registry.loadBalancerAddressv6 or overrides.kubernetesAPIServerVIPv6 in DPFOperatorConfig"),
		Entry("IPv6 without a DPFOperatorConfig", ipv4, nil, v6,
			"no BFB registry address for IPv6 clients: set registry.loadBalancerAddressv6 or overrides.kubernetesAPIServerVIPv6 in DPFOperatorConfig"),
	)
})

var _ = Describe("BMCIPFamily", func() {
	DescribeTable("returns the family of the BMC address, the family its BFB download uses",
		func(device *provisioningv1.DPUDevice, want corev1.IPFamily) {
			Expect(BMCIPFamily(device)).To(Equal(want))
		},
		Entry("an IPv4 BMC", &provisioningv1.DPUDevice{Status: provisioningv1.DPUDeviceStatus{BMCIP: ptr.To("10.0.110.122")}}, corev1.IPv4Protocol),
		Entry("an IPv6 BMC", &provisioningv1.DPUDevice{Status: provisioningv1.DPUDeviceStatus{BMCIP: ptr.To("fd00:10:110::201")}}, corev1.IPv6Protocol),
		Entry("no address in status yet: IPv4, as before", &provisioningv1.DPUDevice{}, corev1.IPv4Protocol),
		Entry("no device: IPv4, as before", nil, corev1.IPv4Protocol),
	)
})
