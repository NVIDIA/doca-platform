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

package bfbregistry

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestBFBRegistryCreator(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "BFB Registry Creator Suite")
}

var _ = Describe("APIServerVIPFromDMSPodEnvs", func() {
	It("returns the KUBERNETES_SERVICE_HOST value when present", func() {
		Expect(APIServerVIPFromDMSPodEnvs([]string{
			"KUBERNETES_SERVICE_HOST=10.0.0.10",
			"KUBERNETES_SERVICE_PORT=6443",
		})).To(Equal("10.0.0.10"))
	})

	It("returns empty when the variable is absent", func() {
		Expect(APIServerVIPFromDMSPodEnvs([]string{"FOO=bar"})).To(BeEmpty())
		Expect(APIServerVIPFromDMSPodEnvs(nil)).To(BeEmpty())
	})
})

var _ = Describe("EnsureBMCDiagnosticsDir", func() {
	It("creates the archive directory under the BFB root", func() {
		root := GinkgoT().TempDir()
		previous := BFBRoot
		BFBRoot = root
		DeferCleanup(func() { BFBRoot = previous })

		EnsureBMCDiagnosticsDir(context.Background())

		info, err := os.Stat(filepath.Join(root, BMCDiagnosticsDir))
		Expect(err).NotTo(HaveOccurred())
		Expect(info.IsDir()).To(BeTrue())
	})
})
