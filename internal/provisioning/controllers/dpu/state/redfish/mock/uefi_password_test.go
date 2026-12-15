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

package mock

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
)

// Mock test passwords: valid on both platforms.
const (
	testUEFIPassword1 = "Uefi-Pass-One-1"
	testUEFIPassword2 = "Uefi-Pass-Two-2"
)

// mockBMCVersion returns a BMC firmware version in the platform's own form.
func mockBMCVersion(version DpuVersion) string {
	if version == BF4 {
		return "BF4-26.10-1003"
	}
	return "BF-26.07-8"
}

// startUEFIMock starts a mock BMC of the given version and returns it with a client for it.
func startUEFIMock(t *testing.T, version DpuVersion) (*RedfishMockServer, *client.Client) {
	t.Helper()
	server := NewRedfishMockServer(mockBMCVersion(version), "testpassword")
	server.SetDpuVersion(version)
	server.Start()
	t.Cleanup(server.Stop)
	c, err := server.GetClient()
	if err != nil {
		t.Fatalf("GetClient() = %v", err)
	}
	return server, c
}

// biosUEFIAttributes returns the DateTime and whether GET Bios lists the UEFI password attribute.
func biosUEFIAttributes(t *testing.T, c *client.Client) (string, bool) {
	t.Helper()
	_, bios, err := c.GetBios(context.Background())
	if err != nil {
		t.Fatalf("GetBios() = %v", err)
	}
	return bios.Attributes.DateTime, bool(bios.Attributes.UefiPasswordListed)
}

// uefiPasswordPending reports whether the BF3 mock holds a staged change.
func uefiPasswordPending(t *testing.T, c *client.Client) bool {
	t.Helper()
	pending, err := c.BF3UEFIPasswordPending(context.Background())
	if err != nil {
		t.Fatalf("BF3UEFIPasswordPending() = %v", err)
	}
	return pending
}

// rawChangePassword posts a Bios.ChangePassword body directly, bypassing the client's own checks,
// and returns the HTTP status and the error code.
func rawChangePassword(t *testing.T, c *client.Client, systemID, oldPassword, newPassword string) (int, string) {
	t.Helper()
	resp, err := c.R().SetBody(map[string]string{
		"PasswordName": "ArmBios",
		"OldPassword":  oldPassword,
		"NewPassword":  newPassword,
	}).Post("/redfish/v1/Systems/" + systemID + "/Bios/Actions/Bios.ChangePassword")
	if err != nil {
		t.Fatalf("POST Bios.ChangePassword: %v", err)
	}
	var body client.RedfishError
	_ = json.Unmarshal(resp.Body(), &body)
	return resp.StatusCode(), body.Error.Code
}

