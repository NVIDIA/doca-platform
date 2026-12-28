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

package client

import (
	"crypto/x509"
	"crypto/x509/pkix"
	"testing"

	. "github.com/onsi/gomega"
)

// TestVerifyBMCIdentityCommonName checks the identity a BMC certificate carries in its Common Name,
// where BF3 and BF4 firmware writes it: an IP address is compared as an address, a name as text.
func TestVerifyBMCIdentityCommonName(t *testing.T) {
	tests := []struct {
		name     string
		cn       string
		expected string
		ok       bool
	}{
		{name: "IPv4, same", cn: "10.0.110.122", expected: "10.0.110.122", ok: true},
		{name: "IPv4, different", cn: "10.0.110.123", expected: "10.0.110.122", ok: false},
		{name: "IPv6, same text", cn: "fd00:10:110::201", expected: "fd00:10:110::201", ok: true},
		{name: "IPv6 written in full by the BMC", cn: "fd00:0010:0110:0000:0000:0000:0000:0201", expected: "fd00:10:110::201", ok: true},
		{name: "IPv6 in upper case", cn: "FD00:10:110::201", expected: "fd00:10:110::201", ok: true},
		{name: "IPv6, different", cn: "fd00:10:110::202", expected: "fd00:10:110::201", ok: false},
		{name: "a name, same", cn: "bmc.example.com", expected: "bmc.example.com", ok: true},
		{name: "a name, different", cn: "other.example.com", expected: "bmc.example.com", ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			err := VerifyBMCIdentity(&x509.Certificate{Subject: pkix.Name{CommonName: tt.cn}}, tt.expected)
			if tt.ok {
				g.Expect(err).NotTo(HaveOccurred())
				return
			}
			g.Expect(err).To(HaveOccurred())
			g.Expect(IsBMCServerCertUntrusted(err)).To(BeTrue())
		})
	}
}
