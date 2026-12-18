---
title: "User-Managed Components"
---

[[_TOC_]]

## Introduction

The observability infrastructure components are deployed and managed by the user via Helm. These components run on the Host Cluster and provide metrics collection, log aggregation, and visualization for the entire DPF platform.

For installation instructions, see the [Helm Prerequisites](../../../getting-started/helm-prerequisites.md) guide.

## Components Overview

The monitoring stack consists of four main components:

* **Kube-Prometheus-Stack**: Unified stack with Prometheus (metrics storage), Grafana (visualization), and Prometheus Operator
* **Loki**: Log aggregation and storage backend
* **OpenTelemetry Collector**: Log collection from DPU clusters via OTLP
* **Kube-State-Metrics**: Exposes Host Cluster Kubernetes resource metrics

## Integrating with an Existing Monitoring Stack

Users with an existing Prometheus and Grafana deployment (not installed via the DPF Helm charts) can integrate with DPF by configuring the following integration points:

### Metrics Collection (Prometheus)

DPF exposes two types of metrics that Prometheus needs to scrape:

**1. Kube-State-Metrics (KSM)**

KSM exposes DPF Custom Resource metrics via a standard HTTP endpoint with a `ServiceMonitor`. If the existing Prometheus is managed by Prometheus Operator, ensure that:

1. The Prometheus Operator CRDs (`monitoring.coreos.com`) are installed in the cluster
2. The Prometheus instance is configured to discover ServiceMonitors in the `dpf-operator-system` namespace (via `serviceMonitorNamespaceSelector` and `serviceMonitorSelector`)

If Prometheus Operator is not used, configure a scrape job manually:

```yaml
scrape_configs:
  - job_name: 'dpf-kube-state-metrics'
    kubernetes_sd_configs:
      - role: service
        namespaces:
          names: ['dpf-operator-system']
    relabel_configs:
      - source_labels: [__meta_kubernetes_service_label_app_kubernetes_io_name]
        regex: kube-state-metrics
        action: keep
```

**2. DPF Controller Metrics (secure endpoint)**

DPF controller pods expose metrics over HTTPS with bearer token authentication. Prometheus must authenticate using a ServiceAccount token and trust the cluster CA. The controllers are identified by the pod label `dpu.nvidia.com/component` matching `*-controller-manager` and expose metrics on a port named `metrics`.

```yaml
scrape_configs:
  - job_name: 'doca-platform-framework'
    scrape_interval: 15s
    metrics_path: /metrics
    scheme: https
    authorization:
      type: Bearer
      credentials_file: /var/run/secrets/kubernetes.io/serviceaccount/token
    tls_config:
      ca_file: /var/run/secrets/kubernetes.io/serviceaccount/ca.crt
      insecure_skip_verify: true
    kubernetes_sd_configs:
      - role: pod
    relabel_configs:
      - source_labels: [__meta_kubernetes_pod_label_dpu_nvidia_com_component]
        action: keep
        regex: ".*-controller-manager"
      - source_labels: [__meta_kubernetes_pod_container_port_name]
        action: keep
        regex: metrics
      - source_labels: [__meta_kubernetes_namespace]
        action: replace
        target_label: namespace
      - source_labels: [__meta_kubernetes_pod_name]
        action: replace
        target_label: pod
```

> [!NOTE]
> The Prometheus ServiceAccount must have permissions to access the `/metrics` endpoint on the controller pods. When using the DPF Helm chart reference configuration, this is handled by the `kube-prometheus-stack-prometheus` ServiceAccount.

