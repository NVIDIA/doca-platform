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

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	internalutils "github.com/nvidia/doca-platform/internal/utils"
	argov1 "github.com/nvidia/doca-platform/third_party/forked/argoproj/argo-cd/pkg/apis/application/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type argoCDServiceCheck struct {
	input         *systemTestInput
	cluster       *provisioningv1.DPUCluster
	argoNamespace string
	adminREST     *rest.Config
}

// ValidateArgoCDTenantService checks the Service endpoint, TLS and a fresh sync.
func ValidateArgoCDTenantService(ctx context.Context, input *systemTestInput) {
	if !input.hasDpuNodes() {
		Skip("Argo CD tenant API validation requires DPU nodes")
	}
	clusters, err := getKamajiDPUClusters(ctx, input.client, input.dpuClusters)
	Expect(err).NotTo(HaveOccurred())
	if len(clusters) == 0 {
		Skip("Argo CD tenant API validation requires a Kamaji DPUCluster")
	}
	operator, err := internalutils.GetDPFOperatorConfig(ctx, input.client)
	Expect(err).NotTo(HaveOccurred())
	for _, cluster := range clusters {
		key := client.ObjectKey{Namespace: cluster.Namespace, Name: cluster.Spec.Kubeconfig}
		admin := &corev1.Secret{}
		Expect(input.client.Get(ctx, key, admin)).To(Succeed())
		raw := admin.Data["super-admin.conf"]
		Expect(raw).NotTo(BeEmpty(), "tenant kubeconfig Secret has no super-admin.conf")
		hash := sha256.Sum256(raw)
		config, err := clientcmd.RESTConfigFromKubeConfig(raw)
		Expect(err).NotTo(HaveOccurred())
		Expect(config.Insecure).To(BeFalse(), "tenant kubeconfig must verify TLS")
		DeferCleanup(func(ctx context.Context) {
			current := &corev1.Secret{}
			Expect(input.client.Get(ctx, key, current)).To(Succeed())
			Expect(sha256.Sum256(current.Data["super-admin.conf"])).To(Equal(hash), "external kubeconfig changed during the E2E run")
		}, NodeTimeout(time.Minute))
		e := &argoCDServiceCheck{
			input:         input,
			cluster:       cluster,
			argoNamespace: operator.GetArgoCDNamespace(),
			adminREST:     config,
		}
		e.checkArgoEndpoint(ctx)
		e.checkArgoSync(ctx)
	}
}

// getKamajiDPUClusters selects current Kamaji clusters for Service endpoint checks.
func getKamajiDPUClusters(ctx context.Context, c client.Reader, refs []*provisioningv1.DPUCluster) ([]*provisioningv1.DPUCluster, error) {
	var clusters []*provisioningv1.DPUCluster
	for _, ref := range refs {
		cluster := &provisioningv1.DPUCluster{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(ref), cluster); err != nil {
			return nil, err
		}
		if cluster.Spec.Type == string(provisioningv1.KamajiCluster) {
			clusters = append(clusters, cluster)
		}
	}
	return clusters, nil
}

// checkArgoEndpoint checks Service selection, TLS and preserved tenant credentials.
func (e *argoCDServiceCheck) checkArgoEndpoint(ctx context.Context) {
	By("Checking the Argo CD tenant Service endpoint and TLS")
	service := &corev1.Service{}
	Expect(e.input.client.Get(ctx, client.ObjectKeyFromObject(e.cluster), service)).To(Succeed(), "read Kamaji API Service")
	var port int32
	for _, candidate := range service.Spec.Ports {
		if candidate.Name == "kube-apiserver" && candidate.Protocol == corev1.ProtocolTCP {
			port = candidate.Port
		}
	}
	Expect(port).To(BeNumerically(">", 0), "Kamaji API Service has no TCP kube-apiserver port")
	want := fmt.Sprintf("https://%s.%s.svc:%d", service.Name, service.Namespace, port)
	secrets := &corev1.SecretList{}
	labels := argoClusterLabels(e.cluster)
	labels["argocd.argoproj.io/secret-type"] = "cluster"
	Expect(e.input.client.List(ctx, secrets, client.InNamespace(e.argoNamespace), labels)).To(Succeed(), "find Argo CD cluster Secret")
	secretCount := len(secrets.Items)
	Expect(secretCount).To(Equal(1), "expected one Argo CD Secret for this DPUCluster")
	secret := secrets.Items[0]
	Expect(string(secret.Data["server"])).To(Equal(want), "Argo CD tenant API Service")
	Expect(string(secret.Data["name"])).To(Equal(e.cluster.Name), "Argo CD tenant name")
	var credentials struct {
		TLSClientConfig struct {
			CAData     []byte `json:"caData"`
			CertData   []byte `json:"certData"`
			KeyData    []byte `json:"keyData"`
			ServerName string `json:"serverName"`
			Insecure   bool   `json:"insecure"`
		} `json:"tlsClientConfig"`
	}
	// Do not print this Secret or the decoded credential structure on failure.
	validCredentials := json.Unmarshal(secret.Data["config"], &credentials) == nil
	Expect(validCredentials).To(BeTrue(), "invalid Argo CD cluster credential format")
	tls := credentials.TLSClientConfig
	Expect(tls.Insecure).To(BeFalse(), "Argo CD must verify TLS")
	Expect(tls.ServerName).To(Equal(e.adminREST.ServerName), "Argo CD TLS server name")
	expectArgoCredential("CA", tls.CAData, e.adminREST.CAData)
	expectArgoCredential("client certificate", tls.CertData, e.adminREST.CertData)
	expectArgoCredential("client key", tls.KeyData, e.adminREST.KeyData)
	GinkgoWriter.Printf("Argo CD uses %s with verified TLS and preserved tenant credentials\n", want)
}

