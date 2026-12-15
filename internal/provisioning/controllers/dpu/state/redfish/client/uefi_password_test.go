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
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-resty/resty/v2"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Test passwords. Each holds a double quote and a backslash, which must survive JSON encoding.
const (
	testBF3CurrentPassword = `Cur"rent\Pass12`
	testBF3NewPassword     = `New"Pass\word12`
)

// uefiPasswordClasses are all the UEFI password error classes.
var uefiPasswordClasses = []error{
	ErrUEFIPasswordEmpty,
	ErrUEFIPasswordNotSent,
	ErrUEFIPasswordRejected,
	ErrUEFIPasswordNeedsSync,
	ErrUEFIPasswordUnsupported,
	ErrUEFIPasswordChangeFailed,
	ErrUEFIPasswordOutcomeUnknown,
}

// fakeUEFIBMC is a BMC that answers the Systems collection and one UEFI password endpoint with a
// fixed status and body, and records what it received. Any other path answers 404.
type fakeUEFIBMC struct {
	systemID string
	path     string
	method   string
	status   int
	body     string
	delay    time.Duration
	// systemsStatus, when set, is the status of the Systems collection instead of its member list.
	systemsStatus int
	// systemsDelay delays the Systems collection.
	systemsDelay time.Duration
	// location, when set, is the Location header of the endpoint's answer.
	location string
	// arrived, when set, is closed once the endpoint has received a request body.
	arrived    chan struct{}
	arriveOnce sync.Once

	requests        atomic.Int64 // every request
	systemsRequests atomic.Int64 // requests to the Systems collection
	actionRequests  atomic.Int64 // requests to path with method
	redirected      atomic.Int64 // requests to redirectTarget
	received        atomic.Value // []byte of the last request body to path
}

// serve answers the Systems collection and the UEFI password endpoint.
func (b *fakeUEFIBMC) serve(w http.ResponseWriter, req *http.Request) {
	b.requests.Add(1)
	switch {
	case req.URL.Path == "/redfish/v1/Systems":
		b.systemsRequests.Add(1)
		if !waitUnlessCanceled(req, b.systemsDelay) {
			return
		}
		if b.systemsStatus != 0 {
			w.WriteHeader(b.systemsStatus)
			return
		}
		_, _ = w.Write([]byte(`{"Members":[{"@odata.id":"/redfish/v1/Systems/` + b.systemID + `"}]}`))
	case req.URL.Path == b.path && req.Method == b.method:
		b.actionRequests.Add(1)
		body, _ := io.ReadAll(req.Body)
		b.received.Store(body)
		if b.arrived != nil {
			b.arriveOnce.Do(func() { close(b.arrived) })
		}
		if !waitUnlessCanceled(req, b.delay) {
			return
		}
		if b.body != "" {
			w.Header().Set("Content-Type", "application/json")
		}
		if b.location != "" {
			w.Header().Set("Location", b.location)
		}
		w.WriteHeader(b.status)
		_, _ = w.Write([]byte(b.body))
	case req.URL.Path == redirectTarget:
		b.redirected.Add(1)
		w.WriteHeader(http.StatusOK)
	default:
		http.NotFound(w, req)
	}
}

// redirectTarget is where a fake BMC's redirect points.
const redirectTarget = "/redirected"

// cancelOnArrival cancels once the BMC has received the change, so a test ends the change's context
// after it was sent, however slow the machine. A watchdog cancels after 30 seconds, so a change that
// never arrives cannot hang the test, and it stops when the test ends; assertArrived reports a change
// that never arrived.
func cancelOnArrival(t *testing.T, bmc *fakeUEFIBMC, cancel context.CancelFunc) {
	t.Helper()
	stop := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		defer cancel()
		select {
		case <-bmc.arrived:
		case <-stop:
		case <-time.After(30 * time.Second):
		}
	}()
	t.Cleanup(func() {
		close(stop)
		<-stopped
	})
}

// assertArrived fails the test unless the BMC received the change.
func assertArrived(t *testing.T, bmc *fakeUEFIBMC) {
	t.Helper()
	select {
	case <-bmc.arrived:
	default:
		t.Fatal("the BMC never received the change")
	}
}

// waitUnlessCanceled waits for d, and reports false when the request is canceled first.
func waitUnlessCanceled(req *http.Request, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	select {
	case <-time.After(d):
		return true
	case <-req.Context().Done():
		return false
	}
}

// receivedBody returns the last request body the endpoint received.
func (b *fakeUEFIBMC) receivedBody() []byte {
	body, _ := b.received.Load().([]byte)
	return body
}

// newFakeBF3UEFIBMC returns a BF3 BMC whose Bios/Settings PATCH answers status and body.
func newFakeBF3UEFIBMC(status int, body string) *fakeUEFIBMC {
	return &fakeUEFIBMC{
		systemID: "Bluefield",
		path:     "/redfish/v1/Systems/Bluefield/Bios/Settings",
		method:   http.MethodPatch,
		status:   status,
		body:     body,
	}
}

// uefiTestClient returns a client of the given family for baseURL, over transport.
func uefiTestClient(baseURL string, family bfFamily, transport http.RoundTripper) *Client {
	return &Client{
		Client: resty.NewWithClient(&http.Client{Transport: transport}).SetBaseURL(baseURL),
		family: family,
	}
}

// startUEFIBMC serves b and returns a client of the given family for it.
func startUEFIBMC(t *testing.T, b *fakeUEFIBMC, family bfFamily) *Client {
	t.Helper()
	c, _ := startUEFIBMCCountingCloses(t, b, family)
	return c
}

// closeCounter is an HTTP transport that counts CloseIdleConnections calls.
type closeCounter struct {
	http.RoundTripper
	closes atomic.Int64
}

// CloseIdleConnections counts the call and closes the wrapped transport's idle connections.
func (t *closeCounter) CloseIdleConnections() {
	t.closes.Add(1)
	if c, ok := t.RoundTripper.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// startUEFIBMCCountingCloses serves b and returns a client of the given family whose transport
// counts CloseIdleConnections calls.
func startUEFIBMCCountingCloses(t *testing.T, b *fakeUEFIBMC, family bfFamily) (*Client, *closeCounter) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(server.Close)
	counter := &closeCounter{RoundTripper: http.DefaultTransport.(*http.Transport).Clone()}
	return uefiTestClient(server.URL, family, counter), counter
}

// assertNoSecrets fails when text contains any of secrets.
func assertNoSecrets(t *testing.T, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(text, secret) {
			t.Fatalf("%q contains the secret %q", text, secret)
		}
	}
}

// assertOneClass fails unless err matches want and no other UEFI password class.
func assertOneClass(t *testing.T, err, want error) {
	t.Helper()
	for _, class := range uefiPasswordClasses {
		if got := errors.Is(err, class); got != (class == want) {
			t.Fatalf("errors.Is(%v, %v) = %v", err, class, got)
		}
	}
}

// assertAnswered fails unless err is a *UEFIPasswordError of class want for HTTP status.
func assertAnswered(t *testing.T, err, want error, status int) {
	t.Helper()
	var uefiErr *UEFIPasswordError
	if !errors.As(err, &uefiErr) || uefiErr.StatusCode != status {
		t.Fatalf("error %v, want a *UEFIPasswordError with HTTP %d", err, status)
	}
	assertOneClass(t, err, want)
}

// assertNotSentEarly fails unless err is a *UEFIPasswordError of class want without an HTTP status.
func assertNotSentEarly(t *testing.T, err, want error) {
	t.Helper()
	var uefiErr *UEFIPasswordError
	if !errors.As(err, &uefiErr) || uefiErr.StatusCode != 0 {
		t.Fatalf("error %v, want a *UEFIPasswordError without an HTTP status", err)
	}
	assertOneClass(t, err, want)
}

// assertNotCredentialFailure fails when err could be mistaken for a BMC credential or mTLS failure.
func assertNotCredentialFailure(t *testing.T, err error) {
	t.Helper()
	var requestErr *RequestError
	if errors.As(err, &requestErr) {
		t.Fatalf("error %v is a *RequestError", err)
	}
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		if HasHTTPStatus(err, status) {
			t.Fatalf("HasHTTPStatus(%v, %d) = true", err, status)
		}
	}
	if errors.Is(err, ErrBMCPasswordRejected) {
		t.Fatalf("error %v matches ErrBMCPasswordRejected", err)
	}
}

