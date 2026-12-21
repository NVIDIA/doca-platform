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
	"net/http"
	"os"
	"path/filepath"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	hostutil "github.com/nvidia/doca-platform/internal/provisioning/hostagent/util"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	authenticationv1 "k8s.io/api/authentication/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	_ = corev1.AddToScheme(s)
	_ = coordinationv1.AddToScheme(s)
	_ = rbacv1.AddToScheme(s)
	_ = provisioningv1.AddToScheme(s)
	return s
}

// fullLifetimeTokenClient is a fake client whose TokenRequests report the full
// bootstrap lifetime. The controller-runtime fake leaves ExpirationTimestamp empty.
func fullLifetimeTokenClient(scheme *runtime.Scheme, objects ...client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceCreate: stampTokenLifetime(AgentBootstrapTokenExpiration)}).Build()
}

// stampTokenLifetime returns a fake-client callback that sets the issued token's lifetime.
func stampTokenLifetime(lifetime time.Duration) func(context.Context, client.Client, string, client.Object, client.Object, ...client.SubResourceCreateOption) error {
	return func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
		err := c.SubResource(subResourceName).Create(ctx, obj, subResource, opts...)
		if tr, ok := subResource.(*authenticationv1.TokenRequest); ok && subResourceName == "token" && err == nil {
			tr.Status.ExpirationTimestamp = metav1.Time{Time: time.Now().Add(lifetime)}
		}
		return err
	}
}

// expectNoCSRClusterRoleBinding asserts the DPU's CSR-creator ClusterRoleBinding does not exist.
func expectNoCSRClusterRoleBinding(c client.Client, dpuName, dpuNamespace string) {
	GinkgoHelper()
	err := c.Get(context.Background(), client.ObjectKey{Name: DPUAgentCSRClusterRoleBindingName(dpuName, dpuNamespace)}, &rbacv1.ClusterRoleBinding{})
	Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected no CSR ClusterRoleBinding, got err=%v", err)
}

func newTestDPU(namespace string) *provisioningv1.DPU {
	return &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dpu-01",
			Namespace: namespace,
			UID:       types.UID("test-uid-12345"),
		},
	}
}

