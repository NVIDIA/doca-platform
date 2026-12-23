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
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/webhooks"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Provisioning API Validation", func() {
	var testNs *corev1.Namespace

	BeforeEach(func() {
		testNs = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-api-validation-"}}
		Expect(testClient.Create(ctx, testNs)).To(Succeed())
		DeferCleanup(testClient.Delete, ctx, testNs)
	})

	Context("When checking the DPUSet API validations", func() {
		DescribeTable("Validates mutual exclusivity of deprecated and new selector fields", func(dpuSetSpec provisioningv1.DPUSetSpec, expectError bool) {
			dpuSet := getMinimalDPUSet(testNs.Name)
			dpuSet.Spec.DPUNodeSelector = dpuSetSpec.DPUNodeSelector
			//nolint:staticcheck // Testing backward compatibility with deprecated field
			dpuSet.Spec.DPUSelector = dpuSetSpec.DPUSelector
			dpuSet.Spec.DPUDeviceSelector = dpuSetSpec.DPUDeviceSelector
			err := testClient.Create(ctx, dpuSet)
			if expectError {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).ToNot(HaveOccurred())
			}
		},
			Entry("both dpuSelector and dpuDeviceSelector are specified",
				provisioningv1.DPUSetSpec{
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
				provisioningv1.DPUSetSpec{
					DPUSelector: map[string]string{
						"dpukey1": "dpuvalue1",
					},
				}, false),
			Entry("only dpuDeviceSelector is specified",
				provisioningv1.DPUSetSpec{
					DPUDeviceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"dpukey1": "dpuvalue1",
						},
					},
				}, false),
			Entry("neither dpuSelector nor dpuDeviceSelector is specified",
				provisioningv1.DPUSetSpec{}, false),
		)

		DescribeTable("Validates exactly one of bfb or blueFieldSoftware in DPUTemplateSpec",
			func(templateSpec provisioningv1.DPUTemplateSpec, expectError bool) {
				dpuSet := getMinimalDPUSet(testNs.Name)
				dpuSet.Spec.DPUTemplate.Spec = templateSpec
				err := testClient.Create(ctx, dpuSet)
				if expectError {
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("exactly one of bfb or blueFieldSoftware must be set"))
				} else {
					Expect(err).ToNot(HaveOccurred())
				}
			},
			Entry("both bfb and blueFieldSoftware are specified",
				provisioningv1.DPUTemplateSpec{
					BFB:               &provisioningv1.BFBReference{Name: "somebfb"},
					BlueFieldSoftware: &provisioningv1.BlueFieldSoftwareReference{Name: "somebfs"},
					DPUFlavor:         ptr.To("someflavor"),
					NodeEffect:        provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				}, true),
			Entry("only bfb is specified",
				provisioningv1.DPUTemplateSpec{
					BFB:        &provisioningv1.BFBReference{Name: "somebfb"},
					DPUFlavor:  ptr.To("someflavor"),
					NodeEffect: provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				}, false),
			Entry("only blueFieldSoftware is specified",
				provisioningv1.DPUTemplateSpec{
					BlueFieldSoftware: &provisioningv1.BlueFieldSoftwareReference{Name: "somebfs"},
					DPUFlavor:         ptr.To("someflavor"),
					NodeEffect:        provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				}, false),
			Entry("neither bfb nor blueFieldSoftware is specified",
				provisioningv1.DPUTemplateSpec{
					DPUFlavor:  ptr.To("someflavor"),
					NodeEffect: provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				}, true),
		)

		DescribeTable("Validates exactly one of dpuFlavor or dpuFlavorTemplate in DPUTemplateSpec",
			func(templateSpec provisioningv1.DPUTemplateSpec, expectError bool) {
				dpuSet := getMinimalDPUSet(testNs.Name)
				dpuSet.Spec.DPUTemplate.Spec = templateSpec
				err := testClient.Create(ctx, dpuSet)
				if expectError {
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("exactly one of dpuFlavor or dpuFlavorTemplate must be set"))
				} else {
					Expect(err).ToNot(HaveOccurred())
				}
			},
			Entry("both dpuFlavor and dpuFlavorTemplate are specified",
				provisioningv1.DPUTemplateSpec{
					BFB:               &provisioningv1.BFBReference{Name: "somebfb"},
					DPUFlavor:         ptr.To("someflavor"),
					DPUFlavorTemplate: ptr.To("sometemplate"),
					NodeEffect:        provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				}, true),
			Entry("only dpuFlavor is specified",
				provisioningv1.DPUTemplateSpec{
					BFB:        &provisioningv1.BFBReference{Name: "somebfb"},
					DPUFlavor:  ptr.To("someflavor"),
					NodeEffect: provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				}, false),
			Entry("only dpuFlavorTemplate is specified",
				provisioningv1.DPUTemplateSpec{
					BFB:               &provisioningv1.BFBReference{Name: "somebfb"},
					DPUFlavorTemplate: ptr.To("sometemplate"),
					NodeEffect:        provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				}, false),
			Entry("neither dpuFlavor nor dpuFlavorTemplate is specified",
				provisioningv1.DPUTemplateSpec{
					BFB:        &provisioningv1.BFBReference{Name: "somebfb"},
					NodeEffect: provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				}, true),
		)
	})

	Context("When checking the DPU API validations", func() {
		DescribeTable("Validates exactly one of bfb or blueFieldSoftware in DPUSpec",
			func(dpuSpec provisioningv1.DPUSpec, expectError bool) {
				dpu := getMinimalDPU(testNs.Name)
				dpu.Spec = dpuSpec
				err := testClient.Create(ctx, dpu)
				if expectError {
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("exactly one of bfb or blueFieldSoftware must be set"))
				} else {
					Expect(err).ToNot(HaveOccurred())
				}
			},
			Entry("both bfb and blueFieldSoftware are specified",
				provisioningv1.DPUSpec{
					BFB:               ptr.To("somebfb"),
					BlueFieldSoftware: ptr.To("somebfs"),
					DPUDeviceName:     "some-device",
					DPUNodeName:       "some-node",
					SerialNumber:      "SN123",
					DPUFlavor:         "someflavor",
					NodeEffect:        provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				}, true),
			Entry("only bfb is specified",
				provisioningv1.DPUSpec{
					BFB:           ptr.To("somebfb"),
					DPUDeviceName: "some-device",
					DPUNodeName:   "some-node",
					SerialNumber:  "SN123",
					DPUFlavor:     "someflavor",
					NodeEffect:    provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				}, false),
			Entry("only blueFieldSoftware is specified",
				provisioningv1.DPUSpec{
					BlueFieldSoftware: ptr.To("somebfs"),
					DPUDeviceName:     "some-device",
					DPUNodeName:       "some-node",
					SerialNumber:      "SN123",
					DPUFlavor:         "someflavor",
					NodeEffect:        provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				}, false),
			Entry("neither bfb nor blueFieldSoftware is specified",
				provisioningv1.DPUSpec{
					DPUDeviceName: "some-device",
					DPUNodeName:   "some-node",
					SerialNumber:  "SN123",
					DPUFlavor:     "someflavor",
					NodeEffect:    provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				}, true),
		)
	})

	Context("When checking the DPUFlavor API validations", func() {
		Context("Package validation", func() {
			It("should default package version match policy to AtLeast", func() {
				obj := getMinimalDPUFlavor(testNs.Name)
				obj.Spec.Packages = []provisioningv1.PackageSpec{
					{
						Name: "doca-extra",
						Version: &provisioningv1.PackageVersionSpec{
							Value: "1.2.3",
						},
						RepoFileRef: "/etc/apt/sources.list.d/doca.list",
					},
				}
				Expect(testClient.Create(ctx, obj)).To(Succeed())
				Expect(obj.Spec.Packages[0].Version.MatchPolicy).To(Equal(provisioningv1.PackageVersionMatchAtLeast))
			})

			It("should accept package version settings with exact match policy", func() {
				obj := getMinimalDPUFlavor(testNs.Name)
				obj.Spec.Packages = []provisioningv1.PackageSpec{
					{
						Name: "doca-extra",
						Version: &provisioningv1.PackageVersionSpec{
							Value:       "1.2.3",
							MatchPolicy: provisioningv1.PackageVersionMatchExact,
						},
					},
				}
				Expect(testClient.Create(ctx, obj)).To(Succeed())
			})

			It("should reject package settings without a name", func() {
				obj := getMinimalDPUFlavor(testNs.Name)
				obj.Spec.Packages = []provisioningv1.PackageSpec{{}}
				err := testClient.Create(ctx, obj)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(Or(
					ContainSubstring("Required value"),
					ContainSubstring("name"),
				))
			})

			DescribeTable("should reject invalid package version settings",
				func(version *provisioningv1.PackageVersionSpec) {
					obj := getMinimalDPUFlavor(testNs.Name)
					obj.Spec.Packages = []provisioningv1.PackageSpec{
						{
							Name:    "doca-extra",
							Version: version,
						},
					}
					err := testClient.Create(ctx, obj)
					Expect(err).To(HaveOccurred())
				},
				Entry("missing version value", &provisioningv1.PackageVersionSpec{}),
				Entry("invalid match policy", &provisioningv1.PackageVersionSpec{
					Value:       "1.2.3",
					MatchPolicy: provisioningv1.PackageVersionMatchPolicy("Latest"),
				}),
			)

			It("should reject duplicate package names", func() {
				obj := getMinimalDPUFlavor(testNs.Name)
				obj.Spec.Packages = []provisioningv1.PackageSpec{
					{Name: "doca-extra", Version: &provisioningv1.PackageVersionSpec{Value: "1.0.0"}},
					{Name: "doca-extra", RepoFileRef: "/etc/apt/sources.list.d/doca.list"},
				}
				err := testClient.Create(ctx, obj)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("package names must be unique"))
			})

			It("should accept multiple packages with distinct names", func() {
				obj := getMinimalDPUFlavor(testNs.Name)
				obj.Spec.Packages = []provisioningv1.PackageSpec{
					{Name: "doca-extra"},
					{Name: "doca-ofed"},
				}
				Expect(testClient.Create(ctx, obj)).To(Succeed())
			})
		})

		Context("SystemdService validation", func() {
			It("should reject duplicate systemd service names", func() {
				obj := getMinimalDPUFlavor(testNs.Name)
				obj.Spec.SystemdServices = []provisioningv1.SystemdServiceSpec{
					{Name: "doca-agent", Operation: provisioningv1.SystemdServiceStart},
					{Name: "doca-agent", Operation: provisioningv1.SystemdServiceEnable},
				}
				err := testClient.Create(ctx, obj)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("systemd service names must be unique"))
			})

			It("should accept multiple systemd services with distinct names", func() {
				obj := getMinimalDPUFlavor(testNs.Name)
				obj.Spec.SystemdServices = []provisioningv1.SystemdServiceSpec{
					{Name: "doca-agent", Operation: provisioningv1.SystemdServiceStart},
					{Name: "containerd", Operation: provisioningv1.SystemdServiceEnableAndStart},
				}
				Expect(testClient.Create(ctx, obj)).To(Succeed())
			})
		})

		Context("NVConfig validation", func() {
			// ✅ Valid Configurations
			Context("Valid Configurations", func() {
				It("should accept multiple port devices (p0 + p1)", func() {
					obj := getMinimalDPUFlavor(testNs.Name)
					p0 := "p0"
					p1 := "P1" // Test case-insensitive - uppercase is valid
					obj.Spec.NVConfig = []provisioningv1.NVConfig{
						{Device: &p0, Parameters: []string{"LINK_TYPE_P1=ETH", "NUM_OF_VFS=8"}},
						{Device: &p1, Parameters: []string{"LINK_TYPE_P1=IB"}},
					}
					Expect(testClient.Create(ctx, obj)).To(Succeed())
				})

				It("should accept wildcard/unspecified device", func() {
					obj := getMinimalDPUFlavor(testNs.Name)
					obj.Spec.NVConfig = []provisioningv1.NVConfig{
						{Parameters: []string{"SRIOV_EN=1"}}, // Nil device = wildcard
					}
					Expect(testClient.Create(ctx, obj)).To(Succeed())
				})

				It("should accept empty parameter value", func() {
					obj := getMinimalDPUFlavor(testNs.Name)
					dev := "p0"
					obj.Spec.NVConfig = []provisioningv1.NVConfig{
						{Device: &dev, Parameters: []string{"FLAG="}}, // Empty value OK
					}
					Expect(testClient.Create(ctx, obj)).To(Succeed())
				})

				It("should accept force on a wildcard entry", func() {
					obj := getMinimalDPUFlavor(testNs.Name)
					obj.Spec.NVConfig = []provisioningv1.NVConfig{
						{Parameters: []string{"ADVANCED_PCI_SETTINGS=1", "MAX_ACC_OUT_READ=44"}, Force: ptr.To(true)},
					}
					Expect(testClient.Create(ctx, obj)).To(Succeed())

					created := &provisioningv1.DPUFlavor{}
					Expect(testClient.Get(ctx, client.ObjectKeyFromObject(obj), created)).To(Succeed())
					Expect(created.Spec.NVConfig[0].Force).To(HaveValue(BeTrue()))
				})

				It("should accept force per port and keep the ports independent", func() {
					obj := getMinimalDPUFlavor(testNs.Name)
					obj.Spec.NVConfig = []provisioningv1.NVConfig{
						{Device: ptr.To("p0"), Parameters: []string{"ADVANCED_PCI_SETTINGS=1"}, Force: ptr.To(true)},
						{Device: ptr.To("p1"), Parameters: []string{"LINK_TYPE_P1=ETH"}},
					}
					Expect(testClient.Create(ctx, obj)).To(Succeed())

					created := &provisioningv1.DPUFlavor{}
					Expect(testClient.Get(ctx, client.ObjectKeyFromObject(obj), created)).To(Succeed())
					Expect(created.Spec.NVConfig[0].Force).To(HaveValue(BeTrue()))
					// Unset must stay unset rather than being defaulted to false by the API server.
					Expect(created.Spec.NVConfig[1].Force).To(BeNil())
				})

				It("should leave force unset when omitted", func() {
					obj := getMinimalDPUFlavor(testNs.Name)
					obj.Spec.NVConfig = []provisioningv1.NVConfig{
						{Parameters: []string{"SRIOV_EN=1"}},
					}
					Expect(testClient.Create(ctx, obj)).To(Succeed())

					created := &provisioningv1.DPUFlavor{}
					Expect(testClient.Get(ctx, client.ObjectKeyFromObject(obj), created)).To(Succeed())
					Expect(created.Spec.NVConfig[0].Force).To(BeNil())
				})

				It("should accept force under hostNetworkInterfaceConfigs even though it is inert there", func() {
					// NVConfig is shared with NetworkInterfaceConfig, so the schema carries force in
					// both places. Nothing reads it under hostNetworkInterfaceConfigs; this pins the
					// schema behavior so a future guard is a deliberate change, not a surprise.
					obj := getMinimalDPUFlavor(testNs.Name)
					obj.Spec.HostNetworkInterfaceConfigs = []provisioningv1.NetworkInterfaceConfig{
						{
							PortNumber: 0,
							NVConfig:   &provisioningv1.NVConfig{Parameters: []string{"SRIOV_EN=1"}, Force: ptr.To(true)},
						},
					}
					Expect(testClient.Create(ctx, obj)).To(Succeed())
				})
			})

			// ❌ Invalid Configurations
			Context("Invalid Configurations", func() {
				DescribeTable("should reject invalid device values",
					func(name string, nvconfig []provisioningv1.NVConfig, expectedErr string) {
						obj := getMinimalDPUFlavor(testNs.Name)
						obj.Name = name
						obj.Spec.NVConfig = nvconfig
						err := testClient.Create(ctx, obj)
						Expect(err).To(HaveOccurred())
						Expect(err.Error()).To(ContainSubstring(expectedErr))
					},
					// nvconfig.device is a pattern (*, p0/p1, or B<n>p0/B<n>p1) capped at 16 characters.
					Entry("invalid PCI address (no longer supported)", "cel-invalid-pci", []provisioningv1.NVConfig{
						{Device: ptr.To("0000:b1:00.0"), Parameters: []string{"KEY=VAL"}},
					}, "should match"),
					Entry("invalid MST path (no longer supported)", "cel-invalid-mst", []provisioningv1.NVConfig{
						{Device: ptr.To("/dev/mst/mt4129_pciconf0"), Parameters: []string{"KEY=VAL"}},
					}, "may not be more than 16 bytes"),
					Entry("invalid port identifier (p2)", "cel-invalid-port", []provisioningv1.NVConfig{
						{Device: ptr.To("p2"), Parameters: []string{"KEY=VAL"}},
					}, "should match"),
				)

				It("should allow adding force to an existing flavor", func() {
					// nvconfig is config-only and may be updated in place.
					obj := getMinimalDPUFlavor(testNs.Name)
					obj.Name = "cel-force-mutable"
					obj.Spec.NVConfig = []provisioningv1.NVConfig{
						{Parameters: []string{"ADVANCED_PCI_SETTINGS=1"}},
					}
					Expect(testClient.Create(ctx, obj)).To(Succeed())

					created := &provisioningv1.DPUFlavor{}
					Expect(testClient.Get(ctx, client.ObjectKeyFromObject(obj), created)).To(Succeed())
					created.Spec.NVConfig[0].Force = ptr.To(true)
					Expect(testClient.Update(ctx, created)).To(Succeed())
				})

				It("should reject wildcard mixed with specific devices", func() {
					obj := getMinimalDPUFlavor(testNs.Name)
					obj.Name = "cel-wildcard-exclusivity"
					obj.Spec.NVConfig = []provisioningv1.NVConfig{
						{Device: ptr.To("*"), Parameters: []string{"GLOBAL=1"}},
						{Device: ptr.To("p0"), Parameters: []string{"SPECIFIC=1"}},
					}
					err := testClient.Create(ctx, obj)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("must be the only"))
				})

				DescribeTable("should reject duplicate devices",
					func(name string, nvconfig []provisioningv1.NVConfig) {
						obj := getMinimalDPUFlavor(testNs.Name)
						obj.Name = name
						obj.Spec.NVConfig = nvconfig
						err := testClient.Create(ctx, obj)
						Expect(err).To(HaveOccurred())
						Expect(err.Error()).To(ContainSubstring("must be unique"))
					},
					Entry("duplicate port p0 (case-insensitive)", "cel-dup-p0", []provisioningv1.NVConfig{
						{Device: ptr.To("p0"), Parameters: []string{"PARAM1=A"}},
						{Device: ptr.To("P0"), Parameters: []string{"PARAM2=B"}}, // Should be rejected (same as p0)
					}),
					Entry("duplicate wildcard (nil + explicit)", "cel-dup-wildcard", []provisioningv1.NVConfig{
						{Parameters: []string{"PARAM1=A"}},                      // nil = *
						{Device: ptr.To("*"), Parameters: []string{"PARAM2=B"}}, // explicit *
					}),
				)

				DescribeTable("should reject invalid parameter formats",
					func(name string, nvconfig []provisioningv1.NVConfig) {
						obj := getMinimalDPUFlavor(testNs.Name)
						obj.Name = name
						obj.Spec.NVConfig = nvconfig
						err := testClient.Create(ctx, obj)
						Expect(err).To(HaveOccurred())
						Expect(err.Error()).To(Or(
							ContainSubstring("pattern"),
							ContainSubstring("should match"),
						))
					},
					Entry("missing equals", "cel-no-equals", []provisioningv1.NVConfig{
						{Device: ptr.To("p0"), Parameters: []string{"INVALID"}},
					}),
					Entry("empty key", "cel-empty-key", []provisioningv1.NVConfig{
						{Device: ptr.To("p0"), Parameters: []string{"=value"}},
					}),
					Entry("spaces in parameter", "cel-spaces", []provisioningv1.NVConfig{
						{Device: ptr.To("p1"), Parameters: []string{"KEY = VALUE"}},
					}),
				)

				// Note: nvconfig MaxItems=8 bounds the list. Uniqueness is enforced per device
				// (case-insensitive), so the number of entries is capped by the number of distinct
				// device selectors (*, p0/p1, and B<n>p0/B<n>p1 on CMX).
			})

			DescribeTable("validates the maximum number of parameters",
				func(name string, parameterCount int, expectError bool) {
					obj := getMinimalDPUFlavor(testNs.Name)
					obj.Name = name
					params := make([]string, parameterCount)
					for i := range params {
						params[i] = fmt.Sprintf("PARAM%d=value", i)
					}
					obj.Spec.NVConfig = []provisioningv1.NVConfig{
						{Device: ptr.To("p0"), Parameters: params},
					}

					err := testClient.Create(ctx, obj)
					if expectError {
						Expect(err).To(HaveOccurred())
						Expect(err.Error()).To(Or(
							ContainSubstring("maxItems"),
							ContainSubstring("Too many"), // Capital T!
						))
						return
					}
					Expect(err).ToNot(HaveOccurred())
				},
				Entry("accepts exactly 64 parameters", "cel-maxitems-params-64", 64, false),
				Entry("rejects exactly 65 parameters", "cel-maxitems-params-65", 65, true),
			)
		})

		DescribeTable("Validates the ServiceReadiness gate enum",
			func(serviceReadiness *provisioningv1.ServiceReadiness, expectError bool) {
				obj := getMinimalDPUFlavor(testNs.Name)
				obj.Spec.ServiceReadiness = serviceReadiness
				err := testClient.Create(ctx, obj)
				if expectError {
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(Or(
						ContainSubstring("Unsupported value"),
						ContainSubstring("supported values"),
					))
				} else {
					Expect(err).ToNot(HaveOccurred())
				}
			},
			Entry("DPUServiceCriticalPodsReady is accepted", &provisioningv1.ServiceReadiness{
				Gate: provisioningv1.GateDPUServiceCriticalPodsReady,
			}, false),
			Entry("OperationalReady is accepted", &provisioningv1.ServiceReadiness{
				Gate: provisioningv1.GateOperationalReady,
			}, false),
			// Both the block and the gate inside it are optional, so these mean "do not wait"
			// rather than being invalid. Gate is a non-pointer string with omitempty, so an empty
			// gate is serialized away and is indistinguishable from an absent one.
			Entry("an empty serviceReadiness block is accepted", &provisioningv1.ServiceReadiness{}, false),
			Entry("an absent serviceReadiness block is accepted", nil, false),
			Entry("a gate outside the enum is rejected", &provisioningv1.ServiceReadiness{
				Gate: provisioningv1.ServiceReadinessGate("NodeProblemsReady"),
			}, true),
		)

		Context("DMSBlueprint and NicConfigurations validation", func() {
			It("rejects invalid dmsBlueprint and nicConfigurations combinations via CEL", func() {
				// nicConfigurations and ewNicConfigurations are mutually exclusive.
				obj := getMinimalDPUFlavor(testNs.Name)
				obj.Spec.NicConfigurations = []provisioningv1.NicConfiguration{
					{
						Selector: provisioningv1.NicSelector{
							Role: provisioningv1.NicRoleEW,
						},
						NumVfs:   1,
						LinkType: provisioningv1.LinkTypeEthernet,
					},
				}
				obj.Spec.EWNicConfigurations = []provisioningv1.NicConfiguration{
					{
						NumVfs:   1,
						LinkType: provisioningv1.LinkTypeEthernet,
					},
				}
				Expect(testClient.Create(ctx, obj)).To(MatchError(ContainSubstring("nicConfigurations and deprecated ewNicConfigurations are mutually exclusive")))

				// dmsBlueprint and spectrumXOptimized (enabled: true) are mutually exclusive.
				obj = getMinimalDPUFlavor(testNs.Name)
				obj.Spec.DMSBlueprint = provisioningv1.DMSBlueprintSpec{
					BlueprintRef: provisioningv1.BlueprintConfigMapRef{
						Name: "spcx-blueprints-r1",
					},
					Profile: "ra22-SPX_Multiplane",
				}
				obj.Spec.EWNicConfigurations = []provisioningv1.NicConfiguration{
					{
						NumVfs:   1,
						LinkType: provisioningv1.LinkTypeEthernet,
						SpectrumXOptimized: &provisioningv1.SpectrumXOptimizedSpec{
							Enabled: true,
							Version: "RA2.2",
						},
					},
				}
				Expect(testClient.Create(ctx, obj)).To(MatchError(ContainSubstring("dmsBlueprint and ewNicConfigurations[].spectrumXOptimized")))

				// dmsBlueprint with Infiniband E/W linkType is rejected.
				obj = getMinimalDPUFlavor(testNs.Name)
				obj.Spec.DMSBlueprint = provisioningv1.DMSBlueprintSpec{
					BlueprintRef: provisioningv1.BlueprintConfigMapRef{
						Name: "spcx-blueprints-r1",
					},
					Profile: "ra22-SPX_Multiplane",
				}
				obj.Spec.NicConfigurations = []provisioningv1.NicConfiguration{
					{
						Selector: provisioningv1.NicSelector{
							Role: provisioningv1.NicRoleEW,
						},
						NumVfs:   1,
						LinkType: provisioningv1.LinkTypeInfiniband,
					},
				}
				Expect(testClient.Create(ctx, obj)).To(MatchError(ContainSubstring("require linkType=='Ethernet'")))

				// dmsBlueprint rejects deployment_mode in parameters.
				obj = getMinimalDPUFlavor(testNs.Name)
				obj.Spec.DMSBlueprint = provisioningv1.DMSBlueprintSpec{
					BlueprintRef: provisioningv1.BlueprintConfigMapRef{
						Name: "spcx-blueprints-r1",
					},
					Profile: "ra22-SPX_Multiplane",
					Parameters: map[string]string{
						"deployment_mode": "bare-metal",
					},
				}
				Expect(testClient.Create(ctx, obj)).To(MatchError(ContainSubstring("deployment_mode")))

				// nicConfigurations requires selector.
				obj = getMinimalDPUFlavor(testNs.Name)
				obj.Spec.NicConfigurations = []provisioningv1.NicConfiguration{
					{
						NumVfs:   1,
						LinkType: provisioningv1.LinkTypeEthernet,
					},
				}
				Expect(testClient.Create(ctx, obj)).To(MatchError(ContainSubstring("selector is required for each nicConfigurations entry")))

				// nicConfigurations forbids spectrumXOptimized.
				obj = getMinimalDPUFlavor(testNs.Name)
				obj.Spec.NicConfigurations = []provisioningv1.NicConfiguration{
					{
						Selector: provisioningv1.NicSelector{
							Role: provisioningv1.NicRoleEW,
						},
						NumVfs:   1,
						LinkType: provisioningv1.LinkTypeEthernet,
						SpectrumXOptimized: &provisioningv1.SpectrumXOptimizedSpec{
							Enabled: true,
							Version: "RA2.2",
						},
					},
				}
				Expect(testClient.Create(ctx, obj)).To(MatchError(ContainSubstring("spectrumXOptimized is not allowed in nicConfigurations")))

				// nicConfigurations allows at most one role=='ew' entry in this release.
				obj = getMinimalDPUFlavor(testNs.Name)
				obj.Spec.NicConfigurations = []provisioningv1.NicConfiguration{
					{
						Selector: provisioningv1.NicSelector{
							Role: provisioningv1.NicRoleEW,
						},
						NumVfs:   1,
						LinkType: provisioningv1.LinkTypeEthernet,
					},
					{
						Selector: provisioningv1.NicSelector{
							Role: provisioningv1.NicRoleEW,
						},
						NumVfs:   2,
						LinkType: provisioningv1.LinkTypeEthernet,
					},
				}
				Expect(testClient.Create(ctx, obj)).To(MatchError(ContainSubstring("at most one nicConfigurations entry with selector.role=='ew' is supported")))

				// Only role=='ew' is supported in this release.
				obj = getMinimalDPUFlavor(testNs.Name)
				obj.Spec.NicConfigurations = []provisioningv1.NicConfiguration{
					{
						Selector: provisioningv1.NicSelector{
							Role: provisioningv1.NicRole("ns"),
						},
						NumVfs:   1,
						LinkType: provisioningv1.LinkTypeEthernet,
					},
				}
				Expect(testClient.Create(ctx, obj)).To(MatchError(Or(
					ContainSubstring("Unsupported value"),
					ContainSubstring("supported values"),
				)))

				// Deprecated ewNicConfigurations forbids selector.
				obj = getMinimalDPUFlavor(testNs.Name)
				obj.Spec.EWNicConfigurations = []provisioningv1.NicConfiguration{
					{
						Selector: provisioningv1.NicSelector{
							Role: provisioningv1.NicRoleEW,
						},
						NumVfs:   1,
						LinkType: provisioningv1.LinkTypeEthernet,
					},
				}
				Expect(testClient.Create(ctx, obj)).To(MatchError(ContainSubstring("selector is not allowed in deprecated ewNicConfigurations")))
			})

			It("accepts valid dmsBlueprint and nicConfigurations combinations via CEL", func() {
				// dmsBlueprint with networkBay (omitted linkType) and numVfs > 1 is allowed.
				obj := getMinimalDPUFlavor(testNs.Name)
				obj.Spec.DMSBlueprint = provisioningv1.DMSBlueprintSpec{
					BlueprintRef: provisioningv1.BlueprintConfigMapRef{
						Name: "spcx-blueprints-r1",
					},
					Profile: "ra22-SPX_Multiplane",
				}
				obj.Spec.NicConfigurations = []provisioningv1.NicConfiguration{
					{
						Selector: provisioningv1.NicSelector{
							Role: provisioningv1.NicRoleEW,
						},
						NumVfs: 4,
						NetworkBay: &provisioningv1.NetworkBaySpec{
							Conf: "nb-conf",
						},
					},
				}
				Expect(testClient.Create(ctx, obj)).To(Succeed())

				// dmsBlueprint with legacy spectrumXOptimized.enabled=false is allowed.
				obj = getMinimalDPUFlavor(testNs.Name)
				obj.Spec.DMSBlueprint = provisioningv1.DMSBlueprintSpec{
					BlueprintRef: provisioningv1.BlueprintConfigMapRef{
						Name: "spcx-blueprints-r1",
					},
					Profile: "ra22-SPX_Multiplane",
				}
				obj.Spec.EWNicConfigurations = []provisioningv1.NicConfiguration{
					{
						NumVfs:   1,
						LinkType: provisioningv1.LinkTypeEthernet,
						SpectrumXOptimized: &provisioningv1.SpectrumXOptimizedSpec{
							Enabled: false,
							Version: "RA2.2",
						},
					},
				}
				Expect(testClient.Create(ctx, obj)).To(Succeed())
			})

			It("enforces write-once CEL rule on spec.dmsBlueprint", func() {
				obj := getMinimalDPUFlavor(testNs.Name)
				Expect(testClient.Create(ctx, obj)).To(Succeed())

				orig := obj.DeepCopy()
				obj.Spec.DMSBlueprint = provisioningv1.DMSBlueprintSpec{
					BlueprintRef: provisioningv1.BlueprintConfigMapRef{
						Name: "spcx-blueprints-r1",
					},
					Profile: "ra22-SPX_Multiplane",
				}
				Expect(testClient.Patch(ctx, obj, client.MergeFrom(orig))).To(Succeed())

				origSet := obj.DeepCopy()
				obj.Spec.DMSBlueprint.Profile = "other-profile"
				Expect(testClient.Patch(ctx, obj, client.MergeFrom(origSet))).To(MatchError(ContainSubstring("dmsBlueprint is immutable once set")))

				cleared := origSet.DeepCopy()
				cleared.Spec.DMSBlueprint = provisioningv1.DMSBlueprintSpec{}
				Expect(testClient.Patch(ctx, cleared, client.MergeFrom(origSet))).To(MatchError(ContainSubstring("dmsBlueprint is immutable once set")))
			})
		})
	})

	Context("When checking the DPUFlavorTemplate API validations", func() {
		It("should accept a 63-character name", func() {
			obj := getMinimalDPUFlavorTemplate(testNs.Name)
			obj.GenerateName = ""
			obj.Name = strings.Repeat("a", 63)
			Expect(testClient.Create(ctx, obj)).To(Succeed())
		})

		DescribeTable("should reject names longer than 63 characters", func(name string) {
			Expect(len(name)).To(BeNumerically(">", 63))
			obj := getMinimalDPUFlavorTemplate(testNs.Name)
			obj.GenerateName = ""
			obj.Name = name
			Expect(testClient.Create(ctx, obj)).To(MatchError(ContainSubstring("name length can't be bigger than 63 chars")))
		},
			Entry("at 64 characters", strings.Repeat("a", 64)),
			Entry("with a version suffix", "bf4-blackstone-0111-hideport-servicereadiness-template-v30.0.0-684c268a-stable"),
		)

		It("allows label and finalizer patches on a pre-existing DPUFlavorTemplate with a long name", func() {
			obj := getMinimalDPUFlavorTemplate(testNs.Name)
			obj.GenerateName = ""
			obj.Name = strings.Repeat("a", 64)

			By("creating a template before the name length rule takes effect", func() {
				scheme := runtime.NewScheme()
				Expect(apiextensionsv1.AddToScheme(scheme)).To(Succeed())
				crdClient, err := client.New(cfg, client.Options{Scheme: scheme})
				Expect(err).NotTo(HaveOccurred())

				crd := &apiextensionsv1.CustomResourceDefinition{}
				key := client.ObjectKey{Name: "dpuflavortemplates.provisioning.dpu.nvidia.com"}
				Expect(crdClient.Get(ctx, key, crd)).To(Succeed())
				relaxed := crd.DeepCopy()
				schema := relaxed.Spec.Versions[0].Schema.OpenAPIV3Schema
				schema.XValidations = slices.DeleteFunc(schema.XValidations, func(rule apiextensionsv1.ValidationRule) bool {
					return strings.Contains(rule.Rule, "self.metadata.name.size()")
				})
				restore := client.MergeFrom(relaxed.DeepCopy())
				Expect(crdClient.Patch(ctx, relaxed, client.MergeFrom(crd))).To(Succeed())
				defer func() {
					Expect(crdClient.Patch(ctx, crd, restore)).To(Succeed())
				}()

				// The API server recompiles CEL rules asynchronously.
				Eventually(func() error {
					return testClient.Create(ctx, obj)
				}).Should(Succeed())
			})

			By("waiting for the restored rule to reject new oversized names")
			Eventually(func() error {
				probe := getMinimalDPUFlavorTemplate(testNs.Name)
				probe.GenerateName = ""
				probe.Name = strings.Repeat("b", 64)
				return testClient.Create(ctx, probe, client.DryRunAll)
			}).Should(MatchError(ContainSubstring("name length can't be bigger than 63 chars")))

			By("adding and removing the dependency label and finalizer")
			base := obj.DeepCopy()
			obj.Labels = map[string]string{"example.com/dependent": "true"}
			obj.Finalizers = []string{"example.com/protect"}
			Expect(testClient.Patch(ctx, obj, client.MergeFrom(base))).To(Succeed())

			base = obj.DeepCopy()
			obj.Labels = nil
			obj.Finalizers = nil
			Expect(testClient.Patch(ctx, obj, client.MergeFrom(base))).To(Succeed())
		})

		It("should accept a DPUFlavorTemplate with a non-empty template", func() {
			Expect(testClient.Create(ctx, getMinimalDPUFlavorTemplate(testNs.Name))).To(Succeed())
		})

		It("should reject a DPUFlavorTemplate with an empty template", func() {
			obj := getMinimalDPUFlavorTemplate(testNs.Name)
			obj.Spec.Template = ""
			err := testClient.Create(ctx, obj)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Or(
				ContainSubstring("should be at least 1 chars long"),
				ContainSubstring("template"),
			))
		})

		It("should accept dpuResources and systemReservedResources and round-trip them", func() {
			obj := getMinimalDPUFlavorTemplate(testNs.Name)
			obj.Spec.DPUResources = corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
			}
			obj.Spec.SystemReservedResources = corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			}
			Expect(testClient.Create(ctx, obj)).To(Succeed())

			refetched := &provisioningv1.DPUFlavorTemplate{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(obj), refetched)).To(Succeed())
			Expect(refetched.Spec.DPUResources).To(HaveKey(corev1.ResourceCPU))
			Expect(refetched.Spec.DPUResources).To(HaveKey(corev1.ResourceMemory))
			Expect(refetched.Spec.SystemReservedResources).To(HaveKey(corev1.ResourceMemory))
		})
	})

	Context("When checking the DPUDevice spec.values field", func() {
		It("does not require spec.values on Create (omitempty)", func() {
			device := getMinimalDPUDevice(testNs.Name)
			Expect(testClient.Create(ctx, device)).To(Succeed())
			Expect(device.Spec.Values).To(BeNil())
		})

		It("accepts an arbitrary JSON object in spec.values", func() {
			device := getMinimalDPUDevice(testNs.Name)
			device.Spec.Values = &runtime.RawExtension{Raw: []byte(`{"mtu":1500,"hugepages":3072}`)}
			Expect(testClient.Create(ctx, device)).To(Succeed())

			refetched := &provisioningv1.DPUDevice{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(device), refetched)).To(Succeed())
			Expect(refetched.Spec.Values).NotTo(BeNil())
			Expect(string(refetched.Spec.Values.Raw)).To(ContainSubstring("mtu"))
		})
	})

	Context("When checking the DPUDevice spec.serialNumber field", func() {
		It("does not require spec.serialNumber on Create", func() {
			device := getMinimalDPUDevice(testNs.Name)
			device.Spec.SerialNumber = ""
			Expect(testClient.Create(ctx, device)).To(Succeed())
		})

		It("rejects an explicitly empty spec.serialNumber", func() {
			// The typed client omits an empty serial number, so send it unstructured.
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(provisioningv1.GroupVersion.WithKind("DPUDevice"))
			u.SetGenerateName("dpudevice-test-")
			u.SetNamespace(testNs.Name)
			Expect(unstructured.SetNestedField(u.Object, "", "spec", "serialNumber")).To(Succeed())
			Expect(testClient.Create(ctx, u)).NotTo(Succeed())
		})

		It("allows setting spec.serialNumber once, but not changing or removing it", func() {
			device := getMinimalDPUDevice(testNs.Name)
			device.Spec.SerialNumber = ""
			Expect(testClient.Create(ctx, device)).To(Succeed())

			Expect(patchDPUDevice(device, func() { device.Spec.SerialNumber = "MT25066004C7" })).To(Succeed())
			Expect(patchDPUDevice(device, func() { device.Spec.SerialNumber = "MT25066004C8" })).
				To(MatchError(ContainSubstring("Serial Number is immutable")))
			Expect(patchDPUDevice(device, func() { device.Spec.SerialNumber = "" })).
				To(MatchError(ContainSubstring("cannot be removed once set")))

			// Removing the whole spec removes the serial number with it.
			u := &unstructured.Unstructured{}
			u.SetGroupVersionKind(provisioningv1.GroupVersion.WithKind("DPUDevice"))
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(device), u)).To(Succeed())
			base := u.DeepCopy()
			unstructured.RemoveNestedField(u.Object, "spec")
			Expect(testClient.Patch(ctx, u, client.MergeFrom(base))).To(MatchError(ContainSubstring("cannot be removed once set")))
		})

		It("requires spec.serialNumber to match status.serialNumber", func() {
			device := getMinimalDPUDevice(testNs.Name)
			device.Spec.SerialNumber = ""
			Expect(testClient.Create(ctx, device)).To(Succeed())
			Expect(patchDPUDeviceStatus(device, func() { device.Status.SerialNumber = ptr.To("MT25066004C7") })).To(Succeed())

			Expect(patchDPUDevice(device, func() { device.Spec.SerialNumber = "MT25066004C8" })).
				To(MatchError(ContainSubstring("must match the serial number discovered")))
			Expect(patchDPUDevice(device, func() { device.Spec.SerialNumber = "MT25066004C7" })).To(Succeed())

			// The same rule guards the status.
			Expect(patchDPUDeviceStatus(device, func() { device.Status.SerialNumber = ptr.To("MT25066004C8") })).
				To(MatchError(ContainSubstring("must match the serial number discovered")))
		})
	})

	// Status.RebootMethod is the aggregated reboot-method marker.
	// These tests enforce the API contract: status subresource semantics
	// (no spec-side update), optional on Create, and enum-validated values.
	Context("When checking the DPUNode Status.RebootMethod field", func() {
		It("does not require Status.RebootMethod on Create (omitempty)", func() {
			node := getMinimalDPUNode(testNs.Name)
			Expect(testClient.Create(ctx, node)).To(Succeed())
			Expect(node.Status.RebootMethod).To(BeNil())
		})

		It("ignores Status.RebootMethod on a non-status Update (status subresource)", func() {
			node := getMinimalDPUNode(testNs.Name)
			Expect(testClient.Create(ctx, node)).To(Succeed())

			node.Status.RebootMethod = ptr.To(provisioningv1.RebootMethodPowerCycle)
			Expect(testClient.Update(ctx, node)).To(Succeed())

			refetched := &provisioningv1.DPUNode{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(node), refetched)).To(Succeed())
			Expect(refetched.Status.RebootMethod).To(BeNil(), "non-status Update must not stamp Status.RebootMethod")
		})

		It("accepts the field via the status subresource", func() {
			node := getMinimalDPUNode(testNs.Name)
			Expect(testClient.Create(ctx, node)).To(Succeed())

			node.Status.RebootMethod = ptr.To(provisioningv1.RebootMethodPowerCycle)
			Expect(testClient.Status().Update(ctx, node)).To(Succeed())

			refetched := &provisioningv1.DPUNode{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(node), refetched)).To(Succeed())
			Expect(refetched.Status.RebootMethod).NotTo(BeNil())
			Expect(*refetched.Status.RebootMethod).To(Equal(provisioningv1.RebootMethodPowerCycle))
		})

		It("rejects Status.RebootMethod values outside the RebootMethodType enum", func() {
			node := getMinimalDPUNode(testNs.Name)
			Expect(testClient.Create(ctx, node)).To(Succeed())

			bogus := provisioningv1.RebootMethodType("BogusUserValue")
			node.Status.RebootMethod = &bogus
			err := testClient.Status().Update(ctx, node)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Or(
				ContainSubstring("supported values"),
				ContainSubstring("Unsupported value"),
			))
		})
	})

	Context("When checking the DPUDevice Status.PSID field", func() {
		It("does not require Status.PSID on Create (omitempty)", func() {
			device := getMinimalDPUDevice(testNs.Name)
			Expect(testClient.Create(ctx, device)).To(Succeed())
			Expect(device.Status.PSID).To(BeNil())
		})

		It("accepts a valid PSID via the status subresource", func() {
			device := getMinimalDPUDevice(testNs.Name)
			Expect(testClient.Create(ctx, device)).To(Succeed())

			device.Status.PSID = ptr.To("MT25066004C7")
			Expect(testClient.Status().Update(ctx, device)).To(Succeed())

			refetched := &provisioningv1.DPUDevice{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(device), refetched)).To(Succeed())
			Expect(refetched.Status.PSID).NotTo(BeNil())
			Expect(*refetched.Status.PSID).To(Equal("MT25066004C7"))
		})

		It("accepts Status.PSID values without a CRD pattern (vendor-agnostic)", func() {
			device := getMinimalDPUDevice(testNs.Name)
			Expect(testClient.Create(ctx, device)).To(Succeed())

			device.Status.PSID = ptr.To("N/A")
			Expect(testClient.Status().Update(ctx, device)).To(Succeed())

			refetched := &provisioningv1.DPUDevice{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(device), refetched)).To(Succeed())
			Expect(refetched.Status.PSID).NotTo(BeNil())
			Expect(*refetched.Status.PSID).To(Equal("N/A"))
		})
	})

	Context("When checking the DPUDevice PSID label", func() {
		const dpuDevicePSIDLabel = "provisioning.dpu.nvidia.com/dpudevice-psid"

		It("rejects label values that are not valid Kubernetes label values", func() {
			device := getMinimalDPUDevice(testNs.Name)
			Expect(testClient.Create(ctx, device)).To(Succeed())

			device.Labels = map[string]string{
				dpuDevicePSIDLabel: "N/A",
			}
			err := testClient.Update(ctx, device)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(And(
				ContainSubstring("metadata.labels"),
				ContainSubstring("N/A"),
			))
		})

		It("accepts a valid PSID label value", func() {
			device := getMinimalDPUDevice(testNs.Name)
			Expect(testClient.Create(ctx, device)).To(Succeed())

			device.Labels = map[string]string{
				dpuDevicePSIDLabel: "MT25066004C7",
			}
			Expect(testClient.Update(ctx, device)).To(Succeed())

			refetched := &provisioningv1.DPUDevice{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(device), refetched)).To(Succeed())
			Expect(refetched.Labels).To(HaveKeyWithValue(dpuDevicePSIDLabel, "MT25066004C7"))
		})
	})

	// Status.IdentityMode is immutable once set and enum-validated: an immutable record of which
	// authentication mechanism the DPU Agent uses, set exactly once from the empty value.
	Context("When checking the DPU Status.IdentityMode field", func() {
		It("does not require IdentityMode on Create (omitempty)", func() {
			dpu := getMinimalDPU(testNs.Name)
			Expect(testClient.Create(ctx, dpu)).To(Succeed())
			Expect(dpu.Status.IdentityMode).To(BeNil())
		})

		It("accepts a stamp from unset to a valid value via the status subresource", func() {
			dpu := getMinimalDPU(testNs.Name)
			Expect(testClient.Create(ctx, dpu)).To(Succeed())

			dpu.Status.IdentityMode = ptr.To(provisioningv1.IdentityModeSpiffe)
			Expect(testClient.Status().Update(ctx, dpu)).To(Succeed())

			refetched := &provisioningv1.DPU{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpu), refetched)).To(Succeed())
			Expect(refetched.Status.IdentityMode).NotTo(BeNil())
			Expect(*refetched.Status.IdentityMode).To(Equal(provisioningv1.IdentityModeSpiffe))
		})

		It("rejects re-stamping a different value (immutable once set)", func() {
			dpu := getMinimalDPU(testNs.Name)
			Expect(testClient.Create(ctx, dpu)).To(Succeed())

			dpu.Status.IdentityMode = ptr.To(provisioningv1.IdentityModeSpiffe)
			Expect(testClient.Status().Update(ctx, dpu)).To(Succeed())

			refetched := &provisioningv1.DPU{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpu), refetched)).To(Succeed())
			refetched.Status.IdentityMode = ptr.To(provisioningv1.IdentityModeBootstrapToken)
			err := testClient.Status().Update(ctx, refetched)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("identityMode is immutable once set"))
		})

		It("rejects clearing identityMode after stamp (immutable once set)", func() {
			dpu := getMinimalDPU(testNs.Name)
			Expect(testClient.Create(ctx, dpu)).To(Succeed())

			dpu.Status.IdentityMode = ptr.To(provisioningv1.IdentityModeSpiffe)
			Expect(testClient.Status().Update(ctx, dpu)).To(Succeed())

			refetched := &provisioningv1.DPU{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(dpu), refetched)).To(Succeed())
			refetched.Status.IdentityMode = nil
			err := testClient.Status().Update(ctx, refetched)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("identityMode is immutable once set"))
		})

		It("rejects values outside the IdentityMode enum", func() {
			dpu := getMinimalDPU(testNs.Name)
			Expect(testClient.Create(ctx, dpu)).To(Succeed())

			dpu.Status.IdentityMode = ptr.To(provisioningv1.IdentityMode("bogus"))
			err := testClient.Status().Update(ctx, dpu)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Or(
				ContainSubstring("Unsupported value"),
				ContainSubstring("supported values"),
			))
		})
	})

	Context("When checking the DPU AgentStatus.Spiffe.LastProbeMessage field", func() {
		It("accepts a 256-char message via the status subresource", func() {
			dpu := getMinimalDPU(testNs.Name)
			Expect(testClient.Create(ctx, dpu)).To(Succeed())

			dpu.Status.AgentStatus = &provisioningv1.AgentStatus{
				Spiffe: &provisioningv1.SpiffeStatus{
					LastProbeMessage: ptr.To(strings.Repeat("a", 256)),
				},
			}
			Expect(testClient.Status().Update(ctx, dpu)).To(Succeed())
		})

		It("rejects a message longer than 256 chars", func() {
			dpu := getMinimalDPU(testNs.Name)
			Expect(testClient.Create(ctx, dpu)).To(Succeed())

			dpu.Status.AgentStatus = &provisioningv1.AgentStatus{
				Spiffe: &provisioningv1.SpiffeStatus{
					LastProbeMessage: ptr.To(strings.Repeat("a", 257)),
				},
			}
			err := testClient.Status().Update(ctx, dpu)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Or(
				ContainSubstring("maxLength"),
				ContainSubstring("Too long"),
				ContainSubstring("256"),
			))
		})
	})

	Context("When checking the DPUCluster API validations", func() {
		DescribeTable("Validates the DPUCluster name is a DNS-1035 label",
			func(name string, expectError bool) {
				cluster := &provisioningv1.DPUCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: testNs.Name,
					},
					Spec: provisioningv1.DPUClusterSpec{
						Type: string(provisioningv1.StaticCluster),
					},
				}
				err := testClient.Create(ctx, cluster)
				if expectError {
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("DNS-1035"))
				} else {
					Expect(err).ToNot(HaveOccurred())
					DeferCleanup(testClient.Delete, ctx, cluster)
				}
			},
			Entry("name starting with a digit is rejected", "2604-hosted-hbn", true),
			Entry("name containing a dot is rejected", "hosted.cluster", true),
			Entry("valid DNS-1035 name is accepted", "hosted-2604-hbn", false),
		)

		// To simulate a cluster that already existed before the rule was introduced, we temporarily
		// remove the DNS-1035 validation from the CRD, create the non-compliant cluster, then restore
		// the rule before asserting that the pre-existing cluster can still be updated.
		It("allows updates to a pre-existing DPUCluster whose name is not a DNS-1035 label", func() {
			const crdName = "dpuclusters.provisioning.dpu.nvidia.com"
			const invalidName = "2604-existing-hbn"

			apiextScheme := runtime.NewScheme()
			Expect(apiextensionsv1.AddToScheme(apiextScheme)).To(Succeed())
			crdClient, err := client.New(cfg, client.Options{Scheme: apiextScheme})
			Expect(err).NotTo(HaveOccurred())

			var removedRule *apiextensionsv1.ValidationRule
			isDNS1035Rule := func(r apiextensionsv1.ValidationRule) bool {
				return strings.Contains(r.Rule, "matches(")
			}

			removeDNS1035Rule := func() {
				Eventually(func(g Gomega) {
					crd := &apiextensionsv1.CustomResourceDefinition{}
					g.Expect(crdClient.Get(ctx, client.ObjectKey{Name: crdName}, crd)).To(Succeed())
					for i := range crd.Spec.Versions {
						schema := crd.Spec.Versions[i].Schema
						if schema == nil || schema.OpenAPIV3Schema == nil {
							continue
						}
						kept := make([]apiextensionsv1.ValidationRule, 0, len(schema.OpenAPIV3Schema.XValidations))
						for _, r := range schema.OpenAPIV3Schema.XValidations {
							if isDNS1035Rule(r) {
								rule := r
								removedRule = &rule
								continue
							}
							kept = append(kept, r)
						}
						schema.OpenAPIV3Schema.XValidations = kept
					}
					g.Expect(crdClient.Update(ctx, crd)).To(Succeed())
				}).Should(Succeed())
			}

			restoreDNS1035Rule := func() {
				if removedRule == nil {
					return
				}
				Eventually(func(g Gomega) {
					crd := &apiextensionsv1.CustomResourceDefinition{}
					g.Expect(crdClient.Get(ctx, client.ObjectKey{Name: crdName}, crd)).To(Succeed())
					for i := range crd.Spec.Versions {
						schema := crd.Spec.Versions[i].Schema
						if schema == nil || schema.OpenAPIV3Schema == nil {
							continue
						}
						alreadyPresent := false
						for _, r := range schema.OpenAPIV3Schema.XValidations {
							if isDNS1035Rule(r) {
								alreadyPresent = true
								break
							}
						}
						if !alreadyPresent {
							schema.OpenAPIV3Schema.XValidations = append(schema.OpenAPIV3Schema.XValidations, *removedRule)
						}
					}
					g.Expect(crdClient.Update(ctx, crd)).To(Succeed())
				}).Should(Succeed())
			}

			// Ensure the rule is restored no matter how the test exits.
			DeferCleanup(restoreDNS1035Rule)

			By("relaxing the CRD so a non-compliant cluster can be created")
			removeDNS1035Rule()
			// CEL rule changes are compiled asynchronously, so poll until the create is accepted.
			Eventually(func(g Gomega) {
				g.Expect(testClient.Create(ctx, &provisioningv1.DPUCluster{
					ObjectMeta: metav1.ObjectMeta{Name: invalidName, Namespace: testNs.Name},
					Spec:       provisioningv1.DPUClusterSpec{Type: string(provisioningv1.StaticCluster)},
				})).To(Succeed())
			}).Should(Succeed())
			DeferCleanup(testClient.Delete, ctx, &provisioningv1.DPUCluster{
				ObjectMeta: metav1.ObjectMeta{Name: invalidName, Namespace: testNs.Name},
			})

			By("restoring the DNS-1035 rule and confirming it is active again")
			restoreDNS1035Rule()
			Eventually(func(g Gomega) {
				err := testClient.Create(ctx, &provisioningv1.DPUCluster{
					ObjectMeta: metav1.ObjectMeta{Name: "2605-another-hbn", Namespace: testNs.Name},
					Spec:       provisioningv1.DPUClusterSpec{Type: string(provisioningv1.StaticCluster)},
				})
				g.Expect(err).To(HaveOccurred())
				g.Expect(err.Error()).To(ContainSubstring("DNS-1035"))
			}).Should(Succeed())

			By("verifying the pre-existing non-compliant cluster can still be updated")
			existing := &provisioningv1.DPUCluster{}
			Expect(testClient.Get(ctx, client.ObjectKey{Name: invalidName, Namespace: testNs.Name}, existing)).To(Succeed())
			existing.Labels = map[string]string{"example.com/updated": "true"}
			Expect(testClient.Update(ctx, existing)).To(Succeed())

			existing.Status.Phase = provisioningv1.PhaseReady
			Expect(testClient.Status().Update(ctx, existing)).To(Succeed())
		})

		Context("spec.dataStore", func() {
			const dataStore = "tenant1-etcd"

			newCluster := func(clusterType provisioningv1.ClusterType, dataStore string) *provisioningv1.DPUCluster {
				return &provisioningv1.DPUCluster{
					ObjectMeta: metav1.ObjectMeta{
						GenerateName: "dpucluster-",
						Namespace:    testNs.Name,
					},
					Spec: provisioningv1.DPUClusterSpec{
						Type:      string(clusterType),
						DataStore: dataStore,
					},
				}
			}

			It("can only be set for kamaji clusters", func() {
				err := testClient.Create(ctx, newCluster(provisioningv1.StaticCluster, dataStore))
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("dataStore can only be set for clusters of type kamaji"))

				Expect(testClient.Create(ctx, newCluster(provisioningv1.KamajiCluster, dataStore))).To(Succeed())
			})

			DescribeTable("must be a valid object name",
				func(name string) {
					Expect(testClient.Create(ctx, newCluster(provisioningv1.KamajiCluster, name))).NotTo(Succeed())
				},
				Entry("uppercase", "Tenant1"),
				Entry("leading dash", "-tenant1"),
				Entry("trailing dash", "tenant1-"),
				Entry("underscore", "tenant_1"),
			)

			It("cannot be changed or removed", func() {
				cluster := newCluster(provisioningv1.KamajiCluster, dataStore)
				Expect(testClient.Create(ctx, cluster)).To(Succeed())

				By("changing the value")
				patch := client.MergeFrom(cluster.DeepCopy())
				cluster.Spec.DataStore = "tenant2-etcd"
				err := testClient.Patch(ctx, cluster, patch)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("dataStore is immutable"))

				By("removing the value")
				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(cluster), cluster)).To(Succeed())
				patch = client.MergeFrom(cluster.DeepCopy())
				cluster.Spec.DataStore = ""
				err = testClient.Patch(ctx, cluster, patch)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("dataStore is immutable"))
			})

			It("cannot be added to an existing cluster", func() {
				cluster := newCluster(provisioningv1.KamajiCluster, "")
				Expect(testClient.Create(ctx, cluster)).To(Succeed())

				patch := client.MergeFrom(cluster.DeepCopy())
				cluster.Spec.DataStore = dataStore
				err := testClient.Patch(ctx, cluster, patch)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("dataStore is immutable"))
			})
		})
	})
})

