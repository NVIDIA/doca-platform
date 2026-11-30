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

package inventory

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/operator/utils"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	"github.com/nvidia/doca-platform/internal/release"
	"github.com/nvidia/doca-platform/pkg/bfcfg"
	"github.com/nvidia/doca-platform/pkg/certmanager"

	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	TestPVC = "test-pvc"
)

func TestDPFProvisioningControllerObjects_Parse(t *testing.T) {
	g := NewGomegaWithT(t)
	originalObjects, err := utils.BytesToUnstructured(provisioningControllerData)
	g.Expect(err).NotTo(HaveOccurred())

	iterate := func(op func(*unstructured.Unstructured) bool) []byte {
		ret := []*unstructured.Unstructured{}
		for _, obj := range originalObjects {
			cpy := obj.DeepCopy()
			include := op(cpy)
			if include {
				ret = append(ret, cpy)
			}
		}
		b, err := utils.UnstructuredToBytes(ret)
		g.Expect(err).NotTo(HaveOccurred())
		return b
	}

	correct := iterate(func(u *unstructured.Unstructured) bool { return true })
	missingDeployment := iterate(func(u *unstructured.Unstructured) bool {
		return u.GetKind() != string(DeploymentKind)
	})
	wrongName := iterate(func(u *unstructured.Unstructured) bool {
		if u.GetKind() == string(DeploymentKind) {
			u.SetName("wrong-name")
		}
		return true
	})
	tests := []struct {
		name      string
		data      []byte
		expectErr bool
	}{
		{
			name:      "should succeed",
			data:      correct,
			expectErr: false,
		},
		{
			name:      "fail if no Deployment in manifests",
			data:      missingDeployment,
			expectErr: true,
		},
		{
			name:      "fail if wrong Deployment name in manifests",
			data:      wrongName,
			expectErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := provisioningControllerObjects{
				data:            provisioningControllerData,
				bfbRegistryData: bfbRegistryData,
				platformCAData:  platformCAData,
			}
			p.data = tc.data
			if tc.expectErr {
				NewGomegaWithT(t).Expect(p.Parse()).To(HaveOccurred())
			} else {
				NewGomegaWithT(t).Expect(p.Parse()).NotTo(HaveOccurred())
			}
		})
	}
}

// getProvisioningManagerContainer returns the manager container of the generated provisioning
// controller Deployment, which is where the flags templated by the operator land.
func getProvisioningManagerContainer(g Gomega, objs []client.Object) *corev1.Container {
	for _, obj := range objs {
		if obj.GetObjectKind().GroupVersionKind().Kind != string(DeploymentKind) ||
			obj.GetName() != DPFProvisioningControllerName {
			continue
		}
		uns, ok := obj.(*unstructured.Unstructured)
		g.Expect(ok).To(BeTrue())
		deployment := &appsv1.Deployment{}
		g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(uns.UnstructuredContent(), deployment)).To(Succeed())
		for i, c := range deployment.Spec.Template.Spec.Containers {
			if c.Name == managerContainerName {
				return &deployment.Spec.Template.Spec.Containers[i]
			}
		}
	}
	g.Expect(false).To(BeTrue(), "manager container not found in the generated provisioning controller Deployment")
	return nil
}

