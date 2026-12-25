# Proposal 0007 — Operator metrics

|                          |                                                                                              |
| ------------------------ | -------------------------------------------------------------------------------------------- |
| **Status**               | Adopted                                                                                      |
| **Authors**              | @juliorenner                                                                                 |
| **Created**              | 2026-11-27                                                                                   |
| **Supersedes (in part)** | [Proposal 0001](./0001-osrm-operator.md) — the "Observability: metrics & events" and "Notification channels" future-work notes |
| **Tracking issue**       | [#19](https://github.com/juliorenner/osrm-operator/issues/19)                               |

> This is the design of record for the metrics the operator exposes about its own resources.
> Proposal 0001 promised "Prometheus metrics from the controller" as "the preferred first step" for
> monitoring and alerting. This document delivers that promise: six metrics, on the endpoint the
> manager already serves, derived from the status each pass writes. Every claim about the libraries
> and the manifests below was verified; see the [Verification record](#verification-record).

## Summary

- **Six domain metrics** on the existing `/metrics` endpoint: condition state, swap outcomes,
  upstream check outcomes, the date of the served data, build outcomes, build duration.
- **Prometheus format, Prometheus client.** No new endpoint, no new port, no new flag.
- **Derived from status, not from code paths.** One function per kind compares the status before a
  pass with the status the pass wrote. Handlers and the reconcile steps do not change.
- **No API change and no RBAC change.**
- **The names are a contract.** One test pins every exposed name and label.
- **No webhook notifier.** Alert routing stays in the user's monitoring stack.

## Table of contents

- [Motivation](#motivation)
- [Goals and non-goals](#goals-and-non-goals)
- [The metrics](#the-metrics)
- [Rules](#rules)
- [Status and reporting](#status-and-reporting)
- [The reconcile pass](#the-reconcile-pass)
- [Contract](#contract)
- [Compatibility and rollout](#compatibility-and-rollout)
- [Alternatives considered](#alternatives-considered)
- [Impact on earlier proposals and the ADRs](#impact-on-earlier-proposals-and-the-adrs)
- [Open questions and future work](#open-questions-and-future-work)
- [Verification record](#verification-record)

---

## Motivation

Today the only way to know a swap was reverted, or an upstream check keeps failing, is to read the
CR or catch a Kubernetes event.

- **Conditions need someone to look.** Nothing alerts on a condition by itself.
- **Events expire and can be lost.** A `SwapReverted` that happens while an autoscaler or budget
  conflict stands is never emitted, because the pass sends one warning and the conflict wins.
- **The manager serves only generic metrics.** controller-runtime's defaults cover reconcile
  counts, durations, and the work queue. Nothing says what happened to a deployment or a dataset.

The production validation planned before v1 needs these signals to read its own results.

## Goals and non-goals

**Goals**

- A user can alert on: a deployment that is not Ready, a swap that was reverted, upstream checks
  that keep failing, stale served data, and failed builds.
- A user can graph how long builds take.
- The metrics work with a plain Prometheus scrape and with an OpenTelemetry Collector scraping the
  same endpoint.
- Recording a metric never changes what a pass does and never fails a pass.

**Non-goals**

- **A webhook notifier.** Alertmanager already routes alerts. A notifier would pull secrets,
  retries, and rate limits into the operator.
- **OTLP export or the OpenTelemetry SDK.** The names follow OpenTelemetry's Prometheus naming
  (unit suffix, `_total` on counters), so a later move changes the instrumentation, not the names.
- **Metrics about `osrm-routed` itself** (request rate, latency). `osrm-routed` exposes none, so
  they need a design of their own; see [Open questions](#open-questions-and-future-work).
- **A condition gauge for `OSRMDataset`.** The deployment's `DatasetUpToDate` condition already
  says `BuildingDataset` and `TargetDatasetFailed`. See [Alternatives](#alternatives-considered).
- **Alert rules and dashboards.** Example queries are documented; shipping rules is future work.
- **New or changed events.** The event audit is a follow-up; see
  [Open questions](#open-questions-and-future-work).

## The metrics

There is no API change. This section stands where the API section stands in other proposals.

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `osrm_deployment_condition` | gauge | `namespace`, `name`, `type`, `status`, `reason` | `1` for the current status and reason of each condition. One series per condition. |
| `osrm_deployment_swaps_total` | counter | `namespace`, `name`, `result` | Dataset swaps that ended. `result` is `completed` or `reverted`. |
| `osrm_deployment_upstream_checks_total` | counter | `namespace`, `name`, `result` | Upstream checks that ran. `result` is `succeeded` or `failed`. |
| `osrm_deployment_served_source_timestamp_seconds` | gauge | `namespace`, `name` | The source date of the served dataset, as a Unix time at 00:00 UTC. No series while the served date is empty or does not parse. |
| `osrm_dataset_builds_total` | counter | `namespace`, `region`, `profile`, `reason` | Builds that finished. `reason` is the dataset's final `Ready` reason, as the status writes it. |
| `osrm_dataset_build_duration_seconds` | histogram | `namespace`, `region`, `profile`, `result` | Time from dataset creation to finish. `result` is `succeeded` or `failed`. |

Histogram buckets, in seconds: 60, 300, 900, 1800, 3600, 7200, 14400, 28800, 43200, 64800, 86400.
That is 1, 5, 15, and 30 minutes, then 1, 2, 4, 8, 12, 18, and 24 hours. The top bucket is the
compile Job's own deadline: a Job that runs longer is failed by Kubernetes. A build that passes 24
hours end to end, because the snapshot or the volume added time, lands in `+Inf`.

**Example queries**

| Question | Query |
| --- | --- |
| Is a deployment not Ready? | `max without(reason) (osrm_deployment_condition{type="Ready",status="False"}) == 1` |
| Was a swap reverted in the last day? | `increase(osrm_deployment_swaps_total{result="reverted"}[1d]) > 0` |
| Is a swap stuck on a failed verdict? | `osrm_deployment_condition{type="DatasetUpToDate",reason="SwapFailed"} == 1` |
| Is upstream tracking failing? | `osrm_deployment_condition{type="UpstreamTracking",reason="UpstreamCheckFailed"} == 1`, held for some hours |
| Is the served data older than 10 days? | `time() - osrm_deployment_served_source_timestamp_seconds > 10 * 86400` |
| Did a build fail? | `increase(osrm_dataset_builds_total{reason!="Succeeded"}[1d]) > 0` |

Four things a reader of these queries should know:

- **`reason` is part of the series.** A condition that changes reason becomes a new series, which
  restarts an alert's `for:` timer. `max without(reason)` avoids that.
- **One bad slot is many failed checks.** A failed check retries every five minutes for an hour.
  Alert on the condition gauge, and use the counter for graphs.
- **`reverted` counts real reverts only.** A scale write retries no failed swap early (proposal 0009
  amendment, proposal 0010), so it never adds a revert. Nor does a failed swap held through a
  missing prerequisite, or one an upgraded operator names for the first time. A retry that fails
  adds one.
- **Pair every counter alert with the condition gauge.** A counter can miss an event that comes
  before a scrape saw its series at `0` (rule 13). The gauge is a level and has no such gap:
  `osrm_deployment_condition{reason=~"SwapRetryPending|SwapFailed"}` for a revert (`SwapFailed`
  alone once no retry is left),
  `osrm_deployment_condition{reason="TargetDatasetFailed"}` for a failed build of a deployment's
  target. A standalone `OSRMDataset` has no gauge, so its failed builds keep the gap.

## Rules

1. Every metric is derived from two values: the status a pass started with and the status it wrote.
   Counters come from the difference. Gauges come from the status the pass wrote.
2. Metrics are recorded at most once per pass, by the controller, after the status patch succeeds.
   A pass whose patch fails records nothing.
3. Handlers never record metrics, the same way they never log.
4. A counter moves on a change of status, never on a pass. A pass that changes nothing counts
   nothing.
5. A swap is `completed` when the served dataset name changes from one name to another. The first
   dataset a deployment ever serves is not a swap.
6. A swap is `reverted` when `status.datasetSwap.lastFailureTime` moves forward: each failed attempt,
   the first and each failed retry, counts once (amended with proposal 0010; before it, a new name in
   `status.datasetSwap.failedDataset` counted, and before proposal 0009 the `SwapFailed` reason).
7. An upstream check ran when `status.upgrade.lastCheckTime` is set after the pass and is later
   than it was before, or was unset before. It succeeded when `lastSuccessfulCheckTime` moved the
   same way. A time that is cleared, as pinning a tracked deployment does, is not a check.
8. A build finished when the dataset's `Finished` condition becomes `True`. It is counted once:
   the dataset controller reads its CR from the API server, not the cache, so a pass never sees a
   finished dataset as unfinished.
9. On every observed pass, the gauges of a deployment are set from the status the pass wrote. One
   series is set per condition it has, then the series that are no longer current are removed. So
   there is one series per condition type between passes, a scrape never misses a condition that
   did not change, and a manager restart restores them on the first pass. A scrape during a pass
   that changes a condition can see the old and the new series together, so alerts should use
   `for:`.
10. When a pass reads a deployment as not found, every series labelled with its namespace and name
    is removed. A deployment deleted and recreated before such a pass keeps its counters; its
    gauges are rebuilt by its next pass.
11. Dataset metrics are labelled by region and profile, never by dataset name. A dataset name is
    unique per build, so it would add a series for every build forever. Dataset series are never
    removed while the manager runs; see invariant 28.
12. Recording a metric cannot return an error and cannot change the result of a pass.
13. Counter series start at `0`. Both `result` values of each deployment counter exist from the
    deployment's first observed pass. The build series of a namespace, region and profile
    (`Succeeded` plus the four terminal failure reasons) exist from the first observed pass of any
    deployment in that namespace whose `spec.dataset` has that region and profile, and otherwise
    from the first observed pass of a dataset that has them. A counter that first appears above `0`
    is invisible to `increase()`. This closes most of that gap, not all of it: an event before the
    first scrape that saw the `0` is still born above `0`. For example, the first pass after a
    manager restart may be the one that reverts a swap, or a standalone dataset may finish its
    build before a scrape. Pair counter alerts with the condition gauge.

## Status and reporting

No condition, reason, status field, or event changes. The metrics report what the status already
says.

| Status source | Metric it feeds |
| --- | --- |
| `Ready`, `DatasetUpToDate`, `UpstreamTracking` conditions | `osrm_deployment_condition` |
| `status.served.dataset` | `osrm_deployment_swaps_total{result="completed"}` |
| `status.datasetSwap.lastFailureTime` moves forward (rule 6) | `osrm_deployment_swaps_total{result="reverted"}` |
| `status.upgrade.lastCheckTime`, `lastSuccessfulCheckTime` | `osrm_deployment_upstream_checks_total` |
| `status.served.sourceDate` | `osrm_deployment_served_source_timestamp_seconds` |
| `OSRMDataset` `Finished` and `Ready` conditions | `osrm_dataset_builds_total`, `osrm_dataset_build_duration_seconds` |

## The reconcile pass

The steps of both controllers stay as they are. One call is added where the status patch already
happens. One read changes: the dataset controller reads its CR from the API server, as the
deployment controller already does. A cached read can still show `Finished=False` right after the
pass that finished the build, and that pass would then count the build a second time.

```mermaid
flowchart TD
    A[Read the CR] -->|deployment not found| F[Forget the deployment's series]
    A --> B[Keep a copy of the status: before]
    B --> C[Steps 1 to 5, unchanged]
    C --> D[Deferred status patch]
    D -->|patch failed| E[Record nothing]
    D -->|patch succeeded| G[Observe before and after]
    G --> H[Set gauges, add to counters]
```

How one deployment's swap moves the metrics:

```mermaid
stateDiagram-v2
    [*] --> Serving: first dataset served, no swap counted
    Serving --> RollingOut: target dataset ready
    RollingOut --> Serving: served name changes, swaps_total completed +1
    RollingOut --> SwapFailed: rollout given up, swaps_total reverted +1
    SwapFailed --> RollingOut: a new target or a rebuilt dataset
    SwapFailed --> SwapFailed: later passes, nothing counted
```

**Where the code lives.** A new package `internal/metrics` holds the six collectors behind one
type, `Observer`. It has two observe methods, one for an `OSRMDeployment` and one for an
`OSRMDataset`, each taking the object before and after the pass. A third method,
`ForgetDeployment`, removes a deleted deployment's series. They touch nothing but the collectors
and the condition series last set per deployment. The package registers on a
`prometheus.Registerer` it is given: controller-runtime's registry in `cmd/main.go`, a fresh
registry in tests.

## Contract

Invariants, in addition to PR #47's eight, 0005's 9–14, and 0006's 15–24:

25. Recording metrics never writes to the API server and needs no RBAC verb.
26. A status patch that fails records nothing, so a retried pass cannot count a change twice.
27. A manager restart does not recount a change: counters move on the difference between the
    stored status and the new status, and the stored status already holds the change.

    The other half: **a counter can be low, never high.** These changes are never counted:

    | Case | Why |
    | --- | --- |
    | The status patch is stored, but the operator sees the call fail; or the manager dies between the patch and the recording | the next pass finds the change already stored |
    | A revert whose pass fails after the Deployment is reverted but before the status is written, for example because the autoscaler apply errors | no `SwapFailed` is stored, and the swap is retried |
    | Two upstream checks in the same wall-clock second | `lastCheckTime` is stored to the second, so the second check does not move it |

    The gauges have no such gap. They are exact levels of the stored status.
28. No metric carries a dataset name. `name` is bounded by the live deployments and is removed
    with them. Dataset series are keyed by namespace, region and profile, and are never removed
    while the manager runs. `spec.region` is checked by a pattern, not against a closed list, so a
    user allowed to create datasets or deployments can add series for new regions. A maximum length
    would bound the size of each label, not the number of series.
29. The exposed metric names, types, and label names change only with a proposal.

Scenarios. Every row becomes a test in the code PR.

| # | Situation | Before | After | Effect |
| --- | --- | --- | --- | --- |
| 1 | First dataset served | served empty | served `A`, `Ready=True` | condition gauge set; source timestamp set; no swap counted |
| 2 | Swap completes | served `A` | served `B` | `swaps_total{completed}` +1; source timestamp moves |
| 3 | Swap reverted | `DatasetUpToDate=RollingOut` | `DatasetUpToDate=SwapFailed` | `swaps_total{reverted}` +1 |
| 4 | Later pass on a failed swap | `SwapFailed` | `SwapFailed` | nothing counted |
| 5 | Swap reverted while a conflict stands | `RollingOut`, `Ready=AutoscalerConflict` | `SwapFailed`, `Ready=AutoscalerConflict` | `swaps_total{reverted}` +1 |
| 6 | Condition changes reason | `Ready=False/Deploying` | `Ready=True/Ready` | old series gone, new series `1` |
| 7 | Schedule removed | `UpstreamTracking` present | condition removed | its series gone |
| 8 | Upstream check succeeds | `lastCheckTime=t1` | both check times `t2` | `upstream_checks_total{succeeded}` +1 |
| 9 | Upstream check fails | `lastCheckTime=t1` | `lastCheckTime=t2`, success time unchanged | `upstream_checks_total{failed}` +1 |
| 10 | Pass with no status change | any | same | nothing counted; gauges unchanged |
| 11 | Status patch fails | any | any | nothing recorded |
| 12 | Deployment deleted | exists | not found | every series for it removed |
| 13 | Build succeeds | `Finished=False` | `Finished=True`, `Ready=True/Succeeded` | `builds_total{Succeeded}` +1; duration observed with `succeeded` |
| 14 | Build fails terminally | `Finished=False` | `Finished=True`, `Ready=False/CompileOOMKilled` | `builds_total{CompileOOMKilled}` +1; duration observed with `failed` |
| 15 | Build fails but will retry | `Finished=False` | `Finished=False`, `Ready=False/CompileJobSyncFailed` | nothing counted |
| 16 | Exposition | all metrics registered | scrape | names, types, and labels match the table above exactly |
| 17 | First pass after a manager restart | serving, `Ready=True` | same | gauges present; every counter series present at `0` |
| 18 | A tracked deployment is pinned | check times set | check times cleared | nothing counted |
| 19 | First upstream check | no check time | both check times `t1` | `upstream_checks_total{succeeded}` +1 |
| 20 | A pass runs on a stale cached dataset | API server has `Finished=True`, cache has `False` | — | the pass short-circuits; build counted once |

## Compatibility and rollout

- **Additive.** No CRD change. An operator upgrade starts exposing the metrics; nothing else moves.
- **The endpoint is unchanged.** `/metrics` on `:8443`, HTTPS, behind authentication and
  authorization, as the default manifests configure it today. A scraper needs the existing
  `metrics-reader` role.
- **The `ServiceMonitor` stays opt-in**, as the scaffold has it.
- **Label collision.** A Prometheus scrape adds its own `namespace` label for the target. The
  metric's `namespace` label then arrives as `exported_namespace`, unless the scrape config sets
  `honorLabels: true`. This is standard Prometheus behaviour and the runbook says so.
- **Counters start at zero after a manager restart.** `increase()` and `rate()` handle that.
  Every deployment is reconciled when the manager starts, so its counters and the build series of
  its region and profile are back at `0` after its first observed pass. A standalone dataset's
  build series come back with its own first observed pass; a finished one has none. An event
  before the first scrape that saw the `0` is still missed (rule 13).
- **Counters can be low, never high.** A change can go uncounted in the three cases under
  invariant 27. No change is counted twice. The gauges are exact.
- **Gauges come back on the first pass after a restart.** Every deployment is reconciled when the
  manager starts.
- **Only the leader exposes these metrics.** A replica that is not the leader runs no pass, so its
  `/metrics` has no `osrm_*` series.
- **A cancelled build is not counted.** A dataset deleted before it finishes, as garbage collection
  does to a superseded build, records nothing.
- **The dataset controller's CR read moves from the cache to the API server.** One extra `GET` per
  dataset pass. Datasets reconcile rarely, and a finished one only wakes for cleanup.

## Alternatives considered

1. **OpenTelemetry SDK with its Prometheus exporter.** Rejected for now. The exporter is still
   pre-1.0, and controller-runtime's own metrics stay on the Prometheus client, so the binary would
   carry two instrumentation styles. The naming choice keeps this door open.
2. **OTLP push next to Prometheus.** Rejected: it adds an endpoint, credentials, and retry config
   for no v1 consumer.
3. **Counting in the reconcile steps or in handlers.** Rejected: a pass sees a state, not a change,
   so a step would count the same revert on every poll. It would also spread recording across
   packages that today neither log nor emit events.
4. **kube-state-metrics custom-resource state for the conditions.** Rejected as the only source:
   it needs per-cluster configuration, and it cannot count swaps or time builds. A user may still
   run it alongside.
5. **A per-dataset condition gauge.** Rejected: a finished dataset stops reconciling, so its gauge
   would vanish on a manager restart. The deployment's `DatasetUpToDate` condition covers the case.
6. **A webhook notifier.** Rejected: see non-goals.

## Impact on earlier proposals and the ADRs

| Document | Impact |
| --- | --- |
| Proposal 0001 | The metrics part of its "Observability: metrics & events" note is delivered here, without an in-flight builds gauge. The event audit is a follow-up. Its "Notification channels" note is closed as not planned. |
| ADR-0001 | Conforms. The deferred status patch is the single place a pass's result is known; metrics read it there. |
| ADR-0002 | Conforms. `internal/metrics` is a new package. It writes only its own collectors and its record of the condition series it last set per deployment. It is not a handler: it reads no cluster object. |
| ADR-0006 | Conforms. No new verb; `role.yaml` does not change. |
| ADR-0007 | Conforms. Table-driven unit tests for the observe functions, controller tests for the wiring. The e2e suite scrapes the endpoint twice more: after a real build (`osrm_dataset_builds_total{reason="Succeeded"} 1`), and after a swap (the `Ready=True` condition gauge and `osrm_deployment_swaps_total{result="completed"} 1` for that deployment). |
| ADR-0013 | Amendment in the code PR: metrics are recorded at most once per pass, by the controller, from the status before and after; handlers never record them. |

## Open questions and future work

- **Event audit (follow-up PR, after the production validation).** Check the event set for gaps,
  and fix the lost `SwapReverted` when a conflict stands. Add whatever metric the validation shows
  is missing. Changes inside this capability need no new proposal unless a name changes.
- **`honorLabels` in the scaffolded `ServiceMonitor`.** Unverified which behaviour the first real
  Prometheus consumer expects. Decide when it is wired up.
- **Shipped alert rules** (`PrometheusRule`) and a dashboard.
- **OpenTelemetry instrumentation and OTLP export.**
- **Build size** (snapshot size) as a metric.
- **A closed list of regions.** Only that would bound the number of dataset series (invariant
  28). A maximum length on `spec.region` would bound only the size of each label.
- **Request metrics for the serving pods.** `osrm-routed` has no metrics endpoint and no flag for
  one. Today request rate and latency can only come from in front of it: the user's ingress,
  gateway, or mesh. An operator-managed option would be a sidecar in the serving pod, which is new
  API surface and needs its own proposal.

## Verification record

Checked 2026-11-27 against the module cache and the repository at `cfb4474`.

| Claim | How it was checked | Result |
| --- | --- | --- |
| controller-runtime exposes one global registry that the manager's endpoint serves | `pkg/metrics/registry.go:30` in `controller-runtime@v0.24.1` | `var Registry RegistererGatherer = prometheus.NewRegistry()` |
| The Prometheus client can remove all series matching some labels | `prometheus/vec.go:113` in `client_golang@v1.23.2` | `DeletePartialMatch` exists |
| The Prometheus client ships a test helper package | `prometheus/testutil/` in `client_golang@v1.23.2` | present |
| The Prometheus client is already in the build | `go.mod:67` at `cfb4474` | `client_golang v1.23.2 // indirect`; direct since the metrics code landed |
| The default manifests serve metrics on `:8443` | `config/default/manager_metrics_patch.yaml` | `--metrics-bind-address=:8443` |
| The `ServiceMonitor` is scaffolded and off | `config/default/kustomization.yaml:27` | `#- ../prometheus` |
| The e2e suite already scrapes the endpoint | `test/e2e/e2e_test.go:188` at `cfb4474` | "should ensure the metrics endpoint is serving metrics" |
| A pass has the status before and after in one place | `internal/controller/osrmdeployment_controller.go:147`, `osrmdataset_controller.go`, at `cfb4474` | `client.MergeFrom(obj.DeepCopy())` then one deferred `Status().Patch`; the copy is now kept as `before` |
| A finished dataset writes no status again | `internal/controller/osrmdataset_controller.go`, terminal short-circuit | returns before the deferred patch is armed — **only when the read sees `Finished=True`**. At `cfb4474` the read was cached, and the build PVC delete wakes a pass right behind the terminal one. Read by review, not reproduced; rule 8 closes it, and the read now goes to the API server |
| Pinning clears the check times without a check | `internal/upgrade/handler.go:96-98` | a pinned pass returns an empty `Upgrade`, which the controller writes as is |
| `osrm-routed` has no metrics endpoint option | `docker run --rm ghcr.io/project-osrm/osrm-backend:v6.0.0 osrm-routed --help` | no metrics, stats, or monitoring flag among its options |
| The OpenTelemetry Prometheus exporter is pre-1.0 | `go list -m -versions go.opentelemetry.io/otel/exporters/prometheus` | latest `v0.69.0` |

**Not verified, and open**

- Typical build durations. The buckets span one minute to the compile Job's 24-hour deadline
  (`compileActiveDeadlineSeconds` in `internal/compiler/utils.go`), but where real builds fall
  inside that range was not measured.
- That an OpenTelemetry Collector's Prometheus receiver scrapes this endpoint with the bearer token.
  It is the documented use of that receiver; it was not run here.
- The scrape configuration of the first real Prometheus consumer (the label collision above).

## Verification record — implementation (2026-11-27)

The commit ids in this record and the next one name commits of the working branch as it was
checked. The branch was folded into a few commits before review, so those ids are not in the
repository history. The code and tests checked at `58ae6f7` are the code and tests this change
merges.

This record is kept as it was taken. The static gates ran at `99f93f4`. The cluster checks and
`make test-e2e` ran at `bc83f85`. Later commits changed product code, starting with `413877c`, so
these checks do not cover the final head. The checks at the final head are recorded in a section
below.

Checked on 2026-11-27 and 2026-11-28 (UTC). The static gates ran at `99f93f4`. The cluster checks
and `make test-e2e` ran at `bc83f85`. The two commits between them change only
`docs/local-testing.md` and `test/e2e/`, so the product code is the same at both. The cluster was a
throwaway Kind cluster (kindest/node v1.37.0) set up per `docs/local-testing.md` sections 1 and 2.
Scrapes used the runbook's section 4f reader, token, and port-forward. Region `europe/monaco`,
profile `car`, namespace `default` in every line below.

| Claim | How it was checked | Result |
| --- | --- | --- |
| The gates pass | `make manifests generate fmt vet lint test`, `make kube-linter trivy-scan` at `99f93f4`; `make fmt vet lint` again at `bc83f85` | all exit 0; `0 issues.`; `No lint errors found!`; trivy 0 vulnerabilities; no generated drift |
| No RBAC change (invariant 25) | `git diff origin/main -- config/rbac/role.yaml`; `grep -i forbidden` on three manager logs | empty diff; 0 `forbidden` lines |
| The e2e suite scrapes the new metrics after a real build | `make test-e2e` on its own throwaway cluster at `bc83f85` | `Ran 8 of 8 Specs` `SUCCESS!`, including "should count the finished build on the metrics endpoint" |
| Nothing is printed before the first CR | scrape right after deploy | no `osrm_` line |
| Counter series exist at `0` from the first pass (rule 13) | scrape 2 s after creating `OSRMDataset happy`, and 2 s after creating the sample `OSRMDeployment` | all five `osrm_dataset_builds_total{...reason=...} 0`; both `swaps_total` and both `upstream_checks_total` results at `0` |
| One build counts once (rule 8, scenario 20) | scrape after `happy` finished, again 3.5 minutes later | `osrm_dataset_builds_total{...reason="Succeeded"...} 1` and `osrm_dataset_build_duration_seconds_count{...result="succeeded"} 1` both times, though the log shows several passes within the second around the finish |
| Runbook 4f row: section 4 failure path | `baddate` with `sourceDate: 270101` | `osrm_dataset_builds_total{...reason="SourceNotFound"...} 1`; duration `_count{...result="failed"} 1` |
| Runbook 4f row: section 4b swap | swap from `261124` to `261126` | `osrm_deployment_condition{...reason="Ready",status="True",type="Ready"} 1`, `osrm_deployment_swaps_total{...result="completed"} 0` → `1`; the first dataset served counted no swap (rule 5) |
| The source timestamp is the served date at 00:00 UTC | gauge value against `date -u -r` | `1.7954784e+09` = 2026-11-24 00:00 UTC, then `1.7956512e+09` = 2026-11-26 |
| Later steps add to the same series | 4b failure path (`270101`), then recovery to `261127` | `SourceNotFound` `2`; `completed` `2`; `Succeeded` `4`, duration `_count` `4`; a garbage-collected dataset counted nothing again |
| A restart does not recount (invariant 27, scenario 17) | `kubectl rollout restart` of the manager after the state above | gauges back on the first pass (`Ready`, `DatasetUpToDate`, source timestamp); `completed 0`, `reverted 0`; no dataset series until a new build starts (see below) |
| Upstream checks count per check (rule 7, scenario 9) | runbook 4d: unpin and schedule a slot 3 minutes ahead | the check failed (a Geofabrik timeout, not this change); `upstream_checks_total{...result="failed"} 1`, then `2` after the 5-minute retry; condition series moved from `Tracking` to `UpstreamCheckFailed` |
| A build that finishes across a manager stop counts once | runbook 4c froze the manager mid-compile | `Succeeded 1`, duration `_count 1` (68 s, creation to finish) |
| Runbook 4f row: section 4c after the revert | real 2100 s progress deadline, no constant changed | `osrm_deployment_swaps_total{...result="reverted"} 1` and `{...result="completed"} 0`; unchanged one minute later, one `SwapReverted` event (rule 4, scenario 4) |
| Runbook 4f row: section 4c after the re-arm (historical: before the proposal 0009 amendment, an edit retried a failed swap; it is now retried by deleting the dataset, which compiles again) | untaint, `replicas: 2`, wait for `UpToDate` | `reverted 1`, `completed 1`; no new compile Job |
| Delete removes every series (rule 10, scenario 12) | `kubectl delete osrmdeployment osrmdeployment-sample` | 0 `osrm_deployment_*` lines |
| Names, types, labels match the table (scenario 16, rule 11) | `# TYPE` lines and the label sets of every scrape | six names with the table's types and label names; no dataset name in any `osrm_` line |

**Seen, and not a miscount**

- At `bc83f85`, after a manager restart, `osrm_dataset_builds_total` had no series until a dataset
  that is not finished was reconciled. A finished dataset returns before the deferred patch, so
  its pass is not observed. Since then, a deployment's pass also creates the build series of its
  region and profile at `0`, so they come back with each deployment's first observed pass. A
  standalone dataset's series still come back only with its own first pass. Either way,
  `increase()` sees a build only if a scrape saw its series at `0` first (rule 13).

**Not verified, and open**

- Scenario 18 (pinning clears the check times, nothing counted) on a cluster. The pin ran right
  before the 4c freeze, and the restart reset the counters. Unit tests cover it.
- A succeeded upstream check on a cluster. Both checks timed out against Geofabrik from inside the
  cluster, while the same request from the host returned 404 in 2.6 s. Cause not found.
- Scraping across a manager restart through the same port-forward. It was restarted each time, not
  tested broken.

## Verification record — final head (2026-11-28)

Checked on 2026-11-28 (UTC). GitHub Actions could not run, so this local run stands in for CI. It
ran the steps of `go-gates.yml` and `test-e2e.yml` that can run locally. Every check below ran at
`58ae6f7`, except the flake study, which ran at `efdae3e` and on `origin/main` (`9f8b9a5`). The
three commits after `efdae3e` change only `test/e2e/`, one assertion in
`internal/controller/osrmdeployment_controller_test.go`, and docs. No product code changed.

The cluster checks used throwaway Kind clusters (kind v0.33.0, default node image), never a
long-lived one. Region `europe/monaco`, profile `car`, namespace `default` in every line below.

| Claim | How it was checked | Result |
| --- | --- | --- |
| The linter config is valid | `make lint-config` | exit 0 |
| No generated drift | `make manifests generate`, then `git status --short` and `git diff --exit-code` | exit 0; empty status |
| Format, vet and lint pass | `make fmt vet lint`; `go vet -tags e2e ./test/...` | all exit 0; `0 issues.` |
| The module files are tidy | `go mod tidy`, then `git diff --exit-code -- go.mod go.sum` | exit 0 |
| The unit and envtest suites pass | `make test` | exit 0; every package `ok`; `internal/controller` 92.5%, `internal/metrics` 100.0%, the rest 90.9% to 97.4% |
| Coverage is above the floor | `make cover-check` | exit 0; every package `ok` |
| The manifests and generated resources lint clean | `make kube-linter` | `No lint errors found!` |
| No reachable vulnerability | `make govulncheck` | `No vulnerabilities found.` `Your code is affected by 0 vulnerabilities.` |
| No fixable vulnerability or secret | `make trivy-scan`, and `trivy fs` with CI's flags (`--skip-dirs bin,dist` added) | both exit 0; `go.mod` 0 vulnerabilities. Local trivy is 0.74.0; CI uses the latest |
| No config change against main | `git diff origin/main -- config/` | empty |
| The e2e suite passes | `make test-e2e KIND_CLUSTER=osrm-e2e-final-58ae` | `Ran 9 of 9 Specs in 221.076 seconds` `SUCCESS! -- 9 Passed`; the cluster was deleted after the pass |
| The e2e scrapes work with the pod's own token | the three metrics specs: "should ensure the metrics endpoint is serving metrics", "should count the finished build on the metrics endpoint", "should report the serving deployment and its swap on the metrics endpoint" | all pass; the first asserts `HTTP/1.1 200 OK`; the logged command reads `--oauth2-bearer $(cat /var/run/secrets/kubernetes.io/serviceaccount/token)` |
| The e2e log prints no token | `grep -c -E 'Bearer [A-Za-z0-9_-]{20,}'` and `grep -c -E 'eyJ[A-Za-z0-9_-]{20,}'` on the whole log | `0` and `0` |
| Build series exist at `0` before the dataset finishes (new at this head) | runbook 4f commands as written; scrape 3 s after creating the sample `OSRMDeployment` (`sourceDate: 261125`), dataset still `Compiling` | all five `osrm_dataset_builds_total{...reason=...} 0` (`CompileJobFailed`, `CompileOOMKilled`, `SnapshotFailed`, `SourceNotFound`, `Succeeded`); both `swaps_total` and both `upstream_checks_total` results at `0` |
| One build counts once | scrape 9 s after the dataset finished, again at `Ready`, again 3.5 minutes later | `osrm_dataset_builds_total{...reason="Succeeded"...} 1` and `osrm_dataset_build_duration_seconds_count{...result="succeeded"} 1` all three times |
| The source timestamp is the served date at 00:00 UTC | gauge value against `date -u -r` | `1.7955648e+09` = 2026-11-25 00:00 UTC |
| No RBAC denial | `grep -ci forbidden` on the manager log | `0` |
| Nothing is printed before the first CR | scrape right after deploy | no `osrm_` line |

The spot-check cluster was deployed from `config/default` rendered with `kustomize build`, with the
image set in the rendered copy, not with `make kind-deploy`. This kept it from editing
`config/manager/kustomization.yaml` while `make test-e2e` was running. Runbook 4f's commands worked
as written.

**Flake study**

An earlier run saw one envtest spec fail once: `Owned disruption budget recovery` "should recreate
an owned disruption budget that was deleted", timed out after 60 s in `quiesceDeployment`. It passed
on four re-runs. Here, `go test ./internal/controller/ -count=1` ran five times in a row on each
side, with nothing else heavy running.

| Sha | Runs | Passed | Suite time |
| --- | --- | --- | --- |
| `efdae3e` (this branch) | 5 | 5 | 14.5 s to 15.4 s |
| `9f8b9a5` (`origin/main`) | 5 | 5 | 13.7 s to 14.9 s |

The failure did not come back on either side in ten runs. The spec and the helper exist on both.
Whether the flake also exists on main is **unverified**: ten clean runs neither show it nor rule it
out.

**Not verified, and open**

- The cause of the one `quiesceDeployment` timeout. It was not reproduced.
- The checks in the implementation record that need a swap, a revert, a restart, or an upstream
  check (runbook 4b to 4d) were not repeated at this head. The e2e swap spec covers one completed
  swap.
- Trivy at the version CI uses. The local run used 0.74.0.
- The `pr-label-check.yml` and `release-drafter.yml` workflows. One needs a pull request, the other
  runs only on main.
