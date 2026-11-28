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

package tools_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// stubGoimports logs every invocation and delegates formatting to gofmt so
// these tests stay offline (no `go install`) while still exercising real
// formatting behavior and checking the exact paths passed to goimports.
const stubGoimports = `#!/usr/bin/env bash
set -euo pipefail
printf 'CALL:' >> "${STUB_GOIMPORTS_LOG}"
printf ' %q' "$@" >> "${STUB_GOIMPORTS_LOG}"
printf '\n' >> "${STUB_GOIMPORTS_LOG}"
args=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --) args+=("$@"); break ;;
    -local) shift 2 ;;
    -local=*) shift ;;
    *) args+=("$1"); shift ;;
  esac
done
exec gofmt "${args[@]}"
`

func makeFormatEnv(t *testing.T) ([]string, string) {
	t.Helper()
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "goimports.log")
	writeFile(t, filepath.Join(binDir, "goimports"), stubGoimports, 0o755)
	env := []string{
		"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"STUB_GOIMPORTS_LOG=" + logPath,
		"GOTOOLCHAIN=local",
	}
	return env, logPath
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func setupFormatFixture(t *testing.T) string {
	t.Helper()
	repo := evalPath(t, t.TempDir())
	initGitRepo(t, repo)
	copyTool(t, repo, "common.sh")
	copyTool(t, repo, "verify-go-format")
	copyTool(t, repo, "fix-go-format")
	writeFile(t, filepath.Join(repo, "go.mod"), "module example.com/fmtfixture\n\ngo 1.26.1\n", 0o644)
	writeFile(t, filepath.Join(repo, ".gitignore"), "/.worktrees/\n.claude/\n", 0o644)
	writeFile(t, filepath.Join(repo, "main.go"), "package main\n\nfunc main() {}\n", 0o644)
	writeFile(t, filepath.Join(repo, "deleted.go"), "package main\n\nfunc deleted() {}\n", 0o644)
	writeFile(t, filepath.Join(repo, "staged_deleted.go"), "package main\n\nfunc stagedDeleted() {}\n", 0o644)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-qm", "init fixture")
	return repo
}

