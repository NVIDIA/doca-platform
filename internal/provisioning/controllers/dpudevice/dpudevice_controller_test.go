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

package dpudevice

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rfclient "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/mock"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/pkg/certmanager"
	"github.com/nvidia/doca-platform/pkg/conditions"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// testNamespace is the namespace used by the BMC server-certificate rotation tests.
const testNamespace = "test-namespace"

// redfishClientCACertPEM is the CA that signed the Redfish client key pair mounted for the suite
// (see BeforeSuite). The client provider self-checks that the mounted client cert chains to the CA trust
// bundle, so every dpf-ca-trust-bundle ConfigMap used with the verified mTLS client must include
// this CA in addition to the mock BMC server certificate. Use caTrustBundleWithClientCA to build
// such a bundle.
var redfishClientCACertPEM []byte

// suiteClientCertDir is the mounted client-cert directory the suite configured in BeforeSuite.
var suiteClientCertDir string

// caTrustBundleWithClientCA returns a PEM trust bundle containing both the mock BMC server
// certificate (so the BMC server cert verifies) and the Redfish client CA (so the mounted client
// cert passes the client provider's chain self-check).
func caTrustBundleWithClientCA(serverCertPEM []byte) string {
	bundle := append([]byte{}, serverCertPEM...)
	bundle = append(bundle, '\n')
	bundle = append(bundle, redfishClientCACertPEM...)
	return string(bundle)
}

// TestBackfillCMXDevice checks that an already identified CMX device gains the
// hostless label, and that another DPU type is unchanged.
func TestBackfillCMXDevice(t *testing.T) {
	serial := "MT25066004C7"
	cmx := &provisioningv1.DPUDevice{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{},
		},
		Status: provisioningv1.DPUDeviceStatus{
			DPUType: provisioningv1.DPUTypeBlueField4CMX,
		},
	}
	backfillCMXDevice(cmx)
	if cmx.Labels[cutil.DPUDeviceHostlessLabel] != labelValueTrue {
		t.Fatalf("hostless label = %q", cmx.Labels[cutil.DPUDeviceHostlessLabel])
	}

	bf := &provisioningv1.DPUDevice{
		Status: provisioningv1.DPUDeviceStatus{
			DPUType:      provisioningv1.DPUTypeBlueField4,
			SerialNumber: &serial,
		},
	}
	backfillCMXDevice(bf)
	if bf.Status.SerialNumber == nil || *bf.Status.SerialNumber != serial {
		t.Fatalf("BlueField serial = %v", bf.Status.SerialNumber)
	}

	attached := &provisioningv1.DPUDevice{
		ObjectMeta: metav1.ObjectMeta{
			Labels: map[string]string{
				provisioningv1.DPUNodeNameLabel: "external-node",
			},
		},
		Status: provisioningv1.DPUDeviceStatus{
			DPUType: provisioningv1.DPUTypeBlueField4CMX,
			Conditions: []metav1.Condition{{
				Type:   string(provisioningv1.ConditionDpuDeviceNodeAttached),
				Status: metav1.ConditionTrue,
			}},
		},
	}
	backfillCMXDevice(attached)
	if attached.Labels[cutil.DPUDeviceHostlessLabel] == labelValueTrue {
		t.Fatal("hostless label set on a CMX device already attached to a DPUNode")
	}
}

// TestEnsureDPUDeviceInitializedRejectsAttachedCMX checks that a CMX device
// which is already initialized and attached to an external DPUNode still fails
// the hostless check, and is no longer ready.
func TestEnsureDPUDeviceInitializedRejectsAttachedCMX(t *testing.T) {
	device := &provisioningv1.DPUDevice{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cmx-1",
			Labels: map[string]string{
				provisioningv1.DPUNodeNameLabel: "external-node",
			},
		},
		Status: provisioningv1.DPUDeviceStatus{
			DPUType: provisioningv1.DPUTypeBlueField4CMX,
			Conditions: []metav1.Condition{
				{
					Type:   string(provisioningv1.ConditionDpuDeviceInitialized),
					Status: metav1.ConditionTrue,
					Reason: "Initialized",
				},
				{
					Type:   string(provisioningv1.ConditionDpuDeviceNodeAttached),
					Status: metav1.ConditionTrue,
				},
				{
					Type:   string(provisioningv1.ConditionDpuDeviceReady),
					Status: metav1.ConditionTrue,
					Reason: "Ready",
				},
			},
		},
	}
	reconciler := &DPUDeviceReconciler{}
	_, stop, err := reconciler.ensureDPUDeviceInitialized(context.Background(), device, false, nil)
	if err == nil || !stop {
		t.Fatalf("stop=%v err=%v", stop, err)
	}
	initialized := findCondition(device, string(provisioningv1.ConditionDpuDeviceInitialized))
	if initialized == nil || initialized.Status != metav1.ConditionFalse || initialized.Reason != "CMXRequiresHostless" {
		t.Fatalf("Initialized = %+v", initialized)
	}
	ready := findCondition(device, string(provisioningv1.ConditionDpuDeviceReady))
	if ready == nil || ready.Status != metav1.ConditionFalse {
		t.Fatalf("Ready = %+v", ready)
	}
}

func TestDPUDeviceController(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "DPUDevice Controller Non exported Suite")
}

// The verified mTLS client reads its key pair from a mounted directory. Provide one for the suite so
// the client provider can build the client in tests (the mock BMC does not require client auth).
var _ = BeforeSuite(func() {
	clientCACrt, clientCrt, clientKey, _, _ := testutils.CreateMTLSCerts("127.0.0.1")
	redfishClientCACertPEM = clientCACrt
	certDir, err := os.MkdirTemp("", "dpudevice-client-cert")
	Expect(err).NotTo(HaveOccurred())
	for _, d := range []string{certDir, certDir + "-bf4"} {
		Expect(os.MkdirAll(d, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(d, corev1.TLSCertKey), clientCrt, 0o600)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(d, corev1.TLSPrivateKeyKey), clientKey, 0o600)).To(Succeed())
	}
	rfclient.SetClientCertDir(certDir)
	suiteClientCertDir = certDir
	DeferCleanup(func() {
		_ = os.RemoveAll(certDir)
		_ = os.RemoveAll(certDir + "-bf4")
	})
})