// checkArgoSync waits for a fresh non-pruning sync without changing the kubeconfig.
func (e *argoCDServiceCheck) checkArgoSync(ctx context.Context) {
	By("Requesting a fresh non-pruning Argo CD sync")
	labels := argoClusterLabels(e.cluster)
	labels[dpuservicev1.DPUServiceNameLabelKey] = "flannel"
	apps := &argov1.ApplicationList{}
	Expect(e.input.client.List(ctx, apps, client.InNamespace(e.input.namespace), labels)).To(Succeed(), "find flannel Argo CD Application")
	applicationCount := len(apps.Items)
	Expect(applicationCount).To(Equal(1), "expected one flannel Application for this DPUCluster")
	key := client.ObjectKeyFromObject(&apps.Items[0])
	initiator := "dpf-tenant-api-e2e-" + string(uuid.NewUUID())
	Expect(requestArgoSync(ctx, e.input.client, key, e.cluster.Name, initiator)).
		To(Succeed(), "wait for an idle flannel Application and request a fresh non-pruning sync")
	Eventually(func(g Gomega) bool {
		app := &argov1.Application{}
		g.Expect(e.input.client.Get(ctx, key, app)).To(Succeed())
		state := app.Status.OperationState
		if state == nil || state.Operation.InitiatedBy.Username != initiator {
			return false
		}
		g.Expect(state.Phase).NotTo(BeElementOf("Failed", "Error"), "fresh Argo CD operation failed")
		return state.Phase == "Succeeded" && app.Status.Sync.Status == "Synced" && app.Status.Health.Status == "Healthy"
	}).WithContext(ctx).WithTimeout(3*time.Minute).WithPolling(time.Second).Should(BeTrue(), "wait for this run's successful Argo CD sync")
	By("Verified this run's successful non-pruning Argo CD sync")
}

// requestArgoSync waits for a free operation slot and retries competing writes.
func requestArgoSync(ctx context.Context, c client.Client, key client.ObjectKey, clusterName, initiator string) error {
	return wait.PollUntilContextTimeout(ctx, time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		app := &argov1.Application{}
		if err := c.Get(ctx, key, app); err != nil {
			return false, err
		}
		if app.Spec.Destination.Name != clusterName {
			return false, fmt.Errorf("flannel Application targets a different cluster")
		}
		if app.Operation != nil {
			return false, nil
		}
		original := app.DeepCopy()
		if app.Annotations == nil {
			app.Annotations = map[string]string{}
		}
		app.Annotations["argocd.argoproj.io/refresh"] = "hard"
		app.Operation = &argov1.Operation{
			InitiatedBy: argov1.OperationInitiator{
				Username: initiator,
			},
			Sync: &argov1.SyncOperation{
				Prune: false,
				SyncStrategy: &argov1.SyncStrategy{
					Apply: &argov1.SyncStrategyApply{
						Force: false,
					},
				},
			},
		}
		err := c.Patch(ctx, app, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
		if apierrors.IsConflict(err) {
			return false, nil
		}
		return err == nil, err
	})
}

// expectArgoCredential compares credentials without including them in diagnostics.
func expectArgoCredential(name string, got, want []byte) {
	Expect(len(got) > 0 && sha256.Sum256(got) == sha256.Sum256(want)).To(BeTrue(),
		"Argo CD %s is missing or differs from the tenant kubeconfig", name)
}

// argoClusterLabels selects management resources for the tenant under test.
func argoClusterLabels(cluster *provisioningv1.DPUCluster) client.MatchingLabels {
	return client.MatchingLabels{
		provisioningv1.DPUClusterNameLabelKey:      cluster.Name,
		provisioningv1.DPUClusterNamespaceLabelKey: cluster.Namespace,
	}
}
