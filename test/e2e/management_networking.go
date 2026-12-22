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

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/netip"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	internalutils "github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/test/e2e/cleanup"
	"github.com/nvidia/doca-platform/test/utils/netutils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const managementNetworkingTimeout = 3 * time.Minute

type managementNetwork struct {
	input         *systemTestInput
	index         int
	operator      *operatorv1.DPFOperatorConfig
	cluster       *provisioningv1.DPUCluster
	scope         *cleanup.Scope
	adminREST     *rest.Config
	podMTU        int
	flannelRanges map[string]netip.Prefix
}

// ValidateManagementNetworking checks Flannel and traffic in tenants with two ready DPUs.
func ValidateManagementNetworking(ctx context.Context, input *systemTestInput) {
	if input.config.Spec.DeploymentMode != operatorv1.DeploymentModeZeroTrust || !input.hasDpuNodes() {
		Skip("Management networking requires a Zero Trust setup with DPUs")
	}
	checked := 0
	for i, cluster := range input.dpuClusters {
		nodes := &corev1.NodeList{}
		Expect(dpuClusterClient[i].List(ctx, nodes)).To(Succeed(), "list DPU nodes for tenant %s", cluster.Name)
		selected := make([]corev1.Node, 0, 2)
		for _, node := range nodes.Items {
			if cutil.IsNodeReady(&node) && !node.Spec.Unschedulable {
				selected = append(selected, node)
				if len(selected) == 2 {
					break
				}
			}
		}
		if len(selected) < 2 {
			By(fmt.Sprintf("Skipping tenant %s: need two Ready, schedulable DPU nodes, found %d", cluster.Name, len(selected)))
			continue
		}
		By("Reading management networking for " + cluster.Name)
		operator, err := internalutils.GetDPFOperatorConfig(ctx, input.client)
		Expect(err).NotTo(HaveOccurred())
		Expect(operator.Spec.Networking.GetIPFamilyPolicy()).To(Equal(input.config.Spec.Networking.GetIPFamilyPolicy()), "deployed address-family policy")
		e := &managementNetwork{
			input:    input,
			index:    i,
			operator: operator,
			cluster:  &provisioningv1.DPUCluster{},
		}
		Expect(input.client.Get(ctx, client.ObjectKeyFromObject(cluster), e.cluster)).To(Succeed(), "read existing DPUCluster")
		Expect(e.cluster.Spec.Type).To(Equal(string(provisioningv1.KamajiCluster)), "management networking requires a Kamaji cluster")
		e.scope = cleanupTracker.RegisterScopeWithClient(cleanup.NamedScopeManual(fmt.Sprintf("management-networking-%d", i)), dpuClusterClient[i])
		e.scope.CleanupBefore()
		adminKey := client.ObjectKey{Namespace: e.cluster.Namespace, Name: e.cluster.Spec.Kubeconfig}
		admin := &corev1.Secret{}
		Expect(input.client.Get(ctx, adminKey, admin)).To(Succeed(), "read tenant kubeconfig")
		raw := admin.Data["super-admin.conf"]
		Expect(raw).NotTo(BeEmpty(), "tenant kubeconfig Secret has no super-admin.conf")
		adminHash := sha256.Sum256(raw)
		e.adminREST, err = clientcmd.RESTConfigFromKubeConfig(raw)
		Expect(err).NotTo(HaveOccurred(), "parse tenant kubeconfig")
		Expect(e.adminREST.Insecure).To(BeFalse(), "tenant kubeconfig must verify TLS")
		networkHash := networkFingerprint(operator)
		DeferCleanup(func(ctx context.Context) {
			By("Checking that the external kubeconfig and operator networking are unchanged")
			current := &corev1.Secret{}
			Expect(input.client.Get(ctx, adminKey, current)).To(Succeed(), "re-read external kubeconfig")
			Expect(sha256.Sum256(current.Data["super-admin.conf"])).To(Equal(adminHash), "external kubeconfig changed during the E2E run")
			currentOperator, err := internalutils.GetDPFOperatorConfig(ctx, input.client)
			Expect(err).NotTo(HaveOccurred())
			Expect(networkFingerprint(currentOperator)).To(Equal(networkHash), "operator networking changed during the E2E run")
		}, NodeTimeout(time.Minute))
		e.checkFlannelConfiguration(ctx)
		e.checkTraffic(ctx, selected)
		checked++
	}
	if checked == 0 {
		Skip("No tenant has two Ready, schedulable DPU nodes")
	}
}

// networkFingerprint detects changes to the operator's networking and Flannel specs.
func networkFingerprint(o *operatorv1.DPFOperatorConfig) [32]byte {
	b, _ := json.Marshal([]interface{}{o.Spec.Networking, o.Spec.Flannel})
	return sha256.Sum256(b)
}

// exec retries pod commands within the management-networking timeout.
func (e *managementNetwork) exec(ctx context.Context, pod *corev1.Pod, container string, args ...string) string {
	return netutils.ExecInContainerEventually(ctx, &dpuClusterRestClient[e.index], &dpuClusterRestConfig[e.index], pod.Namespace, pod.Name, container, args, managementNetworkingTimeout)
}

// eventually polls a check every second within the management-networking timeout.
func (e *managementNetwork) eventually(ctx context.Context, operation string, check func(context.Context) (bool, error)) {
	Eventually(func(g Gomega) bool {
		ready, err := check(ctx)
		g.Expect(err).NotTo(HaveOccurred(), operation)
		return ready
	}).WithTimeout(managementNetworkingTimeout).WithPolling(time.Second).Should(BeTrue(), operation)
}

// expectedFamilies returns the pod families in their preferred order.
func (e *managementNetwork) expectedFamilies() []string {
	switch e.operator.Spec.Networking.GetIPFamilyPolicy() {
	case operatorv1.IPFamilyPolicyIPv4:
		return []string{"4"}
	case operatorv1.IPFamilyPolicyIPv6:
		return []string{"6"}
	default:
		return []string{"6", "4"}
	}
}
