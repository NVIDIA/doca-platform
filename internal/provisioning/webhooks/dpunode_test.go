/*
Copyright 2025 NVIDIA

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

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("DPUNode", func() {

	var getObjKey = func(obj *provisioningv1.DPUNode) types.NamespacedName {
		return types.NamespacedName{
			Name:      obj.Name,
			Namespace: obj.Namespace,
		}
	}

	var createObj = func(name string) *provisioningv1.DPUNode {
		return &provisioningv1.DPUNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
			},
			Spec:   provisioningv1.DPUNodeSpec{},
			Status: provisioningv1.DPUNodeStatus{},
		}
	}

	BeforeEach(func() {
		// Add any setup steps that needs to be executed before each test
	})

	AfterEach(func() {
		// Add any teardown steps that needs to be executed after each test
	})

	Context("obj test context", func() {
		ctx := context.Background()

		It("create and get object", func() {
			obj := createObj("obj-1")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUNode{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched).To(Equal(obj))
		})

		It("delete object", func() {
			obj := createObj("obj-2")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Delete(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Get(ctx, getObjKey(obj), obj)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("update object", func() {
			obj := createObj("obj-3")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUNode{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched).To(Equal(obj))
		})
		It("create from yaml", func() {
			dpudeviceYml := []byte(`
            apiVersion: provisioning.dpu.nvidia.com/v1alpha1
            kind: DPUDevice
            metadata:
              name: dpu-device-1
              namespace: default
            spec:
              bmcIp: 3.3.3.3
              serialNumber: MT25066004E1
              psid: MT_0000000034
              opn: 900-9D3B4-00SV-EA0
            `)
			dpudeviceObj := &provisioningv1.DPUDevice{}
			err := yaml.UnmarshalStrict(dpudeviceYml, dpudeviceObj)
			Expect(err).To(Succeed())
			err = k8sClient.Create(ctx, dpudeviceObj)
			Expect(err).NotTo(HaveOccurred())

			dpunodeYml := []byte(`
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUNode
metadata:
  name: obj-4
  namespace: default
spec:
  nodeRebootMethod:
    external: {}
  nodeDMSAddress: 
    ip: 4.4.4.4
    port: 50
  dpus:
  - name: dpu-device-1
`)
			obj := &provisioningv1.DPUNode{}
			err = yaml.UnmarshalStrict(dpunodeYml, obj)
			Expect(err).To(Succeed())
			err = k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("create from yaml minimal", func() {
			yml := []byte(`
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUNode
metadata:
  name: obj-5
  namespace: default
spec:
  nodeRebootMethod:
    external: {}
`)
			obj := &provisioningv1.DPUNode{}
			err := yaml.UnmarshalStrict(yml, obj)
			Expect(err).To(Succeed())
			err = k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})
		Context("create from yaml with invalid NodeRebootMethod", func() {
			It("should not create a DPUNode with an invalid NodeRebootMethod value", func() {
				dpunodeYml := []byte(`
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUNode
metadata:
  name: obj-6
  namespace: default
spec:
  nodeRebootMethod: {}
  nodeDMSAddress:
    ip: 4.4.4.4
    port: 50
  dpus:
  - name: dpu-device-1
`)
				obj := &provisioningv1.DPUNode{}
				err := yaml.UnmarshalStrict(dpunodeYml, obj)
				Expect(err).To(Succeed())
				err = k8sClient.Create(ctx, obj)
				Expect(err).To(HaveOccurred())
			})
		})

		Context("create from yaml with invalid NodeDMSAddress", func() {
			It("should not create a DPUNode with an invalid NodeDMSAddress value", func() {
				dpunodeYml := []byte(`
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUNode
metadata:
  name: obj-7
  namespace: default
spec:
  nodeRebootMethod:
    external: {}
  nodeDMSAddress:
    ip: invalid-ip
    port: 50
  dpus:
  - name: dpu-device-1
`)
				obj := &provisioningv1.DPUNode{}
				err := yaml.UnmarshalStrict(dpunodeYml, obj)
				Expect(err).To(Succeed())
				err = k8sClient.Create(ctx, obj)
				Expect(err).To(HaveOccurred())
			})
		})

		It("update object - check immutability of kubeNodeRef", func() {
			obj := createObj("obj-8")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUNode{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			node2Ref := "node-2"
			objFetched.Status.KubeNodeRef = &node2Ref
			err = k8sClient.Status().Update(ctx, objFetched)
			Expect(err).NotTo(HaveOccurred())

			objUpdatedFetched := &provisioningv1.DPUNode{}
			err = k8sClient.Get(ctx, getObjKey(obj), objUpdatedFetched)
			Expect(err).NotTo(HaveOccurred())
			node3Ref := "node-3"
			objUpdatedFetched.Status.KubeNodeRef = &node3Ref
			err = k8sClient.Status().Update(ctx, objUpdatedFetched)
			Expect(err).To(HaveOccurred())
		})
		It("create from yaml with multiple DPUs", func() {
			// Create dpu-device-10
			dpudevice10Yml := []byte(`
            apiVersion: provisioning.dpu.nvidia.com/v1alpha1
            kind: DPUDevice
            metadata:
              name: dpu-device-10
              namespace: default
            spec:
              bmcIp: 3.3.3.10
              serialNumber: MT25066004EA
              psid: MT_0000000034
              opn: 900-9D3B4-00SV-EA0
            `)
			dpudevice10Obj := &provisioningv1.DPUDevice{}
			err := yaml.UnmarshalStrict(dpudevice10Yml, dpudevice10Obj)
			Expect(err).To(Succeed())
			err = k8sClient.Create(ctx, dpudevice10Obj)
			Expect(err).NotTo(HaveOccurred())

			// Create dpu-device-11
			dpudevice11Yml := []byte(`
            apiVersion: provisioning.dpu.nvidia.com/v1alpha1
            kind: DPUDevice
            metadata:
              name: dpu-device-11
              namespace: default
            spec:
              bmcIp: 3.3.3.11
              serialNumber: MT25066004EB
              psid: MT_0000000035
              opn: 900-9D3B4-00SV-EA1
            `)
			dpudevice11Obj := &provisioningv1.DPUDevice{}
			err = yaml.UnmarshalStrict(dpudevice11Yml, dpudevice11Obj)
			Expect(err).To(Succeed())
			err = k8sClient.Create(ctx, dpudevice11Obj)
			Expect(err).NotTo(HaveOccurred())

			dpunodeYml := []byte(`
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUNode
metadata:
  name: obj-10
  namespace: default
spec:
  nodeRebootMethod:
    external: {}
  nodeDMSAddress:
    ip: 4.4.4.4
    port: 50
  dpus:
  - name: dpu-device-10
  - name: dpu-device-11
`)
			obj := &provisioningv1.DPUNode{}
			err = yaml.UnmarshalStrict(dpunodeYml, obj)
			Expect(err).To(Succeed())
			err = k8sClient.Create(ctx, obj)
			Expect(err).ToNot(HaveOccurred())
		})
		It("create DPUNode with missing NodeRebootMethod", func() {
			obj := createObj("obj-13")
			obj.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{}
			err := k8sClient.Create(ctx, obj)
			Expect(err).To(HaveOccurred())
		})

		It("update DPUNode with new NodeRebootMethod", func() {
			obj := createObj("obj-15")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
			obj.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{
				Script: &provisioningv1.Script{
					Name: "test",
				},
			}
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
			objFetched := &provisioningv1.DPUNode{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.NodeRebootMethod).To(Equal(obj.Spec.NodeRebootMethod))
		})
		It("create and update status with condition", func() {
			obj := createObj("obj-16")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			condition := metav1.Condition{
				Type:               string(provisioningv1.DPUNodeConditionReady),
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.Now(),
				Reason:             "Initialized",
				Message:            "DPUNode is ready",
			}
			obj.Status.Conditions = append(obj.Status.Conditions, condition)
			dpuInstallInterface := string(provisioningv1.DPUNodeInstallInterfaceGNOI)
			obj.Status.DPUInstallInterface = &dpuInstallInterface
			err = k8sClient.Status().Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUNode{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Status.Conditions).To(HaveLen(1))
			Expect(objFetched.Status.Conditions[0].Type).To(Equal(string(provisioningv1.DPUNodeConditionReady)))
			Expect(objFetched.Status.Conditions[0].Status).To(Equal(metav1.ConditionTrue))
		})
		It("create and update status with multiple conditions", func() {
			obj := createObj("obj-17")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			condition1 := metav1.Condition{
				Type:               string(provisioningv1.DPUNodeConditionReady),
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.Now(),
				Reason:             "Initialized",
				Message:            "DPUNode is ready",
			}
			condition2 := metav1.Condition{
				Type:               string(provisioningv1.DPUNodeConditionRebootInProgress),
				Status:             metav1.ConditionFalse,
				LastTransitionTime: metav1.Now(),
				Reason:             "RebootNotStarted",
				Message:            "DPUNode reboot has not started",
			}
			condition3 := metav1.Condition{
				Type:               string(provisioningv1.DPUNodeConditionInvalidDPUDetails),
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.Now(),
				Reason:             "InvalidDetails",
				Message:            "Invalid DPU details provided",
			}
			condition4 := metav1.Condition{
				Type:               string(provisioningv1.DPUNodeConditionRebootInProgress),
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.Now(),
				Reason:             "RebootInProgress",
				Message:            "DPUNode reboot in progress",
			}
			obj.Status.Conditions = append(obj.Status.Conditions, condition1, condition2, condition3, condition4)
			err = k8sClient.Status().Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUNode{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Status.Conditions).To(HaveLen(4))
			Expect(objFetched.Status.Conditions[0].Type).To(Equal(string(provisioningv1.DPUNodeConditionReady)))
			Expect(objFetched.Status.Conditions[0].Status).To(Equal(metav1.ConditionTrue))
			Expect(objFetched.Status.Conditions[1].Type).To(Equal(string(provisioningv1.DPUNodeConditionRebootInProgress)))
			Expect(objFetched.Status.Conditions[1].Status).To(Equal(metav1.ConditionFalse))
			Expect(objFetched.Status.Conditions[2].Type).To(Equal(string(provisioningv1.DPUNodeConditionInvalidDPUDetails)))
			Expect(objFetched.Status.Conditions[2].Status).To(Equal(metav1.ConditionTrue))
			Expect(objFetched.Status.Conditions[3].Type).To(Equal(string(provisioningv1.DPUNodeConditionRebootInProgress)))
			Expect(objFetched.Status.Conditions[3].Status).To(Equal(metav1.ConditionTrue))
		})
		It("create DPUNode with default DPUInstallInterface", func() {
			obj := createObj("obj-18")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
			err = k8sClient.Status().Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
			objFetched := &provisioningv1.DPUNode{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Status.DPUInstallInterface).To(BeNil())
		})

		It("update DPUNode DPUInstallInterface", func() {
			obj := createObj("obj-19")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
			dpuInstallInterface := string(provisioningv1.DPUNodeInstallIntrefaceRedfish)
			obj.Status.DPUInstallInterface = &dpuInstallInterface
			err = k8sClient.Status().Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
			objFetched := &provisioningv1.DPUNode{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(*objFetched.Status.DPUInstallInterface).To(Equal(string(provisioningv1.DPUNodeInstallIntrefaceRedfish)))
		})

		It("update DPUNode DPUInstallInterface to invalid value", func() {
			obj := createObj("obj-20")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
			dpuInstallInterface := "InvalidInterface"
			obj.Status.DPUInstallInterface = &dpuInstallInterface
			err = k8sClient.Status().Update(ctx, obj)
			Expect(err).To(HaveOccurred())
		})
		It("spec.nodeRebootMethod default", func() {
			obj := createObj("obj-21")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUNode{}
			Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
			Expect(*objFetched.Spec.NodeRebootMethod).To(Equal(provisioningv1.NodeRebootMethod{HostAgent: &provisioningv1.HostAgent{}}))
		})
		It("spec.nodeRebootMethod can not be updated by nil", func() {
			obj := createObj("obj-22")
			obj.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{External: &provisioningv1.External{}}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUNode{}
			Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
			Expect(*objFetched.Spec.NodeRebootMethod).To(Equal(provisioningv1.NodeRebootMethod{External: &provisioningv1.External{}}))

			obj.Spec.NodeRebootMethod = nil
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
			Expect(*objFetched.Spec.NodeRebootMethod).To(Equal(provisioningv1.NodeRebootMethod{HostAgent: &provisioningv1.HostAgent{}}))
		})
		It("create DPUNode with duplicate DPU name should fail", func() {
			// Create a new DPU device for this test
			dpudeviceYml := []byte(`
            apiVersion: provisioning.dpu.nvidia.com/v1alpha1
            kind: DPUDevice
            metadata:
              name: dpu-device-23
              namespace: default
            spec:
              bmcIp: 3.3.3.23
              serialNumber: MT_0000000023
              psid: MT_0000000023
              opn: 900-9D3B4-00SV-EA0
            `)
			dpudeviceObj := &provisioningv1.DPUDevice{}
			err := yaml.UnmarshalStrict(dpudeviceYml, dpudeviceObj)
			Expect(err).To(Succeed())
			err = k8sClient.Create(ctx, dpudeviceObj)
			Expect(err).NotTo(HaveOccurred())

			// Create first DPUNode with DPU
			obj1 := createObj("obj-23")
			obj1.Spec.DPUs = []provisioningv1.DPURef{
				{Name: "dpu-device-23"},
			}
			Expect(k8sClient.Create(ctx, obj1)).NotTo(HaveOccurred())

			// Try to create second DPUNode with same DPU name
			obj2 := createObj("obj-24")
			obj2.Spec.DPUs = []provisioningv1.DPURef{
				{Name: "dpu-device-23"}, // Same DPU name
			}
			Expect(k8sClient.Create(ctx, obj2)).To(HaveOccurred())
		})
		It("create DPUNode with duplicate DPU name in different namespace should fail", func() {
			// Create first DPUNode in default namespace
			obj1 := createObj("obj-25")
			obj1.Spec.DPUs = []provisioningv1.DPURef{
				{Name: "dpu-device-2"},
			}
			Expect(k8sClient.Create(ctx, obj1)).NotTo(HaveOccurred())

			// Try to create second DPUNode with same DPU name in different namespace
			obj2 := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "obj-26",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					DPUs: []provisioningv1.DPURef{
						{Name: "dpu-device-2"}, // Same DPU name
					},
				},
			}
			Expect(k8sClient.Create(ctx, obj2)).To(HaveOccurred())
		})
		It("update DPUNode with duplicate DPU name should fail", func() {
			// Create first DPUNode with DPU
			obj1 := createObj("obj-27")
			obj1.Spec.DPUs = []provisioningv1.DPURef{
				{Name: "dpu-device-3"},
			}
			Expect(k8sClient.Create(ctx, obj1)).NotTo(HaveOccurred())

			// Create second DPUNode with different DPU name
			obj2 := createObj("obj-28")
			obj2.Spec.DPUs = []provisioningv1.DPURef{
				{Name: "dpu-device-4"},
			}
			Expect(k8sClient.Create(ctx, obj2)).NotTo(HaveOccurred())

			// Try to update second DPUNode to have same DPU name as first
			obj2.Spec.DPUs = []provisioningv1.DPURef{
				{Name: "dpu-device-3"}, // Same DPU name as first node
			}
			Expect(k8sClient.Update(ctx, obj2)).To(HaveOccurred())
		})
		It("create DPUNode with multiple DPUs where one is duplicate should fail", func() {
			// Create first DPUNode with DPU
			obj1 := createObj("obj-29")
			obj1.Spec.DPUs = []provisioningv1.DPURef{
				{Name: "dpu-device-5"},
			}
			Expect(k8sClient.Create(ctx, obj1)).NotTo(HaveOccurred())

			// Try to create second DPUNode with multiple DPUs where one is duplicate
			obj2 := createObj("obj-30")
			obj2.Spec.DPUs = []provisioningv1.DPURef{
				{Name: "dpu-device-6"}, // New DPU name
				{Name: "dpu-device-5"}, // Duplicate DPU name
			}
			Expect(k8sClient.Create(ctx, obj2)).To(HaveOccurred())
		})
		It("update DPUNode without changing DPUs should succeed", func() {
			obj := createObj("obj-31")
			obj.Spec.DPUs = []provisioningv1.DPURef{
				{Name: "dpu-device-7"},
			}
			Expect(k8sClient.Create(ctx, obj)).NotTo(HaveOccurred())
			obj.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{
				External: &provisioningv1.External{},
			}
			Expect(k8sClient.Update(ctx, obj)).NotTo(HaveOccurred())
		})
	})

	// Unit tests - direct webhook method calls
	Context("webhook unit tests", func() {
		ctx := context.Background()

		It("ValidateDelete should return nil", func() {
			webhook := &DPUNode{}
			warnings, err := webhook.ValidateDelete(ctx, &provisioningv1.DPUNode{})
			Expect(warnings).To(BeNil())
			Expect(err).ToNot(HaveOccurred())
		})

		// Tests for type assertion error handling (!ok branches)
		It("ValidateCreate should return error for invalid object type", func() {
			webhook := &DPUNode{}
			_, err := webhook.ValidateCreate(ctx, &provisioningv1.DPU{}) // Wrong type
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid object type"))
		})

		It("ValidateUpdate should return error for invalid object type for newObj", func() {
			webhook := &DPUNode{}
			_, err := webhook.ValidateUpdate(ctx, &provisioningv1.DPUNode{}, &provisioningv1.DPU{}) // Wrong newObj type
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid object type"))
		})

		It("ValidateUpdate should return error for invalid object type for oldObj", func() {
			webhook := &DPUNode{}
			_, err := webhook.ValidateUpdate(ctx, &provisioningv1.DPU{}, &provisioningv1.DPUNode{}) // Wrong oldObj type
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid old object type"))
		})
	})

	// Tests for nodeRebootMethod validation with DPU status checks
	Context("nodeRebootMethod validation with DPU status", func() {
		ctx := context.Background()

		It("should allow nodeRebootMethod update when all DPUs are Ready", func() {
			// Create DPU object
			dpuObj := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu-device-ready-1",
					Namespace: "default",
					Labels: map[string]string{
						"provisioning.dpu.nvidia.com/dpudevice-name": "dpu-device-ready-1",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName:   "node-ready-test",
					DPUDeviceName: "dpu-device-ready-1",
					BFB:           ptr.To("test-bfb"),
					SerialNumber:  "MT_READY001",
					DPUFlavor:     "test-flavor",
					NodeEffect:    provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				},
			}
			err := k8sClient.Create(ctx, dpuObj)
			Expect(err).NotTo(HaveOccurred())

			// Set DPU status to Ready
			dpuObj.Status.Phase = provisioningv1.DPUReady
			err = k8sClient.Status().Update(ctx, dpuObj)
			Expect(err).NotTo(HaveOccurred())

			// Create DPUNode with the DPU
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "node-ready-test",
					Namespace: "default",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						HostAgent: &provisioningv1.HostAgent{},
					},
					DPUs: []provisioningv1.DPURef{
						{Name: "dpu-device-ready-1"},
					},
				},
			}
			err = k8sClient.Create(ctx, dpuNode)
			Expect(err).NotTo(HaveOccurred())

			// Update nodeRebootMethod - should succeed because DPU is Ready
			dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{
				External: &provisioningv1.External{},
			}
			err = k8sClient.Update(ctx, dpuNode)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should reject nodeRebootMethod update when DPU is not Ready", func() {
			// Create DPU object
			dpuObj := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu-device-not-ready-1",
					Namespace: "default",
					Labels: map[string]string{
						"provisioning.dpu.nvidia.com/dpudevice-name": "dpu-device-not-ready-1",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName:   "node-not-ready-test",
					DPUDeviceName: "dpu-device-not-ready-1",
					BFB:           ptr.To("test-bfb"),
					SerialNumber:  "MT_NOTREADY001",
					DPUFlavor:     "test-flavor",
					NodeEffect:    provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				},
			}
			err := k8sClient.Create(ctx, dpuObj)
			Expect(err).NotTo(HaveOccurred())

			// Set DPU status to Initializing (not Ready)
			dpuObj.Status.Phase = provisioningv1.DPUInitializing
			err = k8sClient.Status().Update(ctx, dpuObj)
			Expect(err).NotTo(HaveOccurred())

			// Create DPUNode with the DPU
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "node-not-ready-test",
					Namespace: "default",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						HostAgent: &provisioningv1.HostAgent{},
					},
					DPUs: []provisioningv1.DPURef{
						{Name: "dpu-device-not-ready-1"},
					},
				},
			}
			err = k8sClient.Create(ctx, dpuNode)
			Expect(err).NotTo(HaveOccurred())

			// Update nodeRebootMethod - should fail because DPU is not Ready
			dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{
				External: &provisioningv1.External{},
			}
			err = k8sClient.Update(ctx, dpuNode)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("Node Reboot Method is not allowed to be updated when DPU dpu-device-not-ready-1 is not ready"))
		})

		It("should allow an annotation-only update when a DPU is not Ready", func() {
			dpuObj := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu-device-annotation-1",
					Namespace: "default",
					Labels: map[string]string{
						"provisioning.dpu.nvidia.com/dpudevice-name": "dpu-device-annotation-1",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName:   "node-annotation-test",
					DPUDeviceName: "dpu-device-annotation-1",
					BFB:           ptr.To("test-bfb"),
					SerialNumber:  "MT_ANNOTATION001",
					DPUFlavor:     "test-flavor",
					NodeEffect:    provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				},
			}
			Expect(k8sClient.Create(ctx, dpuObj)).NotTo(HaveOccurred())

			dpuObj.Status.Phase = provisioningv1.DPURebooting
			Expect(k8sClient.Status().Update(ctx, dpuObj)).NotTo(HaveOccurred())

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "node-annotation-test",
					Namespace: "default",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{Name: "reboot-script"},
					},
					DPUs: []provisioningv1.DPURef{
						{Name: "dpu-device-annotation-1"},
					},
				},
			}
			Expect(k8sClient.Create(ctx, dpuNode)).NotTo(HaveOccurred())

			// The reboot method is untouched, so the DPU readiness rule must not
			// apply. A merge patch of metadata alone is exactly what the DPUNode
			// controller issues to record the reboot cycle id, and it does so
			// while the DPUs are rebooting.
			patch := client.MergeFrom(dpuNode.DeepCopy())
			dpuNode.Annotations = map[string]string{
				"provisioning.dpu.nvidia.com/reboot-cycle-id": "cycle-1",
			}
			Expect(k8sClient.Patch(ctx, dpuNode, patch)).To(Succeed())
		})

		It("should reject nodeRebootMethod update when multiple DPUs are not Ready", func() {
			// Create first DPU object
			dpu1Obj := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu-device-multi-1",
					Namespace: "default",
					Labels: map[string]string{
						"provisioning.dpu.nvidia.com/dpudevice-name": "dpu-device-multi-1",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName:   "node-multi-test",
					DPUDeviceName: "dpu-device-multi-1",
					BFB:           ptr.To("test-bfb"),
					SerialNumber:  "MT_MULTI001",
					DPUFlavor:     "test-flavor",
					NodeEffect:    provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				},
			}
			err := k8sClient.Create(ctx, dpu1Obj)
			Expect(err).NotTo(HaveOccurred())

			// Set first DPU status to OSInstalling (not Ready)
			dpu1Obj.Status.Phase = provisioningv1.DPUOSInstalling
			err = k8sClient.Status().Update(ctx, dpu1Obj)
			Expect(err).NotTo(HaveOccurred())

			// Create second DPU object
			dpu2Obj := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu-device-multi-2",
					Namespace: "default",
					Labels: map[string]string{
						"provisioning.dpu.nvidia.com/dpudevice-name": "dpu-device-multi-2",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName:   "node-multi-test",
					DPUDeviceName: "dpu-device-multi-2",
					BFB:           ptr.To("test-bfb"),
					SerialNumber:  "MT_MULTI002",
					DPUFlavor:     "test-flavor",
					NodeEffect:    provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				},
			}
			err = k8sClient.Create(ctx, dpu2Obj)
			Expect(err).NotTo(HaveOccurred())

			// Set second DPU status to Error (not Ready)
			dpu2Obj.Status.Phase = provisioningv1.DPUError
			err = k8sClient.Status().Update(ctx, dpu2Obj)
			Expect(err).NotTo(HaveOccurred())

			// Create DPUNode with multiple DPUs
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "node-multi-test",
					Namespace: "default",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						HostAgent: &provisioningv1.HostAgent{},
					},
					DPUs: []provisioningv1.DPURef{
						{Name: "dpu-device-multi-1"},
						{Name: "dpu-device-multi-2"},
					},
				},
			}
			err = k8sClient.Create(ctx, dpuNode)
			Expect(err).NotTo(HaveOccurred())

			// Update nodeRebootMethod - should fail because both DPUs are not Ready
			dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{
				External: &provisioningv1.External{},
			}
			err = k8sClient.Update(ctx, dpuNode)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue())
			Expect(err.Error()).To(ContainSubstring("Node Reboot Method is not allowed to be updated when DPU dpu-device-multi-1 is not ready"))
			Expect(err.Error()).To(ContainSubstring("Node Reboot Method is not allowed to be updated when DPU dpu-device-multi-2 is not ready"))
		})

		It("should allow nodeRebootMethod update when some DPUs are Ready and some are not, but only if all are Ready", func() {
			// Create first DPU object
			dpu1Obj := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu-device-mixed-1",
					Namespace: "default",
					Labels: map[string]string{
						"provisioning.dpu.nvidia.com/dpudevice-name": "dpu-device-mixed-1",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName:   "node-mixed-test",
					DPUDeviceName: "dpu-device-mixed-1",
					BFB:           ptr.To("test-bfb"),
					SerialNumber:  "MT_MIXED001",
					DPUFlavor:     "test-flavor",
					NodeEffect:    provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				},
			}
			err := k8sClient.Create(ctx, dpu1Obj)
			Expect(err).NotTo(HaveOccurred())

			// Set first DPU status to Ready
			dpu1Obj.Status.Phase = provisioningv1.DPUReady
			err = k8sClient.Status().Update(ctx, dpu1Obj)
			Expect(err).NotTo(HaveOccurred())

			// Create second DPU object
			dpu2Obj := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu-device-mixed-2",
					Namespace: "default",
					Labels: map[string]string{
						"provisioning.dpu.nvidia.com/dpudevice-name": "dpu-device-mixed-2",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName:   "node-mixed-test",
					DPUDeviceName: "dpu-device-mixed-2",
					BFB:           ptr.To("test-bfb"),
					SerialNumber:  "MT_MIXED002",
					DPUFlavor:     "test-flavor",
					NodeEffect:    provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				},
			}
			err = k8sClient.Create(ctx, dpu2Obj)
			Expect(err).NotTo(HaveOccurred())

			// Set second DPU status to Pending (not Ready)
			dpu2Obj.Status.Phase = provisioningv1.DPUPending
			err = k8sClient.Status().Update(ctx, dpu2Obj)
			Expect(err).NotTo(HaveOccurred())

			// Create DPUNode with mixed DPUs
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "node-mixed-test",
					Namespace: "default",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						HostAgent: &provisioningv1.HostAgent{},
					},
					DPUs: []provisioningv1.DPURef{
						{Name: "dpu-device-mixed-1"},
						{Name: "dpu-device-mixed-2"},
					},
				},
			}
			err = k8sClient.Create(ctx, dpuNode)
			Expect(err).NotTo(HaveOccurred())

			// Update nodeRebootMethod - should fail because one DPU is not Ready
			dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{
				External: &provisioningv1.External{},
			}
			err = k8sClient.Update(ctx, dpuNode)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue())
		})

		It("should allow update when nodeRebootMethod is not changed, even if DPU is not Ready", func() {
			// Create DPU object
			dpuObj := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu-device-unchanged-1",
					Namespace: "default",
					Labels: map[string]string{
						"provisioning.dpu.nvidia.com/dpudevice-name": "dpu-device-unchanged-1",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName:   "node-unchanged-test",
					DPUDeviceName: "dpu-device-unchanged-1",
					BFB:           ptr.To("test-bfb"),
					SerialNumber:  "MT_UNCHANGED001",
					DPUFlavor:     "test-flavor",
					NodeEffect:    provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				},
			}
			err := k8sClient.Create(ctx, dpuObj)
			Expect(err).NotTo(HaveOccurred())

			// Set DPU status to Initializing (not Ready)
			dpuObj.Status.Phase = provisioningv1.DPUInitializing
			err = k8sClient.Status().Update(ctx, dpuObj)
			Expect(err).NotTo(HaveOccurred())

			// Create DPUNode with the DPU
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "node-unchanged-test",
					Namespace: "default",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						HostAgent: &provisioningv1.HostAgent{},
					},
					DPUs: []provisioningv1.DPURef{
						{Name: "dpu-device-unchanged-1"},
					},
				},
			}
			err = k8sClient.Create(ctx, dpuNode)
			Expect(err).NotTo(HaveOccurred())

			// Update DPUNode without changing nodeRebootMethod - should succeed
			// even though DPU is not Ready, because we don't check status
			// when nodeRebootMethod hasn't changed
			dpuNode.Spec.DPUs = []provisioningv1.DPURef{
				{Name: "dpu-device-unchanged-1"},
			}
			err = k8sClient.Update(ctx, dpuNode)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should update NodeRebootMethod when DPU can not be found", func() {
			// Create DPUNode with the DPU
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu-not-found-test",
					Namespace: "default",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						HostAgent: &provisioningv1.HostAgent{},
					},
					DPUs: []provisioningv1.DPURef{
						{Name: "dpu-not-found-1"},
					},
				},
			}
			err := k8sClient.Create(ctx, dpuNode)
			Expect(err).NotTo(HaveOccurred())

			// Update nodeRebootMethod - should succeed because DPU is Ready
			dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{
				External: &provisioningv1.External{},
			}
			err = k8sClient.Update(ctx, dpuNode)
			Expect(err).To(Succeed())
		})
		It("should update NodeRebootMethod when part of DPUs can not be found", func() {
			// Create DPU object
			dpuObj := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "part-of-dpu-found-2",
					Namespace: "default",
					Labels: map[string]string{
						"provisioning.dpu.nvidia.com/dpudevice-name": "part-of-dpu-found-2",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName:   "node-unchanged-test",
					DPUDeviceName: "dpu-device-unchanged-1",
					BFB:           ptr.To("test-bfb"),
					SerialNumber:  "MT_UNCHANGED001",
					DPUFlavor:     "test-flavor",
					NodeEffect:    provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				},
			}
			err := k8sClient.Create(ctx, dpuObj)
			Expect(err).NotTo(HaveOccurred())
			// Set DPU status to Initializing (Ready)
			dpuObj.Status.Phase = provisioningv1.DPUReady
			err = k8sClient.Status().Update(ctx, dpuObj)
			Expect(err).NotTo(HaveOccurred())

			// Create DPUNode with the DPU
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu-not-found-test2",
					Namespace: "default",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						HostAgent: &provisioningv1.HostAgent{},
					},
					DPUs: []provisioningv1.DPURef{
						{Name: "part-of-dpu-not-found-1"},
						{Name: "part-of-dpu-found-2"},
					},
				},
			}
			err = k8sClient.Create(ctx, dpuNode)
			Expect(err).NotTo(HaveOccurred())

			// Update nodeRebootMethod - should succeed because DPU is Ready
			dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{
				External: &provisioningv1.External{},
			}
			err = k8sClient.Update(ctx, dpuNode)
			Expect(err).To(Succeed())
		})

		It("should allow nodeRebootMethod update to nil", func() {
			// Create DPU object
			dpuObj := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "update-to-nil-device-1",
					Namespace: "default",
					Labels: map[string]string{
						"provisioning.dpu.nvidia.com/dpudevice-name": "update-to-nil-device-1",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName:   "node-ready-test",
					DPUDeviceName: "update-to-nil-device-1",
					BFB:           ptr.To("test-bfb"),
					SerialNumber:  "MT_READY001",
					DPUFlavor:     "test-flavor",
					NodeEffect:    provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				},
			}
			err := k8sClient.Create(ctx, dpuObj)
			Expect(err).NotTo(HaveOccurred())

			// Set DPU status to Ready
			dpuObj.Status.Phase = provisioningv1.DPUReady
			err = k8sClient.Status().Update(ctx, dpuObj)
			Expect(err).NotTo(HaveOccurred())

			// Create DPUNode with the DPU
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "node-update-to-nil-device-1",
					Namespace: "default",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						HostAgent: &provisioningv1.HostAgent{},
					},
					DPUs: []provisioningv1.DPURef{
						{Name: "update-to-nil-device-1"},
					},
				},
			}
			err = k8sClient.Create(ctx, dpuNode)
			Expect(err).NotTo(HaveOccurred())

			// Update nodeRebootMethod - should succeed because DPU is Ready
			dpuNode.Spec.NodeRebootMethod = nil

			err = k8sClient.Update(ctx, dpuNode)
			Expect(err).NotTo(HaveOccurred())
		})

		It("skip nodeRebootMethod update when both old and new are nil", func() {
			// Create DPUNode with the DPU
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "node-skip-update-device-1",
					Namespace: "default",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: nil,
					DPUs: []provisioningv1.DPURef{
						{Name: "skip-update-device-1"},
					},
				},
			}
			err := k8sClient.Create(ctx, dpuNode)
			Expect(err).NotTo(HaveOccurred())

			// Update nodeRebootMethod - should succeed because DPU is Ready
			dpuNode.Spec.NodeRebootMethod = nil

			err = k8sClient.Update(ctx, dpuNode)
			Expect(err).NotTo(HaveOccurred())
		})
	})
})
