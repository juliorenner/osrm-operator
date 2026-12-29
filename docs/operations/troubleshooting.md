# Troubleshooting

Start with the conditions. Their messages name the cause and, most of the time, the fix.

```bash
kubectl get osrmdeployment <name> -o wide
kubectl describe osrmdeployment <name>     # conditions and warning events
kubectl get osrmdataset                    # every build, with its REASON
```

The reasons are listed on [Conditions and status](conditions.md).

## A build failed

`kubectl get osrmdataset` shows `FINISHED=True` and a failure `REASON`. On the `OSRMDeployment`,
`DatasetUpToDate` reads `TargetDatasetFailed` (or `Ready` reads `DatasetFailed` on a first build),
and the message relays the dataset's reason.

1. Read the dataset's message:

    ```bash
    kubectl describe osrmdataset <dataset>
    ```

    For `CompileJobFailed` it relays the Job's own reason, for example `BackoffLimitExceeded` or
    `DeadlineExceeded`.

2. Read the compile logs. The Job is `<dataset>-compile`. The operator deletes its pods about one
   hour after the dataset finishes, so read the logs soon:

    ```bash
    kubectl logs job/<dataset>-compile -c download   # the Geofabrik download
    kubectl logs job/<dataset>-compile -c compile    # osrm-extract and the next steps
    ```

    The `download` log shows how much has arrived once a minute while the extract downloads, such
    as `downloading africa-261226.osm.pbf: 3.8 GB`, so a slow download does not look stuck. A
    download shorter than a minute shows no such line.

    After that hour, the Job itself stays for 7 days: `kubectl describe job <dataset>-compile`.

3. Fix the cause, by reason:

