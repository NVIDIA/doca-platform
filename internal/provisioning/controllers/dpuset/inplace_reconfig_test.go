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

package dpuset

import (
	"context"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("in-place reconfig", func() {
	var (
		ctx        context.Context
		reconciler *DPUSetReconciler
		dpuSet     *provisioningv1.DPUSet
		cl         client.Client
	)

	newSet := func(strategy provisioningv1.StrategyType, annotation string) *provisioningv1.DPUSet {
		set := &provisioningv1.DPUSet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-dpuset", Namespace: testNamespace},
			Spec: provisioningv1.DPUSetSpec{
				Strategy: provisioningv1.DPUSetStrategy{Type: strategy},
			},
		}
		if annotation != "" {
			set.Annotations = map[string]string{cutil.DPUSetInPlaceReconfigAnnotation: annotation}
		}
		return set
	}

	readyAt := func(dpu *provisioningv1.DPU, at time.Time) {
		dpu.Status.Phase = provisioningv1.DPUReady
		dpu.Status.Conditions = []metav1.Condition{{
			Type:               provisioningv1.DPUCondReady.String(),
			Status:             metav1.ConditionTrue,
			Reason:             "Ready",
			LastTransitionTime: metav1.NewTime(at),
		}}
	}

	// A zero Ready transition counts as Ready before the round starts.
	markReady := func(dpu *provisioningv1.DPU) {
		readyAt(dpu, time.Time{})
	}

	markConfigOutdated := func(dpu *provisioningv1.DPU) {
		dpu.Status.Outdated = &provisioningv1.DPUOutdated{
			TimeStamp: metav1.Now(),
			Reason:    provisioningv1.DPUOutdatedReasonDPUFlavorConfig,
			Message:   "DPUFlavor spec has changed (generation 1 -> 2).",
		}
	}

	withVersion := func(dpu *provisioningv1.DPU, version string) {
		if version == "" {
			dpu.Status.AgentStatus = nil
			return
		}
		dpu.Status.AgentStatus = &provisioningv1.AgentStatus{Version: version}
	}

	newDPU := func(name string) *provisioningv1.DPU {
		dpu := &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: testNamespace,
				Labels: map[string]string{
					cutil.DPUSetNameLabel:      "test-dpuset",
					cutil.DPUSetNamespaceLabel: testNamespace,
				},
			},
			Spec: provisioningv1.DPUSpec{DPUDeviceName: name},
		}
		withVersion(dpu, "v0.1.0")
		return dpu
	}

	setup := func(maxUnavailable int32, set *provisioningv1.DPUSet, dpus ...*provisioningv1.DPU) {
		scheme := runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
		objs := make([]client.Object, 0, len(dpus))
		for _, dpu := range dpus {
			objs = append(objs, dpu)
		}
		cl = fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(objs...).
			WithStatusSubresource(&provisioningv1.DPU{}).
			Build()
		reconciler = &DPUSetReconciler{
			Client:  cl,
			Options: DPUSetOptions{MaxUnavailableDPUNodes: maxUnavailable},
		}
		dpuSet = set
		ctx = context.Background()
	}

	reconcile := func(total int) {
		Expect(reconciler.reconcileInPlaceReconfig(ctx, dpuSet, total, nil)).To(Succeed())
	}

	load := func(name string) *provisioningv1.DPU {
		got := &provisioningv1.DPU{}
		Expect(cl.Get(ctx, types.NamespacedName{Name: name, Namespace: testNamespace}, got)).To(Succeed())
		return got
	}

	It("starts one round and marks a config-outdated Ready DPU under OnDelete", func() {
		dpu := newDPU("dpu-a")
		markReady(dpu)
		markConfigOutdated(dpu)
		setup(1, newSet(provisioningv1.OnDeleteStrategyType, inPlaceReconfigTrue), dpu)

		reconcile(1)

		Expect(dpuSet.Status.DPUReconfig.Round).To(Equal(int32(1)))
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, false)).To(BeTrue())
		Expect(dpuSet.Status.DPUReconfig.StartedAt).NotTo(BeNil())
		Expect(dpuSet.Annotations).To(HaveKeyWithValue(cutil.DPUSetInPlaceReconfigAnnotation, inPlaceReconfigTrue))
		got := load("dpu-a")
		Expect(ptr.Deref(got.Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(got.Status.DPUReconfig.Round).To(Equal(int32(1)))
		Expect(got.Status.DPUReconfig.CompletedRound).To(Equal(int32(0)))
	})

	It("does not reconfigure Ready DPUs that are not marked outdated when annotation is true", func() {
		dpu := newDPU("dpu-a")
		markReady(dpu)
		setup(1, newSet(provisioningv1.OnDeleteStrategyType, inPlaceReconfigTrue), dpu)

		reconcile(1)

		Expect(load("dpu-a").Status.DPUReconfig).To(BeNil())
		Expect(dpuSet.Annotations).To(BeEmpty())
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, true)).To(BeFalse())
		Expect(dpuSet.Status.DPUReconfig.Round).To(Equal(int32(1)))
	})

	It("uses outdatedStatus overlay so a stale cached Status.Outdated does not drop a config-outdated DPU", func() {
		dpu := newDPU("dpu-a")
		markReady(dpu)
		// Stored/cached DPU has Status.Outdated == nil, simulating informer cache lag
		// right after reconcileDPUOutdatedStatus patched OutdatedDPUFlavorConfig.
		setup(1, newSet(provisioningv1.OnDeleteStrategyType, inPlaceReconfigTrue), dpu)

		overlay := map[string]*provisioningv1.DPUOutdated{
			"dpu-a": {
				TimeStamp: metav1.Now(),
				Reason:    provisioningv1.DPUOutdatedReasonDPUFlavorConfig,
				Message:   "DPUFlavor spec has changed (generation 1 -> 2).",
			},
		}
		Expect(reconciler.reconcileInPlaceReconfig(ctx, dpuSet, 1, overlay)).To(Succeed())

		Expect(ptr.Deref(load("dpu-a").Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, false)).To(BeTrue())
		Expect(dpuSet.Annotations).To(HaveKeyWithValue(cutil.DPUSetInPlaceReconfigAnnotation, inPlaceReconfigTrue))
	})

	It("only reconfigures OutdatedDPUFlavorConfig DPUs when annotation is true in a mixed set", func() {
		configOutdated := newDPU("dpu-config")
		markReady(configOutdated)
		markConfigOutdated(configOutdated)

		upToDate := newDPU("dpu-uptodate")
		markReady(upToDate)

		disruptive := newDPU("dpu-disruptive")
		markReady(disruptive)
		disruptive.Status.Outdated = &provisioningv1.DPUOutdated{
			TimeStamp: metav1.Now(),
			Reason:    provisioningv1.DPUOutdatedReasonBFB,
			Message:   "BFB changed",
		}

		setup(3, newSet(provisioningv1.OnDeleteStrategyType, inPlaceReconfigTrue), configOutdated, upToDate, disruptive)

		reconcile(3)

		Expect(ptr.Deref(load("dpu-config").Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(load("dpu-uptodate").Status.DPUReconfig).To(BeNil())
		Expect(load("dpu-disruptive").Status.DPUReconfig).To(BeNil())
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, false)).To(BeTrue())
		Expect(dpuSet.Annotations).To(HaveKeyWithValue(cutil.DPUSetInPlaceReconfigAnnotation, inPlaceReconfigTrue))
	})

	It("reconfigures non-outdated Ready DPUs when annotation is force while still skipping disruptive DPUs", func() {
		upToDate := newDPU("dpu-a")
		markReady(upToDate)

		disruptive := newDPU("dpu-disruptive")
		markReady(disruptive)
		disruptive.Status.Outdated = &provisioningv1.DPUOutdated{
			TimeStamp: metav1.Now(),
			Reason:    provisioningv1.DPUOutdatedReasonBFB,
			Message:   "BFB changed",
		}

		setup(2, newSet(provisioningv1.OnDeleteStrategyType, inPlaceReconfigForce), upToDate, disruptive)

		reconcile(2)

		Expect(dpuSet.Status.DPUReconfig.Round).To(Equal(int32(1)))
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, false)).To(BeTrue())
		Expect(dpuSet.Annotations).To(HaveKeyWithValue(cutil.DPUSetInPlaceReconfigAnnotation, inPlaceReconfigForce))
		Expect(ptr.Deref(load("dpu-a").Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(load("dpu-disruptive").Status.DPUReconfig).To(BeNil())
	})

	It("does not bump an active round or mark past the shared budget", func() {
		first := newDPU("dpu-a")
		second := newDPU("dpu-b")
		markReady(first)
		markReady(second)
		markConfigOutdated(first)
		markConfigOutdated(second)
		setup(1, newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue), first, second)

		reconcile(2)
		started := dpuSet.Status.DPUReconfig.StartedAt.Time
		reconcile(2)

		Expect(dpuSet.Status.DPUReconfig.Round).To(Equal(int32(1)))
		Expect(dpuSet.Status.DPUReconfig.StartedAt.Time).To(Equal(started))
		Expect(ptr.Deref(load("dpu-a").Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(load("dpu-b").Status.DPUReconfig).To(BeNil())
	})

	It("counts a missing DPU against the same budget as a delete", func() {
		dpu := newDPU("dpu-a")
		markReady(dpu)
		markConfigOutdated(dpu)
		setup(1, newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue), dpu)

		reconcile(2)

		Expect(load("dpu-a").Status.DPUReconfig).To(BeNil())
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, false)).To(BeTrue())
		Expect(dpuSet.Annotations).To(HaveKey(cutil.DPUSetInPlaceReconfigAnnotation))
	})

	It("does not let an excluded device consume the only in-place slot", func() {
		dpu := newDPU("dpu-a")
		markReady(dpu)
		markConfigOutdated(dpu)
		set := newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue)
		set.Spec.DPUTemplate.Spec.AstraEnabled = ptr.To(true)
		devices := map[string]provisioningv1.DPUDevice{
			"bf4": {
				Spec:   provisioningv1.DPUDeviceSpec{SerialNumber: "MT0001"},
				Status: provisioningv1.DPUDeviceStatus{DPUType: provisioningv1.DPUTypeBlueField4},
			},
			"bf3": {
				Spec:   provisioningv1.DPUDeviceSpec{SerialNumber: "MT0002"},
				Status: provisioningv1.DPUDeviceStatus{DPUType: provisioningv1.DPUTypeBlueField3},
			},
		}
		setup(1, set, dpu)

		reconcile(provisionableDPUCount(set, devices, 0))

		Expect(ptr.Deref(load("dpu-a").Status.DPUReconfig.InProgress, false)).To(BeTrue())
	})

	It("starts the next Ready DPU in the slot freed by one that returned to Ready", func() {
		started := metav1.NewTime(time.Now().Add(-time.Hour))
		finished := newDPU("dpu-a")
		readyAt(finished, time.Now())
		finished.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{InProgress: ptr.To(true), Round: 1}
		waiting := newDPU("dpu-b")
		markReady(waiting)
		markConfigOutdated(waiting)
		set := newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue)
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     1,
			Active:    ptr.To(true),
			StartedAt: &started,
		}
		setup(1, set, finished, waiting)

		reconcile(2)

		gotFinished := load("dpu-a")
		Expect(ptr.Deref(gotFinished.Status.DPUReconfig.InProgress, true)).To(BeFalse())
		Expect(gotFinished.Status.DPUReconfig.CompletedRound).To(Equal(int32(1)))
		gotWaiting := load("dpu-b")
		Expect(ptr.Deref(gotWaiting.Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(gotWaiting.Status.DPUReconfig.Round).To(Equal(int32(1)))
		Expect(dpuSet.Annotations).To(HaveKey(cutil.DPUSetInPlaceReconfigAnnotation))
	})

	It("keeps the round open while an in-flight DPU has already cleared OutdatedDPUFlavorConfig before returning to Ready", func() {
		started := metav1.NewTime(time.Now().Add(-time.Hour))
		inFlight := newDPU("dpu-a")
		inFlight.Status.Phase = provisioningv1.DPUClusterConfig
		inFlight.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{
			InProgress: ptr.To(true),
			Round:      1,
		}
		// Outdated is already nil because dpu-agent updated AppliedFlavorGeneration in DPU Config.
		set := newSet(provisioningv1.OnDeleteStrategyType, inPlaceReconfigTrue)
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     1,
			Active:    ptr.To(true),
			StartedAt: &started,
		}
		setup(1, set, inFlight)

		reconcile(1)

		Expect(ptr.Deref(load("dpu-a").Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, false)).To(BeTrue())
		Expect(dpuSet.Annotations).To(HaveKeyWithValue(cutil.DPUSetInPlaceReconfigAnnotation, inPlaceReconfigTrue))
	})

	It("counts a jumped DPU that still reports Ready=True against the budget", func() {
		started := metav1.NewTime(time.Now().Add(-time.Hour))
		jumped := newDPU("dpu-a")
		markReady(jumped)
		jumped.Status.Phase = provisioningv1.DPUNodeEffect
		jumped.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{
			InProgress: ptr.To(true),
			Round:      1,
		}
		waiting := newDPU("dpu-b")
		markReady(waiting)
		markConfigOutdated(waiting)
		set := newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue)
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     1,
			Active:    ptr.To(true),
			StartedAt: &started,
		}
		setup(1, set, jumped, waiting)

		reconcile(2)

		Expect(ptr.Deref(load("dpu-a").Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(load("dpu-b").Status.DPUReconfig).To(BeNil())
	})

	It("does not start another DPU when one finishes while the round is over budget", func() {
		started := metav1.NewTime(time.Now().Add(-time.Hour))
		finished := newDPU("dpu-a")
		readyAt(finished, time.Now())
		finished.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{
			InProgress: ptr.To(true),
			Round:      1,
		}
		inNodeEffect := newDPU("dpu-b")
		inNodeEffect.Status.Phase = provisioningv1.DPUNodeEffect
		inNodeEffect.Status.Conditions = []metav1.Condition{{
			Type:   provisioningv1.DPUCondReady.String(),
			Status: metav1.ConditionFalse,
			Reason: "ReconfigPending",
		}}
		inNodeEffect.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{
			InProgress: ptr.To(true),
			Round:      1,
		}
		waiting := newDPU("dpu-c")
		markReady(waiting)
		markConfigOutdated(waiting)
		set := newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue)
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     1,
			Active:    ptr.To(true),
			StartedAt: &started,
		}
		setup(1, set, finished, inNodeEffect, waiting)

		reconcile(3)

		gotFinished := load("dpu-a")
		Expect(ptr.Deref(gotFinished.Status.DPUReconfig.InProgress, true)).To(BeFalse())
		Expect(gotFinished.Status.DPUReconfig.CompletedRound).To(Equal(int32(1)))
		Expect(ptr.Deref(load("dpu-b").Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(load("dpu-c").Status.DPUReconfig).To(BeNil())
	})

	It("holds a Ready DPU while another DPU already occupies the budget", func() {
		waiting := newDPU("dpu-ready")
		markReady(waiting)
		markConfigOutdated(waiting)
		held := newDPU("dpu-install")
		held.Status.Phase = provisioningv1.DPUOSInstalling
		held.Status.Conditions = []metav1.Condition{{
			Type:   provisioningv1.DPUCondReady.String(),
			Status: metav1.ConditionFalse,
			Reason: "Installing",
		}}
		setup(1, newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue), waiting, held)

		reconcile(2)

		Expect(load("dpu-ready").Status.DPUReconfig).To(BeNil())
		Expect(load("dpu-install").Status.DPUReconfig).To(BeNil())
		Expect(dpuSet.Annotations).To(HaveKey(cutil.DPUSetInPlaceReconfigAnnotation))
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, false)).To(BeTrue())
	})

	DescribeTable("marks a config-outdated post-config phase without taking another slot",
		func(phase provisioningv1.DPUPhase) {
			installing := newDPU("dpu-install")
			installing.Status.Phase = provisioningv1.DPUOSInstalling
			installing.Status.Conditions = []metav1.Condition{{
				Type:   provisioningv1.DPUCondReady.String(),
				Status: metav1.ConditionFalse,
				Reason: "Installing",
			}}
			joined := newDPU("dpu-joined")
			joined.Status.Phase = phase
			markConfigOutdated(joined)
			setup(1, newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue), installing, joined)

			reconcile(2)

			got := load("dpu-joined")
			Expect(ptr.Deref(got.Status.DPUReconfig.InProgress, false)).To(BeTrue())
			Expect(got.Status.DPUReconfig.Round).To(Equal(int32(1)))
		},
		Entry("Host Network", provisioningv1.DPUHostNetworkConfiguration),
		Entry("DPU Cluster Config", provisioningv1.DPUClusterConfig),
		Entry("Service Readiness", provisioningv1.DPUServiceReadiness),
		Entry("Node Effect Removal", provisioningv1.DPUNodeEffectRemoval),
		Entry("Node Effect", provisioningv1.DPUNodeEffect),
	)

	DescribeTable("does not mark install, Upgrade, DPU Config, or Rebooting",
		func(phase provisioningv1.DPUPhase) {
			dpu := newDPU("dpu-a")
			dpu.Status.Phase = phase
			markConfigOutdated(dpu)
			setup(1, newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue), dpu)

			reconcile(1)

			Expect(load("dpu-a").Status.DPUReconfig).To(BeNil())
			Expect(dpuSet.Annotations).To(BeEmpty())
			Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, false)).To(BeFalse())
			Expect(dpuSet.Status.DPUReconfig.Round).To(Equal(int32(1)))
		},
		Entry("Upgrade", provisioningv1.DPUUpgrade),
		Entry("DPU Config", provisioningv1.DPUConfig),
		Entry("Rebooting", provisioningv1.DPURebooting),
		Entry("OS Installing", provisioningv1.DPUOSInstalling),
	)

	It("ignores an annotation value other than true or force", func() {
		dpu := newDPU("dpu-a")
		markReady(dpu)
		markConfigOutdated(dpu)
		setup(1, newSet(provisioningv1.RollingUpdateStrategyType, "yes"), dpu)

		reconcile(1)

		Expect(dpuSet.Status.DPUReconfig).To(BeNil())
		Expect(dpuSet.Annotations).To(HaveKeyWithValue(cutil.DPUSetInPlaceReconfigAnnotation, "yes"))
		Expect(load("dpu-a").Status.DPUReconfig).To(BeNil())
	})

	It("does not mark an old agent and does not let it block cleanup", func() {
		old := newDPU("dpu-old")
		withVersion(old, "")
		markReady(old)
		markConfigOutdated(old)
		done := newDPU("dpu-done")
		markReady(done)
		markConfigOutdated(done)
		done.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{CompletedRound: 1}
		set := newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue)
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     1,
			Active:    ptr.To(true),
			StartedAt: ptr.To(metav1.Now()),
		}
		setup(1, set, old, done)

		reconcile(2)

		Expect(load("dpu-old").Status.DPUReconfig).To(BeNil())
		Expect(load("dpu-done").Status.DPUReconfig.CompletedRound).To(Equal(int32(1)))
		Expect(load("dpu-done").Status.DPUReconfig.InProgress).To(BeNil())
		Expect(dpuSet.Annotations).To(BeEmpty())
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, true)).To(BeFalse())
		Expect(dpuSet.Status.DPUReconfig.Round).To(Equal(int32(1)))
	})

	It("reconfigures a config-outdated DPU that reaches its first Ready during a true round instead of stamping it complete", func() {
		started := metav1.NewTime(time.Now().Add(-time.Hour))
		dpu := newDPU("dpu-a")
		readyAt(dpu, time.Now())
		markConfigOutdated(dpu)
		set := newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue)
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     1,
			Active:    ptr.To(true),
			StartedAt: &started,
		}
		setup(1, set, dpu)

		reconcile(1)

		got := load("dpu-a")
		Expect(ptr.Deref(got.Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(got.Status.DPUReconfig.Round).To(Equal(int32(1)))
		Expect(got.Status.DPUReconfig.CompletedRound).To(Equal(int32(0)))
		Expect(dpuSet.Annotations).To(HaveKeyWithValue(cutil.DPUSetInPlaceReconfigAnnotation, inPlaceReconfigTrue))
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, false)).To(BeTrue())

		// A follow-up reconcile before the DPU controller jumps out of Ready must
		// NOT prematurely complete the DPU while OutdatedDPUFlavorConfig is still set.
		reconcile(1)
		got = load("dpu-a")
		Expect(ptr.Deref(got.Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(got.Status.DPUReconfig.CompletedRound).To(Equal(int32(0)))

		// Once dpu-agent applies the flavor and Outdated clears, Ready completes the round.
		base := got.DeepCopy()
		got.Status.Outdated = nil
		Expect(cl.Status().Patch(ctx, got, client.MergeFrom(base))).To(Succeed())
		reconcile(1)

		got = load("dpu-a")
		Expect(ptr.Deref(got.Status.DPUReconfig.InProgress, true)).To(BeFalse())
		Expect(got.Status.DPUReconfig.CompletedRound).To(Equal(int32(1)))
		Expect(dpuSet.Annotations).To(BeEmpty())
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, true)).To(BeFalse())
	})

	It("reconfigures a config-outdated DPU created after a true round started", func() {
		started := metav1.NewTime(time.Now().Add(-time.Hour))
		outdated := newDPU("dpu-a")
		outdated.CreationTimestamp = metav1.NewTime(time.Now())
		readyAt(outdated, time.Now())
		markConfigOutdated(outdated)

		upToDate := newDPU("dpu-b")
		upToDate.CreationTimestamp = metav1.NewTime(time.Now())
		readyAt(upToDate, time.Now())

		set := newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue)
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     2,
			Active:    ptr.To(true),
			StartedAt: &started,
		}
		setup(2, set, outdated, upToDate)

		reconcile(2)

		Expect(ptr.Deref(load("dpu-a").Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(load("dpu-a").Status.DPUReconfig.Round).To(Equal(int32(2)))
		Expect(load("dpu-b").Status.DPUReconfig).To(BeNil())
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, false)).To(BeTrue())
	})

	It("reconfigures a config-outdated DPU that reaches its first Ready during a force round instead of stamping it complete", func() {
		dpu := newDPU("dpu-a")
		readyAt(dpu, time.Now().Add(time.Hour))
		markConfigOutdated(dpu)
		setup(1, newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigForce), dpu)

		reconcile(1)

		got := load("dpu-a")
		Expect(ptr.Deref(got.Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(got.Status.DPUReconfig.CompletedRound).To(Equal(int32(0)))
		Expect(dpuSet.Annotations).To(HaveKeyWithValue(cutil.DPUSetInPlaceReconfigAnnotation, inPlaceReconfigForce))
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, false)).To(BeTrue())
	})

	It("completes an in-flight round via DPUReconfiguring=False even if a newer flavor edit marks OutdatedDPUFlavorConfig again", func() {
		started := metav1.NewTime(time.Now().Add(-time.Hour))
		dpu := newDPU("dpu-a")
		readyAt(dpu, time.Now())
		dpu.Status.Conditions = append(dpu.Status.Conditions, metav1.Condition{
			Type:    provisioningv1.DPUCondReconfiguring.String(),
			Status:  metav1.ConditionFalse,
			Reason:  cutil.DPUReconfigCompletedReason,
			Message: "1",
		})
		markConfigOutdated(dpu)
		dpu.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{
			InProgress: ptr.To(true),
			Round:      1,
		}
		set := newSet(provisioningv1.OnDeleteStrategyType, inPlaceReconfigTrue)
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     1,
			Active:    ptr.To(true),
			StartedAt: &started,
		}
		setup(1, set, dpu)

		reconcile(1)

		got := load("dpu-a")
		Expect(ptr.Deref(got.Status.DPUReconfig.InProgress, true)).To(BeFalse())
		Expect(got.Status.DPUReconfig.CompletedRound).To(Equal(int32(1)))
		Expect(dpuSet.Annotations).To(BeEmpty())
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, true)).To(BeFalse())
	})

	It("flows real reconcileDPUOutdatedStatus output directly into reconcileInPlaceReconfig", func() {
		dpu := newDPU("dpu-a")
		dpu.Spec.DPUDeviceName = "dev-a"
		dpu.Spec.BFB = ptr.To("bfb-v1")
		dpu.Spec.DPUFlavor = "flavor-a"
		markReady(dpu)
		dpu.Status.AgentStatus.AppliedFlavorGeneration = 1

		flavor := &provisioningv1.DPUFlavor{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "flavor-a",
				Namespace:  testNamespace,
				Generation: 2,
			},
		}

		set := newSet(provisioningv1.OnDeleteStrategyType, inPlaceReconfigTrue)
		set.Spec.DPUTemplate.Spec.BFB = &provisioningv1.BFBReference{Name: "bfb-v1"}
		set.Spec.DPUTemplate.Spec.DPUFlavor = ptr.To("flavor-a")

		scheme := runtime.NewScheme()
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
		cl = fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(set, dpu, flavor).
			WithStatusSubresource(&provisioningv1.DPU{}, &provisioningv1.DPUSet{}).
			Build()
		reconciler = &DPUSetReconciler{
			Client:  cl,
			Options: DPUSetOptions{MaxUnavailableDPUNodes: 1},
		}
		dpuSet = set
		ctx = context.Background()

		dpuMap := map[string]provisioningv1.DPU{dpu.Spec.DPUDeviceName: *dpu}
		outdated, err := reconciler.reconcileDPUOutdatedStatus(ctx, dpuSet, dpuMap, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(reconciler.reconcileInPlaceReconfig(ctx, dpuSet, 1, outdated)).To(Succeed())

		got := load("dpu-a")
		Expect(got.Status.Outdated).NotTo(BeNil())
		Expect(got.Status.Outdated.Reason).To(Equal(provisioningv1.DPUOutdatedReasonDPUFlavorConfig))
		Expect(ptr.Deref(got.Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(got.Status.DPUReconfig.Round).To(Equal(int32(1)))
	})

	It("stamps the first Ready during a force round without jumping", func() {
		dpu := newDPU("dpu-a")
		readyAt(dpu, time.Now().Add(time.Hour))
		setup(1, newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigForce), dpu)

		reconcile(1)

		got := load("dpu-a")
		Expect(got.Status.DPUReconfig.InProgress).To(BeNil())
		Expect(got.Status.DPUReconfig.CompletedRound).To(Equal(int32(1)))
		Expect(dpuSet.Annotations).To(BeEmpty())
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, true)).To(BeFalse())
	})

	It("stamps a DPU created after a force round started when it first becomes Ready", func() {
		started := metav1.NewTime(time.Now().Add(-time.Hour))
		dpu := newDPU("dpu-a")
		dpu.CreationTimestamp = metav1.NewTime(time.Now())
		readyAt(dpu, time.Now())
		set := newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigForce)
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     2,
			Active:    ptr.To(true),
			StartedAt: &started,
		}
		setup(1, set, dpu)

		reconcile(1)

		got := load("dpu-a")
		Expect(got.Status.DPUReconfig.InProgress).To(BeNil())
		Expect(got.Status.DPUReconfig.CompletedRound).To(Equal(int32(2)))
	})

	It("clears inProgress when a marked DPU is Ready again", func() {
		started := metav1.NewTime(time.Now().Add(-time.Hour))
		dpu := newDPU("dpu-a")
		readyAt(dpu, time.Now())
		dpu.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{
			InProgress: ptr.To(true),
			Round:      1,
		}
		set := newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue)
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     1,
			Active:    ptr.To(true),
			StartedAt: &started,
		}
		setup(1, set, dpu)

		reconcile(1)

		got := load("dpu-a")
		Expect(ptr.Deref(got.Status.DPUReconfig.InProgress, true)).To(BeFalse())
		Expect(got.Status.DPUReconfig.CompletedRound).To(Equal(int32(1)))
		Expect(dpuSet.Annotations).To(BeEmpty())
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, true)).To(BeFalse())
	})

	It("keeps inProgress while the original Ready condition is unchanged", func() {
		started := metav1.Now()
		dpu := newDPU("dpu-a")
		readyAt(dpu, time.Now().Add(-time.Hour))
		dpu.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{
			InProgress: ptr.To(true),
			Round:      1,
		}
		set := newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue)
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     1,
			Active:    ptr.To(true),
			StartedAt: &started,
		}
		setup(1, set, dpu)

		reconcile(1)

		got := load("dpu-a")
		Expect(ptr.Deref(got.Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(got.Status.DPUReconfig.CompletedRound).To(Equal(int32(0)))
		Expect(dpuSet.Annotations).To(HaveKey(cutil.DPUSetInPlaceReconfigAnnotation))
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, false)).To(BeTrue())
	})

	It("does not start a DPU that already finished this round", func() {
		dpu := newDPU("dpu-a")
		markReady(dpu)
		dpu.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{CompletedRound: 3}
		set := newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue)
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     3,
			Active:    ptr.To(true),
			StartedAt: ptr.To(metav1.Now()),
		}
		setup(1, set, dpu)

		reconcile(1)

		got := load("dpu-a")
		Expect(got.Status.DPUReconfig.InProgress).To(BeNil())
		Expect(got.Status.DPUReconfig.CompletedRound).To(Equal(int32(3)))
		Expect(dpuSet.Annotations).To(BeEmpty())
		Expect(dpuSet.Status.DPUReconfig.Round).To(Equal(int32(3)))
	})

	It("clears inProgress when disruptive drift wins", func() {
		dpu := newDPU("dpu-a")
		markReady(dpu)
		dpu.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{
			InProgress:     ptr.To(true),
			Round:          1,
			CompletedRound: 0,
		}
		dpu.Status.Outdated = &provisioningv1.DPUOutdated{
			TimeStamp: metav1.Now(),
			Reason:    "OutdatedDPUFlavor",
			Message:   "flavor changed",
		}
		set := newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue)
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     1,
			Active:    ptr.To(true),
			StartedAt: ptr.To(metav1.Now()),
		}
		setup(1, set, dpu)

		reconcile(1)

		got := load("dpu-a")
		Expect(ptr.Deref(got.Status.DPUReconfig.InProgress, true)).To(BeFalse())
		Expect(got.Status.DPUReconfig.CompletedRound).To(Equal(int32(0)))
		Expect(dpuSet.Annotations).To(BeEmpty())
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, true)).To(BeFalse())
	})

	It("stops starting DPUs when the annotation is removed and closes the round after in-flight work", func() {
		started := metav1.NewTime(time.Now().Add(-time.Hour))
		inFlight := newDPU("dpu-inflight")
		markReady(inFlight)
		inFlight.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{InProgress: ptr.To(true), Round: 4}
		waiting := newDPU("dpu-waiting")
		markReady(waiting)
		set := newSet(provisioningv1.OnDeleteStrategyType, "")
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     4,
			Active:    ptr.To(true),
			StartedAt: &started,
		}
		setup(2, set, inFlight, waiting)

		reconcile(2)

		Expect(dpuSet.Status.DPUReconfig.Round).To(Equal(int32(4)))
		Expect(ptr.Deref(load("dpu-inflight").Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(load("dpu-waiting").Status.DPUReconfig).To(BeNil())
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, false)).To(BeTrue())

		finished := load("dpu-inflight")
		base := finished.DeepCopy()
		readyAt(finished, time.Now())
		Expect(cl.Status().Patch(ctx, finished, client.MergeFrom(base))).To(Succeed())

		reconcile(2)

		Expect(dpuSet.Status.DPUReconfig.Round).To(Equal(int32(4)))
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, true)).To(BeFalse())
		Expect(load("dpu-waiting").Status.DPUReconfig).To(BeNil())
		got := load("dpu-inflight")
		Expect(ptr.Deref(got.Status.DPUReconfig.InProgress, true)).To(BeFalse())
		Expect(got.Status.DPUReconfig.CompletedRound).To(Equal(int32(4)))
	})

	It("leaves a non-true annotation in place when an active round has nothing left in flight", func() {
		set := newSet(provisioningv1.RollingUpdateStrategyType, "false")
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     2,
			Active:    ptr.To(true),
			StartedAt: ptr.To(metav1.Now()),
		}
		setup(1, set)

		reconcile(0)

		Expect(dpuSet.Annotations).To(HaveKeyWithValue(cutil.DPUSetInPlaceReconfigAnnotation, "false"))
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, true)).To(BeFalse())
		Expect(dpuSet.Status.DPUReconfig.Round).To(Equal(int32(2)))
	})

	It("bumps the round when the annotation is set again", func() {
		dpu := newDPU("dpu-a")
		markReady(dpu)
		markConfigOutdated(dpu)
		dpu.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{CompletedRound: 1}
		set := newSet(provisioningv1.RollingUpdateStrategyType, inPlaceReconfigTrue)
		set.Status.DPUReconfig = &provisioningv1.DPUSetReconfigStatus{
			Round:     1,
			Active:    ptr.To(false),
			StartedAt: ptr.To(metav1.NewTime(time.Now().Add(-time.Hour))),
		}
		setup(1, set, dpu)

		reconcile(1)

		Expect(dpuSet.Status.DPUReconfig.Round).To(Equal(int32(2)))
		Expect(ptr.Deref(dpuSet.Status.DPUReconfig.Active, false)).To(BeTrue())
		Expect(ptr.Deref(load("dpu-a").Status.DPUReconfig.InProgress, false)).To(BeTrue())
		Expect(load("dpu-a").Status.DPUReconfig.CompletedRound).To(Equal(int32(1)))
	})
})
