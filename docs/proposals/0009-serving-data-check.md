# Proposal 0009 — Serving data check

|                          |                                                                                              |
| ------------------------ | -------------------------------------------------------------------------------------------- |
| **Status**               | Adopted                                                                                      |
| **Authors**              | @juliorenner                                                                                 |
| **Created**              | 2026-12-23                                                                                   |
| **Supersedes (in part)** | [Proposal 0001](./0001-osrm-operator.md) — the "Data validation depth" future-work note, for the startup gate only; [Proposal 0003](./0003-osrmdeployment-api.md) — the startup-probe part of its reserved "probes" serving knob |
| **Tracking issue**       | none                                                                                         |

> This is the design of record for the data check a new serving pod must pass before it starts.
> Proposal 0001 asked for "sample routes" that gate promotion, and proposal 0003 listed
> "post-deploy smoke checks in the swap gate" as deferred but wanted. This delivers the smallest
> useful form: one route request on the startup probe, on by default. Every claim about
> `osrm-routed` below was checked against a real server; see the
> [Verification record](#verification-record).

## Summary

- The startup probe of a serving pod asks for **a real route between two known points** of the
  dataset's region, instead of `/nearest/v1/healthz/0,0`.
- A pod whose data cannot answer never starts. The rollout stalls, and the existing swap revert
  (`SwapFailed`) puts the served dataset back. **No new rollback code.**
- **No configuration needed.** The operator ships the points for every Geofabrik continent and
  country, and most sub-regions, in a file built into the binary.
- A CR can **send its own request** (`mode: custom`) or **turn the check off** (`mode: off`).
- Order: the CR's request, then the built-in file, then today's health request.
- Liveness and readiness keep the health request. The operator sends no request itself.
- **No new condition, reason, or event.**

## Table of contents

- [Motivation](#motivation)
- [Goals and non-goals](#goals-and-non-goals)
- [API](#api)
- [Rules](#rules)
- [The built-in points](#the-built-in-points)
- [Status and reporting](#status-and-reporting)
- [The reconcile pass](#the-reconcile-pass)
- [Contract](#contract)
- [Compatibility and rollout](#compatibility-and-rollout)
- [Alternatives considered](#alternatives-considered)
- [Impact on earlier proposals and the ADRs](#impact-on-earlier-proposals-and-the-adrs)
- [Open questions and future work](#open-questions-and-future-work)
- [Verification record](#verification-record)

## Motivation

Today a serving pod counts as started when `/nearest/v1/healthz/0,0` answers. That proves the server
loaded *a* dataset. It does not prove the dataset is the right one, or that it has roads:

- `nearest` with no radius snaps to the closest road **however far away it is**. A Monaco dataset
  answers the health request with a road 4,901 km from the point `0,0`, and code `Ok`.
- So a dataset of the wrong region, or an almost empty one, passes the probe, the rollout completes,
  and the swap serves it.

A route request with a snap radius fails in exactly these cases, with HTTP 400.

## Goals and non-goals

**Goals**

- A new serving pod proves, before it starts, that its data has roads at two known points of its
  region and a route between them.
- On by default, with nothing to configure, for every Geofabrik continent and country.
- A failure reuses the existing stall and revert path.

**Non-goals**

- **More than one request.** A Kubernetes HTTP probe sends one path. One route request is the check.
- **A table check, or route quality checks** (expected distance, duration). They need a second
  request or the operator sending requests itself.
- **The operator sending requests.** No new client, no new network path from the manager to the pods.
- **The ingress.** The check runs on the pod's own port. Whether the user's ingress reaches the
  Service is outside the operator ([ADR-0010](../adr/0010-exposure-stops-at-the-service.md)).
- **Liveness and readiness.** They keep the cheap health request: they run every 10 seconds for the
  life of the pod, and the data cannot change under a running pod.
- **The startup window.** The probe period, failure threshold, and progress deadline are untouched.

## API

```yaml
apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDeployment
metadata:
  name: monaco-car
spec:
  dataset:
    region: europe/monaco
    profile: car
    backendVersion: v6.0.0
  serving:
    # Omit dataCheck for the default: mode auto.
    dataCheck:
      mode: custom        # auto (default) | custom | off
      path: /route/v1/driving/7.4197,43.7307;7.4283,43.742?radiuses=2000;2000
```

| Field | Rule | Rejected | Accepted |
| --- | --- | --- | --- |
| `dataCheck.mode` | One of `auto`, `custom`, `off`. Default `auto`. | `Auto`, `none` | `auto`, `off` |
| `dataCheck.path` | Required when `mode` is `custom`, not allowed otherwise. | `mode: custom` with no path; `mode: off` with a path | `mode: custom` with a path |
| `dataCheck.path` | An OSRM `route`, `nearest`, `table`, `match` or `trip` request with plain numeric coordinates. At most 1024 characters. | `http://host/route/...`, `//host/route/...`, `/metrics`, a `#` fragment, a space, `polyline(...)` | `/route/v1/driving/7.4,43.7;7.5,43.8?radiuses=1000;1000` |

The pattern is `^/(route|nearest|table|match|trip)/v1/[a-z0-9_-]+/[-0-9.,;]+(\?[A-Za-z0-9_.,;=&-]*)?$`.
It starts with one `/` and has no scheme, host, fragment or space, so the kubelet can only send it to
the pod's own port.

## Rules

1. Only the startup probe changes. Liveness and readiness keep `/nearest/v1/healthz/0,0`.
2. The startup path is, in order: `path` when `mode` is `custom`; the health request when `mode` is
   `off`; the built-in route for the region when `mode` is `auto` (or `dataCheck` is unset); the
   health request when the region is not in the built-in file.
3. The region is the **dataset's** `spec.region`, like the image and the algorithm: the probe asks
   about the data the pod loads.
4. A region not in the file gets no data check. It never gets its parent's points: a parent's city
   can lie outside the child's extract.
5. `dataCheck` is serving config, like `loadMode`: an edit rolls the serving Deployment in place. It
   never builds or swaps a dataset.
6. The built-in route request is
   `/route/v1/driving/<lon>,<lat>;<lon>,<lat>?overview=false&radiuses=2000;2000`.

## The built-in points

- **Where:** `internal/serving/data_check_points.json`, embedded in the binary with `go:embed`.
  Keyed by the Geofabrik path `spec.dataset.region` holds (`europe`, `europe/monaco`,
  `north-america/us/california`). One line per region.
- **Generator:** `hack/datacheck`. Never edit the file by hand.
- **Sources:** the Geofabrik region index (`index-v1.json`) for the regions and their outlines, and
  Natural Earth populated places (public domain) for the cities.
- **A child is never given its parent's pair.** Every point is tested against the child's own
  outline. When the child holds the parent's largest city (Berlin in `europe/germany/brandenburg`,
  New York in `north-america/us/new-york`), the two get the same pair, proven inside both; 33
  entries share their parent's pair this way.
- **How a pair is picked:** the most populous city whose point lies inside the region's outline (or,
  for a border city, the first point 1 km from it that does). The second point is 2 km away. Both
  points are in the same city, so island countries work.
- **How a pair is proven:** the generator sends the exact probe request (rule 6) to a live OSRM car
  router (the public demo server, at most one request per second). A pair enters the file only when
  the answer is `Ok`, the route is 0.5 to 15 km long, and both snapped points lie inside the outline.
  A region with no proven pair is left out.
- **Snap radius 2 km:** generous enough that ordinary map edits never fail the check; far smaller
  than the gap between any two regions.
- **Profile:** the URL says `driving`, but `osrm-routed` ignores that segment and routes with the
  profile the data was built with. The pairs are proven on car data only.

Coverage of the shipped file:

| Level | In the Geofabrik index | Covered | Left out |
| --- | --- | --- | --- |
| Path depth 1: continents, and `russia` | 9 | 8 | 1 |
| Path depth 2: countries, and groups such as `europe/alps` | 213 | 206 | 7 |
| Path depth 3: states, provinces, `europe/united-kingdom/england` | 258 | 250 | 8 |
| Path depth 4: smaller sub-regions | 74 | 57 | 17 |
| **All** | **554** | **521** | **33** |

The regions left out, and why, are in the [Verification record](#verification-record).

## Status and reporting

No new condition, reason, or event. A pod that fails the check shows the kubelet's own `Unhealthy`
event (`Startup probe failed: HTTP probe failed with statuscode: 400`). What follows is today's
behavior:

| Situation | What happens |
| --- | --- |
| A swap's new pods fail the check | The rollout stalls. At the progress deadline the operator reverts to the served dataset: `DatasetUpToDate=False`, reason `SwapFailed`, warning `SwapReverted`. Old pods serve throughout (`maxUnavailable: 0`). |
| The first deploy's pods fail the check | Nothing is served yet, so nothing is reverted. `Ready=False`, with the Deployment's progress reason relayed. |
| A serving-config roll fails the check | Not a swap, so not reverted. Old pods keep serving. The Deployment reports `ProgressDeadlineExceeded`. |

## The reconcile pass

No new step. The path is part of the pod template the serving apply already builds
([ADR-0011](../adr/0011-serving-resources-server-side-apply.md)).

```mermaid
flowchart TD
    A[startup probe path] --> B{dataCheck.mode}
    B -- custom --> C[dataCheck.path]
    B -- off --> H[/nearest/v1/healthz/0,0/]
    B -- auto or unset --> D{dataset region in the built-in file?}
    D -- yes --> R[built-in route request]
    D -- no --> H
```

## Contract

New invariants, numbered after the earlier proposals' ones:

- **I-DC1.** The operator never asserts a startup path it was not given or did not prove: a custom
  path, a generated proven pair, or the health request.
- **I-DC2.** Liveness and readiness always use the health request.
- **I-DC3.** A `dataCheck` edit never mints a dataset.

| Situation | Apply | Ready | DatasetUpToDate | Startup path | Test |
| --- | --- | --- | --- | --- | --- |
| Served, `dataCheck` unset, region in the file | served dataset | True | True (`UpToDate`) | built-in route | `TestDeployDataCheckEditRollsInPlace` |
| Served, `mode: off` | served dataset | True | True (`UpToDate`) | health request | `TestDeployDataCheckEditRollsInPlace` |
| `mode: custom` | — | — | — | `path` | `TestBuildServingDeploymentStartupProbeChecksData` |
| Region not in the file | — | — | — | health request | `TestStartupProbePath` |
| Child region not in the file, parent is | — | — | — | health request | `TestStartupProbePath` |
| Region from the dataset, not the deployment | — | — | — | the dataset region's route | `TestBuildServingDeploymentStartupProbeFollowsDatasetRegion` |
| Swap stalls because the new pods fail the check | served dataset (revert) | True | False (`SwapFailed`) | unchanged | `TestDeploySwapStallRevertsToServedDataset` (existing) |
| Invalid `dataCheck` | rejected at admission | — | — | — | `osrmdeployment_api_test.go` |

## Compatibility and rollout

- **Upgrading the operator rolls existing pods.** For a deployment whose region is in the file, the
  startup path changes, which changes the pod template. The next pass rolls every serving pod once,
  with `maxUnavailable: 0`. No dataset is rebuilt.
- **To avoid the roll,** set `spec.serving.dataCheck.mode: off` on each deployment *before* the new
  manager starts: apply the new CRD first, patch the CRs, then upgrade the manager. With `off` the
  template stays exactly as before. Turn the check on later, at a time of your choosing. Not built
  into the operator; this is a documented procedure.
- **If that roll fails the check** (a pair that does not fit the served data), it stalls. It is not a
  swap, so it is not reverted; the old pods keep serving. Set `mode: off` or `mode: custom` to
  recover.
- **The probe cannot tell "still loading" from "loaded but wrong".** `osrm-routed` does not listen
  until its data is loaded, so both look like a failed request. A bad dataset fails only when the
  startup window runs out. The old pods serve meanwhile.
- **The ingress is not covered.** The check runs on the pod's own port.
- **Older CRs** have no `dataCheck` and read as `auto`.

## Alternatives considered

| Alternative | Why not |
| --- | --- |
| A bool `disabled` plus a `path` | Kubernetes API conventions prefer an enum to a bool. A bool beside a path leaves "disabled, with a path" to explain. The enum makes it an admission error. |
| A full `startupProbe` override (`corev1.Probe`) | Opens other ports, `exec`, and the timing fields, which another change owns. The user needs one thing: the path. |
| The operator sends the check requests (a Job or the manager) | A new network path and client, and a second source of truth for "started". The owner chose the probe. |
| A table request, or two requests | One probe, one path. A route already proves roads at both points and a path between them. |
| Points picked from the dataset at build time | Proves nothing: the points would come from the same data under test. |
| Reuse a parent region's points for a child | The parent's city may lie outside the child's extract and would block every swap. |
| Points between two cities | Breaks on island countries, and a long route is more likely to cross an extract edge. |

## Impact on earlier proposals and the ADRs

- **Proposal 0001:** delivers the startup part of "Data validation depth". Post-rollout checks stay
  future work.
- **Proposal 0003:** delivers the startup-probe part of the reserved "probes" knob, and the first
  form of "post-deploy smoke checks in the swap gate".
- **Proposal 0006:** its "Probes" non-goal stays for the probe timing.
- **ADR-0002:** the points live in `internal/serving`, the package that builds the pod spec, in a
  file of their own (`data_check.go`). No new package.
- **ADR-0005:** unchanged. The probe is an HTTP GET; nothing new runs in the pod.
- **ADR-0010:** unchanged. The check stops at the pod.
- **ADR-0011:** the startup path is part of the applied template, under the same field manager.
- **ADR-0013:** no new step, condition, or reason.

## Open questions and future work

- **Refreshing the file.** Geofabrik adds regions and roads change. Re-run `hack/datacheck` now and
  then; a region added upstream has no check until then.
- **Bicycle and foot.** The pairs are proven on car data. A city pair with roads for cars almost
  always has paths for bikes and walkers, but that is not proven per region.
- **Extract edges.** A pair is proven on the planet. Both points and their snapped roads lie inside
  the region's outline, but the route itself is not proven inside the extract.
- **An opt-out of the upgrade roll** built into the operator (for example, keep the old path until
  the next swap). Not built; the manual procedure above is enough for now.

## Verification record

Checked on 2026-12-23 against `ghcr.io/project-osrm/osrm-backend:v6.0.0`, in Docker, with Monaco
and Luxembourg extracts from Geofabrik and a hand-made two-island extract.

| Claim | How | Result |
| --- | --- | --- |
| A point with no road within `radiuses` fails | `route` from `7.50,43.60` (sea) and from `2.35,48.85` (Paris) on Monaco data, `radiuses=1000;1000` and `2000;2000` | HTTP 400, `{"message":"Could not find a matching segment for coordinate 0","code":"NoSegment"}` |
| No radius means no check | The same Paris request with no `radiuses` | HTTP 200, `code: Ok`, a route of distance 0 |
| Points with no route between them fail | Two separate residential ways 2 km apart, car profile, one point on each | HTTP 400, `{"message":"Impossible route between points","code":"NoRoute"}`, with or without `radiuses` |
| The health request proves nothing about the region | `/nearest/v1/healthz/0,0` on Monaco data | HTTP 200, `code: Ok`, nearest road 4,901,621 m away |
| The profile segment is ignored | `route` with `driving`, `foot`, `cycling`, and `xyz` on car, foot, and bicycle Monaco data | Every one HTTP 200 with the same body per dataset: car 1,812 m, foot 2,101 m, bicycle 3,240 m |
| The request is cheap | 200 sequential route requests on Monaco | 2 s in total; 0.4 to 3 ms each in the server log |
| What it answers while loading | Luxembourg data, container held to 0.03 CPU so loading took about 2 s, request every 0.1 s | No HTTP answer at all (connection reset by Docker's port proxy; a refused connection in a pod) until `Listening on: 0.0.0.0:5000`, then HTTP 200 |
| The built-in pairs route | `hack/datacheck` against `router.project-osrm.org`, car | 507 distinct requests, one per 1.1 s, generic User-Agent: 479 `Ok`, 28 `NoSegment` (another candidate was tried). 521 regions kept, 33 left out |
| Monaco's built-in pair routes on a real extract | The pair from the file on the Monaco extract, car, foot, bicycle | HTTP 200 `Ok` on car (1,305 m), foot (1,604 m) and bicycle (1,404 m). The Luxembourg pair on Luxembourg data: HTTP 200, 3,967 m. The Monaco pair on Luxembourg data: HTTP 400 `NoSegment` |

On a Kind cluster (Kubernetes 1.37 kubelet), `europe/monaco`, car, `v6.0.0`:

| Claim | Result |
| --- | --- |
| Default check reaches Ready | Startup path is the built-in route; the kubelet's probe got HTTP 200 in 1.7 ms; `READY=True`, no `Unhealthy` event. A swap to a newer `sourceDate` completed the same way. |
| A request the data cannot answer never starts | A custom Paris route: the new pod stayed `0/1` with `Startup probe failed: HTTP probe failed with statuscode: 400`, 25 times in 50 s; the old pod kept serving and the CR stayed `Ready=True`. The full window was not waited out. |
| `off` brings back the health request | Startup path `/nearest/v1/healthz/0,0`; the stuck pod was replaced and no dataset was built. |
| Admission | A custom mode with no path, `off` with a path, an `http://` path and `/metrics` were each rejected by the API server. |
| `make test-e2e` | 9 of 9 specs passed; its Monaco deployment ran with the default check. |

Regions left out of the file:

| Region | Why |
| --- | --- |
| `antarctica` | No candidate pair routes for cars (17 tried). |
| `australia-oceania/tokelau` | No candidate pair routes for cars (8 tried). |
| `europe/united-kingdom/england/durham` | No candidate pair passed (3 tried). |
| `africa/saint-helena-ascension-and-tristan-da-cunha`, `australia-oceania/ile-de-clipperton`, `australia-oceania/nauru`, `australia-oceania/pitcairn-islands`, `australia-oceania/wallis-et-futuna`, `europe/guernsey-jersey` | No Natural Earth city in or next to the outline. |
| `australia-oceania/australia/` `ashmore-cartier`, `christmas-island`, `cocos-islands`, `coral-sea-islands`, `heard-mcdonald`, `norfolk-island` | No Natural Earth city in or next to the outline. |
| `europe/czech-republic/karlovarsky`, `europe/netherlands/flevoland` | No Natural Earth city in or next to the outline. |
| `europe/united-kingdom/england/` `buckinghamshire`, `derbyshire`, `east-sussex`, `gloucestershire`, `herefordshire`, `hertfordshire`, `isle-of-wight`, `lincolnshire`, `northamptonshire`, `northumberland`, `rutland`, `shropshire`, `surrey`, `warwickshire`, `wiltshire`, `worcestershire` | No Natural Earth city in or next to the outline. |

These regions keep today's health request. A richer city list could cover most of them.
