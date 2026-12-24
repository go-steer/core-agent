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

package vcs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"

	"github.com/go-steer/core-agent/v3/internal/testutil"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

// sessionToolCtx is testToolCtx with a chosen session ID.
type sessionToolCtx struct {
	*testToolCtx
	sessionID string
}

func (c *sessionToolCtx) SessionID() string { return c.sessionID }

func newSessionToolCtx(sessionID string) adkagent.Context {
	base := testutil.ApproverContext(context.Background())
	return &sessionToolCtx{
		testToolCtx: &testToolCtx{StrictContextMock: adkagent.NewStrictContextMock(base), ctx: base},
		sessionID:   sessionID,
	}
}

// invokeToolAs is invokeTool under sessionID.
func invokeToolAs(t *testing.T, byName map[string]tool.Tool, name, sessionID string, args map[string]any) (map[string]any, error) {
	t.Helper()
	rt, ok := byName[name].(runnableTool)
	if !ok {
		t.Fatalf("tool %q not found or not runnable", name)
	}
	if args == nil {
		args = map[string]any{}
	}
	return rt.Run(newSessionToolCtx(sessionID), args)
}

// ghVCSConfig is a config with one GitHub forge served by srv and its
// acme/infra repository as the gitops repository.
func ghVCSConfig(t *testing.T, srv *testGHServer, workspaceDir string) *config.Config {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "gh-token")
	if err := os.WriteFile(tokenFile, []byte(srv.token), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.VCS = config.VCSConfig{
		WorkspaceDir: workspaceDir,
		Forges: []config.VCSForgeConfig{{
			Name: "ghes", Provider: config.VCSProviderGitHub, Host: srv.Host, Scheme: "http", Port: srv.Port, TokenFile: tokenFile,
		}},
		Repositories: []config.VCSRepositoryConfig{{
			Forge: "ghes", Repository: "acme/infra", Role: config.VCSRoleGitOps, BaseBranch: "main",
		}},
	}
	return cfg
}

func buildYoloSuite(t *testing.T, cfg *config.Config, cwd string) (*Suite, *permissions.Gate, map[string]tool.Tool) {
	t.Helper()
	gate, err := permissions.FromConfig(cfg, cwd, "", nil)
	if err != nil {
		t.Fatalf("FromConfig: %v", err)
	}
	gate.SetMode(permissions.ModeYolo)
	suite, built, err := BuildSuite(cfg, gate, cwd)
	if err != nil {
		t.Fatalf("BuildSuite: %v", err)
	}
	return suite, gate, indexTools(built)
}

// destBelowWorkspace returns where vcs_clone puts the gitops repository for
// sessionID, relative to the suite's workspace directory.
func destBelowWorkspace(t *testing.T, s *Suite, sessionID string) string {
	t.Helper()
	repo, err := s.resolveRepo("")
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(s.workspaceDir, s.repoDestDir(sessionID, repo))
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("%s was removed: %v", path, err)
	}
}

// Replacing an existing checkout deletes files, so it is gated as a write:
// plan mode refuses it and the checkout survives, while a fresh clone for
// another session still works in plan mode.
func TestClone_ReplaceIsGatedAsWrite(t *testing.T) {
	t.Parallel()
	srv := newTestGHServer(t, "acme/infra", nil)
	cwd := t.TempDir()
	_, gate, byName := buildYoloSuite(t, ghVCSConfig(t, srv, ""), cwd)

	out, err := invokeTool(t, byName, "vcs_clone", nil)
	if err != nil {
		t.Fatalf("first vcs_clone: %v", err)
	}
	keep := filepath.Join(out["path"].(string), "uncommitted.txt")
	writeFile(t, keep, "work in progress\n")

	gate.SetMode(permissions.ModePlan)
	if _, err := invokeTool(t, byName, "vcs_clone", nil); err == nil {
		t.Fatal("re-clone in plan mode succeeded; want it refused as a write")
	}
	mustExist(t, keep)

	if _, err := invokeToolAs(t, byName, "vcs_clone", "another-session", nil); err != nil {
		t.Fatalf("fresh clone in plan mode: %v", err)
	}
}

