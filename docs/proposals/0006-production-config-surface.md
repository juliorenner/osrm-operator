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
- The operator stops asserting `.spec.replicas` while the HPA owns it. That handover is ordered, not
  instant: dropping the field with no other owner resets it to `1` (verified), which would be a
  capacity cliff on a live deployment.
- Serving pods get a **soft** host anti-affinity by default. Two same-region pods on one node cost
  2× memory with no sharing in this architecture, so they are worth separating — but a **hard**
  anti-affinity is deliberately not the default: it would deadlock every dataset swap, and for the
  large regions a correctly sized memory request already separates them on its own.
- Under `loadMode: heap`, the operator **derives a memory request of `0.6 × restoreSize`** when the
  user set none. Measured on a live seven-region production deployment, serving RSS is 0.42–0.57 of
  the compiled dataset across a 28× size span; `0.6` clears every observed peak. Request only, never a
  limit, and an explicit value — including `0` — always wins.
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
- A user-settable HPA `behavior`. The operator picks one conservative policy (rule 9) and does not
  surface the knob.
- A hard anti-affinity. It stays the user's to set; see
  [Placement and memory sizing](#placement-and-memory-sizing).
- Deriving a CPU request, or any memory request under `loadMode: mmap`.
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
    # declaring podAntiAffinity replaces the soft host-level default (rule 13);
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
| `spec.serving.resources.requests.memory` | optional; no admission rule. Unset under `loadMode: heap` means the operator derives it (rule 15); `0` opts out | | `14Gi`, `0`, unset |
| `spec.serving.disruptionBudget` | optional; **exactly one** of `minAvailable` / `maxUnavailable` | both set; neither set | `minAvailable: 1`; `maxUnavailable: "25%"` |
| `.minAvailable` / `.maxUnavailable` | int-or-string; a percentage must match `^[0-9]{1,3}%$` and be 0–100 | `"25 %"`, `"120%"`, `-1` | `1`, `"25%"` |
| `spec.serving.priorityClassName` | optional; max 253 chars; DNS subdomain pattern | `Bad_Name`, `""` | `routing-critical`, `system-cluster-critical` |
| `spec.serving.affinity` | optional; `corev1.Affinity` pass-through, no added validation. Leaving `podAntiAffinity` unset gets the soft host anti-affinity default (rule 12) | | any valid affinity |

The CPU-request rule is the one that is easy to miss. An HPA's CPU utilisation target is a
percentage **of the container's CPU request**. With no request there is nothing to take a percentage
of, the HPA reports `<unknown>`, and it never scales. Rejecting that combination at admission turns a
silent non-event into an error message. The rule has to reject `0` and not merely require the field:
`ComputeQuantities` deliberately permits a zero request, and a target that is a percentage of zero
is the same dead end — reached by a value this proposal elsewhere teaches users to write.

## Rules

Numbered, one line each.

1. `spec.serving.replicas` and `spec.serving.autoscaling` are mutually exclusive.
2. Neither set — the operator asserts `1` replica. This is the pre-0006 behaviour, unchanged.
3. `replicas: N` — the operator asserts `N`.
4. `autoscaling` set — the operator asserts no `.spec.replicas`, except during handover (rule 6).
5. `autoscaling` set — the operator owns one `autoscaling/v2` HorizontalPodAutoscaler whose
   `scaleTargetRef` is the serving Deployment, with `minReplicas`, `maxReplicas`, a single
   `Resource` metric on `cpu` at `Utilization: targetCPUUtilizationPercentage`, and the `behavior`
   of rule 9.
6. **Handover.** On the pass that first adds `autoscaling` the operator keeps asserting the *live*
   replica count and creates the HPA. It omits `replicas` only once it has observed, in the live
   Deployment's `metadata.managedFields`, that a manager other than `osrm-operator-serving` owns
   `.spec.replicas`.
7. Removing `autoscaling` deletes the owned HPA **before** resuming assertion of `replicas`, in that
   order: the apply carries `ForceOwnership`, so asserting the field while a live HPA still drives
   it would start a fight the operator wins once per reconcile and the HPA undoes in between.
8. Autoscaling scales on CPU only. Memory is excluded by design, not by omission.
9. **Both scaling directions are deliberately slow.** Scale up at most one pod per 600s, after a
   120s stabilisation window; scale down at most one pod per 600s, after a 1800s window. The
   operator sets this `behavior` itself and does not surface it.
10. `disruptionBudget` set — the operator owns one `policy/v1` PodDisruptionBudget selecting the
    serving pods. Removing the field deletes it.
11. `priorityClassName` is pass-through onto the pod template, and so is `affinity` except for the
    default in rule 12.
12. When `spec.serving.affinity` declares no `podAntiAffinity`, the operator adds a **preferred**
    pod anti-affinity on `kubernetes.io/hostname`, weight 100, whose selector matches only this
    OSRMDeployment's serving pods.
13. A user-declared `podAntiAffinity` is used as given, with nothing added. The injection is
    per-section: declaring `nodeAffinity` alone does not cost the anti-affinity default.
14. The operator adds no **required** anti-affinity. That stays the user's to set.
15. Under `loadMode: heap`, when `spec.serving.resources.requests.memory` is unset, the operator
    derives it as `0.6 × restoreSize` of the served dataset's VolumeSnapshot, rounded up to a whole
    Mi. It derives no memory **limit**, no CPU request, and nothing at all under `mmap`.
16. An explicit `requests.memory` always wins, including `0`, which is the opt-out.
17. The operator never creates a PriorityClass. An unknown name fails pod admission, and the cause
    appears on the serving Deployment.
18. Every field in `spec.serving` stays **serving-config** class: an edit rolls the Deployment in
    place and never triggers a rebuild, an upstream check, or a dataset swap.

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
ramp. A trip point at 70% leaves 30% headroom, and rule 9 will not deliver a second pod for at least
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

One consequence of rule 15: now that the operator derives `requests.memory` when it is unset,
"leave `resources` unset and VPA is free" no longer holds for memory. `requests.memory: 0` is the
opt-out that restores it, and is the supported way to hand memory sizing to a VPA.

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
`kubelet_volume_stats_used_bytes` on each region's dataset volume; peak RSS is `max` of
`container_memory_working_set_bytes`:

| Region | Dataset on disk | Peak serving RSS | RSS ÷ disk | Configured request | Request ÷ disk |
| --- | --- | --- | --- | --- | --- |
| central-america | 3.46 GiB | 1.84 GiB | 0.53 | 2 GiB | 0.58 |
| australia-oceania | 4.75 GiB | 2.28 GiB | 0.48 | 2.5 GiB | 0.53 |
| south-america | 24.75 GiB | 14.19 GiB | 0.57 | 15 GiB | 0.61 |
| africa | 34.86 GiB | 18.80 GiB | 0.54 | 26 GiB | 0.75 |
| north-america | 79.86 GiB | 39.90 GiB | 0.50 | 45 GiB | 0.56 |
| europe | 92.97 GiB | 39.17 GiB | 0.42 | 42 GiB | 0.45 |
| asia | 95.28 GiB | 53.07 GiB | 0.56 | 57 GiB | 0.60 |
| | | | **0.42–0.57**<br>mean 0.52 | | **0.45–0.75**<br>mean 0.58 |

**Serving RSS is about half the compiled dataset, and the ratio holds across a 28× span of dataset
sizes.** `osrm-routed` loads only the `.osrm.*` blocks it needs, not the whole file set, which is why
serving RSS sits well below the bytes on disk.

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
which is the real reason rule 12 exists, and why the request is not a substitute for it.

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
- Under `loadMode: heap`, when the user set no memory request, the operator derives
  **`requests.memory = 0.6 × restoreSize`** from the served dataset's VolumeSnapshot.

`0.6` is chosen from the table: it clears every measured RSS ratio (max 0.57) and matches what
operators actually configured by hand (0.45–0.75, mean 0.58). It applies cleanly here because **this
operator's snapshot contains only the compiled dataset** — the compile Job deletes the staged
`.osm.pbf` before the snapshot is cut, precisely because `osrm-routed` never reads it — so
`restoreSize` is the same quantity the table's "dataset on disk" column measures.

Three limits on it, each with a reason:

| Limit | Why |
| --- | --- |
| a **request**, never a limit | a request only steers scheduling; a limit near the real footprint would OOMKill on allocator overhead |
| `heap` only | `mmap` keeps the data as reclaimable page cache instead of RSS, so a request sized like this over-reserves. Not yet measured |
| any explicit `requests.memory` wins, including `0` | `0` is the documented opt-out, and the existing validation already permits it |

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

**Why the gate is `managedFields` and not the HPA's own status.** The obvious gate — wait for the
owned HPA to report `status.desiredReplicas` — is unsound. The HPA controller writes the Scale
subresource only when its desired count differs from the current one, but it updates its own status
either way. So a deployment already sitting at the HPA's target gets `desiredReplicas` populated
while **nothing** has ever written `.spec.replicas`; the operator would then drop the field with no
other owner and reset it to 1. Enabling autoscaling on a steady deployment is the common case, not
a corner. The
only question that actually matters is "does another manager own this field", so the rule asks that
directly. This is reasoned from the controller's write condition and **must be confirmed on Kind**
in the code PR.

```mermaid
stateDiagram-v2
  [*] --> OperatorOwned : no autoscaling
  OperatorOwned --> HandingOver : autoscaling added, HPA created
  HandingOver --> HpaOwned : another manager owns .spec.replicas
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
  F --> G{another field manager owns .spec.replicas?}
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
17. A pass that omits `replicas` has already observed another field manager owning
    `.spec.replicas`. The HPA's own status is never the gate.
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
23. The only `resources` leaf the operator may write unasked is `requests.memory`, only under
    `heap`, only when unset, and never as a limit. Every other resource leaf is the user's alone.

Scenario table, in the style of PR #47. Every row becomes a `TestDeploy*` test, written before the
code moves (5m = `terminalRequeueAfter`).

| # | Situation | Replicas asserted | HPA | PDB | Ready | Event | Requeue |
| --- | --- | --- | --- | --- | --- | --- | --- |
| P1 | neither `replicas` nor `autoscaling` | `1` | none | none | T `Ready` | – | – |
| P2 | `replicas: 4` | `4` | none | none | T `Ready` | – | – |
| P3 | `replicas: 4` + `autoscaling` | rejected at admission | – | – | – | – | – |
| P3b | pre-0006 CR with persisted `replicas: 1`, `autoscaling` added | rejected at admission, message names the remedy | – | – | – | – | – |
| P4 | `autoscaling`, nothing served yet | live count | created | – | F `DatasetNotReady` | – | per build |
| P5 | `autoscaling` added while serving 6 pods | `6` (handover) | created | – | T `Ready` | – | – |
| P6 | P5, next pass, another manager owns `.spec.replicas` | omitted | reconciled | – | T `Ready` | – | – |
| P6b | `autoscaling` added at a count the HPA already agrees with, so it never writes Scale | **still asserted** | created | – | T `Ready` | – | – |
| P7 | `autoscaling` → `replicas: 4` | `4` | deleted | – | T `Ready` | – | – |
| P8 | `autoscaling` removed, nothing set | `1` | deleted | – | T `Ready` | – | – |
| P9 | `minReplicas`/`maxReplicas`/target edit | omitted | patched | – | T `Ready` | – | – |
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
| P19 | `priorityClassName` names a missing class | per prior | – | – | T `Ready`, pods not admitted | – | – |
| P20 | any `spec.serving` edit during `RollingOut` | per prior | – | – | T `Ready` (`DatasetUpToDate` stays F `RollingOut`) | – | – |
| P21 | pre-0006 CR with `replicas: 1` persisted | `1` | none | none | T `Ready` | – | – (empty status diff) |

Placement and sizing rows, which turn on the pod template rather than on the conditions:

| # | Situation | Pod template gets |
| --- | --- | --- |
| Q1 | no `affinity` set | the soft host anti-affinity, selector scoped to this deployment |
| Q2 | `affinity` with `nodeAffinity` only | that `nodeAffinity`, **plus** the soft anti-affinity default |
| Q3 | `affinity.podAntiAffinity` declared by the user | exactly what the user declared, nothing added |
| Q4 | `affinity.podAntiAffinity` declared as `required` | the user's required rule, unmodified — the operator does not downgrade it |
| Q5 | `heap`, no `resources` set | a derived `requests.memory` of `0.6 × restoreSize`, nothing else |
| Q5b | `heap`, `requests.memory: 0` | a `0` memory request; no derived value |
| Q5c | `heap`, `requests.memory: 20Gi` | `20Gi`, derivation skipped |
| Q5d | `mmap`, no `resources` set | no `resources` field at all |
| Q5e | derived request larger than any node can fit | rollout stalls; the existing pods keep serving |
| Q6 | `affinity` removed after being set | back to the soft anti-affinity default |
| Q7 | `autoscaling` set | an HPA carrying rule 9's `behavior` in both directions |
| Q8 | `behavior` edited by hand on the owned HPA | reverted on the next apply — the operator asserts it |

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

**The derived memory request also changes existing deployments.** A `heap` deployment with no
memory request gains one on the first reconcile after the upgrade. The failure mode is bounded the
same way as the anti-affinity roll: if the derived request does not fit any node, the new pod stays
Pending and `maxUnavailable: 0` keeps every existing pod serving, so the rollout stalls visibly on
the Deployment's `Progressing` condition rather than dropping traffic. `requests.memory: 0` opts out.

**One exception to "nothing is created": the anti-affinity default changes the pod template.** Every existing deployment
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
   on autoscaling is the opposite of a production config surface. Rule 6 costs one extra pass.
7. **Gate the handover on the HPA's `status.desiredReplicas` instead of on `managedFields`.** This
   was the first form of rule 6, and it is wrong: the HPA controller updates its status whether or
   not it wrote the Scale subresource, so a deployment already at its target reports
   `desiredReplicas` with nobody owning `.spec.replicas`. Reading `managedFields` means parsing
   another manager's bookkeeping, which is why it was not the first choice, but it is the only
   signal that answers the actual question. See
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
11. **Deriving the memory request as `5 × spec.storage.size`.** The first shape considered for the
    derivation, and rejected on both the factor and the input. The "5×" rule of thumb is anchored
    to the source `.osm.pbf`, and compiled `.osrm.*` is itself 2–4× the PBF, so applying 5× to a
    *compiled* size double-counts that ratio — and the direction is wrong: serving RSS is about half the
    compiled bytes, not a multiple of them, because `osrm-routed` loads only the blocks it needs.
    `spec.storage.size` is also the wrong input, being user-declared and over-provisioned (the
    samples use `2Gi` for Monaco). The adopted form uses the snapshot's measured `restoreSize` at
    `0.6×`; see [Placement and memory sizing](#placement-and-memory-sizing).
12. **One anti-affinity across all OSRM pods, not just this deployment's.** Rejected: production
    nodes deliberately carry two or three pods of *different* regions, and forbidding that would
    waste a large amount of capacity for no benefit. The generated selector is scoped to the
    deployment's own labels (invariant 22).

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
sizing: **serving RSS is roughly half the compiled bytes, not equal to them** — the mistake this
proposal made first, and the reason the derived request is `0.6×` rather than `1×`.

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

`patch` covers the apply, `delete` covers rules 7 and 10. Regenerate `config/rbac/role.yaml` and
confirm no `forbidden` in the Kind run.

**ADR-0007 (verification and static analysis)** — `hack/render` must emit the generated HPA and PDB
so kube-linter and trivy scan them like the Deployment and Service.

**ADR-0001 / ADR-0013** — two new reasons in `api/v1alpha1/conditions.go`; no new condition, no new
reconcile step, and the serving handler keeps owning its pass without logging.

**ADR-0005 (pod security baseline)** — unaffected; none of the new fields touch the security context.

## Open questions and future work

1. **Surfacing HPA `behavior`.** Rule 9's policy is not settable, so a user whose cluster restores
   disks faster than the documented cap cannot scale up faster, and one who wants snappier
   scale-down cannot have it. The shape would be a pass-through under `autoscaling`, additive
   whenever it is wanted. Open only as "when does someone ask", not as a design question.
2. **`topologySpreadConstraints`.** The better spreading primitive; deferred (Alternative 9).
3. **Probes** (`spec.serving.probes`) — reserved by 0003, still unspecified.
4. **Documenting VPA as supported.** It works by omission today. Worth a runbook section rather than
   API surface?
5. **`spec.storage` edit class** — 0003's open question, unchanged here. A `serveSize` split would
   interact with autoscaling, since every replica restores its own volume.
6. **Confirming `0.6` on an operator-built dataset.** The coefficient comes from a deployment that
   is not this operator, whose dataset volumes were measured as a whole. This operator's snapshot is
   PBF-free by construction, so the two quantities should be the same thing — but the code PR should
   verify it on one real region, comparing the VolumeSnapshot's `restoreSize` with the serving pod's
   peak working set, before `0.6` is treated as settled. The ratio's spread (0.42–0.57) also differs
   by region in a way nothing yet explains; `europe` is consistently the leanest.
7. **Sizing guidance under `mmap`.** The measured figures are working-set bytes, which for an
   mmap'd dataset include reclaimable page cache charged to the cgroup. A request sized like a
   `heap` pod would over-reserve; what the right number is has not been measured.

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

Queried 2026-11-04 against a live seven-region OSRM deployment via its Prometheus. This is **not** a
deployment of this operator — it is a hand-rolled deployment of the same workload — so it
establishes the shape of the problem and real sizing practice, not this operator's own behaviour.
That Prometheus holds a production and a staging copy; every figure is filtered to
`routific_env="production"` (14 pods, 2 per region, 7 nodes). Including the staging copy moved each
ratio by under 3%, but the filter is what the figures above are taken from.

| Check | Query | Result |
| --- | --- | --- |
| Peak RSS per region | `max by (region) (container_memory_working_set_bytes{…})` | 1.84 GiB (central-america) to 53.07 GiB (asia) |
| Dataset size per region | `max by (region) (kubelet_volume_stats_used_bytes{persistentvolumeclaim=~"osrm-map-.+"})` | 3.46 GiB to 95.28 GiB — a **28× span** |
| **RSS ÷ dataset size** | the two above, per region | **0.421–0.573, mean 0.515.** The basis for the `0.6` coefficient |
| Configured memory request | `max by (region) (kube_pod_container_resource_requests{resource="memory"})` | 0.45–0.75 × dataset size, mean 0.58 — hand-set practice brackets `0.6` |
| Same-region pods per node | `max by (region) (count by (node, region) (…))` | **1 for every region** — no same-region co-location |
| Any OSRM pods per node | `count by (node) (…)` | 5 of 7 nodes carry **2–3** pods, all of *different* regions |
| Per-node memory requests | `topk(3, sum by (node) (…))` | **71, 62, 59.5 GiB** — a second asia pod (+57 GiB) fits nowhere |
| Peak CPU per pod, 7 days | `max_over_time(rate(container_cpu_usage_seconds_total[5m])[7d:10m])` | 0.003–0.99 cores against requests of 1–2.5 cores: **under 40% of request for the busiest region, under 10% for the other six.** This workload is memory-sized, not CPU-sized |
| Node allocatable memory | `kube_node_status_allocatable` | **Not retrievable** — node-level series are aggregated away, so node size is inferred from the per-node request sums, not measured |
| Whether that deployment sets anti-affinity | not determinable from metrics | **Unverified.** The separation is consistent with both an explicit rule and the request arithmetic; the arithmetic alone suffices for the large regions |
| `restoreSize` → RSS on an operator-built dataset | not measurable there | **Unverified.** Open question 6; this operator's snapshot is PBF-free by construction, so the quantities should match, but it has not been measured |
| HPA writes Scale only when desired ≠ current | reasoned from the controller's write condition | **Unverified on a cluster.** It is why rule 6 gates on `managedFields`; confirm on Kind in the code PR |
| A real HPA claims `.spec.replicas` the way the probe's `kubectl scale` did | inferred from the scale-subresource probe | **Partly unverified.** The probe used `kubectl scale`, not a live HPA |
| 7-day peak CPU understates bursts | 5m rate sampled at 10m over 7d | **Known limitation.** Sub-minute spikes are smoothed away, so the true instantaneous peak is higher than the figures above |
