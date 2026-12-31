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

package util

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	"github.com/nvidia/doca-platform/internal/release"
	"github.com/nvidia/doca-platform/internal/utils/tracing"
	"github.com/nvidia/doca-platform/pkg/dpucluster"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestUtil(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Util Suite")
}

var _ = Describe("Util", func() {
	DescribeTable("GetRebootMethodPriority",
		func(m provisioningv1.RebootMethodType, want int) {
			Expect(GetRebootMethodPriority(m)).To(Equal(want))
		},
		Entry("PowerCycle", provisioningv1.RebootMethodPowerCycle, 0),
		Entry("SystemLevelReset", provisioningv1.RebootMethodSystemLevelReset, 1),
		Entry("SystemReboot", provisioningv1.RebootMethodSystemReboot, 2),
		Entry("FirmwareReset", provisioningv1.RebootMethodFirmwareReset, 3),
		Entry("DPUWarmReboot", provisioningv1.RebootMethodDPUWarmReboot, 4),
		Entry("NoAction", provisioningv1.RebootMethodNoAction, 5),
		Entry("Unknown", provisioningv1.RebootMethodUnknown, 6),
		Entry("unrecognized type", provisioningv1.RebootMethodType("NotARebootMethod"), 6),
	)

	Context("GetDPUCondition", func() {
		It("should return -1, nil when status is nil", func() {
			idx, cond := GetDPUCondition(nil, "test-condition")
			Expect(idx).To(Equal(-1))
			Expect(cond).To(BeNil())
		})

		It("should return -1, nil when conditions is nil", func() {
			status := &provisioningv1.DPUStatus{
				Conditions: nil,
			}
			idx, cond := GetDPUCondition(status, "test-condition")
			Expect(idx).To(Equal(-1))
			Expect(cond).To(BeNil())
		})

		It("should return -1, nil when condition not found", func() {
			status := &provisioningv1.DPUStatus{
				Conditions: []metav1.Condition{
					{Type: "other-condition", Status: metav1.ConditionTrue},
				},
			}
			idx, cond := GetDPUCondition(status, "test-condition")
			Expect(idx).To(Equal(-1))
			Expect(cond).To(BeNil())
		})

		It("should return index and condition when found", func() {
			status := &provisioningv1.DPUStatus{
				Conditions: []metav1.Condition{
					{Type: "first-condition", Status: metav1.ConditionFalse},
					{Type: "test-condition", Status: metav1.ConditionTrue, Reason: "TestReason"},
					{Type: "third-condition", Status: metav1.ConditionFalse},
				},
			}
			idx, cond := GetDPUCondition(status, "test-condition")
			Expect(idx).To(Equal(1))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Type).To(Equal("test-condition"))
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(cond.Reason).To(Equal("TestReason"))
		})
	})

	Context("GetDPUDeviceCondition", func() {
		It("should return -1, nil when conditions is nil", func() {
			dpuDevice := &provisioningv1.DPUDevice{}
			idx, cond := GetDPUDeviceCondition(dpuDevice, "test-condition")
			Expect(idx).To(Equal(-1))
			Expect(cond).To(BeNil())
		})

		It("should return -1, nil when condition not found", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				Status: provisioningv1.DPUDeviceStatus{
					Conditions: []metav1.Condition{
						{Type: "other-condition", Status: metav1.ConditionTrue},
					},
				},
			}
			idx, cond := GetDPUDeviceCondition(dpuDevice, "test-condition")
			Expect(idx).To(Equal(-1))
			Expect(cond).To(BeNil())
		})

		It("should return index and condition when found", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				Status: provisioningv1.DPUDeviceStatus{
					Conditions: []metav1.Condition{
						{Type: "first-condition", Status: metav1.ConditionFalse},
						{Type: "test-condition", Status: metav1.ConditionTrue, Reason: "DeviceReady"},
					},
				},
			}
			idx, cond := GetDPUDeviceCondition(dpuDevice, "test-condition")
			Expect(idx).To(Equal(1))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Type).To(Equal("test-condition"))
			Expect(cond.Reason).To(Equal("DeviceReady"))
		})
	})

	Context("NeedUpdateLabels", func() {
		It("should return false when labels are identical", func() {
			label1 := map[string]string{"key1": "value1", "key2": "value2"}
			label2 := map[string]string{"key1": "value1", "key2": "value2"}
			Expect(NeedUpdateLabels(label1, label2)).To(BeFalse())
		})

		It("should return true when label value differs", func() {
			label1 := map[string]string{"key1": "value1"}
			label2 := map[string]string{"key1": "different-value"}
			Expect(NeedUpdateLabels(label1, label2)).To(BeTrue())
		})

		It("should return true when label key missing in label2", func() {
			label1 := map[string]string{"key1": "value1", "key2": "value2"}
			label2 := map[string]string{"key1": "value1"}
			Expect(NeedUpdateLabels(label1, label2)).To(BeTrue())
		})

		It("should return false when label1 is empty", func() {
			label1 := map[string]string{}
			label2 := map[string]string{"key1": "value1"}
			Expect(NeedUpdateLabels(label1, label2)).To(BeFalse())
		})

		It("should return false when both are empty", func() {
			label1 := map[string]string{}
			label2 := map[string]string{}
			Expect(NeedUpdateLabels(label1, label2)).To(BeFalse())
		})

		It("should return false when label1 is nil", func() {
			var label1 map[string]string = nil
			label2 := map[string]string{"key1": "value1"}
			Expect(NeedUpdateLabels(label1, label2)).To(BeFalse())
		})
	})

	Context("IsDPUBeforeProvisioningPhase", func() {
		It("should return true for empty phase", func() {
			Expect(IsDPUBeforeProvisioningPhase("")).To(BeTrue())
		})

		It("should return true for Initializing phase", func() {
			Expect(IsDPUBeforeProvisioningPhase(provisioningv1.DPUInitializing)).To(BeTrue())
		})

		It("should return true for Pending phase", func() {
			Expect(IsDPUBeforeProvisioningPhase(provisioningv1.DPUPending)).To(BeTrue())
		})

		It("should return false for Ready phase", func() {
			Expect(IsDPUBeforeProvisioningPhase(provisioningv1.DPUReady)).To(BeFalse())
		})

		It("should return false for provisioning phases", func() {
			provisioningPhases := []provisioningv1.DPUPhase{
				provisioningv1.DPUNodeEffect,
				provisioningv1.DPUPrepareBFB,
			}
			for _, phase := range provisioningPhases {
				Expect(IsDPUBeforeProvisioningPhase(phase)).To(BeFalse(), "Phase %s should not be before provisioning", phase)
			}
		})
	})

	Context("IsDPUAfterProvisioningPhase", func() {
		It("should return true for Ready phase", func() {
			Expect(IsDPUAfterProvisioningPhase(provisioningv1.DPUReady)).To(BeTrue())
		})

		It("should return true for Rebooting phase", func() {
			Expect(IsDPUAfterProvisioningPhase(provisioningv1.DPURebooting)).To(BeTrue())
		})

		It("should return true for Error phase", func() {
			Expect(IsDPUAfterProvisioningPhase(provisioningv1.DPUError)).To(BeTrue())
		})

		It("should return true for ClusterConfig phase", func() {
			Expect(IsDPUAfterProvisioningPhase(provisioningv1.DPUClusterConfig)).To(BeTrue())
		})

		It("should return true for Deleting phase", func() {
			Expect(IsDPUAfterProvisioningPhase(provisioningv1.DPUDeleting)).To(BeTrue())
		})

		It("should return true for Upgrade phase", func() {
			Expect(IsDPUAfterProvisioningPhase(provisioningv1.DPUUpgrade)).To(BeTrue())
		})

		It("should return true for DPUConfig phase", func() {
			Expect(IsDPUAfterProvisioningPhase(provisioningv1.DPUConfig)).To(BeTrue())
		})

		It("should return false for Initializing phase", func() {
			Expect(IsDPUAfterProvisioningPhase(provisioningv1.DPUInitializing)).To(BeFalse())
		})

		It("should return false for Pending phase", func() {
			Expect(IsDPUAfterProvisioningPhase(provisioningv1.DPUPending)).To(BeFalse())
		})

		It("should return false for empty phase", func() {
			Expect(IsDPUAfterProvisioningPhase("")).To(BeFalse())
		})
	})

	Context("GenerateDPUNodeMaintenanceObjectName", func() {
		It("should return error when nodeEffect has no effect type set", func() {
			name, err := GenerateDPUNodeMaintenanceObjectName("test-node", provisioningv1.NodeEffect{})
			Expect(err).To(HaveOccurred())
			Expect(name).To(BeEmpty())
		})

		It("should return error when hold is false", func() {
			hold := false
			nodeEffect := provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					Hold: &hold,
				},
			}
			name, err := GenerateDPUNodeMaintenanceObjectName("test-node", nodeEffect)
			Expect(err).To(HaveOccurred())
			Expect(name).To(BeEmpty())
		})

		It("should return error when noEffect is false", func() {
			noEffect := false
			nodeEffect := provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					NoEffect: &noEffect,
				},
			}
			name, err := GenerateDPUNodeMaintenanceObjectName("test-node", nodeEffect)
			Expect(err).To(HaveOccurred())
			Expect(name).To(BeEmpty())
		})

		It("should return error when drain is false", func() {
			drain := false
			nodeEffect := provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					Drain: &drain,
				},
			}
			name, err := GenerateDPUNodeMaintenanceObjectName("test-node", nodeEffect)
			Expect(err).To(HaveOccurred())
			Expect(name).To(BeEmpty())
		})

		It("should return error when customAction is empty", func() {
			customAction := ""
			nodeEffect := provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					CustomAction: &customAction,
				},
			}
			name, err := GenerateDPUNodeMaintenanceObjectName("test-node", nodeEffect)
			Expect(err).To(HaveOccurred())
			Expect(name).To(BeEmpty())
		})

		It("should return error when customLabel is empty", func() {
			nodeEffect := provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					CustomLabel: map[string]string{},
				},
			}
			name, err := GenerateDPUNodeMaintenanceObjectName("test-node", nodeEffect)
			Expect(err).To(HaveOccurred())
			Expect(name).To(BeEmpty())
		})

		It("should generate name for Drain effect", func() {
			drain := true
			nodeEffect := provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					Drain: &drain,
				},
			}
			name, err := GenerateDPUNodeMaintenanceObjectName("test-node", nodeEffect)
			Expect(err).NotTo(HaveOccurred())
			Expect(name).To(Equal("test-node-k8sdrain"))
		})

		It("should generate name for Hold effect", func() {
			hold := true
			nodeEffect := provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					Hold: &hold,
				},
			}
			name, err := GenerateDPUNodeMaintenanceObjectName("test-node", nodeEffect)
			Expect(err).NotTo(HaveOccurred())
			Expect(name).To(Equal("test-node-hold"))
		})

		It("should generate name for CustomAction effect", func() {
			customAction := "my-action"
			nodeEffect := provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					CustomAction: &customAction,
				},
			}
			name, err := GenerateDPUNodeMaintenanceObjectName("test-node", nodeEffect)
			Expect(err).NotTo(HaveOccurred())
			Expect(name).To(Equal("test-node-custom-action-my-action"))
		})

		It("should generate name for Taint effect with hash", func() {
			nodeEffect := provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					Taint: &corev1.Taint{
						Key:    "test-key",
						Value:  "test-value",
						Effect: corev1.TaintEffectNoSchedule,
					},
				},
			}
			name, err := GenerateDPUNodeMaintenanceObjectName("test-node", nodeEffect)
			Expect(err).NotTo(HaveOccurred())
			Expect(name).To(HavePrefix("test-node-taint-"))
			Expect(name).To(HaveLen(len("test-node-taint-") + 8)) // 8 char hash
		})

		It("should generate name for NoEffect", func() {
			noEffect := true
			nodeEffect := provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					NoEffect: &noEffect,
				},
			}
			name, err := GenerateDPUNodeMaintenanceObjectName("test-node", nodeEffect)
			Expect(err).NotTo(HaveOccurred())
			Expect(name).To(Equal("test-node-noeffect"))
		})

		It("should generate name for CustomLabel effect with hash", func() {
			nodeEffect := provisioningv1.NodeEffect{
				Action: provisioningv1.Action{
					CustomLabel: map[string]string{
						"label-key": "label-value",
					},
				},
			}
			name, err := GenerateDPUNodeMaintenanceObjectName("test-node", nodeEffect)
			Expect(err).NotTo(HaveOccurred())
			Expect(name).To(HavePrefix("test-node-cl-"))
			Expect(name).To(HaveLen(len("test-node-cl-") + 8)) // 8 char hash
		})
	})

	Context("RemoveDuplicates", func() {
		It("should return empty slice for empty input", func() {
			result := RemoveDuplicates([]string{})
			Expect(result).To(BeEmpty())
		})

		It("should return empty slice for nil input", func() {
			result := RemoveDuplicates(nil)
			Expect(result).To(BeEmpty())
		})

		It("should return same slice when no duplicates", func() {
			input := []string{"a", "b", "c"}
			result := RemoveDuplicates(input)
			Expect(result).To(Equal([]string{"a", "b", "c"}))
		})

		It("should remove duplicates", func() {
			input := []string{"a", "b", "a", "c", "b", "d"}
			result := RemoveDuplicates(input)
			Expect(result).To(Equal([]string{"a", "b", "c", "d"}))
		})

		It("should preserve order", func() {
			input := []string{"c", "a", "b", "a", "c"}
			result := RemoveDuplicates(input)
			Expect(result).To(Equal([]string{"c", "a", "b"}))
		})

		It("should handle single element", func() {
			input := []string{"only"}
			result := RemoveDuplicates(input)
			Expect(result).To(Equal([]string{"only"}))
		})

		It("should handle all duplicates", func() {
			input := []string{"same", "same", "same"}
			result := RemoveDuplicates(input)
			Expect(result).To(Equal([]string{"same"}))
		})
	})

	Context("GenerateBFBTaskName", func() {
		It("should include UID in task name", func() {
			bfb := provisioningv1.BFB{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "test-bfb",
					UID:       types.UID("uid-123"),
				},
			}
			Expect(GenerateBFBTaskName(bfb)).To(Equal("default-test-bfb-uid-123"))
		})

		It("should produce different task names for same namespace/name with different UIDs", func() {
			baseMeta := metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test-bfb",
			}
			bfb1 := provisioningv1.BFB{ObjectMeta: baseMeta}
			bfb1.UID = types.UID("uid-1")
			bfb2 := provisioningv1.BFB{ObjectMeta: baseMeta}
			bfb2.UID = types.UID("uid-2")

			Expect(GenerateBFBTaskName(bfb1)).NotTo(Equal(GenerateBFBTaskName(bfb2)))
		})
	})

	Context("MergeDPUClusterNodeMetadata", func() {
		It("merges disjoint template and device keys", func() {
			tpl := &provisioningv1.ClusterSpec{
				NodeLabels:      map[string]string{"a": "1"},
				NodeAnnotations: map[string]string{"x": "y"},
			}
			dev := &provisioningv1.DPUDeviceClusterSpec{
				NodeLabels:      map[string]string{"b": "2"},
				NodeAnnotations: map[string]string{"z": "w"},
			}
			l, a, err := MergeDPUClusterNodeMetadata(tpl, nil, nil, dev)
			Expect(err).NotTo(HaveOccurred())
			Expect(l).To(Equal(map[string]string{"a": "1", "b": "2"}))
			Expect(a).To(Equal(map[string]string{"x": "y", "z": "w"}))
		})

		It("allows same key and value from both sides", func() {
			tpl := &provisioningv1.ClusterSpec{NodeLabels: map[string]string{"k": "v"}}
			dev := &provisioningv1.DPUDeviceClusterSpec{NodeLabels: map[string]string{"k": "v"}}
			l, _, err := MergeDPUClusterNodeMetadata(tpl, nil, nil, dev)
			Expect(err).NotTo(HaveOccurred())
			Expect(l["k"]).To(Equal("v"))
		})

		It("errors on label value conflict", func() {
			tpl := &provisioningv1.ClusterSpec{NodeLabels: map[string]string{"k": "1"}}
			dev := &provisioningv1.DPUDeviceClusterSpec{NodeLabels: map[string]string{"k": "2"}}
			_, _, err := MergeDPUClusterNodeMetadata(tpl, nil, nil, dev)
			Expect(err).To(HaveOccurred())
		})

		It("does not merge the disruptive maps into the immediate output", func() {
			tpl := &provisioningv1.ClusterSpec{NodeLabels: map[string]string{"a": "1"}}
			l, a, err := MergeDPUClusterNodeMetadata(tpl, map[string]string{"d": "4"}, map[string]string{"da": "5"}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(l).To(Equal(map[string]string{"a": "1"}))
			Expect(a).To(BeEmpty())
		})

		It("errors when a key is in both nodeLabels and the template's disruptive labels", func() {
			tpl := &provisioningv1.ClusterSpec{NodeLabels: map[string]string{"k": "v"}}
			_, _, err := MergeDPUClusterNodeMetadata(tpl, map[string]string{"k": "v"}, nil, nil)
			Expect(err).To(MatchError(ContainSubstring("must not be set in both nodeLabels and nodeEffect.nodeLabels")))
		})

		It("errors when a device label is also a template disruptive label", func() {
			dev := &provisioningv1.DPUDeviceClusterSpec{NodeLabels: map[string]string{"k": "v"}}
			_, _, err := MergeDPUClusterNodeMetadata(nil, map[string]string{"k": "v"}, nil, dev)
			Expect(err).To(MatchError(ContainSubstring("must not be set in both nodeLabels and nodeEffect.nodeLabels")))
		})

		It("errors when a key is in both nodeAnnotations and the template's disruptive annotations", func() {
			tpl := &provisioningv1.ClusterSpec{NodeAnnotations: map[string]string{"k": "v"}}
			_, _, err := MergeDPUClusterNodeMetadata(tpl, nil, map[string]string{"k": "v"}, nil)
			Expect(err).To(MatchError(ContainSubstring("must not be set in both nodeAnnotations and nodeEffect.nodeAnnotations")))
		})

		DescribeTable("errors on a label key reserved for the controller",
			func(key string, template *provisioningv1.ClusterSpec, disruptive map[string]string, device *provisioningv1.DPUDeviceClusterSpec) {
				_, _, err := MergeDPUClusterNodeMetadata(template, disruptive, nil, device)
				Expect(err).To(MatchError(And(ContainSubstring(key), ContainSubstring("reserved"))))
			},
			Entry("node name in template nodeLabels", provisioningv1.DPUNodeNameLabel,
				&provisioningv1.ClusterSpec{NodeLabels: map[string]string{provisioningv1.DPUNodeNameLabel: "x"}}, nil, nil),
			Entry("node namespace in device nodeLabels", provisioningv1.DPUNodeNamespaceLabel,
				nil, nil, &provisioningv1.DPUDeviceClusterSpec{NodeLabels: map[string]string{provisioningv1.DPUNodeNamespaceLabel: "x"}}),
			Entry("DPF version in template nodeEffect disruptive labels", release.DPFVersionLabelKey,
				nil, map[string]string{release.DPFVersionLabelKey: "x"}, nil),
		)
	})

	Context("GetStringMapFromAnnotation", func() {
		It("returns empty map when annotations is nil", func() {
			m := GetStringMapFromAnnotation(nil, "k")
			Expect(m).To(Equal(map[string]string{}))
		})

		It("returns empty map when key is missing or empty", func() {
			Expect(GetStringMapFromAnnotation(map[string]string{}, "k")).To(Equal(map[string]string{}))
			Expect(GetStringMapFromAnnotation(map[string]string{"k": ""}, "k")).To(Equal(map[string]string{}))
		})

		It("returns empty map on invalid JSON", func() {
			m := GetStringMapFromAnnotation(map[string]string{"k": "not-json"}, "k")
			Expect(m).To(Equal(map[string]string{}))
		})

		It("returns empty map for JSON null", func() {
			m := GetStringMapFromAnnotation(map[string]string{"k": "null"}, "k")
			Expect(m).To(Equal(map[string]string{}))
		})

		It("unmarshals valid JSON object", func() {
			m := GetStringMapFromAnnotation(map[string]string{"k": `{"a":"1","b":"2"}`}, "k")
			Expect(m).To(Equal(map[string]string{"a": "1", "b": "2"}))
		})
	})

	Context("SetAnnotationFromStringMap", func() {
		It("initializes annotations and encodes nil as empty object", func() {
			meta := &metav1.ObjectMeta{}
			Expect(SetAnnotationFromStringMap(meta, "my-key", nil)).To(Succeed())
			Expect(meta.Annotations).To(HaveKeyWithValue("my-key", "{}"))
		})

		It("round-trips with GetStringMapFromAnnotation", func() {
			meta := &metav1.ObjectMeta{Annotations: map[string]string{}}
			data := map[string]string{"x": "y", "z": "w"}
			Expect(SetAnnotationFromStringMap(meta, "k", data)).To(Succeed())
			Expect(GetStringMapFromAnnotation(meta.Annotations, "k")).To(Equal(data))
		})
	})

	Context("NeedUpdateLabelsAndAnnotationsOnNodeInDPUCluster", func() {
		It("returns false when the node already has the immediate values", func() {
			n := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"a": "1"},
					Annotations: map[string]string{
						LastAppliedLabelsOnDPUKey:      `{"a":"1"}`,
						LastAppliedAnnotationsOnDPUKey: `{"p":"q"}`,
						"p":                            "q",
					},
				},
			}
			need, err := NeedUpdateLabelsAndAnnotationsOnNodeInDPUCluster(n, map[string]string{"a": "1"}, map[string]string{"p": "q"}, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeFalse())
		})

		It("returns true when a desired label is missing from the node", func() {
			n := &corev1.Node{}
			need, err := NeedUpdateLabelsAndAnnotationsOnNodeInDPUCluster(n, map[string]string{"a": "1"}, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeTrue())
		})

		It("returns true when a recorded label is no longer desired in either map", func() {
			n := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      map[string]string{"old": "1"},
					Annotations: map[string]string{LastAppliedLabelsOnDPUKey: `{"old":"1"}`},
				},
			}
			need, err := NeedUpdateLabelsAndAnnotationsOnNodeInDPUCluster(n, nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeTrue())
		})

		It("returns false when a recorded label moved to the disruptive labels", func() {
			n := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      map[string]string{"moved": "v"},
					Annotations: map[string]string{LastAppliedLabelsOnDPUKey: `{"moved":"v"}`},
				},
			}
			need, err := NeedUpdateLabelsAndAnnotationsOnNodeInDPUCluster(n, nil, nil, map[string]string{"moved": "v"}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeFalse())
		})

		It("returns error when last-applied JSON is invalid", func() {
			n := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{LastAppliedLabelsOnDPUKey: `not-json`},
				},
			}
			_, err := NeedUpdateLabelsAndAnnotationsOnNodeInDPUCluster(n, map[string]string{}, nil, nil, nil)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("UpdateLabelsAndAnnotationsToNode", func() {
		It("patches node labels, user annotations, and last-applied keys", func() {
			ctx := context.Background()
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "worker-1",
					ResourceVersion: "1",
				},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(node.DeepCopy()).Build()

			n := &corev1.Node{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: "worker-1"}, n)).To(Succeed())

			labels := map[string]string{"role": "dpu"}
			annotations := map[string]string{"custom": "v"}
			Expect(UpdateLabelsAndAnnotationsToNode(ctx, cl, n, labels, annotations, nil, nil)).To(Succeed())

			updated := &corev1.Node{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: "worker-1"}, updated)).To(Succeed())
			Expect(updated.Labels).To(HaveKeyWithValue("role", "dpu"))
			Expect(updated.Annotations["custom"]).To(Equal("v"))
			Expect(updated.Annotations[LastAppliedLabelsOnDPUKey]).To(Equal(`{"role":"dpu"}`))
			Expect(updated.Annotations[LastAppliedAnnotationsOnDPUKey]).To(Equal(`{"custom":"v"}`))
		})

		It("returns error when existing last-applied labels JSON is invalid", func() {
			ctx := context.Background()
			n := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "bad-labels",
					ResourceVersion: "1",
					Annotations: map[string]string{
						LastAppliedLabelsOnDPUKey: `not-json`,
					},
				},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(n.DeepCopy()).Build()
			Expect(cl.Get(ctx, client.ObjectKey{Name: "bad-labels"}, n)).To(Succeed())
			Expect(UpdateLabelsAndAnnotationsToNode(ctx, cl, n, map[string]string{}, map[string]string{}, nil, nil)).To(HaveOccurred())
		})

		It("removes labels and annotations that are no longer desired", func() {
			ctx := context.Background()
			n := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "stale",
					ResourceVersion: "1",
					Labels:          map[string]string{"old": "1", "keep": "x", "foreign": "f"},
					Annotations: map[string]string{
						"old-ann":                      "1",
						"foreign-ann":                  "f",
						LastAppliedLabelsOnDPUKey:      `{"old":"1","keep":"x"}`,
						LastAppliedAnnotationsOnDPUKey: `{"old-ann":"1"}`,
					},
				},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(n.DeepCopy()).Build()
			Expect(cl.Get(ctx, client.ObjectKey{Name: "stale"}, n)).To(Succeed())

			Expect(UpdateLabelsAndAnnotationsToNode(ctx, cl, n, map[string]string{"keep": "x"}, nil, nil, nil)).To(Succeed())

			updated := &corev1.Node{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: "stale"}, updated)).To(Succeed())
			Expect(updated.Labels).To(Equal(map[string]string{"keep": "x", "foreign": "f"}))
			Expect(updated.Annotations).NotTo(HaveKey("old-ann"))
			Expect(updated.Annotations).To(HaveKeyWithValue("foreign-ann", "f"))
			Expect(updated.Annotations[LastAppliedLabelsOnDPUKey]).To(Equal(`{"keep":"x"}`))
			Expect(updated.Annotations[LastAppliedAnnotationsOnDPUKey]).To(Equal(`{}`))
		})

		It("keeps a label that moved to the disruptive labels and drops it from its record", func() {
			ctx := context.Background()
			n := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "moving",
					ResourceVersion: "1",
					Labels:          map[string]string{"moved": "v", "gone": "x"},
					Annotations: map[string]string{
						LastAppliedLabelsOnDPUKey: `{"moved":"v","gone":"x"}`,
					},
				},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(n.DeepCopy()).Build()
			Expect(cl.Get(ctx, client.ObjectKey{Name: "moving"}, n)).To(Succeed())

			Expect(UpdateLabelsAndAnnotationsToNode(ctx, cl, n, nil, nil, map[string]string{"moved": "v"}, nil)).To(Succeed())

			updated := &corev1.Node{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: "moving"}, updated)).To(Succeed())
			Expect(updated.Labels).To(Equal(map[string]string{"moved": "v"}))
			Expect(updated.Annotations[LastAppliedLabelsOnDPUKey]).To(Equal(`{}`))
		})
	})

	Context("ApplyDisruptiveLabelsToNode", func() {
		It("applies labels and records them under its own last-applied key", func() {
			ctx := context.Background()
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-1", ResourceVersion: "1"}}
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(node.DeepCopy()).Build()
			n := &corev1.Node{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: "worker-1"}, n)).To(Succeed())

			Expect(ApplyDisruptiveLabelsToNode(ctx, cl, n, map[string]string{"disruptive": "v"}, nil)).To(Succeed())

			updated := &corev1.Node{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: "worker-1"}, updated)).To(Succeed())
			Expect(updated.Labels).To(HaveKeyWithValue("disruptive", "v"))
			Expect(updated.Annotations[LastAppliedDisruptiveLabelsOnDPUKey]).To(Equal(`{"disruptive":"v"}`))
			Expect(updated.Annotations).NotTo(HaveKey(LastAppliedLabelsOnDPUKey))
			Expect(updated.Annotations).NotTo(HaveKey(LastAppliedAnnotationsOnDPUKey))
		})

		It("leaves labels and annotations managed by UpdateLabelsAndAnnotationsToNode untouched", func() {
			ctx := context.Background()
			n := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "worker-1",
					ResourceVersion: "1",
					Labels:          map[string]string{"role": "dpu", "gone": "x"},
					Annotations: map[string]string{
						"custom":                            "v",
						LastAppliedLabelsOnDPUKey:           `{"role":"dpu"}`,
						LastAppliedAnnotationsOnDPUKey:      `{"custom":"v"}`,
						LastAppliedDisruptiveLabelsOnDPUKey: `{"gone":"x"}`,
					},
				},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(n.DeepCopy()).Build()
			Expect(cl.Get(ctx, client.ObjectKey{Name: "worker-1"}, n)).To(Succeed())

			Expect(ApplyDisruptiveLabelsToNode(ctx, cl, n, map[string]string{"new": "y"}, nil)).To(Succeed())

			updated := &corev1.Node{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: "worker-1"}, updated)).To(Succeed())
			Expect(updated.Labels).To(Equal(map[string]string{"role": "dpu", "new": "y"}))
			Expect(updated.Annotations["custom"]).To(Equal("v"))
			Expect(updated.Annotations[LastAppliedLabelsOnDPUKey]).To(Equal(`{"role":"dpu"}`))
			Expect(updated.Annotations[LastAppliedAnnotationsOnDPUKey]).To(Equal(`{"custom":"v"}`))
			Expect(updated.Annotations[LastAppliedDisruptiveLabelsOnDPUKey]).To(Equal(`{"new":"y"}`))
		})

		It("removes every previously applied label when given nil", func() {
			ctx := context.Background()
			n := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "worker-1",
					ResourceVersion: "1",
					Labels:          map[string]string{"gone": "x"},
					Annotations:     map[string]string{LastAppliedDisruptiveLabelsOnDPUKey: `{"gone":"x"}`},
				},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(n.DeepCopy()).Build()
			Expect(cl.Get(ctx, client.ObjectKey{Name: "worker-1"}, n)).To(Succeed())

			Expect(ApplyDisruptiveLabelsToNode(ctx, cl, n, nil, nil)).To(Succeed())

			updated := &corev1.Node{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: "worker-1"}, updated)).To(Succeed())
			Expect(updated.Labels).NotTo(HaveKey("gone"))
			Expect(updated.Annotations[LastAppliedDisruptiveLabelsOnDPUKey]).To(Equal(`{}`))
		})

		It("keeps a previously applied label that moved to the regular node labels", func() {
			ctx := context.Background()
			// "moved" was a disruptive label and has just been written as a regular label by
			// UpdateLabelsAndAnnotationsToNode, which also recorded it under LastAppliedLabelsOnDPUKey.
			n := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "worker-1",
					ResourceVersion: "1",
					Labels:          map[string]string{"moved": "v", "gone": "x"},
					Annotations: map[string]string{
						LastAppliedLabelsOnDPUKey:           `{"moved":"v"}`,
						LastAppliedDisruptiveLabelsOnDPUKey: `{"moved":"v","gone":"x"}`,
					},
				},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(n.DeepCopy()).Build()
			Expect(cl.Get(ctx, client.ObjectKey{Name: "worker-1"}, n)).To(Succeed())

			Expect(ApplyDisruptiveLabelsToNode(ctx, cl, n, nil, map[string]string{"moved": "v"})).To(Succeed())

			updated := &corev1.Node{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: "worker-1"}, updated)).To(Succeed())
			Expect(updated.Labels).To(HaveKeyWithValue("moved", "v"))
			Expect(updated.Labels).NotTo(HaveKey("gone"))
			Expect(updated.Annotations[LastAppliedDisruptiveLabelsOnDPUKey]).To(Equal(`{}`))
			Expect(updated.Annotations[LastAppliedLabelsOnDPUKey]).To(Equal(`{"moved":"v"}`))
		})

		It("returns error when existing last-applied JSON is invalid", func() {
			ctx := context.Background()
			n := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "bad",
					ResourceVersion: "1",
					Annotations:     map[string]string{LastAppliedDisruptiveLabelsOnDPUKey: `not-json`},
				},
			}
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(n.DeepCopy()).Build()
			Expect(cl.Get(ctx, client.ObjectKey{Name: "bad"}, n)).To(Succeed())
			Expect(ApplyDisruptiveLabelsToNode(ctx, cl, n, map[string]string{"a": "1"}, nil)).To(HaveOccurred())
		})
	})

	Context("ApplyDisruptiveAnnotationsToNode", func() {
		It("applies annotations and records them under its own last-applied key", func() {
			ctx := context.Background()
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-1", ResourceVersion: "1"}}
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(node.DeepCopy()).Build()
			n := &corev1.Node{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: "worker-1"}, n)).To(Succeed())

			Expect(ApplyDisruptiveAnnotationsToNode(ctx, cl, n, map[string]string{"d": "v"}, nil)).To(Succeed())

			updated := &corev1.Node{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: "worker-1"}, updated)).To(Succeed())
			Expect(updated.Annotations).To(HaveKeyWithValue("d", "v"))
			Expect(updated.Annotations[LastAppliedDisruptiveAnnotationsOnDPUKey]).To(Equal(`{"d":"v"}`))
			Expect(updated.Annotations).NotTo(HaveKey(LastAppliedAnnotationsOnDPUKey))
		})
	})

	Context("HandOverMovedKeys", func() {
		handOver := func(n *corev1.Node, labels, annotations, disruptiveLabels, disruptiveAnnotations map[string]string) *corev1.Node {
			ctx := context.Background()
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(n.DeepCopy()).Build()
			Expect(cl.Get(ctx, client.ObjectKey{Name: n.Name}, n)).To(Succeed())
			Expect(HandOverMovedKeys(ctx, cl, n, labels, annotations, disruptiveLabels, disruptiveAnnotations)).To(Succeed())
			updated := &corev1.Node{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: n.Name}, updated)).To(Succeed())
			return updated
		}

		It("hands a label moved from the disruptive to the immediate labels over to the immediate record", func() {
			n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name:   "worker-1",
				Labels: map[string]string{"moved": "v", "gone": "x"},
				Annotations: map[string]string{
					LastAppliedDisruptiveLabelsOnDPUKey: `{"gone":"x","moved":"v"}`,
				},
			}}
			labels := map[string]string{"moved": "v"}

			updated := handOver(n, labels, nil, nil, nil)
			Expect(updated.Labels).To(Equal(map[string]string{"moved": "v", "gone": "x"}))
			Expect(updated.Annotations[LastAppliedLabelsOnDPUKey]).To(Equal(`{"moved":"v"}`))
			Expect(updated.Annotations[LastAppliedDisruptiveLabelsOnDPUKey]).To(Equal(`{"gone":"x"}`))

			By("removing the label from the immediate labels, which removes it without Node Effect")
			need, err := NeedUpdateLabelsAndAnnotationsOnNodeInDPUCluster(updated, nil, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeTrue())
		})

		It("does not trigger Node Effect when a label handed over to the immediate labels is removed", func() {
			n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name:        "worker-1",
				Labels:      map[string]string{"moved": "v"},
				Annotations: map[string]string{LastAppliedDisruptiveLabelsOnDPUKey: `{"moved":"v"}`},
			}}

			updated := handOver(n, map[string]string{"moved": "v"}, nil, nil, nil)
			need, err := NeedUpdateDisruptiveLabelsOnNodeInDPUCluster(updated, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeFalse())
		})

		It("hands a label moved from the immediate to the disruptive labels over to the disruptive record", func() {
			n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name:        "worker-1",
				Labels:      map[string]string{"moved": "v", "role": "dpu"},
				Annotations: map[string]string{LastAppliedLabelsOnDPUKey: `{"moved":"v","role":"dpu"}`},
			}}
			labels := map[string]string{"role": "dpu"}
			disruptiveLabels := map[string]string{"moved": "v"}

			updated := handOver(n, labels, nil, disruptiveLabels, nil)
			Expect(updated.Labels).To(Equal(map[string]string{"moved": "v", "role": "dpu"}))
			Expect(updated.Annotations[LastAppliedLabelsOnDPUKey]).To(Equal(`{"role":"dpu"}`))
			Expect(updated.Annotations[LastAppliedDisruptiveLabelsOnDPUKey]).To(Equal(`{"moved":"v"}`))

			By("removing the label from the disruptive labels, which needs Node Effect and no immediate removal")
			need, err := NeedUpdateDisruptiveLabelsOnNodeInDPUCluster(updated, nil, labels)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeTrue())
			need, err = NeedUpdateLabelsAndAnnotationsOnNodeInDPUCluster(updated, labels, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeFalse())
		})

		It("transfers the old record entry when a key moves with a new value, so removing it before apply still deletes it", func() {
			n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name:        "worker-1",
				Labels:      map[string]string{"moved": "old"},
				Annotations: map[string]string{LastAppliedLabelsOnDPUKey: `{"moved":"old"}`},
			}}

			updated := handOver(n, nil, nil, map[string]string{"moved": "new"}, nil)
			Expect(updated.Labels).To(Equal(map[string]string{"moved": "old"}))
			Expect(updated.Annotations[LastAppliedLabelsOnDPUKey]).To(Equal(`{}`))
			Expect(updated.Annotations[LastAppliedDisruptiveLabelsOnDPUKey]).To(Equal(`{"moved":"old"}`))

			By("still triggering Node Effect because the live value differs from the desired value")
			need, err := NeedUpdateDisruptiveLabelsOnNodeInDPUCluster(updated, map[string]string{"moved": "new"}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeTrue())

			By("detecting removal if the key is removed before ClusterConfig applies the new value")
			need, err = NeedUpdateDisruptiveLabelsOnNodeInDPUCluster(updated, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeTrue())
		})

		It("records newly managed keys that already match the node so a later removal deletes them", func() {
			n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name:        "worker-1",
				Labels:      map[string]string{"imm": "1", "dis": "2"},
				Annotations: map[string]string{"imm-a": "a", "dis-a": "b"},
			}}

			updated := handOver(n, map[string]string{"imm": "1"}, map[string]string{"imm-a": "a"}, map[string]string{"dis": "2"}, map[string]string{"dis-a": "b"})
			Expect(updated.Annotations[LastAppliedLabelsOnDPUKey]).To(Equal(`{"imm":"1"}`))
			Expect(updated.Annotations[LastAppliedAnnotationsOnDPUKey]).To(Equal(`{"imm-a":"a"}`))
			Expect(updated.Annotations[LastAppliedDisruptiveLabelsOnDPUKey]).To(Equal(`{"dis":"2"}`))
			Expect(updated.Annotations[LastAppliedDisruptiveAnnotationsOnDPUKey]).To(Equal(`{"dis-a":"b"}`))

			By("not triggering Node Effect while desired matches live")
			need, err := NeedUpdateDisruptiveLabelsOnNodeInDPUCluster(updated, map[string]string{"dis": "2"}, map[string]string{"imm": "1"})
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeFalse())

			By("detecting later removal of both immediate and disruptive keys")
			need, err = NeedUpdateLabelsAndAnnotationsOnNodeInDPUCluster(updated, nil, nil, map[string]string{"dis": "2"}, map[string]string{"dis-a": "b"})
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeTrue())
			need, err = NeedUpdateDisruptiveLabelsOnNodeInDPUCluster(updated, nil, map[string]string{"imm": "1"})
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeTrue())
		})

		It("hands a moved annotation over to the record of its new map", func() {
			n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "worker-1",
				Annotations: map[string]string{
					"moved":                        "v",
					LastAppliedAnnotationsOnDPUKey: `{"moved":"v"}`,
				},
			}}

			updated := handOver(n, nil, nil, nil, map[string]string{"moved": "v"})
			Expect(updated.Annotations).To(HaveKeyWithValue("moved", "v"))
			Expect(updated.Annotations[LastAppliedAnnotationsOnDPUKey]).To(Equal(`{}`))
			Expect(updated.Annotations[LastAppliedDisruptiveAnnotationsOnDPUKey]).To(Equal(`{"moved":"v"}`))
		})

		It("does not patch the node when no key moved", func() {
			n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name:   "worker-1",
				Labels: map[string]string{"role": "dpu", "d": "1"},
				Annotations: map[string]string{
					LastAppliedLabelsOnDPUKey:           `{"role":"dpu"}`,
					LastAppliedDisruptiveLabelsOnDPUKey: `{"d":"1"}`,
				},
			}}
			ctx := context.Background()
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(n.DeepCopy()).Build()
			Expect(cl.Get(ctx, client.ObjectKey{Name: n.Name}, n)).To(Succeed())
			resourceVersion := n.ResourceVersion

			Expect(HandOverMovedKeys(ctx, cl, n, map[string]string{"role": "dpu"}, nil, map[string]string{"d": "1"}, nil)).To(Succeed())

			updated := &corev1.Node{}
			Expect(cl.Get(ctx, client.ObjectKey{Name: n.Name}, updated)).To(Succeed())
			Expect(updated.ResourceVersion).To(Equal(resourceVersion))
		})

		It("returns error when a last-applied record is invalid JSON", func() {
			ctx := context.Background()
			n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name:        "bad",
				Annotations: map[string]string{LastAppliedDisruptiveLabelsOnDPUKey: `not-json`},
			}}
			cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(n.DeepCopy()).Build()
			Expect(cl.Get(ctx, client.ObjectKey{Name: n.Name}, n)).To(Succeed())
			Expect(HandOverMovedKeys(ctx, cl, n, nil, nil, nil, nil)).To(HaveOccurred())
		})
	})

	Context("NeedUpdateDisruptiveLabelsOnNodeInDPUCluster", func() {
		nodeWith := func(labels, annotations map[string]string) *corev1.Node {
			return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: annotations}}
		}

		It("returns false when the live label and the record match the desired value", func() {
			n := nodeWith(map[string]string{"a": "1"}, map[string]string{LastAppliedDisruptiveLabelsOnDPUKey: `{"a":"1"}`})
			need, err := NeedUpdateDisruptiveLabelsOnNodeInDPUCluster(n, map[string]string{"a": "1"}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeFalse())
		})

		It("returns true when the live label differs from the desired value", func() {
			n := nodeWith(map[string]string{"a": "2"}, map[string]string{LastAppliedDisruptiveLabelsOnDPUKey: `{"a":"1"}`})
			need, err := NeedUpdateDisruptiveLabelsOnNodeInDPUCluster(n, map[string]string{"a": "1"}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeTrue())
		})

		It("returns false for a migrated label already on the node with the desired value and no record", func() {
			n := nodeWith(map[string]string{"a": "1"}, nil)
			need, err := NeedUpdateDisruptiveLabelsOnNodeInDPUCluster(n, map[string]string{"a": "1"}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeFalse())
		})

		It("returns true when a recorded key is in neither map", func() {
			n := nodeWith(map[string]string{"gone": "x"}, map[string]string{LastAppliedDisruptiveLabelsOnDPUKey: `{"gone":"x"}`})
			need, err := NeedUpdateDisruptiveLabelsOnNodeInDPUCluster(n, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeTrue())
		})

		It("returns false when a recorded key moved to the regular labels with the same value", func() {
			n := nodeWith(map[string]string{"moved": "v"}, map[string]string{LastAppliedDisruptiveLabelsOnDPUKey: `{"moved":"v"}`})
			need, err := NeedUpdateDisruptiveLabelsOnNodeInDPUCluster(n, nil, map[string]string{"moved": "v"})
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeFalse())
		})

		It("returns error when last-applied JSON is invalid", func() {
			n := nodeWith(nil, map[string]string{LastAppliedDisruptiveLabelsOnDPUKey: `{`})
			_, err := NeedUpdateDisruptiveLabelsOnNodeInDPUCluster(n, nil, nil)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("NeedUpdateDisruptiveAnnotationsOnNodeInDPUCluster", func() {
		It("returns true when the live annotation differs from the desired value", func() {
			n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"p": "q"}}}
			need, err := NeedUpdateDisruptiveAnnotationsOnNodeInDPUCluster(n, map[string]string{"p": "r"}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeTrue())
		})

		It("returns false when the live annotation matches the desired value", func() {
			n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"p": "q"}}}
			need, err := NeedUpdateDisruptiveAnnotationsOnNodeInDPUCluster(n, map[string]string{"p": "q"}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(need).To(BeFalse())
		})
	})

	Context("ShouldSkipHWProvisioning", func() {
		var (
			ctx    context.Context
			scheme *runtime.Scheme
		)

		BeforeEach(func() {
			ctx = context.Background()
			scheme = runtime.NewScheme()
			Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
		})

		It("should return true when label is set to true", func() {
			device := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-device",
					Namespace: "default",
					Labels: map[string]string{
						provisioningv1.DPUDeviceLabelSkipHWProvisioning: "true",
					},
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device).Build()
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dpu", Namespace: "default"},
				Spec:       provisioningv1.DPUSpec{DPUDeviceName: "test-device"},
			}

			skip, err := ShouldSkipHWProvisioning(ctx, c, dpu)
			Expect(err).NotTo(HaveOccurred())
			Expect(skip).To(BeTrue())
		})

		It("should return false when label is not set", func() {
			device := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-device",
					Namespace: "default",
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device).Build()
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dpu", Namespace: "default"},
				Spec:       provisioningv1.DPUSpec{DPUDeviceName: "test-device"},
			}

			skip, err := ShouldSkipHWProvisioning(ctx, c, dpu)
			Expect(err).NotTo(HaveOccurred())
			Expect(skip).To(BeFalse())
		})

		It("should return false when label is set to a non-true value", func() {
			device := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-device",
					Namespace: "default",
					Labels: map[string]string{
						provisioningv1.DPUDeviceLabelSkipHWProvisioning: "false",
					},
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device).Build()
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dpu", Namespace: "default"},
				Spec:       provisioningv1.DPUSpec{DPUDeviceName: "test-device"},
			}

			skip, err := ShouldSkipHWProvisioning(ctx, c, dpu)
			Expect(err).NotTo(HaveOccurred())
			Expect(skip).To(BeFalse())
		})

		It("should return error when DPUDevice is not found", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).Build()
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dpu", Namespace: "default"},
				Spec:       provisioningv1.DPUSpec{DPUDeviceName: "missing-device"},
			}

			skip, err := ShouldSkipHWProvisioning(ctx, c, dpu)
			Expect(err).To(HaveOccurred())
			Expect(skip).To(BeFalse())
		})

		It("should return error when client is nil", func() {
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dpu", Namespace: "default"},
				Spec:       provisioningv1.DPUSpec{DPUDeviceName: "test-device"},
			}

			skip, err := ShouldSkipHWProvisioning(ctx, nil, dpu)
			Expect(err).To(HaveOccurred())
			Expect(skip).To(BeFalse())
		})
	})
})

