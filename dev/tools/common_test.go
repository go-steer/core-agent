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

// Package tools_test contains unit tests for the repository's dev/tools
// verification and formatting scripts.
package tools_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = cleanGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func cleanGitEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GOTOOLCHAIN":
			continue
		}
		env = append(env, kv)
	}
	return env
}

func initGitRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "init", "-q", "-b", "main")
	runGit(t, dir, "config", "user.name", "Test Author")
	runGit(t, dir, "config", "user.email", "test@example.com")
	runGit(t, dir, "config", "commit.gpgsign", "false")
}

func copyTool(t *testing.T, dstRepo, name string) {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("read dev/tools/%s: %v", name, err)
	}
	dst := filepath.Join(dstRepo, "dev", "tools", name)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func evalPath(t *testing.T, p string) string {
	t.Helper()
	got, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatalf("EvalSymlinks(%s): %v", p, err)
	}
	return got
}

func relPath(t *testing.T, base, target string) string {
	t.Helper()
	rel, err := filepath.Rel(base, target)
	if err != nil {
		t.Fatalf("Rel(%s, %s): %v", base, target, err)
	}
	if filepath.IsAbs(rel) {
		t.Fatalf("expected relative path from %s to %s, got %s", base, target, rel)
	}
	return rel
}

func runBash(t *testing.T, dir string, extraEnv []string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command("bash", args...)
	cmd.Dir = dir
	cmd.Env = append(cleanGitEnv(), extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), err
}