// Under plan-first, a fresh clone stays allowed before record_plan, but
// replacing a checkout waits for the plan.
func TestClone_ReplaceWaitsForPlanUnderPlanFirst(t *testing.T) {
	t.Parallel()
	srv := newTestGHServer(t, "acme/infra", nil)
	cfg := ghVCSConfig(t, srv, "")
	cfg.Permissions.PlanMode = config.PlanModeRequired
	_, gate, byName := buildYoloSuite(t, cfg, t.TempDir())

	if _, err := invokeTool(t, byName, "vcs_clone", nil); err != nil {
		t.Fatalf("fresh clone before record_plan: %v", err)
	}
	if _, err := invokeTool(t, byName, "vcs_clone", nil); err == nil || !strings.Contains(err.Error(), "record_plan") {
		t.Fatalf("re-clone before record_plan err = %v, want plan-first refusal", err)
	}
	gate.MarkPlanRecorded()
	if _, err := invokeTool(t, byName, "vcs_clone", nil); err != nil {
		t.Fatalf("re-clone after record_plan: %v", err)
	}
}

// A symbolic link in the destination path cannot redirect the delete that
// replaces a checkout outside workspace_dir.
func TestClone_RefusesSymlinkedDestination(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		// link returns the lexical path to replace with a symlink to
		// outside, given the workspace dir and the destination below it.
		link func(ws, rel string) string
	}{
		{"workspace_dir inside the project", func(ws, _ string) string { return ws }},
		{"directory below workspace_dir", func(ws, rel string) string {
			return filepath.Join(ws, strings.Split(rel, string(filepath.Separator))[0])
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := newTestGHServer(t, "acme/infra", nil)
			cwd := t.TempDir()
			suite, _, byName := buildYoloSuite(t, ghVCSConfig(t, srv, ""), cwd)
			rel := destBelowWorkspace(t, suite, "test-session")

			linkPath := tc.link(suite.workspaceDir, rel)
			below, err := filepath.Rel(linkPath, filepath.Join(suite.workspaceDir, rel))
			if err != nil {
				t.Fatal(err)
			}
			// target stands in for the link target: it holds a file where
			// the destination lands when followed through the link.
			target := filepath.Join(t.TempDir(), "target")
			keep := filepath.Join(target, below, "keep.txt")
			writeFile(t, keep, "outside the workspace\n")
			if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, linkPath); err != nil {
				t.Fatal(err)
			}

			_, err = invokeTool(t, byName, "vcs_clone", nil)
			if !errors.Is(err, ErrUnsafeCloneDestination) {
				t.Errorf("vcs_clone err = %v, want ErrUnsafeCloneDestination", err)
			}
			mustExist(t, keep)
		})
	}
}

// A destination that is (or contains) the working directory, or that lies
// in a .git directory, is refused before anything is deleted.
func TestClone_RefusesProtectedDestinations(t *testing.T) {
	t.Parallel()

	t.Run("destination is the working directory", func(t *testing.T) {
		t.Parallel()
		srv := newTestGHServer(t, "acme/infra", nil)
		root := t.TempDir()
		// Learn the layout below workspace_dir, then make the working
		// directory sit exactly at the destination.
		probe, _, _ := buildYoloSuite(t, ghVCSConfig(t, srv, root), t.TempDir())
		cwd := filepath.Join(root, destBelowWorkspace(t, probe, "test-session"))
		keep := filepath.Join(cwd, "project-file.txt")
		writeFile(t, keep, "the project itself\n")

		_, _, byName := buildYoloSuite(t, ghVCSConfig(t, srv, root), cwd)
		if _, err := invokeTool(t, byName, "vcs_clone", nil); !errors.Is(err, ErrUnsafeCloneDestination) {
			t.Errorf("vcs_clone err = %v, want ErrUnsafeCloneDestination", err)
		}
		mustExist(t, keep)
	})

	t.Run("destination inside .git", func(t *testing.T) {
		t.Parallel()
		srv := newTestGHServer(t, "acme/infra", nil)
		cwd := t.TempDir()
		_, _, byName := buildYoloSuite(t, ghVCSConfig(t, srv, filepath.Join(cwd, ".git", "vcs")), cwd)
		if _, err := invokeTool(t, byName, "vcs_clone", nil); !errors.Is(err, ErrUnsafeCloneDestination) {
			t.Errorf("vcs_clone err = %v, want ErrUnsafeCloneDestination", err)
		}
	})
}

