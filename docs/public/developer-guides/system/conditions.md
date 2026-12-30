---
title: "Conditions"
---

[[_TOC_]]

The conditions specified in the DPF Kubernetes objects represent the various states and requirements of the resource during its lifecycle. 
These conditions are critical for the reconciliation loop of the DPF controllers, providing insights into the current status, potential issues, and the overall health of the system.

Each condition consists of a Reason and a Message that can describe the current state of the reconciliation.

* reason contains a programmatic identifier indicating the reason for the condition's last transition. 
* message is a human-readable message indicating details about the transition.

Note: Not all DPF objects follow this condition standard. Future work should align condition design across all Kubernetes objects.

### Condition Type Categories

DPF has three categories of condition:

**XXXReconciled**:
if the condition has been reconciled successfully. Reconciliation means that changes to the object have been applied.
Reasons can be: Success, Error, Pending or AwaitingDeletion.

**XXXReady**:
Check the objects status and reflect the ready state
Reasons can be: Success, Failure, Pending or AwaitingDeletion.

**Ready** (singleton):
the overall status of the controller – only True if ALL conditions are True, apart from the ones that are kept out of the summary.
Reasons can be: Success, Failure, Pending or AwaitingDeletion.

This rule applies where `Ready` is a summary of the other conditions. Some conditions are reported for information only and do not count toward such a summary, so `Ready` can be True while one of them is False. A controller declares them with the `ExcludeFromSummary` option of `SetSummary`.

### Provisioning Condition Types

The provisioning objects (BFB, BlueFieldSoftware, DPU, DPUSet, DPUCluster, DPUDevice, DPUNode and DPUNodeMaintenance) report `Ready` as their overall status and use `XXXReady` as described above. On DPUDevice and DPUNode, `Ready` is not a summary of the other conditions: the controller sets it by a rule of its own. The other condition types of the provisioning objects follow these naming guidelines:

**Precondition** (`XXXExists`, `XXXRendered`, `XXXAttached`):
something the object depends on is in place, for example `DPUFlavorExists` or `NodeAttached`.

**Step complete** (past participle):
a step of the flow has finished, for example `Downloaded`, `OSInstalled` or `Provisioned`.

**Abnormal** (`Error`, `XXXInProgress`, `XXXStalled`, `XXXBlocked`):
True while something is wrong or an operation is running, False or absent otherwise, for example `FWBMCRShimStalled`. Where `Ready` is a summary, such a condition does not count toward it.

To wait for a provisioning object, use the `Ready` condition, not `status.phase`. The two are stored in separate updates, so they can differ for a short time.

#### DPU Example

A provisioned DPU carries about twenty conditions. The ones below show each kind:

```yaml
status:
  phase: Ready
  conditions:
  - type: Ready
    status: "True"
    reason: Success
    observedGeneration: 14
    lastTransitionTime: "2026-12-17T08:39:51Z"
  - type: Provisioned
    status: "True"
    reason: Success
    observedGeneration: 14
    lastTransitionTime: "2026-12-17T08:31:03Z"
  - type: NodeReady
    status: "True"
    reason: Success
    observedGeneration: 14
    lastTransitionTime: "2026-12-17T08:39:51Z"
  - type: EWNICsReady
    status: "True"
    reason: Success
    observedGeneration: 14
    lastTransitionTime: "2026-12-17T08:31:03Z"
  - type: DPUFlavorExists
    status: "True"
    reason: DPUFlavorExists
    observedGeneration: 3
    lastTransitionTime: "2026-12-17T07:51:20Z"
  - type: OSInstalled
    status: "True"
    reason: OSInstalled
    lastTransitionTime: "2026-12-17T07:58:52Z"
```

* `Ready` is the summary of `Provisioned`, `NodeReady` and `EWNICsReady`.
* `Provisioned` stands for the whole provisioning flow. The precondition and step conditions, such as `DPUFlavorExists` and `OSInstalled` here, are therefore kept out of the summary.
* `observedGeneration` is the generation of the DPU at which a condition was last written. It can be absent, as on `OSInstalled` here.
* No abnormal condition is present: `Error` appears only on a DPU that failed.


### Condition Reasons

* **AwaitingDeletion**: A resource is marked for deletion
* **Pending**: If the controller has not completed its initialization
* **Error**: Something the system CAN recover from
* **Failure**: Terminal state the system CANNOT recover from
* **Success**: the overall success reason


