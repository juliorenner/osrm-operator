---
title: "refactor: OSRMDeployment per-domain package alignment - Plan"
date: 2026-08-18
artifact_contract: ce-unified-plan/v1
artifact_readiness: implementation-ready
execution: code
product_contract_source: ce-plan-bootstrap
---

# refactor: OSRMDeployment per-domain package alignment - Plan

## Goal Capsule

**Objective:** Align the OSRMDeployment controller with the ADR-0002 package decomposition the OSRMDataset controller already follows — extract its two inline domains (dataset provisioning, storage prereq checks) into self-contained handler packages, and move build-time prerequisite validation to the CR that consumes it (the dataset), leaving the deployment with only its serving-mode-specific WFFC check.

**Product authority:** Session dialogue (2026-08-18 brainstorm, confirmed synthesis). No separate requirements doc — decisions below carry `session-settled:` labels.

**Delivery vehicle:** Two commits pushed directly to `feat/osrmdeployment-serving-baseline` (PR #28). No new PR (KTD1).

**Open blockers:** None.

---

## Summary

The OSRMDataset controller is a 305-line thin orchestrator over three self-contained domain packages (`storage`, `compiler`, `snapshot`); the OSRMDeployment controller is 419 lines with two of its three domains inlined. This plan extracts dataset provisioning into a new explicit `internal/dataset` package and the prereq checks into the `storage`/`snapshot` packages (commit 1, behavior-preserving), then moves ownership of build-time prerequisite validation (StorageClass existence, snapshot API, default VolumeSnapshotClass) into the OSRMDataset controller as a polling gate, so standalone datasets fail fast and self-heal, while the deployment keeps only the WaitForFirstConsumer check its snapshot-per-pod serving mode requires (commit 2, behavior-moving).

---

## Problem Frame

The two controllers diverge structurally. The dataset controller delegates every domain to a handler package exposing `Reconcile(ctx, cr) → phase/error` (ADR-0002); the deployment controller inlines `checkStoragePrereqs`/`checkSnapshotClass` (storage/snapshot domains) and `ensureDataset`/`buildTargetDataset`/`GetTargetDatasetName` (dataset provisioning) — only serving got the handler treatment. Divergence makes the second controller harder to navigate and sets a bad precedent for Slices 2–6, which all extend this controller.

Separately, prereq validation ownership is wrong: the deployment validates prerequisites the *dataset* consumes at build time. A standalone OSRMDataset (a supported use) gets no fail-fast — a missing StorageClass surfaces as a forever-Pending PVC, a missing snapshot class only after a potentially long compile.

---

## Requirements

- **R1** — The OSRMDeployment controller contains only orchestration, condition/reason mapping (single `setReady` chokepoint per ADR-0001), event emission, and `SetupWithManager`; all domain logic lives in handler packages.
- **R2** — Dataset provisioning (get-or-create under the deterministic hash name, ownership guard, pure builder) lives in a new `internal/dataset` package with the ADR-0002 shape: `Handler` + thin `k8sHandler` + pure `Build*`/naming funcs.
- **R3** — Prereq checks live in the package owning their API group: StorageClass checks in `internal/storage`, snapshot API/VolumeSnapshotClass checks in `internal/snapshot`.
- **R4** — The OSRMDataset controller gates on build-time prerequisites (StorageClass exists; snapshot API installed; named-or-default VolumeSnapshotClass resolves) **before** creating the build PVC, as a **polling** gate: `Ready=False` with the specific reason, `terminalRequeueAfter` requeue, never `Finished=True` (the shared `setReady` chokepoint still writes its derived `Finished=False`) — preserving self-healing when the cluster is corrected.
- **R5** — The OSRMDeployment controller keeps exactly one prereq check: the referenced StorageClass exists and binds `WaitForFirstConsumer` (a requirement of the snapshot-per-pod serving mode, not of the dataset).
- **R6** — While the dataset is blocked on a prerequisite, the deployment's `DatasetNotReady` condition message relays the dataset's current `Ready` reason and message, so `kubectl get osrmdeployments` remains diagnosable without inspecting the dataset.
- **R7** — RBAC markers follow the move (ADR-0006 least privilege): the dataset controller's markers gain `storageclasses` get/list/watch; the deployment controller's markers drop `volumesnapshotclasses`. Because both controllers share one manager ServiceAccount and one aggregated ClusterRole — and each rule already exists via the other controller's markers — the regenerated `config/rbac/role.yaml` is expected to be **byte-identical**; any non-empty diff signals an unintended grant change. The least-privilege improvement lives at the per-controller marker level (the authoritative record if the controllers ever split ServiceAccounts), not in effective permissions. The kind run still shows zero `forbidden`.
- **R8** — Commit 1 is behavior-preserving: identical conditions, reasons, events, and RBAC before and after; only package layout changes. All behavior movement is isolated to commit 2.

---

## Key Technical Decisions

- **KTD1** *(session-settled: user-directed — chosen over a stacked PR and over amending via new PR: "that just makes things harder")* — Push both commits directly to `feat/osrmdeployment-serving-baseline` so they land in PR #28. Consequences: PR #28's CI re-runs, its merge-ready state resets, and its description needs a refresh (U4).
- **KTD2** *(session-settled: user-directed — explicit `internal/dataset` package chosen over a combined `internal/provision` package)* — Per-domain split, strictly mirroring ADR-0002: each package owns one domain and, for prereqs, its own API group's validation. Governs R2, R3.
- **KTD3** *(session-settled: user-approved — build-time prereq ownership follows consumption, over keeping all checks deployment-side as fail-fast UX)* — The rule that scales: *the dataset validates build prerequisites; each deployment type validates its own consumption prerequisites.* Future serving modes bring their own checks; the dataset never encodes one serving mode's assumptions. Governs R4, R5.
- **KTD4** *(session-settled: user-approved)* — The dataset prereq gate **polls, never goes terminal**. A terminal `Finished` on a missing prereq would break the verified self-heal loop (immutable dataset ⇒ delete+recreate after the admin fixes the cluster). Polling `Ready=False` + `terminalRequeueAfter` matches the deployment's current gate semantics exactly. Governs R4.
- **KTD5** — Reuse existing vocabulary instead of inventing parallel names: the dataset already has `ReasonSnapshotClassNotFound` (today set late, at snapshot-creation time via `snapshot.ErrSnapshotClassNotFound`); the gate sets the same reason early. New dataset reasons added: `StorageClassNotFound`, `SnapshotAPIMissing`. Deployment reasons/events `SnapshotAPIMissing`/`SnapshotClassNotFound` are deleted with the move.

---

## Implementation Units

### U1. Extract dataset provisioning into `internal/dataset`

**Goal:** New self-contained package owning the deployment→dataset provisioning domain; controller delegates.

**Requirements:** R1, R2, R8.

**Dependencies:** None.

**Files:**
- `internal/dataset/handler.go` (new) — `Handler`, `New(client, scheme)`, `Reconcile(ctx, dep) (*osrmv1alpha1.OSRMDataset, error)`, sentinel `ErrDatasetConflict`
- `internal/dataset/kubernetes.go` (new) — `k8sHandler` with get/create (get-then-create, never update, ADR-0008)
- `internal/dataset/utils.go` (new) — `GetTargetDatasetName`, `BuildTargetDataset` (pure, takes scheme for owner ref), hash/name-length consts
- `internal/dataset/handler_test.go`, `internal/dataset/utils_test.go` (new) — moved/adapted tests
- `internal/controller/osrmdeployment_controller.go` — delete moved code, wire `DatasetHandler`
- `internal/controller/osrmdeployment_controller_test.go` — drop moved-unit coverage now owned by package tests
- `cmd/main.go` — construct and inject the handler

**Approach:**
1. Move `ensureDataset`, `buildTargetDataset`, `GetTargetDatasetName`, `errDatasetConflict`, and the `datasetNameHashLen`/`maxDatasetNameLen` consts (with their KTD4/proposal-0003 comments) into the new package; exported sentinel `dataset.ErrDatasetConflict` replaces the private `errDatasetConflict`.
2. Controller Step 2 becomes `ds, err := r.DatasetHandler.Reconcile(ctx, dep)` with the existing `errors.Is(err, dataset.ErrDatasetConflict)` → `DeployReasonDatasetConflict` mapping unchanged. The Finished-but-not-Ready (`DatasetFailed`) branch stays in the controller — it is condition mapping, not provisioning.
3. Mirror `internal/serving`'s file/test layout (`buildScheme`, fake-client `setup` helpers).

**Patterns to follow:** `internal/serving/handler.go` (handler shape, sentinel errors), `internal/snapshot/utils.go` (pure naming func).

**Test scenarios:**
- Reconcile with no existing dataset creates one controller-owned, hash-named, with labels and copied spec (happy path).
- Reconcile with an existing owned dataset returns it without a create call.
- Foreign same-named dataset returns `ErrDatasetConflict` (no adoption).
- `AlreadyExists` on create is swallowed (deterministic-name race).
- `GetTargetDatasetName`: stable hash for a fixed tuple; different tuples differ; 53-char cap honored for a long deployment name; trailing-hyphen trim at the truncation boundary.
- Controller envtest: reconcile still reaches the same conditions as today (no observable change).

**Verification:** `make lint test` green; `git diff` shows pure moves plus wiring — no logic edits.

---

### U2. Extract prereq checks into `storage` and `snapshot` packages

**Goal:** Prereq validation lives with its API group; controller keeps only sentinel→reason mapping. Behavior identical (both checks still invoked from the deployment controller in this unit).

**Requirements:** R1, R3, R8.

**Dependencies:** None (independent of U1; same commit).

**Files:**
- `internal/storage/prereqs.go` (new) — `CheckServingStorageClass(ctx, dep)`: SC exists + WFFC; sentinels `ErrStorageClassNotFound`, `ErrStorageClassNotWFFC`; plus `CheckBuildStorageClass(ctx, ds)`: existence only (consumed by U3)
- `internal/snapshot/prereqs.go` (new) — `CheckSnapshotPrereqs(ctx, storageSpec)`: named-or-default VolumeSnapshotClass resolution + API presence; reuses existing `ErrSnapshotClassNotFound`, adds `ErrSnapshotAPIMissing`
- `internal/storage/prereqs_test.go`, `internal/snapshot/prereqs_test.go` (new)
- `internal/controller/osrmdeployment_controller.go` — replace `checkStoragePrereqs`/`checkSnapshotClass` bodies with handler calls + sentinel mapping; move `defaultSnapshotClassAnnotation` const into `internal/snapshot`

**Approach:**
1. Lift the existing check logic verbatim (including the WFFC rationale comment and the `IsNoMatchError` → API-missing detection); message text is carried in the sentinel-wrapped errors so conditions read identically.
2. The snapshot check takes the `StorageSpec` (both CRs embed the same type), so U3 can call it with the dataset's copy unchanged.

**Patterns to follow:** `internal/storage/handler.go` sentinel style (`ErrBuildVolumeConflict` et al.).

**Test scenarios:**
- SC missing → `ErrStorageClassNotFound`; SC present but `Immediate` (or nil mode) → `ErrStorageClassNotWFFC`; WFFC → nil.
- Named snapshot class present → nil; named missing → `ErrSnapshotClassNotFound`; no-match error → `ErrSnapshotAPIMissing`.
- Default-class resolution: annotated class found → nil; classes exist but none default → `ErrSnapshotClassNotFound`; list no-match → `ErrSnapshotAPIMissing`.
- Controller envtest: missing SC still yields `StorageClassNotFound` with `terminalRequeueAfter` (unchanged today's test).

**Verification:** `make lint test` green; conditions/events byte-identical for every failure path.

---

### U3. Move build-time prereq ownership to the OSRMDataset controller

**Goal:** Dataset gates on its own build prerequisites (polling, pre-PVC); deployment keeps only the WFFC check; deployment relays dataset blockage reasons. This is the behavior-moving commit.

**Requirements:** R4, R5, R6, R7.

**Dependencies:** U1, U2.

**Files:**
- `internal/controller/osrmdataset_controller.go` — Step 0 prereq gate before `StorageHandler.Reconcile`; new reasons `StorageClassNotFound`, `SnapshotAPIMissing` (+ matching events); RBAC marker `storage.k8s.io/storageclasses` get/list/watch
- `internal/controller/osrmdeployment_controller.go` — drop the snapshot-class check call and the `SnapshotAPIMissing`/`SnapshotClassNotFound` reasons+events; `DatasetNotReady` message appends the dataset's current Ready reason/message; drop the `volumesnapshotclasses` RBAC marker
- `internal/controller/osrmdataset_controller_unit_test.go`, `osrmdataset_controller_test.go` — gate coverage; existing tests updated to provision a StorageClass (and snapshot class where the flow runs past the gate)
- `internal/controller/osrmdeployment_controller_test.go` — relay-message assertion
- `config/rbac/role.yaml` — regenerated (never hand-edited)
- `config/samples/*` — only if a sample references prereqs (none expected)

**Approach:**
1. Dataset Step 0: `storage.CheckBuildStorageClass` then `snapshot.CheckSnapshotPrereqs`; on sentinel → `setReady(False, <reason>, msg)` + warning event + `RequeueAfter: terminalRequeueAfter`. Runs after the `Finished` short-circuit, before the status-patch defer arms — no: it must run **inside** the status-patching window (after the defer) so the condition persists; place it immediately after the `ObservedGeneration` stamp.
2. The gate never yields `Finished=True` (KTD4) — a corrected cluster resumes the build on the next poll. (`setReady` writes the derived `Finished=False` for gate reasons; `isTerminal` must return false for them.)
3. Deployment `DatasetNotReady` relay (R6): `Waiting for dataset %q to be built (dataset: %s: %s)` using the dataset's Ready condition when present.
4. `make manifests` regenerates RBAC; per R7 the regenerated `role.yaml` is expected **unchanged** (both rules already exist via the other controller's markers) — the marker moves are verified in the two controller files, not in the generated diff.

**Execution note:** Write the dataset-gate envtest cases first — they define the new observable contract (reason, polling, no Finished) before any controller edit.

**Test scenarios:**
- Dataset with missing SC → `Ready=False/StorageClassNotFound`, requeue after `terminalRequeueAfter`, `Finished` never True (`setReady` writes the derived `Finished=False`), no PVC created.
- Dataset with SC present, snapshot API absent (unit test w/ no-match interceptor) → `SnapshotAPIMissing`, no PVC.
- Dataset with SC + no default snapshot class → `SnapshotClassNotFound`, no PVC.
- Gate self-heal: create the missing SC (+ default class), reconcile again → build proceeds to PVC creation (Ready reason advances past the gate).
- Deployment over a snapshot-class-blocked dataset → `Ready=False/DatasetNotReady` with the dataset's reason in the message (R6). (A missing StorageClass never reaches this path — the deployment's retained check catches it before the dataset is created.)
- Deployment with `Immediate` SC → still `StorageClassMisconfigured` (R5 unchanged).
- Deployment reason set no longer contains `SnapshotAPIMissing`/`SnapshotClassNotFound` (compile-time: consts deleted).

**Verification:** `make manifests generate fmt vet lint test` green; `git diff config/rbac/role.yaml` is empty after `make manifests` (per R7), and the marker moves are visible in the two controller files.

---

### U4. Documentation + PR #28 refresh

**Goal:** Docs record the ownership rule; PR #28 describes what it now contains.

**Requirements:** R1–R7 (documentation of), KTD1.

**Dependencies:** U1–U3 (rides in commit 2 or a small trailing commit).

**Files:**
- `docs/proposals/0003-osrmdeployment-api.md` — prereq-gate section: ownership split + the KTD3 rule + polling rationale
- `docs/adr/0002-domain-handler-package-decomposition.md` — extend the package list with `serving`/`dataset` and note the prereq-check placement convention (amendment, not supersession)
- PR #28 description — refresh via the description-update flow after pushing (Design decisions + Validation sections mention the deployment-side gate)

**Approach:** Keep edits surgical; no company name anywhere (open-source constraint). PR body refresh happens after push so it describes the final state.

**Test scenarios:** Test expectation: none — documentation only.

**Verification:** Docs render; PR #28 description matches the shipped shape.

---

## Verification Contract

- `make manifests generate fmt vet lint test` — all green; generated files committed (no stale-manifest CI failure).
- `make kube-linter trivy-scan` — clean (serving/render surfaces unchanged, but the gate is cheap).
- Kind (`DEV_KIND_CLUSTER=desktop`, context `kind-desktop`) re-validation:
  - Happy path: sample OSRMDeployment → dataset builds → `Ready=True`, `gen` stable, `/route/v1` returns `Ok` (regression guard for commit 1's "zero behavior change").
  - Negative re-runs: (a) deployment referencing a missing SC → the **deployment's** own `StorageClassNotFound` from its retained check, which runs before the dataset is created — no relay is involved on this path; (b) standalone **dataset** with a missing SC → dataset reports `StorageClassNotFound` (the new gate); (c) missing default snapshot class with a valid WFFC SC → dataset reports `SnapshotClassNotFound` and the deployment relays it via `DatasetNotReady` (the R6 demonstration); (d) `Immediate` SC → **deployment** `StorageClassMisconfigured` (unmoved).
  - Self-heal: create the missing SC → build resumes without touching the CRs.
  - Zero `forbidden` in manager logs (R7).
- CI on PR #28 green after push.

## Definition of Done

- Both commits on `feat/osrmdeployment-serving-baseline`, pushed to PR #28 (no new PR).
- Deployment controller ≈230 lines: orchestration + mapping only (R1).
- All Verification Contract gates pass, including the kind negative re-runs.
- PR #28 description refreshed.

---

## Scope Boundaries

- **Not in scope:** any serving-package change; condition *renames* beyond the move; dataset spec/API changes; Slice 2+ features (GC, swap); webhook validation of prereqs at admission.
- **Deferred to Follow-Up Work:** retiring the dead `StorageStrategy` type (pre-existing cleanup note from Slice 1 review); dataset-side prereq gate surfacing in `kubectl get osrmdatasets` printcolumns (would need a CRD change — revisit with Slice 2's CRD touches).

## Deferred to Implementation

- Exact prereq function signatures (whether the snapshot check takes `StorageSpec` or named fields) — settle when wiring U2/U3.
- Whether the dataset envtest suite already installs the external-snapshotter CRDs (determines fake-client vs envtest placement for the API-missing case).
