# ADR-0003 — OSRMDataset is an immutable, one-shot build

|            |          |
| ---------- | -------- |
| **Status** | Accepted |
| **Date**   | 2026-08-05 |

## Context

An `OSRMDataset` represents one compiled build of the map data, identified by its Geofabrik `sourceDate`. The
build pipeline is terminal (ADR-0001): once `Finished`, the reconciler short-circuits. If a user could edit
`region`/`profile`/`sourceDate`/`backendVersion` after the fact, the edit would either be silently ignored
(finished dataset) or produce a dataset whose status no longer matches its spec (mid-build). Neither is safe.

## Decision

- **The whole spec is immutable.** A spec-level CEL rule (`+kubebuilder:validation:XValidation:rule="self ==
  oldSelf"`) on `OSRMDataset.Spec` rejects any spec edit with an admission error. (Transition rules run only on
  update, so create/defaulting is unaffected.)
- **A dataset is one immutable build.** It is created with its full spec and never mutated. The unit of change
  is a *new* dataset, not an edit.
- **Recovery = delete + recreate.** To fix a bad date or change a profile, delete the dataset and create a new
  one. The `OSRMDeployment` controller (future) follows this: it creates a new `OSRMDataset` per `sourceDate`,
  it does not edit existing ones.
- **No self-heal on spec edit.** We deliberately do *not* implement `observedGeneration`-gated re-reconcile on
  spec changes — that would contradict immutability and, for a finished build, imply a full rebuild.

## Consequences

- Spec fields are safe to treat as constants throughout reconcile.
- Callers/operators get a clear admission error instead of a confusing silent no-op.
- The future `OSRMDeployment` reconciler must create-and-swap datasets rather than patch them; garbage
  collection of old datasets is its responsibility (owner refs / GC policy).
- Transient upstream problems (e.g. a `sourceDate` not yet published) are *not* auto-retried into success by
  editing — they surface as a terminal reason (see ADR-0004) and are resolved by creating a dataset for a
  valid date.

## References

- `api/v1alpha1/osrmdataset_types.go` (spec-level `XValidation`).
- PR #9 (spec immutability); proposals [0001](../proposals/0001-osrm-operator.md),
  [0002](../proposals/0002-storage-strategy.md).
