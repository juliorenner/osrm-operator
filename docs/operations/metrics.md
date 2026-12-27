# Metrics

The manager exports six Prometheus metrics on its `/metrics` endpoint, next to the standard
controller-runtime metrics. Every value comes from the resources' status (the build duration also
uses the dataset's creation time), so a pass that changes nothing counts nothing.

To scrape them, see [Install: Metrics](../install.md#metrics). The design is in
[proposal 0007](../proposals/0007-operator-metrics.md).

## The six metrics

| Metric | Type | Labels | Meaning |
| --- | --- | --- | --- |
| `osrm_deployment_condition` | gauge | `namespace`, `name`, `type`, `status`, `reason` | `1` for the current status and reason of each OSRMDeployment condition. |
| `osrm_deployment_swaps_total` | counter | `namespace`, `name`, `result` | Dataset swaps that ended. `result` is `completed` or `reverted`. |
| `osrm_deployment_upstream_checks_total` | counter | `namespace`, `name`, `result` | Upstream checks that ran. `result` is `succeeded` or `failed`. |
| `osrm_deployment_served_source_timestamp_seconds` | gauge | `namespace`, `name` | Source date of the served dataset, as a Unix time at 00:00 UTC. |
| `osrm_dataset_builds_total` | counter | `namespace`, `region`, `profile`, `reason` | Dataset builds that finished, by final `Ready` reason (`Succeeded` or a final failure reason). |
| `osrm_dataset_build_duration_seconds` | histogram | `namespace`, `region`, `profile`, `result` | Time from dataset creation to the end of its build. `result` is `succeeded` or `failed`. |

Notes:

- The counters start at 0 for every label value, so `increase()` sees the first event after a
  restart.
- The first dataset a deployment serves is not a swap. `swaps_total` counts only a served dataset
  that gave way to another.
- Each failed attempt of a swap counts once as `reverted`, retries included.
- The build duration includes the wait for a node and the snapshot, not only the compile Job. Its
  buckets go from 1 minute to 24 hours.
- The build metrics have no dataset name label, so the number of series stays bounded per region
  and profile.
- When an `OSRMDeployment` is deleted, its series are removed. The build counters stay.
- Prometheus adds its own `namespace` label to each scraped series, so the metrics' `namespace`
  label arrives as `exported_namespace`. To keep it as `namespace`, set `honorLabels: true` on the
  ServiceMonitor endpoint (`honor_labels: true` in a plain scrape config). The chart's
  ServiceMonitor does not set it. The expressions on this page assume `namespace`.

## Alerts to start with

| Alert | Expression |
| --- | --- |
| A swap with no retry left | `osrm_deployment_condition{type="DatasetUpToDate",reason="SwapFailed"} == 1` |
| Not ready | `max by (namespace, name) (osrm_deployment_condition{type="Ready",status="False"}) == 1` for some minutes (the `max` keeps the alert firing when the reason changes) |
| A forgotten pin | `osrm_deployment_condition{type="UpstreamTracking",reason="Pinned"} == 1` for longer than a rollback should last |
| Each failed swap attempt (graph, not page) | `increase(osrm_deployment_swaps_total{result="reverted"}[1d])` |
| A build failed | `increase(osrm_dataset_builds_total{reason!="Succeeded"}[1h]) > 0` |
| Old data | see below |

Old data, leaving out regions scaled to zero on purpose:

```promql
(time() - osrm_deployment_served_source_timestamp_seconds) > 14 * 86400
  unless on (namespace, name)
  osrm_deployment_condition{type="Ready", reason="ScaledToZero"}
```

The thresholds are examples. Pick values that fit your schedule.

## What is not measured

`osrm-routed` has no metrics endpoint. Request rate and latency must come from in front of it:
your ingress, gateway or mesh.
