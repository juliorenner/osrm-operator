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
- **0 scales the deployment to zero.** The serving Deployment is applied at 0 replicas. Every
  dataset, every VolumeSnapshot and `status.history` are kept.
- **A pass at zero is one step.** No upstream check, no build, no swap, no garbage collection, no
  autoscaler or budget change. A dataset edit builds once the count rises; a serving edit reaches
  the serving Deployment at once and runs no pod.
- **Ready is True** with the new reason `ScaledToZero` as soon as the serving Deployment is applied
  at 0: no pod serves, as asked. The other conditions keep their last value.
- **Scale-up serves the kept dataset again**, with no rebuild. A schedule (`spec.upgrade` with no
  pinned `sourceDate`) resumes at its next slot.
- **No new field, RBAC verb, event or finalizer.**

## Table of contents

- [Motivation](#motivation)
- [Goals and non-goals](#goals-and-non-goals)
- [API](#api)
- [Rules](#rules)
- [Status and reporting](#status-and-reporting)
- [The reconcile pass](#the-reconcile-pass)
- [Scenario table](#scenario-table)
- [Compatibility and rollout](#compatibility-and-rollout)
- [Alternatives considered](#alternatives-considered)
- [Impact on earlier proposals and the ADRs](#impact-on-earlier-proposals-and-the-adrs)
- [Decisions for review](#decisions-for-review)
- [Verification record](#verification-record)

---

## Motivation

- The OSRMDataset and its VolumeSnapshot are owned by the OSRMDeployment. Deleting the
  OSRMDeployment deletes them.
- A large region takes hours to build. A date older than about a week can no longer be built at
  all (proposal 0005).
- `kubectl scale --replicas=0` is the usual way to stop a workload. Today it is rejected.

So stopping a region for a while (a cost cut, a maintenance window, a region nobody calls at
night) costs a full rebuild to start it again.

## Goals and non-goals

Goals:

- `replicas: 0` stops every serving pod and keeps every dataset, snapshot and history entry.
- Going back to 1 or more serves the same dataset with no build Job.
- A deployment at zero does not look broken, and it can be told apart from a serving one.

Non-goals:

- Scale to zero on traffic (the HPA `HPAScaleToZero` feature gate, KEDA). `autoscaling.minReplicas`
  keeps its minimum of 1.
- Building a dataset ahead of time at zero ("pre-build"). See decision 1.
- Deleting the Service or the autoscaler at zero.

## API

No new field. One bound changes.

```yaml
spec:
  serving:
    replicas: 0        # was rejected; now scales the deployment to zero
```

```bash
kubectl scale osrmdeployment monaco --replicas=0
kubectl scale osrmdeployment monaco --replicas=2
```

### Validation

| Field | Rule | Rejected examples | Accepted examples |
| --- | --- | --- | --- |
| `spec.serving.replicas` | minimum **0** (was 1); default 1 | `-1` | `0`, `1`, `6` |
| `spec.serving.autoscaling.minReplicas` | minimum 1, unchanged | `0` | `2` |
| `replicas` with `autoscaling` | `replicas <= maxReplicas`, unchanged; 0 passes | `replicas: 10`, `maxReplicas: 4` | `replicas: 0` with `minReplicas: 2` |
| budget `minAvailable` vs the floor F | applies only when F > 0. F = `autoscaling.minReplicas` when set, else `replicas` | `minAvailable: 2` at F=2 | any `minAvailable` at `replicas: 0` with no `autoscaling` |
| budget `maxUnavailable` | must not resolve to 0 pods, unchanged, at any count | `maxUnavailable: 0` at `replicas: 0` | `maxUnavailable: 1` |

A budget accepted at 0 is checked again when the count rises: `minAvailable: 1` at `replicas: 0`
accepts a scale to 2 and rejects a scale to 1, as it would today.

## Rules

The "Pinned by" column names the [scenario rows](#scenario-table) that test each rule.

| # | Rule | Pinned by |
| --- | --- | --- |
| 1 | `spec.serving.replicas: 0` scales the deployment to zero. The decision reads the spec, never `metadata.generation` | Z1, Z5 |
| 2 | A pass at zero applies the serving Deployment at 0 replicas, on the **served** dataset, and does nothing else | Z1, Z9 |
| 3 | The served dataset comes from `status.served`, so a served dataset deleted by hand still lets its pods go. With nothing recorded (a first rollout under way), it is the dataset the live template restores from. With neither, the pods cannot be scaled down, and `Ready=False DatasetNotReady` says so | Z6, Z11, Z12 |
| 4 | No serving Deployment means no pods: none is created at zero | Z5 |
| 5 | A pass at zero never creates or deletes an OSRMDataset, never checks upstream, never swaps | Z2, Z4, Z5 |
| 6 | `status.served` and `status.history` stay unchanged | Z1, Z3 |
| 7 | The Service, the autoscaler and the budget are left as they are. A block added or removed at zero takes effect on the first pass above zero | Z9 |
| 8 | A swap still rolling out when the count reaches 0 is not finished at 0. The template goes back to the served dataset; the first pass above zero starts the swap again | Z3 |
| 9 | A build already running when the count reaches 0 finishes. It is the OSRMDataset's own work; cancelling it would be a delete (rule 5). Once built, the scale-up swaps to it | Z10 |
| 10 | `status.upgrade.nextCheckTime` is cleared at zero. With a schedule, the first pass above zero arms the next slot and does not check at once | Z2, Z7 |
| 11 | A new OSRMDeployment created at 0 builds nothing until the count rises | Z5 |
| 12 | The first pass above zero is a normal pass from the current state. It serves the kept dataset with no build, unless a newer target finished building at zero (rule 9) | Z7, Z10, Z14 |
| 13 | `DatasetUpToDate` and `UpstreamTracking` keep their last value at zero. Step 1 reads them back on the first pass above zero: a build kept in flight still holds a due check back, and `Pinned`, `UpstreamCheckFailed` and `InvalidSchedule` keep what they report | Z1, Z2, Z14 |
| 14 | On a scale-up with a ready target not yet served, the served dataset comes up first. The swap starts once one of its pods is available, so a bad target never replaces every pod at once. A served rollout the Deployment controller gave up on does not hold the swap | Z13 |
| 15 | `Ready` says `ScaledToZero` in the pass that applies the serving Deployment at 0. It does not wait for pods still shutting down; the message says they are "stopped or stopping" | Z1 |
| 16 | A Deployment at 0 replicas proves no dataset: a first rollout cut short at zero is not reported as served on the scale-up | Z15 |

## Status and reporting

| Condition | Status | Reason | Meaning |
| --- | --- | --- | --- |
| `Ready` | True | `ScaledToZero` | `replicas` is 0 and the serving Deployment is applied at 0, as asked. Its pods are stopped or stopping. The message names the kept dataset |
| `DatasetUpToDate` | last value | last value | No dataset is compared or swapped at zero; the next pass above zero reads it back |
| `UpstreamTracking` | last value | last value | No check runs at zero; the next pass above zero reads it back |

- No Warning event: zero is asked for, not a failure.
- Printer columns: `READY=True`, `REASON=ScaledToZero`, `REPLICAS=0`. `SERVING` still shows the
  kept dataset's date: it is what serves again on scale-up.
- Metrics (proposal 0007) carry the reason, so an alert can tell the two Ready states apart:
  `osrm_deployment_condition{type="Ready",status="True",reason="ScaledToZero"}`.
- `status.replicas` is the serving Deployment's own pod count, which leaves out pods shutting down.
  The Deployment's status change wakes the pass that records it.
- `observedGeneration` is set as on any pass.

```mermaid
stateDiagram-v2
  [*] --> Serving: replicas >= 1
  Serving --> AtZero: replicas = 0
  AtZero --> Serving: replicas >= 1 (Ready may be Unavailable until pods are up)
  AtZero: Ready=True ScaledToZero
  AtZero: other conditions keep their last value
  Serving: Ready / DatasetUpToDate as today
```

## The reconcile pass

```mermaid
flowchart TD
  R[Read the CR] --> Z{spec.serving.replicas = 0?}
  Z -->|no| S1[Step 1..5 as today]
  Z -->|yes| L{serving Deployment exists?}
  L -->|no| W[Ready=True ScaledToZero]
  L -->|foreign| C[Ready=False DeploymentConflict, poll]
  L -->|ours| D{status.served, else the template's dataset?}
  D -->|found| A[Apply Deployment at 0 on it]
  D -->|none| K[Ready=False DatasetNotReady, pods kept]
  A --> W
  W --> E[No requeue; the Deployment watch wakes the next pass]
```

The step sits first in `Reconcile` (step 0) and returns. The status patch, the metrics and the
owner references work as on every other pass.

## Scenario table

Each row is a `TestDeploy*` test in `internal/controller/osrmdeployment_controller_test.go`.

| # | Situation | Apply | Ready | DatasetUpToDate | Event | Requeue |
| --- | --- | --- | --- | --- | --- | --- |
| Z1 | Serving A, scaled to 0 | Deployment at 0 on A | True `ScaledToZero` in the same pass, while the pod may still stop | kept | none | none |
| Z2 | Tracking, check due, scaled to 0 | Deployment at 0 on A; no check | True `ScaledToZero` | kept (`UpstreamTracking` kept too) | none | none |
| Z3 | Swap A→B rolling out, scaled to 0 | Deployment at 0 on A | True `ScaledToZero` | kept | none | none |
| Z4 | Serving A, spec names new B, at 0 | B not created | True `ScaledToZero` | kept | none | none |
| Z5 | New CR created at 0 | nothing; no dataset | True `ScaledToZero` | kept | none | none |
| Z6 | First rollout of A, nothing recorded, scaled to 0 | Deployment at 0 on A | True `ScaledToZero` | kept | none | none |
| Z7 | A pass at zero on A, then scaled to 1, tracking | Deployment at 1 on A; no check, no dataset | as today (`Unavailable` until a pod is up) | True `UpToDate` | none | next slot |
| Z8 | Foreign Deployment under the serving name, at 0 | nothing; the foreign object unchanged | False `DeploymentConflict` | kept | `DeploymentConflict` | `blockedPollInterval` |
| Z9 | Autoscaling and budget declared, owned HPA and PDB hold other values, at 0 | Deployment at 0; HPA and PDB untouched | True `ScaledToZero` | kept | none | none |
| Z10 | Serving A, B building, scaled to 0; B finishes; scaled to 1 | at 0: B kept; at 1: A first, then swap to B | as today | as today | — | as today |
| Z11 | Serving A, A deleted by hand, scaled to 0 | Deployment at 0 on A, from `status.served` | True `ScaledToZero` | kept | none | none |
| Z12 | Nothing recorded, the template's dataset deleted, scaled to 0 | nothing; pods kept | False `DatasetNotReady` | kept | none | none |
| Z13 | Serving A, target B built, scaled to 0, then to 2 | at 2: A first; B once an A pod is available | as today | False `RollingOut` while held | none | as today |
| Z14 | Unpinned, engine bumped, B building, scaled to 0; B finishes; scaled to 1 | B served; no second check, no newer date built | as today | as today | none | as today |
| Z15 | First rollout cut short at zero, scaled to 1 | Deployment at 1 on the template's dataset | False `Deploying` (not served yet) | as today | none | as today |

Envtest rows (`osrmdeployment_api_test.go`): `replicas: 0` accepted and `-1` rejected; `replicas: 0`
with `autoscaling` accepted and `minReplicas: 0` rejected; any `minAvailable` accepted at 0 and
`maxUnavailable: 0` rejected at 0; under `minAvailable: 1`, a scale write to 0, then to 1 rejected,
then to 2 accepted and read back. `internal/serving/scale_to_zero_test.go` tests the handler alone
for rules 2–4.

## Compatibility and rollout

- Widening a minimum accepts more objects; no stored object becomes invalid.
- No conversion, no RBAC change, no new field.
- An operator downgrade with a CR stored at 0: the old CRD rejects any write that keeps 0, and the
  old controller runs its full pass at 0 replicas, swaps and collects included. Not tested; scale
  up before a downgrade.
- Verified on Kubernetes 1.37 (Kind). The HPA's `ScalingDisabled` at a target of 0 is long-standing
  upstream behaviour, but older versions were not run here.

## Alternatives considered

| Option | Why not |
| --- | --- |
| `Ready=False` with reason `ScaledToZero` | A region at zero would fire every alert on `Ready=False` and look broken. A Kubernetes Deployment at 0 is `Available=True` too |
| Teach each step about zero (check, build and swap rules at 0) | More code and more states. A swap at 0 would "complete" with no pod proving the target, and garbage collection could then delete the dataset that last worked |
| Keep doing dataset work at zero ("pre-build") | Same swap problem. A region at zero should stay exactly as it was |
| Write the Deployment's `scale` subresource instead of applying it at 0 | A second write path next to server-side apply (ADR-0011), and a new RBAC verb |
| Delete the serving Deployment at zero | A delete for a reversible state; the apply already gives 0 pods |
| Reject `replicas: 0` with `autoscaling` | The HPA stops by itself at a target of 0 (verified below), so there is nothing to protect |
| A `spec.serving.suspended` field | A second way to say "0 pods", and `kubectl scale` would not use it |

## Impact on earlier proposals and the ADRs

| Document | Change |
| --- | --- |
| Proposal 0006 | Amendment: `replicas` minimum 0; the `minAvailable` floor rules apply only when the floor is above 0 |
| ADR-0001 | Amendment: an OSRMDeployment's `Ready` means "the serving state matches the spec", True at 0 with `ScaledToZero`; the other conditions keep their last value at zero |
| ADR-0011 | None. The pass at zero applies the Deployment like any pass, under the same field manager |
| ADR-0013 | Amendment: step 0 is the one early-return fork rule 1 allows. It calls the serving handler's second entry point (`ServingHandler.ScaleToZero`) and maps it with a flat switch, inline in `Reconcile`; `Ready` goes through a classifier |
| ADR-0009 | None. Owner references and cascade deletion are unchanged; nothing is deleted at zero |

## Decisions for review

Each choice was made for this PR. The owner can overrule any of them.

| # | Decision | Chosen | Alternative |
| --- | --- | --- | --- |
| 1 | A new CR created at 0 | Builds nothing, so a pass at zero is always one step | Build the first dataset, then serve nothing ("pre-build") |
| 2 | `Ready` at zero | True `ScaledToZero`, like a Kubernetes Deployment at 0; alerts stay quiet | False (see Alternatives) |
| 3 | `DatasetUpToDate` and `UpstreamTracking` at zero | Keep their last value: step 1 reads them back, so overwriting them lost a build kept in flight and the `Pinned`, `UpstreamCheckFailed` and `InvalidSchedule` state | Unknown / False with reason `ScaledToZero` (the first draft) |
| 4 | Ready while the last pods stop | Report `ScaledToZero` at once. The status is early by one pod's shutdown (about 10 s), and the message says "stopped or stopping" | Wait for the terminating pods through the Deployment's beta `terminatingReplicas` field: one more state for a few seconds |
| 5 | Autoscaler and budget at zero | Left as they are: the HPA stops by itself, a budget over no pods blocks nothing | Delete or apply them |
| 6 | Budget floor rules at a floor of 0 | Skipped; checked again when the count rises | Keep rejecting, which forces dropping the budget first |
| 7 | A running build at zero | Not cancelled; used on scale-up | Delete it |
| 8 | Readiness during scale-up | `Ready=False Unavailable` until the first pod is ready: true, but may fire a short alert | A `ScalingUp` reason (future work) |
| 9 | Pods with no dataset left to build a template from | Kept running; `Ready=False DatasetNotReady` names the Deployment to delete | Delete the Deployment (a delete for a reversible state) |
| 10 | A pending swap on scale-up | Held until a served pod is available | Apply the target at once, which starts every pod on an unproven dataset |

## Verification record

Checked on 2026-12-24.

| Claim | How it was checked | Result |
| --- | --- | --- |
| The scenario rows are pinned | Z1–Z9 written first and run before the code change | Z1–Z6 and Z9 failed; Z7 and Z8 passed, as they pin behaviour that already held. All pass after the change |
| Z11 is pinned | run against a handler that reads the served dataset object instead of `status.served` | failed (replicas stayed 1, `Ready=False`); passes as shipped |
| Z2, Z5, Z13, Z14, Z15 are pinned (review round 2) | written first, run against the round-1 code | all failed: conditions overwritten; the target applied at once; a second check built a newer date; `Unavailable` instead of `Deploying`. All pass now |
| A served timeout with no pod created releases the hold | `TestDecideSwap` row run against the rule that used `RolloutStalled` | failed; passes as shipped |
| Admission rules | the envtest specs, run against the old CRD and then the new one | 4 of 4 failed on the old CRD; all pass on the new one |
| No RBAC change | `git diff config/rbac/` after `make manifests` | empty |
| Gates | `make manifests generate fmt vet lint test`, `make kube-linter trivy-scan`, `make chart-drift`, `make cover-check` | all exit 0 |
| Pods go, data stays | Kind (node v1.37.0), runbook section 4i step 2, `europe/monaco` 261221, with one extra status read 3 s after the scale, before the step's wait for the pod to go | `READY=True REASON=ScaledToZero REPLICAS=0` at that read, while the pod still stopped (gone about 10 s later); `DatasetUpToDate` kept `True/UpToDate`; dataset, VolumeSnapshot and Job list (names, UIDs) unchanged |
| Scale-up needs no build | Kind, step 3 | `Ready` within 7 s; same dataset list |
| The HPA stops at 0 and resumes | Kind with metrics-server, step 4 | HPA `ScalingActive=False/ScalingDisabled` at 0; after a scale to 1 the HPA wrote `replicas: 2` (its `minReplicas`); `Ready` |
| New CR at 0 builds nothing | Kind, step 5 | `READY=True ScaledToZero`, no OSRMDataset, no serving Deployment; after a scale to 1 the build started |
| A build at zero, then the scale-up (Z10, Z13) | Kind: date edited to 261223, scaled to 0 while the build ran, then scaled to 1 | the build finished at zero and nothing rolled out; on the scale-up the served dataset's pod came up first, the template moved to the target about 4 s later, and the target was served 10 s after that; a `/route` request answered `Ok` |
| The condition metric carries the reason | Kind, scraped at zero | `osrm_deployment_condition{type="Ready",reason="ScaledToZero",status="True"} 1` |
| RBAC under real enforcement | `grep -ic forbidden` on the manager log | 0, and no error line |
| Scheduled upgrade at zero, Z11, Z12, Z14, Z15 | unit tests only | not run on Kind |
