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

package autonomous

import (
	"context"
	"errors"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	coretools "github.com/go-steer/core-agent/v3/pkg/tools"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

type autoCompactionLLM struct {
	name          string
	toolName      string
	failSummary   bool
	mu            sync.Mutex
	mainCalls     int
	summaryCalls  int
	sawCompaction bool
}

func (l *autoCompactionLLM) Name() string { return l.name }

func (l *autoCompactionLLM) GenerateContent(_ context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	isSummarizer := req != nil && (req.Config == nil || len(req.Config.Tools) == 0)
	l.mu.Lock()
	if isSummarizer {
		l.summaryCalls++
		fail := l.failSummary
		l.mu.Unlock()
		return func(yield func(*adkmodel.LLMResponse, error) bool) {
			if fail {
				yield(nil, errors.New("summarizer unavailable"))
				return
			}
			yield(&adkmodel.LLMResponse{
				Content: genai.NewContentFromText("# Current state\nCompacted big tool result.", genai.RoleModel),
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount:     50_000,
					CandidatesTokenCount: 150,
				},
				FinishReason: genai.FinishReasonStop,
				TurnComplete: true,
			}, nil)
		}
	}
	l.mainCalls++
	hasSummary := autoReqHasSubstring(req, "[Conversation compacted.")
	hasRawToolResp := autoReqHasFunctionResponse(req, l.toolName)
	if hasSummary {
		l.sawCompaction = true
	}
	callNo := l.mainCalls
	l.mu.Unlock()

	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if !hasSummary && hasRawToolResp && (!l.failSummary || callNo >= 3) {
			yield(&adkmodel.LLMResponse{
				Content: genai.NewContentFromText("unbounded without compaction", genai.RoleModel),
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount:     50_000,
					CandidatesTokenCount: 20,
				},
				FinishReason: genai.FinishReasonStop,
				TurnComplete: true,
			}, nil)
			return
		}
		if !hasSummary {
			yield(&adkmodel.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{
						FunctionCall: &genai.FunctionCall{
							ID:   "auto-big-" + string(rune('0'+callNo)),
							Name: l.toolName,
							Args: map[string]any{},
						},
					}},
				},
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount:     10_000,
					CandidatesTokenCount: 50,
				},
				FinishReason: genai.FinishReasonStop,
				TurnComplete: true,
			}, nil)
			return
		}
		yield(&adkmodel.LLMResponse{
			Content: genai.NewContentFromText("finished after compaction", genai.RoleModel),
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     1_200,
				CandidatesTokenCount: 40,
			},
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
		}, nil)
	}
}

