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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-resty/resty/v2"
)

// BF3UEFIFactoryPassword is the UEFI menu password a BlueField-3 ships with. A BlueField-4 ships
// with no UEFI menu password at all.
const BF3UEFIFactoryPassword = "bluefield"

// uefiPasswordChangeTimeout bounds a UEFI password change, including the System ID lookup. An
// earlier deadline of the caller's context still applies.
const uefiPasswordChangeTimeout = 30 * time.Second

// The UEFI password error classes. Every error that StageBF3UEFIPassword and ChangeBF4UEFIPassword return
// wraps exactly one of them, except a credential failure, which is a *RequestError as for any other
// client call. ErrUEFIPasswordNotSent wraps the error of the System ID lookup, so a credential
// failure of that lookup matches both it and HasHTTPStatus. Callers branch with errors.Is.
//
// DPF does not check UEFI passwords against the platform's rules. It sends them as given, refuses
// only an empty new one, and leaves the rules to the BMC and the UEFI.
var (
	// ErrUEFIPasswordEmpty means the new password is empty. In the UEFI menu an empty password
	// clears the password, so it is never sent.
	ErrUEFIPasswordEmpty = errors.New("the new UEFI password is empty")
	// ErrUEFIPasswordNotSent means the BMC did not take the change, so sending it again is safe. No
	// request left DPF because the System ID lookup failed, the context was already done, the
	// connection, the proxy connection or the name lookup failed, DPF refused the BMC's certificate in
	// the TLS handshake, or the transport failed in any other way before it wrote the request, as when
	// the handshake timed out. Or the BMC answered 408 Request Timeout or 429 Too Many Requests, which it
	// sends without processing the request, even when the rest of its answer was lost. The error wraps
	// the cause, so HasHTTPStatus still reports a credential failure of the lookup.
	ErrUEFIPasswordNotSent = errors.New("the UEFI password change was not sent")
	// ErrUEFIPasswordRejected means the BMC refused the change (BF4). The most likely cause is a
	// resend after a lost answer: from its 200 on, the BMC treats the new password as current, so the
	// same change sent again carries a wrong current password. Otherwise the current password is
	// wrong because the UEFI holds one DPF does not know, or the new password breaks the BMC's rules
	// (length, ASCII). The BMC answers all of these alike, so they cannot be told apart.
	ErrUEFIPasswordRejected = errors.New("the BMC refused the current or the new UEFI password")
	// ErrUEFIPasswordNeedsSync means the BMC has no UEFI password state yet, as after a BMC factory
	// reset, and accepts a change only after the UEFI boots once. A BF4 BMC says "UEFI must set
	// password first". A BF3 BMC answers 400 PropertyUnknown, because it lists no UEFI password
	// attribute yet; a BMC firmware without the attribute answers the same, so if the answer stays
	// after a UEFI boot, the firmware has no such attribute.
	ErrUEFIPasswordNeedsSync = errors.New("the BMC needs a UEFI boot before it accepts a UEFI password change")
	// ErrUEFIPasswordUnsupported means the platform or the BMC firmware cannot change the UEFI
	// password over Redfish.
	ErrUEFIPasswordUnsupported = errors.New("the UEFI password cannot be changed over Redfish on this BMC")
	// ErrUEFIPasswordChangeFailed is any other refusal, and a redirect: the client does not follow
	// it, so the BMC did not process the change at the address it was sent to.
	ErrUEFIPasswordChangeFailed = errors.New("the BMC refused the UEFI password change")
	// ErrUEFIPasswordOutcomeUnknown means no answer settles the change: the transport failed after the
	// connection was set up, or the deadline passed after the request was handed to it, so it may have
	// reached the BMC, or the BMC answered with a 5xx, or with a 2xx other than 200 and 204, such as
	// 202 Accepted. The BMC may have accepted the change. A BF4 BMC refuses the same change sent again
	// once it accepted it, so a caller must not resend it as it is.
	ErrUEFIPasswordOutcomeUnknown = errors.New("the outcome of the UEFI password change is unknown")
)

