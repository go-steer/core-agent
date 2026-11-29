# Changelog fragments (`changelog.d/`)

User-visible PRs add one single-line fragment file here instead of editing
[`CHANGELOG.md`](../CHANGELOG.md). At release time,
[`dev/release/cut-dev-tag.sh`](../dev/release/cut-dev-tag.sh) and
[`dev/release/cut-ga-tag.sh`](../dev/release/cut-ga-tag.sh) fold all fragments
into `CHANGELOG.md` and remove the folded files.

## Filename grammar

```text
changelog.d/<issue>.<kind>.md
changelog.d/<issue>-<slug>.<kind>.md
```

- `<issue>`: positive integer GitHub issue number (no leading zeros).
- `<slug>` *(optional)*: lowercase alphanumeric + hyphens (`[a-z0-9][a-z0-9-]*`)
  when multiple PRs cite the same issue in one release.
- `<kind>`: one of the six suffixes below.

Enforced regex (every file in `changelog.d/` other than `README.md`):

```text
^[1-9][0-9]*(-[a-z0-9][a-z0-9-]*)?\.(feat|bug|docs|cleanup|security|breaking)\.md$
```

## Kinds

| Suffix | `CHANGELOG.md` heading | Extra rule |
| :--- | :--- | :--- |
| `.feat.md` | `#### Feature` | — |
| `.bug.md` | `#### Bug or Regression` | — |
| `.docs.md` | `#### Documentation` | — |
| `.cleanup.md` | `#### Other (Cleanup)` | — |
| `.security.md` | `#### Security` | — |
| `.breaking.md` | `#### Changed` | Must start with `- **BREAKING:** ` (hoisted to `### Breaking Changes` by `cut-ga-tag.sh`) |

## Content rules

Every fragment file must contain **exactly one non-empty line**:

- Starts with `- ` (no nested sub-bullets, no multi-line continuations, no headings).
- At most **300 characters** (excluding the trailing newline).
- Leads with what changed in the user's terms (**bolded**, naming the affected
  package or surface) and states the concrete effect in one concise sentence.
- Ends with `([#NNN](https://github.com/go-steer/core-agent/issues/NNN))`
  (comma-separated multiple links permitted); the trailing link(s) must include
  the leading `<issue>` number from the filename.
- For `.breaking.md`, starts with `- **BREAKING:** ` and names both the
  backticked package and symbol when acknowledging a `verify-apidiff` break.
- No Apache 2.0 license header is required on markdown fragments.

## Examples

- `changelog.d/1598.bug.md`
- `changelog.d/1605-thinking-level.feat.md`
- `changelog.d/1605-core-models-bump.feat.md`

```markdown
- **Frame a compaction summary at index 0 (`pkg/agent`).** With `WithCompactor`, a session starting with its summary or checkpoint now gets the user-role rewrite and handover framing instead of the bare summary. ([#1598](https://github.com/go-steer/core-agent/issues/1598))
```

## Validation

Run before pushing:

```bash
dev/ci/presubmits/verify-release-notes
```

CI runs `verify-release-notes` in `.github/workflows/ci.yml` on every Go PR
and on non-Go PRs that touch `changelog.d/` or `CHANGELOG.md` (and runs
`verify-apidiff` when `changelog.d/*.breaking.md` or `CHANGELOG.md` changes).
