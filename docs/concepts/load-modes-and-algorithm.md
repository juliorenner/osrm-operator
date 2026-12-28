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

For measurements of both modes, see [Measured results](../operations/measured-results.md).

| Value | What `osrm-routed` does | Memory | Disk |
| --- | --- | --- | --- |
| `heap` | Loads the whole dataset into process memory at start. | In our runs, 64 to 70 % of the compiled data's size in the five larger regions, per pod ([measured](../operations/measured-results.md#heap)). Size the memory from the dataset size and leave headroom. | Read once at start. |
| `mmap` | Maps the data files (`--mmap=true`) instead of loading them. | Page cache, which the kernel can reclaim under pressure. | Read while serving: pages not in cache come from disk. |

- `mmap` needs osrm-backend `v5.23.0` or newer, as the `loadMode` field documentation says.
- `mmap` keeps the disk in the hot path for the life of the pod. In our runs an SSD disk did not
  shorten its cold phase against a balanced disk ([measured](../operations/measured-results.md#disks)).
  Validate disk classes on your own setup.
  `spec.storage` is immutable, so choose it when you create the `OSRMDeployment`.
- An `mmap` pod that fails to start leaves the old pods serving. With no old pod, `Ready` reads
  `Deploying` or `Unavailable` ([Troubleshooting](../operations/troubleshooting.md#pods-are-slow-to-start-or-never-become-ready)).
- The `mmap` memory sizes we tried and how each did, not a sizing recommendation:
  [Measured results](../operations/measured-results.md#less-memory-than-the-data).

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
- A flag that `osrm-routed` rejects leaves the new pod crash-looping, and the old pods serving. With
  no old pod, `Ready` reads `Deploying` or `Unavailable` ([Troubleshooting](../operations/troubleshooting.md#pods-are-slow-to-start-or-never-become-ready)).
