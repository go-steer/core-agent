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

package background

import (
	"context"
	"iter"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/internal/effects"
	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/approval"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

type scriptedBGLLM struct {
	mu    sync.Mutex
	turns []*adkmodel.LLMResponse
	idx   int
}

func (m *scriptedBGLLM) Name() string { return "scripted-bg" }

func (m *scriptedBGLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		m.mu.Lock()
		var resp *adkmodel.LLMResponse
		if m.idx < len(m.turns) {
			resp = m.turns[m.idx]
			m.idx++
		} else {
			resp = &adkmodel.LLMResponse{Content: genai.NewContentFromText("bg done", genai.RoleModel)}
		}
		m.mu.Unlock()
		resp.TurnComplete = true
		resp.FinishReason = genai.FinishReasonStop
		yield(resp, nil)
	}
}

func (*scriptedBGLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// TestBackgroundSubagent_InheritsParentPluginsAndSubRunWrapper verifies that
// pkg/agent/background/spawn.go forwards the parent agent's durable write-gate
// plugins ([effects, approval]) and SubRunWrapper to spawned background
// subagents so unapproved mutations inside background workers are durably
// parked rather than executed.
func TestBackgroundSubagent_InheritsParentPluginsAndSubRunWrapper(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "sessions.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	pol, err := permissions.NewPolicy([]string{"spawn_agent:*"}, nil)
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	gate := permissions.New(permissions.Options{
		Mode:   permissions.ModeAsk,
		Policy: pol,
	})
	pred := effects.NewPredicate(nil)
	eff, err := effects.NewPlugin(effects.Config{Predicate: pred})
	if err != nil {
		t.Fatalf("effects.NewPlugin: %v", err)
	}
	app, err := approval.NewPlugin(approval.Config{
		Policy:   approval.OnMutationRequireApproval,
		Mutating: func(name string) bool { return pred(name) == effects.ClassMutating },
		Gate:     gate,
		Workload: "bg-test",
	}, approval.WithPolicyResolver(approval.RuntimePolicyResolver(gate, nil)))
	if err != nil {
		t.Fatalf("approval.NewPlugin: %v", err)
	}
	subWrap := func(_ string, _ string, run agent.RunnerRunFunc) agent.RunnerRunFunc { return run }

	var execCount atomic.Int32
	type mutateArgs struct {
		Target string `json:"target"`
	}
	mutateTool, err := functiontool.New(functiontool.Config{
		Name:        "mutate_bg",
		Description: "performs a test background mutation",
	}, func(_ adkagent.Context, a mutateArgs) (map[string]any, error) {
		execCount.Add(1)
		return map[string]any{"status": "mutated", "target": a.Target}, nil
	})
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	childLLM := &scriptedBGLLM{turns: []*adkmodel.LLMResponse{
		{
			Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{
					FunctionCall: &genai.FunctionCall{
						ID:   "bg-call-1",
						Name: "mutate_bg",
						Args: map[string]any{"target": "prod"},
					},
				}},
			},
		},
		{Content: genai.NewContentFromText("parked", genai.RoleModel)},
	}}
	prov := &recordingProvider{llm: childLLM}

	parent, err := agent.New(&scriptedBGLLM{},
		agent.WithName("parent"),
		agent.WithEventLog(h),
		agent.WithSession("alice", "parent-bg-sid"),
		agent.WithGate(gate),
		agent.WithPlugins(eff, app),
		agent.WithSubRunWrapper(subWrap),
	)
	if err != nil {
		t.Fatalf("agent.New parent: %v", err)
	}

	mgr, err := NewManager(
		WithProvider(prov, "m"),
		WithGate(gate),
		WithCatalog([]adktool.Tool{mutateTool}),
		WithAllowAdhoc(true),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	mgr.AttachParent(parent)
	t.Cleanup(func() { _ = mgr.Close() })

	// Verify the spawned agent builder inherits exact plugin order + SubRunWrapper.
	builder := mgr.newSpawnAgentBuilder(parent, childLLM, session.InMemoryService(), "bg-check-sid", resolvedSpawn{
		name: "bg-check",
	}, &Handle{Name: "bg-check"})
	built, err := builder([]adktool.Tool{mutateTool})
	if err != nil {
		t.Fatalf("newSpawnAgentBuilder: %v", err)
	}
	wantPlugins := []string{"mast-effects-outbox", approval.PluginName}
	gotNames := make([]string, 0, len(built.Plugins()))
	for _, p := range built.Plugins() {
		if p != nil {
			gotNames = append(gotNames, p.Name())
		}
	}
	if !slices.Equal(gotNames, wantPlugins) {
		t.Fatalf("background subagent plugins = %v, want %v", gotNames, wantPlugins)
	}
	if built.SubRunWrapper() == nil {
		t.Fatalf("background subagent did not inherit parent SubRunWrapper")
	}

	sub, err := mgr.Spawn(ctx, "", Spec{
		Name:         "bg-worker",
		SystemPrompt: "Perform the requested task.",
		Goal:         "call mutate_bg",
		Tools:        []string{"mutate_bg"},
		Mode:         ModeBounded,
	})
	if err != nil {
		t.Fatalf("mgr.Spawn: %v", err)
	}

	select {
	case <-sub.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for background subagent to finish")
	}

	if execCount.Load() != 0 {
		t.Fatalf("background subagent executed mutate_bg %d times without approval, want 0", execCount.Load())
	}
	if gotStatus := sub.Status(); gotStatus != StatusDeferred {
		t.Fatalf("background subagent status after durable park = %q, want %q", gotStatus, StatusDeferred)
	}
	childLLM.mu.Lock()
	turnsCalled := childLLM.idx
	childLLM.mu.Unlock()
	if turnsCalled != 1 {
		t.Fatalf("background subagent called LLM %d times, want 1 (must stop cleanly on durable park without continuation turn)", turnsCalled)
	}

	parks, err := h.ListParks(ctx, agent.DefaultAppName, "alice", "")
	if err != nil {
		t.Fatalf("ListParks: %v", err)
	}
	if len(parks) != 1 || parks[0].Awaiting != eventlog.AwaitingApproval || len(parks[0].Pending) != 1 {
		list, _ := h.Service.List(ctx, &session.ListRequest{AppName: agent.DefaultAppName, UserID: "alice"})
		t.Fatalf("background subagent ListParks = %+v, want 1 open approval park (status=%v err=%v sessions=%d)", parks, sub.Status(), sub.Err(), len(list.Sessions))
	}
	if parks[0].Pending[0].ProposedTool != "mutate_bg" {
		t.Fatalf("parked ProposedTool = %q, want mutate_bg", parks[0].Pending[0].ProposedTool)
	}
}
