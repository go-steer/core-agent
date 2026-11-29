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

package agent

import (
	"context"
	"iter"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/session"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/internal/effects"
	"github.com/go-steer/core-agent/v3/pkg/approval"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

type scriptedSubRunLLM struct {
	name  string
	mu    sync.Mutex
	turns []*adkmodel.LLMResponse
	idx   int
}

func (m *scriptedSubRunLLM) Name() string {
	if m.name == "" {
		return "scripted-subrun"
	}
	return m.name
}

func (m *scriptedSubRunLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		m.mu.Lock()
		var resp *adkmodel.LLMResponse
		if m.idx < len(m.turns) {
			resp = m.turns[m.idx]
			m.idx++
		} else {
			resp = &adkmodel.LLMResponse{Content: genai.NewContentFromText("done", genai.RoleModel)}
		}
		m.mu.Unlock()
		resp.TurnComplete = true
		resp.FinishReason = genai.FinishReasonStop
		yield(resp, nil)
	}
}

func subRunCallResp(callID, toolName string, args map[string]any) *adkmodel.LLMResponse {
	return &adkmodel.LLMResponse{
		Content: &genai.Content{
			Role: genai.RoleModel,
			Parts: []*genai.Part{{
				FunctionCall: &genai.FunctionCall{
					ID:   callID,
					Name: toolName,
					Args: args,
				},
			}},
		},
	}
}

func newTestMutateTool(t *testing.T, name string, count *atomic.Int32) adktool.Tool {
	t.Helper()
	type args struct {
		Target string `json:"target"`
	}
	tl, err := functiontool.New(functiontool.Config{
		Name:        name,
		Description: "mutates a test target",
	}, func(_ adkagent.Context, a args) (map[string]any, error) {
		n := count.Add(1)
		return map[string]any{"status": "ok", "target": a.Target, "count": n}, nil
	})
	if err != nil {
		t.Fatalf("functiontool.New(%s): %v", name, err)
	}
	return tl
}

func buildTestDurablePlugins(t *testing.T, h *eventlog.Handle, gate *permissions.Gate, spawning ...string) ([]*plugin.Plugin, *effects.MemoryIntentStore, effects.Predicate) {
	t.Helper()
	spawnSet := make(map[string]bool, len(spawning))
	for _, s := range spawning {
		spawnSet[s] = true
	}
	basePred := effects.NewPredicate(nil)
	pred := func(name string) effects.Class {
		if spawnSet[name] {
			return effects.ClassSpawning
		}
		return basePred(name)
	}
	store := effects.NewMemoryIntentStore()
	var svc session.Service
	if h != nil {
		svc = h.Service
	}
	eff, err := effects.NewPlugin(effects.Config{
		Predicate:         pred,
		ExternalDangling:  store.Dangling,
		SubSessionScanner: effects.SubSessionScannerFor(svc, DefaultAppName, "", pred, spawnSet),
	})
	if err != nil {
		t.Fatalf("effects.NewPlugin: %v", err)
	}
	appOpts := []approval.Option{
		approval.WithPolicyResolver(approval.RuntimePolicyResolver(gate, nil)),
	}
	if h != nil && h.Decisions != nil {
		appOpts = append(appOpts,
			approval.WithDecisionSink(h.RecordDecision),
			approval.WithDecisionLookup(h.HasDecision),
		)
	}
	app, err := approval.NewPlugin(approval.Config{
		Policy:   approval.OnMutationRequireApproval,
		Mutating: func(name string) bool { return pred(name) == effects.ClassMutating },
		Gate:     gate,
		Workload: "subrun-test",
	}, appOpts...)
	if err != nil {
		t.Fatalf("approval.NewPlugin: %v", err)
	}
	return []*plugin.Plugin{eff, app}, store, pred
}

