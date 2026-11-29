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
# Compose release notes for a tagged release.
#
# Stable tags (vX.Y.Z): carve the matching `## [X.Y.Z]` section out
# of CHANGELOG.md. Fail loudly if the section is missing.
#
# Pre-release tags (vX.Y.Z-dev.N, -rc.N, -alpha.N, -beta.N): if a
# matching `## [X.Y.Z-…]` section exists in CHANGELOG.md use it as-is;
# otherwise render any fragments in `changelog.d/` (falling back to
# `## [Unreleased]` on pre-fragment checkouts) as the narrative and
# auto-append a PR list from `git log LAST_STABLE..TAG` grouped by
# conventional-commit type. Never hard-fail on missing section — dev
# tags are cut frequently and shouldn't require a per-tag CHANGELOG edit.
#
# Both paths append the install/verify footer template with @TAG@ /
# @VERSION@ placeholders substituted.
#
# Usage: compose-release-notes.sh TAG NOTES_PATH [CHANGELOG_PATH] [FOOTER_PATH]
#   TAG           — the git tag (e.g. v2.6.0 or v2.7.0-dev.3)
#   NOTES_PATH    — where to write the composed notes markdown
#   CHANGELOG_PATH— path to CHANGELOG.md (default: ./CHANGELOG.md)
#   FOOTER_PATH   — path to install-verify-footer.md.tmpl
#                   (default: ./dev/release/install-verify-footer.md.tmpl)
#
# Env:
#   REPO_URL      — https://github.com/… base for PR links
#                   (default: https://github.com/go-steer/core-agent)
#
# Exits non-zero when: tag format is invalid; the CHANGELOG has no
# matching stable section (pre-release path never fails on that).

set -euo pipefail

TAG="${1:?TAG required (vX.Y.Z or vX.Y.Z-pre)}"
NOTES="${2:?NOTES_PATH required}"
CHANGELOG="${3:-CHANGELOG.md}"
FOOTER="${4:-dev/release/install-verify-footer.md.tmpl}"
CHANGELOG_DIR="${CHANGELOG_DIR:-$(dirname "$CHANGELOG")/changelog.d}"
REPO_URL="${REPO_URL:-https://github.com/go-steer/core-agent}"
FOLD_HELPER="$(cd "$(dirname "$0")" && pwd)/fold-fragments.py"

# Reject malformed tags (this also catches e.g. `vfoo.bar.baz`).
if [[ ! "$TAG" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.]+)?$ ]]; then
  echo "::error::expected vX.Y.Z or vX.Y.Z-<pre>, got: ${TAG}" >&2
  exit 1
fi

VERSION="${TAG#v}"          # e.g. 2.7.0-dev.3
BASE_VERSION="${VERSION%%-*}" # e.g. 2.7.0

IS_PRERELEASE=0
if [[ "$VERSION" == *-* ]]; then
  IS_PRERELEASE=1
fi

# Extract a `## [VERSION]` section from a CHANGELOG-shaped stream on
# stdin. Enters on `## [VERSION]`, stops at the next `## [`.
extract_section() {
  local ver="$1"
  awk -v ver="$ver" '
    $0 ~ "^## \\[" ver "\\]" { in_section=1; print; next }
    in_section && /^## \[/    { exit }
    in_section                { print }
  '
}

