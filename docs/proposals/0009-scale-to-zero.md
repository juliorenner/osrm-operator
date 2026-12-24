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
  Garbage collection runs as usual, so a target the spec moved off at zero is deleted.
- **Builds go on at zero.** A build already running finishes. A spec edit at zero builds its
  dataset at once. A new OSRMDeployment created at 0 builds its first dataset and waits.
- **Nothing is served or swapped on zero pods.** A built target waits for the scale-up. Then the
  served dataset comes up first, and the swap starts once one of its pods is available.
- **No scheduled upstream check at zero.** A slot that came due at zero is checked on the first
  pass above zero.
- **Ready is True** with the new reason `ScaledToZero`, reported as soon as the Deployment is at 0.
- **No new field, RBAC verb, event or finalizer.**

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
| 1 | A Deployment at 0 desired replicas proves no template: its rollout is never complete. So nothing is recorded as served on zero pods, and GC never reads the target as served | `serving.RolloutComplete` | `TestRolloutComplete`, `TestDeployScaleUpAfterAFirstRolloutCutShortAtZero`, `TestDeployCreatedAtZeroBuildsThenWaits` |
| 2 | At a count of 0 the swap is held: the template stays on the served dataset, or takes the target when nothing is served. A swap under way goes back to the served dataset | `serving.decideSwap` | `TestDecideSwap`, `TestDeployAtZeroMidSwapGoesBackToServed` |
| 3 | On a scale-up the served dataset comes up first; the swap starts once one of its pods is available, or once the Deployment reports a progress deadline on it | `serving.decideSwap` | `TestDecideSwap`, `TestDeployBuildFinishedAtZeroIsServedAfterTheServedDataset` |
| 4 | Ready is True `ScaledToZero` once the serving Deployment was applied at 0, at once, while pods may still stop | `classifyReady` | `TestDeployAtZeroKeepsTheServedDataset` |
| 5 | A due upstream check waits at zero, its slot kept armed. The first pass above zero runs it. The first-date lookup of a new unpinned deployment is not a check and still runs | `upgrade` `checkHeldBack` | `TestReconcileNoCheckAtZero`, `TestReconcileSlotMissedAtZeroIsCheckedOnTheScaleUp`, `TestDeployAtZeroAScheduledCheckWaitsForTheScaleUp` |
| 6 | Builds go on at zero: a running build finishes, a spec edit (date, engine, algorithm) builds at once, a new CR builds its first dataset | the normal step 2 | `TestDeployAtZeroAnEditBuildsItsDataset`, `TestDeployAtZeroAnEngineEditBuildsWithoutACheck`, `TestDeployCreatedAtZeroBuildsThenWaits` |
| 7 | GC never selects the served dataset or the one the live template restores from. A Deployment applied at 0 releases the other built datasets: no pod exists or will start, so a target the spec moved off at zero goes | `dataset.SupersededDatasets`, `collectDatasetGarbage` | `TestSupersededDatasets`, `TestCollectGarbageKeepsTheDatasetsInUse`, `TestDeployAtZeroRepeatedEditsDoNotLeakDatasets`, `TestDeployCreatedAtZeroEditsKeepTheTemplateDataset` |
| 8 | The Service, the autoscaler and the budget are applied as on any pass. The HPA stops by itself at a target of 0 | the normal step 3 | `TestDeployAtZeroAppliesAutoscalerAndBudget` |

## Status and reporting

| Condition | At zero |
| --- | --- |
| `Ready` | True `ScaledToZero` once the Deployment is applied at 0. The message names the kept dataset and says the pods are "stopped or stopping". Conflicts still read False, as above zero |
| `DatasetUpToDate` | Computed as on any pass. A built target that waits for the scale-up reads False `RollingOut`, "Target dataset … is built and rolls out once spec.serving.replicas is above 0": not a failure, and `UpgradeInFlight` holds a check back for it as for any rollout |
| `UpstreamTracking` | Computed as on any pass; only the check itself waits |

- No Warning event: zero is asked for, not a failure.
- Printer columns: `READY=True`, `REASON=ScaledToZero`, `REPLICAS=0`. `SERVING` still shows the
  kept dataset's date: it is what serves again on scale-up.
