# Proposal 0005 — Scheduled dataset upgrade

|                          |                                                                                              |
| ------------------------ | -------------------------------------------------------------------------------------------- |
| **Status**               | Adopted                                                                                      |
| **Authors**              | @juliorenner                                                                                 |
| **Created**              | 2026-09-11                                                                                   |
| **Supersedes (in part)** | [Proposal 0003](./0003-osrmdeployment-api.md) — the "planned optional `sourceDate`" note, the `updateSchedule` sketch, and the "~90 days" retention claim |
| **Tracking issue**       | [#18](https://github.com/juliorenner/osrm-operator/issues/18)                               |

> **This proposal is the design of record for how an `OSRMDeployment` follows new upstream data.**
> Proposal 0003 made `sourceDate` the pin and promised that an unset date would "track the latest
> upstream date on the opt-in schedule". This document delivers that promise: an optional
> `spec.upgrade` group with a cron `schedule`, an optional `sourceDate`, a tick rule, an upstream
> resolver, and a health condition. Every claim about Geofabrik and about admission validation
> below was verified; see the [Verification record](#verification-record).

## Summary

- **`spec.dataset.sourceDate` becomes optional.** Set means pinned, as today. Unset means the
  controller tracks the newest upstream date.
- **`spec.upgrade`** is a new optional group: `schedule` (cron, at most once a day; at most once a month since the [Amendment](#amendment-2026-12-28-a-schedule-fires-at-most-once-a-month)) and an optional
  IANA `timeZone`. It is a fourth edit class: editing it never rebuilds or swaps.
- **Data moves only on a tick.** On each slot the controller asks Geofabrik for the newest dated
  extract. If it is newer than the date being served, it builds it and runs the safe swap from
  Slice 3. Without a schedule the served date never moves on its own.
- **Health is a condition plus timestamps.** `UpstreamTracking` reports `Tracking`, `Pinned`,
  `UpstreamCheckFailed`, or `InvalidSchedule`. `status.upgrade` carries the tracked date and the
  check timestamps.
- **Invalid schedules and time zones are rejected at admission** with CEL, not at reconcile time.

## Table of contents

- [Motivation](#motivation)
- [Goals and non-goals](#goals-and-non-goals)
- [API](#api)
- [Effective date and edit classes](#effective-date-and-edit-classes)
- [Tick rule](#tick-rule)
- [Upstream resolution](#upstream-resolution)
- [Status and reporting](#status-and-reporting)
- [The reconcile pass](#the-reconcile-pass)
- [Contract](#contract)
- [Compatibility and rollout](#compatibility-and-rollout)
- [Alternatives considered](#alternatives-considered)
- [Impact on proposal 0003 and the ADRs](#impact-on-proposal-0003-and-the-adrs)
- [Open questions and future work](#open-questions-and-future-work)
- [Verification record](#verification-record)
- [Amendment (2026-12-28): a schedule fires at most once a month](#amendment-2026-12-28-a-schedule-fires-at-most-once-a-month)

---

## Motivation

Today `sourceDate` is required. Fresh data means a human edits the spec. Two facts make that
worse than it looks:

- **Geofabrik keeps daily extracts for about one week**, not 90 days as proposal 0003 assumed.
  First-of-month extracts stay for a few months and 1 January extracts stay indefinitely. A pinned
  deployment loses its rebuild path within days: an engine bump or a delete-and-recreate of the
  dataset then fails with `SourceNotFound`.
- **The internal deploy tool this operator replaces rebuilt on a schedule.** Without a schedule
  the operator is a regression for the one workflow that matters most: keeping routing data fresh
  without a human in the loop.

## Goals and non-goals

**Goals**

- Opt-in tracking. A deployment with no schedule behaves exactly as today.
- A serving-config edit never triggers an upgrade. An upgrade never rides on any spec edit.
- A tick builds a new dataset only when upstream has a newer date than the served one, and the
  swap is the existing safe swap with automatic fallback.
- Pinned deployments keep their dataset names byte for byte after the operator upgrade.
- Bad schedules and bad time zones fail at admission.
- The manager's outbound traffic to Geofabrik is bounded and identifiable.

**Non-goals**

- A manual "upgrade now" trigger. Open since the milestone plan; still open.
- Any change to the `OSRMDataset` kind. It keeps a required `sourceDate`.
- A validating webhook. CEL covers what this proposal needs.
- An egress network policy for the manager.
- A timed release of the `SwapFailed` suppression. Slice 3 deferred it; this proposal does too.

## API

```yaml
apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDeployment
spec:
  dataset:
    region: europe/monaco
    profile: car
    backendVersion: v6.0.0
    # sourceDate unset: track the newest upstream date
  upgrade:
    schedule: "0 3 * * *"        # required inside the group; at most once a day (now once a month: see the 2026-12-28 amendment)
    timeZone: America/Vancouver  # optional IANA name; default UTC
  serving: {...}
  storage: {...}
status:
  served:
    dataset: monaco-3f9c1a7b2e
    sourceDate: "260910"
    backendVersion: v6.0.0
  upgrade:
    sourceDate: "260911"                          # newest date a check found; never decreases
    lastCheckTime: "2026-09-12T10:00:03Z"
    lastSuccessfulCheckTime: "2026-09-12T10:00:03Z"
    nextCheckTime: "2026-09-13T10:00:00Z"         # the control anchor, stored in UTC
  conditions:
    - type: UpstreamTracking
      status: "True"
      reason: Tracking
```

**Validation.** All of it is CRD schema and CEL. Nothing is enforced at reconcile time except the
one case CEL cannot see: a schedule with no next slot within five years, such as February 31.

| Field | Rule | Rejected examples | Accepted examples |
| --- | --- | --- | --- |
| `spec.dataset.sourceDate` | optional; pattern `^[0-9]{6}$` unchanged | `26091` | unset, `260911` |
| `spec.upgrade.schedule` | (amended, see [Amendment](#amendment-2026-12-28-a-schedule-fires-at-most-once-a-month)) required in the group; five fields with a **single number** for minute and hour, full syntax for day, month, weekday; or `@daily`, `@weekly`, `@monthly`, `@yearly`; max 128 chars | `0,30 3 * * *`, `0 */6 * * *`, `0 3 */0 * *`, `* 3 * * *`, `@hourly`, `@every 2h`, `TZ=UTC 0 3 * * *`, `61 3 * * *` | `0 3 * * *`, `30 2 * * 1`, `0 3 1 * *`, `@daily` |
| `spec.upgrade.timeZone` | optional; max 64 chars; shape pattern that excludes offsets; a CEL rule rejects `Local`; CEL `timestamp('2020-01-01T00:00:00Z').getHours(self.timeZone) >= 0`, which the API server evaluates against its own zone database | `Nope/Zone`, `Local`, `+05:00` | `UTC`, `Europe/Berlin`, `America/Vancouver` |
| `status.upgrade.sourceDate` | pattern `^[0-9]{6}$` | | |

The single-number rule for minute and hour is what makes "at most once a day" a property of the
value, fixed at admission. A runtime floor between slots would depend on when a pass runs.

**Both mixed combinations are legal.** Pinned with a schedule: the schedule is inert and the
condition says `Pinned`. Unpinned with no schedule: the controller resolves the newest date once
and freezes on it. No CEL rule ties the two fields.

**Printer columns.** Two new columns at priority 1 (`-o wide`): `Tracking`, the condition reason,
and `NextCheck`. The existing `SourceDate` column is empty for a tracked deployment; `Serving`
still shows what runs.

## Effective date and edit classes

The dataset name is a hash of `region|profile|sourceDate|backendVersion` plus the job settings.
When the spec has no date, the hash needs one from somewhere. That is the **effective date**:

1. The spec date when set.
2. Otherwise the later of `status.upgrade.sourceDate` and `status.served.sourceDate`. The
   controller rewrites the status field to that value. A status value that does not match the
   pattern counts as empty.
3. When both are empty, one upstream resolution made now, regardless of the schedule.

Rule 1 means pinned deployments hash exactly the bytes they hash today. Rule 2 means the tracked
date can never fall below what is served. Rule 3 is the bootstrap of a new unpinned deployment.

Proposal 0003's three edit classes become four:

| Class | Fields | Response |
| --- | --- | --- |
| **Dataset-definition** | `spec.dataset.sourceDate`, `spec.dataset.job.*` | Rebuild + safe swap |
| **Engine version** | `spec.dataset.backendVersion` | Pinned: rebuild the pinned date on the new engine, swap at once. Unpinned: run an upstream check on the same pass and build the newest date on the new engine, because the known date may already be gone upstream and no user-chosen date is being preserved |
| **Serving-config** | `spec.serving.*` | Rolling update in place; never a check, never a swap |
| **Upgrade policy** (new) | `spec.upgrade.*` | Applies in place; never a rebuild, never a swap. It does not retry a persisted `SwapFailed` either: that holds while its dataset is the target ([proposal 0009 amendment](./0009-scale-to-zero.md#amendment-2026-12-24-a-failed-swap-belongs-to-its-dataset)) |

**Pin and unpin.** Setting `sourceDate` on a tracking deployment clears `status.upgrade`, reports
`Pinned`, and rebuilds only if the pin differs from the served date. Removing `sourceDate` seeds
the effective date from the served date with no network call; the first check runs at the next
slot. Unpinning is not a hidden "upgrade now". A rollback on a scheduled deployment is such a
pin; [the Roll back page](../tasks/rollback.md#on-a-tracking-deployment-a-rollback-pins) says how to see it and when to remove it.

## Tick rule

One persisted field, `status.upgrade.nextCheckTime`, is the only control anchor.

1. Tracking means `spec.upgrade` is set and `sourceDate` is unset.
2. While tracking, an empty `nextCheckTime` is armed with the next slot. Arming never runs a check.
3. Every pass lowers `nextCheckTime` to the next slot when the schedule moved earlier. It never
   raises it before a check.
4. A check is due when now is at or past `nextCheckTime`.
5. A due check waits while `DatasetUpToDate` carries `BuildingDataset` or `RollingOut`. It does
   not wait on `SwapFailed` or `TargetDatasetFailed`.
6. A missed period runs one check, not one per missed slot.
7. On success: both check timestamps are now, `status.upgrade.sourceDate` becomes the later of
   the known and resolved dates, and `nextCheckTime` is the next slot after now.
8. A newer date is the effective date on that same pass, so the normal build-and-swap path runs.
   A persisted `SwapFailed` names the old target, so it no longer holds.
9. A transport error or an unexpected status is retried every `terminalRequeueAfter` (5 min) for
   up to one hour after the slot it belongs to, then at the next slot. `nextCheckTime` keeps the
   slot during the window. A first attempt that runs more than an hour after its slot, after a
   deferral or downtime, counts its hour from the attempt. Between a failed check and its retry
   no pass probes upstream, whatever woke it.
10. No dated file in the probed window is not retried before the next slot.
11. A failed bootstrap (nothing served, no date) follows rule 9 with the first attempt as its
    slot. With no schedule it stops after the hour and resolves again only on a spec edit.
12. The pass requeues with `nextCheckTime − now + 100 ms`, combined with the existing terminal
    poll by taking the earliest. A watch event can arrive first; the persisted anchor makes the
    extra pass a no-op.
13. An engine bump on an unpinned deployment makes a check due at once: `nextCheckTime` becomes
    now, so the check survives a deferral and a failed attempt. The trigger is read from the CR:
    the spec generation is newer than the persisted `status.observedGeneration`, and
    `spec.dataset.backendVersion` differs from `status.served.backendVersion`. A frozen deployment
    checks once on a bump, then freezes on the result.

The cron library is `github.com/robfig/cron/v3`, the one the Kubernetes CronJob controller uses.
The time zone is applied by the operator with `time.LoadLocation`; a `TZ=` prefix in the
expression is rejected before the library sees it, because the library would accept it and
override the declared zone.

## Upstream resolution

Geofabrik publishes `{region}-{YYMMDD}.osm.pbf`. The file for day D appears early UTC on D+1.
There is no dated index: `index-v1.json` carries no dates, `-latest.osm.pbf` redirects to a
mirror host with no date for large regions, and `state.txt` trails the filename date.

The resolver sends `HEAD` requests for the dated file from today in UTC back ten days and takes
the first `200`. A `404` continues. A transport error, a timeout, a `5xx` or a `429` is asked
again for the same day, up to three attempts two seconds apart, inside the check's budget; if the
day still fails, the check fails. Any other status, or a redirect to another file, fails the check
at once. Ten probes always cover the one-week daily window. Requests carry a descriptive
`User-Agent`, a ten-second timeout each, and a two-minute budget per check.

Geofabrik's `robots.txt` disallows crawlers on `*.osm.pbf`. Bounded `HEAD` requests with an
identifying `User-Agent` are the documented divergence. A check sends at most thirty: ten
probes, each tried at most three times. A failed check retries every five minutes for one hour,
so a day with an outage can reach 390 requests per deployment; an upstream that is simply down
fails the first day three times per check, 39 requests. A missing file waits for the next
slot, and a schedule cannot fire more than once a day, not even on a day whose daylight-saving
change repeats an hour.

The manager makes its first outbound HTTPS call with this proposal. On clusters with default-deny
egress the operator namespace needs TCP 443 to `download.geofabrik.de` plus DNS, or tracking
reports `UpstreamCheckFailed`. The compile Jobs already needed the same egress, in the user's
namespace.

## Status and reporting

`UpstreamTracking` is present only when `spec.upgrade` is set. It follows the pattern Flux, KEDA,
and cert-manager use for a periodic check against an external source while the last good
artifact keeps serving: a dedicated condition, not an overload of `Ready`, plus timestamps.
Events alone were rejected because they expire after one hour.

| Status | Reason | Meaning |
| --- | --- | --- |
| True | `Tracking` | Unpinned, schedule valid, last check succeeded or none has failed |
| False | `Pinned` | `sourceDate` is set; the schedule is inert |
| False | `UpstreamCheckFailed` | The last check failed; serving is untouched; message carries the error |
| False | `InvalidSchedule` | No next slot within five years |

`DatasetUpToDate` is not used for this. Its `SwapFailed` reason is also the swap-retry
suppression from Slice 3; writing a check failure there would erase that memory and re-roll a
stalled dataset.

`status.upgrade` fields: `sourceDate`, `lastCheckTime`, `lastSuccessfulCheckTime`,
`nextCheckTime`. The block is absent while pinned. Warning events: `UpstreamCheckFailed` and
`InvalidUpgradeSchedule`, emitted on the pass that fails, not on the retries. A failed bootstrap
goes through the existing terminal path, so it emits on every poll like a serving conflict does.

## The reconcile pass

The pass from ADR-0013 gains one step at the front. Step 1 decides the effective date and whether
a check runs; steps 2 to 5 are unchanged.

```mermaid
flowchart TB
  A[Step 1: upgrade handler] --> B{sourceDate set?}
  B -->|yes| C[Pinned: clear status.upgrade, date = spec]
  B -->|no| D{status.upgrade.sourceDate known?}
  D -->|no, something served| E[Seed from status.served.sourceDate]
  D -->|yes, below served| E
  D -->|no, nothing served| F[Resolve upstream now]
  D -->|yes| G{schedule set?}
  E --> G
  F -->|fails| H[Unresolved]
  F -->|ok| G
  G -->|no| I[Frozen]
  G -->|yes| J{parse ok, has a next slot?}
  J -->|no| K[InvalidSchedule]
  J -->|yes| L{due and no build or rollout in flight?}
  L -->|no| M[Tracking, nextCheck = min existing, next slot]
  L -->|yes| N[Resolve upstream]
  N -->|ok| O[Tracking, date = max known resolved, nextCheck = next slot]
  N -->|fails| P[CheckFailed, retry 5m for 1h then next slot]
  C --> Q[Step 2: dataset, Step 3: serving, Step 4: status, Step 5: GC]
  I --> Q
  M --> Q
  O --> Q
  P --> Q
  K --> Q
  H --> R[Ready=False UpstreamCheckFailed, return 5m]
```

The condition as a state machine. It exists only while `spec.upgrade` is set.

```mermaid
stateDiagram-v2
  [*] --> Tracking : spec.upgrade set, sourceDate unset
  [*] --> Pinned : spec.upgrade set, sourceDate set
  Tracking --> Tracking : tick ok, or not due
  Tracking --> UpstreamCheckFailed : tick fails
  UpstreamCheckFailed --> Tracking : retry ok
  Tracking --> InvalidSchedule : no slot within five years
  InvalidSchedule --> Tracking : schedule edited
  Tracking --> Pinned : sourceDate set
  Pinned --> Tracking : sourceDate removed
  Tracking --> [*] : spec.upgrade removed, condition deleted
```

**Package shape.** A new domain package `internal/upgrade` owns step 1. Its handler takes the CR,
a clock, and a resolver interface, and returns an outcome: a phase, the `status.upgrade` block to
record, a failure detail, and the duration until the next check. It imports only the API types and
the clock. It talks to the network, not to the API server, so it has no Kubernetes client and no
`Build*` function; ADR-0002 gets a short amendment for that shape. The controller records the
outcome into status before the dataset step, and every reader of the dataset identity goes through
`dataset.EffectiveSourceDate(dep)`.

## Contract

Invariants, in addition to PR #47's eight:

9. The controller never writes `.spec`. Tracking state lives in `.status.upgrade`.
10. `status.upgrade.sourceDate` never decreases and is never below `status.served.sourceDate`.
11. An unpinned deployment with something served always has an effective date without a network
    call. Only a bootstrap resolves upstream outside a tick or an engine bump.
12. Data moves only on a tick, on an engine bump of an unpinned deployment, or on a pin edit.
13. Pinned dataset names are byte-identical to the pre-0005 operator's.
14. A terminally failed dataset that is neither the target nor the served dataset is deleted on
    any pass, so tracking cannot accumulate one failed build per failed tick. The failed target
    itself stays until the next tick moves on.

Scenario table, in the style of PR #47 (A = served, D1 < D2 < D3 dates, 5m = `terminalRequeueAfter`,
tick = due check):

| # | Situation | Apply | Ready | DatasetUpToDate | UpstreamTracking | Event | Requeue |
| --- | --- | --- | --- | --- | --- | --- | --- |
| T1 | no pin, no schedule, nothing served, resolver ok | none | F DatasetNotReady | F BuildingDataset | absent | – | – |
| T2 | T1, resolver error | none | F UpstreamCheckFailed | not written | absent | yes | 5m for 1h |
| T2b | T1, no dated file found | none | F UpstreamCheckFailed | not written | absent | yes | none until spec edit |
| T3 | tracking, serving D1, tick resolves D2 | A | T Ready | F BuildingDataset | T Tracking | – | next slot |
| T4 | tracking, serving D1, tick resolves D1 | A | T Ready | T UpToDate | T Tracking | – | next slot |
| T5 | tick due during RollingOut | B | T Ready | F RollingOut | T Tracking | – | – |
| T6 | tick fails while serving | A | T Ready | T UpToDate | F UpstreamCheckFailed | once | 5m for 1h, then next slot |
| T7 | frozen, serving D1, newer file upstream | A | T Ready | T UpToDate | absent | – | – |
| T8 | tracking, `spec.serving.replicas` edit | A rolled | T Ready | T UpToDate | T Tracking | – | – |
| T9 | tracking, `backendVersion` edit, resolver D2 | A | T Ready | F BuildingDataset | T Tracking | – | next slot |
| T9b | pinned with schedule, `backendVersion` edit | A | T Ready | F BuildingDataset | F Pinned | – | – |
| T10 | tracking then `sourceDate` set | A | T Ready | per pin | F Pinned | – | – |
| T10b | then `sourceDate` removed | A | T Ready | T UpToDate | T Tracking | – | next slot |
| T11 | SwapFailed persisted, tick resolves same date | A | T Ready | F SwapFailed | T Tracking | – | 5m |
| T11b | SwapFailed for D2, tick resolves D3 | A | T Ready | F BuildingDataset | T Tracking | – | next slot |
| T12 | pinned with a schedule | per pin | per pin | per pin | F Pinned | – | – |
| T13 | schedule with no next slot | A | T Ready | T UpToDate | F InvalidSchedule | yes | – |
| T14 | 5m blocker and next slot in 2 min | – | – | – | – | – | 2 min |
| T15 | pre-0005 resource: pin, served, UpToDate, no `spec.upgrade` | A | T Ready | T UpToDate | absent | – | – (status diff empty) |
| T16 | serving D2, `status.upgrade.sourceDate` D1 | A | T Ready | T UpToDate | T Tracking | – | rewritten to D2 |
| T17 | SwapFailed for D2, built non-target D3, tick resolves D3 | D3 | T Ready | F RollingOut | T Tracking | – | – |
| T18 | tracking, failed non-target D2, served D1, tick resolves D3 | A | T Ready | F BuildingDataset | T Tracking | – | D2 deleted |

Every row is pinned by a `TestDeploy*` test before the code moves, as PR #47 did.

## Compatibility and rollout

- **CRD change is additive.** A required field becomes optional; a new optional spec group; a new
  status block; two priority-1 printer columns. Stored objects are unaffected. No CEL rule
  references `sourceDate`, so set and unset transitions pass admission.
- **Existing pinned deployments are untouched.** Their first pass with the new controller
  produces a status diff of `observedGeneration` only, sends no request, and keeps their dataset
  names (T15).
- **Dependencies.** `github.com/robfig/cron/v3` is new. `k8s.io/utils/clock` is the first use of
  an existing dependency. `net/http` is new to non-test code.
- **Interplay with proposal 0004.** Both change the identity hash inputs. Whichever merges second
  rebases the naming function; this proposal only changes where the date input comes from.
- **Rollback of the operator** to a pre-0005 version is safe for pinned deployments. An unpinned
  deployment would fail CRD validation on the old CRD (`sourceDate` required) only when the old
  CRD is re-applied; the old controller would otherwise hash an empty date and mint a new dataset.
  Pin before rolling back.

## Alternatives considered

- **Timestamps and events only for health, like CronJob.** Rejected: events expire after one
  hour, and every operator that keeps serving a cached artifact while polling upstream (Flux,
  KEDA, cert-manager, Argo CD) gives the check its own condition.
- **Report check failures on `DatasetUpToDate`.** Rejected: its `SwapFailed` reason is the retry
  suppression from Slice 3; overwriting it re-rolls a stalled dataset.
- **Resolve the newest date from `-latest.osm.pbf`, `index-v1.json`, or `state.txt`.** Rejected:
  none carries a reliable dated filename for every region size. Bounded `HEAD` probing does.
- **Fetch the region's HTML index page, one GET listing every dated file.** Not chosen: it is
  markup meant for browsers, and parsing it couples the operator to page layout. Recorded as an
  open question.
- **A runtime floor of one hour between slots.** Rejected for the admission pattern: a floor
  measured from "now" depends on when the pass runs and can flip for uneven schedules.
- **A pin by dataset name.** Rejected: the date is what users read on Geofabrik.
- **A single `updateSchedule` string.** Rejected: a group is only worth it with more than one
  field, and a time zone is the second field users need.
- **Require either a date or a schedule at admission**, removing the frozen mode. Not chosen for
  now: start with the simpler rule and iterate. Recorded as an open question.
- **A validating webhook.** Rejected: CEL validates the time zone against the API server's own
  zone database, so admission covers everything except February 31.

## Impact on proposal 0003 and the ADRs

- **0003, "Pinning: `sourceDate` is the pin":** the "planned to become optional" note is
  delivered. Unset means tracking on the opt-in schedule.
- **0003, "Three edit classes":** becomes four with the upgrade-policy class, and the engine-version
  row gains the unpinned behavior.
- **0003, "Upstream retention × pin-by-date":** the "~90 days" claim is corrected to about one
  week for daily extracts, a few months for first-of-month extracts, and indefinitely for 1 January
  extracts. The practical guidance changes from "advance the date with engine upgrades" to "use a
  schedule, or expect engine bumps on old pins to fail".
- **ADR-0001:** amendment. A second class of time-based requeue exists: the schedule wake, derived
  from the persisted `nextCheckTime`.
- **ADR-0002:** amendment. A domain package that talks to an external service has no
  `k8sHandler` and no `Build*`, and `internal/dataset` gains one status reader,
  `EffectiveSourceDate`.
- **ADR-0009:** the collection policy gains invariant 14.

## Open questions and future work

1. **A manual "upgrade now" trigger.** Enabling tracking gives no feedback until the next slot.
   The runbook's workaround is a slot a few minutes ahead in UTC.
2. **Keep or remove the frozen mode.** Unpinned with no schedule adds a third mode with a
   recovery that needs a pin. Requiring a date or a schedule at admission would remove it.
3. **The HTML index page as a resolver.** One request instead of up to ten, at the cost of parsing
   markup.
4. **A cadence recommendation for large regions.** A daily schedule on a continent means a daily
   multi-hour build.
5. **A timed release of the `SwapFailed` suppression**, so an unattended deployment that keeps
   resolving the same failed date can retry. Deferred since Slice 3.
6. **An optional egress network policy** next to the existing ingress one.

## Verification record

**Geofabrik**, checked live on 2026-09-05, 2026-09-06, and 2026-09-11:

| Check | Result |
| --- | --- |
| `HEAD` on a dated file | `200` or `404`, no body; squid cache in front |
| `HEAD` on `europe/germany`, `north-america/us`, and the `europe` continent dated files | `200` directly, no mirror redirect |
| `-latest.osm.pbf` | `302` to the dated file for small regions; to a mirror host with no date for large ones |
| `index-v1.json` | no dates |
| `state.txt` timestamp | trails the filename date by about a day |
| When day D's file appears | early UTC on D+1; one observation late on D itself |
| Retention on the Monaco index | daily files for about one week; first-of-month files for a few months; 1 January files back to 2014 |
| `robots.txt` | disallows `*.osm.pbf`, `*.md5`, and `state.txt` |

**Admission validation**, checked on 2026-09-10 against envtest 1.36.2 with a temporary field and
the rule `timestamp('2020-01-01T00:00:00Z').getHours(self) >= 0`:

| Value | Result |
| --- | --- |
| `UTC`, `America/Vancouver`, `Europe/Berlin`, `EST5EDT` | accepted |
| `Nope/Zone` | rejected: "unknown time zone Nope/Zone" |
| `Local`, `+05:00` | accepted by the rule; `Local` is rejected by its own CEL rule and `+05:00` by the shape pattern, both covered by the envtest specs of the final schema |

**Cron library**, `github.com/robfig/cron/v3` v3.0.1: `ParseStandard` accepts five fields and the
descriptors; it strips a `TZ=`/`CRON_TZ=` prefix and bakes that zone into the schedule; `Next(t)`
is strictly after `t` and returns the zero time when no slot exists within five years; it returns
errors and never panics. The Kubernetes CronJob controller uses the same library, runs only the
most recent missed slot, and requeues with `Next − now + 100 ms`.

**Manager image**: `gcr.io/distroless/static:nonroot` ships CA roots and a zone database, so
outbound HTTPS and `time.LoadLocation` work in-cluster.

## Amendment (2026-12-28): a schedule fires at most once a month

**Why.** Each newer date a check finds is a build, and each build downloads the whole region
extract. Geofabrik publishes about one date a day, so a daily schedule downloads the whole region
about every day: tens of GB for a continent. Geofabrik blocks addresses that download too much and
asks that tools do not make this easy. The limit is fixed and enforced at admission. Loosening it
later (for example twice a month) breaks nobody.

**Why a month, not 15 days.** Cron cannot keep two slots 15 days apart. February has 28 or 29 days,
`*/15` fires on the 1st, 16th and 31st (the 31st to the 1st is one day), and any weekday value fires
weekly. One day of the month is the simplest rule cron can hold.

The validation table above changes in one row:

| Field | Was | Now |
| --- | --- | --- |
| `spec.upgrade.schedule` | single number for minute and hour; full syntax for day, month, weekday; `@daily`, `@midnight`, `@weekly`, `@monthly`, `@yearly`, `@annually` | single number for minute, hour **and day of the month**; full syntax for month; weekday `*` only; `@monthly`, `@yearly`, `@annually` only |
| rejected examples | `0,30 3 * * *`, `@hourly`, `61 3 * * *`, ... | the same, plus `0 3 * * *`, `@daily`, `@midnight`, `@weekly`, `0 3 */15 * *`, `0 3 1,16 * *`, `0 3 1-5 * *`, `0 3 * * 1`, `0 3 1 * mon` |
| accepted examples | `0 3 * * *`, `30 2 * * 1`, `0 3 1 * *`, `@daily` | `0 3 1 * *`, `30 2 15 * *`, `0 3 1 jan,jul *`, `@monthly`, `@yearly` |

- **Days 29 to 31 are accepted.** The cron library skips a month that lacks the day: `0 3 31 * *`
  fires on 31 January, then 31 March. A day no month has, such as `0 3 30 2 *`, has no slot within
  five years and reports `InvalidSchedule`, as before. The API check cannot see that case, nor a
  month range that goes backward, such as `nov-feb`, which also reports `InvalidSchedule`.
- **The rule is the field's pattern, not a CEL rule.** A CEL rule gives a readable message, but
  Kubernetes 1.30 to 1.32 apply it to status writes of an object saved under the old rule, so the
  controller could no longer write status there. The pattern does not have that problem. A rejected
  schedule shows the pattern itself; the user docs spell the rule out.
- **A stored daily or weekly schedule keeps working.** The API server ratchets the pattern: writes
  that leave the schedule unchanged pass, a new schedule must be monthly. The controller still parses
  the old value and keeps firing at its old rate until someone edits it.

Verified on envtest (Kubernetes 1.30.3, 1.31.0, 1.32.0, 1.33.0, 1.34.1, 1.36.2) with the old CRD
installed, a deployment created with `0 3 * * *`, then the new CRD applied:

| Write on the stored object | Result, every version |
| --- | --- |
| status patch (merge patch on the status subresource, as the controller does it) | accepted |
| scale subresource write | accepted |
| `spec.serving.replicas` edit | accepted |
| `spec.upgrade.timeZone` edit, schedule unchanged | accepted |
| schedule changed to `0 3 1 * *`, or `spec.upgrade` removed | accepted |
| schedule changed to another daily value | rejected |

The same check with a CEL rule instead of the pattern rejected the status patch on 1.30.3, 1.31.0
and 1.32.0, and accepted it from 1.33.0.
