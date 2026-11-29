---
name: changelog-bullet
description: Write the changelog fragment for a core-agent PR under changelog.d/. Use whenever a change is user-visible — a feature, bug fix, published-doc or contributor-rule change, breaking change or cleanup. Covers the filename grammar, kind suffixes, citing the issue rather than the PR, and the 300-char single-line bullet rules.
---

# The changelog fragment (`changelog.d/`)

Every merged PR with a user-visible change adds **one fragment file under
`changelog.d/`** as part of the PR itself, and **never edits `CHANGELOG.md`**.
`## [Unreleased]` in `CHANGELOG.md` stays static between releases;
`dev/release/cut-dev-tag.sh` and `dev/release/cut-ga-tag.sh` fold all
`changelog.d/*.md` fragments into `CHANGELOG.md` at tag time and delete the
folded files.

## Filename grammar

```text
changelog.d/<issue>.<kind>.md
changelog.d/<issue>-<slug>.<kind>.md
```

- `<issue>`: positive integer GitHub issue number (no leading zeros).
- `<slug>` *(optional)*: lowercase alphanumeric + hyphens
  (`[a-z0-9][a-z0-9-]*`) when multiple PRs cite the same issue in one release
  (e.g., `1605-thinking-level.feat.md`, `1605-core-models-bump.feat.md`).
- `<kind>`: one of the six suffixes below.

Enforced regex:

```text
^[1-9][0-9]*(-[a-z0-9][a-z0-9-]*)?\.(feat|bug|docs|cleanup|security|breaking)\.md$
```

## Which suffix (`<kind>`)

| Suffix | Target `CHANGELOG.md` heading | Extra rule |
| :--- | :--- | :--- |
| `.feat.md` | `#### Feature` | — |
| `.bug.md` | `#### Bug or Regression` | — |
| `.docs.md` | `#### Documentation` | — |
| `.cleanup.md` | `#### Other (Cleanup)` | — |
| `.security.md` | `#### Security` | — |
| `.breaking.md` | `#### Changed` | Must start with `- **BREAKING:** ` (hoisted to `### Breaking Changes` by `cut-ga-tag.sh`) |

## Does a doc change need one?

Yes for three kinds: the published site under `docs/site/src/content/docs/`;
`README.md` and the READMEs under `examples/`; and a change to a *rule* in
`AGENTS.md`, `CONTRIBUTING.md`, `docs/release-process.md` or a skill under
`.agents/`. All three use `.docs.md`.

No for everything else under `docs/` and `dev/`. Design docs, assessments,
UAT write-ups and friction logs are internal. When an internal doc records a
user-visible change, the fragment belongs to that change, not to the doc.

This is `AGENTS.md`'s "Which doc changes are user-visible" rule, and if the
two ever disagree, `AGENTS.md` wins.

## Cite the issue, not the PR

```markdown
([#1137](https://github.com/go-steer/core-agent/issues/1137))
```

The issue is where the problem is described and where the discussion lives.
The PR number is recoverable from git; the issue number is the one a reader
six months out actually wants. The validator requires the filename's leading
`<issue>` number to appear in the trailing link(s).

## What a fragment has to contain (<= 300 characters)

Every fragment file contains **exactly one non-empty line** capped at
**300 characters** (excluding the trailing newline), enforced by
`dev/tools/verify-release-notes`:

- Starts with `- ` (no nested sub-bullets, no multi-line continuations, no headings).
- **Lead with what changed in the user's terms**, bolded, naming the affected
  package or surface.
- **State the concrete effect or fix** in one concise sentence.
- **End with the issue link** `([#NNN](https://github.com/go-steer/core-agent/issues/NNN))`
  (comma-separated multiple links permitted).
- For `.breaking.md`, begin with `- **BREAKING:** ` and name both the
  backticked package and symbol when acknowledging a `verify-apidiff` break.
- No Apache 2.0 license header is required on markdown fragments.

Long-form rationale, rejected alternatives, and incident history belong in
the PR body or `docs/`, so `CHANGELOG.md` and the GitHub Release body stay
readable and well under GitHub's 125 KB release-body limit (#1387).

## Also

Run `dev/ci/presubmits/verify-release-notes` before pushing. CI runs it in
`ci.yml` on every Go PR and on non-Go PRs that touch `changelog.d/` or
`CHANGELOG.md` (plus `verify-apidiff` when `changelog.d/*.breaking.md` or
`CHANGELOG.md` changes). If the change touches a user-visible surface,
the Astro site under `docs/site/src/content/docs/` walks in the **same PR**,
not as a follow-up.
