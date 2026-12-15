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
	"encoding/json"
	"reflect"
	"testing"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	"github.com/nvidia/doca-platform/internal/release"

	"github.com/google/go-cmp/cmp/cmpopts"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func Test_fromDPUService_GenerateManifests(t *testing.T) {
	g := NewWithT(t)
	serviceName := "testService"
	componentName := operatorv1.ComponentName(serviceName)
	initialValuesObject := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"value-one": "value-again",
			"disabled-service": map[string]interface{}{
				"enabled": false,
			},
			"multus": map[string]interface{}{
				"enabled": true,
			},
		},
	}
	initialValuesData, err := json.Marshal(initialValuesObject)
	g.Expect(err).NotTo(HaveOccurred())
	valuesObjectWithPullSecrets := initialValuesObject.DeepCopy()
	valuesObjectWithPullSecrets.Object[serviceName] = map[string]interface{}{
		"imagePullSecrets": []corev1.LocalObjectReference{
			{Name: "secret-one"},
			{Name: "secret-two"},
		},
	}

	valuesDataWithImagePullSecrets, err := json.Marshal(valuesObjectWithPullSecrets)
	g.Expect(err).NotTo(HaveOccurred())

	defaults := &release.Defaults{}
	g.Expect(defaults.Parse()).To(Succeed())
	imagePullSecretsVars := newDefaultVariables(defaults)
	imagePullSecretsVars.ImagePullSecrets = []string{"secret-one", "secret-two"}

	disabledTestServiceVars := newDefaultVariables(defaults)
	imagePullSecretsVars.ImagePullSecrets = []string{"secret-one", "secret-two"}
	disabledTestServiceVars.DisableSystemComponents = map[operatorv1.ComponentName]bool{
		componentName: true,
	}

	flannelImageVariables := newDefaultVariables(defaults)
	flannelImageVariables.Images[operatorv1.FlannelName.String()] = "registry.com/image:v1.1.1,registry.com/image-cni:v1.1.1"
	valuesWithFlannelVariables := initialValuesObject.DeepCopy()

	valuesWithFlannelVariables.Object["flannel"] = map[string]interface{}{
		"enabled": true,
		"podCidr": "10.244.0.0/14",
		"flannel": map[string]interface{}{
			"image": map[string]interface{}{
				"repository": "registry.com/image",
				"tag":        "v1.1.1",
			},
			"cniBinDir":                 "/opt/cni/bin",
			"cniConfDir":                "/etc/cni/net.d/",
			"mtu":                       "0",
			"skipCNIConfigInstallation": true,
			"image_cni": map[string]interface{}{
				"repository": "registry.com/image-cni",
				"tag":        "v1.1.1",
			},
		},
	}
	valuesDataWithFlannelVariables, err := json.Marshal(valuesWithFlannelVariables)
	g.Expect(err).NotTo(HaveOccurred())

	flannelPodCIDRVariables := newDefaultVariables(defaults)
	flannelPodCIDRVariables.FlannelPodCIDR = "10.255.0.0/14"
	valuesWithFlannelPodCIDRVariables := initialValuesObject.DeepCopy()

	valuesWithFlannelPodCIDRVariables.Object["flannel"] = map[string]interface{}{
		"enabled": true,
		"podCidr": "10.255.0.0/14",
		"flannel": map[string]interface{}{
			"mtu":                       "0",
			"cniBinDir":                 "/opt/cni/bin",
			"cniConfDir":                "/etc/cni/net.d/",
			"skipCNIConfigInstallation": true,
		},
	}
	valuesDataWithFlannelPodCIDR, err := json.Marshal(valuesWithFlannelPodCIDRVariables)
	g.Expect(err).NotTo(HaveOccurred())

	withCNIBinDirVariables := newDefaultVariables(defaults)
	withCNIBinDirVariables.DPUCNIBinPath = "/some/cni/bin/dir/path"
	cniInstallerWithCNIBinDirValues := initialValuesObject.DeepCopy()
	cniInstallerWithCNIBinDirValues.Object[operatorv1.CNIInstallerName.String()] = map[string]interface{}{
		"cniInstaller": map[string]interface{}{
			"image": map[string]interface{}{
				"repository": "example.com/dpf-cni-installer",
				"tag":        "v0.1.0",
			},
		},
		"cniBinDir": "/some/cni/bin/dir/path",
		"enabled":   true,
	}
	cniInstallerWithCNIBinDirValuesData, err := json.Marshal(cniInstallerWithCNIBinDirValues)
	g.Expect(err).NotTo(HaveOccurred())

	otelCACert := "-----BEGIN CERTIFICATE-----\nZmFrZQ==\n-----END CERTIFICATE-----\n"
	otelVariables := newDefaultVariables(defaults)
	otelVariables.DisableSystemComponents[operatorv1.OpenTelemetryCollectorName] = false
	otelMetricsCACert := "-----BEGIN CERTIFICATE-----\nbWV0cmljcw==\n-----END CERTIFICATE-----\n"
	otelVariables.OpenTelemetryCollector = OpenTelemetryCollectorVariables{
		KubeletIPv6: true,
		Logging: OpenTelemetryCollectorGenericVariables{
			Endpoint:  "https://otel.example.com:4317",
			Transport: "grpc",
			CACert:    otelCACert,
		},
		Metrics: OpenTelemetryCollectorGenericVariables{
			Endpoint:  "https://otel.example.com:4318",
			Transport: "http",
			CACert:    otelMetricsCACert,
		},
	}
	valuesWithOtelVariables := initialValuesObject.DeepCopy()
	valuesWithOtelVariables.Object[operatorv1.OpenTelemetryCollectorName.String()] = map[string]interface{}{
		"enabled":     true,
		"kubeletIPv6": true,
		"logging": map[string]interface{}{
			"endpoint":  "https://otel.example.com:4317",
			"transport": "grpc",
			"caCert":    otelCACert,
		},
		"metrics": map[string]interface{}{
			"endpoint":  "https://otel.example.com:4318",
			"transport": "http",
			"caCert":    otelMetricsCACert,
		},
	}
	valuesDataWithOtelVariables, err := json.Marshal(valuesWithOtelVariables)
	g.Expect(err).NotTo(HaveOccurred())

	flannelDualStackVariables := newDefaultVariables(defaults)
	flannelDualStackVariables.FlannelPodCIDR = "10.244.0.0/16"
	flannelDualStackVariables.FlannelPodCIDRv6 = "fd00:1234::/52"
	flannelDualStackVariables.Networking.IPFamilyPolicy = operatorv1.IPFamilyPolicyDualStack
	flannelDualStackVariables.Networking.ControlPlaneMTU = 1500
	flannelDualStackVariables.DPFProvisioningController.DeploymentMode = operatorv1.DeploymentModeZeroTrust
	flannelIPv6Variables := flannelDualStackVariables
	flannelIPv6Variables.FlannelPodCIDR = ""
	flannelIPv6Variables.Networking.IPFamilyPolicy = operatorv1.IPFamilyPolicyIPv6
	flannelFamilyInput := &dpuservicev1.DPUService{
		TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
		ObjectMeta: metav1.ObjectMeta{
			Name: operatorv1.FlannelName.String(),
		},
		Spec: dpuservicev1.DPUServiceSpec{
			HelmChart: dpuservicev1.HelmChart{
				Values: &runtime.RawExtension{Raw: initialValuesData},
			},
		},
	}
	flannelDualStackValues := map[string]interface{}{
		"enabled":   true,
		"podCidr":   "10.244.0.0/16",
		"podCidrv6": "fd00:1234::/52",
		"flannel": map[string]interface{}{
			"mtu":                       "1480",
			"cniBinDir":                 "/opt/cni/bin",
			"cniConfDir":                "/etc/cni/net.d/",
			"skipCNIConfigInstallation": true,
			"args":                      []interface{}{"--ip-masq", "--kube-subnet-mgr", "--iface=oob_net0"},
		},
	}
	flannelIPv6Values := runtime.DeepCopyJSONValue(flannelDualStackValues).(map[string]interface{})
	flannelIPv6Values["podCidr"] = ""

	flannelLegacyVariables := flannelPodCIDRVariables
	flannelLegacyVariables.FlannelPodCIDR = "10.244.0.0/014"
	flannelLegacyValues := runtime.DeepCopyJSONValue(valuesWithFlannelPodCIDRVariables.Object["flannel"]).(map[string]interface{})
	flannelLegacyValues["podCidr"] = flannelLegacyVariables.FlannelPodCIDR

	tests := []struct {
		name              string
		in                *dpuservicev1.DPUService
		vars              Variables
		want              *dpuservicev1.DPUService
		wantErr           bool
		wantFlannelValues map[string]interface{}
	}{
		{
			name: "Preserve values from the template",
			in: &dpuservicev1.DPUService{
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				ObjectMeta: metav1.ObjectMeta{
					Name: serviceName,
				},
				Spec: dpuservicev1.DPUServiceSpec{
					HelmChart: dpuservicev1.HelmChart{
						Values: &runtime.RawExtension{
							Raw: initialValuesData,
						},
					},
				},
			},
			vars: newDefaultVariables(defaults),
			want: &dpuservicev1.DPUService{
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				ObjectMeta: metav1.ObjectMeta{
					Name: serviceName,
					Labels: map[string]string{
						operatorv1.DPFComponentLabelKey: serviceName,
						release.DPFVersionLabelKey:      release.DPFVersion(),
					},
				},
				Spec: dpuservicev1.DPUServiceSpec{
					ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
						Labels: map[string]string{
							operatorv1.DPFComponentLabelKey: serviceName,
						},
					},
					HelmChart: dpuservicev1.HelmChart{
						Source: dpuservicev1.ApplicationSource{
							RepoURL: "helmchart.com",
							Path:    "",
							Version: "v1",
							Chart:   "chart",
						},
						Values: &runtime.RawExtension{
							Raw: initialValuesData,
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "Merge imagepullsecrets into the the template",
			in: &dpuservicev1.DPUService{
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				ObjectMeta: metav1.ObjectMeta{
					Name: serviceName,
				},
				Spec: dpuservicev1.DPUServiceSpec{
					HelmChart: dpuservicev1.HelmChart{
						Values: &runtime.RawExtension{
							Raw: initialValuesData,
						},
					},
				},
			},
			vars: imagePullSecretsVars,
			want: &dpuservicev1.DPUService{
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				ObjectMeta: metav1.ObjectMeta{
					Name: serviceName,
					Labels: map[string]string{
						operatorv1.DPFComponentLabelKey: serviceName,
						release.DPFVersionLabelKey:      release.DPFVersion(),
					},
				},
				Spec: dpuservicev1.DPUServiceSpec{
					ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
						Labels: map[string]string{
							operatorv1.DPFComponentLabelKey: serviceName,
						},
					},
					HelmChart: dpuservicev1.HelmChart{
						Source: dpuservicev1.ApplicationSource{
							RepoURL: "helmchart.com",
							Path:    "",
							Version: "v1",
							Chart:   "chart",
						},
						Values: &runtime.RawExtension{
							Raw: valuesDataWithImagePullSecrets,
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "Disable component by setting enabled: false in the helm values",
			in: &dpuservicev1.DPUService{
				ObjectMeta: metav1.ObjectMeta{
					Name: serviceName,
				},
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				Spec: dpuservicev1.DPUServiceSpec{
					HelmChart: dpuservicev1.HelmChart{
						Values: &runtime.RawExtension{
							Raw: initialValuesData,
						},
					},
				},
			},
			vars: imagePullSecretsVars,
			want: &dpuservicev1.DPUService{
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				ObjectMeta: metav1.ObjectMeta{
					Name: serviceName,
					Labels: map[string]string{
						operatorv1.DPFComponentLabelKey: serviceName,
						release.DPFVersionLabelKey:      release.DPFVersion(),
					},
				},
				Spec: dpuservicev1.DPUServiceSpec{
					ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
						Labels: map[string]string{
							operatorv1.DPFComponentLabelKey: serviceName,
						},
					},
					HelmChart: dpuservicev1.HelmChart{
						Source: dpuservicev1.ApplicationSource{
							RepoURL: "helmchart.com",
							Path:    "",
							Version: "v1",
							Chart:   "chart",
						},
						Values: &runtime.RawExtension{
							Raw: valuesDataWithImagePullSecrets,
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "Substitute images in flannel DPUService",
			in: &dpuservicev1.DPUService{
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				ObjectMeta: metav1.ObjectMeta{
					Name: operatorv1.FlannelName.String(),
				},
				Spec: dpuservicev1.DPUServiceSpec{
					HelmChart: dpuservicev1.HelmChart{
						Values: &runtime.RawExtension{
							Raw: initialValuesData,
						},
					},
				},
			},
			vars: flannelImageVariables,
			want: &dpuservicev1.DPUService{
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				ObjectMeta: metav1.ObjectMeta{
					Name: operatorv1.FlannelName.String(),
					Labels: map[string]string{
						operatorv1.DPFComponentLabelKey: operatorv1.FlannelName.String(),
						release.DPFVersionLabelKey:      release.DPFVersion(),
					},
				},
				Spec: dpuservicev1.DPUServiceSpec{
					ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
						Labels: map[string]string{
							operatorv1.DPFComponentLabelKey: operatorv1.FlannelName.String(),
						},
					},
					HelmChart: dpuservicev1.HelmChart{
						Source: dpuservicev1.ApplicationSource{
							RepoURL: "oci://example.com",
							Path:    "",
							Version: "v0.1.0",
							Chart:   "dpu-networking",
						},
						Values: &runtime.RawExtension{
							Raw: valuesDataWithFlannelVariables,
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "Substitute podCIDR in flannel DPUService",
			in: &dpuservicev1.DPUService{
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				ObjectMeta: metav1.ObjectMeta{
					Name: operatorv1.FlannelName.String(),
				},
				Spec: dpuservicev1.DPUServiceSpec{
					HelmChart: dpuservicev1.HelmChart{
						Values: &runtime.RawExtension{
							Raw: initialValuesData,
						},
					},
				},
			},
			vars: flannelPodCIDRVariables,
			want: &dpuservicev1.DPUService{
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				ObjectMeta: metav1.ObjectMeta{
					Name: operatorv1.FlannelName.String(),
					Labels: map[string]string{
						operatorv1.DPFComponentLabelKey: operatorv1.FlannelName.String(),
						release.DPFVersionLabelKey:      release.DPFVersion(),
					},
				},
				Spec: dpuservicev1.DPUServiceSpec{
					ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
						Labels: map[string]string{
							operatorv1.DPFComponentLabelKey: operatorv1.FlannelName.String(),
						},
					},
					HelmChart: dpuservicev1.HelmChart{
						Source: dpuservicev1.ApplicationSource{
							RepoURL: "oci://example.com",
							Path:    "",
							Version: "v0.1.0",
							Chart:   "dpu-networking",
						},
						Values: &runtime.RawExtension{
							Raw: valuesDataWithFlannelPodCIDR,
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name:              "Preserve legacy IPv4 prefix spelling in flannel DPUService",
			in:                flannelFamilyInput,
			vars:              flannelLegacyVariables,
			wantFlannelValues: flannelLegacyValues,
		},
		{
			name:              "Render IPv6-only flannel DPUService",
			in:                flannelFamilyInput,
			vars:              flannelIPv6Variables,
			wantFlannelValues: flannelIPv6Values,
		},
		{
			name:              "Render dual-stack flannel DPUService",
			in:                flannelFamilyInput,
			vars:              flannelDualStackVariables,
			wantFlannelValues: flannelDualStackValues,
		},
		{
			name: "cni installer sets cniBinDir",
			in: &dpuservicev1.DPUService{
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				ObjectMeta: metav1.ObjectMeta{
					Name: operatorv1.CNIInstallerName.String(),
				},
				Spec: dpuservicev1.DPUServiceSpec{
					HelmChart: dpuservicev1.HelmChart{
						Values: &runtime.RawExtension{
							Raw: initialValuesData,
						},
					},
				},
			},
			vars: withCNIBinDirVariables,
			want: &dpuservicev1.DPUService{
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				ObjectMeta: metav1.ObjectMeta{
					Name: operatorv1.CNIInstallerName.String(),
					Labels: map[string]string{
						operatorv1.DPFComponentLabelKey: operatorv1.CNIInstallerName.String(),
						release.DPFVersionLabelKey:      release.DPFVersion(),
					},
				},
				Spec: dpuservicev1.DPUServiceSpec{
					ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
						Labels: map[string]string{
							operatorv1.DPFComponentLabelKey: operatorv1.CNIInstallerName.String(),
						},
					},
					HelmChart: dpuservicev1.HelmChart{
						Source: dpuservicev1.ApplicationSource{
							RepoURL: "oci://example.com",
							Path:    "",
							Version: "v0.1.0",
							Chart:   "dpu-networking",
						},
						Values: &runtime.RawExtension{
							Raw: cniInstallerWithCNIBinDirValuesData,
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "opentelemetry-collector sets logging and metrics endpoint, transport and CA certificate",
			in: &dpuservicev1.DPUService{
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				ObjectMeta: metav1.ObjectMeta{
					Name: operatorv1.OpenTelemetryCollectorName.String(),
				},
				Spec: dpuservicev1.DPUServiceSpec{
					HelmChart: dpuservicev1.HelmChart{
						Values: &runtime.RawExtension{
							Raw: initialValuesData,
						},
					},
				},
			},
			vars: otelVariables,
			want: &dpuservicev1.DPUService{
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				ObjectMeta: metav1.ObjectMeta{
					Name: operatorv1.OpenTelemetryCollectorName.String(),
					Labels: map[string]string{
						operatorv1.DPFComponentLabelKey: operatorv1.OpenTelemetryCollectorName.String(),
						release.DPFVersionLabelKey:      release.DPFVersion(),
					},
				},
				Spec: dpuservicev1.DPUServiceSpec{
					ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
						Labels: map[string]string{
							operatorv1.DPFComponentLabelKey: operatorv1.OpenTelemetryCollectorName.String(),
						},
					},
					HelmChart: dpuservicev1.HelmChart{
						Source: dpuservicev1.ApplicationSource{
							RepoURL: "oci://example.com",
							Path:    "",
							Version: "v0.1.0",
							Chart:   "dpu-networking",
						},
						Values: &runtime.RawExtension{
							Raw: valuesDataWithOtelVariables,
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "DPUService with resources",
			in: &dpuservicev1.DPUService{
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				ObjectMeta: metav1.ObjectMeta{
					Name: operatorv1.SRIOVDevicePluginName.String(),
				},
				Spec: dpuservicev1.DPUServiceSpec{
					HelmChart: dpuservicev1.HelmChart{
						Values: &runtime.RawExtension{
							Raw: initialValuesData,
						},
					},
				},
			},
			vars: func() Variables {
				vars := newDefaultVariables(defaults)
				vars.Resources[operatorv1.SRIOVDevicePluginName.WithContainer(operatorv1.SRIOVDevicePluginContainer)] = corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
				}
				return vars
			}(),
			want: &dpuservicev1.DPUService{
				TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
				ObjectMeta: metav1.ObjectMeta{
					Name: operatorv1.SRIOVDevicePluginName.String(),
					Labels: map[string]string{
						operatorv1.DPFComponentLabelKey: operatorv1.SRIOVDevicePluginName.String(),
						release.DPFVersionLabelKey:      release.DPFVersion(),
					},
				},
				Spec: dpuservicev1.DPUServiceSpec{
					ServiceDaemonSet: &dpuservicev1.ServiceDaemonSetValues{
						Labels: map[string]string{
							operatorv1.DPFComponentLabelKey: operatorv1.SRIOVDevicePluginName.String(),
						},
					},
					HelmChart: dpuservicev1.HelmChart{
						Source: dpuservicev1.ApplicationSource{
							RepoURL: "oci://example.com",
							Path:    "",
							Version: "v0.1.0",
							Chart:   "dpu-networking",
						},
						Values: &runtime.RawExtension{
							Raw: func() []byte {
								valuesWithResources := initialValuesObject.DeepCopy()
								valuesWithResources.Object[operatorv1.SRIOVDevicePluginName.String()] = map[string]interface{}{
									"enabled": true,
									"kubeSriovDevicePlugin": map[string]interface{}{
										"configInit": map[string]interface{}{
											"image": map[string]interface{}{
												"repository": "example.com/dpf-system",
												"tag":        "v0.1.0",
											},
										},
										"kubeSriovdp": map[string]interface{}{
											"resources": map[string]interface{}{
												"limits": map[string]interface{}{
													"cpu":    "500m",
													"memory": "512Mi",
												},
												"requests": map[string]interface{}{
													"cpu":    "500m",
													"memory": "512Mi",
												},
											},
										},
									},
								}
								data, _ := json.Marshal(valuesWithResources)
								return data
							}(),
						},
					},
				},
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			un, err := runtime.DefaultUnstructuredConverter.ToUnstructured(tt.in)
			g.Expect(err).ToNot(HaveOccurred())

			f := &fromDPUService{
				name:       operatorv1.ComponentName(tt.in.Name),
				dpuService: &unstructured.Unstructured{Object: un},
			}
			tt.vars.HelmCharts[componentName] = "helmchart.com/chart:v1"

			got, err := f.GenerateManifests(context.Background(), tt.vars)
			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
			}
			if !tt.wantErr {
				g.Expect(err).NotTo(HaveOccurred())
			}

			// If a DPUService shouldn't be generated expect the list of objects to be empty.
			if tt.want == nil && tt.wantFlannelValues == nil {
				g.Expect(got).To(BeEmpty())
				return
			}
			g.Expect(got).To(HaveLen(1))
			// convert to concrete type so we can compare to tt.want
			gotUnstructured, ok := got[0].(*unstructured.Unstructured)
			g.Expect(ok).To(BeTrue())
			gott := &dpuservicev1.DPUService{}
			err = runtime.DefaultUnstructuredConverter.FromUnstructured(gotUnstructured.UnstructuredContent(), gott)
			g.Expect(err).ToNot(HaveOccurred())

			if tt.wantFlannelValues != nil {
				g.Expect(flannelChartValues(t, gott)).To(HaveKeyWithValue("flannel", tt.wantFlannelValues))
				return
			}

			g.Expect(gott).To(BeComparableTo(tt.want, cmpopts.IgnoreMapEntries(func(k, _ string) bool {
				return k == applysetPartOfLabel
			})))
		})
	}
}

func Test_fromDPUService_ReadyCheck(t *testing.T) {
	g := NewWithT(t)

	s := scheme.Scheme
	g.Expect(dpuservicev1.AddToScheme(s)).To(Succeed())

	dpuService := &dpuservicev1.DPUService{
		TypeMeta: metav1.TypeMeta{Kind: "DPUService"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "testService",
			Namespace: "testNamespace",
		},
		Spec:   dpuservicev1.DPUServiceSpec{},
		Status: dpuservicev1.DPUServiceStatus{},
	}
	tests := []struct {
		name       string
		conditions []metav1.Condition
		wantErr    bool
	}{
		{
			name:       "error if object has nil conditions",
			conditions: nil,
			wantErr:    true,
		},
		{
			name:       "error if object has no conditions",
			conditions: []metav1.Condition{},
			wantErr:    true,
		},
		{
			name: "error if object has no Ready condition",
			conditions: []metav1.Condition{
				{
					Type:   "UnrelatedCondition",
					Status: "True",
				},
			},
			wantErr: true,
		},
		{
			name: "error if object has Ready condition with status: False",
			conditions: []metav1.Condition{
				{
					Type:   "UnrelatedCondition",
					Status: "False",
				},
			},
			wantErr: true,
		},
		{
			name: "error if object has Ready condition with status: Unknown",
			conditions: []metav1.Condition{
				{
					Type:   "UnrelatedCondition",
					Status: "Unknown",
				},
			},
			wantErr: true,
		},
		{
			name: "succeed if has condition Ready with status True",
			conditions: []metav1.Condition{
				{
					Type:   "Ready",
					Status: "True",
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dpuService.Status.Conditions = tt.conditions
			testClient := fake.NewClientBuilder().WithScheme(s).WithObjects(dpuService).Build()
			f := &fromDPUService{
				name: operatorv1.ComponentName(dpuService.Name),
				dpuService: &unstructured.Unstructured{
					Object: map[string]interface{}{
						"metadata": map[string]interface{}{
							"name":      dpuService.Name,
							"namespace": dpuService.Namespace,
						},
					},
				},
			}
			config := &operatorv1.DPFOperatorConfig{}
			config.SetNamespace(dpuService.Namespace)
			config.Status.Version = ptr.To("1.2.3")
			err := f.IsReadyForUpgrade(context.Background(), testClient, config)
			g.Expect(err != nil).To(Equal(tt.wantErr))

		})
	}
}

func Test_parseHelmChartString(t *testing.T) {

	tests := []struct {
		name    string
		input   string
		want    *HelmChartSource
		wantErr bool
	}{
		{
			name:  "correctly parse a valid helmChart string",
			input: "oci://example.com/example-chart:v0.1.0",
			want: &HelmChartSource{
				Repo:    "oci://example.com",
				Version: "v0.1.0",
				Chart:   "example-chart",
			},
			wantErr: false,
		},

		{
			name:    "error if version not present",
			input:   "oci://example.com/example-chart",
			wantErr: true,
		},
		{
			name:    "error if repo prefix is missing",
			input:   "example-chart:v0.1.0",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseHelmChartString(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("ParseHelmChartString() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ParseHelmChartString() got = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_parseImageString(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want *image
	}{
		{
			name: "correctly parse image reference with tag",
			in:   "docker.com/image:v1.0",
			want: &image{
				repoImage: "docker.com/image",
				tag:       "v1.0",
			},
		},
		{
			name: "correctly parse image reference with tag and digest",
			in:   "docker.com/image:v1.0@sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
			want: &image{
				repoImage: "docker.com/image",
				tag:       "v1.0@sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
			},
		},
		{
			name: "correctly parse image reference with digest only",
			in:   "docker.com/image@sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
			want: &image{
				repoImage: "docker.com/image@sha256",
				tag:       "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
			},
		},
		{
			name: "leave tag empty for image reference without tag",
			in:   "docker.com/image",
			want: &image{
				repoImage: "docker.com/image",
				tag:       "",
			},
		},
		{
			name: "keep the registry port in the repository",
			in:   "mirror.example.com:5000/dpf/multus-cni",
			want: &image{
				repoImage: "mirror.example.com:5000/dpf/multus-cni",
				tag:       "",
			},
		},
		{
			name: "split the tag after a registry port",
			in:   "mirror.example.com:5000/dpf/multus-cni:v3.9.3@sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
			want: &image{
				repoImage: "mirror.example.com:5000/dpf/multus-cni",
				tag:       "v3.9.3@sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseImageString(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseImageString() got = %v, want %v", got, tt.want)
			}
		})
	}
}

// tracingValues applies edits to an empty DPUService and returns the resulting Helm values.
func tracingValues(g Gomega, edits []StructuredEdit) map[string]interface{} {
	dpuService := &dpuservicev1.DPUService{}
	for _, edit := range edits {
		g.Expect(edit(dpuService)).To(Succeed())
	}
	if dpuService.Spec.HelmChart.Values == nil {
		return nil
	}
	values, ok := dpuService.Spec.HelmChart.Values.Object.(*unstructured.Unstructured)
	g.Expect(ok).To(BeTrue())
	return values.UnstructuredContent()
}

func Test_tracingValueEdits(t *testing.T) {
	t.Run("no edits without an endpoint", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(tracingValueEdits(Variables{}, operatorv1.SFCControllerName)).To(BeEmpty())
	})

	t.Run("no edits when the component opted out", func(t *testing.T) {
		g := NewWithT(t)
		vars := Variables{DisableTracing: map[operatorv1.ComponentName]bool{operatorv1.SFCControllerName: true}}
		vars.Tracing.Endpoint = "http://10.0.0.1:30050"
		g.Expect(tracingValueEdits(vars, operatorv1.SFCControllerName)).To(BeEmpty())
		g.Expect(tracingValueEdits(vars, operatorv1.ServiceSetControllerName)).NotTo(BeEmpty())
	})

	t.Run("sets endpoint, transport and CA under the component", func(t *testing.T) {
		g := NewWithT(t)
		vars := Variables{}
		vars.Tracing.OpenTelemetryCollectorGenericVariables = OpenTelemetryCollectorGenericVariables{
			Endpoint:  "http://10.0.0.1:30050",
			Transport: "grpc",
			CACert:    "pem",
		}
		g.Expect(tracingValues(g, tracingValueEdits(vars, operatorv1.SFCControllerName))).To(Equal(map[string]interface{}{
			"sfc-controller": map[string]interface{}{
				"tracing": map[string]interface{}{"endpoint": "http://10.0.0.1:30050", "transport": "grpc", "caPEM": "pem"},
			},
		}))
	})

	t.Run("sets the settings that differ from the controllers' defaults", func(t *testing.T) {
		g := NewWithT(t)
		vars := Variables{}
		vars.Tracing.Endpoint = "http://10.0.0.1:30050"
		vars.Tracing.RecordIdleReconciles = true
		vars.Tracing.RecordUnchangedReconciles = true
		vars.Tracing.SamplingPercent = ptr.To[int32](0)
		vars.Tracing.RolloutTimeout = ptr.To(30 * time.Minute)
		g.Expect(tracingValues(g, tracingValueEdits(vars, operatorv1.SFCControllerName))).To(Equal(map[string]interface{}{
			"sfc-controller": map[string]interface{}{
				"tracing": map[string]interface{}{
					"endpoint":                  "http://10.0.0.1:30050",
					"recordIdleReconciles":      true,
					"recordUnchangedReconciles": true,
					"samplingPercent":           int32(0),
					"rolloutTimeout":            "30m0s",
				},
			},
		}))
	})

	t.Run("sets no setting at the controllers' defaults", func(t *testing.T) {
		g := NewWithT(t)
		vars := Variables{}
		vars.Tracing.Endpoint = "http://10.0.0.1:30050"
		vars.Tracing.SamplingPercent = ptr.To[int32](100)
		vars.Tracing.RolloutTimeout = ptr.To(time.Hour)
		g.Expect(tracingValues(g, tracingValueEdits(vars, operatorv1.SFCControllerName))).To(Equal(map[string]interface{}{
			"sfc-controller": map[string]interface{}{
				"tracing": map[string]interface{}{"endpoint": "http://10.0.0.1:30050"},
			},
		}))
	})

	t.Run("omits transport and CA when unset", func(t *testing.T) {
		g := NewWithT(t)
		vars := Variables{}
		vars.Tracing.Endpoint = "http://10.0.0.1:30050"
		g.Expect(tracingValues(g, tracingValueEdits(vars, operatorv1.SFCControllerName))).To(Equal(map[string]interface{}{
			"sfc-controller": map[string]interface{}{
				"tracing": map[string]interface{}{"endpoint": "http://10.0.0.1:30050"},
			},
		}))
	})
}

func Test_serviceChainSetControllerTracingValues(t *testing.T) {
	g := NewWithT(t)
	vars := Variables{}
	vars.Tracing.Endpoint = "http://10.0.0.1:30050"
	vars.OpenTelemetryCollector.Tracing.Endpoint = "http://192.0.2.1:30050"

	component := newServiceChainSetControllerObjects(nil)
	g.Expect(tracingValues(g, component.extraPerDPUClusterEdits(vars, nil))).To(Equal(map[string]interface{}{
		"servicechainset-controller": map[string]interface{}{
			"tracing": map[string]interface{}{"endpoint": "http://10.0.0.1:30050"},
		},
	}))
}

func Test_sfcControllerEditsTracingValues(t *testing.T) {
	tracingOf := func(g Gomega, vars Variables) interface{} {
		edits, err := sfcControllerEdits(vars)
		g.Expect(err).NotTo(HaveOccurred())
		values := tracingValues(g, edits)
		return values["sfc-controller"].(map[string]interface{})["tracing"]
	}

	configured := func() Variables {
		vars := Variables{
			Namespace:               "dpf-operator-system",
			DisableSystemComponents: map[operatorv1.ComponentName]bool{operatorv1.OpenTelemetryCollectorName: false},
		}
		vars.OpenTelemetryCollector.Tracing.Endpoint = "http://10.0.0.1:30050"
		return vars
	}

	t.Run("uses the DPU cluster collector", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(tracingOf(g, configured())).To(Equal(map[string]interface{}{
			"dpuCollector": true, "transport": "http",
		}))
	})

	t.Run("exports to the endpoint directly when the collector is not deployed", func(t *testing.T) {
		g := NewWithT(t)
		vars := configured()
		vars.DisableSystemComponents[operatorv1.OpenTelemetryCollectorName] = true
		g.Expect(tracingOf(g, vars)).To(Equal(map[string]interface{}{
			"endpoint": "http://10.0.0.1:30050",
		}))
	})

	t.Run("sets none without an endpoint of the DPU clusters", func(t *testing.T) {
		g := NewWithT(t)
		vars := configured()
		vars.OpenTelemetryCollector.Tracing.Endpoint = ""
		g.Expect(tracingOf(g, vars)).To(BeNil())
	})

	t.Run("sets none when the controller opted out", func(t *testing.T) {
		g := NewWithT(t)
		vars := configured()
		vars.DisableTracing = map[operatorv1.ComponentName]bool{operatorv1.SFCControllerName: true}
		g.Expect(tracingOf(g, vars)).To(BeNil())
	})

	t.Run("passes the settings that differ from the defaults", func(t *testing.T) {
		g := NewWithT(t)
		vars := configured()
		vars.Tracing.RecordUnchangedReconciles = true
		vars.Tracing.SamplingPercent = ptr.To[int32](25)
		vars.Tracing.RolloutTimeout = ptr.To(30 * time.Minute)
		g.Expect(tracingOf(g, vars)).To(Equal(map[string]interface{}{
			"dpuCollector": true, "transport": "http",
			"recordUnchangedReconciles": true, "samplingPercent": int32(25), "rolloutTimeout": "30m0s",
		}))
	})
}

// TestFlannelPodCIDRs checks family-specific ranges and validation errors.
func TestFlannelPodCIDRs(t *testing.T) {
	tests := []struct {
		name      string
		policy    operatorv1.IPFamilyPolicy
		podCIDR   *string
		podCIDRv6 *string
		mode      operatorv1.DeploymentMode
		mtu       int
		wantV4    string
		wantV6    string
		wantErr   string
	}{
		{
			name:   "default IPv4",
			wantV4: DefaultFlannelPodCIDR,
		},
		{
			name:   "explicit IPv4 policy",
			policy: operatorv1.IPFamilyPolicyIPv4,
			wantV4: DefaultFlannelPodCIDR,
		},
		{
			name:    "custom IPv4",
			podCIDR: ptr.To("10.244.0.0/16"),
			mtu:     1400,
			wantV4:  "10.244.0.0/16",
		},
		{
			name:    "legacy IPv4 host bits are preserved",
			podCIDR: ptr.To("10.244.0.1/16"),
			wantV4:  "10.244.0.1/16",
		},
		{
			name:    "legacy IPv4 prefix spelling is preserved",
			podCIDR: ptr.To("10.244.0.0/014"),
			wantV4:  "10.244.0.0/014",
		},
		{
			name:      "dual stack",
			policy:    operatorv1.IPFamilyPolicyDualStack,
			podCIDR:   ptr.To("10.244.0.0/16"),
			podCIDRv6: ptr.To("fd00:1234::/52"),
			wantV4:    "10.244.0.0/16",
			wantV6:    "fd00:1234::/52",
		},
		{
			name:      "IPv6 only",
			policy:    operatorv1.IPFamilyPolicyIPv6,
			podCIDRv6: ptr.To("fd00:1234::/52"),
			mtu:       1350,
			wantV6:    "fd00:1234::/52",
		},
		{
			name:    "IPv6 requires podCIDRv6",
			policy:  operatorv1.IPFamilyPolicyIPv6,
			wantErr: "podCIDRv6 is required",
		},
		{
			name:    "dual stack requires podCIDRv6",
			policy:  operatorv1.IPFamilyPolicyDualStack,
			podCIDR: ptr.To("10.244.0.0/16"),
			wantErr: "podCIDRv6 is required",
		},
		{
			name:      "dual stack requires podCIDR",
			policy:    operatorv1.IPFamilyPolicyDualStack,
			podCIDRv6: ptr.To("fd00:1234::/52"),
			wantErr:   "podCIDR is required",
		},
		{
			name:    "empty IPv4 range",
			podCIDR: ptr.To(""),
			wantErr: "podCIDR is required",
		},
		{
			name:    "invalid IPv4 range",
			podCIDR: ptr.To("invalid"),
			wantErr: "invalid flannel pod CIDR",
		},
		{
			name:    "IPv6 in podCIDR",
			podCIDR: ptr.To("fd00::/52"),
			wantErr: "invalid flannel pod CIDR",
		},
		{
			name:    "mapped IPv4 in podCIDR",
			podCIDR: ptr.To("::ffff:10.244.0.0/112"),
			wantErr: "invalid flannel pod CIDR",
		},
		{
			name:      "IPv4 in podCIDRv6",
			policy:    operatorv1.IPFamilyPolicyIPv6,
			podCIDRv6: ptr.To("10.244.0.0/16"),
			wantErr:   "invalid flannel pod CIDR",
		},
		{
			name:      "swapped dual-stack fields",
			policy:    operatorv1.IPFamilyPolicyDualStack,
			podCIDR:   ptr.To("fd00:1234::/52"),
			podCIDRv6: ptr.To("10.244.0.0/16"),
			wantErr:   "invalid flannel pod CIDR",
		},
		{
			name:      "IPv4 forbids podCIDRv6",
			podCIDRv6: ptr.To("fd00::/52"),
			wantErr:   "podCIDRv6 is only allowed",
		},
		{
			name:      "IPv6 forbids podCIDR",
			policy:    operatorv1.IPFamilyPolicyIPv6,
			podCIDR:   ptr.To("10.244.0.0/16"),
			podCIDRv6: ptr.To("fd00::/52"),
			wantErr:   "podCIDR is only allowed",
		},
		{
			name:      "IPv6 host bits",
			policy:    operatorv1.IPFamilyPolicyIPv6,
			podCIDRv6: ptr.To("fd00::1/52"),
			wantErr:   "podCIDRv6 must be canonical",
		},
		{
			name:      "IPv6 noncanonical",
			policy:    operatorv1.IPFamilyPolicyIPv6,
			podCIDRv6: ptr.To("FD00::/52"),
			wantErr:   "podCIDRv6 must be canonical",
		},
		{
			name:      "IPv6 prefix too small",
			policy:    operatorv1.IPFamilyPolicyIPv6,
			podCIDRv6: ptr.To("fd00::/64"),
			wantErr:   "podCIDRv6 must be /48 to /60",
		},
		{
			name:      "IPv6 prefix too large",
			policy:    operatorv1.IPFamilyPolicyIPv6,
			podCIDRv6: ptr.To("fd00::/47"),
			wantErr:   "podCIDRv6 must be /48 to /60",
		},
		{
			name:      "IPv6 host trusted",
			policy:    operatorv1.IPFamilyPolicyIPv6,
			podCIDRv6: ptr.To("fd00::/52"),
			mode:      operatorv1.DeploymentModeHostTrusted,
			wantErr:   "IPv6 is only supported in zero-trust mode",
		},
		{
			name:      "IPv6 MTU too small",
			policy:    operatorv1.IPFamilyPolicyIPv6,
			podCIDRv6: ptr.To("fd00::/52"),
			mtu:       1349,
			wantErr:   "control plane MTU of at least 1350",
		},
		{
			name:      "invalid IPv6 range",
			policy:    operatorv1.IPFamilyPolicyIPv6,
			podCIDRv6: ptr.To("invalid"),
			wantErr:   "invalid flannel pod CIDR",
		},
		{
			name:      "mapped IPv4 in podCIDRv6",
			policy:    operatorv1.IPFamilyPolicyIPv6,
			podCIDRv6: ptr.To("::ffff:10.244.0.0/112"),
			wantErr:   "invalid flannel pod CIDR",
		},
		{
			name:    "unsupported policy",
			policy:  "other",
			wantErr: "unsupported flannel IP family policy",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			defaults := &release.Defaults{}
			g.Expect(defaults.Parse()).To(Succeed())
			var flannel *operatorv1.FlannelConfiguration
			if tt.podCIDR != nil || tt.podCIDRv6 != nil {
				flannel = &operatorv1.FlannelConfiguration{
					PodCIDR:   tt.podCIDR,
					PodCIDRv6: tt.podCIDRv6,
				}
			}
			mtu, mode := tt.mtu, tt.mode
			if mtu == 0 {
				mtu = 1500
			}
			if mode == "" {
				mode = operatorv1.DeploymentModeZeroTrust
			}
			config := &operatorv1.DPFOperatorConfig{
				Spec: operatorv1.DPFOperatorConfigSpec{
					ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{},
					DeploymentMode:         mode,
					Flannel:                flannel,
					Networking: &operatorv1.Networking{
						ControlPlaneMTU: ptr.To(mtu),
						IPFamilyPolicy:  tt.policy,
					},
				},
			}
			vars := VariablesFromDPFOperatorConfig(defaults, config, nil)
			v4, v6, err := flannelPodCIDRs(vars)
			if tt.wantErr != "" {
				g.Expect(err).To(MatchError(ContainSubstring(tt.wantErr)))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(v4).To(Equal(tt.wantV4))
			g.Expect(v6).To(Equal(tt.wantV6))
		})
	}
}

// TestFlannelOOBArgs preserves unrelated flags and replaces conflicting selectors.
func TestFlannelOOBArgs(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "chart defaults",
			want: []string{"--ip-masq", "--kube-subnet-mgr", "--iface=oob_net0"},
		},
		{
			name: "preserve custom flags",
			args: []string{"--kube-subnet-mgr", "--v=2", "--iface=eth0"},
			want: []string{"--kube-subnet-mgr", "--v=2", "--iface=oob_net0"},
		},
		{
			name: "replace separate selector values",
			args: []string{"--iface", "eth0", "--iface-regex=eth.*", "--iface-can-reach", "192.0.2.1", "--ip-masq"},
			want: []string{"--ip-masq", "--iface=oob_net0"},
		},
		{
			name: "idempotent selector",
			args: []string{"--kube-subnet-mgr", "--iface=oob_net0"},
			want: []string{"--kube-subnet-mgr", "--iface=oob_net0"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			service := &dpuservicev1.DPUService{}
			if tt.args != nil {
				g.Expect(dpuServiceAddValueEdit(tt.args, "flannel", "flannel", "args")(service)).To(Succeed())
			}
			g.Expect(flannelOOBArgsEdit()(service)).To(Succeed())
			g.Expect(flannelOOBArgsEdit()(service)).To(Succeed())
			values := flannelChartValues(t, service)
			args, _, err := unstructured.NestedStringSlice(values, "flannel", "flannel", "args")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(args).To(Equal(tt.want))
		})
	}
}

// flannelChartValues decodes serialized Helm values as Kubernetes unstructured data.
func flannelChartValues(t *testing.T, service *dpuservicev1.DPUService) map[string]interface{} {
	t.Helper()
	g := NewWithT(t)
	data, err := json.Marshal(service.Spec.HelmChart.Values)
	g.Expect(err).NotTo(HaveOccurred())
	values := map[string]interface{}{}
	g.Expect(json.Unmarshal(data, &values)).To(Succeed())
	return values
}
