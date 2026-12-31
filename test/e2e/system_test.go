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

package e2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	internalutils "github.com/nvidia/doca-platform/internal/utils"
	rshimconsoleutils "github.com/nvidia/doca-platform/test/utils/rshimconsole"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	machineryruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var input *systemTestInput
var vpcOvnInput = &vpcOvnTestInput{}

func disruptiveUpgradeInput(input *systemTestInput) DisruptiveUpgradeInput {
	target := DisruptiveUpgradeInput{
		ManagementClient:     input.client,
		Deployment:           client.ObjectKey{Namespace: dpfOperatorSystemNamespace, Name: "dpf-dpudeployment"},
		ServiceName:          "example",
		ServiceConfiguration: "dpudeployment-example-serviceconfiguration",
		NumberOfDPUNodes:     input.numberOfDPUNodes,
		NumberOfDPUsPerNode:  input.numberOfDPUsPerNode,
	}
	if len(dpuClusterClient) != 0 {
		target.HostedClient = dpuClusterClient[0]
	}
	return target
}

func serviceLifecycleInput(input *systemTestInput, namespace string) ServiceLifecycleInput {
	target := ServiceLifecycleInput{
		ManagementClient:   input.client,
		HostedClient:       dpuClusterClient[0],
		Namespace:          namespace,
		ServiceTemplate:    input.dpuService,
		InterfaceTemplate:  input.dpuServiceInterface,
		ChainTemplate:      input.dpuServiceChain,
		DeploymentSelector: client.MatchingLabels{"app.kubernetes.io/name": "hello-world"},
		SkipCleanup:        input.cleanupFlags.SkipCleanup,
	}
	if len(input.pullSecretNames) != 0 {
		target.PullSecretName = input.pullSecretNames[0]
	}
	return target
}

func ipamInput(input *systemTestInput) IPAMInput {
	Expect(input.dpuClusters).ToNot(BeEmpty())
	return IPAMInput{
		ManagementClient: input.client,
		HostedClient:     dpuClusterClient[0],
		Namespace:        dpuServiceIPAMNamespace,
		DPUClusterName:   input.dpuClusters[0].Name,
	}
}

func SetInput() {
	By("Validating the input")
	validateFlags()
	validateRequiredConfigFields()

	var dpfOperatorConfig *operatorv1.DPFOperatorConfig
	if reuseExistingDeployment() {
		var err error
		dpfOperatorConfig, err = internalutils.GetDPFOperatorConfig(ctx, testClient)
		Expect(err).NotTo(HaveOccurred())
	} else if conf.DPFOperatorConfigPath != nil {
		By("Loading operatorConfig for the test from " + *conf.DPFOperatorConfigPath)
		dpfOperatorConfig = dpfOperatorConfigFromFile(*conf.DPFOperatorConfigPath)
	} else {
		By("Setting operatorConfig for the test")
		dpfOperatorConfig = generateDPFOperatorConfig()
	}

	input = &systemTestInput{
		namespace:        dpfOperatorSystemNamespace,
		config:           dpfOperatorConfig,
		pullSecretNames:  dpfOperatorConfig.Spec.ImagePullSecrets,
		client:           testClient,
		restConfig:       restConfig,
		cleanupFlags:     cleanupFlags,
		bfbImageURL:      bfbImageURL,
		bfsOsIsoURL:      bfsOsIsoURL,
		bfsPldmFwBundles: bfsPldmFwBundles,
		bfsNicFwURL:      bfsNicFwURL,
	}
	input.applyConfig(*conf)
	if airgappedTest {
		Expect(isUpgradePhase()).To(BeFalse(), "AIRGAPPED_TEST is not supported for the upgrade suites")
	}
	applyAirgap(input, reuseExistingDeployment())
}

// reuseExistingDeployment selects explicit reuse or the existing OpenShift deployment.
func reuseExistingDeployment() bool {
	return conf.ReuseExistingCluster || isGinkgoLabelApplied(Domain.OCP)
}

// dpfOperatorConfigFromFile loads the DPFOperatorConfig from the manifest
// referenced by the e2e config file. The upgrade paths set this path so every
// phase uses the config shape of the release it installs or validates: fields
// added to the API during the release cycle are expressed in the per-release
// manifests instead of being generated from the current Go types.
func dpfOperatorConfigFromFile(path string) *operatorv1.DPFOperatorConfig {
	dpfOperatorConfig := &operatorv1.DPFOperatorConfig{}
	obj := unstructuredFromFile(path)
	Expect(machineryruntime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, dpfOperatorConfig)).To(Succeed())
	Expect(dpfOperatorConfig.GetName()).To(Equal(configName),
		"DPFOperatorConfig manifest %s must use the singleton name %q", path, configName)
	Expect(dpfOperatorConfig.GetNamespace()).To(Equal(dpfOperatorSystemNamespace),
		"DPFOperatorConfig manifest %s must use the namespace %q", path, dpfOperatorSystemNamespace)

	// The OpenTelemetry collector endpoint and, in zero-trust, the API server
	// VIP/port are runtime values a static per-release manifest cannot carry,
	// so inject them here mirroring generateDPFOperatorConfig.
	injectOTEL := dpfOperatorConfig.Spec.Monitoring != nil && dpfOperatorConfig.MonitoringEnabled() &&
		dpfOperatorConfig.Spec.Monitoring.OpenTelemetryCollector == nil
	zeroTrust := isGinkgoLabelApplied(Domain.ZeroTrust)

	// Without an endpoint the operator does not deploy the opentelemetry-collector
	// DPUService, so inject it whenever the manifest enables monitoring without
	// configuring the collector.
	if injectOTEL {
		By("Get the OpenTelemetry export address")
		exportAddress := otelExportAddress(ctx, testClient, conf.DPUClusterPaths)
		dpfOperatorConfig.Spec.Monitoring.OpenTelemetryCollector = &operatorv1.OpenTelemetryCollectorConfiguration{
			Logging: &operatorv1.OpenTelemetryCollectorExportConfiguration{
				Endpoint: fmt.Sprintf("%s%s:%d", otelEndpointSchema, exportAddress, otelNodePort),
			},
			Metrics: &operatorv1.OpenTelemetryCollectorExportConfiguration{
				Endpoint: fmt.Sprintf("%s%s:%d", otelEndpointSchema, exportAddress, otelNodePort),
			},
		}
	}

	// Zero-trust bf.cfg generation fails without the API server VIP/port
	// (FailedToGenerateBFConfig), which the previous-release manifests predate.
	if zeroTrust {
		By("Get control plane IP")
		controlPlaneIP := getClusterControlPlaneIP(ctx, testClient)
		applyZeroTrustAPIServerOverrides(dpfOperatorConfig, controlPlaneIP)
	}

	return dpfOperatorConfig
}