# Extract a `### NAME` subsection from a single CHANGELOG section on
# stdin. Stops at the next ATX heading, so `### Breaking Changes` ends
# where `### Changes by Kind` begins.
#
# Fence-aware: a ``` block's contents are passed through verbatim, so a
# shell snippet whose `# comment` line would otherwise read as a heading
# can't truncate the subsection. CHANGELOG.md has no fenced blocks today
# — this is so that adding one later doesn't silently shorten a release
# body months after the fact.
extract_subsection() {
  local name="$1"
  awk -v name="$name" '
    /^[[:space:]]*```/         { fence = !fence }
    !fence && $0 == "### " name { in_sub=1; print; next }
    in_sub && !fence && /^#+ / { exit }
    in_sub                     { print }
  '
}

# Extract breaking changes from a single CHANGELOG section on stdin.
# Combines any explicit `### Breaking Changes` subsection (preserving
# fenced blocks verbatim) with any top-level `- **BREAKING:**` bullets
# outside that subsection (for example under `#### Changed` in a
# promoted pre-release section cut by `cut-dev-tag.sh`, where the
# markers remain in CHANGELOG.md for `verify-apidiff` and `cut-ga-tag.sh`).
extract_breaking_section() {
  local section explicit marked
  section="$(cat)"
  explicit="$(printf '%s\n' "$section" | extract_subsection 'Breaking Changes' || true)"
  marked="$(printf '%s\n' "$section" | awk '
    /^[[:space:]]*```/ {
      fence = !fence
      if (in_bullet) print
      next
    }
    !fence && $0 == "### Breaking Changes" { in_brk=1; in_bullet=0; next }
    !fence && in_brk && /^#+ /             { in_brk=0 }
    in_brk                                 { next }
    !fence && /^-[[:space:]]+\*\*BREAKING:\*\*/ {
      in_bullet = 1
      print
      next
    }
    in_bullet {
      if (!fence && /^[^[:space:]]/) {
        in_bullet = 0
      } else if (fence || /^[[:space:]]+[^[:space:]]/) {
        print
        next
      } else {
        in_bullet = 0
      }
    }
  ' || true)"

  if [[ -n "$explicit" && -n "$marked" ]]; then
    printf '%s\n%s\n' "$explicit" "$marked"
  elif [[ -n "$explicit" ]]; then
    printf '%s\n' "$explicit"
  elif [[ -n "$marked" ]]; then
    printf '### Breaking Changes\n\n%s\n' "$marked"
  fi
}

# Extract a section's lead narrative from a single CHANGELOG section on
# stdin: everything between the `## [VERSION]` heading and the first
# `###` subsection, with the blank line under the heading dropped.
#
# For a GA that is the hand-written operator summary cut-ga-tag.sh
# leaves a placeholder for — the only prose on the release page that
# says what the release is about. Most pre-releases have none, and the
# result is empty.
#
# Fence-aware for the same reason extract_subsection is.
extract_lead() {
  awk '
    /^[[:space:]]*```/          { fence = !fence }
    !fence && /^## \[/          { in_lead=1; next }
    in_lead && !fence && /^#+ / { exit }
    in_lead {
      if (!started && $0 ~ /^[[:space:]]*$/) next
      started = 1
      print
    }
  '
}

# Find the newest stable tag (no `-pre` suffix) whose version sorts
# strictly below the given ref's. Returns empty if none found.
#
# Ordered by version, not by ancestry. A GA tag is not always an
# ancestor of the next release's tree: v2.8.0 was cut at the
# v2.8.0-dev.7 commit rather than at `main` HEAD, to keep un-UAT'd work
# out of the GA binary. Under `--merged` that tag is invisible from
# `main`, so the range silently widens to the release before it — the
# v2.9.0 notes would have been headed "Commits since v2.7.0" and listed
# 375 commits instead of 225, crediting two releases' contributors.
#
# The ref's own pre-release suffix is stripped first, so composing
# notes for v2.9.0-dev.6 anchors on v2.8.0 even once v2.9.0 is tagged.
last_stable_before() {
  local ref="$1"
  local base="${ref%%-*}"
  {
    git tag --list 'v[0-9]*.[0-9]*.[0-9]*' | grep -v -- '-' || true
    printf '%s\n' "$base"
  } | sort -u -V \
    | awk -v base="$base" '
        $0 == base { exit }
        { last = $0 }
        END { if (last != "") print last }
      '
}

# Path to the git-cliff config that ships alongside this script.
# Located next to compose-release-notes.sh so both stay together.
CLIFF_CONFIG="$(dirname "$0")/cliff.toml"
HARNESS_RATIO="$(cd "$(dirname "$0")/../tools" && pwd)/harness-ratio"

# Emit the "### Harness vs Product LOC" section for the tag range (#1383).
render_harness_ratio() {
  local start_ref="$1" end_ref="$2"
  if [[ ! -x "$HARNESS_RATIO" ]]; then
    return
  fi
  "$HARNESS_RATIO" --markdown "$start_ref" "$end_ref" 2>/dev/null || true
}

# Emit the K8s-style grouped PR list for the tag range via git-cliff.
# Used as the fallback body when compose's primary CHANGELOG-section
# extraction finds nothing. Replaces the ~90-line render_changes_by_kind
# / render_bullet / classify_type bash helpers deleted in this PR;
# git-cliff handles group ordering, PR-link injection, and
# subject-cleanup via cliff.toml's template.
#
# Args: START_REF (exclusive) END_REF (inclusive; usually a tag).
render_range_with_cliff() {
  local start_ref="$1" end_ref="$2"
  if ! command -v git-cliff >/dev/null 2>&1; then
    echo "_git-cliff not on \$PATH — skipping auto-generated PR list. "
    echo "See ${CLIFF_CONFIG} for install instructions._"
    return
  fi
  local range="${end_ref}"
  if [[ -n "$start_ref" ]]; then
    range="${start_ref}..${end_ref}"
  fi
  # --tag pins the output header to the target release version even
  # when the tag doesn't yet exist locally (release workflows tag
  # then invoke compose in the same job). Errors surface on stderr;
  # empty output surfaces the "no commits in range" case above.
  git-cliff \
    --config "$CLIFF_CONFIG" \
    --tag "$end_ref" \
    "$range" 2>/dev/null \
    | sed '/^$/N;/^\n$/D'  # collapse consecutive blank lines
}

# Emit a "### Contributors" trailer listing unique commit authors in
# the range. Fires on both the primary (CHANGELOG-driven) and fallback
# paths so every release credits the folks whose PRs landed.
#
# Deliberately independent of git-cliff — a shell one-liner covers
# this and keeps the trailer working even when git-cliff is absent.
render_contributors() {
  local start_ref="$1" end_ref="$2"
  local range="${end_ref}"
  if [[ -n "$start_ref" ]]; then
    range="${start_ref}..${end_ref}"
  fi
  local authors
  authors="$(git log --format='%aN' "$range" 2>/dev/null | sort -u)"
  if [[ -z "$authors" ]]; then
    return
  fi
  echo "### Contributors"
  echo
  while IFS= read -r name; do
    [[ -z "$name" ]] && continue
    printf -- '- %s\n' "$name"
  done <<<"$authors"
  echo
}

# Which source actually supplied the narrative — `$VERSION` section in
# CHANGELOG.md normally, `fragments` when rendering `changelog.d/*.md`,
# `unreleased` on legacy checkouts with bullets in `## [Unreleased]`, or
# `none` when no narrative exists. The overflow guard below re-reads the
# same source so it never silently drops Breaking Changes.
SECTION_NAME="$VERSION"
NARRATIVE_SOURCE="section"

# ────────── stable path ──────────
if [[ "$IS_PRERELEASE" -eq 0 ]]; then
  extract_section "$VERSION" < "$CHANGELOG" > "$NOTES"
  if [[ ! -s "$NOTES" ]]; then
    echo "::error::no CHANGELOG.md section [${VERSION}] found in ${CHANGELOG}" >&2
    exit 1
  fi

# ────────── pre-release path ──────────
else
  # Prefer an explicit `## [X.Y.Z-pre]` section if the operator promoted
  # one; otherwise render any `changelog.d/*.md` fragments (or fall back
  # to legacy `## [Unreleased]` prose) and follow with an auto-generated
  # PR list produced by git-cliff.
  extract_section "$VERSION" < "$CHANGELOG" > "$NOTES"
  if [[ ! -s "$NOTES" ]]; then
    FRAGMENT_NARRATIVE=""
    if [[ -d "$CHANGELOG_DIR" ]]; then
      FRAGMENT_NARRATIVE="$(python3 "$FOLD_HELPER" render --changelog-dir "$CHANGELOG_DIR")"
    fi
    if [[ -n "$FRAGMENT_NARRATIVE" ]]; then
      NARRATIVE_SOURCE="fragments"
      NARRATIVE_BODY="$FRAGMENT_NARRATIVE"
    else
      SECTION_NAME="Unreleased"
      UNRELEASED="$(extract_section "Unreleased" < "$CHANGELOG" || true)"
      UNRELEASED_BODY="$(printf '%s\n' "$UNRELEASED" | sed -E '1,2d')"
      UNRELEASED_REAL="$(printf '%s\n' "$UNRELEASED_BODY" \
        | grep -v '^[[:space:]]*$' \
        | grep -v '^_Unreleased entries live in ' \
        | grep -v '^_No unreleased changes' \
        || true)"
      if [[ -n "$UNRELEASED_REAL" ]]; then
        NARRATIVE_SOURCE="unreleased"
        NARRATIVE_BODY="$UNRELEASED_BODY"
      else
        NARRATIVE_SOURCE="none"
        NARRATIVE_BODY="Pre-release build of ${BASE_VERSION}."
      fi
    fi

    LAST_STABLE="$(last_stable_before "$TAG" || true)"
    {
      printf '## Pre-release [%s]\n\n' "$VERSION"
      printf '%s\n\n' "$NARRATIVE_BODY"

      # Auto-generated PR list from git log range (git-cliff-driven).
      # Section header differs by whether we found a stable ancestor
      # to anchor the range against.
      if [[ -n "$LAST_STABLE" ]]; then
        printf '## Commits since %s\n\n' "$LAST_STABLE"
      else
        printf '## Commits in this pre-release\n\n'
      fi
      render_range_with_cliff "$LAST_STABLE" "$TAG"
    } > "$NOTES"
  fi
fi

# Append contributor trailer to BOTH paths — the CHANGELOG-driven
# primary path doesn't naturally credit anyone, and the git-cliff
# fallback's grouped-PR-list section already gives us the raw
# commit-author info to work with. Position between narrative +
# install footer so it reads as "and thanks to..." before the
# operator-facing install steps.
LAST_STABLE="${LAST_STABLE:-$(last_stable_before "$TAG" || true)}"
{
  echo
  render_harness_ratio "$LAST_STABLE" "$TAG"
  render_contributors "$LAST_STABLE" "$TAG"
} >> "$NOTES"

# Append the install/verify footer with placeholders substituted.
append_footer() {
  if [[ -f "$FOOTER" ]]; then
    sed \
      -e "s|@TAG@|${TAG}|g" \
      -e "s|@VERSION@|${VERSION}|g" \
      "$FOOTER" \
      >> "$1"
  fi
}
append_footer "$NOTES"

# ────────── overflow guard ──────────
#
# GitHub rejects a release body over 125,000 characters with a 422, and
# the workflow's populate step turns that into the worst possible
# outcome: the tag, the binaries and the images all publish fine, and
# the release ships with an EMPTY body.
#
# v2.9.0-dev.4 is why this exists. It carried 57 commits, this repo
# writes a long prose bullet per change, and the composed notes came to
# 158,486 characters. The 6,522-character `### Breaking Changes`
# subsection was not the problem — `### Changes by Kind` was 150,244 of
# it. A GA tag, whose notes are cumulative across every dev.N, will hit
# this sooner than a dev tag does.
#
# So the degradation keeps what an operator must read and links out for
# the rest, shedding one section at a time until it fits:
#
#   1. full notes                      (normal releases never leave here)
#   2. lead + CHANGELOG link + Breaking Changes + commit list
#   3. lead + CHANGELOG link + commit list
#   4. CHANGELOG link only
#
# Breaking Changes outranks the commit list because it is the part you
# have to read BEFORE upgrading; the exhaustive per-change prose is
# already canonical in CHANGELOG.md and loses nothing by living one
# click away. The install/verify footer survives every tier — it is the
# only part of the body anyone acts on. Tier 4 is a couple of KB, so the
# hard failure below is unreachable in practice; it exists so that a
# future edit which makes the floor unbounded fails loudly rather than
# handing GitHub another 422.
#
# The lead is the section's own opening narrative, and it survives the
# first shed because it is the only sentence on the page that says what
# the release is *about*. The v2.9.0 dry run is what added it: a GA body
# that opened cold on "the notes run past the limit, here is a link"
# threw away a 1,196-character summary to save nothing, on an 18,000-
# character body against a 125,000 limit. It is capped rather than
# trusted, so a section that opens with an essay can never displace
# Breaking Changes or push the floor over the limit.
MAX_BODY="${MAX_BODY:-125000}"
MAX_LEAD="${MAX_LEAD:-4000}"

# Bytes, not characters. This repo's prose is full of multi-byte em
# dashes, arrows and `§`, so a byte count over-reads a UTF-8 body and
# the guard errs toward degrading a release that would just barely have
# fit. That is the safe direction: the cost is a CHANGELOG link, and the
# alternative (`wc -m`) reports bytes anyway under CI's C locale.
body_chars() { wc -c < "$1" | tr -d '[:space:]'; }

# Write the compact body. $1 is the destination; $2 selects how much to
# keep: "with-breaking", "no-breaking", or "link-only".
write_compact_notes() {
  local dest="$1" keep="${2:-with-breaking}"
  local section="" lead="" breaking=""
  if [[ "$keep" != "link-only" ]]; then
    if [[ "$NARRATIVE_SOURCE" == "fragments" || "$NARRATIVE_SOURCE" == "none" ]]; then
      lead=""
    else
      section="$(extract_section "$SECTION_NAME" < "$CHANGELOG" || true)"
      lead="$(printf '%s\n' "$section" | extract_lead || true)"
      if [[ "${#lead}" -gt "$MAX_LEAD" ]]; then
        echo "::warning::${TAG}'s CHANGELOG lead is ${#lead} characters, over MAX_LEAD=${MAX_LEAD} — omitting it from the compact body" >&2
        lead=""
      fi
    fi
  fi
  if [[ "$keep" == "with-breaking" ]]; then
    if [[ "$NARRATIVE_SOURCE" == "fragments" ]]; then
      breaking="$(python3 "$FOLD_HELPER" render --breaking-only --changelog-dir "$CHANGELOG_DIR" || true)"
    elif [[ "$NARRATIVE_SOURCE" != "none" ]]; then
      breaking="$(printf '%s\n' "$section" | extract_breaking_section || true)"
    fi
  fi

  {
    if [[ "$IS_PRERELEASE" -eq 1 ]]; then
      printf '## Pre-release [%s]\n\n' "$VERSION"
    else
      printf '## [%s]\n\n' "$VERSION"
    fi
    if [[ -n "$lead" ]]; then
      printf '%s\n\n' "$lead"
    fi
    printf 'The per-change notes for this release run past GitHub'\''s %s-character\n' "$MAX_BODY"
    printf 'release-body limit, so the full detail stays in the CHANGELOG:\n\n'
    printf '**→ [CHANGELOG.md § %s](%s/blob/%s/CHANGELOG.md)**\n\n' \
      "$VERSION" "$REPO_URL" "$TAG"
    if [[ -n "$breaking" ]]; then
      printf '%s\n\n' "$breaking"
    fi
    if [[ "$keep" != "link-only" ]]; then
      if [[ -n "$LAST_STABLE" ]]; then
        printf '## Commits since %s\n\n' "$LAST_STABLE"
      else
        printf '## Commits in this release\n\n'
      fi
      render_range_with_cliff "$LAST_STABLE" "$TAG"
      echo
      render_harness_ratio "$LAST_STABLE" "$TAG"
      render_contributors "$LAST_STABLE" "$TAG"
    fi
  } > "$dest"
  append_footer "$dest"
}

if [[ "$(body_chars "$NOTES")" -gt "$MAX_BODY" ]]; then
  echo "::warning::composed notes for ${TAG} are $(body_chars "$NOTES") characters, over GitHub's ${MAX_BODY} limit — falling back to the compact body" >&2
  for keep in with-breaking no-breaking link-only; do
    write_compact_notes "$NOTES" "$keep"
    if [[ "$(body_chars "$NOTES")" -le "$MAX_BODY" ]]; then
      break
    fi
    echo "::warning::compact notes for ${TAG} still $(body_chars "$NOTES") characters at '${keep}'" >&2
  done

  if [[ "$(body_chars "$NOTES")" -gt "$MAX_BODY" ]]; then
    echo "::error::notes for ${TAG} are $(body_chars "$NOTES") characters with nothing left to shed" >&2
    exit 1
  fi
fi

echo "wrote release notes for ${TAG} to ${NOTES} ($(body_chars "$NOTES") characters)" >&2
