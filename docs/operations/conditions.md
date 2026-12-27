# Conditions and status

Both resources report their state with standard Kubernetes conditions (`status.conditions`). Each
condition has a status (`True`, `False` or `Unknown`), a reason and a message. The message names
the cause, and most messages also say what to do. For the `Conflict` reasons, see
[Troubleshooting](troubleshooting.md#ready-is-false-with-a-conflict-reason).

```bash
kubectl get osrmdeployment monaco -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
```

The OSRMDataset conditions are on [OSRMDataset](../concepts/osrmdataset.md#conditions).

## OSRMDeployment: Ready

`True` while the serving state matches the spec: pods serve, or `replicas` is 0.

| Status | Reason | Meaning |
| --- | --- | --- |
| `True` | `Ready` | Pods serve. If some pods are not available, the message gives the count. |
| `True` | `ScaledToZero` | `replicas` is 0 and the serving Deployment is at 0. |
| `False` | `DatasetNotReady` | Nothing is served yet. The first dataset is building. |
| `False` | `DatasetFailed` | Nothing is served yet. The first dataset failed. The message relays its reason. |
| `False` | `Deploying` | The first dataset is built. The pods are starting. |
| `False` | `Unavailable` | Something was served before, but no pod is available now. |
| `False` | `UpstreamCheckFailed` | Nothing is served yet, and no upstream date could be found to build. |
| `False` | `StorageClassNotFound` | Nothing is served yet. The StorageClass does not exist. |
| `False` | `StorageClassMisconfigured` | Nothing is served yet. The StorageClass does not bind `WaitForFirstConsumer`. |
| `False` | `DatasetConflict` | Nothing is served yet. An `OSRMDataset` with the target's name exists and this deployment does not own it. |
| `False` | `DeploymentConflict`, `ServiceConflict`, `AutoscalerConflict`, `DisruptionBudgetConflict` | An object with a generated name exists and this deployment does not own it. This makes `Ready` `False` even while pods serve. |

## OSRMDeployment: DatasetUpToDate

`True` when the pods serve the dataset the spec asks for.

| Status | Reason | Meaning |
| --- | --- | --- |
| `True` | `UpToDate` | The pods serve the target dataset. At `replicas: 0`: the pod template is on it. |
| `False` | `BuildingDataset` | The target dataset is building. |
| `False` | `RollingOut` | The pods are rolling to the target dataset, or a retry of a failed swap is rolling out. From the next release (on `main` now), if the cluster refuses the new pods (a quota, an admission policy), the message relays why. |
| `False` | `TargetDatasetFailed` | The target dataset failed to build. If a dataset is already served, it keeps serving. |
| `False` | `SwapRetryPending` | A swap failed and a retry is planned (`status.datasetSwap.nextRetryTime`). |
| `False` | `SwapFailed` | A swap failed with no retry left. Alert on this. |
| `False` | `DatasetConflict` | An `OSRMDataset` with the target's name exists and this deployment does not own it. |
| `False` | `StorageClassNotFound`, `StorageClassMisconfigured` | The StorageClass of the target is missing or does not bind `WaitForFirstConsumer`. |

## OSRMDeployment: UpstreamTracking

Present only while `spec.upgrade` is set. See
[Schedule upgrades](../tasks/scheduled-upgrades.md#conditions).

## OSRMDeployment status fields

| Field | Meaning |
| --- | --- |
| `served.dataset` | The `OSRMDataset` the pods run now. |
| `served.sourceDate`, `served.backendVersion`, `served.algorithm` | Its values. They can differ from the spec during a swap or after a failed one. |
| `serviceName` | The Service in front of the pods. |
| `replicas` | How many serving pods exist. |
| `selector` | The label selector of the serving pods, for the scale subresource. |
| `history` | Kept previous datasets, newest first. See [Roll back](../tasks/rollback.md). |
| `datasetSwap` | A failed swap and its retries. See [Recover from a failed swap](../tasks/failed-swaps.md). |
| `upgrade` | Upstream tracking state. See [Schedule upgrades](../tasks/scheduled-upgrades.md). |
| `observedGeneration` | The `metadata.generation` the controller last handled. If it is lower than the current generation, the status is not yet about your last edit. |

## Events

The operator records warning events on the resource. See them with `kubectl describe` or
`kubectl get events --field-selector involvedObject.name=<name>`.

| Resource | Event reasons |
| --- | --- |
| OSRMDeployment | `DatasetFailed`, `DatasetConflict`, `DeploymentConflict`, `ServiceConflict`, `AutoscalerConflict`, `DisruptionBudgetConflict`, `StorageClassNotFound`, `StorageClassMisconfigured`, `DatasetDeleteFailed`, `UpstreamCheckFailed`, `InvalidUpgradeSchedule`, `SwapReverted` |
| OSRMDataset | `StorageClassNotFound`, `SnapshotAPIMissing`, `SnapshotClassNotFound`, `BuildVolumeSyncFailed`, `CompileJobSyncFailed`, `CompileJobFailed`, `CompileOOMKilled`, `SnapshotSyncFailed`, `SnapshotFailed`, `BuildVolumeCleanupFailed`, `SourceNotFound`, `CompilePodCleanupFailed` |
