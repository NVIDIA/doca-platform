---
title: "dpfctl dump"
---

[[_TOC_]]

The `dpfctl dump` command collects diagnostic dumps from DPF environments. Use it when an investigation requires
artifacts from infrastructure components that are not covered by Kubernetes resource logs alone.

## Usage

```sh
dpfctl dump [command] [flags]
```

Available Commands:

| Command | Description                                        |
|---------|----------------------------------------------------|
| bmc     | Create and download BlueField BMC diagnostic dumps |

## BMC Diagnostic Dumps

The `dpfctl dump bmc` command collects BlueField BMC diagnostic dumps for BMC targets resolved from `DPUDevice`
objects.

For each BMC target resolved from the selected `DPUDevice` objects, the command:

1. Reads the BMC endpoint from `status.bmcIp` / `status.bmcPort`, falling back to `spec.bmcIp` / `spec.bmcPort`.
2. Resolves the BMC password from the `status.bmcCredentialSecretName` or `spec.bmcCredentialSecretName` Secret.
3. Falls back to the shared `bmc-shared-password` Secret when no per-device Secret is configured.
4. Reads the unauthenticated Redfish root service to determine the BlueField generation.
5. Selects the Redfish username and the `Dump` log service paths that the generation uses.
6. Creates a Redfish diagnostic dump task per dump service and waits for each to complete.
7. Takes the newest entry in each dump service and downloads its archive along with the supporting Redfish JSON
   artifacts.

The generation is detected at runtime, so the same invocation works against BlueField-3 and BlueField-4. The username
and the Redfish resource paths are then taken from a per-generation table in the source, because the two generations
name their resources differently: BlueField-3 authenticates as `root` under `Managers/Bluefield_BMC`, BlueField-4 as
`admin` under `Managers/BlueField_BMC_0`.

The Manager dump is collected on every BMC. The System dump is collected only on BlueField-4, which is the generation
that exposes `DiagnosticType=CPUDiagnosticsData`; on BlueField-3 it is skipped and the reason is recorded in
`metadata.txt`.

If a future BMC renames a Redfish resource, the collection fails with the expected path in the error message and in
`metadata.txt`, and the per-generation table needs a new entry.

## Quick Start

Collect BMC dumps for all discovered `DPUDevice` objects:

```shell
dpfctl dump bmc --output-dir /tmp/bmc-dumps
```

Collect BMC dumps for specific `DPUDevice` objects:

```shell
dpfctl dump bmc --devices mt2610604vmk,mt2610604vnc --output-dir /tmp/bmc-dumps
```

Clear existing BMC dump entries before creating a new dump. If the BMC rejects the request, that dump is not collected, so a retained entry is never mistaken for the new one:

```shell
dpfctl dump bmc --clear-existing --output-dir /tmp/bmc-dumps
```

Verify the BMC endpoints against a certificate authority of your own, for clusters that are not anchored to the
self-signed root of DPF:

```shell
dpfctl dump bmc --ca-cert-file /etc/pki/my-bmc-ca.crt --output-dir /tmp/bmc-dumps
```

## Requirements

Before running `dpfctl dump bmc`, verify the following:

* `dpfctl` can access the host cluster where `DPUDevice` objects are stored.
* Each target `DPUDevice` has a BMC IP address in `status.bmcIp` or `spec.bmcIp`.
* The machine or pod running `dpfctl` can reach each BMC endpoint over HTTPS.
* Each target `DPUDevice` has completed initialization, which is what replaces the factory BMC server certificate
  with one issued by the certificate authority that anchors the DPF PKI.
* The CA trust bundle the DPF Operator publishes is readable, in the namespace of the `DPFOperatorConfig`, or a CA is
  supplied with `--ca-cert-file`.
* The BMC credential Secret exists in the same namespace as the `DPUDevice`.
* The credential Secret contains a `password` key.

By default, `dpfctl dump bmc` reads `DPUDevice` objects and BMC credential Secrets from the `dpf-operator-system`
namespace. Use `--namespace` if your environment stores them elsewhere:

```shell
dpfctl dump bmc --namespace dpf-operator-system --output-dir /tmp/bmc-dumps
```