// assertCredentialFailure fails unless err is a method *RequestError for status that matches no UEFI
// password class: the way every other client call reports a BMC credential or mTLS failure.
func assertCredentialFailure(t *testing.T, err error, method string, status int) {
	t.Helper()
	var requestErr *RequestError
	if !HasHTTPStatus(err, status) || !errors.As(err, &requestErr) || requestErr.Operation != method {
		t.Fatalf("error %v, want a %s *RequestError that HasHTTPStatus matches for %d", err, method, status)
	}
	var uefiErr *UEFIPasswordError
	if errors.As(err, &uefiErr) {
		t.Fatalf("error %v is a *UEFIPasswordError", err)
	}
	assertOneClass(t, err, nil)
}

// TestStageBF3UEFIPasswordBody checks that the BF3 stage is a Bios/Settings PATCH whose body carries
// exactly the two UEFI password attributes, that a quote and a backslash survive encoding, and that
// an empty current password, for a UEFI without one, is sent.
func TestStageBF3UEFIPasswordBody(t *testing.T) {
	for _, current := range []string{"", testBF3CurrentPassword} {
		bmc := newFakeBF3UEFIBMC(http.StatusOK, `{"@Message.ExtendedInfo":[{"MessageId":"Base.1.18.1.Success"}]}`)
		c := startUEFIBMC(t, bmc, familyBF3)

		if err := c.StageBF3UEFIPassword(context.Background(), current, testBF3NewPassword); err != nil {
			t.Fatalf("StageBF3UEFIPassword() = %v", err)
		}
		var body map[string]map[string]string
		if err := json.Unmarshal(bmc.receivedBody(), &body); err != nil {
			t.Fatalf("decoding the request body: %v", err)
		}
		want := map[string]string{
			"CurrentUefiPassword": current,
			"UefiPassword":        testBF3NewPassword,
		}
		if len(body) != 1 || len(body["Attributes"]) != len(want) {
			t.Fatalf("request body has keys %v, want only Attributes with %d attributes", body, len(want))
		}
		for key, value := range want {
			if v, ok := body["Attributes"][key]; !ok || v != value {
				t.Fatalf("Attributes[%s] did not round-trip", key)
			}
		}
	}
}

// TestStageBF3UEFIPasswordResponses checks how each BF3 answer other than a credential failure is
// classified, and that no error looks like a credential failure or carries a password.
func TestStageBF3UEFIPasswordResponses(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{
			name:   "200",
			status: http.StatusOK,
			body:   `{}`,
		},
		{
			name:   "empty 204",
			status: http.StatusNoContent,
		},
		{
			name:   "201",
			status: http.StatusCreated,
			body:   `{}`,
			want:   ErrUEFIPasswordOutcomeUnknown,
		},
		{
			name:   "202 Accepted",
			status: http.StatusAccepted,
			body:   `{"@odata.id":"/redfish/v1/TaskService/Tasks/1"}`,
			want:   ErrUEFIPasswordOutcomeUnknown,
		},
		{
			name:   "404",
			status: http.StatusNotFound,
			body:   `{"error":{"code":"Base.1.18.1.ResourceMissingAtURI"}}`,
			want:   ErrUEFIPasswordUnsupported,
		},
		{
			name:   "405",
			status: http.StatusMethodNotAllowed,
			want:   ErrUEFIPasswordUnsupported,
		},
		{
			name:   "not synced after a BMC factory reset",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":"Base.1.18.1.PropertyUnknown","message":"The property UefiPassword is unknown."}}`,
			want:   ErrUEFIPasswordNeedsSync,
		},
		{
			name:   "other 400",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":"Base.1.18.1.PropertyValueTypeError"}}`,
			want:   ErrUEFIPasswordChangeFailed,
		},
		{
			name:   "408 is not processed",
			status: http.StatusRequestTimeout,
			want:   ErrUEFIPasswordNotSent,
		},
		{
			name:   "429 is not processed",
			status: http.StatusTooManyRequests,
			body:   `{"error":{"code":"Base.1.18.1.ServiceTemporarilyUnavailable"}}`,
			want:   ErrUEFIPasswordNotSent,
		},
		{
			name:   "500",
			status: http.StatusInternalServerError,
			body:   `not json`,
			want:   ErrUEFIPasswordOutcomeUnknown,
		},
		{
			name:   "503",
			status: http.StatusServiceUnavailable,
			want:   ErrUEFIPasswordOutcomeUnknown,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := startUEFIBMC(t, newFakeBF3UEFIBMC(tt.status, tt.body), familyBF3)
			err := c.StageBF3UEFIPassword(context.Background(), testBF3CurrentPassword, testBF3NewPassword)
			if tt.want == nil {
				if err != nil {
					t.Fatalf("StageBF3UEFIPassword() = %v, want nil", err)
				}
				return
			}
			assertAnswered(t, err, tt.want, tt.status)
			assertNotCredentialFailure(t, err)
			assertNoSecrets(t, err.Error(), testBF3CurrentPassword, testBF3NewPassword, "UefiPassword is unknown")
		})
	}
}

// TestStageBF3UEFIPasswordCredentialFailure checks that a BF3 401 or 403, which the BF3 BMC never sends
// about a UEFI password, is reported like any other credential failure.
func TestStageBF3UEFIPasswordCredentialFailure(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "401",
			status: http.StatusUnauthorized,
			body:   `{"error":{"code":"Base.1.18.1.InsufficientPrivilege"}}`,
		},
		{
			name:   "401 without a body",
			status: http.StatusUnauthorized,
		},
		{
			name:   "403",
			status: http.StatusForbidden,
			body:   `{"error":{"code":"Base.1.18.1.InsufficientPrivilege"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := startUEFIBMC(t, newFakeBF3UEFIBMC(tt.status, tt.body), familyBF3)
			err := c.StageBF3UEFIPassword(context.Background(), testBF3CurrentPassword, testBF3NewPassword)
			assertCredentialFailure(t, err, http.MethodPatch, tt.status)
			assertNoSecrets(t, err.Error(), testBF3CurrentPassword, testBF3NewPassword)
		})
	}
}

// TestStageBF3UEFIPasswordRefusesBeforeAnyCall checks that an empty new password, and a BMC that is not
// known to be a BF3, are refused without any request.
func TestStageBF3UEFIPasswordRefusesBeforeAnyCall(t *testing.T) {
	tests := []struct {
		name        string
		family      bfFamily
		newPassword string
		want        error
	}{
		{
			name:        "empty new password",
			family:      familyBF3,
			newPassword: "",
			want:        ErrUEFIPasswordEmpty,
		},
		{
			name:        "BF4 BMC",
			family:      familyBF4,
			newPassword: testBF3NewPassword,
			want:        ErrUEFIPasswordUnsupported,
		},
		{
			name:        "CMX BMC",
			family:      familyCMX,
			newPassword: testBF3NewPassword,
			want:        ErrUEFIPasswordUnsupported,
		},
		{
			name:        "unknown BMC",
			family:      familyUnknown,
			newPassword: testBF3NewPassword,
			want:        ErrUEFIPasswordUnsupported,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bmc := newFakeBF3UEFIBMC(http.StatusOK, `{}`)
			c := startUEFIBMC(t, bmc, tt.family)
			err := c.StageBF3UEFIPassword(context.Background(), testBF3CurrentPassword, tt.newPassword)
			assertNotSentEarly(t, err, tt.want)
			if n := bmc.requests.Load(); n != 0 {
				t.Fatalf("the BMC received %d requests, want none", n)
			}
		})
	}
}

// TestStageBF3UEFIPasswordSendsAsGiven checks that StageBF3UEFIPassword sends a non-empty password as
// given, even one shorter than the BF3 UEFI accepts: DPF leaves the rules to the BMC and the UEFI.
func TestStageBF3UEFIPasswordSendsAsGiven(t *testing.T) {
	bmc := newFakeBF3UEFIBMC(http.StatusOK, `{}`)
	c := startUEFIBMC(t, bmc, familyBF3)

	tooShort := "abcdefghijk" // 11 characters; the BF3 UEFI needs 12 to 64
	if err := c.StageBF3UEFIPassword(context.Background(), testBF3CurrentPassword, tooShort); err != nil {
		t.Fatalf("StageBF3UEFIPassword() = %v, want the BMC's 200", err)
	}
	if !strings.Contains(string(bmc.receivedBody()), `"UefiPassword":"`+tooShort+`"`) {
		t.Fatal("the BMC did not receive the password as given")
	}
}

// TestUEFIPasswordBodiesKeepEveryCharacter checks that characters JSON encoding escapes, such as
// <, > and &, reach the BMC unchanged on both platforms.
func TestUEFIPasswordBodiesKeepEveryCharacter(t *testing.T) {
	const current, next = `<Cur&rent>'1"\`, `<New&Pass>'2"\`
	ctx := context.Background()

	bf3 := newFakeBF3UEFIBMC(http.StatusOK, `{}`)
	if err := startUEFIBMC(t, bf3, familyBF3).StageBF3UEFIPassword(ctx, current, next); err != nil {
		t.Fatalf("StageBF3UEFIPassword() = %v", err)
	}
	var stage struct {
		Attributes map[string]string `json:"Attributes"`
	}
	if err := json.Unmarshal(bf3.receivedBody(), &stage); err != nil {
		t.Fatalf("decoding the BF3 body: %v", err)
	}
	if stage.Attributes["CurrentUefiPassword"] != current || stage.Attributes["UefiPassword"] != next {
		t.Fatal("the BF3 body did not carry the passwords unchanged")
	}

	bf4 := newFakeBF4UEFIBMC(http.StatusOK, `{}`)
	if err := startUEFIBMC(t, bf4, familyBF4).ChangeBF4UEFIPassword(ctx, current, next); err != nil {
		t.Fatalf("ChangeBF4UEFIPassword() = %v", err)
	}
	var change map[string]string
	if err := json.Unmarshal(bf4.receivedBody(), &change); err != nil {
		t.Fatalf("decoding the BF4 body: %v", err)
	}
	if change["OldPassword"] != current || change["NewPassword"] != next {
		t.Fatal("the BF4 body did not carry the passwords unchanged")
	}
}

