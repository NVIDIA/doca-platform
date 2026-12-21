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

package util

import (
	"context"
	"fmt"
	"regexp"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/events"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/pkg/dpucluster"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// maxRenewalMargin caps the renewal margin: enough runway for a few rotation
// retries (1m failure backoff), clock skew and reconcile latency without
// renewing hours before expiry on large TTLs.
const maxRenewalMargin = 2 * time.Minute

// renewalFailureBackoff re-arms renew-not-before after a failed rotation so a
// broken path (e.g. unreachable DPU cluster) does not emit events every reconcile
const renewalFailureBackoff = time.Minute

// joinTokenRenewalTimeout bounds all DPU-cluster calls made while renewing:
// the tenant clients are built without a request timeout, and the generated
// join command builds its own clients, so a hung DPU cluster API must not be
// able to hold a provisioning worker indefinitely.
const joinTokenRenewalTimeout = 30 * time.Second

// joinTokenPattern matches the kubeadm bootstrap token (token-id.token-secret)
// embedded in the stored join command. Same format the mock dpu-agent parses.
var joinTokenPattern = regexp.MustCompile(`--token[= ]+([a-z0-9]{6})\.[a-z0-9]{16}`)

// renewalMargin returns how long before token expiration renewal kicks in:
// runway for controller restarts and clock skew, scaled down for small TTLs so
// test-scale TTLs don't rotate every reconcile.
func renewalMargin(ttl time.Duration) time.Duration {
	return min(maxRenewalMargin, ttl/2)
}

// joinTokenID extracts the token-id from a stored kubeadm join command.
// Returns an error when the command holds no (well-formed) token, in which
// case renewal must mint a fresh token and rewrite the command.
func joinTokenID(joinCommand string) (string, error) {
	m := joinTokenPattern.FindStringSubmatch(joinCommand)
	if m == nil {
		return "", fmt.Errorf("no bootstrap token found in join command")
	}
	return m[1], nil
}

// joinTokenConsumerLive reports whether an agent able to read the join Secret
// can exist: the agent has reported at least once, or a bootstrap-token DPU is
// still within the baked-in agent token's validity window since PrepareBFB
// (SPIFFE DPUs have no baked token, so they get no window). prepared is the
// DPU's BFBPrepared condition, already known True by the caller.
func joinTokenConsumerLive(dpu *provisioningv1.DPU, prepared *metav1.Condition, now time.Time) bool {
	if dpu.Status.AgentStatus != nil && dpu.Status.AgentStatus.LastStartupTime != nil {
		return true
	}
	if !cutil.IsBootstrapTokenDPU(dpu) {
		return false
	}
	return now.Sub(prepared.LastTransitionTime.Time) < cutil.AgentBootstrapTokenExpiration
}

// EnsureFreshJoinToken renews (rotates) the DPU's node-join bootstrap token
// while a join is still pending and consumable. Rotation replaces the token
// in the DPU cluster and rewrites the stored join command, which the DPU
// agent picks up on its next retry.
// The returned error is informational only: callers must not fail the
// reconcile on it (the DPU is no worse off than without renewal).
// nextPhase is the phase the DPU is transitioning into; renewal is skipped
// when it is Error.
func EnsureFreshJoinToken(ctx context.Context, ctrlCtx *ControllerContext, dpu *provisioningv1.DPU, nextPhase provisioningv1.DPUPhase) error {
	if !dpu.DeletionTimestamp.IsZero() {
		return nil
	}
	if nextPhase == provisioningv1.DPUError {
		return nil
	}
	now := time.Now()

	// The join Secret can only exist once PrepareBFB succeeded; skip earlier
	// phases without paying for the Secret GET.
	_, prepared := cutil.GetDPUCondition(&dpu.Status, provisioningv1.DPUCondBFBPrepared.String())
	if prepared == nil || prepared.Status != metav1.ConditionTrue {
		return nil
	}

	joinSecret := &corev1.Secret{}
	joinSecretKey := client.ObjectKey{Namespace: dpu.Namespace, Name: cutil.KubeadmJoinSecretName(dpu.Name)}
	if err := ctrlCtx.UncachedReader().Get(ctx, joinSecretKey, joinSecret); err != nil {
		if apierrors.IsNotFound(err) {
			// Nothing pending to join.
			return nil
		}
		return fmt.Errorf("getting kubeadm join secret: %w", err)
	}

	// The Secret exists but renewal only makes sense with a live consumer:
	// an agent able to read the join Secret (already contacted, or still
	// inside the baked-in agent-token window since PrepareBFB).
	if !joinTokenConsumerLive(dpu, prepared, now) {
		return nil
	}

	if rnb, ok := joinSecret.Annotations[provisioningv1.AnnotationNodeJoinTokenRenewNotBefore]; ok {
		if t, err := time.Parse(time.RFC3339, rnb); err == nil && t.After(now) {
			return nil
		}
	}

	ttl := ctrlCtx.Options.NodeJoinTokenTTL
	if ttl <= 0 {
		ttl = DefaultNodeJoinTokenTTL
	}
	margin := renewalMargin(ttl)

	dc := &provisioningv1.DPUCluster{}
	if err := ctrlCtx.Get(ctx, client.ObjectKey{Namespace: dpu.Spec.Cluster.Namespace, Name: dpu.Spec.Cluster.Name}, dc); err != nil {
		// Back off via the Secret annotation so a broken DPUCluster reference
		// does not produce an event and a log line on every reconcile.
		rearmJoinSecretRenewNotBefore(ctx, ctrlCtx, joinSecret, now.Add(renewalFailureBackoff))
		return fmt.Errorf("getting DPUCluster for join token renewal: %w", err)
	}

	// The tenant client is built once for the token inspection; rebuilds would
	// re-read the cluster kubeconfig secrets.
	renewCtx, cancel := context.WithTimeout(ctx, joinTokenRenewalTimeout)
	defer cancel()
	dpuClusterClient, err := dpucluster.NewConfig(ctrlCtx.Client, dc).Client(renewCtx, dpucluster.ClientOptionInClusterEndpoint{Enabled: true})
	if err != nil {
		rearmJoinSecretRenewNotBefore(ctx, ctrlCtx, joinSecret, now.Add(renewalFailureBackoff))
		return fmt.Errorf("building DPU cluster client for join token renewal: %w", err)
	}

	renew, rearm, err := needsRotation(renewCtx, dpuClusterClient, joinSecret, margin, now)
	if err != nil {
		rearmJoinSecretRenewNotBefore(ctx, ctrlCtx, joinSecret, now.Add(renewalFailureBackoff))
		return err
	}
	if !renew {
		rearmJoinSecretRenewNotBefore(ctx, ctrlCtx, joinSecret, rearm)
		return nil
	}

	if err := rotateJoinToken(renewCtx, ctrlCtx, dpuClusterClient, dc, dpu, joinSecret, margin); err != nil {
		rearmJoinSecretRenewNotBefore(ctx, ctrlCtx, joinSecret, now.Add(renewalFailureBackoff))
		return err
	}
	return nil
}

// needsRotation inspects the referenced bootstrap token in the DPU cluster and
// reports whether to rotate, and, if not, when to reconsider. Only the token
// referenced by the join command counts: PrepareBFB retries leave orphan
// tokens with later expirations than the referenced one.
func needsRotation(ctx context.Context, dpuClusterClient client.Client, joinSecret *corev1.Secret, margin time.Duration, now time.Time) (renew bool, rearm time.Time, err error) {
	tokenID, err := joinTokenID(string(joinSecret.Data["join"]))
	if err != nil {
		return true, time.Time{}, nil
	}
	token := &corev1.Secret{}
	err = dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: metav1.NamespaceSystem, Name: "bootstrap-token-" + tokenID}, token)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Expired tokens are garbage-collected by the tenant's kubeadm
			// tokencleaner; a missing referenced token always means renew.
			return true, time.Time{}, nil
		}
		return false, time.Time{}, fmt.Errorf("getting referenced join token %s: %w", tokenID, err)
	}
	expiration, err := time.Parse(time.RFC3339, string(token.Data["expiration"]))
	if err != nil {
		return true, time.Time{}, nil
	}
	if expiration.Sub(now) <= margin {
		return true, time.Time{}, nil
	}
	return false, expiration.Add(-margin), nil
}

