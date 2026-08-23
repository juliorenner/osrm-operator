---
title: Server-Side Apply for Serving Resources - Plan
type: refactor
date: 2026-08-23
artifact_contract: ce-unified-plan/v1
artifact_readiness: implementation-ready
product_contract_source: ce-plan-bootstrap
execution: code
---

# Server-Side Apply for Serving Resources - Plan

## Goal Capsule

- **Objective:** Collapse the OSRMDeployment serving-resource write paths into a single apply-only server-side-apply (SSA) flow built on client-go apply configurations, and record the convention as ADR-0011.
- **Authority:** This plan's Product Contract governs behavior; ADRs 0001, 0005, 0006, 0008, 0009, 0010 remain binding and are not superseded. Repo conventions in `AGENTS.md`/`CLAUDE.md` override plan details where they conflict.
- **Stop conditions:** Stop and surface if the apply-configuration rewrite cannot express something the typed builders assert today (security contexts, ephemeral volume, probes), or if `make kube-linter` rejects the re-rendered manifests.
- **Tail ownership:** Executor runs the Verification Contract and leaves the working tree clean; shipping is via PR per repo convention (never commit on main).

---

## Product Contract

### Summary

Move the operator's serving-resource writes to server-side apply as the single write path: one apply-only flow for the serving Deployment and Service under one frozen field manager, payloads built on client-go apply-configuration types, plus ADR-0011 recording SSA (including the apply-configuration payload style) as the convention for long-lived reconciled resources. Build artifacts and status patching are untouched.

### Problem Frame

The serving Deployment is written through two code paths with two field-manager identities: `createDeployment` uses plain `Create` under the client's default manager, while `updateDeployment` uses SSA under `osrm-operator-serving`. Split ownership means fields claimed at create time are never owned by the apply path, so removing a field from the builder does not remove it from live objects — observed concretely as a stale `tmp` volume surviving every reconcile on a dev cluster. The Service is create-only and never reconciled at all, so Service drift is never corrected. The SSA payload is also built by converting a fully-populated typed struct to unstructured and hand-stripping zero-valued fields (`status`, `creationTimestamp`), a manual invariant every future change must remember. Community direction (Kubernetes SSA docs, controller-runtime, Flux, Argo CD) is SSA with a stable field manager for controller-reconciled resources.

### Requirements

**Convention and documentation**

- R1. ADR-0011 records the serving-resource write convention: apply-only SSA writes, single frozen field manager, `ForceOwnership`, apply-configuration payloads, scope limited to serving resources — filling the slot ADR-0008's scope boundary reserved ("serving resources … will be updated in place (likely via server-side apply)"). It cross-references ADR-0008 and ADR-0009, and is indexed in `docs/adr/README.md` and the `AGENTS.md` ADR list.

**Write-path behavior**

- R2. The serving Deployment is reconciled through one apply path: absent → created, unchanged → no-op with no generation bump, changed → only operator-asserted fields patched. The separate create path is removed.
- R3. The serving Service is reconciled through the same apply path, gaining drift correction: manual edits to operator-asserted Service fields are reverted on the next reconcile.
- R4. Every serving-resource field write runs under the field manager `osrm-operator-serving`; no writes remain under the client's default manager.
- R5. Ownership-conflict detection is preserved: a pre-existing same-named Deployment or Service not controlled by the OSRMDeployment still produces the terminal conflict errors (`ErrDeploymentConflict`/`ErrServiceConflict`) — never silent adoption via `ForceOwnership`.
- R6. Serving phase derivation reads the apply response (spec replicas, generation, status fields) without an extra GET, as today.

**Least privilege and scanning**

- R7. RBAC grants exactly the verbs the new write path uses: `patch` added for `services`; no unused verbs introduced (ADR-0006).
- R8. `hack/render` still emits the generated Deployment/Service manifests for static scanning, and `make kube-linter` / `make trivy-scan` pass on the re-rendered output.

