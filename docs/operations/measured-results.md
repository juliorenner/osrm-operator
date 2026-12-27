# Measured results: load modes, memory and disks

!!! warning "Indicative numbers, not a benchmark"
    These are the maintainers' own measurements. They ran on one cloud (Google Cloud, GKE), with
    OSRM v6.0.0, the CH algorithm and the car profile, from 2026-12-23 to 2026-12-27. Most cases
    ran once. The numbers are indicative, not a benchmark and not a guarantee. Your data, traffic,
    hardware and cloud will differ, so validate on your own setup before you decide. If you measure
    something different, please [open an issue](https://github.com/juliorenner/osrm-operator/issues).

Use it to choose a load mode, a memory size, a disk class and a snapshot type. Background:
[Load modes and algorithm](../concepts/load-modes-and-algorithm.md), [Storage](../concepts/storage.md).

## The short answer

| Category | Options compared | Winner | What it improves |
| --- | --- | --- | --- |
| [Request latency](#mmap) | `heap`, `mmap` | `heap` in most runs. `mmap` matched or beat it twice: europe at 100 % memory, africa at 50 % in the replay. | Lower p95 once warm. |
| [Time until a pod is ready](#mmap) | `heap`, `mmap` | `mmap` | Ready in 1 to 3 s. `heap` takes 16 s to about 6 min. |
| [Time until a new pod answers fast](#mmap) | `heap`, `mmap` | `heap` | Fast from the first request. `mmap` is ready but cold: its first requests take seconds. |
| [Memory per pod](#mmap) | `heap`; `mmap` at 100 %, 50 % or less of the data | Depends on the region and on how widely the traffic spreads | `heap` holds 64 to 70 % of the data. `mmap` at 100 % needs more. `mmap` at 50 % matched `heap` in africa only. |
| [Start time for `heap`, by disk class](#disks) | HDD, balanced, SSD | SSD | HDD was 3.9 times slower than balanced. SSD was about a third faster in two regions. |
| [Disk class for the `mmap` cold phase](#disks) | balanced, SSD | No winner: SSD did not help | Nothing: the cold phase was as long or longer on SSD. |
| [Time to add a replica](#snapshots-standard-against-image) | standard snapshot, image | Image (small and medium regions only) | Disk created in 1 to 3 s instead of 29 to 239 s. |
| [Adding many replicas at once](#snapshots-standard-against-image) | standard snapshot, image | Image (one run, small disks) | No restore limit hit. All pods ready after 1m59s. |
| [Build time by disk class](#region-sizes-and-build) | `pd-standard`, `pd-balanced` | No difference seen (one run each, no SSD build) | Nothing: 2h26m against 2h29m (south-america). |
| [Two pods of one region on one node](#two-pods-of-one-region-on-one-node) | one node, separate nodes | No memory effect. Separate nodes for availability. | One node loss takes only one pod. |

## Setup

| Item | Value |
| --- | --- |
| OSRM | osrm-backend v6.0.0, algorithm CH, profile car |
| Serving flags | `--threads 10`, `--max-table-size 8000`. In `mmap` runs the memory request equals the limit. |
| Serving nodes | Custom E2, 22 vCPU, 96,256 MB (about 85 GiB allocatable) |
| Build nodes | Custom, 40 vCPU, 266,240 MB (243.7 GiB allocatable). One africa build ran on 30 vCPU. |
| Disks | One disk per pod, restored from a volume snapshot. `pd-balanced` in all runs; `pd-ssd` and zonal `pd-standard` (HDD) where noted. |
| Operator | v0.1.0 to v0.5.1 |
| Loads | A synthetic list of routes from one client; N clients; a replay of a realistic mixed load (routes and distance tables); a synthetic 1,000-stop matrix job. |

Latency is the time OSRM writes in its own log, in ms. The replay is sent as 8 batches called
"replayed days": one batch takes minutes, not 24 hours.

## Region sizes and build

Our own split: **small** central-america, spain; **medium** south-america, germany, africa; **big** asia, europe, north-america.

| Region | Source file | Compiled data | Peak build memory | Build time, apply to ready |
| --- | --- | --- | --- | --- |
| central-america | not stated | not stated | about 2 GiB | 23m27s; 16m39s |
| spain | 1.52 GB | not stated | not measured | not stated |
| germany | 4.9 GB | not stated | not measured | not stated |
| south-america | 4.2 GB | 21.47 GiB | 58.7 GiB (`kubectl top`) | 2h18m50s to 2h29m |
| africa | 7,997,700,570 B | 28.3 GiB | 77.4 and 77.9 GiB (working set) | 3h03m to compile done (30 threads, one run) |
| asia | 16.64 GB | 83.0 GiB | 231.9 GiB (OSRM counter) | 6h31m28s (one run) |
| europe | 35.8 GB | 62.8 GiB | 230.1 GiB (OSRM counter) | 5h14m (one run) |
| north-america | 19.6 GB | 63.66 GiB | 188.0 GiB (OSRM counter) | 5h36m56s (one run) |

- The memory metrics differ by row, as labelled. Do not compare them across rows.
- A build on `pd-standard` was not slower than on `pd-balanced`: 2h26m against 2h29m (south-america, one run each).

## heap

| Region | Limit used in our runs | Memory seen (anon) | Share of the data | Start to ready, `pd-balanced` | Same, `pd-ssd` |
| --- | --- | --- | --- | --- | --- |
| central-america | 2Gi | 1.94 to 2.04 GB (the limit) | n/a | 16 to 20 s | about the same |
| south-america | 17Gi | 14.33 GiB | 67 % | 97 to 115 s; 85 to 101 s | 66 to 70 s |
| africa | 26Gi | 19.7 GiB | 70 % | 2m18s to 2m26s; 125 to 126 s | 1m25s to 1m28s |
| asia | 57Gi | 54.2 GiB | 65 % | 342 to 352 s | not run |
| europe | 42Gi | 39.9 to 40.1 GiB | 64 % | 4m29s; 4m36s | not run |
| north-america | 45Gi | 40.47 GiB | 64 % | 4m21s to 4m30s | not run |

- The limits are the ones we ran, not recommendations. We did not search for the smallest limit that works.
- `heap` held 64 to 70 % of the compiled data size in the five larger regions.
- It is fast from the first request. p95 of the first 100 requests on a fresh pod: 12.6 to 41.7 ms.
- `heap` still maps one index file. An area never asked before reads the disk once.
- OSRM starts one thread per node CPU by default. On a 22-CPU node the 2Gi central-america pod was
  OOM-killed (3 runs). With `--threads 10` it fit, with 1 to 4 % headroom.

## mmap

### Ready in seconds, but cold

An `mmap` pod is ready 1 to 3 s after its container starts, in every region and at every memory
size. Its first requests then read from disk. Memory = 100 % of the data, one client, fresh pod, one run each:

| Region (memory) | First 100 p95, `mmap` / `heap` | Slowest first request | Cold phase (until p95 is within 20 % of warm) | Warm p95, `mmap` / `heap` |
| --- | --- | --- | --- | --- |
| central-america (2Gi) | 928 / 13.5 | 6.3 s | not computed | 10.80 / 10.29 |
| south-america (22Gi) | 4,269 / 33.9 | 19.1 s | 361 s (`heap`: 33 s) | 29.2 / 24.2 |
| africa (29Gi) | 6,660 / 41.7 | 16.3 s | 236 s (`heap`: 91 s) | 32.4 / 25.6 |
| asia (83Gi) | 10,701 / 27.4 | 24.4 s | never settled in 499 s | 37.0 / 27.8 (sequential routes) |
| europe (64Gi) | 5,850 / 17.9 | 16.8 s | not reached in 526 s | 8.11 / 9.28 |
| north-america (64Gi) | 5,742 / 12.6 | 16.8 s | not reached in 11m18s | 13.47 / 7.52 |

- At 100 %, `mmap` needs more memory than `heap` in every region but central-america: the files are bigger than what `heap` holds.

### Less memory than the data

Replay, 8 replayed days, a fresh pod per size, one run per size, v0.3.1. Cell: route p95 in ms
(share of requests slower than 1 s). `heap` rows are the same test; other `heap` days were not run.

| Region, size | Day 1 (cold) | Day 8 |
| --- | --- | --- |
| africa `heap` 26Gi | not run | 5.8 (0 %) |
| africa `mmap` 50 % (14Gi) | 38.7 (0.30 %) | 4.0 (0 %) |
| africa `mmap` 30 % (8.5Gi) | 109 (0.42 %) | not run (day 3: 270 (0.53 %), run cut) |
| asia `heap` 57Gi | 29.4 (0.17 %) | 29.9 (0 %) |
| asia `mmap` 50 % (42Gi) | 3,098 (10.5 %) | 327 (0.6 %) |
| asia `mmap` 30 % (25Gi) | 2,748 (9.8 %) | 277 (0.85 %) |
| asia `mmap` 25 % (21Gi) | 3,360 (11.0 %) | 1,221 (3.6 %) |
| europe `heap` 42Gi, separate run at a lower load | 42.9 (0 %) | 42.2 (0 %) |
| europe `heap` 42Gi, at the speed of the `mmap` days (CPU-bound) | 125.6 (0 %) | 118.4 (0 %) |
| europe `mmap` 50 % (32Gi) | 2,698 (12.4 %) | 465 (1.1 %) |
| europe `mmap` 30 % (19Gi) | 3,889 (15.9 %) | 2,873 (10.2 %) |
| europe `mmap` 25 % (16Gi) | 3,892 (14.8 %) | 4,222 (14.8 %) |
| north-america `heap` 45Gi | not run | 49.2 (0.13 %) |
| north-america `mmap` 50 % (32Gi) | 5,399 (17.7 %) | 1,225 (5.8 %) |
| north-america `mmap` 30 % (19Gi) | 6,285 (25.8 %) | 3,991 (23.1 %) |
| north-america `mmap` 25 % (16Gi) | 6,210 (27.6 %) | 4,622 (28.4 %) |

- **africa (medium):** 50 % equals `heap` from day 2.
- **asia (big):** 50 % reaches about 0.1 s from day 4 (day 7: 102), about 3 to 4 times `heap`. Day 8 rose again.
- **europe and north-america (big):** 50 % stays far from `heap`.
- **25 to 30 %:** not usable in any replay.

Read with care:

- The exact points are synthetic. Spreading them wide likely overstates the memory `mmap` needs.
- The asia, europe and north-america replays repeated most requests. Repeats hit a warm cache, so
  `mmap` looks better there than it would.
- One run per size.
- Other test pods shared the nodes. The effect is not confirmed.

### A fresh pod that takes a mixed load at once

A new `mmap` pod with a cold cache gets requests that fail or wait. With the probes up to v0.3.0,
liveness restarted the pod in most runs (south-america, africa, asia). central-america had no
errors and equalled `heap` after about 3 minutes. From v0.3.1 on, none of 9 asia pods
restarted; other regions were not run on v0.3.1. asia at 100 % and at 50 % memory came within 20 % of `heap` after 7 and 10.5 minutes.
The error share depends on the load level, which we do not publish. Do not rank the runs by it.

### After a restart

- A container restarted in place keeps its disk and page cache. Its second start was warm (africa).
- A replaced pod gets a new disk and starts cold again. On replay day 8, a new pod against the
  warm pod, route p95: europe 30 % 5,153 against 2,873; north-america 30 % 5,178 against 3,991
  (one run each).

## What breaks first when pushed

- **`heap`, small pod: memory.** central-america at 2Gi is full from the start. Under a heavy mixed
  load it was OOM-killed.
- **`heap`, other regions: CPU.** At its CPU limit the pod is throttled and the probes wait behind
  requests. With the probes from v0.3.1 on, the pod left the Service for a while but did not restart.
- **`mmap`: the cold page cache first,** then CPU, like `heap`.
- **`mmap` with too little memory: disk reads.** The pod re-reads the disk all the time. Requests
  wait on the disk, not on CPU.
- **The `mmap` cache is not protected by the pod's limit.** It shrank while other pods started on
  the node, with no limit hit. The cause is not confirmed.

## Disks

HDD against balanced: `heap`, south-america, 200Gi disks, only the disk class changed, 3 runs per class.

| | `pd-balanced` | zonal `pd-standard` (HDD) |
| --- | --- | --- |
| Start to ready | 101, 86, 85 s (mean 91) | 406, 321, 335 s (mean 354): 3.9 times slower |

SSD against balanced:

| | central-america | south-america (50Gi) | africa (64Gi) |
| --- | --- | --- | --- |
| `heap` load, SSD / balanced | about the same | 66 to 70 s / 97 to 115 s | 1m25s to 1m28s / 2m18s to 2m26s |
| `mmap` first 100 p95, SSD / balanced | 774 / 928 | 5,100 / 4,269 | 7,539 / 6,660 |
| `mmap` cold phase, SSD / balanced | about the same | 2,110 / 1,380 requests | 262 s / 236 s |

- SSD speeds up the `heap` load only. It did not shorten the `mmap` cold phase. Likely reason: a
  disk restored from a snapshot is filled lazily, so first reads are slow on both classes.
- Disk creation time varied from run to run, not by class. Disk size was never tested alone.

## Snapshots: standard against image

Image results cover small and medium regions only. A big region restored from an image is not
measured yet, and neither is an africa restore from an image. v0.5.0.

| | Standard snapshot | Image |
| --- | --- | --- |
| Disk create per new replica, spain (5 runs) | 29 to 39 s | 1 to 3 s |
| Disk create, germany (5 runs) | 47 to 239 s | 1 to 2 s |
| Disk create to ready, median | spain 59 s; germany 89 s | spain 25 s; germany 40 s |
| First restore from a new source | spain 29 s; germany 52 s | spain 17 s; germany 84 s |
| 1 to 12 replicas at once, one zone, 15Gi disks (one run) | 6 disks at once, then one every 10.4 min; 77 disk requests refused; last pod ready after 53m25s | 11 disks at once; 0 refused; all ready after 1m59s |
| Build-side snapshot step | central-america 103 s; spain 71 s; germany 8m39s | central-america 56 s, 72 s; spain 71 s; germany 129 s |
| Stored size | spain 3,460,145,344 B; germany 9,813,073,024 B | spain 3,460,272,000 B; germany 9,812,183,424 B |

- The map load after the restore does not change with the type. An image is deleted with its dataset within seconds.
- The first restore from a new image was not faster in germany: 84 s against 52 s.
- **Slow images.** Before v0.5.1, an image that took longer than about 5 minutes failed the
  dataset (africa). v0.5.1 waits ([Version notes](../install.md#version-notes)). This has not yet been seen on
  a build that crosses that time.
- To use images on Google Cloud, set `snapshot-type: images` in the parameters of the
  VolumeSnapshotClass ([Google's documentation](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/persistent-volumes/backup-pd-volume-snapshots)).
  The Helm chart passes it with `snapshotClass.parameters`.

## Two pods of one region on one node

africa, `heap` 26Gi and `mmap` 29Gi, under a mixed load, one node against separate nodes.

| Check | Result |
| --- | --- |
| Shared disk or memory | None: each pod has its own disk |
| Survivor's memory when the other pod is replaced (12 times) | The same on one node and on separate nodes |
| 3 `heap` copies on one 85 GiB node (2 serving + 1 rollout surge) | Free memory never under 32.9 GiB; no OOM or eviction |

With one disk per pod, two pods on one node is an availability risk (one node loss takes both), not
a memory one.

## Not measured

- Disk size alone; `pd-standard` outside south-america or with `mmap`; SSD on asia, europe, north-america.
- `mmap` sizes between 50 % and 100 %; the smallest that works for europe and north-america; a replay on central-america and south-america.
- A warm-up step for `mmap` before ready; `mmap` under a mixed load on v0.3.1 outside asia.
- The smallest `heap` limit that works; other thread counts; image restore for a big region; the restore limit in a second zone or during a rollout.
- Real 24-hour behaviour; repeated runs; the MLD algorithm, other profiles, other OSRM versions, other clouds.
