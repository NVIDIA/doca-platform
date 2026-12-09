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
	"net/url"
	"testing"
)

// TestGenerateCSRURL checks the GenerateCSR URL: an IPv4 address as before, an IPv6 address in
// brackets, and an error for a host that can't be part of a URL.
func TestGenerateCSRURL(t *testing.T) {
	const action = "/redfish/v1/CertificateService/Actions/CertificateService.GenerateCSR"
	tests := []struct {
		name    string
		host    string
		want    string
		wantErr bool
	}{
		{
			name: "IPv4",
			host: "10.0.110.121",
			want: "https://10.0.110.121" + action,
		},
		{
			name: "IPv6 in brackets",
			host: "fd00:10:110::201",
			want: "https://[fd00:10:110::201]" + action,
		},
		{
			name:    "empty host",
			host:    "",
			wantErr: true,
		},
		{
			name:    "IPv6 with a zone",
			host:    "fe80::1%eth0",
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := generateCSRURL(tc.host)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("generateCSRURL(%q) = %q, want an error", tc.host, got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("generateCSRURL(%q) = %q, %v; want %q", tc.host, got, err, tc.want)
			}
		})
	}
}

// TestGenerateCSRURLKeepsIPv4URL checks that an IPv4 BMC gets exactly the URL the earlier
// url.JoinPath("https://", host, path) form built.
func TestGenerateCSRURLKeepsIPv4URL(t *testing.T) {
	const host = "10.0.110.121"
	before, err := url.JoinPath("https://", host, RedfishAPIs.Path("APIGenerateCSR"))
	if err != nil {
		t.Fatalf("building the earlier URL: %v", err)
	}
	got, err := generateCSRURL(host)
	if err != nil || got != before {
		t.Fatalf("generateCSRURL(%q) = %q, %v; want %q", host, got, err, before)
	}
}

// TestNewRawClientBaseURL checks that the client's base URL keeps an IPv4 BMC address as before
// and keeps an IPv6 one in brackets.
func TestNewRawClientBaseURL(t *testing.T) {
	tests := []struct {
		name    string
		address string
		want    string
	}{
		{
			name:    "IPv4 host and port",
			address: "10.0.110.121:443",
			want:    "https://10.0.110.121:443",
		},
		{
			name:    "IPv6 host and port",
			address: "[fd00:10:110::201]:443",
			want:    "https://[fd00:10:110::201]:443",
		},
		{
			name:    "IPv6 base URL",
			address: "https://[fd00:10:110::201]:8443",
			want:    "https://[fd00:10:110::201]:8443",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewRawClient(tc.address)
			if err != nil {
				t.Fatalf("NewRawClient(%q) error: %v", tc.address, err)
			}
			if c.Client.BaseURL != tc.want {
				t.Fatalf("NewRawClient(%q) base URL = %q, want %q", tc.address, c.Client.BaseURL, tc.want)
			}
		})
	}
}

// TestBMCHostPortIPv6 checks that an IPv6 BMC address gives the address without brackets and the
// port, with or without a scheme.
func TestBMCHostPortIPv6(t *testing.T) {
	host, port := bmcHostPort("https://[fd00:10:110::201]:443/redfish/v1")
	if host != "fd00:10:110::201" || port != "443" {
		t.Fatalf("bmcHostPort(IPv6 URL) = %s %s", host, port)
	}
	host, port = bmcHostPort("[fd00:10:110::201]:8443")
	if host != "fd00:10:110::201" || port != "8443" {
		t.Fatalf("bmcHostPort(IPv6 host:port) = %s %s", host, port)
	}
}