// UEFIPasswordError is a classified UEFI password error. It carries what is safe to log: the class,
// the HTTP status and the Redfish error code. It never carries the BMC's message text, which can
// echo a submitted value.
type UEFIPasswordError struct {
	// Reason is one of the ErrUEFIPassword… sentinels.
	Reason error
	// StatusCode is the HTTP status of the BMC's answer, or 0 when no request was sent.
	StatusCode int
	// Code is the Redfish error.code of the BMC's answer, when it had one.
	Code string
}

// Error describes the error with its HTTP status and Redfish error code.
func (e *UEFIPasswordError) Error() string {
	reason := "the UEFI password change failed"
	if e.Reason != nil {
		reason = e.Reason.Error()
	}
	switch {
	case e.StatusCode == 0:
		return reason
	case e.Code == "":
		return fmt.Sprintf("%s (HTTP %d)", reason, e.StatusCode)
	default:
		return fmt.Sprintf("%s (HTTP %d, %s)", reason, e.StatusCode, e.Code)
	}
}

// Unwrap returns the class, so errors.Is matches the sentinel.
func (e *UEFIPasswordError) Unwrap() error { return e.Reason }

// AttributePresence records whether a JSON attribute is present and not null. It discards the
// attribute's value without storing it, so it can mark attributes whose values are secrets.
type AttributePresence bool

// UnmarshalJSON marks the attribute present unless it is null, and discards its value.
func (p *AttributePresence) UnmarshalJSON(data []byte) error {
	*p = AttributePresence(string(data) != "null")
	return nil
}

// checkUEFIPasswordChange refuses a change before any request: on a platform the call does not
// support, or with an empty new password, which in the UEFI menu would clear the password. Every
// other value is sent as given.
func checkUEFIPasswordChange(supported bool, newPassword string) error {
	if !supported {
		return &UEFIPasswordError{Reason: ErrUEFIPasswordUnsupported}
	}
	if newPassword == "" {
		return &UEFIPasswordError{Reason: ErrUEFIPasswordEmpty}
	}
	return nil
}

// uefiPasswordChange is one UEFI password change request, and how its platform classifies a 4xx
// answer.
type uefiPasswordChange struct {
	method  string
	pathKey string
	body    any
	// classify returns the class of a 4xx answer other than 404, 405, 408 and 429, or nil when the
	// answer is a 401 or 403 that is not about the UEFI password.
	classify func(*resty.Response) error
}

// changeClient returns the client UEFI password changes are sent with: newNoRedirectClient with the
// main client's transport, and so its connections, certificate and credentials. It follows no
// redirect, because a 307 or 308 would send both passwords again, to wherever the BMC points. Reads
// have their own no-redirect client, which bounds its connections.
func (c *Client) changeClient() *resty.Client {
	c.changeOnce.Do(func() {
		c.changer = c.newNoRedirectClient(nil)
	})
	return c.changer
}

// sendUEFIPasswordChange sends change with changeClient and classifies the answer. The request body
// holds passwords and a BMC's answer can echo one, so neither leaves this function: the caller gets
// only an error.
//
// A 404 means the BMC did not process the change. withSystemID then sends it once more with a fresh
// System ID when the one it used came from the memoized IDs, which a BMC firmware update can leave
// stale. A 404 for a fresh ID means unsupported.
func (c *Client) sendUEFIPasswordChange(ctx context.Context, change uefiPasswordChange) error {
	ctx, cancel := context.WithTimeout(ctx, uefiPasswordChangeTimeout)
	defer cancel()
	attempted, err := c.withSystemID(ctx, func(systemID string) (bool, error) {
		return c.sendUEFIPasswordChangeTo(ctx, change, systemID)
	})
	if !attempted {
		return fmt.Errorf("%w: %w", ErrUEFIPasswordNotSent, err)
	}
	return err
}

