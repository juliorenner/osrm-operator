# ADR-0004 — Job failure semantics: permanent vs transient

|            |          |
| ---------- | -------- |
| **Status** | Accepted |
| **Date**   | 2026-08-05 |

## Context

The compile Job can fail two very different ways. Some failures are **permanent** — the dated extract from
Geofabrik (the OSM data provider) doesn't exist (HTTP 404), so no retry will ever succeed. Others are **transient** — a 5xx, a network
blip, an OOM — where a retry might succeed. Treating them the same is wrong in both directions: retrying a 404
wastes a full `backoffLimit` and delays the terminal signal, while giving up on a transient blip fails a
build that would have worked. We also need the controller to *tell them apart* and to not silently recompile a
terminal failure after the Job's TTL deletes it.

## Decision

- **The script distinguishes the cases by exit code.** The download step (an initContainer, see ADR-0005)
  reads the real HTTP status: a definitive **404 → a dedicated exit code (`sourceNotFoundExitCode`, 44)**; any
  other failure exits non-zero *without* that code.
- **`PodFailurePolicy` fails fast on the permanent case.** A `FailJob` rule matches exactly the dedicated exit
  code (on the download container), so a 404 fails the Job immediately. Everything else falls through to
  `backoffLimit` and is **retried as transient**. An `Ignore` rule keeps involuntary disruption
  (preemption/drain) from counting against `backoffLimit`.
- **The controller detects it via the Job condition.** `jobPhase` maps a `Failed` condition with
  `Reason == batchv1.JobReasonPodFailurePolicy` to a distinct `JobSourceNotFound` phase → `Ready=False /
  Reason=SourceNotFound`; a generic failure (`BackoffLimitExceeded`) maps to `CompileJobFailed`.
- **Terminal failures set `Finished=True`.** `SourceNotFound`, `CompileJobFailed`, and `SnapshotFailed` are
  terminal (ADR-0001), so the short-circuit prevents a TTL-expired Job from re-triggering a recompile. No
  automatic controller-level retry of a terminal failure — recovery is delete + recreate (ADR-0003).
- **Compile-Job tuning knobs** (`internal/compiler/utils.go`), chosen for a long, one-shot batch build:
  `backoffLimit=3` (bounded pod retries for the transient case); `TTLSecondsAfterFinished=604800` (keep a
  finished Job ~7 days for post-mortem before GC — note the interaction with terminal short-circuit in
  ADR-0001); `activeDeadlineSeconds=86400` (24h cap; a continent-scale compile can run for hours);
  and the pod annotation `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` so the autoscaler won't
  evict a multi-hour compile. `resources` requests/limits are deliberately unset for now (baselined in
  kube-linter, ADR-0007).

## Consequences

- A 404 is reported precisely and terminally in one Job attempt; a transient 5xx is retried by the Job's own
  `backoffLimit` without extra controller logic.
- This pattern generalizes: any Job the operator runs should encode "permanent vs transient" as distinct exit
  codes + a `PodFailurePolicy`, and map the resulting condition to a terminal-vs-retryable reason.
- The distinction is only as precise as the script's exit codes — extend the script (not the controller) to
  classify new permanent failures.

## References

- `internal/compiler/kubernetes.go` (`PodFailurePolicy`), `internal/compiler/utils.go`
  (`sourceNotFoundExitCode`, download script), `internal/compiler/handler.go` (`jobPhase`).
- PRs #8 (SourceNotFound), #10 (precise 404 detection).
