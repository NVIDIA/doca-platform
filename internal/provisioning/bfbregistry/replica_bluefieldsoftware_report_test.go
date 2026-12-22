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
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestBlueFieldSoftwareAnnotationRoundTrip(t *testing.T) {
	annotation := &BlueFieldSoftwareAnnotation{
		Kind:      provisioningv1.BlueFieldKind,
		Namespace: "operator",
		Name:      "bf4",
		Components: map[BlueFieldSoftwareComponent]BlueFieldSoftwareComponentStatus{
			BlueFieldSoftwareComponentOSISO: {
				State: FileStateReady,
				Path:  "/bfb/operator-bf4.iso",
				Size:  123,
			},
			BlueFieldSoftwareComponentNicFw: {
				State:                           FileStateReady,
				Path:                            "/bfb/components/CX9_MT_0000001774.bin",
				Size:                            456,
				Version:                         "82.48.1680",
				PlatformBundlePath:              "/bfb/components/platform.fwpkg",
				PlatformBundleDownloadedByAgent: true,
			},
		},
	}
	value, err := annotation.Encode()
	if err != nil {
		t.Fatalf("encode annotation: %v", err)
	}
	decoded, err := DecodeBlueFieldSoftwareAnnotation(value)
	if err != nil {
		t.Fatalf("decode annotation: %v", err)
	}
	if !decoded.HasReadyComponents(
		BlueFieldSoftwareComponentOSISO,
		BlueFieldSoftwareComponentNicFw,
	) {
		t.Fatal("decoded annotation does not report ready components")
	}
	if !decoded.Components[BlueFieldSoftwareComponentNicFw].PlatformBundleDownloadedByAgent {
		t.Fatal("decoded annotation lost platform bundle ownership")
	}
	uid := types.UID("software-uid")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{AnnotationKey(uid): value},
		},
	}
	fromPod, err := GetBlueFieldSoftwareAnnotation(pod, uid)
	if err != nil {
		t.Fatalf("get annotation: %v", err)
	}
	if fromPod.Name != "bf4" {
		t.Fatalf("annotation name = %q", fromPod.Name)
	}
}

func TestBlueFieldSoftwareAnnotationValidation(t *testing.T) {
	tests := map[string]BlueFieldSoftwareAnnotation{
		"wrong kind": {
			Kind:      provisioningv1.BFBKind,
			Namespace: "operator",
			Name:      "bf4",
		},
		"unknown component": {
			Kind:      provisioningv1.BlueFieldKind,
			Namespace: "operator",
			Name:      "bf4",
			Components: map[BlueFieldSoftwareComponent]BlueFieldSoftwareComponentStatus{
				"bmcFw": {State: FileStateReady, Path: "/bfb/bmc.bin"},
			},
		},
		"ready without path": {
			Kind:      provisioningv1.BlueFieldKind,
			Namespace: "operator",
			Name:      "bf4",
			Components: map[BlueFieldSoftwareComponent]BlueFieldSoftwareComponentStatus{
				BlueFieldSoftwareComponentOSISO: {State: FileStateReady},
			},
		},
		"unknown state": {
			Kind:      provisioningv1.BlueFieldKind,
			Namespace: "operator",
			Name:      "bf4",
			Components: map[BlueFieldSoftwareComponent]BlueFieldSoftwareComponentStatus{
				BlueFieldSoftwareComponentOSISO: {State: "downloading"},
			},
		},
	}
	for name, annotation := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := annotation.Encode(); err == nil {
				t.Fatal("invalid annotation was accepted")
			}
		})
	}
}

func TestBlueFieldSoftwareReleasingAnnotation(t *testing.T) {
	annotation := &BlueFieldSoftwareAnnotation{
		Kind:      provisioningv1.BlueFieldKind,
		Namespace: "operator",
		Name:      "bf4",
		Components: map[BlueFieldSoftwareComponent]BlueFieldSoftwareComponentStatus{
			BlueFieldSoftwareComponentOSISO: {
				State: FileStateReleasing,
				Path:  "/bfb/operator-bf4.iso",
			},
		},
	}
	value, err := annotation.Encode()
	if err != nil {
		t.Fatalf("encode releasing annotation: %v", err)
	}
	decoded, err := DecodeBlueFieldSoftwareAnnotation(value)
	if err != nil {
		t.Fatalf("decode releasing annotation: %v", err)
	}
	if decoded.HasReadyComponents(BlueFieldSoftwareComponentOSISO) {
		t.Fatal("releasing component was advertised as ready")
	}
}