// A re-clone that fails after the old checkout was removed leaves no stale
// working copy behind for the other vcs_* tools.
func TestClone_FailedRecloneForgetsWorkspace(t *testing.T) {
	t.Parallel()
	srv := newTestGHServer(t, "acme/infra", nil)
	_, _, byName := buildYoloSuite(t, ghVCSConfig(t, srv, ""), t.TempDir())
	if _, err := invokeTool(t, byName, "vcs_clone", nil); err != nil {
		t.Fatalf("vcs_clone: %v", err)
	}
	srv.Server.Close()
	if _, err := invokeTool(t, byName, "vcs_clone", nil); err == nil {
		t.Fatal("re-clone against a stopped forge succeeded")
	}
	if _, err := invokeTool(t, byName, "vcs_status", nil); err == nil || !strings.Contains(err.Error(), "has not been cloned") {
		t.Fatalf("vcs_status after failed re-clone err = %v, want not-cloned", err)
	}
}

// Every tool that uses a working copy holds its lock for the whole call, so
// it cannot run against a tree a re-clone is replacing.
func TestWorkspaceLock_SerializesToolCalls(t *testing.T) {
	t.Parallel()
	srv := newTestGHServer(t, "acme/infra", nil)
	suite, _, byName := buildYoloSuite(t, ghVCSConfig(t, srv, ""), t.TempDir())
	if _, err := invokeTool(t, byName, "vcs_clone", nil); err != nil {
		t.Fatalf("vcs_clone: %v", err)
	}
	repo, err := suite.resolveRepo("")
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"vcs_status", "vcs_diff", "vcs_log", "vcs_clone"} {
		unlock := suite.lockWorkspace(suite.repoDestDir("test-session", repo))
		done := make(chan error, 1)
		go func() {
			_, err := invokeTool(t, byName, name, nil)
			done <- err
		}()
		select {
		case err := <-done:
			unlock()
			t.Fatalf("%s finished (err=%v) while the working copy was locked", name, err)
		case <-time.After(150 * time.Millisecond):
		}
		unlock()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s did not finish after unlock", name)
		}
	}
}

// Working copies belong to a session tree: other root sessions get their
// own, and a subagent session shares its root's.
func TestWorkspaces_ArePerSessionTree(t *testing.T) {
	t.Parallel()
	srv := newTestGHServer(t, "acme/infra", nil)
	_, _, byName := buildYoloSuite(t, ghVCSConfig(t, srv, ""), t.TempDir())

	outA, err := invokeToolAs(t, byName, "vcs_clone", "sess-a", nil)
	if err != nil {
		t.Fatalf("clone as sess-a: %v", err)
	}
	keep := filepath.Join(outA["path"].(string), "a-work.txt")
	writeFile(t, keep, "session a\n")

	outB, err := invokeToolAs(t, byName, "vcs_clone", "sess-b", nil)
	if err != nil {
		t.Fatalf("clone as sess-b: %v", err)
	}
	if outA["path"] == outB["path"] {
		t.Fatalf("sessions share working copy %v", outA["path"])
	}
	if _, err := invokeToolAs(t, byName, "vcs_clone", "sess-b", nil); err != nil {
		t.Fatalf("re-clone as sess-b: %v", err)
	}
	mustExist(t, keep)

	st, err := invokeToolAs(t, byName, "vcs_status", "sess-a:sub:helper:inv-1", nil)
	if err != nil {
		t.Fatalf("vcs_status from sess-a's subagent: %v", err)
	}
	if st["path"] != outA["path"] {
		t.Errorf("subagent status path = %v, want root session's %v", st["path"], outA["path"])
	}
	if _, err := invokeToolAs(t, byName, "vcs_status", "sess-c", nil); err == nil || !strings.Contains(err.Error(), "has not been cloned") {
		t.Errorf("vcs_status as sess-c err = %v, want not-cloned", err)
	}
}

func TestSessionTreeMatchesEventlogRootOf(t *testing.T) {
	t.Parallel()
	for _, sid := range []string{"", "abc", "abc:sub:bg.helper", "abc:sub:x:sub:y:inv", "abc:digest", "a:b:c"} {
		if got, want := sessionTree(newSessionToolCtx(sid)), eventlog.RootOf(sid); got != want {
			t.Errorf("sessionTree(%q) = %q, eventlog.RootOf = %q", sid, got, want)
		}
	}
}

