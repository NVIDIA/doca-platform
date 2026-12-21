/*
Copyright 2024 NVIDIA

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

package controllers

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"testing"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"
	"github.com/nvidia/doca-platform/pkg/dpucluster"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var testKubeconfig = `apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: %s
    server: %s
  name: %s
contexts:
- context:
    cluster: %s
    namespace: default
    user: %s
  name: %s
current-context: %s
kind: Config
users:
- name: %s
  user:
    token: %s
`

var _ = Describe("DPUServiceCredentialRequest Controller", func() {
	Context("When reconciling a resource", func() {
		var (
			testNS      *corev1.Namespace
			testDPU1NS  *corev1.Namespace
			testDPU2NS  *corev1.Namespace
			testDPU3NS  *corev1.Namespace
			cleanupObjs []client.Object
			name        string
		)
		BeforeEach(func() {
			By("creating the namespaces")
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
			testDPU1NS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "dpu-dsr-"}}
			testDPU2NS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "dpu-dsr-"}}
			testDPU3NS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "dpu-dsr-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			Expect(testClient.Create(ctx, testDPU1NS)).To(Succeed())
			Expect(testClient.Create(ctx, testDPU2NS)).To(Succeed())
			Expect(testClient.Create(ctx, testDPU3NS)).To(Succeed())

			clusters := []provisioningv1.DPUCluster{
				testutils.GetTestStaticDPUCluster(testNS.Name, testDPU1NS.Name),
				testutils.GetTestStaticDPUCluster(testNS.Name, testDPU2NS.Name),
				testutils.GetTestStaticDPUCluster(testNS.Name, testDPU3NS.Name),
			}
			for i := range clusters {
				kamajiSecret, err := testutils.GetFakeKamajiClusterSecretFromEnvtest(clusters[i], cfg)
				Expect(err).NotTo(HaveOccurred())
				Expect(testClient.Create(ctx, kamajiSecret)).To(Succeed())
				cleanupObjs = append(cleanupObjs, kamajiSecret)
			}

			// Create the DPUCluster objects.
			for _, cl := range clusters {
				Expect(testClient.Create(ctx, &cl)).To(Succeed())
				cleanupObjs = append(cleanupObjs, &cl)
			}

			// Generate a random name for testing
			name = fmt.Sprintf("test-service-account-%s", utilrand.String(10))
		})
		AfterEach(func() {
			By("Cleanup the Namespace and Secrets")
			Expect(testutils.CleanupAndWait(ctx, testClient, cleanupObjs...)).To(Succeed())
			Expect(testClient.Delete(ctx, testNS)).To(Succeed())
			Expect(testClient.Delete(ctx, testDPU1NS)).To(Succeed())
			Expect(testClient.Delete(ctx, testDPU2NS)).To(Succeed())
			Expect(testClient.Delete(ctx, testDPU3NS)).To(Succeed())
		})

		It("should successfully reconcile the DPUServiceCredentialRequest on a DPUCluster", func() {
			dsr := getMinimalDPUServiceCredentialRequest(name, testNS.Name, dpuservicev1.SecretTypeKubeconfig, &dpuservicev1.NamespacedName{Name: testDPU1NS.Name, Namespace: &testNS.Name})

			By("Creating the DPUServiceCredentialRequest")
			Expect(testClient.Create(ctx, dsr)).To(Succeed())

			Eventually(func(g Gomega) {
				assertDPUServiceCredentialRequest(g, testClient, dsr)
			}).WithTimeout(30 * time.Second).Should(BeNil())

			Eventually(func(g Gomega) {
				assertDPUServiceCredentialRequestCondition(g, testClient, dsr)
			}).WithTimeout(30 * time.Second).Should(BeNil())

			By("Verifying the DPUServiceCredentialRequest has created the Secret")
			assertDPUServiceCredentialRequestSecret(testClient, dsr, testDPU1NS.Name)
		})

		It("should successfully reconcile the DPUServiceCredentialRequest with maximum length name on a DPUCluster", func() {
			dsr := getMinimalDPUServiceCredentialRequest(name, testNS.Name, dpuservicev1.SecretTypeKubeconfig, &dpuservicev1.NamespacedName{Name: testDPU1NS.Name, Namespace: &testNS.Name})
			dsr.Name = utilrand.String(63)

			By("Creating the DPUServiceCredentialRequest")
			Expect(testClient.Create(ctx, dsr)).To(Succeed())

			Eventually(func(g Gomega) {
				assertDPUServiceCredentialRequest(g, testClient, dsr)
			}).WithTimeout(30 * time.Second).Should(BeNil())

			Eventually(func(g Gomega) {
				assertDPUServiceCredentialRequestCondition(g, testClient, dsr)
			}).WithTimeout(30 * time.Second).Should(BeNil())

			By("Verifying the DPUServiceCredentialRequest has created the Secret")
			assertDPUServiceCredentialRequestSecret(testClient, dsr, testDPU1NS.Name)
		})

		It("should successfully reconcile the DPUServiceCredentialRequest on a Host", func() {
			dsr := getMinimalDPUServiceCredentialRequest(name, testNS.Name, dpuservicev1.SecretTypeKubeconfig, nil)

			By("Creating the DPUServiceCredentialRequest")
			Expect(testClient.Create(ctx, dsr)).To(Succeed())

			By("Reconciling the created resource")
			Eventually(func(g Gomega) {
				assertDPUServiceCredentialRequest(g, testClient, dsr)
			}).WithTimeout(30 * time.Second).Should(BeNil())

			Eventually(func(g Gomega) {
				assertDPUServiceCredentialRequestCondition(g, testClient, dsr)
			}).WithTimeout(30 * time.Second).Should(BeNil())
		})

		It("should successfully reconcile the DPUServiceCredentialRequest on a DPUCluster with TokenFile type", func() {
			dsr := getMinimalDPUServiceCredentialRequest(name, testNS.Name, dpuservicev1.SecretTypeTokenFile, &dpuservicev1.NamespacedName{Name: testDPU1NS.Name, Namespace: &testNS.Name})

			By("Creating the DPUServiceCredentialRequest")
			Expect(testClient.Create(ctx, dsr)).To(Succeed())

			Eventually(func(g Gomega) {
				assertDPUServiceCredentialRequest(g, testClient, dsr)
			}).WithTimeout(30 * time.Second).Should(BeNil())

			Eventually(func(g Gomega) {
				assertDPUServiceCredentialRequestCondition(g, testClient, dsr)
			}).WithTimeout(30 * time.Second).Should(BeNil())

			By("Verifying the DPUServiceCredentialRequest has created the Secret")
			assertDPUServiceCredentialRequestSecret(testClient, dsr, testDPU1NS.Name)
		})

		It("should successfully delete the DPUServiceCredentialRequest", func() {
			dsr := getMinimalDPUServiceCredentialRequest(name, testNS.Name, dpuservicev1.SecretTypeKubeconfig, &dpuservicev1.NamespacedName{Name: testDPU2NS.Name, Namespace: &testNS.Name})

			By("Creating DPUServiceCredentialRequest")
			Expect(testClient.Create(ctx, dsr)).To(Succeed())

			By("Reconciling the created resource")
			Eventually(func(g Gomega) {
				assertDPUServiceCredentialRequest(g, testClient, dsr)
			}).WithTimeout(30 * time.Second).Should(BeNil())

			By("Deleting the DPUServiceCredentialRequest")
			Expect(testClient.Delete(ctx, dsr)).NotTo(HaveOccurred())

			By("Verifying the DPUServiceCredentialRequest is deleted")
			Eventually(func(g Gomega) {
				err := testClient.Get(ctx, client.ObjectKeyFromObject(dsr), dsr)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}).WithTimeout(30 * time.Second).Should(Succeed())
		})

		It("should successfully delete the DPUServiceCredentialRequest for deleted DPUCluster", func() {
			dsr := getMinimalDPUServiceCredentialRequest(name, testNS.Name, dpuservicev1.SecretTypeKubeconfig, &dpuservicev1.NamespacedName{Name: testDPU2NS.Name, Namespace: &testNS.Name})

			By("Creating DPUServiceCredentialRequest")
			Expect(testClient.Create(ctx, dsr)).To(Succeed())

			By("Reconciling the created resource")
			Eventually(func(g Gomega) {
				assertDPUServiceCredentialRequest(g, testClient, dsr)
			}).WithTimeout(30 * time.Second).Should(BeNil())

			By("Deleting the DPUCluster")
			Expect(testClient.Delete(ctx, testDPU2NS)).NotTo(HaveOccurred())

			By("Deleting the DPUServiceCredentialRequest")
			Expect(testClient.Delete(ctx, dsr)).NotTo(HaveOccurred())

			By("Verifying the DPUServiceCredentialRequest is deleted")
			Eventually(func(g Gomega) {
				err := testClient.Get(ctx, client.ObjectKeyFromObject(dsr), dsr)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}).WithTimeout(30 * time.Second).Should(Succeed())
		})

		It("should successfully update expired or soon expiring token for the DPUServiceCredentialRequest", func() {
			dsr := getMinimalDPUServiceCredentialRequest(name, testNS.Name, dpuservicev1.SecretTypeKubeconfig, &dpuservicev1.NamespacedName{Name: testDPU1NS.Name, Namespace: &testNS.Name})

			// Set status with expiry in 5 minutes
			dsr.Status = dpuservicev1.DPUServiceCredentialRequestStatus{
				ServiceAccount:      ptr.To("default/test-service-account"),
				ExpirationTimestamp: &metav1.Time{Time: time.Now().Add(5 * time.Minute)},
				TargetCluster:       ptr.To(testDPU1NS.Name),
			}

			By("Creating the DPUServiceCredentialRequest")
			Expect(testClient.Create(ctx, dsr)).To(Succeed())

			Eventually(func(g Gomega) {
				assertDPUServiceCredentialRequest(g, testClient, dsr)
			}).WithTimeout(30 * time.Second).Should(BeNil())

			Eventually(func(g Gomega) {
				assertDPUServiceCredentialRequestCondition(g, testClient, dsr)
			}).WithTimeout(30 * time.Second).Should(BeNil())
		})

		It("should fail to reconcile when ServiceAccount already exists in target cluster", func() {
			dsr := getMinimalDPUServiceCredentialRequest(name, testNS.Name, dpuservicev1.SecretTypeKubeconfig, &dpuservicev1.NamespacedName{Name: testDPU1NS.Name, Namespace: &testNS.Name})

			// Get the target cluster client to create a ServiceAccount in advance
			dpc := &provisioningv1.DPUCluster{}
			err := testClient.Get(ctx, types.NamespacedName{Name: testDPU1NS.Name, Namespace: testNS.Name}, dpc)
			Expect(err).NotTo(HaveOccurred())

			targetClient, err := dpucluster.NewConfig(testClient, dpc).Client(ctx)
			Expect(err).NotTo(HaveOccurred())

			By("Creating a ServiceAccount in the target cluster with the same name")
			existingSA := &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{
					Name:      dsr.Spec.ServiceAccount.Name,
					Namespace: *dsr.Spec.ServiceAccount.Namespace,
				},
			}
			Expect(targetClient.Create(ctx, existingSA)).To(Succeed())
			// The reconcile under test may delete this ServiceAccount, so tolerate
			// NotFound during cleanup instead of failing the spec.
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(targetClient.Delete(ctx, existingSA))).To(Succeed())
			})

			By("Creating the DPUServiceCredentialRequest")
			Expect(testClient.Create(ctx, dsr)).To(Succeed())

			By("Verifying the DPUServiceCredentialRequest fails with ServiceAccount already exists error")
			Eventually(func(g Gomega) {
				gotDsr := &dpuservicev1.DPUServiceCredentialRequest{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dsr), gotDsr)).To(Succeed())
				g.Expect(gotDsr.Status.Conditions).NotTo(BeEmpty())

				// Check for the ServiceAccountReconciled condition with error
				foundCondition := false
				for _, cond := range gotDsr.Status.Conditions {
					if cond.Type == string(dpuservicev1.ConditionServiceAccountReconciled) {
						foundCondition = true
						g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
						g.Expect(cond.Message).To(ContainSubstring("service account"))
						g.Expect(cond.Message).To(ContainSubstring("is already in use"))
						break
					}
				}
				g.Expect(foundCondition).To(BeTrue(), "ServiceAccountReconciled condition not found")
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Cleaning up the ServiceAccount in the target cluster")
			Expect(targetClient.Delete(ctx, existingSA)).To(Succeed())
		})

		It("should fail to reconcile when Secret already exists", func() {
			dsr := getMinimalDPUServiceCredentialRequest(name, testNS.Name, dpuservicev1.SecretTypeKubeconfig, &dpuservicev1.NamespacedName{Name: testDPU1NS.Name, Namespace: &testNS.Name})

			By("Creating a Secret with the same name")
			existingSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      dsr.Spec.Secret.Name,
					Namespace: *dsr.Spec.Secret.Namespace,
				},
				Type: corev1.SecretTypeOpaque,
			}
			Expect(testClient.Create(ctx, existingSecret)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, existingSecret)

			By("Creating the DPUServiceCredentialRequest")
			Expect(testClient.Create(ctx, dsr)).To(Succeed())

			By("Verifying the DPUServiceCredentialRequest fails with Secret already exists error")
			Eventually(func(g Gomega) {
				gotDsr := &dpuservicev1.DPUServiceCredentialRequest{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dsr), gotDsr)).To(Succeed())
				g.Expect(gotDsr.Status.Conditions).NotTo(BeEmpty())

				// Check for the SecretReconciled condition with error
				foundCondition := false
				for _, cond := range gotDsr.Status.Conditions {
					if cond.Type == string(dpuservicev1.ConditionSecretReconciled) {
						foundCondition = true
						g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
						g.Expect(cond.Message).To(ContainSubstring("secret"))
						g.Expect(cond.Message).To(ContainSubstring("is already in use"))
						break
					}
				}
				g.Expect(foundCondition).To(BeTrue(), "SecretReconciled condition not found")
			}).WithTimeout(30 * time.Second).Should(Succeed())
		})
	})
})

var _ = Describe("targetClusterUIDChanged", func() {
	It("returns false when status UID is unset", func() {
		Expect(targetClusterUIDChanged(nil, types.UID("abc"))).To(BeFalse())
	})

	It("returns false when current UID is empty", func() {
		Expect(targetClusterUIDChanged(ptr.To("abc"), "")).To(BeFalse())
	})

	It("returns false when UIDs match", func() {
		Expect(targetClusterUIDChanged(ptr.To("abc"), types.UID("abc"))).To(BeFalse())
	})

	It("returns true when UIDs differ", func() {
		Expect(targetClusterUIDChanged(ptr.To("old"), types.UID("new"))).To(BeTrue())
	})
})

var _ = Describe("targetClusterChanged", func() {
	clusterA := &dpuservicev1.NamespacedName{Name: "cluster-a", Namespace: ptr.To("ns")}

	It("returns true when target cluster name diverges", func() {
		obj := &dpuservicev1.DPUServiceCredentialRequest{
			Spec: dpuservicev1.DPUServiceCredentialRequestSpec{
				TargetCluster: &dpuservicev1.NamespacedName{Name: "cluster-b", Namespace: ptr.To("ns")},
			},
			Status: dpuservicev1.DPUServiceCredentialRequestStatus{
				TargetCluster: ptr.To(clusterA.String()),
			},
		}
		Expect(targetClusterChanged(obj, types.UID("uid"))).To(BeTrue())
	})

	It("returns true when target cluster UID diverges with the same name", func() {
		obj := &dpuservicev1.DPUServiceCredentialRequest{
			Spec: dpuservicev1.DPUServiceCredentialRequestSpec{
				TargetCluster: clusterA,
			},
			Status: dpuservicev1.DPUServiceCredentialRequestStatus{
				TargetCluster:    ptr.To(clusterA.String()),
				TargetClusterUID: ptr.To("old-uid"),
			},
		}
		Expect(targetClusterChanged(obj, types.UID("new-uid"))).To(BeTrue())
	})

	It("returns false when name and UID match", func() {
		obj := &dpuservicev1.DPUServiceCredentialRequest{
			Spec: dpuservicev1.DPUServiceCredentialRequestSpec{
				TargetCluster: clusterA,
			},
			Status: dpuservicev1.DPUServiceCredentialRequestStatus{
				TargetCluster:    ptr.To(clusterA.String()),
				TargetClusterUID: ptr.To("same-uid"),
			},
		}
		Expect(targetClusterChanged(obj, types.UID("same-uid"))).To(BeFalse())
	})
})

var _ = Describe("DPUServiceCredentialRequest DPUCluster lifecycle", func() {
	Context("When the target DPUCluster changes", func() {
		var (
			testNS      *corev1.Namespace
			clusterNS   *corev1.Namespace
			cleanupObjs []client.Object
			name        string
			dpuCluster  provisioningv1.DPUCluster
		)

		BeforeEach(func() {
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
			clusterNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "dpu-dsr-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			Expect(testClient.Create(ctx, clusterNS)).To(Succeed())

			dpuCluster = testutils.GetTestStaticDPUCluster(testNS.Name, clusterNS.Name)
			kamajiSecret, err := testutils.GetFakeKamajiClusterSecretFromEnvtest(dpuCluster, cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(testClient.Create(ctx, kamajiSecret)).To(Succeed())
			cleanupObjs = append(cleanupObjs, kamajiSecret)

			Expect(testClient.Create(ctx, &dpuCluster)).To(Succeed())
			cleanupObjs = append(cleanupObjs, &dpuCluster)

			name = "cluster-lifecycle-" + clusterNS.Name
		})

		AfterEach(func() {
			Expect(testutils.CleanupAndWait(ctx, testClient, cleanupObjs...)).To(Succeed())
			Expect(testClient.Delete(ctx, testNS)).To(Succeed())
			Expect(testClient.Delete(ctx, clusterNS)).To(Succeed())
		})

		It("should cleanup credentials when the DPUCluster is deleted and reissue them on recreate", func() {
			dsr := getMinimalDPUServiceCredentialRequest(name, testNS.Name, dpuservicev1.SecretTypeKubeconfig, &dpuservicev1.NamespacedName{Name: clusterNS.Name, Namespace: &testNS.Name})
			Expect(testClient.Create(ctx, dsr)).To(Succeed())

			var previousUID string
			Eventually(func(g Gomega) {
				assertDPUServiceCredentialRequestCondition(g, testClient, dsr)
				gotDsr := &dpuservicev1.DPUServiceCredentialRequest{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dsr), gotDsr)).To(Succeed())
				g.Expect(gotDsr.Status.TargetClusterUID).NotTo(BeNil())
				previousUID = *gotDsr.Status.TargetClusterUID
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Deleting the DPUCluster")
			Expect(testClient.Delete(ctx, &dpuCluster)).To(Succeed())

			Eventually(func(g Gomega) {
				gotDsr := &dpuservicev1.DPUServiceCredentialRequest{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dsr), gotDsr)).To(Succeed())
				g.Expect(gotDsr.Status.ExpirationTimestamp).To(BeNil())
				g.Expect(gotDsr.Status.TargetClusterUID).To(BeNil())
				g.Expect(gotDsr.Status.Secret).To(BeNil())

				err := testClient.Get(ctx, types.NamespacedName{Name: dsr.Spec.Secret.Name, Namespace: dsr.Spec.Secret.GetNamespace()}, &corev1.Secret{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())

				err = testClient.Get(ctx, client.ObjectKeyFromObject(&dpuCluster), &provisioningv1.DPUCluster{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Recreating the DPUCluster")
			recreatedCluster := testutils.GetTestStaticDPUCluster(testNS.Name, clusterNS.Name)
			Expect(testClient.Create(ctx, &recreatedCluster)).To(Succeed())
			cleanupObjs = append(cleanupObjs, &recreatedCluster)

			Eventually(func(g Gomega) {
				assertDPUServiceCredentialRequestCondition(g, testClient, dsr)
				gotDsr := &dpuservicev1.DPUServiceCredentialRequest{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dsr), gotDsr)).To(Succeed())
				g.Expect(gotDsr.Status.TargetClusterUID).NotTo(BeNil())
				g.Expect(*gotDsr.Status.TargetClusterUID).NotTo(Equal(previousUID))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			assertDPUServiceCredentialRequestSecret(testClient, dsr, clusterNS.Name)
		})
	})
})

func assertDPUServiceCredentialRequest(g Gomega, testClient client.Client, dsr *dpuservicev1.DPUServiceCredentialRequest) {
	gotDsr := &dpuservicev1.DPUServiceCredentialRequest{}
	g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dsr), gotDsr)).To(Succeed())
	g.Expect(gotDsr.Finalizers).To(ConsistOf([]string{dpuservicev1.DPUServiceCredentialRequestFinalizer}))
	g.Expect(gotDsr.Status.ServiceAccount).NotTo(BeNil())
	g.Expect(*gotDsr.Status.ServiceAccount).To(Equal(dsr.Spec.ServiceAccount.String()))
	g.Expect(gotDsr.Status.ExpirationTimestamp.Time).To(BeTemporally("~", time.Now().Add(time.Hour), time.Minute))
	g.Expect(gotDsr.Status.IssuedAt).NotTo(BeNil())
}

func assertDPUServiceCredentialRequestSecret(testClient client.Client, dsr *dpuservicev1.DPUServiceCredentialRequest, clusterName string) {
	secret := &corev1.Secret{}
	err := testClient.Get(ctx, types.NamespacedName{Name: dsr.Spec.Secret.Name, Namespace: *dsr.Spec.Secret.Namespace}, secret)
	Expect(err).NotTo(HaveOccurred())
	Expect(secret.Data).NotTo(BeEmpty())
	base64EncodeCA := base64.StdEncoding.EncodeToString(cfg.CAData)
	if dsr.Spec.Type == dpuservicev1.SecretTypeKubeconfig {
		Expect(secret.Data).To(HaveKey("kubeconfig"))
		Expect(secret.Data["kubeconfig"]).NotTo(BeEmpty())
		config, err := clientcmd.Load(secret.Data["kubeconfig"])
		Expect(err).NotTo(HaveOccurred())
		saName := dsr.Spec.ServiceAccount.Name
		token := config.AuthInfos[saName].Token
		Expect(string(secret.Data["kubeconfig"])).To(BeComparableTo(fmt.Sprintf(testKubeconfig, base64EncodeCA, cfg.Host, clusterName, clusterName, saName, saName, saName, saName, token)))
	} else {
		Expect(secret.Data).To(HaveKey("KUBERNETES_SERVICE_HOST"))
		Expect(secret.Data).To(HaveKey("KUBERNETES_SERVICE_PORT"))
		Expect(secret.Data).To(HaveKey("KUBERNETES_CA_DATA"))
		Expect(secret.Data).To(HaveKey("TOKEN_FILE"))
		Expect(secret.Data["TOKEN_FILE"]).NotTo(BeEmpty())
		u, err := url.Parse(cfg.Host)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(secret.Data["KUBERNETES_SERVICE_HOST"])).To(Equal(u.Hostname()))
		Expect(string(secret.Data["KUBERNETES_SERVICE_PORT"])).To(Equal(u.Port()))
		Expect(string(secret.Data["KUBERNETES_CA_DATA"])).To(Equal(string(cfg.CAData)))
	}
}

func assertDPUServiceCredentialRequestCondition(g Gomega, testClient client.Client, dsr *dpuservicev1.DPUServiceCredentialRequest) {
	gotDsr := &dpuservicev1.DPUServiceCredentialRequest{}
	g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dsr), gotDsr)).To(Succeed())
	g.Expect(gotDsr.Status.Conditions).NotTo(BeNil())
	g.Expect(gotDsr.Status.Conditions).To(ConsistOf(
		And(
			HaveField("Type", string(conditions.TypeReady)),
			HaveField("Status", metav1.ConditionTrue),
			HaveField("Reason", string(conditions.ReasonSuccess)),
		),
		And(
			HaveField("Type", string(dpuservicev1.ConditionServiceAccountReconciled)),
			HaveField("Status", metav1.ConditionTrue),
			HaveField("Reason", string(conditions.ReasonSuccess)),
		),
		And(
			HaveField("Type", string(dpuservicev1.ConditionSecretReconciled)),
			HaveField("Status", metav1.ConditionTrue),
			HaveField("Reason", string(conditions.ReasonSuccess)),
		),
	))
}

func getMinimalDPUServiceCredentialRequest(name, testNamespace, secretType string, targetCluster *dpuservicev1.NamespacedName) *dpuservicev1.DPUServiceCredentialRequest {
	spec := dpuservicev1.DPUServiceCredentialRequestSpec{
		ServiceAccount: dpuservicev1.NamespacedName{
			Name:      fmt.Sprintf("test-service-account-%s", name),
			Namespace: ptr.To("default"),
		},
		Duration: &metav1.Duration{
			Duration: time.Hour,
		},
		Type: secretType,
		Secret: dpuservicev1.NamespacedName{
			Name:      fmt.Sprintf("test-secret-%s", name),
			Namespace: ptr.To("default"),
		},
	}

	if targetCluster != nil {
		spec.TargetCluster = targetCluster
	}

	return &dpuservicev1.DPUServiceCredentialRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNamespace,
		},
		Spec: spec,
	}
}

// TestCredentialDeletionEndpointFailures preserves credentials until tenant cleanup is possible.
func TestCredentialDeletionEndpointFailures(t *testing.T) {
	for _, tt := range []struct {
		name           string
		cluster        bool
		kubeconfig     bool
		deletingTarget bool
		wantErr        string
	}{
		{name: "missing API Service", cluster: true, kubeconfig: true, wantErr: "Kamaji API Service"},
		{name: "missing kubeconfig", cluster: true, wantErr: "cluster-kubeconfig"},
		{name: "missing DPUCluster"},
		{name: "deleting target without API Service", cluster: true, kubeconfig: true, deletingTarget: true, wantErr: "Kamaji API Service"},
		{name: "deleting target without kubeconfig", cluster: true, deletingTarget: true, wantErr: "cluster-kubeconfig"},
		{name: "absent target", deletingTarget: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			scheme := runtime.NewScheme()
			g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
			g.Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
			cluster := testutils.GetTestDPUCluster("test", "cluster")
			cluster.Spec.Kubeconfig = "cluster-kubeconfig"
			request := getMinimalDPUServiceCredentialRequest("request", "test", dpuservicev1.SecretTypeKubeconfig,
				&dpuservicev1.NamespacedName{Name: cluster.Name, Namespace: ptr.To(cluster.Namespace)})
			request.Finalizers = []string{dpuservicev1.DPUServiceCredentialRequestFinalizer}
			now := metav1.Now()
			if tt.deletingTarget {
				cluster.DeletionTimestamp = &now
				cluster.Finalizers = []string{"test.nvidia.com/hold"}
			} else {
				request.DeletionTimestamp = &now
			}
			request.Status.ServiceAccount = ptr.To("default/tenant-account")
			request.Status.TargetClusterUID = ptr.To("cluster-uid")
			request.Status.TargetCluster = ptr.To("test/cluster")
			request.Status.Secret = ptr.To(request.Spec.Secret.String())
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: request.Spec.Secret.Name, Namespace: request.Spec.Secret.GetNamespace(), Labels: getManagedLabels(request),
			}}
			status := request.DeepCopy().Status
			objects := []client.Object{secret}
			if tt.cluster {
				objects = append(objects, &cluster)
			}
			if tt.kubeconfig {
				config, err := testutils.GetFakeKamajiClusterSecretFromEnvtest(cluster, &rest.Config{Host: "https://127.0.0.1:1"})
				g.Expect(err).NotTo(HaveOccurred())
				config.Name = cluster.Spec.Kubeconfig
				objects = append(objects, config)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			r := &DPUServiceCredentialRequestReconciler{Client: c}
			var err error
			if tt.deletingTarget {
				_, err = r.reconcile(t.Context(), request)
			} else {
				_, err = r.reconcileDelete(t.Context(), request)
			}
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
				g.Expect(request.Finalizers).To(ContainElement(dpuservicev1.DPUServiceCredentialRequestFinalizer))
				g.Expect(request.Status).To(Equal(status))
				g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(secret), &corev1.Secret{})).To(Succeed())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			if tt.deletingTarget {
				g.Expect(request.Status.ServiceAccount).To(BeNil())
				g.Expect(request.Finalizers).To(ContainElement(dpuservicev1.DPUServiceCredentialRequestFinalizer))
			} else {
				g.Expect(request.Finalizers).To(BeEmpty())
			}
			g.Expect(apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(secret), &corev1.Secret{}))).To(BeTrue())
		})
	}
}