var _ = Describe("GetBFBRegistryAddressWithPort", func() {
	const ns = "dpf-provisioning"

	newClientWithService := func(nodePort int32) client.Client {
		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: bfbregistry.PodName, Namespace: ns},
			Spec: corev1.ServiceSpec{
				Type:  corev1.ServiceTypeNodePort,
				Ports: []corev1.ServicePort{{Name: "https", Port: 8443, NodePort: nodePort}},
			},
		}
		return fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(svc).Build()
	}

	It("appends the NodePort and preserves a scheme-less host", func() {
		c := newClientWithService(30443)
		addr, err := GetBFBRegistryAddressWithPort(context.Background(), c, ns, "bfb-registry")
		Expect(err).NotTo(HaveOccurred())
		Expect(addr).To(Equal("bfb-registry:30443"))
	})

	It("preserves an explicit https scheme", func() {
		c := newClientWithService(30443)
		addr, err := GetBFBRegistryAddressWithPort(context.Background(), c, ns, "https://bfb-registry")
		Expect(err).NotTo(HaveOccurred())
		Expect(addr).To(Equal("https://bfb-registry:30443"))
	})

	It("appends the NodePort to a bracketed IPv6 host", func() {
		c := newClientWithService(30443)
		addr, err := GetBFBRegistryAddressWithPort(context.Background(), c, ns, "https://[fd00:10:110::10]")
		Expect(err).NotTo(HaveOccurred())
		Expect(addr).To(Equal("https://[fd00:10:110::10]:30443"))
	})

	It("returns an error for an IPv6 host without brackets", func() {
		c := newClientWithService(30443)
		_, err := GetBFBRegistryAddressWithPort(context.Background(), c, ns, "https://fd00:10:110::10")
		Expect(err).To(HaveOccurred())
	})

	It("returns an error when the base address is empty", func() {
		c := newClientWithService(30443)
		_, err := GetBFBRegistryAddressWithPort(context.Background(), c, ns, "")
		Expect(err).To(HaveOccurred())
	})

	It("returns an error when the base address already contains a port", func() {
		c := newClientWithService(30443)
		_, err := GetBFBRegistryAddressWithPort(context.Background(), c, ns, "bfb-registry:8443")
		Expect(err).To(HaveOccurred())
	})

	It("returns an error when the Service has no NodePort allocated", func() {
		c := newClientWithService(0)
		_, err := GetBFBRegistryAddressWithPort(context.Background(), c, ns, "bfb-registry")
		Expect(err).To(HaveOccurred())
	})

	It("returns an error when the Service does not exist", func() {
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
		_, err := GetBFBRegistryAddressWithPort(context.Background(), c, ns, "bfb-registry")
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("DPUClockSkewMessage", func() {
	hostTime := time.Date(2026, 8, 17, 10, 24, 37, 0, time.UTC)

	var message = func(dpuTime time.Time) string {
		return DPUClockSkewMessage(&provisioningv1.AgentStatus{Clock: &provisioningv1.ClockStatus{
			DPUTime:  metav1.NewTime(dpuTime),
			HostTime: metav1.NewTime(hostTime),
		}})
	}

	It("says nothing when the DPU is within tolerance", func() {
		Expect(message(hostTime.Add(30 * time.Second))).To(BeEmpty())
	})

	It("treats a skew exactly at the threshold as synchronized", func() {
		Expect(message(hostTime.Add(-MaxDPUClockSkew))).To(BeEmpty())
	})

	It("says nothing when no clock was reported", func() {
		Expect(DPUClockSkewMessage(nil)).To(BeEmpty())
		Expect(DPUClockSkewMessage(&provisioningv1.AgentStatus{})).To(BeEmpty())
	})

	It("reports the delta and both clocks when the DPU is behind", func() {
		msg := message(hostTime.Add(-(3*time.Hour + 56*time.Minute + 28*time.Second)))

		Expect(msg).To(ContainSubstring("3h56m28s behind"))
		Expect(msg).To(ContainSubstring("DPU 2026-08-17T06:28:09Z"))
		Expect(msg).To(ContainSubstring("host 2026-08-17T10:24:37Z"))
	})

	It("reports the direction when the DPU is ahead", func() {
		Expect(message(hostTime.Add(2 * time.Hour))).To(ContainSubstring("2h0m0s ahead of"))
	})
})

var _ = Describe("ConfirmDPUCondition", func() {
	prepared := time.Date(2026, 7, 4, 17, 18, 48, 0, time.UTC)

	statusWith := func(status metav1.ConditionStatus) *provisioningv1.DPUStatus {
		return &provisioningv1.DPUStatus{Conditions: []metav1.Condition{{
			Type:               provisioningv1.DPUCondBFBPrepared.String(),
			Status:             status,
			Reason:             "FailedToEnsureRBAC",
			Message:            "failed to ensure DPU agent RBAC",
			LastTransitionTime: metav1.NewTime(prepared),
		}}}
	}

	It("flips a stale False to True and drops its reason and message", func() {
		status := statusWith(metav1.ConditionFalse)

		ConfirmDPUCondition(status, provisioningv1.DPUCondBFBPrepared)

		_, condition := GetDPUCondition(status, provisioningv1.DPUCondBFBPrepared.String())
		Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		Expect(condition.Reason).To(Equal(provisioningv1.DPUCondBFBPrepared.String()))
		Expect(condition.Message).To(BeEmpty())
	})

	It("keeps LastTransitionTime so step timeouts still measure from it", func() {
		status := statusWith(metav1.ConditionFalse)

		ConfirmDPUCondition(status, provisioningv1.DPUCondBFBPrepared)

		_, condition := GetDPUCondition(status, provisioningv1.DPUCondBFBPrepared.String())
		Expect(condition.LastTransitionTime.Time).To(Equal(prepared))
	})

	It("leaves an already True condition untouched", func() {
		status := statusWith(metav1.ConditionTrue)

		ConfirmDPUCondition(status, provisioningv1.DPUCondBFBPrepared)

		_, condition := GetDPUCondition(status, provisioningv1.DPUCondBFBPrepared.String())
		Expect(condition.Reason).To(Equal("FailedToEnsureRBAC"))
	})

	It("does not add a condition that was never reported", func() {
		status := &provisioningv1.DPUStatus{}

		ConfirmDPUCondition(status, provisioningv1.DPUCondBFBPrepared)

		Expect(status.Conditions).To(BeEmpty())
	})
})

var _ = Describe("SetDPUCondition message length", func() {
	condType := provisioningv1.DPUCondBFBPrepared.String()

	It("keeps a message within the limit unchanged", func() {
		status := &provisioningv1.DPUStatus{}
		msg := strings.Repeat("x", maxDPUConditionMessageLen)

		SetDPUCondition(status, NewCondition(condType, errors.New(msg), "", ""))

		_, condition := GetDPUCondition(status, condType)
		Expect(condition.Message).To(Equal(msg))
	})

	It("truncates a longer message to the limit, keeping its start and its end", func() {
		status := &provisioningv1.DPUStatus{}
		msg := "failed to fetch: " + strings.Repeat("x", 100*maxDPUConditionMessageLen) + ": fatal: denied"

		SetDPUCondition(status, NewCondition(condType, errors.New(msg), "", ""))

		_, condition := GetDPUCondition(status, condType)
		Expect(condition.Message).To(HaveLen(maxDPUConditionMessageLen))
		Expect(condition.Message).To(HavePrefix("failed to fetch: "))
		Expect(condition.Message).To(HaveSuffix(": fatal: denied"))
		Expect(condition.Message).To(ContainSubstring("x…x"))
	})

	// With two-byte characters, one of the two layouts puts the start cut and the other the end cut
	// inside a character.
	DescribeTable("does not split a multi-byte character",
		func(prefix string) {
			status := &provisioningv1.DPUStatus{}
			msg := prefix + strings.Repeat("é", maxDPUConditionMessageLen)

			SetDPUCondition(status, NewCondition(condType, errors.New(msg), "", ""))

			_, condition := GetDPUCondition(status, condType)
			Expect(len(condition.Message)).To(BeNumerically("<=", maxDPUConditionMessageLen))
			Expect(utf8.ValidString(condition.Message)).To(BeTrue())
		},
		Entry("characters start at even offsets", ""),
		Entry("characters start at odd offsets", "x"),
	)

	It("replaces invalid UTF-8 as JSON encoding does", func() {
		status := &provisioningv1.DPUStatus{}
		msg := "bad \xff\xfe bytes"

		SetDPUCondition(status, NewCondition(condType, errors.New(msg), "", ""))

		_, condition := GetDPUCondition(status, condType)
		Expect(condition.Message).To(Equal("bad \uFFFD\uFFFD bytes"))
		raw, err := json.Marshal(condition)
		Expect(err).NotTo(HaveOccurred())
		var roundTripped metav1.Condition
		Expect(json.Unmarshal(raw, &roundTripped)).To(Succeed())
		Expect(roundTripped.Message).To(Equal(condition.Message))
	})

	It("reports no change when the same long message is set again", func() {
		status := &provisioningv1.DPUStatus{}
		msg := strings.Repeat("x", 2*maxDPUConditionMessageLen)
		SetDPUCondition(status, NewCondition(condType, errors.New(msg), "", ""))

		Expect(SetDPUCondition(status, NewCondition(condType, errors.New(msg), "", ""))).To(BeFalse())
	})
})

var _ = Describe("AddLabelsToObject", func() {
	const traceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

	BeforeEach(func() {
		DeferCleanup(tracing.EnableForTest())
	})

	DescribeTable("stamps the writer's trace only when a label changes",
		func(nodeLabels map[string]string, wantTraceparent string) {
			k8sClient := fake.NewClientBuilder().WithObjects(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", Labels: nodeLabels}}).Build()
			node := &corev1.Node{}
			Expect(k8sClient.Get(context.Background(), client.ObjectKey{Name: "node"}, node)).To(Succeed())
			writer := &provisioningv1.DPUNodeMaintenance{ObjectMeta: metav1.ObjectMeta{
				Name:        "maintenance",
				UID:         "maintenance-uid",
				Annotations: map[string]string{tracing.TraceParentAnnotation: traceparent},
			}}
			ctx, endSpan := tracing.ReconcileSpan(context.Background(), "dpunodemaintenance", writer)
			endSpan(nil)

			Expect(AddLabelsToObject(ctx, k8sClient, node, map[string]string{"maintenance": "true"})).To(Succeed())

			got := &corev1.Node{}
			Expect(k8sClient.Get(context.Background(), client.ObjectKey{Name: "node"}, got)).To(Succeed())
			Expect(got.Labels).To(HaveKeyWithValue("maintenance", "true"))
			Expect(got.Annotations[tracing.GeneratedTraceParentAnnotation]).To(Equal(wantTraceparent))
		},
		Entry("label added", nil, traceparent),
		Entry("label already set", map[string]string{"maintenance": "true"}, ""),
	)
})

// TestGetClientsetEndpoint keeps readiness on the external join endpoint.
func TestGetClientsetEndpoint(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/version" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"major":"1","minor":"33","gitVersion":"v1.33.0"}`))
	}))
	t.Cleanup(server.Close)
	for _, tt := range []struct {
		name              string
		service, internal bool
	}{
		{name: "readiness without a Service"},
		{name: "readiness with a Service", service: true},
		{name: "management cleanup opts into the Service", service: true, internal: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			s := runtime.NewScheme()
			g.Expect(corev1.AddToScheme(s)).To(Succeed())
			cluster := testutils.GetTestDPUCluster("management", "tenant")
			secret, err := testutils.GetFakeKamajiClusterSecretFromEnvtest(cluster, &rest.Config{
				Host:            server.URL,
				TLSClientConfig: rest.TLSClientConfig{CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})},
			})
			g.Expect(err).NotTo(HaveOccurred())
			objects := []client.Object{secret}
			if tt.service {
				objects = append(objects, &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace},
					Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "kube-apiserver", Protocol: corev1.ProtocolTCP, Port: 6443}}},
				})
			}
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(objects...).Build()
			var opts []dpucluster.ClientOption
			want := server.URL
			if tt.internal {
				opts = append(opts, dpucluster.ClientOptionInClusterEndpoint{Enabled: true})
				want = "https://tenant.management.svc:6443"
			}
			cs, _, err := GetClientset(t.Context(), c, &cluster, opts...)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cs.CoreV1().RESTClient().Get().URL().Scheme + "://" + cs.CoreV1().RESTClient().Get().URL().Host).To(Equal(want))
			if !tt.internal {
				version, err := cs.ServerVersion()
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(version.GitVersion).To(Equal("v1.33.0"))
			}
		})
	}
}

