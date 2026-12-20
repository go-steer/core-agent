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

# Shared helpers for dev/tools/* scripts.
#
# Source this from each tool with:
#   . "$(dirname "$0")/common.sh"
#
# Provides:
#   repo_root          — absolute path to the git working tree root
#   resolve_toolchain  — the Go version go.mod pins us to (e.g. 1.26.6)
#   ensure_tool        — go install <pkg>@<ver> if the binary isn't on PATH
#   run_step           — run a command + print a "▸ name" header (for ci aggregator)
#   run_on_go_files    — run a formatter over this worktree's existing .go files
#
# Sourcing this also exports GOTOOLCHAIN, pinning every go command these
# scripts run to the toolchain go.mod names. See pin_toolchain below.

set -euo pipefail

# Capture common.sh's own physical directory once, at source time, before the
# caller runs `cd "$(repo_root)"` (or any other `cd`). Leaving ${BASH_SOURCE[0]}
# unresolved until repo_root() is called breaks any relative-path invocation
# from outside the repo root on the second call — in a git worktree nested
# under the main checkout, the relative path can even walk up into the main
# checkout and answer with the wrong repo (#1276).
_COMMON_SH_DIR="$(unset CDPATH; cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
_REPO_ROOT="$(unset GIT_DIR GIT_WORK_TREE GIT_COMMON_DIR GIT_INDEX_FILE GIT_CEILING_DIRECTORIES; git -C "${_COMMON_SH_DIR}" rev-parse --show-toplevel)"

repo_root() {
  printf '%s\n' "${_REPO_ROOT}"
}

# resolve_toolchain — print the Go toolchain version go.mod pins us to,
# without the `go` prefix (1.26.6).
#
# go.mod carries two versions and they mean different things:
#
#   go 1.26.4          — the language compatibility floor.
#   toolchain go1.26.6 — the toolchain we actually build with.
#
# Stdlib CVEs are fixed by toolchain patch releases, so the second line
# is the one that decides whether a shipped binary is vulnerable. Read
# the first one by mistake and CI stays green while the published image
# ships a stdlib that govulncheck already knows about (#736). This is
# the one place that distinction is encoded; everything else calls here.
#
# Falls back to the `go` directive, which is what go.mod looks like when
# the two would be identical (`go mod tidy` drops a toolchain line that
# adds nothing — that is the shape this repo has had since core-tui
# v0.20.0 raised the `go` directive to meet the toolchain). A real CVE
# bump is strictly ahead of the `go` directive, so tidy keeps the
# toolchain line and the first branch takes over again.
#
# The `|| true` on each pipeline is load-bearing, not defensive noise:
# this file runs under `set -euo pipefail`, so a grep that matches
# nothing fails the pipeline, and a bare `version=$(...)` assignment
# with a non-zero status aborts the function under errexit — before the
# fallback below can run. That bug was invisible for as long as the
# `toolchain` grep always matched. Covered by
# `verify-go-toolchain --self-test`.
#
# Usage: resolve_toolchain [go.mod path]   (defaults to the repo's)
resolve_toolchain() {
  local gomod version
  gomod="${1:-$(repo_root)/go.mod}"
  if [[ ! -f "$gomod" ]]; then
    echo "resolve_toolchain: no such file: ${gomod}" >&2
    return 1
  fi
  version=$(grep -oE '^toolchain go[0-9]+\.[0-9]+(\.[0-9]+)?$' "$gomod" \
            | sed -n '1p' | sed 's/^toolchain go//' || true)
  if [[ -z "$version" ]]; then
    version=$(grep -oE '^go [0-9]+\.[0-9]+(\.[0-9]+)?$' "$gomod" \
              | sed -n '1p' | awk '{print $2}' || true)
  fi
  if [[ -z "$version" ]]; then
    echo "resolve_toolchain: no toolchain or go directive in ${gomod}" >&2
    return 1
  fi
  echo "$version"
}

# pin_toolchain — export GOTOOLCHAIN=go<pinned> unless the caller has
# already chosen one.
#
# GOTOOLCHAIN=auto (the default) treats go.mod's toolchain directive as
# a *minimum*: a machine with a newer patch release keeps using it. That
# is the wrong direction for the checks these scripts run — source-mode
# govulncheck reports against the stdlib of the toolchain running it, so
# a developer or CI runner one patch ahead of what we ship scans a
# stdlib nobody will ever download and reports green either way. Naming
# the version exactly makes every local run and every CI job agree with
# the release artifacts.
#
# A caller who sets GOTOOLCHAIN explicitly (`local` in a hermetic or
# offline builder, most likely) is left alone — that's a deliberate
# choice, and silently overriding it would trade one surprise for
# another.
pin_toolchain() {
  if [[ -n "${GOTOOLCHAIN:-}" ]]; then
    return 0
  fi
  local version
  version=$(resolve_toolchain) || return 1
  export GOTOOLCHAIN="go${version}"
}

