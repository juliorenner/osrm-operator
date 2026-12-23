# Proposal 0008 — Serving startup window

|                          |                                                                                              |
| ------------------------ | -------------------------------------------------------------------------------------------- |
| **Status**               | Adopted                                                                                      |
| **Authors**              | @juliorenner                                                                                 |
| **Created**              | 2026-12-23                                                                                   |
| **Supersedes (in part)** | [Proposal 0006](./0006-production-config-surface.md) — its fixed "2s × 900 ≈ 30 minutes" startup window |
| **Tracking issue**       | —                                                                                            |

> This is the design of record for `spec.serving.startupDeadlineSeconds`: how long a new serving pod
> may take to start. Until now the window was a fixed 30 minutes in code. Proposal 0001 already
> called startup slow ("Probes tuned for slow load"); this proposal makes the window a field.

## Summary

- **One new field:** `spec.serving.startupDeadlineSeconds`, an integer of seconds.
- **Default 2400 (40 minutes)**, up from a fixed 30 minutes.
- **Bounds:** 60 to 21600 (1 minute to 6 hours).
- **The progress deadline follows it:** window + 300s, as before.
- **Serving config:** an edit rolls the pods in place. No rebuild, no swap.
- **The probe period stays 2s.** Nothing else about the probes is configurable.

## Table of contents

- [Motivation](#motivation)
- [Goals and non-goals](#goals-and-non-goals)
- [API](#api)
- [Rules](#rules)
- [Status and reporting](#status-and-reporting)
- [Contract](#contract)
- [Compatibility and rollout](#compatibility-and-rollout)
- [Alternatives considered](#alternatives-considered)
- [Impact on earlier proposals and the ADRs](#impact-on-earlier-proposals-and-the-adrs)
- [Open questions and future work](#open-questions-and-future-work)
- [Verification record](#verification-record)

## Motivation

A new serving pod restores its disk from the dataset's snapshot, then loads the dataset into
memory. A restored cloud disk pulls blocks on first read, so both steps grow with the dataset.
Continent-sized datasets can need tens of minutes.

The window was fixed at 30 minutes. When a pod needs longer:

- the kubelet restarts it before it ever serves, and it starts over;
- every swap stalls and is reverted, and every scale-up adds no capacity;
- nothing in the spec can fix it.

## Goals and non-goals

**Goals**

- Let each OSRMDeployment set its own startup window.
- Raise the default to 40 minutes.
- Keep the progress deadline above the window, always.

**Non-goals**

- A general probes block (period, thresholds, liveness, readiness).
- A configurable probe period.
- Measuring load time and sizing the window automatically.

## API

```yaml
spec:
  serving:
    startupDeadlineSeconds: 3600   # optional; default 2400
```

| Field | Rule | Rejected | Accepted |
| --- | --- | --- | --- |
| `spec.serving.startupDeadlineSeconds` | integer, 60 ≤ value ≤ 21600, default 2400 | `0`, `59`, `21601` | unset (→ 2400), `60`, `3600`, `21600` |

## Rules

1. The startup probe period is 2s.
2. The failure threshold is `ceil(startupDeadlineSeconds / 2)`. An odd value rounds up, so a pod
   never gets less time than asked for.
3. `progressDeadlineSeconds` = 2 × threshold + 300.
4. Unset reads as 2400, both in the API server (CRD default) and in code (a reader that skips
   defaulting still builds the 40-minute window).
5. An edit is serving config: it changes the pod template and rolls the pods in place, like
   `loadMode`. It never builds a dataset or swaps.

## Status and reporting

No new condition, reason or event. A pod that runs out of window is restarted by the kubelet. A
rollout that runs past the progress deadline is reported as today: a first deploy says "The serving
Deployment is not progressing" on `Ready`, and a swap is reverted (`SwapFailed`).

## Contract

| Situation | Startup probe (period, threshold) | `progressDeadlineSeconds` |
| --- | --- | --- |
| unset | 2, 1200 | 2700 |
| 60 | 2, 30 | 360 |
| 61 | 2, 31 | 362 |
| 3600 | 2, 1800 | 3900 |
| 21600 | 2, 10800 | 21900 |

Each row is a unit test on the generated Deployment. The bounds and the default are envtest specs.

There is no scenario table of conditions and events: the reconcile pass and the status are
unchanged, so no new reconcile test is needed.

## Compatibility and rollout

- Additive field; old objects read the 2400 default.
- **Upgrading the operator rolls every serving Deployment once**: the default threshold moves from
  900 to 1200, which changes the pod template. Each pod restores one disk, one surge pod at a time
  (`maxSurge: 1`, `maxUnavailable: 0`), so serving capacity never drops.

## Alternatives considered

| Alternative | Why not |
| --- | --- |
| `metav1.Duration` (`"40m"`) | The API has no duration fields; the objects the operator writes use integer seconds (`progressDeadlineSeconds`, `terminationGracePeriodSeconds`). Integer bounds are plain `Minimum`/`Maximum`. |
| Expose `failureThreshold` | Ties the user to the probe period. A window in seconds stays correct if the period ever changes. |
| A `probes` block | More surface than the problem needs. |
| A larger fixed default only | Still fails the next, larger dataset, with no fix in the spec. |

## Impact on earlier proposals and the ADRs

- Proposal 0006: its "2s × 900 ≈ 30 minutes" and "~35 minutes" figures now hold only for
  `startupDeadlineSeconds: 1800`. The default is 40 minutes, and the deadline 45.
- ADR-0011: the field rides the existing server-side apply of the Deployment. No new owned field.
- No RBAC change.

## Open questions and future work

None open. Sizing the window automatically from the dataset is a non-goal here; it would need a
measured dataset size, which is proposal 0006's open question.

## Verification record

| Claim | How | Result |
| --- | --- | --- |
| Bounds and default are enforced by the API server | envtest specs | Pass |
| Probe and deadline follow the field | unit tests on the generated Deployment | Pass |
| Unset and set values reach a live Deployment | Kind, `europe/monaco` (runbook section 4h), 2026-12-23 | Pass: unset stored 2400 → 2 × 1200, deadline 2700; 3600 → 2 × 1800, 3900; 600 → 2 × 300, 900; 59 and 21601 rejected; pods rolled and served |
