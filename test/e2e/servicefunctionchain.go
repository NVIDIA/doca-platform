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
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/test/utils"
	"github.com/nvidia/doca-platform/test/utils/dpuservice"
	"github.com/nvidia/doca-platform/test/utils/netutils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// mtuTestConfig holds configuration values for MTU tests
type mtuTestConfig struct {
	service1ID              string
	service2ID              string
	chainName               string
	ipInterface             string
	podCount                int
	physicalInterfacePrefix string
	subnetPoolName          string
	nadName                 string
}

func VerifyPlainServiceFunctionChain(ctx context.Context, input *systemTestInput) {
	if !input.hasDpuNodes() {
		Skip("Skip test as there are not multiple nodes")
	}

	hostNamespace := "sfc-plain-test-ns"
	createTestNamespace(ctx, input.client, hostNamespace)

	vfIndex := 5
	setupPlainChainTest(ctx, input, vfIndex)

	By("Creating test pods")
	pod1Config, pod2Config := getPlainChainTestPodConfigs(ctx, input, hostNamespace, vfIndex)
	configs := []*netutils.TestPodConfig{&pod1Config, &pod2Config}
	netutils.CreateNadsFromConfig(ctx, input.client, configs)
	netutils.CreateAndWaitForPods(ctx, input.client, configs, netutilsPodOptions(CleanupScope.It), 10*time.Minute)

	By("Running traffic test between pods")
	netutils.RunTrafficTest(&hostClusterRESTClient, &input.restConfig, hostNamespace, pod1Config.Name, pod2Config.Name, pod2Config.IP)
}

const (
	// Host VF used by the HBN chain: VF3 on BF3 (K8s netutils pods), VF0 on BF4 (native host).
	bf3HBNVFIndex = 3
	bf4HBNVFIndex = 0

	hbnChainServiceName = "doca-hbn"

	// Each host gets a /29. Offset 1 is the host, offset 2 is the HBN gateway
	// (8 addresses per prefix: 2^(32-29)).
	hbnPrefixLength       = 29
	hbnAddressesPerSubnet = 8
	hbnGatewayOffset      = 2
)

// hbnHostAddress is one host's addresses in an HBN tenant /29.
type hbnHostAddress struct {
	ip      string
	gateway string
	// peerSubnet is the other host's /29, used as the static route destination.
	peerSubnet string
}

// hbnTenantNetworks is the first three octets of each tenant /24, in PF/pool
// order, so hbnAddress can append the host offset.
var hbnTenantNetworks = [...]string{"10.0.121", "10.0.122"}

// hbnAddress separates hosts into /29s so each remains behind its local HBN gateway.
func hbnAddress(network string, host, offset int) string {
	return fmt.Sprintf("%s.%d", network, hbnAddressesPerSubnet*host+offset)
}

// hbnHost returns the endpoint addresses for one host in a tenant network.
func hbnHost(network string, host int) hbnHostAddress {
	return hbnHostAddress{
		ip:         hbnAddress(network, host, 1),
		gateway:    hbnAddress(network, host, hbnGatewayOffset),
		peerSubnet: hbnAddress(network, 1-host, 0),
	}
}

// setupBF3HBNTraffic creates BF3 HBN endpoints and returns their traffic check.
func setupBF3HBNTraffic(ctx context.Context, input *systemTestInput, namespace string) func() {
	if input.numberOfDPUNodes != 2 {
		Skip("HBN traffic requires exactly two DPU nodes")
	}

	createTestNamespace(ctx, input.client, namespace)
	setupHBNOnlyTest(ctx, input, bf3HBNVFIndex)

	By("Creating BF3 host traffic pods")
	worker1, worker2 := getTwoWorkerNodeNames(ctx, input.client)
	pods := make([]*netutils.TestPodConfig, 0, 2)
	for i, worker := range []string{worker1, worker2} {
		address := hbnHost(hbnTenantNetworks[0], i)
		pods = append(pods, &netutils.TestPodConfig{
			Name:      fmt.Sprintf("pod%d", i+1),
			Namespace: namespace,
			NodeName:  worker,
			IP:        address.ip,
			DST:       address.peerSubnet,
			GW:        address.gateway,
			CIDR:      fmt.Sprint(hbnPrefixLength),
			VFIndex:   bf3HBNVFIndex,
		})
	}
	netutils.CreateNadsFromConfig(ctx, input.client, pods)
	netutils.CreateAndWaitForPods(ctx, input.client, pods, netutilsPodOptions(CleanupScope.It), 10*time.Minute)
	return func() {
		By("Running HBN traffic between BF3 host pods")
		netutils.RunTrafficTest(&hostClusterRESTClient, &input.restConfig, namespace, pods[0].Name, pods[1].Name, pods[1].IP)
	}
}

// verifyHBNPodRecovery checks traffic before and after replacing an HBN pod.
func verifyHBNPodRecovery(ctx context.Context, input *systemTestInput, verifyTraffic func()) {
	verifyTraffic()

	By("Deleting an HBN pod to verify recovery")
	deleteFirstFoundPodOnDpuCluster(ctx, hbnChainServiceName, input.namespace)
	By("Waiting for the HBN service to recover")
	dpuservice.WaitForDPUServices(ctx, input.client, input.namespace, []string{hbnChainServiceName})
	By("Waiting for the HBN pods to be ready in the DPU cluster")
	getReadyHBNPod(ctx, input.namespace)

	By("Verifying traffic after HBN recovery")
	verifyTraffic()
}

