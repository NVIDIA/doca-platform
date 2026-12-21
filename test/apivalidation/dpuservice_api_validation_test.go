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

package apivalidation_test

import (
	"fmt"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("DPUService API Validation", func() {
	var testNs *corev1.Namespace
	var cleanupObjs []client.Object

	BeforeEach(func() {
		cleanupObjs = []client.Object{}
		testNs = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-api-validation-"}}
		Expect(testClient.Create(ctx, testNs)).To(Succeed())
	})

	AfterEach(func() {
		Expect(testutils.CleanupAndWait(ctx, testClient, cleanupObjs...)).To(Succeed())
		Expect(testClient.Delete(ctx, testNs)).To(Succeed())
	})

	Context("ServiceInterface", func() {
		Context("ServiceInterface of type Service", func() {
			Context("Validate InterfaceName length", func() {
				var si *dpuservicev1.ServiceInterface

				BeforeEach(func() {
					si = &dpuservicev1.ServiceInterface{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test",
							Namespace: testNs.Name,
						},
						Spec: dpuservicev1.ServiceInterfaceSpec{
							InterfaceType: dpuservicev1.InterfaceTypeService,
							Service: &dpuservicev1.ServiceDef{
								ServiceID:     "test",
								Network:       "test",
								InterfaceName: "test",
							},
						},
					}
				})

				It("should not allow empty InterfaceName", func() {
					si.Spec.Service.InterfaceName = ""
					Expect(testClient.Create(ctx, si)).ToNot(Succeed())
				})

				It("should not allow InterfaceName to be too long", func() {
					si.Spec.Service.InterfaceName = utilrand.String(16)
					Expect(testClient.Create(ctx, si)).ToNot(Succeed())
				})

				It("should allow InterfaceName to be the maximum length", func() {
					si.Spec.Service.InterfaceName = utilrand.String(15)
					Expect(testClient.Create(ctx, si)).To(Succeed())
					cleanupObjs = append(cleanupObjs, si)
				})
			})
		})
		Context("Validate ServiceInterface VirtualNetwork immutability", func() {
			Context("Validate ServiceInterface VirtualNetwork immutability - VF", func() {
				var si *dpuservicev1.ServiceInterface

				BeforeEach(func() {
					si = &dpuservicev1.ServiceInterface{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test",
							Namespace: testNs.Name,
						},
						Spec: dpuservicev1.ServiceInterfaceSpec{
							InterfaceType: dpuservicev1.InterfaceTypeVF,
							VF: &dpuservicev1.VF{
								VFID: 0,
								PFID: 0,
							},
						},
					}
				})

				It("should not allow updating VirtualNetwork if not specified", func() {
					Expect(testClient.Create(ctx, si)).To(Succeed())
					cleanupObjs = append(cleanupObjs, si)
					si.Spec.VF.VirtualNetwork = ptr.To("vnet")
					Expect(testClient.Update(ctx, si)).ToNot(Succeed())
				})

				It("should not allow updating VirtualNetwork if specified", func() {
					si.Spec.VF.VirtualNetwork = ptr.To("vnet")
					Expect(testClient.Create(ctx, si)).To(Succeed())
					cleanupObjs = append(cleanupObjs, si)
					si.Spec.VF.VirtualNetwork = ptr.To("otherVnet")
					Expect(testClient.Update(ctx, si)).ToNot(Succeed())
				})

				It("should not allow removing VirtualNetwork if specified", func() {
					si.Spec.VF.VirtualNetwork = ptr.To("vnet")
					Expect(testClient.Create(ctx, si)).To(Succeed())
					cleanupObjs = append(cleanupObjs, si)
					si.Spec.VF.VirtualNetwork = nil
					Expect(testClient.Update(ctx, si)).ToNot(Succeed())
				})
			})

			Context("Validate ServiceInterface VirtualNetwork immutability - PF", func() {
				var si *dpuservicev1.ServiceInterface

				BeforeEach(func() {
					si = &dpuservicev1.ServiceInterface{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test",
							Namespace: testNs.Name,
						},
						Spec: dpuservicev1.ServiceInterfaceSpec{
							InterfaceType: dpuservicev1.InterfaceTypePF,
							PF: &dpuservicev1.PF{
								ID: 0,
							},
						},
					}
				})

				It("should not allow updating VirtualNetwork if not specified", func() {
					Expect(testClient.Create(ctx, si)).To(Succeed())
					cleanupObjs = append(cleanupObjs, si)
					si.Spec.PF.VirtualNetwork = ptr.To("vnet")
					Expect(testClient.Update(ctx, si)).ToNot(Succeed())
				})

				It("should not allow updating VirtualNetwork if specified", func() {
					si.Spec.PF.VirtualNetwork = ptr.To("vnet")
					Expect(testClient.Create(ctx, si)).To(Succeed())
					cleanupObjs = append(cleanupObjs, si)
					si.Spec.PF.VirtualNetwork = ptr.To("otherVnet")
					Expect(testClient.Update(ctx, si)).ToNot(Succeed())
				})

				It("should not allow removing VirtualNetwork if specified", func() {
					si.Spec.PF.VirtualNetwork = ptr.To("vnet")
					Expect(testClient.Create(ctx, si)).To(Succeed())
					cleanupObjs = append(cleanupObjs, si)
					si.Spec.PF.VirtualNetwork = nil
					Expect(testClient.Update(ctx, si)).ToNot(Succeed())
				})
			})

			Context("Validate ServiceInterface VirtualNetwork immutability - Service", func() {
				var si *dpuservicev1.ServiceInterface

				BeforeEach(func() {
					si = &dpuservicev1.ServiceInterface{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test",
							Namespace: testNs.Name,
						},
						Spec: dpuservicev1.ServiceInterfaceSpec{
							InterfaceType: dpuservicev1.InterfaceTypeService,
							Service: &dpuservicev1.ServiceDef{
								ServiceID:     "test",
								Network:       "test",
								InterfaceName: "iface",
							},
						},
					}
				})

				It("should not allow updating VirtualNetwork if not specified", func() {
					Expect(testClient.Create(ctx, si)).To(Succeed())
					cleanupObjs = append(cleanupObjs, si)
					si.Spec.Service.VirtualNetwork = ptr.To("vnet")
					Expect(testClient.Update(ctx, si)).ToNot(Succeed())
				})

				It("should not allow updating VirtualNetwork if specified", func() {
					si.Spec.Service.VirtualNetwork = ptr.To("vnet")
					Expect(testClient.Create(ctx, si)).To(Succeed())
					cleanupObjs = append(cleanupObjs, si)
					si.Spec.Service.VirtualNetwork = ptr.To("otherVnet")
					Expect(testClient.Update(ctx, si)).ToNot(Succeed())
				})

				It("should not allow removing VirtualNetwork if specified", func() {
					si.Spec.Service.VirtualNetwork = ptr.To("vnet")
					Expect(testClient.Create(ctx, si)).To(Succeed())
					cleanupObjs = append(cleanupObjs, si)
					si.Spec.Service.VirtualNetwork = nil
					Expect(testClient.Update(ctx, si)).ToNot(Succeed())
				})
			})

			Context("Validate ServiceInterface NICSelector field", func() {
				var si *dpuservicev1.ServiceInterface

				BeforeEach(func() {
					si = &dpuservicev1.ServiceInterface{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test",
							Namespace: testNs.Name,
						},
						Spec: dpuservicev1.ServiceInterfaceSpec{
							InterfaceType: dpuservicev1.InterfaceTypePF,
							PF: &dpuservicev1.PF{
								ID: 0,
							},
						},
					}
				})

				It("should not allow NICSelector without type", func() {
					si.Spec.PF.NICSelector = &dpuservicev1.NICSelectorSpec{}
					Expect(testClient.Create(ctx, si)).ToNot(Succeed())
				})

				It("should not allow NICSelector of type pci without pci field set", func() {
					si.Spec.PF.NICSelector = &dpuservicev1.NICSelectorSpec{
						Type: dpuservicev1.NICSelectorTypePCI,
					}
					Expect(testClient.Create(ctx, si)).ToNot(Succeed())
				})

				It("should allow NICSelector of type dpu", func() {
					si.Spec.PF.NICSelector = &dpuservicev1.NICSelectorSpec{
						Type: dpuservicev1.NICSelectorTypeDPU,
					}
					Expect(testClient.Create(ctx, si)).To(Succeed())
					cleanupObjs = append(cleanupObjs, si)
				})

				It("should allow NICSelector of type pci with pci field set", func() {
					si.Spec.PF.NICSelector = &dpuservicev1.NICSelectorSpec{
						Type: dpuservicev1.NICSelectorTypePCI,
						PCI: &dpuservicev1.PCISelector{
							Address: "0000:03:00.0",
						},
					}
					Expect(testClient.Create(ctx, si)).To(Succeed())
					cleanupObjs = append(cleanupObjs, si)
				})
			})
		})
	})
})

