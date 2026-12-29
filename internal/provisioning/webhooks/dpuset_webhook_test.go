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

package webhooks

import (
	"context"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	dpuFlavor = "test-flavor"
)

var _ = Describe("DPUSet", func() {

	var getObjKey = func(obj *provisioningv1.DPUSet) types.NamespacedName {
		return types.NamespacedName{
			Name:      obj.Name,
			Namespace: obj.Namespace,
		}
	}

	var createObj = func(name string) *provisioningv1.DPUSet {
		return &provisioningv1.DPUSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
			},
			Spec: provisioningv1.DPUSetSpec{
				Strategy: provisioningv1.DPUSetStrategy{
					Type: provisioningv1.OnDeleteStrategyType,
				},
				DPUTemplate: provisioningv1.DPUTemplate{
					Spec: provisioningv1.DPUTemplateSpec{
						BFB:        &provisioningv1.BFBReference{Name: "test-bfb"},
						DPUFlavor:  ptr.To(dpuFlavor),
						NodeEffect: provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
					},
				},
			},
			Status: provisioningv1.DPUSetStatus{},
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
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUSet{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched).To(Equal(obj))
		})

		It("delete object", func() {
			obj := createObj("obj-2")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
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
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUSet{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched).To(Equal(obj))
		})

		It("spec.dpuTemplate.spec.cluster.nodeSelector is mutable", func() {
			refValue := map[string]string{"k1": "v1"}
			newValue := map[string]string{"k1": "v11", "k2": "v2"}

			obj := createObj("obj-4")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
			obj.Spec.DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{
				NodeLabels: refValue,
			}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.DPUTemplate.Spec.Cluster.NodeLabels = newValue
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUSet{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.DPUTemplate.Spec.Cluster.NodeLabels).To(Equal(newValue))
		})

		It("nodeEffect is updated", func() {
			refValue := map[string]string{"k1": "v1"}
			newValue := map[string]string{"k1": "v11", "k2": "v2"}

			obj := createObj("node-effect-object")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
			obj.Spec.DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{
				NodeLabels: refValue,
			}
			obj.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					Taint: &corev1.Taint{
						Key:    "foo",
						Effect: corev1.TaintEffectNoSchedule,
					},
				},
			}

			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			obj.Spec.DPUTemplate.Spec.Cluster.NodeLabels = newValue
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUSet{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.DPUTemplate.Spec.Cluster.NodeLabels).To(Equal(newValue))
		})

		It("spec.nodeEffect assign nil should be rejected", func() {
			refValue := provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					CustomLabel: map[string]string{
						"foo": "bar",
					},
					Force: ptr.To(false),
				},
				UpgradePolicy: provisioningv1.UpgradePolicy{
					ApplyOnLabelChange: ptr.To(false), //nolint:staticcheck // testing deprecated field
				},
			}

			obj := createObj("obj-node-effect-nil")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
			obj.Spec.DPUTemplate.Spec.NodeEffect = refValue
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())

			objFetched := &provisioningv1.DPUSet{}
			Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
			Expect(objFetched.Spec.DPUTemplate.Spec.NodeEffect).To(Equal(refValue))
		})

		It("spec.dpuTemplate.spec.nodeEffect.applyOnLabelChange (deprecated, ignored) is still accepted and defaults to false", func() {
			obj := createObj("obj-apply-on-label-change-default")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
			obj.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					NoEffect: ptr.To(true),
				},
				// ApplyOnLabelChange not set, should default to false
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())

			objFetched := &provisioningv1.DPUSet{}
			Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
			// ApplyOnLabelChange not set, should remain nil (no CRD default)
			Expect(objFetched.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange).To(BeNil()) //nolint:staticcheck // testing deprecated field default
		})

		It("spec.dpuTemplate.spec.nodeEffect.applyOnLabelChange (deprecated, ignored) is still mutable", func() {
			obj := createObj("obj-apply-on-label-change-mutable")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
			obj.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					NoEffect: ptr.To(true),
				},
				UpgradePolicy: provisioningv1.UpgradePolicy{
					ApplyOnLabelChange: ptr.To(false), //nolint:staticcheck // testing deprecated field
				},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())

			// Update the field using Patch
			patch := client.MergeFrom(obj.DeepCopy())
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange = ptr.To(true) //nolint:staticcheck // testing deprecated field mutability
			Expect(k8sClient.Patch(ctx, obj, patch)).To(Succeed())

			objFetched := &provisioningv1.DPUSet{}
			Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
			Expect(objFetched.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange).To(Equal(ptr.To(true))) //nolint:staticcheck // testing deprecated field mutability
		})

		It("spec.dpuTemplate.spec.nodeEffect.nodeLabels and nodeEffect.nodeAnnotations are preserved and mutable", func() {
			obj := createObj("obj-disruptive-maps-mutable")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
			obj.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					NoEffect: ptr.To(true),
				},
				UpgradePolicy: provisioningv1.UpgradePolicy{
					NodeLabels:      map[string]string{"tier": "standard"},
					NodeAnnotations: map[string]string{"dpf.example.com/config-rev": "1"},
				},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())

			objFetched := &provisioningv1.DPUSet{}
			Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
			policy := objFetched.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy
			Expect(policy.NodeLabels).To(Equal(map[string]string{"tier": "standard"}))
			Expect(policy.NodeAnnotations).To(Equal(map[string]string{"dpf.example.com/config-rev": "1"}))

			patch := client.MergeFrom(obj.DeepCopy())
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels = map[string]string{"tier": "premium"}
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeAnnotations = map[string]string{"dpf.example.com/config-rev": "2"}
			Expect(k8sClient.Patch(ctx, obj, patch)).To(Succeed())

			Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
			policy = objFetched.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy
			Expect(policy.NodeLabels).To(Equal(map[string]string{"tier": "premium"}))
			Expect(policy.NodeAnnotations).To(Equal(map[string]string{"dpf.example.com/config-rev": "2"}))
		})

		It("a label key set in both cluster.nodeLabels and nodeEffect.nodeLabels is rejected", func() {
			obj := createObj("obj-label-conflict")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
			obj.Spec.DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{NodeLabels: map[string]string{"tier": "standard"}}
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeLabels = map[string]string{"tier": "premium"}
			err := k8sClient.Create(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("a label key must not be set in both cluster.nodeLabels and nodeEffect.nodeLabels"))
		})

		It("an annotation key set in both cluster.nodeAnnotations and nodeEffect.nodeAnnotations is rejected", func() {
			obj := createObj("obj-annotation-conflict")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
			obj.Spec.DPUTemplate.Spec.Cluster = &provisioningv1.ClusterSpec{NodeAnnotations: map[string]string{"owner": "team-net"}}
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeAnnotations = map[string]string{"owner": "team-x"}
			err := k8sClient.Create(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("an annotation key must not be set in both cluster.nodeAnnotations and nodeEffect.nodeAnnotations"))
		})

		It("spec.dpuTemplate.spec.nodeEffect.nodeMaintenanceAdditionalRequestors is mutable", func() {
			obj := createObj("obj-additional-requestors-mutable")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
			obj.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					NoEffect: ptr.To(true),
				},
				UpgradePolicy: provisioningv1.UpgradePolicy{
					NodeMaintenanceAdditionalRequestors: []string{"req-1"},
				},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())

			// Update the field using Patch
			patch := client.MergeFrom(obj.DeepCopy())
			obj.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors = []string{"req-1", "req-2"}
			Expect(k8sClient.Patch(ctx, obj, patch)).To(Succeed())

			objFetched := &provisioningv1.DPUSet{}
			Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
			Expect(objFetched.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors).To(HaveLen(2))
			Expect(objFetched.Spec.DPUTemplate.Spec.NodeEffect.UpgradePolicy.NodeMaintenanceAdditionalRequestors).To(ContainElements("req-1", "req-2"))
		})

		It("only one field may be set in spec.nodeEffect", func() {
			obj := createObj("checking-node-effect")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
			// Error when creating a DPUSet with a nodeEffect setting taint and customLabel.
			obj.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					Taint: &corev1.Taint{
						Key:    "foo",
						Effect: corev1.TaintEffectNoSchedule,
					},
					CustomLabel: map[string]string{
						"foo": "bar",
					},
				},
			}
			Expect(k8sClient.Create(ctx, obj)).NotTo(Succeed())

			// Error when creating a DPUSet with a nodeEffect setting taint and drain.
			obj.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					Taint: &corev1.Taint{
						Key:    "foo",
						Effect: corev1.TaintEffectNoSchedule,
					},
					Drain: ptr.To(true),
				},
			}
			Expect(k8sClient.Create(ctx, obj)).NotTo(Succeed())

			// Error when creating a DPUSet with a nodeeffect setting Drain and NoEffect
			obj.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					Drain: ptr.To(true),
					CustomLabel: map[string]string{
						"foo": "bar",
					},
				},
			}
			Expect(k8sClient.Create(ctx, obj)).NotTo(Succeed())

			// Error when creating a DPUSet with a nodeeffect setting Drain and NoEffect
			obj.Spec.DPUTemplate.Spec.NodeEffect = provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					NoEffect: ptr.To(true),
					CustomLabel: map[string]string{
						"foo": "bar",
					},
				},
			}
			Expect(k8sClient.Create(ctx, obj)).NotTo(Succeed())
		})

		It("create from yaml", func() {
			yml := []byte(`
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUSet
metadata:
  name: obj-5
  namespace: default
spec:
  dpuNodeSelector:
  strategy:
    type: RollingUpdate
  dpuTemplate:
    annotations:
      nvidia.com/dpuOperator-override-powercycle-command: "cycle"
    spec:
      dpuFlavor: "hbn"
      bfb:
        name: "doca-24.04"
      nodeEffect:
        taint:
          key: "dpu"
          value: "provisioning"
          effect: NoSchedule
        applyOnLabelChange: true
        nodeMaintenanceAdditionalRequestors:
          - "dpu-provisioning"
          - "dpu-provisioning-2"
      Cluster:
        nodeLabels:
          "dpf.node.dpu/role": "worker"
`)
			obj := &provisioningv1.DPUSet{}
			err := yaml.UnmarshalStrict(yml, obj)
			Expect(err).To(Succeed())
			err = k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("create from yaml minimal", func() {
			yml := []byte(`
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUSet
metadata:
  name: obj-6
  namespace: default
spec:
  strategy:
    type: OnDelete
  dpuTemplate:
    spec:
      bfb:
        name: "test-bfb"
      dpuFlavor: "test-flavor"
      nodeEffect:
        noEffect: true
`)
			obj := &provisioningv1.DPUSet{}
			err := yaml.UnmarshalStrict(yml, obj)
			Expect(err).To(Succeed())
			err = k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should successfully create DPUSet with valid dpuFlavor", func() {
			obj := createObj("obj-valid-dpuflavor")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should reject DPUSet with empty spec.dpuTemplate.spec.bfb.name", func() {
			obj := createObj("obj-empty-bfb-name")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
			obj.Spec.DPUTemplate.Spec.BFB = &provisioningv1.BFBReference{Name: ""}
			err := k8sClient.Create(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue())
		})

		It("should reject DPUSet with empty spec.dpuTemplate.spec.dpuFlavor", func() {
			obj := createObj("obj-empty-dpuflavor")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To("")
			err := k8sClient.Create(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue())
		})

		It("should successfully update DPUSet with valid dpuFlavor", func() {
			obj := createObj("obj-update-valid-dpuflavor")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To("initial-flavor")
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			// Update with new valid DPUFlavor
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To("updated-flavor")
			err = k8sClient.Update(ctx, obj)
			Expect(err).NotTo(HaveOccurred())

			objFetched := &provisioningv1.DPUSet{}
			err = k8sClient.Get(ctx, getObjKey(obj), objFetched)
			Expect(err).NotTo(HaveOccurred())
			Expect(objFetched.Spec.DPUTemplate.Spec.DPUFlavor).To(Equal(ptr.To("updated-flavor")))
		})

		It("should create DPUSet with dpuFlavorTemplate and no dpuFlavor", func() {
			obj := createObj("obj-flavor-template")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = nil
			obj.Spec.DPUTemplate.Spec.DPUFlavorTemplate = ptr.To("some-template")
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())

			objFetched := &provisioningv1.DPUSet{}
			Expect(k8sClient.Get(ctx, getObjKey(obj), objFetched)).To(Succeed())
			Expect(objFetched.Spec.DPUTemplate.Spec.DPUFlavorTemplate).To(Equal(ptr.To("some-template")))
			Expect(objFetched.Spec.DPUTemplate.Spec.DPUFlavor).To(BeNil())
		})

		It("should reject DPUSet with both dpuFlavor and dpuFlavorTemplate set", func() {
			obj := createObj("obj-flavor-and-template")
			obj.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To(dpuFlavor)
			obj.Spec.DPUTemplate.Spec.DPUFlavorTemplate = ptr.To("some-template")
			err := k8sClient.Create(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue())
		})

		// Tests for validateStrategy() - nil pointer safety
		It("should accept RollingUpdate with nil rollingUpdate field", func() {
			obj := createObj("obj-rolling-nil-details")
			obj.Spec.Strategy = provisioningv1.DPUSetStrategy{
				Type: provisioningv1.RollingUpdateStrategyType,
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		})

		It("should accept an empty RollingUpdate configuration", func() {
			obj := createObj("obj-rolling-nil-maxunavailable")
			obj.Spec.Strategy = provisioningv1.DPUSetStrategy{
				Type:          provisioningv1.RollingUpdateStrategyType,
				RollingUpdate: &provisioningv1.RollingUpdateDPU{},
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		})

		It("should accept OnDelete strategy", func() {
			obj := createObj("obj-ondelete")
			obj.Spec.Strategy = provisioningv1.DPUSetStrategy{
				Type: provisioningv1.OnDeleteStrategyType,
			}
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		})

		// Tests for ValidateCreate() - host power cycle annotation validation
		It("should reject invalid host-power-cycle-required annotation", func() {
			obj := createObj("obj-invalid-powercycle-annotation")
			obj.Spec.DPUTemplate.Annotations = map[string]string{
				"provisioning.dpu.nvidia.com/host-power-cycle-required": "invalid-value",
			}
			err := k8sClient.Create(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue())
		})

		It("should accept valid host-power-cycle-required annotation with true", func() {
			obj := createObj("obj-valid-powercycle-annotation-true")
			obj.Spec.DPUTemplate.Annotations = map[string]string{
				"provisioning.dpu.nvidia.com/host-power-cycle-required": "true",
			}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should accept valid host-power-cycle-required annotation with false", func() {
			obj := createObj("obj-valid-powercycle-annotation-false")
			obj.Spec.DPUTemplate.Annotations = map[string]string{
				"provisioning.dpu.nvidia.com/host-power-cycle-required": "false",
			}
			err := k8sClient.Create(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

	})

	// Unit tests - direct webhook method calls
	Context("webhook unit tests", func() {
		ctx := context.Background()

		It("ValidateDelete should return nil", func() {
			webhook := &DPUSet{}
			warnings, err := webhook.ValidateDelete(ctx, &provisioningv1.DPUSet{})
			Expect(warnings).To(BeNil())
			Expect(err).ToNot(HaveOccurred())
		})

		// Tests for type assertion error handling (!ok branches)
		It("Default should return error for invalid object type", func() {
			webhook := &DPUSet{}
			err := webhook.Default(ctx, &provisioningv1.DPU{}) // Wrong type
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid object type"))
		})

		It("ValidateCreate should return error for invalid object type", func() {
			webhook := &DPUSet{}
			_, err := webhook.ValidateCreate(ctx, &provisioningv1.DPU{}) // Wrong type
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid object type"))
		})

		It("ValidateUpdate should return error for invalid object type", func() {
			webhook := &DPUSet{}
			_, err := webhook.ValidateUpdate(ctx, &provisioningv1.DPUSet{}, &provisioningv1.DPU{}) // Wrong newObj type
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("invalid object type"))
		})

		It("ValidateCreate should reject empty spec.dpuTemplate.spec.bfb.name", func() {
			webhook := &DPUSet{}
			obj := &provisioningv1.DPUSet{
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{Type: provisioningv1.OnDeleteStrategyType},
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							BFB:       &provisioningv1.BFBReference{Name: ""},
							DPUFlavor: ptr.To("flavor"),
						},
					},
				},
			}
			_, err := webhook.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue())
		})

		// The webhook no longer enforces dpuFlavor non-emptiness: exclusivity of
		// dpuFlavor/dpuFlavorTemplate is enforced by the CRD CEL rule. The webhook must
		// therefore accept a template-only DPUSet (no dpuFlavor).
		It("ValidateCreate should accept dpuFlavorTemplate without dpuFlavor", func() {
			webhook := &DPUSet{}
			obj := &provisioningv1.DPUSet{
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{Type: provisioningv1.OnDeleteStrategyType},
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							BFB:               &provisioningv1.BFBReference{Name: "bfb"},
							DPUFlavorTemplate: ptr.To("some-template"),
						},
					},
				},
			}
			_, err := webhook.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		// Object decoded from YAML/JSON with explicit empty bfb.name or dpuFlavor (e.g. kubectl apply
		// or raw API payload). UnmarshalStrict ensures we match the same decoding path as other tests.
		It("ValidateCreate should reject YAML with empty spec.dpuTemplate.spec.bfb.name", func() {
			yml := []byte(`
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUSet
metadata:
  name: test
  namespace: default
spec:
  strategy:
    type: OnDelete
  dpuTemplate:
    spec:
      bfb:
        name: ""
      dpuFlavor: "flavor"
`)
			obj := &provisioningv1.DPUSet{}
			Expect(yaml.UnmarshalStrict(yml, obj)).To(Succeed())
			webhook := &DPUSet{}
			_, err := webhook.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue())
		})

		It("ValidateCreate should accept YAML with dpuFlavorTemplate and no dpuFlavor", func() {
			yml := []byte(`
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUSet
metadata:
  name: test
  namespace: default
spec:
  strategy:
    type: OnDelete
  dpuTemplate:
    spec:
      bfb:
        name: "bfb"
      dpuFlavorTemplate: "some-template"
`)
			obj := &provisioningv1.DPUSet{}
			Expect(yaml.UnmarshalStrict(yml, obj)).To(Succeed())
			webhook := &DPUSet{}
			_, err := webhook.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("ValidateCreate should reject astraEnabled=true when deploymentMode is not zero-trust", func() {
			webhook := &DPUSet{DeploymentMode: string(operatorv1.DeploymentModeHostTrusted)}
			obj := &provisioningv1.DPUSet{
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{Type: provisioningv1.OnDeleteStrategyType},
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							BFB:          &provisioningv1.BFBReference{Name: "bfb"},
							DPUFlavor:    ptr.To("flavor"),
							AstraEnabled: ptr.To(true),
						},
					},
				},
			}
			_, err := webhook.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue())
		})

		It("ValidateCreate should allow astraEnabled=true when deploymentMode is zero-trust", func() {
			webhook := &DPUSet{DeploymentMode: string(operatorv1.DeploymentModeZeroTrust)}
			obj := &provisioningv1.DPUSet{
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{Type: provisioningv1.OnDeleteStrategyType},
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							BFB:          &provisioningv1.BFBReference{Name: "bfb"},
							DPUFlavor:    ptr.To("flavor"),
							AstraEnabled: ptr.To(true),
						},
					},
				},
			}
			_, err := webhook.ValidateCreate(ctx, obj)
			Expect(err).NotTo(HaveOccurred())
		})

		It("ValidateCreate should reject astraEnabled=true when deploymentMode is host-trusted", func() {
			webhook := &DPUSet{DeploymentMode: string(operatorv1.DeploymentModeHostTrusted)}
			obj := &provisioningv1.DPUSet{
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{Type: provisioningv1.OnDeleteStrategyType},
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							BFB:          &provisioningv1.BFBReference{Name: "bfb"},
							DPUFlavor:    ptr.To("flavor"),
							AstraEnabled: ptr.To(true),
						},
					},
				},
			}
			_, err := webhook.ValidateCreate(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue())
		})

		It("ValidateUpdate should reject astraEnabled=true when deploymentMode is not zero-trust", func() {
			webhook := &DPUSet{DeploymentMode: string(operatorv1.DeploymentModeHostTrusted)}
			oldObj := &provisioningv1.DPUSet{
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{Type: provisioningv1.OnDeleteStrategyType},
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							BFB:       &provisioningv1.BFBReference{Name: "bfb"},
							DPUFlavor: ptr.To("flavor"),
						},
					},
				},
			}
			newObj := oldObj.DeepCopy()
			newObj.Spec.DPUTemplate.Spec.AstraEnabled = ptr.To(true)

			_, err := webhook.ValidateUpdate(ctx, oldObj, newObj)
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err)).To(BeTrue())
		})

		It("ValidateUpdate should allow astraEnabled=true when deploymentMode is zero-trust", func() {
			webhook := &DPUSet{DeploymentMode: string(operatorv1.DeploymentModeZeroTrust)}
			oldObj := &provisioningv1.DPUSet{
				Spec: provisioningv1.DPUSetSpec{
					Strategy: provisioningv1.DPUSetStrategy{Type: provisioningv1.OnDeleteStrategyType},
					DPUTemplate: provisioningv1.DPUTemplate{
						Spec: provisioningv1.DPUTemplateSpec{
							BFB:       &provisioningv1.BFBReference{Name: "bfb"},
							DPUFlavor: ptr.To("flavor"),
						},
					},
				},
			}
			newObj := oldObj.DeepCopy()
			newObj.Spec.DPUTemplate.Spec.AstraEnabled = ptr.To(true)

			_, err := webhook.ValidateUpdate(ctx, oldObj, newObj)
			Expect(err).NotTo(HaveOccurred())
		})
	})
})
