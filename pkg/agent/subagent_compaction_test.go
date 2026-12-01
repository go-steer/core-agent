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
	"fmt"
	"iter"
	"strings"
	"sync"
	"testing"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// syncSubagentCompactionLLM runs a single big tool call on pass 1,
// answers tool-less summarizer calls when compaction runs, and completes
// on pass 2 once the compacted summary is visible (either via plain text
// for chat mode or via finish_task for task mode).
type syncSubagentCompactionLLM struct {
	name     string
	toolName string
	taskMode bool

	mu           sync.Mutex
	mainCalls    int
	summaryCalls int
	mainReqs     []*adkmodel.LLMRequest
	summaryReqs  []*adkmodel.LLMRequest
}

func (l *syncSubagentCompactionLLM) Name() string { return l.name }

func (l *syncSubagentCompactionLLM) GenerateContent(_ context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	isSummarizer := req != nil && (req.Config == nil || len(req.Config.Tools) == 0)
	l.mu.Lock()
	if isSummarizer {
		l.summaryCalls++
		l.summaryReqs = append(l.summaryReqs, req)
		l.mu.Unlock()
		return func(yield func(*adkmodel.LLMResponse, error) bool) {
			yield(&adkmodel.LLMResponse{
				Content: genai.NewContentFromText("# Current state\nSummarized subagent tool dump.", genai.RoleModel),
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount:     50_000,
					CandidatesTokenCount: 250,
				},
				FinishReason: genai.FinishReasonStop,
				TurnComplete: true,
			}, nil)
		}
	}
	l.mainCalls++
	callNo := l.mainCalls
	l.mainReqs = append(l.mainReqs, req)
	hasSummary := requestHasSubstring(req, "[Conversation compacted.")
	hasRawToolResp := requestHasFunctionResponse(req, l.toolName)
	l.mu.Unlock()

	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if !hasSummary && hasRawToolResp {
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
							ID:   fmt.Sprintf("sub-big-%d", callNo),
							Name: l.toolName,
							Args: map[string]any{},
						},
					}},
				},
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount:     10_000,
					CandidatesTokenCount: 60,
				},
				FinishReason: genai.FinishReasonStop,
				TurnComplete: true,
			}, nil)
			return
		}
		if l.taskMode {
			yield(&adkmodel.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{
						FunctionCall: &genai.FunctionCall{
							ID:   "finish-1",
							Name: FinishTaskToolName,
							Args: map[string]any{"result": "task compacted and solved"},
						},
					}},
				},
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount:     1_500,
					CandidatesTokenCount: 40,
				},
				FinishReason: genai.FinishReasonStop,
				TurnComplete: true,
			}, nil)
			return
		}
		yield(&adkmodel.LLMResponse{
			Content: genai.NewContentFromText("subagent compacted and solved", genai.RoleModel),
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     1_500,
				CandidatesTokenCount: 40,
			},
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
		}, nil)
	}
}

