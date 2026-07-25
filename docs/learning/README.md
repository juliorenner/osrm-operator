# Learning journey

Notes captured while relearning Go and building this operator. Kept short on
purpose — one rule per line, tables over prose.

- **[go-fundamentals.md](./go-fundamentals.md)** — Go language deep dives.
- **[kubernetes-patterns.md](./kubernetes-patterns.md)** — Kubernetes / controller-runtime patterns.

New entries go at the top of each table (most recent first).

---

## Go language

| Topic | Takeaway | Details |
| --- | --- | --- |
| Method receivers: value vs pointer | Pick one receiver type per type; pointer for mutation/mutex/large or if any method needs it. Value receiver ≠ immutable type. | [→](./go-fundamentals.md#method-receivers-value-vs-pointer) |
| Pass by value vs pointer | Go always passes by value; pointers copy an address that points at shared data. | [→](./go-fundamentals.md#pass-by-value-vs-pointer) |
| Escape analysis | Address escapes the function → variable moves to heap. GC handles cleanup. | [→](./go-fundamentals.md#escape-analysis) |
| Address of a parameter | `&param` is safe. Intermediate `sc := s` is only needed for literals or pre-1.22 loop vars. | [→](./go-fundamentals.md#address-of-a-parameter) |
| Variadic vs slice | Variadic for inline calls; slice when caller has a collection. | [→](./go-fundamentals.md#variadic-vs-slice-parameters) |
| Table-driven tests | Struct slice + `t.Run`. Canonical Go test pattern. | [→](./go-fundamentals.md#table-driven-tests) |
| Error handling | `errors.New` for static; `fmt.Errorf` with `%w` for wrapping. Lowercase, no trailing punctuation. | [→](./go-fundamentals.md#error-handling) |
| Struct declaration | `type X struct { ... }`. Methods attach via receiver: `func (x *X) Foo()`. | [→](./go-fundamentals.md#struct-declaration) |
| Constructors | `NewX(deps) *X`. No `constructor` keyword. `MustX` for setup-time failures. | [→](./go-fundamentals.md#constructors) |
| `var` vs `:=` | `:=` in functions; `var` for zero values, explicit types, or package scope. | [→](./go-fundamentals.md#var-vs-shortdec) |
| Type aliases vs named types | `type A = B` = same type. `type A B` = distinct type with same shape. | [→](./go-fundamentals.md#type-aliases-vs-named-types) |
| `t.Errorf` vs `t.Fatalf` | Errorf continues; Fatalf stops. Fatalf for setup, Errorf for assertions. | [→](./go-fundamentals.md#terrorf-vs-tfatalf) |

## Kubernetes patterns

| Topic | Takeaway | Details |
| --- | --- | --- |
| `runtime.Scheme` | Registry mapping Go types to k8s GVKs. Populate with `AddToScheme`. | [→](./kubernetes-patterns.md#scheme) |
| Reconciler idempotency | GET-then-CREATE. Every helper must be safe to re-call. |  |
| Owner references | `controllerutil.SetControllerReference(parent, child, scheme)` for GC + `Owns()` watches. |  |
| `metav1.IsControlledBy` | Verify you own an existing resource before touching it. |  |
| `client.ObjectKey` == `types.NamespacedName` | Type alias — no conversion needed. |  |
| CRD required fields | `+required` + non-pointer type + no `omitempty`. Optional = pointer + `omitempty` + `+optional`. |  |
| CRD default markers | Values are JSON literals. Quote non-numbers (`"10Gi"`, `"file"`). |  |
| CEL immutable fields | `+kubebuilder:validation:XValidation:rule="self == oldSelf"`. Enforced at API server. |  |
| Structured logging | `logger.Error(err, "msg", "key", val)`. No printf format strings (`logcheck` lints this). |  |
| Reconcile deletion | Fetch → check `DeletionTimestamp.IsZero()` → run finalizer logic on non-zero. |  |

## Testing

| Topic | Takeaway |
| --- | --- |
| Ginkgo vs standard `testing` | Kubebuilder uses Ginkgo. Standard `testing` + table tests is idiomatic Go. Common split: Ginkgo for envtest, `testing` for pure helpers. |
| Test layers | Unit → envtest → E2E. Weight toward unit + envtest. |
| Same-package tests | `package foo` tests see unexported symbols. `package foo_test` sees only the public API. |
| Fake client | `sigs.k8s.io/controller-runtime/pkg/client/fake` — in-memory for reconciler tests. |

## Tooling & workflow

| Topic | Takeaway |
| --- | --- |
| `go mod tidy` | Syncs `go.sum` with imports. Fixes "missing go.sum entry" errors. |
| `make manifests generate` | Regenerate CRDs and DeepCopy after any type change. #1 cause of CI failures. |
| Kubebuilder markers | `+kubebuilder:*` comments drive CRD/RBAC/webhook generation. Broken syntax breaks `make manifests`. |
| Pre-push check | `make manifests generate fmt vet lint test` covers most CI failures. |
| Branch protection | GitHub Actions don't block merges by themselves — configure in Settings → Branches. |
