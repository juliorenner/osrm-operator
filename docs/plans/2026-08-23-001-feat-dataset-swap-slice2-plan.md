---
title: OSRMDeployment Dataset Swap (Slice 2) - Plan
type: feat
date: 2026-08-23
artifact_contract: ce-unified-plan/v1
artifact_readiness: implementation-ready
product_contract_source: ce-plan-bootstrap
execution: code
issue: https://github.com/juliorenner/osrm-operator/issues/16
deepened: 2026-08-23
---

# OSRMDeployment Dataset Swap (Slice 2) - Plan

## Goal Capsule

- **Objective:** Implement issue #16 — dataset rollover on a live `OSRMDeployment`: create-and-swap to a new `OSRMDataset` via in-place server-side apply, then garbage-collect superseded datasets safely.
- **Authority hierarchy:** ADRs 0001–0011 and `docs/proposals/0003-osrmdeployment-api.md` are binding constraints; this plan decides within them. If implementation must contradict an ADR, stop and supersede the ADR explicitly rather than diverging.
- **Execution profile:** Code. Work on a feature branch, ship via PR (never commit on `main`). After editing `api/v1alpha1/*_types.go` or RBAC markers, run `make manifests generate` before anything else.
- **Stop conditions:** A finding that invalidates the GC safety gate (a way a deleted snapshot can still break a pod that the gate does not cover) stops implementation for re-planning. Everything else is implementer judgment.
- **Tail ownership:** The implementer owns the Verification Contract, including manual Kind verification — unit tests cannot exercise the GC gate (no ReplicaSets exist in envtest).

---

## Product Contract

### Summary

When `spec.dataset` changes, the controller builds the new dataset while the old one keeps serving, repoints the serving Deployment at the new snapshot in place via SSA once the build is Ready, and deletes every owned dataset that is neither served nor targeted — gated so a snapshot is never deleted while any ReplicaSet could still provision from it.

### Problem Frame

Slice 1 serves exactly one dataset per `OSRMDeployment`. Editing `spec.dataset` today flips the deployment to `Ready=False (DatasetNotReady)` for the entire multi-hour rebuild even though the old pods still serve traffic, and nothing ever deletes the superseded dataset — each swap would leak a multi-GB `VolumeSnapshot` and its `OSRMDataset` forever. Slice 2 turns a spec edit into a zero-downtime rollover with bounded storage.

### Key Decisions

- KD1. **Swap-window availability semantics: `Ready` means "serving traffic".** (session-settled: user-approved — chosen over flipping `Ready=False` during builds/rebuild failures: the old pods are still serving, so target-side state belongs on a separate condition.) While something is served, target-side conditions (building, terminally failed, conflicted) never touch `Ready`; swap state is surfaced on a dedicated `DatasetUpToDate` condition and `status.targetDataset`. Governs R24, R25.
- KD2. **GC breadth: keep at most {served, target}, delete every other owned dataset.** (session-settled: user-approved — chosen over GC-ing only the previously-served dataset: abandoned mid-build targets would otherwise leak snapshots and burn compute indefinitely.) Deleting an in-flight dataset cancels its compile Job via owner-ref cascade. Governs R26.
- KD3. **`spec.dataset.region` and `spec.dataset.profile` become CEL-immutable.** One `OSRMDeployment` is one region+profile endpoint (proposal 0003 product scope); "swapping" to a different region is a different endpoint, and the served/target status fields could not even show which region is live mid-swap. Changing endpoint identity means a new CR. Freezing now is non-breaking to relax later; the reverse is a breaking change. Governs R27.

### Requirements

R-IDs continue the OSRMDeployment feature line's stable series (R1–R23 defined at milestone planning; R5 and R6 are this slice's carried scope, R24+ are new decisions made in this plan).

**Swap (carried from milestone scope)**

- R5. `OSRMDeployment` owns the `OSRMDataset`s it serves: it creates them and garbage-collects superseded ones via owner references (ADR-0003, ADR-0009).
- R6. Moving to a new dataset is a create-and-swap: the controller creates the new `OSRMDataset` and updates the serving Deployment in place (server-side apply) to reference the new dataset's snapshot; it never mutates a built dataset.

**Swap-window behavior (new)**

