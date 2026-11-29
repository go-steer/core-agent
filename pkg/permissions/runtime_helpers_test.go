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

package permissions

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
)

type fakeLivePrompter struct {
	live  bool
	calls atomic.Int32
}

func (f *fakeLivePrompter) AskApproval(context.Context, PromptRequest) (Decision, error) {
	f.calls.Add(1)
	return DecisionAllowOnce, nil
}

func (f *fakeLivePrompter) HasLiveSubscribers() bool {
	return f.live
}

type fakeStaticPrompter struct{}

func (fakeStaticPrompter) AskApproval(context.Context, PromptRequest) (Decision, error) {
	return DecisionAllowOnce, nil
}

func TestHasLiveInteractivePrompter(t *testing.T) {
	t.Parallel()

	if g := New(Options{Mode: ModeAsk}); g.HasLiveInteractivePrompter() {
		t.Errorf("nil prompter reported HasLiveInteractivePrompter() = true")
	}
	if g := New(Options{Mode: ModeAsk, Prompter: fakeStaticPrompter{}}); !g.HasLiveInteractivePrompter() {
		t.Errorf("static prompter reported HasLiveInteractivePrompter() = false")
	}

	lp := &fakeLivePrompter{live: false}
	g := New(Options{Mode: ModeAsk, Prompter: Serialize(lp)})
	if g.HasLiveInteractivePrompter() {
		t.Errorf("serialized livePrompter with 0 subscribers reported true")
	}
	lp.live = true
	if !g.HasLiveInteractivePrompter() {
		t.Errorf("serialized livePrompter with subscriber reported false")
	}
}

func TestSetModeAndSwapModeResetApplyToRequireApproval(t *testing.T) {
	t.Parallel()

	g := New(Options{Mode: ModeYolo})
	g.SetMutatingMode(MutatingModeApply)
	g.SetMode(ModeAsk)
	if got := g.MutatingMode(); got != MutatingModeRequireApproval {
		t.Errorf("SetMode(ModeAsk) left MutatingMode = %q, want %q", got, MutatingModeRequireApproval)
	}

	g.SetMode(ModeYolo)
	g.SetMutatingMode(MutatingModeApply)
	g.SetMode(ModeAcceptEdits)
	if got := g.MutatingMode(); got != MutatingModeRequireApproval {
		t.Errorf("SetMode(ModeAcceptEdits) left MutatingMode = %q, want %q", got, MutatingModeRequireApproval)
	}

	g.SetMode(ModeYolo)
	g.SetMutatingMode(MutatingModeApply)
	g.SwapMode(ModeAcceptEdits)
	if got := g.MutatingMode(); got != MutatingModeRequireApproval {
		t.Errorf("SwapMode(ModeAcceptEdits) left MutatingMode = %q, want %q", got, MutatingModeRequireApproval)
	}

	g.SetMode(ModeYolo)
	g.SetMutatingMode(MutatingModeApply)
	g.SwapMode(ModeAsk)
	if got := g.MutatingMode(); got != MutatingModeRequireApproval {
		t.Errorf("SwapMode(ModeAsk) left MutatingMode = %q, want %q", got, MutatingModeRequireApproval)
	}

	// Explicit dry_run must not be clobbered by entering ModeAsk.
	g.SetMutatingMode(MutatingModeDryRun)
	g.SetMode(ModeAsk)
	if got := g.MutatingMode(); got != MutatingModeDryRun {
		t.Errorf("SetMode(ModeAsk) clobbered MutatingModeDryRun -> %q", got)
	}
}

func TestIsPreAllowedMutatingCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tmp := t.TempDir()

	pol, err := NewPolicy([]string{"bash:echo *", "write_file:*"}, []string{"bash:rm *"})
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	scope, err := NewPathScope(tmp, "", nil)
	if err != nil {
		t.Fatalf("NewPathScope: %v", err)
	}
	g := New(Options{
		Mode:   ModeAsk,
		Policy: pol,
		Scope:  scope,
	})

	if !g.IsPreAllowedMutatingCall(ctx, "bash", map[string]any{"command": "echo hi"}) {
		t.Errorf("expected allowlisted bash echo to be pre-allowed")
	}
	if g.IsPreAllowedMutatingCall(ctx, "bash", map[string]any{"command": "touch /tmp/x"}) {
		t.Errorf("expected non-allowlisted bash touch NOT to be pre-allowed")
	}
	if g.IsPreAllowedMutatingCall(ctx, "bash", map[string]any{"command": "rm -rf /"}) {
		t.Errorf("expected denied bash rm NOT to be pre-allowed")
	}

	inScope := filepath.Join(tmp, "ok.txt")
	if !g.IsPreAllowedMutatingCall(ctx, "write_file", map[string]any{"path": inScope}) {
		t.Errorf("expected allowlisted in-scope write_file to be pre-allowed")
	}
	controlPlane := filepath.Join(tmp, ".agents", "config.json")
	if g.IsPreAllowedMutatingCall(ctx, "write_file", map[string]any{"path": controlPlane}) {
		t.Errorf("expected control-plane write NOT to be pre-allowed")
	}

	gPlan := New(Options{Mode: ModeAsk, Policy: pol, RequirePlanArtifact: true})
	if gPlan.IsPreAllowedMutatingCall(ctx, "bash", map[string]any{"command": "echo hi"}) {
		t.Errorf("expected plan-first gate before record_plan NOT to be pre-allowed")
	}

	// P1-7: exact MCP rule without wildcard must not match summarized JSON args.
	mcpPol, err := NewPolicy([]string{"mcp:gke_apply", "mcp:gke_scale *"}, nil)
	if err != nil {
		t.Fatalf("NewPolicy mcp: %v", err)
	}
	gMCP := New(Options{Mode: ModeAsk, Policy: mcpPol})
	if gMCP.IsPreAllowedMutatingCall(ctx, "gke_apply", map[string]any{"cluster": "prod"}) {
		t.Errorf("exact mcp:gke_apply must not pre-allow call with args (Gate summarizes args)")
	}
	if !gMCP.IsPreAllowedMutatingCall(ctx, "gke_scale", map[string]any{"replicas": 3}) {
		t.Errorf("wildcard mcp:gke_scale * should pre-allow call with args")
	}

	// P1-6: control-plane write with 0-subscriber livePrompter must fail closed.
	gUnwatched := New(Options{Mode: ModeAsk, Prompter: Serialize(&fakeLivePrompter{live: false})})
	if err := gUnwatched.CheckMutatingToolCallWithArgs(ctx, "write_file", controlPlane, map[string]any{"path": controlPlane}); !errors.Is(err, ErrControlPlaneWrite) {
		t.Errorf("CheckMutatingToolCallWithArgs(control-plane, unwatched) = %v, want ErrControlPlaneWrite", err)
	}
}

