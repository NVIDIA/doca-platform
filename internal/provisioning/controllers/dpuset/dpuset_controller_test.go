/*
  COPYRIGHT 2026 NVIDIA
  Licensed under the Apache License, Version 2.0 (the License);
  you may not use this file except in compliance with the License.
  You may obtain a copy of the License at
      http://www.apache.org/licenses/LICENSE-2.0
  Unless required by applicable law or agreed to in writing, software
  distributed under the License is distributed on an AS IS BASIS,
  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
  See the License for the specific language governing permissions and
  limitations under the License.
*/

package dpuset

import (
	"context"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/events"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const testNamespace = "test-namespace"

var _ = Describe("DPUSetReconciler getDPUDeviceMap", func() {
	var (
		ctx        context.Context
		reconciler *DPUSetReconciler
		scheme     *runtime.Scheme
	)

	BeforeEach(func() {
		ctx = context.Background()
		scheme = runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
	})

	// selectorsFor parses the DPUSet's selectors the way Handle does before calling
	// getDPUDeviceMap.
	selectorsFor := func(dpuSet *provisioningv1.DPUSet) dpuSetSelectors {
		selectors, err := parseDPUSetSelectors(dpuSet)
		Expect(err).NotTo(HaveOccurred())
		return selectors
	}

	Context("when listing DPU devices", func() {
		It("should exclude DPU devices from deleted DPUNodes", func() {
			// Create test data
			namespace := testNamespace
			now := metav1.Now()

			// Create a normal DPUNode (not being deleted)
			normalDPUNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "normal-dpunode",
					Namespace: namespace,
					Labels: map[string]string{
						"node-type": "normal",
					},
				},
			}

			// Create a DPUNode being deleted (has DeletionTimestamp and Finalizers)
			deletingDPUNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "deleting-dpunode",
					Namespace:         namespace,
					DeletionTimestamp: &now,
					Finalizers:        []string{"test-finalizer"},
					Labels: map[string]string{
						"node-type": "deleting",
					},
				},
			}

			// Create DPUDevices for the normal DPUNode
			normalDPUDevice1 := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "normal-device-1",
					Namespace: namespace,
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "normal-dpunode",
					},
				},
			}

			normalDPUDevice2 := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "normal-device-2",
					Namespace: namespace,
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "normal-dpunode",
					},
				},
			}

			// Create DPUDevices for the deleting DPUNode
			deletingDPUDevice1 := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "deleting-device-1",
					Namespace: namespace,
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "deleting-dpunode",
					},
				},
			}

			deletingDPUDevice2 := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "deleting-device-2",
					Namespace: namespace,
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "deleting-dpunode",
					},
				},
			}

			// Create DPUSet with no specific selectors (select all)
			dpuSet := &provisioningv1.DPUSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpuset",
					Namespace: namespace,
				},
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{
						Type: provisioningv1.OnDeleteStrategyType,
					},
					DPUNodeSelector:   nil, // Select all nodes
					DPUDeviceSelector: nil, // Select all devices
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							DPUFlavor:  ptr.To("test-flavor"),
							NodeEffect: provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
						},
					},
				},
			}

			// Create fake client with all objects
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(normalDPUNode, deletingDPUNode,
					normalDPUDevice1, normalDPUDevice2,
					deletingDPUDevice1, deletingDPUDevice2).
				Build()

			reconciler = &DPUSetReconciler{
				Client: fakeClient,
				Scheme: scheme,
			}

			// Call getDPUDeviceMap
			dpuDeviceMap, err := reconciler.getDPUDeviceMap(ctx, dpuSet, selectorsFor(dpuSet))

			// Assertions
			Expect(err).ToNot(HaveOccurred())
			// Should only contain devices from the normal DPUNode
			Expect(dpuDeviceMap).To(HaveLen(2))
			Expect(dpuDeviceMap).To(HaveKey("normal-device-1"))
			Expect(dpuDeviceMap).To(HaveKey("normal-device-2"))
			// Should NOT contain devices from the deleting DPUNode
			Expect(dpuDeviceMap).ToNot(HaveKey("deleting-device-1"))
			Expect(dpuDeviceMap).ToNot(HaveKey("deleting-device-2"))
		})

		It("should include DPU devices from all non-deleted DPUNodes when no selector is specified", func() {
			namespace := testNamespace

			// Create multiple normal DPUNodes
			dpuNode1 := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpunode-1",
					Namespace: namespace,
				},
			}

			dpuNode2 := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpunode-2",
					Namespace: namespace,
				},
			}

			// Create DPUDevices for both nodes
			device1 := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "device-1",
					Namespace: namespace,
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "dpunode-1",
					},
				},
			}

			device2 := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "device-2",
					Namespace: namespace,
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "dpunode-2",
					},
				},
			}

			dpuSet := &provisioningv1.DPUSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpuset",
					Namespace: namespace,
				},
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{
						Type: provisioningv1.OnDeleteStrategyType,
					},
					DPUNodeSelector:   nil,
					DPUDeviceSelector: nil,
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							DPUFlavor:  ptr.To("test-flavor"),
							NodeEffect: provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
						},
					},
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuNode1, dpuNode2, device1, device2).
				Build()

			reconciler = &DPUSetReconciler{
				Client: fakeClient,
				Scheme: scheme,
			}

			dpuDeviceMap, err := reconciler.getDPUDeviceMap(ctx, dpuSet, selectorsFor(dpuSet))

			Expect(err).ToNot(HaveOccurred())
			Expect(dpuDeviceMap).To(HaveLen(2))
			Expect(dpuDeviceMap).To(HaveKey("device-1"))
			Expect(dpuDeviceMap).To(HaveKey("device-2"))
		})

		It("should return empty map when all DPUNodes are being deleted", func() {
			namespace := testNamespace
			now := metav1.Now()

			// Create only deleting DPUNodes
			deletingNode1 := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "deleting-node-1",
					Namespace:         namespace,
					DeletionTimestamp: &now,
					Finalizers:        []string{"test-finalizer"},
				},
			}

			deletingNode2 := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "deleting-node-2",
					Namespace:         namespace,
					DeletionTimestamp: &now,
					Finalizers:        []string{"test-finalizer"},
				},
			}

			// Create devices for the deleting nodes
			device1 := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "device-1",
					Namespace: namespace,
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "deleting-node-1",
					},
				},
			}

			device2 := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "device-2",
					Namespace: namespace,
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "deleting-node-2",
					},
				},
			}

			dpuSet := &provisioningv1.DPUSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpuset",
					Namespace: namespace,
				},
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{
						Type: provisioningv1.OnDeleteStrategyType,
					},
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							DPUFlavor:  ptr.To("test-flavor"),
							NodeEffect: provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
						},
					},
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(deletingNode1, deletingNode2, device1, device2).
				Build()

			reconciler = &DPUSetReconciler{
				Client: fakeClient,
				Scheme: scheme,
			}

			dpuDeviceMap, err := reconciler.getDPUDeviceMap(ctx, dpuSet, selectorsFor(dpuSet))

			Expect(err).ToNot(HaveOccurred())
			// Should return empty map since all nodes are being deleted
			Expect(dpuDeviceMap).To(BeEmpty())
		})

		It("should respect DPUNodeSelector and exclude deleted nodes", func() {
			namespace := testNamespace
			now := metav1.Now()

			// Create a normal DPUNode with label
			normalNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "labeled-node",
					Namespace: namespace,
					Labels: map[string]string{
						"environment": "production",
					},
				},
			}

			// Create a deleting DPUNode with same label
			deletingNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "deleting-labeled-node",
					Namespace:         namespace,
					DeletionTimestamp: &now,
					Finalizers:        []string{"test-finalizer"},
					Labels: map[string]string{
						"environment": "production",
					},
				},
			}

			// Create devices
			normalDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "normal-device",
					Namespace: namespace,
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "labeled-node",
					},
				},
			}

			deletingDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "deleting-device",
					Namespace: namespace,
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "deleting-labeled-node",
					},
				},
			}

			// Create DPUSet with node selector
			dpuSet := &provisioningv1.DPUSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpuset",
					Namespace: namespace,
				},
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{
						Type: provisioningv1.OnDeleteStrategyType,
					},
					DPUNodeSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"environment": "production",
						},
					},
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							DPUFlavor:  ptr.To("test-flavor"),
							NodeEffect: provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
						},
					},
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(normalNode, deletingNode, normalDevice, deletingDevice).
				Build()

			reconciler = &DPUSetReconciler{
				Client: fakeClient,
				Scheme: scheme,
			}

			dpuDeviceMap, err := reconciler.getDPUDeviceMap(ctx, dpuSet, selectorsFor(dpuSet))

			Expect(err).ToNot(HaveOccurred())
			// Should only include device from the normal node
			Expect(dpuDeviceMap).To(HaveLen(1))
			Expect(dpuDeviceMap).To(HaveKey("normal-device"))
			Expect(dpuDeviceMap).ToNot(HaveKey("deleting-device"))
		})

		It("should respect DPUDeviceSelector and exclude devices from deleted nodes", func() {
			namespace := testNamespace
			now := metav1.Now()

			normalNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "normal-node",
					Namespace: namespace,
				},
			}

			deletingNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "deleting-node",
					Namespace:         namespace,
					DeletionTimestamp: &now,
					Finalizers:        []string{"test-finalizer"},
				},
			}

			// Create devices with specific labels
			normalDeviceWithLabel := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "normal-device-with-label",
					Namespace: namespace,
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "normal-node",
						"device-type":                   "accelerator",
					},
				},
			}

			normalDeviceWithoutLabel := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "normal-device-without-label",
					Namespace: namespace,
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "normal-node",
					},
				},
			}

			deletingDeviceWithLabel := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "deleting-device-with-label",
					Namespace: namespace,
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "deleting-node",
						"device-type":                   "accelerator",
					},
				},
			}

			// DPUSet with device selector
			dpuSet := &provisioningv1.DPUSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpuset",
					Namespace: namespace,
				},
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{
						Type: provisioningv1.OnDeleteStrategyType,
					},
					DPUDeviceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"device-type": "accelerator",
						},
					},
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							DPUFlavor:  ptr.To("test-flavor"),
							NodeEffect: provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
						},
					},
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(normalNode, deletingNode,
					normalDeviceWithLabel, normalDeviceWithoutLabel, deletingDeviceWithLabel).
				Build()

			reconciler = &DPUSetReconciler{
				Client: fakeClient,
				Scheme: scheme,
			}

			dpuDeviceMap, err := reconciler.getDPUDeviceMap(ctx, dpuSet, selectorsFor(dpuSet))

			Expect(err).ToNot(HaveOccurred())
			// Should only include the device with label from normal node
			Expect(dpuDeviceMap).To(HaveLen(1))
			Expect(dpuDeviceMap).To(HaveKey("normal-device-with-label"))
			// Should not include device without label or from deleting node
			Expect(dpuDeviceMap).ToNot(HaveKey("normal-device-without-label"))
			Expect(dpuDeviceMap).ToNot(HaveKey("deleting-device-with-label"))
		})

		It("should handle DPUNode with recent DeletionTimestamp", func() {
			namespace := testNamespace
			// Use a time that's very close to now to ensure the logic is based on
			// DeletionTimestamp existence, not time comparison
			recentTime := metav1.NewTime(time.Now().Add(-1 * time.Second))

			recentlyDeletedNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "recently-deleted-node",
					Namespace:         namespace,
					DeletionTimestamp: &recentTime,
					Finalizers:        []string{"test-finalizer"},
				},
			}

			device := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "device",
					Namespace: namespace,
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "recently-deleted-node",
					},
				},
			}

			dpuSet := &provisioningv1.DPUSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpuset",
					Namespace: namespace,
				},
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{
						Type: provisioningv1.OnDeleteStrategyType,
					},
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							DPUFlavor:  ptr.To("test-flavor"),
							NodeEffect: provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
						},
					},
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(recentlyDeletedNode, device).
				Build()

			reconciler = &DPUSetReconciler{
				Client: fakeClient,
				Scheme: scheme,
			}

			dpuDeviceMap, err := reconciler.getDPUDeviceMap(ctx, dpuSet, selectorsFor(dpuSet))

			Expect(err).ToNot(HaveOccurred())
			// Should return empty map even for recently deleted node
			Expect(dpuDeviceMap).To(BeEmpty())
		})
	})
})

