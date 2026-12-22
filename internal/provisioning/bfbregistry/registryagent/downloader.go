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
	"io"
	"os"
	"time"

	httputil "github.com/nvidia/doca-platform/internal/provisioning/utils/http"
)

const (
	responseBodyIdleTimeout   = 5 * time.Minute
	unexpectedResponseTimeout = 5 * time.Minute
)

// Downloader writes a URL to destination. The destination is always a temporary
// file; only the serialized reconciler moves it to the final path.
type Downloader interface {
	Download(ctx context.Context, url, destination string) error
}

// HTTPDownloader streams HTTP response bodies into temporary artifact files.
type HTTPDownloader struct {
	bodyIdleTimeout           time.Duration
	unexpectedResponseTimeout time.Duration
}

// Download fetches url into the existing temporary destination and syncs the completed file.
func (d HTTPDownloader) Download(ctx context.Context, url, destination string) error {
	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()

	// Match the existing BFB controller: retry the initial HTTP connection three
	// times, then let the reconcile-level retry budget handle a failed task.
	requestCtx, cancelRequest := context.WithCancelCause(ctx)
	defer cancelRequest(nil)
	statusTimeout := d.unexpectedResponseTimeout
	if statusTimeout <= 0 {
		statusTimeout = unexpectedResponseTimeout
	}
	statusTimeoutErr := &unexpectedResponseTimeoutError{timeout: statusTimeout}
	statusTimer := time.AfterFunc(statusTimeout, func() {
		cancelRequest(statusTimeoutErr)
	})
	resp, err := httputil.DoRequestWithRetry(requestCtx, "GET", url, 3, time.Second)
	statusTimer.Stop()
	if err != nil {
		var statusErr *httputil.StatusError
		if errors.Is(context.Cause(requestCtx), statusTimeoutErr) &&
			!errors.As(err, &statusErr) {
			return statusTimeoutErr
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if errors.Is(context.Cause(requestCtx), statusTimeoutErr) {
		return statusTimeoutErr
	}

	idleTimeout := d.bodyIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = responseBodyIdleTimeout
	}
	written, err := copyWithBodyIdleTimeout(
		requestCtx,
		file,
		resp.Body,
		idleTimeout,
		cancelRequest,
	)
	if err != nil {
		return fmt.Errorf("read BFB response: %w", err)
	}
	if resp.ContentLength > 0 && written != resp.ContentLength {
		return fmt.Errorf("downloaded file size mismatch: expected %d bytes, got %d bytes", resp.ContentLength, written)
	}
	if err := file.Sync(); err != nil {
		return err
	}
	return file.Close()
}

type unexpectedResponseTimeoutError struct {
	timeout time.Duration
}

func (e *unexpectedResponseTimeoutError) Error() string {
	return fmt.Sprintf("HTTP response status handling exceeded %s", e.timeout)
}

func (*unexpectedResponseTimeoutError) Timeout() bool   { return true }
func (*unexpectedResponseTimeoutError) Temporary() bool { return true }

type responseBodyTimeoutError struct {
	timeout time.Duration
}

func (e *responseBodyTimeoutError) Error() string {
	return fmt.Sprintf("response body made no progress for %s", e.timeout)
}

func (*responseBodyTimeoutError) Timeout() bool   { return true }
func (*responseBodyTimeoutError) Temporary() bool { return true }

type progressReader struct {
	reader   io.Reader
	progress chan<- struct{}
}

func (r progressReader) Read(buffer []byte) (int, error) {
	n, err := r.reader.Read(buffer)
	if n > 0 {
		select {
		case r.progress <- struct{}{}:
		default:
		}
	}
	return n, err
}

func copyWithBodyIdleTimeout(
	ctx context.Context,
	destination io.Writer,
	source io.Reader,
	idleTimeout time.Duration,
	cancel context.CancelCauseFunc,
) (int64, error) {
	progress := make(chan struct{}, 1)
	finished := make(chan struct{})
	watcherDone := make(chan struct{})
	timeoutErr := &responseBodyTimeoutError{timeout: idleTimeout}
	go func() {
		defer close(watcherDone)
		timer := time.NewTimer(idleTimeout)
		defer timer.Stop()
		for {
			select {
			case <-progress:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(idleTimeout)
			case <-timer.C:
				cancel(timeoutErr)
				return
			case <-finished:
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	written, err := io.Copy(destination, progressReader{reader: source, progress: progress})
	close(finished)
	<-watcherDone
	if errors.Is(context.Cause(ctx), timeoutErr) {
		return written, timeoutErr
	}
	return written, err
}
