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
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/apimachinery/pkg/util/httpstream/spdy"
	remoteconstants "k8s.io/apimachinery/pkg/util/remotecommand"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
)

// TestPingPayloadSize checks IPv4 and IPv6 header sizes at the MTU boundary.
func TestPingPayloadSize(t *testing.T) {
	for _, tt := range []struct {
		name, destination string
		mtu, want         int
	}{
		{"IPv4", "192.0.2.1", 1450, 1422},
		{"IPv6", "fd00::1", 1430, 1382},
		{"mapped IPv4", "::ffff:192.0.2.1", 1450, 1422},
		{"IPv4 minimum", "192.0.2.1", 28, 0},
		{"IPv6 minimum", "fd00::1", 48, 0},
		{"IPv6 below header size", "fd00::1", 47, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := pingPayloadSize(tt.mtu, tt.destination); got != tt.want {
				t.Fatalf("payload=%d, want %d", got, tt.want)
			}
		})
	}
}

// TestExecStreamsAfterUpgrade checks SPDY output with authentication, TLS and a proxy.
func TestExecStreamsAfterUpgrade(t *testing.T) {
	for _, mode := range []string{"HTTP", "TLS", "proxy"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test-token" {
					t.Error("exec lost its authentication header")
				}
				serveExec(t, w, r, "streamed output", "", 0)
			}))
			cfg := &rest.Config{BearerToken: "test-token"}
			if mode == "TLS" {
				server.EnableHTTP2 = true
				server.StartTLS()
				cfg.CAData = pem.EncodeToMemory(&pem.Block{
					Type:  "CERTIFICATE",
					Bytes: server.Certificate().Raw,
				})
			} else {
				server.Start()
			}
			defer server.Close()
			cfg.Host = server.URL
			var proxied atomic.Bool
			if mode == "proxy" {
				target, err := url.Parse(server.URL)
				if err != nil {
					t.Fatal(err)
				}
				forward := httputil.NewSingleHostReverseProxy(target)
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					proxied.Store(true)
					forward.ServeHTTP(w, r)
				}))
				defer proxy.Close()
				proxyURL, err := url.Parse(proxy.URL)
				if err != nil {
					t.Fatal(err)
				}
				cfg.Proxy = func(*http.Request) (*url.URL, error) { return proxyURL, nil }
			}
			api, err := corev1client.NewForConfig(cfg)
			if err != nil {
				t.Fatal(err)
			}
			output, err := executeCommandOnce(api.RESTClient().(*rest.RESTClient), cfg, "test", "probe", []string{"true"}, WithExecTimeout(3*time.Second))
			if err != nil || output != "streamed output" {
				t.Fatalf("streaming after upgrade failed: output=%q error=%v", output, err)
			}
			if mode == "proxy" && !proxied.Load() {
				t.Error("exec bypassed the configured proxy")
			}
			if cfg.NextProtos != nil || cfg.Insecure {
				t.Error("exec changed the caller's TLS configuration")
			}
		})
	}
}

// TestMTUFailureRetriesUnexpectedResults rejects successful pings and unrelated failures.
func TestMTUFailureRetriesUnexpectedResults(t *testing.T) {
	for _, tt := range []struct {
		name           string
		destination    string
		firstOutput    string
		firstExitCode  int
		expectedOutput string
	}{
		{
			name:           "IPv4 rejects a successful ping",
			destination:    "192.0.2.1",
			firstOutput:    "ping: local error: message too long, mtu=1430",
			firstExitCode:  0,
			expectedOutput: "ping: local error: message too long, mtu=1430",
		},
		{
			name:           "IPv6 rejects an unrelated failure",
			destination:    "fd00::1",
			firstOutput:    "unrelated error",
			firstExitCode:  1,
			expectedOutput: "ping: local error: message too long, mtu: 1430",
		},
		{
			name:           "IPv6 rejects a different MTU with the same prefix",
			destination:    "fd00::1",
			firstOutput:    "ping: local error: message too long, mtu: 14300",
			firstExitCode:  1,
			expectedOutput: "ping: local error: message too long, mtu: 1430",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gomega.RegisterTestingT(t)
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) == 1 {
					serveExec(t, w, r, tt.firstOutput, "", tt.firstExitCode)
					return
				}
				serveExec(t, w, r, "", tt.expectedOutput, 1)
			}))
			defer server.Close()
			cfg := &rest.Config{Host: server.URL}
			api, err := corev1client.NewForConfig(cfg)
			if err != nil {
				t.Fatal(err)
			}
			restClient := api.RESTClient().(*rest.RESTClient)
			AssertPingFailureWithMTU(&restClient, &cfg, "test", "probe", tt.destination, 1431, 1430)
			if attempts.Load() < 2 {
				t.Fatal("negative MTU check accepted an unrelated result")
			}
		})
	}
}

