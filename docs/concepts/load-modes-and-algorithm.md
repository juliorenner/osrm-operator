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

## Table size

`osrm-routed` answers a `/table` request of at most 100 coordinates by default, and a larger one
with `TooBig`. `spec.serving.args.maxTableSize` raises that limit:

```yaml
spec:
  serving:
    args:
      maxTableSize: 8000
```

- It becomes `--max-table-size 8000`. Unset, nothing is passed and the default of 100 stays.
- At least 1. A larger table takes more time and memory to answer.
- An edit rolls the serving pods. It never rebuilds or swaps the dataset.

## Extra osrm-routed flags

`spec.serving.args.extra` passes more flags to `osrm-routed`. Each entry is one flag: its long name
without the dashes, and an optional value. For example, to raise the default limit of 100
coordinates per `/match` request:

```yaml
spec:
  serving:
    args:
      extra:
        - name: max-matching-size
          value: "1000"
```

- Each entry becomes `--name=value`, or `--name` with no value, in the order you list them.
- The API server rejects the flags the operator sets or relies on: `threads`, `max-table-size`,
  `algorithm`, `mmap`, `shared-memory`, `dataset-name`, `port`, `ip`, `base`, `trial`, `help` and
  `version`. `osrm-routed` reads the start of a flag name as that flag, so the start of any of
  these is rejected too (`thread`, `algo`), and so is the start of `memory_file`, an old name for
  `mmap` (`memory`).
- For `max-table-size` only the starts from `max-ta` on are rejected. The other limit flags
  (`max-viaroute-size`, `max-trip-size`, `max-matching-size`, `max-nearest-size`,
  `max-alternatives`, `max-matching-radius`) share its start and stay accepted. A shorter start,
  such as `max-t`, matches several flags: `osrm-routed` refuses it, and the new pod does not start.
- At most 32 entries. A name starts with a letter and has lowercase letters, digits and dashes,
  1 to 64 characters. A value, when set, is 1 to 256 characters.
- A flag that takes several values takes one entry per value, with the same name. Any other flag
  given twice stops the pod from starting: `option '--max-matching-size' cannot be specified more than once`.
- `disable-feature-dataset`, with either value, makes the pods fail their health check, so they never
  become ready (seen with osrm-backend v6.0.0).
- The thread count and the table size have their own fields: [Threads](serving-pods.md#threads),
  [Table size](#table-size).
- An edit rolls the serving pods. It never rebuilds or swaps the dataset.
- A flag that `osrm-routed` rejects leaves the new pod crash-looping, and the old pods serving. With
  no old pod, `Ready` reads `Deploying` or `Unavailable` ([Troubleshooting](../operations/troubleshooting.md#pods-are-slow-to-start-or-never-become-ready)).
