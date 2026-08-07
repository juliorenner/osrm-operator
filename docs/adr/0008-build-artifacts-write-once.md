# ADR-0008 — OSRMDataset build artifacts are write-once; drift is reported, not reconciled

|            |          |
| ---------- | -------- |
| **Status** | Accepted |
| **Date**   | 2026-08-06 |

## Context

Reconcilers must be idempotent (safe to re-run) — that much is universal. The real question is what to do
when a resource the operator owns already *exists* but doesn't match what the operator would create — *drift*.
Two philosophies: **reconcile drift away** (patch/replace, or server-side-apply the desired state every
time), or **treat the resource as write-once** and refuse to silently rewrite it. This decision is about the
**`OSRMDataset` build artifacts** — the compile `Job`, build `PVC`, and `VolumeSnapshot` — which are steps of
an immutable, one-shot build (ADR-0003). Rewriting a half-built Job or a bound PVC underneath a running
compile is more dangerous than surfacing the mismatch.

## Decision

Scope: the **`OSRMDataset`-generated build artifacts**. (This ADR does *not* set policy for other controllers
— see "Scope boundary" below.)

- **Get-then-create-if-absent.** Each step reads the resource first; creates it only if absent; helpers are
  safe to call every reconcile.
- **Write-once — never updated.** The controller issues only `Create` and `Delete` on these owned objects —
  **no `Update` / `Patch` / server-side-apply**. (The one thing patched is the *CR's own status*, ADR-0001.)
- **Drift is reported, not reconciled away.** An existing owned resource that doesn't match requirements
  yields a **sentinel error** (`ErrBuildVolumeInvalid`, `ErrBuildVolumeConflict`) → a `Ready=False` reason +
  `terminalRequeueAfter` poll, not a silent overwrite. Ownership is confirmed with `metav1.IsControlledBy`
  before trusting an existing resource.
- **Recovery is delete + recreate**, consistent with the immutable-build model (ADR-0003) — never an
  in-place mutation.

### Scope boundary

This applies **because these artifacts are immutable one-shot outputs.** It is *not* a global rule: the
future `OSRMDeployment` controller manages long-lived serving resources (Deployment/Service/HPA/PDB) whose
fields (replicas, image, resources) change over their lifetime — those will be **updated in place** (likely
via server-side apply), a separate decision to be made when that controller is built. Don't apply this
write-once policy there.

## Consequences

- Idempotent and restart-safe: re-running never double-creates or clobbers in-flight build work.
- A mismatch is loud (a terminal-ish condition an operator can see) rather than an invisible fight between the
  controller and whoever changed the resource — it does require human/GC intervention to clear, which is
  intended for a one-shot build.
- Don't add an `Update`/SSA to auto-heal drift on these artifacts without superseding this ADR — it's a
  deliberate choice, not an omission.

## References

- `internal/storage/handler.go` (`ErrBuildVolumeInvalid`/`ErrBuildVolumeConflict`, `IsControlledBy` check);
  `internal/{compiler,snapshot}/kubernetes.go` (create-only).
- Related: [ADR-0001](./0001-status-and-reconcile-conventions.md),
  [ADR-0003](./0003-immutable-one-shot-dataset.md), [ADR-0009](./0009-lifecycle-and-cleanup.md).
