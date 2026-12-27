# Give pods more time to start

A new serving pod restores its disk and loads the dataset. The startup probe gives it 15 minutes by
default. A pod that has not answered by then is restarted, and the load starts again from zero. So
a region that needs longer than 15 minutes to load never becomes ready. Raise the limit.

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

Upgrading from `v0.4.0` changes the default window and can roll the serving pods once: see
[Upgrading to `v0.5.0`](../install.md#upgrading-to-v050).
