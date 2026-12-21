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
	"fmt"
	"regexp"
	"testing"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/events"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// renewalFixture holds the objects an EnsureFreshJoinToken test drives.
type renewalFixture struct {
	dpu        *provisioningv1.DPU
	joinSecret *corev1.Secret
}

// newRenewalFixture creates a DPUCluster (+ fake kamaji secret) and an
// in-memory DPU pointing at it; join/token objects are created per scenario.
func newRenewalFixture(t *testing.T, name string) *renewalFixture {
	t.Helper()
	g := NewWithT(t)

	dc := utils.GetTestStaticDPUCluster("default", name+"-cluster")
	kamajiSecret, err := utils.GetFakeKamajiClusterSecretFromEnvtest(dc, cfg)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(testClient.Create(ctx, &dc)).To(Succeed())
	g.Expect(testClient.Create(ctx, kamajiSecret)).To(Succeed())
	t.Cleanup(func() {
		g.Expect(utils.CleanupAndWait(ctx, testClient, &dc)).To(Succeed())
		g.Expect(utils.CleanupAndWait(ctx, testClient, kamajiSecret)).To(Succeed())
	})

	dpu := &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
		Spec: provisioningv1.DPUSpec{
			Cluster: provisioningv1.K8sCluster{
				Name:      dc.Name,
				Namespace: dc.Namespace,
			},
		},
	}
	return &renewalFixture{dpu: dpu}
}

// createJoinSecret creates the management-cluster kubeadm-join Secret holding
// the given join command and annotations.
func (f *renewalFixture) createJoinSecret(t *testing.T, command string, annotations map[string]string) {
	t.Helper()
	g := NewWithT(t)
	f.joinSecret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        cutil.KubeadmJoinSecretName(f.dpu.Name),
			Namespace:   f.dpu.Namespace,
			Annotations: annotations,
		},
		Data: map[string][]byte{"join": []byte(command)},
	}
	g.Expect(testClient.Create(ctx, f.joinSecret)).To(Succeed())
	t.Cleanup(func() {
		g.Expect(client.IgnoreNotFound(testClient.Delete(ctx, f.joinSecret))).To(Succeed())
	})
}

// createNodeJoinToken creates a labeled bootstrap-token Secret in kube-system
// (the "DPU cluster" side, envtest acting as both clusters) with the given
// token ID and expiration.
func (f *renewalFixture) createNodeJoinToken(t *testing.T, tokenID string, expiration time.Time) {
	t.Helper()
	g := NewWithT(t)
	token := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("bootstrap-token-%s", tokenID),
			Namespace: metav1.NamespaceSystem,
			Labels: map[string]string{
				cutil.LabelDPUName:      f.dpu.Name,
				cutil.LabelDPUNamespace: f.dpu.Namespace,
			},
		},
		Type: corev1.SecretTypeBootstrapToken,
		StringData: map[string]string{
			"token-id":                       tokenID,
			"token-secret":                   "0123456789abcdef",
			"usage-bootstrap-authentication": "true",
			"expiration":                     expiration.Format(time.RFC3339),
		},
	}
	g.Expect(testClient.Create(ctx, token)).To(Succeed())
	t.Cleanup(func() {
		g.Expect(client.IgnoreNotFound(testClient.Delete(ctx, token))).To(Succeed())
	})
}

// staleJoinCommand references bootstrap token "aaaaaa", the ID the fixture's
// expired token Secrets use.
var joinTokenFullRe = regexp.MustCompile(`[a-z0-9]{6}\.[a-z0-9]{16}`)

const staleJoinCommand = "kubeadm join 1.2.3.4:6443 --token aaaaaa.0123456789abcdef"

// getJoinSecret returns the current stored join Secret.
func (f *renewalFixture) getJoinSecret(t *testing.T) *corev1.Secret {
	t.Helper()
	g := NewWithT(t)
	secret := &corev1.Secret{}
	g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(f.joinSecret), secret)).To(Succeed())
	return secret
}

// labeledTokenIDs lists the token IDs of the DPU's labeled bootstrap tokens
// in kube-system.
func (f *renewalFixture) labeledTokenIDs(t *testing.T) []string {
	t.Helper()
	g := NewWithT(t)
	secretList := &corev1.SecretList{}
	g.Expect(testClient.List(ctx, secretList,
		client.InNamespace(metav1.NamespaceSystem),
		client.MatchingLabels{
			cutil.LabelDPUName:      f.dpu.Name,
			cutil.LabelDPUNamespace: f.dpu.Namespace,
		},
	)).To(Succeed())
	ids := make([]string, 0, len(secretList.Items))
	for i := range secretList.Items {
		if secretList.Items[i].Type == corev1.SecretTypeBootstrapToken {
			ids = append(ids, string(secretList.Items[i].Data["token-id"]))
		}
	}
	return ids
}