To also collect the control-plane metrics of the DPU clusters with a collector of your own, see [Connecting an External Metrics Collector to DPF](#connecting-an-external-metrics-collector-to-dpf).

### Dashboard Import (Grafana)

DPF dashboards are stored as JSON files in the Helm chart and deployed as ConfigMaps labeled with `grafana_dashboard: "1"`. There are two ways to import them:

**Option 1: Grafana Sidecar (automatic)**

If Grafana is deployed with the [sidecar container](https://github.com/kiwigrid/k8s-sidecar), configure it to watch for ConfigMaps with the `grafana_dashboard: "1"` label in the `dpf-operator-system` namespace. The DPF operator creates these ConfigMaps automatically.

**Option 2: Manual Import**

Download the dashboard JSON files from the [DPF Helm chart dashboards directory](https://github.com/NVIDIA/doca-platform/tree/public-main/deploy/charts/dpf-operator/dashboards) and import them via the Grafana UI or API. See the [Grafana Dashboards](../dashboards/README.md) page for details on available dashboards.

### Log Collection (Loki / OpenTelemetry)

DPU cluster logs are forwarded via OTLP by the DPF-operator-managed OpenTelemetry Collector on each DPU cluster. The target endpoint is configured in `DPFOperatorConfig.spec.monitoring.openTelemetryCollector.logging.endpoint`. Point this to any OTLP-compatible receiver (e.g., an existing OpenTelemetry Collector gateway, Grafana Alloy, or a cloud-hosted endpoint).

## Kube-Prometheus-Stack

The Kube-Prometheus-Stack provides a unified monitoring solution combining Prometheus Operator, Prometheus, and Grafana.

**DPF-Specific Configuration:**

* **Automatic Dashboard Discovery**: Grafana automatically discovers dashboards from ConfigMaps labeled with `grafana_dashboard: "1"`. The DPF operator creates these ConfigMaps automatically.
* **Multi-Cluster Support**: Configured with Grafana multicluster features and Prometheus cluster labeling (`cluster: management`)
* **ServiceMonitor Integration**: Automatically scrapes metrics from components with ServiceMonitor resources
* **Control Plane Scheduling**: Prometheus and Grafana are scheduled on control-plane nodes with appropriate tolerations

For usage and configuration details, see the [kube-prometheus-stack documentation](https://github.com/prometheus-community/helm-charts/tree/main/charts/kube-prometheus-stack).

### Included Grafana Dashboards

Grafana includes both the default kube-prometheus-stack dashboards for Kubernetes monitoring and DPF-specific dashboards.

**Default Kubernetes Dashboards:**

* Node metrics, Pod metrics, Namespace resources, and more from kube-prometheus-stack

**DPF-Specific Dashboards:**

1. **DOCA Platform Framework State**: High-level overview of the operator and its controllers, highlighting key metrics such as resource status, condition states, and time to readiness
2. **Controller Runtime Dashboard**: Detailed metrics and visualizations for the controllers, including reconciliation times, queue depths, and error rates
3. **Kubernetes API Server Requests Dashboard**: Monitors requests made to the Kubernetes API server, helping identify performance bottlenecks or excessive API usage

All dashboards are automatically deployed when Grafana is enabled and accessible through the Grafana web UI under the "Dashboards" section.

### Grafana Admin Password

**Option 1: Set manually** in the Kube-Prometheus-Stack values file:

```yaml
grafana:
  adminPassword: <your-password>
```

**Option 2: Auto-generated password** - retrieve after deployment:

```bash
kubectl -n dpf-operator-system get secret kube-prometheus-stack-grafana \
  -ojsonpath='{.data.admin-password}' | base64 -d
```

### Storage Configuration

Persistence behavior depends on each chart component's values and the cluster's
default StorageClass. This repository uses the `local-path` provisioner
(`storageClassName: local-path`) for local clusters; for production, configure
an explicit `storageClassName`, appropriate capacity, and a backup/replication
strategy in the Kube-Prometheus-Stack values.

To configure storage, modify the storage configurations in the
Kube-Prometheus-Stack values file:

**Prometheus:**

```yaml
prometheus:
  prometheusSpec:
    storageSpec:
      volumeClaimTemplate:
        spec:
          storageClassName: <your-storage-class>
          accessModes: ["ReadWriteOnce"]
          resources:
            requests:
              storage: 8Gi
```

**Grafana:**

```yaml
grafana:
  persistence:
    enabled: true
    storageClassName: <your-storage-class>
```

Make sure to replace `<your-storage-class>` with the appropriate storage class for your environment.

### Control Plane Metrics

By default, kube-controller-manager and kube-scheduler bind their metrics endpoints to `127.0.0.1`, and etcd exposes metrics on `http://127.0.0.1:2381`. To allow Prometheus to scrape them, configure these components to bind to `0.0.0.0`.

The kube-apiserver exposes metrics on its secure port and is typically reachable via its Service; ensure your ServiceMonitor is configured with the correct TLS settings (e.g., `tlsConfig` with a valid CA and `serverName`) rather than changing the apiserver bind address. Avoid using `insecureSkipVerify` unless strictly necessary.

**For kubeadm Clusters:**

```yaml
apiVersion: kubeadm.k8s.io/v1beta3
kind: ClusterConfiguration
controllerManager:
  extraArgs:
    bind-address: "0.0.0.0"
scheduler:
  extraArgs:
    bind-address: "0.0.0.0"
etcd:
  local:
    extraArgs:
      listen-metrics-urls: "http://0.0.0.0:2381"
```

### Multi-Cluster Configuration

The DPF monitoring stack supports monitoring both the Host Cluster and Tenant Control Planes (Kamaji) simultaneously.

**Grafana Multicluster Dashboard Support:**

* Enabled via `sidecar.dashboards.multicluster.global.enabled: true`
* Allows dashboards to display and filter metrics across multiple clusters using cluster labels

**Prometheus Cluster Labeling:**

All metrics scraped by the Host Cluster's Prometheus instance are automatically labeled with a `cluster` label to identify their source. This follows the approach described in the [Kamaji monitoring documentation](https://kamaji.clastix.io/guides/monitoring/#accessing-metrics).

The configuration uses two complementary approaches:

**1. ServiceMonitor Relabeling for Control Plane Components:**

The Host Cluster's control plane metrics are labeled via ServiceMonitor relabelings. Below is an example for `kubeApiServer` - add similar relabelings for all other built-in ServiceMonitors (coreDns, kubeProxy, kubeEtcd, kubeControllerManager, kubeScheduler, kubelet):

```yaml
# Add cluster label to all built-in ServiceMonitors for Host Cluster
kubeApiServer:
  serviceMonitor:
    relabelings:
      - action: replace
        targetLabel: cluster
        replacement: management
```

**2. Global External Labels for All Metrics:**

```yaml
prometheus:
  prometheusSpec:
    # Add cluster label to ALL metrics via external labels
    externalLabels:
      cluster: management
```

> [!NOTE]
> While control plane components have explicit `cluster: management` from ServiceMonitor relabelings (applied at scrape time), the `externalLabels` configuration ensures all metrics have the cluster label, including those without specific ServiceMonitor relabelings.

This ensures:
* **Host Cluster control plane** (kube-apiserver, kube-controller-manager, kube-scheduler) are labeled with `cluster: management`
* **All other Host Cluster metrics** (DPF operator, Kube-State-Metrics, kubelet, etc.) are also labeled with `cluster: management`
* **Kamaji tenant cluster control planes** can be scraped with their own cluster labels (e.g., `cluster: charlie`) following the [Kamaji ServiceMonitor examples](https://kamaji.clastix.io/guides/monitoring/#enable-metrics-scraping)

## Loki

Loki provides log aggregation and storage for both Host Cluster and DPU cluster logs.

**Log Sources:**

* **Host Cluster logs**: Collected by OpenTelemetry Collector (filelog receiver)
* **DPU Cluster logs**: Forwarded by DPU OpenTelemetry Collectors via OTLP
* **Kamaji DPU cluster audit logs**: The Host Cluster OpenTelemetry Collector also scrapes the
  kube-apiserver audit logs that each Kamaji-hosted DPU cluster writes to the host at
  `/var/log/kubernetes/kamaji/<cluster-name>/audit.log`. These entries are tagged with
  `log.type: k8s-audit` and a per-cluster `cluster` label and forwarded to Loki.

**Integration:**

* Logs are stored with cluster labels (`cluster: management` or `cluster: dpucluster-<name>`) for multi-cluster filtering
* Accessible via Grafana's Explore interface using LogQL queries

For querying and configuration details, see the [Loki documentation](https://grafana.com/docs/loki/latest/).

## OpenTelemetry Collector

The OpenTelemetry Collector on the Host Cluster runs as a DaemonSet with three purposes:

1. **OTLP Receiver**: Receives logs from DPU cluster OpenTelemetry Collectors (gRPC 4317, HTTP 4318, exposed via NodePort 30050)
2. **Local Log Collection**: Collects logs from Host Cluster pods via filelog receiver
3. **Kamaji Audit Log Collection**: A dedicated `filelog/audit` receiver scrapes the Kamaji DPU
   cluster kube-apiserver audit logs mounted from the host (`/var/log/kubernetes/kamaji/*/audit.log`)
   and forwards them to Loki through a separate `logs/audit` pipeline. The collector runs as root so
   it can read these host-written files.

**Exporters:**

* Logs to Loki via `otlphttp` exporter
* Metrics to Prometheus via `prometheusremotewrite` exporter

For configuration details, see the [OpenTelemetry Collector documentation](https://opentelemetry.io/docs/collector/).

### IPv6 and Dual-Stack Gateways

Provide a management gateway reachable from every DPU cluster. Configure:

* Collector and Tempo OTLP listeners, and the collector health endpoint, for the required IP
  families, for example `:4317` instead of `0.0.0.0:4317`.
* A collector Service with `ipFamilyPolicy: PreferDualStack`. The management cluster must provide
  the necessary Service ranges and routes; this policy cannot add IPv6 to an IPv4-only network.
* TLS certificates whose SANs cover every gateway address used by DPU clusters, including node
  InternalIPs, VIPs and DNS names.

Write IPv6 literals in URLs with brackets, for example `https://[2001:db8::20]:30051`.

### Custom Configuration

The [operator-managed collector](operator-managed-components.md#opentelemetry-collector) on each DPU cluster uses the
packaged configuration. Whether that collector runs is decided on `DPFOperatorConfig`: it is deployed when `logging`,
`metrics`, or `tracing` has an endpoint, and `spec.monitoring.openTelemetryCollector.disable: true` removes it. A custom
configuration belongs on a separate `DPUService`.

To run a collector with your own receivers, processors, exporters, and pipelines, apply a separate `DPUService`. Use a
different name. The example below uses the v30.0.1 `dpu-networking` chart from the NVIDIA Helm registry. When this
installation uses another registry or DPF version, copy `spec.helmChart.source` from a system DPUService in
`dpf-operator-system` that uses that chart, such as `flannel`. Set
`opentelemetry-collector.enabled: true` and `opentelemetry-collector.config` to the whole collector document. `logging`,
`metrics`, and `tracing` are not merged into `config`. Keep the `health_check` extension on port 13133 so the DaemonSet
probes succeed. The Service exposes 4317, 4318, and 8888. Set `extraPorts` for any other port the config listens on. The
container is privileged, so the DPUService must set `spec.security.privileged: true`.
Run the custom collector together with the packaged one, or run only the custom collector by disabling the packaged one:

```yaml
spec:
  monitoring:
    openTelemetryCollector:
      disable: true
```

```yaml
apiVersion: svc.dpu.nvidia.com/v1alpha1
kind: DPUService
metadata:
  name: custom-opentelemetry-collector
  namespace: dpf-operator-system
  labels:
    # Required so the DPUService controller passes the values the subchart needs.
    dpu.nvidia.com/component: custom-opentelemetry-collector
spec:
  security:
    privileged: true
  helmChart:
    source:
      repoURL: https://helm.ngc.nvidia.com/nvidia/doca
      version: v30.0.1
      chart: dpu-networking
    values:
      opentelemetry-collector:
        enabled: true
        config:
          extensions:
            health_check:
              endpoint: 0.0.0.0:13133
          receivers:
            otlp:
              protocols:
                grpc:
                  endpoint: 0.0.0.0:4317
                http:
                  endpoint: 0.0.0.0:4318
          exporters:
            otlphttp/traces:
              endpoint: https://otel.example.com:4318
          service:
            extensions: [ health_check ]
            pipelines:
              traces:
                receivers: [ otlp ]
                exporters: [ otlphttp/traces ]
```

## Kube-State-Metrics

The user-deployed Kube-State-Metrics instance monitors Host Cluster Kubernetes resources (Pods, Deployments, Nodes, etc.). This is separate from the operator-deployed Kube-State-Metrics that monitors DPU custom resources.

**Difference from DPF-Operator-Managed KSM:**

* **User-Managed KSM**: Monitors standard Kubernetes resources on Host Cluster
* **Operator KSM**: Monitors DPF custom resources (DPU, IPPool, ServiceChain) on DPU clusters

Both expose metrics to Prometheus via ServiceMonitor.

### Exposing DPF Custom Resource Metrics

The DPF operator Helm chart ships a `dpf-operator-customresourcestate-config` ConfigMap containing the CustomResourceState metric configuration for DPF CRDs. The shipped `kube-state-metrics` values already mount this ConfigMap and grant the required RBAC, so a default DPF installation works as-is.

If you bring your own `kube-state-metrics` installation, configure the KSM Pod to:

1. Mount the `dpf-operator-customresourcestate-config` ConfigMap as a file (`volumes` / `volumeMounts`)
2. Pass `--custom-resource-state-config-file` pointing at that file (`extraArgs`)
3. Grant `list`/`watch` RBAC on the DPF API groups and on `customresourcedefinitions` (`rbac.extraRules`)

A minimal Helm values snippet for the `kube-state-metrics` helm chart to wire this up looks like:

```yaml
volumes:
  - name: customresourcestate-config
    configMap:
      name: dpf-operator-customresourcestate-config
volumeMounts:
  - name: customresourcestate-config
    mountPath: /etc/customresourcestate
    readOnly: true
extraArgs:
  - --custom-resource-state-config-file=/etc/customresourcestate/config.yaml
rbac:
  extraRules:
    - apiGroups:
        - svc.dpu.nvidia.com
        - operator.dpu.nvidia.com
        - provisioning.dpu.nvidia.com
        - storage.dpu.nvidia.com
        - vpc.dpu.nvidia.com
      resources: ["*"]
      verbs: ["list", "watch"]
    - apiGroups: ["apiextensions.k8s.io"]
      resources: ["customresourcedefinitions"]
      verbs: ["list", "watch"]
```

For the full reference values shipped with DPF (including affinity, tolerations, ServiceMonitor, and label allowlist), see:

<details markdown="1"><summary><b>kube-state-metrics values</b></summary>

[embedmd]:#(../../../../../deploy/helmfiles/values/kube-state-metrics.yaml)
```yaml
# Kube State Metrics configuration
affinity:
  nodeAffinity:
    requiredDuringSchedulingIgnoredDuringExecution:
      nodeSelectorTerms:
        - matchExpressions:
            - key: "node-role.kubernetes.io/master"
              operator: Exists
        - matchExpressions:
            - key: "node-role.kubernetes.io/control-plane"
              operator: Exists
tolerations:
  - key: node-role.kubernetes.io/master
    operator: Exists
    effect: NoSchedule
  - key: node-role.kubernetes.io/control-plane
    operator: Exists
    effect: NoSchedule
extraArgs:
  - --custom-resource-state-config-file=/etc/customresourcestate/config.yaml
  - --metric-labels-allowlist=pods=[svc.dpu.nvidia.com/service],daemonsets=[svc.dpu.nvidia.com/service],deployments=[svc.dpu.nvidia.com/service]
# Only run the collectors for resources that are relevant for observing DPF.
# These are all low-cardinality; the pod metrics are the main cardinality
# driver and are further filtered in the ServiceMonitor. The DPF resource
# state metrics come from the custom resource state config and are not
# affected by this list.
collectors:
  - cronjobs
  - daemonsets
  - deployments
  - endpoints
  - jobs
  - namespaces
  - nodes
  - persistentvolumeclaims
  - persistentvolumes
  - pods
  - replicasets
  - resourcequotas
  - services
  - statefulsets
volumes:
  - configMap:
      defaultMode: 420
      name: dpf-operator-customresourcestate-config
    name: customresourcestate-config
volumeMounts:
  - mountPath: /etc/customresourcestate
    name: customresourcestate-config
    readOnly: true
prometheus:
  monitor:
    enabled: true
    http:
      honorLabels: true
      # Keep the DPF custom resource state metrics and the kube_* metrics of
      # the low-cardinality resources. Pod metrics are the main cardinality
      # driver and are limited to the ones consumed by the DPF dashboards and
      # alert/recording rules.
      metricRelabelings:
        - sourceLabels: [__name__]
          action: keep
          regex: dpf_(bfb|bluefieldsoftware|dpfoperatorconfig|dpu[a-z]*)_.+|kube_pod_info|kube_pod_labels|kube_pod_status_phase|kube_pod_status_ready|kube_pod_container_info|kube_pod_container_status_restarts_total|kube_pod_container_status_waiting_reason|kube_(cronjob|daemonset|deployment|endpoint|job|namespace|node|persistentvolumeclaim|persistentvolume|replicaset|resourcequota|service|statefulset)(_.+)?
rbac:
  extraRules:
    - apiGroups:
        - svc.dpu.nvidia.com
        - operator.dpu.nvidia.com
        - provisioning.dpu.nvidia.com
        - storage.dpu.nvidia.com
        - vpc.dpu.nvidia.com
      resources:
        - '*'
      verbs: ["list", "watch"]
    - apiGroups: ["apiextensions.k8s.io"]
      resources: ["customresourcedefinitions"]
      verbs: ["list", "watch"]
```

</details>

The ConfigMap must reside in the same namespace as the `kube-state-metrics` Pod in this scenario. By default the DPF operator creates it in the release namespace (`dpf-operator-system`). If KSM runs in a different namespace, set `kubeStateMetricsCRDMetrics.namespaceOverride` in the DPF operator Helm values to match.

For more information, see the [Kube-State-Metrics documentation](https://github.com/kubernetes/kube-state-metrics/tree/main/docs).

## Connecting an External Metrics Collector to DPF

DPF scrapes the control plane of every DPU cluster (kube-apiserver, kube-controller-manager and kube-scheduler) with its own Prometheus, using a credential that only that Prometheus can use. A metrics collector that runs in another namespace, for example an OpenTelemetry Collector, needs a credential of its own.

### Step 1: Deploy the RBAC to the DPU clusters

DPF already ships the RBAC that its own Prometheus uses: the `dpu-monitoring` subchart of the `dpu-networking` chart contains one ClusterRoleBinding that binds a ServiceAccount to `system:monitoring`. The ServiceAccount name is a chart value, so a `DPUService` of your own can deploy the same chart with a different name.

```yaml
apiVersion: svc.dpu.nvidia.com/v1alpha1
kind: DPUService
metadata:
  name: <dpuservice-name>                  # unique for each collector, and not dpu-monitoring
  namespace: <collector-namespace>         # the namespace where your collector runs
spec:
  deployInCluster: false
  security:
    privileged: false
  helmChart:
    source:
      repoURL: https://helm.ngc.nvidia.com/nvidia/doca
      chart: dpu-networking
      version: v30.0.0
    values:
      dpu-monitoring:
        enabled: true
        deployDPUManifests: true
        rbac:
          serviceAccountName: <service-account>  # any name except dpu-monitoring, which DPF owns
```

* The `dpu-monitoring` chart only binds the ServiceAccount to the `system:monitoring` ClusterRole. If the collector needs other permissions in the DPU clusters, deploy your own chart with the RBAC it needs through a `DPUService` instead.

### Step 2: Request the token

Create one `DPUServiceCredentialRequest` for every DPU cluster you want to scrape. The Secret is written to the collector namespace:

```yaml
apiVersion: svc.dpu.nvidia.com/v1alpha1
kind: DPUServiceCredentialRequest
metadata:
  name: <request-name>                     # unique per DPU cluster
  namespace: <collector-namespace>         # same namespace as the DPUService
spec:
  type: tokenFile
  duration: 24h                            # 10m to 24h
  serviceAccount:
    name: <service-account>                # the same name as in step 1
    namespace: <collector-namespace>       # the same namespace as the DPUService
  targetCluster:
    name: <dpucluster-name>                # the DPU cluster to scrape (kubectl get dpucluster -A)
    namespace: <dpucluster-namespace>
  secret:
    name: <token-secret>                   # unique per DPU cluster
    namespace: <collector-namespace>       # must be the namespace of your collector
```

The ServiceAccount is created in the namespace `<collector-namespace>` of the DPU cluster, which DPF creates when the DPUService of step 1 is deployed there. Until then the request reports it is not ready and is retried. Wait for the request to become ready.

### Step 3: Mount the token as a file and scrape

Mount the Secret as a volume in your collector. Kubernetes refreshes the files of a mounted Secret when it changes, so the token is current after every renewal without restarting the collector. Do not use `subPath`, and do not copy the value into an environment variable or a Secret reference in the collector configuration, because those are only read at startup.

```yaml
spec:
  containers:
    - name: collector
      volumeMounts:
        - name: dpu-token
          mountPath: <token-mount-path>    # where the collector sees the token
          readOnly: true
  volumes:
    - name: dpu-token
      secret:
        secretName: <token-secret>
        items:
          - key: TOKEN_FILE
            path: token
          - key: KUBERNETES_CA_DATA
            path: ca.crt
```

Configure the scrape to read the bearer token from the file on every request. For a Prometheus-compatible scrape configuration:

```yaml
scrape_configs:
  - job_name: <job-name>
    scheme: https
    metrics_path: /metrics
    authorization:
      type: Bearer
      credentials_file: <token-mount-path>/token
    tls_config:
      ca_file: <token-mount-path>/ca.crt
      server_name: <dpucluster-name>.<dpucluster-namespace>.svc
    static_configs:
      - targets: ["<dpucluster-name>-metrics.<dpucluster-namespace>.svc:6443"]
```

If you scrape several DPU clusters, mount one Secret per cluster, each at its own path, and add one scrape job per cluster.

`credentials_file` is re-read by Prometheus-compatible scrapers, which is what makes rotation work. A scrape configuration that inlines the token at configuration time, or that refers to a Kubernetes Secret and is then rendered by an intermediate component, does not get rotation. Some components also replace the secret reference with a placeholder in the rendered configuration, which results in `401 Unauthorized`.
