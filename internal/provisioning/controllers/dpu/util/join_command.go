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
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/pkg/dpucluster"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// NodeJoinCommandGenerator is an interface for generating join commands for DPU cluster nodes.
// The returned command must reference a bootstrap-token-<id> Secret that exists
// in the DPU cluster with a parseable RFC3339 "expiration" field: renewal reads
// it to pace the next rotation.
type NodeJoinCommandGenerator interface {
	GenerateJoinCommand(ctx context.Context, dc *provisioningv1.DPUCluster, dpu *provisioningv1.DPU) (string, error)
}

// KubeadmBootstrapTokenGenerator is a NodeJoinCommandGenerator that generates join commands following the kubeadm bootstrap token authentication method.
// It creates a bootstrap token secret and returns the join command.
// This join process is based on the kubeadm implementation.
// More details can be found in the kubeadm documentation:
// https://kubernetes.io/docs/reference/setup-tools/kubeadm/kubeadm-init/#bootstrap-token-authentication
type KubeadmBootstrapTokenGenerator struct {
	client.Client
	TokenTTL time.Duration
}

// DefaultNodeJoinTokenTTL is the default lifetime for a DPU kubeadm bootstrap token.
// It is used when DPFOperatorConfig.spec.provisioningController.nodeJoinTokenTTL is unset.
const DefaultNodeJoinTokenTTL = 3 * time.Hour

// GenerateJoinCommand generates a join command for a DPU cluster node.
// The bootstrap token Secret created in the DPU cluster is labeled with the DPU
// identity so it can be revoked after the node has joined.
// A still-valid token this DPU already owns is reused instead of minting a new
// one: a previous attempt that minted but could not persist the join command
// must not orphan a bootstrap-token Secret per retry.
func (s *KubeadmBootstrapTokenGenerator) GenerateJoinCommand(ctx context.Context, dc *provisioningv1.DPUCluster, dpu *provisioningv1.DPU) (string, error) {
	tokenTTL := s.TokenTTL
	if tokenTTL <= 0 {
		tokenTTL = DefaultNodeJoinTokenTTL
	}
	clusterConfig := dpucluster.NewConfig(s, dc)
	dpuClusterClient, err := clusterConfig.Client(ctx, dpucluster.ClientOptionInClusterEndpoint{Enabled: true})
	if err != nil {
		return "", err
	}

	id, secret, err := reusableJoinToken(ctx, dpuClusterClient, dpu, renewalMargin(tokenTTL), time.Now())
	if err != nil {
		return "", err
	}
	if id == "" {
		if id, secret, err = createJoinToken(ctx, dpuClusterClient, dpu, tokenTTL); err != nil {
			return "", err
		}
	}

	server, err := clusterConfig.Server(ctx)
	if err != nil {
		return "", err
	}
	// Strip the scheme (http:// or https://) from the host if present.
	// This is necessary because the join command expects a host without a scheme.
	server = strings.TrimPrefix(server, "https://")
	server = strings.TrimPrefix(server, "http://")

	// Construct the join command. Default verbosity only: join failure output
	// is published into the DPU status condition and agent logs, and with
	// --v=5 kubeadm logs can quote the token.
	joinCommand := fmt.Sprintf("kubeadm join %s --token %s.%s",
		server,
		id,
		secret)

	// Add the CA certificate hash to the join command.
	caCertHashes, err := clusterConfig.CACertHashes(ctx)
	if err != nil {
		return "", err
	}
	for _, hash := range caCertHashes {
		joinCommand += fmt.Sprintf(" --discovery-token-ca-cert-hash %s", hash)
	}

	return joinCommand, nil
}