// TestGoFormat_IgnoresNestedWorktreesAndChecksUntracked is the regression test
// for #1160: verify-go-format and fix-go-format must ignore mis-formatted .go
// files inside nested worktrees (both gitignored and non-gitignored), skip
// deleted files and symlinks, and still check/fix untracked .go files (including
// paths with spaces and leading dashes) in the current worktree.
func TestGoFormat_IgnoresNestedWorktreesAndChecksUntracked(t *testing.T) {
	t.Parallel()

	repo := setupFormatFixture(t)
	env, logPath := makeFormatEnv(t)

	const badSrc = "package main\nfunc   bad(  ){}\n"

	// 1. Gitignored nested worktree under .worktrees/
	wtIgnored := filepath.Join(repo, ".worktrees", "other")
	runGit(t, repo, "worktree", "add", "-q", wtIgnored, "-b", "wt-ignored")
	badIgnored := filepath.Join(wtIgnored, "bad.go")
	writeFile(t, badIgnored, badSrc, 0o644)

	// 2. Gitignored nested worktree under .claude/worktrees/
	wtClaude := filepath.Join(repo, ".claude", "worktrees", "other")
	runGit(t, repo, "worktree", "add", "-q", wtClaude, "-b", "wt-claude")
	badClaude := filepath.Join(wtClaude, "bad.go")
	writeFile(t, badClaude, badSrc, 0o644)

	// 3. NON-gitignored nested worktree (nested git repo with .git file)
	wtUnignored := filepath.Join(repo, "unignored-wt")
	runGit(t, repo, "worktree", "add", "-q", wtUnignored, "-b", "wt-unignored")
	badUnignored := filepath.Join(wtUnignored, "bad.go")
	writeFile(t, badUnignored, badSrc, 0o644)

	// 4. Unstaged deletion, staged deletion, and symlink pointing into nested worktree.
	if err := os.Remove(filepath.Join(repo, "deleted.go")); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "rm", "-q", "staged_deleted.go")
	if err := os.Symlink(badIgnored, filepath.Join(repo, "link_to_wt.go")); err != nil {
		t.Fatal(err)
	}

	// Clean current tree + mis-formatted nested worktrees: verify-go-format must pass.
	if _, stderr, err := runBash(t, repo, env, "dev/tools/verify-go-format"); err != nil {
		t.Fatalf("verify-go-format failed on clean tree with dirty nested worktrees: %v\nstderr:\n%s", err, stderr)
	}
	log1 := readFileString(t, logPath)
	for _, forbidden := range []string{".worktrees", ".claude", "unignored-wt", "deleted.go", "staged_deleted.go", "link_to_wt.go"} {
		if strings.Contains(log1, forbidden) {
			t.Errorf("goimports received forbidden path %q in log:\n%s", forbidden, log1)
		}
	}
	if !strings.Contains(log1, "-local github.com/go-steer/core-agent") {
		t.Errorf("goimports log missing -local flag:\n%s", log1)
	}
	if !strings.Contains(log1, "main.go") {
		t.Errorf("goimports log missing tracked main.go:\n%s", log1)
	}

	// fix-go-format must succeed and leave every nested worktree file untouched.
	if _, stderr, err := runBash(t, repo, env, "dev/tools/fix-go-format"); err != nil {
		t.Fatalf("fix-go-format failed: %v\nstderr:\n%s", err, stderr)
	}
	for _, p := range []string{badIgnored, badClaude, badUnignored} {
		if got := readFileString(t, p); got != badSrc {
			t.Errorf("fix-go-format modified nested worktree file %s:\ngot:  %q\nwant: %q", p, got, badSrc)
		}
	}

	// Untracked mis-formatted .go files in current worktree (including spaces and
	// a leading dash) MUST fail verify-go-format and be fixed by fix-go-format.
	untracked := filepath.Join(repo, "untracked.go")
	spaced := filepath.Join(repo, "sub dir", "with spaces.go")
	dashed := filepath.Join(repo, "-leading-dash.go")
	writeFile(t, untracked, badSrc, 0o644)
	writeFile(t, spaced, "package sub\nfunc   spaced( ){}\n", 0o644)
	writeFile(t, dashed, "package main\nfunc   dashed( ){}\n", 0o644)

	_, stderr, err := runBash(t, repo, env, "dev/tools/verify-go-format")
	if err == nil {
		t.Fatal("verify-go-format passed despite mis-formatted untracked .go files")
	}
	for _, want := range []string{"untracked.go", "sub dir/with spaces.go", "-leading-dash.go"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("verify-go-format stderr missing %q:\n%s", want, stderr)
		}
	}
	for _, forbidden := range []string{".worktrees", ".claude", "unignored-wt"} {
		if strings.Contains(stderr, forbidden) {
			t.Errorf("verify-go-format stderr leaked nested worktree %q:\n%s", forbidden, stderr)
		}
	}

	// fix-go-format must fix the untracked files without touching nested worktrees.
	if _, stderr, err := runBash(t, repo, env, "dev/tools/fix-go-format"); err != nil {
		t.Fatalf("fix-go-format failed on untracked files: %v\nstderr:\n%s", err, stderr)
	}
	wantFormatted := map[string]string{
		untracked: "package main\n\nfunc bad() {}\n",
		spaced:    "package sub\n\nfunc spaced() {}\n",
		dashed:    "package main\n\nfunc dashed() {}\n",
	}
	for p, want := range wantFormatted {
		if got := readFileString(t, p); got != want {
			t.Errorf("fix-go-format did not format %s:\ngot:  %q\nwant: %q", p, got, want)
		}
	}
	if _, stderr, err := runBash(t, repo, env, "dev/tools/verify-go-format"); err != nil {
		t.Fatalf("verify-go-format failed after fix-go-format: %v\nstderr:\n%s", err, stderr)
	}
	for _, p := range []string{badIgnored, badClaude, badUnignored} {
		if got := readFileString(t, p); got != badSrc {
			t.Errorf("fix-go-format modified nested worktree file %s on second run:\ngot:  %q\nwant: %q", p, got, badSrc)
		}
	}
}

