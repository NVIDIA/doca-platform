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

package e2e

import (
	"context"
	"testing"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	argov1 "github.com/nvidia/doca-platform/third_party/forked/argoproj/argo-cd/pkg/apis/application/v1alpha1"

	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestGetKamajiDPUClusters covers static-only and mixed E2E deployments.
func TestGetKamajiDPUClusters(t *testing.T) {
	for _, tt := range []struct {
		name    string
		refs    []string
		want    []string
		wantErr bool
	}{
		{
			name: "no clusters",
		},
		{
			name: "static only",
			refs: []string{"static"},
		},
		{
			name: "Kamaji only",
			refs: []string{"one"},
			want: []string{"one"},
		},
		{
			name: "mixed clusters",
			refs: []string{"static", "two", "one"},
			want: []string{"two", "one"},
		},
		{
			name:    "missing cluster",
			refs:    []string{"missing"},
			wantErr: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			scheme := runtime.NewScheme()
			g.Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
			objects := make([]client.Object, 0, 3)
			for _, name := range []string{"static", "one", "two"} {
				kind := provisioningv1.KamajiCluster
				if name == "static" {
					kind = provisioningv1.StaticCluster
				}
				objects = append(objects, &provisioningv1.DPUCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: "test",
					},
					Spec: provisioningv1.DPUClusterSpec{Type: string(kind)},
				})
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			refs := make([]*provisioningv1.DPUCluster, 0, len(tt.refs))
			for _, name := range tt.refs {
				refs = append(refs, &provisioningv1.DPUCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: "test",
					},
				})
			}
			clusters, err := getKamajiDPUClusters(t.Context(), c, refs)
			if tt.wantErr {
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			names := make([]string, 0, len(clusters))
			for _, cluster := range clusters {
				names = append(names, cluster.Name)
			}
			g.Expect(names).To(ConsistOf(tt.want))
		})
	}
}

// TestRequestArgoSync waits for automation and handles an operation starting during the patch.
func TestRequestArgoSync(t *testing.T) {
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(argov1.AddToScheme(scheme)).To(Succeed())
	automatic := &argov1.Operation{
		InitiatedBy: argov1.OperationInitiator{Automated: true},
		Sync:        &argov1.SyncOperation{},
	}
	app := &argov1.Application{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "flannel",
			Namespace: "test",
		},
		Spec:      argov1.ApplicationSpec{Destination: argov1.ApplicationDestination{Name: "tenant"}},
		Operation: automatic.DeepCopy(),
	}
	key := client.ObjectKeyFromObject(app)
	patches, completed := 0, 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(app).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			current := obj.(*argov1.Application)
			if current.Operation != nil && current.Operation.InitiatedBy.Automated {
				completed++
				// Return the busy snapshot and complete the operation before the next poll.
				idle := current.DeepCopy()
				idle.Operation = nil
				return c.Patch(ctx, idle, client.MergeFrom(current))
			}
			return nil
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			patches++
			current := &argov1.Application{}
			if err := c.Get(ctx, key, current); err != nil {
				return err
			}
			g.Expect(current.Operation).To(BeNil(), "the test must not replace an active operation")
			if patches == 1 {
				busy := current.DeepCopy()
				busy.Operation = automatic.DeepCopy()
				if err := c.Patch(ctx, busy, client.MergeFrom(current)); err != nil {
					return err
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	g.Expect(requestArgoSync(ctx, c, key, "tenant", "test-sync")).To(Succeed())
	g.Expect(completed).To(Equal(2))
	g.Expect(patches).To(Equal(2))
	g.Expect(c.Get(ctx, key, app)).To(Succeed())
	g.Expect(app.Operation).NotTo(BeNil())
	g.Expect(app.Operation.InitiatedBy.Username).To(Equal("test-sync"))
	g.Expect(app.Operation.Sync).NotTo(BeNil())
	g.Expect(app.Operation.Sync.Prune).To(BeFalse())
}
