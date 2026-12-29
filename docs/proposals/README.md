# Proposals

Design proposals for the OSRM Operator, in the spirit of Kubernetes Enhancement Proposals (KEPs):
each is a self-contained document capturing a design and its rationale, meant to be reviewed and
discussed before implementation.

| # | Title | Status |
| --- | --- | --- |
| [0001](./0001-osrm-operator.md) | OSRM Operator | Provisional (superseded in part by 0002, 0003, 0004, 0007 and 0008) |
| [0002](./0002-storage-strategy.md) | Storage strategy for v1 | Adopted (supersedes 0001's "Storage abstraction" section) |
| [0003](./0003-osrmdeployment-api.md) | OSRMDeployment API: pinning, spec layout, and dataset naming | Provisional (supersedes 0001's pinning model, spec layout, and dataset naming) |
| [0004](./0004-load-modes-and-algorithm.md) | Serving load modes and routing algorithm (`mmap`, MLD) | Adopted (supersedes 0001's `loadMode` sketch and `algorithm` reservation; extends 0003's edit classes) |
| [0005](./0005-scheduled-dataset-upgrade.md) | Scheduled dataset upgrade: optional `sourceDate`, `spec.upgrade`, tick rule, upstream resolution | Adopted (supersedes 0003's optional-date note, `updateSchedule` sketch, and retention claim; amended 2026-12-28: a schedule fires at most once a month) |
| [0006](./0006-production-config-surface.md) | Production config surface: `autoscaling`, `disruptionBudget`, `affinity`, `priorityClassName` | Provisional (draft for discussion; fills 0003's reserved serving-knobs note and supersedes its `replicas` default; superseded in part by 0009, 0011 and 0012) |
| [0007](./0007-operator-metrics.md) | Operator metrics: six Prometheus metrics derived from status | Adopted (delivers the metrics part of 0001's "Observability: metrics & events" note, the event audit is a follow-up; closes its "Notification channels" note) |
| [0008](./0008-dataset-history-rollback.md) | Keep the previous dataset so a rollback needs no rebuild: `spec.history.limit`, `status.history` | Adopted (delivers 0001's `historyLimit` and "Rollback" section) |
| [0009](./0009-scale-to-zero.md) | Scale an OSRMDeployment to zero and keep its dataset: `replicas: 0` | Adopted (supersedes 0006's `replicas` minimum of 1 and its budget floor rules at a floor of 0; superseded in part by 0010) |
| [0010](./0010-swap-retry.md) | Retry a failed swap with a backoff: `spec.swapRetry`, `status.datasetSwap` retry fields | Adopted (supersedes 0009's "not tried again while it stays the target"; amends 0007's rule 6) |
| [0011](./0011-serving-probes.md) | Configurable probes for serving pods: `spec.serving.probes.{startup,readiness,liveness}` | Adopted (settles 0006's open question 3 and replaces its 40-minute startup window with a 15-minute default) |
| [0012](./0012-serving-args.md) | osrm-routed arguments: `spec.serving.args.{threads,extra}`, a thread count from the CPU limit | Adopted (replaces `spec.serving.extraArgs`, named in 0006) |

Future enhancements (non-GCP block storage, ingress examples, richer post-deploy validation) will be
added here as their own numbered proposals rather than expanding proposal 0001.
