---
title: OSRMDeployment Safe Swap and Automatic Fallback (Slice 3) - Plan
type: feat
date: 2026-09-03
artifact_contract: ce-unified-plan/v1
artifact_readiness: implementation-ready
product_contract_source: ce-plan-bootstrap
execution: code
issue: https://github.com/juliorenner/osrm-operator/issues/17
---

# OSRMDeployment Safe Swap and Automatic Fallback (Slice 3) - Plan

## Goal Capsule

- **Objective:** Implement issue #17 — a dataset swap whose rollout stalls automatically reverts to the last-known-good dataset, and the failure is surfaced as a clear, human-fixable condition without ever interrupting serving.
- **Authority hierarchy:** ADRs 0001–0012 and `docs/proposals/0003-osrmdeployment-api.md` are binding constraints; this plan decides within them. If implementation must contradict an ADR, stop and supersede the ADR explicitly rather than diverging.
- **Execution profile:** Code. Work on a feature branch, ship via PR (never commit on `main`). After editing `api/v1alpha1/*_types.go` or any `+kubebuilder` marker, run `make manifests generate` before anything else.
- **Stop conditions:** A finding that the revert can itself drop serving capacity — any path where repointing the pod template back to the served dataset terminates running good pods — stops implementation for re-planning. Everything else is implementer judgment.
- **Tail ownership:** The implementer owns the Verification Contract. The stall lifecycle is pinned by the table-driven tests in U4, which CI runs on every PR; the Kind run (U6) proves only what no test can — that a real Deployment controller stamps the condition on the deadline we set, and that the revert loses no pod.

---

## Product Contract

### Summary

When a dataset swap's rollout times out, the controller repoints the serving pod template back to the dataset that is already serving, and reports the failure as a new `SwapFailed` reason on `DatasetUpToDate` while `Ready` stays `True`. That reason is also what stops the controller retrying in a loop. Recovery is the repo's existing gesture: delete the failed dataset, or edit `spec.dataset`.

### Problem Frame

Slice 2 made a swap zero-downtime but not self-correcting. A rollout that can never finish — pods unschedulable, snapshot restore failing, an engine that will not load the data — holds at `DatasetUpToDate=False (RollingOut)` forever. Kubernetes notices: it stamps `ProgressDeadlineExceeded` on the Deployment after the deadline and then does nothing at all, because the Deployment controller neither stops a doomed rollout nor rolls it back. The surge pod retries indefinitely, the superseded dataset is pinned by the garbage-collection gate, and the old pods keep serving throughout — so the stall is invisible until someone notices the served date never moved.

### Key Decisions

