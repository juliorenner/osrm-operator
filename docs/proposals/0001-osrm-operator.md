# Proposal 0001 — OSRM Operator

|             |                                    |
| ----------- | ---------------------------------- |
| **Status**  | Provisional (draft for discussion) |
| **Authors** | @juliorenner                       |
| **Created** | 2026-07-11                         |

> **Superseded in part.** [Proposal 0002](./0002-storage-strategy.md) (adopted) supersedes the
> [Storage abstraction](#storage-abstraction) section — v1 storage is snapshot-per-pod via generic
> ephemeral volumes, with no `strategy` field. [Proposal 0003](./0003-osrmdeployment-api.md)
> supersedes the **pinning model** (`pinnedDataset` by-name → pin-by-`sourceDate`), the **spec
> layout** (flat → grouped `spec.dataset` / `spec.serving` / `spec.storage`), and the **dataset
> naming** (opaque `generateName` → deterministic hash). The affected sections below carry inline
> pointers; the rest of this document stands.

> **This is a design proposal, not documentation of shipped behavior.** It is written to be
> reviewed — including, eventually, by the OSRM community — and to capture the rationale behind each
> decision. Nothing here is implemented yet; details are expected to change during review. Follow-up
> enhancements (MLD support, selectable load modes, non-GCP block storage, …) will be tracked as
> their own numbered proposals.

## Summary

A Kubernetes operator that manages the full lifecycle of
[OSRM](https://github.com/Project-OSRM/osrm-backend) (Open Source Routing Machine) servers: map-data
download and compilation, storage provisioning, rolling upgrades on a user-defined cadence, rollback,
and garbage collection. It exposes a declarative API — a single user-facing `OSRMDeployment` CRD plus
an internal `OSRMDataset` CRD — reconciled asynchronously and resumably, so a restart mid-operation
never leaves things half-applied.

The sections below follow a design-proposal shape: **Goals and scope** (motivation, goals/non-goals,
locked decisions) and **Background** state the problem; everything from **Architecture** onward is
the design detail; **Open questions and future work** lists what is deferred.

---

## Table of contents

- [Proposal 0001 — OSRM Operator](#proposal-0001--osrm-operator)
  - [Summary](#summary)
  - [Table of contents](#table-of-contents)
  - [Goals and scope](#goals-and-scope)
    - [Design decisions (locked)](#design-decisions-locked)
  - [Background: why OSRM is hard to operate](#background-why-osrm-is-hard-to-operate)
  - [Architecture](#architecture)
  - [Custom resources](#custom-resources)
    - [OSRMDeployment (user-facing)](#osrmdeployment-user-facing)
    - [OSRMDataset (internal)](#osrmdataset-internal)
    - [Status: conditions, not phase](#status-conditions-not-phase)
  - [Controllers and reconciliation](#controllers-and-reconciliation)
    - [OSRMDeployment controller](#osrmdeployment-controller)
    - [OSRMDataset controller](#osrmdataset-controller)
    - [Watches \& event-driven reconciliation](#watches--event-driven-reconciliation)
  - [Update cadence](#update-cadence)
  - [Operator configuration](#operator-configuration)
  - [Storage abstraction](#storage-abstraction)
    - [The abstraction is CSI](#the-abstraction-is-csi)
    - [The catch: ReadOnlyMany over block is not portable](#the-catch-readonlymany-over-block-is-not-portable)
    - [Strategy: pick the provider that fits each cloud](#strategy-pick-the-provider-that-fits-each-cloud)
    - [Configuration \& defaults — what happens if storage isn't specified](#configuration--defaults--what-happens-if-storage-isnt-specified)
  - [Serving details](#serving-details)
    - [OSRM data load modes](#osrm-data-load-modes)
  - [Rollback](#rollback)
  - [Garbage collection](#garbage-collection)
  - [Networking and exposure](#networking-and-exposure)
  - [Open questions and future work](#open-questions-and-future-work)

---

## Goals and scope

**In scope**

- One user-facing CRD per OSRM deployment. The user specifies region/area, profile, replicas,
  backend version, and an upgrade cadence. Everything else is managed internally.
- Fully asynchronous, resumable reconciliation. No blocking waits; the controller survives
  restarts mid-operation.
- Scheduled, user-controlled upgrades driven by upstream map-data changes, plus immediate
  upgrades when the user edits the spec.
- Safe rollback to a previous, still-materialized map-data version.
- Automatic cleanup of unused disks/PVCs, while retaining the last N versions for rollback.
- A pluggable storage layer so the ReadWriteOnce → ReadOnlyMany workflow can be implemented per
  cloud provider.

**Out of scope (v1)**

- **External exposure (Ingress / gateways).** The operator creates a `ClusterIP` Service per
  deployment. Exposing that Service to the internet (Ingress, Gateway API, LoadBalancer, path
  routing, TLS) is the user's responsibility. We may ship reference examples later.
- **MLD algorithm.** v1 supports Contraction Hierarchies (CH) only. The API is designed so MLD can
  be added later without a breaking change (see [Open questions](#open-questions-and-future-work)).

### Design decisions (locked)

| Decision          | Choice                                                                       | Rationale                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| ----------------- | ---------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| Framework         | Go + kubebuilder / controller-runtime                                        | Standard, best-supported operator stack; strong typing and CRD codegen.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| Algorithm         | CH only (v1)                                                                 | Easier to start with; `algorithm` field reserved for MLD later.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| Storage           | Abstract `StorageProvider` interface                                         | GCP regional PD is the first implementation;                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| Exposure          | Out of scope                                                                 | Operator exposes a Service; the user owns Ingress/Gateway.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| Dataset lifecycle | Immutable, dated-snapshot identity, **terminal on both success and failure** | Datasets are identified by opaque names + `spec.sourceDate` (a Geofabrik-published `YYMMDD`) and download from immutable dated URLs (`{region}-YYMMDD.osm.pbf`). Retries within Geofabrik's ~90-day retention window are safe — same URL, same bytes. But if the underlying serving volume is lost after `Ready`, the operator does not attempt to rebuild in place: a rebuild would re-download and could silently substitute different bytes if the snapshot has since expired. Loss is surfaced as `Ready=False, Reason=DataLost`; recovery is "create a new dataset" (the parent `OSRMDeployment` will do this on the next cadence tick, producing a new dataset with a fresh `sourceDate`). |

---

## Background: why OSRM is hard to operate

OSRM splits cleanly into an **offline preprocessing** phase and an **online serving** phase, with
very different resource profiles. The operator's whole shape follows from this split.

**Preprocessing (CH).** A batch job downloads an OpenStreetMap extract from Geofabrik — an
**immutable dated snapshot** (`{region}-YYMMDD.osm.pbf`), not the mutable `-latest` URL — then runs
`osrm-extract -p <profile>.lua` followed by `osrm-contract`. This is CPU- and memory-heavy — far
heavier than serving (e.g. Asia/car needs ~225Gi to compile but ~48Gi to serve). Because it is CH,
**every** map-data change requires a full extract + contract; there is no cheap incremental update
path.

**Serving.** `osrm-routed --algorithm ch` loads the compiled dataset and serves HTTP. Two facts
dominate the design:

- **Startup is slow.** Loading a large continent can take on the order of 10+ minutes before the
  server is ready. Probes must tolerate this.
- **Datasets are large and version-coupled.** The compiled `.osrm.*` files are tens to hundreds of
  GB and only load with the OSRM version that produced them. So *(data version, backend version)*
  is a single indivisible identity.

**Data version identity.** Geofabrik publishes daily-dated PBF snapshots at stable URLs
(`{region}-YYMMDD.osm.pbf`), retained for roughly 90 days. The `YYMMDD` date is the natural version
identifier for the map data: it uniquely names a byte-for-byte-immutable file. Combined with the
backend image tag, the pair `(sourceDate, backendVersion)` describes what any given materialized
dataset was built from. The dataset's Kubernetes object *name* itself is opaque
(`metav1.GenerateName`-based) *(superseded: naming is now a deterministic hash of the identity
tuple — see [proposal 0003](./0003-osrmdeployment-api.md))* — content attributes live on `spec`
and in printer columns, not in the name. Md5 checksums are still fetched alongside the PBF and verified by the compile Job
(`md5sum -c`) as a corruption guard, but they are not part of the identity story and never surface
in the operator's API.

**Upstream changes fast.** Geofabrik republishes most regions daily. Upgrading on every change
would mean near-constant multi-hundred-GB compile jobs, so upgrades must be gated by a
user-controlled cadence rather than triggered by every upstream change.

**The storage swap.** A ReadWriteOnce (RWO) disk can only be mounted by one node, but serving
replicas must spread across nodes/zones for HA. The established workaround is:

1. Provision an RWO PVC → PV → cloud disk.
2. Run the compile job, writing the dataset onto that disk.
3. Create a **ReadOnlyMany (ROM)** PV pointing at the **same underlying disk**.
4. Delete the compile job (nothing may be mounting RW), then delete the RW PV/PVC.
5. Bind a ROM PVC and mount it (read-only) into the serving Deployment.

This sequence is ordering-dependent and non-idempotent, which is exactly why it must become a
tracked, resumable state machine in an operator.

---

## Architecture

Two custom resources and two controllers, cleanly separating the *slow, risky data build* from the
*fast serving rollout*.

```mermaid
flowchart TD
    User([user])

    Deploy["<b>OSRMDeployment (CR)</b> — user-facing<br/><br/>region, profile, replicas, backendVersion,<br/>updateInterval / window, resources"]

    Dataset["<b>OSRMDataset (CR)</b> — internal, immutable<br/><br/>region, profile, sourceDate, backend<br/>→ ReadOnly PVC"]

    Serving["<b>Serving resources</b><br/>Deployment + Service + HPA + PDB"]
    Build["<b>Compile Job</b> + PVs + PVCs + cloud disk"]

    User -->|edits| Deploy
    Deploy -->|creates when due| Dataset
    Deploy -->|points active dataset| Serving
    Dataset -->|owns| Build
```

- **`OSRMDeployment`** is the only resource users create. It describes the desired serving state and
  the upgrade cadence.
- **`OSRMDataset`** is internal (created by the operator, not by users). It is an immutable,
  dated-snapshot build artifact described by `(region, profile, sourceDate, backendVersion)`. Its
  Kubernetes name is opaque (`generateName`-based); those attributes live in `spec` and in printer
  columns. It owns the compile job and the storage lifecycle and, when Ready, exposes a ReadOnly
  PVC.

The `OSRMDeployment` controller decides *when* to build a new dataset and *which* dataset is
currently active; the `OSRMDataset` controller does the actual download → compile → storage-swap
work. This separation gives natural rollback (keep the last N datasets and flip the pointer) and
isolates the dangerous storage swap inside a single object's lifecycle.

---

## Custom resources

### OSRMDeployment (user-facing)

`OSRMDeployment` is the only resource users create. *(Note: the spec is now **grouped by concern**
— `spec.dataset` / `spec.serving` / `spec.storage` — per
[proposal 0003](./0003-osrmdeployment-api.md), superseding the flat layout this list implies.)*
The reasoning behind its notable fields (the full Go types live in
[`api/v1alpha1`](../../api/v1alpha1)):

- **`region`** — a single Geofabrik path of any depth (`europe`, `europe/croatia`,
  `north-america/us/california`), *not* split into region/subregion, because Geofabrik itself labels
  every level a "region." Shape is pattern-validated; **existence** is verified at reconcile against
  the upstream snapshot URL (a 404 becomes `Ready=False, Reason=RegionNotFound`) rather than a
  static enum that would go stale as Geofabrik's catalog changes.
- **`profile`, `backendVersion`, `algorithm`** — editing any of these is an explicit *intent* change
  and triggers an **immediate** upgrade, out of band from the cadence. `algorithm` defaults to `ch`
  and is reserved for `mld`. *(Superseded in part by
  [proposal 0004](./0004-load-modes-and-algorithm.md): the field is `spec.dataset.algorithm`,
  `mld` is implemented, and `profile` is immutable per proposal 0003.)*
- **`updateInterval` (+ optional `updateWindow`)** — the cadence knob. Only upstream *data drift* is
  gated by it; see [Update cadence](#update-cadence).
- **`dataset.sourceDate`** — *(supersedes the `pinnedDataset` by-name field this section
  originally described; see [proposal 0003](./0003-osrmdeployment-api.md))* — the pin. Setting a
  Geofabrik `YYMMDD` date freezes the deployment on that snapshot (and doubles as user-initiated
  rollback: set the previous date to swap back); unset means track the latest snapshot on the
  opt-in schedule. A future optional `spec.pinnedDataset` by-name override (ignoring `spec.dataset`
  while set) is backlog, not the primary model.
- **`historyLimit`** — how many previous datasets to retain for rollback.
- **`loadMode`** — `heap` (default) | `mmap` | `sharedMemory`; a per-deployment memory/performance
  trade-off, see [OSRM data load modes](#osrm-data-load-modes). *(Superseded by
  [proposal 0004](./0004-load-modes-and-algorithm.md): the field is `spec.serving.loadMode` with
  two values, `heap` | `mmap`; `sharedMemory` is not reserved.)*
- **`resources`** — optional serve-side overrides; otherwise the sizing policy applies.
- **`storage` (`storageClassName`, `strategy`, `size`)** — **required**. `strategy` has a
  CRD-level default of `file`, so a user who omits it still gets a valid object at admission with
  `strategy: file` filled in by the API server (visible in the stored spec). `storageClassName` and
  `size` have no defaults and must be set explicitly. There are no operator-level flags for these —
  see [Storage abstraction](#storage-abstraction).
- **`placement`** — node selection / tolerations for serving pods and compile jobs.

Status is conditions-first (see [Status: conditions, not phase](#status-conditions-not-phase)); it
also records the active/pending dataset refs, the active dataset's `sourceDate` and backend, the
next/last upgrade times, and the Service name.

### OSRMDataset (internal)

Created by the operator, never by users — so it carries no cadence/rollback knobs, only what's
needed to *build one immutable dataset*. Its spec describes the build inputs
`(region, profile, algorithm, backendVersion, sourceDate)` plus the resolved storage (class +
strategy + size, inherited from the parent deployment) and compile-job placement/resources.
`sourceDate` is Geofabrik's dated-snapshot identifier (`YYMMDD`); combined with `region` it fully
determines the download URL (`{region}-YYMMDD.osm.pbf`), which is immutable within Geofabrik's ~90-day
retention window. Status is the single `Ready` condition (see below). Full types:
[`api/v1alpha1`](../../api/v1alpha1).

**Why a separate, immutable dated-snapshot resource?** The dataset's Kubernetes name is opaque
(generated by `metav1.GenerateName`, e.g. `osrm-europe-germany-car-a1b2c`) *(superseded:
[proposal 0003](./0003-osrmdeployment-api.md) replaces `generateName` with a deterministic
`<deploymentName>-<shortHash(tuple)>` name so get-or-create is race-free; the name stays opaque)*
— content attributes live in `spec` and printer columns, not in the name. But the underlying object is still logically
immutable: `spec` never changes after creation, and the `spec.sourceDate` names a byte-frozen file
on Geofabrik. That gives us three things:

- **Idempotent rebuilds** — on a cadence tick the deployment reconciler resolves the current
  `sourceDate` (via a `HEAD` on `-latest.osm.pbf`) and compares it to the active dataset's
  `spec.sourceDate`. If they match, no-op. So a scheduled check that fires when Geofabrik hasn't
  published a new snapshot does nothing.
- **Free rollback history** — previous datasets remain materialized, so rollback is "point the
  Deployment at the previous dataset by name" (see [Rollback](#rollback)).
- **Isolation of the risky work** — the slow, ordering-dependent build + storage lifecycle lives
  inside one object with one finalizer, separate from the fast serving rollout.

**`Ready` is terminal in both directions.** Once an `OSRMDataset` reaches `Ready=True`, its
`(sourceDate, region, profile, backend)` tuple is a promise that *the bytes Geofabrik published on
that date, compiled with that backend* are materialized on the serving volume. If the underlying
serving volume disappears after `Ready`, the operator **does not attempt to rebuild in place**.
Reason: the dated snapshot may have expired outside Geofabrik's ~90-day retention window, in which
case a rebuild would need to substitute a different snapshot silently. Even inside the retention
window, re-downloading and re-compiling produces effectively-new bytes that were never verified
against the original serving state. Instead:

- The `OSRMDataset` transitions `Ready=True → Ready=False, Reason=DataLost` and stays there. This
  is a **terminal** state; the dataset object is now a tombstone recording what used to exist.
- The parent `OSRMDeployment` observes the dataset is no longer Ready and, on its next reconcile,
  resolves the current Geofabrik `sourceDate` and creates a **new** `OSRMDataset` (with a fresh
  opaque name and the current `sourceDate`). The old, degraded object is garbage-collected by
  retention.
- Consumers therefore see loud, observable failure (`Degraded` on the deployment, `DataLost` on
  the dataset, a Kubernetes Event) rather than a silent data swap.

The same principle applies to spec edits: the dataset's spec is immutable, so it is never mutated
after creation. Any change of intent (new profile, new backend, new upstream snapshot date)
produces a new dataset — there is no update path on an existing dataset object.

### Status: conditions, not phase

Both resources follow the Kubernetes
[API conventions for status](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#typical-status-properties):
**conditions are the source of truth, not a top-level `phase`/`state` enum.** A single closed enum
is an anti-pattern — it doesn't extend without breaking clients and can't represent overlapping
truths (e.g. "serving the old dataset while building a new one").

The important shift is that conditions describe *states*, not *steps*. So the build stages are
**not** separate condition types — they are a single `Ready` condition whose **`Reason`** carries
the current step:

- `Ready = False`, `Reason = DownloadingData | Compiling | SwitchingStorage` while working, with the
  human-readable detail in `Message`.
- `Ready = True`, `Reason = Ready` once the dataset's ReadOnly PVC is available for serving.
- On failure: `Ready = False` with a terminal reason (`CompileFailed`, `StorageSwitchFailed`, …).

```go
meta.SetStatusCondition(&ds.Status.Conditions, metav1.Condition{
    Type:               "Ready",
    Status:             metav1.ConditionFalse,
    Reason:             "Compiling",        // the build step, as the reason
    Message:            "Running osrm-contract",
    ObservedGeneration: ds.Generation,
})
```

Conditions are managed with `meta.SetStatusCondition` / `meta.FindStatusCondition`
(`k8s.io/apimachinery/pkg/api/meta`) and marked as a map-list keyed by `type`.

For human-friendly `kubectl get` output, expose the state via `additionalPrinterColumns` derived
from the `Ready` condition (its `status` and `reason`) rather than a stored phase field — the
condition stays authoritative, the column is only display sugar. For example:

```go
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
```

The `OSRMDeployment` may add further orthogonal condition types later (e.g. `Progressing`,
`Degraded`) without breaking existing consumers — the key property a phase enum lacks.

---

## Controllers and reconciliation

Both controllers are non-blocking: they observe current state, take at most one step toward the
goal, update status, and requeue. No step blocks on a long-running operation.

### OSRMDeployment controller

Responsibilities: decide when to upgrade, ensure the target `OSRMDataset` exists, roll the serving
Deployment to the active dataset, validate, and manage rollback + retention.

Reconcile logic (per pass):

1. **Resolve the desired data version.**
   - If `pinnedDataset` is set, use that dataset's `(sourceDate, backend, profile, region)`
     (rollback / freeze).
   - Else if it is time to check (see [Update cadence](#update-cadence)) or the spec changed,
     resolve the current Geofabrik snapshot date: `HEAD https://download.geofabrik.de/{region}-latest.osm.pbf`,
     parse the `Last-Modified` header, format as `YYMMDD`.
   - Else, requeue at `nextUpgradeTime` and stop.
2. **Compute the target attributes** `(region, profile, algorithm, backendVersion, sourceDate)`.
   - If they match `status.activeDatasetRef`'s attributes → nothing to do; ensure serving resources
     match spec (replicas, resources), then requeue at `nextUpgradeTime`.
3. **Ensure the target `OSRMDataset` exists.** Create it if missing, using `metav1.GenerateName` for
   an opaque name; subject to the operator's global build-concurrency cap and the overlap guard.
   Set `status.pendingDatasetRef` and `Ready = False, Reason = Building`.
4. **Wait for the dataset to become Ready** (observed via watch, not a blocking loop). While
   pending, keep serving the current active dataset.
5. **Roll out.** Once the target dataset is Ready, apply/patch the Deployment to mount the
   dataset's ReadOnly PVC and set `(sourceDate, backendVersion)` labels. Ensure Service, HPA, PDB.
   `Ready = False, Reason = Deploying`.
6. **Validate.** After the rollout reports available replicas, run post-deploy checks (endpoint +
   sample route/data checks). `Ready = False, Reason = Validating`.
7. **Promote or roll back.**
   - On success: set `activeDatasetRef` = target, record `lastUpgradeTime`, bump
     `nextUpgradeTime`, `Ready = True, Reason = Ready`.
   - On failure: roll the Deployment back to the previous active dataset,
     `Ready = False, Reason = RolledBack` (optionally also a separate `Degraded` condition), emit an
     event/alert. The previous dataset is still materialized because of retention.
8. **Retention / GC.** Ensure only the newest `historyLimit` datasets for this deployment are kept
   (see [Garbage collection](#garbage-collection)).

`Ready` condition reasons progress: `Building → Deploying → Validating → Ready` (or a terminal
failure reason such as `RegionNotFound` / `RolledBack`).

### OSRMDataset controller

Responsibilities: own the download → compile → storage-swap lifecycle for one immutable dataset.
This is where the risky, ordering-dependent storage swap lives, guarded by a **finalizer**. The
current build step is tracked as the `Reason` on the `Ready` condition (and checkpointed in
status), so the work is resumable after a controller restart.

Build steps (each is a `Reason` on the `Ready` condition, not a separate authoritative phase field):

```
Ready=False                                                        Ready=True
DownloadingData ──▶ Compiling ──▶ SwitchingStorage ─────────────▶ (Reason=Ready)
      │                 │               │                                │
      └─────────────────┴───────────────┴──▶ Ready=False,                │
                                             Reason=*Failed              │
                                             (terminal — build failure)  │
                                                                         ▼
                                                              (serving volume lost)
                                                                         │
                                                                         ▼
                                                                  Ready=False,
                                                                  Reason=DataLost
                                                                  (terminal — a new
                                                                   OSRMDataset is
                                                                   required; this
                                                                   one is not rebuilt
                                                                   in place)
```

Both `Ready=False, Reason=*Failed` (build never succeeded) and `Ready=False, Reason=DataLost` (was
Ready, then the underlying volume disappeared) are **terminal** — the reconciler observes and
reports, but does not attempt recovery on the same dataset object. See
[OSRMDataset (internal)](#osrmdataset-internal) for why in-place rebuild after Ready is unsafe. A
third terminal reason, `UpstreamSnapshotExpired`, applies when the dated Geofabrik URL derived
from `spec.sourceDate` returns 404 — only reachable if a dataset has been stuck for longer than
Geofabrik's ~90-day retention window. Corruption during download is not a separate reason; it
manifests as `md5sum -c` failing inside the Job, which surfaces as `CompileFailed`.

- **(entry)** — acquire a build slot from the global concurrency limiter; if none is available,
  stay pending and requeue. Once admitted, ask the provider for the build volume
  (`EnsureBuildVolume`: an RWO PVC for `block`, an RWX PVC for `file`), then
  `Reason = DownloadingData`.
- **DownloadingData / Compiling** — create the compile Job (download the immutable dated PBF
  `{region}-<sourceDate>.osm.pbf` and its `.md5` companion, run `md5sum -c` to verify integrity,
  then `osrm-extract` + `osrm-contract`) on the compile node pool; watch it. On success →
  `Reason = SwitchingStorage`. On checksum failure or upstream 404 the Job exits non-zero, becoming
  `CompileFailed` or `UpstreamSnapshotExpired` on the dataset respectively. The Job is marked
  not-safe-to-evict so the autoscaler won't kill a multi-hour compile.
- **SwitchingStorage** — make the compiled data available for many read-only serving mounts. This
  is the **provider-specific** step (each sub-step idempotent and checkpointed in status):
  - `block`: the ordered swap — create a ReadOnlyMany PV over the same underlying disk (copy
    volume handle / attributes / node affinity; reclaim policy `Delete`), delete the compile Job so
    nothing mounts RW, delete the RW PV/PVC, then bind the ROX PVC.
  - `file`: **nothing to swap** — the RWX volume is already multi-mountable, so this collapses
    to releasing the build volume claim / finalizing.
  Set `status.servingVolume` (the PVC serving pods mount read-only), release the build slot, and
  `Ready = True, Reason = Ready`.
- **Ready=True** — terminal success; `status.servingVolume` is available for serving.
- **Ready=False, Reason=\*Failed** — terminal failure; release the build slot. The parent decides
  whether to retry with a new dataset.

A finalizer ensures that on deletion the provider tears down the serving volume(s) and any underlying
disk in the correct order.

### Watches & event-driven reconciliation

Guiding rule: **watch for state you can observe; use `RequeueAfter` only for things that are
inherently time-based.** Reconciling should be triggered by API events, not by polling on a timer,
wherever the API can tell us something changed.

The clearest example is the compile Job. When it completes or fails we want to continue
immediately — not discover it on the next poll. So the `OSRMDataset` controller **watches** the Job
via `Owns()`, and each Job event is mapped back to its owning dataset:

```go
func (r *OSRMDatasetReconciler) SetupWithManager(mgr ctrl.Manager) error {
    return ctrl.NewControllerManagedBy(mgr).
        For(&osrmv1alpha1.OSRMDataset{}).
        Owns(&batchv1.Job{}).                 // Job status change → reconcile the owning dataset
        Owns(&corev1.PersistentVolumeClaim{}).
        Complete(r)
}
```

`Owns` works because the Job carries an owner reference to the dataset, set at creation:

```go
controllerutil.SetControllerReference(dataset, job, r.Scheme)
```

`Owns(&batchv1.Job{})` installs a watch on Jobs and enqueues the owning `OSRMDataset` on every Job
event (`EnqueueRequestForOwner`). The instant the Job flips to succeeded/failed, reconcile fires and
advances the `Ready` condition — no wait for a poll interval.

Why this matters here: a compile Job can run many hours. Polling it every couple of minutes would
mean hundreds of pointless reconciles per build; a watch is a single wakeup when the Job actually
finishes. Lower latency and far less overhead.

The same wiring chains the two controllers. The `OSRMDeployment` controller `Owns` its serving
resources **and** the datasets it creates, so when a dataset flips `Ready=True` the parent
reconciles at once and rolls out — this is the "wait for the dataset via watch, not a blocking loop"
step made concrete:

```go
func (r *OSRMDeploymentReconciler) SetupWithManager(mgr ctrl.Manager) error {
    return ctrl.NewControllerManagedBy(mgr).
        For(&osrmv1alpha1.OSRMDeployment{}).
        Owns(&appsv1.Deployment{}).
        Owns(&corev1.Service{}).
        Owns(&autoscalingv2.HorizontalPodAutoscaler{}).
        Owns(&policyv1.PodDisruptionBudget{}).
        Owns(&osrmv1alpha1.OSRMDataset{}).    // dataset Ready=True → reconcile the deployment
        Complete(r)
}
```

Two caveats:

- **`RequeueAfter` still has one legitimate job: the update cadence.** `nextUpgradeTime` is inherently
  temporal — no API event says "15 days elapsed" — so the cadence timer stays a `RequeueAfter`,
  while all Job/dataset/Deployment progress is event-driven. It's not "never requeue," it's "don't
  poll for what you can watch."
- **`Owns` needs an owner reference, which rules out cluster-scoped children.** The storage swap
  creates a **PersistentVolume** (cluster-scoped), and a namespaced owner (the dataset) cannot own a
  cluster-scoped object via ownerRef — so `Owns(&corev1.PersistentVolume{})` won't work. To react to
  PV events, use `Watches(&corev1.PersistentVolume{}, handler.EnqueueRequestsFromMapFunc(...))` with
  a mapping func that resolves the owning dataset from a label stamped on the PV. The namespaced Job
  and PVC are fine with `Owns`.

---

## Update cadence

The cadence is owned entirely by the `OSRMDeployment` controller — no external watcher, no push
events. Upstream map data changes fast, so the user controls how often a rebuild happens.

**Timer.** `status.nextUpgradeTime` drives requeues: each reconcile returns
`RequeueAfter = nextUpgradeTime - now`. When the window arrives, the controller resolves the
current upstream snapshot date (via `HEAD` on `-latest.osm.pbf` — see the reconciler steps above).
If it differs from the active dataset's `spec.sourceDate`, it starts a new dataset; either way it
sets `nextUpgradeTime += updateInterval`.

**Idempotency.** The comparison is date-vs-date: a window that fires when Geofabrik hasn't
published a new dated snapshot produces a no-op instead of a redundant rebuild.

**Data cadence vs. spec changes are separate paths.**

- *Scheduled (data drift)* — gated by `updateInterval` / `updateWindow`.
- *Immediate (intent)* — editing `backendVersion`, `profile`, or `algorithm` triggers an upgrade
  right away, independent of the cadence.

**Maintenance window.** Optional `updateWindow` constrains *when* a scheduled build may begin
(e.g. Sunday 02:00–06:00), because compile jobs are heavy and best run off-peak.

**Thundering herd.** With one CR per deployment and shared intervals, many deployments can hit
their window together and each spawns a compile job wanting tens to hundreds of GB on the compile
node pool. Without a guard this can wedge the cluster. Mitigations:

- **Jitter** applied to `nextUpgradeTime` so windows spread out.
- **Global build-concurrency cap** — a cluster-wide limit on in-flight dataset builds, configured
  on the operator Deployment itself (see [Operator configuration](#operator-configuration)). A
  dataset that can't get a slot stays `Pending` and is retried, so at most `maxParallelUpgrades`
  compile jobs run at once regardless of how many deployments fire together.

**Overlap guard.** A single build can run many hours. Before starting a scheduled build, the
controller checks for an existing non-terminal `OSRMDataset` for the same
`(region, profile, backend)` and skips if one is already in flight.

**Manual override.** Setting `spec.dataset.sourceDate` freezes the deployment on that dated
snapshot, disabling scheduled data rebuilds (*pin-by-date per
[proposal 0003](./0003-osrmdeployment-api.md), superseding the `pinnedDataset` by-name field; a
by-name override remains a backlog option*); an annotation (e.g. `osrm.operator/force-upgrade`)
requests an immediate rebuild-and-check regardless of the timer.

---

## Operator configuration

Settings that are cluster-wide (not per-deployment) are configured on the **operator Deployment**
itself — via flags / environment / a config `ConfigMap`, surfaced as Helm values. These are
operator-admin concerns, not something individual `OSRMDeployment` authors should set.

| Setting               | Flag / value                                      | Default                         | Purpose                                                                                                                                                                                        |
| --------------------- | ------------------------------------------------- | ------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Max parallel upgrades | `--max-parallel-upgrades` / `maxParallelUpgrades` | `2`                             | Hard cap on concurrent in-flight `OSRMDataset` builds across the whole cluster. Prevents many deployments from spawning huge compile jobs simultaneously and exhausting the compile node pool. |
| Cadence jitter        | `--upgrade-jitter`                                | `10%`                           | Random spread applied to `nextUpgradeTime` to desynchronize deployments sharing an interval.                                                                                                   |
| Compile node pool     | `--compile-placement`                             | —                               | Default node selector / tolerations for compile jobs.                                                                                                                                          |
| Serve node pool       | `--serve-placement`                               | —                               | Default node selector / tolerations for serving pods.                                                                                                                                          |
| Upstream base URL     | `--geofabrik-base-url`                            | `https://download.geofabrik.de` | Allows private mirrors.                                                                                                                                                                        |

Storage config (`storageClassName`, `strategy`, `size`) is intentionally **not** an operator-level
concern: it lives on the `OSRMDeployment` CR itself as required fields (with `strategy` defaulted
to `file` at the CRD schema layer). See [Configuration &
defaults](#configuration--defaults--what-happens-if-storage-isnt-specified) for the reasoning.

**Build-concurrency limiter.** `maxParallelUpgrades` is enforced as a shared, cluster-wide
semaphore. A dataset entering `NeedsStorage` must acquire a slot before provisioning storage or
creating a compile Job; the slot is released when the dataset reaches `Ready` or `Failed`. Because
admission is gated on acquiring a slot (not on wall-clock timing), the cap holds even when a
controller restarts mid-build — on restart the limiter is rebuilt by counting datasets currently in
a non-terminal build phase.

---

## Storage abstraction

> **Superseded by [proposal 0002](./0002-storage-strategy.md) (adopted).** v1 ships a single
> strategy — **snapshot-per-pod via generic ephemeral volumes** restored from a `VolumeSnapshot` —
> with no `strategy` field on the CR (`StorageSpec` = `storageClassName`, `size`, optional
> `snapshotClassName`). The `block`/`file` strategies, the RW→ROX swap, and the trade-off analysis
> below are retained for historical context only; see 0002 for the evaluation and
> [proposal 0003](./0003-osrmdeployment-api.md) for where `spec.storage` sits in the grouped spec.

Serving needs **one writer** (the compile job) and **many readers** (serving pods across nodes/
zones). How that "many readers" is achieved is the most cloud-specific part of the system, so it is
hidden behind an **intent-based** provider interface — the controller expresses *what* it needs, not
*how* the disk is shared.

```go
type StorageProvider interface {
    // Provision the volume the compile job writes the dataset to.
    EnsureBuildVolume(ctx context.Context, ds *OSRMDataset) (pvcName string, err error)

    // Return how serving pods should mount the dataset (a volume source + readOnly flag).
    // For "block" this is a ReadOnlyMany PVC; for "file" it's the same RWX PVC mounted read-only.
    ServingVolumeSource(ctx context.Context, ds *OSRMDataset) (src corev1.VolumeSource, readOnly bool, err error)

    // Release/relinquish the writable build volume once the dataset is ready to serve.
    ReleaseBuildVolume(ctx context.Context, ds *OSRMDataset) error

    // Tear down all storage for the dataset (called from the finalizer).
    Teardown(ctx context.Context, ds *OSRMDataset) error
}
```

### The abstraction is CSI

The cloud-agnostic layer already exists: **CSI**. The operator never calls a cloud API — it works
only through `StorageClass`, `PersistentVolumeClaim`, and access modes, and the CSI driver behind a
**user-supplied StorageClass** handles every cloud-specific detail (driver, disk type, zones,
reclaim policy). So the operator's job is to name a StorageClass and request the right access mode;
the driver does the rest.

### The catch: ReadOnlyMany over block is not portable

You can't standardize the RWO→ROX swap across clouds, because single-disk multi-node read-only isn't
universally supported:

- **GCP PD** can attach one disk **ReadOnlyMany** to many nodes. ✅
- **AWS EBS / Azure Disk** are single-node, single-AZ block devices — no ROX-many. ❌

### Strategy: pick the provider that fits each cloud

Because OSRM (mode 1) serves from RAM, a shared filesystem's latency lands on **startup/scale-up
load time, not steady-state queries** (see [OSRM data load modes](#osrm-data-load-modes)). That makes
NFS an acceptable interim on the clouds that lack block ROX. So the strategy is per-provider, chosen
by an explicit selector (`spec.storage.strategy`, since a StorageClass doesn't advertise which access
modes it honors — never infer it):

| Cloud     | Strategy | Mechanism                                        | Serving mount           |
| --------- | -------- | ------------------------------------------------ | ----------------------- |
| **GCP**   | `block`  | block disk: compile RWO → flip to ROX (the swap) | ROX PVC, read-only      |
| **AWS**   | `file`   | EFS (NFS): one RWX PVC, no swap                  | same RWX PVC, read-only |
| **Azure** | `file`   | Azure Files (NFS): one RWX PVC, no swap          | same RWX PVC, read-only |

**`block` vs `file` — trade-offs:**

| Dimension                      | `block` (block disk)                                                                                 | `file` (NFS filesystem)                                                                                                                                 |
| ------------------------------ | ---------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Portability**                | GCP only — single-disk ROX-many is a GCP PD capability                                               | Any cloud + on-prem (EFS, Filestore, Azure Files, NFS, CephFS)                                                                                          |
| **Steady-state query latency** | Excellent — served from RAM                                                                          | Excellent — served from RAM (equal, because of load mode 1)                                                                                             |
| **Startup / scale-up load**    | Faster — each node reads with its own throughput budget                                              | Slower — pods share the NFS endpoint's throughput; contention when many scale up at once                                                                |
| **Load-mode fit**              | Works for all modes; **required for `mmap` (mode 2)** — runtime random paging needs fast local reads | Fine for `heap` (mode 1) & `sharedMemory` (mode 3): disk touched only at load. **Poor for `mmap`** — random paging over NFS hits every cache-miss query |
| **Storage cost**               | Lower — one shared block disk, no snapshots                                                          | Higher — managed NFS $/GB, but still one shared volume, no snapshots                                                                                    |
| **Operational complexity**     | Higher — ordered, non-idempotent RWO→ROX swap + finalizer                                            | Lower — one PVC, no swap, no PV surgery                                                                                                                 |
| **Multi-zone HA**              | Regional PD, max 2 zones                                                                             | Regional filesystems span zones (EFS regional, Filestore Enterprise)                                                                                    |
| **Local / kind testing**       | Not available (needs `csi-driver-host-path` or a real cloud)                                         | Via an in-cluster NFS provisioner                                                                                                                       |

In short: **block wins on cost and startup/scale-up speed; NFS wins on portability and simplicity**,
and they tie on steady-state latency **only in the RAM-served modes** (`heap`, `sharedMemory`). The
load mode changes the calculus: with `mmap` (mode 2) the backing store is in the hot path for every
query, so block becomes effectively **required** and NFS a poor fit. This is why `file` is a
safe default *today* (the operator runs `heap`), but a future deployment that opts into `mmap` should
also be on `block` — the storage strategy and load mode need to be chosen together.

The `file` provider is also *simpler* than the block one — the compile job writes the RWX
PVC and serving pods mount the same PVC read-only, so there is **no swap, no PV surgery, no second
volume**.

**No snapshots — and that's the point.** This strategy needs neither CSI VolumeSnapshots nor per-pod
disk clones: GCP shares one ROX disk, AWS/Azure share one NFS volume. That avoids snapshot storage
cost and N-copies-per-replica disk cost entirely. Snapshot + per-pod clone stays on the shelf as a
*future* optimization — the portable way to get block performance on AWS/Azure if NFS cost or
scale-up throughput ever becomes the bottleneck — implemented behind the same interface without a
redesign.

**Caveat for `file`:** on scale-up every new pod reads the full dataset from the single NFS
endpoint, so many pods starting at once contend for the share's throughput. Mitigate with EFS
elastic/provisioned throughput or Azure Files premium. Block ROX doesn't hit this as hard (each node
attaches with its own throughput budget).

**GCP `block` specifics.** Regional PDs replicate across up to two zones; the StorageClass and
node pools must target the same two zones. The swap creates a ROX PV over the same underlying disk
(copying the CSI `volumeHandle`, `volumeAttributes`, annotations, and node affinity from the RW PV,
`readOnly: true`, reclaim policy `Delete`), then releases the RW PV/PVC. This is the ordered,
resumable sequence in the `OSRMDataset` `SwitchingStorage` step.

### Configuration & defaults — what happens if storage isn't specified

**All storage config is required on the `OSRMDeployment` CR.** There is no operator-level flag, no
resolution chain, and no reconciler-side fallback. Specifically:

- `spec.storage.storageClassName` — **required**, no default. The user must set it explicitly.
- `spec.storage.strategy` — **required**, with a CRD-level default of `file`. A user who omits it
  still gets a valid object at admission — the API server fills the value and it is visible in the
  stored spec (via `kubectl get -o yaml`), not silently applied by the controller. The default is
  `file` because it works on every cloud + on-prem (RWX is universal), it's the simpler provider
  (one PVC, no swap), and its NFS latency cost only affects startup/scale-up, not steady-state
  queries in the RAM-served load modes.
- `spec.storage.size` — **required**, no default. Sizing is intentionally explicit for now;
  automatic sizing (per-`(region, profile)` policy) is a plausible follow-up.

The `OSRMDeployment` reconciler stamps these values onto the child `OSRMDataset` unchanged. If a
user tries to create an `OSRMDeployment` without `storageClassName` or `size`, the API server
rejects at admission with a schema error — a loud, immediate failure that is much easier to
diagnose than a `Reason=StorageClassNotFound` condition surfacing later.

**Rationale.** Making storage explicit avoids silent misconfiguration and eliminates a whole
resolution surface (operator flags, per-flag Helm values, condition reasons for unresolved
defaults, tests). Storage is inherently cluster-specific — the knowledge of "which StorageClass do
I want" has to live *somewhere*; making it live on the CR (where the user's intent already lives)
rather than on the operator deployment (a different admin's domain) keeps intent and configuration
colocated. Cluster-admin conveniences like "on this GCP cluster, default everyone to `block`" can
be added back later behind a mutating webhook if there's real demand — not needed for v1.

**Portable-by-default, optimize-by-choice.** Since `strategy` defaults to `file`, unconfigured
deployments land on the portable NFS-based path. Operators who want the cheaper/faster single-disk
path on GCP set `strategy: block` per deployment.

---

## Serving details

The serving Deployment uses the following operational settings:

- **Probes tuned for slow load.** Startup and readiness probes hit `/nearest/v1/healthz/0,0` on port
  5000 and tolerate the long dataset-load time (order of ~20 minutes for large continents) before a
  pod is considered failed. Liveness only starts after the startup probe passes.
- **Graceful drain.** A `preStop` hook (short sleep) lets in-flight requests finish before
  termination.
- **Anti-affinity.** Preferred pod anti-affinity across `topology.kubernetes.io/zone` spreads
  replicas for HA.
- **Read-only data mount.** The dataset's ReadOnly PVC is mounted read-only into the serving
  container, allowing multi-node/multi-zone mounting.
- **Separate node pools.** Serving pods and the memory-hungry compile jobs run on distinct,
  tainted node pools; scheduling is configurable via `PlacementSpec` rather than hardcoded.
- **Serve command (CH):** `osrm-routed --algorithm ch --max-table-size <N> /data/<region>-<sourceDate>.osm`.

**Sizing policy.** Compile and serve have very different footprints (compile needs multiples of the
serve memory). The operator ships a default sizing policy keyed by `(profile, region)`, overridable
per deployment via `spec.resources`. Compile-job resources live on the `OSRMDataset`; serve resources
on the `OSRMDeployment`.

### OSRM data load modes

`osrm-routed` can hold the dataset three different ways, and the choice drives both the memory
footprint and how much the backing storage's performance actually matters:

1. **Heap load (`InternalDataFacade`, the default — no extra flag).** Reads the entire `.osrm.*`
   dataset **into the process's RAM at startup**, then serves queries entirely from memory. Startup
   is slow (the ~10–20 min load) and each pod reserves roughly the dataset size in RAM. The backing
   store is only in the hot path during that one-time startup read (and again for every new pod on
   scale-up) — **not** for steady-state queries.
2. **Memory-mapped (`--mmap`).** Memory-maps the files and lazy-loads pages from disk on demand.
   Starts up faster and uses far less committed RAM (pages live in the filesystem cache and can be
   evicted under pressure), but queries page from disk until warm, so the **disk stays in the hot
   path for the life of the process**. Potentially much cheaper on memory; performance depends on how
   hot/cold the access pattern is and how fast the backing store is.
3. **Shared memory (`osrm-datastore` + `--shared-memory`).** A separate `osrm-datastore` process
   pre-loads the dataset into a node-local IPC shared-memory segment once; multiple `osrm-routed`
   processes on the **same node** attach read-only and share that single in-RAM copy (and the disk
   isn't needed afterward). Also supports in-place hot data swaps without restarting the servers.

Practical comparison:

|                           | Mode 1 — heap                     | Mode 2 — mmap                                                       | Mode 3 — shared memory                                             |
| ------------------------- | --------------------------------- | ------------------------------------------------------------------- | ------------------------------------------------------------------ |
| Committed RAM per pod     | ~full dataset                     | Low (reclaimable page cache)                                        | ~full dataset, but **one copy shared** by many servers on the node |
| Boot / scale-up           | Slow (full load before Ready)     | Fast (lazy paging)                                                  | Slow to load once; attach is fast                                  |
| Query latency             | Best, predictable (pure RAM)      | Higher/variable on cache misses; near mode 1 if fully cached & warm | Best (RAM), like mode 1                                            |
| Backing store in hot path | Startup + scale-up only           | **Whole process life**                                              | Load only                                                          |
| Live data reload          | No (restart)                      | No (restart)                                                        | **Yes** (re-run `osrm-datastore`)                                  |
| K8s fit                   | One container per pod ✅           | One container per pod ✅                                             | Needs co-located loader+server sharing `/dev/shm` ⚠️                |
| Best when                 | Predictable latency, RAM to spare | Cutting memory cost, tolerable paging                               | Many servers packed per big node; live traffic reloads             |

**Why mode 3 isn't supported (deprioritized).** Its benefit — one in-RAM copy shared by several
`osrm-routed` processes — is **node-local** and only materializes when you pack *multiple* servers
onto one node. In the K8s-native model (one `osrm-routed` per pod, HPA spreading pods across nodes),
each pod already has its own copy, so mode 3 buys nothing over mode 1. Realizing it would require
running `osrm-datastore` and `osrm-routed` **in the same pod** sharing an `emptyDir{medium: Memory}`
mounted at `/dev/shm` (an init/sidecar loader + server), a materially more complex pod spec that
only pays off for vertical packing. It stays in the `loadMode` enum for the future — most compelling
if MLD + live traffic ever lands, since its hot-reload is how OSRM applies live customizations
without a restart — but it is the lowest-priority mode to implement.

**This operator runs mode 1 by default** — the serve command is
`osrm-routed --algorithm ch --max-table-size <N> /data/<region>-<sourceDate>.osm`, no `--mmap`, no
`--shared-memory`.

Why this matters for the storage choice: because mode 1 serves from RAM, **the backing store's
performance affects startup and scale-up time and read contention, not steady-state query latency.**
So block + ROX wins not because of ongoing query speed (that's RAM either way) but because each pod
reads its own locally-attached disk quickly, with no shared-bandwidth contention when many pods
start at once. A shared filesystem (RWX) would slow the one-time load and risk throughput contention
if many pods pull the full dataset simultaneously on scale-up — but would not slow queries.

> **Superseded by [proposal 0004](./0004-load-modes-and-algorithm.md).** The knob shipped as
> `spec.serving.loadMode` (`heap` | `mmap`); `sharedMemory` is not in the enum. The mode
> descriptions above stand as background.

**Planned: make the load mode a `spec.loadMode` knob on `OSRMDeployment`** (`heap` | `mmap` |
`sharedMemory`, default `heap`). Mode 2 (`mmap`) is attractive for cost: it trades committed RAM for
filesystem cache and could substantially cut the per-pod memory reservation, *if* the paging
performance is acceptable for the workload — which is exactly the kind of per-deployment trade-off
that belongs in the spec rather than being hardcoded. The mode also interacts with the sizing policy
(mmap pods request far less memory) and with the storage provider (mmap makes backing-store latency
matter continuously, so it pairs best with fast block storage).

---

## Rollback

Rollback is cheap because previous datasets remain materialized (retention keeps the last
`historyLimit`).

- **Automatic:** if post-deploy validation fails after an upgrade, the controller rolls the
  Deployment back to the previous active dataset's ReadOnly PVC and marks the deployment `Degraded`.
- **Manual:** setting `spec.pinnedDataset` to a retained `OSRMDataset` (discoverable via
  `kubectl get osrmdatasets`) flips the active pointer back to that version and freezes it there.

Because the operator tracks desired vs. last-known-good in `status`, rollback is "point the
Deployment at the previous dataset" rather than replaying an imperative sequence. The old disk must
still exist — which is exactly what retention guarantees.

---

## Garbage collection

- **Owner references.** Each `OSRMDataset` owns its Job, PVs, and PVCs; each `OSRMDeployment` owns
  its active serving resources and the datasets it creates. Kubernetes GC removes children when a
  parent is deleted.
- **Retention.** The `OSRMDeployment` controller keeps only the newest `historyLimit` datasets per
  deployment; older ones are deleted once they are neither active nor referenced by a rollout that
  might still be rolled back to.
- **Finalizers.** The `OSRMDataset` finalizer sequences disk teardown via the storage provider so a
  deletion never orphans a cloud disk and never deletes a disk still needed for rollback.
- **Reclaim policy.** ReadOnly PVs are created with reclaim policy `Delete` so removing the PV frees
  the underlying disk.

---

## Networking and exposure

The operator creates a `ClusterIP` **Service** per `OSRMDeployment` and reports its name in
`status.serviceName`. **External exposure is the user's responsibility** — Ingress, Gateway API,
LoadBalancer, path-based routing, and TLS are intentionally not managed here. This avoids the
shared-resource contention that arises when many CRs must mutate one Ingress object, and keeps the
operator focused on the OSRM lifecycle. Reference examples for common ingress controllers may be
added later.

---

## Open questions and future work

- **MLD support.** *(Resolved by [proposal 0004](./0004-load-modes-and-algorithm.md):
  `spec.dataset.algorithm: mld` compiles through `partition` + `customize`; the "re-customize only"
  update path stays future work.)* Adding `algorithm: mld` would introduce a `partition` +
  `customize` pipeline and, crucially, a cheap "re-customize only" path for weight/traffic updates
  without a full extract. The `algorithm` field and the dataset build phases are structured to
  admit this without a breaking API change.
- **Ingress examples.** Ship reference manifests (HAProxy / NGINX / Gateway API) showing path-based
  routing across multiple `OSRMDeployment` Services.
- **Selectable load mode.** *(Resolved by [proposal 0004](./0004-load-modes-and-algorithm.md):
  `spec.serving.loadMode: mmap`; memory sizing per mode stays open.)* Implement `spec.loadMode`
  beyond the default `heap` — notably `mmap`
  (mode 2), which trades committed RAM for filesystem cache and could significantly cut per-pod
  memory cost when the paging performance is acceptable. Needs the sizing policy to adjust memory
  requests per mode and pairs best with fast block storage (see [OSRM data load modes](#osrm-data-load-modes)).
- **Upstream sources beyond Geofabrik.** Allow custom PBF sources / private mirrors.
- **Data validation depth.** Define the exact post-deploy checks (endpoints, sample routes,
  expected data coverage) that gate promotion.
- **Observability: metrics & events.** *(Metrics delivered by [proposal 0007](./0007-operator-metrics.md), without an in-flight builds gauge; the event audit is a follow-up there.)* Expose Prometheus metrics from the controller (counters for
  failed/succeeded upgrades, rollbacks, build failures; gauges for active dataset age, in-flight
  builds) and emit Kubernetes `Events` on notable transitions. Combined with the status
  `Conditions`, this lets users monitor and alert through their existing Prometheus/Alertmanager
  stack — the idiomatic operator approach, and the preferred first step.
- **Notification channels (`OSRMNotification`?).** *(Closed as not planned by [proposal 0007](./0007-operator-metrics.md).)* Optionally, a CRD to configure operator-native
  notifications (e.g. Slack) on failed upgrades/deployments. Weigh against the metrics/events path:
  it reinvents alert routing that Alertmanager already does and pulls webhook-secret management,
  delivery retries, and rate-limiting into the operator, so it's mainly worth it for users without a
  monitoring stack. Likely a later, demand-gated addition rather than the primary alerting path.
