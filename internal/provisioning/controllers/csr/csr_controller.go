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

package csr

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	providentity "github.com/nvidia/doca-platform/internal/provisioning/utils/certificate/identity"
	"github.com/nvidia/doca-platform/internal/utils/tracing"

	certmanager "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	clientset "k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const (
	// CSRControllerName is the span name of the certificate-signing-request reconciler.
	CSRControllerName            = "csr"
	hostAgentBootstrapGroup      = "system:bootstrappers:dpf:host-agent"
	dpuAgentApprovedReason       = "DPUAgentApproved"
	hostAgentApprovedReason      = "HostAgentApproved"
	serviceAccountUsernamePrefix = "system:serviceaccount:"
	bootstrapTokenUsernamePrefix = "system:bootstrap:"
	bootstrapTokenSecretPrefix   = "bootstrap-token-"
)

// bootstrapTokenIDPattern matches the token-id part of a bootstrap token (see the
// bootstrap.kubernetes.io/token Secret format).
var bootstrapTokenIDPattern = regexp.MustCompile(`^[a-z0-9]{6}$`)

// isDPUAgentServiceAccountRequester reports whether username is a per-DPU bootstrap
// ServiceAccount (da-<dpu>) in any namespace.
func isDPUAgentServiceAccountRequester(username string) bool {
	_, ok := dpuAgentServiceAccountNamespace(username)
	return ok
}

// dpuAgentServiceAccountNamespace returns the namespace of a username of the form
// system:serviceaccount:<namespace>:da-<dpu>.
func dpuAgentServiceAccountNamespace(username string) (namespace string, ok bool) {
	rest, found := strings.CutPrefix(username, serviceAccountUsernamePrefix)
	if !found {
		return "", false
	}
	namespace, name, ok := strings.Cut(rest, ":")
	if !ok || namespace == "" || !strings.HasPrefix(name, providentity.DPUAgentUsername("")) {
		return "", false
	}
	return namespace, true
}

type CSRReconciler struct {
	RuntimeClient client.Client
	ClientSet     *clientset.Clientset
}

// +kubebuilder:rbac:groups=certificates.k8s.io,resources=certificatesigningrequests,verbs=get;list;watch
// +kubebuilder:rbac:groups=certificates.k8s.io,resources=certificatesigningrequests/approval;certificatesigningrequests/status,verbs=update
// +kubebuilder:rbac:groups=certificates.k8s.io,resources=signers,resourceNames="kubernetes.io/kube-apiserver-client",verbs=approve

