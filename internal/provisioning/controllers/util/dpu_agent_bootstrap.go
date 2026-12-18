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
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"sort"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	providentity "github.com/nvidia/doca-platform/internal/provisioning/utils/certificate/identity"
	"github.com/nvidia/doca-platform/internal/provisioning/utils/netaddr"
	"github.com/nvidia/doca-platform/internal/spire"
	dpfutils "github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/pkg/dpuheartbeat"

	authenticationv1 "k8s.io/api/authentication/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/utils/ptr"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	ServiceAccountCAPath = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"

	// AgentBootstrapTokenExpiration is the lifetime requested for
	// management-cluster bootstrap credentials baked into the DPU's cloud-init
	// (bootstrap token or ServiceAccount token). Until it lapses without agent
	// contact, renewing the node-join token is still meaningful; past it, the
	// agent can never authenticate and renewal is pointless.
	AgentBootstrapTokenExpiration = 4 * time.Hour
	// tokenExpirationSkew is how far the API server's clock may lead this
	// process before a token that was actually given the requested lifetime
	// looks shorter than requested.
	tokenExpirationSkew = time.Minute

	LabelDPUName      = DPUProvisioningPrefix + "dpu-name"
	LabelDPUNamespace = DPUProvisioningPrefix + "dpu-namespace"

	// DPUAgentBootstrapGroup is the extra group assigned to bootstrap tokens
	// for DPU agents. It must match the subject group in the ClusterRoleBinding
	// deployed by the operator (config/provisioning/rbac/dpuagent_bootstrap.yaml).
	DPUAgentBootstrapGroup = "system:bootstrappers:dpf:dpu-agent"

	// DefaultDPUAgentCSRClusterRole is the deployed name of the ClusterRole that lets a DPU agent
	// create its CSR; the kustomize namePrefix adds "dpf-provisioning-" to dpu-agent-csr-creator.
	DefaultDPUAgentCSRClusterRole = "dpf-provisioning-dpu-agent-csr-creator"
)

// CreateDPUAgentRole creates or updates a per-DPU Role that restricts the DPU
// agent to only its own DPU CR and required bootstrap resources. caTrustBundleConfigMapName is
// the configured trust bundle name; empty falls back to the default name.
func CreateDPUAgentRole(ctx context.Context, client crclient.Client, scheme *runtime.Scheme, dpu *provisioningv1.DPU, flavor *provisioningv1.DPUFlavor, caTrustBundleConfigMapName string) error {
	roleName := providentity.DPUAgentUsername(dpu.Name)
	rules := []rbacv1.PolicyRule{
		{
			APIGroups:     []string{ProvisioningGroupName},
			Resources:     []string{"dpus"},
			ResourceNames: []string{dpu.Name},
			Verbs:         []string{"get", "list", "watch"},
		},
		{
			APIGroups:     []string{ProvisioningGroupName},
			Resources:     []string{"dpus/status"},
			ResourceNames: []string{dpu.Name},
			Verbs:         []string{"patch"},
		},
		{
			APIGroups:     []string{""},
			Resources:     []string{"secrets"},
			ResourceNames: []string{KubeadmJoinSecretName(dpu.Name)},
			Verbs:         []string{"get"},
		},
		{
			APIGroups:     []string{ProvisioningGroupName},
			Resources:     []string{"bluefieldsoftwares"},
			ResourceNames: []string{ptr.Deref(dpu.Spec.BlueFieldSoftware, "")},
			Verbs:         []string{"get"},
		},
		{
			APIGroups:     []string{ProvisioningGroupName},
			Resources:     []string{"dpuflavors"},
			ResourceNames: []string{dpu.Spec.DPUFlavor},
			Verbs:         []string{"get"},
		},
		{
			APIGroups:     []string{coordinationv1.GroupName},
			Resources:     []string{"leases"},
			ResourceNames: []string{dpuheartbeat.LeaseName(dpu.Name)},
			Verbs:         []string{"get", "update"},
		},
	}
	configMapNames := referencedConfigMapNames(flavor, caTrustBundleConfigMapName)
	if len(configMapNames) > 0 {
		rules = append(rules, rbacv1.PolicyRule{
			APIGroups:     []string{""},
			Resources:     []string{"configmaps"},
			ResourceNames: configMapNames,
			Verbs:         []string{"get"},
		})
	}

	ownerDPUSet, err := getDPUSetOwnerForAgentRBAC(ctx, client, dpu)
	if err != nil {
		return fmt.Errorf("resolve RBAC owner for role %s: %w", roleName, err)
	}
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      roleName,
			Namespace: dpu.Namespace,
		},
	}
	if _, err := controllerutil.CreateOrUpdate(ctx, client, role, func() error {
		role.Rules = rules
		if ownerDPUSet != nil {
			if err := controllerutil.SetOwnerReference(ownerDPUSet, role, scheme); err != nil {
				return fmt.Errorf("setting DPUSet owner reference on role %s: %w", roleName, err)
			}
			return nil
		}
		if err := controllerutil.SetOwnerReference(dpu, role, scheme); err != nil {
			return fmt.Errorf("setting owner reference on role %s: %w", roleName, err)
		}
		return nil
	}); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("creating or updating role %s: %w", roleName, err)
	}
	return nil
}

