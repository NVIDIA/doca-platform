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
	"net/netip"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	"github.com/nvidia/doca-platform/internal/operator/inventory"
	"github.com/nvidia/doca-platform/test/e2e/managementnetworking"
	"github.com/nvidia/doca-platform/test/utils/netutils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// checkFlannelConfiguration compares the deployed flannel configuration with the operator policy.
func (e *managementNetwork) checkFlannelConfiguration(ctx context.Context) {
	By("Checking Flannel ranges, backend and MTU")
	policy := e.operator.Spec.Networking.GetIPFamilyPolicy()
	var podCIDR, podCIDRv6 string
	if flannel := e.operator.Spec.Flannel; flannel != nil {
		podCIDR = ptr.Deref(flannel.PodCIDR, "")
		podCIDRv6 = ptr.Deref(flannel.PodCIDRv6, "")
	}
	if overrides := e.operator.Spec.Overrides; overrides != nil {
		Expect(ptr.Deref(overrides.Paused, false)).To(BeFalse(), "operator reconciliation must be enabled")
	}
	condition := apimeta.FindStatusCondition(e.operator.Status.Conditions, "Ready")
	Expect(condition).NotTo(BeNil(), "operator Ready condition")
	Expect(condition.Status).To(Equal(metav1.ConditionTrue), "operator readiness")
	Expect(condition.ObservedGeneration).To(Equal(e.operator.Generation), "operator observed generation")
	var wantV4, wantV6 string
	switch policy {
	case operatorv1.IPFamilyPolicyIPv4:
		wantV4 = podCIDR
		if wantV4 == "" {
			wantV4 = inventory.DefaultFlannelPodCIDR
		}
	case operatorv1.IPFamilyPolicyIPv6:
		wantV6 = podCIDRv6
	case operatorv1.IPFamilyPolicyDualStack:
		wantV4, wantV6 = podCIDR, podCIDRv6
	}
	if policy == operatorv1.IPFamilyPolicyIPv6 {
		Expect(wantV4).To(BeEmpty(), "IPv4 range for IPv6 policy")
	} else {
		Expect(wantV4).NotTo(BeEmpty(), "IPv4 range for policy %s", policy)
	}
	if policy == operatorv1.IPFamilyPolicyIPv4 {
		Expect(wantV6).To(BeEmpty(), "IPv6 range for IPv4 policy")
	} else {
		Expect(wantV6).NotTo(BeEmpty(), "IPv6 range for policy %s", policy)
	}
	cm := &corev1.ConfigMap{}
	Expect(dpuClusterClient[e.index].Get(ctx, client.ObjectKey{
		Namespace: e.input.namespace,
		Name:      "kube-flannel-cfg",
	}, cm)).To(Succeed(), "read live flannel configuration")
	var network struct {
		Network     string
		IPv6Network string
		EnableIPv4  *bool
		EnableIPv6  bool
		Backend     struct {
			Type string
			MTU  int
		}
	}
	Expect(json.Unmarshal([]byte(cm.Data["net-conf.json"]), &network)).To(Succeed(), "decode live flannel configuration")
	Expect(network.Network).To(Equal(wantV4), "flannel IPv4 pod range")
	Expect(network.IPv6Network).To(Equal(wantV6), "flannel IPv6 pod range")
	e.flannelRanges = make(map[string]netip.Prefix, 2)
	for family, cidr := range map[string]string{"4": wantV4, "6": wantV6} {
		if cidr == "" {
			continue
		}
		// net.ParseCIDR accepts legacy IPv4 prefix lengths such as /014.
		_, block, err := net.ParseCIDR(cidr)
		Expect(err).To(Succeed(), "parse configured Flannel IPv%s pod range", family)
		addr, ok := netip.AddrFromSlice(block.IP)
		Expect(ok).To(BeTrue(), "parse IPv%s Flannel network address", family)
		bits, _ := block.Mask.Size()
		e.flannelRanges[family] = netip.PrefixFrom(addr.Unmap(), bits)
	}
	Expect(network.EnableIPv6).To(Equal(wantV6 != ""), "flannel IPv6 enablement")
	Expect(ptr.Deref(network.EnableIPv4, true)).To(Equal(wantV4 != ""), "flannel IPv4 enablement")
	Expect(network.Backend.Type).To(Equal("vxlan"), "flannel backend")
	Expect(e.operator.Spec.Networking).NotTo(BeNil(), "API-defaulted networking configuration")
	Expect(e.operator.Spec.Networking.ControlPlaneMTU).NotTo(BeNil(), "API-defaulted management MTU")
	mtu := *e.operator.Spec.Networking.ControlPlaneMTU
	backendMTU := mtu
	if wantV6 != "" {
		backendMTU -= 20
	}
	e.podMTU = backendMTU - 50
	Expect(network.Backend.MTU).To(Equal(backendMTU), "flannel backend MTU")
	if policy != operatorv1.IPFamilyPolicyIPv4 {
		Expect(e.podMTU).To(BeNumerically(">=", 1280), "IPv6 pod MTU")
	}
	GinkgoWriter.Printf("verified %s ranges; backend MTU %d, pod MTU %d\n", e.operator.Spec.Networking.GetIPFamilyPolicy(), backendMTU, e.podMTU)
}