func (*autoCompactionLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func autoReqHasFunctionResponse(req *adkmodel.LLMRequest, toolName string) bool {
	if req == nil {
		return false
	}
	for _, c := range req.Contents {
		if c == nil {
			continue
		}
		for _, p := range c.Parts {
			if p != nil && p.FunctionResponse != nil && p.FunctionResponse.Name == toolName {
				return true
			}
		}
	}
	return false
}

func autoReqHasSubstring(req *adkmodel.LLMRequest, needle string) bool {
	if req == nil {
		return false
	}
	for _, c := range req.Contents {
		if c == nil {
			continue
		}
		for _, p := range c.Parts {
			if p != nil && strings.Contains(p.Text, needle) {
				return true
			}
		}
	}
	return false
}

// TestAutonomous_ContinuesCompactsAndCompletesAfterContextBudgetCut pins
// #1298: when a turn is cut in flight by the in-turn context budget with
// compaction pending, autonomous.Run (even with retryPolicy == nil and
// WithStopOnNaturalEnd) advances to the next turn so pre-turn compaction
// reduces context and resumes cleanly rather than aborting with
// StopReasonRetryAborted.
func TestAutonomous_ContinuesCompactsAndCompletesAfterContextBudgetCut(t *testing.T) {
	t.Parallel()
	const modelID = "gemini-2.5-pro"
	type emptyArgs struct{}
	bigPayload := strings.Repeat("A", 40_000*usage.BytesPerTokenEstimate)
	bigTool, err := functiontool.New(
		functiontool.Config{Name: "big_read", Description: "Returns large output."},
		func(_ adkagent.Context, _ emptyArgs) (map[string]any, error) {
			return map[string]any{"output": bigPayload}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	llm := &autoCompactionLLM{name: modelID, toolName: "big_read"}
	ownTr := usage.NewTracker()
	build := func(extras []tool.Tool) (*agent.Agent, error) {
		all := append([]tool.Tool{bigTool}, extras...)
		return agent.New(llm,
			agent.WithMode(agent.ModeAutonomous),
			agent.WithUsageTracker(ownTr),
			agent.WithCompactor(&agent.DefaultCompactor{Threshold: 0.021}),
			agent.WithTools(all),
		)
	}

	res, err := Run(context.Background(), build, "inspect and solve",
		WithMaxTurns(5),
		WithStopOnNaturalEnd(),
		WithTracker(ownTr, usage.Pricing{InputPerMTok: 1, OutputPerMTok: 1}),
	)
	if err != nil {
		t.Fatalf("autonomous.Run err = %v (Reason=%s), want clean completion after compaction", err, res.Reason)
	}
	if res.Reason != StopReasonCompleted {
		t.Fatalf("Reason = %s, want %s", res.Reason, StopReasonCompleted)
	}
	if !strings.Contains(res.FinalText, "finished after compaction") {
		t.Errorf("FinalText = %q, want finished after compaction", res.FinalText)
	}
	if res.Turns != 2 {
		t.Errorf("Turns = %d, want 2 (turn 1 cut, turn 2 compacted and finished)", res.Turns)
	}
	// RunResult must include pre-turn compaction summarizer spend (10K +
	// 50K summarizer + 1.2K = 61.2K input tokens) without double-counting.
	if res.InputTokens != 61_200 {
		t.Errorf("RunResult.InputTokens = %d, want 61200 (10K + 50K summarizer + 1.2K)", res.InputTokens)
	}
	if res.CostUSD <= 0 {
		t.Errorf("RunResult.CostUSD = %v, want > 0", res.CostUSD)
	}
	llm.mu.Lock()
	summaryCalls, sawCompaction := llm.summaryCalls, llm.sawCompaction
	llm.mu.Unlock()
	if summaryCalls != 1 || !sawCompaction {
		t.Errorf("summaryCalls=%d sawCompaction=%v, want 1 and true", summaryCalls, sawCompaction)
	}
}

// TestAutonomous_ContextBudgetCutStillHonorsMaxTurns verifies that when
// the summarizer fails right after an in-turn context cut, pre-turn
// compaction immediately escalates to mechanical truncation on turn 2
// instead of re-entering the model uncompacted.
func TestAutonomous_ContextBudgetCutStillHonorsMaxTurns(t *testing.T) {
	t.Parallel()
	const modelID = "gemini-2.5-pro"
	type emptyArgs struct{}
	bigPayload := strings.Repeat("B", 40_000*usage.BytesPerTokenEstimate)
	bigTool, err := functiontool.New(
		functiontool.Config{Name: "big_read", Description: "Returns large output."},
		func(_ adkagent.Context, _ emptyArgs) (map[string]any, error) {
			return map[string]any{"output": bigPayload}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	llm := &autoCompactionLLM{name: modelID, toolName: "big_read", failSummary: true}
	ownTr := usage.NewTracker()
	build := func(extras []tool.Tool) (*agent.Agent, error) {
		all := append([]tool.Tool{bigTool}, extras...)
		return agent.New(llm,
			agent.WithMode(agent.ModeAutonomous),
			agent.WithUsageTracker(ownTr),
			agent.WithCompactor(&agent.DefaultCompactor{Threshold: 0.021}),
			agent.WithTools(all),
		)
	}

	res, err := Run(context.Background(), build, "inspect",
		WithMaxTurns(3),
		WithStopOnNaturalEnd(),
		WithTracker(ownTr, usage.Pricing{}),
	)
	if err != nil {
		t.Fatalf("autonomous.Run err = %v, want clean completion after mechanical fallback", err)
	}
	// Turn 1 cuts -> Turn 2 summarizer fails -> urgent post-cut flag
	// escalates immediately to mechanical truncation -> Turn 2 sees the
	// mechanical compaction boundary and finishes cleanly!
	if res.Reason != StopReasonCompleted {
		t.Fatalf("Reason = %s, want %s (urgent mechanical fallback should recover)", res.Reason, StopReasonCompleted)
	}
	if res.Turns != 2 {
		t.Errorf("Turns = %d, want 2 (immediate mechanical fallback on turn 2)", res.Turns)
	}
	llm.mu.Lock()
	sawCompaction := llm.sawCompaction
	llm.mu.Unlock()
	if !sawCompaction {
		t.Errorf("expected mechanical compaction boundary to be visible on turn 2")
	}
}

// TestAutonomous_ContextBudgetCutNoCompactorStopsCleanly verifies that
// when no compactor is wired and a turn cuts on the 0.95 hard ceiling,
// autonomous.Run aborts cleanly instead of spinning to MaxTurns.
func TestAutonomous_ContextBudgetCutNoCompactorStopsCleanly(t *testing.T) {
	t.Parallel()
	const modelID = "claude-opus-4-1"
	window := usage.ContextWindowSizeFor(modelID)
	type emptyArgs struct{}
	bigPayload := strings.Repeat("H", int(0.90*float64(window))*usage.BytesPerTokenEstimate)
	bigTool, err := functiontool.New(
		functiontool.Config{Name: "huge_read", Description: "Returns huge output."},
		func(_ adkagent.Context, _ emptyArgs) (map[string]any, error) {
			return map[string]any{"output": bigPayload}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	llm := &autoCompactionLLM{name: modelID, toolName: "huge_read"}
	ownTr := usage.NewTracker()
	build := func(extras []tool.Tool) (*agent.Agent, error) {
		all := append([]tool.Tool{bigTool}, extras...)
		return agent.New(llm,
			agent.WithMode(agent.ModeAutonomous),
			agent.WithUsageTracker(ownTr),
			agent.WithTools(all),
		)
	}

	res, err := Run(context.Background(), build, "inspect",
		WithMaxTurns(5),
		WithStopOnNaturalEnd(),
		WithTracker(ownTr, usage.Pricing{}),
	)
	if err == nil || res.Reason != StopReasonRetryAborted {
		t.Fatalf("Run without compactor = (%+v, %v), want StopReasonRetryAborted with error", res, err)
	}
	if res.Turns != 1 {
		t.Errorf("Turns = %d, want 1 (must stop on first cut when no compactor is wired)", res.Turns)
	}
}

type scheduleAndCutLLM struct {
	name     string
	toolName string
}

func (l *scheduleAndCutLLM) Name() string { return l.name }

func (l *scheduleAndCutLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{
			Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{
					{
						FunctionCall: &genai.FunctionCall{
							ID:   "sched-1",
							Name: coretools.ScheduleToolName(""),
							Args: map[string]any{"wake_in_sec": 300, "detail": "wait for rollout"},
						},
					},
					{
						FunctionCall: &genai.FunctionCall{
							ID:   "big-1",
							Name: l.toolName,
							Args: map[string]any{},
						},
					},
				},
			},
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     10_000,
				CandidatesTokenCount: 50,
			},
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
		}, nil)
	}
}

func (*scheduleAndCutLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// TestAutonomous_ContextBudgetCutPreservesScheduleSignal verifies that
// when a turn both calls schedule_next_turn and trips the in-turn
// context budget, the schedule signal is harvested and ExitOnDefer
// returns StopReasonDeferred rather than looping immediately.
func TestAutonomous_ContextBudgetCutPreservesScheduleSignal(t *testing.T) {
	t.Parallel()
	const modelID = "gemini-2.5-pro"
	type emptyArgs struct{}
	bigPayload := strings.Repeat("S", 40_000*usage.BytesPerTokenEstimate)
	bigTool, err := functiontool.New(
		functiontool.Config{Name: "big_read", Description: "Returns large output."},
		func(_ adkagent.Context, _ emptyArgs) (map[string]any, error) {
			return map[string]any{"output": bigPayload}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	ownTr := usage.NewTracker()
	build := func(extras []tool.Tool) (*agent.Agent, error) {
		all := append([]tool.Tool{bigTool}, extras...)
		return agent.New(&scheduleAndCutLLM{name: modelID, toolName: "big_read"},
			agent.WithMode(agent.ModeAutonomous),
			agent.WithUsageTracker(ownTr),
			agent.WithCompactor(&agent.DefaultCompactor{Threshold: 0.021}),
			agent.WithTools(all),
		)
	}

	res, err := Run(context.Background(), build, "monitor",
		WithMaxTurns(5),
		WithScheduler(coretools.ExitOnDeferScheduler()),
		WithTracker(ownTr, usage.Pricing{}),
	)
	if err != nil {
		t.Fatalf("Run err = %v, want nil with StopReasonDeferred", err)
	}
	if res.Reason != StopReasonDeferred {
		t.Fatalf("Reason = %s, want %s", res.Reason, StopReasonDeferred)
	}
	if res.Turns != 1 {
		t.Errorf("Turns = %d, want 1", res.Turns)
	}
}

type alwaysOversizedAutoLLM struct {
	name         string
	toolName     string
	mu           sync.Mutex
	mainCalls    int
	summaryCalls int
}

func (l *alwaysOversizedAutoLLM) Name() string { return l.name }

func (l *alwaysOversizedAutoLLM) GenerateContent(_ context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	isSummarizer := req != nil && (req.Config == nil || len(req.Config.Tools) == 0)
	l.mu.Lock()
	if isSummarizer {
		l.summaryCalls++
		l.mu.Unlock()
		return func(yield func(*adkmodel.LLMResponse, error) bool) {
			yield(&adkmodel.LLMResponse{
				Content: genai.NewContentFromText("# Current state\nCompacted oversized read.", genai.RoleModel),
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount:     50_000,
					CandidatesTokenCount: 100,
				},
				FinishReason: genai.FinishReasonStop,
				TurnComplete: true,
			}, nil)
		}
	}
	l.mainCalls++
	callNo := l.mainCalls
	l.mu.Unlock()
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{
			Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{
					FunctionCall: &genai.FunctionCall{
						ID:   "oversized-" + string(rune('a'+callNo)),
						Name: l.toolName,
						Args: map[string]any{},
					},
				}},
			},
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     10_000,
				CandidatesTokenCount: 40,
			},
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
		}, nil)
	}
}

