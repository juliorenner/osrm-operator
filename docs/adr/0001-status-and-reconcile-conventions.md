# ADR-0001 — Status & reconcile conventions

|            |          |
| ---------- | -------- |
| **Status** | Accepted |
| **Date**   | 2026-08-05 |

## Context

A reconciler needs a way to (a) report where a resource is in its lifecycle, (b) stop doing work once it's
done, and (c) write status without clobbering concurrent changes. Kubernetes offers two idioms for (a): a
single `status.phase` enum, or a list of `metav1.Condition`s. The API conventions discourage `phase` for new
types (a closed enum is awkward to evolve and drifts from conditions). We also want a terminal resource to
stop reconciling entirely, and status writes to be diff-based rather than full overwrites.

## Decision

- **Conditions, not phase.** Status is expressed with `metav1.Condition`s. The `OSRMDataset` uses two:
  `Ready` (True only on success) and `Finished` (True once the resource reaches a *terminal* state — success
  **or** a non-retried failure). Printer columns key on conditions.
- **Single status-writing chokepoint.** `setReady(status, reason, msg)` is the only place that writes the
  `Ready` condition, and it derives the `Finished` condition from the same `(status, reason)` in the same
  call — so the two can never drift. A helper (`isTerminal`) maps reason → terminal.
- **Terminal short-circuit.** At the top of `Reconcile`, once `Finished=True`, return immediately (before
  arming the status patch). A finished resource does no work and no writes; this also absorbs self-wakes
  from `Owns()` deletes and Job TTL expiry.
- **Deferred status patch.** Capture `statusBase := client.MergeFrom(obj.DeepCopy())`, mutate `obj.Status`
  during reconcile, and `r.Status().Patch(ctx, obj, statusBase)` in a `defer` using a named return error.
  Patches are diffs, so concurrent spec changes aren't clobbered.
- **`observedGeneration`.** Set `status.observedGeneration = obj.Generation` on each reconcile so clients can
  tell whether status reflects the latest spec.
- **Sentinel errors + `terminalRequeueAfter` for human-fixable states.** Config problems that only a user can
  fix (missing snapshot class, conflicting build PVC) are surfaced via sentinel errors, set a `Ready=False`
  reason, and `RequeueAfter` a fixed interval to re-check — rather than hot-looping with backoff.
- **Watch topology: `Owns`-only, event-driven.** `SetupWithManager` uses `For(&OSRMDataset{})` +
  `Owns(Job/PVC/VolumeSnapshot)` — no custom predicates, no `Watches` on unrelated types. The controller
  wakes on its CR and on its owned children (so a Job/snapshot status change drives reconcile, not polling);
  the only time-based requeue is `terminalRequeueAfter` for the human-fixable states above.
- **Events: warning-only, via one helper.** Events use the newer `events.k8s.io` recorder
  (`events.EventRecorder`, see ADR-0006 for the RBAC), and the controller emits **only `Warning` events**
  (failures worth surfacing) through a single `triggerWarningEvent` helper — no `Normal` event spam for
  routine progress, which the conditions already convey.

## Consequences

- Adding a new state = a new `Reason` (and, if terminal, extend `isTerminal`) — no enum migration.
- Because only `setReady` writes conditions, an agent must route all status changes through it.
- The short-circuit means a terminal resource is inert until deleted/recreated (see ADR-0003); this is
  intentional and fixes the "recompile after Job TTL" class of bugs.
- New controllers (e.g. `OSRMDeployment`) should mirror this shape.

## Amendment (2026-09-11): the schedule wake is a second time-based requeue

Proposal 0005 adds scheduled upstream checks to the OSRMDeployment. The check has no watch to
wake on, so the controller requeues for it. Two rules keep this within the ADR:

- **The wake is derived from persisted state.** `status.upgrade.nextCheckTime` is the slot
  anchor; a failed check retries from `status.upgrade.lastCheckTime`. The handler returns the
  duration to the next of them, and the controller returns the earliest of that and its blocker
  poll. With nothing served and no date, that duration is the whole result. A watch event that
  arrives first still runs the dataset and serving steps; the upstream probe itself is a no-op
  until the anchor is due.
- **The clock is injected** (`k8s.io/utils/clock`), so the pass stays testable with a fake clock.

`UpstreamTracking` is a third condition with one writer, `setUpstreamTracking`, which also removes
it when no schedule is set. `releaseSwapVerdict` is the one named exception to `setDatasetUpToDate`
being that condition's only writer: a tick moves the target without a spec generation change, so
the controller forgets a persisted `SwapFailed` on that pass and step 4 rewrites the condition.

## References

- `internal/controller/osrmdataset_controller.go` (`Reconcile`, `setReady`, `isTerminal`, the deferred patch).
- PRs #8 (SourceNotFound/Finished), #10 (observedGeneration).
- K8s API conventions — [typical status properties](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#typical-status-properties).
