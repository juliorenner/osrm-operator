# Go fundamentals

Go concepts encountered while building this operator. Each section:
one rule, one example, one table.

- [Pass by value vs pointer](#pass-by-value-vs-pointer)
- [Method receivers: value vs pointer](#method-receivers-value-vs-pointer)
- [Escape analysis](#escape-analysis)
- [Address of a parameter](#address-of-a-parameter)
- [Variadic vs slice parameters](#variadic-vs-slice-parameters)
- [Table-driven tests](#table-driven-tests)
- [Error handling](#error-handling)
- [Struct declaration](#struct-declaration)
- [Constructors](#constructors)
- [`var` vs `:=`](#var-vs-shortdec)
- [Type aliases vs named types](#type-aliases-vs-named-types)
- [`t.Errorf` vs `t.Fatalf`](#terrorf-vs-tfatalf)
- [Generics (type parameters)](#generics-type-parameters)

---

## Pass by value vs pointer

**Rule: Go always passes by value.** A "value" can be a pointer — copying a
pointer means both sides share the underlying data.

```go
func rename(u User)  { u.Name = "Bob" }     // caller unchanged
func rename(u *User) { u.Name = "Bob" }     // caller sees "Bob"
```

| Passed | Caller sees change? |
| --- | --- |
| `User` (value) | No — modifies copy |
| `*User` (pointer) | Yes — same underlying struct |
| `[]T` element write | Yes — shared backing array |
| `[]T` after `append` | Maybe — realloc creates new array |

**Rule of thumb:** small primitives → value. Structs and anything k8s →
pointer. Optional CRD fields → `*T` (nil distinguishes "unset").

---

## Method receivers: value vs pointer

The receiver follows the same copy rules as a parameter. `*T` shares the
struct; `T` operates on a copy.

```go
func (c *CompileHandler) Sync(...) error { ... }   // shares struct: can mutate, no copy
func (c CompileHandler) Name() string    { ... }   // copy: mutations to c are lost
```

**Rule: pick ONE receiver type for all methods of a type** — don't mix `*T`
and `T` across a type's method set.

| Receiver | Method gets | Use when |
| --- | --- | --- |
| `*T` (pointer) | the original | mutates receiver, holds a `sync.Mutex`, large struct, **or** any sibling method needs `*T` |
| `T` (value) | a copy | small immutable value types (`time.Time`, `Point{X, Y}`) |

**Immutability nuance:** a value receiver doesn't make the *type* immutable —
it only stops that method from mutating the *caller's* value. Not the reason
to choose it; consistency + the pointer triggers above are.

Dependency-holder handlers (client + scheme, built via `New` returning `*T`)
→ **pointer receiver**. Matches `StorageHandler` and `CompileHandler`.

---

## Escape analysis

**Rule:** if a variable's address escapes the function, the compiler moves
it to the heap. You never manage lifetimes.

```go
func f(s string) *string { return &s }   // s escapes → moved to heap
```

See it with `go build -gcflags '-m' ./...` → prints `moved to heap: s`.

Heap is more expensive than stack; matters only in hot paths.

---

## Address of a parameter

`&param` is legal and safe on function parameters — no ownership rules.

```go
StorageClassName: &storageClassName,      // idiomatic
StorageClassName: ptr.To("standard"),     // k8s convention (also works for literals)
```

**Intermediate variable (`sc := s; &sc`) is only needed for:**
- Literals (`&"foo"` doesn't compile).
- Snapshotting a specific value at a point in time.
- Pre-Go 1.22 loop variables (fixed since 1.22).

---

## Variadic vs slice parameters

```go
func f(items ...T)   // variadic
func f(items []T)    // slice
```

Same type inside the function. Different at the call site:

```go
f(a, b, c)                    // variadic: individual args
f([]T{a, b, c})               // slice: must construct
```

**Prefer variadic when** callers usually type values inline (few, per call).
**Prefer slice when** callers already have a collection.

Interop: pass a slice to a variadic function with `slice...`.

Rules:
- Only the last parameter can be variadic.
- Inside the function, `items` is `[]T`.
- Zero args → `nil` (not empty slice).

---

## Table-driven tests

The canonical Go test pattern:

```go
func TestFoo(t *testing.T) {
    tests := []struct {
        name    string
        input   T
        wantErr bool
    }{
        {"case 1", ..., false},
        {"case 2", ..., true},
    }

    for _, tt := range tests {
        t.Run(tt.name, func(t *testing.T) {
            err := Foo(tt.input)
            if (err != nil) != tt.wantErr {
                t.Errorf("got err=%v, want=%v", err, tt.wantErr)
            }
        })
    }
}
```

`t.Run(name, ...)` gives named subtests. `go test -run TestFoo/case_1` runs
one. Since Go 1.22, loop variables are per-iteration — no more `tt := tt`.

---

## Error handling

| Use | For |
| --- | --- |
| `errors.New("static message")` | No values interpolated |
| `fmt.Errorf("... %s ...", v)` | Message includes values |
| `fmt.Errorf("...: %w", err)` | Wrapping another error (preserves chain) |
| `errors.Is(err, sentinel)` | Check for a specific error, chain-aware |

**`%v` vs `%w`:** `%v` prints the message but breaks the chain. **Always
`%w`** when embedding another error.

**Style (staticcheck `ST1005`):** lowercase first letter, no trailing
punctuation, composable into longer sentences.

---

## Struct declaration

```go
type StorageHandler struct {
    client client.Client
    scheme *runtime.Scheme
}
```

- `struct` is a type kind, not a top-level keyword. Always `type Name struct { ... }`.
- Lowercase field = package-private. Uppercase = exported.
- Methods attach externally via a receiver:

```go
func (s *StorageHandler) Sync(...) error { ... }   // pointer receiver, like `this`
```

Prefer pointer receivers unless the type is small and value semantics are intentional.

---

## Constructors

No `constructor` keyword. Convention:

```go
func New(c client.Client, s *runtime.Scheme) *StorageHandler {
    return &StorageHandler{client: c, scheme: s}
}
```

- Named `NewX` (or just `New` if unambiguous within the package).
- Return `*X` for anything non-trivial.
- Take dependencies as parameters.

**`MustX` variant** — panics on setup-time failure. Use in tests and program
init only (`regexp.MustCompile`, `resource.MustParse`).

---

<a id="var-vs-shortdec"></a>

## `var` vs `:=`

```go
var x int = 10   // explicit type
var x = 10       // inferred
x := 10          // short form — function scope only
```

**Inside functions**, use `:=` unless you need:
- A zero value: `var pvc corev1.PersistentVolumeClaim`
- An explicit interface type: `var s Stringer = myStruct{}`

**At package scope**, `:=` isn't allowed — use `var` or `const`.

Location determines scope, not the keyword.

---

## Type aliases vs named types

```go
type A = B    // alias — A and B are the same type
type A B      // named type — A is distinct, same shape
```

**Alias example — `client.ObjectKey`:**

```go
type ObjectKey = types.NamespacedName   // same type, two names
```

So this is redundant:

```go
k.client.Get(ctx, types.NamespacedName{Name: key.Name, Namespace: key.Namespace}, pvc)
k.client.Get(ctx, key, pvc)   // just pass it
```

**Named type example — `StorageStrategy`:**

```go
type StorageStrategy string   // distinct from string; needs explicit conversion
```

Use named types for enums, validated strings, type-safety on primitives.

---

## `t.Errorf` vs `t.Fatalf`

| | Behavior | Use for |
| --- | --- | --- |
| `t.Errorf` | Marks failed, continues | Individual assertions |
| `t.Fatalf` | Marks failed, stops the test | Setup/prerequisite failures |

Pattern in table tests:

```go
err := doThing()
if (err != nil) != tt.wantErr {
    t.Fatalf(...)   // don't check message if err state is wrong
}
if tt.errMatch != "" && !strings.Contains(err.Error(), tt.errMatch) {
    t.Errorf(...)   // message check is independent
}
```

---

## Generics (type parameters)

**Rule: square brackets after a function name carry *type parameters* — types
passed as arguments. Nothing to do with lists or indexing.** Since Go 1.18.

```go
// Declaration: T is a type parameter; `any` is its constraint.
func fromApply[T any](ac any) (*T, error) {
	raw, err := json.Marshal(ac)
	if err != nil {
		return nil, err
	}
	obj := new(T) // allocate a zeroed T, get *T
	if err := json.Unmarshal(raw, obj); err != nil {
		return nil, err
	}
	return obj, nil
}

// Instantiation: the caller picks T per call site.
deploy, err := fromApply[appsv1.Deployment](desired) // *appsv1.Deployment
svc, err := fromApply[corev1.Service](svcApply)      // *corev1.Service
```

| Piece | Meaning |
| --- | --- |
| `[T any]` at the declaration | declares type parameter `T`; `any` = no restriction |
| stricter constraints | `[T comparable]`, `[T fmt.Stringer]`, interface unions |
| `fromApply[appsv1.Deployment](x)` | instantiates the function with `T = appsv1.Deployment` |
| `new(T)` | zero-value allocation of whatever `T` is; yields `*T` |
| brackets omitted at the call | allowed only when `T` is inferable from the arguments — not here, since `T` appears only in the return type |

Why here: one JSON round-trip converts *any* apply configuration to its typed
counterpart (`internal/serving/kubernetes.go`), instead of one hand-written
conversion function per resource type.
