/*
Copyright 2025 NVIDIA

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

package e2e

import (
	"time"

	"github.com/nvidia/doca-platform/test/e2e/cleanup"

	. "github.com/onsi/ginkgo/v2"
	"k8s.io/utils/ptr"
)

func SDNBeforeSuite() {
	By("Setting SDN configs for the test")
	input.applySDNConfig(*conf)
}

// waitForSDNProvisioning waits for DPU provisioning and DPFOperatorConfig readiness for specs labeled Domain.RequiresNodes.
func waitForSDNProvisioning() {
	for _, label := range CurrentSpecReport().Labels() {
		if label == Domain.RequiresNodes {
			By("Waiting for provisioning")
			VerifyDPUClusterWithNodes(ctx, getProvisionDPUClustersInput())
			By("Waiting for DPU cluster pods to be ready")
			VerifyClusterPods(ctx, dpuClusterClient[0], dpuClusterPodsToVerify())
			By("Waiting for DPFOperatorConfig to be ready")
			VerifyDPFOperatorConfigReady(ctx, input.client, 20*time.Minute)
		}
	}
}

// NSIPathForSFC defaults to true, so every SFC scenario below exercises the NSI path.
var _ = Describe("DPF System tests - SDN", SpecPriority(SDNTestPriority), Labels{Domain.DPFSystem, Domain.SDN}, Ordered, func() {

	Context("DPU Service Function Chain", Labels{Domain.RequiresNodes, Domain.L2Connectivity}, func() {
		BeforeAll(waitForSDNProvisioning)

		It("create plain DPU chain and verify performance", func() {
			VerifyPlainServiceFunctionChain(ctx, input)
		})
		It("create HBN only DPU chain and verify performance", func() {
			verifyTraffic := setupBF3HBNTraffic(ctx, input, "sfc-hbn-test-ns")
			verifyTraffic()
		})
		It("create HBN only DPU chain and verify performance after killing HBN", func() {
			verifyTraffic := setupBF3HBNTraffic(ctx, input, "sfc-hbn-recovery-test-ns")
			verifyHBNPodRecovery(ctx, input, verifyTraffic)
		})
		It("propagates physical uplink state to HBN", func() {
			VerifyHBNUplinkStatePropagation(ctx, input)
		})
		It("create simple chain and validate serviceMTU changes", func() {
			VerifyServiceMTUOnDPUPods(ctx, input)
		})
		It("create Pods running in the DPUCluster via DPUService and verify RDMA traffic between them", func() {
			VerifyDPUPodToPodRDMATraffic(ctx, input)
		})
	})

	Context("BF4 HBN", Labels{Domain.RequiresNodes, Domain.ZeroTrust}, func() {
		BeforeAll(func() {
			// AstraEnabled identifies CI setups whose switches are configured for this test.
			if input.blueFieldSoftware == nil || input.dpuSet == nil ||
				!ptr.Deref(input.dpuSet.Spec.DPUTemplate.Spec.AstraEnabled, false) {
				Skip("BF4 HBN requires switch configuration available only on Astra CI setups")
			}
			waitForSDNProvisioning()
		})
		It("verify HBN traffic and recovery after killing HBN", func() {
			verifyTraffic := setupBF4HBNTraffic(ctx, input)
			verifyHBNPodRecovery(ctx, input, verifyTraffic)
		})
	})

	// Ordered, so the platform side the two specs share (uplink interfaces, the gateway pools and HBN on
	// the DPUDeployment) is built once. Scoping it to the It instead would roll HBN out twice.
	Context("DPUService in a tenant namespace", Labels{Domain.RequiresNodes, Domain.L2Connectivity}, Ordered, func() {
		BeforeAll(func() {
			waitForSDNProvisioning()
			requireTwoDPUs(input)
			SetupTenantPlatform(ctx, input,
				cleanupTracker.RegisterScope(cleanup.NamedScopeManual(TenantPlatformScopeName)))
		})
		AfterAll(func() {
			CleanupTenantPlatform(ctx, input)
		})

		It("create a DPUService in its own namespace with a DPUServiceNAD and verify traffic through HBN", func() {
			VerifyTenantNamespaceViaNAD(ctx, input)
		})
		It("create a DPUService in its own namespace with its own chain and verify traffic through HBN", func() {
			VerifyTenantNamespaceViaChain(ctx, input)
		})
	})

	Context("Validate DPU Service NAD", Labels{Domain.DPFSystem, Domain.RequiresNodes, Domain.OCP}, func() {
		BeforeAll(waitForSDNProvisioning)

		It("create a pod consuming a DPUServiceNAD with all dependencies and check that it is created successfully", func() {
			ValidateDPUServiceNADConsumedByPod(ctx, input)
		})
		It("create a pod consuming a DPUServiceNAD published in another namespace", func() {
			ValidateDPUServiceNADFromOtherNamespaceConsumedByPod(ctx, input)
		})
		It("verify DPUServiceNAD metrics", func() {
			ValidateDPUServiceNADMetrics(ctx)
		})
	})
})