//nolint:gocyclo
func TestProvisioningControllerObjects_GenerateManifests(t *testing.T) {
	g := NewWithT(t)
	originalObjs, err := utils.BytesToUnstructured(provisioningControllerData)
	g.Expect(err).NotTo(HaveOccurred())
	originalBFBRegistryObjs, err := utils.BytesToUnstructured(bfbRegistryData)
	g.Expect(err).NotTo(HaveOccurred())
	originalPlatformCAObjs, err := utils.BytesToUnstructured(platformCAData)
	g.Expect(err).NotTo(HaveOccurred())
	provCtrl := provisioningControllerObjects{
		data:            provisioningControllerData,
		bfbRegistryData: bfbRegistryData,
		platformCAData:  platformCAData,
	}
	g.Expect(provCtrl.Parse()).NotTo(HaveOccurred())
	defaults := &release.Defaults{}
	g.Expect(defaults.Parse()).To(Succeed())

	t.Run("no objects if disable is set", func(t *testing.T) {
		vars := newDefaultVariables(defaults)
		vars.DisableSystemComponents = map[operatorv1.ComponentName]bool{
			provCtrl.Name(): true,
		}
		objs, err := provCtrl.GenerateManifests(context.Background(), vars)
		if err != nil {
			t.Fatalf("failed to generate manifests: %v", err)
		}
		if len(objs) != 0 {
			t.Fatalf("manifests should not be generated when disabled: %v", objs)
		}
	})

	t.Run("fail if empty pvc", func(t *testing.T) {
		vars := newDefaultVariables(defaults)

		emptyStr := " "
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: &emptyStr,
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		// This test may need to be updated - empty string is now valid (uses hostPath)
		_, err := provCtrl.GenerateManifests(context.Background(), vars)
		NewGomegaWithT(t).Expect(err).NotTo(HaveOccurred())
	})

	t.Run("test setting namespaces", func(t *testing.T) {
		g := NewWithT(t)
		testNS := "foop"
		vars := newDefaultVariables(defaults)

		vars.Namespace = testNS
		pvcName := "pvc"
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: &pvcName,
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		objs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())
		for _, obj := range objs {
			// Check the cert manager annotation is updated
			annotations := obj.GetAnnotations()
			if value, ok := annotations["cert-manager.io/inject-ca-from"]; ok {
				parts := strings.Split(value, "/")
				g.Expect(parts[0]).To(Equal(testNS))
			}
			switch ObjectKind(obj.GetObjectKind().GroupVersionKind().Kind) {
			// Skip unnamespaced objects that don't have nested namespaces.
			case NamespaceKind, ClusterRoleKind, CustomResourceDefinitionKind:
				continue
			case ClusterRoleBindingKind:
				crb := &v1.ClusterRoleBinding{}
				uns, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(uns.UnstructuredContent(), crb)).To(Succeed())
				for _, subject := range crb.Subjects {
					g.Expect(subject.Namespace).To(Equal(testNS))
				}
			case RoleBindingKind:
				g.Expect(obj.GetNamespace()).To(Equal(testNS))
				rb := &v1.RoleBinding{}
				uns, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(uns.UnstructuredContent(), rb)).To(Succeed())
				for _, subject := range rb.Subjects {
					g.Expect(subject.Namespace).To(Equal(testNS))
				}
			case ValidatingWebhookConfigurationKind:
				vwc := &admissionregistrationv1.ValidatingWebhookConfiguration{}
				uns, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(uns.UnstructuredContent(), vwc)).To(Succeed())
				g.Expect(ok).To(BeTrue())
				for _, webhook := range vwc.Webhooks {
					g.Expect(webhook.ClientConfig.Service.Namespace).To(Equal(testNS))
				}
			case MutatingWebhookConfigurationKind:
				typedObject := &admissionregistrationv1.MutatingWebhookConfiguration{}
				uns, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(uns.UnstructuredContent(), typedObject)).To(Succeed())
				g.Expect(ok).To(BeTrue())
				for _, webhook := range typedObject.Webhooks {
					g.Expect(webhook.ClientConfig.Service.Namespace).To(Equal(testNS))
				}
			case CertificateKind:
				g.Expect(obj.GetNamespace()).To(Equal(testNS))
				uns, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				// A CA certificate such as the platform intermediate serves no hostname and carries no
				// dnsNames, so there is nothing to rewrite the namespace into.
				certs, ok, _ := unstructured.NestedSlice(uns.UnstructuredContent(), "spec", "dnsNames")
				g.Expect(ok || obj.GetName() == operatorv1.PlatformIntermediateCAName).To(BeTrue())
				if obj.GetName() == "bfb-registry-server-cert" {
					// The SANs are set from the variables, and include the short Service name.
					g.Expect(certs).To(ContainElement("bfb-registry." + testNS + ".svc"))
					continue
				}
				for i := range certs {
					s, ok := certs[i].(string)
					g.Expect(ok).To(BeTrue())
					// services take the form ${SERVICE_NAME}.${SERVICE_NAMESPACE}.${SERVICE_DOMAIN}.svc
					parts := strings.Split(s, ".")
					// Set the second part as the namespace and reset the string and field.
					g.Expect(parts[1]).To(Equal(testNS))
				}
			default:
				g.Expect(obj.GetNamespace()).To(Equal(testNS))
			}

		}
	})

	// This test is customized for the current Provisioning manifest, internal/operator/inventory/manifests/provisioning-controller.yaml.
	// These tests should be reviewed every time the manifest is updated
	t.Run("test field modification", func(t *testing.T) {
		ns := "namespace-one"
		g := NewGomegaWithT(t)
		expectedPVC := TestPVC
		expectedImagePullSecret1 := "test-image-pull-secret"
		expectedImagePullSecret2 := "test-image-pull-secret-2"
		expectedKubernetesAPIServerVIP := "192.168.1.1"
		expectedKubernetesAPIServerPort := 6443
		expectedDmsTimeout := 20
		expectedMultiDPUOperationsSyncWaitTime := "30s"
		vars := newDefaultVariables(defaults)
		vars.Namespace = ns
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName:   &expectedPVC,
			DMSTimeout:                     &expectedDmsTimeout,
			MultiDPUOperationsSyncWaitTime: 30 * time.Second,
			DeploymentMode:                 operatorv1.DeploymentModeHostTrusted,
		}
		vars.ImagePullSecrets = []string{expectedImagePullSecret1, expectedImagePullSecret2}
		vars.KubernetesAPIServerVIP = &expectedKubernetesAPIServerVIP
		vars.KubernetesAPIServerPort = &expectedKubernetesAPIServerPort
		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		// The platform intermediate CA and the issuer over it are added by GenerateManifests rather
		// than read from the embedded manifest, so they are not part of the parsed originals. The
		// legacy provisioning CA chain goes the other way: it is in the embedded manifest, and
		// GenerateManifests drops it unless a migration still needs it.
		// The registry Deployment is only emitted when the BFB PVC is ReadWriteMany, which these
		// variables are not.
		g.Expect(generatedObjs).To(HaveLen(
			len(originalObjs) - legacyProvisioningCAObjectCount +
				len(originalBFBRegistryObjs) - 1 + len(originalPlatformCAObjs)))

		// Expect the namespaces for the namespace scoped objects to equal the namespace in variables.
		for _, obj := range generatedObjs {
			if !isClusterScoped(obj.GetObjectKind().GroupVersionKind().Kind) {
				g.Expect(obj.GetNamespace()).To(Equal(ns), obj.GetObjectKind().GroupVersionKind().String())
			}
		}
		gotDeployment := &appsv1.Deployment{}
		for i, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deployment, ok := generatedObjs[i].(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(deployment.UnstructuredContent(), gotDeployment)).ToNot(HaveOccurred())
				continue
			}
			if obj.GetObjectKind().GroupVersionKind().Kind == "Service" && obj.GetName() == webhookServiceName {
				uns := obj.(*unstructured.Unstructured)
				selector, found, err := unstructured.NestedMap(uns.UnstructuredContent(), "spec", "selector")
				g.Expect(found).To(BeTrue())
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(selector[operatorv1.DPFComponentLabelKey]).To(Equal(DPFProvisioningControllerName))
			}
		}
		// * ensure deployment contains NodeAffinity
		g.Expect(*gotDeployment.Spec.Template.Spec.Affinity.NodeAffinity).To(Equal(controlPlaneNodeAffinity))

		// * ensure the component label is set
		g.Expect(gotDeployment.Spec.Template.Labels[operatorv1.DPFComponentLabelKey]).To(Equal(DPFProvisioningControllerName))
		// * ensure that the expected modifications have been made to the deployment.
		g.Expect(gotDeployment).NotTo(BeNil())
		g.Expect(gotDeployment.Spec.Template.Spec.ImagePullSecrets).To(HaveLen(2))
		g.Expect(gotDeployment.Spec.Template.Spec.ImagePullSecrets[0].Name).To(Equal(expectedImagePullSecret1))
		g.Expect(gotDeployment.Spec.Template.Spec.ImagePullSecrets[1].Name).To(Equal(expectedImagePullSecret2))
		// * check bfb pvc (no init container when using PVC)
		g.Expect(gotDeployment.Spec.Template.Spec.Volumes).To(HaveLen(6))
		g.Expect(gotDeployment.Spec.Template.Spec.Volumes[1].PersistentVolumeClaim).NotTo(BeNil())
		g.Expect(gotDeployment.Spec.Template.Spec.Volumes[1].PersistentVolumeClaim.ClaimName).To(Equal(expectedPVC))
		g.Expect(gotDeployment.Spec.Template.Spec.InitContainers).To(BeEmpty(), "no init container when BFB PVC is set")
		// * check args of the manager container
		var container *corev1.Container
		for _, c := range gotDeployment.Spec.Template.Spec.Containers {
			if c.Name == managerContainerName {
				container = c.DeepCopy()
				break
			}
		}
		g.Expect(container).NotTo(BeNil())
		expectedArgs := []string{
			"--leader-elect",
			"--v=3",
			fmt.Sprintf("--dms-image=%s", defaults.DMSImage),
			fmt.Sprintf("--bfb-pvc=%s", expectedPVC),
			"--redfish-client-cert-dir=/etc/dpf/redfish-client-cert",
			fmt.Sprintf("--image-pull-secrets=%s", strings.Join([]string{expectedImagePullSecret1, expectedImagePullSecret2}, ",")),
			fmt.Sprintf("--dms-timeout=%d", expectedDmsTimeout),
			fmt.Sprintf("--dpu-install-interface=%s", provisioningv1.InstallViaHostAgent),
			fmt.Sprintf("--deployment-mode=%s", operatorv1.DeploymentModeHostTrusted),
			fmt.Sprintf("--dms-pod-envs=KUBERNETES_SERVICE_HOST=%s,KUBERNETES_SERVICE_PORT=%d", expectedKubernetesAPIServerVIP, expectedKubernetesAPIServerPort),
			fmt.Sprintf("--multi-dpu-operations-sync-wait-time=%s", expectedMultiDPUOperationsSyncWaitTime),
			"--bfb-registry-load-balancer-address=",
			fmt.Sprintf("--ca-issuer-name=%s", operatorv1.PlatformIssuerName),
			fmt.Sprintf("--ca-issuer-kind=%s", operatorv1.CertManagerIssuerKind),
			fmt.Sprintf("--ca-issuer-group=%s", operatorv1.CertManagerGroup),
			fmt.Sprintf("--ca-trust-bundle-configmap-name=%s", operatorv1.DefaultCATrustBundleConfigMapName),
		}
		g.Expect(gotDeployment.Spec.Template.Spec.Containers).To(HaveLen(2))
		g.Expect(container.Args).To(HaveLen(len(expectedArgs)))
		for i, ea := range expectedArgs {
			g.Expect(container.Args[i]).To(Equal(ea))
		}
	})

	t.Run("test the leaf issuer flag is the platform issuer in both CA modes", func(t *testing.T) {
		g := NewGomegaWithT(t)
		newVars := func() Variables {
			vars := newDefaultVariables(defaults)
			vars.DPFProvisioningController = DPFProvisioningVariables{
				BFBPersistentVolumeClaimName: ptr.To("pvc"),
				DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
			}
			return vars
		}
		// The anchor above the intermediate CA is what a mode switch changes. The leaf issuer below
		// it does not move, so the controllers keep minting under the same authority and a switch
		// does not roll them out.
		externalIssuer := newVars()
		externalIssuer.PlatformCAIssuerRef = certmanager.IssuerReference{
			Name:  "customer-issuer",
			Kind:  operatorv1.CertManagerClusterIssuerKind,
			Group: operatorv1.CertManagerGroup,
		}

		for name, vars := range map[string]Variables{"self signed": newVars(), "external issuer": externalIssuer} {
			generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
			g.Expect(err).NotTo(HaveOccurred(), name)

			container := getProvisioningManagerContainer(g, generatedObjs)
			g.Expect(container.Args).To(ContainElements(
				fmt.Sprintf("--ca-issuer-name=%s", operatorv1.PlatformIssuerName),
				fmt.Sprintf("--ca-issuer-kind=%s", operatorv1.CertManagerIssuerKind),
				fmt.Sprintf("--ca-issuer-group=%s", operatorv1.CertManagerGroup),
			), name)
		}
	})

	t.Run("test the trust bundle flag follows the configured name", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To("pvc"),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		vars.CATrustBundleConfigMapName = "customer-trust-bundle"

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		container := getProvisioningManagerContainer(g, generatedObjs)
		g.Expect(container.Args).To(ContainElement("--ca-trust-bundle-configmap-name=customer-trust-bundle"))
	})

	t.Run("test the provisioning leaves are signed by the platform issuer", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To("pvc"),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		issuerNames := map[string]string{}
		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind != string(CertificateKind) {
				continue
			}
			uns, ok := obj.(*unstructured.Unstructured)
			g.Expect(ok).To(BeTrue())
			name, _, err := unstructured.NestedString(uns.UnstructuredContent(), "spec", "issuerRef", "name")
			g.Expect(err).NotTo(HaveOccurred())
			issuerNames[obj.GetName()] = name
		}

		g.Expect(issuerNames).To(HaveKeyWithValue("dpf-provisioning-redfish-client-cert", operatorv1.PlatformIssuerName))
		g.Expect(issuerNames).To(HaveKeyWithValue("dpf-provisioning-redfish-client-cert-bf4", operatorv1.PlatformIssuerName))
		// The webhook chain belongs to the webhooks FR and is deliberately left where it is.
		g.Expect(issuerNames).To(HaveKeyWithValue("dpf-provisioning-serving-cert", "dpf-webhook-issuer"))
		// Nobody consumes this one, so it is not carried onto the shared hierarchy.
		g.Expect(issuerNames).NotTo(HaveKey("dpf-provisioning-client-cert"))
	})

	t.Run("test the provisioning leaves are held on the legacy issuer while the migration runs", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To("pvc"),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		vars.RetainLegacyProvisioningCA = true
		vars.HoldLeavesOnLegacyProvisioningIssuer = true

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		issuerNames := map[string]string{}
		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind != string(CertificateKind) {
				continue
			}
			uns, ok := obj.(*unstructured.Unstructured)
			g.Expect(ok).To(BeTrue())
			name, _, err := unstructured.NestedString(uns.UnstructuredContent(), "spec", "issuerRef", "name")
			g.Expect(err).NotTo(HaveOccurred())
			issuerNames[obj.GetName()] = name
		}

		g.Expect(issuerNames).To(HaveKeyWithValue("dpf-provisioning-redfish-client-cert", operatorv1.LegacyProvisioningIssuerName))
		g.Expect(issuerNames).To(HaveKeyWithValue("dpf-provisioning-redfish-client-cert-bf4", operatorv1.LegacyProvisioningIssuerName))
		// The platform CA itself is what the migration is reissuing, under the anchor above it.
		g.Expect(issuerNames).To(HaveKeyWithValue(operatorv1.PlatformIntermediateCAName, vars.PlatformCAIssuerRef.Name))
		g.Expect(issuerNames).To(HaveKeyWithValue("dpf-provisioning-serving-cert", "dpf-webhook-issuer"))

		// The certificates the controller has signed at runtime are held with them.
		container := getProvisioningManagerContainer(g, generatedObjs)
		g.Expect(container.Args).To(ContainElement(fmt.Sprintf("--ca-issuer-name=%s", operatorv1.LegacyProvisioningIssuerName)))
		g.Expect(container.Args).NotTo(ContainElement(fmt.Sprintf("--ca-issuer-name=%s", operatorv1.PlatformIssuerName)))
	})

	t.Run("test the platform CA is requested with the subject it carries", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To("pvc"),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		// A cluster the upgrade migration carried a provisioning CA into: the platform CA has to be
		// requested under that CA's subject, since a certificate over the adopted key with a subject
		// of its own validates none of the certificates the peers hold.
		vars.PlatformCACommonName = "dpf-provisioning-ca-cert"

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		platformCA := findCertificate(g, generatedObjs, operatorv1.PlatformIntermediateCAName)
		commonName, found, err := unstructured.NestedString(platformCA.UnstructuredContent(), "spec", "commonName")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(commonName).To(Equal("dpf-provisioning-ca-cert"))
	})

	t.Run("test the platform CA keeps the subject of the manifest when nothing was migrated", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To("pvc"),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		platformCA := findCertificate(g, generatedObjs, operatorv1.PlatformIntermediateCAName)
		commonName, found, err := unstructured.NestedString(platformCA.UnstructuredContent(), "spec", "commonName")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(commonName).To(Equal(operatorv1.PlatformIntermediateCAName))
	})

	t.Run("test the legacy provisioning CA chain is not generated once the migration has retired it", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To("pvc"),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		// The upgrade migration carries the keypair of this chain into the platform intermediate CA
		// and deletes its Secret. Not generating the chain over that Secret is what has the ApplySet
		// prune it; generating it again would recreate what the migration removed, and have
		// cert-manager issue a fresh keypair into the Secret it deleted.
		names := map[string]struct{}{}
		for _, obj := range generatedObjs {
			names[obj.GetName()] = struct{}{}
		}
		g.Expect(names).NotTo(HaveKey(operatorv1.LegacyProvisioningCACertificateName))
		g.Expect(names).NotTo(HaveKey(operatorv1.LegacyProvisioningIssuerName))
		g.Expect(names).NotTo(HaveKey(operatorv1.LegacyProvisioningSelfSignedIssuerName))
	})

	t.Run("test the legacy provisioning CA chain is generated while the migration still needs it", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To("pvc"),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		// An upgraded cluster whose legacy CA Secret is still there. Leaving the chain out of the
		// desired inventory here would have the ApplySet prune it: the keypair the migration is
		// carrying over, the pin that tells it a CA rotation is in flight, and the certificate the
		// trust bundle publishes for every leaf not yet reissued.
		vars.RetainLegacyProvisioningCA = true

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		names := map[string]struct{}{}
		for _, obj := range generatedObjs {
			names[obj.GetName()] = struct{}{}
		}
		g.Expect(names).To(HaveKey(operatorv1.LegacyProvisioningCACertificateName))
		g.Expect(names).To(HaveKey(operatorv1.LegacyProvisioningIssuerName))
		g.Expect(names).To(HaveKey(operatorv1.LegacyProvisioningSelfSignedIssuerName))

		// The leaves stay on the platform issuer regardless: the chain is retained so the migration
		// can finish, not so anything goes back to being signed by it.
		issuerNames := map[string]string{}
		for _, obj := range generatedObjs {
			if ObjectKind(obj.GetObjectKind().GroupVersionKind().Kind) != CertificateKind {
				continue
			}
			u, ok := obj.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			name, _, _ := unstructured.NestedString(u.UnstructuredContent(), "spec", "issuerRef", "name")
			issuerNames[obj.GetName()] = name
		}
		g.Expect(issuerNames).To(HaveKeyWithValue("dpf-provisioning-redfish-client-cert", operatorv1.PlatformIssuerName))
		g.Expect(issuerNames).To(HaveKeyWithValue("dpf-provisioning-redfish-client-cert-bf4", operatorv1.PlatformIssuerName))

		// Unpinned, the Issuer signs with the Secret of its own chain.
		g.Expect(legacyProvisioningIssuerCASecret(g, generatedObjs)).To(Equal(operatorv1.LegacyProvisioningCASecretName))
	})

	t.Run("test the retained legacy provisioning Issuer keeps the Secret a CA rotation pinned it to", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To("pvc"),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		vars.RetainLegacyProvisioningCA = true
		// A cluster upgraded in the middle of a rotation of the legacy CA. The apply forces
		// ownership of what it sets, so emitting the Secret of the chain here would take the pin
		// away from that rotation, and with it the only thing that tells the migration one is in
		// flight: it would decline to migrate this reconcile and then migrate on the next.
		vars.LegacyProvisioningIssuerCASecretName = "dpf-provisioning-ca-secret-old"

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		g.Expect(legacyProvisioningIssuerCASecret(g, generatedObjs)).To(Equal("dpf-provisioning-ca-secret-old"))
	})

	t.Run("test hostPath BFB and init container when no PVC", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: nil, // no PVC: use hostPath
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())
		var gotDeployment *appsv1.Deployment
		for i, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deployment, ok := generatedObjs[i].(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				gotDeployment = &appsv1.Deployment{}
				g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(deployment.UnstructuredContent(), gotDeployment)).ToNot(HaveOccurred())
				break
			}
		}
		g.Expect(gotDeployment).NotTo(BeNil())
		// hostPath at bfbHostPathPath
		var bfbVol *corev1.Volume
		for i := range gotDeployment.Spec.Template.Spec.Volumes {
			if gotDeployment.Spec.Template.Spec.Volumes[i].Name == bfbVolumeName {
				bfbVol = &gotDeployment.Spec.Template.Spec.Volumes[i]
				break
			}
		}
		g.Expect(bfbVol).NotTo(BeNil())
		g.Expect(bfbVol.HostPath).NotTo(BeNil())
		g.Expect(bfbVol.HostPath.Path).To(Equal(bfbHostPathPath))
		g.Expect(bfbVol.PersistentVolumeClaim).To(BeNil())
		g.Expect(gotDeployment.Spec.Template.Spec.InitContainers).To(HaveLen(1))
		initC := gotDeployment.Spec.Template.Spec.InitContainers[0]
		g.Expect(initC.Name).To(Equal(prepareLocalStorageInitContainerName))
		g.Expect(initC.SecurityContext).NotTo(BeNil())
		g.Expect(initC.SecurityContext.RunAsUser).NotTo(BeNil())
		g.Expect(*initC.SecurityContext.RunAsUser).To(Equal(int64(0)))
		g.Expect(initC.VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: bfbVolumeName, MountPath: "/bfb"}))
		g.Expect(initC.Command).To(Equal([]string{"sh", "-c", "mkdir -p /bfb && chown -R 65532:65532 /bfb"}))

		var managerC *corev1.Container
		for i := range gotDeployment.Spec.Template.Spec.Containers {
			if gotDeployment.Spec.Template.Spec.Containers[i].Name == managerContainerName {
				managerC = &gotDeployment.Spec.Template.Spec.Containers[i]
				break
			}
		}
		g.Expect(managerC).NotTo(BeNil())
		g.Expect(managerC.Args).To(ContainElement("--bfb-pvc="), "hostPath mode must set --bfb-pvc= (empty)")
		var hasNodeName bool
		for _, e := range managerC.Env {
			if e.Name == "NODE_NAME" && e.ValueFrom != nil {
				hasNodeName = true
			}
			// Nothing reads the node IP since the Operator owns the server certificate.
			g.Expect(e.Name).NotTo(Equal("NODE_IP"))
		}
		g.Expect(hasNodeName).To(BeTrue())
	})

	t.Run("test adding a custom bfb cfg configmap", func(t *testing.T) {
		g := NewGomegaWithT(t)

		expectedPVC := TestPVC
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: &expectedPVC,
			BFCFGTemplateConfig:          ptr.To("configmap"),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())
		gotDeployment := &appsv1.Deployment{}
		for i, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deployment, ok := generatedObjs[i].(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(deployment.UnstructuredContent(), gotDeployment)).ToNot(HaveOccurred())
				continue
			}
		}
		podTemplate := gotDeployment.Spec.Template
		// * ensure that the expected modifications have been made to the deployment.
		g.Expect(gotDeployment).NotTo(BeNil())
		g.Expect(podTemplate.Spec.Containers).To(HaveLen(2))
		// * ensure the arg is added to the container
		g.Expect(podTemplate.Spec.Containers[0].Args).To(ContainElement(fmt.Sprintf("--bf-cfg-template-file=%s", "/bfb-config/bf.cfg.template")))
		// * ensure the volume is added to the pod spec
		g.Expect(podTemplate.Spec.Volumes).To(ContainElement(corev1.Volume{
			Name: customBFConfigVolumeName,
			VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: *vars.DPFProvisioningController.BFCFGTemplateConfig},
				Items: []corev1.KeyToPath{
					{
						Key:  bfcfg.ConfigMapDataKey,
						Path: customBFConfigFileName,
					},
				},
			}},
		}))

		// *ensure the volumemount is added ot the pod spec
		g.Expect(podTemplate.Spec.Containers[0].VolumeMounts).To(
			ContainElement(corev1.VolumeMount{
				Name:      customBFConfigVolumeName,
				MountPath: "/bfb-config",
			}))
	})

	t.Run("test setting resources", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To("pvc"),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}

		// Set resources
		vars.Resources[provCtrl.Name().WithContainer(operatorv1.ControllerManagerContainer)] = corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("500m"),
				corev1.ResourceMemory: resource.MustParse("512Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("500m"),
				corev1.ResourceMemory: resource.MustParse("512Mi"),
			},
		}

		objs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		for _, obj := range objs {
			if obj.GetObjectKind().GroupVersionKind().Kind != string(DeploymentKind) {
				continue
			}

			deployment := &appsv1.Deployment{}
			uns, ok := obj.(*unstructured.Unstructured)
			g.Expect(ok).To(BeTrue())
			g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(uns.UnstructuredContent(), deployment)).To(Succeed())

			// Check resources
			expectedResources := &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("500m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				},
			}
			g.Expect(deployment.Spec.Template.Spec.Containers[0].Resources).To(Equal(*expectedResources))
		}
	})

	t.Run("test setting hostagent dns policy", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		dnsPolicy := corev1.DNSDefault
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To("pvc"),
			HostAgentDNSPolicy:           &dnsPolicy,
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}

		objs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		for _, obj := range objs {
			if obj.GetObjectKind().GroupVersionKind().Kind != string(DeploymentKind) {
				continue
			}

			deployment := &appsv1.Deployment{}
			uns, ok := obj.(*unstructured.Unstructured)
			g.Expect(ok).To(BeTrue())
			g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(uns.UnstructuredContent(), deployment)).To(Succeed())

			container := getManagerContainer(deployment)
			g.Expect(container).NotTo(BeNil())
			g.Expect(container.Args).To(ContainElement("--hostagent-dns-policy=Default"))
		}
	})

	t.Run("test setting tracing flags", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To("pvc"),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		vars.Tracing.Endpoint = "http://collector:4318"

		objs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		for _, obj := range objs {
			if obj.GetObjectKind().GroupVersionKind().Kind != string(DeploymentKind) {
				continue
			}
			deployment := &appsv1.Deployment{}
			uns, ok := obj.(*unstructured.Unstructured)
			g.Expect(ok).To(BeTrue())
			g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(uns.UnstructuredContent(), deployment)).To(Succeed())
			g.Expect(getManagerContainer(deployment).Args).To(ContainElement("--otel-tracing-endpoint=http://collector:4318"))
		}
	})

	t.Run("test tracing flags are not set when tracing is disabled", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To("pvc"),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		vars.Tracing.Endpoint = "http://collector:4318"
		vars.DisableTracing = map[operatorv1.ComponentName]bool{operatorv1.ProvisioningControllerName: true}

		objs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		checked := 0
		for _, obj := range objs {
			if obj.GetObjectKind().GroupVersionKind().Kind != string(DeploymentKind) {
				continue
			}
			deployment := &appsv1.Deployment{}
			uns, ok := obj.(*unstructured.Unstructured)
			g.Expect(ok).To(BeTrue())
			g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(uns.UnstructuredContent(), deployment)).To(Succeed())
			g.Expect(getManagerContainer(deployment).Args).ToNot(ContainElement(HavePrefix("--otel-tracing-")))
			checked++
		}
		g.Expect(checked).To(BeNumerically(">", 0), "no Deployment was generated")
	})

	t.Run("test tracing flags are set when only another controller opted out", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To("pvc"),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		vars.Tracing.Endpoint = "http://collector:4318"
		vars.DisableTracing = map[operatorv1.ComponentName]bool{operatorv1.DPUServiceControllerName: true}

		objs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		checked := 0
		for _, obj := range objs {
			if obj.GetObjectKind().GroupVersionKind().Kind != string(DeploymentKind) {
				continue
			}
			deployment := &appsv1.Deployment{}
			uns, ok := obj.(*unstructured.Unstructured)
			g.Expect(ok).To(BeTrue())
			g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(uns.UnstructuredContent(), deployment)).To(Succeed())
			g.Expect(getManagerContainer(deployment).Args).To(ContainElement("--otel-tracing-endpoint=http://collector:4318"))
			checked++
		}
		g.Expect(checked).To(BeNumerically(">", 0), "no Deployment was generated")
	})

	t.Run("test hostagent dns policy not set when nil", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To("pvc"),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}

		objs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		for _, obj := range objs {
			if obj.GetObjectKind().GroupVersionKind().Kind != string(DeploymentKind) {
				continue
			}

			deployment := &appsv1.Deployment{}
			uns, ok := obj.(*unstructured.Unstructured)
			g.Expect(ok).To(BeTrue())
			g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(uns.UnstructuredContent(), deployment)).To(Succeed())

			container := getManagerContainer(deployment)
			g.Expect(container).NotTo(BeNil())
			for _, arg := range container.Args {
				g.Expect(arg).NotTo(HavePrefix("--hostagent-dns-policy="))
			}
		}
	})
}