var _ = Describe("DPUDeviceController Non exported", func() {
	Context("generateCR", func() {
		var (
			reconciler *DPUDeviceReconciler
			dpuDevice  *provisioningv1.DPUDevice
			testCSR    string
		)

		BeforeEach(func() {
			reconciler = &DPUDeviceReconciler{}
			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice",
					Namespace: testNamespace,
					UID:       types.UID("test-uid-123"),
				},
			}
			testCSR = "-----BEGIN CERTIFICATE REQUEST-----\nMIIBVjCB...\n-----END CERTIFICATE REQUEST-----"
		})

		It("should generate a CertificateRequest with correct GVK", func() {
			cr, err := reconciler.generateCR(dpuDevice, testCSR)
			Expect(err).NotTo(HaveOccurred())
			Expect(cr).NotTo(BeNil())

			gvk := cr.GroupVersionKind()
			Expect(gvk.Group).To(Equal("cert-manager.io"))
			Expect(gvk.Version).To(Equal("v1"))
			Expect(gvk.Kind).To(Equal("CertificateRequest"))
		})

		It("should set correct name and namespace", func() {
			cr, err := reconciler.generateCR(dpuDevice, testCSR)
			Expect(err).NotTo(HaveOccurred())

			Expect(cr.GetName()).To(Equal("test-dpudevice-server"))
			Expect(cr.GetNamespace()).To(Equal(testNamespace))
		})

		It("should set owner reference to DPUDevice", func() {
			cr, err := reconciler.generateCR(dpuDevice, testCSR)
			Expect(err).NotTo(HaveOccurred())

			ownerRefs := cr.GetOwnerReferences()
			Expect(ownerRefs).To(HaveLen(1))
			Expect(ownerRefs[0].Name).To(Equal("test-dpudevice"))
			Expect(ownerRefs[0].Kind).To(Equal("DPUDevice"))
			Expect(*ownerRefs[0].Controller).To(BeTrue())
		})

		It("should encode CSR in base64", func() {
			cr, err := reconciler.generateCR(dpuDevice, testCSR)
			Expect(err).NotTo(HaveOccurred())

			spec, found, err := unstructured.NestedMap(cr.Object, "spec")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())

			request, found, err := unstructured.NestedString(spec, "request")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())

			// Decode and verify
			decoded, err := base64.StdEncoding.DecodeString(request)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(decoded)).To(Equal(testCSR))
		})

		It("should set isCA to false", func() {
			cr, err := reconciler.generateCR(dpuDevice, testCSR)
			Expect(err).NotTo(HaveOccurred())

			spec, _, _ := unstructured.NestedMap(cr.Object, "spec")
			isCA, found, err := unstructured.NestedBool(spec, "isCA")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(isCA).To(BeFalse())
		})

		It("should set correct usages", func() {
			cr, err := reconciler.generateCR(dpuDevice, testCSR)
			Expect(err).NotTo(HaveOccurred())

			spec, _, _ := unstructured.NestedMap(cr.Object, "spec")
			usages, found, err := unstructured.NestedStringSlice(spec, "usages")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(usages).To(ContainElements("server auth", "key encipherment", "digital signature"))
		})

		It("should set issuerRef", func() {
			cr, err := reconciler.generateCR(dpuDevice, testCSR)
			Expect(err).NotTo(HaveOccurred())

			spec, _, _ := unstructured.NestedMap(cr.Object, "spec")
			issuerRef, found, err := unstructured.NestedMap(spec, "issuerRef")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(issuerRef["name"]).To(Equal(operatorv1.PlatformIssuerName))
			Expect(issuerRef["kind"]).To(Equal("Issuer"))
			Expect(issuerRef["group"]).To(Equal("cert-manager.io"))
		})

		It("should set issuerRef from the configured issuer", func() {
			reconciler.CAIssuerRef = certmanager.IssuerReference{
				Name:  "external-issuer",
				Kind:  operatorv1.CertManagerClusterIssuerKind,
				Group: operatorv1.CertManagerGroup,
			}
			cr, err := reconciler.generateCR(dpuDevice, testCSR)
			Expect(err).NotTo(HaveOccurred())

			spec, _, _ := unstructured.NestedMap(cr.Object, "spec")
			issuerRef, _, _ := unstructured.NestedMap(spec, "issuerRef")
			Expect(issuerRef["name"]).To(Equal("external-issuer"))
			Expect(issuerRef["kind"]).To(Equal(operatorv1.CertManagerClusterIssuerKind))
			Expect(issuerRef["group"]).To(Equal(operatorv1.CertManagerGroup))
		})
	})

	Context("createServerCertCR", func() {
		var (
			reconciler *DPUDeviceReconciler
			dpuDevice  *provisioningv1.DPUDevice
			testCSR    string
			caBundle   []byte
			fakeClient client.Client
			ctx        context.Context
		)

		BeforeEach(func() {
			ctx = context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)

			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice",
					Namespace: testNamespace,
					UID:       types.UID("test-uid-123"),
				},
			}

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				Build()
			caBundle = generateUnrelatedServerCertPEM()

			reconciler = &DPUDeviceReconciler{
				Client:         fakeClient,
				RedfishClients: rfclient.NewProvider(fakeClient),
			}

			testCSR = "-----BEGIN CERTIFICATE REQUEST-----\nMIIBVjCB...\n-----END CERTIFICATE REQUEST-----"
		})

		It("should create CertificateRequest successfully", func() {
			err := reconciler.createServerCertCR(ctx, dpuDevice, testCSR, caBundle)
			Expect(err).NotTo(HaveOccurred())

			// Verify the CR was created
			createdCR := &unstructured.Unstructured{}
			createdCR.SetGroupVersionKind(crGVK())
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpudevice-server",
				Namespace: testNamespace,
			}, createdCR)
			Expect(err).NotTo(HaveOccurred())
			Expect(createdCR.GetName()).To(Equal("test-dpudevice-server"))

			Expect(createdCR.GetAnnotations()).To(HaveKeyWithValue(serverCertTrustAnchorAnnotation, reconciler.serverCertTrustAnchor(caBundle)))
		})

		It("should fail if CR already exists", func() {
			// Create the CR first time
			err := reconciler.createServerCertCR(ctx, dpuDevice, testCSR, caBundle)
			Expect(err).NotTo(HaveOccurred())

			// Try to create again - should fail
			err = reconciler.createServerCertCR(ctx, dpuDevice, testCSR, caBundle)
			Expect(err).To(HaveOccurred())
		})
	})

	Context("forceReissueRedfishClientCerts", func() {
		var (
			ctx        context.Context
			fakeClient client.Client
			reconciler *DPUDeviceReconciler
		)

		clientCertSecret := func(name string, certPEM []byte) *corev1.Secret {
			return &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
				Data:       map[string][]byte{corev1.TLSCertKey: certPEM},
			}
		}
		secretExists := func(name string) bool {
			err := fakeClient.Get(ctx, types.NamespacedName{Name: name, Namespace: testNamespace}, &corev1.Secret{})
			if apierrors.IsNotFound(err) {
				return false
			}
			Expect(err).NotTo(HaveOccurred())
			return true
		}
		// mountedPEM is the certificate the suite mounted for the given Secret's family.
		mountedPEM := func(name string) []byte {
			certPEM, err := rfclient.MountedClientCertPEM(name)
			Expect(err).NotTo(HaveOccurred())
			return certPEM
		}
		reissuedPEM := []byte("-----BEGIN CERTIFICATE-----\nreissued\n-----END CERTIFICATE-----\n")
		// withClientCertDir points the process at another mounted directory for one spec and
		// restores the suite's directory afterwards.
		withClientCertDir := func(dir string) {
			rfclient.SetClientCertDir(dir)
			DeferCleanup(func() { rfclient.SetClientCertDir(suiteClientCertDir) })
		}

		BeforeEach(func() {
			ctx = context.Background()
		})

		setupWith := func(funcs interceptor.Funcs, objs ...client.Object) {
			scheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			fakeClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
			reconciler = &DPUDeviceReconciler{Client: fakeClient}
		}
		setup := func(objs ...client.Object) { setupWith(interceptor.Funcs{}, objs...) }

		It("deletes Secrets whose certificate is the mounted one", func() {
			setup(
				clientCertSecret(rfclient.ClientCertSecret, mountedPEM(rfclient.ClientCertSecret)),
				clientCertSecret(rfclient.ClientCertSecretBF4, mountedPEM(rfclient.ClientCertSecretBF4)),
			)

			Expect(reconciler.forceReissueRedfishClientCerts(ctx, testNamespace)).To(Succeed())

			Expect(secretExists(rfclient.ClientCertSecret)).To(BeFalse())
			Expect(secretExists(rfclient.ClientCertSecretBF4)).To(BeFalse())
		})

		It("keeps Secrets whose certificate already differs from the mounted one", func() {
			setup(
				clientCertSecret(rfclient.ClientCertSecret, reissuedPEM),
				clientCertSecret(rfclient.ClientCertSecretBF4, reissuedPEM),
			)

			Expect(reconciler.forceReissueRedfishClientCerts(ctx, testNamespace)).To(Succeed())

			Expect(secretExists(rfclient.ClientCertSecret)).To(BeTrue())
			Expect(secretExists(rfclient.ClientCertSecretBF4)).To(BeTrue())
		})

		It("keeps a Secret that has no certificate yet", func() {
			setup(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: rfclient.ClientCertSecret, Namespace: testNamespace}})

			Expect(reconciler.forceReissueRedfishClientCerts(ctx, testNamespace)).To(Succeed())

			Expect(secretExists(rfclient.ClientCertSecret)).To(BeTrue())
		})

		It("decides per Secret", func() {
			setup(
				clientCertSecret(rfclient.ClientCertSecret, reissuedPEM),
				clientCertSecret(rfclient.ClientCertSecretBF4, mountedPEM(rfclient.ClientCertSecretBF4)),
			)

			Expect(reconciler.forceReissueRedfishClientCerts(ctx, testNamespace)).To(Succeed())

			Expect(secretExists(rfclient.ClientCertSecret)).To(BeTrue())
			Expect(secretExists(rfclient.ClientCertSecretBF4)).To(BeFalse())
		})

		It("succeeds when the Secrets are absent", func() {
			setup()

			Expect(reconciler.forceReissueRedfishClientCerts(ctx, testNamespace)).To(Succeed())
		})

		It("keeps the Secrets when nothing is mounted yet", func() {
			emptyDir, err := os.MkdirTemp("", "dpudevice-no-client-cert")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(emptyDir) })
			bf3PEM, bf4PEM := mountedPEM(rfclient.ClientCertSecret), mountedPEM(rfclient.ClientCertSecretBF4)
			setup(
				clientCertSecret(rfclient.ClientCertSecret, bf3PEM),
				clientCertSecret(rfclient.ClientCertSecretBF4, bf4PEM),
			)
			withClientCertDir(emptyDir)

			Expect(reconciler.forceReissueRedfishClientCerts(ctx, testNamespace)).To(Succeed())

			Expect(secretExists(rfclient.ClientCertSecret)).To(BeTrue())
			Expect(secretExists(rfclient.ClientCertSecretBF4)).To(BeTrue())
		})

		It("returns any other error reading the mounted certificate and keeps the Secret", func() {
			// A directory where tls.crt should be fails the read with something other than
			// ErrNotExist, as a wrong --redfish-client-cert-dir or a permission problem would.
			brokenDir, err := os.MkdirTemp("", "dpudevice-broken-client-cert")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = os.RemoveAll(brokenDir) })
			Expect(os.MkdirAll(filepath.Join(brokenDir, corev1.TLSCertKey), 0o755)).To(Succeed())
			bf3PEM := mountedPEM(rfclient.ClientCertSecret)
			setup(clientCertSecret(rfclient.ClientCertSecret, bf3PEM))
			withClientCertDir(brokenDir)

			err = reconciler.forceReissueRedfishClientCerts(ctx, testNamespace)

			Expect(err).To(HaveOccurred())
			Expect(err).NotTo(MatchError(fs.ErrNotExist))
			Expect(secretExists(rfclient.ClientCertSecret)).To(BeTrue())
		})

		It("keeps a Secret that changed between the read and the delete", func() {
			// Every Get hands back a copy whose resourceVersion no longer matches the stored
			// object, as if another worker had deleted it and cert-manager recreated it, or
			// cert-manager renewed it in place, after this reconcile read it. The delete
			// precondition must then fail closed.
			staleReads := interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					obj.SetResourceVersion("stale")
					return nil
				},
			}
			setupWith(staleReads,
				clientCertSecret(rfclient.ClientCertSecret, mountedPEM(rfclient.ClientCertSecret)),
				clientCertSecret(rfclient.ClientCertSecretBF4, mountedPEM(rfclient.ClientCertSecretBF4)),
			)

			Expect(reconciler.forceReissueRedfishClientCerts(ctx, testNamespace)).To(Succeed())

			Expect(secretExists(rfclient.ClientCertSecret)).To(BeTrue())
			Expect(secretExists(rfclient.ClientCertSecretBF4)).To(BeTrue())
		})
	})

	Context("hostless DPUNode attachment", func() {
		It("should generate a valid synthetic DPUNode name for long DPUDevice names", func() {
			name := hostlessDPUNodeName("this-device-name-is-longer-than-the-dpunode-limit")

			Expect(name).To(HavePrefix("hostless-"))
			Expect(name).To(HaveLen(48))
		})

		It("should create a synthetic DPUNode and attach the DPUDevice", func() {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)

			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bf3-cmx-01",
					Namespace: testNamespace,
					UID:       types.UID("hostless-device-uid"),
					Labels: map[string]string{
						"provisioning.dpu.nvidia.com/hostless": "true",
						"rack":                                 "r1",
					},
					Annotations: map[string]string{
						"owner": "storage",
					},
				},
				Spec: provisioningv1.DPUDeviceSpec{
					SerialNumber: "MT25066004C7",
				},
			}
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice).
				Build()
			reconciler := &DPUDeviceReconciler{Client: fakeClient, RedfishClients: rfclient.NewProvider(fakeClient)}

			shouldContinue, result, err := reconciler.checkDPUNodeAttachment(ctx, dpuDevice)

			Expect(err).NotTo(HaveOccurred())
			Expect(shouldContinue).To(BeTrue())
			Expect(result).To(Equal(ctrl.Result{}))
			Expect(dpuDevice.Labels[provisioningv1.DPUNodeNameLabel]).To(Equal("hostless-bf3-cmx-01"))
			Expect(findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceNodeAttached)).Status).To(Equal(metav1.ConditionTrue))

			dpuNode := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: "hostless-bf3-cmx-01", Namespace: testNamespace}, dpuNode)).To(Succeed())
			Expect(dpuNode.Spec.DPUs).To(Equal([]provisioningv1.DPURef{{Name: "bf3-cmx-01"}}))
			Expect(dpuNode.Spec.NodeRebootMethod).NotTo(BeNil())
			Expect(dpuNode.Spec.NodeRebootMethod.None).NotTo(BeNil())
			Expect(dpuNode.Labels["provisioning.dpu.nvidia.com/hostless"]).To(Equal("true"))
			Expect(dpuNode.Labels[cutil.NodeSelectorLabel]).To(Equal("true"))
			Expect(dpuNode.Labels["rack"]).To(Equal("r1"))
			Expect(dpuNode.Annotations["owner"]).To(Equal("storage"))
			Expect(dpuNode.OwnerReferences).To(HaveLen(1))
			Expect(dpuNode.OwnerReferences[0].Kind).To(Equal(provisioningv1.DPUDeviceKind))
			Expect(dpuNode.OwnerReferences[0].Name).To(Equal("bf3-cmx-01"))
		})
	})

	Context("initializeDPUDevice", func() {
		var (
			reconciler *DPUDeviceReconciler
			dpuDevice  *provisioningv1.DPUDevice
			fakeClient client.Client
			ctx        context.Context
		)

		BeforeEach(func() {
			ctx = context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				Build()

			reconciler = &DPUDeviceReconciler{
				Client:         fakeClient,
				RedfishClients: rfclient.NewProvider(fakeClient),
			}
		})

		It("should return error when BMCIP is nil", func() {
			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice",
					Namespace: testNamespace,
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP: nil, // BMCIP is not set
				},
			}

			err := reconciler.initializeDPUDevice(ctx, dpuDevice)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("BMCIP is required but not set"))

			// Verify condition is set
			conditions := dpuDevice.GetConditions()
			Expect(conditions).NotTo(BeEmpty())

			var foundCondition *metav1.Condition
			for i := range conditions {
				if conditions[i].Type == string(provisioningv1.ConditionDpuDeviceInitialized) {
					foundCondition = &conditions[i]
					break
				}
			}
			Expect(foundCondition).NotTo(BeNil())
			Expect(foundCondition.Status).To(Equal(metav1.ConditionFalse))
			Expect(foundCondition.Reason).To(Equal("MissingBMCIP"))
		})

		It("should fail when InitPassword fails", func() {
			bmcIP := "192.168.1.100"
			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice",
					Namespace: testNamespace,
				},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCFactoryResetPolicy: provisioningv1.BMCFactoryResetPolicyNever,
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP: &bmcIP,
				},
			}

			// This will fail because there's no BMC to connect to
			err := reconciler.initializeDPUDevice(ctx, dpuDevice)
			Expect(err).To(HaveOccurred())
			// The error could be about password initialization or connection
			Expect(err.Error()).To(SatisfyAny(
				ContainSubstring("failed to initialize password"),
				ContainSubstring("connection"),
				ContainSubstring("dial"),
			))

			// Verify condition is set with failure
			conditions := dpuDevice.GetConditions()
			Expect(conditions).NotTo(BeEmpty())

			var foundCondition *metav1.Condition
			for i := range conditions {
				if conditions[i].Type == string(provisioningv1.ConditionDpuDeviceInitialized) {
					foundCondition = &conditions[i]
					break
				}
			}
			Expect(foundCondition).NotTo(BeNil())
			Expect(foundCondition.Status).To(Equal(metav1.ConditionFalse))
		})
	})

	Context("discoverDPUDevice", func() {
		for _, version := range []mock.DpuVersion{mock.BF3, mock.BF4} {
			DescribeTable(fmt.Sprintf("BF%d PF0 discovery", version), func(mode string, status int, previousMAC *string) {
				ctx := context.Background()
				mockServer, reconciler := setupDiscoveryTest()
				DeferCleanup(mockServer.Stop)
				mockServer.SetDpuVersion(version)
				mockServer.SetNicMode(mode)
				mockServer.SetNetworkDeviceFunctionStatus(status)
				device := createTestDPUDevice(mockServer, "test-pf0-discovery")
				device.Status.DPUMode = provisioningv1.NicMode // Must use the freshly reported mode.
				device.Status.PF0MAC = previousMAC

				err := reconciler.discoverDPUDevice(ctx, device)
				// BF4 omits Mode, so discovery must conservatively treat it as DPU mode.
				confirmedNICMode := mode == "NicMode" && version == mock.BF3
				if confirmedNICMode {
					Expect(device.Status.DPUMode).To(Equal(provisioningv1.NicMode))
				} else {
					Expect(device.Status.DPUMode).To(Equal(provisioningv1.DpuMode))
				}
				Expect(mockServer.GetNetworkDeviceFunctionRequests()).To(BeNumerically(">", 0))
				discoveryShouldSucceed := status == http.StatusOK || status == http.StatusNotFound
				if !discoveryShouldSucceed {
					Expect(rfclient.HasHTTPStatus(err, status)).To(BeTrue())
					Expect(device.Labels).NotTo(HaveKey(cutil.DPUDeviceBMCIPLabel))
					Expect(findCondition(device, string(provisioningv1.ConditionDpuDeviceDiscovered))).To(BeNil())
					return
				}
				Expect(err).NotTo(HaveOccurred())
				Expect(device.Labels).To(HaveKeyWithValue(cutil.DPUDeviceBMCIPLabel, mockServer.GetIPAddress()))
				Expect(findCondition(device, string(provisioningv1.ConditionDpuDeviceDiscovered)).Status).To(Equal(metav1.ConditionTrue))
				Expect(device.Status.SerialNumber).To(Equal(ptr.To(mock.DpuSerialNumber)))
				Expect(device.Status.OPN).To(Equal(ptr.To(mock.DpuOPN)))
				if status == http.StatusOK {
					Expect(device.Status.PF0MAC).To(Equal(ptr.To("00:1B:21:C0:8F:32")))
				} else {
					Expect(device.Status.PF0MAC).To(Equal(previousMAC))
				}
			},
				Entry("NIC mode missing PF0", "NicMode", http.StatusNotFound, (*string)(nil)),
				Entry("NIC mode missing PF0 preserves the last MAC", "NicMode", http.StatusNotFound, ptr.To("00:11:22:33:44:55")),
				Entry("DPU mode missing PF0 refreshes stale NIC mode", "DpuMode", http.StatusNotFound, (*string)(nil)),
				Entry("DPU mode missing PF0 preserves the last MAC", "DpuMode", http.StatusNotFound, ptr.To("00:11:22:33:44:55")),
				Entry("NIC mode reads an available PF0 MAC", "NicMode", http.StatusOK, (*string)(nil)),
				Entry("NIC mode refreshes the last MAC when PF0 is available", "NicMode", http.StatusOK, ptr.To("00:11:22:33:44:55")),
				Entry("DPU mode reads an available PF0 MAC", "DpuMode", http.StatusOK, (*string)(nil)),
				Entry("DPU mode authentication rejection", "DpuMode", http.StatusUnauthorized, (*string)(nil)),
				Entry("DPU mode authorization rejection", "DpuMode", http.StatusForbidden, (*string)(nil)),
				Entry("NIC mode authentication rejection", "NicMode", http.StatusUnauthorized, (*string)(nil)),
				Entry("NIC mode authorization rejection", "NicMode", http.StatusForbidden, (*string)(nil)),
				Entry("NIC mode unavailable PF0", "NicMode", http.StatusServiceUnavailable, (*string)(nil)),
				Entry("DPU mode unavailable PF0", "DpuMode", http.StatusServiceUnavailable, (*string)(nil)),
			)
		}

		DescribeTable("should persist discovery when PF0 is missing", func(mode string, expectedMode provisioningv1.DpuModeType) {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			DeferCleanup(mockServer.Stop)
			mockServer.SetNicMode(mode)
			mockServer.SetNetworkDeviceFunctionStatus(http.StatusNotFound)
			device := createTestDPUDevice(mockServer, "test-persist-nic-discovery")
			device.Status.BMCCredentialSecretName = ptr.To(rfclient.BMCPasswordSecret)
			device.Status.BMCServerCertificate = &provisioningv1.CertificateStatus{
				NotAfter: ptr.To(metav1.NewTime(time.Now().Add(365 * 24 * time.Hour))),
			}
			device.Status.CATrustBundle = &provisioningv1.TrustBundleStatus{
				ObservedBundleHash: ptr.To("test-bundle"),
			}
			device.SetConditions([]metav1.Condition{
				{
					Type:               "NodeAttached",
					Status:             metav1.ConditionTrue,
					Reason:             "Attached",
					LastTransitionTime: metav1.Now(),
				},
				{
					Type:               "Initialized",
					Status:             metav1.ConditionTrue,
					Reason:             "Initialized",
					LastTransitionTime: metav1.Now(),
				},
			})
			config := &operatorv1.DPFOperatorConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpfoperatorconfig",
					Namespace: testNamespace,
				},
				Spec: operatorv1.DPFOperatorConfigSpec{
					ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{
						InstallInterface: &operatorv1.ProvisioningInstallInterface{
							InstallViaRedfish: &operatorv1.InstallViaRedfish{},
						},
					},
				},
			}
			scheme := reconciler.Client.Scheme()
			Expect(operatorv1.AddToScheme(scheme)).To(Succeed())
			bundle := &corev1.ConfigMap{}
			Expect(reconciler.Get(ctx, types.NamespacedName{Name: operatorv1.DefaultCATrustBundleConfigMapName, Namespace: testNamespace}, bundle)).To(Succeed())
			bundle.Data[BundleHashDataKey] = "test-bundle"
			reconciler.Client = fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(device, config, bundle).WithStatusSubresource(device).Build()

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(device)})
			Expect(err).NotTo(HaveOccurred())
			persisted := &provisioningv1.DPUDevice{}
			Expect(reconciler.Get(ctx, client.ObjectKeyFromObject(device), persisted)).To(Succeed())
			Expect(persisted.Labels).To(HaveKeyWithValue(cutil.DPUDeviceBMCIPLabel, mockServer.GetIPAddress()))
			Expect(findCondition(persisted, string(provisioningv1.ConditionDpuDeviceDiscovered)).Status).To(Equal(metav1.ConditionTrue))
			Expect(persisted.Status.DPUMode).To(Equal(expectedMode))
		},
			Entry("NIC mode", "NicMode", provisioningv1.NicMode),
			Entry("DPU mode", "DpuMode", provisioningv1.DpuMode),
		)

		It("should poll a BMC that has not published its chassis yet instead of returning an error", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			DeferCleanup(mockServer.Stop)
			mockServer.SetChassisStatus(http.StatusNotFound)
			device := createTestDPUDevice(mockServer, "test-chassis-not-published")
			device.Status.BMCCredentialSecretName = ptr.To(rfclient.BMCPasswordSecret)
			device.Status.BMCServerCertificate = &provisioningv1.CertificateStatus{
				NotAfter: ptr.To(metav1.NewTime(time.Now().Add(365 * 24 * time.Hour))),
			}
			device.Status.CATrustBundle = &provisioningv1.TrustBundleStatus{
				ObservedBundleHash: ptr.To("test-bundle"),
			}
			device.SetConditions([]metav1.Condition{
				{
					Type:               "NodeAttached",
					Status:             metav1.ConditionTrue,
					Reason:             "Attached",
					LastTransitionTime: metav1.Now(),
				},
				{
					Type:               "Initialized",
					Status:             metav1.ConditionTrue,
					Reason:             "Initialized",
					LastTransitionTime: metav1.Now(),
				},
			})
			config := &operatorv1.DPFOperatorConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpfoperatorconfig",
					Namespace: testNamespace,
				},
				Spec: operatorv1.DPFOperatorConfigSpec{
					ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{
						InstallInterface: &operatorv1.ProvisioningInstallInterface{
							InstallViaRedfish: &operatorv1.InstallViaRedfish{},
						},
					},
				},
			}
			scheme := reconciler.Client.Scheme()
			Expect(operatorv1.AddToScheme(scheme)).To(Succeed())
			bundle := &corev1.ConfigMap{}
			Expect(reconciler.Get(ctx, types.NamespacedName{Name: operatorv1.DefaultCATrustBundleConfigMapName, Namespace: testNamespace}, bundle)).To(Succeed())
			bundle.Data[BundleHashDataKey] = "test-bundle"
			reconciler.Client = fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(device, config, bundle).WithStatusSubresource(device).Build()
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(device)}

			result, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(discoveryRetryInterval))
			persisted := &provisioningv1.DPUDevice{}
			Expect(reconciler.Get(ctx, request.NamespacedName, persisted)).To(Succeed())
			discovered := findCondition(persisted, string(provisioningv1.ConditionDpuDeviceDiscovered))
			Expect(discovered.Status).To(Equal(metav1.ConditionFalse))
			Expect(discovered.Reason).To(Equal(string(conditions.ReasonPending)))

			mockServer.SetChassisStatus(0)
			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(reconciler.Get(ctx, request.NamespacedName, persisted)).To(Succeed())
			Expect(findCondition(persisted, string(provisioningv1.ConditionDpuDeviceDiscovered)).Status).To(Equal(metav1.ConditionTrue))
		})

		It("should fail when TLS client creation fails (no secrets)", func() {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				Build()

			reconciler := &DPUDeviceReconciler{
				Client:         fakeClient,
				RedfishClients: rfclient.NewProvider(fakeClient),
			}

			bmcIP := "192.168.1.100"
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice",
					Namespace: testNamespace,
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP: &bmcIP,
				},
			}

			// Will fail because no TLS secrets exist in the fake client
			err := reconciler.discoverDPUDevice(ctx, dpuDevice)
			Expect(err).To(HaveOccurred())
		})

		It("should successfully discover a BlueField 3 card using Redfish mock", func() {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			// Create and start the mock Redfish server
			mockServer, err := mock.CreateMockRedfishServer("BF-24.10", "testpassword")
			Expect(err).NotTo(HaveOccurred())
			defer mockServer.Stop()

			// Get the mock server address
			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			// Create a DPUDevice with the mock server's address
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice-bf3",
					Namespace: testNamespace,
				},
				Spec: provisioningv1.DPUDeviceSpec{
					SerialNumber: mock.DpuSerialNumber,
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP:   &bmcIP,
					BMCPort: &bmcPort,
				},
			}

			// Create TLS secrets for the mock server
			// Generate mTLS certificates for testing
			_, clientCrt, clientKey, _, _ := testutils.CreateMTLSCerts(bmcIP)

			// CA trust bundle must include the mock BMC server certificate so the verified mTLS
			// client can validate the httptest self-signed server cert, and the Redfish client CA
			// so the mounted client cert passes the client provider's chain self-check.
			caSecret := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpf-ca-trust-bundle",
					Namespace: testNamespace,
				},
				Data: map[string]string{
					"ca.crt": caTrustBundleWithClientCA(mockServer.GetServerCertPEM()),
				},
			}

			// Client certificate secret for mTLS
			clientSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpf-provisioning-redfish-client-secret",
					Namespace: testNamespace,
				},
				Type: corev1.SecretTypeTLS,
				Data: map[string][]byte{
					"tls.crt": clientCrt,
					"tls.key": clientKey,
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice, caSecret, clientSecret).
				Build()

			reconciler := &DPUDeviceReconciler{
				Client:         fakeClient,
				RedfishClients: rfclient.NewProvider(fakeClient),
			}

			// Call discoverDPUDevice
			err = reconciler.discoverDPUDevice(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			// Verify that the DPU type is BlueField 3
			Expect(dpuDevice.Status.DPUType).To(Equal(provisioningv1.DPUTypeBlueField3))

			// Verify other discovered fields
			Expect(dpuDevice.Status.SerialNumber).NotTo(BeNil())
			Expect(*dpuDevice.Status.SerialNumber).To(Equal(mock.DpuSerialNumber))

			Expect(dpuDevice.Status.OPN).NotTo(BeNil())
			Expect(*dpuDevice.Status.OPN).To(Equal(mock.DpuOPN))

			Expect(dpuDevice.Status.PSID).NotTo(BeNil())
			Expect(*dpuDevice.Status.PSID).To(Equal(mock.DpuPSID75))

			Expect(dpuDevice.Status.DPUMode).To(Equal(provisioningv1.DpuMode))

			Expect(dpuDevice.Status.PF0MAC).NotTo(BeNil())
			Expect(*dpuDevice.Status.PF0MAC).To(Equal("00:1B:21:C0:8F:32"))

			// Verify labels are set
			Expect(dpuDevice.Labels).NotTo(BeNil())
			Expect(dpuDevice.Labels).To(HaveKey("provisioning.dpu.nvidia.com/dpudevice-bmc-ip"))
			Expect(dpuDevice.Labels).To(HaveKey("provisioning.dpu.nvidia.com/dpudevice-opn"))
			Expect(dpuDevice.Labels).To(HaveKeyWithValue("provisioning.dpu.nvidia.com/dpudevice-psid", mock.DpuPSID75))

			// Verify Secure Boot detection (default: enabled)
			Expect(reconciler.reconcileDynamicFields(ctx, dpuDevice)).To(Succeed())
			Expect(dpuDevice.Status.SecureBoot).NotTo(BeNil())
			Expect(dpuDevice.Status.SecureBoot.Enabled).NotTo(BeNil())
			Expect(*dpuDevice.Status.SecureBoot.Enabled).To(BeTrue())
		})

		It("should set PSID from the DPU_BOARD firmware inventory on BlueField 3", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-psid-na")

			Expect(reconciler.discoverDPUDevice(ctx, dpuDevice)).To(Succeed())
			Expect(dpuDevice.Status.PSID).NotTo(BeNil())
			Expect(*dpuDevice.Status.PSID).To(Equal(mock.DpuPSID75))
			Expect(dpuDevice.Labels).To(HaveKeyWithValue("provisioning.dpu.nvidia.com/dpudevice-psid", mock.DpuPSID75))
		})

		It("should keep initialized BF3 type when chassis Model is N/A", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			mockServer.SetModel("N/A")
			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-bf3-na-model")
			dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField3

			Expect(reconciler.discoverDPUDevice(ctx, dpuDevice)).To(Succeed())
			Expect(dpuDevice.Status.DPUType).To(Equal(provisioningv1.DPUTypeBlueField3))
		})

		It("should fail on serial mismatch before keeping initialized type when chassis Model is N/A", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			mockServer.SetModel("N/A")
			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-bf3-na-model-mismatch")
			dpuDevice.Spec.SerialNumber = "different-serial"
			dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField3

			err := reconciler.discoverDPUDevice(ctx, dpuDevice)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("serial number mismatch"))
		})

		It("should confirm the DPU at a new BMC address by its discovered serial number", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-confirm-discovered")
			dpuDevice.Spec.SerialNumber = ""
			// Nothing to confirm before discovery records the serial number.
			Expect(reconciler.confirmSameDPU(ctx, dpuDevice)).To(Succeed())

			dpuDevice.Status.SerialNumber = ptr.To("other-serial")
			Expect(reconciler.confirmSameDPU(ctx, dpuDevice)).To(MatchError(ContainSubstring("serial number mismatch, expected other-serial")))

			dpuDevice.Status.SerialNumber = ptr.To(mock.DpuSerialNumber)
			Expect(reconciler.confirmSameDPU(ctx, dpuDevice)).To(Succeed())
		})

		It("should confirm the DPU when the BMC pads its serial number", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			mockServer.SetChassisSerialNumber(" " + mock.DpuSerialNumber + " ")
			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-confirm-padded")
			dpuDevice.Spec.SerialNumber = ""
			dpuDevice.Status.SerialNumber = ptr.To(mock.DpuSerialNumber)
			Expect(reconciler.confirmSameDPU(ctx, dpuDevice)).To(Succeed())
		})

		It("should not discover a CMX device without a serial number", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			mockServer.SetDpuVersion(mock.CMX)
			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-cmx-no-serial")
			dpuDevice.Spec.SerialNumber = ""
			dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX

			Expect(reconciler.discoverDPUDevice(ctx, dpuDevice)).To(MatchError(cmxSerialNumberRequiredMessage))
			Expect(dpuDevice.Status.SerialNumber).To(BeNil())
		})

		It("should not discover a device whose BMC serial number another DPUDevice already uses", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			owner := createTestDPUDevice(mockServer, "test-dpudevice-serial-owner")
			owner.UID = "serial-owner"
			Expect(reconciler.Client.Create(ctx, owner)).To(Succeed())
			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-serial-duplicate")
			dpuDevice.Spec.SerialNumber = ""

			result, stop, err := reconciler.ensureDiscovered(ctx, dpuDevice, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(stop).To(BeTrue())
			Expect(result.RequeueAfter).To(Equal(discoveryRetryInterval))
			expectNothingDiscovered(dpuDevice)
			discovered := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceDiscovered))
			Expect(discovered.Status).To(Equal(metav1.ConditionFalse))
			Expect(discovered.Message).To(ContainSubstring("already used by DPUDevice " + testNamespace + "/" + owner.Name))

			By("discovering the device once the other DPUDevice is deleted")
			Expect(reconciler.Client.Delete(ctx, owner)).To(Succeed())
			_, stop, err = reconciler.ensureDiscovered(ctx, dpuDevice, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(stop).To(BeFalse())
			Expect(dpuDevice.Status.SerialNumber).To(Equal(ptr.To(mock.DpuSerialNumber)))
			Expect(findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceDiscovered)).Status).To(Equal(metav1.ConditionTrue))
		})

		It("should not discover a device whose BMC serial number another DPUDevice discovered", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			owner := createTestDPUDevice(mockServer, "test-dpudevice-status-owner")
			owner.UID = "status-owner"
			owner.Spec.SerialNumber = ""
			owner.Status.SerialNumber = ptr.To(mock.DpuSerialNumber)
			Expect(reconciler.Client.Create(ctx, owner)).To(Succeed())
			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-status-duplicate")
			dpuDevice.Spec.SerialNumber = ""

			_, stop, err := reconciler.ensureDiscovered(ctx, dpuDevice, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(stop).To(BeTrue())
			expectNothingDiscovered(dpuDevice)
		})

		It("should not discover a device when the DPUDevices cannot be listed", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			reconciler.Client = interceptor.NewClient(reconciler.Client.(client.WithWatch), interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return errors.New("list failed")
				},
			})
			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-list-error")
			dpuDevice.Spec.SerialNumber = ""

			_, stop, err := reconciler.ensureDiscovered(ctx, dpuDevice, nil)
			Expect(err).To(MatchError(ContainSubstring("list failed")))
			Expect(stop).To(BeTrue())
			expectNothingDiscovered(dpuDevice)
			discovered := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceDiscovered))
			Expect(discovered.Status).To(Equal(metav1.ConditionFalse))
			Expect(discovered.Reason).To(Equal(string(conditions.ReasonError)))
		})

		It("should set PSID from System AssetTag when it is not N/A", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			mockServer.SetDpuVersion(mock.BF4)
			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-psid-valid")

			Expect(reconciler.discoverDPUDevice(ctx, dpuDevice)).To(Succeed())
			Expect(dpuDevice.Status.PSID).NotTo(BeNil())
			Expect(*dpuDevice.Status.PSID).To(Equal(mock.DpuPSID74))
			Expect(dpuDevice.Labels).To(HaveKeyWithValue("provisioning.dpu.nvidia.com/dpudevice-psid", mock.DpuPSID74))
		})

		It("clears a stored PSID when the CMX BMC reports none", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			mockServer.SetDpuVersion(mock.CMX)
			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-cmx-psid")
			stale := "MT_stale_psid"
			dpuDevice.Status.PSID = &stale
			dpuDevice.Labels = map[string]string{"provisioning.dpu.nvidia.com/dpudevice-psid": stale}

			Expect(reconciler.discoverDPUDevice(ctx, dpuDevice)).To(Succeed())
			Expect(dpuDevice.Status.DPUType).To(Equal(provisioningv1.DPUTypeBlueField4CMX))
			Expect(dpuDevice.Status.PSID).To(BeNil())
			Expect(dpuDevice.Labels).NotTo(HaveKey("provisioning.dpu.nvidia.com/dpudevice-psid"))
			Expect(dpuDevice.Status.NICs).To(Equal(expectedCMXNICs()))
		})

		It("should discover a BF4-CMX node without serial number, OPN, PSID or PF0 MAC", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			mockServer.SetDpuVersion(mock.CMX)
			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-cmx")
			dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX

			Expect(reconciler.discoverDPUDevice(ctx, dpuDevice)).To(Succeed())
			Expect(dpuDevice.Status.DPUType).To(Equal(provisioningv1.DPUTypeBlueField4CMX))
			Expect(dpuDevice.Status.SerialNumber).To(BeNil())
			Expect(dpuDevice.Status.OPN).To(BeNil())
			Expect(dpuDevice.Status.PSID).To(BeNil())
			Expect(dpuDevice.Status.PF0MAC).To(BeNil())
			Expect(dpuDevice.Labels).NotTo(HaveKey("provisioning.dpu.nvidia.com/dpudevice-psid"))
			Expect(dpuDevice.Labels).NotTo(HaveKey("provisioning.dpu.nvidia.com/dpudevice-opn"))
			Expect(dpuDevice.Status.NICs).To(Equal(expectedCMXNICs()))
			Expect(dpuDevice.Status.DPUMode).To(Equal(provisioningv1.DpuMode))
		})

		It("should backfill status.nics on a CMX device discovered before the list existed", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			mockServer.SetDpuVersion(mock.CMX)
			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-cmx-backfill")
			dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX
			Expect(dpuDevice.Status.NICs).To(BeEmpty())

			Expect(reconciler.reconcileDynamicFields(ctx, dpuDevice)).To(Succeed())
			Expect(dpuDevice.Status.NICs).To(Equal(expectedCMXNICs()))
		})

		It("should repair a partial status.nics list on a CMX device", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			mockServer.SetDpuVersion(mock.CMX)
			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-cmx-partial")
			dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX
			dpuDevice.Status.NICs = expectedCMXNICs()[:1]

			Expect(reconciler.reconcileDynamicFields(ctx, dpuDevice)).To(Succeed())
			Expect(dpuDevice.Status.NICs).To(Equal(expectedCMXNICs()))
		})

		It("keeps the previous status.nics, refreshes Secure Boot and returns an error when the CX read fails", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			mockServer.SetDpuVersion(mock.CMX)
			mockServer.SetSecureBootEnable(false)
			mockServer.ApplySecureBootAfterReboot()
			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-cmx-nic-read-error")
			dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX
			dpuDevice.Status.NICs = expectedCMXNICs()
			mockServer.SetCXChassisError(true)

			Expect(reconciler.reconcileDynamicFields(ctx, dpuDevice)).NotTo(Succeed())
			Expect(dpuDevice.Status.NICs).To(Equal(expectedCMXNICs()))
			Expect(dpuDevice.Status.SecureBoot).NotTo(BeNil())
			Expect(*dpuDevice.Status.SecureBoot.Enabled).To(BeFalse())
		})

		It("should not read CMX NICs on a BlueField 4 device", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			mockServer.SetDpuVersion(mock.BF4)
			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-bf4-no-nics")

			Expect(reconciler.reconcileDynamicFields(ctx, dpuDevice)).To(Succeed())
			Expect(dpuDevice.Status.NICs).To(BeNil())
		})

		It("should not read CMX NICs on a BlueField 3 device", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-bf3-no-nics")

			Expect(reconciler.reconcileDynamicFields(ctx, dpuDevice)).To(Succeed())
			Expect(dpuDevice.Status.NICs).To(BeNil())
		})

		It("should detect Secure Boot disabled state", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			// Configure Secure Boot as disabled
			mockServer.SetSecureBootEnable(false)
			mockServer.ApplySecureBootAfterReboot()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-sb-disabled")

			Expect(reconciler.discoverDPUDevice(ctx, dpuDevice)).To(Succeed())
			Expect(reconciler.reconcileDynamicFields(ctx, dpuDevice)).To(Succeed())
			Expect(dpuDevice.Status.SecureBoot).NotTo(BeNil())
			Expect(dpuDevice.Status.SecureBoot.Enabled).NotTo(BeNil())
			Expect(*dpuDevice.Status.SecureBoot.Enabled).To(BeFalse())
		})

		It("should fail when Secure Boot detection fails", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			// Simulate Secure Boot endpoint failure
			mockServer.SetSecureBootError(true)

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-sb-error")

			Expect(reconciler.discoverDPUDevice(ctx, dpuDevice)).To(Succeed())
			Expect(reconciler.reconcileDynamicFields(ctx, dpuDevice)).NotTo(Succeed())
		})

		It("should fail when the BMC clock is out of sync", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			mockServer.SetTime(time.Now().Add(-time.Hour).Format(time.RFC3339))

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-clock-skew")

			Expect(reconciler.discoverDPUDevice(ctx, dpuDevice)).To(Succeed())
			Expect(reconciler.reconcileDynamicFields(ctx, dpuDevice)).NotTo(Succeed())
		})

		It("should fail when DPU type is unknown in DPU mode", func() {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			// Create and start the mock Redfish server
			mockServer, err := mock.CreateMockRedfishServer("BF-24.10", "testpassword")
			Expect(err).NotTo(HaveOccurred())
			defer mockServer.Stop()

			// Set a model that doesn't match the BlueField pattern to trigger unknown DPU type
			mockServer.SetModel("Unknown-DPU-Model")

			// Get the mock server address
			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			// Create a DPUDevice with the mock server's address
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice-unknown",
					Namespace: testNamespace,
				},
				Spec: provisioningv1.DPUDeviceSpec{
					SerialNumber: mock.DpuSerialNumber,
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP:   &bmcIP,
					BMCPort: &bmcPort,
				},
			}

			// Create TLS secrets for the mock server
			_, clientCrt, clientKey, _, _ := testutils.CreateMTLSCerts(bmcIP)

			caSecret := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpf-ca-trust-bundle",
					Namespace: testNamespace,
				},
				Data: map[string]string{
					"ca.crt": caTrustBundleWithClientCA(mockServer.GetServerCertPEM()),
				},
			}

			clientSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpf-provisioning-redfish-client-secret",
					Namespace: testNamespace,
				},
				Type: corev1.SecretTypeTLS,
				Data: map[string][]byte{
					"tls.crt": clientCrt,
					"tls.key": clientKey,
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice, caSecret, clientSecret).
				Build()

			reconciler := &DPUDeviceReconciler{
				Client:         fakeClient,
				RedfishClients: rfclient.NewProvider(fakeClient),
			}

			// Call discoverDPUDevice - should fail with unknown DPU type error
			err = reconciler.discoverDPUDevice(ctx, dpuDevice)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("unknown DPU type"))

			// Verify that the DPU type is set to Unknown
			Expect(dpuDevice.Status.DPUType).To(Equal(provisioningv1.DPUTypeUnknown))

			// Verify that the DPU mode is DPU mode (default)
			Expect(dpuDevice.Status.DPUMode).To(Equal(provisioningv1.DpuMode))
		})

		It("should succeed when DPU type is unknown in NIC mode", func() {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			// Create and start the mock Redfish server
			mockServer, err := mock.CreateMockRedfishServer("BF-24.10", "testpassword")
			Expect(err).NotTo(HaveOccurred())
			defer mockServer.Stop()

			// Set the DPU to NIC mode
			mockServer.SetNicMode("NicMode")

			// Set a model that doesn't match the BlueField pattern to trigger unknown DPU type
			mockServer.SetModel("Unknown-DPU-Model")

			// Get the mock server address
			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			// Create a DPUDevice with the mock server's address
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice-nic-unknown",
					Namespace: testNamespace,
				},
				Spec: provisioningv1.DPUDeviceSpec{
					SerialNumber: mock.DpuSerialNumber,
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP:   &bmcIP,
					BMCPort: &bmcPort,
				},
			}

			// Create TLS secrets for the mock server
			_, clientCrt, clientKey, _, _ := testutils.CreateMTLSCerts(bmcIP)

			caSecret := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpf-ca-trust-bundle",
					Namespace: testNamespace,
				},
				Data: map[string]string{
					"ca.crt": caTrustBundleWithClientCA(mockServer.GetServerCertPEM()),
				},
			}

			clientSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpf-provisioning-redfish-client-secret",
					Namespace: testNamespace,
				},
				Type: corev1.SecretTypeTLS,
				Data: map[string][]byte{
					"tls.crt": clientCrt,
					"tls.key": clientKey,
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice, caSecret, clientSecret).
				Build()

			reconciler := &DPUDeviceReconciler{
				Client:         fakeClient,
				RedfishClients: rfclient.NewProvider(fakeClient),
			}

			// Call discoverDPUDevice - should succeed even with unknown DPU type because it's in NIC mode
			err = reconciler.discoverDPUDevice(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			// Verify that the DPU type is set to Unknown
			Expect(dpuDevice.Status.DPUType).To(Equal(provisioningv1.DPUTypeUnknown))

			// Verify that the DPU mode is NIC mode
			Expect(dpuDevice.Status.DPUMode).To(Equal(provisioningv1.NicMode))

			// Verify other fields are still set correctly
			Expect(dpuDevice.Status.SerialNumber).NotTo(BeNil())
			Expect(*dpuDevice.Status.SerialNumber).To(Equal(mock.DpuSerialNumber))
		})
	})

	Context("initializeDPUDevice BMC firmware update conditions", func() {
		const (
			testDeviceName = "test-dpudevice-bmc"
			testUID        = "test-uid-bmc"
		)

		var (
			reconciler *DPUDeviceReconciler
			dpuDevice  *provisioningv1.DPUDevice
			ctx        context.Context
			mockServer *mock.RedfishMockServer
		)

		setupBMCUpdateTest := func(bmcVersion string) {
			ctx = context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			var err error
			mockServer, err = mock.CreateMockRedfishServer(bmcVersion, "testpassword")
			Expect(err).NotTo(HaveOccurred())

			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testDeviceName,
					Namespace: testNamespace,
					UID:       types.UID(testUID),
				},
				Spec: provisioningv1.DPUDeviceSpec{
					// These tests exercise the firmware update step, which runs after the factory
					// reset step; opt out of the reset so it does not pause initialization first.
					BMCFactoryResetPolicy: provisioningv1.BMCFactoryResetPolicyNever,
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP:   &bmcIP,
					BMCPort: &bmcPort,
				},
			}

			passwdSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bmc-shared-password",
					Namespace: testNamespace,
				},
				Data: map[string][]byte{
					"password": []byte("testpassword"),
				},
			}

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(passwdSecret).
				Build()

			reconciler = &DPUDeviceReconciler{
				Client:         k8sClient,
				RedfishClients: rfclient.NewProvider(k8sClient),
			}
		}

		AfterEach(func() {
			if mockServer != nil {
				mockServer.Stop()
			}
			dutil.BmcFwUpdateTaskMap.Delete(fmt.Sprintf("%s-%s", testDeviceName, testUID))
		})

		It("should set Initialized=False when BMC update is started", func() {
			setupBMCUpdateTest("BF-24.04-1")

			tmpFile, err := os.CreateTemp("", "bf3-bmc-*.fwpkg")
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.Remove(tmpFile.Name()) }()
			_, err = tmpFile.WriteString("fake firmware data")
			Expect(err).NotTo(HaveOccurred())
			_ = tmpFile.Close()
			GinkgoT().Setenv("BMC_FW_FILE", tmpFile.Name())

			err = reconciler.initializeDPUDevice(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceInitialized))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal("Pending"))
			Expect(condition.Message).To(ContainSubstring("BMC firmware update started"))
			Expect(condition.Message).To(ContainSubstring("BF-24.04-1"))
		})

		It("should set Initialized=False with progress when BMC update is in progress", func() {
			setupBMCUpdateTest("BF-24.04-1")
			mockServer.SetTaskState("Running")

			taskName := fmt.Sprintf("%s-%s", dpuDevice.Name, dpuDevice.UID)
			dutil.BmcFwUpdateTaskMap.Store(taskName, "0")

			err := reconciler.initializeDPUDevice(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceInitialized))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal("Pending"))
			Expect(condition.Message).To(Equal("BMC firmware update in progress"))
		})

		It("records a CMX device and skips the BF3 BMC firmware update", func() {
			setupBMCUpdateTest("BF-24.04-1")
			mockServer.SetDpuVersion(mock.CMX)
			dpuDevice.Labels = map[string]string{cutil.DPUDeviceHostlessLabel: labelValueTrue}

			err := reconciler.initializeDPUDevice(ctx, dpuDevice)

			Expect(dpuDevice.Status.DPUType).To(Equal(provisioningv1.DPUTypeBlueField4CMX))
			_, updating := dutil.BmcFwUpdateTaskMap.Load(fmt.Sprintf("%s-%s", testDeviceName, testUID))
			Expect(updating).To(BeFalse())
			condition := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceInitialized))
			if condition != nil {
				Expect(condition.Message).NotTo(ContainSubstring("BMC firmware update"))
			}
			// mTLS setup still runs after the type is recorded, and this mock has no client
			// certificate installed on the BMC. The type must already be CMX by then.
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("mTLS"))
		})

		It("should set Initialized=False with resetting message when BMC update is completed", func() {
			setupBMCUpdateTest("BF-24.04-1")
			mockServer.SetTaskState("Completed")

			taskName := fmt.Sprintf("%s-%s", dpuDevice.Name, dpuDevice.UID)
			dutil.BmcFwUpdateTaskMap.Store(taskName, "0")

			err := reconciler.initializeDPUDevice(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceInitialized))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal("Pending"))
			Expect(condition.Message).To(Equal("BMC firmware update completed, resetting BMC"))
		})
	})

	Context("initializeDPUDevice on a BF4-CMX node", func() {
		var (
			mockServer *mock.RedfishMockServer
			reconciler *DPUDeviceReconciler
			dpuDevice  *provisioningv1.DPUDevice
		)

		BeforeEach(func() {
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			mockServer = mock.NewRedfishMockServer("BF-26.04", "testpassword")
			mockServer.SetDpuVersion(mock.CMX)
			mockServer.Start()

			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())
			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice-cmx-init",
					Namespace: testNamespace,
				},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCFactoryResetPolicy: provisioningv1.BMCFactoryResetPolicyNever,
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP:   &bmcIP,
					BMCPort: &bmcPort,
				},
			}
			passwdSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bmc-shared-password",
					Namespace: testNamespace,
				},
				Data: map[string][]byte{"password": []byte("testpassword")},
			}
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(passwdSecret).Build()
			reconciler = &DPUDeviceReconciler{Client: k8sClient, RedfishClients: rfclient.NewProvider(k8sClient)}
		})

		AfterEach(func() {
			mockServer.Stop()
		})

		It("should reject a CMX DPUDevice that is not hostless", func() {
			err := reconciler.initializeDPUDevice(context.Background(), dpuDevice)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("must be hostless"))
			condition := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceInitialized))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal("CMXRequiresHostless"))
		})

		It("should set the BlueField4CMX type for a hostless CMX DPUDevice without a BMC update", func() {
			dpuDevice.Labels = map[string]string{cutil.DPUDeviceHostlessLabel: labelValueTrue}
			// Initialization continues to mTLS bootstrap, which the fake client cannot complete.
			_ = reconciler.initializeDPUDevice(context.Background(), dpuDevice)
			Expect(dpuDevice.Status.DPUType).To(Equal(provisioningv1.DPUTypeBlueField4CMX))
			Expect(mockServer.GetLastResetType()).To(BeEmpty())
			condition := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceInitialized))
			if condition != nil {
				Expect(condition.Reason).NotTo(Equal("CMXRequiresHostless"))
				Expect(condition.Message).NotTo(ContainSubstring("BMC firmware update"))
			}
		})
	})

	Context("resolveAndAuthenticateBMC status updates", func() {
		const (
			perDeviceSecretV1 = "my-dpu-bmc-v1"
			perDeviceSecretV2 = "my-dpu-bmc-v2"
			sharedSecretName  = "bmc-shared-password"
			testPassword      = "testpassword"
		)

		var (
			reconciler *DPUDeviceReconciler
			dpuDevice  *provisioningv1.DPUDevice
			ctx        context.Context
			mockServer *mock.RedfishMockServer
		)

		setupWithPerDeviceSecret := func(password string) {
			ctx = context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			var err error
			mockServer, err = mock.CreateMockRedfishServer("BF-24.10", password)
			Expect(err).NotTo(HaveOccurred())

			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice-cred",
					Namespace: testNamespace,
					UID:       types.UID("test-uid-cred"),
				},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP:   &bmcIP,
					BMCPort: &bmcPort,
				},
			}

			perDeviceSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      perDeviceSecretV1,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{
					"password": []byte(password),
				},
			}

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(perDeviceSecret).
				Build()

			reconciler = &DPUDeviceReconciler{
				Client:         k8sClient,
				RedfishClients: rfclient.NewProvider(k8sClient),
			}
		}

		setupWithSharedSecret := func(password string) {
			ctx = context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			var err error
			mockServer, err = mock.CreateMockRedfishServer("BF-24.10", password)
			Expect(err).NotTo(HaveOccurred())

			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice-cred",
					Namespace: testNamespace,
					UID:       types.UID("test-uid-cred"),
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP:   &bmcIP,
					BMCPort: &bmcPort,
				},
			}

			sharedSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sharedSecretName,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{
					"password": []byte(password),
				},
			}

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(sharedSecret).
				Build()

			reconciler = &DPUDeviceReconciler{
				Client:         k8sClient,
				RedfishClients: rfclient.NewProvider(k8sClient),
			}
		}

		AfterEach(func() {
			if mockServer != nil {
				mockServer.Stop()
			}
		})

		It("should set status.bmcCredentialSecretName to spec value after successful per-device auth", func() {
			setupWithPerDeviceSecret(testPassword)

			bmcAddress := dpuDevice.BMCAddress()
			_, err := reconciler.resolveAndAuthenticateBMC(ctx, dpuDevice, bmcAddress, false)
			Expect(err).NotTo(HaveOccurred())

			Expect(dpuDevice.Status.BMCCredentialSecretName).NotTo(BeNil())
			Expect(*dpuDevice.Status.BMCCredentialSecretName).To(Equal(perDeviceSecretV1))
		})

		It("should set status.bmcCredentialSecretName to bmc-shared-password after successful shared auth", func() {
			setupWithSharedSecret(testPassword)

			bmcAddress := dpuDevice.BMCAddress()
			_, err := reconciler.resolveAndAuthenticateBMC(ctx, dpuDevice, bmcAddress, false)
			Expect(err).NotTo(HaveOccurred())

			Expect(dpuDevice.Status.BMCCredentialSecretName).NotTo(BeNil())
			Expect(*dpuDevice.Status.BMCCredentialSecretName).To(Equal(sharedSecretName))
		})

		It("should not update status.bmcCredentialSecretName on credential resolution failure", func() {
			ctx = context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice-cred",
					Namespace: testNamespace,
					UID:       types.UID("test-uid-cred"),
				},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To("nonexistent-secret"),
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP: ptr.To("192.168.1.100"),
				},
			}

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				Build()

			reconciler = &DPUDeviceReconciler{Client: k8sClient, RedfishClients: rfclient.NewProvider(k8sClient)}

			bmcAddress := dpuDevice.BMCAddress()
			_, err := reconciler.resolveAndAuthenticateBMC(ctx, dpuDevice, bmcAddress, false)
			Expect(err).To(HaveOccurred())

			Expect(dpuDevice.Status.BMCCredentialSecretName).To(BeNil())
		})

		It("should set BMCCredentialsReady=True after successful authentication", func() {
			setupWithPerDeviceSecret(testPassword)

			bmcAddress := dpuDevice.BMCAddress()
			_, err := reconciler.resolveAndAuthenticateBMC(ctx, dpuDevice, bmcAddress, false)
			Expect(err).NotTo(HaveOccurred())

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionBMCCredentialsReady))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		})

		It("should set BMCCredentialsReady=False with CredentialsSecretNotFound when referenced secret missing", func() {
			ctx = context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice-cred",
					Namespace: testNamespace,
				},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To("nonexistent-secret"),
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP: ptr.To("192.168.1.100"),
				},
			}

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				Build()

			reconciler = &DPUDeviceReconciler{Client: k8sClient, RedfishClients: rfclient.NewProvider(k8sClient)}

			bmcAddress := dpuDevice.BMCAddress()
			_, err := reconciler.resolveAndAuthenticateBMC(ctx, dpuDevice, bmcAddress, false)
			Expect(err).To(HaveOccurred())

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionBMCCredentialsReady))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(provisioningv1.ReasonCredentialsSecretNotFound))
			Expect(condition.Message).To(ContainSubstring("not found"))
		})

		It("should set BMCCredentialsReady=False with CredentialsSecretInvalid when secret malformed", func() {
			ctx = context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			invalidSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      perDeviceSecretV1,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{
					"password": []byte(""),
				},
			}

			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice-cred",
					Namespace: testNamespace,
				},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP: ptr.To("192.168.1.100"),
				},
			}

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(invalidSecret).
				Build()

			reconciler = &DPUDeviceReconciler{Client: k8sClient, RedfishClients: rfclient.NewProvider(k8sClient)}

			bmcAddress := dpuDevice.BMCAddress()
			_, err := reconciler.resolveAndAuthenticateBMC(ctx, dpuDevice, bmcAddress, false)
			Expect(err).To(HaveOccurred())

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionBMCCredentialsReady))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(provisioningv1.ReasonCredentialsSecretInvalid))
			Expect(condition.Message).To(ContainSubstring("empty or missing"))
		})

		It("should set BMCCredentialsReady=False with BMCAuthenticationFailed when password rejected", func() {
			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice-cred",
					Namespace: testNamespace,
				},
			}

			reconciler = &DPUDeviceReconciler{}
			reconciler.setBMCCredentialsConditionFromError(dpuDevice, fmt.Errorf("the default BMC password has been changed and the given password is wrong"))

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionBMCCredentialsReady))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(provisioningv1.ReasonBMCAuthenticationFailed))
			Expect(condition.Message).To(ContainSubstring("password is wrong"))
		})

		It("should report a BMC that rejects the password as BMCAuthenticationFailed", func() {
			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dpudevice-rejected", Namespace: testNamespace},
			}

			reconciler = &DPUDeviceReconciler{}
			reconciler.setBMCCredentialsConditionFromError(dpuDevice,
				fmt.Errorf(`BMC rejected the password for account "root": the password is shorter than the minimum length`))

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionBMCCredentialsReady))
			Expect(condition.Reason).To(Equal(provisioningv1.ReasonBMCAuthenticationFailed))
		})

		It("should not report an unavailable BMC as BMCAuthenticationFailed", func() {
			// The Redfish client reports every status that is neither success nor 401 this way, so
			// a BMC that is still rebooting must not send the operator hunting for a bad password.
			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dpudevice-unavailable", Namespace: testNamespace},
			}

			reconciler = &DPUDeviceReconciler{}
			reconciler.setBMCCredentialsConditionFromError(dpuDevice, fmt.Errorf("unexpected BMC status: 503 Service Unavailable"))

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionBMCCredentialsReady))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).NotTo(Equal(provisioningv1.ReasonBMCAuthenticationFailed))
			Expect(condition.Message).To(ContainSubstring("503"))
		})
	})

	Context("CA trust bundle condition reasons", func() {
		It("should set CATrustBundleReady=False with CATrustBundleUnavailable when bundle ConfigMap is missing", func() {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				Build()

			reconciler := &DPUDeviceReconciler{
				Client:         k8sClient,
				RedfishClients: rfclient.NewProvider(k8sClient),
			}

			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-dpudevice-ca-unavailable",
					Namespace:  "test-namespace",
					Generation: 3,
				},
			}

			result, err := reconciler.reconcileCATrustBundle(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(5 * time.Second))

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceCATrustBundleReady))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(provisioningv1.ReasonCATrustBundleUnavailable))
			Expect(condition.Message).To(ContainSubstring("failed to get ConfigMap"))
			Expect(condition.ObservedGeneration).To(Equal(int64(3)))
		})

		It("should set CATrustBundleReady=False with CATrustBundleUnavailable when bundle-hash is missing", func() {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			caCrt, _, _, _, _ := testutils.CreateMTLSCerts("127.0.0.1")
			caTrustBundle := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      operatorv1.DefaultCATrustBundleConfigMapName,
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					CATrustBundleDataKey: string(caCrt),
				},
			}

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(caTrustBundle).
				Build()

			reconciler := &DPUDeviceReconciler{
				Client:         k8sClient,
				RedfishClients: rfclient.NewProvider(k8sClient),
			}

			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-dpudevice-ca-missing-generation",
					Namespace:  "test-namespace",
					Generation: 5,
				},
			}

			result, err := reconciler.reconcileCATrustBundle(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(5 * time.Second))

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceCATrustBundleReady))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(provisioningv1.ReasonCATrustBundleUnavailable))
			Expect(condition.Message).To(ContainSubstring(`is missing "bundle-hash"`))
			Expect(condition.ObservedGeneration).To(Equal(int64(5)))
		})

		It("should read the bundle from the configured ConfigMap name", func() {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			caCrt, _, _, _, _ := testutils.CreateMTLSCerts("127.0.0.1")
			caTrustBundle := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "enterprise-trust",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					CATrustBundleDataKey: string(caCrt),
				},
			}

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(caTrustBundle).
				Build()

			reconciler := &DPUDeviceReconciler{
				Client:                     k8sClient,
				CATrustBundleConfigMapName: "enterprise-trust",
			}

			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice-configured-bundle",
					Namespace: "test-namespace",
				},
			}

			result, err := reconciler.reconcileCATrustBundle(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(5 * time.Second))

			// Reaching the bundle-hash check proves the configured ConfigMap was read: the default
			// name does not exist in this client, so the Get would have failed instead.
			condition := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceCATrustBundleReady))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Reason).To(Equal(provisioningv1.ReasonCATrustBundleUnavailable))
			Expect(condition.Message).To(ContainSubstring("enterprise-trust"))
			Expect(condition.Message).To(ContainSubstring(`is missing "bundle-hash"`))
		})

		It("should not fall back to the default ConfigMap when a name is configured", func() {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			caCrt, _, _, _, _ := testutils.CreateMTLSCerts("127.0.0.1")
			defaultBundle := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      operatorv1.DefaultCATrustBundleConfigMapName,
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					CATrustBundleDataKey: string(caCrt),
					BundleHashDataKey:    "hash-of-the-default-bundle",
				},
			}

			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(defaultBundle).
				Build()

			reconciler := &DPUDeviceReconciler{
				Client:                     k8sClient,
				CATrustBundleConfigMapName: "enterprise-trust",
			}

			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice-no-default-fallback",
					Namespace: "test-namespace",
				},
			}

			result, err := reconciler.reconcileCATrustBundle(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(5 * time.Second))

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceCATrustBundleReady))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(provisioningv1.ReasonCATrustBundleUnavailable))
			Expect(condition.Message).To(ContainSubstring("enterprise-trust"))
			Expect(dpuDevice.Status.CATrustBundle).To(BeNil())
		})

		It("should write CATrustBundleSyncing reason on condition update", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-dpudevice-ca-syncing",
					Namespace:  "test-namespace",
					Generation: 7,
				},
			}

			setCATrustBundleCondition(
				dpuDevice,
				metav1.ConditionFalse,
				provisioningv1.ReasonCATrustBundleSyncing,
				"syncing BMC truststore with desired CA bundle",
			)

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceCATrustBundleReady))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(provisioningv1.ReasonCATrustBundleSyncing))
			Expect(condition.Message).To(Equal("syncing BMC truststore with desired CA bundle"))
			Expect(condition.ObservedGeneration).To(Equal(int64(7)))
		})
	})

	Context("CA trust bundle sync against a truststore at capacity", func() {
		// A BMC truststore holds ten certificates and refuses an eleventh rather than making room,
		// and nothing but this sync ever removes one. So a store filled with certificates the
		// bundle no longer names is the state the sync has to be able to leave, which it can only
		// do by deleting before it installs.
		It("frees the slots the bundle no longer names before installing into them", func() {
			ctx := context.Background()

			mockServer, err := mock.CreateMockRedfishServer("BF-24.10", "testpassword")
			Expect(err).NotTo(HaveOccurred())
			defer mockServer.Stop()

			staleCerts := make([]string, 0, mock.TruststoreCapacity)
			for i := 0; i < mock.TruststoreCapacity; i++ {
				staleCerts = append(staleCerts, string(generateUnrelatedServerCertPEM()))
			}
			mockServer.SeedTruststoreCerts(staleCerts...)
			Expect(mockServer.TruststoreCerts()).To(HaveLen(mock.TruststoreCapacity))

			scheme := runtime.NewScheme()
			Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
			Expect(corev1.AddToScheme(scheme)).To(Succeed())

			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())
			_, clientCrt, clientKey, _, _ := testutils.CreateMTLSCerts(bmcIP)

			desiredBundle := caTrustBundleWithClientCA(mockServer.GetServerCertPEM())
			caTrustBundle := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      operatorv1.DefaultCATrustBundleConfigMapName,
					Namespace: testNamespace,
				},
				Data: map[string]string{
					CATrustBundleDataKey: desiredBundle,
					BundleHashDataKey:    "desired-hash",
				},
			}
			clientSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpf-provisioning-redfish-client-secret",
					Namespace: testNamespace,
				},
				Type: corev1.SecretTypeTLS,
				Data: map[string][]byte{
					"tls.crt": clientCrt,
					"tls.key": clientKey,
				},
			}
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice-truststore-full",
					Namespace: testNamespace,
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP:   &bmcIP,
					BMCPort: &bmcPort,
				},
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice, caTrustBundle, clientSecret).
				Build()
			reconciler := &DPUDeviceReconciler{
				Client:         fakeClient,
				RedfishClients: rfclient.NewProvider(fakeClient),
			}

			_, err = reconciler.reconcileCATrustBundle(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceCATrustBundleReady))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			Expect(condition.Reason).To(Equal(provisioningv1.ReasonCATrustBundleSynced))
			Expect(dpuDevice.Status.CATrustBundle.ObservedBundleHash).To(HaveValue(Equal("desired-hash")))

			// What the BMC ends up holding is the bundle and nothing besides it.
			desiredFingerprints := map[string]struct{}{}
			desired, err := parseDesiredCATrustBundle(desiredBundle)
			Expect(err).NotTo(HaveOccurred())
			for _, cert := range desired {
				desiredFingerprints[cert.fingerprint] = struct{}{}
			}

			installed := mockServer.TruststoreCerts()
			Expect(installed).To(HaveLen(len(desiredFingerprints)))
			for _, certPEM := range installed {
				parsed, err := parseDesiredCATrustBundle(certPEM)
				Expect(err).NotTo(HaveOccurred())
				Expect(desiredFingerprints).To(HaveKey(parsed[0].fingerprint))
			}
		})
	})

	Context("reconcile credential lifecycle", func() {
		const (
			testDeviceName    = "test-dpudevice"
			perDeviceSecretV1 = "my-dpu-bmc-v1"
			perDeviceSecretV2 = "my-dpu-bmc-v2"
			sharedSecretName  = "bmc-shared-password"
			testPassword      = "testpassword"
		)

		var (
			reconciler *DPUDeviceReconciler
			dpuDevice  *provisioningv1.DPUDevice
			ctx        context.Context
			mockServer *mock.RedfishMockServer
			k8sClient  client.Client
		)

		buildScheme := func() *runtime.Scheme {
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)
			_ = operatorv1.AddToScheme(scheme)
			return scheme
		}

		newDPFOperatorConfig := func() *operatorv1.DPFOperatorConfig {
			return &operatorv1.DPFOperatorConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "dpfoperatorconfig",
					Namespace: testNamespace,
				},
				Spec: operatorv1.DPFOperatorConfigSpec{
					ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{
						InstallInterface: &operatorv1.ProvisioningInstallInterface{
							InstallViaRedfish: &operatorv1.InstallViaRedfish{},
						},
					},
				},
			}
		}

		newDPUNode := func() *provisioningv1.DPUNode {
			return &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: testNamespace,
				},
				Spec: provisioningv1.DPUNodeSpec{
					DPUs: []provisioningv1.DPURef{{Name: testDeviceName}},
				},
			}
		}

		newInitializedDPUDevice := func(bmcIP string, bmcPort uint32) *provisioningv1.DPUDevice {
			device := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testDeviceName,
					Namespace: testNamespace,
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP:   &bmcIP,
					BMCPort: &bmcPort,
				},
			}
			device.SetConditions([]metav1.Condition{
				{Type: "NodeAttached", Status: metav1.ConditionTrue, Reason: "Attached", LastTransitionTime: metav1.Now()},
				{Type: "Initialized", Status: metav1.ConditionTrue, Reason: "Initialized", LastTransitionTime: metav1.Now()},
				{Type: "Discovered", Status: metav1.ConditionTrue, Reason: "Discovered", LastTransitionTime: metav1.Now()},
			})
			return device
		}

		AfterEach(func() {
			if mockServer != nil {
				mockServer.Stop()
			}
		})

		It("should no-op when spec matches status and ensure BMCCredentialsReady=True", func() {
			ctx = context.Background()
			scheme := buildScheme()

			var err error
			mockServer, err = mock.CreateMockRedfishServer("BF-24.10", testPassword)
			Expect(err).NotTo(HaveOccurred())

			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			dpuDevice = newInitializedDPUDevice(bmcIP, bmcPort)
			dpuDevice.Spec.BMCCredentialSecretName = ptr.To(perDeviceSecretV1)
			dpuDevice.Status.BMCCredentialSecretName = ptr.To(perDeviceSecretV1)

			k8sClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice, newDPFOperatorConfig(), newDPUNode()).
				WithStatusSubresource(dpuDevice).
				Build()

			reconciler = &DPUDeviceReconciler{Client: k8sClient, RedfishClients: rfclient.NewProvider(k8sClient)}

			_, err = reconciler.reconcile(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			Expect(*dpuDevice.Status.BMCCredentialSecretName).To(Equal(perDeviceSecretV1))
			cond := findCondition(dpuDevice, string(provisioningv1.ConditionBMCCredentialsReady))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceReady)).Status).To(Equal(metav1.ConditionTrue))
		})

		It("should recover BMCCredentialsReady after ModeSwitchNotAllowed is resolved", func() {
			ctx = context.Background()
			scheme := buildScheme()

			var err error
			mockServer, err = mock.CreateMockRedfishServer("BF-24.10", testPassword)
			Expect(err).NotTo(HaveOccurred())

			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			dpuDevice = newInitializedDPUDevice(bmcIP, bmcPort)
			dpuDevice.Spec.BMCCredentialSecretName = ptr.To(perDeviceSecretV1)
			dpuDevice.Status.BMCCredentialSecretName = ptr.To(perDeviceSecretV1)
			dpuDevice.SetConditions(append(dpuDevice.GetConditions(), metav1.Condition{
				Type:               string(provisioningv1.ConditionBMCCredentialsReady),
				Status:             metav1.ConditionFalse,
				Reason:             string(provisioningv1.ReasonModeSwitchNotAllowed),
				Message:            "Switching from per-device to shared credentials is not allowed.",
				LastTransitionTime: metav1.Now(),
			}))

			k8sClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice, newDPFOperatorConfig(), newDPUNode()).
				WithStatusSubresource(dpuDevice).
				Build()

			reconciler = &DPUDeviceReconciler{Client: k8sClient, RedfishClients: rfclient.NewProvider(k8sClient)}

			_, err = reconciler.reconcile(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			cond := findCondition(dpuDevice, string(provisioningv1.ConditionBMCCredentialsReady))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		})

		It("should set BMCCredentialsReady=False when per-device secret is already used by another device", func() {
			ctx = context.Background()
			scheme := buildScheme()

			var err error
			mockServer, err = mock.CreateMockRedfishServer("BF-24.10", testPassword)
			Expect(err).NotTo(HaveOccurred())

			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			dpuDevice = newInitializedDPUDevice(bmcIP, bmcPort)
			dpuDevice.Spec.BMCCredentialSecretName = ptr.To(perDeviceSecretV1)

			otherDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "other-dpudevice",
					Namespace: testNamespace,
				},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}

			k8sClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice, otherDevice, newDPFOperatorConfig(), newDPUNode()).
				WithStatusSubresource(dpuDevice).
				Build()

			reconciler = &DPUDeviceReconciler{Client: k8sClient, RedfishClients: rfclient.NewProvider(k8sClient)}

			result, err := reconciler.reconcile(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(30 * time.Second))

			cond := findCondition(dpuDevice, string(provisioningv1.ConditionBMCCredentialsReady))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(provisioningv1.ReasonSharedCredentialSecretNotAllowed))
			Expect(cond.Message).To(ContainSubstring(perDeviceSecretV1))
			Expect(cond.Message).To(ContainSubstring("other-dpudevice"))
			Expect(cond.Message).To(ContainSubstring("must not be shared"))
			Expect(dpuDevice.Status.BMCCredentialSecretName).To(BeNil())
		})

		It("should keep BMCCredentialsReady for an established owner when a peer shares the secret", func() {
			ctx = context.Background()
			scheme := buildScheme()

			var err error
			mockServer, err = mock.CreateMockRedfishServer("BF-24.10", testPassword)
			Expect(err).NotTo(HaveOccurred())

			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			dpuDevice = newInitializedDPUDevice(bmcIP, bmcPort)
			dpuDevice.Spec.BMCCredentialSecretName = ptr.To(perDeviceSecretV1)
			dpuDevice.Status.BMCCredentialSecretName = ptr.To(perDeviceSecretV1)

			otherDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "other-dpudevice",
					Namespace: testNamespace,
				},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}

			k8sClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice, otherDevice, newDPFOperatorConfig(), newDPUNode()).
				WithStatusSubresource(dpuDevice).
				Build()

			reconciler = &DPUDeviceReconciler{Client: k8sClient, RedfishClients: rfclient.NewProvider(k8sClient)}

			_, err = reconciler.reconcile(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			cond := findCondition(dpuDevice, string(provisioningv1.ConditionBMCCredentialsReady))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			Expect(*dpuDevice.Status.BMCCredentialSecretName).To(Equal(perDeviceSecretV1))
		})

		It("should adopt per-device credential when status is nil - first adoption", func() {
			ctx = context.Background()
			scheme := buildScheme()

			var err error
			mockServer, err = mock.CreateMockRedfishServer("BF-24.10", testPassword)
			Expect(err).NotTo(HaveOccurred())

			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			dpuDevice = newInitializedDPUDevice(bmcIP, bmcPort)
			dpuDevice.Spec.BMCCredentialSecretName = ptr.To(perDeviceSecretV1)
			dpuDevice.Status.BMCCredentialSecretName = nil

			perDeviceSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      perDeviceSecretV1,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{"password": []byte(testPassword)},
			}

			k8sClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice, newDPFOperatorConfig(), newDPUNode(), perDeviceSecret).
				WithStatusSubresource(dpuDevice).
				Build()

			reconciler = &DPUDeviceReconciler{Client: k8sClient, RedfishClients: rfclient.NewProvider(k8sClient)}

			_, err = reconciler.reconcile(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			Expect(dpuDevice.Status.BMCCredentialSecretName).NotTo(BeNil())
			Expect(*dpuDevice.Status.BMCCredentialSecretName).To(Equal(perDeviceSecretV1))

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionBMCCredentialsReady))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionTrue))

			updated := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, updated)).To(Succeed())
			Expect(updated.Finalizers).To(ContainElement(provisioningv1.BMCCredentialFinalizer))

			Expect(controllerutil.ContainsFinalizer(dpuDevice, provisioningv1.BMCCredentialFinalizer)).To(BeTrue(),
				"DPUDevice should have BMCCredentialFinalizer to ensure cleanup on deletion")
		})

		It("should rotate password when spec differs from status", func() {
			ctx = context.Background()
			scheme := buildScheme()

			var err error
			mockServer, err = mock.CreateMockRedfishServer("BF-24.10", testPassword)
			Expect(err).NotTo(HaveOccurred())

			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			dpuDevice = newInitializedDPUDevice(bmcIP, bmcPort)
			dpuDevice.Spec.BMCCredentialSecretName = ptr.To(perDeviceSecretV2)
			dpuDevice.Status.BMCCredentialSecretName = ptr.To(perDeviceSecretV1)

			oldSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:       perDeviceSecretV1,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BMCCredentialFinalizer},
				},
				Data: map[string][]byte{"password": []byte(testPassword)},
			}
			newSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      perDeviceSecretV2,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{"password": []byte(testPassword)},
			}

			k8sClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice, newDPFOperatorConfig(), newDPUNode(), oldSecret, newSecret).
				WithStatusSubresource(dpuDevice).
				Build()

			reconciler = &DPUDeviceReconciler{Client: k8sClient, RedfishClients: rfclient.NewProvider(k8sClient)}

			_, err = reconciler.reconcile(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			Expect(*dpuDevice.Status.BMCCredentialSecretName).To(Equal(perDeviceSecretV2))

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionBMCCredentialsReady))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionTrue))

			updatedOld := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, updatedOld)).To(Succeed())
			Expect(updatedOld.Finalizers).NotTo(ContainElement(provisioningv1.BMCCredentialFinalizer))

			updatedNew := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV2, Namespace: testNamespace}, updatedNew)).To(Succeed())
			Expect(updatedNew.Finalizers).To(ContainElement(provisioningv1.BMCCredentialFinalizer))
		})

		It("should return error when referenced secret does not exist during adoption", func() {
			ctx = context.Background()
			scheme := buildScheme()

			var err error
			mockServer, err = mock.CreateMockRedfishServer("BF-24.10", testPassword)
			Expect(err).NotTo(HaveOccurred())

			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			dpuDevice = newInitializedDPUDevice(bmcIP, bmcPort)
			dpuDevice.Spec.BMCCredentialSecretName = ptr.To("nonexistent-secret")
			dpuDevice.Status.BMCCredentialSecretName = nil

			k8sClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice, newDPFOperatorConfig(), newDPUNode()).
				WithStatusSubresource(dpuDevice).
				Build()

			reconciler = &DPUDeviceReconciler{Client: k8sClient, RedfishClients: rfclient.NewProvider(k8sClient)}

			_, err = reconciler.reconcile(ctx, dpuDevice)
			Expect(err).To(HaveOccurred())

			condition := findCondition(dpuDevice, string(provisioningv1.ConditionBMCCredentialsReady))
			Expect(condition).NotTo(BeNil())
			Expect(condition.Status).To(Equal(metav1.ConditionFalse))
			Expect(condition.Reason).To(Equal(provisioningv1.ReasonCredentialsSecretNotFound))

			Expect(dpuDevice.Status.BMCCredentialSecretName).To(BeNil())
		})

		It("should return error when old secret missing during rotation", func() {
			ctx = context.Background()
			scheme := buildScheme()

			var err error
			mockServer, err = mock.CreateMockRedfishServer("BF-24.10", testPassword)
			Expect(err).NotTo(HaveOccurred())

			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			dpuDevice = newInitializedDPUDevice(bmcIP, bmcPort)
			dpuDevice.Spec.BMCCredentialSecretName = ptr.To(perDeviceSecretV2)
			dpuDevice.Status.BMCCredentialSecretName = ptr.To(perDeviceSecretV1)

			newSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      perDeviceSecretV2,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{"password": []byte(testPassword)},
			}

			k8sClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice, newDPFOperatorConfig(), newDPUNode(), newSecret).
				WithStatusSubresource(dpuDevice).
				Build()

			reconciler = &DPUDeviceReconciler{Client: k8sClient, RedfishClients: rfclient.NewProvider(k8sClient)}

			_, err = reconciler.reconcile(ctx, dpuDevice)
			Expect(err).To(HaveOccurred())

			Expect(*dpuDevice.Status.BMCCredentialSecretName).To(Equal(perDeviceSecretV1))
		})

		It("should rotate from shared to per-device secret", func() {
			ctx = context.Background()
			scheme := buildScheme()

			var err error
			mockServer, err = mock.CreateMockRedfishServer("BF-24.10", testPassword)
			Expect(err).NotTo(HaveOccurred())

			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			dpuDevice = newInitializedDPUDevice(bmcIP, bmcPort)
			dpuDevice.Spec.BMCCredentialSecretName = ptr.To(perDeviceSecretV1)
			dpuDevice.Status.BMCCredentialSecretName = ptr.To(sharedSecretName)

			sharedSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: sharedSecretName, Namespace: testNamespace},
				Data:       map[string][]byte{"password": []byte(testPassword)},
			}
			perDeviceSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: perDeviceSecretV1, Namespace: testNamespace},
				Data:       map[string][]byte{"password": []byte(testPassword)},
			}

			k8sClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice, newDPFOperatorConfig(), newDPUNode(), sharedSecret, perDeviceSecret).
				WithStatusSubresource(dpuDevice).
				Build()

			reconciler = &DPUDeviceReconciler{Client: k8sClient, RedfishClients: rfclient.NewProvider(k8sClient)}

			_, err = reconciler.reconcile(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			Expect(*dpuDevice.Status.BMCCredentialSecretName).To(Equal(perDeviceSecretV1))

			updated := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, updated)).To(Succeed())
			Expect(updated.Finalizers).To(ContainElement(provisioningv1.BMCCredentialFinalizer))
		})
	})

	Context("isModeSwitchAllowed", func() {
		const (
			perDeviceSecretV1 = "my-dpu-bmc-v1"
			perDeviceSecretV2 = "my-dpu-bmc-v2"
			sharedSecretName  = "bmc-shared-password"
		)

		var reconciler *DPUDeviceReconciler

		BeforeEach(func() {
			reconciler = &DPUDeviceReconciler{}
		})

		It("should return true when status.bmcCredentialSecretName is nil", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				Status: provisioningv1.DPUDeviceStatus{
					BMCCredentialSecretName: nil,
				},
			}
			Expect(reconciler.isModeSwitchAllowed(dpuDevice)).To(BeTrue())
		})

		It("should return true when status is shared (bmc-shared-password)", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				Status: provisioningv1.DPUDeviceStatus{
					BMCCredentialSecretName: ptr.To(sharedSecretName),
				},
			}
			Expect(reconciler.isModeSwitchAllowed(dpuDevice)).To(BeTrue())
		})

		It("should return false when switching from per-device to nil", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: nil,
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}
			Expect(reconciler.isModeSwitchAllowed(dpuDevice)).To(BeFalse())
		})

		It("should return false when switching from per-device to empty string", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(""),
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}
			Expect(reconciler.isModeSwitchAllowed(dpuDevice)).To(BeFalse())
		})

		It("should return false when switching from per-device to bmc-shared-password", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(sharedSecretName),
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}
			Expect(reconciler.isModeSwitchAllowed(dpuDevice)).To(BeFalse())
		})

		It("should return true when rotating from per-device v1 to v2", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV2),
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}
			Expect(reconciler.isModeSwitchAllowed(dpuDevice)).To(BeTrue())
		})

		It("should return true when switching from shared to per-device", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCCredentialSecretName: ptr.To(sharedSecretName),
				},
			}
			Expect(reconciler.isModeSwitchAllowed(dpuDevice)).To(BeTrue())
		})

		It("should return true when spec matches status (no change)", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}
			Expect(reconciler.isModeSwitchAllowed(dpuDevice)).To(BeTrue())
		})
	})

	Context("findOtherDeviceUsingBMCCredentialSecret", func() {
		const (
			perDeviceSecretV1 = "my-dpu-bmc-v1"
			perDeviceSecretV2 = "my-dpu-bmc-v2"
			sharedSecretName  = "bmc-shared-password"
		)

		var (
			reconciler *DPUDeviceReconciler
			ctx        context.Context
			fakeClient client.Client
		)

		BeforeEach(func() {
			ctx = context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)

			fakeClient = fake.NewClientBuilder().WithScheme(scheme).Build()
			reconciler = &DPUDeviceReconciler{Client: fakeClient, RedfishClients: rfclient.NewProvider(fakeClient)}
		})

		It("should return nil when no credential secret is set", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "device-a", Namespace: testNamespace},
			}
			other, err := reconciler.findOtherDeviceUsingBMCCredentialSecret(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())
			Expect(other).To(BeNil())
		})

		It("should return nil when using the shared bmc-shared-password secret", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "device-a", Namespace: testNamespace},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(sharedSecretName),
				},
			}
			otherDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "device-b", Namespace: testNamespace},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(sharedSecretName),
				},
			}
			Expect(fakeClient.Create(ctx, otherDevice)).To(Succeed())

			other, err := reconciler.findOtherDeviceUsingBMCCredentialSecret(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())
			Expect(other).To(BeNil())
		})

		It("should return the other device when the per-device secret is already referenced", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "device-a", Namespace: testNamespace},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}
			otherDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "device-b", Namespace: testNamespace},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}
			Expect(fakeClient.Create(ctx, otherDevice)).To(Succeed())

			other, err := reconciler.findOtherDeviceUsingBMCCredentialSecret(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())
			Expect(other).NotTo(BeNil())
			Expect(other.Name).To(Equal("device-b"))
		})

		It("should return nil when devices use different per-device secrets", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "device-a", Namespace: testNamespace},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}
			otherDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "device-b", Namespace: testNamespace},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV2),
				},
			}
			Expect(fakeClient.Create(ctx, otherDevice)).To(Succeed())

			other, err := reconciler.findOtherDeviceUsingBMCCredentialSecret(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())
			Expect(other).To(BeNil())
		})

		DescribeTable("should return the other device while it still uses the secret outside its spec",
			func(otherStatus provisioningv1.DPUDeviceStatus) {
				dpuDevice := &provisioningv1.DPUDevice{
					ObjectMeta: metav1.ObjectMeta{Name: "device-a", Namespace: testNamespace},
					Spec: provisioningv1.DPUDeviceSpec{
						BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
					},
				}
				// device-b has moved its spec to v2, but still uses v1.
				otherDevice := &provisioningv1.DPUDevice{
					ObjectMeta: metav1.ObjectMeta{Name: "device-b", Namespace: testNamespace},
					Spec: provisioningv1.DPUDeviceSpec{
						BMCCredentialSecretName: ptr.To(perDeviceSecretV2),
					},
					Status: otherStatus,
				}
				Expect(fakeClient.Create(ctx, otherDevice)).To(Succeed())

				other, err := reconciler.findOtherDeviceUsingBMCCredentialSecret(ctx, dpuDevice)
				Expect(err).NotTo(HaveOccurred())
				Expect(other).NotTo(BeNil())
				Expect(other.Name).To(Equal("device-b"))
			},
			Entry("its status still names the secret, during its rotation", provisioningv1.DPUDeviceStatus{
				BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
			}),
			Entry("its UEFI still holds the secret's uefiPassword", provisioningv1.DPUDeviceStatus{
				BMCCredentialSecretName: ptr.To(perDeviceSecretV2),
				UEFIPasswordSecretName:  ptr.To(perDeviceSecretV1),
			}),
			Entry("a change to the secret's uefiPassword waits for a reboot", provisioningv1.DPUDeviceStatus{
				BMCCredentialSecretName:      ptr.To(perDeviceSecretV2),
				UEFIPasswordStagedSecretName: ptr.To(perDeviceSecretV1),
			}),
		)
	})

	Context("credential finalizer management", func() {
		const (
			perDeviceSecretV1 = "my-dpu-bmc-v1"
			perDeviceSecretV2 = "my-dpu-bmc-v2"
			sharedSecretName  = "bmc-shared-password"
		)

		var (
			reconciler *DPUDeviceReconciler
			ctx        context.Context
			fakeClient client.Client
		)

		BeforeEach(func() {
			ctx = context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				Build()

			reconciler = &DPUDeviceReconciler{
				Client:         fakeClient,
				RedfishClients: rfclient.NewProvider(fakeClient),
			}
		})

		It("should add finalizer to per-device secret", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      perDeviceSecretV1,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{"password": []byte("pass")},
			}
			Expect(fakeClient.Create(ctx, secret)).To(Succeed())

			err := reconciler.ensureCredentialFinalizer(ctx, testNamespace, perDeviceSecretV1)
			Expect(err).NotTo(HaveOccurred())

			updated := &corev1.Secret{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, updated)).To(Succeed())
			Expect(updated.Finalizers).To(ContainElement(provisioningv1.BMCCredentialFinalizer))
		})

		It("should set secret to immutable when adding finalizer", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      perDeviceSecretV1,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{"password": []byte("pass")},
			}
			Expect(fakeClient.Create(ctx, secret)).To(Succeed())

			err := reconciler.ensureCredentialFinalizer(ctx, testNamespace, perDeviceSecretV1)
			Expect(err).NotTo(HaveOccurred())

			updated := &corev1.Secret{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, updated)).To(Succeed())
			Expect(updated.Immutable).NotTo(BeNil())
			Expect(*updated.Immutable).To(BeTrue())
		})

		It("should not duplicate finalizer if already present", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:       perDeviceSecretV1,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BMCCredentialFinalizer},
				},
				Data: map[string][]byte{"password": []byte("pass")},
			}
			Expect(fakeClient.Create(ctx, secret)).To(Succeed())

			err := reconciler.ensureCredentialFinalizer(ctx, testNamespace, perDeviceSecretV1)
			Expect(err).NotTo(HaveOccurred())

			updated := &corev1.Secret{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, updated)).To(Succeed())
			count := 0
			for _, f := range updated.Finalizers {
				if f == provisioningv1.BMCCredentialFinalizer {
					count++
				}
			}
			Expect(count).To(Equal(1))
		})

		It("should remove finalizer from secret", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:       perDeviceSecretV1,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BMCCredentialFinalizer},
				},
				Data: map[string][]byte{"password": []byte("pass")},
			}
			Expect(fakeClient.Create(ctx, secret)).To(Succeed())

			err := reconciler.removeCredentialFinalizer(ctx, testNamespace, perDeviceSecretV1)
			Expect(err).NotTo(HaveOccurred())

			updated := &corev1.Secret{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, updated)).To(Succeed())
			Expect(updated.Finalizers).NotTo(ContainElement(provisioningv1.BMCCredentialFinalizer))
		})

		It("should not error when removing finalizer from nonexistent secret", func() {
			err := reconciler.removeCredentialFinalizer(ctx, testNamespace, "nonexistent-secret")
			Expect(err).NotTo(HaveOccurred())
		})

		It("should move finalizer from old to new secret during rotation", func() {
			oldSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:       perDeviceSecretV1,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BMCCredentialFinalizer},
				},
				Data: map[string][]byte{"password": []byte("old-pass")},
			}
			newSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      perDeviceSecretV2,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{"password": []byte("new-pass")},
			}
			Expect(fakeClient.Create(ctx, oldSecret)).To(Succeed())
			Expect(fakeClient.Create(ctx, newSecret)).To(Succeed())

			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "rotating-device", Namespace: testNamespace},
			}

			err := reconciler.moveCredentialFinalizer(ctx, dpuDevice, perDeviceSecretV1, perDeviceSecretV2)
			Expect(err).NotTo(HaveOccurred())

			updatedOld := &corev1.Secret{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, updatedOld)).To(Succeed())
			Expect(updatedOld.Finalizers).NotTo(ContainElement(provisioningv1.BMCCredentialFinalizer))

			updatedNew := &corev1.Secret{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV2, Namespace: testNamespace}, updatedNew)).To(Succeed())
			Expect(updatedNew.Finalizers).To(ContainElement(provisioningv1.BMCCredentialFinalizer))
		})

		It("should keep old secret finalizer when the new secret cannot be protected", func() {
			oldSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:       perDeviceSecretV1,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BMCCredentialFinalizer},
				},
				Data: map[string][]byte{"password": []byte("old-pass")},
			}
			Expect(fakeClient.Create(ctx, oldSecret)).To(Succeed())

			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "rotating-device",
					Namespace: testNamespace,
				},
			}

			err := reconciler.moveCredentialFinalizer(ctx, dpuDevice, perDeviceSecretV1, perDeviceSecretV2)
			Expect(err).To(HaveOccurred())

			updatedOld := &corev1.Secret{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, updatedOld)).To(Succeed())
			Expect(updatedOld.Finalizers).To(ContainElement(provisioningv1.BMCCredentialFinalizer))
		})

		It("should keep old secret finalizer during rotation when another device still references it", func() {
			oldSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:       perDeviceSecretV1,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BMCCredentialFinalizer},
				},
				Data: map[string][]byte{"password": []byte("old-pass")},
			}
			newSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      perDeviceSecretV2,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{"password": []byte("new-pass")},
			}
			Expect(fakeClient.Create(ctx, oldSecret)).To(Succeed())
			Expect(fakeClient.Create(ctx, newSecret)).To(Succeed())

			rotating := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "rotating-device", Namespace: testNamespace},
			}
			peer := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "peer-device", Namespace: testNamespace},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}
			Expect(fakeClient.Create(ctx, peer)).To(Succeed())

			Expect(reconciler.moveCredentialFinalizer(ctx, rotating, perDeviceSecretV1, perDeviceSecretV2)).To(Succeed())

			updatedOld := &corev1.Secret{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, updatedOld)).To(Succeed())
			Expect(updatedOld.Finalizers).To(ContainElement(provisioningv1.BMCCredentialFinalizer))

			updatedNew := &corev1.Secret{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV2, Namespace: testNamespace}, updatedNew)).To(Succeed())
			Expect(updatedNew.Finalizers).To(ContainElement(provisioningv1.BMCCredentialFinalizer))
		})

		It("should skip finalizer operations for bmc-shared-password", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace},
			}

			newSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      perDeviceSecretV1,
					Namespace: testNamespace,
				},
				Data: map[string][]byte{"password": []byte("pass")},
			}
			Expect(fakeClient.Create(ctx, newSecret)).To(Succeed())

			err := reconciler.moveCredentialFinalizer(ctx, dpuDevice, sharedSecretName, perDeviceSecretV1)
			Expect(err).NotTo(HaveOccurred())

			updatedNew := &corev1.Secret{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, updatedNew)).To(Succeed())
			Expect(updatedNew.Finalizers).To(ContainElement(provisioningv1.BMCCredentialFinalizer))
		})

		It("should clean up finalizer on DPUDevice deletion with per-device secret", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:       perDeviceSecretV1,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BMCCredentialFinalizer},
				},
				Data: map[string][]byte{"password": []byte("pass")},
			}
			Expect(fakeClient.Create(ctx, secret)).To(Succeed())

			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace},
				Status: provisioningv1.DPUDeviceStatus{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}

			err := reconciler.cleanupCredentialFinalizer(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			updated := &corev1.Secret{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, updated)).To(Succeed())
			Expect(updated.Finalizers).NotTo(ContainElement(provisioningv1.BMCCredentialFinalizer))
		})

		It("should clean up both secrets when deleted during an interrupted rotation", func() {
			for _, name := range []string{perDeviceSecretV1, perDeviceSecretV2} {
				Expect(fakeClient.Create(ctx, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:       name,
						Namespace:  testNamespace,
						Finalizers: []string{provisioningv1.BMCCredentialFinalizer},
					},
					Data: map[string][]byte{"password": []byte("pass")},
				})).To(Succeed())
			}

			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "rotating-device",
					Namespace: testNamespace,
				},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV2),
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}

			Expect(reconciler.cleanupCredentialFinalizer(ctx, dpuDevice)).To(Succeed())

			for _, name := range []string{perDeviceSecretV1, perDeviceSecretV2} {
				updated := &corev1.Secret{}
				Expect(fakeClient.Get(ctx, types.NamespacedName{Name: name, Namespace: testNamespace}, updated)).To(Succeed())
				Expect(updated.Finalizers).NotTo(ContainElement(provisioningv1.BMCCredentialFinalizer), name)
			}
		})

		It("should keep the finalizer when another DPUDevice still references the secret", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:       perDeviceSecretV1,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BMCCredentialFinalizer},
				},
				Data: map[string][]byte{"password": []byte("pass")},
			}
			Expect(fakeClient.Create(ctx, secret)).To(Succeed())

			deviceA := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "device-a", Namespace: testNamespace},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}
			deviceB := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "device-b", Namespace: testNamespace},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}
			Expect(fakeClient.Create(ctx, deviceA)).To(Succeed())
			Expect(fakeClient.Create(ctx, deviceB)).To(Succeed())

			Expect(reconciler.cleanupCredentialFinalizer(ctx, deviceA)).To(Succeed())

			updated := &corev1.Secret{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, updated)).To(Succeed())
			Expect(updated.Finalizers).To(ContainElement(provisioningv1.BMCCredentialFinalizer),
				"finalizer must remain while device-b still references the secret")
		})

		It("should remove the finalizer once the last referencing DPUDevice is deleted", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:       perDeviceSecretV1,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BMCCredentialFinalizer},
				},
				Data: map[string][]byte{"password": []byte("pass")},
			}
			Expect(fakeClient.Create(ctx, secret)).To(Succeed())

			deviceA := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "device-a", Namespace: testNamespace},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}
			otherDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "device-b", Namespace: testNamespace},
				Spec: provisioningv1.DPUDeviceSpec{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV2),
				},
			}
			Expect(fakeClient.Create(ctx, deviceA)).To(Succeed())
			Expect(fakeClient.Create(ctx, otherDevice)).To(Succeed())

			Expect(reconciler.cleanupCredentialFinalizer(ctx, deviceA)).To(Succeed())

			updated := &corev1.Secret{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, updated)).To(Succeed())
			Expect(updated.Finalizers).NotTo(ContainElement(provisioningv1.BMCCredentialFinalizer))
		})

		It("should not error on DPUDevice deletion with shared secret", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace},
				Status: provisioningv1.DPUDeviceStatus{
					BMCCredentialSecretName: ptr.To(sharedSecretName),
				},
			}

			err := reconciler.cleanupCredentialFinalizer(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should not error on DPUDevice deletion with nil status secret name", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace},
				Status:     provisioningv1.DPUDeviceStatus{},
			}

			err := reconciler.cleanupCredentialFinalizer(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should remove finalizer from secret in Terminating state", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:       perDeviceSecretV1,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BMCCredentialFinalizer},
				},
				Data: map[string][]byte{"password": []byte("pass")},
			}
			Expect(fakeClient.Create(ctx, secret)).To(Succeed())

			Expect(fakeClient.Delete(ctx, secret)).To(Succeed())

			deleting := &corev1.Secret{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, deleting)).To(Succeed())
			Expect(deleting.DeletionTimestamp.IsZero()).To(BeFalse(), "secret should have a deletion timestamp")
			Expect(deleting.Finalizers).To(ContainElement(provisioningv1.BMCCredentialFinalizer),
				"finalizer should still be present before cleanup")

			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace},
				Status: provisioningv1.DPUDeviceStatus{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
				},
			}

			err := reconciler.cleanupCredentialFinalizer(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			finalSecret := &corev1.Secret{}
			err = fakeClient.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, finalSecret)
			Expect(apierrors.IsNotFound(err)).To(BeTrue(),
				"secret should be gone after finalizer removal since it was already marked for deletion")
		})

		It("should remove BMCCredentialFinalizer from DPUDevice on deletion via Reconcile", func() {
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:       perDeviceSecretV1,
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BMCCredentialFinalizer},
				},
				Data: map[string][]byte{"password": []byte("pass")},
			}

			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-dpudevice",
					Namespace:  testNamespace,
					Finalizers: []string{provisioningv1.BMCCredentialFinalizer},
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCCredentialSecretName: ptr.To(perDeviceSecretV1),
					BMCIP:                   ptr.To("192.0.2.30"),
					BMCPort:                 ptr.To(uint32(443)),
				},
			}

			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)

			cl := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(secret, dpuDevice).
				WithStatusSubresource(dpuDevice).
				Build()

			recorder := &retireRecorder{ClientProvider: rfclient.NewProvider(cl)}
			r := &DPUDeviceReconciler{Client: cl, RedfishClients: recorder}

			// Simulate deletion by setting DeletionTimestamp
			Expect(cl.Delete(ctx, dpuDevice)).To(Succeed())

			// Reconcile should clean up both finalizers
			result, err := r.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Name: "test-dpudevice", Namespace: testNamespace},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))
			// The deleted device's cached clients do not outlive it.
			Expect(recorder.retired).To(ConsistOf("https://192.0.2.30:443"))

			// Secret should have its finalizer removed
			updatedSecret := &corev1.Secret{}
			Expect(cl.Get(ctx, types.NamespacedName{Name: perDeviceSecretV1, Namespace: testNamespace}, updatedSecret)).To(Succeed())
			Expect(updatedSecret.Finalizers).NotTo(ContainElement(provisioningv1.BMCCredentialFinalizer))

			// DPUDevice should have its finalizer removed
			updatedDevice := &provisioningv1.DPUDevice{}
			err = cl.Get(ctx, types.NamespacedName{Name: "test-dpudevice", Namespace: testNamespace}, updatedDevice)
			if err == nil {
				Expect(controllerutil.ContainsFinalizer(updatedDevice, provisioningv1.BMCCredentialFinalizer)).To(BeFalse(),
					"BMCCredentialFinalizer should be removed from DPUDevice after deletion reconcile")
			}
		})
	})

	Context("certNotAfter", func() {
		It("returns the NotAfter of a valid certificate", func() {
			_, certPEM, _, _, _ := testutils.CreateMTLSCerts("127.0.0.1")

			notAfter, err := certNotAfter(string(certPEM))
			Expect(err).NotTo(HaveOccurred())
			Expect(notAfter.IsZero()).To(BeFalse())
			Expect(notAfter.After(time.Now())).To(BeTrue())
		})

		It("fails when the input contains no PEM block", func() {
			_, err := certNotAfter("not a pem")
			Expect(err).To(MatchError(ContainSubstring("no PEM block")))
		})

		It("fails when the PEM block is not a parseable certificate", func() {
			notACert := "-----BEGIN CERTIFICATE-----\naGVsbG8=\n-----END CERTIFICATE-----\n"
			_, err := certNotAfter(notACert)
			Expect(err).To(MatchError(ContainSubstring("failed to parse certificate")))
		})
	})

	Context("requeueUntil", func() {
		It("floors the requeue at minServerCertRequeue when the renew boundary is past", func() {
			// Already expired: time until the renew boundary is negative.
			Expect(requeueUntil(time.Now().Add(-time.Hour), defaultBMCServerCertRenewBefore)).To(Equal(minServerCertRequeue))
		})

		It("caps the requeue at maxServerCertRequeue for far-future certificates", func() {
			Expect(requeueUntil(time.Now().Add(serverCertDuration), defaultBMCServerCertRenewBefore)).To(Equal(maxServerCertRequeue))
		})

		It("returns the time until the renew boundary when within bounds", func() {
			// Renew boundary ~2h out (renewBefore zero): between min (1m) and max (24h).
			got := requeueUntil(time.Now().Add(2*time.Hour), 0)
			Expect(got).To(BeNumerically(">", minServerCertRequeue))
			Expect(got).To(BeNumerically("<", maxServerCertRequeue))
		})
	})

	Context("bmcServerCertRenewBefore", func() {
		It("falls back to the default when config is nil", func() {
			Expect(bmcServerCertRenewBefore(nil)).To(Equal(defaultBMCServerCertRenewBefore))
		})

		It("honors a configured value", func() {
			cfg := &operatorv1.DPFOperatorConfig{
				Spec: operatorv1.DPFOperatorConfigSpec{
					ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{
						BMCServerCertRenewBefore: &metav1.Duration{Duration: 100 * time.Hour},
					},
				},
			}
			Expect(bmcServerCertRenewBefore(cfg)).To(Equal(100 * time.Hour))
		})

		It("clamps a zero value to half the cert duration", func() {
			cfg := &operatorv1.DPFOperatorConfig{
				Spec: operatorv1.DPFOperatorConfigSpec{
					ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{
						BMCServerCertRenewBefore: &metav1.Duration{Duration: 0},
					},
				},
			}
			Expect(bmcServerCertRenewBefore(cfg)).To(Equal(serverCertDuration / 2))
		})

		It("clamps a value >= the cert duration to half the cert duration", func() {
			cfg := &operatorv1.DPFOperatorConfig{
				Spec: operatorv1.DPFOperatorConfigSpec{
					ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{
						BMCServerCertRenewBefore: &metav1.Duration{Duration: serverCertDuration + time.Hour},
					},
				},
			}
			Expect(bmcServerCertRenewBefore(cfg)).To(Equal(serverCertDuration / 2))
		})
	})

	Context("installIssuedServerCert", func() {
		var (
			ctx       context.Context
			dpuDevice *provisioningv1.DPUDevice
		)

		BeforeEach(func() {
			ctx = context.Background()
			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dpudevice", Namespace: testNamespace},
			}
		})

		It("errors when the CertificateRequest vanished mid-rotation", func() {
			reconciler := &DPUDeviceReconciler{}
			cr := newServerCertRequest(dpuDevice)

			// mtlsClient is nil because it must not be used on this path.
			result, err := reconciler.installIssuedServerCert(context.Background(), nil, cr, apierrors.NewNotFound(schema.GroupResource{}, cr.GetName()))
			Expect(result).To(BeNil())
			Expect(err).To(MatchError(errServerCertRequestMissing))
		})

		It("returns errCertRequestPending while the request is unsigned", func() {
			reconciler := &DPUDeviceReconciler{}
			cr := newServerCertRequest(dpuDevice)

			result, err := reconciler.installIssuedServerCert(context.Background(), nil, cr, nil)
			Expect(result).To(BeNil())
			Expect(errors.Is(err, errCertRequestPending)).To(BeTrue())
		})

		setConditions := func(cr *unstructured.Unstructured, conds ...map[string]interface{}) {
			slice := make([]interface{}, 0, len(conds))
			for _, c := range conds {
				slice = append(slice, c)
			}
			Expect(unstructured.SetNestedSlice(cr.Object, slice, "status", "conditions")).To(Succeed())
		}

		It("returns a terminal error when cert-manager denied the request", func() {
			reconciler := &DPUDeviceReconciler{}
			cr := newServerCertRequest(dpuDevice)
			setConditions(cr, map[string]interface{}{"type": "Denied", "status": "True", "message": "not approved"})

			result, err := reconciler.installIssuedServerCert(context.Background(), nil, cr, nil)
			Expect(result).To(BeNil())
			Expect(errors.Is(err, errCertRequestPending)).To(BeFalse())
			Expect(err).To(MatchError(ContainSubstring("denied")))
		})

		It("returns a terminal error when the request is invalid", func() {
			reconciler := &DPUDeviceReconciler{}
			cr := newServerCertRequest(dpuDevice)
			setConditions(cr, map[string]interface{}{"type": "InvalidRequest", "status": "True", "message": "bad CSR"})

			result, err := reconciler.installIssuedServerCert(context.Background(), nil, cr, nil)
			Expect(result).To(BeNil())
			Expect(errors.Is(err, errCertRequestPending)).To(BeFalse())
			Expect(err).To(MatchError(ContainSubstring("invalid")))
		})

		It("returns a terminal error when issuance failed", func() {
			reconciler := &DPUDeviceReconciler{}
			cr := newServerCertRequest(dpuDevice)
			setConditions(cr, map[string]interface{}{"type": "Ready", "status": "False", "reason": "Failed", "message": "issuer error"})

			result, err := reconciler.installIssuedServerCert(context.Background(), nil, cr, nil)
			Expect(result).To(BeNil())
			Expect(errors.Is(err, errCertRequestPending)).To(BeFalse())
			Expect(err).To(MatchError(ContainSubstring("failed to issue")))
		})

		It("keeps waiting while Ready is False with a pending reason", func() {
			reconciler := &DPUDeviceReconciler{}
			cr := newServerCertRequest(dpuDevice)
			setConditions(cr, map[string]interface{}{"type": "Ready", "status": "False", "reason": "Pending", "message": "waiting for approval"})

			result, err := reconciler.installIssuedServerCert(context.Background(), nil, cr, nil)
			Expect(result).To(BeNil())
			Expect(errors.Is(err, errCertRequestPending)).To(BeTrue())
		})

		It("installs the issued certificate and returns its NotAfter", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice = createTestDPUDevice(mockServer, "test-dpudevice-install")
			mtlsClient, err := reconciler.RedfishClients.AcquireForDevice(ctx, dpuDevice.Namespace, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			// A real, parseable certificate to stand in for the cert-manager-issued one.
			_, issuedCrt, _, _, _ := testutils.CreateMTLSCerts(mockServer.GetIPAddress())
			expectedNotAfter, err := certNotAfter(string(issuedCrt))
			Expect(err).NotTo(HaveOccurred())

			cr := newServerCertRequest(dpuDevice)
			Expect(unstructured.SetNestedField(cr.Object, base64.StdEncoding.EncodeToString(issuedCrt), "status", "certificate")).To(Succeed())

			result, err := reconciler.installIssuedServerCert(context.Background(), mtlsClient, cr, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).NotTo(BeNil())
			Expect(result.Time.Equal(expectedNotAfter)).To(BeTrue())
		})
	})

	Context("rotateServerCert dispatch", func() {
		var (
			ctx       context.Context
			dpuDevice *provisioningv1.DPUDevice
		)

		BeforeEach(func() {
			ctx = context.Background()
			dpuDevice = &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dpudevice", Namespace: testNamespace, UID: types.UID("uid")},
			}
		})

		newReconciler := func(objs ...client.Object) *DPUDeviceReconciler {
			scheme := runtime.NewScheme()
			Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			return &DPUDeviceReconciler{
				Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build(),
			}
		}

		It("errors when in-progress rotation finds no CertificateRequest", func() {
			reconciler := newReconciler()

			result, err := reconciler.rotateServerCert(ctx, dpuDevice, nil, true)
			Expect(result).To(BeNil())
			Expect(err).To(MatchError(errServerCertRequestMissing))
		})

		It("returns errCertRequestPending when the CertificateRequest exists but is unsigned", func() {
			reconciler := newReconciler()
			Expect(reconciler.createServerCertCR(ctx, dpuDevice, "dummy-csr", nil)).To(Succeed())

			result, err := reconciler.rotateServerCert(ctx, dpuDevice, nil, true)
			Expect(result).To(BeNil())
			Expect(errors.Is(err, errCertRequestPending)).To(BeTrue())
		})

		It("keeps the existing CertificateRequest when a fresh rotation has no CA trust bundle to record", func() {
			reconciler := newReconciler()
			Expect(reconciler.createServerCertCR(ctx, dpuDevice, "dummy-csr", nil)).To(Succeed())

			cr := newServerCertRequest(dpuDevice)
			err := reconciler.startServerCertRotation(ctx, dpuDevice, nil, cr, true)
			Expect(err).To(MatchError(ContainSubstring("dpf-ca-trust-bundle")))
			Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: cr.GetName(), Namespace: cr.GetNamespace()}, cr)).To(Succeed())
		})
	})

	Context("backfillServerCertExpiry", func() {
		var ctx context.Context

		BeforeEach(func() {
			ctx = context.Background()
		})

		It("records the served certificate's expiry and signals handled when outside the renew window", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-backfill")
			dpuDevice.Status.BMCServerCertificate = &provisioningv1.CertificateStatus{}
			mtlsClient, err := reconciler.RedfishClients.AcquireForDevice(ctx, dpuDevice.Namespace, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			handled, result := reconciler.backfillServerCertExpiry(ctx, dpuDevice, mtlsClient, defaultBMCServerCertRenewBefore)
			Expect(handled).To(BeTrue())
			Expect(dpuDevice.Status.BMCServerCertificate.NotAfter).NotTo(BeNil())
			Expect(result.RequeueAfter).To(BeNumerically(">", time.Duration(0)))
			Expect(result.RequeueAfter).To(BeNumerically("<=", maxServerCertRequeue))
			Expect(findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady)).Status).To(Equal(metav1.ConditionTrue))
		})

		It("records the expiry but signals not-handled when the served cert is already in the renew window", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-backfill-inwindow")
			dpuDevice.Status.BMCServerCertificate = &provisioningv1.CertificateStatus{}
			mtlsClient, err := reconciler.RedfishClients.AcquireForDevice(ctx, dpuDevice.Namespace, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			// renewBefore larger than the served cert's remaining lifetime => already in window.
			handled, _ := reconciler.backfillServerCertExpiry(ctx, dpuDevice, mtlsClient, 100*365*24*time.Hour)
			Expect(handled).To(BeFalse())
			Expect(dpuDevice.Status.BMCServerCertificate.NotAfter).NotTo(BeNil())
		})
	})

	Context("reconcileServerCertRotation", func() {
		var ctx context.Context

		BeforeEach(func() {
			ctx = context.Background()
		})

		It("is a no-op (Ready) when the expiry is known and outside the renew window", func() {
			scheme := runtime.NewScheme()
			Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			reconciler := &DPUDeviceReconciler{Client: fakeClient, RedfishClients: rfclient.NewProvider(fakeClient)}

			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dpudevice", Namespace: testNamespace},
				Status: provisioningv1.DPUDeviceStatus{
					BMCServerCertificate: &provisioningv1.CertificateStatus{
						NotAfter: &metav1.Time{Time: time.Now().Add(200 * 24 * time.Hour)},
					},
				},
			}

			result, err := reconciler.reconcileServerCertRotation(ctx, dpuDevice, defaultBMCServerCertRenewBefore)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", time.Duration(0)))
			Expect(result.RequeueAfter).To(BeNumerically("<=", maxServerCertRequeue))
			Expect(findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady)).Status).To(Equal(metav1.ConditionTrue))
		})

		It("keeps an in-progress rotation active when expiry is outside the renew window", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-rotation-in-progress")
			dpuDevice.UID = types.UID("test-dpudevice-rotation-in-progress")
			dpuDevice.Status.BMCServerCertificate = &provisioningv1.CertificateStatus{
				NotAfter: &metav1.Time{Time: time.Now().Add(200 * 24 * time.Hour)},
			}
			dpuDevice.Status.Conditions = []metav1.Condition{
				{
					Type:   string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady),
					Status: metav1.ConditionFalse,
					Reason: provisioningv1.ReasonBMCServerCertificateRotating,
				},
			}
			Expect(reconciler.createServerCertCR(ctx, dpuDevice, "dummy-csr", nil)).To(Succeed())

			result, err := reconciler.reconcileServerCertRotation(ctx, dpuDevice, defaultBMCServerCertRenewBefore)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(serverCertIssuanceRequeue))

			cond := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(provisioningv1.ReasonBMCServerCertificateRotating))
		})

		It("marks a fresh rotation before creating its CertificateRequest", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-start-rotation")
			dpuDevice.UID = types.UID("test-dpudevice-start-rotation")
			dpuDevice.Status.BMCServerCertificate = &provisioningv1.CertificateStatus{
				NotAfter: &metav1.Time{Time: time.Now().Add(time.Hour)},
			}

			// The first pass only marks the device Rotating. The reconciler's deferred patch persists
			// this before a later pass deletes the request that records the certificate still served.
			result, err := reconciler.reconcileServerCertRotation(ctx, dpuDevice, defaultBMCServerCertRenewBefore)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(serverCertStatePersistRequeue))
			cond := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady))
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(provisioningv1.ReasonBMCServerCertificateRotationPending))

			cr := newServerCertRequest(dpuDevice)
			err = reconciler.Client.Get(ctx, client.ObjectKeyFromObject(cr), cr)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("keeps the served certificate's request until the pending rotation is persisted", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-two-step-rotation")
			dpuDevice.UID = types.UID("test-dpudevice-two-step-rotation")
			dpuDevice.Status.BMCServerCertificate = &provisioningv1.CertificateStatus{
				NotAfter: &metav1.Time{Time: time.Now().Add(time.Hour)},
			}
			Expect(reconciler.createServerCertCR(ctx, dpuDevice, "served-csr", nil)).To(Succeed())
			served := newServerCertRequest(dpuDevice)
			Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(served), served)).To(Succeed())

			result, err := reconciler.reconcileServerCertRotation(ctx, dpuDevice, defaultBMCServerCertRenewBefore)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(serverCertStatePersistRequeue))
			cond := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady))
			Expect(cond.Reason).To(Equal(provisioningv1.ReasonBMCServerCertificateRotationPending))
			cr := newServerCertRequest(dpuDevice)
			Expect(reconciler.Client.Get(ctx, client.ObjectKeyFromObject(cr), cr)).To(Succeed())
			Expect(cr.GetUID()).To(Equal(served.GetUID()))

			// The second pass starts the rotation as a fresh one: it deletes the request before asking
			// the BMC for a CSR. GenerateCSR always dials port 443, which the mock does not serve, so
			// the pass ends there; an in-progress rotation would have kept the request and waited.
			_, err = reconciler.reconcileServerCertRotation(ctx, dpuDevice, defaultBMCServerCertRenewBefore)
			Expect(err).To(MatchError(errServerCertCSRFailed))
			err = reconciler.Client.Get(ctx, client.ObjectKeyFromObject(cr), cr)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("drops the old expiry when a manual rotation starts and keeps the trigger pending if it fails", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-rotation-start")
			dpuDevice.UID = types.UID("test-dpudevice-rotation-start")
			dpuDevice.Annotations = map[string]string{provisioningv1.RotateBMCServerCertificateAnnotation: "trigger-1"}
			dpuDevice.Status.BMCServerCertificate = &provisioningv1.CertificateStatus{
				NotAfter: &metav1.Time{Time: time.Now().Add(200 * 24 * time.Hour)},
			}

			// The pending pass leaves the trigger and expiry for the pass that starts the rotation.
			result, err := reconciler.reconcileServerCertRotation(ctx, dpuDevice, defaultBMCServerCertRenewBefore)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(serverCertStatePersistRequeue))
			Expect(dpuDevice.Status.BMCServerCertificate.NotAfter).NotTo(BeNil())
			Expect(dpuDevice.Status.BMCServerCertificate.ObservedManualTrigger).To(BeNil())

			// The mock BMC does not implement GenerateCSR, so the fresh rotation fails.
			_, err = reconciler.reconcileServerCertRotation(ctx, dpuDevice, defaultBMCServerCertRenewBefore)
			Expect(err).To(MatchError(errServerCertCSRFailed))
			Expect(dpuDevice.Status.BMCServerCertificate.NotAfter).To(BeNil())
			Expect(dpuDevice.Status.BMCServerCertificate.ObservedManualTrigger).To(BeNil())
			Expect(findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady)).Reason).
				To(Equal(provisioningv1.ReasonBMCServerCertificateRotationFailed))
		})

		// The status patch writes conditions before the other status fields, so the reconcile after a
		// completed rotation can see Ready=True next to the status recorded when the rotation started.
		It("does not start a second rotation from a half-written completion status", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-half-written")
			dpuDevice.UID = types.UID("test-dpudevice-half-written")
			dpuDevice.Annotations = map[string]string{provisioningv1.RotateBMCServerCertificateAnnotation: "trigger-1"}
			dpuDevice.Status.BMCServerCertificate = &provisioningv1.CertificateStatus{
				ObservedManualTrigger: ptr.To("trigger-1"),
			}
			dpuDevice.Status.Conditions = []metav1.Condition{{
				Type:   string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady),
				Status: metav1.ConditionTrue,
				Reason: "Success",
			}}

			_, err := reconciler.reconcileServerCertRotation(ctx, dpuDevice, defaultBMCServerCertRenewBefore)
			Expect(err).NotTo(HaveOccurred())
			Expect(dpuDevice.Status.BMCServerCertificate.NotAfter).NotTo(BeNil())
			Expect(findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady)).Status).To(Equal(metav1.ConditionTrue))

			cr := &unstructured.Unstructured{}
			cr.SetGroupVersionKind(crGVK())
			err = reconciler.Client.Get(ctx, types.NamespacedName{
				Name:      cutil.GenerateBMCServerCertRequestName(dpuDevice.Name),
				Namespace: dpuDevice.Namespace,
			}, cr)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("un-observes the manual trigger when the rotation fails so it is retried", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-rotation-failed")
			dpuDevice.UID = types.UID("test-dpudevice-rotation-failed")
			dpuDevice.Annotations = map[string]string{provisioningv1.RotateBMCServerCertificateAnnotation: "trigger-1"}
			dpuDevice.Status.BMCServerCertificate = &provisioningv1.CertificateStatus{
				ObservedManualTrigger: ptr.To("trigger-1"),
			}
			// In progress with no CertificateRequest: the rotation fails terminally.
			dpuDevice.Status.Conditions = []metav1.Condition{{
				Type:   string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady),
				Status: metav1.ConditionFalse,
				Reason: provisioningv1.ReasonBMCServerCertificateRotating,
			}}

			_, err := reconciler.reconcileServerCertRotation(ctx, dpuDevice, defaultBMCServerCertRenewBefore)
			Expect(err).To(MatchError(errServerCertRequestMissing))
			Expect(dpuDevice.Status.BMCServerCertificate.ObservedManualTrigger).To(BeNil())
			Expect(findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady)).Reason).
				To(Equal(provisioningv1.ReasonBMCServerCertificateRotationFailed))
		})

		It("backfills the expiry on cold start instead of rotating", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-coldstart")

			result, err := reconciler.reconcileServerCertRotation(ctx, dpuDevice, defaultBMCServerCertRenewBefore)
			Expect(err).NotTo(HaveOccurred())
			Expect(dpuDevice.Status.BMCServerCertificate).NotTo(BeNil())
			Expect(dpuDevice.Status.BMCServerCertificate.NotAfter).NotTo(BeNil())
			Expect(result.RequeueAfter).To(BeNumerically(">", time.Duration(0)))
			Expect(findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady)).Status).To(Equal(metav1.ConditionTrue))
		})

		It("marks rotation failed and backs off when the mTLS client cannot be opened", func() {
			scheme := runtime.NewScheme()
			Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			// No TLS secrets => client construction fails.
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			reconciler := &DPUDeviceReconciler{Client: fakeClient, RedfishClients: rfclient.NewProvider(fakeClient)}

			bmcIP := "127.0.0.1"
			bmcPort := uint32(1) // nothing is listening here
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dpudevice-nofail", Namespace: testNamespace},
				Status:     provisioningv1.DPUDeviceStatus{BMCIP: &bmcIP, BMCPort: &bmcPort},
			}

			result, err := reconciler.reconcileServerCertRotation(ctx, dpuDevice, defaultBMCServerCertRenewBefore)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(serverCertRotationBackoff))
			cond := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(provisioningv1.ReasonBMCServerCertificateRotationFailed))
		})

		It("keeps a manual request pending when the mTLS client fails mid-rotation", func() {
			scheme := runtime.NewScheme()
			Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			// No TLS secrets => client construction fails.
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			reconciler := &DPUDeviceReconciler{Client: fakeClient, RedfishClients: rfclient.NewProvider(fakeClient)}

			bmcIP := "127.0.0.1"
			bmcPort := uint32(1) // nothing is listening here
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-dpudevice-midrotation-fail",
					Namespace:   testNamespace,
					Annotations: map[string]string{provisioningv1.RotateBMCServerCertificateAnnotation: "trigger-1"},
				},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP:   &bmcIP,
					BMCPort: &bmcPort,
					// As recorded when the rotation started.
					BMCServerCertificate: &provisioningv1.CertificateStatus{ObservedManualTrigger: ptr.To("trigger-1")},
				},
			}
			dpuDevice.Status.Conditions = []metav1.Condition{{
				Type:   string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady),
				Status: metav1.ConditionFalse,
				Reason: provisioningv1.ReasonBMCServerCertificateRotating,
			}}

			_, err := reconciler.reconcileServerCertRotation(ctx, dpuDevice, defaultBMCServerCertRenewBefore)
			Expect(err).NotTo(HaveOccurred())
			Expect(findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady)).Reason).
				To(Equal(provisioningv1.ReasonBMCServerCertificateRotationFailed))
			// Once the connection recovers, the request must start a rotation rather than backfill
			// the old certificate's expiry.
			Expect(dpuDevice.Status.BMCServerCertificate.ObservedManualTrigger).To(BeNil())
		})
	})

	Context("steady-state BMC server certificate trust failure", func() {
		var ctx context.Context

		BeforeEach(func() {
			ctx = context.Background()
		})

		// reconcileServerCertRotation short-circuits without contacting the BMC while the recorded
		// expiry is outside the renew window, so an out-of-band certificate replacement can only be
		// noticed by reconcileDynamicFields. That error must drive recovery rather than leaving
		// BMCServerCertificateReady reporting True while verified mTLS is broken.
		It("drives recovery instead of leaving BMCServerCertificateReady True", func() {
			mockServer, err := mock.CreateMockRedfishServer("BF-24.10", "testpassword")
			Expect(err).NotTo(HaveOccurred())
			defer mockServer.Stop()

			bmcIP := mockServer.GetIPAddress()
			bmcPort := uint32(mockServer.GetPort())

			scheme := runtime.NewScheme()
			Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(operatorv1.AddToScheme(scheme)).To(Succeed())

			// The mock BMC's self-signed certificate is trusted only because the suite normally puts
			// it in the bundle. Leave it out while keeping the client CA, so the controller's own
			// mounted key pair still verifies: that is an untrusted BMC, not a stale client cert.
			caTrustBundle := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: operatorv1.DefaultCATrustBundleConfigMapName, Namespace: testNamespace},
				Data:       map[string]string{CATrustBundleDataKey: string(redfishClientCACertPEM)},
			}
			bmcPasswordSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: rfclient.BMCPasswordSecret, Namespace: testNamespace},
				Data:       map[string][]byte{"password": []byte("testpassword")},
			}
			dpfOperatorConfig := &operatorv1.DPFOperatorConfig{
				ObjectMeta: metav1.ObjectMeta{Name: "dpfoperatorconfig", Namespace: testNamespace},
				Spec: operatorv1.DPFOperatorConfigSpec{
					ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{
						InstallInterface: &operatorv1.ProvisioningInstallInterface{
							InstallViaRedfish: &operatorv1.InstallViaRedfish{},
						},
					},
				},
			}

			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dpudevice-untrusted", Namespace: testNamespace},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP:   &bmcIP,
					BMCPort: &bmcPort,
					// Well outside the renew window, so the rotation reconcile short-circuits.
					BMCServerCertificate: &provisioningv1.CertificateStatus{
						NotAfter: &metav1.Time{Time: time.Now().Add(300 * 24 * time.Hour)},
					},
				},
			}
			dpuDevice.SetConditions([]metav1.Condition{
				{Type: "NodeAttached", Status: metav1.ConditionTrue, Reason: "Attached", LastTransitionTime: metav1.Now()},
				{Type: "Initialized", Status: metav1.ConditionTrue, Reason: "Initialized", LastTransitionTime: metav1.Now()},
				{Type: "Discovered", Status: metav1.ConditionTrue, Reason: "Discovered", LastTransitionTime: metav1.Now()},
			})

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuDevice, caTrustBundle, bmcPasswordSecret, dpfOperatorConfig).
				WithStatusSubresource(dpuDevice).
				Build()
			reconciler := &DPUDeviceReconciler{Client: fakeClient, RedfishClients: rfclient.NewProvider(fakeClient)}

			_, err = reconciler.reconcile(ctx, dpuDevice)
			Expect(err).NotTo(HaveOccurred())

			cond := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady))
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal(provisioningv1.ReasonBMCServerCertificateUntrusted))
		})
	})

	Context("syncObservedBMCAddress", func() {
		newDevice := func(specIP, statusIP string, certStatus *provisioningv1.CertificateStatus) *provisioningv1.DPUDevice {
			return &provisioningv1.DPUDevice{
				Spec: provisioningv1.DPUDeviceSpec{BMCIP: ptr.To(specIP)},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP:                ptr.To(statusIP),
					BMCServerCertificate: certStatus,
				},
			}
		}

		It("pins the previous address in the same pass that advances the observed address", func() {
			dpuDevice := newDevice("192.0.2.20", "192.0.2.10", nil)

			syncObservedBMCAddress(dpuDevice, true)

			Expect(dpuDevice.Status.BMCIP).To(HaveValue(Equal("192.0.2.20")))
			// Both writes land in one patch, so a reconcile that ends here still leaves the pending
			// recovery visible rather than looking like nothing changed.
			Expect(dpuDevice.Status.BMCServerCertificate.IssuedForBMCIP).To(HaveValue(Equal("192.0.2.10")))
			Expect(bmcServerCertAddressStale(dpuDevice)).To(BeTrue())
		})

		It("keeps an already recorded issuing address so repeated changes stay detectable", func() {
			dpuDevice := newDevice("192.0.2.30", "192.0.2.20", &provisioningv1.CertificateStatus{
				IssuedForBMCIP: ptr.To("192.0.2.10"),
			})

			syncObservedBMCAddress(dpuDevice, true)

			Expect(dpuDevice.Status.BMCIP).To(HaveValue(Equal("192.0.2.30")))
			Expect(dpuDevice.Status.BMCServerCertificate.IssuedForBMCIP).To(HaveValue(Equal("192.0.2.10")))
			Expect(bmcServerCertAddressStale(dpuDevice)).To(BeTrue())
		})

		It("records nothing when the address is unchanged", func() {
			dpuDevice := newDevice("192.0.2.10", "192.0.2.10", nil)

			syncObservedBMCAddress(dpuDevice, true)

			Expect(dpuDevice.Status.BMCIP).To(HaveValue(Equal("192.0.2.10")))
			Expect(dpuDevice.Status.BMCServerCertificate).To(BeNil())
			Expect(bmcServerCertAddressStale(dpuDevice)).To(BeFalse())
		})

		It("does not track certificate state for a non-Redfish device", func() {
			dpuDevice := newDevice("192.0.2.20", "192.0.2.10", nil)

			syncObservedBMCAddress(dpuDevice, false)

			Expect(dpuDevice.Status.BMCIP).To(HaveValue(Equal("192.0.2.20")))
			Expect(dpuDevice.Status.BMCServerCertificate).To(BeNil())
		})
	})

	Context("bmcServerCertAddressStale", func() {
		newDevice := func(certStatus *provisioningv1.CertificateStatus) *provisioningv1.DPUDevice {
			return &provisioningv1.DPUDevice{
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP:                ptr.To("192.0.2.20"),
					BMCServerCertificate: certStatus,
				},
			}
		}

		It("reports stale when the certificate was issued for another address", func() {
			Expect(bmcServerCertAddressStale(newDevice(&provisioningv1.CertificateStatus{
				IssuedForBMCIP: ptr.To("192.0.2.10"),
			}))).To(BeTrue())
		})

		It("reports current when the certificate matches the address in use", func() {
			Expect(bmcServerCertAddressStale(newDevice(&provisioningv1.CertificateStatus{
				IssuedForBMCIP: ptr.To("192.0.2.20"),
			}))).To(BeFalse())
		})

		It("does not report stale for devices provisioned before the field existed", func() {
			Expect(bmcServerCertAddressStale(newDevice(&provisioningv1.CertificateStatus{}))).To(BeFalse())
			Expect(bmcServerCertAddressStale(newDevice(nil))).To(BeFalse())
		})
	})

	Context("bmcServerCertNeedsInvalidation", func() {
		It("is true while the previous certificate expiry is still recorded", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{cutil.DPUDeviceBMCIPLabel: "192.0.2.20"}},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP: ptr.To("192.0.2.20"),
					BMCServerCertificate: &provisioningv1.CertificateStatus{
						NotAfter:       &metav1.Time{Time: time.Now().Add(24 * time.Hour)},
						IssuedForBMCIP: ptr.To("192.0.2.10"),
					},
				},
			}
			Expect(bmcServerCertNeedsInvalidation(dpuDevice)).To(BeTrue())
		})

		It("is true while the BMC IP label still names the previous address", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{cutil.DPUDeviceBMCIPLabel: "192.0.2.10"}},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP: ptr.To("192.0.2.20"),
					BMCServerCertificate: &provisioningv1.CertificateStatus{
						IssuedForBMCIP: ptr.To("192.0.2.10"),
					},
				},
			}
			Expect(bmcServerCertNeedsInvalidation(dpuDevice)).To(BeTrue())
		})

		It("is false after invalidation has been recorded", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{cutil.DPUDeviceBMCIPLabel: "192.0.2.20"}},
				Status: provisioningv1.DPUDeviceStatus{
					BMCIP: ptr.To("192.0.2.20"),
					BMCServerCertificate: &provisioningv1.CertificateStatus{
						IssuedForBMCIP: ptr.To("192.0.2.10"),
					},
				},
			}
			Expect(bmcServerCertNeedsInvalidation(dpuDevice)).To(BeFalse())
		})
	})

	Context("prepareForBMCIPChange", func() {
		It("invalidates the old certificate state without clearing initialization", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-ip-change")
			dpuDevice.UID = types.UID("test-dpudevice-ip-change")
			dpuDevice.Labels = map[string]string{}
			newBMCIP := *dpuDevice.Status.BMCIP
			oldBMCIP := "192.0.2.10"
			Expect(newBMCIP).NotTo(Equal(oldBMCIP))

			// syncObservedBMCAddress has already advanced status.bmcIp and pinned issuedForBMCIP to
			// the address the installed certificate still belongs to.
			dpuDevice.Status.BMCServerCertificate = &provisioningv1.CertificateStatus{
				NotAfter:       &metav1.Time{Time: time.Now().Add(200 * 24 * time.Hour)},
				IssuedForBMCIP: ptr.To(oldBMCIP),
			}
			dpuDevice.Status.Conditions = []metav1.Condition{{
				Type:   string(provisioningv1.ConditionDpuDeviceInitialized),
				Status: metav1.ConditionTrue,
				Reason: "Success",
			}}

			Expect(reconciler.createServerCertCR(ctx, dpuDevice, "old-ip-csr", nil)).To(Succeed())
			recorder := &retireRecorder{ClientProvider: reconciler.RedfishClients}
			reconciler.RedfishClients = recorder
			Expect(reconciler.invalidateBMCAddress(ctx, dpuDevice, oldBMCIP)).To(Succeed())
			// Clients cached for the old address are dropped: whatever answers there is not this device.
			Expect(recorder.retired).To(ConsistOf(fmt.Sprintf("https://%s:%d", oldBMCIP, *dpuDevice.Status.BMCPort)))

			Expect(dpuDevice.Labels[cutil.DPUDeviceBMCIPLabel]).To(Equal(newBMCIP))
			Expect(dpuDevice.Status.BMCServerCertificate.NotAfter).To(BeNil())
			Expect(findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceInitialized)).Status).To(Equal(metav1.ConditionTrue))

			// The pending recovery stays observable once spec and status agree again, so a reconcile
			// that no longer sees an address diff still routes to certificate recovery.
			Expect(dpuDevice.Status.BMCServerCertificate.IssuedForBMCIP).To(HaveValue(Equal(oldBMCIP)))
			Expect(bmcServerCertAddressStale(dpuDevice)).To(BeTrue())

			certCond := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceBMCServerCertificateReady))
			Expect(certCond).NotTo(BeNil())
			Expect(certCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(certCond.Reason).To(Equal(provisioningv1.ReasonBMCIPChanged))

			readyCond := findCondition(dpuDevice, string(provisioningv1.ConditionDpuDeviceReady))
			Expect(readyCond).NotTo(BeNil())
			Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
			Expect(readyCond.Reason).To(Equal(provisioningv1.ReasonBMCIPChanged))

			cr := &unstructured.Unstructured{}
			cr.SetGroupVersionKind(crGVK())
			err := reconciler.Client.Get(ctx, types.NamespacedName{
				Name:      cutil.GenerateBMCServerCertRequestName(dpuDevice.Name),
				Namespace: dpuDevice.Namespace,
			}, cr)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		})

		It("rejects an address that belongs to a different DPU", func() {
			ctx := context.Background()
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-ip-mismatch")
			dpuDevice.Spec.SerialNumber = "different-serial-number"
			dpuDevice.Labels = map[string]string{}
			dpuDevice.Status.BMCServerCertificate = &provisioningv1.CertificateStatus{
				NotAfter: &metav1.Time{Time: time.Now().Add(200 * 24 * time.Hour)},
			}
			Expect(reconciler.createServerCertCR(ctx, dpuDevice, "old-ip-csr", nil)).To(Succeed())

			err := reconciler.invalidateBMCAddress(ctx, dpuDevice, "192.0.2.10")
			Expect(err).To(MatchError(ContainSubstring("serial number mismatch")))
			Expect(dpuDevice.Status.BMCServerCertificate.NotAfter).NotTo(BeNil())
			Expect(dpuDevice.Labels).NotTo(HaveKey(cutil.DPUDeviceBMCIPLabel))

			cr := &unstructured.Unstructured{}
			cr.SetGroupVersionKind(crGVK())
			Expect(reconciler.Client.Get(ctx, types.NamespacedName{
				Name:      cutil.GenerateBMCServerCertRequestName(dpuDevice.Name),
				Namespace: dpuDevice.Namespace,
			}, cr)).To(Succeed())
		})
	})

	Context("setUpMTLS server-cert self-heal", func() {
		var ctx context.Context

		BeforeEach(func() {
			ctx = context.Background()
		})

		// newIssuedServerCertCR pre-creates the fixed-name CertificateRequest carrying an already
		// issued certificate, so setUpMTLS skips GenerateCSR and reaches the ReplaceServerCert step.
		newIssuedServerCertCR := func(reconciler *DPUDeviceReconciler, dpuDevice *provisioningv1.DPUDevice, certPEM []byte) {
			cr := &unstructured.Unstructured{}
			cr.SetGroupVersionKind(crGVK())
			cr.SetName(cutil.GenerateBMCServerCertRequestName(dpuDevice.Name))
			cr.SetNamespace(dpuDevice.Namespace)
			Expect(unstructured.SetNestedField(cr.Object,
				base64.StdEncoding.EncodeToString(certPEM), "status", "certificate")).To(Succeed())
			Expect(reconciler.Client.Create(ctx, cr)).To(Succeed())
		}

		serverCertCRExists := func(reconciler *DPUDeviceReconciler, dpuDevice *provisioningv1.DPUDevice) bool {
			cr := &unstructured.Unstructured{}
			cr.SetGroupVersionKind(crGVK())
			err := reconciler.Client.Get(ctx, types.NamespacedName{
				Name:      cutil.GenerateBMCServerCertRequestName(dpuDevice.Name),
				Namespace: dpuDevice.Namespace,
			}, cr)
			if apierrors.IsNotFound(err) {
				return false
			}
			Expect(err).NotTo(HaveOccurred())
			return true
		}

		It("deletes the stale CertificateRequest when the BMC rejects the server certificate", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()
			// Emulate a BMC key mismatch: ReplaceCertificate returns 500.
			mockServer.SetReplaceCertError(true)

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-mtls-selfheal")
			newIssuedServerCertCR(reconciler, dpuDevice, mockServer.GetServerCertPEM())

			basicAuthClient, err := rfclient.NewBasicAuthClient(context.Background(), dpuDevice.BMCAddress(), "root", "testpassword")
			Expect(err).NotTo(HaveOccurred())

			err = reconciler.setUpMTLS(ctx, dpuDevice, basicAuthClient)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("replace server cert"))

			// The stale CertificateRequest must be deleted so the next pass regenerates a fresh CSR
			// against the BMC's current key instead of retrying the same orphaned certificate.
			Expect(serverCertCRExists(reconciler, dpuDevice)).To(BeFalse())
		})

		It("keeps the CertificateRequest when the server certificate installs successfully", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-mtls-success")
			newIssuedServerCertCR(reconciler, dpuDevice, mockServer.GetServerCertPEM())

			basicAuthClient, err := rfclient.NewBasicAuthClient(context.Background(), dpuDevice.BMCAddress(), "root", "testpassword")
			Expect(err).NotTo(HaveOccurred())

			Expect(reconciler.setUpMTLS(ctx, dpuDevice, basicAuthClient)).To(Succeed())

			// A successful install must NOT delete the CertificateRequest.
			Expect(serverCertCRExists(reconciler, dpuDevice)).To(BeTrue())
		})

		It("regenerates the CertificateRequest when the issued cert does not chain to the current CA", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-mtls-stale-ca")
			// Seed a CR whose leaf is signed by an unrelated CA so chain verification against the
			// current trust bundle fails (upgrade/self-heal path).
			newIssuedServerCertCR(reconciler, dpuDevice, generateUnrelatedServerCertPEM())

			basicAuthClient, err := rfclient.NewBasicAuthClient(context.Background(), dpuDevice.BMCAddress(), "root", "testpassword")
			Expect(err).NotTo(HaveOccurred())

			err = reconciler.setUpMTLS(ctx, dpuDevice, basicAuthClient)
			Expect(err).To(HaveOccurred())

			// Stale issued CR must be deleted so the next reconcile creates a fresh CSR/CR against
			// the current CA (same effect as the manual kubectl delete workaround).
			Expect(serverCertCRExists(reconciler, dpuDevice)).To(BeFalse())
		})

		It("regenerates the CertificateRequest when the issued cert identity does not match the BMC IP", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-mtls-stale-identity")
			caPEM, leafPEM := generateCAAndLeafServerCertPEM("10.9.9.9")
			// Replace the trust bundle with a CA we control so the leaf chains, but pins the wrong IP.
			cm := &corev1.ConfigMap{}
			Expect(reconciler.Client.Get(ctx, types.NamespacedName{
				Name:      "dpf-ca-trust-bundle",
				Namespace: testNamespace,
			}, cm)).To(Succeed())
			cm.Data["ca.crt"] = string(caPEM)
			Expect(reconciler.Client.Update(ctx, cm)).To(Succeed())
			newIssuedServerCertCR(reconciler, dpuDevice, leafPEM)

			basicAuthClient, err := rfclient.NewBasicAuthClient(context.Background(), dpuDevice.BMCAddress(), "root", "testpassword")
			Expect(err).NotTo(HaveOccurred())

			err = reconciler.setUpMTLS(ctx, dpuDevice, basicAuthClient)
			Expect(err).To(HaveOccurred())
			Expect(serverCertCRExists(reconciler, dpuDevice)).To(BeFalse())
		})

		// createIssuedServerCertCR creates the request against the current trust bundle the way
		// bootstrap and rotation do, then stands in for cert-manager issuing certPEM.
		createIssuedServerCertCR := func(reconciler *DPUDeviceReconciler, dpuDevice *provisioningv1.DPUDevice, certPEM []byte) {
			caCert, err := reconciler.getBootstrapCACert(ctx, dpuDevice.Namespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(reconciler.createServerCertCR(ctx, dpuDevice, "csr", caCert)).To(Succeed())
			cr := newServerCertRequest(dpuDevice)
			Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: cr.GetName(), Namespace: cr.GetNamespace()}, cr)).To(Succeed())
			patch := client.MergeFrom(cr.DeepCopy())
			Expect(unstructured.SetNestedField(cr.Object,
				base64.StdEncoding.EncodeToString(certPEM), "status", "certificate")).To(Succeed())
			Expect(reconciler.Client.Patch(ctx, cr, patch)).To(Succeed())
		}

		setTrustBundle := func(reconciler *DPUDeviceReconciler, caPEM []byte) {
			cm := &corev1.ConfigMap{}
			Expect(reconciler.Client.Get(ctx, types.NamespacedName{Name: "dpf-ca-trust-bundle", Namespace: testNamespace}, cm)).To(Succeed())
			patch := client.MergeFrom(cm.DeepCopy())
			cm.Data["ca.crt"] = string(caPEM)
			Expect(reconciler.Client.Patch(ctx, cm, patch)).To(Succeed())
		}

		It("keeps a CertificateRequest that does not chain when its issuer and trust bundle are unchanged", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-mtls-untrusted-issuer")
			createIssuedServerCertCR(reconciler, dpuDevice, generateUnrelatedServerCertPEM())

			basicAuthClient, err := rfclient.NewBasicAuthClient(context.Background(), dpuDevice.BMCAddress(), "root", "testpassword")
			Expect(err).NotTo(HaveOccurred())

			for range 3 {
				err = reconciler.setUpMTLS(ctx, dpuDevice, basicAuthClient)
				Expect(err).To(MatchError(ContainSubstring("does not chain to current DPF CA")))
				Expect(err).To(MatchError(ContainSubstring("dpf-ca-trust-bundle")))
				// Reissuing from the same issuer cannot chain to the same bundle, and recreating the
				// CertificateRequest re-queues the device ahead of every other DPUDevice.
				Expect(serverCertCRExists(reconciler, dpuDevice)).To(BeTrue())
			}
		})

		It("regenerates a CertificateRequest that does not chain once the trust bundle changed", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-mtls-bundle-changed")
			createIssuedServerCertCR(reconciler, dpuDevice, generateUnrelatedServerCertPEM())
			setTrustBundle(reconciler, generateUnrelatedServerCertPEM())

			basicAuthClient, err := rfclient.NewBasicAuthClient(context.Background(), dpuDevice.BMCAddress(), "root", "testpassword")
			Expect(err).NotTo(HaveOccurred())

			Expect(reconciler.setUpMTLS(ctx, dpuDevice, basicAuthClient)).NotTo(Succeed())
			Expect(serverCertCRExists(reconciler, dpuDevice)).To(BeFalse())
		})

		It("regenerates a CertificateRequest with an unchanged trust anchor when its identity does not match the BMC IP", func() {
			mockServer, reconciler := setupDiscoveryTest()
			defer mockServer.Stop()

			dpuDevice := createTestDPUDevice(mockServer, "test-dpudevice-mtls-anchor-identity")
			caPEM, leafPEM := generateCAAndLeafServerCertPEM("10.9.9.9")
			setTrustBundle(reconciler, caPEM)
			createIssuedServerCertCR(reconciler, dpuDevice, leafPEM)

			basicAuthClient, err := rfclient.NewBasicAuthClient(context.Background(), dpuDevice.BMCAddress(), "root", "testpassword")
			Expect(err).NotTo(HaveOccurred())

			Expect(reconciler.setUpMTLS(ctx, dpuDevice, basicAuthClient)).NotTo(Succeed())
			Expect(serverCertCRExists(reconciler, dpuDevice)).To(BeFalse())
		})
	})

	Context("serverCertTrustAnchor", func() {
		It("changes with the trust bundle and with the issuer", func() {
			bundle := generateUnrelatedServerCertPEM()
			reconciler := &DPUDeviceReconciler{}
			anchor := reconciler.serverCertTrustAnchor(bundle)

			Expect(reconciler.serverCertTrustAnchor(bundle)).To(Equal(anchor))
			Expect(reconciler.serverCertTrustAnchor(generateUnrelatedServerCertPEM())).NotTo(Equal(anchor))

			reconciler.CAIssuerRef = certmanager.IssuerReference{Name: "another-issuer"}
			Expect(reconciler.serverCertTrustAnchor(bundle)).NotTo(Equal(anchor))
		})
	})
})

