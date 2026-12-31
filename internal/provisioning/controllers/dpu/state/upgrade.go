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

package state

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/digest"
	"github.com/nvidia/doca-platform/internal/provisioning/constants"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/cloudinit"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/internal/release"
	"github.com/nvidia/doca-platform/pkg/dpucluster"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	upgradeContainerName      = "dpu-agent-upgrader"
	upgradePodRecreating      = "UpgradePodRecreating"
	upgradeSpecHashAnnotation = cutil.DPUProvisioningPrefix + "upgrade-spec-hash"
	upgradeHostRootVolumeName = "host-root"

	// Limit how often the controller replaces Pods that are repeatedly evicted.
	failedUpgradePodRecreateBackoff = 30 * time.Second
)

func upgradePodKey(dpu *provisioningv1.DPU) crclient.ObjectKey {
	return crclient.ObjectKey{Namespace: dpu.Namespace, Name: dpu.Name + "-upgrade"}
}

// Upgrade waits for the running agent to report the target version, even if
// package installation has already succeeded.
func Upgrade(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext) (provisioningv1.DPUStatus, error) {
	state := dpu.Status.DeepCopy()
	if !dpu.DeletionTimestamp.IsZero() {
		state.Phase = provisioningv1.DPUDeleting
		return *state, nil
	}
	condition, err := reconcileUpgrade(ctx, dpu, ctrlCtx)
	if condition.Status == metav1.ConditionTrue {
		state.Phase = provisioningv1.DPUConfig
	}
	cutil.SetDPUCondition(state, condition)
	return *state, err
}

func reconcileUpgrade(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext) (*metav1.Condition, error) {
	fail := func(reason string, err error) (*metav1.Condition, error) {
		return upgradedFalseCondition(reason, err.Error()), err
	}
	if dpu.Status.AgentStatus != nil && dpu.Status.AgentStatus.Version == release.DPFVersion() {
		if err := deleteUpgradePod(ctx, ctrlCtx.Client, dpu); err != nil {
			return fail("DeleteUpgradePodError", fmt.Errorf("failed to delete upgrade pod: %w", err))
		}
		return cutil.DPUCondition(provisioningv1.DPUCondUpgraded, "", ""), nil
	}

	cluster, err := clientForDPUCluster(ctx, ctrlCtx.Client, dpu)
	if err != nil {
		return fail("GetDPUClusterClientError", fmt.Errorf("get DPU cluster client: %w", err))
	}
	if cluster == nil {
		return fail("DPUClusterNotFound", fmt.Errorf("DPU %s has no assigned DPUCluster or the cluster was deleted", dpu.Name))
	}

	key := upgradePodKey(dpu)
	pod := &corev1.Pod{}
	if err := cluster.Get(ctx, key, pod); err != nil {
		if !apierrors.IsNotFound(err) {
			return fail("GetUpgradePodError", fmt.Errorf("get upgrade Pod %s: %w", key, err))
		}
		pod = nil
	}
	if pod != nil && !pod.DeletionTimestamp.IsZero() {
		return upgradedFalseCondition(upgradePodRecreating, "Waiting for previous upgrade Pod to terminate"), nil
	}
	if pod == nil {
		// Revalidate the stored flavor against the target release before each
		// installation, without repeating admission on every status poll.
		if err := validateDPUFlavorForUpgrade(ctx, ctrlCtx.Client, dpu); err != nil {
			if apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
				return upgradedFalseCondition("InvalidDPUFlavor", err.Error()), nil
			}
			return fail("ValidateDPUFlavorError", fmt.Errorf("validate DPUFlavor %s: %w", dpu.Spec.DPUFlavor, err))
		}
	}

	flags, err := cloudinit.ResolveDPUAgentFlags(ctx, ctrlCtx, dpu)
	if err != nil {
		return fail("RenderAgentFlagsError", fmt.Errorf("render dpuagent.conf flags: %w", err))
	}
	desired, err := buildUpgradePod(dpu, ctrlCtx.Options.ImagePullSecrets, flags)
	if err != nil {
		return fail("BuildUpgradePodError", err)
	}
	if pod == nil {
		if err := cluster.Create(ctx, desired); err != nil {
			return fail("CreateUpgradePodError", fmt.Errorf("create upgrade Pod %s: %w", key, err))
		}
		log.FromContext(ctx).Info("Created dpu-agent upgrade Pod", "pod", key, "image", desired.Spec.Containers[0].Image)
		pod = desired
	} else if pod.Annotations[upgradeSpecHashAnnotation] != desired.Annotations[upgradeSpecHashAnnotation] || ShouldRetryFailedUpgradePod(pod, time.Now()) {
		if err := cluster.Delete(ctx, pod); crclient.IgnoreNotFound(err) != nil {
			return fail("DeleteUpgradePodError", err)
		}
		return upgradedFalseCondition(upgradePodRecreating, "Recreating failed or outdated upgrade Pod"), nil
	}
	return upgradePodCondition(pod), nil
}

func validateDPUFlavorForUpgrade(ctx context.Context, c crclient.Client, dpu *provisioningv1.DPU) error {
	flavor := &provisioningv1.DPUFlavor{}
	if err := c.Get(ctx, crclient.ObjectKey{Namespace: dpu.Namespace, Name: dpu.Spec.DPUFlavor}, flavor); err != nil {
		return err
	}
	probe := &provisioningv1.DPUFlavor{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "dpuflavor-upgrade-probe-",
			Namespace:    flavor.Namespace,
		},
		Spec: *flavor.Spec.DeepCopy(),
	}
	return c.Create(ctx, probe, crclient.DryRunAll)
}

