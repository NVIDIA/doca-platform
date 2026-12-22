---
title: "Developing a Conformant DPF System"
---

[[_TOC_]]

Independent software vendors (ISVs) can integrate DOCA Platform Foundation (DPF). Integration may involve modifying or replacing dependencies and components used in the upstream version of DPF.

The below details the system highlighting which components can be changed in integration.

```mermaid

%%{
  init: {
      'theme': 'base',
    'themeVariables': {
      'primaryColor': 'lightgray',
      'primaryTextColor': 'black',
      'primaryBorderColor': '#7C0000',
      'lineColor': 'black',
      'background':	'#76B900',
      'tertiaryColor': '#FFFFED'
    },
    "flowchart": {"wrap": true,"nodePadding": 1}
  }
}%%

graph TD
    style B fill:#76B900,stroke:#FFF,stroke-width:2px
    style C fill:#76B900,stroke:#FFF,stroke-width:2px
    style E fill:#76B900,stroke:#FFF,stroke-width:2px
    style F fill:#76B900,stroke:#FFF,stroke-width:2px
    style G fill:#76B900,stroke:#FFF,stroke-width:2px
    subgraph Host Cluster
        B[DPF Operator]
    end

    subgraph DPUCluster
        C[DPU<br>control plane]
    end

    subgraph DPUNode
        H[DPUService]
    end

    B -->E[Provisioning system]
    B --> F[DPUService system]
    B --> G[DPUServiceChain system]

    E -->| Node lifecycle |DPUNode
    E -->|Control plane lifecycle|C
    F -->|Service lifecycle|H
    G -->|ServiceChain lifecycle|H
```

## DPF Operator

The DPF Operator has a number of dependencies which can be swapped out during integration in favor of solutions managed by the integrator. Replacing some of these components may require additional modification - i.e. certificate management with a tool other than cert manager may require changes to the deployments.

Today the following are either mentioned in the installation guide or installed as dependencies from the DPF Operator helm chart.

* certificate management using `cert-manager`
* storage provisioning using `local-path` provisioner
* NVIDIA Network Operator
* NVIDIA Node maintenance operator

## Host Networking Configuration

DPF relies on each worker node having a specific networking configuration. In this configuration the worker node management interface is plugged into a bridge called `br-dpu`. Virtual functions from the BlueField DPU are added to the same bridge.

```mermaid

%%{
  init: {
      'theme': 'base',
    'themeVariables': {
      'primaryColor': 'lightgray',
      'primaryTextColor': 'black',
      'primaryBorderColor': '#7C0000',
      'lineColor': 'black',
      'background':	'#76B900',
      'tertiaryColor': '#FFFFED'
    },
    "flowchart": {"wrap": true,"nodePadding": 1}
  }
}%%

graph LR
style E fill:#ADD8E6,stroke:#FFF,stroke-width:2px

    A[Management Network]
    subgraph Host
        B[OOB uplink]
        E[br-dpu]
        C[DPU VF0]
    end
    
    subgraph DPU
        X[DPU VF0 representor]
    end

    A-->B
    B-->E
    E-->C
    C-->X
```

This networking pattern must be implemented when integrating DPF. There is no component in DPF which configures this. For more information on the implementation details see the [host networking prerequisites](../../user-guides/host-trusted/prerequisites/host-network-configuration-prerequisite.md).

## Provisioning System

Manage the lifecycle of the DPU hardware and its Kubernetes orchestration system.

