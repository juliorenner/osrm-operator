---
name: verify-osrm-locally
description: >-
  Test/verify a change to the osrm-operator on a real Kind cluster (not just unit tests): deploy the
  operator, exercise an OSRMDataset end-to-end (happy path → Succeeded, bad-date path → SourceNotFound),
  check for RBAC gaps, and run the static scans. Also carries which cluster each job uses (throwaway for
  `make test-e2e`, the long-lived dev cluster for everything else) and how to exercise the feature a PR
  ships and probe the edges envtest and the fake client cannot reach — real controllers, RBAC under real
  enforcement, and what a person would do by hand. Use when asked to run the tests locally, verify a
  change works, deploy the operator locally, reproduce the compile/snapshot flow on Kind, or check a
  shipped feature on a cluster as part of getting a PR ready for review.
---

# Verify osrm-operator locally

The canonical, always-current steps live in [`docs/local-testing.md`](../../../docs/local-testing.md) — read
it for the full runbook and the paste-ready sample YAML. This skill is the quick path.

`<name>` = your Kind cluster (Makefile default `kind`).

## Which cluster

Two jobs, two clusters. Never the same one:

| Job | Cluster | Why |
| --- | --- | --- |
| `make test-e2e` | the throwaway one it creates and deletes itself (`osrm-operator-test-e2e`, its own kubeconfig) — the name must be disposable, because an existing cluster of that name is reused and then deleted | a test has to be reproducible, AGENTS.md requires an isolated cluster, and a local pass only says something about CI because the cluster matches |
| the loop below, and exercising a feature by hand | the long-lived dev cluster (`DEV_KIND_CLUSTER`, e.g. `desktop`) | the prereqs install once and a built dataset can be reused, so probing starts immediately instead of after a compile |

`make test-e2e` needs no cluster setup of its own. It cleans up only on a **passing** run —
cleanup is the recipe's last line, so a failing suite leaves the cluster and its kubeconfig behind
(useful for digging, but delete them before the next run). Either way it leaves the host image
`example.com/osrm-operator:v0.0.1` and a `config/manager/kustomization.yaml` edit — revert that.

**Before trusting anything seen on the long-lived cluster, rule out staleness:** the running manager
must be the image just loaded and the CRDs must match HEAD, which `make kind-deploy` does. State
accumulates there, and a stale CRD or a previous image turns an observation into a confident lie.

**Check the context yourself first — nothing in the Makefile checks it.** `kind-load` targets the
cluster by name, but `install`, `deploy` and the rollout all run `kubectl` against the *current*
context, so `make kind-deploy DEV_KIND_CLUSTER=desktop` will happily load the image into `desktop`
and apply the CRDs and the manager somewhere else entirely. `kubectl config current-context` must be
a `kind-*` context before any deploy target.

## The loop

1. **Prereqs (once):** the snapshot stack is a hard prerequisite —
   `make kind-install-snapshot DEV_KIND_CLUSTER=<name>`.
2. **Deploy:** `make kind-deploy DEV_KIND_CLUSTER=<name>` (use this when types/markers/RBAC changed;
   `make kind-redeploy` for code-only changes).
3. **Happy path:** apply an `OSRMDataset` for a tiny region (`europe/monaco`) with a `sourceDate` a few days
   in the past (Geofabrik publishes with a 1–2 day lag); `kubectl wait --for=condition=Finished` → expect
   `REASON=Succeeded`, build PVC reclaimed, snapshot ready.
4. **Failure path:** apply one with a `sourceDate` in the future (no published extract → 404) → expect
   `REASON=SourceNotFound` (download initContainer exit 44, main container never starts).
5. **RBAC check:** grep the manager logs for `forbidden` (expect none).
6. **Scans:** `make kube-linter` and `make trivy-scan`.

## Exercise the feature the PR ships

The loop above proves the operator still works. This asks the narrower question: does the thing
*this PR adds* behave the way the PR claims, and what happens at the edges no automated layer can
reach? Run it when a PR changes behaviour a cluster can actually show — not as a ritual.

1. **Read the diff for its claims.** Every behaviour the PR asserts is something to try.
2. **Exercise it where a user meets it.** Apply the field, read the object that appears, check the
   condition, the event and the printer columns — not the Go types.
3. **Then push past what the tests can reach.** This is where the real gaps live:
   - **Controllers nothing else runs.** envtest has no HPA controller, no garbage collector, no
     scheduler; the fake client has none of them either. Anything that depends on another
     controller reconciling *our* object is unproven until this step.
   - **RBAC under real enforcement.** envtest runs as admin and the fake client ignores RBAC, so a
     missing verb surfaces only on a cluster. `grep -i forbidden` the manager log afterwards.
   - **What a person would actually do.** Delete a generated object and see if it returns. Edit one
     by hand and see if it is re-asserted. Leave a same-named object the operator does not own.
     Remove the field again and see what is cleaned up.
4. **Record it** in the PR's Verified section and the Linear report: what was run, what was seen,
   and what could not be proved. A scenario that was not run is named, never implied.

Anything found that this PR did not cause is parked, not fixed.

## Definition of done before pushing

```bash
make manifests generate fmt vet lint test
make kube-linter trivy-scan
```

## Don't forget

- **Revert** `config/manager/kustomization.yaml` (the `newTag: dev` edit from `kind-deploy`) — never commit it.
- `dist/` is gitignored; don't commit rendered manifests.
- Delete test datasets when done.

See also the decision behind this: [`docs/adr/0007-verification-and-static-analysis.md`](../../../docs/adr/0007-verification-and-static-analysis.md).