func getMinimalDPU(namespace string) *provisioningv1.DPU {
	return &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "dpu-test-",
			Namespace:    namespace,
		},
		Spec: provisioningv1.DPUSpec{
			DPUNodeName:   "node-1",
			DPUDeviceName: "device-1",
			BFB:           ptr.To("somebfb"),
			SerialNumber:  "MT25066004C7",
			DPUFlavor:     "someflavor",
			NodeEffect:    provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
		},
	}
}

func getMinimalDPUNode(namespace string) *provisioningv1.DPUNode {
	return &provisioningv1.DPUNode{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "dpunode-test-",
			Namespace:    namespace,
		},
	}
}

func getMinimalDPUDevice(namespace string) *provisioningv1.DPUDevice {
	return &provisioningv1.DPUDevice{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "dpudevice-test-",
			Namespace:    namespace,
		},
		Spec: provisioningv1.DPUDeviceSpec{
			SerialNumber: "MT25066004C7",
		},
	}
}

// patchDPUDevice applies mutate to device with a merge patch. When the API server rejects the patch,
// device is read again so that it matches the server.
func patchDPUDevice(device *provisioningv1.DPUDevice, mutate func()) error {
	base := device.DeepCopy()
	mutate()
	err := testClient.Patch(ctx, device, client.MergeFrom(base))
	if err != nil {
		Expect(testClient.Get(ctx, client.ObjectKeyFromObject(device), device)).To(Succeed())
	}
	return err
}

