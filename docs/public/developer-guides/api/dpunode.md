---
title: "DPUNode"
---

[[_TOC_]]

The DPUNode is a Kubernetes CRD that represents a physical host node containing one or more DPU (Data Processing Unit) devices in the DOCA Platform Framework (DPF). It provides node-level management capabilities for DPU provisioning, reboot control, and integration with Kubernetes clusters.

## Overview

The DPUNode resource serves as a bridge between physical host nodes and DPU devices, enabling centralized management of DPU provisioning and host operations. It defines how DPUs should be provisioned on a specific node and how the host should be managed during DPU operations.

## Key Features

* **Node-Level Management**: Manages DPU operations at the host node level
* **Reboot Control**: Configurable host reboot methods (`hostAgent` [default], `external`, `script`; `gNOI` is deprecated)
* **DPU Association**: Links multiple DPU devices to a single node
* **Kubernetes Integration**: Optional integration with Kubernetes Node objects

## DPUNode Specification

### DPUNodeSpec

The `spec` section defines the desired configuration for the DPU node:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `nodeRebootMethod` | NodeRebootMethod | No | Method for rebooting the host (default: `hostAgent`) |
| `nodeDMSAddress` | DMSAddress | No | Deprecated. Retained for API compatibility, but no longer used |
| `dpus` | []DPURef | No | List of DPU devices attached to this node |

### NodeRebootMethod

Defines how the host should be rebooted during DPU operations. Exactly one of the fields below must be set; the API server defaults `nodeRebootMethod` to `{hostAgent: {}}` when omitted.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `hostAgent` | HostAgent | No | (default) Use the on-host DPF agent to reboot the host |
| `external` | External | No | Reboot via external means (not controlled by DPU controller) |
| `script` | Script | No | Reboot by executing a custom script |
| `gNOI` | GNOI | No | Deprecated. Still honored for compatibility and uses the host-agent reboot flow; use `hostAgent` instead |

### DMSAddress

Deprecated configuration for Device Management Service communication. This type is retained for API compatibility through the deprecated `nodeDMSAddress` field, but is no longer used.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `ip` | string | Yes | IP address in IPv4 format |
| `port` | uint16 | Yes | Port number (minimum: 1) |

### DPURef

Reference to a DPU device:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | Yes | Name of the DPU device |

### DPUNodeStatus

The `status` section contains the observed state of the DPU node:

