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
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"
	"github.com/nvidia/doca-platform/pkg/dpucluster"
	testutils "github.com/nvidia/doca-platform/test/utils"
	"github.com/nvidia/doca-platform/test/utils/informer"
	nvipamv1 "github.com/nvidia/doca-platform/third_party/api/nvipam/api/v1alpha1"

	"github.com/fluxcd/pkg/runtime/patch"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

//nolint:goconst
var _ = Describe("DPUServiceIPAM Controller", func() {
	Context("When reconciling a resource", func() {
		var testNS *corev1.Namespace
		BeforeEach(func() {
			By("Creating the namespaces")
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNS)
		})
		It("should successfully reconcile the DPUServiceIPAM", func() {
			By("Reconciling the created resource")
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Spec.IPV4Subnet = &dpuservicev1.Subnet{
				Subnet:         "10.0.0.0/24",
				Gateway:        "10.0.0.1",
				PerNodeIPCount: 10,
			}
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			By("checking that finalizer is added")
			Eventually(func(g Gomega) []string {
				got := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), got)).To(Succeed())
				return got.Finalizers
			}).WithTimeout(10 * time.Second).Should(ConsistOf([]string{dpuservicev1.DPUServiceIPAMFinalizer}))
		})
		It("should reject legacy and generic IPAM fields in the same object", func() {
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Spec.IPV4Subnet = &dpuservicev1.Subnet{
				Subnet: "192.0.2.0/24", Gateway: "192.0.2.1", PerNodeIPCount: 1,
			}
			dpuServiceIPAM.Spec.Subnet = &dpuservicev1.Subnet{
				Subnet: "192.0.2.0/24", Gateway: "192.0.2.1", PerNodeIPCount: 1,
			}
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(MatchError(ContainSubstring(
				"exactly one of ipv4Network, ipv4Subnet, network, or subnet must be specified",
			)))
		})
		It("should fail to create a resource with name exceeding the maximum length", func() {
			By("Creating the resource")
			dpuServiceIPAM := getIPV4NetworkDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = utilrand.String(64)
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(HaveOccurred())
		})
	})
	Context("When checking the behavior in a single DPU cluster", func() {
		var (
			testNS           *corev1.Namespace
			dpuCluster       provisioningv1.DPUCluster
			dpuClusterClient client.Client
		)
		BeforeEach(func() {
			By("Creating the namespaces")
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNS)

			By("Adding static test cluster")
			dpuCluster = testutils.GetTestStaticDPUCluster(testNS.Name, "envtest")
			kamajiSecret, err := testutils.GetFakeKamajiClusterSecretFromEnvtest(dpuCluster, cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(testClient.Create(ctx, kamajiSecret)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, kamajiSecret)

			Expect(testClient.Create(ctx, &dpuCluster)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, &dpuCluster)
			patcher := patch.NewSerialPatcher(&dpuCluster, testClient)

			// mark the cluster as ready so that the remoteCache treats it as ready
			dpuCluster.Status.Phase = provisioningv1.PhaseReady
			Expect(patcher.Patch(ctx, &dpuCluster, patch.WithFieldOwner("dpuservicechain-controller"))).To(Succeed())

			dpuClusterClient, err = dpucluster.NewConfig(testClient, &dpuCluster).Client(ctx)
			Expect(err).ToNot(HaveOccurred())
		})
		It("should reconcile NVIPAM IPPool in DPU cluster when ipv4Subnet is set", func() {
			By("Creating the DPUServiceIPAM resource")
			dpuServiceIPAM := getIPV4SubnetDPUServiceIPAM(testNS.Name)
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			clusterKey := client.ObjectKeyFromObject(&dpuCluster)

			By("Verifying DPUClusterAllocations is committed to status")
			Eventually(func(g Gomega) {
				got := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), got)).To(Succeed())
				g.Expect(got.Status.DPUClusterAllocations).To(ConsistOf(dpuservicev1.DPUClusterAllocation{
					DPUCluster: clusterKey.String(),
					IPRanges: []dpuservicev1.IPRange{
						{StartIP: "192.168.0.1", EndIP: "192.168.15.0"},
					},
				}))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Verifying IPPool is created with correct spec and exclusions")
			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, got)).To(Succeed())
				g.Expect(got.Labels).To(HaveKeyWithValue("dpu.nvidia.com/dpuserviceipam-name", "pool-1"))
				g.Expect(got.Labels).To(HaveKeyWithValue("dpu.nvidia.com/dpuserviceipam-namespace", testNS.Name))
				g.Expect(got.Labels).To(HaveKeyWithValue("some-label", "someValue"))
				g.Expect(got.Annotations).To(HaveKeyWithValue("some-annot", "someValue"))
				validateIPPool(g, got)
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Removing the DPUServiceIPAM resource")
			Expect(testClient.Delete(ctx, dpuServiceIPAM)).To(Succeed())

			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPoolList{}
				g.Expect(dpuClusterClient.List(ctx, got)).To(Succeed())
				g.Expect(got.Items).To(BeEmpty())
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})
		It("should reconcile an IPv6 IPPool in the DPU cluster", func() {
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "pool-v6-subnet"
			dpuServiceIPAM.Spec.Labels = map[string]string{"stack": "dual"}
			dpuServiceIPAM.Spec.Subnet = &dpuservicev1.Subnet{
				Subnet: "2001:db8::/120", Gateway: "2001:db8::1", PerNodeIPCount: 1,
				DefaultGateway: true, Routes: []dpuservicev1.Route{{Dst: "2001:db8:1::/64"}},
			}
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: dpuServiceIPAM.Name}, got)).To(Succeed())
				g.Expect(got.Spec.Subnet).To(Equal("2001:db8::/120"))
				g.Expect(got.Spec.Gateway).To(Equal("2001:db8::1"))
				g.Expect(got.Spec.PerNodeBlockSize).To(Equal(1))
				g.Expect(got.Spec.DefaultGateway).To(BeTrue())
				g.Expect(got.Spec.Routes).To(Equal([]nvipamv1.Route{{Dst: "2001:db8:1::/64"}}))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})
		It("should reconcile an IPv6 CIDRPool in the DPU cluster", func() {
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "pool-v6-network"
			dpuServiceIPAM.Spec.Labels = map[string]string{"stack": "dual"}
			dpuServiceIPAM.Spec.Network = &dpuservicev1.Network{
				Network: "2001:db8::/120", PrefixSize: 124, GatewayIndex: ptr.To[int32](1),
				Allocations: map[string]string{"node-b": "2001:db8::20/124", "node-a": "2001:db8::10/124"},
			}
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			Eventually(func(g Gomega) {
				got := &nvipamv1.CIDRPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: dpuServiceIPAM.Name}, got)).To(Succeed())
				g.Expect(got.Spec.CIDR).To(Equal("2001:db8::/120"))
				g.Expect(got.Spec.PerNodeNetworkPrefix).To(Equal(int32(124)))
				g.Expect(got.Spec.StaticAllocations).To(ConsistOf([]nvipamv1.CIDRPoolStaticAllocation{
					{NodeName: "node-a", Prefix: "2001:db8::10/124"},
					{NodeName: "node-b", Prefix: "2001:db8::20/124"},
				}))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})
		It("should preserve the child and status when migrating a legacy IPv4 subnet to the generic field", func() {
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "legacy-to-generic-subnet"
			dpuServiceIPAM.Spec.IPV4Subnet = &dpuservicev1.Subnet{
				Subnet: "192.0.2.0/24", Gateway: "192.0.2.1", PerNodeIPCount: 4,
			}
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			var originalUID types.UID
			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: dpuServiceIPAM.Name}, got)).To(Succeed())
				originalUID = got.UID
			}).WithTimeout(10 * time.Second).Should(Succeed())

			var originalAllocations []dpuservicev1.DPUClusterAllocation
			Eventually(func(g Gomega) {
				current := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), current)).To(Succeed())
				g.Expect(current.Status.DPUClusterAllocations).NotTo(BeEmpty())
				originalAllocations = current.DeepCopy().Status.DPUClusterAllocations
			}).WithTimeout(10 * time.Second).Should(Succeed())

			Eventually(func(g Gomega) {
				current := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), current)).To(Succeed())
				current.Spec.IPV4Subnet = nil
				current.Spec.Subnet = &dpuservicev1.Subnet{
					Subnet: "192.0.2.0/24", Gateway: "192.0.2.1", PerNodeIPCount: 4,
				}
				g.Expect(testClient.Update(ctx, current)).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			Eventually(func(g Gomega) {
				current := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), current)).To(Succeed())
				g.Expect(current.Status.ObservedGeneration).To(Equal(current.Generation))
				g.Expect(current.Status.DPUClusterAllocations).To(Equal(originalAllocations))
				got := &nvipamv1.IPPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: dpuServiceIPAM.Name}, got)).To(Succeed())
				g.Expect(got.UID).To(Equal(originalUID))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})
		It("should reconcile NVIPAM IPPool in DPU cluster with maximum name length", func() {
			name := utilrand.String(63)
			By("Creating the DPUServiceIPAM resource")
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = name
			dpuServiceIPAM.Spec.IPV4Subnet = &dpuservicev1.Subnet{
				Subnet:         "10.0.0.0/24",
				Gateway:        "10.0.0.1",
				PerNodeIPCount: 1,
			}
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: name}, got)).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})
		It("should successfully detect update on the NVIPAM IPPool", func() {
			By("Create DPUServiceIPAM")
			dpuServiceIPAM := getIPV4SubnetDPUServiceIPAM(testNS.Name)
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			By("Verify NVIPAM IPPool is created")
			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, got)).To(Succeed())
			}, timeout, interval).Should(Succeed())

			By("Verify IPPool")
			ipPool := &nvipamv1.IPPool{}
			Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, ipPool)).To(Succeed())
			Expect(ipPool.Labels).To(HaveKeyWithValue("dpu.nvidia.com/dpuserviceipam-name", "pool-1"))
			Expect(ipPool.Labels).To(HaveKeyWithValue("dpu.nvidia.com/dpuserviceipam-namespace", testNS.Name))

			By("Verify watcher is created")
			Eventually(func(g Gomega) {
				remoteClient, err := remoteCache.GetClient(client.ObjectKeyFromObject(&dpuCluster))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(remoteClient).NotTo(BeNil())
			}, timeout, interval).Should(Succeed())

			// now that we know the watcher is created, we can test the IPPool update
			// detection logic. For that purpose we create a fresh DPUServiceIPAM. This is needed
			// because the remote cache detecting a new dpuCluster and our reconciler creating a new watcher
			// for IPPool kind is an operation that is subject to race conditions. With the new
			// DPUServiceIPAM we can reduce unwanted reconciliation loops to a minimum.
			By("Recreate DPUServiceIPAM")
			Expect(testutils.CleanupAndWait(ctx, testClient, dpuServiceIPAM)).To(Succeed())
			dpuServiceIPAM = getIPV4SubnetDPUServiceIPAM(testNS.Name)
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			By("Verify NVIPAM IPPool is created")
			ipPool = &nvipamv1.IPPool{ObjectMeta: metav1.ObjectMeta{Name: "pool-1", Namespace: testNS.Name}}
			Eventually(func(g Gomega) {
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKeyFromObject(ipPool), ipPool)).NotTo(HaveOccurred())
				validateIPPool(g, ipPool)
			}, timeout*30, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				By("Update NVIPAM IPPool")
				gotIPPool := &nvipamv1.IPPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKeyFromObject(ipPool), gotIPPool)).To(Succeed())
				gotIPPool.Spec.Subnet = "192.168.0.0/16"
				gotIPPool.SetManagedFields(nil)
				gotIPPool.SetGroupVersionKind(schema.GroupVersionKind{
					Group:   nvipamv1.GroupVersion.Group,
					Version: nvipamv1.GroupVersion.Version,
					Kind:    "IPPool",
				})
				g.Expect(dpuClusterClient.Patch(ctx, gotIPPool, client.Apply, client.ForceOwnership, client.FieldOwner("dpuserviceipam-controller"))).To(Succeed())

				By("Verify NVIPAM IPPool is reverted")
				g.Eventually(func(g Gomega) {
					gotIPPool := &nvipamv1.IPPool{ObjectMeta: metav1.ObjectMeta{Name: "pool-1", Namespace: testNS.Name}}
					g.Expect(dpuClusterClient.Get(ctx, client.ObjectKeyFromObject(gotIPPool), gotIPPool)).NotTo(HaveOccurred())
					validateIPPool(g, gotIPPool)
				}, timeout, interval).Should(Succeed())
			}, timeout, interval).MustPassRepeatedly(10).Should(Succeed())
		})
		It("should delete only the NVIPAM IPPool related to the DPUServiceIPAM that is deleted", func() {
			By("Creating 2 DPUServiceIPAM resources")
			dpuServiceIPAMOne := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAMOne.Name = "resource-1"
			dpuServiceIPAMOne.Spec.IPV4Subnet = &dpuservicev1.Subnet{
				Subnet:         "192.168.0.0/20",
				Gateway:        "192.168.0.1",
				PerNodeIPCount: 256,
			}
			Expect(testClient.Create(ctx, dpuServiceIPAMOne)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAMOne)

			dpuServiceIPAMTwo := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAMTwo.Name = "resource-2"
			dpuServiceIPAMTwo.Spec.IPV4Subnet = &dpuservicev1.Subnet{
				Subnet:         "192.168.32.0/20",
				Gateway:        "192.168.32.1",
				PerNodeIPCount: 256,
			}
			Expect(testClient.Create(ctx, dpuServiceIPAMTwo)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAMTwo)

			By("Removing the DPUServiceIPAM resource")
			Expect(testClient.Delete(ctx, dpuServiceIPAMOne)).To(Succeed())

			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPoolList{}
				g.Expect(dpuClusterClient.List(ctx, got)).To(Succeed())
				g.Expect(got.Items).To(ContainElements(
					And(
						HaveField("ObjectMeta.Name", "resource-2"),
						HaveField("ObjectMeta.Namespace", testNS.Name),
					),
				))
				g.Expect(got.Items).ToNot(ContainElements(
					And(
						HaveField("ObjectMeta.Name", "resource-1"),
						HaveField("ObjectMeta.Namespace", testNS.Name),
					),
				))
			}).WithTimeout(60 * time.Second).Should(Succeed())
		})
		It("should reconcile NVIPAM CIDRPool in DPU cluster when ipv4Network is set", func() {
			By("Creating the DPUServiceIPAM resource")
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "pool-1"
			dpuServiceIPAM.Spec.Labels = map[string]string{
				"some-label": "someValue",
			}
			dpuServiceIPAM.Spec.Annotations = map[string]string{
				"some-annot": "someValue",
			}
			dpuServiceIPAM.Spec.IPV4Network = &dpuservicev1.Network{
				Network:      "192.168.0.0/20",
				GatewayIndex: ptr.To[int32](1),
				PrefixSize:   24,
				Exclusions:   []string{"192.168.0.1", "192.168.0.2"},
				ExcludeRanges: []dpuservicev1.IPRange{
					{StartIP: "192.168.0.30", EndIP: "192.168.0.40"},
				},
				Allocations: map[string]string{
					"node-1": "192.168.1.0/24",
					"node-2": "192.168.2.0/24",
				},
				DefaultGateway: true,
				Routes:         []dpuservicev1.Route{{Dst: "5.5.5.0/16"}},
			}
			dpuServiceIPAM.Spec.NodeSelector = &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{
						MatchExpressions: []corev1.NodeSelectorRequirement{
							{
								Key:      "some-key",
								Operator: corev1.NodeSelectorOpExists,
							},
						},
					},
				},
			}

			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			clusterKey := client.ObjectKeyFromObject(&dpuCluster)

			By("Verifying DPUClusterAllocations is committed to status")
			Eventually(func(g Gomega) {
				got := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), got)).To(Succeed())
				g.Expect(got.Status.DPUClusterAllocations).To(ConsistOf(dpuservicev1.DPUClusterAllocation{
					DPUCluster: clusterKey.String(),
					IPRanges: []dpuservicev1.IPRange{
						{StartIP: "192.168.0.0", EndIP: "192.168.15.255"},
					},
				}))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Verifying CIDRPool is created with correct spec and exclusions")
			Eventually(func(g Gomega) {
				got := &nvipamv1.CIDRPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, got)).To(Succeed())
				g.Expect(got.Labels).To(HaveKeyWithValue("dpu.nvidia.com/dpuserviceipam-name", "pool-1"))
				g.Expect(got.Labels).To(HaveKeyWithValue("dpu.nvidia.com/dpuserviceipam-namespace", testNS.Name))
				g.Expect(got.Labels).To(HaveKeyWithValue("some-label", "someValue"))
				g.Expect(got.Annotations).To(HaveKeyWithValue("some-annot", "someValue"))
				validateCIDRPool(g, got)
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Removing the DPUServiceIPAM resource")
			Expect(testClient.Delete(ctx, dpuServiceIPAM)).To(Succeed())

			Eventually(func(g Gomega) {
				got := &nvipamv1.CIDRPoolList{}
				g.Expect(dpuClusterClient.List(ctx, got)).To(Succeed())
				g.Expect(got.Items).To(BeEmpty())
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})
		It("should reconcile NVIPAM CIDRPool in DPU cluster with maximum name length", func() {
			name := utilrand.String(63)
			By("Creating the DPUServiceIPAM resource")
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = name
			dpuServiceIPAM.Spec.IPV4Network = &dpuservicev1.Network{
				Network:    "10.0.0.0/24",
				PrefixSize: 30,
			}
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			Eventually(func(g Gomega) {
				got := &nvipamv1.CIDRPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: name}, got)).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})
		It("should successfully detect update on the NVIPAM CIDRPool", func() {
			By("Create DPUServiceIPAM")
			dpuServiceIPAM := getIPV4NetworkDPUServiceIPAM(testNS.Name)
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			By("Verify NVIPAM IPPool is created")
			Eventually(func(g Gomega) {
				got := &nvipamv1.CIDRPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, got)).To(Succeed())
			}, timeout, interval).Should(Succeed())

			By("Verify CIDRPool")
			cidrPool := &nvipamv1.CIDRPool{}
			Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, cidrPool)).To(Succeed())
			Expect(cidrPool.Labels).To(HaveKeyWithValue("dpu.nvidia.com/dpuserviceipam-name", "pool-1"))
			Expect(cidrPool.Labels).To(HaveKeyWithValue("dpu.nvidia.com/dpuserviceipam-namespace", testNS.Name))

			By("Verify watcher is created")
			Eventually(func(g Gomega) {
				remoteClient, err := remoteCache.GetClient(client.ObjectKeyFromObject(&dpuCluster))
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(remoteClient).NotTo(BeNil())
			}, timeout, interval).Should(Succeed())

			By("Recreate DPUServiceIPAM")
			Expect(testutils.CleanupAndWait(ctx, testClient, dpuServiceIPAM)).To(Succeed())
			dpuServiceIPAM = getIPV4NetworkDPUServiceIPAM(testNS.Name)
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			By("Verify NVIPAM CIDRPool is created")
			cidrPool = &nvipamv1.CIDRPool{ObjectMeta: metav1.ObjectMeta{Name: "pool-1", Namespace: testNS.Name}}
			Eventually(func(g Gomega) {
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKeyFromObject(cidrPool), cidrPool)).NotTo(HaveOccurred())
				validateCIDRPool(g, cidrPool)
			}, timeout*30, interval).Should(Succeed())

			Eventually(func(g Gomega) {
				By("Update NVIPAM CIDRPool")
				gotCIDRPool := &nvipamv1.CIDRPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKeyFromObject(cidrPool), gotCIDRPool)).To(Succeed())
				gotCIDRPool.Spec.CIDR = "192.168.0.0/16"
				gotCIDRPool.SetManagedFields(nil)
				gotCIDRPool.SetGroupVersionKind(schema.GroupVersionKind{
					Group:   nvipamv1.GroupVersion.Group,
					Version: nvipamv1.GroupVersion.Version,
					Kind:    "CIDRPool",
				})
				g.Expect(dpuClusterClient.Patch(ctx, gotCIDRPool, client.Apply, client.ForceOwnership, client.FieldOwner("dpuserviceipam-controller"))).To(Succeed())

				By("Verify NVIPAM CIDRPool is reverted")
				g.Eventually(func(g Gomega) {
					gotCIDRPool := &nvipamv1.CIDRPool{ObjectMeta: metav1.ObjectMeta{Name: "pool-1", Namespace: testNS.Name}}
					g.Expect(dpuClusterClient.Get(ctx, client.ObjectKeyFromObject(gotCIDRPool), gotCIDRPool)).NotTo(HaveOccurred())
					validateCIDRPool(g, gotCIDRPool)
				}, timeout, interval).Should(Succeed())
			}, timeout, interval).MustPassRepeatedly(10).Should(Succeed())
		})
		It("should remove NVIPAM IPPool in DPU cluster when ipv4Subnet is updated to unset and ipv4Network is set", func() {
			By("Creating the DPUServiceIPAM resource")
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "pool-1"
			dpuServiceIPAM.Spec.IPV4Subnet = &dpuservicev1.Subnet{
				Subnet:         "192.168.0.0/20",
				Gateway:        "192.168.0.1",
				PerNodeIPCount: 256,
			}
			dpuServiceIPAM.SetManagedFields(nil)
			dpuServiceIPAM.SetGroupVersionKind(dpuservicev1.DPUServiceIPAMGroupVersionKind)
			// FieldOwner must be the same as the controller so that we can set a field to nil later
			Expect(testClient.Patch(ctx, dpuServiceIPAM, client.Apply, client.ForceOwnership, client.FieldOwner(dpuServiceIPAMControllerName))).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			Eventually(func(g Gomega) {
				gotCIDRPool := &nvipamv1.CIDRPool{}
				g.Expect(apierrors.IsNotFound(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, gotCIDRPool))).To(BeTrue())
				gotIPPool := &nvipamv1.IPPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, gotIPPool)).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Updating the spec to unset ipv4Subnet and set ipv4Network")
			Eventually(func(g Gomega) {
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), dpuServiceIPAM)).To(Succeed())
				dpuServiceIPAM.Spec.IPV4Subnet = nil
				dpuServiceIPAM.Spec.IPV4Network = &dpuservicev1.Network{
					Network:      "192.168.0.0/20",
					GatewayIndex: ptr.To[int32](1),
					PrefixSize:   24,
				}
				dpuServiceIPAM.SetManagedFields(nil)
				dpuServiceIPAM.SetGroupVersionKind(dpuservicev1.DPUServiceIPAMGroupVersionKind)
				// FieldOwner must be the same as the controller because we modify a field that the controller owns (see
				// defer in the main reconcile function)
				g.Expect(testClient.Patch(ctx, dpuServiceIPAM, client.Apply, client.FieldOwner(dpuServiceIPAMControllerName))).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			Eventually(func(g Gomega) {
				gotIPPool := &nvipamv1.IPPool{}
				g.Expect(apierrors.IsNotFound(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, gotIPPool))).To(BeTrue())
				gotCIDRPool := &nvipamv1.CIDRPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, gotCIDRPool)).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})
		It("should remove NVIPAM CIDRPool in DPU cluster when ipv4Network is updated to unset and ipv4Subnet is set", func() {
			By("Creating the DPUServiceIPAM resource")
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "pool-1"
			dpuServiceIPAM.Spec.IPV4Network = &dpuservicev1.Network{
				Network:      "192.168.0.0/20",
				GatewayIndex: ptr.To[int32](1),
				PrefixSize:   24,
			}

			dpuServiceIPAM.SetManagedFields(nil)
			dpuServiceIPAM.SetGroupVersionKind(dpuservicev1.DPUServiceIPAMGroupVersionKind)
			// FieldOwner must be the same as the controlller so that we can set a field to nil later
			Expect(testClient.Patch(ctx, dpuServiceIPAM, client.Apply, client.ForceOwnership, client.FieldOwner(dpuServiceIPAMControllerName))).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			Eventually(func(g Gomega) {
				gotIPPool := &nvipamv1.IPPool{}
				g.Expect(apierrors.IsNotFound(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, gotIPPool))).To(BeTrue())
				gotCIDRPool := &nvipamv1.CIDRPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, gotCIDRPool)).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Updating the spec to unset ipv4Network and set ipv4Subnet")
			Eventually(func(g Gomega) {
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), dpuServiceIPAM)).To(Succeed())
				dpuServiceIPAM.Spec.IPV4Network = nil
				dpuServiceIPAM.Spec.IPV4Subnet = &dpuservicev1.Subnet{
					Subnet:         "192.168.0.0/20",
					Gateway:        "192.168.0.1",
					PerNodeIPCount: 256,
				}

				dpuServiceIPAM.SetManagedFields(nil)
				dpuServiceIPAM.SetGroupVersionKind(dpuservicev1.DPUServiceIPAMGroupVersionKind)
				// FieldOwner must be the same as the controller because we modify a field that the controller owns (see
				// defer in the main reconcile function)
				g.Expect(testClient.Patch(ctx, dpuServiceIPAM, client.Apply, client.FieldOwner(dpuServiceIPAMControllerName))).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			Eventually(func(g Gomega) {
				gotCIDRPool := &nvipamv1.CIDRPool{}
				g.Expect(apierrors.IsNotFound(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, gotCIDRPool))).To(BeTrue())
				gotIPPool := &nvipamv1.IPPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, gotIPPool)).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})
		It("should reconcile NVIPAM IPPool in DPU cluster when ipv4Subnet is set and name override annotation is set", func() {
			By("Creating DPUServiceIPAM with ipv4Subnet and name override annotation")
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "pool-1"
			dpuServiceIPAM.Annotations = map[string]string{
				dpuservicev1.DPUServiceIPAMChildObjectNameOverrideAnnotationKey: "custom-pool-name",
			}
			dpuServiceIPAM.Spec.IPV4Subnet = &dpuservicev1.Subnet{
				Subnet:         "192.168.0.0/20",
				Gateway:        "192.168.0.1",
				PerNodeIPCount: 256,
			}
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			By("Verifying IPPool is created with the overridden name")
			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "custom-pool-name"}, got)).To(Succeed())
				g.Expect(got.Spec.Subnet).To(Equal("192.168.0.0/20"))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Verifying IPPool with default name does not exist")
			Consistently(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				err := dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, got)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}).WithTimeout(3 * time.Second).Should(Succeed())
		})
		It("should create new NVIPAM IPPool and remove leftover IPPool when name override annotation is set", func() {
			By("Creating DPUServiceIPAM with ipv4Subnet without name override annotation")
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "pool-1"
			dpuServiceIPAM.Spec.IPV4Subnet = &dpuservicev1.Subnet{
				Subnet:         "192.168.0.0/20",
				Gateway:        "192.168.0.1",
				PerNodeIPCount: 256,
			}
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			By("Verifying IPPool is created with default name")
			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, got)).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Updating DPUServiceIPAM to add name override annotation")
			Eventually(func(g Gomega) {
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), dpuServiceIPAM)).To(Succeed())
				if dpuServiceIPAM.Annotations == nil {
					dpuServiceIPAM.Annotations = make(map[string]string)
				}
				dpuServiceIPAM.Annotations[dpuservicev1.DPUServiceIPAMChildObjectNameOverrideAnnotationKey] = "new-pool-name"
				dpuServiceIPAM.SetManagedFields(nil)
				dpuServiceIPAM.SetGroupVersionKind(dpuservicev1.DPUServiceIPAMGroupVersionKind)
				g.Expect(testClient.Patch(ctx, dpuServiceIPAM, client.Apply, client.FieldOwner("test"))).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Verifying new IPPool is created with overridden name")
			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "new-pool-name"}, got)).To(Succeed())
				g.Expect(got.Spec.Subnet).To(Equal("192.168.0.0/20"))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Verifying old IPPool with default name is deleted")
			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				err := dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, got)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})
		It("should reconcile NVIPAM CIDRPool in DPU cluster when ipv4Network is set and name override annotation is set", func() {
			By("Creating DPUServiceIPAM with ipv4Network and name override annotation")
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "pool-1"
			dpuServiceIPAM.Annotations = map[string]string{
				dpuservicev1.DPUServiceIPAMChildObjectNameOverrideAnnotationKey: "custom-cidrpool-name",
			}
			dpuServiceIPAM.Spec.IPV4Network = &dpuservicev1.Network{
				Network:      "192.168.0.0/20",
				GatewayIndex: ptr.To[int32](1),
				PrefixSize:   24,
			}
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			By("Verifying CIDRPool is created with the overridden name")
			Eventually(func(g Gomega) {
				got := &nvipamv1.CIDRPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "custom-cidrpool-name"}, got)).To(Succeed())
				g.Expect(got.Spec.CIDR).To(Equal("192.168.0.0/20"))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Verifying CIDRPool with default name does not exist")
			Consistently(func(g Gomega) {
				got := &nvipamv1.CIDRPool{}
				err := dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, got)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}).WithTimeout(3 * time.Second).Should(Succeed())
		})
		It("should create new NVIPAM CIDRPool and remove leftover CIDRPool when name override annotation is set", func() {
			By("Creating DPUServiceIPAM with ipv4Network without name override annotation")
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "pool-1"
			dpuServiceIPAM.Spec.IPV4Network = &dpuservicev1.Network{
				Network:      "192.168.0.0/20",
				GatewayIndex: ptr.To[int32](1),
				PrefixSize:   24,
			}
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			By("Verifying CIDRPool is created with default name")
			Eventually(func(g Gomega) {
				got := &nvipamv1.CIDRPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, got)).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Updating DPUServiceIPAM to add name override annotation")
			Eventually(func(g Gomega) {
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), dpuServiceIPAM)).To(Succeed())
				if dpuServiceIPAM.Annotations == nil {
					dpuServiceIPAM.Annotations = make(map[string]string)
				}
				dpuServiceIPAM.Annotations[dpuservicev1.DPUServiceIPAMChildObjectNameOverrideAnnotationKey] = "new-cidrpool-name"
				dpuServiceIPAM.SetManagedFields(nil)
				dpuServiceIPAM.SetGroupVersionKind(dpuservicev1.DPUServiceIPAMGroupVersionKind)
				g.Expect(testClient.Patch(ctx, dpuServiceIPAM, client.Apply, client.FieldOwner("test"))).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Verifying new CIDRPool is created with overridden name")
			Eventually(func(g Gomega) {
				got := &nvipamv1.CIDRPool{}
				g.Expect(dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "new-cidrpool-name"}, got)).To(Succeed())
				g.Expect(got.Spec.CIDR).To(Equal("192.168.0.0/20"))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Verifying old CIDRPool with default name is deleted")
			Eventually(func(g Gomega) {
				got := &nvipamv1.CIDRPool{}
				err := dpuClusterClient.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, got)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})
	})
	Context("When checking the behavior on multiple DPU clusters", func() {
		var (
			testNS            *corev1.Namespace
			dpuCluster1       provisioningv1.DPUCluster
			dpuCluster2       provisioningv1.DPUCluster
			dpuCluster1Client client.Client
			dpuCluster2Client client.Client
		)
		BeforeEach(func() {
			By("Creating the namespaces")
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNS)

			By("Adding static test cluster 1 with label dpucluster=cluster1 using testEnv1")
			dpuCluster1 = testutils.GetTestStaticDPUCluster(testNS.Name, "cluster1")
			dpuCluster1.Labels = map[string]string{"dpucluster": "cluster1"}
			kamajiSecret1, err := testutils.GetFakeKamajiClusterSecretFromEnvtest(dpuCluster1, cfg1)
			Expect(err).NotTo(HaveOccurred())
			Expect(testClient.Create(ctx, kamajiSecret1)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, kamajiSecret1)

			Expect(testClient.Create(ctx, &dpuCluster1)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, &dpuCluster1)
			patcher1 := patch.NewSerialPatcher(&dpuCluster1, testClient)

			// mark the cluster as ready so that the remoteCache treats it as ready
			dpuCluster1.Status.Phase = provisioningv1.PhaseReady
			Expect(patcher1.Patch(ctx, &dpuCluster1, patch.WithFieldOwner("test"))).To(Succeed())

			dpuCluster1Client, err = dpucluster.NewConfig(testClient, &dpuCluster1).Client(ctx)
			Expect(err).ToNot(HaveOccurred())

			By("Adding static test cluster 2 with label dpucluster=cluster2 using testEnv2")
			dpuCluster2 = testutils.GetTestStaticDPUCluster(testNS.Name, "cluster2")
			dpuCluster2.Labels = map[string]string{"dpucluster": "cluster2"}
			kamajiSecret2, err := testutils.GetFakeKamajiClusterSecretFromEnvtest(dpuCluster2, cfg2)
			Expect(err).NotTo(HaveOccurred())
			Expect(testClient.Create(ctx, kamajiSecret2)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, kamajiSecret2)

			Expect(testClient.Create(ctx, &dpuCluster2)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, &dpuCluster2)
			patcher2 := patch.NewSerialPatcher(&dpuCluster2, testClient)

			// mark the cluster as ready so that the remoteCache treats it as ready
			dpuCluster2.Status.Phase = provisioningv1.PhaseReady
			Expect(patcher2.Patch(ctx, &dpuCluster2, patch.WithFieldOwner("test"))).To(Succeed())

			dpuCluster2Client, err = dpucluster.NewConfig(testClient, &dpuCluster2).Client(ctx)
			Expect(err).ToNot(HaveOccurred())
		})
		It("should report an error when targeting multiple DPU Clusters without per-cluster allocation configured", func() {
			By("Creating DPUServiceIPAM without DPUClusterSelector and without BlocksPerDPUCluster")
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "no-selector-pool"
			dpuServiceIPAM.Spec.IPV4Subnet = &dpuservicev1.Subnet{
				Subnet:         "10.0.0.0/20",
				Gateway:        "10.0.0.1",
				PerNodeIPCount: 256,
			}
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			By("Verifying DPUServiceIPAM reports an error condition")
			Eventually(func(g Gomega) {
				got := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), got)).To(Succeed())
				g.Expect(got.Status.Conditions).To(ContainElement(
					And(
						HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReconciled)),
						HaveField("Status", metav1.ConditionFalse),
						HaveField("Message", ContainSubstring("blocksPerDPUCluster or subnetsPerDPUCluster must be set")),
					),
				))
			}).WithTimeout(10 * time.Second).Should(Succeed())
		})

		It("should reconcile IPPool resources in all DPU Clusters when DPUClusterSelector is not set", func() {
			By("Creating DPUServiceIPAM without DPUClusterSelector and with BlocksPerDPUCluster set")
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "no-selector-pool"
			dpuServiceIPAM.Spec.IPV4Subnet = &dpuservicev1.Subnet{
				Subnet:              "10.0.0.0/20",
				Gateway:             "10.0.0.1",
				PerNodeIPCount:      256,
				BlocksPerDPUCluster: ptr.To[int32](1),
			}
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			cluster1Key := client.ObjectKeyFromObject(&dpuCluster1)
			cluster2Key := client.ObjectKeyFromObject(&dpuCluster2)

			By("Verifying DPUClusterAllocations is committed to status for both clusters")
			Eventually(func(g Gomega) {
				got := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), got)).To(Succeed())
				g.Expect(got.Status.DPUClusterAllocations).To(ConsistOf(
					dpuservicev1.DPUClusterAllocation{
						DPUCluster: cluster1Key.String(),
						IPRanges:   []dpuservicev1.IPRange{{StartIP: "10.0.0.1", EndIP: "10.0.1.0"}},
					},
					dpuservicev1.DPUClusterAllocation{
						DPUCluster: cluster2Key.String(),
						IPRanges:   []dpuservicev1.IPRange{{StartIP: "10.0.1.1", EndIP: "10.0.2.0"}},
					},
				))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Verifying IPPool is created in cluster1 with correct subnet and exclusions")
			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				g.Expect(dpuCluster1Client.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "no-selector-pool"}, got)).To(Succeed())
				g.Expect(got.Spec.Subnet).To(Equal("10.0.0.0/20"))
				g.Expect(got.Spec.Exclusions).To(Equal([]nvipamv1.ExcludeRange{
					{StartIP: "10.0.0.0", EndIP: "10.0.0.0"},
					{StartIP: "10.0.1.1", EndIP: "10.0.15.255"},
				}))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Verifying IPPool is created in cluster2 with correct subnet and exclusions")
			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				g.Expect(dpuCluster2Client.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "no-selector-pool"}, got)).To(Succeed())
				g.Expect(got.Spec.Subnet).To(Equal("10.0.0.0/20"))
				g.Expect(got.Spec.Exclusions).To(Equal([]nvipamv1.ExcludeRange{
					{StartIP: "10.0.0.0", EndIP: "10.0.1.0"},
					{StartIP: "10.0.2.1", EndIP: "10.0.15.255"},
				}))
			}).WithTimeout(30 * time.Second).Should(Succeed())
		})

		It("should reconcile CIDRPool resources in all DPU Clusters when DPUClusterSelector is not set", func() {
			By("Creating DPUServiceIPAM without DPUClusterSelector and with SubnetsPerDPUCluster set")
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "no-selector-cidrpool"
			dpuServiceIPAM.Spec.IPV4Network = &dpuservicev1.Network{
				Network:              "10.1.0.0/20",
				PrefixSize:           24,
				SubnetsPerDPUCluster: ptr.To[int32](1),
			}
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			cluster1Key := client.ObjectKeyFromObject(&dpuCluster1)
			cluster2Key := client.ObjectKeyFromObject(&dpuCluster2)

			By("Verifying DPUClusterAllocations is committed to status for both clusters")
			Eventually(func(g Gomega) {
				got := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), got)).To(Succeed())
				g.Expect(got.Status.DPUClusterAllocations).To(ConsistOf(
					dpuservicev1.DPUClusterAllocation{
						DPUCluster: cluster1Key.String(),
						IPRanges:   []dpuservicev1.IPRange{{StartIP: "10.1.0.0", EndIP: "10.1.0.255"}},
					},
					dpuservicev1.DPUClusterAllocation{
						DPUCluster: cluster2Key.String(),
						IPRanges:   []dpuservicev1.IPRange{{StartIP: "10.1.1.0", EndIP: "10.1.1.255"}},
					},
				))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Verifying CIDRPool is created in cluster1 with correct CIDR and exclusions")
			Eventually(func(g Gomega) {
				got := &nvipamv1.CIDRPool{}
				g.Expect(dpuCluster1Client.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "no-selector-cidrpool"}, got)).To(Succeed())
				g.Expect(got.Spec.CIDR).To(Equal("10.1.0.0/20"))
				g.Expect(got.Spec.Exclusions).To(Equal([]nvipamv1.ExcludeRange{
					{StartIP: "10.1.1.0", EndIP: "10.1.15.255"},
				}))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Verifying CIDRPool is created in cluster2 with correct CIDR and exclusions")
			Eventually(func(g Gomega) {
				got := &nvipamv1.CIDRPool{}
				g.Expect(dpuCluster2Client.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "no-selector-cidrpool"}, got)).To(Succeed())
				g.Expect(got.Spec.CIDR).To(Equal("10.1.0.0/20"))
				g.Expect(got.Spec.Exclusions).To(Equal([]nvipamv1.ExcludeRange{
					{StartIP: "10.1.0.0", EndIP: "10.1.0.255"},
					{StartIP: "10.1.2.0", EndIP: "10.1.15.255"},
				}))
			}).WithTimeout(30 * time.Second).Should(Succeed())
		})

		It("should reconcile resources in all matching DPU Clusters", func() {
			By("Creating DPUServiceIPAM with DPUClusterSelector matching dpucluster=cluster1")
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "multi-cluster-pool"
			dpuServiceIPAM.Spec.DPUClusterSelector = &metav1.LabelSelector{
				MatchLabels: map[string]string{"dpucluster": "cluster1"},
			}
			dpuServiceIPAM.Spec.IPV4Subnet = &dpuservicev1.Subnet{
				Subnet:              "192.168.0.0/20",
				Gateway:             "192.168.0.1",
				PerNodeIPCount:      256,
				BlocksPerDPUCluster: ptr.To[int32](1),
			}
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			cluster1Key := client.ObjectKeyFromObject(&dpuCluster1)

			By("Verifying DPUClusterAllocations is committed to status for cluster1")
			Eventually(func(g Gomega) {
				got := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), got)).To(Succeed())
				g.Expect(got.Status.DPUClusterAllocations).To(ConsistOf(dpuservicev1.DPUClusterAllocation{
					DPUCluster: cluster1Key.String(),
					IPRanges: []dpuservicev1.IPRange{
						{StartIP: "192.168.0.1", EndIP: "192.168.1.0"},
					},
				}))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Verifying IPPool is created in cluster1 with correct subnet and exclusions")
			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				g.Expect(dpuCluster1Client.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "multi-cluster-pool"}, got)).To(Succeed())
				g.Expect(got.Spec.Subnet).To(Equal("192.168.0.0/20"))
				g.Expect(got.Spec.Exclusions).To(Equal([]nvipamv1.ExcludeRange{
					{StartIP: "192.168.0.0", EndIP: "192.168.0.0"},
					{StartIP: "192.168.1.1", EndIP: "192.168.15.255"},
				}))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Verifying IPPool is NOT created in cluster2")
			Consistently(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				err := dpuCluster2Client.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "multi-cluster-pool"}, got)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}).WithTimeout(5 * time.Second).Should(Succeed())
		})

		It("should remove resources from non matching DPU Clusters", func() {
			By("Creating DPUServiceIPAM without DPUClusterSelector (matches all clusters)")
			dpuServiceIPAM := getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "all-clusters-pool"
			dpuServiceIPAM.Spec.IPV4Subnet = &dpuservicev1.Subnet{
				Subnet:              "192.168.0.0/20",
				Gateway:             "192.168.0.1",
				PerNodeIPCount:      256,
				BlocksPerDPUCluster: ptr.To[int32](1),
			}
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

			cluster1Key := client.ObjectKeyFromObject(&dpuCluster1)
			cluster2Key := client.ObjectKeyFromObject(&dpuCluster2)

			By("Verifying DPUClusterAllocations is committed to status for both clusters")
			Eventually(func(g Gomega) {
				got := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), got)).To(Succeed())
				g.Expect(got.Status.DPUClusterAllocations).To(ConsistOf(
					dpuservicev1.DPUClusterAllocation{
						DPUCluster: cluster1Key.String(),
						IPRanges:   []dpuservicev1.IPRange{{StartIP: "192.168.0.1", EndIP: "192.168.1.0"}},
					},
					dpuservicev1.DPUClusterAllocation{
						DPUCluster: cluster2Key.String(),
						IPRanges:   []dpuservicev1.IPRange{{StartIP: "192.168.1.1", EndIP: "192.168.2.0"}},
					},
				))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Verifying IPPool is created in cluster1 with correct exclusions")
			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				g.Expect(dpuCluster1Client.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "all-clusters-pool"}, got)).To(Succeed())
				g.Expect(got.Spec.Subnet).To(Equal("192.168.0.0/20"))
				g.Expect(got.Spec.Exclusions).To(Equal([]nvipamv1.ExcludeRange{
					{StartIP: "192.168.0.0", EndIP: "192.168.0.0"},
					{StartIP: "192.168.1.1", EndIP: "192.168.15.255"},
				}))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Verifying IPPool is created in cluster2 with correct exclusions")
			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				g.Expect(dpuCluster2Client.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "all-clusters-pool"}, got)).To(Succeed())
				g.Expect(got.Spec.Subnet).To(Equal("192.168.0.0/20"))
				g.Expect(got.Spec.Exclusions).To(Equal([]nvipamv1.ExcludeRange{
					{StartIP: "192.168.0.0", EndIP: "192.168.1.0"},
					{StartIP: "192.168.2.1", EndIP: "192.168.15.255"},
				}))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Updating DPUServiceIPAM to only match dpucluster=cluster1")
			Eventually(func(g Gomega) {
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), dpuServiceIPAM)).To(Succeed())
				dpuServiceIPAM.Spec.DPUClusterSelector = &metav1.LabelSelector{
					MatchLabels: map[string]string{"dpucluster": "cluster1"},
				}
				dpuServiceIPAM.SetManagedFields(nil)
				dpuServiceIPAM.SetGroupVersionKind(dpuservicev1.DPUServiceIPAMGroupVersionKind)
				g.Expect(testClient.Patch(ctx, dpuServiceIPAM, client.Apply, client.FieldOwner("test"))).To(Succeed())
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("Verifying DPUClusterAllocations only contains cluster1 after selector update")
			Eventually(func(g Gomega) {
				got := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), got)).To(Succeed())
				g.Expect(got.Status.DPUClusterAllocations).To(HaveLen(1))
				g.Expect(got.Status.DPUClusterAllocations).To(ConsistOf(dpuservicev1.DPUClusterAllocation{
					DPUCluster: cluster1Key.String(),
					IPRanges: []dpuservicev1.IPRange{
						{StartIP: "192.168.0.1", EndIP: "192.168.1.0"},
					},
				}))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Verifying IPPool is still in cluster1 with correct exclusions")
			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				g.Expect(dpuCluster1Client.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "all-clusters-pool"}, got)).To(Succeed())
				g.Expect(got.Spec.Exclusions).To(Equal([]nvipamv1.ExcludeRange{
					{StartIP: "192.168.0.0", EndIP: "192.168.0.0"},
					{StartIP: "192.168.1.1", EndIP: "192.168.15.255"},
				}))
			}).WithTimeout(30 * time.Second).Should(Succeed())

			By("Verifying IPPool is removed from cluster2")
			Eventually(func(g Gomega) {
				got := &nvipamv1.IPPool{}
				err := dpuCluster2Client.Get(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "all-clusters-pool"}, got)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}).WithTimeout(30 * time.Second).Should(Succeed())
		})
	})
	Context("When unit testing individual functions", func() {
		Context("calculateDPUServiceObjectStateBasedOnStatus", func() {
			It("returns false and does not update status when allocations are unchanged", func() {
				ipam := &dpuservicev1.DPUServiceIPAM{
					Spec: dpuservicev1.DPUServiceIPAMSpec{IPV4Subnet: &dpuservicev1.Subnet{
						Subnet:              "10.0.0.0/24",
						PerNodeIPCount:      10,
						Gateway:             "10.0.0.1",
						BlocksPerDPUCluster: ptr.To[int32](3),
					}},
					Status: dpuservicev1.DPUServiceIPAMStatus{
						DPUClusterAllocations: []dpuservicev1.DPUClusterAllocation{
							{DPUCluster: "ns/c1", IPRanges: []dpuservicev1.IPRange{{StartIP: "10.0.0.1", EndIP: "10.0.0.30"}}},
						},
					},
				}
				rc := &dpuServiceIPAMReconcilerWithPerReconcileState{DPUServiceIPAMReconciler: &DPUServiceIPAMReconciler{}}
				changed, err := rc.calculateDPUServiceObjectStateBasedOnStatus(
					[]*dpucluster.Config{
						{Cluster: &provisioningv1.DPUCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "c1"}}},
					}, ipam)
				Expect(err).NotTo(HaveOccurred())
				Expect(changed).To(BeFalse())
			})
			It("returns true and updates status for a new single-cluster IPPool allocation", func() {
				ipam := &dpuservicev1.DPUServiceIPAM{
					Spec: dpuservicev1.DPUServiceIPAMSpec{IPV4Subnet: &dpuservicev1.Subnet{
						Subnet:              "10.0.0.0/24",
						PerNodeIPCount:      10,
						Gateway:             "10.0.0.1",
						BlocksPerDPUCluster: ptr.To[int32](3),
					}},
				}
				rc := &dpuServiceIPAMReconcilerWithPerReconcileState{DPUServiceIPAMReconciler: &DPUServiceIPAMReconciler{}}
				changed, err := rc.calculateDPUServiceObjectStateBasedOnStatus(
					[]*dpucluster.Config{
						{Cluster: &provisioningv1.DPUCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "c1"}}},
					}, ipam)
				Expect(err).NotTo(HaveOccurred())
				Expect(changed).To(BeTrue())
				Expect(ipam.Status.DPUClusterAllocations).To(ConsistOf(
					dpuservicev1.DPUClusterAllocation{
						DPUCluster: "ns/c1",
						IPRanges:   []dpuservicev1.IPRange{{StartIP: "10.0.0.1", EndIP: "10.0.0.30"}},
					},
				))
			})
		})
	})
	Context("When checking the status transitions", func() {
		var (
			testNS           *corev1.Namespace
			dpuServiceIPAM   *dpuservicev1.DPUServiceIPAM
			dpuCluster       provisioningv1.DPUCluster
			kamajiSecret     *corev1.Secret
			dpuClusterClient client.Client
			i                *informer.TestInformer
		)

		BeforeEach(func() {
			By("Creating the namespaces")
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNS)

			By("Adding static test cluster")
			dpuCluster = testutils.GetTestStaticDPUCluster(testNS.Name, "envtest")
			var err error
			kamajiSecret, err = testutils.GetFakeKamajiClusterSecretFromEnvtest(dpuCluster, cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(testClient.Create(ctx, kamajiSecret)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, kamajiSecret)

			Expect(testClient.Create(ctx, &dpuCluster)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, &dpuCluster)
			dpuClusterClient, err = dpucluster.NewConfig(testClient, &dpuCluster).Client(ctx)
			Expect(err).ToNot(HaveOccurred())

			By("Creating the informer infrastructure for DPUServiceIPAM")
			i = informer.NewInformer(cfg, dpuservicev1.DPUServiceIPAMGroupVersionKind, testNS.Name, "dpuserviceipams")
			DeferCleanup(i.Cleanup)
			go i.Run()
			Eventually(i.HasSynced).WithTimeout(5 * time.Second).WithPolling(100 * time.Millisecond).Should(BeTrue())

			By("Creating a DPUServiceIPAM")
			dpuServiceIPAM = getMinimalDPUServiceIPAM(testNS.Name)
			dpuServiceIPAM.Name = "pool-1"
			dpuServiceIPAM.Spec.IPV4Subnet = &dpuservicev1.Subnet{
				Subnet:         "192.168.0.0/20",
				Gateway:        "192.168.0.1",
				PerNodeIPCount: 256,
			}
			Expect(testClient.Create(ctx, dpuServiceIPAM)).To(Succeed())
			DeferCleanup(testutils.CleanupAndWait, ctx, testClient, dpuServiceIPAM)

		})
		It("DPUServiceIPAM has all the conditions with Pending Reason at start of the reconciliation loop", func() {
			Eventually(func(g Gomega) []metav1.Condition {
				ev := &informer.Event{}
				g.Eventually(i.UpdateEvents).Should(Receive(ev))
				oldObj := &dpuservicev1.DPUServiceIPAM{}
				newObj := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Scheme().Convert(ev.OldObj, oldObj, nil)).ToNot(HaveOccurred())
				g.Expect(testClient.Scheme().Convert(ev.NewObj, newObj, nil)).ToNot(HaveOccurred())

				g.Expect(oldObj.Status.Conditions).To(BeEmpty())
				g.Expect(newObj.Status.Conditions).ToNot(BeEmpty())
				return newObj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ConsistOf(
				And(
					HaveField("Type", string(conditions.TypeReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReconciled)),
					HaveField("Status", metav1.ConditionUnknown),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				// We have success here because there is no object in the cluster to watch on
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
			))
		})
		It("DPUServiceIPAM has condition DPUIPAMObjectReconciled with Success Reason at end of successful reconciliation loop but DPUIPAMObjectReady with Pending reason on underlying object not ready", func() {
			Eventually(func(g Gomega) []metav1.Condition {
				ev := &informer.Event{}
				g.Eventually(i.UpdateEvents).Should(Receive(ev))
				oldObj := &dpuservicev1.DPUServiceIPAM{}
				newObj := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Scheme().Convert(ev.OldObj, oldObj, nil)).ToNot(HaveOccurred())
				g.Expect(testClient.Scheme().Convert(ev.NewObj, newObj, nil)).ToNot(HaveOccurred())

				g.Expect(oldObj.Status.Conditions).To(ContainElement(
					And(
						HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReconciled)),
						HaveField("Status", metav1.ConditionFalse),
						HaveField("Reason", string(conditions.ReasonPending)),
						HaveField("Message", "Committing state before modifying underlying resources"),
					),
				))
				return newObj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ConsistOf(
				And(
					HaveField("Type", string(conditions.TypeReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReconciled)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
			))
		})
		It("DPUServiceIPAM has all conditions with Success Reason at end of successful reconciliation loop and underlying object ready", func() {
			By("Patching the status of the underlying object to indicate success")
			gotIPPool := &nvipamv1.IPPool{}
			Eventually(dpuClusterClient.Get).WithArguments(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, gotIPPool).Should(Succeed())
			gotIPPool.Status.Allocations = []nvipamv1.Allocation{
				{
					NodeName: "bla",
					StartIP:  "10.0.0.1",
					EndIP:    "10.0.0.2",
				},
			}
			gotIPPool.SetGroupVersionKind(nvipamv1.GroupVersion.WithKind(nvipamv1.IPPoolKind))
			gotIPPool.SetManagedFields(nil)
			Expect(testClient.Status().Patch(ctx, gotIPPool, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())

			By("Checking the conditions")
			Eventually(func(g Gomega) []metav1.Condition {
				ev := &informer.Event{}
				g.Eventually(i.UpdateEvents).Should(Receive(ev))
				oldObj := &dpuservicev1.DPUServiceIPAM{}
				newObj := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Scheme().Convert(ev.OldObj, oldObj, nil)).ToNot(HaveOccurred())
				g.Expect(testClient.Scheme().Convert(ev.NewObj, newObj, nil)).ToNot(HaveOccurred())
				return newObj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ConsistOf(
				And(
					HaveField("Type", string(conditions.TypeReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReconciled)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReady)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
			))
		})
		It("DPUServiceIPAM has ConditionDPUIPAMObjectReconciled that moves to Pending while committing DPUClusterAllocations, then to True in the next reconciliation", func() {
			By("Waiting for the status commit phase: DPUClusterAllocations first populated with ConditionDPUIPAMObjectReconciled=Pending")
			Eventually(func(g Gomega) []metav1.Condition {
				ev := &informer.Event{}
				g.Eventually(i.UpdateEvents).Should(Receive(ev))
				oldObj := &dpuservicev1.DPUServiceIPAM{}
				newObj := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Scheme().Convert(ev.OldObj, oldObj, nil)).ToNot(HaveOccurred())
				g.Expect(testClient.Scheme().Convert(ev.NewObj, newObj, nil)).ToNot(HaveOccurred())

				// Filter for the specific event where allocations are committed for the first time.
				g.Expect(oldObj.Status.DPUClusterAllocations).To(BeEmpty())
				g.Expect(newObj.Status.DPUClusterAllocations).ToNot(BeEmpty())
				return newObj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ContainElement(
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReconciled)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
			))

			By("Waiting for ConditionDPUIPAMObjectReconciled to move to True in the next reconciliation")
			Eventually(func(g Gomega) []metav1.Condition {
				ev := &informer.Event{}
				g.Eventually(i.UpdateEvents).Should(Receive(ev))
				oldObj := &dpuservicev1.DPUServiceIPAM{}
				newObj := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Scheme().Convert(ev.OldObj, oldObj, nil)).ToNot(HaveOccurred())
				g.Expect(testClient.Scheme().Convert(ev.NewObj, newObj, nil)).ToNot(HaveOccurred())

				g.Expect(oldObj.Status.Conditions).To(ContainElement(
					And(
						HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReconciled)),
						HaveField("Status", metav1.ConditionFalse),
						HaveField("Reason", string(conditions.ReasonPending)),
					),
				))
				return newObj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ContainElement(
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReconciled)),
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				),
			))
		})

		It("DPUServiceIPAM has condition DPUIPAMObjectReconciled with Error Reason at the end of first reconciliation loop that failed", func() {
			By("Setting the DPUCluster to an invalid state")
			Expect(testClient.Delete(ctx, kamajiSecret)).To(Succeed())

			DeferCleanup(func() {
				By("Reverting the DPUCluster to ready to ensure DPUServiceIPAM deletion can be done")
				kamajiSecret.ResourceVersion = ""
				Expect(testClient.Create(ctx, kamajiSecret)).To(Succeed())
			})

			By("Checking condition")
			Eventually(func(g Gomega) []metav1.Condition {
				ev := &informer.Event{}
				g.Eventually(i.UpdateEvents).Should(Receive(ev))
				oldObj := &dpuservicev1.DPUServiceIPAM{}
				newObj := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Scheme().Convert(ev.OldObj, oldObj, nil)).ToNot(HaveOccurred())
				g.Expect(testClient.Scheme().Convert(ev.NewObj, newObj, nil)).ToNot(HaveOccurred())

				g.Expect(oldObj.Status.Conditions).To(ContainElement(
					And(
						HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReconciled)),
						HaveField("Status", metav1.ConditionFalse),
						HaveField("Reason", string(conditions.ReasonPending)),
						HaveField("Message", "Committing state before modifying underlying resources"),
					),
				))
				return newObj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ConsistOf(
				And(
					HaveField("Type", string(conditions.TypeReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReconciled)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonError)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
			))
		})
		It("DPUServiceIPAM has condition Deleting with ObjectsExistInDPUClusters Reason when there are still objects in the DPUCluster", func() {
			By("Ensuring that the DPUServiceIPAM has been reconciled successfully")
			Eventually(func(g Gomega) []metav1.Condition {
				got := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceIPAM), got)).To(Succeed())
				return got.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ContainElement(
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReconciled)),
					HaveField("Status", metav1.ConditionTrue),
				),
			))

			By("Adding finalizer to the underlying object")
			gotIPPool := &nvipamv1.IPPool{}
			Eventually(dpuClusterClient.Get).WithArguments(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, gotIPPool).Should(Succeed())
			gotIPPool.SetFinalizers([]string{"test.dpu.nvidia.com/test"})
			gotIPPool.SetGroupVersionKind(nvipamv1.GroupVersion.WithKind(nvipamv1.IPPoolKind))
			gotIPPool.SetManagedFields(nil)
			Expect(testClient.Patch(ctx, gotIPPool, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())

			By("Deleting the DPUServiceIPAM")
			Expect(testClient.Delete(ctx, dpuServiceIPAM)).To(Succeed())

			By("Checking the deleted condition is added")
			Eventually(func(g Gomega) []metav1.Condition {
				ev := &informer.Event{}
				g.Eventually(i.UpdateEvents).Should(Receive(ev))
				oldObj := &dpuservicev1.DPUServiceIPAM{}
				newObj := &dpuservicev1.DPUServiceIPAM{}
				g.Expect(testClient.Scheme().Convert(ev.OldObj, oldObj, nil)).ToNot(HaveOccurred())
				g.Expect(testClient.Scheme().Convert(ev.NewObj, newObj, nil)).ToNot(HaveOccurred())

				g.Expect(oldObj.Status.Conditions).To(ContainElement(
					And(
						HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReconciled)),
					),
				))
				return newObj.Status.Conditions
			}).WithTimeout(10 * time.Second).Should(ConsistOf(
				And(
					HaveField("Type", string(conditions.TypeReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonAwaitingDeletion)),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReconciled)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonAwaitingDeletion)),
					HaveField("Message", ContainSubstring("1")),
				),
				And(
					HaveField("Type", string(dpuservicev1.ConditionDPUIPAMObjectReady)),
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				),
			))

			By("Removing finalizer from the underlying object to ensure deletion")
			gotIPPool = &nvipamv1.IPPool{}
			Eventually(dpuClusterClient.Get).WithArguments(ctx, client.ObjectKey{Namespace: testNS.Name, Name: "pool-1"}, gotIPPool).Should(Succeed())
			gotIPPool.SetFinalizers([]string{})
			gotIPPool.SetGroupVersionKind(nvipamv1.GroupVersion.WithKind(nvipamv1.IPPoolKind))
			gotIPPool.SetManagedFields(nil)
			Expect(testClient.Patch(ctx, gotIPPool, client.Apply, client.ForceOwnership, client.FieldOwner("test"))).To(Succeed())

			// Trigger reconcile to avoid waiting the duration we have specified when objects are not yet deleted in the
			// underlying cluster.
			// TODO: consider if there's ways to speed up this reconcile.
			Eventually(func(g Gomega) {
				g.Expect(testutils.ForceObjectReconcileWithAnnotation(ctx, testClient, dpuServiceIPAM)).To(Succeed())
			}).Should(Succeed())
		})
	})
})

