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
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvidia/doca-platform/test/utils/netshoot"
	"github.com/nvidia/doca-platform/test/utils/remotehost"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	bf4HBNNetutilsContainer = "hbn-netutils"
	// PCI IDs avoid relying on host netdev names that vary across setups.
	bf4HostPFVendorID = "0x15b3"
	bf4HostPFDeviceID = "0xa2df"
)

// bf4HBNEndpoint is one physical host paired with a DPU cluster node.
type bf4HBNEndpoint struct {
	worker   remotehost.Host
	nodeName string
	vfs      [len(hbnTenantNetworks)]string
}

// bf4HBNTraffic is the two-host BF4 HBN datapath under test.
type bf4HBNTraffic struct {
	input     *systemTestInput
	endpoints [2]bf4HBNEndpoint
}

// setupBF4HBNTraffic pairs hosts, deploys the shared HBN chain on VF0, and
// returns a function that runs iperf between the hosts.
func setupBF4HBNTraffic(ctx context.Context, input *systemTestInput) func() {
	traffic := &bf4HBNTraffic{input: input}
	traffic.prepareHosts(ctx)

	for pf := range hbnTenantNetworks {
		for i := range traffic.endpoints {
			traffic.configureHBNNetwork(i, pf)
		}
	}
	// Register after network cleanup so LIFO captures network state before removing it.
	DeferCleanup(func(ctx context.Context) {
		if CurrentSpecReport().Failed() {
			traffic.logDataPlane(ctx)
		}
	})

	setupHBNOnlyTestOnNodes(ctx, input, bf4HBNVFIndex, traffic.endpoints[0].nodeName, traffic.endpoints[1].nodeName)

	By("Checking each host can reach its local HBN gateway")
	for _, tenant := range hbnTenantNetworks {
		for i, endpoint := range traffic.endpoints {
			endpoint.worker.Ping(remotehost.Net{Destination: hbnHost(tenant, i).gateway})
		}
	}
	return traffic.verifyTraffic
}

// verifyTraffic runs iperf between the two hosts for each tenant.
func (t *bf4HBNTraffic) verifyTraffic() {
	By("Running HBN traffic between hosts")
	for _, tenant := range hbnTenantNetworks {
		firstIP := hbnHost(tenant, 0).ip
		secondIP := hbnHost(tenant, 1).ip
		remotehost.RunTrafficTest(t.endpoints[0].worker, t.endpoints[1].worker,
			remotehost.Net{Destination: secondIP, ClientBindIP: firstIP})
	}
}

// configureHBNNetwork puts the tenant address and peer-subnet route on the host VF.
func (t *bf4HBNTraffic) configureHBNNetwork(index, pf int) {
	endpoint := t.endpoints[index]
	worker, netdev := endpoint.worker, endpoint.vfs[pf]
	tenant := hbnTenantNetworks[pf]
	host := hbnHost(tenant, index)
	address := fmt.Sprintf("%s/%d", host.ip, hbnPrefixLength)
	route := fmt.Sprintf("%s/%d via %s dev %s", host.peerSubnet, hbnPrefixLength, host.gateway, netdev)
	By(fmt.Sprintf("Configuring HBN on host %s: %s via gateway %s", worker.Addr, address, host.gateway))
	output, err := worker.SSHWithSudo(fmt.Sprintf("$SUDO ip -4 address replace %s dev %s", address, netdev))
	Expect(err).NotTo(HaveOccurred(), "setting HBN host IP: %s", output)
	DeferCleanup(cleanupHBNHostNetwork, worker, fmt.Sprintf("$SUDO ip -4 address del %s dev %s", address, netdev))

	// Replace test-owned network state so setup is idempotent after interrupted cleanup.
	output, err = worker.SSHWithSudo("$SUDO ip route replace " + route)
	Expect(err).NotTo(HaveOccurred(), "setting HBN route: %s", output)
	DeferCleanup(cleanupHBNHostNetwork, worker, "$SUDO ip route del "+route)
}

// cleanupHBNHostNetwork is best effort so it cannot mask the test failure.
func cleanupHBNHostNetwork(worker remotehost.Host, command string) {
	if output, err := worker.SSHWithSudo(command); err != nil {
		GinkgoWriter.Printf("Could not clean up HBN network on %s: %v\n%s\n", worker.Addr, err, output)
	}
}