var _ = Describe("DPUSetReconciler BlueFieldSoftware finalizer", func() {
	var (
		ctx    context.Context
		scheme *runtime.Scheme
	)

	const bfsName = "test-bfs"

	BeforeEach(func() {
		ctx = context.Background()
		scheme = runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
	})

	newDPUSet := func() *provisioningv1.DPUSet {
		return &provisioningv1.DPUSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test-dpuset",
				Namespace:  testNamespace,
				Finalizers: []string{provisioningv1.DPUSetFinalizer},
			},
			Spec: provisioningv1.DPUSetSpec{
				Strategy: provisioningv1.DPUSetStrategy{
					Type: provisioningv1.OnDeleteStrategyType,
				},
				DPUTemplate: provisioningv1.DPUTemplate{
					Spec: provisioningv1.DPUTemplateSpec{
						DPUFlavor:         ptr.To("test-flavor"),
						BlueFieldSoftware: &provisioningv1.BlueFieldSoftwareReference{Name: bfsName},
						Cluster:           &provisioningv1.ClusterSpec{},
						NodeEffect:        provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
					},
				},
			},
		}
	}

	Context("Handle", func() {
		It("should persist the DPUSet finalizer before attaching the BlueFieldSoftware finalizer", func() {
			bfs := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{Name: bfsName, Namespace: testNamespace},
			}
			dpuSet := newDPUSet()
			dpuSet.Finalizers = nil

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(bfs, dpuSet).
				Build()
			reconciler := &DPUSetReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			_, err := reconciler.Handle(ctx, dpuSet)
			Expect(err).NotTo(HaveOccurred())
			Expect(dpuSet.Finalizers).To(ContainElement(provisioningv1.DPUSetFinalizer))

			updatedBFS := &provisioningv1.BlueFieldSoftware{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(bfs), updatedBFS)).To(Succeed())
			Expect(updatedBFS.Finalizers).NotTo(ContainElement(provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)))
		})

		It("should add a per-DPUSet finalizer to the referenced BlueFieldSoftware", func() {
			bfs := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{Name: bfsName, Namespace: testNamespace},
			}
			dpuSet := newDPUSet()

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(bfs, dpuSet).
				Build()
			reconciler := &DPUSetReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			_, err := reconciler.Handle(ctx, dpuSet)
			Expect(err).NotTo(HaveOccurred())

			updatedBFS := &provisioningv1.BlueFieldSoftware{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(bfs), updatedBFS)).To(Succeed())
			Expect(updatedBFS.Finalizers).To(ContainElement(provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)))
		})

		It("should attach the BlueFieldSoftware finalizer even when cluster metadata conflicts", func() {
			dpuSet := newDPUSet()
			dpuSet.Spec.DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{"env": "from-dpuset"}
			bfs := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{Name: bfsName, Namespace: testNamespace},
			}
			node := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{Name: "node-1", Namespace: testNamespace},
			}
			device := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "device-1",
					Namespace: testNamespace,
					Labels:    map[string]string{provisioningv1.DPUNodeNameLabel: node.Name},
				},
				Spec: provisioningv1.DPUDeviceSpec{
					Cluster: &provisioningv1.DPUDeviceClusterSpec{
						NodeLabels: map[string]string{"env": "from-device"},
					},
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(bfs, node, device, dpuSet).
				Build()
			reconciler := &DPUSetReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			// Conflict is reported on the DPUSet and does not fail the reconcile, so a
			// protection attempt after this return would never be retried.
			_, err := reconciler.Handle(ctx, dpuSet)
			Expect(err).NotTo(HaveOccurred())

			dpuList := &provisioningv1.DPUList{}
			Expect(fakeClient.List(ctx, dpuList, client.InNamespace(testNamespace))).To(Succeed())
			Expect(dpuList.Items).To(BeEmpty())

			updatedBFS := &provisioningv1.BlueFieldSoftware{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(bfs), updatedBFS)).To(Succeed())
			Expect(updatedBFS.Finalizers).To(ContainElement(provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)))
		})

		It("should return an error when the referenced BlueFieldSoftware does not exist", func() {
			dpuSet := newDPUSet()

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuSet).
				Build()
			reconciler := &DPUSetReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			_, err := reconciler.Handle(ctx, dpuSet)
			Expect(err).To(MatchError(ContainSubstring("failed to get BlueFieldSoftware")))
		})

		It("should leave an existing per-DPUSet finalizer in place", func() {
			dpuSet := newDPUSet()
			bfs := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:       bfsName,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)},
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(bfs, dpuSet).
				Build()
			reconciler := &DPUSetReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			_, err := reconciler.Handle(ctx, dpuSet)
			Expect(err).NotTo(HaveOccurred())

			updatedBFS := &provisioningv1.BlueFieldSoftware{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(bfs), updatedBFS)).To(Succeed())
			Expect(updatedBFS.Finalizers).To(ContainElement(provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)))
		})

		It("should move the finalizer when the BlueFieldSoftware reference changes", func() {
			dpuSet := newDPUSet()
			oldBFS := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "old-bfs",
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)},
				},
			}
			newBFS := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{Name: bfsName, Namespace: testNamespace},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(oldBFS, newBFS, dpuSet).
				Build()
			reconciler := &DPUSetReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			_, err := reconciler.Handle(ctx, dpuSet)
			Expect(err).NotTo(HaveOccurred())

			updatedOld := &provisioningv1.BlueFieldSoftware{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(oldBFS), updatedOld)).To(Succeed())
			Expect(updatedOld.Finalizers).ToNot(ContainElement(provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)))

			updatedNew := &provisioningv1.BlueFieldSoftware{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(newBFS), updatedNew)).To(Succeed())
			Expect(updatedNew.Finalizers).To(ContainElement(provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)))
		})

		It("should keep the old BlueFieldSoftware finalizer while an owned DPU still references it", func() {
			dpuSet := newDPUSet()
			oldBFS := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "old-bfs",
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)},
				},
			}
			newBFS := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{Name: bfsName, Namespace: testNamespace},
			}
			liveDPU := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu-live",
					Namespace: testNamespace,
					Labels: map[string]string{
						cutil.DPUSetNameLabel:      dpuSet.Name,
						cutil.DPUSetNamespaceLabel: dpuSet.Namespace,
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName:       "worker1",
					DPUDeviceName:     "device-1",
					SerialNumber:      "MT250660056F",
					BlueFieldSoftware: ptr.To("old-bfs"),
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(oldBFS, newBFS, liveDPU, dpuSet).
				WithStatusSubresource(&provisioningv1.DPU{}).
				Build()
			reconciler := &DPUSetReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			_, err := reconciler.Handle(ctx, dpuSet)
			Expect(err).NotTo(HaveOccurred())

			updatedOld := &provisioningv1.BlueFieldSoftware{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(oldBFS), updatedOld)).To(Succeed())
			Expect(updatedOld.Finalizers).To(ContainElement(
				provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)))

			updatedNew := &provisioningv1.BlueFieldSoftware{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(newBFS), updatedNew)).To(Succeed())
			Expect(updatedNew.Finalizers).To(ContainElement(
				provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)))
		})

		It("should keep the finalizer when the reference is cleared but an owned DPU still uses the BlueFieldSoftware", func() {
			dpuSet := newDPUSet()
			dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware = nil
			bfs := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:       bfsName,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)},
				},
			}
			liveDPU := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu-live",
					Namespace: testNamespace,
					Labels: map[string]string{
						cutil.DPUSetNameLabel:      dpuSet.Name,
						cutil.DPUSetNamespaceLabel: dpuSet.Namespace,
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName:       "worker1",
					DPUDeviceName:     "device-1",
					SerialNumber:      "MT250660056F",
					BlueFieldSoftware: ptr.To(bfsName),
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(bfs, liveDPU, dpuSet).
				WithStatusSubresource(&provisioningv1.DPU{}).
				Build()
			reconciler := &DPUSetReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			_, err := reconciler.Handle(ctx, dpuSet)
			Expect(err).NotTo(HaveOccurred())

			updatedBFS := &provisioningv1.BlueFieldSoftware{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(bfs), updatedBFS)).To(Succeed())
			Expect(updatedBFS.Finalizers).To(ContainElement(provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)))
		})

		It("should remove the finalizer when the BlueFieldSoftware reference is cleared", func() {
			dpuSet := newDPUSet()
			dpuSet.Spec.DPUTemplate.Spec.BlueFieldSoftware = nil
			bfs := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:       bfsName,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)},
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(bfs, dpuSet).
				Build()
			reconciler := &DPUSetReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			_, err := reconciler.Handle(ctx, dpuSet)
			Expect(err).NotTo(HaveOccurred())

			updatedBFS := &provisioningv1.BlueFieldSoftware{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(bfs), updatedBFS)).To(Succeed())
			Expect(updatedBFS.Finalizers).ToNot(ContainElement(provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)))
		})
	})

	Context("createDPU", func() {
		It("should set BlueFieldSoftware on the DPU from the template", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "device-1",
					Namespace: testNamespace,
					Labels:    map[string]string{provisioningv1.DPUNodeNameLabel: "node-1"},
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice).
				Build()
			reconciler := &DPUSetReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			Expect(reconciler.createDPU(ctx, newDPUSet(), dpuDevice)).To(Succeed())

			dpuList := &provisioningv1.DPUList{}
			Expect(fakeClient.List(ctx, dpuList, client.InNamespace(testNamespace))).To(Succeed())
			Expect(dpuList.Items).To(HaveLen(1))
			Expect(dpuList.Items[0].Spec.BlueFieldSoftware).To(HaveValue(Equal(bfsName)))
		})
	})

	Context("reconcileDelete", func() {
		It("should remove this DPUSet's finalizer from the referenced BlueFieldSoftware once all DPUs are gone", func() {
			dpuSet := newDPUSet()
			bfs := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:       bfsName,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)},
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(bfs).
				Build()
			reconciler := &DPUSetReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			Expect(reconciler.reconcileDelete(ctx, dpuSet)).To(Succeed())

			updatedBFS := &provisioningv1.BlueFieldSoftware{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(bfs), updatedBFS)).To(Succeed())
			Expect(updatedBFS.Finalizers).ToNot(ContainElement(provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)))
		})

		It("should skip gracefully when the BlueFieldSoftware is already gone", func() {
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				Build()
			reconciler := &DPUSetReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			Expect(reconciler.reconcileDelete(ctx, newDPUSet())).To(Succeed())
		})

		It("should leave another DPUSet's finalizer on the same BlueFieldSoftware", func() {
			dpuSet := newDPUSet()
			otherDPUSet := newDPUSet()
			otherDPUSet.Name = "other-dpuset"
			bfs := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:      bfsName,
					Namespace: testNamespace,
					Finalizers: []string{
						provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name),
						provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(otherDPUSet.Name),
					},
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(bfs).
				Build()
			reconciler := &DPUSetReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			Expect(reconciler.reconcileDelete(ctx, dpuSet)).To(Succeed())

			updatedBFS := &provisioningv1.BlueFieldSoftware{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(bfs), updatedBFS)).To(Succeed())
			Expect(updatedBFS.Finalizers).ToNot(ContainElement(provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)))
			Expect(updatedBFS.Finalizers).To(ContainElement(provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(otherDPUSet.Name)))
		})

		It("should not touch the BlueFieldSoftware finalizer while owned DPUs still exist", func() {
			dpuSet := newDPUSet()
			bfs := &provisioningv1.BlueFieldSoftware{
				ObjectMeta: metav1.ObjectMeta{
					Name:       bfsName,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)},
				},
			}
			ownedDPU := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "owned-dpu",
					Namespace: testNamespace,
					Labels: map[string]string{
						cutil.DPUSetNameLabel:      "test-dpuset",
						cutil.DPUSetNamespaceLabel: testNamespace,
					},
					// Keep the DPU around after the delete call so cleanup is still pending.
					Finalizers: []string{"test-finalizer"},
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(bfs, ownedDPU).
				Build()
			reconciler := &DPUSetReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}

			Expect(reconciler.reconcileDelete(ctx, dpuSet)).To(Succeed())

			By("reporting the DPU that still exists")
			reconciled := conditions.Get(dpuSet, provisioningv1.ConditionDPUSetReconciled)
			Expect(reconciled).NotTo(BeNil())
			Expect(reconciled.Status).To(Equal(metav1.ConditionFalse))
			Expect(reconciled.Reason).To(Equal(string(conditions.ReasonAwaitingDeletion)))
			Expect(reconciled.Message).To(Equal("1 DPU(s) still exist"))

			updatedBFS := &provisioningv1.BlueFieldSoftware{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(bfs), updatedBFS)).To(Succeed())
			Expect(updatedBFS.Finalizers).To(ContainElement(provisioningv1.BlueFieldSoftwareFinalizerForDPUSet(dpuSet.Name)))
		})

		// newOwnedDPU returns a DPU owned by the DPUSet under test.
		newOwnedDPU := func() *provisioningv1.DPU {
			return &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "owned-dpu",
					Namespace: testNamespace,
					Labels: map[string]string{
						cutil.DPUSetNameLabel:      "test-dpuset",
						cutil.DPUSetNamespaceLabel: testNamespace,
					},
				},
			}
		}

		// newReconcilerFailingDPUDelete returns a reconciler whose client fails every DPU delete
		// with the given error.
		newReconcilerFailingDPUDelete := func(deleteErr error, objs ...client.Object) *DPUSetReconciler {
			funcs := interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*provisioningv1.DPU); ok {
						return deleteErr
					}
					return c.Delete(ctx, obj, opts...)
				},
			}
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objs...).
				WithInterceptorFuncs(funcs).
				Build()
			return &DPUSetReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				Recorder: record.NewFakeRecorder(10),
			}
		}

		It("should report the DPU that failed to delete", func() {
			dpuSet := newDPUSet()
			reconciler := newReconcilerFailingDPUDelete(apierrors.NewServiceUnavailable("boom"), newOwnedDPU())

			Expect(reconciler.reconcileDelete(ctx, dpuSet)).To(MatchError(ContainSubstring("boom")))

			reconciled := conditions.Get(dpuSet, provisioningv1.ConditionDPUSetReconciled)
			Expect(reconciled).NotTo(BeNil())
			Expect(reconciled.Status).To(Equal(metav1.ConditionFalse))
			Expect(reconciled.Reason).To(Equal(string(conditions.ReasonAwaitingDeletion)))
			Expect(reconciled.Message).To(And(ContainSubstring("owned-dpu"), ContainSubstring("boom")))
		})

		It("should not fail when a DPU is already gone at the delete call", func() {
			dpuSet := newDPUSet()
			notFound := apierrors.NewNotFound(provisioningv1.GroupVersion.WithResource("dpus").GroupResource(), "owned-dpu")
			reconciler := newReconcilerFailingDPUDelete(notFound, newOwnedDPU())

			Expect(reconciler.reconcileDelete(ctx, dpuSet)).To(Succeed())

			By("waiting for the next reconcile to see the DPU gone")
			reconciled := conditions.Get(dpuSet, provisioningv1.ConditionDPUSetReconciled)
			Expect(reconciled).NotTo(BeNil())
			Expect(reconciled.Reason).To(Equal(string(conditions.ReasonAwaitingDeletion)))
			Expect(reconciled.Message).To(Equal("1 DPU(s) still exist"))
		})
	})
})