```mermaid

%%{
  init: {
      'theme': 'base',
    'themeVariables': {
      'primaryColor': 'lightgray',
      'primaryTextColor': 'black',
      'primaryBorderColor': '#7C0000',
      'lineColor': 'black',
      'background':	'#76B900',
      'tertiaryColor': '#FFFFED'
    },
    "flowchart": {"wrap": true,"nodePadding": 1}
  }
}%%

graph LR
style D fill:#76B900,stroke:#FFF,stroke-width:2px
style F fill:#76B900,stroke:#FFF,stroke-width:2px
style C fill:#FFA500,stroke:#FFF,stroke-width:2px
style E fill:#ADD8E6,stroke:#FFF,stroke-width:2px


    subgraph 1[Host control plane]
        A[DPU<br>control plane]
        D[DPU<br>controller]
        C[DPUCluster<br>controller]
        E[Kamaji]

    end

    subgraph 2[Host]
        3-.-|br-dpu|4[rshim]
    end
    
    subgraph 3[Host Node]
        Kubelet
        F[DOCA<br>Management<br>Service]
    end

    subgraph 4[DPU]
        d[Kubelet]
    end

    F -->|Flash BFB| 4
    D -->|Deploy| F
    D -->|Send provisioning commands| F
    d -->|Join|A
    C -->|Create|A
```

The following components are used in upstream DPF and can be modified or replaced during integration:

* DPU Cluster manager- highlighted in orange - can be replaced in full in integration.
* Kamaji controller - a dependency of the DPUCluster manager - can be replaced.
* BF.cfg - a configuration file used when configuring the DPU.

For more information on implementing a DPUCluster manager see [the DPUCluster documentation](../api/dpucluster.md).

### Custom bf.cfg

By default DPF will use a bf.cfg - the Bluefield configuration file - that is tied to the default BFB. If the BFB is replaced during integration it may also be required to replace the bf.cfg.

