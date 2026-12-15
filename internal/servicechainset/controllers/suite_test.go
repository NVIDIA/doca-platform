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

package controller

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/internal/features"
	"github.com/nvidia/doca-platform/internal/utils"
	envtestutils "github.com/nvidia/doca-platform/test/utils/envtest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const (
	timeout  = time.Second * 10
	interval = time.Millisecond * 250
)

var cfg *rest.Config
var testClient client.Client
var testEnv *envtest.Environment
var ctx, testManagerCancelFunc = context.WithCancel(ctrl.SetupSignalHandler())

func TestServiceChainSet(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Controller Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "config", "dpuservice", "crd", "bases")},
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

	err = dpuservicev1.AddToScheme(scheme.Scheme)
	Expect(err).NotTo(HaveOccurred())

	By("setting up and running the test reconciler")
	testManager, err := ctrl.NewManager(cfg,
		ctrl.Options{
			Scheme: scheme.Scheme,
			// Cache NSIs as the binary does, the NSI controller must not rely on their managedFields.
			Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
				&dpuservicev1.NodeServiceInterfaces{}: {Transform: TransformNSIForCache()},
			}},
			// Set metrics server bind address to 0 to disable it.
			Metrics: server.Options{
				BindAddress: "0",
			}})
	Expect(err).ToNot(HaveOccurred())

	testClient = testManager.GetClient()

	// Create the DPF-owned namespace where NSI objects will be placed.
	// Writes on the manager client bypass the cache and go directly to the API server.
	Expect(testClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: utils.NSIObjectsNamespace}})).To(Succeed())

	// set defaultRequeueAfter to 100 milliseconds, and the batch periods before the controllers take them
	defaultRequeueAfter = 100 * time.Millisecond
	nsiSyncBatchPeriod = 100 * time.Millisecond
	nsiEntryBatchPeriod = 100 * time.Millisecond

	reconciler := &ServiceChainSetReconciler{
		Client: testClient,
		Scheme: testManager.GetScheme(),
	}
	err = reconciler.SetupWithManager(ctx, testManager)
	Expect(err).ToNot(HaveOccurred())

	Expect(utils.SetupNSINodeIndexer(ctx, testManager)).To(Succeed())
	Expect(SetupNSIEntryNameIndex(ctx, testManager)).To(Succeed())
	sisr := &ServiceInterfaceSetReconciler{
		Client: testClient,
		Scheme: testManager.GetScheme(),
		// Several workers let the race detector see sets reconciled in parallel.
		MaxConcurrentReconciles: 4,
	}
	err = sisr.SetupWithManager(ctx, testManager)
	Expect(err).ToNot(HaveOccurred())

	nsir := &NodeServiceInterfacesReconciler{
		Client:    testClient,
		APIReader: testManager.GetAPIReader(),
		// Several workers let the race detector see nodes synced in parallel.
		MaxConcurrentReconciles: 4,
	}
	err = nsir.SetupWithManager(ctx, testManager)
	Expect(err).ToNot(HaveOccurred())

	// Enable NSI path for both SFC and VPC sets for the duration of the test suite.
	featuregatetesting.SetFeatureGateDuringTest(GinkgoT(), features.MutableGates, features.NSIPathForSFC, true)
	featuregatetesting.SetFeatureGateDuringTest(GinkgoT(), features.MutableGates, features.NSIPathForVPC, true)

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
})
