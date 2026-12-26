# Load modes and algorithm

Two independent choices decide how a deployment routes.

| Field | Values | Kind of edit |
| --- | --- | --- |
| `spec.dataset.algorithm` | `ch` (default), `mld` | Dataset edit: builds a new dataset and swaps to it. |
| `spec.serving.loadMode` | `heap` (default), `mmap` | Serving edit: the pods roll in place. No rebuild. |

The design is in [proposal 0004](../proposals/0004-load-modes-and-algorithm.md).

## Algorithm

The algorithm is fixed when the data is compiled. A compiled dataset holds the data of exactly one
algorithm.

| Value | Name | Compile steps | Good for |
| --- | --- | --- | --- |
| `ch` | Contraction Hierarchies | `osrm-extract`, `osrm-contract` | Large distance matrices (`/table`): CH answers them fastest. |
| `mld` | Multi-Level Dijkstra | `osrm-extract`, `osrm-partition`, `osrm-customize` | Faster preprocessing. The OSRM project [recommends it by default](https://github.com/Project-OSRM/osrm-backend#quick-start), except for very large distance matrices. |

The serving pods pass `--algorithm` from the **dataset** they serve, not from the spec. So during a
swap from `ch` to `mld`, old pods keep `ch` and new pods use `mld`. `status.served.algorithm` shows
the value the pods run.

## Load mode

| Value | What `osrm-routed` does | Memory | Disk |
| --- | --- | --- | --- |
| `heap` | Loads the whole dataset into process memory at start. | About the size of the dataset, per pod. | Read once at start. |
| `mmap` | Maps the data files (`--mmap=true`) instead of loading them. | Page cache, which the kernel can reclaim under pressure. | Read while serving: pages not in cache come from disk. |

- `mmap` needs osrm-backend `v5.23.0` or newer, as the `loadMode` field documentation says.
- `mmap` keeps the disk in the hot path for the life of the pod. Use an SSD-class StorageClass.
  `spec.storage` is immutable, so choose it when you create the `OSRMDeployment`.
- If an `mmap` pod fails to start while old pods are serving, they keep serving and the deployment
  stays `Ready`. With no pod serving, `Ready` is `False`: reason `Deploying` on a first deploy,
  `Unavailable` on a scale-up from zero. The cause is in the new pod's logs and events. The serving Deployment's `Progressing` condition shows
  that the rollout stalled.
- How much memory to request for an `mmap` pod is not measured yet
  ([proposal 0006](../proposals/0006-production-config-surface.md#open-questions-and-future-work)).

## Example

```yaml
spec:
  dataset:
    region: europe/monaco
    backendVersion: v6.0.0
    algorithm: mld
  serving:
    loadMode: mmap
```

## Extra osrm-routed flags

`spec.serving.extraArgs` passes more flags to `osrm-routed`, as given. For example, to raise the
default limit of 100 coordinates per `/table` request:

```yaml
spec:
  serving:
    extraArgs: ["--max-table-size", "8000"]
```

- The operator sets `--algorithm`, `--mmap` and the dataset path itself. The API server rejects
  those, and also flags that are not supported or that the Service and probes rely on: `--memory_file`,
  shared memory, dataset name, port, IP, `--trial`, help and version. Any argument ending in `.osrm`
  is rejected too.
- At most 32 arguments, each at most 256 characters.
- A flag that `osrm-routed` rejects leaves the new pod crash-looping. If old pods are serving, they
  keep serving. With no pod serving, `Ready` is `False`: reason `Deploying` on a first deploy,
  `Unavailable` on a scale-up from zero. The cause is in the new pod's logs and events.
