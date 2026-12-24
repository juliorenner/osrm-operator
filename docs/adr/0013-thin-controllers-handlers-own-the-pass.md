# ADR-0013 — Thin controllers: handlers own their domain pass

|            |            |
| ---------- | ---------- |
| **Status** | Accepted   |
| **Date**   | 2026-09-10 |

## Context

The OSRMDeployment controller grew to 831 lines. It forked into two reconcile paths, searched
lists, classified datasets, decided the swap and applied the Deployment itself. Reading one pass
took real effort. The OSRMDataset controller stayed easy to read because it only calls handlers
and maps what they return. Two refactors (#45 and #47) brought the OSRMDeployment controller to
the same shape. This ADR names the rules so the next feature does not undo them.

ADR-0001 gives the status conventions, ADR-0002 the package layout, ADR-0012 the readability bar.
This ADR says how a controller and its handlers split the work.

## Decision

1. **One file per controller.** `Reconcile` is one linear function with numbered steps
   (`// Step N — ...`). It never forks into per-mode functions. A mode is a value the steps read,
   for example `outcome.Served == nil`.
2. **Each step calls one handler's `Reconcile` and maps the result.** The controller writes
   conditions, emits events and logs. It does not search lists, read sub-objects, or decide
   domain policy.
3. **A handler's `Reconcile` takes the CR** (`ctx, obj`) and reads its own sub-objects by name with
   the shared `Get*Name` helpers. The only other input is a previous step's result the handler
   cannot derive itself (serving takes `target.Servable()`: the storage prerequisite is not a
   property of the dataset). Never lists, never flags.
4. **A handler returns a phase, an outcome, or a sentinel error.** An outcome is a phase plus the
   one detail a message needs, plus objects the controller cannot re-derive. Examples:
   `compiler.JobOutcome{Phase, FailureDetail}`, `serving.ServingOutcome{Phase, FailureDetail,
   Served, Deploy}`. Keep the field count as small as the mapping allows.
5. **Classification is a pure function in the package that owns the object.** Examples:
   `dataset.BuildPhaseOf`, `serving.RolloutComplete`, `serving.PersistedSwapFailure`. The
   controller maps a phase to a reason and a message; it does not re-derive state from raw objects.
   A handler may turn a lower-level sentinel into its own phase (`dataset` turns the storage
   sentinels into `TargetStorageClass*`); the controller still owns the condition reason. This
   narrows ADR-0002's "each controller maps the sentinels" to "the controller maps the reason".
6. **Condition names and reasons live in `api/v1alpha1/conditions.go`**, one typed set per kind.
   Any package may read a condition through those constants. Event reasons stay in the controller.
7. **Handlers do not log.** They return what they did (for example the datasets they deleted) and
   the controller narrates.
8. **Controller classifiers are small flat switches over the handler outcomes**, one per output:
   `classifyDatasetUpToDate`, `classifyReady`, `warningFor`, `requeueFor`. Each returns a named value type
   (`deployCondition`) or acts directly. No struct carries "the reason, message, event and poll" across
   the pass; each output reads the outcomes at the point it is written.
9. **One term per concept.** `dep` the OSRMDeployment, `ds` a dataset, `served` / `target` /
   `payload` by role, `live` the Deployment as read, `exists` for "the object is present", `ok`
   only for comma-ok lookups, `outcome` / `phase` for a handler result.
10. **Before adding a helper to a controller, ask which package owns the concept.** Put it there,
    with its tests. A controller helper is only ever a mapping from a result to a condition.

## Consequences

- Controllers stay short and read top to bottom. Each handler is testable with a fake client from
  the CR alone.
- A handler that needs a fact from another domain reads it by name (serving reads the served
  dataset). It never imports another domain's `Handler`, except `storage`, the shared lower layer
  the build-side packages already depend on.
- Something changed mid-pass by a user or another controller is not defended against with extra
  reads or checks. A pass may error or report one stale message; the next pass reconciles.
- Changing the OSRMDeployment pass means changing the contract table pinned by `TestDeploy*`
  first (see PR #47), then the handler, then the mapping.

## Amendment (2026-09-12): a package may word its own condition

Rule 5 says the controller maps a phase to a reason and a message. For a condition that reports
only one package's concern, that mapping may live in the package (`upgrade.Condition` maps its
outcome to `UpstreamTracking`). The controller keeps the single writer, the event choice, and the
`Ready` / `DatasetUpToDate` mapping, which combine several packages' outcomes.

## Amendment (2026-11-25): rule 4 points at the outcome types instead of quoting them

Rule 4 quotes `serving.ServingOutcome{Phase, FailureDetail, Served, Deploy}`. The type has seven
fields today: `Phase`, `FailureDetail`, `Served`, `Applied`, `Deploy`, `AutoscalerConflict` and
`DisruptionBudgetConflict`. The two conflict flags came with the optional autoscaler and disruption
budget (ADR-0011's 2026-11-17 amendment); `Applied` separates the dataset this pass applied from the
one the pods already run.

So rule 4 stops quoting field lists. A field list in prose is a second copy of the struct and drifts
out of date — the two conflict flags are what that drift looks like. Read the fields at the type:
`compiler.JobOutcome` in `internal/compiler/handler.go`, `serving.ServingOutcome` in
`internal/serving/swap.go`.

The rule itself does not change. A handler still returns a phase, an outcome or a sentinel error, and
an outcome still carries a phase, the one detail a message needs, and the objects the controller
cannot re-derive. "Keep the field count as small as the mapping allows" still holds: every one of the
seven is read by the pass that maps the outcome.

## Amendment (2026-11-27): metrics are recorded once per pass, by the controller

The operator now exposes metrics about its own resources (proposal 0007). Rule 2 gives the
controller the logs and the events; it also records the metrics, in at most one call per pass.

- The controller keeps a copy of the CR as read at the top of the pass, the same copy the status
  patch diffs against. After the deferred status patch succeeds, it hands that copy and the patched
  CR to `internal/metrics` (`Observer.ObserveDeployment`, `Observer.ObserveDataset`), which compares
  the status before with the status after.
- A pass whose patch fails records nothing, so a retried pass cannot count a change twice.
- Handlers never record metrics, the same way they never log (rule 7). A step sees a state, not a
  change, so it would count the same revert on every poll.
- A deleted `OSRMDeployment` is forgotten where the controller reads the CR and finds it gone
  (`Observer.ForgetDeployment`).

`internal/metrics` is not a handler: it reads no cluster object and returns nothing, so no step
maps its result. See `internal/controller/osrmdeployment_controller.go` and
`internal/controller/osrmdataset_controller.go`.

## Amendment (2026-12-24): one early-return step for `replicas: 0`

Proposal 0009 adds step 0 to the OSRMDeployment's `Reconcile`. When `spec.serving.replicas` is 0
it calls `ServingHandler.ScaleToZero`, maps the result and returns; steps 1 to 5 do not run.

- This is the one fork rule 1 allows. Running steps 1 to 5 at zero would mean teaching each of
  them about zero: a swap at 0 replicas would "complete" with no pod proving the target, and
  garbage collection could then delete the dataset that last served.
- `ScaleToZero` is the serving handler's second entry point (rule 2). It reads its own objects
  by name and returns an outcome. The controller maps its errors inline, with one flat switch,
  and maps `Ready` through a classifier.
- No other mode may fork the pass. A new mode is a value the steps read.

## References

- ADR-0001 (status conventions), ADR-0002 (package layout), ADR-0012 (readability).
- PR #45 (domain logic moved into the packages), PR #47 (one linear reconcile).
- `internal/controller/osrmdeployment_controller.go`, `internal/serving/handler.go`,
  `internal/serving/swap.go`, `internal/dataset/handler.go`, `api/v1alpha1/conditions.go`.
