# CMX

DPF deployment files for the CMX storage components.

Structure:

* **initiator/** - manifests for the CMX initiator DPUService, which runs on
  the compute node DPU and exposes CMX volumes to the host as NVMe KV namespaces.
  See the [CMX initiator guide](../../../docs/public/advanced-configuration/dpuservices/cmx/initiator.md).
* **target/** - manifests for the CMX target DPUService, which runs on the
  storage target DPU. Replace the chart repository and version placeholders in
  `DPUService.yaml` before applying; see the [README](target/README.md).
