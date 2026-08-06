# ADR-0007 — Verification & static analysis

|            |          |
| ---------- | -------- |
| **Status** | Accepted |
| **Date**   | 2026-08-05 |

## Context

Unit tests only check what we thought to assert — they can't tell us what we're *missing*. Much of what this
operator produces (the compile Job, PVC, VolumeSnapshot) is built in Go at runtime and never exists as a
manifest on disk, so a manifest linter can't see it by default. And an operator's real behavior (a non-root
Job actually running, RBAC actually sufficient) isn't provable from tests against a fake client alone.

## Decision

Three complementary layers, each catching what the others can't:

- **Tests — assert known-good invariants, in two layers:**
  - **Package logic** (handlers, pure helpers) → table-driven standard `testing` with the controller-runtime
    fake client + `interceptor.Funcs` (to simulate API errors); same-package tests so they can reach
    unexported helpers. *New logic tests default here.*
  - **Controller wiring / API-server behavior** → **Ginkgo + Gomega on envtest** (`internal/controller/
    suite_test.go`, `*_controller_test.go`), and **`test/e2e/`** for full end-to-end. *New tests that need a
    real API server (defaulting, CEL validation, status subresource, watches) go here.* This is the
    Ginkgo/envtest estate `AGENTS.md` refers to — the two layers are complementary, not alternatives.
- **Static scanning — discover unknown gaps.**
  - **kube-linter** lints the rendered install bundle **and the controller-generated resources**. Because
    those are built in Go, a small `hack/render` tool calls the pure `Build*` funcs (ADR-0002) to emit them
    as YAML into `dist/generated`, which kube-linter then scans. This is what surfaced the missing
    `readOnlyRootFilesystem` (ADR-0005) — no unit test would have.
  - **trivy** scans Go dependencies (and for leaked secrets); `--ignore-unfixed` so it fails only on
    actionable (fixable) vulnerabilities.
  - Deliberate exceptions are **baselined with a documented reason** in `.kube-linter.yaml` (e.g. deferred
    compile-Job resources), never silently suppressed.
- **Kind e2e — verify real behavior.** Deploy to a Kind cluster (`make kind-deploy`) and exercise the actual
  flow — the happy path reaching `Succeeded` with the PVC reclaimed and snapshot ready, and the bad-date path
  reaching `SourceNotFound` — plus confirm zero RBAC `forbidden` errors. Tests are necessary but not
  sufficient; behavior is confirmed on a cluster.

## Consequences

- New generated resources should be added to `hack/render` so the linter sees them; new security/best-practice
  regressions fail CI instead of shipping.
- `make kube-linter` / `make trivy-scan` (and the `security.yml` workflow) are part of the definition of done,
  alongside `make manifests generate fmt vet lint test`.
- The concrete, copy-pasteable steps live in [../local-testing.md](../local-testing.md).

## References

- `.github/workflows/security.yml`, `.kube-linter.yaml`, `hack/render/`.
- `internal/*/*_test.go` (unit tests); [../local-testing.md](../local-testing.md) (Kind e2e runbook).
- PR #11 (kube-linter + trivy).