func TestCheckDeferredMutatingCall_PathScopeControlPlaneAndSpecialTools(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.txt")
	cpPath := filepath.Join(root, ".agents", "config.json")
	otherCP := filepath.Join(root, "AGENTS.md")

	scope, err := NewPathScope(root, "", nil)
	if err != nil {
		t.Fatalf("NewPathScope: %v", err)
	}
	pol, err := NewPolicy([]string{"custom:*", "spawn_agent:*"}, nil)
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}

	// Finding 1 (P0): non-file CheckDeferredMutatingCall (e.g. ModeAllow custom
	// tool) must NOT satisfy checkControlPlaneWrite or promptForPath.
	gAllow := New(Options{Mode: ModeAllow, Scope: scope, Policy: pol})
	c1 := fakeMutationCallCtx{Context: context.Background(), sid: "s", inv: "i", callID: "call-custom-1"}
	handled, err := gAllow.CheckDeferredMutatingCall(c1, "patch_file", "custom", "patch_file()", map[string]any{"path": cpPath})
	if err != nil || !handled {
		t.Fatalf("CheckDeferredMutatingCall(custom) = (%v, %v), want (true, nil)", handled, err)
	}
	if err := gAllow.CheckFileWrite(c1, "patch_file", cpPath); !errors.Is(err, ErrControlPlaneWrite) {
		t.Fatalf("CheckFileWrite(control-plane) after non-file deferred auth = %v, want ErrControlPlaneWrite", err)
	}
	if err := gAllow.CheckFileWrite(c1, "patch_file", outside); err == nil {
		t.Fatalf("CheckFileWrite(outside scope) after non-file deferred auth succeeded, want refusal")
	}
	gAllow.RevokeMutationCall(c1)

	// Exact write_file deferred check on a control-plane path authorizes ONLY
	// that exact path without double-prompting, and refuses a different CP path.
	cpPrompter := &fakeLivePrompter{live: true}
	gAsk := New(Options{Mode: ModeAsk, Scope: scope, Prompter: Serialize(cpPrompter)})
	c2 := fakeMutationCallCtx{Context: context.Background(), sid: "s", inv: "i", callID: "call-wf-cp"}
	handled, err = gAsk.CheckDeferredMutatingCall(c2, "write_file", "", "write_file()", map[string]any{"path": cpPath})
	if err != nil || !handled {
		t.Fatalf("CheckDeferredMutatingCall(write_file cp) = (%v, %v), want (true, nil)", handled, err)
	}
	if err := gAsk.CheckFileWrite(c2, "write_file", cpPath); err != nil {
		t.Fatalf("CheckFileWrite(same cp path) = %v, want nil (no double-prompt)", err)
	}
	if got := cpPrompter.calls.Load(); got != 1 {
		t.Fatalf("control-plane live prompter calls = %d, want 1", got)
	}
	c3 := fakeMutationCallCtx{Context: context.Background(), sid: "s", inv: "i", callID: "call-wf-cp-mismatch"}
	if _, err := gAsk.CheckDeferredMutatingCall(c3, "write_file", "", "write_file()", map[string]any{"path": cpPath}); err != nil {
		t.Fatalf("CheckDeferredMutatingCall(cpPath): %v", err)
	}
	// Swap to nil prompter to prove otherCP cannot consume cpPath's token.
	gAsk.SetPrompter(nil)
	if err := gAsk.CheckFileWrite(c3, "write_file", otherCP); !errors.Is(err, ErrControlPlaneWrite) {
		t.Fatalf("CheckFileWrite(otherCP) consumed cpPath token: err=%v, want ErrControlPlaneWrite", err)
	}

	// Findings 3 & 4: stop_agent and runtime-keyed built-ins return handled=false;
	// declarative subagent namespace "spawn_agent" matches spawn_agent:* rule.
	c4 := fakeMutationCallCtx{Context: context.Background(), sid: "s", inv: "i", callID: "call-special"}
	if h, err := gAllow.CheckDeferredMutatingCall(c4, "stop_agent", "", "stop_agent()", map[string]any{"name": "w"}); err != nil || h {
		t.Fatalf("stop_agent = (%v, %v), want (false, nil)", h, err)
	}
	if h, err := gAllow.CheckDeferredMutatingCall(c4, "vcs_publish", "", "vcs_publish()", map[string]any{"branch": "feat"}); err != nil || h {
		t.Fatalf("vcs_publish = (%v, %v), want (false, nil)", h, err)
	}
	if h, err := gAllow.CheckDeferredMutatingCall(c4, "worker", "spawn_agent", "worker()", map[string]any{"request": "hi"}); err != nil || !h {
		t.Fatalf("spawn_agent subagent = (%v, %v), want (true, nil)", h, err)
	}

	// Finding 8: non-PromptBroker livePrompter with live=false fast-fails with
	// ErrPromptUndelivered / ErrControlPlaneWrite without calling AskApproval.
	unwatched := &fakeLivePrompter{live: false}
	gLive := New(Options{Mode: ModeAsk, Scope: scope, Prompter: Serialize(unwatched)})
	c5 := fakeMutationCallCtx{Context: context.Background(), sid: "s", inv: "i", callID: "call-unwatched"}
	if _, err := gLive.CheckDeferredMutatingCall(c5, "bash", "", "bash()", map[string]any{"command": "echo hi"}); !errors.Is(err, ErrPromptUndelivered) {
		t.Fatalf("unwatched livePrompter bash err = %v, want ErrPromptUndelivered", err)
	}
	if _, err := gLive.CheckDeferredMutatingCall(c5, "write_file", "", "write_file()", map[string]any{"path": cpPath}); !errors.Is(err, ErrControlPlaneWrite) {
		t.Fatalf("unwatched livePrompter control-plane err = %v, want ErrControlPlaneWrite", err)
	}
	if got := unwatched.calls.Load(); got != 0 {
		t.Fatalf("unwatched livePrompter AskApproval called %d times, want 0", got)
	}
}
