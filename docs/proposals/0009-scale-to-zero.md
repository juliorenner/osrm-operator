# Proposal 0009 — Scale an OSRMDeployment to zero and keep its dataset

|                          |                                                                                              |
| ------------------------ | -------------------------------------------------------------------------------------------- |
| **Status**               | Adopted                                                                                      |
| **Authors**              | @juliorenner                                                                                 |
| **Created**              | 2026-12-24                                                                                   |
| **Supersedes (in part)** | [Proposal 0006](./0006-production-config-surface.md) — the `replicas` minimum of 1 and the budget floor rules at a floor of 0 |
| **Tracking issue**       | none yet                                                                                     |

> This is the design of record for `spec.serving.replicas: 0`. Proposal 0006 set the minimum to 1,
> so the only way to stop the serving pods was to delete the OSRMDeployment, and with it the
> datasets it owns. This document lets the count be 0: the pods go, the data stays.

## Summary

- **`spec.serving.replicas` accepts 0**, in the spec and through the `scale` subresource.
- **0 is a value the normal pass reads.** There is no special step. The serving Deployment is
  applied at 0 replicas on the served dataset, which is kept with its snapshot and history.
  Garbage collection runs at zero too: it keeps the served dataset and the one the template is
  on, and deletes a target the spec moved off (rule 7).
- **Builds go on at zero.** A build already running finishes. A spec edit at zero builds its
  dataset at once. A new OSRMDeployment created at 0 builds its first dataset and waits.
- **A built target goes into the pod template at zero.** The Deployment stays at 0, so the
  scale-up starts its pods on the newest built dataset. Nothing is recorded as served on zero pods.
- **No scheduled upstream check at zero.** A slot that came due at zero is checked on the first
  pass above zero.
- **Ready is True** with the new reason `ScaledToZero`, reported as soon as the Deployment is at 0.
- **No new RBAC verb, event or finalizer.** The first design added no field either; the amendment
  below adds one status object, `status.datasetSwap`, which names the failed dataset.

## Motivation

- The OSRMDataset and its VolumeSnapshot are owned by the OSRMDeployment. Deleting the
  OSRMDeployment deletes them.
- A large region takes hours to build. A date older than about a week can no longer be built at
  all (proposal 0005).
- `kubectl scale --replicas=0` is the usual way to stop a workload. Before this proposal it was
  rejected.

So stopping a region for a while (a cost cut, a maintenance window, a region nobody calls at
night) cost a full rebuild to start it again.

Non-goals: scale to zero on traffic (`HPAScaleToZero`, KEDA; `autoscaling.minReplicas` keeps its
minimum of 1), and deleting the Service or the autoscaler at zero.

## API

No new field. One bound changes.

```bash
kubectl scale osrmdeployment monaco --replicas=0
kubectl scale osrmdeployment monaco --replicas=2
```

| Field | Rule | Rejected examples | Accepted examples |
| --- | --- | --- | --- |
| `spec.serving.replicas` | minimum **0** (was 1); default 1 | `-1` | `0`, `1`, `6` |
| `spec.serving.autoscaling.minReplicas` | minimum 1, unchanged | `0` | `2` |
| `replicas` with `autoscaling` | `replicas <= maxReplicas`, unchanged; 0 passes | `replicas: 10`, `maxReplicas: 4` | `replicas: 0` with `minReplicas: 2` |
| budget `minAvailable` vs the floor F | applies only when F > 0. F = `autoscaling.minReplicas` when set, else `replicas` | `minAvailable: 2` at F=2 | any `minAvailable` at `replicas: 0` with no `autoscaling` |
| budget `maxUnavailable` | must not resolve to 0 pods, unchanged, at any count | `maxUnavailable: 0` at `replicas: 0` | `maxUnavailable: 1` |

A budget accepted at 0 is checked again when the count rises: `minAvailable: 1` at `replicas: 0`
accepts a scale to 2 and rejects a scale to 1.

## Rules

Each rule sits in the function that already owns its concern. "Pinned by" names the tests.

