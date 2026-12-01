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
