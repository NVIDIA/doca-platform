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

package netaddr

import (
	"net/netip"
	"net/url"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
)

var _ = Describe("HostPort", func() {
	DescribeTable("writes a host and a port",
		func(host string, port int, want string) {
			Expect(HostPort(host, port)).To(Equal(want))
		},
		Entry("IPv4 as given", "10.0.110.121", 443, "10.0.110.121:443"),
		Entry("IPv6 in brackets", "fd00:10:110::201", 443, "[fd00:10:110::201]:443"),
		Entry("IPv6 in canonical form", "FD00:0010:0110:0000:0000:0000:0000:0201", 443, "[fd00:10:110::201]:443"),
		Entry("IPv4-mapped IPv6 as IPv4", "::ffff:10.0.110.121", 443, "10.0.110.121:443"),
		Entry("name as given", "BMC-1.example.com", 8443, "BMC-1.example.com:8443"),
		Entry("lowest port", "10.0.110.121", 1, "10.0.110.121:1"),
		Entry("highest port", "fd00:10:110::201", 65535, "[fd00:10:110::201]:65535"),
	)

	DescribeTable("rejects a host or a port it can't write",
		func(host string, port int) {
			_, err := HostPort(host, port)
			Expect(err).To(HaveOccurred())
		},
		Entry("empty host", "", 443),
		Entry("IPv4 with a port", "10.0.110.121:443", 443),
		Entry("name with a port", "bmc.example.com:443", 443),
		Entry("IPv6 in brackets", "[fd00:10:110::201]", 443),
		Entry("IPv6 in brackets with a port", "[fd00:10:110::201]:443", 443),
		Entry("IPv6 with a zone", "fe80::1%eth0", 443),
		Entry("invalid IPv6", "fd00::zz", 443),
		Entry("name with a path", "bmc.example.com/redfish", 443),
		Entry("name with a user", "admin@bmc.example.com", 443),
		Entry("name with a query", "bmc.example.com?x=1", 443),
		Entry("name with an escape", "bmc%41.example.com", 443),
		Entry("name with a space", "bmc example", 443),
		Entry("port 0", "10.0.110.121", 0),
		Entry("negative port", "10.0.110.121", -1),
		Entry("port above 65535", "10.0.110.121", 65536),
	)
})

var _ = Describe("URLHost", func() {
	DescribeTable("writes a host for a URL that has no port",
		func(host, want string) {
			Expect(URLHost(host)).To(Equal(want))
		},
		Entry("IPv4 as given", "10.0.110.121", "10.0.110.121"),
		Entry("IPv6 in brackets", "fd00:10:110::201", "[fd00:10:110::201]"),
		Entry("IPv6 in canonical form", "FD00:10:110:0:0:0:0:201", "[fd00:10:110::201]"),
		Entry("IPv4-mapped IPv6 as IPv4", "::ffff:10.0.110.121", "10.0.110.121"),
		Entry("name as given", "BMC-1.example.com", "BMC-1.example.com"),
	)

	DescribeTable("rejects a host it can't write",
		func(host string) {
			_, err := URLHost(host)
			Expect(err).To(HaveOccurred())
		},
		Entry("empty host", ""),
		Entry("name with a port", "bmc.example.com:443"),
		Entry("IPv6 in brackets", "[fd00:10:110::201]"),
		Entry("IPv6 with a zone", "fe80::1%eth0"),
		Entry("name with a path", "bmc.example.com/redfish"),
	)
})