func getIPV4SubnetDPUServiceIPAM(namespace string) *dpuservicev1.DPUServiceIPAM {
	dpuServiceIPAM := getMinimalDPUServiceIPAM(namespace)
	dpuServiceIPAM.Name = "pool-1"
	dpuServiceIPAM.Spec.Labels = map[string]string{
		"some-label": "someValue",
	}
	dpuServiceIPAM.Spec.Annotations = map[string]string{
		"some-annot": "someValue",
	}
	dpuServiceIPAM.Spec.IPV4Subnet = &dpuservicev1.Subnet{
		Subnet:  "192.168.0.0/20",
		Gateway: "192.168.0.1",
		ExcludeRanges: []dpuservicev1.IPRange{
			{StartIP: "192.168.0.30", EndIP: "192.168.0.40"},
		},
		PerNodeIPCount: 256,
		DefaultGateway: true,
		Routes:         []dpuservicev1.Route{{Dst: "5.5.5.0/16"}},
	}
	dpuServiceIPAM.Spec.NodeSelector = &corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{
			{
				MatchExpressions: []corev1.NodeSelectorRequirement{
					{
						Key:      "some-key",
						Operator: corev1.NodeSelectorOpExists,
					},
				},
			},
		},
	}
	return dpuServiceIPAM
}