var _ = Describe("DPUSetReconciler needDisruptDPU", func() {
	var reconciler *DPUSetReconciler

	BeforeEach(func() {
		reconciler = &DPUSetReconciler{}
	})

	type testCase struct {
		dpuSetBFB      string
		dpuSetFlavor   *string
		dpuSetSB       *bool
		dpuBFB         string
		dpuFlavor      string
		dpuSB          *bool
		expectedResult bool
	}

	DescribeTable("should detect immutable field changes that require DPU recreation",
		func(tc testCase) {
			dpuSet := provisioningv1.DPUSet{
				Spec: provisioningv1.DPUSetSpec{
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							BFB:        &provisioningv1.BFBReference{Name: tc.dpuSetBFB},
							DPUFlavor:  tc.dpuSetFlavor,
							SecureBoot: tc.dpuSetSB,
						},
					},
				},
			}
			dpu := provisioningv1.DPU{
				Spec: provisioningv1.DPUSpec{
					BFB:        ptr.To(tc.dpuBFB),
					DPUFlavor:  tc.dpuFlavor,
					SecureBoot: tc.dpuSB,
				},
			}
			Expect(reconciler.needDisruptDPU(dpuSet, dpu, nil, templateEval{})).To(Equal(tc.expectedResult))
		},
		Entry("no changes - all fields match", testCase{
			dpuSetBFB: "bfb-v1", dpuSetFlavor: ptr.To("flavor-a"), dpuSetSB: ptr.To(true),
			dpuBFB: "bfb-v1", dpuFlavor: "flavor-a", dpuSB: ptr.To(true),
			expectedResult: false,
		}),
		Entry("no changes - SecureBoot nil on both sides", testCase{
			dpuSetBFB: "bfb-v1", dpuSetFlavor: ptr.To("flavor-a"), dpuSetSB: nil,
			dpuBFB: "bfb-v1", dpuFlavor: "flavor-a", dpuSB: nil,
			expectedResult: false,
		}),
		Entry("BFB changed", testCase{
			dpuSetBFB: "bfb-v2", dpuSetFlavor: ptr.To("flavor-a"), dpuSetSB: nil,
			dpuBFB: "bfb-v1", dpuFlavor: "flavor-a", dpuSB: nil,
			expectedResult: true,
		}),
		Entry("DPUFlavor changed", testCase{
			dpuSetBFB: "bfb-v1", dpuSetFlavor: ptr.To("flavor-b"), dpuSetSB: nil,
			dpuBFB: "bfb-v1", dpuFlavor: "flavor-a", dpuSB: nil,
			expectedResult: true,
		}),
		Entry("SecureBoot changed from nil to non-nil", testCase{
			dpuSetBFB: "bfb-v1", dpuSetFlavor: ptr.To("flavor-a"), dpuSetSB: ptr.To(true),
			dpuBFB: "bfb-v1", dpuFlavor: "flavor-a", dpuSB: nil,
			expectedResult: true,
		}),
		Entry("SecureBoot value changed", testCase{
			dpuSetBFB: "bfb-v1", dpuSetFlavor: ptr.To("flavor-a"), dpuSetSB: ptr.To(false),
			dpuBFB: "bfb-v1", dpuFlavor: "flavor-a", dpuSB: ptr.To(true),
			expectedResult: true,
		}),
	)

	DescribeTable("BF4 DPUSet with BlueFieldSoftware only (no BFB)",
		func(dpuSetBFS, dpuBFS string, expectedResult bool) {
			dpuSet := provisioningv1.DPUSet{
				Spec: provisioningv1.DPUSetSpec{
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							BlueFieldSoftware: &provisioningv1.BlueFieldSoftwareReference{Name: dpuSetBFS},
							DPUFlavor:         ptr.To("bf4-flavor"),
						},
					},
				},
			}
			dpu := provisioningv1.DPU{
				Spec: provisioningv1.DPUSpec{
					BlueFieldSoftware: ptr.To(dpuBFS),
					DPUFlavor:         "bf4-flavor",
				},
			}
			Expect(reconciler.needDisruptDPU(dpuSet, dpu, nil, templateEval{})).To(Equal(expectedResult))
		},
		Entry("no changes - BlueFieldSoftware matches, BFB omitted", "bfsw-v1", "bfsw-v1", false),
		Entry("BlueFieldSoftware changed", "bfsw-v2", "bfsw-v1", true),
		Entry("DPU missing BlueFieldSoftware", "bfsw-v1", "", true),
	)
})

