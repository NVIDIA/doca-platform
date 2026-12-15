/*
Copyright 2024 NVIDIA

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

package controller //nolint:dupl

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"
	testutils "github.com/nvidia/doca-platform/test/utils"

	"github.com/fluxcd/pkg/runtime/patch"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	resourceName = "test-resource"
	defaultNS    = "default"
)

//nolint:dupl
var _ = Describe("ServiceChainSet Controller", func() {
	Context("When reconciling a resource", func() {
		var (
			cleanupObjects []client.Object
			testNS         *corev1.Namespace
		)
		BeforeEach(func() {
			cleanupObjects = []client.Object{}
			By("Creating the namespaces")
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNS)
		})
		AfterEach(func() {
			By("Cleaning up the objects")
			Expect(testutils.CleanupAndWait(ctx, testClient, cleanupObjects...)).To(Succeed())
		})
		It("should successfully reconcile the ServiceChainSet without Node Selector", func() {
			By("Create ServiceChainSet, without Node Selector")
			cleanupObjects = append(cleanupObjects, createServiceChainSet(ctx, testNS.Name, &metav1.LabelSelector{}))
			By("Verify ServiceChain not created, no nodes")
			Consistently(func(g Gomega) {
				serviceChainList := &dpuservicev1.ServiceChainList{}
				err := testClient.List(ctx, serviceChainList)
				Expect(err).NotTo(HaveOccurred())
				Expect(serviceChainList.Items).To(BeEmpty())
			}).WithTimeout(20 * time.Second).Should(Succeed())

			By("Create 3 nodes")
			labels := map[string]string{"role": "firewall"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node1", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node2", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node3", make(map[string]string)))

			By("Reconciling the created resource, 3 nodes")
			Eventually(func(g Gomega) {
				assertServiceChainList(ctx, g, 3, &cleanupObjects, getExpectedTestServiceChainSpec(), testNS.Name)
			}, timeout*30, interval).Should(Succeed())
		})
		It("should successfully reconcile the ServiceChainSet with Node Selector", func() {
			By("creating ServiceChainSet, with Node Selector")
			cleanupObjects = append(cleanupObjects, createServiceChainSet(ctx, testNS.Name, &metav1.LabelSelector{
				MatchLabels: map[string]string{"role": "firewall"}}))

			By("Create 3 nodes")
			labels := map[string]string{"role": "firewall"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node1", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node2", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node3", make(map[string]string)))

			By("Reconciling the created resource, 3 nodes, 2 matches")
			Eventually(func(g Gomega) {
				assertServiceChainList(ctx, g, 2, &cleanupObjects, getExpectedTestServiceChainSpec(), testNS.Name)
			}, timeout*30, interval).Should(Succeed())
		})
		It("should successfully reconcile the ServiceChainSet with Node Selector and remove Service Chain", func() {
			By("creating ServiceChainSet, with Node Selector")
			cleanupObjects = append(cleanupObjects, createServiceChainSet(ctx, testNS.Name, &metav1.LabelSelector{
				MatchLabels: map[string]string{"role": "firewall"}}))

			By("Create 3 nodes")
			labels := map[string]string{"role": "firewall"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node1", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node2", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node3", labels))

			By("Reconciling the created resource, 3 nodes, 3 matches")
			Eventually(func(g Gomega) {
				assertServiceChainList(ctx, g, 3, &cleanupObjects, getExpectedTestServiceChainSpec(), testNS.Name)
			}, timeout*30, interval).Should(Succeed())

			By("Patch Node-3 label to not be selected")
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node3"}}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(node), node)).To(Succeed())
			patch := node.DeepCopy()
			patch.Labels = make(map[string]string)
			Eventually(func() error {
				return testClient.Patch(ctx, patch, client.MergeFrom(node))
			}, timeout, interval).Should(Succeed())

			By("Reconciling the created resource, 3 nodes, 2 matching")
			Eventually(func(g Gomega) {
				assertServiceChainList(ctx, g, 2, &cleanupObjects, getExpectedTestServiceChainSpec(), testNS.Name)
			}, timeout*30, interval).Should(Succeed())
		})
		It("should successfully reconcile the ServiceChainSet after update", func() {
			By("creating ServiceChainSet, with Node Selector")
			cleanupObjects = append(cleanupObjects, createServiceChainSet(ctx, testNS.Name, &metav1.LabelSelector{
				MatchLabels: map[string]string{"role": "firewall"}}))

			By("Create 3 nodes")
			labels := map[string]string{"role": "firewall"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node1", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node2", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node3", make(map[string]string)))

			By("Reconciling the created resource, 3 nodes, 2 matches")
			Eventually(func(g Gomega) {
				assertServiceChainList(ctx, g, 2, &cleanupObjects, getExpectedTestServiceChainSpec(), testNS.Name)
			}, timeout*30, interval).Should(Succeed())

			By("Update ServiceChainSet Spec")
			updatedSpec := &dpuservicev1.ServiceChainSpec{
				Switches: []dpuservicev1.Switch{
					{
						Ports: []dpuservicev1.Port{
							{
								ServiceInterface: dpuservicev1.ServiceIfc{
									MatchLabels: map[string]string{
										"svc.dpu.nvidia.com/interface": "p1",
									},
								},
							},
						},
					},
				},
			}

			scs := &dpuservicev1.ServiceChainSet{ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: testNS.Name}}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(scs), scs)).To(Succeed())
			patch := scs.DeepCopy()
			patch.Spec.Template.Spec = *updatedSpec
			Eventually(func() error {
				return testClient.Patch(ctx, patch, client.MergeFrom(scs))
			}, timeout, interval).Should(Succeed())
			By("Reconciling the updated resource")
			expectedUpdatedSpec := updatedSpec.DeepCopy()
			expectedUpdatedSpec.Switches[0].ServiceMTU = ptr.To(1500)
			Eventually(func(g Gomega) {
				assertServiceChainList(ctx, g, 2, &cleanupObjects, expectedUpdatedSpec, testNS.Name)
			}, timeout*30, interval).Should(Succeed())
		})
		It("should successfully delete the ServiceChainSet", func() {
			By("Creating ServiceChainSet, with Node Selector")
			cleanupObjects = append(cleanupObjects, createServiceChainSet(ctx, testNS.Name, &metav1.LabelSelector{
				MatchLabels: map[string]string{"role": "firewall"}}))

			By("Creating 2 nodes")
			labels := map[string]string{"role": "firewall"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node1", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node2", labels))

			By("Reconciling the created resource, 2 nodes, 2 matches")
			Eventually(func(g Gomega) {
				assertServiceChainList(ctx, g, 2, &cleanupObjects, getExpectedTestServiceChainSpec(), testNS.Name)
			}, timeout*30, interval).Should(Succeed())

			By("Deleting ServiceChainSet")
			scs := cleanupObjects[0].(*dpuservicev1.ServiceChainSet)
			Expect(testClient.Delete(ctx, scs)).NotTo(HaveOccurred())

			By("Verifying ServiceChainSet is deleted")
			Eventually(func(g Gomega) {
				scs := cleanupObjects[0].(*dpuservicev1.ServiceChainSet)
				err := testClient.Get(ctx, client.ObjectKeyFromObject(scs), scs)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}, timeout*30, interval).Should(Succeed())
		})
		It("should successfully delete the ServiceChainSet and corresponding ServiceInterfaces in its namespace only but not cross-namespace", func() {
			By("Creating ServiceChainSet, with Node Selector")
			cleanupObjects = append(cleanupObjects, createServiceChainSet(ctx, testNS.Name, &metav1.LabelSelector{
				MatchLabels: map[string]string{"role": "firewall"}}))

			By("Creating 2 nodes")
			labels := map[string]string{"role": "firewall"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node1", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node2", labels))

			By("Verifying ServiceChainSets have been reconciled")
			Eventually(func(g Gomega) {
				// The second ServiceInterfaceSet should still exist
				serviceChainList := &dpuservicev1.ServiceChainList{}
				g.ExpectWithOffset(1, testClient.List(ctx, serviceChainList)).NotTo(HaveOccurred())
				g.Expect(serviceChainList.Items).To(HaveLen(2))
			}, timeout*30, interval).Should(Succeed())

			By("Create another namespace with a ServiceChain copy from the default namespace")
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "zzz-testing-foo"}}
			Expect(client.IgnoreAlreadyExists(testClient.Create(ctx, namespace))).To(Succeed())
			scList := &dpuservicev1.ServiceChainList{}
			ExpectWithOffset(1, testClient.List(ctx, scList)).NotTo(HaveOccurred())
			scCopy := scList.Items[0].DeepCopy()
			scCopy.SetResourceVersion("")
			scCopy.SetManagedFields(nil)
			scCopy.SetOwnerReferences(nil)
			scCopy.SetUID("")
			scCopy.Namespace = "zzz-testing-foo"
			Expect(testClient.Create(ctx, scCopy)).To(Succeed())
			cleanupObjects = append(cleanupObjects, scCopy)

			By("Deleting ServiceChainSet")
			scs := cleanupObjects[0].(*dpuservicev1.ServiceChainSet)
			Expect(testClient.Delete(ctx, scs)).NotTo(HaveOccurred())

			By("Verifying ServiceChainSet is deleted")
			Eventually(func(g Gomega) {
				scs := cleanupObjects[0].(*dpuservicev1.ServiceChainSet)
				err := testClient.Get(ctx, client.ObjectKeyFromObject(scs), scs)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())

				scList := &dpuservicev1.ServiceChainList{}
				g.ExpectWithOffset(1, testClient.List(ctx, scList)).NotTo(HaveOccurred())
				g.Expect(scList.Items).To(HaveLen(1))
				g.Expect(scList.Items[0].GetNamespace()).NotTo(Equal(testNS.Name))
			}, timeout*30, interval).Should(Succeed())
		})
		It("ServiceChainSet has condition ServiceChainsReconciled with AwaitingDeletion Reason when there are still objects in the DPUCluster", func() {
			By("Creating ServiceChainSet, with Node Selector")
			set := createServiceChainSet(ctx, testNS.Name, &metav1.LabelSelector{
				MatchLabels: map[string]string{"role": "firewall"}})

			By("Creating 2 nodes")
			labels := map[string]string{"role": "firewall"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node1", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node2", labels))

			By("Ensuring that the ServiceChainSet has been reconciled successfully")
			Eventually(func(g Gomega) []metav1.Condition {
				got := &dpuservicev1.ServiceChainSet{}
				g.Expect(testClient.Get(ctx, client.ObjectKey{Namespace: set.Namespace, Name: set.Name}, got)).To(Succeed())
				return got.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ContainElement(
				And(
					HaveField("Type", string(dpuservicev1.ConditionServiceChainsReconciled)),
					HaveField("Status", metav1.ConditionTrue),
				),
			))

			By("Adding finalizer to the underlying objects")
			gotServiceChainsList := &dpuservicev1.ServiceChainList{}
			Expect(testClient.List(ctx, gotServiceChainsList, client.InNamespace(set.Namespace))).To(Succeed())
			Expect(gotServiceChainsList.Items).ToNot(BeEmpty())
			for _, si := range gotServiceChainsList.Items {
				si.SetFinalizers([]string{"test.dpu.nvidia.com/test"})
				si.SetGroupVersionKind(dpuservicev1.ServiceChainGroupVersionKind)
				si.SetManagedFields(nil)
				Expect(testClient.Patch(ctx, &si, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
			}

			By("Deleting the ServiceChainSet")
			Expect(testClient.Delete(ctx, set)).To(Succeed())

			By("Checking the deleted condition is added")
			Eventually(func(g Gomega) []metav1.Condition {
				got := &dpuservicev1.ServiceChainSet{}
				g.Expect(testClient.Get(ctx, client.ObjectKey{Namespace: set.Namespace, Name: set.Name}, got)).To(Succeed())
				return got.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ConsistOf(
				And(
					HaveField("Type", string(conditions.TypeReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonAwaitingDeletion)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionServiceChainsReconciled)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonAwaitingDeletion)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionServiceChainsReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionRepresentorsPresent)),
					HaveField("Status", metav1.ConditionUnknown),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
			))

			By("Removing finalizer from the underlying object to ensure deletion")
			gotChains := &dpuservicev1.ServiceChainList{}
			Expect(testClient.List(ctx, gotChains, client.InNamespace(set.Namespace))).To(Succeed())
			Expect(gotChains.Items).ToNot(BeEmpty())
			for _, si := range gotChains.Items {
				si.SetFinalizers(nil)
				si.SetGroupVersionKind(dpuservicev1.ServiceChainGroupVersionKind)
				si.SetManagedFields(nil)
				Expect(testClient.Patch(ctx, &si, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
			}

			By("Checking the ServiceChainSet is deleted")
			Eventually(func(g Gomega) error {
				got := &dpuservicev1.ServiceChainSet{}
				err := testClient.Get(ctx, client.ObjectKey{Namespace: set.Namespace, Name: set.Name}, got)
				if apierrors.IsNotFound(err) {
					return nil
				}
				if err != nil {
					return err
				}
				return fmt.Errorf("ServiceChainSet still exists")
			}, timeout*30, interval).Should(Succeed())
		})
		It("should successfully reconcile the ServiceChainSet with maximum name length", func() {
			By("Create 3 nodes")
			labels := map[string]string{"role": "firewall"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node1", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node2", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node3", make(map[string]string)))

			By("Create ServiceChainSet, without Node Selector")
			scs := getServiceChainSet(testNS.Name, &metav1.LabelSelector{})
			scs.Name = utilrand.String(63)
			Expect(testClient.Create(ctx, scs)).NotTo(HaveOccurred())
			cleanupObjects = append(cleanupObjects, scs)

			By("Checking that ServiceChains are created")
			Eventually(func(g Gomega) {
				gotServiceChainList := &dpuservicev1.ServiceChainList{}
				g.Expect(testClient.List(ctx, gotServiceChainList)).To(Succeed())
				g.Expect(gotServiceChainList.Items).To(HaveLen(3))
			}, timeout*30, interval).Should(Succeed())
		})
		It("should fail to create a ServiceChainSet with name exceeding the maximum length", func() {
			By("Create ServiceChainSet, without Node Selector")
			scs := getServiceChainSet(testNS.Name, &metav1.LabelSelector{})
			scs.Name = utilrand.String(64)
			Expect(testClient.Create(ctx, scs)).To(HaveOccurred())
		})
		It("verify ServiceChain node labeling", func() {
			By("Create ServiceChainSet, without Node Selector")
			cleanupObjects = append(cleanupObjects, createServiceChainSet(ctx, testNS.Name, &metav1.LabelSelector{}))
			By("Verify ServiceChain not created, no nodes")
			Consistently(func(g Gomega) {
				serviceChainList := &dpuservicev1.ServiceChainList{}
				err := testClient.List(ctx, serviceChainList)
				Expect(err).NotTo(HaveOccurred())
				Expect(serviceChainList.Items).To(BeEmpty())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Create 3 nodes")
			labels := map[string]string{"role": "firewall"}
			nodeNames := []string{"node1", "node2", "node3"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, nodeNames[0], labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, nodeNames[1], labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, nodeNames[2], make(map[string]string)))

			By("Reconciling the created resource, 3 nodes")
			Eventually(func(g Gomega) {
				serviceChainList := &dpuservicev1.ServiceChainList{}
				g.Expect(testClient.List(ctx, serviceChainList)).NotTo(HaveOccurred())
				scNodes := make([]string, 0, len(serviceChainList.Items))
				for _, si := range serviceChainList.Items {
					serviceInterface := si
					cleanupObjects = append(cleanupObjects, &serviceInterface)
					scNodes = append(scNodes, *si.Spec.Node)
				}
				sort.Strings(scNodes)
				g.Expect(scNodes).To(HaveLen(3))
				for i := range scNodes {
					g.Expect(scNodes[i]).To(Equal(nodeNames[i]))
				}
			}, timeout*30, interval).Should(Succeed())
		})
		//nolint:goconst
		It("should preserve labels and annotation from ServiceChain that are not specified in ServiceChainSet", func() {
			// define test label/annotation keys an values
			fooAnnotKey := "foo-annot"
			fooAnnotValue := "value"
			fooAnnotOverrideValue := "override-value"
			fooLabelKey := "foo-label"
			fooLabelValue := "value"
			fooLabelOverrideValue := "override-value"
			someOtherAnnotKey := "some-other-annot"
			someOtherAnnotValue := "some-other-value"
			someOtherLabelKey := "some-other-label"
			someOtherLabelValue := "some-other-value"

			By("Create a node")
			nodeLabels := map[string]string{"my-label": "node1"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node1", nodeLabels))

			By("Create a ServiceChainSet with labels and annotations")
			scs := getServiceChainSet(testNS.Name, nil)
			scs.Spec.Template.Annotations = map[string]string{fooAnnotKey: fooAnnotValue}
			scs.Spec.Template.Labels = map[string]string{fooLabelKey: fooLabelValue}
			Expect(testClient.Create(ctx, scs)).ToNot(HaveOccurred())
			cleanupObjects = append(cleanupObjects, scs)

			By("Update created ServiceChain with labels and annotations")
			sc := &dpuservicev1.ServiceChain{}
			Eventually(func(g Gomega) {
				var err error
				sc, err = getServiceChainForNode(ctx, testClient, scs, "node1")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(sc).NotTo(BeNil())
				g.Expect(sc.Annotations).To(HaveKeyWithValue(fooAnnotKey, fooAnnotValue))
				g.Expect(sc.Labels).To(HaveKeyWithValue(fooLabelKey, fooAnnotValue))
			}, timeout*3, interval).Should(Succeed())

			// we set a new label and annotation, and override label and annotation from ServiceChainSet
			// expected result is that the labels and annotaions from ServiceChainSet are restored.
			patcher := patch.NewSerialPatcher(sc, testClient)
			sc.Annotations[fooAnnotKey] = fooAnnotOverrideValue
			sc.Annotations[someOtherAnnotKey] = someOtherAnnotValue
			sc.Labels[fooLabelKey] = fooLabelOverrideValue
			sc.Labels[someOtherLabelKey] = someOtherLabelValue
			Expect(patcher.Patch(ctx, sc)).To(Succeed())

			By("update ServiceChainSet node selector to trigger reconcile")
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(scs), scs)).To(Succeed())
			patcher = patch.NewSerialPatcher(scs, testClient)
			scs.Spec.NodeSelector = &metav1.LabelSelector{
				MatchLabels: nodeLabels,
			}
			Expect(patcher.Patch(ctx, scs)).To(Succeed())

			By("Verify ServiceChain has expected labels and annotations")
			Eventually(func(g Gomega) {
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(sc), sc)).To(Succeed())
				g.Expect(sc.Annotations).To(And(
					HaveKeyWithValue(fooAnnotKey, fooAnnotValue),
					HaveKeyWithValue(someOtherAnnotKey, someOtherAnnotValue),
				))
				g.Expect(sc.Labels).To(And(
					HaveKeyWithValue(fooLabelKey, fooLabelValue),
					HaveKeyWithValue(someOtherLabelKey, someOtherLabelValue),
				))
			}, timeout*3, interval).Should(Succeed())
		})
		It("should not patch ServiceChains that are already up to date", func() {
			labels := map[string]string{"role": "firewall"}
			cleanupObjects = append(cleanupObjects, createServiceChainSet(ctx, testNS.Name, &metav1.LabelSelector{MatchLabels: labels}))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node1", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node2", labels))

			By("Waiting for the ServiceChains to be created")
			Eventually(func(g Gomega) {
				assertServiceChainList(ctx, g, 2, &cleanupObjects, getExpectedTestServiceChainSpec(), testNS.Name)
			}, timeout*30, interval).Should(Succeed())

			By("Reconciling again and expecting no ServiceChain PATCH")
			var childPatches []string
			c, err := client.NewWithWatch(cfg, client.Options{Scheme: testClient.Scheme(), Cache: &client.CacheOptions{Reader: testClient}})
			Expect(err).NotTo(HaveOccurred())
			r := &ServiceChainSetReconciler{
				Client: interceptor.NewClient(c, interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*dpuservicev1.ServiceChainSet); !ok {
							childPatches = append(childPatches, client.ObjectKeyFromObject(obj).String())
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}),
				Scheme: testClient.Scheme(),
			}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testNS.Name, Name: resourceName}}
			Eventually(func(g Gomega) {
				childPatches = nil
				_, err := r.Reconcile(ctx, req)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(childPatches).To(BeEmpty())
			}, timeout, interval).Should(Succeed())
		})
		It("should restore a ServiceChain that drifted from the template", func() {
			labels := map[string]string{"role": "firewall"}
			scs := createServiceChainSet(ctx, testNS.Name, &metav1.LabelSelector{MatchLabels: labels})
			cleanupObjects = append(cleanupObjects, scs)
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node1", labels))

			By("Waiting for the ServiceChain to be created")
			Eventually(func(g Gomega) {
				assertServiceChainList(ctx, g, 1, &cleanupObjects, getExpectedTestServiceChainSpec(), testNS.Name)
			}, timeout*30, interval).Should(Succeed())

			By("Removing a template label and changing the spec of the ServiceChain")
			sc, err := getServiceChainForNode(ctx, testClient, scs, "node1")
			Expect(err).NotTo(HaveOccurred())
			Expect(sc).NotTo(BeNil())
			drifted := sc.DeepCopy()
			delete(drifted.Labels, "color")
			drifted.Spec.Switches[0].ServiceMTU = ptr.To(9000)
			Expect(testClient.Patch(ctx, drifted, client.MergeFrom(sc))).To(Succeed())

			By("Expecting the controller to restore the ServiceChain")
			Eventually(func(g Gomega) {
				assertServiceChainList(ctx, g, 1, &cleanupObjects, getExpectedTestServiceChainSpec(), testNS.Name)
			}, timeout*30, interval).Should(Succeed())
		})
	})
	Context("Validating ServiceChainSet creation", func() {
		var (
			cleanupObjects []client.Object
			testNS         *corev1.Namespace
		)
		BeforeEach(func() {
			cleanupObjects = []client.Object{}
			By("Creating the namespaces")
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNS)
		})
		AfterEach(func() {
			By("Cleaning up the objects")
			Expect(testutils.CleanupAndWait(ctx, testClient, cleanupObjects...)).To(Succeed())
		})
		It("should successfully create the ServiceChainSet with port service interface", func() {
			By("creating ServiceChainSet, with Node Selector")
			cleanupObjects = append(cleanupObjects, createServiceChainSet(ctx, testNS.Name,
				&metav1.LabelSelector{MatchLabels: map[string]string{"role": "firewall"}}))
		})
		It("should successfully create the ServiceChainSet with port service", func() {
			By("creating ServiceChainSet, with Node Selector")
			cleanupObjects = append(cleanupObjects, createServiceChainSet(ctx, testNS.Name,
				&metav1.LabelSelector{MatchLabels: map[string]string{"role": "firewall"}}))
		})
		It("should successfully create the ServiceChainSet and have all conditions set", func() {
			By("creating ServiceChainSet, with Node Selector")
			obj := createServiceChainSet(ctx, testNS.Name,
				&metav1.LabelSelector{MatchLabels: map[string]string{"role": "firewall"}})
			cleanupObjects = append(cleanupObjects, obj)
			Eventually(func(g Gomega) {
				assertServiceChainSetCondition(g, testClient, obj)
			}).WithTimeout(30 * time.Second).Should(BeNil())
		})
	})

	Context("When checking the status transitions", func() {
		var (
			cleanupObjects []client.Object
			testNS         *corev1.Namespace
		)
		BeforeEach(func() {
			cleanupObjects = []client.Object{}
			By("Creating the namespaces")
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNS)
		})
		AfterEach(func() {
			By("Cleaning up the objects")
			Expect(testutils.CleanupAndWait(ctx, testClient, cleanupObjects...)).To(Succeed())
			DeferCleanup(cleanServiceChains, testNS.Name)
		})
		It("ServiceChainSet has condition with Pending Reason after object creation", func() {
			cleanupObjects = append(cleanupObjects, createServiceChainSet(ctx, testNS.Name, &metav1.LabelSelector{
				MatchLabels: map[string]string{"role": "firewall"}}))

			By("Create 3 nodes")
			labels := map[string]string{"role": "firewall"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node1", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node2", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node3", make(map[string]string)))

			By("Reconciling the created resource, 3 nodes, 2 matches")
			Eventually(func(g Gomega) {
				assertServiceChainList(ctx, g, 2, &cleanupObjects, getExpectedTestServiceChainSpec(), testNS.Name)
			}, timeout*30, interval).Should(Succeed())

			// get the conditions of the ServiceChainSet
			Eventually(func(g Gomega) []metav1.Condition {
				obj := &dpuservicev1.ServiceChainSet{}
				g.Expect(testClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: resourceName}, obj)).To(Succeed())
				g.Expect(obj.Status.Conditions).ToNot(BeEmpty())
				return obj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ConsistOf(
				And(
					HaveField("Type", string(conditions.TypeReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionServiceChainsReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionServiceChainsReconciled)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionRepresentorsPresent)),
					HaveField("Status", metav1.ConditionUnknown),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
			))
		})
		It("ServiceChainSet has condition with Success Reason at the end of a successful reconciliation loop and underlying object ready", func() {
			By("Creating the service chain set")
			cleanupObjects = append(cleanupObjects, createServiceChainSet(ctx, testNS.Name, &metav1.LabelSelector{
				MatchLabels: map[string]string{"role": "firewall"}}))

			By("Create 3 nodes")
			labels := map[string]string{"role": "firewall"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node1", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node2", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node3", make(map[string]string)))

			By("Reconciling the created resource, 3 nodes, 2 matches")
			Eventually(func(g Gomega) {
				assertServiceChainList(ctx, g, 2, &cleanupObjects, getExpectedTestServiceChainSpec(), testNS.Name)
			}, timeout*30, interval).Should(Succeed())

			By("Updating the status of the underlying service chain objects")
			gotServiceChainList := &dpuservicev1.ServiceChainList{}
			Expect(testClient.List(ctx, gotServiceChainList, client.InNamespace(testNS.Name))).To(Succeed())
			Expect(gotServiceChainList.Items).ToNot(BeEmpty())
			for _, serviceChain := range gotServiceChainList.Items {
				serviceChain.Status.Conditions = []metav1.Condition{
					{
						Type:               string(conditions.TypeReady),
						Status:             metav1.ConditionTrue,
						Reason:             string(conditions.ReasonSuccess),
						LastTransitionTime: metav1.NewTime(time.Now()),
						ObservedGeneration: serviceChain.Generation,
					},
					{
						Type:               string(dpuservicev1.ConditionRepresentorsPresent),
						Status:             metav1.ConditionTrue,
						Reason:             string(conditions.ReasonSuccess),
						LastTransitionTime: metav1.NewTime(time.Now()),
						ObservedGeneration: serviceChain.Generation,
					},
				}
				serviceChain.SetGroupVersionKind(dpuservicev1.ServiceChainGroupVersionKind)
				serviceChain.SetManagedFields(nil)
				Expect(testClient.Status().Patch(ctx, &serviceChain, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
			}

			By("Checking the conditions")
			Eventually(func(g Gomega) []metav1.Condition {
				obj := &dpuservicev1.ServiceChainSet{}
				g.Expect(testClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: resourceName}, obj)).To(Succeed())
				g.Expect(obj.Status.Conditions).ToNot(BeEmpty())
				return obj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ConsistOf(
				And(
					HaveField("Type", string(conditions.TypeReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionServiceChainsReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionServiceChainsReconciled)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionRepresentorsPresent)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
			))
		})
		It("ServiceChainSet reports in RepresentorsPresent a missing VF representor of a ServiceChain, without affecting Ready", func() {
			By("Creating the service chain set and 2 matching nodes")
			cleanupObjects = append(cleanupObjects, createServiceChainSet(ctx, testNS.Name, &metav1.LabelSelector{
				MatchLabels: map[string]string{"role": "firewall"}}))
			labels := map[string]string{"role": "firewall"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node1", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node2", labels))
			Eventually(func(g Gomega) {
				assertServiceChainList(ctx, g, 2, &cleanupObjects, getExpectedTestServiceChainSpec(), testNS.Name)
			}, timeout*30, interval).Should(Succeed())

			By("Updating the status of the underlying service chain objects")
			// Both ServiceChains are ready. Only the first one reports a VF representor that does not exist yet.
			gotServiceChainList := &dpuservicev1.ServiceChainList{}
			Expect(testClient.List(ctx, gotServiceChainList, client.InNamespace(testNS.Name))).To(Succeed())
			Expect(gotServiceChainList.Items).To(HaveLen(2))
			for i, serviceChain := range gotServiceChainList.Items {
				serviceChain.Status.Conditions = []metav1.Condition{
					{
						Type:               string(conditions.TypeReady),
						Status:             metav1.ConditionTrue,
						Reason:             string(conditions.ReasonSuccess),
						LastTransitionTime: metav1.NewTime(time.Now()),
						ObservedGeneration: serviceChain.Generation,
					},
				}
				if i == 0 {
					serviceChain.Status.Conditions = append(serviceChain.Status.Conditions, metav1.Condition{
						Type:               string(dpuservicev1.ConditionRepresentorsPresent),
						Status:             metav1.ConditionFalse,
						Reason:             string(conditions.ReasonPending),
						LastTransitionTime: metav1.NewTime(time.Now()),
						ObservedGeneration: serviceChain.Generation,
					})
				} else {
					serviceChain.Status.Conditions = append(serviceChain.Status.Conditions, metav1.Condition{
						Type:               string(dpuservicev1.ConditionRepresentorsPresent),
						Status:             metav1.ConditionTrue,
						Reason:             string(conditions.ReasonSuccess),
						LastTransitionTime: metav1.NewTime(time.Now()),
						ObservedGeneration: serviceChain.Generation,
					})
				}
				serviceChain.SetGroupVersionKind(dpuservicev1.ServiceChainGroupVersionKind)
				serviceChain.SetManagedFields(nil)
				Expect(testClient.Status().Patch(ctx, &serviceChain, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
			}

			By("Checking the conditions")
			Eventually(func(g Gomega) []metav1.Condition {
				obj := &dpuservicev1.ServiceChainSet{}
				g.Expect(testClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: resourceName}, obj)).To(Succeed())
				g.Expect(obj.Status.Conditions).ToNot(BeEmpty())
				return obj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ConsistOf(
				And(
					HaveField("Type", string(conditions.TypeReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionServiceChainsReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionServiceChainsReconciled)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionRepresentorsPresent)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
					HaveField("Message", fmt.Sprintf("A VF representor does not exist yet for the ServiceChains:\n* %s\n"+
						"It appears once the VF is created on the host.", gotServiceChainList.Items[0].Name)),
				),
			))
		})
		It("ServiceChainSet has condition with Pending Reason with partial success", func() {
			By("Creating the service chain set")
			cleanupObjects = append(cleanupObjects, createServiceChainSet(ctx, testNS.Name, &metav1.LabelSelector{
				MatchLabels: map[string]string{"role": "firewall"}}))

			By("Create 3 nodes")
			labels := map[string]string{"role": "firewall"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node1", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node2", labels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "node3", make(map[string]string)))

			By("Reconciling the created resource, 3 nodes, 2 matches")
			Eventually(func(g Gomega) {
				assertServiceChainList(ctx, g, 2, &cleanupObjects, getExpectedTestServiceChainSpec(), testNS.Name)
			}, timeout*30, interval).Should(Succeed())

			By("Updating the status of the underlying service chain objects")
			// Only update the first service chain, leaving the second one in a non-ready state
			// to simulate a partial success scenario.
			gotServiceChainList := &dpuservicev1.ServiceChainList{}
			Expect(testClient.List(ctx, gotServiceChainList)).To(Succeed())
			Expect(gotServiceChainList.Items).ToNot(BeEmpty())
			for i, serviceChain := range gotServiceChainList.Items {
				if i == 0 {
					serviceChain.Status.Conditions = []metav1.Condition{
						{
							Type:               string(conditions.TypeReady),
							Status:             metav1.ConditionTrue,
							Reason:             string(conditions.ReasonSuccess),
							LastTransitionTime: metav1.NewTime(time.Now()),
							ObservedGeneration: serviceChain.Generation,
						},
					}
				} else {
					serviceChain.Status.Conditions = []metav1.Condition{
						{
							Type:               string(conditions.TypeReady),
							Status:             metav1.ConditionFalse,
							Reason:             string(conditions.ReasonPending),
							LastTransitionTime: metav1.NewTime(time.Now()),
							ObservedGeneration: serviceChain.Generation,
						},
					}
				}
				serviceChain.SetGroupVersionKind(dpuservicev1.ServiceChainGroupVersionKind)
				serviceChain.SetManagedFields(nil)
				Expect(testClient.Status().Patch(ctx, &serviceChain, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
			}

			By("Checking the conditions")
			Eventually(func(g Gomega) []metav1.Condition {
				obj := &dpuservicev1.ServiceChainSet{}
				g.Expect(testClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: resourceName}, obj)).To(Succeed())
				g.Expect(obj.Status.Conditions).ToNot(BeEmpty())
				return obj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ConsistOf(
				And(
					HaveField("Type", string(conditions.TypeReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionServiceChainsReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionServiceChainsReconciled)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionRepresentorsPresent)),
					HaveField("Status", metav1.ConditionUnknown),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
			))
		})
		It("ServiceChainSet has condition RepresentorsPresent with Error Reason when the ServiceChains cannot be read", func() {
			// A failed read must not have the reason Pending: the object one level up reports a source that is False
			// with another reason than Error as a VF representor that does not exist yet.
			failingClient := interceptor.NewClient(fake.NewClientBuilder().WithScheme(testClient.Scheme()).Build(), interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return errors.New("list failed for testing")
				},
			})
			set := &dpuservicev1.ServiceChainSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "set",
					Namespace: "default",
				},
			}
			r := &ServiceChainSetReconciler{Client: failingClient}

			r.updateRepresentorsPresent(ctx, set)

			Expect(conditions.Get(set, dpuservicev1.ConditionRepresentorsPresent)).To(And(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", string(conditions.ReasonError)),
				HaveField("Message", ContainSubstring("list failed for testing")),
			))
		})
	})
})

func assertServiceChainSetCondition(g Gomega, testClient client.Client, serviceChainSet *dpuservicev1.ServiceChainSet) {
	gotServiceChainSet := &dpuservicev1.ServiceChainSet{}
	g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(serviceChainSet), gotServiceChainSet)).To(Succeed())
	g.Expect(gotServiceChainSet.Status.Conditions).NotTo(BeNil())
	g.Expect(gotServiceChainSet.Status.Conditions).To(ConsistOf(
		And(
			HaveField("Type", string(conditions.TypeReady)),
			HaveField("Status", metav1.ConditionTrue),
			HaveField("Reason", string(conditions.ReasonSuccess)),
		),
		And(
			HaveField("Type", string(dpuservicev1.ConditionServiceChainsReconciled)),
			HaveField("Status", metav1.ConditionTrue),
			HaveField("Reason", string(conditions.ReasonSuccess)),
		),
		And(
			HaveField("Type", string(dpuservicev1.ConditionServiceChainsReady)),
			HaveField("Status", metav1.ConditionTrue),
			HaveField("Reason", string(conditions.ReasonSuccess)),
		),
		And(
			HaveField("Type", string(dpuservicev1.ConditionRepresentorsPresent)),
			HaveField("Status", metav1.ConditionTrue),
			HaveField("Reason", string(conditions.ReasonSuccess)),
		),
	))
}

// cleanServiceChains removes all the serviceChains that a ServiceChainSet creates in a particular namespace
func cleanServiceChains(namespace string) {
	By("Ensuring all ServiceChains are cleaned up")
	serviceChainList := &dpuservicev1.ServiceChainList{}
	Expect(testClient.List(ctx, serviceChainList, client.InNamespace(namespace))).To(Succeed())
	objs := make([]client.Object, 0, len(serviceChainList.Items))
	for i := range serviceChainList.Items {
		objs = append(objs, &serviceChainList.Items[i])
	}
	Eventually(func(g Gomega) {
		g.Expect(testutils.CleanupAndWait(ctx, testClient, objs...)).To(Succeed())
	}).WithTimeout(180 * time.Second).Should(Succeed())
}

func getServiceChainSet(ns string, labelSelector *metav1.LabelSelector) *dpuservicev1.ServiceChainSet {
	scs := serviceChainSet(ns, labelSelector)
	scs.Spec.Template.Spec = *getTestServiceChainSpec()
	return scs
}

func createServiceChainSet(ctx context.Context, ns string, labelSelector *metav1.LabelSelector) *dpuservicev1.ServiceChainSet {
	scs := getServiceChainSet(ns, labelSelector)
	Expect(testClient.Create(ctx, scs)).NotTo(HaveOccurred())
	return scs
}

func serviceChainSet(ns string, labelSelector *metav1.LabelSelector) *dpuservicev1.ServiceChainSet {
	scs := &dpuservicev1.ServiceChainSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      resourceName,
			Namespace: ns,
		},
		Spec: dpuservicev1.ServiceChainSetSpec{
			NodeSelector: labelSelector,
			Template: dpuservicev1.ServiceChainSpecTemplate{
				ObjectMeta: dpuservicev1.ObjectMeta{
					Labels: testutils.GetTestLabels(),
				},
			},
		},
	}
	return scs
}

func getTestServiceChainSpec() *dpuservicev1.ServiceChainSpec {
	return &dpuservicev1.ServiceChainSpec{
		Switches: []dpuservicev1.Switch{
			{
				Ports: []dpuservicev1.Port{
					{
						ServiceInterface: dpuservicev1.ServiceIfc{
							MatchLabels: map[string]string{
								dpuservicev1.DPFServiceIDLabelKey: "firewall",
								"svc.dpu.nvidia.com/interface":    "eth0",
							},
							IPAM: &dpuservicev1.IPAM{
								MatchLabels: map[string]string{
									"svc.dpu.nvidia.com/ippool": "mypool",
								},
							},
						},
					},
				},
			},
		},
	}
}

func getExpectedTestServiceChainSpec() *dpuservicev1.ServiceChainSpec {
	spec := getTestServiceChainSpec()
	spec.Switches[0].ServiceMTU = ptr.To(1500)
	return spec
}

func createNode(ctx context.Context, name string, labels map[string]string) *corev1.Node {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	Expect(testClient.Create(ctx, node)).NotTo(HaveOccurred())
	return node
}

func assertServiceChainList(ctx context.Context, g Gomega, nodeCount int, cleanupObjects *[]client.Object,
	testSpec *dpuservicev1.ServiceChainSpec, ns string) {
	serviceChainList := &dpuservicev1.ServiceChainList{}
	g.ExpectWithOffset(1, testClient.List(ctx, serviceChainList)).NotTo(HaveOccurred())
	g.ExpectWithOffset(1, serviceChainList.Items).To(HaveLen(nodeCount))

	nodeMap := make(map[string]bool)
	for _, sc := range serviceChainList.Items {
		serviceChain := sc
		*cleanupObjects = append(*cleanupObjects, &serviceChain)
		assertServiceChain(g, &sc, testSpec, ns)
		nodeMap[*sc.Spec.Node] = true
	}
	g.ExpectWithOffset(1, nodeMap).To(HaveLen(nodeCount))
}

func assertServiceChain(g Gomega, sc *dpuservicev1.ServiceChain, testSpec *dpuservicev1.ServiceChainSpec, ns string) {
	specCopy := testSpec.DeepCopy()
	node := sc.Spec.Node
	specCopy.Node = node
	g.ExpectWithOffset(2, sc.Spec).To(Equal(*specCopy))
	g.ExpectWithOffset(2, *node).NotTo(BeEmpty())
	g.ExpectWithOffset(2, sc.Name).To(HavePrefix(resourceName))
	g.ExpectWithOffset(2, sc.Labels[ServiceChainSetNameLabel]).To(Equal(resourceName))
	g.ExpectWithOffset(2, sc.Labels[ServiceChainSetNamespaceLabel]).To(Equal(ns))
	g.ExpectWithOffset(2, sc.OwnerReferences).To(HaveLen(1))
	for k, v := range testutils.GetTestLabels() {
		g.ExpectWithOffset(2, sc.Labels[k]).To(Equal(v))
	}
}

func testControllerRef() metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion:         dpuservicev1.GroupVersion.String(),
		Kind:               "ServiceChainSet",
		Name:               "set",
		UID:                "uid-1",
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}
}

func testChildMeta() metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:            "child",
		Namespace:       "ns",
		Labels:          map[string]string{"a": "1"},
		Annotations:     map[string]string{"x": "1"},
		OwnerReferences: []metav1.OwnerReference{testControllerRef()},
	}
}

func TestChildMetadataUpToDate(t *testing.T) {
	otherRef := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "cm", UID: "uid-2"}
	tests := []struct {
		name    string
		cached  func(*metav1.ObjectMeta)
		desired func(*metav1.ObjectMeta)
		want    bool
	}{
		{name: "identical", want: true},
		{
			name:    "nil and empty annotations are equal",
			cached:  func(m *metav1.ObjectMeta) { m.Annotations = nil },
			desired: func(m *metav1.ObjectMeta) { m.Annotations = map[string]string{} },
			want:    true,
		},
		{
			name:   "label value differs",
			cached: func(m *metav1.ObjectMeta) { m.Labels["a"] = "2" },
			want:   false,
		},
		{
			name:   "annotation missing",
			cached: func(m *metav1.ObjectMeta) { m.Annotations = nil },
			want:   false,
		},
		{
			name:   "extra owner reference on cached",
			cached: func(m *metav1.ObjectMeta) { m.OwnerReferences = append(m.OwnerReferences, otherRef) },
			want:   true,
		},
		{
			name:   "owner reference missing",
			cached: func(m *metav1.ObjectMeta) { m.OwnerReferences = []metav1.OwnerReference{otherRef} },
			want:   false,
		},
		{
			name:   "owner reference not controller",
			cached: func(m *metav1.ObjectMeta) { m.OwnerReferences[0].Controller = ptr.To(false) },
			want:   false,
		},
		{
			name:   "owner reference UID differs",
			cached: func(m *metav1.ObjectMeta) { m.OwnerReferences[0].UID = "uid-3" },
			want:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			cached, desired := testChildMeta(), testChildMeta()
			if tt.cached != nil {
				tt.cached(&cached)
			}
			if tt.desired != nil {
				tt.desired(&desired)
			}
			g.Expect(childMetadataUpToDate(&cached, &desired)).To(Equal(tt.want))
		})
	}
}

func testServiceChain() *dpuservicev1.ServiceChain {
	return &dpuservicev1.ServiceChain{
		ObjectMeta: testChildMeta(),
		Spec: dpuservicev1.ServiceChainSpec{
			Node: ptr.To("node1"),
			Switches: []dpuservicev1.Switch{{
				ServiceMTU: ptr.To(1500),
				Ports: []dpuservicev1.Port{{
					ServiceInterface: dpuservicev1.ServiceIfc{
						MatchLabels: map[string]string{"svc.dpu.nvidia.com/interface": "eth0"},
					},
				}},
			}},
		},
	}
}

func TestServiceChainUpToDate(t *testing.T) {
	tests := []struct {
		name   string
		cached func(*dpuservicev1.ServiceChain)
		want   bool
	}{
		{name: "identical", want: true},
		{
			name:   "spec differs",
			cached: func(sc *dpuservicev1.ServiceChain) { sc.Spec.Switches[0].ServiceMTU = ptr.To(9000) },
			want:   false,
		},
		{
			name:   "metadata differs",
			cached: func(sc *dpuservicev1.ServiceChain) { delete(sc.Labels, "a") },
			want:   false,
		},
		{
			name: "status is ignored",
			cached: func(sc *dpuservicev1.ServiceChain) {
				sc.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue}}
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			cached, desired := testServiceChain(), testServiceChain()
			if tt.cached != nil {
				tt.cached(cached)
			}
			g.Expect(serviceChainUpToDate(cached, desired)).To(Equal(tt.want))
		})
	}
}