func VerifyHBNUplinkStatePropagation(ctx context.Context, input *systemTestInput) {
	if input.numberOfDPUNodes != 2 {
		// Test assumes that there are exactly 2 host nodes to match the DPU cluster.
		Skip("Skip test as there are not exactly 2 nodes")
	}

	setupHBNOnlyTest(ctx, input, bf3HBNVFIndex)

	const (
		uplink       = "p0"
		hbnInterface = uplink + "_if"
	)

	By("Finding a ready HBN pod")
	hbnPod := getReadyHBNPod(ctx, input.namespace)

	By(fmt.Sprintf("Waiting for %s HBN representor dependency", uplink))
	hbnRepresentor := waitForHBNRepresentorDependency(ctx, input.namespace, hbnPod.Spec.NodeName, uplink)

	dpuHostPod := createSFCNetutilsHostPod(ctx, input,
		fmt.Sprintf("hbn-uplink-state-%s", utilrand.String(5)), hbnPod.Spec.NodeName)

	waitForLinkState := func(expectedState string) {
		Eventually(func(g Gomega) {
			assertInterfaceOperState(g, dpuHostPod, uplink, expectedState)
			assertInterfaceOperState(g, dpuHostPod, hbnRepresentor, expectedState)
			assertInterfaceOperState(g, hbnPod, hbnInterface, expectedState)
		}).WithTimeout(3 * time.Minute).WithPolling(time.Second).Should(Succeed())
	}

	// Restoring the physical uplink is mandatory even when the assertion that follows fails.
	uplinkRestored := false
	DeferCleanup(func() {
		if !uplinkRestored {
			By(fmt.Sprintf("Restoring uplink %s on DPU node %s", uplink, hbnPod.Spec.NodeName))
			setDPUUplinkState(dpuHostPod, uplink, "up")
			waitForLinkState("up")
		}
	})

	By("Verifying the HBN dependency chain is initially up")
	waitForLinkState("up")

	By(fmt.Sprintf("Bringing physical uplink %s down", uplink))
	setDPUUplinkState(dpuHostPod, uplink, "down")

	By("Verifying the dependency representor and HBN interface transition down")
	waitForLinkState("down")

	By(fmt.Sprintf("Bringing physical uplink %s back up", uplink))
	setDPUUplinkState(dpuHostPod, uplink, "up")

	By("Verifying the dependency representor and HBN interface recover")
	waitForLinkState("up")
	uplinkRestored = true
}

// getReadyHBNPod gets a ready HBN pod from the DPU cluster.
func getReadyHBNPod(ctx context.Context, namespace string) *corev1.Pod {
	hbnPods := netutils.GetReadyPodsMatchingLabels(
		ctx, dpuClusterClient[0], namespace,
		map[string]string{"svc.dpu.nvidia.com/service": hbnChainServiceName}, 2,
	)
	return hbnPods[0]
}

// waitForHBNRepresentorDependency gets the uplink dependency from the ready SFC controller pod on nodeName.
func waitForHBNRepresentorDependency(ctx context.Context, namespace, nodeName, uplink string) string {
	readySFCControllerPods := netutils.GetReadyPodsMatchingLabels(
		ctx, dpuClusterClient[0], namespace,
		map[string]string{"name": "sfc-controller-node"}, 2,
	)
	sfcControllerPod := netutils.GetPodOnNode(readySFCControllerPods, nodeName)
	Expect(sfcControllerPod).ToNot(BeNil(), "no ready SFC controller pod found on DPU node %s", nodeName)

	var hbnRepresentor string
	Eventually(func(g Gomega) {
		output, err := netutils.ExecInPodOnce(dpuClusterRestClient[0], dpuClusterRestConfig[0],
			sfcControllerPod.Namespace, sfcControllerPod.Name,
			[]string{"ovs-vsctl", "--data=bare", "--no-heading", "--if-exists", "get", "Interface", uplink, "external_ids:dependencies"})
		g.Expect(err).NotTo(HaveOccurred(), "failed to read dependency for uplink %s on DPU node %s: %s", uplink, nodeName, output)
		dependency := strings.TrimSpace(output)
		g.Expect(dependency).ToNot(Or(BeEmpty(), Equal("[]")),
			"uplink %s on DPU node %s has no external_ids:dependencies value", uplink, nodeName)
		if err != nil || dependency == "" || dependency == "[]" {
			return
		}

		hbnRepresentor = dependency
	}).WithTimeout(2 * time.Minute).WithPolling(time.Second).Should(Succeed())
	return hbnRepresentor
}

// createSFCNetutilsHostPod creates a privileged hostNetwork netutils pod on nodeName,
// waits for it to be Ready and registers its deletion.
func createSFCNetutilsHostPod(ctx context.Context, input *systemTestInput, podName, nodeName string) *corev1.Pod {
	By(fmt.Sprintf("Creating netutils pod %s/%s on DPU node %s", input.namespace, podName, nodeName))
	pod := netutils.NewHostPod(podName, input.namespace, nodeName, fmt.Sprintf("%s:%s", netutilsImage, tag)).
		WithLabels(CleanupScope.It).
		WithImagePullSecret(dpfPullSecretName).
		WithSysMount().
		WithTerminationGracePeriod(0).
		Build()
	pod = netutils.CreateHostPod(ctx, dpuClusterClient[0], pod)

	DeferCleanup(func(ctx context.Context) {
		netutils.DeletePodBestEffort(ctx, dpuClusterClient[0], pod)
	})

	netutils.WaitForPodReady(ctx, dpuClusterClient[0], pod, 2*time.Minute)
	return pod
}

