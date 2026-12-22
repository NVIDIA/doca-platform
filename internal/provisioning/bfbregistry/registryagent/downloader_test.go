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

package registryagent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	httputil "github.com/nvidia/doca-platform/internal/provisioning/utils/http"

	"k8s.io/apimachinery/pkg/types"
)

func TestHTTPDownloaderTimesOutWhenResponseBodyStalls(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "2")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("a")); err != nil {
			return
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()

	destination := filepath.Join(t.TempDir(), "download")
	if err := os.WriteFile(destination, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := (HTTPDownloader{bodyIdleTimeout: 50 * time.Millisecond}).Download(
		context.Background(),
		server.URL,
		destination,
	)
	if err == nil {
		t.Fatal("expected stalled response body to time out")
	}
	if !isRecoverableDownloadError(err) {
		t.Fatalf("body timeout should be recoverable: %v", err)
	}
}

func TestHTTPDownloaderBoundsStalledUnexpectedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "2")
		w.WriteHeader(http.StatusBadGateway)
		if _, err := w.Write([]byte("a")); err != nil {
			return
		}
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()

	destination := filepath.Join(t.TempDir(), "download")
	if err := os.WriteFile(destination, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	err := (HTTPDownloader{
		unexpectedResponseTimeout: 50 * time.Millisecond,
	}).Download(context.Background(), server.URL, destination)
	if err == nil {
		t.Fatal("expected stalled error response to fail")
	}
	statusErr := &httputil.StatusError{}
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusBadGateway {
		t.Fatalf("error = %v, want HTTP 502 status error", err)
	}
	if !isRecoverableDownloadError(err) {
		t.Fatalf("HTTP 502 should remain recoverable: %v", err)
	}
}

func TestHTTPDownloaderAllowsResponseBodyProgress(t *testing.T) {
	const chunks = 6
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(chunks))
		w.WriteHeader(http.StatusOK)
		for range chunks {
			if _, err := w.Write([]byte("a")); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(40 * time.Millisecond)
		}
	}))
	defer server.Close()

	destination := filepath.Join(t.TempDir(), "download")
	if err := os.WriteFile(destination, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (HTTPDownloader{bodyIdleTimeout: 150 * time.Millisecond}).Download(
		context.Background(),
		server.URL,
		destination,
	); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if len(content) != chunks {
		t.Fatalf("downloaded %d bytes, want %d", len(content), chunks)
	}
}

func TestRecoverableDownloadHTTPStatus(t *testing.T) {
	tests := []struct {
		statusCode  int
		recoverable bool
	}{
		{statusCode: http.StatusBadGateway, recoverable: true},
		{statusCode: http.StatusServiceUnavailable, recoverable: true},
		{statusCode: http.StatusGatewayTimeout, recoverable: true},
		{statusCode: http.StatusNotFound, recoverable: false},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.statusCode), func(t *testing.T) {
			err := fmt.Errorf("download failed: %w", &httputil.StatusError{
				StatusCode: tt.statusCode,
			})
			if got := isRecoverableDownloadError(err); got != tt.recoverable {
				t.Fatalf("HTTP %d recoverable = %t, want %t",
					tt.statusCode, got, tt.recoverable)
			}
		})
	}
}

func TestTerminalDownloadTaskDoesNotRestart(t *testing.T) {
	uid := types.UID("terminal-download")
	manager := &downloadTaskManager{tasks: map[types.UID]*downloadTask{
		uid: {
			uid:         uid,
			exhausted:   true,
			recoverable: false,
		},
	}}
	if manager.restartAfterFailure(context.Background(), uid) {
		t.Fatal("terminal download task should not restart")
	}
}
