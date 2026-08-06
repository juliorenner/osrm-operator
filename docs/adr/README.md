# Architecture Decision Records

Short records of the **binding technical decisions** this codebase commits to — the conventions an agent
(or human) should follow when extending the operator. Unlike the [proposals](../proposals/) (forward-looking
*designs*, reviewed before implementation) and the [learning notes](../learning/) (general Go/K8s patterns),
each ADR documents a decision that is **already shipped** and explains *why*, so new work stays consistent
with it.

Read these before adding a controller, a generated resource, or an API field. If a change contradicts an
ADR, that's a signal to either follow the ADR or supersede it with a new one — not to quietly diverge.

| #                                                   | Title                                          | Status   |
| --------------------------------------------------- | ---------------------------------------------- | -------- |
| [0001](./0001-status-and-reconcile-conventions.md)  | Status & reconcile conventions                 | Accepted |
| [0002](./0002-domain-handler-package-decomposition.md) | Domain-handler package decomposition        | Accepted |
| [0003](./0003-immutable-one-shot-dataset.md)        | OSRMDataset is an immutable, one-shot build     | Accepted |
| [0004](./0004-job-failure-semantics.md)             | Job failure semantics: permanent vs transient  | Accepted |
| [0005](./0005-pod-security-baseline.md)             | Pod security baseline for generated workloads   | Accepted |
| [0006](./0006-rbac-least-privilege.md)              | RBAC least privilege                            | Accepted |
| [0007](./0007-verification-and-static-analysis.md)  | Verification & static analysis                  | Accepted |
| [0008](./0008-no-admission-webhooks.md)             | No admission webhooks; validate with CRD + CEL  | Accepted |
| [0009](./0009-idempotency-and-drift.md)             | Idempotency & drift policy                       | Accepted |
| [0010](./0010-lifecycle-and-cleanup.md)             | Lifecycle & cleanup: owner-ref GC, no finalizers | Accepted |

## Adding an ADR

Copy [`template.md`](./template.md) to the next number, fill it in, and add a row above. Keep it short —
Context / Decision / Consequences / References. A decision that changes an existing ADR should **supersede**
it (set the old one's status to `Superseded by NNNN` rather than editing it away).

For the concrete steps to test a change locally, see [../local-testing.md](../local-testing.md).
