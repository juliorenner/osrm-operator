# CLAUDE.md

@AGENTS.md

## Project decisions

Before extending the operator, read the ADRs in [`docs/adr/`](./docs/adr/) (index:
[`docs/adr/README.md`](./docs/adr/README.md)) and follow them — they capture the status/reconcile,
package-layout, immutability, Job-failure, pod-security, and RBAC conventions this codebase commits to.

## Verifying changes

Tests alone aren't enough — verify real behavior on a Kind cluster. The runbook is
[`docs/local-testing.md`](./docs/local-testing.md) (also available as the `verify-osrm-locally` skill).

## Claude-specific reminders

- After editing `*_types.go` or any `+kubebuilder` marker, run `make manifests generate` (stale generated
  files are the #1 CI failure).
- Never commit the `newTag: dev` edit `make kind-deploy` makes to `config/manager/kustomization.yaml`, or the
  gitignored `dist/`.
- Definition of done: `make manifests generate fmt vet lint test` + `make kube-linter trivy-scan`.
