# Design decisions

This page explains the main choices in plain words. Each one links to the record that decided it.

- **ADRs** (architecture decision records, [index](../adr/README.md)) record decisions that are
  already shipped. They bind future changes.
- **Proposals** ([index](../proposals/README.md)) are the designs, reviewed before the code was
  written.

Both are published here unchanged, apart from a few links.

## Two resources: a long-lived endpoint and one-shot builds

An `OSRMDeployment` is what you manage. An `OSRMDataset` is one build, and its spec never changes.
A new date or version is always a new dataset, never an edit of an old one.

Why: an edit to a dataset would either be ignored (the build is finished) or leave a status that no
longer matches its spec (mid-build). Neither is safe. Also, compiled OSRM data is expensive to build
and tied to one engine version. A build you never change is easy to reason about. It can be kept, served, rolled back to, or deleted as a whole.

Records: [ADR-0003](../adr/0003-immutable-one-shot-dataset.md),
[proposal 0001](../proposals/0001-osrm-operator.md),
[proposal 0003](../proposals/0003-osrmdeployment-api.md).

## One disk per pod, restored from a snapshot

Each build is kept as a VolumeSnapshot. Each serving pod restores its own disk from it.

Why, compared with the other options in the proposal:

| Option | Why not, for now |
| --- | --- |
| One shared NFS disk for all pods | Too slow for `mmap` mode. All pods share one throughput limit. Managed NFS can cost more and have a high minimum size. |
| One disk attached read-only to many pods | Multi-attach exists only on some clouds or premium tiers. The operator would have to build volumes by hand. |
| One disk per zone, shared by the pods of that zone | Much more logic in the operator (per-zone volumes and Deployments). The cost gain holds on one cloud only. |

Snapshot per pod works with any CSI driver that supports snapshots, with a plain Deployment. The
cost: every pod pays for a full disk, and restores from one snapshot can be rate-limited by the
cloud. See [Storage](../concepts/storage.md).

Record: [proposal 0002](../proposals/0002-storage-strategy.md).

## Build first, then swap, and go back on failure

An upgrade builds the new dataset while the old one serves. Only a built dataset is rolled out, one
pod at a time, without lowering capacity. If the new pods do not start in time, the pods go back to
the old dataset, and the swap is retried later with no rebuild, as `spec.swapRetry` allows.

Why: a routing service should not go down because new data is bad or a node is full.

Records: [proposal 0003](../proposals/0003-osrmdeployment-api.md),
[proposal 0010](../proposals/0010-swap-retry.md).

## The pods run the engine of the data they serve

The image tag and the `--algorithm` flag come from the served dataset, not from the spec. The
`OSRMDeployment` rejects `backendVersion: latest`.

Why: compiled data only loads with the engine version and the algorithm that built it. A moving tag
could pull a different engine for the build and for a later pod.

Records: [proposal 0003](../proposals/0003-osrmdeployment-api.md),
[proposal 0004](../proposals/0004-load-modes-and-algorithm.md).

## Conditions, not a phase

Status uses standard conditions. An `OSRMDeployment` splits "is it serving" (`Ready`) from "does it
serve the right data" (`DatasetUpToDate`), so a pending upgrade never marks a healthy service as not
ready. `Ready` means the serving state matches the spec, so it is also `True` at `replicas: 0`. An
`OSRMDataset` has `Ready` and `Finished`.

Record: [ADR-0001](../adr/0001-status-and-reconcile-conventions.md).

## A permanent failure stops; a passing one retries

A missing extract (HTTP 404) or an out-of-memory kill against your own limit fails the build at once.
A network error retries. A missing StorageClass or snapshot class is checked again every 5 minutes,
so fixing the cluster is enough.

Records: [ADR-0004](../adr/0004-job-failure-semantics.md),
[ADR-0001](../adr/0001-status-and-reconcile-conventions.md).

## Builds are written once; serving objects are applied

The build disk, Job and snapshot are created once and never updated. A difference is reported, not
fixed silently. The serving Deployment, Service, autoscaler and budget are kept in line with
server-side apply on every pass that has a dataset to serve. The operator checks who owns an object before it applies, and
reports a foreign object instead of taking it over. One narrow race remains: a foreign object
created between that check and the apply is claimed. ADR-0011 records it as a known gap.

Records: [ADR-0008](../adr/0008-build-artifacts-write-once.md),
[ADR-0011](../adr/0011-serving-resources-server-side-apply.md).

## Cleanup through owner references

Every generated object is owned by the resource that made it. Deleting the resource deletes the
rest. There are no finalizers. The build disk's deletion is requested as soon as the snapshot is ready;
the disk is released once the compile pods are gone, about an hour later.

Record: [ADR-0009](../adr/0009-lifecycle-and-cleanup.md).

## Exposure stops at the Service

The operator creates a ClusterIP Service and nothing in front of it. Ingress, Gateway, DNS and TLS
are your platform's job. This is a permanent boundary, not a missing feature.

Record: [ADR-0010](../adr/0010-exposure-stops-at-the-service.md).

## Secure and minimal by default

Every pod the operator creates runs as non-root, with no capabilities and a read-only root
filesystem. The manager gets only the permissions it needs: what its code calls, plus what Kubernetes
requires for owner references and events.

Records: [ADR-0005](../adr/0005-pod-security-baseline.md),
[ADR-0006](../adr/0006-rbac-least-privilege.md).

## Slow autoscaling, kept data, cheap rollback

- As CPU load changes, the autoscaler adds and removes at most one pod every 10 minutes, because a
  new pod restores a disk and loads the data ([proposal 0006](../proposals/0006-production-config-surface.md)).
- The last served dataset is kept (`spec.history.limit`, 1 by default), so a rollback needs no
  rebuild
  ([proposal 0008](../proposals/0008-dataset-history-rollback.md)).
- `replicas: 0` stops the pods and keeps the served dataset and its history, because a rebuild can
  take hours
  ([proposal 0009](../proposals/0009-scale-to-zero.md)).

## Metrics from status only

The six metrics are computed from the status before and after each pass, never from the code path.
They are recorded at most once per pass, after the status patch succeeds. So the metrics follow the
conditions, though a scrape during a pass can briefly see an old and a new series together.

Record: [proposal 0007](../proposals/0007-operator-metrics.md).

## For contributors

How the code is organised and checked:

| Record | Topic |
| --- | --- |
| [ADR-0002](../adr/0002-domain-handler-package-decomposition.md) | One package per domain, each with a handler. |
| [ADR-0007](../adr/0007-verification-and-static-analysis.md) | Tests, static scans, and checks on a real Kind cluster. |
| [ADR-0012](../adr/0012-code-readability-conventions.md) | Code readability rules. |
| [ADR-0013](../adr/0013-thin-controllers-handlers-own-the-pass.md) | Thin controllers; handlers own each step. |
| [Local testing](../local-testing.md) | The runbook for a real cluster. |