// sendUEFIPasswordChangeTo sends change once, for systemID, and classifies the answer. notFound reports
// a 404, for withSystemID.
func (c *Client) sendUEFIPasswordChangeTo(ctx context.Context, change uefiPasswordChange, systemID string) (bool, error) {
	// A context that is already done would fail the change inside the transport, where that reads as
	// an unknown outcome. Checked here, before the request is handed over, it was not sent.
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("%w: %w", ErrUEFIPasswordNotSent, uefiPasswordRequestError(change.method, nil, err))
	}
	// Whether the transport wrote the request decides what a failure without an answer means: a
	// request it never wrote did not leave DPF, whatever failed before: the dial or the proxy
	// connection, the name lookup, or a TLS handshake that rejected the BMC's certificate (by Go's
	// verification or by DPF's own against the DPF CA) or timed out. Any failure after the write can
	// come after the BMC read the request, so its outcome is unknown.
	var written atomic.Bool
	trace := &httptrace.ClientTrace{WroteHeaders: func() { written.Store(true) }}
	resp, err := c.changeClient().R().SetContext(httptrace.WithClientTrace(ctx, trace)).
		SetHeader("Content-Type", "application/json").
		SetBody(change.body).
		SetPathParam("SYSTEM_ID", systemID).
		Execute(change.method, RedfishAPIs.Path(change.pathKey))
	if err != nil {
		// The BMC can answer and then lose the rest of its answer. A status it sends before processing
		// a request still counts, and a 401 still drops idle connections, as below.
		answered := resp != nil && resp.RawResponse != nil
		if answered {
			switch status := resp.StatusCode(); {
			case notProcessed(status):
				return false, newUEFIPasswordError(resp, ErrUEFIPasswordNotSent)
			case status == http.StatusNotFound:
				// The BMC did not process the change, so withSystemID may retry it, as for a whole 404.
				return true, newUEFIPasswordError(resp, ErrUEFIPasswordUnsupported)
			case status == http.StatusUnauthorized:
				c.CloseIdleConnections()
			}
		}
		class := ErrUEFIPasswordOutcomeUnknown
		if !answered && !written.Load() {
			class = ErrUEFIPasswordNotSent
		}
		return false, fmt.Errorf("%w: %w", class, uefiPasswordRequestError(change.method, resp, withCtxErr(ctx, err)))
	}
	switch status := resp.StatusCode(); {
	case PasswordChangeAccepted(resp):
		return false, nil
	case status < http.StatusMultipleChoices:
		// Another 2xx, such as 202 Accepted: the BMC took the request, and may have made the change.
		return false, newUEFIPasswordError(resp, ErrUEFIPasswordOutcomeUnknown)
	case status < http.StatusBadRequest:
		// A redirect, which is not followed: the BMC did not process the change here. Sending it again
		// later is safe even if it did: a BF4 BMC refuses the resend and cancels the change, which
		// leaves the UEFI and DPF's record on the previous password.
		return false, newUEFIPasswordError(resp, ErrUEFIPasswordChangeFailed)
	case status == http.StatusNotFound:
		return true, newUEFIPasswordError(resp, ErrUEFIPasswordUnsupported)
	case status == http.StatusMethodNotAllowed:
		return false, newUEFIPasswordError(resp, ErrUEFIPasswordUnsupported)
	case notProcessed(status):
		return false, newUEFIPasswordError(resp, ErrUEFIPasswordNotSent)
	case status >= http.StatusInternalServerError:
		return false, newUEFIPasswordError(resp, ErrUEFIPasswordOutcomeUnknown)
	}
	reason := change.classify(resp)
	if reason == nil {
		// The BMC refused DPF's credentials or certificate. Like read, drop idle connections after a
		// 401: the BMC decides the mTLS identity at the handshake.
		if resp.StatusCode() == http.StatusUnauthorized {
			c.CloseIdleConnections()
		}
		return false, uefiPasswordRequestError(change.method, resp, nil)
	}
	return false, newUEFIPasswordError(resp, reason)
}

