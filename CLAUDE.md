# CLAUDE.md

@AGENTS.md

## Project decisions

Before extending the operator, read the ADRs in [`docs/adr/`](./docs/adr/) (index:
[`docs/adr/README.md`](./docs/adr/README.md)) and follow them — they capture the status/reconcile,
package-layout, immutability, Job-failure, pod-security, and RBAC conventions this codebase commits to.

A proposal in [`docs/proposals/`](./docs/proposals/) is the design of record for an API change or a new
capability, not the plan. The implementation plan is a separate, more detailed artifact kept on the
tracking issue, never in the repo. The `osrm-slice` skill lists the artifacts and the gates between them.

### `metadata.generation` says that `.spec` changed, never what or why

`generation` moves on any write to `.spec`. It cannot name the field that changed, and an autoscaler
writing `spec.serving.replicas` through the scale subresource moves it with no human involved.

- Use it to gate a **retry**, where a spurious retry costs one wasted attempt.
- Never use it to infer **intent**, and never to decide whether to discard work.

Compare desired against actual state instead, or key on a condition whose existence is a documented
contract. `engineBumped` and `scheduleRemoved` in [`internal/upgrade/handler.go`](./internal/upgrade/handler.go)
are the two shapes; ADR-0001 covers the `observedGeneration` conventions they sit on.

## Verifying changes

Tests alone aren't enough — verify real behavior on a Kind cluster. The runbook is
[`docs/local-testing.md`](./docs/local-testing.md) (also available as the `verify-osrm-locally` skill).

Three rules when taking a PR to review-ready here, which override the general process:

- **A PR carries no test-cases section.** The layers in ADR-0007 plus the runbook *are* the test
  cases, and they run; prose scenarios would be a second copy that drifts out of date.
- **Local validation and exercising the shipped feature go through `verify-osrm-locally`**, which
  owns which cluster each job uses and how far to probe.
- **A PR that changes the API shows it before and after.** When a spec or status field, a
  condition or reason, a default or a validation rule changes, the body carries an `## API change`
  section: a short YAML snippet of the object before and one after, plus one line saying whether
  users must edit anything. A PR with no API change says so in one clause.

## Claude-specific reminders

- After editing `*_types.go` or any `+kubebuilder` marker, run `make manifests generate` (stale generated
  files are the #1 CI failure).
- Never commit the `newTag: dev` edit `make kind-deploy` makes to `config/manager/kustomization.yaml`, or the
  gitignored `dist/`.
- Definition of done: `make manifests generate fmt vet lint test` + `make kube-linter trivy-scan`.
- A CRD or RBAC change also needs the Helm chart regenerated (`make chart-drift` fails until it is; steps
  in [`charts/chart/README.md`](./charts/chart/README.md)). Any chart change bumps `version` in its `Chart.yaml`.
