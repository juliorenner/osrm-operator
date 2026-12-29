# Serving pods

The operator generates the serving Deployment. This page lists what it sets, so you know what to
expect from the pods.

## Network

| Item | Value |
| --- | --- |
| Container port | `5000` (`osrm-routed`) |
| Service | ClusterIP, named like the `OSRMDeployment`, port `80` to `5000` (`status.serviceName`) |
| Pod labels | `osrm.juliorenner/deployment: <name>` |

The Service is the end of the operator's job. To reach it from outside the cluster, add your own
Ingress, Gateway or mesh route that points at it
([ADR-0010](../adr/0010-exposure-stops-at-the-service.md)).

## Probes

All three probes call `GET /nearest/v1/healthz/0,0` on port 5000. It is a small nearest-point
query that only answers once the dataset is loaded.

| Probe | Period | Timeout | Failures | In effect |
| --- | --- | --- | --- | --- |
| Startup | 2 s | 1 s | 450 | 15 minutes to load the data. |
| Readiness | 10 s | 2 s | 3 | A pod that does not answer for about 30 s leaves the Service. |
| Liveness | 10 s | 5 s | 30 | A pod is restarted only after about 5 minutes of silence. |

- `osrm-routed` answers probes on its request threads, so a busy pod answers late. Readiness takes
  it out of the Service first; liveness waits much longer, because a restart means a full reload.
- Liveness and readiness start only after the startup probe passes.
- Each probe can be tuned in `spec.serving.probes.startup`, `readiness` and `liveness`, with
  `periodSeconds`, `timeoutSeconds` and `failureThreshold`. An unset field keeps its default. See
  [Give pods more time to start](../tasks/slow-start.md).
- How fast a pod loads depends on its disk class. See
  [Disk speed and pod start time](storage.md#disk-speed-and-pod-start-time).

## Rollouts

| Setting | Value | Why |
| --- | --- | --- |
| Strategy | `RollingUpdate`, `maxSurge: 1`, `maxUnavailable: 0` | Never lose serving capacity. One extra disk at a time. |
| `progressDeadlineSeconds` | 1200 (20 minutes) by default | The longest startup window (the longer of `periodSeconds` and `timeoutSeconds`, × `failureThreshold`) plus 5 minutes for scheduling, disk restore and image pull. It follows `spec.serving.probes.startup`. |
| `revisionHistoryLimit` | 0 | `kubectl rollout undo` could bring back a template whose snapshot is gone. Roll back with a spec edit instead ([Roll back](../tasks/rollback.md)). |

When a dataset swap passes the progress deadline, the operator points the pods back at the served
dataset ([Recover from a failed swap](../tasks/failed-swaps.md)).

## Shutdown

| Setting | Value |
| --- | --- |
| `preStop` | `sleep` for 10 s, to give the endpoint removal time to reach the proxies before the process stops. |
| `terminationGracePeriodSeconds` | 30 |

The `sleep` lifecycle action needs Kubernetes 1.30 or newer.

## Placement

| Field | Default |
| --- | --- |
| `spec.serving.affinity` | Unset: a soft rule (weight 100) spreads the pods of one deployment across hosts (`kubernetes.io/hostname`). |
| `spec.serving.nodeSelector`, `tolerations` | Unset. |
| `spec.serving.priorityClassName` | Unset. The PriorityClass must exist, or the pod is rejected. |

- The default spread rule is soft on purpose: a hard rule would block every swap, because the surge
  pod needs a host while the old pods still hold theirs.
- It spreads across hosts, not zones, because the operator cannot assume the cluster has more than
  one zone. For zones, set your own `podAntiAffinity`. It replaces the default rule. An empty
  `podAntiAffinity: {}` removes the default rule.
- Setting only `nodeAffinity` keeps the default spread rule.

## Resources

`spec.serving.resources` sets CPU and memory requests and limits. With no resources set, the pods
run with no requests or limits.

In `heap` mode `osrm-routed` loads the whole dataset into memory, so set `limits.memory` above the
dataset's size in memory. A tight limit means OOM-killed pods.

## Threads

`osrm-routed` answers requests on a pool of threads. The operator sets its size with `--threads`:

| Spec | `--threads` |
| --- | --- |
| `spec.serving.args.threads: N` | `N` |
| No `threads`, a CPU limit (`resources.limits.cpu`) above zero | the CPU limit × 2, rounded up, at least 4. Limit `250m` gives 4, `2500m` gives 5, `3` gives 6. |
| No `threads`, no CPU limit, or a limit of `0` | not passed. `osrm-routed` then runs one thread per CPU of the **node**. |

- **Why more threads than CPUs.** Extra threads add concurrency, not throughput. A short request
  or a health check does not wait behind a long `/table` request.
- **The cost is memory.** On a 22-CPU node with no thread count, a 2Gi pod was OOM-killed; with
  `--threads 10` it fit ([Measured results](../operations/measured-results.md#heap)).
- **With no CPU limit** the count follows the node, not the pod. It changes when the pod lands on a
  bigger or smaller node. Set a CPU limit or `threads` to make it fixed.
- **A CPU limit set by the namespace** (a default from a LimitRange) is not in the spec, so the
  operator does not see it and passes no `--threads`. Set `threads` in that case.
- The ratio 2 and the floor 4 are not measured yet; a load test may change them.
- An edit of `threads`, or of the CPU limit, rolls the serving pods. It never rebuilds or swaps
  the dataset.

## Security

Every serving pod runs as user and group `65532`, non-root, with the `RuntimeDefault` seccomp
profile. The container drops all capabilities, cannot escalate privileges, and has a read-only root
filesystem. The data volume is mounted read-only. See
[ADR-0005](../adr/0005-pod-security-baseline.md).
