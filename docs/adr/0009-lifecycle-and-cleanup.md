# ADR-0009 — Lifecycle & cleanup: owner-ref GC, no finalizers, explicit build-PVC delete

|            |          |
| ---------- | -------- |
| **Status** | Accepted |
| **Date**   | 2026-08-06 |

## Context

An operator has to clean up the resources it creates when the parent goes away, and sometimes *before* that.
Two mechanisms exist: **owner references** (Kubernetes garbage-collects children when the owner is deleted)
and **finalizers** (the controller runs teardown logic before the owner's deletion completes). Finalizers
are needed when cleanup touches *external* systems the GC can't reach (cloud buckets, DNS, etc.) — but they
add a deletion-blocking code path that must be correct or resources get stuck. This operator's owned
resources (Job, PVC, VolumeSnapshot) are all in-cluster.

## Decision

- **Owner-reference GC, no finalizers.** Every generated resource is stamped with a controller owner
  reference (`controllerutil.SetControllerReference`), so deleting the `OSRMDataset` cascades to its Job,
  PVC, and Snapshot automatically. There is **no finalizer** and no `DeletionTimestamp` handling — nothing
  external needs teardown. (This is also why the `osrmdatasets/finalizers` RBAC grant is unused scaffold —
  see ADR-0006.)
- **Explicit, in-lifecycle deletion: the build PVC, delete-before-`Finished`.** The build PVC is a
  transient scratch volume; once the VolumeSnapshot is `readyToUse` the data is durable and the PVC is
  reclaimed *during* reconcile (`StorageHandler.DeleteBuildPVC`), not left for owner-ref GC. **Ordering is
  deliberate: delete the PVC first, then set `Finished`.** If `Finished` were set first and the delete
  failed, the terminal short-circuit (ADR-0001) would strand a leaked PVC; ordering it before `Finished`
  means a failed delete surfaces as `BuildVolumeCleanupFailed` and is retried. **The same delete runs on
  every terminal failure** (`CompileJobFailed`, `CompileOOMKilled`, `SourceNotFound`, `SnapshotFailed`):
  the partial data is never reused (recovery is delete + recreate, ADR-0003), and a failed target dataset
  is kept as the swap's tombstone until a human acts, so leaving the PVC would hold a region-sized disk
  indefinitely. The compile Job is kept for diagnosis (ADR-0004).
- **Owner refs are set even on the reclaimed PVC**, so if the dataset is deleted mid-build (before the
  explicit delete runs) the PVC is still GC'd.
- **The compile Job's pods are the second in-lifecycle deletion.** Deleting the build PVC only marks
  it: Kubernetes pins a PVC while any pod references it, whatever that pod's phase, so the volume is not
  released until the compile pods are gone. A `Finished` dataset deletes them an hour later. The Job is
  left to its own TTL, so finished builds stay visible and alertable. See the 2026-11-11 amendment.

## Consequences

- Cleanup is mostly free and correct-by-construction (GC) with no deletion-blocking finalizer to get wrong.
- The one explicit deletion exists purely to reclaim standing disk cost early; its ordering relative to the
  terminal condition is load-bearing — preserve it.
- If a future resource needs external teardown (e.g. an object-store artifact), that's when a finalizer
  becomes justified — add it deliberately (and the matching `finalizers` RBAC), superseding the "no
  finalizers" stance here.

## Amendment (2026-11-11): deleting the build PVC is not the same as freeing the disk

The delete-before-`Finished` ordering below is right, and it is not sufficient. Kubernetes holds
`kubernetes.io/pvc-protection` on a PVC while any pod still references it, including a pod that
has already succeeded, so the deleted PVC sat in `Terminating` for as long as the compile Job's
pods lived — the Job's TTL, seven days. Measured on a Kind cluster: still `Terminating` after
seven minutes, gone five seconds after the compile pod was deleted. The disk, sized for a whole
region, was billed for that whole window.

The PVC delete stays where it is. What changed is that a `Finished` dataset now also deletes its
compile Job's pods an hour later, which is what actually lets the PVC finalize — see ADR-0001's
2026-11-11 amendment for why that runs post-terminal and how it stays inside the short-circuit.

So the guarantee this ADR makes is precise, and narrower than it looks: the controller *issues*
the PVC delete before `Finished`, and an hour later it asks the compile pods to go. An hour is
the expected release window, not a promise — a pod stuck `Terminating` on an unreachable node,
or a delete the API server refuses, holds the volume for as long as that lasts. The reclaim
re-checks until it observes no pods left, so it keeps trying rather than giving up, but it
cannot make a wedged pod leave. Anyone finding a build PVC in `Terminating` should look for a
surviving compile pod first.

## Amendment (2026-11-17): two more in-lifecycle deletions

Proposal 0006's optional serving resources — the HorizontalPodAutoscaler and the
PodDisruptionBudget — are deleted by the operator once their `spec.serving` block is gone, which
makes them the fourth and fifth deletions the operator performs itself.

One qualification, because it is easy to read more into this than it says: the serving pass returns
before it reaches either object when there is no servable target and nothing is served. So removing
a block while the deployment has nothing to serve leaves the owned object in place until a later
pass gets that far. The object is harmless meanwhile — it has no pods to act on — and owner-reference
GC still removes it with the deployment.

They follow the superseded-dataset idiom (`internal/dataset/kubernetes.go`), not the build-PVC one:
read the object, verify this deployment controls it, then delete it preconditioned on that object's
UID, treating NotFound and Conflict as success. The precondition is what stops a stale cached read
from deleting a stranger's object that happens to hold the name. The build-PVC delete above is a
plain name delete with no read and no precondition.

The count also corrects this ADR: it records two deletions, but the OSRMDeployment controller
already deletes the OSRMDatasets it owns once a rollout supersedes them, which was never written
down here. That is the third.

Nothing else changes. Owner-reference GC still covers deletion of the OSRMDeployment itself, and
there is still no finalizer.

## Amendment (2026-12-24): the superseded-dataset delete keeps the history

Proposal 0008 adds `spec.history.limit` (default 1) and `status.history`. The third deletion, the
one the OSRMDeployment controller makes once a rollout supersedes a dataset, now skips the
datasets named in the history: the last served ones, at most `limit` of them. A kept dataset keeps
its VolumeSnapshot, so a rollback to it needs no rebuild.

| Dataset | Deleted when |
| --- | --- |
| Unfinished, not the target | Any pass (unchanged; cancels the build) |
| Failed, not the target | Any pass (unchanged) |
| Built, never served, not the target | Once the target is served (unchanged) |
| Served before, in the history | Once a newer swap pushes it past `limit`, or `limit` is lowered |
| Served before, `limit: 0` | Once the target is served (the old rule) |

The delete itself is unchanged: list, check `IsControlledBy`, delete preconditioned on the UID.
Owner-reference GC still removes every kept dataset with the OSRMDeployment, and there is still
no finalizer.

## References

- `controllerutil.SetControllerReference` in every `Build*` func (`internal/*/kubernetes.go`);
  `StorageHandler.DeleteBuildPVC` and the delete-before-`Finished` ordering in
  `internal/controller/osrmdataset_controller.go`.
- Related: [ADR-0001](./0001-status-and-reconcile-conventions.md),
  [ADR-0006](./0006-rbac-least-privilege.md); PRs #6 (build-PVC cleanup), #8 (Finished).
