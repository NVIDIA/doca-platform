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

package bfb

import (
	"testing"

	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func encodedAnnotation(t *testing.T, namespace, name string) string {
	t.Helper()
	annotation := &bfbregistry.BFBAnnotation{
		Namespace: namespace,
		Name:      name,
		FileName:  "bundle.bfb",
		State:     bfbregistry.FileStateReady,
	}
	value, err := annotation.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestRequestsFromAnnotations(t *testing.T) {
	annotations := map[string]string{
		bfbregistry.AnnotationKey("uid-b"): encodedAnnotation(t, "tenant-b", "bundle-b"),
		bfbregistry.AnnotationKey("uid-a"): encodedAnnotation(t, "tenant-a", "bundle-a"),
		bfbregistry.AnnotationKey("old-a"): encodedAnnotation(t, "tenant-a", "bundle-a"),
		bfbregistry.AnnotationKey("bad"):   "invalid",
		"example.com/unrelated":            encodedAnnotation(t, "other", "ignored"),
	}

	requests := requestsFromAnnotations(annotations)
	if len(requests) != 2 {
		t.Fatalf("expected two requests, got %v", requests)
	}
	if requests[0].NamespacedName != (types.NamespacedName{Namespace: "tenant-a", Name: "bundle-a"}) {
		t.Fatalf("unexpected first request: %v", requests[0])
	}
	if requests[1].NamespacedName != (types.NamespacedName{Namespace: "tenant-b", Name: "bundle-b"}) {
		t.Fatalf("unexpected second request: %v", requests[1])
	}
}

func TestRegistryPodPredicate(t *testing.T) {
	registryPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "dpf-operator-system",
		Labels:    bfbregistry.RegistryPodLabels(),
	}}
	if !isRegistryPod(registryPod, "dpf-operator-system") {
		t.Fatal("registry Pod was rejected")
	}
	if isRegistryPod(registryPod, "other") {
		t.Fatal("registry Pod from another namespace was accepted")
	}
	if isRegistryPod(&corev1.Pod{}, "dpf-operator-system") {
		t.Fatal("unrelated Pod was accepted")
	}
}
