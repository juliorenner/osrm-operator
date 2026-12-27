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
- **Terminal short-circuit.** At the top of `Reconcile`, once `Finished=True`, return before arming the
  status patch. A finished resource writes no status and never re-runs its pipeline; this also absorbs
  self-wakes from `Owns()` deletes and Job TTL expiry. It does one bounded piece of cleanup and nothing
  else — see the 2026-11-11 amendment, which lists the rules that keep it from becoming a way back in.
- **Deferred status patch.** Capture `statusBase := client.MergeFrom(obj.DeepCopy())`, mutate `obj.Status`
  during reconcile, and `r.Status().Patch(ctx, obj, statusBase)` in a `defer` using a named return error.
  Patches are diffs, so concurrent spec changes aren't clobbered.
- **`observedGeneration`.** Set `status.observedGeneration = obj.Generation` on each reconcile so clients can
  tell whether status reflects the latest spec.
- **Sentinel errors + `blockedPollInterval` for human-fixable states.** Config problems that only a user can
  fix (missing snapshot class, conflicting build PVC) are surfaced via sentinel errors, set a `Ready=False`
  reason, and `RequeueAfter` a fixed interval to re-check — rather than hot-looping with backoff.
- **Watch topology: `Owns`-only, event-driven.** `SetupWithManager` uses `For(&OSRMDataset{})` +
  `Owns(Job/PVC/VolumeSnapshot)` — no custom predicates, no `Watches` on unrelated types. The controller
  wakes on its CR and on its owned children (so a Job/snapshot status change drives reconcile, not polling);
  the only time-based requeue is `blockedPollInterval` for the human-fixable states above.
- **Events: warning-only, via one helper.** Events use the newer `events.k8s.io` recorder
  (`events.EventRecorder`, see ADR-0006 for the RBAC), and the controller emits **only `Warning` events**
  (failures worth surfacing) through a single `triggerWarningEvent` helper — no `Normal` event spam for
  routine progress, which the conditions already convey.

## Consequences

- Adding a new state = a new `Reason` (and, if terminal, extend `isTerminal`) — no enum migration.
- Because only `setReady` writes conditions, an agent must route all status changes through it.
- The short-circuit means a terminal resource runs no pipeline work until deleted/recreated (see
  ADR-0003); this is intentional and fixes the "recompile after Job TTL" class of bugs.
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
(Superseded by the 2026-12-24 amendment on failed swaps below: the exception is gone.)

## Amendment (2026-11-11): a terminal dataset still reclaims its compile pods

"Inert until deleted" was too strong in one place. Kubernetes holds
`kubernetes.io/pvc-protection` on a PVC while any pod references it, whatever that pod's
phase, so the build PVC the controller deletes before `Finished` cannot finalize while the
compile Job's pods exist — and they exist for the Job's TTL. The disk the delete was meant to
free stayed allocated for days.

So a `Finished` OSRMDataset now does exactly one thing: delete its compile Job's pods, an hour
after `Finished` was stamped. Three rules keep this inside the ADR:

- **One action, nothing else.** The carve-out deletes pods and returns. It never falls through
  to the build steps, so the "recompile after Job TTL" bug the short-circuit fixed stays fixed;
  a test pins that a `Finished` dataset whose Job is already collected creates neither a Job nor
  a PVC.
- **No status writes.** It returns before the deferred status patch is armed, so a terminal
  dataset still never writes status. A reclaim that fails therefore has no condition to set, and
  surfaces as a warning event instead — otherwise a missing `pods/delete` permission would leak
  every build's disk with nothing visible on the CR.
- **It repeats until the pods are observed gone.** A delete only asks a pod to leave; one can sit
  `Terminating` on an unreachable node while it still pins the volume. The pass requeues until it
  finds none, so a pod that never goes keeps the reclaim trying rather than being forgotten.