func validateIPPool(g Gomega, ipPool *nvipamv1.IPPool) {
	g.Expect(ipPool.Spec.Subnet).To(Equal("192.168.0.0/20"))
	g.Expect(ipPool.Spec.PerNodeBlockSize).To(Equal(256))
	g.Expect(ipPool.Spec.Gateway).To(Equal("192.168.0.1"))
	g.Expect(ipPool.Spec.DefaultGateway).To(BeTrue())
	g.Expect(ipPool.Spec.Routes).To(ConsistOf([]nvipamv1.Route{
		{Dst: "5.5.5.0/16"},
	}))
	g.Expect(ipPool.Spec.Exclusions).To(ConsistOf([]nvipamv1.ExcludeRange{
		{StartIP: "192.168.0.0", EndIP: "192.168.0.0"},
		{StartIP: "192.168.0.30", EndIP: "192.168.0.40"},
		{StartIP: "192.168.15.1", EndIP: "192.168.15.255"},
	}))
	g.Expect(ipPool.Spec.NodeSelector).To(BeComparableTo(&corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{
			{
				MatchExpressions: []corev1.NodeSelectorRequirement{
					{
						Key:      "some-key",
						Operator: corev1.NodeSelectorOpExists,
					},
				},
			},
		},
	}))
}

