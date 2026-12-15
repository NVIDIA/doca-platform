---
title: "DPFOperatorConfig"
---

[[_TOC_]]

## Overview

The `DPFOperatorConfig` controls how DPF operates in your Kubernetes cluster. This guide explains the major
configuration options. When the config is applied, the DPF Operator will deploy all necessary components and configure
them according to the configuration.


## Basic Configuration Example

This basic config example enables the Kamaji cluster manager.

> [!NOTE]
> In the current implementation the `DPFOperatorConfig` resource is a singleton. This means that only one instance of
> this resource can exist in the cluster. If you try to create a second instance, the controllers will not work as
> expected.

You can find the full API documentation in the [API Reference](./api.md#operatordpunvidiacomv1alpha1).

```yaml
apiVersion: operator.dpu.nvidia.com/v1alpha1
kind: DPFOperatorConfig
metadata:
  name: dpfoperatorconfig
  namespace: dpf-operator-system
spec:
  deploymentMode: host-trusted
  provisioningController:
    dmsTimeout: 900
  staticClusterManager:
    disable: true
  kamajiClusterManager:
    disable: false
```

> [!NOTE]
> `spec.deploymentMode` and `spec.provisioningController` are required fields; the API server rejects a
> `DPFOperatorConfig` that omits either.

We can verify if the configuration is applied correctly by checking the status of the `DPFOperatorConfig` resource.

```shell
$ kubectl -n dpf-operator-system get dpfoperatorconfig
NAME                READY   PHASE     AGE
dpfoperatorconfig   True    Success   1h
```

or via `dpfctl`

```shell
$ kubectl -n dpf-operator-system exec deployment/dpf-operator-controller-manager -- /dpfctl describe all
NAME                                      NAMESPACE            STATUS  REASON   SINCE  MESSAGE
DPFOperatorConfig/dpfoperatorconfig       dpf-operator-system
            ├─Ready                                            True    Success  1h
            ├─ImagePullSecretsReconciled                       True    Success  1h
            ├─SystemComponentsReady                            True    Success  1h
            └─SystemComponentsReconciled                       True    Success  1h
```

## Argo CD Namespace

The DPF system namespace is `dpf-operator-system`. The `DPFOperatorConfig` must be created in this namespace, and DPF
Applications are reconciled from this namespace.

If Argo CD is installed in a different namespace, set `spec.overrides.argoCDNamespace` to the Argo CD namespace.
Ensure that `dpf-operator-system` is included in the Argo CD Helm value `configs.params.application.namespaces` (or an
equivalent configuration) so Argo CD reconciles Applications in `dpf-operator-system`. See
[Helm Prerequisites](../../getting-started/helm-prerequisites.md#running-argo-cd-in-a-separate-namespace) for the
matching install-time guidance.

```yaml
apiVersion: operator.dpu.nvidia.com/v1alpha1
kind: DPFOperatorConfig
metadata:
  name: dpfoperatorconfig
  namespace: dpf-operator-system
spec:
  deploymentMode: host-trusted
  provisioningController:
    dmsTimeout: 900
  overrides:
    argoCDNamespace: argo-cd
  staticClusterManager:
    disable: true
  kamajiClusterManager:
    disable: false
```

## Configuration Options

### Networking

There are networking options that can be configured. The MTU for the control plane and high-speed interfaces can be
configured. The default value is set to 1500, however it can be adjusted if required.

In host-trusted deployments, the out-of-band bridge name can also be configured. The bridge must exist on worker nodes
before DPF components start; DPF does not create it. Changing the bridge name on a running cluster is a destructive
operation: update the bridge on all nodes first, then immediately update `DPFOperatorConfig` with the new name.

```yaml
spec:
  networking:
    controlPlaneMTU: 1500    # Management network MTU (range: 1280-9216, default: 1500)
    highSpeedMTU: 1500       # High-speed interface MTU (range: 1280-9216, default: 1500)
    dpuNodeOOBBridgeName: br-dpu  # Host-trusted OOB bridge name (default: br-dpu, max 15 chars)
```

### Image Pull Secrets

Specify secrets for pulling container images. This is only necessary if your container registry requires authentication.
If you are using the public GHCR registry, which is the default, you do not need to configure this.

```yaml
spec:
  imagePullSecrets:
    - "my-registry-secret"
    - "another-secret"
```

### Resources

All system components deployed by the DPF Operator support standard Kubernetes resource requests and limits.
Resources can be configured per component at the container level. Components may have multiple containers with
different resource requirements that can be configured independently.

Below is an example of configuring resources for the SFC Controller component:

```yaml
spec:
  sfcController:
    controller:
      resources:
        requests:
          cpu: 6
          memory: 2Gi
        limits:
          cpu: 8
          memory: 4Gi
```

This pattern applies to all components listed in
the [Optional Component Configurations](#optional-component-configurations) section below.  
For production deployments, it is recommended to set appropriate resource limits based on your cluster's workload.

### Monitoring

The `spec.monitoring` field configures DPF-operator-managed observability components deployed on each DPU cluster. By default, Kube-State-Metrics and Node-Problem-Detector are enabled. OpenTelemetry Collector is enabled as soon as at least one signal (`logging`, `metrics`, or `tracing`) is configured; any one of them is sufficient.

```yaml
spec:
  monitoring:
    # Disable all monitoring components (default: false)
    # disable: true
    kubeStateMetrics:
      disable: false
    nodeProblemDetector:
      disable: false
    openTelemetryCollector:
      disable: false
      logging:
        endpoint: "http://<host-node-ip>:30050"
        # OTLP transport used to export to the endpoint: "http" (default) or "grpc".
        # transport: grpc
        # Reference to a Secret holding the PEM-encoded CA bundle (key "ca.crt")
        # used to verify the endpoint's TLS certificate. The Secret may live in any
        # namespace; namespace defaults to the DPFOperatorConfig namespace.
        # Required only for certificates issued by a private CA.
        # caSecretRef:
        #   name: otel-ca
      # The metrics configuration takes the same endpoint, transport and
      # caSecretRef fields, configured independently of logging.
      # metrics:
      #   endpoint: "http://<host-node-ip>:30050"
      # tracing exports distributed trace spans from the DPF controllers and
      # DPU cluster collector. It takes the same endpoint, transport and
      # caSecretRef fields and is configured independently of logging/metrics.
      # tracing:
      #   endpoint: "http://<host-node-ip>:30050"
```

Each component supports `disable` and `daemon` (image, resources) overrides. To disable all monitoring at once, set `spec.monitoring.disable: true`.

For TLS endpoints (`https://`), the certificate is verified against the system CA pool by default. To use a private CA, create a Secret with the CA bundle under the `ca.crt` key and reference it via `caSecretRef`. The Secret may live in any namespace, for example alongside the endpoint's cert-manager `Certificate`; the reference's namespace defaults to the DPFOperatorConfig namespace. Certificate verification is never skipped. `transport` and `caSecretRef` are set per signal, so `logging`, `metrics`, and `tracing` can target different endpoints. For details on the tracing signal and its data flow, see [Tracing](../../operational-readiness/observability/deployment/operator-managed-components.md#tracing).

A single node IP as the endpoint is a single point of failure. For production, use a highly available address that fronts the Host Cluster nodes (a failover VIP, a `LoadBalancer` Service address, or a DNS name resolving to one of those). See the [High Availability](../../operational-readiness/observability/deployment/operator-managed-components.md#high-availability) section for details.

For detailed configuration options and architecture, see [DPF-Operator-Managed Components](../../operational-readiness/observability/deployment/operator-managed-components.md).

### Certificate Management

The certificate authority that the DPF certificates chain up to is chosen once for the whole PKI, in
the `certificateAuthority.issuerRef` value of the `dpf-operator` Helm chart rather than here. What
this block configures is the ConfigMap that the consumers of those certificates validate their peers
against.

```yaml
spec:
  security:
    certManagement:
      trustBundleConfigMapName: enterprise-ca-trust-bundle
```

Leaving it out gives you `dpf-ca-trust-bundle`. Either way the name is immutable, because it reaches
a DPU in the provisioning configuration it is installed with: renaming it would leave the DPUs
already provisioned reading a ConfigMap DPF no longer maintains.

The operator records what it has rolled out under `status.security.certManagement`:

* `anchor`: the authority the provisioning PKI is chained to, either the self-signed root of DPF
  or the issuer you named.
* `trustBundleHash`: the `bundle-hash` the trust bundle carried when that anchor was recorded.

A change of authority in the chart is reported on the `CertManagementReady` condition until the
rollout of it is complete.

For the hierarchy itself, anchoring it to an authority of your own and who owns the bundle content in
each case, see
[External Certificate Authority](../../advanced-configuration/external-certificate-authority.md).

### Optional Component Configurations

The following components can be configured to enable/disable features or specify a different container image.  
Most components are enabled by default with preconfigured images. Some components, such as `staticClusterManager`,
and `nodeSRIOVDevicePluginController`, are disabled by default and can be enabled when needed.

```yaml
spec:
  cniInstaller: { }
  coreDNS: { }
  dpuDetector: { }
  dpuServiceController: { }
  flannel: { }
  kamajiClusterManager: { }
  multus: { }
  nodeSRIOVDevicePluginController: { }
  nvipam: { }
  provisioningController: { }
  serviceSetController: { }
  sfcController: { }
  sriovDevicePlugin: { }
  staticClusterManager: { }
```

To disable a component or override its container image, use the following configuration:

```yaml
spec:
  sriovDevicePlugin:
    disable: true
  dpuDetector:
    daemon:
      image: "my-registry/my-dpu-detector:latest"
```

To enable a component that is disabled by default, set `disable` to `false`:

```yaml
spec:
  nodeSRIOVDevicePluginController:
    disable: false
  staticClusterManager:
    disable: false
```

> [!WARNING]
> **Deprecated:** Setting the image at component level (e.g., `spec.dpuDetector.image`) is deprecated.
> Use the sub-component specific image field instead (e.g., `spec.dpuDetector.daemon.image`).

For a detailed description of each component and its available configuration options, see  
the [API Reference](./api.md#operatordpunvidiacomv1alpha1).

#### DPU Service Controller Configuration options

* `spec.dpuServiceController.disableDPUReadyTaints`: When set to true, acts as a full taint kill-switch for the DPUReady controller. No taint managed by this controller (`NoSchedule` for critical DPUServices, or `NoExecute` for HostNetworkReady) is added, removed, or otherwise touched on host worker nodes. See [Disabling All DPUReady Taints](./dpuservice.md#disabling-all-dpuready-taints) for details.

```yaml
spec:
  dpuServiceController:
    disableDPUReadyTaints: true
```

* `spec.dpuServiceController.disableHostNetworkReadyNoExecuteTaints`: When set to false, enables adding a `NoExecute` taint to a host worker node when its Ready-phase DPU reports `HostNetworkReady` is not `True`, evicting workloads that depend on host VFs. Has no effect when `disableDPUReadyTaints` is `true`. See [Host Network Readiness NoExecute Taints](./dpuservice.md#host-network-readiness-noexecute-taints) for details.

```yaml
spec:
  dpuServiceController:
    disableHostNetworkReadyNoExecuteTaints: false
```

* `spec.dpuServiceController.defaultServiceDaemonSetMaxUnavailable`: Fallback `maxUnavailable` applied to a DPUService's ServiceDaemonSet rolling updates when `serviceDaemonSet.updateStrategy` is omitted, or its `rollingUpdate.maxUnavailable` is unset and `maxSurge` is unset or zero. Defaults to `30000` (a deliberately large value that lets rollouts proceed despite unreachable DPU nodes) when unset. If `maxSurge` is nonzero, an omitted `maxUnavailable` is left unset; explicit `maxUnavailable` values and `OnDelete` strategies are always preserved. Lower this value (minimum `1`) to cap how many DPU pods go unavailable at once during an update, for example to limit image-pull burst across a large DPU fleet.

```yaml
spec:
  dpuServiceController:
    defaultServiceDaemonSetMaxUnavailable: 10
```

#### Flannel Configuration Options

* `spec.flannel.podCIDR`: IPv4 pod range. New or changed ranges must use canonical CIDR
  notation with no host bits. Unchanged legacy values remain accepted during software upgrades.

`spec.flannel.podCIDRv6` is reserved for IPv6 and dual-stack support; those modes are not enabled yet.

```yaml
spec:
  flannel:
    podCIDR: "10.244.0.0/16"
```

#### Component Deployment Configuration

Several components support additional deployment configuration options:

* `helmChart`: Override the Helm chart repository/version for the component

```yaml
spec:
  multus:
    helmChart: "custom-repo/multus:v1.0.0"
```

#### SFC Controller Configuration Options

* `spec.sfcController.secureFlowDeletionTimeout`: Used to control the secure flow deletion feature.

    The default value is 0, which means that the feature is disabled.  
    When set with a valid duration value, indicating the API server unavailability threshold, 
    SFC controller will delete all openflow flows to prevent unintended packet leaks,
    if API server is unavailable for more than the specified duration.  
    Value must be in units accepted by Go time.ParseDuration https://golang.org/pkg/time/#ParseDuration.

```yaml
spec:
  sfcController:
    secureFlowDeletionTimeout: 5m
```

#### Provisioning Controller Configuration Options

* `spec.provisioningController.bfbPVCName`: **(Optional)** Name of the PVC containing the BFB (BF Bundle) for provisioning DPUs. If it is not set, node local storage via a hostPath volume is used by default. If the PVC has the `ReadWriteMany` access mode, the DPF Operator runs bfb-registry as a Deployment (see `registry.replicas`) spread across control-plane nodes. Otherwise the provisioning controller runs a single bfb-registry Pod.

* `spec.provisioningController.maxDPUParallelInstallations`: Controls the maximum number of DPUs that can be provisioned concurrently.
    The default value is 50. The value must be at least 1.

* `spec.provisioningController.dpuMaxConcurrentReconciles`: Controls how many different DPU objects the DPU controller can reconcile concurrently.
    The value must be at least 1. When unset, a single-worker default applies and reconciles run one at a time. The controller-runtime workqueue still serializes reconciles for the same DPU.
    This worker limit is independent of `maxDPUParallelInstallations`: the latter limits how many DPUs may be in the provisioning lifecycle,
    while this setting limits how many DPU reconcile loops may execute at once. It does not affect other controllers in the provisioning manager.

* `spec.provisioningController.dpuDeviceMaxConcurrentReconciles`: Controls how many different DPUDevice objects the DPUDevice controller can reconcile concurrently.
    The default value is 1 and the value must be at least 1. The controller-runtime workqueue still serializes reconciles for the same DPUDevice.
    It is independent of `dpuMaxConcurrentReconciles`, which applies to the DPU controller only; controllers other than DPU and DPUDevice keep one worker.

* `spec.provisioningController.maxUnavailableDPUNodes`: Maximum number of DPU nodes that can be unavailable during node effects. The DPUSet controller also uses this value as the maximum number of unavailable DPUs when deleting outdated DPUs during a rolling update; the deprecated `DPUSet.spec.strategy.rollingUpdate.maxUnavailable` value is ignored. A DPU with the `hold` node effect that is waiting for an external system to release it does not count against this limit for node effects, and the limit is checked after the release. A DPUSet rolling update is not covered: it still counts such a DPU, because the DPU is not Ready while it waits. The provisioning controller interacts with the maintenance-operator to implement the node effect. The number of nodes that can have a node effect applied simultaneously is determined by MaxUnavailableDPUNodes in dpfoperatorconfig and MaxParallelOperations in the NodeMaintenance-operator configuration. NodeMaintenanceOperator has higher priority than what is defined in the DPFOperatorConfig. The default value of DPFOperatorConfig.MaxUnavailableDPUNodes is 50. For the default MaintenanceOperatorConfig values see instructions in [helm prerequisites](https://gitlab-master.nvidia.com/doca-platform-foundation/doca-platform-foundation/-/blob/main/docs/public/getting-started/helm-prerequisites.md?ref_type=heads).

* `spec.provisioningController.osInstallRetries`: Maximum number of retryable OS installation attempts in zero-trust mode before the DPU transitions to Error. When unset, the provisioning controller defaults to 2.

* `spec.provisioningController.osInstallTimeout`: Maximum time allowed for OS installation. If the installation exceeds this timeout, the DPU transitions to Error. Leave it unset to use the provisioning controller's built-in timeout. The value is a duration string built from integer-and-unit segments (`h`, `m`, `s`, `ms`, `us`/`µs`, `ns`); fractional values such as `1.5h` are rejected (e.g. `60m`, `1h30m`).

* `spec.provisioningController.bf3ArmPowerOnTimeout` sets how long BF3 zero-trust provisioning waits after an Arm ForceRestart before reporting a recoverable stall. Use a duration such as `90s` or `10m`, or set `0s` to wait indefinitely without reporting a power-on stall. Removing the field restores the five-minute default. After the provisioning controller rolls out, it applies the new threshold to the original restart time of any in-progress wait.

* `spec.provisioningController.disableBMCDiagnosticsOnFailure`: Turns off the automatic BMC diagnostics collection for zero-trust DPUs that enter the Error phase. A collection requested with the `provisioning.dpu.nvidia.com/collect-bmc-diagnostics` annotation on a DPU is still honored. See [BMC diagnostics collection](../../operational-readiness/troubleshooting/bmc-diagnostics.md).

* `spec.provisioningController.bmcDiagnosticsPVCName`: Name of a PersistentVolumeClaim, in the namespace of the DPUs, that stores the BMC diagnostics archives. When unset, they are stored on the BFB volume.

* `spec.provisioningController.firmwareUpdateTimeout`: Maximum time allowed for the BF4 firmware-update phase in zero-trust mode. Leave it unset to use the provisioning controller's built-in timeout. The timeout is measured from the time the DPU's interface was initialized (the `InterfaceInitialized` condition), so time spent in the firmware-configuration steps that precede the update counts against this budget; if the elapsed time exceeds the timeout, the DPU transitions to Error. The value is a duration string built from integer-and-unit segments (`h`, `m`, `s`, `ms`, `us`/`µs`, `ns`); fractional values such as `1.5h` are rejected (e.g. `45m`, `1h`).

* `spec.provisioningController.secureBootVerificationTimeout`: Overrides how long zero-trust (Redfish) provisioning waits for the BMC to report the requested Secure Boot state after the ARM resets. Leave it unset to use the provisioning controller's built-in windows; an explicit value applies to both BF3 and BF4. The window is measured from when the last ARM reset is requested (the `ArmForceRestarted` condition), not from when the DPU finishes booting, so a value shorter than the DPU boot time moves the DPU to Error on the first mismatch. A state mismatch is retried within the window and the DPU transitions to Error when it expires; BMC read errors are retried regardless of this timeout. A changed value also applies to DPUs already being verified, measured from their original start time, so lowering it can move an in-flight DPU to Error. On BF4, time spent in verification also counts against `firmwareUpdateTimeout`; raise that together with this field when using large values. The value must be greater than zero and is a duration string built from integer-and-unit segments (`h`, `m`, `s`, `ms`, `us`/`µs`, `ns`); fractional values such as `1.5h` are rejected (e.g. `15m`, `1h30m`).

* `spec.provisioningController.nodeJoinTokenTTL`: Lifetime of the kubeadm bootstrap token created for a DPU node to join its DPUCluster. The provisioning controller automatically rotates the token while a join is pending and the DPU agent is alive — for a bootstrap-identity DPU, also only within about 4h of token creation until the agent first contacts (beyond that the baked-in agent credential is dead; the DPU needs reprovisioning; SPIFFE DPUs have no such pre-contact window). Renewal does not apply to DPUs in the Error phase and can also fail transiently (see the `NodeJoinTokenRenewed`/`NodeJoinTokenRenewalFailed` events on the DPU), so raise this value when provisioning routinely outlasts the token lifetime, not only to size the rotation cadence. The value must be greater than zero and is a duration string built from integer-and-unit segments (`h`, `m`, `s`, `ms`, `us`/`µs`, `ns`); fractional values such as `1.5h` are rejected (e.g. `3h`, `30m`).

* `spec.provisioningController.dpuAgentBootstrapCredential`: Credential the DPU Agent uses to request its first client certificate from the management cluster. Valid values are `BootstrapToken` (default) and `ServiceAccountToken`. Ignored for DPUs in SPIFFE identity mode. See [DPU Agent Bootstrap Credential](#dpu-agent-bootstrap-credential) below.

* `spec.provisioningController.hostAgentDNSPolicy`: DNS policy for the hostagent pod. Supported values are `ClusterFirstWithHostNet`, `ClusterFirst`, or `Default`. Defaults to `ClusterFirstWithHostNet`. Although the API accepts `None`, hostagent pod creation does not supply the `dnsConfig` required by Kubernetes, so that value cannot currently be used.

* `spec.provisioningController.preInstallAgentRegistrationTimeout`: How long the `Initializing` phase waits for the in-band dpu-agent to set `preInstall.agentReported` on a DPU CR during initial provisioning or reprovisioning. When the timeout elapses, provisioning continues without agent-assisted pre-install for that cycle. The value is a duration string built from integer-and-unit segments (`h`, `m`, `s`, `ms`, `us`/`µs`, `ns`); fractional values such as `1.5h` are rejected (e.g. `30s`, `1m`).

  The maxDPUParallelInstallations and maxUnavailableDPUNodes options can be configured together and can be combined with maxParallelOperations and maxUnavailable in Nvidia NodeMaintenance-operator configuration. Below are some examples to show the expected behaviour.

| maxDPUParallelInstallations in DPFOperatorconfig | maxUnavailableDPUNodes in DPFOperatorconfig | maxParallelOperations in Nvidia NodeMaintenanceConfig | maxUnavailable in Nvidia NodeMaintenanceConfig | max number of DPUs in provisioning | max number of Nodes under node effect in NodeMaintenanceOperator|
|-------------------------------------|-------------------------------|-----------------------------------------------------|-----------------------------------|--------------------------------------------------------|--------------------------------------------------------|
| 5 | 1 | 10 | 5  | up to 5 DPUs provisioning in parallel | up to 1 node under node effect |
| 1 | 5 | 10 | 10 | up to 1 DPU provisioning              | up to 1 node under node effect |
| 5 | 5 | 1  | 5  | up to 5 DPUs provisioning in parallel | up to 1 node under node effect |
| 5 | 5 | 10 | 2  | up to 5 DPUs provisioning in parallel | up to 2 node under node effect |

* `spec.provisioningController.bfCFGTemplateConfigMap`: Name of ConfigMap containing a bf.cfg template for DPU configuration. **Deprecated** and will be removed in a future release; use `enableDynamicBFCFGTemplates` instead. Mutually exclusive with `enableDynamicBFCFGTemplates`.

* `spec.provisioningController.enableDynamicBFCFGTemplates`: Enables runtime discovery of bf.cfg templates via ConfigMaps. When enabled, the provisioning controller discovers ConfigMaps by matching labels for BFB name/namespace and DPUCluster name/namespace. Mutually exclusive with `bfCFGTemplateConfigMap`.

* `spec.provisioningController.customCASecretName`: Name of Secret containing custom CA certificates for secure communication.

* `spec.provisioningController.dmsTimeout`: Timeout in seconds for DMS (DPU Management Service) operations.

* `spec.provisioningController.replicas`: Number of provisioning-controller pods for high availability.

* `spec.provisioningController.multiDPUOperationsSyncWaitTime`: Wait time for synchronizing operations across multiple DPUs.
    Value must be in units accepted by Go time.ParseDuration https://golang.org/pkg/time/#ParseDuration.

* `spec.provisioningController.registry`: Configuration for the container registry used during provisioning.
    * `address`: Registry address. **Deprecated** and will be removed in a future release; use `loadBalancerAddress` instead.
    * `port`: Registry port. **Deprecated** and will be removed in a future release; use `loadBalancerAddress` instead.
    * `loadBalancerAddress`: Load balancer address for the BFB Registry that the host agent/Redfish use to fetch the BFB and generated bf.cfg. This is the current, non-deprecated way to configure registry access. To use it, deploy your own load balancer controller pointed at the `bfb-registry` NodePort service. The value must start with `http://` or `https://`.
    * `replicas`: Number of bfb-registry Pods. It only applies when `bfbPVCName` is a `ReadWriteMany` PVC, where the default is `1`. With hostPath or any other access mode the provisioning controller runs a single Pod and this value is ignored.

* `spec.provisioningController.nodeEffectRemovalTimeout`: Maximum time allowed for the Node Effect Removal phase. If the `DPUNodeMaintenance` CR still has requestors after this timeout, the DPU transitions to Error state, which is terminal and requires reprovisioning (deleting and recreating the DPU). The default is `0s`, which disables the timeout entirely (no time limit is enforced). To enable, set to a non-zero duration (e.g. `30m`). Value must be in units accepted by Go `time.ParseDuration` (e.g. `30m`, `1h`, `45m30s`).

* `spec.provisioningController.bmcServerCertRenewBefore`: How long before expiry the provisioning controller automatically rotates the DPU BMC mTLS server certificate (Zero Trust / Redfish only). The certificate is issued for 365 days, and the default renewal window is `720h` (30 days), so each DPU's certificate is renewed about a month before it expires. Value must be in units accepted by Go `time.ParseDuration` (e.g. `720h`, `30m`). If set to `0s` or to a value greater than or equal to the certificate validity period, the controller falls back to renewing at half the certificate lifetime. See [BMC mTLS Server Certificate Rotation](../../advanced-configuration/zero-trust-advanced-configuration.md#bmc-mtls-server-certificate-rotation) for the full rotation flow and the manual-rotation trigger.

* `spec.provisioningController.installInterface`: Method for installing DPU firmware. Choose one:
    * `installViaHostAgent`: Install via host agent
    * `installViaGNOI`: Install via gNOI protocol (deprecated; use `installViaHostAgent` instead)
    * `installViaRedfish`: Install via Redfish API with additional options:
        * `bfbRegistry.disable`: Disable the BFB registry
        * `bfbRegistry.port`: Port for BFB registry (deprecated; use `spec.provisioningController.registry.loadBalancerAddress` instead)
        * `bfbRegistryAddress`: Address of BFB registry (deprecated; use `spec.provisioningController.registry.loadBalancerAddress` instead)
        * `skipDPUNodeDiscovery`: Skip automatic DPU node discovery (default: `true`)
        * `discoveredDPUDeviceBMCFactoryResetPolicy`: The BMC factory reset policy stamped into the DPUDevices that discovery creates, `OnInitialization` or `Never`. When omitted, the discovery controller uses `OnInitialization`. A factory reset erases the BMC network configuration, so set this to `Never` when the discovered BMCs have static IP addresses. See [BMC Factory Reset](../../advanced-configuration/bmc-factory-reset.md).

```yaml
spec:
  provisioningController:
    maxDPUParallelInstallations: 25  # Limit concurrent provisioning to 25 DPUs
    maxUnavailableDPUNodes: 5
    dmsTimeout: 600
    replicas: 2
    multiDPUOperationsSyncWaitTime: 30s
    nodeEffectRemovalTimeout: 0s  # Disabled by default. Set to e.g. "30m" to enforce a timeout.
    bmcServerCertRenewBefore: 720h  # Rotate the BMC mTLS server cert 30 days before expiry (Zero Trust).
    customCASecretName: my-ca-secret
    installInterface:
      installViaRedfish:
        skipDPUNodeDiscovery: false
        discoveredDPUDeviceBMCFactoryResetPolicy: OnInitialization  # Set to Never for BMCs with a static IP address
```

##### DPU Agent Bootstrap Credential

This section explains how the DPU Agent gets its first client certificate from the management cluster, and how to
choose between the two bootstrap credentials that `DPFOperatorConfig` supports.

###### Overview

When a DPU joins DPF, its DPU Agent needs a credential to request a client certificate from the
management-cluster kube-apiserver. The credential is selected with
`spec.provisioningController.dpuAgentBootstrapCredential`:

* `BootstrapToken` (default): a kubeadm-style bootstrap token. This requires bootstrap-token
  authentication to be enabled on the kube-apiserver.
* `ServiceAccountToken`: a short-lived token issued for a per-DPU ServiceAccount. Use this on
  clusters such as OpenShift that do not enable bootstrap-token authentication.

An unset value means `BootstrapToken`.

The setting is ignored for DPUs in SPIFFE identity mode. Those DPUs authenticate with a SPIRE-issued
JWT-SVID instead; see [SPIFFE Workload Identity](../../advanced-configuration/spiffe-identity.md).

###### Configuration

```yaml
apiVersion: operator.dpu.nvidia.com/v1alpha1
kind: DPFOperatorConfig
metadata:
  name: dpfoperatorconfig
  namespace: dpf-operator-system
spec:
  provisioningController:
    dpuAgentBootstrapCredential: ServiceAccountToken
```

The provisioning controller reads the setting on each reconcile of a DPU in its `PrepareBFB` phase, so
a change applies to DPUs that reach that phase afterwards. No controller restart is needed.

###### ServiceAccountToken lifecycle

With `ServiceAccountToken`, the provisioning controller does the following for each DPU during
`PrepareBFB`:

**1.** Creates a ServiceAccount named `da-<dpu-name>` in the DPU's namespace. Its owner is the DPUSet
when the DPU belongs to one, otherwise the DPU.

**2.** Requests a TokenRequest token for the ServiceAccount with a 4-hour lifetime. The API server must
grant the full lifetime; a shorter token is refused so it is not embedded in the BFB.

**3.** Creates a ClusterRoleBinding named `dpu-agent-csr-<dpu-namespace>.<dpu-name>`. It binds the
ServiceAccount to the `dpf-provisioning-dpu-agent-csr-creator` ClusterRole, which allows creating
CSRs. The binding is created only after a usable token exists, so a refused token never leaves a
ServiceAccount that can create CSRs.

**4.** Embeds the token in the DPU Agent's bootstrap kubeconfig.

The DPU Agent uses the token to request its client certificate. The CSR approver accepts the request
only if the ServiceAccount's namespace and name match the requested identity, and the token is not
bound to a Pod or Node.

Once the DPU joins its cluster, the controller deletes the ServiceAccount, its ClusterRoleBinding and
any bootstrap-token Secrets for that DPU. This happens in the `DPUClusterReady` step, after the agent
has its client certificate. Deleting the ServiceAccount invalidates its tokens.

###### Security considerations

With `ServiceAccountToken`, the per-DPU ServiceAccount exists in the DPU's namespace from `PrepareBFB`
until the DPU joins its cluster. Anyone who can create Pods, ServiceAccount token Secrets or
ServiceAccount tokens in that namespace can obtain a credential for it. Restrict those permissions in
every namespace that holds DPUs.

The provisioning controller's ClusterRole grants `serviceaccounts` and `serviceaccounts/token`
cluster-wide, because DPUs can live in any namespace.

###### Troubleshooting

* Check that the ServiceAccount exists while the DPU is preparing:
  `kubectl get sa da-<dpu-name> -n <dpu-namespace>`
* Check the CSR for the DPU's agent identity. Its `spec.username` should be
  `system:serviceaccount:<dpu-namespace>:da-<dpu-name>`:
  `kubectl get csr`
* After the DPU joins its cluster, the ServiceAccount and ClusterRoleBinding are removed by design.
  Their absence on a `Ready` DPU is expected.

### Advanced Overrides

The `overrides` section allows customization of system-level paths and settings. These are typically only needed for
non-standard deployments or testing scenarios.

```yaml
spec:
  overrides:
    # Pause reconciliation of the DPFOperatorConfig
    paused: false
    
    # Kubernetes API server configuration
    kubernetesAPIServerVIP: "192.168.1.100"
    kubernetesAPIServerPort: 6443
    
    # DPU filesystem paths for CNI
    dpuCNIPath: "/etc/cni/net.d"
    dpuCNIBinPath: "/opt/cni/bin"
    
    # DPU OpenVSwitch paths
    dpuOpenvSwitchBinPath: "/usr/bin"
    dpuOpenvSwitchRunPath: "/var/run/openvswitch"
    dpuOpenvSwitchSystemSharedPath: "/lib"
    dpuOpenvSwitchSystemSharedLib64Path: "/lib64"

    # Optional additional DPU library paths mounted into the SFC Controller
    dpuLinkerCachePath: "/etc/ld.so.cache"
    dpuOptLibraryPath: "/usr/opt"
    
    # Flannel-specific overrides
    flannelSkipCNIConfigInstallation: false
```

#### Override Options

* `paused`: When set to true, pauses reconciliation of the DPFOperatorConfig resource.
* `kubernetesAPIServerVIP`: The Kubernetes API server virtual IP address. **Required in Zero Trust mode** (when `installViaRedfish` is used).
* `kubernetesAPIServerPort`: The Kubernetes API server port (default: 6443). **Required in Zero Trust mode** (when `installViaRedfish` is used).
* `dpuCNIPath`: Path at which the CNI config files are installed on the DPU (default: `/etc/cni/net.d`). This only controls where DPF writes the CNI config; it does not reconfigure kubelet, which continues to read the CNI config from its own configured directory. Only override this if kubelet on the DPU is already configured to read from the same non-default path, otherwise kubelet will not find the CNI config.
* `dpuCNIBinPath`: Path at which the CNI binaries are installed on the DPU (default: `/opt/cni/bin`). This only controls where DPF installs the CNI binaries; it does not reconfigure kubelet, which continues to load CNI binaries from its own configured directory. Only override this if kubelet on the DPU is already configured to load binaries from the same non-default path.
* `dpuOpenvSwitchBinPath`: Path to the OpenvSwitch bin directory on DPU nodes (default: `/usr/bin/`).
* `dpuOpenvSwitchRunPath`: Path to the OpenvSwitch run directory on DPU nodes (default: `/var/run/openvswitch`).
* `dpuOpenvSwitchSystemSharedPath`: Path to the system shared library directory used by OVS components on the DPU (default: `/lib`).
* `dpuOpenvSwitchSystemSharedLib64Path`: Path to the system `lib64` directory used by OVS components on the DPU. If unset, no `lib64` volume mount is configured in the SFC Controller component.
* `dpuLinkerCachePath`: Path on the DPU to a prebuilt dynamic-linker cache file. When set, the file is mounted read-only into the SFC Controller container so host OVS binaries resolve shared libraries using the DPU's linker configuration. If unset, no linker cache mount is added.
* `dpuOptLibraryPath`: Path on the DPU to an additional library directory (for example `/usr/opt` on an RHCOS BFB). When set, the directory is mounted read-only into the SFC Controller container. If unset, no additional library directory is mounted.
* `flannelSkipCNIConfigInstallation`: Whether Flannel skips installing its own CNI configuration (default: `true`). Set to `false` to have Flannel install a CNI configuration.
* `argoCDNamespace`: Namespace where Argo CD is installed. Defaults to the namespace of the `DPFOperatorConfig`. AppProjects and cluster secrets required by DPF are created in this namespace.