// generateUnrelatedServerCertPEM returns a self-signed leaf that does not chain to the mock BMC CA
// trust bundle used by setupDiscoveryTest.
func generateUnrelatedServerCertPEM() []byte {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "stale-bmc-server"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// generateCAAndLeafServerCertPEM returns a CA PEM and a leaf signed by that CA whose identity is
// pinned to leafHost (CN and IP SAN when leafHost is an IP).
func generateCAAndLeafServerCertPEM(leafHost string) (caPEM, leafPEM []byte) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: leafHost},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(leafHost); ip != nil {
		leafTmpl.IPAddresses = []net.IP{ip}
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caTmpl, &leafKey.PublicKey, caKey)
	Expect(err).NotTo(HaveOccurred())
	leafPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	return caPEM, leafPEM
}

var _ = Describe("issuedServerCertUsableForBMC", func() {
	It("accepts a leaf that chains to the CA and matches the BMC host", func() {
		caPEM, leafPEM := generateCAAndLeafServerCertPEM("10.1.2.3")
		Expect(issuedServerCertUsableForBMC(leafPEM, caPEM, "10.1.2.3")).To(Succeed())
	})

	It("rejects a leaf that does not chain to the provided CA bundle", func() {
		Expect(issuedServerCertUsableForBMC(generateUnrelatedServerCertPEM(), generateUnrelatedServerCertPEM(), "10.1.2.3")).NotTo(Succeed())
	})

	It("rejects a leaf that chains but does not match the BMC host", func() {
		caPEM, leafPEM := generateCAAndLeafServerCertPEM("10.9.9.9")
		err := issuedServerCertUsableForBMC(leafPEM, caPEM, "10.1.2.3")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("identity mismatch"))
	})
})

