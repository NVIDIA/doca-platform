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
	"context"
	"fmt"
	"path/filepath"
	stdruntime "runtime"
	"testing"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	"github.com/nvidia/doca-platform/pkg/conditions"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func TestNodeLocalBFBController(t *testing.T) {
	const registryNamespace = "dpf-operator-system"
	ctx, kubeClient, stopManager := startNodeLocalController(t, registryNamespace)
	defer stopManager()

	for _, namespace := range []string{registryNamespace, "tenant-a"} {
		if err := kubeClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		}); err != nil {
			t.Fatal(err)
		}
	}

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}
	if err := kubeClient.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	node.Status.Conditions = []corev1.NodeCondition{{
		Type:   corev1.NodeReady,
		Status: corev1.ConditionTrue,
	}}
	if err := kubeClient.Status().Update(ctx, node); err != nil {
		t.Fatal(err)
	}

	runNodeLocalBFBFlow(t, ctx, kubeClient, registryNamespace, node.Name)
}

func startNodeLocalController(
	t *testing.T,
	registryNamespace string,
) (context.Context, client.Client, func()) {
	t.Helper()
	testEnvironment := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "..", "..", "config", "provisioning", "crd", "bases"),
		},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: filepath.Join(
			"..", "..", "..", "..", "hack", "tools", "bin", "k8s",
			fmt.Sprintf("1.32.0-%s-%s", stdruntime.GOOS, stdruntime.GOARCH),
		),
	}
	cfg, err := testEnvironment.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := testEnvironment.Stop(); err != nil {
			t.Errorf("stop test environment: %v", err)
		}
	})

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := provisioningv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	manager, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		t.Fatal(err)
	}

	reconciler := &BFBReconciler{
		Client:               manager.GetClient(),
		Scheme:               manager.GetScheme(),
		Recorder:             manager.GetEventRecorderFor(BFBControllerName),
		BFBRegistryNodeLocal: true,
		BFBRegistryNamespace: registryNamespace,
	}
	if err := reconciler.SetupWithManager(manager); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	managerErrors := make(chan error, 1)
	go func() {
		managerErrors <- manager.Start(ctx)
	}()
	syncCtx, cancelSync := context.WithTimeout(ctx, 30*time.Second)
	defer cancelSync()
	cacheSynced := make(chan bool, 1)
	go func() {
		cacheSynced <- manager.GetCache().WaitForCacheSync(syncCtx)
	}()
	select {
	case synced := <-cacheSynced:
		if !synced {
			t.Fatal("manager cache did not synchronize before the startup deadline")
		}
	case err := <-managerErrors:
		t.Fatalf("manager exited before cache synchronization: %v", err)
	case <-syncCtx.Done():
		t.Fatalf("manager cache synchronization timed out: %v", syncCtx.Err())
	}

	kubeClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	stopManager := func() {
		cancel()
		select {
		case err := <-managerErrors:
			if err != nil {
				t.Errorf("manager stopped with an error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("manager did not stop")
		}
	}
	return ctx, kubeClient, stopManager
}

func runNodeLocalBFBFlow(
	t *testing.T,
	ctx context.Context,
	kubeClient client.Client,
	registryNamespace string,
	nodeName string,
) {
	t.Helper()
	fileName := "bundle.bfb"
	bfb := &provisioningv1.BFB{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "bundle"},
		Spec: provisioningv1.BFBSpec{
			URL:      "https://example.test/bundle.bfb",
			FileName: &fileName,
			Versions: &provisioningv1.BFBVersions{BSP: "1", DOCA: "2", UEFI: "3", ATF: "4"},
		},
	}
	if err := kubeClient.Create(ctx, bfb); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKeyFromObject(bfb)
	bfb = waitForBFB(t, ctx, kubeClient, key, func(current *provisioningv1.BFB) bool {
		return current.Status.Phase == provisioningv1.BFBDownloading
	})

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: registryNamespace,
			Name:      "bfb-registry-node-a",
			Labels:    bfbregistry.RegistryPodLabels(),
			Annotations: map[string]string{
				bfbregistry.AnnotationKey(bfb.UID): encodedAnnotation(t, bfb.Namespace, bfb.Name),
			},
		},
		Spec: corev1.PodSpec{
			NodeName:   nodeName,
			Containers: []corev1.Container{{Name: "registry", Image: "registry"}},
		},
	}
	if err := kubeClient.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Phase = corev1.PodRunning
	pod.Status.PodIP = "10.0.0.10"
	pod.Status.Conditions = []corev1.PodCondition{{
		Type:   corev1.PodReady,
		Status: corev1.ConditionTrue,
	}}
	if err := kubeClient.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}

	waitForBFB(t, ctx, kubeClient, key, func(current *provisioningv1.BFB) bool {
		return current.Status.Phase == provisioningv1.BFBReady
	})

	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
		t.Fatal(err)
	}
	delete(pod.Annotations, bfbregistry.AnnotationKey(bfb.UID))
	if err := kubeClient.Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	waitForBFB(t, ctx, kubeClient, key, func(current *provisioningv1.BFB) bool {
		ready := conditions.Get(current, provisioningv1.BFBCondReady)
		return current.Status.Phase == provisioningv1.BFBDownloading &&
			ready != nil &&
			ready.Status == metav1.ConditionFalse
	})

	failed := &bfbregistry.BFBAnnotation{
		Namespace:   bfb.Namespace,
		Name:        bfb.Name,
		FileName:    fileName,
		State:       bfbregistry.FileStateFailed,
		Recoverable: true,
		Message:     "connection refused",
	}
	failedValue, err := failed.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
		t.Fatal(err)
	}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[bfbregistry.AnnotationKey(bfb.UID)] = failedValue
	if err := kubeClient.Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	waitForBFB(t, ctx, kubeClient, key, func(current *provisioningv1.BFB) bool {
		downloaded := conditions.Get(current, provisioningv1.BFBCondDownloaded)
		return current.Status.Phase == provisioningv1.BFBError &&
			downloaded != nil &&
			downloaded.Reason == string(conditions.ReasonError)
	})

	if err := kubeClient.Delete(ctx, bfb); err != nil {
		t.Fatal(err)
	}
	waitForBFB(t, ctx, kubeClient, key, func(current *provisioningv1.BFB) bool {
		deleted := conditions.Get(current, provisioningv1.BFBCondDeleted)
		return deleted != nil &&
			deleted.Reason == string(provisioningv1.BFBReasonReleasingFiles)
	})

	if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
		t.Fatal(err)
	}
	delete(pod.Annotations, bfbregistry.AnnotationKey(bfb.UID))
	if err := kubeClient.Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	waitForBFBDeletion(t, ctx, kubeClient, key)
}

func waitForBFB(
	t *testing.T,
	ctx context.Context,
	kubeClient client.Client,
	key client.ObjectKey,
	matches func(*provisioningv1.BFB) bool,
) *provisioningv1.BFB {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		current := &provisioningv1.BFB{}
		if err := kubeClient.Get(ctx, key, current); err == nil && matches(current) {
			return current
		}
		time.Sleep(20 * time.Millisecond)
	}
	current := &provisioningv1.BFB{}
	_ = kubeClient.Get(ctx, key, current)
	t.Fatalf("BFB %s did not reach the expected state; phase=%s conditions=%v",
		key, current.Status.Phase, current.Status.Conditions)
	return nil
}

func waitForBFBDeletion(
	t *testing.T,
	ctx context.Context,
	kubeClient client.Client,
	key client.ObjectKey,
) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		err := kubeClient.Get(ctx, key, &provisioningv1.BFB{})
		if apierrors.IsNotFound(err) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("BFB %s was not deleted", key)
}
