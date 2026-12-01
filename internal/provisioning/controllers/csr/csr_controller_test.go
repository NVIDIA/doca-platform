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

package csr

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	hostutil "github.com/nvidia/doca-platform/internal/provisioning/hostagent/util"
	providentity "github.com/nvidia/doca-platform/internal/provisioning/utils/certificate/identity"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	certmanager "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("CSR Controller", func() {
	Describe("shouldProcessCSRObject", func() {
		It("selects host-agent bootstrap group", func() {
			Expect(shouldProcessCSRObject(&certmanager.CertificateSigningRequest{
				Spec: certmanager.CertificateSigningRequestSpec{
					Groups: []string{hostAgentBootstrapGroup},
				},
			})).To(BeTrue())
		})

		It("selects dpu-agent bootstrap group", func() {
			Expect(shouldProcessCSRObject(&certmanager.CertificateSigningRequest{
				Spec: certmanager.CertificateSigningRequestSpec{
					Groups: []string{cutil.DPUAgentBootstrapGroup},
				},
			})).To(BeTrue())
		})

		It("selects dpu-agent certificate organization group", func() {
			Expect(shouldProcessCSRObject(&certmanager.CertificateSigningRequest{
				Spec: certmanager.CertificateSigningRequestSpec{
					Groups: []string{providentity.DPUAgentOrganization},
				},
			})).To(BeTrue())
		})

		It("ignores unrelated groups", func() {
			Expect(shouldProcessCSRObject(&certmanager.CertificateSigningRequest{
				Spec: certmanager.CertificateSigningRequestSpec{
					Groups: []string{"system:authenticated"},
				},
			})).To(BeFalse())
		})

		It("ignores non-CSR objects", func() {
			Expect(shouldProcessCSRObject(&corev1.Secret{})).To(BeFalse())
		})

		It("selects a CSR requested by a DPU agent bootstrap ServiceAccount", func() {
			Expect(shouldProcessCSRObject(&certmanager.CertificateSigningRequest{
				Spec: certmanager.CertificateSigningRequestSpec{
					Username: "system:serviceaccount:" + hostutil.DPFNamespace + ":da-dpu-01",
					Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + hostutil.DPFNamespace, "system:authenticated"},
				},
			})).To(BeTrue())
		})

		It("selects a DPU agent bootstrap ServiceAccount in any namespace", func() {
			Expect(shouldProcessCSRObject(&certmanager.CertificateSigningRequest{
				Spec: certmanager.CertificateSigningRequestSpec{
					Username: "system:serviceaccount:other-namespace:da-dpu-01",
					Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:other-namespace", "system:authenticated"},
				},
			})).To(BeTrue())
		})

		It("ignores CSRs from unrelated ServiceAccounts", func() {
			for _, username := range []string{
				"system:serviceaccount:" + hostutil.DPFNamespace + ":some-controller",
				"system:serviceaccount:other-namespace:some-controller",
			} {
				Expect(shouldProcessCSRObject(&certmanager.CertificateSigningRequest{
					Spec: certmanager.CertificateSigningRequestSpec{
						Username: username,
						Groups:   []string{"system:serviceaccounts", "system:authenticated"},
					},
				})).To(BeFalse(), username)
			}
		})
	})

	Describe("isDPUAgentCSR", func() {
		It("treats dpu bootstrap csr as dpu-agent csr", func() {
			Expect(isDPUAgentCSR(&certmanager.CertificateSigningRequest{
				Spec: certmanager.CertificateSigningRequestSpec{
					Groups: []string{cutil.DPUAgentBootstrapGroup},
				},
			})).To(BeTrue())
		})

		It("treats dpu organization csr as dpu-agent csr", func() {
			Expect(isDPUAgentCSR(&certmanager.CertificateSigningRequest{
				Spec: certmanager.CertificateSigningRequestSpec{
					Groups: []string{providentity.DPUAgentOrganization},
				},
			})).To(BeTrue())
		})

		It("does not treat unrelated csr as dpu-agent csr", func() {
			Expect(isDPUAgentCSR(&certmanager.CertificateSigningRequest{
				Spec: certmanager.CertificateSigningRequestSpec{
					Groups: []string{"unrelated-group"},
				},
			})).To(BeFalse())
		})

		It("treats a DPU agent ServiceAccount csr as dpu-agent csr", func() {
			Expect(isDPUAgentCSR(&certmanager.CertificateSigningRequest{
				Spec: certmanager.CertificateSigningRequestSpec{
					Username: "system:serviceaccount:" + hostutil.DPFNamespace + ":da-dpu-01",
				},
			})).To(BeTrue())
		})

		hostAgentGroupCSR := func(commonName string, organization ...string) *certmanager.CertificateSigningRequest {
			csr := newTestCSR(testCSRSpec{
				commonName:   commonName,
				organization: organization,
				signerName:   certmanager.KubeAPIServerClientSignerName,
				username:     "system:bootstrap:abc123",
			})
			csr.Spec.Groups = []string{hostAgentBootstrapGroup}
			return csr
		}

		It("treats a host-agent requester asking for a DPU agent identity as dpu-agent csr", func() {
			Expect(isDPUAgentCSR(hostAgentGroupCSR("da-dpu-01", providentity.DPUAgentOrganization))).To(BeTrue())
		})

		It("treats a host-agent requester asking for the DPU agent organization as dpu-agent csr", func() {
			Expect(isDPUAgentCSR(hostAgentGroupCSR("dpf:host-agent:node-1", providentity.DPUAgentOrganization))).To(BeTrue())
		})

		It("treats a host-agent requester asking for a DPU agent common name as dpu-agent csr", func() {
			Expect(isDPUAgentCSR(hostAgentGroupCSR("da-dpu-01", "dpf:host-agent"))).To(BeTrue())
		})

		It("does not treat a host-agent csr as dpu-agent csr", func() {
			Expect(isDPUAgentCSR(hostAgentGroupCSR("dpf:host-agent:node-1", "dpf:host-agent"))).To(BeFalse())
		})
	})

	Describe("validateDPUAgentCSR", func() {
		It("accepts valid DPU agent CSR", func() {
			reconciler := &CSRReconciler{
				RuntimeClient: newFakeRuntimeClient(newTestDPU()),
			}

			csr := newTestCSR(testCSRSpec{
				commonName:   providentity.DPUAgentUsername("dpu-01"),
				organization: []string{providentity.DPUAgentOrganization},
				signerName:   certmanager.KubeAPIServerClientSignerName,
				username:     providentity.DPUAgentUsername("dpu-01"),
			})

			Expect(reconciler.validateDPUAgentCSR(ctx, csr)).To(Succeed())
		})

		It("reports an error for unsupported signer", func() {
			reconciler := &CSRReconciler{
				RuntimeClient: newFakeRuntimeClient(newTestDPU()),
			}

			csr := newTestCSR(testCSRSpec{
				commonName:   providentity.DPUAgentUsername("dpu-01"),
				organization: []string{providentity.DPUAgentOrganization},
				signerName:   "example.com/custom-signer",
				username:     providentity.DPUAgentUsername("dpu-01"),
			})

			expectValidationErrorContains(reconciler.validateDPUAgentCSR(ctx, csr), "unsupported signer")
		})

		It("reports an error for invalid common name", func() {
			reconciler := &CSRReconciler{
				RuntimeClient: newFakeRuntimeClient(newTestDPU()),
			}

			csr := newTestCSR(testCSRSpec{
				commonName:   "not-a-dpu-agent",
				organization: []string{providentity.DPUAgentOrganization},
				signerName:   certmanager.KubeAPIServerClientSignerName,
				username:     providentity.DPUAgentUsername("dpu-01"),
			})

			expectValidationErrorContains(reconciler.validateDPUAgentCSR(ctx, csr), "must match da-{dpu-name}")
		})

		It("reports an error for invalid organization", func() {
			reconciler := &CSRReconciler{
				RuntimeClient: newFakeRuntimeClient(newTestDPU()),
			}

			csr := newTestCSR(testCSRSpec{
				commonName:   providentity.DPUAgentUsername("dpu-01"),
				organization: []string{"system:nodes"},
				signerName:   certmanager.KubeAPIServerClientSignerName,
				username:     providentity.DPUAgentUsername("dpu-01"),
			})

			expectValidationErrorContains(reconciler.validateDPUAgentCSR(ctx, csr), "organization must be")
		})

		It("reports an error when the DPU does not exist", func() {
			reconciler := &CSRReconciler{
				RuntimeClient: newFakeRuntimeClient(),
			}

			csr := newTestCSR(testCSRSpec{
				commonName:   providentity.DPUAgentUsername("dpu-01"),
				organization: []string{providentity.DPUAgentOrganization},
				signerName:   certmanager.KubeAPIServerClientSignerName,
				username:     providentity.DPUAgentUsername("dpu-01"),
			})

			expectValidationErrorContains(reconciler.validateDPUAgentCSR(ctx, csr), "DPU dpu-01 not found")
		})

		It("accepts a renewal when the only DPU with the name is outside the DPF namespace", func() {
			otherDPU := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu-01",
					Namespace: "other-namespace",
				},
			}
			reconciler := &CSRReconciler{
				RuntimeClient: newFakeRuntimeClient(otherDPU),
			}
			csr := newTestCSR(testCSRSpec{
				commonName:   providentity.DPUAgentUsername("dpu-01"),
				organization: []string{providentity.DPUAgentOrganization},
				signerName:   certmanager.KubeAPIServerClientSignerName,
				username:     providentity.DPUAgentUsername("dpu-01"),
			})

			Expect(reconciler.validateDPUAgentCSR(ctx, csr)).To(Succeed())
		})

		It("rejects a renewal when DPUs with the same name exist in two namespaces", func() {
			dpfDPU := newTestDPU()
			otherDPU := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpu-01",
					Namespace: "other-namespace",
				},
			}
			reconciler := &CSRReconciler{
				RuntimeClient: newFakeRuntimeClient(dpfDPU, otherDPU),
			}
			csr := newTestCSR(testCSRSpec{
				commonName:   providentity.DPUAgentUsername("dpu-01"),
				organization: []string{providentity.DPUAgentOrganization},
				signerName:   certmanager.KubeAPIServerClientSignerName,
				username:     providentity.DPUAgentUsername("dpu-01"),
			})

			expectValidationErrorContains(reconciler.validateDPUAgentCSR(ctx, csr), `multiple DPUs named "dpu-01"`)
		})
	})

	Describe("validateDPUAgentCSR requester check", func() {
		bootstrapTokenSecret := func(dpuName, dpuNamespace string) *corev1.Secret {
			labels := map[string]string{}
			if dpuName != "" {
				labels[cutil.LabelDPUName] = dpuName
			}
			if dpuNamespace != "" {
				labels[cutil.LabelDPUNamespace] = dpuNamespace
			}
			return &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bootstrap-token-abc123",
					Namespace: "kube-system",
					Labels:    labels,
				},
				Type: corev1.SecretTypeBootstrapToken,
			}
		}

		validateWithExtra := func(username string, extra map[string]certmanager.ExtraValue, objects ...client.Object) error {
			reconciler := &CSRReconciler{RuntimeClient: newFakeRuntimeClient(append([]client.Object{newTestDPU()}, objects...)...)}
			csr := newTestCSR(testCSRSpec{
				commonName:   providentity.DPUAgentUsername("dpu-01"),
				organization: []string{providentity.DPUAgentOrganization},
				signerName:   certmanager.KubeAPIServerClientSignerName,
				username:     username,
			})
			csr.Spec.Extra = extra
			return reconciler.validateDPUAgentCSR(ctx, csr)
		}
		validate := func(username string, objects ...client.Object) error {
			return validateWithExtra(username, nil, objects...)
		}
		dpuServiceAccount := "system:serviceaccount:" + hostutil.DPFNamespace + ":da-dpu-01"

		It("accepts the DPU's own ServiceAccount", func() {
			Expect(validate(dpuServiceAccount)).To(Succeed())
		})

		It("rejects the DPU's ServiceAccount with a pod-bound token", func() {
			expectValidationErrorContains(validateWithExtra(dpuServiceAccount, map[string]certmanager.ExtraValue{
				serviceaccount.PodNameKey: {"p"},
			}), "bound to a pod or node")
		})

		It("rejects the DPU's ServiceAccount with a node-bound token", func() {
			expectValidationErrorContains(validateWithExtra(dpuServiceAccount, map[string]certmanager.ExtraValue{
				serviceaccount.NodeNameKey: {"n"},
			}), "bound to a pod or node")
		})

		It("accepts the DPU's ServiceAccount with unrelated token extras", func() {
			Expect(validateWithExtra(dpuServiceAccount, map[string]certmanager.ExtraValue{
				"authentication.kubernetes.io/credential-id": {"JTI=x"},
			})).To(Succeed())
		})

		It("rejects a ServiceAccount with a different name", func() {
			expectValidationErrorContains(validate("system:serviceaccount:"+hostutil.DPFNamespace+":da-dpu-02"), "may not request a certificate for")
		})

		It("rejects a ServiceAccount in a different namespace", func() {
			expectValidationErrorContains(validate("system:serviceaccount:other-namespace:da-dpu-01"), "DPU other-namespace/dpu-01 not found")
		})

		It("accepts a ServiceAccount for a DPU outside the DPF namespace", func() {
			dpu := newTestDPU()
			dpu.Namespace = "other-namespace"
			Expect(validateWithExtra("system:serviceaccount:other-namespace:da-dpu-01", nil, dpu)).To(Succeed())
		})

		It("accepts a bootstrap token issued for the DPU", func() {
			Expect(validate("system:bootstrap:abc123", bootstrapTokenSecret("dpu-01", hostutil.DPFNamespace))).To(Succeed())
		})

		It("rejects a bootstrap token issued for another DPU", func() {
			expectValidationErrorContains(validate("system:bootstrap:abc123", bootstrapTokenSecret("dpu-02", hostutil.DPFNamespace)), "was not issued for DPU")
		})

		It("rejects a bootstrap token labeled for another namespace", func() {
			expectValidationErrorContains(validate("system:bootstrap:abc123", bootstrapTokenSecret("dpu-01", "other-namespace")), "DPU other-namespace/dpu-01 not found")
		})

		It("accepts a bootstrap token for a DPU outside the DPF namespace", func() {
			dpu := newTestDPU()
			dpu.Namespace = "other-namespace"
			Expect(validateWithExtra("system:bootstrap:abc123", nil, dpu, bootstrapTokenSecret("dpu-01", "other-namespace"))).To(Succeed())
		})

		It("rejects an unlabelled bootstrap token", func() {
			expectValidationErrorContains(validate("system:bootstrap:abc123", bootstrapTokenSecret("", "")), "was not issued for a DPU")
		})

		It("rejects a host-agent bootstrap token", func() {
			hostAgentTokenSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bootstrap-token-abc123",
					Namespace: "kube-system",
				},
				Type: corev1.SecretTypeBootstrapToken,
				Data: map[string][]byte{"auth-extra-groups": []byte(hostAgentBootstrapGroup)},
			}
			expectValidationErrorContains(validate("system:bootstrap:abc123", hostAgentTokenSecret), "was not issued for a DPU")
		})

		It("rejects a bootstrap token whose Secret is missing", func() {
			expectValidationErrorContains(validate("system:bootstrap:abc123"), "bootstrap token \"abc123\" not found")
		})

		It("rejects a malformed bootstrap token ID", func() {
			expectValidationErrorContains(validate("system:bootstrap:../x"), "invalid bootstrap token ID")
		})

		It("accepts a renewal by the agent itself", func() {
			Expect(validate(providentity.DPUAgentUsername("dpu-01"))).To(Succeed())
		})

		It("rejects a renewal by another identity", func() {
			expectValidationErrorContains(validate(providentity.DPUAgentUsername("dpu-02")), "may not request a certificate for")
		})
	})

	Describe("validateHostAgentCSR", func() {
		reconciler := &CSRReconciler{}

		It("accepts valid host agent CSR", func() {
			csr := newTestCSR(testCSRSpec{
				commonName:   providentity.HostAgentUsername("worker-01"),
				organization: []string{providentity.HostAgentOrganization},
				signerName:   certmanager.KubeAPIServerClientSignerName,
			})

			Expect(reconciler.validateHostAgentCSR(ctx, csr)).To(Succeed())
		})

		It("reports an error for unsupported signer", func() {
			csr := newTestCSR(testCSRSpec{
				commonName:   providentity.HostAgentUsername("worker-01"),
				organization: []string{providentity.HostAgentOrganization},
				signerName:   certmanager.KubeletServingSignerName,
			})

			expectValidationErrorContains(reconciler.validateHostAgentCSR(ctx, csr), "unsupported signer")
		})

		It("reports an error for invalid CSR payload", func() {
			csr := newTestCSR(testCSRSpec{
				commonName:   providentity.HostAgentUsername("worker-01"),
				organization: []string{providentity.HostAgentOrganization},
				signerName:   certmanager.KubeAPIServerClientSignerName,
			})
			csr.Spec.Request = []byte("not a pem")

			expectValidationErrorContains(reconciler.validateHostAgentCSR(ctx, csr), "invalid CSR PEM payload")
		})

		DescribeTable("reports an error for a common name other than the host agent identity",
			func(commonName string) {
				csr := newTestCSR(testCSRSpec{
					commonName:   commonName,
					organization: []string{providentity.HostAgentOrganization},
					signerName:   certmanager.KubeAPIServerClientSignerName,
				})

				expectValidationErrorContains(reconciler.validateHostAgentCSR(ctx, csr), "must match dpf:host-agent:{node-name}")
			},
			Entry("kube-controller-manager", "system:kube-controller-manager"),
			Entry("node identity", "system:node:worker-01"),
			Entry("cluster admin user", "kubernetes-admin"),
			Entry("empty node name", "dpf:host-agent:"),
			Entry("empty common name", ""),
		)

		DescribeTable("reports an error for organizations other than the host agent group",
			func(organization []string) {
				csr := newTestCSR(testCSRSpec{
					commonName:   providentity.HostAgentUsername("worker-01"),
					organization: organization,
					signerName:   certmanager.KubeAPIServerClientSignerName,
				})

				expectValidationErrorContains(reconciler.validateHostAgentCSR(ctx, csr), "organization must be")
			},
			Entry("system:masters", []string{"system:masters"}),
			Entry("kubeadm cluster admins", []string{"kubeadm:cluster-admins"}),
			Entry("system:nodes", []string{"system:nodes"}),
			Entry("dpu agents", []string{providentity.DPUAgentOrganization}),
			Entry("host agent plus a privileged group", []string{providentity.HostAgentOrganization, "system:masters"}),
			Entry("no organization", nil),
		)
	})

	Describe("Reconcile", func() {
		It("leaves a forged host agent CSR pending", func() {
			csr := newTestCSR(testCSRSpec{
				commonName:   providentity.HostAgentUsername("worker-01"),
				organization: []string{"kubeadm:cluster-admins"},
				signerName:   certmanager.KubeAPIServerClientSignerName,
				groups:       []string{hostAgentBootstrapGroup, "system:authenticated"},
			})
			// ClientSet is nil: reaching the approval call would panic.
			reconciler := &CSRReconciler{RuntimeClient: newFakeRuntimeClient(csr)}

			result, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(csr)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))
		})
	})
})

