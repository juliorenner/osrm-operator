# ADR-0011 — Serving resources reconcile via server-side apply

|            |            |
| ---------- | ---------- |
| **Status** | Accepted   |
| **Date**   | 2026-08-23 |

## Context

ADR-0008 made the `OSRMDataset` build artifacts write-once and explicitly reserved the opposite policy for
the `OSRMDeployment` serving resources: long-lived Deployment/Service whose fields change over their
lifetime "will be updated in place (likely via server-side apply), a separate decision to be made when that
controller is built." This is that decision.

The first serving implementation split the write path in a way that undermined server-side apply (SSA):

- **Split field ownership.** `createDeployment`/`createService` issued a plain `Create` that never set a
  field manager, so the client's *default* (user-agent-derived) manager claimed the fields — the split was
  an unset default, not a deliberately chosen second name — while `updateDeployment` applied under the
  operator's `osrm-operator-serving` manager. Fields claimed at create time were never owned by the apply path, so **removing a field from the
  builder did not remove it from the live object** — observed concretely as a stale `tmp` volume surviving
  every reconcile on a dev cluster, because the default create-manager still owned it.
- **The Service was create-only.** It was never reconciled after creation, so Service drift was never
  corrected — a change to the builder (or a manual edit on the cluster) simply never converged.
- **A hand-maintained apply payload.** The SSA payload was produced by converting the fully-populated typed
  struct to unstructured and hand-stripping zero-valued fields (`status`, `creationTimestamp`) with
  `RemoveNestedField`. An apply configuration must carry *only* the fields the operator asserts; with a
  typed struct as the source, every future field addition silently re-raises the question "does its zero
  value leak into the payload?" — an open-ended manual invariant.
- **Why SSA at all (the generation hot loop).** SSA asserts only the fields the operator sets, so
  API-server defaulting never produces a spurious diff: a no-op apply leaves the Deployment's generation
  unchanged. A plain `Update` re-sent the whole spec, differed from the defaulted stored object every time,
  bumped the generation on each reconcile, and re-triggered the `Owns` watch in a hot loop.
