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
- **Adding a client call ⇒ add the matching verb** (and removing the last caller of a verb ⇒ drop it). Events
  specifically need `events.k8s.io` (the recorder writes there), not just the core group.

Known scaffold leftovers that don't yet meet this rule (an unused `finalizers` grant; the stub
`OSRMDeployment`'s full-CRUD markers) are tracked in [issue #13](https://github.com/juliorenner/osrm-operator/issues/13),
not enumerated here.

## Consequences

- The operator ships with least privilege; a reviewer can read the markers as an accurate capability list.
- There's a maintenance coupling: a new client call with no matching marker fails at runtime with `forbidden`
  — caught by the Kind verification step (ADR-0007), not by unit tests.
- Leader-election still needs core `""` events (controller-runtime writes them), so that grant stays.

## References

- `internal/controller/osrmdataset_controller.go` (`+kubebuilder:rbac` markers) → `config/rbac/role.yaml`.
- PR #9 (RBAC trim), PR #10 (`events.k8s.io` grant for the recorder).