### DPUService Example
The DPUService has the following condition types:

* **Ready**: The overall state of the DPU Service Controller reconciliation
* **ApplicationPrereqsReconciled**: Represents the status of the prereqs for an Application, which consists of the ArgoSecrets, AppProjects and ImagePullSecrets
* **ApplicationsReconciled**: Represents the status of the application deployments for the host and DPU clusters. This means only that the resources are reconciled
* **ApplicationsReady**: Represents the status of the application ready state for the host and DPU clusters. If a failure occurs a message is added to the condition with the hint taking a look at the ArgoCD resources

#### Go Implementation
These types are implemented in go in the DPUService API package. 

[embedmd]:# (../../../../api/dpuservice/v1alpha1/dpuservice_types.go go /\/\/ Condition types/ /}\n\)/)
```go
// Condition types
const (
	// ConditionDPUServiceInterfaceReconciled is the condition type that
	// indicates that the DPUServiceInterface is reconciled.
	ConditionDPUServiceInterfaceReconciled conditions.ConditionType = "DPUServiceInterfaceReconciled"
	// ConditionApplicationPrereqsReconciled is the condition type that
	// indicates that the application prerequisites are reconciled.
	ConditionApplicationPrereqsReconciled conditions.ConditionType = "ApplicationPrereqsReconciled"
	// ConditionApplicationsReconciled is the condition type that indicates that
	// the applications are reconciled.
	ConditionApplicationsReconciled conditions.ConditionType = "ApplicationsReconciled"
	// ConditionConfigPortsReconciled is the condition type that indicates that
	// the applications config ports are reconciled.
	ConditionConfigPortsReconciled conditions.ConditionType = "ConfigPortsReconciled"
	// ConditionApplicationsReady is the condition type that indicates that the
	// applications are ready.
	ConditionApplicationsReady conditions.ConditionType = "ApplicationsReady"
	// ConditionSPIFFEEntriesReady reports whether this DPUService's per-DPU
	// SPIRE ClusterStaticEntries have been rendered. True with no entries when
	// SPIFFE is not used, so it does not hold back the Ready summary of
	// existing DPUServices.
	ConditionSPIFFEEntriesReady conditions.ConditionType = "SPIFFEEntriesReady"
)

var (
	// Conditions is the list of conditions that the DPUService can have.
	Conditions = []conditions.ConditionType{
		conditions.TypeReady,
		ConditionApplicationPrereqsReconciled,
		ConditionApplicationsReconciled,
		ConditionApplicationsReady,
		ConditionDPUServiceInterfaceReconciled,
		ConditionConfigPortsReconciled,
		ConditionSPIFFEEntriesReady,
	}
)
```
#### Kubernetes Object Conditions

A ApplicationsReady condition looks like:

```yaml 
status:
conditions:
- lastTransitionTime: "2024-07-31T10:23:36Z"
  message: "Applications couldn't be deployed: cluster1/multus.applications.argoproj.io, cluster2/flannel.applications.argoproj.io"
  reason: Pending
  status: "False"
  type: ApplicationsReady
```

Where a ready DPUApplicationsReady condition looks like:

```yaml
status:
conditions:
- lastTransitionTime: "2024-07-31T10:23:36Z"
  message: "Reconciliation successful"
  reason: Succesful
  status: "True"
  type: ApplicationsReady
```

The full set of conditions on the DPUService will look like:

```yaml 
status:
conditions:
- lastTransitionTime: "2024-07-31T10:23:36Z"
  message: "Resources are pending in deletion"
  reason: Pending
  status: "False"
  type: Ready
- lastTransitionTime: "2024-07-31T10:23:36Z"
  message: "Applications %s are pending in deletion"
  reason: AwaitingDeletion
  status: "False"
  type: ApplicationsReady
- lastTransitionTime: "2024-07-31T10:23:36Z"
  message: "Application Prereqs are pending in deletion"
  reason: AwaitingDeletion
  status: "False"
  type: ApplicationPrereqsReady
- lastTransitionTime: "2024-07-31T10:23:36Z"
  message: "Application Prereqs are pending in deletion"
  reason: Error
  status: "False"
  type: ApplicationPrereqsReady
- lastTransitionTime: "2024-07-31T10:23:36Z"
  message: ""
  reason: Pending
  status: "Unknown"
  type: ApplicationReady
```