- **Community direction.** The Kubernetes SSA documentation ("Using Server-Side Apply in a controller")
  recommends that controllers always apply with a stable field manager and force conflicts;
  controller-runtime added first-class apply support (issue #347); Flux and Argo CD standardized their
  reconcilers on SSA.

## Decision

Scope: the **`OSRMDeployment` serving resources** — the serving Deployment and Service. Build artifacts
(Job/PVC/VolumeSnapshot) remain get-then-create per ADR-0008's write-once rule; this ADR fills the scope
boundary ADR-0008 reserved, it does not supersede it.

- **Apply-only writes.** Each serving resource has exactly one guard-then-apply path per reconcile. SSA
  creates the object when it is absent, so the separate `Create` code paths are removed — there is no write
  under any manager other than the operator's.
- **One frozen field manager: `osrm-operator-serving`.** All serving writes use this manager. The string is
  **frozen API**: renaming it recreates the split-ownership bug, with the old manager's fields stranded on
  live objects.
- **`client.ForceOwnership` only over verified-owned objects.** When the pre-apply guard confirmed the
  object is controlled by this `OSRMDeployment`, the apply forces ownership per the upstream guidance for
  controllers — the operator is the authority on the fields it asserts and must not wedge on conflicts
  (forced takeover is also what converges fields stranded under another manager, e.g. a legacy create path
  or a `kubectl` edit). When the guard saw no object, the apply runs *without* force: it still creates the
  object when absent, but a foreign same-named object created between the cached read and the apply fails
  with an apply conflict instead of being silently adopted.
- **Payloads are client-go apply configurations** (`k8s.io/client-go/applyconfigurations/...`). Every field
  is optional by construction, so a field that is not explicitly asserted *cannot* appear in the payload.
  This is chosen over the typed-struct → unstructured → `RemoveNestedField` approach, whose manual
  stripping was an open-ended invariant every future change had to remember.
- **The ownership guard stays.** "Apply-only" means apply-only *writes*: each reconcile still `Get`s the
  object first and verifies `metav1.IsControlledBy` before applying, so a foreign same-named object yields
  a terminal conflict error — never a silent forced adoption. The guard reads the controller's cache, so
  the not-found branch's unforced apply is what closes the remaining stale-read race window.

## Consequences

- **RBAC:** the Service gains the `patch` verb (ADR-0006 — verbs mirror actual calls). `create` stays: SSA
  on a missing object is still a create to the API server.
- **The field-manager string is frozen API** — treat `osrm-operator-serving` like a CRD field name.
- **Legacy objects do not fully converge.** For an object created by the old create path, a forced apply
  takes over *only the fields the new payload asserts*; fields owned solely by the legacy create-path
  manager (e.g. the stale `tmp` volume) **persist** until the object is deleted once and recreated by
  apply. Acceptable now — development phase, no customers — the remediation is one delete of the serving
  Deployment on dev clusters.
- **The Service gains drift correction it never had:** builder changes and manual edits to asserted fields
  now converge every reconcile.
- **Builders no longer need a `*runtime.Scheme`.** Owner references are built from compile-time
  GroupVersion constants via a shared helper instead of `controllerutil.SetControllerReference`;
  `controller: true` and `blockOwnerDeletion: true` remain load-bearing — GC per ADR-0009 and the `Owns()`
  watches depend on the controller ref.

## Amendment (2026-11-17): the optional serving resources, and the one write that is a delete

Proposal 0006 adds two serving resources that exist only while their `spec.serving` block is set:
a HorizontalPodAutoscaler and a PodDisruptionBudget. The scope above says "the Deployment and the
Service". It now covers all four.

Three rules keep this inside the ADR:

- **Each is one guard-then-apply path** under the same frozen field manager. The
  `metav1.IsControlledBy` guard still runs before any forced write.
- **Removing the block is the one serving write that is not an apply.** The operator deletes the
  object it read and verified it controls, preconditioned on that object's UID, and counts both
  NotFound and Conflict as success. It never deletes by name alone: a foreign object that took the
  name between the read and the delete would otherwise be destroyed.
- **A foreign object holding the name is reported, not fought over.** A conflict the step *sees*
  becomes an outcome field, so the pass still finishes and a dataset swap is never blocked; `Ready`
  turns False with the matching reason. One that races in after the cached read is a different
  case: the unforced apply is rejected and the pass fails like any failed write, which is the same
  window the Decision above already accepts for the Deployment and the Service.

Both are watched (`Owns`), because a pinned deployment that is already serving requeues after
nothing — so without a watch a deleted object would never be repaired.

**Known gap, and it is closable.** Ownership is verified on a cached read. If a foreign object takes
the name between that read and the apply, the forced apply claims it. This is open for all four
serving resources today, because the apply payloads do not assert the verified object's UID.

They could. An apply that carries `metadata.uid` is a UID precondition with the same semantics the
delete path already uses: a mismatched uid is rejected with `metadata.uid: field is immutable` and
the object is left untouched, while the live uid applies normally (verified against a 1.36 API
server). The uid has to be omitted on the create path, where there is no object to match. Closing
the window therefore means asserting `live.UID` on the force path only.

## References

- Related: [ADR-0008](./0008-build-artifacts-write-once.md) (reserved this scope boundary),
  [ADR-0009](./0009-lifecycle-and-cleanup.md) (owner-ref GC).
- Kubernetes SSA docs, "Using Server-Side Apply in a controller":
  <https://kubernetes.io/docs/reference/using-api/server-side-apply/>
- controller-runtime apply support: <https://github.com/kubernetes-sigs/controller-runtime/issues/347>
- Flux, "Server-side reconciliation is coming":
  <https://www.cncf.io/blog/2021/10/07/server-side-reconciliation-is-coming/>
- Prior art in Flux's SSA engine (`fluxcd/pkg/ssa`): its apply path forces unconditionally because a
  GitOps engine owns everything Git declares — there is no adoption question. The concerns this ADR's
  conditional force answers are covered there by different mechanisms: `IfNotPresentSelector`
  (create-if-absent, never patch an existing object) for adoption safety, and the managed-fields
  migration helpers (`PatchReplaceFieldsManagers`) that rewrite entries stranded under legacy
  managers — the heavyweight alternative to this ADR's one-time delete + recreate for legacy objects.
- The code that embodies it: `internal/serving/`.
