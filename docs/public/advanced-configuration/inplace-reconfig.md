---
title: "In-Place Reconfiguration on DPUFlavor Change"
---

[[_TOC_]]

By default, changing an already-provisioned DPU means deleting and recreating it: a full reprovisioning cycle with an OS reinstall. In-place reconfiguration lets an already-provisioned DPU pick up **config-only** [DPUFlavor](../developer-guides/api/dpuflavor.md) changes on the **same DPU object**, without deletion and without re-running the OS install.

A flavor edit by itself never triggers anything. Reconfiguration starts only when you explicitly annotate the DPUSet, and the DPUSet controller then walks every eligible DPU through a bounded rollout.

**In-place DPU agent upgrades support only the default Ubuntu DPU OS. Red Hat, including Red Hat Enterprise Linux CoreOS (RHCOS), is unsupported.** If a selected DPU reports a different agent version, the upgrade Pod stops the service and runs `dpkg` without checking the OS. On an unsupported DPU, this can leave the agent stopped.

# What can be changed in place

All DPUFlavor spec fields are mutable **except** the install-time and quota fields below. Admission rejects any update that changes one of these fields, including a mixed update that also changes mutable fields; the whole update is rejected:

| Immutable field | Notes |
|---|---|
| `dpuResources`, `systemReservedResources` | Quota / resource sizing |
| `bfcfgParameters` | Boot configuration, applied at install time |
| `hostNetworkInterfaceConfigs` | Host networking layout |
| `scalableFunctions` | SR-IOV scalable functions |
| `configFiles` of type `cloud-init` (the default) | Written during OS install |
| `dpuMode` | Deprecated |

Everything else — `nvconfig`, `grub` kernel parameters, `sysctl`, `systemdServices`, `packages`, `containerdConfig`, `ovs`, `serviceReadiness`, agent-applied `configFiles`, and `ewNicConfigurations` — is mutable and can be applied in place. Create-time validators (for example the `configFiles` XOR rule and `nvconfig` key uniqueness) still run on updates.

# What happens during a round