pin_toolchain

# Pinned govulncheck release shared by verify-vuln, verify-go-toolchain, and
# the selfdev-soak image (#1595). Bump deliberately — new govulncheck releases
# can change findings or CLI behavior.
GOVULNCHECK_VERSION="${GOVULNCHECK_VERSION:-v1.11.0}"

# ensure_tool <bin-name> <go-install-target>
#
# Checks for <bin-name> on PATH; if missing, installs the pinned version
# via `go install`. Honors GOBIN, falls back to $(go env GOPATH)/bin.
# After install, prepends GOBIN to PATH for the calling shell.
ensure_tool() {
  local name="$1"
  local target="$2"
  if command -v "$name" >/dev/null 2>&1; then
    return 0
  fi
  local gobin
  gobin="${GOBIN:-$(go env GOPATH)/bin}"
  # Already installed at GOBIN but not on PATH? Just expose it.
  if [[ -x "$gobin/$name" ]]; then
    export PATH="$gobin:$PATH"
    return 0
  fi
  echo "▸ $name not found — installing $target into $gobin" >&2
  GOBIN="$gobin" go install "$target"
  export PATH="$gobin:$PATH"
  if ! command -v "$name" >/dev/null 2>&1; then
    echo "ensure_tool: $name still missing after install" >&2
    return 1
  fi
}

# run_step <label> <command...>
#
# Runs the command and prints a tidy header. Used by the ci aggregator
# so each check has a visible boundary in the output. Exit code is
# propagated.
run_step() {
  local label="$1"; shift
  printf '\n\033[1m▸ %s\033[0m\n' "$label"
  "$@"
}

# run_on_go_files <cmd> [args...]
#
# Runs `<cmd> [args...] -- <file1> <file2> ...` over every existing regular
# .go file belonging to the current worktree (git-tracked plus untracked
# non-ignored files).
#
# Walking the filesystem with `.` descends into nested git worktrees (such as
# .worktrees/* and .claude/worktrees/*), multiplying format time and letting
# fix-go-format rewrite other branches' files (#1160). `git ls-files` respects
# .gitignore and stops at nested git repositories (worktrees/submodules) even
# when they are not gitignored.
#
# Exits 0 without running <cmd> when no .go files exist, chunks arguments via
# xargs -0 to respect ARG_MAX and preserve special characters, clears ambient
# Git pathspec/repo overrides, skips deleted tracked files, symlinks, and
# paths traversing symlinked ancestor directories, and fails loudly if
# git ls-files or <cmd> fails.
run_on_go_files() {
  (
    set -euo pipefail
    cd -- "$(repo_root)" || exit $?
    local tmp="" filtered="" f prev="" dir="" has_symlink_parent=0 count=0
    trap '[[ -n "$tmp" ]] && rm -f "$tmp"; [[ -n "$filtered" ]] && rm -f "$filtered"' EXIT
    tmp="$(mktemp)" || exit $?
    filtered="$(mktemp)" || exit $?

    unset GIT_DIR GIT_WORK_TREE GIT_COMMON_DIR GIT_INDEX_FILE GIT_CEILING_DIRECTORIES \
      GIT_LITERAL_PATHSPECS GIT_NOGLOB_PATHSPECS GIT_GLOB_PATHSPECS GIT_ICASE_PATHSPECS
    git ls-files -z --cached --others --exclude-standard -- '*.go' > "$tmp" || exit $?

    while IFS= read -r -d '' f; do
      # Deduplicate consecutive entries (e.g. unmerged conflict stages 1/2/3).
      if [[ "$f" == "$prev" ]]; then
        continue
      fi
      prev="$f"
      # Skip deleted-on-disk tracked files, directories, and leaf symlinks.
      if [[ ! -f "$f" || -L "$f" ]]; then
        continue
      fi
      # Reject paths where any ancestor directory component inside the repo
      # is a symlink (e.g. a tracked dir replaced with a symlink into another
      # worktree, which --cached still lists and -f follows).
      dir="$f"
      has_symlink_parent=0
      while [[ "$dir" == */* ]]; do
        dir="${dir%/*}"
        if [[ -z "$dir" ]]; then
          break
        fi
        if [[ -L "$dir" ]]; then
          has_symlink_parent=1
          break
        fi
      done
      if [[ "$has_symlink_parent" -ne 0 ]]; then
        continue
      fi
      printf '%s\0' "$f"
      count=$((count + 1))
    done < "$tmp" > "$filtered"

    if [[ "$count" -eq 0 ]]; then
      exit 0
    fi
    xargs -0 "$@" -- < "$filtered"
  )
}
