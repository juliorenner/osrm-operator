# Proposal 0012 — osrm-routed arguments: `spec.serving.args`

|                          |                                                                                              |
| ------------------------ | -------------------------------------------------------------------------------------------- |
| **Status**               | Adopted                                                                                      |
| **Authors**              | @juliorenner                                                                                 |
| **Created**              | 2026-12-29                                                                                   |
| **Supersedes (in part)** | `spec.serving.extraArgs` (shipped without a proposal; named in [proposal 0006](./0006-production-config-surface.md)) |
| **Tracking issue**       | none yet                                                                                     |

> This is the design of record for what the operator passes to `osrm-routed` as arguments. It
> replaces `spec.serving.extraArgs`, a list of raw strings, with a typed block, and adds a thread
> count that follows the pod's CPU limit and a typed table size.

## Summary

- **New `spec.serving.args`** with `threads`, `maxTableSize` and `extra`. It **replaces `spec.serving.extraArgs`**,
  which is removed with no deprecation period (the API is `v1alpha1`).
- **`args.threads`** sets `--threads`. Unset, it is derived from the CPU limit: limit × 2, rounded
  up, at least 4. With no CPU limit above zero, no `--threads` is passed.
- **`args.maxTableSize`** sets `--max-table-size`. Unset, nothing is passed and OSRM's default of
  100 coordinates stays. No derivation.
- **`args.extra`** is a list of `{name, value}`. Each entry becomes one `--name=value` (or `--name`)
  token, in order. The operator never parses a raw argument string.
- **Names the operator sets or relies on are rejected at admission**, and so is any name
  `osrm-routed` would read as one of them: it reads `--thread` as `--threads`.
- An edit of `args` rolls the serving pods in place. It never rebuilds or swaps the dataset.
- No new condition, event, metric or RBAC verb.

## Table of contents

