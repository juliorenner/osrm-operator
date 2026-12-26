# Proposal 0011 — Configurable probes for serving pods

|                          |                                                                                              |
| ------------------------ | -------------------------------------------------------------------------------------------- |
| **Status**               | Adopted                                                                                      |
| **Authors**              | @juliorenner                                                                                 |
| **Created**              | 2026-12-26                                                                                   |
| **Supersedes (in part)** | [Proposal 0006](./0006-production-config-surface.md) — open question 3 ("Probes, still unspecified") and its 40-minute startup window |
| **Tracking issue**       | none yet                                                                                     |

> This is the design of record for `spec.serving.probes`. Proposal 0003 reserved the field and
> proposal 0006 left it open. Until now the probe timings were constants: a 40-minute startup
> window for everyone, with no way to raise it for a large region on a slow disk or to lower it for
> a small one.

## Summary

- **New `spec.serving.probes.{startup,readiness,liveness}`**, each with `periodSeconds`,
  `timeoutSeconds` and `failureThreshold`: the names, types and meaning of a Kubernetes probe.
- **Every field is optional.** An unset field keeps its default, field by field.
- **Readiness and liveness defaults do not change.** The startup default window goes from
  40 minutes to **15 minutes** (threshold 1200 → 450 at the same 2 s period).
- **The progress deadline stays derived**: the startup window + 300 s. The window is
  `failureThreshold` × the longer of `periodSeconds` and `timeoutSeconds`.
  The default deadline goes from 45 to **20 minutes**.