func TestDPFProvisioningControllerObjects_GenerateBFBRegistryManifests(t *testing.T) {
	g := NewGomegaWithT(t)

	defaults := release.NewDefaults()
	err := defaults.Parse()
	g.Expect(err).NotTo(HaveOccurred())

	provCtrl := &provisioningControllerObjects{
		data:            provisioningControllerData,
		bfbRegistryData: bfbRegistryData,
		platformCAData:  platformCAData,
	}
	err = provCtrl.Parse()
	g.Expect(err).NotTo(HaveOccurred())

	t.Run("test generating bfb-registry manifests with redfish install interface", func(t *testing.T) {
		g := NewGomegaWithT(t)

		expectedPVC := TestPVC
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: &expectedPVC,
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
			InstallInterface: &operatorv1.ProvisioningInstallInterface{
				InstallViaRedfish: &operatorv1.InstallViaRedfish{
					BFBRegistryAddress: "registry-address",
					BFBRegistry: &operatorv1.BFBRegistryConfiguration{
						Port: ptr.To(9090),
					},
				},
			},
		}
		vars.Images[operatorv1.BFBRegistryName.String()] = "registry-image:latest"

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		// BFB registry runs as sidecar in the Deployment (no DaemonSet)
		var deployment *appsv1.Deployment
		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deploy := &appsv1.Deployment{}
				unstructuredObj, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				err := runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.UnstructuredContent(), deploy)
				g.Expect(err).NotTo(HaveOccurred())
				deployment = deploy
				break
			}
		}

		g.Expect(deployment).NotTo(BeNil())
		g.Expect(deployment.Spec.Template.Spec.Containers).To(HaveLen(2))

		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--dpu-install-interface=redfish"))
		for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
			g.Expect(arg).NotTo(HavePrefix("--bfb-registry="), "provisioning manager no longer takes --bfb-registry")
		}
	})

	t.Run("test generating bfb-registry manifests with default port when BFBRegistry is nil", func(t *testing.T) {
		g := NewGomegaWithT(t)

		expectedPVC := TestPVC
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: &expectedPVC,
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
			InstallInterface: &operatorv1.ProvisioningInstallInterface{
				InstallViaRedfish: &operatorv1.InstallViaRedfish{
					BFBRegistryAddress: "registry-address",
					// BFBRegistry is nil
				},
			},
		}
		vars.Images[operatorv1.BFBRegistryName.String()] = "registry-image:latest"

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		var deployment *appsv1.Deployment
		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deploy := &appsv1.Deployment{}
				unstructuredObj, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				err := runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.UnstructuredContent(), deploy)
				g.Expect(err).NotTo(HaveOccurred())
				deployment = deploy
				break
			}
		}

		g.Expect(deployment).NotTo(BeNil())
		g.Expect(deployment.Spec.Template.Spec.Containers).To(HaveLen(2))
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--dpu-install-interface=redfish"))
	})

	t.Run("test Registry LoadBalancerAddress is passed as --bfb-registry-load-balancer-address", func(t *testing.T) {
		g := NewGomegaWithT(t)

		expectedPVC := TestPVC
		lbAddr := "http://lb.example.com:8080"
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: &expectedPVC,
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
			Registry: &operatorv1.RegistryConfiguration{
				LoadBalancerAddress: ptr.To(lbAddr),
			},
		}

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		var deployment *appsv1.Deployment
		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deploy := &appsv1.Deployment{}
				unstructuredObj, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				err := runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.UnstructuredContent(), deploy)
				g.Expect(err).NotTo(HaveOccurred())
				deployment = deploy
				break
			}
		}

		g.Expect(deployment).NotTo(BeNil())
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--bfb-registry-load-balancer-address=" + lbAddr))
	})
}

