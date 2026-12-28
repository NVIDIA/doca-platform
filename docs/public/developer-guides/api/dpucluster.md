---
title: "DPUCluster"
---

[[_TOC_]]

The DPUCluster is a Kubernetes CRD which managed the control plane of a DPUCluster in DPF. The DPUCluster can be backed
by different implementations.

Two implementations are included in this repo:

* Kamaji cluster manager which creates Kamaji TenantControlPlanes to back the DPUCluster
* Static cluster manager which transforms an existing Kubernetes control plane into a DPUCluster control plane

## DPUCluster Usage

A DPUCluster is a user API and the usage will differ depending on the implementation.

#### Using the Static Cluster Manager

The static cluster manager controller should be enabled first. It is enabled by adding staticClusterManager field in the
DPUOperatorConfig CR:

```yaml
apiVersion: operator.dpu.nvidia.com/v1alpha1
kind: DPFOperatorConfig
metadata:
  name: dpfoperatorconfig
  namespace: dpf-operator-system
spec:
  staticClusterManager: {}
```

Then create a secret for storing the kubeconfig of the existing Kubernetes control plane. For example, the kubeconfig is
under the home directory:

```shell
TENANT_KUBE_CONFIG=`cat ~/.kube/config | base64 -w 0`

cat <<EOF | kubectl apply -f -
apiVersion: v1
data:
  super-admin.conf: ${TENANT_KUBE_CONFIG}
kind: Secret
metadata:
  name: dpu-cluster-1-admin-kubeconfig
  namespace: dpf-operator-system
type: Opaque
EOF
```

the DPUCluster will look like:

```yaml
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUCluster
metadata:
  name: dpu-cluster-1
  namespace: dpf-operator-system
spec:
  ## type signals which controller implementation should take responsibility for the DPUCluster.
  type: static
  ## Max nodes is the maximum number of nodes supported by the DPUCluster implementation.
  maxNodes: 1000
  ## Kubeconfig is the name of a secret in the same namespace as the DPUCluster object.
  ## Note: This field is supplied by the user in the static cluster manager - but this may not be the case for other implementations.
  kubeconfig: dpu-cluster-1-admin-kubeconfig
```

#### Using the Kamaji Cluster Manager

The DPUCluster will look like:

```yaml
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUCluster
metadata:
  name: dpu-cluster-1
  namespace: dpf-operator-system
spec:
  ## type signals which controller implementation should take responsibility for the DPUCluster.
  type: kamaji
  ## Max nodes is the maximum number of nodes supported by the DPUCluster implementation.
  maxNodes: 1000
  ## Cluster endpoint is supplied by the user and provides and IP and other details to make the APIServer available.
  clusterEndpoint:
    # deploy keepalived instances on the nodes that match the given nodeSelector.
    keepalived:
      # interface on which keepalived will listen. Should be the oob interface of the control plane node.
      interface: interface_one
      # vip is the Virtual IP reserved for the DPU Cluster load balancer. Must not be allocatable by DHCP.
      vip: dpucluster_vip
      # virtualRouterID must be in range [1,255], make sure the given virtualRouterID does not duplicate with any existing
      # keepalived process running on the host
      virtualRouterID: 126
      # nodeSelector selects which nodes the keepalived pods will be scheduled to.
      nodeSelector:
        node-role.kubernetes.io/control-plane: ""
```

##### Using a dedicated DataStore

By default, every DPUCluster of type `kamaji` stores its control plane data in the `default` Kamaji `DataStore`. To
keep the data of a DPUCluster in a separate etcd, set `spec.dataStore` to the name of another `DataStore`:

```yaml
spec:
  type: kamaji
  dataStore: tenant1-etcd
```

DPF does not create the `DataStore` or its etcd, they must exist before the DPUCluster is created. A DPUCluster whose
`DataStore` does not exist is rejected. For example,
install an additional `kamaji-etcd` Helm release with the same values as the `kamaji-etcd` section of the Kamaji
prerequisite, and set `datastore.name` to a unique name.

`spec.dataStore` cannot be changed after the DPUCluster is created.

One `DataStore` per DPUCluster of type `kamaji` is recommended. A shared etcd can work at small scale, but is not
ideal for production deployments. Creating a DPUCluster whose `DataStore`, including `default`, is already used by
another DPUCluster succeeds with a warning.

Kamaji defragments a dedicated etcd installed with the same values, see
[Kamaji etcd defragmentation](../../getting-started/helm-prerequisites.md#kamaji-etcd-defragmentation).

### Multiple DPUClusters

DPF supports running multiple DPUClusters simultaneously within a single management cluster. Each DPUCluster is an
independent Kubernetes control plane that manages a subset of DPU nodes. This enables horizontal scaling beyond the
limits of a single cluster.

When allocating DPUs to DPUClusters, DPF uses a bin packing algorithm that selects the cluster with the highest ratio
of assigned DPUs to `maxNodes`, filling clusters before spilling into new ones.

DPF enables directing workloads to specific DPUClusters as an advanced use case. To do so, apply labels to the DPUCluster
objects. Other DPF resources expose a `dpuClusterSelector` field that uses those labels to target a subset of clusters.
When `dpuClusterSelector` is omitted, the resource applies to all DPUClusters.

### DPUCluster Implementation

A DPUCluster implementation is a Kubernetes controller which operates on the DPF DPUCluster object. It should:

* only operate on a DPUCluster which has a `type` it is responsible for.
* be the only DPUCluster controller implementation in a cluster.
* provide an admin Kubeconfig to a functioning Kubernetes cluster as a Kubernetes Secret.
* ensure the name of that Secret is available in the `.spec.kubeconfig` of the DPUCluster object.

The Kubeconfig provided by the DPUCluster should have the following format:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: dpu-cluster-1
  namespace: dpf-operator-system
type: Opaque
data:
  super-admin.conf: $KUBECONFIG_DATA
```

## Troubleshooting

### DPUCluster Status

Inspect the `DPUCluster` status conditions to understand the current state of the cluster:

```shell
kubectl describe dpucluster <dpucluster-name> -n dpf-operator-system
```

Key status fields:

| Field | Description |
|---|---|
| `.status.phase` | Overall lifecycle phase: `Pending`, `Creating`, `Ready`, `NotReady`, `Failed` |
| `.status.conditions` | Detailed conditions with `Reason` and `Message` fields |
| `.status.version` | Kubernetes control-plane version running in the DPU cluster |
| `.status.nodesCount` | Number of DPU nodes currently joined to the cluster |

For Kamaji-backed clusters, the underlying `TenantControlPlane` resource may provide additional detail:

```shell
kubectl get tenantcontrolplane <dpucluster-name> -n dpf-operator-system -o yaml
```

If direct access to the DPU cluster is needed for further investigation, see
[Accessing the Kamaji DPU Cluster](../../operational-readiness/troubleshooting/kamaji-cluster-access.md).
