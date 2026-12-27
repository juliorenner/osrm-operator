# ADR-0002 — Domain-handler package decomposition

|            |          |
| ---------- | -------- |
| **Status** | Accepted |
| **Date**   | 2026-08-05 |

## Context

The `OSRMDataset` reconcile is a pipeline of distinct concerns — provision a build PVC, run a compile Job,
snapshot the result, reclaim the PVC. Putting all of that in one controller file makes it long, hard to test
in isolation, and hard to reuse (e.g. rendering the generated Job for static scanning). We want each concern
independently testable and the controller to read as an orchestration.

## Decision

- **One package per domain concern:** `internal/storage`, `internal/compiler`, `internal/snapshot`.
- **Each package exposes a `Handler`** with a `New(client, scheme)` constructor and a `Reconcile(ctx, ds)`
  entry point that returns a **phase** (e.g. `JobRunning`/`JobSucceeded`/`JobFailed`/`JobSourceNotFound`) or a
  **sentinel error** — never a raw client error the controller has to interpret.
- **A thin, unexported `k8sHandler`** inside each package wraps the `client.Client` + `runtime.Scheme` and
  holds the low-level get/create/delete helpers. Package-level behavior is exported; the client plumbing is not.
- **Pure `Build*` constructors.** Object construction is a pure exported function — `BuildCompileJob(ds,
  scheme)`, `BuildBuildPVC(ds, scheme)`, `BuildSnapshot(ds, scheme)` — and the imperative `create*` method is
  just `Build* + client.Create`. This lets the object be rendered to YAML (for kube-linter, see ADR-0007) and
  asserted in unit tests without a cluster.
- **The controller orchestrates**, calling handlers in order (PVC → Job → Snapshot → cleanup) and mapping each
  phase/error to a condition (ADR-0001). It owns no low-level client calls for these concerns.
- **Accept interfaces where consumed, return concrete types.** Handlers depend on `client.Client`; callers get
  concrete `*Handler`s.
- **Deterministic names via `Get*Name` helpers, derived from the dataset name.** Owned resources are named
  by exported pure helpers so both the builder and any lookup agree: `GetCompileJobName` → `<name>-compile`,
  `GetBuildStorageName` → `<name>-build`, and the VolumeSnapshot takes the **bare dataset name**. Never
  hard-code these strings — call the helper (a controller looking a resource up uses the same function the
  builder does).

## Consequences

- Each concern has focused unit tests (fake client) and a clear seam.
- Adding a pipeline step = a new package with the same shape, wired into the controller — the pattern is
  copy-pasteable.
- `Build*` funcs are part of the internal API surface: keep them pure (no client calls, no I/O) so rendering
  and tests stay cluster-free.
- Slightly more indirection than a monolithic controller, accepted for testability and reuse.

## Amendment (2026-08-18): the OSRMDeployment controller follows the same shape

The decomposition extends unchanged to the second controller:

- **`internal/serving`** owns the serving Deployment + Service concern; **`internal/dataset`** owns
  the OSRMDeployment→OSRMDataset provisioning concern (deterministic hash naming, get-or-create,
  ownership guard). Same shape: `Handler` + unexported `k8sHandler` + pure `Build*`/`Get*Name`.
- **Prereq checks live with the package owning their API group:** StorageClass validation in
  `internal/storage`, snapshot API/VolumeSnapshotClass validation in `internal/snapshot`. Handlers
  return sentinels; each controller maps them to its own condition reasons (ADR-0001 chokepoint).
- **RBAC markers are the authoritative per-controller permission record.** Both controllers run in
  one manager under one ServiceAccount today, so the aggregated `role.yaml` is a deduped union —
  but each controller file's markers must list exactly what *that* controller calls, so a future
  ServiceAccount split inherits correct least-privilege grants (ADR-0006).

## Amendment (2026-09-11): a domain package that talks to an external service

`internal/upgrade` (proposal 0005) owns the scheduled upstream check. It follows the `Handler`
shape but has no `k8sHandler` and no `Build*`: it talks to Geofabrik over HTTP, not to the API
server, and returns an outcome the controller records. It has no Kubernetes client: it depends on
the API types, the condition helpers, a clock, `net/http` and the cron library. Two related readers
live elsewhere: `dataset.EffectiveSourceDate` reads `status.upgrade`
and `status.served` to name the target when the spec has no date, and `upgrade.UpgradeInFlight`
reads the `DatasetUpToDate` reason through the API constants (ADR-0013 §6).