// notProcessed reports whether a BMC sends status before it processes a request, so that the change
// can be sent again: 408 Request Timeout and 429 Too Many Requests.
func notProcessed(status int) bool {
	return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests
}

// bf3UEFIPasswordStage is the BF3 Bios/Settings PATCH that stages a UEFI password change.
type bf3UEFIPasswordStage struct {
	Attributes bf3UEFIPasswordAttributes `json:"Attributes"`
}

// bf3UEFIPasswordAttributes are the pending BIOS attributes of a BF3 UEFI password change.
type bf3UEFIPasswordAttributes struct {
	CurrentUefiPassword string `json:"CurrentUefiPassword"`
	UefiPassword        string `json:"UefiPassword"`
}

// biosPendingUEFIPassword is the part of a BF3 Bios/Settings resource that BF3UEFIPasswordPending reads.
type biosPendingUEFIPassword struct {
	Attributes biosPendingUEFIPasswordAttributes `json:"Attributes"`
}

// biosPendingUEFIPasswordAttributes records whether the pending settings list the UEFI password.
type biosPendingUEFIPasswordAttributes struct {
	UefiPassword AttributePresence `json:"UefiPassword"`
}

// StageBF3UEFIPassword stages a UEFI menu password change on a BlueField-3 BMC: it PATCHes the pending
// BIOS settings with the current and the new password. current may be empty, for a UEFI that has no
// password. An empty new password is refused, because it would clear the password.
//
// The BMC answers before the UEFI has seen the change. The UEFI applies it at its next boot, or
// refuses it silently when current is wrong or the new password breaks the UEFI's rules; either way
// the boot consumes the pending entry. The BF3 BMC checks nothing, so DPF cannot tell a refusal from
// a success. Until that boot the pending settings hold both passwords in clear text.
//
// The passwords travel only in the request body, which is never logged, traced or returned. A nil
// error means the BMC accepted the change. Otherwise branch with errors.Is:
//   - ErrUEFIPasswordEmpty, or ErrUEFIPasswordUnsupported as a *UEFIPasswordError without an HTTP
//     status: the call was refused before any request;
//   - ErrUEFIPasswordNotSent: the change was not sent, because the System ID lookup failed, the
//     context was already done or the connection failed, or the BMC answered 408 or 429 without
//     processing it. Sending it again is safe;
//   - ErrUEFIPasswordNeedsSync, ErrUEFIPasswordUnsupported or ErrUEFIPasswordChangeFailed, as a
//     *UEFIPasswordError with the HTTP status: the BMC refused the change;
//   - ErrUEFIPasswordOutcomeUnknown: the change may have reached the BMC, and the BMC may have
//     accepted it.
//
// The BF3 BMC checks no UEFI password, so a 401 or 403 is a *RequestError, as for any other client
// call: the BMC refused DPF's credentials or certificate. HasHTTPStatus matches it.
func (c *Client) StageBF3UEFIPassword(ctx context.Context, current, newPassword string) error {
	if err := checkUEFIPasswordChange(c.isBF3(), newPassword); err != nil {
		return err
	}
	return c.sendUEFIPasswordChange(ctx, uefiPasswordChange{
		method:  http.MethodPatch,
		pathKey: "APISetBiosSettings",
		body: bf3UEFIPasswordStage{
			Attributes: bf3UEFIPasswordAttributes{
				CurrentUefiPassword: current,
				UefiPassword:        newPassword,
			},
		},
		classify: classifyBF3UEFIPasswordAnswer,
	})
}

