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
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/test/e2e/cleanup"
	"github.com/nvidia/doca-platform/test/utils/netutils"
	"github.com/nvidia/doca-platform/test/utils/remotehost"
	"github.com/nvidia/doca-platform/test/utils/vpc"
	"github.com/nvidia/doca-platform/test/utils/vpc/topology"
	"github.com/nvidia/doca-platform/test/utils/vpc/topology/bf3"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// weaveHW is the BlueField topology used by shared Weave helpers in this package, BF3 topology.
var weaveHW topology.Topology = bf3.Topology

const (
	// weaveDPUServiceLabelKey is propagated from spec.serviceDaemonSet.labels in our DPUService
	// manifests to every pod. We use it (rather than svc.dpu.nvidia.com/service, which the
	// controller hashes via generateServiceID) because the value is human-readable and stable.
	weaveDPUServiceLabelKey = "dpuservice"

	// DPUService label values and pod-name substrings for the Weave workloads on the DPU cluster.
	weaveFlowControllerName = "weave-flow-controller"
	weaveDHCPAgentName      = "weave-dhcp-agent"

	// Host DHCP NetworkAttachmentDefinition names for Weave PF interfaces.
	weaveDHCPNADP0 = "weave-dhcp-p0"
	weaveDHCPNADP1 = "weave-dhcp-p1"

	weavePFMTU = 9000

	// weaveIBWriteBWDuration is the per-run duration for the host-side ib_write_bw test (-D).
	weaveIBWriteBWDuration = 5 * time.Second

	// weaveIBWriteBWPort is the default TCP port ib_write_bw listens on (used to wait for
	// the server to be ready before launching the client).
	weaveIBWriteBWPort = 18515

	// weaveIBWriteBWClientJSONPath is where ib_write_bw client writes its JSON result inside the pod.
	weaveIBWriteBWClientJSONPath = "/tmp/ib_write_bw_client.json"

	// weaveRDMAFlushCmdFmt is best-effort cleanup shared by releaseDHCPLeaseInPod and the pod preStop hook.
	// Steps are independent (`;`, not `&&`): on a fresh pod dhcpcd -k has nothing to kill and exits non-zero,
	// so chaining with `&&` would skip the addr flush and lease wipe. Trailing `true` keeps exec exit 0.
	weaveRDMAFlushCmdFmt = "dhcpcd -k %[1]s 2>/dev/null; ip -4 addr flush dev %[1]s 2>/dev/null; rm -f /var/lib/dhcpcd/%[1]s.lease*; true"

	// weaveOperationTimeout is the ceiling for vpcctl and DPU pod exec Eventually loops. It must outlast a
	// tunnel rebuild, which takes up to 3m.
	weaveOperationTimeout = 4 * time.Minute

	// weaveDPUExecAttemptTimeout bounds a single exec over the tunneled DPU REST client. It must stay well
	// below weaveOperationTimeout to leave room for retries.
	weaveDPUExecAttemptTimeout = 15 * time.Second

	weaveEventuallyPollInterval = 1 * time.Second

	// weaveE2EAttachmentIDPrefix is the leading segment of attachment IDs minted by these helpers.
	weaveE2EAttachmentIDPrefix = "e2e"

	// weaveMetricBurstCount is the ICMP echo count per ping-based metric-delta burst.
	weaveMetricBurstCount = 30

	// weaveMetricsSyncWait lets HW counters reach OVS before a scrape, DPUFlavor max-revalidator (5s) + 1s delta.
	weaveMetricsSyncWait = 6 * time.Second

	// weaveDHCPTxSlack is the acceptable gap, in packets, between host_tx and (tx_sent+tx_dropped). The only
	// legitimate host_tx traffic that carries no weave cookie (so lands in neither tx_sent nor tx_dropped) is the
	// DHCP exchange. Allow a small margin to cover it plus a resend if a packet is lost. Anything above this
	// means TX traffic is leaking through the DHCP port instead of being encapsulated or dropped.
	weaveDHCPTxSlack = 5

	// Names of the OVS flow metrics we use in the tests.
	weaveMetricHostTx        = "weave_host_tx"
	weaveMetricHostRx        = "weave_host_rx"
	weaveMetricTxSent        = "weave_tx_sent"
	weaveMetricTxDropped     = "weave_tx_dropped"
	weaveMetricRxDecap       = "weave_rx_decap"
	weaveMetricRxDropped     = "weave_rx_dropped"
	weaveMetricRxVNIMismatch = "weave_rx_vni_mismatch"

	// weaveEnableOVSMetricsEnv enables labeled OVS flow-metric registration in weave-flow-controller.
	weaveEnableOVSMetricsEnv      = "ENABLE_OVS_METRICS"
	weaveEnableOVSMetricsEnvValue = "true"
)

// weavePodsToVerify is used by Weave tests to wait for Weave workloads on the DPU cluster (pod names contain these substrings).
var weavePodsToVerify = []string{
	weaveDHCPAgentName,
	weaveFlowControllerName,
}

var (
	// weaveContextScope manages cleanup for test-specific Weave resources within each test Context.
	weaveContextScope *cleanup.Scope

	// weavePrerequisiteScope manages cleanup for shared Weave prerequisites (e.g. the host DHCP CNI
	// daemon) that must outlive individual Contexts. It is cleaned up only in the top-level AfterAll.
	weavePrerequisiteScope *cleanup.Scope
)

var weaveBF3Input = &weaveBF3TestInput{}

// vpcctlVNetResponse is used to parse create-vnet / get-vnet JSON responses.
type vpcctlVNetResponse struct {
	VirtualNetwork struct {
		Spec struct {
			ID string `json:"id"`
		} `json:"spec"`
		Status struct {
			State struct {
				Phase string `json:"phase"`
			} `json:"state"`
		} `json:"status"`
	} `json:"virtualNetwork"`
}

// vpcctlAttachmentResponse is used to parse create-attachment / get-attachment JSON responses.
type vpcctlAttachmentResponse struct {
	VirtualNetworkAttachment struct {
		Spec struct {
			ID string `json:"id"`
		} `json:"spec"`
		Status struct {
			State struct {
				Phase string `json:"phase"`
			} `json:"state"`
			HostIPv4 string `json:"hostIpv4"`
		} `json:"status"`
	} `json:"virtualNetworkAttachment"`
}

// vpcctlListAttachmentResponse is used to parse list-attachment JSON responses.
type vpcctlListAttachmentResponse struct {
	VirtualNetworkAttachments []struct {
		Spec struct {
			ID    string `json:"id"`
			NicID string `json:"nicId"`
		} `json:"spec"`
	} `json:"virtualNetworkAttachments"`
}

// vpcctlAttachment identifies one attachment and the NIC it occupies.
type vpcctlAttachment struct {
	ID    string
	NicID string
}

// String renders id (nic mac) for failure messages.
func (a vpcctlAttachment) String() string {
	return fmt.Sprintf("%s (nic %s)", a.ID, a.NicID)
}

// weaveBF3TestInput holds objects loaded from config for Weave BF3 e2e.
type weaveBF3TestInput struct {
	dhcpDaemonSet *appsv1.DaemonSet
}

func (t *weaveBF3TestInput) applyWeaveBF3Config(conf config) {
	t.dhcpDaemonSet = requiredObjectFromFile[appsv1.DaemonSet](Domain.WeaveBF3, "dhcpDaemonSet", conf.DHCPDaemonSetPath)
}

// WeaveBF3BeforeSuite loads Weave BF3 test artifacts from config.
func WeaveBF3BeforeSuite(c config) {
	By("Setting Weave BF3 configs for the test")
	weaveBF3Input.applyWeaveBF3Config(c)
}