The Redfish username is detected from the BMC generation: `root` on BlueField-3 and `admin` on BlueField-4. Use
`--username` only when the BMC uses a different user:

```shell
dpfctl dump bmc --username admin --output-dir /tmp/bmc-dumps
```

## Collecting from One BMC without a Cluster

With `--bmc-address` the command collects from that one BMC and does not contact the Kubernetes API. The password is
read from `--password-file` and the CA from `--ca-cert-file`; both are required:

```shell
dpfctl dump bmc --bmc-address 10.0.110.122 --password-file ./bmc-password --ca-cert-file ./ca.crt \
  --output-dir /tmp/bmc-dumps
```

In this mode the files are written directly into the output directory, with no subdirectory per BMC.

`--stop-at` sets a time at which the command stops. Until then, read requests that fail are repeated, so a BMC that is
unreachable for a while is still collected from. The request that creates a dump is never repeated, and the command
stops at the first rejected login, because the BMC locks an account after repeated failures.

`--archive-dir` replaces `--output-dir`: the dumps are stored in `<dir>/<serial>/<timestamp>-<dpu-uid>/`, and only
the newest three directories of that serial are kept. Nothing is collected when the directory has less free space
than `--archive-min-free` (2 GB by default).

```shell
dpfctl dump bmc --bmc-address 10.0.110.122 --password-file ./bmc-password --ca-cert-file ./ca.crt \
  --archive-dir /var/lib/bmc-diagnostics --serial MT2616606M28
```

`--print-logs` prints the collection to standard output as JSON lines, one object per line, and prints nothing else.
The first line is a header, with the serial and any `--header key=value` fields. The last line is the result: whether
the collection succeeded, which dumps were collected, what became of the archive, and how many lines were printed and
dropped. When the collection failed, the result line carries the error in its `error` field. In between are the useful
logs of the dumps:

| `source`   | Content                                                                 |
|------------|-------------------------------------------------------------------------|
| `state`    | BMC, chassis and host state, failed services, firmware version, uptime  |
| `journal`  | The BMC journal, with the BMC's time and the unit of each entry         |
| `kernel`   | The BMC kernel log                                                      |
| `console`  | The DPU console capture                                                 |
| `postcode` | The POST codes (BlueField-4)                                            |
| `eventlog` | The BMC event log                                                       |

At most 4 MB is printed. If the logs are larger, the oldest event log lines are dropped first. With `--print-logs`, a
collection that cannot store its archive still prints the logs, and the result line says why the archive is missing.

## Output

If `--output-dir` is not provided, a timestamped directory such as `bmcdump-20260713-120000` is created in the
current working directory.

Each BMC target gets its own subdirectory. The subdirectory name includes the BMC IP address, the BMC port when it is
not the default `443`, and the credential Secret name.

Example output layout:

Each collected dump gets its own directory: `manager` for the Manager dump and `system` for the System dump.

```text
/tmp/bmc-dumps/
└── 10.0.110.122-bmc-shared-password/
    ├── metadata.txt
    ├── manager/
    │   ├── create-dump-task.json
    │   ├── task-final.json
    │   └── log_dump.tar.zst
    └── system/
        ├── create-dump-task.json
        ├── task-final.json
        └── log_dump.tar.zst
```

A dump larger than 64 MB is not downloaded, and an archive is stored under its name only once the download is complete.

The `system` directory is absent on BlueField-3, which has no CPU diagnostics dump. A directory is created only once
a dump writes into it, so a unit that fails before producing anything leaves nothing behind; the reason is recorded in
`metadata.txt`.

Both dumps are zstd-compressed tarballs:

```shell
tar --use-compress-program=unzstd -xf manager/log_dump.tar.zst
```

If extraction fails, run `file` on the archive to see what it actually is;
the contents are still intact, only the name is wrong.

The files contain:

| File                    | Description                                                                            |
|-------------------------|----------------------------------------------------------------------------------------|
| `metadata.txt`          | BMC endpoint, related `DPUDevice` names, credential Secret, and what the collector discovered, chose and skipped |
| `create-dump-task.json` | Redfish response from dump task creation                                               |
| `task-final.json`       | Final Redfish task status                                                              |
| `dump-entries.json`     | Redfish dump entry list, written only when the task does not name its dump entry       |
| `log_dump.tar.zst`      | Downloaded dump archive (zstd)                                                         |

