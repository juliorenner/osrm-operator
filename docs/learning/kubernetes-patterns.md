# Kubernetes patterns

Kubernetes / controller-runtime concepts encountered while building this operator.

- [Scheme](#scheme)

---

## Scheme

A `runtime.Scheme` is a **registry mapping Go types to Kubernetes GVKs**
(GroupVersionKind — `apps/v1/Deployment`, `v1/Pod`, etc.).

The client needs it to:
1. Build API URLs from Go types.
2. Marshal/unmarshal JSON between the wire and Go structs.
3. Convert between versions of the same type.

**Populate it with `AddToScheme` calls** — one per API group:

```go
scheme := runtime.NewScheme()
_ = corev1.AddToScheme(scheme)              // core: Pod, PVC, Service, ...
_ = osrmv1alpha1.AddToScheme(scheme)        // your CRDs
```

**Production (`main.go`)** — register everything at startup:

```go
utilruntime.Must(clientgoscheme.AddToScheme(scheme))   // all core k8s types
utilruntime.Must(osrmv1alpha1.AddToScheme(scheme))     // custom types
```

**Tests** — register only what you use, to keep setup lean.

**Common failure:** `no kind is registered for the type X in scheme` = you
forgot to register the API group.
