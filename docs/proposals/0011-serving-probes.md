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
- **The startup window is `periodSeconds` × `failureThreshold`.** In heap load mode the port is
  closed while the dataset loads, so each check is refused at once. A longer `timeoutSeconds` only
  stretches checks that hang, as they can with `loadMode: mmap`, where the port opens almost at
  once.
- **The progress deadline stays derived**: the longest the startup checks can run (the longer of
  `periodSeconds` and `timeoutSeconds`, × `failureThreshold`) + 300 s. The default deadline goes
  from 45 to **20 minutes** without progress.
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
  noticed: the progress deadline is the window plus 5 minutes (with the default timeout).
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
| startup: the longer of `periodSeconds` and `timeoutSeconds`, × `failureThreshold` | at most 86400 (24 h); an unset field counts at its default (2, 1, 450) | threshold `43201`; period `193` alone (193 × 450); timeout `193` alone | threshold `43200`; period `192` alone; timeout `192` alone; `startup: {}` |

Why these bounds:

- **1 minimum**: what Kubernetes itself requires of each field.
- **300 s for period and timeout**: a check less often than every 5 minutes is not a health check.
- **43200 threshold**: 24 h at the 2 s default period, the longest window the product rule allows.
- **24 h for the startup checks**: a load longer than a day is a broken disk, not a large dataset,
  and a stuck rollout should not go unseen for longer. It keeps the deadline (at most 86700 s) far
  inside an int32, so the code needs no overflow cap.
- **No rule on `timeoutSeconds` against `periodSeconds`.** Kubernetes accepts a timeout above the
  period (checked on the API server). So the operator does not add a rule.

How `timeoutSeconds` counts. The kubelet starts a check every `periodSeconds`. A check that is
still running when the next one is due delays it; the next one then starts at once.

| Check | Time per failed check | Window |
| --- | --- | --- |
| Refused (heap load mode: the port is closed while the dataset loads) | `periodSeconds` | `periodSeconds` × `failureThreshold` |
| Hangs until its timeout (can happen with `loadMode: mmap`: the port opens almost at once) | the longer of `periodSeconds` and `timeoutSeconds` | at most that × `failureThreshold` |

Example: period 2, timeout 10, threshold 180. A heap-mode pod that is still loading is restarted after about
6 minutes, not 30. The deadline and the 24 h rule use the upper bound (30 minutes), so a slow but
healthy load is never cut short by the deadline.

Why defaults in code and not in the schema: one struct type serves three probes with three default
sets, and a schema default on a nested optional object does not apply when its parent is absent.
The defaults are stated in each field's CRD description. The 24 h rule sits on the `startup`
field and repeats the three startup defaults, because a rule cannot read them;
`TestStartupWindowRuleRepeatsTheDefaults` compares the whole generated rule with one built from
the code's defaults. The rule uses `.max()` on a list, from the Kubernetes CEL list library; the
CRD already needs a newer library (`quantity()`), so it adds no new version floor.

## Rules

| # | Rule | Where | Pinned by |
| --- | --- | --- | --- |
| 1 | Each probe field the spec sets replaces that field's default; the others keep theirs | `serving.probeTiming.overriddenBy` | `TestProbeTiming` |
| 2 | Defaults: startup 2 / 1 / 450, readiness 10 / 2 / 3, liveness 10 / 5 / 30 (period / timeout / threshold) | `serving.default*ProbeTiming` | `TestProbeTiming`, `TestBuildServingDeploymentProbeTiming` |
| 3 | `progressDeadlineSeconds` = startup threshold × the longer of period and timeout + 300 | `serving.servingProgressDeadlineSeconds`, `serving.longestStartupWindowSeconds` | `TestServingProgressDeadlineSeconds`, `TestBuildServingDeploymentRolloutMechanics` |
| 4 | Readiness and liveness never move the deadline | same | `TestServingProgressDeadlineSeconds` |
| 5 | The pod template and the Deployment carry the resolved values on every pass | `servingContainer`, `BuildServingDeployment` | `TestBuildServingDeploymentProbeTiming`, `TestBuildServingDeploymentRolloutMechanics` |
| 6 | An edit of `spec.serving.probes` that changes a resulting value changes the pod template, so it rolls every serving pod; it never rebuilds or swaps the dataset. Setting a field to its default changes nothing | Kubernetes, the normal serving apply | Kind only: runbook section 4k, case b |

**What a restart does (rule 6 and the field docs).** A pod that fails its startup probe is
restarted, and the load begins again from the start. A window shorter than the load never
succeeds. The progress deadline counts time without progress: each pod that becomes available
starts it again, a pod restart does not. So it gives up on one stalled pod, not on the whole roll.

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
  T --> D[Deployment: progressDeadlineSeconds = longest startup checks + 300]