- Metrics (proposal 0007) carry the reason:
  `osrm_deployment_condition{type="Ready",status="True",reason="ScaledToZero"}`.

## Scenario table

Each row is a test in `internal/controller/osrmdeployment_controller_test.go`.

| Test | Situation | Result |
| --- | --- | --- |
| `TestDeployAtZeroKeepsTheServedDataset` | Serving A, scaled to 0 | Deployment at 0 on A; Ready `ScaledToZero` at once; datasets, history, `status.served` and `DatasetUpToDate` unchanged; no event |
| `TestDeployAtZeroMidSwapGoesBackToServed` | Swap A→B rolling out, scaled to 0 | template back on A at 0; A still served; B kept; `DatasetUpToDate` False `RollingOut` |
| `TestDeployAtZeroAnEditBuildsItsDataset` | Serving A at 0, spec names B | B created and building; template on A at 0 |
| `TestDeployCreatedAtZeroBuildsThenWaits` | New CR at 0 | builds; once built, Deployment at 0 on it, nothing served; scaled to 1, served once the pod is up |
| `TestDeployScaleUpAfterAFirstRolloutCutShortAtZero` | First rollout cut short at 0, scaled to 1 | not served before a pod runs it; Ready `Deploying` |
| `TestDeployScaleUpFromZeroServesTheKeptDataset` | Serving A at 0, scaled to 1 | Deployment at 1 on A; no new dataset |
| `TestDeployAtZeroAScheduledCheckWaitsForTheScaleUp` | Tracking, check due, at 0, then scaled to 1 | no call at 0, slot kept; one check on the scale-up |
| `TestDeployAtZeroAnEngineEditBuildsWithoutACheck` | Unpinned, engine edited at 0 | the known date is built on the new engine; no upstream call |
| `TestDeployAtZeroDeploymentConflict` | Foreign Deployment under the serving name, at 0 | untouched; Ready False `DeploymentConflict`; warning; poll |
| `TestDeployAtZeroAppliesAutoscalerAndBudget` | Autoscaling and budget declared, at 0 | HPA and PDB applied; Deployment at 0 |
| `TestDeployBuildFinishedAtZeroIsServedAfterTheServedDataset` | B building, scaled to 0, B finishes, scaled to 2 | nothing rolls out at 0; at 2 A first, B once an A pod is available |
| `TestDeployAtZeroRepeatedEditsDoNotLeakDatasets` | B built at 0, spec edited again to C | B deleted; A kept and served; two datasets left |
| `TestDeployCreatedAtZeroEditsKeepTheTemplateDataset` | Created at 0, A built (template on A, nothing served), then two edits built at 0 | A kept and the template stays on it; the first edit's dataset is deleted once the second is built; two datasets left |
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
| A dedicated step 0 that applies the Deployment at 0 and skips every other step (the first design of this PR) | More code (a second handler entry point, an outcome type, a Ready classifier, a status fallback), an amendment to ADR-0013's one-pass rule, and two bugs found in review: conditions overwritten at zero, then a newer date built on the scale-up because the step had changed what the next pass read back |
| `Ready=False` with reason `ScaledToZero` | A region at zero would fire every alert on `Ready=False`. A Kubernetes Deployment at 0 is `Available=True` |
| No builds at zero | An edit made at zero would wait for the scale-up, then a whole build before the new data serves |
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

Each choice was made for this PR. The owner can overrule any of them.