type testCSRSpec struct {
	commonName   string
	organization []string
	signerName   string
	groups       []string
	username     string
}

func newTestCSR(spec testCSRSpec) *certmanager.CertificateSigningRequest {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	Expect(err).NotTo(HaveOccurred())

	requestDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{
			CommonName:   spec.commonName,
			Organization: spec.organization,
		},
	}, privateKey)
	Expect(err).NotTo(HaveOccurred())

	return &certmanager.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-csr",
		},
		Spec: certmanager.CertificateSigningRequestSpec{
			Request:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: requestDER}),
			SignerName: spec.signerName,
			Groups:     spec.groups,
			Username:   spec.username,
		},
	}
}

func newFakeRuntimeClient(objects ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
	Expect(certmanager.AddToScheme(scheme)).To(Succeed())
	Expect(corev1.AddToScheme(scheme)).To(Succeed())

	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func newTestDPU() *provisioningv1.DPU {
	return &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dpu-01",
			Namespace: hostutil.DPFNamespace,
		},
	}
}

func expectValidationErrorContains(err error, wantSubstring string) {
	var validationErr *csrValidationError
	Expect(errors.As(err, &validationErr)).To(BeTrue(), "expected csrValidationError")
	Expect(validationErr.Error()).To(ContainSubstring(wantSubstring))
}