func requestHasFunctionResponse(req *adkmodel.LLMRequest, toolName string) bool {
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

func makeBigPayloadTool(t *testing.T, name, payload string) tool.Tool {
	t.Helper()
	type emptyArgs struct{}
	tl, err := functiontool.New(
		functiontool.Config{Name: name, Description: "Returns a large diagnostic payload."},
		func(_ adkagent.Context, _ emptyArgs) (map[string]any, error) {
			return map[string]any{"output": payload}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}
	return tl
}

// TestSyncSubagent_InheritsCompactionAndBoundsInTurnContext pins #1298
// on the synchronous subagent door (WithSubagents / NewSubagentTool):
//   - Child inherits parent's compactor (threshold 0.021 on 1M window ->
//     trigger ~22K, in-turn bound ~44K) without needing its own tracker.
//   - Pass 1 cuts in flight before the 50K+ follow-up model call is built.
//   - Child compacts its branch-tagged events, writes a boundary event,
//     resumes Pass 2 on the compacted summary, and completes cleanly.
//   - Durable turn-cut row and compaction boundary land in the child's
//     eventlog session with ev.Branch == "worker".
//   - Parent's Last(), ContextWindowSize(), and pending #975 estimate
//     remain completely intact (#1203), while parent Totals include both
//     subagent turns and compaction summarizer spend.
func TestSyncSubagent_InheritsCompactionAndBoundsInTurnContext(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, DefaultAppName, "u", "parent-1298-sync")

	// Seed parent below its own 42K in-turn bound (10K measured + 6K bytes =
	// 12K est) so the parent turn finishes cleanly while still letting us
	// verify #1203 (parent Last() and pending #975 bytes remain intact).
	const (
		parentFill    = 10_000
		parentPending = 6_000
	)
	parentTr := usage.NewTracker()
	parentTr.AppendUsage(conversationModel, usage.TurnUsage{InputTokens: parentFill, OutputTokens: 100}, usage.Pricing{InputPerMTok: 1, OutputPerMTok: 1})
	parentTr.AddPendingContextBytes(parentPending)
	beforeIn := parentTr.Totals().InputTokens
	beforeUsed := parentTr.ContextWindowUsed()

	bigPayload := strings.Repeat("K", bytesForTokens(40_000))
	childLLM := &syncSubagentCompactionLLM{name: soakModel1M, toolName: "dump_pods"}
	child, err := New(childLLM,
		WithName("worker"),
		WithTools([]tool.Tool{makeBigPayloadTool(t, "dump_pods", bigPayload)}),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}

	parent, err := New(
		&fnCallThenDoneLLM{target: "worker"},
		WithName("parent"),
		WithEventLog(h),
		WithSession("u", "parent-1298-sync"),
		WithUsageTracker(parentTr),
		WithCompactor(&DefaultCompactor{Threshold: 0.021}),
		WithSubagents([]*Agent{child}),
	)
	if err != nil {
		t.Fatalf("New parent: %v", err)
	}

	var parentOut strings.Builder
	for ev, runErr := range parent.Run(context.Background(), "delegate cluster inspection") {
		if runErr != nil {
			t.Fatalf("parent.Run: %v", runErr)
		}
		collectFinalText(&parentOut, ev)
	}

	childLLM.mu.Lock()
	mainCalls := childLLM.mainCalls
	summaryCalls := childLLM.summaryCalls
	mainReqs := append([]*adkmodel.LLMRequest(nil), childLLM.mainReqs...)
	summaryReqs := append([]*adkmodel.LLMRequest(nil), childLLM.summaryReqs...)
	childLLM.mu.Unlock()

	if mainCalls != 2 {
		t.Fatalf("child mainCalls = %d, want 2 (Pass 1 cut after tool, Pass 2 resumed after compaction)", mainCalls)
	}
	if summaryCalls != 1 {
		t.Fatalf("child summaryCalls = %d, want 1 (branch-tagged history must be compacted)", summaryCalls)
	}
	if !requestHasSubstring(summaryReqs[0], bigPayload[:512]) {
		t.Errorf("summarizer did not see child's branch-tagged tool result history")
	}
	if !requestHasSubstring(mainReqs[1], "[Conversation compacted.") {
		t.Errorf("Pass 2 request did not carry compaction summary")
	}
	if requestHasSubstring(mainReqs[1], bigPayload[:512]) {
		t.Errorf("Pass 2 request still carried raw pre-compaction payload")
	}

	// Verify durable eventlog rows on the child's derived session row:
	// both the context-reduction-degraded turn-cut row and the compaction
	// boundary must exist with Branch == "worker".
	var sawTurnCut, sawBoundary bool
	for entry, err := range h.Stream.Since(context.Background(), 0, eventlog.WithSessionTree(DefaultAppName, "u", "parent-1298-sync")) {
		if err != nil {
			t.Fatalf("Stream.Since: %v", err)
		}
		ev := entry.Event
		if ev == nil || ev.Branch != "worker" {
			continue
		}
		if op, detail, ok := wire.ContextReductionDegraded(ev); ok && op == wire.ContextReductionTurnCut {
			sawTurnCut = true
			if !strings.Contains(detail, "in-turn bound") {
				t.Errorf("child turn-cut detail %q missing in-turn bound", detail)
			}
		}
		if tag, _ := ev.CustomMetadata[CompactionMetadataKey].(string); tag == CompactionEventTag {
			sawBoundary = true
		}
	}
	if !sawTurnCut {
		t.Errorf("no durable context-reduction-degraded turn-cut row persisted on child branch %q", "worker")
	}
	if !sawBoundary {
		t.Errorf("no compaction boundary event persisted on child branch %q", "worker")
	}

	// #1203: parent's Last(), window size, and pending #975 estimate must
	// remain untouched, while parent Totals include child turns + summarizer
	// (10K + 50K summarizer + 1.5K = 61.5K input tokens added).
	last, ok := parentTr.Last()
	if !ok || last.Model != conversationModel || last.InputTokens != parentFill {
		t.Errorf("parent Last() = (%+v, %v), want {%s, %d in}", last, ok, conversationModel, parentFill)
	}
	if got := parentTr.PendingContextBytes(); got < parentPending {
		t.Errorf("parent PendingContextBytes() = %d, want >= %d", got, parentPending)
	}
	if got := parentTr.ContextWindowUsed(); got < beforeUsed {
		t.Errorf("parent ContextWindowUsed() = %d, want >= %d", got, beforeUsed)
	}
	if added := parentTr.Totals().InputTokens - beforeIn; added < 61_500 {
		t.Errorf("parent Totals().InputTokens delta = %d, want >= 61500 (must include subagent turns + summarizer)", added)
	}
}

// TestSyncSubagent_TaskMode_CompactsAndFinishesTask verifies compaction
// continuation on SubagentModeTask (workflowagent + finish_task).
func TestSyncSubagent_TaskMode_CompactsAndFinishesTask(t *testing.T) {
	t.Parallel()
	svc := session.InMemoryService()

	bigPayload := strings.Repeat("T", bytesForTokens(40_000))
	childLLM := &syncSubagentCompactionLLM{name: soakModel1M, toolName: "dump_pods", taskMode: true}
	child, err := New(childLLM,
		WithName("task_worker"),
		WithSubagentMode(SubagentModeTask),
		WithTools([]tool.Tool{makeBigPayloadTool(t, "dump_pods", bigPayload)}),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}

	st, err := NewSubagentTool(SubagentOptions{
		Inner:           child,
		ParentService:   svc,
		ParentAppName:   DefaultAppName,
		ParentUserID:    "u",
		ParentSessionID: "parent-1298-task",
		Compactor:       &DefaultCompactor{Threshold: 0.021},
	})
	if err != nil {
		t.Fatalf("NewSubagentTool: %v", err)
	}
	rn := st.(interface {
		Run(ctx adkagent.Context, args any) (map[string]any, error)
	})
	res, err := rn.Run(newTestToolCtx(context.Background(), "fc-task-1"), map[string]any{"request": "inspect pods"})
	if err != nil {
		t.Fatalf("task subagent Run: %v", err)
	}
	got, _ := res["result"].(string)
	if !strings.Contains(got, "task compacted and solved") {
		t.Errorf("task subagent result = %q, want task compacted and solved", got)
	}
	childLLM.mu.Lock()
	summaryCalls := childLLM.summaryCalls
	childLLM.mu.Unlock()
	if summaryCalls != 1 {
		t.Errorf("summaryCalls = %d, want 1", summaryCalls)
	}
}

// TestSyncSubagent_ConcurrentSharedInner_CompactionRaceFree proves two
// concurrent delegations sharing one *Agent Inner can both hit the
// in-turn context bound and compact simultaneously under -race without
// mutating Inner or leaking state across invocations (#741, #1298).
func TestSyncSubagent_ConcurrentSharedInner_CompactionRaceFree(t *testing.T) {
	t.Parallel()
	svc := session.InMemoryService()

	bigPayload := strings.Repeat("R", bytesForTokens(40_000))
	childLLM := &syncSubagentCompactionLLM{name: soakModel1M, toolName: "dump_pods"}
	child, err := New(childLLM,
		WithName("shared_worker"),
		WithTools([]tool.Tool{makeBigPayloadTool(t, "dump_pods", bigPayload)}),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}

	st, err := NewSubagentTool(SubagentOptions{
		Inner:           child,
		ParentService:   svc,
		ParentAppName:   DefaultAppName,
		ParentUserID:    "u",
		ParentSessionID: "parent-1298-concurrent",
		Compactor:       &DefaultCompactor{Threshold: 0.021},
	})
	if err != nil {
		t.Fatalf("NewSubagentTool: %v", err)
	}
	rn := st.(interface {
		Run(ctx adkagent.Context, args any) (map[string]any, error)
	})

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, runErr := rn.Run(newTestToolCtx(context.Background(), fmt.Sprintf("fc-par-%d", idx)), map[string]any{"request": "inspect"})
			if runErr != nil {
				errs <- runErr
				return
			}
			if s, _ := res["result"].(string); !strings.Contains(s, "subagent compacted and solved") {
				errs <- fmt.Errorf("invocation %d result = %q", idx, s)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	childLLM.mu.Lock()
	summaryCalls := childLLM.summaryCalls
	childLLM.mu.Unlock()
	if summaryCalls != 2 {
		t.Errorf("summaryCalls across 2 concurrent delegations = %d, want 2", summaryCalls)
	}
	if child.Compactor() != nil || child.Tracker() != nil {
		t.Errorf("shared Inner was mutated: Compactor=%v Tracker=%v", child.Compactor(), child.Tracker())
	}
}

// TestSyncSubagent_NoCompactor_StopsAtHardCeilingWithPartial verifies
// that a sync subagent without a compactor still respects the 0.95 hard
// ceiling and returns a partial result rather than looping.
func TestSyncSubagent_NoCompactor_StopsAtHardCeilingWithPartial(t *testing.T) {
	t.Parallel()
	window := usage.ContextWindowSizeFor(budgetModel)
	// Measured 10% + tool result 90% = 100% >= 95% hard ceiling.
	bigPayload := strings.Repeat("H", bytesForTokens(int(0.90*float64(window))))

	childLLM := &meteredLLM{
		name: budgetModel,
		script: [][]*adkmodel.LLMResponse{
			{{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{
						FunctionCall: &genai.FunctionCall{ID: "fc-1", Name: "dump_huge", Args: map[string]any{}},
					}},
				},
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount:     int32(0.10 * float64(window)),
					CandidatesTokenCount: 20,
				},
				FinishReason: genai.FinishReasonStop,
				TurnComplete: true,
			}},
			{usedText("should never run", 200_000, 10)},
		},
	}
	child, err := New(childLLM,
		WithName("uncompacted_worker"),
		WithTools([]tool.Tool{makeBigPayloadTool(t, "dump_huge", bigPayload)}),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}
	st, err := NewSubagentTool(SubagentOptions{
		Inner:           child,
		ParentService:   session.InMemoryService(),
		ParentAppName:   DefaultAppName,
		ParentUserID:    "u",
		ParentSessionID: "parent-1298-nocomp",
	})
	if err != nil {
		t.Fatalf("NewSubagentTool: %v", err)
	}
	rn := st.(interface {
		Run(ctx adkagent.Context, args any) (map[string]any, error)
	})
	res, err := rn.Run(newTestToolCtx(context.Background(), "fc-nocomp"), map[string]any{"request": "inspect"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	got, _ := res["result"].(string)
	if !strings.Contains(got, "in-turn context budget") {
		t.Errorf("result = %q, want partial naming in-turn context budget", got)
	}
	if strings.Contains(got, "should never run") {
		t.Errorf("second model call should have been prevented by hard ceiling cut")
	}
}

// alwaysBigToolLLM keeps calling the oversized tool on every pass even
// after compaction, exercising the sync compaction-pass safety cap and
// cancellation propagation during compaction.
type alwaysBigToolLLM struct {
	name         string
	toolName     string
	onSummarize  func(ctx context.Context) error
	mu           sync.Mutex
	summaryCalls int
	mainCalls    int
}

func (l *alwaysBigToolLLM) Name() string { return l.name }

func (l *alwaysBigToolLLM) GenerateContent(ctx context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	isSummarizer := req != nil && (req.Config == nil || len(req.Config.Tools) == 0)
	l.mu.Lock()
	if isSummarizer {
		l.summaryCalls++
		cb := l.onSummarize
		l.mu.Unlock()
		return func(yield func(*adkmodel.LLMResponse, error) bool) {
			if cb != nil {
				if err := cb(ctx); err != nil {
					yield(nil, err)
					return
				}
			}
			yield(&adkmodel.LLMResponse{
				Content: genai.NewContentFromText("# Current state\nCompacted.", genai.RoleModel),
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
						ID:   fmt.Sprintf("loop-%d", callNo),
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

// TestSyncSubagent_CompactionPassCapPreventsInfiniteLoop verifies that
// even with zero SubagentBudgets, a sync subagent that keeps blowing the
// in-turn ceiling every pass terminates at maxSyncSubagentCompactionPasses.
func TestSyncSubagent_CompactionPassCapPreventsInfiniteLoop(t *testing.T) {
	t.Parallel()
	bigPayload := strings.Repeat("L", bytesForTokens(40_000))
	llm := &alwaysBigToolLLM{name: soakModel1M, toolName: "dump_pods"}
	child, err := New(llm,
		WithName("looper"),
		WithTools([]tool.Tool{makeBigPayloadTool(t, "dump_pods", bigPayload)}),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}
	st, err := NewSubagentTool(SubagentOptions{
		Inner:           child,
		ParentService:   session.InMemoryService(),
		ParentAppName:   DefaultAppName,
		ParentUserID:    "u",
		ParentSessionID: "parent-1298-cap",
		Compactor:       &DefaultCompactor{Threshold: 0.021},
	})
	if err != nil {
		t.Fatalf("NewSubagentTool: %v", err)
	}
	rn := st.(interface {
		Run(ctx adkagent.Context, args any) (map[string]any, error)
	})
	res, err := rn.Run(newTestToolCtx(context.Background(), "fc-cap"), map[string]any{"request": "loop"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	got, _ := res["result"].(string)
	if !strings.Contains(got, "in-turn context budget") {
		t.Errorf("result = %q, want partial naming in-turn context budget", got)
	}
	llm.mu.Lock()
	summaryCalls := llm.summaryCalls
	llm.mu.Unlock()
	if summaryCalls != maxSyncSubagentCompactionPasses {
		t.Errorf("summaryCalls = %d, want cap %d", summaryCalls, maxSyncSubagentCompactionPasses)
	}
}

// TestSyncSubagent_CompactionBillsInnerTrackerWhenParentTrackerNil
// verifies compaction spend is not lost when ParentTracker is nil and
// Inner carries its own usage.Tracker.
func TestSyncSubagent_CompactionBillsInnerTrackerWhenParentTrackerNil(t *testing.T) {
	t.Parallel()
	innerTr := usage.NewTracker()
	bigPayload := strings.Repeat("I", bytesForTokens(40_000))
	childLLM := &syncSubagentCompactionLLM{name: soakModel1M, toolName: "dump_pods"}
	child, err := New(childLLM,
		WithName("inner_tracked"),
		WithUsageTracker(innerTr),
		WithTools([]tool.Tool{makeBigPayloadTool(t, "dump_pods", bigPayload)}),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}
	st, err := NewSubagentTool(SubagentOptions{
		Inner:           child,
		ParentService:   session.InMemoryService(),
		ParentAppName:   DefaultAppName,
		ParentUserID:    "u",
		ParentSessionID: "parent-1298-innertr",
		Compactor:       &DefaultCompactor{Threshold: 0.021},
	})
	if err != nil {
		t.Fatalf("NewSubagentTool: %v", err)
	}
	rn := st.(interface {
		Run(ctx adkagent.Context, args any) (map[string]any, error)
	})
	if _, err := rn.Run(newTestToolCtx(context.Background(), "fc-innertr"), map[string]any{"request": "inspect"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// 10K pass1 + 50K summarizer + 1.5K pass2 = 61.5K.
	if got := innerTr.Totals().InputTokens; got < 61_500 {
		t.Errorf("innerTr Totals().InputTokens = %d, want >= 61500 (including 50K summarizer)", got)
	}
}

// TestSyncSubagent_ParentCancelDuringCompactionPropagatesError proves
// parent cancellation while compactAfterCut is summarizing returns
// context.Canceled instead of swallowing it as a partial result.
func TestSyncSubagent_ParentCancelDuringCompactionPropagatesError(t *testing.T) {
	t.Parallel()
	parentCtx, parentCancel := context.WithCancel(context.Background())
	defer parentCancel()

	bigPayload := strings.Repeat("C", bytesForTokens(40_000))
	llm := &alwaysBigToolLLM{
		name:     soakModel1M,
		toolName: "dump_pods",
		onSummarize: func(ctx context.Context) error {
			parentCancel()
			<-ctx.Done()
			return ctx.Err()
		},
	}
	child, err := New(llm,
		WithName("cancel_worker"),
		WithTools([]tool.Tool{makeBigPayloadTool(t, "dump_pods", bigPayload)}),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}
	st, err := NewSubagentTool(SubagentOptions{
		Inner:           child,
		ParentService:   session.InMemoryService(),
		ParentAppName:   DefaultAppName,
		ParentUserID:    "u",
		ParentSessionID: "parent-1298-cancel",
		Compactor:       &DefaultCompactor{Threshold: 0.021},
	})
	if err != nil {
		t.Fatalf("NewSubagentTool: %v", err)
	}
	rn := st.(interface {
		Run(ctx adkagent.Context, args any) (map[string]any, error)
	})
	_, err = rn.Run(newTestToolCtx(parentCtx, "fc-cancel"), map[string]any{"request": "inspect"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run err = %v, want context.Canceled", err)
	}
}

type testToolCtx struct {
	adkagent.Context
	fcID string
}

func (c testToolCtx) FunctionCallID() string { return c.fcID }
func (c testToolCtx) Branch() string         { return "" }
func (testToolCtx) ToolConfirmation() *toolconfirmation.ToolConfirmation {
	return nil
}

func newTestToolCtx(ctx context.Context, fcID string) adkagent.Context {
	mock := adkagent.NewStrictContextMock(ctx)
	return testToolCtx{
		Context: &mock,
		fcID:    fcID,
	}
}