// serveExec returns output and an exit status over the Kubernetes v4 exec protocol.
func serveExec(t *testing.T, w http.ResponseWriter, r *http.Request, stdout, stderr string, exitCode int) {
	t.Helper()
	if _, err := httpstream.Handshake(r, w, []string{remoteconstants.StreamProtocolV4Name}); err != nil {
		t.Errorf("exec protocol handshake: %v", err)
		return
	}
	type incoming struct {
		httpstream.Stream
		ready <-chan struct{}
	}
	streams := make(chan incoming, 3)
	connection := spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(stream httpstream.Stream, ready <-chan struct{}) error {
		streams <- incoming{
			Stream: stream,
			ready:  ready,
		}
		return nil
	})
	if connection == nil {
		t.Error("exec connection did not upgrade")
		return
	}
	defer func() { _ = connection.Close() }()
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	received := map[string]httpstream.Stream{}
	for len(received) < 3 {
		select {
		case stream := <-streams:
			<-stream.ready
			received[stream.Headers().Get(corev1.StreamType)] = stream
		case <-ctx.Done():
			t.Error("exec streams did not open")
			return
		}
	}
	for name, output := range map[string]string{corev1.StreamTypeStdout: stdout, corev1.StreamTypeStderr: stderr} {
		stream := received[name]
		if _, err := io.WriteString(stream, output); err != nil {
			t.Errorf("write exec output: %v", err)
		}
		_ = stream.Close()
	}
	status := metav1.Status{Status: metav1.StatusSuccess}
	if exitCode != 0 {
		status.Status = metav1.StatusFailure
		status.Reason = remoteconstants.NonZeroExitCodeReason
		status.Details = &metav1.StatusDetails{
			Causes: []metav1.StatusCause{{
				Type:    remoteconstants.ExitCodeCauseType,
				Message: strconv.Itoa(exitCode),
			}},
		}
	}
	if err := json.NewEncoder(received[corev1.StreamTypeError]).Encode(status); err != nil {
		t.Errorf("write exec status: %v", err)
	}
	_ = received[corev1.StreamTypeError].Close()
	select {
	case <-connection.CloseChan():
	case <-ctx.Done():
		t.Error("exec connection did not close")
	}
}

// TestExecRespectsCallerCancellation cancels an accepted but stalled upgrade request.
func TestExecRespectsCallerCancellation(t *testing.T) {
	requested := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(requested)
		<-r.Context().Done()
	}))
	defer server.Close()
	defer server.CloseClientConnections()
	cfg := &rest.Config{Host: server.URL}
	api, err := corev1client.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type result struct {
		output string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		output, err := executeCommandOnce(api.RESTClient().(*rest.RESTClient), cfg, "test", "probe", []string{"true"}, WithExecContext(ctx), WithExecTimeout(5*time.Second))
		done <- result{
			output: output,
			err:    err,
		}
	}()
	select {
	case <-requested:
	case <-time.After(2 * time.Second):
		t.Fatal("exec did not reach the server")
	}
	cancel()
	select {
	case got := <-done:
		if got.err == nil || !strings.Contains(got.output, "canceled") {
			t.Fatalf("expected caller cancellation, output=%q error=%v", got.output, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation did not interrupt the upgrade handshake")
	}
}