// applyZeroTrustAPIServerOverrides sets Spec.Overrides.KubernetesAPIServerVIP
// and KubernetesAPIServerPort, which zero-trust bf.cfg generation requires but a
// static per-release manifest cannot carry (like the OTEL endpoint). The VIP is
// the given control-plane IP; the port comes from the test's REST config
// (default 443). Values already set on the config are left untouched.
func applyZeroTrustAPIServerOverrides(cfg *operatorv1.DPFOperatorConfig, controlPlaneIP string) {
	apiServerPort := 443
	if u, err := url.Parse(restConfig.Host); err == nil {
		if p := u.Port(); p != "" {
			if parsed, err := strconv.Atoi(p); err == nil {
				apiServerPort = parsed
			}
		}
	}
	if cfg.Spec.Overrides == nil {
		cfg.Spec.Overrides = &operatorv1.Overrides{}
	}
	if cfg.Spec.Overrides.KubernetesAPIServerVIP == nil {
		cfg.Spec.Overrides.KubernetesAPIServerVIP = ptr.To(controlPlaneIP)
	}
	if cfg.Spec.Overrides.KubernetesAPIServerPort == nil {
		cfg.Spec.Overrides.KubernetesAPIServerPort = ptr.To(apiServerPort)
	}
	By(fmt.Sprintf("Using API server VIP %s:%d for zero-trust kubeconfig",
		ptr.Deref(cfg.Spec.Overrides.KubernetesAPIServerVIP, ""),
		ptr.Deref(cfg.Spec.Overrides.KubernetesAPIServerPort, 0)))
}

// generateDPFOperatorConfig builds the DPFOperatorConfig for suites that test
// the current release. It embeds runtime values (control plane IP, API server
// VIP and port) and Ginkgo-label-driven variants, which is why these suites do
// not load the config from a file.
func generateDPFOperatorConfig() *operatorv1.DPFOperatorConfig {
	By("Get control plane IP")
	controlPlaneIP := getClusterControlPlaneIP(ctx, testClient)

	var bfbPVCName *string
	if conf.ProvisioningControllerPVCPath != nil {
		bfbPVCName = ptr.To("bfb-pvc")
	}
	dpfOperatorConfig := &operatorv1.DPFOperatorConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      configName,
			Namespace: dpfOperatorSystemNamespace,
			Labels:    CleanupScope.Suite,
		},
		Spec: operatorv1.DPFOperatorConfigSpec{
			DeploymentMode: operatorv1.DeploymentModeHostTrusted,
			ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{
				BFBPersistentVolumeClaimName: bfbPVCName,
			},
			StaticClusterManager: &operatorv1.StaticClusterManagerConfiguration{
				BaseComponentConfig: operatorv1.BaseComponentConfig{
					Disable: ptr.To(false),
				},
			},
			KamajiClusterManager: &operatorv1.KamajiClusterManagerConfiguration{
				BaseComponentConfig: operatorv1.BaseComponentConfig{
					Disable: ptr.To(false),
				},
				EtcdEncryptionAtRest: etcdEncryptionAtRestConfigurationFromFile(conf.KamajiEtcdEncryptionAtRestPath),
			},
			Monitoring: &operatorv1.MonitoringConfiguration{
				Disable:                ptr.To(false),
				OpenTelemetryCollector: openTelemetryCollectorConfiguration(ctx, testClient, conf.DPUClusterPaths),
				Tracing:                tracingConfiguration(ctx, testClient),
			},
			NodeSRIOVDevicePluginController: &operatorv1.NodeSRIOVDevicePluginControllerConfiguration{
				BaseComponentConfig: operatorv1.BaseComponentConfig{
					Disable: ptr.To(false),
				},
			},
			Security: &operatorv1.SecurityConfiguration{
				Kata: &operatorv1.KataContainersConfiguration{
					BaseComponentConfig: operatorv1.BaseComponentConfig{
						Disable: ptr.To(false),
					},
				},
			},
			ImagePullSecrets: []string{dpfPullSecretName, "pull-secret-extra"},
		},
	}
	configureGeneratedDPFOperatorConfigVaultKMS(dpfOperatorConfig)

	if isGinkgoLabelApplied(Domain.ZeroTrust) {
		dpfOperatorConfig.Spec.DeploymentMode = operatorv1.DeploymentModeZeroTrust
		dpfOperatorConfig.Spec.StaticClusterManager.BaseComponentConfig.Disable = ptr.To(true)
		dpfOperatorConfig.Spec.KamajiClusterManager.BaseComponentConfig.Disable = ptr.To(false)
		dpfOperatorConfig.Spec.NodeSRIOVDevicePluginController.BaseComponentConfig.Disable = ptr.To(true)
		// discoveredDPUDeviceBMCFactoryResetPolicy is left unset on purpose: the discovery
		// controller resolves it to the default (OnInitialization), so every discovered BMC is
		// factory-reset on bootstrap, which ValidateBMCFactoryResetCompletedOnBootstrap asserts.
		dpfOperatorConfig.Spec.ProvisioningController.InstallInterface = &operatorv1.ProvisioningInstallInterface{
			InstallViaRedfish: &operatorv1.InstallViaRedfish{
				SkipDPUNodeDiscovery: ptr.To(false),
			},
		}
		// Set provisioning controller reconcile workers to 2 to test concurrency
		dpfOperatorConfig.Spec.ProvisioningController.DPUMaxConcurrentReconciles = 2
		dpfOperatorConfig.Spec.ProvisioningController.DPUDeviceMaxConcurrentReconciles = 2
		dpfOperatorConfig.Spec.DPUDetector = &operatorv1.DPUDetectorConfiguration{
			BaseComponentConfig: operatorv1.BaseComponentConfig{
				Disable: ptr.To(true),
			},
		}
		applyZeroTrustAPIServerOverrides(dpfOperatorConfig, controlPlaneIP)
	}

	if isGinkgoLabelApplied(Domain.Scale) {
		// For scale environments, the nodes are fake, therefore we can't have DPUDetector running
		dpfOperatorConfig.Spec.DPUDetector = &operatorv1.DPUDetectorConfiguration{
			BaseComponentConfig: operatorv1.BaseComponentConfig{
				Disable: ptr.To(true),
			},
		}
	}

	// CI runs the host control-plane controllers at a single replica to save
	// resources on control-plane nodes and keep logs easy to read.
	if dpfOperatorConfig.Spec.DPUServiceController == nil {
		dpfOperatorConfig.Spec.DPUServiceController = &operatorv1.DPUServiceControllerConfiguration{}
	}
	dpfOperatorConfig.Spec.ProvisioningController.Replicas = ptr.To[int32](1)
	dpfOperatorConfig.Spec.DPUServiceController.Replicas = ptr.To[int32](1)
	dpfOperatorConfig.Spec.KamajiClusterManager.Replicas = ptr.To[int32](1)
	dpfOperatorConfig.Spec.StaticClusterManager.Replicas = ptr.To[int32](1)
	dpfOperatorConfig.Spec.NodeSRIOVDevicePluginController.Replicas = ptr.To[int32](1)

	if prereqsNamespace != "" {
		if dpfOperatorConfig.Spec.Overrides == nil {
			dpfOperatorConfig.Spec.Overrides = &operatorv1.Overrides{}
		}

		dpfOperatorConfig.Spec.Overrides.ArgoCDNamespace = ptr.To(prereqsNamespace)
	}

	if isGinkgoLabelApplied(Domain.Performance) {
		apiServerHost := controlPlaneIP
		apiServerPort := defaultAPIServerPort
		if targetClusterAPIServerHost != "" {
			apiServerHost = targetClusterAPIServerHost
		} else if u, err := url.Parse(restConfig.Host); err == nil {
			if h := u.Hostname(); h != "" {
				apiServerHost = h
			}
			if p := u.Port(); p != "" {
				if parsed, err := strconv.Atoi(p); err == nil {
					apiServerPort = parsed
				}
			}
		}
		if dpfOperatorConfig.Spec.Overrides == nil {
			dpfOperatorConfig.Spec.Overrides = &operatorv1.Overrides{}
		}
		dpfOperatorConfig.Spec.Overrides.KubernetesAPIServerVIP = ptr.To(apiServerHost)
		dpfOperatorConfig.Spec.Overrides.KubernetesAPIServerPort = ptr.To(apiServerPort)
		dpfOperatorConfig.Spec.ProvisioningController.DMSTimeout = ptr.To(15 * 60)
		dpfOperatorConfig.Spec.Networking = &operatorv1.Networking{
			ControlPlaneMTU: ptr.To(performanceMTU),
			HighSpeedMTU:    ptr.To(performanceMTU),
		}
	}

	return dpfOperatorConfig
}