var _ = Describe("API Validations for DPUService", func() {
	var testNS *corev1.Namespace
	BeforeEach(func() {
		By("Creating the namespaces")
		testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
		Expect(testClient.Create(ctx, testNS)).To(Succeed())
		DeferCleanup(testClient.Delete, ctx, testNS)
	})
	Context("When checking the DPUService API validations", func() {
		DescribeTable("Validates dpuClusterSelector and deployInCluster mutual exclusivity", func(deployInCluster *bool, hasDPUClusterSelector bool, expectError bool) {
			dpuService := getMinimalDPUService(testNS.Name)
			dpuService.Spec.DeployInCluster = deployInCluster
			if ptr.Deref(deployInCluster, false) {
				dpuService.Spec.Security = nil
			}
			if hasDPUClusterSelector {
				dpuService.Spec.DPUClusterSelector = &metav1.LabelSelector{
					MatchLabels: map[string]string{
						"cluster": "test",
					},
				}
			}

			err := testClient.Create(ctx, dpuService)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("valid config - without specifying deployInCluster and with dpuClusterSelector", nil, true, false),
			Entry("valid config - without specifying deployInCluster and without dpuClusterSelector", nil, false, false),
			Entry("valid config - with deployInCluster=false and with dpuClusterSelector", ptr.To(false), true, false),
			Entry("valid config - with deployInCluster=false and without dpuClusterSelector", ptr.To(false), false, false),
			Entry("valid config - with deployInCluster=true and without dpuClusterSelector", ptr.To(true), false, false),
			Entry("invalid config - with deployInCluster=true and with dpuClusterSelector", ptr.To(true), true, true),
		)

		DescribeTable("Validates security.privileged and deployInCluster", func(deployInCluster *bool, privileged *bool, expectError bool) {
			dpuService := getMinimalDPUService(testNS.Name)
			dpuService.Spec.DeployInCluster = deployInCluster
			if privileged == nil {
				dpuService.Spec.Security = nil
			} else {
				dpuService.Spec.Security = &dpuservicev1.DPUServiceSecurity{Privileged: privileged}
			}

			err := testClient.Create(ctx, dpuService)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("invalid config - DPU cluster by default and security unset", nil, nil, true),
			Entry("invalid config - deployInCluster=false and security unset", ptr.To(false), nil, true),
			Entry("valid config - DPU cluster by default and security false", nil, ptr.To(false), false),
			Entry("valid config - DPU cluster by default and security true", nil, ptr.To(true), false),
			Entry("valid config - deployInCluster=false and security false", ptr.To(false), ptr.To(false), false),
			Entry("valid config - deployInCluster=true and security unset", ptr.To(true), nil, false),
			Entry("invalid config - deployInCluster=true and security false", ptr.To(true), ptr.To(false), true),
			Entry("invalid config - deployInCluster=true and security true", ptr.To(true), ptr.To(true), true),
		)

		DescribeTable("Validates security.spiffe and deployInCluster", func(deployInCluster *bool, spiffe bool, expectError bool) {
			dpuService := getMinimalDPUService(testNS.Name)
			dpuService.Spec.DeployInCluster = deployInCluster
			security := &dpuservicev1.DPUServiceSecurity{}
			// privileged must be set unless the DPUService runs in the host cluster.
			if !ptr.Deref(deployInCluster, false) {
				security.Privileged = ptr.To(false)
			}
			if spiffe {
				security.SPIFFE = &dpuservicev1.DPUServiceSPIFFE{}
			}
			dpuService.Spec.Security = security

			err := testClient.Create(ctx, dpuService)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("valid config - DPU cluster by default and spiffe set", nil, true, false),
			Entry("valid config - deployInCluster=false and spiffe set", ptr.To(false), true, false),
			Entry("valid config - deployInCluster=true and spiffe unset", ptr.To(true), false, false),
			// In-cluster DPUServices run on the host, so there is no DPU SPIRE agent to parent to.
			Entry("invalid config - deployInCluster=true and spiffe set", ptr.To(true), true, true),
		)

		It("should reject updates that unset an explicit security.privileged value", func() {
			dpuService := getMinimalDPUService(testNS.Name)
			dpuService.Spec.Security = &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(true)}
			Expect(testClient.Create(ctx, dpuService)).To(Succeed())

			dpuService.Spec.Security = nil
			Expect(testClient.Update(ctx, dpuService)).To(HaveOccurred())
		})

		DescribeTable("Validates interfaces MaxItems", func(n int, expectError bool) {
			dpuService := getMinimalDPUService(testNS.Name)
			dpuService.Spec.ServiceID = ptr.To("someserviceid")
			interfaces := make([]string, 0, n)
			for i := 0; i < n; i++ {
				interfaces = append(interfaces, fmt.Sprintf("iface-%d", i))
			}
			dpuService.Spec.Interfaces = interfaces

			err := testClient.Create(ctx, dpuService)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("accepts 254 items", 254, false),
			Entry("rejects 255 items", 255, true),
		)
	})
})

var _ = Describe("API Validations for DPUDeployment related objects", func() {
	var testNS *corev1.Namespace
	BeforeEach(func() {
		By("Creating the namespaces")
		testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
		Expect(testClient.Create(ctx, testNS)).To(Succeed())
		DeferCleanup(testClient.Delete, ctx, testNS)
	})
	Context("When checking the DPUServiceConfiguration API validations", func() {
		DescribeTable("Validates the interfaces and deployInCluster correctly", func(deployInCluster *bool, hasInterfaces bool, expectError bool) {
			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			dpuServiceConfiguration.Spec.ServiceConfiguration.DeployInCluster = deployInCluster
			if !hasInterfaces {
				dpuServiceConfiguration.Spec.Interfaces = nil
			}

			err := testClient.Create(ctx, dpuServiceConfiguration)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("valid config - without specifying deployInCluster and with interfaces", nil, true, false),
			Entry("valid config - without specifying deployInCluster and without interfaces", nil, false, false),
			Entry("valid config - with deployInCluster=false and with interfaces", ptr.To(false), true, false),
			Entry("valid config - with deployInCluster=false and without interfaces", ptr.To(false), false, false),
			Entry("valid config - with deployInCluster=true and without interfaces", ptr.To(true), false, false),
			Entry("invalid config - with deployInCluster=true and with interfaces", ptr.To(true), true, true),
		)
		It("should allow creation of DPUServiceConfiguration with interfaces when serviceConfiguration is absent", func() {
			Expect(testClient.Create(ctx, getMinimalDPUServiceConfiguration(testNS.Name))).To(Succeed())
		})
		DescribeTable("Validates the ConfigPorts and deployInCluster correctly", func(deployInCluster *bool, hasConfigPorts bool, expectError bool) {
			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			dpuServiceConfiguration.Spec.Interfaces = nil
			dpuServiceConfiguration.Spec.ServiceConfiguration.DeployInCluster = deployInCluster
			if hasConfigPorts {
				dpuServiceConfiguration.Spec.ServiceConfiguration.ConfigPorts = &dpuservicev1.ConfigPorts{
					ServiceType: corev1.ServiceTypeNodePort,
					Ports:       []dpuservicev1.ConfigPort{},
				}
			}

			err := testClient.Create(ctx, dpuServiceConfiguration)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("valid config - without specifying deployInCluster and with ConfigPorts", nil, true, false),
			Entry("valid config - without specifying deployInCluster and without ConfigPorts", nil, false, false),
			Entry("valid config - with deployInCluster=false and with ConfigPorts", ptr.To(false), true, false),
			Entry("valid config - with deployInCluster=false and without ConfigPorts", ptr.To(false), false, false),
			Entry("valid config - with deployInCluster=true and without ConfigPorts", ptr.To(true), false, false),
			Entry("invalid config - with deployInCluster=true and with ConfigPorts", ptr.To(true), true, true),
		)
		DescribeTable("Validates the restricted label/annotation in metadata", func(labels map[string]string, annotations map[string]string, expectedError string) {
			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			dpuServiceConfiguration.Spec.ServiceConfiguration.Metadata = &dpuservicev1.ServiceMetadata{
				Labels:      labels,
				Annotations: annotations,
			}
			err := testClient.Create(ctx, dpuServiceConfiguration)
			if expectedError != "" {
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(expectedError))
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("no labels no annotations", nil, nil, ""),
			Entry("good labels good annotations", map[string]string{"l1": "v1"}, map[string]string{"example.com/a1": "v1"}, ""),
			Entry("critical label", map[string]string{dpuservicev1.DPUServiceCriticalLabelKey: ""}, nil, ""),
			Entry("bad labels - contains dpu.nvidia.com/", map[string]string{"svc.dpu.nvidia.com/owned-by-dpudeployment": "x"}, nil, "labels should not contain dpu.nvidia.com/"),
			Entry("bad labels - ends with dpu.nvidia.com", map[string]string{"dpu.nvidia.com": "x"}, nil, "labels should not contain dpu.nvidia.com/"),
			Entry("bad annotations - critical is only an exception for labels", nil, map[string]string{dpuservicev1.DPUServiceCriticalLabelKey: ""}, "annotations should not contain dpu.nvidia.com/"),
			Entry("bad annotations - contains dpu.nvidia.com/", nil, map[string]string{"svc.dpu.nvidia.com/dpuservice-version": "x"}, "annotations should not contain dpu.nvidia.com/"),
			Entry("bad annotations - ends with dpu.nvidia.com", nil, map[string]string{"dpu.nvidia.com": "x"}, "annotations should not contain dpu.nvidia.com/"),
		)
		DescribeTable("Validates the critical label and deployInCluster correctly", func(deployInCluster *bool, labels map[string]string, expectError bool) {
			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			dpuServiceConfiguration.Spec.Interfaces = nil
			dpuServiceConfiguration.Spec.ServiceConfiguration.DeployInCluster = deployInCluster
			dpuServiceConfiguration.Spec.ServiceConfiguration.Metadata = &dpuservicev1.ServiceMetadata{Labels: labels}

			err := testClient.Create(ctx, dpuServiceConfiguration)
			if expectError {
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("the svc.dpu.nvidia.com/critical label cannot be set when deployInCluster is true"))
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("valid config - without deployInCluster and with critical label", nil, map[string]string{dpuservicev1.DPUServiceCriticalLabelKey: ""}, false),
			Entry("valid config - with deployInCluster=false and with critical label", ptr.To(false), map[string]string{dpuservicev1.DPUServiceCriticalLabelKey: ""}, false),
			Entry("valid config - with deployInCluster=true and without labels", ptr.To(true), nil, false),
			Entry("valid config - with deployInCluster=true and other labels", ptr.To(true), map[string]string{"team": "networking"}, false),
			Entry("invalid config - with deployInCluster=true and with critical label", ptr.To(true), map[string]string{dpuservicev1.DPUServiceCriticalLabelKey: ""}, true),
		)
		DescribeTable("Validates the restricted label/annotation in the DPUServiceTemplate metadata", func(labels map[string]string, annotations map[string]string, expectedError string) {
			dpuServiceTemplate := getMinimalDPUServiceTemplate(testNS.Name)
			dpuServiceTemplate.Spec.Metadata = &dpuservicev1.ServiceMetadata{
				Labels:      labels,
				Annotations: annotations,
			}
			err := testClient.Create(ctx, dpuServiceTemplate)
			if expectedError != "" {
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(expectedError))
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("good labels good annotations", map[string]string{"l1": "v1"}, map[string]string{"example.com/a1": "v1"}, ""),
			Entry("critical label", map[string]string{dpuservicev1.DPUServiceCriticalLabelKey: ""}, nil, ""),
			Entry("bad labels - contains dpu.nvidia.com/", map[string]string{"svc.dpu.nvidia.com/owned-by-dpudeployment": "x"}, nil, "labels should not contain dpu.nvidia.com/"),
			Entry("bad annotations - contains dpu.nvidia.com/", nil, map[string]string{"svc.dpu.nvidia.com/dpuservice-version": "x"}, "annotations should not contain dpu.nvidia.com/"),
		)
		DescribeTable("Validates the restricted label/annotation in serviceDaemonSet", func(labels map[string]string, annotations map[string]string, expectError bool) {
			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{
				Labels:      labels,
				Annotations: annotations,
			}
			err := testClient.Create(ctx, dpuServiceConfiguration)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("no labels no annotations", nil, nil, false),
			Entry("good labels good annotations", map[string]string{"l1": "v1"}, map[string]string{"a1": "v1"}, false),
			Entry("good labels", map[string]string{"l1": "v1"}, nil, false),
			Entry("good annotations", nil, map[string]string{"a1": "v1"}, false),
			Entry("exception labels", map[string]string{"svc.dpu.nvidia.com/custom-flows": ""}, nil, false),
			Entry("bad labels with exception labels included", map[string]string{"dpu.nvidia.com": "some", "svc.dpu.nvidia.com/custom-flows": ""}, nil, true),
			Entry("bad labels", map[string]string{"dpu.nvidia.com": "some"}, nil, true),
			Entry("bad labels - real key", map[string]string{"svc.dpu.nvidia.com/consumed-by-dpudeployment": ""}, nil, true),
			Entry("bad annotations", nil, map[string]string{"dpu.nvidia.com": "some"}, true),
			Entry("bad annotations - real key", nil, map[string]string{"svc.dpu.nvidia.com/dpuservice-version": ""}, true),
			Entry("bad labels good annotations", map[string]string{"dpu.nvidia.com": "some"}, map[string]string{"a1": "v1"}, true),
			Entry("good labels bad annotations", map[string]string{"l1": "v1"}, map[string]string{"dpu.nvidia.com": "some"}, true),
		)
		It("should not create the DPUServiceConfiguration with deploymentServiceName exceeding the maximum length", func() {
			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			dpuServiceConfiguration.Spec.DeploymentServiceName = utilrand.String(29)
			Expect(testClient.Create(ctx, dpuServiceConfiguration)).ToNot(Succeed())
		})
		It("should allow creation of DPUServiceConfiguration with deploymentServiceName at maximum length", func() {
			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			dpuServiceConfiguration.Spec.DeploymentServiceName = utilrand.String(28)
			Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
		})
		It("should not create the DPUServiceConfiguration with Interface Name exceeding the maximum length", func() {
			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			dpuServiceConfiguration.Spec.Interfaces[0].Name = utilrand.String(16)
			Expect(testClient.Create(ctx, dpuServiceConfiguration)).ToNot(Succeed())
		})
		It("should allow creation of DPUServiceConfiguration with Interface Name at maximum length", func() {
			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			dpuServiceConfiguration.Spec.Interfaces[0].Name = utilrand.String(15)
			Expect(testClient.Create(ctx, dpuServiceConfiguration)).To(Succeed())
		})
		DescribeTable("Validates interfaces MaxItems", func(n int, expectError bool) {
			dpuServiceConfiguration := getMinimalDPUServiceConfiguration(testNS.Name)
			interfaces := make([]dpuservicev1.ServiceInterfaceTemplate, 0, n)
			for i := 0; i < n; i++ {
				interfaces = append(interfaces, dpuservicev1.ServiceInterfaceTemplate{
					Name:    fmt.Sprintf("iface-%d", i),
					Network: "somenad",
				})
			}
			dpuServiceConfiguration.Spec.Interfaces = interfaces

			err := testClient.Create(ctx, dpuServiceConfiguration)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("accepts 254 items", 254, false),
			Entry("rejects 255 items", 255, true),
		)
	})
	Context("When checking the DPUDeployment API validations", func() {
		DescribeTable("validates nodeEffect actions", func(nodeEffect provisioningv1.Action, expectError bool) {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.DPUs.NodeEffect = nodeEffect

			err := testClient.Create(ctx, dpuDeployment)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("noEffect true", provisioningv1.Action{NoEffect: ptr.To(true)}, false),
			Entry("hold true", provisioningv1.Action{Hold: ptr.To(true)}, false),
			Entry("drain true", provisioningv1.Action{Drain: ptr.To(true)}, false),
			Entry("non-empty customAction", provisioningv1.Action{CustomAction: ptr.To("my-action")}, false),
			Entry("non-empty customLabel", provisioningv1.Action{CustomLabel: map[string]string{"key": "value"}}, false),
			Entry("taint", provisioningv1.Action{Taint: &corev1.Taint{Key: "test-key", Effect: corev1.TaintEffectNoSchedule}}, false),
			Entry("no action", provisioningv1.Action{}, true),
			Entry("noEffect false", provisioningv1.Action{NoEffect: ptr.To(false)}, true),
			Entry("drain false", provisioningv1.Action{Drain: ptr.To(false)}, true),
			Entry("hold false", provisioningv1.Action{Hold: ptr.To(false)}, true),
			Entry("empty customAction", provisioningv1.Action{CustomAction: ptr.To("")}, true),
			Entry("empty customLabel", provisioningv1.Action{CustomLabel: map[string]string{}}, true),
			Entry("multiple actions", provisioningv1.Action{NoEffect: ptr.To(true), Hold: ptr.To(true)}, true),
		)

		DescribeTable("validates DPU annotations", func(annotationKey string, expectSuccess bool) {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
				{
					NameSuffix: "dpuset1",
					DPUAnnotations: map[string]string{
						annotationKey: "annotationValue",
					},
				},
			}

			err := testClient.Create(ctx, dpuDeployment)
			if expectSuccess {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(MatchError(ContainSubstring("should not contain dpu.nvidia.com/ and should not end with dpu.nvidia.com")))
		},
			Entry("allows an ordinary annotation", "annKey", true),
			Entry("allows a node resources annotation", "noderesources.dpu.nvidia.com/nodesriovdevicepluginconfig", true),
			Entry("allows the force firmware update annotation", "provisioning.dpu.nvidia.com/force-fw-update", true),
			Entry("rejects the bare reserved domain", "dpu.nvidia.com", false),
			Entry("rejects a reserved subdomain", "anything.dpu.nvidia.com", false),
			Entry("rejects an annotation in a reserved subdomain", "anything.dpu.nvidia.com/anything", false),
			Entry("rejects other provisioning annotations", "provisioning.dpu.nvidia.com/anything", false),
		)
		It("should not create the DPUDeployment if name exceeds the maximum length", func() {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Name = utilrand.String(21)
			Expect(testClient.Create(ctx, dpuDeployment)).ToNot(Succeed())
		})
		It("should not create the DPUDeployment if spec.dpus.dpuSets.nameSuffix exceeds the maximum length", func() {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
				{
					NameSuffix: utilrand.String(25),
				},
			}
			Expect(testClient.Create(ctx, dpuDeployment)).ToNot(Succeed())
		})
		It("should not create the DPUDeployment if spec.dpus.dpuSets.nameSuffix is duplicated", func() {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{
				{
					NameSuffix: "dpuset1",
				},
				{
					NameSuffix: "dpuset1",
				},
			}
			Expect(testClient.Create(ctx, dpuDeployment)).ToNot(Succeed())
		})
		It("should not create the DPUDeployment if spec.services has key that exceeds the maximum length", func() {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.Services[utilrand.String(29)] = dpuservicev1.DPUDeploymentServiceConfiguration{}
			Expect(testClient.Create(ctx, dpuDeployment)).ToNot(Succeed())
		})
		It("should not create the DPUDeployment if spec.serviceChains references service with name that exceeds the maximum length", func() {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.ServiceChains.Switches[0].Ports[0].Service.Name = utilrand.String(29)
			Expect(testClient.Create(ctx, dpuDeployment)).ToNot(Succeed())
		})
		It("should not create the DPUDeployment if spec.serviceChains references service that has interfaceName that exceeds the maximum length", func() {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.ServiceChains.Switches[0].Ports[0].Service.InterfaceName = utilrand.String(16)
			Expect(testClient.Create(ctx, dpuDeployment)).ToNot(Succeed())
		})
		It("should create the DPUDeployment if spec.serviceChains references service that has interfaceName at maximum length", func() {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.ServiceChains.Switches[0].Ports[0].Service.InterfaceName = utilrand.String(15)
			Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
		})
		DescribeTable("Validates creation of DPUDeployment with various spec.services configurations", func(services map[string]dpuservicev1.DPUDeploymentServiceConfiguration, expectError bool) {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.Services = services
			err := testClient.Create(ctx, dpuDeployment)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("spec.services is nil", nil, true),
			Entry("spec.services is empty", make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration), true),
			Entry("spec.services has one service", map[string]dpuservicev1.DPUDeploymentServiceConfiguration{"service-1": {ServiceTemplate: "service-1", ServiceConfiguration: "service-1"}}, false),
			Entry("spec.services has 50 services", func() map[string]dpuservicev1.DPUDeploymentServiceConfiguration {
				o := make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration)

				for i := range 50 {
					serviceName := fmt.Sprintf("service-%d", i)
					o[serviceName] = dpuservicev1.DPUDeploymentServiceConfiguration{ServiceTemplate: serviceName, ServiceConfiguration: serviceName}
				}
				return o
			}(), false),
			Entry("spec.services has 51 services", func() map[string]dpuservicev1.DPUDeploymentServiceConfiguration {
				o := make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration)

				for i := range 51 {
					serviceName := fmt.Sprintf("service-%d", i)
					o[serviceName] = dpuservicev1.DPUDeploymentServiceConfiguration{ServiceTemplate: serviceName, ServiceConfiguration: serviceName}
				}
				return o
			}(), true),
		)
		It("should not create the DPUDeployment if revisionHistoryLimit is 0", func() {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.RevisionHistoryLimit = ptr.To(int32(0))
			Expect(testClient.Create(ctx, dpuDeployment)).ToNot(Succeed())
		})
		It("should not create the DPUDeployment if revisionHistoryLimit is negative", func() {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.RevisionHistoryLimit = ptr.To(int32(-1))
			Expect(testClient.Create(ctx, dpuDeployment)).ToNot(Succeed())
		})
		It("should create the DPUDeployment if revisionHistoryLimit is 1", func() {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.RevisionHistoryLimit = ptr.To(int32(1))
			Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
		})
		It("should create the DPUDeployment with default revisionHistoryLimit", func() {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			Expect(testClient.Create(ctx, dpuDeployment)).To(Succeed())
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())
			Expect(dpuDeployment.Spec.RevisionHistoryLimit).ToNot(BeNil())
			Expect(*dpuDeployment.Spec.RevisionHistoryLimit).To(Equal(int32(10)))
		})
		DescribeTable("Validates mutual exclusivity of deprecated and new selector fields", func(dpuSet dpuservicev1.DPUSet, expectError bool) {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.DPUs.DPUSets = []dpuservicev1.DPUSet{dpuSet}
			err := testClient.Create(ctx, dpuDeployment)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("both nodeSelector and dpuNodeSelector are specified",
				dpuservicev1.DPUSet{
					NameSuffix: "dpuset1",
					NodeSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"nodekey1": "nodevalue1",
						},
					},
					DPUNodeSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"nodekey2": "nodevalue2",
						},
					},
				}, true),
			Entry("only nodeSelector is specified",
				dpuservicev1.DPUSet{
					NameSuffix: "dpuset1",
					NodeSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"nodekey1": "nodevalue1",
						},
					},
				}, false),
			Entry("only dpuNodeSelector is specified",
				dpuservicev1.DPUSet{
					NameSuffix: "dpuset1",
					DPUNodeSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"nodekey1": "nodevalue1",
						},
					},
				}, false),
			Entry("both dpuSelector and dpuDeviceSelector are specified",
				dpuservicev1.DPUSet{
					NameSuffix: "dpuset1",
					DPUSelector: map[string]string{
						"dpukey1": "dpuvalue1",
					},
					DPUDeviceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"dpukey2": "dpuvalue2",
						},
					},
				}, true),
			Entry("only dpuSelector is specified",
				dpuservicev1.DPUSet{
					NameSuffix: "dpuset1",
					DPUSelector: map[string]string{
						"dpukey1": "dpuvalue1",
					},
				}, false),
			Entry("only dpuDeviceSelector is specified",
				dpuservicev1.DPUSet{
					NameSuffix: "dpuset1",
					DPUDeviceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"dpukey1": "dpuvalue1",
						},
					},
				}, false),
		)
		DescribeTable("Validates mutual exclusivity of bfb and blueFieldSoftware fields", func(bfb *string, blueFieldSoftware *string, expectError bool) {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = bfb
			dpuDeployment.Spec.DPUs.BlueFieldSoftware = blueFieldSoftware
			err := testClient.Create(ctx, dpuDeployment)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("neither bfb nor blueFieldSoftware set", nil, nil, true),
			Entry("both bfb and blueFieldSoftware set", ptr.To("somebfb"), ptr.To("somebfs"), true),
			Entry("only bfb set", ptr.To("somebfb"), nil, false),
			Entry("only blueFieldSoftware set", nil, ptr.To("somebfs"), false),
			Entry("bfb set to empty string", ptr.To(""), nil, true),
			Entry("blueFieldSoftware set to empty string", nil, ptr.To(""), true),
		)
		DescribeTable("Validates mutual exclusivity of flavor and flavorTemplate fields", func(flavor *string, flavorTemplate *string, expectError bool) {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuDeployment.Spec.DPUs.Flavor = flavor
			dpuDeployment.Spec.DPUs.FlavorTemplate = flavorTemplate
			err := testClient.Create(ctx, dpuDeployment)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("neither flavor nor flavorTemplate set", nil, nil, true),
			Entry("both flavor and flavorTemplate set", ptr.To("someflavor"), ptr.To("sometemplate"), true),
			Entry("only flavor set", ptr.To("someflavor"), nil, false),
			Entry("only flavorTemplate set", nil, ptr.To("sometemplate"), false),
			Entry("flavor set to empty string", ptr.To(""), nil, true),
			Entry("flavorTemplate set to empty string", nil, ptr.To(""), true),
		)
		DescribeTable("Validates serviceChains.switches MaxItems", func(n int, expectError bool) {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			switches := make([]dpuservicev1.DPUDeploymentSwitch, 0, n)
			for i := 0; i < n; i++ {
				switches = append(switches, dpuservicev1.DPUDeploymentSwitch{
					Ports: []dpuservicev1.DPUDeploymentPort{
						{
							Service: &dpuservicev1.DPUDeploymentService{
								InterfaceName: "someinterface",
								Name:          "someservice",
							},
						},
					},
				})
			}
			dpuDeployment.Spec.ServiceChains.Switches = switches

			err := testClient.Create(ctx, dpuDeployment)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("accepts 254 switches", 254, false),
			Entry("rejects 255 switches", 255, true),
		)
		DescribeTable("Validates serviceChains.switches[].ports MaxItems", func(n int, expectError bool) {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			ports := make([]dpuservicev1.DPUDeploymentPort, 0, n)
			for i := 0; i < n; i++ {
				ports = append(ports, dpuservicev1.DPUDeploymentPort{
					Service: &dpuservicev1.DPUDeploymentService{
						InterfaceName: "someinterface",
						Name:          "someservice",
					},
				})
			}
			dpuDeployment.Spec.ServiceChains.Switches[0].Ports = ports

			err := testClient.Create(ctx, dpuDeployment)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("accepts 254 ports", 254, false),
			Entry("rejects 255 ports", 255, true),
		)
		DescribeTable("Validates dpus.dpuSets MaxItems", func(n int, expectError bool) {
			dpuDeployment := getMinimalDPUDeployment(testNS.Name)
			dpuDeployment.Spec.DPUs.BFB = ptr.To("somebfb")
			dpuSets := make([]dpuservicev1.DPUSet, 0, n)
			for i := 0; i < n; i++ {
				dpuSets = append(dpuSets, dpuservicev1.DPUSet{NameSuffix: fmt.Sprintf("set-%d", i)})
			}
			dpuDeployment.Spec.DPUs.DPUSets = dpuSets

			err := testClient.Create(ctx, dpuDeployment)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("accepts 256 DPUSets", 256, false),
			Entry("rejects 257 DPUSets", 257, true),
		)
	})
})

var _ = Describe("API Validations for ServiceChain", func() {
	var testNS *corev1.Namespace
	BeforeEach(func() {
		By("Creating the namespaces")
		testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-"}}
		Expect(testClient.Create(ctx, testNS)).To(Succeed())
		DeferCleanup(testClient.Delete, ctx, testNS)
	})

	Context("When checking the ServiceChain API validations", func() {
		DescribeTable("Validates switches MaxItems", func(n int, expectError bool) {
			switches := make([]dpuservicev1.Switch, 0, n)
			for i := 0; i < n; i++ {
				switches = append(switches, dpuservicev1.Switch{
					Ports: []dpuservicev1.Port{
						{
							ServiceInterface: dpuservicev1.ServiceIfc{
								MatchLabels: map[string]string{"port": fmt.Sprintf("p-%d", i)},
							},
						},
					},
				})
			}
			serviceChain := &dpuservicev1.ServiceChain{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-servicechain",
					Namespace: testNS.Name,
				},
				Spec: dpuservicev1.ServiceChainSpec{
					Switches: switches,
				},
			}

			err := testClient.Create(ctx, serviceChain)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("accepts 254 switches", 254, false),
			Entry("rejects 255 switches", 255, true),
		)
		DescribeTable("Validates switches[].ports MaxItems", func(n int, expectError bool) {
			ports := make([]dpuservicev1.Port, 0, n)
			for i := 0; i < n; i++ {
				ports = append(ports, dpuservicev1.Port{
					ServiceInterface: dpuservicev1.ServiceIfc{
						MatchLabels: map[string]string{"port": fmt.Sprintf("p-%d", i)},
					},
				})
			}
			serviceChain := &dpuservicev1.ServiceChain{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-servicechain",
					Namespace: testNS.Name,
				},
				Spec: dpuservicev1.ServiceChainSpec{
					Switches: []dpuservicev1.Switch{{Ports: ports}},
				},
			}

			err := testClient.Create(ctx, serviceChain)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("accepts 254 ports", 254, false),
			Entry("rejects 255 ports", 255, true),
		)
	})
})

func getMinimalDPUDeployment(namespace string) *dpuservicev1.DPUDeployment {
	return &dpuservicev1.DPUDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dpudeployment",
			Namespace: namespace,
		},
		Spec: dpuservicev1.DPUDeploymentSpec{
			DPUs: dpuservicev1.DPUs{
				Flavor:         ptr.To("someflavor"),
				NodeEffect:     provisioningv1.Action{NoEffect: ptr.To(true)},
				DPUSetStrategy: provisioningv1.DPUSetStrategy{Type: provisioningv1.OnDeleteStrategyType},
			},
			Services: map[string]dpuservicev1.DPUDeploymentServiceConfiguration{
				"someservice": {
					ServiceTemplate:      "sometemplate",
					ServiceConfiguration: "someconfiguration",
				},
			},
			ServiceChains: &dpuservicev1.ServiceChains{
				UpgradePolicy: dpuservicev1.UpgradePolicy{
					ApplyNodeEffect: ptr.To(false),
				},
				Switches: []dpuservicev1.DPUDeploymentSwitch{
					{
						Ports: []dpuservicev1.DPUDeploymentPort{
							{
								Service: &dpuservicev1.DPUDeploymentService{
									InterfaceName: "someinterface",
									Name:          "someservice",
								},
							},
						},
					},
				},
			},
		},
	}
}