// TestSubagentRunner_AttachesPluginsWrapsSubRunAndBubblesPark verifies
// Decision 6 for pkg/agent/subagent.go: synchronous subagent runners receive
// parent plugins ([effects, approval]), wrap r.Run via effects.WrapSubRunner,
// bubble child confirmation parks onto the parent session, and resume the
// child mutation once the parent receives operator approval.
func TestSubagentRunner_AttachesPluginsWrapsSubRunAndBubblesPark(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, closeLog := openTestEventLog(t)
	defer closeLog()

	pol, err := permissions.NewPolicy([]string{"spawn_agent:*"}, nil)
	if err != nil {
		t.Fatalf("NewPolicy: %v", err)
	}
	gate := permissions.New(permissions.Options{
		Mode:   permissions.ModeAsk,
		Policy: pol,
	})
	plugins, store, pred := buildTestDurablePlugins(t, h, gate, "worker")

	var wrappedSpecialists []string
	var wrapMu sync.Mutex
	subWrap := func(parentSessionID, specialist string, run RunnerRunFunc) RunnerRunFunc {
		wrapMu.Lock()
		wrappedSpecialists = append(wrappedSpecialists, specialist)
		wrapMu.Unlock()
		rec, recErr := effects.NewSubRunRecorder(effects.SubRunRecorderConfig{
			Store:      store,
			SessionID:  parentSessionID,
			Specialist: specialist,
			Predicate:  pred,
		})
		if recErr != nil {
			t.Fatalf("NewSubRunRecorder: %v", recErr)
		}
		return effects.WrapSubRunner(run, rec)
	}

	var execCount atomic.Int32
	mutateTool := newTestMutateTool(t, "mutate_target", &execCount)

	childLLM := &scriptedSubRunLLM{
		name: "child-llm",
		turns: []*adkmodel.LLMResponse{
			subRunCallResp("child-call-1", "mutate_target", map[string]any{"target": "db"}),
			{Content: genai.NewContentFromText("parked in child", genai.RoleModel)},
			{Content: genai.NewContentFromText("child applied", genai.RoleModel)},
		},
	}
	child, err := New(childLLM,
		WithName("worker"),
		WithDescription("performs work"),
		WithTools([]adktool.Tool{mutateTool}),
		WithEventLog(h),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}

	parentLLM := &scriptedSubRunLLM{
		name: "parent-llm",
		turns: []*adkmodel.LLMResponse{
			subRunCallResp("parent-sub-1", "worker", map[string]any{"request": "mutate db"}),
			{Content: genai.NewContentFromText("awaiting approval", genai.RoleModel)},
			{Content: genai.NewContentFromText("completed", genai.RoleModel)},
		},
	}
	parent, err := New(parentLLM,
		WithName("coordinator"),
		WithEventLog(h),
		WithSession("alice", "parent-sid"),
		WithGate(gate),
		WithPlugins(plugins...),
		WithSubRunWrapper(subWrap),
		WithSubagents([]*Agent{child}),
	)
	if err != nil {
		t.Fatalf("New parent: %v", err)
	}

	for _, rerr := range parent.Run(ctx, "delegate mutation") {
		if rerr != nil {
			t.Fatalf("parent.Run turn 1: %v", rerr)
		}
	}

	wrapMu.Lock()
	gotWrapped := slices.Clone(wrappedSpecialists)
	wrapMu.Unlock()
	if !slices.Contains(gotWrapped, "worker") {
		t.Fatalf("SubRunWrapper was not called for worker: got %v", gotWrapped)
	}
	if execCount.Load() != 0 {
		t.Fatalf("child mutate_target executed %d times without approval, want 0", execCount.Load())
	}

	parks, err := h.ListParks(ctx, DefaultAppName, "alice", "parent-sid")
	if err != nil {
		t.Fatalf("ListParks(parent-sid): %v", err)
	}
	if len(parks) != 1 || parks[0].Awaiting != eventlog.AwaitingApproval || len(parks[0].Pending) != 1 {
		t.Fatalf("parent ListParks = %+v, want 1 bubbled approval park", parks)
	}
	if parks[0].Pending[0].ProposedTool != "mutate_target" {
		t.Fatalf("bubbled ProposedTool = %q, want mutate_target (child tool, not wrapper)", parks[0].Pending[0].ProposedTool)
	}
	allParks, err := h.ListParks(ctx, DefaultAppName, "alice", "")
	if err != nil {
		t.Fatalf("ListParks(all): %v", err)
	}
	if len(allParks) != 1 || allParks[0].SessionID != "parent-sid" {
		t.Fatalf("all-sessions ListParks = %+v, want 1 deduplicated park on parent-sid", allParks)
	}
	parentInterruptID := parks[0].Pending[0].InterruptID

	// Approving the parent's bubbled park must resume the child and execute mutate_target once.
	approveMsg := &genai.Content{
		Role: genai.RoleUser,
		Parts: []*genai.Part{{
			FunctionResponse: &genai.FunctionResponse{
				ID:   parentInterruptID,
				Name: "adk_request_confirmation",
				Response: approval.ConfirmationResponse(approval.Verdict{
					Verdict:  approval.OutcomeApprove,
					Scope:    approval.ScopeOnce,
					Approver: "ops@example.com",
				}),
			},
		}},
	}
	for _, rerr := range parent.RunContent(ctx, approveMsg) {
		if rerr != nil {
			t.Fatalf("parent.RunContent approve: %v", rerr)
		}
	}
	if execCount.Load() != 1 {
		t.Fatalf("child mutate_target execCount after approval = %d, want 1", execCount.Load())
	}

	afterParks, err := h.ListParks(ctx, DefaultAppName, "alice", "parent-sid")
	if err != nil {
		t.Fatalf("ListParks after approve: %v", err)
	}
	if len(afterParks) != 0 {
		t.Fatalf("expected 0 open parent parks after approval, got %+v", afterParks)
	}
}