var _ = Describe("EffectiveClusterMetadata", func() {
	type effectiveMetadataCase struct {
		applyOnChange  *bool
		disruptiveLbls map[string]string
		disruptiveAnns map[string]string
		wantImmLabels  map[string]string
		wantImmAnn     map[string]string
		wantDisLabels  map[string]string
		wantDisAnn     map[string]string
	}

	cluster := map[string]string{"cluster": "label"}
	clusterAnn := map[string]string{"cluster": "ann"}
	disruptive := map[string]string{"disruptive": "label"}
	disruptiveAnn := map[string]string{"disruptive": "ann"}

	DescribeTable("returns the immediate and disruptive maps",
		func(tt effectiveMetadataCase) {
			dpu := &provisioningv1.DPU{}
			dpu.Spec.Cluster.NodeLabels = cluster
			dpu.Spec.Cluster.NodeAnnotations = clusterAnn
			dpu.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange = tt.applyOnChange //nolint:staticcheck
			dpu.Spec.NodeEffect.UpgradePolicy.NodeLabels = tt.disruptiveLbls
			dpu.Spec.NodeEffect.UpgradePolicy.NodeAnnotations = tt.disruptiveAnns

			immLabels, immAnn, disLabels, disAnn := EffectiveClusterMetadata(dpu)
			Expect(immLabels).To(Equal(tt.wantImmLabels), "immediate labels")
			Expect(immAnn).To(Equal(tt.wantImmAnn), "immediate annotations")
			Expect(disLabels).To(Equal(tt.wantDisLabels), "disruptive labels")
			Expect(disAnn).To(Equal(tt.wantDisAnn), "disruptive annotations")
		},
		Entry("new model: cluster metadata is immediate", effectiveMetadataCase{
			wantImmLabels: cluster,
			wantImmAnn:    clusterAnn,
		}),
		Entry("new model: disruptive fields are used as set", effectiveMetadataCase{
			disruptiveLbls: disruptive,
			disruptiveAnns: disruptiveAnn,
			wantImmLabels:  cluster,
			wantImmAnn:     clusterAnn,
			wantDisLabels:  disruptive,
			wantDisAnn:     disruptiveAnn,
		}),
		Entry("legacy DPU without disruptive fields: cluster metadata is disruptive", effectiveMetadataCase{
			applyOnChange: ptr.To(true),
			wantDisLabels: cluster,
			wantDisAnn:    clusterAnn,
		}),
		Entry("legacy flag ignored once the DPU sets disruptive labels", effectiveMetadataCase{
			applyOnChange:  ptr.To(true),
			disruptiveLbls: disruptive,
			wantImmLabels:  cluster,
			wantImmAnn:     clusterAnn,
			wantDisLabels:  disruptive,
		}),
		Entry("legacy flag ignored once the DPU sets disruptive annotations", effectiveMetadataCase{
			applyOnChange:  ptr.To(true),
			disruptiveAnns: disruptiveAnn,
			wantImmLabels:  cluster,
			wantImmAnn:     clusterAnn,
			wantDisAnn:     disruptiveAnn,
		}),
	)
})

