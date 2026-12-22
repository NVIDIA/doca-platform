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

// BlueFieldSoftwareComponent identifies a component managed by a registry replica.
type BlueFieldSoftwareComponent string

const (
	BlueFieldSoftwareComponentOSISO BlueFieldSoftwareComponent = "osIso"
	BlueFieldSoftwareComponentNicFw BlueFieldSoftwareComponent = "nicFw"
)

// BlueFieldSoftwareComponentStatus is the state of one component on a registry replica.
type BlueFieldSoftwareComponentStatus struct {
	State FileState `json:"state"`
	// Path and Size are set when State is ready and retained while State is releasing.
	Path string `json:"path,omitempty"`
	Size int64  `json:"size,omitempty"`
	// Version is set for NIC firmware unpacked from a platform PLDM bundle.
	Version string `json:"version,omitempty"`
	// PlatformBundlePath is the local path of the platform bundle.
	PlatformBundlePath string `json:"platformBundlePath,omitempty"`
	// PlatformBundleDownloadedByAgent is true when the registry agent downloaded the bundle
	// and is therefore responsible for removing it.
	PlatformBundleDownloadedByAgent bool `json:"platformBundleDownloadedByAgent,omitempty"`
	// Recoverable and Message are set when State is failed.
	Recoverable bool   `json:"recoverable,omitempty"`
	Message     string `json:"message,omitempty"`
}

// BlueFieldSoftwareAnnotation is the state of the components of one BlueFieldSoftware on a
// registry replica.
type BlueFieldSoftwareAnnotation struct {
	Kind       string                                                          `json:"kind"`
	Namespace  string                                                          `json:"namespace"`
	Name       string                                                          `json:"name"`
	Components map[BlueFieldSoftwareComponent]BlueFieldSoftwareComponentStatus `json:"components"`
}

// Encode returns the JSON annotation value.
func (a *BlueFieldSoftwareAnnotation) Encode() (string, error) {
	if err := a.validate(); err != nil {
		return "", err
	}
	value, err := json.Marshal(a)
	if err != nil {
		return "", fmt.Errorf("encode BlueFieldSoftware annotation: %w", err)
	}
	return string(value), nil
}

// DecodeBlueFieldSoftwareAnnotation parses a BlueFieldSoftware annotation value.
func DecodeBlueFieldSoftwareAnnotation(value string) (*BlueFieldSoftwareAnnotation, error) {
	annotation := &BlueFieldSoftwareAnnotation{}
	if err := json.Unmarshal([]byte(value), annotation); err != nil {
		return nil, fmt.Errorf("decode BlueFieldSoftware annotation: %w", err)
	}
	if err := annotation.validate(); err != nil {
		return nil, err
	}
	return annotation, nil
}

func (a *BlueFieldSoftwareAnnotation) validate() error {
	if a.Kind != provisioningv1.BlueFieldKind {
		return fmt.Errorf("BlueFieldSoftware annotation has kind %q", a.Kind)
	}
	if a.Namespace == "" || a.Name == "" {
		return errors.New("BlueFieldSoftware annotation needs namespace and name")
	}
	for component, status := range a.Components {
		switch component {
		case BlueFieldSoftwareComponentOSISO, BlueFieldSoftwareComponentNicFw:
		default:
			return fmt.Errorf("BlueFieldSoftware annotation has unknown component %q", component)
		}
		switch status.State {
		case FileStateReady:
			if status.Path == "" {
				return fmt.Errorf("BlueFieldSoftware component %q is ready without a path", component)
			}
		case FileStateFailed, FileStateReleasing:
		default:
			return fmt.Errorf("BlueFieldSoftware component %q has unknown state %q", component, status.State)
		}
	}
	return nil
}

// GetBlueFieldSoftwareAnnotation returns the annotation for uid on pod.
func GetBlueFieldSoftwareAnnotation(
	pod *corev1.Pod,
	uid types.UID,
) (*BlueFieldSoftwareAnnotation, error) {
	value, ok := pod.Annotations[AnnotationKey(uid)]
	if !ok {
		return nil, nil
	}
	return DecodeBlueFieldSoftwareAnnotation(value)
}

// HasReadyComponents reports whether every named component is ready on the replica.
func (a *BlueFieldSoftwareAnnotation) HasReadyComponents(components ...BlueFieldSoftwareComponent) bool {
	if a == nil {
		return false
	}
	for _, component := range components {
		if a.Components[component].State != FileStateReady {
			return false
		}
	}
	return true
}
