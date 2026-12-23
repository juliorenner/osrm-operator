# ADR-0006 — RBAC least privilege

|            |          |
| ---------- | -------- |
| **Status** | Accepted |
| **Date**   | 2026-08-05 |

## Context

The kubebuilder scaffold grants broad RBAC by default — full CRUD on the operator's own CRs and on the
secondary resources it touches — most of which the controller never uses. The `ClusterRole` is generated from
`+kubebuilder:rbac` markers, so the granted permissions are whatever the markers say, regardless of what the
code actually calls.

## Decision

- **Markers grant only the verbs the controller actually calls.** Before adding/keeping a verb, confirm a
  matching client call exists. The authoritative, current set is the `+kubebuilder:rbac` markers on the
  controllers and the generated `config/rbac/role.yaml` — this ADR states the *rule*, not a snapshot of the
  verbs (that would drift).
- **Regenerate, don't hand-edit.** After changing markers, run `make manifests` to regenerate
  `config/rbac/role.yaml` (never edit the generated file — see `AGENTS.md`).
- **Verify empirically.** Deploy on Kind and exercise the happy + failure paths; the controller logs must show
  **zero** `forbidden` errors.
- **Adding a client call ⇒ add the matching verb** (and removing the last caller of a verb ⇒ drop it).
- **Two grants aren't backed by a direct client call but are still required** (don't "trim" them):
  `events.k8s.io` (the recorder — and leader election — write events there, not just the core group); and
  `osrmdatasets/finalizers` (`update`), which looks unused because we run no finalizer logic but is needed
  because `SetControllerReference` stamps children with `blockOwnerDeletion: true`, and the
  `OwnerReferencesPermissionEnforcement` admission plugin rejects creating such children unless the
  controller can `update` the owner's `finalizers` subresource.

The stub `OSRMDeployment` controller still carries the scaffold's full-CRUD markers; those get trimmed to
actual usage when it's implemented (tracked in [issue #13](https://github.com/juliorenner/osrm-operator/issues/13)).

## Consequences

- The operator ships with least privilege; a reviewer can read the markers as an accurate capability list.
- There's a maintenance coupling: a new client call with no matching marker fails at runtime with `forbidden`
  — caught by the Kind verification step (ADR-0007), not by unit tests.
- Leader-election still needs core `""` events (controller-runtime writes them), so that grant stays.

## Amendment (2026-12-03): one namespace, and the Helm chart

The Helm chart adds a second install path and a one-namespace mode (`watchNamespace`, the manager's
`--watch-namespace` flag). The rules above still hold. Three rules cover the new mode:

- **Same rules, narrower binding.** With `watchNamespace` set, the chart grants the generated rules
  as a Role and RoleBinding in that namespace, not a ClusterRole. The rules come from
  `config/rbac/role.yaml` through the chart scaffold, so markers stay the one source.
- **Cluster-scoped reads stay cluster-wide.** controller-runtime caches cluster-scoped kinds across
  the cluster even when the cache is scoped to one namespace. So the chart keeps a small ClusterRole,
  `cluster-reads`, for `storageclasses` and `volumesnapshotclasses` (`get`, `list`, `watch`). It is
  hand-written: when the markers change those two rules, change it too; `make chart-drift` fails
  until you do. The metrics auth ClusterRoles (token and access reviews) are cluster-scoped by
  nature and stay as they are in both modes.
- **Verify both modes.** The Kind check runs once cluster-wide and once with `watchNamespace`
  (`docs/local-testing.md` section 4g), and both must show zero `forbidden`.

## References

- `internal/controller/osrmdataset_controller.go` (`+kubebuilder:rbac` markers) → `config/rbac/role.yaml`.
- PR #9 (RBAC trim), PR #10 (`events.k8s.io` grant for the recorder).