// patchDPUDeviceStatus is patchDPUDevice for the status subresource.
func patchDPUDeviceStatus(device *provisioningv1.DPUDevice, mutate func()) error {
	base := device.DeepCopy()
	mutate()
	err := testClient.Status().Patch(ctx, device, client.MergeFrom(base))
	if err != nil {
		Expect(testClient.Get(ctx, client.ObjectKeyFromObject(device), device)).To(Succeed())
	}
	return err
}

func getMinimalDPUFlavor(namespace string) *provisioningv1.DPUFlavor {
	return &provisioningv1.DPUFlavor{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "dpuflavor-test-",
			Namespace:    namespace,
		},
		Spec: provisioningv1.DPUFlavorSpec{},
	}
}

func getMinimalDPUFlavorTemplate(namespace string) *provisioningv1.DPUFlavorTemplate {
	return &provisioningv1.DPUFlavorTemplate{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "dpuflavortemplate-test-",
			Namespace:    namespace,
		},
		Spec: provisioningv1.DPUFlavorTemplateSpec{
			Template: "grub:\n  kernelParameters: []\n",
		},
	}
}

func getMinimalDPUSet(namespace string) *provisioningv1.DPUSet {
	return &provisioningv1.DPUSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dpuset",
			Namespace: namespace,
		},
		Spec: provisioningv1.DPUSetSpec{
			Strategy: provisioningv1.DPUSetStrategy{
				Type: provisioningv1.OnDeleteStrategyType,
			},
			DPUTemplate: provisioningv1.DPUTemplate{
				Spec: provisioningv1.DPUTemplateSpec{
					BFB: &provisioningv1.BFBReference{
						Name: "somebfb",
					},
					DPUFlavor:  ptr.To("someflavor"),
					NodeEffect: provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				},
			},
		},
	}
}