func getIPV4NetworkDPUServiceIPAM(namespace string) *dpuservicev1.DPUServiceIPAM {
	dpuServiceIPAM := getMinimalDPUServiceIPAM(namespace)
	dpuServiceIPAM.Name = "pool-1"
	dpuServiceIPAM.Spec.Labels = map[string]string{
		"some-label": "someValue",
	}
	dpuServiceIPAM.Spec.Annotations = map[string]string{
		"some-annot": "someValue",
	}
	dpuServiceIPAM.Spec.IPV4Network = &dpuservicev1.Network{
		Network:      "192.168.0.0/20",
		GatewayIndex: ptr.To[int32](1),
		PrefixSize:   24,
		Exclusions:   []string{"192.168.0.1", "192.168.0.2"},
		ExcludeRanges: []dpuservicev1.IPRange{
			{StartIP: "192.168.0.30", EndIP: "192.168.0.40"},
		},
		Allocations: map[string]string{
			"node-1": "192.168.1.0/24",
			"node-2": "192.168.2.0/24",
		},
		DefaultGateway: true,
		Routes:         []dpuservicev1.Route{{Dst: "5.5.5.0/16"}},
	}
	dpuServiceIPAM.Spec.NodeSelector = &corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{
			{
				MatchExpressions: []corev1.NodeSelectorRequirement{
					{
						Key:      "some-key",
						Operator: corev1.NodeSelectorOpExists,
					},
				},
			},
		},
	}
	return dpuServiceIPAM
}

