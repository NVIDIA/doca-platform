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
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	dpucluster "github.com/nvidia/doca-platform/pkg/dpucluster"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("DPU: Ready", func() {
	var (
		defaultDPUName        = "dpu-ready-test"
		defaultDPUNodeName    = "dpu-node-ready-test"
		defaultDPUDeviceName  = "dpu-device-ready-test"
		defaultDPUClusterName = "dpu-cluster-ready-test"
		strTrue               = "true"

		// Common objects created in BeforeEach
		dpuDevice        *provisioningv1.DPUDevice
		dpuNode          *provisioningv1.DPUNode
		dpuCluster       *provisioningv1.DPUCluster
		dpuClusterClient client.Client
	)

	BeforeEach(func() {
		By("prepare DPUDevice CR")
		dpuDevice = dpuDeviceObj(defaultDPUDeviceName)
		createObject(dpuDevice)

		By("prepare DPUNode CR")
		dpuNode = dpuNodeObj(defaultDPUNodeName)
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
		dpuCluster = staticDPUClusterObj(defaultDPUClusterName)
		kamajiSecret, err := testutils.GetFakeKamajiClusterSecretFromEnvtest(*dpuCluster, cfg)
		Expect(err).ToNot(HaveOccurred())
		createObject(kamajiSecret)
		createObject(dpuCluster)
		dpuClusterClient, err = dpucluster.NewConfig(k8sClient, dpuCluster).Client(ctx)
		Expect(err).ToNot(HaveOccurred())
	})

	// Helper function to create a basic DPU with common configuration
	createBasicDPU := func(nodeLabels map[string]string, nodeEffect provisioningv1.NodeEffect) *provisioningv1.DPU {
		dpu := dpuObj(defaultDPUName)
		dpu.Name = defaultDPUName
		dpu.Spec.PCIAddress = ptr.To("0000-00-00")
		dpu.Spec.DPUNodeName = dpuNode.Name
		dpu.Spec.DPUDeviceName = dpuDevice.Name
		dpu.Spec.Cluster.Namespace = dpuCluster.Namespace
		dpu.Spec.Cluster.Name = dpuCluster.Name
		dpu.Spec.Cluster.NodeLabels = nodeLabels
		dpu.Spec.NodeEffect = nodeEffect
		dpu.Status.Phase = provisioningv1.DPUReady
		dpu.Status.DPUInstallInterface = ptr.To(string(provisioningv1.InstallViaGNOI))
		return dpu
	}

	// Helper function to create a node in the DPUCluster
	createNodeInDPUCluster := func(dpu *provisioningv1.DPU, annotations map[string]string, addresses []corev1.NodeAddress) *corev1.Node {
		nodeInDPUCluster := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:        dpu.Name,
				Annotations: annotations,
			},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{
					{
						Type:   corev1.NodeReady,
						Status: corev1.ConditionTrue,
					},
				},
				Addresses: addresses,
			},
		}
		Expect(dpuClusterClient.Create(ctx, nodeInDPUCluster)).To(Succeed())
		DeferCleanup(testutils.CleanupAndWait, ctx, dpuClusterClient, nodeInDPUCluster)
		return nodeInDPUCluster
	}

	// nodeEffectWithLabels returns a NoEffect NodeEffect with the given nodeEffect.nodeLabels and nodeEffect.nodeAnnotations.
	nodeEffectWithLabels := func(labels, annotations map[string]string) provisioningv1.NodeEffect {
		return provisioningv1.NodeEffect{
			Action: provisioningv1.Action{NoEffect: ptr.To(true)},
			UpgradePolicy: provisioningv1.UpgradePolicy{
				NodeLabels:      labels,
				NodeAnnotations: annotations,
			},
		}
	}

	getNode := func(dpu *provisioningv1.DPU) *corev1.Node {
		node := &corev1.Node{}
		Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Name: dpu.Name}, node)).To(Succeed())
		return node
	}

	// setNodeLabels sets labels on a node that already exists in the DPUCluster.
	setNodeLabels := func(node *corev1.Node, labels map[string]string) {
		patch := client.MergeFrom(node.DeepCopy())
		node.Labels = labels
		Expect(dpuClusterClient.Patch(ctx, node, patch)).To(Succeed())
	}

	// readyFor runs the Ready state handler for the given install interface.
	readyFor := func(dpu *provisioningv1.DPU, installInterface provisioningv1.DPUInstallInterfaceType) (provisioningv1.DPUStatus, error) {
		return state.Ready(ctx, dpu,
			&dutil.ControllerContext{
				Client: k8sClient,
				Options: dutil.DPUOptions{
					DPUInstallInterface: string(installInterface),
				},
			},
		)
	}

	Context("E/W NIC runtime configuration", func() {
		It("DPU: Ready: should stay in Ready phase with Ready=False when no E/W NIC device is configured", func() {
			dpu := createBasicDPU(
				map[string]string{"existing": "label"},
				provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
			)
			dpu.Status.AgentStatus = &provisioningv1.AgentStatus{
				EWNICRuntimeConfig: &provisioningv1.EWNICRuntimeConfigStatus{
					DiscoveredDevices: ptr.To(int32(1)),
					FailedDevices: []provisioningv1.EWNICDeviceFailure{{
						PCIAddress: ptr.To("0000:03:00"),
						Reason:     ptr.To("ApplyFailed"),
						Message:    ptr.To("dmspe missing libmstflint_sdk.so"),
					}},
				},
			}

			By("creating a Node in the DPUCluster")
			createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedLabelsOnDPUKey: `{"existing":"label"}`},
				nil,
			)

			status, err := state.Ready(ctx, dpu,
				&dutil.ControllerContext{
					Client: k8sClient,
					Options: dutil.DPUOptions{
						DPUInstallInterface: string(provisioningv1.InstallViaGNOI),
					},
				},
			)
			Expect(err).To(Succeed())
			Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
			Expect(status.Conditions).Should(ContainElement(
				And(
					HaveField("Type", provisioningv1.DPUCondEWNICsReady.String()),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", "NoEWNICDeviceConfigured"),
					HaveField("Message", "0/1 E/W NIC devices configured: 0000:03:00 (ApplyFailed)"),
				),
			))
		})

		It("DPU: Ready: should keep Ready=True when some E/W NIC devices are configured", func() {
			dpu := createBasicDPU(
				map[string]string{"existing": "label"},
				provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
			)
			dpu.Status.AgentStatus = &provisioningv1.AgentStatus{
				EWNICRuntimeConfig: &provisioningv1.EWNICRuntimeConfigStatus{
					DiscoveredDevices: ptr.To(int32(2)),
					ConfiguredDevices: ptr.To(int32(1)),
					FailedDevices: []provisioningv1.EWNICDeviceFailure{{
						PCIAddress: ptr.To("0000:04:00"),
						Reason:     ptr.To("NoCarrier"),
						Message:    ptr.To("has NO-CARRIER"),
					}},
				},
			}

			By("creating a Node in the DPUCluster")
			createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedLabelsOnDPUKey: `{"existing":"label"}`},
				nil,
			)

			status, err := state.Ready(ctx, dpu,
				&dutil.ControllerContext{
					Client: k8sClient,
					Options: dutil.DPUOptions{
						DPUInstallInterface: string(provisioningv1.InstallViaGNOI),
					},
				},
			)
			Expect(err).To(Succeed())
			Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
			Expect(status.Conditions).Should(ContainElement(
				And(
					HaveField("Type", provisioningv1.DPUCondEWNICsReady.String()),
					HaveField("Status", metav1.ConditionTrue),
				),
			))
		})
	})

	Context("oob_net0 of an IPv6 DPU", func() {
		readyIPv6DPU := func() *provisioningv1.DPU {
			dpu := createBasicDPU(
				map[string]string{"existing": "label"},
				provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
			)
			dpu.Status.IPFamilyPolicy = provisioningv1.IPFamilyPolicyIPv6
			dpu.Status.Conditions = []metav1.Condition{{
				Type:   provisioningv1.DPUCondOSInstalled.String(),
				Status: metav1.ConditionTrue,
				Reason: "OsInstalled",
			}}
			dpu.Status.AgentStatus = &provisioningv1.AgentStatus{
				OOBNetwork: &provisioningv1.OOBNetworkStatus{
					Addresses:  &[]provisioningv1.OOBAddress{{Address: "fd00:10:110::211", Family: corev1.IPv6Protocol, DefaultRoute: ptr.To(true)}},
					DNSServers: []string{"fd00:10:110::53"},
				},
			}
			return dpu
		}

		It("DPU: Ready: should stay in Ready phase with OOBNetworkReady=False when the Node registered with IPv4", func() {
			dpu := readyIPv6DPU()
			createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedLabelsOnDPUKey: `{"existing":"label"}`},
				[]corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.110.211"}},
			)

			status, err := state.Ready(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).To(Succeed())
			Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
			// OOBNetworkReady holds Ready back through the Ready summary that the DPU controller sets.
			Expect(status.Conditions).Should(ContainElements(
				And(
					HaveField("Type", provisioningv1.DPUCondOOBNetworkReady.String()),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", "NodeFamiliesMismatch"),
					HaveField("Message", "node families are [IPv4], want [IPv6]"),
					HaveField("ObservedGeneration", dpu.Generation),
				),
				And(
					HaveField("Type", provisioningv1.DPUCondNodeReady.String()),
					HaveField("Status", metav1.ConditionTrue),
				),
			))
		})

		It("DPU: Ready: should still apply a disruptive node label change while OOBNetworkReady is False", func() {
			dpu := readyIPv6DPU()
			dpu.Spec.Cluster.NodeLabels = nil
			dpu.Spec.NodeEffect.UpgradePolicy.NodeLabels = map[string]string{"existing": "label", "new": "label"}
			createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedDisruptiveLabelsOnDPUKey: `{"existing":"label"}`},
				[]corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.110.211"}},
			)

			status, err := state.Ready(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).To(Succeed())
			// A NodeFamiliesMismatch lasts until someone fixes the network, so it must not hold back
			// the label change: the DPU moves on to Node Effect to apply it.
			Expect(status.Phase).To(Equal(provisioningv1.DPUNodeEffect))
			Expect(status.Conditions).Should(ContainElement(
				And(
					HaveField("Type", provisioningv1.DPUCondOOBNetworkReady.String()),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", "NodeFamiliesMismatch"),
				),
			))
		})

		It("DPU: Ready: should have OOBNetworkReady=True when the Node registered with IPv6", func() {
			dpu := readyIPv6DPU()
			createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedLabelsOnDPUKey: `{"existing":"label"}`},
				[]corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "fd00:10:110::211"}},
			)

			status, err := state.Ready(ctx, dpu, &dutil.ControllerContext{Client: k8sClient})
			Expect(err).To(Succeed())
			Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
			Expect(status.Conditions).Should(ContainElements(
				And(
					HaveField("Type", provisioningv1.DPUCondOOBNetworkReady.String()),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", "FamiliesReady"),
					HaveField("Message", "oob_net0 has IPv6 fd00:10:110::211; node families are [IPv6]"),
				),
				And(
					HaveField("Type", provisioningv1.DPUCondNodeReady.String()),
					HaveField("Status", metav1.ConditionTrue),
				),
				And(
					HaveField("Type", provisioningv1.DPUCondEWNICsReady.String()),
					HaveField("Status", metav1.ConditionTrue),
				),
			))
		})
	})

	Context("Basic Functionality", func() {
		It("DPU: Ready: should stay in Ready state when no label changes", func() {
			dpu := createBasicDPU(
				map[string]string{"existing": "label"},
				provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
			)

			By("creating a Node in the DPUCluster")
			createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedLabelsOnDPUKey: `{"existing":"label"}`},
				[]corev1.NodeAddress{
					{Type: corev1.NodeInternalIP, Address: "192.168.1.1"},
				},
			)

			By("giving the DPU a generation the health conditions have to carry")
			dpu.Generation = 7

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := state.Ready(ctx, dpu,
					&dutil.ControllerContext{
						Client: k8sClient,
						Options: dutil.DPUOptions{
							DPUInstallInterface: string(installInterface),
						},
					},
				)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
				Expect(status.Conditions).Should(ContainElements(
					And(
						HaveField("Type", provisioningv1.DPUCondNodeReady.String()),
						HaveField("Status", metav1.ConditionTrue),
						HaveField("ObservedGeneration", dpu.Generation),
					),
					And(
						HaveField("Type", provisioningv1.DPUCondEWNICsReady.String()),
						HaveField("Status", metav1.ConditionTrue),
						HaveField("ObservedGeneration", dpu.Generation),
					),
				))
			})
		})

		It("DPU: Ready: should stay in Ready when immediate labels change, without applying them or entering Node Effect", func() {
			dpu := createBasicDPU(
				map[string]string{"key1": "value1", "key2": "value2"},
				provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
			)

			By("creating a Node in the DPUCluster")
			createNodeInDPUCluster(dpu, nil, nil)

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := readyFor(dpu, installInterface)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
				Expect(status.PostProvisioningNodeEffect).To(BeNil())

				By("verifying Ready does not apply the immediate labels itself")
				node := getNode(dpu)
				Expect(node.Labels).NotTo(HaveKey("key1"))
				Expect(node.Labels).NotTo(HaveKey("key2"))
				Expect(node.Annotations).NotTo(HaveKey(cutil.LastAppliedLabelsOnDPUKey))
			})
		})

		It("DPU: Ready: should stay in Ready when immediate annotations change", func() {
			dpu := createBasicDPU(nil, provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}})
			dpu.Spec.Cluster.NodeAnnotations = map[string]string{"owner": "team-net"}

			By("creating a Node in the DPUCluster")
			createNodeInDPUCluster(dpu, nil, nil)

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := readyFor(dpu, installInterface)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
				Expect(status.PostProvisioningNodeEffect).To(BeNil())
				Expect(getNode(dpu).Annotations).NotTo(HaveKey("owner"))
			})
		})

		It("DPU: Ready: should transition to DPUNodeEffect when a disruptive label is new", func() {
			dpu := createBasicDPU(
				nil,
				nodeEffectWithLabels(map[string]string{"new": "label"}, nil),
			)

			By("creating a Node in the DPUCluster")
			createNodeInDPUCluster(dpu, nil, nil)

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := readyFor(dpu, installInterface)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUNodeEffect))
				Expect(status.PostProvisioningNodeEffect).To(Equal(ptr.To(true)))
			})
		})
	})

	Context("Disruptive labels and annotations", func() {
		// expectNodeEffect runs Ready for each interface and expects Node Effect to start.
		expectNodeEffect := func(dpu *provisioningv1.DPU) {
			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := readyFor(dpu, installInterface)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUNodeEffect))
				Expect(status.PostProvisioningNodeEffect).To(Equal(ptr.To(true)))
			})
		}
		// expectStaysReady runs Ready for each interface and expects no phase change.
		expectStaysReady := func(dpu *provisioningv1.DPU) {
			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := readyFor(dpu, installInterface)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
				Expect(status.PostProvisioningNodeEffect).To(BeNil())
			})
		}

		It("DPU: Ready: should transition to DPUNodeEffect when a disruptive label value differs from the node", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(map[string]string{"rev": "rev-2"}, nil))
			node := createNodeInDPUCluster(dpu, nil, nil)
			setNodeLabels(node, map[string]string{"rev": "rev-1"})

			expectNodeEffect(dpu)
		})

		for name, applyOnLabelChange := range map[string]*bool{"nil": nil, "false": ptr.To(false), "true": ptr.To(true)} {
			It("DPU: Ready: should transition to DPUNodeEffect on a disruptive change when ApplyOnLabelChange is "+name, func() {
				dpu := createBasicDPU(nil, nodeEffectWithLabels(map[string]string{"rev": "rev-2"}, nil))
				dpu.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange = applyOnLabelChange //nolint:staticcheck // testing deprecated field is ignored
				node := createNodeInDPUCluster(dpu, nil, nil)
				setNodeLabels(node, map[string]string{"rev": "rev-1"})

				expectNodeEffect(dpu)
			})
		}

		It("DPU: Ready: should transition to DPUNodeEffect when deprecated ApplyOnLabelChange is true and cluster labels change", func() {
			dpu := createBasicDPU(
				map[string]string{"new": "label"},
				provisioningv1.NodeEffect{
					Action:        provisioningv1.Action{NoEffect: ptr.To(true)},
					UpgradePolicy: provisioningv1.UpgradePolicy{ApplyOnLabelChange: ptr.To(true)}, //nolint:staticcheck // testing deprecated fallback
				},
			)
			createNodeInDPUCluster(dpu, map[string]string{cutil.LastAppliedLabelsOnDPUKey: `{"old":"label"}`}, nil)

			expectNodeEffect(dpu)
		})

		It("DPU: Ready: should stay in Ready when the disruptive label already has the desired value on the node", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(map[string]string{"rev": "rev-2"}, nil))
			// No record: a label that a migrated manifest already put on the node does not drain on upgrade.
			node := createNodeInDPUCluster(dpu, nil, nil)
			setNodeLabels(node, map[string]string{"rev": "rev-2"})

			expectStaysReady(dpu)
		})

		It("DPU: Ready: should transition to DPUNodeEffect when a disruptive label is removed from both maps", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(nil, nil))
			node := createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedDisruptiveLabelsOnDPUKey: `{"gone":"x"}`},
				nil,
			)
			setNodeLabels(node, map[string]string{"gone": "x"})

			expectNodeEffect(dpu)
		})

		It("DPU: Ready: should stay in Ready when a label moves from the disruptive to the immediate map with the same value", func() {
			dpu := createBasicDPU(map[string]string{"rev": "rev-2"}, nodeEffectWithLabels(nil, nil))
			node := createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedDisruptiveLabelsOnDPUKey: `{"rev":"rev-2"}`},
				nil,
			)
			setNodeLabels(node, map[string]string{"rev": "rev-2"})

			expectStaysReady(dpu)
		})

		It("DPU: Ready: should stay in Ready when a label moves from the immediate to the disruptive map with the same value", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(map[string]string{"rev": "rev-2"}, nil))
			node := createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedLabelsOnDPUKey: `{"rev":"rev-2"}`},
				nil,
			)
			setNodeLabels(node, map[string]string{"rev": "rev-2"})

			expectStaysReady(dpu)
		})

		It("DPU: Ready: should transition to DPUNodeEffect when a label moves between the maps with a different value", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(map[string]string{"rev": "rev-2"}, nil))
			node := createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedLabelsOnDPUKey: `{"rev":"rev-1"}`},
				nil,
			)
			setNodeLabels(node, map[string]string{"rev": "rev-1"})

			expectNodeEffect(dpu)
		})

		It("DPU: Ready: should not start Node Effect while an in-place round is in progress", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(map[string]string{"rev": "rev-2"}, nil))
			dpu.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{
				InProgress: ptr.To(true),
				Round:      2,
			}
			createNodeInDPUCluster(dpu, nil, nil)

			expectStaysReady(dpu)
		})

		It("DPU: Ready: should transition to DPUNodeEffect when a disruptive annotation is new", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(nil, map[string]string{"dpf.example.com/config-rev": "1"}))
			createNodeInDPUCluster(dpu, nil, nil)

			expectNodeEffect(dpu)
		})

		It("DPU: Ready: should transition to DPUNodeEffect when a disruptive annotation value differs from the node", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(nil, map[string]string{"dpf.example.com/config-rev": "2"}))
			createNodeInDPUCluster(dpu, map[string]string{"dpf.example.com/config-rev": "1"}, nil)

			expectNodeEffect(dpu)
		})

		It("DPU: Ready: should stay in Ready when the disruptive annotation already has the desired value on the node", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(nil, map[string]string{"dpf.example.com/config-rev": "1"}))
			createNodeInDPUCluster(dpu, map[string]string{"dpf.example.com/config-rev": "1"}, nil)

			expectStaysReady(dpu)
		})

		It("DPU: Ready: should transition to DPUNodeEffect when a disruptive annotation is removed from both maps", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(nil, nil))
			createNodeInDPUCluster(dpu,
				map[string]string{
					"gone": "x",
					cutil.LastAppliedDisruptiveAnnotationsOnDPUKey: `{"gone":"x"}`,
				},
				nil,
			)

			expectNodeEffect(dpu)
		})

		It("DPU: Ready: should stay in Ready when a disruptive annotation moves to the immediate map with the same value", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(nil, nil))
			dpu.Spec.Cluster.NodeAnnotations = map[string]string{"dpf.example.com/config-rev": "1"}
			createNodeInDPUCluster(dpu,
				map[string]string{
					"dpf.example.com/config-rev":                   "1",
					cutil.LastAppliedDisruptiveAnnotationsOnDPUKey: `{"dpf.example.com/config-rev":"1"}`,
				},
				nil,
			)

			expectStaysReady(dpu)
		})
	})

	Context("Label Change Scenarios", func() {
		It("DPU: Ready: should handle nil ApplyOnLabelChange gracefully", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(map[string]string{"new": "label"}, nil))
			dpu.Spec.NodeEffect.UpgradePolicy.ApplyOnLabelChange = nil //nolint:staticcheck // testing deprecated field is ignored

			By("creating a Node in the DPUCluster")
			createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedDisruptiveLabelsOnDPUKey: `{"old":"label"}`},
				nil,
			)

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := readyFor(dpu, installInterface)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUNodeEffect))
			})
		})

		It("DPU: Ready: should handle empty label changes", func() {
			dpu := createBasicDPU(map[string]string{}, nodeEffectWithLabels(map[string]string{}, map[string]string{}))

			By("creating a Node in the DPUCluster")
			createNodeInDPUCluster(dpu,
				map[string]string{
					cutil.LastAppliedLabelsOnDPUKey:           `{}`,
					cutil.LastAppliedDisruptiveLabelsOnDPUKey: `{}`,
				},
				nil,
			)

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := readyFor(dpu, installInterface)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
			})
		})

		It("DPU: Ready: should handle malformed last applied disruptive labels annotation", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(nil, nil))

			By("creating a Node in the DPUCluster")
			createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedDisruptiveLabelsOnDPUKey: `invalid json`},
				nil,
			)

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := readyFor(dpu, installInterface)
				Expect(err).To(HaveOccurred())
				Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
			})
		})

		It("DPU: Ready: should handle JSON unmarshaling error in last applied disruptive labels", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(nil, nil))

			By("creating a Node in the DPUCluster with malformed JSON")
			createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedDisruptiveLabelsOnDPUKey: `{"key": "value", "unclosed":}`},
				nil,
			)

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := readyFor(dpu, installInterface)
				Expect(err).To(HaveOccurred())
				Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
			})
		})

		It("DPU: Ready: should handle malformed last applied disruptive annotations annotation", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(nil, nil))

			By("creating a Node in the DPUCluster")
			createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedDisruptiveAnnotationsOnDPUKey: `invalid json`},
				nil,
			)

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := readyFor(dpu, installInterface)
				Expect(err).To(HaveOccurred())
				Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
			})
		})

		It("DPU: Ready: should ignore a malformed record of the immediate labels", func() {
			dpu := createBasicDPU(map[string]string{"new": "label"}, provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}})

			By("creating a Node in the DPUCluster")
			createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedLabelsOnDPUKey: `invalid json`},
				nil,
			)

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := readyFor(dpu, installInterface)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
			})
		})

		It("DPU: Ready: should handle empty disruptive labels vs non-empty last applied", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(map[string]string{}, nil))

			By("creating a Node in the DPUCluster with a recorded disruptive label")
			createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedDisruptiveLabelsOnDPUKey: `{"existing":"label"}`},
				nil,
			)

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := readyFor(dpu, installInterface)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUNodeEffect))
			})
		})

		It("DPU: Ready: should handle non-empty disruptive labels vs empty last applied", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(map[string]string{"new": "label"}, nil))

			By("creating a Node in the DPUCluster with empty last applied disruptive labels")
			createNodeInDPUCluster(dpu,
				map[string]string{cutil.LastAppliedDisruptiveLabelsOnDPUKey: `{}`},
				nil,
			)

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := readyFor(dpu, installInterface)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUNodeEffect))
			})
		})
	})

	Context("Error Handling", func() {
		It("DPU: Ready: should handle DPU cluster not found", func() {
			// Create DPU with non-existent cluster
			dpu := dpuObj(defaultDPUName)
			dpu.Spec.Cluster = provisioningv1.K8sCluster{
				Name:      "non-existent-cluster",
				Namespace: testNS.Name,
			}
			dpu.Spec.NodeEffect = provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}}
			dpu.Status.Phase = provisioningv1.DPUReady

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := state.Ready(ctx, dpu,
					&dutil.ControllerContext{
						Client: k8sClient,
						Options: dutil.DPUOptions{
							DPUInstallInterface: string(installInterface),
						},
					},
				)
				Expect(err).To(HaveOccurred())
				Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
				Expect(status.Conditions).Should(ContainElements(
					And(
						HaveField("Type", provisioningv1.DPUCondNodeReady.String()),
						HaveField("Status", metav1.ConditionFalse),
						HaveField("Reason", "GetNodeFromDPUClusterError"),
						HaveField("Message", "dpuclusters.provisioning.dpu.nvidia.com \"non-existent-cluster\" not found"),
					),
				))
			})
		})

		It("DPU: Ready: should handle node not found", func() {
			dpu := createBasicDPU(
				map[string]string{},
				provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
			)

			// Note: No node is created in the DPUCluster to simulate "node not found"

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := state.Ready(ctx, dpu,
					&dutil.ControllerContext{
						Client: k8sClient,
						Options: dutil.DPUOptions{
							DPUInstallInterface: string(installInterface),
						},
					},
				)
				Expect(err).To(HaveOccurred())
				Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
				Expect(status.Conditions).Should(ContainElements(
					And(
						HaveField("Type", provisioningv1.DPUCondNodeReady.String()),
						HaveField("Status", metav1.ConditionFalse),
						HaveField("Reason", "GetNodeFromDPUClusterError"),
						HaveField("Message", "nodes \"dpu-ready-test\" not found"),
					),
				))
			})
		})

		It("DPU: Ready: should handle node not ready", func() {
			dpu := createBasicDPU(
				map[string]string{},
				provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
			)

			By("creating a Node in the DPUCluster that is not ready")
			nodeInDPUCluster := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: dpu.Name,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionFalse,
						},
					},
				},
			}
			Expect(dpuClusterClient.Create(ctx, nodeInDPUCluster)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, dpuClusterClient, nodeInDPUCluster)

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := state.Ready(ctx, dpu,
					&dutil.ControllerContext{
						Client: k8sClient,
						Options: dutil.DPUOptions{
							DPUInstallInterface: string(installInterface),
						},
					},
				)
				Expect(err).To(HaveOccurred())
				Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
				Expect(status.Conditions).Should(ContainElements(
					And(
						HaveField("Type", provisioningv1.DPUCondNodeReady.String()),
						HaveField("Status", metav1.ConditionFalse),
						HaveField("Reason", "NodeNotReady"),
					),
				))
			})
		})

		It("DPU: Ready: should report failed E/W NICs when the node is not ready", func() {
			dpu := createBasicDPU(
				map[string]string{},
				provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
			)
			dpu.Status.Conditions = []metav1.Condition{{
				Type:               provisioningv1.DPUCondEWNICsReady.String(),
				Status:             metav1.ConditionTrue,
				Reason:             "Success",
				LastTransitionTime: metav1.Now(),
			}}
			dpu.Status.AgentStatus = &provisioningv1.AgentStatus{
				EWNICRuntimeConfig: &provisioningv1.EWNICRuntimeConfigStatus{
					DiscoveredDevices: ptr.To(int32(1)),
					FailedDevices: []provisioningv1.EWNICDeviceFailure{{
						PCIAddress: ptr.To("0000:03:00"),
						Reason:     ptr.To("ApplyFailed"),
						Message:    ptr.To("dmspe missing libmstflint_sdk.so"),
					}},
				},
			}

			By("creating a Node in the DPUCluster that is not ready")
			nodeInDPUCluster := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: dpu.Name,
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{
						{
							Type:   corev1.NodeReady,
							Status: corev1.ConditionFalse,
						},
					},
				},
			}
			Expect(dpuClusterClient.Create(ctx, nodeInDPUCluster)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, dpuClusterClient, nodeInDPUCluster)

			status, err := state.Ready(ctx, dpu,
				&dutil.ControllerContext{
					Client: k8sClient,
					Options: dutil.DPUOptions{
						DPUInstallInterface: string(provisioningv1.InstallViaGNOI),
					},
				},
			)
			Expect(err).To(HaveOccurred())
			Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
			Expect(status.Conditions).Should(ContainElements(
				And(
					HaveField("Type", provisioningv1.DPUCondNodeReady.String()),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", "NodeNotReady"),
				),
				And(
					HaveField("Type", provisioningv1.DPUCondEWNICsReady.String()),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", "NoEWNICDeviceConfigured"),
				),
			))
		})
	})

	Context("Address Update Logic", func() {
		It("DPU: Ready: should update addresses when they change", func() {
			dpu := createBasicDPU(
				map[string]string{},
				provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
			)

			By("creating a Node in the DPUCluster with addresses")
			createNodeInDPUCluster(dpu, nil, []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: "192.168.1.1"},
				{Type: corev1.NodeHostName, Address: "test-node"},
			})

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := state.Ready(ctx, dpu,
					&dutil.ControllerContext{
						Client: k8sClient,
						Options: dutil.DPUOptions{
							DPUInstallInterface: string(installInterface),
						},
					},
				)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
				Expect(status.Addresses).To(HaveLen(2))
				Expect(status.Addresses).Should(ContainElements(
					And(
						HaveField("Type", corev1.NodeInternalIP),
						HaveField("Address", "192.168.1.1"),
					),
					And(
						HaveField("Type", corev1.NodeHostName),
						HaveField("Address", "test-node"),
					),
				))
			})
		})

		It("DPU: Ready: should not update addresses when they are the same", func() {
			dpu := createBasicDPU(
				map[string]string{},
				provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
			)
			// Set initial addresses in status
			dpu.Status.Addresses = []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: "192.168.1.1"},
				{Type: corev1.NodeHostName, Address: "test-node"},
			}

			By("creating a Node in the DPUCluster with same addresses")
			createNodeInDPUCluster(dpu, nil, []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: "192.168.1.1"},
				{Type: corev1.NodeHostName, Address: "test-node"},
			})

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := state.Ready(ctx, dpu,
					&dutil.ControllerContext{
						Client: k8sClient,
						Options: dutil.DPUOptions{
							DPUInstallInterface: string(installInterface),
						},
					},
				)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
				Expect(status.Addresses).To(HaveLen(2))
				Expect(status.Addresses).Should(ContainElements(
					And(
						HaveField("Type", corev1.NodeInternalIP),
						HaveField("Address", "192.168.1.1"),
					),
					And(
						HaveField("Type", corev1.NodeHostName),
						HaveField("Address", "test-node"),
					),
				))
			})
		})
	})

	Context("Edge Cases", func() {
		It("DPU: Ready: should handle missing last applied labels annotation", func() {
			dpu := createBasicDPU(nil, nodeEffectWithLabels(map[string]string{"new": "label"}, nil))

			By("creating a Node in the DPUCluster without last applied labels annotation")
			createNodeInDPUCluster(dpu, nil, nil)

			runForEachInterface(func(installInterface provisioningv1.DPUInstallInterfaceType) {
				status, err := state.Ready(ctx, dpu,
					&dutil.ControllerContext{
						Client: k8sClient,
						Options: dutil.DPUOptions{
							DPUInstallInterface: string(installInterface),
						},
					},
				)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUNodeEffect))
				Expect(status.PostProvisioningNodeEffect).To(Equal(ptr.To(true)))
			})
		})

		Context("in-place reconfig", func() {
			It("clears DPUReconfiguring when the DPU is Ready again and does not start another Node Effect", func() {
				dpu := createBasicDPU(nil, nodeEffectWithLabels(map[string]string{"new": "label"}, nil))
				dpu.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{
					InProgress: ptr.To(true),
					Round:      2,
				}
				cutil.SetDPUCondition(&dpu.Status, &metav1.Condition{
					Type:    provisioningv1.DPUCondReconfiguring.String(),
					Status:  metav1.ConditionTrue,
					Reason:  "ReconfigPending",
					Message: "2",
				})

				By("creating a Node in the DPUCluster whose labels differ")
				createNodeInDPUCluster(dpu,
					map[string]string{cutil.LastAppliedDisruptiveLabelsOnDPUKey: `{"old":"label"}`},
					nil,
				)

				status, err := state.Ready(ctx, dpu,
					&dutil.ControllerContext{
						Client: k8sClient,
						Options: dutil.DPUOptions{
							DPUInstallInterface: string(provisioningv1.InstallViaGNOI),
						},
					},
				)
				Expect(err).To(Succeed())
				Expect(status.Phase).To(Equal(provisioningv1.DPUReady))
				Expect(status.PostProvisioningNodeEffect).To(BeNil())
				Expect(status.PostProvisioningDPUConfig).To(BeNil())
				Expect(status.Conditions).To(ContainElements(
					And(
						HaveField("Type", provisioningv1.DPUCondNodeReady.String()),
						HaveField("Status", metav1.ConditionTrue),
					),
					And(
						HaveField("Type", provisioningv1.DPUCondReconfiguring.String()),
						HaveField("Status", metav1.ConditionFalse),
						HaveField("Reason", "ReconfigCompleted"),
						HaveField("Message", "2"),
					),
				))
			})
		})
	})
})