**1.** You edit the DPUFlavor (or, in template mode, the DPUFlavorTemplate or a `DPUDevice`'s `spec.values`). Nothing starts reconfiguring yet; affected DPUs stay `Ready` and are marked with `status.outdated.reason=OutdatedDPUFlavorConfig` once their `DPUFlavor` spec generation differs from `status.agentStatus.appliedFlavorGeneration`.

**2.** You annotate the DPUSet with `provisioning.dpu.nvidia.com/inplace-reconfig=true`. This starts a **round** targeting only the DPUs marked `OutdatedDPUFlavorConfig` (up-to-date DPUs stay `Ready`). Use `provisioning.dpu.nvidia.com/inplace-reconfig=force` instead to force reconfiguration of all eligible non-disruptive DPUs (for example after a ConfigMap-only change that does not bump `DPUFlavor.metadata.generation`).

**3.** Selected DPUs go through `Ready → Node Effect → Upgrade → DPU Config → (Host Network Configuration on host-trusted) → DPU Cluster Config → Service Readiness → Node Effect Removal → Ready`, at most `maxUnavailableDPUNodes` at a time. The install phases (`Initialize Interface`, `Config FW Parameters`, `Prepare BFB`, `OS Installing`) are skipped.

**4.** In the `Upgrade` phase, a DPU whose `status.agentStatus.version` already matches the DPF version proceeds directly to `DPU Config`. Otherwise, the provisioning controller validates the `DPUFlavor` against the target release, renders the agent startup flags, and creates an upgrade Pod (`<dpu-name>-upgrade`) on the DPU node.

The Pod runs `/dpu-agent-upgrader` from the target release's `dpf-system` image. The controller leaves resource requests and limits unset. The Pod stops `dpu-agent.service` and installs the bundled DEB with the DPU's `dpkg`. The package supplies the binary, systemd unit, and `/etc/dpf-version`. The Pod writes the startup flags to `/opt/dpf/dpuagent.conf` and creates `/run/dpu-agent/reconfig` to trigger in-place reconfiguration on the next start. It then enables and starts the service.

As soon as the running agent reports the target version in `status.agentStatus.version`, the controller deletes the Pod and moves the DPU to `DPU Config`. Pod completion alone does not advance the DPU.

**5.** The DPU agent applies the new values on the DPU itself. The DPU object keeps its original `metadata.uid`.

**6.** When every member has completed the round, the DPUSet controller removes the annotation and sets `status.dpuReconfig.active=false`.

Some changes require a reset to take effect, and the round then includes a `Rebooting` leg on the same DPU object:

* An `nvconfig` change that requires a reset goes through `DPU Config → Rebooting → DPU Config` (host power cycle or system-level reset, depending on the platform). See [DPUNode: When DPF requests a host reboot](../developer-guides/api/dpunode.md#when-dpf-requests-a-host-reboot) for the host operation each value requires.
* A `grub` kernel command-line change triggers a DPU OS warm reboot.
* On host-trusted clusters, when the host PF NVConfig (`spec.hostNetworkInterfaceConfigs[].nvconfig`) requires a host power cycle, the in-place round goes through `Host Network Configuration → Rebooting → Host Network Configuration`. `hostNetworkInterfaceConfigs` is immutable on update, so the round only re-verifies the settings already in the DPUFlavor; changing them requires a new DPUFlavor and reprovisioning. Use `nodeEffect: drain` so the host is drained before the power cycle. Any other `nodeEffect` (`noEffect`, `customLabel`, `taint`, `customAction`, `hold`) makes the DPU fail to `Error` instead of power-cycling an active host.

DPUs still running an old DPU agent (one that does not report `status.agentStatus.version`, for example one provisioned by an older DPF release) are skipped by in-place rounds and stay `Ready`. Reprovision them once to opt in.

## Triggering does not require every DPU to be Ready

You can annotate at any time. What each DPU does depends on its state when the round starts:

* A DPU that is `Ready` when the round starts runs the full in-place path above. This is the common case.
* A DPU still in its **first install** is never jumped. Neither case below re-enters `DPU Config` for the round, because the ongoing install already fetches the latest flavor:
  * A DPU already past `DPU Config` (`Host Network Configuration`, `DPU Cluster Config`, `Service Readiness`, `Node Effect Removal` or `Node Effect`) joins the round without consuming a `maxUnavailableDPUNodes` slot, and completes it by reaching `Ready`.
  * A DPU still in `DPU Config` or an earlier phase is stamped `completedRound` on its first `Ready`.
* A DPU created after the round started is not a member of that round at all; it is stamped `completedRound` on its first `Ready`.

# Usage

## Static DPUFlavor

```bash
# 1. Edit config-only fields of the flavor
kubectl -n dpf-operator-system edit dpuflavor <flavor-name>

# 2. (Optional) confirm all DPUs stay Ready — the edit alone changes nothing

# 3. Start an in-place round
kubectl -n dpf-operator-system annotate dpuset <dpuset-name> \
  provisioning.dpu.nvidia.com/inplace-reconfig=true
```

**4.** Watch the rollout:

**Using dpfctl (recommended):**

```bash
dpfctl describe all --show-resources=dpuset
```

**Using kubectl:**

```bash
kubectl -n dpf-operator-system get dpu -w
kubectl -n dpf-operator-system get dpuset <dpuset-name> -o jsonpath='{.status.dpuReconfig}'
```

## Template mode (DPUFlavorTemplate)

Edit the DPUFlavorTemplate body or a `DPUDevice`'s `spec.values`. The DPUSet controller patches the generated DPUFlavors in place; the DPUs stay `Ready`. Then annotate the DPUSet as above.

## DPUDeployment

DPUDeployment creates and manages the DPUSets for you. To trigger a round, annotate the generated DPUSet objects directly. They are named `<deployment-name>-<nameSuffix>`:

```bash
kubectl -n dpf-operator-system get dpuset
kubectl -n dpf-operator-system annotate dpuset <deployment-name>-<nameSuffix> \
  provisioning.dpu.nvidia.com/inplace-reconfig=true
```

Annotate every generated DPUSet to reconfigure all DPUs of the deployment, or only some of them to roll out a change group by group.

## Starting another round

Edit the flavor again and re-annotate. Each round increments `status.dpuReconfig.round`. Annotating with `inplace-reconfig=true` when no DPU is marked `OutdatedDPUFlavorConfig` leaves all DPUs `Ready` and removes the annotation; use `inplace-reconfig=force` to re-apply the current flavor on all eligible non-disruptive DPUs.

# Observing progress

* Per DPUSet: `status.dpuReconfig` carries `round`, `active` and `startedAt`.
* Per DPU: `status.dpuReconfig` carries `inProgress`, `round` and `completedRound`. A DPU that finished the round has `completedRound == round`.
* Rollout concurrency is controlled by `spec.provisioningController.maxUnavailableDPUNodes` in the [DPFOperatorConfig](../developer-guides/api/dpfoperatorconfig.md) (integer, minimum 1, default 50).

# Aborting a round

Remove the annotation while a round is running:

```bash
kubectl -n dpf-operator-system annotate dpuset <dpuset-name> provisioning.dpu.nvidia.com/inplace-reconfig-
```

DPUs already in flight finish their reconfiguration and return to `Ready`; DPUs that have not started yet do not start.

# Recovering from a bad value or upgrade failure

If a value fails to apply (for example an invalid `nvconfig` parameter), the affected DPUs stay in `DPU Config` and the annotation is **retained**, so the round is visibly unfinished. Fix the value at its source (for example with `kubectl edit`): the DPUFlavor for a static flavor, or the DPUFlavorTemplate or the `DPUDevice`'s `spec.values` in template mode. Do not edit a generated DPUFlavor directly, because the DPUSet controller rewrites it from the template. The agent re-fetches the latest flavor and continues to `Ready` on its own. Do **not** re-annotate, and do not delete the DPU.

If a `dpu-agent` upgrade fails during `Upgrade` (for example the `DPUFlavor` is rejected by the target release's validation rules, or the upgrade Pod fails), the DPU stays in `Upgrade`, reports the reason on its `Upgraded` condition, and keeps its `maxUnavailableDPUNodes` slot to limit the number of DPUs affected by a failed upgrade.

If the upgrade Pod enters the `Failed` phase (for example, after eviction), the provisioning controller automatically replaces it while the agent still needs an upgrade. To limit repeated retries, the controller waits until the Pod is at least 30 seconds old. If only the container fails, the kubelet retries it in the same Pod.

For a validation error, fix the `DPUFlavor`. For a Pod failure, check its events and logs in the DPU cluster. Verify that the DPU can pull the release's `dpf-system` image and that `dpkg` can install the package.

# Notes and limitations

* Upgrade DPF one minor version at a time. After each DPF upgrade, use `provisioning.dpu.nvidia.com/inplace-reconfig=force` to upgrade agents on all eligible DPUs, including those whose flavor has not changed. The oldest supported agent version for in-place upgrade is DPF v30.0.
* Once an agent upgrade starts on a DPU there is no rollback to the old agent. Reprovision the DPU if the upgrade cannot complete.
* Only the annotation values `"true"` (config-outdated DPUs only) and `"force"` (all eligible non-disruptive DPUs) start a round. Any other value is ignored and left in place.
* Re-annotating while a round is already in flight is a no-op; wait until the controller removes the annotation before starting the next round.
* A flavor edit made during a round is picked up by DPUs that start later (or by the next round). It does not restart DPUs whose reconfiguration is already running — unless an operation is retrying after a failure, in which case the agent fetches the latest flavor and restarts its configuration run when the generation changes.
* Starting a round while a DPU is still in its first install does not skip the OS install. Its first `Ready` simply records the round as completed, because the first install already used the latest flavor.
* If a DPU is outdated for disruptive reasons (for example a BFB change), the disruptive path wins: the DPU is deleted and reprovisioned instead of reconfigured in place.
* `ovs.rawConfigScript` must be idempotent. DPF applies the script but does not tear down bridges, ports or flows left over from a previous script.
* Changing only the payload of an agent-referenced ConfigMap does not bump `DPUFlavor.metadata.generation`, so use `provisioning.dpu.nvidia.com/inplace-reconfig=force` to apply it.
* DPF verifies that values are applied, not that they are semantically correct for your workload.
* A DPU that waits for its turn is recorded as completed without being reconfigured if the `lastTransitionTime` of its `Ready` condition moves to a time within the round while the DPU is ready. A DPU that only becomes not ready is not affected. This can happen when a waiting DPU becomes not ready and ready again, and when DPF is upgraded while a round is running. Let a round finish before upgrading DPF. To recover, wait until the round has finished and the skipped DPUs are `Ready`, then start another round: it reconfigures every eligible DPU again.
