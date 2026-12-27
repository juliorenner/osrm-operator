# Give pods more time to start

A new serving pod restores its disk and loads the dataset. The startup probe gives it 15 minutes by
default. A pod that has not answered by then is restarted, and the load starts again from zero. So
a region that needs longer than 15 minutes to load never becomes ready. Raise the limit.

The probe fields are on `main` and come with the next release. In `v0.4.0` the probes are fixed:
40 minutes to start, a 45-minute progress deadline.

## Raise the startup limit

```yaml
spec:
  serving:
    probes:
      startup:
        failureThreshold: 1800   # 2 s x 1800 = 60 minutes to load
```

| Setting | Default | Effect |
| --- | --- | --- |
| `startup.periodSeconds` | 2 | Time between checks. |
| `startup.timeoutSeconds` | 1 | How long one check waits. A longer value only stretches checks that hang, as they can in `mmap` mode. In `heap` mode the port is closed while the data loads, so each check fails at once. |
| `startup.failureThreshold` | 450 | Failed checks before a restart. The startup window is `periodSeconds` × `failureThreshold`. |

- Prefer raising `failureThreshold`. Keep the short period: a loaded pod is then noticed within
  seconds.
- The progress deadline follows: the longer of `periodSeconds` and `timeoutSeconds`, ×
  `failureThreshold`, plus 5 minutes. In the example: 65 minutes.
- The longer of `periodSeconds` and `timeoutSeconds`, × `failureThreshold`, must be at most
  24 hours.
- The edit rolls every serving pod once. Each new pod loads the dataset again. No rebuild and no
  dataset swap.

`readiness` and `liveness` take the same three fields. Their defaults are in
[Serving pods](../concepts/serving-pods.md#probes).

## Upgrading to the release with these fields

The default startup window drops from 40 to 15 minutes, and the startup probe is part of the pod
template. So the upgrade rolls every serving pod of every `OSRMDeployment` that keeps the default,
once. Old pods keep serving during the roll.

| Your region loads in | Before you upgrade |
| --- | --- |
| Under 15 minutes | Nothing. Expect one roll. |
| Over 15 minutes, or you want no roll | Apply the new CRD on its own, set `startup.failureThreshold: 1200` (the old 40-minute window, the exact old template), then upgrade the operator. Nothing rolls. |

The exact commands, for a kustomize install and for Helm, are in
[proposal 0011](../proposals/0011-serving-probes.md#compatibility-and-rollout).