func (r *CSRReconciler) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, reterr error) {
	log := ctrllog.FromContext(ctx)

	csr := &certmanager.CertificateSigningRequest{}
	if err := r.RuntimeClient.Get(ctx, req.NamespacedName, csr); err != nil {
		return ctrl.Result{}, err
	}
	ctx, endSpan := tracing.ReconcileSpan(ctx, CSRControllerName, csr)
	defer endSpan(&reterr)

	needApprove := true
	var approvalStatus certmanager.RequestConditionType
	for _, cond := range csr.Status.Conditions {
		switch cond.Type {
		case certmanager.CertificateApproved, certmanager.CertificateDenied:
			needApprove = false
			approvalStatus = cond.Type
		}
	}
	if !needApprove {
		log.V(3).Info("CSR already approved or denied, skipped", "name", csr.Name, "approval status", approvalStatus)
		return ctrl.Result{}, nil
	}

	approvalReason := hostAgentApprovedReason
	approvalLogMessage := "Host agent CSR approved"
	if isDPUAgentCSR(csr) {
		if err := r.validateDPUAgentCSR(ctx, csr); err != nil {
			var validationErr *csrValidationError
			if errors.As(err, &validationErr) {
				// Keep invalid DPU agent CSRs pending so the certificate manager does
				// not immediately create a replacement CSR and flood the cluster.
				log.Info("DPU agent CSR validation failed, leaving pending", "name", csr.Name, "error", validationErr.Error())
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}
		approvalReason = dpuAgentApprovedReason
		approvalLogMessage = "DPU agent CSR approved"
	} else if err := r.validateHostAgentCSR(ctx, csr); err != nil {
		var validationErr *csrValidationError
		if errors.As(err, &validationErr) {
			log.Info("Host agent CSR validation failed, leaving pending", "name", csr.Name, "error", validationErr.Error())
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if err := r.updateApprovalCondition(ctx, csr, certmanager.CertificateApproved, approvalReason, "approved by controller"); err != nil {
		return ctrl.Result{}, err
	}
	log.Info(approvalLogMessage, "name", csr.Name)
	return ctrl.Result{}, nil
}

func (r *CSRReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&certmanager.CertificateSigningRequest{}, builder.WithPredicates(predicate.NewPredicateFuncs(shouldProcessCSRObject))).
		Complete(r)
}

func shouldProcessCSRObject(o client.Object) bool {
	csr, ok := o.(*certmanager.CertificateSigningRequest)
	if !ok {
		return false
	}
	if isDPUAgentServiceAccountRequester(csr.Spec.Username) {
		return true
	}
	for _, group := range csr.Spec.Groups {
		if group == hostAgentBootstrapGroup || group == cutil.DPUAgentBootstrapGroup || group == providentity.DPUAgentOrganization {
			return true
		}
	}
	return false
}

type csrValidationError struct {
	message string
}

func (e *csrValidationError) Error() string {
	return e.message
}

func newCSRValidationError(format string, args ...any) error {
	return &csrValidationError{
		message: fmt.Sprintf(format, args...),
	}
}

func isDPUAgentCSR(csr *certmanager.CertificateSigningRequest) bool {
	if isDPUAgentServiceAccountRequester(csr.Spec.Username) {
		return true
	}
	for _, group := range csr.Spec.Groups {
		if group == cutil.DPUAgentBootstrapGroup || group == providentity.DPUAgentOrganization {
			return true
		}
	}
	request, err := parseCSRRequest(csr)
	if err != nil {
		return false
	}
	return strings.HasPrefix(request.Subject.CommonName, providentity.DPUAgentUsername("")) ||
		slices.Contains(request.Subject.Organization, providentity.DPUAgentOrganization)
}

// parseCSRRequest decodes the PEM-encoded PKCS#10 request carried in the CSR spec.
// It returns a CSR validation error if the PEM block is missing or the request cannot be parsed.
func parseCSRRequest(csr *certmanager.CertificateSigningRequest) (*x509.CertificateRequest, error) {
	block, _ := pem.Decode(csr.Spec.Request)
	if block == nil {
		return nil, newCSRValidationError("invalid CSR PEM payload")
	}
	request, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, newCSRValidationError("parsing CSR request: %v", err)
	}
	return request, nil
}

func (r *CSRReconciler) validateDPUAgentCSR(ctx context.Context, csr *certmanager.CertificateSigningRequest) error {
	if csr.Spec.SignerName != certmanager.KubeAPIServerClientSignerName {
		return newCSRValidationError("unsupported signer %q", csr.Spec.SignerName)
	}

	request, err := parseCSRRequest(csr)
	if err != nil {
		return err
	}
	if err := request.CheckSignature(); err != nil {
		return newCSRValidationError("invalid CSR signature: %v", err)
	}

	dpuName, ok := providentity.DPUNameFromAgentUsername(request.Subject.CommonName)
	if !ok {
		return newCSRValidationError("common name %q must match da-{dpu-name}", request.Subject.CommonName)
	}
	if len(request.Subject.Organization) != 1 || request.Subject.Organization[0] != providentity.DPUAgentOrganization {
		return newCSRValidationError("organization must be %q", providentity.DPUAgentOrganization)
	}

	// Read the bootstrap token Secret once. Both the DPU lookup and the requester check need it.
	var tokenSecret *corev1.Secret
	if strings.HasPrefix(csr.Spec.Username, bootstrapTokenUsernamePrefix) {
		tokenSecret, err = r.getBootstrapTokenSecret(ctx, csr.Spec.Username)
		if err != nil {
			return err
		}
	}

	dpu, err := r.getDPUForAgentCSR(ctx, csr.Spec.Username, dpuName, tokenSecret)
	if err != nil {
		return err
	}

	return validateDPUAgentRequester(csr.Spec.Username, csr.Spec.Extra, request.Subject.CommonName, dpu, tokenSecret)
}

// getDPUForAgentCSR finds the DPU whose agent identity the CSR requests. A ServiceAccount
// requester names its namespace. A bootstrap token carries the namespace on the tokenSecret the
// caller already read. A renewal names only the agent, so the DPU is matched by name across namespaces.
func (r *CSRReconciler) getDPUForAgentCSR(ctx context.Context, username, dpuName string, tokenSecret *corev1.Secret) (*provisioningv1.DPU, error) {
	if namespace, ok := dpuAgentServiceAccountNamespace(username); ok {
		return r.getNamedDPU(ctx, namespace, dpuName)
	}
	if strings.HasPrefix(username, bootstrapTokenUsernamePrefix) {
		namespace := tokenSecret.Labels[cutil.LabelDPUNamespace]
		if namespace == "" {
			return nil, newCSRValidationError("bootstrap token %q was not issued for a DPU", strings.TrimPrefix(username, bootstrapTokenUsernamePrefix))
		}
		return r.getNamedDPU(ctx, namespace, dpuName)
	}
	return r.getDPUByName(ctx, dpuName)
}

// getNamedDPU returns the DPU with the given namespace and name. A missing DPU is reported as a
// CSR validation error so the CSR is denied rather than retried.
func (r *CSRReconciler) getNamedDPU(ctx context.Context, namespace, dpuName string) (*provisioningv1.DPU, error) {
	dpu := &provisioningv1.DPU{}
	if err := r.RuntimeClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: dpuName}, dpu); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, newCSRValidationError("DPU %s/%s not found", namespace, dpuName)
		}
		return nil, fmt.Errorf("getting DPU %s/%s: %w", namespace, dpuName, err)
	}
	return dpu, nil
}

