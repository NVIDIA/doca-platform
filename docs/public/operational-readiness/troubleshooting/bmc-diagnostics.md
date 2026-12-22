---
title: "BMC diagnostics collection"
---

# BMC diagnostics collection (Zero Trust)

In Zero Trust mode DPF collects the diagnostic dumps of a DPU's BMC (journal, event log, DPU console)
when the DPU enters the `Error` phase, and on request. It prints the logs, so they reach the log store,
and keeps the full archives.

The collection runs as a Job in the DPU's namespace and provisioning does not wait for it. It takes
about 1.5 minutes on BlueField-4 and about 7 minutes on BlueField-3.

## When a collection starts

* **On failure:** once per DPU, when it enters `Error`. A DPU that was already in `Error` before the
  upgrade to this release is collected from on request only.
* **On request:** in any phase, by setting an annotation on the DPU. The controller removes the
  annotation once the request is accepted.

```shell
kubectl -n dpf-operator-system annotate dpu <name> provisioning.dpu.nvidia.com/collect-bmc-diagnostics=true
```

A DPU has one collection at a time: a request made while one waits or runs is answered by that one.

## Following a collection

The `BMCDiagnostics` condition on the DPU shows the state:

| Condition | Meaning |
| :---- | :---- |
| `Unknown`, reason `Waiting` | Accepted, the Job is not created yet. The message says what it waits for. It is tried again when a collection finishes and every 10 minutes, with no time limit |
| `Unknown`, reason `Pending` | The Job is collecting |
| `True`, reason `Succeeded` | All dumps were collected |
| `False`, reason `Failed` | The Job failed or no longer exists. What it collected is in its logs |

The Job's name and what started it are in `.status.bmcDiagnostics` of the DPU. About 50 collections run
at once. A Job is stopped after 25 minutes and deleted 24 hours after it finishes.

## Reading the logs

The Job prints one JSON object per line. The first line identifies the collection and the last states
the result:

```json
{"source":"header","trigger":"failure","dpu":"...","dpudevice":"...","serial":"MT2616606M28","failed_condition":"OSInstalled","failed_reason":"InstallationTimeout","failed_at":"2026-11-12T15:40:02Z"}
{"source":"journal","bmc_time":"2026-11-12T15:41:58Z","unit":"ipmid","message":"..."}
{"source":"result","ok":true,"dumps":["manager","system"],"archive":"stored","lines":4211,"dropped":0}
```

The header has the `failed_condition`, `failed_reason` and `failed_at` fields only when the DPU has
failed. A collection that was requested for a DPU that is still provisioning or is ready has none.

At most 4 MB is printed. Beyond that the oldest event-log lines are dropped and counted in `dropped`;
they stay in the archive.

```shell
kubectl -n dpf-operator-system get job -l provisioning.dpu.nvidia.com/dpu-serial=<serial>
kubectl -n dpf-operator-system logs job/<job name>
```

After the Job is deleted, the logs are in the log store, by the `dpu-serial` pod label.

## Retrieving the archives

By default, the archives are on the BFB volume, under `bmc-diagnostics/<serial>/`. The newest three per serial are
kept, and none is stored when the volume has less than 2 GB free. The BFB registry does not serve this
directory.

When `bmcDiagnosticsPVCName` is configured, the archives are stored on that PersistentVolumeClaim.
Retrieve them directly from the storage backing the claim.

When the BFB volume is not a PersistentVolumeClaim, the archives are on the disk of the node the
provisioning controller ran on when it collected them, under `/var/lib/nvidia/dpf/bfb/bmc-diagnostics/<serial>/`.
When the controller moves to another node, the earlier archives stay on the previous one and the commands
below do not find them. While the Job exists, its pod shows the node:

```shell
kubectl -n dpf-operator-system get pod -l job-name=<job name> -o wide
```

Copy an archive out through the provisioning controller pod:

```shell
node=$(kubectl -n dpf-operator-system get pod \
  -l job-name=<job name> \
  -o jsonpath='{.items[0].spec.nodeName}')
pod=$(kubectl -n dpf-operator-system get pod \
  -l dpu.nvidia.com/component=dpf-provisioning-controller-manager \
  --field-selector spec.nodeName="${node}" \
  -o jsonpath='{.items[0].metadata.name}')
kubectl cp dpf-operator-system/${pod}:/bfb/bmc-diagnostics/<serial> ./<serial> -c pldmunpack
```

## Configuration

Both settings are on the `DPFOperatorConfig`:

```yaml
spec:
  provisioningController:
    disableBMCDiagnosticsOnFailure: true   # turns the collection on failure off
    bmcDiagnosticsPVCName: bmc-diag-pvc     # stores the archives on a dedicated PersistentVolumeClaim
```

* `disableBMCDiagnosticsOnFailure` is read when a DPU enters `Error`. Requests are always honored. A DPU that
  failed while the collection was disabled is collected from on request only.
* `bmcDiagnosticsPVCName` names a claim in the namespace of the DPUs. It is read when a collection
  starts; archives stored earlier stay where they are.
  * The claim must be `ReadWriteOnce` or `ReadWriteMany`, already bound, and writable by uid 65532.
  * The registry pod does not mount it. Retrieve the archives from the storage behind it.

## Sensitive data

BMC dumps can hold network configuration and firmware settings. Anyone who can read the Job's logs, the
log store or the archives can read them. Anyone who can update a DPU can request a collection.

## Collecting by hand

`dpfctl dump bmc` collects the same dumps from a workstation. See [Diagnostic Dumps](dpfctl/dump.md).