// BF3UEFIPasswordPending reports whether a BlueField-3 BMC still holds a staged UEFI password change,
// that is, whether its pending BIOS settings list UefiPassword. Only the presence is read: the
// pending values are the current and the new password in clear text, and they are neither returned,
// logged nor traced. With nothing staged, a BF3 BMC lists no attribute at all.
//
// It returns ErrUEFIPasswordUnsupported on another platform, without a request, and when the BMC has
// no pending BIOS settings: a 404 for a fresh System ID, or a 405. A 404 for a memoized System ID
// drops it and reads once more with a fresh one. Any other error is the System ID lookup's or the
// read's own.
func (c *Client) BF3UEFIPasswordPending(ctx context.Context) (bool, error) {
	if !c.isBF3() {
		return false, &UEFIPasswordError{Reason: ErrUEFIPasswordUnsupported}
	}
	ctx, cancel := ReadContext(ctx)
	defer cancel()
	var pending bool
	_, err := c.withSystemID(ctx, func(systemID string) (bool, error) {
		resp, settings, err := read[biosPendingUEFIPassword](ctx, c, RedfishAPIs.Path("APISetBiosSettings"),
			map[string]string{"SYSTEM_ID": systemID})
		// The retry decision uses the received status even when the body was then cut off.
		var requestErr *RequestError
		switch {
		case err == nil:
			pending = bool(settings.Attributes.UefiPassword)
			return false, nil
		case errors.As(err, &requestErr) && requestErr.StatusCode == http.StatusNotFound:
			return true, newUEFIPasswordError(resp, ErrUEFIPasswordUnsupported)
		case HasHTTPStatus(err, http.StatusMethodNotAllowed):
			return false, newUEFIPasswordError(resp, ErrUEFIPasswordUnsupported)
		default:
			return false, err
		}
	})
	return pending, err
}

// classifyBF3UEFIPasswordAnswer classifies a BF3 Bios/Settings 4xx answer. The BF3 BMC checks no
// UEFI password, so a 401 or 403 is never about one. Until the UEFI's first boot after a BMC factory
// reset, the BMC lists no UEFI password attribute and answers 400 PropertyUnknown.
func classifyBF3UEFIPasswordAnswer(resp *resty.Response) error {
	switch status := resp.StatusCode(); {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return nil
	case status == http.StatusBadRequest && decodeUEFIPasswordAnswer(resp.Body()).hasID(".PropertyUnknown"):
		return ErrUEFIPasswordNeedsSync
	default:
		return ErrUEFIPasswordChangeFailed
	}
}

// bf4UEFIPasswordName is the Bios.ChangePassword PasswordName of the UEFI menu password.
const bf4UEFIPasswordName = "ArmBios"

// BF4 Bios.ChangePassword answer texts, lowercased. The BMC puts the refusal reasons in MessageArgs
// (the 401 form, which also names the action's URI) or in the error message
// (the 400 GeneralError form the BF4 documentation shows).
const (
	bf4ChangePasswordFailed = "change password failed"
	bf4MustSetPasswordFirst = "uefi must set password first"
	bf4NotArmBios           = "can't change user other than armbios"
	bf4ChangePasswordAction = "/bios/actions/bios.changepassword"
)

// bf4ChangePasswordRequest is the BF4 Bios.ChangePassword action body.
type bf4ChangePasswordRequest struct {
	PasswordName string `json:"PasswordName"`
	OldPassword  string `json:"OldPassword"`
	NewPassword  string `json:"NewPassword"`
}

