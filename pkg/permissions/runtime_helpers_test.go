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
	"path/filepath"
	"testing"
)

type fakeLivePrompter struct {
	live bool
}

func (f *fakeLivePrompter) AskApproval(context.Context, PromptRequest) (Decision, error) {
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
	if err := gUnwatched.CheckMutatingToolCallWithArgs(ctx, "write_file", controlPlane, map[string]any{"path": controlPlane}); err == nil {
		t.Errorf("expected control-plane write with unwatched PromptBroker to be refused")
	}
}