// reusableJoinToken returns the token-id and token-secret of the freshest
// bootstrap token this DPU owns in the DPU cluster with more than margin of
// life left, or empty strings when none qualifies. The margin keeps a reused
// token from expiring before the renewal step would rotate it anyway.
func reusableJoinToken(ctx context.Context, dpuClusterClient client.Client, dpu *provisioningv1.DPU, margin time.Duration, now time.Time) (string, string, error) {
	secretList := &corev1.SecretList{}
	if err := dpuClusterClient.List(ctx, secretList,
		client.InNamespace(metav1.NamespaceSystem),
		client.MatchingLabels{
			cutil.LabelDPUName:      dpu.Name,
			cutil.LabelDPUNamespace: dpu.Namespace,
		},
	); err != nil {
		return "", "", fmt.Errorf("listing node-join bootstrap tokens for DPU %s/%s: %w", dpu.Namespace, dpu.Name, err)
	}
	bestID, bestSecret := "", ""
	var bestExp time.Time
	for i := range secretList.Items {
		token := &secretList.Items[i]
		id, secret := string(token.Data["token-id"]), string(token.Data["token-secret"])
		exp, err := time.Parse(time.RFC3339, string(token.Data["expiration"]))
		if token.Type != corev1.SecretTypeBootstrapToken ||
			token.DeletionTimestamp != nil ||
			token.Name != "bootstrap-token-"+id ||
			string(token.Data["usage-bootstrap-authentication"]) != "true" ||
			id == "" || secret == "" || err != nil || exp.Sub(now) <= margin || !exp.After(bestExp) {
			continue
		}
		bestID, bestSecret, bestExp = id, secret, exp
	}
	return bestID, bestSecret, nil
}

// createJoinToken mints a fresh bootstrap token in the DPU cluster and returns
// its token-id and token-secret.
func createJoinToken(ctx context.Context, dpuClusterClient client.Client, dpu *provisioningv1.DPU, tokenTTL time.Duration) (string, string, error) {
	// Generate a random 6 character string for the token ID.
	tokenID := make([]byte, 3)
	if _, err := rand.Read(tokenID); err != nil {
		return "", "", fmt.Errorf("failed to generate token ID: %w", err)
	}
	id := hex.EncodeToString(tokenID)

	// Generate a random 16 character string for the token secret.
	tokenSecret := make([]byte, 8)
	if _, err := rand.Read(tokenSecret); err != nil {
		return "", "", fmt.Errorf("failed to generate token secret: %w", err)
	}
	secret := hex.EncodeToString(tokenSecret)

	// Create the bootstrap token secret.
	bootstrapToken := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("bootstrap-token-%s", id),
			Namespace: metav1.NamespaceSystem,
			Labels: map[string]string{
				cutil.LabelDPUName:      dpu.Name,
				cutil.LabelDPUNamespace: dpu.Namespace,
			},
		},
		Type: corev1.SecretTypeBootstrapToken,
		StringData: map[string]string{
			// This group is created by default when using kamaji clusters.
			"auth-extra-groups": "system:bootstrappers:kubeadm:default-node-token",
			// The bootstrap token expires after the configured TTL.
			"expiration":                     time.Now().Add(tokenTTL).Format(time.RFC3339),
			"usage-bootstrap-authentication": "true",
			"usage-bootstrap-signing":        "true",
			"description":                    "Bootstrap token for DPU cluster node join",
			"token-id":                       id,
			"token-secret":                   secret,
		},
	}
	if err := dpuClusterClient.Create(ctx, bootstrapToken); err != nil {
		return "", "", fmt.Errorf("failed to create bootstrap token secret: %w", err)
	}
	return id, secret, nil
}

// DeleteNodeJoinBootstrapTokens deletes all node-join bootstrap token secrets in
// the DPU cluster kube-system that belong to the specified DPU (identified by labels).
// Only secrets of type SecretTypeBootstrapToken are deleted.
// dpuClusterClient must be a client for the DPU cluster, not the management cluster.
func DeleteNodeJoinBootstrapTokens(ctx context.Context, dpuClusterClient client.Client, dpuName, dpuNamespace string) error {
	selector := labels.SelectorFromSet(labels.Set{
		cutil.LabelDPUName:      dpuName,
		cutil.LabelDPUNamespace: dpuNamespace,
	})

	secretList := &corev1.SecretList{}
	if err := dpuClusterClient.List(ctx, secretList,
		client.InNamespace("kube-system"),
		client.MatchingLabelsSelector{Selector: selector},
	); err != nil {
		return fmt.Errorf("listing node-join bootstrap tokens for DPU %s/%s: %w", dpuNamespace, dpuName, err)
	}

	for i := range secretList.Items {
		s := &secretList.Items[i]
		if s.Type != corev1.SecretTypeBootstrapToken {
			continue
		}
		if err := dpuClusterClient.Delete(ctx, s); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("deleting node-join bootstrap token %s: %w", s.Name, err)
		}
	}
	return nil
}