// ChangeBF4UEFIPassword changes the UEFI menu password on a BlueField-4 BMC with Bios.ChangePassword.
// Out of the box a BF4 has no UEFI password, and the first change passes "" as oldPassword. An empty
// new password is refused, because it would clear the password.
//
// The BMC checks oldPassword, the length and ASCII when it answers. It does not check the character
// classes the UEFI menu asks for, and a BF4 UEFI was seen to apply a lowercase-only password set
// this way. From a 200 on, the BMC treats newPassword as current, although the UEFI applies it only
// at its next boot: sending the same change again is rejected as a wrong current password, so a
// later change passes this newPassword as its oldPassword.
//
// The passwords travel only in the request body, which is never logged, traced or returned. A nil
// error means the BMC accepted the change. Otherwise branch with errors.Is:
//   - ErrUEFIPasswordEmpty, or ErrUEFIPasswordUnsupported as a *UEFIPasswordError without an HTTP
//     status: the call was refused before any request;
//   - ErrUEFIPasswordNotSent: the change was not sent, because the System ID lookup failed, the
//     context was already done or the connection failed, or the BMC answered 408 or 429 without
//     processing it. Sending it again is safe;
//   - ErrUEFIPasswordRejected, ErrUEFIPasswordNeedsSync, ErrUEFIPasswordUnsupported or
//     ErrUEFIPasswordChangeFailed, as a *UEFIPasswordError with the HTTP status: the BMC refused the
//     change. The BMC answers some of these with a 401;
//   - ErrUEFIPasswordOutcomeUnknown: the change may have reached the BMC, and the BMC may have
//     accepted it.
//
// A 401 ResourceAtUriUnauthorized that names the action's URI is the action's own answer: the BMC
// answers an authentication failure with an empty 401. Any other 401 or 403 is a *RequestError, as
// for any other client call: the BMC refused DPF's credentials or certificate. HasHTTPStatus matches
// it.
func (c *Client) ChangeBF4UEFIPassword(ctx context.Context, oldPassword, newPassword string) error {
	if err := checkUEFIPasswordChange(c.IsBF4(), newPassword); err != nil {
		return err
	}
	return c.sendUEFIPasswordChange(ctx, uefiPasswordChange{
		method:  http.MethodPost,
		pathKey: "APIBiosChangePassword",
		body: bf4ChangePasswordRequest{
			PasswordName: bf4UEFIPasswordName,
			OldPassword:  oldPassword,
			NewPassword:  newPassword,
		},
		classify: classifyBF4UEFIPasswordAnswer,
	})
}

// classifyBF4UEFIPasswordAnswer classifies a BF4 Bios.ChangePassword 4xx answer from its body. The
// BMC words the same refusal two ways: a BF4 BMC answers 401 ResourceAtUriUnauthorized with the
// action's URI and the reason in MessageArgs, and the BF4 documentation shows 400 GeneralError with
// the reason as the message. A 401 or 403 is about the UEFI password only in that first form, which
// names the action's URI. Any other 401 or 403 is the BMC refusing DPF's credentials, which it
// answers with an empty body. Codes and MessageIds are matched by suffix, because the registry
// version changes with the firmware.
func classifyBF4UEFIPasswordAnswer(resp *resty.Response) error {
	body := decodeUEFIPasswordAnswer(resp.Body())
	switch resp.StatusCode() {
	case http.StatusUnauthorized, http.StatusForbidden:
		if !body.hasID(".ResourceAtUriUnauthorized") || !body.argsMention(bf4ChangePasswordAction) {
			return nil
		}
	}
	switch {
	case body.hasID(".PropertyValueFormatError"):
		// A new password the BMC cannot take, such as a non-ASCII one. DPF does not check passwords,
		// so the BMC's answer is the only check.
		return ErrUEFIPasswordRejected
	case body.mentions(bf4MustSetPasswordFirst):
		return ErrUEFIPasswordNeedsSync
	case body.hasID(".ResourceAtUriUnauthorized") && body.argsMention(bf4ChangePasswordFailed),
		body.hasID(".GeneralError") && body.messagesMention(bf4ChangePasswordFailed):
		return ErrUEFIPasswordRejected
	case body.mentions(bf4NotArmBios):
		// DPF always sends ArmBios, so the BMC misread the request.
		return ErrUEFIPasswordChangeFailed
	default:
		// Includes another reason in the 401 form: the action named its own URI, so the BMC had
		// accepted DPF's credentials.
		return ErrUEFIPasswordChangeFailed
	}
}