- KD1. **The controller never writes its own `.spec`; the revert acts on the serving pod template only.** (session-settled: user-directed — chosen over rewriting `spec.dataset.sourceDate` back to the last-known-good date: a controller-authored spec write erases the user's declared intent, flaps against any GitOps re-sync, and makes `metadata.generation` mean "the user changed intent" when they did not.) Desired-vs-effective divergence is already the API's established shape for `backendVersion` (proposal 0003); this extends it to `sourceDate`. Governs R28, R30.
- KD2. **A failed swap is reported on `DatasetUpToDate`, and this slice adds no new condition type and no new status field.** (session-settled: user-directed — chosen over a dedicated `SwapHealthy` condition and over a `status.failedSwapDataset` field: `DatasetUpToDate` already means "served == target", and proposal 0003 admits observed status fields only for facts a client needs that do not belong in a condition message.) `SwapFailed` is a new reason on the existing condition. Governs R29, R30.
- KD3. **No last-known-good retention carve-out.** Auto-revert protects the pre-validation window; once a swap validates, the superseded dataset is still garbage-collected. Two costs are accepted with eyes open: rollback after a validated swap is not merely a multi-hour rebuild but **impossible** once the good `sourceDate` leaves Geofabrik's ~90-day window, where the rebuild terminally fails with `SourceNotFound` (proposal 0003); and "validates" here means only that pods passed the readiness probe, since smoke checks are deferred. Retaining the previous generation forever would double per-deployment snapshot cost permanently. A bounded soak-window retention is the alternative this rejects, recorded as follow-up. This answers the question the Slice 2 plan left open for this slice.

### Requirements

R-IDs continue the OSRMDeployment feature line's stable series (R1–R23 defined at milestone planning; R24–R27 in Slice 2). R10–R12 are this slice's carried scope, restated from issue #17's scope list; R28+ are new decisions made in this plan.

**Safe swap (carried from milestone scope)**

- R10. Every dataset swap is health-gated: a new dataset takes traffic only after its pods pass their readiness probe.
- R11. A stalled or failed swap rollout automatically reverts to the last-known-good dataset, which is retained until the new dataset validates.
- R12. A swap never leaves serving degraded, and a failed swap surfaces a clear terminal condition.

**Stall detection and revert (new)**

- R28. A swap rollout is treated as failed when the serving Deployment's pod template references the target dataset and the Deployment reports `Progressing=False` with reason `ProgressDeadlineExceeded`, has observed the current pod template, and reports at least one updated replica. The controller then repoints the pod template back to the served dataset in the same reconcile pass. The template check scopes the verdict to a rollout toward the target; the generation and replica clauses scope it to *this* rollout, because the condition belongs to the Deployment with no memory of which rollout timed it out and stays latched until replica counters move upward, which a template repoint momentarily prevents.
- R29. A failed swap is observable: `Ready` stays `True` naming the dataset still being served, `DatasetUpToDate=False` carries reason `SwapFailed` with a message naming the failed dataset, the Deployment's own `Progressing` reason and message, the dataset reverted to, the recovery gesture and its cost, and where to look for the underlying cause. A warning event is emitted on the pass that reverts, and not on later passes. The state is re-checked on the terminal poll interval.
- R30. The controller does not re-attempt a swap to a dataset whose rollout it already reverted, and needs no new state to remember that: a persisted `DatasetUpToDate` reason of `SwapFailed`, recorded against the same target and the same spec generation, suppresses the next attempt. Three things re-arm it — deleting the failed dataset (which rebuilds it), editing `spec.dataset`, and any other spec edit, because the condition's `observedGeneration` no longer matches. The last is what makes a stall the user can actually fix recoverable: a rollout can be given up on for reasons unrelated to the dataset, and the repair is often a serving-side edit that leaves dataset identity untouched.
- R31. A first rollout with nothing yet served has no last-known-good to revert to. It keeps the existing `Deploying` reason and requeue behaviour, and relays the Deployment's `Progressing` reason and message into the condition message so a first rollout that has timed out is legible rather than indistinguishable from one still in progress.
- R32. `kubectl get osrmdeployments` shows the `DatasetUpToDate` reason in its own `SwapReason` printer column, so a failed swap is diagnosable without `-o yaml`.

### Acceptance Examples

- AE1. Stalled swap auto-reverts. **Covers R11, R12, R28, R29.**
  - **Given** a deployment serving dataset A that is rolling out target B, **when** the serving Deployment stamps `Progressing=False (ProgressDeadlineExceeded)` with its template referencing B's snapshot, the current generation observed, and at least one updated replica present, **then** the same pass applies a pod template referencing A's snapshot, `Ready` stays `True` naming A, `DatasetUpToDate=False (SwapFailed)` names B and relays the Deployment's reason and message, a warning event is emitted, and the result requeues on the terminal poll interval.
- AE2. No flap after the revert. **Covers R30.**
  - **Given** AE1 has reverted and B is still built and Ready, **then** every subsequent pass reads the persisted `SwapFailed` reason, keeps applying A, never repoints to B, and emits no further event.
- AE3. Delete-and-recreate re-arms the swap. **Covers R30.**
  - **Given** AE2's suppressed state, **when** the user deletes dataset B, **then** the controller recreates B at the same hash name, the pass sees an unbuilt target and writes `DatasetUpToDate=False (BuildingDataset)` — releasing the suppression as a side effect of the normal blocker path — and once the rebuilt B is Ready the swap is attempted again.
- AE4. Spec edit re-arms the swap. **Covers R30.**
  - **Given** AE2's suppressed state, **when** `spec.dataset.sourceDate` advances to a new date, **then** the new target is created and unbuilt, the reason moves to `BuildingDataset`, and the swap to it proceeds through the normal build-and-roll path.
- AE7. A serving-side fix re-arms the swap without a rebuild. **Covers R30.**
  - **Given** AE2's suppressed state and a target that is still built and Ready, **when** any `spec` edit bumps the generation — the natural repair for a stall caused by a scheduling constraint that matches no node — **then** the recorded generation no longer matches, the suppression lifts, and the already-built target is rolled out again with no recompile.
- AE8. A verdict about one target does not suppress another. **Covers R30.**
  - **Given** `SwapFailed` recorded against target B, **when** the computed target is a different, already-built dataset, **then** the recorded target no longer matches and that dataset is rolled out normally.
- AE5. A re-armed target is not judged by the previous attempt's timeout. **Covers R28.**
  - **Given** a suppression that has been released and a newly built target, **when** the serving Deployment still carries `ProgressDeadlineExceeded` from the earlier attempt while its template still references the served dataset A, **then** the template check fails, no revert fires, and the target is applied normally.
- AE6. A stale timeout from an unrelated event does not revert a healthy swap. **Covers R28.**
  - **Given** a Deployment left `Progressing=False (ProgressDeadlineExceeded)` by an earlier unrelated timeout — a `spec.serving.replicas` bump beyond cluster capacity, since the condition stays latched until counters move upward — **when** a swap repoints the template to a built target and the new ReplicaSet reports zero updated replicas, **then** the updated-replica clause fails, no revert fires, and the rollout proceeds.

### Scope Boundaries

**Already satisfied — no work in this slice**

- R10's health gate ships in Slice 1 and 2: the serving pods carry startup, readiness and liveness probes (`internal/serving/utils.go`), the rollout runs at `maxUnavailable: 0`, and only a rollout-complete predicate flips the served dataset. A dataset that fails to load cannot take traffic. The probe is a single nearest-neighbour query, so it proves the engine loaded a file — not that the data is the right region, complete, or routable; semantic correctness arrives only with the deferred smoke checks.
- R11's retention half also ships in Slice 2: the garbage-collection release gate is closed while a rollout is incomplete, so the last-known-good dataset is retained for exactly as long as the swap is unvalidated.

**Out of scope (later slices / backlog)**

- Optional configurable smoke-test route and table requests in the swap gate — proposal 0003 lists post-deploy smoke checks as deferred product scope, and adding them means new API surface.
- Halt-and-alert fallback mode — issue #23.
- Scheduled automatic upgrades and optional `sourceDate` — Slice 4 (issue #18). Note for that slice: an unattended tick that resolves the same failed date will not re-arm a suppressed swap, so data freezes with no human in the loop.
- Extending `test/e2e/` to cover the swap. That job's Kind cluster has no snapshot stack, and a real swap there needs two built datasets — a pinned `sourceDate` would 404 once it leaves Geofabrik's ~90-day window and turn CI red on its own. The regression net is U4's table, which CI already runs on every PR.
- A configurable progress deadline. Injecting it would change `BuildServingDeployment`'s exported signature, which `hack/render/main.go` and a dozen builder tests call, and a too-low value stamps `ProgressDeadlineExceeded` on a healthy slow rollout and triggers a false revert. If it is worth having, it is worth its own change with its own justification — not testing plumbing.

**Deferred to follow-up work**

- A re-arm for a purely cluster-side repair, where nothing in the spec changes. A timed cooldown on the suppression — releasing it once the condition is older than some interval — is the natural shape and needs no new state either; it was deferred to avoid periodically re-attempting a dataset that is genuinely unservable.
- Bounded soak-window retention of the superseded dataset after a validated swap, the alternative KD3 rejects.
- A faster stall verdict, whether by a tunable deadline or by pod-state inspection.

---

## Planning Contract

### Key Technical Decisions

- KTD1. **The stall signal is the serving Deployment's own `Progressing=False / ProgressDeadlineExceeded` condition, scoped by three cheap clauses.** (session-settled: user-directed — chosen over operator-side pod inspection: the Kubernetes Deployment controller already owns the timer, so the operator needs no clock, no attempt counter and no new RBAC.) The condition alone is not enough, and the gap is not a narrow race. `DeploymentTimedOut` short-circuits on its own reason, and `DeploymentProgressing` keys only on replica counters that move *backwards* on a template repoint — the new ReplicaSet reports zero replicas until its first pod object exists — so a leftover timeout survives into the next swap. The Deployment controller writes `ObservedGeneration`, the counters and the condition in one status update, and that update is exactly what wakes this controller's `Owns(&appsv1.Deployment{})` watch, so a swap starting from a latched Deployment is *guaranteed* to be woken into the false-revert state once. Three clauses close it: the pod template must reference the target (scopes to a rollout toward the target), `ObservedGeneration >= Generation` (Kubernetes has seen our template), and `UpdatedReplicas > 0` (a pod object exists, so any stale timeout has already been re-evaluated). Governs R28.
- KTD2. **Stall detection runs before the serving apply, off the live Deployment the pass already read; the revert is that same pass's single apply.** `readPassState` fetches the serving Deployment at the top of every pass, so the branch that picks the apply payload can consult it. Detecting after the apply would mean repointing at the target and then immediately repointing back — two applies and a wasted rollout.
- KTD3. **The persisted `DatasetUpToDate` reason is the retry suppression; no field records it.** (session-settled: user-directed — chosen over a `status.failedSwapDataset` field holding the dataset name or UID: the reason is a typed enum written through the existing `setDatasetUpToDate` chokepoint and persisted by the same status patch. The message stays prose and is never parsed.) Two further clauses scope it, both reading state the condition and status already carry. The recorded `status.targetDataset` must equal the computed target — defence-in-depth against future keep-set changes rather than a wedge reachable today. The condition's `observedGeneration` must still equal the spec's, so **any** spec edit re-arms the swap (session-settled: user-directed — chosen over a permanent latch and over a timed cooldown: a stall is frequently caused by something outside the dataset, such as a scheduling constraint that matches no node, and the repair is a serving-side edit that changes no dataset identity; without this the user fixes the real cause and the operator keeps serving the old dataset until someone pays a full recompile). Instantiates KD2; governs R29, R30.
- KTD4. **The failed-swap state is carried by the existing `targetBlocker` machinery, and only the reverting pass carries the event.** Reusing the blocker gets `updateSwapState`'s single-writer chokepoint, `emitBlockerEvent`, and `blockerResult`'s terminal poll for free (ADR-0001), and is what makes KTD3's automatic release hold. The suppressed blocker leaves `event` empty — the field exists for exactly this distinction — so a one-time revert is not re-announced every five minutes for the life of the state.
- KTD5. **The stall predicate lives in `internal/serving` beside `RolloutComplete`.** Rollout mechanics are the serving domain's concern (ADR-0002); the controller maps the predicate onto condition reasons and messages, as it already does for every other domain sentinel.
- KTD6. **The reconcile's own `Get` of the OSRMDeployment reads through the API reader.** The revert's Deployment apply precedes the pass's deferred status patch, so the Deployment's watch event can reach the informer before the status write lands. A pass reading a stale CR would see `RollingOut`, miss the suppression, miss the stall check (the template no longer references the target), and repoint straight back at the failed dataset — a 35-minute doom loop. Worse, the deferred patch base is a `MergeFrom` of that stale object with no optimistic lock, so `SwapFailed` would be silently overwritten with `RollingOut` and the only report the slice produces would be erased. Switching the single top-of-reconcile read to the manager's API reader fixes both with one line and no new concept, and costs one GET per pass on a single-digit-cardinality resource. `datasetGCReleased`'s targeted bypass stays as it is — that one reads a different object.

### High-Level Technical Design

Swap lifecycle as seen through the `DatasetUpToDate` condition, extended with the new terminal state. The condition is both the report and the control state — the `SwapFailed` self-loop is the retry suppression:

```mermaid
stateDiagram-v2
  [*] --> UpToDate : served == target
  UpToDate --> BuildingDataset : spec.dataset edit (new target created)
  BuildingDataset --> RollingOut : target Ready, pod template repointed
  BuildingDataset --> TargetDatasetFailed : build finishes failed
  RollingOut --> UpToDate : rollout complete, served flips, old dataset GC'd
  RollingOut --> SwapFailed : scoped stall verdict, template reverted to served
  SwapFailed --> SwapFailed : every later pass, no retry, no event, terminal poll
  SwapFailed --> BuildingDataset : failed dataset deleted and recreated
  SwapFailed --> BuildingDataset : spec.dataset edited to a new tuple
  SwapFailed --> UpToDate : spec.dataset edited back to the served tuple
```

Per-pass selection of the dataset the serving apply is fed, inside the something-is-served branch:

```mermaid
flowchart TB
  A[Pass reads live Deployment and owned datasets] --> B{Target blocked?}
  B -->|yes: building, failed, conflict, storage| C[Apply served dataset, blocker reason\nsuppression released by the reason write]
  B -->|no: target is built| D{Reason == SwapFailed\nAND targetDataset == computed target?}
  D -->|yes| E[Suppressed: apply served, SwapFailed, no event]
  D -->|no| F{Template references target\nAND scoped stall verdict?}
  F -->|yes| G[Warn, apply served dataset, SwapFailed]
  F -->|no| H[Apply target dataset, RollingOut]
```

Diagrams are directional; prose and per-unit fields are authoritative where they differ.

### Risks & Dependencies

- **Detection takes as long as the deadline — roughly 35 minutes** (the 2100s deadline: a 30-minute startup-probe ceiling plus a 5-minute margin). Serving is unaffected the whole time — the old ReplicaSet holds capacity at `maxUnavailable: 0` — but the user sees `RollingOut` for that window before `SwapFailed` appears.
- **The updated-replica guard trades a false positive for a rarer false negative.** If a `ResourceQuota` or an admission webhook blocks pod creation outright, no pod object ever exists, the verdict never fires, and the swap holds at `RollingOut` indefinitely. That is Slice 2's current behaviour rather than a regression, and it is the deliberate trade against the alternative: reverting a healthy swap and latching a failure whose only exit is hours of recompute.
- **A purely cluster-side fix does not re-arm the swap.** Any spec edit lifts the suppression, and so does deleting the failed dataset (at the cost of a recompile), but restoring capacity or uncordoning a node changes neither the spec nor the dataset — so the retry still needs a spec touch. A timed cooldown would close this; it was weighed and deferred rather than ship a periodic re-attempt of a genuinely bad dataset.
- **Nobody is named as the one who notices.** After the revert the deployment reads healthy on every signal an operator habitually watches — `Ready=True`, pods available, no restarts — with the failure visible only in the `SwapReason` column and a warning event that ages out within the hour. Surfacing it there is the operator-native answer and consistent with ADR-0010's line that observability plumbing is the user's platform, but the "no new operational toil" bar rests on the user alerting on the condition themselves. Recorded as a product bet, not a solved problem.
- **Control state living in a condition reason is only safe while the single writer holds.** If a future branch reports swap state without going through `updateSwapState`, the suppression silently breaks. Pinned by KTD4 and by U4's release scenario.
- **A revert after partial progress leaves a transient reporting mismatch.** If some target pods were already available when the verdict fires, the revert scales the served ReplicaSet back up while those target pods keep serving until the restored pods come up, so `Ready` names the served dataset slightly before it is uniformly true.
- **Behavioural change to shipped Slice 2 semantics** — a stalled rollout no longer holds at `RollingOut` indefinitely. Pinned by U4's table.

### ADR Conformance

Every ADR, and how this slice sits with it. The rows are the owner of the ADR claim; the Definition of Done cites this table rather than restating it.

| ADR | How this slice conforms |
|---|---|
| 0001 status & reconcile | `SwapFailed` is a reason on an existing condition, not a phase field. `setDatasetUpToDate` stays the only writer, reached only through `updateSwapState` (KTD4). Deferred `MergeFrom` patch, `observedGeneration`, and `Owns`-only watches are untouched — no new watch, no new time-based requeue beyond the existing `terminalRequeueAfter`. The new event is `Warning` through `triggerWarningEvent`. The `Finished` condition and terminal short-circuit stay absent, per proposal 0003's scoping of this ADR for long-lived resources. The API-reader read (KTD6) follows the precedent `datasetGCReleased` already set, and makes the deferred patch base fresh. |
| 0002 domain handler packages | `RolloutStalled` lands in `internal/serving` beside `RolloutComplete` (KTD5); the controller only maps it to a reason and message. No handler constructor or `Build*` signature changes. |
| 0003 immutable one-shot dataset | No dataset is edited. Recovery is delete and recreate (AE3) or a new identity tuple (AE4) — the ADR's own recovery model. |
| 0004 job failure semantics | Not touched. A terminally failed target still relays through the existing `TargetDatasetFailed` path; this slice adds no Job, exit code, or `PodFailurePolicy` behavior. |
| 0005 pod security baseline | Not touched. The revert re-applies the existing pod-template builder with a different dataset; no container, volume, or `securityContext` field changes. |
| 0006 RBAC least privilege | No new client call against a new kind, so no new verb: the stall signal and the API-reader read both cover objects already granted. Gated by a `role.yaml` no-diff check and the `forbidden` grep. |
| 0007 verification & static analysis | Package logic via table-driven fake-client tests (U1, U4), which CI runs on every PR — that is the regression net. No envtest spec is added: the suite builds its reconciler by hand with no manager, cache or watches (`osrmdeployment_controller_test.go` says so in comment), so it would duplicate U4 rather than add a layer, and this slice adds no CEL rule, defaulting, or status field for envtest to validate. `hack/render` is unaffected because no `Build*` signature changes, and no new kube-linter baseline entry is required. The Kind run (U6) closes the layer neither reaches. |
| 0008 build artifacts write-once | Respected by scope: this slice writes only serving resources, which ADR-0011 governs. No `Update` or `Patch` reaches a Job, PVC, or VolumeSnapshot. |
| 0009 lifecycle & cleanup | Owner-reference GC unchanged, no finalizer added. The revert deletes nothing; the failed target is retained by the existing keep-set until the user acts. |
| 0010 exposure stops at the Service | No exposure surface touched — no new spec field, no Ingress or Gateway concept. |
| 0011 serving resources via SSA | The revert *is* an apply: it reuses `ServingHandler.Reconcile`, so the pre-apply `IsControlledBy` guard, the frozen `osrm-operator-serving` field manager, and the apply-configuration payload all carry over unchanged. Reverting by any other write path would violate this ADR. |
| 0012 code readability | The apply-payload selection is extracted as a named classification function rather than an inline branch chain (U4); the suppression read site carries a why-comment with its provenance; errors keep `%w` wrapping; tests stay headless and table-driven (§8). |

### Sources & Research

- Issue #17 (scope, R10–R12) and `docs/proposals/0003-osrmdeployment-api.md` — desired-vs-effective versions, terminal-until-corrected semantics for a long-lived resource, deferred smoke checks, same-tuple recovery by delete and recreate, the ~90-day upstream retention window and its `SourceNotFound` consequence, and the bar for observed status fields.
- `docs/plans/2026-08-23-001-feat-dataset-swap-slice2-plan.md` — the flagged Slice 3 question about a last-known-good retention carve-out, answered by KD3.
- Repo anchors: reconcile branches and blocker mapping `internal/controller/osrmdeployment_controller.go` (`reconcileWhileServing`, `reconcileInitialDeploy`, `prepareTargetDataset`, `updateSwapState`, `setDatasetUpToDate`, `datasetGCReleased`, `datasetGCKeepSet`, `classifyTargetDataset`); rollout predicate `internal/serving/handler.go` (`RolloutComplete`, `ServedSnapshotName`); probe and progress-deadline constants `internal/serving/utils.go`; existing fake-client helpers `internal/controller/osrmdeployment_controller_unit_test.go` (`liveServingDeployment`, `servingSnapshotRef`, `newDeployReconcilerWithUncached`).
- External (load-bearing): the Deployment controller stamps `Progressing=False / ProgressDeadlineExceeded` and then takes no corrective action — automatic rollback went away with the `extensions/v1beta1` `DeploymentRollback` API, so reverting is the operator's job. `DeploymentTimedOut` short-circuits on its own `TimedOutReason`, and `DeploymentProgressing` keys only on replica-counter movement, so the condition survives a template repoint until the new ReplicaSet's first pod object exists — the basis for KTD1's scoping clauses. `Status.UpdatedReplicas` counts non-terminating Pod objects for the current template, so a Pending, unschedulable, or crash-looping pod still counts and only a blocked pod *creation* leaves it at zero.

---

## Implementation Units

U-IDs are stable across plan revisions; the gaps at U2 and U5 are units this plan carried and removed, not renumbering.

### U1. Scoped stall predicate in the serving package

- **Goal:** The serving domain exposes "this rollout has given up", scoped so a leftover timeout cannot be attributed to a swap that just started.
- **Requirements:** R28 (KTD1, KTD5).
- **Dependencies:** none.
- **Files:** `internal/serving/handler.go`, `internal/serving/handler_test.go`.
- **Approach:** Add a `RolloutStalled` predicate returning true only when the `Progressing` condition is `False` with reason `ProgressDeadlineExceeded`, `Status.ObservedGeneration >= Generation`, and `Status.UpdatedReplicas > 0`. Make it nil-safe — the caller passes `view.liveDeploy`, which is nil when no serving Deployment exists — noting that `RolloutComplete` beside it is *not* nil-safe today and is not being changed. Do not consult available replicas: a stalled rollout still has the old ReplicaSet's replicas available, which is exactly why the deployment stays `Ready`. The doc comment carries the why: the condition belongs to the Deployment, not to a rollout, and the zero-replica window after a repoint is precisely when it cannot be trusted.
- **Patterns to follow:** `RolloutComplete` in the same file — exported pure predicate, doc comment stating why the naive reading is wrong.
- **Test scenarios:**
  - `Progressing=False, Reason=ProgressDeadlineExceeded`, generation observed, one updated replica → stalled.
  - Covers AE6. Same condition but `UpdatedReplicas == 0` → not stalled (the leftover-timeout window).
  - Same condition but `Status.ObservedGeneration` behind `Generation` → not stalled.
  - `Progressing=True` mid-rollout, `Progressing=False` with a different reason, no `Progressing` condition, and a nil Deployment → all not stalled.
- **Verification:** `make test` green; the predicate has no caller yet, so the unit lands as a pure addition.

### U3. Swap reason visible in `kubectl get`

- **Goal:** A failed swap is diagnosable from a plain `kubectl get osrmdeployments`, and the new reason is documented where the condition is documented.
- **Requirements:** R32.
- **Dependencies:** none.
- **Files:** `api/v1alpha1/osrmdeployment_types.go`; regenerated `config/crd/bases/*` via `make manifests`, never by hand.
- **Approach:** Add a printer column named `SwapReason`, bound to the `DatasetUpToDate` reason, immediately after the existing `Reason` column — named rather than a second `Reason`, since the existing one is bound to `Ready` and two identical headers would defeat the requirement. Extend the `DatasetUpToDate` documentation on the status type with the `SwapFailed` reason.
- **Patterns to follow:** the existing printer columns and condition documentation in the same file; self-contained comment style with no slice or issue jargon.
- **Test scenarios:** Test expectation: none — markers and doc comments with no behavior; the `make manifests` diff is the check.
- **Verification:** `make manifests generate` produces a clean diff limited to generated files; the column appears in the U6 Kind run.

### U4. Revert on stall in the deployment reconcile

- **Goal:** A stalled swap reverts to the served dataset, reports itself once, and does not retry until re-armed.
- **Requirements:** R11, R12, R28–R31 (KD1, KD2, KTD2, KTD3, KTD4, KTD6); AE1–AE6.
- **Dependencies:** U1.
- **Files:** `internal/controller/osrmdeployment_controller.go`, `internal/controller/osrmdeployment_controller_unit_test.go`.
- **Approach:**
  1. Add the condition reason `SwapFailed` (on `DatasetUpToDate`) and the `SwapReverted` warning event to the existing reason and event blocks.
  2. Switch the top-of-reconcile `Get` of the OSRMDeployment to the manager's API reader (KTD6), with a why-comment recording the lag and that it also keeps the deferred patch base fresh. Wire the reader in at construction alongside the one `serving.New` already takes.
  3. Extract the apply-payload choice as a named classification function returning the dataset to apply plus an optional blocker — the shape `classifyTargetDataset` already uses for the target side (ADR-0012 §5) — rather than an inline branch chain in `reconcileWhileServing`.
  4. Order its branches per the design flowchart: a target-side blocker keeps serving as today; otherwise a suppression match (persisted reason `SwapFailed` and recorded `status.targetDataset` equal to the computed target) suppresses the swap; otherwise a live Deployment whose template references the target and which meets the scoped stall verdict reverts; otherwise the target is applied as today. Read the persisted reason before `updateSwapState` rewrites it.
  5. Express the suppressed and just-reverted states as `targetBlocker`s so `updateSwapState`, `emitBlockerEvent` and `blockerResult` carry them unchanged (KTD4), with `event` set only on the reverting blocker and left empty on the suppressed one. The message names the failed dataset, relays the Deployment's `Progressing` reason and message — the relay idiom `classifyTargetDataset` already uses — names the dataset reverted to, states that recovery is deleting the dataset (which rebuilds it, costing a full recompile) or editing `spec.dataset`, and points at `kubectl describe deployment` for the underlying cause.
  6. Write no reset logic for the suppression. Every blocked pass already writes its own reason through the single writer, which is what releases it (KTD3); the why-comment at the read site records that so a later reader does not add a redundant clear.
  7. In `reconcileInitialDeploy`, relay the Deployment's `Progressing` reason and message into the existing `Deploying` message when the rollout has timed out. No new reason, no new event, no branch, no requeue change (R31).
  8. Touch no RBAC marker, no `.spec` field, and no status field.
- **Execution note:** This changes shipped Slice 2 behavior — a stalled rollout previously held at `RollingOut` forever. Write the AE1–AE6 table against the current controller first to pin what exists, then add the branch until the new table passes.
- **Test scenarios** (table-driven, fake client; Deployment `Progressing` condition, generation counters, pod template, and the deployment's prior `DatasetUpToDate` condition seeded per scenario):
  - Covers AE1. Serving A, target B built, Deployment stalled with template referencing B, generation observed, one updated replica: apply payload references A, `Ready=True` naming A, `DatasetUpToDate=False (SwapFailed)` naming B and relaying the Deployment's reason and message, warning event emitted, `RequeueAfter=terminalRequeueAfter`.
  - Covers AE2. Prior reason `SwapFailed` with recorded target B, B still built: apply payload still references A, `SwapFailed` persists, no repoint, no event emitted this pass.
  - Covers AE3, AE4, and KTD3's no-reset-code claim. Prior reason `SwapFailed`, target seeded unbuilt: reason moves to `BuildingDataset`, apply payload references A. Then target Ready: apply payload references B, reason `RollingOut`.
  - Covers AE5. Suppression released, target newly built, Deployment still stalled but its template references A: no revert, target applied, reason `RollingOut`.
  - Covers AE6. Target built, Deployment stalled with template referencing the target but `UpdatedReplicas == 0`: no revert, target applied.
  - Stale-cache guard: using `newDeployReconcilerWithUncached` to diverge the two views, the pass after a revert reads `SwapFailed` from the uncached reader and keeps applying A even though the cached object still shows `RollingOut`.
  - Covers R31. Nothing served, first rollout timed out: `Ready=False (Deploying)` with the Deployment's reason and message relayed into the message, requeue behaviour unchanged.
- **Verification:** `make test` green; the table covers every branch of the classification function, and `make manifests` shows no RBAC change.

### U6. Kind verification and runbook

- **Goal:** Prove against a real Deployment controller the two things no test can — that the condition is stamped on the deadline we set, and that the revert loses no serving pod.
- **Requirements:** R11, R12, R28–R32 end-to-end; the issue's "verified on Kind".
- **Dependencies:** U1, U3, U4.
- **Files:** `docs/local-testing.md`.
- **Approach:** Add a Slice 3 section to the runbook, run on a Kind cluster dedicated to this slice (`DEV_KIND_CLUSTER=<slice-3-cluster>`) rather than the shared `desktop` cluster, which a concurrent session may hold and which this procedure disrupts by tainting nodes. To keep an attempt to minutes rather than 35, document temporarily lowering `startupProbeFailureThreshold` in `internal/serving/utils.go` for the dev build only, and note that patching the live Deployment instead does not work — the next server-side apply restores it. Sequence, in this order — **the ordering is the point**: reach a serving deployment via the existing Slice 2 flow; advance `sourceDate` and let the target dataset's compile Job run to completion on schedulable nodes; only then cordon or taint the nodes so the surge serving pod cannot schedule. Cordoning first blocks the compile Job too — neither the Job nor the serving pod sets a toleration or nodeSelector — so the target never builds, the swap never starts, and no rollout can stall. Observe AE1 through the printer columns, confirm the pod template returns to the old snapshot and that no serving pod was lost. Uncordon before the AE3 leg, since the rebuilt dataset's compile Job needs schedulable capacity, then delete the failed dataset and watch the rebuild re-arm the swap. Note that the rebuild may transiently show a Job or snapshot conflict against the deleted dataset's children while the owner-reference cascade completes, and that this self-heals rather than indicating a defect. Run the RBAC `forbidden`-grep check.
- **Test scenarios:** Test expectation: none — documentation plus manual verification; the behaviours are covered by the U1 and U4 tables.
- **Verification:** The documented sequence executed once end-to-end on Kind with AE1 and AE3 observed; `make kube-linter trivy-scan` clean; the runbook section reviewed against what was actually run; the temporary probe-threshold edit reverted before commit.

---

## Verification Contract

| Gate | Command | Applies to |
|---|---|---|
| Generated files current | `make manifests generate` (clean diff or committed) | U3 |
| Static + unit | `make manifests generate fmt vet lint test` | every unit |
| Manifest scanning | `make kube-linter trivy-scan` | U3 onward |
| Kind end-to-end | runbook sequence in `docs/local-testing.md` (Slice 3 section, U6), on a cluster dedicated to this slice | before PR merge |
| RBAC unchanged | `make manifests` produces no diff in `config/rbac/role.yaml` | U4 |

CI already runs `make test` on every PR against a fresh runner, so U1's and U4's tables are the automated regression net for this slice. `test/e2e/` is deliberately not extended, and no envtest spec is added — see Scope Boundaries and the ADR-0007 conformance row.

## Definition of Done

- All four units (U1, U3, U4, U6) complete with their per-unit verification.
- `make manifests generate fmt vet lint test` and `make kube-linter trivy-scan` pass (issue #17 DoD).
- Slice 3 Kind verification executed with AE1 and AE3 observed; no `forbidden` in manager logs.
- No company-, cloud-, or ingress-vendor-specific coupling introduced (issue #17 DoD).
- Every row of the Planning Contract's ADR Conformance table holds in the shipped diff.
- The controller writes no field under `.spec` (KD1) and adds no status field (KD2) — both verifiable by inspection of the diff.
- No abandoned experimental code in the diff; the temporary probe-threshold reduction used for Kind verification is reverted; no committed `newTag: dev` edit to `config/manager/kustomization.yaml` and no committed `dist/`.
- Shipped via PR from a feature branch; plan deviations that contradict an ADR were escalated, not silently diverged.