// checkTraffic checks cross-DPU traffic at the pod MTU boundary.
func (e *managementNetwork) checkTraffic(ctx context.Context, selected []corev1.Node) {
	By("Checking cross-DPU traffic at the pod MTU boundary")
	families := e.expectedFamilies()
	nodeRanges := make([]map[string]netip.Prefix, len(selected))
	pods := make([]corev1.Pod, len(selected))
	addresses := make([]map[string]netip.Addr, len(selected))
	for i, node := range selected {
		var err error
		nodeRanges[i], err = nodePodRanges(node.Spec.PodCIDRs, families, e.flannelRanges)
		Expect(err).NotTo(HaveOccurred(), "validate pod ranges for node %s", node.Name)
		if e.operator.Spec.Networking.GetIPFamilyPolicy() == operatorv1.IPFamilyPolicyIPv6 {
			_, err := managementnetworking.IPv6NodeAddresses(node)
			Expect(err).To(Succeed(), "validate IPv6-only DPU node addresses")
		}
		pod := &pods[i]
		*pod = corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("management-networking-probe-%d", i),
				Namespace: e.input.namespace,
				Labels:    e.scope.CleanupLabels,
			},
			Spec: corev1.PodSpec{
				NodeName:                      node.Name,
				AutomountServiceAccountToken:  ptr.To(false),
				RestartPolicy:                 corev1.RestartPolicyNever,
				TerminationGracePeriodSeconds: ptr.To[int64](1),
				Containers: []corev1.Container{{
					Name:            "probe",
					Image:           dpuImage(netutils.NetshootImage),
					ImagePullPolicy: corev1.PullIfNotPresent,
					// Keep the probe running for pod exec until scope cleanup deletes it.
					Command: []string{"tail", "-F", "/dev/null"},
					SecurityContext: &corev1.SecurityContext{
						RunAsUser:                ptr.To[int64](0),
						AllowPrivilegeEscalation: ptr.To(false),
						Capabilities: &corev1.Capabilities{
							Drop: []corev1.Capability{"ALL"},
							Add:  []corev1.Capability{"NET_RAW"},
						},
					},
				}},
			},
		}
		Expect(dpuClusterClient[e.index].Create(ctx, pod)).To(Succeed(), "create cross-node probe")
		DeferCleanup(func(ctx context.Context) {
			e.scope.CleanupAfterFunc(func() { netutils.DeletePodBestEffort(ctx, dpuClusterClient[e.index], pod) })
		}, NodeTimeout(time.Minute))
	}
	for i := range pods {
		pod := &pods[i]
		netutils.WaitForPodReady(ctx, dpuClusterClient[e.index], pod, managementNetworkingTimeout)
		addresses[i] = make(map[string]netip.Addr, len(families))
		for _, address := range pod.Status.PodIPs {
			ip, err := netip.ParseAddr(address.IP)
			Expect(err).To(Succeed(), "parse probe address")
			family := "6"
			if ip.Is4() {
				family = "4"
			}
			Expect(nodeRanges[i][family].Contains(ip)).To(BeTrue(),
				"probe %s address %s must be inside node %s's IPv%s pod range %s",
				pod.Name, ip, selected[i].Name, family, nodeRanges[i][family])
			addresses[i][family] = ip
		}
		Expect(addresses[i]).To(HaveLen(len(families)), "pod %s address families: %v", pod.Name, addresses[i])
		var links []struct {
			MTU int `json:"mtu"`
		}
		output := e.exec(ctx, pod, "probe", "ip", "-j", "link", "show", "dev", "eth0")
		Expect(json.Unmarshal([]byte(output), &links)).To(Succeed(), "decode probe MTU")
		Expect(links).To(HaveLen(1), "pod %s eth0 link", pod.Name)
		Expect(links[0].MTU).To(Equal(e.podMTU), "pod %s eth0 MTU", pod.Name)
	}
	for source := range pods {
		for _, family := range families {
			sourceIP, targetIP := addresses[source][family], addresses[1-source][family]
			Expect(sourceIP.IsValid()).To(BeTrue(), "missing IPv%s source address: %v", family, addresses[source])
			Expect(targetIP.IsValid()).To(BeTrue(), "missing IPv%s target address: %v", family, addresses[1-source])
			Expect(sourceIP).NotTo(Equal(targetIP), "probes on different DPUs share IPv%s address %s", family, sourceIP)
			target := targetIP.String()
			netutils.AssertPingSuccessWithMTU(&dpuClusterRestClient[e.index], &dpuClusterRestConfig[e.index], pods[source].Namespace, pods[source].Name, target, e.podMTU)
			if family == "6" {
				netutils.AssertPingFailureWithMTU(&dpuClusterRestClient[e.index], &dpuClusterRestConfig[e.index], pods[source].Namespace, pods[source].Name, target, e.podMTU+1, e.podMTU)
			}

		}
	}
	if e.operator.Spec.Networking.GetIPFamilyPolicy() != operatorv1.IPFamilyPolicyIPv4 {
		e.checkVXLANDevices(ctx, selected)
	}
}