// uefiPasswordAnswer is what the classification reads from a Redfish error body. It is only used for
// matching and never leaves this file: the texts can echo a submitted value.
type uefiPasswordAnswer struct {
	ids      []string
	messages []string
	args     []string
}

// decodeUEFIPasswordAnswer collects the error code, the MessageIds, the messages and the string
// MessageArgs of a Redfish error body (decodeRedfishError), lowercased for matching. A body that is
// not a Redfish error yields nothing to match.
func decodeUEFIPasswordAnswer(body []byte) uefiPasswordAnswer {
	var r uefiPasswordAnswer
	payload, ok := decodeRedfishError(body)
	if !ok {
		return r
	}
	r.ids = append(r.ids, payload.Error.Code)
	r.messages = append(r.messages, strings.ToLower(payload.Error.Message))
	for _, info := range payload.extendedInfo() {
		r.ids = append(r.ids, info.MessageID)
		r.messages = append(r.messages, strings.ToLower(info.Message))
		var args []any
		if json.Unmarshal(info.MessageArgs, &args) != nil {
			continue
		}
		for _, arg := range args {
			if s, ok := arg.(string); ok {
				r.args = append(r.args, strings.ToLower(s))
			}
		}
	}
	return r
}

// hasID reports whether the error code or a MessageId ends with suffix.
func (r uefiPasswordAnswer) hasID(suffix string) bool {
	return hasMessageIDSuffix(r.ids, suffix)
}

// argsMention reports whether a MessageArg contains text.
func (r uefiPasswordAnswer) argsMention(text string) bool {
	return containsText(r.args, text)
}

// messagesMention reports whether the error message or a Message contains text.
func (r uefiPasswordAnswer) messagesMention(text string) bool {
	return containsText(r.messages, text)
}

// mentions reports whether a MessageArg or a message contains text.
func (r uefiPasswordAnswer) mentions(text string) bool {
	return r.argsMention(text) || r.messagesMention(text)
}

// containsText reports whether any of values contains text.
func containsText(values []string, text string) bool {
	for _, v := range values {
		if strings.Contains(v, text) {
			return true
		}
	}
	return false
}

// redfishCodePattern matches a Redfish registry MessageId: a registry name, a version of two or three
// numbers and a message key, such as Base.1.18.1.GeneralError. The error code and the MessageIds are
// the only text from the BMC that a UEFI password error keeps, so free text, such as an echoed
// password, does not match.
var redfishCodePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*(\.[0-9]+){2,3}\.[A-Za-z][A-Za-z0-9]*$`)

// isRegistryMessageID reports whether s has the shape of a Redfish registry MessageId.
func isRegistryMessageID(s string) bool {
	return len(s) <= 128 && redfishCodePattern.MatchString(s)
}

// newUEFIPasswordError builds the UEFIPasswordError for an answer. It keeps the Redfish error.code
// only when it has the shape of a registry MessageId.
func newUEFIPasswordError(resp *resty.Response, reason error) *UEFIPasswordError {
	e := &UEFIPasswordError{Reason: reason, StatusCode: resp.StatusCode()}
	if code := requestError(resp, nil).Code; isRegistryMessageID(code) {
		e.Code = code
	}
	return e
}

// uefiPasswordRequestError reports a UEFI password request as a *RequestError for method. Like a
// UEFIPasswordError, it keeps the Redfish error code and the MessageIds only when they have the shape
// of a registry MessageId, and no other text from the BMC.
func uefiPasswordRequestError(method string, resp *resty.Response, cause error) error {
	e := requestError(resp, cause)
	e.Operation = method
	if !isRegistryMessageID(e.Code) {
		e.Code = ""
	}
	var ids []string
	for _, id := range e.MessageIDs {
		if isRegistryMessageID(id) {
			ids = append(ids, id)
		}
	}
	e.MessageIDs = ids
	return e
}