var _ = Describe("DPUSetReconciler rolloutRolling", func() {
	var (
		dpuSet *provisioningv1.DPUSet
		scheme *runtime.Scheme
	)

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())

		dpuSet = &provisioningv1.DPUSet{
			Spec: provisioningv1.DPUSetSpec{
				DPUTemplate: provisioningv1.DPUTemplate{
					Spec: provisioningv1.DPUTemplateSpec{
						BFB:       &provisioningv1.BFBReference{Name: "bfb-v2"},
						DPUFlavor: ptr.To("flavor"),
					},
				},
			},
		}
	})

	newDPU := func(name string, ready bool) provisioningv1.DPU {
		condition := metav1.Condition{
			Type:   provisioningv1.DPUCondReady.String(),
			Status: metav1.ConditionTrue,
			Reason: "Ready",
		}
		if !ready {
			condition.Status = metav1.ConditionFalse
			condition.Reason = "NotReady"
		}
		return provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: provisioningv1.DPUSpec{
				BFB:       ptr.To("bfb-v1"),
				DPUFlavor: "flavor",
			},
			Status: provisioningv1.DPUStatus{Conditions: []metav1.Condition{condition}},
		}
	}

	runRollout := func(maxUnavailable int32, total int, dpus ...provisioningv1.DPU) []provisioningv1.DPU {
		dpuMap := map[string]provisioningv1.DPU{}
		objects := make([]client.Object, 0, len(dpus))
		for i := range dpus {
			dpu := dpus[i]
			dpuMap[dpu.Name] = dpu
			objects = append(objects, &dpu)
		}

		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
		reconciler := &DPUSetReconciler{
			Client:   fakeClient,
			Options:  DPUSetOptions{MaxUnavailableDPUNodes: maxUnavailable},
			Recorder: record.NewFakeRecorder(10),
		}

		Expect(reconciler.rolloutRolling(context.Background(), dpuSet, dpuMap, total, nil, nil)).To(Succeed())

		remaining := &provisioningv1.DPUList{}
		Expect(fakeClient.List(context.Background(), remaining)).To(Succeed())
		return remaining.Items
	}

	It("should limit deletion using maxUnavailableDPUNodes", func() {
		remaining := runRollout(2, 4,
			newDPU("dpu-1", true),
			newDPU("dpu-2", true),
			newDPU("dpu-3", true),
			newDPU("dpu-4", true),
		)
		Expect(remaining).To(HaveLen(2))
	})

	It("should count an in-place Ready DPU against maxUnavailableDPUNodes", func() {
		inPlace := newDPU("dpu-inplace", true)
		inPlace.Spec.BFB = ptr.To("bfb-v2")
		inPlace.Status.Phase = provisioningv1.DPUReady
		inPlace.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{InProgress: ptr.To(true)}

		remaining := runRollout(1, 2, inPlace, newDPU("dpu-drift", true))
		Expect(remaining).To(ConsistOf(
			HaveField("Name", "dpu-inplace"),
			HaveField("Name", "dpu-drift"),
		))
	})

	It("should replace in-place with a delete when that DPU has disruptive drift", func() {
		inPlace := newDPU("dpu-inplace", true)
		inPlace.Status.Phase = provisioningv1.DPUReady
		inPlace.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{InProgress: ptr.To(true)}

		remaining := runRollout(1, 2, inPlace, newDPU("dpu-drift", true))
		Expect(remaining).To(ConsistOf(HaveField("Name", "dpu-drift")))
	})

	It("should not treat extra owned DPUs as free slots", func() {
		remaining := runRollout(1, 1,
			newDPU("dpu-1", true),
			newDPU("dpu-2", true),
		)
		Expect(remaining).To(HaveLen(1))
	})

	It("should not delete a Ready DPU when an extra owned DPU is already not ready", func() {
		remaining := runRollout(1, 1,
			newDPU("dpu-not-ready", false),
			newDPU("dpu-ready", true),
		)
		Expect(remaining).To(ConsistOf(HaveField("Name", "dpu-ready")))
	})

	It("should count missing and not-ready DPUs against maxUnavailableDPUNodes", func() {
		remaining := runRollout(2, 4,
			newDPU("dpu-not-ready", false),
			newDPU("dpu-ready-1", true),
			newDPU("dpu-ready-2", true),
		)
		Expect(remaining).To(HaveLen(2))
		Expect(remaining).To(ContainElement(HaveField("Name", "dpu-ready-1")))
		Expect(remaining).To(ContainElement(HaveField("Name", "dpu-ready-2")))
	})

	It("should ignore the deprecated rollingUpdate.maxUnavailable field", func() {
		dpuSet.Spec.Strategy.RollingUpdate = &provisioningv1.RollingUpdateDPU{
			//nolint:staticcheck // Verify that the deprecated field no longer controls rollout.
			MaxUnavailable: ptr.To(intstr.FromInt(2)),
		}

		remaining := runRollout(1, 2,
			newDPU("dpu-1", true),
			newDPU("dpu-2", true),
		)
		Expect(remaining).To(HaveLen(1))
	})

	It("should not let the deprecated field lower maxUnavailableDPUNodes", func() {
		dpuSet.Spec.Strategy.RollingUpdate = &provisioningv1.RollingUpdateDPU{
			//nolint:staticcheck // Verify that the deprecated field no longer controls rollout.
			MaxUnavailable: ptr.To(intstr.FromInt(1)),
		}

		remaining := runRollout(2, 2,
			newDPU("dpu-1", true),
			newDPU("dpu-2", true),
		)
		Expect(remaining).To(BeEmpty())
	})
})

var _ = Describe("DPUSetReconciler cluster selector drift", func() {
	var (
		scheme     *runtime.Scheme
		recorder   *record.FakeRecorder
		dpuSet     *provisioningv1.DPUSet
		dpu        provisioningv1.DPU
		dpuCluster provisioningv1.DPUCluster
	)

	BeforeEach(func() {
		scheme = runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
		recorder = record.NewFakeRecorder(10)

		// Only the assigned DPUCluster diverges: BFB and flavor match the template, so a spec
		// that passes here cannot be riding on another drift reason.
		dpuSet = &provisioningv1.DPUSet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-dpuset", Namespace: testNamespace},
			Spec: provisioningv1.DPUSetSpec{
				DPUTemplate: provisioningv1.DPUTemplate{
					Spec: provisioningv1.DPUTemplateSpec{
						BFB:       &provisioningv1.BFBReference{Name: "bfb-v1"},
						DPUFlavor: ptr.To("flavor"),
						Cluster: &provisioningv1.ClusterSpec{
							Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"pool": "a"}},
						},
					},
				},
			},
		}
		dpu = provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{Name: "dpu-1", Namespace: testNamespace},
			Spec: provisioningv1.DPUSpec{
				BFB:         ptr.To("bfb-v1"),
				DPUFlavor:   "flavor",
				DPUNodeName: "node-1",
			},
			Status: provisioningv1.DPUStatus{Conditions: []metav1.Condition{{
				Type:   provisioningv1.DPUCondReady.String(),
				Status: metav1.ConditionTrue,
				Reason: "Ready",
			}}},
		}
		dpu.Spec.Cluster.Name, dpu.Spec.Cluster.Namespace = "cluster-b", testNamespace
		dpuCluster = provisioningv1.DPUCluster{ObjectMeta: metav1.ObjectMeta{
			Name:      "cluster-b",
			Namespace: testNamespace,
			Labels:    map[string]string{"pool": "b"},
		}}
	})

	newReconciler := func(dpus ...provisioningv1.DPU) (*DPUSetReconciler, client.Client, map[string]provisioningv1.DPU) {
		objects := make([]client.Object, 0, len(dpus))
		dpuMap := make(map[string]provisioningv1.DPU, len(dpus))
		for i := range dpus {
			objects = append(objects, dpus[i].DeepCopy())
			dpuMap[dpus[i].Name] = dpus[i]
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
		return &DPUSetReconciler{Client: fakeClient, Recorder: recorder}, fakeClient, dpuMap
	}

	It("reports the drifted DPUs in one capped event under OnDelete and deletes none", func() {
		clusterC := *dpuCluster.DeepCopy()
		clusterC.Name, clusterC.Labels = "cluster-c", map[string]string{"pool": "c"}
		// Same name as the assigned DPUCluster, matching labels, different namespace.
		decoy := *dpuCluster.DeepCopy()
		decoy.Namespace, decoy.Labels = "other-namespace", map[string]string{"pool": "a"}

		dpus := append(make([]provisioningv1.DPU, 0, 4), dpu)
		for _, name := range []string{"dpu-2", "dpu-3", "dpu-4"} {
			extra := *dpu.DeepCopy()
			extra.Name, extra.Spec.Cluster.Name = name, "cluster-c"
			dpus = append(dpus, extra)
		}

		r, fakeClient, dpuMap := newReconciler(dpus...)
		r.onDelete(context.Background(), dpuSet, dpuMap, []provisioningv1.DPUCluster{dpuCluster, clusterC, decoy})

		var reported string
		Expect(recorder.Events).To(Receive(&reported))
		Expect(recorder.Events).NotTo(Receive(), "one event per reconcile, not one per DPU")
		Expect(reported).To(SatisfyAll(
			ContainSubstring("Warning "+events.EventClusterSelectorChangePendingReason),
			ContainSubstring("4 DPU(s)"),
			ContainSubstring("dpu-1 (DPUCluster "+testNamespace+"/cluster-b)"),
			ContainSubstring("dpu-3 (DPUCluster "+testNamespace+"/cluster-c)"),
			ContainSubstring("and 1 more"),
			Not(ContainSubstring("dpu-4")),
			ContainSubstring("delete them"),
		))

		r.onDelete(context.Background(), dpuSet, dpuMap, []provisioningv1.DPUCluster{dpuCluster, clusterC, decoy})
		Expect(recorder.Events).To(Receive(Equal(reported)), "the text must be stable across reconciles, so the recorder dedups it")
		for i := range dpus {
			key := client.ObjectKeyFromObject(&dpus[i])
			Expect(fakeClient.Get(context.Background(), key, &provisioningv1.DPU{})).To(Succeed())
		}
	})

	DescribeTable("stays silent under OnDelete", func(mutate func()) {
		mutate()
		r, fakeClient, dpuMap := newReconciler(dpu)

		r.onDelete(context.Background(), dpuSet, dpuMap, []provisioningv1.DPUCluster{dpuCluster})

		Expect(recorder.Events).NotTo(Receive())
		Expect(fakeClient.Get(context.Background(), client.ObjectKeyFromObject(&dpu), &provisioningv1.DPU{})).To(Succeed())
	},
		Entry("when the assigned DPUCluster still matches the selector", func() {
			dpuCluster.Labels = map[string]string{"pool": "a"}
		}),
		Entry("when the template pins no DPUCluster", func() {
			dpuSet.Spec.DPUTemplate.Spec.Cluster = nil
		}),
		Entry("when the user is already deleting the DPU", func() {
			dpu.Finalizers = []string{provisioningv1.DPUFinalizer}
			dpu.DeletionTimestamp = ptr.To(metav1.Now())
		}),
	)

	It("still deletes the DPU under RollingUpdate", func() {
		r, fakeClient, dpuMap := newReconciler(dpu)
		Expect(r.computeDPUDrift(*dpuSet, dpu, []provisioningv1.DPUCluster{dpuCluster}, templateEval{}).Reasons).
			To(Equal([]dpuDriftReason{driftReasonClusterSelector}), "the fixture must drift only on the cluster selector")

		Expect(r.rolloutRolling(context.Background(), dpuSet, dpuMap,
			1, []provisioningv1.DPUCluster{dpuCluster}, nil)).To(Succeed())

		err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(&dpu), &provisioningv1.DPU{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected the drifted DPU to be deleted, got %v", err)
	})
})

