# OSRMDeployment

An `OSRMDeployment` is one routing endpoint: one region and one profile, served by a pool of
`osrm-routed` pods behind a ClusterIP Service. It is long-lived: you create it once and edit it.

- It builds the data it serves, as `OSRMDataset` objects ([OSRMDataset](osrmdataset.md)).
- It serves the data, with a Deployment and a Service of its own name.
- It swaps to new data with no downtime, and goes back if the new data does not start.

Short name: `osrmdeploy`. The name must be at most 53 characters.

## Example

```yaml
apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDeployment
metadata:
  name: monaco
spec:
  dataset:                    # what data to build and serve
    region: europe/monaco     # immutable
    profile: car              # immutable, default car
    backendVersion: v6.0.0    # required, "latest" is rejected
    sourceDate: "260815"      # optional pin; unset: see "What an edit does"
    algorithm: ch             # ch (default) or mld
  serving:                    # how to serve it
    replicas: 2               # default 1; 0 scales to zero
    loadMode: heap            # heap (default) or mmap
    probes:                   # optional; see "Serving pods"
      startup: {failureThreshold: 900}   # 2 s x 900 = 30 minutes to load
    resources:
      requests: {cpu: 500m, memory: 1Gi}
      limits: {memory: 4Gi}
  storage:                    # immutable
    storageClassName: csi-hostpath-sc
    snapshotClassName: csi-hostpath-snapclass
    size: 2Gi
  history:
    limit: 1                  # previous datasets kept for rollback, 0 to 3
  swapRetry:
    limit: 3                  # retries of a failed swap, 0 to 10
    interval: 6h              # wait between attempts, 1m to 168h
```

The [sample](../../config/samples/osrm_v1alpha1_osrmdeployment.yaml) shows every optional block with
comments. Every field is in the [API reference](../reference/api.md#osrmdeploymentspec).

## The spec groups

| Group | What it holds |
| --- | --- |
| `spec.dataset` | What data to build: region, profile, source date, backend version, algorithm, and the compile pod settings (`job`). |
| `spec.serving` | How to serve it: replicas, load mode, resources, scheduling, autoscaling, disruption budget, extra `osrm-routed` flags, probe timing. See [Serving pods](serving-pods.md). |
| `spec.storage` | The StorageClass, VolumeSnapshotClass and disk size. See [Storage](storage.md). |
| `spec.upgrade` | An optional schedule to follow new upstream dates. See [Schedule upgrades](../tasks/scheduled-upgrades.md). |
| `spec.history` | How many previous datasets to keep for rollback. See [Roll back](../tasks/rollback.md). |
| `spec.swapRetry` | How a failed swap is retried. See [Recover from a failed swap](../tasks/failed-swaps.md). |

## What an edit does

| You edit | What happens |
| --- | --- |
| `spec.dataset.region`, `spec.dataset.profile` | Rejected. One `OSRMDeployment` serves one region and profile. Create a new one. |
| `spec.storage` | Rejected. Create a new `OSRMDeployment`. |
| `spec.dataset.sourceDate`, `backendVersion`, `algorithm`, `job` | With no `sourceDate`, the deployment takes the newest upstream date. It moves to newer dates on the `spec.upgrade` schedule, and also when you change `backendVersion`: that edit runs an upstream check at once. A new dataset builds while the old one serves. Then the pods swap to it. At `replicas: 0` the pod template moves to it once built, with no swap ([Scale to zero](../tasks/scale-to-zero.md)). See [Upgrade a dataset](../tasks/upgrade-a-dataset.md). |
| `spec.serving.replicas` | The pod count changes. No rebuild. |
| `spec.serving.autoscaling`, `disruptionBudget` | Only the autoscaler or the budget changes. No rollout. |
| Other `spec.serving` fields | The serving Deployment rolls its pods in place. No rebuild and no dataset swap. Each new pod restores its disk again, so the rollout takes as long as a restore. A `probes` edit that changes no resulting value (a field set to its default) rolls nothing. |
| `spec.upgrade`, `spec.history` | No rebuild and no swap by themselves. |
| `spec.swapRetry` | No rebuild. After a failed swap, raising `limit` or shortening `interval` can make a retry due at once. |

## Lifecycle

```mermaid
flowchart LR
    new([Created]) --> build[First dataset builds<br/>Ready=False DatasetNotReady]
    build --> deploy[Pods start<br/>Ready=False Deploying]
    deploy --> serve[Serving<br/>Ready=True]
    serve -->|dataset edit or<br/>new upstream date| swap[New dataset builds,<br/>then pods roll to it<br/>DatasetUpToDate=False]
    swap --> serve
    serve -->|replicas: 0| zero[Scaled to zero<br/>Ready=True ScaledToZero]
    zero -->|replicas above 0| serve
```

There is no `Finished` condition: the resource reconciles for as long as it exists.

## Conditions

| Condition | Question it answers |
| --- | --- |
| `Ready` | Does the serving state match the spec? `True` while pods serve, even an older dataset during a swap. Also `True` at `replicas: 0` (reason `ScaledToZero`) once the operator's serving Deployment is at zero. |
| `DatasetUpToDate` | Do the pods serve the dataset the spec asks for? `False` while a new dataset builds or rolls out, and after a failed swap. |
| `UpstreamTracking` | Only with `spec.upgrade`. Is the scheduled upstream check healthy? |

Every reason is listed on [Conditions and status](../operations/conditions.md).

## What `kubectl get` shows

```text
$ kubectl get osrmdeploy
NAME     READY   DATASETUPTODATE   REASON   REPLICAS   SWAPREASON   REGION          PROFILE   SOURCEDATE   SERVING   AGE
monaco   True    True              Ready    1          UpToDate     europe/monaco   car       260830       260830    5m
```

| Column | Source |
| --- | --- |
| `SOURCEDATE` | `spec.dataset.sourceDate`: the date you asked for. Empty when the deployment follows upstream. |
| `SERVING` | `status.served.sourceDate`: the date the pods run now. |
| `REPLICAS` | `spec.serving.replicas`: the count you or the autoscaler asked for. |
| `SWAPREASON` | The reason of `DatasetUpToDate`. |

`-o wide` adds `TRACKING` (the `UpstreamTracking` reason), `NEXTCHECK` (the next upstream check) and
`PREVIOUS` (the date of the newest kept dataset).
