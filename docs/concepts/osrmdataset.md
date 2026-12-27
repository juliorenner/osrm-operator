# OSRMDataset

An `OSRMDataset` is one build of the map data: one region, profile, source date, backend version and
algorithm. Its result is a VolumeSnapshot that serving pods restore from.

- It is **one-shot**. Once it is finished, it never runs again.
- Its **spec is immutable**. The API server rejects every edit with "spec is immutable; create a new
  OSRMDataset instead" ([ADR-0003](../adr/0003-immutable-one-shot-dataset.md)).
- An `OSRMDeployment` creates and deletes its datasets for you. You can also create one by hand,
  for example to test a build. Nothing serves a dataset you create by hand.

## Example

```yaml
apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDataset
metadata:
  name: monaco-260815
spec:
  region: europe/monaco
  profile: car              # default: car
  sourceDate: "260815"      # required, YYMMDD
  backendVersion: v6.0.0    # default: latest
  algorithm: ch             # default: ch
  storage:
    storageClassName: csi-hostpath-sc
    snapshotClassName: csi-hostpath-snapclass
    size: 2Gi
  job:                      # optional: the compile pod
    resources:              # example values for a large region; Monaco needs far less
      requests: {cpu: "2", memory: 8Gi}
      limits: {cpu: "4", memory: 16Gi}
```

On a standalone dataset `backendVersion` defaults to `latest`. An `OSRMDeployment` does not accept
`latest`, and always copies a pinned version into its datasets.

Every field is in the [API reference](../reference/api.md#osrmdatasetspec).

## Lifecycle

```mermaid
stateDiagram-v2
    [*] --> Waiting: prerequisite missing
    Waiting --> Compiling: fixed (checked every 5 min)
    [*] --> Compiling
    Compiling --> CreatingSnapshot: Job succeeded
    Compiling --> Failed: SourceNotFound, CompileOOMKilled or CompileJobFailed
    CreatingSnapshot --> Succeeded: snapshot ready, build disk deletion requested
    CreatingSnapshot --> Failed: SnapshotFailed (error, not ready after 2 hours)
    Succeeded --> [*]
    Failed --> [*]
```

The `Ready` condition carries the step as its reason. `kubectl get osrmdataset` shows it in the
`REASON` column.

## Conditions

| Condition | Meaning |
| --- | --- |
| `Ready` | `True` once the dataset is built and its VolumeSnapshot is ready. |
| `Finished` | `True` once the dataset reached its end: success, or a failure that is not retried. |

Read them together:

| `Finished` | `Ready` | State |
| --- | --- | --- |
| `False` | `False` | Still building, or waiting for a fix. |
| `True` | `True` | Built. |
| `True` | `False` | Failed for good. Create a new dataset. |

`Finished` always has the same reason as `Ready`.

## Reasons

| Reason | Kind | What it means |
| --- | --- | --- |
| `Compiling` | In progress | The compile Job runs. |
| `CreatingSnapshot` | In progress | Waiting for the VolumeSnapshot. If it reports an error, the message shows it; the error often clears. |
| `Succeeded` | Done | Built. |
| `SourceNotFound` | Final | Geofabrik answered HTTP 404 for this region and date. |
| `CompileOOMKilled` | Final | The compile container hit its memory limit (`spec.job.resources.limits.memory`). |
| `CompileJobFailed` | Final | The Job failed for another reason. The message relays the Job's own reason. |
| `SnapshotFailed` | Final | The VolumeSnapshot still has an error and is not ready 2 hours after it was created. The message shows the error, when there is one. |
| `StorageClassNotFound` | Waits | The StorageClass does not exist. Checked again every 5 minutes. |
| `SnapshotAPIMissing` | Waits | The VolumeSnapshot CRDs are not installed. Checked again every 5 minutes. |
| `SnapshotClassNotFound` | Waits | The VolumeSnapshotClass, or a default one, does not exist. Checked again every 5 minutes. |
| `BuildVolumeConflict`, `CompileJobConflict`, `SnapshotConflict` | Waits | An object with the generated name exists and this dataset does not own it. Remove or rename it. |
| `BuildVolumeInvalid` | Waits | The existing build disk does not match the spec. |
| `BuildVolumeSyncFailed`, `CompileJobSyncFailed`, `SnapshotSyncFailed`, `BuildVolumeCleanupFailed` | Retried | An API call failed. The controller retries with backoff. |

"Final" reasons set `Finished=True`. Nothing retries them. To build again, delete the dataset and
create a new one. A dataset that an `OSRMDeployment` owns is rebuilt when you delete it, as long as
it is still the deployment's target.

## The compile Job

| Setting | Value |
| --- | --- |
| Download | An init container (`curlimages/curl`) downloads `<region>/<name>-<sourceDate>.osm.pbf` and its `.md5` from `https://download.geofabrik.de` and checks the sum. `<name>` is the last part of the region. |
| Compile | `osrm-extract`, then `osrm-contract` for `ch`, or `osrm-partition` and `osrm-customize` for `mld`. Image: `ghcr.io/project-osrm/osrm-backend:<backendVersion>`. |
| Retries | `backoffLimit: 3` for errors that can pass, such as a network error or an HTTP 5xx. From the next release (on `main` now), a retry keeps the download: it skips a `.pbf` that already matches its checksum and resumes a partial one. A new build always downloads again. |
| No retry | An HTTP 404 on the download. An OOM kill against your own memory limit. |
| Not counted | A pod evicted by a drain or a preemption does not count as a failure. |
| Time limit | 24 hours (`activeDeadlineSeconds`). |
| Kept | The Job stays 7 days after it ends. The operator deletes its pods 1 hour after the dataset is finished. The build disk is only released once they are gone, so it is usually billed for about that hour, longer if a pod is slow to terminate. |
| Eviction | The pod has `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"`. |
| Security | Runs as a non-root user, with all capabilities dropped and a read-only root filesystem ([ADR-0005](../adr/0005-pod-security-baseline.md)). |

`spec.job` sets the compile pod's `nodeSelector`, `tolerations` and `resources`. With no `job`, the
pod schedules anywhere and the compile container runs with no requests or limits. The download
container always has its own small fixed requests and limits.

Why a 404 fails at once while a 5xx is retried: [ADR-0004](../adr/0004-job-failure-semantics.md).

To read a failed build, see [Troubleshooting](../operations/troubleshooting.md#a-build-failed).
