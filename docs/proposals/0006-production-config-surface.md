# Proposal 0006 — Production config surface

|                          |                                                                                              |
| ------------------------ | -------------------------------------------------------------------------------------------- |
| **Status**               | Provisional (draft for discussion)                                                           |
| **Authors**              | @juliorenner                                                                                 |
| **Created**              | 2026-10-19                                                                                   |
| **Supersedes (in part)** | [Proposal 0003](./0003-osrmdeployment-api.md) — its reserved "new serving knobs (HPA, PDB, placement, probes)" note, all but probes |
| **Tracking issue**       | [#20](https://github.com/juliorenner/osrm-operator/issues/20)                                |

> This is the design of record for the OSRMDeployment production config surface: how many pods run,
> how they are placed, and how they survive disruption. Proposal 0003 reserved this ground — "New
> serving knobs (HPA, PDB, placement, probes) land under `spec.serving`" — and left it unspecified.
> This delivers all of it but probes.

## Summary

- `spec.serving` gains four fields: `autoscaling`, `disruptionBudget`, `affinity`,
  `priorityClassName`.
- **The OSRMDeployment declares its own `scale` subresource**, so an autoscaler targets the custom
  resource rather than the Deployment the operator owns. This is the standard way to make a CRD
  scalable, and `kubectl scale osrmdeployment` starts working as a side effect.
- `spec.serving.replicas` is therefore always the pod count: the user sets it, or the HPA writes it.
  There is no second field to keep consistent with it and nothing to reject at admission.
- `autoscaling` present means the operator owns one `autoscaling/v2` HorizontalPodAutoscaler whose
  `scaleTargetRef` is the **OSRMDeployment**. It bounds and drives `replicas`; it does not replace it.
- Autoscaling scales on **CPU only**. OSRM memory is a step function of the dataset, not of load, so
  scaling on memory is wrong here.
- Because the autoscaler writes the CR and the operator writes the Deployment, **each field has one
  writer**. The operator asserts `.spec.replicas` on the Deployment from its own spec exactly as it
  did before autoscaling existed, so there is no field-ownership contention to manage.
- A third-party autoscaler (KEDA, custom metrics) works against the same subresource with no
  operator change, so no escape hatch is needed.
- Serving pods get a **soft** host anti-affinity by default. Two same-region pods on one node cost
  2× memory with no sharing in this architecture, so they are worth separating — but a **hard**
  anti-affinity is deliberately not the default: it would deadlock every dataset swap, and for the
  large regions a correctly sized memory request already separates them on its own.
- Memory sizing is **documented, not derived.** Measured per-region figures go in the runbook: a
  serving pod's working set is 0.42–0.57 of the compiled dataset across a 28× size span. A derived default is deferred — the operator has no input that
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
- [How autoscaling drives the pod count](#how-autoscaling-drives-the-pod-count)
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

Horizontal scaling is the one that is blocked, and the reason is worth stating precisely because it
shapes the design. The operator asserts `.spec.replicas` on the serving Deployment on every apply
under `osrm-operator-serving` with `ForceOwnership` (`internal/serving/kubernetes.go:161,167` and
`:81-86`). An autoscaler pointed at that Deployment would be overwritten on every reconcile — two
controllers writing one field. The fix is not to arbitrate that contention but to avoid it: give the
autoscaler a different field to write, on the custom resource, and let the operator keep sole
ownership of the Deployment's.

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
- An operator-managed KEDA or custom-metrics autoscaler. None is needed: the `scale` subresource is
  the standard target, so anything that scales a workload can drive this CR without operator help.
- A user-settable HPA `behavior`. The operator picks one conservative policy (rule 6) and does not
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
    # The pod count. Set it yourself, or let the HPA write it — same field either way.
    replicas: 6
    # Bounds and drives `replicas` above. Omit it for a fixed count.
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
      minAvailable: 1                     # or maxUnavailable, never both; minAvailable must
                                          # stay below the floor (minReplicas when autoscaling)
    priorityClassName: routing-critical
    # declaring podAntiAffinity replaces the soft host-level default (rule 10);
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

A fixed count is the same field with the `autoscaling` block left out:

```yaml
  serving:
    replicas: 3
```

### The CRD declares a `scale` subresource

This is what lets an autoscaler target the custom resource, and it is the whole reason the design
has no ownership problem to solve:

```yaml
subresources:
  status: {}
  scale:
    specReplicasPath: .spec.serving.replicas
    statusReplicasPath: .status.replicas
    labelSelectorPath: .status.selector
```

`specReplicasPath` must be a JSON path under `.spec` with no array notation, which the nested path
satisfies — verified against a v1.36.1 API server. `labelSelectorPath` is required for an HPA to
work at all and must point at a **string** holding a serialized selector, so `status` gains
`replicas` and `selector`; the operator maintains both.

What the operator generates from the `autoscaling` block, for reference — none of it is settable:

```yaml
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
spec:
  scaleTargetRef:
    apiVersion: osrm.juliorenner/v1alpha1   # the CR, not the Deployment
    kind: OSRMDeployment
    name: europe-car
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
| `spec.serving.replicas` | optional; minimum 1; CRD default `1`, unchanged from Slice 1. Writable through the `scale` subresource, so an autoscaler sets it too | `0` | `1`, `6`, `8` |
| `spec.serving` | optional, and defaults to `{}` so that the `replicas` default below it always applies. Without that, a manifest leaving `spec.serving` out has no `.spec.serving.replicas` at all — defaulting does not descend into an absent object — and `GET /scale` fails with an internal error, which no autoscaler can work with | | unset; any serving block |
| `spec.serving.autoscaling` | optional; may be set alongside `replicas`, which it then drives | | unset; present with or without `replicas` |
| `.minReplicas` | required in the group; minimum 1 | `0`, unset | `2` |
| `.maxReplicas` | required in the group; minimum 1; not below `minReplicas` | `maxReplicas: 2` with `minReplicas: 5` | `10` |
| `.targetCPUUtilizationPercentage` | optional; 1–100; default 60 | `0`, `150` | `60`, `75` |
| autoscaling needs a **non-zero** CPU request | CEL: `autoscaling` requires `spec.serving.resources.requests.cpu`, and that value must be above `0` | `autoscaling` with no `resources.requests.cpu`; `autoscaling` with `requests.cpu: "0"` | `autoscaling` + `requests.cpu: "2"` |
| `spec.serving.disruptionBudget` | optional; **exactly one** of `minAvailable` / `maxUnavailable` | both set; neither set | `minAvailable: 1`; `maxUnavailable: "25%"` |
| `.minAvailable` / `.maxUnavailable` | int-or-string; the percentage form matches `^([0-9]{1,2}\|100)%$`; the whole-number form stays between `0` and `2147483647`, since a larger number is stored and then decodes into nothing, which breaks every typed client listing the resource | `"25 %"`, `"120%"`, `-1`, `2147483648` | `1`, `"25%"` |
| the budget must leave room to evict | CEL, against the **floor** F — `autoscaling.minReplicas` when `autoscaling` is set, otherwise `spec.serving.replicas`. Three rules: reject integer `minAvailable >= F`; reject percentage `minAvailable` P when `P * F > 100 * (F - 1)`; reject any `maxUnavailable` that **resolves** to zero — tested by value, `int(…) == 0`, not by spelling | `minAvailable: 2` at F=2; `minAvailable: 4` with `minReplicas: 2`, whatever `replicas` says; `minAvailable: "51%"` at F=2; `minAvailable: "67%"` at F=3; `maxUnavailable: 0`; `maxUnavailable: "0%"`; `maxUnavailable: "00%"` | `minAvailable: 1` at F=2; `minAvailable: 3` with `minReplicas: 5`; `minAvailable: "50%"` at F=2; `maxUnavailable: 1`; `maxUnavailable: "25%"` at any floor |
| `spec.serving.priorityClassName` | optional; max 253 chars; DNS subdomain pattern | `Bad_Name`, `""` | `routing-critical` |
| `spec.serving.affinity` | optional; `corev1.Affinity` pass-through, no added validation. Leaving `podAntiAffinity` unset gets the soft host anti-affinity default (rule 9) | | any valid affinity |

**Why `replicas` and `autoscaling` are no longer mutually exclusive.** In an earlier draft they were
alternatives, and the exclusion needed the CRD default removed so that "unset" was observable. With
the autoscaler writing `replicas` itself, the two stop competing: `replicas` is the count and
`autoscaling` is the policy that moves it, exactly as a Deployment and its HPA relate. That removes
a CEL rule, a schema change to a shipped field, and the migration trap that came with it — every
pre-0006 CR carries a defaulted `replicas: 1` that `kubectl apply` would not have pruned.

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
**The floor is `minReplicas`, not `replicas`, whenever autoscaling is on.** This is the part that is
easy to get backwards, and getting it backwards admits the deadlock the rule exists to prevent.
`replicas` is where the count happens to be right now; `autoscaling.minReplicas` is how far down the
HPA may take it. A budget of `minAvailable: 4` against `replicas: 5` and `minReplicas: 2` passes a
`replicas`-based check and then deadlocks the first night the HPA walks the count to 2 — four
required available out of two running, zero disruptions allowed, drains hung. The reverse mistake is
equally real: `minAvailable: 3` with `minReplicas: 5` is a correct budget that a `replicas`-based
check would reject, because `replicas` carries its CRD default of 1.

Note that `spec.serving.replicas` is **always present** once the API server applies its default, so
a CEL rule cannot test whether the user set it. The floor is therefore chosen by whether
`autoscaling` is set, not by whether `replicas` is.

**The `minAvailable` percentage needs arithmetic, and CEL can do it.** An earlier draft claimed CRD
validation could not parse a percentage string and pushed the problem to the runbook. That was wrong
— verified against a v1.36.1 API server, `int(self.minAvailable.replace('%',''))` evaluates, so the
comparison is expressible and the rule is complete rather than approximate. It is needed because
`"100%"` is not the only deadlocking percentage: `minAvailable` resolves with **round-up**, so at a
floor of 2 everything from `"51%"` demands both pods.

**`maxUnavailable` needs no such rule, and an earlier draft wrongly added one.** Both fields round
the same way — the disruption controller passes `roundUp=true` for `maxUnavailable` as well as for
`minAvailable` (`pkg/controller/disruption/disruption.go:826` and `:845` in Kubernetes 1.36). So
`maxUnavailable: "25%"` at two replicas resolves to `ceil(0.5) = 1`, leaving `desiredHealthy = 1`
and permitting an eviction. Since `ceil(P·F/100) >= 1` for every `P >= 1`, **the only
`maxUnavailable` that can deadlock is one that resolves to zero** — and that is tested by value, not
by spelling. The shape pattern admits `"00%"` as readily as `"0%"`, and a rule written against
either literal misses the other; `int(self.maxUnavailable.replace('%','')) == 0` catches both, and
anything a future pattern change lets through. Verified on a v1.36.1 API server: `"0%"` and `"00%"`
rejected, `"25%"` accepted. A draft of this section asserted the opposite
from the Deployment `rollingUpdate` semantics, where `maxUnavailable` really does round down, and
briefly shipped a rule that rejected a correct budget. Both rounding directions are now in the
Verification record with their upstream lines, which is what would have caught it.

**What validation deliberately does not cover.** The `system-node-critical` and
`system-cluster-critical` priority classes are only usable in `kube-system`, but CRD validation
cannot express that: a CEL rule on this resource can reach `metadata.name` and not
`metadata.namespace`. The implementable approximation — reject any name starting with `system-` —
would wrongly reject a legitimately `kube-system`-namespaced OSRMDeployment, for a case the Priority
admission plugin already rejects with a clear message. So the operator passes the name through and
lets admission speak.

## Rules

Numbered, one line each.

1. `spec.serving.replicas` is the pod count, defaulting to `1`. The operator asserts it on the
   serving Deployment on every apply, exactly as it did before autoscaling existed.
2. The OSRMDeployment exposes a `scale` subresource over `spec.serving.replicas`, with
   `status.replicas` and `status.selector` as its status half. The operator maintains both status
   fields.
3. `autoscaling` set — the operator owns one `autoscaling/v2` HorizontalPodAutoscaler whose
   `scaleTargetRef` is **this OSRMDeployment**, with `minReplicas`, `maxReplicas`, a single
   `Resource` metric on `cpu` at `Utilization: targetCPUUtilizationPercentage`, and the `behavior`
   of rule 6.
4. Removing `autoscaling` deletes the owned HPA. `spec.serving.replicas` keeps whatever value it
   last held, so the pod count does not jump in either direction.
5. Autoscaling scales on CPU only. Memory is excluded by design, not by omission.
6. **Both scaling directions are deliberately slow.** Scale up at most one pod per 600s, after a
   120s stabilisation window; scale down at most one pod per 600s, after a 1800s window. The
   operator sets this `behavior` itself and does not surface it.
7. `disruptionBudget` set — the operator owns one `policy/v1` PodDisruptionBudget selecting the
   serving pods, with `unhealthyPodEvictionPolicy: AlwaysAllow`. Removing the field deletes the
   **owned** PDB, on the same ownership guard as the apply.
8. `priorityClassName` is pass-through onto the pod template, and so is `affinity` except for the
   default in rule 9.
9. When `spec.serving.affinity` declares no `podAntiAffinity`, the operator adds a **preferred**
   pod anti-affinity on `kubernetes.io/hostname`, weight 100, whose selector matches only this
   OSRMDeployment's serving pods.
10. A user-declared `podAntiAffinity` is used as given, with nothing added. The injection is
    per-section: declaring `nodeAffinity` alone does not cost the anti-affinity default.
11. The operator adds no **required** anti-affinity, and derives no `resources`. Both stay the
    user's to set.
12. The operator never creates a PriorityClass. An unknown name fails pod **admission**, so no pod
    object is created, the ReplicaSet reports `FailedCreate`, and the operator does **not** notice
    at all — its stall detector requires at least one updated replica to exist. The deployment
    keeps reporting `Ready` on its old pods, or stays `Deploying` on a first deploy. See
    [Open questions](#open-questions-and-future-work).
13. Every field in `spec.serving` stays **serving-config** class: a user edit rolls the Deployment
    in place and never triggers a rebuild, an upstream check, or a dataset swap. An autoscaler's
    write to `replicas` is the documented exception — it changes no dataset intent, but it does
    bump `generation`, which is not inert; see invariant 20.

### Why the PDB allows evicting unhealthy pods

`unhealthyPodEvictionPolicy` defaults to `IfHealthyBudget`, which counts a not-yet-ready pod against
the budget and refuses to evict it. A serving pod is not ready for a long time by design: the startup
probe allows 2s × 1200 = **40 minutes** while the pod restores its snapshot and loads the graph. Under
the default policy a node drain that overlaps any rollout or scale-up would block for up to 40
minutes per pod, for pods that are not serving traffic anyway. `AlwaysAllow` lets those be evicted while
still protecting the pods that *are* serving.

### Why both directions are slow

Scaling here is asymmetric in cost, so the `behavior` is asymmetric in caution.

| | Cost | Policy | Reason |
| --- | --- | --- | --- |
| up | minutes — a snapshot restore plus a multi-GB graph load | 1 pod / 600s, 120s window | 600s is **6 pods per hour**, at or under the ~6 disk-restores **per snapshot** per target zone per hour that GCP Compute Engine allows (proposal 0002). The cap is per snapshot, and each OSRMDeployment restores its own, so deployments sharing a zone do not share this budget — the arithmetic holds per deployment. Past the cap the excess pods stall `Pending` until the window resets |
| down | instant, and free | 1 pod / 600s, 1800s window | removing a pod is cheap but *re-adding* one costs the scale-up price, so flapping is expensive in one direction only. A 30-minute window means a pod is removed only after demand stayed low for 30 minutes |

In practice scale-up is slower than the policy allows, because the HPA treats a not-yet-ready pod as
using none of its request and will not count it toward the metric. A serving pod is unready for up
to the 40-minute startup window, so the real bound is one pod per *readiness* rather than one per
600s, and the 120s scale-up stabilisation window is effectively dead weight. The policy is still
worth setting: it is what holds when pods become ready quickly, on a small region.

Kubernetes' own defaults are the opposite of what this workload wants: scale-up may double the pod
count or add 4 pods every 15 seconds, and scale-down needs only a 300s window. Both are reasonable
for a cheap stateless pod and wrong for one that restores a disk.

**The policy bounds metric-driven scaling only.** When the current count falls outside
`[minReplicas, maxReplicas]` the HPA corrects it directly, before the behavior policies are applied
— in *both* directions. Row P9b notes this for the ceiling, where it costs nothing. It matters far
more for the floor: raising `minReplicas` from 2 to 8 adds six pods **at once**, six simultaneous
restores of one snapshot in one zone, against the very cap this rule was written to respect. Raise
`minReplicas` in steps, and say so in the runbook. The same path fires whenever the count is pushed
below the floor — see the pruning hazard in
[Compatibility and rollout](#compatibility-and-rollout).

**Why the CPU target defaults to 60, not the conventional 70–80.** It follows from the same slow
ramp. A trip point at 70% leaves 30% headroom, and rule 6 will not deliver a second pod for at least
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

### What a serving pod actually uses

Measured 2026-11-04 on a running deployment of the same workload — **not** this operator. Dataset
size is `kubelet_volume_stats_used_bytes` on each region's dataset volume; peak memory is `max` of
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

| Region | Dataset on disk | Peak working set | Working set ÷ disk |
| --- | --- | --- | --- |
| central-america | 3.46 GiB | 1.84 GiB | 0.53 |
| australia-oceania | 4.75 GiB | 2.28 GiB | 0.48 |
| south-america | 24.75 GiB | 14.19 GiB | 0.57 |
| africa | 34.86 GiB | 18.80 GiB | 0.54 |
| north-america | 79.86 GiB | 39.90 GiB | 0.50 |
| europe | 92.97 GiB | 39.17 GiB | 0.42 |
| asia | 95.28 GiB | 53.07 GiB | 0.56 |
| | | | **0.42–0.57**<br>mean 0.52 |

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

**1. For the large regions, a right-sized request already separates same-region pods.** In the
measured deployment no node carried two pods of the *same* region, while most nodes carried two or
three pods of *different* regions. Node capacity was not measured (see the
[Verification record](#verification-record)), so this is an inference rather than a measurement —
but a second `asia` pod needs a further 57 GiB (0.6 × its dataset) on a node that already holds
other regions, which on a commonly sized node does not fit.

**For the small regions it does not hold.** Two `central-america` pods at about 2 GiB each (0.6 × the
dataset) fit on any node with room to spare. There, the soft anti-affinity is the only thing separating them —
which is the real reason rule 9 exists, and why the request is not a substitute for it.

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
memory request, which clears every measured working-set ratio (max 0.57). The runbook carries it with the per-region figures.

Deriving that automatically is deferred, and not for want of a coefficient: the operator has no
input that measures the compiled bytes. The one candidate, the VolumeSnapshot's `restoreSize`, is a
*provisioning minimum* rather than a data size, so on block storage it tracks `spec.storage.size` —
the very input [Alternative 8](#alternatives-considered) rejects. Closing that needs a measured
size recorded at build time; see [Open questions](#open-questions-and-future-work).

The two mechanisms cover different failures, which is why neither replaces the other:

| Failure | Prevented by |
| --- | --- |
| OOMKill from 2× footprint on an undersized node | a correctly sized memory request, which the user sets |
| Losing two replicas when one node goes | the soft anti-affinity, plus the PDB |
| Neither, on a node genuinely large enough for both | nothing needed — co-location is harmless |

## How autoscaling drives the pod count

The HPA writes `spec.serving.replicas` on the OSRMDeployment, through the `scale` subresource. The
operator reads its own spec and writes `.spec.replicas` on the Deployment. Each field has exactly
one writer:

| Field | Written by |
| --- | --- |
| `OSRMDeployment` → `.spec.serving.replicas` | the user, or the autoscaler |
| `Deployment` → `.spec.replicas` | the operator, only |

That is the entire mechanism. The operator's serving apply is unchanged from Slice 1: it asserts a
replica count read from its own spec, and nothing else writes that field.

### Why the autoscaler targets the CR and not the Deployment

Pointing an HPA at the Deployment is the obvious shape and it does not work here, because the
operator also writes that Deployment under server-side apply. Two controllers would be writing one
field, and every way out is worse than avoiding it:

- The operator keeps asserting `replicas` — it overwrites the HPA on every reconcile, and with
  `ForceOwnership` it wins each pass while the HPA undoes it in between.
- The operator stops asserting it — server-side apply prunes the field, and with no other owner the
  API server defaults it to `1`. **Measured: a Deployment at `replicas: 5` applied again without
  the field went to 1.**
- The operator waits for the HPA to take the field first, then stops — the HPA writes the scale
  subresource *only* when its desired count differs from the current one, so on a steady deployment
  it never writes, the wait never ends, and the operator is back to the first case indefinitely.

Every one of those needs the operator to reason about who owns a field it does not exclusively
control. Targeting the CR removes the question rather than answering it.

### The one cost: `generation` moves without a human

> **Superseded (2026-12-24).** The cost below no longer exists: a `SwapFailed` verdict now names
> its dataset in `status.datasetSwap.failedDataset` and holds while that dataset is the target, whatever
> the replica count ([proposal 0009 amendment](./0009-scale-to-zero.md#amendment-2026-12-24-a-failed-swap-belongs-to-its-dataset)).
> Accepting it was wrong at zero: the scale-up started every pod on the failed dataset. The text
> stays as the record of the earlier reasoning.

A write through the `scale` subresource is a write to `.spec`, so it bumps the CR's
`metadata.generation` — **measured: 1 → 2 on a scale write**. That matters because one mechanism
treats a generation change as "the user edited the spec": a persisted `SwapFailed` verdict is
scoped by `cond.ObservedGeneration == dep.Generation` (`internal/serving/swap.go:96`), so an
autoscale makes an abandoned swap look retryable.

This is accepted, not worked around, for three reasons.

It is not a new failure class. Any spec edit already re-arms that verdict — 0005 says so in its own
edit-class table, and editing `spec.upgrade.schedule` has nothing to do with a stalled rollout
either. Autoscaling raises the rate of something the design already signed up for.

The rate is self-limiting, though not for the reason that first looks obvious. On the pass that
gives up, the operator points the template back at the **served** dataset, so a later bump does not
find a template already aimed at the target: it re-arms the verdict and the next pass applies the
target again — a full rollout, one surge pod, one snapshot restore. What it cannot do is compound.
While that rollout runs `DatasetUpToDate` reads `RollingOut` rather than `SwapFailed`, so there is
no verdict left to re-arm and further bumps change nothing until it stalls again at the 45-minute
progress deadline. The cost is therefore about one rollout per 45 minutes whatever the load — more
than a no-op, and still bounded by the deadline rather than by how often the autoscaler writes.

Nothing is incorrect, only wasteful. Without suppression the attempt happens and the stall-and-revert
path handles it, with `maxUnavailable: 0` keeping traffic up throughout.

The residual, stated so it is not a surprise: a deployment sitting in `SwapFailed` burns about one
snapshot restore per 45 minutes against the ~6-per-snapshot-per-zone-per-hour budget its own
scale-ups draw on, and spends most of its time `Progressing`, which stops being a useful signal for
that deployment. It also buys something: a stall the user fixes — a selector that matched no node —
now recovers on the next retry with no edit and no recompile.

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
a foreign HPA holding the generated name would be driving `spec.serving.replicas` on a deployment
the operator is supposed to manage.

**One new printer column**, `Replicas` from `.spec.serving.replicas`, at **priority 0** — visible in
plain `kubectl get`, not only under `-o wide`. Because that field is always the live count, set by
the user or written by the autoscaler, a single JSONPath answers "how many pods". Priority 0 is
deliberate and differs from this repo's existing `Tracking` and `NextCheck` columns, which are
priority 1: those are diagnostics, whereas the anti-goal here is specifically that plain
`kubectl get osrmdeployment` must answer the question. The CRD default of `1` keeps the column
populated on a CR that never mentions the field.

### The status half of the scale subresource

`status.replicas` and `status.selector` exist for the subresource, not for display, and both need
saying precisely because an autoscaler reads them.

| Field | Value | Why not the obvious alternative |
| --- | --- | --- |
| `status.replicas` | the **serving Deployment's** `status.replicas` — pods that actually exist | mirroring `spec.serving.replicas` would report desired-as-actual. The operator's own CPU HPA does not read it (a `Resource` metric counts pods through the selector), but `Object` and `External` `AverageValue` metrics divide by it — which is exactly the third-party autoscaler case this design promises to support. It is also what a Deployment's own `/scale` reports |
| `status.selector` | the serialized form of the operator's own pod labels, `osrm.juliorenner/deployment=<name>` | it must match the labels the pod template actually carries. An empty selector gives `ScalingActive=False` with `InvalidSelector`; one that matches no pods gives `FailedGetResourceMetric`. Either way the HPA sits at `<unknown>` — the third anti-goal, by another route |

**Who writes them.** The same step that writes the served triple, beside `recordServed`, since the
serving outcome already carries the live Deployment and ADR-0013 allows one writer per concept.

**When the pass does not reach it.** A `DeploymentConflict` or `ServiceConflict` aborts the pass
before step 4 and returns an empty outcome, so the controller never holds a live Deployment to read
from; the two new conditions do not abort, because they are outcome fields rather than sentinels.
Both status fields are therefore written in step 4 whenever the pass applied the Deployment — on
every such pass, not only on a completed rollout — and a conflict pass leaves the previous values
standing.

Publishing a foreign object's counts would be wrong anyway: on a `DeploymentConflict` the live
Deployment is not this CR's, so its `status.replicas` counts someone else's pods and the operator's
selector may match none of them.

### Generated names

The HPA and the PDB take the OSRMDeployment's own name, as the Deployment and Service already do
(`GetServingName` and `GetServiceName` both return `dep.Name`). The design adds the matching
accessors rather than inlining the string, so the conflict guards and the tests name one source.
This matters more than it looks: the two new `Ready` reasons are *about* collisions on these
names.

## The reconcile pass

No new step. The HPA and the PDB are serving resources, so they belong to the serving handler that
step 3 already calls (ADR-0013: one step, one handler).

```mermaid
flowchart TB
  A[Step 3: serving handler] --> B{servable target, or something served?}
  B -->|neither| C[Return — no writes this pass]
  B -->|yes| I[Deployment: guard then apply, asserting replicas]
  I --> J[Service: guard then apply]
  J --> K{autoscaling set?}
  K -->|yes| L[HPA: guard then apply]
  K -->|no| E[Delete an owned HPA, if any]
  L --> M{disruptionBudget set?}
  E --> M
  M -->|yes| N[PDB: guard then apply]
  M -->|no| O[Delete an owned PDB, if any]
  N --> P[Outcome to the controller]
  O --> P
```

Two things in that order are deliberate. The pass **returns before any write** when there is no
servable target and nothing served, which is why a first deploy creates no HPA or PDB and why the
"delete an owned object" branches do not run before the first serve. And the **HPA is guarded last**,
after the serving path is reconciled, so a foreign HPA holding the generated name cannot block a
dataset swap or a pod-template fix.

**That second guarantee needs the conflict carried as an outcome, not raised as a sentinel.** The
controller's existing sentinel handling returns early, before the step that records the served
dataset and before dataset garbage collection. If an HPA conflict took that path it would freeze
`status.served` and `DatasetUpToDate` mid-swap, leave superseded datasets and their snapshots
unreleased, and — because the upgrade handler treats a `RollingOut` reason as a rollout in flight —
defer every scheduled upstream check for as long as the foreign object existed. A foreign HPA would
then block far more than it has any business blocking. So `AutoscalerConflict` and
`DisruptionBudgetConflict` are fields on the serving outcome: the pass completes, the conditions are
set at the usual chokepoint, and only the object that is actually contended goes unreconciled.

The `scaleTargetRef` points at the OSRMDeployment, which exists by definition, so there is no
ordering constraint between creating the HPA and creating the Deployment — one less thing to get
right than when the HPA targeted the Deployment.

Each new object follows ADR-0011 unchanged: one `Get`-then-apply path per reconcile,
`metav1.IsControlledBy` guard before the write, `ForceOwnership` only over a verified-owned object,
and a client-go apply configuration as the payload.

## Contract

Invariants, in addition to PR #47's eight and 0005's 9–14:

15. The controller never writes `.spec` of its own CR. It reads `spec.serving.replicas` and asserts
    it on the Deployment; the autoscaler writes it through the `scale` subresource, and the
    operator is not that autoscaler.
16. `.spec.replicas` on the serving Deployment has exactly one writer, the operator, on every pass
    and in every mode. No field is shared between two controllers.
17. The operator owns at most one HPA and at most one PDB per OSRMDeployment, both named
    deterministically from the CR and both carrying its controller owner reference.
18. An HPA or PDB the operator owns is deleted on the pass that stops wanting it. Owner-reference GC
    (ADR-0009) still covers CR deletion; no finalizer is added.
19. Deleting the `autoscaling` block never changes the pod count **on its own**:
    `spec.serving.replicas` keeps the value the autoscaler last wrote. This holds for an edit that
    touches only `autoscaling` — `kubectl edit`, a JSON patch. A GitOps re-apply that removes the
    block *and* carries a stored `replicas` writes that stored value, which is a scale-down like any
    other; see [Compatibility and rollout](#compatibility-and-rollout).
20. No edit to `spec.serving` reaches the dataset side: no rebuild, no upstream check, no swap. A
    write to `spec.serving.replicas` through the `scale` subresource bumps `generation`, the
    reason the upgrade-anchor reader is called out as blocking in the ADR-0001 note. It does not
    retry a persisted `SwapFailed` (proposal 0009 amendment).
21. The anti-affinity default is additive and per-section: it is added only when the user declared
    no `podAntiAffinity`, and no other affinity section is ever read or rewritten.
22. Every anti-affinity term the operator generates is `preferred`, never `required`, and its
    selector matches only this OSRMDeployment's own serving pods — never OSRM pods of another
    region, which must stay free to share a node.
23. The operator writes no `resources` leaf the user did not set — no request, no limit, neither
    dimension. Sizing is guidance, not behaviour.
24. `status.replicas` and `status.selector` are written on every pass that applied the serving
    Deployment, whether or not `autoscaling` is set — the `scale` subresource is part of the API,
    not a feature of autoscaling. A pass that aborts on a Deployment or Service conflict leaves the
    previous values.

Scenario table, in the style of PR #47. Every row becomes a `TestDeploy*` test, written before the
code moves (5m = `terminalRequeueAfter`).

| # | Situation | Deployment replicas | HPA | PDB | Ready | Event | Requeue |
| --- | --- | --- | --- | --- | --- | --- | --- |
| P1 | no `replicas`, no `autoscaling` | `1` (CRD default) | none | none | T `Ready` | – | – |
| P2 | `replicas: 4` | `4` | none | none | T `Ready` | – | – |
| P3 | `replicas: 4` + `autoscaling` | `4`, then whatever the HPA writes | created | – | T `Ready` | – | – |
| P4 | `autoscaling`, nothing served yet | no Deployment yet | not created yet | – | F `DatasetNotReady` | – | per build |
| P5 | `autoscaling` added while serving 6 pods, `minReplicas: 2` | starts at `6`, then the HPA walks it to `2` over ~60 min (1800s window, then one pod per 600s) | created | – | T `Ready` | – | – |
| P6 | HPA writes `spec.serving.replicas: 9` | `9` on the next pass | – | – | T `Ready` | – | – |
| P7 | `kubectl scale osrmdeployment --replicas=5` | `5` | – | – | T `Ready` | – | – |
| P8 | `autoscaling` removed while the HPA held 10 | **stays `10`** — no jump in either direction | deleted | – | T `Ready` | – | – |
| P9 | `minReplicas`/`maxReplicas`/target edit | per the HPA | patched | – | T `Ready` | – | – |
| P9b | `maxReplicas` lowered below the live count | HPA drops to the new ceiling at once — out-of-range correction bypasses the scale-down policy | patched | – | T `Ready` | – | – |
| P10 | foreign HPA with the generated name, `autoscaling` **set** | per prior | conflict | – | F `AutoscalerConflict` | yes | 5m |
| P10b | foreign HPA with the generated name, `autoscaling` **unset** | per prior | untouched | – | T `Ready` — the operator wants no HPA, so whose object holds the name is not its concern | – | – |
| P11 | `autoscaling` with no `resources.requests.cpu` | rejected at admission | – | – | – | – | – |
| P11b | `autoscaling` with `requests.cpu: "0"` | rejected at admission | – | – | – | – | – |
| P12 | `disruptionBudget: {minAvailable: 1}` | per prior | – | created | T `Ready` | – | – |
| P13 | `disruptionBudget` → `maxUnavailable: "25%"` | per prior | – | patched | T `Ready` — valid at any floor, since `maxUnavailable` rounds up | – | – |
| P14 | `disruptionBudget` removed | per prior | – | deleted | T `Ready` | – | – |
| P15 | `disruptionBudget` with both fields | rejected at admission | – | – | – | – | – |
| P16 | foreign PDB with the generated name, `disruptionBudget` **set** | per prior | – | conflict | F `DisruptionBudgetConflict` | yes | 5m |
| P16b | foreign PDB with the generated name, `disruptionBudget` **unset** | per prior | – | untouched | T `Ready` | – | – |
| P17 | `affinity` added | per prior | – | – | rolled, T `Ready` | – | – |
| P18 | `priorityClassName` added | per prior | – | – | rolled, T `Ready` | – | – |
| P19 | `priorityClassName` names a missing class, something already served | per prior | – | – | T `Ready` on the old pods, **indefinitely** — no pod is created, so the stall is never detected and no event fires | – | – |
| P19b | same, on a first deploy with nothing served | per prior | – | – | F `Deploying` indefinitely — `Unavailable` needs something previously served, so it is never reached | – | – |
| P19c | a *required* `podAntiAffinity` through the pass-through that no node satisfies | per prior | – | – | the pod is created and stays Pending, so after ~45 min the stall **is** detected — and with target == served it is reported as a swap given up on, emitting a `SwapReverted` warning naming the same dataset on both sides, every pass | yes, repeatedly | 5m |
| P20 | any `spec.serving` edit during `RollingOut` | per prior | – | – | T `Ready` (`DatasetUpToDate` stays F `RollingOut`) | – | – |
| P21 | pre-0006 CR, no spec change | `1` | none | none | T `Ready` | – | – (the two new status fields are written; nothing else diffs) |
| P22 | autoscale while a persisted `SwapFailed` is held | per the HPA | – | – | T `Ready`; the swap is not retried, `SwapFailed` stays (proposal 0009 amendment) | – | 5m |
| P23 | `status.replicas` / `status.selector` with no `autoscaling` | per prior | none | – | T `Ready`, both status fields still written | – | – |
| P23b | a pass that aborts on `DeploymentConflict` | per prior | – | – | F `DeploymentConflict`; both status fields keep their previous values | yes | 5m |

Placement and sizing rows, which turn on the pod template rather than on the conditions:

| # | Situation | Pod template gets |
| --- | --- | --- |
| Q1 | no `affinity` set | the soft host anti-affinity, selector scoped to this deployment |
| Q2 | `affinity` with `nodeAffinity` only | that `nodeAffinity`, **plus** the soft anti-affinity default |
| Q3 | `affinity.podAntiAffinity` declared by the user | exactly what the user declared, nothing added |
| Q4 | `affinity.podAntiAffinity` declared as `required` | the user's required rule, unmodified — the operator does not downgrade it |
| Q5 | no `resources` set | no `resources` field at all, in either load mode |
| Q6 | `affinity` removed after being set | back to the soft anti-affinity default |
| Q7 | `autoscaling` set | an HPA carrying rule 6's `behavior` in both directions |
| Q8 | `disruptionBudget` set | a PDB with `unhealthyPodEvictionPolicy: AlwaysAllow` |
| Q9 | `behavior` edited by hand on the owned HPA | reverted on the next pass, which the HPA's own watch wakes (see the implementation record; open question 7 is resolved) |

## Compatibility and rollout

**`spec.serving.replicas` is unchanged**, default and all. An earlier draft removed the CRD default
so that "unset" became observable to a mutual-exclusion rule; with the autoscaler writing the same
field there is no exclusion to express, so the field keeps its shipped shape. No stored object
changes, no CR needs editing, and the migration trap that came with removing the default — every
pre-0006 CR carries a defaulted `replicas: 1` that `kubectl apply` would not prune, because it was
never in their last-applied configuration — does not arise.

**The `scale` subresource is additive.** Adding it to the CRD changes no stored object and no
behaviour on its own; it makes `spec.serving.replicas` reachable at a second endpoint. Until an
autoscaler or a `kubectl scale` writes through it, nothing is different.

**Rollout.** All four new fields are optional; an existing OSRMDeployment reconciles with an empty
status diff (row P21) apart from the two new status fields, which the operator begins maintaining.

**Leaving `autoscaling` needs no remedy.** Deleting the block deletes the HPA and leaves
`spec.serving.replicas` at whatever it last held (row P8), so the pod count does not move. That is a
consequence of the autoscaler writing the same field the user does, and it removes the opposite-cliff
problem an earlier draft had to document a `kubectl patch` for.

**GitOps needs more care here than the usual advice gives.** Because the autoscaler writes
`spec.serving.replicas`, a tool re-applying a stored manifest containing `replicas: 3` fights the
HPA exactly as it would with a Deployment. The usual remedy is to drop the field from the manifest —
and **that remedy is actively dangerous here**, for a reason this proposal establishes elsewhere.

The HPA writes the scale subresource only when its desired count differs from the current one. On a
deployment it agrees with, it has never written, so nothing but the GitOps tool owns
`spec.serving.replicas`. Remove the field from the manifest and the next sync prunes it; the CRD
default of `1` then materialises, the operator applies one replica to the Deployment, and a
six-pod deployment becomes one. The HPA's out-of-range correction pulls it back to `minReplicas` at
once — not to six — and with CPU below target it never climbs back. That is the same `5 → 1` cliff
measured for Alternative 1, relocated to the CR, reached by following the obvious advice.

Letting the two contend is **not** an acceptable second option, which an earlier draft of this
paragraph wrongly offered. A sync that writes `replicas: 3` while the HPA holds 10 makes the
operator assert 3 on the Deployment, and the Deployment controller removes seven pods **at once** —
a scale-down is not a rolling update, so `maxUnavailable: 0` does not apply to it. Recovery then
goes through the rate policy at one pod per 600s, so roughly an hour and seven snapshot restores,
repeated on every sync.

So there is one correct answer, not two: **exclude the field from reconciliation**. In Argo CD that
is `ignoreDifferences` on `/spec/serving/replicas` together with the `RespectIgnoreDifferences=true`
sync option, so the field is neither diffed nor re-applied —
`argocd.argoproj.io/compare-options: IgnoreExtraneous` is a *resource*-level annotation and does not
do this. Flux's equivalent is its `ignore` paths. The runbook carries this verbatim, including which
annotation **not** to reach for.

**One exception to "nothing is created": the anti-affinity default changes the pod template.** Every existing deployment
gains the soft anti-affinity term on the first reconcile after the upgrade, which is a template
change, so each one rolls its pods once. The roll is safe rather than merely likely to be safe: the
operator's own strategy is `maxSurge: 1` / `maxUnavailable: 0`, so a replacement pod must become
Ready before any serving pod is taken away, and the term is `preferred`, so it cannot make a pod
unschedulable. The cost is one rollout per deployment at upgrade time, and one extra snapshot
restore per pod against the per-snapshot/zone/hour cap.

**What happens to affinity set by hand on the serving Deployment.** A hand-set `podAntiAffinity` is
replaced on that same first reconcile: the preferred list is atomic upstream and the operator's
apply is forced, so the default takes the whole list over (ADR-0011). A hand-set `nodeAffinity`, or
a `required` anti-affinity added by hand, survives indefinitely instead — the operator asserts only
the sections the CR declares (rule 21). The second case is the one that bites: a hard anti-affinity
rule added by hand is the exact thing the soft default exists to avoid, it persists through every
pass, and it surfaces as a swap the operator gave up on, with nothing naming affinity. The remedy
for both is the same: move the hand edit into `spec.serving.affinity`, which is the only affinity
the operator reads.

**One thing the Kind run must check.** `status.replicas` mirrors the serving Deployment's own
`status.replicas`, which moves on every pod add or remove; each move fires the `Owns` watch, each
pass writes the CR's status, and a CR status write fires the `For` watch. A no-op patch does not bump
`resourceVersion`, so it should settle immediately — but this is the generation hot loop ADR-0011
exists to avoid, and the code PR should show the manager's workqueue depth flat across a scale event
rather than assume it.

**Cluster prerequisites.** Two, both cluster facts rather than operator API surface. Autoscaling
needs a metrics source for CPU (metrics-server or equivalent); Kind has none by default — verified —
so the runbook section installs it, otherwise the HPA reports `<unknown>`. And the PDB's
`unhealthyPodEvictionPolicy` is only honoured from Kubernetes 1.27; on anything older the field is
ignored and drains fall back to the blocking behaviour rule 7 exists to avoid.

## Alternatives considered

1. **Point the autoscaler at the serving Deployment instead of the CR.** The obvious shape — an
   `autoscaling/v2` HPA with a `scaleTargetRef` to the Deployment the operator already manages — and
   the one this proposal carried through several drafts before the CR-targeting design replaced it.
   It fails because the operator also writes that Deployment under server-side apply, so two
   controllers contend for `.spec.replicas`, and every resolution is worse than not having the
   problem. Keeping the assertion overwrites the HPA every reconcile. Dropping it lets SSA prune the
   field, and with no other owner the API server defaults it to `1` — **measured: `replicas: 5`
   re-applied without the field went to 1**. Waiting for the HPA to take the field never terminates,
   because the HPA writes the scale subresource only when its desired count differs from the
   current one, so a steady deployment never triggers the handover. Seeding ownership deliberately
   does work — a forced apply to the Deployment's own `scale` subresource, **measured end to end at
   6 → 6 → 9 → 9 with no dip** — but it costs an ordering rule, an uncached `managedFields` read, an
   RBAC grant, three invariants and an ADR-0011 amendment, all to arbitrate a conflict the CR-
   targeting design does not create. The measurements are kept in the
   [Verification record](#verification-record) because they are what rules this out.
2. **Operator owns no HPA; the user brings their own.** Now that the CR is a scale target, a user
   could create an HPA against it with no operator involvement, and the operator would own nothing.
   Rejected because the common case should need one field group rather than a second hand-written
   object, and because the operator can pick a `behavior` suited to a workload that restores a disk
   on every scale-up, which a hand-written HPA would default badly. Nothing is foreclosed: a user
   who wants KEDA or custom metrics points it at the same subresource and leaves `autoscaling`
   unset.
3. **VPA instead of HPA.** Rejected — wrong dimension, expensive eviction, step-function memory, and
   a CPU collision with HPA. See [Why HPA and not VPA](#why-hpa-and-not-vpa). VPA remains possible
   by leaving `resources` unset.
4. **Full HPA `metrics` pass-through.** Rejected: a large nested surface, and it would make
   memory-based scaling easy to express when it is actively wrong for OSRM.
5. **Operator creates the PriorityClass.** Rejected: cluster-scoped and shared; the same reasoning
   as ADR-0010's platform boundary.
6. **`topologySpreadConstraints` instead of `affinity`.** Deferred rather than rejected: it is the
   better spreading primitive, but `affinity` is what the tracking issue asked for and it covers
   anti-affinity. See future work.
7. **A hard (required) host anti-affinity as the default.** The intuitive answer to the 2×-memory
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
8. **Deriving the memory request.** Three shapes were written and all three failed on the input,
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
9. **One anti-affinity across all OSRM pods, not just this deployment's.** Rejected: production
    nodes deliberately carry two or three pods of *different* regions, and forbidding that would
    waste a large amount of capacity for no benefit. The generated selector is scoped to the
    deployment's own labels (invariant 22).

## Impact on earlier proposals and the ADRs

**Proposal 0003** — fills its reserved note that "new serving knobs (HPA, PDB, placement) land under
`spec.serving`" (line 113). Probes stay reserved. `spec.serving.replicas` is unchanged, CRD default
included — an earlier draft removed that default and this proposal no longer does.

**Proposal 0002** — its per-region size table (raw PBF vs compiled `.osrm.*`) is the repo's sizing
reference, and the measurements here both confirm and correct it. `europe` measured 92.97 GiB on
disk against its estimated 90–120 GB, but `central-america` measured 3.46 GiB against an estimated
600 MB–1 GB (3.5–5.8×, the largest relative miss), `asia` 95.28 GiB against 45–60 GB and
`north-america` 79.86 GiB against 30–45 GB, so the table runs low across the range. The code PR
should record the measured figures alongside the estimates, and add the line that matters for
sizing: **a serving pod's working set is roughly half the compiled bytes, not equal to them** — the mistake this
proposal made first, and the reason the guidance is `0.6×` rather than `1×`.

**Proposal 0005** — (superseded 2026-12-24: a scale write no longer re-arms a `SwapFailed`; see the
[proposal 0009 amendment](./0009-scale-to-zero.md#amendment-2026-12-24-a-failed-swap-belongs-to-its-dataset).
The rest of this paragraph is historical and describes the behaviour before that fix.)
Its design is unchanged, but one of its premises gains an exception worth
recording there. `PersistedSwapFailure` scopes an abandoned swap by `cond.ObservedGeneration ==
dep.Generation` because, as its comment says, "a spec edit is the only way the target moves". With
the `scale` subresource that is no longer true: an autoscaler writes `.spec` too, so a persisted
`SwapFailed` is re-armed by load as well as by a human. The behaviour is accepted rather than
redesigned — see
[How autoscaling drives the pod count](#how-autoscaling-drives-the-pod-count) for why it is bounded
and harmless — and 0005 should carry a sentence saying so, so the next reader of that comment is not
misled.

**ADR-0011 (serving resources via SSA)** — needs an `## Amendment` in the code PR. Its scope
sentence names "the serving Deployment and Service"; the HPA and the PDB join that set, under the
same frozen `osrm-operator-serving` manager, the same apply-configuration payloads, and the same
`IsControlledBy` guard.

The operator writes no subresource and asserts no field it does not solely own: `.spec.replicas` on
the Deployment is read from `spec.serving.replicas` and written on every apply, exactly as before
this proposal. That is a much smaller amendment than the Deployment-targeting design would have
needed (Alternative 1).

One thing does touch the ADR's own scope sentence, though, and it should not be left to the ADR-0009
amendment to carry. The HPA and the PDB are the first serving resources the operator **deletes** —
when their spec field is removed — and a delete is not an apply. So for these two, "apply-only
writes" relaxes to **apply-or-delete**: the object exists if and only if its field is set, and the
delete is guarded by the same `IsControlledBy` check as the apply.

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

`patch` covers the apply — server-side apply is a PATCH, which is also why the existing
`apps/deployments` and `""/services` rules already pair `create` with `patch` — and `delete` covers
rules 4 and 7. No `deployments/scale` grant is needed: the operator never writes a scale
subresource. It also needs `osrmdeployments/scale` on **its own** CRD only if it reads or writes
that endpoint, which it does not — the autoscaler does, under the autoscaler's own permissions.
**`list;watch` are required even though the operator reads both objects by name**, and the reason is
worth stating because the intuitive answer is wrong. The serving handler is built with
`mgr.GetClient()` (`cmd/main.go:216`) — the manager's cached, delegating client — so a `Get` on a
structured object **starts an informer**, which lists and watches that kind cluster-wide. Without
the two verbs the informer fails to start and every pass errors `forbidden`. The shipped role already
shows the pattern: every kind read through the cache carries `list;watch` (`deployments`,
`services`, `osrmdatasets`, `volumesnapshots`, `storageclasses`, `jobs`, `persistentvolumeclaims`),
and the one `list`-without-`watch` grant, `pods`, is the single read that deliberately bypasses the
cache through `APIReader`. "Reads by name" does not imply "no list/watch" under controller-runtime.

Regenerate `config/rbac/role.yaml` and confirm no `forbidden` in the Kind run.

**ADR-0007 (verification and static analysis)** — `hack/render` must emit the generated HPA and PDB
so kube-linter and trivy scan them like the Deployment and Service. Note that kube-linter's
`pdb-min-available` and `pdb-max-unavailable` checks will inspect the rendered PDB, so the render
fixture has to use values that satisfy the rule in the validation table rather than the tempting
`minAvailable: 1`.

**ADR-0001 / ADR-0013** — two new reasons in `api/v1alpha1/conditions.go`; no new condition, no new
reconcile step, and the serving handler keeps owning its pass without logging. One printer column is
added, plus `status.replicas` and `status.selector` for the scale subresource (see
[Status and reporting](#status-and-reporting)).

It also needs a **note**: `metadata.generation` on an OSRMDeployment no longer means "a human edited
the spec", because an autoscaler writing the scale subresource bumps it too. Nothing in ADR-0001
itself depends on that reading, but **four sites do**, and they are not equally harmless:

| Reader | What it does on a generation bump | Verdict |
| --- | --- | --- |
| `internal/serving/swap.go:96` | re-arms a persisted `SwapFailed` | **fixed** (2026-12-24) — first accepted as bounded and wasteful; it caused an outage after a scale from zero, so the verdict is now keyed on `status.datasetSwap.failedDataset` and reads no generation (proposal 0009 amendment) |
| `internal/upgrade/handler.go:192` | re-arms a bootstrap upstream resolve | **accepted** — a redundant Geofabrik probe, no state change |
| `internal/upgrade/handler.go:326` | contributes to engine-bump detection | **accepted** — it also compares the served engine version, so a scale write alone cannot make it fire |
| `internal/upgrade/handler.go:153` | treated the bump as a spec edit and **dropped the pending upstream-check anchor** | **fixed** — now keyed on the `UpstreamTracking` condition, see below |

The last one is a different class, because its effect is to change *which dataset gets built* rather
than to waste a rollout. It is also a narrower race than it first looks, and the narrowing matters
for how the fix is scoped.

`engineBumped` is true for **any** generation bump while the deployment still serves a different
engine, and `specEdited` requires `!engineBumped`. So a scale write during the build or the rollout
cannot drop the anchor — it only resets the next-check time, which is harmless. The anchor can be
dropped only on a pass after the new engine is recorded served, when the deferred check has come
due, and only if a scale write coalesces into that same reconcile. The outcome when it fired was
still wrong: the deployment rebuilt the date it already knew instead of resolving the newest one,
which is the path 0005 added precisely because the known date may be gone upstream.

The fix has landed: the removed-schedule check is keyed on the `UpstreamTracking` condition rather
than on `generation`, the way `engineBumped` already scoped itself to `spec`, so no generation bump
decides whether the anchor is dropped. The HPA/PDB watch was adopted in the end, without a
generation predicate: the extra no-op passes it causes were accepted as the cheaper half of the
trade (see open question 7).

**ADR-0005 (pod security baseline)** — unaffected; none of the new fields touch the security context.

## Open questions and future work

1. **Surfacing HPA `behavior`.** Rule 6's policy is not settable, so a user whose cluster restores
   disks faster than the documented cap cannot scale up faster, and one who wants snappier
   scale-down cannot have it. The shape would be a pass-through under `autoscaling`, additive
   whenever it is wanted. Open only as "when does someone ask", not as a design question.
2. **`topologySpreadConstraints`.** The better spreading primitive; deferred (Alternative 6).
3. **Probes** (`spec.serving.probes`) — reserved by 0003; specified by [proposal 0011](./0011-serving-probes.md).
4. **Documenting VPA as supported.** It works by omission today. Worth a runbook section rather than
   API surface?
5. **`spec.storage` edit class** — 0003's open question, unchanged here. A `serveSize` split would
   interact with autoscaling, since every replica restores its own volume.
6. **A measured compiled size, so the request can be derived.** The blocker is an input, not a
   coefficient: nothing the operator reads measures the compiled dataset's bytes, and
   `restoreSize` — the obvious candidate — is a provisioning minimum that tracks `spec.storage.size`
   on block storage (Alternative 8). The shape of a fix is for the compile Job to record the size
   of the `.osrm.*` set it produced and the dataset controller to surface it on
   `OSRMDatasetStatus`; `0.6 ×` that is then derivable, and it would also give the runbook's
   guidance a number the user does not have to measure. That is new API surface plus Job-to-status
   plumbing, so it is its own change, and it sits naturally with 0003's parked `serveSize` question.
   The coefficient itself still wants confirming on one operator-built region. The ratio's spread
   (0.42–0.57) also differs by region in a way nothing yet explains; `europe` is consistently the
   leanest.
7. **A watch on the owned HPA and PDB.** ~~There is none today.~~ **Resolved: both are watched.**
   The original reasoning assumed drift would converge on a later pass. It would not: a pinned
   deployment that is already serving requeues after nothing, so a deleted HPA or PDB was never
   repaired at all, and the deployment silently lost autoscaling or disruption protection for good.
   Both objects are now in `Owns(...)`, without a generation predicate — the extra no-op passes an
   HPA status write causes were accepted as much cheaper than the failure they prevent, so no
   ADR-0001 amendment was needed. Each watch is pinned by a spec that was run 20 times with its
   `Owns(...)` removed and failed 20/20.
8. **How a stalled *serving-config* rollout is reported.** 0006 adds the two fields most likely to
   stall one — `affinity` and `priorityClassName` — and the existing machinery reports neither shape
   well. A pod that is never admitted is invisible, because the stall detector requires an updated
   replica to exist. A pod that is created but unschedulable is detected, but with target == served
   it is classified as an abandoned *swap*, so the operator emits a `SwapReverted` warning naming
   the same dataset on both sides, every pass, while re-applying the same broken template. Both
   shapes predate this proposal, but it makes them reachable through ordinary configuration. The
   fix is to report a served == target stall on `Ready`'s message rather than through the swap path,
   and to notice admission failures from the Deployment's `Progressing` condition without the
   updated-replica guard. Rows P19, P19b and P19c pin today's behaviour, not the desired one.
9. **A third-party autoscaler can be blocked by the PDB rule.** With `autoscaling` unset the floor is
   `spec.serving.replicas` — the field an external autoscaler writes — and CRD validation runs on
   `scale` subresource writes. So `minAvailable: 1` plus an external autoscaler scaling to 1 is
   rejected with a 422 that surfaces only as a `FailedRescale` on that autoscaler. The operator's own
   HPA cannot hit this, since its floor is `minReplicas` and it never writes below it. Needs a Kind
   probe and, probably, a documented floor for external scalers.
10. **Sizing guidance under `mmap`.** The figures above are `heap` pods, where the graph is
   anonymous memory. Under `mmap` the same bytes are active page cache: still charged to the cgroup
   and still counted in the working set, but reclaimable under pressure, so the measured number both
   over-reserves and moves with load. A request sized like a `heap` pod is therefore the wrong
   shape, not merely the wrong value, and what the right one is has not been measured.

## Verification record

Checked on `kind-desktop`, API server **v1.36.1** (matching `k8s.io/api v0.36.1`), in a throwaway
namespace, on 2026-10-19.

| Check | How | Result |
| --- | --- | --- |
| SSA drops a field with no other owner → API default | applied a Deployment at `replicas: 5` under manager `osrm-operator-serving`, then re-applied the same object with `replicas` omitted | **5 → 1.** Confirms the capacity cliff that rules out Alternative 1 |
| A second owner preserves the value | scale-subresource write to `7`, then the same no-`replicas` apply | **7 → 7.** `managedFields` showed the other manager owning `f:replicas` under subresource `scale`; the operator's Apply entry owned it `False` |
| `autoscaling/v2` and `policy/v1` apply configurations exist | listed `client-go@v0.36.1/applyconfigurations/{autoscaling,policy}` | `autoscaling/{v1,v2}`, `policy/{v1,v1beta1}` — ADR-0011's payload rule is satisfiable for both |
| Kind has no metrics source | `kubectl get deploy -n kube-system metrics-server` | `NotFound` — the runbook section must install one |
| No affinity is set on any generated pod today | grep for `Affinity` over `internal/`, `api/`, `cmd/` | no match — the gap is real, not a regression |
| Serving pods cannot share a dataset copy | read `datasetVolume` and the `extraArgs` validation | generic ephemeral volume **per pod** restored from the snapshot; `--shared-memory` / `--memory_file` rejected; `hostIPC` would break ADR-0005 |
| Rollout strategy, for Alternative 7's deadlock | read `BuildServingDeployment` | `maxSurge: 1`, `maxUnavailable: 0` — a swap needs one more schedulable pod than the current count |
| A write to `/scale` by the **same** manager survives that manager's own no-`replicas` apply | applied at `replicas: 3` as `osrm-operator-serving`, wrote `/scale` to `5` as the same manager, applied again without `replicas` | **5 → 5.** Two entries under one manager name, `(Apply, main)` owning `f:replicas` false and `(Update, scale)` true — the mechanism the rejected Alternative 1 would have relied on |
| `restoreSize` is not the compiled dataset's size | read the external-snapshotter API: it is "the minimum size of volume required to rehydrate from this snapshot", and `internal/serving/kubernetes.go:277` sizes the serving volume from `spec.storage.size` with the note that it must be ≥ `restoreSize` | **Confirmed.** On block CSI drivers it tracks the source PVC's provisioned capacity, which is why the derivation is deferred (Alternative 8) |
| The HPA writes `/scale` only when desired ≠ current | `horizontal.go:937`, `rescale = desiredReplicas != currentReplicas` | **Source-confirmed.** This is what makes every Deployment-targeting design unsound (Alternative 1) |
| A PDB's `maxUnavailable` percentage rounds **up**, like `minAvailable` | `pkg/controller/disruption/disruption.go:826` passes `roundUp=true`, as `:845` does for `minAvailable`; `intstr.GetScaledValueFromIntOrPercent` ceils when that is set | **Source-confirmed.** No percentage `maxUnavailable` except `"0%"` can deadlock. A draft of this document asserted the opposite from the Deployment `rollingUpdate` semantics and shipped a rule rejecting a valid budget |
| An out-of-range replica count is corrected without the `behavior` policies | `horizontal.go:874` and `:878` assign `desiredReplicas` directly, before `normalizeDesiredReplicasWithBehaviors` | **Source-confirmed.** Both directions — which is why raising `minReplicas` adds pods at once (rule 6) |
| A CRD can expose a nested `specReplicasPath` | declared `scale` with `.spec.serving.replicas` on a probe CRD, v1.36.1 | **Accepted and functional** — a scale write set the nested field to 7 |
| A scale write to a CR bumps `metadata.generation` | same probe, generation read before and after | **1 → 2.** The one cost of the adopted design, and the reason 0005's verdict scoping gains an exception |
| Server-side apply works on the `scale` subresource | `PATCH …/deployments/<name>/scale` with `Content-Type: application/apply-patch+yaml` | **Works.** Unforced it returns `409 Conflict` naming the owning manager; forced, `200`. So the seed is an apply and ADR-0011's apply-only rule holds |
| The corrected seed order holds end to end | live 6 → forced `/scale` apply at 6 → main apply without `replicas` → autoscaler writes 9 → main apply again | **6 → 6 → 6 → 9 → 9.** No pass dipped; the final `managedFields` showed the main apply not owning `f:replicas` and the autoscaler's `scale` entry owning it |
| The apply response cannot carry `managedFields` | read `ObjectMetaApplyConfiguration` | **Confirmed.** No `ManagedFields` field — evidence against Alternative 1, whose seed would have had to read ownership from somewhere |
| HPA CPU utilisation is a percentage of the CPU **request** | `replica_calculator.go:105`, `GetResourceUtilizationRatio(metrics, requests, …)` | **Source-confirmed.** It drives the admission rule for `autoscaling` |
| A live HPA claims `.spec.replicas` the way the probes' writes did | inferred from the scale-subresource probes | **Partly unverified.** The probes used `kubectl` and a raw PATCH, not a live HPA; confirm in the Kind run |
| VPA in-place resize maturity | not checked | **Unverified.** Not relied on — VPA appears only as a rejected alternative |

### Sizing measurements

Queried 2026-11-04 against a running OSRM deployment via its Prometheus. This is **not** a
deployment of this operator — it is a separate deployment of the same workload — so it establishes
the shape of the problem, not this operator's own behaviour.

| Check | Query | Result |
| --- | --- | --- |
| Peak working set per region | `max by (region) (container_memory_working_set_bytes{…})` | 1.84 GiB (central-america) to 53.07 GiB (asia) |
| Dataset size per region | `max by (region) (kubelet_volume_stats_used_bytes{…})` | 3.46 GiB to 95.28 GiB — a **28× span** |
| **Working set ÷ dataset size** | the two above, per region | **0.421–0.573, mean 0.515.** The basis for the `0.6` coefficient |
| Same-region pods per node | `max by (region) (count by (node, region) (…))` | **1 for every region** — no same-region co-location |
| Any OSRM pods per node | `count by (node) (…)` | Most nodes carry **2–3** pods, all of *different* regions |
| Peak CPU per pod, 7 days | `max_over_time(rate(container_cpu_usage_seconds_total[5m])[7d:10m])` | **Under 40% of request for the busiest region, under 10% for the other six.** This workload is memory-sized, not CPU-sized |
| Node allocatable memory | `kube_node_status_allocatable` | **Not retrievable** — node-level series are aggregated away, so node size was not measured |
| Whether that deployment sets anti-affinity | not determinable from metrics | **Unverified.** The separation is consistent with both an explicit rule and the request arithmetic; the arithmetic alone suffices for the large regions |
| `restoreSize` → working set on an operator-built dataset | not measurable there | **Unverified.** Open question 6; this operator's snapshot is PBF-free by construction, so the quantities should match, but it has not been measured |
| HPA writes Scale only when desired ≠ current | reasoned from the controller's write condition | **Source-confirmed, cluster-unverified.** It is the third of the three reasons Alternative 1 fails |
| A real HPA claims `.spec.replicas` the way the probe's `kubectl scale` did | inferred from the scale-subresource probe | **Partly unverified.** The probe used `kubectl scale`, not a live HPA |
| 7-day peak CPU understates bursts | 5m rate sampled at 10m over 7d | **Known limitation.** Sub-minute spikes are smoothed away, so the true instantaneous peak is higher than the figures above |

## Verification record — implementation (2026-11-17)

Implemented across six stacked PRs (#69–#74), with the documentation in #75. Every check green on each. What was verified beyond
unit and envtest coverage:

**On a live API server** (Kind, Kubernetes 1.36.1). The whole validation surface was exercised by
POSTing objects against the generated CRD: the pod-count floor in both directions (a budget is
rejected when measured against `autoscaling.minReplicas`, and accepted where a `replicas`-based
check would have wrongly refused it), percentage rounding up at floors 2, 3 and 4, `maxUnavailable`
zero caught by value rather than spelling (`0`, `"0%"`, `"00%"`), exactly-one-of enforced both ways,
malformed percentages, the 32-bit bound, and the CPU-request rule including `"0m"`. The
`targetCPUUtilizationPercentage` default resolves to 60.

**The scale subresource.** `kubectl scale` writes the custom resource and moves
`metadata.generation`, which is the accepted cost recorded above. `--replicas=0` is rejected by the
field's minimum. A CR whose YAML omits `spec.serving` entirely once returned HTTP 500 from
`GET /scale`, because structural defaulting does not descend into an absent object; `spec.serving`
now defaults to `{}` so the nested default applies.

**An autoscaler can drive it.** This closes the open question. The HPA controller reads
`scale.spec.replicas` for its current count, not `status.replicas`, and for CPU metrics never reads
`status.replicas` at all. A resource reporting zero `status.replicas` with no selector was still
scaled to `minReplicas`, then reported `InvalidSelector` until a selector appeared, then recovered
on its own. "Scaled to zero" is unreachable here, so `ScalingDisabled` cannot occur. The field an
autoscaler strictly needs is `status.selector`.

**RBAC (ADR-0006).** The operator was deployed to Kind and its log carried no `forbidden` line. Both
new informers started, and all six verbs on each of the two new kinds were confirmed against the
manager's own ServiceAccount with `kubectl auth can-i`. The `list` and `watch` verbs are load-bearing:
both objects are watched, so their informers start with the manager.

**The watches.** A pinned deployment that is already serving requeues after nothing, so a deleted
HPA or PDB would never be repaired without a watch. Both are watched, and each watch spec was run 20
times with its `Owns(...)` removed and failed 20/20.

### Not verified, and open

- End-to-end scaling with a metrics source present. Kind ships none; the runbook now has the step.
- One design question is still open and recorded on the tracking issue: an owned object can outlive
  the removal of its field while nothing is servable.
- One is open but closable, not structural: ownership verified on a cached read can be force-claimed
  if a foreign object takes the name before the apply. Asserting the verified object's UID on the
  force path closes it — an apply carrying a mismatched `metadata.uid` is rejected as immutable
  (verified against a 1.36 API server). See ADR-0011's amendment.
- No Kubernetes version floor is declared anywhere in this repo. The serving pod's preStop `sleep`
  action already requires 1.30, which covers `unhealthyPodEvictionPolicy` (1.27) — so that field is
  not the binding constraint, and the floor is worth declaring explicitly rather than inferring.

Status stays **Provisional** until the stack merges and those questions are settled.

## Amendment (2026-12-24): `replicas` may be 0

[Proposal 0009](./0009-scale-to-zero.md) refines two rows of the validation table above. The rest
of this proposal stands.

| Field | Was | Now |
| --- | --- | --- |
| `spec.serving.replicas` | minimum 1; `0` rejected | minimum 0. `0` scales the deployment to zero: no pods, the served dataset kept |
| the budget must leave room to evict | the `minAvailable` rules apply at every floor F | the two `minAvailable` rules apply only when F is above 0. F is 0 only with `replicas: 0` and no `autoscaling`. The `maxUnavailable` rule is unchanged |

`autoscaling.minReplicas` keeps its minimum of 1. The verification record above says
`--replicas=0` is rejected and "scaled to zero is unreachable, so `ScalingDisabled` cannot occur".
Both are no longer true: proposal 0009's verification record has the HPA behaviour at zero.

## Amendment (2026-12-29): `extraArgs` is replaced by `args.extra`

[Proposal 0012](./0012-serving-args.md) removes `spec.serving.extraArgs`. Its replacement,
`spec.serving.args.extra`, is a list of `{name, value}`. Where this proposal says "the `extraArgs`
validation", read the admission rules on `args.extra`: `shared-memory`, `memory_file` and the
other flags stay rejected, and so does the start of each name. The rest of this proposal stands.
