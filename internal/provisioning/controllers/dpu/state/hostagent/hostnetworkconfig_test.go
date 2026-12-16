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

package hostagent

import (
	"context"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("SetupNetwork", func() {
	var (
		ctx     context.Context
		ctrlCtx *dutil.ControllerContext
	)

	BeforeEach(func() {
		ctx = context.Background()
		scheme := runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
		dpuNode := &provisioningv1.DPUNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-node",
				Namespace: "default",
			},
			Spec: provisioningv1.DPUNodeSpec{
				NodeRebootMethod: &provisioningv1.NodeRebootMethod{
					HostAgent: &provisioningv1.HostAgent{},
				},
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpuNode).Build()
		ctrlCtx = &dutil.ControllerContext{
			Client: fakeClient,
		}
	})

	It("should advance to DPUClusterConfig when HostNetworkReady is True", func() {
		dpu := &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-dpu",
				Namespace: "default",
			},
			Spec: provisioningv1.DPUSpec{
				DPUNodeName: "test-node",
			},
			Status: provisioningv1.DPUStatus{
				Phase: provisioningv1.DPUHostNetworkConfiguration,
				Conditions: []metav1.Condition{
					{
						Type:   string(provisioningv1.DPUCondHostNetworkReady),
						Status: metav1.ConditionTrue,
					},
				},
			},
		}

		status, err := SetupNetwork(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUClusterConfig))
	})

	It("should transition to DPURebooting with PowerCycle when HostPowerCycleRequired and NodeEffect is Drain", func() {
		dpu := &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-dpu",
				Namespace: "default",
			},
			Spec: provisioningv1.DPUSpec{
				DPUNodeName: "test-node",
				NodeEffect: provisioningv1.NodeEffect{
					Action: provisioningv1.Action{
						Drain: ptr.To(true),
					},
				},
			},
			Status: provisioningv1.DPUStatus{
				Phase: provisioningv1.DPUHostNetworkConfiguration,
				Conditions: []metav1.Condition{
					{
						Type:   string(provisioningv1.DPUCondHostNetworkReady),
						Status: metav1.ConditionFalse,
						Reason: cutil.ReasonHostPowerCycleRequired,
					},
					{
						Type:   provisioningv1.DPUCondRebooted.String(),
						Status: metav1.ConditionTrue,
					},
				},
			},
		}

		status, err := SetupNetwork(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPURebooting))
		Expect(status.RebootStatus).NotTo(BeNil())
		Expect(status.RebootStatus.Method).NotTo(BeNil())
		Expect(*status.RebootStatus.Method).To(Equal(provisioningv1.RebootMethodPowerCycle))
		Expect(status.RebootStatus.Reason).To(Equal("HostNVConfigRequiresPowerCycle"))
		Expect(meta.FindStatusCondition(status.Conditions, string(provisioningv1.DPUCondHostNetworkReady))).To(BeNil())
	})

	It("should transition to DPURebooting when HostPowerCycleRequired under NoEffect during initial provisioning", func() {
		dpu := &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-dpu",
				Namespace: "default",
			},
			Spec: provisioningv1.DPUSpec{
				DPUNodeName: "test-node",
				NodeEffect: provisioningv1.NodeEffect{
					Action: provisioningv1.Action{
						NoEffect: ptr.To(true),
					},
				},
			},
			Status: provisioningv1.DPUStatus{
				Phase: provisioningv1.DPUHostNetworkConfiguration,
				Conditions: []metav1.Condition{
					{
						Type:   string(provisioningv1.DPUCondHostNetworkReady),
						Status: metav1.ConditionFalse,
						Reason: cutil.ReasonHostPowerCycleRequired,
					},
				},
			},
		}

		status, err := SetupNetwork(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPURebooting))
		Expect(status.RebootStatus).NotTo(BeNil())
		Expect(status.RebootStatus.Method).NotTo(BeNil())
		Expect(*status.RebootStatus.Method).To(Equal(provisioningv1.RebootMethodPowerCycle))
		Expect(meta.FindStatusCondition(status.Conditions, string(provisioningv1.DPUCondHostNetworkReady))).To(BeNil())
	})

	It("should fail to DPUError when HostPowerCycleRequired under NoEffect during in-place reconfig", func() {
		dpu := &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-dpu",
				Namespace: "default",
			},
			Spec: provisioningv1.DPUSpec{
				DPUNodeName: "test-node",
				NodeEffect: provisioningv1.NodeEffect{
					Action: provisioningv1.Action{
						NoEffect: ptr.To(true),
					},
				},
			},
			Status: provisioningv1.DPUStatus{
				Phase: provisioningv1.DPUHostNetworkConfiguration,
				DPUReconfig: &provisioningv1.DPUReconfigStatus{
					InProgress: ptr.To(true),
				},
				Conditions: []metav1.Condition{
					{
						Type:   string(provisioningv1.DPUCondHostNetworkReady),
						Status: metav1.ConditionFalse,
						Reason: cutil.ReasonHostPowerCycleRequired,
					},
				},
			},
		}

		status, err := SetupNetwork(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUError))
	})

	It("should fail to DPUError when HostPowerCycleRequired under customLabel during in-place reconfig", func() {
		dpu := &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-dpu",
				Namespace: "default",
			},
			Spec: provisioningv1.DPUSpec{
				DPUNodeName: "test-node",
				NodeEffect: provisioningv1.NodeEffect{
					Action: provisioningv1.Action{
						CustomLabel: map[string]string{"example.com/maintenance": "true"},
					},
				},
			},
			Status: provisioningv1.DPUStatus{
				Phase: provisioningv1.DPUHostNetworkConfiguration,
				DPUReconfig: &provisioningv1.DPUReconfigStatus{
					InProgress: ptr.To(true),
				},
				Conditions: []metav1.Condition{
					{
						Type:   string(provisioningv1.DPUCondHostNetworkReady),
						Status: metav1.ConditionFalse,
						Reason: cutil.ReasonHostPowerCycleRequired,
					},
				},
			},
		}

		status, err := SetupNetwork(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUError))
	})

	It("should fail to DPUError when HostPowerCycleRequired persists after DPURebooting", func() {
		dpu := &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-dpu",
				Namespace: "default",
			},
			Spec: provisioningv1.DPUSpec{
				DPUNodeName: "test-node",
				NodeEffect: provisioningv1.NodeEffect{
					Action: provisioningv1.Action{
						Drain: ptr.To(true),
					},
				},
			},
			Status: provisioningv1.DPUStatus{
				Phase:         provisioningv1.DPUHostNetworkConfiguration,
				PreviousPhase: provisioningv1.DPURebooting,
				Conditions: []metav1.Condition{
					{
						Type:   string(provisioningv1.DPUCondHostNetworkReady),
						Status: metav1.ConditionFalse,
						Reason: cutil.ReasonHostPowerCycleRequired,
					},
					{
						Type:   provisioningv1.DPUCondRebooted.String(),
						Status: metav1.ConditionTrue,
						Reason: cutil.ReasonHostNVConfigPowerCycleCompleted,
					},
				},
			},
		}

		status, err := SetupNetwork(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUError))
	})

	It("should wait during the post-reboot grace period before failing to DPUError", func() {
		dpu := &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-dpu",
				Namespace: "default",
			},
			Spec: provisioningv1.DPUSpec{
				DPUNodeName: "test-node",
				NodeEffect: provisioningv1.NodeEffect{
					Action: provisioningv1.Action{
						Drain: ptr.To(true),
					},
				},
			},
			Status: provisioningv1.DPUStatus{
				Phase:         provisioningv1.DPUHostNetworkConfiguration,
				PreviousPhase: provisioningv1.DPURebooting,
				Conditions: []metav1.Condition{
					{
						Type:               string(provisioningv1.DPUCondHostNetworkReady),
						Status:             metav1.ConditionFalse,
						Reason:             cutil.ReasonHostPowerCycleRequired,
						LastTransitionTime: metav1.Now(),
					},
					{
						Type:   provisioningv1.DPUCondRebooted.String(),
						Status: metav1.ConditionTrue,
						Reason: cutil.ReasonHostNVConfigPowerCycleCompleted,
					},
				},
			},
		}

		status, err := SetupNetwork(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUHostNetworkConfiguration))

		// Once the grace period has elapsed, it should fail to DPUError.
		dpu.Status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-2 * hostNVConfigPostRebootGracePeriod))
		status, err = SetupNetwork(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUError))
	})

	It("should request a host power cycle when the first DPUConfig reboot returns with HostPowerCycleRequired", func() {
		dpu := &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-dpu",
				Namespace: "default",
			},
			Spec: provisioningv1.DPUSpec{
				DPUNodeName: "test-node",
				NodeEffect: provisioningv1.NodeEffect{
					Action: provisioningv1.Action{
						Drain: ptr.To(true),
					},
				},
			},
			Status: provisioningv1.DPUStatus{
				Phase:         provisioningv1.DPUHostNetworkConfiguration,
				PreviousPhase: provisioningv1.DPURebooting,
				Conditions: []metav1.Condition{
					{
						Type:   string(provisioningv1.DPUCondHostNetworkReady),
						Status: metav1.ConditionFalse,
						Reason: cutil.ReasonHostPowerCycleRequired,
					},
					{
						// The DPUConfig reboot completed without the host NVConfig reason, so the host has not yet been power cycled for it.
						Type:   provisioningv1.DPUCondRebooted.String(),
						Status: metav1.ConditionTrue,
						Reason: provisioningv1.DPUCondRebooted.String(),
					},
				},
			},
		}

		status, err := SetupNetwork(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPURebooting))
		Expect(status.RebootStatus).NotTo(BeNil())
		Expect(*status.RebootStatus.Method).To(Equal(provisioningv1.RebootMethodPowerCycle))
	})

	It("should stay in DPUHostNetworkConfiguration for other failure reasons", func() {
		dpu := &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-dpu",
				Namespace: "default",
			},
			Spec: provisioningv1.DPUSpec{
				DPUNodeName: "test-node",
			},
			Status: provisioningv1.DPUStatus{
				Phase: provisioningv1.DPUHostNetworkConfiguration,
				Conditions: []metav1.Condition{
					{
						Type:   string(provisioningv1.DPUCondHostNetworkReady),
						Status: metav1.ConditionFalse,
						Reason: cutil.ReasonHostPFVFLimitNotConfigured,
					},
				},
			},
		}

		status, err := SetupNetwork(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUHostNetworkConfiguration))
	})
})