// hostVFFlavorForAdmission builds a DPUFlavor with the given global NVConfig parameters and host port 0 NVConfig parameters.
func hostVFFlavorForAdmission(globalParams, hostParams []string) *provisioningv1.DPUFlavor {
	flavor := &provisioningv1.DPUFlavor{
		Spec: provisioningv1.DPUFlavorSpec{
			NVConfig: []provisioningv1.NVConfig{
				{
					Parameters: globalParams,
				},
			},
		},
	}
	if hostParams != nil {
		flavor.Spec.HostNetworkInterfaceConfigs = []provisioningv1.NetworkInterfaceConfig{
			{
				PortNumber: 0,
				NVConfig: &provisioningv1.NVConfig{
					Parameters: hostParams,
				},
			},
		}
	}
	return flavor
}

// TestValidateCreateRejectsHostVFLimitViolation verifies that create rejects any host VF limit violation.
func TestValidateCreateRejectsHostVFLimitViolation(t *testing.T) {
	flavor := hostVFFlavorForAdmission(
		[]string{"NUM_OF_VFS=8"},
		[]string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=6"},
	)
	_, err := (&webhooks.DPUFlavor{}).ValidateCreate(context.Background(), flavor)
	if err == nil || !strings.Contains(err.Error(), "NUM_OF_VFS (8) exceeds host port 0 PF_NUM_OF_VF (6)") {
		t.Fatalf("expected create to reject the violation, got %v", err)
	}
}

