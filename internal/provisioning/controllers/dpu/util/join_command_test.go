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
	"testing"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestGenerateJoinCommand(t *testing.T) {
	g := NewWithT(t)

	// Setup test resources
	namespace := "default"
	dpuCluster := utils.GetTestDPUCluster(namespace, "test-cluster")
	secret, err := utils.GetFakeKamajiClusterSecretFromEnvtest(dpuCluster, cfg)
	g.Expect(err).NotTo(HaveOccurred())

	dpu := &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-dpu",
			Namespace: "dpf-operator-system",
		},
	}

	// Create the DPUCluster and its secret
	g.Expect(testClient.Create(ctx, &dpuCluster)).To(Succeed())
	g.Expect(testClient.Create(ctx, secret)).To(Succeed())

	// Cleanup after test
	t.Cleanup(func() {
		g.Expect(utils.CleanupAndWait(ctx, testClient, &dpuCluster)).To(Succeed())
		g.Expect(utils.CleanupAndWait(ctx, testClient, secret)).To(Succeed())
	})

	t.Run("valid join command generation", func(t *testing.T) {
		g := NewWithT(t)
		generator := &KubeadmBootstrapTokenGenerator{Client: testClient, TokenTTL: 12 * time.Hour}
		cmd, err := generator.GenerateJoinCommand(ctx, &dpuCluster, dpu)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(cmd).NotTo(BeEmpty())
		// Verbose kubeadm output on join failure is published into status and
		// logs; keep the generated command at default verbosity.
		g.Expect(cmd).NotTo(ContainSubstring("--v=5"))

		secretList := &corev1.SecretList{}
		g.Expect(testClient.List(ctx, secretList,
			client.InNamespace("kube-system"),
			client.MatchingLabels{
				cutil.LabelDPUName:      dpu.Name,
				cutil.LabelDPUNamespace: dpu.Namespace,
			},
		)).To(Succeed())
		g.Expect(secretList.Items).To(HaveLen(1))
		g.Expect(secretList.Items[0].Type).To(Equal(corev1.SecretTypeBootstrapToken))
		expiresAt, err := time.Parse(time.RFC3339, string(secretList.Items[0].Data["expiration"]))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(expiresAt).To(BeTemporally("~", time.Now().Add(12*time.Hour), 5*time.Second))

		g.Expect(DeleteNodeJoinBootstrapTokens(ctx, testClient, dpu.Name, dpu.Namespace)).To(Succeed())
		g.Expect(testClient.List(ctx, secretList,
			client.InNamespace("kube-system"),
			client.MatchingLabels{
				cutil.LabelDPUName:      dpu.Name,
				cutil.LabelDPUNamespace: dpu.Namespace,
			},
		)).To(Succeed())
		g.Expect(secretList.Items).To(BeEmpty())
	})

	t.Run("skips non-bootstrap secrets with the same labels", func(t *testing.T) {
		g := NewWithT(t)
		generator := &KubeadmBootstrapTokenGenerator{Client: testClient}
		_, err := generator.GenerateJoinCommand(ctx, &dpuCluster, dpu)
		g.Expect(err).NotTo(HaveOccurred())

		bootstrapTokens := &corev1.SecretList{}
		g.Expect(testClient.List(ctx, bootstrapTokens,
			client.InNamespace("kube-system"),
			client.MatchingLabels{
				cutil.LabelDPUName:      dpu.Name,
				cutil.LabelDPUNamespace: dpu.Namespace,
			},
		)).To(Succeed())
		g.Expect(bootstrapTokens.Items).To(HaveLen(1))
		expiresAt, err := time.Parse(time.RFC3339, string(bootstrapTokens.Items[0].Data["expiration"]))
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(expiresAt).To(BeTemporally("~", time.Now().Add(DefaultNodeJoinTokenTTL), 5*time.Second))

		other := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "other-secret-with-dpu-labels",
				Namespace: "kube-system",
				Labels: map[string]string{
					cutil.LabelDPUName:      dpu.Name,
					cutil.LabelDPUNamespace: dpu.Namespace,
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{"key": []byte("value")},
		}
		g.Expect(testClient.Create(ctx, other)).To(Succeed())
		t.Cleanup(func() {
			_ = testClient.Delete(ctx, other)
		})

		g.Expect(DeleteNodeJoinBootstrapTokens(ctx, testClient, dpu.Name, dpu.Namespace)).To(Succeed())

		secretList := &corev1.SecretList{}
		g.Expect(testClient.List(ctx, secretList,
			client.InNamespace("kube-system"),
			client.MatchingLabels{
				cutil.LabelDPUName:      dpu.Name,
				cutil.LabelDPUNamespace: dpu.Namespace,
			},
		)).To(Succeed())
		g.Expect(secretList.Items).To(HaveLen(1))
		g.Expect(secretList.Items[0].Name).To(Equal(other.Name))
		g.Expect(secretList.Items[0].Type).To(Equal(corev1.SecretTypeOpaque))
	})

	t.Run("reuses a still-valid token instead of minting a new one", func(t *testing.T) {
		g := NewWithT(t)
		// A token minted by an earlier attempt that never got referenced.
		existing := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrap-token-cccccc",
				Namespace: "kube-system",
				Labels: map[string]string{
					cutil.LabelDPUName:      dpu.Name,
					cutil.LabelDPUNamespace: dpu.Namespace,
				},
			},
			Type: corev1.SecretTypeBootstrapToken,
			StringData: map[string]string{
				"token-id":                       "cccccc",
				"token-secret":                   "0123456789abcdef",
				"usage-bootstrap-authentication": "true",
				"expiration":                     time.Now().Add(2 * time.Hour).Format(time.RFC3339),
			},
		}
		g.Expect(testClient.Create(ctx, existing)).To(Succeed())
		t.Cleanup(func() {
			_ = testClient.Delete(ctx, existing)
		})

		generator := &KubeadmBootstrapTokenGenerator{Client: testClient}
		cmd, err := generator.GenerateJoinCommand(ctx, &dpuCluster, dpu)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(cmd).To(ContainSubstring("--token cccccc.0123456789abcdef"))

		// No new token was minted.
		secretList := &corev1.SecretList{}
		g.Expect(testClient.List(ctx, secretList,
			client.InNamespace("kube-system"),
			client.MatchingLabels{
				cutil.LabelDPUName:      dpu.Name,
				cutil.LabelDPUNamespace: dpu.Namespace,
			},
		)).To(Succeed())
		g.Expect(secretList.Items).To(HaveLen(1))
	})

	t.Run("mints a new token when existing ones are inside the renewal margin", func(t *testing.T) {
		g := NewWithT(t)
		// The only existing token dies before the margin — not reusable.
		existing := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrap-token-cccccc",
				Namespace: "kube-system",
				Labels: map[string]string{
					cutil.LabelDPUName:      dpu.Name,
					cutil.LabelDPUNamespace: dpu.Namespace,
				},
			},
			Type: corev1.SecretTypeBootstrapToken,
			StringData: map[string]string{
				"token-id":                       "cccccc",
				"token-secret":                   "0123456789abcdef",
				"usage-bootstrap-authentication": "true",
				"expiration":                     time.Now().Add(30 * time.Second).Format(time.RFC3339),
			},
		}
		g.Expect(testClient.Create(ctx, existing)).To(Succeed())
		t.Cleanup(func() {
			g.Expect(DeleteNodeJoinBootstrapTokens(ctx, testClient, dpu.Name, dpu.Namespace)).To(Succeed())
		})

		generator := &KubeadmBootstrapTokenGenerator{Client: testClient}
		cmd, err := generator.GenerateJoinCommand(ctx, &dpuCluster, dpu)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(cmd).NotTo(ContainSubstring("--token cccccc."))

		secretList := &corev1.SecretList{}
		g.Expect(testClient.List(ctx, secretList,
			client.InNamespace("kube-system"),
			client.MatchingLabels{
				cutil.LabelDPUName:      dpu.Name,
				cutil.LabelDPUNamespace: dpu.Namespace,
			},
		)).To(Succeed())
		g.Expect(secretList.Items).To(HaveLen(2))
	})

	t.Run("adopts the freshest usable candidate and skips unusable ones", func(t *testing.T) {
		g := NewWithT(t)
		labels := map[string]string{
			cutil.LabelDPUName:      dpu.Name,
			cutil.LabelDPUNamespace: dpu.Namespace,
		}
		mkToken := func(id string, exp time.Time, data map[string]string) *corev1.Secret {
			if data == nil {
				data = map[string]string{
					"token-id":                       id,
					"token-secret":                   "0123456789abcdef",
					"usage-bootstrap-authentication": "true",
					"expiration":                     exp.Format(time.RFC3339),
				}
			}
			return &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "bootstrap-token-" + id, Namespace: "kube-system", Labels: labels},
				Type:       corev1.SecretTypeBootstrapToken,
				StringData: data,
			}
		}
		// Eligible, but not the freshest.
		older := mkToken("aaaa11", time.Now().Add(time.Hour), nil)
		// Freshest usable — must be adopted.
		freshest := mkToken("bbbb22", time.Now().Add(2*time.Hour), nil)
		// Freshest of all, but missing usage-bootstrap-authentication — kubeadm
		// could not authenticate it.
		noUsage := mkToken("cccc33", time.Now().Add(3*time.Hour), map[string]string{
			"token-id":     "cccc33",
			"token-secret": "0123456789abcdef",
			"expiration":   time.Now().Add(3 * time.Hour).Format(time.RFC3339),
		})
		// Malformed expiration.
		badExp := mkToken("dddd44", time.Time{}, map[string]string{
			"token-id":                       "dddd44",
			"token-secret":                   "0123456789abcdef",
			"usage-bootstrap-authentication": "true",
			"expiration":                     "not-a-date",
		})
		for _, tok := range []*corev1.Secret{older, freshest, noUsage, badExp} {
			g.Expect(testClient.Create(ctx, tok)).To(Succeed())
		}
		t.Cleanup(func() {
			g.Expect(DeleteNodeJoinBootstrapTokens(ctx, testClient, dpu.Name, dpu.Namespace)).To(Succeed())
		})

		generator := &KubeadmBootstrapTokenGenerator{Client: testClient}
		cmd, err := generator.GenerateJoinCommand(ctx, &dpuCluster, dpu)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(cmd).To(ContainSubstring("--token bbbb22.0123456789abcdef"))
	})
}