// EnsureDPUAgentRole creates or updates the per-DPU Role (pinned to the
// current dpu.Spec.DPUFlavor), the per-DPU RoleBinding and the agent's
// heartbeat Lease. It is idempotent, so
// callers in phases that block on the in-band agent must call it on every
// reconcile: on reprovision the previous generation's Role and RoleBinding are
// garbage-collected with the DPUSet that owned them, and without a repeated
// ensure the agent is left 403-denied on its own DPU CR with nothing to recover it.
func EnsureDPUAgentRole(ctx context.Context, client crclient.Client, dpu *provisioningv1.DPU, dpuDevice *provisioningv1.DPUDevice, caTrustBundleConfigMapName string) error {
	if err := EnsureDPUAgentRoleForCurrentFlavor(ctx, client, client.Scheme(), dpu, caTrustBundleConfigMapName); err != nil {
		return err
	}
	subject, err := DPUAgentRoleBindingSubject(ctx, client, dpu, dpuDevice)
	if err != nil {
		return err
	}
	if err := CreateDPUAgentRoleBinding(ctx, client, client.Scheme(), dpu, subject); err != nil {
		return err
	}
	return EnsureDPUAgentLease(ctx, client, client.Scheme(), dpu)
}

// EnsureDPUAgentLease creates the DPU agent's heartbeat Lease. Its holderIdentity
// is the DPU's UID, so an agent left from an earlier DPU of the same name stops
// renewing it.
func EnsureDPUAgentLease(ctx context.Context, client crclient.Client, scheme *runtime.Scheme, dpu *provisioningv1.DPU) error {
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: dpuheartbeat.LeaseName(dpu.Name), Namespace: dpu.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, client, lease, func() error {
		if ptr.Deref(lease.Spec.HolderIdentity, "") != string(dpu.UID) {
			// The renewal belongs to the previous holder, not this DPU's agent.
			lease.Spec.RenewTime = nil
			lease.Spec.HolderIdentity = new(string(dpu.UID))
		}
		return controllerutil.SetOwnerReference(dpu, lease, scheme)
	}); err != nil {
		return fmt.Errorf("reconciling heartbeat lease %s: %w", lease.Name, err)
	}
	return nil
}

// DPUAgentRoleBindingSubject returns the RBAC subject name for the per-DPU
// RoleBinding: the post-exchange SPIFFE ID for SPIFFE-mode DPUs, or the
// certificate username (da-<dpu>) for bootstrap-token DPUs.
func DPUAgentRoleBindingSubject(ctx context.Context, client crclient.Client, dpu *provisioningv1.DPU, dpuDevice *provisioningv1.DPUDevice) (string, error) {
	if !IsSpiffeDPU(dpu) {
		return providentity.DPUAgentUsername(dpu.Name), nil
	}
	cfg, err := dpfutils.GetDPFOperatorConfig(ctx, client)
	if err != nil {
		return "", fmt.Errorf("getting DPFOperatorConfig for SPIFFE RBAC subject: %w", err)
	}
	if !SpiffeEnabled(cfg) {
		return "", fmt.Errorf("DPU %s is SPIFFE-mode but cluster spec.security.spiffe is unset", dpu.Name)
	}
	renderer, err := spire.NewDPUAgentIdentityRenderer(cfg.Spec.Security.SPIFFE)
	if err != nil {
		return "", fmt.Errorf("validating SPIFFE identity templates for DPU %s: %w", dpu.Name, err)
	}
	identities, err := renderer.Render(dpu, dpuDevice)
	if err != nil {
		return "", fmt.Errorf("building SPIFFE RBAC subject for DPU %s: %w", dpu.Name, err)
	}
	return identities.ExchangedSPIFFEID, nil
}

