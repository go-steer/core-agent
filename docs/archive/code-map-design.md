# Code map: a generated package table, doc gates and enforced import rules

**Status:** shipped ([#1680](https://github.com/go-steer/core-agent/issues/1680), #1690–#1699). Originally proposed 2026-12-16 (refreshed from 2026-11-20 draft).
Numbers below were measured at `b2bcf065` and each one is reproducible with the
command or method named next to it.

## TL;DR

A reader of this repository cannot trust its pointers. The prose that explains
each package mostly exists. The paths that lead to it are broken, the two
hand-kept layout maps have drifted, and the import rules are written down in
six places with no check behind any of them. With external consumers such as
`kube-agents` now embedding `core-agent`, an accurate package index showing
`promised` vs `unsupported` surface, enforced import boundaries, and verified
wiring walkthroughs are consumer-facing contracts rather than internal hygiene.

The plan, in the order it lands:

1. **Gate what is already written** so it cannot drift again: every package
   has a package comment, every `docs/*.md` path cited in a Go comment
   resolves, and every top-level `pkg/` directory appears in the `AGENTS.md`
   layout block.
2. **Generate one package table** from `go list` and the existing package
   comments, commit it at `docs/PACKAGES.md`, and link it from
   [`DESIGN.md`](../DESIGN.md). No model writes any of it.
3. **Turn the six written import rules into a test**, and freeze today's 32
   cross-boundary edges in an allowlist so a new one needs a stated reason.
4. **Have a human sign off the parts a graph cannot produce**: a refreshed
   layout section in `DESIGN.md`, a verdict on each frozen edge (plus a
   `promised` → `unsupported` policy line in `docs/compatibility-policy.md`),
   and six flow walkthroughs under `docs/flows/`.

First-run cost is small: 55 dead paths to repoint (45 of them mechanically),
4 package comments to write or reattach (plus 8 test-only packages), 2
misleading package comments to rewrite, and one `AGENTS.md` edit.

**What this does not fix:** `pkg/agent` is 25,231 non-test lines in 50 files
(up from 20,085 lines in 47 files four weeks earlier). A map tells a reader
where to look. It does not shorten what they find there.

## Problem and evidence

The code is mostly written by agents and has to be readable by people and
external embedders (`kube-agents`, `go-steer/cogo`, `extras/`). A person
opening the tree needs three things: what each package is for (and whether it
is `promised` or `unsupported`), how the packages are allowed to depend on each
other, and how one request moves through them. Today each of the three is
either missing or cannot be trusted.

| What a reader looks for | What they find | Measure (at `b2bcf065`) |
|---|---|---|
| The design doc a comment cites | A path that does not exist | 55 of 65 distinct `docs/*.md` paths cited in non-test Go files are dead (190 of 219 occurrences) |
| What a package is for | No comment | 12 of 124 packages have none visible to `go list` |
| What the two biggest entry points are | A wrong description | `cmd/core-agent` and `pkg/agent` |
| The package layout | Two hand-kept maps, both out of date | `DESIGN.md` names 14 packages of 53; `AGENTS.md` omits 4 top-level `pkg/` directories |
| The dependency rules | Prose in six places | 0 of 6 rules have a check |

**Dead doc pointers.** `docs/README.md` moves a design doc to `docs/archive/`
when it ships. Nothing updates the Go comments that cite it. 45 of the 55 dead
paths (170 occurrences) are that case: the file exists under `docs/archive/`
with the same name. `docs/multi-session-design.md` alone is cited 21 times.
The other 10 paths (20 occurrences) need a look: a wrong-case
`docs/design.md`, three stale paths under `docs/site/`, and six docs that
exist nowhere under `docs/`, led by `docs/v0.3-plan.md` with 7 citations.
`AGENTS.md` has one dead path of its own,
`docs/compose-extraction-design.md`.

**Missing package comments.** `go list -f '{{.Doc}}' ./...` is empty for 12
packages. They are three different defects:

- 2 have a `// Package` comment separated from the `package` clause by a blank
  line, so Go drops it: `pkg/taskclass`, `pkg/tools/agentic`.
- 2 have no comment at all: `pkg/agent/autonomous`, `pkg/agent/background`.
  Both are `promised`.
- 8 contain only `_test.go` files, which `go list` does not read for a package
  comment: `dev/tools`, `dev/uat/selfdev-soak`, `internal/selfrecipe`, and five
  directories under `examples/`.

**Misleading package comments.** `cmd/core-agent` describes itself as "a thin
CLI wrapper" that "drops into a stdin REPL". It is 37 non-test files and
12,097 lines, imports 46 internal packages, and `AGENTS.md` says the TUI is
its default. `pkg/agent` says it "wraps the Google ADK runner with sensible
defaults". It is the 25,231-line hub that 29 packages import.

**`DESIGN.md` layout drift.** The diagram under "Package layout + dependency
rules" draws `agent` above ten packages. `pkg/agent` imports five of them
(`config`, `permissions`, `models`, `usage`, `tools`) and none of the other
five (`instruction`, `mcp`, `skills`, `telemetry`, `runner`). It still names
`session`, now a deprecated alias of `pkg/transcript`. The diagram may have
been meant as a concept sketch; the heading says dependency rules, so a reader
takes it as imports.

**`AGENTS.md` layout drift.** The layout block omits `approval`, `evals`,
`memory` and `statestore` (`pkg/session` is already noted inline as a
deprecated alias of `transcript`). It is loaded into every agent's system
prompt, so every agent starts with a map that is missing four directories.

**Written import rules, none checked.** The six rules:

| Rule | Written in | Holds today |
|---|---|---|
| `permissions` imports no ADK package | `DESIGN.md` | Direct imports: yes. Transitively: **no**, 7 ADK packages arrive through `pkg/config` |
| `mcp` and `skills` do not import each other | `DESIGN.md` | Yes |
| `permissions` does not import `pkg/models` | `pkg/permissions/auto.go`, `archive/auto-mode-design.md` | Yes |
| `attach` does not import `usage` | `pkg/attach/metrics.go` | Yes |
| `pkg/memory` stays a leaf | `pkg/memory/memtools/memtools.go` | Yes, 0 internal imports |
| `pkg/digest` does not import `pkg/agent` | `pkg/digest/digest.go` | Yes |

The first row matters. `DESIGN.md` gives the reason for the rule as keeping
the gate "usable in non-ADK contexts". That reason needs the transitive
reading, and the transitive reading is already broken (growing from 6 to 7 ADK
packages between `e3090556` and `b2bcf065`). Nobody was told.

**Cross-boundary edges nobody has classified.** 10 edges run from `pkg/` into
top-level `internal/` (excluding `pkg/agent`'s own `pkg/agent/internal/*`
subpackages), and 22 run from a `promised` package to an `unsupported` one (up
from 20 four weeks earlier; dispositions from `dev/api-surface.txt`). All 32
are legal Go. Nothing records which were intended or what SemVer guarantee
applies when a `promised` package exposes an `unsupported` type to an external
consumer like `kube-agents`.

**This has happened before.** #391, "Refresh stale identity docs: AGENTS.md,
DESIGN.md, north-star.md", closed on 2026-07-25. A one-off refresh held for
less than four months. The fix has to be a check.

## What exists today (facts this design builds on)

- **The graph is free.** `go list ./...` returns all 124 packages and 388
  internal import edges in under 2 seconds with no extra tooling. 37 packages
  are `main`. By tree: `pkg/` 53, `internal/` 26, `examples/` 25, `dev/` 18,
  `cmd/` 2.
- **`dev/api-surface.txt` already classifies `pkg/`**: 27 `promised`, 24
  `unsupported`, enforced by `TestEveryImportablePackageIsADecision`.
- **One import-boundary gate exists**, `dev/tools/verify-slim-deps`, for the
  slim embed only.
- **`internal/testutil` already hosts repo-wide structural tests** that read
  `dev/` data files (`surface_test.go`, `deprecation_test.go`,
  `complexity_test.go`).
- **`docs-lint` runs on every PR, docs-only ones included**
  (`.github/workflows/docs-lint.yml`). `ci.yml` classifies changed files via
  `dev/tools/verify-ci-routing` and skips the heavy Go steps on non-Go PRs.
- **`docs-lint` check 5 requires every `docs/*.md` to be indexed in
  `docs/README.md`.** A generated `docs/PACKAGES.md` has to be registered
  there.
- **`AGENTS.md` is 18,422 characters, about 4,600 tokens**, paid by every
  agent on every run. Its layout block is about 2,500 characters (630 tokens).

## Settled decisions (do not relitigate)

### Inherited from existing repo rules

1. **`docs/DESIGN.md` is the architectural entry point.** Source:
   [`docs/README.md`](../README.md). The code map hangs off its layout section.
2. **`dev/api-surface.txt` is the classification of `pkg/` packages.** Source:
   [`compatibility-policy.md`](../compatibility-policy.md), settled decisions 1
   and 2. The table reads it and introduces no second classification.
3. **`unsupported` packages do not move under `internal/` before v4.0.**
   Source: `compatibility-policy.md`, out of scope. The `promised` →
   `unsupported` edges are therefore classified in place, not removed by
   relocation.
4. **A check is a script in `dev/tools/`, a one-line delegator in
   `dev/ci/presubmits/`, an entry in `dev/tools/ci`, and a CI step. Real logic
   goes in a Go program under `dev/`.** Source:
   [`dev/README.md`](../../dev/README.md), "Adding a check";
   `TestEveryPresubmitHasACIStep` enforces the CI step.
5. **`AGENTS.md` holds rules and pointers and stays short.** Source: its own
   preamble. The package table does not go there.
6. **A shipped design doc moves to `docs/archive/`.** Source: `docs/README.md`,
   registry and status policy. Any gate on doc paths has to work with that
   move, and this doc will make the move itself.
7. **Internal docs need no `changelog.d/` fragment; a change to a rule in
   `AGENTS.md` gets a `.docs.md` fragment under `changelog.d/`.** Source:
   `AGENTS.md`, "Which doc changes are user-visible" (#1619).
8. **Any PR that touches Go code goes through the adversarial review gate**,
   comment-only changes included. Source: `AGENTS.md`, "Adversarial review
   gate before every PR".

### Settled for this design

9. **Commit the table at package level; print volatile columns on demand.** A
   committed file (`docs/PACKAGES.md`) is what a reader, reviewer, or external
   consumer (`kube-agents`) can browse directly and inspect in a diff.
   Package, kind, surface, and synopsis change only when a package is added,
   removed, reclassified, or re-described. Fan-in, depth, and churn change on
   most PRs and stay in `--print`.
10. **The synopsis is the first sentence of the package comment, copied
    verbatim.** The comment is what `go doc` and pkg.go.dev already show. A
    second description in another file is a second thing to keep true.
11. **Gates fail by default; `--print` shows the data; `--write` regenerates.**
    This matches `verify-coretui-guards` and `examples-smoke`. It avoids a
    `--check` flag, which `dev/README.md` reserves for scheduled jobs that
    report `drift=true|false` and exit 0.
12. **Dead doc paths are fixed by repointing the comment to the real path.** A
    path that opens in IDEs and on GitHub is worth more than a resolver that
    silently falls back to `docs/archive/`. Adopted via Amendment 1 (#1681).
13. **The doc-reference gate runs with `docs-lint`, not with the heavy Go
    pipeline.** `ci.yml` skips Go steps on docs-only PRs via
    `verify-ci-routing`, so an archive PR would not run a Go-only check and
    would break the next unrelated Go PR.
14. **The package-comment gate covers all packages (`./...`)**, reading
    `_test.go` files when a package has no non-test Go files. Every directory
    a reader can open should state what it is.
15. **Import rules are a Go test over `go list` in `internal/testutil`, not
    `depguard`.** The `promised` → `unsupported` rule has to read
    `dev/api-surface.txt`, which `depguard` cannot. Adopted via Amendment 3
    (#1685).
16. **Each import rule states whether it means direct or transitive imports.**
    The `permissions` / ADK rule is encoded as **direct** first so the gate
    merges green, and the transitive breach (7 ADK packages via `pkg/config`)
    is tracked in [#1689](https://github.com/go-steer/core-agent/issues/1689)
    to tighten the rule to transitive once decoupled.
17. **The 32 cross-boundary edges are frozen in an allowlist that can only
    shrink without comment.** A new edge adds a line with a stated reason.
    This is the same shape as the `funlen` / `gocognit` ratchet.
18. **The `AGENTS.md` layout block stays hand-kept, with a test that every
    top-level `pkg/` directory is named** (recognizing deprecated aliases
    noted inline, such as `pkg/session` on the `transcript/` line). About 630
    tokens buys every agent a map in its prompt; inlining the full table would
    add roughly 18,000 to 20,000 characters (4,500 to 5,000 tokens).
19. **`DESIGN.md`'s layout diagram is a layered import diagram verified
    against `go list`**, not an unchecked concept sketch, and CM-7 also fixes
    the stale eval-harness non-goal (Amendment 4, #1686).
20. **Flow walkthroughs live under `docs/flows/<name>.md`**, linked from
    `docs/DESIGN.md` (already 57,708 characters) and indexed in
    `docs/README.md` (#1688).
21. **Human-owned sections carry a sign-off line**: reviewer, date, and the
    commit SHA they were checked against (for example,
    `**Signed off:** @mastersingh24, YYYY-MM-DD, <short-sha>`). An agent may
    draft them; without the sign-off line they remain drafts.

## What gets generated

### Package table {#CM-1}

One Go program under `dev/` (working name `dev/code-map`), wrapped by
`dev/tools/verify-code-map`, produces `docs/PACKAGES.md`.

| | Columns | Where |
|---|---|---|
| Committed | package path, kind (`library` / `main` / `test-only`), surface (`promised` / `unsupported` / blank outside `pkg/`), synopsis | `docs/PACKAGES.md`, linked from the `DESIGN.md` layout section, indexed in `docs/README.md` |
| Printed only | direct imports, fan-in, fan-out, depth, 30-day commit count, the import rules that apply and whether they hold | `dev/tools/verify-code-map --print [package]` |

The gate regenerates the table in memory and fails on any difference from the
committed file. A PR that adds a package or edits a package comment
regenerates the file with `--write`.

No model output is committed. The file carries a "generated, do not edit"
header naming the command.

## What CI enforces

| Gate | Fails today on (at `b2bcf065`) | First-run cost |
|---|---|---|
| Package comment CM-2 | 12 packages | Reattach 2, write 2, add/promote 8 test-only, rewrite 2 misleading |
| Doc references CM-3 | 55 paths, 190 occurrences, plus 1 in `AGENTS.md` | Repoint 45 paths mechanically; examine 10 |
| Package table freshness CM-1 | New | None |
| `AGENTS.md` layout CM-4 | 4 directories | One edit |
| Import rules CM-5 | 0 of 6 as direct imports; 1 of 6 as transitive | Encode 6 rules; track transitive debt in #1689 |
| Cross-boundary ratchet CM-6 | New; 10 + 22 edges frozen | Generate the allowlist |

### Package comment gate {#CM-2}

Every package has a non-empty package comment attached to a `package` clause
(reading `_test.go` files for test-only packages). The gate cannot judge
whether a comment is true. The two misleading comments (`cmd/core-agent`,
`pkg/agent`) are rewritten by hand in the same PR, and a wrong comment stays a
review matter.

### Doc reference gate {#CM-3}

Every `docs/*.md` path in a non-test Go file and in `AGENTS.md` names a file
that exists. Scope is deliberately narrow: paths in Go comments and in the one
prompt-loaded file. Markdown-to-markdown links under `docs/` were not measured
and are not covered.

### `AGENTS.md` layout gate {#CM-4}

Every top-level directory under `pkg/` is named in the layout block
(recognizing deprecated aliases documented inline). Today that is 32
directories with 4 missing (`approval`, `evals`, `memory`, `statestore`).
Sub-packages are not required; the block stays a summary.

### Import rule gate {#CM-5}

A table-driven test: package, forbidden import, direct or transitive, and the
doc or comment that states the rule. A failure prints the rule's source so the
reader of a red build learns why the rule exists.

### Cross-boundary edge ratchet {#CM-6}

A data file under `dev/` lists the 10 `pkg/` → top-level `internal/` edges
(excluding intra-subtree `pkg/agent/internal/*` imports) and the 22
`promised` → `unsupported` edges. The test fails on an edge that is not
listed, and on a listed edge that no longer exists, so the list cannot go
stale in either direction.

## What humans write and sign off

### `DESIGN.md` layout refresh {#CM-7}

Replace the diagram in "Package layout + dependency rules" with a layered
import diagram that matches the `go list` import graph at the level of the
main packages, link `docs/PACKAGES.md` for the rest, collect the six import
rules into that section with a pointer to the test, and correct the stale
eval-harness non-goal (Amendment 4). The diagram is drawn by hand on purpose:
a generated picture of 388 edges explains nothing.

### Frozen edge classification {#CM-8}

Each of the 32 edges in the CM-6 allowlist gets a verdict on its line:
`intended`, with one sentence of why, or `debt`, with an issue number. This is
design work. The 10 `pkg/` → `internal/` edges come first; they are fewer and
six packages account for all of them (`pkg/compose` 3, `pkg/attach` 2,
`pkg/evals` 2, and one each from `pkg/agent`, `pkg/evals/judge` and
`pkg/tools/peer`). CM-8 also audits exported `unsupported` types reachable
from `promised` packages and adds the resulting policy line to
`docs/compatibility-policy.md` (Amendment 2), which matters directly for
external consumers like `kube-agents`.

### Flow walkthroughs {#CM-9}

The import graph shows nouns. It cannot show that `pkg/permissions` never
imports `pkg/approver`, which implements its `Approver` interface and is wired
in by `cmd/core-agent`. Six short walkthroughs under `docs/flows/<name>.md`
carry that:

1. one turn, end to end;
2. a permission decision;
3. session persistence and resume;
4. remote attach;
5. subagent spawn;
6. startup wiring through `cmd/core-agent` and `pkg/compose`.

Each step names a symbol (`permissions.FromConfig`, not a file and line).
A check resolves every named symbol with `go doc`, so a rename breaks the
build instead of the document.

## Accepted amendments to existing docs

These are the four places where this design amends an existing document. Each
is executed in its corresponding phase PR:

1. **`docs/README.md`, registry policy** ([#1681](https://github.com/go-steer/core-agent/issues/1681)).
   Add the step to repoint Go comments citing a doc in the same PR that flips
   its status and `git mv`s it to `docs/archive/`. That turns an archive PR
   with Go citations into a Go PR with full CI and the adversarial review gate.
2. **`docs/compatibility-policy.md`** ([#1687](https://github.com/go-steer/core-agent/issues/1687)).
   `promised` packages expose `unsupported` types in their API (for example,
   `config.Config.Hooks` exposes `hooks.Config`, and `pkg/hooks` is
   `unsupported`). Add an explicit policy line defining what the SemVer
   promise means for external consumers (`kube-agents`) when a `promised`
   package exposes an `unsupported` type.
3. **`dev/tools/.golangci.yml`, header comment** ([#1685](https://github.com/go-steer/core-agent/issues/1685)).
   Remove `depguard` from the header comment's future-linter list so it does
   not disagree with settled decision 15 (Go test over `go list`).
4. **`docs/DESIGN.md`, non-goals** ([#1686](https://github.com/go-steer/core-agent/issues/1686)).
   Update "No micro-bench infrastructure, no eval harness" so it no longer
   contradicts `pkg/evals` and `pkg/evals/judge` (both `promised`).

## Out of scope

- **A root `ARCHITECTURE.md`.** It would compete with `docs/DESIGN.md`, which
  settled decision 1 names as the entry point.
- **Committed LLM-written package summaries.** 112 of 124 packages already
  have a comment. A model-written copy is a second text to keep in sync, with
  nothing checking it against the first.
- **The package table inside `AGENTS.md`.** Roughly 4,500 to 5,000 tokens on
  every agent run, against settled decision 5.
- **A committed map of exported symbols.** `go doc` serves it on demand and it
  changes on most PRs.
- **`doc.go` in every package.** The existing comments live in ordinary files.
  Moving them is churn across more than a hundred packages with no gain for a
  reader.
- **Third-party graph tools.** `go list` is type-checked, already installed
  and takes under 2 seconds. A syntactic parser adds a dependency and removes
  precision.
- **A blanket `deadcode` gate.** The assessment counted 433 functions
  unreachable from any `main` without tests and 37 unreachable even with them
  (from the #1592 run). Most of the first group is library API that no in-repo
  binary calls, so "delete what `deadcode` reports" would delete promised
  surface. The 37 are a separate triage.
- **Git activity in a committed file.** It is stale the next day. It stays in
  `--print`.
- **`CODEOWNERS`.** The repo has one maintainer.
- **A generated concurrency inventory.** The walkthroughs come first; revisit
  if they prove insufficient.
- **Splitting `pkg/agent` or `cmd/core-agent`.** This design makes the hubs
  findable. Making them smaller is a refactor with its own design doc.
- **Moving `unsupported` packages or removing cross-boundary edges.** CM-8
  classifies them. Acting on a `debt` verdict is separate work.
- **Checking markdown-to-markdown links.** Not measured; `docs-lint` says of
  itself that it is not a link checker.

## Phasing

Each row is one PR that can merge on its own. Rows 2 to 6 fix what they gate
in the same PR, because a gate cannot merge red. Any row that adds a
presubmit edits `.github/workflows/`.

| # | PR | Covers | Issue | Touches Go | Depends on |
|---|---|---|---|---|---|
| 1 | This design doc | | [#1680](https://github.com/go-steer/core-agent/issues/1680) | No | |
| 2 | Repoint the dead doc paths (Go comments + `AGENTS.md`); update `docs/README.md` policy; add the doc-reference gate | CM-3 | [#1681](https://github.com/go-steer/core-agent/issues/1681) | Comments only (gate in `docs-lint`) | 1 |
| 3 | Reattach, write and rewrite package comments; add the gate | CM-2 | [#1682](https://github.com/go-steer/core-agent/issues/1682) | Comments, one Go program | 1 |
| 4 | Fix the `AGENTS.md` layout block; add the test | CM-4 | [#1683](https://github.com/go-steer/core-agent/issues/1683) | One test | 1 |
| 5 | Generator, `docs/PACKAGES.md`, link from `DESIGN.md`, `docs/README.md` entry | CM-1 | [#1684](https://github.com/go-steer/core-agent/issues/1684) | One Go program | 3, for complete synopses |
| 6 | Import-rule test and the frozen-edge allowlist | CM-5, CM-6 | [#1685](https://github.com/go-steer/core-agent/issues/1685) | Tests, one data file | 1 |
| 7 | `DESIGN.md` layout refresh, signed off | CM-7 | [#1686](https://github.com/go-steer/core-agent/issues/1686) | No | 5, 6 |
| 8 | Edge verdicts (`pkg/` → `internal/` first) and `compatibility-policy.md` line | CM-8 | [#1687](https://github.com/go-steer/core-agent/issues/1687) | Data file | 6 |
| 9–14 | One walkthrough each under `docs/flows/`, plus the symbol check in the first | CM-9 | [#1688](https://github.com/go-steer/core-agent/issues/1688) | One check | 5 |

Follow-up debt: [#1689](https://github.com/go-steer/core-agent/issues/1689)
removes the transitive ADK dependency from `pkg/permissions` via `pkg/config`
and tightens the CM-5 rule from direct to transitive.

Rows 2 to 4 are the cheapest and remove the most reader-facing damage. If the
work stops after row 4, the repo is still better off. Row 4 needs a
`changelog.d/<issue>.docs.md` fragment only if it adds a rule line to
`AGENTS.md`; fixing the layout block alone does not.

## Risks

- **Gates add friction to every PR that adds a package.** One comment, one
  table regeneration, one `AGENTS.md` line for a new top-level directory.
- **A gate proves presence, not truth.** A package comment can be attached,
  non-empty and wrong. The table then publishes the wrong sentence.
- **Walkthroughs rot by meaning.** The symbol check catches a rename. It does
  not catch a step that still resolves and no longer happens.
- **No gate here checks that a design doc describes what the binary does.**
  #1593 was a real case (fixed in #1631/#1633): a shipped design named two
  runner plugins that no binary registered, and every symbol it cited
  resolved. Only a walkthrough traced from `main` by a person would have
  caught it.
- **Sign-off with one maintainer is one person's reading time.** Eight
  human-owned documents (the layout section, the edge list and six
  walkthroughs) are the real cost of this design, more than the tooling.