// setDPUUplinkState sets the state of the DPU uplink interface from a hostNetwork pod
func setDPUUplinkState(dpuHostPod *corev1.Pod, uplink, state string) {
	Eventually(func(g Gomega) {
		output, err := netutils.ExecInPodOnce(dpuClusterRestClient[0], dpuClusterRestConfig[0], dpuHostPod.Namespace, dpuHostPod.Name,
			[]string{"ip", "link", "set", "dev", uplink, state})
		g.Expect(err).ToNot(HaveOccurred(), "failed to set uplink %s %s from DPU host pod %s/%s: %s", uplink, state, dpuHostPod.Namespace, dpuHostPod.Name, output)
	}).WithTimeout(3 * time.Minute).WithPolling(time.Second).Should(Succeed())
}

// assertInterfaceOperState asserts the operstate of the given interface in the given pod
func assertInterfaceOperState(g Gomega, pod *corev1.Pod, interfaceName, expectedState string) {
	output, err := netutils.ExecInPodOnce(dpuClusterRestClient[0], dpuClusterRestConfig[0], pod.Namespace, pod.Name,
		[]string{"cat", fmt.Sprintf("/sys/class/net/%s/operstate", interfaceName)})
	g.Expect(err).NotTo(HaveOccurred(), "failed to read operstate for interface %s from pod %s/%s: %s", interfaceName, pod.Namespace, pod.Name, output)
	g.Expect(strings.TrimSpace(output)).To(Equal(expectedState), "interface %s in pod %s/%s did not transition to operstate %s", interfaceName, pod.Namespace, pod.Name, expectedState)
}

func VerifyServiceMTUOnDPUPods(ctx context.Context, input *systemTestInput) {
	if input.numberOfDPUNodes != 2 {
		// Test assumes that there are exactly 2 host nodes to match the DPU cluster
		Skip("Skip test as there are not exactly 2 nodes")
	}

	const tunnelStabilizationWait = 15 * time.Second

	mtuTestLowerMTU := testMTUValue
	mtuTestDefaultMTU := 1500

	cfg := &mtuTestConfig{
		service1ID:              "service1",
		service2ID:              "service2",
		chainName:               "echo-server-to-p0",
		ipInterface:             "pf0sf5_if",
		podCount:                2,
		physicalInterfacePrefix: "p0",
		subnetPoolName:          "subnet-pool1",
		nadName:                 "test-sfc-nad",
	}

	setupMTUServiceFunctionChain(ctx, input, mtuTestDefaultMTU, cfg)

	By("Waiting for pods to be ready and capturing initial pod names")
	var initialPod1Names, initialPod2Names []string
	Eventually(func(g Gomega) {
		serviceConfigs := []struct {
			serviceID string
			podNames  *[]string
		}{
			{cfg.service1ID, &initialPod1Names},
			{cfg.service2ID, &initialPod2Names},
		}

		for _, svc := range serviceConfigs {
			pods := getActiveServicePods(ctx, g, input.namespace, svc.serviceID)
			*svc.podNames = make([]string, cfg.podCount)
			for i, pod := range pods {
				g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning), "Pod %s should be running", pod.Name)
				(*svc.podNames)[i] = pod.Name
			}
		}
	}).WithTimeout(10 * time.Minute).Should(Succeed())

	By(fmt.Sprintf("Testing inter-node (pod1->pod2) and intra-node (pod1->pod1) ping connectivity with MTU %d", mtuTestDefaultMTU))
	testPingBetweenPods(ctx, input.namespace, mtuTestDefaultMTU, cfg)

	By("Testing serviceMTU change triggers pod recreation")
	updatedPod1Names, updatedPod2Names := updateServiceMTUAndValidatePodRestart(ctx, input, input.namespace, initialPod1Names, initialPod2Names, mtuTestLowerMTU, cfg)

	By("Waiting for tunnel connection to stabilize after pod recreation")
	// TODO: replace fixed delay with proper tunnel re-establishment validation
	time.Sleep(tunnelStabilizationWait)

	By(fmt.Sprintf("Testing inter-node (pod1->pod2) and intra-node (pod1->pod1) ping connectivity with MTU %d", mtuTestLowerMTU))
	testPingBetweenPods(ctx, input.namespace, mtuTestLowerMTU, cfg)

	By("Reverting the serviceMTU to the original value, and validating ping connectivity")
	updateServiceMTUAndValidatePodRestart(ctx, input, input.namespace, updatedPod1Names, updatedPod2Names, mtuTestDefaultMTU, cfg)

	By("Waiting for tunnel connection to stabilize after pod recreation")
	time.Sleep(tunnelStabilizationWait)

	By(fmt.Sprintf("Testing inter-node (pod1->pod2) and intra-node (pod1->pod1) ping connectivity with MTU %d", mtuTestDefaultMTU))
	testPingBetweenPods(ctx, input.namespace, mtuTestDefaultMTU, cfg)
}

