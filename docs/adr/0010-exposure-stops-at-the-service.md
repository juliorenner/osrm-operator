# ADR-0010 — Exposure stops at the Service

|            |          |
| ---------- | -------- |
| **Status** | Accepted |
| **Date**   | 2026-08-18 |

## Context

The internal deploy tool this operator replaces wired routing servers into a vendor-specific ingress
stack. Reproducing that would couple an open-source operator to one cluster's edge choices (ingress
controller, DNS, TLS tooling) and force every future serving feature to reason about exposure. The
question came up during OSRMDeployment planning: should the operator manage Ingress or Gateway API
resources for the servers it runs?

## Decision

- **The operator's exposure surface is a ClusterIP `Service` — full stop.** `OSRMDeployment` creates
  and owns the serving `Deployment` and its `Service` (`status.serviceName` names it); everything
  beyond that boundary is the user's platform: Ingress, Gateway API, service mesh, DNS, TLS,
  external load balancers. The owned set has since grown an autoscaler and a disruption budget
  (ADR-0011's amendment), neither of which exposes anything: this boundary is unchanged.
- **This is a permanent product boundary, not a v1 deferral.** No `spec.ingress`, `spec.gateway`, or
  exposure-shaped fields will be added later; a feature request for them is answered by this ADR.
  Users migrating from an ingress-coupled setup accept a one-time exposure re-wire outside the
  operator.

## Consequences

- The operator stays portable across clusters and clouds; no ingress-vendor coupling can creep into
  the API or the RBAC surface.
- Users own the edge: anything that selects the operator's Service (host rules, TLS, canary
  routing) lives in their own manifests and upgrades on their own cadence.
- Serving features (dataset swap, fallback, scaling) reason only about the objects the operator owns
  — the Deployment and Service, and the optional autoscaler and disruption budget — never about
  propagation to an edge layer.

## References

- `internal/serving/kubernetes.go` (`BuildServingService` — the boundary object).
- [Proposal 0003](../proposals/0003-osrmdeployment-api.md) — the OSRMDeployment API this scopes.