// ExistingClusterBeforeSuite connects to a ready deployment without provisioning it.
func ExistingClusterBeforeSuite() {
	By("Ensuring the existing DPF operator deployment is ready")
	Eventually(func(g Gomega) {
		deployment := &appsv1.Deployment{}
		g.Expect(testClient.Get(ctx, client.ObjectKey{
			Namespace: dpfOperatorSystemNamespace,
			Name:      "dpf-operator-controller-manager"},
			deployment)).To(Succeed())
		g.Expect(deployment.Status.ReadyReplicas).To(Equal(*deployment.Spec.Replicas))
	}).WithTimeout(120 * time.Second).Should(Succeed())

	By("Ensuring the existing DPFOperatorConfig is ready")
	VerifyDPFOperatorConfigReady(ctx, testClient, 15*time.Minute)

	By("Connecting to the already-provisioned DPUCluster(s)")
	provInput := getProvisionDPUClustersInput()
	WaitForExistingDPUClustersReady(ctx, provInput)
	getDPUClusterClients(ctx, provInput)
}

func SystemSetupBeforeSuite(skipSystemComponentValidation bool) {
	if Label(Domain.Scale).MatchesLabelFilter(GinkgoLabelFilter()) {
		CreateDPUWorkerNodes(ctx, input.numberOfDPUNodes)
	}

	AnnotateAndLabelNodes(ctx, input.client, input.useExternalNodeReboot)
	createEtcdEncryptionAtRestPrerequisites(
		ctx,
		input.client,
		hostClusterRESTClient,
		input.restConfig,
		input.config,
	)

	if ngcAPIKey != "" {
		createNGCImagePullSecret(ctx, input.client)
	}

	By("Deploy DPF System components")
	DeployDPFSystemComponents(ctx, DeployDPFSystemComponentsInput{
		systemNamespace:               input.namespace,
		operatorConfig:                input.config,
		ImagePullSecrets:              input.pullSecretNames,
		ProvisioningControllerPVC:     input.pvc,
		dpuDiscovery:                  input.dpuDiscovery,
		client:                        input.client,
		numberOfDPUNodes:              input.numberOfDPUNodes,
		skipSystemComponentValidation: skipSystemComponentValidation,
	})

	if input.rshimConsoleCollector != nil {
		if isGinkgoLabelApplied(Domain.ZeroTrust) {
			GinkgoWriter.Printf("Skipping rshim console collector in Zero Trust mode\n")
		} else {
			By("Deploy rshim console collector")
			err := rshimconsoleutils.Deploy(
				ctx,
				input.client,
				input.rshimConsoleCollector,
				fmt.Sprintf("%s:%s", rshimConsoleCollectorImage, tag),
				input.pullSecretNames,
				CleanupScope.Suite,
			)
			Expect(err).NotTo(HaveOccurred())
		}
	}

	if isGinkgoLabelApplied(Domain.ZeroTrust) {
		// In ZeroTrust mode, load the lab setup-info once and reuse it for the
		// script-based reboot path (nodeRebootMethod.script) and optional
		// DPUDevice.spec.values patching.
		setupInfo := loadCISetupInfo(ciSetupInfoPath)
		if serialLessDPUDevice {
			By("Recreating one DPUDevice without a serial number")
			RecreateDPUDeviceWithoutSerialNumber(ctx, input.client)
		}
		input.dpuNodeBMCs = GetDPUNodeToBMCIPs(
			ctx, input.client, input.numberOfDPUNodes, setupInfo)

		// Ensure ConfigMap and DPUNode BMC IP labels are set ahead of any DPU reaching the reboot state,
		// so the controller can drive in-cluster Redfish reboots through the named ConfigMap.
		ApplyNodeRebootConfigMap(ctx, input.client, input.nodeRebootConfigMapPath)
		PatchDPUNodesForScriptReboot(ctx, input.client, input.numberOfDPUNodes,
			input.nodeRebootConfigMap, input.dpuNodeBMCs)
		// For E/W NIC provisioning, we need to patch the DPUDevices with the expected NIC device count,
		// and optional per-serial Spec.Values from setup-info.
		PatchDPUDevicesForZeroTrust(ctx, input.client, input.totalDPUs(),
			input.numberOfCXsToConfigureViaBF4PerNode, setupInfo)
	}

	if isGinkgoLabelApplied(Domain.Performance) {
		vip := *input.config.Spec.Overrides.KubernetesAPIServerVIP
		port := *input.config.Spec.Overrides.KubernetesAPIServerPort
		PatchNFDWorkerForVIP(ctx, input.client, input.namespace, vip, port)
	}
}

