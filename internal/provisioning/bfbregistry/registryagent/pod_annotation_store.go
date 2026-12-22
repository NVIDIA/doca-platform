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
	"encoding/json"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const podRefreshInterval = 30 * time.Second

// PodAnnotationStore caches and updates annotations on the registry-agent's own Pod.
// Pod is disabled in the manager cache, so refreshes are direct API GETs.
// operationMu keeps each API operation and its corresponding cache update atomic
// with respect to other operations. mu protects short entries and lastGet reads
// and writes.
type PodAnnotationStore struct {
	client client.Client
	key    types.NamespacedName

	operationMu sync.Mutex
	mu          sync.RWMutex
	entries     map[string]string
	lastGet     time.Time
}

// NewPodAnnotationStore creates a cache for annotations on the Pod identified by key.
func NewPodAnnotationStore(
	kubeClient client.Client,
	key types.NamespacedName,
) *PodAnnotationStore {
	return &PodAnnotationStore{client: kubeClient, key: key, entries: map[string]string{}}
}

// Refresh reloads annotations directly from the API server. Unless force is true, a recent
// successful refresh is reused to limit API traffic.
func (s *PodAnnotationStore) Refresh(ctx context.Context, force bool) error {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()

	s.mu.RLock()
	recent := !s.lastGet.IsZero() && time.Since(s.lastGet) < podRefreshInterval
	s.mu.RUnlock()
	if !force && recent {
		return nil
	}

	pod := &corev1.Pod{}
	if err := s.client.Get(ctx, s.key, pod); err != nil {
		return fmt.Errorf("get own Pod %s: %w", s.key, err)
	}
	entries := make(map[string]string, len(pod.Annotations))
	for key, value := range pod.Annotations {
		entries[key] = value
	}
	s.mu.Lock()
	s.entries = entries
	s.lastGet = time.Now()
	s.mu.Unlock()
	return nil
}

// Annotations returns a copy of the cached Pod annotations.
func (s *PodAnnotationStore) Annotations() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make(map[string]string, len(s.entries))
	for key, value := range s.entries {
		result[key] = value
	}
	return result
}

// Value returns the cached value for key.
func (s *PodAnnotationStore) Value(key string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	value, ok := s.entries[key]
	return value, ok
}

// Set patches key to value on the Pod and updates the local cache after the patch succeeds.
func (s *PodAnnotationStore) Set(ctx context.Context, key, value string) error {
	return s.patch(ctx, key, &value)
}

// Delete removes key from the Pod and updates the local cache after the patch succeeds.
func (s *PodAnnotationStore) Delete(ctx context.Context, key string) error {
	return s.patch(ctx, key, nil)
}

func (s *PodAnnotationStore) patch(ctx context.Context, key string, value *string) error {
	s.operationMu.Lock()
	defer s.operationMu.Unlock()

	annotations := map[string]any{key: nil}
	if value != nil {
		annotations[key] = *value
	}
	payload, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"annotations": annotations},
	})
	if err != nil {
		return fmt.Errorf("build Pod annotation patch: %w", err)
	}
	pod := &corev1.Pod{}
	pod.Namespace = s.key.Namespace
	pod.Name = s.key.Name
	if err := s.client.Patch(ctx, pod, client.RawPatch(types.MergePatchType, payload)); err != nil {
		return fmt.Errorf("patch own Pod annotation %q: %w", key, err)
	}

	s.mu.Lock()
	if value == nil {
		delete(s.entries, key)
	} else {
		s.entries[key] = *value
	}
	s.mu.Unlock()
	return nil
}