// getProvisionDPUClustersInputForWeave returns provision input for Weave tests.
func getProvisionDPUClustersInputForWeave(ctx context.Context, provisionInput ProvisionDPUClustersInput, cl client.Client) ProvisionDPUClustersInput {
	if dpuClusterName != "" && dpuClusterNamespace != "" {
		name, ns := dpuClusterName, dpuClusterNamespace
		dc := &provisioningv1.DPUCluster{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
		if err := cl.Get(ctx, client.ObjectKeyFromObject(dc), dc); err == nil {
			provisionInput.dpuClusters = []*provisioningv1.DPUCluster{dc}
			return provisionInput
		}
	}
	if len(provisionInput.dpuClusters) > 0 {
		key := client.ObjectKeyFromObject(provisionInput.dpuClusters[0])
		if err := cl.Get(ctx, key, provisionInput.dpuClusters[0]); err == nil {
			return provisionInput
		}
	}
	// No readiness filter needed here — getDPUClusterClients waits for the
	// DPUCluster to be ready and have a kubeconfig before creating the client.
	list := &provisioningv1.DPUClusterList{}
	Expect(cl.List(ctx, list)).To(Succeed())
	if len(list.Items) > 0 {
		provisionInput.dpuClusters = []*provisioningv1.DPUCluster{&list.Items[0]}
	}
	return provisionInput
}

// execInDPUPod runs one command in a DPU cluster pod. Reads the tunneled client per call, a rebuild
// replaces it.
func execInDPUPod(pod *corev1.Pod, command []string) (string, error) {
	return netutils.ExecInPodOnceWithTimeout(dpuClusterRestClient[0], dpuClusterRestConfig[0],
		pod.Namespace, pod.Name, command, weaveDPUExecAttemptTimeout)
}

// verifyOVSResponsive runs `ovs-vsctl show` on the given flow-controller pod and asserts
// it returns non-empty output. Acts as an early sanity check that OVS is up.
func verifyOVSResponsive(pod *corev1.Pod) {
	By(fmt.Sprintf("Verifying OVS is responsive on pod %s (node %s)", pod.Name, pod.Spec.NodeName))
	Eventually(func(g Gomega) {
		out, err := execInDPUPod(pod, []string{"ovs-vsctl", "show"})
		g.Expect(err).ToNot(HaveOccurred(), "ovs-vsctl show failed on pod %s: %s", pod.Name, out)
		g.Expect(strings.TrimSpace(out)).ToNot(BeEmpty(), "ovs-vsctl show returned empty output on pod %s", pod.Name)
	}).WithTimeout(weaveOperationTimeout).WithPolling(weaveEventuallyPollInterval).Should(Succeed())
}

// getPFMACFromFlowControllerByPort reads the PF MAC from smart_nic sysfs (e.g. p0, A1p0).
func getPFMACFromFlowControllerByPort(pod *corev1.Pod, port string) string {
	cmd := []string{"sh", "-c", fmt.Sprintf(`grep -i '^MAC' /sys/class/net/%s/smart_nic/pf/config | head -1 | sed 's/^[^:]*:[[:space:]]*//'`, port)}
	var mac string
	Eventually(func(g Gomega) {
		output, err := execInDPUPod(pod, cmd)
		g.Expect(err).ToNot(HaveOccurred(), "failed to read PF MAC (%s) from pod %s: %s", port, pod.Name, output)
		mac = strings.TrimSpace(output)
		g.Expect(mac).ToNot(BeEmpty(), "empty PF MAC (%s) from pod %s", port, pod.Name)
	}).WithTimeout(weaveOperationTimeout).WithPolling(weaveEventuallyPollInterval).Should(Succeed(),
		"could not read PF MAC (%s) from flow-controller pod %s", port, pod.Name)
	By(fmt.Sprintf("Got PF MAC %s for port %s from pod %s (node %s)", mac, port, pod.Name, pod.Spec.NodeName))
	return mac
}

func assertVPCtlVNetPhaseReady(g Gomega, pod *corev1.Pod, vnetID string) {
	out, err := execInDPUPod(pod, []string{"/vpcctl", "get-vnet", "--id", vnetID})
	g.Expect(err).ToNot(HaveOccurred(), "vpcctl get-vnet %q on pod %s: %s", vnetID, pod.Name, out)
	var resp vpcctlVNetResponse
	g.Expect(json.Unmarshal([]byte(out), &resp)).To(Succeed(), "failed to parse get-vnet %q on pod %s: %s", vnetID, pod.Name, out)
	g.Expect(resp.VirtualNetwork.Status.State.Phase).To(Equal("PHASE_READY"),
		"virtual network %q on pod %s not PHASE_READY: %s", vnetID, pod.Name, out)
}

func assertVPCtlAttachmentPhaseReady(g Gomega, pod *corev1.Pod, attachmentID string) {
	out, err := execInDPUPod(pod, []string{"/vpcctl", "get-attachment", "--id", attachmentID})
	g.Expect(err).ToNot(HaveOccurred(), "vpcctl get-attachment %q on pod %s: %s", attachmentID, pod.Name, out)
	var resp vpcctlAttachmentResponse
	g.Expect(json.Unmarshal([]byte(out), &resp)).To(Succeed(), "failed to parse get-attachment %q on pod %s: %s", attachmentID, pod.Name, out)
	g.Expect(resp.VirtualNetworkAttachment.Status.State.Phase).To(Equal("PHASE_READY"),
		"attachment %q on pod %s not PHASE_READY: %s", attachmentID, pod.Name, out)
}

// createVNetOnPod creates a virtual network on a flow-controller pod via vpcctl and asserts it reaches PHASE_READY.
// The same vnetID and vni must be used on both flow-controller pods so that cross-node VXLAN traffic uses matching VNIs.
func createVNetOnPod(pod *corev1.Pod, vnetID string, vni uint32, subnet string, family remotehost.IPFamily) {
	By(fmt.Sprintf("Creating virtual network %q (vni=%d, subnet=%s, family=%s) on pod %s", vnetID, vni, subnet, family, pod.Name))
	subnetFlag := "--subnet-v4"
	if family == remotehost.IPFamilyV6 {
		subnetFlag = "--subnet-v6"
	}
	cmd := []string{
		"/vpcctl", "create-vnet",
		"--id", vnetID,
		"--vni", fmt.Sprintf("%d", vni),
		subnetFlag, subnet,
	}
	Eventually(func(g Gomega) {
		output, err := execInDPUPod(pod, cmd)
		if err != nil && strings.Contains(output, "AlreadyExists") {
			assertVPCtlVNetPhaseReady(g, pod, vnetID)
			return
		}
		g.Expect(err).ToNot(HaveOccurred(), "vpcctl create-vnet failed on pod %s: %s", pod.Name, output)
		var resp vpcctlVNetResponse
		g.Expect(json.Unmarshal([]byte(output), &resp)).To(Succeed(), "failed to parse create-vnet response from pod %s: %s", pod.Name, output)
		g.Expect(resp.VirtualNetwork.Status.State.Phase).To(Equal("PHASE_READY"),
			"virtual network %q on pod %s not PHASE_READY: %s", vnetID, pod.Name, output)
	}).WithTimeout(weaveOperationTimeout).WithPolling(weaveEventuallyPollInterval).Should(Succeed(),
		"failed to create virtual network %q on pod %s", vnetID, pod.Name)
}

// listAttachments runs vpcctl list-attachment with the given filter flags (e.g. --nic-id, --vnet-id)
// and returns the attachments from the JSON response. Used to discover stale attachments that
// block create/delete operations without relying on parsing gRPC error strings.
func listAttachments(g Gomega, pod *corev1.Pod, filterFlags ...string) []vpcctlAttachment {
	args := append([]string{"/vpcctl", "list-attachment"}, filterFlags...)
	out, err := execInDPUPod(pod, args)
	g.Expect(err).ToNot(HaveOccurred(), "vpcctl list-attachment %v failed on pod %s: %s", filterFlags, pod.Name, out)
	var resp vpcctlListAttachmentResponse
	g.Expect(json.Unmarshal([]byte(out), &resp)).To(Succeed(),
		"failed to parse list-attachment response on pod %s: %s", pod.Name, out)
	attachments := make([]vpcctlAttachment, 0, len(resp.VirtualNetworkAttachments))
	for _, a := range resp.VirtualNetworkAttachments {
		attachments = append(attachments, vpcctlAttachment{ID: a.Spec.ID, NicID: a.Spec.NicID})
	}
	return attachments
}

// isE2EAttachmentFor reports whether id was minted by these helpers for the given ID suffix.
func isE2EAttachmentFor(id, suffix string) bool {
	return strings.HasPrefix(id, weaveE2EAttachmentIDPrefix) && strings.HasSuffix(id, "-"+suffix)
}

// deleteStaleAttachment deletes attachmentID, tolerating NotFound from a concurrent delete.
func deleteStaleAttachment(g Gomega, pod *corev1.Pod, attachmentID string) {
	out, err := execInDPUPod(pod, []string{"/vpcctl", "delete-attachment", "--id", attachmentID})
	if err != nil && !strings.Contains(out, "NotFound") {
		g.Expect(err).ToNot(HaveOccurred(), "failed to delete stale attachment %s on pod %s: %s", attachmentID, pod.Name, out)
	}
}

// createPFAttachmentAndWaitForHostIP creates a PF attachment on a flow-controller pod, waits until it is PHASE_READY,
// and returns the attachment ID together with the assigned host overlay IP (hostIpv4).
// If the NIC already has a stale attachment from a previous test run or context, it is deleted and the create is retried.
func createPFAttachmentAndWaitForHostIP(pod *corev1.Pod, vnetID, pfMAC string) (attID, hostIP string) {
	// Deterministic ID so the create is idempotent: if the tunnel drops after the server
	// processes the request, a retry returns AlreadyExists rather than FailedPrecondition
	// (the server enforces one attachment per NIC).
	macHex := strings.ReplaceAll(strings.ToLower(pfMAC), ":", "")
	if len(macHex) > 4 {
		macHex = macHex[len(macHex)-4:]
	}
	attID = fmt.Sprintf("%s-%s-%s", weaveE2EAttachmentIDPrefix, vnetID, macHex)

	By(fmt.Sprintf("Creating PF attachment for MAC %s on pod %s", pfMAC, pod.Name))
	cmd := []string{
		"/vpcctl", "create-attachment",
		"--id", attID,
		"--vnet-id", vnetID,
		"--nic-id", pfMAC,
		"--type", "pf",
		"--pf", pfMAC,
	}
	Eventually(func(g Gomega) {
		output, err := execInDPUPod(pod, cmd)
		if err != nil && strings.Contains(output, "AlreadyExists") {
			assertVPCtlAttachmentPhaseReady(g, pod, attID)
			return
		}
		if err != nil && strings.Contains(output, "already attached") {
			// The server filters this list by NIC, so every entry is a blocker and can be deleted.
			// The create below then fails this attempt and Eventually retries it.
			for _, att := range listAttachments(g, pod, "--nic-id", pfMAC) {
				By(fmt.Sprintf("NIC %s has stale attachment %s - deleting before retry", pfMAC, att.ID))
				deleteStaleAttachment(g, pod, att.ID)
			}
		}
		g.Expect(err).ToNot(HaveOccurred(), "vpcctl create-attachment failed on pod %s: %s", pod.Name, output)
		var createResp vpcctlAttachmentResponse
		g.Expect(json.Unmarshal([]byte(output), &createResp)).To(Succeed(), "failed to parse create-attachment response from pod %s: %s", pod.Name, output)
	}).WithTimeout(weaveOperationTimeout).WithPolling(weaveEventuallyPollInterval).Should(Succeed(),
		"failed to create PF attachment for MAC %s on pod %s", pfMAC, pod.Name)

	By(fmt.Sprintf("Waiting for attachment %s on pod %s to reach PHASE_READY", attID, pod.Name))
	Eventually(func(g Gomega) {
		out, err := execInDPUPod(pod, []string{"/vpcctl", "get-attachment", "--id", attID})
		g.Expect(err).ToNot(HaveOccurred())
		var resp vpcctlAttachmentResponse
		g.Expect(json.Unmarshal([]byte(out), &resp)).To(Succeed())
		g.Expect(resp.VirtualNetworkAttachment.Status.State.Phase).To(Equal("PHASE_READY"))
		hostIP = resp.VirtualNetworkAttachment.Status.HostIPv4
		g.Expect(hostIP).ToNot(BeEmpty())
	}).WithTimeout(weaveOperationTimeout).WithPolling(weaveEventuallyPollInterval).Should(Succeed(),
		"attachment %s on pod %s did not reach PHASE_READY", attID, pod.Name)

	By(fmt.Sprintf("Attachment %s ready on pod %s — host overlay IP: %s", attID, pod.Name, hostIP))
	return attID, hostIP
}

// createPFAttachmentByRepresentorAndWaitForHostIP creates a PF attachment via --rep, IPv6 returns no host IP as it comes from SLAAC.
func createPFAttachmentByRepresentorAndWaitForHostIP(pod *corev1.Pod, vnetID, representor string, family remotehost.IPFamily) (attID, hostIP string) {
	attID = fmt.Sprintf("%s-%s-%s", weaveE2EAttachmentIDPrefix, vnetID, representor)

	By(fmt.Sprintf("Creating PF attachment for representor %s on pod %s", representor, pod.Name))
	cmd := []string{
		"/vpcctl", "create-attachment",
		"--id", attID,
		"--rep", representor,
		"--vnet-id", vnetID,
		"--type", "pf",
	}
	Eventually(func(g Gomega) {
		output, err := execInDPUPod(pod, cmd)
		if err != nil && strings.Contains(output, "AlreadyExists") {
			assertVPCtlAttachmentPhaseReady(g, pod, attID)
			return
		}
		if err != nil && strings.Contains(output, "already attached") {
			// vpcctl cannot filter by representor and the NIC MAC behind it is only known to the server,
			// so this list covers every NIC on the pod, including the other rail's live attachment.
			// Match on our own ID scheme to avoid deleting attachments that belong to another NIC.
			stale := listAttachments(g, pod)
			deleted := 0
			for _, att := range stale {
				if att.ID == attID || !isE2EAttachmentFor(att.ID, representor) {
					continue
				}
				By(fmt.Sprintf("Representor %s has stale attachment %s - deleting before retry", representor, att.ID))
				deleteStaleAttachment(g, pod, att.ID)
				deleted++
			}
			// Attachments exist but none are ours to clear, so no retry will get past the NIC.
			if deleted == 0 && len(stale) > 0 {
				StopTrying(fmt.Sprintf("representor %s already attached on pod %s but no %s attachment for it was found (listed: %v)",
					representor, pod.Name, weaveE2EAttachmentIDPrefix, stale)).Now()
			}
		}
		g.Expect(err).ToNot(HaveOccurred(), "vpcctl create-attachment failed on pod %s: %s", pod.Name, output)
		var createResp vpcctlAttachmentResponse
		g.Expect(json.Unmarshal([]byte(output), &createResp)).To(Succeed(), "failed to parse create-attachment response from pod %s: %s", pod.Name, output)
	}).WithTimeout(weaveOperationTimeout).WithPolling(weaveEventuallyPollInterval).Should(Succeed(),
		"failed to create PF attachment for representor %s on pod %s", representor, pod.Name)

	By(fmt.Sprintf("Waiting for attachment %s on pod %s to reach PHASE_READY", attID, pod.Name))
	Eventually(func(g Gomega) {
		out, err := execInDPUPod(pod, []string{"/vpcctl", "get-attachment", "--id", attID})
		g.Expect(err).ToNot(HaveOccurred())
		var resp vpcctlAttachmentResponse
		g.Expect(json.Unmarshal([]byte(out), &resp)).To(Succeed())
		g.Expect(resp.VirtualNetworkAttachment.Status.State.Phase).To(Equal("PHASE_READY"))
		if family == remotehost.IPFamilyV6 {
			return
		}
		hostIP = resp.VirtualNetworkAttachment.Status.HostIPv4
		g.Expect(hostIP).ToNot(BeEmpty())
	}).WithTimeout(weaveOperationTimeout).WithPolling(weaveEventuallyPollInterval).Should(Succeed(),
		"attachment %s on pod %s did not reach PHASE_READY", attID, pod.Name)

	if family == remotehost.IPFamilyV6 {
		By(fmt.Sprintf("Attachment %s ready on pod %s, overlay IP from SLAAC", attID, pod.Name))
		return attID, ""
	}
	By(fmt.Sprintf("Attachment %s ready on pod %s — host overlay IP: %s", attID, pod.Name, hostIP))
	return attID, hostIP
}

// weaveMetricFamily is the Prometheus metric family emitted by `ovs-appctl metrics/show` carrying per-flow packet
// counters. Each sample is labeled with the bridge, weave_* counter name, and additional labels such as device_name.
const weaveMetricFamily = "ovs_vswitchd_flow_packets_total"

// weaveMetric is one counter sample from a weave metrics scrape, including its full label set.
type weaveMetric struct {
	packetCount uint64
	labels      map[string]string
}

// weaveMetrics holds weave packet counters from one scrape of a flow-controller pod,
// keyed by bridge then counter name (e.g. metrics["br-isol-1001-..."]["weave_host_tx"]).
type weaveMetrics map[string]map[string]weaveMetric

// scrapeWeaveMetrics performs a single weave-metrics scrape of a flow-controller pod, keyed [bridge][name].
func scrapeWeaveMetrics(g Gomega, pod *corev1.Pod) weaveMetrics {
	cmd := []string{"sh", "-c", `exec ovs-appctl -t /var/run/openvswitch/ovs-vswitchd.$(cat /var/run/openvswitch/ovs-vswitchd.pid).ctl metrics/show`}

	out, err := execInDPUPod(pod, cmd)
	g.Expect(err).ToNot(HaveOccurred(), "ovs-appctl metrics/show failed on pod %s: %s", pod.Name, out)

	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, perr := parser.TextToMetricFamilies(strings.NewReader(out))
	if perr != nil && len(families) == 0 {
		g.Expect(perr).ToNot(HaveOccurred(), "fatal parse error in metrics/show output on pod %s: %s", pod.Name, out)
	}

	metrics := weaveMetrics{}
	for _, m := range families[weaveMetricFamily].GetMetric() {
		labels := map[string]string{}
		for _, l := range m.GetLabel() {
			labels[l.GetName()] = l.GetValue()
		}
		bridge, name := labels["bridge"], labels["name"]
		if bridge == "" || !strings.HasPrefix(name, "weave_") {
			continue
		}
		if metrics[bridge] == nil {
			metrics[bridge] = map[string]weaveMetric{}
		}
		// The family is counter-typed, so the value lives in Counter.
		metrics[bridge][name] = weaveMetric{
			packetCount: uint64(m.GetCounter().GetValue()),
			labels:      labels,
		}
	}
	g.Expect(metrics).ToNot(BeEmpty(), "no weave_* metrics found on pod %s: %s", pod.Name, out)
	return metrics
}

// readWeaveMetrics scrapes weave packet counters with retry, for standalone use outside an
// Eventually. Inside an outer Eventually, call scrapeWeaveMetrics instead.
func readWeaveMetrics(pod *corev1.Pod) weaveMetrics {
	var metrics weaveMetrics
	Eventually(func(g Gomega) {
		metrics = scrapeWeaveMetrics(g, pod)
	}).WithTimeout(weaveOperationTimeout).WithPolling(weaveEventuallyPollInterval).Should(Succeed(),
		"failed to read weave metrics from pod %s", pod.Name)
	return metrics
}

// readSettledWeaveMetrics waits for HW counters to sync into OVS, then scrapes each pod.
func readSettledWeaveMetrics(pods ...*corev1.Pod) []weaveMetrics {
	By(fmt.Sprintf("Waiting %s for HW counters to sync", weaveMetricsSyncWait))
	time.Sleep(weaveMetricsSyncWait)
	metrics := make([]weaveMetrics, len(pods))
	for i, pod := range pods {
		metrics[i] = readWeaveMetrics(pod)
	}
	return metrics
}

// metricDelta returns after-before for a counter on a bridge, asserting it did not go backwards
func metricDelta(g Gomega, before, after weaveMetrics, bridge, name string) uint64 {
	b, bOK := before[bridge][name]
	a, aOK := after[bridge][name]
	g.Expect(bOK).To(BeTrue(), "weave metric %s missing on bridge %s in before scrape", name, bridge)
	g.Expect(aOK).To(BeTrue(), "weave metric %s missing on bridge %s in after scrape", name, bridge)
	g.Expect(a.packetCount).To(BeNumerically(">=", b.packetCount),
		"weave metric %s on bridge %s went backwards (%d -> %d): OVS restart?", name, bridge, b.packetCount, a.packetCount)
	return a.packetCount - b.packetCount
}

// assertMetricDeviceNameLabel verifies that metrics registered on a bridge carry the device_name
// label of the DPU uplink (p0/p1) the bridge is attached to.
func assertMetricDeviceNameLabel(g Gomega, metrics weaveMetrics, expectedBridge string, counterNames []string, expectedDeviceName string) {
	for _, name := range counterNames {
		metric, ok := metrics[expectedBridge][name]
		g.Expect(ok).To(BeTrue(), "weave metric %s missing on bridge %s", name, expectedBridge)
		deviceName, ok := metric.labels["device_name"]
		g.Expect(ok).To(BeTrue(), "weave metric %s on bridge %s: label device_name missing, got %v",
			name, expectedBridge, metric.labels)
		g.Expect(deviceName).To(Equal(expectedDeviceName),
			"weave metric %s on bridge %s: label device_name mismatch", name, expectedBridge)
	}
}

// flowControllerPatch is a helm values update for weave-flow-controller.
type flowControllerPatch struct {
	// Env upserts container env (other entries are kept).
	Env map[string]string
	// SingleUnderlay keeps only the first underlayConfigMapData interface.
	SingleUnderlay bool
	// PrefixBits overwrites overlay, software-plane, and rail bit lengths, nil leaves them.
	PrefixBits *vpc.UnderlayPrefixBits
}

// patchFlowController patches weave-flow-controller helm values on the DPUService.
func patchFlowController(ctx context.Context, cl client.Client, patch flowControllerPatch) {
	By(fmt.Sprintf("Patching weave-flow-controller DPUService (singleUnderlay=%t, env=%v)", patch.SingleUnderlay, patch.Env))
	svc := &dpuservicev1.DPUService{}
	Expect(cl.Get(ctx, client.ObjectKey{
		Namespace: dpfOperatorSystemNamespace,
		Name:      weaveFlowControllerName,
	}, svc)).To(Succeed())
	original := svc.DeepCopy()

	Expect(svc.Spec.HelmChart.Values).ToNot(BeNil(), "weave-flow-controller DPUService has no helm values")
	values := map[string]any{}
	Expect(json.Unmarshal(svc.Spec.HelmChart.Values.Raw, &values)).To(Succeed())

	wfc, ok := values["weaveFlowController"].(map[string]any)
	Expect(ok).To(BeTrue(), "missing weaveFlowController in helm values")
	applyFlowControllerHelmPatch(wfc, patch)

	raw, err := json.Marshal(values)
	Expect(err).NotTo(HaveOccurred())
	svc.Spec.HelmChart.Values.Raw = raw
	Expect(cl.Patch(ctx, svc, client.MergeFrom(original))).To(Succeed())
}

// patchFlowControllerConfiguration patches weave-flow-controller helm values on a DPUServiceConfiguration.
func patchFlowControllerConfiguration(ctx context.Context, cl client.Client, name string, patch flowControllerPatch) {
	By(fmt.Sprintf("Patching DPUServiceConfiguration %s helm values (env=%v)", name, patch.Env))
	cfg := &dpuservicev1.DPUServiceConfiguration{}
	Expect(cl.Get(ctx, client.ObjectKey{
		Namespace: dpfOperatorSystemNamespace,
		Name:      name,
	}, cfg)).To(Succeed())
	original := cfg.DeepCopy()

	helm := cfg.Spec.ServiceConfiguration.HelmChart.Values
	Expect(helm).ToNot(BeNil(), "DPUServiceConfiguration %s has no helm values", name)
	values := map[string]any{}
	Expect(json.Unmarshal(helm.Raw, &values)).To(Succeed())

	wfc, ok := values["weaveFlowController"].(map[string]any)
	Expect(ok).To(BeTrue(), "missing weaveFlowController in helm values")
	applyFlowControllerHelmPatch(wfc, patch)

	raw, err := json.Marshal(values)
	Expect(err).NotTo(HaveOccurred())
	cfg.Spec.ServiceConfiguration.HelmChart.Values.Raw = raw
	Expect(cl.Patch(ctx, cfg, client.MergeFrom(original))).To(Succeed())
}

// applyFlowControllerHelmPatch applies patch to weaveFlowController helm values.
func applyFlowControllerHelmPatch(wfc map[string]any, patch flowControllerPatch) {
	if patch.SingleUnderlay || patch.PrefixBits != nil {
		underlay, ok := wfc["underlayConfigMapData"].(map[string]any)
		Expect(ok).To(BeTrue(), "missing underlayConfigMapData in helm values")
		if patch.SingleUnderlay {
			ifaces, ok := underlay["interfaces"].([]any)
			Expect(ok).To(BeTrue(), "missing underlayConfigMapData.interfaces in helm values")
			Expect(ifaces).ToNot(BeEmpty(), "underlayConfigMapData.interfaces is empty")
			underlay["interfaces"] = ifaces[:1]
		}
		if patch.PrefixBits != nil {
			underlay["overlayNetworkPrefixLength"] = patch.PrefixBits.Overlay
			underlay["softwarePlaneIDBitLength"] = patch.PrefixBits.SoftwarePlane
			underlay["railIDBitLength"] = patch.PrefixBits.Rail
		}
	}

	if len(patch.Env) == 0 {
		return
	}
	containers, _ := wfc["containers"].(map[string]any)
	if containers == nil {
		containers = map[string]any{}
		wfc["containers"] = containers
	}
	container, _ := containers["weaveFlowController"].(map[string]any)
	if container == nil {
		container = map[string]any{}
		containers["weaveFlowController"] = container
	}
	for name, value := range patch.Env {
		upsertHelmEnv(container, name, value)
	}
}

// upsertHelmEnv sets name=value on a helm container values map, preserving any other env entries.
func upsertHelmEnv(container map[string]any, name, value string) {
	envEntry := map[string]any{"name": name, "value": value}
	rawEnv, _ := container["env"].([]any)
	for i, entry := range rawEnv {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if n, _ := m["name"].(string); n == name {
			rawEnv[i] = envEntry
			container["env"] = rawEnv
			return
		}
	}
	container["env"] = append(rawEnv, envEntry)
}

// waitForFlowControllerPodsRolled waits until both flow-controller pods have new UIDs and are Ready.
func waitForFlowControllerPodsRolled(ctx context.Context, dpuNode1, dpuNode2 string, previousUIDs map[string]types.UID, serviceLabel string, expectedEnv map[string]string) (pod1, pod2 *corev1.Pod) {
	By("Waiting for weave-flow-controller pods to roll")
	Eventually(func(g Gomega) {
		podList := &corev1.PodList{}
		g.Expect(dpuClusterClient[0].List(ctx, podList, client.InNamespace(dpfOperatorSystemNamespace),
			client.MatchingLabels{weaveDPUServiceLabelKey: serviceLabel})).To(Succeed())
		var pods []*corev1.Pod
		for i := range podList.Items {
			if p := &podList.Items[i]; netutils.IsPodRunningAndReady(p) {
				pods = append(pods, p)
			}
		}
		g.Expect(pods).To(HaveLen(2), "expected 2 ready %s pods after the helm patch", serviceLabel)

		p1 := netutils.GetPodOnNode(pods, dpuNode1)
		p2 := netutils.GetPodOnNode(pods, dpuNode2)
		g.Expect(p1).ToNot(BeNil(), "no flow-controller pod on DPU node %s after helm patch", dpuNode1)
		g.Expect(p2).ToNot(BeNil(), "no flow-controller pod on DPU node %s after helm patch", dpuNode2)
		g.Expect(p1.UID).NotTo(Equal(previousUIDs[dpuNode1]),
			"flow-controller pod on %s did not roll (UID still %s)", dpuNode1, p1.UID)
		g.Expect(p2.UID).NotTo(Equal(previousUIDs[dpuNode2]),
			"flow-controller pod on %s did not roll (UID still %s)", dpuNode2, p2.UID)

		for _, pod := range []*corev1.Pod{p1, p2} {
			for name, value := range expectedEnv {
				g.Expect(podHasEnv(pod, name, value)).To(BeTrue(), "pod %s missing %s=%s", pod.Name, name, value)
			}
		}

		pod1, pod2 = p1, p2
	}).WithTimeout(10 * time.Minute).WithPolling(weaveEventuallyPollInterval).Should(Succeed())

	verifyOVSResponsive(pod1)
	verifyOVSResponsive(pod2)
	return pod1, pod2
}

// podHasEnv is true if any container has name=value.
func podHasEnv(pod *corev1.Pod, name, value string) bool {
	for _, c := range pod.Spec.Containers {
		for _, e := range c.Env {
			if e.Name == name && e.Value == value {
				return true
			}
		}
	}
	return false
}

// createWeaveVNetWithCleanup creates a VirtualNetwork on pod and appends its deletion to cleanup.
func createWeaveVNetWithCleanup(cleanup *[]func(), pod *corev1.Pod, vnetID string, vni uint32, subnet string) {
	createVNetOnPod(pod, vnetID, vni, subnet, remotehost.IPFamilyV4)
	*cleanup = append(*cleanup, func() { deleteVNetOnPod(pod, vnetID) })
}

// createWeaveAttachmentWithCleanup creates a PF attachment on pod, appends its deletion to cleanup, and
// returns the assigned overlay host IP.
func createWeaveAttachmentWithCleanup(cleanup *[]func(), pod *corev1.Pod, vnetID, pfMAC string) string {
	attID, overlayIP := createPFAttachmentAndWaitForHostIP(pod, vnetID, pfMAC)
	*cleanup = append(*cleanup, func() { deleteAttachmentOnPod(pod, attID) })
	return overlayIP
}

// weaveNetutilsEndpoint describes one netutils pod and which DHCP NAD/host PF it attaches to.
type weaveNetutilsEndpoint struct {
	name     string
	nodeName string
	nadName  string
	hostPF   string
}

// createWeaveNetutilsPods creates the DHCP NADs needed by endpoints, creates the pods, and waits until Ready.
func createWeaveNetutilsPods(ctx context.Context, cl client.Client, namespace string, endpoints []weaveNetutilsEndpoint) {
	By("Creating DHCP NADs and netutils pods")
	createdNADs := map[string]bool{}
	configs := make([]*netutils.TestPodConfig, 0, len(endpoints))
	for _, ep := range endpoints {
		if !createdNADs[ep.nadName] {
			vpc.CreateDHCPNetworkAttachmentDefinition(ctx, cl, namespace, ep.nadName, ep.hostPF, weavePFMTU, weaveContextScope.CleanupLabels)
			createdNADs[ep.nadName] = true
		}
		configs = append(configs, &netutils.TestPodConfig{
			Namespace: namespace,
			Name:      ep.name,
			NodeName:  ep.nodeName,
			NADName:   ep.nadName,
			Labels:    weaveContextScope.CleanupLabels,
		})
	}
	netutils.CreateAndWaitForPods(ctx, cl, configs, netutilsPodOptions(weaveContextScope.CleanupLabels), vpc.LongTimeout)
}

// metricDeltaExpect describes how a set of weave counters should move between two scrapes.
type metricDeltaExpect struct {
	// mustRiseBy maps a counter name to the minimum delta it must have gained.
	mustRiseBy map[string]uint64
	// mustStayFlat lists counters whose delta must be exactly zero.
	mustStayFlat []string
}

// assertMetricDeltas checks, on the given bridge, that every counter in expect.mustRiseBy advanced
// by at least its minimum and every counter in expect.mustStayFlat did not move.
func assertMetricDeltas(g Gomega, before, after weaveMetrics, bridge string, expect metricDeltaExpect) {
	for name, minDelta := range expect.mustRiseBy {
		delta := metricDelta(g, before, after, bridge, name)
		g.Expect(delta).To(BeNumerically(">=", minDelta), "weave metric %s on bridge %s: delta %d < expected %d", name, bridge, delta, minDelta)
	}
	for _, name := range expect.mustStayFlat {
		delta := metricDelta(g, before, after, bridge, name)
		g.Expect(delta).To(BeZero(), "weave metric %s on bridge %s: expected no change, got delta %d", name, bridge, delta)
	}
}

// assertTxPacketsAccountedFor asserts every host_tx packet is accounted for as either encapsulated (tx_sent) or
// dropped (tx_dropped), give or take the cookieless DHCP exchange allowed by weaveDHCPTxSlack. Ensure no TX packet
// leaks out through the DHCP port instead of being sent or dropped.
func assertTxPacketsAccountedFor(g Gomega, before, after weaveMetrics, bridge string) {
	hostTx := metricDelta(g, before, after, bridge, weaveMetricHostTx)
	txSent := metricDelta(g, before, after, bridge, weaveMetricTxSent)
	txDropped := metricDelta(g, before, after, bridge, weaveMetricTxDropped)
	accounted := txSent + txDropped
	g.Expect(hostTx).To(BeNumerically(">=", accounted),
		"tx accounting on %s: tx_sent(%d)+tx_dropped(%d)=%d exceeds host_tx delta %d", bridge, txSent, txDropped, accounted, hostTx)
	g.Expect(hostTx).To(BeNumerically("<=", accounted+weaveDHCPTxSlack),
		"tx accounting on %s: host_tx delta %d exceeds tx_sent(%d)+tx_dropped(%d)=%d by > slack %d", bridge, hostTx, txSent, txDropped, accounted, weaveDHCPTxSlack)
}

// metricRef identifies one weave counter sampled before and after traffic: a counter name on a
// specific bridge, paired with its two scrapes.
type metricRef struct {
	before, after weaveMetrics
	bridge, name  string
}

// assertMetricDeltasMatch asserts sender and receiver counters advanced by about the same amount
// (e.g. tx_sent on one DPU vs rx_decap on the other). Drift of 1 packet per million is allowed,
// rounded up.
func assertMetricDeltasMatch(g Gomega, sender, receiver metricRef) {
	src := metricDelta(g, sender.before, sender.after, sender.bridge, sender.name)
	dst := metricDelta(g, receiver.before, receiver.after, receiver.bridge, receiver.name)
	larger := max(src, dst)
	drift := larger - min(src, dst)
	const million = 1_000_000
	allowed := (larger + million - 1) / million
	g.Expect(drift).To(BeNumerically("<=", allowed),
		"%s on %s delta %d vs %s on %s delta %d differ by %d packets (> allowed %d)",
		sender.name, sender.bridge, src, receiver.name, receiver.bridge, dst, drift, allowed)
}

// eventuallyAssertWeaveMetrics scrapes weave metrics from pods until assert succeeds.
func eventuallyAssertWeaveMetrics(pods []*corev1.Pod, assert func(g Gomega, current []weaveMetrics)) {
	Eventually(func(g Gomega) {
		current := make([]weaveMetrics, len(pods))
		for i, pod := range pods {
			current[i] = scrapeWeaveMetrics(g, pod)
		}
		assert(g, current)
	}).WithTimeout(weaveOperationTimeout).WithPolling(weaveEventuallyPollInterval).Should(Succeed())
}

// verifyMetricsAfterPingBurst takes a baseline scrape, calls pingBurst, then waits until assert
// holds against the post-burst scrapes.
func verifyMetricsAfterPingBurst(byTraffic, byVerify string, pods []*corev1.Pod, pingBurst func(),
	assert func(g Gomega, before, after []weaveMetrics)) {
	By("Reading baseline weave metrics")
	before := readSettledWeaveMetrics(pods...)

	By(byTraffic)
	pingBurst()

	By(byVerify)
	eventuallyAssertWeaveMetrics(pods, func(g Gomega, after []weaveMetrics) {
		assert(g, before, after)
	})
}

// verifyMetricDeviceNameLabels asserts isolation and drop-bridge series on both flow-controller
// pods carry device_name=p0.
func verifyMetricDeviceNameLabels(fcPod1, fcPod2 *corev1.Pod, vni uint32) {
	p0Bridge := weaveHW.P0.IsolationBridgeName(vni)
	isolationMetricNames := []string{
		weaveMetricHostTx,
		weaveMetricHostRx,
		weaveMetricTxSent,
		weaveMetricTxDropped,
		weaveMetricRxDecap,
		weaveMetricRxDropped,
	}

	By("Verifying flow metrics expose expected device_name labels")
	eventuallyAssertWeaveMetrics([]*corev1.Pod{fcPod1, fcPod2}, func(g Gomega, current []weaveMetrics) {
		for _, metrics := range current {
			assertMetricDeviceNameLabel(g, metrics, p0Bridge, isolationMetricNames, weaveHW.P0.Uplink)
			assertMetricDeviceNameLabel(g, metrics, weaveHW.P0.DropBridgeName,
				[]string{weaveMetricRxVNIMismatch}, weaveHW.P0.Uplink)
		}
	})
}

// verifyCrossNodeIperfMetric runs runIperf, which must drive traffic from the fcPod1 node to the
// fcPod2 node and return the forward result, then checks that weave counters on fcPod1/fcPod2 rose
// with the traffic, did not drop, and match across the tunnel within 1 packet per million.
func verifyCrossNodeIperfMetric(fcPod1, fcPod2 *corev1.Pod, vni uint32, runIperf func() netutils.IperfResult) {
	bridge := weaveHW.P0.IsolationBridgeName(vni)

	By("Reading baseline weave metrics")
	baselines := readSettledWeaveMetrics(fcPod1, fcPod2)
	baseline1, baseline2 := baselines[0], baselines[1]

	By("Running iperf cross-node")
	forward := runIperf()
	forwardBytes := forward.End.SumSent.Bytes
	Expect(forwardBytes).To(BeNumerically(">", 0), "iperf reported zero forward bytes")
	mss := forward.Start.TCPMSSDefault
	Expect(mss).To(BeNumerically(">", 0), "iperf did not report a TCP MSS")
	minIperfPackets := uint64(forwardBytes) / uint64(mss)

	By("Verifying weave metrics across nodes")
	eventuallyAssertWeaveMetrics([]*corev1.Pod{fcPod1, fcPod2}, func(g Gomega, current []weaveMetrics) {
		after1, after2 := current[0], current[1]

		assertMetricDeltas(g, baseline1, after1, bridge, metricDeltaExpect{
			mustRiseBy:   map[string]uint64{weaveMetricHostTx: minIperfPackets, weaveMetricTxSent: minIperfPackets},
			mustStayFlat: []string{weaveMetricTxDropped},
		})
		assertMetricDeltas(g, baseline2, after2, bridge, metricDeltaExpect{
			mustRiseBy:   map[string]uint64{weaveMetricHostRx: minIperfPackets, weaveMetricRxDecap: minIperfPackets},
			mustStayFlat: []string{weaveMetricRxDropped},
		})

		assertMetricDeltasMatch(g,
			metricRef{before: baseline1, after: after1, bridge: bridge, name: weaveMetricTxSent},
			metricRef{before: baseline2, after: after2, bridge: bridge, name: weaveMetricRxDecap})
		assertMetricDeltasMatch(g,
			metricRef{before: baseline2, after: after2, bridge: bridge, name: weaveMetricTxSent},
			metricRef{before: baseline1, after: after1, bridge: bridge, name: weaveMetricRxDecap})
	})
}

// verifyVNIMismatchMetric calls pingBurst, which must send traffic across mismatched VNets, and checks
// the source isolation bridge encapsulates at least one packet while the destination drop bridge
// counts a VNI mismatch.
func verifyVNIMismatchMetric(fcPod1, fcPod2 *corev1.Pod, srcVNI uint32, pingBurst func()) {
	srcBridge := weaveHW.P0.IsolationBridgeName(srcVNI)
	dstBridge := weaveHW.P0.DropBridgeName

	verifyMetricsAfterPingBurst(
		"Sending a ping burst across mismatched VNets",
		"Verifying weave metrics across mismatching VNets",
		[]*corev1.Pod{fcPod1, fcPod2}, pingBurst,
		func(g Gomega, before, after []weaveMetrics) {
			assertMetricDeltas(g, before[0], after[0], srcBridge, metricDeltaExpect{
				mustRiseBy: map[string]uint64{weaveMetricHostTx: 1, weaveMetricTxSent: 1},
			})
			assertMetricDeltas(g, before[1], after[1], dstBridge, metricDeltaExpect{
				mustRiseBy: map[string]uint64{weaveMetricRxVNIMismatch: 1},
			})
		})
}

// verifyOutOfSubnetMetric calls pingBurst, which must send traffic to an out-of-subnet destination,
// and checks the isolation bridge drops those packets instead of encapsulating them, with host_tx
// accounted for as sent or dropped.
func verifyOutOfSubnetMetric(fcPod *corev1.Pod, vni uint32, pingBurst func()) {
	bridge := weaveHW.P0.IsolationBridgeName(vni)

	verifyMetricsAfterPingBurst(
		"Sending a ping burst to an out-of-subnet destination",
		"Verifying weave metrics across out-of-subnet destination",
		[]*corev1.Pod{fcPod}, pingBurst,
		func(g Gomega, before, after []weaveMetrics) {
			assertMetricDeltas(g, before[0], after[0], bridge, metricDeltaExpect{
				mustRiseBy:   map[string]uint64{weaveMetricHostTx: 1, weaveMetricTxDropped: 1},
				mustStayFlat: []string{weaveMetricTxSent},
			})
			assertTxPacketsAccountedFor(g, before[0], after[0], bridge)
		})
}

// overlayGatewayIPv4 returns the /31 peer of overlayIP, which is the DPU side of the attachment.
func overlayGatewayIPv4(overlayIP string) string {
	ip := net.ParseIP(overlayIP).To4()
	Expect(ip).ToNot(BeNil(), "invalid overlay IP %s", overlayIP)
	return net.IPv4(ip[0], ip[1], ip[2], ip[3]^1).String()
}

// ensureOverlayRoute ensures the route for subnet on a netutils pod uses the DHCP
// gateway rather than being on-link. The CNI DHCP plugin sometimes fails to apply
// option 121 classless static routes correctly. overlayIP is the pod's known overlay
// address (from createPFAttachmentAndWaitForHostIP); for a /31 the gateway is the peer.
//
// restClient and restCfg must be for the host (management) cluster where netutils pods run.
func ensureOverlayRoute(restClient *rest.RESTClient, restCfg *rest.Config, namespace, podName, overlayIP, subnet string) {
	const overlayIface = "net1"
	gateway := overlayGatewayIPv4(overlayIP)

	Eventually(func(g Gomega) {
		linkOut, linkErr := netutils.ExecInPodOnce(restClient, restCfg, namespace, podName,
			[]string{"ip", "link", "set", overlayIface, "up"})
		g.Expect(linkErr).ToNot(HaveOccurred(), "failed to bring up %s on pod %s: %s", overlayIface, podName, linkOut)
		output, err := netutils.ExecInPodOnce(restClient, restCfg, namespace, podName,
			[]string{"ip", "route", "replace", subnet, "via", gateway, "dev", overlayIface})
		g.Expect(err).ToNot(HaveOccurred(), "failed to set overlay route on pod %s: %s", podName, output)
	}).WithTimeout(weaveOperationTimeout).WithPolling(weaveEventuallyPollInterval).Should(Succeed(),
		"overlay route on pod %s not set after timeout", podName)
	By(fmt.Sprintf("Overlay route on pod %s: %s via %s", podName, subnet, gateway))
}

// addRouteOnPodBetweenOverlayAndSubnet installs a route on a netutils pod for the given (foreign) subnet
// via the pod's /31 overlay peer. Used to force traffic destined for another VNet's subnet out the local
// overlay interface so the isolation enforcement on the DPU is exercised.
func addRouteOnPodBetweenOverlayAndSubnet(restClient *rest.RESTClient, restCfg *rest.Config, namespace, podName, overlayIP, subnet string) {
	const overlayIface = "net1"
	gatewayIP := overlayGatewayIPv4(overlayIP)
	Eventually(func(g Gomega) {
		output, err := netutils.ExecInPodOnce(restClient, restCfg, namespace, podName,
			[]string{"ip", "route", "replace", subnet, "via", gatewayIP, "dev", overlayIface})
		g.Expect(err).ToNot(HaveOccurred(), "failed to set overlay route on pod %s: %s", podName, output)
	}).WithTimeout(weaveOperationTimeout).WithPolling(weaveEventuallyPollInterval).Should(Succeed(),
		"overlay route on pod %s not set after timeout", podName)
	By(fmt.Sprintf("Cross-subnet route on pod %s: %s via %s", podName, subnet, gatewayIP))
}

// deleteAttachmentOnPod deletes a virtual network attachment via vpcctl on the given flow-controller pod.
func deleteAttachmentOnPod(pod *corev1.Pod, attID string) {
	By(fmt.Sprintf("Deleting attachment %s on pod %s", attID, pod.Name))
	Eventually(func(g Gomega) {
		output, err := execInDPUPod(pod, []string{"/vpcctl", "delete-attachment", "--id", attID})
		if err != nil && strings.Contains(output, "NotFound") {
			return
		}
		g.Expect(err).ToNot(HaveOccurred(), "vpcctl delete-attachment %s failed on pod %s: %s", attID, pod.Name, output)
	}).WithTimeout(weaveOperationTimeout).WithPolling(weaveEventuallyPollInterval).Should(Succeed(),
		"failed to delete attachment %s on pod %s", attID, pod.Name)
}

// deleteVNetOnPod deletes a virtual network via vpcctl on the given flow-controller pod.
// If an attachment is still attached (FailedPrecondition), it deletes the blocking attachment first.
func deleteVNetOnPod(pod *corev1.Pod, vnetID string) {
	By(fmt.Sprintf("Deleting virtual network %s on pod %s", vnetID, pod.Name))
	Eventually(func(g Gomega) {
		output, err := execInDPUPod(pod, []string{"/vpcctl", "delete-vnet", "--id", vnetID})
		if err != nil && strings.Contains(output, "NotFound") {
			return
		}
		if err != nil && strings.Contains(output, "still attached") {
			stale := listAttachments(g, pod, "--vnet-id", vnetID)
			for _, att := range stale {
				By(fmt.Sprintf("VNet %s still has attachment %s — deleting before retry", vnetID, att.ID))
				deleteAttachmentOnPod(pod, att.ID)
			}
			g.Expect(fmt.Errorf("deleted %d blocking attachment(s) for vnet %s, retrying vnet delete", len(stale), vnetID)).ToNot(HaveOccurred())
		}
		g.Expect(err).ToNot(HaveOccurred(), "vpcctl delete-vnet %s failed on pod %s: %s", vnetID, pod.Name, output)
	}).WithTimeout(weaveOperationTimeout).WithPolling(weaveEventuallyPollInterval).Should(Succeed(),
		"failed to delete virtual network %s on pod %s", vnetID, pod.Name)
}

// createNetutilsHostPodOnNode creates a privileged hostNetwork netutils pod on nodeName and waits for Ready state.
func createNetutilsHostPodOnNode(ctx context.Context, c client.Client, namespace, podName, nodeName string) *corev1.Pod {
	By(fmt.Sprintf("Creating netutils host pod %s/%s on node %s", namespace, podName, nodeName))
	pod := netutils.NewHostPod(podName, namespace, nodeName, fmt.Sprintf("%s:%s", netutilsImage, tag)).
		WithLabels(weaveContextScope.CleanupLabels).
		WithImagePullSecret(dpfPullSecretName).
		WithHostPathMount("dev-infiniband", "/dev/infiniband", "/dev/infiniband", false, ptr.To(corev1.HostPathDirectory)).
		WithSysMount().
		// Backstop flush: kubelet runs preStop on pod delete.
		WithLifecycle(&corev1.Lifecycle{
			PreStop: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"/bin/sh", "-c",
						fmt.Sprintf(weaveRDMAFlushCmdFmt, weaveHW.P0.HostPFName),
					},
				},
			},
		}).
		Build()
	return netutils.CreateAndWaitForHostPod(ctx, c, pod, 2*time.Minute)
}