// TestRepoRoot_RelativePathFromOutsideRoot is the regression test for #1276:
// invoking a dev/tools script by a relative path from outside the repo root
// (or from a subdirectory) must resolve repo_root() to THAT checkout or
// worktree — including on calls made after `cd "$(repo_root)"`.
func TestRepoRoot_RelativePathFromOutsideRoot(t *testing.T) {
	t.Parallel()

	tmp := evalPath(t, t.TempDir())
	plain := filepath.Join(tmp, "plain")
	outside := filepath.Join(tmp, "outside", "nested")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}

	initGitRepo(t, plain)
	copyTool(t, plain, "common.sh")
	copyTool(t, plain, "verify-go-toolchain")
	// Script mimicking real dev/tools/* callers: source common.sh, cd to
	// repo_root, then call repo_root() again (as verify-go-toolchain does
	// through resolve_toolchain).
	const probeScript = "#!/usr/bin/env bash\n" +
		"set -euo pipefail\n" +
		". \"$(dirname \"$0\")/common.sh\"\n" +
		"first=\"$(repo_root)\"\n" +
		"cd \"${first}\"\n" +
		"second=\"$(repo_root)\"\n" +
		"printf '%s\\n%s\\n' \"${first}\" \"${second}\"\n"
	writeFile(t, filepath.Join(plain, "dev", "tools", "probe-root"), probeScript, 0o755)
	writeFile(t, filepath.Join(plain, "go.mod"), "module example.com/plain\n\ngo 1.26.1\n", 0o644)
	writeFile(t, filepath.Join(plain, "dev", "uat", "selfdev-soak", "README.md"), "marker\n", 0o644)
	runGit(t, plain, "add", ".")
	runGit(t, plain, "commit", "-qm", "init plain")

	// Nested worktree three levels below plain (same depth as .claude/worktrees/<name>):
	// on the pre-fix code, `../../../dev/tools` from the worktree root walked up
	// into `plain` and silently answered with `plain`'s go.mod (1.26.1) instead of
	// the worktree's (1.26.2).
	nestedWT := filepath.Join(plain, ".claude", "worktrees", "nested")
	runGit(t, plain, "worktree", "add", "-q", nestedWT, "-b", "nested-wt")
	writeFile(t, filepath.Join(nestedWT, "go.mod"), "module example.com/nested\n\ngo 1.26.2\n", 0o644)
	runGit(t, nestedWT, "commit", "-qam", "bump nested go.mod")

	// Sibling worktree outside the main checkout.
	siblingWT := filepath.Join(tmp, "sibling-wt")
	runGit(t, plain, "worktree", "add", "-q", siblingWT, "-b", "sibling-wt")
	writeFile(t, filepath.Join(siblingWT, "go.mod"), "module example.com/sibling\n\ngo 1.26.3\n", 0o644)
	runGit(t, siblingWT, "commit", "-qam", "bump sibling go.mod")

	// Symlink to plain checkout.
	symPlain := filepath.Join(tmp, "sym-plain")
	if err := os.Symlink(plain, symPlain); err != nil {
		t.Fatal(err)
	}

	tmpDir := evalPath(t, os.TempDir())

	cases := []struct {
		name        string
		runDir      string
		targetRepo  string
		explicitRel string // optional explicit relative prefix to dev/tools (e.g. "../../../dev/tools")
		wantRoot    string
		wantVersion string
		extraEnv    []string
	}{
		{
			name:        "plain_checkout_from_tmp",
			runDir:      tmpDir,
			targetRepo:  plain,
			wantRoot:    plain,
			wantVersion: "1.26.1",
		},
		{
			name:        "plain_checkout_from_outside_dir",
			runDir:      outside,
			targetRepo:  plain,
			wantRoot:    plain,
			wantVersion: "1.26.1",
		},
		{
			name:        "nested_worktree_from_tmp",
			runDir:      tmpDir,
			targetRepo:  nestedWT,
			wantRoot:    nestedWT,
			wantVersion: "1.26.2",
		},
		{
			name:        "nested_worktree_from_deep_subdir_silent_walkup",
			runDir:      filepath.Join(nestedWT, "dev", "uat", "selfdev-soak"),
			targetRepo:  nestedWT,
			explicitRel: filepath.Join("..", "..", "..", "dev", "tools"),
			wantRoot:    nestedWT,
			wantVersion: "1.26.2",
		},
		{
			name:        "sibling_worktree_from_tmp",
			runDir:      tmpDir,
			targetRepo:  siblingWT,
			wantRoot:    siblingWT,
			wantVersion: "1.26.3",
		},
		{
			// Run from tmp so toolsRel is "sym-plain/dev/tools" (no leading /
			// or ./ or ../), which actually consults CDPATH under POSIX cd.
			name:        "symlinked_checkout_with_CDPATH_and_GIT_DIR",
			runDir:      tmp,
			targetRepo:  symPlain,
			wantRoot:    plain,
			wantVersion: "1.26.1",
			extraEnv: []string{
				"CDPATH=" + outside + ":" + tmp,
				"GIT_DIR=" + filepath.Join(tmp, "bogus.git"),
				"GIT_WORK_TREE=" + outside,
				"GIT_CEILING_DIRECTORIES=" + plain,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			toolsRel := tc.explicitRel
			if toolsRel == "" {
				toolsRel = relPath(t, tc.runDir, filepath.Join(tc.targetRepo, "dev", "tools"))
			}
			probeRel := filepath.Join(toolsRel, "probe-root")
			out, stderr, err := runBash(t, tc.runDir, tc.extraEnv, probeRel)
			if err != nil {
				t.Fatalf("probe-root (%s from %s): %v\nstderr: %s", probeRel, tc.runDir, err, stderr)
			}
			lines := strings.Split(out, "\n")
			if len(lines) != 2 {
				t.Fatalf("probe-root returned %d line(s) (%q), want 2", len(lines), out)
			}
			if lines[0] != tc.wantRoot || lines[1] != tc.wantRoot {
				t.Errorf("repo_root() = [%q, %q], want [%q, %q]", lines[0], lines[1], tc.wantRoot, tc.wantRoot)
			}

			tcRel := filepath.Join(toolsRel, "verify-go-toolchain")
			gotVer, stderr, err := runBash(t, tc.runDir, tc.extraEnv, tcRel, "--print")
			if err != nil {
				t.Fatalf("verify-go-toolchain --print (%s from %s): %v\nstderr: %s", tcRel, tc.runDir, err, stderr)
			}
			if gotVer != tc.wantVersion {
				t.Errorf("verify-go-toolchain --print = %q, want %q", gotVer, tc.wantVersion)
			}

			if _, stderr, err := runBash(t, tc.runDir, tc.extraEnv, tcRel, "--self-test"); err != nil {
				t.Fatalf("verify-go-toolchain --self-test (%s from %s): %v\nstderr: %s", tcRel, tc.runDir, err, stderr)
			}
		})
	}
}