| Field | Type | Description |
|-------|------|-------------|
| `conditions` | array | Array of condition objects describing node state |
| `dpuInstallInterface` | string | Interface used for DPU installation (`hostAgent`, `redfish`, or legacy `gNOI`) |
| `kubeNodeRef` | string | Name of the Kubernetes Node object (immutable) |
| `rebootInProgress` | bool | Indicates if the node is currently rebooting |
| `rebootMethod` | string | Host-level reboot method aggregated from child DPUs in `DPURebooting` phase (see [Aggregated reboot method](#aggregated-reboot-method)) |

### Aggregated reboot method

`status.rebootMethod` tells the cluster admin -- or the automation acting on
their behalf -- which host operation DPF needs before the DPUs can finish
provisioning. The operations DPF may ask for are:

| `status.rebootMethod` | Required operation |
|-----------------------|--------------------|
| `PowerCycle` | Bring the **host OS, the DPU BMC and the DPU OS** down, wait until they are all down, then bring them back up. |
| `SystemLevelReset` | Bring the **host OS** down, wait, then bring it back up. |

Performing a `PowerCycle` when `SystemLevelReset` was requested is safe, only
more disruptive. The opposite is not.
Any other value that may appear in this field should be mapped into the `SystemLevelReset` operation.

On BlueField-4 DPUs with Astra enabled (`astraEnabled` on the DPUSet or
DPUDeployment), DPF requests `PowerCycle` and never `SystemLevelReset`,
because a system-level reset is not supported on them.

On a multi-DPU host the field carries the most disruptive operation requested by
any child DPU in `DPURebooting`, so `PowerCycle` wins. The value is kept after
the reboot completes and is cleared only once the DPUNode has no DPUs left.

#### When DPF requests a host reboot

DPF can request a host reboot whenever a DPU is provisioned, re-provisioned or
[reconfigured in place](../../advanced-configuration/inplace-reconfig.md), after
the DPU agent has applied the `nvconfig` of the DPUFlavor. Whether a reboot is
needed is determined on the DPU each time, so a request can also come when the
DPUFlavor did not change.

What to expect:

* Perform the requested operation each time it is requested. The DPU stays in
  the `Rebooting` phase and does not continue provisioning until the host has
  been rebooted.
* Firmware versions that are known to make DPF request an additional host reboot
  are listed in the [release notes](../../release-notes/README.md) under Known
  Issues and Limitations.

#### Host reboot on a multi-DPU host

A host reboot restarts every DPU on the host, so DPF coordinates it across the
DPUs of the DPUNode. This applies to every node reboot method: `hostAgent` in
Trusted Host mode, and `external` and `script` in Zero Trust mode. DPF does not
reboot the host, and with `external` does not request the reboot, while another
DPU on the host is in one of the following phases:

* `NodeEffect`
* `InitializeInterface`
* `ConfigFWParameters`
* `PrepareBFB`
* `OSInstalling`
* `DPUConfig`
* `HostNetworkConfiguration`

The DPUs that are in `Rebooting` wait until no DPU on the host is in these
phases, then a single host reboot serves all of them. These phases only hold the
start of a host reboot: a reboot that was already requested is recorded as
completed even if another DPU entered one of them in the meantime.

A DPU in `NodeEffect` holds the reboot because its node effect may not be
applied yet: rebooting the host would disrupt the workloads that the node effect
protects, for example before the node is drained or before an external system
releases a `hold` node effect. There is no timeout. As long as a DPU stays in
`NodeEffect`, the other DPUs on the host stay in `Rebooting`. If a DPU stays in
`NodeEffect` for long, check why its node effect is not applied, for example a
drain that cannot complete, or a `hold` node effect that was not released. A DPU
with a `hold` node effect that is held during a DPF upgrade needs special
handling, see [DPUs and the Upgrade](../../operational-readiness/upgrades/README.md#dpus-and-the-upgrade).

## Conditions

The DPUNode resource uses several condition types to track its state:

* **Ready**: The DPU node is ready for operations
* **InvalidDPUDetails**: The DPU details provided are invalid
* **DPUNodeRebootInProgress**: The DPUNode is in the process of rebooting
* **DPUUpdateInProgress**: The DPU is being updated
* **NeedHostAgentUpgrade**: The host agent needs to be upgraded
* **OOBBridgeConfigured**: The out-of-band bridge (br-dpu) is configured
* **RshimAvailable**: The rshim interface is available
* **DPUNodeNodeEffectInProgress**: A node effect is being applied on the node

## Example Usage

### Basic DPUNode with hostAgent Reboot (default)

```yaml
---
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUNode
metadata:
  name: dpu-node-001
  namespace: dpf-operator-system
spec:
  nodeRebootMethod:
    hostAgent: {}
  dpus:
  - name: dpu-device-001
  - name: dpu-device-002
```

> `nodeRebootMethod` may be omitted; the API server defaults it to `{hostAgent: {}}`.

### DPUNode with External Reboot

```yaml
---
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUNode
metadata:
  name: dpu-node-002
  namespace: dpf-operator-system
spec:
  nodeRebootMethod:
    external: {}
  dpus:
  - name: dpu-device-003
```

### DPUNode with Custom Script Reboot

```yaml
---
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUNode
metadata:
  name: dpu-node-003
  namespace: dpf-operator-system
spec:
  nodeRebootMethod:
    script:
      name: custom-reboot-script
  dpus:
  - name: dpu-device-004
```

### Custom Reboot Script ConfigMap

The `pod-template` key must contain a Kubernetes `PodTemplateSpec` in YAML or JSON format.
Do **not** include `apiVersion` or `kind` -- the controller wraps the template inside a Job automatically.
The controller injects the `DPUNODE_NAME` environment variable, a `dpf-pod-info` downward-API volume,
and a control-plane toleration (`node-role.kubernetes.io/control-plane:NoSchedule`).
The Job is created with `backoffLimit: 0` and `restartPolicy: Never`, which the controller sets
whatever the template asks for: the script power cycles the host, so every retried pod is another
power cycle. A failed pod therefore fails the Job, and the Job is kept until the next reboot cycle
so that its logs remain available.
Deleting a DPUNode while its reboot Job is still running leaves that Job behind on purpose, because
killing the pod between power-off and power-on can leave the host off. Nothing collects it once the
DPUNode is gone, so delete `<dpunode-name>-script-job` by hand after the host comes back.
If the Job fails, see [Script reboot job failures and recovery](#script-reboot-job-failures-and-recovery).

#### Reboot context exposed to the script (v26.4)

Starting with DPF v26.4, the controller also propagates the aggregated reboot
intent reported by the DPU agent(s) into every container and init container of
the script pod, and stamps it as pod-template annotations. Custom reboot scripts
can use this signal to choose the right host action without having to read the DPU API directly.

| Surface | Name | Meaning |
|---------|------|---------|
| Env var | `DPUNODE_NAME` | Name of the `DPUNode` the Job is reconciling. |
| Env var | `DPUNODE_REBOOT_METHOD` | Host operation required for this DPUNode in the current reconcile, with the meaning described in [Aggregated reboot method](#aggregated-reboot-method). Mirrored on the DPUNode itself as `status.rebootMethod`. Treat any value other than `PowerCycle` as `SystemLevelReset`. |
| Env var | `DPUNODE_REBOOT_METHODS_PER_DPU` | Comma-separated `<dpu-name>=<method>` mapping for every DPU in phase `Rebooting`, **sorted by DPU name** for stability. DPUs that have not reported a method appear as `<dpu-name>=Unknown` (this mapping is informational and is *not* defaulted, so scripts can still tell which DPUs have not reported). Empty when no DPU is in `Rebooting` phase yet. |
| Env var | `DPUNODE_DPU_PHASES` | Comma-separated `<dpu-name>=<phase>` mapping for **every** DPU of the DPUNode, in any phase (for example `Ready`, `Rebooting`, `OS Installing`), **sorted by DPU name**. A DPU listed in `spec.dpus` that has not reported a phase yet, or has no `DPU` object, appears as `<dpu-name>=Unknown`. Treat `Unknown` as a DPU that may still be running. See [DPUs that are not rebooting](#dpus-that-are-not-rebooting). |
| Annotation | `provisioning.dpu.nvidia.com/reboot-method-aggregated` | Same value as `DPUNODE_REBOOT_METHOD`. Surfaced inside the pod through the existing `dpf-pod-info` downward-API mount at `/etc/dpf-pod-info/annotations`. |
| Annotation | `provisioning.dpu.nvidia.com/reboot-methods-per-dpu` | Same value as `DPUNODE_REBOOT_METHODS_PER_DPU`. |
| Annotation | `provisioning.dpu.nvidia.com/dpu-phases` | Same value as `DPUNODE_DPU_PHASES`. |

The DPUNode controller is the source of truth for these annotations and for the
`DPUNODE_REBOOT_METHOD`, `DPUNODE_REBOOT_METHODS_PER_DPU` and `DPUNODE_DPU_PHASES`
env vars, and overwrites any user-provided value for them in the pod template.

`DPUNODE_REBOOT_METHOD` is never empty and never `Unknown`. When no DPU has
reported yet, it is set to `SystemLevelReset` -- the safe middle ground that
brings the host OS down without escalating to a full `PowerCycle`.

`DPUNODE_REBOOT_METHOD` and `DPUNODE_REBOOT_METHODS_PER_DPU` reflect the
**data-plane recommendation** from the DPU agent. The
`provisioning.dpu.nvidia.com/host-power-cycle-required` annotation is a Trusted
Host (host agent) execution-time escalation and is **not** propagated into
either of these surfaces. Scripts that need to honor the annotation must read
it directly from the `DPU` resource themselves.

#### DPUs that are not rebooting

A host reboot affects every DPU in the host, not only the DPUs that requested
it. On a DPUNode with more than one DPU, a sibling DPU can be `Ready` and
running workloads when another DPU reaches `Rebooting`. The DPUNode controller
does not hold the reboot for a `Ready` sibling, and does not shut its Arm down
before the host reboot. A `PowerCycle` therefore cuts the power to that sibling
while it is running.

**The script owner decides what to do with sibling DPUs.** Use
`DPUNODE_DPU_PHASES` to find the DPUs that are not in `Rebooting` phase, and
before running a disruptive operation such as `PowerCycle`, either:

* drain or gracefully shut down the workloads and the DPU OS on those siblings
  (for example through the DPU BMC), or
* exit with a failure to refuse the reboot. The controller then marks the
  rebooting DPUs as failed; see
  [Script reboot job failures and recovery](#script-reboot-job-failures-and-recovery).

`DPUNODE_DPU_PHASES` is a snapshot taken when the Job is created. Phase names
can contain spaces (for example `OS Installing`), so split the value on commas
only.

```yaml
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: custom-reboot-script
  namespace: dpf-operator-system
data:
  pod-template: |
    spec:
      containers:
      - name: reboot-container
        image: ubuntu:20.04
        command: ["/bin/bash"]
        args:
        - -c
        - |
          echo "Performing custom reboot procedure for DPUNode $DPUNODE_NAME..."
          echo "Aggregated reboot method: $DPUNODE_REBOOT_METHOD"
          echo "Per-DPU methods: $DPUNODE_REBOOT_METHODS_PER_DPU"
          echo "All DPU phases: $DPUNODE_DPU_PHASES"
          case "$DPUNODE_REBOOT_METHOD" in
            PowerCycle)
              # Siblings that are not rebooting lose power too: shut them
              # down gracefully first, or exit 1 to refuse the reboot.
              IFS=',' read -ra entries <<< "$DPUNODE_DPU_PHASES"
              for entry in "${entries[@]}"; do
                if [ "${entry#*=}" != "Rebooting" ]; then
                  echo "DPU ${entry%%=*} is in phase ${entry#*=} and will be power cycled"
                fi
              done
              # Bring the host OS, DPU BMC and DPU OS down, wait, then power
              # the server back up (for example via the host BMC).
              ;;
            SystemLevelReset)
              # Bring the host OS down, wait, then bring it back up.
              ;;
            *)
              # Safe fallback for any other value: handle it as SystemLevelReset.
              ;;
          esac
          sleep 10
          exit 0
      restartPolicy: Never
```

## Reboot Methods

### hostAgent (Default)
Uses the on-host DPF agent to reboot the host. This is the default and recommended method for most deployments.

**Advantages:**
* No DMS dependency or out-of-band channel
* Driven by the same agent that already runs on the host
* Sets `Status.RebootMethod` (it does not set `DPUNodeRebootInProgress`; the DPU controller drives the reboot)

**Requirements:**
* Host agent installed and running on the node

### External
Reboots the host via external means not controlled by the DPU controller. This method requires manual intervention or external automation.
Read `status.rebootMethod` to learn which host operation is expected -- see [Aggregated reboot method](#aggregated-reboot-method).

**Use Cases:**
* Custom power management systems
* IPMI-based reboots
* Cloud provider APIs

**Requirements:**
* External reboot mechanism must be available
* Manual intervention may be required

### Script
Executes a custom script to reboot the host. The script is defined in a ConfigMap and executed as a Kubernetes Job.

**Use Cases:**
* Custom reboot procedures
* Integration with existing automation
* Complex reboot workflows

**Requirements:**
* ConfigMap with pod template
* Script must exit successfully
* Proper RBAC permissions

### gNOI (Deprecated)
Retained for API compatibility. This method uses the host-agent reboot flow. Use `hostAgent` for new deployments.

## Integration with Kubernetes

### Node Association
DPUNode can optionally be associated with a Kubernetes Node object:

```yaml
status:
  kubeNodeRef: "worker-node-001"
```

This association enables:
* Node-level operations (draining, tainting)
* Integration with Kubernetes scheduling
* Resource management alignment

### Annotations
For external reboot, the controller adds the following annotation when the host must be rebooted manually:

```yaml
metadata:
  annotations:
    provisioning.dpu.nvidia.com/dpunode-external-reboot-required: "true"
```

Perform the operation reported in `status.rebootMethod` (see
[Aggregated reboot method](#aggregated-reboot-method)) and remove the annotation
only after the host is back up.

## Lifecycle Management

### Creation
DPUNode resources are typically created:
* **Manually**: By administrators for known nodes
* **Automatically**: Via discovery processes
* **Via host agent/node manager**: In host-trusted deployments

### Updates
Some DPUNode fields can be updated, but updates during active provisioning are restricted:
* `kubeNodeRef` is immutable once set
* `dpus` list can be modified to add/remove devices
* `nodeRebootMethod` should not be changed while associated DPUs are actively provisioning

### Deletion
DPUNode resources are protected by a finalizer (`provisioning.dpu.nvidia.com/dpunode-protection`) to prevent deletion while DPUs are in use.

## Monitoring and Troubleshooting

### Checking Node Status

```bash
# Get all DPUNode resources
kubectl get dpunodes -n dpf-operator-system

# Get detailed information about a specific node
kubectl describe dpunode dpu-node-001 -n dpf-operator-system

# Check node conditions
kubectl get dpunode dpu-node-001 -n dpf-operator-system -o jsonpath='{.status.conditions}'
```

### Common Issues

* **Invalid DMS Address**: Verify IP and port configuration
* **DPU Not Found**: Ensure referenced DPUDevice resources exist
* **Reboot Failures**: Check reboot method configuration and permissions
* **Script Execution Errors**: Verify ConfigMap and script syntax. See [Script reboot job failures and recovery](#script-reboot-job-failures-and-recovery) below.

### Script reboot job failures and recovery

The controller creates one Job per DPUNode in the **same namespace as the DPUNode**. The Job name is
`<dpunode-name>-script-job` (for example, DPUNode `dpu-node-003` uses Job `dpu-node-003-script-job`).

The Job runs with `backoffLimit: 0`, so the first failed pod fails the Job terminally.

**Observed behavior on failure**

* Affected DPUs stay in phase **`DPURebooting`** until the host reboot completes successfully and the
  **`Rebooted`** status condition becomes **`True`**.
* After a terminal Job failure, the **`Rebooted`** condition is set to **`False`** with reason **`RebootScriptFailed`**
  and a message that includes pod or Job failure details (for example, `BackoffLimitExceeded`).

**Recovery**

1. Inspect the Job and pods: `kubectl describe job <dpunode-name>-script-job -n <namespace>` and
   `kubectl logs job/<dpunode-name>-script-job -n <namespace>` (or the pod name shown in the Job events).
2. Fix the ConfigMap pod template or cluster permissions as needed.
3. Delete the failed Job. The controller recreates it on the next reconcile:

```bash
kubectl delete job <dpunode-name>-script-job -n <namespace>
```

### Status Monitoring

```bash
# Check if node is ready
kubectl get dpunode dpu-node-001 -n dpf-operator-system -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}'

# Check reboot status
kubectl get dpunode dpu-node-001 -n dpf-operator-system -o jsonpath='{.status.rebootInProgress}'

# Check install interface
kubectl get dpunode dpu-node-001 -n dpf-operator-system -o jsonpath='{.status.dpuInstallInterface}'
```

## Related Resources

* [DPUDevice](dpudevice.md) - Individual DPU device management
* [DPU](dpudeployment.md) - DPU provisioning and deployment
* [DPUSet](dpuset.md) - Bulk DPU and node management
* [DPUDiscovery](dpudiscovery.md) - Automatic DPU discovery