// TestStageBF3UEFIPasswordContextEndsAfterSending checks that a stage whose context ends after the BMC
// received it has an unknown outcome, and is not mistaken for an HTTP failure.
func TestStageBF3UEFIPasswordContextEndsAfterSending(t *testing.T) {
	bmc := newFakeBF3UEFIBMC(http.StatusOK, `{}`)
	bmc.delay = time.Minute
	bmc.arrived = make(chan struct{})
	c := startUEFIBMC(t, bmc, familyBF3)
	c.rememberSystemID(bmc.systemID)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelOnArrival(t, bmc, cancel)

	err := c.StageBF3UEFIPassword(ctx, testBF3CurrentPassword, testBF3NewPassword)
	assertArrived(t, bmc)
	var requestErr *RequestError
	if !errors.Is(err, context.Canceled) || !errors.As(err, &requestErr) || requestErr.Operation != http.MethodPatch {
		t.Fatalf("StageBF3UEFIPassword() = %v, want a PATCH *RequestError for the ended context", err)
	}
	assertOneClass(t, err, ErrUEFIPasswordOutcomeUnknown)
	if HasHTTPStatus(err, http.StatusOK) {
		t.Fatalf("HasHTTPStatus matched a request whose outcome is unknown")
	}
	assertNoSecrets(t, err.Error(), testBF3CurrentPassword, testBF3NewPassword)
}

// TestUEFIPasswordLookupFailureIsNotSent checks that a failed System ID lookup, including one past
// the deadline, means nothing was sent, and that a credential failure of the lookup stays visible.
func TestUEFIPasswordLookupFailureIsNotSent(t *testing.T) {
	tests := []struct {
		name          string
		family        bfFamily
		systemID      string
		systemsStatus int
		systemsDelay  time.Duration
		wantStatus    int
		wantDeadline  bool
	}{
		{
			name:          "BF3 lookup refused",
			family:        familyBF3,
			systemsStatus: http.StatusUnauthorized,
			wantStatus:    http.StatusUnauthorized,
		},
		{
			name:          "BF4 lookup refused",
			family:        familyBF4,
			systemsStatus: http.StatusUnauthorized,
			wantStatus:    http.StatusUnauthorized,
		},
		{
			name:     "no BlueField system",
			family:   familyBF3,
			systemID: "System_0",
		},
		{
			name:         "lookup past the deadline",
			family:       familyBF4,
			systemsDelay: 5 * time.Second,
			wantDeadline: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bmc := newFakeBF3UEFIBMC(http.StatusOK, `{}`)
			call := func(ctx context.Context, c *Client) error {
				return c.StageBF3UEFIPassword(ctx, testBF3CurrentPassword, testBF3NewPassword)
			}
			if tt.family == familyBF4 {
				bmc = newFakeBF4UEFIBMC(http.StatusOK, `{}`)
				call = func(ctx context.Context, c *Client) error {
					return c.ChangeBF4UEFIPassword(ctx, testBF4OldPassword, testBF4NewPassword)
				}
			}
			if tt.systemID != "" {
				bmc.systemID = tt.systemID
			}
			bmc.systemsStatus, bmc.systemsDelay = tt.systemsStatus, tt.systemsDelay
			c := startUEFIBMC(t, bmc, tt.family)
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()

			err := call(ctx, c)
			assertOneClass(t, err, ErrUEFIPasswordNotSent)
			if n := bmc.actionRequests.Load(); n != 0 {
				t.Fatalf("the change was sent %d times, want never", n)
			}
			if tt.wantStatus != 0 && !HasHTTPStatus(err, tt.wantStatus) {
				t.Fatalf("HasHTTPStatus(%v, %d) = false, want the lookup's status kept", err, tt.wantStatus)
			}
			if tt.wantDeadline != errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("errors.Is(%v, context.DeadlineExceeded) = %v, want %v", err, !tt.wantDeadline, tt.wantDeadline)
			}
		})
	}
}

// TestUEFIPasswordStaleSystemID checks that a 404 for a memoized System ID drops it and sends the
// change once more with a fresh ID, and that a 404 for a fresh ID means unsupported without a retry.
func TestUEFIPasswordStaleSystemID(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		bmc    *fakeUEFIBMC
		family bfFamily
		call   func(*Client) error
	}{
		{
			name:   "BF3",
			bmc:    newFakeBF3UEFIBMC(http.StatusOK, `{}`),
			family: familyBF3,
			call: func(c *Client) error {
				return c.StageBF3UEFIPassword(ctx, testBF3CurrentPassword, testBF3NewPassword)
			},
		},
		{
			name:   "BF4",
			bmc:    newFakeBF4UEFIBMC(http.StatusOK, `{}`),
			family: familyBF4,
			call: func(c *Client) error {
				return c.ChangeBF4UEFIPassword(ctx, testBF4OldPassword, testBF4NewPassword)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name+" retried with a fresh ID", func(t *testing.T) {
			c := startUEFIBMC(t, tt.bmc, tt.family)
			c.rememberSystemID("Stale_System")
			if err := tt.call(c); err != nil {
				t.Fatalf("change with a stale System ID = %v, want nil after the retry", err)
			}
			if n := tt.bmc.actionRequests.Load(); n != 1 {
				t.Fatalf("the change reached the fresh ID %d times, want once", n)
			}
			if id, _ := c.cachedIDs(); id != tt.bmc.systemID {
				t.Fatalf("memoized System ID = %q, want %q", id, tt.bmc.systemID)
			}
		})
	}

	t.Run("unsupported after the retry", func(t *testing.T) {
		bmc := newFakeBF3UEFIBMC(http.StatusNotFound, `{"error":{"code":"Base.1.18.1.ResourceMissingAtURI"}}`)
		c := startUEFIBMC(t, bmc, familyBF3)
		c.rememberSystemID("Stale_System")
		err := c.StageBF3UEFIPassword(ctx, testBF3CurrentPassword, testBF3NewPassword)
		assertAnswered(t, err, ErrUEFIPasswordUnsupported, http.StatusNotFound)
		// The stale PATCH, the lookup and one PATCH to the fresh ID.
		if n := bmc.requests.Load(); n != 3 {
			t.Fatalf("the BMC received %d requests, want 3", n)
		}
	})

	t.Run("lookup fails after the 404", func(t *testing.T) {
		bmc := newFakeBF3UEFIBMC(http.StatusOK, `{}`)
		bmc.systemsStatus = http.StatusInternalServerError
		c := startUEFIBMC(t, bmc, familyBF3)
		c.rememberSystemID("Stale_System")
		err := c.StageBF3UEFIPassword(ctx, testBF3CurrentPassword, testBF3NewPassword)
		assertOneClass(t, err, ErrUEFIPasswordNotSent)
		if n := bmc.actionRequests.Load(); n != 0 {
			t.Fatalf("the change reached the BMC's endpoint %d times, want never", n)
		}
		// The stale PATCH and the lookup of the retry.
		if n := bmc.requests.Load(); n != 2 {
			t.Fatalf("the BMC received %d requests, want 2", n)
		}
	})

	t.Run("no retry for a fresh ID", func(t *testing.T) {
		bmc := newFakeBF3UEFIBMC(http.StatusNotFound, `{"error":{"code":"Base.1.18.1.ResourceMissingAtURI"}}`)
		c := startUEFIBMC(t, bmc, familyBF3)
		err := c.StageBF3UEFIPassword(ctx, testBF3CurrentPassword, testBF3NewPassword)
		assertAnswered(t, err, ErrUEFIPasswordUnsupported, http.StatusNotFound)
		// The lookup and one PATCH.
		if n := bmc.requests.Load(); n != 2 {
			t.Fatalf("the BMC received %d requests, want 2", n)
		}
		if id, _ := c.cachedIDs(); id != "" {
			t.Fatalf("memoized System ID = %q after a 404, want it dropped", id)
		}
	})
}