// rotateJoinToken renews the referenced node-join token and rewrites the join
// Secret to point at it, recording the rotation via an event and a log line
// carrying the token-id only. The command may reference a still-valid token
// minted by an earlier attempt instead of a fresh mint (the generator reuses
// such tokens), so the next check is paced from the referenced token's real
// expiration. Superseded tokens are left for the tenant's kubeadm
// tokencleaner: renewal only fires within the renewal margin of expiry, so
// they lose their validity soon afterwards anyway.
func rotateJoinToken(ctx context.Context, ctrlCtx *ControllerContext, dpuClusterClient client.Client, dc *provisioningv1.DPUCluster, dpu *provisioningv1.DPU, joinSecret *corev1.Secret, margin time.Duration) error {
	logger := log.FromContext(ctx)

	joinCommand, err := ctrlCtx.JoinCommandGenerator.GenerateJoinCommand(ctx, dc, dpu)
	if err != nil {
		return fmt.Errorf("generating fresh join command: %w", err)
	}
	newTokenID, err := joinTokenID(joinCommand)
	if err != nil {
		return fmt.Errorf("parsing freshly generated join command: %w", err)
	}
	newToken := &corev1.Secret{}
	if err := dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: metav1.NamespaceSystem, Name: "bootstrap-token-" + newTokenID}, newToken); err != nil {
		return fmt.Errorf("getting rotated join token %s: %w", newTokenID, err)
	}
	expiration, err := time.Parse(time.RFC3339, string(newToken.Data["expiration"]))
	if err != nil {
		return fmt.Errorf("parsing rotated join token %s expiration: %w", newTokenID, err)
	}

	base := joinSecret.DeepCopy()
	if joinSecret.Data == nil {
		joinSecret.Data = map[string][]byte{}
	}
	joinSecret.Data["join"] = []byte(joinCommand)
	if joinSecret.Annotations == nil {
		joinSecret.Annotations = map[string]string{}
	}
	joinSecret.Annotations[provisioningv1.AnnotationNodeJoinTokenRenewNotBefore] = expiration.Add(-margin).Format(time.RFC3339)
	if err := ctrlCtx.Patch(ctx, joinSecret, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("patching kubeadm join secret with fresh join command: %w", err)
	}

	ctrlCtx.Recorder.Event(dpu, corev1.EventTypeNormal, events.EventNodeJoinTokenRenewedReason,
		fmt.Sprintf("node-join bootstrap token rotated (id %s)", newTokenID))
	logger.Info("Node-join bootstrap token rotated", "tokenID", newTokenID)
	return nil
}

// rearmJoinSecretRenewNotBefore sets the renew-not-before annotation with a
// scoped patch, best-effort (the caller's primary outcome stands either way).
func rearmJoinSecretRenewNotBefore(ctx context.Context, ctrlCtx *ControllerContext, joinSecret *corev1.Secret, renewNotBefore time.Time) {
	base := joinSecret.DeepCopy()
	if joinSecret.Annotations == nil {
		joinSecret.Annotations = map[string]string{}
	}
	joinSecret.Annotations[provisioningv1.AnnotationNodeJoinTokenRenewNotBefore] = renewNotBefore.Format(time.RFC3339)
	if err := ctrlCtx.Patch(ctx, joinSecret, client.MergeFrom(base)); err != nil {
		log.FromContext(ctx).Info("Failed to re-arm renew-not-before annotation", "error", err.Error())
	}
}
