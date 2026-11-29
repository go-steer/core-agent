# Per-PR changelog fragments (`changelog.d/`)

**Status:** shipped, 2026-11-28. Tracking issue: [#1619](https://github.com/go-steer/core-agent/issues/1619).

## TL;DR

Replace direct PR edits to `## [Unreleased]` in `CHANGELOG.md` with one-line fragment files under `changelog.d/` (`<issue>[-<slug>].<kind>.md`), folded into `CHANGELOG.md` at tag time by `cut-dev-tag.sh` and `cut-ga-tag.sh`. This eliminates `CHANGELOG.md` merge conflicts across parallel PRs, stacked trains, and external forks, removes the silent stacked-release heading duplication hazard (#993), and adds zero external dependencies.

## Motivation

Every user-visible PR currently edits the same lines under `## [Unreleased]` in `CHANGELOG.md`. Three failure modes recur constantly:

1. **Guaranteed post-release conflicts.** `cut-dev-tag.sh` and `cut-ga-tag.sh` seed `## [Unreleased]` with `_No unreleased changes since [X.Y.Z]._`. Every PR branched right after a release deletes that line and inserts `### Changes by Kind` + a subsection heading. As soon as the first PR lands, every concurrent PR goes `DIRTY` on `CHANGELOG.md` alone (both #1599 and #1601 conflicted on `CHANGELOG.md` after #1614 landed, with zero Go conflicts).
2. **Continuous mid-cycle conflicts.** Once headings exist, every PR targeting the same kind (`#### Feature`, `#### Bug or Regression`) inserts at the same anchor line. Parallel worktrees, contributor forks, and rebase cascades collide on every merge.
3. **Silent stacked-release corruption (#993).** A base-update on a branch stacked on a release-promotion PR can merge two identical `## [Unreleased]` -> `## [X.Y.Z] — DATE` renames with zero git conflict, duplicating the version heading and filing an unreleased bullet under a tag that never shipped it.

## What exists today

Verified against `5a87725b`. Every script and workflow that reads or checks `CHANGELOG.md`:

- **`CHANGELOG.md`** — `## [Unreleased]` holds single-line bullets grouped under `### Changes by Kind` (`#### Feature`, `#### Bug or Regression`, `#### Documentation`, `#### Other (Cleanup)`, `#### Security`, `#### Changed` for `**BREAKING:**`). Currently holds 7 unreleased bullets (including two citing `#1605`).
- **`dev/tools/verify-release-notes`** (lines 455–536) — checks every line under `## [Unreleased]` in `CHANGELOG.md` for single-line `- ` format, `<= 300` characters, and a trailing `([#NNN](https://github.com/...))` link (#1387). Runs inside `ci.yml` (`test` job), not inside `ci-docs.yml`.
- **`dev/tools/verify-apidiff`** (lines 40, 80–92) — reads `## [Unreleased]` (and any pre-release sections since the latest GA tag) in `CHANGELOG.md` looking for `**BREAKING:**` bullets naming both the package and symbol.
- **`.github/workflows/ci.yml` & `.github/workflows/ci-docs.yml`** — `ci.yml` skips `**/*.md` via `paths-ignore`; `ci-docs.yml` matches `**/*.md` and runs `verify-apidiff` when `git diff --name-only` includes `CHANGELOG.md` (lines 75–94). Neither runs `verify-release-notes` on docs-only PRs.
- **`dev/release/cut-dev-tag.sh`** — renames `## [Unreleased]` to `## [X.Y.Z-pre] — YYYY-MM-DD` and reseeds `_No unreleased changes since [X.Y.Z-pre]._`.
- **`dev/release/cut-ga-tag.sh`** — folds every pre-release section since the last GA plus `## [Unreleased]` into `## [X.Y.Z] — YYYY-MM-DD`, hoists `**BREAKING:**` bullets into `### Breaking Changes`, and reseeds `## [Unreleased]`.
- **`dev/release/compose-release-notes.sh`** — extracts `## [X.Y.Z]` from `CHANGELOG.md` for stable tags; for unpromoted pre-release tags with no matching section, reads `## [Unreleased]` as fallback narrative alongside `git-cliff` (`dev/release/cliff.toml`).
- **`dev/uat/self-dev/run.sh`** (lines 1288–1305, 1614–1620) — allowlists `CHANGELOG.md` in `ALLOW_RE` and checks A14 (`the CHANGELOG bullet cites #N`) via `git diff ... -- CHANGELOG.md`.
- **Contributor docs & skills** — `AGENTS.md`, `CONTRIBUTING.md`, `docs/release-process.md`, `docs/contributor-pitfalls.md`, `.agents/skills/changelog-bullet/SKILL.md`, `.agents/skills/stacked-pr-order/SKILL.md`.

## Settled decisions (do not relitigate)

### D1: Per-PR fragments live under `changelog.d/` with optional issue slug

User-visible PRs add one file under `changelog.d/` at the repository root:

```text
changelog.d/<issue>.<kind>.md
changelog.d/<issue>-<slug>.<kind>.md
```

Examples:
- `changelog.d/1598.bug.md`
- `changelog.d/1605-thinking-level.feat.md`
- `changelog.d/1605-core-models-bump.feat.md`

**Why the optional `<slug>`:** Tracking and epic issues routinely span multiple PRs in a single release (e.g., `#1605` already has two feature bullets on `main`). Allowing `<issue>-<slug>` prevents filename collisions when two PRs cite the same issue.

Regex enforced on every non-`README.md` file in `changelog.d/`:

```text
^[1-9][0-9]*(-[a-z0-9][a-z0-9-]*)?\.(feat|bug|docs|cleanup|security|breaking)\.md$
```

`changelog.d/README.md` documents the convention for contributors and is ignored by all fragment globs.

### D2: Kind is encoded in the filename suffix, not YAML frontmatter

| Suffix | Target `CHANGELOG.md` heading | Extra rule |
| :--- | :--- | :--- |
| `.feat.md` | `#### Feature` | — |
| `.bug.md` | `#### Bug or Regression` | — |
| `.docs.md` | `#### Documentation` | — |
| `.cleanup.md` | `#### Other (Cleanup)` | — |
| `.security.md` | `#### Security` | — |
| `.breaking.md` | `#### Changed` | Line must start with `- **BREAKING:** ` (hoisted to `### Breaking Changes` by `cut-ga-tag.sh`) |

Encoding kind in the filename keeps each fragment a single markdown line, avoids adding YAML parsing to shell scripts, makes `verify-apidiff` globbing trivial (`changelog.d/*.breaking.md`), and prevents missing-heading mistakes.

### D3: Fragment content preserves the `#1387` bullet contract verbatim

Every fragment file contains exactly one non-empty line:
- Starts with `- ` (no nested sub-bullets, no multi-line continuations, no heading lines).
- At most **300 characters** (excluding the trailing newline).
- Ends with `([#NNN](https://github.com/go-steer/core-agent/issues/NNN))` (comma-separated multiple links permitted, matching the existing regex in `dev/tools/verify-release-notes`).
- The leading issue number in the filename must appear in the trailing issue link(s), preventing copy-paste mismatches.
- For `.breaking.md`, the line must begin with `- **BREAKING:** `.
- No Apache 2.0 header is required on markdown fragments (same as `CHANGELOG.md` and `docs/*.md`).

### D4: `CHANGELOG.md` `## [Unreleased]` is static between releases

Between releases, `CHANGELOG.md` keeps a fixed two-line placeholder under `## [Unreleased]`:

```markdown
## [Unreleased]

_Unreleased entries live in [`changelog.d/`](changelog.d/) and are folded here at release time._
```

Feature and fix PRs never touch `CHANGELOG.md`. `verify-release-notes` hard-fails if any `- ` bullet or `### Changes by Kind` subsection appears directly under `## [Unreleased]` in `CHANGELOG.md`. Preventing dual-mode drift is load-bearing: if both paths were accepted, contributors and agents would keep editing `CHANGELOG.md` and re-creating conflicts.

### D5: Deterministic release-time folding in `cut-dev-tag.sh` and `cut-ga-tag.sh`

Folding must depend only on repository contents (never filesystem `mtime` or git commit timestamps):

- **Section order:** `Feature`, `Bug or Regression`, `Documentation`, `Other (Cleanup)`, `Security`, `Changed` (matching existing `CHANGELOG.md` order).
- **Order within a kind:** Descending numeric order by leading `<issue>` number, breaking ties lexicographically by `<slug>` (so newer issues appear near the top, matching current `CHANGELOG.md` conventions).
- **`cut-dev-tag.sh vX.Y.Z-pre`:** Requires at least one fragment in `changelog.d/`. Assembles `## [X.Y.Z-pre] — YYYY-MM-DD` above the previous release section, deletes the folded fragment files (`git rm` or filesystem removal ready for `git add`), and leaves `## [Unreleased]` unchanged.
- **`cut-ga-tag.sh vX.Y.Z`:** Folds both any pre-release `## [X.Y.Z-*]` sections in `CHANGELOG.md` AND any remaining `changelog.d/*.md` fragments into `## [X.Y.Z] — YYYY-MM-DD`, hoists all `.breaking.md` / `**BREAKING:**` bullets into `### Breaking Changes`, removes the folded fragment files, and leaves `## [Unreleased]` unchanged.
- **`compose-release-notes.sh`:** For stable tags, unchanged (extracts `## [X.Y.Z]` from `CHANGELOG.md`). For unpromoted pre-release tags where `CHANGELOG.md` has no matching `## [X.Y.Z-pre]` section, renders any present `changelog.d/*.md` fragments into `### Changes by Kind` as the narrative before appending the `git-cliff` commit list and install footer.

### D6: CI path routing stays fast and closes the docs-only validation gap

> **Implementation note:** PR #1629 (#1271) unified `ci-docs.yml` into `ci.yml`
> via `./.github/actions/classify-changes` (`dev/tools/verify-ci-routing`)
> before #1619 landed, so D6's routing rules are implemented inside `ci.yml`
> and `dev/tools/verify-ci-routing` rather than the deleted `ci-docs.yml`.

Because `changelog.d/*.md` matches `**/*.md`, `ci.yml` (`paths-ignore`) and `ci-docs.yml` (`paths`) need no new path globs:
- A Go PR + `changelog.d/<n>.<kind>.md` runs `ci.yml` as today.
- A docs-only PR + `changelog.d/<n>.docs.md` takes the fast `ci-docs.yml` path as today.
- `ci-docs.yml` is updated to:
  1. Run `dev/ci/presubmits/verify-release-notes` whenever `changelog.d/` or `CHANGELOG.md` changes (closing the existing gap where docs-only PRs skipped bullet validation).
  2. Run `dev/ci/presubmits/verify-apidiff` whenever `changelog.d/*.breaking.md` or `CHANGELOG.md` changes.

### D7: Single-PR atomic cutover

Cutover lands in one PR (or tightly sequenced PRs merged back-to-back before cutting `v3.3.0`):
1. Move the existing `[Unreleased]` bullets from `CHANGELOG.md` into `changelog.d/`.
2. Replace `## [Unreleased]` in `CHANGELOG.md` with the static pointer from D4.
3. Land the validator, release scripts, CI wiring, self-dev harness update, and docs/skills in the same change so `main` is never half-migrated.

## Implementation plan

### Fragment schema and validator {#CF-1}

- Add `changelog.d/README.md` documenting filename grammar, kinds, and bullet rules.
- Extend `dev/tools/verify-release-notes` to:
  - Validate every non-`README.md` file in `changelog.d/` against D1–D3 (filename regex, single non-empty line, `<= 300` chars, trailing issue link matching filename issue number, `- **BREAKING:** ` prefix on `.breaking.md`).
  - Reject stray bullets or `### Changes by Kind` sections placed directly under `## [Unreleased]` in `CHANGELOG.md` (D4).
  - Add negative self-test cases covering bad filename, unknown kind, mismatched issue number, missing `**BREAKING:** ` prefix on `.breaking.md`, overlong fragment, and stray bullet in `CHANGELOG.md`.

### Release-time folding and composition {#CF-2}

- Add a small shared helper (e.g. `dev/release/fold-fragments.py` or a function sourced by the release scripts) that reads `changelog.d/*.md`, validates and sorts them deterministically per D5, and renders `### Changes by Kind` (plus hoisted `### Breaking Changes` for GA).
- Update `dev/release/cut-dev-tag.sh` to fold `changelog.d/*.md` into `## [X.Y.Z-pre] — YYYY-MM-DD`, remove folded fragments, and keep `## [Unreleased]` static.
- Update `dev/release/cut-ga-tag.sh` to merge both pre-release sections and remaining `changelog.d/*.md` fragments into `## [X.Y.Z] — YYYY-MM-DD`, hoist breaking entries, remove folded fragments, and keep `## [Unreleased]` static.
- Update `dev/release/compose-release-notes.sh` unpromoted pre-release fallback to render `changelog.d/*.md` when present.
- Add end-to-end throwaway-repo regression tests in `dev/tools/verify-release-notes` for `cut-dev-tag.sh`, `cut-ga-tag.sh` (with pre-release + fragment + `.breaking.md` hoisting), and `compose-release-notes.sh` fallback.

### CI, apidiff, and self-dev harness wiring {#CF-3}

- Update `dev/tools/verify-apidiff` to scan `changelog.d/*.breaking.md` in addition to `CHANGELOG.md` sections since the last GA tag for `**BREAKING:**` acknowledgements, and update its remediation hint.
- Update `.github/workflows/ci-docs.yml` to run `verify-release-notes` on changes to `changelog.d/**` or `CHANGELOG.md`, and `verify-apidiff` on changes to `changelog.d/*.breaking.md` or `CHANGELOG.md`.
- Update `dev/uat/self-dev/run.sh` so `ALLOW_RE` permits `changelog.d/` and the A14 grader checks added lines in `changelog.d/*.md` linking `/issues/${TASK_ISSUE})`.
- Check `dev/tools/verify-version-fallback` and `dev/tools/docs-lint` to confirm neither false-positives on `changelog.d/`.

### Atomic cutover and contributor docs {#CF-4}

- Migrate existing `## [Unreleased]` bullets in `CHANGELOG.md` into `changelog.d/` files and install the static `## [Unreleased]` pointer.
- Update `AGENTS.md`, `CONTRIBUTING.md`, `docs/release-process.md`, `docs/contributor-pitfalls.md`, `.agents/skills/changelog-bullet/SKILL.md`, and `.agents/skills/stacked-pr-order/SKILL.md` (retiring the `CHANGELOG.md` stacked-release heading-duplication manual check).
- Move this design doc to `docs/archive/changelog-fragments-design.md` with `**Status:** shipped` once all milestones land.

## Alternatives considered

| Approach | Conflicts eliminated? | Trade-off |
| :--- | :--- | :--- |
| **`changelog.d/` fragments (chosen)** | Yes — 100% | Adds one small file per user-visible PR; zero external deps; keeps full diff review and offline git-only release cutting. |
| **Generate from PR bodies / `git-cliff`** | Yes — 100% | Loses in-PR diff review of operator wording, loses offline git-only release cutting (PR bodies live on GitHub, not git), and mixes internal commits with user-facing prose. |
| **External tool (Towncrier / Changie)** | Yes — 100% | Adds a pinned third-party binary/Python package to CI and contributor machines for ~80 lines of logic we already own in `dev/release/`. |
| **`.gitattributes` `merge=union` + pre-seeded headings** | Partial | Does not help `git rebase` (our workflow), can silently duplicate headings or scramble ordering, and still breaks on stacked release branches. |

## Out of scope

- Rewriting or retrofitting historical `CHANGELOG.md` entries (`v3.2.0` and earlier) or `docs/changelog-archive/pre-v3.0.md`.
- Replacing `git-cliff` (`dev/release/cliff.toml`) for contributor extraction or commit-list fallback.
- Automated PR-level enforcement that *every* Go PR must include a fragment (internal refactors and test-only PRs legitimately omit one; human/reviewer judgement remains the gate, same as today).
- Auto-generating the hand-written GA headline paragraph in `cut-ga-tag.sh` (remains an explicit human editorial step).
