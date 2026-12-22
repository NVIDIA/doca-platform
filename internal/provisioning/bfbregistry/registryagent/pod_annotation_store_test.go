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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPodAnnotationStorePatchesAndRefreshesAnnotations(t *testing.T) {
	ctx := context.Background()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace:   "dpf-operator-system",
		Name:        "bfb-registry-node-a",
		Annotations: map[string]string{"example.com/kept": "value"},
	}}
	kubeClient := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(pod).Build()
	store := NewPodAnnotationStore(kubeClient, client.ObjectKeyFromObject(pod))
	if err := store.Refresh(ctx, true); err != nil {
		t.Fatal(err)
	}

	if err := store.Set(ctx, "bfb.provisioning.dpu.nvidia.com/uid", "ready"); err != nil {
		t.Fatal(err)
	}
	if value, exists := store.Value("bfb.provisioning.dpu.nvidia.com/uid"); !exists || value != "ready" {
		t.Fatalf("store was not updated after Set: %q, %v", value, exists)
	}

	current := &corev1.Pod{}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(pod), current); err != nil {
		t.Fatal(err)
	}
	if current.Annotations["example.com/kept"] != "value" {
		t.Fatal("Set changed an unrelated annotation")
	}
	if current.Annotations["bfb.provisioning.dpu.nvidia.com/uid"] != "ready" {
		t.Fatal("Set did not patch the report annotation")
	}
	delete(current.Annotations, "bfb.provisioning.dpu.nvidia.com/uid")
	current.Annotations["example.com/external"] = "change"
	if err := kubeClient.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	if err := store.Refresh(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, exists := store.Value("bfb.provisioning.dpu.nvidia.com/uid"); exists {
		t.Fatal("forced refresh did not observe external annotation deletion")
	}
	if value, exists := store.Value("example.com/external"); !exists || value != "change" {
		t.Fatal("forced refresh did not observe external annotation update")
	}
}
