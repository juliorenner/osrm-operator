# ADR-0012 — Code readability conventions for agent-authored code

|            |            |
| ---------- | ---------- |
| **Status** | Accepted   |
| **Date**   | 2026-08-31 |

## Context

Most code in this repository is written and reviewed with AI agents in the loop. Agents navigate by
search and read files in bounded chunks, so readability properties that are nice-to-have for humans are
*functional* for agents: a poorly named symbol costs a human a few seconds, but costs an agent a round of
irrelevant search results; an oversized file doesn't fit one read call; a missing "why" comment makes an
agent re-derive (or worse, undo) a deliberate decision. Clean Code (Robert C. Martin) and the SOLID
principles carry most of what we want, but need adaptation — dogmatic OO patterns are not idiomatic Go,
and some 2000s-era advice ("comments are a smell") inverts for agents. Agent-specific guidance follows
[Clean Code for AI Agents](https://akitaonrails.com/en/2026/04/20/clean-code-for-ai-agents/).

Several existing ADRs already encode instances of these principles: ADR-0002's per-domain handler
packages are the Single Responsibility Principle applied to package layout; ADR-0006's generated RBAC
keeps a single source of truth. This ADR names the general conventions so reviews can cite one place.

## Decision

New and modified code follows these conventions, in priority order:

1. **Small, single-purpose units.** Functions do one thing and stay short enough to read in one pass
   (guideline, not gate: prefer < ~40 lines; extract when a function needs section comments). Files stay
   under ~500 lines; split by responsibility before they grow past it. Packages keep the ADR-0002 rule:
   one domain concern per package, `Handler` + thin `k8sHandler` + pure `Build*` functions.
2. **Greppable, unique names.** Names are specific enough that a project-wide search returns mostly
   relevant hits (`resolveServedDataset`, not `data` / `info` / `Manager`). One consistent term per
   concept across the codebase — no synonyms for the same thing.
3. **Comments carry *why*, never *what*.** State the constraint, invariant, or rejected alternative the
   code can't express — with provenance (ADR number, issue number, upstream bug link) when one exists.
   Delete comments that restate the code. Doc comments on exported symbols state intent, not mechanics.
   Exception: doc comments on `api/*_types.go` fields become the generated CRD's OpenAPI descriptions
   (`kubectl explain`), so they are user-facing API documentation — no repo-internal pointers there
   (no ADR numbers, issue links, or file paths); state the behavior and its reason in plain terms.
4. **Errors carry context.** Error messages include the offending value and the expectation
   (`fmt.Errorf("dataset %q: snapshot class %q not found", name, class)`), so a log line alone localizes
   the fault. Wrap with `%w` to preserve the chain.
5. **Flat control flow.** Guard clauses and early returns over nesting; aim for at most two indentation
   levels in a function body. A long `if/else` chain over states is a signal to extract a
   classification function with a named return type.
6. **SOLID, the Go way.** Single responsibility per unit (above); small consumer-defined interfaces at
   the point of use rather than large provider-side ones (interface segregation + dependency inversion —
   the existing `k8sHandler` seams are the template); extend behavior by adding functions/types rather
   than editing stable ones when practical (open/closed). Skip inheritance-flavored patterns that fight
   Go idiom; composition only.
7. **Dependencies are injected at construction** (`New(client, apiReader, …)`), never global — tests
   swap fakes without patching, matching the existing fake-client test conventions.
8. **Tests run headlessly.** `make test` needs no manual setup, seeding, or credentials. Every behavior
   change lands with a test the suite can run; table-driven tests preferred for breadth.
9. **Machine defaults for style.** `gofmt`/`make lint-fix` settle formatting; no hand-tuned style. Keep
   structured, key-value logging per the existing logging conventions (AGENTS.md).

Reviews (human or agent) may cite this ADR for readability findings instead of re-litigating the
principles each time.

## Consequences

- Reviews get shorter: "violates ADR-0012 §2" replaces a paragraph of justification, and agent code
  reviewers can check the numbered conventions mechanically.
- Some refactors become mandatory follow-ups: when a change pushes a file or function past the size
  guideline, the split lands with the change or as an immediate follow-up, not "eventually".
- The conventions apply to code the repo *writes*, not code it generates (`zz_generated.*`,
  `config/crd/bases/*` stay machine-owned per AGENTS.md).
- Existing code is not bulk-rewritten to comply; each touch brings the touched unit closer.

## Amendment (2026-11-25): a controller's size is ADR-0013's call, not §1's

§1 asks for functions short enough to read in one pass and files under ~500 lines. ADR-0013 §1 asks
for one file per controller and one linear `Reconcile` with numbered steps. The two pull against each
other, and for a controller ADR-0013 wins.

The shipped controllers are over §1's numbers by that design:

| File                                               | Lines | `Reconcile` |
| -------------------------------------------------- | ----- | ----------- |
| `internal/controller/osrmdeployment_controller.go` | 660   | 100 lines   |
| `internal/controller/osrmdataset_controller.go`    | 446   | 142 lines   |

Three rules settle it:

- A controller file and its `Reconcile` are sized by the steps of the pass. §1's line counts do not
  apply to them.
- A controller is kept small by moving a helper into the package that owns the concept
  (ADR-0013 §10), never by splitting the controller into a second file or into per-mode functions.
- **A reviewer does not file a file-size or function-length finding against a controller file.** The
  finding worth filing is "this helper belongs in `internal/<domain>`".

§1 holds everywhere else, the domain packages included.

## Amendment (2026-11-25): §1 points at ADR-0002 for the handler type name

§1 ends by quoting ADR-0002's package rule as "`Handler` + thin `k8sHandler` + pure `Build*`
functions". The quote has gone stale: ADR-0002's amendment of the same date names the exported type
`<Domain>Handler`, because six packages all exporting `Handler` would make the name answer nothing
when searched — which is §2's own rule.

§1 asks for the package *shape*. The type's name is ADR-0002's call, so read that clause as "the
domain handler + thin `k8sHandler` + pure `Build*` functions" and take the name from ADR-0002.
`k8sHandler` keeps its name: it is unexported, one per package, and a search for it is meant to
return every package's client seam.

## Amendment (2026-11-27): §1's file rule does not apply to test files

§1 asks for small, single-purpose files. Applied to tests, it split one code file's tests over many
files by topic, so a package folder showed far more test files than code files and was hard to read.

The rule for tests:

- **A code file has one test file.** The tests for `foo.go` live in `foo_test.go`, whatever their
  topic. §1's file size and split rules do not apply to test files.
- A test file that tests no single code file stays on its own: shared fixtures, and suite setup
  such as `suite_test.go`.
- The admission tests of a CRD kind live in one file, `<kind>_api_test.go`.

§1's rule for functions still applies inside test files.