var _ = Describe("provisionableDPUCount", func() {
	device := func(dpuType provisioningv1.DPUType) provisioningv1.DPUDevice {
		return provisioningv1.DPUDevice{
			Spec:   provisioningv1.DPUDeviceSpec{SerialNumber: "MT0001"},
			Status: provisioningv1.DPUDeviceStatus{DPUType: dpuType},
		}
	}

	It("excludes a device whose serial number is not known yet", func() {
		devices := map[string]provisioningv1.DPUDevice{
			"known":   device(provisioningv1.DPUTypeBlueField3),
			"unknown": {Status: provisioningv1.DPUDeviceStatus{DPUType: provisioningv1.DPUTypeBlueField3}},
		}

		Expect(provisionableDPUCount(&provisioningv1.DPUSet{}, devices, 0)).To(Equal(1))
	})

	It("keeps every selected device when none are excluded", func() {
		dpuSet := &provisioningv1.DPUSet{}
		devices := map[string]provisioningv1.DPUDevice{
			"bf3": device(provisioningv1.DPUTypeBlueField3),
			"bf4": device(provisioningv1.DPUTypeBlueField4),
		}

		Expect(provisionableDPUCount(dpuSet, devices, 0)).To(Equal(2))
	})

	It("excludes an Astra-incompatible device and a device owned by another DPUSet", func() {
		dpuSet := &provisioningv1.DPUSet{
			Spec: provisioningv1.DPUSetSpec{
				DPUTemplate: provisioningv1.DPUTemplate{
					Spec: provisioningv1.DPUTemplateSpec{AstraEnabled: ptr.To(true)},
				},
			},
		}
		devices := map[string]provisioningv1.DPUDevice{
			"bf3":       device(provisioningv1.DPUTypeBlueField3),
			"bf4":       device(provisioningv1.DPUTypeBlueField4),
			"bf4-other": device(provisioningv1.DPUTypeBlueField4),
		}

		Expect(provisionableDPUCount(dpuSet, devices, 1)).To(Equal(1))
	})

	It("does not go below zero", func() {
		dpuSet := &provisioningv1.DPUSet{}
		Expect(provisionableDPUCount(dpuSet, map[string]provisioningv1.DPUDevice{}, 1)).To(Equal(0))
	})
})

var _ = Describe("DPUSetReconciler DPUDevice without a serial number", func() {
	// The DPU carries the serial number, so it is created only once the device has one.
	It("creates no DPU and is not ready until the serial number is recorded", func() {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
		reconciler := &DPUSetReconciler{
			Client:   fake.NewClientBuilder().WithScheme(scheme).Build(),
			Scheme:   scheme,
			Recorder: record.NewFakeRecorder(1),
		}
		dpuSet := &provisioningv1.DPUSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "set",
				Namespace: testNamespace,
				UID:       "set-uid",
			},
		}
		device := provisioningv1.DPUDevice{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "device",
				Namespace: testNamespace,
				Labels:    map[string]string{provisioningv1.DPUNodeNameLabel: "node"},
			},
		}
		devices := map[string]provisioningv1.DPUDevice{
			device.Name: device,
		}

		created, _, err := reconciler.createMissingDPUs(ctx, dpuSet, devices, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(created).To(BeFalse())
		Expect(reconciler.UpdateDPUSetStatus(ctx, dpuSet, created, len(devices), 0, devicesWithoutSerialNumber(dpuSet, devices))).To(Succeed())
		condition := meta.FindStatusCondition(dpuSet.Status.Conditions, string(provisioningv1.ConditionDPUsReady))
		Expect(condition).NotTo(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		Expect(condition.Message).To(ContainSubstring("1/1 DPUDevice(s) have no serial number yet"))

		By("recording the serial number")
		device.Status.SerialNumber = ptr.To("MT0001")
		devices[device.Name] = device
		created, _, err = reconciler.createMissingDPUs(ctx, dpuSet, devices, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(created).To(BeTrue())
		dpu := &provisioningv1.DPU{}
		Expect(reconciler.Get(ctx, client.ObjectKey{
			Namespace: testNamespace,
			Name:      cutil.GenerateDPUName("node", device.Name),
		}, dpu)).To(Succeed())
		Expect(dpu.Spec.SerialNumber).To(Equal("MT0001"))
	})

	It("reports a DPU owned by another DPUSet before a device without a serial number", func() {
		scheme := runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
		reconciler := &DPUSetReconciler{
			Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
			Scheme: scheme,
		}
		dpuSet := &provisioningv1.DPUSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "set",
				Namespace: testNamespace,
				UID:       "set-uid",
			},
		}

		Expect(reconciler.UpdateDPUSetStatus(context.Background(), dpuSet, false, 3, 1, 1)).To(Succeed())
		condition := meta.FindStatusCondition(dpuSet.Status.Conditions, string(provisioningv1.ConditionDPUsReady))
		Expect(condition).NotTo(BeNil())
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		Expect(condition.Message).To(ContainSubstring("owned by another DPUSet"))
	})

	// A device that will never get a DPU from this set must not keep the set waiting.
	It("does not wait for a device already discovered as Astra-incompatible", func() {
		dpuSet := &provisioningv1.DPUSet{
			Spec: provisioningv1.DPUSetSpec{
				DPUTemplate: provisioningv1.DPUTemplate{
					Spec: provisioningv1.DPUTemplateSpec{
						AstraEnabled: ptr.To(true),
					},
				},
			},
		}
		devices := map[string]provisioningv1.DPUDevice{
			"bluefield3": {
				Status: provisioningv1.DPUDeviceStatus{
					DPUType: provisioningv1.DPUTypeBlueField3,
				},
			},
			"not-discovered-yet": {},
			"type-unknown": {
				Status: provisioningv1.DPUDeviceStatus{
					DPUType: provisioningv1.DPUTypeUnknown,
				},
			},
		}

		Expect(devicesWithoutSerialNumber(dpuSet, devices)).To(Equal(2))
	})
})

