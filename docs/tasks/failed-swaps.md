# Recover from a failed swap

A swap fails when the rollout makes no progress for the serving Deployment's progress deadline:
20 minutes by default, derived from `spec.serving.probes.startup` (45 minutes in `v0.4.0`). In practice that is per new pod, not a limit on the whole swap. Then the operator:

1. points the pods back at the dataset they served before (the **revert**),
2. records the failure in `status.datasetSwap`,
3. retries the same built dataset later, with no rebuild.

Serving never stops: with `maxUnavailable: 0`, the old pods keep serving until new ones are ready.

The design is in [proposal 0010](../proposals/0010-swap-retry.md).

## Retry settings

```yaml
spec:
  swapRetry:
    limit: 3      # retries after the first attempt; 0 turns retries off (default 3, at most 10)
    interval: 6h  # wait after each failed attempt (default 6h, from 1m to 168h)
```

With the defaults, a swap gets four attempts in all: the first one and three retries. Each retry is
due six hours after the previous attempt failed.

## What you see

| State | `DatasetUpToDate` reason | Message, for example |
| --- | --- | --- |
| Waiting for a retry | `SwapRetryPending` | `… Retry 2 of 3 at 2026-12-25T18:00:00Z.` |
| A retry rolls out | `RollingOut` | `Retrying the swap to dataset "…" (retry 2 of 3)` |
| No retry left | `SwapFailed` | `… given up on after 4 attempts (…)` |

`status.datasetSwap` holds the state:

| Field | Meaning |
| --- | --- |
| `failedDataset` | The dataset whose swap failed. |
| `attempts` | Failed attempts so far: 1 after the first failure, one more per failed retry. |
| `lastFailureTime` | When the last attempt failed. |
| `nextRetryTime` | When the next retry is due: `lastFailureTime` plus `interval`. Empty when no retry is left or one is running. |
| `retryStartTime` | When the running retry started. |

Each failed attempt also records a `SwapReverted` warning event and adds one to
`osrm_deployment_swaps_total{result="reverted"}`.

## Rules

- **A retry starts only while every pod serves the old dataset and is available.** At zero replicas a
  due retry waits for the scale-up, then starts. The timer does not restart. Scaling to zero while a
  retry rolls out cuts it short: the pod template goes back to the served dataset, and the attempt is not
  counted.
- **Only a `spec.swapRetry` edit can make a retry due sooner:** raising `limit` or shortening
  `interval`. Nothing else retries early or resets the count: not a replica change, an autoscaler,
  a serving edit, or an operator restart.
- **A new target drops the retries:** a `spec.dataset` edit, or a newer date on a tracking
  deployment. If that one fails, its count starts again at 1.
- **A failed swap is held** while its dataset stays the target: `status.datasetSwap` keeps it. Once no
  retry is left, `DatasetUpToDate` reads `SwapFailed` (or a missing prerequisite's own reason
  meanwhile), whatever the replica count.

## What you can do

| To | Do this |
| --- | --- |
| Turn retries off | Set `spec.swapRetry.limit: 0`. The first failure is final (`SwapFailed`). |
| Retry, with no rebuild | Fix the cause. Then raise `spec.swapRetry.limit` to at least `status.datasetSwap.attempts`. The retry is due `interval` after the last failure (6 hours by default). To retry now, also set `interval` below the time since `status.datasetSwap.lastFailureTime`. |
| Retry with a rebuild | Fix the cause. Then delete the failed `OSRMDataset` while pods are running. It is built again and swapped to. Do not do this at zero replicas: there, the rebuilt dataset would start every pod, with nothing to fall back to. |
| Retry sooner | Shorten `spec.swapRetry.interval`. The next retry is due `interval` after the last failure, so at once if that time has passed. |
| Go to other data | Change `spec.dataset`, or wait for a newer date on a tracking deployment. |

## Find the cause

The revert keeps the cluster healthy but hides the broken pods. Look at:

- the message of `DatasetUpToDate`: it relays the Deployment's own reason, for example
  `ProgressDeadlineExceeded`,
- the `SwapReverted` events: `kubectl describe osrmdeployment <name>`,
- the serving pods while a retry runs, old and new: `kubectl get pods -l osrm.juliorenner/deployment=<name>`.
  The new ones are the youngest.

Common causes: not enough memory for the new data, no node with room for the surge pod, a disk
restore that does not finish in time. See [Troubleshooting](../operations/troubleshooting.md).

## What to alert on

| Alert | Expression |
| --- | --- |
| A swap with no retry left | `osrm_deployment_condition{type="DatasetUpToDate",reason="SwapFailed"} == 1` |
| Each failed attempt (graph, not page) | `increase(osrm_deployment_swaps_total{result="reverted"}[1d])` |

`SwapFailed` comes late. Each failed attempt takes at least the progress deadline (20 minutes by
default), so with the defaults it comes at least about 19 hours after the first failure
(3 × (6 h + at least 20 min); about 20 hours in `v0.4.0`), longer if a
retry waits for the pods. `SwapRetryPending` heals on
its own, so it is usually not worth a page, but alert on it if you need to know sooner.