- [Motivation](#motivation)
- [Goals and non-goals](#goals-and-non-goals)
- [API](#api)
- [Rules](#rules)
- [Status and reporting](#status-and-reporting)
- [The reconcile pass](#the-reconcile-pass)
- [Contract](#contract)
- [Compatibility and rollout](#compatibility-and-rollout)
- [Alternatives considered](#alternatives-considered)
- [How comparable operators do it](#how-comparable-operators-do-it)
- [Impact on earlier proposals and the ADRs](#impact-on-earlier-proposals-and-the-adrs)
- [Open questions and future work](#open-questions-and-future-work)
- [Verification record](#verification-record)

## Motivation

- With no `--threads`, `osrm-routed` runs one thread per CPU of the **node**. It ignores the pod's
  CPU limit, and the count changes with the node type.
- Each thread costs memory. On a 22-CPU node a 2Gi pod was OOM-killed; with `--threads 10` it fit
  ([measured results](../operations/measured-results.md#heap)).
- `extraArgs` took raw strings. Guarding the operator's own flags meant matching every spelling
  (`--port`, `-p`, `--port=`), and a shortened name (`--algo`) still got through.

## Goals and non-goals

Goals:

- A thread count that follows the CPU limit, with no setting needed.
- A typed table size, the flag most matrix workloads need.
- A typed way to pass any other `osrm-routed` flag.
- Reject, at admission, every flag the operator sets or relies on.

Non-goals:

- The thread count of the build Job.
- Modelling every `osrm-routed` flag as its own field. The other request limits stay in `extra`.

## API

```yaml
spec:
  serving:
    args:
      threads: 6            # optional, minimum 1
      maxTableSize: 8000    # optional, minimum 1
      extra:                # flags the API does not model, passed in order
        - name: max-matching-size
          value: "1000"     # optional: a flag without a value
```

| Field | Rule | Rejected examples | Accepted examples |
| --- | --- | --- | --- |
| `args.threads` | integer, minimum 1 | `0`, `-1` | `1`, `6`, `64` |
| `args.maxTableSize` | integer, minimum 1 | `0`, `-1` | `8000`, unset |
| `args.extra` | at most 32 entries | 33 entries | `[]`, 32 entries |
| `extra[].name` | required, 1 to 64 characters, `^[a-z][a-z0-9-]*$` | `--max-matching-size`, `max_matching_size`, `memory_file`, `Max`, `1max`, 65 characters | `max-matching-size`, `verbosity`, 64 characters |
| `extra[].name` | not a managed name, nor a name `osrm-routed` would read as one (table below) | `threads`, `thread`, `t`, `max-table-size`, `max-ta`, `algo`, `memory`, `vers` | the six other `max-*` limits, `keepalive-timeout`, `disable-feature-dataset` (also twice) |
| `extra[].value` | optional, 1 to 256 characters | `""`, 257 characters | `"8000"`, `"-1.0"`, unset |

Managed names. Each group is one CEL rule on the item, with its own message:

| Names | Why | Message ends with |
| --- | --- | --- |
| `threads` | set by the operator (`args.threads`) | `set spec.serving.args.threads instead` |
| `max-table-size`, and its starts from `max-ta` on | set by the operator (`args.maxTableSize`). Its shorter starts (`max-t`, `max-`) also start other limit flags, which stay accepted | `set spec.serving.args.maxTableSize instead` |
| `algorithm` | set by the operator, from the dataset | `set spec.dataset.algorithm` |
| `mmap`, and the start of `memory_file` | set by the operator (`loadMode`). `memory_file` is an old name for `mmap`; the whole name already fails the pattern (underscore), so the rule only adds its starts, such as `memory` | `set spec.serving.loadMode` |
| `shared-memory`, `dataset-name` | not supported: each pod loads its own copy | `each serving pod loads its own copy of the dataset` |
| `port`, `ip` | relied on: the Service and the probes use the defaults | `the Service and the probes rely on their defaults` |
| `base` | set by the operator: the dataset path | `the operator sets the dataset path` |
| `trial`, `help`, `version` | they stop `osrm-routed` before it serves | `they stop osrm-routed before it serves` |

`osrm-routed` parses flags with Boost.Program_options, which accepts an unambiguous start of a long
name (`--vers` prints the version). So each rule is `!'<name>'.startsWith(self.name)`.

`max-table-size` is the exception. The six other limit flags (`max-viaroute-size`, `max-trip-size`,
`max-matching-size`, `max-nearest-size`, `max-alternatives`, `max-matching-radius`) share `max-`,
and `max-trip-size` shares `max-t`. A start that matches more than one flag is ambiguous, and
`osrm-routed` refuses it itself (`option '--max-t=8000' is ambiguous and matches '--max-table-size',
and '--max-trip-size'`). So the rule is
`!(self.name.startsWith('max-ta') && 'max-table-size'.startsWith(self.name))`: it rejects
`max-ta` to `max-table-size`, the starts that read as `max-table-size` alone.

## Rules

| # | Rule | Where | Pinned by |
| --- | --- | --- | --- |
| 1 | `args.threads: N` gives `--threads N` | `serving.threadsArgs` | `TestThreadsArgs` |
| 2 | `threads` unset, CPU limit set: `--threads` = limit × 2, rounded up, at least 4 | `serving.threadsForCPULimit` | `TestThreadsArgs` |
| 3 | `threads` unset, no CPU limit (or a limit of 0): no `--threads` | `serving.servingCPULimit` | `TestThreadsArgs` |
| 3a | `args.maxTableSize: N` gives `--max-table-size N`; unset, nothing | `serving.maxTableSizeArgs` | `TestMaxTableSizeArgs` |
| 4 | Each `extra` entry is one token, `--name=value` or `--name`, in order | `serving.extraFlags` | `TestExtraFlags` |
| 5 | Order: `osrm-routed`, extra, `--threads`, `--max-table-size`, `--algorithm`, `--mmap=true`, dataset path | `serving.servingCommand` | `TestBuildServingDeploymentCommand` |
| 6 | Each of the four flags the code renders (`--threads`, `--max-table-size`, `--algorithm`, `--mmap`) has an admission rule on `extra`. A drift guard; the names the operator only relies on are pinned by envtest | the CRD | `TestExtraArgRulesRejectEveryOperatorFlag` |
| 7 | An edit of `args`, or of the CPU limit, that changes the command rolls the serving pods; no rebuild, no swap | Kubernetes, the normal serving apply | Kind, runbook section 4l |

Derivation (rule 2), ratio 2, floor 4:

| CPU limit | `--threads` |
| --- | --- |
| `250m` | 4 (0.5, floor) |
| `1250m` | 4 (2.5 → 3, floor) |
| `2` | 4 |
| `2500m` | 5 |
| `3` | 6 |
| `96` | 192 |
| unset or `0` | no flag (OSRM uses the node's CPU count) |

Why more threads than CPUs: extra threads add concurrency, not throughput. A short request or a
health check does not wait behind a long table request. The cost of too many is memory.

Why the no-limit case passes nothing: without a limit the pod may use the whole node, which is what
OSRM's own default assumes. The operator has no better number. The CPU request is not used (see
[Alternatives](#alternatives-considered)).

Why `extra` goes first: `--disable-feature-dataset` takes several values. Placed last, it would
take the dataset path as one of them (seen: `osrm-routed --disable-feature-dataset=ROUTE_STEPS
/x.osrm` fails with `Unknown feature dataset: /x.osrm`).

Why `--max-table-size` comes right after `--threads`: the typed flags sit together, after `extra`
(so a list flag there stops at them) and before the flags the operator always sets. Unset, each
renders nothing, so a spec with neither field and no CPU limit renders the command of before.

Repeated names. `extra` has no uniqueness rule. A list flag takes one entry per value. A repeated
single-value flag stops `osrm-routed` at start:
`option '--max-matching-size' cannot be specified more than once`.

## Status and reporting

No new condition, reason or event. A flag `osrm-routed` rejects crash-loops the new pod. The old
pods keep serving, and the rollout stalls as for any bad pod template (proposal 0003, 0010).

## The reconcile pass

No new step. Step 3 (serving) builds the command from the spec, as for `loadMode`.

```mermaid
flowchart LR
  E[args.extra] --> X["--name=value tokens"]
  M{args.maxTableSize set?} -- yes --> S["--max-table-size N"]
  M -- no --> Z[no --max-table-size]
  T{args.threads set?} -- yes --> N["--threads N"]
  T -- no --> L{CPU limit above 0?}
  L -- yes --> D["--threads ceil(limit x 2), at least 4"]
  L -- no --> O[no --threads]
  X --> C[osrm-routed command]
  N --> C
  D --> C
  O --> C
  S --> C
  Z --> C
```

## Contract

| # | Invariant |
| --- | --- |
| I-A1 | The operator never parses an argument string; every token it renders comes from a typed field |
| I-A2 | None of the four flags the operator renders, nor a start of it that reads as that flag alone, is accepted in `extra` (envtest; `TestExtraArgRulesRejectEveryOperatorFlag` guards the rules against drift) |
| I-A3 | A spec with no `threads`, no `maxTableSize`, no `extra` and no CPU limit renders the same command as before this proposal (`TestBuildServingDeploymentCommand`, row "defaults") |

Test rows:

| File | Tests |
| --- | --- |
| `internal/serving/args_test.go` | `TestThreadsArgs`, `TestMaxTableSizeArgs`, `TestExtraFlags` (with a repeated name), `TestExtraArgRulesRejectEveryOperatorFlag` |
| `api/v1alpha1/osrmdeployment_types_test.go` | the generated DeepCopy of the new types (the base of the controller's status patch): a copy shares no pointer or slice with the original; nil copies to nil |
| `internal/serving/pod_spec_test.go` | `TestBuildServingDeploymentCommand` (with rows for `maxTableSize` with and without `threads`) |
| `internal/controller/osrmdeployment_api_test.go` (envtest) | each managed name and a start of it rejected with its message (`memory_file` by the pattern; `max-table-size`, `max-table`, `max-ta`); malformed names, values and 33 entries rejected, each with its field path and message; `threads` and `maxTableSize` 0 and -1 rejected; a full `args` block, with a repeated name and the six other `max-*` limits in `extra`, round-trips and accepts an edit; a request with `extraArgs` and no field validation is stored without it |

## Compatibility and rollout

What the upgrade does, per deployment:

| Deployment has | Command changes? | Rolls once on upgrade? |
| --- | --- | --- |
| a CPU limit | yes, gains `--threads` | yes |
| `extraArgs` | yes, they are gone | yes |
| neither | no | no |

The thread count can go up. Before, with no `--threads`, it was the node's CPU count. With a CPU
limit it is now the limit × 2, at least 4: a limit above half the node's CPUs, or any CPU limit on a
node with fewer than 4 CPUs, gets more threads than before, and each thread costs memory. A `--threads` from `extraArgs` that is not moved to `args.threads` falls
back to the derived count, or to the node's CPU count with no CPU limit.

`extraArgs` once the new CRD is installed (Helm, Argo CD and Flux were not tried):

| Where it is | What happens |
| --- | --- |
| A deployment already stored | it reads back without `extraArgs` |
| A manifest, `kubectl apply` (strict, the default) | rejected: `strict decoding error: unknown field "spec.serving.extraArgs"` |
| A manifest, `--validate=ignore` or no field validation | accepted, `extraArgs` dropped silently |
| `args` under the old CRD | rejected or dropped the same way, so the move waits for the new CRD |

To move `extraArgs` with no window where pods run without them:

| Step | Do |
| --- | --- |
| 1 | List each deployment's `extraArgs` (`kubectl get osrmdeployments -A -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name} {.spec.serving.extraArgs}{"\n"}{end}'`); the API no longer shows them once the new CRD is in. Edit the source manifests now, but merge or sync them only at step 4; with GitOps, pause sync and self-heal for the manager from step 2 to step 5, and for these deployments from step 2 until you sync them at step 4. |
| 2 | Scale every manager that watches these deployments to 0: one per release, all sharing the CRD. |
| 3 | Apply the new `OSRMDeployment` CRD on its own: rendered from the new chart and applied with `--field-manager=helm` after a Helm install (as in proposal 0011; with `crd.enabled=false` the render is empty, so apply the CRD the way you manage it), or `kubectl apply --server-side -f` the CRD after an `install.yaml` install. |
| 4 | Set `spec.serving.args` on those deployments: `--threads` to `args.threads`, `--max-table-size` to `args.maxTableSize`, the rest to `args.extra`. Merge or sync the edited source manifests now. |
| 5 | Upgrade each release (`helm upgrade`, or the new `install.yaml`). It starts the manager again; each affected deployment rolls once. |

Without steps 2 and 4, the pods roll once without the arguments. Requests that need one fail until
`args` is set (with `--max-table-size` gone, a `/table` request over 100 coordinates gets
`TooBig`), and setting it rolls the pods again. This path was not run end to end; the `TooBig`
answer was seen with the flag removed.

| Upgrade path | Run on Kind? |
| --- | --- |
| `install.yaml` (`v0.6.0` release asset to the `v0.7.0` bundle), steps 1 to 5 | yes, also with `maxTableSize` |
| CRDs and manager from source (`make install`, `make deploy`), steps 1 to 5 | yes |
| Helm, steps 2, 3 and 5 | yes, with no deployment |
| Skipping steps 2 and 4 | no |
| Several releases sharing the CRD | no |

## Alternatives considered

| Alternative | Why not |
| --- | --- |
| Keep a raw string list and parse it | Parsing argv is fragile: `--port`, `-p`, `--port=`, `--por` all mean the same flag. A typed list makes each rule one name check |
| `max-table-size` as an `extra` entry, like the other limits | It is the one limit most matrix workloads raise, and the earlier spec used it as its example. A typed field gives it a minimum and a clear rejection in `extra`. The other limits may become flat fields under `args` later |
| Flat `spec.serving.threads` | Splits the `osrm-routed` arguments over two places. One `args` block holds every argument |
| Keep `extraArgs` deprecated for a release | Two fields that both feed the command, for an alpha API with few users. The owner chose a clean break |
| Derive threads from the CPU request when there is no limit | A request is a floor, not a ceiling: the pod may use far more, and the count would be too low under load. No flag keeps OSRM's own default |

## How comparable operators do it

| Operator | Field | A managed argument |
| --- | --- | --- |
| Prometheus Operator | `additionalArgs`, a list of `{name, value}` | the reconcile fails and an error is logged |
| Strimzi | `config` map on the Kafka resource | ignored, with a warning in the operator log |
| CloudNativePG | `postgresql.parameters` map | its fixed parameters are applied last, so a user value cannot override them |

This operator rejects at admission: the user sees the error on `kubectl apply`, not later in a log.

## Impact on earlier proposals and the ADRs

| Document | Change |
| --- | --- |
| Proposal 0006 | Two rows name the `extraArgs` validation; an amendment points here. The same flags stay rejected |
| ADR-0005 | None: shared memory and `hostIPC` stay out of reach |
| ADR-0011 | None: the command is part of the applied pod template, as before |
| ADR-0006 | None: no new RBAC |

## Open questions and future work

- **The ratio (2) and the floor (4) are provisional.** Not measured yet; a load test may change
  them. Each is one named constant in `internal/serving/args.go`.
- **`disable-feature-dataset` breaks the health check.** With either value the probe query fails
  (`DisabledDataset_NameData`), so the pod never becomes ready. It is accepted, not rejected; whether
  to reject it, or change the probe, is open.
- **A CPU limit from a namespace LimitRange** is not in the spec, so no `--threads` is passed. The
  operator does not read LimitRanges; set `threads` instead.
- **The other request limits** (`max-viaroute-size`, `max-trip-size`, `max-matching-size`,
  `max-nearest-size`, `max-alternatives`, `max-matching-radius`) stay in `extra`. Each may become a
  flat field under `args`, like `maxTableSize`, if users need it.
- **The build Job's thread count** is out of scope. The build tools also use every node CPU.

## Verification record

Kind (single node, 12 CPUs, Kubernetes v1.37.0), `europe/monaco`, osrm-backend v6.0.0, 2026-12-29.
Rows marked **(maxTableSize)** ran at `18f2ec7`, with the typed field. The others ran before it,
at `ea1a371`, when `max-table-size` was still an `extra` entry; their `--max-table-size=8000` is
that entry.

| Case | What happened | Result |
| --- | --- | --- |
| Shortened flag names | `osrm-routed --vers`, `--thread=4 --version`, `--algo=mld --version`, `--memory=/x --version` | all accepted (`v6.0.0`); `--threadz=4` is `unrecognised option` |
| Value form | `--max-matching-radius=-1.0` and the two-token form | both accepted |
| Stored `extraArgs`, new CRD | object created under the old CRD, then the new CRD applied | `spec.serving` reads back without `extraArgs` |
| `extraArgs` under the new CRD | `kubectl apply`; then `--validate=ignore` | rejected (`strict decoding error: unknown field "spec.serving.extraArgs"`); dropped silently |
| `args` under the old CRD | `kubectl apply`; then `--validate=ignore` | rejected (`unknown field "spec.serving.args"`); dropped silently |
| Upgrade, Helm path, steps 2, 3 and 5 (no OSRMDeployment) | `v0.6.0`'s chart (the base of this change) installed with Helm v4.3; manager scaled to 0; new CRD rendered and applied with `--field-manager=helm`; `helm upgrade` to the `v0.7.0` chart | no conflict; the upgrade sets the manager back to 1 replica |
| Comparable operators | Prometheus Operator API reference (`additionalArgs`), Strimzi "Configuring" guide (Kafka `config`), CloudNativePG `postgresql_conf.md` (fixed parameters) | as in the table above |
| Upgrade, steps 1 to 5 (from source) | `v0.6.0` operator built from source, serving `extraArgs: ["--max-table-size", "8000"]` with a CPU limit of 3 (`Threads: 12`, the node's CPUs); manager scaled to 0, new CRDs, `args.extra` set, then the `v0.7.0` operator | one new ReplicaSet; command `--max-table-size=8000 --threads 6`; log `Threads: 6`; no new dataset |
| Explicit threads | `args.threads: 16` on the 12-CPU node | `--threads 16`, log `Threads: 16`: no cap at the node's CPU count |
| No CPU limit | `args: null`, CPU limit removed | no `--threads`; log `Threads: 12`; a 120-coordinate `/table` gets `TooBig` |
| Extra flag | `args.extra` `max-table-size: 8000`, CPU limit `2500m` | `--max-table-size=8000 --threads 5`; the same `/table` request answers `Ok` |
| Each edit above | new ReplicaSet, old pod gone | one dataset and one compile pod throughout: no rebuild, no swap |
| Rejected at admission | extra `threads`, `algo`, `port`; name `--max-table-size`, `max_table_size`; `threads: 0` | each rejected with its message (server dry run) |
| Upgrade, `install.yaml`, steps 1 to 5 | `v0.6.0` release `install.yaml`, `extraArgs: ["--max-table-size", "8000", "--threads", "10"]`, CPU limit 3 (`Threads: 10`); step 1 (the earlier `custom-columns` form) listed `[--max-table-size 8000 --threads 10]`; manager scaled to 0, new CRD, `args` set, then the `v0.7.0` `install.yaml` with `kubectl apply -f` | no roll until step 5; the apply set the manager back to 1 replica; final command `--max-table-size=8000 --threads 10`, log `Threads: 10`, 120-coordinate `/table` `Ok`; one dataset, one compile pod |
| Repeated flags, parser | `--disable-feature-dataset=ROUTE_STEPS --disable-feature-dataset=ROUTE_GEOMETRY --version`; `--max-table-size=8000 --max-table-size=9000 --version` | the first parses (`v6.0.0`); the second fails: `option '--max-table-size' cannot be specified more than once` |
| Repeated flags, serving | `args.extra` with both `disable-feature-dataset` values, then `ROUTE_GEOMETRY` alone | both pods start, then fail the health check on every try (`DisabledDataset_NameData`); the old pod keeps serving. Whether both values apply could not be seen: each value alone already disables the names |
| RBAC | manager logs after both upgrades | no `forbidden` |
| Ambiguous starts, parser **(maxTableSize)** | `osrm-routed --max-table=8000 --version`, `--max-ta=8000`; `--max-t=8000`, `--max-=8000`, `--ma=8000` | the first two parse (`v6.0.0`); the others fail: `option '--max-t=8000' is ambiguous and matches '--max-table-size', and '--max-trip-size'`, and for `max-`, `max`, `ma` all seven `max-*` flags |
| Upgrade, `install.yaml`, steps 1 to 5 **(maxTableSize)** | `v0.6.0` release `install.yaml`, `extraArgs: ["--max-table-size", "8000", "--threads", "10"]`, CPU limit 3; step 1 listed `default/routing ["--max-table-size","8000","--threads","10"]`; manager scaled to 0; new CRD (`extraArgs` then read empty); at step 4 the edited manifest (`args: {threads: 10, maxTableSize: 8000}`) applied with strict `kubectl apply`; then the new `install.yaml` with `kubectl apply -f` | no roll until step 5; one roll after it; command `--threads 10 --max-table-size 8000`, log `Threads: 10`, 120-coordinate `/table` `Ok`; one dataset, one compile pod |
| Table size **(maxTableSize)** | `maxTableSize` removed, then set to `8000` | `--max-table-size` gone and the `/table` request gets `TooBig` (`Too many table coordinates`); back on the command and `Ok` |
| Extra names **(maxTableSize)** | server dry run of `extra` `max-table-size`, `max-table`, `max-ta`; `max-t` and the five other limits besides `max-matching-size`; `maxTableSize: 0` | the first three rejected: `name must not be max-table-size or a start of it from max-ta on: set spec.serving.args.maxTableSize instead`; the rest accepted; `0`: `should be greater than or equal to 1` |
| Sibling flag **(maxTableSize)** | `extra` `max-matching-size: 1000` | command `--max-matching-size=1000 --threads 10 --max-table-size 8000 --algorithm ch ...`; `/table` still `Ok`; no rebuild |
| RBAC **(maxTableSize)** | manager log at the end | no `forbidden` |