// TestBF3UEFIPasswordPending checks that only the presence of a pending UefiPassword is reported, never
// its value.
func TestBF3UEFIPasswordPending(t *testing.T) {
	pending, err := json.Marshal(map[string]map[string]string{"Attributes": {
		"CurrentUefiPassword": testBF3CurrentPassword,
		"UefiPassword":        testBF3NewPassword,
	}})
	if err != nil {
		t.Fatal(err)
	}
	pendingBody := string(pending)
	tests := []struct {
		name    string
		status  int
		body    string
		want    bool
		wantErr bool
	}{
		{
			name:   "pending",
			status: http.StatusOK,
			body:   pendingBody,
			want:   true,
		},
		{
			name:   "nothing pending",
			status: http.StatusOK,
			body:   `{"Attributes":{}}`,
		},
		{
			name:   "no attributes",
			status: http.StatusOK,
			body:   `{"@odata.id":"/redfish/v1/Systems/Bluefield/Bios/Settings"}`,
		},
		{
			name:   "null",
			status: http.StatusOK,
			body:   `{"Attributes":{"UefiPassword":null}}`,
		},
		{
			name:    "error",
			status:  http.StatusInternalServerError,
			body:    `{"error":{"code":"Base.1.18.1.InternalError"}}`,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bmc := &fakeUEFIBMC{
				systemID: "Bluefield",
				path:     "/redfish/v1/Systems/Bluefield/Bios/Settings",
				method:   http.MethodGet,
				status:   tt.status,
				body:     tt.body,
			}
			c := startUEFIBMC(t, bmc, familyBF3)
			pending, err := c.BF3UEFIPasswordPending(context.Background())
			if (err != nil) != tt.wantErr || pending != tt.want {
				t.Fatalf("BF3UEFIPasswordPending() = %v, %v, want %v, error %v", pending, err, tt.want, tt.wantErr)
			}
			if err != nil {
				assertNoSecrets(t, err.Error(), testBF3CurrentPassword, testBF3NewPassword)
			}
		})
	}
}

// TestBF3UEFIPasswordPendingOtherPlatforms checks that BF3UEFIPasswordPending refuses a BMC that is not
// known to be a BF3 without any request.
func TestBF3UEFIPasswordPendingOtherPlatforms(t *testing.T) {
	for _, family := range []bfFamily{familyBF4, familyCMX, familyUnknown} {
		t.Run(string(family), func(t *testing.T) {
			bmc := &fakeUEFIBMC{
				systemID: "BlueField_0",
				path:     "/redfish/v1/Systems/BlueField_0/Bios/Settings",
				method:   http.MethodGet,
				status:   http.StatusOK,
				body:     `{"Attributes":{}}`,
			}
			c := startUEFIBMC(t, bmc, family)
			pending, err := c.BF3UEFIPasswordPending(context.Background())
			if pending {
				t.Fatal("BF3UEFIPasswordPending() = true on another platform")
			}
			assertNotSentEarly(t, err, ErrUEFIPasswordUnsupported)
			if n := bmc.requests.Load(); n != 0 {
				t.Fatalf("the BMC received %d requests, want none", n)
			}
		})
	}
}

// TestGetBiosUEFIAttributes checks that GET Bios reports DateTime and whether the UEFI password
// attribute is listed.
func TestGetBiosUEFIAttributes(t *testing.T) {
	tests := []struct {
		name         string
		attributes   string
		wantDateTime string
		wantListed   bool
	}{
		{
			name:         "synced BF3",
			attributes:   `{"NicMode":"DpuMode","DateTime":"2026-11-25T20:37:24Z","UefiPassword":"","CurrentUefiPassword":""}`,
			wantDateTime: "2026-11-25T20:37:24Z",
			wantListed:   true,
		},
		{
			name:       "after a BMC factory reset",
			attributes: `{"NicMode":"DpuMode"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bmc := &fakeUEFIBMC{
				systemID: "Bluefield",
				path:     "/redfish/v1/Systems/Bluefield/Bios",
				method:   http.MethodGet,
				status:   http.StatusOK,
				body:     `{"Attributes":` + tt.attributes + `}`,
			}
			c := startUEFIBMC(t, bmc, familyBF3)
			_, bios, err := c.GetBios(context.Background())
			if err != nil {
				t.Fatalf("GetBios() = %v", err)
			}
			if bios.Attributes.DateTime != tt.wantDateTime || bool(bios.Attributes.UefiPasswordListed) != tt.wantListed {
				t.Fatalf("GetBios() attributes = %+v, want DateTime %q and UefiPassword listed %v",
					bios.Attributes, tt.wantDateTime, tt.wantListed)
			}
		})
	}
}

// recordSpans installs a span recorder as the global tracer provider for the test.
func recordSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(prev) })
	return rec
}

// assertSpansCarryNoSecrets fails when a span named wantSpan is missing, or when any ended span's
// status, attributes or events contain one of secrets.
func assertSpansCarryNoSecrets(t *testing.T, rec *tracetest.SpanRecorder, wantSpan string, secrets ...string) {
	t.Helper()
	found := false
	for _, span := range rec.Ended() {
		found = found || span.Name() == wantSpan
		texts := []string{span.Status().Description}
		for _, attr := range span.Attributes() {
			texts = append(texts, attr.Value.String())
		}
		for _, event := range span.Events() {
			for _, attr := range event.Attributes {
				texts = append(texts, attr.Value.String())
			}
		}
		for _, text := range texts {
			assertNoSecrets(t, text, secrets...)
		}
	}
	if !found {
		t.Fatalf("missing span %s", wantSpan)
	}
}

// TestStageBF3UEFIPasswordTracesNoSecrets checks that the Redfish span of a BF3 stage carries no
// password, also when the BMC rejects it.
func TestStageBF3UEFIPasswordTracesNoSecrets(t *testing.T) {
	rec := recordSpans(t)
	for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
		c := startUEFIBMC(t, newFakeBF3UEFIBMC(status, `{}`), familyBF3)
		_ = c.StageBF3UEFIPassword(context.Background(), testBF3CurrentPassword, testBF3NewPassword)
	}
	assertSpansCarryNoSecrets(t, rec, "dpu.redfish.APISetBiosSettings", testBF3CurrentPassword, testBF3NewPassword)
}

// BF4 test passwords. Each holds a double quote and a backslash, which must survive JSON encoding,
// and the new one meets the BF4 rules.
const (
	testBF4OldPassword = `Old"Pass\word1!`
	testBF4NewPassword = `New"Pass\word2!`
)

// bf4ChangePasswordPath is the BF4 Bios.ChangePassword action path.
const bf4ChangePasswordPath = "/redfish/v1/Systems/BlueField_0/Bios/Actions/Bios.ChangePassword"

// newFakeBF4UEFIBMC returns a BF4 BMC whose Bios.ChangePassword answers status and body.
func newFakeBF4UEFIBMC(status int, body string) *fakeUEFIBMC {
	return &fakeUEFIBMC{
		systemID: "BlueField_0",
		path:     bf4ChangePasswordPath,
		method:   http.MethodPost,
		status:   status,
		body:     body,
	}
}

// mustJSON encodes v, failing the test on error.
func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// bf4UnauthorizedRejection is the 401 form a BF4 BMC answers with: ResourceAtUriUnauthorized, with
// the reason in MessageArgs.
func bf4UnauthorizedRejection(reason string) string {
	message := "While accessing the resource at '" + bf4ChangePasswordPath +
		"', the service received an authorization error '" + reason + "'."
	b, _ := json.Marshal(map[string]any{"error": map[string]any{
		"code":    "Base.1.18.1.ResourceAtUriUnauthorized",
		"message": message,
		"@Message.ExtendedInfo": []map[string]any{{
			"MessageId":   "Base.1.18.1.ResourceAtUriUnauthorized",
			"Message":     message,
			"MessageArgs": []string{bf4ChangePasswordPath, reason},
		}},
	}})
	return string(b)
}

// bf4DocumentedRejection is the 400 GeneralError form the BF4 documentation shows, with the reason
// as the message.
func bf4DocumentedRejection(reason string) string {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{
		"code":    "Base.1.18.1.GeneralError",
		"message": reason,
	}})
	return string(b)
}