// TestUEFIPasswordBF3 checks the BF3 model: a staged change shows in clear text, survives a BMC
// restart, and is applied at the next Arm boot only when the current password matches. Either way
// the boot consumes it and moves DateTime.
func TestUEFIPasswordBF3(t *testing.T) {
	ctx := context.Background()
	server, c := startUEFIMock(t, BF3)

	if got := server.GetUEFIPassword(); got != client.BF3UEFIFactoryPassword {
		t.Fatalf("factory UEFI password = %q, want %q", got, client.BF3UEFIFactoryPassword)
	}
	dateTime, listed := biosUEFIAttributes(t, c)
	if !listed || dateTime == "" {
		t.Fatalf("GET Bios lists UefiPassword %v with DateTime %q, want both", listed, dateTime)
	}

	if err := c.StageBF3UEFIPassword(ctx, client.BF3UEFIFactoryPassword, testUEFIPassword1); err != nil {
		t.Fatalf("StageBF3UEFIPassword() = %v", err)
	}
	if !uefiPasswordPending(t, c) {
		t.Fatal("no pending change after staging")
	}
	resp, err := c.R().Get("/redfish/v1/Systems/Bluefield/Bios/Settings")
	if err != nil || !strings.Contains(resp.String(), testUEFIPassword1) {
		t.Fatalf("GET Bios/Settings does not show the staged password in clear text: %v", err)
	}

	// A BMC restart keeps the staged change.
	if _, _, err := c.ResetBMC(ctx); err != nil {
		t.Fatalf("ResetBMC() = %v", err)
	}
	if !uefiPasswordPending(t, c) {
		t.Fatal("a BMC restart dropped the staged change")
	}

	if _, err := c.ForceRestartDPUArm(ctx); err != nil {
		t.Fatalf("ForceRestartDPUArm() = %v", err)
	}
	if got := server.GetUEFIPassword(); got != testUEFIPassword1 {
		t.Fatalf("UEFI password after the boot = %q, want the staged one", got)
	}
	if uefiPasswordPending(t, c) {
		t.Fatal("the boot did not consume the staged change")
	}
	applied, _ := biosUEFIAttributes(t, c)
	if applied == dateTime {
		t.Fatal("DateTime did not change at the boot")
	}

	// A wrong current password is refused silently: consumed, not applied.
	if err := c.StageBF3UEFIPassword(ctx, "Wrong-Current-1", testUEFIPassword2); err != nil {
		t.Fatalf("StageBF3UEFIPassword() = %v", err)
	}
	if _, err := c.GracefulRestartDPUArm(ctx); err != nil {
		t.Fatalf("GracefulRestartDPUArm() = %v", err)
	}
	if got := server.GetUEFIPassword(); got != testUEFIPassword1 {
		t.Fatalf("UEFI password after a refused change = %q, want the previous one", got)
	}
	if uefiPasswordPending(t, c) {
		t.Fatal("the boot did not consume the refused change")
	}
	refused, _ := biosUEFIAttributes(t, c)
	if refused == applied {
		t.Fatal("DateTime did not change at the boot that refused the change")
	}

	// A new password that breaks the UEFI's length rule is refused silently too: the client sends it,
	// because DPF does not check passwords, and the UEFI consumes it without applying it.
	if err := c.StageBF3UEFIPassword(ctx, testUEFIPassword1, "short"); err != nil {
		t.Fatalf("StageBF3UEFIPassword() = %v", err)
	}
	if _, err := c.ForceRestartDPUArm(ctx); err != nil {
		t.Fatalf("ForceRestartDPUArm() = %v", err)
	}
	if got := server.GetUEFIPassword(); got != testUEFIPassword1 {
		t.Fatalf("UEFI password after a too-short change = %q, want the previous one", got)
	}
	if uefiPasswordPending(t, c) {
		t.Fatal("the boot did not consume the too-short change")
	}

	// A SoC reset reboots the Arm too, so it applies a staged change.
	if err := c.StageBF3UEFIPassword(ctx, testUEFIPassword1, testUEFIPassword2); err != nil {
		t.Fatalf("StageBF3UEFIPassword() = %v", err)
	}
	if _, err := c.ForceResetSOC(ctx); err != nil {
		t.Fatalf("ForceResetSOC() = %v", err)
	}
	if got := server.GetUEFIPassword(); got != testUEFIPassword2 {
		t.Fatalf("UEFI password after a SoC reset = %q, want the staged one", got)
	}

	// BF3's own Bios.ChangePassword is not usable.
	if status, _ := rawChangePassword(t, c, "Bluefield", testUEFIPassword1, testUEFIPassword2); status != http.StatusInternalServerError {
		t.Fatalf("BF3 Bios.ChangePassword = HTTP %d, want 500", status)
	}
}

// rawStageSettings PATCHes Bios/Settings with attributes directly, bypassing the client, and returns
// the HTTP status and the error code.
func rawStageSettings(t *testing.T, c *client.Client, attributes map[string]any) (int, string) {
	t.Helper()
	resp, err := c.R().SetBody(map[string]any{"Attributes": attributes}).
		Patch("/redfish/v1/Systems/Bluefield/Bios/Settings")
	if err != nil {
		t.Fatalf("PATCH Bios/Settings: %v", err)
	}
	var body client.RedfishError
	_ = json.Unmarshal(resp.Body(), &body)
	return resp.StatusCode(), body.Error.Code
}