// EnsureDPUAgentRoleForCurrentFlavor creates or updates the per-DPU Role so it
// grants get on dpu.Spec.DPUFlavor. Call this before Config FW Parameters when a
// leftover in-band agent is live: leftover Roles still pin resourceNames to the
// previous flavor, and pre-install NVConfig reads the current flavor in that phase.
func EnsureDPUAgentRoleForCurrentFlavor(ctx context.Context, client crclient.Client, scheme *runtime.Scheme, dpu *provisioningv1.DPU, caTrustBundleConfigMapName string) error {
	if dpu == nil || dpu.Spec.DPUFlavor == "" {
		return nil
	}
	if scheme == nil {
		scheme = client.Scheme()
	}
	flavor := &provisioningv1.DPUFlavor{}
	if err := client.Get(ctx, crclient.ObjectKey{Namespace: dpu.Namespace, Name: dpu.Spec.DPUFlavor}, flavor); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("get DPUFlavor %s/%s for agent Role: %w", dpu.Namespace, dpu.Spec.DPUFlavor, err)
		}
		flavor = nil
	}
	return CreateDPUAgentRole(ctx, client, scheme, dpu, flavor, caTrustBundleConfigMapName)
}

func referencedConfigMapNames(flavor *provisioningv1.DPUFlavor, caTrustBundleConfigMapName string) []string {
	seen := map[string]struct{}{}
	names := make([]string, 0, 2)
	// The dpu-agent CA trust bundle watcher reads the configured bundle. The default name is
	// granted alongside it so an agent whose cloud-init predates the configured name, and one
	// reconciling while the name changes, both keep reading the bundle rather than being denied it.
	for _, name := range []string{operatorv1.DefaultCATrustBundleConfigMapName, caTrustBundleConfigMapName} {
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	var configFiles []provisioningv1.ConfigFile
	if flavor != nil {
		configFiles = flavor.Spec.ConfigFiles
	}
	for _, file := range configFiles {
		if file.Type == nil || *file.Type != provisioningv1.ConfigFileTypeAgentApplied {
			continue
		}
		if file.ContentFrom == nil || file.ContentFrom.ConfigMapKeyRef == nil {
			continue
		}
		name := file.ContentFrom.ConfigMapKeyRef.Name
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// CreateDPUAgentRoleBinding creates a per-DPU RoleBinding that binds the given
// subject username to the per-DPU Role. subjectName is the certificate username
// (da-{dpu.name}) for bootstrap-token DPUs or the literal SPIFFE-ID URI for
// SPIFFE-mode DPUs (the subject swap is the only RBAC delta for SPIFFE).
func CreateDPUAgentRoleBinding(ctx context.Context, client crclient.Client, scheme *runtime.Scheme, dpu *provisioningv1.DPU, subjectName string) error {
	bindingName := providentity.DPUAgentUsername(dpu.Name)
	rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: bindingName, Namespace: dpu.Namespace}}
	ownerDPUSet, err := getDPUSetOwnerForAgentRBAC(ctx, client, dpu)
	if err != nil {
		return fmt.Errorf("resolve RBAC owner for rolebinding %s: %w", bindingName, err)
	}
	_, err = controllerutil.CreateOrUpdate(ctx, client, rb, func() error {
		rb.Subjects = []rbacv1.Subject{{
			Kind:     rbacv1.UserKind,
			Name:     subjectName,
			APIGroup: rbacv1.GroupName,
		}}
		if rb.CreationTimestamp.IsZero() {
			rb.RoleRef = rbacv1.RoleRef{
				Kind:     "Role",
				Name:     providentity.DPUAgentUsername(dpu.Name),
				APIGroup: rbacv1.GroupName,
			}
		}
		if ownerDPUSet != nil {
			if err := controllerutil.SetOwnerReference(ownerDPUSet, rb, scheme); err != nil {
				return fmt.Errorf("setting DPUSet owner reference on rolebinding %s: %w", bindingName, err)
			}
			return nil
		}
		return controllerutil.SetOwnerReference(dpu, rb, scheme)
	})
	if err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("reconciling rolebinding %s: %w", bindingName, err)
	}
	return nil
}