// TestGoFormat_EmptyGoFileSet ensures neither script fails or invokes
// gofmt/goimports with empty args when a repository has zero .go files.
func TestGoFormat_EmptyGoFileSet(t *testing.T) {
	t.Parallel()

	repo := evalPath(t, t.TempDir())
	initGitRepo(t, repo)
	copyTool(t, repo, "common.sh")
	copyTool(t, repo, "verify-go-format")
	copyTool(t, repo, "fix-go-format")
	writeFile(t, filepath.Join(repo, "go.mod"), "module example.com/empty\n\ngo 1.26.1\n", 0o644)
	writeFile(t, filepath.Join(repo, "README.md"), "no go files here\n", 0o644)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-qm", "init empty")

	env, logPath := makeFormatEnv(t)

	if _, stderr, err := runBash(t, repo, env, "dev/tools/verify-go-format"); err != nil {
		t.Fatalf("verify-go-format failed on repo with zero .go files: %v\nstderr:\n%s", err, stderr)
	}
	if _, stderr, err := runBash(t, repo, env, "dev/tools/fix-go-format"); err != nil {
		t.Fatalf("fix-go-format failed on repo with zero .go files: %v\nstderr:\n%s", err, stderr)
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Errorf("goimports should not have been invoked on zero .go files, log:\n%s", readFileString(t, logPath))
	}
}

// TestGoFormat_UnmergedConflictDeduplicates verifies that an unmerged index
// entry (stages 1/2/3 in git ls-files) is passed to formatters only once.
func TestGoFormat_UnmergedConflictDeduplicates(t *testing.T) {
	t.Parallel()

	repo := setupFormatFixture(t)
	env, logPath := makeFormatEnv(t)

	runGit(t, repo, "checkout", "-qb", "side")
	writeFile(t, filepath.Join(repo, "main.go"), "package main\n\nfunc main() { _ = 1 }\n", 0o644)
	runGit(t, repo, "commit", "-qam", "side change")

	runGit(t, repo, "checkout", "-q", "main")
	writeFile(t, filepath.Join(repo, "main.go"), "package main\n\nfunc main() { _ = 2 }\n", 0o644)
	runGit(t, repo, "commit", "-qam", "main change")

	// Trigger a merge conflict so main.go occupies stages 1, 2, and 3 in the index.
	cmd := exec.Command("git", "merge", "side")
	cmd.Dir = repo
	cmd.Env = cleanGitEnv()
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("expected merge conflict, got clean merge:\n%s", out)
	}
	// Resolve working tree contents cleanly without staging yet.
	writeFile(t, filepath.Join(repo, "main.go"), "package main\n\nfunc main() { _ = 3 }\n", 0o644)

	if _, stderr, err := runBash(t, repo, env, "dev/tools/verify-go-format"); err != nil {
		t.Fatalf("verify-go-format failed on unmerged conflict: %v\nstderr:\n%s", err, stderr)
	}
	logText := readFileString(t, logPath)
	if got := strings.Count(logText, "main.go"); got != 1 {
		t.Errorf("expected main.go once in goimports invocation, got %d in:\n%s", got, logText)
	}
}