// updateServiceMTUAndValidatePodRestart tests that changing the serviceMTU triggers pod recreation
func updateServiceMTUAndValidatePodRestart(ctx context.Context, input *systemTestInput, namespace string, initialPod1Names, initialPod2Names []string, newMTU int, cfg *mtuTestConfig) ([]string, []string) {
	By("Updating serviceMTU in DPUServiceChain")
	// Use Patch instead of Update to avoid conflicts with concurrent controller updates
	dpuServiceChain := &dpuservicev1.DPUServiceChain{}
	Expect(input.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: cfg.chainName}, dpuServiceChain)).To(Succeed())
	originalDpuServiceChain := dpuServiceChain.DeepCopy()
	dpuServiceChain.Spec.Template.Spec.Template.Spec.Switches[0].ServiceMTU = ptr.To(newMTU)
	Expect(input.client.Patch(ctx, dpuServiceChain, client.MergeFrom(originalDpuServiceChain))).To(Succeed())

	By("Waiting for pods to be recreated with new names and be running")
	var newPod1Names, newPod2Names []string
	Eventually(func(g Gomega) {
		serviceConfigs := []struct {
			serviceID       string
			podNames        *[]string
			initialPodNames []string
		}{
			{cfg.service1ID, &newPod1Names, initialPod1Names},
			{cfg.service2ID, &newPod2Names, initialPod2Names},
		}

		for _, svc := range serviceConfigs {
			pods := getActiveServicePods(ctx, g, namespace, svc.serviceID)
			*svc.podNames = make([]string, cfg.podCount)
			for i, pod := range pods {
				g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning), "Pod %s should be running", pod.Name)
				// Verify pod name is different from initial names
				g.Expect(svc.initialPodNames).NotTo(ContainElement(pod.Name), "Pod %s should have been recreated with a new name", pod.Name)
				(*svc.podNames)[i] = pod.Name
			}
		}
	}).WithTimeout(10 * time.Minute).Should(Succeed())

	return newPod1Names, newPod2Names
}

// getActiveServicePods gets and filters active (non-terminating) pods for a service
func getActiveServicePods(ctx context.Context, g Gomega, namespace, serviceID string) []corev1.Pod {
	podList := &corev1.PodList{}
	g.Expect(dpuClusterClient[0].List(ctx, podList, client.MatchingLabels{"svc.dpu.nvidia.com/service": serviceID}, client.InNamespace(namespace))).ToNot(HaveOccurred())

	var activePods []corev1.Pod
	for _, pod := range podList.Items {
		if pod.DeletionTimestamp == nil {
			activePods = append(activePods, pod)
		}
	}
	g.Expect(activePods).To(HaveLen(2), "Expected exactly 2 active pods for service %s, but found %d (total including terminating: %d)", serviceID, len(activePods), len(podList.Items))
	return activePods
}

// testPingBetweenPods tests ping connectivity between pod1 on different nodes
func testPingBetweenPods(ctx context.Context, namespace string, mtu int, cfg *mtuTestConfig) {
	// Get pods for both services and find correctly positioned pods for testing
	// Retry until exactly 2 active pods exist for each service and they're positioned correctly
	var pod1Node1, pod1Node2, pod2Node1 *corev1.Pod
	Eventually(func(g Gomega) {
		service1Pods := getActiveServicePods(ctx, g, namespace, cfg.service1ID)
		service2Pods := getActiveServicePods(ctx, g, namespace, cfg.service2ID)

		pod1Node1 = &service1Pods[0]
		for i := 0; i < 2; i++ {
			if service1Pods[i].Spec.NodeName != pod1Node1.Spec.NodeName {
				pod1Node2 = &service1Pods[i]
			}
			if service2Pods[i].Spec.NodeName == pod1Node1.Spec.NodeName {
				pod2Node1 = &service2Pods[i]
			}
		}
		g.Expect(pod1Node2).NotTo(BeNil(), "Should find service1 pod on a different node")
		g.Expect(pod2Node1).NotTo(BeNil(), "Should find service2 pod on the same node as pod1Node1")
	}, 2*time.Minute, 5*time.Second).Should(Succeed())

	pod1Node1IP := getPodIPForInterface(Default, *pod1Node1, cfg.ipInterface)
	pod1Node2IP := getPodIPForInterface(Default, *pod1Node2, cfg.ipInterface)
	pod2Node1IP := getPodIPForInterface(Default, *pod2Node1, cfg.ipInterface)

	By(fmt.Sprintf("Testing ping fails from %s (%s) to %s (%s) with MTU %d on the same node", pod1Node1.Name, pod1Node1IP, pod2Node1.Name, pod2Node1IP, mtu+1))
	netutils.AssertPingFailureWithMTU(&dpuClusterRestClient[0], &dpuClusterRestConfig[0], namespace, pod1Node1.Name, pod2Node1IP, mtu+1, mtu)

	By(fmt.Sprintf("Testing ping fails from %s (%s) to %s (%s) with MTU %d on different nodes", pod1Node1.Name, pod1Node1IP, pod1Node2.Name, pod1Node2IP, mtu+1))
	netutils.AssertPingFailureWithMTU(&dpuClusterRestClient[0], &dpuClusterRestConfig[0], namespace, pod1Node1.Name, pod1Node2IP, mtu+1, mtu)

	By(fmt.Sprintf("Testing ping from %s (%s) to %s (%s) with MTU %d on the same node", pod1Node1.Name, pod1Node1IP, pod2Node1.Name, pod2Node1IP, mtu))
	netutils.AssertPingSuccessWithMTU(&dpuClusterRestClient[0], &dpuClusterRestConfig[0], namespace, pod1Node1.Name, pod2Node1IP, mtu)

	By(fmt.Sprintf("Testing ping from %s (%s) to %s (%s) with MTU %d on different nodes", pod1Node1.Name, pod1Node1IP, pod1Node2.Name, pod1Node2IP, mtu))
	netutils.AssertPingSuccessWithMTU(&dpuClusterRestClient[0], &dpuClusterRestConfig[0], namespace, pod1Node1.Name, pod1Node2IP, mtu)

	By(fmt.Sprintf("Testing ping from %s (%s) to %s (%s) with MTU %d on different nodes", pod1Node2.Name, pod1Node2IP, pod1Node1.Name, pod1Node1IP, mtu))
	netutils.AssertPingSuccessWithMTU(&dpuClusterRestClient[0], &dpuClusterRestConfig[0], namespace, pod1Node2.Name, pod1Node1IP, mtu)

}

