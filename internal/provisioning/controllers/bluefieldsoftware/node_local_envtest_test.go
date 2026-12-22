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

package bluefieldsoftware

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

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func TestNodeLocalBlueFieldSoftwareController(t *testing.T) {
	const registryNamespace = "dpf-operator-system"
	ctx, kubeClient, stopManager := startNodeLocalBlueFieldSoftwareController(t, registryNamespace)
	defer stopManager()

	for _, namespace := range []string{registryNamespace, "tenant-a"} {
		require.NoError(t, kubeClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: namespace},
		}))
	}

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}
	require.NoError(t, kubeClient.Create(ctx, node))
	node.Status.Conditions = []corev1.NodeCondition{{
		Type:   corev1.NodeReady,
		Status: corev1.ConditionTrue,
	}}
	require.NoError(t, kubeClient.Status().Update(ctx, node))

	runNodeLocalBlueFieldSoftwareFlow(t, ctx, kubeClient, registryNamespace, node.Name)
}

func startNodeLocalBlueFieldSoftwareController(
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
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := testEnvironment.Stop(); err != nil {
			t.Errorf("stop test environment: %v", err)
		}
	})

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, provisioningv1.AddToScheme(scheme))
	manager, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	require.NoError(t, err)

	reconciler := &BlueFieldSoftwareReconciler{
		Client:               manager.GetClient(),
		Scheme:               manager.GetScheme(),
		Recorder:             manager.GetEventRecorderFor(BlueFieldSoftwareControllerName),
		BFBRegistryNodeLocal: true,
		BFBRegistryNamespace: registryNamespace,
	}
	require.NoError(t, reconciler.SetupWithManager(manager))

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
	require.NoError(t, err)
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

func runNodeLocalBlueFieldSoftwareFlow(
	t *testing.T,
	ctx context.Context,
	kubeClient client.Client,
	registryNamespace string,
	nodeName string,
) {
	t.Helper()
	platformBundle := "https://example.test/platform.fwpkg"
	bfs := &provisioningv1.BlueFieldSoftware{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "bf4"},
		Spec: provisioningv1.BlueFieldSpec{
			OsIso:                "https://example.test/bf4-os-doca-bundle-3.3.0-1.iso",
			PlatformPldmFwBundle: ptr.To(platformBundle),
		},
	}
	require.NoError(t, kubeClient.Create(ctx, bfs))
	key := client.ObjectKeyFromObject(bfs)
	bfs = waitForBlueFieldSoftware(t, ctx, kubeClient, key,
		func(current *provisioningv1.BlueFieldSoftware) bool {
			return current.Status.Phase == provisioningv1.BlueFieldSoftwareDownloading
		})

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: registryNamespace,
			Name:      "bfb-registry-node-a",
			Labels:    bfbregistry.RegistryPodLabels(),
			Annotations: map[string]string{
				bfbregistry.AnnotationKey(bfs.UID): encodeBlueFieldSoftwareReport(t, bfs,
					map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus{
						bfbregistry.BlueFieldSoftwareComponentOSISO: {
							State: bfbregistry.FileStateReady,
							Path:  "/bfb/tenant-a-bf4.iso",
						},
						bfbregistry.BlueFieldSoftwareComponentNicFw: {
							State:              bfbregistry.FileStateReady,
							Path:               "/bfb/components/CX9.bin",
							Version:            "82.48.1680",
							PlatformBundlePath: "/bfb/components/platform.fwpkg",
						},
					}),
			},
		},
		Spec: corev1.PodSpec{
			NodeName:   nodeName,
			Containers: []corev1.Container{{Name: "registry", Image: "registry"}},
		},
	}
	require.NoError(t, kubeClient.Create(ctx, pod))
	pod.Status.Phase = corev1.PodRunning
	pod.Status.PodIP = "10.0.0.10"
	pod.Status.Conditions = []corev1.PodCondition{{
		Type:   corev1.PodReady,
		Status: corev1.ConditionTrue,
	}}
	require.NoError(t, kubeClient.Status().Update(ctx, pod))

	bfs = waitForBlueFieldSoftware(t, ctx, kubeClient, key,
		func(current *provisioningv1.BlueFieldSoftware) bool {
			return current.Status.Phase == provisioningv1.BlueFieldSoftwareReady
		})
	if bfs.Status.DownloadedComponents.NicFw != "/bfb/components/CX9.bin" {
		t.Fatalf("unexpected NIC firmware path %q", bfs.Status.DownloadedComponents.NicFw)
	}

	require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	delete(pod.Annotations, bfbregistry.AnnotationKey(bfs.UID))
	require.NoError(t, kubeClient.Update(ctx, pod))
	waitForBlueFieldSoftware(t, ctx, kubeClient, key,
		func(current *provisioningv1.BlueFieldSoftware) bool {
			ready := conditions.Get(current, provisioningv1.BlueFieldSoftwareCondReady)
			return current.Status.Phase == provisioningv1.BlueFieldSoftwareDownloading &&
				current.Status.DownloadedComponents.NicFw == "/bfb/components/CX9.bin" &&
				ready != nil &&
				ready.Status == metav1.ConditionFalse
		})

	failedComponents := map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus{
		bfbregistry.BlueFieldSoftwareComponentOSISO: {
			State:   bfbregistry.FileStateFailed,
			Message: "invalid image",
		},
	}
	require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[bfbregistry.AnnotationKey(bfs.UID)] =
		encodeBlueFieldSoftwareReport(t, bfs, failedComponents)
	require.NoError(t, kubeClient.Update(ctx, pod))
	waitForBlueFieldSoftware(t, ctx, kubeClient, key,
		func(current *provisioningv1.BlueFieldSoftware) bool {
			downloaded := conditions.Get(current, provisioningv1.BlueFieldSoftwareCondDownloaded)
			return current.Status.Phase == provisioningv1.BlueFieldSoftwareError &&
				downloaded != nil &&
				downloaded.Reason == string(conditions.ReasonFailure)
		})

	require.NoError(t, kubeClient.Delete(ctx, bfs))
	waitForBlueFieldSoftware(t, ctx, kubeClient, key,
		func(current *provisioningv1.BlueFieldSoftware) bool {
			deleted := conditions.Get(current, provisioningv1.BlueFieldSoftwareCondDeleted)
			return deleted != nil &&
				deleted.Reason == string(provisioningv1.BlueFieldSoftwareReasonReleasingFiles)
		})

	require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(pod), pod))
	delete(pod.Annotations, bfbregistry.AnnotationKey(bfs.UID))
	require.NoError(t, kubeClient.Update(ctx, pod))
	waitForBlueFieldSoftwareDeletion(t, ctx, kubeClient, key)
}