var _ = Describe("HandOverLegacyImmediateRecords", func() {
	It("keeps a label removed from the spec on the node until Node Effect runs", func() {
		ctx := context.Background()
		dpu := &provisioningv1.DPU{}
		dpu.Spec.Cluster.NodeLabels = map[string]string{"a": "1"}           // "b" was removed from the spec
		dpu.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange = ptr.To(true) //nolint:staticcheck

		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:        "n",
			Labels:      map[string]string{"a": "1", "b": "2"},
			Annotations: map[string]string{LastAppliedLabelsOnDPUKey: `{"a":"1","b":"2"}`},
		}}
		cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(node.DeepCopy()).Build()

		Expect(IsLegacyClusterMetadata(dpu)).To(BeTrue())
		Expect(HandOverLegacyImmediateRecords(ctx, cl, node)).To(Succeed())
		immLabels, immAnn, disLabels, disAnn := EffectiveClusterMetadata(dpu)
		Expect(HandOverMovedKeys(ctx, cl, node, immLabels, immAnn, disLabels, disAnn)).To(Succeed())

		// The immediate path must not remove b.
		needImmediate, err := NeedUpdateLabelsAndAnnotationsOnNodeInDPUCluster(node, immLabels, immAnn, disLabels, disAnn)
		Expect(err).NotTo(HaveOccurred())
		if needImmediate {
			Expect(UpdateLabelsAndAnnotationsToNode(ctx, cl, node, immLabels, immAnn, disLabels, disAnn)).To(Succeed())
		}
		got := &corev1.Node{}
		Expect(cl.Get(ctx, client.ObjectKey{Name: "n"}, got)).To(Succeed())
		Expect(got.Labels).To(HaveKey("b"), "label b must not be removed without Node Effect")

		// The disruptive path must report the removal, so Node Effect runs.
		needDisruptive, err := NeedUpdateDisruptiveLabelsOnNodeInDPUCluster(got, disLabels, immLabels)
		Expect(err).NotTo(HaveOccurred())
		Expect(needDisruptive).To(BeTrue(), "removal of label b must be detected on the disruptive path")
	})

	It("keeps the disruptive value of a key already recorded as disruptive", func() {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name: "n",
			Annotations: map[string]string{
				LastAppliedLabelsOnDPUKey:           `{"a":"old","b":"2"}`,
				LastAppliedDisruptiveLabelsOnDPUKey: `{"a":"new"}`,
			},
		}}
		cl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(node.DeepCopy()).Build()

		Expect(HandOverLegacyImmediateRecords(context.Background(), cl, node)).To(Succeed())

		disruptive, err := lastAppliedFromAnnotations(node.Annotations, LastAppliedDisruptiveLabelsOnDPUKey)
		Expect(err).NotTo(HaveOccurred())
		Expect(disruptive).To(Equal(map[string]string{"a": "new", "b": "2"}))

		immediate, err := lastAppliedFromAnnotations(node.Annotations, LastAppliedLabelsOnDPUKey)
		Expect(err).NotTo(HaveOccurred())
		Expect(immediate).To(BeEmpty())
	})
})
