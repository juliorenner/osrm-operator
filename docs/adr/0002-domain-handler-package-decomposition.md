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

## References

- `internal/storage/`, `internal/compiler/`, `internal/snapshot/` (`handler.go`, `kubernetes.go`).
- `hack/render/` consumes the `Build*` funcs (ADR-0007).
- PR #11 (extracted the pure `Build*` funcs).