var _ = Describe("ZT Bootstrap", func() {
	var (
		ctx    context.Context
		scheme *runtime.Scheme
		dpu    *provisioningv1.DPU
	)

	BeforeEach(func() {
		ctx = context.Background()
		scheme = newTestScheme()
		dpu = newTestDPU("dpf-operator-system")
		dpu.Spec.DPUFlavor = "dpf-provisioning-hbn"
	})

	Describe("CreateDPUAgentRole", func() {
		It("should create a role with correct rules", func() {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			dpu.Spec.BlueFieldSoftware = ptr.To("bfs-1")
			flavor := &provisioningv1.DPUFlavor{
				Spec: provisioningv1.DPUFlavorSpec{
					ConfigFiles: []provisioningv1.ConfigFile{
						{
							Type: ptr.To(provisioningv1.ConfigFileTypeAgentApplied),
							ContentFrom: &provisioningv1.ConfigFileContentSource{
								ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
									LocalObjectReference: corev1.LocalObjectReference{Name: "doca-profile"},
									Key:                  "profile.conf",
								},
							},
						},
					},
				},
			}

			err := CreateDPUAgentRole(ctx, fakeClient, scheme, dpu, flavor, "")
			Expect(err).NotTo(HaveOccurred())

			role := &rbacv1.Role{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "da-dpu-01",
				Namespace: "dpf-operator-system",
			}, role)).To(Succeed())

			Expect(role.Rules).To(HaveLen(7))
			Expect(role.Rules[0].APIGroups).To(Equal([]string{"provisioning.dpu.nvidia.com"}))
			Expect(role.Rules[0].Resources).To(Equal([]string{"dpus"}))
			Expect(role.Rules[0].ResourceNames).To(Equal([]string{"dpu-01"}))
			Expect(role.Rules[0].Verbs).To(Equal([]string{"get", "list", "watch"}))

			Expect(role.Rules[1].Resources).To(Equal([]string{"dpus/status"}))
			Expect(role.Rules[1].ResourceNames).To(Equal([]string{"dpu-01"}))
			Expect(role.Rules[1].Verbs).To(Equal([]string{"patch"}))

			Expect(role.Rules[2].APIGroups).To(Equal([]string{""}))
			Expect(role.Rules[2].Resources).To(Equal([]string{"secrets"}))
			Expect(role.Rules[2].ResourceNames).To(Equal([]string{"dpu-01-kubeadm-join"}))
			Expect(role.Rules[2].Verbs).To(Equal([]string{"get"}))

			Expect(role.Rules[3].APIGroups).To(Equal([]string{"provisioning.dpu.nvidia.com"}))
			Expect(role.Rules[3].Resources).To(Equal([]string{"bluefieldsoftwares"}))
			Expect(role.Rules[3].ResourceNames).To(Equal([]string{"bfs-1"}))
			Expect(role.Rules[3].Verbs).To(Equal([]string{"get"}))
			Expect(role.Rules[4].APIGroups).To(Equal([]string{"provisioning.dpu.nvidia.com"}))
			Expect(role.Rules[4].Resources).To(Equal([]string{"dpuflavors"}))
			Expect(role.Rules[4].ResourceNames).To(Equal([]string{"dpf-provisioning-hbn"}))
			Expect(role.Rules[4].Verbs).To(Equal([]string{"get"}))
			Expect(role.Rules[5].APIGroups).To(Equal([]string{"coordination.k8s.io"}))
			Expect(role.Rules[5].Resources).To(Equal([]string{"leases"}))
			Expect(role.Rules[5].ResourceNames).To(Equal([]string{"dpu-agent-dpu-01"}))
			Expect(role.Rules[5].Verbs).To(Equal([]string{"get", "update"}))
			Expect(role.Rules[6].APIGroups).To(Equal([]string{""}))
			Expect(role.Rules[6].Resources).To(Equal([]string{"configmaps"}))
			Expect(role.Rules[6].ResourceNames).To(Equal([]string{"doca-profile", "dpf-ca-trust-bundle"}))
			Expect(role.Rules[6].Verbs).To(Equal([]string{"get"}))

			Expect(role.OwnerReferences).To(HaveLen(1))
			Expect(role.OwnerReferences[0].Kind).To(Equal("DPU"))
			Expect(role.OwnerReferences[0].Name).To(Equal("dpu-01"))
		})

		It("should reconcile role when it already exists", func() {
			existingRole := &rbacv1.Role{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "da-dpu-01",
					Namespace: "dpf-operator-system",
				},
				Rules: []rbacv1.PolicyRule{
					{
						APIGroups: []string{"provisioning.dpu.nvidia.com"},
						Resources: []string{"dpus"},
						Verbs:     []string{"get"},
					},
				},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existingRole).Build()
			dpu.Spec.BlueFieldSoftware = ptr.To("bfs-1")

			Expect(CreateDPUAgentRole(ctx, fakeClient, scheme, dpu, nil, "")).To(Succeed())
			Expect(CreateDPUAgentRole(ctx, fakeClient, scheme, dpu, nil, "")).To(Succeed())
		})

		It("should grant access to dpf-ca-trust-bundle even when flavor has no configmap references", func() {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			dpu.Spec.BlueFieldSoftware = ptr.To("bfs-1")

			Expect(CreateDPUAgentRole(ctx, fakeClient, scheme, dpu, nil, "")).To(Succeed())

			role := &rbacv1.Role{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "da-dpu-01",
				Namespace: "dpf-operator-system",
			}, role)).To(Succeed())
			Expect(role.Rules).To(HaveLen(7))
			Expect(role.Rules[4].APIGroups).To(Equal([]string{"provisioning.dpu.nvidia.com"}))
			Expect(role.Rules[4].Resources).To(Equal([]string{"dpuflavors"}))
			Expect(role.Rules[4].ResourceNames).To(Equal([]string{"dpf-provisioning-hbn"}))
			Expect(role.Rules[4].Verbs).To(Equal([]string{"get"}))
			Expect(role.Rules[6].Resources).To(Equal([]string{"configmaps"}))
			Expect(role.Rules[6].ResourceNames).To(Equal([]string{"dpf-ca-trust-bundle"}))
			Expect(role.Rules[6].Verbs).To(Equal([]string{"get"}))
		})

		It("should grant a configured trust bundle alongside the default one", func() {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			dpu.Spec.BlueFieldSoftware = ptr.To("bfs-1")

			Expect(CreateDPUAgentRole(ctx, fakeClient, scheme, dpu, nil, "custom-ca-trust-bundle")).To(Succeed())

			role := &rbacv1.Role{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "da-dpu-01",
				Namespace: "dpf-operator-system",
			}, role)).To(Succeed())
			Expect(role.Rules[6].Resources).To(Equal([]string{"configmaps"}))
			// The default stays granted so an agent still reading it across a name change, or one
			// provisioned before the name was configurable, is not denied the bundle.
			Expect(role.Rules[6].ResourceNames).To(Equal([]string{"custom-ca-trust-bundle", "dpf-ca-trust-bundle"}))
		})

		It("should update existing role when configmap references change", func() {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

			Expect(CreateDPUAgentRole(ctx, fakeClient, scheme, dpu, nil, "")).To(Succeed())
			flavor := &provisioningv1.DPUFlavor{
				Spec: provisioningv1.DPUFlavorSpec{
					ConfigFiles: []provisioningv1.ConfigFile{
						{
							Type: ptr.To(provisioningv1.ConfigFileTypeAgentApplied),
							ContentFrom: &provisioningv1.ConfigFileContentSource{
								ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
									LocalObjectReference: corev1.LocalObjectReference{Name: "cfg-a"},
									Key:                  "k",
								},
							},
						},
						{
							Type: ptr.To(provisioningv1.ConfigFileTypeAgentApplied),
							ContentFrom: &provisioningv1.ConfigFileContentSource{
								ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
									LocalObjectReference: corev1.LocalObjectReference{Name: "cfg-b"},
									Key:                  "k",
								},
							},
						},
					},
				},
			}
			Expect(CreateDPUAgentRole(ctx, fakeClient, scheme, dpu, flavor, "")).To(Succeed())

			role := &rbacv1.Role{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "da-dpu-01",
				Namespace: "dpf-operator-system",
			}, role)).To(Succeed())
			Expect(role.Rules).To(HaveLen(7))
			Expect(role.Rules[0].Verbs).To(Equal([]string{"get", "list", "watch"}))
			Expect(role.Rules[1].Verbs).To(Equal([]string{"patch"}))
			Expect(role.Rules[6].Resources).To(Equal([]string{"configmaps"}))
			Expect(role.Rules[6].ResourceNames).To(Equal([]string{"cfg-a", "cfg-b", "dpf-ca-trust-bundle"}))
		})
	})

	Describe("EnsureDPUAgentLease", func() {
		It("creates the heartbeat lease held by the DPU's UID and hands it to a recreated DPU", func() {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			Expect(EnsureDPUAgentLease(ctx, fakeClient, scheme, dpu)).To(Succeed())

			lease := &coordinationv1.Lease{}
			key := types.NamespacedName{Name: "dpu-agent-dpu-01", Namespace: "dpf-operator-system"}
			Expect(fakeClient.Get(ctx, key, lease)).To(Succeed())
			Expect(lease.Spec.HolderIdentity).To(HaveValue(Equal("test-uid-12345")))
			Expect(lease.OwnerReferences).To(ConsistOf(HaveField("UID", dpu.UID)))

			lease.Spec.RenewTime = ptr.To(metav1.NowMicro())
			Expect(fakeClient.Update(ctx, lease)).To(Succeed())
			Expect(EnsureDPUAgentLease(ctx, fakeClient, scheme, dpu)).To(Succeed())
			Expect(fakeClient.Get(ctx, key, lease)).To(Succeed())
			Expect(lease.Spec.RenewTime).NotTo(BeNil(), "ensuring the lease keeps the agent's renewal")

			dpu.UID = "recreated-uid"
			Expect(EnsureDPUAgentLease(ctx, fakeClient, scheme, dpu)).To(Succeed())
			Expect(fakeClient.Get(ctx, key, lease)).To(Succeed())
			Expect(lease.Spec.HolderIdentity).To(HaveValue(Equal("recreated-uid")))
			Expect(lease.Spec.RenewTime).To(BeNil(), "the previous agent's renewal does not count for the new DPU")
			Expect(lease.OwnerReferences).To(ConsistOf(HaveField("UID", dpu.UID)))
		})

		It("should grant access to dmsBlueprint.blueprintRef.name and deduplicate with configFiles", func() {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			flavor := &provisioningv1.DPUFlavor{
				Spec: provisioningv1.DPUFlavorSpec{
					DMSBlueprint: provisioningv1.DMSBlueprintSpec{
						BlueprintRef: provisioningv1.BlueprintConfigMapRef{
							Name: "spcx-blueprints-r1",
						},
						Profile: "ra22-SPX_Multiplane",
					},
					ConfigFiles: []provisioningv1.ConfigFile{
						{
							Type: ptr.To(provisioningv1.ConfigFileTypeAgentApplied),
							ContentFrom: &provisioningv1.ConfigFileContentSource{
								ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "spcx-blueprints-r1",
									},
									Key: "extra.conf",
								},
							},
						},
						{
							Type: ptr.To(provisioningv1.ConfigFileTypeAgentApplied),
							ContentFrom: &provisioningv1.ConfigFileContentSource{
								ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: "doca-profile",
									},
									Key: "profile.conf",
								},
							},
						},
					},
				},
			}

			Expect(CreateDPUAgentRole(ctx, fakeClient, scheme, dpu, flavor, "")).To(Succeed())

			role := &rbacv1.Role{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "da-dpu-01",
				Namespace: "dpf-operator-system",
			}, role)).To(Succeed())
			Expect(role.Rules[5].Resources).To(Equal([]string{"configmaps"}))
			Expect(role.Rules[5].ResourceNames).To(Equal([]string{"doca-profile", "dpf-ca-trust-bundle", "spcx-blueprints-r1"}))
			Expect(role.Rules[5].Verbs).To(Equal([]string{"get"}))
		})
	})

	Describe("EnsureDPUAgentRoleForCurrentFlavor", func() {
		It("rewrites leftover Role resourceNames to the current spec.dpuFlavor", func() {
			dpu.Spec.DPUFlavor = "new-flavor"
			existing := &rbacv1.Role{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "da-dpu-01",
					Namespace: "dpf-operator-system",
				},
				Rules: []rbacv1.PolicyRule{{
					APIGroups:     []string{ProvisioningGroupName},
					Resources:     []string{"dpuflavors"},
					ResourceNames: []string{"old-flavor"},
					Verbs:         []string{"get"},
				}},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()

			Expect(EnsureDPUAgentRoleForCurrentFlavor(ctx, fakeClient, scheme, dpu, "")).To(Succeed())

			role := &rbacv1.Role{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "da-dpu-01",
				Namespace: "dpf-operator-system",
			}, role)).To(Succeed())
			Expect(role.Rules[4].Resources).To(Equal([]string{"dpuflavors"}))
			Expect(role.Rules[4].ResourceNames).To(Equal([]string{"new-flavor"}))
		})

		It("grants get on dmsBlueprint.blueprintRef.name from the current DPUFlavor", func() {
			flavor := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{
					Name:      dpu.Spec.DPUFlavor,
					Namespace: dpu.Namespace,
				},
				Spec: provisioningv1.DPUFlavorSpec{
					DMSBlueprint: provisioningv1.DMSBlueprintSpec{
						BlueprintRef: provisioningv1.BlueprintConfigMapRef{
							Name: "spcx-blueprints-r1",
						},
						Profile: "ra22-SPX_Multiplane",
					},
				},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(flavor).Build()

			Expect(EnsureDPUAgentRoleForCurrentFlavor(ctx, fakeClient, scheme, dpu, "")).To(Succeed())

			role := &rbacv1.Role{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "da-dpu-01",
				Namespace: "dpf-operator-system",
			}, role)).To(Succeed())
			Expect(role.Rules[5].Resources).To(Equal([]string{"configmaps"}))
			Expect(role.Rules[5].ResourceNames).To(Equal([]string{"dpf-ca-trust-bundle", "spcx-blueprints-r1"}))
		})
	})

	Describe("CreateDPUAgentRoleBinding", func() {
		It("should create a role binding with correct subject", func() {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

			err := CreateDPUAgentRoleBinding(ctx, fakeClient, scheme, dpu, "da-dpu-01")
			Expect(err).NotTo(HaveOccurred())

			rb := &rbacv1.RoleBinding{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "da-dpu-01",
				Namespace: "dpf-operator-system",
			}, rb)).To(Succeed())

			Expect(rb.Subjects).To(HaveLen(1))
			Expect(rb.Subjects[0].Kind).To(Equal(rbacv1.UserKind))
			Expect(rb.Subjects[0].Name).To(Equal("da-dpu-01"))
			Expect(rb.Subjects[0].APIGroup).To(Equal(rbacv1.GroupName))

			Expect(rb.RoleRef.Kind).To(Equal("Role"))
			Expect(rb.RoleRef.Name).To(Equal("da-dpu-01"))
			Expect(rb.RoleRef.APIGroup).To(Equal(rbacv1.GroupName))

			Expect(rb.OwnerReferences).To(HaveLen(1))
			Expect(rb.OwnerReferences[0].Kind).To(Equal("DPU"))
			Expect(rb.OwnerReferences[0].Name).To(Equal("dpu-01"))
			Expect(rb.OwnerReferences[0].UID).To(Equal(dpu.UID))
		})

		It("should create a role binding with a SPIFFE URI subject", func() {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			spiffeURI := "spiffe://example.trust.domain/ns/dpf-operator-system/dpu/serial123"

			err := CreateDPUAgentRoleBinding(ctx, fakeClient, scheme, dpu, spiffeURI)
			Expect(err).NotTo(HaveOccurred())

			rb := &rbacv1.RoleBinding{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "da-dpu-01",
				Namespace: "dpf-operator-system",
			}, rb)).To(Succeed())

			Expect(rb.Subjects).To(HaveLen(1))
			Expect(rb.Subjects[0].Kind).To(Equal(rbacv1.UserKind))
			Expect(rb.Subjects[0].Name).To(Equal(spiffeURI))
			Expect(rb.Subjects[0].APIGroup).To(Equal(rbacv1.GroupName))
		})

		It("should not fail when role binding already exists", func() {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

			Expect(CreateDPUAgentRoleBinding(ctx, fakeClient, scheme, dpu, "da-dpu-01")).To(Succeed())
			Expect(CreateDPUAgentRoleBinding(ctx, fakeClient, scheme, dpu, "da-dpu-01")).To(Succeed())
		})

		It("should not fail, and should leave the existing binding untouched, when a stale cache causes Create to race an existing role binding", func() {
			existing := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{
				Name: "da-dpu-01", Namespace: "dpf-operator-system",
			}}
			// Simulate a stale-cache miss on the first Get only; later Gets see real state.
			staleGetDone := false
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(existing).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*rbacv1.RoleBinding); ok && !staleGetDone {
							staleGetDone = true
							return apierrors.NewNotFound(rbacv1.Resource("rolebindings"), key.Name)
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).Build()

			Expect(CreateDPUAgentRoleBinding(ctx, fakeClient, scheme, dpu, "da-dpu-01")).To(Succeed())

			// The existing binding is left untouched by this call.
			rb := &rbacv1.RoleBinding{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "da-dpu-01",
				Namespace: "dpf-operator-system",
			}, rb)).To(Succeed())
			Expect(rb.Subjects).To(BeEmpty())
		})

		It("reconciles a stale subject on an existing binding while leaving RoleRef untouched", func() {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

			// First create with the bootstrap-token subject, then re-run with the SPIFFE URI
			// subject to simulate an identity-mode subject swap on an already-existing binding.
			Expect(CreateDPUAgentRoleBinding(ctx, fakeClient, scheme, dpu, "da-dpu-01")).To(Succeed())
			spiffeURI := "spiffe://example.trust.domain/ns/dpf-operator-system/dpu/serial123"
			Expect(CreateDPUAgentRoleBinding(ctx, fakeClient, scheme, dpu, spiffeURI)).To(Succeed())

			rb := &rbacv1.RoleBinding{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "da-dpu-01",
				Namespace: "dpf-operator-system",
			}, rb)).To(Succeed())

			Expect(rb.Subjects).To(HaveLen(1))
			Expect(rb.Subjects[0].Name).To(Equal(spiffeURI), "stale subject must be reconciled")
			// RoleRef is immutable and set on create only; it must remain the original value.
			Expect(rb.RoleRef.Kind).To(Equal("Role"))
			Expect(rb.RoleRef.Name).To(Equal("da-dpu-01"))
			Expect(rb.RoleRef.APIGroup).To(Equal(rbacv1.GroupName))
			Expect(rb.OwnerReferences).To(HaveLen(1))
			Expect(rb.OwnerReferences[0].UID).To(Equal(dpu.UID))
		})
	})

	Describe("CreateDPUAgentBootstrapToken", func() {
		It("should create a bootstrap token", func() {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

			token, err := CreateDPUAgentBootstrapToken(ctx, fakeClient, dpu)
			Expect(err).NotTo(HaveOccurred())
			Expect(token).NotTo(BeEmpty())

			secretList := &corev1.SecretList{}
			Expect(fakeClient.List(ctx, secretList, client.InNamespace("kube-system"))).To(Succeed())
			Expect(secretList.Items).To(HaveLen(1))

			s := secretList.Items[0]
			Expect(s.Name).To(HavePrefix("bootstrap-token-"))
			Expect(s.Namespace).To(Equal("kube-system"))
			Expect(s.Type).To(Equal(corev1.SecretTypeBootstrapToken))
			Expect(s.Labels[LabelDPUName]).To(Equal("dpu-01"))
			Expect(s.Labels[LabelDPUNamespace]).To(Equal("dpf-operator-system"))
			Expect(s.StringData["usage-bootstrap-authentication"]).To(Equal("true"))
			Expect(s.StringData["auth-extra-groups"]).To(Equal(DPUAgentBootstrapGroup))
		})

		It("should reuse existing token when one already exists", func() {
			existingSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bootstrap-token-abc123",
					Namespace: "kube-system",
					Labels: map[string]string{
						LabelDPUName:      "dpu-01",
						LabelDPUNamespace: "dpf-operator-system",
					},
				},
				Type: corev1.SecretTypeBootstrapToken,
				Data: map[string][]byte{
					"token-id":     []byte("abc123"),
					"token-secret": []byte("1234567890abcdef"),
					"expiration":   []byte(time.Now().Add(1 * time.Hour).Format(time.RFC3339)),
				},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existingSecret).Build()

			token, err := CreateDPUAgentBootstrapToken(ctx, fakeClient, dpu)
			Expect(err).NotTo(HaveOccurred())
			Expect(token).To(Equal("abc123.1234567890abcdef"))

			secretList := &corev1.SecretList{}
			Expect(fakeClient.List(ctx, secretList, client.InNamespace("kube-system"))).To(Succeed())
			Expect(secretList.Items).To(HaveLen(1))
		})
	})

	Describe("GenerateBootstrapKubeconfig", func() {
		It("should generate a valid bootstrap kubeconfig", func() {
			data, err := GenerateBootstrapKubeconfig("https://10.0.0.1:6443", "abc123.token", []byte("fake-ca-data"), "")
			Expect(err).NotTo(HaveOccurred())

			tmpKubeconfig, err := os.CreateTemp("", "kubeconfig-test-*")
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.Remove(tmpKubeconfig.Name()) }()
			Expect(os.WriteFile(tmpKubeconfig.Name(), data, 0600)).To(Succeed())

			cfg, err := clientcmd.BuildConfigFromFlags("", tmpKubeconfig.Name())
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Host).To(Equal("https://10.0.0.1:6443"))
			Expect(cfg.BearerToken).To(Equal("abc123.token"))
			Expect(cfg.CAData).To(Equal([]byte("fake-ca-data")))
		})

		It("should include proxy-url when specified", func() {
			proxyURL := "http://[fe80::1%25tmfifo_net0]:11030"
			data, err := GenerateBootstrapKubeconfig("https://kubernetes.default.svc:6443", "abc123.token", []byte("fake-ca-data"), proxyURL)
			Expect(err).NotTo(HaveOccurred())

			tmpKubeconfig, err := os.CreateTemp("", "kubeconfig-test-*")
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.Remove(tmpKubeconfig.Name()) }()
			Expect(os.WriteFile(tmpKubeconfig.Name(), data, 0600)).To(Succeed())

			cfg, err := clientcmd.BuildConfigFromFlags("", tmpKubeconfig.Name())
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Host).To(Equal("https://kubernetes.default.svc:6443"))
			Expect(cfg.Proxy).NotTo(BeNil())
		})
	})

	Describe("GenerateSpiffeKubeconfig", func() {
		It("should generate a kubeconfig with BearerTokenFile", func() {
			tokenPath := filepath.Join(GinkgoT().TempDir(), "token")
			Expect(os.WriteFile(tokenPath, []byte("jwt"), 0600)).To(Succeed())

			data, err := GenerateSpiffeKubeconfig("https://10.0.0.1:6443", tokenPath, []byte("fake-ca-data"), "")
			Expect(err).NotTo(HaveOccurred())

			tmpKubeconfig, err := os.CreateTemp("", "spiffe-kubeconfig-test-*")
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.Remove(tmpKubeconfig.Name()) }()
			Expect(os.WriteFile(tmpKubeconfig.Name(), data, 0600)).To(Succeed())

			cfg, err := clientcmd.BuildConfigFromFlags("", tmpKubeconfig.Name())
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Host).To(Equal("https://10.0.0.1:6443"))
			Expect(cfg.BearerTokenFile).To(Equal(tokenPath))
			Expect(cfg.CAData).To(Equal([]byte("fake-ca-data")))
		})

		It("writes proxy-url into the cluster stanza when specified", func() {
			tokenPath := filepath.Join(GinkgoT().TempDir(), "token")
			Expect(os.WriteFile(tokenPath, []byte("jwt"), 0600)).To(Succeed())

			data, err := GenerateSpiffeKubeconfig("https://10.0.0.1:6443", tokenPath, []byte("fake-ca-data"), "http://proxy.example.com:3128")
			Expect(err).NotTo(HaveOccurred())

			tmpKubeconfig, err := os.CreateTemp("", "spiffe-kubeconfig-test-*")
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.Remove(tmpKubeconfig.Name()) }()
			Expect(os.WriteFile(tmpKubeconfig.Name(), data, 0600)).To(Succeed())

			cfg, err := clientcmd.BuildConfigFromFlags("", tmpKubeconfig.Name())
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Proxy).NotTo(BeNil())

			req, err := http.NewRequest(http.MethodGet, "https://10.0.0.1:6443", nil)
			Expect(err).NotTo(HaveOccurred())
			proxyURL, err := cfg.Proxy(req)
			Expect(err).NotTo(HaveOccurred())
			Expect(proxyURL).NotTo(BeNil())
			Expect(proxyURL.Host).To(Equal("proxy.example.com:3128"))
		})
	})

	Describe("DPUAgentCSRClusterRoleBindingName", func() {
		It("joins the namespace and the DPU name with a dot", func() {
			Expect(DPUAgentCSRClusterRoleBindingName("dpu-01", "dpf-operator-system")).To(Equal("dpu-agent-csr-dpf-operator-system.dpu-01"))
		})

		It("gives distinct names to DPUs whose namespace and name concatenate to the same string", func() {
			Expect(DPUAgentCSRClusterRoleBindingName("c", "a-b")).NotTo(Equal(DPUAgentCSRClusterRoleBindingName("b-c", "a")))
		})
	})

	Describe("CreateDPUAgentServiceAccountToken", func() {
		It("creates the ServiceAccount, the CSR ClusterRoleBinding and returns a token", func() {
			dpu := newTestDPU("dpf-operator-system")
			fakeClient := fullLifetimeTokenClient(scheme, dpu)

			token, err := CreateDPUAgentServiceAccountToken(ctx, fakeClient, dpu)
			Expect(err).NotTo(HaveOccurred())
			Expect(token).To(Equal("fake-token"))

			sa := &corev1.ServiceAccount{}
			Expect(fakeClient.Get(ctx, client.ObjectKey{Namespace: "dpf-operator-system", Name: "da-dpu-01"}, sa)).To(Succeed())
			Expect(sa.Labels).To(HaveKeyWithValue(LabelDPUName, "dpu-01"))
			Expect(sa.Labels).To(HaveKeyWithValue(LabelDPUNamespace, "dpf-operator-system"))
			Expect(sa.OwnerReferences).To(HaveLen(1))
			Expect(sa.OwnerReferences[0].Kind).To(Equal("DPU"))
			Expect(sa.OwnerReferences[0].Name).To(Equal("dpu-01"))

			crb := &rbacv1.ClusterRoleBinding{}
			Expect(fakeClient.Get(ctx, client.ObjectKey{Name: "dpu-agent-csr-dpf-operator-system.dpu-01"}, crb)).To(Succeed())
			Expect(crb.Labels).To(HaveKeyWithValue(LabelDPUName, "dpu-01"))
			Expect(crb.Labels).To(HaveKeyWithValue(LabelDPUNamespace, "dpf-operator-system"))
			Expect(crb.OwnerReferences).To(BeEmpty())
			Expect(crb.Subjects).To(Equal([]rbacv1.Subject{{
				Kind:      rbacv1.ServiceAccountKind,
				Name:      "da-dpu-01",
				Namespace: "dpf-operator-system",
			}}))
			Expect(crb.RoleRef).To(Equal(rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     "ClusterRole",
				Name:     DefaultDPUAgentCSRClusterRole,
			}))
		})

		It("owns the ServiceAccount by the DPUSet when the DPU belongs to one", func() {
			dpuSet := &provisioningv1.DPUSet{ObjectMeta: metav1.ObjectMeta{Name: "dpuset-a", Namespace: "dpf-operator-system", UID: "dpuset-uid"}}
			dpu := newTestDPU("dpf-operator-system")
			dpu.Labels = map[string]string{DPUSetNameLabel: "dpuset-a", DPUSetNamespaceLabel: "dpf-operator-system"}
			fakeClient := fullLifetimeTokenClient(scheme, dpu, dpuSet)

			_, err := CreateDPUAgentServiceAccountToken(ctx, fakeClient, dpu)
			Expect(err).NotTo(HaveOccurred())

			sa := &corev1.ServiceAccount{}
			Expect(fakeClient.Get(ctx, client.ObjectKey{Namespace: "dpf-operator-system", Name: "da-dpu-01"}, sa)).To(Succeed())
			Expect(sa.OwnerReferences).To(HaveLen(1))
			Expect(sa.OwnerReferences[0].Kind).To(Equal("DPUSet"))
			Expect(sa.OwnerReferences[0].Name).To(Equal("dpuset-a"))
		})

		It("is idempotent and mints a token on every call", func() {
			dpu := newTestDPU("dpf-operator-system")
			fakeClient := fullLifetimeTokenClient(scheme, dpu)

			_, err := CreateDPUAgentServiceAccountToken(ctx, fakeClient, dpu)
			Expect(err).NotTo(HaveOccurred())
			token, err := CreateDPUAgentServiceAccountToken(ctx, fakeClient, dpu)
			Expect(err).NotTo(HaveOccurred())
			Expect(token).To(Equal("fake-token"))
		})

		It("requests a token that expires after the bootstrap token lifetime", func() {
			dpu := newTestDPU("dpf-operator-system")
			var gotExpiration *int64
			var gotAudiences []string
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceCreate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
						if tr, ok := subResource.(*authenticationv1.TokenRequest); ok && subResourceName == "token" {
							gotExpiration = tr.Spec.ExpirationSeconds
							gotAudiences = tr.Spec.Audiences
						}
						return stampTokenLifetime(AgentBootstrapTokenExpiration)(ctx, c, subResourceName, obj, subResource, opts...)
					},
				}).Build()

			_, err := CreateDPUAgentServiceAccountToken(ctx, fakeClient, dpu)
			Expect(err).NotTo(HaveOccurred())
			Expect(gotExpiration).To(HaveValue(Equal(int64(14400))))
			Expect(gotAudiences).To(BeEmpty())
		})

		It("refuses a token response with no expiration", func() {
			dpu := newTestDPU("dpf-operator-system")
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceCreate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
						err := c.SubResource(subResourceName).Create(ctx, obj, subResource, opts...)
						if tr, ok := subResource.(*authenticationv1.TokenRequest); ok && subResourceName == "token" {
							tr.Status.ExpirationTimestamp = metav1.Time{}
						}
						return err
					},
				}).Build()

			_, err := CreateDPUAgentServiceAccountToken(ctx, fakeClient, dpu)
			Expect(err).To(MatchError(ContainSubstring("response has no expiration")))
			expectNoCSRClusterRoleBinding(fakeClient, "dpu-01", "dpf-operator-system")
		})

		It("refuses a token the API server issued for less than the requested lifetime", func() {
			dpu := newTestDPU("dpf-operator-system")
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu).
				WithInterceptorFuncs(interceptor.Funcs{SubResourceCreate: stampTokenLifetime(time.Minute)}).Build()

			_, err := CreateDPUAgentServiceAccountToken(ctx, fakeClient, dpu)
			Expect(err).To(MatchError(ContainSubstring("shorter than the requested")))
			expectNoCSRClusterRoleBinding(fakeClient, "dpu-01", "dpf-operator-system")
		})

		It("patches an existing ServiceAccount and ClusterRoleBinding instead of updating them", func() {
			dpu := newTestDPU("dpf-operator-system")
			existingSA := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
				Name:      "da-dpu-01",
				Namespace: "dpf-operator-system",
				Labels:    map[string]string{"unrelated": "kept"},
			}}
			existingCRB := &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "dpu-agent-csr-dpf-operator-system.dpu-01",
					Labels:            map[string]string{"unrelated": "kept"},
					CreationTimestamp: metav1.Now(),
				},
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "ClusterRole",
					Name:     DefaultDPUAgentCSRClusterRole,
				},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu, existingSA, existingCRB).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourceCreate: stampTokenLifetime(AgentBootstrapTokenExpiration),
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						return fmt.Errorf("unexpected full update of %T %s", obj, obj.GetName())
					},
				}).Build()

			token, err := CreateDPUAgentServiceAccountToken(ctx, fakeClient, dpu)
			Expect(err).NotTo(HaveOccurred())
			Expect(token).To(Equal("fake-token"))

			sa := &corev1.ServiceAccount{}
			Expect(fakeClient.Get(ctx, client.ObjectKey{Namespace: "dpf-operator-system", Name: "da-dpu-01"}, sa)).To(Succeed())
			Expect(sa.Labels).To(HaveKeyWithValue("unrelated", "kept"))
			Expect(sa.Labels).To(HaveKeyWithValue(LabelDPUName, "dpu-01"))

			crb := &rbacv1.ClusterRoleBinding{}
			Expect(fakeClient.Get(ctx, client.ObjectKey{Name: "dpu-agent-csr-dpf-operator-system.dpu-01"}, crb)).To(Succeed())
			Expect(crb.Labels).To(HaveKeyWithValue("unrelated", "kept"))
			Expect(crb.Subjects).To(HaveLen(1))
			Expect(crb.RoleRef.Name).To(Equal(DefaultDPUAgentCSRClusterRole))
		})

		It("recreates an existing ClusterRoleBinding whose roleRef points at another role", func() {
			dpu := newTestDPU("dpf-operator-system")
			staleCRB := &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "dpu-agent-csr-dpf-operator-system.dpu-01",
					CreationTimestamp: metav1.Now(),
				},
				RoleRef: rbacv1.RoleRef{
					APIGroup: rbacv1.GroupName,
					Kind:     "ClusterRole",
					Name:     "some-other-role",
				},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu, staleCRB).
				WithInterceptorFuncs(interceptor.Funcs{SubResourceCreate: stampTokenLifetime(AgentBootstrapTokenExpiration)}).Build()

			token, err := CreateDPUAgentServiceAccountToken(ctx, fakeClient, dpu)
			Expect(err).NotTo(HaveOccurred())
			Expect(token).To(Equal("fake-token"))

			crb := &rbacv1.ClusterRoleBinding{}
			Expect(fakeClient.Get(ctx, client.ObjectKey{Name: "dpu-agent-csr-dpf-operator-system.dpu-01"}, crb)).To(Succeed())
			Expect(crb.RoleRef.Name).To(Equal(DefaultDPUAgentCSRClusterRole))
			Expect(crb.Subjects).To(HaveLen(1))
		})

		It("creates the ServiceAccount in the DPU namespace", func() {
			dpu := newTestDPU("other-namespace")
			Expect(dpu.Namespace).NotTo(Equal(hostutil.DPFNamespace))
			fakeClient := fullLifetimeTokenClient(scheme, dpu)

			token, err := CreateDPUAgentServiceAccountToken(ctx, fakeClient, dpu)
			Expect(err).NotTo(HaveOccurred())
			Expect(token).To(Equal("fake-token"))

			sa := &corev1.ServiceAccount{}
			Expect(fakeClient.Get(ctx, client.ObjectKey{Namespace: "other-namespace", Name: "da-dpu-01"}, sa)).To(Succeed())
			crb := &rbacv1.ClusterRoleBinding{}
			Expect(fakeClient.Get(ctx, client.ObjectKey{Name: DPUAgentCSRClusterRoleBindingName("dpu-01", "other-namespace")}, crb)).To(Succeed())
			Expect(crb.Subjects[0].Namespace).To(Equal("other-namespace"))
		})
	})

	Describe("DeleteDPUAgentBootstrapCredentials", func() {
		It("deletes the DPU's bootstrap tokens, ServiceAccount and CSR ClusterRoleBinding", func() {
			matchingSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bootstrap-token-abc123",
					Namespace: "kube-system",
					Labels: map[string]string{
						LabelDPUName:      "dpu-01",
						LabelDPUNamespace: "dpf-operator-system",
					},
				},
				Type: corev1.SecretTypeBootstrapToken,
			}
			otherSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bootstrap-token-xyz789",
					Namespace: "kube-system",
					Labels: map[string]string{
						LabelDPUName:      "dpu-02",
						LabelDPUNamespace: "dpf-operator-system",
					},
				},
				Type: corev1.SecretTypeBootstrapToken,
			}
			sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "da-dpu-01", Namespace: "dpf-operator-system"}}
			otherSA := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "da-dpu-02", Namespace: "dpf-operator-system"}}
			crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "dpu-agent-csr-dpf-operator-system.dpu-01"}}
			otherCRB := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "dpu-agent-csr-dpf-operator-system.dpu-02"}}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(matchingSecret, otherSecret, sa, otherSA, crb, otherCRB).Build()

			Expect(DeleteDPUAgentBootstrapCredentials(ctx, fakeClient, "dpu-01", "dpf-operator-system")).To(Succeed())

			secretList := &corev1.SecretList{}
			Expect(fakeClient.List(ctx, secretList, client.InNamespace("kube-system"))).To(Succeed())
			Expect(secretList.Items).To(HaveLen(1))
			Expect(secretList.Items[0].Name).To(Equal("bootstrap-token-xyz789"))

			err := fakeClient.Get(ctx, client.ObjectKeyFromObject(sa), &corev1.ServiceAccount{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(otherSA), &corev1.ServiceAccount{})).To(Succeed())

			err = fakeClient.Get(ctx, client.ObjectKeyFromObject(crb), &rbacv1.ClusterRoleBinding{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(otherCRB), &rbacv1.ClusterRoleBinding{})).To(Succeed())
		})

		It("succeeds when none of the credentials exist", func() {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

			Expect(DeleteDPUAgentBootstrapCredentials(ctx, fakeClient, "dpu-01", "dpf-operator-system")).To(Succeed())
		})

		It("deletes the Secret, ServiceAccount and ClusterRoleBinding for a DPU outside the DPF namespace", func() {
			const otherNamespace = "other-namespace"
			Expect(otherNamespace).NotTo(Equal(hostutil.DPFNamespace))

			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bootstrap-token-other",
					Namespace: "kube-system",
					Labels: map[string]string{
						LabelDPUName:      "dpu-01",
						LabelDPUNamespace: otherNamespace,
					},
				},
				Type: corev1.SecretTypeBootstrapToken,
			}
			sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "da-dpu-01", Namespace: otherNamespace}}
			crb := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "dpu-agent-csr-other-namespace.dpu-01"}}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret, sa, crb).Build()

			Expect(DeleteDPUAgentBootstrapCredentials(ctx, fakeClient, "dpu-01", otherNamespace)).To(Succeed())

			secretList := &corev1.SecretList{}
			Expect(fakeClient.List(ctx, secretList, client.InNamespace("kube-system"))).To(Succeed())
			Expect(secretList.Items).To(BeEmpty())

			err := fakeClient.Get(ctx, client.ObjectKeyFromObject(crb), &rbacv1.ClusterRoleBinding{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
			err = fakeClient.Get(ctx, client.ObjectKeyFromObject(sa), &corev1.ServiceAccount{})
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})
	})

	Describe("ResolveAPIServerAddress", func() {
		const testVIP = "10.0.0.1"

		It("zero trust requires VIP and Port", func() {
			_, _, err := ResolveAPIServerAddress(nil, true)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("KubernetesAPIServerVIP"))
		})

		It("zero trust returns address without proxy", func() {
			vip := testVIP
			port := 6443
			overrides := &operatorv1.Overrides{
				KubernetesAPIServerVIP:  &vip,
				KubernetesAPIServerPort: &port,
			}
			addr, proxyURL, err := ResolveAPIServerAddress(overrides, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(addr).To(Equal("https://10.0.0.1:6443"))
			Expect(proxyURL).To(BeEmpty())
		})

		It("zero trust writes an IPv6 VIP in brackets", func() {
			vip := "fd00:10:110::10"
			port := 6443
			overrides := &operatorv1.Overrides{
				KubernetesAPIServerVIP:  &vip,
				KubernetesAPIServerPort: &port,
			}
			addr, proxyURL, err := ResolveAPIServerAddress(overrides, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(addr).To(Equal("https://[fd00:10:110::10]:6443"))
			Expect(proxyURL).To(BeEmpty())
		})

		It("zero trust keeps a DNS name VIP as given", func() {
			vip := "api.example.com"
			port := 6443
			overrides := &operatorv1.Overrides{
				KubernetesAPIServerVIP:  &vip,
				KubernetesAPIServerPort: &port,
			}
			addr, _, err := ResolveAPIServerAddress(overrides, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(addr).To(Equal("https://api.example.com:6443"))
		})

		It("zero trust rejects a VIP that can't be a URL host", func() {
			vip := "fe80::1%eth0"
			port := 6443
			overrides := &operatorv1.Overrides{
				KubernetesAPIServerVIP:  &vip,
				KubernetesAPIServerPort: &port,
			}
			_, _, err := ResolveAPIServerAddress(overrides, true)
			Expect(err).To(HaveOccurred())
		})

		It("trusted host with VIP and Port configured", func() {
			vip := testVIP
			port := 6443
			overrides := &operatorv1.Overrides{
				KubernetesAPIServerVIP:  &vip,
				KubernetesAPIServerPort: &port,
			}
			addr, proxyURL, err := ResolveAPIServerAddress(overrides, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(addr).To(Equal("https://10.0.0.1:6443"))
			Expect(proxyURL).To(Equal("http://[fe80::1%25tmfifo_net0]:11030"))
		})

		It("trusted host with only VIP configured uses KUBERNETES_SERVICE_PORT", func() {
			GinkgoT().Setenv("KUBERNETES_SERVICE_PORT", "6443")
			vip := testVIP
			overrides := &operatorv1.Overrides{
				KubernetesAPIServerVIP: &vip,
			}
			addr, proxyURL, err := ResolveAPIServerAddress(overrides, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(addr).To(Equal("https://10.0.0.1:6443"))
			Expect(proxyURL).To(Equal("http://[fe80::1%25tmfifo_net0]:11030"))
		})

		It("trusted host with only Port configured uses kubernetes.default.svc", func() {
			port := 6443
			overrides := &operatorv1.Overrides{
				KubernetesAPIServerPort: &port,
			}
			addr, proxyURL, err := ResolveAPIServerAddress(overrides, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(addr).To(Equal("https://kubernetes.default.svc:6443"))
			Expect(proxyURL).To(Equal("http://[fe80::1%25tmfifo_net0]:11030"))
		})

		It("trusted host with no overrides uses defaults", func() {
			GinkgoT().Setenv("KUBERNETES_SERVICE_PORT", "443")
			addr, proxyURL, err := ResolveAPIServerAddress(nil, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(addr).To(Equal("https://kubernetes.default.svc:443"))
			Expect(proxyURL).To(Equal("http://[fe80::1%25tmfifo_net0]:11030"))
		})

		It("trusted host with no port anywhere falls back to 443", func() {
			GinkgoT().Setenv("KUBERNETES_SERVICE_PORT", "")
			addr, proxyURL, err := ResolveAPIServerAddress(nil, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(addr).To(Equal("https://kubernetes.default.svc:443"))
			Expect(proxyURL).To(Equal("http://[fe80::1%25tmfifo_net0]:11030"))
		})
	})

})
