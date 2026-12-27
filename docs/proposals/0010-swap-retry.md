# Proposal 0010 — Retry a failed swap with a backoff

|                          |                                                                                              |
| ------------------------ | -------------------------------------------------------------------------------------------- |
| **Status**               | Adopted                                                                                      |
| **Authors**              | @juliorenner                                                                                 |
| **Created**              | 2026-12-25                                                                                   |
| **Supersedes (in part)** | [Proposal 0009](./0009-scale-to-zero.md), amendment of 2026-12-24 — "a failed swap is not tried again while its dataset stays the target" |
| **Tracking issue**       | none yet                                                                                     |

> This is the design of record for retrying a failed dataset swap. Proposal 0009's amendment made a
> failed swap hold until the target moves on or the dataset is deleted. Deleting it rebuilds the
> dataset, which takes hours for a large region, while most failed swaps fail for a reason that has
> nothing to do with the data: no node was free in time. This document retries the same built
> dataset a few times, with a wait in between, and then stops.

## Summary

- **New `spec.swapRetry`**: `limit` (default 3, 0 turns retries off) and `interval` (default 6h,
  at least 1m).
- **A retry re-applies the built dataset.** No rebuild, no new OSRMDataset.
- **A retry starts only while every pod serves the old dataset and is available.** Never from zero
  replicas. A failed retry costs nothing: the old pods keep serving.
- **Bounded.** After `limit` retries the state is today's `SwapFailed`, held until the target
  moves on, the dataset is deleted, or `limit` is raised (rule 10).
- **All state is in `status.datasetSwap`**, next to `failedDataset`: `attempts`,
  `lastFailureTime`, `nextRetryTime`, `retryStartTime`. A restart, a replica change, an
  autoscaler write or a serving edit changes none of them.
- **New `DatasetUpToDate` reason `SwapRetryPending`.** `SwapFailed` now means "gave up", so an alert
  can fire on it alone.
- **No new metric, RBAC verb or event.** `osrm_deployment_swaps_total{result="reverted"}` counts
  each failed attempt once.

## Table of contents