// prepareHosts maps each DPU cluster node to a physical host, brings up VF0, and starts traffic containers.
func (t *bf4HBNTraffic) prepareHosts(ctx context.Context) {
	nodes := getDPUClusterNodes(ctx, dpuClusterClient[0])
	Expect(nodes).To(HaveLen(2), "BF4 SDN traffic requires exactly two DPU cluster nodes")
	slices.SortFunc(nodes, func(a, b corev1.Node) int { return strings.Compare(a.Name, b.Name) })

	setupInfo := loadCISetupInfo(ciSetupInfoPath)
	for i := range nodes {
		t.endpoints[i].nodeName = nodes[i].Name
		dpuNode := dpuNodeForClusterNode(ctx, t.input.client, &nodes[i])
		hostIP := setupInfo.GetHostOOBIPForDPUNode(ctx, t.input.client, dpuNode)
		t.endpoints[i].worker = physicalRemoteHost(hostIP, bf4HBNNetutilsContainer)
		By(fmt.Sprintf("Paired DPU cluster node %s with BF4 host %s", nodes[i].Name, hostIP))
	}
	Expect(t.endpoints[0].worker.Addr).NotTo(Equal(t.endpoints[1].worker.Addr),
		"DPU cluster nodes resolved to the same BF4 host")

	By("Waiting for host SSH after provisioning and host reboots")
	for i := range t.endpoints {
		worker := t.endpoints[i].worker
		By(fmt.Sprintf("Waiting for host SSH on %s", worker.Addr))
		Eventually(func(g Gomega) {
			output, err := worker.SSH("true")
			g.Expect(err).NotTo(HaveOccurred(),
				"host management SSH unavailable on %s; check host boot, runner routing and firewall access: %s", worker.Addr, output)
		}).WithTimeout(remotehost.LongTimeout).WithPolling(time.Second).Should(Succeed())
	}
	for i := range t.endpoints {
		for pf := range hbnTenantNetworks {
			t.endpoints[i].vfs[pf] = prepareBF4HostVF(t.endpoints[i].worker, pf, bf4HBNVFIndex)
		}
	}

	hosts := make([]remotehost.Host, 0, len(t.endpoints))
	for i := range t.endpoints {
		DeferCleanup(t.endpoints[i].worker.Remove)
		hosts = append(hosts, t.endpoints[i].worker)
	}
	remotehost.SpinUpAll(hosts, fmt.Sprintf("%s:%s", netutilsImage, tag))
}

// prepareBF4HostVF finds the host PF by PCI ID, ensures vfIndex exists, and brings the VF up.
func prepareBF4HostVF(worker remotehost.Host, pfIndex, vfIndex int) string {
	// PCI function identifies the PF when host netdev names are unstable.
	output, err := worker.SSH(fmt.Sprintf(`for netdev in /sys/class/net/*; do
  [ "$(cat "$netdev/device/vendor" 2>/dev/null)" = "%s" ] || continue
  [ "$(cat "$netdev/device/device" 2>/dev/null)" = "%s" ] || continue
  [ -f "$netdev/device/sriov_totalvfs" ] || continue
  case "$(readlink -f "$netdev/device")" in
    *.%d) basename "$netdev" ;;
  esac
done`, bf4HostPFVendorID, bf4HostPFDeviceID, pfIndex))
	Expect(err).NotTo(HaveOccurred(), "discovering BF4 host PF%d on %s: %s", pfIndex, worker.Addr, output)
	candidates := strings.Fields(output)
	Expect(candidates).To(HaveLen(1), "expected one BF4 PF%d on %s, got %q", pfIndex, worker.Addr, output)
	pfName := candidates[0]
	devicePath := fmt.Sprintf("/sys/class/net/%s/device", pfName)
	output, err = worker.SSH(fmt.Sprintf("cat %s/sriov_totalvfs %s/sriov_numvfs", devicePath, devicePath))
	Expect(err).NotTo(HaveOccurred(), "reading SR-IOV state for %s on %s: %s", pfName, worker.Addr, output)

	fields := strings.Fields(output)
	Expect(fields).To(HaveLen(2), "unexpected SR-IOV state for %s on %s: %q", pfName, worker.Addr, output)
	total, err := strconv.Atoi(fields[0])
	Expect(err).NotTo(HaveOccurred())
	current, err := strconv.Atoi(fields[1])
	Expect(err).NotTo(HaveOccurred())
	Expect(total).To(BeNumerically(">", vfIndex), "%s has no VF %d", pfName, vfIndex)

	if current == 0 {
		setBF4HostVFCount(worker, pfName, vfIndex+1)
		DeferCleanup(setBF4HostVFCount, worker, pfName, current)
	} else {
		Expect(current).To(BeNumerically(">", vfIndex), "%s on %s does not expose VF %d", pfName, worker.Addr, vfIndex)
	}
	var netdev string

	Eventually(func(g Gomega) {
		out, commandErr := worker.SSH(fmt.Sprintf(
			"find %s/virtfn%d/net -mindepth 1 -maxdepth 1 -printf '%%f\\n'",
			devicePath, vfIndex))
		g.Expect(commandErr).NotTo(HaveOccurred(), "discovering VF netdev on %s: %s", worker.Addr, out)
		netdevs := strings.Fields(out)
		g.Expect(netdevs).To(HaveLen(1), "expected one VF netdev on %s, got %q", worker.Addr, out)
		netdev = netdevs[0]
	}, remotehost.DefaultTimeout).Should(Succeed())

	// Set the admin MAC so the DPU representor does not learn a random VF address.
	mac := worker.GetLinkMAC(netdev)
	script := fmt.Sprintf(`set -e
$SUDO ip link set dev %s up
$SUDO ip link set dev %s vf %d mac %s
$SUDO ip link set dev %s up`, pfName, pfName, vfIndex, mac, netdev)
	output, err = worker.SSHWithSudo(script)
	Expect(err).NotTo(HaveOccurred(), "bringing up %s and VF %d on %s: %s",
		pfName, vfIndex, worker.Addr, output)

	Eventually(func(g Gomega) {
		out, commandErr := worker.SSH(fmt.Sprintf("cat /sys/class/net/%s/carrier", netdev))
		g.Expect(commandErr).NotTo(HaveOccurred(), "reading carrier for %s on %s: %s",
			netdev, worker.Addr, out)
		g.Expect(strings.TrimSpace(out)).To(Equal("1"), "%s has no carrier on %s",
			netdev, worker.Addr)
	}, remotehost.DefaultTimeout).Should(Succeed())
	By(fmt.Sprintf("Prepared %s VF %d as %s on %s", pfName, vfIndex, netdev, worker.Addr))
	return netdev
}

