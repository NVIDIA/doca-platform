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

package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/digest"
	"github.com/nvidia/doca-platform/internal/utils/tracing"
	"github.com/nvidia/doca-platform/pkg/conditions"
	testutils "github.com/nvidia/doca-platform/test/utils"
	"github.com/nvidia/doca-platform/test/utils/informer"

	"github.com/fluxcd/pkg/runtime/patch"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

//nolint:goconst
var _ = Describe("DPUDeployment Controller", func() {
	defaultPauseDPUServiceReconciler := pauseDPUServiceReconciler.Load()
	defaultPauseDPUServiceTemplateReconciler := pauseDPUServiceTemplateReconciler.Load()
	defaultPauseDPUDeploymentNodeReconciler := pauseDPUDeploymentNodeReconciler.Load()
	defaultDPUDeploymentReconcileDeleteRequeueDuration := reconcileRequeueDuration.Load()
	BeforeEach(func() {
		DeferCleanup(func() {
			pauseDPUServiceReconciler.Store(defaultPauseDPUServiceReconciler)
			pauseDPUServiceTemplateReconciler.Store(defaultPauseDPUServiceTemplateReconciler)
			pauseDPUDeploymentNodeReconciler.Store(defaultPauseDPUDeploymentNodeReconciler)
			reconcileRequeueDuration.Store(defaultDPUDeploymentReconcileDeleteRequeueDuration)
		})

		// These are modified to speed up the testing suite and also simplify the deletion logic
		pauseDPUServiceReconciler.Store(true)
		pauseDPUServiceTemplateReconciler.Store(true)
		pauseDPUDeploymentNodeReconciler.Store(true)
		reconcileRequeueDuration.Store(int64(1 * time.Second))
	})
	Context("When reconciling a resource", func() {
		var testNS *corev1.Namespace
		BeforeEach(func() {
			By("Creating the namespaces")
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "dpudeployment-testns-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNS)
		})
		It("should successfully reconcile the DPUDeployment", func() {
			By("reconciling the created resource")
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

			By("checking that finalizer is added")
			Eventually(func(g Gomega) []string {
				got := &dpuservicev1.DPUDeployment{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), got)).To(Succeed())
				return got.Finalizers
			}).WithTimeout(30 * time.Second).Should(ConsistOf([]string{dpuservicev1.DPUDeploymentFinalizer}))

			By("checking that the resource can be deleted (finalizer is removed)")
			Expect(testutils.CleanupAndWait(ctx, testClient, dpuDeployment)).To(Succeed())
		})
		It("should not create DPUSet, DPUService, DPUServiceChain and DPUServiceInterface if any of the dependencies does not exist", func() {
			By("reconciling the created resource")
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

			By("checking that no object is created")
			Consistently(func(g Gomega) {
				gotDPUSetList := &provisioningv1.DPUSetList{}
				g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
				g.Expect(gotDPUSetList.Items).To(BeEmpty())

				gotDPUServiceList := &dpuservicev1.DPUServiceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
					Namespace: testNS.Name,
				})).To(Succeed())
				g.Expect(gotDPUServiceList.Items).To(BeEmpty())

				gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
				g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
				g.Expect(gotDPUServiceChainList.Items).To(BeEmpty())

				gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
				g.Expect(gotDPUServiceInterfaceList.Items).To(BeEmpty())
			}).WithTimeout(5 * time.Second).Should(Succeed())
		})
		It("should create child objects when using the maximum field length", func() {
			namespaceNameMaxLength := utilrand.String(len("dpf-operator-system")) // 19 chars
			dpuDeploymentNameMaxLength := utilrand.String(20)
			deploymentServiceNameMaxLength := utilrand.String(28)
			serviceInterfaceMaxLength := utilrand.String(15)
			dpuSetNameSuffixMaxLength := utilrand.String(24)

			By("Creating the namespace with fixed name length")
			testNSMaxLength := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespaceNameMaxLength}}
			Expect(testClient.Create(ctx, testNSMaxLength)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNSMaxLength)

			By("Creating the dependencies")
			bfb := createMinimalBFBWithStatus("somebfb", testNSMaxLength.Name)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

			dpuFlavor := getMinimalDPUFlavor(testNSMaxLength.Name)
			Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNSMaxLength.Name)
			dpuServiceConfiguration.Spec.DeploymentServiceName = deploymentServiceNameMaxLength
			dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{{Name: serviceInterfaceMaxLength, Network: "somenad"}}
			Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

			dpuServiceTemplate := getMinimalDPUServiceTemplate(testNSMaxLength.Name)
			dpuServiceTemplate.Spec.DeploymentServiceName = deploymentServiceNameMaxLength
			Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
			patchDPUServiceTemplateWithStatus(dpuServiceTemplate)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

			DeferCleanup(cleanDPUDeploymentDerivatives, testNSMaxLength.Name)

			By("creating the dpudeployment")
			dpuDeployment := getMinimalDPUDeployment(testNSMaxLength.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Name = dpuDeploymentNameMaxLength
			dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
				{
					NameSuffix: dpuSetNameSuffixMaxLength,
				},
			}
			dpuDeployment.Spec.Services[deploymentServiceNameMaxLength] = dpuDeployment.Spec.Services["someservice"]
			delete(dpuDeployment.Spec.Services, "someservice")
			dpuDeployment.Spec.ServiceChains = &dpuservicev1.ServiceChains{
				Switches: []dpuservicev1.DPUDeploymentSwitch{
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: serviceInterfaceMaxLength,
									Name:          deploymentServiceNameMaxLength,
								},
							},
						},
					},
				},
			}
			Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

			By("checking that objects are created")
			Eventually(func(g Gomega) {
				gotDPUSetList := &provisioningv1.DPUSetList{}
				g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
				g.Expect(gotDPUSetList.Items).To(HaveLen(1))

				gotDPUServiceList := &dpuservicev1.DPUServiceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
					Namespace: testNSMaxLength.Name,
				})).To(Succeed())
				g.Expect(gotDPUServiceList.Items).To(HaveLen(1))

				gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
				g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
				g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))

				gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
				g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(1))
			}).WithTimeout(5 * time.Second).Should(Succeed())
		})
		It("should cleanup child objects on delete", func() {
			By("Creating the dependencies")
			bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

			dpuFlavor := getMinimalDPUFlavor(testNS.Name)
			Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{{Name: "someinterface", Network: "somenad"}}
			Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

			dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

			DeferCleanup(cleanDPUDeploymentDerivatives, testNS.Name)

			By("creating the dpudeployment")
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.ServiceChains = &dpuservicev1.ServiceChains{
				UpgradePolicy: dpuservicev1.UpgradePolicy{
					ApplyNodeEffect: ptr.To(false),
				},
				Switches: []dpuservicev1.DPUDeploymentSwitch{
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: "someinterface",
									Name:          "someservice",
								},
							},
						},
					},
				},
			}
			dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
				{
					NameSuffix: "dpuset1",
					DPUNodeSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"nodekey1": "nodevalue1",
						},
					},
					DPUDeviceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"dpukey1": "dpuvalue1",
						},
					},
					DPUAnnotations: map[string]string{
						"annotationkey1": "annotationvalue1",
					},
				},
			}
			Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

			By("checking that dependencies are marked")
			Eventually(func(g Gomega) {
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(bfb),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					g.Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					g.Expect(obj.GetFinalizers()).To(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					g.Expect(obj.GetLabels()).To(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}
			}).WithTimeout(5 * time.Second).Should(Succeed())

			By("checking that objects are created")
			Eventually(func(g Gomega) {
				gotDPUSetList := &provisioningv1.DPUSetList{}
				g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
				g.Expect(gotDPUSetList.Items).To(HaveLen(1))

				gotDPUServiceList := &dpuservicev1.DPUServiceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
					Namespace: testNS.Name,
				})).To(Succeed())
				g.Expect(gotDPUServiceList.Items).To(HaveLen(1))

				gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
				g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
				g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))

				gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
				g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(1))
			}).WithTimeout(5 * time.Second).Should(Succeed())

			By("deleting the resource")
			Expect(testClient.Delete(ctx, dpuDeployment)).To(Succeed())

			By("checking that the child resources are removed")
			Eventually(func(g Gomega) {
				gotDPUSetList := &provisioningv1.DPUSetList{}
				g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
				g.Expect(gotDPUSetList.Items).To(BeEmpty())

				gotDPUServiceList := &dpuservicev1.DPUServiceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
					Namespace: testNS.Name,
				})).To(Succeed())
				g.Expect(gotDPUServiceList.Items).To(BeEmpty())

				gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
				g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
				g.Expect(gotDPUServiceChainList.Items).To(BeEmpty())

				gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
				g.Expect(gotDPUServiceInterfaceList.Items).To(BeEmpty())
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("checking that the dependencies are released")
			Eventually(func(g Gomega) {
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(bfb),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					g.Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					g.Expect(obj.GetFinalizers()).ToNot(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					g.Expect(obj.GetLabels()).ToNot(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}
			}).WithTimeout(5 * time.Second).Should(Succeed())
		})
		It("should not delete the DPUSets until the rest of the child objects are deleted", func() {
			By("Creating the dependencies")
			bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

			dpuFlavor := getMinimalDPUFlavor(testNS.Name)
			Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{{Name: "someinterface", Network: "somenad"}}
			Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

			dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

			DeferCleanup(cleanDPUDeploymentDerivatives, testNS.Name)

			By("creating the dpudeployment")
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.ServiceChains = &dpuservicev1.ServiceChains{
				UpgradePolicy: dpuservicev1.UpgradePolicy{
					ApplyNodeEffect: ptr.To(false),
				},
				Switches: []dpuservicev1.DPUDeploymentSwitch{
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: "someinterface",
									Name:          "someservice",
								},
							},
						},
					},
				},
			}
			dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
				{
					NameSuffix: "dpuset1",
					DPUNodeSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"nodekey1": "nodevalue1",
						},
					},
					DPUDeviceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"dpukey1": "dpuvalue1",
						},
					},
					DPUAnnotations: map[string]string{
						"annotationkey1": "annotationvalue1",
					},
				},
			}
			Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

			objs := make(map[client.Object]interface{})
			By("checking that objects are created")
			Eventually(func(g Gomega) {
				gotDPUSetList := &provisioningv1.DPUSetList{}
				g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
				g.Expect(gotDPUSetList.Items).To(HaveLen(1))

				gotDPUServiceList := &dpuservicev1.DPUServiceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
					Namespace: testNS.Name,
				})).To(Succeed())
				g.Expect(gotDPUServiceList.Items).To(HaveLen(1))
				objs[&gotDPUServiceList.Items[0]] = struct{}{}

				gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
				g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
				g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))
				objs[&gotDPUServiceChainList.Items[0]] = struct{}{}

				gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
				g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(1))
				objs[&gotDPUServiceInterfaceList.Items[0]] = struct{}{}
			}).WithTimeout(5 * time.Second).Should(Succeed())

			By("Patching the objects with a fake finalizer to prevent deletion")
			DeferCleanup(func() {
				By("Cleaning up the finalizers so that objects can be deleted")
				for obj := range objs {
					Expect(client.IgnoreNotFound(testClient.Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":[]}}`))))).To(Succeed())
				}
			})
			gotDPUServiceList := &dpuservicev1.DPUServiceList{}
			Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
				Namespace: testNS.Name,
			})).To(Succeed())

			gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
			Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())

			gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
			Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
			for obj, gvk := range map[client.Object]schema.GroupVersionKind{
				&gotDPUServiceList.Items[0]:          dpuservicev1.DPUServiceGroupVersionKind,
				&gotDPUServiceChainList.Items[0]:     dpuservicev1.DPUServiceChainGroupVersionKind,
				&gotDPUServiceInterfaceList.Items[0]: dpuservicev1.DPUServiceInterfaceGroupVersionKind,
			} {
				finalizers := obj.GetFinalizers()
				finalizers = append(finalizers, "test.io/some-finalizer")
				obj.SetFinalizers(finalizers)
				obj.GetObjectKind().SetGroupVersionKind(gvk)
				obj.SetManagedFields(nil)
				Expect(testClient.Patch(ctx, obj, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
			}

			By("deleting the resource")
			Expect(testClient.Delete(ctx, dpuDeployment)).To(Succeed())

			By("checking that all child objects but the DPUSets have deletion timestamp")
			Eventually(func(g Gomega) {
				gotDPUSetList := &provisioningv1.DPUSetList{}
				g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
				g.Expect(gotDPUSetList.Items).To(HaveLen(1))
				g.Expect(gotDPUSetList.Items[0].DeletionTimestamp).To(BeNil())

				gotDPUServiceList := &dpuservicev1.DPUServiceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
					Namespace: testNS.Name,
				})).To(Succeed())
				g.Expect(gotDPUServiceList.Items).To(HaveLen(1))
				g.Expect(gotDPUServiceList.Items[0].DeletionTimestamp).ToNot(BeNil())

				gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
				g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
				g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))
				g.Expect(gotDPUServiceChainList.Items[0].DeletionTimestamp).ToNot(BeNil())

				gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
				g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(1))
				g.Expect(gotDPUServiceInterfaceList.Items[0].DeletionTimestamp).ToNot(BeNil())
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Removing the fake finalizer from the objects")
			gotDPUServiceList = &dpuservicev1.DPUServiceList{}
			Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
				Namespace: testNS.Name,
			})).To(Succeed())

			gotDPUServiceChainList = &dpuservicev1.DPUServiceChainList{}
			Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())

			gotDPUServiceInterfaceList = &dpuservicev1.DPUServiceInterfaceList{}
			Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
			for obj, gvk := range map[client.Object]schema.GroupVersionKind{
				&gotDPUServiceList.Items[0]:          dpuservicev1.DPUServiceGroupVersionKind,
				&gotDPUServiceChainList.Items[0]:     dpuservicev1.DPUServiceChainGroupVersionKind,
				&gotDPUServiceInterfaceList.Items[0]: dpuservicev1.DPUServiceInterfaceGroupVersionKind,
			} {
				obj.SetFinalizers([]string{})
				obj.GetObjectKind().SetGroupVersionKind(gvk)
				obj.SetManagedFields(nil)
				Expect(testClient.Patch(ctx, obj, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
			}

			By("checking that the child resources are removed")
			Eventually(func(g Gomega) {
				gotDPUSetList := &provisioningv1.DPUSetList{}
				g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
				g.Expect(gotDPUSetList.Items).To(BeEmpty())

				gotDPUServiceList := &dpuservicev1.DPUServiceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
					Namespace: testNS.Name,
				})).To(Succeed())
				g.Expect(gotDPUServiceList.Items).To(BeEmpty())

				gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
				g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
				g.Expect(gotDPUServiceChainList.Items).To(BeEmpty())

				gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
				g.Expect(gotDPUServiceInterfaceList.Items).To(BeEmpty())
			}).WithTimeout(30 * time.Second).Should(Succeed())
		})
	})
	Context("When reconciling multiple resources", func() {
		var testNS *corev1.Namespace
		BeforeEach(func() {
			By("Creating the namespaces")
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNS)
		})
		It("should cleanup child objects on delete", func() {
			By("Creating the dependencies")
			bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

			dpuFlavor := getMinimalDPUFlavor(testNS.Name)
			Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{{Name: "someinterface", Network: "somenad"}}
			Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

			dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

			DeferCleanup(cleanDPUDeploymentDerivatives, testNS.Name)

			By("creating the dpudeployments")
			dpusets := []dpuservicev1.DPUSet{
				{
					NameSuffix: "dpuset1",
					DPUNodeSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"nodekey1": "nodevalue1",
						},
					},
					DPUDeviceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"dpukey1": "dpuvalue1",
						},
					},
					DPUAnnotations: map[string]string{
						"annotationkey1": "annotationvalue1",
					},
				},
			}

			dpuDeployment1 := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment1.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment1.Name = "dpudeployment1"
			dpuDeployment1.Spec.DPUs.DPUSets = dpusets
			Expect(testClient.Create(ctx, dpuDeployment1)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment1)

			dpuDeployment2 := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment2.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment2.Name = "dpudeployment2"
			dpuDeployment2.Spec.DPUs.DPUSets = dpusets
			Expect(testClient.Create(ctx, dpuDeployment2)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment1)

			By("checking that dependencies are marked")
			Eventually(func(g Gomega) {
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(bfb),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					g.Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					g.Expect(obj.GetFinalizers()).To(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					g.Expect(obj.GetLabels()).To(HaveKeyWithValue(dpuDeployment1.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
					g.Expect(obj.GetLabels()).To(HaveKeyWithValue(dpuDeployment2.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Deleting all the dependencies")
			Expect(testClient.Delete(ctx, bfb)).To(Succeed())
			Expect(testClient.Delete(ctx, dpuFlavor)).To(Succeed())
			Expect(testClient.Delete(ctx, dpuServiceConfiguration)).To(Succeed())
			Expect(testClient.Delete(ctx, dpuServiceTemplate)).To(Succeed())

			By("Deleting the first dpudeployment")
			Expect(testClient.Delete(ctx, dpuDeployment1)).To(Succeed())

			By("checking that dependencies are marked only for the second dpudeployment and finalizer still in place")
			Eventually(func(g Gomega) {
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(bfb),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					g.Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					g.Expect(obj.GetFinalizers()).To(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					g.Expect(obj.GetLabels()).ToNot(HaveKeyWithValue(dpuDeployment1.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
					g.Expect(obj.GetLabels()).To(HaveKeyWithValue(dpuDeployment2.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("checking that the dependencies still exist")
			Consistently(func(g Gomega) {
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(bfb),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					g.Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
				}
			}).WithTimeout(5 * time.Second).Should(Succeed())

			By("Deleting the second dpudeployment and verify that this is the time the finalizer is removed")
			Expect(testClient.Delete(ctx, dpuDeployment2)).To(Succeed())

			By("checking that the dependencies are removed")
			Eventually(func(g Gomega) {
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(bfb),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					g.Expect(apierrors.IsNotFound(testClient.Get(ctx, key, obj))).To(BeTrue(), fmt.Sprintf("%T", obj))
				}
			}).WithTimeout(30 * time.Second).Should(Succeed())
		})
	})
	Context("When unit testing individual functions", func() {
		var testNS *corev1.Namespace
		BeforeEach(func() {
			By("Creating the namespaces")
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNS)
		})
		Context("generateDPUService", func() {
			newTestGenerateDPUServiceInputs := func(deployInCluster bool, templateSecurity *dpuservicev1.DPUServiceSecurity) (*dpuservicev1.DPUServiceConfiguration, *dpuservicev1.DPUServiceTemplate) {
				cfg := &dpuservicev1.DPUServiceConfiguration{
					Spec: dpuservicev1.DPUServiceConfigurationSpec{
						DeploymentServiceName: "svc",
						ServiceConfiguration: dpuservicev1.ServiceConfiguration{
							DeployInCluster: ptr.To(deployInCluster),
						},
					},
				}
				tpl := &dpuservicev1.DPUServiceTemplate{
					Spec: dpuservicev1.DPUServiceTemplateSpec{
						DeploymentServiceName: "svc",
						HelmChart: dpuservicev1.HelmChart{
							Source: dpuservicev1.ApplicationSource{
								RepoURL: "oci://example.com",
								Path:    "chart",
								Version: "v1.0.0",
							},
						},
						Security: templateSecurity,
					},
				}
				return cfg, tpl
			}

			It("copies explicit template security", func() {
				cfg, tpl := newTestGenerateDPUServiceInputs(false, &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(false)})

				owner := &metav1.OwnerReference{Name: "dpud"}
				got, err := generateDPUService(types.NamespacedName{Name: "dpud", Namespace: "ns"}, owner, "svc", cfg, tpl, nil, "v1", nil, nil)
				Expect(err).ToNot(HaveOccurred())
				Expect(got.Spec.Security).ToNot(BeNil())
				Expect(got.Spec.Security.Privileged).ToNot(BeNil())
				Expect(*got.Spec.Security.Privileged).To(BeFalse(), "template Privileged=false must propagate, not the iteration fallback")
			})

			It("uses the fallback when template security is unset", func() {
				cfg, tpl := newTestGenerateDPUServiceInputs(false, nil)

				owner := &metav1.OwnerReference{Name: "dpud"}
				got, err := generateDPUService(types.NamespacedName{Name: "dpud", Namespace: "ns"}, owner, "svc", cfg, tpl, nil, "v1", nil, nil)
				Expect(err).ToNot(HaveOccurred())
				Expect(got.Spec.Security).ToNot(BeNil())
				Expect(got.Spec.Security.Privileged).ToNot(BeNil())
				// TODO: BeTrue should BeFalse with the next minor version.
				Expect(*got.Spec.Security.Privileged).To(BeTrue(), "unset template security must fall back to privilegedDefaultForUnsetSecurity")
			})

			It("leaves security unset when deploying in cluster", func() {
				cfg, tpl := newTestGenerateDPUServiceInputs(true, &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)})

				owner := &metav1.OwnerReference{Name: "dpud"}
				got, err := generateDPUService(types.NamespacedName{Name: "dpud", Namespace: "ns"}, owner, "svc", cfg, tpl, nil, "v1", nil, nil)
				Expect(err).ToNot(HaveOccurred())
				// CEL on DPUServiceSpec forbids security.privileged when deployInCluster=true,
				// so the generator must clear it regardless of the template value.
				Expect(got.Spec.Security).To(BeNil())
			})
		})
		Context("generateDPUService metadata", func() {
			var (
				dpuDeployment = types.NamespacedName{Name: "deployment", Namespace: "ns"}
				owner         = &metav1.OwnerReference{Name: "deployment"}
				systemLabels  = map[string]string{
					dpuservicev1.ParentDPUDeploymentNameLabel:            "ns_deployment",
					dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: "svc",
				}
				systemAnnotations = map[string]string{
					dpuServiceVersionAnnotationKey:      "digest",
					dpuServiceDependenciesAnnotationKey: "{}",
				}
			)
			It("records resolved dependency revision names in generated metadata", func() {
				got, err := generateDPUService(dpuDeployment, owner, "svc", &dpuservicev1.DPUServiceConfiguration{}, &dpuservicev1.DPUServiceTemplate{}, nil, "digest", map[string]string{"producer": "producer-abcde"}, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(got.Annotations).To(HaveKeyWithValue(dpuServiceDependenciesAnnotationKey, `{"producer":"producer-abcde"}`))
			})
			DescribeTable("merges the template and configuration metadata", func(templateMetadata, configMetadata *dpuservicev1.ServiceMetadata, wantLabels, wantAnnotations map[string]string) {
				cfg := &dpuservicev1.DPUServiceConfiguration{
					Spec: dpuservicev1.DPUServiceConfigurationSpec{
						ServiceConfiguration: dpuservicev1.ServiceConfiguration{
							Metadata: configMetadata,
						},
					},
				}
				tpl := &dpuservicev1.DPUServiceTemplate{
					Spec: dpuservicev1.DPUServiceTemplateSpec{
						Metadata: templateMetadata,
					},
				}
				originalCfg := cfg.DeepCopy()
				originalTpl := tpl.DeepCopy()

				got, err := generateDPUService(dpuDeployment, owner, "svc", cfg, tpl, nil, "digest", nil, nil)
				Expect(err).ToNot(HaveOccurred())
				Expect(got.Labels).To(Equal(wantLabels))
				Expect(got.Annotations).To(Equal(wantAnnotations))
				Expect(got.OwnerReferences).To(ConsistOf(*owner))
				Expect(cfg).To(Equal(originalCfg), "the DPUServiceConfiguration must not be modified")
				Expect(tpl).To(Equal(originalTpl), "the DPUServiceTemplate must not be modified")
			},
				Entry("no metadata", nil, nil, systemLabels, systemAnnotations),
				Entry("configuration metadata is added",
					nil,
					&dpuservicev1.ServiceMetadata{
						Labels:      map[string]string{"team": "networking", dpuservicev1.DPUServiceCriticalLabelKey: ""},
						Annotations: map[string]string{"example.com/owner": "net-oncall"},
					},
					map[string]string{
						dpuservicev1.ParentDPUDeploymentNameLabel:            "ns_deployment",
						dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: "svc",
						"team":                                  "networking",
						dpuservicev1.DPUServiceCriticalLabelKey: "",
					},
					map[string]string{
						dpuServiceVersionAnnotationKey:      "digest",
						dpuServiceDependenciesAnnotationKey: "{}",
						"example.com/owner":                 "net-oncall",
					},
				),
				Entry("template metadata is added",
					&dpuservicev1.ServiceMetadata{
						Labels:      map[string]string{"team": "networking"},
						Annotations: map[string]string{"example.com/owner": "net-oncall"},
					},
					nil,
					map[string]string{
						dpuservicev1.ParentDPUDeploymentNameLabel:            "ns_deployment",
						dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: "svc",
						"team": "networking",
					},
					map[string]string{
						dpuServiceVersionAnnotationKey:      "digest",
						dpuServiceDependenciesAnnotationKey: "{}",
						"example.com/owner":                 "net-oncall",
					},
				),
				Entry("configuration metadata takes precedence over template metadata",
					&dpuservicev1.ServiceMetadata{
						Labels:      map[string]string{"team": "template", "only-template": "a"},
						Annotations: map[string]string{"example.com/owner": "template"},
					},
					&dpuservicev1.ServiceMetadata{
						Labels:      map[string]string{"team": "configuration", "only-configuration": "b"},
						Annotations: map[string]string{"example.com/owner": "configuration"},
					},
					map[string]string{
						dpuservicev1.ParentDPUDeploymentNameLabel:            "ns_deployment",
						dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: "svc",
						"team":               "configuration",
						"only-template":      "a",
						"only-configuration": "b",
					},
					map[string]string{
						dpuServiceVersionAnnotationKey:      "digest",
						dpuServiceDependenciesAnnotationKey: "{}",
						"example.com/owner":                 "configuration",
					},
				),
				// The API rejects these keys, the controller must still win if they get through.
				Entry("controller labels and annotations take precedence",
					nil,
					&dpuservicev1.ServiceMetadata{
						Labels: map[string]string{
							dpuservicev1.ParentDPUDeploymentNameLabel:            "other",
							dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: "other",
						},
						Annotations: map[string]string{
							dpuServiceVersionAnnotationKey:      "other",
							dpuServiceDependenciesAnnotationKey: "other",
						},
					},
					systemLabels,
					systemAnnotations,
				),
			)
		})
		Context("calculateDPUServiceVersionDigest", func() {
			var (
				template *dpuservicev1.DPUServiceTemplate
				metadata *dpuservicev1.ServiceMetadata
			)
			newConfig := func(metadata *dpuservicev1.ServiceMetadata) *dpuservicev1.DPUServiceConfiguration {
				return &dpuservicev1.DPUServiceConfiguration{
					Spec: dpuservicev1.DPUServiceConfigurationSpec{
						DeploymentServiceName: "svc",
						ServiceConfiguration: dpuservicev1.ServiceConfiguration{
							HelmChart: dpuservicev1.ServiceConfigurationHelmChart{
								Values: &runtime.RawExtension{Raw: []byte(`{"config":true}`)},
							},
							DeployInCluster: ptr.To(false),
							Metadata:        metadata,
						},
						Interfaces:    []dpuservicev1.ServiceInterfaceTemplate{{Name: "net1", Network: "nad"}},
						UpgradePolicy: dpuservicev1.UpgradePolicy{ApplyNodeEffect: ptr.To(true)},
					},
				}
			}
			BeforeEach(func() {
				template = &dpuservicev1.DPUServiceTemplate{
					Spec: dpuservicev1.DPUServiceTemplateSpec{
						DeploymentServiceName: "svc",
						HelmChart: dpuservicev1.HelmChart{
							Source: dpuservicev1.ApplicationSource{
								RepoURL: "https://example.com/charts",
								Path:    "svc",
								Version: "v0.0.1",
							},
							Values: &runtime.RawExtension{Raw: []byte(`{"template":true}`)},
						},
					},
				}
				metadata = &dpuservicev1.ServiceMetadata{
					Labels:      map[string]string{dpuservicev1.DPUServiceCriticalLabelKey: ""},
					Annotations: map[string]string{"example.com/owner": "net-oncall"},
				}
			})

			It("keeps the digest of existing objects unchanged", func() {
				// Computed with the implementation before metadata was added. A different value means every existing
				// DPUService created by a DPUDeployment gets a new revision on upgrade, which recreates its pods.
				Expect(calculateDPUServiceVersionDigest(newConfig(nil), template)).To(Equal("be7bc72956"))
			})
			It("does not change the digest when the configuration metadata changes", func() {
				Expect(calculateDPUServiceVersionDigest(newConfig(metadata), template)).
					To(Equal(calculateDPUServiceVersionDigest(newConfig(nil), template)))
				Expect(calculateDPUServiceVersionDigest(newConfig(&dpuservicev1.ServiceMetadata{}), template)).
					To(Equal(calculateDPUServiceVersionDigest(newConfig(nil), template)))
			})
			It("does not change the digest when the template metadata changes", func() {
				want := calculateDPUServiceVersionDigest(newConfig(nil), template)
				template.Spec.Metadata = metadata
				Expect(calculateDPUServiceVersionDigest(newConfig(nil), template)).To(Equal(want))
			})
			It("does not modify the inputs", func() {
				config := newConfig(metadata)
				template.Spec.Metadata = metadata
				originalConfig := config.DeepCopy()
				originalTemplate := template.DeepCopy()
				calculateDPUServiceVersionDigest(config, template)
				Expect(config).To(Equal(originalConfig))
				Expect(template).To(Equal(originalTemplate))
			})
			It("still changes the digest when other fields change", func() {
				other := newConfig(nil)
				other.Spec.ServiceConfiguration.DeployInCluster = ptr.To(true)
				Expect(calculateDPUServiceVersionDigest(other, template)).
					NotTo(Equal(calculateDPUServiceVersionDigest(newConfig(nil), template)))
			})
		})
		Context("DPUService name matching", func() {
			DescribeTable("Validate dpuService name matching", func(dpuServiceName, TargetName string, expected bool) {
				Expect(matchDPUServiceName(dpuServiceName, TargetName)).To(Equal(expected))
			},
				Entry("matching name with suffix", fmt.Sprintf("someservice-%s", utilrand.String(resourceNameGeneratedSuffixLength)), "someservice", true),
				Entry("matching complex name", fmt.Sprintf("someservice-foo-%s", utilrand.String(resourceNameGeneratedSuffixLength)), "someservice-foo", true),
				Entry("matching legacy name", "somedpudeployment-someservice", "somedpudeployment-someservice", true),
				Entry("non matching names", "someotherservice", "someservice", false),
				Entry("non matching name with same prefix", "someservice-otherservice", "someservice", false),
				Entry("non matching name with same prefix and suffix", fmt.Sprintf("someservice-otherservice-%s", utilrand.String(resourceNameGeneratedSuffixLength)), "someservice", false),
				Entry("non matching name with different prefix and suffix", fmt.Sprintf("someservice-%s-%s", utilrand.String(resourceNameGeneratedSuffixLength), utilrand.String(resourceNameGeneratedSuffixLength)), "someservice", false),
				Entry("non matching legacy name", "somedpudeployment-someotherservice", "somedpudeployment-someservice", false),
			)
		})
		Context("DPUDeployment Topological Sort", func() {
			DescribeTable("Validate DPUDeployment topological Sort", func(dpuDeployment *dpuservicev1.DPUDeployment, expected []string, expectedErr bool) {
				res, err := servicesTopologicalSort(dpuDeployment)
				if expectedErr {
					Expect(err).To(HaveOccurred())
					return
				}
				Expect(err).ToNot(HaveOccurred())
				Expect(res).To(Equal(expected))
			},
				Entry("dpuDeployment with no dependencies", getMinimalDPUDeployment("my-ns"), []string{"someservice"}, false),
				Entry("dpuDeployment with one dependency", func() *dpuservicev1.DPUDeployment {
					dpuDeployment := getMinimalDPUDeployment("my-ns")
					dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
					dpuDeployment.Spec.Services["some-otherservice"] = dpuservicev1.DPUDeploymentServiceConfiguration{
						DependsOn: []dpuservicev1.LocalObjectDependency{
							{
								Name: "someservice",
							},
						},
					}
					return dpuDeployment
				}(), []string{"someservice", "some-otherservice"}, false),
				Entry("dpuDeployment with multiple dependencies", func() *dpuservicev1.DPUDeployment {
					dpuDeployment := getMinimalDPUDeployment("my-ns")
					dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
					dpuDeployment.Spec.Services["some-otherservice"] = dpuservicev1.DPUDeploymentServiceConfiguration{
						DependsOn: []dpuservicev1.LocalObjectDependency{
							{
								Name: "someservice",
							},
							{
								Name: "someservice2",
							},
						},
					}
					dpuDeployment.Spec.Services["someservice2"] = dpuservicev1.DPUDeploymentServiceConfiguration{
						DependsOn: []dpuservicev1.LocalObjectDependency{
							{
								Name: "someservice",
							},
						},
					}
					dpuDeployment.Spec.Services["someservice3"] = dpuservicev1.DPUDeploymentServiceConfiguration{
						DependsOn: []dpuservicev1.LocalObjectDependency{
							{
								Name: "someservice2",
							},
							{
								Name: "some-otherservice",
							},
						},
					}
					return dpuDeployment
				}(), []string{"someservice", "someservice2", "some-otherservice", "someservice3"}, false),
				Entry("dpuDeployment with circular dependency", func() *dpuservicev1.DPUDeployment {
					dpuDeployment := getMinimalDPUDeployment("my-ns")
					dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
					dpuDeployment.Spec.Services["some-otherservice"] = dpuservicev1.DPUDeploymentServiceConfiguration{
						DependsOn: []dpuservicev1.LocalObjectDependency{
							{
								Name: "someservice",
							},
							{
								Name: "someservice2",
							},
						},
					}
					dpuDeployment.Spec.Services["someservice2"] = dpuservicev1.DPUDeploymentServiceConfiguration{
						DependsOn: []dpuservicev1.LocalObjectDependency{
							{
								Name: "someservice",
							},
							{
								Name: "some-otherservice",
							},
						},
					}
					dpuDeployment.Spec.Services["someservice3"] = dpuservicev1.DPUDeploymentServiceConfiguration{
						DependsOn: []dpuservicev1.LocalObjectDependency{
							{
								Name: "someservice2",
							},
						},
					}
					return dpuDeployment
				}(), nil, true),
				Entry("dpuDeployment with non-existing dependency", func() *dpuservicev1.DPUDeployment {
					dpuDeployment := getMinimalDPUDeployment("my-ns")
					dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
					dpuDeployment.Spec.Services["some-otherservice"] = dpuservicev1.DPUDeploymentServiceConfiguration{
						DependsOn: []dpuservicev1.LocalObjectDependency{
							{
								Name: "someservice",
							},
							{
								Name: "someservice2",
							},
						},
					}
					dpuDeployment.Spec.Services["someservice2"] = dpuservicev1.DPUDeploymentServiceConfiguration{
						DependsOn: []dpuservicev1.LocalObjectDependency{
							{
								Name: "someservice",
							},
							{
								Name: "some-otherservice",
							},
						},
					}
					dpuDeployment.Spec.Services["someservice3"] = dpuservicev1.DPUDeploymentServiceConfiguration{
						DependsOn: []dpuservicev1.LocalObjectDependency{
							{
								Name: "someservice2",
							},
							{
								Name: "some-otherservice",
							},
							{
								Name: "non-existing-service",
							},
						},
					}
					return dpuDeployment
				}(), nil, true),
			)
		})
		Context("selectDPUServiceInterfaceNames", func() {
			DescribeTable("selects interfaces for the service revision being reused",
				func(digest, logicalName string, serviceOwner types.UID, includeOlderCandidate, wantReuse bool) {
					deployment := getMinimalDPUDeployment("ns")
					deployment.UID = types.UID("deployment")
					configuredInterfaces := []dpuservicev1.ServiceInterfaceTemplate{
						{
							Name:    "a-b",
							Network: "nad1",
						},
					}
					service := &dpuservicev1.DPUService{
						ObjectMeta: metav1.ObjectMeta{
							Name: "consumer-current",
							UID:  types.UID("current"),
							OwnerReferences: []metav1.OwnerReference{
								*metav1.NewControllerRef(deployment, dpuservicev1.DPUDeploymentGroupVersionKind),
							},
						},
					}
					const candidateName = "consumer-a-b-ccccc"
					service.Spec.Interfaces = []string{candidateName}
					owners := []metav1.OwnerReference{
						{
							Kind: dpuservicev1.DPUDeploymentGroupVersionKind.Kind,
							UID:  deployment.UID,
						},
					}
					if serviceOwner != "" {
						owners = append(owners, metav1.OwnerReference{
							Kind: dpuservicev1.DPUServiceGroupVersionKind.Kind,
							Name: service.Name,
							UID:  serviceOwner,
						})
					}
					iface := generateDPUServiceInterface(candidateName, client.ObjectKeyFromObject(deployment), owners,
						"consumer", dpuservicev1.ServiceInterfaceTemplate{Name: logicalName, Network: "nad1"}, "service-id", digest, nil)
					existing := &dpuservicev1.DPUServiceInterfaceList{Items: []dpuservicev1.DPUServiceInterface{*iface}}
					if includeOlderCandidate {
						iface.CreationTimestamp = metav1.NewTime(time.Unix(2, 0))
						older := iface.DeepCopy()
						older.Name = "consumer-a-b-bbbbb"
						older.CreationTimestamp = metav1.NewTime(time.Unix(1, 0))
						existing.Items = []dpuservicev1.DPUServiceInterface{*older, *iface}
					}
					names := selectDPUServiceInterfaceNames(
						"consumer", configuredInterfaces, "desired", existing, service, false,
					)
					if wantReuse {
						Expect(names["a-b"]).To(Equal(candidateName))
					} else {
						Expect(names["a-b"]).To(HavePrefix("consumer-a-b-"))
						Expect(names["a-b"]).NotTo(Equal(candidateName))
					}
				},
				Entry("reuses a matching digest owned by the selected service", "desired", "a-b", types.UID("current"), false, true),
				Entry("reuses the newest older interface owned by the selected service", "old", "a-b", types.UID("current"), true, true),
				Entry("rejects a matching digest with the same owner name but different UID", "desired", "a-b", types.UID("previous"), false, false),
				Entry("rejects an older digest owned by another service revision", "old", "a-b", types.UID("previous"), false, false),
				Entry("rejects a different logical name with the same normalized prefix", "desired", "a_b", types.UID("current"), false, false),
				Entry("rejects a saved interface with only its deployment owner", "desired", "a-b", types.UID(""), false, false),
			)
		})
		Context("Should apply node effect", func() {
			type policyCase struct {
				applyNodeEffect *bool
				recorded        *string
				desired         map[string]string
				ongoing         map[string]bool
				expected        bool
				wantError       bool
			}
			DescribeTable("Validate", func(tc policyCase) {
				serviceConfig := &dpuservicev1.DPUServiceConfiguration{
					Spec: dpuservicev1.DPUServiceConfigurationSpec{
						UpgradePolicy: dpuservicev1.UpgradePolicy{
							ApplyNodeEffect: tc.applyNodeEffect,
						},
					},
				}
				var existing *dpuservicev1.DPUService
				if tc.recorded != nil {
					existing = &dpuservicev1.DPUService{
						ObjectMeta: metav1.ObjectMeta{
							Name: "dependant",
						},
					}
					if *tc.recorded != "" {
						existing.Annotations = map[string]string{dpuServiceDependenciesAnnotationKey: *tc.recorded}
					}
				}
				patched := map[string]dpuServiceStatus{}
				for name := range tc.desired {
					patched[name] = dpuServiceStatus{
						disruptive: tc.ongoing[name],
					}
				}
				actual, err := shouldApplyNodeEffect(serviceConfig, existing, tc.desired, patched)
				if tc.wantError {
					Expect(err).To(HaveOccurred())
					return
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(actual).To(Equal(tc.expected))
			},
				Entry("a service with no policy is disruptive", policyCase{
					expected: true,
				}),
				Entry("the service's disruptive policy takes precedence over unchanged dependencies", policyCase{
					applyNodeEffect: ptr.To(true),
					recorded:        ptr.To(`{"a":"a-new"}`),
					desired:         map[string]string{"a": "a-new"},
					expected:        true,
				}),
				Entry("a new non-disruptive service with no dependencies stays non-disruptive", policyCase{
					applyNodeEffect: ptr.To(false),
				}),
				Entry("a new non-disruptive service with non-disruptive dependencies stays non-disruptive", policyCase{
					applyNodeEffect: ptr.To(false),
					desired:         map[string]string{"a": "a-new"},
				}),
				Entry("a new non-disruptive service inherits a disruptive dependency", policyCase{
					applyNodeEffect: ptr.To(false),
					desired:         map[string]string{"a": "a-new"},
					ongoing:         map[string]bool{"a": true},
					expected:        true,
				}),
				Entry("a new non-disruptive service inherits disruption from any dependency", policyCase{
					applyNodeEffect: ptr.To(false),
					desired:         map[string]string{"a": "a-new", "b": "b-new"},
					ongoing:         map[string]bool{"a": false, "b": true},
					expected:        true,
				}),
				Entry("an adopted dependency revision does not propagate an ongoing rollout again", policyCase{
					applyNodeEffect: ptr.To(false),
					recorded:        ptr.To(`{"a":"a-new"}`),
					desired:         map[string]string{"a": "a-new"},
					ongoing:         map[string]bool{"a": true},
				}),
				Entry("a changed dependency revision is detected after its rollout finishes", policyCase{
					applyNodeEffect: ptr.To(false),
					recorded:        ptr.To(`{"a":"a-old"}`),
					desired:         map[string]string{"a": "a-new"},
					expected:        true,
				}),
				Entry("adding an already-applied dependency permits an in-place update", policyCase{
					applyNodeEffect: ptr.To(false),
					recorded:        ptr.To(`{}`),
					desired:         map[string]string{"a": "a-new"},
				}),
				Entry("adding a dependency during its disruptive update requires disruption", policyCase{
					applyNodeEffect: ptr.To(false),
					recorded:        ptr.To(`{}`),
					desired:         map[string]string{"a": "a-new"},
					ongoing:         map[string]bool{"a": true},
					expected:        true,
				}),
				Entry("removing the last dependency does not propagate its rollout", policyCase{
					applyNodeEffect: ptr.To(false),
					recorded:        ptr.To(`{"a":"a-old"}`),
					ongoing:         map[string]bool{"a": true},
				}),
				Entry("removing one dependency does not disrupt an unchanged retained dependency", policyCase{
					applyNodeEffect: ptr.To(false),
					recorded:        ptr.To(`{"a":"a-new","b":"b-old"}`),
					desired:         map[string]string{"a": "a-new"},
					ongoing:         map[string]bool{"a": true},
				}),
				Entry("malformed dependency metadata is rejected", policyCase{
					applyNodeEffect: ptr.To(false),
					recorded:        ptr.To("invalid"),
					desired:         map[string]string{"a": "a-new"},
					wantError:       true,
				}),
				Entry("missing dependency metadata inherits an ongoing disruptive dependency", policyCase{
					applyNodeEffect: ptr.To(false),
					recorded:        ptr.To(""),
					desired:         map[string]string{"a": "a-new"},
					ongoing:         map[string]bool{"a": true},
					expected:        true,
				}),
				Entry("missing dependency metadata permits an in-place update when dependencies are not disruptive", policyCase{
					applyNodeEffect: ptr.To(false),
					recorded:        ptr.To(""),
					desired:         map[string]string{"a": "a-new"},
				}),
			)
		})

		Context("Reconcile DPUServiceInterface with old revisions", func() {
			DescribeTable("Validate",
				func(plannedName string, expectedDisruptive bool, expectedLeftovers []string) {
					dpuDeployment := getMinimalDPUDeployment("my-ns")
					dpuDeployment.Spec.RevisionHistoryLimit = ptr.To[int32](2)
					serviceConfig := getMinimalDPUServiceConfiguration("my-ns")
					// The old revisions are not listed in creation order, which is a, then b, then c.
					creationOrder := map[string]int64{"svc-if1-a": 0, "svc-if1-b": 1, "svc-if1-c": 2}
					names := []string{"svc-if1-c", "svc-if1-a", "svc-if1-b"}
					oldRevisions := make([]client.Object, 0, len(names))
					existingDPUServiceInterfacesMap := map[string]dpuservicev1.DPUServiceInterface{}
					for _, name := range names {
						dpuServiceInterface := &dpuservicev1.DPUServiceInterface{
							ObjectMeta: metav1.ObjectMeta{
								Name:              name,
								Namespace:         "my-ns",
								CreationTimestamp: metav1.NewTime(time.Unix(creationOrder[name], 0)),
							},
						}
						dpuServiceInterface.Spec.Template.Spec.NodeSelector = &metav1.LabelSelector{
							MatchExpressions: []metav1.LabelSelectorRequirement{
								{
									Key:      "version",
									Operator: metav1.LabelSelectorOpIn,
									Values:   []string{name},
								},
							},
						}
						oldRevisions = append(oldRevisions, dpuServiceInterface)
						existingDPUServiceInterfacesMap[name] = *dpuServiceInterface
					}
					newRevision := &dpuservicev1.DPUServiceInterface{
						ObjectMeta: metav1.ObjectMeta{
							Name:      plannedName,
							Namespace: "my-ns",
						},
					}
					currentDPUServiceNodeSelector := &metav1.LabelSelector{
						MatchLabels: map[string]string{"version": "new"},
					}

					_, isDisruptive := reconcileDPUServiceInterfaceWithOldRevisions(newRevision, oldRevisions, dpuDeployment, serviceConfig,
						existingDPUServiceInterfacesMap, currentDPUServiceNodeSelector)

					Expect(isDisruptive).To(Equal(expectedDisruptive))
					// The DPUService refers to the planned name, so it must be kept.
					Expect(newRevision.Name).To(Equal(plannedName))
					Expect(slices.Collect(maps.Keys(existingDPUServiceInterfacesMap))).To(ConsistOf(expectedLeftovers))
					// A new revision selects the nodes of the current DPUService, an in-place update keeps the nodes of
					// the revision it patches.
					if expectedDisruptive {
						Expect(newRevision.Spec.Template.Spec.NodeSelector).To(Equal(currentDPUServiceNodeSelector))
					} else {
						Expect(newRevision.Spec.Template.Spec.NodeSelector.MatchExpressions).To(Equal([]metav1.LabelSelectorRequirement{
							{
								Key:      "version",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{plannedName},
							},
						}))
					}
				},
				Entry("a new name creates a new revision", "svc-if1-new", true, []string{"svc-if1-a", "svc-if1-b"}),
				Entry("the name of the newest old revision patches it in place", "svc-if1-c", false, []string{"svc-if1-a"}),
				Entry("the name of an older revision patches that revision in place and keeps it", "svc-if1-a", false, []string{}),
			)
		})
		Context("Get Aggregated DPUClusterSelector", func() {
			DescribeTable("Validate",
				func(dpuSets []dpuservicev1.DPUSet, expectedSelector *metav1.LabelSelector) {
					dpuDeployment := &dpuservicev1.DPUDeployment{
						Spec: dpuservicev1.DPUDeploymentSpec{
							DPUs: dpuservicev1.DPUs{
								DPUSets:        dpuSets,
								NodeEffect:     provisioningv1.Action{NoEffect: ptr.To(true)},
								DPUSetStrategy: provisioningv1.DPUSetStrategy{Type: provisioningv1.OnDeleteStrategyType},
							},
						},
					}

					result := getAggregatedDPUClusterSelector(dpuDeployment)

					if expectedSelector == nil {
						Expect(result).To(BeNil())
						return
					}

					Expect(result).ToNot(BeNil())
					Expect(result).To(BeComparableTo(expectedSelector))
				},
				Entry("nil DPUSets", nil, nil),
				Entry("empty DPUSets", []dpuservicev1.DPUSet{}, nil),
				Entry("any DPUSet has nil selector",
					[]dpuservicev1.DPUSet{
						{
							NameSuffix: "set1",
							DPUClusterSelector: map[string]string{
								"region": "us-west",
							},
						},
						{
							NameSuffix:         "set2",
							DPUClusterSelector: nil,
						},
					},
					nil,
				),
				Entry("any DPUSet has empty selector",
					[]dpuservicev1.DPUSet{
						{
							NameSuffix: "set1",
							DPUClusterSelector: map[string]string{
								"region": "us-west",
							},
						},
						{
							NameSuffix:         "set2",
							DPUClusterSelector: map[string]string{},
						},
					},
					nil,
				),
				Entry("single DPUSet with multiple labels",
					[]dpuservicev1.DPUSet{
						{
							NameSuffix: "set1",
							DPUClusterSelector: map[string]string{
								"region": "us-west",
								"env":    "prod",
							},
						},
					},
					&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "env",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"prod"},
							},
							{
								Key:      "region",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"us-west"},
							},
						},
					},
				),
				Entry("aggregate values for same key across multiple DPUSets",
					[]dpuservicev1.DPUSet{
						{
							NameSuffix: "set1",
							DPUClusterSelector: map[string]string{
								"region": "us-west",
							},
						},
						{
							NameSuffix: "set2",
							DPUClusterSelector: map[string]string{
								"region": "us-east",
							},
						},
						{
							NameSuffix: "set3",
							DPUClusterSelector: map[string]string{
								"region": "eu-west",
							},
						},
					},
					&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "region",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"eu-west", "us-east", "us-west"},
							},
						},
					},
				),
				Entry("deduplicate values for same key",
					[]dpuservicev1.DPUSet{
						{
							NameSuffix: "set1",
							DPUClusterSelector: map[string]string{
								"region": "us-west",
								"env":    "prod",
							},
						},
						{
							NameSuffix: "set2",
							DPUClusterSelector: map[string]string{
								"region": "us-west", // Duplicate
								"env":    "dev",
							},
						},
					},
					&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "env",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"dev", "prod"},
							},
							{
								Key:      "region",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"us-west"},
							},
						},
					},
				),
				// TODO: This is problematic as it will create objects in clusters where we should potentially don't create, consider
				// a different implementation.
				Entry("create superset with different key combinations",
					[]dpuservicev1.DPUSet{
						{
							NameSuffix: "set1",
							DPUClusterSelector: map[string]string{
								"region": "us-west",
								"env":    "prod",
							},
						},
						{
							NameSuffix: "set2",
							DPUClusterSelector: map[string]string{
								"region": "us-east",
								"env":    "dev",
							},
						},
						{
							NameSuffix: "set3",
							DPUClusterSelector: map[string]string{
								"region": "eu-west",
								"tier":   "frontend",
							},
						},
					},
					&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "env",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"dev", "prod"},
							},
							{
								Key:      "region",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"eu-west", "us-east", "us-west"},
							},
							{
								Key:      "tier",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"frontend"},
							},
						},
					},
				),
			)
			It("produces idempotent results", func() {
				dpuDeployment := &dpuservicev1.DPUDeployment{
					Spec: dpuservicev1.DPUDeploymentSpec{
						DPUs: dpuservicev1.DPUs{
							DPUSets: []dpuservicev1.DPUSet{
								{
									NameSuffix: "set1",
									DPUClusterSelector: map[string]string{
										"region": "us-west",
										"env":    "prod",
										"tier":   "frontend",
									},
								},
								{
									NameSuffix: "set2",
									DPUClusterSelector: map[string]string{
										"region": "us-east",
										"env":    "dev",
									},
								},
								{
									NameSuffix: "set3",
									DPUClusterSelector: map[string]string{
										"region": "eu-west",
										"tier":   "backend",
									},
								},
							},
							NodeEffect:     provisioningv1.Action{NoEffect: ptr.To(true)},
							DPUSetStrategy: provisioningv1.DPUSetStrategy{Type: provisioningv1.OnDeleteStrategyType},
						},
					},
				}

				results := make([]*metav1.LabelSelector, 10)
				for i := 0; i < 10; i++ {
					results[i] = getAggregatedDPUClusterSelector(dpuDeployment)
				}

				for i := 1; i < len(results); i++ {
					// Equal is used instead of BeComparableTo to avoid the issue of the order of the match expressions.
					Expect(results[i]).To(Equal(results[0]), "all iterations should produce the same result")
				}
			})
		})
		Context("When checking getDependencies()", func() {
			It("should return the correct object", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				By("Creating the dependencies")
				bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

				dpuFlavor := getMinimalDPUFlavor(testNS.Name)
				Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				bfb.SetGroupVersionKind(schema.EmptyObjectKind.GroupVersionKind())
				dpuServiceTemplate.SetGroupVersionKind(schema.EmptyObjectKind.GroupVersionKind())

				By("Checking the output of the function")
				deps, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).ToNot(HaveOccurred())
				Expect(deps).To(BeComparableTo(&dpuDeploymentDependencies{
					DPUFlavor: dpuFlavor,
					BFB:       bfb,
					DPUServiceConfigurations: map[string]*dpuservicev1.DPUServiceConfiguration{
						"someservice": dpuServiceConfiguration,
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"someservice": dpuServiceTemplate,
					},
				}))
			})
			It("should return the DPUFlavorTemplate when spec.dpus.flavorTemplate is set", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.Flavor = nil
				dpuDeployment.Spec.DPUs.FlavorTemplate = ptr.To("sometemplate-flavor")
				By("Creating the dependencies")
				bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

				dpuFlavorTemplate := getMinimalDPUFlavorTemplate(testNS.Name)
				Expect(testClient.Create(ctx, dpuFlavorTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavorTemplate)

				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				bfb.SetGroupVersionKind(schema.EmptyObjectKind.GroupVersionKind())
				dpuServiceTemplate.SetGroupVersionKind(schema.EmptyObjectKind.GroupVersionKind())

				By("Checking the output of the function")
				deps, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).ToNot(HaveOccurred())
				Expect(deps.DPUFlavor).To(BeNil())
				Expect(deps).To(BeComparableTo(&dpuDeploymentDependencies{
					DPUFlavorTemplate: dpuFlavorTemplate,
					BFB:               bfb,
					DPUServiceConfigurations: map[string]*dpuservicev1.DPUServiceConfiguration{
						"someservice": dpuServiceConfiguration,
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"someservice": dpuServiceTemplate,
					},
				}))
			})
			It("should error if the DPUFlavorTemplate doesn't exist", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.Flavor = nil
				dpuDeployment.Spec.DPUs.FlavorTemplate = ptr.To("sometemplate-flavor")
				By("Creating the dependencies")
				bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				By("Checking the output of the function")
				_, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).To(HaveOccurred())
				// Assert the failure came from the DPUFlavorTemplate lookup specifically, so this test
				// can't pass via the DPUFlavor branch if the flavor/template selection ever regresses.
				Expect(err).To(MatchError(ContainSubstring("DPUFlavorTemplate")))
			})
			It("should error if a dependency doesn't exist", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				By("Checking the output of the function")
				_, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).To(HaveOccurred())
			})
			It("should error if bfb is not ready", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				By("Creating the dependencies")
				bfb := getMinimalBFB("somebfb", testNS.Name)
				Expect(testClient.Create(ctx, bfb)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

				dpuFlavor := getMinimalDPUFlavor(testNS.Name)
				Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				By("Checking the output of the function")
				_, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).To(HaveOccurred())
			})
			It("should error if a DPUServiceConfiguration doesn't match DPUDeployment service", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				By("Creating the dependencies")
				bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

				dpuFlavor := getMinimalDPUFlavor(testNS.Name)
				Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Spec.DeploymentServiceName = "wrong-service"
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				By("Checking the output of the function")
				_, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).To(HaveOccurred())
			})
			It("should error if a DPUServiceTemplate doesn't match DPUDeployment service", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				By("Creating the dependencies")
				bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

				dpuFlavor := getMinimalDPUFlavor(testNS.Name)
				Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := getMinimalDPUServiceTemplate(testNS.Name)
				dpuServiceTemplate.Spec.DeploymentServiceName = "wrong-service"
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)

				By("Checking the output of the function")
				_, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).To(HaveOccurred())
			})
			It("should error if a DPUServiceTemplate is not ready", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				By("Creating the dependencies")
				bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

				dpuFlavor := getMinimalDPUFlavor(testNS.Name)
				Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := getMinimalDPUServiceTemplate(testNS.Name)
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				By("Checking the output of the function")
				_, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).To(HaveOccurred())
			})
			It("should return the correct object when using BlueFieldSoftware", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BlueFieldSoftware = ptr.To("somebfs")

				By("Creating the dependencies")
				bfs := createMinimalBlueFieldSoftwareWithStatus("somebfs", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfs)

				dpuFlavor := getMinimalDPUFlavor(testNS.Name)
				Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				bfs.SetGroupVersionKind(schema.EmptyObjectKind.GroupVersionKind())
				dpuServiceTemplate.SetGroupVersionKind(schema.EmptyObjectKind.GroupVersionKind())

				By("Checking the output of the function")
				deps, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).ToNot(HaveOccurred())
				Expect(deps).To(BeComparableTo(&dpuDeploymentDependencies{
					DPUFlavor:         dpuFlavor,
					BlueFieldSoftware: bfs,
					DPUServiceConfigurations: map[string]*dpuservicev1.DPUServiceConfiguration{
						"someservice": dpuServiceConfiguration,
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"someservice": dpuServiceTemplate,
					},
				}))
			})
			It("should error if blueFieldSoftware doesn't exist", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BlueFieldSoftware = ptr.To("somebfs")

				By("Checking the output of the function")
				_, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).To(HaveOccurred())
			})
			It("should error if blueFieldSoftware is not ready", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BlueFieldSoftware = ptr.To("somebfs")

				By("Creating the dependencies")
				bfs := getMinimalBlueFieldSoftware("somebfs", testNS.Name)
				Expect(testClient.Create(ctx, bfs)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfs)

				dpuFlavor := getMinimalDPUFlavor(testNS.Name)
				Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				By("Checking the output of the function")
				_, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).To(HaveOccurred())
			})
		})
		Context("When checking updateDependencies()", func() {
			var (
				dpuDeployment                *dpuservicev1.DPUDeployment
				bfb                          *provisioningv1.BFB
				extraBFB                     *provisioningv1.BFB
				bfs                          *provisioningv1.BlueFieldSoftware
				extraBfs                     *provisioningv1.BlueFieldSoftware
				dpuFlavor                    *provisioningv1.DPUFlavor
				extraDPUFlavor               *provisioningv1.DPUFlavor
				dpuServiceConfiguration      *dpuservicev1.DPUServiceConfiguration
				extraDPUServiceConfiguration *dpuservicev1.DPUServiceConfiguration
				dpuServiceTemplate           *dpuservicev1.DPUServiceTemplate
				extraDPUServiceTemplate      *dpuservicev1.DPUServiceTemplate
				objGVK                       map[client.Object]schema.GroupVersionKind
			)
			BeforeEach(func() {
				dpuDeployment = getMinimalDPUDeployment(testNS.Name)
				By("Creating the dependencies")
				bfb = createMinimalBFBWithStatus("somebfb", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

				extraBFB = createMinimalBFBWithStatus("extra-bfb", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, extraBFB)

				bfs = createMinimalBlueFieldSoftwareWithStatus("somebfs", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfs)

				extraBfs = createMinimalBlueFieldSoftwareWithStatus("extra-bfs", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, extraBfs)

				dpuFlavor = getMinimalDPUFlavor(testNS.Name)
				Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

				extraDPUFlavor = getMinimalDPUFlavor(testNS.Name)
				extraDPUFlavor.Name = "extra-dpuflavor"
				Expect(testClient.Create(ctx, extraDPUFlavor)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, extraDPUFlavor)

				dpuServiceConfiguration = getMinimalDPUServiceConfiguration(testNS.Name)
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				extraDPUServiceConfiguration = getMinimalDPUServiceConfiguration(testNS.Name)
				extraDPUServiceConfiguration.Name = "extra-dpuserviceconfiguration"
				Expect(testClient.Create(ctx, extraDPUServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, extraDPUServiceConfiguration)

				dpuServiceTemplate = createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				extraDPUServiceTemplate = getMinimalDPUServiceTemplate(testNS.Name)
				extraDPUServiceTemplate.Name = "extra-dpuservicetemplate"
				Expect(testClient.Create(ctx, extraDPUServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, extraDPUServiceTemplate)
				patchDPUServiceTemplateWithStatus(extraDPUServiceTemplate)

				objGVK = map[client.Object]schema.GroupVersionKind{
					bfb:                          provisioningv1.BFBGroupVersionKind,
					extraBFB:                     provisioningv1.BFBGroupVersionKind,
					bfs:                          provisioningv1.BlueFieldGroupVersionKind,
					extraBfs:                     provisioningv1.BlueFieldGroupVersionKind,
					dpuFlavor:                    provisioningv1.DPUFlavorGroupVersionKind,
					extraDPUFlavor:               provisioningv1.DPUFlavorGroupVersionKind,
					dpuServiceConfiguration:      dpuservicev1.DPUServiceConfigurationGroupVersionKind,
					extraDPUServiceConfiguration: dpuservicev1.DPUServiceConfigurationGroupVersionKind,
					dpuServiceTemplate:           dpuservicev1.DPUServiceTemplateGroupVersionKind,
					extraDPUServiceTemplate:      dpuservicev1.DPUServiceTemplateGroupVersionKind,
				}
				DeferCleanup(func() {
					By("Cleaning up the finalizers so that objects can be deleted")
					for obj := range objGVK {
						Expect(testClient.Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":[]}}`)))).To(Succeed())
					}
				})
			})
			It("should mark only the current dependencies (using BFB)", func() {
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")

				By("Constructing the dependencies object")
				deps, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).ToNot(HaveOccurred())

				By("Updating the dependencies")
				Expect(updateDependencies(ctx, testClient, dpuDeployment, deps)).To(Succeed())

				By("Checking the current dependencies after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(bfb),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).To(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).To(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}

				By("Checking the rest of the objects after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(extraBFB),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(extraDPUFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(extraDPUServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(extraDPUServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).ToNot(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).ToNot(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}
			})
			It("should mark the DPUFlavorTemplate and not the unused DPUFlavor (using FlavorTemplate)", func() {
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.Flavor = nil
				dpuDeployment.Spec.DPUs.FlavorTemplate = ptr.To("sometemplate-flavor")

				By("Creating the DPUFlavorTemplate dependency")
				dpuFlavorTemplate := getMinimalDPUFlavorTemplate(testNS.Name)
				Expect(testClient.Create(ctx, dpuFlavorTemplate)).To(Succeed())
				// DeferCleanup is LIFO: register CleanupAndWait first so the finalizer removal below
				// runs before it, otherwise the delete blocks on the finalizer this test adds.
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavorTemplate)
				DeferCleanup(func() {
					Expect(testClient.Patch(ctx, dpuFlavorTemplate, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":[]}}`)))).To(Succeed())
				})

				By("Constructing the dependencies object")
				deps, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).ToNot(HaveOccurred())

				By("Updating the dependencies")
				Expect(updateDependencies(ctx, testClient, dpuDeployment, deps)).To(Succeed())

				By("Checking the DPUFlavorTemplate is marked")
				gotTemplate := &provisioningv1.DPUFlavorTemplate{}
				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuFlavorTemplate), gotTemplate)).To(Succeed())
				Expect(gotTemplate.GetFinalizers()).To(ContainElement(dpuservicev1.DPUDeploymentFinalizer))
				Expect(gotTemplate.GetLabels()).To(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue))

				By("Checking the unused DPUFlavor is not marked")
				gotFlavor := &provisioningv1.DPUFlavor{}
				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuFlavor), gotFlavor)).To(Succeed())
				Expect(gotFlavor.GetFinalizers()).ToNot(ContainElement(dpuservicev1.DPUDeploymentFinalizer))
				Expect(gotFlavor.GetLabels()).ToNot(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue))
			})
			It("should clean only the stale dependencies (using BFB)", func() {
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")

				By("Constructing the dependencies object")
				deps, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).ToNot(HaveOccurred())

				By("Updating the dependencies")
				Expect(updateDependencies(ctx, testClient, dpuDeployment, deps)).To(Succeed())

				By("Checking the current dependencies after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(bfb),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).To(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).To(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}

				By("Checking the rest of the objects after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(extraBFB),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(extraDPUFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(extraDPUServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(extraDPUServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).ToNot(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).ToNot(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}
				By("Updating the DPUDeployment deps")
				svc := dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      extraDPUServiceTemplate.Name,
					ServiceConfiguration: extraDPUServiceConfiguration.Name,
				}
				dpuDeployment.Spec.Services["someservice"] = svc
				dpuDeployment.Spec.DPUs.BFB = &extraBFB.Name
				dpuDeployment.Spec.DPUs.Flavor = &extraDPUFlavor.Name

				By("Constructing the dependencies object")
				deps, err = getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).ToNot(HaveOccurred())

				By("Updating the dependencies")
				Expect(updateDependencies(ctx, testClient, dpuDeployment, deps)).To(Succeed())

				By("Checking the current dependencies after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(extraBFB),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(extraDPUFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(extraDPUServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(extraDPUServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).To(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).To(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}

				By("Checking the rest of the objects after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(bfb),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).ToNot(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).ToNot(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}
			})
			It("should be able to mark and clean stale dependencies that other controller have applied finalizers and labels to (using BFB)", func() {
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")

				By("Service side applying the dependencies with finalizers and labels")
				for obj, gvk := range objGVK {
					obj.SetFinalizers([]string{"test.io/some-finalizer"})
					obj.SetLabels(map[string]string{"some": "label"})
					obj.GetObjectKind().SetGroupVersionKind(gvk)
					obj.SetManagedFields(nil)
					Expect(testClient.Patch(ctx, obj, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				By("Constructing the dependencies object")
				deps, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).ToNot(HaveOccurred())

				By("Updating the dependencies")
				Expect(updateDependencies(ctx, testClient, dpuDeployment, deps)).To(Succeed())

				By("Checking the current dependencies after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(bfb),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).To(ContainElements(dpuservicev1.DPUDeploymentFinalizer, "test.io/some-finalizer"), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).To(And(
						HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue),
						HaveKeyWithValue("some", "label"),
					), fmt.Sprintf("%T", obj))
				}

				By("Checking the rest of the objects after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(extraBFB),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(extraDPUFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(extraDPUServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(extraDPUServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).ToNot(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).To(ContainElement("test.io/some-finalizer"), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).ToNot(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).To(HaveKeyWithValue("some", "label"), fmt.Sprintf("%T", obj))
				}

				By("Service side applying the dependencies again with finalizers and labels")
				for obj, gvk := range objGVK {
					Expect(testClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
					controllerutil.AddFinalizer(obj, "test.io/some-finalizer")
					labels := obj.GetLabels()
					labels["some"] = "label"
					obj.SetLabels(labels)
					obj.GetObjectKind().SetGroupVersionKind(gvk)
					obj.SetManagedFields(nil)
					Expect(testClient.Patch(ctx, obj, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				By("Updating the DPUDeployment deps")
				svc := dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      extraDPUServiceTemplate.Name,
					ServiceConfiguration: extraDPUServiceConfiguration.Name,
				}
				dpuDeployment.Spec.Services["someservice"] = svc
				dpuDeployment.Spec.DPUs.BFB = &extraBFB.Name
				dpuDeployment.Spec.DPUs.Flavor = &extraDPUFlavor.Name

				By("Constructing the dependencies object")
				deps, err = getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).ToNot(HaveOccurred())

				By("Updating the dependencies")
				Expect(updateDependencies(ctx, testClient, dpuDeployment, deps)).To(Succeed())

				By("Checking the current dependencies after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(extraBFB),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(extraDPUFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(extraDPUServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(extraDPUServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).To(ContainElements(dpuservicev1.DPUDeploymentFinalizer, "test.io/some-finalizer"), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).To(And(
						HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue),
						HaveKeyWithValue("some", "label"),
					), fmt.Sprintf("%T", obj))
				}

				By("Checking the rest of the objects after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BFB{}:                   client.ObjectKeyFromObject(bfb),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).ToNot(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).To(ContainElement("test.io/some-finalizer"), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).ToNot(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).To(HaveKeyWithValue("some", "label"), fmt.Sprintf("%T", obj))
				}
			})
			It("should mark only the current dependencies (using BlueFieldSoftware)", func() {
				dpuDeployment = getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BlueFieldSoftware = ptr.To("somebfs")

				By("Constructing the dependencies object")
				deps, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).ToNot(HaveOccurred())

				By("Updating the dependencies")
				Expect(updateDependencies(ctx, testClient, dpuDeployment, deps)).To(Succeed())

				By("Checking the current dependencies after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BlueFieldSoftware{}:     client.ObjectKeyFromObject(bfs),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).To(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).To(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}

				By("Checking the rest of the objects after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BlueFieldSoftware{}:     client.ObjectKeyFromObject(extraBfs),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(extraDPUFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(extraDPUServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(extraDPUServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).ToNot(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).ToNot(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}
			})
			It("should clean only the stale dependencies (using BlueFieldSoftware)", func() {
				dpuDeployment = getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BlueFieldSoftware = ptr.To("somebfs")

				By("Constructing the dependencies object")
				deps, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).ToNot(HaveOccurred())

				By("Updating the dependencies")
				Expect(updateDependencies(ctx, testClient, dpuDeployment, deps)).To(Succeed())

				By("Checking the current dependencies after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BlueFieldSoftware{}:     client.ObjectKeyFromObject(bfs),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).To(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).To(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}

				By("Checking the rest of the objects after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BlueFieldSoftware{}:     client.ObjectKeyFromObject(extraBfs),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(extraDPUFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(extraDPUServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(extraDPUServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).ToNot(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).ToNot(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}

				By("Updating the DPUDeployment deps")
				svc := dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      extraDPUServiceTemplate.Name,
					ServiceConfiguration: extraDPUServiceConfiguration.Name,
				}
				dpuDeployment.Spec.Services["someservice"] = svc
				dpuDeployment.Spec.DPUs.BlueFieldSoftware = &extraBfs.Name
				dpuDeployment.Spec.DPUs.Flavor = &extraDPUFlavor.Name

				By("Constructing the dependencies object")
				deps, err = getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).ToNot(HaveOccurred())

				By("Updating the dependencies")
				Expect(updateDependencies(ctx, testClient, dpuDeployment, deps)).To(Succeed())

				By("Checking the current dependencies after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BlueFieldSoftware{}:     client.ObjectKeyFromObject(extraBfs),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(extraDPUFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(extraDPUServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(extraDPUServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).To(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).To(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}

				By("Checking the rest of the objects after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BlueFieldSoftware{}:     client.ObjectKeyFromObject(bfs),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).ToNot(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).ToNot(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
				}
			})
			It("should be able to mark and clean stale dependencies that other controller have applied finalizers and labels to (using BlueFieldSoftware)", func() {
				dpuDeployment = getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BlueFieldSoftware = ptr.To("somebfs")

				By("Service side applying the dependencies with finalizers and labels")
				for obj, gvk := range objGVK {
					obj.SetFinalizers([]string{"test.io/some-finalizer"})
					obj.SetLabels(map[string]string{"some": "label"})
					obj.GetObjectKind().SetGroupVersionKind(gvk)
					obj.SetManagedFields(nil)
					Expect(testClient.Patch(ctx, obj, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				By("Constructing the dependencies object")
				deps, err := getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).ToNot(HaveOccurred())

				By("Updating the dependencies")
				Expect(updateDependencies(ctx, testClient, dpuDeployment, deps)).To(Succeed())

				By("Checking the current dependencies after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BlueFieldSoftware{}:     client.ObjectKeyFromObject(bfs),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).To(ContainElements(dpuservicev1.DPUDeploymentFinalizer, "test.io/some-finalizer"), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).To(And(
						HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue),
						HaveKeyWithValue("some", "label"),
					), fmt.Sprintf("%T", obj))
				}

				By("Checking the rest of the objects after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BlueFieldSoftware{}:     client.ObjectKeyFromObject(extraBfs),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(extraDPUFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(extraDPUServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(extraDPUServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).ToNot(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).To(ContainElement("test.io/some-finalizer"), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).ToNot(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).To(HaveKeyWithValue("some", "label"), fmt.Sprintf("%T", obj))
				}

				By("Service side applying the dependencies again with finalizers and labels")
				for obj, gvk := range objGVK {
					Expect(testClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
					controllerutil.AddFinalizer(obj, "test.io/some-finalizer")
					labels := obj.GetLabels()
					labels["some"] = "label"
					obj.SetLabels(labels)
					obj.GetObjectKind().SetGroupVersionKind(gvk)
					obj.SetManagedFields(nil)
					Expect(testClient.Patch(ctx, obj, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				By("Updating the DPUDeployment deps")
				svc := dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      extraDPUServiceTemplate.Name,
					ServiceConfiguration: extraDPUServiceConfiguration.Name,
				}
				dpuDeployment.Spec.Services["someservice"] = svc
				dpuDeployment.Spec.DPUs.BlueFieldSoftware = &extraBfs.Name
				dpuDeployment.Spec.DPUs.Flavor = &extraDPUFlavor.Name

				By("Constructing the dependencies object")
				deps, err = getDependencies(ctx, testClient, dpuDeployment)
				Expect(err).ToNot(HaveOccurred())

				By("Updating the dependencies")
				Expect(updateDependencies(ctx, testClient, dpuDeployment, deps)).To(Succeed())

				By("Checking the current dependencies after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BlueFieldSoftware{}:     client.ObjectKeyFromObject(extraBfs),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(extraDPUFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(extraDPUServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(extraDPUServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).To(ContainElements(dpuservicev1.DPUDeploymentFinalizer, "test.io/some-finalizer"), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).To(And(
						HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue),
						HaveKeyWithValue("some", "label"),
					), fmt.Sprintf("%T", obj))
				}

				By("Checking the rest of the objects after update")
				for obj, key := range map[client.Object]client.ObjectKey{
					&provisioningv1.BlueFieldSoftware{}:     client.ObjectKeyFromObject(bfs),
					&provisioningv1.DPUFlavor{}:             client.ObjectKeyFromObject(dpuFlavor),
					&dpuservicev1.DPUServiceConfiguration{}: client.ObjectKeyFromObject(dpuServiceConfiguration),
					&dpuservicev1.DPUServiceTemplate{}:      client.ObjectKeyFromObject(dpuServiceTemplate),
				} {
					Expect(testClient.Get(ctx, key, obj)).To(Succeed(), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).ToNot(ContainElement(dpuservicev1.DPUDeploymentFinalizer), fmt.Sprintf("%T", obj))
					Expect(obj.GetFinalizers()).To(ContainElement("test.io/some-finalizer"), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).ToNot(HaveKeyWithValue(dpuDeployment.GetDependentLabelKey(), dpuservicev1.DependentDPUDeploymentLabelValue), fmt.Sprintf("%T", obj))
					Expect(obj.GetLabels()).To(HaveKeyWithValue("some", "label"), fmt.Sprintf("%T", obj))
				}
			})
		})
		Context("When checking reconcileDPUSets()", func() {
			var (
				initialDPUSetSettings        []dpuservicev1.DPUSet
				expectedDPUSetSpecs          []provisioningv1.DPUSetSpec
				initialServiceChainsSettings *dpuservicev1.ServiceChains
				bfb                          *provisioningv1.BFB
				dpuFlavor                    *provisioningv1.DPUFlavor
			)
			BeforeEach(func() {
				dpuFlavor = getMinimalDPUFlavor(testNS.Name)
				initialDPUSetSettings = []dpuservicev1.DPUSet{
					{
						NameSuffix: "dpuset1",
						DPUNodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"nodekey1": "nodevalue1",
							},
						},
						DPUDeviceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"dpukey1": "dpuvalue1",
							},
						},
						DPUAnnotations: map[string]string{
							"annotationkey1": "annotationvalue1",
						},
					},
					{
						NameSuffix: "dpuset2",
						DPUNodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"nodekey2": "nodevalue2",
							},
						},
						DPUDeviceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"dpukey2": "dpuvalue2",
							},
						},
						DPUAnnotations: map[string]string{
							"annotationkey2": "annotationvalue2",
						},
						DPUClusterSelector: map[string]string{
							"clusterkey1": "clustervalue1",
						},
					},
				}

				expectedDPUSetSpecs = []provisioningv1.DPUSetSpec{
					{
						Strategy: provisioningv1.DPUSetStrategy{
							Type: provisioningv1.RollingUpdateStrategyType,
						},
						DPUNodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"nodekey1": "nodevalue1",
							},
						},
						DPUDeviceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"dpukey1": "dpuvalue1",
							},
						},
						DPUTemplate: provisioningv1.DPUTemplate{
							Annotations: map[string]string{
								"annotationkey1": "annotationvalue1",
							},
							Spec: provisioningv1.DPUTemplateSpec{
								BFB: &provisioningv1.BFBReference{
									Name: "somebfb",
								},
								DPUFlavor: ptr.To("someflavor"),
								NodeEffect: provisioningv1.NodeEffect{
									Action: provisioningv1.Action{
										Drain: ptr.To(true),
										Force: ptr.To(false),
									},
								},
							},
						},
					},
					{
						Strategy: provisioningv1.DPUSetStrategy{
							Type: provisioningv1.RollingUpdateStrategyType,
						},
						DPUNodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"nodekey2": "nodevalue2",
							},
						},
						DPUDeviceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"dpukey2": "dpuvalue2",
							},
						},
						DPUTemplate: provisioningv1.DPUTemplate{
							Annotations: map[string]string{
								"annotationkey2": "annotationvalue2",
							},
							Spec: provisioningv1.DPUTemplateSpec{
								BFB: &provisioningv1.BFBReference{
									Name: "somebfb",
								},
								DPUFlavor: ptr.To("someflavor"),
								NodeEffect: provisioningv1.NodeEffect{
									Action: provisioningv1.Action{
										Drain: ptr.To(true),
										Force: ptr.To(false),
									},
								},
								Cluster: &provisioningv1.ClusterSpec{
									Selector: &metav1.LabelSelector{
										MatchLabels: map[string]string{
											"clusterkey1": "clustervalue1",
										},
									},
								},
							},
						},
					},
				}
				initialServiceChainsSettings = &dpuservicev1.ServiceChains{
					UpgradePolicy: dpuservicev1.UpgradePolicy{
						ApplyNodeEffect: ptr.To(false),
					},
					Switches: []dpuservicev1.DPUDeploymentSwitch{
						{
							Ports: []dpuservicev1.DPUDeploymentPort{
								{
									Service: &dpuservicev1.DPUDeploymentService{
										InterfaceName: "someinterface",
										Name:          "someservice",
									},
								},
							},
						},
					},
				}

				By("Creating the dependencies")
				bfb = createMinimalBFBWithStatus("somebfb", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

				Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Spec.UpgradePolicy = dpuservicev1.UpgradePolicy{ApplyNodeEffect: ptr.To(false)}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				DeferCleanup(cleanDPUDeploymentDerivatives, testNS.Name)
			})
			It("should create the correct DPUSets", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = initialDPUSetSettings
				dpuDeployment.Spec.DPUs.SecureBoot = ptr.To(true)
				dpuDeployment.Spec.DPUs.AstraEnabled = ptr.To(true)
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("retrieving the DPUServiceChain and DPUService")
				var dpuServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					dpuServiceChainList := getDPUServiceChainList()
					g.Expect(dpuServiceChainList.Items).To(HaveLen(1))
					dpuServiceChain = &dpuServiceChainList.Items[0]
					g.Expect(dpuServiceChain).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				var dpuService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					dpuService = &dpuServiceList.Items[0]
					g.Expect(dpuService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				for i := range expectedDPUSetSpecs {
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						"svc.dpu.nvidia.com/dpuservicechain-version":        dpuServiceChain.Name,
						"svc.dpu.nvidia.com/dpuservice-someservice-version": dpuService.Name,
						dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuServiceChain.Name),
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuService.Name),
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.SecureBoot = ptr.To(true)
					expectedDPUSetSpecs[i].DPUTemplate.Spec.AstraEnabled = ptr.To(true)
				}

				By("checking that correct DPUSets are created")
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					By("checking the object metadata")
					for _, dpuSet := range gotDPUSetList.Items {
						g.Expect(dpuSet.Labels).To(HaveLen(1))
						g.Expect(dpuSet.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuSet.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						specs = append(specs, dpuSet.Spec)
					}
					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should set DPUFlavorTemplate on the generated DPUSets when spec.dpus.flavorTemplate is used", func() {
				By("Creating the DPUFlavorTemplate dependency")
				dpuFlavorTemplate := getMinimalDPUFlavorTemplate(testNS.Name)
				Expect(testClient.Create(ctx, dpuFlavorTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavorTemplate)

				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.Flavor = nil
				dpuDeployment.Spec.DPUs.FlavorTemplate = &dpuFlavorTemplate.Name
				dpuDeployment.Spec.DPUs.DPUSets = initialDPUSetSettings
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("retrieving the DPUServiceChain and DPUService")
				var dpuServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					dpuServiceChainList := getDPUServiceChainList()
					g.Expect(dpuServiceChainList.Items).To(HaveLen(1))
					dpuServiceChain = &dpuServiceChainList.Items[0]
					g.Expect(dpuServiceChain).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				var dpuService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					dpuService = &dpuServiceList.Items[0]
					g.Expect(dpuService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("expecting the generated DPUSets to reference the DPUFlavorTemplate instead of a DPUFlavor")
				for i := range expectedDPUSetSpecs {
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						"svc.dpu.nvidia.com/dpuservicechain-version":        dpuServiceChain.Name,
						"svc.dpu.nvidia.com/dpuservice-someservice-version": dpuService.Name,
						dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuServiceChain.Name),
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuService.Name),
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.DPUFlavor = nil
					expectedDPUSetSpecs[i].DPUTemplate.Spec.DPUFlavorTemplate = &dpuFlavorTemplate.Name
				}

				By("checking that correct DPUSets are created")
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						specs = append(specs, dpuSet.Spec)
					}
					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should update the existing DPUSets when switching from flavorTemplate to flavor in the DPUDeployment", func() {
				By("Creating the DPUFlavorTemplate dependency")
				dpuFlavorTemplate := getMinimalDPUFlavorTemplate(testNS.Name)
				Expect(testClient.Create(ctx, dpuFlavorTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavorTemplate)

				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.Flavor = nil
				dpuDeployment.Spec.DPUs.FlavorTemplate = ptr.To(dpuFlavorTemplate.Name)
				dpuDeployment.Spec.DPUs.DPUSets = initialDPUSetSettings
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)

				By("retrieving the DPUServiceChain and DPUService")
				var dpuServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					dpuServiceChainList := getDPUServiceChainList()
					g.Expect(dpuServiceChainList.Items).To(HaveLen(1))
					dpuServiceChain = &dpuServiceChainList.Items[0]
					g.Expect(dpuServiceChain).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				var dpuService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					dpuService = &dpuServiceList.Items[0]
					g.Expect(dpuService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				for i := range expectedDPUSetSpecs {
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						"svc.dpu.nvidia.com/dpuservicechain-version":        dpuServiceChain.Name,
						"svc.dpu.nvidia.com/dpuservice-someservice-version": dpuService.Name,
						dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuServiceChain.Name),
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuService.Name),
					}
				}

				By("waiting for the initial DPUSets to reference the DPUFlavorTemplate")
				for i := range expectedDPUSetSpecs {
					expectedDPUSetSpecs[i].DPUTemplate.Spec.DPUFlavor = nil
					expectedDPUSetSpecs[i].DPUTemplate.Spec.DPUFlavorTemplate = ptr.To(dpuFlavorTemplate.Name)
				}
				firstDPUSetUIDs := make([]types.UID, 0, 2)
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					firstDPUSetUIDs = firstDPUSetUIDs[:0]
					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						firstDPUSetUIDs = append(firstDPUSetUIDs, dpuSet.UID)
						specs = append(specs, dpuSet.Spec)
					}
					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("switching the DPUDeployment from flavorTemplate to flavor")
				dpuDeployment.Spec.DPUs.FlavorTemplate = nil
				dpuDeployment.Spec.DPUs.Flavor = ptr.To(dpuFlavor.Name)
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner(DPUDeploymentControllerName))).To(Succeed())

				By("checking that the existing DPUSets are updated to reference the DPUFlavor")
				for i := range expectedDPUSetSpecs {
					expectedDPUSetSpecs[i].DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor.Name)
					expectedDPUSetSpecs[i].DPUTemplate.Spec.DPUFlavorTemplate = nil
				}
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						// Validate that the same object is updated in place rather than recreated.
						g.Expect(firstDPUSetUIDs).To(ContainElement(dpuSet.UID))
						specs = append(specs, dpuSet.Spec)
					}
					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should propagate BlueFieldSoftware to the generated DPUSets", func() {
				bfs := createMinimalBlueFieldSoftwareWithStatus("somebfs", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfs)

				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BlueFieldSoftware = ptr.To("somebfs")
				dpuDeployment.Spec.DPUs.DPUSets = initialDPUSetSettings
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("retrieving the DPUServiceChain and DPUService")
				var dpuServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					dpuServiceChainList := getDPUServiceChainList()
					g.Expect(dpuServiceChainList.Items).To(HaveLen(1))
					dpuServiceChain = &dpuServiceChainList.Items[0]
				}).WithTimeout(30 * time.Second).Should(Succeed())

				var dpuService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					dpuService = &dpuServiceList.Items[0]
				}).WithTimeout(30 * time.Second).Should(Succeed())

				expectedSpecs := []provisioningv1.DPUSetSpec{
					{
						Strategy: provisioningv1.DPUSetStrategy{Type: provisioningv1.RollingUpdateStrategyType},
						DPUNodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"nodekey1": "nodevalue1"},
						},
						DPUDeviceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"dpukey1": "dpuvalue1"},
						},
						DPUTemplate: provisioningv1.DPUTemplate{
							Annotations: map[string]string{"annotationkey1": "annotationvalue1"},
							Spec: provisioningv1.DPUTemplateSpec{
								BlueFieldSoftware: &provisioningv1.BlueFieldSoftwareReference{Name: "somebfs"},
								DPUFlavor:         ptr.To("someflavor"),
								NodeEffect: provisioningv1.NodeEffect{
									Action: provisioningv1.Action{Drain: ptr.To(true), Force: ptr.To(false)},
									UpgradePolicy: provisioningv1.UpgradePolicy{
										NodeMaintenanceAdditionalRequestors: []string{
											fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuServiceChain.Name),
											fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuService.Name),
										},
									},
								},
								Cluster: &provisioningv1.ClusterSpec{
									NodeLabels: map[string]string{
										"svc.dpu.nvidia.com/dpuservicechain-version":        dpuServiceChain.Name,
										"svc.dpu.nvidia.com/dpuservice-someservice-version": dpuService.Name,
										dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
									},
								},
							},
						},
					},
					{
						Strategy: provisioningv1.DPUSetStrategy{Type: provisioningv1.RollingUpdateStrategyType},
						DPUNodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"nodekey2": "nodevalue2"},
						},
						DPUDeviceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{"dpukey2": "dpuvalue2"},
						},
						DPUTemplate: provisioningv1.DPUTemplate{
							Annotations: map[string]string{"annotationkey2": "annotationvalue2"},
							Spec: provisioningv1.DPUTemplateSpec{
								BlueFieldSoftware: &provisioningv1.BlueFieldSoftwareReference{Name: "somebfs"},
								DPUFlavor:         ptr.To("someflavor"),
								NodeEffect: provisioningv1.NodeEffect{
									Action: provisioningv1.Action{Drain: ptr.To(true), Force: ptr.To(false)},
									UpgradePolicy: provisioningv1.UpgradePolicy{
										NodeMaintenanceAdditionalRequestors: []string{
											fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuServiceChain.Name),
											fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuService.Name),
										},
									},
								},
								Cluster: &provisioningv1.ClusterSpec{
									NodeLabels: map[string]string{
										"svc.dpu.nvidia.com/dpuservicechain-version":        dpuServiceChain.Name,
										"svc.dpu.nvidia.com/dpuservice-someservice-version": dpuService.Name,
										dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
									},
									Selector: &metav1.LabelSelector{
										MatchLabels: map[string]string{"clusterkey1": "clustervalue1"},
									},
								},
							},
						},
					},
				}

				By("checking that correct DPUSets are created")
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					By("checking the object metadata")
					for _, dpuSet := range gotDPUSetList.Items {
						g.Expect(dpuSet.Labels).To(HaveLen(1))
						g.Expect(dpuSet.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuSet.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						specs = append(specs, dpuSet.Spec)
					}
					g.Expect(specs).To(ConsistOf(expectedSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should not add DPUServiceChain requestor to NodeMaintenanceAdditionalRequestors when annotation is set", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = initialDPUSetSettings
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				dpuDeployment.Annotations = map[string]string{
					skipDPUServiceChainRequestorAnnotationKey: "",
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("retrieving the DPUServiceChain and DPUService")
				var dpuServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					dpuServiceChainList := getDPUServiceChainList()
					g.Expect(dpuServiceChainList.Items).To(HaveLen(1))
					dpuServiceChain = &dpuServiceChainList.Items[0]
					g.Expect(dpuServiceChain).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				var dpuService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					dpuService = &dpuServiceList.Items[0]
					g.Expect(dpuService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				for i := range expectedDPUSetSpecs {
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						"svc.dpu.nvidia.com/dpuservicechain-version":        dpuServiceChain.Name,
						"svc.dpu.nvidia.com/dpuservice-someservice-version": dpuService.Name,
						dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
					}
					// Only the DPUService requestor should be present; the DPUServiceChain requestor is skipped
					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuService.Name),
					}
				}

				By("checking that correct DPUSets are created without the DPUServiceChain requestor")
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					By("checking the specs")
					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						specs = append(specs, dpuSet.Spec)
					}
					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should update the existing DPUSets on update of the .spec.dpus in the DPUDeployment", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = initialDPUSetSettings
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)

				By("retrieving the DPUServiceChain and DPUService")
				var dpuServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					dpuServiceChainList := getDPUServiceChainList()
					g.Expect(dpuServiceChainList.Items).To(HaveLen(1))
					dpuServiceChain = &dpuServiceChainList.Items[0]
					g.Expect(dpuServiceChain).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				var gotDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					gotDPUService = &dpuServiceList.Items[0]
					g.Expect(gotDPUService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				for i := range expectedDPUSetSpecs {
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						"svc.dpu.nvidia.com/dpuservicechain-version":        dpuServiceChain.Name,
						"svc.dpu.nvidia.com/dpuservice-someservice-version": gotDPUService.Name,
						dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuServiceChain.Name),
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUService.Name),
					}
				}

				By("waiting for the initial DPUSets to be applied")
				firstDPUSetUIDs := make([]types.UID, 0, 2)
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))
					for _, dpuSet := range gotDPUSetList.Items {
						firstDPUSetUIDs = append(firstDPUSetUIDs, dpuSet.UID)
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUDeployment object and checking the outcome")
				dpuDeployment.Spec.DPUs.DPUSets[1].DPUAnnotations["newkey"] = "newvalue"
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner(DPUDeploymentControllerName))).To(Succeed())
				By("checking that correct DPUSets are created")
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					By("checking the object metadata")
					for _, dpuSet := range gotDPUSetList.Items {
						g.Expect(dpuSet.Labels).To(HaveLen(1))
						g.Expect(dpuSet.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						// Validate that the same object is updated
						g.Expect(firstDPUSetUIDs).To(ContainElement(dpuSet.UID))

						g.Expect(dpuSet.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						specs = append(specs, dpuSet.Spec)
					}
					expectedDPUSetSpecs[1].DPUTemplate.Annotations["newkey"] = "newvalue"
					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should update the DPUSets on changing the .spec.dpus.nodeEffect in the DPUDeployment", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = initialDPUSetSettings
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)

				By("retrieving the DPUServiceChain and DPUService")
				var dpuServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					dpuServiceChainList := getDPUServiceChainList()
					g.Expect(dpuServiceChainList.Items).To(HaveLen(1))
					dpuServiceChain = &dpuServiceChainList.Items[0]
					g.Expect(dpuServiceChain).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				var gotDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					gotDPUService = &dpuServiceList.Items[0]
					g.Expect(gotDPUService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				for i := range expectedDPUSetSpecs {
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						"svc.dpu.nvidia.com/dpuservicechain-version":        dpuServiceChain.Name,
						"svc.dpu.nvidia.com/dpuservice-someservice-version": gotDPUService.Name,
						dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuServiceChain.Name),
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUService.Name),
					}
				}

				By("waiting for the initial DPUSets to be applied")
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUDeployment object to use noEffect and checking the outcome")
				dpuDeployment.Spec.DPUs.NodeEffect = provisioningv1.Action{
					NoEffect: ptr.To(true),
					Force:    ptr.To(false),
				}
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner(DPUDeploymentControllerName))).To(Succeed())

				By("checking that DPUSets are updated")
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					By("checking the specs")
					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						specs = append(specs, dpuSet.Spec)
					}
					expectedDPUSetSpecs[0].DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
						Action: provisioningv1.Action{
							NoEffect: ptr.To(true),
							Force:    ptr.To(false),
						},
						UpgradePolicy: provisioningv1.UpgradePolicy{
							NodeMaintenanceAdditionalRequestors: []string{
								fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuServiceChain.Name),
								fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUService.Name),
							},
						}}
					expectedDPUSetSpecs[1].DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
						Action: provisioningv1.Action{
							NoEffect: ptr.To(true),
							Force:    ptr.To(false),
						},
						UpgradePolicy: provisioningv1.UpgradePolicy{
							NodeMaintenanceAdditionalRequestors: []string{
								fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuServiceChain.Name),
								fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUService.Name),
							},
						}}
					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUDeployment object back to drain nodeEffect and checking the outcome")
				dpuDeployment.Spec.DPUs.NodeEffect = provisioningv1.Action{
					Drain: ptr.To(true),
					Force: ptr.To(false),
				}
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner(DPUDeploymentControllerName))).To(Succeed())

				By("checking that DPUSets are updated")
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					By("checking the specs")
					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						specs = append(specs, dpuSet.Spec)
					}
					expectedDPUSetSpecs[0].DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
						Action: provisioningv1.Action{
							Drain: ptr.To(true),
							Force: ptr.To(false),
						},
						UpgradePolicy: provisioningv1.UpgradePolicy{
							NodeMaintenanceAdditionalRequestors: []string{
								fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuServiceChain.Name),
								fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUService.Name),
							},
						},
					}
					expectedDPUSetSpecs[1].DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
						Action: provisioningv1.Action{
							Drain: ptr.To(true),
							Force: ptr.To(false),
						},
						UpgradePolicy: provisioningv1.UpgradePolicy{
							NodeMaintenanceAdditionalRequestors: []string{
								fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), dpuServiceChain.Name),
								fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUService.Name),
							},
						},
					}
					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should keep the existing DPUSets labels on update of a DPUServiceConfiguration", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = initialDPUSetSettings
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("retrieving the DPUServiceChain and DPUService")
				var gotDPUServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					dpuServiceChainList := getDPUServiceChainList()
					g.Expect(dpuServiceChainList.Items).To(HaveLen(1))
					gotDPUServiceChain = &dpuServiceChainList.Items[0]
					g.Expect(gotDPUServiceChain).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				var gotDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					gotDPUService = &dpuServiceList.Items[0]
					g.Expect(gotDPUService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				for i := range expectedDPUSetSpecs {
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						"svc.dpu.nvidia.com/dpuservice-someservice-version": gotDPUService.Name,
						dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
						"svc.dpu.nvidia.com/dpuservicechain-version":        gotDPUServiceChain.Name,
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUServiceChain.Name),
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUService.Name),
					}
				}

				By("waiting for the initial DPUSets to be applied")
				firstDPUSetUIDs := make([]types.UID, 0, 2)
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))
					for _, dpuSet := range gotDPUSetList.Items {
						firstDPUSetUIDs = append(firstDPUSetUIDs, dpuSet.UID)
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUServiceConfiguration object and checking the outcome")
				dpuServiceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
				Expect(testClient.Get(ctx, types.NamespacedName{Namespace: testNS.Name, Name: "someconfiguration"}, dpuServiceConfiguration)).To(Succeed())
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{{Name: "someinterface", Network: "somenad"}}
				dpuServiceConfiguration.SetManagedFields(nil)
				dpuServiceConfiguration.SetGroupVersionKind(dpuservicev1.DPUServiceConfigurationGroupVersionKind)
				Expect(testClient.Patch(ctx, dpuServiceConfiguration, client.Apply, client.ForceOwnership, client.FieldOwner(DPUDeploymentControllerName))).To(Succeed())

				dpuServiceTemplate := &dpuservicev1.DPUServiceTemplate{}
				Expect(testClient.Get(ctx, types.NamespacedName{Namespace: testNS.Name, Name: "sometemplate"}, dpuServiceTemplate)).To(Succeed())

				versionDigest2 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

				By("checking that the DPUServices are correctly updated")
				Eventually(func(g Gomega) {
					gotDPUServices := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServices)).To(Succeed())
					g.Expect(gotDPUServices.Items).To(HaveLen(1))

					By("checking the object metadata")
					for _, dpuService := range gotDPUServices.Items {
						g.Expect(dpuService.Labels).To(HaveLen(2))
						g.Expect(dpuService.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuService.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpudeployment-service", "someservice"))
						g.Expect(dpuService.Annotations).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpuservice-version", versionDigest2))
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("checking that the DPUSets are correctly updated")
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					By("checking the object metadata")
					for _, dpuSet := range gotDPUSetList.Items {
						g.Expect(dpuSet.Labels).To(HaveLen(1))
						g.Expect(dpuSet.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						// Validate that the same object is updated
						g.Expect(firstDPUSetUIDs).To(ContainElement(dpuSet.UID))

						g.Expect(dpuSet.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						specs = append(specs, dpuSet.Spec)
					}
					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should update the existing DPUSets labels on update of a disruptive DPUServiceConfiguration", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = initialDPUSetSettings
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("retrieving the DPUServiceChain and DPUService")
				var gotDPUServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					dpuServiceChainList := getDPUServiceChainList()
					g.Expect(dpuServiceChainList.Items).To(HaveLen(1))
					gotDPUServiceChain = &dpuServiceChainList.Items[0]
					g.Expect(gotDPUServiceChain).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				var gotInitialDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					gotInitialDPUService = &dpuServiceList.Items[0]
					g.Expect(gotInitialDPUService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				for i := range expectedDPUSetSpecs {
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						"svc.dpu.nvidia.com/dpuservice-someservice-version": gotInitialDPUService.Name,
						dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
						"svc.dpu.nvidia.com/dpuservicechain-version":        gotDPUServiceChain.Name,
					}

					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotInitialDPUService.Name),
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUServiceChain.Name),
					}
				}

				By("waiting for the initial DPUSets to be applied")
				firstDPUSetUIDs := make([]types.UID, 0, 2)
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))
					for _, dpuSet := range gotDPUSetList.Items {
						firstDPUSetUIDs = append(firstDPUSetUIDs, dpuSet.UID)
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUServiceConfiguration object and checking the outcome")
				dpuServiceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
				Expect(testClient.Get(ctx, types.NamespacedName{Namespace: testNS.Name, Name: "someconfiguration"}, dpuServiceConfiguration)).To(Succeed())
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{{Name: "someinterface", Network: "somenad"}}
				// make it disruptive
				dpuServiceConfiguration.Spec.UpgradePolicy = dpuservicev1.UpgradePolicy{
					ApplyNodeEffect: ptr.To(true),
				}
				dpuServiceConfiguration.SetManagedFields(nil)
				dpuServiceConfiguration.SetGroupVersionKind(dpuservicev1.DPUServiceConfigurationGroupVersionKind)
				Expect(testClient.Patch(ctx, dpuServiceConfiguration, client.Apply, client.ForceOwnership, client.FieldOwner(DPUDeploymentControllerName))).To(Succeed())

				dpuServiceTemplate := &dpuservicev1.DPUServiceTemplate{}
				Expect(testClient.Get(ctx, types.NamespacedName{Namespace: testNS.Name, Name: "sometemplate"}, dpuServiceTemplate)).To(Succeed())

				versionDigest2 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

				var gotDPUService *dpuservicev1.DPUService
				By("checking that the DPUServices are correctly updated")
				Eventually(func(g Gomega) {
					gotDPUServices := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServices)).To(Succeed())
					g.Expect(gotDPUServices.Items).To(HaveLen(2))

					By("checking the object metadata")
					for _, dpuService := range gotDPUServices.Items {
						g.Expect(dpuService.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuService.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpudeployment-service", "someservice"))
						if dpuService.Annotations["svc.dpu.nvidia.com/dpuservice-version"] == versionDigest2 {
							gotDPUService = &dpuService
						}
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("checking that a new DPUServiceChain revision is created because the DPUService is disruptive")
				var gotNewDPUServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					dpuServiceChainList := getDPUServiceChainList()
					g.Expect(dpuServiceChainList.Items).To(HaveLen(2))
					for i, chain := range dpuServiceChainList.Items {
						if chain.Name != gotDPUServiceChain.Name {
							gotNewDPUServiceChain = &dpuServiceChainList.Items[i]
						}
					}
					g.Expect(gotNewDPUServiceChain).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("Adding a finalizer to the DPUServices to simulate slow deletion")
				gotDPUServicesList := &dpuservicev1.DPUServiceList{}
				Expect(testClient.List(ctx, gotDPUServicesList)).To(Succeed())
				Expect(gotDPUServicesList.Items).To(HaveLen(2))
				DeferCleanup(func() {
					By("Cleaning up the finalizers so that objects can be deleted")
					for _, dpuService := range gotDPUServicesList.Items {
						Expect(client.IgnoreNotFound(testClient.Patch(ctx, &dpuService, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":[]}}`))))).To(Succeed())
					}
				})

				for _, dpuService := range gotDPUServicesList.Items {
					finalizers := dpuService.GetFinalizers()
					finalizers = append(finalizers, "test.io/some-finalizer")
					dpuService.SetFinalizers(finalizers)
					dpuService.GetObjectKind().SetGroupVersionKind(dpuservicev1.DPUServiceGroupVersionKind)
					dpuService.SetManagedFields(nil)
					Expect(testClient.Patch(ctx, &dpuService, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				By("Adding a finalizer to the DPUServiceChains to simulate slow deletion")
				gotDPUServiceChainsList := &dpuservicev1.DPUServiceChainList{}
				Expect(testClient.List(ctx, gotDPUServiceChainsList)).To(Succeed())
				Expect(gotDPUServiceChainsList.Items).To(HaveLen(2))
				DeferCleanup(func() {
					By("Cleaning up the chain finalizers so that objects can be deleted")
					for _, chain := range gotDPUServiceChainsList.Items {
						Expect(client.IgnoreNotFound(testClient.Patch(ctx, &chain, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":[]}}`))))).To(Succeed())
					}
				})

				for _, chain := range gotDPUServiceChainsList.Items {
					finalizers := chain.GetFinalizers()
					finalizers = append(finalizers, "test.io/some-finalizer")
					chain.SetFinalizers(finalizers)
					chain.GetObjectKind().SetGroupVersionKind(dpuservicev1.DPUServiceChainGroupVersionKind)
					chain.SetManagedFields(nil)
					Expect(testClient.Patch(ctx, &chain, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				Expect(gotDPUService).ToNot(Equal(gotInitialDPUService))
				for i := range expectedDPUSetSpecs {
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotNewDPUServiceChain.Name),
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUService.Name),
					}

					// The version labels are routed to nodeEffect.nodeLabels because we are modifying a disruptive
					// DPUServiceConfiguration which forces the DPUServiceChain to also create a new disruptive
					// revision. cluster.nodeLabels only keeps the parent DPUDeployment label.
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						dpuservicev1.ParentDPUDeploymentNameLabel: fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels = map[string]string{
						"svc.dpu.nvidia.com/dpuservice-someservice-version": gotDPUService.Name,
						"svc.dpu.nvidia.com/dpuservicechain-version":        gotNewDPUServiceChain.Name,
					}
				}

				By("checking that the DPUSets are correctly updated")
				dpuSetGenerationAfterModification := make(map[string]int64, 2)
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					By("checking the object metadata")
					for _, dpuSet := range gotDPUSetList.Items {
						dpuSetGenerationAfterModification[dpuSet.Name] = dpuSet.Generation
						g.Expect(dpuSet.Labels).To(HaveLen(1))
						g.Expect(dpuSet.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						// Validate that the same object is updated
						g.Expect(firstDPUSetUIDs).To(ContainElement(dpuSet.UID))

						g.Expect(dpuSet.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						specs = append(specs, dpuSet.Spec)
					}
					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("triggering additional DPUDeployment reconciliations and ensuring the DPUSet generation doesn't change and the version labels are still disruptive")
				Consistently(func(g Gomega) {
					updatedDPUDeployment := &dpuservicev1.DPUDeployment{}
					g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), updatedDPUDeployment)).To(Succeed())
					g.Expect(testutils.ForceObjectReconcileWithAnnotation(ctx, testClient, updatedDPUDeployment)).To(Succeed())

					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					for _, dpuSet := range gotDPUSetList.Items {
						// Validate that the generation hasn't changed
						g.Expect(dpuSet.Generation).To(Equal(dpuSetGenerationAfterModification[dpuSet.Name]))
						// Validate that the version labels are still routed to nodeEffect.nodeLabels
						g.Expect(dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels).To(HaveLen(2))
						g.Expect(dpuSet.Spec.DPUTemplate.Spec.Cluster.NodeLabels).To(Equal(map[string]string{
							dpuservicev1.ParentDPUDeploymentNameLabel: fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
						}))
					}
				}).WithTimeout(5 * time.Second).Should(Succeed())

				By("marking the DPUService ready")
				gotDPUServiceList := &dpuservicev1.DPUServiceList{}
				Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
					Namespace: testNS.Name,
				})).To(Succeed())
				Expect(gotDPUServiceList.Items).To(HaveLen(2))
				for _, dpuService := range gotDPUServiceList.Items {
					if dpuService.Annotations["svc.dpu.nvidia.com/dpuservice-version"] == versionDigest2 {
						dpuService.Status.Conditions = []metav1.Condition{
							{
								Type:               string(conditions.TypeReady),
								Status:             metav1.ConditionTrue,
								Reason:             string(conditions.ReasonSuccess),
								LastTransitionTime: metav1.NewTime(time.Now()),
								ObservedGeneration: dpuService.Generation,
							},
						}
						dpuService.SetGroupVersionKind(dpuservicev1.DPUServiceGroupVersionKind)
						dpuService.SetManagedFields(nil)
						Expect(testClient.Status().Patch(ctx, &dpuService, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
					}
				}

				By("marking the new DPUServiceChain ready")
				gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
				Expect(testClient.List(ctx, gotDPUServiceChainList, &client.ListOptions{
					Namespace: testNS.Name,
				})).To(Succeed())
				Expect(gotDPUServiceChainList.Items).To(HaveLen(2))
				for _, dpuServiceChain := range gotDPUServiceChainList.Items {
					if dpuServiceChain.Name == gotNewDPUServiceChain.Name {
						dpuServiceChain.Status.Conditions = []metav1.Condition{
							{
								Type:               string(conditions.TypeReady),
								Status:             metav1.ConditionTrue,
								Reason:             string(conditions.ReasonSuccess),
								LastTransitionTime: metav1.NewTime(time.Now()),
								ObservedGeneration: dpuServiceChain.Generation,
							},
						}
						dpuServiceChain.SetGroupVersionKind(dpuservicev1.DPUServiceChainGroupVersionKind)
						dpuServiceChain.SetManagedFields(nil)
						Expect(testClient.Status().Patch(ctx, &dpuServiceChain, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
					}
				}

				By("marking the DPUSet ready")
				gotDPUSetList := &provisioningv1.DPUSetList{}
				Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
				Expect(gotDPUSetList.Items).ToNot(BeEmpty())
				for _, dpuSet := range gotDPUSetList.Items {
					dpuSet.Status.Conditions = []metav1.Condition{
						{
							Type:               string(conditions.TypeReady),
							Status:             metav1.ConditionTrue,
							Reason:             string(conditions.ReasonSuccess),
							LastTransitionTime: metav1.NewTime(time.Now()),
							ObservedGeneration: dpuSet.Generation,
						},
					}
					dpuSet.SetGroupVersionKind(provisioningv1.DPUSetGroupVersionKind)
					dpuSet.SetManagedFields(nil)
					Expect(testClient.Status().Patch(ctx, &dpuSet, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				By("triggering additional DPUDeployment reconciliations and ensuring the DPUSet generation doesn't change and the version labels are still disruptive")
				Consistently(func(g Gomega) {
					updatedDPUDeployment := &dpuservicev1.DPUDeployment{}
					g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), updatedDPUDeployment)).To(Succeed())
					g.Expect(testutils.ForceObjectReconcileWithAnnotation(ctx, testClient, updatedDPUDeployment)).To(Succeed())

					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					for _, dpuSet := range gotDPUSetList.Items {
						// Validate that the generation hasn't changed
						g.Expect(dpuSet.Generation).To(Equal(dpuSetGenerationAfterModification[dpuSet.Name]))
						// Validate that the version labels are still routed to nodeEffect.nodeLabels
						g.Expect(dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels).To(HaveLen(2))
						g.Expect(dpuSet.Spec.DPUTemplate.Spec.Cluster.NodeLabels).To(Equal(map[string]string{
							dpuservicev1.ParentDPUDeploymentNameLabel: fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
						}))
					}
				}).WithTimeout(5 * time.Second).Should(Succeed())

				By("Removing the fake service finalizers")
				gotDPUServicesList = &dpuservicev1.DPUServiceList{}
				Expect(testClient.List(ctx, gotDPUServicesList)).To(Succeed())
				Expect(gotDPUServicesList.Items).To(HaveLen(2))
				for _, dpuService := range gotDPUServicesList.Items {
					Expect(client.IgnoreNotFound(testClient.Patch(ctx, &dpuService, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":[]}}`))))).To(Succeed())
				}

				By("Removing the fake chain finalizers")
				gotDPUServiceChainsList = &dpuservicev1.DPUServiceChainList{}
				Expect(testClient.List(ctx, gotDPUServiceChainsList)).To(Succeed())
				Expect(gotDPUServiceChainsList.Items).To(HaveLen(2))
				for _, chain := range gotDPUServiceChainsList.Items {
					Expect(client.IgnoreNotFound(testClient.Patch(ctx, &chain, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":[]}}`))))).To(Succeed())
				}

				By("checking that the DPUServices are correctly updated")
				Eventually(func(g Gomega) {
					gotDPUServices := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServices)).To(Succeed())
					g.Expect(gotDPUServices.Items).To(HaveLen(1))

					By("checking the object metadata")
					for _, dpuService := range gotDPUServices.Items {
						g.Expect(dpuService.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuService.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpudeployment-service", "someservice"))
						g.Expect(dpuService.Annotations).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpuservice-version", versionDigest2))
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("checking that the DPUServiceChains are correctly updated")
				Eventually(func(g Gomega) {
					gotDPUServiceChains := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChains)).To(Succeed())
					g.Expect(gotDPUServiceChains.Items).To(HaveLen(1))
					g.Expect(gotDPUServiceChains.Items[0].Name).To(Equal(gotNewDPUServiceChain.Name))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("checking that the DPUSets are correctly updated")
				for i := range expectedDPUSetSpecs {
					// The old DPUService and old DPUServiceChain have been deleted and the upgrade is complete,
					// so the version labels move back from nodeEffect.nodeLabels to cluster.nodeLabels
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
						"svc.dpu.nvidia.com/dpuservice-someservice-version": gotDPUService.Name,
						"svc.dpu.nvidia.com/dpuservicechain-version":        gotNewDPUServiceChain.Name,
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels = nil
				}
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					By("checking the object metadata")
					for _, dpuSet := range gotDPUSetList.Items {
						g.Expect(dpuSet.Labels).To(HaveLen(1))
						g.Expect(dpuSet.Generation).To(Equal(dpuSetGenerationAfterModification[dpuSet.Name] + 1))
						g.Expect(dpuSet.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						// Validate that the same object is updated
						g.Expect(firstDPUSetUIDs).To(ContainElement(dpuSet.UID))

						g.Expect(dpuSet.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						specs = append(specs, dpuSet.Spec)
					}
					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("triggering additional DPUDeployment reconciliations and ensuring the DPUSet generation doesn't change and the version labels are still immediate")
				Consistently(func(g Gomega) {
					updatedDPUDeployment := &dpuservicev1.DPUDeployment{}
					g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), updatedDPUDeployment)).To(Succeed())
					g.Expect(testutils.ForceObjectReconcileWithAnnotation(ctx, testClient, updatedDPUDeployment)).To(Succeed())

					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					for _, dpuSet := range gotDPUSetList.Items {
						// Validate that the generation hasn't changed
						g.Expect(dpuSet.Generation).To(Equal(dpuSetGenerationAfterModification[dpuSet.Name] + 1))
						// Validate that the version labels are still routed to cluster.nodeLabels
						g.Expect(dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels).To(BeEmpty())
						g.Expect(dpuSet.Spec.DPUTemplate.Spec.Cluster.NodeLabels).To(HaveLen(3))
					}
				}).WithTimeout(5 * time.Second).Should(Succeed())

			})
			It("should update the existing DPUSets labels on update of a disruptive DPUServiceChain", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = initialDPUSetSettings
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)

				By("retrieving the DPUServiceChain and DPUService")
				var gotInitialDPUServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					dpuServiceChainList := getDPUServiceChainList()
					g.Expect(dpuServiceChainList.Items).To(HaveLen(1))
					gotInitialDPUServiceChain = &dpuServiceChainList.Items[0]
					g.Expect(gotInitialDPUServiceChain).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				var gotDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					gotDPUService = &dpuServiceList.Items[0]
					g.Expect(gotDPUService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				chainDigest := resolveAndCalculateChainDigest(dpuDeployment.Spec.ServiceChains.Switches, getDPUServiceList().Items)

				for i := range expectedDPUSetSpecs {
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						"svc.dpu.nvidia.com/dpuservice-someservice-version": gotDPUService.Name,
						dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
						"svc.dpu.nvidia.com/dpuservicechain-version":        gotInitialDPUServiceChain.Name,
					}

					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotInitialDPUServiceChain.Name),
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUService.Name),
					}
				}

				By("waiting for the initial DPUSets to be applied")
				firstDPUSetUIDs := make([]types.UID, 0, 2)
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))
					for _, dpuSet := range gotDPUSetList.Items {
						firstDPUSetUIDs = append(firstDPUSetUIDs, dpuSet.UID)
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the dpudeployment service chain and checking the outcome")
				dpuDeployment.Spec.ServiceChains = &dpuservicev1.ServiceChains{
					// make the chain disruptive
					UpgradePolicy: dpuservicev1.UpgradePolicy{
						ApplyNodeEffect: ptr.To(true),
					},
					Switches: []dpuservicev1.DPUDeploymentSwitch{
						{
							Ports: []dpuservicev1.DPUDeploymentPort{
								{
									Service: &dpuservicev1.DPUDeploymentService{
										InterfaceName: "someinterface",
										Name:          "someservice",
									},
								},
								{
									Service: &dpuservicev1.DPUDeploymentService{
										InterfaceName: "someinterface2",
										Name:          "someservice",
										IPAM: &dpuservicev1.IPAM{
											MatchLabels: map[string]string{
												"ipamkey1": "ipamvalue1",
											},
										},
									},
								},
							},
						},
						{
							Ports: []dpuservicev1.DPUDeploymentPort{
								{
									Service: &dpuservicev1.DPUDeploymentService{
										InterfaceName: "otherinterface",
										Name:          "someservice",
									},
								},
							},
						},
						{
							Ports: []dpuservicev1.DPUDeploymentPort{
								{
									ServiceInterface: &dpuservicev1.ServiceIfc{
										MatchLabels: map[string]string{
											"key": "value",
										},
										IPAM: &dpuservicev1.IPAM{
											MatchLabels: map[string]string{
												"ipamkey2": "ipamvalue2",
											},
										},
									},
								},
							},
						},
					},
				}
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner(DPUDeploymentControllerName))).To(Succeed())

				// We need to get the object to calculate the digest taking into account the defaults added by the API server
				gotDPUDeployment := &dpuservicev1.DPUDeployment{}
				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), gotDPUDeployment)).To(Succeed())
				chainDigest2 := resolveAndCalculateChainDigest(gotDPUDeployment.Spec.ServiceChains.Switches, getDPUServiceList().Items)
				Expect(chainDigest2).NotTo(Equal(chainDigest))

				By("checking that the DPUServiceChain is correctly updated")
				var gotDPUServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					gotDPUServiceChains := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChains)).To(Succeed())
					g.Expect(gotDPUServiceChains.Items).To(HaveLen(2))

					By("checking the object metadata")
					for _, dpuServiceChain := range gotDPUServiceChains.Items {
						g.Expect(dpuServiceChain.Labels).To(HaveLen(1))
						g.Expect(dpuServiceChain.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						if dpuServiceChain.Annotations["svc.dpu.nvidia.com/dpuservicechain-version"] == chainDigest2 {
							gotDPUServiceChain = &dpuServiceChain
						}
					}
					g.Expect(gotDPUServiceChain).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("Adding a finalizer to the old DPUServiceChain to simulate slow deletion")
				gotDPUServiceChains := &dpuservicev1.DPUServiceChainList{}
				Expect(testClient.List(ctx, gotDPUServiceChains)).To(Succeed())
				Expect(gotDPUServiceChains.Items).To(HaveLen(2))
				DeferCleanup(func() {
					By("Cleaning up the finalizers so that objects can be deleted")
					for _, dpuServiceChain := range gotDPUServiceChains.Items {
						Expect(client.IgnoreNotFound(testClient.Patch(ctx, &dpuServiceChain, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":[]}}`))))).To(Succeed())
					}
				})

				for _, dpuServiceChain := range gotDPUServiceChains.Items {
					finalizers := dpuServiceChain.GetFinalizers()
					finalizers = append(finalizers, "test.io/some-finalizer")
					dpuServiceChain.SetFinalizers(finalizers)
					dpuServiceChain.GetObjectKind().SetGroupVersionKind(dpuservicev1.DPUServiceChainGroupVersionKind)
					dpuServiceChain.SetManagedFields(nil)
					Expect(testClient.Patch(ctx, &dpuServiceChain, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				for i := range expectedDPUSetSpecs {
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUServiceChain.Name),
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUService.Name),
					}

					// The version labels are routed to nodeEffect.nodeLabels because we are modifying a disruptive
					// DPUServiceChain. cluster.nodeLabels only keeps the parent DPUDeployment label.
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						dpuservicev1.ParentDPUDeploymentNameLabel: fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels = map[string]string{
						"svc.dpu.nvidia.com/dpuservice-someservice-version": gotDPUService.Name,
						"svc.dpu.nvidia.com/dpuservicechain-version":        gotDPUServiceChain.Name,
					}
				}

				By("checking that the DPUSets are correctly updated")
				dpuSetGenerationAfterModification := make(map[string]int64, 2)
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					By("checking the object metadata")
					for _, dpuSet := range gotDPUSetList.Items {
						dpuSetGenerationAfterModification[dpuSet.Name] = dpuSet.Generation
						g.Expect(dpuSet.Labels).To(HaveLen(1))
						g.Expect(dpuSet.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						// Validate that the same object is updated
						g.Expect(firstDPUSetUIDs).To(ContainElement(dpuSet.UID))

						g.Expect(dpuSet.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						specs = append(specs, dpuSet.Spec)
					}
					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("triggering additional DPUDeployment reconciliations and ensuring the DPUSet generation doesn't change and the version labels are still disruptive")
				Consistently(func(g Gomega) {
					updatedDPUDeployment := &dpuservicev1.DPUDeployment{}
					g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), updatedDPUDeployment)).To(Succeed())
					g.Expect(testutils.ForceObjectReconcileWithAnnotation(ctx, testClient, updatedDPUDeployment)).To(Succeed())

					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					for _, dpuSet := range gotDPUSetList.Items {
						// Validate that the generation hasn't changed
						g.Expect(dpuSet.Generation).To(Equal(dpuSetGenerationAfterModification[dpuSet.Name]))
						// Validate that the version labels are still routed to nodeEffect.nodeLabels
						g.Expect(dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels).To(HaveLen(2))
						g.Expect(dpuSet.Spec.DPUTemplate.Spec.Cluster.NodeLabels).To(Equal(map[string]string{
							dpuservicev1.ParentDPUDeploymentNameLabel: fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
						}))
					}
				}).WithTimeout(5 * time.Second).Should(Succeed())

				By("marking the DPUServiceChain ready")
				gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
				Expect(testClient.List(ctx, gotDPUServiceChainList, &client.ListOptions{
					Namespace: testNS.Name,
				})).To(Succeed())
				Expect(gotDPUServiceChainList.Items).To(HaveLen(2))
				for _, dpuServiceChain := range gotDPUServiceChainList.Items {
					if dpuServiceChain.Annotations["svc.dpu.nvidia.com/dpuservicechain-version"] == chainDigest2 {
						dpuServiceChain.Status.Conditions = []metav1.Condition{
							{
								Type:               string(conditions.TypeReady),
								Status:             metav1.ConditionTrue,
								Reason:             string(conditions.ReasonSuccess),
								LastTransitionTime: metav1.NewTime(time.Now()),
								ObservedGeneration: dpuServiceChain.Generation,
							},
						}
						dpuServiceChain.SetGroupVersionKind(dpuservicev1.DPUServiceChainGroupVersionKind)
						dpuServiceChain.SetManagedFields(nil)
						Expect(testClient.Status().Patch(ctx, &dpuServiceChain, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
					}
				}
				By("marking the DPUSet ready")
				gotDPUSetList := &provisioningv1.DPUSetList{}
				Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
				Expect(gotDPUSetList.Items).ToNot(BeEmpty())
				for _, dpuSet := range gotDPUSetList.Items {
					dpuSet.Status.Conditions = []metav1.Condition{
						{
							Type:               string(conditions.TypeReady),
							Status:             metav1.ConditionTrue,
							Reason:             string(conditions.ReasonSuccess),
							LastTransitionTime: metav1.NewTime(time.Now()),
							ObservedGeneration: dpuSet.Generation,
						},
					}
					dpuSet.SetGroupVersionKind(provisioningv1.DPUSetGroupVersionKind)
					dpuSet.SetManagedFields(nil)
					Expect(testClient.Status().Patch(ctx, &dpuSet, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				By("triggering additional DPUDeployment reconciliations and ensuring the DPUSet generation doesn't change and the version labels are still disruptive")
				Consistently(func(g Gomega) {
					updatedDPUDeployment := &dpuservicev1.DPUDeployment{}
					g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), updatedDPUDeployment)).To(Succeed())
					g.Expect(testutils.ForceObjectReconcileWithAnnotation(ctx, testClient, updatedDPUDeployment)).To(Succeed())

					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					for _, dpuSet := range gotDPUSetList.Items {
						// Validate that the generation hasn't changed
						g.Expect(dpuSet.Generation).To(Equal(dpuSetGenerationAfterModification[dpuSet.Name]))
						// Validate that the version labels are still routed to nodeEffect.nodeLabels
						g.Expect(dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels).To(HaveLen(2))
						g.Expect(dpuSet.Spec.DPUTemplate.Spec.Cluster.NodeLabels).To(Equal(map[string]string{
							dpuservicev1.ParentDPUDeploymentNameLabel: fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
						}))
					}
				}).WithTimeout(5 * time.Second).Should(Succeed())

				By("Removing the fake finalizers")
				gotDPUServiceChains = &dpuservicev1.DPUServiceChainList{}
				Expect(testClient.List(ctx, gotDPUServiceChains)).To(Succeed())
				Expect(gotDPUServiceChains.Items).To(HaveLen(2))
				for _, dpuServiceChain := range gotDPUServiceChains.Items {
					Expect(client.IgnoreNotFound(testClient.Patch(ctx, &dpuServiceChain, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":[]}}`))))).To(Succeed())
				}

				By("checking that the DPUServiceChains are correctly updated")
				Eventually(func(g Gomega) {
					gotDPUServiceChains := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChains)).To(Succeed())
					g.Expect(gotDPUServiceChains.Items).To(HaveLen(1))

					By("checking the object metadata")
					for _, dpuServiceChain := range gotDPUServiceChains.Items {
						g.Expect(dpuServiceChain.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuServiceChain.Annotations).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpuservicechain-version", chainDigest2))
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("checking that the DPUSets are correctly updated")
				for i := range expectedDPUSetSpecs {
					// The old DPUServiceChain has been deleted and the upgrade is complete, so the version labels
					// move back from nodeEffect.nodeLabels to cluster.nodeLabels
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
						"svc.dpu.nvidia.com/dpuservice-someservice-version": gotDPUService.Name,
						"svc.dpu.nvidia.com/dpuservicechain-version":        gotDPUServiceChain.Name,
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels = nil
				}
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					By("checking the object metadata")
					for _, dpuSet := range gotDPUSetList.Items {
						g.Expect(dpuSet.Labels).To(HaveLen(1))
						g.Expect(dpuSet.Generation).To(Equal(dpuSetGenerationAfterModification[dpuSet.Name] + 1))
						g.Expect(dpuSet.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						// Validate that the same object is updated
						g.Expect(firstDPUSetUIDs).To(ContainElement(dpuSet.UID))

						g.Expect(dpuSet.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						specs = append(specs, dpuSet.Spec)
					}
					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("triggering additional DPUDeployment reconciliations and ensuring the DPUSet generation doesn't change and the version labels are still immediate")
				Consistently(func(g Gomega) {
					updatedDPUDeployment := &dpuservicev1.DPUDeployment{}
					g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), updatedDPUDeployment)).To(Succeed())
					g.Expect(testutils.ForceObjectReconcileWithAnnotation(ctx, testClient, updatedDPUDeployment)).To(Succeed())

					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					for _, dpuSet := range gotDPUSetList.Items {
						// Validate that the generation hasn't changed
						g.Expect(dpuSet.Generation).To(Equal(dpuSetGenerationAfterModification[dpuSet.Name] + 1))
						// Validate that the version labels are still routed to cluster.nodeLabels
						g.Expect(dpuSet.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels).To(BeEmpty())
						g.Expect(dpuSet.Spec.DPUTemplate.Spec.Cluster.NodeLabels).To(HaveLen(3))
					}
				}).WithTimeout(5 * time.Second).Should(Succeed())

			})
			It("should keep the existing DPUSets labels on update of a dpudeployment service chain", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = initialDPUSetSettings
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)

				By("retrieving the DPUServiceChain and DPUService")
				var gotDPUServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					dpuServiceChainList := getDPUServiceChainList()
					g.Expect(dpuServiceChainList.Items).To(HaveLen(1))
					gotDPUServiceChain = &dpuServiceChainList.Items[0]
					g.Expect(gotDPUServiceChain).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				var gotDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					gotDPUService = &dpuServiceList.Items[0]
					g.Expect(gotDPUService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				chainDigestOriginal := resolveAndCalculateChainDigest(dpuDeployment.Spec.ServiceChains.Switches, getDPUServiceList().Items)

				for i := range expectedDPUSetSpecs {
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						"svc.dpu.nvidia.com/dpuservice-someservice-version": gotDPUService.Name,
						dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
						"svc.dpu.nvidia.com/dpuservicechain-version":        gotDPUServiceChain.Name,
					}

					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUServiceChain.Name),
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUService.Name),
					}
				}

				By("waiting for the initial DPUSets to be applied")
				firstDPUSetUIDs := make([]types.UID, 0, 2)
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))
					for _, dpuSet := range gotDPUSetList.Items {
						firstDPUSetUIDs = append(firstDPUSetUIDs, dpuSet.UID)
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the dpudeployment service chain and checking the outcome")
				dpuDeployment.Spec.ServiceChains.Switches = []dpuservicev1.DPUDeploymentSwitch{
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: "someinterface",
									Name:          "someservice",
								},
							},
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: "someinterface2",
									Name:          "someservice",
									IPAM: &dpuservicev1.IPAM{
										MatchLabels: map[string]string{
											"ipamkey1": "ipamvalue1",
										},
									},
								},
							},
						},
					},
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: "otherinterface",
									Name:          "someservice",
								},
							},
						},
					},
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								ServiceInterface: &dpuservicev1.ServiceIfc{
									MatchLabels: map[string]string{
										"key": "value",
									},
									IPAM: &dpuservicev1.IPAM{
										MatchLabels: map[string]string{
											"ipamkey2": "ipamvalue2",
										},
									},
								},
							},
						},
					},
				}
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner(DPUDeploymentControllerName))).To(Succeed())

				// We need to get the object to calculate the digest taking into account the defaults added by the API server
				gotDPUDeployment := &dpuservicev1.DPUDeployment{}
				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), gotDPUDeployment)).To(Succeed())
				chainDigestModified := resolveAndCalculateChainDigest(gotDPUDeployment.Spec.ServiceChains.Switches, getDPUServiceList().Items)
				Expect(chainDigestModified).NotTo(Equal(chainDigestOriginal))

				By("checking that the DPUServiceChain is correctly updated")
				Eventually(func(g Gomega) {
					gotDPUServiceChains := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChains)).To(Succeed())
					g.Expect(gotDPUServiceChains.Items).To(HaveLen(1))

					By("checking the object metadata")
					for _, dpuServiceChain := range gotDPUServiceChains.Items {
						g.Expect(dpuServiceChain.Labels).To(HaveLen(1))
						g.Expect(dpuServiceChain.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuServiceChain.Annotations).To(HaveKeyWithValue(dpuServiceChainVersionLabelAnnotationKey, chainDigestModified))
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("checking that the DPUSets are correctly updated")
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					By("checking the object metadata")
					for _, dpuSet := range gotDPUSetList.Items {
						g.Expect(dpuSet.Labels).To(HaveLen(1))
						g.Expect(dpuSet.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						// Validate that the same object is updated
						g.Expect(firstDPUSetUIDs).To(ContainElement(dpuSet.UID))

						g.Expect(dpuSet.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						specs = append(specs, dpuSet.Spec)
					}
					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should update the existing DPUSets on update of the referenced BFB", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = initialDPUSetSettings
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)

				By("retrieving the DPUServiceChain and DPUService")
				var gotDPUServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					dpuServiceChainList := getDPUServiceChainList()
					g.Expect(dpuServiceChainList.Items).To(HaveLen(1))
					gotDPUServiceChain = &dpuServiceChainList.Items[0]
					g.Expect(gotDPUServiceChain).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				var gotDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					gotDPUService = &dpuServiceList.Items[0]
					g.Expect(gotDPUService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				for i := range expectedDPUSetSpecs {
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						"svc.dpu.nvidia.com/dpuservice-someservice-version": gotDPUService.Name,
						dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
						"svc.dpu.nvidia.com/dpuservicechain-version":        gotDPUServiceChain.Name,
					}

					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUServiceChain.Name),
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUService.Name),
					}
				}

				By("waiting for the initial DPUSets to be applied")
				firstDPUSetUIDs := make([]types.UID, 0, 2)
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))
					for _, dpuSet := range gotDPUSetList.Items {
						firstDPUSetUIDs = append(firstDPUSetUIDs, dpuSet.UID)
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("creating a new BFB object and checking the outcome")
				bfb2 := createMinimalBFBWithStatus("somebfb2", testNS.Name)

				By("Updating the DPUDeployment object to reference the new BFB")
				dpuDeployment.Spec.DPUs.BFB = ptr.To(bfb2.Name)
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner(DPUDeploymentControllerName))).To(Succeed())

				// Update the expected DPUSetSpecs
				expectedDPUSetSpecs[0].DPUTemplate.Spec.BFB.Name = bfb2.Name
				expectedDPUSetSpecs[1].DPUTemplate.Spec.BFB.Name = bfb2.Name

				By("checking that the DPUSets are correctly updated")
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))

					By("checking the object metadata")
					for _, dpuSet := range gotDPUSetList.Items {
						g.Expect(dpuSet.Labels).To(HaveLen(1))
						g.Expect(dpuSet.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						// Validate that the same object is updated
						g.Expect(firstDPUSetUIDs).To(ContainElement(dpuSet.UID))

						g.Expect(dpuSet.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						specs = append(specs, dpuSet.Spec)
					}
					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should update existing and create new DPUSets on update of the .spec.dpus in the DPUDeployment", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = initialDPUSetSettings
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)

				By("retrieving the DPUServiceChain and DPUService")
				var gotDPUServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					dpuServiceChainList := getDPUServiceChainList()
					g.Expect(dpuServiceChainList.Items).To(HaveLen(1))
					gotDPUServiceChain = &dpuServiceChainList.Items[0]
					g.Expect(gotDPUServiceChain).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				var gotDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					gotDPUService = &dpuServiceList.Items[0]
					g.Expect(gotDPUService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				for i := range expectedDPUSetSpecs {
					if expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster == nil {
						expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{}
					}
					expectedDPUSetSpecs[i].DPUTemplate.Spec.Cluster.NodeLabels = map[string]string{
						"svc.dpu.nvidia.com/dpuservice-someservice-version": gotDPUService.Name,
						dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
						"svc.dpu.nvidia.com/dpuservicechain-version":        gotDPUServiceChain.Name,
					}

					expectedDPUSetSpecs[i].DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUServiceChain.Name),
						fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUService.Name),
					}
				}

				By("waiting for the initial DPUSets to be applied")
				firstDPUSetUIDs := make(map[types.UID]interface{})
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))
					for _, dpuSet := range gotDPUSetList.Items {
						firstDPUSetUIDs[dpuSet.UID] = struct{}{}
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUDeployment object and checking the outcome")
				dpuDeployment.Spec.DPUs.DPUSets[1].DPUAnnotations["newkey"] = "newvalue"
				dpuDeployment.Spec.DPUs.DPUSets = append(dpuDeployment.Spec.DPUs.DPUSets, dpuservicev1.DPUSet{
					NameSuffix: "dpuset3",
					DPUNodeSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"nodekey3": "nodevalue3",
						},
					},
					DPUDeviceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"dpukey3": "dpuvalue3",
						},
					},
					DPUAnnotations: map[string]string{
						"annotationkey3": "annotationvalue3",
					},
				})
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner(DPUDeploymentControllerName))).To(Succeed())
				By("checking that correct DPUSets are created")
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(3))

					By("checking the object metadata")
					for _, dpuSet := range gotDPUSetList.Items {
						g.Expect(dpuSet.Labels).To(HaveLen(1))
						g.Expect(dpuSet.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))

						delete(firstDPUSetUIDs, dpuSet.UID)

						g.Expect(dpuSet.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					// Validate that all original objects are there and not recreated
					g.Expect(firstDPUSetUIDs).To(BeEmpty())

					By("checking the specs")
					specs := make([]provisioningv1.DPUSetSpec, 0, len(gotDPUSetList.Items))
					for _, dpuSet := range gotDPUSetList.Items {
						specs = append(specs, dpuSet.Spec)
					}
					expectedDPUSetSpecs[1].DPUTemplate.Annotations["newkey"] = "newvalue"
					// All existing DPUSetSpecs keep the version labels in cluster.nodeLabels and have no
					// nodeEffect.nodeLabels, because we are not modifying the DPUServices and DPUServiceChains
					expectedDPUSetSpecs = append(expectedDPUSetSpecs, provisioningv1.DPUSetSpec{
						Strategy: provisioningv1.DPUSetStrategy{
							Type: provisioningv1.RollingUpdateStrategyType,
						},
						DPUNodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"nodekey3": "nodevalue3",
							},
						},
						DPUDeviceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"dpukey3": "dpuvalue3",
							},
						},
						DPUTemplate: provisioningv1.DPUTemplate{
							Annotations: map[string]string{
								"annotationkey3": "annotationvalue3",
							},
							Spec: provisioningv1.DPUTemplateSpec{
								BFB: &provisioningv1.BFBReference{
									Name: "somebfb",
								},
								DPUFlavor: ptr.To("someflavor"),
								NodeEffect: provisioningv1.NodeEffect{
									Action: provisioningv1.Action{
										Drain: ptr.To(true),
										Force: ptr.To(false),
									},
									UpgradePolicy: provisioningv1.UpgradePolicy{
										// The version labels go to cluster.nodeLabels because we are not modifying the
										// DPUServices and DPUServiceChains.
										// A nodeEffect should still be applied as this is a new DPUSet, and by default
										// we add our owned objects to the NodeMaintenanceAdditionalRequestors list
										NodeMaintenanceAdditionalRequestors: []string{
											fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUServiceChain.Name),
											fmt.Sprintf("%s_%s", getParentDPUDeploymentLabelValue(types.NamespacedName{Namespace: dpuDeployment.Namespace, Name: dpuDeployment.Name}), gotDPUService.Name),
										},
									},
								},
								Cluster: &provisioningv1.ClusterSpec{
									NodeLabels: map[string]string{
										"svc.dpu.nvidia.com/dpuservice-someservice-version": gotDPUService.Name,
										dpuservicev1.ParentDPUDeploymentNameLabel:           fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name),
										"svc.dpu.nvidia.com/dpuservicechain-version":        gotDPUServiceChain.Name,
									},
								},
							},
						},
					})

					g.Expect(specs).To(ConsistOf(expectedDPUSetSpecs))
				}).WithTimeout(30 * time.Second).Should(Succeed())

			})
			It("should delete DPUSets that are no longer part of the DPUDeployment", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = initialDPUSetSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)

				By("waiting for the initial DPUSets to be applied")
				firstDPUSetUIDs := make([]types.UID, 0, 2)
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))
					for _, dpuSet := range gotDPUSetList.Items {
						firstDPUSetUIDs = append(firstDPUSetUIDs, dpuSet.UID)
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUDeployment object and checking the outcome")
				dpuDeployment.Spec.DPUs.DPUSets = dpuDeployment.Spec.DPUs.DPUSets[1:]
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner(DPUDeploymentControllerName))).To(Succeed())
				By("checking that correct DPUSets are created")
				expectedDPUSetSpecs = expectedDPUSetSpecs[1:]
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(1))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should create new DPUSets on manual deletion of the DPUSets", func() {
				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = initialDPUSetSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("waiting for the initial DPUSets to be applied")
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("manually deleting the DPUSets")
				Consistently(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					if len(gotDPUSetList.Items) == 0 {
						return
					}
					objs := []client.Object{}
					for _, dpuSet := range gotDPUSetList.Items {
						objs = append(objs, &dpuSet)
					}
					g.Expect(testutils.CleanupAndWait(ctx, testClient, objs...)).To(Succeed())
				}).WithTimeout(5 * time.Second).Should(Succeed())

				By("checking that the DPUSets is created")
				Eventually(func(g Gomega) {
					gotDPUSetList := &provisioningv1.DPUSetList{}
					g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
					g.Expect(gotDPUSetList.Items).To(HaveLen(2))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
		})
		Context("When checking reconcileDPUServiceInterfaces()", func() {
			BeforeEach(func() {
				By("Creating the dependencies")
				bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

				dpuFlavor := getMinimalDPUFlavor(testNS.Name)
				Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

				DeferCleanup(cleanDPUDeploymentDerivatives, testNS.Name)
			})
			It("should create the correct DPUServiceInterfaces", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "some_interface",
						Network: "nad1",
					},
					{
						Name:    "otherinterface",
						Network: "nad2",
					},
					{
						Name:           "virt_interface",
						Network:        "nad3",
						VirtualNetwork: ptr.To("vnet1"),
					},
				}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				versionDigest := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)
				By("checking that correct DPUServiceInterfaces are created")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(3))

					By("checking the object metadata")
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						g.Expect(dpuServiceInterface.Labels).To(HaveLen(2))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpudeployment-service", "someservice"))
						g.Expect(dpuServiceInterface.Annotations).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpuservice-version", versionDigest))
						g.Expect(dpuServiceInterface.OwnerReferences).To(ContainElement(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("retrieving the DPUService")
					var gotDPUService *dpuservicev1.DPUService
					Eventually(func(g Gomega) {
						dpuServiceList := getDPUServiceList()
						g.Expect(dpuServiceList.Items).To(HaveLen(1))
						gotDPUService = &dpuServiceList.Items[0]
						g.Expect(gotDPUService).ToNot(BeNil())
					}).WithTimeout(30 * time.Second).Should(Succeed())

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceInterfaceSpec, 0, len(gotDPUServiceInterfaceList.Items))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						specs = append(specs, dpuServiceInterface.Spec)
					}

					genExpectedDPUServiceInterfaceSpecs := func(dpuserviceName, networkName, ifName string, virtualNetworkName *string) dpuservicev1.DPUServiceInterfaceSpec {
						return dpuservicev1.DPUServiceInterfaceSpec{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{dpuserviceName},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												ServiceInterfaceInterfaceNameLabel: ifName,
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:      getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												Network:        networkName,
												InterfaceName:  ifName,
												VirtualNetwork: virtualNetworkName,
											},
										},
									},
								},
							},
						}
					}
					g.Expect(specs).To(ConsistOf([]dpuservicev1.DPUServiceInterfaceSpec{
						genExpectedDPUServiceInterfaceSpecs(gotDPUService.Name, "nad1", "some_interface", nil),
						genExpectedDPUServiceInterfaceSpecs(gotDPUService.Name, "nad2", "otherinterface", nil),
						genExpectedDPUServiceInterfaceSpecs(gotDPUService.Name, "nad3", "virt_interface", ptr.To("vnet1")),
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should create the correct DPUServiceInterfaces when DPUDeployment specifies multiple DPUSets", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "some_interface",
						Network: "nad1",
					},
					{
						Name:    "otherinterface",
						Network: "nad2",
					},
					{
						Name:           "virt_interface",
						Network:        "nad3",
						VirtualNetwork: ptr.To("vnet1"),
					},
				}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				By("Creating the DPUDeployment with multiple DPUSets")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
					{
						NameSuffix: "set1",
						DPUClusterSelector: map[string]string{
							"region": "us-west",
						},
					},
					{
						NameSuffix: "set2",
						DPUClusterSelector: map[string]string{
							"region": "us-east",
						},
					},
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				versionDigest := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)
				By("checking that correct DPUServiceInterfaces are created")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(3))

					By("checking the object metadata")
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						g.Expect(dpuServiceInterface.Labels).To(HaveLen(2))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpudeployment-service", "someservice"))
						g.Expect(dpuServiceInterface.Annotations).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpuservice-version", versionDigest))
						g.Expect(dpuServiceInterface.OwnerReferences).To(ContainElement(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("retrieving the DPUService")
					var gotDPUService *dpuservicev1.DPUService
					Eventually(func(g Gomega) {
						dpuServiceList := getDPUServiceList()
						g.Expect(dpuServiceList.Items).To(HaveLen(1))
						gotDPUService = &dpuServiceList.Items[0]
						g.Expect(gotDPUService).ToNot(BeNil())
					}).WithTimeout(30 * time.Second).Should(Succeed())

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceInterfaceSpec, 0, len(gotDPUServiceInterfaceList.Items))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						specs = append(specs, dpuServiceInterface.Spec)
					}

					genExpectedDPUServiceInterfaceSpecs := func(dpuserviceName, networkName, ifName string, virtualNetworkName *string) dpuservicev1.DPUServiceInterfaceSpec {
						return dpuservicev1.DPUServiceInterfaceSpec{
							DPUClusterSelector: &metav1.LabelSelector{
								MatchExpressions: []metav1.LabelSelectorRequirement{
									{
										Key:      "region",
										Operator: metav1.LabelSelectorOpIn,
										Values:   []string{"us-east", "us-west"},
									},
								},
							},
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{dpuserviceName},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												ServiceInterfaceInterfaceNameLabel: ifName,
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:      getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												Network:        networkName,
												InterfaceName:  ifName,
												VirtualNetwork: virtualNetworkName,
											},
										},
									},
								},
							},
						}
					}
					g.Expect(specs).To(ConsistOf([]dpuservicev1.DPUServiceInterfaceSpec{
						genExpectedDPUServiceInterfaceSpecs(gotDPUService.Name, "nad1", "some_interface", nil),
						genExpectedDPUServiceInterfaceSpecs(gotDPUService.Name, "nad2", "otherinterface", nil),
						genExpectedDPUServiceInterfaceSpecs(gotDPUService.Name, "nad3", "virt_interface", ptr.To("vnet1")),
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should patch a manually modified DPUServiceInterface as long as the modification is not on the version annotation", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "some_interface",
						Network: "nad1",
					},
				}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := getMinimalDPUServiceTemplate(testNS.Name)
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("checking that the DPUServiceInterface is created")
				var gotDPUServiceInterface *dpuservicev1.DPUServiceInterface
				var gotDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(1))
					gotDPUServiceInterface = &gotDPUServiceInterfaceList.Items[0]
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(1))
					gotDPUService = &gotDPUServiceList.Items[0]

					By("checking the original value of the network")
					g.Expect(gotDPUServiceInterface.Spec.Template.Spec.Template.Spec.Service.Network).To(Equal("nad1"))

					By("checking the nodeSelector")
					g.Expect(gotDPUServiceInterface.Spec.Template.Spec.NodeSelector).To(BeComparableTo(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{gotDPUService.Name},
							},
							{
								Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUServiceInterface manually")
				gotDPUServiceInterface.Spec.Template.Spec.Template.Spec.Service.Network = "nad15"
				gotDPUServiceInterface.SetManagedFields(nil)
				gotDPUServiceInterface.SetGroupVersionKind(dpuservicev1.DPUServiceInterfaceGroupVersionKind)
				Expect(testClient.Patch(ctx, gotDPUServiceInterface, client.Apply, client.ForceOwnership, client.FieldOwner("some-test-controller"))).To(Succeed())

				By("checking that the DPUServiceInterface is reverted to the original")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(1))
					g.Expect(gotDPUServiceInterfaceList.Items[0].UID).To(Equal(gotDPUServiceInterface.UID))

					By("checking the original value of the network")
					g.Expect(gotDPUServiceInterfaceList.Items[0].Spec.Template.Spec.Template.Spec.Service.Network).To(Equal("nad1"))

					By("checking the nodeSelector")
					g.Expect(gotDPUServiceInterfaceList.Items[0].Spec.Template.Spec.NodeSelector).To(BeComparableTo(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{gotDPUService.Name},
							},
							{
								Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should update the existing DPUServiceInterfaces on update of non-disruptive DPUServiceConfiguration", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Spec.UpgradePolicy = dpuservicev1.UpgradePolicy{ApplyNodeEffect: ptr.To(false)}
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "some_interface",
						Network: "nad1",
					},
					{
						Name:    "otherinterface",
						Network: "nad2",
					},
				}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("retrieving the DPUService")
				var gotDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					gotDPUService = &dpuServiceList.Items[0]
					g.Expect(gotDPUService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("waiting for the initial DPUServiceInterfaces to be applied")
				firstDPUServiceInterfaceUIDs := make([]types.UID, 0, 2)
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(2))
					for _, dpuService := range gotDPUServiceInterfaceList.Items {
						firstDPUServiceInterfaceUIDs = append(firstDPUServiceInterfaceUIDs, dpuService.UID)
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				originalVersionDigest := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

				By("modifying the DPUServiceConfiguration object and checking the outcome")
				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceConfiguration), dpuServiceConfiguration)).To(Succeed())
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "some_interface",
						Network: "nad3",
					},
					{
						Name:    "otherinterface",
						Network: "nad4",
					},
				}
				dpuServiceConfiguration.SetManagedFields(nil)
				dpuServiceConfiguration.SetGroupVersionKind(dpuservicev1.DPUServiceConfigurationGroupVersionKind)
				Expect(testClient.Patch(ctx, dpuServiceConfiguration, client.Apply, client.ForceOwnership, client.FieldOwner(DPUDeploymentControllerName))).To(Succeed())

				versionDigest := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)
				Expect(originalVersionDigest).ToNot(Equal(versionDigest))
				By("checking that the DPUServiceInterfaces are updated")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(2))

					// Validate that these are the same objects
					for _, serviceInterface := range gotDPUServiceInterfaceList.Items {
						g.Expect(firstDPUServiceInterfaceUIDs).To(ContainElement(serviceInterface.UID))
					}

					By("checking the object metadata")
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						g.Expect(dpuServiceInterface.Labels).To(HaveLen(2))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpudeployment-service", "someservice"))
						g.Expect(dpuServiceInterface.Annotations).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpuservice-version", versionDigest))
						g.Expect(dpuServiceInterface.OwnerReferences).To(ContainElement(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceInterfaceSpec, 0, len(gotDPUServiceInterfaceList.Items))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						specs = append(specs, dpuServiceInterface.Spec)
					}
					g.Expect(specs).To(ConsistOf([]dpuservicev1.DPUServiceInterfaceSpec{
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", originalVersionDigest),
												ServiceInterfaceInterfaceNameLabel: "some_interface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", originalVersionDigest),
												Network:       "nad3",
												InterfaceName: "some_interface",
											},
										},
									},
								},
							},
						},
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", originalVersionDigest),
												ServiceInterfaceInterfaceNameLabel: "otherinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", originalVersionDigest),
												Network:       "nad4",
												InterfaceName: "otherinterface",
											},
										},
									},
								},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should create new DPUServiceInterfaces on update of disruptive DPUServiceConfiguration", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "someinterface",
						Network: "nad1",
					},
					{
						Name:    "otherinterface",
						Network: "nad2",
					},
				}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				versionDigest := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
					{
						NameSuffix: "dpuset1",
						DPUNodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"nodekey1": "nodevalue1",
							},
						},
					},
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("retrieving the initial DPUService")
				var gotInitialDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					gotInitialDPUService = &dpuServiceList.Items[0]
					g.Expect(gotInitialDPUService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("waiting for the initial DPUServiceInterface to be applied")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(2))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUServiceConfiguration object and checking the outcome")
				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceConfiguration), dpuServiceConfiguration)).To(Succeed())
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "someinterface",
						Network: "nad3",
					},
					{
						Name:    "otherinterface",
						Network: "nad4",
					},
				}
				dpuServiceConfiguration.SetManagedFields(nil)
				dpuServiceConfiguration.SetGroupVersionKind(dpuservicev1.DPUServiceConfigurationGroupVersionKind)
				Expect(testClient.Patch(ctx, dpuServiceConfiguration, client.Apply, client.ForceOwnership, client.FieldOwner(DPUDeploymentControllerName))).To(Succeed())

				versionDigest2 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)
				Expect(versionDigest).ToNot(Equal(versionDigest2))

				By("retrieving the new DPUService")
				var gotDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(2))
					for _, dpuService := range gotDPUServiceList.Items {
						if dpuService.GetAnnotations()[dpuServiceVersionAnnotationKey] == versionDigest2 {
							gotDPUService = &dpuService
						}
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("checking that the old DPUServiceInterfaces co-exist with the new ones until the current DPUService becomes ready")
				Eventually(func(g Gomega) {
					instancesThatShouldExistPerVersionDigest := map[string]int{
						versionDigest:  2,
						versionDigest2: 2,
					}
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(4))

					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						g.Expect(dpuServiceInterface.Labels).To(HaveLen(2))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpudeployment-service", "someservice"))
						g.Expect(dpuServiceInterface.OwnerReferences).To(ContainElement(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))

						versionAnnotationKey := "svc.dpu.nvidia.com/dpuservice-version"
						g.Expect(dpuServiceInterface.Annotations).To(HaveKey(versionAnnotationKey))
						versionAnnotationValue := dpuServiceInterface.Annotations["svc.dpu.nvidia.com/dpuservice-version"]
						g.Expect(instancesThatShouldExistPerVersionDigest).To(HaveKey(versionAnnotationValue))
						instancesThatShouldExistPerVersionDigest[versionAnnotationValue]--
					}
					for k := range instancesThatShouldExistPerVersionDigest {
						g.Expect(instancesThatShouldExistPerVersionDigest[k]).To(BeZero())
					}

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceInterfaceSpec, 0, len(gotDPUServiceInterfaceList.Items))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						specs = append(specs, dpuServiceInterface.Spec)
					}
					g.Expect(specs).To(ConsistOf([]dpuservicev1.DPUServiceInterfaceSpec{
						// Old
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotInitialDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												ServiceInterfaceInterfaceNameLabel: "someinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												Network:       "nad1",
												InterfaceName: "someinterface",
											},
										},
									},
								},
							},
						},
						// Old
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotInitialDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												ServiceInterfaceInterfaceNameLabel: "otherinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												Network:       "nad2",
												InterfaceName: "otherinterface",
											},
										},
									},
								},
							},
						},
						// New
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												ServiceInterfaceInterfaceNameLabel: "someinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												Network:       "nad3",
												InterfaceName: "someinterface",
											},
										},
									},
								},
							},
						},
						// New
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												ServiceInterfaceInterfaceNameLabel: "otherinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												Network:       "nad4",
												InterfaceName: "otherinterface",
											},
										},
									},
								},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).MustPassRepeatedly(10).Should(Succeed())

				By("Marking the DPUService ready")
				patcher := patch.NewSerialPatcher(gotDPUService, testClient)
				gotDPUService.Status.Conditions = []metav1.Condition{
					{
						Type:               string(conditions.TypeReady),
						Status:             metav1.ConditionTrue,
						Reason:             string(conditions.ReasonSuccess),
						LastTransitionTime: metav1.NewTime(time.Now()),
						ObservedGeneration: gotDPUService.Generation,
					},
				}
				Expect(patcher.Patch(ctx, gotDPUService, patch.WithFieldOwner("test"))).To(Succeed())

				By("checking that old DPUServiceInterfaces are not deleted until DPUSet is ready")
				Consistently(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(4))
				}).WithTimeout(5 * time.Second).Should(Succeed())

				By("marking the DPUSet ready")
				gotDPUSetList := &provisioningv1.DPUSetList{}
				Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
				Expect(gotDPUSetList.Items).ToNot(BeEmpty())
				for _, dpuSet := range gotDPUSetList.Items {
					dpuSet.Status.Conditions = []metav1.Condition{
						{
							Type:               string(conditions.TypeReady),
							Status:             metav1.ConditionTrue,
							Reason:             string(conditions.ReasonSuccess),
							LastTransitionTime: metav1.NewTime(time.Now()),
							ObservedGeneration: dpuSet.Generation,
						},
					}
					dpuSet.SetGroupVersionKind(provisioningv1.DPUSetGroupVersionKind)
					dpuSet.SetManagedFields(nil)
					Expect(testClient.Status().Patch(ctx, &dpuSet, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				By("checking that the DPUServiceInterfaces are updated")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(2))

					By("checking the object metadata")
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						g.Expect(dpuServiceInterface.Labels).To(HaveLen(2))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpudeployment-service", "someservice"))
						g.Expect(dpuServiceInterface.Annotations).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpuservice-version", versionDigest2))
						g.Expect(dpuServiceInterface.OwnerReferences).To(ContainElement(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceInterfaceSpec, 0, len(gotDPUServiceInterfaceList.Items))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						specs = append(specs, dpuServiceInterface.Spec)
					}
					g.Expect(specs).To(ConsistOf([]dpuservicev1.DPUServiceInterfaceSpec{
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												ServiceInterfaceInterfaceNameLabel: "someinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												Network:       "nad3",
												InterfaceName: "someinterface",
											},
										},
									},
								},
							},
						},
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												ServiceInterfaceInterfaceNameLabel: "otherinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												Network:       "nad4",
												InterfaceName: "otherinterface",
											},
										},
									},
								},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should not delete the old DPUServiceInterfaces on update of disruptive DPUServiceConfiguration "+
				"that changes the name of an interface", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "someinterface",
						Network: "nad1",
					},
					{
						Name:    "otherinterface",
						Network: "nad2",
					},
				}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := getMinimalDPUServiceTemplate(testNS.Name)
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)

				versionDigest := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("retrieving the initial DPUService")
				var gotInitialDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					gotInitialDPUService = &dpuServiceList.Items[0]
					g.Expect(gotInitialDPUService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("waiting for the initial DPUServiceInterface to be applied")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(2))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUServiceConfiguration object and checking the outcome")
				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceConfiguration), dpuServiceConfiguration)).To(Succeed())
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "newinterface",
						Network: "nad3",
					},
					{
						Name:    "otherinterface",
						Network: "nad4",
					},
				}
				dpuServiceConfiguration.SetManagedFields(nil)
				dpuServiceConfiguration.SetGroupVersionKind(dpuservicev1.DPUServiceConfigurationGroupVersionKind)
				Expect(testClient.Patch(ctx, dpuServiceConfiguration, client.Apply, client.ForceOwnership, client.FieldOwner(DPUDeploymentControllerName))).To(Succeed())

				versionDigest2 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)
				Expect(versionDigest).ToNot(Equal(versionDigest2))

				By("retrieving the new DPUService")
				var gotDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(2))
					for _, dpuService := range gotDPUServiceList.Items {
						if dpuService.GetAnnotations()[dpuServiceVersionAnnotationKey] == versionDigest2 {
							gotDPUService = &dpuService
						}
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("checking that the old DPUServiceInterfaces co-exist with the new ones until the current DPUService becomes ready")
				Eventually(func(g Gomega) {
					instancesThatShouldExistPerVersionDigest := map[string]int{
						versionDigest:  2,
						versionDigest2: 2,
					}
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(4))

					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						g.Expect(dpuServiceInterface.Labels).To(HaveLen(2))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpudeployment-service", "someservice"))
						g.Expect(dpuServiceInterface.OwnerReferences).To(ContainElement(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))

						versionAnnotationKey := "svc.dpu.nvidia.com/dpuservice-version"
						g.Expect(dpuServiceInterface.Annotations).To(HaveKey(versionAnnotationKey))
						versionAnnotationValue := dpuServiceInterface.Annotations["svc.dpu.nvidia.com/dpuservice-version"]
						g.Expect(instancesThatShouldExistPerVersionDigest).To(HaveKey(versionAnnotationValue))
						instancesThatShouldExistPerVersionDigest[versionAnnotationValue]--
					}
					for k := range instancesThatShouldExistPerVersionDigest {
						g.Expect(instancesThatShouldExistPerVersionDigest[k]).To(BeZero())
					}

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceInterfaceSpec, 0, len(gotDPUServiceInterfaceList.Items))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						specs = append(specs, dpuServiceInterface.Spec)
					}
					g.Expect(specs).To(ConsistOf([]dpuservicev1.DPUServiceInterfaceSpec{
						// Old
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotInitialDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												ServiceInterfaceInterfaceNameLabel: "someinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												Network:       "nad1",
												InterfaceName: "someinterface",
											},
										},
									},
								},
							},
						},
						// Old
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotInitialDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												ServiceInterfaceInterfaceNameLabel: "otherinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												Network:       "nad2",
												InterfaceName: "otherinterface",
											},
										},
									},
								},
							},
						},
						// New
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												ServiceInterfaceInterfaceNameLabel: "newinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												Network:       "nad3",
												InterfaceName: "newinterface",
											},
										},
									},
								},
							},
						},
						// New
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												ServiceInterfaceInterfaceNameLabel: "otherinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												Network:       "nad4",
												InterfaceName: "otherinterface",
											},
										},
									},
								},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).MustPassRepeatedly(10).Should(Succeed())

				By("Marking the DPUService ready")
				patcher := patch.NewSerialPatcher(gotDPUService, testClient)
				gotDPUService.Status.Conditions = []metav1.Condition{
					{
						Type:               string(conditions.TypeReady),
						Status:             metav1.ConditionTrue,
						Reason:             string(conditions.ReasonSuccess),
						LastTransitionTime: metav1.NewTime(time.Now()),
						ObservedGeneration: gotDPUService.Generation,
					},
				}
				Expect(patcher.Patch(ctx, gotDPUService, patch.WithFieldOwner("test"))).To(Succeed())

				By("checking that the DPUServiceInterfaces are updated")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(2))

					By("checking the object metadata")
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						g.Expect(dpuServiceInterface.Labels).To(HaveLen(2))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpudeployment-service", "someservice"))
						g.Expect(dpuServiceInterface.Annotations).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpuservice-version", versionDigest2))
						g.Expect(dpuServiceInterface.OwnerReferences).To(ContainElement(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceInterfaceSpec, 0, len(gotDPUServiceInterfaceList.Items))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						specs = append(specs, dpuServiceInterface.Spec)
					}
					g.Expect(specs).To(ConsistOf([]dpuservicev1.DPUServiceInterfaceSpec{
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												ServiceInterfaceInterfaceNameLabel: "newinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												Network:       "nad3",
												InterfaceName: "newinterface",
											},
										},
									},
								},
							},
						},
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												ServiceInterfaceInterfaceNameLabel: "otherinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest2),
												Network:       "nad4",
												InterfaceName: "otherinterface",
											},
										},
									},
								},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should not delete any of the DPUServiceInterfaces associated with service 2 on update of disruptive "+
				"DPUServiceConfiguration that changes the name of an interface that is associated with service 1", func() {
				By("Creating the dependencies for service 1")
				dpuServiceConfiguration1 := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration1.Name = "service-1"
				dpuServiceConfiguration1.Spec.DeploymentServiceName = "service-1"
				dpuServiceConfiguration1.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "someinterface",
						Network: "nad1",
					},
					{
						Name:    "otherinterface",
						Network: "nad2",
					},
				}
				Expect(testClient.Create(ctx, dpuServiceConfiguration1)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration1)

				dpuServiceTemplate1 := getMinimalDPUServiceTemplate(testNS.Name)
				dpuServiceTemplate1.Name = "service-1"
				dpuServiceTemplate1.Spec.DeploymentServiceName = "service-1"
				Expect(testClient.Create(ctx, dpuServiceTemplate1)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate1)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate1)

				versionDigest1 := calculateDPUServiceVersionDigest(dpuServiceConfiguration1, dpuServiceTemplate1)

				By("Creating the dependencies for service 2")
				dpuServiceConfiguration2 := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration2.Name = "service-2"
				dpuServiceConfiguration2.Spec.DeploymentServiceName = "service-2"
				dpuServiceConfiguration2.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "if1",
						Network: "nad3",
					},
					{
						Name:    "if2",
						Network: "nad4",
					},
				}
				Expect(testClient.Create(ctx, dpuServiceConfiguration2)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration2)

				dpuServiceTemplate2 := getMinimalDPUServiceTemplate(testNS.Name)
				dpuServiceTemplate2.Name = "service-2"
				dpuServiceTemplate2.Spec.DeploymentServiceName = "service-2"
				Expect(testClient.Create(ctx, dpuServiceTemplate2)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate2)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate2)

				versionDigest2 := calculateDPUServiceVersionDigest(dpuServiceConfiguration2, dpuServiceTemplate2)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.Services = map[string]dpuservicev1.DPUDeploymentServiceConfiguration{
					"service-1": {
						ServiceTemplate:      dpuServiceTemplate1.Name,
						ServiceConfiguration: dpuServiceConfiguration1.Name,
					},
					"service-2": {
						ServiceTemplate:      dpuServiceTemplate2.Name,
						ServiceConfiguration: dpuServiceConfiguration2.Name,
					},
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("retrieving the initial DPUServices and DPUServiceInterfaces")
				gotInitialDPUServices := make(map[string]dpuservicev1.DPUService)
				gotInitialDPUServiceInterfaces := make(map[string][]dpuservicev1.DPUServiceInterface)
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(2))
					for _, dpuService := range dpuServiceList.Items {
						versionAnnotationKey := "svc.dpu.nvidia.com/dpuservice-version"
						g.Expect(dpuService.Annotations).To(HaveKey(versionAnnotationKey))
						gotInitialDPUServices[dpuService.Annotations[versionAnnotationKey]] = dpuService
					}

					dpuServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, dpuServiceInterfaceList)).To(Succeed())
					g.Expect(dpuServiceInterfaceList.Items).To(HaveLen(4))
					for _, dpuServiceInterface := range dpuServiceInterfaceList.Items {
						versionAnnotationKey := "svc.dpu.nvidia.com/dpuservice-version"
						g.Expect(dpuServiceInterface.Annotations).To(HaveKey(versionAnnotationKey))
						gotInitialDPUServiceInterfaces[dpuServiceInterface.Annotations[versionAnnotationKey]] = append(gotInitialDPUServiceInterfaces[dpuServiceInterface.Annotations[versionAnnotationKey]], dpuServiceInterface)
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("waiting for the initial DPUServiceInterfaces to be applied")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(4))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUServiceConfiguration object and checking the outcome")
				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceConfiguration1), dpuServiceConfiguration1)).To(Succeed())
				dpuServiceConfiguration1.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "newnameif1",
						Network: "nad15",
					},
					{
						Name:    "newnameif2",
						Network: "nad23",
					},
				}
				dpuServiceConfiguration1.SetManagedFields(nil)
				dpuServiceConfiguration1.SetGroupVersionKind(dpuservicev1.DPUServiceConfigurationGroupVersionKind)
				Expect(testClient.Patch(ctx, dpuServiceConfiguration1, client.Apply, client.ForceOwnership, client.FieldOwner(DPUDeploymentControllerName))).To(Succeed())

				versionDigest1b := calculateDPUServiceVersionDigest(dpuServiceConfiguration1, dpuServiceTemplate1)
				Expect(versionDigest1b).ToNot(Equal(versionDigest1))

				By("retrieving the updated DPUServices")
				gotUpdatedDPUServices := make(map[string]dpuservicev1.DPUService)
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(3))
					for _, dpuService := range dpuServiceList.Items {
						versionAnnotationKey := "svc.dpu.nvidia.com/dpuservice-version"
						g.Expect(dpuService.Annotations).To(HaveKey(versionAnnotationKey))
						gotUpdatedDPUServices[dpuService.Annotations[versionAnnotationKey]] = dpuService
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("checking that the old DPUServiceInterfaces co-exist with the new ones until the current DPUService becomes ready")
				Eventually(func(g Gomega) {
					instancesThatShouldExistPerVersionDigest := map[string]int{
						versionDigest1:  2,
						versionDigest2:  2,
						versionDigest1b: 2,
					}
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(6))

					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						g.Expect(dpuServiceInterface.Labels).To(HaveLen(2))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						serviceName := dpuServiceInterface.Labels[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey]
						g.Expect(dpuDeployment.Spec.Services).To(HaveKey(serviceName))
						g.Expect(dpuServiceInterface.OwnerReferences).To(ContainElement(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))

						versionAnnotationKey := "svc.dpu.nvidia.com/dpuservice-version"
						g.Expect(dpuServiceInterface.Annotations).To(HaveKey(versionAnnotationKey))
						versionAnnotationValue := dpuServiceInterface.Annotations["svc.dpu.nvidia.com/dpuservice-version"]
						g.Expect(instancesThatShouldExistPerVersionDigest).To(HaveKey(versionAnnotationValue))
						instancesThatShouldExistPerVersionDigest[versionAnnotationValue]--
					}
					for k := range instancesThatShouldExistPerVersionDigest {
						g.Expect(instancesThatShouldExistPerVersionDigest[k]).To(BeZero())
					}

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceInterfaceSpec, 0, len(gotDPUServiceInterfaceList.Items))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						specs = append(specs, dpuServiceInterface.Spec)
					}
					g.Expect(specs).To(ConsistOf([]dpuservicev1.DPUServiceInterfaceSpec{
						// service 2 - intact
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-service-2-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotInitialDPUServices[versionDigest2].Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest2),
												ServiceInterfaceInterfaceNameLabel: "if1",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest2),
												Network:       "nad3",
												InterfaceName: "if1",
											},
										},
									},
								},
							},
						},
						// service 2 - intact
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-service-2-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotInitialDPUServices[versionDigest2].Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest2),
												ServiceInterfaceInterfaceNameLabel: "if2",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest2),
												Network:       "nad4",
												InterfaceName: "if2",
											},
										},
									},
								},
							},
						},
						// service 1 - old
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-service-1-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotInitialDPUServices[versionDigest1].Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1),
												ServiceInterfaceInterfaceNameLabel: "someinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1),
												Network:       "nad1",
												InterfaceName: "someinterface",
											},
										},
									},
								},
							},
						},
						// service 1 - old
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-service-1-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotInitialDPUServices[versionDigest1].Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1),
												ServiceInterfaceInterfaceNameLabel: "otherinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1),
												Network:       "nad2",
												InterfaceName: "otherinterface",
											},
										},
									},
								},
							},
						},
						// service 1 - new
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-service-1-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotUpdatedDPUServices[versionDigest1b].Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1b),
												ServiceInterfaceInterfaceNameLabel: "newnameif1",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1b),
												Network:       "nad15",
												InterfaceName: "newnameif1",
											},
										},
									},
								},
							},
						},
						// service 1 - new
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-service-1-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotUpdatedDPUServices[versionDigest1b].Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1b),
												ServiceInterfaceInterfaceNameLabel: "newnameif2",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1b),
												Network:       "nad23",
												InterfaceName: "newnameif2",
											},
										},
									},
								},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).MustPassRepeatedly(10).Should(Succeed())

				By("Marking the DPUService ready")
				currentDPUService := gotUpdatedDPUServices[versionDigest1b]
				patcher := patch.NewSerialPatcher(&currentDPUService, testClient)
				currentDPUService.Status.Conditions = []metav1.Condition{
					{
						Type:               string(conditions.TypeReady),
						Status:             metav1.ConditionTrue,
						Reason:             string(conditions.ReasonSuccess),
						LastTransitionTime: metav1.NewTime(time.Now()),
						ObservedGeneration: currentDPUService.Generation,
					},
				}
				Expect(patcher.Patch(ctx, &currentDPUService, patch.WithFieldOwner("test"))).To(Succeed())

				By("checking that the DPUServiceInterfaces are updated")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(4))

					By("checking the object metadata")
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						g.Expect(dpuServiceInterface.Labels).To(HaveLen(2))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						serviceName := dpuServiceInterface.Labels[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey]
						g.Expect(dpuDeployment.Spec.Services).To(HaveKey(serviceName))
						g.Expect(dpuServiceInterface.Annotations).To(HaveKey("svc.dpu.nvidia.com/dpuservice-version"))
						g.Expect(dpuServiceInterface.OwnerReferences).To(ContainElement(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("Checking that original objects associated with service-2 are not deleted")
					for _, originalDPUServiceInterface := range gotInitialDPUServiceInterfaces[versionDigest2] {
						var found bool
						for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
							if originalDPUServiceInterface.UID == dpuServiceInterface.UID {
								found = true
							}
						}
						g.Expect(found).To(BeTrue())
					}

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceInterfaceSpec, 0, len(gotDPUServiceInterfaceList.Items))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						specs = append(specs, dpuServiceInterface.Spec)
					}
					g.Expect(specs).To(ConsistOf([]dpuservicev1.DPUServiceInterfaceSpec{
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-service-2-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotInitialDPUServices[versionDigest2].Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest2),
												ServiceInterfaceInterfaceNameLabel: "if1",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest2),
												Network:       "nad3",
												InterfaceName: "if1",
											},
										},
									},
								},
							},
						},
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-service-2-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotInitialDPUServices[versionDigest2].Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest2),
												ServiceInterfaceInterfaceNameLabel: "if2",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest2),
												Network:       "nad4",
												InterfaceName: "if2",
											},
										},
									},
								},
							},
						},
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-service-1-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotUpdatedDPUServices[versionDigest1b].Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1b),
												ServiceInterfaceInterfaceNameLabel: "newnameif1",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1b),
												Network:       "nad15",
												InterfaceName: "newnameif1",
											},
										},
									},
								},
							},
						},
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-service-1-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotUpdatedDPUServices[versionDigest1b].Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1b),
												ServiceInterfaceInterfaceNameLabel: "newnameif2",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1b),
												Network:       "nad23",
												InterfaceName: "newnameif2",
											},
										},
									},
								},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should not create new DPUServiceInterfaces, when service is disruptive, on update of the .spec.dpuClusterSelector in the DPUDeployment", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "someinterface",
						Network: "nad1",
					},
				}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				versionDigest := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

				By("Creating the DPUDeployment with initial DPUClusterSelector")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
					{
						NameSuffix: "set1",
						DPUClusterSelector: map[string]string{
							"region": "us-west",
						},
					},
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("waiting for the initial DPUServiceInterface to be applied")
				var initialDPUServiceInterfaceUID types.UID
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(1))
					initialDPUServiceInterfaceUID = gotDPUServiceInterfaceList.Items[0].UID
					g.Expect(gotDPUServiceInterfaceList.Items[0].Annotations).To(HaveKeyWithValue(dpuServiceVersionAnnotationKey, versionDigest))
					g.Expect(gotDPUServiceInterfaceList.Items[0].Spec.DPUClusterSelector).To(BeComparableTo(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "region",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"us-west"},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUClusterSelector in the DPUDeployment by updating DPUSets")
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)
				dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
					{
						NameSuffix: "set1",
						DPUClusterSelector: map[string]string{
							"region": "us-west",
						},
					},
					{
						NameSuffix: "set2",
						DPUClusterSelector: map[string]string{
							"region": "us-east",
						},
					},
				}
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner("test"))).To(Succeed())

				By("checking that the DPUServiceInterface is NOT recreated but updated in place")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(1))

					dpuServiceInterface := gotDPUServiceInterfaceList.Items[0]
					g.Expect(dpuServiceInterface.UID).To(Equal(initialDPUServiceInterfaceUID))
					g.Expect(dpuServiceInterface.Annotations).To(HaveKeyWithValue(dpuServiceVersionAnnotationKey, versionDigest))

					By("verifying the DPUClusterSelector is updated with aggregated values")
					g.Expect(dpuServiceInterface.Spec.DPUClusterSelector).To(BeComparableTo(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "region",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"us-east", "us-west"},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should delete DPUServiceInterfaces that are no longer part of the DPUServiceConfiguration", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Spec.UpgradePolicy = dpuservicev1.UpgradePolicy{ApplyNodeEffect: ptr.To(false)}
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "someinterface",
						Network: "nad1",
					},
					{
						Name:    "otherinterface",
						Network: "nad2",
					},
				}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("retrieving the DPUService")
				var gotDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					gotDPUService = &dpuServiceList.Items[0]
					g.Expect(gotDPUService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("waiting for the initial DPUServiceInterface to be applied")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(2))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUServiceConfiguration object and checking the outcome")
				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceConfiguration), dpuServiceConfiguration)).To(Succeed())
				versionDigest := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "someinterface",
						Network: "nad1",
					},
				}
				dpuServiceConfiguration.SetManagedFields(nil)
				dpuServiceConfiguration.SetGroupVersionKind(dpuservicev1.DPUServiceConfigurationGroupVersionKind)
				Expect(testClient.Patch(ctx, dpuServiceConfiguration, client.Apply, client.ForceOwnership, client.FieldOwner(DPUDeploymentControllerName))).To(Succeed())

				By("Marking the DPUService ready")
				patcher := patch.NewSerialPatcher(gotDPUService, testClient)
				gotDPUService.Status.Conditions = []metav1.Condition{
					{
						Type:               string(conditions.TypeReady),
						Status:             metav1.ConditionTrue,
						Reason:             string(conditions.ReasonSuccess),
						LastTransitionTime: metav1.NewTime(time.Now()),
						ObservedGeneration: gotDPUService.Generation,
					},
				}
				Expect(patcher.Patch(ctx, gotDPUService, patch.WithFieldOwner("test"))).To(Succeed())

				By("checking that the DPUServiceInterfaces are updated")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(1))

					By("checking the object metadata")
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						g.Expect(dpuServiceInterface.Labels).To(HaveLen(2))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpudeployment-service", "someservice"))
						g.Expect(dpuServiceInterface.OwnerReferences).To(ContainElement(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceInterfaceSpec, 0, len(gotDPUServiceInterfaceList.Items))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						specs = append(specs, dpuServiceInterface.Spec)
					}
					g.Expect(specs).To(ConsistOf([]dpuservicev1.DPUServiceInterfaceSpec{
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												ServiceInterfaceInterfaceNameLabel: "someinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												Network:       "nad1",
												InterfaceName: "someinterface",
											},
										},
									},
								},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should create new DPUServiceInterfaces on update of the DPUServiceConfiguration", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Spec.UpgradePolicy = dpuservicev1.UpgradePolicy{ApplyNodeEffect: ptr.To(false)}
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "someinterface",
						Network: "nad1",
					},
				}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("retrieving the DPUService")
				var gotDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					dpuServiceList := getDPUServiceList()
					g.Expect(dpuServiceList.Items).To(HaveLen(1))
					gotDPUService = &dpuServiceList.Items[0]
					g.Expect(gotDPUService).ToNot(BeNil())
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("waiting for the initial DPUServiceInterface to be applied")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(1))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUServiceConfiguration object and checking the outcome")
				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceConfiguration), dpuServiceConfiguration)).To(Succeed())
				versionDigest := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "someinterface",
						Network: "nad1",
					},
					{
						Name:    "otherinterface",
						Network: "nad2",
					},
				}
				dpuServiceConfiguration.SetManagedFields(nil)
				dpuServiceConfiguration.SetGroupVersionKind(dpuservicev1.DPUServiceConfigurationGroupVersionKind)
				Expect(testClient.Patch(ctx, dpuServiceConfiguration, client.Apply, client.ForceOwnership, client.FieldOwner(DPUDeploymentControllerName))).To(Succeed())

				By("checking that the DPUServiceInterfaces are updated")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(2))

					By("checking the object metadata")
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						g.Expect(dpuServiceInterface.Labels).To(HaveLen(2))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						g.Expect(dpuServiceInterface.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpudeployment-service", "someservice"))
						g.Expect(dpuServiceInterface.OwnerReferences).To(ContainElement(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceInterfaceSpec, 0, len(gotDPUServiceInterfaceList.Items))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						specs = append(specs, dpuServiceInterface.Spec)
					}
					g.Expect(specs).To(ConsistOf([]dpuservicev1.DPUServiceInterfaceSpec{
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												ServiceInterfaceInterfaceNameLabel: "someinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												Network:       "nad1",
												InterfaceName: "someinterface",
											},
										},
									},
								},
							},
						},
						{
							Template: dpuservicev1.ServiceInterfaceSetSpecTemplate{
								Spec: dpuservicev1.ServiceInterfaceSetSpec{
									NodeSelector: &metav1.LabelSelector{
										MatchExpressions: []metav1.LabelSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{gotDPUService.Name},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: metav1.LabelSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
									Template: dpuservicev1.ServiceInterfaceSpecTemplate{
										ObjectMeta: dpuservicev1.ObjectMeta{
											Labels: map[string]string{
												dpuservicev1.DPFServiceIDLabelKey:  getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												ServiceInterfaceInterfaceNameLabel: "otherinterface",
											},
										},
										Spec: dpuservicev1.ServiceInterfaceSpec{
											InterfaceType: dpuservicev1.InterfaceTypeService,
											Service: &dpuservicev1.ServiceDef{
												ServiceID:     getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest),
												Network:       "nad2",
												InterfaceName: "otherinterface",
											},
										},
									},
								},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should recreate the DPUServiceInterfaces on manual delete of the DPUServiceInterfaces", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{
					{
						Name:    "someinterface",
						Network: "nad1",
					},
				}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("waiting for the initial DPUServiceInterface to be applied")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(1))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("manually deleting the DPUServiceInterface")
				Consistently(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					if len(gotDPUServiceInterfaceList.Items) == 0 {
						return
					}
					g.Expect(testutils.CleanupAndWait(ctx, testClient, &gotDPUServiceInterfaceList.Items[0])).To(Succeed())
				}).WithTimeout(5 * time.Second).Should(Succeed())

				By("checking that the DPUServiceInterface are created")
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(1))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
		})
		Context("When checking reconcileDPUServices()", func() {
			BeforeEach(func() {
				By("Creating the dependencies")
				bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

				dpuFlavor := getMinimalDPUFlavor(testNS.Name)
				Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

				DeferCleanup(cleanDPUDeploymentDerivatives, testNS.Name)
			})
			Context("dependency revisions", func() {
				var deployment *dpuservicev1.DPUDeployment
				var dependencies *dpuDeploymentDependencies
				var nodeLabels map[string]string
				var patched map[string]dpuServiceStatus
				var runServices func(client.Client)
				var runInterfaces func()
				BeforeEach(func() {
					ns := testNS
					deployment = getMinimalDPUDeployment(ns.Name)
					deployment.UID = types.UID("dependency-test-deployment")
					deployment.Spec.RevisionHistoryLimit = ptr.To[int32](10)
					deployment.Spec.Services = map[string]dpuservicev1.DPUDeploymentServiceConfiguration{}
					dependencies = &dpuDeploymentDependencies{
						DPUServiceConfigurations: map[string]*dpuservicev1.DPUServiceConfiguration{},
						DPUServiceTemplates:      map[string]*dpuservicev1.DPUServiceTemplate{},
					}
					for _, name := range []string{"producer", "consumer", "leaf"} {
						cfg := getMinimalDPUServiceConfiguration(ns.Name)
						cfg.Spec.DeploymentServiceName = name
						cfg.Spec.UpgradePolicy.ApplyNodeEffect = ptr.To(name == "producer")
						cfg.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{{
							Name:    "if1",
							Network: "nad1",
						}}
						dependencies.DPUServiceConfigurations[name] = cfg
						tmpl := getMinimalDPUServiceTemplate(ns.Name)
						tmpl.Spec.DeploymentServiceName = name
						dependencies.DPUServiceTemplates[name] = tmpl
						deployment.Spec.Services[name] = dpuservicev1.DPUDeploymentServiceConfiguration{
							ServiceConfiguration: name,
							ServiceTemplate:      name,
						}
					}
					consumer := deployment.Spec.Services["consumer"]
					consumer.DependsOn = []dpuservicev1.LocalObjectDependency{{
						Name: "producer",
					}}
					deployment.Spec.Services["consumer"] = consumer
					leaf := deployment.Spec.Services["leaf"]
					leaf.DependsOn = []dpuservicev1.LocalObjectDependency{{
						Name: "consumer",
					}}
					deployment.Spec.Services["leaf"] = leaf
					for name, dependency := range map[string]string{"consumer": "producer", "leaf": "consumer"} {
						dependencies.DPUServiceConfigurations[name].Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{
							Raw: []byte(fmt.Sprintf(`{"dependencyName":"{{ .Services.%s.Name }}"}`, dependency)),
						}
					}
					runServices = func(c client.Client) {
						// The original controller orders revisions by second-precision creation time.
						// Keep successive test revisions distinct without changing that policy.
						if patched != nil {
							Eventually(func() bool {
								for _, status := range patched {
									if time.Now().Unix() <= status.service.CreationTimestamp.Unix() {
										return false
									}
								}
								return true
							}).WithTimeout(30 * time.Second).WithPolling(10 * time.Millisecond).Should(BeTrue())
						}
						nodeLabels = map[string]string{}
						var err error
						fresh := *dependencies
						fresh.DPUServiceConfigurations = make(map[string]*dpuservicev1.DPUServiceConfiguration, len(dependencies.DPUServiceConfigurations))
						for name, config := range dependencies.DPUServiceConfigurations {
							fresh.DPUServiceConfigurations[name] = config.DeepCopy()
						}
						_, patched, _, err = reconcileDPUServices(ctx, c, deployment, &fresh, nodeLabels)
						Expect(err).NotTo(HaveOccurred())
					}
					runInterfaces = func() {
						_, _, err := reconcileDPUServiceInterfaces(ctx, testClient, testManager.GetScheme(), deployment, dependencies, nodeLabels, patched)
						Expect(err).NotTo(HaveOccurred())
						for name, status := range patched {
							Expect(status.service.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(deployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
							for _, reference := range status.service.Spec.Interfaces {
								iface := &dpuservicev1.DPUServiceInterface{}
								Expect(testClient.Get(ctx, client.ObjectKey{
									Namespace: ns.Name,
									Name:      reference,
								}, iface)).To(Succeed())
								owner := metav1.NewControllerRef(status.service, dpuservicev1.DPUServiceGroupVersionKind)
								owner.Controller = ptr.To(false)
								owner.BlockOwnerDeletion = ptr.To(false)
								Expect(iface.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(deployment, dpuservicev1.DPUDeploymentGroupVersionKind), *owner))
								Expect(iface.Spec.Template.Spec.NodeSelector).To(Equal(&metav1.LabelSelector{
									MatchExpressions: []metav1.LabelSelectorRequirement{
										{
											Key:      fmt.Sprintf("svc.dpu.nvidia.com/dpuservice-%s-version", name),
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{status.service.Name},
										},
										{
											Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{fmt.Sprintf("%s_%s", deployment.Namespace, deployment.Name)},
										},
									},
								}))
								Expect(iface.Annotations).To(HaveKeyWithValue(dpuServiceVersionAnnotationKey, status.service.Annotations[dpuServiceVersionAnnotationKey]))
							}
						}
					}
				})
				DescribeTable("should update a non-disruptive dependant in place during a producer rollout", func(serviceConfiguration dpuservicev1.ServiceConfiguration, interfaces []dpuservicev1.ServiceInterfaceTemplate, expectDigestChange bool) {
					By("Creating the services and interfaces")
					serviceConfig := dependencies.DPUServiceConfigurations["consumer"]
					serviceConfig.Spec.Interfaces = append(serviceConfig.Spec.Interfaces, dpuservicev1.ServiceInterfaceTemplate{
						Name:    "if2",
						Network: "nad2",
					})
					runServices(testClient)
					runInterfaces()
					By("Starting a disruptive producer update")
					dependencies.DPUServiceConfigurations["producer"].Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
						Labels: map[string]string{"version": "2"},
					}
					runServices(testClient)
					runInterfaces()
					Expect(patched["producer"].disruptive).To(BeTrue())
					initialDPUService := patched["consumer"].service.DeepCopy()
					initialLeafDPUService := patched["leaf"].service.DeepCopy()
					initialInterfaces := map[string]*dpuservicev1.DPUServiceInterface{}
					for _, name := range initialDPUService.Spec.Interfaces {
						iface := &dpuservicev1.DPUServiceInterface{}
						Expect(testClient.Get(ctx, client.ObjectKey{
							Namespace: deployment.Namespace,
							Name:      name,
						}, iface)).To(Succeed())
						initialInterfaces[iface.Spec.Template.Spec.Template.Spec.Service.InterfaceName] = iface
					}

					By("Updating the dependant configuration")
					if serviceConfiguration.HelmChart.Values != nil {
						serviceConfig.Spec.ServiceConfiguration.HelmChart.Values = serviceConfiguration.HelmChart.Values.DeepCopy()
					}
					serviceConfig.Spec.ServiceConfiguration.ServiceDaemonSet = serviceConfiguration.ServiceDaemonSet.DeepCopy()
					serviceConfig.Spec.ServiceConfiguration.Metadata = serviceConfiguration.Metadata.DeepCopy()
					if interfaces != nil {
						serviceConfig.Spec.Interfaces = interfaces
					}
					runServices(testClient)
					runInterfaces()
					By("Checking that the dependant and its own dependant retain their identities")
					currentDPUService := patched["consumer"].service
					Expect(currentDPUService.UID).To(Equal(initialDPUService.UID))
					Expect(currentDPUService.Spec.ServiceID).To(Equal(initialDPUService.Spec.ServiceID))
					Expect(currentDPUService.Spec.ServiceDaemonSet.NodeSelector).To(Equal(initialDPUService.Spec.ServiceDaemonSet.NodeSelector))
					Expect(currentDPUService.Annotations[dpuServiceDependenciesAnnotationKey]).To(Equal(initialDPUService.Annotations[dpuServiceDependenciesAnnotationKey]))
					if expectDigestChange {
						Expect(currentDPUService.Annotations[dpuServiceVersionAnnotationKey]).NotTo(Equal(initialDPUService.Annotations[dpuServiceVersionAnnotationKey]))
					} else {
						Expect(currentDPUService.Annotations[dpuServiceVersionAnnotationKey]).To(Equal(initialDPUService.Annotations[dpuServiceVersionAnnotationKey]))
						Expect(currentDPUService.Spec).To(Equal(initialDPUService.Spec))
					}
					Expect(patched["leaf"].service.UID).To(Equal(initialLeafDPUService.UID))
					Expect(patched["leaf"].service.Spec).To(Equal(initialLeafDPUService.Spec))

					By("Checking the configured values and metadata")
					expectedValues := map[string]string{}
					Expect(json.Unmarshal(serviceConfig.Spec.ServiceConfiguration.HelmChart.Values.Raw, &expectedValues)).To(Succeed())
					expectedValues["dependencyName"] = patched["producer"].service.Name
					values, err := json.Marshal(expectedValues)
					Expect(err).NotTo(HaveOccurred())
					Expect(currentDPUService.Spec.HelmChart.Values.Raw).To(MatchJSON(values))
					if daemonSet := serviceConfig.Spec.ServiceConfiguration.ServiceDaemonSet; daemonSet != nil {
						Expect(currentDPUService.Spec.ServiceDaemonSet.Annotations).To(Equal(daemonSet.Annotations))
						Expect(currentDPUService.Spec.ServiceDaemonSet.Resources).To(Equal(daemonSet.Resources))
						Expect(currentDPUService.Spec.ServiceDaemonSet.UpdateStrategy).To(Equal(daemonSet.UpdateStrategy))
					}
					if metadata := serviceConfig.Spec.ServiceConfiguration.Metadata; metadata != nil {
						for key, value := range metadata.Labels {
							Expect(currentDPUService.Labels).To(HaveKeyWithValue(key, value))
						}
						for key, value := range metadata.Annotations {
							Expect(currentDPUService.Annotations).To(HaveKeyWithValue(key, value))
						}
					}

					By("Checking interface reuse, creation, updates and deletion")
					expectedNetworks := map[string]string{}
					for _, iface := range serviceConfig.Spec.Interfaces {
						expectedNetworks[iface.Name] = iface.Network
					}
					Expect(currentDPUService.Spec.Interfaces).To(HaveLen(len(expectedNetworks)))
					actualNames := make([]string, 0, len(currentDPUService.Spec.Interfaces))
					for _, name := range currentDPUService.Spec.Interfaces {
						iface := &dpuservicev1.DPUServiceInterface{}
						Expect(testClient.Get(ctx, client.ObjectKey{
							Namespace: deployment.Namespace,
							Name:      name,
						}, iface)).To(Succeed())
						service := iface.Spec.Template.Spec.Template.Spec.Service
						Expect(service).NotTo(BeNil())
						Expect(expectedNetworks).To(HaveKeyWithValue(service.InterfaceName, service.Network))
						Expect(service.ServiceID).To(Equal(*currentDPUService.Spec.ServiceID))
						actualNames = append(actualNames, service.InterfaceName)
						if original, exists := initialInterfaces[service.InterfaceName]; exists {
							Expect(iface.UID).To(Equal(original.UID))
						}
					}
					Expect(actualNames).To(ConsistOf(slices.Collect(maps.Keys(expectedNetworks))))
					for name, iface := range initialInterfaces {
						if _, exists := expectedNetworks[name]; !exists {
							Expect(apierrors.IsNotFound(testClient.Get(ctx, client.ObjectKeyFromObject(iface), &dpuservicev1.DPUServiceInterface{}))).To(BeTrue())
						}
					}
				},
					Entry("Helm values", dpuservicev1.ServiceConfiguration{
						HelmChart: dpuservicev1.ServiceConfigurationHelmChart{
							Values: &runtime.RawExtension{Raw: []byte(`{"dependencyName":"{{ .Services.producer.Name }}","mode":"updated"}`)},
						},
					}, nil, true),
					Entry("DaemonSet annotations", dpuservicev1.ServiceConfiguration{
						ServiceDaemonSet: &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
							Annotations: map[string]string{"example.com/revision": "2"},
						},
					}, nil, true),
					Entry("DaemonSet resources", dpuservicev1.ServiceConfiguration{
						ServiceDaemonSet: &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
							Resources: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")},
						},
					}, nil, true),
					Entry("DaemonSet update strategy", dpuservicev1.ServiceConfiguration{
						ServiceDaemonSet: &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
							UpdateStrategy: &appsv1.DaemonSetUpdateStrategy{
								Type: appsv1.OnDeleteDaemonSetStrategyType,
							},
						},
					}, nil, true),
					Entry("service metadata only", dpuservicev1.ServiceConfiguration{
						Metadata: &dpuservicev1.ServiceMetadata{
							Labels:      map[string]string{"example.com/team": "network"},
							Annotations: map[string]string{"example.com/revision": "2"},
						},
					}, nil, false),
					Entry("adding an interface", dpuservicev1.ServiceConfiguration{}, []dpuservicev1.ServiceInterfaceTemplate{
						{
							Name:    "if1",
							Network: "nad1",
						},
						{
							Name:    "if2",
							Network: "nad2",
						},
						{
							Name:    "if3",
							Network: "nad3",
						},
					}, true),
					Entry("removing an interface", dpuservicev1.ServiceConfiguration{}, []dpuservicev1.ServiceInterfaceTemplate{
						{
							Name:    "if1",
							Network: "nad1",
						},
					}, true),
					Entry("changing an interface network", dpuservicev1.ServiceConfiguration{}, []dpuservicev1.ServiceInterfaceTemplate{
						{
							Name:    "if1",
							Network: "nad-updated",
						},
						{
							Name:    "if2",
							Network: "nad2",
						},
					}, true),
				)
				It("preserves the dependency snapshot while a static consumer's version is unchanged", func() {
					By("Creating the producer and dependant with static Helm values")
					delete(deployment.Spec.Services, "leaf")
					dependencies.DPUServiceConfigurations["consumer"].Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"port":8080}`)}
					runServices(testClient)
					runInterfaces()
					before := patched["consumer"].service.DeepCopy()
					producer := patched["producer"].service.Name
					By("Updating the producer without changing the dependant configuration")
					dependencies.DPUServiceConfigurations["producer"].Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
						Labels: map[string]string{"version": "2"},
					}
					runServices(testClient)
					runInterfaces()
					By("Checking that the unchanged configuration retains its dependency snapshot")
					consumer := patched["consumer"].service
					Expect(patched["producer"].service.Name).NotTo(Equal(producer))
					Expect(consumer.Annotations[dpuServiceDependenciesAnnotationKey]).To(MatchJSON(fmt.Sprintf(`{"producer":%q}`, producer)))
					Expect(consumer.Annotations[dpuServiceDependenciesAnnotationKey]).To(Equal(before.Annotations[dpuServiceDependenciesAnnotationKey]))
					Expect(consumer.Annotations[dpuServiceVersionAnnotationKey]).To(Equal(before.Annotations[dpuServiceVersionAnnotationKey]))
					Expect(consumer.UID).To(Equal(before.UID))
					Expect(consumer.Spec).To(Equal(before.Spec))
					By("Removing the dependency without changing the configuration")
					definition := deployment.Spec.Services["consumer"]
					definition.DependsOn = nil
					deployment.Spec.Services["consumer"] = definition
					runServices(testClient)
					runInterfaces()
					Expect(patched["consumer"].service.Annotations[dpuServiceDependenciesAnnotationKey]).To(Equal(before.Annotations[dpuServiceDependenciesAnnotationKey]))
					Expect(patched["consumer"].service.Spec).To(Equal(before.Spec))
					By("Recording the removed dependency with the next configuration update")
					dependencies.DPUServiceConfigurations["consumer"].Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"port":8081}`)}
					runServices(testClient)
					runInterfaces()
					Expect(patched["consumer"].service.Annotations[dpuServiceDependenciesAnnotationKey]).To(MatchJSON(`{}`))
					Expect(patched["consumer"].service.Annotations[dpuServiceVersionAnnotationKey]).NotTo(Equal(before.Annotations[dpuServiceVersionAnnotationKey]))
					Expect(patched["consumer"].service.UID).To(Equal(before.UID))
				})
				DescribeTable("applies policy-only edits to subsequent workload updates", func(initial, updated *bool) {
					config := dependencies.DPUServiceConfigurations["consumer"]
					By("Creating the services with the initial upgrade policy")
					config.Spec.UpgradePolicy.ApplyNodeEffect = initial
					runServices(testClient)
					runInterfaces()
					before := patched["consumer"].service.DeepCopy()
					By("Changing only the upgrade policy and retaining the existing revision")
					config.Spec.UpgradePolicy.ApplyNodeEffect = updated
					runServices(testClient)
					runInterfaces()
					Expect(patched["consumer"].service.UID).To(Equal(before.UID))
					Expect(patched["consumer"].service.Spec).To(Equal(before.Spec))
					Expect(patched["consumer"].service.Annotations[dpuServiceVersionAnnotationKey]).To(Equal(before.Annotations[dpuServiceVersionAnnotationKey]))
					By("Updating the workload and checking that the new policy is applied")
					config.Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
						Labels: map[string]string{"policy": "updated"},
					}
					runServices(testClient)
					runInterfaces()
					consumer := patched["consumer"].service
					Expect(consumer.Spec.ServiceDaemonSet.Labels).To(HaveKeyWithValue("policy", "updated"))
					Expect(consumer.Annotations[dpuServiceVersionAnnotationKey]).NotTo(Equal(before.Annotations[dpuServiceVersionAnnotationKey]))
					if ptr.Deref(updated, true) {
						Expect(consumer.UID).NotTo(Equal(before.UID))
						Expect(consumer.Spec.ServiceID).NotTo(Equal(before.Spec.ServiceID))
						Expect(consumer.Spec.Interfaces).NotTo(Equal(before.Spec.Interfaces))
					} else {
						Expect(consumer.UID).To(Equal(before.UID))
						Expect(consumer.Spec.ServiceID).To(Equal(before.Spec.ServiceID))
						Expect(consumer.Spec.Interfaces).To(Equal(before.Spec.Interfaces))
					}
				},
					Entry("non-disruptive to disruptive", ptr.To(false), ptr.To(true)),
					Entry("disruptive to non-disruptive", ptr.To(true), ptr.To(false)),
					Entry("non-disruptive to the default disruptive policy", ptr.To(false), (*bool)(nil)),
				)
				It("reuses the consumer when switching to an identical configuration object", func() {
					By("Creating the configuration and template dependencies")
					delete(deployment.Spec.Services, "leaf")
					deployment.Spec.DPUs.BFB = ptr.To("somebfb")
					for name := range deployment.Spec.Services {
						config := dependencies.DPUServiceConfigurations[name]
						config.Name = name
						Expect(testClient.Create(ctx, config)).To(Succeed())
						DeferCleanup(testutils.CleanupAndWait, ctx, testClient, config)
						template := dependencies.DPUServiceTemplates[name]
						template.Name = name
						Expect(testClient.Create(ctx, template)).To(Succeed())
						DeferCleanup(testutils.CleanupAndWait, ctx, testClient, template)
						patchDPUServiceTemplateWithStatus(template)
					}
					var err error
					dependencies, err = getDependencies(ctx, testClient, deployment)
					Expect(err).NotTo(HaveOccurred())
					runServices(testClient)
					runInterfaces()
					before := patched["consumer"].service.DeepCopy()
					original := dependencies.DPUServiceConfigurations["consumer"].DeepCopy()
					By("Selecting a different configuration object with the same specification")
					replacement := original.DeepCopy()
					replacement.ObjectMeta = metav1.ObjectMeta{
						Name:      "consumer-copy",
						Namespace: deployment.Namespace,
					}
					Expect(testClient.Create(ctx, replacement)).To(Succeed())
					DeferCleanup(testutils.CleanupAndWait, ctx, testClient, replacement)
					definition := deployment.Spec.Services["consumer"]
					definition.ServiceConfiguration = replacement.Name
					deployment.Spec.Services["consumer"] = definition
					dependencies, err = getDependencies(ctx, testClient, deployment)
					Expect(err).NotTo(HaveOccurred())
					Expect(dependencies.DPUServiceConfigurations["consumer"].Name).To(Equal(replacement.Name))
					Expect(dependencies.DPUServiceConfigurations["consumer"].Spec).To(Equal(original.Spec))
					runServices(testClient)
					runInterfaces()
					consumer := patched["consumer"].service
					Expect(consumer.UID).To(Equal(before.UID))
					Expect(consumer.Spec).To(Equal(before.Spec))
					Expect(consumer.Annotations).To(Equal(before.Annotations))
				})
				DescribeTable("reuses retained revisions on rollback", func(chartChange, dependantChange, dependantOnly bool) {
					if dependantOnly {
						dependencies.DPUServiceConfigurations["consumer"].Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"setting":"original"}`)}
					}
					runServices(testClient)
					runInterfaces()
					initial := patched
					originalConfig := dependencies.DPUServiceConfigurations["producer"].DeepCopy()
					originalTemplate := dependencies.DPUServiceTemplates["producer"].DeepCopy()
					originalDependantConfig := dependencies.DPUServiceConfigurations["consumer"].DeepCopy()
					originalInterfaces := map[string]*dpuservicev1.DPUServiceInterface{}
					for _, status := range initial {
						ready := status.service.DeepCopy()
						original := ready.DeepCopy()
						conditions.AddTrue(ready, conditions.TypeReady)
						Expect(testClient.Status().Patch(ctx, ready, client.MergeFrom(original))).To(Succeed())
						for _, reference := range status.service.Spec.Interfaces {
							iface := &dpuservicev1.DPUServiceInterface{}
							Expect(testClient.Get(ctx, client.ObjectKey{
								Namespace: deployment.Namespace,
								Name:      reference,
							}, iface)).To(Succeed())
							originalInterfaces[reference] = iface.DeepCopy()
						}
					}

					By("starting a disruptive update while the original revisions are retained")
					if chartChange {
						dependencies.DPUServiceTemplates["producer"].Spec.HelmChart.Source.Version = "invalid-version"
					} else {
						dependencies.DPUServiceConfigurations["producer"].Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{
							Raw: []byte(`{"image":{"repository":"invalid-image-does-not-exist"}}`),
						}
					}
					if dependantOnly {
						dependencies.DPUServiceConfigurations["consumer"].Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"setting":"updated"}`)}
					}
					runServices(testClient)
					runInterfaces()
					updatedProducer := patched["producer"].service.DeepCopy()
					Expect(patched["consumer"].service.Annotations[dpuServiceDependenciesAnnotationKey]).To(MatchJSON(fmt.Sprintf(`{"producer":%q}`, updatedProducer.Name)))
					for name, status := range patched {
						Expect(status.service.UID).NotTo(Equal(initial[name].service.UID))
						retained := &dpuservicev1.DPUService{}
						Expect(testClient.Get(ctx, client.ObjectKeyFromObject(initial[name].service), retained)).To(Succeed())
						Expect(retained.IsPaused()).To(BeTrue())
					}
					if dependantChange {
						dependencies.DPUServiceConfigurations["consumer"].Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{
							Raw: []byte(`{"setting":"changed"}`),
						}
						runServices(testClient)
						runInterfaces()
					}

					By("Restoring the desired configuration and reusing retained revisions")
					if dependantOnly {
						By("Rolling back only the dependant while keeping the selected producer")
						dependencies.DPUServiceConfigurations["consumer"] = originalDependantConfig
					} else {
						dependencies.DPUServiceConfigurations["producer"] = originalConfig
						dependencies.DPUServiceTemplates["producer"] = originalTemplate
					}
					if dependantChange {
						runServices(testClient)
						runInterfaces()
						Expect(patched["producer"].service.UID).To(Equal(initial["producer"].service.UID))
						Expect(patched["consumer"].service.UID).NotTo(Equal(initial["consumer"].service.UID))
						By("rolling back the non-disruptive dependant with an unchanged producer revision")
						dependencies.DPUServiceConfigurations["consumer"] = originalDependantConfig
					}
					for range 3 {
						runServices(testClient)
						runInterfaces()
						for name, status := range patched {
							if dependantOnly && name == "producer" {
								Expect(status.service.UID).To(Equal(updatedProducer.UID))
								Expect(status.service.Spec).To(Equal(updatedProducer.Spec))
								Expect(nodeLabels[getDPUServiceVersionLabelKey(name)]).To(Equal(updatedProducer.Name))
								continue
							}
							Expect(status.service.Name).To(Equal(initial[name].service.Name))
							Expect(status.service.UID).To(Equal(initial[name].service.UID))
							Expect(status.service.IsPaused()).To(BeFalse())
							Expect(status.service.Spec).To(Equal(initial[name].service.Spec))
							Expect(status.service.Annotations[dpuServiceDependenciesAnnotationKey]).To(Equal(initial[name].service.Annotations[dpuServiceDependenciesAnnotationKey]))
							Expect(nodeLabels[getDPUServiceVersionLabelKey(name)]).To(Equal(initial[name].service.Name))
						}
						for reference, original := range originalInterfaces {
							current := &dpuservicev1.DPUServiceInterface{}
							Expect(testClient.Get(ctx, client.ObjectKey{
								Namespace: deployment.Namespace,
								Name:      reference,
							}, current)).To(Succeed())
							Expect(current.UID).To(Equal(original.UID))
							Expect(current.Spec).To(Equal(original.Spec))
						}
					}
				},
					Entry("after a bad configuration update", false, false, false),
					Entry("after a bad chart update", true, false, false),
					Entry("after a dependant-only change during the failed rollout", false, true, false),
					Entry("a dependant-only rollback preserves its snapshot without rolling back the producer", false, false, true),
				)

				DescribeTable("adds and removes dependencies with rendered values", func(producerUpdating, separateUpdates bool) {
					if separateUpdates {
						delete(deployment.Spec.Services, "leaf")
					}
					consumer := deployment.Spec.Services["consumer"]
					consumer.DependsOn = nil
					deployment.Spec.Services["consumer"] = consumer
					dependencies.DPUServiceConfigurations["consumer"].Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"phase":"initial"}`)}
					runServices(testClient)
					runInterfaces()
					initialConsumer := patched["consumer"].service.DeepCopy()
					if separateUpdates {
						Expect(initialConsumer.Annotations[dpuServiceDependenciesAnnotationKey]).To(MatchJSON(`{}`))
						services := &dpuservicev1.DPUServiceList{}
						Expect(testClient.List(ctx, services, client.InNamespace(deployment.Namespace))).To(Succeed())
						Expect(services.Items).To(HaveLen(2))
					}
					initial := patched["consumer"].service.Name
					initialDigest := patched["consumer"].service.Annotations[dpuServiceVersionAnnotationKey]
					initialID := patched["consumer"].service.Spec.ServiceID
					initialInterfaces := slices.Clone(patched["consumer"].service.Spec.Interfaces)
					if producerUpdating {
						dependencies.DPUServiceConfigurations["producer"].Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
							Labels: map[string]string{"version": "2"},
						}
					} else {
						ready := patched["producer"].service.DeepCopy()
						original := ready.DeepCopy()
						conditions.AddTrue(ready, conditions.TypeReady)
						Expect(testClient.Status().Patch(ctx, ready, client.MergeFrom(original))).To(Succeed())
					}
					var producerRevision string
					if separateUpdates {
						By("Starting the producer rollout before adding the dependency")
						previousProducer := patched["producer"].service.Name
						runServices(testClient)
						runInterfaces()
						producerRevision = patched["producer"].service.Name
						Expect(producerRevision).NotTo(Equal(previousProducer))
						Expect(patched["producer"].disruptive).To(BeTrue())
						Expect(conditions.IsTrue(patched["producer"].service, conditions.TypeReady)).To(BeFalse())
					}
					consumer.DependsOn = []dpuservicev1.LocalObjectDependency{{
						Name: "producer",
					}}
					deployment.Spec.Services["consumer"] = consumer
					if separateUpdates {
						By("Reconciling the dependency addition while the dependant still has static values")
						for range 3 {
							runServices(testClient)
							runInterfaces()
							Expect(patched["consumer"].service.UID).To(Equal(initialConsumer.UID))
							Expect(patched["consumer"].service.Spec).To(Equal(initialConsumer.Spec))
							Expect(patched["consumer"].service.Annotations[dpuServiceVersionAnnotationKey]).To(Equal(initialDigest))
							Expect(patched["consumer"].service.Annotations[dpuServiceDependenciesAnnotationKey]).To(MatchJSON(`{}`))
							Expect(patched["producer"].service.Name).To(Equal(producerRevision))
							Expect(patched["producer"].disruptive).To(BeTrue())
							services := &dpuservicev1.DPUServiceList{}
							Expect(testClient.List(ctx, services, client.InNamespace(deployment.Namespace))).To(Succeed())
							Expect(services.Items).To(HaveLen(3))
						}
						By("Updating the dependant values in a later reconciliation")
					}
					dependencies.DPUServiceConfigurations["consumer"].Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{
						Raw: []byte(`{"dependencyName":"{{ .Services.producer.Name }}"}`),
					}
					runServices(testClient)
					runInterfaces()
					second := patched["consumer"].service.DeepCopy()
					if separateUpdates {
						Expect(patched["producer"].disruptive).To(BeTrue())
						services := &dpuservicev1.DPUServiceList{}
						Expect(testClient.List(ctx, services, client.InNamespace(deployment.Namespace))).To(Succeed())
						Expect(services.Items).To(HaveLen(4))
						Expect(patched["producer"].service.Name).To(Equal(producerRevision))
						Expect(second.Spec.HelmChart.Values.Raw).To(MatchJSON(fmt.Sprintf(`{"dependencyName":%q}`, producerRevision)))
						Expect(second.UID).NotTo(Equal(initialConsumer.UID))
						for range 2 {
							runServices(testClient)
							runInterfaces()
							Expect(patched["consumer"].service.UID).To(Equal(second.UID))
							Expect(patched["consumer"].service.Spec).To(Equal(second.Spec))
							Expect(patched["producer"].service.Name).To(Equal(producerRevision))
							Expect(testClient.List(ctx, services, client.InNamespace(deployment.Namespace))).To(Succeed())
							Expect(services.Items).To(HaveLen(4))
						}
					}
					Expect(second.Annotations[dpuServiceVersionAnnotationKey]).NotTo(Equal(initialDigest))
					Expect(second.Annotations[dpuServiceDependenciesAnnotationKey]).To(MatchJSON(fmt.Sprintf(`{"producer":%q}`, patched["producer"].service.Name)))
					if producerUpdating {
						Expect(second.Name).NotTo(Equal(initial))
						Expect(second.Spec.ServiceID).NotTo(Equal(initialID))
						Expect(second.Spec.Interfaces).NotTo(Equal(initialInterfaces))
					} else {
						Expect(second.Name).To(Equal(initial))
						Expect(second.Spec.ServiceID).To(Equal(initialID))
						Expect(second.Spec.Interfaces).To(Equal(initialInterfaces))
					}
					consumer.DependsOn = nil
					deployment.Spec.Services["consumer"] = consumer
					dependencies.DPUServiceConfigurations["consumer"].Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"phase":"removed"}`)}
					runServices(testClient)
					runInterfaces()
					Expect(patched["consumer"].service.Name).To(Equal(second.Name))
					Expect(patched["consumer"].service.Spec.ServiceID).To(Equal(second.Spec.ServiceID))
					Expect(patched["consumer"].service.Spec.Interfaces).To(Equal(second.Spec.Interfaces))
					Expect(patched["consumer"].service.Spec.ServiceDaemonSet.NodeSelector).To(Equal(second.Spec.ServiceDaemonSet.NodeSelector))
					Expect(patched["consumer"].service.Spec.HelmChart.Values.Raw).To(MatchJSON(`{"phase":"removed"}`))
					removed := patched["consumer"].service.DeepCopy()
					Expect(patched["consumer"].service.Annotations).To(HaveKeyWithValue(dpuServiceDependenciesAnnotationKey, "{}"))
					for range 2 {
						runServices(testClient)
						runInterfaces()
						Expect(patched["consumer"].service.Name).To(Equal(second.Name))
						Expect(patched["consumer"].service.Spec).To(Equal(removed.Spec))

					}
				},
					Entry("an already-rolled-out disruptive producer permits an in-place addition", false, false),
					Entry("a producer undergoing a disruptive update requires a new dependant revision", true, false),
					Entry("a dependency added before the values change still requires a new dependant revision", true, true),
				)
				It("does not reuse an older consumer interface when retrying before new interfaces are created", func() {
					delete(deployment.Spec.Services, "leaf")
					runServices(testClient)
					runInterfaces()
					initialConsumer := patched["consumer"].service.DeepCopy()
					Expect(initialConsumer.Spec.Interfaces).To(HaveLen(1))
					oldInterface := &dpuservicev1.DPUServiceInterface{}
					Expect(testClient.Get(ctx, client.ObjectKey{
						Namespace: deployment.Namespace,
						Name:      initialConsumer.Spec.Interfaces[0],
					}, oldInterface)).To(Succeed())

					By("saving the new consumer revision but stopping before interface reconciliation")
					dependencies.DPUServiceConfigurations["producer"].Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
						Labels: map[string]string{"version": "2"},
					}
					runServices(testClient)
					consumer := patched["consumer"].service.DeepCopy()
					Expect(consumer.UID).NotTo(Equal(initialConsumer.UID))
					Expect(consumer.Spec.Interfaces).To(HaveLen(1))
					Expect(consumer.Spec.Interfaces).NotTo(ContainElement(oldInterface.Name))
					Expect(consumer.Annotations[dpuServiceVersionAnnotationKey]).NotTo(Equal(oldInterface.Annotations[dpuServiceVersionAnnotationKey]))
					Expect(consumer.Annotations[dpuServiceDependenciesAnnotationKey]).To(MatchJSON(fmt.Sprintf(`{"producer":%q}`, patched["producer"].service.Name)))
					Expect(apierrors.IsNotFound(testClient.Get(ctx, client.ObjectKey{
						Namespace: deployment.Namespace,
						Name:      consumer.Spec.Interfaces[0],
					}, &dpuservicev1.DPUServiceInterface{}))).To(BeTrue())
					GinkgoWriter.Printf("Before retry: old interface=%s digest=%s; new consumer=%s digest=%s; planned interface=%s is absent\n",
						oldInterface.Name, oldInterface.Annotations[dpuServiceVersionAnnotationKey], consumer.Name, consumer.Annotations[dpuServiceVersionAnnotationKey], consumer.Spec.Interfaces[0])

					By("retrying with the producer revision already recorded on the consumer")
					runServices(testClient)
					retried := patched["consumer"].service
					GinkgoWriter.Printf("After retry: consumer=%s interfaces=%v; old interface=%s\n", retried.Name, retried.Spec.Interfaces, oldInterface.Name)
					Expect(retried.UID).To(Equal(consumer.UID))
					Expect(retried.Spec.ServiceID).To(Equal(consumer.Spec.ServiceID))
					Expect(retried.Annotations[dpuServiceDependenciesAnnotationKey]).To(Equal(consumer.Annotations[dpuServiceDependenciesAnnotationKey]))
					Expect(retried.Spec.Interfaces).To(HaveLen(1))
					Expect(retried.Spec.Interfaces).NotTo(ContainElement(oldInterface.Name))
					Expect(retried.Spec.Interfaces).NotTo(Equal(consumer.Spec.Interfaces),
						"a missing interface is recreated under a fresh name")

					By("creating the new interface without changing the old consumer's interface")
					runInterfaces()
					unchanged := &dpuservicev1.DPUServiceInterface{}
					Expect(testClient.Get(ctx, client.ObjectKeyFromObject(oldInterface), unchanged)).To(Succeed())
					Expect(unchanged.UID).To(Equal(oldInterface.UID))
					Expect(unchanged.Spec).To(Equal(oldInterface.Spec))
					Expect(unchanged.OwnerReferences).To(Equal(oldInterface.OwnerReferences))
				})
				It("recovers dependency changes after the producer patch succeeded but the consumer patch failed", func() {
					runServices(testClient)
					runInterfaces()
					initial := patched
					dependencies.DPUServiceConfigurations["producer"].Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
						Labels: map[string]string{"version": "2"},
					}
					watchClient, err := client.NewWithWatch(cfg, client.Options{
						Scheme: testManager.GetScheme(),
					})
					Expect(err).NotTo(HaveOccurred())
					failing := interceptor.NewClient(watchClient, interceptor.Funcs{
						Patch: func(callCtx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
							if _, ok := obj.(*dpuservicev1.DPUService); ok && obj.GetLabels()[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey] == "consumer" {
								return fmt.Errorf("injected consumer patch failure")
							}
							return c.Patch(callCtx, obj, p, opts...)
						},
					})
					_, _, _, err = reconcileDPUServices(ctx, failing, deployment, dependencies, map[string]string{})
					Expect(err).To(MatchError(ContainSubstring("injected consumer patch failure")))
					// Remove the old producer so the next reconciliation cannot infer disruption from rollout progress.
					Expect(testutils.CleanupWithFinalizerRemovalAndWait(ctx, testClient, initial["producer"].service)).To(Succeed())
					runServices(testClient)
					runInterfaces()
					Expect(patched["consumer"].service.Name).NotTo(Equal(initial["consumer"].service.Name))
					Expect(patched["leaf"].service.Name).NotTo(Equal(initial["leaf"].service.Name))
				})
				DescribeTable("records missing dependency metadata during normal reconciliation", func(ongoing, pending, chartChange, interrupt bool) {
					runServices(testClient)
					runInterfaces()
					if ongoing {
						dependencies.DPUServiceConfigurations["producer"].Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
							Labels: map[string]string{"version": "2"},
						}
						runServices(testClient)
						runInterfaces()
					}
					baseline := patched
					expectNewRevisions := ongoing && (pending || chartChange)
					existingInterfaces := &dpuservicev1.DPUServiceInterfaceList{}
					Expect(testClient.List(ctx, existingInterfaces, client.InNamespace(deployment.Namespace))).To(Succeed())
					verifyInterfaceIdentities := func() {
						for _, before := range existingInterfaces.Items {
							current := &dpuservicev1.DPUServiceInterface{}
							Expect(testClient.Get(ctx, client.ObjectKeyFromObject(&before), current)).To(Succeed())
							Expect(current.UID).To(Equal(before.UID))
							if !expectNewRevisions {
								Expect(current.Spec).To(Equal(before.Spec))
							}
						}
					}
					for _, status := range baseline {
						existing := status.service.DeepCopy()
						original := existing.DeepCopy()
						delete(existing.Annotations, dpuServiceDependenciesAnnotationKey)
						Expect(testClient.Patch(ctx, existing, client.MergeFrom(original))).To(Succeed())
					}
					if pending {
						dependencies.DPUServiceConfigurations["consumer"].Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
							Labels: map[string]string{"pending": "change"},
						}
					}
					if chartChange {
						dependencies.DPUServiceTemplates["consumer"].Spec.HelmChart.Source.Version = "new-version"
					}
					if interrupt {
						watchClient, err := client.NewWithWatch(cfg, client.Options{
							Scheme: testManager.GetScheme(),
						})
						Expect(err).NotTo(HaveOccurred())
						calls := 0
						failing := interceptor.NewClient(watchClient, interceptor.Funcs{
							Patch: func(callCtx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
								if _, ok := obj.(*dpuservicev1.DPUService); ok && obj.GetLabels()[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey] == "consumer" {
									calls++
									return fmt.Errorf("interrupted initialization")
								}
								return c.Patch(callCtx, obj, p, opts...)
							},
						})
						_, _, _, err = reconcileDPUServices(ctx, failing, deployment, dependencies, map[string]string{})
						Expect(err).To(MatchError(ContainSubstring("interrupted initialization")))
						Expect(calls).To(Equal(1))
					}
					runServices(testClient)
					Expect(patched).NotTo(BeNil())
					runInterfaces()
					verifyInterfaceIdentities()
					for name, status := range patched {
						if !pending && !chartChange {
							Expect(status.service.Spec).To(Equal(baseline[name].service.Spec))
						}
						if expectNewRevisions && name != "producer" {
							Expect(status.service.UID).NotTo(Equal(baseline[name].service.UID))
							Expect(status.service.Spec.ServiceID).NotTo(Equal(baseline[name].service.Spec.ServiceID))
							Expect(status.service.Spec.Interfaces).NotTo(Equal(baseline[name].service.Spec.Interfaces))
						} else {
							Expect(status.service.UID).To(Equal(baseline[name].service.UID))
							Expect(status.service.Spec.ServiceID).To(Equal(baseline[name].service.Spec.ServiceID))
							Expect(status.service.Spec.Interfaces).To(Equal(baseline[name].service.Spec.Interfaces))
							Expect(status.service.Spec.ServiceDaemonSet.NodeSelector).To(Equal(baseline[name].service.Spec.ServiceDaemonSet.NodeSelector))
						}
						existing := &dpuservicev1.DPUService{}
						Expect(testClient.Get(ctx, client.ObjectKeyFromObject(status.service), existing)).To(Succeed())
						revisions := map[string]string{}
						Expect(json.Unmarshal([]byte(existing.Annotations[dpuServiceDependenciesAnnotationKey]), &revisions)).To(Succeed())
						for _, dependency := range deployment.Spec.Services[name].DependsOn {
							Expect(revisions).To(HaveKeyWithValue(dependency.Name, patched[dependency.Name].service.Name))
						}
					}
					if pending {
						Expect(patched["consumer"].service.Spec.ServiceDaemonSet.Labels).To(HaveKeyWithValue("pending", "change"))
					}
					if chartChange {
						Expect(patched["consumer"].service.Spec.HelmChart.Source.Version).To(Equal("new-version"))
					}
					firstApply := patched
					runServices(testClient)
					runInterfaces()
					verifyInterfaceIdentities()
					for name, status := range patched {
						Expect(status.service.Spec).To(Equal(firstApply[name].service.Spec))
						Expect(status.service.UID).To(Equal(firstApply[name].service.UID))
						Expect(status.service.Spec.ServiceID).To(Equal(firstApply[name].service.Spec.ServiceID))
						Expect(status.service.Spec.Interfaces).To(Equal(firstApply[name].service.Spec.Interfaces))
						Expect(status.service.Spec.ServiceDaemonSet.NodeSelector).To(Equal(firstApply[name].service.Spec.ServiceDaemonSet.NodeSelector))
					}
				},
					Entry("unchanged configuration after a DPF upgrade", false, false, false, false),
					Entry("unchanged configuration during an existing rollout", true, false, false, false),
					Entry("pending consumer configuration", false, true, false, false),
					Entry("pending consumer chart during an existing rollout", true, false, true, false),
					Entry("partial initialization and retry with a pending change", true, true, false, true),
				)

			})
			It("should create the correct DPUServices", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Name = "service-1"
				dpuServiceConfiguration.Spec.DeploymentServiceName = "service-1"
				dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
					Annotations: map[string]string{"annkey1": "annval1"},
					Labels:      map[string]string{"labelkey1": "labelval1"},
					Resources: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("100Mi"),
					},
					UpdateStrategy: &appsv1.DaemonSetUpdateStrategy{
						RollingUpdate: &appsv1.RollingUpdateDaemonSet{
							MaxUnavailable: ptr.To(intstr.FromInt(1)),
						},
					},
				}
				dpuServiceConfiguration.Spec.ServiceConfiguration.DeployInCluster = ptr.To(true)
				dpuServiceConfiguration.Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"key1":"value1"}`)}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := getMinimalDPUServiceTemplate(testNS.Name)
				dpuServiceTemplate.Name = "service-1"
				dpuServiceTemplate.Spec.DeploymentServiceName = "service-1"
				dpuServiceTemplate.Spec.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"key1":"someothervalue"}`)}
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)
				versionDigest1 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

				dpuServiceConfiguration = getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Name = "service-2"
				dpuServiceConfiguration.Spec.DeploymentServiceName = "service-2"
				dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
					Annotations: map[string]string{"annkey2": "annval2"},
					Labels:      map[string]string{"labelkey2": "labelval2"},
				}
				dpuServiceConfiguration.Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"key2":"value2"}`)}
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{{Name: "if2", Network: "nad2"}, {Name: "if3", Network: "nad3"}}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate = getMinimalDPUServiceTemplate(testNS.Name)
				dpuServiceTemplate.Name = "service-2"
				dpuServiceTemplate.Spec.DeploymentServiceName = "service-2"
				dpuServiceTemplate.Spec.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"key3":"value3"}`)}
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)
				versionDigest2 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

				dpuServiceConfiguration = getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Name = "service-3"
				dpuServiceConfiguration.Spec.DeploymentServiceName = "service-3"
				dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
					Annotations: map[string]string{"annkey3": "annval3"},
					Labels:      map[string]string{"labelkey3": "labelval3"},
				}
				dpuServiceConfiguration.Spec.ServiceConfiguration.ConfigPorts = &dpuservicev1.ConfigPorts{
					ServiceType: corev1.ServiceTypeNodePort,
					Ports: []dpuservicev1.ConfigPort{
						{
							Name:     "port1",
							Port:     1234,
							Protocol: corev1.ProtocolTCP,
						},
					},
				}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate = getMinimalDPUServiceTemplate(testNS.Name)
				dpuServiceTemplate.Name = "service-3"
				dpuServiceTemplate.Spec.DeploymentServiceName = "service-3"
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)
				versionDigest3 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.Services = make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration)
				dpuDeployment.Spec.Services["service-1"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-1",
					ServiceConfiguration: "service-1",
				}
				dpuDeployment.Spec.Services["service-2"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-2",
					ServiceConfiguration: "service-2",
				}
				dpuDeployment.Spec.Services["service-3"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-3",
					ServiceConfiguration: "service-3",
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				versions := map[string]string{
					"service-1": versionDigest1,
					"service-2": versionDigest2,
					"service-3": versionDigest3}
				By("checking that correct DPUServices are created")
				Eventually(func(g Gomega) {
					By("capturing the created DPUServiceInterfaces")
					gotDPUServiceInterfaceNames := make(map[string][]string)
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(2))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						for serviceName := range dpuDeployment.Spec.Services {
							if strings.Contains(dpuServiceInterface.Name, serviceName) {
								gotDPUServiceInterfaceNames[serviceName] = append(gotDPUServiceInterfaceNames[serviceName], dpuServiceInterface.Name)
								slices.Sort(gotDPUServiceInterfaceNames[serviceName])
							}
						}
					}

					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(3))

					var gotInClusterDPUService *dpuservicev1.DPUService
					for _, dpuService := range gotDPUServiceList.Items {
						if dpuService.Spec.DeployInCluster != nil && *dpuService.Spec.DeployInCluster == true {
							gotInClusterDPUService = &dpuService
							break
						}
					}
					g.Expect(gotInClusterDPUService).ToNot(BeNil())

					By("checking the object metadata")
					for _, dpuService := range gotDPUServiceList.Items {
						g.Expect(dpuService.Labels).To(HaveLen(2))
						g.Expect(dpuService.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						serviceName := dpuService.Labels[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey]
						g.Expect(dpuDeployment.Spec.Services).To(HaveKey(serviceName))
						g.Expect(dpuService.Annotations).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpuservice-version", versions[serviceName]))
						g.Expect(dpuService.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					names := make(map[string]string)
					specs := make([]dpuservicev1.DPUServiceSpec, 0, 3)
					for _, dpuService := range gotDPUServiceList.Items {
						specs = append(specs, dpuService.Spec)
						serviceName := dpuService.Labels[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey]
						names[serviceName] = dpuService.Name
					}
					g.Expect(specs).To(BeComparableTo([]dpuservicev1.DPUServiceSpec{
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
								Values: &runtime.RawExtension{Raw: []byte(`{"key1":"value1"}`)},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1)),
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels:      map[string]string{"labelkey1": "labelval1", "svc.dpu.nvidia.com/dpudeployment-service": "service-1"},
								Annotations: map[string]string{"annkey1": "annval1"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      fmt.Sprintf("svc.dpu.nvidia.com/dpuservice-in-cluster-version-%s", digest.Short(digest.FromObjects(client.ObjectKeyFromObject(dpuDeployment), "service-1"), 10)),
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotInClusterDPUService.Name},
												},
											},
										},
									},
								},
								Resources: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("100Mi"),
								},
								UpdateStrategy: &appsv1.DaemonSetUpdateStrategy{
									RollingUpdate: &appsv1.RollingUpdateDaemonSet{
										MaxUnavailable: ptr.To(intstr.FromInt(1)),
									},
								},
							},
							DeployInCluster: ptr.To(true),
						},
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
								Values: &runtime.RawExtension{Raw: []byte(`{"key2":"value2","key3":"value3"}`)},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest2)),
							Security:  &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels:      map[string]string{"labelkey2": "labelval2", "svc.dpu.nvidia.com/dpudeployment-service": "service-2"},
								Annotations: map[string]string{"annkey2": "annval2"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      "svc.dpu.nvidia.com/dpuservice-service-2-version",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{names["service-2"]},
												},
												{
													Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name)},
												},
											},
										},
									},
								},
							},
							Interfaces: gotDPUServiceInterfaceNames["service-2"],
						},
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-3", versionDigest3)),
							Security:  &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels:      map[string]string{"labelkey3": "labelval3", "svc.dpu.nvidia.com/dpudeployment-service": "service-3"},
								Annotations: map[string]string{"annkey3": "annval3"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      "svc.dpu.nvidia.com/dpuservice-service-3-version",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{names["service-3"]},
												},
												{
													Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name)},
												},
											},
										},
									},
								},
							},
							ConfigPorts: &dpuservicev1.ConfigPorts{
								ServiceType: corev1.ServiceTypeNodePort,
								Ports: []dpuservicev1.ConfigPort{
									{
										Name:     "port1",
										Port:     1234,
										Protocol: corev1.ProtocolTCP,
									},
								},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})

			It("should create the correct DPUServices when DPUDeployment specifies multiple DPUSets and one of them has no nodeSelector", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Name = "service-1"
				dpuServiceConfiguration.Spec.DeploymentServiceName = "service-1"
				dpuServiceConfiguration.Spec.ServiceConfiguration.DeployInCluster = ptr.To(true)
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := getMinimalDPUServiceTemplate(testNS.Name)
				dpuServiceTemplate.Name = "service-1"
				dpuServiceTemplate.Spec.DeploymentServiceName = "service-1"
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)
				versionDigest1 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

				dpuServiceConfiguration = getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Name = "service-2"
				dpuServiceConfiguration.Spec.DeploymentServiceName = "service-2"
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate = getMinimalDPUServiceTemplate(testNS.Name)
				dpuServiceTemplate.Name = "service-2"
				dpuServiceTemplate.Spec.DeploymentServiceName = "service-2"
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)
				versionDigest2 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
					{
						NameSuffix: "dpuset1",
						DPUClusterSelector: map[string]string{
							"region": "us-west",
						},
					},
					{
						NameSuffix: "dpuset2",
						DPUClusterSelector: map[string]string{
							"region": "us-east",
						},
						DPUNodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"nodekey2": "nodevalue2",
							},
						},
					},
				}
				dpuDeployment.Spec.Services = make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration)
				dpuDeployment.Spec.Services["service-1"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-1",
					ServiceConfiguration: "service-1",
				}
				dpuDeployment.Spec.Services["service-2"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-2",
					ServiceConfiguration: "service-2",
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				versions := map[string]string{
					"service-1": versionDigest1,
					"service-2": versionDigest2,
				}
				By("checking that correct DPUServices are created")
				Eventually(func(g Gomega) {
					By("capturing the created DPUServiceInterfaces")
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(2))

					var gotInClusterDPUService *dpuservicev1.DPUService
					for _, dpuService := range gotDPUServiceList.Items {
						if dpuService.Spec.DeployInCluster != nil && *dpuService.Spec.DeployInCluster == true {
							gotInClusterDPUService = &dpuService
							break
						}
					}
					g.Expect(gotInClusterDPUService).ToNot(BeNil())

					By("checking the object metadata")
					for _, dpuService := range gotDPUServiceList.Items {
						g.Expect(dpuService.Labels).To(HaveLen(2))
						g.Expect(dpuService.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						serviceName := dpuService.Labels[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey]
						g.Expect(dpuDeployment.Spec.Services).To(HaveKey(serviceName))
						g.Expect(dpuService.Annotations).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpuservice-version", versions[serviceName]))
						g.Expect(dpuService.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					names := make(map[string]string)
					specs := make([]dpuservicev1.DPUServiceSpec, 0, 3)
					for _, dpuService := range gotDPUServiceList.Items {
						specs = append(specs, dpuService.Spec)
						serviceName := dpuService.Labels[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey]
						names[serviceName] = dpuService.Name
					}
					g.Expect(specs).To(BeComparableTo([]dpuservicev1.DPUServiceSpec{
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1)),
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"svc.dpu.nvidia.com/dpudeployment-service": "service-1"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      fmt.Sprintf("svc.dpu.nvidia.com/dpuservice-in-cluster-version-%s", digest.Short(digest.FromObjects(client.ObjectKeyFromObject(dpuDeployment), "service-1"), 10)),
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotInClusterDPUService.Name},
												},
											},
										},
									},
								},
							},
							DeployInCluster: ptr.To(true),
						},
						{
							DPUClusterSelector: &metav1.LabelSelector{
								MatchExpressions: []metav1.LabelSelectorRequirement{
									{
										Key:      "region",
										Operator: metav1.LabelSelectorOpIn,
										Values:   []string{"us-east", "us-west"},
									},
								},
							},
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest2)),
							Security:  &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"svc.dpu.nvidia.com/dpudeployment-service": "service-2"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      "svc.dpu.nvidia.com/dpuservice-service-2-version",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{names["service-2"]},
												},
												{
													Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name)},
												},
											},
										},
									},
								},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should create the correct dependent DPUServices", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Name = "service1"
				dpuServiceConfiguration.Spec.DeploymentServiceName = "service1"
				dpuServiceConfiguration.Spec.ServiceConfiguration.DeployInCluster = ptr.To(true)
				dpuServiceConfiguration.Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"key1":"value1"}`)}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := getMinimalDPUServiceTemplate(testNS.Name)
				dpuServiceTemplate.Name = "service1"
				dpuServiceTemplate.Spec.DeploymentServiceName = "service1"
				dpuServiceTemplate.Spec.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"key1":"someothervalue"}`)}
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)
				versionDigest1 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

				dpuServiceConfiguration = getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Name = "service2"
				dpuServiceConfiguration.Spec.DeploymentServiceName = "service2"
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{{Name: "someinterface", Network: "somenad"}}
				dpuServiceConfiguration.Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"key2":"value2"}`)}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate = getMinimalDPUServiceTemplate(testNS.Name)
				dpuServiceTemplate.Name = "service2"
				dpuServiceTemplate.Spec.DeploymentServiceName = "service2"
				dpuServiceTemplate.Spec.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"key3":"value3"}`)}
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)
				versionDigest2 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

				dpuServiceConfiguration = getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Name = "service3"
				dpuServiceConfiguration.Spec.DeploymentServiceName = "service3"
				dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{{Name: "someinterface", Network: "somenad"}}
				service3Value := `{"service2Name":"{{.Services.service2.Name}}","service2Namespace":"{{.Services.service2.Namespace}}"}`
				dpuServiceConfiguration.Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{Raw: []byte(service3Value)}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate = getMinimalDPUServiceTemplate(testNS.Name)
				dpuServiceTemplate.Name = "service3"
				dpuServiceTemplate.Spec.DeploymentServiceName = "service3"
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.Services = make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration)
				dpuDeployment.Spec.Services["service1"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service1",
					ServiceConfiguration: "service1",
				}
				dpuDeployment.Spec.Services["service2"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service2",
					ServiceConfiguration: "service2",
					DependsOn: []dpuservicev1.LocalObjectDependency{
						{
							Name: "service1",
						},
					},
				}
				dpuDeployment.Spec.Services["service3"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service3",
					ServiceConfiguration: "service3",
					DependsOn: []dpuservicev1.LocalObjectDependency{
						{
							Name: "service2",
						},
					},
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				versions := map[string]string{
					"service1": versionDigest1,
					"service2": versionDigest2,
				}
				var (
					gotDPUService3 dpuservicev1.DPUService
					gotDPUService2 dpuservicev1.DPUService
				)
				By("checking that correct DPUServices are created")
				Eventually(func(g Gomega) {
					By("capturing the created DPUServiceInterface")
					gotDPUServiceInterfaceNames := make(map[string][]string)
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(2))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						for serviceName := range dpuDeployment.Spec.Services {
							if strings.Contains(dpuServiceInterface.Name, serviceName) {
								gotDPUServiceInterfaceNames[serviceName] = append(gotDPUServiceInterfaceNames[serviceName], dpuServiceInterface.Name)
								slices.Sort(gotDPUServiceInterfaceNames[serviceName])
							}
						}
					}
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(3))

					By("checking the object metadata")
					for _, dpuService := range gotDPUServiceList.Items {
						if !strings.HasPrefix(dpuService.GetName(), "service3") {
							// we discard service3 here, as it values is mutated by template rendering
							// so we don't know the exact digest
							g.Expect(dpuService.Labels).To(HaveLen(2))
							g.Expect(dpuService.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
							serviceName := dpuService.Labels[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey]
							g.Expect(dpuDeployment.Spec.Services).To(HaveKey(serviceName))
							g.Expect(dpuService.Annotations).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpuservice-version", versions[serviceName]))
							g.Expect(dpuService.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
						}

						if strings.HasPrefix(dpuService.GetName(), "service2") {
							// service2 should have its interface created
							g.Expect(gotDPUServiceInterfaceNames).To(HaveKey("service2"))
							g.Expect(gotDPUServiceInterfaceNames["service2"]).To(HaveLen(1))
							g.Expect(dpuService.Spec.Interfaces).To(ConsistOf(gotDPUServiceInterfaceNames["service2"]))
							gotDPUService2 = dpuService
						}

						if strings.HasPrefix(dpuService.GetName(), "service3") {
							g.Expect(gotDPUServiceInterfaceNames).To(HaveKey("service3"))
							g.Expect(gotDPUServiceInterfaceNames["service3"]).To(HaveLen(1))
							g.Expect(dpuService.Spec.Interfaces).To(ConsistOf(gotDPUServiceInterfaceNames["service3"]))
							gotDPUService3 = dpuService
						}
					}

					g.Expect(gotDPUService2).ToNot(BeNil())
					g.Expect(gotDPUService3).ToNot(BeNil())
					gotValue := `{"service2Name":"` + gotDPUService2.Name + `","service2Namespace":"` + gotDPUService2.Namespace + `"}`
					g.Expect(gotDPUService3.Spec.HelmChart.Values.Raw).To(Equal([]byte(gotValue)))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			DescribeTable("should handle an update of a service according to the disruptiveness of its dependent", func(producerApplyNodeEffect, consumerApplyNodeEffect *bool, updateConsumer bool, expectedProducerCount, expectedConsumerCount int) {
				By("Creating the dependencies")
				createService := func(name string, values string, applyNodeEffect *bool, interfaces ...dpuservicev1.ServiceInterfaceTemplate) {
					dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
					dpuServiceConfiguration.Name = name
					dpuServiceConfiguration.Spec.DeploymentServiceName = name
					dpuServiceConfiguration.Spec.UpgradePolicy = dpuservicev1.UpgradePolicy{ApplyNodeEffect: applyNodeEffect}
					dpuServiceConfiguration.Spec.Interfaces = interfaces
					dpuServiceConfiguration.Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{Raw: []byte(values)}
					Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
					DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

					dpuServiceTemplate := getMinimalDPUServiceTemplate(testNS.Name)
					dpuServiceTemplate.Name = name
					dpuServiceTemplate.Spec.DeploymentServiceName = name
					Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
					DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
					patchDPUServiceTemplateWithStatus(dpuServiceTemplate)
				}
				createService("producer", `{"key":"value1"}`, producerApplyNodeEffect)
				// The name of the producer DPUService is rendered in the values of the consumer.
				createService("consumer", `{"producerName":"{{ .Services.producer.Name }}"}`, consumerApplyNodeEffect,
					dpuservicev1.ServiceInterfaceTemplate{Name: "if1", Network: "nad1"})

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.Services = map[string]dpuservicev1.DPUDeploymentServiceConfiguration{
					"producer": {ServiceTemplate: "producer", ServiceConfiguration: "producer"},
					"consumer": {
						ServiceTemplate:      "consumer",
						ServiceConfiguration: "consumer",
						DependsOn:            []dpuservicev1.LocalObjectDependency{{Name: "producer"}},
					},
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				countDPUServices := func(g Gomega, serviceName string) int {
					dpuServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, dpuServiceList, client.InNamespace(testNS.Name),
						client.MatchingLabels{dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: serviceName})).To(Succeed())
					for _, dpuService := range dpuServiceList.Items {
						g.Expect(dpuService.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}
					return len(dpuServiceList.Items)
				}

				By("checking that one DPUService is created for each service")
				Eventually(func(g Gomega) {
					g.Expect(countDPUServices(g, "producer")).To(Equal(1))
					g.Expect(countDPUServices(g, "consumer")).To(Equal(1))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				// The read and the patch are retried together to handle conflicts with the controllers.
				updateValues := func(name, values string) {
					Eventually(func(g Gomega) {
						dpuServiceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
						g.Expect(testClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: name}, dpuServiceConfiguration)).To(Succeed())
						original := dpuServiceConfiguration.DeepCopy()
						dpuServiceConfiguration.Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{Raw: []byte(values)}
						g.Expect(testClient.Patch(ctx, dpuServiceConfiguration, client.MergeFrom(original))).To(Succeed())
					}).WithTimeout(30 * time.Second).Should(Succeed())
				}
				if updateConsumer {
					By("updating the consumer only")
					updateValues("consumer", `{"producerName":"{{ .Services.producer.Name }}","key":"value2"}`)
				} else {
					By("updating the producer, which changes the name rendered in the consumer")
					updateValues("producer", `{"key":"value2"}`)
				}

				By("checking the DPUServices of the producer and the consumer")
				Eventually(func(g Gomega) {
					g.Expect(countDPUServices(g, "producer")).To(Equal(expectedProducerCount))
					g.Expect(countDPUServices(g, "consumer")).To(Equal(expectedConsumerCount))
				}).WithTimeout(30 * time.Second).Should(Succeed())
				if updateConsumer {
					Consistently(func(g Gomega) {
						g.Expect(countDPUServices(g, "producer")).To(Equal(expectedProducerCount))
						g.Expect(countDPUServices(g, "consumer")).To(Equal(expectedConsumerCount))
					}).WithTimeout(5 * time.Second).Should(Succeed())
				}

				By("checking that the consumer DPUServices refer to the producer DPUServices")
				Eventually(func(g Gomega) {
					listDPUServices := func(serviceName string) []dpuservicev1.DPUService {
						dpuServiceList := &dpuservicev1.DPUServiceList{}
						g.Expect(testClient.List(ctx, dpuServiceList, client.InNamespace(testNS.Name),
							client.MatchingLabels{dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: serviceName})).To(Succeed())
						return dpuServiceList.Items
					}
					producers := listDPUServices("producer")
					producerNames := make([]string, 0, len(producers))
					for _, producer := range producers {
						producerNames = append(producerNames, producer.Name)
					}
					slices.Sort(producerNames)
					// A new consumer revision refers to the new producer and an old one to the old producer.
					consumers := listDPUServices("consumer")
					renderedProducerNames := make([]string, 0, len(consumers))
					for _, consumer := range consumers {
						values := map[string]interface{}{}
						g.Expect(json.Unmarshal(consumer.Spec.HelmChart.Values.Raw, &values)).To(Succeed())
						g.Expect(values).To(HaveKeyWithValue("producerName", BeAssignableToTypeOf("")))
						renderedProducerNames = append(renderedProducerNames, values["producerName"].(string))
					}
					// Compare as sets, as several consumer revisions can refer to the same producer.
					slices.Sort(renderedProducerNames)
					g.Expect(slices.Compact(renderedProducerNames)).To(Equal(producerNames))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("checking that every DPUServiceInterface referred to by the consumer DPUServices exists")
				danglingInterfaces := func(g Gomega) []string {
					dpuServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, dpuServiceList, client.InNamespace(testNS.Name),
						client.MatchingLabels{dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: "consumer"})).To(Succeed())
					dpuServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, dpuServiceInterfaceList, client.InNamespace(testNS.Name))).To(Succeed())
					existing := map[string]dpuservicev1.DPUServiceInterface{}
					for _, dpuServiceInterface := range dpuServiceInterfaceList.Items {
						existing[dpuServiceInterface.Name] = dpuServiceInterface
					}
					var dangling []string
					for _, dpuService := range dpuServiceList.Items {
						dpuServiceOwnerRef := metav1.NewControllerRef(&dpuService, dpuservicev1.DPUServiceGroupVersionKind)
						dpuServiceOwnerRef.Controller = ptr.To(false)
						dpuServiceOwnerRef.BlockOwnerDeletion = ptr.To(false)
						for _, name := range dpuService.Spec.Interfaces {
							dpuServiceInterface, found := existing[name]
							if !found {
								dangling = append(dangling, fmt.Sprintf("%s -> %s", dpuService.Name, name))
								continue
							}
							// The interface belongs to the deployment and to the DPUService revision that refers to it.
							g.Expect(dpuServiceInterface.OwnerReferences).To(ContainElement(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
							g.Expect(dpuServiceInterface.OwnerReferences).To(ContainElement(*dpuServiceOwnerRef))
						}
					}
					return dangling
				}
				Eventually(func(g Gomega) {
					g.Expect(danglingInterfaces(g)).To(BeEmpty())
				}).WithTimeout(30 * time.Second).Should(Succeed())
				// The names must be stable across reconciles, a name that changes every time never exists.
				Consistently(func(g Gomega) {
					g.Expect(danglingInterfaces(g)).To(BeEmpty())
				}).WithTimeout(10 * time.Second).Should(Succeed())
			},
				Entry("a non-disruptive consumer of a disruptive producer gets a new revision when the producer is updated", nil, ptr.To(false), false, 2, 2),
				Entry("a disruptive consumer of a disruptive producer gets a new revision when the producer is updated", nil, nil, false, 2, 2),
				Entry("a non-disruptive consumer of a non-disruptive producer is patched in place when the producer is updated", ptr.To(false), ptr.To(false), false, 1, 1),
				Entry("a non-disruptive consumer of a disruptive producer is patched in place when only the consumer is updated", nil, ptr.To(false), true, 1, 1),
				Entry("a disruptive consumer of a disruptive producer gets a new revision when only the consumer is updated", nil, nil, true, 1, 2),
			)
			It("patches a non-disruptive dependant in place during a producer rollout", func() {
				By("creating a disruptive producer and a chain of two non-disruptive dependants")
				serviceNames := []string{"service1", "service2", "service3"}
				deployment := getMinimalDPUDeployment(testNS.Name)
				deployment.Spec.DPUs.BFB = ptr.To("somebfb")
				deployment.Spec.Services = map[string]dpuservicev1.DPUDeploymentServiceConfiguration{}
				for i, name := range serviceNames {
					config, _ := createDPUServicesDependencies(testNS.Name, name, false, i == 0)
					definition := dpuservicev1.DPUDeploymentServiceConfiguration{
						ServiceTemplate:      name,
						ServiceConfiguration: name,
					}
					if i > 0 {
						dependency := serviceNames[i-1]
						definition.DependsOn = []dpuservicev1.LocalObjectDependency{{
							Name: dependency,
						}}
						before := config.DeepCopy()
						values := fmt.Sprintf(`{"%sName":"{{.Services.%s.Name}}"}`, dependency, dependency)
						config.Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{
							Raw: []byte(values),
						}
						Expect(testClient.Patch(ctx, config, client.MergeFrom(before))).To(Succeed())
					}
					deployment.Spec.Services[name] = definition
				}
				Expect(testClient.Create(ctx, deployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, deployment)

				// Capture resources by UID so the assertions do not repeat the controller's revision selection.
				snapshotServices := func(g Gomega, total int, previousUIDs map[types.UID]struct{}) map[string]*dpuservicev1.DPUService {
					services := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, services, client.InNamespace(testNS.Name))).To(Succeed())
					g.Expect(services.Items).To(HaveLen(total))
					current := map[string]*dpuservicev1.DPUService{}
					for _, service := range services.Items {
						name := service.Labels[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey]
						g.Expect(deployment.Spec.Services).To(HaveKey(name))
						g.Expect(service.Labels).To(Equal(map[string]string{
							dpuservicev1.ParentDPUDeploymentNameLabel:            getParentDPUDeploymentLabelValue(client.ObjectKeyFromObject(deployment)),
							dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: name,
						}))
						g.Expect(service.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(deployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
						if _, exists := previousUIDs[service.UID]; !exists {
							g.Expect(current).NotTo(HaveKey(name))
							current[name] = service.DeepCopy()
						}
					}
					g.Expect(current).To(HaveLen(len(serviceNames)))
					for name, service := range current {
						expectedDependencies := map[string]string{}
						for _, dependency := range deployment.Spec.Services[name].DependsOn {
							expectedDependencies[dependency.Name] = current[dependency.Name].Name
						}
						expectedJSON, err := json.Marshal(expectedDependencies)
						g.Expect(err).NotTo(HaveOccurred())
						g.Expect(service.Annotations).To(HaveKeyWithValue(dpuServiceDependenciesAnnotationKey, string(expectedJSON)))
						g.Expect(service.Spec.Interfaces).To(HaveLen(1))
						if name != "service1" {
							dependency := deployment.Spec.Services[name].DependsOn[0].Name
							g.Expect(service.Spec.HelmChart.Values.Raw).To(MatchJSON(fmt.Sprintf(`{"%sName":"%s"}`, dependency, current[dependency].Name)))
						}
					}
					return current
				}
				snapshotInterfaces := func(g Gomega, services map[string]*dpuservicev1.DPUService, total int) map[string]*dpuservicev1.DPUServiceInterface {
					interfaces := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, interfaces, client.InNamespace(testNS.Name))).To(Succeed())
					g.Expect(interfaces.Items).To(HaveLen(total))
					current := map[string]*dpuservicev1.DPUServiceInterface{}
					for name, service := range services {
						for _, reference := range service.Spec.Interfaces {
							iface := &dpuservicev1.DPUServiceInterface{}
							g.Expect(testClient.Get(ctx, client.ObjectKey{
								Namespace: testNS.Name,
								Name:      reference,
							}, iface)).To(Succeed())
							serviceOwner := metav1.NewControllerRef(service, dpuservicev1.DPUServiceGroupVersionKind)
							serviceOwner.Controller = ptr.To(false)
							serviceOwner.BlockOwnerDeletion = ptr.To(false)
							g.Expect(iface.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(deployment, dpuservicev1.DPUDeploymentGroupVersionKind), *serviceOwner))
							g.Expect(iface.Spec.Template.Spec.NodeSelector).To(Equal(&metav1.LabelSelector{
								MatchExpressions: []metav1.LabelSelectorRequirement{
									{
										Key:      fmt.Sprintf("svc.dpu.nvidia.com/dpuservice-%s-version", name),
										Operator: metav1.LabelSelectorOpIn,
										Values:   []string{service.Name},
									},
									{
										Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
										Operator: metav1.LabelSelectorOpIn,
										Values:   []string{fmt.Sprintf("%s_%s", deployment.Namespace, deployment.Name)},
									},
								},
							}))
							g.Expect(iface.Annotations).To(HaveKeyWithValue(dpuServiceVersionAnnotationKey, service.Annotations[dpuServiceVersionAnnotationKey]))
							g.Expect(iface.Spec.Template.Spec.Template.Spec.Service.ServiceID).To(Equal(*service.Spec.ServiceID))
							current[reference] = iface.DeepCopy()
						}
					}
					return current
				}
				updateServiceLabels := func(name, key, value string) {
					config := &dpuservicev1.DPUServiceConfiguration{}
					Expect(testClient.Get(ctx, client.ObjectKey{
						Namespace: testNS.Name,
						Name:      name,
					}, config)).To(Succeed())
					before := config.DeepCopy()
					config.Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
						Labels: map[string]string{key: value},
					}
					Expect(testClient.Patch(ctx, config, client.MergeFrom(before))).To(Succeed())
				}

				By("waiting for the initial stack")
				var first map[string]*dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					first = snapshotServices(g, len(serviceNames), nil)
					snapshotInterfaces(g, first, len(serviceNames))
				}).WithTimeout(30 * time.Second).Should(Succeed())
				firstUIDs := map[types.UID]struct{}{}
				for _, service := range first {
					firstUIDs[service.UID] = struct{}{}
				}

				By("updating the producer and waiting for new revisions throughout the dependency chain")
				// Ensure new revisions have later API-server creation timestamps.
				Eventually(func() bool {
					for _, service := range first {
						if time.Now().Unix() <= service.CreationTimestamp.Unix() {
							return false
						}
					}
					return true
				}).WithTimeout(30 * time.Second).WithPolling(10 * time.Millisecond).Should(BeTrue())
				updateServiceLabels("service1", "newlabel1", "newvalue-service1")
				var second map[string]*dpuservicev1.DPUService
				var secondInterfaces map[string]*dpuservicev1.DPUServiceInterface
				Eventually(func(g Gomega) {
					second = snapshotServices(g, 2*len(serviceNames), firstUIDs)
					secondInterfaces = snapshotInterfaces(g, second, 2*len(serviceNames))
					// The real controller renders in dependency order before hashing. A
					// dependant's digest changes only if its values render the new name.
					for _, name := range serviceNames {
						g.Expect(second[name].Annotations[dpuServiceVersionAnnotationKey]).NotTo(Equal(first[name].Annotations[dpuServiceVersionAnnotationKey]), name)
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("updating only the first dependant while the producer rollout is still ongoing")
				// DPUService reconciliation is paused in this suite: none of the new revisions becomes ready.
				expectedDependant := second["service2"].DeepCopy()
				expectedDependant.Spec.ServiceDaemonSet.Labels = maps.Clone(expectedDependant.Spec.ServiceDaemonSet.Labels)
				expectedDependant.Spec.ServiceDaemonSet.Labels["newlabel2"] = "newvalue-service2"
				updateServiceLabels("service2", "newlabel2", "newvalue-service2")
				verifyUpdatedStack := func(g Gomega) {
					current := snapshotServices(g, 2*len(serviceNames), firstUIDs)
					for name, service := range current {
						g.Expect(service.UID).To(Equal(second[name].UID))
						if name == "service2" {
							g.Expect(service.Spec).To(Equal(expectedDependant.Spec))
							g.Expect(service.Annotations[dpuServiceVersionAnnotationKey]).NotTo(Equal(second[name].Annotations[dpuServiceVersionAnnotationKey]))
						} else {
							g.Expect(service.Spec).To(Equal(second[name].Spec))
							g.Expect(service.Annotations[dpuServiceVersionAnnotationKey]).To(Equal(second[name].Annotations[dpuServiceVersionAnnotationKey]))
						}
					}
					for reference, iface := range snapshotInterfaces(g, current, 2*len(serviceNames)) {
						g.Expect(iface.UID).To(Equal(secondInterfaces[reference].UID))
						g.Expect(iface.Spec).To(Equal(secondInterfaces[reference].Spec))
					}
				}
				Eventually(verifyUpdatedStack).WithTimeout(30 * time.Second).Should(Succeed())
				By("ensuring the services, interfaces, IDs, and selectors remain stable across further reconciliations")
				Consistently(verifyUpdatedStack).WithTimeout(10 * time.Second).Should(Succeed())
			})
			It("should report both the underlying failure and the dependency check failure when a dependency fails to be templated", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Name = "service1"
				dpuServiceConfiguration.Spec.DeploymentServiceName = "service1"
				dpuServiceConfiguration.Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"key1":"value1"}`)}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := getMinimalDPUServiceTemplate(testNS.Name)
				dpuServiceTemplate.Name = "service1"
				dpuServiceTemplate.Spec.DeploymentServiceName = "service1"
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)

				// service2 depends on service1, but its values reference a field that does not
				// exist on the template params, so templating always fails deterministically.
				dpuServiceConfiguration = getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Name = "service2"
				dpuServiceConfiguration.Spec.DeploymentServiceName = "service2"
				dpuServiceConfiguration.Spec.ServiceConfiguration.HelmChart.Values = &runtime.RawExtension{Raw: []byte(`{"key2":"{{.Services.service1.NoSuchField}}"}`)}
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate = getMinimalDPUServiceTemplate(testNS.Name)
				dpuServiceTemplate.Name = "service2"
				dpuServiceTemplate.Spec.DeploymentServiceName = "service2"
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)

				// service3 depends on service2, which will never be patched because it fails to template.
				dpuServiceConfiguration = getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Name = "service3"
				dpuServiceConfiguration.Spec.DeploymentServiceName = "service3"
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate = getMinimalDPUServiceTemplate(testNS.Name)
				dpuServiceTemplate.Name = "service3"
				dpuServiceTemplate.Spec.DeploymentServiceName = "service3"
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.Services = make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration)
				dpuDeployment.Spec.Services["service1"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service1",
					ServiceConfiguration: "service1",
				}
				dpuDeployment.Spec.Services["service2"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service2",
					ServiceConfiguration: "service2",
					DependsOn: []dpuservicev1.LocalObjectDependency{
						{
							Name: "service1",
						},
					},
				}
				dpuDeployment.Spec.Services["service3"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service3",
					ServiceConfiguration: "service3",
					DependsOn: []dpuservicev1.LocalObjectDependency{
						{
							Name: "service2",
						},
					},
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("checking that the DPUServicesReconciled condition reports both failures")
				Eventually(func(g Gomega) {
					gotDPUDeployment := &dpuservicev1.DPUDeployment{}
					g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), gotDPUDeployment)).To(Succeed())
					g.Expect(gotDPUDeployment.Status.Conditions).To(ContainElement(
						And(
							HaveField("Type", string(dpuservicev1.ConditionDPUServicesReconciled)),
							HaveField("Status", metav1.ConditionFalse),
							HaveField("Reason", string(conditions.ReasonError)),
							HaveField("Message", ContainSubstring("failed to template DPUService service2")),
						),
					))
					g.Expect(gotDPUDeployment.Status.Conditions).To(ContainElement(
						And(
							HaveField("Type", string(dpuservicev1.ConditionDPUServicesReconciled)),
							HaveField("Status", metav1.ConditionFalse),
							HaveField("Reason", string(conditions.ReasonError)),
							HaveField("Message", ContainSubstring("failed to check dependencies for DPUService service3")),
						),
					))

					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(1))
					g.Expect(gotDPUServiceList.Items[0].Labels).To(HaveKeyWithValue(dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey, "service1"))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should patch a manually modified DPUService as long as the modification is not on the version annotation", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := getMinimalDPUServiceTemplate(testNS.Name)
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("checking that the DPUService is created")
				var gotDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(1))
					gotDPUService = &gotDPUServiceList.Items[0]

					By("checking the original value of the chart version")
					g.Expect(gotDPUService.Spec.HelmChart.Source.Version).To(Equal("someversion"))

					By("checking the nodeSelector")
					g.Expect(gotDPUService.Spec.ServiceDaemonSet.NodeSelector).To(BeComparableTo(&corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{
							{
								MatchExpressions: []corev1.NodeSelectorRequirement{
									{
										Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
										Operator: corev1.NodeSelectorOpIn,
										Values:   []string{gotDPUService.Name},
									},
									{
										Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
										Operator: corev1.NodeSelectorOpIn,
										Values:   []string{fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name)},
									},
								},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUService manually")
				gotDPUService.Spec.HelmChart.Source.Version = "someotherversion"
				gotDPUService.SetManagedFields(nil)
				gotDPUService.SetGroupVersionKind(dpuservicev1.DPUServiceGroupVersionKind)
				Expect(testClient.Patch(ctx, gotDPUService, client.Apply, client.ForceOwnership, client.FieldOwner("some-test-controller"))).To(Succeed())

				By("checking that the DPUService is reverted to the original")
				Eventually(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(1))
					g.Expect(gotDPUServiceList.Items[0].UID).To(Equal(gotDPUService.UID))

					By("checking the chart version")
					g.Expect(gotDPUServiceList.Items[0].Spec.HelmChart.Source.Version).To(Equal("someversion"))

					By("checking the nodeSelector")
					g.Expect(gotDPUServiceList.Items[0].Spec.ServiceDaemonSet.NodeSelector).To(BeComparableTo(&corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{
							{
								MatchExpressions: []corev1.NodeSelectorRequirement{
									{
										Key:      "svc.dpu.nvidia.com/dpuservice-someservice-version",
										Operator: corev1.NodeSelectorOpIn,
										Values:   []string{gotDPUService.Name},
									},
									{
										Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
										Operator: corev1.NodeSelectorOpIn,
										Values:   []string{fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name)},
									},
								},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should update the existing DPUService on update of non-disruptive DPUServiceConfiguration", func() {
				By("Creating the dependencies")
				service1VersionDigest1, service2VersionDigest1 := createReconcileDPUServicesNonDisruptiveDependencies(testNS.Name)
				service3VersionDigest1, service4VersionDigest1 := createReconcileDPUServicesInClusterNonDisruptiveDependencies(testNS.Name)
				versionDigest1ForService := map[string]string{
					"service-1": service1VersionDigest1,
					"service-2": service2VersionDigest1,
					"service-3": service3VersionDigest1,
					"service-4": service4VersionDigest1,
				}

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.Services = make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration)
				dpuDeployment.Spec.Services["service-1"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-1",
					ServiceConfiguration: "service-1",
				}
				dpuDeployment.Spec.Services["service-2"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-2",
					ServiceConfiguration: "service-2",
				}
				dpuDeployment.Spec.Services["service-3"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-3",
					ServiceConfiguration: "service-3",
				}
				dpuDeployment.Spec.Services["service-4"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-4",
					ServiceConfiguration: "service-4",
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("waiting for the initial DPUServices to be applied")
				firstDPUServiceUIDs := make([]types.UID, 0, 4)
				gotFirstDPUServiceNames := make(map[string]string)
				Eventually(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(4))
					for _, dpuService := range gotDPUServiceList.Items {
						firstDPUServiceUIDs = append(firstDPUServiceUIDs, dpuService.UID)
						for serviceName := range dpuDeployment.Spec.Services {
							if strings.Contains(dpuService.Name, serviceName) {
								gotFirstDPUServiceNames[serviceName] = dpuService.Name
							}
						}
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUServiceConfiguration object for service-2 and service-4 services by making a label change")
				modifiedServices := []string{"service-2", "service-4"}
				for _, serviceName := range modifiedServices {
					dpuServiceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
					Expect(testClient.Get(ctx, types.NamespacedName{Namespace: testNS.Name, Name: serviceName}, dpuServiceConfiguration)).To(Succeed())
					dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
						Labels: map[string]string{"newlabel2": fmt.Sprintf("newvalue-%s", serviceName)},
					}
					dpuServiceConfiguration.SetManagedFields(nil)
					dpuServiceConfiguration.SetGroupVersionKind(dpuservicev1.DPUServiceConfigurationGroupVersionKind)
					Expect(testClient.Patch(ctx, dpuServiceConfiguration, client.Apply, client.ForceOwnership, client.FieldOwner(DPUDeploymentControllerName))).To(Succeed())
				}

				By("checking that the version digests are updated only for service-2 and service-4")
				versionDigest2ForService := make(map[string]string)
				for serviceName, versionDigest := range versionDigest1ForService {
					dpuServiceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
					Expect(testClient.Get(ctx, types.NamespacedName{Namespace: testNS.Name, Name: serviceName}, dpuServiceConfiguration)).To(Succeed())
					dpuServiceTemplate := &dpuservicev1.DPUServiceTemplate{}
					Expect(testClient.Get(ctx, types.NamespacedName{Namespace: testNS.Name, Name: serviceName}, dpuServiceTemplate)).To(Succeed())
					versionDigest2ForService[serviceName] = calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)
					if slices.Contains(modifiedServices, serviceName) {
						Expect(versionDigest).ToNot(Equal(versionDigest2ForService[serviceName]))
					} else {
						Expect(versionDigest).To(Equal(versionDigest2ForService[serviceName]))
					}
				}

				By("checking that the DPUServices are updated as expected")
				Eventually(func(g Gomega) {
					By("capturing the created DPUServiceInterfaces")
					gotDPUServiceInterfaceNames := make(map[string][]string)
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(2))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						for serviceName := range dpuDeployment.Spec.Services {
							if strings.Contains(dpuServiceInterface.Name, serviceName) {
								gotDPUServiceInterfaceNames[serviceName] = append(gotDPUServiceInterfaceNames[serviceName], dpuServiceInterface.Name)
								slices.Sort(gotDPUServiceInterfaceNames[serviceName])
							}
						}
					}

					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(4))

					By("checking the object metadata")
					for _, dpuService := range gotDPUServiceList.Items {
						g.Expect(dpuService.Labels).To(HaveLen(2))
						g.Expect(dpuService.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						serviceName := dpuService.Labels[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey]
						g.Expect(dpuDeployment.Spec.Services).To(HaveKey(serviceName))
						g.Expect(dpuService.Annotations).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpuservice-version", versionDigest2ForService[serviceName]))
						// Validate that the object was not recreated
						g.Expect(firstDPUServiceUIDs).To(ContainElement(dpuService.UID))

						g.Expect(dpuService.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceSpec, 0, len(gotDPUServiceList.Items))
					for _, dpuService := range gotDPUServiceList.Items {
						specs = append(specs, dpuService.Spec)
					}
					g.Expect(specs).To(BeComparableTo([]dpuservicev1.DPUServiceSpec{
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID:  ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest2ForService["service-1"])),
							Interfaces: gotDPUServiceInterfaceNames["service-1"],
							Security:   &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"svc.dpu.nvidia.com/dpudeployment-service": "service-1"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      "svc.dpu.nvidia.com/dpuservice-service-1-version",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotFirstDPUServiceNames["service-1"]},
												},
												{
													Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name)},
												},
											},
										},
									},
								},
							},
						},
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID:  ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest1ForService["service-2"])),
							Interfaces: gotDPUServiceInterfaceNames["service-2"],
							Security:   &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"newlabel2": "newvalue-service-2", "svc.dpu.nvidia.com/dpudeployment-service": "service-2"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      "svc.dpu.nvidia.com/dpuservice-service-2-version",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotFirstDPUServiceNames["service-2"]},
												},
												{
													Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name)},
												},
											},
										},
									},
								},
							},
						},
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-3", versionDigest2ForService["service-3"])),
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"svc.dpu.nvidia.com/dpudeployment-service": "service-3"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      fmt.Sprintf("svc.dpu.nvidia.com/dpuservice-in-cluster-version-%s", digest.Short(digest.FromObjects(client.ObjectKeyFromObject(dpuDeployment), "service-3"), 10)),
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotFirstDPUServiceNames["service-3"]},
												},
											},
										},
									},
								},
							},
							DeployInCluster: ptr.To(true),
						},
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-4", versionDigest1ForService["service-4"])),
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"newlabel2": "newvalue-service-4", "svc.dpu.nvidia.com/dpudeployment-service": "service-4"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      fmt.Sprintf("svc.dpu.nvidia.com/dpuservice-in-cluster-version-%s", digest.Short(digest.FromObjects(client.ObjectKeyFromObject(dpuDeployment), "service-4"), 10)),
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotFirstDPUServiceNames["service-4"]},
												},
											},
										},
									},
								},
							},
							DeployInCluster: ptr.To(true),
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should update the existing disruptive DPUService to non disruptive and back to disruptive", func() {
				By("Creating the dependencies")
				service1VersionDigest1, service2VersionDigest1 := createReconcileDPUServicesDisruptiveDependencies(testNS.Name)
				service3VersionDigest1, service4VersionDigest1 := createReconcileDPUServicesInClusterDisruptiveDependencies(testNS.Name)
				versionDigest1ForService := map[string]string{
					"service-1": service1VersionDigest1,
					"service-2": service2VersionDigest1,
					"service-3": service3VersionDigest1,
					"service-4": service4VersionDigest1,
				}

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.Services = make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration)
				dpuDeployment.Spec.Services["service-1"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-1",
					ServiceConfiguration: "service-1",
				}
				dpuDeployment.Spec.Services["service-2"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-2",
					ServiceConfiguration: "service-2",
				}
				dpuDeployment.Spec.Services["service-3"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-3",
					ServiceConfiguration: "service-3",
				}
				dpuDeployment.Spec.Services["service-4"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-4",
					ServiceConfiguration: "service-4",
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("waiting for the initial DPUServices to be applied")
				firstDPUServiceUIDs := make([]types.UID, 0, 4)
				gotFirstDPUServiceNames := make(map[string]string)
				Eventually(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(4))
					for _, dpuService := range gotDPUServiceList.Items {
						firstDPUServiceUIDs = append(firstDPUServiceUIDs, dpuService.UID)
						for serviceName := range dpuDeployment.Spec.Services {
							if strings.Contains(dpuService.Name, serviceName) {
								gotFirstDPUServiceNames[serviceName] = dpuService.Name
							}
						}
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUServiceConfiguration object for service-2 and service-4 services to non-disruptive and making a label change")
				modifiedServices := []string{"service-2", "service-4"}
				for _, serviceName := range modifiedServices {
					dpuServiceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
					Expect(testClient.Get(ctx, types.NamespacedName{Namespace: testNS.Name, Name: serviceName}, dpuServiceConfiguration)).To(Succeed())
					dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
						Labels: map[string]string{"newlabel2": fmt.Sprintf("newvalue-%s", serviceName)},
					}
					// make non-disruptive
					dpuServiceConfiguration.Spec.UpgradePolicy = dpuservicev1.UpgradePolicy{ApplyNodeEffect: ptr.To(false)}
					dpuServiceConfiguration.SetManagedFields(nil)
					dpuServiceConfiguration.SetGroupVersionKind(dpuservicev1.DPUServiceConfigurationGroupVersionKind)
					Expect(testClient.Patch(ctx, dpuServiceConfiguration, client.Apply, client.ForceOwnership, client.FieldOwner(DPUDeploymentControllerName))).To(Succeed())
				}

				By("checking that the version digests are updated only for service-2 and service-4")
				versionDigest2ForService := make(map[string]string)
				for serviceName, versionDigest := range versionDigest1ForService {
					dpuServiceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
					Expect(testClient.Get(ctx, types.NamespacedName{Namespace: testNS.Name, Name: serviceName}, dpuServiceConfiguration)).To(Succeed())
					dpuServiceTemplate := &dpuservicev1.DPUServiceTemplate{}
					Expect(testClient.Get(ctx, types.NamespacedName{Namespace: testNS.Name, Name: serviceName}, dpuServiceTemplate)).To(Succeed())
					versionDigest2ForService[serviceName] = calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)
					if slices.Contains(modifiedServices, serviceName) {
						Expect(versionDigest).ToNot(Equal(versionDigest2ForService[serviceName]))
					} else {
						Expect(versionDigest).To(Equal(versionDigest2ForService[serviceName]))
					}
				}

				By("checking that the DPUService is updated as expected")
				Eventually(func(g Gomega) {
					By("capturing the created DPUServiceInterfaces")
					gotDPUServiceInterfaceNames := make(map[string][]string)
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(2))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						for serviceName := range dpuDeployment.Spec.Services {
							if strings.Contains(dpuServiceInterface.Name, serviceName) {
								gotDPUServiceInterfaceNames[serviceName] = append(gotDPUServiceInterfaceNames[serviceName], dpuServiceInterface.Name)
								slices.Sort(gotDPUServiceInterfaceNames[serviceName])
							}
						}
					}
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(4))

					By("checking the object metadata")
					for _, dpuService := range gotDPUServiceList.Items {
						g.Expect(dpuService.Labels).To(HaveLen(2))
						g.Expect(dpuService.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						serviceName := dpuService.Labels[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey]
						g.Expect(dpuDeployment.Spec.Services).To(HaveKey(serviceName))
						g.Expect(dpuService.Annotations).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpuservice-version", versionDigest2ForService[serviceName]))
						// Validate that the object was not recreated
						g.Expect(firstDPUServiceUIDs).To(ContainElement(dpuService.UID))

						g.Expect(dpuService.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceSpec, 0, len(gotDPUServiceList.Items))
					for _, dpuService := range gotDPUServiceList.Items {
						specs = append(specs, dpuService.Spec)
					}
					g.Expect(specs).To(BeComparableTo([]dpuservicev1.DPUServiceSpec{
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest2ForService["service-1"])),
							Security:  &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"svc.dpu.nvidia.com/dpudeployment-service": "service-1"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      "svc.dpu.nvidia.com/dpuservice-service-1-version",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotFirstDPUServiceNames["service-1"]},
												},
												{
													Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
												},
											},
										},
									},
								},
							},
							Interfaces: gotDPUServiceInterfaceNames["service-1"],
						},
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest1ForService["service-2"])),
							Security:  &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"newlabel2": "newvalue-service-2", "svc.dpu.nvidia.com/dpudeployment-service": "service-2"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      "svc.dpu.nvidia.com/dpuservice-service-2-version",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotFirstDPUServiceNames["service-2"]},
												},
												{
													Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
												},
											},
										},
									},
								},
							},
							Interfaces: gotDPUServiceInterfaceNames["service-2"],
						},
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-3", versionDigest2ForService["service-3"])),
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"svc.dpu.nvidia.com/dpudeployment-service": "service-3"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      fmt.Sprintf("svc.dpu.nvidia.com/dpuservice-in-cluster-version-%s", digest.Short(digest.FromObjects(client.ObjectKeyFromObject(dpuDeployment), "service-3"), 10)),
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotFirstDPUServiceNames["service-3"]},
												},
											},
										},
									},
								},
							},
							DeployInCluster: ptr.To(true),
						},
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-4", versionDigest1ForService["service-4"])),
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"newlabel2": "newvalue-service-4", "svc.dpu.nvidia.com/dpudeployment-service": "service-4"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      fmt.Sprintf("svc.dpu.nvidia.com/dpuservice-in-cluster-version-%s", digest.Short(digest.FromObjects(client.ObjectKeyFromObject(dpuDeployment), "service-4"), 10)),
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotFirstDPUServiceNames["service-4"]},
												},
											},
										},
									},
								},
							},
							DeployInCluster: ptr.To(true),
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("ensuring that no new DPUServices are created or deleted")
				Consistently(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(4))
					for _, dpuService := range gotDPUServiceList.Items {
						g.Expect(firstDPUServiceUIDs).To(ContainElement(dpuService.UID))
					}
				}).WithTimeout(10 * time.Second).Should(Succeed())

				By("switching service-2 and service-4 back to disruptive and making another label change")
				for _, serviceName := range modifiedServices {
					dpuServiceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
					Expect(testClient.Get(ctx, types.NamespacedName{Namespace: testNS.Name, Name: serviceName}, dpuServiceConfiguration)).To(Succeed())
					dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
						Labels: map[string]string{"newlabel3": fmt.Sprintf("newvalue-%s", serviceName)},
					}
					dpuServiceConfiguration.Spec.UpgradePolicy = dpuservicev1.UpgradePolicy{ApplyNodeEffect: ptr.To(true)}
					dpuServiceConfiguration.SetManagedFields(nil)
					dpuServiceConfiguration.SetGroupVersionKind(dpuservicev1.DPUServiceConfigurationGroupVersionKind)
					Expect(testClient.Patch(ctx, dpuServiceConfiguration, client.Apply, client.ForceOwnership, client.FieldOwner(DPUDeploymentControllerName))).To(Succeed())
				}

				By("checking that the version digests are updated only for service-2 and service-4")
				versionDigest3ForService := make(map[string]string)
				for serviceName, versionDigest := range versionDigest2ForService {
					dpuServiceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
					Expect(testClient.Get(ctx, types.NamespacedName{Namespace: testNS.Name, Name: serviceName}, dpuServiceConfiguration)).To(Succeed())
					dpuServiceTemplate := &dpuservicev1.DPUServiceTemplate{}
					Expect(testClient.Get(ctx, types.NamespacedName{Namespace: testNS.Name, Name: serviceName}, dpuServiceTemplate)).To(Succeed())
					versionDigest3ForService[serviceName] = calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)
					if slices.Contains(modifiedServices, serviceName) {
						Expect(versionDigest).ToNot(Equal(versionDigest3ForService[serviceName]))
					} else {
						Expect(versionDigest).To(Equal(versionDigest3ForService[serviceName]))
					}
				}

				By("checking that the disruptive update creates a new revision and pauses the previous one")
				Eventually(func(g Gomega) {
					By("capturing the created DPUServiceInterfaces")
					interfacesByServiceAndVersion := make(map[string]map[string][]string)
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					// service-1 keeps its interface, and service-2 gains one for the new revision.
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(3))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						serviceName := dpuServiceInterface.Labels[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey]
						version := dpuServiceInterface.Annotations[dpuServiceVersionAnnotationKey]
						if interfacesByServiceAndVersion[serviceName] == nil {
							interfacesByServiceAndVersion[serviceName] = make(map[string][]string)
						}
						interfacesByServiceAndVersion[serviceName][version] = append(interfacesByServiceAndVersion[serviceName][version], dpuServiceInterface.Name)
						slices.Sort(interfacesByServiceAndVersion[serviceName][version])
					}

					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(6))

					newDPUServiceNames := make(map[string]string)
					By("checking the object metadata")
					for _, dpuService := range gotDPUServiceList.Items {
						g.Expect(dpuService.Labels).To(HaveLen(2))
						g.Expect(dpuService.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						serviceName := dpuService.Labels[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey]
						g.Expect(dpuDeployment.Spec.Services).To(HaveKey(serviceName))
						g.Expect(dpuService.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
						if slices.Contains(modifiedServices, serviceName) && dpuService.Annotations[dpuServiceVersionAnnotationKey] == versionDigest3ForService[serviceName] {
							newDPUServiceNames[serviceName] = dpuService.Name
							g.Expect(firstDPUServiceUIDs).ToNot(ContainElement(dpuService.UID))
							continue
						}
						g.Expect(firstDPUServiceUIDs).To(ContainElement(dpuService.UID))
						g.Expect(dpuService.Annotations).To(HaveKeyWithValue(dpuServiceVersionAnnotationKey, versionDigest2ForService[serviceName]))
					}
					g.Expect(newDPUServiceNames).To(HaveLen(len(modifiedServices)))

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceSpec, 0, len(gotDPUServiceList.Items))
					for _, dpuService := range gotDPUServiceList.Items {
						specs = append(specs, dpuService.Spec)
					}
					g.Expect(specs).To(ConsistOf([]dpuservicev1.DPUServiceSpec{
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest2ForService["service-1"])),
							Security:  &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"svc.dpu.nvidia.com/dpudeployment-service": "service-1"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      "svc.dpu.nvidia.com/dpuservice-service-1-version",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotFirstDPUServiceNames["service-1"]},
												},
												{
													Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
												},
											},
										},
									},
								},
							},
							Interfaces: interfacesByServiceAndVersion["service-1"][versionDigest2ForService["service-1"]],
						},
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest1ForService["service-2"])),
							Security:  &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"newlabel2": "newvalue-service-2", "svc.dpu.nvidia.com/dpudeployment-service": "service-2"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      "svc.dpu.nvidia.com/dpuservice-service-2-version",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotFirstDPUServiceNames["service-2"]},
												},
												{
													Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
												},
											},
										},
									},
								},
							},
							Interfaces: interfacesByServiceAndVersion["service-2"][versionDigest2ForService["service-2"]],
							Paused:     ptr.To(true),
						},
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest3ForService["service-2"])),
							Security:  &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"newlabel3": "newvalue-service-2", "svc.dpu.nvidia.com/dpudeployment-service": "service-2"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      "svc.dpu.nvidia.com/dpuservice-service-2-version",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{newDPUServiceNames["service-2"]},
												},
												{
													Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
												},
											},
										},
									},
								},
							},
							Interfaces: interfacesByServiceAndVersion["service-2"][versionDigest3ForService["service-2"]],
						},
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-3", versionDigest2ForService["service-3"])),
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"svc.dpu.nvidia.com/dpudeployment-service": "service-3"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      fmt.Sprintf("svc.dpu.nvidia.com/dpuservice-in-cluster-version-%s", digest.Short(digest.FromObjects(client.ObjectKeyFromObject(dpuDeployment), "service-3"), 10)),
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotFirstDPUServiceNames["service-3"]},
												},
											},
										},
									},
								},
							},
							DeployInCluster: ptr.To(true),
						},
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-4", versionDigest1ForService["service-4"])),
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"newlabel2": "newvalue-service-4", "svc.dpu.nvidia.com/dpudeployment-service": "service-4"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      fmt.Sprintf("svc.dpu.nvidia.com/dpuservice-in-cluster-version-%s", digest.Short(digest.FromObjects(client.ObjectKeyFromObject(dpuDeployment), "service-4"), 10)),
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotFirstDPUServiceNames["service-4"]},
												},
											},
										},
									},
								},
							},
							DeployInCluster: ptr.To(true),
							Paused:          ptr.To(true),
						},
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-4", versionDigest3ForService["service-4"])),
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"newlabel3": "newvalue-service-4", "svc.dpu.nvidia.com/dpudeployment-service": "service-4"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      fmt.Sprintf("svc.dpu.nvidia.com/dpuservice-in-cluster-version-%s", digest.Short(digest.FromObjects(client.ObjectKeyFromObject(dpuDeployment), "service-4"), 10)),
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{newDPUServiceNames["service-4"]},
												},
											},
										},
									},
								},
							},
							DeployInCluster: ptr.To(true),
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			// TODO: Split the test for disruptive upgrade and revision history check
			It("should create new DPUService on update of disruptive DPUServiceConfiguration and respect revision history", func() {
				revisionHistoryLimit := 5
				By("Creating the dependencies")
				versionDigest1, versionDigest2 := createReconcileDPUServicesDisruptiveDependencies(testNS.Name)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.RevisionHistoryLimit = ptr.To(int32(revisionHistoryLimit))
				dpuDeployment.Spec.Services = make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration)
				dpuDeployment.Spec.Services["service-1"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-1",
					ServiceConfiguration: "service-1",
				}
				dpuDeployment.Spec.Services["service-2"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-2",
					ServiceConfiguration: "service-2",
				}
				dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
					{
						NameSuffix: "dpuset1",
						DPUNodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"nodekey1": "nodevalue1",
							},
						},
					},
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("waiting for the initial DPUServices to be applied")
				firstDPUServiceUIDs := make(map[types.UID]interface{})
				names := make(map[string]string)
				Eventually(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(2))
					for _, dpuService := range gotDPUServiceList.Items {
						firstDPUServiceUIDs[dpuService.UID] = struct{}{}
						serviceName := dpuService.Labels[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey]
						names[serviceName] = dpuService.Name
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("capturing the created DPUServiceInterfaces")
				gotDPUServiceInterfaceNames := make(map[string][]string)
				Eventually(func(g Gomega) {
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(2))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						for serviceName := range dpuDeployment.Spec.Services {
							if strings.Contains(dpuServiceInterface.Name, serviceName) {
								gotDPUServiceInterfaceNames[serviceName] = append(gotDPUServiceInterfaceNames[serviceName], dpuServiceInterface.Name)
								slices.Sort(gotDPUServiceInterfaceNames[serviceName])
							}
						}
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUServiceConfiguration object")
				expectedDPUServiceSpecs := []dpuservicev1.DPUServiceSpec{
					{
						HelmChart: dpuservicev1.HelmChart{
							Source: dpuservicev1.ApplicationSource{
								RepoURL: "oci://someurl/repo",
								Path:    "somepath",
								Version: "someversion",
								Chart:   "somechart",
							},
						},
						ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1)),
						Security:  &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
						ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
							Labels: map[string]string{"svc.dpu.nvidia.com/dpudeployment-service": "service-1"},
							NodeSelector: &corev1.NodeSelector{
								NodeSelectorTerms: []corev1.NodeSelectorTerm{
									{
										MatchExpressions: []corev1.NodeSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-service-1-version",
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{names["service-1"]},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
								},
							},
						},
						Interfaces: gotDPUServiceInterfaceNames["service-1"],
					},
					{
						HelmChart: dpuservicev1.HelmChart{
							Source: dpuservicev1.ApplicationSource{
								RepoURL: "oci://someurl/repo",
								Path:    "somepath",
								Version: "someversion",
								Chart:   "somechart",
							},
						},
						ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest2)),
						Security:  &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
						ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
							Labels: map[string]string{"svc.dpu.nvidia.com/dpudeployment-service": "service-2"},
							NodeSelector: &corev1.NodeSelector{
								NodeSelectorTerms: []corev1.NodeSelectorTerm{
									{
										MatchExpressions: []corev1.NodeSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-service-2-version",
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{names["service-2"]},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
								},
							},
						},
						Interfaces: gotDPUServiceInterfaceNames["service-2"],
						// paused while waiting for the new version to be ready
						Paused: ptr.To(true),
					},
				}

				// This is a hack because object creationTimeStamp use rfc3339 format
				// which has second precision, so we need to wait for 1 second to make sure
				// the creationTimeStamp is different for the first new version at least
				time.Sleep(1 * time.Second)
				var (
					versionDigest  string
					dpuServiceName string
				)
				for i := 0; i < revisionHistoryLimit; i++ {
					dpuServiceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
					Expect(testClient.Get(ctx, types.NamespacedName{Namespace: testNS.Name, Name: "service-2"}, dpuServiceConfiguration)).To(Succeed())
					initialConfig := dpuServiceConfiguration.DeepCopy()
					dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
						Labels: map[string]string{fmt.Sprintf("somelabel%d", i): "val"},
					}
					dpuServiceConfiguration.SetManagedFields(nil)
					dpuServiceConfiguration.SetGroupVersionKind(dpuservicev1.DPUServiceConfigurationGroupVersionKind)
					Expect(testClient.Patch(ctx, dpuServiceConfiguration, client.MergeFrom(initialConfig))).To(Succeed())
					newVersionDigest := calculateVersionDigest("service-2", testNS.Name)
					Expect(newVersionDigest).ToNot(Equal(versionDigest))
					versionDigest = newVersionDigest
					var newDPUServiceName string
					var newDPUServiceInterface string

					Eventually(func(g Gomega) {
						gotDPUServiceList := &dpuservicev1.DPUServiceList{}
						g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
							Namespace: testNS.Name,
						})).To(Succeed())
						for _, dpuService := range gotDPUServiceList.Items {
							if dpuService.GetAnnotations()[dpuServiceVersionAnnotationKey] == versionDigest {
								newDPUServiceName = dpuService.Name
							}
						}
						g.Expect(newDPUServiceName).ToNot(BeEmpty())
						gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
						g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
						for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
							if dpuServiceInterface.GetAnnotations()[dpuServiceVersionAnnotationKey] == versionDigest {
								newDPUServiceInterface = dpuServiceInterface.Name
							}
						}
						g.Expect(newDPUServiceInterface).ToNot(BeEmpty())
					}).WithTimeout(30 * time.Second).Should(Succeed())

					Expect(newDPUServiceName).ToNot(Equal(dpuServiceName))
					dpuServiceName = newDPUServiceName
					svc := dpuservicev1.DPUServiceSpec{
						HelmChart: dpuservicev1.HelmChart{
							Source: dpuservicev1.ApplicationSource{
								RepoURL: "oci://someurl/repo",
								Path:    "somepath",
								Version: "someversion",
								Chart:   "somechart",
							},
						},
						ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest)),
						Security:  &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
						ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
							Labels: map[string]string{fmt.Sprintf("somelabel%d", i): "val", "svc.dpu.nvidia.com/dpudeployment-service": "service-2"},
							NodeSelector: &corev1.NodeSelector{
								NodeSelectorTerms: []corev1.NodeSelectorTerm{
									{
										MatchExpressions: []corev1.NodeSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-service-2-version",
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{dpuServiceName},
											},
											{
												Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
											},
										},
									},
								},
							},
						},
						Interfaces: []string{newDPUServiceInterface},
					}

					// remove the oldest version from the expected list
					// if the list has reached the revisionHistoryLimit
					if len(expectedDPUServiceSpecs) == revisionHistoryLimit+1 {
						expectedDPUServiceSpecs = append(expectedDPUServiceSpecs[:1], expectedDPUServiceSpecs[2:]...)
					}

					expectedDPUServiceSpecs = append(expectedDPUServiceSpecs, svc)

					for i := 1; i < len(expectedDPUServiceSpecs)-1; i++ {
						// paused while waiting for the new version to be ready
						expectedDPUServiceSpecs[i].Paused = ptr.To(true)
					}

					By("checking that the DPUService is updated as expected and that we have as many DPUServiceInterfaces")
					Eventually(func(g Gomega) {
						gotDPUServiceList := &dpuservicev1.DPUServiceList{}
						g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
							Namespace: testNS.Name,
						})).To(Succeed())
						g.Expect(gotDPUServiceList.Items).To(HaveLen(len(expectedDPUServiceSpecs)))

						By("Checking that the DPUServiceInterfaces that have exceeded the revision history have been deleted")
						gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
						g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
						g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(len(expectedDPUServiceSpecs)))

						By("checking the specs")
						specs := make([]dpuservicev1.DPUServiceSpec, 0, len(gotDPUServiceList.Items))
						for _, dpuService := range gotDPUServiceList.Items {
							specs = append(specs, dpuService.Spec)
						}
						g.Expect(specs).To(ConsistOf(expectedDPUServiceSpecs))
					}).WithTimeout(30 * time.Second).Should(Succeed())
				}

				By("making the new DPUService ready")
				gotDPUServiceList := &dpuservicev1.DPUServiceList{}
				Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
					Namespace: testNS.Name,
				})).To(Succeed())
				Expect(gotDPUServiceList.Items).To(HaveLen(len(expectedDPUServiceSpecs)))

				var currentSvc *dpuservicev1.DPUService
				for _, dpuService := range gotDPUServiceList.Items {
					if dpuService.GetAnnotations()[dpuServiceVersionAnnotationKey] == versionDigest {
						currentSvc = &dpuService
					}
				}
				Expect(currentSvc).NotTo(BeNil())
				patcher := patch.NewSerialPatcher(currentSvc, testClient)
				currentSvc.Status.Conditions = []metav1.Condition{
					{
						Type:               string(conditions.TypeReady),
						Status:             metav1.ConditionTrue,
						Reason:             string(conditions.ReasonSuccess),
						LastTransitionTime: metav1.NewTime(time.Now()),
						ObservedGeneration: currentSvc.Generation,
					},
				}
				Expect(patcher.Patch(ctx, currentSvc, patch.WithFieldOwner("test"))).To(Succeed())

				By("checking that old DPUServices are not deleted until DPUSet is ready")
				Consistently(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList)).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(len(expectedDPUServiceSpecs)))
				}).WithTimeout(5 * time.Second).Should(Succeed())

				By("marking the DPUSet ready")
				gotDPUSetList := &provisioningv1.DPUSetList{}
				Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
				Expect(gotDPUSetList.Items).ToNot(BeEmpty())
				for _, dpuSet := range gotDPUSetList.Items {
					dpuSet.Status.Conditions = []metav1.Condition{
						{
							Type:               string(conditions.TypeReady),
							Status:             metav1.ConditionTrue,
							Reason:             string(conditions.ReasonSuccess),
							LastTransitionTime: metav1.NewTime(time.Now()),
							ObservedGeneration: dpuSet.Generation,
						},
					}
					dpuSet.SetGroupVersionKind(provisioningv1.DPUSetGroupVersionKind)
					dpuSet.SetManagedFields(nil)
					Expect(testClient.Status().Patch(ctx, &dpuSet, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				By("checking that the DPUService is updated as expected")
				Eventually(func(g Gomega) {
					By("capturing the created DPUServiceInterfaces")
					gotDPUServiceInterfaceNames := make(map[string][]string)
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(2))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						for serviceName := range dpuDeployment.Spec.Services {
							if strings.Contains(dpuServiceInterface.Name, serviceName) {
								gotDPUServiceInterfaceNames[serviceName] = append(gotDPUServiceInterfaceNames[serviceName], dpuServiceInterface.Name)
								slices.Sort(gotDPUServiceInterfaceNames[serviceName])
							}
						}
					}

					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(2))

					serviceUIDs := firstDPUServiceUIDs
					versions := map[string]string{
						"service-1": versionDigest1,
						"service-2": versionDigest}
					By("checking the object metadata")
					for _, dpuService := range gotDPUServiceList.Items {
						g.Expect(dpuService.Labels).To(HaveLen(2))
						g.Expect(dpuService.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
						serviceName := dpuService.Labels[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey]
						g.Expect(dpuDeployment.Spec.Services).To(HaveKey(serviceName))
						g.Expect(dpuService.Annotations).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpuservice-version", versions[serviceName]))
						delete(serviceUIDs, dpuService.UID)

						g.Expect(dpuService.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					}

					// Validate that all original objects are there and not recreated
					g.Expect(serviceUIDs).To(HaveLen(1))

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceSpec, 0, len(gotDPUServiceList.Items))
					for _, dpuService := range gotDPUServiceList.Items {
						specs = append(specs, dpuService.Spec)
					}
					g.Expect(specs).To(ConsistOf([]dpuservicev1.DPUServiceSpec{
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1)),
							Security:  &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"svc.dpu.nvidia.com/dpudeployment-service": "service-1"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      "svc.dpu.nvidia.com/dpuservice-service-1-version",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{names["service-1"]},
												},
												{
													Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
												},
											},
										},
									},
								},
							},
							Interfaces: gotDPUServiceInterfaceNames["service-1"],
						},
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID: ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest)),
							Security:  &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"somelabel4": "val", "svc.dpu.nvidia.com/dpudeployment-service": "service-2"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      "svc.dpu.nvidia.com/dpuservice-service-2-version",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{currentSvc.Name},
												},
												{
													Key:      dpuservicev1.ParentDPUDeploymentNameLabel,
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{fmt.Sprintf("%s_%s", testNS.Name, dpuDeployment.Name)},
												},
											},
										},
									},
								},
							},
							Interfaces: gotDPUServiceInterfaceNames["service-2"],
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should not create a new DPUService, when service is disruptive, on update of the .spec.dpuClusterSelector in the DPUDeployment", func() {
				By("Creating the dependencies")
				versionDigest1, _ := createReconcileDPUServicesDisruptiveDependencies(testNS.Name)

				By("Creating the DPUDeployment with initial DPUClusterSelector")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.Services = make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration)
				dpuDeployment.Spec.Services["service-1"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-1",
					ServiceConfiguration: "service-1",
				}
				dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
					{
						NameSuffix: "set1",
						DPUClusterSelector: map[string]string{
							"region": "us-west",
						},
					},
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("waiting for the initial DPUService to be applied")
				var initialDPUServiceUID types.UID
				Eventually(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(1))
					initialDPUServiceUID = gotDPUServiceList.Items[0].UID
					g.Expect(gotDPUServiceList.Items[0].Annotations).To(HaveKeyWithValue(dpuServiceVersionAnnotationKey, versionDigest1))
					g.Expect(gotDPUServiceList.Items[0].Spec.DPUClusterSelector).To(BeComparableTo(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "region",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"us-west"},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUClusterSelector in the DPUDeployment by updating DPUSets")
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)
				dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
					{
						NameSuffix: "set1",
						DPUClusterSelector: map[string]string{
							"region": "us-west",
						},
					},
					{
						NameSuffix: "set2",
						DPUClusterSelector: map[string]string{
							"region": "us-east",
						},
					},
				}
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner("test"))).To(Succeed())

				By("checking that the DPUService is NOT recreated but updated in place")
				Eventually(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(1))

					dpuService := gotDPUServiceList.Items[0]
					g.Expect(dpuService.UID).To(Equal(initialDPUServiceUID))
					g.Expect(dpuService.Annotations).To(HaveKeyWithValue(dpuServiceVersionAnnotationKey, versionDigest1))

					By("verifying the DPUClusterSelector is updated with aggregated values")
					g.Expect(dpuService.Spec.DPUClusterSelector).To(BeComparableTo(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "region",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"us-east", "us-west"},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should delete DPUServices that are no longer part of the DPUDeployment", func() {
				By("Creating the dependencies")
				_, versionDigest2 := createReconcileDPUServicesNonDisruptiveDependencies(testNS.Name)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.Services = make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration)
				dpuDeployment.Spec.Services["service-1"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-1",
					ServiceConfiguration: "service-1",
				}
				dpuDeployment.Spec.Services["service-2"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-2",
					ServiceConfiguration: "service-2",
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)

				By("waiting for the initial DPUServices to be applied")
				var gotDPUService *dpuservicev1.DPUService
				Eventually(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(2))
					for _, dpuService := range gotDPUServiceList.Items {
						if dpuService.GetAnnotations()[dpuServiceVersionAnnotationKey] == versionDigest2 {
							gotDPUService = &dpuService
						}
					}
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUDeployment object and checking the outcome")
				delete(dpuDeployment.Spec.Services, "service-1")
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner(DPUDeploymentControllerName))).To(Succeed())

				By("Marking the DPUService ready")
				patcher = patch.NewSerialPatcher(gotDPUService, testClient)
				gotDPUService.Status.Conditions = []metav1.Condition{
					{
						Type:               string(conditions.TypeReady),
						Status:             metav1.ConditionTrue,
						Reason:             string(conditions.ReasonSuccess),
						LastTransitionTime: metav1.NewTime(time.Now()),
						ObservedGeneration: gotDPUService.Generation,
					},
				}
				Expect(patcher.Patch(ctx, gotDPUService, patch.WithFieldOwner("test"))).To(Succeed())

				By("checking that only one DPUService exists")
				Eventually(func(g Gomega) {
					By("capturing the created DPUServiceInterfaces")
					gotDPUServiceInterfaceNames := make(map[string][]string)
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(1))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						for serviceName := range dpuDeployment.Spec.Services {
							if strings.Contains(dpuServiceInterface.Name, serviceName) {
								gotDPUServiceInterfaceNames[serviceName] = append(gotDPUServiceInterfaceNames[serviceName], dpuServiceInterface.Name)
								slices.Sort(gotDPUServiceInterfaceNames[serviceName])
							}
						}
					}

					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(1))

					By("checking the spec")
					g.Expect(gotDPUServiceList.Items[0].Spec).To(BeComparableTo(dpuservicev1.DPUServiceSpec{
						HelmChart: dpuservicev1.HelmChart{
							Source: dpuservicev1.ApplicationSource{
								RepoURL: "oci://someurl/repo",
								Path:    "somepath",
								Version: "someversion",
								Chart:   "somechart",
							},
						},
						ServiceID:  ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest2)),
						Interfaces: gotDPUServiceInterfaceNames["service-2"],
						Security:   &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
						ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
							Labels: map[string]string{"svc.dpu.nvidia.com/dpudeployment-service": "service-2"},
							NodeSelector: &corev1.NodeSelector{
								NodeSelectorTerms: []corev1.NodeSelectorTerm{
									{
										MatchExpressions: []corev1.NodeSelectorRequirement{
											{
												Key:      "svc.dpu.nvidia.com/dpuservice-service-2-version",
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{gotDPUService.Name},
											},
											{
												Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name)},
											},
										},
									},
								},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should create new DPUServices on update of the .spec.services in the DPUDeployment", func() {
				By("Creating the dependencies")
				versionDigest1, versionDigest2 := createReconcileDPUServicesNonDisruptiveDependencies(testNS.Name)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.Services = make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration)
				dpuDeployment.Spec.Services["service-1"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-1",
					ServiceConfiguration: "service-1",
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)

				By("waiting for the initial DPUService to be applied")
				var gotInitialDPUServiceName string
				Eventually(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(1))
					gotInitialDPUServiceName = gotDPUServiceList.Items[0].Name
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUDeployment object and checking the outcome")
				dpuDeployment.Spec.Services["service-2"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-2",
					ServiceConfiguration: "service-2",
				}
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner(DPUDeploymentControllerName))).To(Succeed())

				By("checking that two DPUServices exist")
				var gotDPUServiceName string
				Eventually(func(g Gomega) {
					By("capturing the created DPUServiceInterfaces")
					gotDPUServiceInterfaceNames := make(map[string][]string)
					gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
					g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(2))
					for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
						for serviceName := range dpuDeployment.Spec.Services {
							if strings.Contains(dpuServiceInterface.Name, serviceName) {
								gotDPUServiceInterfaceNames[serviceName] = append(gotDPUServiceInterfaceNames[serviceName], dpuServiceInterface.Name)
								slices.Sort(gotDPUServiceInterfaceNames[serviceName])
							}
						}
					}

					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(2))

					for _, dpuService := range gotDPUServiceList.Items {
						if dpuService.Name != gotInitialDPUServiceName {
							gotDPUServiceName = dpuService.Name
							break
						}
					}

					By("checking the specs")
					specs := make([]dpuservicev1.DPUServiceSpec, 0, len(gotDPUServiceList.Items))
					for _, dpuService := range gotDPUServiceList.Items {
						specs = append(specs, dpuService.Spec)
					}

					g.Expect(specs).To(ConsistOf([]dpuservicev1.DPUServiceSpec{
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID:  ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest1)),
							Interfaces: gotDPUServiceInterfaceNames["service-1"],
							Security:   &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"svc.dpu.nvidia.com/dpudeployment-service": "service-1"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      "svc.dpu.nvidia.com/dpuservice-service-1-version",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotInitialDPUServiceName},
												},
												{
													Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name)},
												},
											},
										},
									},
								},
							},
						},
						{
							HelmChart: dpuservicev1.HelmChart{
								Source: dpuservicev1.ApplicationSource{
									RepoURL: "oci://someurl/repo",
									Path:    "somepath",
									Version: "someversion",
									Chart:   "somechart",
								},
							},
							ServiceID:  ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-2", versionDigest2)),
							Interfaces: gotDPUServiceInterfaceNames["service-2"],
							Security:   &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)},
							ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
								Labels: map[string]string{"svc.dpu.nvidia.com/dpudeployment-service": "service-2"},
								NodeSelector: &corev1.NodeSelector{
									NodeSelectorTerms: []corev1.NodeSelectorTerm{
										{
											MatchExpressions: []corev1.NodeSelectorRequirement{
												{
													Key:      "svc.dpu.nvidia.com/dpuservice-service-2-version",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{gotDPUServiceName},
												},
												{
													Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
													Operator: corev1.NodeSelectorOpIn,
													Values:   []string{fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name)},
												},
											},
										},
									},
								},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should create new DPUServices on manual deletion of the DPUServices", func() {
				By("Creating the dependencies")
				createReconcileDPUServicesNonDisruptiveDependencies(testNS.Name)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.Services = make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration)
				dpuDeployment.Spec.Services["service-1"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-1",
					ServiceConfiguration: "service-1",
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("waiting for the initial DPUService to be applied")
				Eventually(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(1))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("manually deleting the DPUServices")
				Consistently(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					if len(gotDPUServiceList.Items) == 0 {
						return
					}
					g.Expect(testutils.CleanupAndWait(ctx, testClient, &gotDPUServiceList.Items[0])).To(Succeed())
				}).WithTimeout(5 * time.Second).Should(Succeed())

				By("checking that the DPUServices are created")
				Eventually(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(1))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should create in-cluster DPUServices with NodeSelectors of the DPUSet", func() {
				By("Creating the dependencies")
				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				dpuServiceConfiguration.Name = "service-1"
				dpuServiceConfiguration.Spec.DeploymentServiceName = "service-1"
				dpuServiceConfiguration.Spec.ServiceConfiguration.DeployInCluster = ptr.To(true)
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := getMinimalDPUServiceTemplate(testNS.Name)
				dpuServiceTemplate.Name = "service-1"
				dpuServiceTemplate.Spec.DeploymentServiceName = "service-1"
				Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
				patchDPUServiceTemplateWithStatus(dpuServiceTemplate)
				versionDigest := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.Services = make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration)
				dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
					{
						NameSuffix: "dpuset1",
						DPUNodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"nodekey1": "nodevalue1",
							},
						},
					},
					{
						NameSuffix: "dpuset2",
						DPUNodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"nodekey2": "nodevalue2",
							},
						},
					},
				}
				dpuDeployment.Spec.Services["service-1"] = dpuservicev1.DPUDeploymentServiceConfiguration{
					ServiceTemplate:      "service-1",
					ServiceConfiguration: "service-1",
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("checking that correct DPUServices are created")
				Eventually(func(g Gomega) {
					gotDPUServiceList := &dpuservicev1.DPUServiceList{}
					g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
						Namespace: testNS.Name,
					})).To(Succeed())
					g.Expect(gotDPUServiceList.Items).To(HaveLen(1))
					gotDPUService := gotDPUServiceList.Items[0]

					By("checking the object metadata")
					g.Expect(gotDPUService.Labels).To(HaveLen(2))
					g.Expect(gotDPUService.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
					g.Expect(gotDPUService.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpudeployment-service", "service-1"))
					g.Expect(gotDPUService.Annotations).To(HaveKeyWithValue("svc.dpu.nvidia.com/dpuservice-version", versionDigest))
					g.Expect(gotDPUService.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))

					By("checking the specs")
					g.Expect(gotDPUService.Spec).To(BeComparableTo(dpuservicev1.DPUServiceSpec{
						HelmChart: dpuservicev1.HelmChart{
							Source: dpuservicev1.ApplicationSource{
								RepoURL: "oci://someurl/repo",
								Path:    "somepath",
								Version: "someversion",
								Chart:   "somechart",
							},
						},
						ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
							Labels: map[string]string{"svc.dpu.nvidia.com/dpudeployment-service": "service-1"},
							NodeSelector: &corev1.NodeSelector{
								NodeSelectorTerms: []corev1.NodeSelectorTerm{
									{
										MatchExpressions: []corev1.NodeSelectorRequirement{
											{
												Key:      fmt.Sprintf("svc.dpu.nvidia.com/dpuservice-in-cluster-version-%s", digest.Short(digest.FromObjects(client.ObjectKeyFromObject(dpuDeployment), "service-1"), 10)),
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{gotDPUServiceList.Items[0].Name},
											},
											{
												Key:      "nodekey1",
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{"nodevalue1"},
											},
										},
									},
									{
										MatchExpressions: []corev1.NodeSelectorRequirement{
											{
												Key:      fmt.Sprintf("svc.dpu.nvidia.com/dpuservice-in-cluster-version-%s", digest.Short(digest.FromObjects(client.ObjectKeyFromObject(dpuDeployment), "service-1"), 10)),
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{gotDPUServiceList.Items[0].Name},
											},
											{
												Key:      "nodekey2",
												Operator: corev1.NodeSelectorOpIn,
												Values:   []string{"nodevalue2"},
											},
										},
									},
								},
							},
						},
						ServiceID:       ptr.To(getServiceID(client.ObjectKeyFromObject(dpuDeployment), "service-1", versionDigest)),
						DeployInCluster: ptr.To(true),
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
		})
		Context("When checking verifyResourceFitting()", func() {
			DescribeTable("behaves as expected", func(deps *dpuDeploymentDependencies, expectError bool) {
				err := verifyResourceFitting(deps)
				if expectError {
					Expect(err).To(HaveOccurred())
				} else {
					Expect(err).ToNot(HaveOccurred())
				}
			},
				Entry("DPUFlavor doesn't specify dpuResources", &dpuDeploymentDependencies{
					DPUFlavor: &provisioningv1.DPUFlavor{
						Spec: provisioningv1.DPUFlavorSpec{},
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Spec: dpuservicev1.DPUServiceTemplateSpec{
								ResourceRequirements: corev1.ResourceList{
									"cpu":    resource.MustParse("1"),
									"memory": resource.MustParse("3Gi"),
								},
							},
						},
						"service-2": {
							Spec: dpuservicev1.DPUServiceTemplateSpec{
								ResourceRequirements: corev1.ResourceList{
									"cpu":    resource.MustParse("1"),
									"memory": resource.MustParse("1Gi"),
								},
							},
						},
					},
				}, false),
				Entry("DPUFlavor specifies dpuResources that fit but not systemReservedResources", &dpuDeploymentDependencies{
					DPUFlavor: &provisioningv1.DPUFlavor{
						Spec: provisioningv1.DPUFlavorSpec{
							DPUResources: corev1.ResourceList{
								"cpu":    resource.MustParse("2"),
								"memory": resource.MustParse("4Gi"),
							},
						},
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Spec: dpuservicev1.DPUServiceTemplateSpec{
								ResourceRequirements: corev1.ResourceList{
									"cpu":    resource.MustParse("1"),
									"memory": resource.MustParse("3Gi"),
								},
							},
						},
						"service-2": {
							Spec: dpuservicev1.DPUServiceTemplateSpec{
								ResourceRequirements: corev1.ResourceList{
									"cpu":    resource.MustParse("1"),
									"memory": resource.MustParse("1Gi"),
								},
							},
						},
					},
				}, false),
				Entry("requested resources fit leaving buffer", &dpuDeploymentDependencies{
					DPUFlavor: &provisioningv1.DPUFlavor{
						Spec: provisioningv1.DPUFlavorSpec{
							DPUResources: corev1.ResourceList{
								"cpu":    resource.MustParse("2"),
								"memory": resource.MustParse("4Gi"),
							},
							SystemReservedResources: corev1.ResourceList{
								"cpu":    resource.MustParse("1"),
								"memory": resource.MustParse("2Gi"),
							},
						},
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Spec: dpuservicev1.DPUServiceTemplateSpec{
								ResourceRequirements: corev1.ResourceList{
									"cpu":    resource.MustParse("0.5"),
									"memory": resource.MustParse("100Mi"),
								},
							},
						},
						"service-2": {
							Spec: dpuservicev1.DPUServiceTemplateSpec{
								ResourceRequirements: corev1.ResourceList{
									"cpu":    resource.MustParse("0.2"),
									"memory": resource.MustParse("1Gi"),
								},
							},
						},
					},
				}, false),
				Entry("requested resources fit exactly", &dpuDeploymentDependencies{
					DPUFlavor: &provisioningv1.DPUFlavor{
						Spec: provisioningv1.DPUFlavorSpec{
							DPUResources: corev1.ResourceList{
								"cpu":    resource.MustParse("3"),
								"memory": resource.MustParse("3Gi"),
							},
							SystemReservedResources: corev1.ResourceList{
								"cpu":    resource.MustParse("1"),
								"memory": resource.MustParse("1Gi"),
							},
						},
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Spec: dpuservicev1.DPUServiceTemplateSpec{
								ResourceRequirements: corev1.ResourceList{
									"cpu":    resource.MustParse("1"),
									"memory": resource.MustParse("1Gi"),
								},
							},
						},
						"service-2": {
							Spec: dpuservicev1.DPUServiceTemplateSpec{
								ResourceRequirements: corev1.ResourceList{
									"cpu":    resource.MustParse("1"),
									"memory": resource.MustParse("1Gi"),
								},
							},
						},
					},
				}, false),
				Entry("requested resources don't fit", &dpuDeploymentDependencies{
					DPUFlavor: &provisioningv1.DPUFlavor{
						Spec: provisioningv1.DPUFlavorSpec{
							DPUResources: corev1.ResourceList{
								"cpu":    resource.MustParse("1"),
								"memory": resource.MustParse("2Gi"),
							},
							SystemReservedResources: corev1.ResourceList{
								"cpu":    resource.MustParse("0.5"),
								"memory": resource.MustParse("1Gi"),
							},
						},
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Spec: dpuservicev1.DPUServiceTemplateSpec{
								ResourceRequirements: corev1.ResourceList{
									"cpu":    resource.MustParse("1"),
									"memory": resource.MustParse("3Gi"),
								},
							},
						},
						"service-2": {
							Spec: dpuservicev1.DPUServiceTemplateSpec{
								ResourceRequirements: corev1.ResourceList{
									"cpu":    resource.MustParse("1"),
									"memory": resource.MustParse("1Gi"),
								},
							},
						},
					},
				}, true),
				Entry("requested resource doesn't exist", &dpuDeploymentDependencies{
					DPUFlavor: &provisioningv1.DPUFlavor{
						Spec: provisioningv1.DPUFlavorSpec{
							DPUResources: corev1.ResourceList{
								"cpu": resource.MustParse("1"),
							},
							SystemReservedResources: corev1.ResourceList{
								"cpu": resource.MustParse("0.5"),
							},
						},
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Spec: dpuservicev1.DPUServiceTemplateSpec{
								ResourceRequirements: corev1.ResourceList{
									"cpu":    resource.MustParse("1"),
									"memory": resource.MustParse("3Gi"),
								},
							},
						},
						"service-2": {
							Spec: dpuservicev1.DPUServiceTemplateSpec{
								ResourceRequirements: corev1.ResourceList{
									"cpu":    resource.MustParse("1"),
									"memory": resource.MustParse("1Gi"),
								},
							},
						},
					},
				}, true),
				Entry("DPUFlavorTemplate resources are used and requested resources fit", &dpuDeploymentDependencies{
					DPUFlavorTemplate: &provisioningv1.DPUFlavorTemplate{
						Spec: provisioningv1.DPUFlavorTemplateSpec{
							DPUResources: corev1.ResourceList{
								"cpu":    resource.MustParse("2"),
								"memory": resource.MustParse("4Gi"),
							},
							SystemReservedResources: corev1.ResourceList{
								"cpu":    resource.MustParse("1"),
								"memory": resource.MustParse("2Gi"),
							},
						},
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Spec: dpuservicev1.DPUServiceTemplateSpec{
								ResourceRequirements: corev1.ResourceList{
									"cpu":    resource.MustParse("0.5"),
									"memory": resource.MustParse("100Mi"),
								},
							},
						},
					},
				}, false),
				Entry("DPUFlavorTemplate resources are used and requested resources don't fit", &dpuDeploymentDependencies{
					DPUFlavorTemplate: &provisioningv1.DPUFlavorTemplate{
						Spec: provisioningv1.DPUFlavorTemplateSpec{
							DPUResources: corev1.ResourceList{
								"cpu":    resource.MustParse("1"),
								"memory": resource.MustParse("2Gi"),
							},
							SystemReservedResources: corev1.ResourceList{
								"cpu":    resource.MustParse("0.5"),
								"memory": resource.MustParse("1Gi"),
							},
						},
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Spec: dpuservicev1.DPUServiceTemplateSpec{
								ResourceRequirements: corev1.ResourceList{
									"cpu":    resource.MustParse("1"),
									"memory": resource.MustParse("3Gi"),
								},
							},
						},
					},
				}, true),
			)
		})

		Context("When checking verifyVersionMatching()", func() {
			DescribeTable("behaves as expected", func(deps *dpuDeploymentDependencies, expectError bool) {
				err := verifyVersionMatching(deps)
				if expectError {
					Expect(err).To(HaveOccurred())
				} else {
					Expect(err).ToNot(HaveOccurred())
				}
			},
				Entry("DPUServiceTemplates have no version constraint", &dpuDeploymentDependencies{
					BFB: &provisioningv1.BFB{
						Status: provisioningv1.BFBStatus{
							Versions: provisioningv1.BFBVersions{
								DOCA: "2.9.1",
							},
						},
					},

					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Status: dpuservicev1.DPUServiceTemplateStatus{},
						},
						"service-2": {
							Status: dpuservicev1.DPUServiceTemplateStatus{},
						},
					},
				}, false),
				Entry("DPUServiceTemplates have valid version constraints", &dpuDeploymentDependencies{
					BFB: &provisioningv1.BFB{
						Status: provisioningv1.BFBStatus{
							Versions: provisioningv1.BFBVersions{
								DOCA: "2.9.1",
							},
						},
					},

					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Status: dpuservicev1.DPUServiceTemplateStatus{
								Versions: map[string]string{
									"dpu.nvidia.com/doca-version": ">=2.8",
								},
							},
						},
						"service-2": {
							Status: dpuservicev1.DPUServiceTemplateStatus{
								Versions: map[string]string{
									"dpu.nvidia.com/doca-version": ">=2.5",
								},
							},
						},
					},
				}, false),
				Entry("DPUServiceTemplate has version constraints that are not satisfied", &dpuDeploymentDependencies{
					BFB: &provisioningv1.BFB{
						Status: provisioningv1.BFBStatus{
							Versions: provisioningv1.BFBVersions{
								DOCA: "2.9.1",
							},
						},
					},

					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Status: dpuservicev1.DPUServiceTemplateStatus{
								Versions: map[string]string{
									"dpu.nvidia.com/doca-version": ">=2.10",
								},
							},
						},
						"service-2": {
							Status: dpuservicev1.DPUServiceTemplateStatus{
								Versions: map[string]string{
									"dpu.nvidia.com/doca-version": ">=2.5",
								},
							},
						},
					},
				}, true),
				Entry("BFB has invalid version", &dpuDeploymentDependencies{
					BFB: &provisioningv1.BFB{
						Status: provisioningv1.BFBStatus{
							Versions: provisioningv1.BFBVersions{
								DOCA: "blabla",
							},
						},
					},

					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Status: dpuservicev1.DPUServiceTemplateStatus{
								Versions: map[string]string{
									"dpu.nvidia.com/doca-version": ">=2.8",
								},
							},
						},
						"service-2": {
							Status: dpuservicev1.DPUServiceTemplateStatus{
								Versions: map[string]string{
									"dpu.nvidia.com/doca-version": ">=2.5",
								},
							},
						},
					},
				}, true),
				Entry("DPUServiceTemplates have version constraints for a type of version that is unsupported", &dpuDeploymentDependencies{
					BFB: &provisioningv1.BFB{
						Status: provisioningv1.BFBStatus{
							Versions: provisioningv1.BFBVersions{
								DOCA: "2.9.1",
							},
						},
					},

					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Status: dpuservicev1.DPUServiceTemplateStatus{
								Versions: map[string]string{
									"dpu.nvidia.com/bsp-version": ">=2.10",
								},
							},
						},
						"service-2": {
							Status: dpuservicev1.DPUServiceTemplateStatus{
								Versions: map[string]string{
									"dpu.nvidia.com/doca-version": ">=2.5",
								},
							},
						},
					},
				}, false),
				Entry("BlueFieldSoftware with valid version constraints", &dpuDeploymentDependencies{
					BlueFieldSoftware: &provisioningv1.BlueFieldSoftware{
						Status: provisioningv1.BlueFieldSoftwareStatus{
							Versions: &provisioningv1.BluefieldSoftwareVersions{
								DOCA: "3.3.0",
							},
						},
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Status: dpuservicev1.DPUServiceTemplateStatus{
								Versions: map[string]string{
									"dpu.nvidia.com/doca-version": ">=3.3",
								},
							},
						},
					},
				}, false),
				Entry("BlueFieldSoftware with unsatisfied version constraints", &dpuDeploymentDependencies{
					BlueFieldSoftware: &provisioningv1.BlueFieldSoftware{
						Status: provisioningv1.BlueFieldSoftwareStatus{
							Versions: &provisioningv1.BluefieldSoftwareVersions{
								DOCA: "3.3.0",
							},
						},
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Status: dpuservicev1.DPUServiceTemplateStatus{
								Versions: map[string]string{
									"dpu.nvidia.com/doca-version": ">=99.0",
								},
							},
						},
					},
				}, true),
				Entry("BlueFieldSoftware with nil versions and template with constraint", &dpuDeploymentDependencies{
					BlueFieldSoftware: &provisioningv1.BlueFieldSoftware{
						Status: provisioningv1.BlueFieldSoftwareStatus{
							Versions: nil,
						},
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Status: dpuservicev1.DPUServiceTemplateStatus{
								Versions: map[string]string{
									"dpu.nvidia.com/doca-version": ">=2.9",
								},
							},
						},
					},
				}, true),
				Entry("BlueFieldSoftware with empty DOCA version and template with constraint", &dpuDeploymentDependencies{
					BlueFieldSoftware: &provisioningv1.BlueFieldSoftware{
						Status: provisioningv1.BlueFieldSoftwareStatus{
							Versions: &provisioningv1.BluefieldSoftwareVersions{},
						},
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Status: dpuservicev1.DPUServiceTemplateStatus{
								Versions: map[string]string{
									"dpu.nvidia.com/doca-version": ">=2.9",
								},
							},
						},
					},
				}, true),
				Entry("BlueFieldSoftware with unparsable DOCA version and template with constraint", &dpuDeploymentDependencies{
					BlueFieldSoftware: &provisioningv1.BlueFieldSoftware{
						Status: provisioningv1.BlueFieldSoftwareStatus{
							Versions: &provisioningv1.BluefieldSoftwareVersions{
								DOCA: "not-a-version",
							},
						},
					},
					DPUServiceTemplates: map[string]*dpuservicev1.DPUServiceTemplate{
						"service-1": {
							Status: dpuservicev1.DPUServiceTemplateStatus{
								Versions: map[string]string{
									"dpu.nvidia.com/doca-version": ">=2.9",
								},
							},
						},
					},
				}, true),
			)
		})

		Context("When checking reconcileDPUServiceChains()", func() {
			var initialServiceChainsSettings *dpuservicev1.ServiceChains
			BeforeEach(func() {
				initialServiceChainsSettings = &dpuservicev1.ServiceChains{
					UpgradePolicy: dpuservicev1.UpgradePolicy{
						ApplyNodeEffect: ptr.To(false),
					},
					Switches: []dpuservicev1.DPUDeploymentSwitch{
						{
							Ports: []dpuservicev1.DPUDeploymentPort{
								{
									Service: &dpuservicev1.DPUDeploymentService{
										InterfaceName: "someinterface",
										Name:          "someservice",
									},
								},
							},
						},
					},
				}

				By("Creating the dependencies")
				bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

				dpuFlavor := getMinimalDPUFlavor(testNS.Name)
				Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

				dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
				Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

				dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

				DeferCleanup(cleanDPUDeploymentDerivatives, testNS.Name)
			})
			It("should create the correct DPUServiceChain", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.ServiceChains = &dpuservicev1.ServiceChains{
					Switches: []dpuservicev1.DPUDeploymentSwitch{
						{
							Ports: []dpuservicev1.DPUDeploymentPort{
								{
									Service: &dpuservicev1.DPUDeploymentService{
										InterfaceName: "someinterface",
										Name:          "someservice",
									},
								},
								{
									Service: &dpuservicev1.DPUDeploymentService{
										InterfaceName: "someinterface2",
										Name:          "someservice",
										IPAM: &dpuservicev1.IPAM{
											MatchLabels: map[string]string{
												"ipamkey1": "ipamvalue1",
											},
										},
									},
								},
							},
						},
						{
							Ports: []dpuservicev1.DPUDeploymentPort{
								{
									Service: &dpuservicev1.DPUDeploymentService{
										InterfaceName: "otherinterface",
										Name:          "someservice",
									},
								},
							},
							ServiceMTU: ptr.To(3000),
						},
						{
							Ports: []dpuservicev1.DPUDeploymentPort{
								{
									ServiceInterface: &dpuservicev1.ServiceIfc{
										MatchLabels: map[string]string{
											"key": "value",
										},
										IPAM: &dpuservicev1.IPAM{
											MatchLabels: map[string]string{
												"ipamkey2": "ipamvalue2",
											},
										},
									},
								},
							},
						},
					},
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("waiting for DPUService to be created")
				var serviceID string
				Eventually(func(g Gomega) {
					dpuServices := getDPUServiceList()
					g.Expect(dpuServices.Items).To(HaveLen(1))
					serviceID = ptr.Deref(dpuServices.Items[0].Spec.ServiceID, "")
				}).WithTimeout(30 * time.Second).Should(Succeed())

				chainDigest := resolveAndCalculateChainDigest(dpuDeployment.Spec.ServiceChains.Switches, getDPUServiceList().Items)

				By("checking that correct DPUServiceChain is created")
				Eventually(func(g Gomega) {
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))

					By("checking the object metadata")
					gotDPUServiceChain := gotDPUServiceChainList.Items[0]

					g.Expect(gotDPUServiceChain.Labels).To(HaveLen(1))
					g.Expect(gotDPUServiceChain.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
					g.Expect(gotDPUServiceChain.Annotations).To(HaveKeyWithValue(dpuServiceChainVersionLabelAnnotationKey, chainDigest))
					g.Expect(gotDPUServiceChain.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))

					By("checking the spec")
					g.Expect(gotDPUServiceChain.Spec).To(BeComparableTo(dpuservicev1.DPUServiceChainSpec{
						Template: dpuservicev1.ServiceChainSetSpecTemplate{
							Spec: dpuservicev1.ServiceChainSetSpec{
								NodeSelector: &metav1.LabelSelector{
									MatchExpressions: []metav1.LabelSelectorRequirement{
										{
											Key:      dpuServiceChainVersionLabelAnnotationKey,
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{gotDPUServiceChain.Name},
										},
										{
											Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{fmt.Sprintf("%s_dpudeployment", testNS.Name)},
										},
									},
								},
								Template: dpuservicev1.ServiceChainSpecTemplate{
									Spec: dpuservicev1.ServiceChainSpec{
										Switches: []dpuservicev1.Switch{
											{
												ServiceMTU: ptr.To(1500),
												Ports: []dpuservicev1.Port{
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																dpuservicev1.DPFServiceIDLabelKey:  serviceID,
																ServiceInterfaceInterfaceNameLabel: "someinterface",
															},
														},
													},
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																dpuservicev1.DPFServiceIDLabelKey:  serviceID,
																ServiceInterfaceInterfaceNameLabel: "someinterface2",
															},
															IPAM: &dpuservicev1.IPAM{
																MatchLabels: map[string]string{
																	"ipamkey1": "ipamvalue1",
																},
															},
														},
													},
												},
											},
											{
												ServiceMTU: ptr.To(3000),
												Ports: []dpuservicev1.Port{
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																dpuservicev1.DPFServiceIDLabelKey:  serviceID,
																ServiceInterfaceInterfaceNameLabel: "otherinterface",
															},
														},
													},
												},
											},
											{
												ServiceMTU: ptr.To(1500),
												Ports: []dpuservicev1.Port{
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																"key": "value",
															},
															IPAM: &dpuservicev1.IPAM{
																MatchLabels: map[string]string{
																	"ipamkey2": "ipamvalue2",
																},
															},
														},
													},
												},
											},
										},
									},
								},
							},
						},
					},
					))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})

			It("should create the correct DPUServiceChain when DPUDeployment specifies multiple DPUSets", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
					{
						NameSuffix: "set1",
						DPUClusterSelector: map[string]string{
							"region": "us-west",
						},
					},
					{
						NameSuffix: "set2",
						DPUClusterSelector: map[string]string{
							"region": "us-east",
						},
					},
				}
				dpuDeployment.Spec.ServiceChains = &dpuservicev1.ServiceChains{
					Switches: []dpuservicev1.DPUDeploymentSwitch{
						{
							Ports: []dpuservicev1.DPUDeploymentPort{
								{
									Service: &dpuservicev1.DPUDeploymentService{
										InterfaceName: "someinterface",
										Name:          "someservice",
									},
								},
								{
									Service: &dpuservicev1.DPUDeploymentService{
										InterfaceName: "someinterface2",
										Name:          "someservice",
										IPAM: &dpuservicev1.IPAM{
											MatchLabels: map[string]string{
												"ipamkey1": "ipamvalue1",
											},
										},
									},
								},
							},
						},
						{
							Ports: []dpuservicev1.DPUDeploymentPort{
								{
									Service: &dpuservicev1.DPUDeploymentService{
										InterfaceName: "otherinterface",
										Name:          "someservice",
									},
								},
							},
							ServiceMTU: ptr.To(3000),
						},
						{
							Ports: []dpuservicev1.DPUDeploymentPort{
								{
									ServiceInterface: &dpuservicev1.ServiceIfc{
										MatchLabels: map[string]string{
											"key": "value",
										},
										IPAM: &dpuservicev1.IPAM{
											MatchLabels: map[string]string{
												"ipamkey2": "ipamvalue2",
											},
										},
									},
								},
							},
						},
					},
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("waiting for DPUService to be created")
				var serviceID string
				Eventually(func(g Gomega) {
					dpuServices := getDPUServiceList()
					g.Expect(dpuServices.Items).To(HaveLen(1))
					serviceID = ptr.Deref(dpuServices.Items[0].Spec.ServiceID, "")
				}).WithTimeout(30 * time.Second).Should(Succeed())

				chainDigest := resolveAndCalculateChainDigest(dpuDeployment.Spec.ServiceChains.Switches, getDPUServiceList().Items)

				By("checking that correct DPUServiceChain is created")
				Eventually(func(g Gomega) {
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))

					By("checking the object metadata")
					gotDPUServiceChain := gotDPUServiceChainList.Items[0]

					g.Expect(gotDPUServiceChain.Labels).To(HaveLen(1))
					g.Expect(gotDPUServiceChain.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
					g.Expect(gotDPUServiceChain.Annotations).To(HaveKeyWithValue(dpuServiceChainVersionLabelAnnotationKey, chainDigest))
					g.Expect(gotDPUServiceChain.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))

					By("checking the spec")
					g.Expect(gotDPUServiceChain.Spec).To(BeComparableTo(dpuservicev1.DPUServiceChainSpec{
						DPUClusterSelector: &metav1.LabelSelector{
							MatchExpressions: []metav1.LabelSelectorRequirement{
								{
									Key:      "region",
									Operator: metav1.LabelSelectorOpIn,
									Values:   []string{"us-east", "us-west"},
								},
							},
						},
						Template: dpuservicev1.ServiceChainSetSpecTemplate{
							Spec: dpuservicev1.ServiceChainSetSpec{
								NodeSelector: &metav1.LabelSelector{
									MatchExpressions: []metav1.LabelSelectorRequirement{
										{
											Key:      dpuServiceChainVersionLabelAnnotationKey,
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{gotDPUServiceChain.Name},
										},
										{
											Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{fmt.Sprintf("%s_dpudeployment", testNS.Name)},
										},
									},
								},
								Template: dpuservicev1.ServiceChainSpecTemplate{
									Spec: dpuservicev1.ServiceChainSpec{
										Switches: []dpuservicev1.Switch{
											{
												ServiceMTU: ptr.To(1500),
												Ports: []dpuservicev1.Port{
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																dpuservicev1.DPFServiceIDLabelKey:  serviceID,
																ServiceInterfaceInterfaceNameLabel: "someinterface",
															},
														},
													},
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																dpuservicev1.DPFServiceIDLabelKey:  serviceID,
																ServiceInterfaceInterfaceNameLabel: "someinterface2",
															},
															IPAM: &dpuservicev1.IPAM{
																MatchLabels: map[string]string{
																	"ipamkey1": "ipamvalue1",
																},
															},
														},
													},
												},
											},
											{
												ServiceMTU: ptr.To(3000),
												Ports: []dpuservicev1.Port{
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																dpuservicev1.DPFServiceIDLabelKey:  serviceID,
																ServiceInterfaceInterfaceNameLabel: "otherinterface",
															},
														},
													},
												},
											},
											{
												ServiceMTU: ptr.To(1500),
												Ports: []dpuservicev1.Port{
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																"key": "value",
															},
															IPAM: &dpuservicev1.IPAM{
																MatchLabels: map[string]string{
																	"ipamkey2": "ipamvalue2",
																},
															},
														},
													},
												},
											},
										},
									},
								},
							},
						},
					},
					))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})

			It("should not create the DPUServiceChain if none specified", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("checking that DPUServiceChainReconciled condition is successful and that no DPUServiceChain created")
				Eventually(func(g Gomega) {
					gotDPUDeployment := &dpuservicev1.DPUDeployment{}
					g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), gotDPUDeployment)).To(Succeed())
					g.Expect(gotDPUDeployment.Status.Conditions).To(ContainElement(
						And(
							HaveField("Type", string(dpuservicev1.ConditionDPUServiceChainsReconciled)),
							HaveField("Status", metav1.ConditionTrue),
							HaveField("Reason", string(conditions.ReasonSuccess)),
						),
					))

					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					g.Expect(gotDPUServiceChainList.Items).To(BeEmpty())
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should delete the DPUServiceChain if DPUDeployment is updated with no serviceChain specified", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)

				By("checking that the DPUServiceChain is created")
				Eventually(func(g Gomega) {
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUDeployment to not include a serviceChain anymore")
				dpuDeployment.Spec.ServiceChains = nil
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner(DPUDeploymentControllerName))).To(Succeed())

				By("checking that no DPUServiceChain exists")
				Eventually(func(g Gomega) {
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					g.Expect(gotDPUServiceChainList.Items).To(BeEmpty())
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should patch a manually modified DPUServiceChain as long as the modification is not on the version annotation", func() {
				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				dpuServiceConfig := &dpuservicev1.DPUServiceConfiguration{}
				Expect(testClient.Get(ctx, types.NamespacedName{Name: "someconfiguration", Namespace: testNS.Name}, dpuServiceConfig)).To(Succeed())
				dpuServiceTemplate := &dpuservicev1.DPUServiceTemplate{}
				Expect(testClient.Get(ctx, types.NamespacedName{Name: "sometemplate", Namespace: testNS.Name}, dpuServiceTemplate)).To(Succeed())
				versionDigest := calculateDPUServiceVersionDigest(dpuServiceConfig, dpuServiceTemplate)

				By("checking that the DPUServiceChain is created")
				var gotDPUServiceChain *dpuservicev1.DPUServiceChain
				Eventually(func(g Gomega) {
					dpuServices := getDPUServiceList()
					g.Expect(dpuServices.Items).ToNot(BeEmpty())
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))
					gotDPUServiceChain = &gotDPUServiceChainList.Items[0]

					expectedServiceID := getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest)
					By("checking the original value of the switches")
					g.Expect(gotDPUServiceChain.Spec.Template.Spec.Template.Spec.Switches).To(BeComparableTo([]dpuservicev1.Switch{
						{
							ServiceMTU: ptr.To(1500),
							Ports: []dpuservicev1.Port{
								{
									ServiceInterface: dpuservicev1.ServiceIfc{
										MatchLabels: map[string]string{
											dpuservicev1.DPFServiceIDLabelKey:  expectedServiceID,
											ServiceInterfaceInterfaceNameLabel: "someinterface",
										},
									},
								},
							},
						},
					}))

					By("checking the nodeSelector")
					g.Expect(gotDPUServiceChain.Spec.Template.Spec.NodeSelector).To(BeComparableTo(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      dpuServiceChainVersionLabelAnnotationKey,
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{gotDPUServiceChain.Name},
							},
							{
								Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{fmt.Sprintf("%s_dpudeployment", testNS.Name)},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUServiceChain manually")
				gotDPUServiceChain.Spec.Template.Spec.Template.Spec.Switches = []dpuservicev1.Switch{
					{
						Ports: []dpuservicev1.Port{
							{
								ServiceInterface: dpuservicev1.ServiceIfc{
									MatchLabels: map[string]string{
										"somelabel": "somevalue",
									},
								},
							},
						},
					},
				}
				gotDPUServiceChain.SetManagedFields(nil)
				gotDPUServiceChain.SetGroupVersionKind(dpuservicev1.DPUServiceChainGroupVersionKind)
				Expect(testClient.Patch(ctx, gotDPUServiceChain, client.Apply, client.ForceOwnership, client.FieldOwner("some-test-controller"))).To(Succeed())

				By("checking that the DPUServiceChain is reverted to the original")
				Eventually(func(g Gomega) {
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))
					g.Expect(gotDPUServiceChainList.Items[0].UID).To(Equal(gotDPUServiceChain.UID))

					expectedServiceID := getServiceID(client.ObjectKeyFromObject(dpuDeployment), "someservice", versionDigest)
					By("checking the value of the switches")
					g.Expect(gotDPUServiceChainList.Items[0].Spec.Template.Spec.Template.Spec.Switches).To(BeComparableTo([]dpuservicev1.Switch{
						{
							ServiceMTU: ptr.To(1500),
							Ports: []dpuservicev1.Port{
								{
									ServiceInterface: dpuservicev1.ServiceIfc{
										MatchLabels: map[string]string{
											dpuservicev1.DPFServiceIDLabelKey:  expectedServiceID,
											ServiceInterfaceInterfaceNameLabel: "someinterface",
										},
									},
								},
							},
						},
					}))

					By("checking the nodeSelector")
					g.Expect(gotDPUServiceChainList.Items[0].Spec.Template.Spec.NodeSelector).To(BeComparableTo(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      dpuServiceChainVersionLabelAnnotationKey,
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{gotDPUServiceChain.Name},
							},
							{
								Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{fmt.Sprintf("%s_dpudeployment", testNS.Name)},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should update the disruptive DPUServiceChain on update of dpuDeployment.Spec.ServiceChains.Switches", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				// make the DPUServiceChain disruptive
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				dpuDeployment.Spec.ServiceChains.UpgradePolicy.ApplyNodeEffect = ptr.To(true)
				dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
					{
						NameSuffix: "dpuset1",
						DPUNodeSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"nodekey1": "nodevalue1",
							},
						},
					},
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)

				By("waiting for the initial DPUServiceChains to be applied")
				var serviceID string
				Eventually(func(g Gomega) {
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))
					dpuServices := getDPUServiceList()
					g.Expect(dpuServices.Items).To(HaveLen(1))
					serviceID = ptr.Deref(dpuServices.Items[0].Spec.ServiceID, "")
				}).WithTimeout(30 * time.Second).Should(Succeed())

				chainDigest := resolveAndCalculateChainDigest(dpuDeployment.Spec.ServiceChains.Switches, getDPUServiceList().Items)

				By("modifying dpuDeployment.Spec.ServiceChains.Switches")
				dpuDeployment.Spec.ServiceChains.Switches = []dpuservicev1.DPUDeploymentSwitch{
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: "someinterface",
									Name:          "someservice",
								},
							},
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: "someinterface2",
									Name:          "someservice",
									IPAM: &dpuservicev1.IPAM{
										MatchLabels: map[string]string{
											"ipamkey1": "ipamvalue1",
										},
									},
								},
							},
						},
					},
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: "otherinterface",
									Name:          "someservice",
								},
							},
						},
					},
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								ServiceInterface: &dpuservicev1.ServiceIfc{
									MatchLabels: map[string]string{
										"key": "value",
									},
									IPAM: &dpuservicev1.IPAM{
										MatchLabels: map[string]string{
											"ipamkey2": "ipamvalue2",
										},
									},
								},
							},
						},
					},
				}

				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner(DPUDeploymentControllerName))).To(Succeed())

				// We need to get the object to calculate the digest taking into account the defaults added by the API server
				gotDPUDeployment := &dpuservicev1.DPUDeployment{}
				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), gotDPUDeployment)).To(Succeed())
				chainDigest2 := resolveAndCalculateChainDigest(gotDPUDeployment.Spec.ServiceChains.Switches, getDPUServiceList().Items)
				Expect(chainDigest2).NotTo(Equal(chainDigest))

				versions := []string{chainDigest, chainDigest2}

				By("checking that the DPUServiceChain is updated as expected")
				Eventually(func(g Gomega) {
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(2))

					By("checking the object metadata")
					obj := gotDPUServiceChainList.Items[0]

					g.Expect(obj.Labels).To(HaveLen(1))
					g.Expect(obj.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
					matchCount := 0
					for _, obj := range gotDPUServiceChainList.Items {
						for _, version := range versions {
							if obj.GetAnnotations()[dpuServiceChainVersionLabelAnnotationKey] == version {
								matchCount++
							}
						}
					}
					// expect the two versions to be present
					g.Expect(matchCount).To(Equal(len(versions)))
					g.Expect(obj.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("making the new version ready")
				gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
				Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
				Expect(gotDPUServiceChainList.Items).To(HaveLen(2))

				var currentSvcChain *dpuservicev1.DPUServiceChain
				for _, dpuServiceChain := range gotDPUServiceChainList.Items {
					if dpuServiceChain.GetAnnotations()[dpuServiceChainVersionLabelAnnotationKey] == chainDigest2 {
						currentSvcChain = &dpuServiceChain
					}
				}
				Expect(currentSvcChain).NotTo(BeNil())
				patcher = patch.NewSerialPatcher(currentSvcChain, testClient)
				currentSvcChain.Status.Conditions = []metav1.Condition{
					{
						Type:               string(conditions.TypeReady),
						Status:             metav1.ConditionTrue,
						Reason:             string(conditions.ReasonSuccess),
						LastTransitionTime: metav1.NewTime(time.Now()),
						ObservedGeneration: currentSvcChain.Generation,
					},
				}
				Expect(patcher.Patch(ctx, currentSvcChain, patch.WithFieldOwner("test"))).To(Succeed())

				By("checking that old DPUServiceChains are not deleted until DPUSet is ready")
				Consistently(func(g Gomega) {
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					Expect(gotDPUServiceChainList.Items).To(HaveLen(2))
				}).WithTimeout(5 * time.Second).Should(Succeed())

				By("marking the DPUSet ready")
				gotDPUSetList := &provisioningv1.DPUSetList{}
				Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
				Expect(gotDPUSetList.Items).ToNot(BeEmpty())
				for _, dpuSet := range gotDPUSetList.Items {
					dpuSet.Status.Conditions = []metav1.Condition{
						{
							Type:               string(conditions.TypeReady),
							Status:             metav1.ConditionTrue,
							Reason:             string(conditions.ReasonSuccess),
							LastTransitionTime: metav1.NewTime(time.Now()),
							ObservedGeneration: dpuSet.Generation,
						},
					}
					dpuSet.SetGroupVersionKind(provisioningv1.DPUSetGroupVersionKind)
					dpuSet.SetManagedFields(nil)
					Expect(testClient.Status().Patch(ctx, &dpuSet, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				By("checking that the DPUServiceChain is updated as expected")
				Eventually(func(g Gomega) {
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))

					By("checking the object metadata")
					gotDPUServiceChain := gotDPUServiceChainList.Items[0]

					g.Expect(gotDPUServiceChain.Labels).To(HaveLen(1))
					g.Expect(gotDPUServiceChain.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
					g.Expect(gotDPUServiceChain.Annotations).To(HaveKeyWithValue(dpuServiceChainVersionLabelAnnotationKey, chainDigest2))
					g.Expect(gotDPUServiceChain.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))

					By("checking the spec")
					g.Expect(gotDPUServiceChain.Spec).To(BeComparableTo(dpuservicev1.DPUServiceChainSpec{
						Template: dpuservicev1.ServiceChainSetSpecTemplate{
							Spec: dpuservicev1.ServiceChainSetSpec{
								NodeSelector: &metav1.LabelSelector{
									MatchExpressions: []metav1.LabelSelectorRequirement{
										{
											Key:      dpuServiceChainVersionLabelAnnotationKey,
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{gotDPUServiceChain.Name},
										},
										{
											Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{fmt.Sprintf("%s_dpudeployment", testNS.Name)},
										},
									},
								},
								Template: dpuservicev1.ServiceChainSpecTemplate{
									Spec: dpuservicev1.ServiceChainSpec{
										Switches: []dpuservicev1.Switch{
											{
												ServiceMTU: ptr.To(1500),
												Ports: []dpuservicev1.Port{
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																dpuservicev1.DPFServiceIDLabelKey:  serviceID,
																ServiceInterfaceInterfaceNameLabel: "someinterface",
															},
														},
													},
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																dpuservicev1.DPFServiceIDLabelKey:  serviceID,
																ServiceInterfaceInterfaceNameLabel: "someinterface2",
															},
															IPAM: &dpuservicev1.IPAM{
																MatchLabels: map[string]string{
																	"ipamkey1": "ipamvalue1",
																},
															},
														},
													},
												},
											},
											{
												ServiceMTU: ptr.To(1500),
												Ports: []dpuservicev1.Port{
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																dpuservicev1.DPFServiceIDLabelKey:  serviceID,
																ServiceInterfaceInterfaceNameLabel: "otherinterface",
															},
														},
													},
												},
											},
											{
												ServiceMTU: ptr.To(1500),
												Ports: []dpuservicev1.Port{
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																"key": "value",
															},
															IPAM: &dpuservicev1.IPAM{
																MatchLabels: map[string]string{
																	"ipamkey2": "ipamvalue2",
																},
															},
														},
													},
												},
											},
										},
									},
								},
							},
						},
					},
					))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should not create new DPUServiceChain, when chain is disruptive, on update of the .spec.dpuClusterSelector in the DPUDeployment", func() {
				By("Creating the DPUDeployment with initial DPUClusterSelector")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				dpuDeployment.Spec.ServiceChains.UpgradePolicy.ApplyNodeEffect = ptr.To(true)
				dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
					{
						NameSuffix: "set1",
						DPUClusterSelector: map[string]string{
							"region": "us-west",
						},
					},
				}
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("waiting for the initial DPUServiceChain to be applied")
				var initialDPUServiceChainUID types.UID
				var chainDigest string
				Eventually(func(g Gomega) {
					dpuServices := getDPUServiceList()
					g.Expect(dpuServices.Items).ToNot(BeEmpty())
					chainDigest = resolveAndCalculateChainDigest(dpuDeployment.Spec.ServiceChains.Switches, dpuServices.Items)
					gotDPUServiceChainList := getDPUServiceChainList()
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))
					initialDPUServiceChainUID = gotDPUServiceChainList.Items[0].UID
					g.Expect(gotDPUServiceChainList.Items[0].Annotations).To(HaveKeyWithValue(dpuServiceChainVersionLabelAnnotationKey, chainDigest))
					g.Expect(gotDPUServiceChainList.Items[0].Spec.DPUClusterSelector).To(BeComparableTo(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "region",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"us-west"},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("modifying the DPUClusterSelector in the DPUDeployment by updating DPUSets")
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)
				dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
					{
						NameSuffix: "set1",
						DPUClusterSelector: map[string]string{
							"region": "us-west",
						},
					},
					{
						NameSuffix: "set2",
						DPUClusterSelector: map[string]string{
							"region": "us-east",
						},
					},
				}
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner("test"))).To(Succeed())

				By("checking that the DPUServiceChain is NOT recreated but updated in place")
				Eventually(func(g Gomega) {
					gotDPUServiceChainList := getDPUServiceChainList()
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))

					dpuServiceChain := gotDPUServiceChainList.Items[0]
					g.Expect(dpuServiceChain.UID).To(Equal(initialDPUServiceChainUID))
					g.Expect(dpuServiceChain.Annotations).To(HaveKeyWithValue(dpuServiceChainVersionLabelAnnotationKey, chainDigest))

					By("verifying the DPUClusterSelector is updated with aggregated values")
					g.Expect(dpuServiceChain.Spec.DPUClusterSelector).To(BeComparableTo(&metav1.LabelSelector{
						MatchExpressions: []metav1.LabelSelectorRequirement{
							{
								Key:      "region",
								Operator: metav1.LabelSelectorOpIn,
								Values:   []string{"us-east", "us-west"},
							},
						},
					}))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should update the disruptive DPUServiceChain to non-diruptive", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				// make the DPUServiceChain disruptive
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				dpuDeployment.Spec.ServiceChains.UpgradePolicy.ApplyNodeEffect = ptr.To(true)
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)

				By("waiting for the initial DPUServiceChains to be applied")
				var firstDPUServiceChain *dpuservicev1.DPUServiceChain
				var serviceID string
				Eventually(func(g Gomega) {
					gotDPUServiceChainList := getDPUServiceChainList()
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))
					firstDPUServiceChain = &gotDPUServiceChainList.Items[0]
					dpuServices := getDPUServiceList()
					g.Expect(dpuServices.Items).To(HaveLen(1))
					serviceID = ptr.Deref(dpuServices.Items[0].Spec.ServiceID, "")
				}).WithTimeout(30 * time.Second).Should(Succeed())

				chainDigest := resolveAndCalculateChainDigest(dpuDeployment.Spec.ServiceChains.Switches, getDPUServiceList().Items)

				By("modifying dpuDeployment.Spec.ServiceChains.Switches")
				dpuDeployment.Spec.ServiceChains = &dpuservicev1.ServiceChains{
					// make the DPUServiceChain non-disruptive
					UpgradePolicy: dpuservicev1.UpgradePolicy{
						ApplyNodeEffect: ptr.To(false),
					},
					Switches: []dpuservicev1.DPUDeploymentSwitch{
						{
							Ports: []dpuservicev1.DPUDeploymentPort{
								{
									Service: &dpuservicev1.DPUDeploymentService{
										InterfaceName: "someinterface",
										Name:          "someservice",
									},
								},
								{
									Service: &dpuservicev1.DPUDeploymentService{
										InterfaceName: "someinterface2",
										Name:          "someservice",
										IPAM: &dpuservicev1.IPAM{
											MatchLabels: map[string]string{
												"ipamkey1": "ipamvalue1",
											},
										},
									},
								},
							},
						},
						{
							Ports: []dpuservicev1.DPUDeploymentPort{
								{
									Service: &dpuservicev1.DPUDeploymentService{
										InterfaceName: "otherinterface",
										Name:          "someservice",
									},
								},
							},
						},
						{
							Ports: []dpuservicev1.DPUDeploymentPort{
								{
									ServiceInterface: &dpuservicev1.ServiceIfc{
										MatchLabels: map[string]string{
											"key": "value",
										},
										IPAM: &dpuservicev1.IPAM{
											MatchLabels: map[string]string{
												"ipamkey2": "ipamvalue2",
											},
										},
									},
								},
							},
						},
					},
				}
				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner(DPUDeploymentControllerName))).To(Succeed())

				// We need to get the object to calculate the digest taking into account the defaults added by the API server
				gotDPUDeployment := &dpuservicev1.DPUDeployment{}
				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), gotDPUDeployment)).To(Succeed())
				chainDigest2 := resolveAndCalculateChainDigest(gotDPUDeployment.Spec.ServiceChains.Switches, getDPUServiceList().Items)
				Expect(chainDigest2).NotTo(Equal(chainDigest))

				By("checking that the DPUServiceChain is updated as expected")
				Eventually(func(g Gomega) {
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))

					By("checking the object metadata")
					gotDPUServiceChain := gotDPUServiceChainList.Items[0]

					g.Expect(gotDPUServiceChain.Labels).To(HaveLen(1))
					g.Expect(gotDPUServiceChain.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
					g.Expect(gotDPUServiceChain.Annotations).To(HaveKeyWithValue(dpuServiceChainVersionLabelAnnotationKey, chainDigest2))
					g.Expect(gotDPUServiceChain.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))

					By("checking the spec")
					g.Expect(gotDPUServiceChain.Spec).To(BeComparableTo(dpuservicev1.DPUServiceChainSpec{
						Template: dpuservicev1.ServiceChainSetSpecTemplate{
							Spec: dpuservicev1.ServiceChainSetSpec{
								NodeSelector: &metav1.LabelSelector{
									MatchExpressions: []metav1.LabelSelectorRequirement{
										{
											Key:      dpuServiceChainVersionLabelAnnotationKey,
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{firstDPUServiceChain.Name},
										},
										{
											Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{fmt.Sprintf("%s_dpudeployment", testNS.Name)},
										},
									},
								},
								Template: dpuservicev1.ServiceChainSpecTemplate{
									Spec: dpuservicev1.ServiceChainSpec{
										Switches: []dpuservicev1.Switch{
											{
												ServiceMTU: ptr.To(1500),
												Ports: []dpuservicev1.Port{
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																dpuservicev1.DPFServiceIDLabelKey:  serviceID,
																ServiceInterfaceInterfaceNameLabel: "someinterface",
															},
														},
													},
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																dpuservicev1.DPFServiceIDLabelKey:  serviceID,
																ServiceInterfaceInterfaceNameLabel: "someinterface2",
															},
															IPAM: &dpuservicev1.IPAM{
																MatchLabels: map[string]string{
																	"ipamkey1": "ipamvalue1",
																},
															},
														},
													},
												},
											},
											{
												ServiceMTU: ptr.To(1500),
												Ports: []dpuservicev1.Port{
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																dpuservicev1.DPFServiceIDLabelKey:  serviceID,
																ServiceInterfaceInterfaceNameLabel: "otherinterface",
															},
														},
													},
												},
											},
											{
												ServiceMTU: ptr.To(1500),
												Ports: []dpuservicev1.Port{
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																"key": "value",
															},
															IPAM: &dpuservicev1.IPAM{
																MatchLabels: map[string]string{
																	"ipamkey2": "ipamvalue2",
																},
															},
														},
													},
												},
											},
										},
									},
								},
							},
						},
					},
					))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
			It("should update the DPUServiceChain on update of dpuDeployment.Spec.ServiceChains.Switches", func() {
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)
				patcher := patch.NewSerialPatcher(dpuDeployment, testClient)

				By("waiting for the initial DPUServiceChains to be applied")
				var dpuServiceChainUID types.UID
				var serviceID string
				Eventually(func(g Gomega) {
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))
					for _, dpuServiceChain := range gotDPUServiceChainList.Items {
						dpuServiceChainUID = dpuServiceChain.UID
					}
					dpuServices := getDPUServiceList()
					g.Expect(dpuServices.Items).To(HaveLen(1))
					serviceID = ptr.Deref(dpuServices.Items[0].Spec.ServiceID, "")
				}).WithTimeout(30 * time.Second).Should(Succeed())

				chainDigest := resolveAndCalculateChainDigest(dpuDeployment.Spec.ServiceChains.Switches, getDPUServiceList().Items)

				By("modifying dpuDeployment.Spec.ServiceChains.Switches")
				dpuDeployment.Spec.ServiceChains.Switches = []dpuservicev1.DPUDeploymentSwitch{
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: "someinterface",
									Name:          "someservice",
								},
							},
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: "someinterface2",
									Name:          "someservice",
									IPAM: &dpuservicev1.IPAM{
										MatchLabels: map[string]string{
											"ipamkey1": "ipamvalue1",
										},
									},
								},
							},
						},
					},
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: "otherinterface",
									Name:          "someservice",
								},
							},
						},
					},
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								ServiceInterface: &dpuservicev1.ServiceIfc{
									MatchLabels: map[string]string{
										"key": "value",
									},
									IPAM: &dpuservicev1.IPAM{
										MatchLabels: map[string]string{
											"ipamkey2": "ipamvalue2",
										},
									},
								},
							},
						},
					},
				}

				Expect(patcher.Patch(ctx, dpuDeployment, patch.WithFieldOwner(DPUDeploymentControllerName))).To(Succeed())

				// We need to get the object to calculate the digest taking into account the defaults added by the API server
				gotDPUDeployment := &dpuservicev1.DPUDeployment{}
				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), gotDPUDeployment)).To(Succeed())
				chainDigest2 := resolveAndCalculateChainDigest(gotDPUDeployment.Spec.ServiceChains.Switches, getDPUServiceList().Items)
				Expect(chainDigest2).NotTo(Equal(chainDigest))

				By("checking that the DPUServiceChain is updated as expected")
				Eventually(func(g Gomega) {
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))

					By("checking the object metadata")
					gotDPUServiceChain := gotDPUServiceChainList.Items[0]

					g.Expect(gotDPUServiceChain.Labels).To(HaveLen(1))
					g.Expect(gotDPUServiceChain.Labels).To(HaveKeyWithValue("svc.dpu.nvidia.com/owned-by-dpudeployment", fmt.Sprintf("%s_dpudeployment", testNS.Name)))
					g.Expect(gotDPUServiceChain.Annotations).To(HaveKeyWithValue(dpuServiceChainVersionLabelAnnotationKey, chainDigest2))
					g.Expect(gotDPUServiceChain.OwnerReferences).To(ConsistOf(*metav1.NewControllerRef(dpuDeployment, dpuservicev1.DPUDeploymentGroupVersionKind)))
					g.Expect(dpuServiceChainUID).To(Equal(gotDPUServiceChain.UID))

					By("checking the spec")
					g.Expect(gotDPUServiceChain.Spec).To(BeComparableTo(dpuservicev1.DPUServiceChainSpec{
						Template: dpuservicev1.ServiceChainSetSpecTemplate{
							Spec: dpuservicev1.ServiceChainSetSpec{
								NodeSelector: &metav1.LabelSelector{
									MatchExpressions: []metav1.LabelSelectorRequirement{
										{
											Key:      dpuServiceChainVersionLabelAnnotationKey,
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{gotDPUServiceChain.Name},
										},
										{
											Key:      "svc.dpu.nvidia.com/owned-by-dpudeployment",
											Operator: metav1.LabelSelectorOpIn,
											Values:   []string{fmt.Sprintf("%s_dpudeployment", testNS.Name)},
										},
									},
								},
								Template: dpuservicev1.ServiceChainSpecTemplate{
									Spec: dpuservicev1.ServiceChainSpec{
										Switches: []dpuservicev1.Switch{
											{
												ServiceMTU: ptr.To(1500),
												Ports: []dpuservicev1.Port{
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																dpuservicev1.DPFServiceIDLabelKey:  serviceID,
																ServiceInterfaceInterfaceNameLabel: "someinterface",
															},
														},
													},
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																dpuservicev1.DPFServiceIDLabelKey:  serviceID,
																ServiceInterfaceInterfaceNameLabel: "someinterface2",
															},
															IPAM: &dpuservicev1.IPAM{
																MatchLabels: map[string]string{
																	"ipamkey1": "ipamvalue1",
																},
															},
														},
													},
												},
											},
											{
												ServiceMTU: ptr.To(1500),
												Ports: []dpuservicev1.Port{
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																dpuservicev1.DPFServiceIDLabelKey:  serviceID,
																ServiceInterfaceInterfaceNameLabel: "otherinterface",
															},
														},
													},
												},
											},
											{
												ServiceMTU: ptr.To(1500),
												Ports: []dpuservicev1.Port{
													{
														ServiceInterface: dpuservicev1.ServiceIfc{
															MatchLabels: map[string]string{
																"key": "value",
															},
															IPAM: &dpuservicev1.IPAM{
																MatchLabels: map[string]string{
																	"ipamkey2": "ipamvalue2",
																},
															},
														},
													},
												},
											},
										},
									},
								},
							},
						},
					},
					))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})

			It("should create new DPUServiceChain on manual deletion of the DPUServiceChain", func() {
				By("Creating the DPUDeployment")
				dpuDeployment := getMinimalDPUDeployment(testNS.Name)
				dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
				dpuDeployment.Spec.ServiceChains = initialServiceChainsSettings
				Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

				By("waiting for the initial DPUServiceChain to be applied")
				Eventually(func(g Gomega) {
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))
				}).WithTimeout(30 * time.Second).Should(Succeed())

				By("manually deleting the DPUServiceChain")
				Consistently(func(g Gomega) {
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					if len(gotDPUServiceChainList.Items) == 0 {
						return
					}
					g.Expect(testutils.CleanupAndWait(ctx, testClient, &gotDPUServiceChainList.Items[0])).To(Succeed())
				}).WithTimeout(5 * time.Second).Should(Succeed())

				By("checking that the DPUServiceChain is created")
				Eventually(func(g Gomega) {
					gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
					g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
					g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))
				}).WithTimeout(30 * time.Second).Should(Succeed())
			})
		})

		Context("Tracing", func() {
			const testTraceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
			var tracedCtx context.Context
			BeforeEach(func() {
				DeferCleanup(tracing.EnableForTest())
				By("Creating the context of a reconcile whose DPUDeployment carries a traceparent")
				dpuDeployment := &dpuservicev1.DPUDeployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "traced",
						Namespace:   testNS.Name,
						UID:         "traced-uid",
						Annotations: map[string]string{tracing.TraceParentAnnotation: testTraceParent},
					},
				}
				var endSpan func(*error)
				tracedCtx, endSpan = tracing.ReconcileSpan(ctx, "test", dpuDeployment)
				endSpan(nil)
			})

			Context("When checking reconcileDPUSets()", func() {
				var dpuDeployment *dpuservicev1.DPUDeployment
				BeforeEach(func() {
					dpuDeployment = getMinimalDPUDeployment(testNS.Name)
					dpuDeployment.UID = "dpudeployment-uid"
					dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
					dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{{NameSuffix: "dpuset1", DPUNodeSelector: &metav1.LabelSelector{}}}
					DeferCleanup(func() {
						Expect(testClient.DeleteAllOf(ctx, &provisioningv1.DPUSet{}, client.InNamespace(testNS.Name))).To(Succeed())
					})
				})
				It("should copy the trace context to the DPUSets it creates", func() {
					Expect(reconcileDPUSets(tracedCtx, testClient, dpuDeployment, nil, false)).To(Succeed())

					dpuSetList := &provisioningv1.DPUSetList{}
					Expect(testClient.List(ctx, dpuSetList, client.InNamespace(testNS.Name))).To(Succeed())
					Expect(dpuSetList.Items).To(HaveLen(1))
					Expect(dpuSetList.Items[0].Annotations).To(HaveKeyWithValue(tracing.GeneratedTraceParentAnnotation, testTraceParent))
				})
				It("should copy the trace context to the DPUSets it updates", func() {
					By("creating the DPUSets without a trace context")
					Expect(reconcileDPUSets(ctx, testClient, dpuDeployment, nil, false)).To(Succeed())

					By("reconciling them again with a trace context")
					Expect(reconcileDPUSets(tracedCtx, testClient, dpuDeployment, nil, false)).To(Succeed())

					dpuSetList := &provisioningv1.DPUSetList{}
					Expect(testClient.List(ctx, dpuSetList, client.InNamespace(testNS.Name))).To(Succeed())
					Expect(dpuSetList.Items).To(HaveLen(1))
					Expect(dpuSetList.Items[0].Annotations).To(HaveKeyWithValue(tracing.GeneratedTraceParentAnnotation, testTraceParent))
				})
			})

			Context("When checking pauseStaleDPUServices()", func() {
				It("should copy the trace context to the DPUService it pauses", func() {
					dpuService := getMinimalInClusterDPUServiceCreatedByDPUDeployment(testNS.Name)
					Expect(testClient.Create(ctx, dpuService)).To(Succeed())
					DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuService)

					// Other controllers may update the DPUService after the create, do not apply against a stale resourceVersion.
					stale := dpuService.DeepCopy()
					stale.ResourceVersion = ""
					stale.SetGroupVersionKind(dpuservicev1.DPUServiceGroupVersionKind)
					Expect(pauseStaleDPUServices(tracedCtx, testClient, []dpuservicev1.DPUService{*stale})).To(Succeed())

					got := &dpuservicev1.DPUService{}
					Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuService), got)).To(Succeed())
					Expect(got.Spec.Paused).To(HaveValue(BeTrue()))
					Expect(got.Annotations).To(HaveKeyWithValue(tracing.GeneratedTraceParentAnnotation, testTraceParent))
				})
			})

			Context("When checking cleanStaleDPUServices()", func() {
				It("should copy the trace context to the DPUService it resumes for deletion", func() {
					dpuService := getMinimalInClusterDPUServiceCreatedByDPUDeployment(testNS.Name)
					dpuService.Finalizers = []string{"test/finalizer"}
					Expect(testClient.Create(ctx, dpuService)).To(Succeed())
					DeferCleanup(func() {
						// The finalizer keeps the DPUService around after the delete, remove it for the cleanup.
						got := &dpuservicev1.DPUService{}
						Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuService), got)).To(Succeed())
						got.Finalizers = nil
						Expect(testClient.Update(ctx, got)).To(Succeed())
					})

					stale := dpuService.DeepCopy()
					stale.ResourceVersion = ""
					Expect(cleanStaleDPUServices(tracedCtx, testClient, []dpuservicev1.DPUService{*stale})).To(Succeed())

					got := &dpuservicev1.DPUService{}
					Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuService), got)).To(Succeed())
					Expect(got.Spec.Paused).To(HaveValue(BeFalse()))
					Expect(got.Annotations).To(HaveKeyWithValue(tracing.GeneratedTraceParentAnnotation, testTraceParent))
				})
			})
		})
	})

	Context("When checking the status transitions", func() {
		var testNS *corev1.Namespace
		var i *informer.TestInformer
		BeforeEach(func() {
			By("Creating the namespaces")
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNS)

			By("Creating the informer infrastructure for DPUDeployment")
			i = informer.NewInformer(cfg, dpuservicev1.DPUDeploymentGroupVersionKind, testNS.Name, "dpudeployments")
			DeferCleanup(i.Cleanup)
			go i.Run()
			Eventually(i.HasSynced).WithTimeout(5 * time.Second).WithPolling(100 * time.Millisecond).Should(BeTrue())

			DeferCleanup(cleanDPUDeploymentDerivatives, testNS.Name)
		})
		It("DPUDeployment has all the conditions with Pending Reason at start of the reconciliation loop", func() {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

			Eventually(func(g Gomega) []metav1.Condition {
				ev := &informer.Event{}
				g.Eventually(i.UpdateEvents).Should(Receive(ev))
				oldObj := &dpuservicev1.DPUDeployment{}
				newObj := &dpuservicev1.DPUDeployment{}
				g.Expect(testClient.Scheme().Convert(ev.OldObj, oldObj, nil)).ToNot(HaveOccurred())
				g.Expect(testClient.Scheme().Convert(ev.NewObj, newObj, nil)).ToNot(HaveOccurred())

				g.Expect(oldObj.Status.Conditions).To(BeEmpty())
				g.Expect(newObj.Status.Conditions).ToNot(BeEmpty())
				return newObj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ConsistOf(
				And(
					HaveField("Type", string(conditions.TypeReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionPreReqsReady)),
					HaveField("Status", metav1.ConditionUnknown),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionResourceFittingReady)),
					HaveField("Status", metav1.ConditionUnknown),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionVersionMatchingReady)),
					HaveField("Status", metav1.ConditionUnknown),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUSetsReconciled)),
					HaveField("Status", metav1.ConditionUnknown),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServicesReconciled)),
					HaveField("Status", metav1.ConditionUnknown),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceChainsReconciled)),
					HaveField("Status", metav1.ConditionUnknown),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceInterfacesReconciled)),
					HaveField("Status", metav1.ConditionUnknown),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUSetsReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServicesReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceChainsReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceInterfacesReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
			))
		})
		It("DPUDeployment has all *Reconciled conditions with Success Reason at the end of a successful reconciliation loop but *Ready with Pending reason on underlying object not ready", func() {
			By("Creating the dependencies")
			bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

			dpuFlavor := getMinimalDPUFlavor(testNS.Name)
			Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{{Name: "someinterface", Network: "somenad"}}
			Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

			dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

			By("Creating the DPUDeployment")
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
				{
					NameSuffix: "some",
				},
			}
			dpuDeployment.Spec.ServiceChains = &dpuservicev1.ServiceChains{
				Switches: []dpuservicev1.DPUDeploymentSwitch{
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: "someinterface",
									Name:          "someservice",
								},
							},
						},
					},
				},
			}
			Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

			By("Checking the conditions")
			Eventually(func(g Gomega) []metav1.Condition {
				ev := &informer.Event{}
				g.Eventually(i.UpdateEvents).Should(Receive(ev))
				oldObj := &dpuservicev1.DPUDeployment{}
				newObj := &dpuservicev1.DPUDeployment{}
				g.Expect(testClient.Scheme().Convert(ev.OldObj, oldObj, nil)).ToNot(HaveOccurred())
				g.Expect(testClient.Scheme().Convert(ev.NewObj, newObj, nil)).ToNot(HaveOccurred())

				g.Expect(oldObj.Status.Conditions).To(ContainElement(
					And(
						HaveField("Type", string(dpuservicev1.ConditionPreReqsReady)),
						HaveField("Status", metav1.ConditionUnknown),
						HaveField("Reason", string(conditions.ReasonPending)),
					),
				))
				return newObj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ConsistOf(
				And(
					HaveField("Type", string(conditions.TypeReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionPreReqsReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionResourceFittingReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionVersionMatchingReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUSetsReconciled)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServicesReconciled)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceChainsReconciled)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceInterfacesReconciled)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUSetsReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServicesReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceChainsReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceInterfacesReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
			))
		})
		It("DPUDeployment has all conditions with Success Reason at the end of a successful reconciliation loop and underlying object ready", func() {
			By("Creating the dependencies")
			bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

			dpuFlavor := getMinimalDPUFlavor(testNS.Name)
			Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{{Name: "someinterface", Network: "somenad"}}
			Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

			dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)

			By("Creating the DPUDeployment")
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
				{
					NameSuffix: "some",
				},
			}
			dpuDeployment.Spec.ServiceChains = &dpuservicev1.ServiceChains{
				Switches: []dpuservicev1.DPUDeploymentSwitch{
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: "someinterface",
									Name:          "someservice",
								},
							},
						},
					},
				},
			}
			Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

			By("Updating the status of the underlying dependencies")
			Eventually(func(g Gomega) {
				gotDPUServiceList := &dpuservicev1.DPUServiceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
					Namespace: testNS.Name,
				})).To(Succeed())
				g.Expect(gotDPUServiceList.Items).ToNot(BeEmpty())
				for _, dpuService := range gotDPUServiceList.Items {
					dpuService.Status.Conditions = []metav1.Condition{
						{
							Type:               string(conditions.TypeReady),
							Status:             metav1.ConditionTrue,
							Reason:             string(conditions.ReasonSuccess),
							LastTransitionTime: metav1.NewTime(time.Now()),
							ObservedGeneration: dpuService.Generation,
						},
					}
					dpuService.SetGroupVersionKind(dpuservicev1.DPUServiceGroupVersionKind)
					dpuService.SetManagedFields(nil)
					g.Expect(testClient.Status().Patch(ctx, &dpuService, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
				g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
				g.Expect(gotDPUServiceChainList.Items).ToNot(BeEmpty())
				for _, dpuServiceChain := range gotDPUServiceChainList.Items {
					dpuServiceChain.Status.Conditions = []metav1.Condition{
						{
							Type:               string(conditions.TypeReady),
							Status:             metav1.ConditionTrue,
							Reason:             string(conditions.ReasonSuccess),
							LastTransitionTime: metav1.NewTime(time.Now()),
							ObservedGeneration: dpuServiceChain.Generation,
						},
					}
					dpuServiceChain.SetGroupVersionKind(dpuservicev1.DPUServiceChainGroupVersionKind)
					dpuServiceChain.SetManagedFields(nil)
					g.Expect(testClient.Status().Patch(ctx, &dpuServiceChain, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
				g.Expect(gotDPUServiceInterfaceList.Items).ToNot(BeEmpty())
				for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
					dpuServiceInterface.Status.Conditions = []metav1.Condition{
						{
							Type:               string(conditions.TypeReady),
							Status:             metav1.ConditionTrue,
							Reason:             string(conditions.ReasonSuccess),
							LastTransitionTime: metav1.NewTime(time.Now()),
							ObservedGeneration: dpuServiceInterface.Generation,
						},
					}
					dpuServiceInterface.SetGroupVersionKind(dpuservicev1.DPUServiceInterfaceGroupVersionKind)
					dpuServiceInterface.SetManagedFields(nil)
					g.Expect(testClient.Status().Patch(ctx, &dpuServiceInterface, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				gotDPUSetList := &provisioningv1.DPUSetList{}
				g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
				g.Expect(gotDPUSetList.Items).ToNot(BeEmpty())
				for _, dpuSet := range gotDPUSetList.Items {
					dpuSet.Status.Conditions = []metav1.Condition{
						{
							Type:               string(conditions.TypeReady),
							Status:             metav1.ConditionTrue,
							Reason:             string(conditions.ReasonSuccess),
							LastTransitionTime: metav1.NewTime(time.Now()),
							ObservedGeneration: dpuSet.Generation,
						},
					}
					dpuSet.SetGroupVersionKind(provisioningv1.DPUSetGroupVersionKind)
					dpuSet.SetManagedFields(nil)
					g.Expect(testClient.Status().Patch(ctx, &dpuSet, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Checking the conditions")
			Eventually(func(g Gomega) []metav1.Condition {
				ev := &informer.Event{}
				g.Eventually(i.UpdateEvents).Should(Receive(ev))
				oldObj := &dpuservicev1.DPUDeployment{}
				newObj := &dpuservicev1.DPUDeployment{}
				g.Expect(testClient.Scheme().Convert(ev.OldObj, oldObj, nil)).ToNot(HaveOccurred())
				g.Expect(testClient.Scheme().Convert(ev.NewObj, newObj, nil)).ToNot(HaveOccurred())
				return newObj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ConsistOf(
				And(
					HaveField("Type", string(conditions.TypeReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionPreReqsReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionResourceFittingReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionVersionMatchingReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUSetsReconciled)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServicesReconciled)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceChainsReconciled)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceInterfacesReconciled)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUSetsReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServicesReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceChainsReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceInterfacesReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
			))
		})
		It("DPUDeployment has condition ResourceFittingReady with Failed Reason when the resources of the underlying DPUServices can't fit the selected DPUs", func() {
			By("Creating the dependencies")
			bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

			dpuFlavor := getMinimalDPUFlavor(testNS.Name)
			dpuFlavor.Spec.DPUResources = corev1.ResourceList{"cpu": resource.MustParse("5")}
			Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

			dpuServiceTemplate := getMinimalDPUServiceTemplate(testNS.Name)
			dpuServiceTemplate.Spec.ResourceRequirements = make(corev1.ResourceList)
			dpuServiceTemplate.Spec.ResourceRequirements["cpu"] = resource.MustParse("6")
			Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
			patchDPUServiceTemplateWithStatus(dpuServiceTemplate)

			By("Creating the DPUDeployment")
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

			By("Checking the conditions")
			Eventually(func(g Gomega) []metav1.Condition {
				ev := &informer.Event{}
				g.Eventually(i.UpdateEvents).Should(Receive(ev))
				oldObj := &dpuservicev1.DPUDeployment{}
				newObj := &dpuservicev1.DPUDeployment{}
				g.Expect(testClient.Scheme().Convert(ev.OldObj, oldObj, nil)).ToNot(HaveOccurred())
				g.Expect(testClient.Scheme().Convert(ev.NewObj, newObj, nil)).ToNot(HaveOccurred())

				g.Expect(oldObj.Status.Conditions).To(ContainElement(
					And(
						HaveField("Type", string(dpuservicev1.ConditionPreReqsReady)),
						HaveField("Status", metav1.ConditionUnknown),
						HaveField("Reason", string(conditions.ReasonPending)),
					),
				))
				return newObj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ContainElement(
				And(
					HaveField("Type", string(dpuservicev1.ConditionResourceFittingReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonFailure)),
				),
			))
		})
		It("DPUDeployment has condition PrerequisitesReady with Error Reason at the end of first reconciliation loop that failed on dependencies", func() {
			// Add DPUDeployment
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

			Eventually(func(g Gomega) []metav1.Condition {
				ev := &informer.Event{}
				g.Eventually(i.UpdateEvents).Should(Receive(ev))
				oldObj := &dpuservicev1.DPUDeployment{}
				newObj := &dpuservicev1.DPUDeployment{}
				g.Expect(testClient.Scheme().Convert(ev.OldObj, oldObj, nil)).ToNot(HaveOccurred())
				g.Expect(testClient.Scheme().Convert(ev.NewObj, newObj, nil)).ToNot(HaveOccurred())

				g.Expect(oldObj.Status.Conditions).To(ContainElement(
					And(
						HaveField("Type", string(dpuservicev1.ConditionPreReqsReady)),
						HaveField("Status", metav1.ConditionUnknown),
						HaveField("Reason", string(conditions.ReasonPending)),
					),
				))
				return newObj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ContainElement(
				And(
					HaveField("Type", string(dpuservicev1.ConditionPreReqsReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
			))
		})
		It("DPUDeployment has condition VersionMatchingReady with Error Reason at the end of first reconciliation loop that failed on dependencies", func() {
			By("Creating the dependencies")
			bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

			dpuFlavor := getMinimalDPUFlavor(testNS.Name)
			Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

			dpuServiceTemplate := getMinimalDPUServiceTemplate(testNS.Name)
			Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
			dpuServiceTemplate.Status.Versions = make(map[string]string)
			dpuServiceTemplate.Status.Versions["dpu.nvidia.com/doca-version"] = ">=2.10"
			patchDPUServiceTemplateWithStatus(dpuServiceTemplate)

			By("Creating the DPUDeployment")
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

			Eventually(func(g Gomega) []metav1.Condition {
				ev := &informer.Event{}
				g.Eventually(i.UpdateEvents).Should(Receive(ev))
				oldObj := &dpuservicev1.DPUDeployment{}
				newObj := &dpuservicev1.DPUDeployment{}
				g.Expect(testClient.Scheme().Convert(ev.OldObj, oldObj, nil)).ToNot(HaveOccurred())
				g.Expect(testClient.Scheme().Convert(ev.NewObj, newObj, nil)).ToNot(HaveOccurred())

				g.Expect(oldObj.Status.Conditions).To(ContainElement(
					And(
						HaveField("Type", string(dpuservicev1.ConditionVersionMatchingReady)),
						HaveField("Status", metav1.ConditionUnknown),
						HaveField("Reason", string(conditions.ReasonPending)),
					),
				))
				return newObj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ContainElement(
				And(
					HaveField("Type", string(dpuservicev1.ConditionVersionMatchingReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonError)),
				),
			))
		})
		It("DPUDeployment has condition Deleting with AwaitingDeletion Reason when there are still objects in the cluster", func() {
			By("Creating the dependencies")
			bfb := createMinimalBFBWithStatus("somebfb", testNS.Name)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, bfb)

			dpuFlavor := getMinimalDPUFlavor(testNS.Name)
			Expect(testClient.Create(ctx, dpuFlavor)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuFlavor)

			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{{Name: "someinterface", Network: "somenad"}}
			Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

			dpuServiceTemplate := createMinimalDPUServiceTemplateWithStatus(testNS.Name)
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
			objs := make(map[client.Object]interface{})

			By("Creating the DPUDeployment")
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
				{
					NameSuffix: "dpuset1",
					DPUNodeSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"nodekey1": "nodevalue1",
						},
					},
					DPUDeviceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"dpukey1": "dpuvalue1",
						},
					},
					DPUAnnotations: map[string]string{
						"annotationkey1": "annotationvalue1",
					},
				},
			}
			dpuDeployment.Spec.ServiceChains = &dpuservicev1.ServiceChains{
				Switches: []dpuservicev1.DPUDeploymentSwitch{
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: "someinterface",
									Name:          "someservice",
								},
							},
						},
					},
				},
			}
			Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuDeployment)

			By("Checking that the underlying resources are created and adding fake finalizer")
			DeferCleanup(func() {
				By("Cleaning up the finalizers so that objects can be deleted")
				for obj := range objs {
					Expect(client.IgnoreNotFound(testClient.Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":[]}}`))))).To(Succeed())
				}
			})
			Eventually(func(g Gomega) {
				gotDPUServiceList := &dpuservicev1.DPUServiceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
					Namespace: testNS.Name,
				})).To(Succeed())
				g.Expect(gotDPUServiceList.Items).ToNot(BeEmpty())
				for _, dpuService := range gotDPUServiceList.Items {
					objs[&dpuService] = struct{}{}
					dpuService.SetFinalizers([]string{"test.dpu.nvidia.com/test"})
					dpuService.SetGroupVersionKind(dpuservicev1.DPUServiceGroupVersionKind)
					dpuService.SetManagedFields(nil)
					g.Expect(testClient.Patch(ctx, &dpuService, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}

				gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
				g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
				g.Expect(gotDPUServiceChainList.Items).ToNot(BeEmpty())
				for _, dpuServiceChain := range gotDPUServiceChainList.Items {
					objs[&dpuServiceChain] = struct{}{}
					dpuServiceChain.SetFinalizers([]string{"test.dpu.nvidia.com/test"})
					dpuServiceChain.SetGroupVersionKind(dpuservicev1.DPUServiceChainGroupVersionKind)
					dpuServiceChain.SetManagedFields(nil)
					g.Expect(testClient.Patch(ctx, &dpuServiceChain, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}
				gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
				g.Expect(gotDPUServiceInterfaceList.Items).ToNot(BeEmpty())
				for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
					objs[&dpuServiceInterface] = struct{}{}
					dpuServiceInterface.SetFinalizers([]string{"test.dpu.nvidia.com/test"})
					dpuServiceInterface.SetGroupVersionKind(dpuservicev1.DPUServiceInterfaceGroupVersionKind)
					dpuServiceInterface.SetManagedFields(nil)
					g.Expect(testClient.Patch(ctx, &dpuServiceInterface, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}
				gotDPUSetList := &provisioningv1.DPUSetList{}
				g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
				g.Expect(gotDPUSetList.Items).ToNot(BeEmpty())
				for _, dpuSet := range gotDPUSetList.Items {
					objs[&dpuSet] = struct{}{}
					dpuSet.SetFinalizers([]string{"test.dpu.nvidia.com/test"})
					dpuSet.SetGroupVersionKind(provisioningv1.DPUSetGroupVersionKind)
					dpuSet.SetManagedFields(nil)
					g.Expect(testClient.Patch(ctx, &dpuSet, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
				}
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Deleting the DPUDeployment")
			Expect(testClient.Delete(ctx, dpuDeployment)).To(Succeed())

			By("Checking the conditions")
			Eventually(func(g Gomega) []metav1.Condition {
				ev := &informer.Event{}
				g.Eventually(i.UpdateEvents).Should(Receive(ev))
				oldObj := &dpuservicev1.DPUDeployment{}
				newObj := &dpuservicev1.DPUDeployment{}
				g.Expect(testClient.Scheme().Convert(ev.OldObj, oldObj, nil)).ToNot(HaveOccurred())
				g.Expect(testClient.Scheme().Convert(ev.NewObj, newObj, nil)).ToNot(HaveOccurred())
				return newObj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ContainElements(
				And(
					HaveField("Type", string(conditions.TypeReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonAwaitingDeletion)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServicesReconciled)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonAwaitingDeletion)),
					HaveField("Message", ContainSubstring("1")),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceChainsReconciled)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonAwaitingDeletion)),
					HaveField("Message", ContainSubstring("1")),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceInterfacesReconciled)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonAwaitingDeletion)),
					HaveField("Message", ContainSubstring("1")),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUSetsReconciled)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonAwaitingDeletion)),
					HaveField("Message", ContainSubstring("1")),
				),
			))

			By("Removing finalizer from all the underlying objects but the DPUSets to check the next status")
			Eventually(func(g Gomega) {
				gotDPUServiceList := &dpuservicev1.DPUServiceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceList, &client.ListOptions{
					Namespace: testNS.Name,
				})).To(Succeed())
				for _, dpuService := range gotDPUServiceList.Items {
					g.Expect(testClient.Patch(ctx, &dpuService, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":[]}}`)))).To(Succeed())
				}

				gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
				g.Expect(testClient.List(ctx, gotDPUServiceChainList)).To(Succeed())
				for _, dpuServiceChain := range gotDPUServiceChainList.Items {
					g.Expect(testClient.Patch(ctx, &dpuServiceChain, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":[]}}`)))).To(Succeed())
				}

				gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
				g.Expect(testClient.List(ctx, gotDPUServiceInterfaceList)).To(Succeed())
				for _, dpuServiceInterface := range gotDPUServiceInterfaceList.Items {
					g.Expect(testClient.Patch(ctx, &dpuServiceInterface, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":[]}}`)))).To(Succeed())
				}
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Checking the conditions")
			Eventually(func(g Gomega) []metav1.Condition {
				ev := &informer.Event{}
				g.Eventually(i.UpdateEvents).Should(Receive(ev))
				oldObj := &dpuservicev1.DPUDeployment{}
				newObj := &dpuservicev1.DPUDeployment{}
				g.Expect(testClient.Scheme().Convert(ev.OldObj, oldObj, nil)).ToNot(HaveOccurred())
				g.Expect(testClient.Scheme().Convert(ev.NewObj, newObj, nil)).ToNot(HaveOccurred())
				return newObj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ContainElements(
				And(
					HaveField("Type", string(conditions.TypeReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonAwaitingDeletion)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServicesReconciled)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonAwaitingDeletion)),
					HaveField("Message", ContainSubstring("are deleted")),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceChainsReconciled)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonAwaitingDeletion)),
					HaveField("Message", ContainSubstring("are deleted")),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUServiceInterfacesReconciled)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonAwaitingDeletion)),
					HaveField("Message", ContainSubstring("are deleted")),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUSetsReconciled)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonAwaitingDeletion)),
					HaveField("Message", ContainSubstring("1")),
				),
			))

			By("Removing finalizer from the DPUSets to ensure deletion")
			Eventually(func(g Gomega) {
				gotDPUSetList := &provisioningv1.DPUSetList{}
				g.Expect(testClient.List(ctx, gotDPUSetList)).To(Succeed())
				for _, dpuSet := range gotDPUSetList.Items {
					g.Expect(testClient.Patch(ctx, &dpuSet, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":[]}}`)))).To(Succeed())
				}
			}).WithTimeout(30 * time.Second).Should(Succeed())
		})
	})
})

func getMinimalDPUDeployment(namespace string) *dpuservicev1.DPUDeployment {
	return &dpuservicev1.DPUDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dpudeployment",
			Namespace: namespace,
		},
		Spec: dpuservicev1.DPUDeploymentSpec{
			DPUs: dpuservicev1.DPUs{
				Flavor:         ptr.To("someflavor"),
				NodeEffect:     provisioningv1.Action{Drain: ptr.To(true)},
				DPUSetStrategy: provisioningv1.DPUSetStrategy{Type: provisioningv1.RollingUpdateStrategyType},
			},
			Services: map[string]dpuservicev1.DPUDeploymentServiceConfiguration{
				"someservice": {
					ServiceTemplate:      "sometemplate",
					ServiceConfiguration: "someconfiguration",
				},
			},
		},
	}
}

func createMinimalBFBWithStatus(name, namespace string) *provisioningv1.BFB {
	bfb := getMinimalBFB(name, namespace)
	Expect(testClient.Create(ctx, bfb)).To(Succeed())
	bfb.Status.Conditions = []metav1.Condition{
		{
			Type:               string(conditions.TypeReady),
			Status:             metav1.ConditionTrue,
			Reason:             string(conditions.ReasonSuccess),
			LastTransitionTime: metav1.NewTime(time.Now()),
			ObservedGeneration: bfb.Generation,
		},
	}
	bfb.Status.Versions = provisioningv1.BFBVersions{DOCA: "2.9.1"}
	bfb.SetGroupVersionKind(provisioningv1.BFBGroupVersionKind)
	bfb.SetManagedFields(nil)
	Expect(testClient.Status().Patch(ctx, bfb, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
	return bfb
}

func getMinimalBFB(name, namespace string) *provisioningv1.BFB {
	return &provisioningv1.BFB{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: provisioningv1.BFBSpec{
			URL: fmt.Sprintf("http://somewebserver/%s.bfb", name),
		},
	}
}

func createMinimalBlueFieldSoftwareWithStatus(name, namespace string) *provisioningv1.BlueFieldSoftware {
	bfs := getMinimalBlueFieldSoftware(name, namespace)
	Expect(testClient.Create(ctx, bfs)).To(Succeed())
	bfs.Status.Conditions = []metav1.Condition{
		{
			Type:               string(conditions.TypeReady),
			Status:             metav1.ConditionTrue,
			Reason:             string(conditions.ReasonSuccess),
			LastTransitionTime: metav1.NewTime(time.Now()),
			ObservedGeneration: bfs.Generation,
		},
	}
	bfs.SetGroupVersionKind(provisioningv1.BlueFieldGroupVersionKind)
	bfs.SetManagedFields(nil)
	Expect(testClient.Status().Patch(ctx, bfs, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
	return bfs
}

func getMinimalBlueFieldSoftware(name, namespace string) *provisioningv1.BlueFieldSoftware {
	return &provisioningv1.BlueFieldSoftware{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: provisioningv1.BlueFieldSpec{
			OsIso: fmt.Sprintf("https://test.com/%s.iso", name),
		},
	}
}

func getMinimalDPUFlavor(namespace string) *provisioningv1.DPUFlavor {
	return &provisioningv1.DPUFlavor{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "someflavor",
			Namespace: namespace,
		},
		Spec: provisioningv1.DPUFlavorSpec{
			// TODO: Remove those required fields from DPUFlavor
			Grub: provisioningv1.DPUFlavorGrub{
				KernelParameters: []string{},
			},
			Sysctl: provisioningv1.DPUFLavorSysctl{
				Parameters: []string{},
			},
		},
	}
}

func getMinimalDPUFlavorTemplate(namespace string) *provisioningv1.DPUFlavorTemplate {
	return &provisioningv1.DPUFlavorTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sometemplate-flavor",
			Namespace: namespace,
		},
		Spec: provisioningv1.DPUFlavorTemplateSpec{
			Template: "grub:\n  kernelParameters: []\nsysctl:\n  parameters: []\n",
		},
	}
}

func createMinimalDPUServiceTemplateWithStatus(namespace string) *dpuservicev1.DPUServiceTemplate {
	dpuServiceTemplate := getMinimalDPUServiceTemplate(namespace)
	Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
	patchDPUServiceTemplateWithStatus(dpuServiceTemplate)
	return dpuServiceTemplate
}

func patchDPUServiceTemplateWithStatus(dpuServiceTemplate *dpuservicev1.DPUServiceTemplate) {
	dpuServiceTemplate.Status.Conditions = []metav1.Condition{
		{
			Type:               string(conditions.TypeReady),
			Status:             metav1.ConditionTrue,
			Reason:             string(conditions.ReasonSuccess),
			LastTransitionTime: metav1.NewTime(time.Now()),
			ObservedGeneration: dpuServiceTemplate.Generation,
		},
	}
	dpuServiceTemplate.Status.ObservedGeneration = dpuServiceTemplate.Generation
	dpuServiceTemplate.SetGroupVersionKind(dpuservicev1.DPUServiceTemplateGroupVersionKind)
	dpuServiceTemplate.SetManagedFields(nil)
	Expect(testClient.Status().Patch(ctx, dpuServiceTemplate, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())
}

func getMinimalDPUServiceTemplate(namespace string) *dpuservicev1.DPUServiceTemplate {
	return &dpuservicev1.DPUServiceTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sometemplate",
			Namespace: namespace,
		},
		Spec: dpuservicev1.DPUServiceTemplateSpec{
			DeploymentServiceName: "someservice",
			HelmChart: dpuservicev1.HelmChart{
				Source: dpuservicev1.ApplicationSource{
					RepoURL: "oci://someurl/repo",
					Path:    "somepath",
					Version: "someversion",
					Chart:   "somechart",
				},
			},
		},
	}
}

func getMinimalDPUServiceConfiguration(namespace string) *dpuservicev1.DPUServiceConfiguration {
	return &dpuservicev1.DPUServiceConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "someconfiguration",
			Namespace: namespace,
		},
		Spec: dpuservicev1.DPUServiceConfigurationSpec{
			DeploymentServiceName: "someservice",
		},
	}
}

// cleanDPUDeploymentDerivatives removes all the objects that a DPUDeployment creates in a particular namespace
func cleanDPUDeploymentDerivatives(namespace string) {
	By("Ensuring DPUSets, DPUServiceChains, DPUServiceInterfaces and DPUServices are deleted")
	dpuSetList := &provisioningv1.DPUSetList{}
	Expect(testClient.List(ctx, dpuSetList, client.InNamespace(namespace))).To(Succeed())
	dpuServiceChainList := &dpuservicev1.DPUServiceChainList{}
	Expect(testClient.List(ctx, dpuServiceChainList, client.InNamespace(namespace))).To(Succeed())
	dpuServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
	Expect(testClient.List(ctx, dpuServiceInterfaceList, client.InNamespace(namespace))).To(Succeed())
	dpuServiceList := &dpuservicev1.DPUServiceList{}
	Expect(testClient.List(ctx, dpuServiceList, client.InNamespace(namespace))).To(Succeed())

	objs := make([]client.Object, 0, len(dpuSetList.Items)+len(dpuServiceChainList.Items)+len(dpuServiceInterfaceList.Items)+len(dpuServiceList.Items))
	for i := range dpuSetList.Items {
		objs = append(objs, &dpuSetList.Items[i])
	}
	for i := range dpuServiceChainList.Items {
		objs = append(objs, &dpuServiceChainList.Items[i])
	}
	for i := range dpuServiceInterfaceList.Items {
		objs = append(objs, &dpuServiceInterfaceList.Items[i])
	}
	for i := range dpuServiceList.Items {
		objs = append(objs, &dpuServiceList.Items[i])
	}

	Eventually(func(g Gomega) {
		g.Expect(testutils.CleanupAndWait(ctx, testClient, objs...)).To(Succeed())
	}).WithTimeout(180 * time.Second).Should(Succeed())
}

// createReconcileDPUServicesNonDisruptiveDependencies creates 2 sets of dependencies that are used for the majority
// of the reconcileDPUServices tests. These are for non-in-cluster, non-disruptive services.
func createReconcileDPUServicesNonDisruptiveDependencies(namespace string) (string, string) {
	dpuServiceConfiguration, dpuServiceTemplate := createDPUServicesDependencies(namespace, "service-1", false, false)
	versionDigest1 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

	dpuServiceConfiguration, dpuServiceTemplate = createDPUServicesDependencies(namespace, "service-2", false, false)
	versionDigest2 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

	return versionDigest1, versionDigest2
}

// createReconcileDPUServicesInClusterNonDisruptiveDependencies creates 2 sets of dependencies that are used for the
// majority of the reconcileDPUServices tests. These are for in-cluster, non-disruptive services.
func createReconcileDPUServicesInClusterNonDisruptiveDependencies(namespace string) (string, string) {
	dpuServiceConfiguration, dpuServiceTemplate := createDPUServicesDependencies(namespace, "service-3", true, false)
	versionDigest1 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

	dpuServiceConfiguration, dpuServiceTemplate = createDPUServicesDependencies(namespace, "service-4", true, false)
	versionDigest2 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

	return versionDigest1, versionDigest2
}

// createReconcileDPUServicesDisruptiveDependencies creates 2 sets of dependencies that are used for the majority
// of the reconcileDPUServices tests. These are for non-in-cluster, disruptive services.
func createReconcileDPUServicesDisruptiveDependencies(namespace string) (string, string) {
	dpuServiceConfiguration, dpuServiceTemplate := createDPUServicesDependencies(namespace, "service-1", false, true)
	versionDigest1 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

	dpuServiceConfiguration, dpuServiceTemplate = createDPUServicesDependencies(namespace, "service-2", false, true)
	versionDigest2 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

	return versionDigest1, versionDigest2
}

// createReconcileDPUServicesInClusterDisruptiveDependencies creates 2 sets of dependencies that are used for the majority
// of the reconcileDPUServices tests. These are for in-cluster, disruptive services.
func createReconcileDPUServicesInClusterDisruptiveDependencies(namespace string) (string, string) {
	dpuServiceConfiguration, dpuServiceTemplate := createDPUServicesDependencies(namespace, "service-3", true, true)
	versionDigest1 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

	dpuServiceConfiguration, dpuServiceTemplate = createDPUServicesDependencies(namespace, "service-4", true, true)
	versionDigest2 := calculateDPUServiceVersionDigest(dpuServiceConfiguration, dpuServiceTemplate)

	return versionDigest1, versionDigest2
}

func createDPUServicesDependencies(namespace, name string, isInCluster bool, isDisruptive bool) (*dpuservicev1.DPUServiceConfiguration, *dpuservicev1.DPUServiceTemplate) {
	dpuServiceConfiguration := getMinimalDPUServiceConfiguration(namespace)
	dpuServiceConfiguration.Name = name
	dpuServiceConfiguration.Spec.DeploymentServiceName = name
	dpuServiceConfiguration.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{{Name: "someinterface", Network: "somenad"}}
	if !isDisruptive {
		dpuServiceConfiguration.Spec.UpgradePolicy = dpuservicev1.UpgradePolicy{ApplyNodeEffect: ptr.To(false)}
	}
	if isInCluster {
		dpuServiceConfiguration.Spec.ServiceConfiguration.DeployInCluster = ptr.To(true)
		dpuServiceConfiguration.Spec.Interfaces = nil
	}
	Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
	DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceConfiguration)

	dpuServiceTemplate := getMinimalDPUServiceTemplate(namespace)
	dpuServiceTemplate.Name = name
	dpuServiceTemplate.Spec.DeploymentServiceName = name
	Expect(testClient.Create(ctx, dpuServiceTemplate)).To(Succeed())
	DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceTemplate)
	patchDPUServiceTemplateWithStatus(dpuServiceTemplate)

	return dpuServiceConfiguration, dpuServiceTemplate
}

func calculateVersionDigest(name, namespace string) string {
	config := &dpuservicev1.DPUServiceConfiguration{}
	Expect(testClient.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, config)).To(Succeed())
	template := &dpuservicev1.DPUServiceTemplate{}
	Expect(testClient.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, template)).To(Succeed())
	versionDigest := calculateDPUServiceVersionDigest(config, template)
	return versionDigest
}

func getDPUServiceChainList() *dpuservicev1.DPUServiceChainList {
	dpuServiceChainList := &dpuservicev1.DPUServiceChainList{}
	Expect(testClient.List(ctx, dpuServiceChainList)).To(Succeed())

	return dpuServiceChainList
}

func getDPUServiceList() *dpuservicev1.DPUServiceList {
	dpuServiceList := &dpuservicev1.DPUServiceList{}
	Expect(testClient.List(ctx, dpuServiceList)).To(Succeed())

	return dpuServiceList
}

func resolveAndCalculateChainDigest(switches []dpuservicev1.DPUDeploymentSwitch, dpuServices []dpuservicev1.DPUService) string {
	serviceIDs := make(map[string]string, len(dpuServices))
	for i := range dpuServices {
		if name, ok := dpuServices[i].Labels[dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey]; ok {
			serviceIDs[name] = ptr.Deref(dpuServices[i].Spec.ServiceID, "")
		}
	}

	resolvedSwitches := make([]dpuservicev1.DPUDeploymentSwitch, len(switches))
	for i, sw := range switches {
		resolvedSwitches[i] = *sw.DeepCopy()
		for j := range resolvedSwitches[i].Ports {
			if resolvedSwitches[i].Ports[j].Service == nil {
				continue
			}

			serviceName := resolvedSwitches[i].Ports[j].Service.Name
			resolvedServiceID, ok := serviceIDs[serviceName]
			Expect(ok).To(BeTrue(), "missing service %q when resolving expected chain digest", serviceName)
			resolvedSwitches[i].Ports[j].Service.Name = resolvedServiceID
		}
	}

	return digest.Short(digest.FromObjects(resolvedSwitches), 10)
}