func TestDPFProvisioningControllerObjects_setMaxDPUParallelInstallations(t *testing.T) {
	g := NewGomegaWithT(t)

	defaults := release.NewDefaults()
	err := defaults.Parse()
	g.Expect(err).NotTo(HaveOccurred())

	provCtrl := &provisioningControllerObjects{
		data:            provisioningControllerData,
		bfbRegistryData: bfbRegistryData,
		platformCAData:  platformCAData,
	}
	err = provCtrl.Parse()
	g.Expect(err).NotTo(HaveOccurred())

	t.Run("test setting max DPU parallel installations", func(t *testing.T) {
		g := NewGomegaWithT(t)

		expectedPVC := TestPVC
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName:     &expectedPVC,
			DeploymentMode:                   operatorv1.DeploymentModeHostTrusted,
			MaxDPUParallelInstallations:      ptr.To(int32(10)),
			DPUMaxConcurrentReconciles:       25,
			DPUDeviceMaxConcurrentReconciles: 7,
		}

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		// Verify deployment has the correct flags
		var deployment *appsv1.Deployment
		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deploy := &appsv1.Deployment{}
				unstructuredObj, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				err := runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.UnstructuredContent(), deploy)
				g.Expect(err).NotTo(HaveOccurred())
				deployment = deploy
				break
			}
		}

		g.Expect(deployment).NotTo(BeNil())
		g.Expect(deployment.Spec.Template.Spec.Containers).To(HaveLen(2))
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--max-dpu-parallel-installations=10"))
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--dpu-max-concurrent-reconciles=25"))
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--dpudevice-max-concurrent-reconciles=7"))
	})

	t.Run("test DPU max concurrent reconciles without a DPUDevice value", func(t *testing.T) {
		g := NewGomegaWithT(t)

		expectedPVC := TestPVC
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: &expectedPVC,
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
			DPUMaxConcurrentReconciles:   25,
		}

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		var deployment *appsv1.Deployment
		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deploy := &appsv1.Deployment{}
				unstructuredObj, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				err := runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.UnstructuredContent(), deploy)
				g.Expect(err).NotTo(HaveOccurred())
				deployment = deploy
				break
			}
		}

		// The DPUDevice flag is independent of the DPU one and stays out when unset.
		g.Expect(deployment).NotTo(BeNil())
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--dpu-max-concurrent-reconciles=25"))
		for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
			g.Expect(arg).NotTo(ContainSubstring("--dpudevice-max-concurrent-reconciles"))
		}
	})

	t.Run("test default (unset) max DPU parallel installations", func(t *testing.T) {
		g := NewGomegaWithT(t)

		expectedPVC := TestPVC
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: &expectedPVC,
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		var deployment *appsv1.Deployment
		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deploy := &appsv1.Deployment{}
				unstructuredObj, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				err := runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.UnstructuredContent(), deploy)
				g.Expect(err).NotTo(HaveOccurred())
				deployment = deploy
				break
			}
		}

		g.Expect(deployment).NotTo(BeNil())
		g.Expect(deployment.Spec.Template.Spec.Containers).To(HaveLen(2))
		for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
			g.Expect(arg).NotTo(ContainSubstring("--max-dpu-parallel-installations"))
			g.Expect(arg).NotTo(ContainSubstring("--dpu-max-concurrent-reconciles"))
			g.Expect(arg).NotTo(ContainSubstring("--dpudevice-max-concurrent-reconciles"))
		}
	})

	t.Run("test 1 max DPU parallel installations", func(t *testing.T) {
		g := NewGomegaWithT(t)

		expectedPVC := TestPVC
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: &expectedPVC,
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
			MaxDPUParallelInstallations:  ptr.To(int32(1)),
		}

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		// Verify deployment has the correct flags
		var deployment *appsv1.Deployment
		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deploy := &appsv1.Deployment{}
				unstructuredObj, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				err := runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.UnstructuredContent(), deploy)
				g.Expect(err).NotTo(HaveOccurred())
				deployment = deploy
				break
			}
		}

		g.Expect(deployment).NotTo(BeNil())
		g.Expect(deployment.Spec.Template.Spec.Containers).To(HaveLen(2))
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--max-dpu-parallel-installations=1"))
	})

	t.Run("test negative max DPU parallel installations", func(t *testing.T) {
		g := NewGomegaWithT(t)

		expectedPVC := TestPVC
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: &expectedPVC,
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
			MaxDPUParallelInstallations:  ptr.To(int32(-1)),
		}

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		// Verify deployment has the correct flags
		var deployment *appsv1.Deployment
		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deploy := &appsv1.Deployment{}
				unstructuredObj, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				err := runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.UnstructuredContent(), deploy)
				g.Expect(err).NotTo(HaveOccurred())
				deployment = deploy
				break
			}
		}

		g.Expect(deployment).NotTo(BeNil())
		g.Expect(deployment.Spec.Template.Spec.Containers).To(HaveLen(2))
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--max-dpu-parallel-installations=-1"))
	})

	t.Run("test large max DPU parallel installations", func(t *testing.T) {
		g := NewGomegaWithT(t)

		expectedPVC := TestPVC
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: &expectedPVC,
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
			MaxDPUParallelInstallations:  ptr.To(int32(1000)),
		}

		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		// Verify deployment has the correct flags
		var deployment *appsv1.Deployment
		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deploy := &appsv1.Deployment{}
				unstructuredObj, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				err := runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.UnstructuredContent(), deploy)
				g.Expect(err).NotTo(HaveOccurred())
				deployment = deploy
				break
			}
		}

		g.Expect(deployment).NotTo(BeNil())
		g.Expect(deployment.Spec.Template.Spec.Containers).To(HaveLen(2))
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--max-dpu-parallel-installations=1000"))
	})
}