// TestGoFormat_RelativePathFromOutsideRoot exercises #1160 and #1276 together:
// invoking verify-go-format and fix-go-format by a relative path from /tmp
// against a repo with a dirty nested worktree and hostile ambient git env vars.
func TestGoFormat_RelativePathFromOutsideRoot(t *testing.T) {
	t.Parallel()

	repo := setupFormatFixture(t)
	env, logPath := makeFormatEnv(t)
	// Ambient GIT_INDEX_FILE / GIT_CEILING_DIRECTORIES from another repo or
	// hook must not poison git ls-files in the target worktree.
	env = append(env,
		"GIT_INDEX_FILE="+filepath.Join(t.TempDir(), "bogus.index"),
		"GIT_CEILING_DIRECTORIES="+repo,
	)

	const badSrc = "package main\nfunc  bad( ){}\n"
	wt := filepath.Join(repo, ".worktrees", "other")
	runGit(t, repo, "worktree", "add", "-q", wt, "-b", "wt-other")
	badWT := filepath.Join(wt, "bad.go")
	writeFile(t, badWT, badSrc, 0o644)

	tmpDir := evalPath(t, os.TempDir())
	relVerify := relPath(t, tmpDir, filepath.Join(repo, "dev", "tools", "verify-go-format"))
	if _, stderr, err := runBash(t, tmpDir, env, relVerify); err != nil {
		t.Fatalf("verify-go-format (%s from %s): %v\nstderr:\n%s", relVerify, tmpDir, err, stderr)
	}
	logText := readFileString(t, logPath)
	if !strings.Contains(logText, "main.go") {
		t.Errorf("verify-go-format via relative path did not check main.go; log:\n%s", logText)
	}
	if strings.Contains(logText, ".worktrees") {
		t.Errorf("verify-go-format via relative path leaked .worktrees; log:\n%s", logText)
	}

	// Write a dirty untracked file in the target repo so fix-go-format proves
	// it actually formats the target repo while leaving the nested worktree intact.
	dirtyLocal := filepath.Join(repo, "dirty.go")
	writeFile(t, dirtyLocal, badSrc, 0o644)

	relFix := relPath(t, tmpDir, filepath.Join(repo, "dev", "tools", "fix-go-format"))
	if _, stderr, err := runBash(t, tmpDir, env, relFix); err != nil {
		t.Fatalf("fix-go-format (%s from %s): %v\nstderr:\n%s", relFix, tmpDir, err, stderr)
	}
	if got := readFileString(t, dirtyLocal); got != "package main\n\nfunc bad() {}\n" {
		t.Errorf("fix-go-format via relative path did not format dirty.go:\ngot: %q", got)
	}
	if got := readFileString(t, badWT); got != badSrc {
		t.Errorf("fix-go-format via relative path modified nested worktree file:\ngot:  %q\nwant: %q", got, badSrc)
	}
}

// TestGoFormat_FailsLoudlyWhenGitLsFilesFails ensures a git ls-files failure
// aborts verify-go-format and preserves exit status even when run_on_go_files
// is called under a conditional (`||` / `if`, where Bash suppresses `set -e`).
func TestGoFormat_FailsLoudlyWhenGitLsFilesFails(t *testing.T) {
	t.Parallel()

	repo := setupFormatFixture(t)
	env, _ := makeFormatEnv(t)

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("locate git: %v", err)
	}
	fakeBin := t.TempDir()
	fakeGit := "#!/usr/bin/env bash\n" +
		"for arg in \"$@\"; do\n" +
		"  if [[ \"$arg\" == \"ls-files\" ]]; then\n" +
		"    echo 'fatal: simulated ls-files error' >&2\n" +
		"    exit 128\n" +
		"  fi\n" +
		"done\n" +
		"exec '" + realGit + "' \"$@\"\n"
	writeFile(t, filepath.Join(fakeBin, "git"), fakeGit, 0o755)

	// Prepend fakeBin in front of the PATH returned by makeFormatEnv.
	for i, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			env[i] = "PATH=" + fakeBin + string(os.PathListSeparator) + strings.TrimPrefix(kv, "PATH=")
		}
	}

	_, stderr, runErr := runBash(t, repo, env, "dev/tools/verify-go-format")
	if runErr == nil {
		t.Fatal("verify-go-format passed when git ls-files exited 128; expected failure")
	}
	if !strings.Contains(stderr, "simulated ls-files error") {
		t.Errorf("expected simulated ls-files error in stderr, got:\n%s", stderr)
	}

	// Verify exit status is still non-zero under `||` where POSIX suppresses set -e.
	out, stderr, err := runBash(t, repo, env, "-c", ". dev/tools/common.sh; rc=0; run_on_go_files gofmt -s -l || rc=$?; echo \"$rc\"")
	if err != nil {
		t.Fatalf("unexpected shell error: %v\nstderr:\n%s", err, stderr)
	}
	if out != "128" {
		t.Errorf("run_on_go_files under || returned rc=%q, want \"128\" (stderr: %s)", out, stderr)
	}
}
