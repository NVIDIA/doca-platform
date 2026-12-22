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

package state_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	operatorcontroller "github.com/nvidia/doca-platform/internal/operator/controllers"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	hostutil "github.com/nvidia/doca-platform/internal/provisioning/hostagent/util"
	providentity "github.com/nvidia/doca-platform/internal/provisioning/utils/certificate/identity"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	authenticationv1 "k8s.io/api/authentication/v1"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// mockJoinCommandGenerator is a mock implementation of NodeJoinCommandGenerator
type mockJoinCommandGenerator struct {
	returnError bool
	errorMsg    string
	calls       int
}

func (m *mockJoinCommandGenerator) GenerateJoinCommand(ctx context.Context, dc *provisioningv1.DPUCluster, dpu *provisioningv1.DPU) (string, error) {
	m.calls++
	if m.returnError {
		return "", fmt.Errorf("%s", m.errorMsg)
	}
	return "kubeadm join 10.0.0.1:6443 --token abc123.xyz789", nil
}

type mockDPUArtifactGenerator struct {
	bf3    []byte
	bf4    dutil.BF4Artifact
	err    error
	called string
	got    dutil.DPUArtifactRequest
}

type mockRegistryClient struct {
	puts  []string
	heads []string
}

func (m *mockRegistryClient) Put(_ context.Context, podIP, filePath string, _ []byte) error {
	m.puts = append(m.puts, podIP+filePath)
	return nil
}

func (m *mockRegistryClient) Head(_ context.Context, podIP, filePath string) error {
	m.heads = append(m.heads, podIP+filePath)
	return nil
}

func (m *mockRegistryClient) Delete(context.Context, string, string) error {
	return nil
}

func (m *mockDPUArtifactGenerator) GenerateBF3(ctx context.Context, req dutil.DPUArtifactRequest) ([]byte, error) {
	m.called = "bf3"
	m.got = req
	if m.err != nil {
		return nil, m.err
	}
	return m.bf3, nil
}

func (m *mockDPUArtifactGenerator) GenerateBF4(ctx context.Context, req dutil.DPUArtifactRequest) (dutil.BF4Artifact, error) {
	m.called = "bf4"
	m.got = req
	if m.err != nil {
		return dutil.BF4Artifact{}, m.err
	}
	return m.bf4, nil
}

// joinSecretFaultClient wraps a client to inject failures on the kubeadm join
// Secret, exercising PrepareBFB error paths the real client cannot produce on
// demand.
type joinSecretFaultClient struct {
	client.Client
	key       types.NamespacedName
	getErr    error // returned on Get of key
	createErr error // returned on Create of the Secret
}

