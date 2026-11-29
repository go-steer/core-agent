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

package compose

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	adkmodel "google.golang.org/adk/v2/model"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/agent/background"
	"github.com/go-steer/core-agent/v3/pkg/approval"
	"github.com/go-steer/core-agent/v3/pkg/auth"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/tools"
)

type staticBGProvider struct {
	llm adkmodel.LLM
}

func (p *staticBGProvider) Name() string { return "static-bg" }
func (p *staticBGProvider) Model(context.Context, string) (adkmodel.LLM, error) {
	return p.llm, nil
}
func (p *staticBGProvider) DefaultModel() string { return "static-bg-model" }

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, strings.TrimSpace(string(out)))
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test User")
	if err := os.WriteFile(filepath.Join(dir, "seed.txt"), []byte("seed\n"), 0o644); err != nil {
		t.Fatalf("write seed.txt: %v", err)
	}
	runGit("add", "seed.txt")
	runGit("commit", "-m", "initial")
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return dir
	}
	return resolved
}

// TestReproduceAgent_RestoresBackgroundChildWorktreeOnApprovalResume verifies
// Thread 5 end-to-end:
//  1. A background child spawned under parallel_subagent_writes="worktree"
//     persists its isolated worktree path on its derived session row.
//  2. When the child's relative write_file parks and an operator approves it
//     through a rebuilt ReproduceAgent (the path A2A approval takes), the
//     rebuild restores both the work directory and isolation marker so the
//     approved relative write lands inside the saved worktree (NOT process cwd)
//     and writes targeting the shared parent repo remain refused.
//  3. When the saved worktree directory is unavailable on disk, ReproduceAgent
//     and Agent.RunContent both fail closed rather than falling back to cwd.
func TestReproduceAgent_RestoresBackgroundChildWorktreeOnApprovalResume(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	repoDir := initTempGitRepo(t)
	h := openComposeTestEventLog(t)

	cfg := config.DefaultConfig()
	cfg.Permissions.Mode = config.PermissionModeAsk
	cfg.PathScope.AllowPaths = []config.PathScopeAllowEntry{{Path: repoDir, Access: "rw"}}

	template, err := permissions.FromConfig(cfg, repoDir, "", nil)
	if err != nil {
		t.Fatalf("permissions.FromConfig: %v", err)
	}
	reg, err := tools.Build(cfg, template, "", tools.BuiltinTools{WriteFile: true})
	if err != nil {
		t.Fatalf("tools.Build: %v", err)
	}
	durableOpts, err := BuildDurableGateOptions(DurableGateDeps{
		Cfg:      cfg,
		Gate:     template,
		EventLog: h,
		AppName:  agent.DefaultAppName,
		UserID:   "alice",
	})
	if err != nil {
		t.Fatalf("BuildDurableGateOptions: %v", err)
	}

	parentOpts := append([]agent.Option{
		agent.WithName("parent"),
		agent.WithEventLog(h),
		agent.WithSession("alice", "parent-wt-sid"),
		agent.WithGate(template),
		agent.WithTools(reg.Tools),
	}, durableOpts...)
	parent, err := agent.New(&scriptedGateLLM{}, parentOpts...)
	if err != nil {
		t.Fatalf("agent.New parent: %v", err)
	}

	childLLM := &scriptedGateLLM{turns: []*adkmodel.LLMResponse{
		newMutateCallResponse("bg-write-rel", "write_file", map[string]any{
			"path":    "isolated.txt",
			"content": "written-inside-worktree\n",
		}),
		{Content: genai.NewContentFromText("parked", genai.RoleModel)},
	}}
	mgr, err := background.NewManager(
		background.WithProvider(&staticBGProvider{llm: childLLM}, "m"),
		background.WithGate(template),
		background.WithCatalog(reg.Tools),
		background.WithAllowAdhoc(true),
		background.WithParallelWritePolicy("worktree"),
		background.WithWorktreeBaseDir(repoDir),
	)
	if err != nil {
		t.Fatalf("background.NewManager: %v", err)
	}
	mgr.AttachParent(parent)
	t.Cleanup(func() { _ = mgr.Close() })

	sub, err := mgr.Spawn(ctx, "", background.Spec{
		Name:         "wtworker",
		SystemPrompt: "Write the requested file.",
		Goal:         "write isolated.txt",
		Tools:        []string{"write_file"},
		Mode:         background.ModeBounded,
	})
	if err != nil {
		t.Fatalf("mgr.Spawn: %v", err)
	}
	select {
	case <-sub.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for background child to park")
	}

	wtDir := sub.WorktreeDir()
	if wtDir == "" {
		t.Fatal("expected background handle to have an isolated worktree dir")
	}
	childSID := "parent-wt-sid:sub:bg.wtworker"
	parks, err := h.ListParks(ctx, agent.DefaultAppName, "alice", childSID)
	if err != nil || len(parks) != 1 || len(parks[0].Pending) != 1 {
		t.Fatalf("ListParks(%s) = %+v (err=%v), want 1 open approval park", childSID, parks, err)
	}
	interruptID := parks[0].Pending[0].InterruptID

	// Rebuild the child session through ReproduceAgent (the A2A resume path)
	// and approve the parked relative write_file.
	resumeLLM := &scriptedGateLLM{turns: []*adkmodel.LLMResponse{
		{Content: genai.NewContentFromText("applied", genai.RoleModel)},
		// Second turn tries to escape isolation by writing into the parent repo.
		newMutateCallResponse("bg-write-parent", "write_file", map[string]any{
			"path":    filepath.Join(repoDir, "escape.txt"),
			"content": "escaped\n",
		}),
		{Content: genai.NewContentFromText("refused escape", genai.RoleModel)},
	}}
	deps := SessionFactoryDeps{
		DaemonCtx:      ctx,
		Model:          resumeLLM,
		Template:       template,
		EventlogHandle: h,
		BuiltinTools:   reg.Tools,
		Cfg:            cfg,
	}
	ad, cancelAd, err := ReproduceAgent(deps, auth.Caller{Identity: "alice"}, childSID, "resumed")
	if err != nil {
		t.Fatalf("ReproduceAgent(child): %v", err)
	}
	t.Cleanup(cancelAd)

	approve := confirmationContent(interruptID, approval.Verdict{
		Verdict:  approval.OutcomeApprove,
		Scope:    approval.ScopeOnce,
		Approver: "alice",
	})
	for _, rerr := range ad.Agent().RunContent(ctx, approve) {
		if rerr != nil {
			t.Fatalf("RunContent approve: %v", rerr)
		}
	}

	// Relative write MUST land in the saved worktree, NOT in process cwd or repoDir.
	got, err := os.ReadFile(filepath.Join(wtDir, "isolated.txt"))
	if err != nil || string(got) != "written-inside-worktree\n" {
		t.Fatalf("worktree isolated.txt = (%q, err=%v), want %q", string(got), err, "written-inside-worktree\n")
	}
	if _, err := os.Stat(filepath.Join(repoDir, "isolated.txt")); !os.IsNotExist(err) {
		t.Fatalf("isolated.txt leaked into parent repoDir %s (err=%v)", repoDir, err)
	}
	if cwd, cerr := os.Getwd(); cerr == nil {
		if _, err := os.Stat(filepath.Join(cwd, "isolated.txt")); !os.IsNotExist(err) {
			_ = os.Remove(filepath.Join(cwd, "isolated.txt"))
			t.Fatalf("isolated.txt leaked into process cwd %s!", cwd)
		}
	}

	// Isolation marker must still block writes targeting the shared parent repo.
	var sawBoundaryRefusal bool
	for ev, rerr := range ad.Agent().Run(ctx, "try writing parent repo") {
		if rerr != nil {
			t.Fatalf("Run escape check: %v", rerr)
		}
		if ev != nil && ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if p != nil && p.FunctionResponse != nil {
					if detail, _ := p.FunctionResponse.Response["detail"].(string); strings.Contains(detail, "isolated in worktree") {
						sawBoundaryRefusal = true
					}
					if errStr, _ := p.FunctionResponse.Response["error"].(string); strings.Contains(errStr, "isolated in worktree") {
						sawBoundaryRefusal = true
					}
				}
			}
		}
	}
	if !sawBoundaryRefusal {
		t.Fatalf("expected restored worktree isolation boundary to refuse parent-repo write")
	}
	if _, err := os.Stat(filepath.Join(repoDir, "escape.txt")); !os.IsNotExist(err) {
		t.Fatalf("escape.txt was created inside shared parent repo despite worktree isolation")
	}

	// Remove the worktree directory and verify BOTH:
	//  (a) existing reproduced agent fails closed on next turn, and
	//  (b) a fresh ReproduceAgent refuses to rebuild the session.
	if err := mgr.Close(); err != nil {
		t.Fatalf("mgr.Close: %v", err)
	}
	var turnErr error
	for _, rerr := range ad.Agent().Run(ctx, "run after worktree vanished") {
		turnErr = rerr
	}
	if turnErr == nil || !strings.Contains(turnErr.Error(), "isolated worktree") {
		t.Fatalf("Run after worktree vanished err = %v, want isolated worktree unavailable error", turnErr)
	}

	_, _, rebuildErr := ReproduceAgent(deps, auth.Caller{Identity: "alice"}, childSID, "resumed")
	if rebuildErr == nil || !strings.Contains(rebuildErr.Error(), "isolated worktree") {
		t.Fatalf("ReproduceAgent with missing saved worktree err = %v, want isolated worktree unavailable error", rebuildErr)
	}
}

var (
	_ adktool.Tool = nil
	_              = eventlog.AwaitingApproval
)
