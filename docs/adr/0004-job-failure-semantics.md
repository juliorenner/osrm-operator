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
- **`PodFailurePolicy` fails fast on the permanent cases.** Rules, in order (first match wins):
  1. `FailJob` on the download container's dedicated exit code — a 404 fails the Job immediately.
  2. `Ignore` on `DisruptionTarget` — involuntary disruption (preemption/drain) doesn't count against
     `backoffLimit`. Must precede the OOM rule: an evicted pod also exits 137.
  3. `FailJob` on the compile container's exit code 137 (OOMKilled) — **emitted only when the dataset spec
     sets `resources.limits.memory`**. Against the spec's own limit the OOM recurs on every retry (the spec
     is immutable, ADR-0003, so the rule is stable for the Job's life). Without a user limit the rule is
     deliberately omitted — do not "simplify" it to unconditional: a node-pressure kernel OOM stamps no
     `DisruptionTarget` condition, is environmental/transient, and a `backoffLimit` retry can succeed on a
     quieter node.

  Everything else falls through to `backoffLimit` and is **retried as transient**.
- **The controller attributes the failure from the newest failed pod.** Every fail-fast rule stamps the same
  `Reason == batchv1.JobReasonPodFailurePolicy` on the Job's `Failed` condition, so the handler lists the
  Job's pods (`job-name` label) and reads the most recently created failed pod's container termination
  states (retries leave older failed pods behind; the rule-triggering pod is always newest): download
  container at the dedicated exit code → `SourceNotFound`; compile container OOMKilled or exit 137 →
  `CompileOOMKilled` (message names `spec.job.resources.limits.memory`); no surviving/classifiable pod →
  generic `CompileJobFailed`. Generic failures relay the Job's own condition (e.g. `BackoffLimitExceeded`,
  `DeadlineExceeded`) into the dataset message.
- **Terminal failures set `Finished=True`.** `SourceNotFound`, `CompileJobFailed`, `CompileOOMKilled`, and
  `SnapshotFailed` are terminal (ADR-0001), so the short-circuit prevents a TTL-expired Job from
  re-triggering a recompile. No automatic controller-level retry of a terminal failure — recovery is
  delete + recreate (ADR-0003).
- **Compile-Job tuning knobs** (`internal/compiler/utils.go`), chosen for a long, one-shot batch build:
  `backoffLimit=3` (bounded pod retries for the transient case); `TTLSecondsAfterFinished=604800` (keep a
  finished Job ~7 days for post-mortem before GC — note the interaction with terminal short-circuit in
  ADR-0001); `activeDeadlineSeconds=86400` (24h cap; a continent-scale compile can run for hours);
  and the pod annotation `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` so the autoscaler won't
  evict a multi-hour compile. The compile container's `resources` come from the dataset's own
  `spec.job.resources` (unset leaves it unbounded); the download initContainer carries small fixed constants.

## Consequences

- A 404 is reported precisely and terminally in one Job attempt; a transient 5xx is retried by the Job's own
  `backoffLimit` without extra controller logic.
- This pattern generalizes: any Job the operator runs should encode "permanent vs transient" as distinct exit
  codes + a `PodFailurePolicy`, and map the resulting condition to a terminal-vs-retryable reason.
- The distinction is only as precise as the script's exit codes — extend the script (not the controller) to
  classify new permanent failures.

## Amendment (2026-12-27): a snapshot error is transient until a deadline

The Decision lists `SnapshotFailed` as terminal, and the code failed the build on the first
`status.error` a VolumeSnapshot reported. No ADR, no proposal and not PR #4, which added the
snapshot step, gives a reason for failing on the first error. Kubernetes
documents `status.error` as possibly transient: the snapshot controller keeps retrying and clears the
error once the snapshot is ready.

It failed a good build on a cluster whose VolumeSnapshotClass made the CSI driver build a disk image.
The driver's CreateSnapshot call blocked until the image was built. The call was retried after 5
minutes and collided with itself (`Aborted ... operation ... already exists`), so `status.error` was
set. The snapshot was `readyToUse` about two minutes later and the error was cleared. The dataset had
already failed for good.

So a snapshot error follows the same split as a Job failure:

| VolumeSnapshot | Outcome |
| --- | --- |
| `readyToUse: true`, error or not | Ready. A stale error is ignored. |
| Error, not ready, created less than 2 hours ago | Still `CreatingSnapshot`. The message shows the error text, when there is one. The build PVC is kept. |
| Error, not ready, created 2 hours ago or more | `SnapshotFailed`, terminal as before. The message relays the error text, when there is one. |
| No error, not ready | `CreatingSnapshot`, with no deadline (unchanged). |

- **The deadline is anchored on the VolumeSnapshot's `creationTimestamp`.** A manager restart does not
  reset it. ADR-0001's 2026-12-27 amendment covers the wake that fires it.
- **2 hours is generous on purpose.** One measured disk image of 25 GB took 6m36s; that one
  measurement is the only rate we have. The largest continent compiles to about 95 GiB, about 25
  minutes at that rate, so 2 hours is about 5 times the estimate. Extra time in the build phase costs
  little; a failed good build costs a whole rebuild.
- **The build PVC is kept while the snapshot can still become ready.** It is the only copy of the data.
  ADR-0009's delete runs only on `Ready` or on `SnapshotFailed`, as before.
- **Deleting and recreating the snapshot was rejected.** The snapshot controller already retries the
  same object, and this ADR keeps retries out of the controller: a second retry loop would only race
  the first.

`SnapshotFailed` stays terminal (`Finished=True`). Only when it is reached changes.

## References

- `internal/compiler/kubernetes.go` (`compilePodFailurePolicy`), `internal/compiler/utils.go`
  (`sourceNotFoundExitCode`, `oomKilledExitCode`, download script), `internal/compiler/handler.go`
  (`jobOutcome`, `attributePolicyFailure`).
- PRs #8 (SourceNotFound), #10 (precise 404 detection).
