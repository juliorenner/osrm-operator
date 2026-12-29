# Architecture

The operator has two custom resources and one controller for each. One manager process runs both
controllers.

| Resource | What it is | Lifetime |
| --- | --- | --- |
| `OSRMDeployment` | One routing endpoint: one region and one profile, served by a pool of pods. | Long-lived. You create it and edit it. |
| `OSRMDataset` | One build of the map data. | One-shot. Its spec never changes. The `OSRMDeployment` creates one per build. |

You normally create only `OSRMDeployment` objects. An `OSRMDataset` can also be created on its own,
but then nothing serves it.

## What each controller creates

```mermaid
flowchart TD
    user([You]) -->|apply| dep[OSRMDeployment]
    dep -->|creates one per build| ds[OSRMDataset]
    dep -->|owns| serving
    ds -->|owns| build

    subgraph build [Build: runs once per dataset]
        job[Compile Job] -->|writes| pvc[(Build volume<br/>deleted after the snapshot)]
        pvc -->|snapshot| snap[(VolumeSnapshot<br/>compiled data)]
    end

    subgraph serving [Serving]
        svc[Service<br/>ClusterIP, port 80] -->|routes to| pods[Deployment<br/>osrm-routed pods]
        hpa[HorizontalPodAutoscaler<br/>optional]
        pdb[PodDisruptionBudget<br/>optional] -.->|protects| pods
    end

    hpa -.->|scales| dep
    pods -->|each pod restores its own disk from| snap
```

| Controller | Creates and owns | Named |
| --- | --- | --- |
| OSRMDataset | Build PersistentVolumeClaim | `<dataset>-build` |
| | Compile Job | `<dataset>-compile` |
| | VolumeSnapshot | `<dataset>` |
| OSRMDeployment | OSRMDataset | `<deployment>-<hash>` |
| | Deployment (the serving pods) | `<deployment>` |
| | Service | `<deployment>` |
| | HorizontalPodAutoscaler, when `spec.serving.autoscaling` is set | `<deployment>` |
| | PodDisruptionBudget, when `spec.serving.disruptionBudget` is set | `<deployment>` |

Every object carries an owner reference to the resource that created it. Deleting the resource
deletes what it owns, through Kubernetes garbage collection. There are no finalizers
([ADR-0009](../adr/0009-lifecycle-and-cleanup.md)).

The autoscaler scales the `OSRMDeployment` through its scale subresource, not the serving
Deployment. So `spec.serving.replicas` has one writer at a time: you or the autoscaler.

## The OSRMDataset controller

One pass of the controller walks these steps. It stops at the first step that is not done yet.

```mermaid
flowchart LR
    pre[Check StorageClass,<br/>snapshot API and<br/>VolumeSnapshotClass] --> pvc[Create the<br/>build volume]
    pvc --> job[Run the<br/>compile Job]
    job --> snap[Take the<br/>VolumeSnapshot]
    snap --> clean[Delete the<br/>build volume]
    clean --> done([Ready=True<br/>Finished=True])
```

1. **Check the prerequisites.** The StorageClass, the snapshot API and the VolumeSnapshotClass must
   exist. If one is missing, the dataset reports it and checks again every 5 minutes.
2. **Create the build volume.** A PersistentVolumeClaim of `spec.storage.size`.
3. **Run the compile Job.** An init container downloads the dated extract from Geofabrik and checks
   its MD5 sum. The main container runs `osrm-extract`, then `osrm-contract` (CH) or
   `osrm-partition` and `osrm-customize` (MLD).
4. **Take the snapshot.** It waits until the VolumeSnapshot is ready to use.
5. **Delete the build volume.** The data now lives in the snapshot.

A finished dataset never runs again. A failed build is not retried by editing: the spec is
immutable. See [OSRMDataset](osrmdataset.md).

## The OSRMDeployment controller

One pass has five steps.

| Step | What it does |
| --- | --- |
| 1. Source date | Decides which map date to build: the `sourceDate` you set, or the newest date the upstream check found. Runs the scheduled check when one is due. |
| 2. Target dataset | Checks the StorageClass. Gets or creates the `OSRMDataset` for the current spec, under a name derived from the spec. |
| 3. Serving | Decides which dataset the pods should run. Applies the Deployment, the Service, and the optional autoscaler and disruption budget. |
| 4. Status | Records the served dataset, the conditions and the swap state. |
| 5. Clean up | Deletes the datasets it no longer needs, keeping the history for rollback. |

The dataset name is `<deployment>-<hash>`, with the deployment part cut to 42 characters. The hash covers every field that defines the data:
region, profile, source date, backend version, algorithm and the build Job settings. The same
inputs always give the same name, so a repeated pass never starts a second build. On a
deployment that follows upstream, the source date in the hash is the tracked one.

## From a dataset to a serving pod

```mermaid
sequenceDiagram
    participant D as OSRMDeployment controller
    participant DS as OSRMDataset controller
    participant K as Kubernetes
    D->>K: create OSRMDataset monaco-<hash>
    DS->>K: create build volume and compile Job
    K-->>DS: Job succeeded
    DS->>K: create VolumeSnapshot, wait until ready
    DS->>K: delete build volume
    DS-->>D: dataset Ready=True
    D->>K: apply Deployment whose pod template restores from the snapshot
    K->>K: each new pod gets its own disk, restored from the snapshot
    K-->>D: rollout complete
    D->>D: status.served = monaco-<hash>
```

Each serving pod mounts its disk read-only at `/data` and runs `osrm-routed` with:

- the image `ghcr.io/project-osrm/osrm-backend:<version>` of the **dataset**, not of the spec,
- `--algorithm` of the **dataset**,
- `--mmap=true` when `spec.serving.loadMode` is `mmap`,
- `--threads` from `spec.serving.args.threads` or the CPU limit ([Threads](serving-pods.md#threads)),
- `--max-table-size` from `spec.serving.args.maxTableSize`, when set ([Table size](load-modes-and-algorithm.md#table-size)),
- your `spec.serving.args.extra`.

The version and the algorithm come from the dataset because compiled OSRM data only loads with the
engine and the algorithm that built it. During a swap, old pods keep the old values and new pods get
the new ones.

## How an upgrade becomes a swap

```mermaid
flowchart LR
    edit[A dataset field changes,<br/>or the schedule finds a newer date] --> build[A new OSRMDataset builds.<br/>The old one keeps serving.]
    build --> roll[The Deployment rolls<br/>one new pod at a time]
    roll --> ok{New pods ready<br/>in time?}
    ok -->|yes| done[status.served moves.<br/>The old dataset is kept<br/>for rollback, up to<br/>spec.history.limit.]
    ok -->|no| revert[Pods go back to the<br/>old dataset. A retry is<br/>planned if one is left.]
```

Details: [Upgrade a dataset](../tasks/upgrade-a-dataset.md) and
[Recover from a failed swap](../tasks/failed-swaps.md).

## What the operator does not do

- It does not expose the service outside the cluster. It stops at the ClusterIP Service
  ([ADR-0010](../adr/0010-exposure-stops-at-the-service.md)).
- It does not install the snapshot stack or create StorageClasses.
- It does not change a finished dataset. A new build is always a new `OSRMDataset`.
