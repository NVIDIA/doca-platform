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
	"bytes"
	"encoding/json"
	"net/http"
	"time"

	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
)

// The BF4 UEFI password length rule the BMC enforces over Redfish: it refuses 14 and 26 characters.
const (
	bf4UEFIPasswordMinLength = 15
	bf4UEFIPasswordMaxLength = 25
)

// The BF3 UEFI password length rule (the BSP's default password policy). The BF3 BMC does not check
// it; the UEFI refuses a password that breaks it silently, at boot.
const (
	bf3UEFIPasswordMinLength = 12
	bf3UEFIPasswordMaxLength = 64
)

// bf3UEFIAccepts reports whether the BF3 UEFI accepts a new password under its own length rule. The
// mock models the UEFI here; DPF itself checks no password rules.
func bf3UEFIAccepts(password string) bool {
	return len(password) >= bf3UEFIPasswordMinLength && len(password) <= bf3UEFIPasswordMaxLength
}

// uefiPasswordState is the UEFI menu password as the UEFI and the BMC see it, modeled on how BF3 and
// BF4 BMCs behave. It is guarded by RedfishMockServer.mu.
type uefiPasswordState struct {
	// set reports whether password holds what the UEFI has. Until a change or a test sets it, the
	// factory value applies: "bluefield" on BF3 and no password on BF4.
	set      bool
	password string

	// bf3Pending is true while a BF3 change is staged in Bios/Settings, with its two values.
	bf3Pending bool
	bf3Current string
	bf3New     string
	// bf3Unsynced is true after a BMC factory reset until the UEFI next boots: until then the BF3
	// BMC lists neither the UEFI password attributes nor DateTime.
	bf3Unsynced bool
	// bf3DateTime is the BF3 Bios DateTime attribute. The UEFI updates it at every boot.
	bf3DateTime time.Time

	// bf4Staged is true while the BF4 BMC holds an accepted change that the UEFI has not booted
	// with. The BMC then treats bf4BMCPassword as current.
	bf4Staged      bool
	bf4BMCPassword string
	// bf4NeedsSync is true after a BMC factory reset until the UEFI next boots: the BF4 BMC then
	// answers "UEFI must set password first", as the BF4 documentation describes.
	bf4NeedsSync bool
	// bf4BootTime is the BF4 BootProgress.LastStateTime: when the Arm last booted. Until the first
	// boot the mock reports a date in 1970, as a BF3 BMC always does.
	bf4BootTime time.Time
	// documentedErrors makes BF4 rejections use the 400 GeneralError form the BF4 documentation
	// shows, instead of the 401 ResourceAtUriUnauthorized form a BF4 BMC answers with.
	documentedErrors bool

	// changeRequests counts the UEFI password changes the mock received: BF4 Bios.ChangePassword
	// POSTs and Bios/Settings PATCHes with UEFI password attributes.
	changeRequests int
	// failNextChange, when not 0, is the HTTP status the next UEFI password change gets, with an
	// empty body. With applyFailedChange the mock handles the change first, so the BMC took it
	// although its answer is lost; without it the change is dropped.
	failNextChange    int
	applyFailedChange bool
}

// SetUEFIPassword sets the password the UEFI holds, as if an operator had set it in the UEFI menu.
// It drops any staged change, with its values, so a later partial PATCH cannot bring them back.
func (r *RedfishMockServer) SetUEFIPassword(password string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uefi.set, r.uefi.password = true, password
	r.uefi.bf3Pending, r.uefi.bf3Current, r.uefi.bf3New = false, "", ""
	r.uefi.bf4Staged, r.uefi.bf4BMCPassword = false, ""
}

// GetUEFIPassword returns the password the UEFI holds: the one its menu accepts. A BF4 that has
// never had a password returns "".
func (r *RedfishMockServer) GetUEFIPassword() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.uefiPasswordLocked()
}

