# Proposal 0006 — Production config surface

|                          |                                                                                              |
| ------------------------ | -------------------------------------------------------------------------------------------- |
| **Status**               | Provisional (draft for discussion)                                                           |
| **Authors**              | @juliorenner                                                                                 |
| **Created**              | 2026-10-19                                                                                   |
| **Supersedes (in part)** | [Proposal 0003](./0003-osrmdeployment-api.md) — its reserved "new serving knobs (HPA, PDB, placement)" note, and the `spec.serving.replicas` CRD default it shipped |
| **Tracking issue**       | [#20](https://github.com/juliorenner/osrm-operator/issues/20)                                |

> This is the design of record for the OSRMDeployment production config surface: how many pods run,
> how they are placed, and how they survive disruption. Proposal 0003 reserved this ground — "new
> serving knobs (HPA, PDB, placement) land under `spec.serving`" — and left it unspecified.

## Summary

- `spec.serving` gains four fields: `autoscaling`, `disruptionBudget`, `affinity`,
  `priorityClassName`.
- Pod count is **one choice, two optional fields**: a fixed `replicas`, or `autoscaling`. Setting
  both is rejected.
- `autoscaling` present means the operator owns one `autoscaling/v2` HorizontalPodAutoscaler. There
  is no mode enum; bringing a third-party autoscaler is future work that can be added without a
  break.
- Autoscaling scales on **CPU only**. OSRM memory is a step function of the dataset, not of load, so
  scaling on memory is wrong here.
- `spec.serving.replicas` loses its CRD default of `1`. Only an optional field can be "unset", and
  "unset" is what makes `replicas` + `autoscaling` rejectable instead of silently contradictory.
- The operator stops asserting `.spec.replicas` while the HPA owns it. That handover is ordered, not
  instant: dropping the field with no other owner resets it to `1` (verified), which would be a
  capacity cliff on a live deployment.
- Serving pods get a **soft** host anti-affinity by default. Two same-region pods on one node cost
  2× memory with no sharing in this architecture, so they are worth separating — but a **hard**
  anti-affinity is deliberately not the default: it would deadlock every dataset swap, and
  production measurements show a correctly sized memory request already separates them.
- Memory sizing is **documented, not derived.** Measured per-region figures from a real seven-region
  deployment are recorded as guidance; auto-deriving a request from the dataset size is an open
  question, because the measurements do not support any single multiplier.
- No new conditions. Two new `Ready` reasons for foreign-object conflicts.
- This proposal also **backfills** the fields that already shipped under 0003 (`replicas`,
  `resources`, `nodeSelector`, `tolerations`) so the whole surface is documented in one place.

## Table of contents

- [Motivation](#motivation)
- [Goals and non-goals](#goals-and-non-goals)
- [API](#api)
- [Rules](#rules)
- [Why HPA and not VPA](#why-hpa-and-not-vpa)
- [Placement and memory sizing](#placement-and-memory-sizing)
- [Replica ownership handover](#replica-ownership-handover)
- [Status and reporting](#status-and-reporting)
- [The reconcile pass](#the-reconcile-pass)
- [Contract](#contract)
- [Compatibility and rollout](#compatibility-and-rollout)
- [Alternatives considered](#alternatives-considered)
- [Impact on earlier proposals and the ADRs](#impact-on-earlier-proposals-and-the-adrs)
- [Open questions and future work](#open-questions-and-future-work)
- [Verification record](#verification-record)

## Motivation

Slice 1 shipped a serving Deployment with a fixed replica count, compute resources, a node selector,
and tolerations. That is enough to serve traffic. It is not enough to run in production:

1. **Traffic varies, the pod count does not.** Every `/route` and `/table` call is a CPU-bound graph
   search. A fixed count is either wasteful at night or short at peak.
2. **A node drain can take routing down.** Nothing stops the cluster from evicting every serving pod
   at once.
3. **Placement is coarse.** `nodeSelector` is an AND of equality matches. It cannot express "spread
   across zones", "prefer the memory-optimised pool", or "not next to another OSRM pod".
4. **Everything is equally evictable.** Under node pressure the kubelet has no reason to prefer a
   routing pod over a batch job.

Note one asymmetry, because it shapes the design: **a user-owned VPA already works today.** The
operator emits a `resources` field only when `spec.serving.resources` is set
(`internal/serving/kubernetes.go:198`, `:221-232`), so leaving it unset leaves the field free for
another manager. Vertical scaling needs no operator work.

Horizontal scaling is the one that is blocked. The operator asserts `.spec.replicas` on every apply
under `osrm-operator-serving` with `ForceOwnership` (`internal/serving/kubernetes.go:161,167` and
`:81-86`), so nothing else can drive the pod count — an HPA would be overwritten on every reconcile.
That is why this proposal spends its surface here.

## Goals and non-goals

**Goals**

- Make the pod count tunable: fixed, or autoscaled on CPU.
- Make serving pods survivable: a disruption budget and a priority class.
- Make placement expressive: full pod affinity/anti-affinity.
- Keep every field vendor-neutral. No cloud, company, or ingress coupling.
- Keep all of it serving-config class: an edit rolls pods in place, never a rebuild or dataset swap.

**Non-goals**

- Autoscaling on anything but CPU. Memory is excluded by design; see
  [Why HPA and not VPA](#why-hpa-and-not-vpa).
- Third-party autoscalers (KEDA, custom or external metrics). Future work, and additive — see
  [Open questions](#open-questions-and-future-work).
- Tuning the autoscaler. HPA `behavior` (scale-up/scale-down policies) is not surfaced.
- A hard anti-affinity, or a derived memory request. Both stay the user's to set; see
  [Placement and memory sizing](#placement-and-memory-sizing).
- Creating cluster-scoped objects. The operator never creates a PriorityClass.
- Probes. Proposal 0003 reserved `spec.serving` probes; they stay reserved.
- Vertical autoscaling as operator API surface. It already works by omission; see Motivation.

**Anti-goals** — outcomes that would mean this failed even if it shipped:

- Enabling autoscaling drops a live deployment to one pod.
- A `kubectl get osrmdeployment` that cannot tell you what drives the pod count.
- An HPA that sits at `<unknown>` forever because nothing required a CPU request.

## API

```yaml
apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDeployment
metadata:
  name: europe-car
spec:
  dataset:
    region: europe/monaco
    profile: car
    backendVersion: v6.0.0
  serving:
    # ---- pod count: `replicas` or `autoscaling`, never both ----
    autoscaling:
      minReplicas: 2
      maxReplicas: 10
      targetCPUUtilizationPercentage: 70  # default 70

    # ---- shipped in Slice 1, documented here ----
    resources:
      requests: {cpu: "2", memory: 6Gi}   # cpu request is REQUIRED under autoscaling;
                                          # size memory per the sizing guidance — it is
                                          # what keeps two same-region pods off one node
      limits: {memory: 8Gi}
    nodeSelector:
      cloud.google.com/machine-family: n2d
    tolerations:
      - {key: routing, operator: Equal, value: "true", effect: NoSchedule}

    # ---- new in 0006 ----
    disruptionBudget:
      minAvailable: 1                     # or maxUnavailable, never both
    priorityClassName: routing-critical
    # declaring podAntiAffinity replaces the soft host-level default (rule 12);
    # omit this block entirely to keep it
    affinity:
      podAntiAffinity:
        preferredDuringSchedulingIgnoredDuringExecution:
          - weight: 100
            podAffinityTerm:
              topologyKey: topology.kubernetes.io/zone
              labelSelector:
                matchLabels: {app.kubernetes.io/name: osrm}
  storage:
    storageClassName: standard-rwo
    size: 10Gi
```

A fixed count is the other half of the same choice — the two fields are alternatives, so neither is
required and setting both is an error:

```yaml
  serving:
    replicas: 3        # and no `autoscaling` block
```

### Validation

| Field | Rule | Rejected examples | Accepted examples |
| --- | --- | --- | --- |
| `spec.serving.replicas` | optional; minimum 1; **CRD default `1` removed**; must not be set together with `autoscaling` | `0`; `3` alongside an `autoscaling` block | unset, `1`, `8` |
| `spec.serving.autoscaling` | optional; must not be set together with `replicas` | present alongside `replicas` | unset; present alone |
| `.minReplicas` | required in the group; minimum 1 | `0`, unset | `2` |
| `.maxReplicas` | required in the group; minimum 1; not below `minReplicas` | `maxReplicas: 2` with `minReplicas: 5` | `10` |
| `.targetCPUUtilizationPercentage` | optional; 1–100; default 70 | `0`, `150` | `70` |
| autoscaling needs a CPU request | CEL: `autoscaling` requires `spec.serving.resources.requests.cpu` | `autoscaling` with no `resources.requests.cpu` | `autoscaling` + `requests.cpu: "2"` |
| `spec.serving.disruptionBudget` | optional; **exactly one** of `minAvailable` / `maxUnavailable` | both set; neither set | `minAvailable: 1`; `maxUnavailable: "25%"` |
| `.minAvailable` / `.maxUnavailable` | int-or-string; a percentage must match `^[0-9]{1,3}%$` and be 0–100 | `"25 %"`, `"120%"`, `-1` | `1`, `"25%"` |
| `spec.serving.priorityClassName` | optional; max 253 chars; DNS subdomain pattern | `Bad_Name`, `""` | `routing-critical`, `system-cluster-critical` |
| `spec.serving.affinity` | optional; `corev1.Affinity` pass-through, no added validation. Leaving `podAntiAffinity` unset gets the soft host anti-affinity default (rule 11) | | any valid affinity |

The CPU-request rule is the one that is easy to miss. An HPA's CPU utilisation target is a
percentage **of the container's CPU request**. With no request there is nothing to take a percentage
of, the HPA reports `<unknown>`, and it never scales. Rejecting that combination at admission turns a
silent non-event into an error message.

## Rules

Numbered, one line each.

1. `spec.serving.replicas` and `spec.serving.autoscaling` are mutually exclusive.
2. Neither set — the operator asserts `1` replica. This is the pre-0006 behaviour, unchanged.
3. `replicas: N` — the operator asserts `N`.
4. `autoscaling` set — the operator asserts no `.spec.replicas`, except during handover (rule 6).
5. `autoscaling` set — the operator owns one `autoscaling/v2` HorizontalPodAutoscaler whose
   `scaleTargetRef` is the serving Deployment, with `minReplicas`, `maxReplicas`, and a single
   `Resource` metric on `cpu` at `Utilization: targetCPUUtilizationPercentage`.
6. **Handover.** On the pass that first adds `autoscaling` the operator keeps asserting the *live*
   replica count and creates the HPA. It omits `replicas` only once the HPA it owns reports
   `status.desiredReplicas`.
7. Removing `autoscaling` deletes the owned HPA on the same pass that resumes asserting `replicas`.
8. Autoscaling scales on CPU only. Memory is excluded by design, not by omission.
9. `disruptionBudget` set — the operator owns one `policy/v1` PodDisruptionBudget selecting the
   serving pods. Removing the field deletes it.
10. `affinity` and `priorityClassName` are pass-through onto the pod template.
11. When `spec.serving.affinity` declares no `podAntiAffinity`, the operator adds a **preferred**
    pod anti-affinity on `kubernetes.io/hostname`, weight 100, whose selector matches only this
    OSRMDeployment's serving pods.
12. A user-declared `podAntiAffinity` is used as given, with nothing added. The injection is
    per-section: declaring `nodeAffinity` alone does not cost the anti-affinity default.
13. The operator adds no **required** anti-affinity and derives no memory request. Both are the
    user's to set; see [Placement and memory sizing](#placement-and-memory-sizing).
14. The operator never creates a PriorityClass. An unknown name fails pod admission, and the cause
    appears on the serving Deployment.
15. Every field in `spec.serving` stays **serving-config** class: an edit rolls the Deployment in
    place and never triggers a rebuild, an upstream check, or a dataset swap.

### Why the operator owns the HPA and the PDB but not the PriorityClass

The test is **does ownership collide?**, not "is it a separate object?".

| Object | Owned? | Why |
| --- | --- | --- |
| HorizontalPodAutoscaler | yes | It is the only way to resolve the `.spec.replicas` conflict, and one field group keeps the intent visible in the CR |
| PodDisruptionBudget | yes | Its selector is the operator's generated pod labels; nothing collides, and the user would otherwise have to guess them |
| PriorityClass | no | Cluster-scoped, shared across workloads, and the platform's to define |
| Ingress / Gateway / DNS / TLS | no | Permanently out of scope per ADR-0010 |

## Why HPA and not VPA

The question came up directly, and the answer is not preference.

| | Driven by | Varies with traffic? | Right tool |
| --- | --- | --- | --- |
| CPU | request rate; each call is a graph search | yes | horizontal |
| Memory | the compiled dataset for the region | no — a step function of the data | sizing, set once |

Three further reasons against reaching for VPA first:

1. **Resizing is expensive here.** VPA's classic mode evicts the pod. In this operator a new serving
   pod restores its own VolumeSnapshot into a generic ephemeral volume and loads a multi-GB graph,
   so eviction-to-resize costs minutes of capacity and burns a snapshot restore against the
   per-snapshot/zone/hour cloud cap already recorded in proposal 0003.
2. **VPA learns from history; a dataset swap steps the baseline.** A new date or a wider extract
   moves the footprint abruptly, which is exactly when a reactive resize is least welcome.
3. **VPA and HPA collide on CPU** when both drive it.

And VPA needs nothing from us: leave `spec.serving.resources` unset and the operator asserts no
`resources` field, so a user-owned VPA can own it.

## Placement and memory sizing

Two serving pods for the same region on one node cost **2× the memory, with no sharing**. That is
worse here than general OSRM advice suggests, and it is a consequence of this operator's design, not
an accident.

The usual way to run many `osrm-routed` workers cheaply is to pre-load the graph with
`osrm-datastore` into a POSIX shared-memory segment and start each worker with `--shared-memory`, so
N workers map one copy. That needs `hostIPC: true` and a `hostPath` mount of `/dev/shm`. This
operator forgoes every part of it:

| Requirement for sharing | This operator |
| --- | --- |
| `osrm-datastore` pre-load | not used |
| `--shared-memory` / `--memory_file` | rejected by the `extraArgs` validation |
| `hostIPC: true` + `hostPath` `/dev/shm` | would violate the ADR-0005 pod-security baseline |
| one shared copy of the data | **snapshot-per-pod** — each pod restores its own ephemeral volume |

So neither load mode shares: `heap` gives each pod its own resident copy, and `mmap` maps a
*distinct* volume per pod, so the page cache holds one copy per pod rather than one per node.

### What production actually looks like

Measured on a live seven-region deployment (not this operator — a hand-rolled deployment of the same
workload), 2026-11-04. `max` of `container_memory_working_set_bytes` per region, against the
configured memory request:

| Region | Memory request | Peak working set | Request ÷ peak |
| --- | --- | --- | --- |
| central-america | 2 GiB | 1.84 GiB | 1.09 |
| australia-oceania | 2.5 GiB | 2.27 GiB | 1.10 |
| south-america | 15 GiB | 14.32 GiB | 1.05 |
| africa | 26 GiB | 19.02 GiB | 1.37 |
| europe | 42 GiB | 39.81 GiB | 1.06 |
| north-america | 45 GiB | 40.45 GiB | 1.11 |
| asia | 57 GiB | 53.94 GiB | 1.06 |

Two facts follow, and they decide the placement design.

**1. A right-sized request already separates same-region pods.** Across ~97 pods there was no node
with two pods of the *same* region, while 8 nodes carried two or three pods of *different* regions
(for example `asia` 57 GiB + `australia-oceania` 2.5 GiB, and `africa` 26 GiB +
`north-america` 45 GiB). Per-node OSRM requests topped out near 70 GiB, so a second `asia` pod — a
further 57 GiB — cannot fit anywhere, whatever the affinity rules say. The arithmetic does the work.

**2. Different-region co-location is good and must stay possible.** Those 2–3 pods per node are how
the cluster is bin-packed. A rule that forbade *any* two OSRM pods from sharing a node would waste a
large amount of capacity, so the anti-affinity has to select only this deployment's own pods.

### The decision

- The operator adds a **soft** (`preferred`, weight 100) pod anti-affinity on
  `kubernetes.io/hostname`, selecting only this OSRMDeployment's serving pods. It spreads whenever
  there is room and never blocks scheduling.
- The operator adds **no hard rule**, and does not derive a memory request. Sizing guidance is
  documented in the runbook using the table above; the user sets `resources.requests.memory`.
- A hard rule stays available through the `affinity` pass-through for anyone who wants it, with the
  preconditions in [Alternatives](#alternatives-considered).

The two mechanisms cover different failures, which is why neither replaces the other:

| Failure | Prevented by |
| --- | --- |
| OOMKill from 2× footprint on an undersized node | a correctly sized memory request |
| Losing two replicas when one node goes | the soft anti-affinity, plus the PDB |
| Neither, on a node genuinely large enough for both | nothing needed — co-location is harmless |

## Replica ownership handover

This is the sharp edge of the design, so it is specified rather than assumed. Both halves were
checked on a live API server; see the [Verification record](#verification-record).

**The hazard.** Server-side apply removes a field that the applier stops asserting. With no other
manager owning `.spec.replicas`, the API server falls back to the field's default — `1`. Measured:
a Deployment at `replicas: 5` applied again without the field went to **1**. On a deployment serving
six pods under load, that is a capacity cliff.

**The fix.** A second owner preserves the value. Measured: after the scale subresource set `7`, the
operator's apply without `replicas` left it at **7**, with `managedFields` showing the other manager
owning `f:replicas` under subresource `scale`. An HPA scales through that same subresource.

So ordering is load-bearing: **create the HPA, let it take the field, then stop asserting it.**

```mermaid
stateDiagram-v2
  [*] --> OperatorOwned : no autoscaling
  OperatorOwned --> HandingOver : autoscaling added, HPA created
  HandingOver --> HpaOwned : owned HPA reports desiredReplicas
  HandingOver --> OperatorOwned : autoscaling removed before handover
  HpaOwned --> HpaOwned : min, max or target edited
  HpaOwned --> OperatorOwned : autoscaling removed, HPA deleted same pass
```

`OperatorOwned` asserts `replicas`. `HandingOver` asserts the live count. `HpaOwned` asserts
nothing.

## Status and reporting

No new conditions. `Ready` keeps meaning "serving traffic" (ADR-0001), and a healthy deployment
whose HPA cannot read metrics is still serving. Two new reasons, both matching the existing
`DeploymentConflict` / `ServiceConflict` pattern — terminal until corrected, re-checked on
`terminalRequeueAfter`:

| Condition | Status | Reason | Meaning |
| --- | --- | --- | --- |
| `Ready` | False | `AutoscalerConflict` | An HPA with the generated name exists and is not controlled by this OSRMDeployment |
| `Ready` | False | `DisruptionBudgetConflict` | A PDB with the generated name exists and is not controlled by this OSRMDeployment |

Both reasons emit a Warning event, like the conflicts already do. Events stay Warning-only.

**Where autoscaler health is diagnosed.** On the HPA itself. Its `ScalingActive`, `AbleToScale`, and
`ScalingLimited` conditions already say whether metrics are readable and whether a bound is being
hit; copying them onto the OSRMDeployment would duplicate a surface that `kubectl describe hpa`
presents better. A missing CPU request — the common cause of `ScalingActive=False` — is rejected at
admission instead.

## The reconcile pass

No new step. The HPA and the PDB are serving resources, so they belong to the serving handler that
step 3 already calls (ADR-0013: one step, one handler).

```mermaid
flowchart TB
  A[Step 3: serving handler] --> B[Service: guard then apply]
  B --> C{autoscaling set?}
  C -->|no| D[Delete an owned HPA, if any]
  D --> E[Payload asserts replicas]
  C -->|yes| F[HPA: guard then apply]
  F --> G{owned HPA reports desiredReplicas?}
  G -->|no| H[Payload asserts the live count]
  G -->|yes| I[Payload omits replicas]
  E --> K[Deployment: guard then apply]
  H --> K
  I --> K
  K --> L{disruptionBudget set?}
  L -->|yes| M[PDB: guard then apply]
  L -->|no| N[Delete an owned PDB, if any]
  M --> O[Outcome to the controller]
  N --> O
```

Each new object follows ADR-0011 unchanged: one `Get`-then-apply path per reconcile,
`metav1.IsControlledBy` guard before the write, `ForceOwnership` only over a verified-owned object,
and a client-go apply configuration as the payload.

## Contract

Invariants, in addition to PR #47's eight and 0005's 9–14:

15. The controller never writes `.spec`, including `.spec.replicas` of its own CR. The replica count
    it asserts on the Deployment is read from `spec.serving` or from the live Deployment, never
    written back.
16. `.spec.replicas` on the serving Deployment has exactly one owner at any time: the operator, or
    the owned HPA. Never neither — that is the reset-to-1 cliff.
17. A pass that omits `replicas` has already observed the owned HPA reporting `desiredReplicas`.
18. The operator owns at most one HPA and at most one PDB per OSRMDeployment, both named
    deterministically from the CR and both carrying its controller owner reference.
19. An HPA or PDB the operator owns is deleted on the pass that stops wanting it. Owner-reference GC
    (ADR-0009) still covers CR deletion; no finalizer is added.
20. No `spec.serving` edit reaches the dataset side: no rebuild, no upstream check, no swap.
21. The anti-affinity default is additive and per-section: it is added only when the user declared
    no `podAntiAffinity`, and no other affinity section is ever read or rewritten.
22. Every anti-affinity term the operator generates is `preferred`, never `required`, and its
    selector matches only this OSRMDeployment's own serving pods — never OSRM pods of another
    region, which must stay free to share a node.
23. The operator writes no `resources` field the user did not ask for. Memory sizing is guidance,
    not behaviour.

Scenario table, in the style of PR #47. Every row becomes a `TestDeploy*` test, written before the
code moves (A = the served dataset, 5m = `terminalRequeueAfter`).

| # | Situation | Replicas asserted | HPA | PDB | Ready | Event | Requeue |
| --- | --- | --- | --- | --- | --- | --- | --- |
| P1 | neither `replicas` nor `autoscaling` | `1` | none | none | T `Ready` | – | – |
| P2 | `replicas: 4` | `4` | none | none | T `Ready` | – | – |
| P3 | `replicas: 4` + `autoscaling` | rejected at admission | – | – | – | – | – |
| P4 | `autoscaling`, nothing served yet | live count | created | – | F `DatasetNotReady` | – | per build |
| P5 | `autoscaling` added while serving 6 pods | `6` (handover) | created | – | T `Ready` | – | – |
| P6 | P5, next pass, HPA reports `desiredReplicas` | omitted | reconciled | – | T `Ready` | – | – |
| P7 | `autoscaling` → `replicas: 4` | `4` | deleted | – | T `Ready` | – | – |
| P8 | `autoscaling` removed, nothing set | `1` | deleted | – | T `Ready` | – | – |
| P9 | `minReplicas`/`maxReplicas`/target edit | omitted | patched | – | T `Ready` | – | – |
| P10 | foreign HPA with the generated name | per prior | conflict | – | F `AutoscalerConflict` | yes | 5m |
| P11 | `autoscaling` with no `resources.requests.cpu` | rejected at admission | – | – | – | – | – |
| P12 | `disruptionBudget: {minAvailable: 1}` | per prior | – | created | T `Ready` | – | – |
| P13 | `disruptionBudget` → `maxUnavailable: "25%"` | per prior | – | patched | T `Ready` | – | – |
| P14 | `disruptionBudget` removed | per prior | – | deleted | T `Ready` | – | – |
| P15 | `disruptionBudget` with both fields | rejected at admission | – | – | – | – | – |
| P16 | foreign PDB with the generated name | per prior | – | conflict | F `DisruptionBudgetConflict` | yes | 5m |
| P17 | `affinity` added | per prior | – | – | rolled, T `Ready` | – | – |
| P18 | `priorityClassName` added | per prior | – | – | rolled, T `Ready` | – | – |
| P19 | `priorityClassName` names a missing class | per prior | – | – | T `Ready`, pods not admitted | – | – |
| P20 | any `spec.serving` edit during `RollingOut` | per prior | – | – | T `Ready`, F `RollingOut` | – | – |
| P21 | pre-0006 CR with `replicas: 1` persisted | `1` | none | none | T `Ready` | – | – (empty status diff) |

Placement and sizing rows, which turn on the pod template rather than on the conditions:

| # | Situation | Pod template gets |
| --- | --- | --- |
| Q1 | no `affinity` set | the soft host anti-affinity, selector scoped to this deployment |
| Q2 | `affinity` with `nodeAffinity` only | that `nodeAffinity`, **plus** the soft anti-affinity default |
| Q3 | `affinity.podAntiAffinity` declared by the user | exactly what the user declared, nothing added |
| Q4 | `affinity.podAntiAffinity` declared as `required` | the user's required rule, unmodified — the operator does not downgrade it |
| Q5 | no `resources` set | no `resources` field at all; no derived request |
| Q6 | `affinity` removed after being set | back to the soft anti-affinity default |

## Compatibility and rollout

**Removing the `replicas` CRD default is safe.**

| | Before | After |
| --- | --- | --- |
| CR omits `replicas` | API server stores `1` | nothing stored; controller defaults to `1` (`internal/serving/utils.go:103`, `kubernetes.go:161`) |
| CR sets `replicas: 4` | stores `4` | stores `4` |
| Existing stored CRs | already carry `replicas: 1` | unchanged, still means `1` |

No stored object becomes invalid and no served pod count changes. The controller's `ptr.Deref(...,
defaultReplicas)` already handles nil, so the CRD default was redundant; removing it is what makes
"unset" observable to CEL. This is a schema relaxation, appropriate for `v1alpha1`.

**`replicas` keeps its path.** The field is not moved under a new group, so no existing CR, sample,
or test has to be edited; see Alternative 1.

**Rollout.** All four new fields are optional and additive; an existing OSRMDeployment reconciles
with an empty status diff (row P21). Nothing is created until a field asks for it.

**One exception: the anti-affinity default changes the pod template.** Every existing deployment
gains the soft anti-affinity term on the first reconcile after the upgrade, which is a template
change, so each one rolls its pods once. The roll is safe rather than merely likely to be safe: the
operator's own strategy is `maxSurge: 1` / `maxUnavailable: 0`, so a replacement pod must become
Ready before any serving pod is taken away, and the term is `preferred`, so it cannot make a pod
unschedulable. The cost is one rollout per deployment at upgrade time, and one extra snapshot
restore per pod against the per-snapshot/zone/hour cap.

**Cluster prerequisite.** Autoscaling needs a metrics source for CPU (metrics-server or equivalent).
Kind has none by default — verified — so the runbook section installs it, otherwise the HPA reports
`<unknown>`. This is a cluster fact, not operator API surface.

## Alternatives considered

1. **Group both under one `spec.serving.scaling` block** with a `mode` discriminator
   (`Fixed`/`Managed`/`External`). Grouping is what proposal 0003 argued for at the `spec.dataset` /
   `spec.serving` level — exclusivity becomes structural instead of a CEL rule. Rejected because the
   group would have to **move the already-shipped `spec.serving.replicas`**: a structural CRD schema
   prunes the old path *silently*, so an existing CR at `replicas: 3` would lose the field and fall
   back to one pod — the exact anti-goal listed above — and 8 code sites, the sample, the README and
   0005's scenario row T8 name the current path. With no `mode` field to carry (Alternative 2) the
   group buys tidiness and costs a silent-capacity-loss migration.
2. **A `mode` enum now, with an `External` value** that makes the operator step aside for KEDA or
   custom metrics. Rejected as premature: adding an optional `mode` to the `autoscaling` block
   later, defaulting to today's behaviour, is **purely additive** and breaks nothing, so shipping
   without it forecloses nothing. See [Open questions](#open-questions-and-future-work).
3. **Operator owns no HPA; it only steps aside.** Less API surface and more vendor-neutral, and it
   was the recommendation going in. Rejected on the user's call: the common case should need one
   field group, not a second hand-written object whose `scaleTargetRef` has to name an
   operator-generated Deployment.
4. **VPA instead of HPA.** Rejected — wrong dimension, expensive eviction, step-function memory, and
   a CPU collision with HPA. See [Why HPA and not VPA](#why-hpa-and-not-vpa). VPA remains possible
   by leaving `resources` unset.
5. **Full HPA `metrics` pass-through.** Rejected: a large nested surface, and it would make
   memory-based scaling easy to express when it is actively wrong for OSRM.
6. **Accept the reset-to-1 dip and document it.** Rejected: a capacity cliff at the moment you turn
   on autoscaling is the opposite of a production config surface. Rule 6 costs one extra pass.
7. **Infer replica ownership from `managedFields`.** Rejected as fragile — it parses another
   manager's bookkeeping, and the operator can read its own HPA's status instead.
8. **Operator creates the PriorityClass.** Rejected: cluster-scoped and shared; the same reasoning
   as ADR-0010's platform boundary.
9. **`topologySpreadConstraints` instead of `affinity`.** Deferred rather than rejected: it is the
   better spreading primitive, but `affinity` is what the tracking issue asked for and it covers
   anti-affinity. See future work.
10. **A hard (required) host anti-affinity as the default.** The intuitive answer to the 2×-memory
    problem, and rejected for two reasons. First, it would deadlock every dataset swap: the operator
    rolls with `maxSurge: 1` / `maxUnavailable: 0`, so a swap creates an N+1'th pod before
    terminating any; on a cluster where replicas equals the node count that surge pod has no
    eligible node, so the rollout stalls into `ProgressDeadlineExceeded` and the proposal's
    `SwapFailed` path. It also silently caps autoscaling — `maxReplicas` above the node count leaves
    pods Pending for good. Second, it is not needed: production measurement shows a correctly sized
    memory request already makes same-region co-location arithmetically impossible, while leaving
    the useful different-region packing intact. Any hard spreading rule shares the first defect,
    including `topologySpreadConstraints` with `whenUnsatisfiable: DoNotSchedule`. It stays
    available through the pass-through; its preconditions are node count > `maxReplicas`, plus one
    spare node for the surge.
11. **Deriving the memory request as `5 × spec.storage.size`.** Rejected on the numbers. The "5×"
    rule of thumb is anchored to the source `.osm.pbf`, and proposal 0002 records compiled
    `.osrm.*` as itself 2–4× the PBF, so applying 5× to a disk size double-counts that ratio —
    Germany would request ~100Gi for a pod that needs ~14Gi. `spec.storage.size` is also the wrong
    input: it is user-declared and over-provisioned (the samples use `2Gi` for Monaco). Deriving
    from the snapshot's real `restoreSize` is the better idea and is still open — see
    [Open questions](#open-questions-and-future-work) — but the measurements rule out any single
    multiplier for now.
12. **One anti-affinity across all OSRM pods, not just this deployment's.** Rejected: production
    nodes deliberately carry two or three pods of *different* regions, and forbidding that would
    waste a large amount of capacity for no benefit. The generated selector is scoped to the
    deployment's own labels (invariant 22).

## Impact on earlier proposals and the ADRs

**Proposal 0003** — fills its reserved note that "new serving knobs (HPA, PDB, placement) land under
`spec.serving`" (line 113). Probes stay reserved. Its `spec.serving.replicas` default of `1` is
superseded by an optional field with the same effective behaviour.

**Proposal 0002** — its per-region size table (raw PBF vs compiled `.osrm.*`) is the closest thing
the repo has to sizing data, and this proposal leans on it. The code PR should add one line there
recording that **compiled size is the right order of magnitude for serving RAM** — currently that
equivalence is implicit, and it is the fact a reader needs in order to size a memory request. The
`europe` discrepancy in [Open questions](#open-questions-and-future-work) item 7 belongs there too,
so the table is not read as more precise than it is.

**ADR-0011 (serving resources via SSA)** — needs an `## Amendment` in the code PR. Its scope
sentence names "the serving Deployment and Service"; the HPA and the PDB join that set, under the
same frozen `osrm-operator-serving` manager, the same apply-configuration payloads, and the same
`IsControlledBy` guard. The amendment also records the one deliberate non-assertion:
`.spec.replicas` is left unasserted while the HPA owns it, and why that needs an ordered handover.
The decision itself does not change, so this is an amendment, not a superseding ADR.

**ADR-0009 (lifecycle and cleanup)** — needs an `## Amendment`. Owner-reference GC still covers CR
deletion, but an HPA or PDB whose spec field is *removed* is now explicitly deleted by the
controller, the way superseded datasets already are. Still no finalizers.

**ADR-0010 (exposure stops at the Service)** — unaffected in substance. HPA and PDB are workload
shaping, not exposure. Its phrase "creates and owns the serving `Deployment` and its `Service`"
enumerates the exposure path, not the full owned set; a one-line clarifying note is enough.

**ADR-0006 (RBAC least privilege)** — new markers, verbs mirroring actual calls:

| Group | Resource | Verbs |
| --- | --- | --- |
| `autoscaling` | `horizontalpodautoscalers` | `get;list;watch;create;patch;delete` |
| `policy` | `poddisruptionbudgets` | `get;list;watch;create;patch;delete` |

`patch` covers the apply, `delete` covers rules 7 and 9. Regenerate `config/rbac/role.yaml` and
confirm no `forbidden` in the Kind run.

**ADR-0007 (verification and static analysis)** — `hack/render` must emit the generated HPA and PDB
so kube-linter and trivy scan them like the Deployment and Service.

**ADR-0001 / ADR-0013** — two new reasons in `api/v1alpha1/conditions.go`; no new condition, no new
reconcile step, and the serving handler keeps owning its pass without logging.

**ADR-0005 (pod security baseline)** — unaffected; none of the new fields touch the security context.

## Open questions and future work

1. **Third-party autoscalers.** KEDA, custom metrics, or scaling on request rate — the honest best
   metric for a routing API — all need the operator to step aside rather than own an HPA. The shape
   is an optional `autoscaling.mode` (or a sibling `autoscaling.externallyManaged`) defaulting to
   today's behaviour, which is additive. Open: is it wanted before v1, and does it need the
   `managedFields` trick (Alternative 7) to hand over safely without an HPA to watch?
2. **HPA `behavior`.** Scale-up here is slow and rate-limited: each new pod restores a snapshot and
   loads a multi-GB graph, against the per-snapshot/zone/hour cap. A 1→10 burst can leave pods
   Pending. Should the operator ship a conservative default `behavior.scaleUp`, or surface a
   stabilisation knob?
3. **`topologySpreadConstraints`.** The better spreading primitive; deferred (Alternative 9).
4. **Probes** (`spec.serving.probes`) — reserved by 0003, still unspecified.
5. **Documenting VPA as supported.** It works by omission today. Worth a runbook section rather than
   API surface?
6. **`spec.storage` edit class** — 0003's open question, unchanged here. A `serveSize` split would
   interact with autoscaling, since every replica restores its own volume.
7. **Deriving the memory request from `restoreSize`.** The operator knows the snapshot's real size,
   so it *could* default `resources.requests.memory` instead of leaving sizing to the user. What
   blocks it is the multiplier: the measurements fit no single factor. `asia` (53.9 GiB) and
   `north-america` (40.5 GiB) land inside proposal 0002's compiled-size estimates, but `europe`
   measured 39.8 GiB against an estimated 90–120 GB — a 2–3× gap that is probably a different
   extract or a different load mode, and cannot be told apart from metrics alone. Settling it needs
   one dataset built *by this operator*, comparing the VolumeSnapshot's `restoreSize` with the
   serving pod's peak working set, for one small and one large region. Until then, guidance.
8. **Sizing guidance under `mmap`.** The measured figures are working-set bytes, which for an
   mmap'd dataset include reclaimable page cache charged to the cgroup. A request sized like a
   `heap` pod would over-reserve; what the right number is has not been measured.
9. **Should anti-affinity use the zone, not the host?** Spreading across zones protects against more
   than node loss, but it interacts with the per-snapshot/zone restore cap and with cross-zone
   traffic cost. Host-level is the conservative start.

## Verification record

Checked on `kind-desktop`, API server **v1.36.1** (matching `k8s.io/api v0.36.1`), in a throwaway
namespace, on 2026-10-19.

| Check | How | Result |
| --- | --- | --- |
| SSA drops a field with no other owner → API default | applied a Deployment at `replicas: 5` under manager `osrm-operator-serving`, then re-applied the same object with `replicas` omitted | **5 → 1.** Confirms the capacity cliff behind rule 6 |
| A second owner preserves the value | scale-subresource write to `7`, then the same no-`replicas` apply | **7 → 7.** `managedFields` showed the other manager owning `f:replicas` under subresource `scale`; the operator's Apply entry owned it `False` |
| `autoscaling/v2` and `policy/v1` apply configurations exist | listed `client-go@v0.36.1/applyconfigurations/{autoscaling,policy}` | `autoscaling/{v1,v2}`, `policy/{v1,v1beta1}` — ADR-0011's payload rule is satisfiable for both |
| Kind has no metrics source | `kubectl get deploy -n kube-system metrics-server` | `NotFound` — the runbook section must install one |
| `spec.serving.replicas` call sites, for Alternative 1's cost | grep over `*.go`, `*.yaml`, `*.md` | 8 `Spec.Serving.Replicas` references across 5 Go files, plus `config/samples/osrm_v1alpha1_osrmdeployment.yaml`, `README.md:93`, and 0005's row T8 |
| No affinity is set on any generated pod today | grep for `Affinity` over `internal/`, `api/`, `cmd/` | no match — the gap is real, not a regression |
| Serving pods cannot share a dataset copy | read `datasetVolume` and the `extraArgs` validation | generic ephemeral volume **per pod** restored from the snapshot; `--shared-memory` / `--memory_file` rejected; `hostIPC` would break ADR-0005 |
| Rollout strategy, for Alternative 10's deadlock | read `BuildServingDeployment` | `maxSurge: 1`, `maxUnavailable: 0` — a swap needs one more schedulable pod than the current count |
| HPA CPU utilisation is a percentage of the CPU **request** | Kubernetes HPA documentation only | **Unverified on a cluster.** It drives the admission rule for `autoscaling`; confirm in the Kind run |
| An HPA claims `.spec.replicas` the way the probe's `kubectl scale` did | inferred from the scale-subresource probe above | **Partly unverified.** The probe used `kubectl scale`, not a live HPA; confirm in the Kind run |
| VPA in-place resize maturity | not checked | **Unverified.** Not relied on — VPA appears only as a rejected alternative |

### Production measurements

Queried 2026-11-04 against a live seven-region OSRM deployment (~97 pods) via its Prometheus. This
is **not** a deployment of this operator — it is a hand-rolled deployment of the same workload — so
it establishes the shape of the problem and the sizing practice, not this operator's own behaviour.

| Check | Query | Result |
| --- | --- | --- |
| Peak memory per region | `max by (region) (container_memory_working_set_bytes{pod=~"osrm-map-.+"})` | 1.84 GiB (central-america) to 53.94 GiB (asia) — the table in [Placement and memory sizing](#placement-and-memory-sizing) |
| Configured memory request per region | `max by (region) (kube_pod_container_resource_requests{resource="memory"})` | request ÷ peak of **1.05–1.11** across six of seven regions; africa the outlier at 1.37 |
| Same-region pods per node | `max by (region) (count by (node, region) (…))` | **1 for every region** — no same-region co-location anywhere |
| Any OSRM pods per node | `count by (node) (…) > 1` | 8 nodes with **2–3** pods, all of *different* regions |
| Per-node OSRM memory requests | `sum by (node, region) (kube_pod_container_resource_requests{resource="memory"})` | up to **~70 GiB** per node (e.g. africa 26 + australia 2.5 + europe 42) — a second asia pod (+57 GiB) cannot fit, which is why no hard rule is needed |
| Node allocatable memory | `kube_node_status_allocatable` | **Not retrievable** — node-level series are aggregated away in this Prometheus, so the node size is inferred from the per-node request sums above, not measured |
| Whether that deployment sets anti-affinity | not determinable from metrics | **Unverified.** The observed separation is consistent with both an explicit rule and the request arithmetic; the arithmetic alone is sufficient for the large regions |
| `restoreSize` → serving RAM multiplier | not measurable here (that deployment is not operator-built) | **Unverified, and the blocker for Open question 7.** `europe` measured 39.8 GiB against proposal 0002's 90–120 GB compiled estimate |
