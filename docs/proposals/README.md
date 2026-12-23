# Proposals

Design proposals for the OSRM Operator, in the spirit of Kubernetes Enhancement Proposals (KEPs):
each is a self-contained document capturing a design and its rationale, meant to be reviewed and
discussed before implementation.

| # | Title | Status |
| --- | --- | --- |
| [0001](./0001-osrm-operator.md) | OSRM Operator | Provisional (superseded in part by 0002, 0003, 0004 and 0007) |
| [0002](./0002-storage-strategy.md) | Storage strategy for v1 | Adopted (supersedes 0001's "Storage abstraction" section) |
| [0003](./0003-osrmdeployment-api.md) | OSRMDeployment API: pinning, spec layout, and dataset naming | Provisional (supersedes 0001's pinning model, spec layout, and dataset naming) |
| [0004](./0004-load-modes-and-algorithm.md) | Serving load modes and routing algorithm (`mmap`, MLD) | Adopted (supersedes 0001's `loadMode` sketch and `algorithm` reservation; extends 0003's edit classes) |
| [0005](./0005-scheduled-dataset-upgrade.md) | Scheduled dataset upgrade: optional `sourceDate`, `spec.upgrade`, tick rule, upstream resolution | Adopted (supersedes 0003's optional-date note, `updateSchedule` sketch, and retention claim) |
| [0006](./0006-production-config-surface.md) | Production config surface: `autoscaling`, `disruptionBudget`, `affinity`, `priorityClassName` | Provisional (draft for discussion; fills 0003's reserved serving-knobs note and supersedes its `replicas` default) |
| [0007](./0007-operator-metrics.md) | Operator metrics: six Prometheus metrics derived from status | Adopted (delivers the metrics part of 0001's "Observability: metrics & events" note, the event audit is a follow-up; closes its "Notification channels" note) |
| [0009](./0009-serving-data-check.md) | Serving data check: a route request on the startup probe, built-in points per region, `spec.serving.dataCheck` | Adopted (delivers the startup part of 0001's "Data validation depth" note and the startup-probe part of 0003's reserved probes knob) |

Future enhancements (non-GCP block storage, ingress examples, richer post-deploy validation) will be
added here as their own numbered proposals rather than expanding proposal 0001.
