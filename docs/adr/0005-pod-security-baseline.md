# ADR-0005 — Pod security baseline for operator-generated workloads

|            |          |
| ---------- | -------- |
| **Status** | Accepted |
| **Date**   | 2026-08-05 |

## Context

The operator generates workloads at runtime (the compile Job today; serving pods later). These run untrusted-
ish payloads (downloading and compiling third-party data) and must not be a soft target. The kubebuilder
scaffold hardens the *manager* pod but says nothing about pods the operator itself authors — and static
scanning (ADR-0007) flags them if they're unhardened. A concrete complication: the compile step needs an HTTP
client, but the osrm-backend image ships none, and installing one at runtime (`apt-get`) requires **root**.

## Decision

Every pod the operator generates runs to a restricted baseline:

- **Pod `securityContext`:** `runAsNonRoot: true`, a fixed non-root `runAsUser`/`runAsGroup`, `fsGroup` (so a
  shared PVC is group-writable across containers), `seccompProfile: RuntimeDefault`.
- **Container `securityContext`** (every container): `allowPrivilegeEscalation: false`, drop **all**
  capabilities, `readOnlyRootFilesystem: true`. Writes go to explicitly-mounted volumes only (the `/data`
  PVC); add a writable `emptyDir` (e.g. `/tmp`) *only* if a tool actually needs scratch space.
- **Privileged setup goes in an initContainer, not runtime root.** Anything that would need root (installing
  a tool) is done by an **initContainer with a purpose-fit non-root image** (e.g. `curlimages/curl` for the
  download) that writes into the shared volume; the main container installs nothing and runs non-root. This
  also makes builds more reproducible (no runtime `apt-get`).

## Consequences

- The operator's workloads satisfy the restricted Pod Security Standard's key controls and pass kube-linter.
- Splitting privileged setup into an initContainer changes the failure surface — e.g. the compile Job's
  `PodFailurePolicy` matches on the **initContainer** name (ADR-0004).
- `readOnlyRootFilesystem` can break tools that assume a writable `/` — validate on Kind and add a scoped
  `emptyDir` where genuinely needed (don't blanket-add writable mounts).
- New generated workloads (serving Deployment/pods) must adopt the same baseline; it's enforced by scanning
  the rendered manifests (ADR-0007), so a regression fails CI.

## References

- `internal/compiler/kubernetes.go` (`podSecurityContext`, `containerSecurityContext`, the download
  initContainer).
- PRs #10 (non-root + initContainer), #11 (readOnlyRootFilesystem, found by kube-linter).
