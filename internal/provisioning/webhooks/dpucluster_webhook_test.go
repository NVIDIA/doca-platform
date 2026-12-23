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
	"sync"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	kamajiv1 "github.com/nvidia/doca-platform/third_party/forked/github.com/clastix/kamaji/api/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// warningRecorder collects the API server warnings returned to a client.
type warningRecorder struct {
	mu       sync.Mutex
	warnings []string
}

// HandleWarningHeader records the text of a warning returned by the API server.
func (w *warningRecorder) HandleWarningHeader(_ int, _ string, text string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.warnings = append(w.warnings, text)
}

// get returns a copy of the recorded warnings.
func (w *warningRecorder) get() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.warnings...)
}

var _ = Describe("DPUCluster webhook", func() {
	newDPUCluster := func(namespace, name string, clusterType provisioningv1.ClusterType, dataStore string) *provisioningv1.DPUCluster {
		return &provisioningv1.DPUCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			Spec: provisioningv1.DPUClusterSpec{
				Type:      string(clusterType),
				DataStore: dataStore,
			},
		}
	}

	newDataStore := func(name string) *kamajiv1.DataStore {
		return &kamajiv1.DataStore{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}

	Context("ValidateCreate", func() {
		validateCreate := func(newCluster *provisioningv1.DPUCluster, existing ...client.Object) validateResult {
			scheme := runtime.NewScheme()
			Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
			Expect(kamajiv1.AddToScheme(scheme)).To(Succeed())
			Expect(operatorv1.AddToScheme(scheme)).To(Succeed())
			r := &DPUCluster{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing...).Build()}
			warnings, err := r.ValidateCreate(context.Background(), newCluster)
			return validateResult{
				warnings: warnings,
				err:      err,
			}
		}

		It("does not warn for the first Kamaji DPUCluster on the default DataStore", func() {
			res := validateCreate(newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, ""),
				newDPUCluster("ns", "static", provisioningv1.StaticCluster, ""))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(BeEmpty())
		})

		It("warns when the default DataStore is already used by another Kamaji DPUCluster", func() {
			res := validateCreate(newDPUCluster("ns", "dc2", provisioningv1.KamajiCluster, ""),
				newDPUCluster("other", "dc1", provisioningv1.KamajiCluster, ""))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(ConsistOf(And(
				ContainSubstring(`DataStore "default" is also used by 1 other Kamaji DPUCluster(s)`),
				ContainSubstring("not ideal for production"),
				Not(ContainSubstring("dc1")),
			)))
		})

		It("treats an explicit default DataStore the same as an unset one", func() {
			res := validateCreate(newDPUCluster("ns", "dc2", provisioningv1.KamajiCluster, provisioningv1.DefaultDataStore),
				newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, ""),
				newDataStore(provisioningv1.DefaultDataStore))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(ConsistOf(ContainSubstring(`DataStore "default" is also used by 1 other Kamaji DPUCluster(s)`)))
		})

		It("warns when a dedicated DataStore is already used by another Kamaji DPUCluster", func() {
			res := validateCreate(newDPUCluster("ns", "dc2", provisioningv1.KamajiCluster, "etcd-1"),
				newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, "etcd-1"),
				newDPUCluster("ns", "dc3", provisioningv1.KamajiCluster, ""),
				newDataStore("etcd-1"))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(ConsistOf(ContainSubstring(`DataStore "etcd-1" is also used by 1 other Kamaji DPUCluster(s)`)))
		})

		It("does not warn when every Kamaji DPUCluster uses its own DataStore", func() {
			res := validateCreate(newDPUCluster("ns", "dc2", provisioningv1.KamajiCluster, "etcd-2"),
				newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, "etcd-1"),
				newDPUCluster("ns", "dc3", provisioningv1.KamajiCluster, ""),
				newDataStore("etcd-2"))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(BeEmpty())
		})

		It("rejects a Kamaji DPUCluster whose DataStore does not exist", func() {
			res := validateCreate(newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, "does-not-exist"),
				newDataStore("etcd-1"))
			Expect(apierrors.IsInvalid(res.err)).To(BeTrue())
			Expect(res.err.Error()).To(ContainSubstring(`spec.dataStore: Not found: "does-not-exist"`))
			Expect(res.warnings).To(BeEmpty())
		})

		It("does not check that the default DataStore exists when spec.dataStore is unset", func() {
			res := validateCreate(newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, ""))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(BeEmpty())
		})

		It("does not warn for static DPUClusters", func() {
			res := validateCreate(newDPUCluster("ns", "static2", provisioningv1.StaticCluster, ""),
				newDPUCluster("ns", "static1", provisioningv1.StaticCluster, ""),
				newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, ""))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(BeEmpty())
		})

		It("counts every other Kamaji DPUCluster on the DataStore", func() {
			res := validateCreate(newDPUCluster("ns", "new", provisioningv1.KamajiCluster, ""),
				newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, ""),
				newDPUCluster("ns", "dc2", provisioningv1.KamajiCluster, ""),
				newDPUCluster("ns", "dc3", provisioningv1.KamajiCluster, ""),
				newDPUCluster("ns", "dc4", provisioningv1.KamajiCluster, ""),
				newDPUCluster("ns", "dc5", provisioningv1.KamajiCluster, ""))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(ConsistOf(ContainSubstring(`DataStore "default" is also used by 5 other Kamaji DPUCluster(s)`)))
		})
	})

	It("returns the warning to the client that creates the DPUCluster", func(ctx SpecContext) {
		recorder := &warningRecorder{}
		warningCfg := rest.CopyConfig(cfg)
		warningCfg.WarningHandler = recorder
		warningClient, err := client.New(warningCfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())

		dataStore := newDataStoreObject("shared-etcd")
		Expect(k8sClient.Create(ctx, dataStore)).To(Succeed())
		DeferCleanup(k8sClient.Delete, context.Background(), dataStore)

		first := newDPUCluster("default", "shared-datastore-1", provisioningv1.KamajiCluster, "shared-etcd")
		Expect(warningClient.Create(ctx, first)).To(Succeed())
		DeferCleanup(k8sClient.Delete, context.Background(), first)
		Expect(recorder.get()).To(BeEmpty())

		second := newDPUCluster("default", "shared-datastore-2", provisioningv1.KamajiCluster, "shared-etcd")
		Expect(warningClient.Create(ctx, second)).To(Succeed())
		DeferCleanup(k8sClient.Delete, context.Background(), second)
		Expect(recorder.get()).To(ConsistOf(ContainSubstring(`DataStore "shared-etcd" is also used by 1 other Kamaji DPUCluster(s)`)))
	})

	It("rejects a DPUCluster whose DataStore does not exist", func(ctx SpecContext) {
		dc := newDPUCluster("default", "missing-datastore", provisioningv1.KamajiCluster, "missing-etcd")
		err := k8sClient.Create(ctx, dc)
		Expect(apierrors.IsInvalid(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring(`spec.dataStore: Not found: "missing-etcd"`))
	})
})