// SetUEFIPasswordDocumentedErrors makes BF4 Bios.ChangePassword reject with the 400 GeneralError
// form the BF4 documentation shows, instead of the 401 ResourceAtUriUnauthorized form a BF4 BMC
// answers with.
func (r *RedfishMockServer) SetUEFIPasswordDocumentedErrors(documented bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uefi.documentedErrors = documented
}

// FailNextUEFIPasswordChange makes the next UEFI password change, a BF4 Bios.ChangePassword or a
// Bios/Settings PATCH with UEFI password attributes, answer status with an empty body. With apply,
// the mock first handles the change as usual, as a BMC whose answer is lost does; without it, the
// change is dropped.
func (r *RedfishMockServer) FailNextUEFIPasswordChange(status int, apply bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uefi.failNextChange, r.uefi.applyFailedChange = status, apply
}

// UEFIPasswordChangeRequests returns how many UEFI password changes the mock received.
func (r *RedfishMockServer) UEFIPasswordChangeRequests() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.uefi.changeRequests
}

// takeUEFIPasswordChangeFaultLocked counts a UEFI password change and returns the failure set by
// FailNextUEFIPasswordChange for it, if any. The caller holds mu.
func (r *RedfishMockServer) takeUEFIPasswordChangeFaultLocked() (status int, apply bool) {
	r.uefi.changeRequests++
	status, apply = r.uefi.failNextChange, r.uefi.applyFailedChange
	r.uefi.failNextChange, r.uefi.applyFailedChange = 0, false
	return status, apply
}

// uefiPasswordLocked returns the password the UEFI holds. The caller holds mu.
func (r *RedfishMockServer) uefiPasswordLocked() string {
	switch {
	case r.uefi.set:
		return r.uefi.password
	case r.dpuVersion == BF3:
		return client.BF3UEFIFactoryPassword
	default:
		return ""
	}
}

// bf3DateTimeLocked returns the BF3 Bios DateTime, starting from a fixed time. The caller holds mu.
func (r *RedfishMockServer) bf3DateTimeLocked() time.Time {
	if r.uefi.bf3DateTime.IsZero() {
		r.uefi.bf3DateTime = time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	}
	return r.uefi.bf3DateTime
}

// uefiBoot is the UEFI part of an Arm boot. On BF3 the UEFI consumes a staged change and applies it
// only when its current password matches and the new one meets the UEFI's length rule; otherwise it
// refuses silently. Either way it syncs its attributes and DateTime with the BMC. On BF4 it applies
// the change the BMC accepted, and the BMC relearns the password state.
func (r *RedfishMockServer) uefiBoot() {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch r.dpuVersion {
	case BF3:
		if r.uefi.bf3Pending && r.uefi.bf3Current == r.uefiPasswordLocked() && bf3UEFIAccepts(r.uefi.bf3New) {
			r.uefi.set, r.uefi.password = true, r.uefi.bf3New
		}
		r.uefi.bf3Pending, r.uefi.bf3Current, r.uefi.bf3New = false, "", ""
		r.uefi.bf3Unsynced = false
		next := r.uefiClockLocked().UTC().Truncate(time.Second)
		if prev := r.bf3DateTimeLocked(); !next.After(prev) {
			next = prev.Add(time.Second)
		}
		r.uefi.bf3DateTime = next
	case BF4:
		if r.uefi.bf4Staged {
			r.uefi.set, r.uefi.password = true, r.uefi.bf4BMCPassword
		}
		r.uefi.bf4Staged, r.uefi.bf4BMCPassword = false, ""
		r.uefi.bf4NeedsSync = false
		next := r.uefiClockLocked().UTC()
		if !next.After(r.uefi.bf4BootTime) {
			next = r.uefi.bf4BootTime.Add(time.Millisecond)
		}
		r.uefi.bf4BootTime = next
	}
}

// ResetUEFIPasswordState applies what a BMC factory reset does to the UEFI password state, without
// the rest of the reset: the BMC drops a staged change and, until the UEFI next boots, a BF3 BMC
// lists no UEFI password attribute and a BF4 BMC answers "UEFI must set password first".
func (r *RedfishMockServer) ResetUEFIPasswordState() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uefiFactoryResetLocked()
}

