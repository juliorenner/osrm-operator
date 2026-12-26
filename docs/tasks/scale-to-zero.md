# Scale to zero

Set `replicas` to 0 to stop the serving pods and keep the data. Deleting the `OSRMDeployment` would
delete its datasets too, and a large region can take hours to build again.

```bash
kubectl scale osrmdeployment monaco --replicas=0   # pods go; the served dataset, its snapshot and history stay
kubectl scale osrmdeployment monaco --replicas=2   # serves the kept dataset again, no rebuild
```

Cleanup still runs at zero: datasets the deployment no longer needs, such as kept ones beyond
`spec.history.limit`, are deleted as they would be above zero.

`kubectl scale` works because the `OSRMDeployment` has a scale subresource on
`spec.serving.replicas`.

The design is in [proposal 0009](../proposals/0009-scale-to-zero.md).

## What happens at zero

| Situation | What happens |
| --- | --- |
| Status | `READY=True`, `REASON=ScaledToZero`, `REPLICAS=0`, as soon as the serving Deployment is at 0. The last pods may still be stopping. A serving Deployment the operator does not own still gives `READY=False DeploymentConflict`, and a deployment with no built dataset yet gives `READY=False DatasetNotReady`. |
| A build is running | It finishes. The pod template moves to it at zero. The scale-up starts its pods on it. |
| A dataset edit at zero | The new dataset builds at once, and the pod template moves to it. `DATASETUPTODATE` reads `True UpToDate` once it is built. `SERVING` keeps the old date until the scale-up. If the new dataset does not start then, no pod serves until you change the spec back. |
| Scaled to zero after a failed swap | The template stays on the served dataset. A pending retry waits for the scale-up. A retry already rolling out is cut short and not counted. |
| A new deployment created at 0 | It builds its first dataset, then waits. It serves once you scale it up. |
| Upstream schedule (tracking, no `sourceDate`) | No check runs at zero. A slot that came due at zero is checked on the scale-up. The pods start on the current dataset; a newer date then builds and swaps like any upgrade. |
| Autoscaler, disruption budget, Service | Applied as usual. The autoscaler stops at 0 and resumes once you scale up by hand. |

## Alerts at zero

At zero the served date does not move, so an alert on the age of the served data would fire for a
region you stopped on purpose. Leave those out:

```promql
(time() - osrm_deployment_served_source_timestamp_seconds) > 14 * 86400
  unless on (namespace, name)
  osrm_deployment_condition{type="Ready", reason="ScaledToZero"}
```