- **An edit that changes a probe value rolls every serving pod**, and so does **the operator upgrade** for every
  OSRMDeployment that keeps the startup default (see [Compatibility](#compatibility-and-rollout)).
- No new condition, event, metric or RBAC verb.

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

- A new serving pod restores its disk from a snapshot and loads the dataset. A restored cloud disk
  reads its blocks on first use, at tens of MB/s. A continent-sized dataset can take longer than
  any fixed window.
- The startup probe restarts a pod that has not answered in time, and the restart begins the load
  again. A window shorter than the load never succeeds.
- A small region loads in seconds. For it, 40 minutes only delays the moment a broken rollout is
  noticed: the progress deadline is the window plus 5 minutes.
- Liveness settings are a trade-off per workload: a short setting restarts a pod that is only busy,
  and each restart is a full reload.

## Goals and non-goals

Goals:

- Let a deployment set the timing of each of its three probes.
- Keep the progress deadline in step with the startup window, always.
- Keep the readiness and liveness behaviour of today for everyone who sets nothing.

Non-goals:

- The probe endpoint, `initialDelaySeconds`, `successThreshold`, `terminationGracePeriodSeconds`.
  The endpoint is what makes a probe mean "the dataset is loaded"; the others add nothing a
  longer window does not give.
- A separate margin for scheduling and disk waits (see [Open questions](#open-questions-and-future-work)).

## API

```yaml
apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDeployment
spec:
  serving:
    probes:
      startup:   {periodSeconds: 2,  timeoutSeconds: 1, failureThreshold: 450}  # defaults: 15 min
      readiness: {periodSeconds: 10, timeoutSeconds: 2, failureThreshold: 3}    # defaults
      liveness:  {periodSeconds: 10, timeoutSeconds: 5, failureThreshold: 30}   # defaults
```

A large region on a slow disk raises only the startup threshold:

```yaml
spec:
  serving:
    probes:
      startup: {failureThreshold: 1800}   # 2 s × 1800 = 60 min; deadline 65 min
```

One struct type for the three probes, with only these three fields, so the handler cannot be set.

| Field | Rule | Rejected examples | Accepted examples |
| --- | --- | --- | --- |
| `periodSeconds` (each probe) | integer, 1 to 300 | `0`, `301` | `1`, `300` |
| `timeoutSeconds` (each probe) | integer, 1 to 300 | `0`, `301` | `1`, `300` |
| `failureThreshold` (each probe) | integer, 1 to 43200 | `0`, `43201` | `1`, `43200` |
| startup window: the longer of `periodSeconds` and `timeoutSeconds`, × `failureThreshold` | at most 86400 (24 h); an unset field counts at its default (2, 1, 450) | threshold `43201`; period `300` alone (300 × 450); timeout `200` alone (200 × 450) | threshold `43200`; period `192` alone; timeout `192` alone |

Why these bounds:

- **1 minimum**: what Kubernetes itself requires of each field.
- **300 s for period and timeout**: a check less often than every 5 minutes is not a health check.
- **43200 threshold**: 24 h at the 2 s default period, the longest window the product rule allows.
- **24 h startup window**: a load longer than a day is a broken disk, not a large dataset, and a
  stuck rollout should not go unseen for longer. It keeps the deadline (at most 86700 s) far inside
  an int32. The code still caps the deadline at the int32 maximum for a value that skipped admission.
- **No rule on `timeoutSeconds` against `periodSeconds`.** Kubernetes accepts a timeout above the
  period (checked on the API server), so the operator does not invent a rule. Instead the window
  counts the longer of the two: the kubelet runs the next check only once the last one ended, so a
  check that times out takes its timeout. With a timeout above the period, the deadline grows with
  it. The deadline still counts from the rollout's start, so the fixed 5-minute margin is all the
  time it leaves for the wait for a node, the disk and the image.

Why defaults in code and not in the schema: one struct type serves three probes with three default
sets, and a schema default on a nested optional object does not apply when its parent is absent.
The defaults are stated in each field's CRD description. The window rule repeats the three startup
defaults, because a rule cannot read them; `TestStartupWindowRuleRepeatsTheDefaults` compares the
generated rule with the code's defaults.

## Rules

| # | Rule | Where | Pinned by |
| --- | --- | --- | --- |
| 1 | Each probe field the spec sets replaces that field's default; the others keep theirs | `serving.probeTimings.overriddenBy` | `TestProbeTimings` |
| 2 | Defaults: startup 2 / 1 / 450, readiness 10 / 2 / 3, liveness 10 / 5 / 30 (period / timeout / threshold) | `serving.default*ProbeTimings` | `TestProbeTimings`, `TestBuildServingDeploymentProbeTimings` |
| 3 | `progressDeadlineSeconds` = startup threshold × the longer of period and timeout + 300, capped at the int32 maximum | `serving.servingProgressDeadlineSeconds` | `TestServingProgressDeadlineSeconds`, `TestBuildServingDeploymentRolloutMechanics` |
| 4 | Readiness and liveness never move the deadline | same | `TestServingProgressDeadlineSeconds` |
| 5 | The pod template and the Deployment carry the resolved values on every pass | `servingContainer`, `BuildServingDeployment` | `TestBuildServingDeploymentCarriesTheProbeSettings` |
| 6 | An edit of `spec.serving.probes` that changes a resulting value changes the pod template, so it rolls every serving pod; it never rebuilds or swaps the dataset. Setting a field to its default changes nothing | Kubernetes, the normal serving apply | Kind run, case b |

**What a restart does (rule 6 and the field docs).** A pod that fails its startup probe is
restarted, and the load begins again from the start. A window shorter than the load never
succeeds. The rollout's progress deadline does not reset when a pod restarts: once it passes, the
rollout is given up on.

## Status and reporting

No new condition, reason or event. A rollout that does not finish in time stalls as today: the
Deployment's `Progressing` condition says `ProgressDeadlineExceeded`, and the swap rules of
proposals 0003 and 0010 apply.

## The reconcile pass

No new step. Step 3 (serving) builds the pod template and the Deployment from the spec, as for
`loadMode` or `resources`.

```mermaid
flowchart LR
  S[spec.serving.probes] --> T[resolve each probe: set field or default]
  T --> P[pod template: startup, readiness, liveness probes]
  T --> D[Deployment: progressDeadlineSeconds = startup window + 300]
```

## Contract

| # | Invariant |
| --- | --- |
| I-P1 | `progressDeadlineSeconds` is always derived from the startup probe in the same pod template; there is no way to set one without the other |
| I-P2 | With `spec.serving.probes` unset, readiness and liveness are exactly the values before this proposal |
| I-P3 | The probe endpoint is always the operator's: a probe passes only once the dataset is loaded |

Test rows: `internal/serving/probes_test.go` (`TestProbeTimings`, `TestServingProgressDeadlineSeconds`,
`TestBuildServingDeploymentCarriesTheProbeSettings`, `TestStartupWindowRuleRepeatsTheDefaults`); updated pins in `pod_spec_test.go`,
`deployment_test.go`, `handler_test.go`. Envtest rows in `osrmdeployment_api_test.go`: each field at
min and max accepted, min − 1 and max + 1 rejected; the 24 h startup rule with unset fields at
their defaults; a timeout above the period accepted; an edit accepted.

## Compatibility and rollout

**The operator upgrade rolls every serving pod of every OSRMDeployment that keeps the startup
default.** The startup threshold is part of the pod template. The new manager reconciles every
OSRMDeployment when it starts and applies the template with threshold 450 instead of 1200. A new
template is a rolling update: one new pod at a time (`maxSurge` 1, `maxUnavailable` 0), each
restoring its disk and loading the whole dataset, while the old pods keep serving. It happens once.
The deadline change alone would not roll (it is not in the pod template), and the readiness and
liveness probes are unchanged. Proven on Kind (see [Verification record](#verification-record)).

**A dataset that takes more than 15 minutes to load must get a longer window before the new
manager runs.** Otherwise that roll never finishes: each new pod is restarted after 15 minutes,
starts the load again, and after 20 minutes the rollout is given up on. The old pods keep serving.
To keep today's 40-minute window and avoid the roll entirely:

1. Apply the new OSRMDeployment CRD on its own (for example
   `kubectl apply --server-side -f config/crd/bases/osrm.juliorenner_osrmdeployments.yaml` from the
   new release). The old CRD does not know the field and drops it.
2. Set `spec.serving.probes.startup.failureThreshold: 1200` on those OSRMDeployments. With the
   default period that is today's exact template: nothing rolls.
3. Upgrade the operator.

Step 1 with a Helm install is not verified: `helm upgrade` applies the CRD and the manager in one
release, so the CRD must still go first by hand.

**If the roll stalls anyway** (not raised in time): raise the threshold. The new template starts
a new rollout. Until then, a pre-existing issue shows: the operator reads the stalled roll as a
failed swap of the served dataset onto itself. It emits one `SwapReverted` warning event and writes
`status.datasetSwap` naming the served dataset, while `Ready` and `DatasetUpToDate` stay True. Seen
in a unit-level run, not on Kind; it is not changed here.

**The default rollout deadline shrinks from 45 to 20 minutes.** That deadline covers everything
before a new pod is available: the wait for a node (a scale-up of the node pool), the wait for its
restored disk, the image pull, and the load. The 5-minute margin was sized for the first three on a
ready cluster. A healthy swap that waits too long for a node is now given up on sooner. With the
swap retry (proposal 0010) on (`spec.swapRetry.limit` above 0; default 3), it is marked
`SwapRetryPending` and retried after `spec.swapRetry.interval`, reusing the built dataset, until the
limit is used up: no rebuild, and the old pods serve throughout. With `limit: 0` the first failure
is final. A deployment whose nodes
are slow to arrive raises the startup threshold.

**Readiness and liveness**: same values as before, now written explicitly. Startup's
`timeoutSeconds: 1` is the Kubernetes default, now written explicitly; the stored template does
not change from it.

## Alternatives considered

| Alternative | Why not |
| --- | --- |
| One duration per probe (`startup.timeout: 15m`) with the period and threshold derived | The owner prefers the Kubernetes field names users already know. It was the first design of this proposal |
| `corev1.Probe` as the field type | It lets a user set the handler, so a probe could pass before the dataset is loaded |
| Defaults in the CRD schema | One struct type cannot carry three default sets, and a nested default does not apply when its parent is absent |
| Keep the 40-minute default | A small region would wait 45 minutes to learn a rollout is broken; a large one may still need more. The owner chose 15 minutes and an explicit field |
| A rule that `timeoutSeconds` must not exceed `periodSeconds` | Kubernetes has no such rule; the operator would reject what the platform accepts |
| A separate scheduling margin field | Not needed to ship the probes; listed as an open question |

## Impact on earlier proposals and the ADRs

| Document | Change |
| --- | --- |
| Proposal 0006 | Open question 3 is settled here. Its "40-minute startup window" text describes the old default; the window is now 15 minutes by default and settable |
| Proposal 0010 | No rule changes. A shorter default deadline makes a slow-scheduling swap fail, and so retry, sooner |
| ADR-0011 | None: the probes are part of the serving Deployment's applied template, as before |
| ADR-0005, ADR-0006 | None: no new pod field outside the probes, no new RBAC |

## Open questions and future work

- **A separate, longer margin for scheduling and disk waits.** Today one deadline covers both the
  wait before the container starts and the load. A deployment on an autoscaled node pool may want
  a long wait for a node without a long window for a stuck load. Not built.
- A stalled roll of the served dataset is recorded as a failed swap of that dataset onto itself
  (see [Compatibility](#compatibility-and-rollout)). Pre-existing; a separate fix.

## Verification record

Kind (single node, Kubernetes v1.37.0), `europe/monaco` `261225`, 2026-12-26.

| Case | What happened | Result |
| --- | --- | --- |
| Upgrade, default | operator from `main` (startup 2 × 1200, deadline 2700), then this branch | new ReplicaSet and pod; startup `2x450`, deadline 1200; readiness `10x3/2`, liveness `10x30/5` unchanged |
| Upgrade, pinned | new CRD applied first, `startup.failureThreshold: 1200` set, then this branch | same ReplicaSet and pod, `generation` 1: no roll; startup `2x1200`, deadline 2700 |
| Override each probe | startup `3 × 400`, readiness timeout 4, liveness `20 × 15` | template `3x400/1`, `10x3/4`, `20x15/5`, deadline 1500; a new ReplicaSet and pod |
| Remove the overrides | `probes: null` | back to the defaults and deadline 1200 |
| Invalid values | liveness period 0; readiness threshold 43201; startup period 300 alone | each rejected at admission with its message |
| Timeout above period | a Pod with liveness period 5, timeout 10, server dry run | accepted by the API server |
| RBAC | manager log, whole run | no `forbidden` |

The Kind run predates counting `timeoutSeconds` in the window (a review fix). With the default
timeout of 1 s below every period, the values above are unchanged by it; the timeout case is
covered by `TestServingProgressDeadlineSeconds` and the envtest rows.
