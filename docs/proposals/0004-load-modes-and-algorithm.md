# Proposal 0004 — Serving load modes and routing algorithm

|                          |                                                                                              |
| ------------------------ | -------------------------------------------------------------------------------------------- |
| **Status**               | Adopted (implemented; see the tracking issue #44)                                            |
| **Authors**              | @juliorenner                                                                                 |
| **Created**              | 2026-09-05                                                                                   |
| **Supersedes (in part)** | [Proposal 0001](./0001-osrm-operator.md) — "OSRM data load modes" `loadMode` sketch and the `algorithm` reservation |

> **This proposal is the design-of-record for how an `OSRMDeployment` selects its OSRM serving
> model.** Proposal 0001 anticipated both knobs — a `loadMode` (`heap` | `mmap` | `sharedMemory`)
> and an `algorithm` field "reserved for MLD" — and proposal 0002 locked snapshot-per-pod storage
> specifically so `mmap` would stay possible. This document firms both up against the shipped
> `OSRMDeployment` API (proposal 0003) and the ADRs, and narrows them: two load modes, not three, and
> the algorithm as an ordinary dataset-definition edit rather than an immutable identity field.
> Every claim about `osrm-routed` behavior below was verified against the
> `ghcr.io/project-osrm/osrm-backend:v6.0.0` image under the operator's pod security baseline.

## Summary

Two independent knobs, one per spec group:

- **`spec.dataset.algorithm`** — `ch` (default) | `mld`. The routing algorithm the dataset is
  compiled for. It is a **dataset-definition** edit (proposal 0003's first class): it joins the
  dataset identity hash, so an edit builds a new dataset and safe-swaps to it. The compile Job runs
  `osrm-extract` → `osrm-contract` for `ch` and `osrm-extract` → `osrm-partition` →
  `osrm-customize` for `mld`. Serving pods pass `--algorithm` from the *served dataset's* value —
  never the deployment's desired value — mirroring how `backendVersion` already works, and the
  effective value is surfaced as `status.served.algorithm`.
- **`spec.serving.loadMode`** — `heap` (default) | `mmap`. How `osrm-routed` holds the data. It is a
  **serving-config** edit: the serving Deployment rolls in place (no rebuild, no swap). `mmap` adds
  `--mmap` to the serve command and nothing else — no `osrm-datastore`, no extra process.

`sharedMemory` is **not** in the API. Proposal 0001 kept it "in the enum for the future"; this
proposal drops the reservation because an admission-accepted value the operator does not implement
is a trap, and adding an enum value later is a non-breaking change.

## Table of contents

- [Motivation](#motivation)
- [Goals and non-goals](#goals-and-non-goals)
- [API](#api)
- [Compile pipeline](#compile-pipeline)
- [Serving](#serving)
- [Edit classes and dataset identity](#edit-classes-and-dataset-identity)
- [Compatibility and rollout](#compatibility-and-rollout)
- [Alternatives considered](#alternatives-considered)
- [Impact on proposals 0001 and 0003](#impact-on-proposals-0001-and-0003)
- [Open questions and future work](#open-questions-and-future-work)
- [Verification record](#verification-record)

---

## Motivation

The operator hardcodes both dimensions today: every dataset is contracted for CH and every serving
pod loads the whole dataset into process RAM. Both are the right defaults and the wrong
*only* options.

- **Memory cost is per pod and roughly the dataset size in heap mode.** A continent-scale dataset
  reserves tens of GiB per replica before it serves a single request. `osrm-routed --mmap` maps the
  files instead ("Map datafiles directly, do not use any additional memory" — its own `--help`),
  so committed RAM drops to whatever the kernel keeps in page cache, and that cache is reclaimable
  under pressure. For workloads that tolerate some paging, this is the single largest cost lever the
  operator can offer, and proposal 0002 already paid for it by choosing per-pod block storage.
- **CH makes every rebuild a full contraction.** Contraction is the expensive preprocessing step and
  must be redone for any weight change. MLD replaces it with a one-time partition plus a cheap
  customize step, which is also the path OSRM uses for traffic and weight updates. Making the
  algorithm selectable is the prerequisite for any future update-without-full-rebuild feature, and
  costs one field now.
- **The choice is per deployment, not per cluster.** A latency-sensitive matrix workload wants CH
  and heap; a cost-sensitive low-QPS region wants mmap and may want MLD. That is exactly the kind of
  trade-off proposal 0001 said "belongs in the spec rather than being hardcoded".
- **Upstream now recommends MLD by default** "except for special use cases such as very large
  distance matrices where CH is still a better fit" (osrm-backend README). The operator keeps `ch`
  as its default because that is today's behavior and because its first workload is matrix-heavy,
  but an operator that cannot follow the upstream default is missing a basic knob.

## Goals and non-goals

**Goals**

- Select the load mode and the algorithm per `OSRMDeployment`, with defaults equal to today's
  behavior, so existing manifests are unaffected.
- A load-mode change rolls the serving pods in place and never triggers a build.
- An algorithm change is a normal dataset-definition edit: build the new dataset, safe-swap to it,
  fall back on a stalled rollout — all existing machinery, no new lifecycle.
- Existing datasets keep their byte-identical names when the operator upgrades (the hash rule from
  proposal 0003's scheduling pair applies again).
- Serving pods always run with the algorithm the served dataset was actually compiled for.

**Non-goals**

- `sharedMemory` mode (`osrm-datastore` loader sharing `/dev/shm` with the server). Deprioritized
  in proposal 0001 for reasons that still hold: its benefit is node-local and only pays off when
  packing several servers per node, which the one-server-per-pod model does not do.
- Traffic and weight updates (`osrm-customize --segment-speed-file`, re-customize without
  re-extract). MLD enables it; it is its own proposal.
- Memory sizing policy or `spec.serving.resources`. Slice 6 (production config surface) owns
  resources; this proposal only records the guidance mmap mode changes.
- Page-cache pre-warming for mmap pods. Proposal 0002 already positions pre-warm as a user-side
  init container once pod-template customization exists.
- Other `osrm-routed` memory or limit knobs (`--disable-feature-dataset`, `--max-table-size`).
  Slice 6 candidates.

## API

```yaml
apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDeployment
spec:
  dataset:
    region: europe/monaco
    profile: car
    backendVersion: v6.0.0
    sourceDate: "260815"
    algorithm: mld        # ch (default) | mld — dataset-definition edit: rebuild + safe swap
  serving:
    replicas: 2
    loadMode: mmap        # heap (default) | mmap — serving-config edit: rolls in place
  storage: {...}
status:
  served:
    dataset: monaco-3f9c2a1b7e
    sourceDate: "260815"
    backendVersion: v6.0.0
    algorithm: mld        # effective, lags spec.dataset.algorithm through a swap
```

`OSRMDataset` gains the mirror field `spec.algorithm` (same enum, same default), immutable with
the rest of its spec (ADR-0003). The `OSRMDeployment` reconciler copies it when it mints the target
dataset, exactly as it copies `backendVersion` and the scheduling pair.

**Validation.**

- Both fields are closed enums with a CRD default, so an unset field on an existing object reads
  as today's behavior.
- `algorithm` is deliberately **not** CEL-immutable, unlike `region` and `profile`. Those two are
  the endpoint's identity: a `car` endpoint that becomes a `bicycle` endpoint is a different service.
  The algorithm changes how routes are computed, not which routes the endpoint answers, so a change
  is a rebuild-and-swap like a `backendVersion` bump, not a recreate.
- No cross-field rule couples the two knobs. Heap and mmap both work with CH and MLD (see
  [Verification record](#verification-record)).

**Printcolumns.** None added. `kubectl get` already shows more columns than fit comfortably; the
effective algorithm is one `-o jsonpath='{.status.served.algorithm}'` away.

## Compile pipeline

The compile container script branches on an `ALGORITHM` environment variable, alongside the
existing `REGION`, `PROFILE` and `SOURCE_DATE`:

```sh
osrm-extract -p "/opt/${PROFILE}.lua" "${PBF}"
case "${ALGORITHM}" in
  mld) osrm-partition "${BASENAME}.osrm"
       osrm-customize "${BASENAME}.osrm" ;;
  *)   osrm-contract  "${BASENAME}.osrm" ;;
esac
```

Neither `osrm-partition` nor `osrm-customize` needs flags for a first build (every option on both
tools is optional). Partition writes `.osrm.partition` and `.osrm.cells`; customize writes
`.osrm.mldgr` and `.osrm.cell_metrics`; contract writes `.osrm.hsgr`. All land in the same `/data`
build PVC, so the storage, snapshot and cleanup pipeline is unchanged.

**One dataset, one algorithm.** `osrm-partition` deletes an existing `.osrm.hsgr` (CH graph) and
warns that `osrm-contract` must be re-run afterwards. The two output sets cannot be maintained
together by running the tools in sequence, and even where the files coexist the operator would
have no way to know which one is current. The compiled dataset is therefore algorithm-specific
by construction, which is why the algorithm is part of the dataset identity and not a serving flag.

**Resources.** The compile Job carries no resource requests or limits today, so nothing changes
here. MLD's partition step is memory-heavy in its own right; when compile sizing becomes
configurable it should be allowed to vary by algorithm.

## Serving

The serve command becomes:

```text
osrm-routed --algorithm <served dataset's algorithm> [--mmap=true] /data/<region-leaf>-<sourceDate>.osrm
```

- **`--algorithm` comes from the `OSRMDataset`, not from `spec.dataset.algorithm`.** During a swap
  the old ReplicaSet serves the old dataset with the old algorithm while the new one comes up with
  the new; a pod template that read the deployment's *desired* algorithm would point CH flags at
  MLD files (or vice versa) for the whole rollout. That mismatch is not a soft error: `osrm-routed`
  aborts at startup with `Could not find any metrics for CH in the data. Did you load the right
  dataset?`, and under `maxUnavailable: 0` the rollout would stall until the safe-swap fallback
  reverted it. Reading the algorithm from the dataset makes the mismatch unrepresentable. This is
  the same desired-vs-effective rule proposal 0003 established for `backendVersion`, and it is why
  `status.served.algorithm` exists.
- **`--mmap` comes from `spec.serving.loadMode`.** The value is spelled out (`--mmap=true`) because
  osrm-routed's option parser takes the token after a bare `--mmap` as its value: with the dataset
  path next, `--mmap /data/x.osrm` is rejected as an invalid boolean and the pod crash-loops (found
  on Kind during implementation; see the verification record). Changing it edits the pod template's command
  only, so the Deployment performs a normal rolling update under the existing `maxSurge: 1` /
  `maxUnavailable: 0` strategy. Nothing about the dataset, the snapshot or the identity hash moves.
- **No `osrm-datastore`, no shared memory, no sidecar.** `--mmap` maps the `.osrm.*` files in the
  serving container directly (upstream's `MMapMemoryAllocator`, added in v5.20.0 by PR #5242). The
  `--memory_file` flag some older guides mention is a deprecated alias for `--mmap`. The allocator
  maps every data file regardless of algorithm, so mmap works for CH and MLD alike.
- **Pod security baseline holds — on engines from v5.23.0 up.** Both algorithms in both load modes
  start and serve with the data volume mounted read-only, `readOnlyRootFilesystem`, a non-root
  UID, and all capabilities dropped (ADR-0005). mmap needs no writable path and takes no lock
  files: upstream switched the mapping to read-only in PR #5821 (first shipped in v5.23.0)
  precisely because read-write mapping failed on read-only data (issue #5498). Engines older than
  that would fail the startup probe under mmap. The operator does not gate `backendVersion` on
  this — it cannot compare tags robustly, and every image the project has ever targeted is newer —
  so the field's documentation names the floor instead. Nothing in the release notes through
  v26.9.0 (the current, date-versioned line) changed `--mmap` or `--algorithm`.

**Probes keep their shape, and their meaning shifts slightly under mmap.** (The implementation
shortened the startup probe's period from 10s to 2s at the same 30-minute ceiling, after Kind
measurements showed small datasets spending ~10s of pure probe latency before Ready; that is
independent of the load mode.) The startup probe's
nearest-neighbor query touches a handful of pages, so an mmap pod passes it almost immediately
while its page cache is still cold; the first real queries then page from disk, and on a freshly
restored cloud volume that disk is itself hydrating lazily (proposal 0002). Ready therefore means
"answering", not "warm". This is documented rather than solved: a pre-warm belongs to the user's
pod-template customization when that lands, and the existing generous startup ceiling stays.

**Memory guidance under mmap.** File pages a process maps are charged to the pod's cgroup like
any page cache, and cgroup v2 reclaims them at `memory.max` before it considers an OOM kill; the
kubelet's eviction signal likewise subtracts inactive file pages from usage on the assumption that
they are reclaimable. The practical consequence: memory *requests* for an mmap pod can be far
below the dataset size, and a memory *limit* caps the working set rather than crashing the pod
outright, at the cost of paging. Upstream's own framing of the trade (PR #5242) is that mmap lets
OSRM run "in quite constrained memory environments, if you're willing to sacrifice performance".
Which numbers to recommend is a sizing question that belongs with Slice 6's resources surface; this
proposal only fixes the mechanism.

**Storage class matters more under mmap.** With heap load the backing disk is in the hot path only
at startup; with mmap it is in the hot path for the life of the pod, so an SSD-class
`storageClassName` is the sensible pairing. Because `spec.storage` is immutable (proposal 0003), the
class is chosen at creation: a deployment that may ever run `mmap` should be created on SSD-class
storage, and a later `loadMode` flip keeps whatever class the CR was created with. The sample CR and
the README carry that note, together with the diagnosis pointer for an mmap pod that fails to start
(old pods keep serving, the CR stays Ready, and the serving Deployment's Progressing condition
carries the cause — the same shape as an unsatisfiable `spec.serving.nodeSelector`).

## Edit classes and dataset identity

Proposal 0003's edit-class table gains one field in each of two rows:

| Class                  | Fields (new in bold)                                                                                                | Response                                                  |
| ---------------------- | ------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------- |
| **Dataset-definition** | `spec.dataset.backendVersion`, **`spec.dataset.algorithm`**, `spec.dataset.nodeSelector`, `spec.dataset.tolerations` | Immediate rebuild of the target dataset + safe swap       |
| **Serving-config**     | `spec.serving.*`, including **`spec.serving.loadMode`**                                                             | In-place update of the serving Deployment (SSA); no swap  |

The dataset identity hash (`region|profile|sourceDate|backendVersion` plus the scheduling suffix)
gains an algorithm component under the same rule the scheduling pair follows: **`ch` contributes
nothing**, `mld` appends a `|algorithm:mld` suffix. A deployment on the default keeps the
byte-identical dataset name the pre-0004 operator produced, so upgrading the operator re-mints
and rebuilds nothing.

## Compatibility and rollout

- **CRD change is additive.** Two optional enum fields with defaults on `OSRMDeployment`, one on
  `OSRMDataset`, one string on `status.served`. Existing stored objects read the defaults; no
  conversion, no migration.
- **Existing datasets keep their names** (hash rule above), and their `spec.algorithm` reads as
  `ch`, which is what they were built with.
- **Serving code tolerates an empty algorithm** on a dataset object that predates the field, treating
  it as `ch`, so a stale cache or an un-defaulted read cannot produce a flagless command.
- **Rollback of the operator** to a pre-0004 version is safe for `ch` + `heap` deployments and
  leaves `mld` datasets orphaned but harmless: the old operator would mint a new `ch` dataset under
  a different hash and swap to it.

## Alternatives considered

- **Make `loadMode` part of the dataset identity (rebuild on change).** Rejected: no byte of data
  differs between the modes; a rebuild would be a multi-hour no-op.
- **Make `algorithm` CEL-immutable like `region` and `profile`.** Rejected: the safe-swap machinery
  exists precisely so engine-level changes do not require a recreate, and the endpoint identity is
  unchanged. A user who wants to move a live region from CH to MLD should get a zero-downtime swap.
- **Reserve `sharedMemory` in the enum now.** Rejected: an accepted-but-unimplemented value fails
  at reconcile time instead of admission time, which contradicts the "loud, immediate failure"
  preference proposal 0001 states for storage. Enum growth is non-breaking; add it when it ships.
- **Compile both algorithms into one dataset and let serving choose.** Rejected: `osrm-partition`
  removes the CH graph, the compile cost doubles, and the dataset would no longer have one identity.
- **Auto-select mmap by dataset size.** Rejected: whether paging is acceptable is a property of the
  workload's latency budget, not of the data. It is the user's call, and a default of `heap` keeps
  today's behavior.
- **A single `spec.serving.mode` enum combining both dimensions.** Rejected: the two knobs sit in
  different edit classes with different lifecycles; one field would force the cheaper one to inherit
  the expensive one's rebuild semantics.

## Impact on proposals 0001 and 0003

- **0001, "OSRM data load modes" and the "Planned: make the load mode a `spec.loadMode` knob"
  paragraph:** superseded. The field is `spec.serving.loadMode`, it has two values, and
  `sharedMemory` is not reserved. The mode descriptions and the comparison table stand as
  background.
- **0001, the `algorithm` field "reserved for `mld`" in the CRD sketch, the "MLD algorithm" non-goal,
  and the "MLD support" open question:** superseded. The field is `spec.dataset.algorithm`; MLD
  compiles through partition + customize; the "re-customize only" update path stays future work.
- **0003, "Three edit classes":** the table gains `spec.dataset.algorithm` (dataset-definition) and
  `spec.serving.loadMode` (serving-config). The deterministic-naming section's identity tuple gains
  the algorithm component. "Observed status fields" gains `served.algorithm`.

## Open questions and future work

1. **Memory requests and limits for mmap pods.** The mechanism is settled here; the recommended
   numbers (and whether the operator should default them per load mode) are Slice 6's question.
2. **Traffic and weight updates on MLD datasets.** `osrm-customize --segment-speed-file` on an
   existing partition is the cheap update path MLD unlocks. It needs a story for where speed files
   come from and how a re-customized dataset is versioned — its own proposal.
3. **Compile-side resource sizing by algorithm.** Partition and contract have different peak-memory
   profiles; once compile resources are configurable they should be settable per algorithm.
4. **`--disable-feature-dataset`** (`ROUTE_STEPS`, `ROUTE_GEOMETRY`) is a second, orthogonal memory
   lever for deployments that only need `/table`. Slice 6 candidate.

## Verification record

Checked on 2026-09-05 against `ghcr.io/project-osrm/osrm-backend:v6.0.0` with the Geofabrik
`europe/monaco` extract, in Docker with the operator's pod hardening reproduced (`--read-only`,
data mounted `:ro`, `--user 65532:65532`, `--cap-drop ALL`, `--security-opt no-new-privileges`):

| Check                                                                   | Result                                                  |
| ----------------------------------------------------------------------- | ------------------------------------------------------- |
| `osrm-routed --help` lists `-m [--mmap]` and `-a [--algorithm] {CH,MLD}` | Yes; `--memory_file` is a deprecated alias for `--mmap` |
| `osrm-partition` + `osrm-customize` need no flags for a first build      | Yes                                                     |
| `osrm-partition` on a contracted dataset                                 | Deletes `.osrm.hsgr`, warns to re-run `osrm-contract`   |
| `osrm-contract` after partition                                          | Leaves `.partition`, `.cells`, `.mldgr` in place        |
| `--algorithm ch` / `mld` × heap / `--mmap`, `--trial` under hardening    | All four exit 0                                         |
| `--algorithm mld --mmap` serving `/nearest`, `/route`, `/table`          | All `"code":"Ok"`                                       |
| `osrm-datastore` required for `--mmap`                                   | No                                                      |
| bare `--mmap` directly before the dataset path (Kind, v6.0.0)            | Rejected: the path is parsed as the flag's value; `--mmap=true` and a trailing `--mmap` both work |

Upstream sources for the version claims above: osrm-backend PR #5242 (`--mmap`, v5.20.0), PR #5821
(read-only mapping, v5.23.0), issue #5498 (read-only failure before #5821), issue #5411 (the
algorithm-mismatch startup error), and the README's MLD-by-default recommendation. Kernel and
kubelet accounting: the cgroup v2 admin guide and the Kubernetes node-pressure eviction docs.
