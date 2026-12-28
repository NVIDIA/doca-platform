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

package main

import (
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
)

// TestResolveBFBRegistry checks URL formatting and API VIP validation.
func TestResolveBFBRegistry(t *testing.T) {
	tests := []struct {
		name         string
		lbAddress    string
		installIface string
		dmsPodEnvs   []string
		want         string
		wantErr      bool
	}{
		{
			name:         "redfish with API VIP returns https host without port",
			installIface: string(provisioningv1.InstallViaRedFish),
			dmsPodEnvs:   []string{"KUBERNETES_SERVICE_HOST=10.0.0.10", "KUBERNETES_SERVICE_PORT=6443"},
			want:         "https://10.0.0.10",
		},
		{
			name:         "redfish without a VIP has no address for IPv4 clients",
			installIface: string(provisioningv1.InstallViaRedFish),
			want:         "",
		},
		{
			name:         "redfish with hostname VIP returns https host without port",
			installIface: string(provisioningv1.InstallViaRedFish),
			dmsPodEnvs:   []string{"KUBERNETES_SERVICE_HOST=api.example.com", "KUBERNETES_SERVICE_PORT=6443"},
			want:         "https://api.example.com",
		},
		{
			name:         "redfish with IPv6 API VIP returns the host in brackets",
			installIface: string(provisioningv1.InstallViaRedFish),
			dmsPodEnvs:   []string{"KUBERNETES_SERVICE_HOST=fd00:10:110::10", "KUBERNETES_SERVICE_PORT=6443"},
			want:         "https://[fd00:10:110::10]",
		},
		{
			name:         "load balancer with a bracketed IPv6 address is preserved",
			lbAddress:    "https://[fd00:10:110::20]:30443",
			installIface: string(provisioningv1.InstallViaRedFish),
			want:         "https://[fd00:10:110::20]:30443",
		},
		{
			name:         "redfish lowercases an uppercase DNS VIP",
			installIface: string(provisioningv1.InstallViaRedFish),
			dmsPodEnvs:   []string{"KUBERNETES_SERVICE_HOST=API.Example.com"},
			want:         "https://api.example.com",
		},
		{
			name:         "redfish with invalid VIP returns error",
			installIface: string(provisioningv1.InstallViaRedFish),
			dmsPodEnvs:   []string{"KUBERNETES_SERVICE_HOST=api_example!"},
			wantErr:      true,
		},
		{
			name:         "host-agent without load balancer uses https in-cluster default",
			installIface: string(provisioningv1.InstallViaHostAgent),
			want:         "https://" + "bfb-registry:8443",
		},
		{
			name:         "load balancer without scheme gets https",
			lbAddress:    "bfb.example.com",
			installIface: string(provisioningv1.InstallViaRedFish),
			want:         "https://bfb.example.com",
		},
		{
			name:         "load balancer with explicit http scheme is preserved",
			lbAddress:    "http://bfb.example.com:30082",
			installIface: string(provisioningv1.InstallViaHostAgent),
			want:         "http://bfb.example.com:30082",
		},
		{
			name:         "load balancer with explicit https scheme is preserved",
			lbAddress:    "https://bfb.example.com:30443",
			installIface: string(provisioningv1.InstallViaRedFish),
			want:         "https://bfb.example.com:30443",
		},
		{
			name:         "load balancer wins over VIP",
			lbAddress:    "https://lb.example.com:30443",
			installIface: string(provisioningv1.InstallViaRedFish),
			dmsPodEnvs:   []string{"KUBERNETES_SERVICE_HOST=10.0.0.10"},
			want:         "https://lb.example.com:30443",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			flags := &cliFlags{
				bfbRegistryLoadBalancerAddress: tc.lbAddress,
				dpuInstallInterface:            tc.installIface,
				dmsPodEnvs:                     tc.dmsPodEnvs,
			}

			got, err := resolveBFBRegistry(flags)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveBFBRegistry() expected an error, got address %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveBFBRegistry() unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("resolveBFBRegistry() = %q, want %q", got, tc.want)
			}
		})
	}
}
