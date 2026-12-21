//go:build linux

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

package plugin

import (
	"context"

	cnitypes "github.com/nvidia/doca-platform/internal/cni/dpf-ovs-cni/types"

	"github.com/containernetworking/cni/pkg/skel"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func uintPtr(v uint) *uint {
	return &v
}

var _ = Describe("plugin helpers", func() {
	Describe("splitVlanIds", func() {
		It("rejects a trunk ID above 4096", func() {
			_, err := splitVlanIds([]*cnitypes.Trunk{{ID: uintPtr(4097)}})
			Expect(err).To(MatchError(ContainSubstring("incorrect trunk id parameter")))
		})

		It("accepts VLAN ID 4096", func() {
			got, err := splitVlanIds([]*cnitypes.Trunk{{ID: uintPtr(4096)}})
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal([]uint{4096}))
		})
	})

	Describe("waitLinkUp", func() {
		It("rejects a retry count below one", func() {
			err := waitLinkUp(context.Background(), nil, "pf0vf0", 0, 0)
			Expect(err).To(MatchError(ContainSubstring("retryCount must be at least 1")))
		})
	})

	Describe("isSharedSFVlan", func() {
		It("is true only for an interface other than the shared SF itself", func() {
			Expect(isSharedSFVlan(&cnitypes.NetConf{}, "p0_if")).To(BeFalse())
			Expect(isSharedSFVlan(&cnitypes.NetConf{SharedSF: "hbn_shared"}, "hbn_shared")).To(BeFalse())
			Expect(isSharedSFVlan(&cnitypes.NetConf{SharedSF: "hbn_shared"}, "pf0vf10_if")).To(BeTrue())
		})
	})

	Describe("sharedSFVlanNetns", func() {
		It("uses the netns ADD cached, so a DEL without CNI_NETNS still finds the ports", func() {
			cache := &cnitypes.CachedNetConf{Netns: "/var/run/netns/cni-6f1c2c1e"}
			Expect(sharedSFVlanNetns(cache, &skel.CmdArgs{})).To(Equal("/var/run/netns/cni-6f1c2c1e"))
		})

		It("falls back to CNI_NETNS for a cache without a netns", func() {
			args := &skel.CmdArgs{Netns: "/var/run/netns/cni-6f1c2c1e"}
			Expect(sharedSFVlanNetns(&cnitypes.CachedNetConf{}, args)).To(Equal("/var/run/netns/cni-6f1c2c1e"))
		})
	})

	Describe("addSharedSFVlan", func() {
		It("rejects a bridge other than br-hbn before touching OVS", func() {
			args := &skel.CmdArgs{ContainerID: "c1", IfName: "b21c1pf0vf11h", Netns: "/proc/1/ns/net"}
			netconf := &cnitypes.NetConf{BrName: "br-sfc", SharedSF: "hbn_shared"}
			err := addSharedSFVlan(context.Background(), nil, args, netconf, "ns/pod", "pod-uid", 1500)
			Expect(err).To(MatchError(ContainSubstring("needs bridge br-hbn, not br-sfc")))
		})
	})
})
