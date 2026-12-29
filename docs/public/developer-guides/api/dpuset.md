---
title: "DPUSet"
---

[[_TOC_]]

The DPUSet is a Kubernetes CRD which managed the DPU CRs in DPF.

## Updating the DPUSet

An update to the DPUSet can be done for upgrading the BFB or modifying provisioning parameters.

> [!NOTE]
> This operation will result in a network
> disruption and also a host reboot.
> `DPFOperatorConfig.spec.provisioningController.maxUnavailableDPUNodes` (default 50)
> is the sole concurrency control for rolling updates. The DPUSet controller uses
> it as the maximum number of unavailable DPUs when deleting outdated DPUs, and
> DPUNodeMaintenance uses it to limit unavailable DPU nodes during node effects.
> The deprecated `DPUSet.spec.strategy.rollingUpdate.maxUnavailable` value is ignored.
> The cluster can also be divided into several DPU-Sets, please refer to the section
> "Using several DPU Sets"

These are the required steps for upgrading the BFB on a set of DPUs
(The BFB is specified as part of the DPU Set CRD):

**1.** Create a BFB YAML that includes the required BFB file and also assigns a distinct name for the object (Different
from the currently used BFB objects). After applying the YAML, the BFB will be pulled from the specified URL to the
shared storage:

```yaml
---
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: BFB
metadata:
  name: bf-bundle-new
  namespace: dpf-operator-system
spec:
  url: https://content.mellanox.com/BlueField/BFBs/Ubuntu24.04/bf-bundle-3.6.1-20_26.11_ubuntu-24.04_64k_prod.bfb
```

**2.** Update the DPUSet YAML to point to the new BFB object:

```yaml
---
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUSet
metadata:
  name: dpuset
  namespace: dpf-operator-system
spec:
  dpuNodeSelector:
    matchLabels:
      feature.node.kubernetes.io/dpu-enabled: "true"
  strategy:
    type: RollingUpdate
  dpuTemplate:
    spec:
      dpuFlavor: passthrough
      bfb:
        name: bf-bundle-new
      nodeEffect:
        taint:
          key: "dpu"
          value: "provisioning"
          effect: NoSchedule
```

**3.** Then delete the DPU objects of the relevant DPUs.

This will initiate a provisioning cycle for the DPUs using the new BFB image:

```shell
kubectl delete dpu -n dpf-operator-system worker1-0000-2b-00 worker2-0000-2b-00
```
**4.** You can later delete the previous BFB object:

```shell
kubectl delete bfb -n dpf-operator-system bf-bundle
```

### Using several DPU Sets

There's an option to create several DPU-Set objects, and assign them to different groups of worker nodes.
This is done by adding relevant labels to the node selector in the DPUSet object YAML.
Each DPU Set can use a different BFB object, can have a different DPU flavor, a different rolling update strategy, etc.

For example:

```yaml
---
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUSet
metadata:
  name: dpuset-dk
  namespace: dpf-operator-system
spec:
  dpuNodeSelector:
    matchLabels:
      e2e.servers/dk: "true"
  strategy:
    type: RollingUpdate
  dpuTemplate:
    spec:
      dpuFlavor: passthrough
      bfb:
      name: bf-bundle-dk-ga
      nodeEffect:
      taint:
        key: "dpu"
        value: "provisioning"
        effect: NoSchedule
```

## Cluster Configuration

The `spec.dpuTemplate.spec.cluster` section in the DPUSet allows you to specify configuration for the Kubernetes cluster
that the DPU will join.

### nodeLabels