func validateCIDRPool(g Gomega, cidrPool *nvipamv1.CIDRPool) {
	g.Expect(cidrPool.Spec.CIDR).To(Equal("192.168.0.0/20"))
	g.Expect(cidrPool.Spec.PerNodeNetworkPrefix).To(Equal(int32(24)))
	g.Expect(cidrPool.Spec.GatewayIndex).To(Equal(ptr.To[int32](1)))
	g.Expect(cidrPool.Spec.Exclusions).To(ConsistOf([]nvipamv1.ExcludeRange{
		{StartIP: "192.168.0.1", EndIP: "192.168.0.2"},
		{StartIP: "192.168.0.30", EndIP: "192.168.0.40"},
	}))
	g.Expect(cidrPool.Spec.StaticAllocations).To(ConsistOf([]nvipamv1.CIDRPoolStaticAllocation{
		{NodeName: "node-1", Prefix: "192.168.1.0/24"},
		{NodeName: "node-2", Prefix: "192.168.2.0/24"},
	}))
	g.Expect(cidrPool.Spec.DefaultGateway).To(BeTrue())
	g.Expect(cidrPool.Spec.Routes).To(ConsistOf([]nvipamv1.Route{
		{Dst: "5.5.5.0/16"},
	}))
	g.Expect(cidrPool.Spec.NodeSelector).To(BeComparableTo(&corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{
			{
				MatchExpressions: []corev1.NodeSelectorRequirement{
					{
						Key:      "some-key",
						Operator: corev1.NodeSelectorOpExists,
					},
				},
			},
		},
	}))
}

func getMinimalDPUServiceIPAM(namespace string) *dpuservicev1.DPUServiceIPAM {
	return &dpuservicev1.DPUServiceIPAM{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dpuserviceipam",
			Namespace: namespace,
		},
	}
}