// TestChangeBF4UEFIPasswordBody checks that the BF4 change is a Bios.ChangePassword POST for ArmBios
// whose body carries exactly the old and the new password, and that a first password sends "".
func TestChangeBF4UEFIPasswordBody(t *testing.T) {
	for _, oldPassword := range []string{"", testBF4OldPassword} {
		bmc := newFakeBF4UEFIBMC(http.StatusOK, `{"@Message.ExtendedInfo":[{"MessageId":"Base.1.18.1.Success"}]}`)
		c := startUEFIBMC(t, bmc, familyBF4)

		if err := c.ChangeBF4UEFIPassword(context.Background(), oldPassword, testBF4NewPassword); err != nil {
			t.Fatalf("ChangeBF4UEFIPassword() = %v, want an accepted change", err)
		}
		var body map[string]string
		if err := json.Unmarshal(bmc.receivedBody(), &body); err != nil {
			t.Fatalf("decoding the request body: %v", err)
		}
		want := map[string]string{
			"PasswordName": "ArmBios",
			"OldPassword":  oldPassword,
			"NewPassword":  testBF4NewPassword,
		}
		if len(body) != len(want) {
			t.Fatalf("request body has %d keys, want %d", len(body), len(want))
		}
		for key, value := range want {
			if v, ok := body[key]; !ok || v != value {
				t.Fatalf("%s did not round-trip", key)
			}
		}
	}
}

// TestChangeBF4UEFIPasswordResponses checks how each BF4 answer other than a credential failure is
// classified, in both the 401 and the documented 400 form, and that no error looks like a credential
// failure or carries BMC text or a password.
func TestChangeBF4UEFIPasswordResponses(t *testing.T) {
	formatError := mustJSON(t, map[string]any{"error": map[string]any{
		"code":    "Base.1.18.1.PropertyValueFormatError",
		"message": "The value '" + testBF4NewPassword + "' for the property NewPassword is not a format that the property can accept.",
		"@Message.ExtendedInfo": []map[string]any{{
			"MessageId":   "Base.1.18.1.PropertyValueFormatError",
			"MessageArgs": []string{testBF4NewPassword, "NewPassword"},
		}},
	}})
	documentedInExtendedInfo := mustJSON(t, map[string]any{"error": map[string]any{
		"code":    "Base.1.18.1.GeneralError",
		"message": "See @Message.ExtendedInfo for more information.",
		"@Message.ExtendedInfo": []map[string]any{{
			"MessageId": "Base.1.18.1.GeneralError",
			"Message":   "change password failed",
		}},
	}})
	olderRegistry := mustJSON(t, map[string]any{"error": map[string]any{
		"code": "Base.1.15.0.ResourceAtUriUnauthorized",
		"@Message.ExtendedInfo": []map[string]any{{
			"MessageId":   "Base.1.15.0.ResourceAtUriUnauthorized",
			"MessageArgs": []string{bf4ChangePasswordPath, "Change Password Failed"},
		}},
	}})

	tests := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{
			name:   "200",
			status: http.StatusOK,
			body:   `{}`,
		},
		{
			name:   "empty 204",
			status: http.StatusNoContent,
		},
		{
			name:   "201",
			status: http.StatusCreated,
			body:   `{}`,
			want:   ErrUEFIPasswordOutcomeUnknown,
		},
		{
			name:   "202 Accepted",
			status: http.StatusAccepted,
			body:   `{"@odata.id":"/redfish/v1/TaskService/Tasks/1"}`,
			want:   ErrUEFIPasswordOutcomeUnknown,
		},
		{
			name:   "wrong old password, 401 form",
			status: http.StatusUnauthorized,
			body:   bf4UnauthorizedRejection("change password failed"),
			want:   ErrUEFIPasswordRejected,
		},
		{
			name:   "wrong old password, documented form",
			status: http.StatusBadRequest,
			body:   bf4DocumentedRejection("change password failed"),
			want:   ErrUEFIPasswordRejected,
		},
		{
			name:   "wrong old password, documented form in ExtendedInfo",
			status: http.StatusBadRequest,
			body:   documentedInExtendedInfo,
			want:   ErrUEFIPasswordRejected,
		},
		{
			name:   "wrong old password, older registry",
			status: http.StatusUnauthorized,
			body:   olderRegistry,
			want:   ErrUEFIPasswordRejected,
		},
		{
			name:   "no password state, 401 form",
			status: http.StatusUnauthorized,
			body:   bf4UnauthorizedRejection("UEFI must set password first"),
			want:   ErrUEFIPasswordNeedsSync,
		},
		{
			name:   "no password state, documented form",
			status: http.StatusBadRequest,
			body:   bf4DocumentedRejection("UEFI must set password first"),
			want:   ErrUEFIPasswordNeedsSync,
		},
		{
			name:   "not ArmBios",
			status: http.StatusUnauthorized,
			body:   bf4UnauthorizedRejection("Can't change user other than ArmBios"),
			want:   ErrUEFIPasswordChangeFailed,
		},
		{
			name:   "format error echoing the value",
			status: http.StatusBadRequest,
			body:   formatError,
			want:   ErrUEFIPasswordRejected,
		},
		{
			name:   "another reason in the 401 form",
			status: http.StatusUnauthorized,
			body:   bf4UnauthorizedRejection("something else"),
			want:   ErrUEFIPasswordChangeFailed,
		},
		{
			name:   "GeneralError without the reason",
			status: http.StatusBadRequest,
			body:   bf4DocumentedRejection("something else"),
			want:   ErrUEFIPasswordChangeFailed,
		},
		{
			name:   "404",
			status: http.StatusNotFound,
			body:   `{"error":{"code":"Base.1.18.1.ResourceMissingAtURI"}}`,
			want:   ErrUEFIPasswordUnsupported,
		},
		{
			name:   "405",
			status: http.StatusMethodNotAllowed,
			want:   ErrUEFIPasswordUnsupported,
		},
		{
			name:   "408 is not processed",
			status: http.StatusRequestTimeout,
			want:   ErrUEFIPasswordNotSent,
		},
		{
			name:   "429 is not processed",
			status: http.StatusTooManyRequests,
			body:   `{"error":{"code":"Base.1.18.1.ServiceTemporarilyUnavailable"}}`,
			want:   ErrUEFIPasswordNotSent,
		},
		{
			name:   "500",
			status: http.StatusInternalServerError,
			body:   `{"error":{"code":"Base.1.18.1.InternalError"}}`,
			want:   ErrUEFIPasswordOutcomeUnknown,
		},
		{
			name:   "not JSON",
			status: http.StatusBadRequest,
			body:   `change password failed`,
			want:   ErrUEFIPasswordChangeFailed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := startUEFIBMC(t, newFakeBF4UEFIBMC(tt.status, tt.body), familyBF4)
			err := c.ChangeBF4UEFIPassword(context.Background(), testBF4OldPassword, testBF4NewPassword)
			if tt.want == nil {
				if err != nil {
					t.Fatalf("ChangeBF4UEFIPassword() = %v, want nil", err)
				}
				return
			}
			assertAnswered(t, err, tt.want, tt.status)
			assertNotCredentialFailure(t, err)
			assertNoSecrets(t, err.Error(), testBF4OldPassword, testBF4NewPassword,
				"While accessing", "authorization error", "is not a format")
		})
	}
}