// newDataStoreObject returns a minimal valid Kamaji DataStore. It is unstructured because the test client scheme,
// like the one of the provisioning manager, does not include the Kamaji types.
func newDataStoreObject(name string) *unstructured.Unstructured {
	dataStore := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"driver":    "MySQL",
			"endpoints": []any{"mysql:3306"},
			"basicAuth": map[string]any{
				"username": map[string]any{"content": "cm9vdA=="},
				"password": map[string]any{"content": "cm9vdA=="},
			},
		},
	}}
	dataStore.SetGroupVersionKind(kamajiv1.GroupVersion.WithKind("DataStore"))
	dataStore.SetName(name)
	return dataStore
}

type validateResult struct {
	warnings []string
	err      error
}

const (
	testServiceCIDRv6 = "fd00:10:96::/108"
	testServiceCIDR   = "10.96.0.0/16"
	// testPodCIDRv6 has room for 256 nodes, at one /64 each.
	testPodCIDRv6 = "fd00:10:244::/56"
)

// testDPUCluster returns a static DPUCluster with 10 nodes and the Service ranges given ("" leaves
// one out).
func testDPUCluster(name, serviceCIDRv6, serviceCIDR string) *provisioningv1.DPUCluster {
	return &provisioningv1.DPUCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: provisioningv1.DPUClusterSpec{
			Type:          string(provisioningv1.StaticCluster),
			MaxNodes:      10,
			ServiceCIDRv6: serviceCIDRv6,
			ServiceCIDR:   serviceCIDR,
		},
	}
}

// testDPFOperatorConfig returns a DPFOperatorConfig with policy, or without one when policy is
// empty, and with flannel.podCIDRv6 when podCIDRv6 isn't empty.
func testDPFOperatorConfig(name string, policy operatorv1.IPFamilyPolicy, podCIDRv6 string) *operatorv1.DPFOperatorConfig {
	config := &operatorv1.DPFOperatorConfig{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "dpf-operator-system"}}
	if policy != "" {
		config.Spec.Networking = &operatorv1.Networking{IPFamilyPolicy: policy}
	}
	if podCIDRv6 != "" {
		config.Spec.Flannel = &operatorv1.FlannelConfiguration{PodCIDRv6: ptr.To(podCIDRv6)}
	}
	return config
}

