# Proposal 0003 — OSRMDeployment API: pinning, spec layout, and dataset naming

|                          |                                                                                        |
| ------------------------ | -------------------------------------------------------------------------------------- |
| **Status**               | Provisional (draft for discussion)                                                     |
| **Authors**              | @juliorenner                                                                           |
| **Created**              | 2026-08-17                                                                             |
| **Supersedes (in part)** | [Proposal 0001](./0001-osrm-operator.md) — pinning model, spec layout, dataset naming |

> **This proposal is the design-of-record for the `OSRMDeployment` API decisions.** Proposal 0001
> sketched the user-facing CRD before any controller code existed; planning the serving controller
> against the shipped `OSRMDataset` conventions (ADR-0001…0009) forced several of those sketches to
> firm up — and three of them to change: how a deployment pins a data version, how the spec is laid
> out, and how the operator names the datasets it creates. This document records each decision with
> its rationale, the way [proposal 0002](./0002-storage-strategy.md) did for storage. Where it
> conflicts with 0001, this document wins; the affected 0001 sections carry pointers back here.

## Summary

`OSRMDeployment`'s spec is **grouped by concern** (`spec.dataset` / `spec.serving` /
`spec.storage`), so the serving-vs-dataset decoupling is structural rather than conventional. The
data version is **pinned by date** (`spec.dataset.sourceDate`), replacing 0001's `pinnedDataset`
by-name field. Spec edits split into **three classes** with different reconcile behavior:
dataset-definition (immediate rebuild + safe swap), data-freshness (schedule-only), and
serving-config (in-place). The deployment's `backendVersion` is **desired build policy, not the
serving image tag** — the serving pod always runs the engine the served dataset was compiled with,
and `latest` is rejected on the deployment. Owned `OSRMDataset`s get **deterministic hash-based
names** (superseding 0001's `generateName` lock) so the get-or-create is race-free. Status carries
**observed fields** (`servedDataset`, `servedSourceDate`, `servedBackendVersion`, `targetDataset`,
`serviceName`, `observedGeneration`) alongside the authoritative conditions. Storage is snapshot-per-pod as
adopted in proposal 0002; this proposal only fixes where the fields live and flags two follow-ups.

---

## Table of contents

- [Proposal 0003 — OSRMDeployment API: pinning, spec layout, and dataset naming](#proposal-0003--osrmdeployment-api-pinning-spec-layout-and-dataset-naming)
  - [Summary](#summary)
  - [Table of contents](#table-of-contents)
  - [Product scope and defaults](#product-scope-and-defaults)
  - [Grouped spec layout](#grouped-spec-layout)
  - [Pinning: `sourceDate` is the pin](#pinning-sourcedate-is-the-pin)
  - [Three edit classes](#three-edit-classes)
    - [Where `spec.storage` fits (open question)](#where-specstorage-fits-open-question)
  - [Desired vs. effective backend version](#desired-vs-effective-backend-version)
    - [No `latest` on OSRMDeployment](#no-latest-on-osrmdeployment)
  - [Deterministic hash-based dataset naming](#deterministic-hash-based-dataset-naming)
    - [Recovery and collisions](#recovery-and-collisions)
  - [Observed status fields](#observed-status-fields)
  - [Scoping ADR-0001 for long-lived resources](#scoping-adr-0001-for-long-lived-resources)
  - [Upstream retention × pin-by-date](#upstream-retention--pin-by-date)
  - [Storage: snapshot-per-pod confirmed](#storage-snapshot-per-pod-confirmed)
  - [Prerequisite ownership follows consumption](#prerequisite-ownership-follows-consumption)
  - [Impact on proposals 0001 & 0002](#impact-on-proposals-0001--0002)
  - [Open questions](#open-questions)

---

## Product scope and defaults

Product-level decisions for the OSRMDeployment feature line, settled during planning and binding
on the delivery slices (tracked as GitHub issues under the "OSRMDeployment v1" milestone):

- **One `OSRMDeployment` per region+profile.** Chosen over a many-regions-per-CR shape: rollback
  stays independent per region, and it matches the operator's one-dataset-per-build grain. A
  multi-region convenience abstraction over many CRs is a possible later addition, not v1.
- **Parity with the internal deploy tool means *outcomes*, delivered through operator-native
  mechanisms — decided per feature.** The operator does not reproduce that tool's mechanisms: no
  external config repo, no RWO→ReadOnlyMany disk flip, no vendor-specific ingress coupling, no
  per-region hardcoded resource tables.
- **Exposure stops at the Service — permanently.** Promoted to [ADR-0010](../adr/0010-exposure-stops-at-the-service.md):
  Ingress/Gateway/DNS/TLS are the user's platform, never operator API surface.
- **Dataset upgrades are isolated from serving-config reconciliation.** Editing serving fields
  (replicas, resources) never triggers a dataset upgrade; upgrades happen only when the upgrade
  schedule fires — with one deliberate exception: editing a dataset-definition field
  (`backendVersion`) rebuilds immediately, because that is the user explicitly asking for a new
  dataset (see [Three edit classes](#three-edit-classes)).
- **Automatic upgrade is opt-in and off by default.** An `OSRMDeployment` with no schedule
  configured serves its pinned dataset indefinitely.
- **Fallback defaults to auto-revert to the last-known-good dataset.** Matches the replaced tool's
  behavior and avoids on-call toil; a halt-and-alert mode is a backlog option.
- **Outside the product's identity** (not deferred — never in scope): triggering test suites
  (load/perf or otherwise) from the operator or its rollouts, and managing edge, DNS, or TLS.
- **Deferred, eventually wanted:** post-deploy smoke checks in the swap gate, continuous
  upstream-staleness detection (vs. schedule-only), the halt-and-alert fallback mode, a
  multi-region abstraction, additional deployment/storage types.

## Grouped spec layout

Proposal 0001 listed the `OSRMDeployment` fields flat: `region`, `profile`, `backendVersion`,
`pinnedDataset`, `resources`, `storage`, … all siblings. This proposal groups them by concern:

```yaml
spec:
  dataset:            # what data to build and serve — identity of the dataset
    region: europe/monaco
    profile: car
    backendVersion: v6.0.0
    sourceDate: "260801"
  serving:            # how to serve it — replicas, resources, scheduling (grows over time)
    replicas: 2
  storage:            # where the bytes live — per proposal 0002
    storageClassName: standard-rwo
    size: 10Gi
```

The rationale is not tidiness. A core behavioral requirement of the serving controller is that
**editing serving configuration must never be misread as dataset intent** — bumping `replicas` or
`resources` must reconcile in place and must not trigger a multi-hour rebuild or a dataset swap.
With a flat spec that guarantee is a convention the reconciler has to uphold field-by-field; with a
grouped spec it is structural: everything under `spec.dataset` describes the dataset the deployment
wants, everything under `spec.serving` describes how to run the server, and the reconciler's edit
classification (next sections) falls directly out of the shape. New serving knobs (HPA, PDB,
placement, probes) land under `spec.serving` without any risk of blurring the boundary.

This supersedes 0001's flat field list. The field *semantics* 0001 documented (region as a
Geofabrik path of any depth, profile enum, etc.) carry over unchanged — only the layout and the
pinning field change.

## Pinning: `sourceDate` is the pin

Proposal 0001 pinned via `spec.pinnedDataset`: the name of a retained `OSRMDataset` object,
discovered with `kubectl get osrmdatasets`, with "empty = track latest". That model made the pin an
*indirection through an object name* — the user expresses "freeze on the data I had" by copying a
generated Kubernetes name into the spec.

This proposal makes the date itself the pin: **`spec.dataset.sourceDate` set to a Geofabrik
`YYMMDD` freezes the deployment on that snapshot.** The pin is expressed in the same vocabulary as
the data's identity (0001 already established `(sourceDate, backendVersion)` as the dataset's
version identity), it survives dataset garbage collection (a date is meaningful even after the
object it once named is gone), and it is orthogonal to the engine version — see
[Desired vs. effective backend version](#desired-vs-effective-backend-version).

Rollout across slices:

- **Slice 1 (serving baseline)**: `sourceDate` is **required** — a deployment fully specifies the
  dataset it serves. There is no upgrade machinery yet, so there is nothing for "unset" to mean.
- **Scheduled upgrades** ([proposal 0005](./0005-scheduled-dataset-upgrade.md), shipped):
  `sourceDate` is **optional**. Unset means *track latest on the opt-in schedule* — on a
  `spec.upgrade.schedule` tick the controller resolves the newest upstream date and swaps if newer.
  Setting a date at any point freezes the deployment there (and doubles as manual rollback: set the
  previous date, the controller swaps back through the same safe-swap path).

A future **optional `spec.pinnedDataset` by-name override** — pin to a specific retained
`OSRMDataset` object, ignoring `spec.dataset` entirely while set — remains on the backlog for the
narrow case of "freeze on exactly this materialized artifact". It is an addition, not the primary
model, and nothing in this proposal blocks it (`+optional` field, non-breaking).

## Edit classes

With the grouped spec, every possible edit to an `OSRMDeployment` falls into one of these classes,
each with a distinct reconcile response. This section first named three; [proposal
0005](./0005-scheduled-dataset-upgrade.md) added the fourth, **upgrade policy**, and refined the
engine-version behavior: on an unpinned deployment a `backendVersion` edit checks upstream on the
same pass and builds the newest date on the new engine.

| Class                  | Fields                                    | Trigger                     | Response                                                       |
| ---------------------- | ----------------------------------------- | --------------------------- | -------------------------------------------------------------- |
| **Dataset-definition** | `spec.dataset.sourceDate`, `spec.dataset.backendVersion`, `spec.dataset.algorithm`, `spec.dataset.job.nodeSelector`, `spec.dataset.job.tolerations`, `spec.dataset.job.resources` | Spec edit (declared intent) | **Immediate** rebuild of the target dataset + safe swap        |
| **Data-freshness**     | the *served* date advancing               | `spec.upgrade.schedule` tick only | Resolve latest upstream date; swap only if newer than served |
| **Serving-config**     | `spec.serving.*`, including `spec.serving.loadMode` | Spec edit                   | In-place update of the serving Deployment/Service (SSA); never a swap |
| **Upgrade policy**     | `spec.upgrade.*`                          | Spec edit                   | Applies in place; never a rebuild or swap                      |

*(`spec.dataset.algorithm` and `spec.serving.loadMode` were added by
[proposal 0004](./0004-load-modes-and-algorithm.md).)*

This is 0001's "data cadence vs. spec changes are separate paths" idea, made precise. Two points
deserve emphasis:

- **`sourceDate` × `backendVersion` are orthogonal.** Bumping the engine on a pinned deployment
  rebuilds *the pinned date* on the new engine — it does not silently advance the data. Advancing
  the data on a pinned deployment means editing `sourceDate` (also a dataset-definition edit, and
  the recovery path for expired pins — see
  [Upstream retention × pin-by-date](#upstream-retention--pin-by-date)). Only an *unset*
  `sourceDate` ever moves on the schedule.
- **Data-freshness is the only class gated by the schedule**, and the schedule is opt-in: with no
  `spec.upgrade` set, the served data never moves on its own.

### Where `spec.storage` fits (open question)

`spec.storage` fits none of the three classes cleanly. Its values feed both the build (compile PVC
size, snapshot class) and the serving pods (per-pod ephemeral volume size and class), but it is not
part of the dataset's identity hash — so a live edit would flow straight into the pod template in
place, and e.g. shrinking `size` below the snapshot's restore size would break every future per-pod
restore. Until its class is decided (most likely dataset-definition, joining the hash), **Slice 1
freezes `spec.storage` with CEL** — edits are rejected at admission, and changing storage means
delete + recreate.

Related flagged follow-up: today one `storage.size` sizes both the build PVC and every per-pod
serve disk. Compile scratch needs can exceed serve needs, so a future **`serveSize` split** (build
size vs. per-pod serve size) is anticipated; it would slot into `spec.storage` as an `+optional`
field without breaking changes.

## Desired vs. effective backend version

`spec.dataset.backendVersion` is **desired build policy**: the engine version the operator should
compile the *next* dataset with. It is deliberately *not* the serving image tag. The serving pod
always runs the engine version recorded on the dataset it serves (surfaced as
`status.servedBackendVersion`, resolved via `status.servedDataset`), because compiled OSRM data
only loads with the OSRM version that produced it — 0001's "*(data version, backend version)* is a
single indivisible identity", now with a concrete API consequence:

- After a `backendVersion` bump, the pods keep running the *old* engine until the rebuild on the
  new engine completes and the safe swap promotes it. Desired and effective versions legitimately
  differ during that window (and indefinitely, if the rebuild terminally fails).
- A pinned or rolled-back older dataset serves on the engine it was compiled with, regardless of
  what the spec currently says.

### No `latest` on OSRMDeployment

`spec.dataset.backendVersion` is **required, with no default, and CEL-validated to reject
`latest`** (`self != 'latest'`). The tag `latest` breaks the version-coupling guarantee in a way
the operator cannot detect at admission: `:latest` implies `imagePullPolicy: Always` on every
future pod, so the compile Job and a serving pod created later can pull *different* binaries behind
the same tag — and OSRM crash-loops when the engine doesn't match the data it is handed. A moving
tag also makes `status.servedBackendVersion` meaningless. Rejecting it costs the user one explicit
version string.

Two boundaries of this rule:

- **The dataset-level `latest` default stays.** `OSRMDataset` is an internal, one-shot resource; a
  user creating one directly gets the existing default and owns the consequences. The deployment,
  which promises a coherent long-lived serving state, is where the rule bites.
- **Digest pinning is post-v1 hardening.** Recording the image *digest* at build time and serving
  by digest would close the residual gap (a mutable version tag), but it is deferred; the no-`latest`
  rule removes the common failure mode now.

## Deterministic hash-based dataset naming

Proposal 0001 locked dataset names as opaque and `metav1.GenerateName`-based. This proposal
supersedes that lock: the `OSRMDeployment` controller names the datasets it creates
**deterministically**:

```
<deploymentName>-<shortHash(region|profile|sourceDate|backendVersion)>
```

with an 8–10-character hex hash and the deployment name truncated so the total stays **≤ ~53
characters** — the dataset name feeds both a label value and the `<name>-compile` Job name, so the
binding limit is 63 and headroom is deliberate. Later fields joined the tuple under one rule — the
default value contributes nothing, so existing names never move on upgrade: the `spec.dataset.job`
scheduling pair and resources block, and `spec.dataset.algorithm` (`mld` only; see
[proposal 0004](./0004-load-modes-and-algorithm.md)).

The reason is a correctness bug in `generateName` + get-or-create. The controller's reconcile is
"ensure the target dataset exists": with generated names there is no *get* that can find the object
— the controller must track what it created, and a crash after create (or a stale cache on the
next pass) makes it create *again*. For most resources a duplicate is noise; here a duplicate is a
**second multi-hour, hundreds-of-GB compile Job**. With a deterministic name the same race
collapses to an `AlreadyExists` no-op — create-if-missing is idempotent by construction, no
bookkeeping, no cache-freshness dependency.

This honors what 0001's naming rationale was actually protecting: that content attributes live in
`spec` and printer columns, **not parsed out of names**. The hash form keeps the name opaque to
humans and tools — nobody can (or should) reverse a hash to learn the region — while making it a
pure function of the identity tuple for the one consumer that needs determinism: the reconciler.

### Recovery and collisions

Two consequences follow, and both resolve cleanly:

- **Same-tuple recovery under a pinned date is manual delete + recreate.** If a dataset for a
  pinned tuple terminally fails and the user wants to retry *the same tuple*, they delete the
  failed dataset (per ADR-0003, recovery is delete + recreate, never edit) and the controller
  recreates it at the same name. *Automated* recovery, by contrast, always advances the tuple (a
  new `sourceDate` or `backendVersion` → a new hash → a new name), so a terminal tombstone at the
  old name never collides with the controller's next target.
- **Verify before adopt.** On get, the controller checks `metav1.IsControlledBy` before trusting
  an object at the target name. An existing dataset at that name *not* owned by this deployment is
  a conflict condition (reason `DatasetConflict` — on `Ready=False` before anything is served, on
  `DatasetUpToDate=False` once serving), never silently adopted — the same rule the dataset
  controller applies to its own children (ADR-0008).

## Observed status fields

Alongside the authoritative `Ready` condition, `OSRMDeployment.status` carries observed fields:

| Field                  | Meaning                                                                                     |
| ---------------------- | ------------------------------------------------------------------------------------------- |
| `servedDataset`        | Name of the `OSRMDataset` currently served                                                  |
| `servedSourceDate`     | The served dataset's `sourceDate`                                                           |
| `servedBackendVersion` | The engine version the served dataset was compiled with                                     |
| `servedAlgorithm`      | The routing algorithm the served dataset was compiled for (`ch` \| `mld`; [proposal 0004](./0004-load-modes-and-algorithm.md)) |
| `targetDataset`        | The `OSRMDataset` being built/rolled toward while a swap is pending; cleared once served == target |
| `serviceName`          | The `ClusterIP` Service exposing the deployment                                             |
| `observedGeneration`   | Spec generation this status reflects (ADR-0001)                                             |

This is consistent with ADR-0001, not a departure from it: **conditions remain the source of truth
for state** (there is still no phase enum), and these fields are the Kubernetes API conventions'
"typical status properties" — observed facts a client needs that don't belong in a condition
message. `servedSourceDate`/`servedBackendVersion` are exactly how the desired-vs-effective split
above becomes observable, and `servedDataset` is what a future by-name pin or rollback tooling
reads.

## Scoping ADR-0001 for long-lived resources

ADR-0001 closes with "new controllers (e.g. `OSRMDeployment`) should mirror this shape". This
proposal scopes that instruction: the ADR's conventions were written for a **one-shot** resource,
and two of them do not transfer to a long-lived one.

- **`Finished` and the terminal short-circuit are one-shot conventions.** An `OSRMDataset` has a
  final state; a serving deployment does not — it must keep reconciling for as long as it exists
  (serving-config edits, schedule ticks, drift in owned resources). `OSRMDeployment` therefore
  carries **`Ready`** ("serving traffic") plus the dataset-currency condition
  **`DatasetUpToDate`** — no `Finished` condition, and no top-of-reconcile short-circuit.
- **"Terminal" means persists-until-corrected, not reconcile-stop.** For the deployment,
  human-fixable failure states (`StorageClassNotFound`, `DatasetConflict`, `DatasetFailed`, …) are
  terminal in the sense that no amount of retrying fixes them — the condition persists until a spec
  edit or a cluster change corrects the cause, re-checked on the fixed `terminalRequeueAfter`
  interval. The resource never becomes inert.

Everything else in ADR-0001 transfers unchanged: single `setReady` chokepoint, deferred `MergeFrom`
status patch, `observedGeneration`, `Owns`-driven watches, warning-only events.

## Upstream retention × pin-by-date

Geofabrik keeps daily extracts for about **one week**, first-of-month extracts for a few months,
and 1 January extracts indefinitely (verified in [proposal 0005](./0005-scheduled-dataset-upgrade.md);
this section first said "roughly 90 days", which was wrong). Pin-by-date interacts with that
window in a way worth stating explicitly:

- **Serving is unaffected.** A deployment pinned to a date older than the retention window keeps
  serving indefinitely — the data lives on the operator's durable `VolumeSnapshot`, and per-pod
  restores never touch the upstream source.
- **Any rebuild path terminally fails.** An engine bump on the expired pin, or a delete + recreate
  of the dataset, needs the source bytes again — and the dated URL now 404s. The build fails
  terminally with `SourceNotFound` (the existing dataset semantics; ADR-0003/0004). Before
  anything is served the deployment surfaces this as `Ready=False, Reason=DatasetFailed` carrying
  the dataset's reason; once serving, it surfaces as `DatasetUpToDate=False,
  Reason=TargetDatasetFailed` while `Ready` stays `True` — the pinned data keeps serving, and
  Ready means "serving traffic".
- **Recovery is advancing `sourceDate`, or unpinning.** There is no way to rebuild bytes the
  upstream no longer publishes; the fix is a spec edit to a date within the window, or removing the
  pin so a schedule tracks upstream. The operator never silently substitutes different bytes — the
  same principle behind 0001's `DataLost` terminality.

The practical guidance for users: a pin is safe for *serving* forever, but a pin older than a week
has usually lost its rebuild path. Use `spec.upgrade` to follow upstream, or pin to a first-of-month
date when a stable rebuild path matters more than freshness.

## Storage: snapshot-per-pod confirmed

This proposal **confirms proposal 0002 as adopted**: serving storage is snapshot-per-pod via
generic ephemeral volumes, `StorageSpec` is `storageClassName` + `size` + optional
`snapshotClassName` (no `strategy`), and the storage-prerequisite checks surface 0002's named
conditions (see [Prerequisite ownership follows consumption](#prerequisite-ownership-follows-consumption)
for which CR surfaces which). Two clarifications from the serving-controller planning:

- **The build-PVC deletion race is a non-issue.** The dataset controller deletes the build PVC
  before the dataset finishes (ADR-0009). Serving pods never mount that PVC — every per-pod volume
  restores from the `VolumeSnapshot` — so there is no window in which serving depends on an object
  scheduled for deletion.
- **Package per concern, not per kind.** The serving Deployment and Service are one concern
  (standing up the server) and share one handler package (`internal/serving`), per ADR-0002's
  decomposition rule. Kind-per-package would split a single reconcile step across two packages for
  no boundary gain.

Also see [Where `spec.storage` fits](#where-specstorage-fits-open-question) for the edit-class
question and the future `serveSize` split, and 0002's production note on snapshot-restore rate
limits (added by this proposal's edit list below).

## Prerequisite ownership follows consumption

The prerequisite checks split by who *consumes* the cluster resource, under one rule that scales
to future deployment/storage types: **the dataset validates build prerequisites; each deployment
type validates its own consumption prerequisites.**

- **`OSRMDataset` gates on its build-time prerequisites** — the referenced StorageClass exists
  (build PVC) and the named-or-default VolumeSnapshotClass resolves (`VolumeSnapshot` creation) —
  **before provisioning anything**, so a standalone dataset fails fast with
  `StorageClassNotFound` / `SnapshotAPIMissing` / `SnapshotClassNotFound` instead of a
  forever-Pending PVC or a wasted compile. The gate **polls** (`Ready=False` + requeue, never
  `Finished=True`): a corrected cluster resumes the build on the next poll with no CR edits —
  terminal failure here would force delete + recreate of an immutable resource for a fault that
  was never in its spec. The gate is scoped to the pre-provisioning window (skipped once the
  build PVC exists), so a StorageClass deleted mid-build cannot stall a running build.
- **`OSRMDeployment` keeps exactly one check** — the StorageClass exists *and* binds
  `WaitForFirstConsumer`, which is a requirement of the snapshot-per-pod serving mode, not of the
  dataset (a standalone dataset on an `Immediate` class is valid). A future serving mode brings
  its own consumption checks; the dataset never encodes one serving mode's assumptions.
- **The deployment relays a blocked dataset.** While the dataset is gate-blocked, the
  deployment's condition message (`DatasetNotReady` on `Ready` before anything is served,
  `BuildingDataset` on `DatasetUpToDate` once serving) embeds the dataset's own reason and
  message, so `kubectl get osrmdeployments` stays diagnosable without inspecting the dataset.

**Recovery caveat — storage fields are frozen into the dataset.** The dataset's identity hash
covers only `region|profile|sourceDate|backendVersion`; `spec.storage` is copied into the
CEL-immutable dataset spec but is *not* part of the name. A deployment created with a broken
`snapshotClassName` therefore mints a dataset that stays gate-blocked even after the deployment's
storage spec is corrected — the fix reaches new datasets only. Recovery is deleting the blocked
dataset (the deployment recreates it from the corrected spec) or advancing the identity tuple.
Cluster-side fixes (creating the missing class) need no intervention — the poll picks them up.

## Impact on proposals 0001 & 0002

Adopting this proposal makes the following edits (in the spirit of 0002's "Impact on proposal
0001" list; these land together with this document):

**Proposal 0001:**

1. **Supersession banner** under the front-matter table: superseded in part by this proposal
   (pinning model, spec layout, dataset naming) and by proposal 0002 (storage).
2. **"OSRMDeployment (user-facing)"** — the `pinnedDataset` bullet is replaced with the
   pin-by-`sourceDate` semantics (pointer here); a note records that the spec is grouped per this
   proposal.
3. **Naming prose** ("Data version identity" and "Why a separate, immutable dated-snapshot
   resource?") — bracketed notes that dataset naming is now deterministic-hash per this proposal;
   the `generateName` lock is superseded.
4. **"Storage abstraction"** — a leading note that proposal 0002 (adopted) supersedes the section:
   snapshot-per-pod generic ephemeral volumes, no `strategy` field.
5. **"Manual override"** (Update cadence) — the `pinnedDataset` mention is updated to the
   pin-by-date model; the by-name override is noted as backlog.

**Proposal 0002:**

6. **Status** — marked Adopted (accepted), with a cross-reference here.
7. **"Reconciler validation → named conditions"** — the "requeuing via `Watches` on the relevant
   resources" sentence is replaced with the shipped ADR-0001 idiom: terminal-until-corrected
   conditions re-checked on a fixed `terminalRequeueAfter` interval (no cluster-scoped `Watches`).
8. **Production constraint added** — GCP Compute Engine's ~6 disk-restores per snapshot per target
   zone per hour, its effect on HPA bursts / large rollouts, and the mitigations.
9. **Cross-references here** for the grouped `spec.storage` placement and the observed status
   fields.

## Open questions

1. **`spec.storage`'s edit class.** CEL-frozen in Slice 1; the standing question is whether it
   joins the dataset-identity hash (dataset-definition class) or gets bespoke in-place semantics
   for the serve-only parts once `serveSize` splits build sizing from serve sizing.
2. **By-name `pinnedDataset` override.** Backlogged; would ignore `spec.dataset` entirely while
   set. Needs a story for what happens when the named dataset is garbage-collected.
3. **Digest pinning.** Post-v1 hardening: record the backend image digest on the dataset at build
   time and serve by digest, closing the mutable-version-tag gap the no-`latest` rule narrows.