func getMinimalDPUServiceConfiguration(namespace string) *dpuservicev1.DPUServiceConfiguration {
	serviceConfig := getMinimalDPUServiceConfigurationWithoutUpgradePolicy(namespace)
	serviceConfig.Spec.UpgradePolicy = dpuservicev1.UpgradePolicy{
		ApplyNodeEffect: ptr.To(false),
	}
	return serviceConfig
}

func getMinimalDPUServiceConfigurationWithoutUpgradePolicy(namespace string) *dpuservicev1.DPUServiceConfiguration {
	return &dpuservicev1.DPUServiceConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "someconfiguration",
			Namespace: namespace,
		},
		Spec: dpuservicev1.DPUServiceConfigurationSpec{
			DeploymentServiceName: "someservice",
			Interfaces: []dpuservicev1.ServiceInterfaceTemplate{
				{
					Name:    "someinterface",
					Network: "somenad",
				},
			},
		},
	}
}

func getMinimalDPUService(namespace string) *dpuservicev1.DPUService {
	return &dpuservicev1.DPUService{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-dpuservice",
			Namespace: namespace,
		},
		Spec: dpuservicev1.DPUServiceSpec{
			HelmChart: dpuservicev1.HelmChart{
				Source: dpuservicev1.ApplicationSource{
					RepoURL: "oci://example.com",
					Chart:   "test-chart",
					Version: "v1.0.0",
				},
			},
			Security: &dpuservicev1.DPUServiceSecurity{Privileged: ptr.To(false)},
		},
	}
}

func getMinimalDPUServiceTemplate(namespace string) *dpuservicev1.DPUServiceTemplate {
	return &dpuservicev1.DPUServiceTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sometemplate",
			Namespace: namespace,
		},
		Spec: dpuservicev1.DPUServiceTemplateSpec{
			DeploymentServiceName: "someservice",
			HelmChart: dpuservicev1.HelmChart{
				Source: dpuservicev1.ApplicationSource{
					RepoURL: "oci://example.com",
					Path:    "chart",
					Version: "v1.0.0",
				},
			},
		},
	}
}