- R24. While the deployment is serving, target-side failures never make it not-`Ready`: `Ready` stays `True` through target builds, terminally failed target builds, and target-name conflicts. Mid-life `Ready=False` is reserved for the serving side: zero available replicas (reason `Unavailable`) or a serving-resource ownership conflict (`DeploymentConflict`/`ServiceConflict`). Partial capacity is relayed, not recomputed: when the serving Deployment reports `Available=False` (any shortfall — `maxUnavailable: 0` makes its minimum equal desired), `Ready` stays `True` with the shortfall in its message from the Deployment's own counters (e.g. "serving 1/3 desired replicas"); no new status field.
- R25. Swap state is observable: a new `DatasetUpToDate` condition (`True` when served == target; `False` with a reason naming the swap phase or failure) and a `status.targetDataset` field set whenever the computed target differs from what is served. The `served*` status triple flips to the new dataset only when the rollout completes.
- R27. `spec.dataset.region` and `spec.dataset.profile` are immutable (CEL); recovery from a wrong region/profile is delete + recreate.

**Garbage collection (new)**

- R26. On every reconcile the controller deletes owned datasets outside the retention-biased keep-set (KTD2) — but only when the serving Deployment's rollout is observed complete on a fresh (uncached) read; while a rollout is in progress GC waits and retries on a short requeue. Delete failures are surfaced via a warning event.

### Acceptance Examples

- AE1. Happy swap. **Covers R6, R25.**
  - **Given** a deployment serving dataset A (`Ready=True`, `DatasetUpToDate=True`), **when** `spec.dataset.sourceDate` advances, **then** dataset B is created at its hash name; during the build `Ready=True`, `DatasetUpToDate=False (BuildingDataset)`, `status.targetDataset=B`, `servedDataset=A`; when B is Ready the Deployment is repointed via SSA; during rollout `DatasetUpToDate=False (RollingOut)`; after rollout `served*` names B, `targetDataset` clears, `DatasetUpToDate=True`.
- AE2. Superseded dataset GC. **Covers R5, R26.**
  - **Given** AE1's rollout is observed complete on a fresh read (all replicas updated and available — which implies the old ReplicaSet is drained; `revisionHistoryLimit=0` then prunes it), **then** dataset A is deleted, cascading its `VolumeSnapshot` — and until then, A is retained even though it is no longer served.
- AE3. Target build fails terminally. **Covers R24.**
  - **Given** a swap to a `sourceDate` whose upstream download 404s, **when** the target dataset finishes failed (`SourceNotFound`), **then** the deployment keeps serving A with `Ready=True`, and `DatasetUpToDate=False (TargetDatasetFailed)` embeds the dataset's reason/message. Recovery is another `spec.dataset` edit.
- AE4. Abandoned mid-build target. **Covers R26 (KD2).**
  - **Given** a swap to B is mid-build, **when** the user edits `spec.dataset` again to C, **then** B — never served, no longer targeted, no ReplicaSet referencing it — is deleted on the next reconcile, cancelling its compile Job via owner-ref cascade.
- AE5. Serving-config edit during a pending swap. **Covers R7 (Slice 1), R24.**
  - **Given** a swap to B is mid-build, **when** `spec.serving.replicas` changes, **then** the next apply carries it to the Deployment still running dataset A immediately — serving config always comes from current spec; only dataset identity comes from the served dataset during the window.

### Scope Boundaries

**Out of scope (later slices)**