// createNGCImagePullSecret creates a secret to be able to pull images from NGC, this secret can be used by DPUservices and should not be used for core components.
func createNGCImagePullSecret(ctx context.Context, testClient client.Client) {
	// Docker registry credentials
	registry := ngcRegistry
	username := ngcRegistryUsername
	password := ngcAPIKey

	// Create the auth string
	auth := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%s:%s", username, password)))

	// Build the config.json structure
	dockerConfig := map[string]interface{}{
		"auths": map[string]interface{}{
			registry: map[string]string{
				"auth": auth,
			},
		},
	}

	dockerConfigJSON, err := json.Marshal(dockerConfig)
	Expect(err).ToNot(HaveOccurred())

	labels := maps.Clone(CleanupScope.Suite)
	labels["dpu.nvidia.com/image-pull-secret"] = ""

	// Create the Secret object
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ngcPullSecretName,
			Namespace: dpfOperatorSystemNamespace,
			Labels:    labels,
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			".dockerconfigjson": dockerConfigJSON,
		},
	}

	// Create the secret
	Expect(client.IgnoreAlreadyExists(testClient.Create(ctx, secret))).NotTo(HaveOccurred())
}

// AnnotateAndLabelNodes stamps host-cluster Nodes with reboot-related labels
// consumed by the host agent. When useExternalNodeReboot is true (NIC cloud
// e2e tests), the labels make the host agent delegate host reboots to lab
// infrastructure (e.g. NIC cloud's `nic-cloud-reset`). Independent from
// ZeroTrust's in-cluster script reboot path (`nodeRebootMethod.script` set
// per-DPUNode by the e2e suite).
func AnnotateAndLabelNodes(ctx context.Context, c client.Client, useExternalNodeReboot bool) {
	nodeAnnotations := make(map[string]string)
	nodeLabels := make(map[string]string)

	if useExternalNodeReboot {
		nodeLabels["provisioning.dpu.nvidia.com/reboot-method"] = "external"
		nodeLabels["provisioning.dpu.nvidia.com/dpu-reboot-after-install"] = ""
	}

	if len(nodeAnnotations) == 0 && len(nodeLabels) == 0 {
		return
	}

	By("Annotate and Label nodes in the main cluster")
	Eventually(func(g Gomega) {
		nodes := &corev1.NodeList{}
		g.Expect(c.List(ctx, nodes)).To(Succeed())
		for _, node := range nodes.Items {
			original := node.DeepCopy()
			annotations := node.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			for k, v := range nodeAnnotations {
				annotations[k] = v
			}
			node.SetAnnotations(annotations)

			labels := node.GetLabels()
			if labels == nil {
				labels = map[string]string{}
			}
			for k, v := range nodeLabels {
				labels[k] = v
			}
			node.SetLabels(labels)

			g.Expect(c.Patch(ctx, &node, client.MergeFrom(original))).To(Succeed())
		}
	}).WithTimeout(10 * time.Second).Should(Succeed())
}