func TestDPFProvisioningControllerObjects_setOSInstallTimeout(t *testing.T) {
	g := NewGomegaWithT(t)

	defaults := release.NewDefaults()
	g.Expect(defaults.Parse()).To(Succeed())

	provCtrl := &provisioningControllerObjects{
		data:            provisioningControllerData,
		bfbRegistryData: bfbRegistryData,
		platformCAData:  platformCAData,
	}
	g.Expect(provCtrl.Parse()).To(Succeed())

	findDeployment := func(t *testing.T, vars Variables) *appsv1.Deployment {
		t.Helper()
		g := NewGomegaWithT(t)
		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deploy := &appsv1.Deployment{}
				unstructuredObj, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.UnstructuredContent(), deploy)).To(Succeed())
				return deploy
			}
		}
		t.Fatal("deployment not found in generated manifests")
		return nil
	}

	baseVars := func() Variables {
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To(TestPVC),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		return vars
	}

	t.Run("does not set flag when OSInstallTimeout is unset", func(t *testing.T) {
		g := NewGomegaWithT(t)
		deployment := findDeployment(t, baseVars())
		for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
			g.Expect(arg).NotTo(HavePrefix("--os-install-timeout="))
		}
	})

	t.Run("uses configured OSInstallTimeout when set", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := baseVars()
		vars.DPFProvisioningController.OSInstallTimeout = &metav1.Duration{Duration: 90 * time.Minute}
		deployment := findDeployment(t, vars)
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--os-install-timeout=1h30m0s"))
	})
}

// TestDPFProvisioningControllerObjects_setSecureBootVerificationTimeout checks the API-to-deployment wiring and keeps an omitted override absent.
func TestDPFProvisioningControllerObjects_setSecureBootVerificationTimeout(t *testing.T) {
	g := NewGomegaWithT(t)
	defaults := release.NewDefaults()
	g.Expect(defaults.Parse()).To(Succeed())
	provCtrl := &provisioningControllerObjects{
		data:            provisioningControllerData,
		bfbRegistryData: bfbRegistryData,
		platformCAData:  platformCAData,
	}
	g.Expect(provCtrl.Parse()).To(Succeed())
	for _, tt := range []struct {
		name    string
		timeout *metav1.Duration
	}{
		{
			name: "unset",
		},
		{
			name:    "override",
			timeout: &metav1.Duration{Duration: 15 * time.Minute},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			config := &operatorv1.DPFOperatorConfig{
				Spec: operatorv1.DPFOperatorConfigSpec{
					DeploymentMode: operatorv1.DeploymentModeHostTrusted,
					ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{
						SecureBootVerificationTimeout: tt.timeout,
					},
				},
			}
			vars := VariablesFromDPFOperatorConfig(defaults, config, nil)
			objs, err := provCtrl.GenerateManifests(context.Background(), vars)
			g.Expect(err).NotTo(HaveOccurred())
			for _, obj := range objs {
				if obj.GetObjectKind().GroupVersionKind().Kind != string(DeploymentKind) {
					continue
				}
				deployment := &appsv1.Deployment{}
				unstructuredObj, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.Object, deployment)).To(Succeed())
				container := getManagerContainer(deployment)
				g.Expect(container).NotTo(BeNil())
				args := container.Args
				if tt.timeout != nil {
					g.Expect(args).To(ContainElement("--secure-boot-verification-timeout=15m0s"))
				} else {
					for _, arg := range args {
						g.Expect(arg).NotTo(HavePrefix("--secure-boot-verification-timeout="))
					}
				}
				return
			}
			t.Fatal("provisioning controller deployment not found")
		})
	}
}

// TestDPFProvisioningControllerObjects_setNodeJoinTokenTTL verifies that the optional TTL becomes a controller flag.
func TestDPFProvisioningControllerObjects_setNodeJoinTokenTTL(t *testing.T) {
	g := NewGomegaWithT(t)

	defaults := release.NewDefaults()
	g.Expect(defaults.Parse()).To(Succeed())

	provCtrl := &provisioningControllerObjects{
		data:            provisioningControllerData,
		bfbRegistryData: bfbRegistryData,
		platformCAData:  platformCAData,
	}
	g.Expect(provCtrl.Parse()).To(Succeed())

	findDeployment := func(t *testing.T, vars Variables) *appsv1.Deployment {
		t.Helper()
		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		NewGomegaWithT(t).Expect(err).NotTo(HaveOccurred())
		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deploy := &appsv1.Deployment{}
				unstructuredObj, ok := obj.(*unstructured.Unstructured)
				NewGomegaWithT(t).Expect(ok).To(BeTrue())
				NewGomegaWithT(t).Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.UnstructuredContent(), deploy)).To(Succeed())
				return deploy
			}
		}
		t.Fatal("deployment not found in generated manifests")
		return nil
	}

	baseVars := func() Variables {
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To(TestPVC),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		return vars
	}

	t.Run("does not set flag when NodeJoinTokenTTL is unset", func(t *testing.T) {
		deployment := findDeployment(t, baseVars())
		for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
			NewGomegaWithT(t).Expect(arg).NotTo(HavePrefix("--node-join-token-ttl="))
		}
	})

	t.Run("uses configured NodeJoinTokenTTL when set", func(t *testing.T) {
		vars := baseVars()
		vars.DPFProvisioningController.NodeJoinTokenTTL = &metav1.Duration{Duration: 12 * time.Hour}
		deployment := findDeployment(t, vars)
		NewGomegaWithT(t).Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--node-join-token-ttl=12h0m0s"))
	})
}