## Running from the Operator Pod

You can run `dpfctl dump bmc` from the DPF Operator pod when you want to use the version bundled with the running
operator:

```shell
kubectl -n dpf-operator-system exec deploy/dpf-operator-controller-manager -- \
  /dpfctl dump bmc --output-dir /tmp/bmc-dumps
```

When running this way, the output directory is inside the container filesystem. Copy the directory out of the pod if
you need to attach the dump to an issue or support case.

For example, copy the output directory from the operator pod to your local machine:

```shell
kubectl -n dpf-operator-system cp \
  deploy/dpf-operator-controller-manager:/tmp/bmc-dumps ./bmc-dumps
```

## Flags

| Flag                         | Default               | Description                                                           |
|------------------------------|-----------------------|-----------------------------------------------------------------------|
| `--namespace`                | `dpf-operator-system` | Namespace containing `DPUDevice` objects and BMC credential Secrets   |
| `--devices`                  |                       | Comma-separated `DPUDevice` names; defaults to all discovered devices |
| `--username`                 | auto-detected         | BlueField BMC Redfish username; defaults to `root` on BF3 and `admin` on BF4 |
| `--timeout`                  | `30m`                 | Timeout for each BMC diagnostic dump task                             |
| `--request-timeout`          | `30s`                 | Timeout for each Redfish HTTP request                                 |
| `--output-dir`               | `bmcdump-<timestamp>` | Local directory for downloaded dumps                                  |
| `--clear-existing`           | `false`               | Clear existing BMC dump entries before creating a new dump            |
| `--ca-cert-file`             |                       | PEM file with the CA that signed the BMC server certificates          |
| `--bmc-address`              |                       | Collect from this one BMC (host or host:port) without contacting the Kubernetes API |
| `--password-file`            |                       | File holding the BMC password, used with `--bmc-address`              |
| `--stop-at`                  |                       | Time (RFC 3339) at which to stop; until then, failed read requests are retried |
| `--archive-dir`              |                       | Store the dumps per serial and keep the newest three; used instead of `--output-dir` |
| `--archive-min-free`         | `2Gi`                 | Free space in `--archive-dir` below which nothing is collected        |
| `--print-logs`               | `false`               | Print the collection as JSON lines and nothing else; used with `--bmc-address` |
| `--header`                   |                       | Extra `key=value` fields for the header line, used with `--print-logs` |
| `--serial`                   |                       | DPU serial number that names the archive directory                    |
| `--dpu-uid`                  |                       | DPU UID appended to the archive directory name                        |

`--insecure-skip-tls-verify` is deprecated and ignored. BMC server certificates are always verified.

## Troubleshooting

If collection fails with `401 Unauthorized`, verify that the credential Secret referenced by the `DPUDevice` contains
the current BMC password in the `password` key.

If collection fails while reading the CA trust bundle, verify that the ConfigMap the DPF Operator maintains with the
CA certificate exists in the namespace of the `DPFOperatorConfig` (or in `--namespace` if you cannot list it), and that your credentials can read it. Pass
`--ca-cert-file` to supply the CA directly instead.

If collection fails because the BMC server certificate is not trusted, the BMC is presenting a certificate that does
not chain to that CA. This is expected before a `DPUDevice` finishes initializing, while the BMC still serves its
factory certificate, and after the CA is reissued but before the per-device certificate is rotated. Check the
`BMCServerCertificateReady` condition on the `DPUDevice`, using the namespace passed to `--namespace`:

```shell
kubectl -n <namespace> get dpudevice <name> \
  -o jsonpath='{range .status.conditions[?(@.type=="BMCServerCertificateReady")]}{.status}{" "}{.message}{"\n"}{end}'
```

If no BMC targets are found, verify that the `DPUDevice` objects have `status.bmcIp` or `spec.bmcIp` populated:

```shell
kubectl -n dpf-operator-system get dpudevices \
  -o custom-columns=NAME:.metadata.name,BMC_IP:.status.bmcIp,BMC_SECRET:.status.bmcCredentialSecretName
```

If the command times out, verify that the host running `dpfctl` can reach the BMC network and that the BMC Redfish API
is responsive.