// TestSubtaskRunner_AttachesPluginsAndWrapsSubRun verifies Decision 6 for
// pkg/agent/subtask.go: RunSubtask attaches the parent's plugins to its
// internal runner and wraps subRunner.Run via the parent's SubRunWrapper.
func TestSubtaskRunner_AttachesPluginsAndWrapsSubRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, closeLog := openTestEventLog(t)
	defer closeLog()

	gate := permissions.New(permissions.Options{Mode: permissions.ModeAsk})
	plugins, store, pred := buildTestDurablePlugins(t, h, gate)

	var wrapped []string
	var wrapMu sync.Mutex
	subWrap := func(parentSessionID, specialist string, run RunnerRunFunc) RunnerRunFunc {
		wrapMu.Lock()
		wrapped = append(wrapped, specialist)
		wrapMu.Unlock()
		rec, recErr := effects.NewSubRunRecorder(effects.SubRunRecorderConfig{
			Store:      store,
			SessionID:  parentSessionID,
			Specialist: specialist,
			Predicate:  pred,
		})
		if recErr != nil {
			t.Fatalf("NewSubRunRecorder: %v", recErr)
		}
		return effects.WrapSubRunner(run, rec)
	}

	var execCount atomic.Int32
	mutateTool := newTestMutateTool(t, "mutate_subtask", &execCount)
	subtaskLLM := &scriptedSubRunLLM{
		name: "subtask-llm",
		turns: []*adkmodel.LLMResponse{
			subRunCallResp("st-call-1", "mutate_subtask", map[string]any{"target": "cache"}),
			{Content: genai.NewContentFromText("subtask parked", genai.RoleModel)},
		},
	}

	parent, err := New(subtaskLLM,
		WithName("parent"),
		WithEventLog(h),
		WithSession("alice", "parent-subtask-sid"),
		WithGate(gate),
		WithPlugins(plugins...),
		WithSubRunWrapper(subWrap),
	)
	if err != nil {
		t.Fatalf("New parent: %v", err)
	}

	_, err = parent.RunSubtask(ctx, SubtaskSpec{
		Name:         "cache_mutator",
		SystemPrompt: "mutate cache",
		UserMessage:  "run mutate_subtask",
		Tools:        []adktool.Tool{mutateTool},
		Model:        subtaskLLM,
	})
	if err != nil {
		t.Fatalf("RunSubtask: %v", err)
	}

	wrapMu.Lock()
	gotWrapped := slices.Clone(wrapped)
	wrapMu.Unlock()
	if !slices.Contains(gotWrapped, "cache_mutator") {
		t.Fatalf("SubRunWrapper was not invoked for subtask cache_mutator: got %v", gotWrapped)
	}
	if execCount.Load() != 0 {
		t.Fatalf("subtask mutate_subtask executed %d times without approval, want 0 (subtask runner missed approval plugin)", execCount.Load())
	}
}

// TestWithPlugins_AlwaysOrdersEffectsBeforeApproval pins Settled Decision 1:
// even if callers compose approval before effects via separate WithPlugins
// options, Agent.Plugins() always places mast-effects-outbox before
// mast-write-gate.
func TestWithPlugins_AlwaysOrdersEffectsBeforeApproval(t *testing.T) {
	t.Parallel()
	gate := permissions.New(permissions.Options{Mode: permissions.ModeAsk})
	plugins, _, _ := buildTestDurablePlugins(t, nil, gate)
	eff, app := plugins[0], plugins[1]

	a, err := New(&scriptedSubRunLLM{},
		WithName("order-check"),
		WithPlugins(app),
		WithPlugins(eff),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got := []string{a.Plugins()[0].Name(), a.Plugins()[1].Name()}
	want := []string{"mast-effects-outbox", approval.PluginName}
	if !slices.Equal(got, want) {
		t.Fatalf("Plugins order = %v, want %v", got, want)
	}
}