// TestValidateUpdateGrandfathersExistingHostVFLimitViolation verifies that an unrelated update to a flavor with a pre-existing violation is allowed with a warning.
func TestValidateUpdateGrandfathersExistingHostVFLimitViolation(t *testing.T) {
	oldFlavor := hostVFFlavorForAdmission(
		[]string{"NUM_OF_VFS=8"},
		[]string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=6"},
	)
	newFlavor := oldFlavor.DeepCopy()
	newFlavor.Labels = map[string]string{"owner": "team-a"}

	warnings, err := (&webhooks.DPUFlavor{}).ValidateUpdate(context.Background(), oldFlavor, newFlavor)
	if err != nil {
		t.Fatalf("expected unrelated update of a pre-existing violation to be allowed, got %v", err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "existing host VF limit violation kept or reduced") {
		t.Fatalf("expected one grandfathering warning, got %v", warnings)
	}
}

// TestValidateUpdateAllowsReducingExistingHostVFLimitViolation verifies that lowering NUM_OF_VFS on a flavor with a pre-existing violation succeeds with a warning, while raising it further is rejected.
func TestValidateUpdateAllowsReducingExistingHostVFLimitViolation(t *testing.T) {
	oldFlavor := hostVFFlavorForAdmission(
		[]string{"NUM_OF_VFS=8"},
		[]string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=6"},
	)

	reduced := hostVFFlavorForAdmission(
		[]string{"NUM_OF_VFS=7"},
		[]string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=6"},
	)
	warnings, err := (&webhooks.DPUFlavor{}).ValidateUpdate(context.Background(), oldFlavor, reduced)
	if err != nil {
		t.Fatalf("expected reducing an existing violation from 8 to 7 to be allowed, got %v", err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "NUM_OF_VFS (7) exceeds host port 0 PF_NUM_OF_VF (6)") {
		t.Fatalf("expected one warning for the reduced violation, got %v", warnings)
	}

	worsened := hostVFFlavorForAdmission(
		[]string{"NUM_OF_VFS=9"},
		[]string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=6"},
	)
	_, err = (&webhooks.DPUFlavor{}).ValidateUpdate(context.Background(), oldFlavor, worsened)
	if err == nil || !strings.Contains(err.Error(), "NUM_OF_VFS (9) exceeds host port 0 PF_NUM_OF_VF (6)") {
		t.Fatalf("expected worsening an existing violation from 8 to 9 to be rejected, got %v", err)
	}
}

// TestValidateUpdatePCIOverageCorrectionIsAllowed verifies that raising the port limits that cause a PCI-address VF overage
// is allowed with a warning, while lowering them again is rejected as a new overage.
func TestValidateUpdatePCIOverageCorrectionIsAllowed(t *testing.T) {
	pciFlavor := func(portLimit string) *provisioningv1.DPUFlavor {
		return &provisioningv1.DPUFlavor{
			Spec: provisioningv1.DPUFlavorSpec{
				NVConfig: []provisioningv1.NVConfig{
					{Device: ptr.To("p0"), Parameters: []string{"NUM_OF_VFS=" + portLimit}},
					{Device: ptr.To("p1"), Parameters: []string{"NUM_OF_VFS=" + portLimit}},
				},
				VirtualFunctions: []provisioningv1.VirtualFunction{
					{Device: ptr.To("0000:03:00.0"), Count: ptr.To(int32(6))},
				},
			},
		}
	}

	// Port limits of 4 overflow the 6-VF PCI group. Raising them to 6 or 8 removes the overage and must be allowed.
	oldFlavor := pciFlavor("4")
	for _, limit := range []string{"6", "8"} {
		if _, err := (&webhooks.DPUFlavor{}).ValidateUpdate(context.Background(), oldFlavor, pciFlavor(limit)); err != nil {
			t.Fatalf("expected raising port limits from 4 to %s to be allowed, got %v", limit, err)
		}
	}

	// Lowering the limits from 8 back to 4 introduces the overage and must be rejected.
	raisedFlavor := pciFlavor("8")
	_, err := (&webhooks.DPUFlavor{}).ValidateUpdate(context.Background(), raisedFlavor, pciFlavor("4"))
	if err == nil || !strings.Contains(err.Error(), "may map to port p0, which would then carry 6 VFs against its firmware VF limit (4)") {
		t.Fatalf("expected lowering port limits from 8 to 4 to be rejected, got %v", err)
	}
}

// TestValidateUpdatePCIOverageAndUnverifiableTransitions verifies that an edit moving a PCI-address group between an
// overage and an unverifiable outcome is ranked by outcome, not by comparing excess VFs with raw demand.
func TestValidateUpdatePCIOverageAndUnverifiableTransitions(t *testing.T) {
	// The p0 group pushes p0 to 11 in the worst case, so the PCI group's overage is 11 - 4 = 7 while its raw
	// demand is only 1. Comparing the excess with the raw demand would then keep the edits below in the wrong direction.
	overage := &provisioningv1.DPUFlavor{
		Spec: provisioningv1.DPUFlavorSpec{
			NVConfig: []provisioningv1.NVConfig{
				{
					Device:     ptr.To("p0"),
					Parameters: []string{"NUM_OF_VFS=4"},
				},
				{
					Device:     ptr.To("p1"),
					Parameters: []string{"NUM_OF_VFS=4"},
				},
			},
			VirtualFunctions: []provisioningv1.VirtualFunction{
				{
					Device: ptr.To("p0"),
					Count:  ptr.To(int32(10)),
				},
				{
					Device: ptr.To("0000:03:00.0"),
					Count:  ptr.To(int32(1)),
				},
			},
		},
	}
	// Removing the p1 limit leaves the PCI group unverifiable. That is a worsening and must be rejected.
	unverifiable := overage.DeepCopy()
	unverifiable.Spec.NVConfig = unverifiable.Spec.NVConfig[:1]
	_, err := (&webhooks.DPUFlavor{}).ValidateUpdate(context.Background(), overage, unverifiable)
	if err == nil || !strings.Contains(err.Error(), "cannot be verified") {
		t.Fatalf("expected overage-to-unverifiable update to be rejected, got %v", err)
	}

	// The reverse edit replaces an unverifiable group with a known overage. It reduces the violation and is kept.
	if _, err := (&webhooks.DPUFlavor{}).ValidateUpdate(context.Background(), unverifiable, overage); err != nil {
		t.Fatalf("expected unverifiable-to-overage update to be kept as reduced, got %v", err)
	}

	// Increasing demand within an existing unverifiable group worsens it and must be rejected.
	increased := unverifiable.DeepCopy()
	increased.Spec.VirtualFunctions[1].Count = ptr.To(int32(9))
	_, err = (&webhooks.DPUFlavor{}).ValidateUpdate(context.Background(), unverifiable, increased)
	if err == nil || !strings.Contains(err.Error(), "cannot be verified") {
		t.Fatalf("expected increasing demand in an unverifiable PCI group to be rejected, got %v", err)
	}

	// An unrelated edit on an existing unverifiable group keeps the same demand and stays grandfathered.
	unchanged := unverifiable.DeepCopy()
	unchanged.Labels = map[string]string{"owner": "ovn-k"}
	if _, err := (&webhooks.DPUFlavor{}).ValidateUpdate(context.Background(), unverifiable, unchanged); err != nil {
		t.Fatalf("expected unrelated edit on an unverifiable PCI group to be grandfathered, got %v", err)
	}
}

// TestValidateUpdateGrandfathersPCIOverageOnUnrelatedEdit verifies that a flavor already over the worst-case limit of a
// PCI-address VF group can still be edited in unrelated fields, because the violation is kept rather than introduced.
func TestValidateUpdateGrandfathersPCIOverageOnUnrelatedEdit(t *testing.T) {
	oldFlavor := &provisioningv1.DPUFlavor{
		Spec: provisioningv1.DPUFlavorSpec{
			NVConfig: []provisioningv1.NVConfig{
				{
					Device:     ptr.To("p0"),
					Parameters: []string{"NUM_OF_VFS=4"},
				},
				{
					Device:     ptr.To("p1"),
					Parameters: []string{"NUM_OF_VFS=4"},
				},
			},
			VirtualFunctions: []provisioningv1.VirtualFunction{
				{
					Device: ptr.To("0000:03:00.0"),
					Count:  ptr.To(int32(6)),
				},
			},
		},
	}
	newFlavor := oldFlavor.DeepCopy()
	newFlavor.Labels = map[string]string{"owner": "ovn-k"}
	if _, err := (&webhooks.DPUFlavor{}).ValidateUpdate(context.Background(), oldFlavor, newFlavor); err != nil {
		t.Fatalf("expected an unrelated edit to a grandfathered PCI overage to be allowed, got %v", err)
	}
}

// TestValidateUpdateRejectsNewHostVFLimitViolation verifies that an update which newly violates the host VF limit is rejected.
// Host port config is immutable, so the only way to introduce a violation on update is to raise NUM_OF_VFS above an unchanged host PF_NUM_OF_VF.
func TestValidateUpdateRejectsNewHostVFLimitViolation(t *testing.T) {
	oldFlavor := hostVFFlavorForAdmission(
		[]string{"NUM_OF_VFS=6"},
		[]string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=6"},
	)
	newFlavor := hostVFFlavorForAdmission(
		[]string{"NUM_OF_VFS=8"},
		[]string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=6"},
	)

	_, err := (&webhooks.DPUFlavor{}).ValidateUpdate(context.Background(), oldFlavor, newFlavor)
	if err == nil || !strings.Contains(err.Error(), "NUM_OF_VFS (8) exceeds host port 0 PF_NUM_OF_VF (6)") {
		t.Fatalf("expected update introducing a violation to be rejected, got %v", err)
	}
}

// TestValidateUpdateRejectsRaisingNUMOfVFsWhenPFValidUnset verifies that grandfathering a missing PF_NUM_OF_VF_VALID flag does not hide a newly exceeded host PF_NUM_OF_VF limit on update.
func TestValidateUpdateRejectsRaisingNUMOfVFsWhenPFValidUnset(t *testing.T) {
	oldFlavor := hostVFFlavorForAdmission(
		[]string{"NUM_OF_VFS=8"},
		[]string{"PF_NUM_OF_VF=8"},
	)
	newFlavor := hostVFFlavorForAdmission(
		[]string{"NUM_OF_VFS=20"},
		[]string{"PF_NUM_OF_VF=8"},
	)
	_, err := (&webhooks.DPUFlavor{}).ValidateUpdate(context.Background(), oldFlavor, newFlavor)
	if err == nil || !strings.Contains(err.Error(), "NUM_OF_VFS (20) exceeds host port 0 PF_NUM_OF_VF (8)") {
		t.Fatalf("expected update raising NUM_OF_VFS above PF_NUM_OF_VF to be rejected even when PF_NUM_OF_VF_VALID is unset, got %v", err)
	}
}

// TestValidateUpdateRejectsLoweringPFNumOfVFBelowVirtualFunctions verifies that lowering PF_NUM_OF_VF below virtualFunctions count is rejected.
func TestValidateUpdateRejectsLoweringPFNumOfVFBelowVirtualFunctions(t *testing.T) {
	oldFlavor := &provisioningv1.DPUFlavor{
		Spec: provisioningv1.DPUFlavorSpec{
			NVConfig: []provisioningv1.NVConfig{
				{
					Device:     ptr.To("*"),
					Parameters: []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=8"},
				},
			},
			VirtualFunctions: []provisioningv1.VirtualFunction{
				{
					Device: ptr.To("p0"),
					Count:  ptr.To(int32(6)),
				},
			},
		},
	}

	// Lowering from 8 to 6 stays >= virtualFunctions count (6) and is allowed.
	okFlavor := oldFlavor.DeepCopy()
	okFlavor.Spec.NVConfig[0].Parameters = []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=6"}
	if _, err := (&webhooks.DPUFlavor{}).ValidateUpdate(context.Background(), oldFlavor, okFlavor); err != nil {
		t.Fatalf("expected lowering PF_NUM_OF_VF to match virtualFunctions count to succeed, got %v", err)
	}

	// Lowering from 8 to 4 falls below virtualFunctions count (6) and is rejected.
	badFlavor := oldFlavor.DeepCopy()
	badFlavor.Spec.NVConfig[0].Parameters = []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=4"}
	_, err := (&webhooks.DPUFlavor{}).ValidateUpdate(context.Background(), oldFlavor, badFlavor)
	if err == nil || !strings.Contains(err.Error(), "virtualFunctions count (6) on device p0 exceeds firmware VF limit (4)") {
		t.Fatalf("expected update lowering PF_NUM_OF_VF below virtualFunctions count to be rejected, got %v", err)
	}
}

// validateFlavorCreateErr runs DPUFlavor.ValidateCreate and returns the error message (empty if allowed).
func validateFlavorCreateErr(flavor *provisioningv1.DPUFlavor) string {
	_, err := (&webhooks.DPUFlavor{}).ValidateCreate(context.Background(), flavor)
	if err == nil {
		return ""
	}
	return err.Error()
}

// TestDPUVirtualFunctionLimitViolationsParsingAndPCIOverage verifies hex firmware limits, negative firmware limits,
// and PCI-address VF groups that could exceed the firmware limit of a port they map to.
func TestDPUVirtualFunctionLimitViolationsParsingAndPCIOverage(t *testing.T) {
	pciVFs := func(count int32) []provisioningv1.VirtualFunction {
		return []provisioningv1.VirtualFunction{{Device: ptr.To("0000:03:00.0"), Count: ptr.To(count)}}
	}
	nvconfigPorts := func(p0, p1 string) []provisioningv1.NVConfig {
		return []provisioningv1.NVConfig{
			{Device: ptr.To("p0"), Parameters: []string{p0}},
			{Device: ptr.To("p1"), Parameters: []string{p1}},
		}
	}
	cases := []struct {
		name           string
		nvconfig       []provisioningv1.NVConfig
		vfs            []provisioningv1.VirtualFunction
		wantViolations []string
	}{
		{
			name:           "hex firmware limit is enforced",
			nvconfig:       []provisioningv1.NVConfig{{Device: ptr.To("*"), Parameters: []string{"NUM_OF_VFS=0x8"}}},
			vfs:            []provisioningv1.VirtualFunction{{Device: ptr.To("*"), Count: ptr.To(int32(9))}},
			wantViolations: []string{"on device * exceeds firmware VF limit (8)"},
		},
		{
			name:           "octal firmware limit is enforced as firmware reads it",
			nvconfig:       []provisioningv1.NVConfig{{Device: ptr.To("*"), Parameters: []string{"NUM_OF_VFS=010"}}},
			vfs:            []provisioningv1.VirtualFunction{{Device: ptr.To("*"), Count: ptr.To(int32(9))}},
			wantViolations: []string{"on device * exceeds firmware VF limit (8)"},
		},
		{
			name:           "negative firmware limit is rejected",
			nvconfig:       []provisioningv1.NVConfig{{Device: ptr.To("*"), Parameters: []string{"NUM_OF_VFS=-1"}}},
			vfs:            []provisioningv1.VirtualFunction{{Device: ptr.To("*"), Count: ptr.To(int32(2))}},
			wantViolations: []string{"firmware VF limit on device * is negative (-1)"},
		},
		{
			name:           "PCI address demand above every port limit is an overage",
			nvconfig:       nvconfigPorts("NUM_OF_VFS=4", "NUM_OF_VFS=4"),
			vfs:            pciVFs(6),
			wantViolations: []string{"may map to port p0, which would then carry 6 VFs against its firmware VF limit (4)"},
		},
		{
			name:           "PCI address demand over the smaller port limit is an overage on that port",
			nvconfig:       nvconfigPorts("NUM_OF_VFS=8", "NUM_OF_VFS=4"),
			vfs:            pciVFs(6),
			wantViolations: []string{"may map to port p1, which would then carry 6 VFs against its firmware VF limit (4)"},
		},
		{
			name:     "PCI address demand within every port limit is allowed",
			nvconfig: nvconfigPorts("NUM_OF_VFS=8", "NUM_OF_VFS=8"),
			vfs:      pciVFs(6),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			flavor := &provisioningv1.DPUFlavor{
				Spec: provisioningv1.DPUFlavorSpec{
					NVConfig:         tc.nvconfig,
					VirtualFunctions: tc.vfs,
				},
			}
			gotErr := validateFlavorCreateErr(flavor)
			if len(tc.wantViolations) == 0 && gotErr != "" {
				t.Fatalf("expected no error, got %q", gotErr)
			}
			for _, want := range tc.wantViolations {
				if !strings.Contains(gotErr, want) {
					t.Fatalf("expected error containing %q, got %q", want, gotErr)
				}
			}
		})
	}
}

// TestHostVFLimitViolations verifies which host port NVConfig combinations are reported as VF limit violations.
func TestHostVFLimitViolations(t *testing.T) {
	cases := []struct {
		name          string
		flavor        *provisioningv1.DPUFlavor
		wantViolation string
	}{
		{
			name:   "matching NUM_OF_VFS and host PF_NUM_OF_VF has no violation",
			flavor: hostVFFlavorForAdmission([]string{"NUM_OF_VFS=8"}, []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=8"}),
		},
		{
			name:          "NUM_OF_VFS exceeding host PF_NUM_OF_VF is a violation",
			flavor:        hostVFFlavorForAdmission([]string{"NUM_OF_VFS=8"}, []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=6"}),
			wantViolation: "NUM_OF_VFS (8) exceeds host port 0 PF_NUM_OF_VF (6)",
		},
		{
			name:          "host PF_NUM_OF_VF_VALID=1 without positive PF_NUM_OF_VF is a violation",
			flavor:        hostVFFlavorForAdmission(nil, []string{"PF_NUM_OF_VF_VALID=1"}),
			wantViolation: "host port 0 enables PF_NUM_OF_VF_VALID without a positive PF_NUM_OF_VF",
		},
		{
			name:          "host PF_NUM_OF_VF without PF_NUM_OF_VF_VALID is a violation",
			flavor:        hostVFFlavorForAdmission([]string{"NUM_OF_VFS=8"}, []string{"PF_NUM_OF_VF=8"}),
			wantViolation: "host port 0 sets PF_NUM_OF_VF without PF_NUM_OF_VF_VALID=1",
		},
		{
			name:          "host PF_NUM_OF_VF with PF_NUM_OF_VF_VALID=0 is a violation",
			flavor:        hostVFFlavorForAdmission([]string{"NUM_OF_VFS=8"}, []string{"PF_NUM_OF_VF_VALID=0", "PF_NUM_OF_VF=8"}),
			wantViolation: "host port 0 sets PF_NUM_OF_VF without PF_NUM_OF_VF_VALID=1",
		},
		{
			name:   "disabling host PF_NUM_OF_VF_VALID with PF_NUM_OF_VF=0 is allowed",
			flavor: hostVFFlavorForAdmission([]string{"NUM_OF_VFS=8"}, []string{"PF_NUM_OF_VF_VALID=0", "PF_NUM_OF_VF=0"}),
		},
		{
			name:   "hex PF_NUM_OF_VF_VALID=0x1 with matching PF_NUM_OF_VF is allowed",
			flavor: hostVFFlavorForAdmission([]string{"NUM_OF_VFS=8"}, []string{"PF_NUM_OF_VF_VALID=0x1", "PF_NUM_OF_VF=8"}),
		},
		{
			name:   "octal PF_NUM_OF_VF_VALID=01 with matching PF_NUM_OF_VF is allowed",
			flavor: hostVFFlavorForAdmission([]string{"NUM_OF_VFS=8"}, []string{"PF_NUM_OF_VF_VALID=01", "PF_NUM_OF_VF=8"}),
		},
		{
			name:   "hex PF_NUM_OF_VF_VALID=0x0 with PF_NUM_OF_VF=0 is allowed",
			flavor: hostVFFlavorForAdmission([]string{"NUM_OF_VFS=8"}, []string{"PF_NUM_OF_VF_VALID=0x0", "PF_NUM_OF_VF=0"}),
		},
		{
			name:          "host PF_NUM_OF_VF=0 without PF_NUM_OF_VF_VALID is a violation",
			flavor:        hostVFFlavorForAdmission([]string{"NUM_OF_VFS=8"}, []string{"PF_NUM_OF_VF=0"}),
			wantViolation: "host port 0 sets PF_NUM_OF_VF without PF_NUM_OF_VF_VALID=1",
		},
		{
			name:          "host negative PF_NUM_OF_VF is a violation",
			flavor:        hostVFFlavorForAdmission([]string{"NUM_OF_VFS=8"}, []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=-1"}),
			wantViolation: "host port 0 PF_NUM_OF_VF is negative (-1)",
		},
		{
			name:          "hex NUM_OF_VFS exceeding host PF_NUM_OF_VF is a violation",
			flavor:        hostVFFlavorForAdmission([]string{"NUM_OF_VFS=0x8"}, []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=6"}),
			wantViolation: "NUM_OF_VFS (8) exceeds host port 0 PF_NUM_OF_VF (6)",
		},
		{
			name:          "host NUM_OF_VFS differing from spec.nvconfig NUM_OF_VFS is a violation",
			flavor:        hostVFFlavorForAdmission([]string{"NUM_OF_VFS=8"}, []string{"NUM_OF_VFS=6"}),
			wantViolation: "host port 0 NUM_OF_VFS (6) must match spec.nvconfig NUM_OF_VFS (8)",
		},
		{
			name:   "host NUM_OF_VFS matching spec.nvconfig NUM_OF_VFS is allowed",
			flavor: hostVFFlavorForAdmission([]string{"NUM_OF_VFS=8"}, []string{"NUM_OF_VFS=8"}),
		},
		{
			name:   "no host nvconfig has no violation",
			flavor: hostVFFlavorForAdmission([]string{"NUM_OF_VFS=8"}, nil),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotErr := validateFlavorCreateErr(tc.flavor)
			if tc.wantViolation == "" {
				if gotErr != "" {
					t.Fatalf("expected no error, got %q", gotErr)
				}
				return
			}
			if !strings.Contains(gotErr, tc.wantViolation) {
				t.Fatalf("expected error containing %q, got %q", tc.wantViolation, gotErr)
			}
		})
	}
}

// TestDPUVirtualFunctionLimitViolationsWildcardChecksEveryPort verifies that a wildcard VF group is checked against every port limit it can reach, not only a wildcard firmware entry.
func TestDPUVirtualFunctionLimitViolationsWildcardChecksEveryPort(t *testing.T) {
	wildcard8 := []provisioningv1.VirtualFunction{
		{
			Device: ptr.To("*"),
			Count:  ptr.To(int32(8)),
		},
	}
	cases := []struct {
		name     string
		nvconfig []provisioningv1.NVConfig
		vfs      []provisioningv1.VirtualFunction
		// wantViolations lists substrings expected in each violation; empty means no violations.
		wantViolations []string
	}{
		{
			name: "wildcard VF exceeds a smaller explicit port limit with no wildcard firmware entry",
			nvconfig: []provisioningv1.NVConfig{
				{
					Device:     ptr.To("p0"),
					Parameters: []string{"NUM_OF_VFS=8"},
				},
				{
					Device:     ptr.To("p1"),
					Parameters: []string{"NUM_OF_VFS=4"},
				},
			},
			vfs:            wildcard8,
			wantViolations: []string{"on device p1 exceeds firmware VF limit (4)"},
		},
		{
			name: "wildcard VF exceeds the wildcard firmware fallback used by unlisted ports",
			nvconfig: []provisioningv1.NVConfig{
				{
					Device:     ptr.To("*"),
					Parameters: []string{"NUM_OF_VFS=4"},
				},
			},
			vfs:            wildcard8,
			wantViolations: []string{"on device * exceeds firmware VF limit (4)"},
		},
		{
			name: "wildcard VF within every declared port limit has no violation",
			nvconfig: []provisioningv1.NVConfig{
				{
					Device:     ptr.To("p0"),
					Parameters: []string{"NUM_OF_VFS=8"},
				},
				{
					Device:     ptr.To("p1"),
					Parameters: []string{"NUM_OF_VFS=8"},
				},
			},
			vfs: wildcard8,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			flavor := &provisioningv1.DPUFlavor{
				Spec: provisioningv1.DPUFlavorSpec{
					NVConfig:         tc.nvconfig,
					VirtualFunctions: tc.vfs,
				},
			}
			gotErr := validateFlavorCreateErr(flavor)
			if len(tc.wantViolations) == 0 {
				if gotErr != "" {
					t.Fatalf("expected no error, got %q", gotErr)
				}
				return
			}
			for _, want := range tc.wantViolations {
				if !strings.Contains(gotErr, want) {
					t.Fatalf("expected error containing %q, got %q", want, gotErr)
				}
			}
		})
	}
}

// TestDPUVirtualFunctionLimitViolationsSumDoesNotOverflow verifies that two large VF groups on the same port cannot wrap their sum past the firmware limit and pass admission.
func TestDPUVirtualFunctionLimitViolationsSumDoesNotOverflow(t *testing.T) {
	flavor := &provisioningv1.DPUFlavor{
		Spec: provisioningv1.DPUFlavorSpec{
			NVConfig: []provisioningv1.NVConfig{
				{
					Device:     ptr.To("p0"),
					Parameters: []string{"NUM_OF_VFS=8"},
				},
			},
			VirtualFunctions: []provisioningv1.VirtualFunction{
				{
					Device: ptr.To("p0"),
					// math.MaxInt32; two groups of this size overflow an int32 sum.
					Count: ptr.To(int32(2147483647)),
				},
				{
					Device: ptr.To("p0"),
					Count:  ptr.To(int32(1)),
				},
			},
		},
	}

	gotErr := validateFlavorCreateErr(flavor)
	if !strings.Contains(gotErr, "exceeds firmware VF limit (8)") {
		t.Fatalf("expected oversized summed VF count on p0 to be rejected, got %q", gotErr)
	}
}

// TestHostVFLimitViolationsRejectsDifferingNUMOfVFs verifies that differing NUM_OF_VFS values across nvconfig entries are rejected when host interface NVConfig is present, and allowed for DPU-only flavors.
func TestHostVFLimitViolationsRejectsDifferingNUMOfVFs(t *testing.T) {
	dpuOnly := &provisioningv1.DPUFlavor{
		Spec: provisioningv1.DPUFlavorSpec{
			NVConfig: []provisioningv1.NVConfig{
				{
					Device:     ptr.To("p0"),
					Parameters: []string{"NUM_OF_VFS=8"},
				},
				{
					Device:     ptr.To("p1"),
					Parameters: []string{"NUM_OF_VFS=4"},
				},
			},
		},
	}

	if gotErr := validateFlavorCreateErr(dpuOnly); gotErr != "" {
		t.Fatalf("expected DPU-only flavor with per-port NUM_OF_VFS to pass, got %q", gotErr)
	}

	withHostNVConfig := dpuOnly.DeepCopy()
	withHostNVConfig.Spec.HostNetworkInterfaceConfigs = []provisioningv1.NetworkInterfaceConfig{
		{
			PortNumber: 0,
			NVConfig: &provisioningv1.NVConfig{
				Parameters: []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=8"},
			},
		},
	}

	gotErr := validateFlavorCreateErr(withHostNVConfig)
	if !strings.Contains(gotErr, "NUM_OF_VFS must have one value") {
		t.Fatalf("expected error for differing NUM_OF_VFS values with host NVConfig, got %q", gotErr)
	}
}

// TestHostVFLimitViolationsDefaultsNUMOfVFsWhenAbsent verifies that a host PF limit below the host agent default of 16 is reported when NUM_OF_VFS is not declared.
func TestHostVFLimitViolationsDefaultsNUMOfVFsWhenAbsent(t *testing.T) {
	flavor := hostVFFlavorForAdmission(nil, []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=8"})

	gotErr := validateFlavorCreateErr(flavor)
	if !strings.Contains(gotErr, "NUM_OF_VFS (16) exceeds host port 0 PF_NUM_OF_VF (8)") {
		t.Fatalf("expected the absent NUM_OF_VFS to default to 16 and exceed PF_NUM_OF_VF=8, got %q", gotErr)
	}
}

// TestDPUVirtualFunctionLimitViolationsPCISelectors verifies that PCI-address VF selectors are bounded against every port they could map to: rejected when a candidate port could overflow, allowed when every candidate port fits, and unverifiable when a candidate port has no known firmware limit.
func TestDPUVirtualFunctionLimitViolationsPCISelectors(t *testing.T) {
	tests := []struct {
		name           string
		nvconfig       []provisioningv1.NVConfig
		vfs            []provisioningv1.VirtualFunction
		wantViolations []string
	}{
		{
			name: "PCI selector rejected with per-port firmware limit",
			nvconfig: []provisioningv1.NVConfig{
				{
					Device:     ptr.To("p0"),
					Parameters: []string{"NUM_OF_VFS=4"},
				},
			},
			vfs: []provisioningv1.VirtualFunction{
				{
					Device: ptr.To("0000:03:00.0"),
					Count:  ptr.To(int32(8)),
				},
			},
			wantViolations: []string{"uses a PCI address that cannot be verified"},
		},
		{
			name: "PCI selector rejected when its worst-case port exceeds the wildcard limit",
			nvconfig: []provisioningv1.NVConfig{
				{
					Device:     ptr.To("*"),
					Parameters: []string{"NUM_OF_VFS=8"},
				},
			},
			vfs: []provisioningv1.VirtualFunction{
				{
					Device: ptr.To("p0"),
					Count:  ptr.To(int32(6)),
				},
				{
					Device: ptr.To("0000:03:00.0"),
					Count:  ptr.To(int32(4)),
				},
			},
			// The PCI address may map to p0, which would then hold 6 + 4 = 10 VFs against a limit of 8.
			wantViolations: []string{"may map to port p0, which would then carry 10 VFs against its firmware VF limit (8)"},
		},
		{
			name: "PCI selector allowed when mixed with port-name selectors and every port fits under wildcard limit",
			nvconfig: []provisioningv1.NVConfig{
				{
					Device:     ptr.To("*"),
					Parameters: []string{"SRIOV_EN=1", "PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=16"},
				},
			},
			vfs: []provisioningv1.VirtualFunction{
				{
					Device: ptr.To("*"),
					Count:  ptr.To(int32(3)),
				},
				{
					Device: ptr.To("p0"),
					Count:  ptr.To(int32(2)),
				},
				{
					Device: ptr.To("p1"),
					Count:  ptr.To(int32(2)),
				},
				{
					Device: ptr.To("0000:03:00.1"),
					Count:  ptr.To(int32(1)),
				},
			},
		},
		{
			name: "PCI selector rejected when a candidate port with a per-port limit would overflow",
			nvconfig: []provisioningv1.NVConfig{
				{
					Device:     ptr.To("p0"),
					Parameters: []string{"NUM_OF_VFS=4"},
				},
				{
					Device:     ptr.To("p1"),
					Parameters: []string{"NUM_OF_VFS=8"},
				},
			},
			vfs: []provisioningv1.VirtualFunction{
				{
					Device: ptr.To("0000:03:00.0"),
					Count:  ptr.To(int32(6)),
				},
			},
			wantViolations: []string{"may map to port p0, which would then carry 6 VFs against its firmware VF limit (4)"},
		},
		{
			// Each PCI group alone fits the limit of 8, but both may map to the same port, so the
			// combined demand of 10 must be checked. Charging only each group's own count would pass.
			name: "PCI selectors are checked against their combined demand on a shared port",
			nvconfig: []provisioningv1.NVConfig{
				{
					Device:     ptr.To("p0"),
					Parameters: []string{"NUM_OF_VFS=8"},
				},
				{
					Device:     ptr.To("p1"),
					Parameters: []string{"NUM_OF_VFS=8"},
				},
			},
			vfs: []provisioningv1.VirtualFunction{
				{
					Device: ptr.To("0000:03:00.0"),
					Count:  ptr.To(int32(5)),
				},
				{
					Device: ptr.To("0000:03:00.1"),
					Count:  ptr.To(int32(5)),
				},
			},
			wantViolations: []string{"may map to port p0, which would then carry 10 VFs against its firmware VF limit (8)"},
		},
		{
			name: "PCI-only selector allowed when within wildcard limit",
			nvconfig: []provisioningv1.NVConfig{
				{
					Device:     ptr.To("*"),
					Parameters: []string{"NUM_OF_VFS=8"},
				},
			},
			vfs: []provisioningv1.VirtualFunction{
				{
					Device: ptr.To("0000:03:00.0"),
					Count:  ptr.To(int32(4)),
				},
			},
		},
		{
			name: "PCI-only selector rejected when exceeding wildcard limit",
			nvconfig: []provisioningv1.NVConfig{
				{
					Device:     ptr.To("*"),
					Parameters: []string{"NUM_OF_VFS=4"},
				},
			},
			vfs: []provisioningv1.VirtualFunction{
				{
					Device: ptr.To("0000:03:00.0"),
					Count:  ptr.To(int32(8)),
				},
			},
			wantViolations: []string{"virtualFunctions count (8) on device 0000:03:00.0 exceeds firmware VF limit (4)"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			flavor := &provisioningv1.DPUFlavor{
				Spec: provisioningv1.DPUFlavorSpec{
					NVConfig:         tc.nvconfig,
					VirtualFunctions: tc.vfs,
				},
			}
			gotErr := validateFlavorCreateErr(flavor)
			if len(tc.wantViolations) == 0 {
				if gotErr != "" {
					t.Fatalf("expected no error, got %q", gotErr)
				}
				return
			}
			for _, want := range tc.wantViolations {
				if !strings.Contains(gotErr, want) {
					t.Fatalf("expected error containing %q, got %q", want, gotErr)
				}
			}
		})
	}
}