// TestUEFIPasswordBF3StagedValues checks that setting the UEFI password drops a staged change with its
// values, so that a later partial PATCH cannot bring them back, and that a PATCH with a value that is
// not a string is refused without changing the staged change.
func TestUEFIPasswordBF3StagedValues(t *testing.T) {
	ctx := context.Background()
	server, c := startUEFIMock(t, BF3)

	if err := c.StageBF3UEFIPassword(ctx, client.BF3UEFIFactoryPassword, testUEFIPassword1); err != nil {
		t.Fatalf("StageBF3UEFIPassword() = %v", err)
	}
	server.SetUEFIPassword(testUEFIPassword2)
	if status, code := rawStageSettings(t, c, map[string]any{"CurrentUefiPassword": testUEFIPassword2}); status != http.StatusOK {
		t.Fatalf("partial PATCH = HTTP %d %s, want 200", status, code)
	}
	if _, err := c.ForceRestartDPUArm(ctx); err != nil {
		t.Fatalf("ForceRestartDPUArm() = %v", err)
	}
	if got := server.GetUEFIPassword(); got != testUEFIPassword2 {
		t.Fatalf("UEFI password = %q, want %q: the dropped change came back", got, testUEFIPassword2)
	}

	if err := c.StageBF3UEFIPassword(ctx, testUEFIPassword2, testUEFIPassword1); err != nil {
		t.Fatalf("StageBF3UEFIPassword() = %v", err)
	}
	for _, attributes := range []map[string]any{
		{"UefiPassword": 12345},
		{"UefiPassword": nil},
		{"CurrentUefiPassword": "Other-Current-1", "UefiPassword": true},
	} {
		status, code := rawStageSettings(t, c, attributes)
		if status != http.StatusBadRequest || !strings.HasSuffix(code, ".PropertyValueTypeError") {
			t.Fatalf("PATCH %v = HTTP %d %s, want 400 PropertyValueTypeError", attributes, status, code)
		}
	}
	if _, err := c.ForceRestartDPUArm(ctx); err != nil {
		t.Fatalf("ForceRestartDPUArm() = %v", err)
	}
	if got := server.GetUEFIPassword(); got != testUEFIPassword1 {
		t.Fatalf("UEFI password = %q, want %q: a refused PATCH changed the staged change", got, testUEFIPassword1)
	}
}

// TestUEFIPasswordBF3FactoryReset checks that a BMC factory reset keeps the UEFI password, drops a
// staged change, and hides the UEFI attributes until the UEFI boots.
func TestUEFIPasswordBF3FactoryReset(t *testing.T) {
	ctx := context.Background()
	server, c := startUEFIMock(t, BF3)
	server.SetUEFIPassword(testUEFIPassword1)
	if err := c.StageBF3UEFIPassword(ctx, testUEFIPassword1, testUEFIPassword2); err != nil {
		t.Fatalf("StageBF3UEFIPassword() = %v", err)
	}

	if _, _, err := c.FactoryResetBMC(ctx); err != nil {
		t.Fatalf("FactoryResetBMC() = %v", err)
	}
	server.SetPasswordChangeRequired(false)

	if dateTime, listed := biosUEFIAttributes(t, c); listed || dateTime != "" {
		t.Fatalf("GET Bios lists UefiPassword %v with DateTime %q after a factory reset, want neither", listed, dateTime)
	}
	if uefiPasswordPending(t, c) {
		t.Fatal("a factory reset kept the staged change")
	}
	err := c.StageBF3UEFIPassword(ctx, testUEFIPassword1, testUEFIPassword2)
	var uefiErr *client.UEFIPasswordError
	if !errors.Is(err, client.ErrUEFIPasswordNeedsSync) || !errors.As(err, &uefiErr) || uefiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("StageBF3UEFIPassword() before the UEFI synced = %v, want ErrUEFIPasswordNeedsSync with HTTP 400", err)
	}

	if _, err := c.ForceRestartDPUArm(ctx); err != nil {
		t.Fatalf("ForceRestartDPUArm() = %v", err)
	}
	if _, listed := biosUEFIAttributes(t, c); !listed {
		t.Fatal("GET Bios does not list UefiPassword after the UEFI booted")
	}
	if got := server.GetUEFIPassword(); got != testUEFIPassword1 {
		t.Fatalf("UEFI password after a factory reset = %q, want it kept", got)
	}
}

