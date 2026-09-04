---
title: Node Scheduling Propagation - Plan
type: feat
date: 2026-09-03
artifact_contract: ce-unified-plan/v1
artifact_readiness: implementation-ready
product_contract_source: ce-plan-bootstrap
execution: code
---

# Node Scheduling Propagation - Plan

## Goal Capsule

- **Objective:** Let users pin build pods (OSRMDataset compile Jobs) and serving pods (OSRMDeployment Deployment) to node pools via `nodeSelector` + `tolerations` — the minimal node-scheduling sliver of Slice 6/R16 pulled forward.
- **Authority hierarchy:** ADRs 0001–0012 and `docs/proposals/0003-osrmdeployment-api.md` bind; this plan decides within them.
- **Execution profile:** Code; branch off `main` **after PRs #33 (Slice 2) and #34 (ADR-0012) merge** — the serving builder and CEL layout this plan extends changed in #33, and the ADR-0012 readability conventions cited below land in #34. After editing `*_types.go`, run `make manifests generate` first.
- **Stop conditions:** none beyond implementer judgment; surface any conflict with an ADR instead of diverging.
- **Tail ownership:** implementer owns the Verification Contract including the Kind spot check.

---

## Product Contract

### Summary

Add paired `nodeSelector`/`tolerations` fields for build and serving pods: on `OSRMDataset` directly (immutable with the rest of its spec), and on `OSRMDeployment` under `spec.dataset` (build pods — part of dataset identity, edits rebuild-and-swap) and `spec.serving` (serving pods — in-place edits). All empty by default.

### Problem Frame

Neither CRD exposes any scheduling field today (verified: zero `nodeSelector`/`tolerations`/affinity occurrences in `api/` or `internal/`), so compile Jobs and serving pods land on arbitrary nodes. The replaced deploy tool pins both workloads to dedicated **tainted** pools — build and serve to *different* pools — so `nodeSelector` alone cannot reach them; tolerations are required for parity (R16 outcome, delivered operator-natively per R17: configurable fields, empty defaults, no hardcoded pool names).

### Key Decisions