// Get returns getErr on the kubeadm join Secret lookup, delegating otherwise.
func (c *joinSecretFaultClient) Get(ctx context.Context, key types.NamespacedName, obj client.Object, opts ...client.GetOption) error {
	if key == c.key && c.getErr != nil {
		return c.getErr
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// Create returns createErr on the kubeadm join Secret create, delegating
// otherwise.
func (c *joinSecretFaultClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if c.createErr != nil && obj.GetNamespace() == c.key.Namespace && obj.GetName() == c.key.Name {
		return c.createErr
	}
	return c.Client.Create(ctx, obj, opts...)
}

var _ = Describe("DPU: PrepareBFB", func() {
	var (
		defaultDPUName     = "dpu-prepare-bfb-test"
		defaultNodeName    = "node-prepare-bfb-test"
		defaultClusterName = "cluster-prepare-bfb-test"
		defaultFlavorName  = "flavor-prepare-bfb-test"
		defaultDeviceName  = "device-prepare-bfb-test"
	)

	// Helper to create DPFOperatorConfig
	createDPFOperatorConfig := func() {
		// Create the namespace first if it doesn't exist
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: operatorcontroller.DefaultDPFOperatorConfigSingletonNamespace}}
		_ = k8sClient.Create(ctx, ns)

		dpfConfig := &operatorv1.DPFOperatorConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name:      operatorcontroller.DefaultDPFOperatorConfigSingletonName,
				Namespace: operatorcontroller.DefaultDPFOperatorConfigSingletonNamespace,
			},
			Spec: operatorv1.DPFOperatorConfigSpec{
				DeploymentMode: operatorv1.DeploymentModeHostTrusted,
				ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{
					BFBPersistentVolumeClaimName: ptr.To("bfb-pvc"),
				},
			},
		}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, dpfConfig))).To(Succeed())
	}

	It("should return error with DPUFlavorNotFound when DPUFlavor does not exist", func() {
		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUFlavor = "non-existent-flavor"
		dpu.Status.Phase = provisioningv1.DPUPrepareBFB

		status, err := state.PrepareBFB(ctx, dpu,
			&dutil.ControllerContext{
				Client: k8sClient,
			},
		)
		Expect(err).To(HaveOccurred())
		Expect(status.Conditions).Should(ContainElements(
			And(
				HaveField("Type", provisioningv1.DPUCondBFBPrepared.String()),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", "DPUFlavorNotFound"),
			),
		))
	})

	It("should return error with DPUClusterNotFound when DPUCluster does not exist", func() {
		flavor := dpuFlavorObj(defaultFlavorName)
		createObject(flavor)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUFlavor = defaultFlavorName
		dpu.Spec.Cluster = provisioningv1.K8sCluster{
			Name:      "non-existent-cluster",
			Namespace: testNS.Name,
		}
		dpu.Status.Phase = provisioningv1.DPUPrepareBFB

		status, err := state.PrepareBFB(ctx, dpu,
			&dutil.ControllerContext{
				Client: k8sClient,
			},
		)
		Expect(err).To(HaveOccurred())
		Expect(status.Conditions).Should(ContainElements(
			And(
				HaveField("Type", provisioningv1.DPUCondBFBPrepared.String()),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", "DPUClusterNotFound"),
			),
		))
	})

	It("should return error with DPUNodeNotFound when DPUNode does not exist", func() {
		flavor := dpuFlavorObj(defaultFlavorName)
		createObject(flavor)

		cluster := staticDPUClusterObj(defaultClusterName)
		createObject(cluster)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUFlavor = defaultFlavorName
		dpu.Spec.Cluster = provisioningv1.K8sCluster{
			Name:      defaultClusterName,
			Namespace: testNS.Name,
		}
		dpu.Spec.DPUNodeName = "non-existent-dpunode"
		dpu.Status.Phase = provisioningv1.DPUPrepareBFB

		status, err := state.PrepareBFB(ctx, dpu,
			&dutil.ControllerContext{
				Client: k8sClient,
			},
		)
		Expect(err).To(HaveOccurred())
		Expect(status.Conditions).Should(ContainElements(
			And(
				HaveField("Type", provisioningv1.DPUCondBFBPrepared.String()),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", "DPUNodeNotFound"),
			),
		))
	})

	It("should return error with FailedToCreateDirectory when directory creation fails", func() {
		node := nodeObj(defaultNodeName)
		createObject(node)

		flavor := dpuFlavorObj(defaultFlavorName)
		createObject(flavor)

		cluster := staticDPUClusterObj(defaultClusterName)
		createObject(cluster)

		dpuNode := dpuNodeObj(defaultNodeName)
		createObject(dpuNode)
		patch := client.MergeFrom(dpuNode.DeepCopy())
		dpuNode.Status.KubeNodeRef = ptr.To(node.Name)
		Expect(k8sClient.Status().Patch(ctx, dpuNode, patch)).To(Succeed())

		dpuDevice := dpuDeviceObj(defaultDeviceName)
		createObject(dpuDevice)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUFlavor = defaultFlavorName
		dpu.Spec.Cluster = provisioningv1.K8sCluster{
			Name:      defaultClusterName,
			Namespace: testNS.Name,
		}
		dpu.Spec.DPUNodeName = dpuNode.Name
		dpu.Spec.DPUDeviceName = defaultDeviceName
		dpu.Status.Phase = provisioningv1.DPUPrepareBFB

		// Create a file at the BFBBaseDir path to cause MkdirAll to fail
		tempFile, err := os.CreateTemp("", "bfb-test-file")
		Expect(err).NotTo(HaveOccurred())
		tempFilePath := tempFile.Name()
		_ = tempFile.Close()
		defer func() { _ = os.Remove(tempFilePath) }()

		originalBFBBaseDir := cutil.BFBBaseDir
		cutil.BFBBaseDir = filepath.Join(tempFilePath, "subdir")
		defer func() { cutil.BFBBaseDir = originalBFBBaseDir }()

		status, err := state.PrepareBFB(ctx, dpu,
			&dutil.ControllerContext{
				Client: k8sClient,
				JoinCommandGenerator: &mockJoinCommandGenerator{
					returnError: false,
				},
				DPUArtifactGenerator: &mockDPUArtifactGenerator{
					bf3: []byte("bf.cfg"),
				},
			},
		)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to create directory"))
		Expect(status.Conditions).Should(ContainElements(
			And(
				HaveField("Type", provisioningv1.DPUCondBFBPrepared.String()),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", "FailedToCreateDirectory"),
			),
		))
	})

	It("should return error with FailedToGenerateJoinCommand when join command generation fails", func() {
		node := nodeObj(defaultNodeName)
		createObject(node)

		flavor := dpuFlavorObj(defaultFlavorName)
		createObject(flavor)

		cluster := staticDPUClusterObj(defaultClusterName)
		createObject(cluster)

		dpuNode := dpuNodeObj(defaultNodeName)
		createObject(dpuNode)
		patch := client.MergeFrom(dpuNode.DeepCopy())
		dpuNode.Status.KubeNodeRef = ptr.To(node.Name)
		Expect(k8sClient.Status().Patch(ctx, dpuNode, patch)).To(Succeed())

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUFlavor = defaultFlavorName
		dpu.Spec.Cluster = provisioningv1.K8sCluster{
			Name:      defaultClusterName,
			Namespace: testNS.Name,
		}
		dpu.Spec.DPUNodeName = dpuNode.Name
		dpu.Status.Phase = provisioningv1.DPUPrepareBFB

		// Create temp directory for BFBBaseDir so MkdirAll succeeds
		tempDir, err := os.MkdirTemp("", "bfb-test")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(tempDir) }()

		originalBFBBaseDir := cutil.BFBBaseDir
		cutil.BFBBaseDir = tempDir
		defer func() { cutil.BFBBaseDir = originalBFBBaseDir }()

		status, err := state.PrepareBFB(ctx, dpu,
			&dutil.ControllerContext{
				Client: k8sClient,
				JoinCommandGenerator: &mockJoinCommandGenerator{
					returnError: true,
					errorMsg:    "mock join command error",
				},
			},
		)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to generate join command"))
		Expect(status.Conditions).Should(ContainElements(
			And(
				HaveField("Type", provisioningv1.DPUCondBFBPrepared.String()),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", "FailedToGenerateJoinCommand"),
			),
		))
	})

	It("should return error with DPUDeviceNotFound when DPUDevice does not exist", func() {
		node := nodeObj(defaultNodeName)
		createObject(node)

		flavor := dpuFlavorObj(defaultFlavorName)
		createObject(flavor)

		cluster := staticDPUClusterObj(defaultClusterName)
		createObject(cluster)

		dpuNode := dpuNodeObj(defaultNodeName)
		createObject(dpuNode)
		patch := client.MergeFrom(dpuNode.DeepCopy())
		dpuNode.Status.KubeNodeRef = ptr.To(node.Name)
		Expect(k8sClient.Status().Patch(ctx, dpuNode, patch)).To(Succeed())

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUFlavor = defaultFlavorName
		dpu.Spec.Cluster = provisioningv1.K8sCluster{
			Name:      defaultClusterName,
			Namespace: testNS.Name,
		}
		dpu.Spec.DPUNodeName = dpuNode.Name
		dpu.Spec.DPUDeviceName = "non-existent-device"
		dpu.Status.Phase = provisioningv1.DPUPrepareBFB

		// Create temp directory for BFBBaseDir so MkdirAll succeeds
		tempDir, err := os.MkdirTemp("", "bfb-test")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(tempDir) }()

		originalBFBBaseDir := cutil.BFBBaseDir
		cutil.BFBBaseDir = tempDir
		defer func() { cutil.BFBBaseDir = originalBFBBaseDir }()

		status, err := state.PrepareBFB(ctx, dpu,
			&dutil.ControllerContext{
				Client: k8sClient,
				JoinCommandGenerator: &mockJoinCommandGenerator{
					returnError: false,
				},
			},
		)
		Expect(err).To(HaveOccurred())
		Expect(status.Conditions).Should(ContainElements(
			And(
				HaveField("Type", provisioningv1.DPUCondBFBPrepared.String()),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", "DPUDeviceNotFound"),
			),
		))
	})

	It("should return error with FailedToGenerateBFConfig when bf.cfg generation fails", func() {
		node := nodeObj(defaultNodeName)
		createObject(node)

		flavor := dpuFlavorObj(defaultFlavorName)
		createObject(flavor)

		cluster := staticDPUClusterObj(defaultClusterName)
		createObject(cluster)

		dpuNode := dpuNodeObj(defaultNodeName)
		createObject(dpuNode)
		patch := client.MergeFrom(dpuNode.DeepCopy())
		dpuNode.Status.KubeNodeRef = ptr.To(node.Name)
		Expect(k8sClient.Status().Patch(ctx, dpuNode, patch)).To(Succeed())

		dpuDevice := dpuDeviceObj(defaultDeviceName)
		createObject(dpuDevice)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUFlavor = defaultFlavorName
		dpu.Spec.Cluster = provisioningv1.K8sCluster{
			Name:      defaultClusterName,
			Namespace: testNS.Name,
		}
		dpu.Spec.DPUNodeName = dpuNode.Name
		dpu.Spec.DPUDeviceName = defaultDeviceName
		dpu.Status.Phase = provisioningv1.DPUPrepareBFB

		// Create temp directory for BFBBaseDir so MkdirAll succeeds
		tempDir, err := os.MkdirTemp("", "bfb-test")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(tempDir) }()

		originalBFBBaseDir := cutil.BFBBaseDir
		cutil.BFBBaseDir = tempDir
		defer func() { cutil.BFBBaseDir = originalBFBBaseDir }()

		status, err := state.PrepareBFB(ctx, dpu,
			&dutil.ControllerContext{
				Client: k8sClient,
				JoinCommandGenerator: &mockJoinCommandGenerator{
					returnError: false,
				},
				DPUArtifactGenerator: &mockDPUArtifactGenerator{
					err: fmt.Errorf("failed to render artifact"),
				},
			},
		)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to generate bf.cfg"))
		Expect(status.Conditions).Should(ContainElements(
			And(
				HaveField("Type", provisioningv1.DPUCondBFBPrepared.String()),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", "FailedToGenerateBFConfig"),
			),
		))
	})

	It("should return error with FailedToPushBFCFG when file write fails", func() {
		createDPFOperatorConfig()

		node := nodeObj(defaultNodeName)
		createObject(node)

		flavor := dpuFlavorObj(defaultFlavorName)
		createObject(flavor)

		cluster := staticDPUClusterObj(defaultClusterName)
		createObject(cluster)

		dpuNode := dpuNodeObj(defaultNodeName)
		createObject(dpuNode)
		patch := client.MergeFrom(dpuNode.DeepCopy())
		dpuNode.Status.KubeNodeRef = ptr.To(node.Name)
		Expect(k8sClient.Status().Patch(ctx, dpuNode, patch)).To(Succeed())

		dpuDevice := dpuDeviceObj(defaultDeviceName)
		createObject(dpuDevice)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUFlavor = defaultFlavorName
		dpu.Spec.Cluster = provisioningv1.K8sCluster{
			Name:      defaultClusterName,
			Namespace: testNS.Name,
		}
		dpu.Spec.DPUNodeName = dpuNode.Name
		dpu.Spec.DPUDeviceName = defaultDeviceName
		dpu.Status.Phase = provisioningv1.DPUPrepareBFB

		tempDir, err := os.MkdirTemp("", "bfb-test")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(tempDir) }()

		originalBFBBaseDir := cutil.BFBBaseDir
		cutil.BFBBaseDir = tempDir
		defer func() { cutil.BFBBaseDir = originalBFBBaseDir }()

		// Create a directory at the target bf.cfg path to cause os.WriteFile to fail.
		bfCFGPath := filepath.Join(tempDir, "bfcfg", fmt.Sprintf("%s_%s_%s", dpu.Namespace, dpu.Name, dpu.UID))
		Expect(os.MkdirAll(bfCFGPath, os.ModePerm)).To(Succeed())

		status, err := state.PrepareBFB(ctx, dpu,
			&dutil.ControllerContext{
				Client: k8sClient,
				JoinCommandGenerator: &mockJoinCommandGenerator{
					returnError: false,
				},
				DPUArtifactGenerator: &mockDPUArtifactGenerator{
					bf3: []byte("bf.cfg"),
				},
				Options: dutil.DPUOptions{
					BFCFGTemplateFile:   "",
					DPUInstallInterface: string(provisioningv1.InstallViaGNOI),
				},
			},
		)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to write bf.cfg"))
		Expect(status.Conditions).Should(ContainElements(
			And(
				HaveField("Type", provisioningv1.DPUCondBFBPrepared.String()),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", "FailedToPushBFCFG"),
			),
		))
	})

	It("should successfully prepare BFB and transition to DPUOSInstalling without a left-over Redfish task ID", func() {
		createDPFOperatorConfig()

		node := nodeObj(defaultNodeName)
		createObject(node)

		flavor := dpuFlavorObj(defaultFlavorName)
		createObject(flavor)

		cluster := staticDPUClusterObj(defaultClusterName)
		createObject(cluster)

		dpuNode := dpuNodeObj(defaultNodeName)
		createObject(dpuNode)
		patch := client.MergeFrom(dpuNode.DeepCopy())
		dpuNode.Status.KubeNodeRef = ptr.To(node.Name)
		Expect(k8sClient.Status().Patch(ctx, dpuNode, patch)).To(Succeed())

		dpuDevice := dpuDeviceObj(defaultDeviceName)
		createObject(dpuDevice)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUFlavor = defaultFlavorName
		dpu.Spec.Cluster = provisioningv1.K8sCluster{
			Name:      defaultClusterName,
			Namespace: testNS.Name,
		}
		dpu.Spec.DPUNodeName = dpuNode.Name
		dpu.Spec.DPUDeviceName = defaultDeviceName
		dpu.Status.Phase = provisioningv1.DPUPrepareBFB
		// An earlier phase (e.g. PLDM firmware update) left its task id behind.
		dpu.Status.RedfishTaskID = ptr.To("leftover-task")

		tempDir, err := os.MkdirTemp("", "bfb-test")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(tempDir) }()

		originalBFBBaseDir := cutil.BFBBaseDir
		cutil.BFBBaseDir = tempDir
		defer func() { cutil.BFBBaseDir = originalBFBBaseDir }()

		status, err := state.PrepareBFB(ctx, dpu,
			&dutil.ControllerContext{
				Client: k8sClient,
				JoinCommandGenerator: &mockJoinCommandGenerator{
					returnError: false,
				},
				DPUArtifactGenerator: &mockDPUArtifactGenerator{
					bf3: []byte("bf.cfg"),
				},
				Options: dutil.DPUOptions{
					BFCFGTemplateFile:   "",
					DPUInstallInterface: string(provisioningv1.InstallViaGNOI),
				},
			},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
		Expect(status.RedfishTaskID).To(BeNil(), "OS install would poll a left-over task id as its own install task")
		Expect(status.BFCFGFile).NotTo(BeEmpty())
		Expect(status.Conditions).Should(ContainElements(
			And(
				HaveField("Type", provisioningv1.DPUCondBFBPrepared.String()),
				HaveField("Status", metav1.ConditionTrue),
			),
		))

		_, err = os.Stat(status.BFCFGFile)
		Expect(err).NotTo(HaveOccurred())
	})

	It("issues a ServiceAccount token when DPFOperatorConfig selects ServiceAccountToken", func() {
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: cutil.DefaultDPUAgentCSRClusterRole},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{"certificates.k8s.io"},
				Resources: []string{"certificatesigningrequests"},
				Verbs:     []string{"create", "get", "list", "watch"},
			}},
		}))).To(Succeed())
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: hostutil.DPFNamespace},
		}))).To(Succeed())

		node := nodeObj("node-sa-bootstrap")
		createObject(node)

		flavor := dpuFlavorObj("flavor-sa-bootstrap")
		flavor.Namespace = hostutil.DPFNamespace
		createObject(flavor)

		cluster := staticDPUClusterObj("cluster-sa-bootstrap")
		createObject(cluster)

		dpuNode := dpuNodeObj("node-sa-bootstrap")
		dpuNode.Namespace = hostutil.DPFNamespace
		createObject(dpuNode)
		nodePatch := client.MergeFrom(dpuNode.DeepCopy())
		dpuNode.Status.KubeNodeRef = ptr.To(node.Name)
		Expect(k8sClient.Status().Patch(ctx, dpuNode, nodePatch)).To(Succeed())

		dpuDevice := dpuDeviceObj("device-sa-bootstrap")
		dpuDevice.Namespace = hostutil.DPFNamespace
		createObject(dpuDevice)

		dpu := dpuObj("dpu-sa-bootstrap")
		dpu.Namespace = hostutil.DPFNamespace
		dpu.Spec.DPUFlavor = flavor.Name
		dpu.Spec.Cluster = provisioningv1.K8sCluster{Name: cluster.Name, Namespace: cluster.Namespace}
		dpu.Spec.DPUNodeName = dpuNode.Name
		dpu.Spec.DPUDeviceName = dpuDevice.Name
		dpu.Status.Phase = provisioningv1.DPUPrepareBFB

		tempDir, err := os.MkdirTemp("", "bfb-sa-token")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(tempDir) })
		originalBFBBaseDir := cutil.BFBBaseDir
		cutil.BFBBaseDir = tempDir
		DeferCleanup(func() { cutil.BFBBaseDir = originalBFBBaseDir })

		artifacts := &mockDPUArtifactGenerator{bf3: []byte("bf.cfg")}
		status, err := state.PrepareBFB(ctx, dpu, &dutil.ControllerContext{
			Client:               k8sClient,
			JoinCommandGenerator: &mockJoinCommandGenerator{},
			DPUArtifactGenerator: artifacts,
			Options: dutil.DPUOptions{
				DPUInstallInterface: string(provisioningv1.InstallViaGNOI),
			},
			DPFOperatorConfig: &operatorv1.DPFOperatorConfig{
				Spec: operatorv1.DPFOperatorConfigSpec{
					ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{
						DPUAgentBootstrapCredential: operatorv1.DPUAgentBootstrapCredentialServiceAccountToken,
					},
				},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))

		saName := providentity.DPUAgentUsername(dpu.Name)
		sa := &corev1.ServiceAccount{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: dpu.Namespace, Name: saName}, sa)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, sa))).To(Succeed())
		})

		crb := &rbacv1.ClusterRoleBinding{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: cutil.DPUAgentCSRClusterRoleBindingName(dpu.Name, dpu.Namespace)}, crb)).To(Succeed())
		Expect(crb.RoleRef.Name).To(Equal(cutil.DefaultDPUAgentCSRClusterRole))
		Expect(crb.Subjects).To(ConsistOf(rbacv1.Subject{
			Kind:      rbacv1.ServiceAccountKind,
			Name:      saName,
			Namespace: dpu.Namespace,
		}))

		secrets := &corev1.SecretList{}
		Expect(k8sClient.List(ctx, secrets, client.InNamespace("kube-system"), client.MatchingLabels{
			cutil.LabelDPUName:      dpu.Name,
			cutil.LabelDPUNamespace: dpu.Namespace,
		})).To(Succeed())
		Expect(secrets.Items).To(BeEmpty())

		saUsername := "system:serviceaccount:" + dpu.Namespace + ":" + saName
		Expect(artifacts.got.BootstrapToken).NotTo(BeEmpty())
		saCfg := rest.AnonymousClientConfig(cfg)
		saCfg.BearerToken = artifacts.got.BootstrapToken
		cs, err := kubernetes.NewForConfig(saCfg)
		Expect(err).NotTo(HaveOccurred())

		review, err := cs.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(review.Status.UserInfo.Username).To(Equal(saUsername))

		key, err := rsa.GenerateKey(rand.Reader, 2048)
		Expect(err).NotTo(HaveOccurred())
		der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
			Subject: pkix.Name{
				CommonName:   saName,
				Organization: []string{providentity.DPUAgentOrganization},
			},
		}, key)
		Expect(err).NotTo(HaveOccurred())
		csr, err := cs.CertificatesV1().CertificateSigningRequests().Create(ctx, &certificatesv1.CertificateSigningRequest{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "csr-"},
			Spec: certificatesv1.CertificateSigningRequestSpec{
				Request:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
				SignerName: certificatesv1.KubeAPIServerClientSignerName,
				Usages:     []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageClientAuth},
			},
		}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, csr))).To(Succeed())
		})
		Expect(csr.Spec.Username).To(Equal(saUsername))

		Expect(cutil.DeleteDPUAgentBootstrapCredentials(ctx, k8sClient, dpu.Name, dpu.Namespace)).To(Succeed())
		Eventually(func() bool {
			_, err := cs.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
			return apierrors.IsUnauthorized(err)
		}).WithTimeout(30 * time.Second).WithPolling(500 * time.Millisecond).Should(BeTrue())
		err = k8sClient.Get(ctx, client.ObjectKeyFromObject(crb), &rbacv1.ClusterRoleBinding{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	// A retried PrepareBFB mints a fresh token in the DPU cluster; the stored
	// join Secret must be refreshed to reference it instead of keeping the
	// stale command from the first attempt.
	It("should refresh an already-existing kubeadm join secret with the fresh join command", func() {
		createDPFOperatorConfig()

		node := nodeObj(defaultNodeName)
		createObject(node)

		flavor := dpuFlavorObj(defaultFlavorName)
		createObject(flavor)

		cluster := staticDPUClusterObj(defaultClusterName)
		createObject(cluster)

		dpuNode := dpuNodeObj(defaultNodeName)
		createObject(dpuNode)
		patch := client.MergeFrom(dpuNode.DeepCopy())
		dpuNode.Status.KubeNodeRef = ptr.To(node.Name)
		Expect(k8sClient.Status().Patch(ctx, dpuNode, patch)).To(Succeed())

		dpuDevice := dpuDeviceObj(defaultDeviceName)
		createObject(dpuDevice)

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUFlavor = defaultFlavorName
		dpu.Spec.Cluster = provisioningv1.K8sCluster{
			Name:      defaultClusterName,
			Namespace: testNS.Name,
		}
		dpu.Spec.DPUNodeName = dpuNode.Name
		dpu.Spec.DPUDeviceName = defaultDeviceName
		dpu.Status.Phase = provisioningv1.DPUPrepareBFB

		// Leftover from a previous attempt: stale command + renewal annotation;
		// owned by a previous same-name DPU so the refresh must re-adopt it.
		staleJoinSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      cutil.KubeadmJoinSecretName(dpu.Name),
				Namespace: dpu.Namespace,
				Annotations: map[string]string{
					provisioningv1.AnnotationNodeJoinTokenRenewNotBefore: "2999-01-01T00:00:00Z",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: provisioningv1.GroupVersion.String(),
					Kind:       provisioningv1.DPUKind,
					Name:       dpu.Name,
					UID:        types.UID("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"),
				}},
			},
			Data: map[string][]byte{"join": []byte("kubeadm join 10.0.0.1:6443 --token 000000.0000000000000000")},
		}
		createObject(staleJoinSecret)

		tempDir, err := os.MkdirTemp("", "bfb-test")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(tempDir) }()

		originalBFBBaseDir := cutil.BFBBaseDir
		cutil.BFBBaseDir = tempDir
		defer func() { cutil.BFBBaseDir = originalBFBBaseDir }()

		freshCommand := "kubeadm join 10.0.0.1:6443 --token abc123.xyz789"
		status, err := state.PrepareBFB(ctx, dpu,
			&dutil.ControllerContext{
				Client: k8sClient,
				JoinCommandGenerator: &mockJoinCommandGenerator{
					returnError: false,
				},
				DPUArtifactGenerator: &mockDPUArtifactGenerator{
					bf3: []byte("bf.cfg"),
				},
				Options: dutil.DPUOptions{
					BFCFGTemplateFile:   "",
					DPUInstallInterface: string(provisioningv1.InstallViaGNOI),
				},
			},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))

		stored := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: dpu.Namespace, Name: cutil.KubeadmJoinSecretName(dpu.Name)}, stored)).To(Succeed())
		Expect(string(stored.Data["join"])).To(Equal(freshCommand))
		Expect(stored.Annotations).NotTo(HaveKey(provisioningv1.AnnotationNodeJoinTokenRenewNotBefore))
		// A Secret left over from a previous same-name DPU must be re-adopted:
		// with the old UID it would be garbage-collected mid-provisioning.
		Expect(stored.OwnerReferences).To(HaveLen(1))
		Expect(string(stored.OwnerReferences[0].UID)).To(Equal(string(dpu.UID)))
	})

	It("should reuse a join secret it already owns instead of minting a new token", func() {
		createDPFOperatorConfig()

		node := nodeObj(defaultNodeName)
		createObject(node)

		flavor := dpuFlavorObj(defaultFlavorName)
		createObject(flavor)

		cluster := staticDPUClusterObj(defaultClusterName)
		createObject(cluster)

		dpuNode := dpuNodeObj(defaultNodeName)
		createObject(dpuNode)
		patch := client.MergeFrom(dpuNode.DeepCopy())
		dpuNode.Status.KubeNodeRef = ptr.To(node.Name)
		Expect(k8sClient.Status().Patch(ctx, dpuNode, patch)).To(Succeed())

		dpuDevice := dpuDeviceObj(defaultDeviceName)
		createObject(dpuDevice)

		dpu := dpuObj(defaultDPUName)
		dpu.SetUID(types.UID("cccccccc-0000-0000-0000-000000000001"))
		dpu.Spec.DPUFlavor = defaultFlavorName
		dpu.Spec.Cluster = provisioningv1.K8sCluster{
			Name:      defaultClusterName,
			Namespace: testNS.Name,
		}
		dpu.Spec.DPUNodeName = dpuNode.Name
		dpu.Spec.DPUDeviceName = defaultDeviceName
		dpu.Status.Phase = provisioningv1.DPUPrepareBFB

		// A join Secret this DPU already owns (e.g. from a previous PrepareBFB
		// attempt that failed further down): retrying must reuse it, not mint
		// another bootstrap token in the DPU cluster. The owner reference
		// mirrors what SetOwnerReference writes: a plain reference matching
		// the DPU's UID, no Controller flag.
		existingJoinSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      cutil.KubeadmJoinSecretName(dpu.Name),
				Namespace: dpu.Namespace,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: provisioningv1.GroupVersion.String(),
					Kind:       provisioningv1.DPUKind,
					Name:       dpu.Name,
					UID:        dpu.UID,
				}},
			},
			Data: map[string][]byte{"join": []byte("kubeadm join 10.0.0.1:6443 --token 111111.2222222222222222")},
		}
		createObject(existingJoinSecret)

		tempDir, err := os.MkdirTemp("", "bfb-test")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(tempDir) }()

		originalBFBBaseDir := cutil.BFBBaseDir
		cutil.BFBBaseDir = tempDir
		defer func() { cutil.BFBBaseDir = originalBFBBaseDir }()

		generator := &mockJoinCommandGenerator{}
		status, err := state.PrepareBFB(ctx, dpu,
			&dutil.ControllerContext{
				Client:               k8sClient,
				JoinCommandGenerator: generator,
				DPUArtifactGenerator: &mockDPUArtifactGenerator{
					bf3: []byte("bf.cfg"),
				},
				Options: dutil.DPUOptions{
					BFCFGTemplateFile:   "",
					DPUInstallInterface: string(provisioningv1.InstallViaGNOI),
				},
			},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))

		// The stored command is untouched and no token was minted: every mint
		// creates a bootstrap-token Secret in the DPU cluster.
		Expect(generator.calls).To(Equal(0))
		stored := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: dpu.Namespace, Name: cutil.KubeadmJoinSecretName(dpu.Name)}, stored)).To(Succeed())
		Expect(string(stored.Data["join"])).To(Equal("kubeadm join 10.0.0.1:6443 --token 111111.2222222222222222"))
	})

	It("should take over an owned join secret that carries no join data", func() {
		createDPFOperatorConfig()

		node := nodeObj(defaultNodeName)
		createObject(node)

		flavor := dpuFlavorObj(defaultFlavorName)
		createObject(flavor)

		cluster := staticDPUClusterObj(defaultClusterName)
		createObject(cluster)

		dpuNode := dpuNodeObj(defaultNodeName)
		createObject(dpuNode)
		patch := client.MergeFrom(dpuNode.DeepCopy())
		dpuNode.Status.KubeNodeRef = ptr.To(node.Name)
		Expect(k8sClient.Status().Patch(ctx, dpuNode, patch)).To(Succeed())

		dpuDevice := dpuDeviceObj(defaultDeviceName)
		createObject(dpuDevice)

		dpu := dpuObj(defaultDPUName)
		dpu.SetUID(types.UID("cccccccc-0000-0000-0000-000000000002"))
		dpu.Spec.DPUFlavor = defaultFlavorName
		dpu.Spec.Cluster = provisioningv1.K8sCluster{
			Name:      defaultClusterName,
			Namespace: testNS.Name,
		}
		dpu.Spec.DPUNodeName = dpuNode.Name
		dpu.Spec.DPUDeviceName = defaultDeviceName
		dpu.Status.Phase = provisioningv1.DPUPrepareBFB

		// Owned by this DPU but never populated (e.g. a write that raced a
		// crash): not reusable, so the step must mint and take the Secret over.
		emptyJoinSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      cutil.KubeadmJoinSecretName(dpu.Name),
				Namespace: dpu.Namespace,
				Annotations: map[string]string{
					provisioningv1.AnnotationNodeJoinTokenRenewNotBefore: "2999-01-01T00:00:00Z",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: provisioningv1.GroupVersion.String(),
					Kind:       provisioningv1.DPUKind,
					Name:       dpu.Name,
					UID:        dpu.UID,
				}},
			},
		}
		createObject(emptyJoinSecret)

		tempDir, err := os.MkdirTemp("", "bfb-test")
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = os.RemoveAll(tempDir) }()

		originalBFBBaseDir := cutil.BFBBaseDir
		cutil.BFBBaseDir = tempDir
		defer func() { cutil.BFBBaseDir = originalBFBBaseDir }()

		generator := &mockJoinCommandGenerator{}
		status, err := state.PrepareBFB(ctx, dpu,
			&dutil.ControllerContext{
				Client:               k8sClient,
				JoinCommandGenerator: generator,
				DPUArtifactGenerator: &mockDPUArtifactGenerator{
					bf3: []byte("bf.cfg"),
				},
				Options: dutil.DPUOptions{
					BFCFGTemplateFile:   "",
					DPUInstallInterface: string(provisioningv1.InstallViaGNOI),
				},
			},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
		Expect(generator.calls).To(Equal(1))

		stored := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: dpu.Namespace, Name: cutil.KubeadmJoinSecretName(dpu.Name)}, stored)).To(Succeed())
		Expect(string(stored.Data["join"])).To(Equal("kubeadm join 10.0.0.1:6443 --token abc123.xyz789"))
		Expect(stored.Annotations).NotTo(HaveKey(provisioningv1.AnnotationNodeJoinTokenRenewNotBefore))
	})

	DescribeTable("should return error with FailedToCreateKubeadmSecret when the join secret write path fails",
		func(getErr, createErr error, expected string) {
			node := nodeObj(defaultNodeName)
			createObject(node)

			flavor := dpuFlavorObj(defaultFlavorName)
			createObject(flavor)

			cluster := staticDPUClusterObj(defaultClusterName)
			createObject(cluster)

			dpuNode := dpuNodeObj(defaultNodeName)
			createObject(dpuNode)
			patch := client.MergeFrom(dpuNode.DeepCopy())
			dpuNode.Status.KubeNodeRef = ptr.To(node.Name)
			Expect(k8sClient.Status().Patch(ctx, dpuNode, patch)).To(Succeed())

			dpu := dpuObj(defaultDPUName)
			dpu.Spec.DPUFlavor = defaultFlavorName
			dpu.Spec.Cluster = provisioningv1.K8sCluster{
				Name:      defaultClusterName,
				Namespace: testNS.Name,
			}
			dpu.Spec.DPUNodeName = dpuNode.Name
			dpu.Status.Phase = provisioningv1.DPUPrepareBFB

			status, err := state.PrepareBFB(ctx, dpu,
				&dutil.ControllerContext{
					Client: &joinSecretFaultClient{
						Client:    k8sClient,
						key:       types.NamespacedName{Namespace: dpu.Namespace, Name: cutil.KubeadmJoinSecretName(dpu.Name)},
						getErr:    getErr,
						createErr: createErr,
					},
					JoinCommandGenerator: &mockJoinCommandGenerator{},
				},
			)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(expected))
			Expect(status.Conditions).Should(ContainElements(
				And(
					HaveField("Type", provisioningv1.DPUCondBFBPrepared.String()),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", "FailedToCreateKubeadmSecret"),
				),
			))
		},
		Entry("when the secret lookup fails", fmt.Errorf("injected get failure"), nil, "failed to get kubeadm join secret"),
		Entry("when the secret create fails", nil, fmt.Errorf("injected create failure"), "failed to create kubeadm join secret"),
	)

	It("should upload and verify a BF3 artifact in the node-local layout", func() {
		createDPFOperatorConfig()

		node := nodeObj(defaultNodeName)
		createObject(node)
		nodePatch := client.MergeFrom(node.DeepCopy())
		node.Status.Conditions = []corev1.NodeCondition{{
			Type: corev1.NodeReady, Status: corev1.ConditionTrue,
		}}
		Expect(k8sClient.Status().Patch(ctx, node, nodePatch)).To(Succeed())

		flavor := dpuFlavorObj(defaultFlavorName)
		createObject(flavor)
		cluster := staticDPUClusterObj(defaultClusterName)
		createObject(cluster)

		dpuNode := dpuNodeObj(defaultNodeName)
		createObject(dpuNode)
		dpuNodePatch := client.MergeFrom(dpuNode.DeepCopy())
		dpuNode.Status.KubeNodeRef = ptr.To(node.Name)
		Expect(k8sClient.Status().Patch(ctx, dpuNode, dpuNodePatch)).To(Succeed())

		dpuDevice := dpuDeviceObj(defaultDeviceName)
		createObject(dpuDevice)

		registryPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bfb-registry-test",
				Namespace: testNS.Name,
				Labels:    bfbregistry.RegistryPodLabels(),
			},
			Spec: corev1.PodSpec{
				NodeName: node.Name,
				Containers: []corev1.Container{{
					Name: "registry", Image: "registry:test",
				}},
			},
		}
		createObject(registryPod)
		podPatch := client.MergeFrom(registryPod.DeepCopy())
		registryPod.Status.Phase = corev1.PodRunning
		registryPod.Status.PodIP = "10.0.0.1"
		registryPod.Status.Conditions = []corev1.PodCondition{{
			Type: corev1.PodReady, Status: corev1.ConditionTrue,
		}}
		Expect(k8sClient.Status().Patch(ctx, registryPod, podPatch)).To(Succeed())

		dpu := dpuObj(defaultDPUName)
		dpu.Spec.DPUFlavor = defaultFlavorName
		dpu.Spec.Cluster = provisioningv1.K8sCluster{
			Name:      defaultClusterName,
			Namespace: testNS.Name,
		}
		dpu.Spec.DPUNodeName = dpuNode.Name
		dpu.Spec.DPUDeviceName = defaultDeviceName
		dpu.Status.Phase = provisioningv1.DPUPrepareBFB
		dpu.Status.BFBFile = "/bfb/image.bfb"

		registryClient := &mockRegistryClient{}
		status, err := state.PrepareBFB(ctx, dpu, &dutil.ControllerContext{
			Client:               k8sClient,
			JoinCommandGenerator: &mockJoinCommandGenerator{},
			DPUArtifactGenerator: &mockDPUArtifactGenerator{
				bf3: []byte("bf.cfg"),
			},
			Options: dutil.DPUOptions{
				BFCFGTemplateFile:    "",
				DPUInstallInterface:  string(provisioningv1.InstallViaGNOI),
				BFBRegistryNodeLocal: true,
				BFBRegistryNamespace: testNS.Name,
			},
			Recorder:          record.NewFakeRecorder(10),
			BFBRegistryClient: registryClient,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
		Expect(status.BFCFGFile).To(HavePrefix("/bfb/bfcfg/"))
		Expect(registryClient.puts).To(HaveLen(1))
		Expect(registryClient.heads).To(HaveLen(2))
	})

	Describe("BlueField 4 ISO path", func() {
		It("should create ISO image and set BFCFGFile to iso path when DPUDevice is BlueField 4", func() {
			createDPFOperatorConfig()

			node := nodeObj(defaultNodeName)
			createObject(node)

			flavor := dpuFlavorObj(defaultFlavorName)
			createObject(flavor)

			cluster := staticDPUClusterObj(defaultClusterName)
			createObject(cluster)

			dpuNode := dpuNodeObj(defaultNodeName)
			createObject(dpuNode)
			patch := client.MergeFrom(dpuNode.DeepCopy())
			dpuNode.Status.KubeNodeRef = ptr.To(node.Name)
			Expect(k8sClient.Status().Patch(ctx, dpuNode, patch)).To(Succeed())

			dpuDevice := dpuDeviceObj(defaultDeviceName)
			createObject(dpuDevice)
			deviceStatusPatch := client.MergeFrom(dpuDevice.DeepCopy())
			dpuDevice.Status.DPUType = provisioningv1.DPUTypeBlueField4
			Expect(k8sClient.Status().Patch(ctx, dpuDevice, deviceStatusPatch)).To(Succeed())

			dpu := dpuObj(defaultDPUName)
			dpu.Spec.DPUFlavor = defaultFlavorName
			dpu.Spec.Cluster = provisioningv1.K8sCluster{
				Name:      defaultClusterName,
				Namespace: testNS.Name,
			}
			dpu.Spec.DPUNodeName = dpuNode.Name
			dpu.Spec.DPUDeviceName = defaultDeviceName
			dpu.Status.Phase = provisioningv1.DPUPrepareBFB

			tempDir, err := os.MkdirTemp("", "bfb-bf4-test")
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = os.RemoveAll(tempDir) }()

			originalBFBBaseDir := cutil.BFBBaseDir
			cutil.BFBBaseDir = tempDir
			defer func() { cutil.BFBBaseDir = originalBFBBaseDir }()

			status, err := state.PrepareBFB(ctx, dpu,
				&dutil.ControllerContext{
					Client: k8sClient,
					JoinCommandGenerator: &mockJoinCommandGenerator{
						returnError: false,
					},
					DPUArtifactGenerator: &mockDPUArtifactGenerator{
						bf4: dutil.BF4Artifact{
							UserData:      []byte("#cloud-config\n"),
							NetworkConfig: []byte("network:\n  config: disabled\n"),
						},
					},
					Options: dutil.DPUOptions{
						BFCFGTemplateFile:   "",
						DPUInstallInterface: string(provisioningv1.InstallViaGNOI),
					},
				},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUOSInstalling))
			Expect(status.BFCFGFile).To(HaveSuffix("seed.iso"))
			Expect(status.Conditions).Should(ContainElements(
				And(
					HaveField("Type", provisioningv1.DPUCondBFBPrepared.String()),
					HaveField("Status", metav1.ConditionTrue),
				),
			))

			_, err = os.Stat(status.BFCFGFile)
			Expect(err).NotTo(HaveOccurred())
		})
	})
})