```

## Contract

| # | Invariant |
| --- | --- |
| I-P1 | `progressDeadlineSeconds` is always derived from the startup probe in the same pod template; there is no way to set one without the other |
| I-P2 | With `spec.serving.probes` unset, readiness and liveness are exactly the values before this proposal (`TestBuildServingDeploymentProbeTiming`, row "defaults") |
| I-P3 | The probe endpoint is always the operator's: a probe passes only once the dataset is loaded (`TestBuildServingDeploymentProbes`) |

Test rows:

| File | Tests |
| --- | --- |
| `internal/serving/probes_test.go` | `TestProbeTiming`, `TestStartupWindowRuleRepeatsTheDefaults` |
| `internal/serving/pod_spec_test.go` | `TestBuildServingDeploymentProbes`, `TestBuildServingDeploymentProbeTiming` |
| `internal/serving/deployment_test.go` | `TestServingProgressDeadlineSeconds`, `TestBuildServingDeploymentRolloutMechanics` |
| `internal/controller/osrmdeployment_api_test.go` (envtest) | each field at min and max accepted, min − 1 and max + 1 rejected; the 24 h rule at each boundary, unset fields at their defaults; `probes: {}` and `startup: {}` accepted; a timeout above the period accepted; an edit accepted |
| `internal/controller/osrmdeployment_controller_test.go` (envtest) | a serving Deployment applied as before the fields (threshold 1200, no `timeoutSeconds`): pinning 1200 leaves its `generation` alone; the default moves it |

## Compatibility and rollout

**The operator upgrade rolls every serving pod of every OSRMDeployment that keeps the startup
default.** It happens once.

| What changes | In the pod template? | Rolls the pods? |
| --- | --- | --- |
| Startup threshold 1200 → 450 | yes | yes |
| Progress deadline 2700 → 1200 | no | no |
| Startup `timeoutSeconds: 1`, now written | yes, but equal to the stored default | no |
| Readiness and liveness | no change | no |

The new manager reconciles every OSRMDeployment when it starts. A new template is a rolling update:
one new pod at a time (`maxSurge` 1, `maxUnavailable` 0). Each new pod restores its disk and loads
the whole dataset. The old pods keep serving.

**A dataset that takes more than 15 minutes to load must get a longer window before the new
manager runs.** Otherwise each new pod is restarted after 15 minutes and starts the load again.
After 20 minutes without progress the rollout is given up on. The old pods keep serving.

To keep today's 40-minute window and avoid the roll:

| Step | kustomize install | Helm install |
| --- | --- | --- |
| 1. Apply the new OSRMDeployment CRD on its own. The old CRD does not know the field and drops it | `kubectl apply --server-side -f config/crd/bases/osrm.juliorenner_osrmdeployments.yaml` from the new release | `helm get values <release> -o yaml > values.yaml`, then `helm template <release> <new chart> -f values.yaml --show-only templates/crd/osrmdeployments.osrm.juliorenner.yaml \| kubectl apply --server-side --field-manager=helm -f -` |
| 2. Set `spec.serving.probes.startup.failureThreshold: 1200` on those OSRMDeployments | same | same |
| 3. Upgrade the operator | `make deploy` / the install bundle | `helm upgrade` |

With the default period, 1200 gives today's exact template: nothing rolls.

Helm notes:

- Render with the release's own name and values: the output depends on them. With
  `crd.enabled=false` the render is empty, because the release does not own the CRDs: apply the
  new CRD the way you manage it, for example with the kustomize command.
- Do the three steps back to back. The hand-applied CRD loses Helm's ownership label and
  annotations (`app.kubernetes.io/managed-by`, `meta.helm.sh/release-*`) until the `helm upgrade`
  in step 3 puts them back.
- The field manager must be `helm`. Verified with Helm v4.3 on a release installed by Helm 4
  (server-side apply). On a release installed by Helm 3, add `--force-conflicts` if the apply
  reports a conflict; a client-side `helm upgrade` does not conflict. (In Helm 4, `helm upgrade`
  keeps the apply method of the release's previous revision.)
- If the CRD was already applied under another manager (for example `kubectl` with
  `--force-conflicts`), a `helm upgrade` that changes the CRD fails with a conflict on
  `.spec.versions`. Run that upgrade once with `helm upgrade --force-conflicts`; later upgrades
  pass without it.

**If the roll stalls anyway** (not raised in time): raise the threshold. The new template starts
a new rollout. Until then, a pre-existing issue shows: the operator reads the stalled roll as a
failed swap of the served dataset onto itself. It emits one `SwapReverted` warning event and writes
`status.datasetSwap` naming the served dataset, while `Ready` and `DatasetUpToDate` stay True. Seen
in a unit-level run, not on Kind; it is not changed here.

**The default progress deadline shrinks from 45 to 20 minutes.** It is time without progress. Each
pod that becomes available starts it again, so it applies to one stalled pod, not to the whole
roll. For one new pod it covers everything before that pod is available:

- the wait for a node (a scale-up of the node pool);
- the wait for its restored disk and the image pull;
- the load.

The 5-minute margin was sized for the first two on a ready cluster. So a healthy swap that waits
long for a node is now given up on sooner. What happens then depends on the swap retry (proposal
0010):

| `spec.swapRetry.limit` | Result |
| --- | --- |
| above 0 (default 3) | `SwapRetryPending`, retried after `spec.swapRetry.interval` with the built dataset, until the limit is used up. No rebuild; the old pods serve throughout |
| 0 | the first failure is final |

A deployment whose nodes are slow to arrive raises the startup threshold.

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

Kind (single node, Kubernetes v1.37.0), Helm v4.3, `europe/monaco` `261225`, 2026-12-26. Operator image built
from commit `0e76756`; later commits change only tests and docs.

| Case | What happened | Result |
| --- | --- | --- |
| Upgrade, default (kustomize) | operator from `main` (startup 2 × 1200, deadline 2700), then this branch | new ReplicaSet and pod; startup `2x450`, deadline 1200; readiness `10x3/2`, liveness `10x30/5` unchanged |
| Upgrade, pinned (kustomize) | new CRD applied first, `startup.failureThreshold: 1200` set, then this branch | same ReplicaSet and pod UID, `generation` 1: no roll; startup `2x1200`, deadline 2700 |
| Upgrade, plain `helm upgrade` | published chart `0.4.0`, then this branch's chart | the CRD is upgraded with the release; both OSRMDeployments roll once to `2x450`, deadline 1200 |
| Upgrade, pinned (Helm) | after `helm rollback` to `0.4.0`: new CRD rendered from the chart and applied with `--force-conflicts`, threshold pinned to 1200, then `helm upgrade` | pinned: same pod UID, `generation` unchanged, `2x1200`, 2700. Unpinned: rolled to `2x450`, 1200 |
| Helm, the three steps as written | published `0.4.0` installed by Helm v4.3, one OSRMDeployment Ready; CRD rendered with the release's name and values (`helm get values`), applied with `--field-manager=helm`; threshold pinned to 1200; `helm upgrade` to this branch's chart (operator image built from `29d5dd4`); then a second `helm upgrade` that changes the CRD | same pod UID, `generation` 1, `2x1200`, deadline 2700. Both upgrades pass. After step 1 the CRD had no `managed-by` label or `meta.helm.sh/release-*` annotations; after step 3 they were back |
| Helm CRD ownership | CRD applied with `--force-conflicts` under `kubectl`, then `helm upgrade` changing the CRD | fails (`conflict with "kubectl": .spec.versions`); `helm upgrade --force-conflicts` passes, and the next upgrade passes without it |
| Helm, client-side release | `0.4.0` installed with `--server-side=false` (CRDs only, as a Helm 3 release would be) | the `--field-manager=helm` apply conflicts; with `--force-conflicts` it applies; the next `helm upgrade` (client-side) and a CRD-changing one both pass |
| Override each probe | startup `3 × 400`, readiness timeout 4, liveness `20 × 15` | template `3x400/1`, `10x3/4`, `20x15/5`, deadline 1500; a new ReplicaSet and pod |
| Long startup checks | startup period 193 and timeout 193, threshold 400 | accepted (193 × 400 ≤ 86400); deadline 77500 = 193 × 400 + 300. A timeout above the period moving the deadline is covered by unit rows only (2550, 1300) |
| Invalid values | liveness period 0; readiness threshold 43201; startup period 300 or timeout 300 (× 400) | each rejected at admission with its message |
| A field set to its default | startup period 2, readiness timeout 2 on the pinned deployment | `generation` unchanged, no roll |
| Remove the overrides | `probes: null` | back to the defaults and deadline 1200 |
| Startup window, refused checks | a Pod with a closed port, startup period 2, timeout 10, threshold 15 | restarted 30 s after it started (2 × 15), not 150 s |
| Startup window, hanging checks | the same probe against a port that accepts and never answers | restarted about 155 s after it started (10 × 15) |
| osrm-routed while loading | a real serving pod's startup probe | `connect: connection refused` until loaded |
| RBAC | both manager logs, whole run | no `forbidden` |