func (*alwaysOversizedAutoLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// TestAutonomous_ConsecutiveOversizedToolCutsStopBeforeMaxTurns proves
// that when every turn's tool returns a payload exceeding the in-turn
// bound and compaction succeeds on every turn, autonomous.Run stops after
// maxConsecutiveContextCuts consecutive cut turns instead of looping to
// MaxTurns (even when a permissive RetryPolicy is installed).
func TestAutonomous_ConsecutiveOversizedToolCutsStopBeforeMaxTurns(t *testing.T) {
	t.Parallel()
	const modelID = "gemini-2.5-pro"
	type emptyArgs struct{}
	bigPayload := strings.Repeat("O", 40_000*usage.BytesPerTokenEstimate)
	bigTool, err := functiontool.New(
		functiontool.Config{Name: "big_read", Description: "Returns oversized output every time."},
		func(_ adkagent.Context, _ emptyArgs) (map[string]any, error) {
			return map[string]any{"output": bigPayload}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	llm := &alwaysOversizedAutoLLM{name: modelID, toolName: "big_read"}
	ownTr := usage.NewTracker()
	build := func(extras []tool.Tool) (*agent.Agent, error) {
		all := append([]tool.Tool{bigTool}, extras...)
		return agent.New(llm,
			agent.WithMode(agent.ModeAutonomous),
			agent.WithUsageTracker(ownTr),
			agent.WithCompactor(&agent.DefaultCompactor{Threshold: 0.021}),
			agent.WithTools(all),
		)
	}

	res, err := Run(context.Background(), build, "inspect oversized stream",
		WithMaxTurns(20),
		WithRetryPolicy(func(error, int) RetryDecision { return RetryTurn }),
		WithTracker(ownTr, usage.Pricing{}),
	)
	if err == nil || res.Reason != StopReasonRetryAborted {
		t.Fatalf("Run = (%+v, %v), want StopReasonRetryAborted with error", res, err)
	}
	if !strings.Contains(err.Error(), "consecutive turns cut by in-turn context budget") {
		t.Errorf("err = %q, want consecutive turns cut message", err.Error())
	}
	if res.Turns != maxConsecutiveContextCuts {
		t.Errorf("Turns = %d, want %d (must stop before MaxTurns=20)", res.Turns, maxConsecutiveContextCuts)
	}
	llm.mu.Lock()
	summaryCalls := llm.summaryCalls
	llm.mu.Unlock()
	if summaryCalls != maxConsecutiveContextCuts-1 {
		t.Errorf("summaryCalls = %d, want %d", summaryCalls, maxConsecutiveContextCuts-1)
	}
}

// TestAutonomous_InternalUsageIgnoresConcurrentSharedTrackerSpend proves
// that autonomous.Run folds only the agent's own internal LLM usage
// (compaction summarizer) via Agent.InternalLLMUsage() and does not
// misattribute concurrent side-usage appends from sibling sessions on a
// shared usage.Tracker into RunResult or WithMaxCost.
func TestAutonomous_InternalUsageIgnoresConcurrentSharedTrackerSpend(t *testing.T) {
	t.Parallel()
	const modelID = "gemini-2.5-pro"
	sharedTr := usage.NewTracker()
	type emptyArgs struct{}
	bigPayload := strings.Repeat("Q", 40_000*usage.BytesPerTokenEstimate)
	bigTool, err := functiontool.New(
		functiontool.Config{Name: "big_read", Description: "Returns large output and simulates sibling spend."},
		func(_ adkagent.Context, _ emptyArgs) (map[string]any, error) {
			// Simulate a concurrent sibling subagent billing $5.00 / 500K
			// tokens as side usage onto the shared tracker mid-turn.
			sharedTr.AppendSideUsage("claude-opus-4-1", usage.TurnUsage{
				InputTokens:  500_000,
				OutputTokens: 1_000,
			}, usage.Pricing{InputPerMTok: 10, OutputPerMTok: 10})
			return map[string]any{"output": bigPayload}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	llm := &autoCompactionLLM{name: modelID, toolName: "big_read"}
	build := func(extras []tool.Tool) (*agent.Agent, error) {
		all := append([]tool.Tool{bigTool}, extras...)
		return agent.New(llm,
			agent.WithMode(agent.ModeAutonomous),
			agent.WithUsageTracker(sharedTr),
			agent.WithCompactor(&agent.DefaultCompactor{Threshold: 0.021}),
			agent.WithTools(all),
		)
	}

	// MaxCost $1.00 is well below the sibling's $5.00 side spend, but well
	// above this agent's own turns + compaction summarizer (~$0.08).
	res, err := Run(context.Background(), build, "inspect and solve",
		WithMaxTurns(5),
		WithMaxCost(1.00),
		WithStopOnNaturalEnd(),
		WithTracker(sharedTr, usage.Pricing{InputPerMTok: 1, OutputPerMTok: 1}),
	)
	if err != nil {
		t.Fatalf("Run err = %v (Reason=%s), want clean completion unaffected by sibling spend", err, res.Reason)
	}
	if res.Reason != StopReasonCompleted {
		t.Fatalf("Reason = %s, want %s (sibling side spend must not trip WithMaxCost)", res.Reason, StopReasonCompleted)
	}
	// Exact own input tokens: 10K turn 1 + 50K summarizer + 1.2K turn 2 = 61,200
	// (must NOT include the sibling's 500,000 tokens).
	if res.InputTokens != 61_200 {
		t.Errorf("RunResult.InputTokens = %d, want 61200 (excluding sibling's 500000)", res.InputTokens)
	}
	if res.CostUSD >= 1.00 {
		t.Errorf("RunResult.CostUSD = $%.4f, want < $1.00 (excluding sibling's $5.00)", res.CostUSD)
	}
}

type taskModeScheduleLLM struct {
	name  string
	calls int
}

func (l *taskModeScheduleLLM) Name() string { return l.name }

func (l *taskModeScheduleLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.calls++
	callNo := l.calls
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if callNo == 1 {
			yield(&adkmodel.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{
						FunctionCall: &genai.FunctionCall{
							ID:   "sched-task-1",
							Name: coretools.ScheduleToolName(""),
							Args: map[string]any{"wake_in_sec": 300, "detail": "wait for deploy"},
						},
					}},
				},
				FinishReason: genai.FinishReasonStop,
				TurnComplete: true,
			}, nil)
			return
		}
		yield(&adkmodel.LLMResponse{
			Content:      genai.NewContentFromText("monitoring rollout; scheduled follow-up", genai.RoleModel),
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
		}, nil)
	}
}

func (*taskModeScheduleLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// TestAutonomous_TaskModeScheduledTurnPreservesTextInsteadOfStallText
// proves that a task-mode agent calling schedule_next_turn has scheduleCh
// harvested before task-mode stall detection so its final text is
// preserved instead of overwritten by StallText.
func TestAutonomous_TaskModeScheduledTurnPreservesTextInsteadOfStallText(t *testing.T) {
	t.Parallel()
	build := func(extras []tool.Tool) (*agent.Agent, error) {
		return agent.New(&taskModeScheduleLLM{name: "gemini-2.5-pro"},
			agent.WithName("deploy_watcher"),
			agent.WithMode(agent.ModeAutonomous),
			agent.WithSubagentMode(agent.SubagentModeTask),
			agent.WithTools(extras),
		)
	}

	res, err := Run(context.Background(), build, "watch rollout",
		WithMaxTurns(3),
		WithScheduler(coretools.ExitOnDeferScheduler()),
	)
	if err != nil {
		t.Fatalf("Run err = %v, want nil with StopReasonDeferred", err)
	}
	if res.Reason != StopReasonDeferred {
		t.Fatalf("Reason = %s, want %s", res.Reason, StopReasonDeferred)
	}
	if agent.Stalled(res.FinalText) {
		t.Errorf("FinalText was overwritten with StallText: %q", res.FinalText)
	}
	if !strings.Contains(res.FinalText, "monitoring rollout") {
		t.Errorf("FinalText = %q, want monitoring rollout", res.FinalText)
	}
}

type alwaysScheduleAndCutLLM struct {
	name         string
	toolName     string
	mu           sync.Mutex
	mainCalls    int
	summaryCalls int
}

func (l *alwaysScheduleAndCutLLM) Name() string { return l.name }

func (l *alwaysScheduleAndCutLLM) GenerateContent(_ context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	isSummarizer := req != nil && (req.Config == nil || len(req.Config.Tools) == 0)
	l.mu.Lock()
	if isSummarizer {
		l.summaryCalls++
		l.mu.Unlock()
		return func(yield func(*adkmodel.LLMResponse, error) bool) {
			yield(&adkmodel.LLMResponse{
				Content: genai.NewContentFromText("# Current state\nCompacted scheduled oversized turn.", genai.RoleModel),
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount:     50_000,
					CandidatesTokenCount: 100,
				},
				FinishReason: genai.FinishReasonStop,
				TurnComplete: true,
			}, nil)
		}
	}
	l.mainCalls++
	callNo := l.mainCalls
	l.mu.Unlock()
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{
			Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{
					{
						FunctionCall: &genai.FunctionCall{
							ID:   "sched-cut-" + string(rune('a'+callNo)),
							Name: coretools.ScheduleToolName(""),
							Args: map[string]any{"wake_in_sec": 1, "detail": "retry shortly"},
						},
					},
					{
						FunctionCall: &genai.FunctionCall{
							ID:   "big-cut-" + string(rune('a'+callNo)),
							Name: l.toolName,
							Args: map[string]any{},
						},
					},
				},
			},
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     10_000,
				CandidatesTokenCount: 40,
			},
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
		}, nil)
	}
}

func (*alwaysScheduleAndCutLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// TestAutonomous_ConsecutiveScheduledContextCutsStopBeforeMaxTurns proves
// that when every turn both calls schedule_next_turn and hits the in-turn
// context budget cut under a waking scheduler (BeforeNextTurn returns nil),
// consecutiveContextCuts still counts those cuts and stops cleanly at
// maxConsecutiveContextCuts instead of waking all the way to MaxTurns.
func TestAutonomous_ConsecutiveScheduledContextCutsStopBeforeMaxTurns(t *testing.T) {
	t.Parallel()
	const modelID = "gemini-2.5-pro"
	type emptyArgs struct{}
	bigPayload := strings.Repeat("W", 40_000*usage.BytesPerTokenEstimate)
	bigTool, err := functiontool.New(
		functiontool.Config{Name: "big_read", Description: "Returns oversized output."},
		func(_ adkagent.Context, _ emptyArgs) (map[string]any, error) {
			return map[string]any{"output": bigPayload}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	llm := &alwaysScheduleAndCutLLM{name: modelID, toolName: "big_read"}
	ownTr := usage.NewTracker()
	build := func(extras []tool.Tool) (*agent.Agent, error) {
		all := append([]tool.Tool{bigTool}, extras...)
		return agent.New(llm,
			agent.WithMode(agent.ModeAutonomous),
			agent.WithUsageTracker(ownTr),
			agent.WithCompactor(&agent.DefaultCompactor{Threshold: 0.021}),
			agent.WithTools(all),
		)
	}

	wakes := 0
	wakingSched := coretools.SchedulerFunc(func(_ context.Context, _ coretools.ScheduleEvent) error {
		wakes++
		return nil
	})
	res, err := Run(context.Background(), build, "monitor oversized stream",
		WithMaxTurns(20),
		WithScheduler(wakingSched),
		WithTracker(ownTr, usage.Pricing{}),
	)
	if err == nil || res.Reason != StopReasonRetryAborted {
		t.Fatalf("Run = (%+v, %v), want StopReasonRetryAborted with error", res, err)
	}
	if !strings.Contains(err.Error(), "consecutive turns cut by in-turn context budget") {
		t.Errorf("err = %q, want consecutive turns cut message", err.Error())
	}
	if res.Turns != maxConsecutiveContextCuts {
		t.Errorf("Turns = %d, want %d (must stop before MaxTurns=20)", res.Turns, maxConsecutiveContextCuts)
	}
	llm.mu.Lock()
	summaryCalls := llm.summaryCalls
	llm.mu.Unlock()
	if summaryCalls != maxConsecutiveContextCuts-1 {
		t.Errorf("summaryCalls = %d, want %d", summaryCalls, maxConsecutiveContextCuts-1)
	}
	if wakes != maxConsecutiveContextCuts-1 {
		t.Errorf("scheduler wakes = %d, want %d (abort before sleeping on terminal cut)", wakes, maxConsecutiveContextCuts-1)
	}
}

// TestAutonomous_DeferredResumptionsPreserveConsecutiveContextCuts proves
// that consecutiveContextCuts persists across StopReasonDeferred checkpoints
// and Resume boundaries so repeated cut+defer turns still abort cleanly at
// maxConsecutiveContextCuts rather than resetting to zero on every Resume.
func TestAutonomous_DeferredResumptionsPreserveConsecutiveContextCuts(t *testing.T) {
	t.Parallel()
	const modelID = "gemini-2.5-pro"
	h, cleanup := openTestEventLog(t)
	defer cleanup()

	type emptyArgs struct{}
	bigPayload := strings.Repeat("D", 40_000*usage.BytesPerTokenEstimate)
	bigTool, err := functiontool.New(
		functiontool.Config{Name: "big_read", Description: "Returns oversized output."},
		func(_ adkagent.Context, _ emptyArgs) (map[string]any, error) {
			return map[string]any{"output": bigPayload}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	llm := &alwaysScheduleAndCutLLM{name: modelID, toolName: "big_read"}
	newRun := func() (BuildFunc, ResumeBuildFunc, *usage.Tracker) {
		tr := usage.NewTracker()
		buildRes := func(extras []tool.Tool, sessionID string) (*agent.Agent, error) {
			all := append([]tool.Tool{bigTool}, extras...)
			return agent.New(llm,
				agent.WithAppName("app"),
				agent.WithSession("u-defer-cuts", sessionID),
				agent.WithEventLog(h),
				agent.WithMode(agent.ModeAutonomous),
				agent.WithUsageTracker(tr),
				agent.WithCompactor(&agent.DefaultCompactor{Threshold: 0.021}),
				agent.WithTools(all),
			)
		}
		build := func(extras []tool.Tool) (*agent.Agent, error) {
			return buildRes(extras, "sess-defer-cuts")
		}
		return build, buildRes, tr
	}

	// Run 1: cut #1 -> StopReasonDeferred with consecutive_context_cuts=1.
	build1, _, tr1 := newRun()
	res1, err := Run(context.Background(), build1, "monitor oversized stream",
		WithMaxTurns(20),
		WithMaxDefer(50*time.Millisecond),
		WithScheduler(coretools.ExitOnDeferScheduler()),
		WithTracker(tr1, usage.Pricing{}),
	)
	if err != nil || res1.Reason != StopReasonDeferred {
		t.Fatalf("Run 1 = (%+v, %v), want StopReasonDeferred", res1, err)
	}

	ref := SessionRef{Handle: h, AppName: "app", UserID: "u-defer-cuts", SessionID: "sess-defer-cuts"}

	// Resume 1: cut #2 -> StopReasonDeferred with consecutive_context_cuts=2.
	_, buildRes2, tr2 := newRun()
	res2, err := Resume(context.Background(), buildRes2, ref,
		WithMaxTurns(20),
		WithMaxDefer(50*time.Millisecond),
		WithScheduler(coretools.ExitOnDeferScheduler()),
		WithTracker(tr2, usage.Pricing{}),
	)
	if err != nil || res2.Reason != StopReasonDeferred {
		t.Fatalf("Resume 1 = (%+v, %v), want StopReasonDeferred", res2, err)
	}

	// Resume 2: cut #3 reaches maxConsecutiveContextCuts -> StopReasonRetryAborted.
	_, buildRes3, tr3 := newRun()
	res3, err := Resume(context.Background(), buildRes3, ref,
		WithMaxTurns(20),
		WithMaxDefer(50*time.Millisecond),
		WithScheduler(coretools.ExitOnDeferScheduler()),
		WithTracker(tr3, usage.Pricing{}),
	)
	if err == nil || res3.Reason != StopReasonRetryAborted {
		t.Fatalf("Resume 2 = (%+v, %v), want StopReasonRetryAborted with error", res3, err)
	}
	if !strings.Contains(err.Error(), "consecutive turns cut by in-turn context budget") {
		t.Errorf("Resume 2 err = %q, want consecutive turns cut message", err.Error())
	}
	if res3.Turns != maxConsecutiveContextCuts {
		t.Errorf("Resume 2 Turns = %d, want %d", res3.Turns, maxConsecutiveContextCuts)
	}
	// Both Resume 1 and Resume 2 must have armed and run pre-turn compaction
	// on their newly built Agents before issuing the resumed model request.
	llm.mu.Lock()
	summariesBeforeAbort := llm.summaryCalls
	llm.mu.Unlock()
	if summariesBeforeAbort < 2 {
		t.Errorf("summaryCalls across deferred resumes = %d, want >= 2 (ArmCompactionAfterCut must compact before resumed turns)", summariesBeforeAbort)
	}

	// Resume 3 after StopReasonRetryAborted (operator resuming an aborted run):
	// must compact the oversized history AND reset consecutiveContextCuts so
	// the resumed run gets a fresh cut budget instead of aborting on cut #1.
	_, buildRes4, tr4 := newRun()
	res4, err := Resume(context.Background(), buildRes4, ref,
		WithMaxTurns(20),
		WithMaxDefer(50*time.Millisecond),
		WithScheduler(coretools.ExitOnDeferScheduler()),
		WithTracker(tr4, usage.Pricing{}),
	)
	if err != nil || res4.Reason != StopReasonDeferred {
		t.Fatalf("Resume 3 after abort = (%+v, %v), want StopReasonDeferred (fresh cut budget)", res4, err)
	}
	llm.mu.Lock()
	summariesAfterAbortResume := llm.summaryCalls
	llm.mu.Unlock()
	if summariesAfterAbortResume <= summariesBeforeAbort {
		t.Errorf("summaryCalls after abort resume = %d, want > %d (must compact before resumed turn)", summariesAfterAbortResume, summariesBeforeAbort)
	}
}
