/*
Copyright 2024 NVIDIA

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
	"crypto/tls"
	"fmt"
	"net"
	"path/filepath"
	"testing"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

var cfg *rest.Config
var k8sClient client.Client
var testEnv *envtest.Environment
var ctx context.Context
var cancel context.CancelFunc

// dpfOperatorConfigs holds the DPFOperatorConfig the DPUCluster webhook reads (see configSplitReader).
// It is a fake client, so that a test can use ipFamilyPolicy IPv6 or DualStack, which the CRD doesn't
// accept yet. Without an object the policy is IPv4.
var dpfOperatorConfigs client.Client

func TestAPIs(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "API Provisioning Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	ctx, cancel = context.WithCancel(context.TODO())

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "..", "config", "provisioning", "crd", "bases"),
			filepath.Join("..", "..", "..", "test", "objects", "crd", "kamaji"),
		},
		ErrorIfCRDPathMissing: false,
		WebhookInstallOptions: envtest.WebhookInstallOptions{
			Paths: []string{filepath.Join("..", "..", "..", "config", "provisioning", "webhook")},
		},
	}

	var err error
	// cfg is defined in this file globally.
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	scheme := runtime.NewScheme()
	err = provisioningv1.AddToScheme(scheme)
	Expect(err).NotTo(HaveOccurred())

	err = admissionv1.AddToScheme(scheme)
	Expect(err).NotTo(HaveOccurred())

	// +kubebuilder:scaffold:scheme

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	// start webhook server using Manager
	webhookInstallOptions := &testEnv.WebhookInstallOptions
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:        scheme,
		WebhookServer: webhook.NewServer(webhook.Options{Host: webhookInstallOptions.LocalServingHost, Port: webhookInstallOptions.LocalServingPort, CertDir: webhookInstallOptions.LocalServingCertDir}),
		// Disable leader election: enabling it would add recurring Lease writes and a startup delay
		// of ~LeaseDuration whenever a stale Lease from a previous run is still present.
		LeaderElection: false,
		Metrics:        server.Options{BindAddress: "0"},
	})
	Expect(err).NotTo(HaveOccurred())

	err = (&BFB{}).SetupWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	err = (&DPUSet{DeploymentMode: string(operatorv1.DeploymentModeHostTrusted)}).SetupWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	err = (&DPUFlavor{}).SetupWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	// The DPUDevice and DPUDiscovery webhooks read the policy for BMC addresses from a fake, because
	// this envtest has no DPFOperatorConfig CRD.
	bmcPolicyConfigs = newBMCPolicyConfigs()

	err = (&DPUDevice{Client: k8sClient, Reader: bmcPolicyConfigs}).SetupWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	err = (&DPUNode{Client: k8sClient}).SetupWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	err = (&DPUDiscoveryValidator{Reader: bmcPolicyConfigs}).SetupWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	configScheme := runtime.NewScheme()
	Expect(operatorv1.AddToScheme(configScheme)).To(Succeed())
	dpfOperatorConfigs = fake.NewClientBuilder().WithScheme(configScheme).Build()
	err = (&DPUCluster{
		Reader: configSplitReader{
			apiServer: mgr.GetAPIReader(),
			configs:   dpfOperatorConfigs,
		},
	}).SetupWebhookWithManager(mgr)
	Expect(err).NotTo(HaveOccurred())

	// +kubebuilder:scaffold:webhook

	go func() {
		defer GinkgoRecover()
		err = mgr.Start(ctx)
		Expect(err).NotTo(HaveOccurred())
	}()

	// wait for the webhook server to get ready
	dialer := &net.Dialer{Timeout: time.Second}
	addrPort := fmt.Sprintf("%s:%d", webhookInstallOptions.LocalServingHost, webhookInstallOptions.LocalServingPort)
	Eventually(func() error {
		conn, err := tls.DialWithDialer(dialer, "tcp", addrPort, &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			return err
		}
		conn.Close() //nolint: errcheck
		return nil
	}).Should(Succeed())

})

var _ = AfterSuite(func() {
	cancel()
	By("tearing down the test environment")
	err := testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())
})

// useIPFamilyPolicy makes the DPUCluster webhook read a DPFOperatorConfig with policy, and with
// flannel.podCIDRv6 when it isn't empty, until the end of the spec.
func useIPFamilyPolicy(policy operatorv1.IPFamilyPolicy, podCIDRv6 string) {
	GinkgoHelper()
	config := testDPFOperatorConfig("dpfoperatorconfig", policy, podCIDRv6)
	_ = dpfOperatorConfigs.Delete(context.Background(), config)
	Expect(dpfOperatorConfigs.Create(context.Background(), config)).To(Succeed())
	DeferCleanup(func() { _ = dpfOperatorConfigs.Delete(context.Background(), config) })
}

// configSplitReader is the DPUCluster webhook's Reader in these tests: it reads DPFOperatorConfigs
// from dpfOperatorConfigs and every other object, such as DPUClusters and DataStores, from the API
// server, as the webhook does in the provisioning controller.
type configSplitReader struct {
	apiServer client.Reader
	configs   client.Reader
}

// Get reads a DPFOperatorConfig from configs and any other object from the API server.
func (r configSplitReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*operatorv1.DPFOperatorConfig); ok {
		return r.configs.Get(ctx, key, obj, opts...)
	}
	return r.apiServer.Get(ctx, key, obj, opts...)
}

// List lists DPFOperatorConfigs from configs and any other objects from the API server.
func (r configSplitReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*operatorv1.DPFOperatorConfigList); ok {
		return r.configs.List(ctx, list, opts...)
	}
	return r.apiServer.List(ctx, list, opts...)
}

func legacyTrustedSFCountAnnotation(count string) map[string]string {
	//nolint:staticcheck // SA1019: TrustedSFCount remains supported for deprecation tests.
	return map[string]string{cutil.TrustedSFCount: count}
}

func legacyTrustedSFCountKey() string {
	//nolint:staticcheck // SA1019: TrustedSFCount remains supported for deprecation tests.
	return cutil.TrustedSFCount
}