- [Motivation](#motivation)
- [Goals and non-goals](#goals-and-non-goals)
- [API](#api)
- [Rules](#rules)
- [Status and reporting](#status-and-reporting)
- [The reconcile pass](#the-reconcile-pass)
- [Contract](#contract)
- [Compatibility and rollout](#compatibility-and-rollout)
- [Alternatives considered](#alternatives-considered)
- [Impact on earlier proposals and the ADRs](#impact-on-earlier-proposals-and-the-adrs)
- [Open questions and future work](#open-questions-and-future-work)
- [Verification record](#verification-record)

## Motivation

- A swap fails when the new pods do not become available before the Deployment's progress
  deadline. The operator then points the pods back at the served dataset (proposal 0003, the safe
  swap).
- The common cause is capacity: the surge pod finds no node in time (a full node pool, a slow
  autoscaler, a zone out of stock). An hour later the same swap would work.
- Today the only retry of the same dataset is to delete it. That rebuilds it: hours for a large
  region, and a date older than about a week cannot be built again at all (proposal 0005).
- A tracking deployment moves on by itself only at the next newer upstream date, often a week later.

## Goals and non-goals

Goals:

- Retry the same built dataset a bounded number of times, a set time apart, with no rebuild.
- Never lose a serving pod to a retry, and never start pods on a dataset that already failed.
- Keep every decision in status, so a restart resumes the same plan.
- Tell "failed, will retry" from "failed, gave up" in the condition and in metrics.

Non-goals:

- Finding the cause. The pod events still carry it.
- An exponential backoff. The owner asked for a fixed wait; see [Alternatives](#alternatives-considered).
- Retrying a failed build. That is the OSRMDataset's concern (ADR-0004).
- Retrying a first deploy. With nothing served there is nothing to revert to, so a first rollout is
  never given up on (proposal 0003).

## API

```yaml
apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDeployment
spec:
  swapRetry:
    limit: 3        # retries after the first failed attempt; 0 turns retries off
    interval: 6h    # wait after each failed attempt
status:
  datasetSwap:
    failedDataset: monaco-bbbb
    attempts: 2                          # failed attempts of failedDataset so far
    lastFailureTime: "2026-12-25T10:00:00Z"
    nextRetryTime: "2026-12-25T16:00:00Z" # empty when no retry is left, or one is under way
    retryStartTime: null                  # set while a retry's rollout is under way
```

`spec.swapRetry` defaults to `{}`, like `spec.history`, so its fields always carry their defaults.

| Field | Rule | Rejected examples | Accepted examples |
| --- | --- | --- | --- |
| `spec.swapRetry.limit` | integer, 0 to 10; default 3 | `-1`, `11` | `0`, `3` |
| `spec.swapRetry.interval` | a duration, at least `1m`, at most `168h`; default `6h` | `30s`, `0s`, `169h` | `1m`, `90m`, `168h` |

`limit` counts retries, not attempts: `limit: 3` is one attempt and three retries, four attempts in all.

Why `spec.swapRetry` at the top level: it is about the swap, which is neither how pods are served
(`spec.serving`) nor which date is tracked (`spec.upgrade`). It sits beside `spec.history`, the other
swap-policy group. Editing it never rebuilds or swaps by itself.

Why the status lives in `status.datasetSwap`: that object already names the failed dataset
(proposal 0009's amendment), and every field here is about that same failed swap. One object means
one writer clears all of it when the swap ends.

`retryStartTime` is the one field beyond the first sketch of this design. It marks a retry whose rollout is under
way. Without it, a pass that reads a cached Deployment still showing the stalled retry right after
the revert would count that failure a second time (rule 6), and a retry cut short at zero could not
be told from one still running (rule 4).

## Rules

| # | Rule | Where | Pinned by |
| --- | --- | --- | --- |
| 1 | A failed attempt records the dataset, adds 1 to `attempts`, sets `lastFailureTime` to now and clears `retryStartTime`. A failure of a different dataset starts again at 1 | `serving.nextDatasetSwapStatus` | `TestDeploySwapStallRevertsToServedDataset`, `TestDeployFailedRetryCountsTheAttempt`, `TestReconcileRecordsTheRetryPlan`, `TestNextDatasetSwapStatus` |
| 2 | A retry is pending while `1 <= attempts <= limit`. It is due at `lastFailureTime + interval`. `nextRetryTime` is that time, written on every pass; it is empty when no retry is pending | `serving.failurePhase`, `serving.nextRetryTime` | `TestDeployRetryPendingWaitsForTheInterval` |
| 3 | A due retry starts only when the pods serve the old dataset and are available: the serving Deployment's rollout onto the served dataset is complete and `spec.serving.replicas` is above 0. Until then it stays due. The timer does not restart (see below) | `serving.servingSettled` | `TestDeployRetryWaitsForServingPods`, `TestDeployAtZeroRetryWaitsForTheScaleUp`, `TestDecideSwapRetries` |
| 4 | A started retry applies the target again and sets `retryStartTime`. It keeps the target while `replicas` is above 0 and the serving Deployment exists. At 0, or with the Deployment deleted, it is cut short: the served dataset is applied, `retryStartTime` is cleared, `attempts` is unchanged, and the retry is due again once pods serve | `serving.decideFailedSwap` | `TestDeployRetryStartsWhenDue`, `TestDeployRetryCutShortAtZero`, `TestDeployDeletedDeploymentCutsARetryShort` |
| 5 | A retry whose rollout completes ends the failed swap in the same pass: `status.datasetSwap` is cleared and the target is served | `serving.decideFailedSwap` | `TestDeployRetrySucceeds` |
| 6 | A retry whose rollout stalls is a failed attempt (rule 1), but only while `retryStartTime` is set. A stall seen with no retry under way is the failure already counted | `serving.decideFailedSwap` | `TestDeployStaleStallAfterARevertIsNotCountedAgain` |
| 6a | A pass whose Deployment apply went out records `status.datasetSwap` even when a later step of that pass fails (the Service, the autoscaler or the budget, a foreign Service included), so a revert or a retry start is never lost to it | `ServingHandler.Reconcile`, `recordAppliedDatasetSwap` | `TestDeployFailedRetryRecordedWhenTheBudgetApplyFails`, `TestDeployRetryStartRecordedWhenTheBudgetApplyFails`, `TestDeployFirstFailedSwapRecordedWhenTheServiceApplyFails`, `TestDeployFirstFailedSwapRecordedOnAServiceConflict`, `TestDeployRetryStartRecordedWhenTheServiceApplyFails` |
| 6b | If the status patch itself fails, a retry under way whose template is back on the served dataset is that lost failed attempt: it is counted on the next pass, once (rule 1, with no cause to relay), and the target is not applied again. The template is confirmed with an uncached read, so a cache that lags the retry's own apply is not counted. The first failed attempt has no record to check against: if the status patch fails on that pass, the next pass applies the target again, and only its next stall is counted | `serving.decideFailedSwap`, `serving.confirmRetryTemplate` | `TestDeployFailedRetryCountedWhenTheStatusPatchFails`, `TestReconcileConfirmsARetryTemplateUncached` |
| 7 | After the last retry fails (`attempts > limit`) the state is `SwapFailed`, held as today | `serving.failurePhase` | `TestDeployLastRetryFailsGivesUp` |
| 8 | A new target ends it all: an edit of `spec.dataset` or a newer tracked date clears `status.datasetSwap`, as a new target ends a failed swap today | unchanged from 0009 | `TestDeployNewTargetDropsThePendingRetry`, `TestDeployNewerDateDropsThePendingRetry` |
| 9 | A replica change, an autoscaler write, a serving edit or an operator restart changes no field of `status.datasetSwap`, except a scale to zero during a retry under way, which cuts it short (rule 4). Nothing reads `metadata.generation` | status only | `TestDeployReplicaChangeKeepsTheRetryPlan`, `TestDeployRetryPlanSurvivesAnOperatorRestart` |
| 10 | `spec.swapRetry` is read on every pass. A new `interval` moves `nextRetryTime` at once. A lower `limit` can turn a pending retry into `SwapFailed`; a higher one can turn `SwapFailed` back into a pending retry. A retry already rolling out finishes; a lower `limit` applies from its outcome. While it finishes, its message gives the retry number without a total ("retry 2", not "retry 2 of 1") | `serving.failurePhase`, `serving.nextRetryTime`, `retryNumber` | `TestDeployLimitRaisedAfterGivingUpRetries`, `TestDeployIntervalEditMovesTheNextRetry`, `TestDecideSwapRetries`, `TestRetryNumber` |
| 11 | `limit: 0` is today's behaviour: the first failed attempt is `SwapFailed` | `serving.failurePhase` | `TestDeployRetriesOffGivesUpAtOnce` |
| 12 | A failed swap recorded by an older operator has `attempts` 0. It is `SwapFailed`, never retried: its failure time is unknown | `serving.failurePhase` | `TestDeployKeepsASwapFailedThatNamesNoDataset` |
| 13 | The operator wakes when a retry is due: the requeue is `nextRetryTime`, with no poll. Once due, the rollout onto the served dataset or the scale-up it waits for is a watched change. A pass that returns an error has no requeue time: controller-runtime retries it with its error backoff (up to about 17 min), so a due retry can start that much late. It is late, not lost, and a revert is not delayed, since the stall is a watched change | `requeueFor` | `TestDeployRetryPendingWaitsForTheInterval` |

**Why the timer does not restart at zero (rule 3).** The wait is there to give the cluster time to
free capacity. That time has passed. Restarting it would delay the retry by a full interval for no
reason. The retry still starts only once the pods are back on the old dataset and available, so it
cannot cost a serving pod.

**Why "rollout complete" and not "one pod available" (rule 3).** A retry needs the same capacity a
complete rollout needs. While the Deployment is still bringing up old pods (after a scale-up or a
revert), a retry would compete with them for the same nodes, and the reverted rollout is what makes
the old pods the safe fallback.

## Status and reporting

`DatasetUpToDate`, while a failed swap is recorded:

| Status | Reason | Meaning | Message, for example |
| --- | --- | --- | --- |
| False | `SwapRetryPending` (new) | The swap failed; a retry is planned | `Swap to dataset "monaco-bbbb" failed (ProgressDeadlineExceeded: …); serving dataset "monaco-aaaa" instead. Retry 1 of 3 at 2026-12-25T16:00:00Z.` Once due but waiting for pods: `… Retry 1 of 3 is due and starts once every serving pod runs dataset "monaco-aaaa" and is available.` |
| False | `RollingOut` | A retry is rolling out | `Retrying the swap to dataset "monaco-bbbb" (retry 1 of 3)` |
| False | `SwapFailed` | The swap failed and no retry is left (or retries are off) | `Swap to dataset "monaco-bbbb" was given up on after 4 attempts (…); serving dataset "monaco-aaaa" instead. Inspect … raise spec.swapRetry.limit to retry it with no rebuild, delete dataset … or change spec.dataset …` |

- `Ready` does not change: the old pods serve throughout.
- Event: `SwapReverted` (Warning), once per failed attempt, on the pass that reverts. Its message is the
  condition's. No event when a retry starts: events are Warning only.
- Metrics: `osrm_deployment_swaps_total{result="reverted"}` rises once per failed attempt. It is now
  derived from `status.datasetSwap.lastFailureTime` moving forward, so a scale event, a restart or a
  held pass never counts. `osrm_deployment_condition{type="DatasetUpToDate",reason=...}` carries
  `SwapRetryPending` vs `SwapFailed`. No new series: the failed attempts are `increase()` of the reverted
  counter, the state is the condition, and the attempt number is in status. A per-deployment
  attempts gauge would duplicate the counter.
- Alert on gave-up only:
  `osrm_deployment_condition{type="DatasetUpToDate",reason="SwapFailed"} == 1`.

## The reconcile pass

No new step. Step 3 (serving) decides the swap; the new branch is the failed-swap one.

```mermaid
flowchart TB
  A{failed swap recorded for the target?} -->|no| B{rollout toward target stalled?}
  B -->|yes| F[revert to served; attempts = 1]
  B -->|no| T[apply target]
  A -->|yes| C{retry under way?}
  C -->|yes, on target, stalled| G[revert to served; attempts + 1]
  C -->|yes, replicas 0 or no Deployment| H
  C -->|yes, on target| R[keep target: retry rolling out]
  C -->|yes, back on served| G
  C -->|no| D{retry pending and due, pods settled on served?}
  D -->|yes| S[apply target; retryStartTime = now]
  D -->|no| H[keep served; SwapRetryPending or SwapFailed]
```

```mermaid
stateDiagram-v2
  [*] --> RollingOut : built target applied
  RollingOut --> Served : rollout complete
  RollingOut --> SwapRetryPending : stalled, attempts <= limit
  RollingOut --> SwapFailed : stalled, attempts > limit
  SwapRetryPending --> RollingOut : due and pods settled on served (retry)
  SwapRetryPending --> SwapFailed : limit lowered
  SwapFailed --> SwapRetryPending : limit raised
  SwapRetryPending --> [*] : new target, or dataset deleted
  SwapFailed --> [*] : new target, or dataset deleted
```

## Contract

New invariants, numbered after proposal 0009's amendment:

| # | Invariant |
| --- | --- |
| I-R1 | A retry never starts while `spec.serving.replicas` is 0 or the serving Deployment is not complete on the served dataset |
| I-R2 | `attempts` grows only on a pass that reverts a stalled rollout of the failed dataset, or that finds such a revert unrecorded after a failed status patch; nothing else moves it up |
| I-R3 | `reverted` rises exactly when `lastFailureTime` moves forward |
| I-R4 | Everything a retry decision reads is in the CR's spec and status, or in the live serving Deployment |

### Scenario table

Each row is a test in `internal/controller/osrmdeployment_controller_test.go`. "Apply" is the
dataset the serving Deployment's template is applied with.

| Test | Situation | Apply | Ready | DatasetUpToDate | `status.datasetSwap` | Event | Requeue |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `TestDeploySwapStallRevertsToServedDataset` | A served, swap to B stalls, defaults | A | True | False `SwapRetryPending` "Retry 1 of 3 at …" | B, attempts 1, last now, next now+6h | `SwapReverted` | 6h (until due) |
| `TestDeployRetryPendingWaitsForTheInterval` | pending, interval 2m, 1m passed | A | True | False `SwapRetryPending` "Retry 1 of 3 at …" | unchanged | none | 1m (until due) |
| `TestDeployRetryStartsWhenDue` | pending and due, pods settled on A | B | True | False `RollingOut` "retry 1 of 3" | retryStartTime now, next empty | none | watch |
| `TestDeployRetryWaitsForServingPods` | due, A's pods not available | A | False `Unavailable` | False `SwapRetryPending` "… is due and starts once …" | unchanged | none | watch |
| `TestDeployAtZeroRetryWaitsForTheScaleUp` | due at `replicas: 0`, then scaled to 1, pods up | A at 0, then A at 1, then B | `ScaledToZero`, then True | `SwapRetryPending`, then `RollingOut` | unchanged until the retry starts | none | watch |
| `TestDeployRetryCutShortAtZero` | retry rolling out, scaled to 0 | A at 0 | `ScaledToZero` | False `SwapRetryPending` (due) | retryStartTime cleared, attempts unchanged | none | watch |
| `TestDeployFailedRetryCountsTheAttempt` | retry under way, its rollout stalls | A | True | False `SwapRetryPending` "Retry 2 of 3 at …" | attempts 2, last now, retryStartTime cleared | `SwapReverted` | until due |
| `TestDeployStaleStallAfterARevertIsNotCountedAgain` | attempts 1, no retry under way, live Deployment still shows B stalled | A | True | False `SwapRetryPending` | unchanged | none | until due |
| `TestDeployLastRetryFailsGivesUp` | limit 1, attempts 1, retry under way stalls; a day later | A | True | False `SwapFailed` "after 2 attempts" | attempts 2, next empty | `SwapReverted` | 5m poll |
| `TestDeployRetrySucceeds` | retry under way, rollout complete | B | True | True `UpToDate` | cleared | none | watch |
| `TestDeployReplicaChangeKeepsTheRetryPlan` | pending, count 1 → 2, and an autoscaler write | A | True | False `SwapRetryPending` | unchanged | none | until due |
| `TestDeployRetryPlanSurvivesAnOperatorRestart` | pending; a new reconciler reads only stored objects, before and after due | A, then B | True | `SwapRetryPending`, then `RollingOut` | unchanged, then retryStartTime set | none | until due |
| `TestDeployNewTargetDropsThePendingRetry` | pending, `spec.dataset` edited to C (built) | C | True | False `RollingOut` | cleared | none | watch |
| `TestDeployNewerDateDropsThePendingRetry` | tracking, pending, a newer date is found | A (C builds) | True | False `BuildingDataset` | cleared | none | build watch |
| `TestDeployRetriesOffGivesUpAtOnce` | `limit: 0`, swap to B stalls | A | True | False `SwapFailed` | B, attempts 1, next empty | `SwapReverted` | 5m poll |
| `TestDeployLimitRaisedAfterGivingUpRetries` | `SwapFailed` with attempts 1 at limit 0, limit raised to 1, interval passed | B | True | False `RollingOut` | retryStartTime set | none | watch |
| `TestDeployIntervalEditMovesTheNextRetry` | pending, interval 6h → 1m | A, then B when due | True | `SwapRetryPending` | next = last + 1m | none | until due |
| `TestDeployFailedRetryRecordedWhenTheBudgetApplyFails` | retry under way stalls; the pass reverts it, then the budget apply fails | A | | (pass errors) | attempts 2, last now | `SwapReverted` | backoff |
| `TestDeployRetryStartRecordedWhenTheBudgetApplyFails` | due; the budget apply fails on every pass | B, kept on later passes | | (passes error) | retryStartTime set | none | backoff |
| `TestDeployFirstFailedSwapRecordedWhenTheServiceApplyFails` | swap to B stalls; the pass reverts it, then the Service apply fails, on every pass | A, kept on later passes | | (passes error) | B, attempts 1, last now | `SwapReverted` once | backoff |
| `TestDeployFirstFailedSwapRecordedOnAServiceConflict` | swap to B stalls with a foreign Service in place | A, kept on later passes | False `ServiceConflict` | | B, attempts 1, last now | `SwapReverted` once | 5m poll |
| `TestDeployRetryStartRecordedWhenTheServiceApplyFails` | due; the Service apply fails on every pass | B, kept on later passes | | (passes error) | retryStartTime set | none | backoff |
| `TestDeployFailedRetryCountedWhenTheStatusPatchFails` | retry under way stalls; the pass reverts it, then its status patch fails; next pass | A | True | False `SwapRetryPending` | first pass: unchanged; next: attempts 2, last = that pass | `SwapReverted` on the next pass | until due |
| `TestDeployDeletedDeploymentCutsARetryShort` | retry under way, serving Deployment deleted | A (recreated) | | False `SwapRetryPending` (due) | retryStartTime cleared, attempts unchanged | none | watch |
| `TestDeployKeepsASwapFailedThatNamesNoDataset` | `SwapFailed` from an older operator, no `datasetSwap` | A | True | False `SwapFailed` | B, attempts 0, next empty | none | 5m poll |

Serving rows (`internal/serving/swap_retry_test.go`): `TestDecideSwapRetries` (each branch of the rule
order, with the count each leaves), `TestNextDatasetSwapStatus` (the record, as a pure function),
`TestReconcileRecordsTheRetryPlan` (the record and `RetryAfter` each pass leaves) and
`TestReconcileConfirmsARetryTemplateUncached` (a lagging cache, a lost revert, a deleted Deployment).

Metrics rows (`internal/metrics/deployment_test.go`): `reverted` rises when `lastFailureTime` moves
forward ("each failed attempt of a retried swap counts once"); not on a held pass, a scale to zero, a
retry cut short, or a record named after an upgrade.

Envtest rows (`osrmdeployment_api_test.go`): `spec.swapRetry` defaults to limit 3, interval 6h;
`limit` -1 and 11 rejected, 0 and 10 accepted; `interval` `30s`, `0s` and `169h` rejected, `1m`,
`90m` and `168h` accepted.

## Compatibility and rollout

- **Defaults turn retries on.** An existing OSRMDeployment gets `limit: 3`, `interval: 6h` on its
  next write (and is read with those values meanwhile). A swap that fails after the upgrade is
  retried. Set `limit: 0` to keep today's behaviour.
- **A failed swap recorded before the upgrade** is never retried (rule 12). `status.datasetSwap`
  is not in a release yet (v0.3.1 is the latest, checked 2026-12-25), so such a record only comes
  from an operator that wrote no `datasetSwap` at all: a `SwapFailed` reason with no dataset.
- **Alerts.** An alert on `reason="SwapFailed"` now fires only once the retries are used up: at
  the earliest `limit × (interval + progress deadline)` after the first failure (about 20 hours
  with the defaults), later if a retry waits for the pods to settle. Alert on `SwapRetryPending`
  too to hear of the first failure.
- No new RBAC: the retry is the same server-side apply as any swap.

## Alternatives considered

| Alternative | Why not |
| --- | --- |
| Exponential backoff | The owner asked for a fixed wait. Three attempts a fixed 6 h apart already span most of a day |
| Retry on any scale-up or edit | That was the bug proposal 0009's amendment fixed: a scale-up from zero started every pod on a failed dataset |
| Retry when one pod is available | A retry needs the capacity a complete rollout needs; competing with old pods still starting can leave fewer serving pods for the length of a deadline |
| Restart the timer when the retry was blocked at zero | Delays the retry by a full interval for nothing; the pods-settled gate already makes it safe |
| Store only `nextRetryTime` and treat it as the plan | An `interval` edit could not move it, and a raised `limit` after giving up would have no time to start from |
| Tell a running retry by reading the Deployment uncached | It also works, but costs a read every pass and still cannot tell a retry cut short at zero from a fresh failure; one status field answers both |
| A per-deployment attempts gauge | Duplicates `increase(osrm_deployment_swaps_total{result="reverted"})` and status |

## Impact on earlier proposals and the ADRs

| Document | Change |
| --- | --- |
| Proposal 0009 (amendment of 2026-12-24) | "Not tried again while it stays the target" holds only once the retries are used up. The tests behind its scenario rows that pin `SwapFailed` on the first failure now set `limit: 0`; the rows read with that setting. A note points here |
| Proposal 0007 | Rule 6: `reverted` counts each failed attempt, derived from `lastFailureTime` |
| ADR-0001 | Amendment: `recordDatasetSwap` replaces `recordFailedSwapDataset` as the single writer of the whole `status.datasetSwap`; `setDatasetUpToDate` stays the single writer of `DatasetUpToDate`; the retry wake is a third time-based requeue, derived from status |

## Open questions and future work

- A retry gives no reason it may now succeed. A cluster-side signal (a node added) could make it
  due early. Not needed for the capacity case: the interval covers it.
- Whether `spec.swapRetry` should move under a future `spec.swap` group with other swap knobs.

## Verification record

Kind (single node), `europe/monaco`, `spec.swapRetry` limit 2, interval 2m (4m for d and e), 2026-12-25.
Dev build only: `startupProbeFailureThreshold` 30 (a constant then; now `spec.serving.probes.startup.failureThreshold`) and `servingProgressDeadlineMarginSeconds` 30, a
90 s progress deadline; both reverted. A swap is stalled by tainting the node; the compile Job and the
manager tolerate the taint. Every `/route` call below answered `Ok`; the serving pod stayed on the
served dataset through every failed attempt.

| Case | What happened (UTC) | Result |
| --- | --- | --- |
| a. Retry succeeds | 17:04:47 first attempt fails, `Retry 1 of 2 at 17:06:47`; 17:04:56 taint removed; 17:06:47 retry starts (`RollingOut` "retry 1 of 2"); 17:06:56 `UpToDate` | `datasetSwap` empty; 2 Jobs before and after: no rebuild |
| b. Every attempt fails | failures at 17:08:52, 17:12:23, 17:15:54; each retry started exactly at `nextRetryTime` | `attempts` 1, 2, 3; then `SwapFailed` "given up on after 3 attempts", no `nextRetryTime`; three `SwapReverted` events, one per attempt. A retry's rollout got a fresh deadline: it failed 91 s after it started |
| c. Scale to 0 in the wait | 17:17:52 fails (`at 17:19:52`); scaled to 0; 17:20:14 at 0: template on the served dataset, "Retry 1 of 2 is due and starts once every serving pod runs dataset … and is available"; 17:20:24 taint removed, scaled to 1 | the pod started on the served dataset; 17:20:31 the retry started, 17:20:41 `UpToDate` |
| d. New target in the wait | 17:22:38 E fails; 17:23:26 `sourceDate` moved to F | 17:23:31 `datasetSwap` empty, `BuildingDataset`; 17:25:10 F fails at `attempts` 1 |
| e. Replica change and restarts in the wait | 17:22:53 scaled to 2; 17:23:15 after a manager restart; 17:25:36 another restart while F waits for 17:29:10 | `attempts`, `lastFailureTime` and `nextRetryTime` unchanged by each; F's retry started at 17:29:10, not before |
| f. Retries off | `limit: 0` and a new target; 17:30:58 fails | `SwapFailed` "given up on", no `nextRetryTime`; unchanged a minute later |
| Metrics | scraped after f; the counter started at the 17:25:36 restart | `swaps_total{result="reverted"}` 1 (F's retry was dropped by the new target, f failed once), `completed` 0, `condition{reason="SwapFailed"}` 1 |
| RBAC | manager log, whole run | no `forbidden` |
| CEL `duration()` on the serialized `metav1.Duration` | envtest admission rows | `6h` default stored and accepted; `30s`, `0s`, `169h` rejected; `1m`, `90m`, `168h` accepted |
