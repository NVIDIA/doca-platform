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

package bfbregistry

import (
	"encoding/json"
	"errors"
	"fmt"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// BFBAnnotation is the value of the annotation that a registry replica sets for a BFB.
type BFBAnnotation struct {
	Namespace string    `json:"namespace"`
	Name      string    `json:"name"`
	FileName  string    `json:"fileName"`
	Size      int64     `json:"size,omitempty"`
	State     FileState `json:"state"`
	// Versions is set when State is ready and retained while State is releasing.
	Versions *provisioningv1.BFBVersions `json:"versions,omitempty"`
	// Recoverable and Message are set when State is failed. Recoverable tells the
	// BFB controller whether its Error state may return to Downloading.
	Recoverable bool   `json:"recoverable,omitempty"`
	Message     string `json:"message,omitempty"`
}

// Encode returns the annotation value.
func (a *BFBAnnotation) Encode() (string, error) {
	if err := a.validate(); err != nil {
		return "", err
	}
	b, err := json.Marshal(a)
	if err != nil {
		return "", fmt.Errorf("encode BFB annotation: %w", err)
	}
	return string(b), nil
}

// DecodeBFBAnnotation parses an annotation value.
func DecodeBFBAnnotation(value string) (*BFBAnnotation, error) {
	a := &BFBAnnotation{}
	if err := json.Unmarshal([]byte(value), a); err != nil {
		return nil, fmt.Errorf("decode BFB annotation: %w", err)
	}
	if err := a.validate(); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *BFBAnnotation) validate() error {
	if a.Namespace == "" || a.Name == "" || a.FileName == "" {
		return errors.New("BFB annotation needs namespace, name, and fileName")
	}
	switch a.State {
	case FileStateReady, FileStateFailed, FileStateRetryAcknowledged, FileStateReleasing:
		return nil
	default:
		return fmt.Errorf("BFB annotation has an unknown state %q", a.State)
	}
}

// GetBFBAnnotation returns the annotation of the BFB with the given UID on pod, or nil when the Pod
// has none.
func GetBFBAnnotation(pod *corev1.Pod, uid types.UID) (*BFBAnnotation, error) {
	value, ok := pod.Annotations[AnnotationKey(uid)]
	if !ok {
		return nil, nil
	}
	return DecodeBFBAnnotation(value)
}

// BFBFileState returns the state that pod reports for the file fileName of the BFB with the given
// UID. It returns "" when the Pod has no annotation for the BFB, when the annotation cannot be
// parsed, or when it names another file, for example a file name of an earlier spec.
func BFBFileState(pod *corev1.Pod, uid types.UID, fileName string) FileState {
	a, err := GetBFBAnnotation(pod, uid)
	if err != nil || a == nil || a.FileName != fileName {
		return ""
	}
	return a.State
}

// PodHasBFB reports whether pod holds the complete file fileName of the BFB with the given UID.
func PodHasBFB(pod *corev1.Pod, uid types.UID, fileName string) bool {
	return BFBFileState(pod, uid, fileName) == FileStateReady
}

// LowestNamedBFBAnnotation returns the annotation of the Pod with the lowest name among the pods that
// hold the file fileName of the BFB, or nil when none does. Replicas can report different values,
// for example the versions extracted from the file, and this rule makes the choice stable.
func LowestNamedBFBAnnotation(pods []corev1.Pod, uid types.UID, fileName string) *BFBAnnotation {
	var lowest *corev1.Pod
	for i := range pods {
		pod := &pods[i]
		if !PodHasBFB(pod, uid, fileName) {
			continue
		}
		if lowest == nil || pod.Name < lowest.Name {
			lowest = pod
		}
	}
	if lowest == nil {
		return nil
	}
	a, _ := GetBFBAnnotation(lowest, uid)
	return a
}