// getBootstrapTokenSecret returns the kube-system Secret backing the bootstrap token named by
// username. It returns a CSR validation error if the token ID is malformed or the Secret is missing.
func (r *CSRReconciler) getBootstrapTokenSecret(ctx context.Context, username string) (*corev1.Secret, error) {
	tokenID := strings.TrimPrefix(username, bootstrapTokenUsernamePrefix)
	if !bootstrapTokenIDPattern.MatchString(tokenID) {
		return nil, newCSRValidationError("invalid bootstrap token ID %q", tokenID)
	}
	secret := &corev1.Secret{}
	key := client.ObjectKey{Namespace: metav1.NamespaceSystem, Name: bootstrapTokenSecretPrefix + tokenID}
	if err := r.RuntimeClient.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, newCSRValidationError("bootstrap token %q not found", tokenID)
		}
		return nil, fmt.Errorf("getting bootstrap token secret %s: %w", key, err)
	}
	return secret, nil
}

// getDPUByName returns the only DPU with this name. Agent renewal CSRs carry the agent
// name and not the namespace, and a DPU name is unique in practice; two matches are rejected.
func (r *CSRReconciler) getDPUByName(ctx context.Context, dpuName string) (*provisioningv1.DPU, error) {
	list := &provisioningv1.DPUList{}
	if err := r.RuntimeClient.List(ctx, list); err != nil {
		return nil, fmt.Errorf("listing DPUs named %s: %w", dpuName, err)
	}
	var found *provisioningv1.DPU
	for i := range list.Items {
		if list.Items[i].Name != dpuName {
			continue
		}
		if found != nil {
			return nil, newCSRValidationError("multiple DPUs named %q", dpuName)
		}
		found = &list.Items[i]
	}
	if found == nil {
		return nil, newCSRValidationError("DPU %s not found", dpuName)
	}
	return found, nil
}