//nolint:dupl
var _ = Describe("DPF System tests - Core", SpecPriority(CoreTestPriority), Labels{Domain.DPFSystem}, func() {

	BeforeEach(func() {
		if !input.hasDpuNodes() {
			return
		}
		for _, label := range CurrentSpecReport().Labels() {
			if label != Domain.RequiresNodes {
				continue
			}

			provisioning := getProvisionDPUClustersInput()
			if conf.ReuseExistingCluster {
				By("Waiting for existing DPUs to be ready")
				Eventually(func() error {
					return verifyExpectedDPUsToBeReady(ctx, nil, provisioning, input.totalDPUs())
				}).WithContext(ctx).WithTimeout(20 * time.Minute).Should(Succeed())
			} else {
				By("Waiting for provisioning")
				VerifyDPUClusterWithNodes(ctx, provisioning)
			}

			By("Waiting for DPU cluster pods to be ready")
			VerifyClusterPods(ctx, dpuClusterClient[0], dpuClusterPodsToVerify())

			By("Waiting for DPFOperatorConfig to be ready")
			VerifyDPFOperatorConfigReady(ctx, input.client, 20*time.Minute)
		}
	})

	Context("Management networking", Serial, Labels{Domain.ZeroTrust, Domain.RequiresNodes}, func() {
		It("verify flannel pod ranges, cross-DPU traffic, MTU and VXLAN", func(ctx SpecContext) {
			ValidateManagementNetworking(ctx, input)
		}, NodeTimeout(10*time.Minute))
	})

	Context("Tenant API Service", Serial, Labels{Domain.RequiresNodes}, func() {
		It("verify Argo CD tenant Service endpoint, TLS and fresh sync", func(ctx SpecContext) {
			ValidateArgoCDTenantService(ctx, input)
		}, NodeTimeout(10*time.Minute))
	})

	Context("Encrypted Secrets", Serial, Labels{Domain.ZeroTrust}, func() {
		It("replicate and refresh secret data from OpenBao with External Secrets", func() {
			ValidateExternalSecretsOpenBaoIntegration(ctx, input)
		})
	})

	Context("DPU Deployment", Labels{Domain.ZeroTrust}, func() {
		It("create a DPUDeployment with its dependencies and ensure that the underlying objects are created", func() {
			ValidateDPUDeploymentCreation(ctx, input)
		})
		It("verify DPUDeployment and DPUServiceInterface metrics", func() {
			ValidateDPUDeploymentMetrics(ctx, input)
		})
		It("verify a non-disruptive DPUService gets a new revision when a disruptive dependency is updated", func() {
			ValidateDPUDeploymentDependentOfDisruptiveServiceGetsNewRevision(ctx, input)
		})
		It("verify deletion on a disruptive upgrade with bad parameters so that the up to date DPUService never becomes ready", func() {
			ValidateDPUDeploymentDeletionWhileDisruptiveUpgradeInProgress(ctx, input)
		})
	})

	// OCP reuse runs a pinned dev build whose CRD carries the generic IPAM fields but
	// whose controller does not render pools from them yet.
	Context("DPU Service generic IPAM fields", Labels{Domain.ZeroTrust}, func() {
		It("render IPv4 and IPv6 IPPools from subnet configurations", func() {
			ValidateDPUServiceIPAMCreationSubnetForIPv4AndIPv6(ctx, ipamInput(input))
		})
		It("render IPv4 and IPv6 CIDRPools from network configurations", func() {
			ValidateDPUServiceIPAMCreationNetworkForIPv4AndIPv6(ctx, ipamInput(input))
		})
		Context("DPUService workload address allocation", Labels{Domain.RequiresNodes}, func() {
			It("assigns an IPv6 address", func() {
				ValidateDPUServiceIPAMWorkload(ctx, input, "ipv6", "ipam_v6_if", []dpuServiceIPAMWorkloadPool{
					{family: corev1.IPv6Protocol, subnet: "2001:db8:1::/120", gateway: "2001:db8:1::1"},
				})
			})
			It("assigns IPv4 and IPv6 addresses", func() {
				ValidateDPUServiceIPAMWorkload(ctx, input, "dual-stack", "ipam_dual_if", []dpuServiceIPAMWorkloadPool{
					{family: corev1.IPv6Protocol, subnet: "2001:db8:2::/120", gateway: "2001:db8:2::1"},
					{family: corev1.IPv4Protocol, subnet: "198.51.100.0/24", gateway: "198.51.100.1"},
				})
			})
		})
	})

	Context("DPU Service IPAM", Labels{Domain.ZeroTrust, Domain.OCP}, func() {
		It("create an invalid DPUServiceIPAM and ensure that the webhook rejects the request", func() {
			ValidateDPUServiceIPAMCreationInvalid(ctx, IPAMInput{ManagementClient: input.client, Namespace: dpfOperatorSystemNamespace})
		})
		It("reconcile the legacy ipv4Subnet field as an NVIPAM IPPool", func() {
			ValidateLegacyDPUServiceIPAMCreationSubnetSplit(ctx, input)
		})
		It("verify DPUServiceIPAM metrics", func() {
			ValidateDPUServiceIPAMMetrics(ctx, input)
		})
		It("delete a DPUServiceIPAM using the legacy ipv4Subnet field and check its NVIPAM IPPool is deleted", func() {
			ValidateDPUServiceIPAMMetricsDeletion(ctx, input)
		})
		It("reconcile the legacy ipv4Network field as an NVIPAM CIDRPool", func() {
			ValidateLegacyDPUServiceIPAMCreationCidrSplit(ctx, input)
		})
		It("delete a DPUServiceIPAM using the legacy ipv4Network field and check its NVIPAM CIDRPool is deleted", func() {
			ValidateDPUServiceIPAMDeletionCidrSplit(ctx, input)
		})
	})

	Context("DPU Service Chain", Labels{Domain.ZeroTrust, Domain.OCP}, func() {
		It("create DPUServiceInterface and check that it is mirrored to each cluster", func() {
			ValidateDPUServiceInterfaceCreation(ctx, serviceLifecycleInput(input, "test-service-interface"))
		})
		It("create DPUServiceChain and check that it is mirrored to each cluster", func() {
			ValidateDPUServiceChainCreation(ctx, serviceLifecycleInput(input, "test-2"))
		})
		It("verify DPUServiceChain metrics", func() {
			ValidateDPUServiceChainMetrics(ctx, input)
		})
		It("delete the DPUServiceChain & DPUServiceInterface and check that the Sets are cleaned up", func() {
			ValidateDPUServiceChainDeletion(ctx, serviceLifecycleInput(input, "test-delete"))
		})
	})

	Context("DPU Service Credential Request", Labels{Domain.ZeroTrust, Domain.OCP}, func() {
		It("create a DPUServiceCredentialRequest and check that the credentials are created", func() {
			ValidateDPUServiceCredentialRequestCreation(ctx, input)
		})
		It("verify DPUServiceCredentialRequest metrics", func() {
			ValidateDPUServiceCredentialRequestMetrics(ctx, input)
		})
		It("delete the DPUServiceCredentialRequest and check that the credentials are deleted", func() {
			ValidateDPUServiceCredentialRequestDeletion(ctx, input)
		})
	})

	Context("DPU Service", func() {
		It("verify DPUService and DPUServiceInterface metrics", Labels{Domain.ZeroTrust}, func() {
			ValidateDPUServiceMetrics(ctx, input)
		})
		It("delete the DPUServices and check that the applications are cleaned up", Labels{Domain.ZeroTrust}, func() {
			ValidateDPUServiceDeletion(ctx, serviceLifecycleInput(input, dpuServiceNamespace))
		})
		It("verify that the ImagePullSecrets have been synced correctly and cleaned up", Labels{Domain.ZeroTrust, Domain.ImagePullSecretsSync}, func() {
			ValidateImagePullSecretsSync(ctx, input)
		})
	})

	Context("DPU Service Template", Labels{Domain.ZeroTrust, Domain.OCP}, func() {
		It("create a DPUServiceTemplate with a chart that doesn't include annotations and expect no versions in status", func() {
			ValidateDPUServiceTemplateCreationNoAnnotations(ctx, input)
		})
		It("create a DPUServiceTemplate with a chart that includes annotations and expect versions in status", func() {
			VerifyDPUServiceTemplateCreationWithAnnotations(ctx, input)
		})
		It("verify DPUServiceTemplate metrics", func() {
			VerifyDPUServiceTemplateMetrics(ctx, input)
		})
	})

	Context("Validate General DPF Metrics", Labels{Domain.ZeroTrust, Domain.OCP}, func() {
		It("should validate general DPF Metrics ", func() {
			ValidateGeneralDPFMetrics(ctx, input)
		})
	})

	Context("VAP Deprecation Warnings", Labels{Domain.ZeroTrust, Domain.OCP}, func() {
		It("verify VAP emits a warning when a deprecated field is set", func() {
			ValidateVAPDeprecationWarnings(ctx, input)
		})
	})

	Context("Cluster DNS", Labels{Domain.ZeroTrust}, func() {
		// Host cluster DNS is only wired up for DPUClusters with a keepalived VIP. Static
		// DPUClusters, which is what the cloud jobs provision, keep DNS inside the DPU cluster.
		Context("served by the host cluster", func() {
			BeforeEach(func() {
				if !hasHostClusterDNS(input) {
					Skip("Skip test as no DPUCluster exposes a keepalived VIP")
				}
			})

			It("should verify the Kamaji CoreDNS addon is disabled", func() {
				VerifyKamajiCoreDNSAddonDisabled(ctx, input)
			})

			It("should verify CoreDNS is running on the host cluster", func() {
				VerifyHostClusterCoreDNS(ctx, input)
			})

			It("should verify the DPU cluster DNS Service points at the host cluster CoreDNS", func() {
				VerifyDPUClusterDNSEndpoint(ctx, input)
			})
		})

		It("should verify each DPUCluster the host cluster does not serve keeps its own DNS", Labels{Domain.RequiresNodes}, func() {
			if !input.hasDpuNodes() {
				Skip("Skip test as there are no DPU nodes")
			}
			if hasHostClusterDNS(input) {
				Skip("Skip test as every DPUCluster is served by the host cluster")
			}
			VerifyDPUClusterServesOwnDNS(ctx, input)
		})

		It("should resolve a Service name from a DPU cluster Pod", Labels{Domain.RequiresNodes, Domain.OCP}, func() {
			if !input.hasDpuNodes() {
				Skip("Skip test as there are no DPU nodes")
			}
			ValidateDPUClusterDNSResolution(ctx, input)
		})
	})

	Context("Observability", Labels{Domain.Observability, Domain.ZeroTrust}, func() {
		Context("Monitoring", func() {
			Context("Metrics Collection", Labels{Domain.ZeroTrust, Domain.OCP}, func() {
				It("validate host cluster kube-state-metrics is accessible", func() {
					VerifyHostKSMMetricsCollection(ctx)
				})
				It("validate DPU cluster kube-state-metrics is accessible", func() {
					By("Waiting for DPU cluster kube-state-metrics to be ready")
					VerifyClusterPods(ctx, input.client, []string{"in-cluster-kube-state-metrics"})
					By("Validating DPU cluster kube-state-metrics accessibility")
					VerifyDPUKSMMetricsCollection(ctx, input)
				})
				It("validate DPF metrics are scraped into Prometheus", func() {
					ValidateDPFMetricsScrapedByPrometheus(ctx)
				})
				It("validate all Prometheus scrape targets are healthy", func() {
					ValidatePrometheusTargetsHealthy(ctx, input)
				})
			})

			Context("Node Problem Detector", Labels{Domain.ZeroTrust, Domain.RequiresNodes, Domain.OCP}, func() {
				It("validate node-problem-detector is reporting DPU-specific node conditions", func() {
					if !input.hasDpuNodes() {
						Skip("Skip Node Problem Detector test as there are no DPU nodes")
					}
					By("Waiting for node-problem-detector to be ready")
					VerifyClusterPods(ctx, dpuClusterClient[0], []string{"node-problem-detector"})
					By("Validating node-problem-detector conditions for DPU nodes")
					VerifyNodeProblemDetectorConditions(ctx, input)
				})
			})
		})
		Context("Logging Infrastructure", func() {
			Context("Component Deployment", func() {
				It("should verify OpenTelemetry Collector DaemonSets running in host cluster", func() {
					By("Running in host cluster")
					VerifyClusterPods(ctx, input.client, []string{"opentelemetry-collector"})
				})
				It("should verify OpenTelemetry Collector DaemonSets running in DPU cluster", Labels{Domain.RequiresNodes}, func() {
					if !input.hasDpuNodes() {
						Skip("Skip test as there are no DPU nodes")
					}
					By("Running in DPUCluster")
					VerifyClusterPods(ctx, dpuClusterClient[0], []string{"opentelemetry-collector"})
				})
			})

			Context("Configuration", func() {
				It("should verify DPU cluster collector configuration", Labels{Domain.RequiresNodes}, func() {
					if !input.hasDpuNodes() {
						Skip("Skip test as there are no DPU nodes")
					}
					ValidateDPUClusterOpenTelemetryConfiguration(ctx, input)
				})
				It("should run an additional collector from a user DPUService", Labels{Domain.RequiresNodes}, func() {
					if !input.hasDpuNodes() {
						Skip("Skip test as there are no DPU nodes")
					}
					ValidateAdditionalDPUCollector(ctx, input)
				})
			})

			Context("Log Flow", func() {
				It("should collect and forward logs from management cluster to Loki", func() {
					ValidateManagementClusterLogFlow(ctx, input)
				})

				It("should collect and forward logs from DPU cluster to Loki", Labels{Domain.RequiresNodes}, func() {
					if !input.hasDpuNodes() {
						Skip("Skip test as there are no DPU nodes")
					}
					ValidateDPUClusterLogFlow(ctx, input)
				})

				It("should collect and forward Kamaji audit logs to Loki", func() {
					ValidateKamajiAuditLogFlow(ctx, input)
				})
			})

			Context("Metrics Flow", func() {
				It("should collect and forward metrics from DPU cluster to the host collector", Labels{Domain.RequiresNodes}, func() {
					if !input.hasDpuNodes() {
						Skip("Skip test as there are no DPU nodes")
					}
					ValidateDPUClusterMetricsFlow(ctx, input)
				})
			})

			Context("Trace Flow", func() {
				It("should export controller reconcile spans to Tempo", func() {
					ValidateManagementClusterTraceFlow(ctx, input)
				})

				It("should forward sfc-controller spans from the DPU cluster to Tempo", Labels{Domain.RequiresNodes}, func() {
					if !input.hasDpuNodes() {
						Skip("Skip test as there are no DPU nodes")
					}
					if sfcTracingDisabled(input) {
						Skip("Skip test as the SFC controller opted out of tracing")
					}
					ValidateDPUClusterTraceFlow(ctx, input)
				})

				It("should follow a provisioned DPU from its DPUDevice in one trace", Labels{Domain.RequiresNodes}, func() {
					if !input.hasDpuNodes() {
						Skip("Skip test as there are no DPU nodes")
					}
					if provisioningTracingDisabled(input) {
						Skip("Skip test as the provisioning controller opted out of tracing")
					}
					ValidateDPUProvisioningTraceFlow(ctx, testClient)
				})
			})
		})
	})
	Context("DPU Agent", Labels{Domain.ZeroTrust, Domain.RequiresNodes, Domain.OCP}, func() {
		It("validate DPU agent has reported status on all provisioned DPUs", func() {
			// ZeroTrust / dpuagent path reports the full condition set. OCP uses
			// the hostAgent install path, which reports a smaller subset.
			expectedConditions := []metav1.Condition{
				{Type: "KernelModuleLoaded", Status: metav1.ConditionTrue},
				{Type: "NetworkConfigured", Status: metav1.ConditionTrue},
				{Type: "NetworkChecked", Status: metav1.ConditionTrue},
				{Type: "LastStartupTimeReported", Status: metav1.ConditionTrue},
				{Type: "DPURetrieved", Status: metav1.ConditionTrue},
				{Type: "DNSConfigured", Status: metav1.ConditionTrue},
				{Type: "StaticFilesVerified", Status: metav1.ConditionTrue},
				{Type: "BuiltinKubeletRemoved", Status: metav1.ConditionTrue},
				{Type: "SysctlParametersSet", Status: metav1.ConditionTrue},
				{Type: "SysctlParametersChecked", Status: metav1.ConditionTrue},
				{Type: "KernelCmdLineConfigured", Status: metav1.ConditionTrue},
				{Type: "ContainerdConfigured", Status: metav1.ConditionTrue},
				{Type: "DpuModeEnsured", Status: metav1.ConditionTrue},
				{Type: "NVConfigApplied", Status: metav1.ConditionTrue},
				{Type: "RebootHandled", Status: metav1.ConditionTrue},
				{Type: "KernelCmdLineChecked", Status: metav1.ConditionTrue},
				{Type: "SFReconciled", Status: metav1.ConditionTrue},
				{Type: "VFReconciled", Status: metav1.ConditionTrue},
				{Type: "VFMacSet", Status: metav1.ConditionTrue},
				{Type: "OVSScriptRun", Status: metav1.ConditionTrue},
				{Type: "KubeletConfigured", Status: metav1.ConditionTrue},
				{Type: "KubeletStarted", Status: metav1.ConditionTrue},
			}
			if isGinkgoLabelApplied(Domain.OCP) {
				expectedConditions = []metav1.Condition{
					{Type: "NVConfigApplied", Status: metav1.ConditionTrue},
					{Type: "KernelModuleLoaded", Status: metav1.ConditionTrue},
					{Type: "NetworkChecked", Status: metav1.ConditionTrue},
					{Type: "LastStartupTimeReported", Status: metav1.ConditionTrue},
					{Type: "DPURetrieved", Status: metav1.ConditionTrue},
					{Type: "StaticFilesVerified", Status: metav1.ConditionTrue},
					{Type: "SysctlParametersSet", Status: metav1.ConditionTrue},
					{Type: "SysctlParametersChecked", Status: metav1.ConditionTrue},
					{Type: "DpuModeEnsured", Status: metav1.ConditionTrue},
					{Type: "RebootHandled", Status: metav1.ConditionTrue},
					{Type: "SFReconciled", Status: metav1.ConditionTrue},
					{Type: "VFReconciled", Status: metav1.ConditionTrue},
					{Type: "VFMacSet", Status: metav1.ConditionTrue},
				}
				// CheckBridge skips itself in ZeroTrustMode and PF link conditions are
				// only emitted on the host-trusted OCP path.
				if !isGinkgoLabelApplied(Domain.ZeroTrust) {
					expectedConditions = append(expectedConditions,
						metav1.Condition{Type: "BridgeChecked", Status: metav1.ConditionTrue},
						// The link conditions carry the opposite polarity: False means the
						// port is up, which is what a healthy lab setup reports.
						metav1.Condition{Type: "PF0LinkDown", Status: metav1.ConditionFalse},
						metav1.Condition{Type: "PF1LinkDown", Status: metav1.ConditionFalse},
					)
				}
			}
			ValidateDPUAgentStatus(ctx, input, provisioningv1.AgentStatus{
				RebootMethod:        ptr.To(provisioningv1.RebootMethodNoAction),
				RebootSequenceCount: ptr.To(int32(0)),
				Conditions:          expectedConditions,
			})
		})
	})

	Context("BMC Factory Reset", Labels{Domain.ZeroTrust, Domain.RequiresNodes}, func() {
		It("resets the BMC to factory defaults on bootstrap and hardens BMC passwords", func() {
			if !isGinkgoLabelApplied(Domain.ZeroTrust) {
				Skip("Skip BMC factory reset test: only applies to the Zero-Trust / Redfish install path")
			}
			if !input.hasDpuNodes() {
				Skip("Skip BMC factory reset test as there are no DPU nodes")
			}
			ValidateBMCFactoryResetCompletedOnBootstrap(ctx, input)
		})
	})

	Context("BMC Server Certificate Rotation", Labels{Domain.ZeroTrust, Domain.RequiresNodes}, Serial, func() {
		It("manually rotates the BMC mTLS server certificate for each DPUDevice", func() {
			if !isGinkgoLabelApplied(Domain.ZeroTrust) {
				Skip("Skip BMC server certificate rotation test: only applies to the Zero-Trust / Redfish install path")
			}
			if !input.hasDpuNodes() {
				Skip("Skip BMC server certificate rotation test as there are no DPU nodes")
			}
			ValidateBMCServerCertificateRotation(ctx, input)
		})
	})

	Context("BMC Diagnostics", Labels{Domain.ZeroTrust, Domain.RequiresNodes}, Serial, func() {
		It("collects the BMC diagnostics of a BlueField-4 DPU on request", func() {
			if !isGinkgoLabelApplied(Domain.ZeroTrust) {
				Skip("Skip BMC diagnostics test: only applies to the Zero-Trust / Redfish install path")
			}
			if !input.hasDpuNodes() {
				Skip("Skip BMC diagnostics test as there are no DPU nodes")
			}
			ValidateBMCDiagnosticsOnRequest(ctx, input)
		})
	})

	Context("DPU Service Kata Containers", Labels{Domain.RequiresNodes}, func() {
		It("deploy a DPUService pod with kata-qemu RuntimeClass and an SF", func() {
			ValidateDPUServiceKataRuntimeClass(ctx, input)
		})
	})

	// Config Ports check is not valid for ZeroTrust
	Context("DPU Service Config Ports", Labels{Domain.RequiresNodes}, Serial, func() {
		It("expose ConfigPorts via DPUService and test reachability", func() {
			ValidateDPUServiceConfigPorts(ctx, input)
		})
	})

	Context("NodeSRIOVDevicePluginController", func() {
		It("verify the webhook rejects invalid NodeSRIOVDevicePluginConfig", Labels{Domain.OCP}, func() {
			ValidateNodeSRIOVDevicePluginWebhookRejectsInvalid(ctx, input)
		})
		It("verify a valid NodeSRIOVDevicePluginConfig is accepted and can be deleted", Labels{Domain.OCP}, func() {
			ValidateNodeSRIOVDevicePluginConfigValidCreate(ctx, input)
		})
	})

	Context("NodeSRIOVDevicePluginController Managed Pods", Labels{Domain.RequiresNodes, Domain.OCP}, Serial, Ordered, func() {
		It("verify node SRIOV device plugin management", func() {
			ValidateNodeSRIOVDevicePluginManagement(ctx, input)
		})
	})

	Context("Validate DPU Operator Config", Serial, Ordered, func() {
		It("verify system component overrides", Labels{Domain.ZeroTrust}, func() {
			ValidateDPFOperatorBaseConfiguration(ctx, input)
		})
		It("verify that the current MTU in the DPU clusters flannel configmap is 1500", Labels{Domain.ZeroTrust, Domain.OCP}, func() {
			ValidateDPFOperatorMTUCurrentConfiguration(ctx, input)
		})
		It("change the MTUs in the operatorConfig and verify that DPU Clusters are updated", Labels{Domain.ZeroTrust}, func() {
			ValidateDPFOperatorMTUConfigurationChange(ctx, input)
		})
		It("verify overrides path setting for system DPUServices", Labels{Domain.ZeroTrust}, func() {
			ValidateDPFOperatorPathConfiguration(ctx, input)
		})
		It("change the MaxDPUParallelInstallations in the operatorConfig and verify that the provisioning controller is restarted", Labels{Domain.ZeroTrust, Domain.OCP}, func() {
			ValidateDPFOperatorMaxDPUParallelInstallations(ctx, input)
		})
		It("change the flannel podCIDR in the operatorConfig and check that it is set", Labels{Domain.ZeroTrust}, func() {
			ValidateDPFOperatorFlannelPodCIDRChange(ctx, input)
		})
		It("toggle PrivilegedPodEnforcement off and on, verify VAP lifecycle in DPU cluster", Labels{Domain.ZeroTrust}, func() {
			ValidatePrivilegedPodEnforcementToggle(ctx, input)
		})

		// This test triggers reprovisioning, which might disrupt other tests relying on provisioned nodes.
		// Added BeforeEach wait for the nodes to be provisioned for the test with Domain.RequiresNodes
		// DMS check is not valid for ZeroTrust
		It("verify Kubernetes API related variables are propagated correctly", Labels{Domain.RequiresNodes}, func() {
			ValidateDPFOperatorKubernetesAPIServerVIPAndPort(ctx, input)
		})
	})

	// Host-trusted only (no ZeroTrust label): delete DPU CRs, keep DPUSet, wait
	// until the controller recreates them Ready. Must run before DPUDeployment
	// full creation, which deletes the suite DPUSet. This ordering is only
	// guaranteed while the suite does not run with --randomize-all.
	Context("DPU reprovisioning", Serial, Labels{Domain.RequiresNodes, Domain.OCP}, func() {
		It("delete DPU CRs and wait for the DPUSet to reprovision them", func() {
			ValidateHostTrustedDPUReprovision(ctx, input)
		})
	})

	// These tests delete the existing DPUSet created in the beginning of the testing suite, and create a DPUDeployment
	// instead. The DPUDeployment should not be removed until all the tests in the e2e suite are run as the DPUs will be
	// deleted.
	// OCP selects Ready plus host-trusted drain disruptive-upgrade Its (and
	// therefore this container's BeforeAll). Hold and in-cluster upgrades stay
	// out of the OCP filter.
	Context("Validate DPUDeployment full creation", Serial, Ordered, func() {
		BeforeAll(func() {
			By("Should validate DPUDeployment and underlying objects creation")
			ValidateDPUDeploymentFullCreation(ctx, input)

			// The disruptive upgrade tests need node effects to run one DPU at a time. Set this once here instead
			// of per test: every change restarts the provisioning controller and risks a BFB/BlueFieldSoftware
			// re-download. Must come after provisioning, which the limit would otherwise serialize. The revert is
			// registered as a DeferCleanup and runs once the container finishes.
			By("Patching the provisioning controller to apply node effect sequentially")
			setMaxUnavailableDPUNodes(ctx, input.client)
		})
		It("should validate per-DPU DPUFlavorTemplate node labels on tenant Nodes", func() {
			ValidateDPUFlavorTemplatePerDeviceNodeLabels(ctx, input)
		})
		It("should validate DPUDeployment becomes ready", Labels{Domain.ZeroTrust, Domain.RequiresNodes, Domain.OCP}, func() {
			VerifyDPUDeploymentIsReady(ctx, disruptiveUpgradeInput(input))
			VerifyAirgapDPUImages(ctx)
		})
		It("should validate DPUDeployment disruptive upgrade of standard DPUServices", Labels{Domain.ZeroTrust, Domain.RequiresNodes, Domain.OCP}, func() {
			if isGinkgoLabelApplied(Domain.ZeroTrust) {
				ValidateDPUDeploymentDPUServiceDisruptiveUpgradeHold(ctx, disruptiveUpgradeInput(input))
			} else {
				ValidateDPUDeploymentDPUServiceDisruptiveUpgradeDrain(ctx, disruptiveUpgradeInput(input))
			}
		})
		It("should validate DPUDeployment disruptive upgrade of standard DPUServices with bad configuration", Labels{Domain.RequiresNodes, Domain.OCP}, func() {
			ValidateDPUDeploymentDPUServiceDisruptiveUpgradeBadConfigurationAndBack(ctx, disruptiveUpgradeInput(input))
		})
		It("should validate DPUDeployment disruptive upgrade of in-cluster DPUServices", func() {
			skipInOCPReuse("example-in-cluster is not created; hello-world nginx cannot run under restricted-v2")
			target := disruptiveUpgradeInput(input)
			target.ServiceName = "example-in-cluster"
			target.ServiceConfiguration = "dpudeployment-example-in-cluster-serviceconfiguration"
			ValidateDPUDeploymentInClusterDPUServiceDisruptiveUpgrade(ctx, target)
		})
		It("should validate DPUDeployment disruptive upgrade of DPUServiceChain", Labels{Domain.ZeroTrust, Domain.RequiresNodes, Domain.OCP}, func() {
			if isGinkgoLabelApplied(Domain.ZeroTrust) {
				ValidateDPUDeploymentDPUServiceChainDisruptiveUpgradeHold(ctx, input)
			} else {
				ValidateDPUDeploymentDPUServiceChainDisruptiveUpgradeDrain(ctx, disruptiveUpgradeInput(input))
			}
		})
		// OCP rewrites the DPUDeployment chain to a single serviceInterface
		// uplink port; this spec panics writing Ports[0].Service.InterfaceName.
		It("should validate DPUDeployment disruptive upgrade of DPUServiceChain with bad configuration", Labels{Domain.RequiresNodes}, func() {
			ValidateDPUDeploymentDPUServiceChainDisruptiveUpgradeBadConfigurationAndBack(ctx, input)
		})
	})

	Context("Etcd Encryption at Rest", Serial, Labels{Domain.ZeroTrust}, func() {
		It("verify Kamaji DPUCluster data is encrypted in etcd", func() {
			ValidateDPUClusterEtcdEncryptionAtRest(ctx, input)
		})
	})

	// The actual DPFOperatorConfig removal happens in AfterSuite but we need to ensure some resources exist before we
	// proceed with the removal.
	Context("Validate DPFOperatorConfig deletion", Serial, Labels{Domain.ZeroTrust}, func() {
		It("should validate the expected objects exist before leaving the Container node", func() {
			ValidateDPFOperatorConfigCleanupPrerequisites(ctx, input)
		})
	})
})

func getProvisionDPUClustersInput() ProvisionDPUClustersInput {
	return ProvisionDPUClustersInput{
		numberOfDPUNodes:            input.numberOfDPUNodes,
		numberOfDPUsPerNode:         input.numberOfDPUsPerNode,
		dpuClusterPrerequisites:     input.dpuClusterPrerequisites,
		dpuClusters:                 input.dpuClusters,
		dpuSet:                      input.dpuSet,
		bfb:                         input.bfb,
		blueFieldSoftware:           input.blueFieldSoftware,
		dpuFlavor:                   input.dpuFlavor,
		client:                      input.client,
		bfbImageURL:                 input.bfbImageURL,
		bfsOsIsoURL:                 input.bfsOsIsoURL,
		bfsPldmFwBundles:            input.bfsPldmFwBundles,
		bfsNicFwURL:                 input.bfsNicFwURL,
		restConfig:                  restConfig,
		NodeRebootConfigMap:         input.nodeRebootConfigMap,
		DPUNodeBMCs:                 input.dpuNodeBMCs,
		selectDPUDevicesDynamically: input.selectDPUDevicesDynamically,
		operatorConfig:              input.config,
	}
}
