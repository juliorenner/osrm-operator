# Proposal 0006 — Production config surface

|                          |                                                                                              |
| ------------------------ | -------------------------------------------------------------------------------------------- |
| **Status**               | Provisional (draft for discussion)                                                           |
| **Authors**              | @juliorenner                                                                                 |
| **Created**              | 2026-10-19                                                                                   |
| **Supersedes (in part)** | [Proposal 0003](./0003-osrmdeployment-api.md) — its reserved "new serving knobs (HPA, PDB, placement, probes)" note, all but probes, and the `spec.serving.replicas` CRD default it shipped |
| **Tracking issue**       | [#20](https://github.com/juliorenner/osrm-operator/issues/20)                                |

> This is the design of record for the OSRMDeployment production config surface: how many pods run,
> how they are placed, and how they survive disruption. Proposal 0003 reserved this ground — "New
> serving knobs (HPA, PDB, placement, probes) land under `spec.serving`" — and left it unspecified.
> This delivers all of it but probes.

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
- Under `autoscaling` the operator's apply **never** asserts `.spec.replicas`. Dropping the field
  with no other owner resets it to `1` (verified), so the operator seeds a second owner itself with
  one write to the Deployment's `scale` subresource rather than waiting for the HPA to create one —
  which on a steady deployment it never does.
- Serving pods get a **soft** host anti-affinity by default. Two same-region pods on one node cost
  2× memory with no sharing in this architecture, so they are worth separating — but a **hard**
  anti-affinity is deliberately not the default: it would deadlock every dataset swap, and for the
  large regions a correctly sized memory request already separates them on its own.
- Memory sizing is **documented, not derived.** Measured per-region figures from a live
  seven-region production deployment go in the runbook: a serving pod's working set is 0.42–0.57 of
  the compiled
  dataset across a 28× size span. A derived default is deferred — the operator has no input that
  measures the compiled bytes (see [Alternatives](#alternatives-considered)).
- The operator-owned HPA carries a **deliberately slow `behavior`** in both directions: one pod per
  600s up (matching the documented snapshot-restore cap) and one pod per 600s down behind a 30-minute
  window, because re-adding a pod costs minutes while removing one is free.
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
- Third-party autoscalers (KEDA, custom or external metrics). **Explicitly not in v1** — revisited
  only if a real need appears. Adding it later is additive, so nothing is foreclosed.
- A user-settable HPA `behavior`. The operator picks one conservative policy (rule 11) and does not
  surface the knob.
- A hard anti-affinity. It stays the user's to set; see
  [Placement and memory sizing](#placement-and-memory-sizing).
- Deriving any `resources` value. The operator writes no request or limit the user did not set.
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
      targetCPUUtilizationPercentage: 60  # default 60

    # ---- shipped in Slice 1, documented here ----
    resources:
      requests: {cpu: "2", memory: 6Gi}   # cpu request is REQUIRED under autoscaling;
                                          # size memory per the runbook guidance — it is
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
    # declaring podAntiAffinity replaces the soft host-level default (rule 15);
    # omit this block entirely to keep it. The selector must use the label the
    # operator actually stamps on serving pods.
    affinity:
      podAntiAffinity:
        preferredDuringSchedulingIgnoredDuringExecution:
          - weight: 100
            podAffinityTerm:
              topologyKey: topology.kubernetes.io/zone
              labelSelector:
                matchLabels: {osrm.juliorenner/deployment: europe-car}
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

What the operator generates from that `autoscaling` block, for reference — none of it is settable:

```yaml
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
spec:
  scaleTargetRef: {apiVersion: apps/v1, kind: Deployment, name: <serving deployment>}
  minReplicas: 2
  maxReplicas: 10
  metrics:
    - type: Resource
      resource: {name: cpu, target: {type: Utilization, averageUtilization: 60}}
  behavior:
    scaleUp:
      stabilizationWindowSeconds: 120
      policies: [{type: Pods, value: 1, periodSeconds: 600}]
    scaleDown:
      stabilizationWindowSeconds: 1800
      policies: [{type: Pods, value: 1, periodSeconds: 600}]
```

### Validation

| Field | Rule | Rejected examples | Accepted examples |
| --- | --- | --- | --- |
| `spec.serving.replicas` | optional; minimum 1; **CRD default `1` removed**; must not be set together with `autoscaling` | `0`; `3` alongside an `autoscaling` block | unset, `1`, `8` |
| `spec.serving.autoscaling` | optional; must not be set together with `replicas` | present alongside `replicas` | unset; present alone |
| `.minReplicas` | required in the group; minimum 1 | `0`, unset | `2` |
| `.maxReplicas` | required in the group; minimum 1; not below `minReplicas` | `maxReplicas: 2` with `minReplicas: 5` | `10` |
| `.targetCPUUtilizationPercentage` | optional; 1–100; default 60 | `0`, `150` | `60`, `75` |
| autoscaling needs a **non-zero** CPU request | CEL: `autoscaling` requires `spec.serving.resources.requests.cpu`, and that value must be above `0` | `autoscaling` with no `resources.requests.cpu`; `autoscaling` with `requests.cpu: "0"` | `autoscaling` + `requests.cpu: "2"` |
| `spec.serving.disruptionBudget` | optional; **exactly one** of `minAvailable` / `maxUnavailable` | both set; neither set | `minAvailable: 1`; `maxUnavailable: "25%"` |
| `.minAvailable` / `.maxUnavailable` | int-or-string; the percentage form must match `^(100\|[0-9]{1,2})%$` — the range has to live in the regex, since CEL cannot parse a string to a number | `"25 %"`, `"120%"`, `-1` | `1`, `"25%"` |
| the budget must leave room to evict | CEL, in all four spellings: integer `minAvailable` **at or above** the effective replica floor (`replicas`, else `autoscaling.minReplicas`, else 1) is rejected, as is `minAvailable: "100%"`, `maxUnavailable: 0` and `maxUnavailable: "0%"` | `minAvailable: 1` with `replicas` unset; `minAvailable: 2` with `minReplicas: 2`; `minAvailable: "100%"`; `maxUnavailable: 0` | `minAvailable: 1` with `replicas: 2`; `maxUnavailable: 1` |
| `spec.serving.priorityClassName` | optional; max 253 chars; DNS subdomain pattern | `Bad_Name`, `""` | `routing-critical` |
| `spec.serving.affinity` | optional; `corev1.Affinity` pass-through, no added validation. Leaving `podAntiAffinity` unset gets the soft host anti-affinity default (rule 14) | | any valid affinity |

### How `affinity` reaches the apply payload

ADR-0011 requires payloads to be client-go **apply configurations**, which are a different type from
the ordinary API structs: every field is a pointer, so "unset" is distinguishable from "set to
zero". Something has to turn the user's `corev1.Affinity` into a
`*corev1ac.AffinityApplyConfiguration`, and **client-go ships no such converter** — by design.
Upstream's position is that the ordinary structs are incompatible with apply, which is why the
generated apply-configuration types exist; you are meant to *build* them with the `With*` methods.
The `Extract*` helpers are the nearest official thing and solve a different problem: recovering a
manager's own previously-applied fields from a live object. controller-runtime's
`ApplyConfigurationFromUnstructured` converts a whole unstructured object for an apply call, not a
nested field for embedding in a `PodSpec`.

So the repo's existing hand-written converters are the upstream-intended idiom, not a workaround,
and they stay. `Affinity` is the exception, on two grounds that do not apply to the others: it is
roughly 150 lines across six levels of nesting, and **a field the conversion forgets is silently
absent from the payload** — nothing fails to compile and no test fails unless someone wrote that
exact case. `matchLabelKeys`, `mismatchLabelKeys`, `namespaceSelector` and `matchFields` are the
obvious casualties. It converts by **JSON round-trip** instead: both types carry identical JSON
tags, which is the same premise the repo already relies on in the inverse direction.

The rule, so the inconsistency reads as a principle rather than an accident:

> **Hand-write while the struct is small and flat. Round-trip when it is deep enough that an
> omission becomes likely and silent.**

`Affinity` is the only field in `spec.serving` on the far side of that line. The other two converters
are not merely smaller — neither would survive the swap. The resources converter is not a conversion
at all: it translates the operator's own `ComputeResources` into a `ResourceList`, and returns `nil`
when nothing is set so the caller emits no `resources` field, which is the assert-only-what-you-mean
semantics rather than mechanics. The toleration converter deliberately asserts empty scalars,
because a pod treats an empty key, operator, value or effect as its documented default; a round-trip
with `omitempty` would drop them. Equivalent in effect today — the list is atomic under SSA — but
the code would stop saying what it currently says on purpose.

What the round-trip costs is compile-time checking: nothing catches it if the two types' JSON tags
ever diverge, and it would fail at runtime and silently. **The mitigation is a test**, which the code
PR owes: round-trip a fully populated `Affinity` — every optional field on every nesting level,
`matchLabelKeys` and `namespaceSelector` included — and assert that each one survives.

What it does **not** cost is spurious assertions. The fields in these structs that lack `omitempty`
are `key`, `operator`, `weight`, `topologyKey`, `podAffinityTerm` and `preference` — all required
fields of structs the user must populate for the object to be valid at all, and whose zero values
the API server rejects regardless. So there is no realistic case where the round-trip asserts a zero
that would otherwise have been meaningfully absent.

This is the largest single implementation cost in the proposal, and the code PR should not be
discovering it.

The CPU-request rule is the one that is easy to miss. An HPA's CPU utilisation target is a
percentage **of the container's CPU request**. With no request there is nothing to take a percentage
of, the HPA reports `<unknown>`, and it never scales. Rejecting that combination at admission turns a
silent non-event into an error message. The rule has to reject `0` and not merely require the field:
`ComputeQuantities` deliberately permits a zero request, and a target that is a percentage of zero
is the same dead end.

The disruption-budget rule is the other one worth stating. A PDB whose `minAvailable` equals the
replica count permits **zero** voluntary disruptions: node drains hang forever, a cluster autoscaler
can never retire the node, and the Deployment's own `maxUnavailable: 0` means nothing self-corrects.
With the `replicas` default removed, `minAvailable: 1` on a deployment that sets no `replicas` is
exactly that case — so the obvious-looking budget is the broken one, and admission should say so.
All four spellings need rejecting, not just the integer one: `"100%"`, `maxUnavailable: 0` and
`"0%"` express the same thing.

**What validation deliberately does not cover.** The `system-node-critical` and
`system-cluster-critical` priority classes are only usable in `kube-system`, but CRD validation
cannot express that: a CEL rule on this resource can reach `metadata.name` and not
`metadata.namespace`. The implementable approximation — reject any name starting with `system-` —
would wrongly reject a legitimately `kube-system`-namespaced OSRMDeployment, for a case the Priority
admission plugin already rejects with a clear message. So the operator passes the name through and
lets admission speak.

## Rules

Numbered, one line each.

1. `spec.serving.replicas` and `spec.serving.autoscaling` are mutually exclusive.
2. Neither set — the operator asserts `1` replica. This is the pre-0006 behaviour, unchanged.
3. `replicas: N` — the operator asserts `N`.
4. `autoscaling` set — the operator's Deployment apply **never** asserts `.spec.replicas`, on any
   pass, including the first.
5. `autoscaling` set — the operator owns one `autoscaling/v2` HorizontalPodAutoscaler whose
   `scaleTargetRef` is the serving Deployment, with `minReplicas`, `maxReplicas`, a single
   `Resource` metric on `cpu` at `Utilization: targetCPUUtilizationPercentage`, and the `behavior`
   of rule 11.
6. **Ownership seed.** While `autoscaling` is set, if no `managedFields` entry other than the
   operator's own `(Apply, main)` entry owns `.spec.replicas`, the operator applies the Deployment's
   `scale` subresource with `ForceOwnership`. On a Deployment that already exists this happens
   **before** the Deployment apply, at the live replica count; on the pass that creates one it
   happens after, at `minReplicas`.
7. The seed reads ownership from an **uncached** read of the live Deployment. Neither alternative
   works: the apply response cannot carry `managedFields` at all, and the controller cache can lag
   an HPA scale write, which would make the operator seed over a count the HPA had just set.
8. That condition is what makes the seed single: once another entry owns the field the check is
   false, so a steady deployment is seeded once and never again, and the operator never seeds while
   the HPA owns the field.
9. Leaving `autoscaling` — the operator deletes the owned HPA **first**, then resumes asserting
   `replicas`, in that order. The apply carries `ForceOwnership`, so the reverse order would take
   the field from a live HPA.
10. Autoscaling scales on CPU only. Memory is excluded by design, not by omission.
11. **Both scaling directions are deliberately slow.** Scale up at most one pod per 600s, after a
    120s stabilisation window; scale down at most one pod per 600s, after a 1800s window. The
    operator sets this `behavior` itself and does not surface it.
12. `disruptionBudget` set — the operator owns one `policy/v1` PodDisruptionBudget selecting the
    serving pods, with `unhealthyPodEvictionPolicy: AlwaysAllow`. Removing the field deletes it.
13. `priorityClassName` is pass-through onto the pod template, and so is `affinity` except for the
    default in rule 14.
14. When `spec.serving.affinity` declares no `podAntiAffinity`, the operator adds a **preferred**
    pod anti-affinity on `kubernetes.io/hostname`, weight 100, whose selector matches only this
    OSRMDeployment's serving pods.
15. A user-declared `podAntiAffinity` is used as given, with nothing added. The injection is
    per-section: declaring `nodeAffinity` alone does not cost the anti-affinity default.
16. The operator adds no **required** anti-affinity, and derives no `resources`. Both stay the
    user's to set.
17. The operator never creates a PriorityClass. An unknown name fails pod admission; the first
    signal is a `FailedCreate` event on the ReplicaSet, and the operator itself only notices when
    the Deployment reports `ProgressDeadlineExceeded` — about 35 minutes, since the deadline is
    derived from the startup-probe ceiling.
18. Every field in `spec.serving` stays **serving-config** class: an edit rolls the Deployment in
    place and never triggers a rebuild, an upstream check, or a dataset swap.

### Why the PDB allows evicting unhealthy pods

`unhealthyPodEvictionPolicy` defaults to `IfHealthyBudget`, which counts a not-yet-ready pod against
the budget and refuses to evict it. A serving pod is not ready for a long time by design: the startup
probe allows 2s × 900 ≈ **30 minutes** while the pod restores its snapshot and loads the graph. Under
the default policy a node drain that overlaps any rollout or scale-up would block for up to half an
hour per pod, for pods that are not serving traffic anyway. `AlwaysAllow` lets those be evicted while
still protecting the pods that *are* serving.

### Why both directions are slow

Scaling here is asymmetric in cost, so the `behavior` is asymmetric in caution.

| | Cost | Policy | Reason |
| --- | --- | --- | --- |
| up | minutes — a snapshot restore plus a multi-GB graph load | 1 pod / 600s, 120s window | 600s is **6 pods per hour**, at or under the ~6 disk-restores per snapshot per target zone per hour that GCP Compute Engine allows (proposal 0002). Past that cap the excess pods stall `Pending` until the window resets |
| down | instant, and free | 1 pod / 600s, 1800s window | removing a pod is cheap but *re-adding* one costs the scale-up price, so flapping is expensive in one direction only. A 30-minute window means a pod is removed only after demand stayed low for 30 minutes |

Kubernetes' own defaults are the opposite of what this workload wants: scale-up may double the pod
count or add 4 pods every 15 seconds, and scale-down needs only a 300s window. Both are reasonable
for a cheap stateless pod and wrong for one that restores a disk.

**Why the CPU target defaults to 60, not the conventional 70–80.** It follows from the same slow
ramp. A trip point at 70% leaves 30% headroom, and rule 11 will not deliver a second pod for at least
600s — plus the minutes that pod needs to restore its disk and load the graph. On a steep ramp that
headroom is gone before help arrives, so the target buys runway rather than efficiency. 60% is a
judgement call, not a measurement: production CPU never approaches either number (see the
[Verification record](#verification-record)), so no measurement could distinguish them.

**The measured fleet would not have autoscaled at all.** Its peak CPU is under 40% of request in the
busiest region and under 10% in the other six, so an HPA at 60% would have sat at `minReplicas`
throughout. That is the strongest evidence in this proposal and it points against the motivation, so
it should be said plainly rather than found in the appendix. Two things make it weaker than it looks:
the requests in that fleet were hand-set generously, and the 7-day figures are 5-minute rates
sampled every 10 minutes, which smooths sub-minute bursts away. The honest claim for v1 is that
autoscaling makes the pod count **adjustable and bounded**, not that it will fire often on today's
traffic. Whether the default target is reachable on real request-rate spikes is open until someone
measures at finer resolution.

This `behavior` is not user-surfaced, so it is effectively mandatory — the operator re-asserts it on
every apply, so editing the HPA by hand does not stick. That is a deliberate v1 simplification; see
[Open questions](#open-questions-and-future-work).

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

### How a user-owned VPA coexists with this

VPA and HPA are not wholly exclusive — the documented conflict is both autoscalers acting on the
*same* metric, so VPA on memory alongside this HPA on CPU is a supported pair. Here they are
coupled more tightly than that, in one direction. The HPA's target is a percentage of the CPU
request. A VPA that changes the request changes the denominator, so the same
`targetCPUUtilizationPercentage` comes to mean a different number of cores. VPA on memory only is
safe; VPA on CPU is not.

Mechanically a VPA never touches the OSRMDeployment, and cannot: its `targetRef` takes a scalable
workload, not a custom resource, and it does not write the Deployment's pod template either. Its
admission controller mutates the **pod** at creation and its updater evicts pods so they are
recreated. So it never collides with the operator's server-side apply on the Deployment. Targeting
is straightforward — the serving Deployment carries the same name as the OSRMDeployment.

So the simple recipe holds: leave `spec.serving.resources` unset and the operator asserts no
`resources` field at all, which leaves both dimensions free for a VPA to own. This is one reason the
derived memory request is deferred rather than shipped — it would have taken that recipe away for
memory and needed its own opt-out.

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

Measured 2026-11-04 on a live seven-region deployment — **not** this operator, a hand-rolled
deployment of the same workload. Its Prometheus holds both a production and a staging copy; every
figure below is filtered to **production** (14 pods, 2 per region, on 7 nodes). Dataset size is
`kubelet_volume_stats_used_bytes` on each region's dataset volume; peak memory is `max` of
`container_memory_working_set_bytes`.

**"Working set", not RSS.** The two are different and the difference matters here. RSS is a
per-process kernel number — the anonymous and mapped file pages resident for that process. The
working set is a cgroup number: everything charged to the container, page cache included, minus the
pages the kernel has aged out as *inactive* file. So actively-read file pages count toward it even
though they are reclaimable under pressure.

Working set is the right quantity to size against, because it is what the kubelet compares with the
memory limit when deciding to evict or OOMKill. It also explains the load-mode split: under `heap`
the graph is anonymous memory, so working set and RSS are close and the figures below transfer
directly. Under `mmap` the data is page cache, which counts toward the working set while it stays
active but not toward RSS — so the same number would both over-reserve and move with memory
pressure, which is why `mmap` sizing is an open question rather than a reuse of this one.

| Region | Dataset on disk | Peak working set | Working set ÷ disk | Configured request | Request ÷ disk |
| --- | --- | --- | --- | --- | --- |
| central-america | 3.46 GiB | 1.84 GiB | 0.53 | 2 GiB | 0.58 |
| australia-oceania | 4.75 GiB | 2.28 GiB | 0.48 | 2.5 GiB | 0.53 |
| south-america | 24.75 GiB | 14.19 GiB | 0.57 | 15 GiB | 0.61 |
| africa | 34.86 GiB | 18.80 GiB | 0.54 | 26 GiB | 0.75 |
| north-america | 79.86 GiB | 39.90 GiB | 0.50 | 45 GiB | 0.56 |
| europe | 92.97 GiB | 39.17 GiB | 0.42 | 42 GiB | 0.45 |
| asia | 95.28 GiB | 53.07 GiB | 0.56 | 57 GiB | 0.60 |
| | | | **0.42–0.57**<br>mean 0.52 | | **0.45–0.75**<br>mean 0.58 |

**A serving pod's working set is about half the compiled dataset, and the ratio holds across a 28×
span of dataset sizes.** `osrm-routed` loads only the `.osrm.*` blocks it needs, not the whole file
set, which is why it sits well below the bytes on disk. Every figure above is `heap` mode, where the
graph is anonymous memory.

### Build memory is a different, larger number

Compiling is the memory-hungry phase — `osrm-extract` and `osrm-contract` on a
continent-sized extract can need well over 100 GB, far more than serving the result. The two must
not be conflated: build sizing is `spec.dataset.job.resources` on the dataset side, and the
operator already reports a build OOM as its own terminal reason naming that field. Everything in
this section is about **serving** memory.

Two more facts follow, and they decide the placement design.

**1. For the large regions, a right-sized request already separates same-region pods.** No node
carried two pods of the *same* region, while 5 of the 7 nodes carried two or three pods of
*different* regions. Per-node OSRM memory requests reached **71 GiB** on the busiest node
(`africa` 26 + `north-america` 45). Node capacity itself was not retrievable (see the
[Verification record](#verification-record)), so this is an inference from the request sums rather
than a measurement — but a second `asia` pod needs a further 57 GiB on top of that, which on nodes
of the size those sums imply does not fit.

**For the small regions it does not hold.** Two `central-america` pods at 2 GiB each fit on any node
in that fleet with room to spare. There, the soft anti-affinity is the only thing separating them —
which is the real reason rule 14 exists, and why the request is not a substitute for it.

**2. Different-region co-location is good and must stay possible.** Those 2–3 pods per node are how
the cluster is bin-packed. A rule that forbade *any* two OSRM pods from sharing a node would waste a
large amount of capacity, so the anti-affinity has to select only this deployment's own pods.

### The decision

- The operator adds a **soft** (`preferred`, weight 100) pod anti-affinity on
  `kubernetes.io/hostname`, selecting only this OSRMDeployment's serving pods. It spreads whenever
  there is room and never blocks scheduling.
- The topology key is the **host**, not the zone. The operator cannot assume its users run a
  multi-zone cluster, and a zone-keyed term degrades to a no-op on a single-zone one. Host-level is
  the key that means something everywhere; anyone who wants zone spreading expresses it through the
  `affinity` pass-through.
- The operator adds **no hard rule**. One stays available through the `affinity` pass-through for
  anyone who wants it, with the preconditions in [Alternatives](#alternatives-considered).
- The operator derives **no memory request.** Sizing is the user's, guided by the table above.

The table is the guidance: a serving pod needs roughly **0.6 × the compiled dataset size** as a
memory request, which clears every measured working-set ratio (max 0.57) and sits inside what operators
configured by hand (0.45–0.75, mean 0.58). The runbook carries it with the per-region figures.

Deriving that automatically is deferred, and not for want of a coefficient: the operator has no
input that measures the compiled bytes. The one candidate, the VolumeSnapshot's `restoreSize`, is a
*provisioning minimum* rather than a data size, so on block storage it tracks `spec.storage.size` —
the very input [Alternative 11](#alternatives-considered) rejects. Closing that needs a measured
size recorded at build time; see [Open questions](#open-questions-and-future-work).

The two mechanisms cover different failures, which is why neither replaces the other:

| Failure | Prevented by |
| --- | --- |
| OOMKill from 2× footprint on an undersized node | a correctly sized memory request, which the user sets |
| Losing two replicas when one node goes | the soft anti-affinity, plus the PDB |
| Neither, on a node genuinely large enough for both | nothing needed — co-location is harmless |

## Replica ownership handover

This is the sharp edge of the design, so it is specified rather than assumed. Every claim below was
checked on a live API server; see the [Verification record](#verification-record).

**The hazard.** Server-side apply removes a field the applier stops asserting. With no other manager
owning `.spec.replicas`, the API server falls back to the field's default — `1`. Measured: a
Deployment at `replicas: 5`, applied again without the field, went to **1**. On a deployment serving
six pods under load that is a capacity cliff.

**What preserves it.** A second owner. Measured: with the `scale` subresource holding the field, the
same no-`replicas` apply left `7` at **7**.

### Two doors onto one field

A Deployment answers on two paths, and both write `spec.replicas`:

| Path | Operation | `managedFields` entry |
| --- | --- | --- |
| `/…/deployments/<name>` | Apply | manager, `Apply`, subresource `(main)` |
| `/…/deployments/<name>/scale` | Update | manager, `Update`, subresource `scale` |

Ownership entries are keyed by the triple **(manager, operation, subresource)**, so a write through
`/scale` is a *separate* entry from the Apply — even under the same manager name. The HPA only ever
writes `/scale`; that is how one controller resizes Deployments, StatefulSets and custom resources
without knowing their schemas.

### Why waiting for the HPA does not work

The tempting design is to assert the live replica count until the HPA takes the field, then stop.
Both forms of that are wrong.

Gating on the HPA's `status.desiredReplicas` is unsound: the HPA controller writes `/scale` **only
when its desired count differs from the current one**, but updates its own status either way. A
deployment already at its target therefore reports `desiredReplicas` while nothing has ever written
`.spec.replicas`.

Gating on `managedFields` instead fixes the signal but not the design, because of the same write
condition: on a steady deployment the HPA never writes, so no second owner ever appears and the
operator asserts the field **on every pass, indefinitely**. That state is not a brief handover — it
is the common case, and it is actively harmful. The apply carries `ForceOwnership`, so a pass that
read a stale cached Deployment re-asserts the old count and strips the HPA's entry. Rule 11's policy
then computes its ceiling from the period's starting count minus pods added plus pods removed, so
the scale-up it just undid is still counted: **the pod cannot return for the rest of the 600s
window**, during the load that asked for it.

### The seed

So the operator creates the second owner itself instead of waiting for one. While `autoscaling` is
set and nothing but its own `(Apply, main)` entry owns the field, it applies the Deployment's
`scale` subresource with force. From then on the main apply omits `replicas` and the value survives,
held by the operator's own `scale` entry. When the HPA first writes, it takes the field from that
entry: an uncontested transfer, because the main apply never asserts it.

**Order matters, and it is not the obvious one.** On a Deployment that already exists the seed has
to come **before** the main apply. Reverse them and the enabling pass walks straight through the
cliff: the apply drops `replicas`, nothing else owns it yet, the API server defaults it to `1`, the
Deployment controller starts deleting pods, and only then does the seed put the count back. Worse,
an operator restart in that window leaves the live count at `1`, so the next pass seeds `1` and the
original count is gone for good — the HPA then lifts it only to `minReplicas`. Seeding first costs
nothing, because at that moment the operator's own apply still owns the field and a forced apply to
`/scale` takes it over **without changing the value**.

Only the create path runs the other way round, because the subresource needs an object to address:
apply the Deployment, then seed at `minReplicas`.

| Situation | Order |
| --- | --- |
| Deployment exists (enabling autoscaling) | seed `/scale` at the live count, **then** apply |
| Deployment does not exist yet | apply, **then** seed `/scale` at `minReplicas` |

**Where the ownership check reads from.** An uncached read of the live Deployment, and neither
obvious shortcut works. The apply's own response cannot be used: it is unmarshalled into an apply
configuration, and `ObjectMetaApplyConfiguration` has no `managedFields` field at all, so ownership
always looks empty. The controller cache cannot be used either: it can lag an HPA scale write, and a
stale read makes the check pass when the HPA already owns the field — so the operator would seed
over a count the HPA had just set, which is the harm this whole design exists to avoid. The CR read
already bypasses the cache for the same class of reason.

The seed is an **apply**, not an update, so ADR-0011's apply-only rule is untouched. Force is
justified the way that ADR already justifies it: the operator seeds only after confirming that
nothing but its own apply holds the field.

```mermaid
sequenceDiagram
  participant Op as operator
  participant API as API server
  participant HPA as HPA controller
  Note over Op,API: live Deployment at 6, our apply owns f:replicas
  Op->>API: uncached read — who owns f:replicas?
  Op->>API: forced apply /scale = 6
  Note over API: f:replicas moves to (osrm-operator-serving, scale), value unchanged
  Op->>API: apply Deployment, no replicas
  Note over API: add-back keeps 6
  HPA->>API: write /scale = 9
  Note over API: f:replicas transfers to the HPA
  Op->>API: apply Deployment, no replicas
  Note over API: 9 preserved, nothing contended
```

Measured end to end, in that order: **6 → seed → 6 → apply-without-replicas → 6 → autoscaler sets
9 → apply-without-replicas → 9**, with the final `managedFields` showing the operator's main apply
not owning the field and the autoscaler's `scale` entry owning it. No pass dipped.

On the create path, seeding at `minReplicas` is a smaller win than it looks: the HPA corrects a
count below `minReplicas` on its next sync without waiting for metrics or for the scale-up policy,
so the seed saves on the order of one sync interval rather than preventing a cliff. The enabling
path is where the seed is load-bearing.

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

**Why a conflict is `Ready=False` when unreadable metrics are not.** The two are different classes of
failure. Unreadable metrics are the *cluster* missing something the operator does not own, reported
on the object that knows about it. A name conflict is the operator **unable to own an object it is
responsible for** — the same class as the existing `DeploymentConflict` and `ServiceConflict`, and
the same remedy (remove or rename the foreign object). For the HPA it is also a correctness problem:
the operator seeds `/scale` and stops asserting `replicas`, so a foreign HPA would be driving the
pod count of a deployment the operator is supposed to manage.

**Two new printer columns**, both at priority 1: `Replicas` from `.spec.serving.replicas` and
`MaxReplicas` from `.spec.serving.autoscaling.maxReplicas`. Exactly one of them is ever populated,
so the pair answers "what drives the pod count" — which is one of this proposal's stated anti-goals
— at a glance.

It is two columns rather than one because `additionalPrinterColumns` is a single JSONPath per
column: there is no concatenation and no fallback, so a single `Scaling` column showing `2–10` or
`4` is not expressible. Producing one would need a string the controller writes to status, which is
new status surface and an ADR-0001 single-writer question; two spec-derived columns cost nothing and
answer the same question. Note also that with the CRD default removed, `Replicas` renders as empty
rather than `1` on a CR that omits the field — which is correct here, since empty is exactly the
signal that the count is not pinned in the spec.

## The reconcile pass

No new step. The HPA and the PDB are serving resources, so they belong to the serving handler that
step 3 already calls (ADR-0013: one step, one handler).

```mermaid
flowchart TB
  A[Step 3: serving handler] --> B{servable target, or something served?}
  B -->|neither| C[Return — no writes this pass]
  B -->|yes| D{autoscaling set?}
  D -->|no| E[Delete an owned HPA, if any]
  E --> F[Payload asserts replicas]
  D -->|yes| G[Seed /scale if needed — see handover]
  G --> H[Payload omits replicas]
  F --> I[Deployment: guard then apply]
  H --> I
  I --> J[Service: guard then apply]
  J --> K{autoscaling set?}
  K -->|yes| L[HPA: guard then apply]
  K -->|no| M{disruptionBudget set?}
  L --> M
  M -->|yes| N[PDB: guard then apply]
  M -->|no| O[Delete an owned PDB, if any]
  N --> P[Outcome to the controller]
  O --> P
```

Three things in that order are deliberate. The pass **returns before any write** when there is no
servable target and nothing served, which is why a first deploy creates no HPA or PDB and why the
"delete an owned object" branches do not run before the first serve. The **Deployment is applied
before the Service**, matching the shipped handler. And the **HPA is guarded after the Deployment**:
an HPA created first would carry a `scaleTargetRef` to an object that does not exist yet — hours of
`FailedGetScale` while a first dataset builds — and this way a foreign HPA holding the generated
name cannot block the serving path, which is already reconciled by then.

Each new object follows ADR-0011 unchanged: one `Get`-then-apply path per reconcile,
`metav1.IsControlledBy` guard before the write, `ForceOwnership` only over a verified-owned object,
and a client-go apply configuration as the payload.

## Contract

Invariants, in addition to PR #47's eight and 0005's 9–14:

15. The controller never writes `.spec`, including `.spec.replicas` of its own CR. The replica count
    it asserts on the Deployment is read from `spec.serving` or from the live Deployment, never
    written back.
16. `.spec.replicas` on the serving Deployment always has an owner, **including within a pass**.
    The seed precedes the apply that would otherwise orphan the field, so there is no window in
    which the API server could default it to 1.
17. The operator's Deployment **apply** asserts `.spec.replicas` only while `autoscaling` is unset.
    It is never asserted alongside a live HPA, under force or otherwise.
18. The seed decision is made from an uncached read. The operator never seeds from the apply
    response, which cannot carry `managedFields`, nor from the cache, which can lag the HPA.
19. The operator owns at most one HPA and at most one PDB per OSRMDeployment, both named
    deterministically from the CR and both carrying its controller owner reference.
20. An HPA or PDB the operator owns is deleted on the pass that stops wanting it. Owner-reference GC
    (ADR-0009) still covers CR deletion; no finalizer is added.
21. No `spec.serving` edit reaches the dataset side: no rebuild, no upstream check, no swap.
22. The anti-affinity default is additive and per-section: it is added only when the user declared
    no `podAntiAffinity`, and no other affinity section is ever read or rewritten.
23. Every anti-affinity term the operator generates is `preferred`, never `required`, and its
    selector matches only this OSRMDeployment's own serving pods — never OSRM pods of another
    region, which must stay free to share a node.
24. The operator writes no `resources` leaf the user did not set — no request, no limit, neither
    dimension. Sizing is guidance, not behaviour.

Scenario table, in the style of PR #47. Every row becomes a `TestDeploy*` test, written before the
code moves (5m = `terminalRequeueAfter`).

| # | Situation | Replicas asserted | HPA | PDB | Ready | Event | Requeue |
| --- | --- | --- | --- | --- | --- | --- | --- |
| P1 | neither `replicas` nor `autoscaling` | `1` | none | none | T `Ready` | – | – |
| P2 | `replicas: 4` | `4` | none | none | T `Ready` | – | – |
| P3 | `replicas: 4` + `autoscaling` | rejected at admission | – | – | – | – | – |
| P3b | pre-0006 CR with persisted `replicas: 1`, `autoscaling` added | rejected at admission, message names the remedy | – | – | – | – | – |
| P4 | `autoscaling`, nothing served yet | no Deployment yet, nothing asserted | not created yet | – | F `DatasetNotReady` | – | per build |
| P5 | `autoscaling` added while serving 6 pods | omitted; `/scale` seeded at `6` **before** the apply, so the count never dips | created | – | T `Ready` | – | – |
| P5b | first create with `minReplicas: 5` | omitted; apply first, then `/scale` seeded at `5` | created | – | T `Ready` | – | – |
| P5c | operator restarts between the seed and the apply | omitted; next pass sees the seed entry already owning the field and does not re-seed | created | – | T `Ready` | – | – |
| P6 | P5, next pass | omitted; no second `/scale` write | reconciled | – | T `Ready` | – | – |
| P6b | `autoscaling` at a count the HPA agrees with, so it never writes Scale | omitted; the seed entry keeps the value | created | – | T `Ready` | – | – |
| P7 | `autoscaling` → `replicas: 4` | `4` | deleted **first** | – | T `Ready` | – | – |
| P8 | `autoscaling` removed while the HPA held 10 pods, nothing set | `1` — a deliberate, documented drop | deleted **first** | – | T `Ready` | – | – |
| P9 | `minReplicas`/`maxReplicas`/target edit | omitted | patched | – | T `Ready` | – | – |
| P9b | `maxReplicas` lowered below the live count | omitted | patched | – | T `Ready`, HPA drops to the new ceiling at once — the out-of-range correction bypasses the scale-down policy | – | – |
| P10 | foreign HPA with the generated name | per prior | conflict | – | F `AutoscalerConflict` | yes | 5m |
| P11 | `autoscaling` with no `resources.requests.cpu` | rejected at admission | – | – | – | – | – |
| P11b | `autoscaling` with `requests.cpu: "0"` | rejected at admission | – | – | – | – | – |
| P12 | `disruptionBudget: {minAvailable: 1}` | per prior | – | created | T `Ready` | – | – |
| P13 | `disruptionBudget` → `maxUnavailable: "25%"` | per prior | – | patched | T `Ready` | – | – |
| P14 | `disruptionBudget` removed | per prior | – | deleted | T `Ready` | – | – |
| P15 | `disruptionBudget` with both fields | rejected at admission | – | – | – | – | – |
| P16 | foreign PDB with the generated name | per prior | – | conflict | F `DisruptionBudgetConflict` | yes | 5m |
| P17 | `affinity` added | per prior | – | – | rolled, T `Ready` | – | – |
| P18 | `priorityClassName` added | per prior | – | – | rolled, T `Ready` | – | – |
| P19 | `priorityClassName` names a missing class, something already served | per prior | – | – | T `Ready` — the old pods hold availability up under `maxUnavailable: 0`; the rollout stalls on `ProgressDeadlineExceeded` after ~35 min | – | – |
| P19b | same, on a first deploy with nothing served | per prior | – | – | F `Deploying`, then F `Unavailable` | – | – |
| P20 | any `spec.serving` edit during `RollingOut` | per prior | – | – | T `Ready` (`DatasetUpToDate` stays F `RollingOut`) | – | – |
| P21 | pre-0006 CR with `replicas: 1` persisted | `1` | none | none | T `Ready` | – | – (empty status diff) |

Placement and sizing rows, which turn on the pod template rather than on the conditions:

| # | Situation | Pod template gets |
| --- | --- | --- |
| Q1 | no `affinity` set | the soft host anti-affinity, selector scoped to this deployment |
| Q2 | `affinity` with `nodeAffinity` only | that `nodeAffinity`, **plus** the soft anti-affinity default |
| Q3 | `affinity.podAntiAffinity` declared by the user | exactly what the user declared, nothing added |
| Q4 | `affinity.podAntiAffinity` declared as `required` | the user's required rule, unmodified — the operator does not downgrade it |
| Q5 | no `resources` set | no `resources` field at all, in either load mode |
| Q6 | `affinity` removed after being set | back to the soft anti-affinity default |
| Q7 | `autoscaling` set | an HPA carrying rule 11's `behavior` in both directions |
| Q8 | `disruptionBudget` set | a PDB with `unhealthyPodEvictionPolicy: AlwaysAllow` |
| Q9 | `behavior` edited by hand on the owned HPA | reverted, but only on the next pass some other trigger causes — there is no HPA watch; see [Open questions](#open-questions-and-future-work) |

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

**Pre-0006 CRs carry an explicit `replicas: 1`.** The old CRD default persisted it, so a deployment
whose author never set `replicas` still has it stored. Adding an `autoscaling` block to one is
therefore rejected by rule 1 until `replicas` is removed — the most likely first interaction with
this feature, failing with what reads like a bug. The CEL message has to name the remedy, not just
the conflict: "set replicas or autoscaling, not both; a deployment created before replicas became
optional carries replicas: 1 and must have it removed first".

`kubectl apply` will not remove it for them: the field was never in their last-applied
configuration, so there is nothing for apply to prune. The remediation is explicit, and the runbook
should carry it verbatim:

```sh
kubectl patch osrmdeployment <name> --type=json \
  -p '[{"op":"remove","path":"/spec/serving/replicas"}]'
```

`config/samples/osrm_v1alpha1_osrmdeployment.yaml:47` still sets `replicas: 1`; the code PR should
decide whether the sample keeps it (explicit, and matches the pre-0006 stored shape) or drops it to
demonstrate that unset means one.

**Leaving `autoscaling` needs the opposite remedy.** Deleting the block with no `replicas` set is the
natural edit, and it drops the deployment to one pod in a single pass (row P8) — the mirror image of
the anti-goal the seed exists to prevent. The operator does not carry the live count forward, since
then the pod count would stop being expressible in the spec at all. So the remedy is to set the
count in the same edit that removes the block:

```sh
kubectl patch osrmdeployment <name> --type=merge \
  -p '{"spec":{"serving":{"replicas":6,"autoscaling":null}}}'
```

**One exception to "nothing is created": the anti-affinity default changes the pod template.** Every existing deployment
gains the soft anti-affinity term on the first reconcile after the upgrade, which is a template
change, so each one rolls its pods once. The roll is safe rather than merely likely to be safe: the
operator's own strategy is `maxSurge: 1` / `maxUnavailable: 0`, so a replacement pod must become
Ready before any serving pod is taken away, and the term is `preferred`, so it cannot make a pod
unschedulable. The cost is one rollout per deployment at upgrade time, and one extra snapshot
restore per pod against the per-snapshot/zone/hour cap.

**Cluster prerequisites.** Two, both cluster facts rather than operator API surface. Autoscaling
needs a metrics source for CPU (metrics-server or equivalent); Kind has none by default — verified —
so the runbook section installs it, otherwise the HPA reports `<unknown>`. And the PDB's
`unhealthyPodEvictionPolicy` is only honoured from Kubernetes 1.27; on anything older the field is
ignored and drains fall back to the blocking behaviour rule 12 exists to avoid.

## Alternatives considered

1. **Group both under one `spec.serving.scaling` block** with a `mode` discriminator
   (`Fixed`/`Managed`/`External`). Grouping is what proposal 0003 argued for at the `spec.dataset` /
   `spec.serving` level — exclusivity becomes structural instead of a CEL rule. Rejected because the
   group would have to **move the already-shipped `spec.serving.replicas`**. A structural CRD schema
   prunes the old path silently, so an existing CR at `replicas: 3` would lose the field and fall
   back to one pod — the first anti-goal above. On top of that, 8 code sites, the sample, the README
   and 0005's scenario row T8 all name the current path. With no `mode` field to carry (Alternative 2) the
   group buys tidiness and costs a silent-capacity-loss migration.
2. **A `mode` enum now, with an `External` value** that makes the operator step aside for KEDA or
   custom metrics. Rejected as premature: adding an optional `mode` to the `autoscaling` block
   later, defaulting to today's behaviour, is **purely additive** and breaks nothing, so shipping
   without it forecloses nothing. See [Open questions](#open-questions-and-future-work).
3. **Operator owns no HPA; it only steps aside.** Less API surface and more vendor-neutral, and it
   was the recommendation going in. Rejected after discussion: the common case should need one
   field group, not a second hand-written object whose `scaleTargetRef` has to name an
   operator-generated Deployment.
4. **VPA instead of HPA.** Rejected — wrong dimension, expensive eviction, step-function memory, and
   a CPU collision with HPA. See [Why HPA and not VPA](#why-hpa-and-not-vpa). VPA remains possible
   by leaving `resources` unset.
5. **Full HPA `metrics` pass-through.** Rejected: a large nested surface, and it would make
   memory-based scaling easy to express when it is actively wrong for OSRM.
6. **Accept the reset-to-1 dip and document it.** Rejected: a capacity cliff at the moment you turn
   on autoscaling is the opposite of a production config surface. The seed costs one write.
7. **Assert the replica count until the HPA takes the field.** Two forms of this were written and
   both are wrong, which is why the design now seeds ownership instead of waiting for it. Gating on
   the HPA's `status.desiredReplicas` is unsound: the controller updates its status whether or not
   it wrote `/scale`, so a deployment at its target reports a desired count with nobody owning
   `.spec.replicas`. Gating on `managedFields` fixes the signal and keeps the defect, because the
   HPA only writes `/scale` when its desired count changes — so on a steady deployment the gate
   never opens and the operator asserts the field with `ForceOwnership` forever, reverting any real
   scale-up for a full 600s policy window. See
   [Replica ownership handover](#replica-ownership-handover).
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
    pods Pending for good. Second, for the large regions it is not needed: a correctly sized memory
    request already makes same-region co-location arithmetically impossible there, while leaving
    the useful different-region packing intact. The soft default is what covers the small regions,
    where two pods do fit on one node. Any hard spreading rule shares the first defect,
    including `topologySpreadConstraints` with `whenUnsatisfiable: DoNotSchedule`. It stays
    available through the pass-through; its preconditions are node count > `maxReplicas`, plus one
    spare node for the surge.
11. **Deriving the memory request.** Three shapes were written and all three failed on the input,
    which is why sizing ships as guidance. `5 × spec.storage.size` fails twice over: the "5×" rule
    of thumb is anchored to the source `.osm.pbf` and compiled `.osrm.*` is itself 2–4× the PBF, so
    applying it to a compiled size double-counts — and the direction is wrong, since a serving pod's
    working set is
    about *half* the compiled bytes, `osrm-routed` loading only the blocks it needs. Any multiple of
    `spec.storage.size` fails because that field is user-declared and over-provisioned (the samples
    use `2Gi` for Monaco). And `0.6 × restoreSize`, which looked right because the coefficient was
    measured, fails on a subtler point: `restoreSize` is the **minimum volume size needed to
    rehydrate** a snapshot, not the bytes in it, so for block CSI drivers it tracks the source PVC's
    provisioned capacity — making it an alias for `spec.storage.size`, the input already rejected,
    with a value that changes with the storage driver. Deleting the staged `.osm.pbf` before the
    snapshot is cut reduces *used* bytes and does not move that number. A real derivation needs the
    compiled size measured at build time and recorded on the OSRMDataset; see
    [Open questions](#open-questions-and-future-work).
12. **One anti-affinity across all OSRM pods, not just this deployment's.** Rejected: production
    nodes deliberately carry two or three pods of *different* regions, and forbidding that would
    waste a large amount of capacity for no benefit. The generated selector is scoped to the
    deployment's own labels (invariant 21).

## Impact on earlier proposals and the ADRs

**Proposal 0003** — fills its reserved note that "new serving knobs (HPA, PDB, placement) land under
`spec.serving`" (line 113). Probes stay reserved. Its `spec.serving.replicas` default of `1` is
superseded by an optional field with the same effective behaviour.

**Proposal 0002** — its per-region size table (raw PBF vs compiled `.osrm.*`) is the repo's sizing
reference, and the measurements here both confirm and correct it. `europe` measured 92.97 GiB on
disk against its estimated 90–120 GB, but `central-america` measured 3.46 GiB against an estimated
600 MB–1 GB (3.5–5.8×, the largest relative miss), `asia` 95.28 GiB against 45–60 GB and
`north-america` 79.86 GiB against 30–45 GB, so the table runs low across the range. The code PR
should record the measured figures alongside the estimates, and add the line that matters for
sizing: **a serving pod's working set is roughly half the compiled bytes, not equal to them** — the mistake this
proposal made first, and the reason the guidance is `0.6×` rather than `1×`.

**ADR-0011 (serving resources via SSA)** — needs an `## Amendment` in the code PR. Its scope
sentence names "the serving Deployment and Service"; the HPA and the PDB join that set, under the
same frozen `osrm-operator-serving` manager, the same apply-configuration payloads, and the same
`IsControlledBy` guard.

Two further things the amendment has to record:

- `.spec.replicas` is deliberately **never asserted** in the apply while `autoscaling` is set, so
  that field is left to another owner by design rather than by omission.
- The ownership seed in rule 6 writes a **subresource**, and it is an apply, not an update —
  verified working against a v1.36.1 API server. So "apply-only writes" survives intact, and force
  is justified exactly as this ADR already justifies it: the seed runs only after an uncached read
  confirms nothing but the operator's own apply holds the field. What the amendment adds is that the
  apply surface is no longer only the main resource.

The decision does not change and the apply-only rule is not weakened, so this stays an amendment
rather than a superseding ADR.

**ADR-0009 (lifecycle and cleanup)** — needs an `## Amendment`. Owner-reference GC still covers CR
deletion, but an HPA or PDB whose spec field is *removed* is now explicitly deleted by the
controller, the way superseded datasets already are. Still no finalizers.

**ADR-0010 (exposure stops at the Service)** — unaffected in substance. HPA and PDB are workload
shaping, not exposure. Its phrase "creates and owns the serving `Deployment` and its `Service`"
enumerates the exposure path, not the full owned set; a one-line clarifying note is enough.

**ADR-0006 (RBAC least privilege)** — new markers, verbs mirroring actual calls:

| Group | Resource | Verbs |
| --- | --- | --- |
| `autoscaling` | `horizontalpodautoscalers` | `get;create;patch;delete` |
| `policy` | `poddisruptionbudgets` | `get;create;patch;delete` |
| `apps` | `deployments/scale` | `patch` |

`patch` covers the apply — server-side apply is a PATCH, which is also why the existing
`apps/deployments` and `""/services` rules already pair `create` with `patch` — `delete` covers
rules 9 and 12, and `deployments/scale` covers the rule 6 seed. `scale` is a distinct RBAC resource,
so the existing `deployments` grant does not reach it; `patch` alone suffices there, since nothing
reads the scale object (the count comes from the Deployment) and the seed is an unconditional
apply.
`list;watch` are **not** requested: the operator reads the HPA and the PDB by name, and ADR-0006
grants only verbs actually called. If the watch in
[Open questions](#open-questions-and-future-work) is adopted, they are added then. Regenerate
`config/rbac/role.yaml` and confirm no `forbidden` in the Kind run.

**ADR-0007 (verification and static analysis)** — `hack/render` must emit the generated HPA and PDB
so kube-linter and trivy scan them like the Deployment and Service. Note that kube-linter's
`pdb-min-available` and `pdb-max-unavailable` checks will inspect the rendered PDB, so the render
fixture has to use values that satisfy the rule in the validation table rather than the tempting
`minAvailable: 1`.

**ADR-0001 / ADR-0013** — two new reasons in `api/v1alpha1/conditions.go`; no new condition, no new
reconcile step, and the serving handler keeps owning its pass without logging. One printer column is
added (see [Status and reporting](#status-and-reporting)). If the HPA/PDB watch is adopted later it
needs a generation predicate to avoid re-reconciling on every HPA status write, which ADR-0001
currently forbids — that would be its own amendment, and this proposal does not take it.

**ADR-0005 (pod security baseline)** — unaffected; none of the new fields touch the security context.

## Open questions and future work

1. **Surfacing HPA `behavior`.** Rule 11's policy is not settable, so a user whose cluster restores
   disks faster than the documented cap cannot scale up faster, and one who wants snappier
   scale-down cannot have it. The shape would be a pass-through under `autoscaling`, additive
   whenever it is wanted. Open only as "when does someone ask", not as a design question.
2. **`topologySpreadConstraints`.** The better spreading primitive; deferred (Alternative 9).
3. **Probes** (`spec.serving.probes`) — reserved by 0003, still unspecified.
4. **Documenting VPA as supported.** It works by omission today. Worth a runbook section rather than
   API surface?
5. **`spec.storage` edit class** — 0003's open question, unchanged here. A `serveSize` split would
   interact with autoscaling, since every replica restores its own volume.
6. **A measured compiled size, so the request can be derived.** The blocker is an input, not a
   coefficient: nothing the operator reads measures the compiled dataset's bytes, and
   `restoreSize` — the obvious candidate — is a provisioning minimum that tracks `spec.storage.size`
   on block storage (Alternative 11). The shape of a fix is for the compile Job to record the size
   of the `.osrm.*` set it produced and the dataset controller to surface it on
   `OSRMDatasetStatus`; `0.6 ×` that is then derivable, and it would also give the runbook's
   guidance a number the user does not have to measure. That is new API surface plus Job-to-status
   plumbing, so it is its own change, and it sits naturally with 0003's parked `serveSize` question.
   The coefficient itself still wants confirming on one operator-built region. The ratio's spread
   (0.42–0.57) also differs by region in a way nothing yet explains; `europe` is consistently the
   leanest.
7. **A watch on the owned HPA and PDB.** There is none today — the controller owns the Deployment,
   the Service and the OSRMDataset, and there is no periodic resync — so drift on either object
   (row Q9) converges only when some unrelated trigger causes a pass. A naive `Owns()` would
   re-reconcile on every HPA status write, which is the hot loop ADR-0011 exists to avoid; avoiding
   *that* needs a generation predicate, which ADR-0001 forbids. So this is a real choice between an
   ADR-0001 amendment and accepting slow drift correction, and the proposal takes neither yet.
8. **Sizing guidance under `mmap`.** The figures above are `heap` pods, where the graph is
   anonymous memory. Under `mmap` the same bytes are active page cache: still charged to the cgroup
   and still counted in the working set, but reclaimable under pressure, so the measured number both
   over-reserves and moves with load. A request sized like a `heap` pod is therefore the wrong
   shape, not merely the wrong value, and what the right one is has not been measured.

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
| A write to `/scale` by the **same** manager survives that manager's own no-`replicas` apply | applied at `replicas: 3` as `osrm-operator-serving`, wrote `/scale` to `5` as the same manager, applied again without `replicas` | **5 → 5.** Two entries under one manager name, `(Apply, main)` owning `f:replicas` false and `(Update, scale)` true — the mechanism rule 6 relies on |
| `restoreSize` is not the compiled dataset's size | read the external-snapshotter API: it is "the minimum size of volume required to rehydrate from this snapshot", and `internal/serving/kubernetes.go:277` sizes the serving volume from `spec.storage.size` with the note that it must be ≥ `restoreSize` | **Confirmed.** On block CSI drivers it tracks the source PVC's provisioned capacity, which is why the derivation is deferred (Alternative 11) |
| The HPA writes `/scale` only when desired ≠ current | read the HPA controller's rescale condition | **Source-confirmed, cluster-unverified.** This is what makes both wait-for-the-HPA designs unsound (Alternative 7) |
| Server-side apply works on the `scale` subresource | `PATCH …/deployments/<name>/scale` with `Content-Type: application/apply-patch+yaml` | **Works.** Unforced it returns `409 Conflict` naming the owning manager; forced, `200`. So the seed is an apply and ADR-0011's apply-only rule holds |
| The corrected seed order holds end to end | live 6 → forced `/scale` apply at 6 → main apply without `replicas` → autoscaler writes 9 → main apply again | **6 → 6 → 6 → 9 → 9.** No pass dipped; the final `managedFields` showed the main apply not owning `f:replicas` and the autoscaler's `scale` entry owning it |
| The apply response cannot carry `managedFields` | read `ObjectMetaApplyConfiguration` | **Confirmed.** No `ManagedFields` field, so the seed cannot read ownership from the apply's return value (rule 7) |
| HPA CPU utilisation is a percentage of the CPU **request** | Kubernetes HPA documentation only | **Unverified on a cluster.** It drives the admission rule for `autoscaling`; confirm in the Kind run |
| A live HPA claims `.spec.replicas` the way the probes' writes did | inferred from the scale-subresource probes | **Partly unverified.** The probes used `kubectl` and a raw PATCH, not a live HPA; confirm in the Kind run |
| VPA in-place resize maturity | not checked | **Unverified.** Not relied on — VPA appears only as a rejected alternative |

### Production measurements

Queried 2026-11-04 against a live seven-region OSRM deployment via its Prometheus. This is **not** a
deployment of this operator — it is a hand-rolled deployment of the same workload — so it
establishes the shape of the problem and real sizing practice, not this operator's own behaviour.
That Prometheus holds a production and a staging copy; every figure is filtered to
`routific_env="production"` (14 pods, 2 per region, 7 nodes). Including the staging copy moved each
ratio by under 3%, but the filter is what the figures above are taken from.

| Check | Query | Result |
| --- | --- | --- |
| Peak working set per region | `max by (region) (container_memory_working_set_bytes{…})` | 1.84 GiB (central-america) to 53.07 GiB (asia) |
| Dataset size per region | `max by (region) (kubelet_volume_stats_used_bytes{persistentvolumeclaim=~"osrm-map-.+"})` | 3.46 GiB to 95.28 GiB — a **28× span** |
| **Working set ÷ dataset size** | the two above, per region | **0.421–0.573, mean 0.515.** The basis for the `0.6` coefficient |
| Configured memory request | `max by (region) (kube_pod_container_resource_requests{resource="memory"})` | 0.45–0.75 × dataset size, mean 0.58 — hand-set practice brackets `0.6` |
| Same-region pods per node | `max by (region) (count by (node, region) (…))` | **1 for every region** — no same-region co-location |
| Any OSRM pods per node | `count by (node) (…)` | 5 of 7 nodes carry **2–3** pods, all of *different* regions |
| Per-node memory requests | `topk(3, sum by (node) (…))` | **71, 62, 59.5 GiB** — a second asia pod (+57 GiB) fits nowhere |
| Peak CPU per pod, 7 days | `max_over_time(rate(container_cpu_usage_seconds_total[5m])[7d:10m])` | 0.003–0.99 cores against requests of 1–2.5 cores: **under 40% of request for the busiest region, under 10% for the other six.** This workload is memory-sized, not CPU-sized |
| Node allocatable memory | `kube_node_status_allocatable` | **Not retrievable** — node-level series are aggregated away, so node size is inferred from the per-node request sums, not measured |
| Whether that deployment sets anti-affinity | not determinable from metrics | **Unverified.** The separation is consistent with both an explicit rule and the request arithmetic; the arithmetic alone suffices for the large regions |
| `restoreSize` → working set on an operator-built dataset | not measurable there | **Unverified.** Open question 6; this operator's snapshot is PBF-free by construction, so the quantities should match, but it has not been measured |
| HPA writes Scale only when desired ≠ current | reasoned from the controller's write condition | **Unverified on a cluster.** It is why rule 6 gates on `managedFields`; confirm on Kind in the code PR |
| A real HPA claims `.spec.replicas` the way the probe's `kubectl scale` did | inferred from the scale-subresource probe | **Partly unverified.** The probe used `kubectl scale`, not a live HPA |
| 7-day peak CPU understates bursts | 5m rate sampled at 10m over 7d | **Known limitation.** Sub-minute spikes are smoothed away, so the true instantaneous peak is higher than the figures above |
