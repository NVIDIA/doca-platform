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

package cmx

import (
	"context"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPrepareBF4ArtifactNodeLocal(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core API to scheme: %v", err)
	}
	if err := provisioningv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add provisioning API to scheme: %v", err)
	}

	dpu := &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant",
			Name:      "dpu",
			UID:       types.UID("dpu-uid"),
		},
		Spec: provisioningv1.DPUSpec{
			BlueFieldSoftware: ptr.To("bf4-software"),
		},
		Status: provisioningv1.DPUStatus{
			Phase:   provisioningv1.DPUPrepareBFB,
			DPUType: provisioningv1.DPUTypeBlueField4,
		},
	}
	blueFieldSoftware := &provisioningv1.BlueFieldSoftware{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: dpu.Namespace,
			Name:      "bf4-software",
		},
		Status: provisioningv1.BlueFieldSoftwareStatus{
			DownloadedComponents: provisioningv1.DownloadedComponents{
				OsIso: "/bfb/bf4-software.iso",
			},
		},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "registry-node"},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
			Type: corev1.NodeReady, Status: corev1.ConditionTrue,
		}}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "operator",
			Name:      "registry",
			Labels:    bfbregistry.RegistryPodLabels(),
		},
		Spec: corev1.PodSpec{NodeName: node.Name},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: "10.0.0.1",
			Conditions: []corev1.PodCondition{{
				Type: corev1.PodReady, Status: corev1.ConditionTrue,
			}},
		},
	}
	registryClient := &recordingRegistryClient{}
	ctrlCtx := &dutil.ControllerContext{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			blueFieldSoftware,
			node,
			pod,
		).Build(),
		Options: dutil.DPUOptions{
			BFBRegistryNodeLocal: true,
			BFBRegistryNamespace: pod.Namespace,
		},
		Recorder:          record.NewFakeRecorder(10),
		BFBRegistryClient: registryClient,
	}

	state := dpu.Status.DeepCopy()
	artifactPath, err := prepareBF4Artifact(
		context.Background(),
		dpu,
		dutil.BF4Artifact{
			UserData:      []byte("#cloud-config\n"),
			NetworkConfig: []byte("network:\n  config: disabled\n"),
		},
		state,
		ctrlCtx,
	)
	if err != nil {
		t.Fatalf("prepare node-local CMX artifact: %v", err)
	}
	if artifactPath != "/bfb/user-data/tenant_dpu_dpu-uid/seed.iso" {
		t.Fatalf("artifact path = %q", artifactPath)
	}
	if len(registryClient.puts) != 1 {
		t.Fatalf("PUT requests = %d, want 1", len(registryClient.puts))
	}
	if len(registryClient.heads) != 2 {
		t.Fatalf("HEAD requests = %d, want OS ISO and seed ISO", len(registryClient.heads))
	}
}

type recordingRegistryClient struct {
	puts  []string
	heads []string
}

func (c *recordingRegistryClient) Put(_ context.Context, _, filePath string, _ []byte) error {
	c.puts = append(c.puts, filePath)
	return nil
}

func (c *recordingRegistryClient) Head(_ context.Context, _, filePath string) error {
	c.heads = append(c.heads, filePath)
	return nil
}

func (c *recordingRegistryClient) Delete(_ context.Context, _, _ string) error {
	return nil
}
