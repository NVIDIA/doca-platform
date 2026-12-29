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
	"fmt"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/cmx"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	dpucluster "github.com/nvidia/doca-platform/pkg/dpucluster"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var _ = Describe("DPU: cluster config", func() {
	var (
		defaultDPUName        = "dpu-cluster-config-test"
		defaultDPUNodeName    = "dpu-node-cluster-config-test"
		defaultDPUDeviceName  = "dpu-device-cluster-config-test"
		defaultDPUClusterName = "dpu-cluster-cluster-config-test"
		strTrue               = "true"
	)

	Context("successful cases", func() {
		It("Update labels", func() {
			By("prepare DPUDevice CR")
			dpuDevice := dpuDeviceObj(defaultDPUDeviceName)
			createObject(dpuDevice)

			By("prepare DPUNode CR")
			dpuNode := dpuNodeObj(defaultDPUNodeName)
			dpuNode.Finalizers = []string{provisioningv1.DPUNodeFinalizer}
			dpuNode.Labels[cutil.NodeFeatureDiscoveryLabelPrefix+cutil.DPUOOBBridgeConfiguredLabel] = strTrue
			dpuNode.Spec.DPUs = []provisioningv1.DPURef{
				{
					Name: dpuDevice.Name,
				},
			}
			createObject(dpuNode)
			patch := client.MergeFrom(dpuNode.DeepCopy())
			dpuNode.Status.DPUInstallInterface = ptr.To(string(provisioningv1.InstallViaGNOI))
			Expect(k8sClient.Status().Patch(ctx, dpuNode, patch)).To(Succeed())

			By("prepare the DPUCluster")
			dpuCluster := staticDPUClusterObj(defaultDPUClusterName)
			kamajiSecret, err := testutils.GetFakeKamajiClusterSecretFromEnvtest(*dpuCluster, cfg)
			Expect(err).ToNot(HaveOccurred())
			createObject(kamajiSecret)
			createObject(dpuCluster)
			dpuClusterClient, err := dpucluster.NewConfig(k8sClient, dpuCluster).Client(ctx)
			Expect(err).ToNot(HaveOccurred())

			By("prepare DPU CR")
			dpu := dpuObj(defaultDPUName)
			dpu.Name = defaultDPUName
			dpu.Spec.PCIAddress = ptr.To("0000-00-00")
			dpu.Spec.DPUNodeName = dpuNode.Name
			dpu.Spec.DPUDeviceName = dpuDevice.Name
			dpu.Spec.Cluster.Namespace = dpuCluster.Namespace
			dpu.Spec.Cluster.Name = dpuCluster.Name
			dpu.Spec.Cluster.NodeLabels = map[string]string{
				"key1": "value1",
				"key2": "value2",
			}
			dpu.Status.Phase = provisioningv1.DPUClusterConfig
			dpu.Status.DPUInstallInterface = ptr.To(string(provisioningv1.InstallViaGNOI))

			By("creating a Node in the DPUCluster")
			nodeInDPUCluster := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: dpu.Name,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionTrue,
						},
					},
				},
			}
			Expect(dpuClusterClient.Create(ctx, nodeInDPUCluster)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, dpuClusterClient, nodeInDPUCluster)

			By("creating a node-join bootstrap token and kubeadm join secret")
			bootstrapToken := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bootstrap-token-abc123",
					Namespace: "kube-system",
					Labels: map[string]string{
						cutil.LabelDPUName:      dpu.Name,
						cutil.LabelDPUNamespace: dpu.Namespace,
					},
				},
				Type: corev1.SecretTypeBootstrapToken,
			}
			Expect(dpuClusterClient.Create(ctx, bootstrapToken)).To(Succeed())
			kubeadmJoinSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cutil.KubeadmJoinSecretName(dpu.Name),
					Namespace: dpu.Namespace,
				},
				Data: map[string][]byte{
					"join": []byte("kubeadm join example --token abc123.xyz789"),
				},
			}
			createObject(kubeadmJoinSecret)

			By("creating a DPU agent bootstrap token in the management cluster")
			Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: "kube-system"},
			}))).To(Succeed())
			agentBootstrapToken := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "bootstrap-token-ec277e",
					Namespace: "kube-system",
					Labels: map[string]string{
						cutil.LabelDPUName:      dpu.Name,
						cutil.LabelDPUNamespace: dpu.Namespace,
					},
				},
				Type: corev1.SecretTypeBootstrapToken,
			}
			createObject(agentBootstrapToken)

			readyRun := func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := state.ClusterConfig(ctx, dpu,
					&dutil.ControllerContext{
						Client: k8sClient,
						Options: dutil.DPUOptions{
							DPUInstallInterface: string(installInterface),
						},
					},
				)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUServiceReadiness))

				nodeInDPUCluster := &corev1.Node{}
				Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: dpu.Namespace, Name: dpu.Name}, nodeInDPUCluster)).To(Succeed())
				Expect(nodeInDPUCluster.Labels).To(HaveKeyWithValue("key1", "value1"))
				Expect(nodeInDPUCluster.Labels).To(HaveKeyWithValue("key2", "value2"))

				tokenList := &corev1.SecretList{}
				Expect(dpuClusterClient.List(ctx, tokenList,
					client.InNamespace("kube-system"),
					client.MatchingLabels{
						cutil.LabelDPUName:      dpu.Name,
						cutil.LabelDPUNamespace: dpu.Namespace,
					},
				)).To(Succeed())
				Expect(tokenList.Items).To(BeEmpty())

				deletedJoinSecret := &corev1.Secret{}
				err = k8sClient.Get(ctx, client.ObjectKey{Namespace: dpu.Namespace, Name: cutil.KubeadmJoinSecretName(dpu.Name)}, deletedJoinSecret)
				Expect(apierrors.IsNotFound(err)).To(BeTrue())

				agentTokenList := &corev1.SecretList{}
				Expect(k8sClient.List(ctx, agentTokenList,
					client.InNamespace("kube-system"),
					client.MatchingLabels{
						cutil.LabelDPUName:      dpu.Name,
						cutil.LabelDPUNamespace: dpu.Namespace,
					},
				)).To(Succeed())
				Expect(agentTokenList.Items).To(BeEmpty())
			}
			runForEachInterface(readyRun)

			By("remove labels")
			dpu.Status.Phase = provisioningv1.DPUClusterConfig
			delete(dpu.Spec.Cluster.NodeLabels, "key1")
			removeLabelsRun := func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := state.ClusterConfig(ctx, dpu,
					&dutil.ControllerContext{
						Client: k8sClient,
						Options: dutil.DPUOptions{
							DPUInstallInterface: string(installInterface),
						},
					},
				)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUServiceReadiness))

				nodeInDPUCluster := &corev1.Node{}
				Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: dpu.Namespace, Name: dpu.Name}, nodeInDPUCluster)).To(Succeed())
				Expect(nodeInDPUCluster.Labels).To(Not(HaveKey("key1")))
				Expect(nodeInDPUCluster.Labels).To(HaveKeyWithValue("key2", "value2"))
			}
			runForEachInterface(removeLabelsRun)
		})
	})

	Context("unsuccessful cases", func() {
		It("reports that the DPUCluster Kubernetes Node is missing", func() {
			By("preparing a DPUCluster without a Node for the DPU")
			dpuCluster := staticDPUClusterObj(defaultDPUClusterName)
			kamajiSecret, err := testutils.GetFakeKamajiClusterSecretFromEnvtest(*dpuCluster, cfg)
			Expect(err).ToNot(HaveOccurred())
			createObject(kamajiSecret)
			createObject(dpuCluster)

			By("preparing a Zero Trust DPU in the cluster configuration phase")
			dpu := dpuObj(defaultDPUName)
			dpu.Spec.Cluster.Namespace = dpuCluster.Namespace
			dpu.Spec.Cluster.Name = dpuCluster.Name
			dpu.Status.Phase = provisioningv1.DPUClusterConfig
			dpu.Status.DPUInstallInterface = ptr.To(string(provisioningv1.InstallViaRedFish))
			dpu.Status.DPUType = provisioningv1.DPUTypeBlueField4

			expectedMessage := fmt.Sprintf(
				"the DPU %s has not joined DPUCluster %s/%s; verify OOB connectivity and kubeadm/kubelet status",
				dpu.Name,
				dpuCluster.Namespace,
				dpuCluster.Name,
			)
			status, err := state.ClusterConfig(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})

			Expect(err).To(MatchError(expectedMessage))
			Expect(status.Phase).To(Equal(provisioningv1.DPUClusterConfig))
			Expect(status.Conditions).To(ContainElement(And(
				HaveField("Type", provisioningv1.DPUCondDPUClusterReady.String()),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", "DPUClusterNodeNotFound"),
				HaveField("Message", expectedMessage),
			)))
		})

		DescribeTable("revokes the join credentials when the node labels cannot be applied",
			func(name string, configure func(context.Context, *provisioningv1.DPU, *dutil.ControllerContext) (provisioningv1.DPUStatus, error)) {
				By("preparing the DPUCluster")
				dpuCluster := staticDPUClusterObj(defaultDPUClusterName)
				kamajiSecret, err := testutils.GetFakeKamajiClusterSecretFromEnvtest(*dpuCluster, cfg)
				Expect(err).ToNot(HaveOccurred())
				createObject(kamajiSecret)
				createObject(dpuCluster)
				dpuClusterClient, err := dpucluster.NewConfig(k8sClient, dpuCluster).Client(ctx)
				Expect(err).ToNot(HaveOccurred())

				By("preparing a DPU with a node label value the API server rejects")
				dpu := dpuObj("dpu-revoke-" + name)
				dpu.Spec.Cluster.Namespace = dpuCluster.Namespace
				dpu.Spec.Cluster.Name = dpuCluster.Name
				dpu.Spec.Cluster.NodeLabels = map[string]string{"key1": "bad value"}
				dpu.Status.Phase = provisioningv1.DPUClusterConfig
				dpu.Status.DPUInstallInterface = ptr.To(string(provisioningv1.InstallViaGNOI))

				By("creating a Ready Node in the DPUCluster")
				nodeInDPUCluster := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: dpu.Name},
					Status: corev1.NodeStatus{
						Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
					},
				}
				Expect(dpuClusterClient.Create(ctx, nodeInDPUCluster)).To(Succeed())
				DeferCleanup(testutils.CleanupAndWait, ctx, dpuClusterClient, nodeInDPUCluster)

				By("creating the node-join token, the kubeadm join secret and the DPU agent bootstrap token")
				Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: "kube-system"},
				}))).To(Succeed())
				dpuLabels := map[string]string{
					cutil.LabelDPUName:      dpu.Name,
					cutil.LabelDPUNamespace: dpu.Namespace,
				}
				nodeJoinToken := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "bootstrap-token-nj" + name, Namespace: "kube-system", Labels: dpuLabels},
					Type:       corev1.SecretTypeBootstrapToken,
				}
				Expect(dpuClusterClient.Create(ctx, nodeJoinToken)).To(Succeed())
				DeferCleanup(func() error { return client.IgnoreNotFound(dpuClusterClient.Delete(ctx, nodeJoinToken)) })
				createObject(&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: cutil.KubeadmJoinSecretName(dpu.Name), Namespace: dpu.Namespace},
					Data:       map[string][]byte{"join": []byte("kubeadm join example --token abc123.xyz789")},
				})
				agentToken := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "bootstrap-token-ag" + name, Namespace: "kube-system", Labels: dpuLabels},
					Type:       corev1.SecretTypeBootstrapToken,
				}
				createObject(agentToken)

				_, err = configure(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
				Expect(err).To(MatchError(ContainSubstring("failed to update node labels and annotations")))

				By("checking that every join credential is revoked")
				tokenList := &corev1.SecretList{}
				Expect(k8sClient.List(ctx, tokenList, client.InNamespace("kube-system"), client.MatchingLabels(dpuLabels))).To(Succeed())
				Expect(tokenList.Items).To(BeEmpty())
				err = k8sClient.Get(ctx, client.ObjectKey{Namespace: dpu.Namespace, Name: cutil.KubeadmJoinSecretName(dpu.Name)}, &corev1.Secret{})
				Expect(apierrors.IsNotFound(err)).To(BeTrue())
			},
			Entry("standard", "std", state.ClusterConfig),
			Entry("CMX", "cmx", cmx.ClusterConfig),
		)
	})
})