// newRenewalContext builds a ControllerContext with a recorder and the given
// token TTL; the generator mints real tokens against envtest.
func newRenewalContext(t *testing.T, recorder *record.FakeRecorder, ttl time.Duration) *ControllerContext {
	t.Helper()
	return &ControllerContext{
		Client: testClient,
		JoinCommandGenerator: &KubeadmBootstrapTokenGenerator{
			Client:   testClient,
			TokenTTL: ttl,
		},
		Recorder: recorder,
		Options: DPUOptions{
			NodeJoinTokenTTL: ttl,
		},
	}
}

// markAgentContacted makes the liveness gate pass: the BFBPrepared condition
// (PrepareBFB ran, so the join Secret can exist) plus an agent status report.
func (f *renewalFixture) markAgentContacted() {
	f.markBFBPrepared(time.Hour)
	f.dpu.Status.AgentStatus = &provisioningv1.AgentStatus{
		LastStartupTime: ptr.To(metav1.Now()),
	}
}

// markBFBPrepared sets the BFBPrepared condition with the given age.
func (f *renewalFixture) markBFBPrepared(age time.Duration) {
	f.dpu.Status.Conditions = []metav1.Condition{{
		Type:               provisioningv1.DPUCondBFBPrepared.String(),
		Status:             metav1.ConditionTrue,
		Reason:             "Prepared",
		Message:            "test fixture: PrepareBFB completed",
		LastTransitionTime: metav1.NewTime(time.Now().Add(-age)),
	}}
}

