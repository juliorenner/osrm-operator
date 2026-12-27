# Upgrade a dataset

An upgrade moves a deployment to new data: a newer map date, another OSRM version, another
algorithm, or other compile pod settings. The pods keep serving during the whole upgrade.

## Start an upgrade

Edit one of these fields:

| Field | Example |
| --- | --- |
| `spec.dataset.sourceDate` | a newer Geofabrik date |
| `spec.dataset.backendVersion` | `v6.0.0` to a newer tag |
| `spec.dataset.algorithm` | `ch` to `mld` |
| `spec.dataset.job` | more memory for the compile pod |

```bash
kubectl patch osrmdeployment monaco --type merge \
  -p '{"spec":{"dataset":{"sourceDate":"<YYMMDD>"}}}'
```

Replace `<YYMMDD>` with a newer date that Geofabrik publishes for the region. Daily extracts stay
about a week, first-of-month extracts a few months. A date with no extract fails the build with
`SourceNotFound`, and the old dataset keeps serving.

A deployment that follows upstream starts the same upgrade on its own when its schedule finds a
newer date. On a deployment with no `sourceDate`, a `backendVersion` edit also runs an upstream
check at once, so the new build can also take a newer date. See [Schedule upgrades](scheduled-upgrades.md).

## What happens

| Phase | `DatasetUpToDate` | What you see |
| --- | --- | --- |
| 1. Build | `False BuildingDataset` | A new `OSRMDataset` builds. The old pods serve. `READY` stays `True`. |
| 2. Roll out | `False RollingOut` | The Deployment starts one new pod on the new snapshot, waits until it is ready, then replaces one old pod. It repeats until every pod is new. |
| 3. Done | `True UpToDate` | `status.served` names the new dataset. `SERVING` shows the new date. |
| 4. Clean up | `True UpToDate` | The previous dataset is kept for rollback, up to `spec.history.limit` (1 by default; 0 keeps none). Older ones are deleted. |

```bash
kubectl get osrmdeployment monaco -w    # SWAPREASON and SERVING change as it goes
kubectl get osrmdataset                 # the new build appears next to the served one
```

## While a build runs

- Another dataset edit during a build starts a build for the new spec. The unfinished build that is
  no longer needed is deleted, which cancels it.
- A build that fails for good blocks the swap. The old dataset keeps serving.
  `DatasetUpToDate` reads `False TargetDatasetFailed`, and the message names the build's reason. Fix
  the cause in the spec (for example more memory), and a new build starts. See
  [Troubleshooting](../operations/troubleshooting.md#a-build-failed).

## If the new pods do not start

If the rollout makes no progress for the Deployment's progress deadline (20 minutes by default, in
practice per new pod), the operator
points the pods back at the old dataset. It plans a retry while `spec.swapRetry.limit` allows one. See
[Recover from a failed swap](failed-swaps.md).

## How long it takes

| Part | Depends on |
| --- | --- |
| Build | The region size. A small region compiles in seconds; a continent can take hours. The compile Job stops after 24 hours. |
| Roll out | The pod count. Each new pod restores its own disk and loads the data before the next pod starts. |

On some clouds, restores from one snapshot are rate-limited. A rollout of many pods can wait on that
limit. See [Storage limits](../concepts/storage.md#limits-to-know).