## Amendment (2026-11-25): `internal/serving` owns four objects, not two

The 2026-08-18 amendment above says `internal/serving` owns "the serving Deployment + Service
concern". That was true when it was written. Proposal 0006 added two more objects to the same
package — a HorizontalPodAutoscaler and a PodDisruptionBudget, each optional and each existing only
while its `spec.serving` block is set (see ADR-0011's 2026-11-17 amendment).

The shape the August amendment describes is unchanged, which is the point: both new objects are a
`Handler` method plus thin `k8sHandler` reads and writes plus a pure `Build*` func
(`BuildServingAutoscaler`, `BuildServingDisruptionBudget`), and both take their names from
`Get*Name` helpers in the same package. Nothing about the decomposition had to bend to fit them.

## Amendment (2026-11-25): the handler type is named `<Domain>Handler`

The Decision above says each package "exposes a `Handler`" with a `New(client, scheme)` constructor.
The shipped code names the type after its domain, and each constructor takes what that domain needs:

| Package             | Exported type     | Constructor                                          |
| ------------------- | ----------------- | ---------------------------------------------------- |
| `internal/storage`  | `StorageHandler`  | `New(client, scheme)`                                |
| `internal/compiler` | `CompilerHandler` | `New(client, uncached client.Reader, scheme)`        |
| `internal/snapshot` | `SnapshotHandler` | `New(client, uncached client.Reader, scheme, clock)` |
| `internal/serving`  | `ServingHandler`  | `New(client, uncached client.Reader, clock)`         |
| `internal/upgrade`  | `UpgradeHandler`  | `New(resolver, clock)`                               |
| `internal/dataset`  | `DatasetHandler`  | `New(client, scheme)`                                |

The rule is the domain-qualified name. Six packages all exporting `Handler` would make the name
answer nothing when searched, and ADR-0012 §2 asks for names a project-wide search answers. The
constructor keeps the name `New`; its arguments are that package's own dependencies, injected at
construction (ADR-0012 §7), not a fixed pair.

`internal/dataset` was the one outlier, exporting a bare `Handler`; the code PR that carries this
slice renames it, so all six packages now read the same way.

The "copy-pasteable" consequence above has one exception: a derivation two packages both need lives
in one place instead of being copied into each. Two are copied today — the on-disk dataset basename
`<region-leaf>-<sourceDate>` (the compile scripts in `internal/compiler`, `DatasetBasename` in
`internal/serving`, and `path.Base(region)` inside the resolver in `internal/upgrade`) and the dated
Geofabrik extract URL (`internal/compiler`'s download script and `internal/upgrade`'s resolver) —
and a later code PR gives each one owner.

## Amendment (2026-11-25): one file per owned object

This ADR fixes the handler shape and says nothing about file layout. That was enough while a package
owned one object. `internal/serving` owns four, and it is organised two ways at once:

| Objects                 | Layout    | Files                                     |
| ----------------------- | --------- | ----------------------------------------- |
| Deployment, Service     | by layer  | `handler.go`, `kubernetes.go`, `utils.go` |
| HorizontalPodAutoscaler | by object | `autoscaler.go`                           |
| PodDisruptionBudget     | by object | `disruption_budget.go`                    |

The rule for the next object is **one file per owned object**. That file holds the object's handler
method, its `k8sHandler` reads and writes, and its pure `Build*` func, with its tests beside it under
the same basename. Reading or changing one object then means reading one file.

The by-layer files are the older shape, not a second allowed one. A later code PR brings the
Deployment and the Service into the same layout.

## Amendment (2026-11-27): `internal/metrics` is a package that is not a handler

`internal/metrics` holds the operator's metrics. It reads no cluster object, so it has no handler,
no `k8sHandler` and no `Build*` func. The controllers observe at most once per pass: a failed
status patch, a finished dataset's short-circuit and a read that finds nothing observe nothing. See
ADR-0013's amendment of the same date.

## References

- `internal/storage/`, `internal/compiler/`, `internal/snapshot/` (`handler.go`, `kubernetes.go`).
- `internal/serving/`, `internal/dataset/` (the OSRMDeployment controller's domains).
- `hack/render/` consumes the `Build*` funcs (ADR-0007).
- PR #11 (extracted the pure `Build*` funcs); PR #28 (OSRMDeployment decomposition).