var _ = Describe("DPUSetReconciler collision labels", func() {
	var (
		ctx        context.Context
		reconciler *DPUSetReconciler
		scheme     *runtime.Scheme
	)

	BeforeEach(func() {
		ctx = context.Background()
		scheme = runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
	})

	Context("DPU owned by another DPUSet", func() {
		const collisionDPUSetName = "colliding-dpuset"

		Context("cleanupCollisionLabels", func() {
			It("should remove the collision label from every DPU that has it", func() {
				collisionKey := cutil.GenerateDPUSetCollisionLabelKey(collisionDPUSetName)

				dpuWithCollision1 := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dpu-with-collision-1",
						Namespace: testNamespace,
						Labels: map[string]string{
							cutil.DPUSetNameLabel: "owner-dpuset",
							collisionKey:          "true",
						},
					},
					Spec: provisioningv1.DPUSpec{
						DPUDeviceName: "device-1",
					},
				}

				dpuWithCollision2 := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dpu-with-collision-2",
						Namespace: testNamespace,
						Labels: map[string]string{
							cutil.DPUSetNameLabel: "owner-dpuset",
							collisionKey:          "true",
						},
					},
					Spec: provisioningv1.DPUSpec{
						DPUDeviceName: "device-2",
					},
				}

				dpuWithoutCollision := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dpu-without-collision",
						Namespace: testNamespace,
						Labels: map[string]string{
							cutil.DPUSetNameLabel: "owner-dpuset",
						},
					},
					Spec: provisioningv1.DPUSpec{
						DPUDeviceName: "device-3",
					},
				}

				dpuSet := &provisioningv1.DPUSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      collisionDPUSetName,
						Namespace: testNamespace,
					},
				}

				fakeClient := fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(dpuWithCollision1, dpuWithCollision2, dpuWithoutCollision).
					Build()

				reconciler = &DPUSetReconciler{
					Client: fakeClient,
					Scheme: scheme,
				}

				Expect(reconciler.cleanupCollisionLabels(ctx, dpuSet)).To(Succeed())

				dpu := &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpuWithCollision1), dpu)).To(Succeed())
				Expect(dpu.Labels).NotTo(HaveKey(collisionKey))

				dpu = &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpuWithCollision2), dpu)).To(Succeed())
				Expect(dpu.Labels).NotTo(HaveKey(collisionKey))

				dpu = &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpuWithoutCollision), dpu)).To(Succeed())
				Expect(dpu.Labels).NotTo(HaveKey(collisionKey))
				Expect(dpu.Labels).To(HaveKeyWithValue(cutil.DPUSetNameLabel, "owner-dpuset"))
			})

			It("should succeed without modifying DPUs when none have the collision label", func() {
				dpuNoLabel := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dpu-no-collision",
						Namespace: testNamespace,
						Labels: map[string]string{
							cutil.DPUSetNameLabel: "owner-dpuset",
						},
					},
					Spec: provisioningv1.DPUSpec{
						DPUDeviceName: "device-1",
					},
				}

				dpuSet := &provisioningv1.DPUSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      collisionDPUSetName,
						Namespace: testNamespace,
					},
				}

				fakeClient := fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(dpuNoLabel).
					Build()

				reconciler = &DPUSetReconciler{
					Client: fakeClient,
					Scheme: scheme,
				}

				Expect(reconciler.cleanupCollisionLabels(ctx, dpuSet)).To(Succeed())

				dpu := &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpuNoLabel), dpu)).To(Succeed())
				Expect(dpu.Labels).To(HaveKeyWithValue(cutil.DPUSetNameLabel, "owner-dpuset"))
			})

			It("should only remove collision labels in the DPUSet's namespace", func() {
				collisionKey := cutil.GenerateDPUSetCollisionLabelKey(collisionDPUSetName)

				dpuSameNamespace := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dpu-same-ns",
						Namespace: testNamespace,
						Labels: map[string]string{
							collisionKey: "true",
						},
					},
					Spec: provisioningv1.DPUSpec{
						DPUDeviceName: "device-1",
					},
				}

				dpuOtherNamespace := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dpu-other-ns",
						Namespace: "other-namespace",
						Labels: map[string]string{
							collisionKey: "true",
						},
					},
					Spec: provisioningv1.DPUSpec{
						DPUDeviceName: "device-2",
					},
				}

				dpuSet := &provisioningv1.DPUSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      collisionDPUSetName,
						Namespace: testNamespace,
					},
				}

				fakeClient := fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(dpuSameNamespace, dpuOtherNamespace).
					Build()

				reconciler = &DPUSetReconciler{
					Client: fakeClient,
					Scheme: scheme,
				}

				Expect(reconciler.cleanupCollisionLabels(ctx, dpuSet)).To(Succeed())

				dpu := &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpuSameNamespace), dpu)).To(Succeed())
				Expect(dpu.Labels).NotTo(HaveKey(collisionKey))

				dpu = &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpuOtherNamespace), dpu)).To(Succeed())
				Expect(dpu.Labels).To(HaveKeyWithValue(collisionKey, "true"))
			})
		})

		Context("removeStaleCollisionLabels", func() {
			It("should remove collision label from DPUs whose device is no longer targeted", func() {
				collisionKey := cutil.GenerateDPUSetCollisionLabelKey(collisionDPUSetName)

				dpuStale := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dpu-stale",
						Namespace: testNamespace,
						Labels: map[string]string{
							cutil.DPUSetNameLabel: "owner-dpuset",
							collisionKey:          "true",
						},
					},
					Spec: provisioningv1.DPUSpec{
						DPUDeviceName: "device-no-longer-targeted",
					},
				}

				dpuStillTargeted := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dpu-still-targeted",
						Namespace: testNamespace,
						Labels: map[string]string{
							cutil.DPUSetNameLabel: "owner-dpuset",
							collisionKey:          "true",
						},
					},
					Spec: provisioningv1.DPUSpec{
						DPUDeviceName: "device-still-targeted",
					},
				}

				dpuSet := &provisioningv1.DPUSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      collisionDPUSetName,
						Namespace: testNamespace,
					},
				}

				dpuDeviceMap := map[string]provisioningv1.DPUDevice{
					"device-still-targeted": {
						ObjectMeta: metav1.ObjectMeta{
							Name:      "device-still-targeted",
							Namespace: testNamespace,
						},
					},
				}

				fakeClient := fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(dpuStale, dpuStillTargeted).
					Build()

				reconciler = &DPUSetReconciler{
					Client: fakeClient,
					Scheme: scheme,
				}

				Expect(reconciler.removeStaleCollisionLabels(ctx, dpuSet, dpuDeviceMap)).To(Succeed())

				dpu := &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpuStale), dpu)).To(Succeed())
				Expect(dpu.Labels).NotTo(HaveKey(collisionKey))
				Expect(dpu.Labels).To(HaveKeyWithValue(cutil.DPUSetNameLabel, "owner-dpuset"))

				dpu = &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpuStillTargeted), dpu)).To(Succeed())
				Expect(dpu.Labels).To(HaveKeyWithValue(collisionKey, "true"))
			})

			It("should remove all collision labels when dpuDeviceMap is empty", func() {
				collisionKey := cutil.GenerateDPUSetCollisionLabelKey(collisionDPUSetName)

				dpu1 := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dpu-1",
						Namespace: testNamespace,
						Labels: map[string]string{
							collisionKey: "true",
						},
					},
					Spec: provisioningv1.DPUSpec{
						DPUDeviceName: "device-1",
					},
				}

				dpu2 := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dpu-2",
						Namespace: testNamespace,
						Labels: map[string]string{
							collisionKey: "true",
						},
					},
					Spec: provisioningv1.DPUSpec{
						DPUDeviceName: "device-2",
					},
				}

				dpuSet := &provisioningv1.DPUSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      collisionDPUSetName,
						Namespace: testNamespace,
					},
				}

				fakeClient := fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(dpu1, dpu2).
					Build()

				reconciler = &DPUSetReconciler{
					Client: fakeClient,
					Scheme: scheme,
				}

				Expect(reconciler.removeStaleCollisionLabels(ctx, dpuSet, map[string]provisioningv1.DPUDevice{})).To(Succeed())

				dpu := &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpu1), dpu)).To(Succeed())
				Expect(dpu.Labels).NotTo(HaveKey(collisionKey))

				dpu = &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpu2), dpu)).To(Succeed())
				Expect(dpu.Labels).NotTo(HaveKey(collisionKey))
			})

			It("should succeed without modifying DPUs when none have the collision label", func() {
				dpuNoLabel := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dpu-no-collision",
						Namespace: testNamespace,
						Labels: map[string]string{
							cutil.DPUSetNameLabel: "owner-dpuset",
						},
					},
					Spec: provisioningv1.DPUSpec{
						DPUDeviceName: "device-1",
					},
				}

				dpuSet := &provisioningv1.DPUSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      collisionDPUSetName,
						Namespace: testNamespace,
					},
				}

				dpuDeviceMap := map[string]provisioningv1.DPUDevice{
					"device-1": {},
				}

				fakeClient := fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(dpuNoLabel).
					Build()

				reconciler = &DPUSetReconciler{
					Client: fakeClient,
					Scheme: scheme,
				}

				Expect(reconciler.removeStaleCollisionLabels(ctx, dpuSet, dpuDeviceMap)).To(Succeed())

				dpu := &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpuNoLabel), dpu)).To(Succeed())
				Expect(dpu.Labels).To(HaveKeyWithValue(cutil.DPUSetNameLabel, "owner-dpuset"))
			})

			It("should keep collision labels when all labeled DPUs are still targeted", func() {
				collisionKey := cutil.GenerateDPUSetCollisionLabelKey(collisionDPUSetName)

				dpu1 := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dpu-1",
						Namespace: testNamespace,
						Labels: map[string]string{
							collisionKey: "true",
						},
					},
					Spec: provisioningv1.DPUSpec{
						DPUDeviceName: "device-1",
					},
				}

				dpu2 := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dpu-2",
						Namespace: testNamespace,
						Labels: map[string]string{
							collisionKey: "true",
						},
					},
					Spec: provisioningv1.DPUSpec{
						DPUDeviceName: "device-2",
					},
				}

				dpuSet := &provisioningv1.DPUSet{
					ObjectMeta: metav1.ObjectMeta{
						Name:      collisionDPUSetName,
						Namespace: testNamespace,
					},
				}

				dpuDeviceMap := map[string]provisioningv1.DPUDevice{
					"device-1": {},
					"device-2": {},
				}

				fakeClient := fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(dpu1, dpu2).
					Build()

				reconciler = &DPUSetReconciler{
					Client: fakeClient,
					Scheme: scheme,
				}

				Expect(reconciler.removeStaleCollisionLabels(ctx, dpuSet, dpuDeviceMap)).To(Succeed())

				dpu := &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpu1), dpu)).To(Succeed())
				Expect(dpu.Labels).To(HaveKeyWithValue(collisionKey, "true"))

				dpu = &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpu2), dpu)).To(Succeed())
				Expect(dpu.Labels).To(HaveKeyWithValue(collisionKey, "true"))
			})
		})
	})
})

var _ = Describe("DPUSetReconciler validateDPUSet", func() {
	newDPUSet := func(action provisioningv1.Action) *provisioningv1.DPUSet {
		dpuSet := &provisioningv1.DPUSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-dpuset",
				Namespace: testNamespace,
			},
			Spec: provisioningv1.DPUSetSpec{
				Strategy: provisioningv1.DPUSetStrategy{
					Type: provisioningv1.OnDeleteStrategyType,
				},
				DPUTemplate: provisioningv1.DPUTemplate{
					Spec: provisioningv1.DPUTemplateSpec{
						NodeEffect: provisioningv1.NodeEffect{Action: action},
					},
				},
			},
		}
		conditions.EnsureConditions(dpuSet, provisioningv1.DPUSetConditions)
		return dpuSet
	}

	prereqsCondition := func(dpuSet *provisioningv1.DPUSet) *metav1.Condition {
		return meta.FindStatusCondition(dpuSet.Status.Conditions, string(provisioningv1.ConditionDPUSetReconciled))
	}

	// malformedSelector fails metav1.LabelSelectorAsSelector on its operator.
	malformedSelector := &metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key:      "role",
			Operator: "Bogus",
		}},
	}

	It("should leave DPUSetPrereqsReconciled to the reconcile when the pre-checks pass", func() {
		dpuSet := newDPUSet(provisioningv1.Action{NoEffect: ptr.To(true)})
		dpuSet.Spec.DPUNodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"role": "worker"}}
		Expect(prereqsCondition(dpuSet).Status).To(Equal(metav1.ConditionUnknown))

		reconciler := &DPUSetReconciler{}

		selectors, err := reconciler.validateDPUSet(dpuSet)
		Expect(err).NotTo(HaveOccurred())
		Expect(prereqsCondition(dpuSet).Status).To(Equal(metav1.ConditionUnknown))

		By("Returning the parsed selectors so the reconcile does not parse them again")
		Expect(selectors.node.String()).To(Equal("role=worker"))
		Expect(selectors.device.String()).To(BeEmpty())
	})

	It("should report False when NodeEffect is rejected by RedFish", func() {
		dpuSet := newDPUSet(provisioningv1.Action{Drain: ptr.To(true)})

		reconciler := &DPUSetReconciler{
			Options: DPUSetOptions{DPUInstallInterface: string(provisioningv1.InstallViaRedFish)},
		}

		_, err := reconciler.validateDPUSet(dpuSet)
		Expect(err).To(MatchError(ContainSubstring("invalid NodeEffect")))
		condition := prereqsCondition(dpuSet)
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		Expect(condition.Reason).To(Equal(string(conditions.ReasonError)))
	})

	It("should pass after the NodeEffect is corrected", func() {
		dpuSet := newDPUSet(provisioningv1.Action{Drain: ptr.To(true)})
		reconciler := &DPUSetReconciler{
			Options: DPUSetOptions{DPUInstallInterface: string(provisioningv1.InstallViaRedFish)},
		}
		_, err := reconciler.validateDPUSet(dpuSet)
		Expect(err).To(HaveOccurred())
		Expect(prereqsCondition(dpuSet).Status).To(Equal(metav1.ConditionFalse))

		dpuSet.Spec.DPUTemplate.Spec.NodeEffect.Action = provisioningv1.Action{NoEffect: ptr.To(true)}

		_, err = reconciler.validateDPUSet(dpuSet)
		Expect(err).NotTo(HaveOccurred())
	})

	It("should report False when dpuNodeSelector is malformed", func() {
		dpuSet := newDPUSet(provisioningv1.Action{NoEffect: ptr.To(true)})
		dpuSet.Spec.DPUNodeSelector = malformedSelector

		reconciler := &DPUSetReconciler{}

		_, err := reconciler.validateDPUSet(dpuSet)
		Expect(err).To(MatchError(ContainSubstring("invalid dpuNodeSelector")))
		condition := prereqsCondition(dpuSet)
		Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		Expect(condition.Reason).To(Equal(string(conditions.ReasonError)))
		Expect(condition.Message).To(ContainSubstring("invalid dpuNodeSelector"))
	})

	It("should report False when dpuDeviceSelector is malformed", func() {
		dpuSet := newDPUSet(provisioningv1.Action{NoEffect: ptr.To(true)})
		dpuSet.Spec.DPUDeviceSelector = malformedSelector

		reconciler := &DPUSetReconciler{}

		_, err := reconciler.validateDPUSet(dpuSet)
		Expect(err).To(MatchError(ContainSubstring("invalid dpuDeviceSelector")))
		Expect(prereqsCondition(dpuSet).Message).To(ContainSubstring("invalid dpuDeviceSelector"))
	})

	It("should pass after a malformed selector is corrected", func() {
		dpuSet := newDPUSet(provisioningv1.Action{NoEffect: ptr.To(true)})
		dpuSet.Spec.DPUNodeSelector = malformedSelector

		reconciler := &DPUSetReconciler{}
		_, err := reconciler.validateDPUSet(dpuSet)
		Expect(err).To(HaveOccurred())
		Expect(prereqsCondition(dpuSet).Status).To(Equal(metav1.ConditionFalse))

		dpuSet.Spec.DPUNodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"role": "worker"}}

		_, err = reconciler.validateDPUSet(dpuSet)
		Expect(err).NotTo(HaveOccurred())
	})
})