// newDPUClusterWebhook returns a DPUCluster webhook that reads objs through funcs.
func newDPUClusterWebhook(funcs interceptor.Funcs, objs ...client.Object) *DPUCluster {
	GinkgoHelper()
	scheme := runtime.NewScheme()
	Expect(operatorv1.AddToScheme(scheme)).To(Succeed())
	Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
	Expect(kamajiv1.AddToScheme(scheme)).To(Succeed())
	return &DPUCluster{
		Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(funcs).Build(),
	}
}

var _ = Describe("DPUCluster webhook IP family checks", func() {
	const (
		ipv4      = operatorv1.IPFamilyPolicyIPv4
		ipv6      = operatorv1.IPFamilyPolicyIPv6
		dualStack = operatorv1.IPFamilyPolicyDualStack
		noPolicy  = operatorv1.IPFamilyPolicy("")

		wantIPv4      = "ipFamilyPolicy IPv4 doesn't allow serviceCIDRv6"
		wantIPv6      = "ipFamilyPolicy IPv6 requires an IPv6 DPU cluster: set serviceCIDRv6, without serviceCIDR"
		wantDualStack = "ipFamilyPolicy DualStack requires a DualStack DPU cluster: set serviceCIDRv6 and serviceCIDR"
		wantIPv4VIP   = "keepalived.vip of a DualStack DPU cluster must be a canonical global or private IPv4 address"
		wantMaxNodes  = "maxNodes 257 doesn't fit flannel.podCIDRv6 fd00:10:244::/56, which has room for 256 nodes (one /64 each)"
		wantMaxNodes4 = "maxNodes 257 doesn't fit flannel.podCIDR 10.244.0.0/16, which has room for 256 nodes (one /24 each)"
	)
	ctx := context.Background()
	noInterceptors := interceptor.Funcs{}
	// failingList makes every List fail.
	failingList := interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("connection refused")
		},
	}

	// expectResult expects errorMessage, or no error when it is empty.
	expectResult := func(err error, errorMessage string) {
		GinkgoHelper()
		if errorMessage == "" {
			Expect(err).NotTo(HaveOccurred())
			return
		}
		Expect(err).To(MatchError(errorMessage))
	}

	Context("on create", func() {
		DescribeTable("requires the family of ipFamilyPolicy",
			func(policy operatorv1.IPFamilyPolicy, serviceCIDRv6, serviceCIDR, errorMessage string) {
				v := newDPUClusterWebhook(noInterceptors, testDPFOperatorConfig("dpfoperatorconfig", policy, ""))
				_, err := v.ValidateCreate(ctx, testDPUCluster("cluster", serviceCIDRv6, serviceCIDR))
				expectResult(err, errorMessage)
			},
			Entry("IPv4 policy, IPv4 cluster", ipv4, "", "", ""),
			Entry("IPv4 policy, IPv6 cluster", ipv4, testServiceCIDRv6, "", wantIPv4),
			Entry("IPv4 policy, DualStack cluster", ipv4, testServiceCIDRv6, testServiceCIDR, wantIPv4),
			Entry("no policy, as in a DPFOperatorConfig from an older release, means IPv4", noPolicy, testServiceCIDRv6, "", wantIPv4),
			Entry("IPv6 policy, IPv6 cluster", ipv6, testServiceCIDRv6, "", ""),
			Entry("IPv6 policy, IPv4 cluster", ipv6, "", "", wantIPv6),
			Entry("IPv6 policy, DualStack cluster", ipv6, testServiceCIDRv6, testServiceCIDR, wantIPv6),
			Entry("DualStack policy, DualStack cluster", dualStack, testServiceCIDRv6, testServiceCIDR, ""),
			Entry("DualStack policy, IPv4 cluster", dualStack, "", "", wantDualStack),
			Entry("DualStack policy, IPv6 cluster", dualStack, testServiceCIDRv6, "", wantDualStack),
		)

		It("treats a missing DPFOperatorConfig as IPv4", func() {
			v := newDPUClusterWebhook(noInterceptors)
			_, err := v.ValidateCreate(ctx, testDPUCluster("cluster", "", ""))
			Expect(err).NotTo(HaveOccurred())
			_, err = v.ValidateCreate(ctx, testDPUCluster("cluster", testServiceCIDRv6, ""))
			Expect(err).To(MatchError(wantIPv4))
		})

		DescribeTable("requires the vip of a DualStack cluster to be IPv4",
			func(vip, errorMessage string) {
				v := newDPUClusterWebhook(noInterceptors, testDPFOperatorConfig("dpfoperatorconfig", dualStack, ""))
				cluster := testDPUCluster("cluster", testServiceCIDRv6, testServiceCIDR)
				cluster.Spec.Type = string(provisioningv1.KamajiCluster)
				cluster.Spec.ClusterEndpoint = &provisioningv1.ClusterEndpointSpec{Keepalived: &provisioningv1.KeepalivedSpec{
					VIP:             vip,
					VIPv6:           "fd00:10:110::200",
					VirtualRouterID: 126,
					Interface:       "br0",
				}}
				_, err := v.ValidateCreate(ctx, cluster)
				expectResult(err, errorMessage)
			},
			Entry("a private IPv4 address", "10.0.110.200", ""),
			Entry("a public IPv4 address", "198.51.100.200", ""),
			Entry("an IPv6 address", "fd00:10:110::201", wantIPv4VIP),
			Entry("an IPv4-mapped IPv6 address", "::ffff:10.0.110.200", wantIPv4VIP),
			Entry("a link-local IPv4 address", "169.254.110.200", wantIPv4VIP),
			Entry("the unspecified address", "0.0.0.0", wantIPv4VIP),
			Entry("an IPv4 address with leading zeros", "10.0.110.020", wantIPv4VIP),
			Entry("a host name", "vip.example.com", wantIPv4VIP),
		)

		DescribeTable("requires maxNodes to fit flannel.podCIDRv6, at one /64 per node",
			func(policy operatorv1.IPFamilyPolicy, serviceCIDRv6, serviceCIDR, podCIDRv6 string, maxNodes int, errorMessage string) {
				v := newDPUClusterWebhook(noInterceptors, testDPFOperatorConfig("dpfoperatorconfig", policy, podCIDRv6))
				cluster := testDPUCluster("cluster", serviceCIDRv6, serviceCIDR)
				cluster.Spec.MaxNodes = maxNodes
				_, err := v.ValidateCreate(ctx, cluster)
				expectResult(err, errorMessage)
			},
			Entry("IPv6, as many nodes as the range has /64s", ipv6, testServiceCIDRv6, "", testPodCIDRv6, 256, ""),
			Entry("IPv6, one node more", ipv6, testServiceCIDRv6, "", testPodCIDRv6, 257, wantMaxNodes),
			Entry("DualStack, one node more", dualStack, testServiceCIDRv6, testServiceCIDR, testPodCIDRv6, 257, wantMaxNodes),
			Entry("the default maxNodes in a /52", ipv6, testServiceCIDRv6, "", "fd00:10:244::/52", 1000, ""),
			Entry("IPv6 without flannel.podCIDRv6 yet", ipv6, testServiceCIDRv6, "", "", 3000, ""),
			Entry("an IPv4 cluster, which has no IPv6 pods", ipv4, "", "", testPodCIDRv6, 3000, ""),
		)

		DescribeTable("requires maxNodes of a DualStack cluster to fit flannel.podCIDR too, at one /24 per node",
			func(policy operatorv1.IPFamilyPolicy, serviceCIDR, podCIDR string, maxNodes int, errorMessage string) {
				// A /52 has room for 4096 nodes, so only the IPv4 range limits maxNodes here.
				config := testDPFOperatorConfig("dpfoperatorconfig", policy, "fd00:10:244::/52")
				config.Spec.Flannel.PodCIDR = ptr.To(podCIDR)
				v := newDPUClusterWebhook(noInterceptors, config)
				cluster := testDPUCluster("cluster", testServiceCIDRv6, serviceCIDR)
				cluster.Spec.MaxNodes = maxNodes
				_, err := v.ValidateCreate(ctx, cluster)
				expectResult(err, errorMessage)
			},
			Entry("DualStack, as many nodes as the range has /24s", dualStack, testServiceCIDR, "10.244.0.0/16", 256, ""),
			Entry("DualStack, one node more", dualStack, testServiceCIDR, "10.244.0.0/16", 257, wantMaxNodes4),
			Entry("DualStack, the default maxNodes in a /14", dualStack, testServiceCIDR, "10.244.0.0/14", 1000, ""),
			Entry("DualStack, a range smaller than one node's /24", dualStack, testServiceCIDR, "10.244.0.0/25", 1,
				"maxNodes 1 doesn't fit flannel.podCIDR 10.244.0.0/25, which has room for 0 nodes (one /24 each)"),
			Entry("an IPv6 cluster, which has no IPv4 pods", ipv6, "", "10.244.0.0/16", 1000, ""),
		)

		It("rejects the cluster when there is more than one DPFOperatorConfig", func() {
			v := newDPUClusterWebhook(noInterceptors,
				testDPFOperatorConfig("one", ipv4, ""), testDPFOperatorConfig("two", ipv4, ""))
			_, err := v.ValidateCreate(ctx, testDPUCluster("cluster", "", ""))
			Expect(apierrors.IsInternalError(err)).To(BeTrue())
			Expect(err).To(MatchError(ContainSubstring("exactly one DPFOperatorConfig must exist")))
		})

		It("returns an internal error when it can't read DPFOperatorConfig", func() {
			_, err := newDPUClusterWebhook(failingList).ValidateCreate(ctx, testDPUCluster("cluster", "", ""))
			Expect(apierrors.IsInternalError(err)).To(BeTrue())
			Expect(err).To(MatchError(ContainSubstring("listing DPFOperatorConfigs: connection refused")))
		})
	})

	Context("on update", func() {
		It("accepts a change that keeps maxNodes without reading DPFOperatorConfig", func() {
			oldCluster := testDPUCluster("cluster", testServiceCIDRv6, "")
			cluster := oldCluster.DeepCopy()
			cluster.Finalizers = []string{"provisioning.dpu.nvidia.com/dpucluster-protection"}
			_, err := newDPUClusterWebhook(failingList).ValidateUpdate(ctx, oldCluster, cluster)
			Expect(err).NotTo(HaveOccurred())
		})

		It("requires a new maxNodes to fit flannel.podCIDRv6", func() {
			v := newDPUClusterWebhook(noInterceptors, testDPFOperatorConfig("dpfoperatorconfig", ipv6, testPodCIDRv6))
			oldCluster := testDPUCluster("cluster", testServiceCIDRv6, "")
			cluster := oldCluster.DeepCopy()
			cluster.Spec.MaxNodes = 256
			_, err := v.ValidateUpdate(ctx, oldCluster, cluster)
			Expect(err).NotTo(HaveOccurred())

			cluster.Spec.MaxNodes = 257
			_, err = v.ValidateUpdate(ctx, oldCluster, cluster)
			Expect(err).To(MatchError(wantMaxNodes))
		})

		It("requires a new maxNodes of a DualStack cluster to fit flannel.podCIDR", func() {
			config := testDPFOperatorConfig("dpfoperatorconfig", dualStack, "fd00:10:244::/52")
			config.Spec.Flannel.PodCIDR = ptr.To("10.244.0.0/16")
			v := newDPUClusterWebhook(noInterceptors, config)
			oldCluster := testDPUCluster("cluster", testServiceCIDRv6, testServiceCIDR)
			cluster := oldCluster.DeepCopy()
			cluster.Spec.MaxNodes = 256
			_, err := v.ValidateUpdate(ctx, oldCluster, cluster)
			Expect(err).NotTo(HaveOccurred())

			cluster.Spec.MaxNodes = 257
			_, err = v.ValidateUpdate(ctx, oldCluster, cluster)
			Expect(err).To(MatchError(wantMaxNodes4))
		})
	})

	Context("through the API server", func() {
		It("rejects an IPv6 cluster under ipFamilyPolicy IPv4", func() {
			useIPFamilyPolicy(ipv4, "")
			err := k8sClient.Create(ctx, testDPUCluster("webhook-ipv6-under-ipv4", testServiceCIDRv6, ""))
			Expect(err).To(MatchError(ContainSubstring(wantIPv4)))
		})

		It("checks maxNodes on create and when it changes", func() {
			useIPFamilyPolicy(ipv6, testPodCIDRv6)
			tooMany := testDPUCluster("webhook-maxnodes-too-many", testServiceCIDRv6, "")
			tooMany.Spec.MaxNodes = 257
			Expect(k8sClient.Create(ctx, tooMany)).To(MatchError(ContainSubstring(wantMaxNodes)))

			obj := testDPUCluster("webhook-maxnodes", testServiceCIDRv6, "")
			obj.Spec.MaxNodes = 256
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(k8sClient.Delete, ctx, obj)

			obj.Spec.MaxNodes = 257
			Expect(k8sClient.Update(ctx, obj)).To(MatchError(ContainSubstring(wantMaxNodes)))
		})
	})
})
