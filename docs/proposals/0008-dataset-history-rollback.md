# Proposal 0008 — Keep the previous dataset so a rollback needs no rebuild

|                          |                                                                                              |
| ------------------------ | -------------------------------------------------------------------------------------------- |
| **Status**               | Adopted                                                                                      |
| **Authors**              | @juliorenner                                                                                 |
| **Created**              | 2026-12-24                                                                                   |
| **Supersedes (in part)** | [Proposal 0001](./0001-osrm-operator.md) — the `historyLimit` field, the "Retention / GC" step and the "Rollback" section; Slice 3's "no last-known-good retention" answer ([#40](https://github.com/juliorenner/osrm-operator/issues/40)) |
| **Tracking issue**       | [#40](https://github.com/juliorenner/osrm-operator/issues/40)                               |

> This is the design of record for keeping previously served datasets. Proposal 0001 promised "safe
> rollback to a previous, still-materialized map-data version" and "retaining the last N versions".
> Slice 2 shipped garbage collection that keeps none, and #40 deferred retention twice for lack of
> demand. A rollback that rebuilds can take a day for a continent, or fail once the date leaves
> Geofabrik. This document keeps one previous dataset by default, so a rollback is the normal
> rolling swap.

## Summary

- **New field `spec.history.limit`**: how many previously served datasets to keep. Default 1,
  range 0–3. 0 is the behaviour before this proposal.
- **New status `status.history[]`**: the kept datasets, newest first, with name, date, engine,
  algorithm and `servedUntil`.
- **Rollback is a spec edit.** Set `spec.dataset` back to a history entry's values. The dataset
  exists and is built, so the controller swaps to it with no compile Job.
- **Only served datasets are kept.** An entry is added only when a completed rollout moves the
  pods off a dataset. A failed build or a swap given up on is never kept.
- **No new condition, event, RBAC verb or finalizer.** One printer column at `-o wide`.

## Table of contents

- [Motivation](#motivation)
- [Goals and non-goals](#goals-and-non-goals)
- [API](#api)
- [Rules](#rules)
- [Status and reporting](#status-and-reporting)
- [The reconcile pass](#the-reconcile-pass)
- [Contract](#contract)
- [Compatibility and rollout](#compatibility-and-rollout)
- [Alternatives considered](#alternatives-considered)
- [Impact on earlier proposals and the ADRs](#impact-on-earlier-proposals-and-the-adrs)
- [Open questions and future work](#open-questions-and-future-work)
- [Verification record](#verification-record)

---

## Motivation

After a completed swap the operator deletes the old `OSRMDataset` and its VolumeSnapshot. Going
back means re-pinning the old identity, which rebuilds it.

- **A rebuild is slow.** Minutes for Monaco, many hours for a continent.
- **A rebuild can be impossible.** Geofabrik keeps daily files for about one week (proposal 0005).
  Past that the rebuild fails with `SourceNotFound`.
- **The safe swap does not cover this.** It reverts a swap whose pods never become ready. A
  dataset that loads and passes the startup probe but routes badly is served, and its predecessor
  is gone.

The re-point path already works: when the target name matches an existing built dataset, the
controller swaps to it without a build. Only garbage collection stands in the way.

## Goals and non-goals

**Goals**

- Keep the last N served datasets, N set per deployment, default 1.
- Show in status which datasets are kept and how to go back to each.
- A rollback runs the same safe swap as any upgrade, with no compile Job.
- Scheduled upgrades keep the previous dataset under the same rule.

**Non-goals**

- **No automatic rollback.** Detecting a bad but healthy-looking dataset needs post-deploy checks,
  which stay deferred.
- **No by-name pin.** Rollback stays a `spec.dataset` edit. A `pinnedDataset` field is proposal
  0003's open question 2, unchanged.
- **No keeping of datasets that never served.** They have no rollback value.
- **No change to the dataset itself.** Datasets stay write-once (ADR-0008). Nothing is stamped on
  them.

## API

```yaml
apiVersion: osrm.juliorenner/v1alpha1
kind: OSRMDeployment
spec:
  dataset:
    region: europe/monaco
    backendVersion: v6.0.0
    sourceDate: "261223"
  history:
    limit: 1                 # default 1; 0..3; 0 keeps none
  serving: {...}
  storage: {...}
status:
  served:
    dataset: monaco-9b1f0c2a7d
    sourceDate: "261223"
    backendVersion: v6.0.0
    algorithm: ch
  history:
    - dataset: monaco-3f9c1a7b2e
      sourceDate: "261222"
      backendVersion: v6.0.0
      algorithm: ch
      servedUntil: "2026-12-24T10:00:03Z"
```

**Validation.** All of it is CRD schema.

| Field | Rule | Rejected examples | Accepted examples |
| --- | --- | --- | --- |
| `spec.history` | optional object; defaults to `{}` | | unset, `{}` |
| `spec.history.limit` | optional integer; minimum 0, maximum 3; default 1 | `-1`, `4` | unset, `0`, `1`, `3` |
| `status.history` | atomic list, written only by the controller | | |

The maximum is 3 because every kept dataset holds a full snapshot of the compiled data. A larger
number is a storage bill, not a feature.

**Edit class.** `spec.history` is not part of the dataset identity hash. Editing it never builds
or swaps. Lowering it drops the entries past the new limit on the next pass that reaches garbage
collection (a pass stopped by a tracking or serving conflict does not). Their datasets are deleted
once the rollout to the target is complete, as rule 6 says.

**Printer column.** `Previous` at priority 1 (`-o wide`): `status.history[0].sourceDate`.

## Rules

1. An entry is added only when a completed rollout moves the pods off a dataset. It is stamped
   `servedUntil` = the time the controller saw the rollout complete.
2. The newest entry is first. The limit is applied in step 5, after the entries whose dataset is
   gone are dropped, so a gone entry never pushes a kept dataset out. After step 5 the list holds
   at most `limit` entries.
3. The dataset now served is never in the history. Rolling back to an entry removes it.
4. Garbage collection never deletes the target or a dataset in the history.
5. An entry whose dataset is gone or not built is dropped from status on the next pass. Status
   never lists a rollback that would rebuild.
6. All other rules of garbage collection are unchanged: an unfinished non-target dataset is
   deleted on any pass; a failed non-target dataset is deleted on any pass; a built non-target
   dataset outside the history is deleted only once the rollout to the target is complete: every
   serving pod runs the target and is available. Until then the target, the served dataset and
   every kept one stay, snapshots included.
7. Rollback is a `spec.dataset` edit back to an entry's values. The job settings in
   `spec.dataset.job` are part of the identity too, so they must also match.
8. The controller never infers intent from `metadata.generation`. It compares names: what the
   pods serve against what status recorded.

## Status and reporting

No new condition. A rollback is a swap and reports as one:

| Phase | DatasetUpToDate | Reason |
| --- | --- | --- |
| Rollback started, kept dataset exists | False | `RollingOut` |
| Rollout complete | True | `UpToDate` |
| Rollout stalls | False | `SwapFailed` (the safe swap reverts, as today) |

No new event. A failed garbage-collection delete still emits `DatasetDeleteFailed`.

## The reconcile pass

The steps of ADR-0013 are unchanged. Two of them gain one line each.

```mermaid
flowchart TB
  S1[Step 1: tracked date] --> S2[Step 2: target dataset, get or create]
  S2 --> S3[Step 3: serving, swap toward the target]
  S3 --> S4{Step 4: rollout complete?}
  S4 -->|yes| H[history = HistoryAfterServing: push the dataset moved off, drop the one now served]
  H --> R[record served]
  S4 -->|no| C[conditions]
  R --> C
  C --> S5[Step 5: KeptHistory drops gone entries, then cuts to limit; GC keeps target + kept, deletes the rest]
  S5 --> W[status.history = what GC kept]
```

A rollback needs no special path. In step 2 the target name already names a kept, built dataset,
so the target is `Ready` and no dataset is created. Step 3 swaps to it.

The lifecycle of one dataset:

```mermaid
stateDiagram-v2
  [*] --> Building : target created
  Building --> Failed : build fails
  Building --> Built : build succeeds
  Built --> Served : rollout complete
  Served --> Kept : rollout to another dataset complete, within limit
  Served --> Deleted : rollout to another dataset complete, limit 0
  Kept --> Served : rollback, rollout complete
  Kept --> Deleted : pushed past the limit
  Built --> Deleted : never served, target moved on and served
  Failed --> Deleted : target moved on
  Building --> Deleted : target moved on (build cancelled)
```

**Package shape.** Two pure functions in `internal/dataset/history.go`: `HistoryAfterServing`
and `KeptHistory`. `SupersededDatasets` takes the kept list. `CollectGarbage` returns a
`GarbageOutcome{Deleted, History}`. The controller writes `status.history` in two places: in
`recordServed`, and after step 5 from the outcome. The controller gets an injected clock.

## Contract

Invariants, in addition to proposal 0005's fourteen:

15. A dataset in `status.history` was served by a completed rollout.
16. `status.history` holds at most `spec.history.limit` entries and never names the served
    dataset.
17. Garbage collection never deletes the target or a dataset named in `status.history`.
18. A rollback to a kept dataset creates no `OSRMDataset` and no compile Job.

Scenario table, in the style of PR #47 (A, B, C datasets in the order they were built; L =
`spec.history.limit`):

| # | Situation | Apply | Ready | DatasetUpToDate | History after | Deleted | Requeue |
| --- | --- | --- | --- | --- | --- | --- | --- |
| H1 | serving A, rollout to B completes, L=1 | B | T Ready | T UpToDate | [A] | – | – |
| H2 | serving B, history [A], rollout to C completes, L=1 | C | T Ready | T UpToDate | [B] | A | – |
| H3 | H1 with L=0 | B | T Ready | T UpToDate | [] | A | – |
| H4 | serving B, history [A], spec set back to A | A | T Ready | T UpToDate | [B] | – (no dataset created) | – |
| H5 | H1 plus a failed dataset and a built never-served dataset | B | T Ready | T UpToDate | [A] | failed, never-served | – |
| H6 | tracking, serving D1, tick to D2, rollout completes | D2 | T Ready | T UpToDate | [D1] | – | next slot |
| H7 | serving A, history names a dataset that is gone | A | T Ready | T UpToDate | [] | – | – |
| H8 | serving C, history [B, A], L lowered to 1 | C | T Ready | T UpToDate | [B] | A (no dataset created) | – |
| H9 | serving B, history [A], target C still building | B | T Ready | F BuildingDataset | [A] | – | – |
| H10 | H4 where A was built with other `spec.dataset.job` settings, restored with it | A | T Ready | T UpToDate | [B] | – (no dataset created) | – |
| H11 | H7 while deleting a stray dataset fails | A | T Ready | T UpToDate | [] | – (delete retried) | – |
| H12 | serving B, history [A], L=1, B's OSRMDataset deleted by hand, rollout to C completes | C | T Ready | T UpToDate | [A] | – (A kept) | – |
| H13 | serving B, history full at L=0..3, C building or rolling out, then complete | B, then C | T Ready | F, then T UpToDate | unchanged, then B first and the oldest cut | –, then the oldest (B at L=0) | – |
| H14 | serving B, history [A], swap to C given up mid-rollout, then the rollout back settles | B | T Ready | T UpToDate | [A] | –, then C | – |

Every row is pinned by a `TestDeployHistory*` test. The admission rules are pinned by envtest
specs, and the full rollback is a spec of `make test-e2e`.

## Compatibility and rollout

- **Existing resources.** The API server defaults `spec.history.limit` to 1 on read, and the code
  reads an unset limit as 1. The first swap after the operator upgrade keeps the previous dataset.
  Nothing is kept from swaps made before the upgrade.
- **Storage cost.** By default each deployment now holds two snapshots in steady state instead of
  one. Set `limit: 0` to keep today's cost.
- **Operator rollback.** An older operator ignores `spec.history` and `status.history` and
  deletes the kept datasets on its next pass. Nothing breaks; the kept data is lost.
- **No RBAC change.** The controller already lists and deletes its datasets.
- **Chart.** The CRD in the Helm chart is regenerated and the chart version bumped.

## Alternatives considered

| Alternative | Why not |
| --- | --- |
| Keep the N newest datasets by creation time | Wrong order. A built target whose swap was given up on is newer than the last good dataset and would push it out (#40, "served-vs-built ranking"). |
| Stamp a serving revision on the dataset | Writes to a write-once object (ADR-0008). Status already has what is needed. |
| Keep every built dataset until a TTL | Keeps never-served datasets and makes cost depend on edit frequency. |
| A by-name `pinnedDataset` field for rollback | A second way to choose the data, with its own story for deleted datasets. The `spec.dataset` edit already lands on the kept name. |
| Default 0 (opt-in) | The failure it prevents — a day-long rebuild, or none at all — is worse than one snapshot. The owner can still choose 0. |
| Put the field under `spec.dataset` | Every field there is dataset identity. A history edit must never build or swap. |
| A finalizer to protect kept datasets | Nothing external to clean up. Owner-reference GC still covers deletion of the deployment (ADR-0009). |

## Impact on earlier proposals and the ADRs

- **0001.** Its `historyLimit`, "Retention / GC" step and "Rollback" section are delivered here, as
  `spec.history.limit` and a spec-edit rollback. "Point the Deployment at the previous dataset by
  name" becomes "set `spec.dataset` back to its values".
- **0003.** Unchanged. Open question 2 (by-name pin) stays open.
- **0005.** Unchanged. On a scheduled deployment a rollback sets `sourceDate`, which pins it:
  scheduled upgrades stop until `sourceDate` is removed (`UpstreamTracking` is `False`, reason
  `Pinned`). Nothing else pins. Removing the pin keeps the served date and checks at the next
  slot; if upstream still has the date rolled back from as its newest, that check goes back to
  it, with no build when it is kept. So keep the pin until upstream publishes a newer date.
- **ADR-0009.** Amended: the superseded-dataset delete keeps the datasets in the history. Still
  no finalizer.
- **ADR-0003, ADR-0008.** Unchanged. A kept dataset is not edited; going back to it is a
  re-point, not a rebuild.
- **ADR-0013.** Followed: two pure functions in the domain package, the handler returns an
  outcome, the controller writes status.

## Open questions and future work

1. **Default 1 or 0.** 1 is chosen here. A deployment owner who cares more about snapshot cost
   sets 0.
2. **Snapshot restore rate.** On GCP a snapshot allows about 6 disk restores per zone per hour
   (proposal 0002). A rollback restores every pod from the kept snapshot. A rollback right after a
   scaling burst that restored from a different snapshot is not affected; one with more pods than
   the budget waits for the window, like any swap.
3. **Automatic rollback after validation.** Needs post-deploy checks first.

## Verification record

Checked on 2026-12-24.

| Claim | How it was checked | Result |
| --- | --- | --- |
| The contract rows are pinned | `TestDeployHistory*` (H1–H12; H10–H12 added in review) and `TestHistoryAfterServing` / `TestKeptHistory` written first and run against stub functions | 7 of 9 controller rows and both unit tables failed; H3 and H7 passed, as they describe the old behaviour. All pass after the change. H11 and H12 failed before their fixes; H10 pins behaviour that already held |
| Admission rules | envtest: default 1; `-1` and `4` rejected; `0` → `3` accepted | pass |
| No RBAC change | `git diff config/rbac/` after `make manifests` | empty |
| Gates | `make manifests generate fmt vet lint test`, `cover-check`, `kube-linter`, `trivy-scan`, `chart-drift` | all exit 0 |
| Swap keeps the previous dataset | Kind, `europe/monaco`, A=261220 → B=261222 | A and its VolumeSnapshot kept; `status.history[0]` = A; `Previous` column = 261220 |
| Rollback needs no build | Kind, B → A | swap done in 11 s; Job list and dataset list (names, UIDs, creation times) unchanged; history = [B] |
| The oldest kept dataset goes | Kind, A → C=261223 | B deleted (`Deleted superseded OSRMDataset`); history = [A] |
| `limit: 0` | Kind | A and its snapshot deleted on the next pass; history empty |
| Deleting the deployment | Kind | no OSRMDataset, VolumeSnapshot, VolumeSnapshotContent, Job or PVC left |
| End to end in CI's shape | `make test-e2e` on its own throwaway cluster: the swap spec checks the old dataset is kept and listed; a new spec rolls back and checks no Job or dataset was added | 10 of 10 specs passed |
| RBAC under real enforcement | `grep -i forbidden` on the manager log | none |
| GCP restore budget per snapshot | proposal 0002's figure, not re-checked | unverified here |
