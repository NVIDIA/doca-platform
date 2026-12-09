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
	"net/url"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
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
