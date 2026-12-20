---
title: "CMX Initiator"
---

This documentation explains configuration and deployment of the CMX initiator as a DPUService in DPF.

The CMX initiator is a SNAP provider, `cmx`, that runs on the DPU of a compute node. It connects over RDMA to a CMX
target and exposes CMX key/value volumes to the host as NVMe KV namespaces. It is deployed with the `cmxInitiator`
component of the `dpf-storage` chart.

The manifests are in the `dpuservices/storage/cmx/initiator` directory of the
[DPF repository](https://github.com/NVIDIA/doca-platform/tree/public-main/dpuservices/storage/cmx).

# Files

| File | Purpose |
| --- | --- |
| [DPUService.yaml](#dpuservice) | Installs the `cmxInitiator` component of the `dpf-storage` chart on the DPUs. |
| [DPUObjects.yaml](#dpuobjects) | SFC networking the service attaches to: the `DPUServiceNAD`, the `cmx-initiator-pool` `DPUServiceIPAM`, the `p0` uplink and `cmx-initiator-sf` service `DPUServiceInterface`s, and the `cmx-initiator` `DPUServiceChain`. |
| [DPUFlavor.yaml](#dpuflavor) | DPU provisioning flavor: kernel arguments (including hugepages), NV config (SFs, NVMe and PCI switch emulation) and OVS setup. |

`DPUService.yaml` and `DPUObjects.yaml` must be applied together: the service declares the `cmx-initiator-sf` interface
that `DPUObjects.yaml` defines. `DPUFlavor.yaml` is referenced by the DPUs' provisioning and is applied separately.

All objects are created in the `dpf-operator-system` namespace.

# Prerequisites

The initiator DPUs must run BF4 OS `bf4-os-doca-bundle-3.3.0-627` or later, with the matching firmware.

The CMX initiator only serves the volumes the DPF storage stack asks it to attach. Before it attaches anything, the
following must run in the cluster:

* The DPF storage services (`snap-node-driver`, `snap-csi-plugin` and the host-side controllers), deployed as described
  in the [Storage Development Guide](../../../developer-guides/services/storage.md). Example deployments are in the
  `dpuservices/storage/examples/scenarios` directory of the
  [DPF repository](https://github.com/NVIDIA/doca-platform/tree/public-main/dpuservices/storage/examples/scenarios).
* A storage vendor DPU plugin that returns `cmx` from `GetSNAPProvider`, so the node driver attaches its volumes through
  the CMX initiator rather than through doca-snap. For the block storage vendor DPU plugin this is
  `dpu.blockStorageVendorDpuPlugin.config.providerName: cmx`.
* A CMX target that the initiator DPUs can reach over the RDMA fabric, for example the one in the
  `dpuservices/storage/cmx/target` directory of the
  [DPF repository](https://github.com/NVIDIA/doca-platform/tree/public-main/dpuservices/storage/cmx/target).

# Environment variables

`DPUService.yaml` uses the following variables. Export them and pass only that file through `envsubst`;
`DPUFlavor.yaml` contains a literal `"$@"`.

```shell
# DPF chart repository and version; the cmxInitiator component is available from v30.0.0
export DPF_CHART_REPO="https://helm.ngc.nvidia.com/nvidia/doca"
export DPF_CHART_VERSION="v30.0.0"
# '[]' for a registry without auth, or '[{"name": "secret-name"}]'
export DPF_IMAGE_PULL_SECRET='[]'
# registry and tag of the doca_memos_dpu_service image; the image is not published
# to a public registry yet, so set the registry that hosts it
export CMX_INITIATOR_IMAGE_REGISTRY="example.com/cmx"
export CMX_INITIATOR_IMAGE_TAG="1.0.50-3"
```

# Configuration

## DPUService

<details markdown="1"><summary><b>DPUService</b></summary>

[embedmd]:#(../../../../../dpuservices/storage/cmx/initiator/DPUService.yaml)
```yaml
---
apiVersion: svc.dpu.nvidia.com/v1alpha1
kind: DPUService
metadata:
  name: cmx-initiator
  namespace: dpf-operator-system
spec:
  serviceID: cmx-initiator
  security:
    privileged: true
  # Declared in DPUObjects.yaml, which has to be applied alongside this CR.
  interfaces:
    - cmx-initiator-sf
  helmChart:
    source:
      repoURL: $DPF_CHART_REPO
      version: $DPF_CHART_VERSION
      chart: dpf-storage
    values:
      imagePullSecrets: $DPF_IMAGE_PULL_SECRET
      serviceDaemonSet:
        updateStrategy:
          type: RollingUpdate
          rollingUpdate:
            maxUnavailable: 1
        resources:
          memory: "4Gi"
          hugepages-2Mi: "4Gi"
          cpu: "8"
          nvidia.com/bf_sf: 1
      dpu:
        cmxInitiator:
          enabled: true
          providerName: "cmx"
          image:
            repository: $CMX_INITIATOR_IMAGE_REGISTRY/doca_memos_dpu_service
            tag: $CMX_INITIATOR_IMAGE_TAG
          appArgs: "-m 0xff"
```

</details>

## DPUObjects

<details markdown="1"><summary><b>DPUObjects</b></summary>

[embedmd]:#(../../../../../dpuservices/storage/cmx/initiator/DPUObjects.yaml)
```yaml
---
apiVersion: svc.dpu.nvidia.com/v1alpha1
kind: DPUServiceNAD
metadata:
  name: mybrsfc-storage
  namespace: dpf-operator-system
spec:
  resourceType: sf
  ipam: true
  bridge: "br-sfc"
---
apiVersion: svc.dpu.nvidia.com/v1alpha1
kind: DPUServiceIPAM
metadata:
  name: cmx-initiator-pool
  namespace: dpf-operator-system
spec:
  metadata:
    labels:
      svc.dpu.nvidia.com/pool: cmx-initiator-pool
  subnet:
    subnet: "10.44.46.0/24"
    gateway: "10.44.46.1"
    perNodeIPCount: 4
---
apiVersion: svc.dpu.nvidia.com/v1alpha1
kind: DPUServiceInterface
metadata:
  name: p0
  namespace: dpf-operator-system
spec:
  template:
    spec:
      template:
        metadata:
          labels:
            uplink: "p0"
        spec:
          interfaceType: physical
          physical:
            interfaceName: p0
---
apiVersion: svc.dpu.nvidia.com/v1alpha1
kind: DPUServiceInterface
metadata:
  name: cmx-initiator-sf
  namespace: dpf-operator-system
spec:
  template:
    spec:
      template:
        metadata:
          labels:
            svc.dpu.nvidia.com/service: cmx-initiator
            svc.dpu.nvidia.com/interface: app_sf
        spec:
          interfaceType: service
          service:
            serviceID: cmx-initiator
            network: mybrsfc-storage
            interfaceName: app_sf
---
apiVersion: svc.dpu.nvidia.com/v1alpha1
kind: DPUServiceChain
metadata:
  name: cmx-initiator
  namespace: dpf-operator-system
spec:
  template:
    spec:
      template:
        spec:
          switches:
          - serviceMTU: 9000
            ports:
            - serviceInterface:
                matchLabels:
                  uplink: p0
            - serviceInterface:
                matchLabels:
                  svc.dpu.nvidia.com/service: cmx-initiator
                  svc.dpu.nvidia.com/interface: app_sf
                ipam:
                  matchLabels:
                    svc.dpu.nvidia.com/pool: cmx-initiator-pool
```

</details>

## DPUFlavor

<details markdown="1"><summary><b>DPUFlavor</b></summary>

[embedmd]:#(../../../../../dpuservices/storage/cmx/initiator/DPUFlavor.yaml)
```yaml
---
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUFlavor
metadata:
  name: cmx-initiator
  namespace: dpf-operator-system
spec:
  bfcfgParameters:
    - UPDATE_ATF_UEFI=yes
    - UPDATE_DPU_OS=yes
    - WITH_NIC_FW_UPDATE=yes
  configFiles:
    - operation: override
      path: /etc/mellanox/mlnx-bf.conf
      permissions: "0644"
      raw: |
        ALLOW_SHARED_RQ="no"
        IPSEC_FULL_OFFLOAD="no"
        ENABLE_ESWITCH_MULTIPORT="yes"
        RDMA_SET_NETNS_EXCLUSIVE="no"
    - operation: override
      path: /etc/mellanox/mlnx-ovs.conf
      permissions: "0644"
      raw: |
        CREATE_OVS_BRIDGES="no"
        OVS_DOCA="yes"
    - operation: override
      path: /etc/mellanox/mlnx-sf.conf
      permissions: "0644"
      raw: ""
  grub:
    kernelParameters:
      - console=hvc0
      - console=ttyAMA0
      - earlycon=pl011,0x13010000
      - net.ifnames=0
      - biosdevname=0
      - iommu.passthrough=1
      - cgroup_no_v1=net_prio,net_cls
      # 2048 pages (4Gi) for the CMX initiator and 250 pages for OVS-DOCA
      - hugepagesz=2048kB
      - hugepages=2298
  nvconfig:
    - device: "*"
      parameters:
        - PF_BAR2_ENABLE=0
        - PER_PF_NUM_SF=1
        - PF_TOTAL_SF=20
        - PF_SF_BAR_SIZE=10
        - NUM_PF_MSIX_VALID=0
        - PF_NUM_PF_MSIX_VALID=1
        - PF_NUM_PF_MSIX=228
        - INTERNAL_CPU_MODEL=1
        - INTERNAL_CPU_OFFLOAD_ENGINE=0
        - SRIOV_EN=1
        - NUM_OF_VFS=46
        - LAG_RESOURCE_ALLOCATION=1
        - PCI_SWITCH_EMULATION_ENABLE=1
        - PCI_SWITCH_EMULATION_NUM_PORT=32
        - NVME_EMULATION_ENABLE=1
        - NVME_EMULATION_NUM_PF=0
        - LINK_TYPE_P1=ETH
        - LINK_TYPE_P2=ETH
  scalableFunctions:
    - count: 20
      device: "*"  # alternatively device: p0
      poolName: bf_sf
  ovs:
    rawConfigScript: |
      _ovs-vsctl() {
        ovs-vsctl --timeout 15 "$@"
      }

      _ovs-vsctl --if-exists del-br ovsbr1
      _ovs-vsctl --if-exists del-br ovsbr2
      ovs-appctl --timeout 15 dpctl/del-dp system@ovs-system || true

      _ovs-vsctl set Open_vSwitch . other_config:doca-init=true
      _ovs-vsctl set Open_vSwitch . other_config:dpdk-max-memzones=50000
      _ovs-vsctl set Open_vSwitch . other_config:hw-offload=true
      _ovs-vsctl set Open_vSwitch . other_config:pmd-quiet-idle=true
      _ovs-vsctl set Open_vSwitch . other_config:max-idle=20000
      _ovs-vsctl set Open_vSwitch . other_config:max-revalidator=5000
      _ovs-vsctl remove Open_vSwitch . other_config default-datapath-type || true

      if systemctl list-unit-files openvswitch-switch.service &>/dev/null; then
        systemctl restart openvswitch-switch
      elif systemctl list-unit-files openvswitch.service &>/dev/null; then
        systemctl restart openvswitch
      fi
      _ovs-vsctl --may-exist add-br br-sfc
      _ovs-vsctl set bridge br-sfc datapath_type=netdev
      _ovs-vsctl set bridge br-sfc fail_mode=secure
      _ovs-vsctl --may-exist add-port br-sfc p0
      _ovs-vsctl set Interface p0 type=dpdk
      _ovs-vsctl set Interface p0 mtu_request=9000
      _ovs-vsctl set Port p0 external_ids:dpf-type=physical
```

</details>

# Scoping to specific DPUs

As shipped, the objects apply to every DPU node in the DPU cluster. To restrict the CMX initiator to some DPUs, set the
same selector on each object:

| Object | Field | Type |
| --- | --- | --- |
| `DPUService` | `spec.serviceDaemonSet.nodeSelector` | `NodeSelector` (`nodeSelectorTerms`) |
| `DPUServiceIPAM` | `spec.nodeSelector` | `NodeSelector` (`nodeSelectorTerms`) |
| `DPUServiceInterface` (`p0`, `cmx-initiator-sf`) | `spec.template.spec.nodeSelector` | label selector (`matchLabels`) |
| `DPUServiceChain` | `spec.template.spec.nodeSelector` | label selector (`matchLabels`) |

`DPUServiceNAD` has no node selector. If the interface or the chain are scoped more widely than the service, they are
created on DPUs where the service does not run.

# Deploying

The files are examples: they need the changes below before they work in your cluster. Do them from top to bottom.

* **Set the IP addressing.** In `DPUObjects.yaml`, change the subnet and gateway of `cmx-initiator-pool`.
  `10.44.46.0/24` is example addressing, not a usable default. The initiator SF must be able to reach the addresses of
  the CMX target over RDMA, so pick a subnet that is routed to the target network, and that does not overlap with
  another `DPUServiceIPAM` in the same cluster.
* **Decide where it runs.** See [Scoping to specific DPUs](#scoping-to-specific-dpus).
* **Check the uplink.** `DPUObjects.yaml` defines its own `DPUServiceChain` (`cmx-initiator`) on the `p0` uplink. If
  the same DPUs also run another chain that uses `p0` (for example `hbn`), two chains on the same uplink install
  conflicting flows. In that case do not apply `cmx-initiator`; add the `cmx-initiator-sf` port to the existing chain
  instead, or scope the objects to different DPUs.
* **Check the `p0` interface.** `DPUObjects.yaml` also defines the `DPUServiceInterface` `p0`, with the label
  `uplink: p0`. A cluster has a single `p0` object, so applying the file updates one that already exists. The CMX
  target and `hbn` define the same `p0`, so they converge. Other deployments define `p0` with a different label (for
  example `interface: p0`), and the services that select it by that label would lose the uplink. If your cluster
  already has a `p0`, remove it from `DPUObjects.yaml` and change the `uplink: p0` selector of the `cmx-initiator`
  chain to the label your `p0` has.
* **Raise the high-speed MTU.** The `cmx-initiator` chain sets `serviceMTU: 9000`, the MTU of the initiator SF, so RDMA
  with the default 4096 MTU works over it. Without it the SF gets the 1500 default, whatever the NAD or the uplink MTU.
  A chain whose `serviceMTU` is above `spec.networking.highSpeedMTU` in the `DPFOperatorConfig` is rejected, and that
  also defaults to 1500, so set it to at least 9000:

  ```bash
  kubectl -n dpf-operator-system patch dpfoperatorconfig dpfoperatorconfig --type=merge \
    -p '{"spec":{"networking":{"highSpeedMTU":9000}}}'
  ```

  The right value is data center specific; keep `serviceMTU`, `highSpeedMTU` and the `p0` MTU in `DPUFlavor.yaml`
  consistent, and all of them above the RDMA MTU.
* **Leave the shared names alone.** Keep the `DPUServiceNAD` name `mybrsfc-storage`. It is identical to the one in the
  storage scenarios and the CMX target, so they converge on a single NAD on the `br-sfc` bridge.
* **Review `DPUFlavor.yaml`.** It is the storage scenario flavor with hotplug NVMe emulation, sized for the CMX
  initiator. Check it against the DPU provisioning you use before referencing it from there:
  * It reserves 2298 pages of 2 MiB: 2048 (4Gi) for the CMX initiator, matching `hugepages-2Mi` in `DPUService.yaml`,
    and 250 for OVS-DOCA.
  * It sets `mtu_request=9000` on `p0`. Keep the Ethernet MTU above the RDMA MTU, which is 4096 by default; RDMA with a
    4096 MTU does not work over a 1500 MTU.
  * `PF_TOTAL_SF=20` and `scalableFunctions` provide the SF the initiator requests, with room for the other storage
    services.
* **Running next to doca-snap.** The CMX initiator and doca-snap compete for DPU resources: each requests 4Gi of 2 MiB
  hugepages, and both pin cores 0-7 by default. To run both on the same DPU, raise `hugepages` in the flavor to cover
  both (4346 pages: 2048 + 2048 + 250) and set disjoint core masks, for example `appArgs: "-m 0xff00"` in
  `DPUService.yaml`.
* **Apply.** `DPUService.yaml` and `DPUObjects.yaml` together, from the `dpuservices/storage/cmx/initiator` directory
  of the repository or from local copies of the files in [Configuration](#configuration):

  ```bash
  kubectl apply -f DPUObjects.yaml
  envsubst < DPUService.yaml | kubectl apply -f -
  ```

  `DPUFlavor.yaml` is applied separately and referenced by the DPU provisioning (`DPUSet` or `DPUDeployment`).
* **Check.** The `DPUService` `cmx-initiator` becomes ready, and the `DPUServiceInterface` `cmx-initiator-sf` and the
  `DPUServiceChain` `cmx-initiator` are created on the intended DPUs. You can check this using either
  [dpfctl](../../../operational-readiness/troubleshooting/dpfctl/README.md) or kubectl:

  **Using dpfctl (recommended):**

  ```bash
  dpfctl describe all --show-resources=dpuservice/cmx-initiator --show-conditions=all
  ```

  **Using kubectl:**

  ```bash
  kubectl -n dpf-operator-system get dpuservice,dpuserviceinterface,dpuservicechain
  ```

  On the DPU, the initiator serves its RPC socket at `/var/lib/nvidia/storage/snap/providers/cmx/snap.sock`.

# Attaching a volume

Volumes are attached through the DPF storage API as for doca-snap, with the storage vendor DPU plugin that returns
`cmx`. Once a `VolumeAttachment` is attached, `status.dpu.pciDevices` reports the NVMe function the KV namespace is
exposed on.

# Known limitations

* When the initiator pod is re-created, MEMOS does not reconnect to the CMX target, and the initiator logs
  `Failed to resolve RDMA device`.
