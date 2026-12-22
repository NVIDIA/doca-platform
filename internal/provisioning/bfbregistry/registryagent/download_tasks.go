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

	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/util/future"
	httputil "github.com/nvidia/doca-platform/internal/provisioning/utils/http"

	"k8s.io/apimachinery/pkg/types"
)

const maxDownloadAttempts = 4 // one initial attempt and three immediate retries

type downloadTask struct {
	uid      types.UID
	resource types.NamespacedName
	fileName string
	url      string

	attempts int
	future   *future.Future
	cancel   context.CancelFunc

	exhausted   bool
	recoverable bool
	message     string
}

type taskResult struct {
	temporaryPath string
}

type taskState int

const (
	taskRunning taskState = iota
	taskSucceeded
	taskFailed
	taskCanceled
)

type taskOutcome struct {
	state         taskState
	temporaryPath string
	recoverable   bool
	message       string
}

type downloadTaskManager struct {
	files        *FileStore
	downloader   Downloader
	artifactName string
	tasks        map[types.UID]*downloadTask
}

func newDownloadTaskManager(
	files *FileStore,
	downloader Downloader,
	artifactName string,
) *downloadTaskManager {
	return &downloadTaskManager{
		files:        files,
		downloader:   downloader,
		artifactName: artifactName,
		tasks:        map[types.UID]*downloadTask{},
	}
}

func (m *downloadTaskManager) get(uid types.UID) *downloadTask {
	return m.tasks[uid]
}

func (m *downloadTaskManager) start(
	ctx context.Context,
	uid types.UID,
	resource types.NamespacedName,
	fileName, url string,
) {
	task := &downloadTask{uid: uid, resource: resource, fileName: fileName, url: url}
	m.tasks[uid] = task
	m.startAttempt(ctx, task)
}

func (m *downloadTaskManager) startAttempt(ctx context.Context, task *downloadTask) {
	task.attempts++
	taskCtx, cancel := context.WithCancel(ctx)
	task.cancel = cancel
	task.future = future.New(func() (any, error) {
		temporaryPath, err := m.files.createTemporary(task.fileName)
		if err != nil {
			return taskResult{}, err
		}
		err = m.downloader.Download(taskCtx, task.url, temporaryPath)
		return taskResult{temporaryPath: temporaryPath}, err
	}, nil)
}

func (m *downloadTaskManager) poll(ctx context.Context, task *downloadTask) taskOutcome {
	if task.exhausted {
		return taskOutcome{
			state:       taskFailed,
			recoverable: task.recoverable,
			message:     task.message,
		}
	}
	if task.future.GetState() != future.Ready {
		return taskOutcome{state: taskRunning}
	}

	resultValue, err := task.future.GetResult()
	result, _ := resultValue.(taskResult)
	task.cancel = nil
	if err == nil {
		return taskOutcome{state: taskSucceeded, temporaryPath: result.temporaryPath}
	}
	_ = m.files.removeTemporary(result.temporaryPath)
	if errors.Is(err, context.Canceled) {
		return taskOutcome{state: taskCanceled}
	}
	if task.attempts < maxDownloadAttempts {
		m.startAttempt(ctx, task)
		return taskOutcome{state: taskRunning}
	}

	task.exhausted = true
	task.recoverable = isRecoverableDownloadError(err)
	task.message = truncateMessage(fmt.Sprintf(
		"download %s failed after %d attempts: %v",
		m.artifactName, maxDownloadAttempts, err))
	return taskOutcome{
		state:       taskFailed,
		recoverable: task.recoverable,
		message:     task.message,
	}
}

func isRecoverableDownloadError(err error) bool {
	if cutil.IsRecoverableIOError(err) {
		return true
	}
	var statusErr *httputil.StatusError
	if !errors.As(err, &statusErr) {
		return false
	}
	switch statusErr.StatusCode {
	case http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func (m *downloadTaskManager) restartAfterFailure(ctx context.Context, uid types.UID) bool {
	task := m.tasks[uid]
	if task == nil || !task.exhausted || !task.recoverable {
		return false
	}
	task.attempts = 0
	task.exhausted = false
	task.recoverable = false
	task.message = ""
	m.startAttempt(ctx, task)
	return true
}

// cancelAndWait requests cancellation and reports whether the task has stopped.
// The task stays in the map until its Future completes so its temporary file
// cannot be created again after cleanup.
func (m *downloadTaskManager) cancelAndWait(uid types.UID) (bool, error) {
	task := m.tasks[uid]
	if task == nil {
		return true, nil
	}
	if task.cancel != nil {
		task.cancel()
	}
	if task.future.GetState() != future.Ready {
		return false, nil
	}
	resultValue, _ := task.future.GetResult()
	result, _ := resultValue.(taskResult)
	if err := m.files.removeTemporary(result.temporaryPath); err != nil {
		return false, err
	}
	delete(m.tasks, uid)
	return true, nil
}

func (m *downloadTaskManager) cancelAndWaitForResource(key types.NamespacedName) (bool, error) {
	stopped := true
	for uid, task := range m.tasks {
		if task.resource != key {
			continue
		}
		taskStopped, err := m.cancelAndWait(uid)
		if err != nil {
			return false, err
		}
		stopped = stopped && taskStopped
	}
	return stopped, nil
}

func (m *downloadTaskManager) delete(uid types.UID) {
	delete(m.tasks, uid)
}

func truncateMessage(message string) string {
	const maxRunes = 512
	runes := []rune(message)
	if len(runes) <= maxRunes {
		return message
	}
	return string(runes[:maxRunes])
}