// TestClusterConfigUsesKamajiService checks standard and CMX endpoint selection.
func TestClusterConfigUsesKamajiService(t *testing.T) {
	for _, tt := range []struct {
		name      string
		configure func(context.Context, *provisioningv1.DPU, *dutil.ControllerContext) (provisioningv1.DPUStatus, error)
	}{
		{name: "standard", configure: state.ClusterConfig},
		{name: "CMX", configure: cmx.ClusterConfig},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			scheme := runtime.NewScheme()
			g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
			g.Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
			cluster := testutils.GetTestDPUCluster("test", "tenant")
			secret, err := testutils.GetFakeKamajiClusterSecretFromEnvtest(cluster, &rest.Config{Host: "https://127.0.0.1:1"})
			g.Expect(err).NotTo(HaveOccurred())
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&cluster, secret).Build()
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{Name: "dpu", Namespace: cluster.Namespace},
				Spec: provisioningv1.DPUSpec{Cluster: provisioningv1.K8sCluster{
					Name: cluster.Name, Namespace: cluster.Namespace,
				}},
				Status: provisioningv1.DPUStatus{
					Phase: provisioningv1.DPUClusterConfig, DPUInstallInterface: ptr.To(string(provisioningv1.InstallViaGNOI)),
				},
			}
			_, err = tt.configure(t.Context(), dpu, &dutil.ControllerContext{Client: c})
			g.Expect(err).To(MatchError(ContainSubstring("Kamaji API Service")))
		})
	}
}
