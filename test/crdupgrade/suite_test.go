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

package crdupgrade_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	envtestutils "github.com/nvidia/doca-platform/test/utils/envtest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

// previousCRDsDirEnv names the directory with the previous release's CRDs. `make test`
// sets it and fills the directory with hack/scripts/previous-release-crds.sh.
const previousCRDsDirEnv = "PREVIOUS_RELEASE_CRDS_DIR"

var cfg *rest.Config
var testClient client.Client
var testEnv *envtest.Environment
var ctx, testCancelFunc = context.WithCancel(ctrl.SetupSignalHandler())

// TestCRDUpgrade runs the Ginkgo specs of the CRD upgrade test.
func TestCRDUpgrade(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "CRD Upgrade Suite")
}

var _ = BeforeSuite(func() {
	logf.SetLogger(zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	previousCRDsDir := os.Getenv(previousCRDsDirEnv)
	if info, err := os.Stat(previousCRDsDir); previousCRDsDir == "" || err != nil || !info.IsDir() {
		msg := fmt.Sprintf("%s=%q isn't a directory with the previous release's CRDs; `make test` copies them there",
			previousCRDsDirEnv, previousCRDsDir)
		// CI must run the test, so a missing copy fails there instead of passing silently.
		if os.Getenv("CI") != "" {
			Fail(msg)
		}
		Skip(msg)
	}
	source := previousCRDsDir
	if b, err := os.ReadFile(filepath.Join(previousCRDsDir, "SOURCE.txt")); err == nil {
		source = strings.TrimSpace(string(b))
	}

	By("starting the test environment with the CRDs of " + source)
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{previousCRDsDir},
		ErrorIfCRDPathMissing: true,

		// The BinaryAssetsDirectory is only required if you want to run the tests directly
		// without calling the makefile target test. If not informed it will look for the
		// default path defined in controller-runtime which is /usr/local/kubebuilder/.
		// Note that you must have the required binaries setup under the bin directory to perform
		// the tests directly. When we run make test it will be setup and used automatically.
		BinaryAssetsDirectory: filepath.Join("..", "..", "hack", "tools", "bin", "k8s",
			fmt.Sprintf("%s-%s-%s", envtestutils.KubernetesVersion(), runtime.GOOS, runtime.GOARCH)),
	}

	var err error
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	Expect(operatorv1.AddToScheme(scheme.Scheme)).To(Succeed())
	Expect(provisioningv1.AddToScheme(scheme.Scheme)).To(Succeed())

	testClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(testClient).NotTo(BeNil())
})

var _ = AfterSuite(func() {
	By("tearing down the test environment")
	if testCancelFunc != nil {
		testCancelFunc()
	}
	if testEnv != nil {
		Expect(testEnv.Stop()).To(Succeed())
	}
})