// GenerateSpiffeKubeconfig returns a kubeconfig that authenticates with a SPIRE-issued
// JWT read from tokenFilePath. proxyURL, if non-empty, is written into the cluster stanza.
func GenerateSpiffeKubeconfig(apiServerAddress, tokenFilePath string, caData []byte, proxyURL string) ([]byte, error) {
	cluster := &clientcmdapi.Cluster{
		Server:                   apiServerAddress,
		CertificateAuthorityData: caData,
	}
	if proxyURL != "" {
		cluster.ProxyURL = proxyURL
	}

	kubeconfig := clientcmdapi.Config{
		Clusters: map[string]*clientcmdapi.Cluster{
			"default": cluster,
		},
		AuthInfos: map[string]*clientcmdapi.AuthInfo{
			"default": {
				TokenFile: tokenFilePath,
			},
		},
		Contexts: map[string]*clientcmdapi.Context{
			"default": {
				Cluster:  "default",
				AuthInfo: "default",
			},
		},
		CurrentContext: "default",
	}

	data, err := clientcmd.Write(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("marshaling SPIFFE kubeconfig: %w", err)
	}
	return data, nil
}

func getDPUSetOwnerForAgentRBAC(ctx context.Context, client crclient.Client, dpu *provisioningv1.DPU) (*provisioningv1.DPUSet, error) {
	if dpu == nil || dpu.Labels == nil {
		return nil, nil
	}
	dpuSetName, hasName := dpu.Labels[DPUSetNameLabel]
	if !hasName || dpuSetName == "" {
		return nil, nil
	}
	dpuSetNamespace := dpu.Labels[DPUSetNamespaceLabel]
	if dpuSetNamespace == "" {
		dpuSetNamespace = dpu.Namespace
	}
	dpuSet := &provisioningv1.DPUSet{}
	if err := client.Get(ctx, crclient.ObjectKey{Namespace: dpuSetNamespace, Name: dpuSetName}, dpuSet); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get DPUSet %s/%s: %w", dpuSetNamespace, dpuSetName, err)
	}
	return dpuSet, nil
}

// GenerateBootstrapKubeconfig returns a kubeconfig that authenticates with the
// provided bootstrap token. proxyURL, if non-empty, is written into the cluster
// stanza so clients route requests through that proxy.
func GenerateBootstrapKubeconfig(apiServerAddress, token string, caData []byte, proxyURL string) ([]byte, error) {
	cluster := &clientcmdapi.Cluster{
		Server:                   apiServerAddress,
		CertificateAuthorityData: caData,
	}
	if proxyURL != "" {
		cluster.ProxyURL = proxyURL
	}

	kubeconfig := clientcmdapi.Config{
		Clusters: map[string]*clientcmdapi.Cluster{
			"default": cluster,
		},
		AuthInfos: map[string]*clientcmdapi.AuthInfo{
			"default": {
				Token: token,
			},
		},
		Contexts: map[string]*clientcmdapi.Context{
			"default": {
				Cluster:  "default",
				AuthInfo: "default",
			},
		},
		CurrentContext: "default",
	}

	data, err := clientcmd.Write(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("marshaling bootstrap kubeconfig: %w", err)
	}
	return data, nil
}

