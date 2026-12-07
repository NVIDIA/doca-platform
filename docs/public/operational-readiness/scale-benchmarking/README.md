---
title: "DPF Scaling and Capacity Planning"
---

# DPF scaling and capacity planning

[[_TOC_]]

The document describes general guidelines for DPF setup including: management-cluster resources, dpu kamaji cluster capacity planning, dpfOperator configuration, and observed time to download the image and get the dpus to Ready state.

## 1. Benchmark setup and resource inventory

DPF uses its [open-source scale simulator](https://github.com/NVIDIA/doca-platform-scale-sim) to benchmark simulated DPUs. The largest run covered **4,500 DPUs**, of which 4,364 reached Ready. Adjust the resource usage numbers to the size of your cluster.

The component resource usage in section 2 is a 7-day Prometheus window with average values calculated using promql queries. The object counts below are from the peak snapshot.

| Resource | Cluster | Objects |
|----------|---------|--------:|
| DPUs | Management | 4,500 |
| Ready DPUs | Management | 4,364 |
| DPUClusters | Management | 1 |
| DPUServices | Management | 20 |
| DPUServiceInterfaces | Management | 22 |
| DPUServiceChains | Management | 11 |
| DPUDeployments | Management | 0 |
| Nodes | Tenant | 4,365 |
| Pods | Tenant | 52,381 |
| DaemonSets | Tenant | 12 |
| ServiceChains | Tenant | 47,960 |
| NodeServiceInterfaces | Tenant | 7,469 |


## 2. Component resource requests and limits

All values are **per replica/container**, excluding sidecars. Measured CPU is in cores and memory in GiB.

Measured values are the **7-day window**, collected from Prometheus. CPU is the average over a trailing 5 minutes, evaluated every minute. 

The DPF controllers and the tenant controller-manager use leader election, so only one replica does work. The figures below are the active replica; standby replicas idle at about 0.003 cores and 0.2–0.3 GiB. For the tenant API server, the highest per-replica average is shown.

* **Requests:** average CPU/memory over the window + 25% headroom.
* **Limits:** the limits in the table are the values used in the benchmark, so they are not a fixed multiple of the request. **CPU limits are optional.** Memory limits are not.

For the Kamaji tenant control plane components (Kubernetes API server, controller-manager and scheduler), do not set a CPU limit when they run on a dedicated control plane machine, because CPU throttling only adds latency. Keep a memory limit in all cases, since a runaway API server can otherwise exhaust the node. If they share a machine with other workloads, they can suffer from noisy neighbours; in that case, also set a CPU limit. Use the limits in the following table as a starting point, scaled to the size of your cluster. For example, for a 2k-DPU cluster, divide the numbers by 2.

| Component | Replicas | Measured average CPU / GiB | Request CPU / memory | Limit CPU / memory |
|-----------|---------:|--------------------------:|----------------------|--------------------|
| Tenant Kubernetes API server (Kamaji) | 3 | 4.968 / 26.81 | 6500m / 36Gi | (optional) 13 / 54Gi |
| Tenant Kubernetes controller-manager (Kamaji) | 3 | 1.627 / 1.72 | 2250m / 2.5Gi | (optional) 4500m / 4Gi |
| Tenant Kubernetes scheduler (Kamaji) | 3 | 0.026 / 1.25 | 500m / 2Gi | (optional) 2/ 3Gi |
| Provisioning controller | 2 | 0.799 / 1.74 | 1 / 2.5Gi | 4 / 8Gi |
| DPUService controller | 2 | 0.119 / 3.30 | 200m / 5Gi | 500m / 9Gi |
| ServiceChainSet controller | 2 | 1.228 / 0.94 | 2 / 1.5Gi | 4 / 16Gi |
| Kamaji etcd | 3 | 1.409 / 1.01 | 2 / 1.5Gi | 4 / 10Gi |
| DPF operator | 1 | 0.007 / 0.27 | 50m / 512Mi | 500m / 1Gi |
| Kamaji cluster manager | 2 | 0.001 / 0.09 | 50m / 256Mi | 500m / 512Mi |
| Kamaji controller | 1 | 0.003 / 0.13 | 50m / 256Mi | 500m / 512Mi |
| Maintenance operator | 1 | 0.008 / 0.23 | 50m / 512Mi | 500m / 512Mi |

## 3. DPF operator configuration and parallelism

| Component | Resource configuration |
|-----------|------------------------|
| Provisioning controller | `DPFOperatorConfig.spec.provisioningController.controller.resources` |
| DPUService controller | `DPFOperatorConfig.spec.dpuServiceController.controller.resources` |
| ServiceChainSet controller | `DPFOperatorConfig.spec.serviceSetController.controller.resources` |
| Tenant API server / scheduler / controller-manager | `TenantControlPlane.spec.controlPlane.deployment.resources.{apiServer,scheduler,controllerManager}`; use the persistent override supported by the installed DPF release |
| DPF operator | DPF Helm values: `controllerManager.resources` |
| Kamaji controller / etcd | Kamaji Helm values: `resources` / `kamaji-etcd.resources` |

By default DPF configures the DPFOperatorConfig-managed controllers (provisioning, DPUService and ServiceChainSet) with CPU/memory requests and limits. Modify them in the DPFOperatorConfig based on the size of your cluster. The DPF operator and Kamaji controller/etcd are configured through their Helm values, as listed above.

Example block to merge into the existing operator configuration. The resources match the table in section 2; the parallelism settings are the ones used for the 4,500-DPU benchmark (see section 6):

```yaml
spec:
  provisioningController:
    replicas: 2
    maxDPUParallelInstallations: 500
    dpuMaxConcurrentReconciles: 10
    dpuDeviceMaxConcurrentReconciles: 100
    maxUnavailableDPUNodes: 500
    multiDPUOperationsSyncWaitTime: 5s
    controller:
      resources:
        requests: {cpu: "1", memory: 2560Mi}
        limits: {cpu: "4", memory: 8Gi}
  serviceSetController:
    replicas: 2
    controller:
      resources:
        requests: {cpu: "2", memory: 1536Mi}
        limits: {cpu: "4", memory: 16Gi}
```

How these values were chosen: the benchmark had to reach 4,500 DPUs, so the parallelism settings are scaled up from the defaults. `maxDPUParallelInstallations` is 500 instead of the default 50, so 4,500 DPUs install in 9 waves instead of 90. `dpuDeviceMaxConcurrentReconciles` is 100 and `dpuMaxConcurrentReconciles` is 10 so the controller can keep that many DPUs moving through their phases. `maxUnavailableDPUNodes` is raised to match the installation limit so node disruption does not throttle it. Scale these down proportionally for a smaller cluster.

## 4. etcd storage capacity

The reference measurements below describe **Kamaji's datastore**, not the management Kubernetes cluster's own etcd. They are a **point-in-time sample taken on a given day(not a 7-day window)**, using each member's second raw metric sample; latency uses the difference between its two samples, **30 seconds apart**. CPU and memory for etcd over the 7-day window are in section 2.

| Kamaji member | Role | Allocated DB GiB | Live DB GiB |  WAL fsync p99 ms |  backend commit p99 ms |
|---------------|------|-----------------:|------------:|------------------:|-----------------------:|
| `kamaji-etcd-0` | Follower | 3.552 | 0.713 | 0.99 | 5.15 |
| `kamaji-etcd-1` | Follower | 3.553 | 0.607 | 0.99 | 7.22 |
| `kamaji-etcd-2` | Leader | 3.552 | 0.626 | 0.99 | 3.93 |

| Configuration / status | Measured value |
|------------------------|----------------|
| etcd version | 3.5.17 |
| Backend quota per member | 16GiB; allocated DB is about 22.2% of quota. The quota is larger than the PVC, so the volume can fill before etcd raises its space alarm. Keep the quota at or below the PVC size, or enlarge the PVC |
| PVC capacity per member | 8Gi, `local-path` |
| Periodic compaction | Every five minutes |
| Datastore / tenant schema | `default` / `/18a5a9ca-e3b9-41ca-ab2e-fbea17f8ef5a` (TenantControlPlane storage status) |
| Member placement | All three Kamaji members are on `master1` |
| Alarm query | No alarms returned by members 1 and 2; member 0's query failed |

Kamaji etcd volume must not share the node's root filesystem. If the same disk is holding the OS, kubelet, container images, Prometheus and other volumes, etcd will share I/O with all of it. etcd needs a dedicated disk. On top of that, each etcd member needs to be pinned to a separate node. If all three members are pinned to one node, a node or disk failure takes out the whole datastore.


## 5. DPU Image transfer — ISO and PLDM download

| Condition | Assumption |
|-----------|------------|
| ISO image | 4.2 GB per client |
| PLDM image | 85 MB per client |
| Combined payload | 4.285 GB per client; decimal GB/MB |
| Server | One node with a shared 1 Gbps outbound link |
| Clients | No client-side bandwidth bottleneck; each downloads both files once |
| Realistic transfer rate | 85% of server line rate: 850 Mbps (106.25 MB/s) |

| Clients | Ideal time at 1 Gbps line rate | Realistic  at 85% bandwidth |
|--------:|-------------------------------:|------------------------------------:|
| 50 | 29 min | 34 min |
| 100 | 57 min | 1h 07m |
| 200 | 1h 54m | 2h 14m |
| 300 | 2h 51m | 3h 22m |
| 400 | 3h 49m | 4h 29m |
| 500 | 4h 46m | 5h 36m |
| 600 | 5h 43m | 6h 43m |
| 700 | 6h 40m | 7h 51m |
| 800 | 7h 37m | 8h 58m |
| 900 | 8h 34m | 10h 05m |
| 1,000 | 9h 31m | 11h 12m |

Firmware flashing, reboot, node join, retries, and service readiness add time on top of these numbers. Every DPU downloads the image during provisioning, so these timings apply to however many DPUs you provision in parallel and depend on your network bandwidth.

## 6. DPU time to Ready and operations

The reference setup uses the following provisioning settings:

| Setting under `spec.provisioningController` | Captured value | Purpose |
|--------------------------------------------|---------------:|---------|
| `replicas` | 2 | Availability for the provisioning controller |
| `maxDPUParallelInstallations` | 500 | Maximum DPUs installing concurrently (default 50); see the note below on when a slot is released |
| `dpuMaxConcurrentReconciles` | 10 | DPU reconcile workers |
| `dpuDeviceMaxConcurrentReconciles` | 100 | DPUDevice reconcile workers |
| `maxUnavailableDPUNodes` | 500 | Node-effect / rolling-update disruption bound |
| `multiDPUOperationsSyncWaitTime` | 5s | Spacing between operations on DPUs of one host |

A DPU holds an installation slot from the start of provisioning until its installation finishes:

* **Normal paths (Redfish, host-agent):** the slot is released when installation finishes and the DPU enters `DPUConfig`. Time spent in `DPUConfig`, `DPUClusterConfig` and later phases does not count against the limit.
* A slot is also released when a DPU moves to `Error` or `Deleting`.


Above configuration settings will determine how much overall time it will take to bring up the full cluster. It is essentially allowing how many DPUs you can provision in parallel, timeouts for different operations, threads/goroutines for provisioning controllers.

### Observed provisioning

Duration is **Ready-condition `lastTransitionTime` minus DPU `creationTimestamp`**, for Ready DPUs only. 

| Measurement | 4,500-DPU benchmark |
|-------------|--------------------:|
| Ready DPUs | 4,364 |
| Mean time to Ready | 4h 47m |
| Median | 4h 50m |
| p90 | 7h 40m |
| Minimum | 0h 37m |
| Maximum | 9h 23m |

All but 2 of the DPUs were created in a single batch. The mean time to Ready was about 4h 47m, we process 500 DPUs(maxDPUParallelInstallations config param in dpfOperator) in a single batch. A slot is held only during OS install. OS install roughly takes between 17.6 and 25.4 minutes, so 4,500 DPUs in 9 waves of 500 spend roughly 2h 38m to 3h 48m in OS install, before any other provisioning work. Real hardware install times will differ. The remaining time was spent elsewhere in provisioning and has not been broken down by phase.