- **Ownership is verified before deleting.** The job-name label is client-forgeable, and a delete
  cannot be taken back, so both the Job and each pod are checked with `IsControlledBy` first
  (ADR-0008's verify-before-adopt rule). Without that, a user workload that happened to reuse the
  name `<dataset>-compile` after the Job's TTL collected the original would have its pods deleted.
- **The delay is read, not remembered.** The hour is measured from the `Finished` condition's
  `LastTransitionTime`, so a manager that restarts inside the window reclaims on its next wake
  instead of forgetting. The `RequeueAfter` is the normal path, not the guarantee.

Deleting the pods post-terminal rather than in the failing pass is deliberate. Reading
`Finished=True` back from the API server proves the attributed failure reason
(`CompileOOMKilled`, `SourceNotFound`) was persisted, so the pod — the only source of that
attribution — is never destroyed before the diagnosis is durable. An in-pass delete could not
offer that: the status patch is deferred, so no moment inside a pass comes after the write.

The hour keeps `kubectl logs` and any log collector working for a build that has just finished.
The Job itself is untouched and still GC'd by its own TTL, so finished builds stay visible and
alertable.

The trade this makes is deliberate rather than overlooked: the Job survives seven days while its
pods go after one, so a build that failed overnight is diagnosed from the condition's reason and
whatever a collector shipped, not from `kubectl logs`. The attributed reason is the part that
names the fix (`CompileOOMKilled` says to raise `limits.memory`), and it is persisted before any
pod is deleted. A cluster with no log collector gets one hour; that was accepted knowingly in
exchange for not holding a region-sized disk for a week.

## Amendment (2026-11-25): `terminalRequeueAfter` is renamed `blockedPollInterval`

A later code PR renames the constant this ADR originally called `terminalRequeueAfter`
to `blockedPollInterval`: `isTerminal` means "Finished, never retried", and the constant paces no
such state. Both controllers share it — the human-fixable `OSRMDataset` states `isTerminal` returns
false for, and the `OSRMDeployment` blocker states that `isTerminal`, an `OSRMDataset`-only
classifier, never sees. The interval and its use do not change.

The Decision above and ADR-0008 are written with the new name, so the old one survives only in
this heading and in the proposals under `docs/proposals/`, which record each design as it was
agreed and are not rewritten.

## Amendment (2026-12-24): an OSRMDeployment's Ready means "the serving state matches the spec"

Proposal 0006 reads this ADR as defining the OSRMDeployment's `Ready` as "serving traffic".
Proposal 0009 lets `spec.serving.replicas` be 0, and then no pod serves on purpose. So `Ready`
is defined as **the serving state matches the spec**:

| State | Ready | Reason |
| --- | --- | --- |
| Pods serve the served dataset | True | `Ready` |
| `spec.serving.replicas` is 0 and the serving Deployment is applied at 0, as asked | True | `ScaledToZero` |
| Pods should serve and do not, or a conflict blocks the operator | False | as before |

A Kubernetes Deployment at 0 replicas is `Available=True` for the same reason. The rest of this
ADR stands: the pass at zero is the normal pass, and every condition is computed as on any pass.

## Amendment (2026-12-24): a failed swap names its dataset, so `DatasetUpToDate` has one writer again

> Superseded in part by the 2026-12-25 amendment below: a failed swap is now retried before it is
> held, and `recordDatasetSwap` replaces `recordFailedSwapDataset`.

A failed swap used to hold for one spec generation, and a replica-count write moved the
generation and retried the failed dataset. A failed swap now names its dataset in
`status.datasetSwap.failedDataset` and holds while that dataset is the target (proposal 0009
amendment of the same date). A new target ends it with no second writer, so `releaseSwapVerdict` is
removed and `setDatasetUpToDate` is again the only writer of `DatasetUpToDate`.
`recordFailedSwapDataset`, called in the same status step, is the only writer of
`status.datasetSwap.failedDataset`.

## Amendment (2026-12-25): a failed swap's retry is a third time-based requeue

Proposal 0010 retries a failed swap after `spec.swapRetry.interval`. Two rules from the 2026-09-11
amendment carry over:

- **The wake is derived from persisted state.** `status.datasetSwap.lastFailureTime` plus the
  interval is the next retry; the serving handler returns the time until it, and the controller
  returns the earliest of that, the schedule wake and the blocker poll. A restart loses nothing.
- **The clock is injected** into the serving handler, as into the upgrade handler.
- **One uncached read guards the count.** When a retry is under way and the cached serving
  Deployment is not on the target, the handler re-reads it past the cache before deciding: a stale
  cache would otherwise count a failed attempt that did not happen.
- **A pass that errored after its Deployment apply still records `status.datasetSwap`.** The
  serving handler returns its outcome with a late Service, autoscaler or budget error (a Service
  conflict included), and the controller records the failed swap before returning: the apply may have reverted an attempt or started a
  retry, and the deferred status patch carries it.

`recordDatasetSwap` replaces `recordFailedSwapDataset` and writes the whole `status.datasetSwap`
(the failed dataset, the attempts count and the times) in the same status step. It is that object's only
writer. `setDatasetUpToDate` stays the only writer of `DatasetUpToDate`.

## Amendment (2026-12-27): a snapshot error's deadline is a time-based requeue on the OSRMDataset

ADR-0004's amendment of the same date waits out a VolumeSnapshot error for 2 hours before
`SnapshotFailed`. The snapshot controller may never write the VolumeSnapshot again, so no watch
event is sure to come at the deadline. The OSRMDataset controller requeues for it. The rules of the
2026-09-11 amendment carry over:

- **The wake is derived from persisted state.** The VolumeSnapshot's `creationTimestamp` plus
  `snapshot.SnapshotReadyDeadline` is the deadline. The snapshot handler returns the time left, and the
  controller returns it as `RequeueAfter`. A restart loses nothing.
- **The clock is injected** into the snapshot handler, as into the serving and upgrade handlers.

While waiting, the dataset stays `CreatingSnapshot`, not terminal, and writes no warning event; the
condition message carries the error. A watch event that comes first, such as the error clearing, runs
the pass as before.

## References

- `internal/controller/osrmdataset_controller.go` (`Reconcile`, `setReady`, `isTerminal`, the deferred patch).
- PRs #8 (SourceNotFound/Finished), #10 (observedGeneration).
- K8s API conventions — [typical status properties](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#typical-status-properties).