// The suite clones under the workspace directory the gate added to the path
// scope, even when the caller passes a different base directory.
func TestBuildSuite_UsesGateWorkspaceDir(t *testing.T) {
	t.Parallel()
	srv := newTestGHServer(t, "acme/infra", nil)
	cfg := ghVCSConfig(t, srv, "repos")
	gateRoot, otherRoot := t.TempDir(), t.TempDir()
	gate, err := permissions.FromConfig(cfg, gateRoot, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// A daemon session's gate comes from DeriveForSession; it must carry
	// the template's workspace directory, or the suite clones under a
	// root the shared path scope does not cover.
	for name, g := range map[string]*permissions.Gate{
		"template": gate,
		"derived":  gate.DeriveForSession("sess-1", nil),
	} {
		suite, _, err := BuildSuite(cfg, g, otherRoot)
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(gateRoot, "repos"); suite.workspaceDir != want {
			t.Errorf("%s gate: workspaceDir = %q, want the gate's %q", name, suite.workspaceDir, want)
		}
	}
}

// The suite needs a valid vcs block, not a whole valid config: a library
// host may pass an override that is merged over defaults later.
func TestBuild_ValidatesOnlyTheVCSBlock(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{VCS: config.VCSConfig{
		Forges:       []config.VCSForgeConfig{{Name: "plain", Provider: config.VCSProviderGit, Host: "git.example.invalid"}},
		Repositories: []config.VCSRepositoryConfig{{Forge: "plain", Repository: "acme/infra", Role: config.VCSRoleGitOps}},
	}}
	gate := permissions.New(permissions.Options{})
	built, err := Build(cfg, gate, t.TempDir())
	if err != nil || len(built) == 0 {
		t.Fatalf("Build(partial config) = %d tools, %v; want the vcs tools", len(built), err)
	}
	cfg.VCS.Repositories[0].Role = "bogus"
	if _, err := Build(cfg, gate, t.TempDir()); err == nil {
		t.Fatal("Build accepted an invalid vcs block")
	}
}

// proposal_url_template accepts {target}/{source}, the names the reference
// documented, as aliases of core-vcs's {base}/{branch}.
func TestBuildForges_ProposalURLTemplateAliases(t *testing.T) {
	t.Parallel()
	forges, _ := buildForges([]config.VCSForgeConfig{{
		Name: "plain", Provider: config.VCSProviderGit, Host: "git.example.invalid",
		ProposalURLTemplate: "https://{host}/{path}/compare/{target}...{source}?b={base}&h={branch}",
	}}, forgeCredentialSources{})
	if got, want := forges[0].ProposalURLTemplate, "https://{host}/{path}/compare/{base}...{branch}?b={base}&h={branch}"; got != want {
		t.Fatalf("ProposalURLTemplate = %q, want %q", got, want)
	}
}

// The filesystem root and the home directory never count as project
// directories, so a container started in / can still use an absolute
// workspace_dir reached through a symbolic link.
func TestProjectDirsSkipRootAndHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	proj := t.TempDir()
	got := projectDirs(string(filepath.Separator))
	got = append(got, projectDirs(home)...)
	for _, d := range got {
		if d == string(filepath.Separator) || d == home {
			t.Errorf("projectDirs included %q", d)
		}
	}
	if dirs := projectDirs(proj); len(dirs) == 0 || dirs[0] != proj {
		t.Errorf("projectDirs(%q) = %v, want it first", proj, dirs)
	}
}

// An absolute workspace_dir reached through a symbolic link (macOS /tmp and
// /var are links) is in the path scope by its resolved path too, so a fresh
// clone is a plain in-scope read in ask mode, with nobody to prompt.
func TestClone_SymlinkedAbsoluteWorkspaceDirIsInScope(t *testing.T) {
	t.Parallel()
	srv := newTestGHServer(t, "acme/infra", nil)
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	cfg := ghVCSConfig(t, srv, filepath.Join(link, "ws"))
	if err := cloneInAskMode(t, cfg, t.TempDir()); err != nil {
		t.Fatalf("fresh clone into a symlinked absolute workspace_dir: %v", err)
	}
}

// On case-insensitive filesystems (macOS, Windows defaults) ".GIT" is the
// .git directory and a protected directory matches in any case.
func TestCheckCloneDest_FoldsCaseWhereTheFilesystemDoes(t *testing.T) {
	t.Parallel()
	ws, err := permissions.ResolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gitDest := filepath.Join(ws, ".GIT", "acme")
	protected := filepath.Join(ws, "Project")
	protectedDest := filepath.Join(ws, "PROJECT")
	for _, fold := range []bool{false, true} {
		s := &Suite{workspaceDir: ws, foldCase: fold, protectedDirs: []string{protected}}
		for _, dest := range []string{gitDest, protectedDest} {
			err := s.checkCloneDest(ws, ws, dest, dest)
			if refused := errors.Is(err, ErrUnsafeCloneDestination); refused != fold {
				t.Errorf("foldCase=%v dest=%s: err = %v, want refused=%v", fold, dest, err, fold)
			}
		}
	}
}