// CreateDPUAgentBootstrapToken creates or reuses a short-lived bootstrap token
// secret in kube-system for the DPU agent. If a valid (non-expired) token
// already exists for this DPU (identified by labels), it reuses it.
func CreateDPUAgentBootstrapToken(ctx context.Context, client crclient.Client, dpu *provisioningv1.DPU) (string, error) {
	selector := labels.SelectorFromSet(labels.Set{
		LabelDPUName:      dpu.Name,
		LabelDPUNamespace: dpu.Namespace,
	})

	secretList := &corev1.SecretList{}
	if err := client.List(ctx, secretList,
		crclient.InNamespace("kube-system"),
		crclient.MatchingLabelsSelector{Selector: selector},
	); err != nil {
		return "", fmt.Errorf("listing bootstrap tokens for DPU %s/%s: %w", dpu.Namespace, dpu.Name, err)
	}

	now := time.Now()
	for i := range secretList.Items {
		s := &secretList.Items[i]
		if s.Type != corev1.SecretTypeBootstrapToken {
			continue
		}
		expStr := string(s.Data["expiration"])
		if expStr == "" {
			continue
		}
		expTime, err := time.Parse(time.RFC3339, expStr)
		if err != nil {
			continue
		}
		if expTime.After(now) {
			id := string(s.Data["token-id"])
			secret := string(s.Data["token-secret"])
			if id != "" && secret != "" {
				return fmt.Sprintf("%s.%s", id, secret), nil
			}
		}
	}

	tokenID, err := generateRandomHex(3)
	if err != nil {
		return "", fmt.Errorf("generating token ID: %w", err)
	}
	tokenSecret, err := generateRandomHex(8)
	if err != nil {
		return "", fmt.Errorf("generating token secret: %w", err)
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("bootstrap-token-%s", tokenID),
			Namespace: "kube-system",
			Labels: map[string]string{
				LabelDPUName:      dpu.Name,
				LabelDPUNamespace: dpu.Namespace,
			},
		},
		Type: corev1.SecretTypeBootstrapToken,
		StringData: map[string]string{
			"token-id":                       tokenID,
			"token-secret":                   tokenSecret,
			"usage-bootstrap-authentication": "true",
			"auth-extra-groups":              DPUAgentBootstrapGroup,
			"expiration":                     now.Add(AgentBootstrapTokenExpiration).Format(time.RFC3339),
		},
	}

	if err := client.Create(ctx, secret); err != nil {
		if apierrors.IsAlreadyExists(err) {
			existing := &corev1.Secret{}
			if getErr := client.Get(ctx, crclient.ObjectKeyFromObject(secret), existing); getErr != nil {
				return "", fmt.Errorf("getting existing bootstrap token: %w", getErr)
			}
			id := string(existing.Data["token-id"])
			sec := string(existing.Data["token-secret"])
			return fmt.Sprintf("%s.%s", id, sec), nil
		}
		return "", fmt.Errorf("creating bootstrap token for DPU %s/%s: %w", dpu.Namespace, dpu.Name, err)
	}

	return fmt.Sprintf("%s.%s", tokenID, tokenSecret), nil
}

// DPUAgentCSRClusterRoleBindingName returns the name of the per-DPU ClusterRoleBinding that lets
// the DPU agent's bootstrap ServiceAccount create CSRs. It includes the namespace because DPU names
// are only unique per namespace. A namespace cannot contain a dot, so the dot separator keeps
// distinct namespace and name pairs distinct.
func DPUAgentCSRClusterRoleBindingName(dpuName, dpuNamespace string) string {
	return fmt.Sprintf("dpu-agent-csr-%s.%s", dpuNamespace, dpuName)
}

