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
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-resty/resty/v2"
)

// ReadTimeout is the total budget for a logical read, including prerequisite GETs.
const ReadTimeout = 30 * time.Second
const readConnectTimeout = 10 * time.Second

// readMaxConnsPerHost caps concurrent reads per BMC. A cached client is shared by the DPU and
// DPUDevice controllers, so each keeps the one read connection it had with its own client.
const readMaxConnsPerHost = 2

// ReadContext bounds a logical read, including acquisition and prerequisite GETs.
// Keep the parent context for mutations and status persistence.
func ReadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, ReadTimeout)
}

// RequestError retains the HTTP result independently of a transport/decode failure.
// It deliberately contains neither the response body nor credentials/request URL.
type RequestError struct {
	Operation  string
	StatusCode int
	Code       string
	MessageIDs []string
	Cause      error
}

// Error describes the failure without exposing response bodies or credential-bearing URLs.
func (e *RequestError) Error() string {
	// The wrapped transport error may contain a credential-bearing URL. Preserve it
	// for errors.Is/As, but do not automatically render it into controller logs.
	reason := "unexpected HTTP status"
	if e.Cause != nil {
		reason = "request or response failure"
		if errors.Is(e.Cause, context.DeadlineExceeded) {
			reason = "deadline exceeded"
		} else if errors.Is(e.Cause, context.Canceled) {
			reason = "canceled"
		}
	}
	return fmt.Sprintf("Redfish %s: %s (HTTP %d)", e.Operation, reason, e.StatusCode)
}

// Unwrap preserves the underlying cause for errors.Is and errors.As.
func (e *RequestError) Unwrap() error { return e.Cause }

// HasHTTPStatus only matches a completed HTTP failure, never a partially read
// response whose status happened to be received before a transport error.
func HasHTTPStatus(err error, status int) bool {
	var requestErr *RequestError
	return errors.As(err, &requestErr) && requestErr.Cause == nil && requestErr.StatusCode == status
}

// redfishErrorBody is a Redfish error answer: the error object, and the @Message.ExtendedInfo a BMC
// puts inside it or at the top level.
type redfishErrorBody struct {
	RedfishError
	ExtendedInfo []MessageExtendedInfo `json:"@Message.ExtendedInfo"`
}

// decodeRedfishError decodes a Redfish error answer. ok is false when body is not JSON.
func decodeRedfishError(body []byte) (redfishErrorBody, bool) {
	var payload redfishErrorBody
	if json.Unmarshal(body, &payload) != nil {
		return redfishErrorBody{}, false
	}
	return payload, true
}

// extendedInfo returns the answer's @Message.ExtendedInfo entries: those inside the error object
// first, then those at the top level.
func (b redfishErrorBody) extendedInfo() []MessageExtendedInfo {
	infos := make([]MessageExtendedInfo, 0, len(b.Error.ExtendedInfo)+len(b.ExtendedInfo))
	infos = append(infos, b.Error.ExtendedInfo...)
	return append(infos, b.ExtendedInfo...)
}

// hasMessageIDSuffix reports whether any of ids ends with suffix, such as ".PasswordChangeRequired".
// Redfish MessageIds are matched by suffix, because the registry version in them changes with the
// BMC firmware.
func hasMessageIDSuffix(ids []string, suffix string) bool {
	for _, id := range ids {
		if strings.HasSuffix(id, suffix) {
			return true
		}
	}
	return false
}

// requestError extracts HTTP status and Redfish identifiers without retaining the body.
func requestError(resp *resty.Response, cause error) *RequestError {
	e := &RequestError{Operation: http.MethodGet, Cause: cause}
	if resp == nil || resp.RawResponse == nil {
		return e
	}
	e.StatusCode = resp.StatusCode()
	if payload, ok := decodeRedfishError(resp.Body()); ok {
		e.Code = payload.Error.Code
		for _, info := range payload.extendedInfo() {
			if info.MessageID != "" {
				e.MessageIDs = append(e.MessageIDs, info.MessageID)
			}
		}
	}
	return e
}

