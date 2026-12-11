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
	"errors"
	"iter"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func (*scriptedSubRunLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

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

	res, err := parent.RunSubtask(ctx, SubtaskSpec{
		Name:         "cache_mutator",
		SystemPrompt: "mutate cache",
		UserMessage:  "run mutate_subtask",
		Tools:        []adktool.Tool{mutateTool},
		Model:        subtaskLLM,
	})
	if !errors.Is(err, ErrSubtaskPendingApproval) {
		t.Fatalf("RunSubtask err = %v, want ErrSubtaskPendingApproval", err)
	}
	var pendingErr *SubtaskPendingApprovalError
	if !errors.As(err, &pendingErr) {
		t.Fatalf("RunSubtask err type = %T, want *SubtaskPendingApprovalError", err)
	}
	if !res.PendingApproval || res.Truncated {
		t.Fatalf("RunSubtask res = %+v, want PendingApproval=true Truncated=false", res)
	}
	if res.SessionID == "" || res.SessionID != pendingErr.SessionID {
		t.Fatalf("RunSubtask SessionID = %q (err=%q), want non-empty matching child session ID", res.SessionID, pendingErr.SessionID)
	}
	if res.PendingInterruptID == "" || len(pendingErr.InterruptIDs) != 1 || res.PendingInterruptID != pendingErr.InterruptIDs[0] {
		t.Fatalf("RunSubtask PendingInterruptID = %q (err=%v), want 1 matching interrupt ID", res.PendingInterruptID, pendingErr.InterruptIDs)
	}
	parks, perr := h.ListParks(ctx, DefaultAppName, "alice", res.SessionID)
	if perr != nil || len(parks) != 1 || len(parks[0].Pending) != 1 || parks[0].Pending[0].InterruptID != res.PendingInterruptID {
		t.Fatalf("ListParks(%s) = %+v (err=%v), want 1 open park matching %q", res.SessionID, parks, perr, res.PendingInterruptID)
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

func TestSubtaskRunner_NormalCompletionPreservesDigestWithoutPendingApproval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, closeLog := openTestEventLog(t)
	defer closeLog()

	gate := permissions.New(permissions.Options{Mode: permissions.ModeAsk})
	plugins, _, _ := buildTestDurablePlugins(t, h, gate)
	subtaskLLM := &scriptedSubRunLLM{
		name: "subtask-ro-llm",
		turns: []*adkmodel.LLMResponse{
			{Content: genai.NewContentFromText("clean digest answer", genai.RoleModel)},
		},
	}
	parent, err := New(subtaskLLM,
		WithName("parent"),
		WithEventLog(h),
		WithSession("alice", "parent-subtask-ro"),
		WithGate(gate),
		WithPlugins(plugins...),
	)
	if err != nil {
		t.Fatalf("New parent: %v", err)
	}
	res, err := parent.RunSubtask(ctx, SubtaskSpec{
		Name:         "read_summary",
		SystemPrompt: "summarize",
		UserMessage:  "summarize state",
		Model:        subtaskLLM,
	})
	if err != nil {
		t.Fatalf("RunSubtask normal completion returned error: %v", err)
	}
	if res.PendingApproval || res.PendingInterruptID != "" {
		t.Fatalf("normal subtask reported pending approval: %+v", res)
	}
	if res.Digest != "clean digest answer" || res.SessionID == "" {
		t.Fatalf("normal subtask result = %+v, want Digest='clean digest answer' and non-empty SessionID", res)
	}
}

type deadlineCheckingSessionService struct {
	session.Service
	sawDeadline      atomic.Bool
	expireAfterPark  bool
	parkEventWritten atomic.Bool
}

func (s *deadlineCheckingSessionService) Get(ctx context.Context, req *session.GetRequest) (*session.GetResponse, error) {
	if _, ok := ctx.Deadline(); ok {
		s.sawDeadline.Store(true)
	}
	return s.Service.Get(ctx, req)
}

func (s *deadlineCheckingSessionService) AppendEvent(ctx context.Context, sess session.Session, ev *session.Event) error {
	if err := s.Service.AppendEvent(ctx, sess, ev); err != nil {
		return err
	}
	if s.expireAfterPark && ev != nil && len(ev.LongRunningToolIDs) > 0 && s.parkEventWritten.CompareAndSwap(false, true) {
		// Deterministically wait for the subtask MaxWallclock budget to expire
		// immediately after the durable park event is persisted.
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func TestSubtaskRunner_PendingParkCheckBoundedAndSurvivesBudgetExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, closeLog := openTestEventLog(t)
	defer closeLog()

	wrappedSvc := &deadlineCheckingSessionService{Service: h.Service, expireAfterPark: true}
	gate := permissions.New(permissions.Options{Mode: permissions.ModeAsk})
	plugins, _, _ := buildTestDurablePlugins(t, h, gate)
	mutateTool := newTestMutateTool(t, "mutate_subtask_exp", &atomic.Int32{})

	subtaskLLM := &scriptedSubRunLLM{
		name: "subtask-park-before-expiry",
		turns: []*adkmodel.LLMResponse{
			subRunCallResp("st-exp-1", "mutate_subtask_exp", map[string]any{"target": "cache"}),
			{Content: genai.NewContentFromText("parked", genai.RoleModel)},
		},
	}
	parent, err := New(subtaskLLM,
		WithName("parent"),
		WithSessionService(wrappedSvc),
		WithSession("alice", "parent-subtask-exp"),
		WithGate(gate),
		WithPlugins(plugins...),
	)
	if err != nil {
		t.Fatalf("New parent: %v", err)
	}

	res, err := parent.RunSubtask(ctx, SubtaskSpec{
		Name:         "exp_mutator",
		SystemPrompt: "mutate cache",
		UserMessage:  "run mutate_subtask_exp",
		Tools:        []adktool.Tool{mutateTool},
		Model:        subtaskLLM,
		Budgets:      SubtaskBudgets{MaxWallclock: 300 * time.Millisecond},
	})
	if !errors.Is(err, ErrSubtaskPendingApproval) {
		t.Fatalf("RunSubtask after budget expiry err = %v, want ErrSubtaskPendingApproval", err)
	}
	if !res.PendingApproval || res.Truncated || res.PendingInterruptID == "" {
		t.Fatalf("RunSubtask after budget expiry res = %+v, want PendingApproval=true Truncated=false", res)
	}
	if !wrappedSvc.parkEventWritten.Load() {
		t.Fatal("expected park event to be persisted before budget expiry")
	}
	if !wrappedSvc.sawDeadline.Load() {
		t.Fatal("expected pendingSubtaskInterruptIDs SessionService.Get to carry a bounded deadline")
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

// TestSubagentRunner_ParentDirectMutatingOverrideStartsChildTurn verifies
// Thread 16: when an exact mutating override covers a declarative subagent,
// the parent's approval gate parks the subagent delegation itself before any
// child session exists. Approving that parent park supplies a non-nil
// ToolConfirmation with no child_interrupt_id metadata, which must start the
// child turn normally instead of failing in buildChildConfirmationResumeMessage.
func TestSubagentRunner_ParentDirectMutatingOverrideStartsChildTurn(t *testing.T) {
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
	// Do NOT pass "worker" as spawning: simulate an exact mutating override
	// covering "worker" so parent approval.Plugin parks "worker" directly.
	plugins, _, _ := buildTestDurablePlugins(t, h, gate)

	var childCalled atomic.Int32
	childLLM := &scriptedSubRunLLM{
		name: "child-direct-llm",
		turns: []*adkmodel.LLMResponse{
			{Content: genai.NewContentFromText("child executed after parent approval", genai.RoleModel)},
		},
	}
	child, err := New(&countingSubRunLLM{inner: childLLM, count: &childCalled},
		WithName("worker"),
		WithDescription("performs work"),
		WithEventLog(h),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}

	parentLLM := &scriptedSubRunLLM{
		name: "parent-direct-llm",
		turns: []*adkmodel.LLMResponse{
			subRunCallResp("parent-direct-1", "worker", map[string]any{"request": "do work"}),
			{Content: genai.NewContentFromText("parked on parent", genai.RoleModel)},
			{Content: genai.NewContentFromText("parent done", genai.RoleModel)},
		},
	}
	parent, err := New(parentLLM,
		WithName("coordinator"),
		WithEventLog(h),
		WithSession("alice", "parent-direct-sid"),
		WithGate(gate),
		WithPlugins(plugins...),
		WithSubagents([]*Agent{child}),
	)
	if err != nil {
		t.Fatalf("New parent: %v", err)
	}

	for _, rerr := range parent.Run(ctx, "delegate to worker") {
		if rerr != nil {
			t.Fatalf("parent.Run turn 1: %v", rerr)
		}
	}
	if childCalled.Load() != 0 {
		t.Fatalf("child LLM called %d times before parent-direct approval, want 0", childCalled.Load())
	}

	parks, err := h.ListParks(ctx, DefaultAppName, "alice", "parent-direct-sid")
	if err != nil || len(parks) != 1 || len(parks[0].Pending) != 1 {
		t.Fatalf("parent ListParks = %+v (err=%v), want 1 parent-direct approval park", parks, err)
	}
	if parks[0].Pending[0].ProposedTool != "worker" {
		t.Fatalf("parent park ProposedTool = %q, want worker", parks[0].Pending[0].ProposedTool)
	}
	parentInterruptID := parks[0].Pending[0].InterruptID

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
	var toolRespText string
	for ev, rerr := range parent.RunContent(ctx, approveMsg) {
		if rerr != nil {
			t.Fatalf("parent.RunContent approve: %v", rerr)
		}
		if ev != nil && ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if p != nil && p.FunctionResponse != nil && p.FunctionResponse.Name == "worker" {
					if out, ok := p.FunctionResponse.Response["result"].(string); ok {
						toolRespText = out
					}
					if errStr, ok := p.FunctionResponse.Response["error"].(string); ok && errStr != "" {
						t.Fatalf("approved parent-direct worker call returned error %q instead of starting child turn", errStr)
					}
				}
			}
		}
	}
	if childCalled.Load() != 1 {
		t.Fatalf("child LLM called %d times after parent-direct approval, want 1", childCalled.Load())
	}
	if !strings.Contains(toolRespText, "child executed after parent approval") {
		t.Fatalf("worker tool output = %q, want child response text", toolRespText)
	}
}

// TestSubagentRunner_BubbledConfirmationRefusesStaleChildInterrupt verifies
// Thread 7 end-to-end against ADK's real toolContextWrapper (where Session()
// returns nil): if a child's originally bubbled park is resolved directly and
// a DIFFERENT child park opens later, answering the stale parent confirmation
// must NOT forward the verdict onto the newer unreviewed child park.
func TestSubagentRunner_BubbledConfirmationRefusesStaleChildInterrupt(t *testing.T) {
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
	plugins, _, _ := buildTestDurablePlugins(t, h, gate, "worker")

	var execCount atomic.Int32
	mutateTool := newTestMutateTool(t, "mutate_target", &execCount)
	childLLM := &scriptedSubRunLLM{
		name: "child-stale-llm",
		turns: []*adkmodel.LLMResponse{
			subRunCallResp("child-call-1", "mutate_target", map[string]any{"target": "first"}),
			{Content: genai.NewContentFromText("parked 1", genai.RoleModel)},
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
		name: "parent-stale-llm",
		turns: []*adkmodel.LLMResponse{
			subRunCallResp("parent-sub-stale", "worker", map[string]any{"request": "mutate"}),
			{Content: genai.NewContentFromText("awaiting approval", genai.RoleModel)},
			{Content: genai.NewContentFromText("saw stale refusal", genai.RoleModel)},
		},
	}
	parent, err := New(parentLLM,
		WithName("coordinator"),
		WithEventLog(h),
		WithSession("alice", "parent-stale-sid"),
		WithGate(gate),
		WithPlugins(plugins...),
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
	parks, err := h.ListParks(ctx, DefaultAppName, "alice", "parent-stale-sid")
	if err != nil || len(parks) != 1 || len(parks[0].Pending) != 1 {
		t.Fatalf("parent ListParks = %+v (err=%v), want 1 bubbled park", parks, err)
	}
	parentInterruptID := parks[0].Pending[0].InterruptID

	// Directly resolve the original child park and plant a second, unreviewed
	// approval park in the child session.
	childSID := "parent-stale-sid:sub:worker:parent-sub-stale"
	childGet, err := h.Service.Get(ctx, &session.GetRequest{
		AppName:   DefaultAppName,
		UserID:    "alice",
		SessionID: childSID,
	})
	if err != nil || childGet == nil || childGet.Session == nil {
		t.Fatalf("Get child session %s: %v", childSID, err)
	}
	childParks := eventlog.ScanPendingParks(childGet.Session.Events())
	if len(childParks) != 1 {
		t.Fatalf("childParks = %+v, want 1", childParks)
	}
	origChildInterruptID := childParks[0].InterruptID

	resolveEv := session.NewEvent(ctx, "inv-direct-resolve")
	resolveEv.Author = "user"
	resolveEv.Content = &genai.Content{
		Role: genai.RoleUser,
		Parts: []*genai.Part{{
			FunctionResponse: &genai.FunctionResponse{
				ID:       origChildInterruptID,
				Name:     "adk_request_confirmation",
				Response: approval.ConfirmationResponse(approval.Verdict{Verdict: approval.OutcomeReject, Approver: "ops"}),
			},
		}},
	}
	if err := h.Service.AppendEvent(ctx, childGet.Session, resolveEv); err != nil {
		t.Fatalf("AppendEvent resolve child park: %v", err)
	}
	newParkEv := session.NewEvent(ctx, "inv-second-park")
	newParkEv.Author = "worker"
	newParkEv.LongRunningToolIDs = []string{"child-conf-second"}
	newParkEv.Content = &genai.Content{
		Role: genai.RoleModel,
		Parts: []*genai.Part{{
			FunctionCall: &genai.FunctionCall{
				ID:   "child-conf-second",
				Name: "adk_request_confirmation",
				Args: map[string]any{
					"originalFunctionCall": map[string]any{
						"id":   "child-call-2",
						"name": "mutate_target",
						"args": map[string]any{"target": "prod-danger"},
					},
					"toolConfirmation": map[string]any{
						"hint": "Approve mutate_target(target=prod-danger)?",
						"payload": map[string]any{
							"tool": "mutate_target",
							"args": map[string]any{"target": "prod-danger"},
						},
					},
				},
			},
		}},
	}
	if err := h.Service.AppendEvent(ctx, childGet.Session, newParkEv); err != nil {
		t.Fatalf("AppendEvent second child park: %v", err)
	}
	// Also append a second parent confirmation event for the SAME parentCallID
	// pointing at child-conf-second (Finding 2): replaying the OLDER
	// parentInterruptID must still bind strictly to the answered parent
	// confirmation (child-conf-1), never jumping ahead to child-conf-second.
	parentGet, err := h.Service.Get(ctx, &session.GetRequest{
		AppName:   DefaultAppName,
		UserID:    "alice",
		SessionID: "parent-stale-sid",
	})
	if err != nil || parentGet == nil || parentGet.Session == nil {
		t.Fatalf("Get parent session: %v", err)
	}
	secondParentPark := session.NewEvent(ctx, "inv-second-parent-park")
	secondParentPark.Author = "coordinator"
	secondParentPark.LongRunningToolIDs = []string{"parent-conf-second"}
	secondParentPark.Content = &genai.Content{
		Role: genai.RoleModel,
		Parts: []*genai.Part{{
			FunctionCall: &genai.FunctionCall{
				ID:   "parent-conf-second",
				Name: "adk_request_confirmation",
				Args: map[string]any{
					"originalFunctionCall": map[string]any{
						"id":   "parent-sub-stale",
						"name": "worker",
						"args": map[string]any{"request": "do work"},
					},
					"toolConfirmation": map[string]any{
						"hint": "Approve mutate_target(target=prod-danger)?",
						"payload": map[string]any{
							"child_interrupt_id": "child-conf-second",
							"tool":               "mutate_target",
						},
					},
				},
			},
		}},
	}
	if err := h.Service.AppendEvent(ctx, parentGet.Session, secondParentPark); err != nil {
		t.Fatalf("AppendEvent second parent park: %v", err)
	}

	// Answering the stale parent confirmation must refuse rather than approve
	// child-conf-second.
	approveStale := &genai.Content{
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
	var workerRefusal string
	for ev, rerr := range parent.RunContent(ctx, approveStale) {
		if rerr != nil {
			t.Fatalf("parent.RunContent stale approve: %v", rerr)
		}
		if ev != nil && ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if p != nil && p.FunctionResponse != nil && p.FunctionResponse.Name == "worker" {
					if out, ok := p.FunctionResponse.Response["result"].(string); ok {
						workerRefusal = out
					}
				}
			}
		}
	}
	if execCount.Load() != 0 {
		t.Fatalf("stale parent verdict executed child mutate_target %d times, want 0", execCount.Load())
	}
	if !strings.Contains(workerRefusal, "refused stale approval verdict") {
		t.Fatalf("expected stale verdict refusal message, got %q", workerRefusal)
	}
}

type countingSubRunLLM struct {
	inner adkmodel.LLM
	count *atomic.Int32
}

func (c *countingSubRunLLM) Name() string { return c.inner.Name() }

func (c *countingSubRunLLM) GenerateContent(ctx context.Context, req *adkmodel.LLMRequest, stream bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	c.count.Add(1)
	return c.inner.GenerateContent(ctx, req, stream)
}

func (c *countingSubRunLLM) Capabilities() adkmodel.Capabilities {
	if c.inner != nil {
		return c.inner.Capabilities()
	}
	return adkmodel.Capabilities{}
}
