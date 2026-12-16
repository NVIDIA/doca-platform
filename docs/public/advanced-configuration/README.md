---
title: "Advanced Configuration"
---

[[_TOC_]]

This page contains advanced configuration documentation for the DOCA Platform Framework (DPF). These guides cover advanced topics and configurations for power users and administrators.

## Documentation Sections

* [DPU Services](dpuservices/README.md) - Documentation for DPF DPU services including Argus, Firefly, DOCA Telemetry Service, and Kata Containers
* [Host Trusted with Non Kubernetes Workers](host-installation-for-non-k8s-env/README.md) - Installation guides for DPF Host Trusted with workers that are not part of a Kubernetes cluster
* [Using Private Registries](using-private-registries.md) - Configuration for using private container registries
* [Air-Gapped Guides](airgapped/README.md) - Run the DPUs of either deployment scenario without internet access: copy the images of a DPF release into a mirror registry inside your network and configure DPF to pull them from there.
* [Zero Trust Advanced Configuration](zero-trust-advanced-configuration.md) - Advanced configuration for the DPF Zero Trust
* [CA Certificate Rotation](ca-certificate-rotation.md) - Runbook for rotating the certificate authority that anchors the PKI of DPF, with dual-trust convergence checks on BMC and DPU sides
* [External Certificate Authority](external-certificate-authority.md) - Chaining the certificates of DPF to a cert-manager issuer you own instead of the self-signed DPF root, who owns the trust bundle in each case, and how to switch a cluster with provisioned DPUs over
* [SPIFFE Workload Identity](spiffe-identity.md) - Configuration for authenticating the DPU Agent to the management cluster with a SPIRE-issued JWT-SVID, and for giving DPUServices their own SPIRE identities, instead of bootstrap tokens
* [Hostless DPU Provisioning](hostless-dpu-provisioning.md) - Configuration for provisioning DPUs without host-side discovery or host-side reboot handling
* [Secondary Network support for HBN-OVNK use case](secondary-networks/README.md) - Documentation for enabling secondary network support for Host Based Networking and OVN Kubernetes
* [Host Trusted Multi-DPU support OVN-Kubernetes and HBN Services](multi-dpu-ovnk-hbn.md) - Guide that describes how to target particular DPUs for provisioning and service orchestration of OVN-Kubernetes and HBN Services.
* [Per-DPU BMC Credentials](per-dpu-bmc-credentials.md) - Configuration for using unique BMC credentials per DPU device instead of the shared password
* [BMC Factory Reset](bmc-factory-reset.md) - The one-time BMC factory reset performed while a DPUDevice is initialized, and how to opt out for BMCs with a static IP address
* [DPUFlavorTemplate: Per-DPU Flavor Rendering](dpuflavortemplate-per-dpu-config.md) - How to render a per-DPU DPUFlavor from a template using values in DPUDevice.spec.values
* [Kata Containers on Host Nodes](kata-containers.md) - Guide for running pods with Kata VM isolation on host worker nodes, including SR-IOV VF passthrough with DOCA hardware offload
* [Configure DPU Virtual Functions](dpu-virtual-functions.md) - DPUFlavor configuration and manual host firmware settings for enabling DPU VFs
* [Encrypted Secrets](encrypted-secrets.md) - Configuration for storing secret data in an external secret store and replicating it to the management cluster with External Secrets Operator
* [Kamaji Encryption at Rest](kamaji-encryption-at-rest.md) - Configuration for encrypting Secrets and ConfigMaps in Kamaji-managed DPU cluster etcd datastores
* [Telemetry Level Labels](telemetry-level-labels.md) - Per-DPU generation of the DOCA telemetry `level_labels.ini` from DPUDevice values with a DPUFlavorTemplate
* [Service Readiness](service-readiness.md) - Holding a DPU out of service, and optionally holding the host at the start of its OS initialization, until the DPU reaches a chosen readiness gate
* [In-Place Reconfiguration on DPUFlavor Change](inplace-reconfig.md) - Applying config-only DPUFlavor changes to provisioned DPUs without reimaging, triggered by a DPUSet annotation
* [BlueField-4 Socket Direct considerations](bf4-socket-direct.md) - Networking and storage considerations when DPF manages a BlueField-4 DPU in Socket Direct mode
* [BlueField-4 SNAP DMA SF configuration](bf4-snap-dma-sf.md) - Creating the SNAP DMA SF from the DPU agent with the DPUFlavor `dma` field on BlueField-4 Socket Direct systems