- KD1. **Tolerations ship alongside nodeSelector.** (session-settled: user-directed — chosen over a nodeSelector-only minimum: the replaced tool's pools are tainted (`k8s_handlers/deployment.py`, `job.py` set both), so selector-only could not schedule onto them at all.) Governs R28, R29.
- KD2. **Build and serving scheduling are separate field pairs.** (session-settled: user-approved — chosen over one shared selector: the replaced tool targets different pools for build and serve, and the workloads have different shapes.) Governs R28, R29.
- KD3. **Build scheduling lives under `spec.dataset` and joins the dataset identity.** (session-settled: user-directed — chosen over a separate `spec.build` group: the fields propagate into the dataset, so nesting them there keeps the API clear, and the rebuild an edit triggers is acceptable — desirable, even, since the user can test a scheduling fix immediately through the normal create-and-swap path instead of waiting for an unrelated rebuild or manually deleting a dataset.) Governs R28.

### Requirements

R-IDs continue the OSRMDeployment feature line's series (R1–R27 assigned; R16/R17 govern this scope from the milestone).

- R28. Build-pod scheduling: `OSRMDataset` exposes optional `nodeSelector` and `tolerations` applied to its compile Job's pod spec; `OSRMDeployment` exposes the same pair under `spec.dataset`, copied into each dataset it creates and **part of the dataset identity** — editing the pair is a dataset-definition edit (proposal 0003 class) that mints a new dataset and swaps to it through the normal create-and-swap path. Deployments with empty scheduling keep their current dataset names across the operator upgrade (no rebuild on upgrade).
- R29. Serving-pod scheduling: `OSRMDeployment` exposes optional `nodeSelector` and `tolerations` under `spec.serving`, applied to the serving Deployment's pod template and reconciled in place (serving-config edit class, proposal 0003) — an edit triggers a normal rolling update, never a dataset swap.

### Scope Boundaries

**Out of scope (Slice 6, issue #20 / R16):** affinity/anti-affinity, priorityClassName, resources/limits, HPA, PDB — the replaced tool also sets pod anti-affinity and a priority class on serving; those follow with the rest of the production config surface, as siblings of the fields this plan adds.

---

## Planning Contract

### Key Technical Decisions

- KTD1. **Field placement: flat pairs at each site.** `OSRMDataset.spec` gains flat `nodeSelector`/`tolerations` (its spec is already flat; the whole-spec CEL immutability at `api/v1alpha1/osrmdataset_types.go` covers new fields automatically — no new markers). `OSRMDeployment.spec.dataset` gains the same pair (KD3 — build identity), and `spec.serving` gains the pair as siblings of `replicas` (where R16's future serving knobs land). Both new collections carry `maxItems`/`maxProperties` bounds so the dataset's whole-spec CEL transition rule stays within the API server's cost budget.
- KTD2. **The build pair joins the identity hash — with name stability for empty fields.** `BuildTargetDataset` (`internal/dataset/utils.go`) copies the pair into the minted dataset, and `GetTargetDatasetName` extends its hash input with a **canonical encoding** of the pair: map keys sorted, tolerations in user order, and — load-bearing for upgrades — **empty fields contribute nothing to the hash input**, so every existing deployment's dataset name is byte-identical before and after this change (no fleet-wide re-mint on operator upgrade). A scheduling edit therefore mints a new name and flows through the ordinary Slice 2 create-and-swap: build on the corrected pool, swap when Ready, old dataset GC'd — which is also the recovery path for a mis-scheduled wedged build (fix the field, a fresh dataset builds immediately; the abandoned one is GC'd as an orphan). Reordering semantically-equal tolerations changes the hash and re-mints — accepted as a documented edge, not defended.
- KTD3. **Serving fields ride the existing SSA payload.** `BuildServingDeployment` (`internal/serving/kubernetes.go`) adds the pair to the pod-template apply configuration; the apply-only SSA path (ADR-0011) and full-state-every-apply rule are unchanged. A scheduling edit changes the pod template → new ReplicaSet → rolling update with per-pod snapshot restores — expected and identical to any serving-config change; the Slice 2 GC keep-set and rollout gate are unaffected (they key on snapshot references, not scheduling fields).

### High-Level Technical Design

Field flow (both pairs mean `nodeSelector` + `tolerations`):

```mermaid
flowchart TB
  A[OSRMDeployment.spec.serving pair] -->|BuildServingDeployment| B[Serving Deployment pod template\nin-place SSA, rolling update]
  C[OSRMDeployment.spec.dataset pair] -->|joins identity hash\nedit = rebuild + swap| D[OSRMDataset.spec pair\nimmutable with whole spec]
  C -->|BuildTargetDataset copy| D
  E[standalone OSRMDataset.spec pair] --> D
  D -->|BuildCompileJob| F[Compile Job pod spec]
```

---

## Implementation Units

### U1. API fields and validation

- **Goal:** Both CRDs expose the scheduling pairs with correct mutability.
- **Requirements:** R28, R29 (KD1, KD2, KTD1).
- **Dependencies:** none.
- **Files:** `api/v1alpha1/osrmdataset_types.go`, `api/v1alpha1/osrmdeployment_types.go`, `internal/controller/osrmdeployment_controller_test.go` (envtest validation specs), `docs/proposals/0003-osrmdeployment-api.md` (edit-class table row); regenerated `config/crd/bases/*`, `api/v1alpha1/zz_generated.deepcopy.go` (via `make manifests generate`).
- **Approach:**
  1. `OSRMDatasetSpec`: add optional `NodeSelector map[string]string` and `Tolerations []corev1.Toleration` beside `Storage` — no new immutability CEL (whole-spec rule already applies) but with `maxProperties`/`maxItems` bounds (KTD1, CEL cost budget).
  2. `OSRMDeployment` `DatasetSpec`: add the same bounded pair, doc comment stating it is part of the dataset identity — an edit rebuilds and swaps (KD3).
  3. `ServingSpec`: add the bounded pair beside `Replicas`, doc comment stating in-place semantics.
  4. Update `docs/proposals/0003-osrmdeployment-api.md`'s edit-class table: dataset-definition class now includes the `spec.dataset` scheduling pair.
- **Patterns to follow:** existing optional-field markers and doc-comment style in both types files; `corev1.Toleration` is the standard K8s type (no custom type).
- **Test scenarios:**
  - envtest: updating a standalone `OSRMDataset`'s `nodeSelector` is rejected by the existing whole-spec immutability message.
  - envtest: updating `OSRMDeployment.spec.dataset.nodeSelector` and `spec.serving.tolerations` is accepted (both mutable on the deployment).
  - envtest: the fields round-trip on both CRDs (create with values, read back equal).
  - envtest: the regenerated CRDs install cleanly (guards the CEL cost budget with the new bounded collections).
- **Verification:** `make manifests generate` diff limited to generated files; `make test` green.

### U2. Builder and copy propagation

- **Goal:** The fields reach the actual pod specs.
- **Requirements:** R28, R29 (KTD2, KTD3).
- **Dependencies:** U1.
- **Files:** `internal/compiler/kubernetes.go`, `internal/compiler/kubernetes_test.go`, `internal/dataset/utils.go`, `internal/dataset/utils_test.go`, `internal/dataset/handler_test.go`, `internal/serving/kubernetes.go`, `internal/serving/kubernetes_test.go`, `internal/serving/handler_test.go`, `hack/render/main.go` (fixtures gain representative scheduling values so scans see the new fields).
- **Approach:**
  1. `GetTargetDatasetName`: extend the hash input with the canonical encoding of the `spec.dataset` pair per KTD2 — sorted map keys, tolerations in user order, **empty fields append nothing** (name stability for existing deployments).
  2. `BuildCompileJob`: set `NodeSelector`/`Tolerations` on the Job's `PodSpec` from the dataset spec.
  3. `BuildTargetDataset`: copy the `spec.dataset` pair into the minted dataset spec beside the storage copy.
  4. `BuildServingDeployment`: add the serving pair to the pod-template apply configuration (tolerations convert to the apply-configuration type; keep full-state-every-apply).
- **Patterns to follow:** the `Storage` copy in `internal/dataset/utils.go`; apply-configuration field style in `internal/serving/kubernetes.go`; builder tests via `fromApply` round-trip (`kubernetes_test.go`) and the compile-job table tests.
- **Execution note:** write the hash name-stability test first and observe it pass against the *current* algorithm before touching `GetTargetDatasetName` — it is the upgrade-safety proof, not ordinary coverage.
- **Test scenarios:**
  - Hash stability: a deployment with no scheduling fields produces the **byte-identical dataset name** the current algorithm produces (pin a known tuple → known name literal; guards against fleet-wide re-mint on operator upgrade).
  - Hash sensitivity: adding a selector changes the name; two selectors differing only in map insertion order produce the same name (canonical encoding); different toleration content changes the name.
  - Compile Job builder: dataset with selector+toleration → both appear in the Job pod spec; dataset with neither → both absent (nil, not empty map — no spurious SSA diffs).
  - `BuildTargetDataset`: deployment `spec.dataset` pair lands verbatim on the minted dataset; empty pair stays empty.
  - Serving builder: pair appears in the pod template; unset pair emits no fields.
  - Serving clear-transition (two sequential applies): apply with the serving pair set, then apply with it cleared → the live Deployment's pod template carries neither field (SSA field removal actually unpins pods).
  - Idempotency (extends `TestReconcileNoOpKeepsDeploymentStable`): re-applying an unchanged payload that includes scheduling fields produces no spec diff.
  - Serving edit-class guard: changing only `spec.serving.nodeSelector` changes the pod template but not the dataset name; changing `spec.dataset.nodeSelector` changes the dataset name (rebuild+swap class).
- **Verification:** `make test` green; `make kube-linter` clean with the render fixtures carrying the new fields.

### U3. Sample and Kind spot check

- **Goal:** The feature is demonstrable and verified against a real (tainted) node.
- **Requirements:** R28, R29 end-to-end.
- **Dependencies:** U1, U2.
- **Files:** `config/samples/osrm_v1alpha1_osrmdeployment.yaml` (commented-out example of both pairs).
- **Approach:** Add commented sample fields. On Kind: label + taint a node, create a deployment whose dataset and serving pairs target it, verify the compile-Job pod and serving pod schedule there (and that omitting the toleration leaves the pod Pending — proving the taint was real). Then two behavioral checks: (a) edit `spec.dataset.nodeSelector` → a new dataset builds immediately and swaps in through the normal path, old one GC'd — the instant-feedback recovery KD3 buys; (b) edit `spec.serving` with a selector-only (no toleration) pair → old pods keep serving, new pod stays Pending, and record what the CR conditions show — the wedged-rollout state reads green on the CR (`Ready=True`, `DatasetUpToDate=True`); diagnosis lives on the child Deployment's `Progressing` condition. Note that in the sample comment.
- **Test scenarios:** Test expectation: none — sample/doc plus manual verification; behaviors covered by U1/U2 tables.
- **Verification:** documented Kind sequence observed once; `make manifests generate fmt vet lint test` + `make kube-linter trivy-scan` all green (DoD gate).

---

## Verification Contract

| Gate | Command | Applies to |
|---|---|---|
| Generated files current | `make manifests generate` | U1 |
| Static + unit | `make manifests generate fmt vet lint test` | every unit |
| Manifest scanning | `make kube-linter trivy-scan` | U2 onward |
| Kind spot check | U3 sequence (labeled+tainted node) | before PR merge |

## Definition of Done

- U1–U3 complete with per-unit verification; full gate green (`make manifests generate fmt vet lint test` + `make kube-linter trivy-scan`).
- Kind spot check observed: build and serving pods land on the targeted tainted node; selector-without-toleration stays Pending; a `spec.dataset` scheduling edit rebuilds and swaps immediately; a serving-pair edit rolls in place with no new dataset; the wedged-serving-rollout state documented.
- No company/cloud/vendor value anywhere — fields empty by default (R17).
- ADR compliance: 0003/0008 (dataset immutability untouched), 0011 (SSA apply-only), 0012 (readability conventions).
- Shipped via PR from a feature branch based on merged Slice 2.
