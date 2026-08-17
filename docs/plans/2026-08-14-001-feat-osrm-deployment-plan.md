---
title: OSRMDeployment (OSRM Deployer) - Plan
type: feat
date: 2026-08-14
topic: osrm-deployment-deployer
artifact_contract: ce-unified-plan/v1
artifact_readiness: implementation-ready
product_contract_source: ce-brainstorm
execution: code
deepened: 2026-08-16
---

# OSRMDeployment (OSRM Deployer) - Plan

## Goal Capsule

- **Objective:** Add an `OSRMDeployment` controller that serves OSRM from operator-built datasets and reaches feature parity with the standalone `osrm-deploy` tool, shipped as a dependency-ordered chain of slices with the serving baseline first. The result must be agnostic enough to open-source.
- **Product authority:** This plan owns the `OSRMDeployment` serving, dataset-upgrade, fallback, observability, and configuration surface. Additional deployment types and extended deployment configs are the stated *secondary* goal — contextual candidates, not active scope.
- **Acceptance bar:** Replacing `osrm-deploy` must not create new operational toil for engineers. "Parity" means no operational regression, delivered through operator-native mechanisms.
- **Open blockers:** None hard. See Outstanding Questions.

---

## Product Contract

### Summary

`OSRMDeployment` is a controller that stands up an OSRM routing server from a finished `OSRMDataset`, keeps the served dataset current through an opt-in schedule, automatically reverts a bad dataset swap, and reports lifecycle health via events, metrics, and a generic webhook. Each custom resource represents one region+profile serving endpoint. It is delivered incrementally — baseline first, then swap, fallback, scheduled upgrade, observability, and the production config surface — so each slice ships something usable.

### Problem Frame

Today OSRM upgrades run through `osrm-deploy`: a stateless Python batch job that, per region, checks dataset staleness (live geofabrik MD5 vs a label on the running Deployment), compiles map data onto a cloud disk, flips the disk to read-only, rolls out an OSRM Deployment + Service + HPA + PDB + HAProxy Ingress, post-validates with real route/table requests, falls back via native Kubernetes rollback on failure, and notifies Slack. Its desired state and its schedule live *outside* the tool, in a separate `landscapes-config` repo driven by CircleCI cron.

Two problems motivate replacing it with an operator. First, it is heavily coupled to one company and cloud — hardcoded company-specific node-placement labels and domains, GCP disk semantics, a fixed Slack channel, a fixed ingress vendor — which blocks open-sourcing. Second, its desired state and triggering are scattered across an external config repo and CI, so there is no single reconciling authority. The operator already internalizes the build side (compile Job → PVC → `VolumeSnapshot`); the serving side is the missing half.

### Key Decisions

