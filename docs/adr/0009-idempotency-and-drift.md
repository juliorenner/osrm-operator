# ADR-0009 — Idempotency & drift policy

|            |          |
| ---------- | -------- |
| **Status** | Accepted |
| **Date**   | 2026-08-06 |

## Context

A reconciler is called repeatedly and must be safe to re-run. The open question is what to do when a
resource the operator owns already exists but doesn't match what the operator would create — *drift*. Two
philosophies: **reconcile drift away** (patch/replace the resource, or server-side apply the desired state
every time), or **treat the owned resources as write-once** and refuse to silently rewrite them. For an
`OSRMDataset`, the generated resources (build PVC, compile Job, VolumeSnapshot) are steps of an immutable,
one-shot build (ADR-0003) — rewriting a half-built Job or a bound PVC underneath a running compile is more
dangerous than surfacing the mismatch.

## Decision

- **Get-then-create-if-absent.** Every step reads the resource first; if absent, create it; if present,
  read its state and proceed. Helpers are safe to call on every reconcile.
- **Generated resources are never updated.** The controller issues only `Create` and `Delete` on owned
  objects — there are **no `client.Update` / `Patch` / server-side-apply calls** on the Job, PVC, or
  Snapshot. (Status of the *CR itself* is the one thing patched — see ADR-0001.)
- **Drift is reported, not reconciled away.** If an existing owned resource doesn't match requirements, the
  handler returns a **sentinel error** (`ErrBuildVolumeInvalid`, `ErrBuildVolumeConflict`) → a `Ready=False`
  reason + `terminalRequeueAfter` poll, not a silent overwrite. Ownership is verified with
  `metav1.IsControlledBy` before trusting an existing resource.
- **Recovery is delete + recreate**, consistent with the immutable-build model (ADR-0003) — never an
  in-place mutation of a generated resource.

## Consequences

- Idempotent and restart-safe: re-running never double-creates and never clobbers in-flight work.
- A mismatch is loud (a terminal-ish condition an operator can see) rather than an invisible fight between
  the controller and whoever changed the resource — but it does require human/GC intervention to clear,
  which is intended.
- A future contributor may be tempted to "fix" this by adding an `Update`/SSA to auto-heal drift — **don't**
  without superseding this ADR; it's a deliberate choice, not an omission.
- This suits one-shot build artifacts; a long-lived, continuously-managed resource (e.g. a serving
  Deployment in a future controller) may warrant a different, SSA-based policy — decide that explicitly.

## References

- `internal/storage/handler.go` (`ErrBuildVolumeInvalid`/`ErrBuildVolumeConflict`, `IsControlledBy` check),
  `internal/{compiler,snapshot}/kubernetes.go` (create-only).
- Related: [ADR-0001](./0001-status-and-reconcile-conventions.md),
  [ADR-0003](./0003-immutable-one-shot-dataset.md).