- Health-gating the swap on probe success and automatic revert to last-known-good — Slice 3 (issue #17). In Slice 2 a stalled rollout simply holds at `DatasetUpToDate=False (RollingOut)` with the old dataset retained by the GC gate.
- Scheduled automatic upgrades and optional `sourceDate` ("track latest") — Slice 4 (issue #18). The only Slice 2 swap trigger is a dataset-definition spec edit; `sourceDate` stays required.
- Swap/upgrade events beyond the existing warning-event convention, metrics, notifications — Slice 5 (issue #19).

**Deferred to follow-up work**

- Revert to a just-deleted dataset identity: recreating a dataset while its old `VolumeSnapshot` is still Terminating can surface a transient ownership conflict on the recreated build. Accepted corner case for Slice 2 — recovery is waiting for the old snapshot's deletion to finish (or deleting the conflicted dataset to retry); revisit only if hit in practice.
- Not-yet-published `sourceDate` handling (issue #32): a date can 404 now and publish hours later (e.g. today's daily), which the dataset semantics currently classify as terminal `SourceNotFound` (ADR-0004). Whether that case should retry — and for how long, and for which dates — is its own design question and PR; the Slice 2 workaround is delete the failed dataset once the date publishes and the controller recreates it.

**Outside the product's identity / backlog (proposal 0003)**

- `serveSize` split, by-name `pinnedDataset` override, digest pinning.

---

## Planning Contract

### Key Technical Decisions

- KTD1. **Served-dataset resolution is live-derived with a completion gate; GC retention uses the union of sources, not the single resolution.** For feeding the apply payload, the served dataset is resolved by matching the live serving Deployment's pod-template ephemeral `dataSource` name against the listed owned datasets — flipping to the target only when the rollout-complete predicate holds (the existing four-way `servePhase` conjunction — `ObservedGeneration`, `UpdatedReplicas`, `Replicas`, `AvailableReplicas` — against current desired replicas). Fallback order when the live reference resolves to no owned dataset: `status.servedDataset` matched against owned datasets → target → nothing-served (initial-deploy semantics). Never build an apply payload from a dataset object that no longer exists. GC never keys on this single resolution — it retains the union per KTD2, so a manually deleted serving Deployment (or any stale/absent input) can only enlarge what is kept, never shrink it.
- KTD2. **The GC keep-set is a retention-biased union; release is gated on the serving Deployment's own rollout completion, read uncached.** A dataset is retained this pass if it is any of: the computed target; the dataset named by `status.servedDataset`; the dataset whose snapshot the serving Deployment's `spec.template` currently references (from the SSA apply response when the serving step ran, from a read otherwise); or the dataset named by the previous pass's `status.targetDataset` (read before the deferred status patch rewrites it — protects a just-abandoned target for one extra pass while its ReplicaSet materializes). Datasets outside the keep-set are deleted only when an **uncached** read (the manager's APIReader) of the serving Deployment shows the rollout complete — KTD1's four-way predicate — because `Replicas == UpdatedReplicas == desired` implies every old ReplicaSet is scaled to zero, a zero-replica ReplicaSet cannot create pods, and `revisionHistoryLimit: 0` (KTD3) then prunes it. An uncached NotFound also releases: no serving Deployment means no pods to protect. While the rollout is incomplete, GC waits and returns a short `RequeueAfter` (new constant beside `terminalRequeueAfter` in `internal/controller/osrmdataset_controller.go`) — the `Owns(Deployment)` watch usually fires first; the requeue is the backstop. Invariant, binding on every keep-set input: **a stale or absent input may only enlarge the keep-set** — and the release gate itself must be the fresh uncached read, never the informer cache, because a stale cached Deployment can report a *previous* rollout complete while the cluster is mid-swap. A deleted `VolumeSnapshot` does not affect already-bound PVCs (external-snapshotter's `volumesnapshot-as-source-protection` finalizer only guards `Pending` provisioning), so drained ReplicaSets are sufficient safety; full pod termination need not be awaited. No ReplicaSet reads, watches, or RBAC anywhere — the Deployment's aggregate counters carry the evidence (chosen over per-ReplicaSet inspection for simplicity; per-RS inspection remains available as hardening if real-world behavior ever contradicts the inference).
- KTD3. **The serving Deployment sets `revisionHistoryLimit: 0` and an explicit `progressDeadlineSeconds`.** History-retained, scaled-to-zero old ReplicaSets are `kubectl rollout undo` targets — an undo after snapshot deletion would recreate the stale-snapshot hazard out-of-band. The operator's rollback path is a spec edit (set the previous `sourceDate`, proposal 0003), so RS history serves no product purpose; at 0 the Deployment controller prunes drained RSes and the GC gate clears naturally. Pruning only touches zero-replica RSes, so it cannot race the gate. `progressDeadlineSeconds` must be set ≥ the serving container's startup-probe ceiling (~30 min of snapshot hydration per pod, `internal/serving/kubernetes.go`) plus margin — the 600s default would stamp every healthy swap `ProgressDeadlineExceeded`.
- KTD4. **Deletion is explicit, gated controller `Delete` calls — no finalizers, no reliance on cascade ordering for the gate.** Mirrors the build-PVC deletion idiom (`internal/storage/handler.go` `DeleteBuildPVC`): idempotent (NotFound = success), warning event + error-return backoff on failure, never blocks `Ready`. Children (compile Job, `VolumeSnapshot`) go via normal owner-ref background cascade — safe because the gate already guarantees nothing can provision from the snapshot.
- KTD5. **Package layout per ADR-0002:** `internal/dataset` gains list-owned/delete (`DeploymentLabels` selector + `IsControlledBy` verify-before-delete — labels alone are forgeable); `internal/serving` exposes the rollout-complete predicate, the live served-snapshot/template reference, and the uncached Deployment read; the controller orchestrates classification and sequencing. GC of datasets does not live in `serving`, and Deployment reading does not live in `dataset`.
- KTD6. **Reconcile-flow restructure: GC runs on every pass; prereq and target-side early-returns become target-scoped.** Today `checkStoragePrereqs` failures and dataset not-Ready/failed states return before the serving step, which would break serving continuity and would retain abandoned datasets for as long as a target is building or failed. Restructured: the serving apply (fed by the served dataset) runs whenever a served dataset resolves, and GC runs on **every** reconcile branch — including storage-prereq failures, target-not-Ready, target-failed, and initial deploy — with its template keep input coming from a read on branches where no apply happened. Storage-prereq failures and target-side failures only stop target creation and land on `DatasetUpToDate` (mid-life) or on `Ready` (initial deploy, nothing served yet — unchanged Slice 1 semantics). The single exception: serving-side conflicts (`DeploymentConflict`/`ServiceConflict`) keep today's `Ready=False` and skip GC — ownership is unclear, so delete nothing.

### High-Level Technical Design

Restructured reconcile flow (per-pass, level-based):

```mermaid
flowchart TB
  A[Fetch CR, arm deferred status patch] --> B[List owned datasets\nlabel selector + IsControlledBy]
  B --> C[Resolve served dataset\nKTD1: live Deployment ref -> status -> target]
  C --> D{Storage prereqs OK?}
  D -->|yes| E[Ensure target dataset exists\nhash name, create if missing]
  D -->|no: mid-life| F[DatasetUpToDate=False StorageClass reason]
  D -->|no: initial deploy| G[Ready=False StorageClass reason\nskip target + serving steps]
  E --> H{Target Ready?}
  F --> I
  H -->|yes| I[SSA apply serving Deployment + Service\nfed by: target if Ready+resolved-served==target-eligible,\nelse served dataset]
  H -->|no / failed / conflict| J[DatasetUpToDate=False\nBuildingDataset / TargetDatasetFailed / DatasetConflict] --> I
  G --> N
  I --> K{Serving conflict?}
  K -->|yes| L[Ready=False Deployment/ServiceConflict\nskip GC, return]
  K -->|no| M[Update served*/targetDataset status\nflip only on rollout-complete]
  M --> N[GC: delete owned datasets outside keep-set\ntarget + status.servedDataset + template-ref\n+ prior targetDataset -- KTD2]
  N --> O{Rollout complete on\nuncached read?}
  O -->|no: orphans pending| P[RequeueAfter gcRequeue]
  O -->|yes| Q[Delete orphans, set Ready + DatasetUpToDate, done]
```

Swap lifecycle as seen through the `DatasetUpToDate` condition:

```mermaid
stateDiagram-v2
  [*] --> DatasetUpToDate : served == target
  DatasetUpToDate --> BuildingDataset : spec.dataset edit (new target created)
  BuildingDataset --> RollingOut : target Ready, SSA repoint applied
  BuildingDataset --> TargetDatasetFailed : build finishes failed (old keeps serving)
  BuildingDataset --> BuildingDataset : spec edited again (old target GC'd, AE4)
  TargetDatasetFailed --> BuildingDataset : spec.dataset edited (recovery)
  RollingOut --> DatasetUpToDate : rollout complete, served* flips, old dataset GC'd
```

Diagrams are directional; prose and per-unit fields are authoritative where they differ.

### Risks & Dependencies

- **Manual mutation of operator-owned resources is out of scope.** Direct RS scale-ups, `kubectl rollout undo`, or orphaning the serving Deployment's ReplicaSets (`--cascade=orphan`) can race the GC gate; `revisionHistoryLimit: 0` removes the undo target and SSA re-corrects the template next pass, but a determined manual edit can still strand a pod transiently. Accepted; not defended beyond KTD2/KTD3.
- **GC pauses during rollouts by design.** The release gate opens only on an observed-complete rollout, so a permanently stalled rollout (no health gating until Slice 3) retains the superseded dataset indefinitely — visible as `DatasetUpToDate=False (RollingOut)`. No timeout override — over-retention is cheap, over-release is data loss.
- **Rollback after a completed swap is rebuild-from-source — accepted.** GC deletes the old dataset on rollout completion, so reverting `sourceDate` is a full multi-hour rebuild, and terminally fails (`SourceNotFound`) once the date leaves the upstream retention window (~90 days, proposal 0003). Accepted for Slice 2; Slice 3's auto-revert design (issue #17) must decide whether a last-known-good dataset earns a retention carve-out in the KTD2 keep-set.
- **Snapshot-class `deletionPolicy: Retain` silently defeats GC's storage reclamation.** The operator can only delete the `VolumeSnapshot`; content cleanup is the class's policy. Documented expectation plus the U5 `VolumeSnapshotContent` check.
- **Behavioral change to shipped Slice 1 semantics** (`Ready` no longer flips on target-side failures once serving) — pinned by U2's characterize-then-restructure execution note and its test table.

### Sources & Research

- `docs/proposals/0003-osrmdeployment-api.md` — edit classes, deterministic naming, observed status fields, retention caveats.
- Issue #16 (scope, GC safety rule) and the milestone R-series (R5/R6 text).
- Repo anchors: reconcile sequence and condition reasons `internal/controller/osrmdeployment_controller.go`; SSA plumbing and pod-template snapshot reference `internal/serving/kubernetes.go` (`datasetVolume`, `servingContainer`); rollout predicate `internal/serving/handler.go` (`servePhase`); target naming `internal/dataset/utils.go` (`GetTargetDatasetName`); deletion idiom `internal/storage/handler.go` (`DeleteBuildPVC`); snapshot naming `internal/snapshot/utils.go` (`GetSnapshotName`).
- External (load-bearing): `DeploymentComplete` predicate semantics — `status.Replicas` sums all owned ReplicaSets, so `Replicas == UpdatedReplicas == desired` implies every old ReplicaSet is drained, the basis for the Deployment-level GC release gate; external-snapshotter `snapshot_controller.go` — `volumesnapshot-as-source-protection` finalizer blocks deletion only while a restoring PVC is `Pending`, bound PVCs are independent of their source snapshot; kubernetes/kubernetes#124264 — Deployment status can lag right after an apply, part of why the release gate reads uncached and never trusts the informer cache; generic ephemeral volume PVCs are pod-owned (`<podName>-<volumeName>`, no cross-generation collisions).

---

## Implementation Units

### U1. API surface: swap status fields, DatasetUpToDate condition, region/profile immutability

- **Goal:** The CRD can express swap state and rejects endpoint-identity edits.
- **Requirements:** R25, R27 (KD3).
- **Dependencies:** none.
- **Files:** `api/v1alpha1/osrmdeployment_types.go`, `internal/controller/osrmdeployment_controller_test.go` (envtest API-validation specs); regenerated `config/crd/bases/*` and `api/v1alpha1/zz_generated.deepcopy.go` (via `make manifests generate`, never by hand).
- **Approach:**
  1. Add `status.targetDataset` (optional) beside the `served*` triple, documented as "set while the computed target differs from the served dataset".
  2. Add CEL immutability (`self == oldSelf`) to `spec.dataset.region` and `spec.dataset.profile`, mirroring the existing `spec.storage` freeze; keep `sourceDate`/`backendVersion` mutable. CEL messages follow the repo's self-contained style (no slice jargon).
  3. Document the `DatasetUpToDate` condition type and its reasons on the status doc comment; add an `DatasetUpToDate` printer column beside Ready.
- **Patterns to follow:** existing CEL rules and printer columns in the same file; condition documentation style from `osrmdataset_types.go`.
- **Test scenarios:**
  - Covers R27. envtest API validation: updating `region` on an existing CR is rejected with the CEL message; updating `profile` likewise.
  - envtest: updating `sourceDate` and `backendVersion` is accepted (they are the swap trigger and must stay mutable).
  - envtest: `status.targetDataset` round-trips through the status subresource.
- **Verification:** `make manifests generate` produces a clean diff limited to generated files; `make test` API-validation specs pass.

### U2. Served-dataset resolution and reconcile restructure

- **Goal:** The controller distinguishes served from target, keeps serving (and stays `Ready`) through the swap window, and surfaces swap state per R24/R25.
- **Requirements:** R6, R24, R25 (KD1); AE1, AE3, AE5.
- **Dependencies:** U1.
- **Files:** `internal/controller/osrmdeployment_controller.go`, `internal/serving/handler.go`, `internal/dataset/handler.go`, `internal/controller/osrmdeployment_controller_unit_test.go`.
- **Approach:**
  1. `internal/serving`: expose the live served-snapshot reference (from the applied/fetched Deployment's pod template) and the rollout-complete predicate (expose `servePhase`'s existing four-way conjunction, which already includes `AvailableReplicas`, per KTD1); add the mid-life `Unavailable` signal (previously-serving Deployment at zero available replicas).
  2. `internal/dataset`: the handler returns the listed owned datasets (needed by resolution and U4's GC) alongside get-or-create of the target.
  3. Controller: implement KTD1 resolution; restructure the step sequence per KTD6 so serving apply runs against the served dataset while the target builds; route target-side failures (`DatasetFailed` → `TargetDatasetFailed`, `DatasetConflict`) and mid-life storage-prereq failures onto `DatasetUpToDate` instead of `failTerminal`; keep initial-deploy semantics (nothing served yet) exactly as Slice 1. Set `served*` only on rollout completion; set/clear `targetDataset`. `DatasetUpToDate` reason/message relays the child's own reason+message using the existing relay idiom.
  4. Wire a second condition through the `setReady`-style chokepoint convention (one writer for `DatasetUpToDate`, mirroring ADR-0001's single-writer rule).
  5. Relay partial capacity per R24: when the applied Deployment's `Available` condition is `False` while at least one replica is available, compose the `Ready=True` message from the Deployment's counters — relay, never recompute.
- **Execution note:** This changes shipped Slice 1 behavior (`failTerminal` on `DatasetFailed`/`DatasetNotReady` no longer fires when something is served). Start by writing the table-driven swap-window scenarios below against the current controller to pin existing behavior, then restructure until the new table passes.
- **Test scenarios** (table-driven, fake client; dataset readiness faked by seeding conditions, per `osrmdeployment_controller_unit_test.go` conventions):
  - Covers AE1. Serving A, spec edited: target B created at its hash name; `Ready=True`, `DatasetUpToDate=False (BuildingDataset)`, `targetDataset=B`, `served*` still A, serving Deployment still references A's snapshot.
  - Covers AE1. Target B seeded Ready: apply payload now references B's snapshot and image; `DatasetUpToDate=False (RollingOut)` while the Deployment's status shows the rollout incomplete; `served*` still A.
  - Covers AE1. Deployment status seeded rollout-complete: `served*` flips to B, `targetDataset` cleared, `DatasetUpToDate=True`.
  - Covers AE3. Target B seeded `Finished=True, Ready=False (SourceNotFound)`: `Ready=True`, `DatasetUpToDate=False (TargetDatasetFailed)` with B's reason/message embedded; serving apply still ran against A.
  - Covers AE5. Mid-build serving edit: `spec.serving.replicas` change lands in the apply payload against A's dataset identity.
  - Initial deploy unchanged: no served dataset, target not Ready → `Ready=False (DatasetNotReady)`, message relays the dataset's state (existing scenario keeps passing).
  - Mid-life unavailability: serving Deployment seeded `AvailableReplicas=0` after having served → `Ready=False (Unavailable)`.
  - Covers R24. Partial capacity: serving Deployment seeded `AvailableReplicas=1` of 3 desired (Deployment `Available=False`) → `Ready=True` with the shortfall in the condition message ("1/3"); no swap state change.
  - Serving-side conflict: Deployment exists without our controller ref → `Ready=False (DeploymentConflict)` (existing behavior preserved mid-swap).
  - Resolution fallbacks: live Deployment deleted manually mid-swap → resolution falls back to `status.servedDataset`; status names a deleted dataset and target exists → initial-deploy semantics, no apply built from a missing object.
  - Mid-life storage prereq failure (StorageClass deleted while serving): `Ready=True`, `DatasetUpToDate=False` with the storage reason, target creation skipped.
- **Verification:** `make test` green; the unit table covers every `DatasetUpToDate` reason at least once.

### U3. Serving payload: revision history, progress deadline, uncached rollout read

- **Goal:** The serving Deployment's rollout mechanics support the GC gate, and the serving package exposes the rollout and template state the controller needs.
- **Requirements:** R26 (KTD2, KTD3).
- **Dependencies:** none — U1 and U3 are both prerequisites of later units but independent of each other; either can land first.
- **Files:** `internal/serving/kubernetes.go`, `internal/serving/utils.go`, `internal/serving/handler.go`, `internal/serving/kubernetes_test.go`, `internal/serving/handler_test.go`, `hack/render/main.go` (only if builder signatures change).
- **Approach:**
  1. `BuildServingDeployment`: set `revisionHistoryLimit: 0` and `progressDeadlineSeconds` derived from the startup-probe ceiling (failureThreshold × periodSeconds plus margin, as a named constant beside the probe constants — one owner for the arithmetic).
  2. Expose the snapshot name the serving Deployment's `spec.template` currently references, from the SSA apply response or a read (the template keep input for KTD2). Matching reads the ephemeral `dataSource`/`dataSourceRef` kind+name — never the volume's own name.
  3. Add an uncached Deployment read (the manager's APIReader, wired into the serving `k8sHandler`) for the GC release gate — the cached client must never feed the release decision (KTD2).
  4. SSA payloads remain full desired state every apply (never a partial diff — SSA treats omitted previously-owned fields as deletions).
- **Patterns to follow:** existing `k8sHandler` get methods and `applyOpts` in `internal/serving/kubernetes.go`; pure-builder tests via `fromApply` round-trip in `kubernetes_test.go`.
- **Test scenarios:**
  - Builder: payload carries `revisionHistoryLimit: 0` and the derived `progressDeadlineSeconds`; the deadline constant is ≥ the startup-probe ceiling.
  - Idempotency guard (extends `TestReconcileNoOpKeepsDeploymentStable`): re-applying the unchanged payload with the new fields produces no spec diff.
  - Template read: the template-referenced snapshot name extracted from an apply response equals `snapshot.GetSnapshotName` of the dataset the payload was built from (guards against builder/reader drift in volume shape or `dataSource` vs `dataSourceRef`).
  - Rollout-complete predicate: seeded Deployment statuses — complete (all four counters at desired), mid-rollout (`UpdatedReplicas < desired`), template-applied-but-no-RS (`UpdatedReplicas = 0`) — classify as complete / incomplete / incomplete.
- **Verification:** `make test` green; `make kube-linter` clean on the rendered manifests (`hack/render` still compiles and renders the new fields).

### U4. Garbage collection of superseded datasets

- **Goal:** Owned datasets outside the keep-set are deleted once the serving rollout is observed complete, with RBAC to match.
- **Requirements:** R5, R26 (KD2, KTD2, KTD4, KTD5); AE2, AE4.
- **Dependencies:** U2 (served/target resolution), U3 (rollout predicate + uncached read).
- **Files:** `internal/dataset/handler.go`, `internal/dataset/kubernetes.go`, `internal/dataset/handler_test.go`, `internal/controller/osrmdeployment_controller.go`, `internal/controller/osrmdeployment_controller_unit_test.go`, regenerated `config/rbac/role.yaml`.
- **Approach:**
  1. `internal/dataset`: add idempotent `Delete` (NotFound = success) with `IsControlledBy` verification before every delete — never delete a dataset the CR does not control, even if labeled.
  2. Controller GC step (every branch except serving-side conflict, per KTD6): compute the KTD2 keep-set union (target + `status.servedDataset` + template-referenced + prior `status.targetDataset`); if any listed owned dataset falls outside it, evaluate the release gate — an uncached read of the serving Deployment showing rollout complete (or NotFound) — and delete the orphans, tolerating keep-set members that no longer exist. While the gate is closed, requeue with the new `gcRequeueAfter` constant. On delete failure: warning event (existing `triggerWarningEvent`) + error-return backoff, `Ready` untouched.
  3. RBAC markers on the deployment controller: add `delete` to `osrmdatasets` with a justification comment in the house style; `make manifests` and verify `config/rbac/role.yaml` picked it up (ADR-0006 — no hand edits). No ReplicaSet RBAC (KTD2).
- **Patterns to follow:** `DeleteBuildPVC` idiom (`internal/storage/handler.go`) for idempotent-delete-with-surfaced-failure; adopt-guard convention from `internal/dataset/handler.go` for the pre-delete ownership check.
- **Test scenarios** (fake client; Deployment status seeded per scenario — envtest has no Deployment controller):
  - Covers AE2. Post-swap: served=B, target=B, old dataset A owned+labeled, uncached Deployment shows rollout complete → A deleted; A's absence tolerated on the next pass (idempotent).
  - Covers AE2. Gate closed: uncached Deployment mid-rollout (`Replicas > UpdatedReplicas`) → A retained, result carries `RequeueAfter=gcRequeueAfter`; reseed complete → next reconcile deletes A.
  - Covers AE4. Abandoned target: served=A (stable, rollout complete), target=C, mid-build B owned and outside the keep-set → B deleted while A and C are kept.
  - Double-edit protection: rollout to B in flight when target moves to C → gate closed (predicate false) → B retained despite being outside {served, target}.
  - Template-window protection: template repointed to B but no RS materialized yet (`UpdatedReplicas = 0`) → gate closed → B retained; B also held by the template and prior-target keep inputs.
  - Prior-target retention: previous pass's `status.targetDataset=B`, spec now names C → B in the keep-set for this pass.
  - Retention-biased fallback: serving Deployment absent, `status.servedDataset=A`, target B building → A retained (keep-set member); a third stray dataset is deleted (uncached NotFound = no pods to protect).
  - Ownership guard: a dataset carrying the deployment's labels but a foreign controller ref is never deleted.
  - Delete failure: injected error via interceptor → warning event emitted, error returned, `Ready` condition untouched.
  - Serving-side conflict pass: `DeploymentConflict` present → GC does not run (no deletes issued).
- **Verification:** `make test` green; `make manifests` diff shows only the new RBAC rule; manager logs on Kind show no `forbidden` (checked in U5).

### U5. End-to-end verification and runbook

- **Goal:** The full swap is proven on a real cluster and the verification path is documented for future slices.
- **Requirements:** R5, R6, R24–R26 end-to-end; DoD's "verified on Kind".
- **Dependencies:** U1–U4.
- **Files:** `docs/local-testing.md`, `config/samples/osrm_v1alpha1_osrmdeployment.yaml` (only if the sample needs a swap-friendly comment).
- **Approach:** Extend the runbook with a Slice 2 section: deploy per the existing flow (`make kind-deploy DEV_KIND_CLUSTER=<cluster>`, snapshot stack prerequisite), create the sample deployment with an older real `sourceDate` for `europe/monaco`, wait `Ready=True`/`DatasetUpToDate=True`; edit `sourceDate` to a newer real date; observe AE1's full progression (`kubectl get osrmdeployments -w` printer columns, dataset list showing two datasets then one, `VolumeSnapshot` deletion). Verify the old `VolumeSnapshotContent` is gone too, not just the `VolumeSnapshot` — a `deletionPolicy: Retain` snapshot class turns every swap into an invisible cloud-storage leak; document `deletionPolicy: Delete` as the expected configuration. Kill a serving pod mid-rollout to prove replacement-pod provisioning from the served snapshot still works while GC runs. Exercise AE3 with a future date; exercise AE4 with a second edit mid-build; run the RBAC `forbidden`-grep check. Document in the runbook that reverting `sourceDate` after a completed swap is a full rebuild (verify the previous date is still published before relying on it as a rollback path).
- **Test scenarios:** Test expectation: none — this unit is documentation plus manual verification; the behaviors it exercises are covered by U2/U4 test tables.
- **Verification:** The documented sequence executed once end-to-end on Kind, observations matching AE1–AE4; `make kube-linter trivy-scan` clean; runbook section reviewed against what was actually run.

---

## Verification Contract

| Gate | Command | Applies to |
|---|---|---|
| Generated files current | `make manifests generate` (clean diff or committed) | U1, U4 |
| Static + unit | `make manifests generate fmt vet lint test` | every unit |
| Manifest scanning | `make kube-linter trivy-scan` | U3 onward (pod-template changes) |
| Kind end-to-end | runbook sequence in `docs/local-testing.md` (Slice 2 section, U5) | before PR merge |
| RBAC completeness | `grep -i forbidden` on manager logs during the Kind run | U4 |

envtest limits: no kube-controller-manager, so Deployments never produce ReplicaSets and owner-ref cascade does not run — the GC gate and rollout progression are proven by fake-client tables (seeded RS/status fixtures) plus the Kind run, not envtest.

## Definition of Done

- All five units complete with their per-unit verification.
- `make manifests generate fmt vet lint test` and `make kube-linter trivy-scan` pass (issue #16 DoD).
- Slice 2 Kind verification executed with AE1–AE4 observed; no `forbidden` in manager logs.
- No company-, cloud-, or ingress-vendor-specific coupling introduced (issue #16 DoD).
- ADR compliance: 0001 (single-writer conditions, no `Finished` on the deployment), 0002 (domain package boundaries per KTD5), 0003/0008 (datasets never mutated), 0006 (regenerated RBAC, only called verbs), 0009 (owner-ref GC, no finalizers), 0011 (apply-only SSA under `osrm-operator-serving`).
- No abandoned experimental code in the diff; `config/manager/kustomization.yaml`'s `newTag: dev` edit from `kind-deploy` not committed.
- Shipped via PR from a feature branch; plan deviations that contradict an ADR were escalated, not silently diverged.