// releaseDHCPLeaseInPod runs weaveRDMAFlushCmdFmt inside the pod. Best-effort; preStop is the backstop.
func releaseDHCPLeaseInPod(restClient *rest.RESTClient, restCfg *rest.Config, pod *corev1.Pod, iface string) {
	By(fmt.Sprintf("Resetting dhcpcd state in pod %s/%s on %s", pod.Namespace, pod.Name, iface))
	cmd := fmt.Sprintf(weaveRDMAFlushCmdFmt, iface)
	if out, err := netutils.ExecInPodOnce(restClient, restCfg, pod.Namespace, pod.Name,
		[]string{"sh", "-c", cmd}); err != nil {
		By(fmt.Sprintf("Best-effort dhcpcd cleanup in pod %s/%s on %s failed: %v, output: %s", pod.Namespace, pod.Name, iface, err, out))
	}
}

// acquireDHCPLeaseInPod resets dhcpcd state, runs dhcpcd -L -1 -4, and verifies expectedIP is on iface.
func acquireDHCPLeaseInPod(restClient *rest.RESTClient, restCfg *rest.Config, pod *corev1.Pod, iface, expectedIP string) {
	releaseDHCPLeaseInPod(restClient, restCfg, pod, iface)

	By(fmt.Sprintf("Running dhcpcd -L -1 -4 %s in pod %s/%s", iface, pod.Namespace, pod.Name))
	out, err := netutils.ExecInPodOnce(restClient, restCfg, pod.Namespace, pod.Name,
		[]string{"dhcpcd", "-L", "-1", "-4", iface})
	Expect(err).ToNot(HaveOccurred(), "dhcpcd in pod %s/%s on %s failed: %s", pod.Namespace, pod.Name, iface, out)

	By(fmt.Sprintf("Verifying %s holds expected IP %s in pod %s/%s", iface, expectedIP, pod.Namespace, pod.Name))
	addrOut, addrErr := netutils.ExecInPodOnce(restClient, restCfg, pod.Namespace, pod.Name,
		[]string{"ip", "-4", "-o", "addr", "show", "dev", iface})
	Expect(addrErr).ToNot(HaveOccurred(), "ip addr show in pod %s/%s on %s failed: %s", pod.Namespace, pod.Name, iface, addrOut)
	Expect(addrOut).To(ContainSubstring(expectedIP),
		"expected IP %s not present in pod %s/%s on %s; got: %s", expectedIP, pod.Namespace, pod.Name, iface, addrOut)
}

