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

package controllers

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	vpcv1 "github.com/nvidia/doca-platform/api/vpc/v1alpha1"
	dpucluster "github.com/nvidia/doca-platform/pkg/dpucluster"
	envtestutils "github.com/nvidia/doca-platform/test/utils/envtest"
	nvipamv1 "github.com/nvidia/doca-platform/third_party/api/nvipam/api/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const (
	timeout  = time.Second * 30
	interval = time.Millisecond * 250
)

var (
	cfg                        *rest.Config
	testClient                 client.Client
	testEnv                    *envtest.Environment
	ctx, testManagerCancelFunc = context.WithCancel(ctrl.SetupSignalHandler())
	remoteCache                *dpucluster.RemoteCache
	// Additional test environments for multi-cluster testing. Whenever possible we should use the main testEnv for DPUClusters
	// so that we can increase the chance of our controllers working with a single DPUCluster that targets the main cluster (possible use-case).
	cfg1     *rest.Config
	cfg2     *rest.Config
	testEnv1 *envtest.Environment
	testEnv2 *envtest.Environment
)

func crdDirectoryPaths() []string {
	dpuServiceCRDBase := filepath.Join("..", "..", "..", "config", "dpuservice", "crd", "bases")
	return []string{
		filepath.Join("..", "..", "..", "deploy", "charts", "dpf-operator", "templates", "crds"),
		filepath.Join(dpuServiceCRDBase, "svc.dpu.nvidia.com_servicechains.yaml"),
		filepath.Join(dpuServiceCRDBase, "svc.dpu.nvidia.com_servicechainsets.yaml"),
		filepath.Join(dpuServiceCRDBase, "svc.dpu.nvidia.com_serviceinterfaces.yaml"),
		filepath.Join(dpuServiceCRDBase, "svc.dpu.nvidia.com_serviceinterfacesets.yaml"),
		filepath.Join("..", "..", "..", "test", "objects", "crd", "kamaji"),
		filepath.Join("..", "..", "..", "test", "objects", "crd", "nvipam"),
		filepath.Join("..", "..", "..", "test", "objects", "crd", "multus"),
	}
}

func TestDPUServiceChain(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "DPU Service Chain/Interface Controller Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     crdDirectoryPaths(),
		ErrorIfCRDPathMissing: true,

		// The BinaryAssetsDirectory is only required if you want to run the tests directly
		// without call the makefile target test. If not informed it will look for the
		// default path defined in controller-runtime which is /usr/local/kubebuilder/.
		// Note that you must have the required binaries setup under the bin directory to perform
		// the tests directly. When we run make test it will be setup and used automatically.
		BinaryAssetsDirectory: filepath.Join("..", "..", "..", "hack", "tools", "bin", "k8s",
			fmt.Sprintf("%s-%s-%s", envtestutils.KubernetesVersion(), runtime.GOOS, runtime.GOARCH)),
	}

	var err error
	// cfg is defined in this file globally.
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	By("bootstrapping additional test environments for multi-cluster testing")
	testEnv1 = &envtest.Environment{
		CRDDirectoryPaths:     crdDirectoryPaths(),
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: filepath.Join("..", "..", "..", "hack", "tools", "bin", "k8s",
			fmt.Sprintf("%s-%s-%s", envtestutils.KubernetesVersion(), runtime.GOOS, runtime.GOARCH)),
	}
	cfg1, err = testEnv1.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg1).NotTo(BeNil())

	testEnv2 = &envtest.Environment{
		CRDDirectoryPaths:     crdDirectoryPaths(),
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: filepath.Join("..", "..", "..", "hack", "tools", "bin", "k8s",
			fmt.Sprintf("%s-%s-%s", envtestutils.KubernetesVersion(), runtime.GOOS, runtime.GOARCH)),
	}
	cfg2, err = testEnv2.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg2).NotTo(BeNil())

	Expect(dpuservicev1.AddToScheme(scheme.Scheme)).To(Succeed())
	Expect(nvipamv1.AddToScheme(scheme.Scheme)).To(Succeed())
	Expect(provisioningv1.AddToScheme(scheme.Scheme)).To(Succeed())
	Expect(vpcv1.AddToScheme(scheme.Scheme)).To(Succeed())
	Expect(operatorv1.AddToScheme(scheme.Scheme)).To(Succeed())

	s := scheme.Scheme
	// +kubebuilder:scaffold:scheme

	testClient, err = client.New(cfg, client.Options{Scheme: s})
	Expect(err).NotTo(HaveOccurred())
	Expect(testClient).NotTo(BeNil())

	By("setting up and running the test reconciler")
	testManager, err := ctrl.NewManager(cfg,
		ctrl.Options{
			Scheme: scheme.Scheme,
			// Set metrics server bind address to 0 to disable it.
			Metrics: server.Options{
				BindAddress: "0",
			}})
	Expect(err).ToNot(HaveOccurred())

	// new remote cache
	remoteCache, err = dpucluster.SetupRemoteCacheWithManager(ctx, testManager,
		dpucluster.OptionHostClient{Client: testManager.GetClient()},
		dpucluster.OptionScheme{Scheme: testManager.GetScheme()},
		dpucluster.OptionUserAgent{UserAgent: "dpu-service-controller"})
	Expect(err).ToNot(HaveOccurred())

	dpuServiceChainReconciler := &DPUServiceChainReconciler{
		Client:      testClient,
		Scheme:      testManager.GetScheme(),
		RemoteCache: remoteCache,
	}
	err = dpuServiceChainReconciler.SetupWithManager(testManager)
	Expect(err).ToNot(HaveOccurred())

	dpuServiceInterfaceReconciler := &DPUServiceInterfaceReconciler{
		Client:      testClient,
		Scheme:      testManager.GetScheme(),
		RemoteCache: remoteCache,
	}
	err = dpuServiceInterfaceReconciler.SetupWithManager(testManager)
	Expect(err).ToNot(HaveOccurred())

	dpuServiceIPAMReconciler := &DPUServiceIPAMReconciler{
		Client:      testClient,
		Scheme:      testManager.GetScheme(),
		RemoteCache: remoteCache,
	}
	err = dpuServiceIPAMReconciler.SetupWithManager(testManager)
	Expect(err).ToNot(HaveOccurred())

	dpuServiceNADReconciler := &DPUServiceNADReconciler{
		Client:      testClient,
		Scheme:      testManager.GetScheme(),
		RemoteCache: remoteCache,
	}
	err = dpuServiceNADReconciler.SetupWithManager(testManager)
	Expect(err).ToNot(HaveOccurred())

	go func() {
		defer GinkgoRecover()
		err = testManager.Start(ctx)
		Expect(err).ToNot(HaveOccurred(), "failed to run manager")
	}()

})

var _ = AfterSuite(func() {
	By("tearing down the test environment")
	if testManagerCancelFunc != nil {
		testManagerCancelFunc()
	}
	err := testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())

	By("tearing down additional test environments")
	Expect(testEnv1.Stop()).To(Succeed())
	Expect(testEnv2.Stop()).To(Succeed())
})