func findCondition(dpuDevice *provisioningv1.DPUDevice, conditionType string) *metav1.Condition {
	for i := range dpuDevice.GetConditions() {
		if dpuDevice.GetConditions()[i].Type == conditionType {
			return &dpuDevice.GetConditions()[i]
		}
	}
	return nil
}

// setupDiscoveryTest creates a mock Redfish server and reconciler with necessary secrets
// retireRecorder wraps a provider and records the endpoints the controller retires.
type retireRecorder struct {
	rfclient.ClientProvider
	retired []string
}

func (r *retireRecorder) RetireEndpoint(endpoint string) {
	r.retired = append(r.retired, endpoint)
	r.ClientProvider.RetireEndpoint(endpoint)
}

// expectedCMXNICs returns the status.nics the CMX mock BMC produces, ordered
// by LocationOrdinalValue.
func expectedCMXNICs() []provisioningv1.DPUDeviceNIC {
	return []provisioningv1.DPUDeviceNIC{
		{
			ID:           "CX_0",
			SerialNumber: "MT2510CX0",
			OPN:          "900-9X9CX-00CX-ST0",
			Model:        "ConnectX-9 800GE 2P NIC",
		},
		{
			ID:           "CX_1",
			SerialNumber: "MT2510CX1",
			OPN:          "900-9X9CX-00CX-ST0",
			Model:        "ConnectX-9 800GE 2P NIC",
		},
	}
}

