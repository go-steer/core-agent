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
# Cut a pre-release (dev / rc / alpha / beta) tag.
#
# Mechanical fold: validate and fold all fragment files in `changelog.d/`
# into a new `## [X.Y.Z-pre] — YYYY-MM-DD` section in CHANGELOG.md, delete
# the folded fragments, leave `## [Unreleased]` as the static pointer, and
# print the git commands to commit + tag + push.
#
# Precondition: `changelog.d/` must contain at least one fragment file
# (contributors add a fragment per user-visible PR, per AGENTS.md). If
# `changelog.d/` is empty, we bail early — the dev tag needs release notes,
# and this script is intentionally not the thing that invents them.
#
# Usage: cut-dev-tag.sh vX.Y.Z-<pre>
#   e.g.: cut-dev-tag.sh v3.3.0-dev.1
#
# This script edits CHANGELOG.md and removes folded fragments in place,
# showing the diff, but does NOT commit, tag, or push. Follow the printed
# steps to finish the cut.

set -euo pipefail

TAG="${1:?TAG required (e.g. v3.3.0-dev.1)}"
CHANGELOG="${CHANGELOG:-CHANGELOG.md}"
CHANGELOG_DIR="${CHANGELOG_DIR:-changelog.d}"
FOLD_HELPER="$(cd "$(dirname "$0")" && pwd)/fold-fragments.py"

# Pre-release tags only. Stable tags flow through docs/release-process.md.
if [[ ! "$TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+-[A-Za-z0-9.]+$ ]]; then
  echo "error: expected vX.Y.Z-<pre> (e.g. v3.3.0-dev.1); got: ${TAG}" >&2
  echo "for stable releases see docs/release-process.md" >&2
  exit 1
fi
VERSION="${TAG#v}"

if [[ ! -f "$CHANGELOG" ]]; then
  echo "error: ${CHANGELOG} not found (run from repo root)" >&2
  exit 1
fi

# Refuse to overwrite an existing tag.
if git rev-parse -q --verify "refs/tags/${TAG}" >/dev/null; then
  echo "error: tag ${TAG} already exists" >&2
  exit 1
fi

# Preflight: run the release-time guards that .github/workflows/release.yml
# runs, BEFORE we fold fragments into CHANGELOG.md. Motivation (2026-07-18
# retag): the v2.7.0-dev.4 tag got cut on a day when the builtin price table
# was 3 days stale relative to LiteLLM's current catalog. The pricing-freshness
# guard in release.yml rejected the build, forcing a retag. Running the same
# guard here catches the drift locally in ~10s instead of a 4-minute CI
# round-trip that ends in a broken tag.
#
# Guards mirrored from release.yml — keep in sync when new guards land
# there. Each one prints its own remediation on failure.
echo "── Preflight: release guards ────────────────────────────"

# Guard 1: pricing catalog freshness. Same command release.yml runs.
# The table and its generator live in go-steer/core-models; the guard
# checks the version go.mod pins. Skips if the helper isn't present
# (older checkouts) so retroactive dev-tag operators aren't blocked.
#
# --check compares RATES only: it ignores the UpdatedAt stamps the
# generator rewrites on every run, so cutting a tag on a day you
# didn't happen to regenerate is no longer an error. It also writes
# nothing, so this guard no longer dirties the worktree on its way
# past. Verdict is on stdout; a non-zero exit means the check failed
# to run, and `set -e` aborts the cut.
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

# Guard 2: harness-to-product LOC ratio budget (#1383).
if [[ -x "dev/tools/harness-ratio" ]]; then
  dev/tools/harness-ratio --check
fi

# (Add new preflight guards above this line as they get added to
# release.yml. Keep this section short — the tag-cut script is not the
# place for expensive checks.)
echo "── Preflight OK ─────────────────────────────────────────"
echo ""

TODAY="$(git log -1 --format='%cs')"  # commit-date of HEAD, YYYY-MM-DD

python3 "$FOLD_HELPER" fold-dev \
  --changelog "$CHANGELOG" \
  --changelog-dir "$CHANGELOG_DIR" \
  --tag "$TAG" \
  --date "$TODAY"

# Show what changed so the human can eyeball before committing.
# Capture before head to avoid SIGPIPE under `set -o pipefail` (#1024).
echo ""
echo "── diff ─────────────────────────────────────────────────"
git --no-pager diff --stat -- "$CHANGELOG" "$CHANGELOG_DIR"
echo ""
changelog_diff="$(git --no-pager diff -- "$CHANGELOG")"
head -40 <<<"$changelog_diff"
echo "..."
echo "── next steps ───────────────────────────────────────────"
cat <<EOF
git add ${CHANGELOG} ${CHANGELOG_DIR}
git commit -s -m "chore(changelog): promote changelog.d/ to [${VERSION}]"
git -c tag.gpgsign=false tag ${TAG}
git push origin main ${TAG}
EOF