// runIBWriteBWPodToPod runs ib_write_bw between two pods and asserts the BW threshold. extraArgs forwards to both sides.
func runIBWriteBWPodToPod(restClient *rest.RESTClient, restCfg *rest.Config, serverPod, clientPod *corev1.Pod, dev, serverIP string, extraArgs ...string) {
	// Joined as-is into the sh -c command. Safe only for plain shell flags (e.g. "--reversed").
	extra := strings.Join(extraArgs, " ")
	durationSec := int(weaveIBWriteBWDuration / time.Second)

	By(fmt.Sprintf("Starting ib_write_bw server in pod %s/%s (dev=%s, -D=%s, extra=%v)",
		serverPod.Namespace, serverPod.Name, dev, weaveIBWriteBWDuration, extraArgs))
	// Flow: pre-kill any stale ib_write_bw from a prior failed run (port :18515 would otherwise be busy), then
	// detach via nohup + bg + redirected stdio so the kubectl exec returns immediately while the server keeps
	// running for -D seconds. The defer below pkill's again as a belt-and-braces cleanup if the spec fails.
	serverCmd := fmt.Sprintf(
		"pkill -9 ib_write_bw 2>/dev/null; nohup ib_write_bw -d %s -D %d -q 1 -m 4096 --report_gbit %s >/dev/null 2>&1 < /dev/null &",
		dev, durationSec, extra)
	out, err := netutils.ExecInPodOnce(restClient, restCfg, serverPod.Namespace, serverPod.Name,
		[]string{"sh", "-c", serverCmd})
	Expect(err).ToNot(HaveOccurred(), "starting ib_write_bw server in pod %s/%s failed: %s", serverPod.Namespace, serverPod.Name, out)
	// Wide pkill -9 is safe: the netutils pod is dedicated to this test and runs no other ib_write_bw process,
	// so we can't kill an unrelated workload. SIGKILL (not SIGTERM) is fine since ib_write_bw has no on-exit
	// state to clean up. `|| true` makes the no-process-found case a no-op (e.g. server already exited).
	defer func() {
		if killOut, killErr := netutils.ExecInPodOnce(restClient, restCfg, serverPod.Namespace, serverPod.Name,
			[]string{"sh", "-c", "pkill -9 ib_write_bw 2>/dev/null || true"}); killErr != nil {
			By(fmt.Sprintf("Best-effort pkill ib_write_bw in pod %s/%s failed: %v, output: %s", serverPod.Namespace, serverPod.Name, killErr, killOut))
		}
	}()

	By(fmt.Sprintf("Waiting for ib_write_bw to listen on :%d in pod %s/%s", weaveIBWriteBWPort, serverPod.Namespace, serverPod.Name))
	listenCmd := fmt.Sprintf("ss -lnt 'sport = :%d' | grep -q LISTEN", weaveIBWriteBWPort)
	Eventually(func(g Gomega) {
		listenOut, listenErr := netutils.ExecInPodOnce(restClient, restCfg, serverPod.Namespace, serverPod.Name,
			[]string{"sh", "-c", listenCmd})
		g.Expect(listenErr).ToNot(HaveOccurred(), "ib_write_bw not listening on :%d: %s", weaveIBWriteBWPort, listenOut)
	}).WithTimeout(30 * time.Second).WithPolling(weaveEventuallyPollInterval).Should(Succeed())

	By(fmt.Sprintf("Running ib_write_bw client in pod %s/%s -> %s (dev=%s, -D=%s, extra=%v)",
		clientPod.Namespace, clientPod.Name, serverIP, dev, weaveIBWriteBWDuration, extraArgs))
	clientCmd := fmt.Sprintf(
		"rm -f %s; ib_write_bw -d %s -D %d -q 1 -m 4096 --report_gbit --out_json --out_json_file=%s %s %s",
		weaveIBWriteBWClientJSONPath, dev, durationSec, weaveIBWriteBWClientJSONPath, extra, serverIP)
	cliOut, cliErr := netutils.ExecInPodOnce(restClient, restCfg, clientPod.Namespace, clientPod.Name,
		[]string{"sh", "-c", clientCmd})
	Expect(cliErr).ToNot(HaveOccurred(), "ib_write_bw client in pod %s/%s failed: %s", clientPod.Namespace, clientPod.Name, cliOut)

	jsonOut, jsonErr := netutils.ExecInPodOnce(restClient, restCfg, clientPod.Namespace, clientPod.Name,
		[]string{"cat", weaveIBWriteBWClientJSONPath})
	Expect(jsonErr).ToNot(HaveOccurred(), "reading ib_write_bw client JSON in pod %s/%s failed: %s", clientPod.Namespace, clientPod.Name, jsonOut)

	netutils.AnalyzeIBWriteBWResult(jsonOut, weaveHW.RDMAMinAvgBWGbit)
}