// CreateDPUAgentServiceAccountToken ensures the per-DPU ServiceAccount da-<dpu> in the DPU's
// namespace, mints a new token for it, and only then ensures its ClusterRoleBinding to
// DefaultDPUAgentCSRClusterRole. Every call mints a new token. The API server must grant the full
// AgentBootstrapTokenExpiration; a shorter token is refused so it is not embedded in the BFB, and the
// ServiceAccount is left unbound so it cannot create CSRs for a DPU that cannot be provisioned.
func CreateDPUAgentServiceAccountToken(ctx context.Context, client crclient.Client, dpu *provisioningv1.DPU) (string, error) {
	saName := providentity.DPUAgentUsername(dpu.Name)
	dpuLabels := map[string]string{
		LabelDPUName:      dpu.Name,
		LabelDPUNamespace: dpu.Namespace,
	}

	ownerDPUSet, err := getDPUSetOwnerForAgentRBAC(ctx, client, dpu)
	if err != nil {
		return "", fmt.Errorf("resolve owner for service account %s: %w", saName, err)
	}
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: dpu.Namespace}}
	if _, err := controllerutil.CreateOrPatch(ctx, client, sa, func() error {
		if sa.Labels == nil {
			sa.Labels = map[string]string{}
		}
		maps.Copy(sa.Labels, dpuLabels)
		if ownerDPUSet != nil {
			return controllerutil.SetOwnerReference(ownerDPUSet, sa, client.Scheme())
		}
		return controllerutil.SetOwnerReference(dpu, sa, client.Scheme())
	}); err != nil {
		return "", fmt.Errorf("creating or patching service account %s/%s: %w", dpu.Namespace, saName, err)
	}

	tokenRequest := &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			ExpirationSeconds: ptr.To(int64(AgentBootstrapTokenExpiration / time.Second)),
		},
	}
	if err := client.SubResource("token").Create(ctx, sa, tokenRequest); err != nil {
		return "", fmt.Errorf("requesting token for service account %s/%s: %w", dpu.Namespace, saName, err)
	}
	if err := validateIssuedTokenExpiration(tokenRequest.Status.ExpirationTimestamp, time.Now()); err != nil {
		return "", fmt.Errorf("service account token for %s/%s: %w", dpu.Namespace, saName, err)
	}

	// Bind the ServiceAccount to the CSR-creator role only once a usable token exists. A refused
	// token (for example a cluster capping token lifetime below AgentBootstrapTokenExpiration) is
	// typically a permanent failure, so binding earlier would leave the ServiceAccount able to
	// create CSRs for as long as PrepareBFB keeps retrying a DPU that will never provision. A
	// token minted before a failing binding update is simply dropped and expires.
	crbName := DPUAgentCSRClusterRoleBindingName(dpu.Name, dpu.Namespace)
	crbRoleRef := rbacv1.RoleRef{
		APIGroup: rbacv1.GroupName,
		Kind:     "ClusterRole",
		Name:     DefaultDPUAgentCSRClusterRole,
	}
	// roleRef is immutable once the binding exists, so a binding that points at another role
	// cannot be patched. Delete it so it is recreated below with the CSR-creator role.
	if err := deleteClusterRoleBindingWithStaleRoleRef(ctx, client, crbName, crbRoleRef); err != nil {
		return "", err
	}
	crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: crbName}}
	if _, err := controllerutil.CreateOrPatch(ctx, client, crb, func() error {
		if crb.Labels == nil {
			crb.Labels = map[string]string{}
		}
		maps.Copy(crb.Labels, dpuLabels)
		crb.Subjects = []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Name:      saName,
			Namespace: dpu.Namespace,
		}}
		crb.RoleRef = crbRoleRef
		return nil
	}); err != nil {
		return "", fmt.Errorf("creating or patching cluster role binding %s: %w", crbName, err)
	}
	return tokenRequest.Status.Token, nil
}

// deleteClusterRoleBindingWithStaleRoleRef deletes the named ClusterRoleBinding if it exists and its
// roleRef differs from want. A missing binding, or one that already matches, is left untouched.
func deleteClusterRoleBindingWithStaleRoleRef(ctx context.Context, client crclient.Client, name string, want rbacv1.RoleRef) error {
	existing := &rbacv1.ClusterRoleBinding{}
	if err := client.Get(ctx, crclient.ObjectKey{Name: name}, existing); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("getting cluster role binding %s: %w", name, err)
	}
	if existing.RoleRef == want {
		return nil
	}
	if err := client.Delete(ctx, existing); crclient.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting cluster role binding %s with stale roleRef: %w", name, err)
	}
	return nil
}

// validateIssuedTokenExpiration rejects a token the API server issued for less
// than AgentBootstrapTokenExpiration. ExpirationSeconds is only a request; the
// server may cap it, for example with --service-account-max-token-expiration.
func validateIssuedTokenExpiration(issued metav1.Time, now time.Time) error {
	if issued.IsZero() {
		return fmt.Errorf("response has no expiration")
	}
	earliest := now.Add(AgentBootstrapTokenExpiration - tokenExpirationSkew)
	if issued.Time.Before(earliest) {
		return fmt.Errorf("expires at %s, shorter than the requested %s", issued.UTC().Format(time.RFC3339), AgentBootstrapTokenExpiration)
	}
	return nil
}