- KD1. **One `OSRMDeployment` per region+profile.** (session-settled: user-directed — chosen over many-regions-per-CR: independent per-region rollback, and it matches the operator's one-dataset-per-build grain.) Governs R1.
- KD2. **Parity means outcomes via operator-native mechanisms, decided per-item.** (session-settled: user-directed — chosen over faithfully reproducing `osrm-deploy`'s mechanisms.) Drops the external config repo, the RWO→ReadOnlyMany disk flip, vendor-specific ingress coupling, and per-region resource tables. Governs R2, R6, R16, R17.
- KD3. **Dataset upgrades are isolated from serving-config reconciliation.** (session-settled: user-directed — chosen over spec-change-triggered upgrades.) Governs R7.
- KD4. **Automatic upgrade is opt-in and off by default.** (session-settled: user-directed — chosen over on-by-default.) Governs R8.
- KD5. **Fallback default is auto-revert to the last-known-good dataset.** Matches `osrm-deploy`'s behavior and avoids adding on-call toil; a halt-and-alert mode is a backlog option, not v1. Governs R11.
- KD6. **Exposure is Service-only — a permanent product boundary, not a v1 deferral.** (session-settled: user-directed — chosen over operator-managed Ingress/Gateway: the operator stops at the Service; external exposure is the user's responsibility. Accepts a one-time exposure re-wire outside the operator.) Governs R18.
- KD7. **Serving resources are updated in place via server-side apply.** Per ADR-0008 (not a fresh decision); the write-once build-artifact rule does not apply to serving resources. Governs R6.
- KD8. **Incremental delivery: a dependency-ordered slice chain, baseline first.** (session-settled: user-directed — chosen over one big v1 push.) Governs the Delivery Slices section.
- KD9. **The `OSRMDeployment` owns the dataset it serves.** (session-settled: user-directed — chosen over referencing an externally-created dataset.) Spec expresses the dataset by region + profile + backendVersion + sourceDate; the controller creates the `OSRMDataset` and tracks the concrete served one in `status.servedDataset`. Governs R5, R8, R9, R23.
- KD10. **Serving storage is snapshot-per-pod (generic ephemeral volumes).** (session-settled: user-approved — adopts proposal 0002 over the earlier shared-PVC / block-file `StorageStrategy` sketch.) The serving Deployment's pod template declares an `ephemeral` volume with `dataSource: VolumeSnapshot`; Kubernetes owns per-pod PVC lifecycle, so the operator manages no serving PVC. `StorageSpec` = `storageClassName`, `size`, `snapshotClassName` (no `strategy`). Governs R2, R6.
- KD11. **Grouped spec shape** (`spec.dataset` / `spec.serving` / `spec.storage`). (session-settled: user-directed — chosen over proposal 0001's flat layout.) Makes the serving-vs-dataset decoupling (R7) structural. Governs R1.
- KD12. **Pin by date; edits split into three classes.** (session-settled: user-directed — chosen over `pinnedDataset` by-name.) `spec.dataset.sourceDate` is the pin (a set date freezes to it). Edits split three ways: **dataset-definition** (`backendVersion`) → immediate rebuild+swap; **data-freshness** (the served date advancing) → schedule-only; **serving-config** (`spec.serving.*`) → in-place. `sourceDate` × `backendVersion` are orthogonal (bump engine ⇒ rebuild the pinned date on the new engine). A future optional `spec.pinnedDataset` by-name override is backlog. Governs R7, R22, R23.

### Requirements

**Serving baseline**

- R1. An `OSRMDeployment` represents exactly one region+profile serving endpoint and creates an OSRM server Deployment plus a `ClusterIP` Service.
- R2. The server mounts the compiled dataset read-only via a per-pod volume restored from the referenced `OSRMDataset`'s `VolumeSnapshot` (snapshot-per-pod generic ephemeral volume, KD10); the operator manages no shared serving PVC and never recompiles data.
- R3. The controller proceeds only once the referenced `OSRMDataset` reports `Ready`; a missing or not-ready dataset is surfaced as a non-`Ready` condition rather than a crash-loop.
- R4. `OSRMDeployment` surfaces a `Ready` condition through a single `setReady` chokepoint (ADR-0001); it has no `Finished` condition because the server is long-lived.

**Dataset lifecycle and upgrade**

- R5. `OSRMDeployment` owns the `OSRMDataset`s it serves: it creates them and garbage-collects superseded ones via owner references (ADR-0003, ADR-0009).
- R6. Moving to a new dataset is a create-and-swap: the controller creates the new `OSRMDataset` and updates the serving Deployment in place (server-side apply) to reference the new dataset's snapshot; it never mutates a built dataset.
- R7. Editing serving-config fields (`spec.serving.*`: resources, replicas, scheduling, placement) reconciles in place and never triggers a dataset swap.
- R8. A data-freshness upgrade (the served date advancing) fires only when the configured `updateSchedule` (cron/interval) ticks; with no schedule set, the served dataset is pinned indefinitely.
- R9. On a scheduled tick the controller resolves the latest available dataset for the region+profile and swaps only when it is newer than the dataset currently served.
- R22. Editing a dataset-definition field (`spec.dataset.backendVersion`) is a declared-intent change and triggers an immediate rebuild-and-swap through the safe-swap path, out of band from the schedule.
- R23. The effective serving engine version is the built dataset's `backendVersion` (via `status.servedDataset`), not the deployment's desired `spec.dataset.backendVersion` — a pinned/rolled-back older dataset serves on the engine it was compiled with.

**Reliability and fallback**

- R10. Every dataset swap is health-gated: the new rollout must pass the server readiness probe before it is considered good.
- R11. A stalled or failed swap automatically reverts serving to the last-known-good dataset; the previously-served dataset is retained until the new one validates.
- R12. A failed swap surfaces a clear terminal condition and never leaves serving in a degraded state.

**Observability**

- R13. The controller emits structured Kubernetes events for swap, upgrade, and fallback lifecycle transitions.
- R14. The controller exposes Prometheus metrics covering swap, upgrade, and fallback outcomes.
- R15. The controller sends notifications through a generic, configurable webhook on swap success, swap failure, and fallback; no channel or destination is hardcoded (Slack is one possible consumer).

**Configuration and agnosticism**

- R16. Serving resource requests/limits, replica count/HPA, PodDisruptionBudget, node scheduling (selectors/tolerations/affinity), and priorityClass are configurable spec fields with sensible defaults.
- R17. No field, default, or generated resource is coupled to any specific company, cloud, or ingress vendor; such values are configurable or omitted. Repo documents (proposals, ADRs, plans) never name the originating company.
- R18. Exposure is limited to a Service; the operator does not create Ingress or Gateway resources. External exposure is permanently the user's responsibility (KD6).
- R19 removed — the operator triggers no tests; post-deploy smoke checks moved to Deferred for later (R-IDs are stable, so the number is retired, not reused).

**Conventions and compliance**

- R20. All generated serving pods meet the restricted pod-security baseline (ADR-0005) and are covered by `hack/render` + kube-linter/trivy scanning (ADR-0007).
- R21. RBAC markers grant only the verbs the controller calls and are regenerated, not hand-edited (ADR-0006).

### Key Flows

- F1. Initial serving
  - **Trigger:** An `OSRMDeployment` is created referencing a `Ready` `OSRMDataset`.
  - **Steps:** Apply the serving Deployment (pod-template ephemeral volume restored per-pod from the dataset's `VolumeSnapshot`, per KD10) + Service; set `Ready`.
  - **Covers R1, R2, R3, R4.**
- F2. Dataset change → swap
  - **Trigger:** The served dataset target changes (a new dataset must be built).
  - **Steps:** Create the new `OSRMDataset`; wait for `Ready`; server-side apply the serving Deployment to reference the new dataset's snapshot; on success GC the superseded dataset.
  - **Covers R5, R6.**
- F3. Health-gated swap with fallback
  - **Trigger:** Any swap initiated by F2 or F4.
  - **Steps:** Roll out the new dataset; gate on the readiness probe; on pass, promote and GC old; on stall/failure, auto-revert to last-known-good, retain the old dataset, set a terminal condition, and notify.
  - **Covers R10, R11, R12.**
- F4. Scheduled auto-upgrade
  - **Trigger:** The opt-in `updateSchedule` ticks.
  - **Steps:** Resolve the latest available dataset; if newer than the one served, run the F3 swap; otherwise no-op. Serving-config edits never enter this path.
  - **Covers R7, R8, R9.**

### Acceptance Examples

- AE1. **Covers R7.** Given a running deployment, when only `resources` is edited, then the serving Deployment is updated in place and the served dataset is unchanged.
- AE2. **Covers R8.** Given no `updateSchedule` is set, when time passes and a newer dataset exists upstream, then no automatic upgrade occurs.
- AE3. **Covers R10, R11.** Given a scheduled swap to a dataset whose pods fail the readiness gate, when the rollout stalls, then serving auto-reverts to the last-known-good dataset and the old dataset is still available.
- AE4. **Covers R3.** Given the referenced `OSRMDataset` is not `Ready`, when the deployment reconciles, then it holds at a non-`Ready` condition and no server pod crash-loops.
- AE5. **Covers R9.** Given a scheduled tick when the currently-served dataset is already the latest, then no swap is performed.

### Scope Boundaries

**Deferred for later** (eventually, not v1):

- Post-deploy smoke checks (configurable route/table validation requests in the swap gate) — a future consideration, not on the roadmap (retired R19).
- Continuous geofabrik-staleness auto-detection (vs. schedule-only upgrade).
- A halt-and-alert fallback mode as an alternative to auto-revert.
- A multi-region convenience abstraction over many per-region custom resources.
- Additional deployment types and extended deployment configs (the secondary goal).

**Outside this product's identity**:

- Ingress / Gateway API exposure — the operator stops at the Service (KD6); external exposure is the user's responsibility.
- Triggering test suites (load/performance or otherwise) from the operator or its rollouts — testing pipelines are the user's own concern.
- Reproducing `osrm-deploy`'s specific mechanisms — the external config repo, the RWO→ReadOnlyMany disk flip, vendor-specific ingress, and per-region hardcoded resource tables.
- Managing edge, DNS, or TLS.

### Dependencies / Assumptions

- Depends on the existing `OSRMDataset` controller producing a `Ready` `VolumeSnapshot` as the serving input.
- Serving uses snapshot-per-pod generic ephemeral volumes (KD10 / proposal 0002); requires a `WaitForFirstConsumer`, snapshot-capable CSI `StorageClass` and an installed VolumeSnapshot API. No `StorageStrategy` field (the scaffolded type is removed/unused per 0002).
- The OSRM server image is `ghcr.io/project-osrm/osrm-backend:<version>`, reusing `compiler.GetOSRMImage`; the version comes from the served dataset (R23).

### Outstanding Questions

**Resolve Before Planning**

- None remaining — the served-dataset API shape is resolved in KD9.

**Resolved during planning**

- Pinning model — **resolved**: pin by date (`spec.dataset.sourceDate`); a future optional `spec.pinnedDataset` by-name override is backlog (KD12).
- Serving storage — **resolved**: snapshot-per-pod generic ephemeral volumes; no `StorageStrategy` field (KD10 / proposal 0002).

**Deferred to Planning**

- Exact Prometheus metric set and Kubernetes event reasons (Slice 5).
- Whether a manual "force upgrade now" trigger (e.g. an annotation) is offered in v1.
- Whether any finalizer is warranted for external teardown (likely none per ADR-0009).

### Sources / Research

- `osrm-deploy` (the parity source): orchestration `deployer/osrmDeployer.py`; native-rollback fallback `deployer/../deployment.py`; MD5 staleness check `regionDeployer.py`; Slack-only notify `deployer/notifications.py`; managed resources under `k8s_handlers/`; company/cloud coupling in node placement, domains, GCP disk semantics, and ingress class. (Grounded in this session; not persisted to disk.)
- Operator current state: `internal/controller/osrmdeployment_controller.go` (empty scaffold), `api/v1alpha1/osrmdeployment_types.go` (empty spec, registered in `PROJECT`), the `OSRMDataset` pattern in `internal/controller/osrmdataset_controller.go`, handler packages `internal/{storage,compiler,snapshot}`, and serving groundwork in `api/v1alpha1/storage_types.go` (`StorageStrategy`) and `internal/storage/utils.go` (commented `%s-serve`).
- Binding decisions: `docs/adr/0001` (status/reconcile), `0002` (handler packages), `0003` (immutable dataset, create-and-swap), `0005` (pod-security), `0006` (RBAC), `0007` (verification/static analysis), `0008` (serving updated in place via SSA), `0009` (owner-ref GC).
- Design proposals: `docs/proposals/0001-osrm-operator.md` (OSRMDeployment/serving design), `docs/proposals/0002-storage-strategy.md` (snapshot-per-pod, adopted), and `docs/proposals/0003-osrmdeployment-api.md` (this plan's API decisions — grouped spec, `sourceDate`-as-pin, version semantics; created in Slice 1 / U0).

---

## Delivery Slices

Each slice is a shippable increment tracked as a GitHub issue. The **v1 parity** slices sit under one milestone; the **future backlog** carries no milestone and can be picked once the baseline lands.

### v1 parity milestone

- Slice 1 — **Serving baseline.** Serve a fully-specified dataset: from `spec.dataset.{region, profile, backendVersion, sourceDate}` the controller creates the `OSRMDataset`, waits for `Ready`, and stands up an OSRM Deployment (snapshot-per-pod ephemeral volume) + `ClusterIP` Service; `Ready` condition, pod-security baseline, storage-prereq validation, trimmed RBAC. No cadence/pin-semantics/fallback yet. *Unlocked by:* the existing `OSRMDataset`. *Covers R1–R4, R18, R20, R21, R23.* **Detailed implementation plan below.**
- Slice 2 — **Dataset swap.** Create-and-swap to a new dataset via server-side apply; GC the superseded dataset. No safety net yet. *Unlocked by:* Slice 1. *Covers R5, R6.*
- Slice 3 — **Safe swap + automatic fallback.** Health-gate swaps and auto-revert to last-known-good on failure. *Unlocked by:* Slice 2. *Covers R10–R12.*
- Slice 4 — **Scheduled automatic upgrade.** Opt-in `updateSchedule`, decoupled from serving-config edits, using the Slice 3 safe-swap path. Also owns the out-of-band dataset-definition trigger: a `backendVersion` edit fires an immediate rebuild-and-swap (R22) through the same safe-swap path. *Unlocked by:* Slices 2, 3. *Covers R7–R9, R22.*
- Slice 5 — **Observability and notifications.** Events + Prometheus metrics + generic webhook. *Unlocked by:* Slices 1–4. *Covers R13–R15.*
- Slice 6 — **Production config surface.** Configurable resources, HPA, PDB, node scheduling, priorityClass — agnostic defaults. *Unlocked by:* Slice 1 (order-flexible). *Covers R16, R17.*

### Future backlog (no milestone)

- Continuous geofabrik-staleness auto-detection.
- Halt-and-alert fallback mode.
- Multi-region convenience abstraction.
- Optional `spec.pinnedDataset` by-name override (ignores `spec.dataset` when set).
- Additional deployment types.
- Extended deployment configs.

---

## Slice 1 Implementation Plan

The other slices remain requirements-only (above); this section is the implementation-ready plan for **Slice 1 — Serving baseline** (GitHub #15). Depth: Standard. It mirrors the `OSRMDataset` controller conventions (ADR-0001/0002) and adds an `internal/serving` handler package. Serving storage is snapshot-per-pod (KD10). Grounded in `docs/proposals/0001` (serving details), `0002` (storage), and the current-code references cited per unit.

### Key Technical Decisions

- KTD1. **New `internal/serving` handler package** — `New`/`Reconcile(ctx, dep) (ServePhase, error)` + pure `BuildServingDeployment`/`BuildServingService` funcs, mirroring `internal/snapshot` (ADR-0002). Instantiates KD10/KD11 for the serving side. Governs U2.
- KTD2. **Serving image + version from the built dataset.** Reuse `compiler.GetOSRMImage(dataset.Spec.BackendVersion)` so the pod runs the same engine the data was compiled with (implements R23). Governs U2, U3.
- KTD3. **`Ready`-only status via `setReady`; no `Finished`.** Long-lived resource always reconciles — drop the terminal short-circuit and `isTerminal`/`Finished` derivation from the copied skeleton (R4, ADR-0001). Governs U3.
- KTD4. **Deterministic hash-based dataset name for get-or-create.** Name the owned `OSRMDataset` `<deploymentName>-<shortHash(region|profile|sourceDate|backendVersion)>` (8–10 hex chars; deployment name truncated so the total stays ≤ ~53 chars — the name feeds a label value and the `<name>-compile` Job name, so the binding limit is 63). Deterministic naming turns the `generateName` duplicate-create race (create → crash/cache-lag → second create = a duplicate multi-hour compile) into an `AlreadyExists` no-op, and the hash form honors proposal 0001's rationale that content attributes live in spec/printer columns, not names. On get, verify `metav1.IsControlledBy` before trusting the object; an existing unowned dataset at the target name → sentinel `ErrDatasetConflict` → `Ready=False, DatasetConflict` + `terminalRequeueAfter` (mirrors the verify-before-adopt rule from ADR-0008/PR #14). This supersedes proposal 0001's "opaque generateName-based names" lock — recorded in proposal 0003 (U0). Same-tuple recovery under a pinned date is manual delete+recreate (ADR-0003); automated recovery always advances the tuple, so the tombstone never collides. Governs U3.
- KTD5. **Storage-prerequisite validation → named conditions** (proposal 0002): `StorageClassNotFound`, `StorageClassMisconfigured` (not `WaitForFirstConsumer`), `SnapshotAPIMissing`, `SnapshotClassNotFound`, each terminal-until-corrected (`terminalRequeueAfter`). Governs U3.

### Serving pod shape (load-bearing)

- **Image:** `compiler.GetOSRMImage(dataset.Spec.BackendVersion)` → `ghcr.io/project-osrm/osrm-backend:<ver>` (`internal/compiler/utils.go:69`).
- **Command (CH):** `osrm-routed --algorithm ch /data/<basename>.osrm`, `<basename> = <region-leaf>-<sourceDate>` (strip Geofabrik prefix, mirror `internal/compiler/utils.go:120`). `--max-table-size` left default (tunable later).
- **Data volume (proposal 0002):** generic ephemeral volume (GA since K8s 1.23) named `osrm-data` (short + distinctive — the per-pod PVC is named `<pod>-<volume>` and collisions with pre-existing PVCs block pod start), mounted read-only at `/data` — `ephemeral.volumeClaimTemplate` with `accessModes:[ReadWriteOnce]`, `storageClassName` from `spec.storage`, `dataSource: {kind: VolumeSnapshot, name: <via snapshot.GetSnapshotName()>, apiGroup: snapshot.storage.k8s.io}`, `resources.requests.storage` from `spec.storage.size` (must be ≥ the snapshot's `restoreSize`; today's snapshot is cut from the build PVC sized by the same field, so this holds).
- **Rollout strategy:** `maxSurge: 1` — each surged pod restores its own disk, so surge cost is transient extra storage plus a snapshot-restore (see the GKE restore-rate constraint below).
- **Probes (proposal 0001 §Serving details):** startup + readiness on `GET /nearest/v1/healthz/0,0` port 5000; the startup window must cover dataset load **plus lazy snapshot hydration** (restored cloud disks pull blocks on first read). Slice 1 defaults, sized from 0002's ~50–100 MB/s hydration figure: startupProbe `periodSeconds: 10`, `failureThreshold: 180` (≈30-minute ceiling); liveness gated behind startup. Probe tunability is a Slice 6 follow-up.
- **Pod security (ADR-0005):** `runAsNonRoot` **with explicit `runAsUser`/`runAsGroup: 65532`** — the image declares no `USER`, so `runAsNonRoot` alone is rejected by the kubelet with `CreateContainerConfigError`; mirror the compile Job's podSecurityContext (`internal/compiler/kubernetes.go:166-179`). Drop ALL caps, `readOnlyRootFilesystem` + a small `emptyDir` at `/tmp` as insurance, seccomp `RuntimeDefault`. Default file mode only reads `/data`; `/dev/shm` needs apply only to shared-memory mode (not v1).
- Anti-affinity / `preStop` / serve resources → **Slice 6**.

**Storage constraints (verified against current K8s/CSI/GCE docs):**

- **GKE restore rate limit (production constraint):** Compute Engine allows ~6 disk-restores per snapshot per target zone per hour. Snapshot-per-pod makes every replica a restore of the same snapshot, so an HPA burst or a rollout of >6 pods in one zone stalls Pending until the window resets. Mitigate: spread zones, `maxSurge: 1`, conservative HPA scale-up; a future "seed PVC per zone + PVC-clone dataSource" strategy removes the limit (post-v1, behind the `StorageProvider` seam). Documented in proposal 0002 via U0.
- **Failure surfacing:** ephemeral-PVC provisioning failures appear as pod events + a stalled rollout, not Deployment errors — the controller keys on Deployment `Progressing=False`/availability for stall detection (matters more in Slice 3, but Slice 1's `Deploying` reason already reads availability).
- **kind e2e is representative for restore mechanics** (csi-hostpath supports snapshot restore; `make kind-install-snapshot` provisions it) but the hostpath driver is single-node — don't read scheduling/topology behavior as cloud-representative.

### Implementation Units

#### U0. Proposals — document decisions (0003) + reconcile 0001/0002
- **Files:** `docs/proposals/0003-osrmdeployment-api.md` (new), `docs/proposals/0001-osrm-operator.md`, `docs/proposals/0002-storage-strategy.md`. Docs-only; do first so the design-of-record precedes code.
- **Writing constraint (binding for all proposals/ADRs, this unit and every future one):** never name the originating company — this is an open-source project and the company name must not be tied to it. Refer to the predecessor generically ("the internal deploy tool this operator replaces") and to its environment as "company-specific" where relevant.
- **Approach:** New `0003` (front-matter mirroring 0001/0002; "Supersedes in part" 0001) documenting: grouped spec (KD11), `sourceDate`-as-pin + future `pinnedDataset` override (KD12), the three edit classes and desired-vs-effective version (R22/R23), observed status fields alongside conditions, and confirmation of snapshot-per-pod (0002) — with an "Impact on 0001 & 0002" edit list. Additional 0003 content from the deepening pass: **supersede 0001's "opaque generateName-based names" lock** with the deterministic hash naming (KTD4) and the manual same-tuple recovery rule; **scope ADR-0001's "mirror this shape"** — `Finished`/terminal-short-circuit apply to one-shot resources, long-lived resources are Ready-only and "terminal" means persists-until-spec-or-cluster-change; the **no-`latest` rule** for `OSRMDeployment.spec.dataset.backendVersion` (digest-pinning as post-v1 hardening); the build-PVC race non-issue (serving restores from the snapshot, never the PVC); a flagged future `serveSize` split (one `storage.size` currently sizes both build and per-pod serve disks); the **upstream ~90-day retention interaction with pin-by-date** — any rebuild path (engine bump, recreation) for a pin older than the retention window terminally fails with `SourceNotFound`; recovery is advancing `sourceDate`, while serving survives on the durable snapshot; and "package per concern, not per kind" (Deployment+Service share `internal/serving`). Update `0001` (`pinnedDataset`→`sourceDate`; flat→grouped; Storage→point at 0002/0003; add "Superseded in part by 0003" banner). Update `0002` (cross-ref 0003 for grouped `spec.storage` + status fields; mark adopted; **replace the "Watches on StorageClass" requeue sentence with the `terminalRequeueAfter` polling idiom** per ADR-0001; **document the GKE ~6-restores-per-snapshot-per-zone-per-hour constraint** and its mitigations as a production consideration of snapshot-per-pod).
- **Test scenarios:** none -- documentation.

#### U1. API types — grouped `OSRMDeploymentSpec` + observed status
- **Requirements:** R1, R23 (spec/status shape), KD9/KD11/KD12.
- **Files:** `api/v1alpha1/osrmdeployment_types.go`; reuse `StorageSpec` from `api/v1alpha1/storage_types.go`; then `make manifests generate`.
- **Approach:** `DatasetSpec`: `region` (`Pattern=^[a-z-]+(/[a-z-]+)*$`, required), `profile` (`Enum=car;bicycle;foot`, default `car`), `backendVersion` (**required, no default, CEL `self != 'latest'`** — with tag `latest`, compile and serve can pull different binaries (`:latest` ⇒ `imagePullPolicy: Always` on every future pod) and OSRM crash-loops on version-mismatched data, silently breaking R23; the dataset-level `latest` default stays untouched for direct dataset users), `sourceDate` (`Pattern=^[0-9]{6}$`, required) — otherwise mirror `osrmdataset_types.go:28-52`. `ServingSpec`: `replicas *int32` (default 1). `spec.storage StorageSpec` (reuse). Status: keep `Conditions`; add `ObservedGeneration int64`, `ServedDataset`, `ServedSourceDate`, `ServedBackendVersion`, `ServiceName` (all `+optional`). Printcolumns: Ready/Reason/Region/Profile/SourceDate/Age. No whole-spec CEL.
- **Test scenarios:** none -- generated schema; exercised by U3/U5.

#### U2. `internal/serving` handler package + `Build*` funcs
- **Requirements:** R1, R2, R20, R23; KTD1, KTD2.
- **Dependencies:** U1.
- **Files:** `internal/serving/{handler.go,kubernetes.go,utils.go,kubernetes_test.go}`; `internal/snapshot/utils.go` or `kubernetes.go` (add `GetSnapshotName`).
- **Approach:** Mirror `internal/snapshot` shape: `New`, `Reconcile(ctx, dep) (ServePhase, error)`, thin `k8sHandler`, sentinels `ErrDeploymentConflict`/`ErrServiceConflict`, `ServePhase` enum. `utils.go`: `GetServingName`/`GetServiceName`/`DatasetBasename`, reuse `compiler.GetOSRMImage`. Add an exported `snapshot.GetSnapshotName(datasetName)` and use it in both `BuildSnapshot` and the serving builder — the snapshot name is currently inlined as `ds.Name` (`internal/snapshot/kubernetes.go:58`) and ADR-0002 forbids a second hard-coded copy. `BuildServingDeployment` and `BuildServingService` per the pod shape above; controller-ref to the `OSRMDeployment`.
- **Test scenarios (table-driven):**
  - Image = `ghcr.io/project-osrm/osrm-backend:<dataset.backendVersion>` even when the deployment's desired version differs (Covers R23).
  - Serve command uses `--algorithm ch` and `/data/<region-leaf>-<sourceDate>.osrm` (verify prefix strip for `europe/croatia`).
  - Ephemeral volume `dataSource` kind `VolumeSnapshot`, name = snapshot name, apiGroup `snapshot.storage.k8s.io`; mounted read-only at `/data`.
  - Startup probe carries the plan defaults (periodSeconds 10, failureThreshold 180); liveness gated behind startup.
  - Pod security: runAsNonRoot with runAsUser/runAsGroup 65532 set explicitly, all caps dropped, readOnlyRootFilesystem, seccomp RuntimeDefault (Covers R20).
  - Service selector matches pod labels; port 80→5000.
  - Both objects carry a controller owner-ref to the `OSRMDeployment`.

#### U3. OSRMDeployment reconcile
- **Requirements:** R1, R3, R4, R21; KTD2–KTD5.
- **Dependencies:** U1, U2.
- **Files:** `internal/controller/osrmdeployment_controller.go`, `internal/controller/osrmdeployment_controller_unit_test.go` (new, mirror `osrmdataset_controller_unit_test.go`).
- **Approach:** Struct gains `Recorder events.EventRecorder`, `ServingHandler *serving.ServingHandler`. Reconcile skeleton copied from `osrmdataset_controller.go:118-153` **minus** the terminal short-circuit; deferred `MergeFrom` patch + `ObservedGeneration`. Steps: (1) validate storage prereqs → named conditions + `terminalRequeueAfter`; (2) get-or-create target `OSRMDataset` (hash name per KTD4; on get, `metav1.IsControlledBy` guard — an unowned object at the target name → `ErrDatasetConflict` → `Ready=False, DatasetConflict` + `terminalRequeueAfter`, never adopt), set `status.servedDataset`; if the dataset reports `Finished=True` with `Ready=False` (terminal failure — e.g. `SourceNotFound` from a typo'd/expired pinned date) → `setReady(False, DatasetFailed)` embedding the dataset's own reason/message, emit a warning event, return `terminalRequeueAfter` (recovery is a spec edit that advances the tuple, per KTD4); else if not `Ready` → `setReady(False, DatasetNotReady)` and return (watch wakes on dataset Ready); (3) `ServingHandler.Reconcile` → ensure Deployment (SSA per ADR-0008) then Service, `errors.Is` sentinels → `setReady`+warning event; (4) derive readiness from Deployment availability → `setReady(True, Ready)` + populate `servedSourceDate`/`servedBackendVersion`/`serviceName`, else `Deploying`. `setReady` writes only `ConditionReady`. `SetupWithManager`: `For(OSRMDeployment).Owns(Deployment, Service, OSRMDataset).Named("osrmdeployment")`. RBAC markers (only verbs the code calls, ADR-0006): osrmdatasets get;list;watch;create + /status get; apps/deployments CRUD; core services CRUD; storageclasses get;list;watch; volumesnapshotclasses get;list;watch; events in `""` + `events.k8s.io`. **No `persistentvolumeclaims` or `volumesnapshots` grants** — ephemeral PVCs are pod-owned and never read by the controller, and dataset `Ready` already proves the snapshot exists. Trim the scaffold's `osrmdeployments` marker to `get;list;watch` (the controller only reads the CR and patches status); keep `/status` `get;update;patch` and `/finalizers` `update` (required for owned children under `OwnerReferencesPermissionEnforcement` — same documented reason as the dataset controller's marker).
- **Test scenarios (fake client + `events.FakeRecorder`):**
  - Missing/invalid StorageClass → `Ready=False, StorageClassNotFound`/`StorageClassMisconfigured`, no serving resources, `RequeueAfter=terminalRequeueAfter`.
  - Snapshot class unresolved → `Ready=False, SnapshotClassNotFound`.
  - Target dataset absent → controller creates it, `status.servedDataset` set, `Ready=False, DatasetNotReady` (Covers R3).
  - Dataset not Ready → `Ready=False, DatasetNotReady`, no Deployment.
  - Dataset terminally failed (`Ready=False, SourceNotFound` + `Finished=True`) → `Ready=False, DatasetFailed` carrying the dataset's reason, warning event emitted, no serving resources, `RequeueAfter=terminalRequeueAfter`.
  - Dataset Ready → Deployment+Service created (existence + owner-ref), `Ready=False, Deploying` until available.
  - Deployment available ≥ desired → `Ready=True, Ready`; `serviceName`/`servedSourceDate`/`servedBackendVersion` set.
  - Conflicting non-owned Deployment/Service → sentinel → `Ready=False` + warning event (drain recorder).
  - Pre-existing `OSRMDataset` at the target hash name NOT owned by this deployment → `Ready=False, DatasetConflict`, no adoption, no serving resources, `RequeueAfter=terminalRequeueAfter`.
  - Dataset name stays ≤ 53 chars and label-safe for a long region (`north-america/us/california`) and a long deployment name (truncation + hash).
  - Re-reconcile idempotent (no duplicate dataset/Deployment/Service).

#### U4. Manager wiring
- **Dependencies:** U2, U3.
- **Files:** `cmd/main.go`.
- **Approach:** Construct `serving.New(mgr.GetClient(), mgr.GetScheme())`; extend the `OSRMDeploymentReconciler` literal (`main.go:201-207`) with `Recorder: mgr.GetEventRecorder("osrmdeployment-controller")` and `ServingHandler`. apps/core types already in `clientgoscheme`.
- **Test scenarios:** none -- wiring; exercised by kind e2e.

#### U5. Render coverage, sample, static scans
- **Requirements:** R20, R21.
- **Dependencies:** U2.
- **Files:** `hack/render/main.go`, `config/samples/osrm_v1alpha1_osrmdeployment.yaml`, `config/samples/csi_hostpath_storageclass.yaml`, `.kube-linter.yaml` (only if a new exception is needed).
- **Approach:** In `hack/render/main.go` build a representative `OSRMDeployment` + its `OSRMDataset`, call `BuildServingDeployment`/`BuildServingService`, stamp `apps/v1`/`Deployment` + `v1`/`Service`, add `deployment.yaml`/`service.yaml` to the marshal map (ADR-0007). Fill the sample (`spec.dataset` europe/monaco car + a `sourceDate`, `spec.serving.replicas`, `spec.storage`). Flip `config/samples/csi_hostpath_storageclass.yaml` to `volumeBindingMode: WaitForFirstConsumer` — it currently declares `Immediate`, which KTD5's gate treats as terminal `StorageClassMisconfigured`, so without this flip the kind happy path can never reach `Ready` (compatible with the existing build-Job PVC path).
- **Test scenarios:** `make kube-linter` passes on rendered serving Deployment/Service (pod-security satisfied); `make trivy-scan` clean.

### Verification Contract

| Gate | Command | Applies to |
|---|---|---|
| Unit + generated up to date | `make manifests generate fmt vet lint test` | U1–U5 |
| Static security scans | `make kube-linter trivy-scan` | U5 |
| Kind e2e (real behavior) | `make kind-install-snapshot` → `make kind-deploy` → apply sample `OSRMDataset` + `OSRMDeployment`; observe serving Deployment rolls out with per-pod snapshot volume, Service exists, pod passes `/nearest/v1/healthz/0,0`, `Ready=True`; negatives: bad `storageClassName` → `StorageClassNotFound`, missing snapshot class → `SnapshotClassNotFound`; check logs for RBAC `forbidden` (ADR-0006). The kind StorageClass must be `WaitForFirstConsumer` (U5 flips the sample) or KTD5's gate blocks the happy path. Runbook: `docs/local-testing.md` / `verify-osrm-locally` skill. | U3, U4 |

### Definition of Done

`make manifests generate fmt vet lint test` + `make kube-linter trivy-scan` green; kind e2e reaches `Ready=True` on the happy path and the two negative conditions; no RBAC `forbidden`; no company-, cloud-, or ingress-vendor-specific coupling and no company name in any repo document (R17); proposals `0003`/`0001`/`0002` updated (U0). Do not commit the `newTag: dev` kind edit or `dist/`.

### Slice 1 follow-ups (out of scope)

- **Slice 2 GC safety rule (flagged by this plan's review):** deleting a superseded dataset deletes its snapshot, and any old-ReplicaSet pod rescheduled afterward fails PVC provisioning — Slice 2's "GC on success" must mean "no ReplicaSet still references the old snapshot", not merely "new rollout available".
- Update the umbrella decisions here as later slices land; add a backlog GitHub issue for `spec.pinnedDataset`.
- Optionally remove the dead `StorageStrategy` type/consts (proposal 0002 §6).
- Slice 6: serve resources, HPA, PDB, anti-affinity, `preStop`, placement, startup-probe tunables. Slice 4: `sourceDate` optional + `updateSchedule`/`historyLimit`; `--max-table-size` tunable.

---

## Deferred / Open Questions

### From 2026-08-17 review

- **Storage edits fit none of KD12's edit classes** — KD12 / U1 (P1, feasibility + adversarial, confidence 100)

  Editing storage fields on a live deployment has undefined, breakable semantics: the dataset-name hash excludes storage, so the edit flows straight into the pod template in place — shrinking the size below the snapshot's restore size makes every future per-pod restore fail and stalls rollouts. Decide which edit class `spec.storage` belongs to (likely dataset-definition, joining the hash — or a CEL freeze for Slice 1), together with the flagged future serve-size split.
