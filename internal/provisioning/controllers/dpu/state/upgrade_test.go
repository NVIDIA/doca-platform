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

package state_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/internal/release"
	dpucluster "github.com/nvidia/doca-platform/pkg/dpucluster"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type flavorAdmissionClient struct {
	client.Client
	err error
}

func (c flavorAdmissionClient) Create(_ context.Context, obj client.Object, opts ...client.CreateOption) error {
	GinkgoHelper()
	Expect(obj).To(BeAssignableToTypeOf(&provisioningv1.DPUFlavor{}))
	Expect((&client.CreateOptions{}).ApplyOptions(opts).DryRun).To(Equal([]string{metav1.DryRunAll}))
	return c.err
}

var _ = Describe("Phase Upgrade", func() {
	const (
		specHashAnnotation = cutil.DPUProvisioningPrefix + "upgrade-spec-hash"
		systemImageV1      = "example.com/dpf-system:v0.1.0"
		systemImageV2      = "example.com/dpf-system:v30.1.1"
	)

	var (
		defaults      []byte
		clusterClient client.Client
		podKey        client.ObjectKey
		dpu           *provisioningv1.DPU
		ctrlCtx       *dutil.ControllerContext
	)

	BeforeEach(func() {
		var err error
		defaults, err = os.ReadFile("../../../../release/manifests/defaults.yaml")
		Expect(err).NotTo(HaveOccurred())
		release.SetDefaultsContentForTesting(defaults)

		cluster := staticDPUClusterObj("upgrade-cluster")
		secret, err := testutils.GetFakeKamajiClusterSecretFromEnvtest(*cluster, cfg)
		Expect(err).NotTo(HaveOccurred())
		createObject(secret)
		createObject(cluster)
		clusterClient, err = dpucluster.NewConfig(k8sClient, cluster).Client(ctx)
		Expect(err).NotTo(HaveOccurred())

		flavor := dpuFlavorObj("upgrade-flavor")
		device := dpuDeviceObj("upgrade-device")
		createObject(flavor)
		createObject(device)
		dpu = dpuObj("dpu-upgrade-test")
		dpu.Spec.DPUDeviceName = device.Name
		dpu.Spec.DPUFlavor = flavor.Name
		dpu.Spec.Cluster = provisioningv1.K8sCluster{Namespace: cluster.Namespace, Name: cluster.Name}
		dpu.Status.Phase = provisioningv1.DPUUpgrade
		dpu.Status.DPUType = provisioningv1.DPUTypeBlueField3
		dpu.Status.AgentStatus = &provisioningv1.AgentStatus{Version: "v30.0.0"}

		ctrlCtx = &dutil.ControllerContext{
			Client: k8sClient,
			DPFOperatorConfig: &operatorv1.DPFOperatorConfig{Spec: operatorv1.DPFOperatorConfigSpec{
				Networking: &operatorv1.Networking{ControlPlaneMTU: ptr.To(1500)},
			}},
			Options: dutil.DPUOptions{
				DPUInstallInterface: string(provisioningv1.InstallViaHostAgent),
				ImagePullSecrets:    []corev1.LocalObjectReference{{Name: "regcred"}},
			},
		}
		podKey = client.ObjectKey{Name: dpu.Name + "-upgrade", Namespace: dpu.Namespace}
		DeferCleanup(func() {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podKey.Name, Namespace: podKey.Namespace}}
			Expect(client.IgnoreNotFound(clusterClient.Delete(ctx, pod))).To(Succeed())
		})
	})

	expectPending := func(status provisioningv1.DPUStatus, reason string) string {
		GinkgoHelper()
		Expect(status.Phase).To(Equal(provisioningv1.DPUUpgrade))
		cond := meta.FindStatusCondition(status.Conditions, provisioningv1.DPUCondUpgraded.String())
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(reason))
		return cond.Message
	}
	reconcilePending := func(reason string) string {
		GinkgoHelper()
		status, err := state.Upgrade(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		dpu.Status = status
		return expectPending(status, reason)
	}
	reportTargetVersion := func() {
		GinkgoHelper()
		dpu.Status.AgentStatus.Version = release.DPFVersion()
		status, err := state.Upgrade(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUConfig))
		Expect(meta.IsStatusConditionTrue(status.Conditions, provisioningv1.DPUCondUpgraded.String())).To(BeTrue())
	}
	getPod := func() *corev1.Pod {
		GinkgoHelper()
		pod := &corev1.Pod{}
		Expect(clusterClient.Get(ctx, podKey, pod)).To(Succeed())
		return pod
	}
	expectPodRemoved := func() {
		GinkgoHelper()
		pod := &corev1.Pod{}
		err := clusterClient.Get(ctx, podKey, pod)
		// Bound Pending Pods remain terminating without a kubelet in envtest.
		Expect(client.IgnoreNotFound(err)).To(Succeed())
		Expect(apierrors.IsNotFound(err) || !pod.DeletionTimestamp.IsZero()).To(BeTrue())
	}

	It("requires the Kamaji API Service for tenant clusters", func() {
		tenant := testutils.GetTestDPUCluster(dpu.Namespace, "upgrade-tenant")
		secret, err := testutils.GetFakeKamajiClusterSecretFromEnvtest(tenant, cfg)
		Expect(err).NotTo(HaveOccurred())
		createObject(secret)
		createObject(&tenant)
		dpu.Spec.Cluster = provisioningv1.K8sCluster{Namespace: tenant.Namespace, Name: tenant.Name}

		_, err = state.Upgrade(ctx, dpu, ctrlCtx)
		Expect(err).To(MatchError(ContainSubstring("Kamaji API Service")))
	})

	It("skips installation when the running agent is current", func() {
		reportTargetVersion()
		Expect(apierrors.IsNotFound(clusterClient.Get(ctx, podKey, &corev1.Pod{}))).To(BeTrue())
	})

	It("runs the upgrader on the DPU and advances on the version report before Pod completion", func() {
		reconcilePending("UpgradeInProgress")
		pod := getPod()
		Expect(pod.Annotations[specHashAnnotation]).To(HavePrefix("sha256:"))
		Expect(pod.Spec.NodeName).To(Equal(cutil.GenerateNodeName(dpu)))
		Expect(pod.Spec.HostNetwork).To(BeTrue())
		Expect(pod.Spec.HostPID).To(BeTrue())
		Expect(pod.Spec.RestartPolicy).To(Equal(corev1.RestartPolicyOnFailure))
		Expect(pod.Spec.ImagePullSecrets).To(Equal(ctrlCtx.Options.ImagePullSecrets))
		Expect(pod.Spec.Tolerations).To(ContainElement(corev1.Toleration{Operator: corev1.TolerationOpExists}))
		Expect(pod.Spec.Containers).To(HaveLen(1))
		c := pod.Spec.Containers[0]
		Expect(c.Image).To(Equal(systemImageV1))
		Expect(c.Command).To(Equal([]string{"/dpu-agent-upgrader"}))
		Expect(c.Resources.Requests).To(BeEmpty())
		Expect(c.Resources.Limits).To(BeEmpty())
		Expect(c.TerminationMessagePolicy).To(Equal(corev1.TerminationMessageFallbackToLogsOnError))
		Expect(c.SecurityContext).NotTo(BeNil())
		Expect(c.SecurityContext.Privileged).To(Equal(ptr.To(true)))
		Expect(c.SecurityContext.RunAsUser).To(Equal(ptr.To(int64(0))))
		Expect(c.Args).To(ContainElements(
			"--dpu-name="+dpu.Name,
			"--dpu-namespace="+dpu.Namespace,
			"--dpu-uid="+string(dpu.UID),
			"--dpu-type=BlueField3",
			"--control-plane-mtu=1500",
			"--zero-trust-mode=false",
			"--bootstrap-kubeconfig=/var/lib/dpf/dpuagent/bootstrap-kubeconfig",
		))

		Expect(c.VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: "host-root", MountPath: "/host"}))
		Expect(pod.Spec.Volumes).To(ContainElement(corev1.Volume{
			Name:         "host-root",
			VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/", Type: ptr.To(corev1.HostPathDirectory)}},
		}))

		reportTargetVersion()
		expectPodRemoved()
	})

	It("waits for the agent after Pod success and reinstalls if the target image changes", func() {
		reconcilePending("UpgradeInProgress")
		pod := getPod()
		pod.Status.Phase = corev1.PodSucceeded
		Expect(clusterClient.Status().Update(ctx, pod)).To(Succeed())
		reconcilePending("WaitingForAgentVersion")

		DeferCleanup(release.SetDefaultsContentForTesting, defaults)
		release.SetDefaultsContentForTesting(bytes.Replace(defaults, []byte(systemImageV1), []byte(systemImageV2), 1))
		reconcilePending("UpgradePodRecreating")
		reconcilePending("UpgradeInProgress")
		Expect(getPod().Spec.Containers[0].Image).To(Equal(systemImageV2))
	})

	It("only retries failed Pods once they are 30 seconds old", func() {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.Now()}}
		retryAt := pod.CreationTimestamp.Add(30 * time.Second)
		pod.Status.Phase = corev1.PodFailed
		Expect(state.ShouldRetryFailedUpgradePod(pod, retryAt.Add(-time.Nanosecond))).To(BeFalse())
		Expect(state.ShouldRetryFailedUpgradePod(pod, retryAt)).To(BeTrue())
		for _, phase := range []corev1.PodPhase{corev1.PodPending, corev1.PodRunning, corev1.PodSucceeded} {
			pod.Status.Phase = phase
			Expect(state.ShouldRetryFailedUpgradePod(pod, retryAt)).To(BeFalse(), "phase %s", phase)
		}
	})

	It("reports upgrade container errors and ignores sidecar and recovered failures", func() {
		reconcilePending("UpgradeInProgress")
		pod := getPod()
		name := pod.Spec.Containers[0].Name
		cs := corev1.ContainerStatus{Name: name}
		checkStatus := func(reason string) string {
			GinkgoHelper()
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{cs}
			Expect(clusterClient.Status().Update(ctx, pod)).To(Succeed())
			return reconcilePending(reason)
		}

		cs.State.Waiting = &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "pull failed"}
		Expect(checkStatus("UpgradePodFailed")).To(ContainSubstring("ImagePullBackOff pull failed"))
		cs.RestartCount = 3
		cs.State.Waiting = &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}
		cs.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1, Message: "package database locked"}
		Expect(checkStatus("UpgradePodFailed")).To(And(ContainSubstring("package database locked"), ContainSubstring("restarts: 3")))

		cs.Name = "sidecar"
		checkStatus("UpgradeInProgress")
		cs.Name = name
		cs.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
		checkStatus("UpgradeInProgress")
	})

	It("reports eviction while waiting to replace a failed Pod", func() {
		reconcilePending("UpgradeInProgress")
		pod := getPod()
		pod.Status.Phase = corev1.PodFailed
		pod.Status.Reason = "Evicted"
		Expect(clusterClient.Status().Update(ctx, pod)).To(Succeed())
		Expect(reconcilePending("UpgradePodFailed")).To(ContainSubstring("Evicted"))
	})

	DescribeTable("replaces an outdated upgrade Pod", func(change func()) {
		reconcilePending("UpgradeInProgress")
		change()
		reconcilePending("UpgradePodRecreating")
		expectPodRemoved()
	},
		Entry("agent flags change", func() {
			dpu.Status.IdentityMode = ptr.To(provisioningv1.IdentityModeSpiffe)
		}),
		Entry("image pull secrets change", func() {
			ctrlCtx.Options.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "new-regcred"}}
		}),
	)

	DescribeTable("rejects a failed flavor dry-run before creating a Pod", func(rejection error, retry bool) {
		ctrlCtx.Client = flavorAdmissionClient{Client: k8sClient, err: rejection}
		status, err := state.Upgrade(ctx, dpu, ctrlCtx)
		if retry {
			Expect(err).To(MatchError(rejection))
			expectPending(status, "ValidateDPUFlavorError")
		} else {
			Expect(err).NotTo(HaveOccurred())
			expectPending(status, "InvalidDPUFlavor")
		}
		Expect(apierrors.IsNotFound(clusterClient.Get(ctx, podKey, &corev1.Pod{}))).To(BeTrue())
	},
		Entry("invalid spec", apierrors.NewInvalid(schema.GroupKind{Kind: provisioningv1.DPUFlavorKind}, "flavor", nil), false),
		Entry("webhook rejection", apierrors.NewBadRequest("rejected"), false),
		Entry("transient error", errors.New("apiserver unavailable"), true),
	)

	It("removes the fixed-name Pod during DPU deletion regardless of its labels", func() {
		dpu.Spec.DPUNodeName = "missing-node"
		createObject(dpu)
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: podKey.Namespace, Name: podKey.Name},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "other", Image: "example.com/other"}}},
		}
		Expect(clusterClient.Create(ctx, pod)).To(Succeed())
		dpu.DeletionTimestamp = ptr.To(metav1.Now())
		status, err := state.Upgrade(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUDeleting))
		dpu.DeletionTimestamp = nil
		ctrlCtx.DPUInProvisioningMap = dutil.NewDPUInProvisioningMap(10)
		ctrlCtx.ClusterAllocator = &noOpAllocator{}
		_, err = state.Deleting(ctx, dpu, ctrlCtx)
		Expect(err).NotTo(HaveOccurred())
		expectPodRemoved()
	})
})
