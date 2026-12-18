#!/usr/bin/env bash
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# Cut a GA (stable) tag by folding every pre-release section since the
# last GA — plus any remaining `changelog.d/*.md` fragments — into a
# cumulative `## [X.Y.Z]` entry, removing folded fragments, and keeping
# `## [Unreleased]` as the static pointer above it.
#
# Why the fold: a GA changelog entry should be the "since last GA"
# story an operator upgrading from vX.(Y-1).0 reads, not just what
# accumulated after the last dev tag. This was the v2.7.0 lesson —
# the first-cut GA entry only covered ~5 post-dev.5 bullets, missing
# every feature from dev.1..dev.4, and had to be rewritten by hand.
#
# What the script does:
#
#   1. Preflight guards (mirror release.yml).
#   2. Collect bullets from `changelog.d/*.md` (sorted deterministically)
#      plus every pre-release section between `## [Unreleased]` and the
#      previous GA — grouped by kind (Feature / Bug or Regression /
#      Documentation / Other (Cleanup) / Security / Changed). `.breaking.md`
#      fragments and bullets starting with `**BREAKING:**` are hoisted to
#      a top-level `### Breaking Changes` section.
#   3. Compose the new `## [X.Y.Z] — YYYY-MM-DD` section with a
#      `<HEADLINE — replace this paragraph before committing>`
#      placeholder for the operator-facing summary, the hoisted
#      breaking-changes section (if any), and the merged bullets.
#   4. Append a pre-release-history trailer listing the dev/rc tags
#      that were folded (with their original dates).
#   5. Delete the folded pre-release sections and folded fragment files.
#   6. Keep `## [Unreleased]` static above the new GA entry.
#   7. Print the git commands to commit + tag + push + do the
#      required v(X.Y+1).0-dev follow-up bump.
#
# Usage: cut-ga-tag.sh vX.Y.Z
#   e.g.: cut-ga-tag.sh v3.3.0
#
# Editorial pass after this script runs:
#   - Replace the `<HEADLINE — ...>` placeholder with a real 3-5
#     sentence operator-facing summary.
#   - Optionally sub-group bullets under theme headers within a kind
#     (e.g. `_Digest + cost attribution stack:_`) — the script leaves
#     them as one flat list per kind; sub-grouping is human editorial
#     that can't be automated meaningfully.
#
# This script edits CHANGELOG.md and removes folded fragments in place,
# showing the diff, but does NOT commit, tag, or push. Follow the printed
# steps to finish the cut.

set -euo pipefail

TAG="${1:?TAG required (e.g. v3.3.0)}"
CHANGELOG="${CHANGELOG:-CHANGELOG.md}"
CHANGELOG_DIR="${CHANGELOG_DIR:-changelog.d}"
FOLD_HELPER="$(cd "$(dirname "$0")" && pwd)/fold-fragments.py"

