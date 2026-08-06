# ADR-0008 — No admission webhooks; validate with CRD markers + CEL

|            |          |
| ---------- | -------- |
| **Status** | Accepted |
| **Date**   | 2026-08-06 |

## Context

CRD validation and defaulting can be done two ways: **admission webhooks** (a running webhook server the API
server calls out to) or **declarative CRD schema** — kubebuilder validation markers plus CEL
(`XValidation`). Webhooks are strictly more powerful (cross-field logic against live cluster state, external
lookups) but carry real operational cost: a TLS-served deployment, cert rotation, an extra API-server
round-trip on every write, and a failure mode where the operator being down blocks writes to the CRs.
Everything this operator needs to validate is either a single-field constraint or a whole-object
immutability rule.

## Decision

- **No admission webhooks.** All validation and defaulting is **declarative on the CRD**: `Pattern`, `Enum`,
  `default`, `Required`/optional markers, and `XValidation` (CEL) for cross-field/transition rules (e.g. the
  spec-level immutability rule, ADR-0003).
- `cmd/main.go` still constructs a `webhook.Server` (kubebuilder scaffold), but **nothing registers a
  webhook** — there is no `internal/webhook/` package and no `SetupWebhookWithManager` call. Treat that
  server as inert scaffolding, not a feature.
- **Reach for CEL before a webhook.** New validation should be expressed as a marker/CEL rule on the type. A
  webhook is justified only when a rule genuinely cannot be expressed declaratively (needs other objects or
  external state) — and that's a decision to record as a new ADR, not a quiet addition.

## Consequences

- Validation runs at the API server with no extra hop and no operator-availability coupling; there's no cert
  machinery to operate.
- Some checks are out of reach (anything needing cross-resource or live-state context) — accepted; the CRD is
  designed so its rules are self-contained.
- If a webhook ever becomes necessary, it's a deliberate architectural change (scaffold it with
  `kubebuilder create webhook`, add the `internal/webhook/` package, wire RBAC/certs) — supersede this ADR.

## References

- `api/v1alpha1/*_types.go` (validation markers + `XValidation`), `cmd/main.go` (the unused webhook server).
- Related: [ADR-0003](./0003-immutable-one-shot-dataset.md) (the CEL immutability rule).