func getPlainChainTestPodConfigs(ctx context.Context, input *systemTestInput, namespace string, vfIndex int) (netutils.TestPodConfig, netutils.TestPodConfig) {
	workerNode1, workerNode2 := getTwoWorkerNodeNames(ctx, input.client)

	pod1Config := netutils.TestPodConfig{
		Name:      "pod1",
		Namespace: namespace,
		IP:        "10.1.121.1",
		NodeName:  workerNode1,
		VFIndex:   vfIndex,
		CIDR:      "24",
	}
	pod2Config := netutils.TestPodConfig{
		Name:      "pod2",
		Namespace: namespace,
		IP:        "10.1.121.2",
		NodeName:  workerNode2,
		VFIndex:   vfIndex,
		CIDR:      "24",
	}

	return pod1Config, pod2Config
}

// setupPlainChainTest creates a test environment for a plain service function chain
func setupPlainChainTest(ctx context.Context, input *systemTestInput, vfIndex int) {
	interfaceConfigs := append(uplinkInterfaceConfigs(input.namespace, "p0"), []dpuservice.TestDPUServiceInterfaceConfig{
		{
			Name:          fmt.Sprintf("pf0vf%d", vfIndex),
			Type:          "vf",
			Namespace:     input.namespace,
			InterfaceName: fmt.Sprintf("pf0vf%d", vfIndex),
			PFIndex:       0,
			VFIndex:       vfIndex,
			Labels: map[string]string{
				"vf": fmt.Sprintf("pf0vf%d", vfIndex),
			},
		},
	}...)

	By("Wait for prerequisite services")
	dpuservice.WaitForDPUServices(ctx, input.client, input.namespace, []string{"sfc-controller"})

	By("Create and wait for DPU service interfaces")
	createAndWaitForInterfaces(ctx, input.client, input.dpuServiceInterfaceTemplate, interfaceConfigs)

	By("Create plain DPU service chain")
	dpuServiceChain := utils.GenerateDPUObj("netutils-to-p0", input.namespace, input.dpuServiceChainTemplate.DeepCopy())
	Expect(input.client.Create(ctx, dpuServiceChain)).To(Succeed())

	By("Verify underlying DPU objects are ready")
	dpuservice.VerifyUnderlyingDPUObjectsReady(ctx, dpuClusterClient[0], input.namespace, interfaceConfigs, []string{"netutils-to-p0"})
}

// setupHBNOnlyTest creates a test environment for a HBN only service function chain
func setupHBNOnlyTest(ctx context.Context, input *systemTestInput, vfIndex int) {
	dpuNode1, dpuNode2 := getDPUNodesInOrder(ctx, input.client, dpuClusterClient[0])
	setupHBNOnlyTestOnNodes(ctx, input, vfIndex, dpuNode1.Name, dpuNode2.Name)
}

// setupHBNOnlyTestOnNodes uses explicit DPU nodes because Zero Trust traffic hosts are not Kubernetes workers.
func setupHBNOnlyTestOnNodes(ctx context.Context, input *systemTestInput, vfIndex int, node1, node2 string) {
	hbnNetwork := "mybrhbn"
	interfaceConfigs := uplinkInterfaceConfigs(input.namespace, "p0", "p1")
	ipamConfigs := make([]dpuservice.TestIPAMConfig, 0, 1+len(hbnTenantNetworks))
	ipamConfigs = append(ipamConfigs, dpuservice.TestIPAMConfig{
		Name:       "loopback",
		Network:    "11.0.0.0/24",
		PrefixSize: 32,
	})

	// Isolate each PF in its own tenant and pool so both native BF4 datapaths are exercised.
	for pf, tenant := range hbnTenantNetworks {
		vf := fmt.Sprintf("pf%dvf%d", pf, vfIndex)
		interfaceConfigs = append(interfaceConfigs,
			dpuservice.TestDPUServiceInterfaceConfig{
				Name:          vf + "-rep",
				Namespace:     input.namespace,
				Type:          "vf",
				InterfaceName: vf,
				PFIndex:       pf,
				VFIndex:       vfIndex,
				Labels: map[string]string{
					"vf": vf,
				},
			},
			dpuservice.TestDPUServiceInterfaceConfig{
				Name:          vf + "-sf",
				Namespace:     input.namespace,
				Type:          "sf",
				InterfaceName: vf + "_if",
				ServiceID:     hbnChainServiceName,
				Network:       hbnNetwork,
				Labels: map[string]string{
					dpuservicev1.DPFServiceIDLabelKey: hbnChainServiceName,
					"svc.dpu.nvidia.com/interface":    vf + "_sf",
				},
			})
		ipamConfigs = append(ipamConfigs, dpuservice.TestIPAMConfig{
			Name:         fmt.Sprintf("pool%d", pf+1),
			Network:      tenant + ".0/24",
			GatewayIndex: hbnGatewayOffset,
			PrefixSize:   hbnPrefixLength,
			DPU1Subnet:   fmt.Sprintf("%s/%d", hbnAddress(tenant, 0, 0), hbnPrefixLength),
			DPU2Subnet:   fmt.Sprintf("%s/%d", hbnAddress(tenant, 1, 0), hbnPrefixLength),
		})
	}
	for _, uplink := range []string{"p0", "p1"} {
		interfaceConfigs = append(interfaceConfigs, dpuservice.TestDPUServiceInterfaceConfig{
			Name:          uplink + "-sf",
			Namespace:     input.namespace,
			Type:          "sf",
			InterfaceName: uplink + "_if",
			ServiceID:     hbnChainServiceName,
			Network:       hbnNetwork,
			Labels: map[string]string{
				dpuservicev1.DPFServiceIDLabelKey: hbnChainServiceName,
				"svc.dpu.nvidia.com/interface":    uplink + "_sf",
			},
		})
	}

	By("Wait for prerequisite services")
	dpuservice.WaitForDPUServices(ctx, input.client, input.namespace, []string{"sfc-controller"})

	By("Create and wait for DPU service interfaces")
	createAndWaitForInterfaces(ctx, input.client, input.dpuServiceInterfaceTemplate, interfaceConfigs)

	By("Create HBN only service chains")
	createHBNServiceChains(ctx, input.client, input.namespace, vfIndex, input.dpuServiceChainTemplate)

	By("Create HBN IPAMs")
	createHBNIPAMsOnNodes(ctx, input.client, input.namespace, input.dpuServiceIPAMTemplate, ipamConfigs, node1, node2)

	By("Create and wait for HBN service")
	createHBNService(ctx, input.client, node1, node2, input.namespace, input.dpuServiceHBN, vfIndex)
	dpuservice.WaitForDPUServices(ctx, input.client, input.namespace, []string{hbnChainServiceName})

	By("Verify underlying ServiceChain and ServiceInterface objects are ready")
	dpuservice.VerifyUnderlyingDPUObjectsReady(ctx, dpuClusterClient[0], input.namespace, interfaceConfigs, []string{"hbn-to-fabric", "host-to-hbn"})
}

