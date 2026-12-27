# Autoscale and set a disruption budget

Both are optional blocks under `spec.serving`. The operator creates a HorizontalPodAutoscaler and a
PodDisruptionBudget with the name of the `OSRMDeployment`, and deletes them when you remove the block.

The design is in [proposal 0006](../proposals/0006-production-config-surface.md).

## Autoscaling

```yaml
spec:
  serving:
    replicas: 2
    resources:
      requests: {cpu: 500m}          # required with autoscaling
    autoscaling:
      minReplicas: 2
      maxReplicas: 6
      targetCPUUtilizationPercentage: 60   # default 60
```

| Rule | Why |
| --- | --- |
| `resources.requests.cpu` must be set and above zero | The target is a percentage of that request. |
| `replicas` must not be above `maxReplicas` | The autoscaler would scale back down, and each extra pod would restore a disk for nothing. |
| `maxReplicas` must not be below `minReplicas` | |

The autoscaler reads pod CPU from the resource metrics API, which
[metrics-server](https://github.com/kubernetes-sigs/metrics-server) usually provides. Without it,
`kubectl get hpa` shows the CPU target as `<unknown>` and the autoscaler cannot scale on CPU. Kind has no
metrics-server by default.

How it scales:

- On **CPU only**. Memory follows the dataset, not the request rate, so more pods do not lower the
  memory of one pod.
- It targets the `OSRMDeployment` through its scale subresource. So it writes
  `spec.serving.replicas`, and `replicas` stays the live count.
- **Slow in both directions:**

| Direction | Stabilization window | Step |
| --- | --- | --- |
| Up | 2 minutes | At most 1 pod every 10 minutes |
| Down | 30 minutes | At most 1 pod every 10 minutes |

A new pod restores a disk and loads the data, so it is slow and costly to add. Restores from one
snapshot can also be rate-limited by the cloud
([Storage limits](../concepts/storage.md#limits-to-know)). These settings cannot be changed today.

Removing the `autoscaling` block deletes the autoscaler. The pod count stays where it last was.

!!! warning "Do not add a second autoscaler"
    Do not point your own HorizontalPodAutoscaler at the serving Deployment while `autoscaling` is
    set. Two autoscalers would select the same pods, and both stop with `AmbiguousSelector`. Scale
    with this block, or with your own autoscaler aimed at the `OSRMDeployment`, never both.

### If a GitOps tool applies the OSRMDeployment

Once `autoscaling` is set, the autoscaler owns `spec.serving.replicas`. A GitOps tool that applies
the value from Git again on each sync fights it: the count is pushed back, and the autoscaler
corrects it, 1 pod per 10 minutes, or at once up to `minReplicas` when the value from Git is below
it. Each pod it adds restores a disk.

Leave the field out of the sync. In Argo CD that takes `ignoreDifferences` on
`/spec/serving/replicas` and the `RespectIgnoreDifferences=true` sync option, so the field is
neither compared nor applied:

```yaml
# Argo CD Application: ignoreDifferences is spec.ignoreDifferences, the option is in
# spec.syncPolicy.syncOptions. Put the option anywhere else and it is ignored.
spec:
  ignoreDifferences:
    - group: osrm.juliorenner
      kind: OSRMDeployment
      jsonPointers: ["/spec/serving/replicas"]
  syncPolicy:
    syncOptions: ["RespectIgnoreDifferences=true"]
```

The annotation `argocd.argoproj.io/compare-options: IgnoreExtraneous` does not leave a field out.
It looks like it works, but it does not.

### Raise minReplicas in steps

When the pod count is below `minReplicas`, the autoscaler adds the missing pods at once, not 1 per
10 minutes. Raising `minReplicas` from 2 to 8 starts six restores of one snapshot together, which
the cloud may rate-limit ([Storage limits](../concepts/storage.md#limits-to-know)). Raise it a few
pods at a time.

## Disruption budget

```yaml
spec:
  serving:
    disruptionBudget:
      maxUnavailable: 1      # or minAvailable; a number or a percentage such as "25%"
```

It limits how many serving pods a voluntary disruption, such as a node drain, can take at once.
Without it, a drain may take every pod of the deployment together.

| Rule | Why |
| --- | --- |
| Set exactly one of `minAvailable` and `maxUnavailable` | The PodDisruptionBudget API rejects both. |
| `minAvailable` must be below the pod count floor: `autoscaling.minReplicas` when autoscaling is set, otherwise `replicas` | A budget that demands every pod blocks node drains for good. |
| `maxUnavailable` must not work out to zero pods | Same reason. |

A percentage is rounded up to whole pods first. With a floor of 4 pods, `minAvailable: "80%"` means 4
pods and is rejected; `"75%"` means 3 and is accepted.

At `replicas: 0` with no autoscaling, any `minAvailable` is accepted until the count rises.

The budget uses `unhealthyPodEvictionPolicy: AlwaysAllow`. A pod that is still loading its data is
not ready for a long time. Under the Kubernetes default, a drain could wait on such a pod. Pods that
serve stay protected either way.

## Conflicts

If an autoscaler or a budget with the generated name already exists and this `OSRMDeployment` does
not own it, the operator does not touch it. `Ready` turns `False` with reason `AutoscalerConflict`
or `DisruptionBudgetConflict`. Remove or rename the other object. The operator checks again every
5 minutes.

## Scheduling and resources

`spec.serving.nodeSelector`, `tolerations`, `affinity`, `priorityClassName` and `resources` are
described on [Serving pods](../concepts/serving-pods.md#placement). The compile pod has its own
settings in `spec.dataset.job`.