| Reason | Cause | Fix |
| --- | --- | --- |
| `SourceNotFound` | Geofabrik has no extract for this region and date (HTTP 404). Geofabrik keeps daily extracts about a week, first-of-month extracts a few months, and 1 January extracts for years. | Use a date that exists, or check the region path on [download.geofabrik.de](https://download.geofabrik.de/). |
| `CompileOOMKilled` | The compile container hit its memory limit. | Raise `spec.dataset.job.resources.limits.memory` on the `OSRMDeployment`. |
| `CompileJobFailed` | Retries ran out, or the 24-hour limit passed. | Read the logs. Check the node has enough memory and the disk is big enough. |
| `SnapshotFailed` | The VolumeSnapshot still had an error [2 hours](../concepts/osrmdataset.md#reasons) after it was created. In `v0.5.0` and earlier, the first error fails the build. | Read the error in the message, if it has one, then `kubectl describe volumesnapshot <dataset>`. |

A failed dataset is never built again. On an `OSRMDeployment`, a fix in `spec.dataset` gives a new
dataset name, so a new build starts. The failed dataset stays until the target moves on, so you can
inspect it. A standalone `OSRMDataset` must be deleted and created again.

## A dataset waits and does not build

| Reason | Fix |
| --- | --- |
| `StorageClassNotFound` | Create the StorageClass, or recreate the resource with an existing one. |
| `SnapshotAPIMissing` | Install the VolumeSnapshot CRDs and the snapshot controller. |
| `SnapshotClassNotFound` | Create the VolumeSnapshotClass the spec names, or, when `snapshotClassName` is not set, mark a class as the default. `spec.storage` is immutable, so naming another class means recreating the resource. The Helm chart can create one ([Install](../install.md#a-cluster-with-no-volumesnapshotclass)). |
| `BuildVolumeConflict`, `CompileJobConflict`, `SnapshotConflict` | An object with the generated name exists and the dataset does not own it. Remove or rename it. |
| `BuildVolumeInvalid` | The existing build disk does not match the spec. See [OSRMDataset reasons](../concepts/osrmdataset.md#reasons). |
| `StorageClassMisconfigured` (on the OSRMDeployment) | Use a StorageClass with `volumeBindingMode: WaitForFirstConsumer`. `spec.storage` is immutable, so recreate the `OSRMDeployment`. |

The operator checks these again every 5 minutes. No edit is needed once the cluster is fixed.

## Pods are slow to start, or never become ready

- **The disk is slow.** In `heap` mode a pod reads the whole dataset before it answers. A pod has
  15 minutes by default; after that it is restarted and the load begins
  again. Raise `spec.serving.probes.startup.failureThreshold`
  ([Give pods more time to start](../tasks/slow-start.md)). See
  [Disk speed and pod start time](../concepts/storage.md#disk-speed-and-pod-start-time).
- **The pod is `Pending`.** Check `kubectl describe pod`. Common causes: no node with enough memory
  or CPU, a `nodeSelector` or toleration that matches no node, a disk restore limit of the cloud
  ([Storage limits](../concepts/storage.md#limits-to-know)), or a PriorityClass that does not exist.
- **The pod is OOM-killed.** In `heap` mode `limits.memory` must be above the dataset's size in
  memory. Raise `spec.serving.resources.limits.memory`.
- **No new pod is created at all.** A ResourceQuota, an admission policy or a pod-security rule
  refuses it. The swap is not reverted: the old pods keep serving, and the rollout goes on by itself
  once the block is lifted. The `DatasetUpToDate` message (or `Ready`, outside a swap) relays the
  Deployment's replica failure, for example `FailedCreate: … exceeded quota …`.
- **The pod crash-loops right away.** A flag in `spec.serving.args.extra` may be rejected by
  `osrm-routed`. Read the new pod's logs and events. The serving Deployment's `Progressing`
  condition only shows that the rollout stalled.
- **The pod runs, but never becomes ready: its health check fails with `DisabledDataset_NameData`.**
  The health check needs the name data that `disable-feature-dataset` turns off. Remove
  `disable-feature-dataset` from `spec.serving.args.extra`.

During a swap the old pods keep serving through all of this. If the rollout makes no progress for
the progress deadline (20 minutes by default; in practice, a new pod is not
ready within that time), the swap is reverted ([Recover from a failed swap](../tasks/failed-swaps.md)).

## A request gets TooBig

`osrm-routed` caps the coordinates of one request, 100 by default for `/table`, `/trip` and
`/match`. A `/table` request over the cap gets `TooBig`: raise `spec.serving.args.maxTableSize`
([Table size](../concepts/load-modes-and-algorithm.md#table-size)). For the other caps, pass the
flag in `spec.serving.args.extra`, with a value: `{name: max-matching-size, value: "1000"}` for
`/match`, `{name: max-trip-size, value: "1000"}` for `/trip`. Either edit rolls the serving pods,
with no rebuild.

## An upstream check failed

`UpstreamTracking` (or, before the first build, `Ready`) reads `UpstreamCheckFailed`, and the
message names the failure. Serving is not touched. A failed check runs again every 5 minutes for
up to an hour, unless no dated extract was found at all. A timeout, a 5xx or a 429 from Geofabrik
is also asked again a few times before the check fails. If
it keeps failing, check that the manager can reach `download.geofabrik.de` on port 443. See
[Schedule upgrades](../tasks/scheduled-upgrades.md#when-a-check-fails).

## A swap failed

See [Recover from a failed swap](../tasks/failed-swaps.md#find-the-cause).

## Ready is False with a Conflict reason

An object already has a name the operator wants to use, and the operator does not own it. It never
takes over such an object. Remove or rename the other object. The operator checks again every
5 minutes.

## The manager does not start

- Without the VolumeSnapshot CRDs the manager cannot start. Install the snapshot stack first.
- Check the manager logs:

    ```bash
    kubectl logs -n osrm-operator-system deployment/osrm-operator-controller-manager
    ```

    The Deployment name depends on your Helm release name. `kubectl get deploy -n <namespace>` lists it.

- A `forbidden` error in the logs means the manager lacks a permission. With `watchNamespace` set,
  the operator only sees resources in that namespace.