// createHBNService deploys the HBN service.
func createHBNService(ctx context.Context, testClient client.Client, node1InDPUCluster string, node2InDPUCluster string, namespace string, dpuServiceHBNTemplate *dpuservicev1.DPUService, vfIndex int) {
	dpuServiceHBN := utils.GenerateDPUObj(hbnChainServiceName, namespace, dpuServiceHBNTemplate.DeepCopy())
	// Guard the VF3 contract so replacement cannot silently leave HBN on the wrong VF.
	Expect(dpuServiceHBN.Spec.Interfaces).To(
		ContainElements("pf0vf3-sf", "pf1vf3-sf"),
		"HBN DPUService template must use VF3 as the replacement baseline",
	)
	vfNames := strings.NewReplacer(
		"pf0vf3", fmt.Sprintf("pf0vf%d", vfIndex),
		"pf1vf3", fmt.Sprintf("pf1vf%d", vfIndex),
	)
	for i, name := range dpuServiceHBN.Spec.Interfaces {
		dpuServiceHBN.Spec.Interfaces[i] = vfNames.Replace(name)
	}
	const networksAnnotation = "k8s.v1.cni.cncf.io/networks"
	Expect(dpuServiceHBN.Spec.ServiceDaemonSet).NotTo(BeNil(), "HBN DPUService template is missing serviceDaemonSet")
	annotations := dpuServiceHBN.Spec.ServiceDaemonSet.Annotations
	Expect(annotations).NotTo(BeNil(), "HBN DPUService template is missing %s", networksAnnotation)
	annotations[networksAnnotation] = vfNames.Replace(annotations[networksAnnotation])
	dpuServiceHBN.Spec.HelmChart.Values.Raw = []byte(vfNames.Replace(string(dpuServiceHBN.Spec.HelmChart.Values.Raw)))

	perDPUValuesYAML := fmt.Sprintf(`- hostnamePattern: "*"
  values:
    bgp_peer_group: hbn
    vrf1: RED
    l3vni1: 100001
    vrf2: BLUE
    l3vni2: 100002
- hostnamePattern: "%s"
  values:
    bgp_autonomous_system: 65101
- hostnamePattern: "%s"
  values:
    bgp_autonomous_system: 65201`, node1InDPUCluster, node2InDPUCluster)

	existingData := make(map[string]interface{})
	Expect(json.Unmarshal(dpuServiceHBN.Spec.HelmChart.Values.Raw, &existingData)).To(Succeed())

	config, exists := existingData["configuration"].(map[string]interface{})
	Expect(exists).To(BeTrue())
	config["perDPUValuesYAML"] = perDPUValuesYAML

	mergedRaw, err := json.Marshal(existingData)
	Expect(err).NotTo(HaveOccurred())
	dpuServiceHBN.Spec.HelmChart.Values.Raw = mergedRaw

	Expect(testClient.Create(ctx, dpuServiceHBN)).To(Succeed())
}

// deleteFirstFoundPodOnDpuCluster deletes the first pod matching the substring from the DPU cluster
func deleteFirstFoundPodOnDpuCluster(ctx context.Context, podSubstrNameToDelete string, namespace string) {
	pods := &corev1.PodList{}
	deletedPodName := ""
	Expect(dpuClusterClient[0].List(ctx, pods, client.InNamespace(namespace))).To(Succeed())
	for _, pod := range pods.Items {
		if strings.Contains(pod.Name, podSubstrNameToDelete) {
			deletedPodName = pod.Name
			Expect(dpuClusterClient[0].Delete(ctx, &pod)).To(Succeed())
			break
		}
	}
	Expect(deletedPodName).NotTo(BeEmpty())
	Eventually(func(g Gomega) {
		g.Expect(dpuClusterClient[0].Get(ctx, client.ObjectKey{Namespace: namespace, Name: deletedPodName}, &corev1.Pod{})).To(MatchError(ContainSubstring("not found")))
	}, 10*time.Minute).Should(Succeed())
}

