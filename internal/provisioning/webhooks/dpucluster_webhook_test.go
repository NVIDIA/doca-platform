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

package webhooks

import (
	"context"
	"sync"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	kamajiv1 "github.com/nvidia/doca-platform/third_party/forked/github.com/clastix/kamaji/api/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// warningRecorder collects the API server warnings returned to a client.
type warningRecorder struct {
	mu       sync.Mutex
	warnings []string
}

// HandleWarningHeader records the text of a warning returned by the API server.
func (w *warningRecorder) HandleWarningHeader(_ int, _ string, text string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.warnings = append(w.warnings, text)
}

// get returns a copy of the recorded warnings.
func (w *warningRecorder) get() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.warnings...)
}

var _ = Describe("DPUCluster webhook", func() {
	newDPUCluster := func(namespace, name string, clusterType provisioningv1.ClusterType, dataStore string) *provisioningv1.DPUCluster {
		return &provisioningv1.DPUCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
			Spec: provisioningv1.DPUClusterSpec{
				Type:      string(clusterType),
				DataStore: dataStore,
			},
		}
	}

	newDataStore := func(name string) *kamajiv1.DataStore {
		return &kamajiv1.DataStore{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}

	Context("ValidateCreate", func() {
		validateCreate := func(newCluster *provisioningv1.DPUCluster, existing ...client.Object) validateResult {
			scheme := runtime.NewScheme()
			Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
			Expect(kamajiv1.AddToScheme(scheme)).To(Succeed())
			r := &DPUCluster{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing...).Build()}
			warnings, err := r.ValidateCreate(context.Background(), newCluster)
			return validateResult{
				warnings: warnings,
				err:      err,
			}
		}

		It("does not warn for the first Kamaji DPUCluster on the default DataStore", func() {
			res := validateCreate(newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, ""),
				newDPUCluster("ns", "static", provisioningv1.StaticCluster, ""))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(BeEmpty())
		})

		It("warns when the default DataStore is already used by another Kamaji DPUCluster", func() {
			res := validateCreate(newDPUCluster("ns", "dc2", provisioningv1.KamajiCluster, ""),
				newDPUCluster("other", "dc1", provisioningv1.KamajiCluster, ""))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(ConsistOf(And(
				ContainSubstring(`DataStore "default" is also used by 1 other Kamaji DPUCluster(s)`),
				ContainSubstring("not ideal for production"),
				Not(ContainSubstring("dc1")),
			)))
		})

		It("treats an explicit default DataStore the same as an unset one", func() {
			res := validateCreate(newDPUCluster("ns", "dc2", provisioningv1.KamajiCluster, provisioningv1.DefaultDataStore),
				newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, ""),
				newDataStore(provisioningv1.DefaultDataStore))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(ConsistOf(ContainSubstring(`DataStore "default" is also used by 1 other Kamaji DPUCluster(s)`)))
		})

		It("warns when a dedicated DataStore is already used by another Kamaji DPUCluster", func() {
			res := validateCreate(newDPUCluster("ns", "dc2", provisioningv1.KamajiCluster, "etcd-1"),
				newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, "etcd-1"),
				newDPUCluster("ns", "dc3", provisioningv1.KamajiCluster, ""),
				newDataStore("etcd-1"))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(ConsistOf(ContainSubstring(`DataStore "etcd-1" is also used by 1 other Kamaji DPUCluster(s)`)))
		})

		It("does not warn when every Kamaji DPUCluster uses its own DataStore", func() {
			res := validateCreate(newDPUCluster("ns", "dc2", provisioningv1.KamajiCluster, "etcd-2"),
				newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, "etcd-1"),
				newDPUCluster("ns", "dc3", provisioningv1.KamajiCluster, ""),
				newDataStore("etcd-2"))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(BeEmpty())
		})

		It("rejects a Kamaji DPUCluster whose DataStore does not exist", func() {
			res := validateCreate(newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, "does-not-exist"),
				newDataStore("etcd-1"))
			Expect(apierrors.IsInvalid(res.err)).To(BeTrue())
			Expect(res.err.Error()).To(ContainSubstring(`spec.dataStore: Not found: "does-not-exist"`))
			Expect(res.warnings).To(BeEmpty())
		})

		It("does not check that the default DataStore exists when spec.dataStore is unset", func() {
			res := validateCreate(newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, ""))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(BeEmpty())
		})

		It("does not warn for static DPUClusters", func() {
			res := validateCreate(newDPUCluster("ns", "static2", provisioningv1.StaticCluster, ""),
				newDPUCluster("ns", "static1", provisioningv1.StaticCluster, ""),
				newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, ""))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(BeEmpty())
		})

		It("counts every other Kamaji DPUCluster on the DataStore", func() {
			res := validateCreate(newDPUCluster("ns", "new", provisioningv1.KamajiCluster, ""),
				newDPUCluster("ns", "dc1", provisioningv1.KamajiCluster, ""),
				newDPUCluster("ns", "dc2", provisioningv1.KamajiCluster, ""),
				newDPUCluster("ns", "dc3", provisioningv1.KamajiCluster, ""),
				newDPUCluster("ns", "dc4", provisioningv1.KamajiCluster, ""),
				newDPUCluster("ns", "dc5", provisioningv1.KamajiCluster, ""))
			Expect(res.err).NotTo(HaveOccurred())
			Expect(res.warnings).To(ConsistOf(ContainSubstring(`DataStore "default" is also used by 5 other Kamaji DPUCluster(s)`)))
		})
	})

	It("returns the warning to the client that creates the DPUCluster", func(ctx SpecContext) {
		recorder := &warningRecorder{}
		warningCfg := rest.CopyConfig(cfg)
		warningCfg.WarningHandler = recorder
		warningClient, err := client.New(warningCfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())

		dataStore := newDataStoreObject("shared-etcd")
		Expect(k8sClient.Create(ctx, dataStore)).To(Succeed())
		DeferCleanup(k8sClient.Delete, context.Background(), dataStore)

		first := newDPUCluster("default", "shared-datastore-1", provisioningv1.KamajiCluster, "shared-etcd")
		Expect(warningClient.Create(ctx, first)).To(Succeed())
		DeferCleanup(k8sClient.Delete, context.Background(), first)
		Expect(recorder.get()).To(BeEmpty())

		second := newDPUCluster("default", "shared-datastore-2", provisioningv1.KamajiCluster, "shared-etcd")
		Expect(warningClient.Create(ctx, second)).To(Succeed())
		DeferCleanup(k8sClient.Delete, context.Background(), second)
		Expect(recorder.get()).To(ConsistOf(ContainSubstring(`DataStore "shared-etcd" is also used by 1 other Kamaji DPUCluster(s)`)))
	})

	It("rejects a DPUCluster whose DataStore does not exist", func(ctx SpecContext) {
		dc := newDPUCluster("default", "missing-datastore", provisioningv1.KamajiCluster, "missing-etcd")
		err := k8sClient.Create(ctx, dc)
		Expect(apierrors.IsInvalid(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring(`spec.dataStore: Not found: "missing-etcd"`))
	})
})

// newDataStoreObject returns a minimal valid Kamaji DataStore. It is unstructured because the test client scheme,
// like the one of the provisioning manager, does not include the Kamaji types.
func newDataStoreObject(name string) *unstructured.Unstructured {
	dataStore := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"driver":    "MySQL",
			"endpoints": []any{"mysql:3306"},
			"basicAuth": map[string]any{
				"username": map[string]any{"content": "cm9vdA=="},
				"password": map[string]any{"content": "cm9vdA=="},
			},
		},
	}}
	dataStore.SetGroupVersionKind(kamajiv1.GroupVersion.WithKind("DataStore"))
	dataStore.SetName(name)
	return dataStore
}

type validateResult struct {
	warnings []string
	err      error
}
