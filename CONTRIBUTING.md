# Contributing to core-agent

Thanks for your interest in contributing! This file is the table of contents — most of the detail lives in [`dev/README.md`](./dev/README.md) and the [docs site](https://go-steer.github.io/core-agent/).

By participating in this project you agree to abide by the [Code of Conduct](./CODE_OF_CONDUCT.md).

## Reporting bugs and requesting features

- **Bugs:** [open an issue](https://github.com/go-steer/core-agent/issues/new) and include your OS / Go version, the model + provider you're using (`gemini`, `vertex`, `anthropic`, `anthropic-vertex`), and the smallest set of steps that reproduces the problem. If the bug shows up under a specific provider, say which one.
- **Feature requests:** check the [CHANGELOG](./CHANGELOG.md) and [open issues](https://github.com/go-steer/core-agent/issues) first — your idea may already be planned or tracked. If not, file an issue with the use case (what you're trying to do) before the proposed solution.
- **Questions / discussion:** [GitHub Discussions](https://github.com/go-steer/core-agent/discussions).

## Pull requests

### Before you start

For anything beyond a typo fix or one-line bug, open an issue first so we can agree on the approach. PRs that are aligned upfront merge faster than ones that surface a design disagreement at review time.

For substantive features, sketch the scope in the issue upfront — design decisions surfaced there beat design disagreements at code review. Large changes often benefit from a design doc under `docs/*.md` at the repo root; smaller ones are fine to iterate on directly in the PR.

### Workflow

1. Fork and create a short-lived feature branch off `main` (e.g. `feat/m3-subagents`, `fix/mcp-leak`, `docs/install-snippet`).
2. Make your change. Keep the diff focused; unrelated cleanup belongs in a separate PR. For user-visible changes, add a single-line fragment under [`changelog.d/`](./changelog.d/README.md) (`changelog.d/<issue>[-<slug>].<kind>.md`) instead of editing `CHANGELOG.md`.
3. Run the full local CI before pushing:
   ```bash
   dev/tools/ci
   ```
   This is the same script that runs in GitHub Actions — green locally means green remotely. See [`dev/README.md`](./dev/README.md) for the full layout and how to add new checks.
4. Open the PR against `main`. CI runs on the PR, and branch protection's required checks gate the merge. List them with `gh api repos/go-steer/core-agent/branches/main/protection/required_status_checks --jq '.contexts[]'`. On a non-Go PR, `ci.yml` classifies the diff in-job via `dev/tools/verify-ci-routing` and skips the heavy Go build/test/lint/vuln steps (while still running CI routing, action-pin, `verify-release-notes` for `changelog.d/` or `CHANGELOG.md`, and `verify-apidiff` for `changelog.d/*.breaking.md` or `CHANGELOG.md`); any Go-relevant file runs the full Go pipeline. The other required checks run in their own workflows on every PR.

### Commit messages — Conventional Commits

Subject lines follow [Conventional Commits](https://www.conventionalcommits.org/):

- `feat:` — user-visible new functionality
- `fix:` — user-visible bug fix
- `docs:` — documentation only
- `test:` — tests only
- `refactor:` — code change that's neither a feature nor a fix
- `chore:` / `build:` / `ci:` — repo plumbing

Optional scope in parens: `feat(anthropic): ...`, `fix(mcp): ...`. Keep the subject under ~70 chars; put detail in the body explaining *why* and what verification you did.

### Developer Certificate of Origin (DCO)

All commits must be **signed off** under the [Developer Certificate of Origin](https://developercertificate.org/). The DCO is a lightweight assertion that you wrote the patch (or have the right to submit it under the project's Apache-2.0 license) — it's a `Signed-off-by:` trailer in the commit message, not a cryptographic signature.

Sign off by passing `-s` to `git commit`:

```bash
git commit -s -m "feat(anthropic): add prompt caching toggle"
```

…which appends:

```
Signed-off-by: Your Name <you@example.com>
```

The name and email must match your `git config user.name` / `user.email`. If you forget, amend with `git commit --amend -s` (single commit) or rebase with `-x 'git commit --amend -s --no-edit'` (multiple).

### No AI-agent attribution

Commits and PRs carry no AI-agent attribution: no `Co-authored-by:` naming an AI tool, no "Generated with" footer, no agent as commit author, and no trailer marking the work as agent-authored. Author the work under your own name. The required `agent attribution` check (`dev/ci/presubmits/verify-no-agent-attribution`) scans every commit on your branch plus the PR title and body. It checks every commit, not just the last one, because a squash merge copies each branch commit's co-authors into `main`. Commits on `main` are scanned again after they land, and a hit opens an issue. Many AI coding tools add a co-author trailer by default, so turn that off in your tool's settings. A human co-author is fine.

### License headers

Every source file carries the full Apache 2.0 header attributed to Google LLC:

```
// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
```

`golangci-lint` enforces this on `.go` files automatically via the `goheader` linter. For new shell, YAML, or Python files, run `dev/tools/add-license-headers` once — it's idempotent and normalizes any existing header (including the older SPDX-shorthand variant) to the canonical form. See [`dev/README.md`](./dev/README.md#license-headers) for the full rules.

### Tests

- Unit tests live next to the code (`*_test.go`).
- Provider-gated tests (e.g. `pkg/models/anthropic/vertex_test.go`) skip cleanly when their creds aren't present, so the default test run needs no network and no API keys.
- Non-trivial work starts with a `docs/<feature>-design.md` that has a "Settled decisions" section and an "Out of scope" list, registered in `docs/README.md` (see `AGENTS.md`).
- A new feature without a test is not done. A new bug fix without a regression test makes it easy for the bug to come back.

#### Config-only recipes

A recipe under `examples/` is validated by two things:

- **Its own `recipe_test.go`** — a credential-free loader test asserting the recipe's specific claims (see `examples/gke-troubleshoot-agent/recipe_test.go`). No cluster, no LLM, no cloud creds; it runs in the normal `test-unit` presubmit.
- **`examples/internal/recipecheck`** — an *executability* gate that discovers every config root under `examples/` automatically and fails on any tool or CLI the skill content names that the recipe's own config cannot produce. A new recipe is covered the day it lands; you do not register it anywhere.

The second exists because structure-only validation let a recipe ship a `kubectl` runbook while its own `tools.disable` list removed `bash` (#644). If your recipe trips it, fix the content or the config — don't add a waiver. Waivers are for vendored content the repo deliberately does not edit, they require a written reason, and the waived count is logged on every run.

It scans skill trees only. `AGENTS.md` is excluded because a hardened persona states its limits by naming them ("no `kubectl`, no `gcloud`"), so scanning it flags correct recipes — which means a promise made *in the persona* is still on you to check. Write skill-content limits without naming a CLI ("there is no shell to fall back to") and the checker stays quiet.

#### Runnable examples

An example *program* under `examples/` — a directory with a `main.go` — is either run by CI or excluded with a written reason. There is no third state.

`dev/ci/presubmits/examples-smoke` builds and runs every program `examples/internal/smokeset` marks runnable, with no arguments and no credentials, and fails on any non-zero exit. If you add a `main.go` anywhere under `examples/` (outside `internal/` and `testdata/`), add a line to `smokeset.Entries` named by its path relative to `examples/` (`basic`, `embed/slim`, `deploy/ax/entrypoint`): `Run` if it finishes unattended against the scripted mock provider, or `Skip` with the reason it can't (needs a real key, binds a listener, wants an argument). The test in that package fails on an example it has never heard of, so this is not something you can forget. `dev/tools/examples-smoke --print` shows the current table.

This exists because `go build ./...` proved the examples *compiled* while `examples/parallel-spawn` sat exiting 1 with a README advertising "Exits 0" (#852). Note what the gate does not prove: that the example demonstrates what its README says. If your example can check its own result — "expected 3 spawned subagents, got 0" — make it check, because that is the part an exit code cannot supply.

## Project layout

- `cmd/core-agent/` — reference CLI binary.
- `agent/`, `instruction/`, `config/`, `permissions/`, `tools/`, `mcp/`, `skills/`, `models/`, `telemetry/`, `usage/`, `session/`, `runner/` — library packages.
- `examples/` — minimal library-use examples.
- `dev/` — local + CI tooling (run from here, don't reinvent).
- `docs/` — internal design docs, assessments and UAT records.
- `docs/site/` — Astro Starlight source for the published documentation site.
- `.github/workflows/` — thin delegators to `dev/ci/presubmits/`.

For deeper context on conventions and gotchas, read [`AGENTS.md`](./AGENTS.md).

## License

By contributing, you agree that your contributions will be licensed under the [Apache License 2.0](./LICENSE).