var _ = Describe("HTTPSURL", func() {
	// The URL is checked by parsing it back, not by its text alone: the host and the port must
	// come back unchanged.
	DescribeTable("builds a URL that reads back as the same host and port",
		func(host string, port int, wantHost, wantURL string) {
			u, err := HTTPSURL(host, port)
			Expect(err).ToNot(HaveOccurred())
			Expect(u.String()).To(Equal(wantURL))

			parsed, err := url.Parse(u.String())
			Expect(err).ToNot(HaveOccurred())
			Expect(parsed.Scheme).To(Equal("https"))
			Expect(parsed.Hostname()).To(Equal(wantHost))
			Expect(parsed.Port()).To(Equal(strconv.Itoa(port)))
		},
		Entry("IPv4", "10.0.110.121", 443, "10.0.110.121", "https://10.0.110.121:443"),
		Entry("IPv6", "fd00:10:110::201", 443, "fd00:10:110::201", "https://[fd00:10:110::201]:443"),
		Entry("IPv4-mapped IPv6", "::ffff:10.0.110.121", 443, "10.0.110.121", "https://10.0.110.121:443"),
		Entry("name", "bmc.example.com", 8443, "bmc.example.com", "https://bmc.example.com:8443"),
	)

	DescribeTable("rejects what HostPort rejects",
		func(host string, port int) {
			_, err := HTTPSURL(host, port)
			Expect(err).To(HaveOccurred())
		},
		Entry("IPv6 with a zone", "fe80::1%eth0", 443),
		Entry("port 0", "fd00:10:110::201", 0),
	)
})

var _ = Describe("CanonicalIP", func() {
	DescribeTable("writes an address so that addresses compare as addresses, not text",
		func(text, want string) {
			Expect(CanonicalIP(text)).To(Equal(want))
		},
		Entry("IPv4 as given", "10.0.110.122", "10.0.110.122"),
		Entry("IPv6 written in full", "fd00:0010:0110:0000:0000:0000:0000:0201", "fd00:10:110::201"),
		Entry("IPv6 in upper case", "FD00:10:110::201", "fd00:10:110::201"),
		Entry("IPv4-mapped IPv6 as IPv4", "::ffff:10.0.110.122", "10.0.110.122"),
		Entry("a zone is dropped", "fe80::1%eth0", "fe80::1"),
		Entry("a name as given", "bmc.example.com", "bmc.example.com"),
	)
	It("makes two ways of writing one address equal, and different addresses different", func() {
		Expect(CanonicalIP("fd00:10:110::201")).To(Equal(CanonicalIP("fd00:0010:0110::0201")))
		Expect(CanonicalIP("fd00:10:110::201")).NotTo(Equal(CanonicalIP("fd00:10:110::202")))
		Expect(CanonicalIP("bmc.example.com")).NotTo(Equal(CanonicalIP("10.0.110.122")))
	})
})

var _ = Describe("FamilyOf", func() {
	DescribeTable("returns the family of an address",
		func(addr string, want corev1.IPFamily) {
			Expect(FamilyOf(addr)).To(Equal(want))
		},
		Entry("IPv4", "10.0.110.122", corev1.IPv4Protocol),
		Entry("IPv6", "fd00:10:110::201", corev1.IPv6Protocol),
		Entry("IPv4-mapped IPv6 is IPv4", "::ffff:10.0.110.122", corev1.IPv4Protocol),
	)
	It("rejects text that isn't an address", func() {
		_, err := FamilyOf("bmc.example.com")
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("RangeSize", func() {
	DescribeTable("counts the addresses of a range, both ends included",
		func(start, end string, want uint64) {
			size, ok := RangeSize(netip.MustParseAddr(start), netip.MustParseAddr(end))
			Expect(ok).To(BeTrue())
			Expect(size).To(Equal(want))
		},
		Entry("one IPv4 address", "10.0.110.122", "10.0.110.122", uint64(1)),
		Entry("an IPv4 /24", "10.0.110.0", "10.0.110.255", uint64(256)),
		Entry("all of IPv4", "0.0.0.0", "255.255.255.255", uint64(1)<<32),
		Entry("an IPv6 /112", "fd00:10:110::", "fd00:10:110::ffff", uint64(65536)),
		Entry("an IPv6 range across a 16-bit group", "fd00:10:110::fffe", "fd00:10:110::1:1", uint64(4)),
	)
	DescribeTable("rejects a range it can't count",
		func(start, end string) {
			_, ok := RangeSize(netip.MustParseAddr(start), netip.MustParseAddr(end))
			Expect(ok).To(BeFalse())
		},
		Entry("start after end", "10.0.110.123", "10.0.110.122"),
		Entry("mixed families", "10.0.110.122", "fd00:10:110::201"),
		Entry("an IPv6 /64, 2^64 addresses, one more than a uint64 holds", "fd00:10:110::", "fd00:10:110::ffff:ffff:ffff:ffff"),
		Entry("all of IPv6", "::", "ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"),
	)
})