// LoseStagedUEFIPassword models a BMC that loses a staged UEFI password change without a boot and
// without a factory reset, so that it keeps listing the UEFI password attributes: the UEFI keeps its
// password, and no change waits for the next boot.
func (r *RedfishMockServer) LoseStagedUEFIPassword() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uefi.bf3Pending, r.uefi.bf3Current, r.uefi.bf3New = false, "", ""
	r.uefi.bf4Staged, r.uefi.bf4BMCPassword = false, ""
}

// SetUEFIClock sets the clock that dates Arm boots in the UEFI password state: the BF3 Bios DateTime
// and the BF4 BootProgress.LastStateTime. Tests use it to put a boot after a change they staged.
func (r *RedfishMockServer) SetUEFIClock(now func() time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uefiClock = now
}

// uefiClockLocked returns the time that dates an Arm boot. The caller holds mu.
func (r *RedfishMockServer) uefiClockLocked() time.Time {
	if r.uefiClock != nil {
		return r.uefiClock()
	}
	return time.Now()
}

// BootArm models an Arm boot that does not go through Redfish, such as a reboot from the DPU OS:
// the UEFI applies a staged password change, and a BF4 BMC records the boot in BootProgress.
func (r *RedfishMockServer) BootArm() {
	r.uefiBoot()
}

// bootProgressLastStateTime returns BootProgress.LastStateTime: on BF4 the time of the Arm's last
// boot, and otherwise the 1970 date a BF3 BMC reports.
func (r *RedfishMockServer) bootProgressLastStateTime() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dpuVersion == BF4 && !r.uefi.bf4BootTime.IsZero() {
		return r.uefi.bf4BootTime.Format(time.RFC3339Nano)
	}
	return "1970-01-21T11:09:24.575484+00:00"
}

// uefiFactoryResetLocked is what a BMC factory reset does to the UEFI password state. The UEFI keeps
// its password. A BF3 BMC drops staged changes and lists no UEFI attributes until the UEFI boots; a
// BF4 BMC forgets the password state. The caller holds mu.
func (r *RedfishMockServer) uefiFactoryResetLocked() {
	r.uefi.bf3Pending, r.uefi.bf3Current, r.uefi.bf3New = false, "", ""
	r.uefi.bf3Unsynced = true
	r.uefi.bf4Staged, r.uefi.bf4BMCPassword = false, ""
	r.uefi.bf4NeedsSync = true
}