# Stable tags only. Pre-releases flow through cut-dev-tag.sh.
if [[ ! "$TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "error: expected vX.Y.Z (e.g. v3.3.0); got: ${TAG}" >&2
  echo "for dev / rc / pre-release tags see cut-dev-tag.sh" >&2
  exit 1
fi
VERSION="${TAG#v}"

if [[ ! -f "$CHANGELOG" ]]; then
  echo "error: ${CHANGELOG} not found (run from repo root)" >&2
  exit 1
fi

if git rev-parse -q --verify "refs/tags/${TAG}" >/dev/null; then
  echo "error: tag ${TAG} already exists" >&2
  exit 1
fi

# Preflight: run the release-time guards that .github/workflows/release.yml
# runs, BEFORE we fold fragments into CHANGELOG.md. See cut-dev-tag.sh for
# the origin story (2026-07-18 v2.7.0-dev.4 retag). Keep these two blocks in
# sync — both scripts should reject the same drift.
echo "── Preflight: release guards ────────────────────────────"

# Guard 1: pricing catalog freshness.
#
# --check compares RATES only, ignoring the UpdatedAt stamps the
# generator rewrites on every run, and writes nothing. See the same
# guard in cut-dev-tag.sh — both scripts should reject the same drift.
if [[ -x "dev/tools/verify-pricing-fresh" ]]; then
  PRICING_VERDICT="$(dev/tools/verify-pricing-fresh)"
  if [[ "$PRICING_VERDICT" == "drift=true" ]]; then
    echo "" >&2
    echo "error: the price table core-agent pins (go-steer/core-models pricing/builtin.go)" >&2
    echo "carries rates that no longer match LiteLLM." >&2
    echo "" >&2
    echo "Remediation: bump github.com/go-steer/core-models to a release with the" >&2
    echo "regenerated table (core-models' weekly pricing-regen opens that PR), then" >&2
    echo "re-run this script." >&2
    exit 1
  fi
  if [[ "$PRICING_VERDICT" != "drift=false" ]]; then
    echo "error: unexpected --check output: ${PRICING_VERDICT}" >&2
    exit 1
  fi
  echo "  pricing freshness: OK"
fi

# Guard 2: target version is next-minor (or next-major) of the latest
# GA tag. Same logic dev/ci/presubmits/verify-version-fallback uses to
# derive its expected next-target version. This catches "cut v2.9.0
# when latest is v2.7.0" typos before they become bad tags.
LATEST_GA="$(git tag --list 'v*.*.*' --sort=-v:refname \
              | grep -v '-' | head -1 || true)"
if [[ -n "$LATEST_GA" ]]; then
  if [[ ! "$LATEST_GA" =~ ^v([0-9]+)\.([0-9]+)\.([0-9]+)$ ]]; then
    echo "error: latest GA tag '${LATEST_GA}' doesn't parse as vX.Y.Z" >&2
    exit 1
  fi
  L_MAJOR="${BASH_REMATCH[1]}"
  L_MINOR="${BASH_REMATCH[2]}"
  NEXT_MINOR="v${L_MAJOR}.$((L_MINOR + 1)).0"
  NEXT_MAJOR="v$((L_MAJOR + 1)).0.0"
  if [[ "$TAG" != "$NEXT_MINOR" && "$TAG" != "$NEXT_MAJOR" ]]; then
    echo "error: ${TAG} isn't the next expected GA after ${LATEST_GA}." >&2
    echo "" >&2
    echo "Expected one of:" >&2
    echo "  ${NEXT_MINOR} (next minor)" >&2
    echo "  ${NEXT_MAJOR} (next major)" >&2
    echo "" >&2
    echo "If skipping a minor is intentional, override the check by" >&2
    echo "cutting the tag manually via docs/release-process.md steps 1-4." >&2
    exit 1
  fi
  echo "  version sequencing: OK (${LATEST_GA} → ${TAG})"
fi

# Guard 3: non-major GA releases cannot ship acknowledged API breaks
# or **BREAKING:** bullets (#1427).
IS_MAJOR=0
if [[ "$VERSION" =~ ^[0-9]+\.0\.0$ ]]; then
  IS_MAJOR=1
fi
BREAKS_FILE="${BREAKS_FILE:-dev/api-breaks.txt}"
if [[ "$IS_MAJOR" -eq 0 && -f "$BREAKS_FILE" ]]; then
  ACTIVE_BREAKS="$(awk '{ sub(/#.*/, ""); gsub(/^[[:space:]]+|[[:space:]]+$/, ""); if ($0 != "") print }' "$BREAKS_FILE")"
  if [[ -n "$ACTIVE_BREAKS" ]]; then
    echo "" >&2
    echo "error: cannot cut non-major GA release ${TAG} while ${BREAKS_FILE} has active API break entries:" >&2
    echo "${ACTIVE_BREAKS}" | sed 's/^/  /' >&2
    echo "" >&2
    echo "Incompatible changes to promised packages require a major version bump" >&2
    echo "(see docs/compatibility-policy.md)." >&2
    exit 1
  fi
fi

# Guard 4: harness-to-product LOC ratio budget (#1383).
if [[ -x "dev/tools/harness-ratio" ]]; then
  dev/tools/harness-ratio --check "${LATEST_GA:-}" HEAD
fi

echo "── Preflight OK ─────────────────────────────────────────"
echo ""

TODAY="$(git log -1 --format='%cs')"  # commit-date of HEAD, YYYY-MM-DD

python3 "$FOLD_HELPER" fold-ga \
  --changelog "$CHANGELOG" \
  --changelog-dir "$CHANGELOG_DIR" \
  --tag "$TAG" \
  --date "$TODAY"

echo ""
echo "── diff (head) ──────────────────────────────────────────"
if [[ -d "$CHANGELOG_DIR" ]]; then
  git --no-pager diff --stat -- "$CHANGELOG" "$CHANGELOG_DIR"
else
  git --no-pager diff --stat -- "$CHANGELOG"
fi
echo ""
# Capture first, truncate second. Do NOT "simplify" this back into
# `git diff … | head -60`: head closes the pipe at line 60, git dies on
# SIGPIPE, `set -o pipefail` makes 141 the pipeline's status and `set -e`
# exits the script on it. The fold is already written to disk at this
# point, so the script "fails" having succeeded, and everything below —
# the EDITORIAL PASS notice and the next-steps block, which are the only
# instructions the operator gets for the one step this script
# deliberately does not perform — never prints.
#
# The precondition is the PIPE BUFFER, not the 60-line window: head does
# not close the pipe until it has read its 60 lines and exited, so a diff
# small enough to sit in the buffer (64 KiB) is written whole and git is
# already gone by then. This repo's CHANGELOG entries are paragraphs on
# one line, and a GA fold moves enough of them to clear 64 KiB every
# time, which is why it fired on every GA fold until #1024 — and why
# `verify-release-notes` case 11 pads its fixture bullets to that length
# rather than merely writing more of them.
#
# A herestring has no writer for head to kill.
#
# `|| true` would also mask the 141, but it masks a real git failure with
# it, and this is the last point where a broken CHANGELOG is cheap to
# notice.
changelog_diff="$(git --no-pager diff -- "$CHANGELOG")"
head -60 <<<"$changelog_diff"
echo "..."
echo ""
echo "── EDITORIAL PASS REQUIRED ──────────────────────────────"
echo "The rewritten CHANGELOG contains a <HEADLINE — replace this ..."
echo "placeholder. Open ${CHANGELOG} and write the operator-facing"
echo "summary before committing. Optionally sub-group bullets by theme"
echo "within each kind (see v2.7.0 for the pattern)."
echo ""

# Derive the next post-release dev fallback so the printed follow-up
# matches what verify-version-fallback expects.
if [[ "$TAG" =~ ^v([0-9]+)\.([0-9]+)\.[0-9]+$ ]]; then
  NEXT_DEV="v${BASH_REMATCH[1]}.$((BASH_REMATCH[2] + 1)).0-dev"
else
  NEXT_DEV="v?.?.?-dev"
fi

echo "── next steps ───────────────────────────────────────────"
cat <<EOF
# 1. Edit ${CHANGELOG}: replace <HEADLINE — ...> with the release summary.
# 2. Commit on a release-prep branch and merge via PR (leave
#    internal/version/version.go at its -dev fallback pre-tag;
#    verify-version-fallback always requires a -dev fallback (${TAG}-dev
#    pre-tag, ${NEXT_DEV} post-tag) and rejects ${TAG}, while
#    GoReleaser/Dockerfiles inject ${TAG} via -ldflags):
git checkout -b chore/release-${TAG}
git add ${CHANGELOG} ${CHANGELOG_DIR}
git commit -s -m "chore(release): promote changelog.d/ to [${VERSION}]"
git push -u origin chore/release-${TAG}
#    Open and merge the PR to main.
# 3. Fetch origin/main and tag the merged commit directly:
git fetch origin main
git -c tag.gpgsign=false tag ${TAG} origin/main
git push origin ${TAG}

# 4. Immediately follow with the next-target-dev bump PR per
#    docs/release-process.md step 4 (enforced by
#    dev/ci/presubmits/verify-version-fallback):
git checkout -b chore/bump-${NEXT_DEV} origin/main
#    Edit internal/version/version.go: Version = "${NEXT_DEV}"
git add internal/version/version.go
git commit -s -m "chore: bump Version fallback to ${NEXT_DEV}"
git push -u origin chore/bump-${NEXT_DEV}
EOF