// DeleteDPUAgentBootstrapCredentials revokes every bootstrap credential issued for the DPU agent of
// the given DPU, whichever credential mode issued it: the labeled bootstrap-token Secrets in
// kube-system, the da-<dpu> ServiceAccount (deleting it invalidates its tokens) and the per-DPU CSR
// ClusterRoleBinding. Objects that do not exist are ignored.
func DeleteDPUAgentBootstrapCredentials(ctx context.Context, client crclient.Client, dpuName, dpuNamespace string) error {
	if err := deleteDPUAgentBootstrapTokens(ctx, client, dpuName, dpuNamespace); err != nil {
		return err
	}

	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: providentity.DPUAgentUsername(dpuName), Namespace: dpuNamespace}}
	if err := client.Delete(ctx, sa); crclient.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting service account %s/%s: %w", dpuNamespace, sa.Name, err)
	}

	crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: DPUAgentCSRClusterRoleBindingName(dpuName, dpuNamespace)}}
	if err := client.Delete(ctx, crb); crclient.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting cluster role binding %s: %w", crb.Name, err)
	}
	return nil
}

// deleteDPUAgentBootstrapTokens deletes all bootstrap token secrets in
// kube-system that belong to the specified DPU (identified by labels).
func deleteDPUAgentBootstrapTokens(ctx context.Context, client crclient.Client, dpuName, dpuNamespace string) error {
	selector := labels.SelectorFromSet(labels.Set{
		LabelDPUName:      dpuName,
		LabelDPUNamespace: dpuNamespace,
	})

	secretList := &corev1.SecretList{}
	if err := client.List(ctx, secretList,
		crclient.InNamespace("kube-system"),
		crclient.MatchingLabelsSelector{Selector: selector},
	); err != nil {
		return fmt.Errorf("listing bootstrap tokens for DPU %s/%s: %w", dpuNamespace, dpuName, err)
	}

	for i := range secretList.Items {
		if err := client.Delete(ctx, &secretList.Items[i]); crclient.IgnoreNotFound(err) != nil {
			return fmt.Errorf("deleting bootstrap token %s: %w", secretList.Items[i].Name, err)
		}
	}
	return nil
}

func generateRandomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// defaultKubernetesServicePort returns the KUBERNETES_SERVICE_PORT environment
// variable from the provisioning controller. Returns empty string if unset.
func defaultKubernetesServicePort() string {
	return os.Getenv("KUBERNETES_SERVICE_PORT")
}

// ResolveAPIServerAddress builds the API server address and optional proxy URL
// for the dpu-agent bootstrap kubeconfig.
//
// For zero-trust (redfish) mode both VIP and Port must be configured;
// otherwise an error is returned.
//
// For trusted-host mode the address is composed with fallbacks:
//   - host: VIP if configured, else "kubernetes.default.svc"
//   - port: Port if configured, else KUBERNETES_SERVICE_PORT env var
//
// The second return value is the proxy URL: for trusted-host mode it is always
// the hostagent forward proxy address; for zero-trust mode it is empty.
func ResolveAPIServerAddress(overrides *operatorv1.Overrides, isZeroTrust bool) (apiServerAddress, proxyURL string, err error) {
	const (
		defaultHost     = "kubernetes.default.svc"
		trustedProxyURL = "http://[fe80::1%25tmfifo_net0]:11030"
	)

	if isZeroTrust {
		if overrides == nil || overrides.KubernetesAPIServerVIP == nil || overrides.KubernetesAPIServerPort == nil {
			return "", "", fmt.Errorf("KubernetesAPIServerVIP and KubernetesAPIServerPort must be set in DPFOperatorConfig for zero-trust mode")
		}
		u, err := netaddr.HTTPSURL(*overrides.KubernetesAPIServerVIP, *overrides.KubernetesAPIServerPort)
		if err != nil {
			return "", "", fmt.Errorf("KubernetesAPIServerVIP and KubernetesAPIServerPort in DPFOperatorConfig: %w", err)
		}
		return u.String(), "", nil
	}

	host := defaultHost
	if overrides != nil && overrides.KubernetesAPIServerVIP != nil {
		host = *overrides.KubernetesAPIServerVIP
	}

	var port string
	if overrides != nil && overrides.KubernetesAPIServerPort != nil {
		port = fmt.Sprintf("%d", *overrides.KubernetesAPIServerPort)
	} else {
		port = defaultKubernetesServicePort()
	}
	if port == "" {
		port = "443"
	}

	addr := fmt.Sprintf("https://%s:%s", host, port)
	return addr, trustedProxyURL, nil
}