The `spec.dpuTemplate.spec.cluster.nodeLabels` field specifies custom labels to add to the Kubernetes node when the DPU
joins the cluster. This is a map of string key-value pairs. Updating `spec.dpuTemplate.spec.cluster.nodeLabels` on the
DPUSet propagates the changes to existing child `DPU` objects (`spec.cluster.nodeLabels`), and the DPU controller
applies them to the node as soon as the DPU has joined the cluster and its node is Ready. A change to `nodeLabels` does
not trigger the node effect (unless a legacy child `DPU` still uses the deprecated `applyOnLabelChange: true` without
disruptive fields). Labels that should trigger the node effect are set in `nodeEffect.nodeLabels` instead (see
[Additional Node Effect Configuration](#additional-node-effect-configuration)). The system automatically adds the
following labels in addition to any custom labels you specify:
- `provisioning.dpu.nvidia.com/host` - The hostname of the host machine
- `operator.dpu.nvidia.com/dpf-version` - The DPF version used

Example usage with custom labels:

```yaml
spec:
  dpuTemplate:
    spec:
      cluster:
        nodeLabels:
          environment: production
          workload-type: ai-training
          rack-id: "rack-42"
```

## DPU Selection

The DPUSet provides two complementary mechanisms for selecting which DPUs should be managed: `dpuNodeSelector` and
`dpuDeviceSelector`.

### dpuNodeSelector

The `dpuNodeSelector` field is used to select DPUNodes based on their labels. It uses the 
standard Kubernetes LabelSelector format, which supports both `matchLabels` and `matchExpressions`.

For example, to select nodes with a specific label:

```yaml
spec:
  dpuNodeSelector:
    matchLabels:
      feature.node.kubernetes.io/dpu-enabled: "true"
```

Or using match expressions for more complex selection:

```yaml
spec:
  dpuNodeSelector:
    matchExpressions:
      - key: environment
        operator: In
        values:
          - production
          - staging
```

### dpuDeviceSelector

The `dpuDeviceSelector` field is used to further filter DPUDevices based on their labels. This is applied after the
`dpuNodeSelector` and allows you to select specific DPUDevices on the selected DPUNodes.

The `dpuDeviceSelector` uses the standard Kubernetes LabelSelector format, which supports both `matchLabels` and
`matchExpressions`.

For example, to select only specific DPU devices by PCI address. The value must match the
`provisioning.dpu.nvidia.com/dpudevice-pciAddress` label on DPUDevice, which is set from the device's
`status.pciAddress` in hyphen form (`0000-00-00`, e.g. `0000-2b-00`):

```yaml
spec:
  dpuNodeSelector:
    matchLabels:
      feature.node.kubernetes.io/dpu-enabled: "true"
  dpuDeviceSelector:
    matchLabels:
      provisioning.dpu.nvidia.com/dpudevice-pciAddress: "0000-2b-00"
```

Or using match expressions for more complex selection:

```yaml
spec:
  dpuNodeSelector:
    matchExpressions:
    - key: feature.node.kubernetes.io/dpu-enabled
      operator: Exists
  dpuDeviceSelector:
    matchExpressions:
    - key: provisioning.dpu.nvidia.com/dpudevice-num-of-pfs
      operator: In
      values:
        - "2"
        - "4"
```

In Host Trusted model, the automatically created DPUDevice objects have the following labels:

- `provisioning.dpu.nvidia.com/dpudevice-num-of-pfs`: The number of PFs on the DPU device
- `provisioning.dpu.nvidia.com/dpudevice-pciAddress`: The PCI address of the DPU device (value from `status.pciAddress`, hyphen form `0000-00-00` e.g. `0000-2b-00`)
- `provisioning.dpu.nvidia.com/dpudevice-pf0-name`: The name of PF0 on the DPU device
- `provisioning.dpu.nvidia.com/dpunode-name`: The name of the DPUNode the DPU is part of

### Selection Flow

## Host Power-Cycle in DPU Provisioning

If the version of running BFB is lower than 2.7 before DPU provisioning, the BlueField firmware upgrades and mlxconfig
parameter changes require a host power-cycle. Once the version of BFB is updated to be greater than or equal to 2.7 a
regular reboot would be enough.

For enabling this, the DPUSet provides one annotations in dpuTemplate:
`provisioning.dpu.nvidia.com/host-power-cycle-required` - trigger the host power-cycle (cold boot) instead of warm reboot
after DPU provisioning, notice that after the power cycle command is done the annotation would be removed from the DPU
and DPUSet objects.

> **Scope:** this annotation only takes effect when `nodeRebootMethod=hostAgent`
> (Trusted Host). On `external` and `script` paths the cluster admin controls
> reboot semantics directly; the annotation has no built-in consumer and is
> not propagated into `DPUNode.status.rebootMethod` or `DPUNODE_REBOOT_METHOD`.

Following is an example to enable host power-cycle:

```yaml
---
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUSet
metadata:
  name: dpuset
  namespace: dpf-operator-system
spec:
  dpuNodeSelector:
    matchLabels:
      feature.node.kubernetes.io/dpu-enabled: "true"
  strategy:
    type: RollingUpdate
  dpuTemplate:
    annotations:
      provisioning.dpu.nvidia.com/host-power-cycle-required: "true"
    spec:
      dpuFlavor: passthrough
      bfb:
        name: bf-bundle-new
      nodeEffect:
        taint:
          key: "dpu"
          value: "provisioning"
          effect: NoSchedule
```

## Force Firmware Update

During BF4 provisioning in Zero Trust mode, DPF normally compares the installed
firmware versions with the PLDM bundle configured by the `BlueFieldSoftware` and
skips the update when they match. To submit the bundle without that comparison
and set the Redfish `ForceUpdate` option, add the
`provisioning.dpu.nvidia.com/force-fw-update` annotation to the DPU template:

```yaml
spec:
  dpuTemplate:
    annotations:
      provisioning.dpu.nvidia.com/force-fw-update: "true"
```

This option allows intentional firmware downgrades that would otherwise be
rejected by the ERoT comparison-stamp check. Because it bypasses the version
comparison, it can also reflash matching firmware and add an update and reboot
to provisioning.

The annotation is copied to a DPU when that DPU is created. Adding it to a
`DPUSet` after DPUs already exist does not update those DPU objects or trigger
reprovisioning. When using a `DPUDeployment`, set the same key under
`spec.dpus.dpuSets[].dpuAnnotations`; the DPUDeployment controller propagates it
to the generated DPUSet. The annotation is consumed only by the BF4 Redfish
firmware update path.

## Secure Boot

The DPUSet template supports an optional `secureBoot` field that controls whether UEFI Secure Boot should be enabled
on the DPUs. When set, DPF detects the current hardware state and configures it to match the desired value during
provisioning.

```yaml
spec:
  dpuTemplate:
    spec:
      secureBoot: true
```

### Behavior by provisioning mode

**Zero Trust (Redfish):** If the current hardware state does not match `secureBoot`, the controller stages the
configuration via the BMC and performs the required ARM force restarts.

**Trusted Host (Host Agent):** The host agent can detect the current Secure Boot state but **cannot configure** it.
If there is a mismatch between the desired and actual state, the DPU transitions to **Error**.
Secure Boot must be configured manually (e.g. via the DPU's UEFI menu) before provisioning.
See [Arm OS Secure Boot (Configured from UEFI)](https://networking-docs.nvidia.com/bsp/4.15.0/arm-os-secure-boot-configured-from-uefi) for details.

### Changing Secure Boot on an existing DPUSet

The `secureBoot` field on a `DPU` object is **immutable**. Changing `secureBoot` in the
DPUSet template triggers a **disruptive update**: existing DPUs are deleted and recreated with the new value, following
the DPUSet's update strategy (e.g. `RollingUpdate`).

## DPUFlavorTemplate

The DPUSet template accepts either a static `dpuFlavor` (all DPUs share one flavor) or a `dpuFlavorTemplate` that is
rendered **per DPU** against each `DPUDevice.spec.values` into a generated `DPUFlavor`. The two fields are mutually
exclusive; setting both is rejected by admission.

```yaml
spec:
  dpuTemplate:
    spec:
      dpuFlavorTemplate: per-device-label
```

For each DPU, the DPUSet controller renders the template against the target `DPUDevice.spec.values` and creates a
generated `DPUFlavor` named identically to the DPU. See [DPUFlavorTemplate](dpuflavortemplate.md) for the CRD reference
and [DPUFlavorTemplate: Per-DPU Flavor Rendering](../../advanced-configuration/dpuflavortemplate-per-dpu-config.md) for
the operational walkthrough (populating `DPUDevice.spec.values`, observing the generated flavor, diagnosing render
failures).

## IPMI Command Annotation for Kubernetes Worker Node

The provisioning controller will issue a `ipmi` command to the host to do host power-cycle(cold boot) or warm reboot
after DPU provisioning. The default host power-cycle command is `ipmitool chassis power cycle` and warm reboot command
is `ipmitool chassis power reset`

For some kinds of servers that uses `ipmitool chassis power reset` command for host cold power-cycle instead of
`ipmitool chassis power cycle`. DPF supports changing the host power-cycle/warm reboot command by setting the following
annotation on such kind of worker nodes:

```yaml
provisioning.dpu.nvidia.com/powercycle-command: reset
```

## Node Effect

Node effect specifies how changes to the DPU should affect the Kubernetes Node the DPU belongs to. Only the following
options can be specified:

* noEffect (bool) - no effect on the node at all
* customLabel (object) - adds the label provided to the Kubernetes Node and DPUNode, ONLY relevant to Kubernetes environment,
    when there is a match of DPUNode and Kubernetes Node
* taint (object) - marks the node as tainted, ONLY relevant to Kubernetes environment, when there is a match of DPUNode
    and Kubernetes Node
* drain (bool)(default) - drains the node and waits till the draining is finished, ONLY relevant to Kubernetes environment,
    when there is a match of DPUNode and Kubernetes Node - this is the default behaviour in a Kubernetes environment
* customAction (string) - name of a ConfigMap which contains a Pod definition - in YAML - to run which will apply the node
    effect. The Pod is expected to exit when node effect is done, if the Pod terminates with error then DPU would move
    to Error phase. First, create a ConfigMap with the pod definition:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: custom-node-effect
  namespace: dpf-operator-system
data:
  pod.yaml: |
    apiVersion: v1
    kind: Pod
    metadata:
      name: custom-node-effect-pod
      namespace: dpf-operator-system
    spec:
      containers:
      - name: node-effect
        image: ubuntu:20.04
        command: ["/bin/bash"]
        args:
        - -c
        - |
          # Example custom node effect script
          echo "Applying custom node effect..."
          # Add your custom logic here
          # For example: network configuration, system checks, reboot.
          sleep 10  # Simulating some work
          exit 0    # Exit successfully when done
      restartPolicy: Never
```

Then, create the DPUSet that uses this custom action

```yaml
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUSet
metadata:
  name: dpuset-custom-effect
  namespace: dpf-operator-system
spec:
  dpuNodeSelector:
    matchLabels:
      feature.node.kubernetes.io/dpu-enabled: "true"
  strategy:
    type: RollingUpdate
  dpuTemplate:
    spec:
      dpuFlavor: passthrough
      bfb:
        name: bf-bundle-new
      nodeEffect:
        customAction: custom-node-effect
```

* hold (bool) - sets the `wait-for-external-nodeeffect` annotation to `"true"` on the DPUNodeMaintenance object and waits
    for an external system to set it to `"false"`. Removing the annotation causes it to be recreated with value `"true"`.
    The annotation is set on every DPU that reaches the node effect, and a DPU waiting for the release does not count against
    `maxUnavailableDPUNodes` for node effects. This does not cover a DPUSet rolling update, which still counts a waiting DPU
    because it is not Ready. Once the annotation is `"false"`, the DPU proceeds only when `maxUnavailableDPUNodes` has room;
    otherwise it stays in the node effect phase until another DPU node finishes.

### Additional Node Effect Configuration

The following additional fields can be configured within the `nodeEffect` section:

* **force** (bool) - when set to `true`, the node effect is applied immediately, bypassing `dpfOperatorConfig.spec.provisioningController.multiDPUOperationsSyncWaitTime` and `dpfOperatorConfig.spec.provisioningController.maxUnavailableDPUNodes` settings. Default: `false`.

* **nodeLabels** (map of strings) - labels applied to the DPU cluster node that trigger the node effect when they change. When a DPU is Ready and one of these labels changes, the node effect (drain, taint, etc.) runs first, and the new value is applied to the node afterwards. Use this for labels that should drain the node. A key must not be set in both `spec.cluster.nodeLabels` and `nodeEffect.nodeLabels`. Default: empty.

* **nodeAnnotations** (map of strings) - the annotation counterpart of `nodeLabels`, with the same behaviour. A key must not be set in both `spec.cluster.nodeAnnotations` and `nodeEffect.nodeAnnotations`. Default: empty.

* **applyOnLabelChange** (bool) - deprecated, and will be removed with v31.0.0. It is only honored when neither `nodeEffect.nodeLabels` nor `nodeEffect.nodeAnnotations` is set: then a change to `spec.cluster.nodeLabels` or `spec.cluster.nodeAnnotations` triggers the node effect. Otherwise it is ignored. Move the labels that should trigger the node effect to `nodeEffect.nodeLabels`, and the annotations to `nodeEffect.nodeAnnotations`. Default: `false`.

Example configuration:

```yaml
spec:
  dpuTemplate:
    spec:
      cluster:
        nodeLabels:
          workload-type: ai-training
      nodeEffect:
        drain: true
        nodeLabels:
          environment: staging
          tier: standard
```

With this configuration, changing `environment: staging` to `environment: production` on a Ready DPU runs the drain node effect before the new value is applied to the node. Changing `workload-type` in `cluster.nodeLabels` is applied immediately and does not drain the node.

* **nodeMaintenanceAdditionalRequestors** (array of strings) - additional requestors to be added to the NVIDIA NodeMaintenance CR when Drain is selected. This field is automatically managed by the DPUDeployment controller for coordinating upgrades of DPUServices and DPUServiceChains. Advanced users can also set this manually in standalone DPUSets to coordinate maintenance with external systems.

Example for advanced manual coordination:

```yaml
spec:
  dpuTemplate:
    spec:
      nodeEffect:
        drain: true
        nodeMaintenanceAdditionalRequestors:
          - "custom-coordination-service"
          - "external-maintenance-system"
```