func buildUpgradePod(dpu *provisioningv1.DPU, imagePullSecrets []corev1.LocalObjectReference, args []string) (*corev1.Pod, error) {
	defaults := release.NewDefaults()
	if err := defaults.Parse(); err != nil {
		return nil, fmt.Errorf("load release defaults for dpu-agent upgrade: %w", err)
	}
	hostRootType := corev1.HostPathDirectory

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      upgradePodKey(dpu).Name,
			Namespace: dpu.Namespace,
			Labels: map[string]string{
				cutil.ProvisioningComponentLabelKey: "dpu-agent-upgrade",
				cutil.LabelDPUName:                  dpu.Name,
				cutil.LabelDPUNamespace:             dpu.Namespace,
			},
		},
		Spec: corev1.PodSpec{
			NodeName:         cutil.GenerateNodeName(dpu),
			HostNetwork:      true,
			HostPID:          true,
			RestartPolicy:    corev1.RestartPolicyOnFailure,
			ImagePullSecrets: imagePullSecrets,
			Tolerations: []corev1.Toleration{
				{
					Operator: corev1.TolerationOpExists,
				},
			},
			Containers: []corev1.Container{
				{
					Name:                     upgradeContainerName,
					Image:                    defaults.DPFSystemImage,
					Command:                  []string{"/dpu-agent-upgrader"},
					Args:                     args,
					TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
					SecurityContext: &corev1.SecurityContext{
						Privileged: ptr.To(true),
						RunAsUser:  ptr.To(int64(0)),
					},
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      upgradeHostRootVolumeName,
							MountPath: constants.DPUAgentUpgradeHostRoot,
						},
					},
				},
			},
			Volumes: []corev1.Volume{
				{
					Name: upgradeHostRootVolumeName,
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{
							Path: "/",
							Type: &hostRootType,
						},
					},
				},
			},
		},
	}

	// Hash the desired spec before the API server applies defaults such as resource requests.
	specHash := digest.FromObjects(pod.Spec)
	if specHash == "" {
		return nil, fmt.Errorf("failed to hash upgrade Pod spec")
	}
	pod.Annotations = map[string]string{upgradeSpecHashAnnotation: specHash.String()}
	return pod, nil
}

// ShouldRetryFailedUpgradePod reports whether a failed Pod is old enough to be replaced.
// OnFailure restarts containers only while the Pod is nonterminal.
func ShouldRetryFailedUpgradePod(pod *corev1.Pod, now time.Time) bool {
	return pod.Status.Phase == corev1.PodFailed && now.Sub(pod.CreationTimestamp.Time) >= failedUpgradePodRecreateBackoff
}

func upgradedFalseCondition(reason, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:    provisioningv1.DPUCondUpgraded.String(),
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	}
}

func upgradePodCondition(pod *corev1.Pod) *metav1.Condition {
	if pod.Status.Phase == corev1.PodSucceeded {
		return upgradedFalseCondition("WaitingForAgentVersion", "Waiting for the new agent to report its version")
	}
	if pod.Status.Phase == corev1.PodFailed {
		return upgradedFalseCondition("UpgradePodFailed", cmp.Or(strings.TrimSpace(pod.Status.Message), pod.Status.Reason, "Upgrade Pod failed"))
	}

	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name != upgradeContainerName || cs.State.Running != nil {
			continue
		}
		// CrashLoopBackOff carries the install error in the previous termination.
		for _, term := range []*corev1.ContainerStateTerminated{cs.State.Terminated, cs.LastTerminationState.Terminated} {
			if term != nil && term.ExitCode != 0 {
				detail := cmp.Or(strings.TrimSpace(term.Message), term.Reason, fmt.Sprintf("exit code %d", term.ExitCode))
				return upgradedFalseCondition("UpgradePodFailed", fmt.Sprintf("Upgrade container failed (restarts: %d, retrying): %s", cs.RestartCount, detail))
			}
		}
		if waiting := cs.State.Waiting; waiting != nil {
			switch waiting.Reason {
			case "", "ContainerCreating", "PodInitializing":
			default:
				return upgradedFalseCondition("UpgradePodFailed", strings.TrimSpace(waiting.Reason+" "+waiting.Message))
			}
		}
	}
	return upgradedFalseCondition("UpgradeInProgress", "The upgrade is in progress")
}

// clientForDPUCluster returns nil if the DPU is unassigned or its cluster is gone.
// Cleanup can skip either case, but an upgrade needs a live cluster.
func clientForDPUCluster(ctx context.Context, c crclient.Client, dpu *provisioningv1.DPU) (crclient.Client, error) {
	if dpu.Spec.Cluster.Name == "" {
		return nil, nil
	}
	key := crclient.ObjectKey{Namespace: dpu.Spec.Cluster.Namespace, Name: dpu.Spec.Cluster.Name}
	dc := &provisioningv1.DPUCluster{}
	if err := c.Get(ctx, key, dc); err != nil {
		return nil, crclient.IgnoreNotFound(err)
	}
	return dpucluster.NewConfig(c, dc).Client(ctx, dpucluster.ClientOptionInClusterEndpoint{Enabled: true})
}

func deleteUpgradePod(ctx context.Context, c crclient.Client, dpu *provisioningv1.DPU) error {
	cluster, err := clientForDPUCluster(ctx, c, dpu)
	if err != nil || cluster == nil {
		return err
	}
	key := upgradePodKey(dpu)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	return crclient.IgnoreNotFound(cluster.Delete(ctx, pod))
}