| # | Rule | Where | Pinned by |
| --- | --- | --- | --- |
| 1 | A Deployment at 0 desired replicas proves no template: its rollout is never complete. So nothing is written to `status.served` on zero pods, and GC never reads the target as served | `serving.RolloutComplete` | `TestRolloutComplete`, `TestDeployScaleUpAfterAFirstRolloutCutShortAtZero`, `TestDeployCreatedAtZeroBuildsThenWaits` |
| 2 | A built target is applied as on any swap, at 0 replicas: the template moves to it at zero, and a swap under way keeps it. No zero clause: the swap decision reads no replica count | none, the normal swap | `TestDeployAtZeroMidSwapKeepsTheTarget` |
| 3 | On a scale-up the pods start on the newest built dataset. The old served dataset stays in `status.served` and is kept until that rollout completes; then the history limit applies to it | `serving.RolloutComplete`, `recordServed`, GC | `TestDeployBuildFinishedAtZeroMovesTheTemplate` |
| 4 | Ready is True `ScaledToZero` once the serving Deployment was applied at 0, at once, while pods may still stop | `classifyReady` | `TestDeployAtZeroKeepsTheServedDataset` |
| 5 | A due upstream check waits at zero, its slot kept armed. The first pass above zero runs it. The first-date lookup of a new unpinned deployment is not a check and still runs | `upgrade` `dueCheckDeferred` | `TestReconcileNoCheckAtZero`, `TestReconcileSlotMissedAtZeroIsCheckedOnTheScaleUp`, `TestDeployAtZeroAScheduledCheckWaitsForTheScaleUp` |
| 6 | Builds go on at zero: a running build finishes, a spec edit (date, engine, algorithm) builds at once, a new CR builds its first dataset | the normal step 2 | `TestDeployAtZeroAnEditBuildsItsDataset`, `TestDeployAtZeroAnEngineEditBuildsWithoutACheck`, `TestDeployCreatedAtZeroBuildsThenWaits` |
| 7 | GC never selects the target, `status.served` or the dataset applied this pass (the template's). A Deployment applied at 0 releases the other built datasets: no pod exists or will start. So at zero at most three are kept beside the history: the served one, the template's, and a target still building | `dataset.SupersededDatasets`, `serving.OtherDatasetsUnused` | `TestSupersededDatasets`, `TestCollectGarbageKeepsTheDatasetsInUse`, `TestOtherDatasetsUnused`, `TestDeployAtZeroRepeatedEditsDoNotLeakDatasets`, `TestDeployCreatedAtZeroEditsMoveTheTemplate` |
| 8 | The Service, the autoscaler and the budget are applied as on any pass. The HPA stops by itself at a target of 0 | the normal step 3 | `TestDeployAtZeroAppliesAutoscalerAndBudget` |
| 9 | A recorded `SwapFailed` belongs to the dataset that failed, named in `status.datasetSwap.failedDataset` (amended, see [Amendment](#amendment-2026-12-24-a-failed-swap-belongs-to-its-dataset)). Neither the scale to zero nor the scale-up is a retry: the template stays on the served dataset at zero, and the scale-up starts the pods on it. This assumes the served dataset still exists and the serving Deployment is the operator's: with the served dataset gone or not built, the pass applies the target as on a first deploy, and a foreign Deployment reads `DeploymentConflict` as on any pass. An edit that moves the target to another dataset ends the verdict: a new one builds, and a built one goes into the template at zero like any built target | `serving.PersistedSwapFailure` | `TestDecideSwap`, `TestDeployAtZeroKeepsAFailedSwap`, `TestDeployAtZeroAnEditPastAFailedSwapProceeds`, `TestDeployAtZeroAnEditToABuiltDatasetMovesTheTemplate` |

## Status and reporting

| Condition | At zero |
| --- | --- |
| `Ready` | True `ScaledToZero` once the Deployment is applied at 0. The message names the dataset in the template, the one the scale-up starts on, and says the pods are "stopped or stopping". Conflicts still read False, as above zero |
| `DatasetUpToDate` | A `SwapFailed` verdict stays while its dataset is the target (rule 9), through the scale-up too. Otherwise True `UpToDate` as soon as the template is on the built target, "Target dataset … is in the pod template and serves once spec.serving.replicas is above 0": at zero nothing rolls out, and the Deployment matches the spec, as for Ready. While the target builds it reads `BuildingDataset` as usual. On the scale-up pass it reads `RollingOut` until that rollout completes. Since it does not read `RollingOut` at zero, `UpgradeInFlight` does not hold a due check on the scale-up pass: the check runs at once, as a missed slot does, while the pods start on the template's dataset. If the check finds a newer date, that dataset builds as on any pass (`BuildingDataset`) and swaps in once built |
| `UpstreamTracking` | Computed as on any pass; only the check itself waits |

- No Warning event: zero is asked for, not a failure.
- Printer columns: `READY=True`, `REASON=ScaledToZero`, `REPLICAS=0`. `SERVING` shows the date of
  `status.served`, the last dataset pods ran. Once the dataset of an edit at zero is built, the
  template is on it: `SOURCEDATE` shows its date, `DATASETUPTODATE=True UpToDate`, and the `DatasetUpToDate`
  and Ready messages name it.
- Metrics (proposal 0007) carry the reason:
  `osrm_deployment_condition{type="Ready",status="True",reason="ScaledToZero"}`.

## Scenario table

Each row is a test in `internal/controller/osrmdeployment_controller_test.go`.

| Test | Situation | Result |
| --- | --- | --- |
| `TestDeployAtZeroKeepsTheServedDataset` | Serving A, scaled to 0 | Deployment at 0 on A; Ready `ScaledToZero` at once; datasets, history and `status.served` unchanged; `DatasetUpToDate` stays True, its message now "… serves once … above 0"; no event |
| `TestDeployAtZeroMidSwapKeepsTheTarget` | Swap A→B rolling out, scaled to 0 | template stays on B at 0; A still in `status.served`; both kept; `DatasetUpToDate` True `UpToDate`, "… is in the pod template …" |
| `TestDeployAtZeroAnEditBuildsItsDataset` | Serving A at 0, spec names B | B created and building; template on A at 0 |
| `TestDeployCreatedAtZeroBuildsThenWaits` | New CR at 0 | builds; once built, Deployment at 0 on it, nothing served; scaled to 1, served once the pod is up |
| `TestDeployScaleUpAfterAFirstRolloutCutShortAtZero` | First rollout cut short at 0, scaled to 1 | not served before a pod runs it; Ready `Deploying` |
| `TestDeployScaleUpFromZeroServesTheKeptDataset` | Serving A at 0, scaled to 1 | Deployment at 1 on A; no new dataset |
| `TestDeployAtZeroAScheduledCheckWaitsForTheScaleUp` | Tracking, check due, at 0, then scaled to 1 | no call at 0, slot kept; one check on the scale-up |
| `TestDeployAtZeroAnEngineEditBuildsWithoutACheck` | Unpinned, engine edited at 0 | the known date is built on the new engine; no upstream call |
| `TestDeployAtZeroDeploymentConflict` | Foreign Deployment under the serving name, at 0 | untouched; Ready False `DeploymentConflict`; warning; poll |
| `TestDeployAtZeroAppliesAutoscalerAndBudget` | Autoscaling and budget declared, at 0 | HPA and PDB applied; Deployment at 0 |
| `TestDeployBuildFinishedAtZeroMovesTheTemplate` | B building, scaled to 0, B finishes, scaled to 2 | template on B at 0, `DatasetUpToDate` True, A still served and kept; at 2 the pods start on B and it reads `RollingOut`; once that rollout completes B is served and A is the history entry |
| `TestDeployAtZeroRepeatedEditsDoNotLeakDatasets` | Serving A at 0, B built (template on B), spec edited again to C | B kept while C builds; once C is built the template moves to C and B is deleted; A kept and served; two datasets left |
| `TestDeployCreatedAtZeroEditsMoveTheTemplate` | Created at 0, A built (template on A, nothing served), then edited to B | A kept while B builds; once B is built the template moves to B and A, never served, is deleted; one dataset left |
| `TestDeployAtZeroKeepsAFailedSwap` | Swap A→B stalls and is given up on (`SwapFailed`), scaled to 0, then to 1 | at 0: template on A, `SwapFailed` kept, Ready `ScaledToZero`, both kept; at 1: the pod starts on A, `SwapFailed` for B kept; Ready once the pod is up |
| `TestDeploySwapFailedSurvivesAnOperatorRestart` | B given up on; a restarted operator reads only the stored objects; the count changes | template on A, `SwapFailed` for B kept |
| `TestDeployAtZeroAnEditPastAFailedSwapProceeds` | `SwapFailed` for B at 0, spec edited to C | C builds (`BuildingDataset`); once built the template moves to C at 0, True `UpToDate` |
| `TestDeployAtZeroAnEditToABuiltDatasetMovesTheTemplate` | `SwapFailed` for B at 0, spec edited to an already-built Z, then scaled to 2 | at 0: no build, template on Z, True `UpToDate` naming Z, `status.datasetSwap.failedDataset` empty; at 2: pods start on Z, `RollingOut` |
| `TestDeployAtZeroAfterTheServedDatasetWasDeleted` | A deleted by hand, at 0 | as above zero: A is rebuilt, and the Deployment keeps its count until it is built |

Envtest rows (`osrmdeployment_api_test.go`): `replicas: 0` accepted and `-1` rejected; `replicas: 0`
with `autoscaling` accepted and `minReplicas: 0` rejected; any `minAvailable` accepted at 0 and
`maxUnavailable: 0` rejected at 0; under `minAvailable: 1`, a scale write to 0, then to 1 rejected,
then to 2 accepted and read back.

## Compatibility and rollout

- Widening a minimum accepts more objects; no stored object becomes invalid.
- No conversion, no RBAC change, no new field.
- An operator downgrade with a CR stored at 0: the old CRD rejects any write that keeps 0, and the
  old controller reads a Deployment at 0 as a complete rollout. Scale up before a downgrade.
- Verified on Kubernetes 1.37 (Kind) only.

## Alternatives considered

| Option | Why not |
| --- | --- |
| A dedicated step 0 that applies the Deployment at 0 and skips every other step | More code (a second handler entry point, an outcome type, a Ready classifier, a status fallback) and an amendment to ADR-0013's one-pass rule. Skipping steps also changes what the next pass reads back: conditions left stale at zero, and a newer date built on the scale-up |
| `Ready=False` with reason `ScaledToZero` | A region at zero would fire every alert on `Ready=False`. A Kubernetes Deployment at 0 is `Available=True` |
| No builds at zero | An edit made at zero would wait for the scale-up, then a whole build before the new data serves |
| Served dataset first on scale-up: hold the swap at zero, bring the served dataset up, then swap once one of its pods is available | The newest dataset built successfully, so the template should point to it and the scale-up start there. A hold released on `ProgressDeadlineExceeded` is also not bounded: on Kind, with no pod able to start after a scale-up, `Progressing` stayed `NewReplicaSetAvailable` for 17 minutes |
| Write the Deployment's `scale` subresource instead of applying it at 0 | A second write path next to server-side apply (ADR-0011), and a new RBAC verb |
| Delete the serving Deployment at zero | A delete for a reversible state; the apply already gives 0 pods |
| A `spec.serving.suspended` field | A second way to say "0 pods", and `kubectl scale` would not use it |

## Impact on earlier proposals and the ADRs

| Document | Change |
| --- | --- |
| Proposal 0006 | Amendment: `replicas` minimum 0; the `minAvailable` floor rules apply only when the floor is above 0 |
| ADR-0001 | Amendment: an OSRMDeployment's `Ready` means "the serving state matches the spec", True at 0 with `ScaledToZero` |
| ADR-0011, ADR-0013, ADR-0009 | None. The pass is the same pass; the Deployment is applied under the same field manager; nothing new is deleted outside GC |

## Decisions for review

Each row is a choice and the option it was weighed against.

| # | Decision | Chosen | Alternative |
| --- | --- | --- | --- |
| 1 | Zero in the reconcile pass | A value the existing steps read, each guard in the function that owns it | A dedicated step 0 (see Alternatives) |
| 2 | User edits at zero | Build at once; served after the scale-up | Wait for the scale-up |
| 3 | A new CR created at 0 | Builds its first dataset, then waits at 0 | Build nothing until the count rises |
| 4 | Upstream checks at zero | Scheduled and engine-bump checks wait; the missed slot is checked on the first pass above zero. The first-date lookup of a new unpinned CR still runs | Check on schedule at zero, building dates nobody serves |
| 5 | `Ready` at zero | True `ScaledToZero`, like a Kubernetes Deployment at 0 | False, which fires alerts |
| 6 | When Ready says `ScaledToZero` | At once, while pods may still stop (early by one pod's shutdown, about 10 s) | Wait for terminating pods through the Deployment's beta `terminatingReplicas` field: one more state |
| 7 | A built target at zero | `DatasetUpToDate` True `UpToDate`, message "is in the pod template and serves once … above 0": nothing rolls out at zero, and the Deployment matches the spec | False `RollingOut`, which says a rollout is under way when none is |
| 8 | Datasets kept at zero | The served one, the template's and a target still building; a built target the template moved off is deleted at zero. The old served one goes to history once the scale-up rollout completes | Delete the old served one at zero once the template has moved: no fallback if the newest does not start |
| 9 | Budget floor rules at a floor of 0 | Skipped; checked again when the count rises | Keep rejecting, which forces dropping the budget first |
| 10 | Which dataset the scale-up starts on | The newest built dataset, already in the template at zero. A bad one means no pods until the spec is changed back: the scale-up is no template change, so the stall revert does not apply to it | Served dataset first, then the swap (see Alternatives) |
| 11 | A served dataset deleted by hand at zero | As above zero: rebuilt under its name; the Deployment keeps its count until then | A fallback that builds the template from `status.served` |
| 12 | A failed swap scaled to zero | The verdict holds at zero and through the scale-up: the pods start on the served dataset (amended; first chosen: the scale-up retries the swap, which left the only pods on the failed dataset until the progress deadline, about 45 minutes with no pod serving) | Let the scale's generation re-arm it: the target would move into the template at zero, the verdict would read True, and the scale-up would start every pod on the failed dataset with no revert |
| 13 | What ends a failed swap | A new target, by an edit or a newer tracked date, or a rebuild of the failed dataset (delete it). Keyed on `status.datasetSwap.failedDataset`, never on `metadata.generation` | Any spec edit, keyed on the generation, as before: a replica count written by a person or an autoscaler moves it too, so a scale event retried a known-bad dataset. Also weighed: any edit but the count, keyed on a hash of the spec without it. Rejected: an opaque hash in status, and any unrelated edit at zero would put the failed dataset back in the template, the outage this amendment removes |

## Verification record

Checked on 2026-12-24. The Kind rows marked *final code* ran on an image of the code as it now
stands; the others ran on an earlier image with the same zero path (the scale-up on the newest
dataset), before the `SwapFailed` hold of rule 9 and the `DatasetUpToDate` wording at zero.

| Claim | How it was checked | Result |
| --- | --- | --- |
| The tests are pinned | each zero test written first and run against the code without the rule it pins | they failed, except those that pin behaviour that held already: the Deployment conflict, the kept-dataset scale-up, the deleted served dataset, an edit building at zero and an edit past a failed swap. `TestDeployAtZeroKeepsAFailedSwap` failed until rule 9: the template moved to the failed target at 0 and `DatasetUpToDate` read True. All pass now |
| Admission rules | the envtest specs, run against the old CRD and then the new one | 4 of 4 failed on the old CRD; all pass on the new one |
| The review round is pinned | the missing-StorageClass, older-operator and outcome tests run before that fix | all failed on behaviour: B went back into the template and read `UpToDate`. All pass now |
| No RBAC change | `git diff origin/main -- config/rbac` | empty |
| Gates | `make manifests generate fmt vet lint test`, `make cover-check chart-drift kube-linter trivy-scan` | all exit 0 |
| Pods go, data stays | Kind (node v1.37.0), `europe/monaco` 261221, runbook 4i step 2, *final code* | pods gone; `READY=True REASON=ScaledToZero REPLICAS=0`, `DatasetUpToDate` True `UpToDate` "… is in the pod template and serves once … above 0"; template on the served dataset at 0; dataset, VolumeSnapshot and Job list (names, UIDs) unchanged |
| Scale-up needs no build | Kind, step 3, *final code* | `Ready`; same list; `/route` answered `Ok` |
| The HPA stops at 0 and resumes | Kind with metrics-server, step 4, *final code* | HPA `ScalingDisabled` at 0, Ready `ScaledToZero`, template still on 261221; after a scale to 1 the HPA wrote `replicas: 2`; `Ready` at 2 |
| A date edit at 0 | Kind, step 6: at 0, 261221 → 261223, *final code* | `BuildingDataset` while it compiled; once built the template moved to 261223 at 0: `READY=True REASON=ScaledToZero DATASETUPTODATE=True SWAPREASON=UpToDate SOURCEDATE=261223 SERVING=261221`, message "… is in the pod template and serves once … above 0"; Ready names 261223; metrics `Ready ScaledToZero`, `DatasetUpToDate UpToDate`, served timestamp still 261221's. A scale to 1 read `RollingOut` while its pod started on 261223 directly; `Ready` and `UpToDate` 15 s later, 261221 the history entry and kept; `/route` `Ok` |
| A scale to 0 during a build | Kind: 261223 → 261222 at 1, scaled to 0 while it compiled | `BuildingDataset` at 0; the build finished, the template moved to 261222 at 0; a scale to 1 started on 261222, `UpToDate` 13 s later; 261223 became the history entry and 261221 was deleted (limit 1); `/route` `Ok` |
| New CR at 0, then two edits | Kind: created at 0 on 261221, then 261223, then 261222, all at 0 | first dataset built, template on it, nothing served; after each edit was built the template moved to it and the one before, never served, was deleted, leaving one; a scale to 1 served 261222 |
| No scheduled check at zero | Kind: a new unpinned CR at 0 with a daily slot 3 minutes ahead | its first-date lookup ran and the dataset was built; 1 min 49 s past the slot, `lastCheckTime` unchanged and the slot still armed; a scale to 1 ran the check at once and armed the next day's slot |
| A failed swap scaled to 0 (rule 9, before the amendment) | the controller tests only at the time | at 0 the template stays on the served dataset and `SwapFailed` is kept; the scale-up applied the target with the count. Later run on Kind, it left no pod serving until the progress deadline; the amendment below replaces this row |
| RBAC under real enforcement | `grep -ic forbidden` on the manager log, *final code* | 0, and no error line |

## Amendment (2026-12-24): a failed swap belongs to its dataset

> **Superseded in part by [proposal 0010](./0010-swap-retry.md) (2026-12-25).** A failed swap is now
> retried with the same built dataset, `spec.swapRetry.limit` times (default 3), while pods serve the
> old dataset. "Not tried again while it stays the target" holds only once the retries are used up,
> or with `limit: 0`. Everything else here stands: a scale event, a restart or an autoscaler write
> still never retries a failed swap early.

**The bug.** Found on Kind right after release. Serving A at 1 replica, the swap to B fails and
reverts to A (`SwapFailed`). Scaled to 0, then to 1: the scale-up moved `metadata.generation`, the
verdict was released, and the swap to B was retried. With no pod left on A, the only pod started on
B, and no pod served until the progress deadline reverted to A (about 45 minutes). Above zero the
same flaw made every autoscaler write retry a failed swap.

**The cause.** The verdict held for one spec generation. The generation moves on any spec write, a
replica count included, so it cannot tell a scale event from a retry (CLAUDE.md, "`metadata.generation`
says that `.spec` changed, never what or why").

**The fix.** The verdict is about the dataset that failed. The controller records its name in
`status.datasetSwap.failedDataset`, next to the `SwapFailed` reason, through the same single writer. The
verdict holds while that dataset is the target, whatever the replica count. The name outlives the
condition: a missing prerequisite, such as a deleted StorageClass, shows its own reason meanwhile,
and `SwapFailed` comes back once it is fixed. The verdict ends only when the target moves to another
dataset, or when the failed dataset is gone or being built again. The serving pass decides this and
reports the name; `setDatasetUpToDate` stays its only writer. The v0.3.0 "hold while replicas is 0"
clause is gone: it is no longer needed. `releaseSwapVerdict` is gone too: a newer tracked date is a
new target, so the verdict ends by itself.

| Event while `SwapFailed` for B | Before | Now |
| --- | --- | --- |
| Replica count changed by a person or the autoscaler | retried B | B stays given up on; the count reaches A's pods |
| Scaled to 0, then up | retried B on the scale-up; no pod served until the deadline | the pods start on A |
| Serving edit (resources, scheduling) | retried B | B stays given up on; the edit reaches A's pods |
| StorageClass deleted, then recreated | `StorageClassNotFound`, then retried B | `StorageClassNotFound` meanwhile, then `SwapFailed` again; the pods stay on A |
| Spec or tick moves the target to C, not built | builds C | same |
| Spec moves the target to C, already built | swapped to C above zero; at zero kept reading `SwapFailed` for B | swaps to C; at zero the template moves to C and reads True `UpToDate` naming C |
| B deleted by the user | rebuilt, then swapped | same |
| Operator restart | held only at the same generation | held: status is the memory |

**The retry gesture** for the same dataset is now one: delete it. (Superseded in part by
[proposal 0010](./0010-swap-retry.md): the same built dataset is now retried with no rebuild, and
raising `spec.swapRetry.limit` retries it by hand. Deleting it stays the way to rebuild.) It is rebuilt and swapped to like
any new target. This costs a full recompile. Retry while pods are running: at zero the rebuilt
dataset goes into the template, and the scale-up starts every pod on it with nothing to fall back
to. A tracking deployment also moves on by itself at the next newer date. The `SwapReverted` event,
the condition message and the types doc say so.

**Compatibility.** A CR that already reads `SwapFailed` from an older operator has no
`status.datasetSwap.failedDataset`. That verdict is read as about the current target, above zero and at zero, and
the first pass records the name. Nothing needs doing before the upgrade. The older operator released
the verdict whenever the target moved, so a `SwapFailed` it left is about the current target. The
one exception is a target that was served or is kept in `status.history`: a failed dataset is in
neither, so the spec was set back to it while no operator ran, and that rollback goes ahead.

| Document | Change |
| --- | --- |
| Proposal 0005 | The edit-class row and tick rule 8: a spec edit no longer retries a failed swap; a newer date ends it because the target moved |
| Proposal 0006 | "The one cost" of the scale subresource, rule 20 and P22: a scale write no longer retries a failed swap |
| Proposal 0007 | `reverted` no longer rises from an autoscaler's write; rule 6 counts a new `status.datasetSwap.failedDataset` name, so a held swap is counted once |
| ADR-0001 | The 2026-09-11 note on `releaseSwapVerdict`: kept and marked superseded; a dated amendment records the change |

| Scenario | Test |
| --- | --- |
| The bug sequence: stall, revert, scale to 0, scale to 1 | `TestDeployAtZeroKeepsAFailedSwap` |
| A replica change above zero, by a person and by the autoscaler | `TestDeployReplicaChangeKeepsPersistedSwapFailed` |
| A serving edit | `TestDeployServingEditKeepsARevertedSwap` |
| A new target, built | `TestDeployFailedSwapDoesNotBlockADifferentTarget`, `TestDeployTickToABuiltDatasetReleasesTheVerdict` |
| A new target at zero, built | `TestDeployAtZeroAnEditToABuiltDatasetMovesTheTemplate` |
| Retry by deleting the failed dataset | `TestDeploySwapFailedReleasedByUnbuiltTarget` |
| Operator restart | `TestDeploySwapFailedSurvivesAnOperatorRestart` |
| A missing StorageClass in between, above zero and at zero | `TestDeploySwapFailedOutlivesAMissingStorageClass` |
| A `SwapFailed` from an older operator, above zero and at zero | `TestDeployKeepsASwapFailedThatNamesNoDataset` |
| A `SwapFailed` from an older operator, the spec set back to a served or kept dataset | `TestDeployASwapFailedThatNamesNoDatasetDoesNotBlockARollback` |
| `reverted` counts a revert once, not again after a missing prerequisite or an upgrade | `TestObserveDeployment` |
| The rule itself | `TestDecideSwap`, `TestFailedSwapDataset`, `TestReconcileReportsTheFailedSwapDataset` |

### Verification record (amendment)

Checked on 2026-12-24/25 (UTC) on a throwaway Kind cluster (node v1.37.0), `europe/monaco`, an
image of the code as it now stands. Only B failed, honestly: a watcher on the node rewrote B's
csi-hostpath snapshot archive as soon as it appeared, with `monaco-261222.osrm.hsgr` truncated to 0
bytes, so B's pod failed with `Problem reading from file … .osrm.hsgr` and crash-looped while A kept
serving.

| Claim | How it was checked | Result |
| --- | --- | --- |
| The tests are pinned | each new or changed test run against the code before the fix | the replica-change, scale-up, serving-edit, restart and new-target-at-zero tests and the new `TestDecideSwap`/`TestPersistedSwapFailure` rows failed on behaviour; the revert, new-target and delete-and-rebuild tests failed only on the new field and message, their swap behaviour held already. All pass now |
| No RBAC change | `git diff origin/main -- config/rbac` | empty |
| Gates | `make manifests generate fmt vet lint test`, `make cover-check chart-drift kube-linter trivy-scan` | both exit 0 |
| A swap that fails is given up on | A = 261221 served at 1 replica; 00:17:47 spec edited to B = 261222 | B built, `RollingOut` from 00:18:21, B's pod in `CrashLoopBackOff`; 01:03:04 `DatasetUpToDate=False/SwapFailed`, `status.datasetSwap.failedDataset` = B, template back on A, one `SwapReverted` event. A's pod served throughout (same pod, 0 restarts) |
| A scale to zero keeps it | 01:03:16 `kubectl scale --replicas=0` | 01:03:32: pods gone, `Ready=True/ScaledToZero`, `SwapFailed` kept for B, template on A at 0, both datasets kept |
| The scale-up starts on A | 01:03:36 `kubectl scale --replicas=1` | 01:03:42 (6 s): `Ready=True/Ready`, the pod on A, `SwapFailed` and `datasetSwap.failedDataset` = B kept; `/route` answered `Ok` |
| A new target ends the verdict | 01:03:54 spec edited to C = 261223 | `BuildingDataset` at once, `datasetSwap.failedDataset` empty; 01:04:12 `UpToDate`, `SERVING=261223`, A the history entry, B collected; `/route` `Ok` |
| RBAC under real enforcement | `grep -ic forbidden` on the manager log | 0 |

A first run on another cluster was discarded: the host's container runtime restarted mid-run, so
its progress-deadline timing could not be trusted.

Review round, 2026-12-25 (UTC), on a fresh throwaway cluster with the round's code. B = 261222
was served; the swap to C = 261223 stalled the runbook 4c way (nodes tainted, the surge pod
`Pending`). Each pass below was woken by an annotation on the CR.

| Claim | How it was checked | Result |
| --- | --- | --- |
| The swap is given up on | 01:45:09 rollout toward C starts, surge pod `Pending` | 02:30:10 `SwapFailed`, `datasetSwap.failedDataset` = C, template on B, one `SwapReverted` event naming the retry "while pods are running" |
| A missing StorageClass keeps it, above zero | 02:30:31 untaint, delete `csi-hostpath-sc` | `StorageClassNotFound`, `datasetSwap.failedDataset` = C, template on B, B's pod untouched |
| It returns once the class is back | 02:30:37 recreate the class | `SwapFailed` again, the message saying the swap was given up on earlier, template on B, same pod |
| The same at zero | 02:30:43 scale to 0, delete and recreate the class | `StorageClassNotFound`, then `SwapFailed` with `ScaledToZero`; template on B at 0 throughout |
| The scale-up after it starts on B | 02:31 scale to 1 | the pod restores from B, not C. It crash-looped: the snapshot watcher of an earlier, discarded attempt had truncated B's archive after B's first pod restored it, so B itself was broken in this run. The operator's choice is the claim checked |
| A `SwapFailed` from an older operator, at zero | 02:34:17 manager stopped, scaled to 0, `datasetSwap.failedDataset` removed through the status subresource | 02:34:39 manager back: `datasetSwap.failedDataset` = C again, `SwapFailed`, template on B at 0; scaled to 1, the new pod on B |
| RBAC under real enforcement | `grep -ic forbidden` on the last manager's log | 0 |
