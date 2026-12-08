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

package dpucluster

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/allocator"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// clusterCondition returns a condition as the cluster manager or a 30.0 provisioning controller
// wrote it at generation 1.
func clusterCondition(conditionType provisioningv1.ConditionType, status metav1.ConditionStatus) metav1.Condition {
	return clusterConditionAt(conditionType, status, 1)
}

// clusterConditionAt returns a condition observed at the given generation.
func clusterConditionAt(conditionType provisioningv1.ConditionType, status metav1.ConditionStatus, generation int64) metav1.Condition {
	return metav1.Condition{
		Type:               string(conditionType),
		Status:             status,
		Reason:             string(conditionType),
		ObservedGeneration: generation,
		LastTransitionTime: metav1.Now(),
	}
}

// TestReconcileReady checks Ready and ControlPlaneReady during creation, health changes, an
// upgrade from a previous release and deletion.
func TestReconcileReady(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"gitVersion":"v1.34.0"}`))
	}))
	t.Cleanup(apiServer.Close)
	healthyClient, err := kubernetes.NewForConfig(&rest.Config{Host: apiServer.URL})
	if err != nil {
		t.Fatalf("failed to create clientset: %v", err)
	}

	tests := []struct {
		name string
		// generation of the DPUCluster, 1 when not set.
		generation            int64
		phase                 provisioningv1.ClusterPhase
		existing              []metav1.Condition
		healthy               bool
		deleting              bool
		wantErr               bool
		wantPhase             provisioningv1.ClusterPhase
		wantControlPlaneReady metav1.ConditionStatus
		wantControlPlaneCause conditions.ConditionReason
		wantReady             metav1.ConditionStatus
		wantReadyReason       conditions.ConditionReason
	}{
		{
			name:                  "new cluster starts creating and is not Ready",
			phase:                 provisioningv1.PhasePending,
			wantPhase:             provisioningv1.PhaseCreating,
			wantControlPlaneReady: metav1.ConditionUnknown,
			wantControlPlaneCause: conditions.ReasonPending,
			wantReady:             metav1.ConditionFalse,
			wantReadyReason:       conditions.ReasonPending,
		},
		{
			name:  "cluster that is not created yet is not Ready",
			phase: provisioningv1.PhaseCreating,
			existing: []metav1.Condition{
				clusterCondition(provisioningv1.ConditionCreated, metav1.ConditionFalse),
			},
			wantPhase:             provisioningv1.PhaseCreating,
			wantControlPlaneReady: metav1.ConditionUnknown,
			wantControlPlaneCause: conditions.ReasonPending,
			wantReady:             metav1.ConditionFalse,
			wantReadyReason:       conditions.ReasonPending,
		},
		{
			name:  "created cluster with a healthy API server is Ready",
			phase: provisioningv1.PhaseCreating,
			existing: []metav1.Condition{
				clusterCondition(provisioningv1.ConditionCreated, metav1.ConditionTrue),
				clusterCondition(provisioningv1.ConditionEtcdEncryptionRotationInProgress, metav1.ConditionFalse),
			},
			healthy:               true,
			wantPhase:             provisioningv1.PhaseReady,
			wantControlPlaneReady: metav1.ConditionTrue,
			wantControlPlaneCause: conditions.ReasonSuccess,
			wantReady:             metav1.ConditionTrue,
			wantReadyReason:       conditions.ReasonSuccess,
		},
		{
			name:       "Ready cluster from a previous release stays Ready at a new generation",
			generation: 2,
			phase:      provisioningv1.PhaseReady,
			existing: []metav1.Condition{
				clusterConditionAt(provisioningv1.ConditionCreated, metav1.ConditionTrue, 2),
				clusterConditionAt(provisioningv1.ConditionReady, metav1.ConditionTrue, 1),
			},
			healthy:               true,
			wantPhase:             provisioningv1.PhaseReady,
			wantControlPlaneReady: metav1.ConditionTrue,
			wantControlPlaneCause: conditions.ReasonSuccess,
			wantReady:             metav1.ConditionTrue,
			wantReadyReason:       conditions.ReasonSuccess,
		},
		{
			name:  "failed health check is reported on ControlPlaneReady",
			phase: provisioningv1.PhaseReady,
			existing: []metav1.Condition{
				clusterCondition(provisioningv1.ConditionCreated, metav1.ConditionTrue),
				clusterCondition(provisioningv1.ConditionReady, metav1.ConditionTrue),
			},
			wantErr:               true,
			wantPhase:             provisioningv1.PhaseNotReady,
			wantControlPlaneReady: metav1.ConditionFalse,
			wantControlPlaneCause: reasonHealthCheckFailed,
			wantReady:             metav1.ConditionFalse,
			wantReadyReason:       conditions.ReasonPending,
		},
		{
			name:  "Ready cluster is not Ready once a cluster manager condition is False",
			phase: provisioningv1.PhaseReady,
			existing: []metav1.Condition{
				clusterCondition(provisioningv1.ConditionCreated, metav1.ConditionTrue),
				clusterCondition(provisioningv1.ConditionKeepalivedReady, metav1.ConditionFalse),
				clusterCondition(provisioningv1.ConditionReady, metav1.ConditionTrue),
			},
			healthy:               true,
			wantPhase:             provisioningv1.PhaseNotReady,
			wantControlPlaneReady: metav1.ConditionUnknown,
			wantControlPlaneCause: conditions.ReasonPending,
			wantReady:             metav1.ConditionFalse,
			wantReadyReason:       conditions.ReasonPending,
		},
		{
			name:  "cluster in deletion is not Ready",
			phase: provisioningv1.PhaseReady,
			existing: []metav1.Condition{
				clusterCondition(provisioningv1.ConditionCreated, metav1.ConditionTrue),
				clusterCondition(provisioningv1.ConditionReady, metav1.ConditionTrue),
			},
			healthy:               true,
			deleting:              true,
			wantPhase:             provisioningv1.PhaseReady,
			wantControlPlaneReady: metav1.ConditionFalse,
			wantControlPlaneCause: conditions.ReasonAwaitingDeletion,
			wantReady:             metav1.ConditionFalse,
			wantReadyReason:       conditions.ReasonAwaitingDeletion,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := context.Background()
			scheme := runtime.NewScheme()
			g.Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
			generation := tt.generation
			if generation == 0 {
				generation = 1
			}

			dc := &provisioningv1.DPUCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-cluster",
					Namespace:  "default",
					UID:        types.UID("test-cluster-uid"),
					Generation: generation,
					Finalizers: []string{provisioningv1.FinalizerInternalCleanUp},
				},
				Status: provisioningv1.DPUClusterStatus{
					Phase:      tt.phase,
					Conditions: tt.existing,
				},
			}
			objects := []client.Object{dc}
			if tt.deleting {
				// A DPU of the cluster keeps the finalizer, and with it the object, in place.
				dc.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
				objects = append(objects, &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-dpu",
						Namespace: "default",
					},
					Spec: provisioningv1.DPUSpec{
						Cluster: provisioningv1.K8sCluster{
							Name:      dc.Name,
							Namespace: dc.Namespace,
						},
					},
				})
			}
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				WithStatusSubresource(dc).
				Build()
			r := &DPUClusterReconciler{
				Client:    c,
				Scheme:    scheme,
				Allocator: allocator.NewAllocator(c),
			}
			if tt.healthy {
				r.adminClients.Store(dc.UID, healthyClient)
			}

			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dc)})
			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
			} else {
				g.Expect(err).NotTo(HaveOccurred())
			}

			patched := &provisioningv1.DPUCluster{}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(dc), patched)).To(Succeed())
			g.Expect(patched.Generation).To(Equal(generation))
			g.Expect(patched.Status.Phase).To(Equal(tt.wantPhase))

			controlPlaneReady := conditions.Get(patched, conditions.ConditionType(provisioningv1.ConditionControlPlaneReady))
			g.Expect(controlPlaneReady).NotTo(BeNil())
			g.Expect(controlPlaneReady.Status).To(Equal(tt.wantControlPlaneReady))
			g.Expect(controlPlaneReady.Reason).To(Equal(string(tt.wantControlPlaneCause)))
			g.Expect(controlPlaneReady.ObservedGeneration).To(Equal(patched.Generation))

			ready := conditions.Get(patched, conditions.TypeReady)
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Status).To(Equal(tt.wantReady))
			g.Expect(ready.Reason).To(Equal(string(tt.wantReadyReason)))
			g.Expect(ready.ObservedGeneration).To(Equal(patched.Generation))
		})
	}
}

func TestIsDPUClusterReadinessAggregationIgnoredCondition(t *testing.T) {
	tests := []struct {
		name          string
		conditionType provisioningv1.ConditionType
		want          bool
	}{
		{
			name:          "Ready",
			conditionType: provisioningv1.ConditionReady,
			want:          true,
		},
		{
			name:          "ControlPlaneReady",
			conditionType: provisioningv1.ConditionControlPlaneReady,
			want:          true,
		},
		{
			name:          "rotation in progress",
			conditionType: provisioningv1.ConditionEtcdEncryptionRotationInProgress,
			want:          true,
		},
		{
			name:          "rotation blocked",
			conditionType: provisioningv1.ConditionEtcdEncryptionRotationBlocked,
			want:          true,
		},
		{
			name:          "Created",
			conditionType: provisioningv1.ConditionCreated,
			want:          false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isDPUClusterReadinessAggregationIgnoredCondition(tt.conditionType); got != tt.want {
				t.Fatalf("isDPUClusterReadinessAggregationIgnoredCondition(%q) = %t, want %t",
					tt.conditionType, got, tt.want)
			}
		})
	}
}

// TestReconcileDeleteWithoutDPUs checks that a cluster no DPU references is deleted in two
// reconciles without an error: the first reports the deletion, the second removes the finalizer.
func TestReconcileDeleteWithoutDPUs(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	scheme := runtime.NewScheme()
	g.Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())

	dc := &provisioningv1.DPUCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-cluster",
			Namespace:         "default",
			UID:               types.UID("test-cluster-uid"),
			Generation:        1,
			DeletionTimestamp: &metav1.Time{Time: metav1.Now().Time},
			Finalizers:        []string{provisioningv1.FinalizerInternalCleanUp},
		},
		Status: provisioningv1.DPUClusterStatus{
			Phase: provisioningv1.PhaseReady,
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(dc).
		WithStatusSubresource(dc).
		Build()
	r := &DPUClusterReconciler{
		Client:    c,
		Scheme:    scheme,
		Allocator: allocator.NewAllocator(c),
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dc)}

	_, err := r.Reconcile(ctx, request)
	g.Expect(err).NotTo(HaveOccurred())
	patched := &provisioningv1.DPUCluster{}
	g.Expect(c.Get(ctx, request.NamespacedName, patched)).To(Succeed())
	ready := conditions.Get(patched, conditions.TypeReady)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(ready.Reason).To(Equal(string(conditions.ReasonAwaitingDeletion)))

	_, err = r.Reconcile(ctx, request)
	g.Expect(err).NotTo(HaveOccurred())
	err = c.Get(ctx, request.NamespacedName, &provisioningv1.DPUCluster{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

// TestReconcileDeleteAfterFinalizerRemoved checks that a deleting cluster that only the cluster
// manager still holds reports the deletion and is then left alone: no DPU list and no update.
func TestReconcileDeleteAfterFinalizerRemoved(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	scheme := runtime.NewScheme()
	g.Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())

	dc := &provisioningv1.DPUCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-cluster",
			Namespace:         "default",
			UID:               types.UID("test-cluster-uid"),
			Generation:        1,
			DeletionTimestamp: &metav1.Time{Time: metav1.Now().Time},
			Finalizers:        []string{provisioningv1.FinalizerCleanUp},
		},
		Status: provisioningv1.DPUClusterStatus{
			Phase: provisioningv1.PhaseReady,
		},
	}
	failDeleteWork := interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			return fmt.Errorf("unexpected list of %T", list)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			return fmt.Errorf("unexpected update of %T", obj)
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(dc).
		WithStatusSubresource(dc).
		WithInterceptorFuncs(failDeleteWork).
		Build()
	r := &DPUClusterReconciler{
		Client:    c,
		Scheme:    scheme,
		Allocator: allocator.NewAllocator(c),
	}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dc)}

	_, err := r.Reconcile(ctx, request)
	g.Expect(err).NotTo(HaveOccurred())
	patched := &provisioningv1.DPUCluster{}
	g.Expect(c.Get(ctx, request.NamespacedName, patched)).To(Succeed())
	ready := conditions.Get(patched, conditions.TypeReady)
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(ready.Reason).To(Equal(string(conditions.ReasonAwaitingDeletion)))

	_, err = r.Reconcile(ctx, request)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(c.Get(ctx, request.NamespacedName, patched)).To(Succeed())
	g.Expect(patched.Finalizers).To(ConsistOf(provisioningv1.FinalizerCleanUp))
}

// TestReconcileDeleteStopsAllocation checks that the first reconcile of a deleting cluster tells
// the allocator, so no DPU is assigned to the cluster after it.
func TestReconcileDeleteStopsAllocation(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	scheme := runtime.NewScheme()
	g.Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())

	dc := &provisioningv1.DPUCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-cluster",
			Namespace:  "default",
			UID:        types.UID("test-cluster-uid"),
			Generation: 1,
			Finalizers: []string{provisioningv1.FinalizerInternalCleanUp},
		},
		Spec: provisioningv1.DPUClusterSpec{
			MaxNodes: 10,
		},
		Status: provisioningv1.DPUClusterStatus{
			Phase: provisioningv1.PhaseReady,
		},
	}
	assigned := &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "assigned-dpu",
			Namespace: "default",
			UID:       types.UID("assigned-dpu-uid"),
		},
	}
	late := &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "late-dpu",
			Namespace: "default",
			UID:       types.UID("late-dpu-uid"),
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(dc, assigned, late).
		WithStatusSubresource(dc).
		Build()
	clusterAllocator := allocator.NewAllocator(c)
	r := &DPUClusterReconciler{
		Client:    c,
		Scheme:    scheme,
		Allocator: clusterAllocator,
	}

	// The first allocation syncs the allocator with the API server. From here on it only learns
	// about a cluster from the reconciler.
	_, err := clusterAllocator.Allocate(ctx, assigned)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(assigned.Spec.Cluster.Name).To(Equal(dc.Name))

	g.Expect(c.Delete(ctx, dc)).To(Succeed())
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(dc)})
	g.Expect(err).NotTo(HaveOccurred())

	_, err = clusterAllocator.Allocate(ctx, late)
	g.Expect(err).To(MatchError(ContainSubstring("no feasible cluster found")))
	g.Expect(late.Spec.Cluster.Name).To(BeEmpty())
}
