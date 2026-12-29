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

package controller

import (
	"context"
	"fmt"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	operatorcontroller "github.com/nvidia/doca-platform/internal/operator/controllers"
	dpusetcontroller "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpuset"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/pkg/conditions"
	testutils "github.com/nvidia/doca-platform/test/utils"

	"github.com/fluxcd/pkg/runtime/patch"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

var _ = Describe("DPUSet", func() {
	const (
		DefaultSerialNumberPrefix = "MT25066004C"
		DefaultPCIAddress         = "0000-04-00"
		DefaultDPFOperatorConfig  = "operator-config-test"
	)

	var (
		testNS        *corev1.Namespace
		testDPUDevice *provisioningv1.DPUDevice
		testDPUNode   *provisioningv1.DPUNode
		dpuDeviceName string
		dpuNodeName   string
	)

	var createDPFOperatorConfig = func(ctx context.Context, name string) *operatorv1.DPFOperatorConfig {
		dpfOperatorConfig := &operatorv1.DPFOperatorConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: operatorcontroller.DefaultDPFOperatorConfigSingletonNamespace,
			},
			Spec: operatorv1.DPFOperatorConfigSpec{
				DeploymentMode: operatorv1.DeploymentModeHostTrusted,
				ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{
					BFBPersistentVolumeClaimName: ptr.To("foo-pvc"),
				},
			},
		}

		Expect(k8sClient.Create(ctx, dpfOperatorConfig)).NotTo(HaveOccurred())
		return dpfOperatorConfig
	}

	var getObjKey = func(obj *provisioningv1.DPUSet) types.NamespacedName {
		return types.NamespacedName{
			Name:      obj.Name,
			Namespace: obj.Namespace,
		}
	}

	var createDPUSet = func(name string) *provisioningv1.DPUSet {
		return &provisioningv1.DPUSet{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: name,
				Namespace:    testNS.Name,
			},
			Spec: provisioningv1.DPUSetSpec{
				Strategy: provisioningv1.DPUSetStrategy{
					Type: provisioningv1.OnDeleteStrategyType,
				},
				DPUTemplate: provisioningv1.DPUTemplate{
					Spec: provisioningv1.DPUTemplateSpec{
						BFB:        &provisioningv1.BFBReference{Name: "test-bfb"},
						DPUFlavor:  ptr.To("test-flavor"),
						NodeEffect: provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
					},
				},
			},
			Status: provisioningv1.DPUSetStatus{},
		}
	}

	var createDPUNode = func(ctx context.Context, namespace string, name string, devices []string) *provisioningv1.DPUNode {
		node := &provisioningv1.DPUNode{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      name,
			},
			Spec: provisioningv1.DPUNodeSpec{
				DPUs: []provisioningv1.DPURef{},
			},
		}
		for _, device := range devices {
			node.Spec.DPUs = append(node.Spec.DPUs, provisioningv1.DPURef{
				Name: device,
			})
		}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		return node
	}

	var createDPUDevice = func(ctx context.Context, namespace string, name string, pciAddress string, dpuNodeName string) *provisioningv1.DPUDevice {
		dpuDevice := &provisioningv1.DPUDevice{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: namespace,
				Name:      name,
				Labels: map[string]string{
					// these labels should have been added by the DPUNode controller.
					cutil.DPUDevicePCIAddressLabel:  pciAddress,
					cutil.DPUDeviceNumOfPFsLabel:    "2",
					cutil.DPUDevicePF0NameLabel:     "pf0",
					provisioningv1.DPUNodeNameLabel: dpuNodeName,
				},
			},
			Spec: provisioningv1.DPUDeviceSpec{
				SerialNumber: DefaultSerialNumberPrefix + utilrand.String(5),
				NumberOfPFs:  ptr.To(2),
			},
		}
		Expect(k8sClient.Create(ctx, dpuDevice)).NotTo(HaveOccurred())
		patch := client.MergeFrom(dpuDevice.DeepCopy())
		dpuDevice.Status.PCIAddress = ptr.To(pciAddress)
		Expect(k8sClient.Status().Patch(ctx, dpuDevice, patch)).To(Succeed())
		return dpuDevice
	}

	// anyDPUFromMap returns an arbitrary DPU from the map
	var anyDPUFromMap = func(dpuMap map[string]provisioningv1.DPU) (provisioningv1.DPU, bool) {
		for _, d := range dpuMap {
			return d, true
		}
		return provisioningv1.DPU{}, false
	}

	// getDPUDeviceMapForAnyDPU fetches the DPUDevice referenced by any DPU in dpuMap and returns a 1-entry device map.
	var getDPUDeviceMapForAnyDPU = func(ctx context.Context, namespace string, dpuMap map[string]provisioningv1.DPU) (map[string]provisioningv1.DPUDevice, error) {
		sampleDPU, ok := anyDPUFromMap(dpuMap)
		if !ok {
			return nil, fmt.Errorf("dpuMap is empty")
		}
		dd := &provisioningv1.DPUDevice{}
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: sampleDPU.Spec.DPUDeviceName}, dd); err != nil {
			return nil, err
		}
		return map[string]provisioningv1.DPUDevice{dd.Name: *dd}, nil
	}

	BeforeEach(func() {
		By("creating the namespace")
		// Notes:
		// 1. Namespace usage limitation:
		// EnvTest does not support namespace deletion. Deleting a namespace will seem to succeed,
		// but the namespace will just be put in a Terminating state, and never actually be reclaimed.
		// See: https://book.kubebuilder.io/reference/envtest.html#namespace-usage-limitation
		// 2. the value in GenerateName is not defined as a constant intentionally,
		// because it shouldn't be referenced directly.
		// 3. testNS is the only way to reference the namespace in the test.
		// 4. always create a new namespace for each test, never reuse an existing namespace
		testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "dpuset-controller-test"}}
		Eventually(func() error {
			return k8sClient.Create(ctx, testNS)
		}).WithTimeout(10 * time.Second).Should(Succeed())

		// Generate unique names for each test run to avoid conflicts
		dpuDeviceName = fmt.Sprintf("dpudevice-test-%s", utilrand.String(5))
		dpuNodeName = fmt.Sprintf("node-%s", utilrand.String(5))

		By("creating the dpfoperatorconfig")
		_ = createDPFOperatorConfig(ctx, DefaultDPFOperatorConfig)

		// DPUDevices are required to be created before DPUNodes due to the lack of dpudevice-controller, which will be implemented in the next release
		By("creating the DPUDevice")
		testDPUDevice = createDPUDevice(ctx, testNS.Name, dpuDeviceName, DefaultPCIAddress, dpuNodeName)

		By("creating the DPUNode")
		testDPUNode = createDPUNode(ctx, testNS.Name, dpuNodeName, []string{testDPUDevice.Name})
	})

	AfterEach(func() {
		By("deleting the DPUNode")
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, testDPUNode))).To(Succeed())

		By("deleting the DPUDevice")
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &provisioningv1.DPUDevice{ObjectMeta: metav1.ObjectMeta{Namespace: testNS.GetName(), Name: dpuDeviceName}}))).To(Succeed())
		Expect(k8sClient.DeleteAllOf(ctx, &provisioningv1.DPUSet{}, client.InNamespace(testNS.Name))).To(Succeed())

		By("deleting the dpfoperatorconfig")
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &operatorv1.DPFOperatorConfig{ObjectMeta: metav1.ObjectMeta{Namespace: operatorcontroller.DefaultDPFOperatorConfigSingletonNamespace, Name: DefaultDPFOperatorConfig}}))).To(Succeed())

		By("deleting the namespace")
		Expect(k8sClient.Delete(ctx, testNS)).To(Succeed())
	})

	Context("obj test context", func() {
		ctx := context.Background()

		It("DPUSet: create and delete", func() {
			By("creating the obj")
			obj := createDPUSet("obj-dpuset")
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			objFetched := &provisioningv1.DPUSet{}

			By("checking the finalizer")
			Eventually(func(g Gomega) []string {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				return objFetched.Finalizers
			}).WithTimeout(10 * time.Second).Should(ConsistOf([]string{provisioningv1.DPUSetFinalizer}))
		})

		It("DPUSet: reports a failed precondition through Ready and recovers when the spec is fixed", func() {
			By("creating the obj with a selector that cannot be parsed")
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUNodeSelector = &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key:      "feature.node.kubernetes.io/dpu-enabled",
					Operator: metav1.LabelSelectorOpIn,
				}},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			objFetched := &provisioningv1.DPUSet{}

			By("expecting the precondition to be False and Ready to name it")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				prereqs := conditions.Get(objFetched, provisioningv1.ConditionDPUSetReconciled)
				g.Expect(prereqs).NotTo(BeNil())
				g.Expect(prereqs.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(prereqs.Reason).To(Equal(string(conditions.ReasonError)))
				g.Expect(prereqs.Message).To(ContainSubstring("invalid dpuNodeSelector"))
				ready := conditions.Get(objFetched, conditions.TypeReady)
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Message).To(ContainSubstring(string(provisioningv1.ConditionDPUSetReconciled)))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("fixing the selector")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				orig := objFetched.DeepCopy()
				objFetched.Spec.DPUNodeSelector = nil
				g.Expect(k8sClient.Patch(ctx, objFetched, client.MergeFrom(orig))).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("expecting the precondition to be True and Ready to follow the DPUs again")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				g.Expect(conditions.IsTrue(objFetched, provisioningv1.ConditionDPUSetReconciled)).To(BeTrue())
				ready := conditions.Get(objFetched, conditions.TypeReady)
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Message).NotTo(ContainSubstring(string(provisioningv1.ConditionDPUSetReconciled)))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: reports AwaitingDeletion on Ready and the precondition while its DPUs still exist", func() {
			const holdFinalizer = "test.dpu.nvidia.com/hold"

			By("creating the obj")
			obj := createDPUSet("obj-dpuset")
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())

			By("holding the DPU of the obj with a finalizer")
			dpuList := &provisioningv1.DPUList{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				orig := dpuList.Items[0].DeepCopy()
				controllerutil.AddFinalizer(&dpuList.Items[0], holdFinalizer)
				g.Expect(k8sClient.Patch(ctx, &dpuList.Items[0], client.MergeFrom(orig))).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())
			dpuKey := client.ObjectKeyFromObject(&dpuList.Items[0])
			DeferCleanup(func() {
				// The DPU controller removes its own finalizer at the same time. Retry on a fresh
				// copy, so the patch does not put that finalizer back.
				Eventually(func(g Gomega) {
					current := &provisioningv1.DPU{}
					if err := k8sClient.Get(ctx, dpuKey, current); err != nil {
						g.Expect(client.IgnoreNotFound(err)).To(Succeed())
						return
					}
					orig := current.DeepCopy()
					controllerutil.RemoveFinalizer(current, holdFinalizer)
					g.Expect(k8sClient.Patch(ctx, current, client.MergeFrom(orig))).To(Succeed())
				}).WithTimeout(10 * time.Second).Should(Succeed())
			})

			By("deleting the obj")
			Expect(k8sClient.Delete(ctx, obj)).To(Succeed())

			By("expecting Ready and the precondition to be False with reason AwaitingDeletion")
			objFetched := &provisioningv1.DPUSet{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
				for _, t := range []conditions.ConditionType{conditions.TypeReady, provisioningv1.ConditionDPUSetReconciled} {
					cond := conditions.Get(objFetched, t)
					g.Expect(cond).NotTo(BeNil())
					g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(cond.Reason).To(Equal(string(conditions.ReasonAwaitingDeletion)))
				}
				g.Expect(conditions.Get(objFetched, provisioningv1.ConditionDPUSetReconciled).Message).To(Equal("1 DPU(s) still exist"))
			}).WithTimeout(30 * time.Second).Should(Succeed())
		})

		It("DPUSet: should create single DPU - no dpuNodeSelector and no dpuSelector", func() {
			By("creating the obj")
			obj := createDPUSet("obj-dpuset")
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking a DPU is created for the DPUDevice")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				g.Expect(dpuList.Items[0].Labels).To(HaveKeyWithValue(cutil.DPUSetNameLabel, obj.Name))
				g.Expect(dpuList.Items[0].Labels).To(HaveKeyWithValue(cutil.DPUSetNamespaceLabel, obj.Namespace))
			}).WithTimeout(10 * time.Second).Should(Succeed())
			Expect(dpuList.Items[0].GetOwnerReferences()).To(ContainElements(metav1.OwnerReference{
				APIVersion:         provisioningv1.GroupVersion.String(),
				Kind:               provisioningv1.DPUSetKind,
				Name:               obj.Name,
				UID:                obj.GetUID(),
				Controller:         ptr.To(true),
				BlockOwnerDeletion: ptr.To(true),
			}))
		})

		It("DPUSet: should create DPU when DPUSet has maximum name length", func() {
			By("creating the obj")
			obj := createDPUSet("")
			obj.Name = utilrand.String(63)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking a DPU is created for the DPUDevice")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				g.Expect(dpuList.Items[0].Labels).To(HaveKeyWithValue(cutil.DPUSetNameLabel, obj.Name))
				g.Expect(dpuList.Items[0].Labels).To(HaveKeyWithValue(cutil.DPUSetNamespaceLabel, obj.Namespace))
			}).WithTimeout(10 * time.Second).Should(Succeed())
			Expect(dpuList.Items[0].GetOwnerReferences()).To(ContainElements(metav1.OwnerReference{
				APIVersion:         provisioningv1.GroupVersion.String(),
				Kind:               provisioningv1.DPUSetKind,
				Name:               obj.Name,
				UID:                obj.GetUID(),
				Controller:         ptr.To(true),
				BlockOwnerDeletion: ptr.To(true),
			}))
		})

		It("DPUSet: should create DPU when DPUDevice and DPUNode have maximum name langth", func() {
			By("deleting the default DPUNode and DPUDevice since they are not needed for this test")
			Expect(testutils.CleanupWithFinalizerRemovalAndWait(ctx, k8sClient, testDPUDevice)).To(Succeed())
			Expect(testutils.CleanupWithFinalizerRemovalAndWait(ctx, k8sClient, testDPUNode)).To(Succeed())
			By("creating the DPUDevice and DPUNode with maximum name length")
			dpuNodeName := utilrand.String(48)
			dpuDeviceMaxLength := createDPUDevice(ctx, testNS.Name, utilrand.String(63), "0000-55-00", dpuNodeName)
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, dpuDeviceMaxLength))).To(Succeed())
			})
			dpuNodeMaxLength := createDPUNode(ctx, testNS.Name, dpuNodeName, []string{dpuDeviceMaxLength.Name})
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, dpuNodeMaxLength))).To(Succeed())
			})

			By("creating the obj")
			obj := createDPUSet("obj-dpuset")
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking a DPU is created for the DPUDevice")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				g.Expect(dpuList.Items[0].Labels).To(HaveKeyWithValue(cutil.DPUSetNameLabel, obj.Name))
				g.Expect(dpuList.Items[0].Labels).To(HaveKeyWithValue(cutil.DPUSetNamespaceLabel, obj.Namespace))
			}).WithTimeout(10 * time.Second).Should(Succeed())
			Expect(dpuList.Items[0].GetOwnerReferences()).To(ContainElements(metav1.OwnerReference{
				APIVersion:         provisioningv1.GroupVersion.String(),
				Kind:               provisioningv1.DPUSetKind,
				Name:               obj.Name,
				UID:                obj.GetUID(),
				Controller:         ptr.To(true),
				BlockOwnerDeletion: ptr.To(true),
			}))
		})

		It("DPUSet: should create single DPU - with dpuNodeSelector", func() {
			By("label the DPUNode with strong-node=true")
			patcher := patch.NewSerialPatcher(testDPUNode, k8sClient)
			testDPUNode.Labels = map[string]string{"strong-node": "true"}
			Expect(patcher.Patch(ctx, testDPUNode)).To(Succeed())

			By("creating dpuset with dpuNodeSelector")
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUNodeSelector = &metav1.LabelSelector{
				MatchLabels: map[string]string{"strong-node": "true"},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking a DPU is created for the dpuDevice1")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				g.Expect(dpuList.Items[0].Labels).To(HaveKeyWithValue(cutil.DPUSetNameLabel, obj.Name))
				g.Expect(dpuList.Items[0].Labels).To(HaveKeyWithValue(cutil.DPUSetNamespaceLabel, obj.Namespace))
				g.Expect(dpuList.Items[0].Spec.DPUDeviceName).To(Equal(testDPUDevice.Name))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: should create single DPU - with dpuSelector", func() {
			By("creating dpuset with dpuSelector")
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUDeviceSelector = &metav1.LabelSelector{
				MatchLabels: map[string]string{
					cutil.DPUDevicePCIAddressLabel: DefaultPCIAddress,
				},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking a DPU is created for the DPUDevice")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				g.Expect(dpuList.Items[0].Labels).To(HaveKeyWithValue(cutil.DPUSetNameLabel, obj.Name))
				g.Expect(dpuList.Items[0].Labels).To(HaveKeyWithValue(cutil.DPUSetNamespaceLabel, obj.Namespace))
				g.Expect(dpuList.Items[0].Spec.DPUDeviceName).To(Equal(testDPUDevice.Name))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: should create single DPU - with dpuNodeSelector and dpuSelector", func() {
			By("label the DPUNode with strong-node=true")
			patcher := patch.NewSerialPatcher(testDPUNode, k8sClient)
			testDPUNode.Labels = map[string]string{"strong-node": "true"}
			Expect(patcher.Patch(ctx, testDPUNode)).To(Succeed())

			By("creating the obj")
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUNodeSelector = &metav1.LabelSelector{
				MatchLabels: map[string]string{"strong-node": "true"},
			}
			obj.Spec.DPUDeviceSelector = &metav1.LabelSelector{
				MatchLabels: map[string]string{
					cutil.DPUDevicePCIAddressLabel: DefaultPCIAddress,
				},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking a DPU is created for the DPUDevice")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				g.Expect(dpuList.Items[0].Labels).To(HaveKeyWithValue(cutil.DPUDevicePCIAddressLabel, DefaultPCIAddress))
				g.Expect(dpuList.Items[0].Labels).To(HaveKeyWithValue(cutil.DPUSetNameLabel, obj.Name))
				g.Expect(dpuList.Items[0].Labels).To(HaveKeyWithValue(cutil.DPUSetNamespaceLabel, obj.Namespace))
				g.Expect(dpuList.Items[0].Spec.DPUDeviceName).To(Equal(testDPUDevice.Name))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: should create few DPUs", func() {
			By("creating few DPUDevices in addition to predefined")
			dpuDevice5 := createDPUDevice(ctx, testNS.Name, "dpu-device5", "0000-55-00", dpuNodeName)
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, dpuDevice5))).To(Succeed())
			})
			dpuDevice6 := createDPUDevice(ctx, testNS.Name, "dpu-device6", "0000-66-00", dpuNodeName)
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, dpuDevice6))).To(Succeed())
			})
			patcher := patch.NewSerialPatcher(testDPUNode, k8sClient)
			testDPUNode.Spec.DPUs = append(testDPUNode.Spec.DPUs,
				provisioningv1.DPURef{
					Name: dpuDevice5.Name,
				},
				provisioningv1.DPURef{
					Name: dpuDevice6.Name,
				},
			)
			Expect(patcher.Patch(ctx, testDPUNode)).To(Succeed())

			By("creating the obj")
			obj := createDPUSet("obj-dpuset")
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking a DPU is created for the DPUDevice")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(3))
			}).WithTimeout(10 * time.Second).Should(Succeed())
			Expect(dpuList.Items[0].GetOwnerReferences()).To(ContainElements(metav1.OwnerReference{
				APIVersion:         provisioningv1.GroupVersion.String(),
				Kind:               provisioningv1.DPUSetKind,
				Name:               obj.Name,
				UID:                obj.GetUID(),
				Controller:         ptr.To(true),
				BlockOwnerDeletion: ptr.To(true),
			}))
			Expect(dpuList.Items[1].GetOwnerReferences()).To(ContainElements(metav1.OwnerReference{
				APIVersion:         provisioningv1.GroupVersion.String(),
				Kind:               provisioningv1.DPUSetKind,
				Name:               obj.Name,
				UID:                obj.GetUID(),
				Controller:         ptr.To(true),
				BlockOwnerDeletion: ptr.To(true),
			}))
			Expect(dpuList.Items[2].GetOwnerReferences()).To(ContainElements(metav1.OwnerReference{
				APIVersion:         provisioningv1.GroupVersion.String(),
				Kind:               provisioningv1.DPUSetKind,
				Name:               obj.Name,
				UID:                obj.GetUID(),
				Controller:         ptr.To(true),
				BlockOwnerDeletion: ptr.To(true),
			}))
		})

		It("DPUSet: prevent DPUDevice deletion while DPU is using it", func() {
			By("creating dpuset ")
			obj := createDPUSet("obj-dpuset")
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking a DPU is created for the DPUDevice")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				// in dpuset-controller, DPUs are named after the corresponding DPUDevices.
				g.Expect(dpuList.Items[0].Name).To(Equal(cutil.GenerateDPUName(testDPUNode.Name, testDPUDevice.Name)))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("checking DPU controller reconcile added finalizer to DPUDevice")
			dpuDeviceFetched := &provisioningv1.DPUDevice{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(testDPUDevice), dpuDeviceFetched)).To(Succeed())
				g.Expect(controllerutil.ContainsFinalizer(dpuDeviceFetched, provisioningv1.DPUDeviceFinalizer)).To(BeTrue())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("trying to remove the DPUDevice")
			Expect(k8sClient.Delete(ctx, testDPUDevice)).To(Succeed())

			By("checking a DPU still exist")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				g.Expect(dpuList.Items[0].Name).To(Equal(cutil.GenerateDPUName(testDPUNode.Name, testDPUDevice.Name)))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Removing the DPUSet and DpuDevice")
			Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, testDPUDevice))).To(Succeed())

			By("Checking the DPUDevice is removed")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(BeEmpty())
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: should be able to recover DPU in case it is disappeared", func() {
			By("creating dpuset ")
			obj := createDPUSet("obj-dpuset")
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}
			dpu := &provisioningv1.DPU{}
			// in dpuset-controller, DPUs are named after the corresponding DPUDevices.
			dpuName := cutil.GenerateDPUName(testDPUNode.Name, testDPUDevice.Name)

			By("checking a DPU is created for the DPUDevice")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				g.Expect(dpuList.Items[0].Name).To(Equal(dpuName))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("removing the DPU")
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: obj.Namespace, Name: dpuName}, dpu)).To(Succeed())
			Expect(k8sClient.Delete(ctx, dpu)).To(Succeed())

			By("checking a new DPU is created for the DPUDevice")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				g.Expect(dpuList.Items[0].Name).To(Equal(dpuName))
				// Compare UIDs
				g.Expect(dpuList.Items[0].GetUID()).NotTo(Equal(dpu.GetUID()))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: fail to create with name exceeding the maximum length", func() {
			By("creating the obj")
			obj := createDPUSet("")
			obj.Name = utilrand.String(64)
			Expect(k8sClient.Create(ctx, obj)).To(HaveOccurred())
		})

		It("DPUSet: should propagate NodeEffect fields with NoEffect", func() {
			By("creating dpuset with NoEffect and additional fields")
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
				// Only use NoEffect as the NodeEffect type
				Action: provisioningv1.Action{
					NoEffect: ptr.To(true),
				},
				// Test additional fields that can be set with any NodeEffect type
				UpgradePolicy: provisioningv1.UpgradePolicy{
					NodeLabels:      map[string]string{"disruptive-label": "v1"},
					NodeAnnotations: map[string]string{"disruptive-annotation": "v1"},
					NodeMaintenanceAdditionalRequestors: []string{
						"test-requestor-1",
						"test-requestor-2",
						"test-requestor-3",
					},
				},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking NodeEffect fields are propagated correctly")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))

				dpu := dpuList.Items[0]

				// Verify NoEffect is set correctly
				g.Expect(dpu.Spec.NodeEffect.NoEffect).To(Equal(ptr.To(true)))

				// Verify other NodeEffect types are not set
				g.Expect(dpu.Spec.NodeEffect.Taint).To(BeNil())
				g.Expect(dpu.Spec.NodeEffect.CustomLabel).To(BeEmpty())
				g.Expect(dpu.Spec.NodeEffect.Drain).To(BeNil())
				g.Expect(dpu.Spec.NodeEffect.CustomAction).To(BeNil())
				g.Expect(dpu.Spec.NodeEffect.Hold).To(BeNil())

				// Verify additional fields are propagated
				g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.NodeLabels).To(Equal(map[string]string{"disruptive-label": "v1"}))
				g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.NodeAnnotations).To(Equal(map[string]string{"disruptive-annotation": "v1"}))
				g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors).To(HaveLen(3))
				g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors).To(ContainElements(
					"test-requestor-1",
					"test-requestor-2",
					"test-requestor-3",
				))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: should copy updated disruptive node labels and annotations to an existing DPU", func() {
			By("creating dpuset with disruptive labels and annotations")
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy = provisioningv1.UpgradePolicy{
				NodeLabels:      map[string]string{"tier": "standard", "gone": "x"},
				NodeAnnotations: map[string]string{"rev": "1"},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking the initial DPU is created with the disruptive maps")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))

				upgrade := dpuList.Items[0].Spec.NodeEffect.UpgradePolicy
				g.Expect(upgrade.NodeLabels).To(Equal(map[string]string{"tier": "standard", "gone": "x"}))
				g.Expect(upgrade.NodeAnnotations).To(Equal(map[string]string{"rev": "1"}))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("changing a value, removing a key and adding a key on the DPUSet")
			patcher := patch.NewSerialPatcher(obj, k8sClient)
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels = map[string]string{"tier": "premium", "new": "y"}
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeAnnotations = map[string]string{"rev": "2"}
			Expect(patcher.Patch(ctx, obj)).To(Succeed())

			By("checking the DPU is updated")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))

				upgrade := dpuList.Items[0].Spec.NodeEffect.UpgradePolicy
				g.Expect(upgrade.NodeLabels).To(Equal(map[string]string{"tier": "premium", "new": "y"}))
				g.Expect(upgrade.NodeAnnotations).To(Equal(map[string]string{"rev": "2"}))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: should remove the disruptive node labels and annotations from a DPU when the DPUSet drops them", func() {
			By("creating dpuset with disruptive labels and annotations")
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy = provisioningv1.UpgradePolicy{
				NodeLabels:      map[string]string{"tier": "standard"},
				NodeAnnotations: map[string]string{"rev": "1"},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking the initial DPU is created with the disruptive maps")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				g.Expect(dpuList.Items[0].Spec.NodeEffect.UpgradePolicy.NodeLabels).To(HaveLen(1))
				g.Expect(dpuList.Items[0].Spec.NodeEffect.UpgradePolicy.NodeAnnotations).To(HaveLen(1))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("removing the disruptive maps from the DPUSet")
			patcher := patch.NewSerialPatcher(obj, k8sClient)
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels = nil
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeAnnotations = nil
			Expect(patcher.Patch(ctx, obj)).To(Succeed())

			By("checking the DPU no longer has them")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))

				upgrade := dpuList.Items[0].Spec.NodeEffect.UpgradePolicy
				g.Expect(upgrade.NodeLabels).To(BeEmpty())
				g.Expect(upgrade.NodeAnnotations).To(BeEmpty())
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: should support updating DPU NodeMaintenanceAdditionalRequestors when DPUSet changes", func() {
			By("creating dpuset with NodeMaintenanceAdditionalRequestors")
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					NoEffect: ptr.To(true),
				},
				UpgradePolicy: provisioningv1.UpgradePolicy{
					NodeMaintenanceAdditionalRequestors: []string{"test-requestor-1"},
				},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking initial DPU is created with NodeMaintenanceAdditionalRequestors")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))

				dpu := dpuList.Items[0]
				g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors).To(HaveLen(1))
				g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors[0]).To(Equal("test-requestor-1"))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("updating DPUSet to add NodeMaintenanceAdditionalRequestors")
			patcher := patch.NewSerialPatcher(obj, k8sClient)
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{"test-requestor-1", "test-requestor-2", "test-requestor-3"}
			Expect(patcher.Patch(ctx, obj)).To(Succeed())

			By("checking DPU is updated with NodeMaintenanceAdditionalRequestors")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))

				dpu := dpuList.Items[0]
				g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors).To(ContainElements(
					"test-requestor-1",
					"test-requestor-2",
					"test-requestor-3",
				))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: should move a key from cluster.nodeLabels to nodeEffect.nodeLabels in one DPU update", func() {
			By("creating dpuset with the key in cluster.nodeLabels")
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{
				NodeLabels: map[string]string{"moving": "v"},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking the initial DPU has the key in cluster.nodeLabels only")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				g.Expect(dpuList.Items[0].Spec.Cluster.NodeLabels).To(HaveKeyWithValue("moving", "v"))
				g.Expect(dpuList.Items[0].Spec.NodeEffect.UpgradePolicy.NodeLabels).To(BeEmpty())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("moving the key to nodeEffect.nodeLabels on the DPUSet")
			patcher := patch.NewSerialPatcher(obj, k8sClient)
			obj.Spec.DPUTemplate.Spec.Cluster.NodeLabels = nil
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels = map[string]string{"moving": "v"}
			Expect(patcher.Patch(ctx, obj)).To(Succeed())

			By("checking the DPU has the key in the disruptive map only")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				g.Expect(dpuList.Items[0].Spec.Cluster.NodeLabels).NotTo(HaveKey("moving"))
				g.Expect(dpuList.Items[0].Spec.NodeEffect.UpgradePolicy.NodeLabels).To(Equal(map[string]string{"moving": "v"}))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: should reject a key set in both cluster.nodeLabels and nodeEffect.nodeLabels", func() {
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{
				NodeLabels: map[string]string{"dup": "v"},
			}
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels = map[string]string{"dup": "v"}
			Expect(k8sClient.Create(ctx, obj)).NotTo(Succeed())
		})

		It("DPUSet: should sync the deprecated ApplyOnLabelChange to an existing DPU", func() {
			By("creating dpuset with ApplyOnLabelChange=false")
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange = ptr.To(false) //nolint:staticcheck // testing deprecated field is synced
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}
			var dpuName string
			By("waiting for the DPU")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				dpuName = dpuList.Items[0].Name
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("updating the DPUSet to ApplyOnLabelChange=true and adding a node effect requestor")
			patcher := patch.NewSerialPatcher(obj, k8sClient)
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange = ptr.To(true) //nolint:staticcheck // testing deprecated field is synced
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{"marker"}
			Expect(patcher.Patch(ctx, obj)).To(Succeed())

			By("checking the requestor and ApplyOnLabelChange are synced to the DPU")
			Eventually(func(g Gomega) {
				dpu := &provisioningv1.DPU{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: dpuName}, dpu)).To(Succeed())
				g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors).To(Equal([]string{"marker"}))
				g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange).To(Equal(ptr.To(true))) //nolint:staticcheck // testing deprecated field is synced
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: should support updating DPU NodeMaintenanceAdditionalRequestors when DPUSet changes", func() {
			By("creating dpuset with NodeMaintenanceAdditionalRequestors")
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					NoEffect: ptr.To(true),
				},
				UpgradePolicy: provisioningv1.UpgradePolicy{
					NodeMaintenanceAdditionalRequestors: []string{"test-requestor-1"},
				},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking initial DPU is created with NodeMaintenanceAdditionalRequestors")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))

				dpu := dpuList.Items[0]
				g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors).To(HaveLen(1))
				g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors[0]).To(Equal("test-requestor-1"))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("updating DPUSet to add NodeMaintenanceAdditionalRequestors")
			patcher := patch.NewSerialPatcher(obj, k8sClient)
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{"test-requestor-1", "test-requestor-2", "test-requestor-3"}
			Expect(patcher.Patch(ctx, obj)).To(Succeed())

			By("checking DPU is updated with NodeMaintenanceAdditionalRequestors")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))

				dpu := dpuList.Items[0]
				g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors).To(ContainElements(
					"test-requestor-1",
					"test-requestor-2",
					"test-requestor-3",
				))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: should propagate NodeEffect from DPUSet to DPU and handle updates", func() {
			By("creating dpuset with NoEffect NodeEffect")
			obj := createDPUSet("obj-dpuset")
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking initial DPU is created with the specified NodeEffect")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))

				dpu := dpuList.Items[0]
				g.Expect(dpu.Spec.NodeEffect.NoEffect).To(Equal(ptr.To(true)))
				g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.NodeLabels).To(BeEmpty())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("updating DPUSet to add disruptive node labels")
			patcher := patch.NewSerialPatcher(obj, k8sClient)
			obj.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					NoEffect: ptr.To(true),
				},
				UpgradePolicy: provisioningv1.UpgradePolicy{
					NodeLabels: map[string]string{"tier": "standard"},
				},
			}
			Expect(patcher.Patch(ctx, obj)).To(Succeed())

			By("checking DPU is updated with the disruptive node labels")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))

				dpu := dpuList.Items[0]
				g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.NodeLabels).To(Equal(map[string]string{"tier": "standard"}))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: should propagate the same disruptive node labels to multiple DPUs", func() {
			By("creating additional DPUDevices")
			dpuDevice2 := createDPUDevice(ctx, testNS.Name, "dpu-device2", "0000-55-00", dpuNodeName)
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, dpuDevice2))).To(Succeed())
			})
			dpuDevice3 := createDPUDevice(ctx, testNS.Name, "dpu-device3", "0000-66-00", dpuNodeName)
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, dpuDevice3))).To(Succeed())
			})

			By("updating DPUNode to include additional devices")
			patcher := patch.NewSerialPatcher(testDPUNode, k8sClient)
			testDPUNode.Spec.DPUs = append(testDPUNode.Spec.DPUs,
				provisioningv1.DPURef{Name: dpuDevice2.Name},
				provisioningv1.DPURef{Name: dpuDevice3.Name},
			)
			Expect(patcher.Patch(ctx, testDPUNode)).To(Succeed())

			By("creating dpuset with disruptive node labels")
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels = map[string]string{"tier": "standard"}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking all DPUs are created with the disruptive node labels")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(3))

				for _, dpu := range dpuList.Items {
					g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.NodeLabels).To(Equal(map[string]string{"tier": "standard"}))
				}
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("updating DPUSet to change the disruptive node labels")
			patcher = patch.NewSerialPatcher(obj, k8sClient)
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels = map[string]string{"tier": "premium"}
			Expect(patcher.Patch(ctx, obj)).To(Succeed())

			By("checking all DPUs are updated")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(3))

				for _, dpu := range dpuList.Items {
					g.Expect(dpu.Spec.NodeEffect.UpgradePolicy.NodeLabels).To(Equal(map[string]string{"tier": "premium"}))
				}
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: should propagate DPUFlavor and SecureBoot fields to created DPUs", func() {
			By("creating dpuset with custom dpuFlavor and SecureBoot enabled")
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To("custom-flavor")
			obj.Spec.DPUTemplate.Spec.SecureBoot = ptr.To(true)
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}

			By("checking DPU is created with correct DPUFlavor and SecureBoot")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))

				dpu := dpuList.Items[0]
				g.Expect(dpu.Spec.DPUFlavor).To(Equal("custom-flavor"))
				g.Expect(dpu.Spec.SecureBoot).NotTo(BeNil())
				g.Expect(*dpu.Spec.SecureBoot).To(BeTrue())
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("DPUSet: should reject AstraEnabled in GNOI install interface suite", func() {
			By("creating dpuset with AstraEnabled enabled")
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUTemplate.Spec.AstraEnabled = ptr.To(true)
			err := k8sClient.Create(ctx, obj)
			Expect(err).To(HaveOccurred())
		})

		It("DPUSet: should update NodeEffect Action from Taint to Drain", func() {
			By("creating dpuset with Taint nodeEffect")
			obj := createDPUSet("obj-dpuset")
			obj.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					Taint: &corev1.Taint{
						Key:    "test-key",
						Value:  "test-value",
						Effect: corev1.TaintEffectNoSchedule,
					},
				},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
			})

			dpuList := &provisioningv1.DPUList{}
			var createdDPU *provisioningv1.DPU

			By("checking initial DPU is created with Taint nodeEffect")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))

				dpu := dpuList.Items[0]
				g.Expect(dpu.Spec.NodeEffect.Taint).ToNot(BeNil())
				g.Expect(dpu.Spec.NodeEffect.Taint.Key).To(Equal("test-key"))
				g.Expect(dpu.Spec.NodeEffect.Taint.Value).To(Equal("test-value"))
				g.Expect(dpu.Spec.NodeEffect.Taint.Effect).To(Equal(corev1.TaintEffectNoSchedule))
				g.Expect(dpu.Spec.NodeEffect.Drain).To(BeNil())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("patching DPU status to Ready state")
			Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
			createdDPU = &dpuList.Items[0]
			patchBase := client.MergeFrom(createdDPU.DeepCopy())
			createdDPU.Status.Phase = provisioningv1.DPUReady
			createdDPU.Status.Conditions = []metav1.Condition{
				{
					Type:               provisioningv1.DPUCondReady.String(),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Now(),
					Reason:             "TestReady",
					Message:            "DPU is ready for testing",
					ObservedGeneration: createdDPU.Generation,
				},
			}
			Expect(k8sClient.Status().Patch(ctx, createdDPU, patchBase)).To(Succeed())

			By("verifying DPU is in Ready phase")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(createdDPU), createdDPU)).To(Succeed())
				g.Expect(createdDPU.Status.Phase).To(Equal(provisioningv1.DPUReady))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("updating DPUSet to change nodeEffect from Taint to Drain")
			patcher := patch.NewSerialPatcher(obj, k8sClient)
			obj.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					Drain: ptr.To(true),
				},
			}
			Expect(patcher.Patch(ctx, obj)).To(Succeed())

			By("checking DPU is updated with Drain nodeEffect and remains in Ready phase")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))

				dpu := dpuList.Items[0]
				g.Expect(dpu.Status.Phase).To(Equal(provisioningv1.DPUReady))
				g.Expect(dpu.Spec.NodeEffect.Drain).ToNot(BeNil())
				g.Expect(dpu.Spec.NodeEffect.Drain).To(Equal(ptr.To(true)))
				g.Expect(dpu.Spec.NodeEffect.Taint).To(BeNil())
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})
		// TODO: add more test cases
	})

	Context("updateDPUs function", func() {
		var (
			testNamespace string
			dpuSet        *provisioningv1.DPUSet
			dpu           *provisioningv1.DPU
		)

		BeforeEach(func() {
			testNamespace = "dpuset-test-" + utilrand.String(5)
			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: testNamespace,
				},
			}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())

			DeferCleanup(func() {
				// Best effort cleanup - don't block on namespace deletion
				_ = k8sClient.Delete(ctx, ns)
			})
		})

		It("should update dpuMap with patched object when NodeEffect Action changes", func() {
			nodeName := "node-" + utilrand.String(5)
			deviceName := "device-" + utilrand.String(5)

			By("Creating a DPUNode")
			_ = createDPUNode(ctx, testNamespace, nodeName, []string{deviceName})

			By("Creating a DPUDevice")
			_ = createDPUDevice(ctx, testNamespace, deviceName, "0000-05-00", nodeName)

			By("Creating a DPUSet with Drain action")
			dpuSet = &provisioningv1.DPUSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpuset-" + utilrand.String(5),
					Namespace: testNamespace,
				},
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{
						Type: provisioningv1.OnDeleteStrategyType,
					},
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							BFB:       &provisioningv1.BFBReference{Name: "test-bfb"},
							DPUFlavor: ptr.To("test-flavor"),
							NodeEffect: provisioningv1.NodeEffect{
								Action: provisioningv1.Action{
									Drain: ptr.To(true),
								},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, dpuSet)).To(Succeed())

			By("Waiting for DPUSet to be reconciled and get its hash computed")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(dpuSet), dpuSet)
				g.Expect(err).NotTo(HaveOccurred())
				_, exists := dpuSet.GetLabels()[cutil.DPUSetDPUTemplateSpecHashLabelKey]
				g.Expect(exists).To(BeTrue(), "DPUSet should have hash label")
			}).WithTimeout(5 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

			By("Waiting for auto-created DPU and updating it to desired test state")
			dpuName := cutil.GenerateDPUName(nodeName, deviceName)
			dpu = &provisioningv1.DPU{}
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: dpuName}, dpu)
				g.Expect(err).NotTo(HaveOccurred())
			}).WithTimeout(5 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

			By("Updating DPU spec to have NoEffect action (different from DPUSet's Drain)")
			patch := client.MergeFrom(dpu.DeepCopy())
			dpu.Labels[cutil.DPUSetDPUTemplateSpecHashLabelKey] = "oldhash456"
			dpu.Spec.NodeEffect = provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					NoEffect: ptr.To(true), // Different from DPUSet's Drain
				},
			}
			Expect(k8sClient.Patch(ctx, dpu, patch)).To(Succeed())

			By("Waiting for DPU spec update to complete")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: dpuName}, dpu)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(dpu.Spec.NodeEffect.NoEffect).To(Equal(ptr.To(true)))
			}).WithTimeout(5 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

			By("Updating DPU status to Ready phase")
			statusPatch := client.MergeFrom(dpu.DeepCopy())
			dpu.Status.Phase = provisioningv1.DPUReady
			dpu.Status.ObservedGeneration = dpu.Generation
			Expect(k8sClient.Status().Patch(ctx, dpu, statusPatch)).To(Succeed())

			// Refresh to get the latest state
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: dpuName}, dpu)).To(Succeed())
			initialGeneration := dpu.Generation

			By("Getting dpuMap using the real getDPUsMap function")
			reconciler := &dpusetcontroller.DPUSetReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}
			dpuMap, err := reconciler.GetDPUsMap(ctx, dpuSet)
			Expect(err).NotTo(HaveOccurred())
			Expect(dpuMap).To(HaveLen(1), "DPU should be in the map")
			dpuDeviceMap, err := getDPUDeviceMapForAnyDPU(ctx, testNamespace, dpuMap)
			Expect(err).NotTo(HaveOccurred())

			By("Calling updateDPUs")
			dpusUpdated, err := reconciler.UpdateDPUs(ctx, dpuSet, dpuMap, dpuDeviceMap)
			Expect(err).NotTo(HaveOccurred())
			Expect(dpusUpdated).To(BeTrue(), "DPUs should have been updated")

			By("Calling updateDPUSetStatus with dpusUpdated=true to fetch fresh data")
			err = reconciler.UpdateDPUSetStatus(ctx, dpuSet, dpusUpdated, 1, 0, 0)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying DPUSet status reflects fresh DPU state (not ready because Generation != ObservedGeneration)")
			readyCondition := meta.FindStatusCondition(dpuSet.Status.Conditions, string(provisioningv1.ConditionDPUsReady))
			Expect(readyCondition).NotTo(BeNil())
			Expect(readyCondition.Status).To(Equal(metav1.ConditionFalse),
				"DPUSet should NOT be ready because DPU has unreconciled changes (Generation > ObservedGeneration)")

			By("Fetching fresh DPU to verify it was actually patched")
			freshDPU := &provisioningv1.DPU{}
			err = reconciler.Get(ctx, client.ObjectKey{
				Namespace: dpuSet.Namespace,
				Name:      dpuName,
			}, freshDPU)
			Expect(err).NotTo(HaveOccurred())
			Expect(freshDPU.Generation).To(BeNumerically(">", initialGeneration),
				"Generation should be incremented after patching")
			Expect(freshDPU.Spec.NodeEffect.Drain).To(Equal(ptr.To(true)),
				"Drain action should be updated in the API server")

			By("Simulating DPU reconciliation - updating DPU status to reconcile the changes")
			statusPatch = client.MergeFrom(freshDPU.DeepCopy())
			freshDPU.Status.Phase = provisioningv1.DPUReady
			freshDPU.Status.ObservedGeneration = freshDPU.Generation
			Expect(k8sClient.Status().Patch(ctx, freshDPU, statusPatch)).To(Succeed())

			By("Waiting for cache to see updated DPU status before UpdateDPUSetStatus")
			Eventually(func(g Gomega) {
				dpuMap, err := reconciler.GetDPUsMap(ctx, dpuSet)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(dpuMap).To(HaveLen(1))
				for _, d := range dpuMap {
					g.Expect(d.Status.Phase).To(Equal(provisioningv1.DPUReady), "DPU phase should be Ready")
					g.Expect(d.Status.ObservedGeneration).To(Equal(d.Generation), "DPU ObservedGeneration should match Generation")
				}
			}).WithTimeout(5 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

			By("Calling updateDPUs again and UpdateDPUSetStatus until DPUSet becomes ready")
			// Retry in Eventually: cache may briefly show a stale DPU (e.g. Generation changed by another
			// controller) so GetDPUsMap inside UpdateDPUSetStatus can see ObservedGeneration != Generation.
			Eventually(func(g Gomega) {
				dpuMap, err := reconciler.GetDPUsMap(ctx, dpuSet)
				g.Expect(err).NotTo(HaveOccurred())
				dpuDeviceMap, err := getDPUDeviceMapForAnyDPU(ctx, testNamespace, dpuMap)
				g.Expect(err).NotTo(HaveOccurred())
				dpusUpdated, err := reconciler.UpdateDPUs(ctx, dpuSet, dpuMap, dpuDeviceMap)
				g.Expect(err).NotTo(HaveOccurred())
				// After spec updates are reconciled by the DPU controller, UpdateDPUs may perform
				// one final patch to stamp the fresh template hash label.
				if dpusUpdated {
					// Simulate DPU reconciliation of that patch so the next loop can reach Ready.
					for _, d := range dpuMap {
						latest := &provisioningv1.DPU{}
						g.Expect(reconciler.Get(ctx, client.ObjectKeyFromObject(&d), latest)).To(Succeed())
						p := client.MergeFrom(latest.DeepCopy())
						latest.Status.ObservedGeneration = latest.Generation
						latest.Status.Phase = provisioningv1.DPUReady
						g.Expect(k8sClient.Status().Patch(ctx, latest, p)).To(Succeed())
					}
				}
				err = reconciler.UpdateDPUSetStatus(ctx, dpuSet, dpusUpdated, 1, 0, 0)
				g.Expect(err).NotTo(HaveOccurred())
				readyCondition := meta.FindStatusCondition(dpuSet.Status.Conditions, string(provisioningv1.ConditionDPUsReady))
				g.Expect(readyCondition).NotTo(BeNil())
				g.Expect(readyCondition.Status).To(Equal(metav1.ConditionTrue),
					"DPUSet should be ready now that DPU has reconciled the changes and is ready")
			}).WithTimeout(10 * time.Second).WithPolling(200 * time.Millisecond).Should(Succeed())
		})

		It("should NOT update dpuMap when no changes are needed", func() {
			nodeName := "node-" + utilrand.String(5)
			deviceName := "device-" + utilrand.String(5)

			By("Creating a DPUNode")
			_ = createDPUNode(ctx, testNamespace, nodeName, []string{deviceName})

			By("Creating a DPUDevice")
			_ = createDPUDevice(ctx, testNamespace, deviceName, "0000-05-00", nodeName)

			By("Creating a DPUSet with NoEffect action")
			dpuSet = &provisioningv1.DPUSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpuset-" + utilrand.String(5),
					Namespace: testNamespace,
				},
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{
						Type: provisioningv1.OnDeleteStrategyType,
					},
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							BFB:       &provisioningv1.BFBReference{Name: "test-bfb"},
							DPUFlavor: ptr.To("test-flavor"),
							NodeEffect: provisioningv1.NodeEffect{
								Action: provisioningv1.Action{
									NoEffect: ptr.To(true),
								},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, dpuSet)).To(Succeed())

			By("Waiting for DPUSet to be reconciled and get its hash computed")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(dpuSet), dpuSet)
				g.Expect(err).NotTo(HaveOccurred())
				_, exists := dpuSet.GetLabels()[cutil.DPUSetDPUTemplateSpecHashLabelKey]
				g.Expect(exists).To(BeTrue(), "DPUSet should have hash label")
			}).WithTimeout(5 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

			By("Waiting for auto-created DPU (already has matching config - no changes needed)")
			dpuName := cutil.GenerateDPUName(nodeName, deviceName)
			dpu = &provisioningv1.DPU{}
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: dpuName}, dpu)
				g.Expect(err).NotTo(HaveOccurred())
			}).WithTimeout(5 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

			By("Verifying DPU has correct config (same as DPUSet - no update needed)")
			// The auto-created DPU should already have the same NodeEffect and hash as the DPUSet
			// This test verifies that when there are no changes, updateDPUs doesn't patch

			By("Updating DPU status to Ready phase")
			statusPatch := client.MergeFrom(dpu.DeepCopy())
			dpu.Status.Phase = provisioningv1.DPUReady
			dpu.Status.ObservedGeneration = dpu.Generation
			Expect(k8sClient.Status().Patch(ctx, dpu, statusPatch)).To(Succeed())

			By("Waiting for cache to see updated DPU status before GetDPUsMap/UpdateDPUSetStatus")
			reconciler := &dpusetcontroller.DPUSetReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}
			Eventually(func(g Gomega) {
				dpuMap, err := reconciler.GetDPUsMap(ctx, dpuSet)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(dpuMap).To(HaveLen(1))
				for _, d := range dpuMap {
					g.Expect(d.Status.Phase).To(Equal(provisioningv1.DPUReady), "DPU phase should be Ready")
					g.Expect(d.Status.ObservedGeneration).To(Equal(d.Generation), "DPU ObservedGeneration should match Generation")
				}
			}).WithTimeout(5 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

			// Refresh to get the latest state
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: dpuName}, dpu)).To(Succeed())
			initialGeneration := dpu.Generation

			By("Getting dpuMap using the real getDPUsMap function")
			dpuMap, err := reconciler.GetDPUsMap(ctx, dpuSet)
			Expect(err).NotTo(HaveOccurred())
			Expect(dpuMap).To(HaveLen(1), "DPU should be in the map")
			dpuDeviceMap, err := getDPUDeviceMapForAnyDPU(ctx, testNamespace, dpuMap)
			Expect(err).NotTo(HaveOccurred())

			By("Calling updateDPUs")
			dpusUpdated, err := reconciler.UpdateDPUs(ctx, dpuSet, dpuMap, dpuDeviceMap)
			Expect(err).NotTo(HaveOccurred())
			Expect(dpusUpdated).To(BeFalse(), "DPUs should NOT have been updated when no changes are needed")

			By("Calling updateDPUSetStatus with dpusUpdated=false to use cached data")
			err = reconciler.UpdateDPUSetStatus(ctx, dpuSet, dpusUpdated, 1, 0, 0)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying DPUSet status is correct (should use cached data since dpusUpdated=false)")
			// Since DPU is ready and no updates were made, DPUSet should be ready
			readyCondition := meta.FindStatusCondition(dpuSet.Status.Conditions, string(provisioningv1.ConditionDPUsReady))
			Expect(readyCondition).NotTo(BeNil())
			// DPU Phase is Ready and Generation==ObservedGeneration, so DPUSet should be ready
			Expect(readyCondition.Status).To(Equal(metav1.ConditionTrue),
				"DPUSet should be ready when DPU is ready and no updates needed")

			By("Verifying DPU Generation remained unchanged")
			freshDPU := &provisioningv1.DPU{}
			err = reconciler.Get(ctx, client.ObjectKey{
				Namespace: dpuSet.Namespace,
				Name:      dpuName,
			}, freshDPU)
			Expect(err).NotTo(HaveOccurred())
			Expect(freshDPU.Generation).To(Equal(initialGeneration),
				"Generation should not change when no update is needed")
		})

		It("should update DPU when only template hash is stale", func() {
			nodeName := "node-" + utilrand.String(5)
			deviceName := "device-" + utilrand.String(5)

			By("Creating a DPUNode and DPUDevice")
			_ = createDPUNode(ctx, testNamespace, nodeName, []string{deviceName})
			_ = createDPUDevice(ctx, testNamespace, deviceName, "0000-05-00", nodeName)

			By("Creating a DPUSet")
			dpuSet := &provisioningv1.DPUSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpuset-" + utilrand.String(5),
					Namespace: testNamespace,
				},
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{Type: provisioningv1.OnDeleteStrategyType},
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							BFB:       &provisioningv1.BFBReference{Name: "test-bfb"},
							DPUFlavor: ptr.To("test-flavor"),
							NodeEffect: provisioningv1.NodeEffect{
								Action: provisioningv1.Action{NoEffect: ptr.To(true)},
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, dpuSet)).To(Succeed())

			By("Waiting for DPUSet hash label")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dpuSet), dpuSet)).To(Succeed())
				_, exists := dpuSet.GetLabels()[cutil.DPUSetDPUTemplateSpecHashLabelKey]
				g.Expect(exists).To(BeTrue())
			}).WithTimeout(5 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

			dpuName := cutil.GenerateDPUName(nodeName, deviceName)
			dpu := &provisioningv1.DPU{}
			By("Waiting for auto-created DPU")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: dpuName}, dpu)).To(Succeed())
			}).WithTimeout(5 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())

			By("Forcing only hash mismatch on DPU labels")
			patch := client.MergeFrom(dpu.DeepCopy())
			dpu.Labels[cutil.DPUSetDPUTemplateSpecHashLabelKey] = "stalehash123"
			Expect(k8sClient.Patch(ctx, dpu, patch)).To(Succeed())

			By("Marking DPU status ready with observed generation")
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: dpuName}, dpu)).To(Succeed())
			statusPatch := client.MergeFrom(dpu.DeepCopy())
			dpu.Status.Phase = provisioningv1.DPUReady
			dpu.Status.ObservedGeneration = dpu.Generation
			Expect(k8sClient.Status().Patch(ctx, dpu, statusPatch)).To(Succeed())

			reconciler := &dpusetcontroller.DPUSetReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			By("Calling UpdateDPUs and verifying it patches stale hash")
			dpuMap, err := reconciler.GetDPUsMap(ctx, dpuSet)
			Expect(err).NotTo(HaveOccurred())
			dpuDeviceMap, err := getDPUDeviceMapForAnyDPU(ctx, testNamespace, dpuMap)
			Expect(err).NotTo(HaveOccurred())

			updated, err := reconciler.UpdateDPUs(ctx, dpuSet, dpuMap, dpuDeviceMap)
			Expect(err).NotTo(HaveOccurred())
			Expect(updated).To(BeTrue(), "stale hash alone should trigger DPU update")

			By("Verifying DPU hash label matches DPUSet hash")
			freshDPU := &provisioningv1.DPU{}
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: dpuName}, freshDPU)).To(Succeed())
				g.Expect(freshDPU.GetLabels()[cutil.DPUSetDPUTemplateSpecHashLabelKey]).To(Equal(
					dpuSet.GetLabels()[cutil.DPUSetDPUTemplateSpecHashLabelKey],
				))
			}).WithTimeout(5 * time.Second).WithPolling(100 * time.Millisecond).Should(Succeed())
		})
	})

	Context("DPU owned by another DPUSet", func() {
		ctx := context.Background()
		const (
			firstDPUSetName       = "first-dpuset-"
			secondDPUSetName      = "second-dpuset-"
			extraDeviceNamePrefix = "extra-device-"
			extraNodeNamePrefix   = "extra-node-"
			pendingCondition      = "Pending"
			readyCondition        = string(provisioningv1.ConditionDPUsReady)
		)

		It("second DPUSet targeting the same DPUDevice should not create a DPU and should report pending status", func() {
			By("Creating the first DPUSet")
			firstDPUSet := createDPUSet(firstDPUSetName)
			Expect(k8sClient.Create(ctx, firstDPUSet)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, firstDPUSet))).To(Succeed())
			})

			By("Waiting for first DPUSet to create its DPU")
			Eventually(func(g Gomega) {
				dpuList := &provisioningv1.DPUList{}
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name),
					client.MatchingLabels{cutil.DPUSetNameLabel: firstDPUSet.Name})).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Creating a second DPUSet targeting the same DPUDevice")
			secondDPUSet := createDPUSet(secondDPUSetName)
			Expect(k8sClient.Create(ctx, secondDPUSet)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, secondDPUSet))).To(Succeed())
			})

			By("Verifying second DPUSet does not create an additional DPU")
			Consistently(func(g Gomega) {
				dpuList := &provisioningv1.DPUList{}
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name),
					client.MatchingLabels{cutil.DPUSetNameLabel: secondDPUSet.Name})).To(Succeed())
				g.Expect(dpuList.Items).To(BeEmpty(), "Second DPUSet should not own any DPUs")
			}).WithTimeout(5 * time.Second).WithPolling(500 * time.Millisecond).Should(Succeed())

			By("Verifying second DPUSet has a pending condition with owned DPU message")
			expectedMessage := fmt.Sprintf("1/1 DPU(s) cannot be provisioned, owned by another DPUSet. To identify the conflicting DPUs, filter the DPUs by the label: %s", cutil.GenerateDPUSetCollisionLabelKey(secondDPUSet.Name))
			Eventually(func(g Gomega) {
				fetched := &provisioningv1.DPUSet{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{
					Name: secondDPUSet.Name, Namespace: secondDPUSet.Namespace,
				}, fetched)).To(Succeed())
				cond := meta.FindStatusCondition(fetched.Status.Conditions, readyCondition)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(pendingCondition))
				g.Expect(cond.Message).To(Equal(expectedMessage))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Verifying the collision label is set on the DPU owned by the first DPUSet")
			Eventually(func(g Gomega) {
				dpuList := &provisioningv1.DPUList{}
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name),
					client.MatchingLabels{cutil.DPUSetNameLabel: firstDPUSet.Name})).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				g.Expect(dpuList.Items[0].Labels).To(HaveKeyWithValue(cutil.GenerateDPUSetCollisionLabelKey(secondDPUSet.Name), "true"))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("second DPUSet should not block first DPUSet from being ready", func() {
			By("Creating the first DPUSet")
			firstDPUSet := createDPUSet(firstDPUSetName)
			Expect(k8sClient.Create(ctx, firstDPUSet)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, firstDPUSet))).To(Succeed())
			})

			By("Waiting for first DPUSet to create its DPU")
			var createdDPU provisioningv1.DPU
			Eventually(func(g Gomega) {
				dpuList := &provisioningv1.DPUList{}
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name),
					client.MatchingLabels{cutil.DPUSetNameLabel: firstDPUSet.Name})).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				createdDPU = dpuList.Items[0]
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Simulating DPU reaching Ready state")
			statusPatch := client.MergeFrom(createdDPU.DeepCopy())
			createdDPU.Status.Phase = provisioningv1.DPUReady
			createdDPU.Status.ObservedGeneration = createdDPU.Generation
			Expect(k8sClient.Status().Patch(ctx, &createdDPU, statusPatch)).To(Succeed())

			By("Verifying first DPUSet reaches Ready")
			Eventually(func(g Gomega) {
				fetched := &provisioningv1.DPUSet{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{
					Name: firstDPUSet.Name, Namespace: firstDPUSet.Namespace,
				}, fetched)).To(Succeed())
				cond := meta.FindStatusCondition(fetched.Status.Conditions, readyCondition)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionTrue),
					"First DPUSet should be ready")
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Creating a second DPUSet targeting the same DPUDevice")
			secondDPUSet := createDPUSet(secondDPUSetName)
			Expect(k8sClient.Create(ctx, secondDPUSet)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, secondDPUSet))).To(Succeed())
			})

			By("Verifying first DPUSet is still Ready")
			Consistently(func(g Gomega) {
				fetched := &provisioningv1.DPUSet{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{
					Name: firstDPUSet.Name, Namespace: firstDPUSet.Namespace,
				}, fetched)).To(Succeed())
				cond := meta.FindStatusCondition(fetched.Status.Conditions, readyCondition)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionTrue),
					"First DPUSet should remain ready after second DPUSet is created")
			}).WithTimeout(5 * time.Second).WithPolling(500 * time.Millisecond).Should(Succeed())

			By("Verifying the collision label is set on the DPU owned by the first DPUSet")
			Eventually(func(g Gomega) {
				freshDPU := &provisioningv1.DPU{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&createdDPU), freshDPU)).To(Succeed())
				g.Expect(freshDPU.Labels).To(HaveKeyWithValue(cutil.GenerateDPUSetCollisionLabelKey(secondDPUSet.Name), "true"))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("second DPUSet with partial overlap should report 1/3 DPUs cannot be provisioned", func() {
			By("Creating two additional DPUDevices and DPUNodes for the second DPUSet")
			extraDPUNodeName1 := fmt.Sprintf("%s1-%s", extraNodeNamePrefix, utilrand.String(5))
			extraDPUDeviceName1 := fmt.Sprintf("%s1-%s", extraDeviceNamePrefix, utilrand.String(5))
			extraDPUDevice1 := createDPUDevice(ctx, testNS.Name, extraDPUDeviceName1, "0000-05-00", extraDPUNodeName1)
			extraDPUNode1 := createDPUNode(ctx, testNS.Name, extraDPUNodeName1, []string{extraDPUDevice1.Name})
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, extraDPUDevice1))).To(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, extraDPUNode1))).To(Succeed())
			})

			extraDPUNodeName2 := fmt.Sprintf("%s2-%s", extraNodeNamePrefix, utilrand.String(5))
			extraDPUDeviceName2 := fmt.Sprintf("%s2-%s", extraDeviceNamePrefix, utilrand.String(5))
			extraDPUDevice2 := createDPUDevice(ctx, testNS.Name, extraDPUDeviceName2, "0000-06-00", extraDPUNodeName2)
			extraDPUNode2 := createDPUNode(ctx, testNS.Name, extraDPUNodeName2, []string{extraDPUDevice2.Name})
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, extraDPUDevice2))).To(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, extraDPUNode2))).To(Succeed())
			})

			By("Creating the first DPUSet (selects only the default DPUDevice via dpuDeviceSelector)")
			firstDPUSet := createDPUSet(firstDPUSetName)
			firstDPUSet.Spec.DPUDeviceSelector = &metav1.LabelSelector{
				MatchLabels: map[string]string{provisioningv1.DPUNodeNameLabel: dpuNodeName},
			}
			Expect(k8sClient.Create(ctx, firstDPUSet)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, firstDPUSet))).To(Succeed())
			})

			By("Waiting for first DPUSet to create its DPU")
			Eventually(func(g Gomega) {
				dpuList := &provisioningv1.DPUList{}
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name),
					client.MatchingLabels{cutil.DPUSetNameLabel: firstDPUSet.Name})).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Creating the second DPUSet (selects all 3 DPUDevices, no selector)")
			secondDPUSet := createDPUSet(secondDPUSetName)
			Expect(k8sClient.Create(ctx, secondDPUSet)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, secondDPUSet))).To(Succeed())
			})

			By("Waiting for second DPUSet to create DPUs for the 2 unowned devices")
			Eventually(func(g Gomega) {
				dpuList := &provisioningv1.DPUList{}
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name),
					client.MatchingLabels{cutil.DPUSetNameLabel: secondDPUSet.Name})).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(2),
					"Second DPUSet should own 2 DPUs (the 2 extra devices)")
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Verifying second DPUSet condition reports 1/3 cannot be provisioned")
			expectedMessage := fmt.Sprintf("1/3 DPU(s) cannot be provisioned, owned by another DPUSet. To identify the conflicting DPUs, filter the DPUs by the label: %s", cutil.GenerateDPUSetCollisionLabelKey(secondDPUSet.Name))
			Eventually(func(g Gomega) {
				fetched := &provisioningv1.DPUSet{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{
					Name: secondDPUSet.Name, Namespace: secondDPUSet.Namespace,
				}, fetched)).To(Succeed())
				cond := meta.FindStatusCondition(fetched.Status.Conditions, readyCondition)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(pendingCondition))
				g.Expect(cond.Message).To(Equal(expectedMessage))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Verifying total DPU count is 3 (1 owned by first, 2 owned by second)")
			dpuList := &provisioningv1.DPUList{}
			Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name))).To(Succeed())
			Expect(dpuList.Items).To(HaveLen(3))

			By("Verifying the collision label is set only on the overlapping DPU")
			Eventually(func(g Gomega) {
				firstDPUList := &provisioningv1.DPUList{}
				g.Expect(k8sClient.List(ctx, firstDPUList, client.InNamespace(testNS.Name),
					client.MatchingLabels{cutil.DPUSetNameLabel: firstDPUSet.Name})).To(Succeed())
				g.Expect(firstDPUList.Items).To(HaveLen(1))
				g.Expect(firstDPUList.Items[0].Labels).To(HaveKeyWithValue(cutil.GenerateDPUSetCollisionLabelKey(secondDPUSet.Name), "true"))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Verifying the DPUs owned by the second DPUSet do not have the collision label")
			secondDPUList := &provisioningv1.DPUList{}
			Expect(k8sClient.List(ctx, secondDPUList, client.InNamespace(testNS.Name),
				client.MatchingLabels{cutil.DPUSetNameLabel: secondDPUSet.Name})).To(Succeed())
			for _, dpu := range secondDPUList.Items {
				Expect(dpu.Labels).NotTo(HaveKey(cutil.GenerateDPUSetCollisionLabelKey(secondDPUSet.Name)),
					"DPU %s owned by second DPUSet should not have collision label", dpu.Name)
			}
		})

		It("collision label should be removed when second DPUSet selector changes to no longer target the same DPUDevice", func() {
			By("Creating an extra DPUDevice and DPUNode for the second DPUSet to retarget to")
			extraDPUNodeName := fmt.Sprintf("%s%s", extraNodeNamePrefix, utilrand.String(5))
			extraDPUDeviceName := fmt.Sprintf("%s%s", extraDeviceNamePrefix, utilrand.String(5))
			extraDPUDevice := createDPUDevice(ctx, testNS.Name, extraDPUDeviceName, "0000-07-00", extraDPUNodeName)
			extraDPUNode := createDPUNode(ctx, testNS.Name, extraDPUNodeName, []string{extraDPUDevice.Name})
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, extraDPUDevice))).To(Succeed())
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, extraDPUNode))).To(Succeed())
			})

			By("Creating the first DPUSet targeting the default DPUDevice")
			firstDPUSet := createDPUSet(firstDPUSetName)
			firstDPUSet.Spec.DPUDeviceSelector = &metav1.LabelSelector{
				MatchLabels: map[string]string{provisioningv1.DPUNodeNameLabel: dpuNodeName},
			}
			Expect(k8sClient.Create(ctx, firstDPUSet)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, firstDPUSet))).To(Succeed())
			})

			By("Waiting for first DPUSet to create its DPU")
			var firstDPU provisioningv1.DPU
			Eventually(func(g Gomega) {
				dpuList := &provisioningv1.DPUList{}
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name),
					client.MatchingLabels{cutil.DPUSetNameLabel: firstDPUSet.Name})).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				firstDPU = dpuList.Items[0]
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Creating the second DPUSet targeting the same DPUDevice (no selector)")
			secondDPUSet := createDPUSet(secondDPUSetName)
			Expect(k8sClient.Create(ctx, secondDPUSet)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, secondDPUSet))).To(Succeed())
			})

			By("Verifying the collision label is set on the first DPUSet's DPU")
			collisionKey := cutil.GenerateDPUSetCollisionLabelKey(secondDPUSet.Name)
			Eventually(func(g Gomega) {
				freshDPU := &provisioningv1.DPU{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&firstDPU), freshDPU)).To(Succeed())
				g.Expect(freshDPU.Labels).To(HaveKeyWithValue(collisionKey, "true"))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Updating the second DPUSet selector to target only the extra DPUDevice")
			fetched := &provisioningv1.DPUSet{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secondDPUSet), fetched)).To(Succeed())
			labelPatch := client.MergeFrom(fetched.DeepCopy())
			fetched.Spec.DPUDeviceSelector = &metav1.LabelSelector{
				MatchLabels: map[string]string{provisioningv1.DPUNodeNameLabel: extraDPUNodeName},
			}
			Expect(k8sClient.Patch(ctx, fetched, labelPatch)).To(Succeed())

			By("Verifying the collision label is removed from the first DPUSet's DPU")
			Eventually(func(g Gomega) {
				freshDPU := &provisioningv1.DPU{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&firstDPU), freshDPU)).To(Succeed())
				g.Expect(freshDPU.Labels).NotTo(HaveKey(collisionKey))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("collision label should be removed when the colliding DPUSet is deleted", func() {
			By("Creating the first DPUSet")
			firstDPUSet := createDPUSet(firstDPUSetName)
			Expect(k8sClient.Create(ctx, firstDPUSet)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, firstDPUSet))).To(Succeed())
			})

			By("Waiting for first DPUSet to create its DPU")
			var firstDPU provisioningv1.DPU
			Eventually(func(g Gomega) {
				dpuList := &provisioningv1.DPUList{}
				g.Expect(k8sClient.List(ctx, dpuList, client.InNamespace(testNS.Name),
					client.MatchingLabels{cutil.DPUSetNameLabel: firstDPUSet.Name})).To(Succeed())
				g.Expect(dpuList.Items).To(HaveLen(1))
				firstDPU = dpuList.Items[0]
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Creating the second DPUSet targeting the same DPUDevice")
			secondDPUSet := createDPUSet(secondDPUSetName)
			Expect(k8sClient.Create(ctx, secondDPUSet)).To(Succeed())

			By("Verifying the collision label is set on the first DPUSet's DPU")
			collisionKey := cutil.GenerateDPUSetCollisionLabelKey(secondDPUSet.Name)
			Eventually(func(g Gomega) {
				freshDPU := &provisioningv1.DPU{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&firstDPU), freshDPU)).To(Succeed())
				g.Expect(freshDPU.Labels).To(HaveKeyWithValue(collisionKey, "true"))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Deleting the second DPUSet")
			Expect(k8sClient.Delete(ctx, secondDPUSet)).To(Succeed())

			By("Waiting for the second DPUSet to be fully deleted")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(secondDPUSet), &provisioningv1.DPUSet{})
				g.Expect(err).To(HaveOccurred())
				g.Expect(client.IgnoreNotFound(err)).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Verifying the collision label is removed from the first DPUSet's DPU")
			Eventually(func(g Gomega) {
				freshDPU := &provisioningv1.DPU{}
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(&firstDPU), freshDPU)).To(Succeed())
				g.Expect(freshDPU.Labels).NotTo(HaveKey(collisionKey))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})
	})
})
