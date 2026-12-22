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

package state

import (
	"context"
	"errors"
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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPrepareBF3RegistryArtifact(t *testing.T) {
	ctx := context.Background()
	dpu := testRegistryDPU()
	registryClient := &fakeRegistryClient{}
	ctrlCtx := testRegistryControllerContext(t, registryClient,
		testRegistryNode("node-serving", true),
		testRegistryNode("node-reachable", false),
		testRegistryPod("registry-serving", "node-serving", "10.0.0.1"),
		testRegistryPod("registry-reachable", "node-reachable", "10.0.0.2"),
	)

	state := dpu.Status.DeepCopy()
	artifactPath, err := prepareBF3RegistryArtifact(ctx, dpu, []byte("bf.cfg"), state, ctrlCtx)
	if err != nil {
		t.Fatalf("prepare registry artifact: %v", err)
	}
	if artifactPath != "/bfb/bfcfg/ns_dpu_uid" {
		t.Fatalf("artifact path = %q", artifactPath)
	}
	if len(registryClient.puts) != 2 {
		t.Fatalf("PUT requests = %d, want 2", len(registryClient.puts))
	}
	if len(registryClient.heads) != 2 {
		t.Fatalf("HEAD requests = %d, want 2 for the serving replica", len(registryClient.heads))
	}
}

func TestPrepareBF3RegistryArtifactWaitsForServingReplica(t *testing.T) {
	dpu := testRegistryDPU()
	registryClient := &fakeRegistryClient{
		putErrors: map[string]error{"10.0.0.1": errors.New("disk full")},
	}
	ctrlCtx := testRegistryControllerContext(t, registryClient,
		testRegistryNode("node-serving", true),
		testRegistryPod("registry-serving", "node-serving", "10.0.0.1"),
	)

	state := dpu.Status.DeepCopy()
	_, err := prepareBF3RegistryArtifact(context.Background(), dpu, []byte("bf.cfg"), state, ctrlCtx)
	if err == nil {
		t.Fatal("prepare registry artifact succeeded, want a wait error")
	}
	condition := findDPUCondition(state, provisioningv1.DPUCondBFBPrepared.String())
	if condition == nil || condition.Status != metav1.ConditionFalse ||
		condition.Reason != provisioningv1.DPUReasonWaitingForBFBRegistry ||
		condition.Message != waitingForBFBRegistryMessage {
		t.Fatalf("unexpected BFBPrepared condition: %#v", condition)
	}
	if len(registryClient.heads) != 0 {
		t.Fatalf("HEAD requests = %d, want 0 after upload failure", len(registryClient.heads))
	}
}

func TestPrepareBF3RegistryArtifactIgnoresNonServingUploadFailure(t *testing.T) {
	dpu := testRegistryDPU()
	registryClient := &fakeRegistryClient{
		putErrors: map[string]error{"10.0.0.2": errors.New("node unavailable")},
	}
	ctrlCtx := testRegistryControllerContext(t, registryClient,
		testRegistryNode("node-serving", true),
		testRegistryNode("node-reachable", false),
		testRegistryPod("registry-serving", "node-serving", "10.0.0.1"),
		testRegistryPod("registry-reachable", "node-reachable", "10.0.0.2"),
	)

	state := dpu.Status.DeepCopy()
	if _, err := prepareBF3RegistryArtifact(context.Background(), dpu, []byte("bf.cfg"), state, ctrlCtx); err != nil {
		t.Fatalf("non-serving upload failure blocked preparation: %v", err)
	}
}

func TestPrepareBF3RegistryArtifactChecksReplicaThatBecomesServingDuringUpload(t *testing.T) {
	dpu := testRegistryDPU()
	registryClient := &fakeRegistryClient{
		putErrors: map[string]error{"10.0.0.2": errors.New("node unavailable")},
	}
	ctrlCtx := testRegistryControllerContext(t, registryClient,
		testRegistryNode("node-serving", true),
		testRegistryNode("node-recovered", false),
		testRegistryPod("registry-serving", "node-serving", "10.0.0.1"),
		testRegistryPod("registry-recovered", "node-recovered", "10.0.0.2"),
	)
	registryClient.putHook = func(podIP string) {
		if podIP != "10.0.0.2" {
			return
		}
		node := &corev1.Node{}
		if err := ctrlCtx.Client.Get(context.Background(),
			client.ObjectKey{Name: "node-recovered"}, node); err != nil {
			t.Fatal(err)
		}
		node.Status.Conditions[0].Status = corev1.ConditionTrue
		if err := ctrlCtx.Client.Status().Update(context.Background(), node); err != nil {
			t.Fatal(err)
		}
	}

	state := dpu.Status.DeepCopy()
	if _, err := prepareBF3RegistryArtifact(
		context.Background(),
		dpu,
		[]byte("bf.cfg"),
		state,
		ctrlCtx,
	); err == nil {
		t.Fatal("preparation succeeded after a replica became serving without the artifact")
	}
	condition := findDPUCondition(state, provisioningv1.DPUCondBFBPrepared.String())
	if condition == nil || condition.Reason != provisioningv1.DPUReasonWaitingForBFBRegistry {
		t.Fatalf("unexpected BFBPrepared condition: %#v", condition)
	}
}

func TestPrepareBF3RegistryArtifactWaitsWithoutServingReplicas(t *testing.T) {
	dpu := testRegistryDPU()
	registryClient := &fakeRegistryClient{}
	ctrlCtx := testRegistryControllerContext(t, registryClient,
		testRegistryNode("node-reachable", false),
		testRegistryPod("registry-reachable", "node-reachable", "10.0.0.2"),
	)

	state := dpu.Status.DeepCopy()
	if _, err := prepareBF3RegistryArtifact(context.Background(), dpu, []byte("bf.cfg"), state, ctrlCtx); err == nil {
		t.Fatal("preparation succeeded without a serving replica")
	}
	condition := findDPUCondition(state, provisioningv1.DPUCondBFBPrepared.String())
	if condition == nil || condition.Reason != provisioningv1.DPUReasonWaitingForBFBRegistry {
		t.Fatalf("unexpected BFBPrepared condition: %#v", condition)
	}
}

func TestPrepareBF3RegistryArtifactWaitsForMissingBFB(t *testing.T) {
	dpu := testRegistryDPU()
	registryClient := &fakeRegistryClient{
		headErrors: map[string]error{
			"10.0.0.1|/bfb/image.bfb": errors.New("HTTP 404"),
		},
	}
	ctrlCtx := testRegistryControllerContext(t, registryClient,
		testRegistryNode("node-serving", true),
		testRegistryPod("registry-serving", "node-serving", "10.0.0.1"),
	)

	state := dpu.Status.DeepCopy()
	if _, err := prepareBF3RegistryArtifact(context.Background(), dpu, []byte("bf.cfg"), state, ctrlCtx); err == nil {
		t.Fatal("preparation succeeded while the BFB image was missing")
	}
	if len(registryClient.heads) != 1 {
		t.Fatalf("HEAD requests = %d, want only the failed BFB check", len(registryClient.heads))
	}
}

func TestPrepareBF4RegistryArtifact(t *testing.T) {
	dpu := testRegistryDPU()
	dpu.Spec.BlueFieldSoftware = ptr.To("bf4-software")
	dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
	bfs := &provisioningv1.BlueFieldSoftware{
		ObjectMeta: metav1.ObjectMeta{Namespace: dpu.Namespace, Name: "bf4-software"},
		Status: provisioningv1.BlueFieldSoftwareStatus{
			DownloadedComponents: provisioningv1.DownloadedComponents{
				OsIso: "/bfb/ns-bf4-software.iso",
			},
		},
	}
	registryClient := &fakeRegistryClient{}
	ctrlCtx := testRegistryControllerContext(t, registryClient,
		bfs,
		testRegistryNode("node-serving", true),
		testRegistryNode("node-reachable", false),
		testRegistryPod("registry-serving", "node-serving", "10.0.0.1"),
		testRegistryPod("registry-reachable", "node-reachable", "10.0.0.2"),
	)

	state := dpu.Status.DeepCopy()
	artifactPath, err := PrepareBF4RegistryArtifact(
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
		t.Fatalf("prepare BF4 registry artifact: %v", err)
	}
	if artifactPath != "/bfb/user-data/ns_dpu_uid/seed.iso" {
		t.Fatalf("artifact path = %q", artifactPath)
	}
	if len(registryClient.puts) != 2 {
		t.Fatalf("PUT requests = %d, want 2", len(registryClient.puts))
	}
	if len(registryClient.puts[0].content) == 0 {
		t.Fatal("uploaded seed ISO is empty")
	}
	if len(registryClient.heads) != 2 {
		t.Fatalf("HEAD requests = %d, want 2 for the serving replica", len(registryClient.heads))
	}
	if registryClient.heads[0].filePath != bfs.Status.DownloadedComponents.OsIso {
		t.Fatalf("first HEAD path = %q, want OS ISO", registryClient.heads[0].filePath)
	}
	if registryClient.heads[1].filePath != artifactPath {
		t.Fatalf("second HEAD path = %q, want seed ISO", registryClient.heads[1].filePath)
	}
}

func TestRemoveRegistryArtifact(t *testing.T) {
	dpu := testRegistryDPU()
	registryClient := &fakeRegistryClient{
		deleteErrors: map[string]error{"10.0.0.2": errors.New("node unavailable")},
	}
	ctrlCtx := testRegistryControllerContext(t, registryClient,
		testRegistryNode("node-serving", true),
		testRegistryNode("node-reachable", false),
		testRegistryPod("registry-serving", "node-serving", "10.0.0.1"),
		testRegistryPod("registry-reachable", "node-reachable", "10.0.0.2"),
	)

	if err := removeRegistryArtifact(context.Background(), dpu, ctrlCtx); err != nil {
		t.Fatalf("non-serving delete failure blocked deletion: %v", err)
	}
	if len(registryClient.deletes) != 2 {
		t.Fatalf("DELETE requests = %d, want 2", len(registryClient.deletes))
	}

	registryClient.deleteErrors["10.0.0.1"] = errors.New("disk error")
	if err := removeRegistryArtifact(context.Background(), dpu, ctrlCtx); err == nil {
		t.Fatal("serving delete failure did not block deletion")
	}
}

func TestRemoveRegistryArtifactDeletesBF4UserDataDirectory(t *testing.T) {
	dpu := testRegistryDPU()
	dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4
	registryClient := &fakeRegistryClient{}
	ctrlCtx := testRegistryControllerContext(t, registryClient,
		testRegistryNode("node-serving", true),
		testRegistryPod("registry-serving", "node-serving", "10.0.0.1"),
	)

	if err := removeRegistryArtifact(context.Background(), dpu, ctrlCtx); err != nil {
		t.Fatalf("remove BF4 registry artifact: %v", err)
	}
	if len(registryClient.deletes) != 1 {
		t.Fatalf("DELETE requests = %d, want 1", len(registryClient.deletes))
	}
	if registryClient.deletes[0].filePath != "/bfb/user-data/ns_dpu_uid/" {
		t.Fatalf("DELETE path = %q, want BF4 user-data directory with trailing slash",
			registryClient.deletes[0].filePath)
	}
}

type fakeRegistryClient struct {
	puts         []registryRequest
	heads        []registryRequest
	deletes      []registryRequest
	putErrors    map[string]error
	headErrors   map[string]error
	deleteErrors map[string]error
	putHook      func(podIP string)
}

type registryRequest struct {
	podIP    string
	filePath string
	content  string
}

func (c *fakeRegistryClient) Put(_ context.Context, podIP, filePath string, content []byte) error {
	c.puts = append(c.puts, registryRequest{podIP: podIP, filePath: filePath, content: string(content)})
	if c.putHook != nil {
		c.putHook(podIP)
	}
	return c.putErrors[podIP]
}

func (c *fakeRegistryClient) Head(_ context.Context, podIP, filePath string) error {
	c.heads = append(c.heads, registryRequest{podIP: podIP, filePath: filePath})
	return c.headErrors[podIP+"|"+filePath]
}

func (c *fakeRegistryClient) Delete(_ context.Context, podIP, filePath string) error {
	c.deletes = append(c.deletes, registryRequest{podIP: podIP, filePath: filePath})
	return c.deleteErrors[podIP]
}

func testRegistryControllerContext(
	t *testing.T,
	registryClient bfbregistry.Client,
	objects ...runtime.Object,
) *dutil.ControllerContext {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core API to scheme: %v", err)
	}
	if err := provisioningv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add provisioning API to scheme: %v", err)
	}
	return &dutil.ControllerContext{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objects...).Build(),
		Options: dutil.DPUOptions{
			BFBRegistryNodeLocal: true,
			BFBRegistryNamespace: "operator",
		},
		Recorder:          record.NewFakeRecorder(10),
		BFBRegistryClient: registryClient,
	}
}

func testRegistryDPU() *provisioningv1.DPU {
	return &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns",
			Name:      "dpu",
			UID:       types.UID("uid"),
		},
		Status: provisioningv1.DPUStatus{
			Phase:   provisioningv1.DPUPrepareBFB,
			BFBFile: "/bfb/image.bfb",
		},
	}
}

func testRegistryNode(name string, ready bool) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
			Type: corev1.NodeReady, Status: status,
		}}},
	}
}

func testRegistryPod(name, nodeName, podIP string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "operator",
			Name:      name,
			Labels:    bfbregistry.RegistryPodLabels(),
		},
		Spec: corev1.PodSpec{NodeName: nodeName},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: podIP,
			Conditions: []corev1.PodCondition{{
				Type: corev1.PodReady, Status: corev1.ConditionTrue,
			}},
		},
	}
}

func findDPUCondition(status *provisioningv1.DPUStatus, conditionType string) *metav1.Condition {
	for i := range status.Conditions {
		if status.Conditions[i].Type == conditionType {
			return &status.Conditions[i]
		}
	}
	return nil
}