// createAndWaitForInterfaces creates the DPU service interfaces and waits for them to be ready
func createAndWaitForInterfaces(ctx context.Context, client client.Client, dpuServiceInterfaceTemplate *dpuservicev1.DPUServiceInterface, interfaceConfigs []dpuservice.TestDPUServiceInterfaceConfig) {
	for _, interfaceConfig := range interfaceConfigs {
		createDPUServiceInterface(ctx, interfaceConfig, dpuServiceInterfaceTemplate, client)
	}

	Eventually(func(g Gomega) {
		for _, interfaceConfig := range interfaceConfigs {
			g.Expect(dpuservice.IsDPUServiceInterfaceReady(ctx, g, client, interfaceConfig.Name, interfaceConfig.Namespace)).To(BeTrue())
		}
	}, 10*time.Minute).Should(Succeed())
}

// createDPUServiceInterface creates a DPU service interface with the given name, type and namespace
func createDPUServiceInterface(ctx context.Context, interfaceConfig dpuservice.TestDPUServiceInterfaceConfig, dpuServiceInterfaceTemplate *dpuservicev1.DPUServiceInterface, testClient client.Client) {
	dpuServiceInterface := utils.GenerateDPUObj(interfaceConfig.Name, interfaceConfig.Namespace, dpuServiceInterfaceTemplate.DeepCopy())
	switch interfaceConfig.Type {
	case "physical":
		dpuservice.SetDPUServiceInterfacePhysical(dpuServiceInterface, interfaceConfig)
	case "vf":
		dpuservice.SetDPUServiceInterfaceVF(dpuServiceInterface, interfaceConfig)
	case "sf":
		dpuservice.SetDPUServiceInterfaceSF(dpuServiceInterface, interfaceConfig)
	case "patch":
		dpuservice.SetDPUServiceInterfacePatch(dpuServiceInterface, interfaceConfig)
	default:
		Expect(fmt.Errorf("invalid interface type: %s", interfaceConfig.Type)).To(Succeed())
	}
	if interfaceConfig.NodeSelector != nil {
		dpuServiceInterface.Spec.Template.Spec.NodeSelector = interfaceConfig.NodeSelector
	}
	// Last, the patch setter above replaces the object labels GenerateDPUObj defaults to.
	if interfaceConfig.CleanupLabels != nil {
		dpuServiceInterface.SetLabels(interfaceConfig.CleanupLabels)
	}
	Expect(client.IgnoreAlreadyExists(testClient.Create(ctx, dpuServiceInterface))).To(Succeed())
}

// createHBNServiceChains creates the necessary service chains for HBN
func createHBNServiceChains(ctx context.Context, client client.Client, namespace string, vfIndex int, dpuServiceChainTemplate *dpuservicev1.DPUServiceChain) {
	// Create fabric chain
	fabricChain := utils.GenerateDPUObj("hbn-to-fabric", namespace, dpuServiceChainTemplate.DeepCopy())
	dpuservice.SetHBNChainSwitches(fabricChain, "uplink", "p0", "p1")
	Expect(client.Create(ctx, fabricChain)).To(Succeed())

	// Create host chain
	hostChain := utils.GenerateDPUObj("host-to-hbn", namespace, dpuServiceChainTemplate.DeepCopy())
	dpuservice.SetHBNChainSwitches(hostChain, "vf", fmt.Sprintf("pf0vf%d", vfIndex), fmt.Sprintf("pf1vf%d", vfIndex))
	Expect(client.Create(ctx, hostChain)).To(Succeed())
}

// createHBNIPAMs creates the IPAM configurations for HBN
func createHBNIPAMs(ctx context.Context, client client.Client, namespace string, dpuServiceIPAMTemplate *dpuservicev1.DPUServiceIPAM, IPAMConfigs []dpuservice.TestIPAMConfig) {
	dpuNode1, dpuNode2 := getDPUNodesInOrder(ctx, client, dpuClusterClient[0])
	createHBNIPAMsOnNodes(ctx, client, namespace, dpuServiceIPAMTemplate, IPAMConfigs, dpuNode1.Name, dpuNode2.Name)
}

// createHBNIPAMsOnNodes binds HBN subnet allocations to the specified DPU nodes.
func createHBNIPAMsOnNodes(ctx context.Context, client client.Client, namespace string, dpuServiceIPAMTemplate *dpuservicev1.DPUServiceIPAM, IPAMConfigs []dpuservice.TestIPAMConfig, node1, node2 string) {
	for _, config := range IPAMConfigs {
		DPUServiceIPAM := utils.GenerateDPUObj(config.Name, namespace, dpuServiceIPAMTemplate.DeepCopy())
		if config.CleanupLabels != nil {
			DPUServiceIPAM.SetLabels(config.CleanupLabels)
		}
		dpuservice.SetDPUServiceHBNIPAM(DPUServiceIPAM, config, node1, node2)
		Expect(client.Create(ctx, DPUServiceIPAM)).To(Succeed())
	}
}