// newNoRedirectClient returns a resty client that shares this client's configuration (transport,
// certificate, credentials, headers and tracing) but follows no redirect. adjust, when not nil, may
// replace a clone of the HTTP transport, as reads do to bound their connections.
func (c *Client) newNoRedirectClient(adjust func(*http.Transport) *http.Transport) *resty.Client {
	hc := *c.Client.GetClient()
	if transport, ok := hc.Transport.(*http.Transport); ok && adjust != nil {
		hc.Transport = adjust(transport.Clone())
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client := resty.NewWithClient(&hc).SetBaseURL(c.BaseURL)
	c.installRedfishTracing(client)
	client.Header = c.Header.Clone()
	if c.UserInfo != nil {
		client.SetBasicAuth(c.UserInfo.Username, c.UserInfo.Password)
	}
	return client
}

// readClient is initialized once, before any read, from the immutable client
// configuration. Its transport/deadlines never modify the mutation client.
func (c *Client) readClient() *resty.Client {
	c.readOnce.Do(func() {
		c.reader = c.newNoRedirectClient(func(transport *http.Transport) *http.Transport {
			transport.DialContext = (&net.Dialer{Timeout: readConnectTimeout, KeepAlive: 30 * time.Second}).DialContext
			transport.TLSHandshakeTimeout = readConnectTimeout
			transport.MaxConnsPerHost = readMaxConnsPerHost
			transport.MaxIdleConnsPerHost = readMaxConnsPerHost
			return transport
		})
	})
	return c.reader
}

// CloseIdleConnections releases this client's idle connections without
// interrupting requests already in progress.
func (c *Client) CloseIdleConnections() {
	c.Client.GetClient().CloseIdleConnections()
	c.readClient().GetClient().CloseIdleConnections()
}

// withCtxErr makes a cancel or deadline visible to errors.Is when it races the
// response and surfaces as a truncated body or a decode error instead.
func withCtxErr(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		return errors.Join(ctxErr, err)
	}
	return err
}

// read performs one bounded GET and decodes a non-null HTTP 200 payload.
// params supplies resty path parameters. The tracing hook reads path before resty substitutes them.
func read[T any](ctx context.Context, c *Client, path string, params ...map[string]string) (*resty.Response, *T, error) {
	// Composite operations supply an earlier shared deadline; this also bounds
	// standalone requests without repeating timeout setup in every GET method.
	ctx, cancel := ReadContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, nil, requestError(nil, err)
	}
	// Collection member links must not send authentication to another host.
	u, err := url.Parse(path)
	if err != nil || u.IsAbs() || u.Host != "" || strings.HasPrefix(path, "//") {
		return nil, nil, requestError(nil, errors.New("expected a relative Redfish resource URI"))
	}
	req := c.readClient().R().SetContext(ctx)
	if len(params) > 0 {
		req.SetPathParams(params[0])
	}
	resp, err := req.Get(path)
	if err != nil {
		return resp, nil, requestError(resp, withCtxErr(ctx, err))
	}
	if resp.StatusCode() != http.StatusOK {
		if resp.StatusCode() == http.StatusNotFound {
			// A 404 is affirmative evidence that some Redfish resource does not resolve, unlike a
			// timeout or a 5xx. This drops both memoized identifiers on any 404, not only on
			// System- or Manager-scoped paths: the cost is one collection GET on the next scoped read.
			c.forgetStableIDs()
		}
		if resp.StatusCode() == http.StatusUnauthorized {
			// The BMC decides mTLS identity at handshake, so a connection it rejected stays
			// rejected even after the trust problem is fixed. Drop it; the next read handshakes anew.
			c.CloseIdleConnections()
		}
		return resp, nil, requestError(resp, nil)
	}
	var result *T
	if err := json.Unmarshal(resp.Body(), &result); err != nil {
		return resp, nil, requestError(resp, withCtxErr(ctx, err))
	}
	if result == nil {
		return resp, nil, requestError(resp, errors.New("missing required Redfish payload"))
	}
	return resp, result, nil
}