// nodePodRanges checks that allocations fit the Flannel ranges in preferred-family order.
func nodePodRanges(cidrs, families []string, flannelRanges map[string]netip.Prefix) (map[string]netip.Prefix, error) {
	if len(cidrs) != len(families) {
		return nil, fmt.Errorf("expected one pod range per family %v, got %v", families, cidrs)
	}
	ranges := make(map[string]netip.Prefix, len(families))
	for i, family := range families {
		prefix, err := netip.ParsePrefix(cidrs[i])
		if err != nil {
			return nil, fmt.Errorf("parse node pod range: %w", err)
		}
		parent := flannelRanges[family]
		if prefix.Bits() < parent.Bits() || !parent.Contains(prefix.Masked().Addr()) {
			return nil, fmt.Errorf("node pod range %s must fit the IPv%s Flannel range %s", prefix, family, parent)
		}
		ranges[family] = prefix
	}
	return ranges, nil
}

// checkVXLANDevices checks IPv6 tunnel settings on both DPUs.
func (e *managementNetwork) checkVXLANDevices(ctx context.Context, nodes []corev1.Node) {
	By("Checking IPv6 VXLAN devices on both DPUs")
	flannel := &corev1.PodList{}
	Expect(dpuClusterClient[e.index].List(ctx, flannel, client.InNamespace(e.input.namespace), client.MatchingLabels{"app": "flannel"})).To(Succeed(), "list flannel pods")
	for _, node := range nodes {
		found := false
		for _, pod := range flannel.Items {
			if pod.Spec.NodeName != node.Name || pod.DeletionTimestamp != nil {
				continue
			}
			found = true
			if e.operator.Spec.Networking.GetIPFamilyPolicy() == operatorv1.IPFamilyPolicyIPv6 {
				e.checkIPv6OnlyUnderlay(ctx, node, &pod)
			}
			output := e.exec(ctx, &pod, "kube-flannel", "ip", "-d", "-j", "link", "show", "dev", "flannel-v6.1")
			var links []struct {
				MTU      int `json:"mtu"`
				LinkInfo struct {
					Kind string `json:"info_kind"`
					Data struct {
						ID     int    `json:"id"`
						Port   int    `json:"port"`
						Link   string `json:"link"`
						Local6 string `json:"local6"`
					} `json:"info_data"`
				} `json:"linkinfo"`
			}
			Expect(json.Unmarshal([]byte(output), &links)).To(Succeed(), "decode IPv6 VXLAN device")
			Expect(links).To(HaveLen(1), "node %s IPv6 VXLAN device", node.Name)
			link := links[0]
			Expect(link.MTU).To(Equal(e.podMTU), "node %s VXLAN MTU", node.Name)
			Expect(link.LinkInfo.Kind).To(Equal("vxlan"), "node %s link kind", node.Name)
			Expect(link.LinkInfo.Data.Port).To(Equal(8472), "node %s VXLAN port", node.Name)
			Expect(link.LinkInfo.Data.ID).To(Equal(1), "node %s VXLAN VNI", node.Name)
			Expect(link.LinkInfo.Data.Link).To(Equal("oob_net0"), "node %s VXLAN interface", node.Name)
			ip, err := netip.ParseAddr(link.LinkInfo.Data.Local6)
			Expect(err).To(Succeed(), fmt.Sprintf("parse node %s VXLAN source %q", node.Name, link.LinkInfo.Data.Local6))
			Expect(ip.Is6()).To(BeTrue(), "node %s VXLAN source %s", node.Name, ip)
			Expect(ip.Is4In6()).To(BeFalse(), "node %s VXLAN source %s", node.Name, ip)
			Expect(ip.IsGlobalUnicast()).To(BeTrue(), "node %s VXLAN source %s", node.Name, ip)
		}
		Expect(found).To(BeTrue(), "no flannel pod found on node %s", node.Name)
	}
}
