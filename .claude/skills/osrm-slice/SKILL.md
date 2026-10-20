---
name: osrm-slice
description: >-
  Ship a feature slice of the osrm-operator the way this repo does it: a design proposal in
  docs/proposals/ when the API changes or a new capability appears, a detailed implementation plan on
  the Linear issue, then the code PR whose scenario table is pinned as tests before the code moves.
  Use when starting a slice or any feature that touches the OSRMDeployment or OSRMDataset API, a
  controller step, or a domain package. Defines the artifacts and the gates only; the planning method
  (brainstorm, plan, test-first execution) comes from whichever planning skill is active.
---

# Ship a slice of osrm-operator

Up to three layers, in this order. Each one is reviewed before the next starts.

| Layer | Where | What it is | Example |
| --- | --- | --- | --- |
| Proposal | `docs/proposals/NNNN-<slug>.md` | The design of record. Short. Only when needed. | `0005-scheduled-dataset-upgrade.md` |
| Plan | A comment on the slice's Linear issue | The implementation plan. Detailed. | Slice 7's tracking issue, first comment |
| Code | One PR, or a docs PR first | The implementation | #53 (with #50 as a docs preview) |

The proposal is not the plan. The proposal says what changes and why; the plan says how it is built
and tested. The plan is never committed to the repo (`docs/plans/` is gitignored on purpose).

## 1. Proposal, when the work needs one

A proposal is for an API change or a new high-level capability: a spec field, a new condition, an
upgrade mode, node scheduling, a routing algorithm. Refactors, fixes, and changes inside an existing
capability take no proposal; they cite the ADRs and the proposal that already covers them. Slice 3
shipped under proposal 0003; Slice 7 and Slice 4 each got their own.

The proposal may go up as its own docs PR when the design wants review before code is written
(#46 for 0004, #50 for 0005), or ride in the code PR when it is small or the design is settled.
Either way it enters as `Provisional` and flips to `Adopted` in the PR that ships the code.

Read `docs/proposals/README.md` and the latest two proposals for the shape. Then write
`docs/proposals/NNNN-<slug>.md` with these sections, in this order:

1. Header table: Status `Provisional (draft for discussion)`, Authors, Created, Supersedes (in part),
   Tracking issue.
2. One blockquote: this is the design of record for X; what earlier proposal promised it.
3. Summary (bullets), Table of contents, Motivation, Goals and non-goals.
4. API: a YAML example and a validation table (field, rule, rejected examples, accepted examples).
5. The rules of the feature as numbered one-line rules (edit classes, tick rules, invariants).
6. Status and reporting: conditions as a table of status, reason, meaning. Events are Warning only.
7. The reconcile pass: a mermaid flowchart of the new step and a state diagram of any new condition.
8. Contract: new invariants numbered after the existing ones, and a scenario table in the shape of
   PR #47 (situation, apply, Ready, DatasetUpToDate, new condition, event, requeue). Every row
   becomes a `TestDeploy*` test in the code PR.
9. Compatibility and rollout, Alternatives considered, Impact on earlier proposals and the ADRs,
   Open questions and future work, Verification record (what was checked live, when, result).

Rules:

- Every ADR in `docs/adr/` is binding. A scoped refinement that keeps the decision gets an
  `## Amendment (date):` section on that ADR in the code PR, in the style of ADR-0001 and ADR-0002.
  A change to the decision itself needs a new superseding ADR, with the old one marked
  `Superseded by NNNN`. Never diverge quietly.
- Verify every external claim before writing it down (upstream behavior, library behavior, API
  server validation). Record how in the Verification record. Mark anything unverified.
- Short sentences, plain words, tables over prose. The reader edits this file by hand.
- Add the index row to `docs/proposals/README.md`. A standalone docs PR takes the label `docs`.

## 2. Plan

Produce the implementation plan with the active planning skill, then post it as a comment on the
slice's Linear issue. Whatever the planning skill's format, the plan must carry:

- Units in dependency order, each with goal, files, approach, patterns to follow, test scenarios,
  verification. One unit is the docs and runbook work.
- The proposal's scenario table mapped to test names, written before the code moves.
- Key technical decisions with the rejected alternative and the reason. A decision the user made in
  conversation is marked as such and is not re-litigated during execution.
- The verification contract, verbatim:
  `make manifests generate fmt vet lint test` and `make kube-linter trivy-scan`, a `role.yaml`
  no-diff check when no new client call was added, and a Kind run of the new runbook section.
- Definition of done: the issue's DoD line, every ADR conformance row, no `.spec` write by the
  controller, no committed `newTag: dev` edit or `dist/`.

## 3. Code

- Cut the branch from a fresh `origin/main`. `main` moves while a slice is in flight; merge or rebase
  before review and again before opening the PR. Agent worktrees cut from the primary checkout, not
  from the feature branch: give workers only new, self-contained files.
- Follow ADR-0012 and ADR-0013: one linear `Reconcile` with numbered steps; each step calls one
  handler and maps its outcome with flat switches; condition names and reasons in
  `api/v1alpha1/conditions.go`; handlers never log; code reads like English without its comments.
- Doc comments in `api/v1alpha1/*_types.go` become CRD documentation: no ADR, plan, slice or
  proposal jargon there, and none in CEL messages.
- After any `*_types.go` or marker edit, run `make manifests generate` first.
- Write the `TestDeploy*` rows first and watch them fail. Keep PR #47's rows green throughout.
- Add the runbook section to `docs/local-testing.md` (number it after the last one) and run it once
  on a throwaway Kind cluster; the shared `desktop` cluster may be serving another session. Check
  `kubectl config current-context` is `kind-*` before any `make kind-deploy`.
- Run `/code-review` and read cubic's comments on the PR; fix what is valid, reply with the reason
  when not, resolve the thread.
- The code PR: label `feature` (or `fix`/`refactor`), body with Summary, Verified (the gates, the
  tests, the Kind run), Known Residuals, and Post-Deploy Monitoring. If there is a proposal, flip it
  to `Adopted` here.
- On merge: close the GitHub issue, tick the line in the tracking issue (#27), move the Linear issue
  to Done with the PR attached and a completion comment, delete the branches.

## What this skill does not do

It does not brainstorm, plan, or execute. Those come from the planning skill in use. It only fixes the
artifacts, their homes, and the gates between them.
