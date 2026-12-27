# Roadmap

There is no committed plan or date. This page lists what the project's own docs name as open or
future work. Each item in a **Being considered** table may change, or not happen. One section lists
work that is done on `main` but not yet in a release.

The project is alpha. The API may still change between releases.

## Storage

| Being considered | Source |
| --- | --- |
| Other storage models next to snapshot per pod: a shared NFS disk for clusters without block snapshots, a node-local cache, or a per-pod build for small regions and tests. | [Proposal 0002](../proposals/0002-storage-strategy.md#future-strategies-post-v1) |
| Making `spec.storage` editable, for example a separate size for serving disks. | [Proposal 0003](../proposals/0003-osrmdeployment-api.md#open-questions), [proposal 0006](../proposals/0006-production-config-surface.md#open-questions-and-future-work) |
| The shared read-only block storage of proposal 0001 on clouds other than Google Cloud. | [Proposals index](../proposals/README.md) |

## Data and builds

| Being considered | Source |
| --- | --- |
| Map sources other than Geofabrik, such as private mirrors. | [Proposal 0001](../proposals/0001-osrm-operator.md#open-questions-and-future-work) |
| Checks after a deploy that real routes answer correctly. | [Proposal 0001](../proposals/0001-osrm-operator.md#open-questions-and-future-work), [proposals index](../proposals/README.md) |
| Automatic rollback once those checks exist. | [Proposal 0008](../proposals/0008-dataset-history-rollback.md#open-questions-and-future-work) |
| Pinning a dataset by name, and pinning the engine image by digest. | [Proposal 0003](../proposals/0003-osrmdeployment-api.md#open-questions) |
| Traffic and weight updates on MLD datasets without a full rebuild. | [Proposal 0004](../proposals/0004-load-modes-and-algorithm.md#open-questions-and-future-work) |
| Recording the compiled size of a dataset, to size requests from it. | [Proposal 0006](../proposals/0006-production-config-surface.md#open-questions-and-future-work) |

## Upgrades and swaps

| Being considered | Source |
| --- | --- |
| A manual "upgrade now" trigger. | [Proposal 0005](../proposals/0005-scheduled-dataset-upgrade.md#open-questions-and-future-work) |
| Whether to keep the "frozen" mode (no date and no schedule). | [Proposal 0005](../proposals/0005-scheduled-dataset-upgrade.md#open-questions-and-future-work) |
| A way for a failed swap to retry early when the cluster changes, and grouping the swap settings under one `spec.swap` block. | [Proposal 0010](../proposals/0010-swap-retry.md#open-questions-and-future-work) |

## Serving

| Being considered | Source |
| --- | --- |
| A separate, longer margin for the wait for a node and a disk, apart from the startup window. | [Proposal 0011](../proposals/0011-serving-probes.md#open-questions-and-future-work) |
| Configurable autoscaler behaviour, and `topologySpreadConstraints`. | [Proposal 0006](../proposals/0006-production-config-surface.md#open-questions-and-future-work) |
| Memory guidance for `mmap` pods. | [Proposal 0004](../proposals/0004-load-modes-and-algorithm.md#open-questions-and-future-work) |
| Example manifests for exposing the Service (Ingress, Gateway API). The operator itself will not create them. | [Proposal 0001](../proposals/0001-osrm-operator.md#open-questions-and-future-work), [ADR-0010](../adr/0010-exposure-stops-at-the-service.md) |

## Done on `main`, not yet released

| Done | Source |
| --- | --- |
| Configurable probes (`spec.serving.probes`), with a 15-minute default startup window. See [Give pods more time to start](../tasks/slow-start.md). | [Proposal 0011](../proposals/0011-serving-probes.md) |

## Observability and install

| Being considered | Source |
| --- | --- |
| Shipped alert rules and a dashboard. | [Proposal 0007](../proposals/0007-operator-metrics.md#open-questions-and-future-work) |
| OpenTelemetry export, and a build size metric. | [Proposal 0007](../proposals/0007-operator-metrics.md#open-questions-and-future-work) |
| cert-manager certificates for the metrics endpoint in the Helm chart (`certManager.enabled` is not supported yet). | [Chart README](../../charts/chart/README.md) |
