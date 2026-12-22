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
	"net"
	"net/netip"
	"net/url"
	"strconv"

	"github.com/nvidia/doca-platform/test/e2e/managementnetworking"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
)

// checkIPv6OnlyUnderlay checks OOB addresses and a live IPv6 tenant API connection.
func (e *managementNetwork) checkIPv6OnlyUnderlay(ctx context.Context, node corev1.Node, flannel *corev1.Pod) {
	By("Checking IPv6-only OOB addresses and the tenant API connection")
	Expect(flannel.Spec.HostNetwork).To(BeTrue(), "IPv6-only underlay checks require flannel to use the host network")
	nodeIPs, err := managementnetworking.IPv6NodeAddresses(node)
	Expect(err).To(Succeed(), "read IPv6-only DPU node addresses")
	output := e.exec(ctx, flannel, "kube-flannel", "ip", "-j", "address", "show", "dev", "oob_net0")
	Expect(managementnetworking.ValidateIPv6OOB([]byte(output), nodeIPs)).To(Succeed(), "validate IPv6-only DPU OOB addresses")

	server, err := url.Parse(e.adminREST.Host)
	Expect(err).To(Succeed(), "parse tenant API endpoint")
	port := uint64(443)
	if server.Port() != "" {
		port, err = strconv.ParseUint(server.Port(), 10, 16)
		Expect(err).To(Succeed(), "parse tenant API port")
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip6", server.Hostname())
	Expect(err).To(Succeed(), "resolve tenant API over IPv6")
	endpoints := make([]netip.AddrPort, 0, len(addresses))
	for _, address := range addresses {
		endpoints = append(endpoints, netip.AddrPortFrom(address, uint16(port)))
	}
	// The host network exposes the node's sockets without mounting kubelet
	// files. Require a live connection to the external API, not just flannel's
	// connection to the Kubernetes Service inside the tenant.
	e.eventually(ctx, "wait for an IPv6 OOB connection to the tenant API", func(ctx context.Context) (bool, error) {
		output := e.exec(ctx, flannel, "kube-flannel", "cat", "/proc/net/tcp6")
		return managementnetworking.HasIPv6APIConnection(output, nodeIPs, endpoints), nil
	})
}
