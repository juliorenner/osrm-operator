---
name: verify-osrm-locally
description: >-
  Test/verify a change to the osrm-operator on a real Kind cluster (not just unit tests): deploy the
  operator, exercise an OSRMDataset end-to-end (happy path → Succeeded, bad-date path → SourceNotFound),
  check for RBAC gaps, and run the static scans. Use when asked to run the tests locally, verify a change
  works, deploy the operator locally, or reproduce the compile/snapshot flow on Kind.
---

# Verify osrm-operator locally

The canonical, always-current steps live in [`docs/local-testing.md`](../../../docs/local-testing.md) — read
it for the full runbook and the paste-ready sample YAML. This skill is the quick path.

`<name>` = your Kind cluster (Makefile default `kind`).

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
