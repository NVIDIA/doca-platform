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

package netutils

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/apimachinery/pkg/util/httpstream/spdy"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

// newExecExecutor keeps HTTP cancellation active until the SPDY upgrade completes.
func newExecExecutor(config *rest.Config, target *url.URL) (remotecommand.Executor, error) {
	cfg := rest.CopyConfig(config)
	cfg.NextProtos = []string{"http/1.1"}
	roundTripper, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, err
	}
	transport := &execTransport{RoundTripper: roundTripper}
	executor, err := remotecommand.NewSPDYExecutorForTransports(transport, transport, http.MethodPost, target)
	if err != nil {
		return nil, err
	}
	return executor, nil
}

// execTransport upgrades one request using the configured HTTP, TLS and proxy transport.
type execTransport struct {
	http.RoundTripper
	conn net.Conn
	body io.ReadCloser
}

// RoundTrip records the connection while net/http handles handshake cancellation.
func (t *execTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set(httpstream.HeaderConnection, httpstream.HeaderUpgrade)
	req.Header.Set(httpstream.HeaderUpgrade, spdy.HeaderSpdy31)
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { t.conn = info.Conn }}
	response, err := t.RoundTripper.RoundTrip(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusSwitchingProtocols {
		// Negotiate closes the response body on return; the SPDY connection owns it.
		t.body = response.Body
		response.Body = io.NopCloser(response.Body)
	}
	return response, nil
}

// NewConnection hands the upgraded connection, including buffered bytes, to SPDY.
func (t *execTransport) NewConnection(response *http.Response) (httpstream.Connection, error) {
	if response.StatusCode != http.StatusSwitchingProtocols ||
		!strings.Contains(strings.ToLower(response.Header.Get(httpstream.HeaderConnection)), "upgrade") ||
		!strings.Contains(strings.ToLower(response.Header.Get(httpstream.HeaderUpgrade)), strings.ToLower(spdy.HeaderSpdy31)) || t.conn == nil {
		_ = response.Body.Close()
		if t.body != nil {
			_ = t.body.Close()
		}
		return nil, fmt.Errorf("unable to upgrade pod exec connection: %s", response.Status)
	}
	connection, err := spdy.NewClientConnectionWithPings(&execConn{
		Conn: t.conn,
		body: t.body,
	}, 5*time.Second)
	if err != nil {
		return nil, err
	}
	return connection, nil
}

// execConn preserves bytes buffered by net/http when switching protocols.
type execConn struct {
	net.Conn
	body io.ReadCloser
}

// Read drains the upgrade response's buffered data before reading the connection.
func (c *execConn) Read(p []byte) (int, error) { return c.body.Read(p) }

// Close releases the upgraded HTTP response and its connection.
func (c *execConn) Close() error { return c.body.Close() }