### Key Decisions

- **SSA is scoped to serving resources only.** Build artifacts (Job/PVC/VolumeSnapshot) stay get-then-create per ADR-0008's write-once rule; apply semantics imply reconcile-toward-spec, which build artifacts deliberately reject. (session-settled: user-approved — chosen over applying everywhere: applying build artifacts would contradict ADR-0008.) Governs R1, R2, R3.
- **No migration code for legacy objects.** The project is in development phase; objects created by the old create path are handled by `ForceOwnership` taking over their fields on first apply, and dev clusters can delete the serving Deployment once. (session-settled: user-directed — chosen over an ownership-transfer migration: no customers exist to migrate.) Governs R2, R4.

### Scope Boundaries

- Build artifacts (dataset Job, build PVC, VolumeSnapshot) keep get-then-create with drift reported as terminal error (ADR-0008). Not touched.
- Status patching keeps the ADR-0001 deferred `MergeFrom` merge-patch convention. Not migrated to SSA.
- No Ingress/Gateway/DNS surface (ADR-0010). Unchanged.
- The four non-serving renders in `hack/render` (job/pvc/snapshot) stay on typed builders.

#### Deferred to Follow-Up Work

- None identified.

---

## Planning Contract

### Key Technical Decisions

- KTD1. **Apply-only single write path under one frozen field manager.** Drop `createDeployment`/`updateDeployment`/`createService` in favor of one apply per resource; SSA creates the object when absent. The field-manager string `osrm-operator-serving` (`internal/serving/utils.go`) is treated as frozen API — renaming it recreates the split-ownership bug. (session-settled: user-approved — chosen over keeping the Create+Update split: split manager identities caused the stale-`tmp`-volume ownership bug and duplicate code paths.)
- KTD2. **Payloads built on client-go apply configurations** (`k8s.io/client-go/applyconfigurations/...`). All fields are optional by construction, so unasserted fields cannot appear in the payload; the manual `TypeMeta` stamp and the three `RemoveNestedField` calls disappear (constructors set apiVersion/kind). Verified supported end-to-end at the pinned versions: client-go v0.36.1 apply configurations implement `runtime.ApplyConfiguration`; controller-runtime v0.24.1 `client.Apply` accepts them, the fake client backs them with a field-managed tracker, and `interceptor.Funcs.Apply` exists for error-path tests. (session-settled: user-approved — chosen over keeping typed-struct → unstructured conversion + `RemoveNestedField` hygiene: the type system makes accidental field assertion unrepresentable instead of manually guarded.)
- KTD3. **The pre-apply Get and ownership check stay.** "Apply-only" means apply-only *writes*; the read remains as the conflict guard. `ForceOwnership` would silently steal a foreign same-named object, so `metav1.IsControlledBy` gating must run before every apply to preserve R5's terminal conflict semantics and the existing controller mappings.
- KTD4. **`servePhase` stays typed; the k8sHandler converts once.** `client.Apply` round-trips the server's resulting object (including status) back into the apply configuration on both real and fake clients. The handler converts that response to `*appsv1.Deployment` at a single chokepoint so phase derivation, fixtures, and most tests keep their current typed shape.
- KTD5. **Builders drop the `*runtime.Scheme` parameter.** Owner references are asserted directly from `v1alpha1.GroupVersion` constants via the metav1 apply-configuration `OwnerReference`, replacing `controllerutil.SetControllerReference` (which requires a `client.Object` and a scheme lookup that a compile-time constant makes unnecessary; its already-owned validation is covered by KTD3's conflict guard). A single shared helper builds the owner reference for both builders, so the flag-stamping `SetControllerReference` used to own lives in one tested place. The owner reference must keep `controller: true` and `blockOwnerDeletion: true` — GC (ADR-0009) and the `Owns()` watches depend on it. `serving.New` likely loses its scheme parameter too (callers: `cmd/main.go`, controller tests).

### High-Level Technical Design

The reconcile write path after the refactor, identical for Deployment and Service:

```mermaid
flowchart TB
  A[Get existing object] --> B{Found?}
  B -->|yes| C{Controlled by this OSRMDeployment?}
  C -->|no| D[Return conflict sentinel - terminal per ADR-0001]
  B -->|no| E[Build apply configuration - desired fields only]
  C -->|yes| E
  E --> F[client.Apply with FieldOwner osrm-operator-serving + ForceOwnership]
  F --> G[Server merges owned fields / creates if absent]
  G --> H[Convert apply response to typed object]
  H --> I[Derive ServePhase from spec + status]
```

Directional guidance, not implementation specification: the guard-then-apply sequence and the single conversion chokepoint are the load-bearing shape; helper naming and exact decomposition are the implementer's call.

### Sources & Research

- Existing SSA half-implementation and its rationale comments: `internal/serving/kubernetes.go` (`updateDeployment`, the generation-hot-loop comment worth carrying into ADR-0011).
- Field manager constant: `internal/serving/utils.go`; handler flow and conflict sentinels: `internal/serving/handler.go`; controller mapping of conflict errors: `internal/controller/osrmdeployment_controller.go`.
- ADR-0008's scope-boundary paragraph reserving this decision: `docs/adr/0008-build-artifacts-write-once.md`.
- External grounding for the convention (for ADR-0011's references): Kubernetes SSA docs ("Using Server-Side Apply in a controller" — force conflicts, assert only managed fields), controller-runtime issue #347, kubebuilder issue #3692, Flux server-side reconciliation RFC (fluxcd/kustomize-controller#426).
- Version verification: controller-runtime v0.24.1 fake client supports `Apply` with field management and `interceptor.Funcs.Apply`; client-go v0.36.1 apply-configuration constructors set apiVersion/kind.

---

## Implementation Units

### U1. ADR-0011 — serving resources reconcile via server-side apply

- **Goal:** Record the SSA convention as an accepted ADR and index it.
- **Requirements:** R1.
- **Dependencies:** None.
- **Files:** `docs/adr/0011-serving-resources-server-side-apply.md` (new), `docs/adr/README.md`, `AGENTS.md`.
- **Approach:** Follow `docs/adr/template.md` (Status/Date table, Context, Decision, Consequences, References). Content to carry:
  1. Context: the split write path and its concrete failure (default-manager create vs. `osrm-operator-serving` apply; stale fields never pruned), the create-only Service, the manual unstructured-stripping invariant, and the generation-hot-loop rationale preserved from the `updateDeployment` comment.
  2. Decision: apply-only writes for serving resources; single frozen field manager `osrm-operator-serving`; `ForceOwnership` per upstream controller guidance; payloads via client-go apply configurations; pre-apply ownership guard retained; scope limited to serving resources — fills ADR-0008's reserved slot, does not supersede it.
  3. Consequences: `patch` verb for Services (ADR-0006 compliance); field-manager string is frozen API; legacy objects converge via forced ownership takeover, no migration; Service gains drift correction.
- **Patterns to follow:** ADR-0008's structure and its cross-reference style; `AGENTS.md` one-bullet-per-ADR format.
- **Test scenarios:** Test expectation: none — documentation; `docs/adr/README.md` row and `AGENTS.md` bullet verified by review.
- **Verification:** ADR renders correctly; index row and AGENTS.md bullet present; no contradiction with ADRs 0001/0008/0009.

### U2. Rewrite serving builders on apply-configuration types

- **Goal:** `BuildServingDeployment`/`BuildServingService` return apply-configuration types that contain exactly the asserted fields.
- **Requirements:** R2, R3 (payload shape), KTD2, KTD5.
- **Dependencies:** None (can land with U3 in one PR; U3 consumes the new signatures).
- **Files:** `internal/serving/kubernetes.go`, `internal/serving/kubernetes_test.go`.
- **Approach:**
  1. Rebuild both builders on `appsv1` / `corev1` / `metav1` apply-configuration packages; constructors provide apiVersion/kind.
  2. Replace `controllerutil.SetControllerReference` with an owner-reference apply configuration built from `v1alpha1.GroupVersion` via a single shared helper used by both builders, keeping `controller: true` and `blockOwnerDeletion: true` (KTD5).
  3. Port the helper builders (`probe`, `podSecurityContext`, `containerSecurityContext`) to apply-configuration equivalents, preserving every asserted value (ADR-0005 fields especially).
  4. Preserve the existing behavior-explaining comments (rolling-update surge rationale, probe windows, security rationale) — they are load-bearing documentation.
- **Patterns to follow:** Current builder structure and comment density in `internal/serving/kubernetes.go`.
- **Test scenarios** (rework of `internal/serving/kubernetes_test.go` to pointer-field navigation or a convert-then-assert helper):
  - Deployment payload asserts: name/namespace/labels, replicas default and explicit, selector matching pod labels, rolling-update maxSurge=1/maxUnavailable=0, image derived from the dataset's built backend version (not the deployment's desired version), command with dataset path, port, probes (startup/liveness/readiness with current thresholds), security contexts (non-root, fsGroup, drop-ALL, read-only root FS), ephemeral volume (storage class, size, snapshot dataSource, accessModes).
  - Service payload asserts: ClusterIP type, selector, port 80 → target 5000, labels, owner reference.
  - Owner reference on both: correct apiVersion/kind/name/uid, controller=true, blockOwnerDeletion=true.
  - Negative-shape assertion: marshaled Deployment payload contains no `status` key and no `creationTimestamp` keys (the invariant KTD2 makes structural — one test documents it).
- **Verification:** `go test ./internal/serving/...` green; payload marshals clean.

### U3. Apply-only handler: collapse create/update, Service gains reconcile

- **Goal:** One guard-then-apply flow per serving resource; all writes under `osrm-operator-serving`.
- **Requirements:** R2, R3, R4, R5, R6; KTD1, KTD3, KTD4.
- **Dependencies:** U2.
- **Files:** `internal/serving/handler.go`, `internal/serving/kubernetes.go`, `internal/serving/handler_test.go`, `cmd/main.go`, `internal/controller/osrmdeployment_controller_unit_test.go`, `internal/controller/osrmdeployment_controller_test.go` (the `serving.New` call sites if the signature changes).
- **Approach:**
  1. Replace `createDeployment`/`updateDeployment` with a single `applyDeployment`; replace `createService` with `applyService`; delete the found?-create:update branching in `Reconcile`.
  2. Keep the pre-apply Get + `metav1.IsControlledBy` guard for both resources; conflict sentinels and their controller mappings stay untouched (KTD3).
  3. Apply with `client.FieldOwner(fieldManager)` + `client.ForceOwnership`; convert the apply response once to `*appsv1.Deployment` for `servePhase` (KTD4).
  4. Drop the scheme parameter from `serving.New` if U2 removed its last use; update `cmd/main.go` and test call sites.
- **Patterns to follow:** Existing handler flow and sentinel-error style (`internal/serving/handler.go`); ADR-0001 terminal-error mapping in the controller.
- **Test scenarios** (mostly reworking `internal/serving/handler_test.go`; controller unit tests should survive unchanged since they assert cluster-state outcomes):
  - Absent Deployment → apply creates it; ServePhase pending; object carries controller owner ref and the field manager's fields.
  - Existing owned Deployment with drifted operator-asserted field → apply converges it in place (adapts `TestReconcileUpdatesOwnedDeploymentInPlace`).
  - Existing Deployment not controlled by the CR → `ErrDeploymentConflict`; same for Service → `ErrServiceConflict`; no write occurs.
  - Rolled-out status on the applied Deployment → ServePhase ready (adapts `TestReconcilePhase`; fixture seeding stays typed via `WithObjects` + `Status().Update`).
  - Apply failure surfaces wrapped error: switch the create-failure interceptor case to `interceptor.Funcs.Apply` (Get interception unchanged).
  - Service drift correction: mutate an operator-asserted Service field (e.g., target port) on the seeded object → reconcile reverts it.
  - No-op reconcile: second apply of unchanged desired state leaves the Deployment's generation unchanged (guards the hot-loop regression; envtest or fake-client generation semantics permitting — if the fake client does not bump generation faithfully, assert via managedFields/spec equality instead).
- **Verification:** `go test ./internal/serving/... ./internal/controller/...` green, including the envtest suite.

### U4. RBAC: patch verb for Services

- **Goal:** The controller's RBAC matches the new write path exactly (ADR-0006).
- **Requirements:** R7.
- **Dependencies:** None (must land with or before U3 to avoid `forbidden` at runtime).
- **Files:** `internal/controller/osrmdeployment_controller.go` (kubebuilder RBAC marker), `config/rbac/role.yaml` (regenerated — never hand-edited).
- **Approach:** Add `patch` to the `""/services` marker; run `make manifests`; confirm no other verb changes (deployments already grant `create;patch`; `create` stays — SSA on a missing object still requires it).
- **Test scenarios:** Test expectation: none — generated manifest change; runtime proof is the Kind verification (no `forbidden` events) per the Verification Contract.
- **Verification:** `make manifests` produces only the expected `role.yaml` diff.

### U5. hack/render on apply-configuration builders

- **Goal:** Static-scan rendering keeps working against the new builder signatures, with less noise.
- **Requirements:** R8.
- **Dependencies:** U2.
- **Files:** `hack/render/main.go`.
- **Approach:** Adapt to the new builder signatures; remove the manual apiVersion/kind stamps (constructors set them) and any now-unneeded scheme setup; keep the four non-serving renders typed and untouched.
- **Test scenarios:** Test expectation: none — build tooling; proven by the kube-linter gate below.
- **Verification:** `make kube-linter` passes on the re-rendered `dist/generated/{deployment,service}.yaml`; spot-check the YAML has no `status:`/`creationTimestamp:` noise and identical semantic content.

---

## Verification Contract

| Gate | Command | Proves |
|---|---|---|
| Generated artifacts fresh | `make manifests generate` | RBAC/CRD regeneration (U4), no stale generated files |
| Style + static analysis | `make fmt vet lint` | Repo lint gate |
| Unit + envtest | `make test` | U2/U3 behavior, envtest reconcile with real SSA semantics |
| Manifest security scans | `make kube-linter trivy-scan` | U5 render output + generated manifests still pass (ADR-0007) |
| Real-cluster behavior | `verify-osrm-locally` runbook (`docs/local-testing.md`), Kind cluster `desktop` via `DEV_KIND_CLUSTER=desktop` | End-to-end serving flow, no RBAC `forbidden` events, no reconcile hot loop (steady `metadata.generation`), single field manager in `managedFields` |

Kind verification specifics worth checking beyond the runbook's happy path: `kubectl get deploy <name> -o yaml --show-managed-fields` shows exactly one operator manager (`osrm-operator-serving`) plus `kube-controller-manager`; editing the Service's port is reverted on the next reconcile; deleting the serving Deployment recreates it via apply.

## Definition of Done

- All five units complete; every R traceable to a landed change.
- Verification Contract gates all green (`make manifests generate fmt vet lint test` + `make kube-linter trivy-scan`), plus the Kind verification performed.
- `createDeployment`, `updateDeployment`, `createService`, and the unstructured conversion/stripping code are removed — no dead code or abandoned-attempt code in the diff.
- `config/manager/kustomization.yaml` carries no `newTag: dev` edit; `dist/` and stray debug binaries uncommitted.
- Ships as a PR from a feature branch (never on main), ADR-0011 included in the same PR as the code it governs.