The DPU controller in the provisioning controller manager uses a template to render the bfb.cfg with values supplied by the user-supplied DPUFlavor. The [default bf.cfg.template for v25.1 is here](https://github.com/NVIDIA/doca-platform/blob/release-v25.1/internal/provisioning/controllers/dpu/bfcfg/bf.cfg.template).
The template takes the form of a go template. The [values used to render it are supplied to it are described in this package](https://github.com/NVIDIA/doca-platform/blob/release-v25.1/internal/provisioning/controllers/dpu/bfcfg/bfcfg.go).

Note: This flow is deprecated in favor of using [dynamic bf.cfg templates](#dynamic-bfcfg-templates)
To supply a custom bf.cfg template:

**1.** Create a `ConfigMap` with the following format in the target cluster:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: custom-bfb.cfg
  namespace: dpf-operator-system # Must be in the same namespace as the DPFOperator.
data:
    BF_CFG_TEMPLATE: | # This key must be in the ConfigMap.
        {{.KubeadmJoinCMD}}
```

**2.** Configure the provisioning controller to use the custom bf.cfg.template through the DPFOperatorConfig.

```yaml
apiVersion: operator.dpu.nvidia.com/v1alpha1
kind: DPFOperatorConfig
metadata:
  name: dpfoperatorconfig
  namespace: dpf-operator-system
spec:
  provisioningController:
    bfCFGTemplateConfigMap: custom-bfb.cfg
...
```

This example template contains only one variable and misses many important configuration steps. It is not sufficient to provision a DPU in DPF.
To understand how to write a custom bf.cfg.template the default template serves as the best example.

<details markdown="1">
<summary>Default bf.cfg.template</summary>

[embedmd]:#(../../../../pkg/bfcfg/bf.cfg.template)
```template
{{range .BFGCFGParams}}{{.}}
{{end}}

BMC_PASSWORD="$(tr -dc 'A-Za-z0-9' </dev/urandom | head -c 4)-$(tr -dc 'A-Za-z0-9' </dev/urandom | head -c 4)_$(tr -dc '0-9' </dev/urandom | head -c 2)$(tr -dc 'a-z' </dev/urandom | head -c 1)$(tr -dc 'A-Z' </dev/urandom | head -c 1)"
BMC_USER="fw_updater"
BMC_REBOOT="yes"
CEC_REBOOT="yes"
USER_ID=8

pre_bmc_components_update() {
    ipmitool user set name $USER_ID $BMC_USER
    ipmitool user set password $USER_ID $BMC_PASSWORD
    ipmitool user enable $USER_ID
    ipmitool channel setaccess 1 $USER_ID ipmi=on
    ipmitool user priv $USER_ID 0x4 1
}

post_bmc_components_update() {
    ipmitool user set name $USER_ID ""
}

bfb_modify_os()
{
    dpf_disable_default_ovs_bridges || return 1
{{- range .CloudInitFiles}}
cat << \EOF > {{.Path}}
{{.Content | trimSuffix "\n"}}
EOF
{{end -}}
{{if .IPFamilyPolicy}}
# IPv6 and DualStack DPUs get the oob_net0 address from DHCPv6. networkd's
# default DUID-EN has no MAC and changes with every install, so a DHCPv6
# reservation by MAC wouldn't match. DUID-LL is built from the interface's MAC,
# and this file is in place before the first boot.
mkdir -p /mnt/etc/systemd/networkd.conf.d
cat << \EOF > /mnt/etc/systemd/networkd.conf.d/50-dpf-dhcpv6-duid.conf
[DHCPv6]
DUIDType=link-layer
EOF
{{end -}}
{{if not .OOBNetwork}}
# BFB images may ship an earlier-sorting 00-tmfifo.network without IPv6, which
# shadows netplan. Override it so tmfifo_net0 has fe80::2 from first boot, as
# install-dpu-agent.sh reaches the hostagent at fe80::1%tmfifo_net0.
mkdir -p /mnt/etc/systemd/network
cat << \EOF > /mnt/etc/systemd/network/00-tmfifo.network
[Match]
Name=tmfifo_net0

[Network]
Address=fe80::2/64
LinkLocalAddressing=no
EOF
{{end -}}
{{if not .RedfishInterface}}
# Best-effort E2E console routing: this intentionally does nothing if the BFB
# default console parameters change because it is only used for test log collection.
grub_file=/mnt/etc/default/grub
sed -i \
    's/console=hvc0 console=ttyAMA0/console=ttyAMA0 console=hvc0/g' \
    "$grub_file"
chroot /mnt env PATH="$CHROOT_PATH" /usr/sbin/update-grub
{{end -}}
}

# Update the target OS before mlnx_bf_configure creates bridges on first boot.
# Cloud-init write_files runs too late. DPUFlavors can opt out with CREATE_OVS_BRIDGES=yes.
dpf_disable_default_ovs_bridges()
{
    if [ "${CREATE_OVS_BRIDGES:-}" != "yes" ]; then
        local ovs_conf=/mnt/etc/mellanox/mlnx-ovs.conf
        mkdir -p /mnt/etc/mellanox || return 1
        if [ ! -s "$ovs_conf" ]; then
            printf '%s\n' 'CREATE_OVS_BRIDGES="no"' > "$ovs_conf" || return 1
        elif grep -q '^[[:space:]]*CREATE_OVS_BRIDGES=' "$ovs_conf"; then
            sed -i -E 's/^[[:space:]]*CREATE_OVS_BRIDGES=.*/CREATE_OVS_BRIDGES="no"/' "$ovs_conf" || return 1
        else
            sed -i '$a\
CREATE_OVS_BRIDGES="no"' "$ovs_conf" || return 1
        fi
    fi
}
```

</details>

#### Dynamic bf.cfg templates

As an alternative to the deprecated `bfCFGTemplateConfigMap` approach, you can use `enableDynamicBFCFGTemplates` for
runtime discovery of bf.cfg templates. When enabled, the provisioning controller discovers ConfigMaps by matching
a label and annotations for the DPUCluster the DPU joins. The same template is used for every BFB and DPUFlavor
in that DPUCluster. The template is rendered with the DPU's DPUFlavor, so flavor specific settings can still be
templated.

This model relies on the following assumptions:

* **BFB and `bf.cfg` template independence**: A `bf.cfg` template is scoped to a `DPUCluster` (for example, carrying cluster-specific configuration) rather than a specific `BFB`. All BFBs used within the same `DPUCluster`—including across different BFB versions during rolling upgrades—must be compatible with that cluster's single `bf.cfg` template.
* **Flavor-specific rendering**: `DPUFlavor` differences do not require separate template `ConfigMaps` because the provisioning controller renders the template with each DPU's `DPUFlavor` parameters.

**1.** Create a `ConfigMap` with the required label and annotations:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: my-bfcfg-template
  namespace: dpf-operator-system # Must be in the same namespace as the DPFOperator.
  labels:
    provisioning.dpu.nvidia.com/bfcfg-template: "true"
  annotations:
    provisioning.dpu.nvidia.com/bfcfg-template-cluster-name: "my-cluster"
    provisioning.dpu.nvidia.com/bfcfg-template-cluster-namespace: "dpf-provisioning"
data:
  BF_CFG_TEMPLATE: |
    {{.KubeadmSecretName}}
```

Exactly one ConfigMap must match for a given DPUCluster.

**2.** Enable dynamic templates in the DPFOperatorConfig:

```yaml
apiVersion: operator.dpu.nvidia.com/v1alpha1
kind: DPFOperatorConfig
metadata:
  name: dpfoperatorconfig
  namespace: dpf-operator-system
spec:
  provisioningController:
    enableDynamicBFCFGTemplates: true
...
```

## DPUService System

Orchestrate DOCA Services to run on DPUs.

The following components are used in upstream DPF and can be modified or replaced during integration:

* ArgoCD - a dependency of the DPUService controller manager can be replaced with a managed version of ArgoCD

```mermaid
%%{
  init: {
    'theme': 'base',
    'themeVariables': {
      'primaryColor': 'lightgray',
      'primaryTextColor': 'black',
      'primaryBorderColor': '#7C0000',
      'lineColor': 'black',
      'background':	'#76B900',
      'tertiaryColor': '#FFFFED'
    }
  }
}%%

graph LR
style D fill:#76B900,stroke:#FFF,stroke-width:2px
style B fill:#ADD8E6,stroke:#FFF,stroke-width:2px

    subgraph 1[Host control plane]
        A[DPU control plane]
        D[DPUServiceController]
        B[ArgoCD system]
    end

    subgraph 2[Host]
        3-.-4[rshim]
    end
    
    subgraph 3[Host Node]
        Kubelet
    end

    subgraph 4[DPU]
        d[Kubelet]
    end
    D -->|Create Application|B
    B -->|Apply Kubernetes objects|A
    A-->|Schedule Pod| d
```


## DPUServiceChain System
Orchestrate Service Chains for advanced network flows through DPUs.

```mermaid
%%{
  init: {
    'theme': 'base',
    'themeVariables': {
      'primaryColor': 'lightgray',
      'primaryTextColor': 'black',
      'primaryBorderColor': '#7C0000',
      'lineColor': 'black',
      'background':	'#76B900',
      'tertiaryColor': '#FFFFED'
    }
  }
}%%

graph LR
style D fill:#76B900,stroke:#FFF,stroke-width:2px
style B fill:#76B900,stroke:#FFF,stroke-width:2px
style e fill:#76B900,stroke:#FFF,stroke-width:2px

    subgraph 1[Host control plane]
        A[DPU control plane]
        D[DPUServiceController]
        B[DPUServiceChain controllers]
    end

    subgraph 2[Host]
        3~~~4
    end
    
    subgraph 3[Host Node]
        Kubelet
    end

    subgraph 4[DPU]
        d[Kubelet]
        e[SFC CNI]
    end
    D -->|Create DPUServiceChain objects|B
    B -->|Create Kubernetes objects|A
    A-->|Create Node ServiceChain objects| d
    e-->|Update OVS ports and flows|e
```

None of the components used in Service chain orchestration should be replaced during integration.