var _ = Describe("DPUSetReconciler disruptive node labels and annotations", func() {
	var (
		ctx    context.Context
		scheme *runtime.Scheme
	)

	BeforeEach(func() {
		ctx = context.Background()
		scheme = runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
	})

	newDPUSet := func(cluster *provisioningv1.ClusterSpec, nodeEffect provisioningv1.NodeEffect) *provisioningv1.DPUSet {
		return &provisioningv1.DPUSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "set",
				Namespace: testNamespace,
				UID:       "set-uid",
				Labels:    map[string]string{cutil.DPUSetDPUTemplateSpecHashLabelKey: "current"},
			},
			Spec: provisioningv1.DPUSetSpec{DPUTemplate: provisioningv1.DPUTemplate{
				Spec: provisioningv1.DPUTemplateSpec{DPUFlavor: ptr.To("flavor"), Cluster: cluster, NodeEffect: nodeEffect},
			}},
		}
	}

	disruptive := func(labels, annotations map[string]string) provisioningv1.NodeEffect {
		return provisioningv1.NodeEffect{UpgradePolicy: provisioningv1.UpgradePolicy{
			NodeLabels:      labels,
			NodeAnnotations: annotations,
		}}
	}

	newDPUDevice := func(cluster *provisioningv1.DPUDeviceClusterSpec) provisioningv1.DPUDevice {
		return provisioningv1.DPUDevice{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "device",
				Namespace: testNamespace,
				Labels:    map[string]string{provisioningv1.DPUNodeNameLabel: "node"},
			},
			Spec: provisioningv1.DPUDeviceSpec{Cluster: cluster},
		}
	}

	Describe("applyOnLabelChange sync from the DPUSet template", func() {
		// syncApplyOnLabelChange runs UpdateDPUs for one existing DPU whose deprecated flag is dpuFlag, against a
		// DPUSet template whose flag is templateFlag, and returns the DPU afterwards with its resource version.
		syncApplyOnLabelChange := func(dpuFlag, templateFlag *bool) (*provisioningv1.DPU, string) {
			nodeEffect := provisioningv1.NodeEffect{UpgradePolicy: provisioningv1.UpgradePolicy{ApplyOnLabelChange: templateFlag}} //nolint:staticcheck
			dpuSet := newDPUSet(&provisioningv1.ClusterSpec{}, nodeEffect)
			device := newDPUDevice(nil)
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu",
					Namespace: testNamespace,
				},
				Spec: provisioningv1.DPUSpec{DPUDeviceName: "device"},
			}
			dpu.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange = dpuFlag //nolint:staticcheck
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu).Build()
			before := &provisioningv1.DPU{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpu), before)).To(Succeed())
			reconciler := &DPUSetReconciler{Client: fakeClient, Scheme: scheme}

			_, err := reconciler.UpdateDPUs(ctx, dpuSet,
				map[string]provisioningv1.DPU{"device": *dpu}, map[string]provisioningv1.DPUDevice{"device": device})
			Expect(err).NotTo(HaveOccurred())

			got := &provisioningv1.DPU{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpu), got)).To(Succeed())
			return got, before.ResourceVersion
		}

		It("copies a true template value to an existing DPU that has none", func() {
			got, _ := syncApplyOnLabelChange(nil, ptr.To(true))
			Expect(got.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange).To(Equal(ptr.To(true))) //nolint:staticcheck
		})

		It("clears a DPU flag that the template no longer sets", func() {
			got, _ := syncApplyOnLabelChange(ptr.To(true), nil)
			Expect(got.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange).To(BeNil()) //nolint:staticcheck
		})

		It("does not patch a DPU whose effective value is unchanged, even when nil and false differ", func() {
			got, before := syncApplyOnLabelChange(ptr.To(false), nil)
			Expect(got.ResourceVersion).To(Equal(before), "the DPU must not be patched")
		})
	})

	Context("UpdateDPUs", func() {
		type testCase struct {
			// What the DPU has before the update.
			phase                                provisioningv1.DPUPhase
			dpuLabels, dpuAnnotations            map[string]string
			dpuDisruptiveLabels, dpuDisruptiveAn map[string]string
			lastLabels, lastAnnotations          string
			// What the DPUSet template and DPUDevice want.
			template   *provisioningv1.ClusterSpec
			nodeEffect provisioningv1.NodeEffect
			device     *provisioningv1.DPUDeviceClusterSpec
			// What the DPU should look like afterwards. With unchanged set, the DPU must not be patched at all.
			unchanged                           bool
			wantLabels, wantAnnotations         map[string]string
			wantDisruptiveLabels, wantDisruptAn map[string]string
		}

		DescribeTable("should propagate the template's disruptive maps to an existing DPU",
			func(tc testCase) {
				dpuSet := newDPUSet(tc.template, tc.nodeEffect)
				device := newDPUDevice(tc.device)
				dpu := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "dpu",
						Namespace:   testNamespace,
						Labels:      map[string]string{cutil.DPUSetDPUTemplateSpecHashLabelKey: "current"},
						Annotations: map[string]string{},
					},
					Spec:   provisioningv1.DPUSpec{DPUDeviceName: "device"},
					Status: provisioningv1.DPUStatus{Phase: tc.phase},
				}
				dpu.Spec.Cluster.NodeLabels = tc.dpuLabels
				dpu.Spec.Cluster.NodeAnnotations = tc.dpuAnnotations
				dpu.Spec.NodeEffect.UpgradePolicy.NodeLabels = tc.dpuDisruptiveLabels
				dpu.Spec.NodeEffect.UpgradePolicy.NodeAnnotations = tc.dpuDisruptiveAn
				if tc.lastLabels != "" {
					dpu.Annotations[cutil.LastAppliedLabelsOnDPUKey] = tc.lastLabels
				}
				if tc.lastAnnotations != "" {
					dpu.Annotations[cutil.LastAppliedAnnotationsOnDPUKey] = tc.lastAnnotations
				}
				fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu).Build()
				before := &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpu), before)).To(Succeed())
				reconciler := &DPUSetReconciler{Client: fakeClient, Scheme: scheme}

				_, err := reconciler.UpdateDPUs(ctx, dpuSet,
					map[string]provisioningv1.DPU{"device": *dpu}, map[string]provisioningv1.DPUDevice{"device": device})
				Expect(err).NotTo(HaveOccurred())

				got := &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpu), got)).To(Succeed())
				if tc.unchanged {
					Expect(got.ResourceVersion).To(Equal(before.ResourceVersion), "the DPU must not be patched")
					return
				}
				Expect(got.Spec.Cluster.NodeLabels).To(Equal(tc.wantLabels))
				Expect(got.Spec.Cluster.NodeAnnotations).To(Equal(tc.wantAnnotations))
				Expect(got.Spec.NodeEffect.UpgradePolicy.NodeLabels).To(Equal(tc.wantDisruptiveLabels))
				Expect(got.Spec.NodeEffect.UpgradePolicy.NodeAnnotations).To(Equal(tc.wantDisruptAn))
				for k := range got.Spec.NodeEffect.UpgradePolicy.NodeLabels {
					Expect(got.Spec.Cluster.NodeLabels).NotTo(HaveKey(k), "a key must never be in both nodeLabels and nodeEffect.nodeLabels")
				}
				for k := range got.Spec.NodeEffect.UpgradePolicy.NodeAnnotations {
					Expect(got.Spec.Cluster.NodeAnnotations).NotTo(HaveKey(k), "a key must never be in both nodeAnnotations and nodeEffect.nodeAnnotations")
				}
			},
			Entry("adds disruptive labels and annotations to a Ready DPU and leaves the immediate maps alone", testCase{
				phase:      provisioningv1.DPUReady,
				dpuLabels:  map[string]string{"a": "1"},
				lastLabels: `{"a":"1"}`,
				template:   &provisioningv1.ClusterSpec{NodeLabels: map[string]string{"a": "1"}},
				nodeEffect: disruptive(map[string]string{"d": "1"}, map[string]string{"da": "2"}),

				wantLabels:           map[string]string{"a": "1"},
				wantDisruptiveLabels: map[string]string{"d": "1"},
				wantDisruptAn:        map[string]string{"da": "2"},
			}),
			Entry("adds disruptive labels to a DPU that is not Ready", testCase{
				phase:      provisioningv1.DPUNodeEffect,
				dpuLabels:  map[string]string{"a": "1"},
				lastLabels: `{"a":"1"}`,
				template:   &provisioningv1.ClusterSpec{NodeLabels: map[string]string{"a": "1"}},
				nodeEffect: disruptive(map[string]string{"d": "1"}, nil),

				wantLabels:           map[string]string{"a": "1"},
				wantDisruptiveLabels: map[string]string{"d": "1"},
			}),
			Entry("changes the value of a disruptive label", testCase{
				phase:               provisioningv1.DPUReady,
				dpuLabels:           map[string]string{"a": "1"},
				lastLabels:          `{"a":"1"}`,
				dpuDisruptiveLabels: map[string]string{"d": "old"},
				template:            &provisioningv1.ClusterSpec{NodeLabels: map[string]string{"a": "1"}},
				nodeEffect:          disruptive(map[string]string{"d": "new"}, nil),

				wantLabels:           map[string]string{"a": "1"},
				wantDisruptiveLabels: map[string]string{"d": "new"},
			}),
			Entry("removes disruptive labels and annotations that are no longer desired", testCase{
				phase:               provisioningv1.DPUReady,
				dpuLabels:           map[string]string{"a": "1"},
				lastLabels:          `{"a":"1"}`,
				dpuDisruptiveLabels: map[string]string{"gone": "x", "keep": "y"},
				dpuDisruptiveAn:     map[string]string{"gone": "x"},
				template:            &provisioningv1.ClusterSpec{NodeLabels: map[string]string{"a": "1"}},
				nodeEffect:          disruptive(map[string]string{"keep": "y"}, nil),

				wantLabels:           map[string]string{"a": "1"},
				wantDisruptiveLabels: map[string]string{"keep": "y"},
			}),
			Entry("removes all disruptive labels", testCase{
				phase:               provisioningv1.DPUReady,
				dpuLabels:           map[string]string{"a": "1"},
				lastLabels:          `{"a":"1"}`,
				dpuDisruptiveLabels: map[string]string{"gone": "x"},
				template:            &provisioningv1.ClusterSpec{NodeLabels: map[string]string{"a": "1"}},

				wantLabels: map[string]string{"a": "1"},
			}),
			Entry("moves a key from nodeLabels to nodeEffect.nodeLabels in one patch on a DPU that is not Ready", testCase{
				phase:      provisioningv1.DPUError,
				dpuLabels:  map[string]string{"a": "1", "m": "v"},
				lastLabels: `{"a":"1","m":"v"}`,
				template:   &provisioningv1.ClusterSpec{NodeLabels: map[string]string{"a": "1"}},
				nodeEffect: disruptive(map[string]string{"m": "v"}, nil),

				wantLabels:           map[string]string{"a": "1"},
				wantDisruptiveLabels: map[string]string{"m": "v"},
			}),
			Entry("moves a key from nodeEffect.nodeLabels to nodeLabels in one patch", testCase{
				phase:               provisioningv1.DPUReady,
				dpuLabels:           map[string]string{"a": "1"},
				lastLabels:          `{"a":"1"}`,
				dpuDisruptiveLabels: map[string]string{"m": "v"},
				template:            &provisioningv1.ClusterSpec{NodeLabels: map[string]string{"a": "1", "m": "v"}},

				wantLabels: map[string]string{"a": "1", "m": "v"},
			}),
			Entry("moves an annotation from nodeAnnotations to nodeEffect.nodeAnnotations in one patch", testCase{
				phase:           provisioningv1.DPUReady,
				dpuAnnotations:  map[string]string{"m": "v"},
				lastAnnotations: `{"m":"v"}`,
				template:        &provisioningv1.ClusterSpec{},
				nodeEffect:      disruptive(nil, map[string]string{"m": "v"}),

				wantDisruptAn: map[string]string{"m": "v"},
			}),
			Entry("does not take the disruptive maps from the DPUDevice", testCase{
				phase:      provisioningv1.DPUReady,
				dpuLabels:  map[string]string{"a": "1", "r": "12"},
				lastLabels: `{"a":"1","r":"12"}`,
				template:   &provisioningv1.ClusterSpec{NodeLabels: map[string]string{"a": "1"}},
				device:     &provisioningv1.DPUDeviceClusterSpec{NodeLabels: map[string]string{"r": "12"}},
				nodeEffect: disruptive(map[string]string{"d": "1"}, nil),

				wantLabels:           map[string]string{"a": "1", "r": "12"},
				wantDisruptiveLabels: map[string]string{"d": "1"},
			}),
			Entry("does nothing when the disruptive maps are unchanged", testCase{
				phase:               provisioningv1.DPUReady,
				dpuLabels:           map[string]string{"a": "1"},
				lastLabels:          `{"a":"1"}`,
				dpuDisruptiveLabels: map[string]string{"d": "1"},
				dpuDisruptiveAn:     map[string]string{"da": "2"},
				template:            &provisioningv1.ClusterSpec{NodeLabels: map[string]string{"a": "1"}},
				nodeEffect:          disruptive(map[string]string{"d": "1"}, map[string]string{"da": "2"}),
				unchanged:           true,
			}),
			Entry("does nothing when there are no disruptive maps", testCase{
				phase:      provisioningv1.DPUReady,
				dpuLabels:  map[string]string{"a": "1"},
				lastLabels: `{"a":"1"}`,
				template:   &provisioningv1.ClusterSpec{NodeLabels: map[string]string{"a": "1"}},
				unchanged:  true,
			}),
		)

		DescribeTable("should reject a key set in both an immediate and a disruptive map",
			func(template *provisioningv1.ClusterSpec, nodeEffect provisioningv1.NodeEffect, deviceCluster *provisioningv1.DPUDeviceClusterSpec, wantErr string) {
				// The CRD validation only sees one object at a time, so the merged result has to be checked too.
				dpuSet := newDPUSet(template, nodeEffect)
				device := newDPUDevice(deviceCluster)
				dpu := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "dpu",
						Namespace: testNamespace,
						Labels:    map[string]string{cutil.DPUSetDPUTemplateSpecHashLabelKey: "current"},
					},
					Spec: provisioningv1.DPUSpec{DPUDeviceName: "device"},
				}
				fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu).Build()
				reconciler := &DPUSetReconciler{Client: fakeClient, Scheme: scheme}

				_, err := reconciler.UpdateDPUs(ctx, dpuSet,
					map[string]provisioningv1.DPU{"device": *dpu}, map[string]provisioningv1.DPUDevice{"device": device})
				Expect(err).To(MatchError(ContainSubstring(wantErr)))

				Expect(reconciler.validateDPUClusterMetadata(dpuSet, map[string]provisioningv1.DPUDevice{"device": device})).
					To(MatchError(ContainSubstring(wantErr)))
			},
			Entry("label set on the DPUDevice and in the template's disruptive labels",
				&provisioningv1.ClusterSpec{},
				disruptive(map[string]string{"k": "v"}, nil),
				&provisioningv1.DPUDeviceClusterSpec{NodeLabels: map[string]string{"k": "v"}},
				"must not be set in both nodeLabels and nodeEffect.nodeLabels",
			),
			Entry("label set in the template's nodeLabels and disruptive labels",
				&provisioningv1.ClusterSpec{NodeLabels: map[string]string{"k": "v"}},
				disruptive(map[string]string{"k": "v"}, nil),
				nil,
				"must not be set in both nodeLabels and nodeEffect.nodeLabels",
			),
			Entry("annotation set on the DPUDevice and in the template's disruptive annotations",
				&provisioningv1.ClusterSpec{},
				disruptive(nil, map[string]string{"k": "v"}),
				&provisioningv1.DPUDeviceClusterSpec{NodeAnnotations: map[string]string{"k": "v"}},
				"must not be set in both nodeAnnotations and nodeEffect.nodeAnnotations",
			),
		)
	})

	Context("createDPU", func() {
		DescribeTable("should give a new DPU the template's disruptive maps and start it in sync",
			func(template *provisioningv1.ClusterSpec, nodeEffect provisioningv1.NodeEffect, deviceCluster *provisioningv1.DPUDeviceClusterSpec, wantDisruptiveLabels, wantDisruptiveAnnotations map[string]string) {
				dpuSet := newDPUSet(template, nodeEffect)
				device := newDPUDevice(deviceCluster)
				fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
				reconciler := &DPUSetReconciler{Client: fakeClient, Scheme: scheme, Recorder: record.NewFakeRecorder(1)}

				Expect(reconciler.createDPU(ctx, dpuSet, &device)).To(Succeed())

				dpuList := &provisioningv1.DPUList{}
				Expect(fakeClient.List(ctx, dpuList, client.InNamespace(testNamespace))).To(Succeed())
				Expect(dpuList.Items).To(HaveLen(1))
				created := dpuList.Items[0]
				Expect(created.Spec.NodeEffect.UpgradePolicy.NodeLabels).To(Equal(wantDisruptiveLabels))
				Expect(created.Spec.NodeEffect.UpgradePolicy.NodeAnnotations).To(Equal(wantDisruptiveAnnotations))
				Expect(created.Spec.Cluster.NodeLabels).To(HaveKeyWithValue("a", "1"))
				for k := range wantDisruptiveLabels {
					Expect(created.Spec.Cluster.NodeLabels).NotTo(HaveKey(k))
				}

				By("running an update, which must not patch the DPU again")
				_, err := reconciler.UpdateDPUs(ctx, dpuSet,
					map[string]provisioningv1.DPU{"device": created}, map[string]provisioningv1.DPUDevice{"device": device})
				Expect(err).NotTo(HaveOccurred())

				after := &provisioningv1.DPU{}
				Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(&created), after)).To(Succeed())
				Expect(after.ResourceVersion).To(Equal(created.ResourceVersion))
				Expect(after.Spec.NodeEffect.UpgradePolicy.NodeLabels).To(Equal(wantDisruptiveLabels))
				Expect(after.Spec.NodeEffect.UpgradePolicy.NodeAnnotations).To(Equal(wantDisruptiveAnnotations))
			},
			Entry("disruptive labels and annotations from the template",
				&provisioningv1.ClusterSpec{NodeLabels: map[string]string{"a": "1"}},
				disruptive(map[string]string{"d": "1"}, map[string]string{"da": "2"}),
				&provisioningv1.DPUDeviceClusterSpec{NodeLabels: map[string]string{"r": "12"}},
				map[string]string{"d": "1"},
				map[string]string{"da": "2"},
			),
			Entry("no disruptive maps",
				&provisioningv1.ClusterSpec{NodeLabels: map[string]string{"a": "1"}},
				provisioningv1.NodeEffect{},
				nil,
				map[string]string(nil),
				map[string]string(nil),
			),
		)
	})
})