// TestUEFIPasswordBF4 checks the BF4 model: a first password from "", the BMC taking the new
// password as current at the 200, the UEFI applying it at the next Arm boot, and the BMC's own checks.
func TestUEFIPasswordBF4(t *testing.T) {
	ctx := context.Background()
	server, c := startUEFIMock(t, BF4)
	if !c.IsBF4() {
		t.Fatal("the mock client is not BF4")
	}

	if err := c.ChangeBF4UEFIPassword(ctx, "", testUEFIPassword1); err != nil {
		t.Fatalf("ChangeBF4UEFIPassword() first password = %v", err)
	}
	if got := server.GetUEFIPassword(); got != "" {
		t.Fatalf("UEFI password before the boot = %q, want none", got)
	}
	// The BMC already treats the new password as current: the same change again is rejected, and
	// that refusal cancels the waiting change, so the boot leaves the UEFI as it was.
	if err := c.ChangeBF4UEFIPassword(ctx, "", testUEFIPassword1); !errors.Is(err, client.ErrUEFIPasswordRejected) {
		t.Fatalf("resending the change = %v, want ErrUEFIPasswordRejected", err)
	}
	if _, err := c.ChassisReset(ctx); err != nil {
		t.Fatalf("ChassisReset() = %v", err)
	}
	if got := server.GetUEFIPassword(); got != "" {
		t.Fatalf("UEFI password after a refused resend and the boot = %q, want none: the refusal cancels the waiting change", got)
	}

	// A second change that gives the waiting password as the old one is accepted, and the boot
	// applies the latest.
	if err := c.ChangeBF4UEFIPassword(ctx, "", testUEFIPassword2); err != nil {
		t.Fatalf("ChangeBF4UEFIPassword() first change = %v", err)
	}
	if err := c.ChangeBF4UEFIPassword(ctx, testUEFIPassword2, testUEFIPassword1); err != nil {
		t.Fatalf("ChangeBF4UEFIPassword() second change while the first waits = %v", err)
	}
	if _, err := c.ChassisReset(ctx); err != nil {
		t.Fatalf("ChassisReset() = %v", err)
	}
	if got := server.GetUEFIPassword(); got != testUEFIPassword1 {
		t.Fatalf("UEFI password after the boot = %q, want the latest change", got)
	}
	if err := c.ChangeBF4UEFIPassword(ctx, testUEFIPassword1, testUEFIPassword2); err != nil {
		t.Fatalf("ChangeBF4UEFIPassword() rotation = %v", err)
	}

	// The documented form of the same rejection.
	server.SetUEFIPasswordDocumentedErrors(true)
	err := c.ChangeBF4UEFIPassword(ctx, testUEFIPassword1, testUEFIPassword1)
	var uefiErr *client.UEFIPasswordError
	if !errors.Is(err, client.ErrUEFIPasswordRejected) || !errors.As(err, &uefiErr) || uefiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("documented rejection = %v, want ErrUEFIPasswordRejected with HTTP 400", err)
	}
	server.SetUEFIPasswordDocumentedErrors(false)

	// What the BMC checks at once, past the client's own checks: length and ASCII, not the classes.
	// The refusal above canceled the waiting change, so the UEFI's password is current again.
	if status, code := rawChangePassword(t, c, "BlueField_0", testUEFIPassword1, strings.Repeat("A", 26)); status != http.StatusUnauthorized ||
		!strings.HasSuffix(code, ".ResourceAtUriUnauthorized") {
		t.Fatalf("26 characters = HTTP %d %s, want 401 ResourceAtUriUnauthorized", status, code)
	}
	if status, code := rawChangePassword(t, c, "BlueField_0", testUEFIPassword1, "Uefi-Pass-Thrée3"); status != http.StatusBadRequest ||
		!strings.HasSuffix(code, ".PropertyValueFormatError") {
		t.Fatalf("non-ASCII = HTTP %d %s, want 400 PropertyValueFormatError", status, code)
	}
	if status, _ := rawChangePassword(t, c, "BlueField_0", testUEFIPassword1, strings.Repeat("a", 16)); status != http.StatusOK {
		t.Fatalf("16 lowercase characters = HTTP %d, want 200: Redfish does not enforce the classes", status)
	}
}

// TestUEFIPasswordBF4FactoryReset checks that after a BMC factory reset the BF4 BMC answers "UEFI
// must set password first" until the UEFI boots, and then accepts the UEFI's own password as current.
func TestUEFIPasswordBF4FactoryReset(t *testing.T) {
	ctx := context.Background()
	server, c := startUEFIMock(t, BF4)
	server.SetUEFIPassword(testUEFIPassword1)

	if _, _, err := c.FactoryResetBMC(ctx); err != nil {
		t.Fatalf("FactoryResetBMC() = %v", err)
	}
	server.SetPasswordChangeRequired(false)

	if err := c.ChangeBF4UEFIPassword(ctx, testUEFIPassword1, testUEFIPassword2); !errors.Is(err, client.ErrUEFIPasswordNeedsSync) {
		t.Fatalf("ChangeBF4UEFIPassword() after a factory reset = %v, want ErrUEFIPasswordNeedsSync", err)
	}
	if _, err := c.ChassisReset(ctx); err != nil {
		t.Fatalf("ChassisReset() = %v", err)
	}
	if err := c.ChangeBF4UEFIPassword(ctx, testUEFIPassword1, testUEFIPassword2); err != nil {
		t.Fatalf("ChangeBF4UEFIPassword() after the sync boot = %v", err)
	}
}