// TestChangeBF4UEFIPasswordCredentialFailure checks that a BF4 401 or 403 that is not one of the BMC's
// UEFI password answers is reported like any other credential failure. A BF4 BMC answers an
// authentication failure with an empty 401.
func TestChangeBF4UEFIPasswordCredentialFailure(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "bad BMC credentials",
			status: http.StatusUnauthorized,
			body:   `{"error":{"code":"Base.1.18.1.InsufficientPrivilege","message":"The credentials provided are invalid."}}`,
		},
		{
			name:   "ResourceAtUriUnauthorized for another resource",
			status: http.StatusUnauthorized,
			body: `{"error":{"code":"Base.1.18.1.ResourceAtUriUnauthorized","@Message.ExtendedInfo":[{"MessageId":` +
				`"Base.1.18.1.ResourceAtUriUnauthorized","MessageArgs":["/redfish/v1/AccountService","authorization failed"]}]}}`,
		},
		{
			name:   "refusal text for another resource",
			status: http.StatusUnauthorized,
			body: `{"error":{"code":"Base.1.18.1.ResourceAtUriUnauthorized","@Message.ExtendedInfo":[{"MessageId":` +
				`"Base.1.18.1.ResourceAtUriUnauthorized","MessageArgs":["/redfish/v1/AccountService","change password failed"]}]}}`,
		},
		{
			name:   "401 without a body",
			status: http.StatusUnauthorized,
		},
		{
			name:   "403",
			status: http.StatusForbidden,
			body:   `{"error":{"code":"Base.1.18.1.InsufficientPrivilege"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := startUEFIBMC(t, newFakeBF4UEFIBMC(tt.status, tt.body), familyBF4)
			err := c.ChangeBF4UEFIPassword(context.Background(), testBF4OldPassword, testBF4NewPassword)
			assertCredentialFailure(t, err, http.MethodPost, tt.status)
			assertNoSecrets(t, err.Error(), testBF4OldPassword, testBF4NewPassword,
				"credentials provided", "authorization error")
		})
	}
}

// TestChangeBF4UEFIPasswordRefusesBeforeAnyCall checks that an empty new password, and a BMC that is not
// a BF4, are refused without any request.
func TestChangeBF4UEFIPasswordRefusesBeforeAnyCall(t *testing.T) {
	tests := []struct {
		name        string
		family      bfFamily
		newPassword string
		want        error
	}{
		{
			name:        "empty new password",
			family:      familyBF4,
			newPassword: "",
			want:        ErrUEFIPasswordEmpty,
		},
		{
			name:        "BF3 BMC",
			family:      familyBF3,
			newPassword: testBF4NewPassword,
			want:        ErrUEFIPasswordUnsupported,
		},
		{
			name:        "CMX BMC",
			family:      familyCMX,
			newPassword: testBF4NewPassword,
			want:        ErrUEFIPasswordUnsupported,
		},
		{
			name:        "unknown BMC",
			family:      familyUnknown,
			newPassword: testBF4NewPassword,
			want:        ErrUEFIPasswordUnsupported,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bmc := newFakeBF4UEFIBMC(http.StatusOK, `{}`)
			c := startUEFIBMC(t, bmc, tt.family)
			err := c.ChangeBF4UEFIPassword(context.Background(), testBF4OldPassword, tt.newPassword)
			assertNotSentEarly(t, err, tt.want)
			if n := bmc.requests.Load(); n != 0 {
				t.Fatalf("the BMC received %d requests, want none", n)
			}
		})
	}
}

// TestChangeBF4UEFIPasswordSendsAsGiven checks that ChangeBF4UEFIPassword sends a non-empty password as
// given, even one without a symbol, which the BF4 UEFI menu requires but its BMC does not check: DPF
// leaves the rules to the BMC and the UEFI.
func TestChangeBF4UEFIPasswordSendsAsGiven(t *testing.T) {
	bmc := newFakeBF4UEFIBMC(http.StatusOK, `{}`)
	c := startUEFIBMC(t, bmc, familyBF4)

	noSymbol := "Abcdefgh1234xyz"
	if err := c.ChangeBF4UEFIPassword(context.Background(), testBF4OldPassword, noSymbol); err != nil {
		t.Fatalf("ChangeBF4UEFIPassword() = %v, want the BMC's 200", err)
	}
	if !strings.Contains(string(bmc.receivedBody()), `"NewPassword":"`+noSymbol+`"`) {
		t.Fatal("the BMC did not receive the password as given")
	}
}

// TestChangeBF4UEFIPasswordContextEndsAfterSending checks that a change whose context ends after the
// BMC received it has an unknown outcome.
func TestChangeBF4UEFIPasswordContextEndsAfterSending(t *testing.T) {
	bmc := newFakeBF4UEFIBMC(http.StatusOK, `{}`)
	bmc.delay = time.Minute
	bmc.arrived = make(chan struct{})
	c := startUEFIBMC(t, bmc, familyBF4)
	c.rememberSystemID(bmc.systemID)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelOnArrival(t, bmc, cancel)

	err := c.ChangeBF4UEFIPassword(ctx, testBF4OldPassword, testBF4NewPassword)
	assertArrived(t, bmc)
	var requestErr *RequestError
	if !errors.Is(err, context.Canceled) || !errors.As(err, &requestErr) || requestErr.Operation != http.MethodPost {
		t.Fatalf("ChangeBF4UEFIPassword() = %v, want a POST *RequestError for the ended context", err)
	}
	assertOneClass(t, err, ErrUEFIPasswordOutcomeUnknown)
	assertNoSecrets(t, err.Error(), testBF4OldPassword, testBF4NewPassword)
}

// TestChangeBF4UEFIPasswordTracesNoSecrets checks that the Redfish span of a BF4 change carries no
// password, also when the BMC rejects it with a 401.
func TestChangeBF4UEFIPasswordTracesNoSecrets(t *testing.T) {
	rec := recordSpans(t)
	for _, tt := range []struct {
		status int
		body   string
	}{
		{
			status: http.StatusOK,
			body:   `{}`,
		},
		{
			status: http.StatusUnauthorized,
			body:   bf4UnauthorizedRejection(bf4ChangePasswordFailed),
		},
	} {
		c := startUEFIBMC(t, newFakeBF4UEFIBMC(tt.status, tt.body), familyBF4)
		_ = c.ChangeBF4UEFIPassword(context.Background(), testBF4OldPassword, testBF4NewPassword)
	}
	assertSpansCarryNoSecrets(t, rec, "dpu.redfish.APIBiosChangePassword", testBF4OldPassword, testBF4NewPassword)
}

// TestUEFIPasswordErrorText checks that an error without a class still has a text, and that only an
// error code shaped like a registry MessageId is kept.
func TestUEFIPasswordErrorText(t *testing.T) {
	if got, want := (&UEFIPasswordError{StatusCode: http.StatusBadRequest}).Error(),
		"the UEFI password change failed (HTTP 400)"; got != want {
		t.Fatalf("Error() without a Reason = %q, want %q", got, want)
	}

	tests := []struct {
		name string
		code string
		want string
	}{
		{
			name: "MessageId",
			code: "Base.1.18.1.GeneralError",
			want: "Base.1.18.1.GeneralError",
		},
		{
			name: "MessageId with a two-number version",
			code: "Base.1.15.PropertyUnknown",
			want: "Base.1.15.PropertyUnknown",
		},
		{
			name: "password",
			code: "Abcdefgh1234xyz",
		},
		{
			name: "password with a dot and an underscore",
			code: "Pass.word_1234",
		},
		{
			name: "free text",
			code: "change password failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := mustJSON(t, map[string]any{"error": map[string]any{"code": tt.code}})
			c := startUEFIBMC(t, newFakeBF4UEFIBMC(http.StatusBadRequest, body), familyBF4)
			err := c.ChangeBF4UEFIPassword(context.Background(), testBF4OldPassword, testBF4NewPassword)
			var uefiErr *UEFIPasswordError
			if !errors.As(err, &uefiErr) || uefiErr.Code != tt.want {
				t.Fatalf("ChangeBF4UEFIPassword() = %v, want Code %q", err, tt.want)
			}
		})
	}
}

// TestUEFIPasswordRedirectNotFollowed checks that a redirect is not followed, so the passwords are
// never sent again, and that it counts as a change the BMC did not make.
func TestUEFIPasswordRedirectNotFollowed(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		for _, family := range []bfFamily{familyBF3, familyBF4} {
			t.Run(string(family)+" "+http.StatusText(status), func(t *testing.T) {
				bmc := newFakeBF3UEFIBMC(status, "")
				call := func(c *Client) error {
					return c.StageBF3UEFIPassword(context.Background(), testBF3CurrentPassword, testBF3NewPassword)
				}
				if family == familyBF4 {
					bmc = newFakeBF4UEFIBMC(status, "")
					call = func(c *Client) error {
						return c.ChangeBF4UEFIPassword(context.Background(), testBF4OldPassword, testBF4NewPassword)
					}
				}
				bmc.location = redirectTarget
				err := call(startUEFIBMC(t, bmc, family))
				assertAnswered(t, err, ErrUEFIPasswordChangeFailed, status)
				if n := bmc.redirected.Load(); n != 0 {
					t.Fatalf("the client followed the redirect %d times, want never", n)
				}
			})
		}
	}
}

// TestUEFIPasswordCanceledBeforeSending checks that a context that is already done when the System ID
// is memoized means nothing was sent.
func TestUEFIPasswordCanceledBeforeSending(t *testing.T) {
	for _, family := range []bfFamily{familyBF3, familyBF4} {
		t.Run(string(family), func(t *testing.T) {
			bmc := newFakeBF3UEFIBMC(http.StatusOK, `{}`)
			call := func(ctx context.Context, c *Client) error {
				return c.StageBF3UEFIPassword(ctx, testBF3CurrentPassword, testBF3NewPassword)
			}
			if family == familyBF4 {
				bmc = newFakeBF4UEFIBMC(http.StatusOK, `{}`)
				call = func(ctx context.Context, c *Client) error {
					return c.ChangeBF4UEFIPassword(ctx, testBF4OldPassword, testBF4NewPassword)
				}
			}
			c := startUEFIBMC(t, bmc, family)
			c.rememberSystemID(bmc.systemID)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			err := call(ctx, c)
			assertOneClass(t, err, ErrUEFIPasswordNotSent)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("errors.Is(%v, context.Canceled) = false", err)
			}
			if n := bmc.requests.Load(); n != 0 {
				t.Fatalf("the BMC received %d requests, want none", n)
			}
		})
	}
}

// TestUEFIPasswordConnectionFailureIsNotSent checks that a change whose connection or TLS handshake
// fails is reported as not sent, because no request left DPF, and that the cause stays visible.
func TestUEFIPasswordConnectionFailureIsNotSent(t *testing.T) {
	for _, family := range []bfFamily{familyBF3, familyBF4} {
		bmc := newFakeBF3UEFIBMC(http.StatusOK, `{}`)
		call := func(c *Client) error {
			return c.StageBF3UEFIPassword(context.Background(), testBF3CurrentPassword, testBF3NewPassword)
		}
		if family == familyBF4 {
			bmc = newFakeBF4UEFIBMC(http.StatusOK, `{}`)
			call = func(c *Client) error {
				return c.ChangeBF4UEFIPassword(context.Background(), testBF4OldPassword, testBF4NewPassword)
			}
		}

		t.Run(string(family)+" connection refused", func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listening: %v", err)
			}
			address := listener.Addr().String()
			if err := listener.Close(); err != nil {
				t.Fatalf("closing the listener: %v", err)
			}
			c := uefiTestClient("http://"+address, family, http.DefaultTransport.(*http.Transport).Clone())
			c.rememberSystemID(bmc.systemID)

			err = call(c)
			assertOneClass(t, err, ErrUEFIPasswordNotSent)
			var opErr *net.OpError
			if !errors.As(err, &opErr) || opErr.Op != "dial" {
				t.Fatalf("error %v does not keep the dial error", err)
			}
			assertNoSecrets(t, err.Error(), testBF3CurrentPassword, testBF3NewPassword, testBF4OldPassword, testBF4NewPassword)
		})

		t.Run(string(family)+" untrusted certificate", func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(bmc.serve))
			server.Config.ErrorLog = log.New(io.Discard, "", 0)
			server.StartTLS()
			t.Cleanup(server.Close)
			// A transport that does not trust the test server's certificate fails the handshake.
			c := uefiTestClient(server.URL, family, http.DefaultTransport.(*http.Transport).Clone())
			c.rememberSystemID(bmc.systemID)

			err := call(c)
			assertOneClass(t, err, ErrUEFIPasswordNotSent)
			var certErr *tls.CertificateVerificationError
			if !errors.As(err, &certErr) {
				t.Fatalf("error %v does not keep the certificate error", err)
			}
			if n := bmc.requests.Load(); n != 0 {
				t.Fatalf("the BMC received %d requests, want none", n)
			}
		})

		t.Run(string(family)+" certificate refused by DPF's own verification", func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(bmc.serve))
			server.Config.ErrorLog = log.New(io.Discard, "", 0)
			server.StartTLS()
			t.Cleanup(server.Close)
			// The TLS settings DPF uses for a BMC, with a DPF CA that did not sign the test server's
			// certificate: the handshake fails with ErrBMCServerCertUntrusted, not a Go certificate error.
			cfg, err := newRedfishTLSConfig(x509.NewCertPool(), nil, false, "127.0.0.1")
			if err != nil {
				t.Fatalf("building the TLS settings: %v", err)
			}
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.TLSClientConfig = cfg
			c := uefiTestClient(server.URL, family, transport)
			c.rememberSystemID(bmc.systemID)

			err = call(c)
			assertOneClass(t, err, ErrUEFIPasswordNotSent)
			if !IsBMCServerCertUntrusted(err) {
				t.Fatalf("error %v does not keep the certificate error", err)
			}
			if n := bmc.requests.Load(); n != 0 {
				t.Fatalf("the BMC received %d requests, want none", n)
			}
		})

		t.Run(string(family)+" TLS handshake timeout", func(t *testing.T) {
			// A server that accepts connections and never answers the TLS handshake.
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listening: %v", err)
			}
			var mu sync.Mutex
			var conns []net.Conn
			t.Cleanup(func() {
				_ = listener.Close()
				mu.Lock()
				defer mu.Unlock()
				for _, conn := range conns {
					_ = conn.Close()
				}
			})
			go func() {
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					mu.Lock()
					conns = append(conns, conn)
					mu.Unlock()
				}
			}()
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.TLSHandshakeTimeout = 100 * time.Millisecond
			c := uefiTestClient("https://"+listener.Addr().String(), family, transport)
			c.rememberSystemID(bmc.systemID)

			err = call(c)
			assertOneClass(t, err, ErrUEFIPasswordNotSent)
			var netErr net.Error
			if !errors.As(err, &netErr) || !netErr.Timeout() {
				t.Fatalf("error %v does not keep the handshake timeout", err)
			}
		})
	}
}

// uefiChangeCall returns the System ID of a BMC of family and the call that sends it a change.
func uefiChangeCall(family bfFamily) (string, func(*Client) error) {
	if family == familyBF4 {
		return newFakeBF4UEFIBMC(0, "").systemID, func(c *Client) error {
			return c.ChangeBF4UEFIPassword(context.Background(), testBF4OldPassword, testBF4NewPassword)
		}
	}
	return newFakeBF3UEFIBMC(0, "").systemID, func(c *Client) error {
		return c.StageBF3UEFIPassword(context.Background(), testBF3CurrentPassword, testBF3NewPassword)
	}
}

// cutOffAnswer is a transport that answers status and the start of a body, then fails the body read,
// as a BMC that drops the connection while it answers. It uses read_test.go's helpers.
func cutOffAnswer(status int) readTransportFunc {
	return func(r *http.Request) (*http.Response, error) {
		body := io.MultiReader(strings.NewReader(`{"error":`), readFunc(func([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }))
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(body), Request: r}, nil
	}
}

// TestUEFIPasswordTruncatedAnswer checks that a status the BMC sends before it processes a change
// still counts when the rest of the answer is lost, and that a cut-off 401 still drops idle
// connections.
func TestUEFIPasswordTruncatedAnswer(t *testing.T) {
	for _, family := range []bfFamily{familyBF3, familyBF4} {
		for _, status := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusUnauthorized} {
			t.Run(string(family)+" "+http.StatusText(status), func(t *testing.T) {
				systemID, call := uefiChangeCall(family)
				counter := &closeCounter{RoundTripper: http.DefaultTransport.(*http.Transport).Clone()}
				c := uefiTestClient("https://bmc.invalid", family, counter)
				c.rememberSystemID(systemID)
				c.changeClient().GetClient().Transport = cutOffAnswer(status)

				err := call(c)
				if status != http.StatusUnauthorized {
					assertAnswered(t, err, ErrUEFIPasswordNotSent, status)
					return
				}
				assertOneClass(t, err, ErrUEFIPasswordOutcomeUnknown)
				if counter.closes.Load() == 0 {
					t.Fatal("a cut-off 401 did not drop the idle connections")
				}
			})
		}
	}
}

// cutOffStaleSystem makes client cut off its answers for requests to the System "Stale_System", as a
// BMC whose 404 loses its body, and passes every other request on.
func cutOffStaleSystem(client *resty.Client) {
	next := client.GetClient().Transport
	client.GetClient().Transport = readTransportFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/Stale_System/") {
			return cutOffAnswer(http.StatusNotFound)(r)
		}
		return next.RoundTrip(r)
	})
}

// TestUEFIPasswordStaleSystemIDCutOff404 checks that a 404 whose body is cut off still counts as a
// 404: a memoized System ID is retried once with a fresh one, for a change and for the BF3 pending
// check.
func TestUEFIPasswordStaleSystemIDCutOff404(t *testing.T) {
	for _, family := range []bfFamily{familyBF3, familyBF4} {
		t.Run(string(family)+" change", func(t *testing.T) {
			bmc := newFakeBF3UEFIBMC(http.StatusOK, `{}`)
			if family == familyBF4 {
				bmc = newFakeBF4UEFIBMC(http.StatusOK, `{}`)
			}
			_, call := uefiChangeCall(family)
			c := startUEFIBMC(t, bmc, family)
			c.rememberSystemID("Stale_System")
			cutOffStaleSystem(c.changeClient())

			if err := call(c); err != nil {
				t.Fatalf("change with a stale System ID = %v, want nil after the retry", err)
			}
			if n := bmc.actionRequests.Load(); n != 1 {
				t.Fatalf("the change reached the fresh ID %d times, want once", n)
			}
			if id, _ := c.cachedIDs(); id != bmc.systemID {
				t.Fatalf("memoized System ID = %q, want %q", id, bmc.systemID)
			}
		})
	}

	t.Run("BF3 pending check", func(t *testing.T) {
		bmc := &fakeUEFIBMC{
			systemID: "Bluefield",
			path:     "/redfish/v1/Systems/Bluefield/Bios/Settings",
			method:   http.MethodGet,
			status:   http.StatusOK,
			body:     `{"Attributes":{"UefiPassword":"x"}}`,
		}
		c := startUEFIBMC(t, bmc, familyBF3)
		c.rememberSystemID("Stale_System")
		cutOffStaleSystem(c.readClient())

		pending, err := c.BF3UEFIPasswordPending(context.Background())
		if err != nil || !pending {
			t.Fatalf("BF3UEFIPasswordPending() = %v, %v, want true after the retry", pending, err)
		}
		if id, _ := c.cachedIDs(); id != bmc.systemID {
			t.Fatalf("memoized System ID = %q, want %q", id, bmc.systemID)
		}
	})
}

// TestUEFIPasswordCredentialFailureClosesIdleConnections checks that a credential 401 drops idle
// connections, as read does, and that an answer about the UEFI password does not.
func TestUEFIPasswordCredentialFailureClosesIdleConnections(t *testing.T) {
	stage := func(c *Client) error {
		return c.StageBF3UEFIPassword(context.Background(), testBF3CurrentPassword, testBF3NewPassword)
	}
	change := func(c *Client) error {
		return c.ChangeBF4UEFIPassword(context.Background(), testBF4OldPassword, testBF4NewPassword)
	}
	tests := []struct {
		name       string
		bmc        *fakeUEFIBMC
		family     bfFamily
		call       func(*Client) error
		wantClosed bool
	}{
		{
			name:       "BF3 credential 401",
			bmc:        newFakeBF3UEFIBMC(http.StatusUnauthorized, ""),
			family:     familyBF3,
			call:       stage,
			wantClosed: true,
		},
		{
			name:   "BF3 refusal",
			bmc:    newFakeBF3UEFIBMC(http.StatusBadRequest, `{}`),
			family: familyBF3,
			call:   stage,
		},
		{
			name:       "BF4 credential 401",
			bmc:        newFakeBF4UEFIBMC(http.StatusUnauthorized, ""),
			family:     familyBF4,
			call:       change,
			wantClosed: true,
		},
		{
			name:   "BF4 UEFI password 401",
			bmc:    newFakeBF4UEFIBMC(http.StatusUnauthorized, bf4UnauthorizedRejection(bf4ChangePasswordFailed)),
			family: familyBF4,
			call:   change,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, counter := startUEFIBMCCountingCloses(t, tt.bmc, tt.family)
			_ = tt.call(c)
			if closed := counter.closes.Load() > 0; closed != tt.wantClosed {
				t.Fatalf("idle connections closed = %v, want %v", closed, tt.wantClosed)
			}
		})
	}
}

// TestUEFIPasswordRequestErrorKeepsOnlyRegistryIDs checks that a credential failure keeps the error
// code and the MessageIds only when they have the shape of a registry MessageId.
func TestUEFIPasswordRequestErrorKeepsOnlyRegistryIDs(t *testing.T) {
	body := `{"error":{"code":"Pass_word12345","@Message.ExtendedInfo":[` +
		`{"MessageId":"Base.1.18.1.InsufficientPrivilege"},{"MessageId":"Pass.word_1234"}]}}`
	c := startUEFIBMC(t, newFakeBF3UEFIBMC(http.StatusForbidden, body), familyBF3)
	err := c.StageBF3UEFIPassword(context.Background(), testBF3CurrentPassword, testBF3NewPassword)
	var requestErr *RequestError
	if !errors.As(err, &requestErr) {
		t.Fatalf("StageBF3UEFIPassword() = %v, want a *RequestError", err)
	}
	if requestErr.Code != "" || len(requestErr.MessageIDs) != 1 ||
		requestErr.MessageIDs[0] != "Base.1.18.1.InsufficientPrivilege" {
		t.Fatalf("RequestError keeps Code %q and MessageIDs %v, want only the registry MessageId",
			requestErr.Code, requestErr.MessageIDs)
	}
}

// TestBF3UEFIPasswordPendingUnsupportedAndStale checks that a BF3 BMC without pending BIOS settings is
// unsupported, and that a 404 for a memoized System ID is read once more with a fresh one.
func TestBF3UEFIPasswordPendingUnsupportedAndStale(t *testing.T) {
	const settingsPath = "/redfish/v1/Systems/Bluefield/Bios/Settings"
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			bmc := &fakeUEFIBMC{systemID: "Bluefield", path: settingsPath, method: http.MethodGet, status: status}
			c := startUEFIBMC(t, bmc, familyBF3)
			pending, err := c.BF3UEFIPasswordPending(context.Background())
			if pending {
				t.Fatal("BF3UEFIPasswordPending() = true for a BMC without pending settings")
			}
			assertAnswered(t, err, ErrUEFIPasswordUnsupported, status)
		})
	}

	t.Run("stale System ID", func(t *testing.T) {
		bmc := &fakeUEFIBMC{
			systemID: "Bluefield",
			path:     settingsPath,
			method:   http.MethodGet,
			status:   http.StatusOK,
			body:     `{"Attributes":{"UefiPassword":"x"}}`,
		}
		c := startUEFIBMC(t, bmc, familyBF3)
		c.rememberSystemID("Stale_System")
		pending, err := c.BF3UEFIPasswordPending(context.Background())
		if err != nil || !pending {
			t.Fatalf("BF3UEFIPasswordPending() = %v, %v, want true after the retry", pending, err)
		}
		if id, _ := c.cachedIDs(); id != bmc.systemID {
			t.Fatalf("memoized System ID = %q, want %q", id, bmc.systemID)
		}
	})
}

// TestUEFIPasswordChangeDoesNotWaitForReads checks that a change does not use the read client's
// capped connections: with every read connection busy, the change still goes out at once.
func TestUEFIPasswordChangeDoesNotWaitForReads(t *testing.T) {
	bmc := newFakeBF3UEFIBMC(http.StatusOK, `{}`)
	bmc.systemsDelay = 5 * time.Second
	c := startUEFIBMC(t, bmc, familyBF3)
	c.rememberSystemID(bmc.systemID)

	readCtx, stopReads := context.WithCancel(context.Background())
	var reads sync.WaitGroup
	for range readMaxConnsPerHost {
		reads.Add(1)
		go func() {
			defer reads.Done()
			_, _, _ = c.GetSystems(readCtx)
		}()
	}
	defer func() {
		stopReads()
		reads.Wait()
	}()
	for start := time.Now(); bmc.systemsRequests.Load() < readMaxConnsPerHost; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("the slow reads did not reach the BMC")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := c.StageBF3UEFIPassword(ctx, testBF3CurrentPassword, testBF3NewPassword); err != nil {
		t.Fatalf("StageBF3UEFIPassword() with every read connection busy = %v, want nil", err)
	}
}