func setupMTUServiceFunctionChain(ctx context.Context, input *systemTestInput, mtu int, cfg *mtuTestConfig) {
	By("Wait for prerequisite services")
	dpuservice.WaitForDPUServices(ctx, input.client, input.namespace, []string{"sfc-controller"})

	By("Create DPU service interfaces for service function")
	interfaceConfigs := make([]dpuservice.TestDPUServiceInterfaceConfig, 0, 3)
	interfaceConfigs = append(interfaceConfigs, dpuservice.TestDPUServiceInterfaceConfig{
		Name:          cfg.physicalInterfacePrefix,
		Type:          "physical",
		Namespace:     input.namespace,
		InterfaceName: cfg.physicalInterfacePrefix,
		Labels: map[string]string{
			"uplink": cfg.physicalInterfacePrefix,
		},
	})

	for _, serviceID := range []string{cfg.service1ID, cfg.service2ID} {
		interfaceConfigs = append(interfaceConfigs, dpuservice.TestDPUServiceInterfaceConfig{
			Name:          fmt.Sprintf("%s-%s", cfg.physicalInterfacePrefix+"-sf", serviceID),
			Type:          "sf",
			Namespace:     input.namespace,
			InterfaceName: cfg.ipInterface,
			Network:       cfg.nadName,
			ServiceID:     serviceID,
			Labels: map[string]string{
				"svc.dpu.nvidia.com/service":   serviceID,
				"svc.dpu.nvidia.com/interface": "p0_sf",
			},
		})
	}

	By("Create and wait for DPU service interfaces")
	createAndWaitForInterfaces(ctx, input.client, input.dpuServiceInterfaceTemplate, interfaceConfigs)

	By("Create IPAM for service function")
	dpuServiceIPAM := utils.GenerateDPUObj(cfg.subnetPoolName, input.namespace, input.dpuServiceIPAMTemplate.DeepCopy())
	dpuServiceIPAM.Spec.IPV4Subnet = &dpuservicev1.Subnet{
		Subnet:         "10.44.44.0/24",
		Gateway:        "10.44.44.1",
		PerNodeIPCount: 50,
	}
	dpuServiceIPAM.Spec.ObjectMeta.Labels = map[string]string{
		"svc.dpu.nvidia.com/pool": cfg.subnetPoolName,
	}
	Expect(input.client.Create(ctx, dpuServiceIPAM)).To(Succeed())

	By("Create DPUServiceNAD for automatic resource injection")
	dpuServiceNAD := utils.GenerateDPUObj(cfg.nadName, input.namespace, input.dpuServiceNAD.DeepCopy())
	dpuServiceNAD.Spec.ServiceMTU = mtu
	Expect(input.client.Create(ctx, dpuServiceNAD)).To(Succeed())

	By("Create netutils DPU services")
	for _, serviceID := range []string{cfg.service1ID, cfg.service2ID} {
		dpuService := utils.GenerateDPUObj(serviceID, input.namespace, input.dpuService.DeepCopy())
		configureNetutilsDPUService(dpuService, serviceID)
		Expect(input.client.Create(ctx, dpuService)).To(Succeed())
	}

	By("Create DPU service chain for service function")
	dpuServiceChain := utils.GenerateDPUObj(cfg.chainName, input.namespace, input.dpuServiceChainTemplate.DeepCopy())
	dpuServiceChain.Spec.Template.Spec.Template.Spec.Switches = []dpuservicev1.Switch{
		{
			Ports: []dpuservicev1.Port{
				{
					ServiceInterface: dpuservicev1.ServiceIfc{
						MatchLabels: map[string]string{
							"uplink": cfg.physicalInterfacePrefix,
						},
					},
				},
				{
					ServiceInterface: dpuservicev1.ServiceIfc{
						IPAM: &dpuservicev1.IPAM{
							MatchLabels: map[string]string{
								"svc.dpu.nvidia.com/pool": cfg.subnetPoolName,
							},
						},
						MatchLabels: map[string]string{
							"svc.dpu.nvidia.com/interface": cfg.physicalInterfacePrefix + "_sf",
							"svc.dpu.nvidia.com/service":   cfg.service1ID,
						},
					},
				},
				{
					ServiceInterface: dpuservicev1.ServiceIfc{
						IPAM: &dpuservicev1.IPAM{
							MatchLabels: map[string]string{
								"svc.dpu.nvidia.com/pool": cfg.subnetPoolName,
							},
						},
						MatchLabels: map[string]string{
							"svc.dpu.nvidia.com/interface": cfg.physicalInterfacePrefix + "_sf",
							"svc.dpu.nvidia.com/service":   cfg.service2ID,
						},
					},
				},
			},
			ServiceMTU: ptr.To(mtu),
		},
	}
	Expect(input.client.Create(ctx, dpuServiceChain)).To(Succeed())

	By("Verify underlying DPU objects are ready")
	dpuservice.VerifyUnderlyingDPUObjectsReady(ctx, dpuClusterClient[0], input.namespace, interfaceConfigs, []string{cfg.chainName})
}

// configureNetutilsDPUService configures a DPUService for netutils using the dummydpuservice chart
func configureNetutilsDPUService(dpuService *dpuservicev1.DPUService, serviceID string) {
	dpuService.Spec.ServiceID = &serviceID

	dpuService.Spec.Interfaces = []string{fmt.Sprintf("%s-%s", "p0-sf", serviceID)}

	dpuService.Spec.HelmChart.Source = dpuservicev1.ApplicationSource{
		Chart:   "dummydpuservice-chart",
		Version: tag,
		RepoURL: helmRegistry,
	}

	values := make(map[string]any)
	values["imagePullSecrets"] = []map[string]string{{"name": dpfPullSecretName}}
	values["image"] = map[string]string{"repository": netutilsImage}
	rawValues, err := json.Marshal(values)
	Expect(err).NotTo(HaveOccurred())
	dpuService.Spec.HelmChart.Values.Raw = rawValues
}