| # | Decision | Chosen | Alternative |
| --- | --- | --- | --- |
| 1 | Zero in the reconcile pass | A value the existing steps read, each guard in the function that owns it | A dedicated step 0 (see Alternatives) |
| 2 | User edits at zero | Build at once; served after the scale-up | Wait for the scale-up |
| 3 | A new CR created at 0 | Builds its first dataset, then waits at 0 | Build nothing until the count rises |
| 4 | Upstream checks at zero | Scheduled and engine-bump checks wait; the missed slot is checked on the first pass above zero. The first-date lookup of a new unpinned CR still runs | Check on schedule at zero, building dates nobody serves |
| 5 | `Ready` at zero | True `ScaledToZero`, like a Kubernetes Deployment at 0 | False, which fires alerts |
| 6 | When Ready says `ScaledToZero` | At once, while pods may still stop (early by one pod's shutdown, about 10 s) | Wait for terminating pods through the Deployment's beta `terminatingReplicas` field: one more state |
| 7 | A built target at zero | `DatasetUpToDate` False `RollingOut`, message "rolls out once … above 0" | A new reason, for a state the existing reason already describes |
| 8 | A target the spec moved off at zero | Deleted by GC: no pod can start from it | Kept until the scale-up serves the newest target |
| 9 | Budget floor rules at a floor of 0 | Skipped; checked again when the count rises | Keep rejecting, which forces dropping the budget first |
| 10 | A pending swap on scale-up | Held until a served pod is available | Apply the target at once, which starts every pod on an unproven dataset |
| 11 | A served dataset deleted by hand at zero | As above zero: rebuilt under its name; the Deployment keeps its count until then | A fallback that builds the template from `status.served` |

## Verification record

Checked on 2026-12-24.

| Claim | How it was checked | Result |
| --- | --- | --- |
| The tests are pinned | written first, run against main's code with only the minimum lowered (plus the served-first hold this PR already had) | 9 of the 13 controller tests failed; the conflict, kept-dataset scale-up and deleted-served-dataset tests passed, as they pin behaviour main already had, and the build-at-zero test passed through the hold. The new `TestRolloutComplete`, `TestDecideSwap`, `TestReconcileNoCheckAtZero` and `TestCollectGarbageKeepsTheServedDataset` (now `…KeepsTheDatasetsInUse`) rows failed. All pass now |
| Admission rules | the envtest specs, run against the old CRD and then the new one | 4 of 4 failed on the old CRD; all pass on the new one |
| No RBAC change | `git diff origin/main -- config/rbac` | empty |
| Gates | `make manifests generate fmt vet lint test`, `make cover-check chart-drift kube-linter trivy-scan` | all exit 0 |
| Pods go, data stays | Kind (node v1.37.0), `europe/monaco` 261221, runbook section 4i step 2 | pods gone; `READY=True REASON=ScaledToZero REPLICAS=0`, `DatasetUpToDate` `True UpToDate`; template on the served dataset at 0; dataset, VolumeSnapshot and Job list (names, UIDs) unchanged |
| Scale-up needs no build | Kind, step 3 | `Ready`; same list; `/route` answered `Ok` |
| The HPA stops at 0 and resumes | Kind with metrics-server, step 4 | HPA `ScalingDisabled` at 0, Ready `ScaledToZero`; after a scale to 1 the HPA wrote `replicas: 2`; `Ready` |
| New CR at 0 builds, then waits | Kind, step 5 (pinned to 261221; the sample's 260815 is no longer downloadable and failed with `SourceNotFound`, Ready False `DatasetFailed`) | dataset built; Deployment at 0 on it, no pod, nothing served; `DatasetUpToDate` False `RollingOut` "… rolls out once spec.serving.replicas is above 0"; after a scale to 1, served and `Ready` |
| A date edit at 0 | Kind, step 6: at 0, date 261221 → 261223 | built at once; `status.served` unchanged, the served dataset kept, template on it at 0; metrics `Ready ScaledToZero` and `DatasetUpToDate RollingOut`. On a scale to 1 the served dataset's pod came up first, the template moved to 261223 about 5 s later, served 11 s after that; `/route` `Ok` |
| A scale to 0 during a build | Kind: date 261223 → 261222 at 1, scaled to 0 while it compiled | the build finished at zero; nothing rolled out; on a scale to 1, served first, then the swap; `/route` `Ok` |
| No scheduled check at zero | Kind: a new unpinned CR at 0 with a daily slot 3 minutes ahead | its first-date lookup ran and the dataset was built; 1 min 48 s past the slot, `lastCheckTime` unchanged and the slot still armed; a scale to 1 ran the check at once and armed the next day's slot |
| RBAC under real enforcement | `grep -ic forbidden` on the manager log | 0, and no error line |