// validateDPUAgentRequester checks that the CSR requester is entitled to the da-<dpu> identity in
// commonName: the DPU's own bootstrap ServiceAccount, a bootstrap token issued for the DPU, or the
// agent itself renewing its certificate.
// tokenSecret is the bootstrap token Secret and is set only for bootstrap-token requesters.
func validateDPUAgentRequester(username string, extra map[string]certmanager.ExtraValue, commonName string, dpu *provisioningv1.DPU, tokenSecret *corev1.Secret) error {
	switch {
	case strings.HasPrefix(username, serviceAccountUsernamePrefix):
		namespace, name, ok := strings.Cut(strings.TrimPrefix(username, serviceAccountUsernamePrefix), ":")
		if !ok || name != commonName || namespace != dpu.Namespace {
			return newCSRValidationError("service account %q may not request a certificate for %q", username, commonName)
		}
		// The controller issues unbound tokens. These extras mean the token was
		// bound to a Pod or Node, so it came from somewhere else.
		for _, key := range []string{serviceaccount.PodNameKey, serviceaccount.NodeNameKey} {
			if _, bound := extra[key]; bound {
				return newCSRValidationError("service account %q token is bound to a pod or node (%s)", username, key)
			}
		}
		return nil
	case strings.HasPrefix(username, bootstrapTokenUsernamePrefix):
		if tokenSecret.Labels[cutil.LabelDPUName] != dpu.Name || tokenSecret.Labels[cutil.LabelDPUNamespace] != dpu.Namespace {
			return newCSRValidationError("bootstrap token %q was not issued for DPU %s/%s", strings.TrimPrefix(username, bootstrapTokenUsernamePrefix), dpu.Namespace, dpu.Name)
		}
		return nil
	default:
		if username != commonName {
			return newCSRValidationError("requester %q may not request a certificate for %q", username, commonName)
		}
		return nil
	}
}

// validateHostAgentCSR only accepts the exact identity the host agent requests, so a
// bootstrap token holder cannot obtain a certificate for any other user or group.
// The node is not looked up: the host agent creates its DPUNode only after it has
// obtained this certificate.
func (*CSRReconciler) validateHostAgentCSR(_ context.Context, csr *certmanager.CertificateSigningRequest) error {
	if csr.Spec.SignerName != certmanager.KubeAPIServerClientSignerName {
		return newCSRValidationError("unsupported signer %q", csr.Spec.SignerName)
	}

	block, _ := pem.Decode(csr.Spec.Request)
	if block == nil {
		return newCSRValidationError("invalid CSR PEM payload")
	}

	request, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return newCSRValidationError("parsing CSR request: %v", err)
	}
	if err := request.CheckSignature(); err != nil {
		return newCSRValidationError("invalid CSR signature: %v", err)
	}

	if _, ok := providentity.NodeNameFromHostAgentUsername(request.Subject.CommonName); !ok {
		return newCSRValidationError("common name %q must match %s", request.Subject.CommonName, providentity.HostAgentUsername("{node-name}"))
	}
	if len(request.Subject.Organization) != 1 || request.Subject.Organization[0] != providentity.HostAgentOrganization {
		return newCSRValidationError("organization must be %q", providentity.HostAgentOrganization)
	}
	return nil
}

func (r *CSRReconciler) updateApprovalCondition(
	ctx context.Context,
	csr *certmanager.CertificateSigningRequest,
	conditionType certmanager.RequestConditionType,
	reason string,
	message string,
) error {
	csr = csr.DeepCopy()
	csr.Status.Conditions = append(csr.Status.Conditions, certmanager.CertificateSigningRequestCondition{
		Type:               conditionType,
		Status:             corev1.ConditionTrue,
		Reason:             reason,
		Message:            message,
		LastUpdateTime:     metav1.Now(),
		LastTransitionTime: metav1.Now(),
	})
	// The approval is written from a copy, so the reconciled csr looks unchanged and only this span
	// keeps its reconcile in the trace.
	return tracing.InSpan(ctx, "csr.k8s.updateApproval", func(ctx context.Context) error {
		_, err := r.ClientSet.CertificatesV1().CertificateSigningRequests().UpdateApproval(ctx, csr.Name, csr, metav1.UpdateOptions{})
		return err
	})
}