func TestDPFProvisioningControllerObjects_setOSInstallRetries(t *testing.T) {
	g := NewGomegaWithT(t)

	defaults := release.NewDefaults()
	g.Expect(defaults.Parse()).To(Succeed())

	provCtrl := &provisioningControllerObjects{
		data:            provisioningControllerData,
		bfbRegistryData: bfbRegistryData,
		platformCAData:  platformCAData,
	}
	g.Expect(provCtrl.Parse()).To(Succeed())

	findDeployment := func(t *testing.T, vars Variables) *appsv1.Deployment {
		t.Helper()
		g := NewGomegaWithT(t)
		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deploy := &appsv1.Deployment{}
				unstructuredObj, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.UnstructuredContent(), deploy)).To(Succeed())
				return deploy
			}
		}
		t.Fatal("deployment not found in generated manifests")
		return nil
	}

	baseVars := func() Variables {
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To(TestPVC),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		return vars
	}

	t.Run("does not set flag when OSInstallRetries is unset", func(t *testing.T) {
		g := NewGomegaWithT(t)
		deployment := findDeployment(t, baseVars())
		for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
			g.Expect(arg).NotTo(HavePrefix("--os-install-retries="))
		}
	})

	t.Run("uses configured OSInstallRetries when set", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := baseVars()
		vars.DPFProvisioningController.OSInstallRetries = 3
		deployment := findDeployment(t, vars)
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--os-install-retries=3"))
	})
}

func TestDPFProvisioningControllerObjects_setFirmwareUpdateTimeout(t *testing.T) {
	g := NewGomegaWithT(t)

	defaults := release.NewDefaults()
	g.Expect(defaults.Parse()).To(Succeed())

	provCtrl := &provisioningControllerObjects{
		data:            provisioningControllerData,
		bfbRegistryData: bfbRegistryData,
		platformCAData:  platformCAData,
	}
	g.Expect(provCtrl.Parse()).To(Succeed())

	findDeployment := func(t *testing.T, vars Variables) *appsv1.Deployment {
		t.Helper()
		g := NewGomegaWithT(t)
		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deploy := &appsv1.Deployment{}
				unstructuredObj, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.UnstructuredContent(), deploy)).To(Succeed())
				return deploy
			}
		}
		t.Fatal("deployment not found in generated manifests")
		return nil
	}

	baseVars := func() Variables {
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To(TestPVC),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		return vars
	}

	t.Run("does not set flag when FirmwareUpdateTimeout is unset", func(t *testing.T) {
		g := NewGomegaWithT(t)
		deployment := findDeployment(t, baseVars())
		for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
			g.Expect(arg).NotTo(HavePrefix("--firmware-update-timeout="))
		}
	})

	t.Run("uses configured FirmwareUpdateTimeout when set", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := baseVars()
		vars.DPFProvisioningController.FirmwareUpdateTimeout = &metav1.Duration{Duration: 90 * time.Minute}
		deployment := findDeployment(t, vars)
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--firmware-update-timeout=1h30m0s"))
	})
}

func TestDPFProvisioningControllerObjects_setNodeEffectRemovalTimeout(t *testing.T) {
	g := NewGomegaWithT(t)

	defaults := release.NewDefaults()
	g.Expect(defaults.Parse()).To(Succeed())

	provCtrl := &provisioningControllerObjects{
		data:            provisioningControllerData,
		bfbRegistryData: bfbRegistryData,
		platformCAData:  platformCAData,
	}
	g.Expect(provCtrl.Parse()).To(Succeed())

	findDeployment := func(t *testing.T, vars Variables) *appsv1.Deployment {
		t.Helper()
		g := NewGomegaWithT(t)
		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		for _, obj := range generatedObjs {
			if obj.GetObjectKind().GroupVersionKind().Kind == string(DeploymentKind) {
				deploy := &appsv1.Deployment{}
				unstructuredObj, ok := obj.(*unstructured.Unstructured)
				g.Expect(ok).To(BeTrue())
				g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.UnstructuredContent(), deploy)).To(Succeed())
				return deploy
			}
		}
		t.Fatal("deployment not found in generated manifests")
		return nil
	}

	baseVars := func() Variables {
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To(TestPVC),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		return vars
	}

	t.Run("does not set flag when NodeEffectRemovalTimeout is unset", func(t *testing.T) {
		g := NewGomegaWithT(t)
		deployment := findDeployment(t, baseVars())
		for _, arg := range deployment.Spec.Template.Spec.Containers[0].Args {
			g.Expect(arg).NotTo(HavePrefix("--node-effect-removal-timeout="))
		}
	})

	t.Run("uses configured NodeEffectRemovalTimeout when set", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := baseVars()
		vars.DPFProvisioningController.NodeEffectRemovalTimeout = &metav1.Duration{Duration: 30 * time.Minute}
		deployment := findDeployment(t, vars)
		g.Expect(deployment.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--node-effect-removal-timeout=30m0s"))
	})
}

// TestProvisioningControllerObjects_PlatformCA covers the one object whose shape depends on the
// configured certificate authority: the platform intermediate CA. Its issuerRef is what anchors
// every provisioning certificate, while the leaves themselves must look identical in both modes.
func TestProvisioningControllerObjects_PlatformCA(t *testing.T) {
	g := NewWithT(t)
	provCtrl := provisioningControllerObjects{
		data:            provisioningControllerData,
		bfbRegistryData: bfbRegistryData,
		platformCAData:  platformCAData,
	}
	g.Expect(provCtrl.Parse()).NotTo(HaveOccurred())
	defaults := &release.Defaults{}
	g.Expect(defaults.Parse()).To(Succeed())

	const testNS = "dpf-operator-system"

	// The anchor reaches the component as a resolved reference, the operator having read it from the
	// webhook intermediate CA, so the modes are expressed here as the two anchors that read yields.
	generate := func(t *testing.T, anchor *certmanager.IssuerReference) []client.Object {
		t.Helper()
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.Namespace = testNS
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To(TestPVC),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		if anchor != nil {
			vars.PlatformCAIssuerRef = anchor.WithIssuerDefaults()
		}
		objs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())
		return objs
	}

	findObj := func(t *testing.T, objs []client.Object, kind ObjectKind, name string) *unstructured.Unstructured {
		t.Helper()
		for _, obj := range objs {
			if obj.GetObjectKind().GroupVersionKind().Kind != string(kind) || obj.GetName() != name {
				continue
			}
			uns, ok := obj.(*unstructured.Unstructured)
			NewGomegaWithT(t).Expect(ok).To(BeTrue())
			return uns
		}
		return nil
	}

	issuerRefOf := func(t *testing.T, obj *unstructured.Unstructured) map[string]string {
		t.Helper()
		g := NewGomegaWithT(t)
		g.Expect(obj).NotTo(BeNil())
		ref, found, err := unstructured.NestedStringMap(obj.UnstructuredContent(), "spec", "issuerRef")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		return ref
	}

	t.Run("self-signed anchors the platform intermediate CA in the global root", func(t *testing.T) {
		g := NewGomegaWithT(t)
		objs := generate(t, nil)

		intermediateCA := findObj(t, objs, CertificateKind, operatorv1.PlatformIntermediateCAName)
		g.Expect(issuerRefOf(t, intermediateCA)).To(Equal(map[string]string{
			"name":  operatorv1.GlobalRootIssuerName,
			"kind":  operatorv1.CertManagerIssuerKind,
			"group": operatorv1.CertManagerGroup,
		}))

		// It has to be a CA, in the namespace of the release, and hold its keypair under a Secret the
		// issuer below resolves by the same name.
		isCA, found, err := unstructured.NestedBool(intermediateCA.UnstructuredContent(), "spec", "isCA")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(isCA).To(BeTrue())
		g.Expect(intermediateCA.GetNamespace()).To(Equal(testNS))
		g.Expect(intermediateCA.GetLabels()).To(HaveKeyWithValue(operatorv1.DPFComponentLabelKey, DPFProvisioningControllerName))

		secretName, found, err := unstructured.NestedString(intermediateCA.UnstructuredContent(), "spec", "secretName")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())

		// The key has to survive a reissue, which is what keeps the identity signing the leaves the
		// same when the anchor above changes. Left to the cert-manager default, as of v1.18 Always, a
		// re-anchor would rekey this CA and invalidate everything it had already issued.
		rotationPolicy, found, err := unstructured.NestedString(intermediateCA.UnstructuredContent(), "spec", "privateKey", "rotationPolicy")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(rotationPolicy).To(Equal("Never"))

		issuer := findObj(t, objs, IssuerKind, operatorv1.PlatformIssuerName)
		g.Expect(issuer).NotTo(BeNil())
		g.Expect(issuer.GetNamespace()).To(Equal(testNS))
		issuerSecret, found, err := unstructured.NestedString(issuer.UnstructuredContent(), "spec", "ca", "secretName")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(issuerSecret).To(Equal(secretName))
	})

	t.Run("an external issuer replaces the anchor and nothing else", func(t *testing.T) {
		g := NewGomegaWithT(t)
		selfSigned := generate(t, nil)
		external := generate(t, &certmanager.IssuerReference{
			Name:  "openbao-issuer",
			Kind:  operatorv1.CertManagerClusterIssuerKind,
			Group: operatorv1.CertManagerGroup,
		})

		g.Expect(issuerRefOf(t, findObj(t, external, CertificateKind, operatorv1.PlatformIntermediateCAName))).To(Equal(map[string]string{
			"name":  "openbao-issuer",
			"kind":  operatorv1.CertManagerClusterIssuerKind,
			"group": operatorv1.CertManagerGroup,
		}))

		// The mode is invisible below the intermediate: the same object set, and every certificate
		// other than the intermediate keeps the issuer it had. That includes the webhook serving
		// certificate, which the Helm chart anchors directly.
		g.Expect(external).To(HaveLen(len(selfSigned)))
		for _, obj := range selfSigned {
			if obj.GetObjectKind().GroupVersionKind().Kind != string(CertificateKind) ||
				obj.GetName() == operatorv1.PlatformIntermediateCAName {
				continue
			}
			want := issuerRefOf(t, findObj(t, selfSigned, CertificateKind, obj.GetName()))
			got := issuerRefOf(t, findObj(t, external, CertificateKind, obj.GetName()))
			g.Expect(got).To(Equal(want), "issuerRef of Certificate %s changed with the CA mode", obj.GetName())
		}

		// The issuer of the leaves is the platform issuer in both modes, so it is never re-rendered.
		g.Expect(findObj(t, external, IssuerKind, operatorv1.PlatformIssuerName)).
			To(Equal(findObj(t, selfSigned, IssuerKind, operatorv1.PlatformIssuerName)))
	})

	t.Run("an external issuer without a kind or group is defaulted", func(t *testing.T) {
		g := NewGomegaWithT(t)
		objs := generate(t, &certmanager.IssuerReference{Name: "namespaced-issuer"})

		g.Expect(issuerRefOf(t, findObj(t, objs, CertificateKind, operatorv1.PlatformIntermediateCAName))).To(Equal(map[string]string{
			"name":  "namespaced-issuer",
			"kind":  operatorv1.CertManagerIssuerKind,
			"group": operatorv1.CertManagerGroup,
		}))
	})

	t.Run("an unresolved anchor is rejected rather than rendered", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newDefaultVariables(defaults)
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To(TestPVC),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
		}
		vars.PlatformCAIssuerRef = certmanager.IssuerReference{}

		_, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).To(MatchError(ContainSubstring("PlatformCAIssuerRef")))
	})
}