// drainEvents returns all currently buffered event strings.
func drainEvents(recorder *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-recorder.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

// TestEnsureFreshJoinToken covers the no-op gates and the rotation behavior of
// EnsureFreshJoinToken against envtest as both clusters.
func TestEnsureFreshJoinToken(t *testing.T) {
	ttl := 3 * time.Hour

	t.Run("no-op when DPU is deleting", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-deleting")
		f.dpu.DeletionTimestamp = ptr.To(metav1.Now())
		f.markAgentContacted()
		f.createJoinSecret(t, staleJoinCommand, nil)
		f.createNodeJoinToken(t, "aaaaaa", time.Now()) // already expired

		recorder := record.NewFakeRecorder(16)
		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, recorder, ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(f.labeledTokenIDs(t)).To(ConsistOf("aaaaaa"))
		g.Expect(drainEvents(recorder)).To(BeEmpty())
	})

	t.Run("no-op when next phase is Error", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-error")
		f.markAgentContacted()
		f.createJoinSecret(t, staleJoinCommand, nil)
		f.createNodeJoinToken(t, "aaaaaa", time.Now())

		recorder := record.NewFakeRecorder(16)
		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, recorder, ttl), f.dpu, provisioningv1.DPUError)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(f.labeledTokenIDs(t)).To(ConsistOf("aaaaaa"))
	})

	t.Run("no-op before PrepareBFB ran", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-notprepared")
		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, record.NewFakeRecorder(16), ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).NotTo(HaveOccurred())
	})

	t.Run("join secret absent is a no-op", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-nosecret")
		f.markAgentContacted()

		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, record.NewFakeRecorder(16), ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).NotTo(HaveOccurred())
	})

	t.Run("no-op while renew-not-before is in the future", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-rnb")
		f.markAgentContacted()
		f.createJoinSecret(t, staleJoinCommand, map[string]string{
			provisioningv1.AnnotationNodeJoinTokenRenewNotBefore: time.Now().Add(time.Hour).Format(time.RFC3339),
		})
		f.createNodeJoinToken(t, "aaaaaa", time.Now()) // expired but gate holds

		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, record.NewFakeRecorder(16), ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(f.labeledTokenIDs(t)).To(ConsistOf("aaaaaa"))
	})

	t.Run("no rotation for an uncontacted bootstrap DPU past the agent token window", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-tooold")
		f.markBFBPrepared(5 * time.Hour) // agent never contacted, 4h window closed
		f.createJoinSecret(t, staleJoinCommand, nil)
		f.createNodeJoinToken(t, "aaaaaa", time.Now())

		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, record.NewFakeRecorder(16), ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(f.labeledTokenIDs(t)).To(ConsistOf("aaaaaa"))
	})

	t.Run("rotation renews an uncontacted bootstrap DPU inside the 4h window", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-infresh")
		f.markBFBPrepared(time.Hour)
		f.createJoinSecret(t, staleJoinCommand, nil)
		f.createNodeJoinToken(t, "aaaaaa", time.Now())

		recorder := record.NewFakeRecorder(16)
		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, recorder, ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).NotTo(HaveOccurred())

		ids := f.labeledTokenIDs(t)
		// The superseded token is left for the tenant's kubeadm tokencleaner;
		// the join command now references the freshly minted one.
		g.Expect(ids).To(ContainElement("aaaaaa"))
		g.Expect(ids).To(HaveLen(2))
		g.Expect(string(f.getJoinSecret(t).Data["join"])).NotTo(ContainSubstring("--token aaaaaa."))
		g.Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring(events.EventNodeJoinTokenRenewedReason)))
	})

	t.Run("rotation adopts a still-valid unreferenced token instead of minting", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-orphan")
		f.markAgentContacted()
		f.createJoinSecret(t, staleJoinCommand, nil)
		f.createNodeJoinToken(t, "aaaaaa", time.Now())
		// Orphan left by an earlier failed attempt: already a valid token for
		// this DPU, so rotation references it rather than minting another one.
		orphanExp := time.Now().Add(2 * time.Hour)
		f.createNodeJoinToken(t, "bbbbbb", orphanExp)

		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, record.NewFakeRecorder(16), ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).NotTo(HaveOccurred())

		g.Expect(f.labeledTokenIDs(t)).To(ConsistOf("aaaaaa", "bbbbbb"))
		g.Expect(string(f.getJoinSecret(t).Data["join"])).To(ContainSubstring("--token bbbbbb."))
		// The next check is paced from the adopted token's real expiration,
		// not from a fresh-mint TTL.
		rnb := f.getJoinSecret(t).Annotations[provisioningv1.AnnotationNodeJoinTokenRenewNotBefore]
		parsed, err := time.Parse(time.RFC3339, rnb)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(parsed).To(BeTemporally("~", orphanExp.Add(-renewalMargin(ttl)), 5*time.Second))
	})

	t.Run("healthy token re-arms renew-not-before without rotation", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-healthy")
		f.markAgentContacted()
		f.createJoinSecret(t, staleJoinCommand, nil)
		f.createNodeJoinToken(t, "aaaaaa", time.Now().Add(ttl))

		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, record.NewFakeRecorder(16), ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(f.labeledTokenIDs(t)).To(ConsistOf("aaaaaa"))
		rnb := f.getJoinSecret(t).Annotations[provisioningv1.AnnotationNodeJoinTokenRenewNotBefore]
		g.Expect(rnb).NotTo(BeEmpty())
		parsed, err := time.Parse(time.RFC3339, rnb)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(parsed).To(BeTemporally("~", time.Now().Add(ttl).Add(-renewalMargin(ttl)), 5*time.Second))
	})

	t.Run("no rotation when a contacted agent exists with a healthy token", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-quiet")
		f.markAgentContacted()
		f.createJoinSecret(t, staleJoinCommand, nil)
		f.createNodeJoinToken(t, "aaaaaa", time.Now().Add(ttl))

		recorder := record.NewFakeRecorder(16)
		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, recorder, ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(f.labeledTokenIDs(t)).To(ConsistOf("aaaaaa"))
		g.Expect(drainEvents(recorder)).To(BeEmpty())
	})

	// The dominant production trigger: the tenant tokencleaner already GC'd the
	// expired referenced token, so a NotFound must renew immediately.
	t.Run("renews when the referenced token was already garbage collected", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-gcd")
		f.markAgentContacted()
		f.createJoinSecret(t, staleJoinCommand, nil) // no token Secret at all

		recorder := record.NewFakeRecorder(16)
		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, recorder, ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).NotTo(HaveOccurred())
		ids := f.labeledTokenIDs(t)
		g.Expect(ids).To(HaveLen(1))
		g.Expect(string(f.getJoinSecret(t).Data["join"])).To(ContainSubstring("--token " + ids[0] + "."))
		g.Expect(drainEvents(recorder)).To(ContainElement(ContainSubstring(events.EventNodeJoinTokenRenewedReason)))
	})

	t.Run("SPIFFE DPU without contact does not get the 4h window", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-spiffe")
		f.dpu.Status.IdentityMode = ptr.To(provisioningv1.IdentityModeSpiffe)
		f.markBFBPrepared(time.Hour)
		f.createJoinSecret(t, staleJoinCommand, nil)
		f.createNodeJoinToken(t, "aaaaaa", time.Now())

		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, record.NewFakeRecorder(16), ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(f.labeledTokenIDs(t)).To(ConsistOf("aaaaaa"))
	})

	t.Run("rotation refreshes a malformed join command", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-malformed")
		f.markAgentContacted()
		f.createJoinSecret(t, "soup", nil)

		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, record.NewFakeRecorder(16), ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(string(f.getJoinSecret(t).Data["join"])).To(ContainSubstring("kubeadm join"))
	})

	t.Run("a referenced token without a valid expiration is renewed", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-noexpiry")
		f.markAgentContacted()
		f.createJoinSecret(t, staleJoinCommand, nil)
		token := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrap-token-aaaaaa",
				Namespace: metav1.NamespaceSystem,
				Labels: map[string]string{
					cutil.LabelDPUName:      f.dpu.Name,
					cutil.LabelDPUNamespace: f.dpu.Namespace,
				},
			},
			Type:       corev1.SecretTypeBootstrapToken,
			StringData: map[string]string{"token-id": "aaaaaa", "token-secret": "0123456789abcdef", "expiration": "not-a-time"},
		}
		g.Expect(testClient.Create(ctx, token)).To(Succeed())
		t.Cleanup(func() {
			g.Expect(client.IgnoreNotFound(testClient.Delete(ctx, token))).To(Succeed())
		})

		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, record.NewFakeRecorder(16), ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).NotTo(HaveOccurred())
		// The token with the unparseable expiration is superseded in the join
		// command and left for the tenant's tokencleaner.
		g.Expect(f.labeledTokenIDs(t)).To(ContainElement("aaaaaa"))
		g.Expect(string(f.getJoinSecret(t).Data["join"])).NotTo(ContainSubstring("--token aaaaaa."))
	})

	t.Run("a malformed renew-not-before annotation is tolerated and healed", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-badrnb")
		f.markAgentContacted()
		f.createJoinSecret(t, staleJoinCommand, map[string]string{
			provisioningv1.AnnotationNodeJoinTokenRenewNotBefore: "garbage",
		})
		f.createNodeJoinToken(t, "aaaaaa", time.Now())

		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, record.NewFakeRecorder(16), ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).NotTo(HaveOccurred())
		ids := f.labeledTokenIDs(t)
		g.Expect(ids).To(ContainElement("aaaaaa"))
		g.Expect(ids).To(HaveLen(2))
		g.Expect(string(f.getJoinSecret(t).Data["join"])).NotTo(ContainSubstring("--token aaaaaa."))
		// The annotation is healed to a valid timestamp by the rotation.
		rnb := f.getJoinSecret(t).Annotations[provisioningv1.AnnotationNodeJoinTokenRenewNotBefore]
		_, err = time.Parse(time.RFC3339, rnb)
		g.Expect(err).NotTo(HaveOccurred())
	})

	t.Run("missing DPUCluster returns an error without rotating anything", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-nodc")
		f.markAgentContacted()
		f.createJoinSecret(t, staleJoinCommand, nil)
		f.createNodeJoinToken(t, "aaaaaa", time.Now())
		f.dpu.Spec.Cluster = provisioningv1.K8sCluster{
			Name:      "no-such-cluster",
			Namespace: "default",
		}

		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, record.NewFakeRecorder(16), ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).To(HaveOccurred())
		g.Expect(f.labeledTokenIDs(t)).To(ConsistOf("aaaaaa"))
	})

	// Events and logs carry only the token ID, never the token secret.
	t.Run("events carry the token ID and never the token secret", func(t *testing.T) {
		g := NewWithT(t)
		f := newRenewalFixture(t, "renew-noleak")
		f.markAgentContacted()
		f.createJoinSecret(t, staleJoinCommand, nil)
		f.createNodeJoinToken(t, "aaaaaa", time.Now())

		recorder := record.NewFakeRecorder(16)
		err := EnsureFreshJoinToken(ctx, newRenewalContext(t, recorder, ttl), f.dpu, provisioningv1.DPUOSInstalling)
		g.Expect(err).NotTo(HaveOccurred())
		eventsOut := drainEvents(recorder)
		g.Expect(eventsOut).NotTo(BeEmpty())
		g.Expect(eventsOut).To(ContainElement(ContainSubstring(events.EventNodeJoinTokenRenewedReason)))
		// The rotation minted a new token secret; the event may carry its ID
		// but never the secret, and neither may carry the superseded secret.
		newCommand := string(f.getJoinSecret(t).Data["join"])
		newID, err := joinTokenID(newCommand)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(eventsOut).To(ContainElement(ContainSubstring("(id " + newID + ")")))
		newToken := joinTokenFullRe.FindStringSubmatch(newCommand)
		g.Expect(newToken).NotTo(BeNil())
		for _, e := range eventsOut {
			g.Expect(e).NotTo(ContainSubstring("0123456789abcdef"))
			g.Expect(e).NotTo(ContainSubstring(newToken[0]))
		}
	})
}