// TestUEFIPasswordCMX checks that a CMX mock has no Bios.ChangePassword action.
func TestUEFIPasswordCMX(t *testing.T) {
	server := NewRedfishMockServer(mockBMCVersion(CMX), "testpassword")
	server.SetDpuVersion(CMX)
	server.Start()
	t.Cleanup(server.Stop)
	c, err := server.GetClient()
	if err != nil {
		t.Fatalf("GetClient() = %v", err)
	}
	if status, _ := rawChangePassword(t, c, "BlueField_0", "", testUEFIPassword1); status != http.StatusNotFound {
		t.Fatalf("CMX Bios.ChangePassword = HTTP %d, want 404", status)
	}
}

// TestUEFIPasswordChangeFaults checks FailNextUEFIPasswordChange and UEFIPasswordChangeRequests: the
// next change answers the status with an empty body, the BMC takes it only with apply, and the
// change after it is handled as usual.
func TestUEFIPasswordChangeFaults(t *testing.T) {
	ctx := context.Background()

	t.Run("BF4", func(t *testing.T) {
		server, c := startUEFIMock(t, BF4)

		// Dropped: the BMC did not take the change, so the same change succeeds afterwards.
		server.FailNextUEFIPasswordChange(http.StatusInternalServerError, false)
		if err := c.ChangeBF4UEFIPassword(ctx, "", testUEFIPassword1); !errors.Is(err, client.ErrUEFIPasswordOutcomeUnknown) {
			t.Fatalf("dropped change = %v, want ErrUEFIPasswordOutcomeUnknown", err)
		}
		if err := c.ChangeBF4UEFIPassword(ctx, "", testUEFIPassword1); err != nil {
			t.Fatalf("the change after a dropped one = %v, want success", err)
		}

		// Taken: the BMC treats the new password as current although its answer is lost, so the
		// same change again is rejected, and that refusal cancels the waiting changes.
		server.FailNextUEFIPasswordChange(http.StatusInternalServerError, true)
		if err := c.ChangeBF4UEFIPassword(ctx, testUEFIPassword1, testUEFIPassword2); !errors.Is(err, client.ErrUEFIPasswordOutcomeUnknown) {
			t.Fatalf("taken change = %v, want ErrUEFIPasswordOutcomeUnknown", err)
		}
		if err := c.ChangeBF4UEFIPassword(ctx, testUEFIPassword1, testUEFIPassword2); !errors.Is(err, client.ErrUEFIPasswordRejected) {
			t.Fatalf("resending a taken change = %v, want ErrUEFIPasswordRejected", err)
		}
		if _, err := c.ChassisReset(ctx); err != nil {
			t.Fatalf("ChassisReset() = %v", err)
		}
		if got := server.GetUEFIPassword(); got != "" {
			t.Fatalf("UEFI password after the boot = %q, want none: the refused resend cancels the waiting changes", got)
		}
		if got := server.UEFIPasswordChangeRequests(); got != 4 {
			t.Fatalf("UEFIPasswordChangeRequests() = %d, want 4", got)
		}
	})

	t.Run("BF3", func(t *testing.T) {
		server, c := startUEFIMock(t, BF3)

		server.FailNextUEFIPasswordChange(http.StatusTooManyRequests, false)
		if err := c.StageBF3UEFIPassword(ctx, client.BF3UEFIFactoryPassword, testUEFIPassword1); !errors.Is(err, client.ErrUEFIPasswordNotSent) {
			t.Fatalf("dropped change = %v, want ErrUEFIPasswordNotSent", err)
		}
		if uefiPasswordPending(t, c) {
			t.Fatal("a dropped change is pending")
		}

		server.FailNextUEFIPasswordChange(http.StatusInternalServerError, true)
		if err := c.StageBF3UEFIPassword(ctx, client.BF3UEFIFactoryPassword, testUEFIPassword1); !errors.Is(err, client.ErrUEFIPasswordOutcomeUnknown) {
			t.Fatalf("taken change = %v, want ErrUEFIPasswordOutcomeUnknown", err)
		}
		if !uefiPasswordPending(t, c) {
			t.Fatal("a taken change is not pending")
		}
		if got := server.UEFIPasswordChangeRequests(); got != 2 {
			t.Fatalf("UEFIPasswordChangeRequests() = %d, want 2", got)
		}
	})
}
