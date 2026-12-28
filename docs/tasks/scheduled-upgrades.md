# Schedule upgrades

A deployment can follow new Geofabrik extracts on its own. It checks upstream on a schedule, and
when it finds a newer date, it builds it and swaps to it, like any [upgrade](upgrade-a-dataset.md).

The design is in [proposal 0005](../proposals/0005-scheduled-dataset-upgrade.md).

## Turn it on

Leave `spec.dataset.sourceDate` unset and set `spec.upgrade`:

```yaml
spec:
  dataset:
    region: europe/monaco
    backendVersion: v6.0.0
    # no sourceDate: follow upstream
  upgrade:
    schedule: "0 3 1 * *"        # the 1st of every month at 03:00
    timeZone: Europe/Berlin      # default UTC
```

| Field | Rules |
| --- | --- |
| `schedule` | Fires at most once a month. A five-field cron expression, or one of `@monthly`, `@yearly`, `@annually`. The minute, hour and day-of-the-month fields take one number each, and the weekday field takes only `*`. The month field takes `*`, numbers, names (`jan`), ranges, lists and steps. A month range must go forward: `nov-feb` passes the API check but is not a valid schedule and reports `InvalidSchedule`; write `nov,dec,jan,feb`. So `0 3 1 * *` (the 1st at 03:00) and `0 3 15 jan,jul *` are accepted; `0 3 * * *`, `@daily`, `@weekly`, `0 3 1,16 * *`, `0 3 */15 * *` and `0 3 * * 1` are rejected. A day some months lack, such as `31`, fires only in the months that have it; one no month has, such as `0 3 30 2 *`, reports `InvalidSchedule`. A `TZ=` or `CRON_TZ=` prefix is rejected: use `timeZone`. A rejected schedule shows the validation pattern itself, not a sentence: check it against these rules. A schedule saved before this limit keeps its old rate until it is edited. After the edit, the slot that was already planned still runs once. |
| `timeZone` | An IANA zone name such as `UTC` or `Europe/Berlin`. `Local` and fixed offsets are rejected. Default `UTC`. |

## Three modes

| `sourceDate` | `spec.upgrade` | Mode | Behaviour |
| --- | --- | --- | --- |
| set | any | **Pinned** | Serves that date. A schedule is accepted but does nothing. |
| unset | set | **Tracking** | Checks upstream on each slot of the schedule. |
| unset | unset | **Frozen** | Finds the newest date once, when nothing is served yet. After that it moves only when you change `backendVersion`, which runs one upstream check at once. |

## What a check does

1. It asks Geofabrik for dated extracts of the region, newest first: 10 dates, today (UTC) and the
   9 days before. The first date whose extract exists wins.
   - An HTTP 404 means that date has no extract. The check moves on to the day before.
   - A redirect (301, 302, 303, 307 or 308) to a file with the same dated name means the extract
     exists. A redirect to another name fails the check.
   - A timeout, a network error, a 5xx or a 429 is asked again for the same date: up to 3 attempts,
     2 seconds apart. If the date still fails, the check fails.
   - A date that fails is never skipped, because the check could then settle on an older extract
     than the newest.
   - Any other answer fails the check at once.
2. If that date is newer than the served one, the deployment builds it and swaps to it.
3. It records the result in `status.upgrade`.

The tracked date never goes back. A check that finds an older date changes nothing.

| `status.upgrade` field | Meaning |
| --- | --- |
| `sourceDate` | The newest date a check has found. |
| `lastCheckTime` | When the last check ran. |
| `lastSuccessfulCheckTime` | When the last check succeeded. |
| `nextCheckTime` | When the next check is due. Shown as `NEXTCHECK` in `kubectl get -o wide`. |

## When a check fails

- Serving is not touched. The deployment keeps its current data.
- `UpstreamTracking` turns `False` with reason `UpstreamCheckFailed`, and a warning event
  `UpstreamCheckFailed` is recorded.
- A failed check runs again every 5 minutes, for up to one hour after the slot (or after the
  first attempt, if that ran more than one hour after the slot). Then it waits for the next slot.
- When no dated extract exists in the 10-day window, there is no retry: the check waits for the next
  slot.
- A new deployment with nothing to serve yet cannot start without a date. Its `Ready` condition is
  `False UpstreamCheckFailed` until a check succeeds. After the retries it waits for the next slot,
  or, with no schedule, for an edit of the spec.

## Conditions

`UpstreamTracking` exists only while `spec.upgrade` is set.

| Status | Reason | Meaning |
| --- | --- | --- |
| `True` | `Tracking` | Checks run on the schedule. |
| `False` | `Pinned` | `sourceDate` is set, so checks do not run. |
| `False` | `UpstreamCheckFailed` | The last check failed. |
| `False` | `InvalidSchedule` | The schedule has no next slot within five years. |

## Pin and unpin

- **Pin:** set `sourceDate`. Scheduled upgrades stop until you remove it. A rollback on a tracking
  deployment works this way, see [Roll back](rollback.md#on-a-tracking-deployment-a-rollback-pins).
- **Unpin:** remove `sourceDate`. The deployment keeps the served date and checks upstream at the
  next slot of the schedule, not at once.

```bash
kubectl patch osrmdeployment monaco --type merge -p '{"spec":{"dataset":{"sourceDate":null}}}'
```

To alert on a forgotten pin, fire when
`osrm_deployment_condition{type="UpstreamTracking",reason="Pinned"} == 1` for longer than a
rollback should last, for example `for: 7d`.

## Things to know

- A due check waits while a build or a rollout toward the target is in progress.
- At `replicas: 0` the scheduled check (and the check after a `backendVersion` edit) waits. A slot
  that came due at zero is checked on the scale-up. A new deployment still looks up its first date at
  zero. The pods
  start on the current dataset; a newer date then builds and swaps like any upgrade.
- A check only looks at the last 10 dates, and Geofabrik keeps daily extracts for about a week.
- A build of a large region takes hours. Choose the day and hour with the build time in mind.
- Each new date is a full download of the region. See
  [Download responsibly](../operations/download-responsibly.md).