// logDataPlane keeps diagnostics best effort so they preserve the original test failure.
func (t *bf4HBNTraffic) logDataPlane(ctx context.Context) {
	var sfcPods []*corev1.Pod
	pods := &corev1.PodList{}
	if err := dpuClusterClient[0].List(ctx, pods, client.InNamespace(t.input.namespace),
		client.MatchingLabels{"name": "sfc-controller-node"}); err != nil {
		GinkgoWriter.Printf("Could not list sfc-controller pods: %v\n", err)
	} else {
		for i := range pods.Items {
			sfcPods = append(sfcPods, &pods.Items[i])
		}
	}
	for _, endpoint := range t.endpoints {
		for pf, vf := range endpoint.vfs {
			output, err := endpoint.worker.SSH(fmt.Sprintf(
				"ip -s link show dev %s; ip neigh show dev %s; ip route show dev %s",
				vf, vf, vf))
			GinkgoWriter.Printf("HBN pf%d host state on %s, error=%v:\n%s\n", pf, endpoint.worker.Addr, err, output)
		}
		pod := netshoot.GetPodOnNode(sfcPods, endpoint.nodeName)
		if pod == nil {
			GinkgoWriter.Printf("No sfc-controller pod on %s\n", endpoint.nodeName)
			continue
		}
		for _, command := range [][]string{
			{"ovs-vsctl", "show"},
			{"ovs-ofctl", "-O", "OpenFlow15", "dump-flows", "br-sfc"},
			{"ovs-ofctl", "-O", "OpenFlow15", "dump-ports", "br-sfc"},
			{"ovs-ofctl", "-O", "OpenFlow15", "dump-flows", "br-hbn"},
			{"ovs-ofctl", "-O", "OpenFlow15", "dump-ports", "br-hbn"},
		} {
			output, err := netshoot.ExecInPodOnceWithTimeout(dpuClusterRestClient[0], dpuClusterRestConfig[0],
				pod.Namespace, pod.Name, command, 15*time.Second)
			GinkgoWriter.Printf("BF4 %s on %s, error=%v:\n%s\n", strings.Join(command, " "), endpoint.nodeName, err, output)
		}
	}
}

// setBF4HostVFCount writes sriov_numvfs for pfName.
func setBF4HostVFCount(worker remotehost.Host, pfName string, count int) {
	script := fmt.Sprintf("printf '%%d' %d | $SUDO tee /sys/class/net/%s/device/sriov_numvfs >/dev/null",
		count, pfName)
	output, err := worker.SSHWithSudo(script)
	Expect(err).NotTo(HaveOccurred(), "setting sriov_numvfs=%d for %s on %s: %s", count, pfName, worker.Addr, output)
}