func encodeBlueFieldSoftwareReport(
	t *testing.T,
	bfs *provisioningv1.BlueFieldSoftware,
	components map[bfbregistry.BlueFieldSoftwareComponent]bfbregistry.BlueFieldSoftwareComponentStatus,
) string {
	t.Helper()
	value, err := (&bfbregistry.BlueFieldSoftwareAnnotation{
		Kind:       provisioningv1.BlueFieldKind,
		Namespace:  bfs.Namespace,
		Name:       bfs.Name,
		Components: components,
	}).Encode()
	require.NoError(t, err)
	return value
}

func waitForBlueFieldSoftware(
	t *testing.T,
	ctx context.Context,
	kubeClient client.Client,
	key client.ObjectKey,
	matches func(*provisioningv1.BlueFieldSoftware) bool,
) *provisioningv1.BlueFieldSoftware {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		current := &provisioningv1.BlueFieldSoftware{}
		if err := kubeClient.Get(ctx, key, current); err == nil && matches(current) {
			return current
		}
		time.Sleep(20 * time.Millisecond)
	}
	current := &provisioningv1.BlueFieldSoftware{}
	_ = kubeClient.Get(ctx, key, current)
	t.Fatalf("BlueFieldSoftware %s did not reach the expected state; phase=%s conditions=%v",
		key, current.Status.Phase, current.Status.Conditions)
	return nil
}

func waitForBlueFieldSoftwareDeletion(
	t *testing.T,
	ctx context.Context,
	kubeClient client.Client,
	key client.ObjectKey,
) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		err := kubeClient.Get(ctx, key, &provisioningv1.BlueFieldSoftware{})
		if apierrors.IsNotFound(err) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("BlueFieldSoftware %s was not deleted", key)
}