// findCertificate returns the generated cert-manager Certificate of that name, failing when the
// manifests carry none.
func findCertificate(g *WithT, objs []client.Object, name string) *unstructured.Unstructured {
	for _, obj := range objs {
		if obj.GetObjectKind().GroupVersionKind().Kind != string(CertificateKind) || obj.GetName() != name {
			continue
		}
		uns, ok := obj.(*unstructured.Unstructured)
		g.Expect(ok).To(BeTrue())
		return uns
	}
	g.Expect(fmt.Sprintf("Certificate %q", name)).To(BeEmpty(), "the generated manifests carry no such Certificate")
	return nil
}

// legacyProvisioningIssuerCASecret returns the Secret the generated legacy provisioning Issuer
// signs with, failing when the manifests carry no such Issuer.
func legacyProvisioningIssuerCASecret(g Gomega, objs []client.Object) string {
	for _, obj := range objs {
		if obj.GetObjectKind().GroupVersionKind().Kind != string(IssuerKind) ||
			obj.GetName() != operatorv1.LegacyProvisioningIssuerName {
			continue
		}
		uns, ok := obj.(*unstructured.Unstructured)
		g.Expect(ok).To(BeTrue())
		secretName, found, err := unstructured.NestedString(uns.UnstructuredContent(), "spec", "ca", "secretName")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		return secretName
	}
	g.Expect(operatorv1.LegacyProvisioningIssuerName).To(BeEmpty(), "the generated manifests carry no such Issuer")
	return ""
}

