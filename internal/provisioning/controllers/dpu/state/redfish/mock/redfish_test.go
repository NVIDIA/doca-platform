/*
Copyright 2025 NVIDIA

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

package mock

import (
	"context"
	"net/http"
	"testing"

	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"

	"k8s.io/klog/v2"
)

func TestRedfishMockServer(t *testing.T) {
	// Create and start the mock server
	server, err := CreateMockRedfishServer("BF-24.10", "testpassword")
	if err != nil {
		t.Fatalf("Failed to create mock server: %v", err)
	}
	defer server.Stop()

	// Get a client connected to the mock server
	client, err := server.GetClient()
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	// Run all the individual tests
	t.Run("RootService", func(t *testing.T) { testRootService(t, client) })
	t.Run("ChassisInfo", func(t *testing.T) { testChassisInfo(t, client) })
	t.Run("SetBootTarget", func(t *testing.T) { testSetBootTarget(t, client) })

	klog.Infof("All tests passed successfully")
}

// TestAuxPowerResetCountsAcceptedStatuses verifies that AuxPowerReset requests answered with 200,
// 202 or 204 are counted as accepted, and that an injected error status is not.
func TestAuxPowerResetCountsAcceptedStatuses(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		accepted int
	}{
		{
			name:     "default",
			status:   0,
			accepted: 1,
		},
		{
			name:     "ok",
			status:   http.StatusOK,
			accepted: 1,
		},
		{
			name:     "accepted",
			status:   http.StatusAccepted,
			accepted: 1,
		},
		{
			name:     "no content",
			status:   http.StatusNoContent,
			accepted: 1,
		},
		{
			name:     "server error",
			status:   http.StatusInternalServerError,
			accepted: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, err := CreateMockRedfishServer("BF-26.04", "testpassword")
			if err != nil {
				t.Fatalf("Failed to create mock server: %v", err)
			}
			t.Cleanup(server.Stop)
			server.SetDpuVersion(CMX)
			server.SetAuxPowerResetStatus(tc.status)

			c, err := server.GetClient()
			if err != nil {
				t.Fatalf("Failed to create client: %v", err)
			}
			_, err = c.ACPowerCycle(context.Background())
			if tc.accepted == 1 && err != nil {
				t.Fatalf("ACPowerCycle failed: %v", err)
			}
			if tc.accepted == 0 && err == nil {
				t.Fatal("ACPowerCycle succeeded on an error status")
			}
			if got := server.GetAuxPowerResetRequests(); got != tc.accepted {
				t.Errorf("Expected %d accepted requests, got %d", tc.accepted, got)
			}
			if tc.accepted == 1 && server.GetLastAuxPowerResetType() != client.CMXResetAuxPowerCycle {
				t.Errorf("Expected reset type %s, got %s", client.CMXResetAuxPowerCycle, server.GetLastAuxPowerResetType())
			}
		})
	}
}

// TestCommitImageCountsAcceptedStatuses verifies that CommitImage requests answered with 200, 202
// or 204, the statuses the client accepts, are counted, and that an injected error status is not.
func TestCommitImageCountsAcceptedStatuses(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		accepted int
	}{
		{
			name:     "default",
			status:   0,
			accepted: 1,
		},
		{
			name:     "ok",
			status:   http.StatusOK,
			accepted: 1,
		},
		{
			name:     "accepted",
			status:   http.StatusAccepted,
			accepted: 1,
		},
		{
			name:     "no content",
			status:   http.StatusNoContent,
			accepted: 1,
		},
		{
			name:     "server error",
			status:   http.StatusInternalServerError,
			accepted: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, err := CreateMockRedfishServer("BF-26.04", "testpassword")
			if err != nil {
				t.Fatalf("Failed to create mock server: %v", err)
			}
			t.Cleanup(server.Stop)
			server.SetDpuVersion(CMX)
			server.SetCommitImageStatus(tc.status)

			c, err := server.GetClient()
			if err != nil {
				t.Fatalf("Failed to create client: %v", err)
			}
			_, err = c.CommitImage(context.Background())
			if tc.accepted == 1 && err != nil {
				t.Fatalf("CommitImage failed: %v", err)
			}
			if tc.accepted == 0 && err == nil {
				t.Fatal("CommitImage succeeded on an error status")
			}
			if got := server.GetCommitImageRequests(); got != tc.accepted {
				t.Errorf("Expected %d accepted requests, got %d", tc.accepted, got)
			}
		})
	}
}

// TestTaskPercentCompleteDefaultsToFinished verifies that a new mock reports a finished task and
// that SetTaskPercentComplete(0) reports a task that has just started.
func TestTaskPercentCompleteDefaultsToFinished(t *testing.T) {
	server := NewRedfishMockServer("BF-26.04", "testpassword")
	if got := server.taskPercent(); got != 100 {
		t.Errorf("Expected a default of 100, got %d", got)
	}
	server.SetTaskPercentComplete(0)
	if got := server.taskPercent(); got != 0 {
		t.Errorf("Expected 0 after SetTaskPercentComplete(0), got %d", got)
	}
}

func testRootService(t *testing.T, client *client.Client) {
	resp, _, err := client.GetRootService(context.Background())
	if err != nil {
		t.Fatalf("Failed to get root service: %v", err)
	}
	if resp.StatusCode() != 200 {
		t.Errorf("Expected status 200, got %d", resp.StatusCode())
	}
}

func testSetBootTarget(t *testing.T, client *client.Client) {
	resp, settings, err := client.GetSettings(context.Background())
	if err != nil {
		t.Fatalf("GetSettings failed: %v", err)
	}
	if resp.StatusCode() != http.StatusOK {
		t.Errorf("Expected status %d, got %d", http.StatusOK, resp.StatusCode())
	}
	if settings.Boot.BootSourceOverrideTarget != "None" {
		t.Errorf("Expected boot target None, got %s", settings.Boot.BootSourceOverrideTarget)
	}

	resp, err = client.SetBootTarget(context.Background(), "Usb", true)
	if err != nil {
		t.Fatalf("SetBootTarget failed: %v", err)
	}
	if resp.StatusCode() != http.StatusNoContent {
		t.Errorf("Expected status %d, got %d", http.StatusNoContent, resp.StatusCode())
	}

	resp, settings, err = client.GetSettings(context.Background())
	if err != nil {
		t.Fatalf("GetSettings after SetBootTarget failed: %v", err)
	}
	if resp.StatusCode() != http.StatusOK {
		t.Errorf("Expected status %d, got %d", http.StatusOK, resp.StatusCode())
	}
	if settings.Boot.BootSourceOverrideTarget != "Usb" {
		t.Errorf("Expected boot target Usb, got %s", settings.Boot.BootSourceOverrideTarget)
	}
	if settings.Boot.BootSourceOverrideEnabled != "Once" {
		t.Errorf("Expected boot override Once, got %s", settings.Boot.BootSourceOverrideEnabled)
	}
}

func testChassisInfo(t *testing.T, client *client.Client) {
	resp, chassisInfo, err := client.GetChassis(context.Background())
	if err != nil {
		t.Fatalf("Failed to get chassis info: %v", err)
	}
	if resp.StatusCode() != 200 {
		t.Errorf("Expected status 200, got %d", resp.StatusCode())
	}
	if client.IsBF4() {
		t.Errorf("Expected BF3 model")
	}
	if chassisInfo.PartNumber != "900-9D3B4-00SV-EA0" {
		t.Errorf("Expected part number 900-9D3B4-00SV-EA0, got %s", chassisInfo.PartNumber)
	}
}

func TestBF4Auth(t *testing.T) {
	// Create a BF4 mock server
	server := NewRedfishMockServer("BF-24.10", "testpassword")
	server.dpuVersion = BF4
	server.Start()
	defer server.Stop()

	// Get a client configured for BF4 (uses admin instead of root)
	client, err := server.GetClient()
	if err != nil {
		t.Fatalf("Failed to create client: %v", err)
	}

	// Test that BF4 auth works with admin user
	resp, _, err := client.GetRootService(context.Background())
	if err != nil {
		t.Fatalf("Failed to get root service with BF4 auth: %v", err)
	}
	if resp.StatusCode() != 200 {
		t.Errorf("Expected status 200 with BF4 auth, got %d", resp.StatusCode())
	}

	if !client.IsBF4() {
		t.Errorf("Expected IsBF4 to be true")
	}

	if client.UserInfo.Username != "admin" {
		t.Errorf("Expected username admin, got %s", client.UserInfo.Username)
	}

	klog.Infof("BF4 authentication test passed successfully")
}