// expectNothingDiscovered expects that discovery recorded no serial number, hardware detail or
// label on dpuDevice.
func expectNothingDiscovered(dpuDevice *provisioningv1.DPUDevice) {
	Expect(dpuDevice.Status.SerialNumber).To(BeNil())
	Expect(dpuDevice.Status.DPUType).To(BeEmpty())
	Expect(dpuDevice.Status.PSID).To(BeNil())
	Expect(dpuDevice.Status.OPN).To(BeNil())
	Expect(dpuDevice.Status.PF0MAC).To(BeNil())
	Expect(dpuDevice.Labels).To(BeEmpty())
}

func setupDiscoveryTest() (*mock.RedfishMockServer, *DPUDeviceReconciler) {
	scheme := runtime.NewScheme()
	_ = provisioningv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	mockServer, err := mock.CreateMockRedfishServer("BF-24.10", "testpassword")
	Expect(err).NotTo(HaveOccurred())

	bmcIP := mockServer.GetIPAddress()
	_, clientCrt, clientKey, _, _ := testutils.CreateMTLSCerts(bmcIP)

	caSecret := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dpf-ca-trust-bundle",
			Namespace: testNamespace,
		},
		Data: map[string]string{
			"ca.crt": caTrustBundleWithClientCA(mockServer.GetServerCertPEM()),
		},
	}

	clientSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dpf-provisioning-redfish-client-secret",
			Namespace: testNamespace,
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			"tls.crt": clientCrt,
			"tls.key": clientKey,
		},
	}

	clientSecretBF4 := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dpf-provisioning-redfish-client-secret-bf4",
			Namespace: testNamespace,
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			"tls.crt": clientCrt,
			"tls.key": clientKey,
		},
	}

	bmcPasswordSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      rfclient.BMCPasswordSecret,
			Namespace: testNamespace,
		},
		Data: map[string][]byte{
			"password": []byte("testpassword"),
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(caSecret, clientSecret, clientSecretBF4, bmcPasswordSecret).
		Build()

	reconciler := &DPUDeviceReconciler{
		Client:         fakeClient,
		RedfishClients: rfclient.NewProvider(fakeClient),
	}

	return mockServer, reconciler
}

// createTestDPUDevice creates a DPUDevice test object configured for the given mock server
func createTestDPUDevice(mockServer *mock.RedfishMockServer, name string) *provisioningv1.DPUDevice {
	bmcIP := mockServer.GetIPAddress()
	bmcPort := uint32(mockServer.GetPort())

	return &provisioningv1.DPUDevice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testNamespace,
		},
		Spec: provisioningv1.DPUDeviceSpec{
			SerialNumber: mock.DpuSerialNumber,
		},
		Status: provisioningv1.DPUDeviceStatus{
			BMCIP:   &bmcIP,
			BMCPort: &bmcPort,
		},
	}
}

// Helper to get CertificateRequest GVK
func crGVK() schema.GroupVersionKind {
	return schema.GroupVersionKind{
		Group:   "cert-manager.io",
		Version: "v1",
		Kind:    "CertificateRequest",
	}
}