func TestDPFProvisioningControllerObjects_GenerateBFBRegistry(t *testing.T) {
	g := NewGomegaWithT(t)

	defaults := release.NewDefaults()
	g.Expect(defaults.Parse()).NotTo(HaveOccurred())

	provCtrl := &provisioningControllerObjects{
		data:            provisioningControllerData,
		bfbRegistryData: bfbRegistryData,
		platformCAData:  platformCAData,
	}
	g.Expect(provCtrl.Parse()).NotTo(HaveOccurred())

	newVars := func() Variables {
		vars := newDefaultVariables(defaults)
		vars.Namespace = "dpf-operator-system"
		vars.KubernetesAPIServerVIP = ptr.To("192.0.2.10")
		vars.Images[operatorv1.BFBRegistryName.String()] = "registry-image:latest"
		vars.DPFProvisioningController = DPFProvisioningVariables{
			BFBPersistentVolumeClaimName: ptr.To(TestPVC),
			DeploymentMode:               operatorv1.DeploymentModeHostTrusted,
			BFBRegistryLayout:            BFBRegistryLayoutSpread,
			BFBRegistryVolumeClaim:       TestPVC,
			Registry: &operatorv1.RegistryConfiguration{
				LoadBalancerAddress: ptr.To("https://lb.example.com:8443"),
			},
		}
		return vars
	}

	findByKindName := func(objs []client.Object, kind, name string) client.Object {
		t.Helper()
		for _, obj := range objs {
			if obj.GetObjectKind().GroupVersionKind().Kind == kind && obj.GetName() == name {
				return obj
			}
		}
		return nil
	}

	t.Run("spread layout emits Deployment without nodeName", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newVars()
		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())

		deployUn := findByKindName(generatedObjs, string(DeploymentKind), "bfb-registry")
		g.Expect(deployUn).NotTo(BeNil())
		deploy := &appsv1.Deployment{}
		g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(deployUn.(*unstructured.Unstructured).UnstructuredContent(), deploy)).To(Succeed())
		g.Expect(deploy.Spec.Replicas).To(Equal(ptr.To(int32(1))))
		g.Expect(deploy.Spec.Template.Spec.NodeName).To(BeEmpty())
		g.Expect(*deploy.Spec.Template.Spec.Affinity.NodeAffinity).To(Equal(controlPlaneNodeAffinity))
		g.Expect(deploy.Spec.Template.Spec.Affinity.PodAntiAffinity).NotTo(BeNil())
		g.Expect(deploy.Spec.Template.Spec.Tolerations).To(Equal(controlPlaneTolerations))
		var bfbVol *corev1.Volume
		for i := range deploy.Spec.Template.Spec.Volumes {
			if deploy.Spec.Template.Spec.Volumes[i].Name == "bfb" {
				bfbVol = &deploy.Spec.Template.Spec.Volumes[i]
			}
		}
		g.Expect(bfbVol).NotTo(BeNil())
		g.Expect(bfbVol.PersistentVolumeClaim).NotTo(BeNil())
		g.Expect(bfbVol.PersistentVolumeClaim.ClaimName).To(Equal(TestPVC))
		g.Expect(bfbVol.PersistentVolumeClaim.ReadOnly).To(BeTrue())
		nginx := deploy.Spec.Template.Spec.Containers[0]
		g.Expect(nginx.Name).To(Equal("bfb-registry"))
		var certMount *corev1.VolumeMount
		for i := range nginx.VolumeMounts {
			if nginx.VolumeMounts[i].Name == "server-cert" {
				certMount = &nginx.VolumeMounts[i]
			}
		}
		g.Expect(certMount).NotTo(BeNil())
		g.Expect(certMount.SubPath).To(BeEmpty())

		mgr := findProvisioningManager(t, generatedObjs)
		g.Expect(mgr.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--bfb-registry-managed-by-operator=true"))
		g.Expect(mgr.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--bfb-pvc=" + TestPVC))
		g.Expect(deploy.Spec.Strategy.Type).To(Equal(appsv1.RollingUpdateDeploymentStrategyType))
		g.Expect(deploy.Spec.Strategy.RollingUpdate.MaxSurge).To(Equal(ptr.To(intstr.FromString("25%"))))
		g.Expect(deploy.Spec.Strategy.RollingUpdate.MaxUnavailable).To(Equal(ptr.To(intstr.FromString("25%"))))

		certUn := findByKindName(generatedObjs, string(CertificateKind), "bfb-registry-server-cert")
		g.Expect(certUn).NotTo(BeNil())
		dns, found, err := unstructured.NestedStringSlice(certUn.(*unstructured.Unstructured).UnstructuredContent(), "spec", "dnsNames")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(dns).To(ContainElements(
			"bfb-registry",
			"bfb-registry.dpf-operator-system.svc",
			"bfb-registry.dpf-operator-system.svc.cluster.local",
		))
		g.Expect(dns).To(ContainElement("lb.example.com"))
		ips, found, err := unstructured.NestedStringSlice(certUn.(*unstructured.Unstructured).UnstructuredContent(), "spec", "ipAddresses")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue())
		g.Expect(ips).To(ContainElement("192.0.2.10"))
		g.Expect(ips).NotTo(ContainElement(""))

		svcUn := findByKindName(generatedObjs, string(ServiceKind), "bfb-registry")
		g.Expect(svcUn).NotTo(BeNil())
		svc := &corev1.Service{}
		g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(svcUn.(*unstructured.Unstructured).UnstructuredContent(), svc)).To(Succeed())
		g.Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeNodePort))
		g.Expect(svc.Spec.Selector).To(Equal(map[string]string{
			"app.kubernetes.io/part-of": "bfb-registry",
			"dpu.nvidia.com/component":  "bfb-registry",
		}))
		g.Expect(svc.Spec.Ports).To(HaveLen(1))
		g.Expect(svc.Spec.Ports[0].NodePort).To(BeZero())

		anti := deploy.Spec.Template.Spec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution
		g.Expect(anti).NotTo(BeEmpty())
		g.Expect(anti[0].PodAffinityTerm.LabelSelector.MatchLabels).To(HaveKeyWithValue("app.kubernetes.io/part-of", "bfb-registry"))
	})

	t.Run("uses configured replicas", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newVars()
		vars.DPFProvisioningController.Registry.Replicas = 2
		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())
		deployUn := findByKindName(generatedObjs, string(DeploymentKind), "bfb-registry")
		deploy := &appsv1.Deployment{}
		g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(deployUn.(*unstructured.Unstructured).UnstructuredContent(), deploy)).To(Succeed())
		g.Expect(deploy.Spec.Replicas).To(Equal(ptr.To(int32(2))))
	})

	t.Run("provisioning controller keeps the registry when layout is unset", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newVars()
		vars.DPFProvisioningController.BFBRegistryLayout = BFBRegistryLayoutProvisioningController
		vars.DPFProvisioningController.BFBRegistryVolumeClaim = ""
		vars.DPFProvisioningController.Registry = &operatorv1.RegistryConfiguration{Replicas: 3}
		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(findByKindName(generatedObjs, string(DeploymentKind), "bfb-registry")).To(BeNil(),
			"the provisioning controller creates the registry Pod")
		g.Expect(findByKindName(generatedObjs, string(ServiceKind), "bfb-registry")).NotTo(BeNil(),
			"the Operator owns the Service whoever runs the registry")
		g.Expect(findByKindName(generatedObjs, string(CertificateKind), "bfb-registry-server-cert")).NotTo(BeNil(),
			"the Operator owns the server certificate whoever runs the registry")
		g.Expect(findByKindName(generatedObjs, "ConfigMap", "bfb-registry-config")).NotTo(BeNil(),
			"the nginx config is shared by both owners")
		mgr := findProvisioningManager(t, generatedObjs)
		g.Expect(mgr.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--bfb-pvc=" + TestPVC))
		for _, arg := range mgr.Spec.Template.Spec.Containers[0].Args {
			g.Expect(arg).NotTo(HavePrefix("--bfb-registry-managed-by-operator"))
		}
	})

	t.Run("pins the NodePort carried over from a previous release in every layout", func(t *testing.T) {
		for _, layout := range []BFBRegistryLayout{BFBRegistryLayoutSpread, BFBRegistryLayoutProvisioningController} {
			g := NewGomegaWithT(t)
			vars := newVars()
			vars.DPFProvisioningController.BFBRegistryLayout = layout
			vars.DPFProvisioningController.BFBRegistryNodePort = 31443
			generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
			g.Expect(err).NotTo(HaveOccurred())

			svc := &corev1.Service{}
			g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(
				findByKindName(generatedObjs, string(ServiceKind), "bfb-registry").(*unstructured.Unstructured).UnstructuredContent(), svc)).To(Succeed())
			g.Expect(svc.Spec.Ports).To(HaveLen(1))
			g.Expect(svc.Spec.Ports[0].Name).To(Equal("https"))
			g.Expect(svc.Spec.Ports[0].NodePort).To(Equal(int32(31443)), "layout %q", layout)
		}
	})

	t.Run("signs the server certificate with the legacy issuer while the CA migration holds the leaves", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newVars()
		vars.RetainLegacyProvisioningCA = true
		vars.HoldLeavesOnLegacyProvisioningIssuer = true
		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())
		issuer, _, err := unstructured.NestedString(
			findByKindName(generatedObjs, string(CertificateKind), "bfb-registry-server-cert").(*unstructured.Unstructured).UnstructuredContent(),
			"spec", "issuerRef", "name")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(issuer).To(Equal(operatorv1.LegacyProvisioningIssuerName))

		vars.HoldLeavesOnLegacyProvisioningIssuer = false
		generatedObjs, err = provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())
		issuer, _, err = unstructured.NestedString(
			findByKindName(generatedObjs, string(CertificateKind), "bfb-registry-server-cert").(*unstructured.Unstructured).UnstructuredContent(),
			"spec", "issuerRef", "name")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(issuer).To(Equal(operatorv1.PlatformIssuerName))
	})

	t.Run("manifest names match the names the provisioning controller and the registry use", func(t *testing.T) {
		g := NewGomegaWithT(t)
		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), newVars())
		g.Expect(err).NotTo(HaveOccurred())

		cert := findByKindName(generatedObjs, string(CertificateKind), bfbregistry.ServerCertSecretName)
		g.Expect(cert).NotTo(BeNil())
		secretName, _, err := unstructured.NestedString(cert.(*unstructured.Unstructured).UnstructuredContent(), "spec", "secretName")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(secretName).To(Equal(bfbregistry.ServerCertSecretName))

		g.Expect(findByKindName(generatedObjs, string(ServiceKind), bfbregistry.PodName)).NotTo(BeNil())
		deploy := &appsv1.Deployment{}
		g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(
			findByKindName(generatedObjs, string(DeploymentKind), bfbregistry.PodName).(*unstructured.Unstructured).UnstructuredContent(), deploy)).To(Succeed())
		g.Expect(deploy.Spec.Selector.MatchLabels).To(Equal(bfbregistry.RegistryPodLabels()),
			"the Service selects the Pods of both owners by these labels")
		for k, v := range bfbregistry.RegistryPodLabels() {
			g.Expect(deploy.Spec.Template.Labels).To(HaveKeyWithValue(k, v))
		}
	})

	t.Run("disabled registry emits no Deployment but keeps the Service and Certificate", func(t *testing.T) {
		g := NewGomegaWithT(t)
		vars := newVars()
		vars.DisableSystemComponents[operatorv1.BFBRegistryName] = true
		generatedObjs, err := provCtrl.GenerateManifests(context.Background(), vars)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(findByKindName(generatedObjs, string(DeploymentKind), "bfb-registry")).To(BeNil())
		// The provisioning controller still creates the registry Pod, which needs both.
		g.Expect(findByKindName(generatedObjs, string(ServiceKind), "bfb-registry")).NotTo(BeNil())
		g.Expect(findByKindName(generatedObjs, string(CertificateKind), "bfb-registry-server-cert")).NotTo(BeNil())
		mgr := findProvisioningManager(t, generatedObjs)
		for _, arg := range mgr.Spec.Template.Spec.Containers[0].Args {
			g.Expect(arg).NotTo(HavePrefix("--bfb-registry-managed-by-operator"))
		}
	})
}

func findProvisioningManager(t *testing.T, objs []client.Object) *appsv1.Deployment {
	t.Helper()
	for _, obj := range objs {
		if obj.GetObjectKind().GroupVersionKind().Kind != string(DeploymentKind) {
			continue
		}
		if obj.GetName() != DPFProvisioningControllerName {
			continue
		}
		deploy := &appsv1.Deployment{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.(*unstructured.Unstructured).UnstructuredContent(), deploy); err != nil {
			t.Fatalf("convert provisioning deployment: %v", err)
		}
		return deploy
	}
	t.Fatal("provisioning-controller deployment not found")
	return nil
}

func TestDPFProvisioningControllerObjects_IsReadyChecksBFBRegistryDeployment(t *testing.T) {
	g := NewGomegaWithT(t)
	const ns = "dpf-operator-system"

	provCtrl := &provisioningControllerObjects{
		data:            provisioningControllerData,
		bfbRegistryData: bfbRegistryData,
		platformCAData:  platformCAData,
	}
	g.Expect(provCtrl.Parse()).NotTo(HaveOccurred())

	scheme := runtime.NewScheme()
	g.Expect(appsv1.AddToScheme(scheme)).To(Succeed())
	deployment := func(name string, ready, replicas int32) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
			Status:     appsv1.DeploymentStatus{Replicas: replicas, ReadyReplicas: ready},
		}
	}
	controller := deployment(DPFProvisioningControllerName, 1, 1)
	config := &operatorv1.DPFOperatorConfig{ObjectMeta: metav1.ObjectMeta{Namespace: ns}}

	tests := []struct {
		name    string
		objs    []client.Object
		wantErr string
	}{
		{name: "no registry Deployment, the provisioning controller runs the registry Pod", objs: []client.Object{controller}},
		{name: "registry Deployment ready", objs: []client.Object{controller, deployment("bfb-registry", 2, 2)}},
		{name: "registry Deployment not ready", objs: []client.Object{controller, deployment("bfb-registry", 0, 2)},
			wantErr: "Deployment dpf-operator-system/bfb-registry has 0 readyReplicas, want 2"},
		{name: "registry Deployment without replicas", objs: []client.Object{controller, deployment("bfb-registry", 0, 0)},
			wantErr: "Deployment dpf-operator-system/bfb-registry has no replicas"},
		{name: "provisioning controller not ready is still reported", objs: []client.Object{deployment(DPFProvisioningControllerName, 0, 1)},
			wantErr: "has 0 readyReplicas, want 1"},
		{name: "both are reported", objs: []client.Object{deployment(DPFProvisioningControllerName, 0, 1), deployment("bfb-registry", 0, 2)},
			wantErr: "bfb-registry has 0 readyReplicas, want 2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewGomegaWithT(t)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.objs...).Build()
			for name, err := range map[string]error{
				"IsReady":           provCtrl.IsReady(context.Background(), c, ns),
				"IsReadyForUpgrade": provCtrl.IsReadyForUpgrade(context.Background(), c, config),
			} {
				if tt.wantErr == "" {
					g.Expect(err).NotTo(HaveOccurred(), name)
					continue
				}
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)), name)
			}
		})
	}
}
