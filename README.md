# osrm-operator

A Kubernetes operator that manages the full lifecycle of [OSRM](https://github.com/Project-OSRM/osrm-backend)
(Open Source Routing Machine) servers: map-data download and compilation, storage
provisioning, rolling upgrades on a user-defined cadence, rollback, and garbage collection.

---

## Table of contents

- [osrm-operator](#osrm-operator)
  - [Table of contents](#table-of-contents)
  - [Goals and scope](#goals-and-scope)
    - [Design decisions (locked)](#design-decisions-locked)
  - [Background: why OSRM is hard to operate](#background-why-osrm-is-hard-to-operate)
  - [Architecture](#architecture)
  - [Custom resources](#custom-resources)
    - [OSRMDeployment (user-facing)](#osrmdeployment-user-facing)
    - [OSRMDataset (internal)](#osrmdataset-internal)
  - [Controllers and reconciliation](#controllers-and-reconciliation)
    - [OSRMDeployment controller](#osrmdeployment-controller)
    - [OSRMDataset controller](#osrmdataset-controller)
  - [Update cadence](#update-cadence)
  - [Operator configuration](#operator-configuration)
  - [Storage abstraction](#storage-abstraction)
  - [Serving details](#serving-details)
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

| Decision | Choice | Rationale |
| --- | --- | --- |
| Framework | Go + kubebuilder / controller-runtime | Standard, best-supported operator stack; strong typing and CRD codegen. |
| Algorithm | CH only (v1) | Easier to start with; `algorithm` field reserved for MLD later. |
| Storage | Abstract `StorageProvider` interface | GCP regional PD is the first implementation; |
| Exposure | Out of scope | Operator exposes a Service; the user owns Ingress/Gateway. |

---

## Background: why OSRM is hard to operate

OSRM splits cleanly into an **offline preprocessing** phase and an **online serving** phase, with
very different resource profiles. The operator's whole shape follows from this split.

**Preprocessing (CH).** A batch job downloads an OpenStreetMap extract
(`{region}-latest.osm.pbf`) from Geofabrik, then runs `osrm-extract -p <profile>.lua` followed by
`osrm-contract`. This is CPU- and memory-heavy — far heavier than serving (e.g. Asia/car needs
~225Gi to compile but ~48Gi to serve). Because it is CH, **every** map-data change requires a full
extract + contract; there is no cheap incremental update path.

**Serving.** `osrm-routed --algorithm ch` loads the compiled dataset and serves HTTP. Two facts
dominate the design:

- **Startup is slow.** Loading a large continent can take on the order of 10+ minutes before the
  server is ready. Probes must tolerate this.
- **Datasets are large and version-coupled.** The compiled `.osrm.*` files are tens to hundreds of
  GB and only load with the OSRM version that produced them. So *(data version, backend version)*
  is a single indivisible identity.

**Data version identity.** Geofabrik publishes a `.osm.pbf.md5` alongside each extract. The md5 is
the natural version identifier for the map data. Combined with the backend image tag, the pair
`(dataMD5, backendVersion)` uniquely identifies a materialized dataset.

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

```
                 ┌─────────────────────────────────────────────┐
   user edits →  │            OSRMDeployment (CR)               │
                 │  region, profile, replicas, backendVersion,  │
                 │  updateInterval/window, resources            │
                 └───────────────┬─────────────────────────────┘
                                 │ owns / references
             creates when due ┌──▼───────────────┐   points active →  Deployment + Service + HPA + PDB
                              │   OSRMDataset (CR) │   (serving)
                              │  region, profile,  │
                              │  dataMD5, backend  │
                              │  → ReadOnly PVC     │
                              └──┬───────────────────┘
                                 │ owns
                        ┌────────▼─────────┐
                        │ compile Job, PVs, │
                        │ PVCs, cloud disk  │
                        └───────────────────┘
```

- **`OSRMDeployment`** is the only resource users create. It describes the desired serving state and
  the upgrade cadence.
- **`OSRMDataset`** is internal (created by the operator, not by users). It is an immutable,
  content-addressed build artifact identified by `(region, profile, dataMD5, backendVersion)`. It
  owns the compile job and the storage lifecycle and, when Ready, exposes a ReadOnly PVC.

The `OSRMDeployment` controller decides *when* to build a new dataset and *which* dataset is
currently active; the `OSRMDataset` controller does the actual download → compile → storage-swap
work. This separation gives natural rollback (keep the last N datasets and flip the pointer) and
isolates the dangerous storage swap inside a single object's lifecycle.

---

## Custom resources

### OSRMDeployment (user-facing)

```go
type OSRMDeploymentSpec struct {
    // Geofabrik path, e.g. "europe", "north-america", or "europe/sweden".
    Region string `json:"region"`

    // OSRM Lua profile: "car" or "bicycle" (v1). Selects the .lua used by osrm-extract.
    Profile string `json:"profile"`

    // OSRM backend image tag, e.g. "v5.27.1". Editing this triggers an immediate upgrade.
    BackendVersion string `json:"backendVersion"`

    // Routing algorithm. v1: "ch" only. Reserved for "mld".
    // +kubebuilder:default=ch
    Algorithm string `json:"algorithm,omitempty"`

    // Serving replica bounds / autoscaling.
    MinReplicas int32            `json:"minReplicas"`
    MaxReplicas int32            `json:"maxReplicas,omitempty"`
    Autoscaling *AutoscalingSpec `json:"autoscaling,omitempty"`

    // How often to check upstream for new map data and rebuild. e.g. "360h" (15 days).
    UpdateInterval metav1.Duration `json:"updateInterval"`

    // Optional maintenance window constraining WHEN a scheduled build may start.
    UpdateWindow *MaintenanceWindow `json:"updateWindow,omitempty"`

    // Optional overrides. If unset, the operator uses a sizing policy (see Serving details).
    // Compile and serve have very different footprints, so they are specified separately.
    Resources *ResourceOverrides `json:"resources,omitempty"`

    // Number of previous datasets to retain for rollback. Default 5.
    // +kubebuilder:default=5
    HistoryLimit int32 `json:"historyLimit,omitempty"`

    // Pin to a specific map-data md5 for reproducibility; disables scheduled data upgrades.
    PinnedDataMD5 string `json:"pinnedDataMD5,omitempty"`

    // Scheduling: node selection / tolerations for serving pods and for compile jobs.
    Placement *PlacementSpec `json:"placement,omitempty"`
}

type OSRMDeploymentStatus struct {
    Phase              string             `json:"phase"` // Pending|Building|Deploying|Validating|Ready|Degraded
    ActiveDatasetRef   string             `json:"activeDatasetRef,omitempty"`
    ActiveDataMD5      string             `json:"activeDataMD5,omitempty"`
    ActiveBackend      string             `json:"activeBackend,omitempty"`
    PendingDatasetRef  string             `json:"pendingDatasetRef,omitempty"`
    LastUpgradeTime    *metav1.Time       `json:"lastUpgradeTime,omitempty"`
    NextUpgradeTime    *metav1.Time       `json:"nextUpgradeTime,omitempty"`
    ServiceName        string             `json:"serviceName,omitempty"`
    ObservedGeneration int64              `json:"observedGeneration,omitempty"`
    Conditions         []metav1.Condition `json:"conditions,omitempty"`
}
```

Notes:

- `region` accepts a Geofabrik continent or a country sub-path (`europe/sweden`); the operator
  sanitizes the trailing path segment for resource names.
- `updateInterval` is the user's cadence knob (their "every 15 days"). `updateWindow` optionally
  constrains the wall-clock time the rebuild may begin (e.g. off-peak).
- Editing `backendVersion`, `profile`, or `algorithm` is an explicit intent change and triggers an
  **immediate** upgrade, independent of the cadence.
- `pinnedDataMD5` freezes the data version for reproducibility and disables scheduled data rebuilds.

### OSRMDataset (internal)

Created by the operator, never by users. Immutable and content-addressed.

```go
type OSRMDatasetSpec struct {
    Region         string `json:"region"`
    Profile        string `json:"profile"`
    Algorithm      string `json:"algorithm"`
    BackendVersion string `json:"backendVersion"`
    // The upstream md5 this dataset was built from (its content address).
    DataMD5        string `json:"dataMD5"`

    // Storage sizing and provider selection.
    StorageClass string            `json:"storageClass"`
    StorageSize  resource.Quantity `json:"storageSize"`

    // Scheduling for the compile job (typically a dedicated, tainted node pool).
    Placement        *PlacementSpec              `json:"placement,omitempty"`
    CompileResources corev1.ResourceRequirements `json:"compileResources,omitempty"`
}

type OSRMDatasetStatus struct {
    // NeedsStorage → Downloading → Compiling → SwitchingStorage → Ready | Failed
    Phase          string             `json:"phase"`
    ReadOnlyPVC    string             `json:"readOnlyPVC,omitempty"` // set when Ready
    JobRef         string             `json:"jobRef,omitempty"`
    Message        string             `json:"message,omitempty"`
    StartTime      *metav1.Time       `json:"startTime,omitempty"`
    CompletionTime *metav1.Time       `json:"completionTime,omitempty"`
    Conditions     []metav1.Condition `json:"conditions,omitempty"`
}
```

The dataset name encodes its identity, e.g. `osrm-<region>-<profile>-<backend>-<md5-short>`, so a
given `(region, profile, backend, md5)` maps to exactly one dataset. Requesting a dataset that
already exists and is Ready is a no-op — this is what makes scheduled rebuilds idempotent when the
upstream data hasn't actually changed.

---

## Controllers and reconciliation

Both controllers are non-blocking: they observe current state, take at most one step toward the
goal, update status, and requeue. No step blocks on a long-running operation.

### OSRMDeployment controller

Responsibilities: decide when to upgrade, ensure the target `OSRMDataset` exists, roll the serving
Deployment to the active dataset, validate, and manage rollback + retention.

Reconcile logic (per pass):

1. **Resolve the desired data version.**
   - If `pinnedDataMD5` is set, use it.
   - Else if it is time to check (see [Update cadence](#update-cadence)) or the spec changed, fetch
     the latest md5 from the upstream provider.
   - Else, requeue at `nextUpgradeTime` and stop.
2. **Compute the target identity** `(region, profile, algorithm, backendVersion, dataMD5)`.
   - If it equals `status.activeDatasetRef`'s identity → nothing to do; ensure serving resources
     match spec (replicas, resources), then requeue at `nextUpgradeTime`.
3. **Ensure the target `OSRMDataset` exists.** Create it if missing (subject to the operator's
   global build-concurrency cap and the overlap guard). Set `status.pendingDatasetRef` and phase
   `Building`.
4. **Wait for the dataset to become Ready** (observed via watch, not a blocking loop). While
   pending, keep serving the current active dataset.
5. **Roll out.** Once the target dataset is Ready, apply/patch the Deployment to mount the dataset's
   ReadOnly PVC and set the `(dataMD5, backendVersion)` labels. Ensure Service, HPA, PDB. Phase
   `Deploying`.
6. **Validate.** After the rollout reports available replicas, run post-deploy checks (endpoint +
   sample route/data checks) as a status condition. Phase `Validating`.
7. **Promote or roll back.**
   - On success: set `activeDatasetRef` = target, record `lastUpgradeTime`, bump
     `nextUpgradeTime`, phase `Ready`.
   - On failure: roll the Deployment back to the previous active dataset, mark `Degraded`, emit an
     event/alert. The previous dataset is still materialized because of retention.
8. **Retention / GC.** Ensure only the newest `historyLimit` datasets for this deployment are kept
   (see [Garbage collection](#garbage-collection)).

Phases: `Pending → Building → Deploying → Validating → Ready` (or `Degraded`).

### OSRMDataset controller

Responsibilities: own the download → compile → storage-swap lifecycle for one immutable dataset.
This is where the risky, ordering-dependent storage swap lives, guarded by a **finalizer** and
explicit phase so it is resumable after a controller restart.

State machine:

```
NeedsStorage ──▶ Downloading ──▶ Compiling ──▶ SwitchingStorage ──▶ Ready
      │               │              │                │
      └───────────────┴──────────────┴────────────────┴──▶ Failed
```

- **NeedsStorage** — acquire a build slot from the global concurrency limiter; if none is
  available, stay pending and requeue. Once admitted, provision the RWO PVC (via the storage
  provider). → `Downloading`.
- **Downloading / Compiling** — create the compile Job (download PBF, `osrm-extract`,
  `osrm-contract`) on the compile node pool; watch it. On success → `SwitchingStorage`. The Job is
  marked not-safe-to-evict so the autoscaler won't kill a multi-hour compile.
- **SwitchingStorage** — the ordered swap, each sub-step idempotent and checkpointed in status:
  1. Create the ReadOnlyMany PV over the same underlying disk (provider copies volume handle /
     attributes / node affinity; reclaim policy `Delete`).
  2. Delete the compile Job (so nothing mounts RW).
  3. Delete the RW PV/PVC.
  4. Create and bind the ReadOnly PVC.
  Set `status.readOnlyPVC`, release the build slot, and → `Ready`.
- **Ready** — terminal success; the ReadOnly PVC is available for serving.
- **Failed** — terminal failure with a reason; release the build slot. The parent decides whether
  to retry with a new dataset.

A finalizer ensures that on deletion the provider tears down the ReadOnly PV/PVC and underlying
disk in the correct order.

---

## Update cadence

The cadence is owned entirely by the `OSRMDeployment` controller — no external watcher, no push
events. Upstream map data changes fast, so the user controls how often a rebuild happens.

**Timer.** `status.nextUpgradeTime` drives requeues: each reconcile returns
`RequeueAfter = nextUpgradeTime - now`. When the window arrives, the controller fetches the latest
upstream md5. If it differs from the active dataset, it starts a new dataset; either way it sets
`nextUpgradeTime += updateInterval`.

**Idempotency.** Because datasets are content-addressed by md5, a window that fires when the data
hasn't actually changed produces a no-op instead of a redundant rebuild.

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

**Manual override.** A `pinnedDataMD5` field pins the data version (reproducibility, disables
scheduled data rebuilds); an annotation (e.g. `osrm.operator/force-upgrade`) requests an immediate
rebuild-and-check regardless of the timer.

---

## Operator configuration

Settings that are cluster-wide (not per-deployment) are configured on the **operator Deployment**
itself — via flags / environment / a config `ConfigMap`, surfaced as Helm values. These are
operator-admin concerns, not something individual `OSRMDeployment` authors should set.

| Setting | Flag / value | Default | Purpose |
| --- | --- | --- | --- |
| Max parallel upgrades | `--max-parallel-upgrades` / `maxParallelUpgrades` | `2` | Hard cap on concurrent in-flight `OSRMDataset` builds across the whole cluster. Prevents many deployments from spawning huge compile jobs simultaneously and exhausting the compile node pool. |
| Cadence jitter | `--upgrade-jitter` | `10%` | Random spread applied to `nextUpgradeTime` to desynchronize deployments sharing an interval. |
| Default storage class | `--default-storage-class` | — | Storage class used when a deployment doesn't override it. |
| Default storage size | `--default-storage-size` | `200Gi` | Disk size for compile/serve volumes when not overridden. |
| Compile node pool | `--compile-placement` | — | Default node selector / tolerations for compile jobs. |
| Serve node pool | `--serve-placement` | — | Default node selector / tolerations for serving pods. |
| Upstream base URL | `--geofabrik-base-url` | `https://download.geofabrik.de` | Allows private mirrors. |

**Build-concurrency limiter.** `maxParallelUpgrades` is enforced as a shared, cluster-wide
semaphore. A dataset entering `NeedsStorage` must acquire a slot before provisioning storage or
creating a compile Job; the slot is released when the dataset reaches `Ready` or `Failed`. Because
admission is gated on acquiring a slot (not on wall-clock timing), the cap holds even when a
controller restarts mid-build — on restart the limiter is rebuilt by counting datasets currently in
a non-terminal build phase.

---

## Storage abstraction

The RWO→ROM swap is the most cloud-specific and most fragile part of the system. It is hidden
behind a provider interface so the workflow stays identical across clouds while the disk mechanics
vary.

```go
type StorageProvider interface {
    // Provision a ReadWriteOnce claim used by the compile job.
    EnsureReadWriteClaim(ctx context.Context, ds *OSRMDataset) (pvcName string, err error)

    // Create a ReadOnlyMany PV over the SAME underlying disk as the RW claim,
    // copying whatever provider metadata is needed (CSI volume handle, attributes,
    // node affinity), with reclaim policy Delete.
    PromoteToReadOnlyMany(ctx context.Context, ds *OSRMDataset, rwPVC string) (roPVCName string, err error)

    // Delete the RW PV/PVC once nothing mounts them.
    ReleaseReadWrite(ctx context.Context, ds *OSRMDataset, rwPVC string) error

    // Tear down the ReadOnly PV/PVC and underlying disk (called from the finalizer).
    Teardown(ctx context.Context, ds *OSRMDataset, roPVC string) error
}
```

**First implementation: GCP regional PD.** Regional persistent disks replicate across up to two
zones; the storage class and node pools must target the same two zones. Promotion copies the CSI
`volumeHandle`, `volumeAttributes`, annotations, and node affinity from the RW PV onto a new ROM PV
and sets `read_only: true` with reclaim policy `Delete`.

The interface deliberately encodes the *ordering* (`EnsureReadWriteClaim` → compile →
`PromoteToReadOnlyMany` → `ReleaseReadWrite`, and `Teardown` on delete) so a future provider (EBS,
Azure Disk, CSI snapshots, or an object-store + init-container approach) only implements the disk
mechanics, not the lifecycle logic.

---

## Serving details

The serving Deployment carries over the hard-won operational settings from the current script:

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
- **Serve command (CH):** `osrm-routed --algorithm ch --max-table-size <N> /data/<region>-latest.osm`.

**Sizing policy.** Compile and serve have very different footprints (compile needs multiples of the
serve memory). The operator ships a default sizing policy keyed by `(profile, region)` derived from
current production numbers, overridable per deployment via `spec.resources`. Compile-job resources
live on the `OSRMDataset`; serve resources on the `OSRMDeployment`.

---

## Rollback

Rollback is cheap because previous datasets remain materialized (retention keeps the last
`historyLimit`).

- **Automatic:** if post-deploy validation fails after an upgrade, the controller rolls the
  Deployment back to the previous active dataset's ReadOnly PVC and marks the deployment `Degraded`.
- **Manual:** setting `pinnedDataMD5` (or reverting `backendVersion`) to a retained version flips
  the active pointer back.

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

- **MLD support.** Adding `algorithm: mld` would introduce a `partition` + `customize` pipeline and,
  crucially, a cheap "re-customize only" path for weight/traffic updates without a full extract.
  The `algorithm` field and the dataset build phases are structured to admit this without a
  breaking API change.
- **Ingress examples.** Ship reference manifests (HAProxy / NGINX / Gateway API) showing path-based
  routing across multiple `OSRMDeployment` Services.
- **Upstream sources beyond Geofabrik.** Allow custom PBF sources / private mirrors.
- **Data validation depth.** Define the exact post-deploy checks (endpoints, sample routes,
  expected data coverage) that gate promotion.