// addUEFIBiosAttributes adds the BF3 UEFI password attributes and DateTime to GET Bios. Like a BF3
// BMC, it lists the password attributes with empty values. It lists nothing after a BMC factory
// reset until the UEFI boots, and nothing on BF4, which has no UEFI password attribute.
func (r *RedfishMockServer) addUEFIBiosAttributes(attributes map[string]interface{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dpuVersion != BF3 || r.uefi.bf3Unsynced {
		return
	}
	attributes["CurrentUefiPassword"] = ""
	attributes["UefiPassword"] = ""
	attributes["DateTime"] = r.bf3DateTimeLocked().Format(time.RFC3339)
}

// handleGetBiosSettings serves GET Bios/Settings. Like a BF3 BMC, it shows a staged UEFI
// password change with both passwords in clear text.
func (r *RedfishMockServer) handleGetBiosSettings(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	attributes := map[string]interface{}{}
	if r.uefi.bf3Pending {
		attributes["CurrentUefiPassword"] = r.uefi.bf3Current
		attributes["UefiPassword"] = r.uefi.bf3New
	}
	r.mu.Unlock()
	writeJSONResponse(w, map[string]interface{}{
		"@odata.id":  req.URL.Path,
		"Attributes": attributes,
	})
}

// stageUEFIPasswordSettings handles a Bios/Settings PATCH that carries UEFI password attributes, and
// reports whether it did. Like a BF3 BMC, it accepts any string and stages the change;
// attributes merge with an earlier staged change. A BMC that lists no UEFI password attribute refuses
// them, and a value that is not a string is refused without changing the staged change.
func (r *RedfishMockServer) stageUEFIPasswordSettings(w http.ResponseWriter, body []byte) bool {
	var patch struct {
		Attributes map[string]json.RawMessage `json:"Attributes"`
	}
	if json.Unmarshal(body, &patch) != nil {
		return false
	}
	current, hasCurrent := patch.Attributes["CurrentUefiPassword"]
	newPassword, hasNew := patch.Attributes["UefiPassword"]
	if !hasCurrent && !hasNew {
		return false
	}
	var currentValue, newValue string
	badType := (hasCurrent && !decodeJSONString(current, &currentValue)) ||
		(hasNew && !decodeJSONString(newPassword, &newValue))

	r.mu.Lock()
	faultStatus, applyFault := r.takeUEFIPasswordChangeFaultLocked()
	if faultStatus != 0 && !applyFault {
		r.mu.Unlock()
		w.WriteHeader(faultStatus)
		return true
	}
	if r.dpuVersion != BF3 || r.uefi.bf3Unsynced {
		r.mu.Unlock()
		writeRedfishError(w, http.StatusBadRequest, "Base.1.18.1.PropertyUnknown",
			"The property UefiPassword is not in the list of valid properties for the resource.")
		return true
	}
	if badType {
		r.mu.Unlock()
		writeRedfishError(w, http.StatusBadRequest, "Base.1.18.1.PropertyValueTypeError",
			"The value for a UEFI password property is of a different type than the property can accept.")
		return true
	}
	if hasCurrent {
		r.uefi.bf3Current = currentValue
	}
	if hasNew {
		r.uefi.bf3New = newValue
	}
	r.uefi.bf3Pending = true
	r.mu.Unlock()

	if faultStatus != 0 {
		w.WriteHeader(faultStatus)
		return true
	}
	writeJSONResponse(w, map[string]interface{}{
		"@Message.ExtendedInfo": []map[string]interface{}{
			{
				"@odata.type":     "#Message.v1_1_1.Message",
				"Message":         "The request completed successfully.",
				"MessageId":       "Base.1.18.1.Success",
				"MessageSeverity": "OK",
				"Resolution":      "None.",
			},
		},
	})
	return true
}

// handleBiosChangePassword serves Bios.ChangePassword. On BF4 it behaves like a BF4 BMC: it checks
// the old password, the length and ASCII when it answers, but not the character classes, and it
// takes the new password as current from the 200 on. A BF4 without a password accepts "" as the old
// one. BF3 answers 500, as a BF3 BMC does, and CMX has no such action.
func (r *RedfishMockServer) handleBiosChangePassword(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.mu.RLock()
	version := r.dpuVersion
	r.mu.RUnlock()
	switch version {
	case BF4:
	case BF3:
		writeRedfishError(w, http.StatusInternalServerError, "Base.1.18.1.InternalError",
			"The request failed due to an internal service error.  The service is still operational.")
		return
	default:
		http.NotFound(w, req)
		return
	}

	var body struct {
		PasswordName string `json:"PasswordName"`
		OldPassword  string `json:"OldPassword"`
		NewPassword  string `json:"NewPassword"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		writeRedfishError(w, http.StatusBadRequest, "Base.1.18.1.MalformedJSON", "The request body submitted was malformed JSON.")
		return
	}

	// Decide under the lock, answer after it.
	r.mu.Lock()
	faultStatus, applyFault := r.takeUEFIPasswordChangeFaultLocked()
	if faultStatus != 0 && !applyFault {
		r.mu.Unlock()
		w.WriteHeader(faultStatus)
		return
	}
	current := r.uefiPasswordLocked()
	if r.uefi.bf4Staged {
		current = r.uefi.bf4BMCPassword
	}
	documented := r.uefi.documentedErrors
	var rejection string
	switch {
	case body.PasswordName != "ArmBios":
		rejection = "Can't change user other than ArmBios"
	case r.uefi.bf4NeedsSync:
		rejection = "UEFI must set password first"
	case !isPrintableASCII(body.NewPassword):
		// Refused with PropertyValueFormatError below; nothing is staged. Like any refused change,
		// it cancels a change that waits for the boot.
		r.uefi.bf4Staged, r.uefi.bf4BMCPassword = false, ""
	case body.OldPassword != current,
		len(body.NewPassword) < bf4UEFIPasswordMinLength,
		len(body.NewPassword) > bf4UEFIPasswordMaxLength:
		rejection = "change password failed"
		// A BF4 BMC that refuses a change while another one waits for the boot also cancels the
		// waiting change: the UEFI keeps its password.
		r.uefi.bf4Staged, r.uefi.bf4BMCPassword = false, ""
	default:
		r.uefi.bf4Staged, r.uefi.bf4BMCPassword = true, body.NewPassword
	}
	r.mu.Unlock()

	switch {
	case faultStatus != 0:
		w.WriteHeader(faultStatus)
	case rejection != "":
		writeBF4UEFIRejection(w, req, rejection, documented)
	case !isPrintableASCII(body.NewPassword):
		writeBF4PropertyValueFormatError(w, body.NewPassword)
	default:
		writeJSONResponse(w, map[string]interface{}{
			"@Message.ExtendedInfo": []map[string]interface{}{
				{
					"Message":         "The request completed successfully.",
					"MessageId":       "Base.1.18.1.Success",
					"MessageSeverity": "OK",
				},
			},
		})
	}
}

// writeBF4PropertyValueFormatError writes the BF4 answer to a new password with a non-ASCII
// character. Like a real BMC, the message echoes the submitted value, so clients must not pass the
// BMC's text on.
func writeBF4PropertyValueFormatError(w http.ResponseWriter, value string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	message := "The value '" + value + "' for the property NewPassword is not a format that the property can accept."
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]interface{}{
			"code":    "Base.1.18.1.PropertyValueFormatError",
			"message": message,
			"@Message.ExtendedInfo": []map[string]interface{}{{
				"MessageId":   "Base.1.18.1.PropertyValueFormatError",
				"Message":     message,
				"MessageArgs": []string{value, "NewPassword"},
			}},
		},
	})
}

// writeBF4UEFIRejection writes a BF4 Bios.ChangePassword rejection in the form a BF4 BMC answers with
// (401 ResourceAtUriUnauthorized, the reason in MessageArgs) or in the documented form (400
// GeneralError, the reason as the message).
func writeBF4UEFIRejection(w http.ResponseWriter, req *http.Request, reason string, documented bool) {
	if documented {
		writeRedfishError(w, http.StatusBadRequest, "Base.1.18.1.GeneralError", reason)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	message := "While accessing the resource at '" + req.URL.Path +
		"', the service received an authorization error '" + reason + "'."
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]interface{}{
			"code":    "Base.1.18.1.ResourceAtUriUnauthorized",
			"message": message,
			"@Message.ExtendedInfo": []map[string]interface{}{{
				"@odata.type":     "#Message.v1_1_1.Message",
				"MessageId":       "Base.1.18.1.ResourceAtUriUnauthorized",
				"Message":         message,
				"MessageArgs":     []string{req.URL.Path, reason},
				"MessageSeverity": "Critical",
				"Resolution":      "Ensure that the appropriate access is provided for the service in order for it to access the URI.",
			}},
		},
	})
}

// decodeJSONString decodes raw into s and reports whether raw is a JSON string. JSON null decodes into a
// string without an error, so it is refused here.
func decodeJSONString(raw json.RawMessage, s *string) bool {
	return !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) && json.Unmarshal(raw, s) == nil
}

// isPrintableASCII reports whether s has only ASCII characters from space to tilde.
func isPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}
