# Storage

The operator uses one storage model, called **snapshot per pod**:

1. A dataset is compiled once, onto a temporary **build disk**.
2. The build disk is captured in a **VolumeSnapshot**. Then the build disk is deleted. It is
   freed about one hour later, once the compile pods are gone ([The disks](#the-disks)).
3. Every serving pod gets **its own disk**, restored from that snapshot.

Terms:

| Term | Meaning |
| --- | --- |
| Disk | A PersistentVolumeClaim and the volume behind it. |
| VolumeSnapshot | A Kubernetes object for a point-in-time copy of a disk, taken by the CSI driver. |
| CSI driver | The plugin that creates disks and snapshots for a StorageClass, such as `pd.csi.storage.gke.io`. |

```mermaid
flowchart LR
    subgraph build [Build: once per dataset]
        job[Compile Job] --> bdisk[(Build disk<br/>&lt;dataset&gt;-build)]
    end
    bdisk -->|snapshot| snap[(VolumeSnapshot<br/>&lt;dataset&gt;)]
    bdisk -.->|deleted after the snapshot,<br/>freed about 1 h later| gone([ ])
    snap -->|restore| d1[(Disk of pod 1)]
    snap -->|restore| d2[(Disk of pod 2)]
    snap -->|restore| d3[(Disk of pod 3)]
```

## The disks

| Disk | Created by | Lives until | Size |
| --- | --- | --- | --- |
| Build disk `<dataset>-build` | The OSRMDataset controller, before the compile Job | Deletion is requested when the snapshot is ready or the build fails. Kubernetes releases it once the compile pods are gone: the operator deletes them about one hour later, and a pod slow to terminate delays it further. | `spec.storage.size` |
| VolumeSnapshot `<dataset>` | The OSRMDataset controller, after the compile Job | The `OSRMDataset` is deleted | The compiled data |
| Serving disk, one per pod | Kubernetes, from the pod template ([generic ephemeral volume](https://kubernetes.io/docs/concepts/storage/ephemeral-volumes/#generic-ephemeral-volumes)) | Its pod is deleted | `spec.storage.size` |

- The build disk must hold the downloaded extract and the compiled files at the same time. The
  compile Job deletes the extract before the snapshot, so the snapshot holds only what
  `osrm-routed` reads.
- A serving disk is mounted read-only at `/data`. It belongs to its pod. When the pod goes, the
  disk goes.

## What happens when

| Event | Storage effect |
| --- | --- |
| A new dataset builds | One build disk exists during the build and until the compile pods are deleted, about one hour after it finishes. The served dataset's snapshot stays. |
| Scale up | Each new pod restores a new disk from the snapshot of the dataset in the pod template. |
| Scale down | The removed pods' disks are deleted with them. The snapshot stays. |
| Dataset swap | The Deployment rolls one pod at a time (`maxSurge: 1`, `maxUnavailable: 0`). Each new pod restores a disk from the new snapshot. Each old pod's disk goes with the old pod. During the swap there is one extra pod, so one extra disk. |
| Swap done | The old dataset and its snapshot are kept for rollback, up to `spec.history.limit`. Older ones are deleted. See [Roll back](../tasks/rollback.md). |
| Scale to zero | All serving disks go. The served dataset and its snapshot stay. Datasets no longer needed are still cleaned up, as above zero. See [Scale to zero](../tasks/scale-to-zero.md). |
| Delete the OSRMDeployment | Its datasets, their snapshots and the pods with their disks are deleted. |

When a VolumeSnapshot is deleted, the copy stored by the cloud follows the `deletionPolicy` of its
VolumeSnapshotClass: `Delete` removes it, `Retain` keeps it.

## What the cluster must provide

The operator checks these and reports a named reason when one is missing. It does not install them.

| Requirement | Checked by | Reason when missing |
| --- | --- | --- |
| The StorageClass in `spec.storage.storageClassName` exists | Both controllers | `StorageClassNotFound` |
| The StorageClass binds `volumeBindingMode: WaitForFirstConsumer` | OSRMDeployment, before it creates a dataset | `StorageClassMisconfigured` |
| The `snapshot.storage.k8s.io` CRDs are installed | OSRMDataset | `SnapshotAPIMissing` |
| The snapshot controller runs | Not checked: without it the VolumeSnapshot never becomes ready | Reason stays `CreatingSnapshot` |
| The VolumeSnapshotClass in `spec.storage.snapshotClassName` exists, or, when the field is not set, the cluster has a default class | OSRMDataset | `SnapshotClassNotFound` |
| The CSI driver can take a snapshot and restore a disk from it | Not checked: a failure shows on the VolumeSnapshot or the pod | `SnapshotFailed` if the snapshot still has an error [2 hours after it was created](osrmdataset.md#reasons) (at the first error in `v0.5.0` and earlier), or a pod stuck `Pending` |

Why `WaitForFirstConsumer`: each serving disk is restored where its pod lands. With `Immediate`
binding the disk can be created in a zone the pod cannot reach. A standalone `OSRMDataset` does not
need it, because only serving restores disks.

A default VolumeSnapshotClass is one with the annotation
`snapshot.storage.kubernetes.io/is-default-class: "true"`. The default applies to volumes of the
class's CSI driver only. The operator's check accepts any class with that annotation, whatever its
driver. So a default class for another driver passes the check, and the snapshot fails later:
`SnapshotFailed` once the [deadline](osrmdataset.md#reasons) passes. If your cluster has no class, the Helm chart can create one
([Install](../install.md#a-cluster-with-no-volumesnapshotclass)).

All disks use the access mode `ReadWriteOnce`.

## spec.storage

The same block is on both resources. On an `OSRMDeployment` it is copied into each dataset it
creates.

```yaml
spec:
  storage:
    storageClassName: standard-rwo      # required
    size: 20Gi                          # required: build disk and each serving disk
    snapshotClassName: osrm-snapshots   # optional: leave it out to use the cluster default
```

| Field | Required | Meaning |
| --- | --- | --- |
| `storageClassName` | yes | StorageClass of the build disk and of every serving disk. |
| `size` | yes | Size of the build disk and of each serving disk. |
| `snapshotClassName` | no | VolumeSnapshotClass of the dataset snapshot. Leave it out to use the cluster default. An empty string is not the default: it names a class called `""`. |

**`spec.storage` is immutable.** The API server rejects an edit:

- on an `OSRMDeployment`: "spec.storage is immutable for now; recreate the OSRMDeployment to
  change it",
- on an `OSRMDataset`: the whole spec is immutable.

So choose the StorageClass with care when you create the resource. For example, `mmap` load mode
reads the disk while it serves, so it needs a fast (SSD-class) disk from the start
([Load modes](load-modes-and-algorithm.md)).

## Cost

| What | How many |
| --- | --- |
| Serving disks | One per pod, each of `spec.storage.size`. Cost grows with the pod count. |
| Extra disk during a swap or a rollout | One, while the surge pod runs. |
| Build disk | One per build, until about one hour after the build finishes (see [The disks](#the-disks)). |
| Snapshots | One per dataset that still exists: the served one, up to `spec.history.limit` previous ones (default 1), the target while it builds, rolls out, waits for a swap retry or holds a given-up swap, and built datasets the spec moved off, until the rollout completes. |

To keep fewer snapshots, set `spec.history.limit: 0`. Then a rollback needs a full rebuild.

## Limits to know

- **Restores from one snapshot can be rate-limited by the cloud.** On Google Cloud,
  [the Compute Engine documentation](https://cloud.google.com/compute/docs/disks/restore-snapshot)
  says: "You can create a new zonal or regional disk from a given snapshot at most once every ten
  minutes. If you want to issue a burst of requests to snapshot your disks, you can issue at most 6
  requests in 60 minutes." It also says this limit does not apply to regional disks. Past the limit,
  new pods stay `Pending` until the window allows another restore. The operator keeps restores
  slow on purpose: a rollout adds one pod at a time, and its autoscaler adds at most one pod every
  10 minutes. Other clouds are not covered here.
- **A new pod is slow to start.** It restores a disk and, in `heap` mode, reads the whole dataset
  before it serves. The disk class sets how long that takes. See
  [Disk speed and pod start time](#disk-speed-and-pod-start-time).
- **Every pod pays for a full disk.** There is no shared disk across pods today. Shared storage is
  being considered: see [Roadmap](../design/roadmap.md).

## Disk speed and pod start time

In `heap` mode a serving pod reads the whole dataset from its disk before it answers. So the time
until the pod is ready depends mostly on how fast its disk can read, not on CPU.

- A slower disk class makes a large region take longer to start than a faster one.
- On some clouds the read speed also grows with the disk size. For example, the Google Cloud
  documentation on [disk performance](https://cloud.google.com/compute/docs/disks/performance)
  says: "Persistent Disk performance scales with the size of the disk and with the number of vCPUs
  on your instance." Its per-GiB throughput figures are lower for standard (HDD) disks than for
  balanced or SSD disks.

### The startup window

Each serving pod has a startup window: the startup probe runs every 2 seconds and allows 450
failures, so by default a pod has **15 minutes** to answer its first health check. Raise it with
`spec.serving.probes.startup.failureThreshold` ([Give pods more time to start](../tasks/slow-start.md)).
The probe fields came in `v0.5.0`; in `v0.4.0` the window is fixed at 40 minutes.

| What happens | Effect |
| --- | --- |
| The pod answers within the window | The startup probe passes once. Only then do the liveness and readiness probes start. |
| The pod does not answer within the window | Kubernetes restarts the container. The load starts again from zero. |

So a pod whose load takes longer than the window never becomes ready: each restart begins the same
load again. The rollout deadline of a dataset swap is derived from the same window, plus 5 minutes
for scheduling, disk restore and image pull: 20 minutes by default (45 minutes in `v0.4.0`). A swap
whose pods need longer fails and is reverted ([Recover from a failed swap](../tasks/failed-swaps.md)).

### What to do

- Choose a StorageClass with enough read throughput for the size of the region. `spec.storage` is
  immutable, so this choice is made when you create the resource.
- If a large region starts slowly, or never passes its startup probe, look at the disk class and
  the disk size first. A region that needs more than 15 minutes to load needs a larger
  `spec.serving.probes.startup.failureThreshold`.
- `mmap` mode does not read the files up front. Its startup probe passes almost at once, while its
  page cache is still cold: the first real queries then read from disk. In `mmap` mode the disk
  stays in the hot path for the life of the pod, so it needs a fast disk too
  ([Load modes](load-modes-and-algorithm.md)).

Why this model was chosen over a shared NFS disk or one multi-attach disk:
[Design decisions](../design/decisions.md#one-disk-per-pod-restored-from-a-snapshot) and
[proposal 0002](../proposals/0002-storage-strategy.md).
