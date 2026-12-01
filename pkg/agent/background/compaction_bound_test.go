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
	"fmt"
	"iter"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// bgCompactionLLM drives a background subagent that invokes a large-output
// tool on turn 1, summarizes its branch-tagged history when compaction
// runs before turn 2, and calls return_result once the compacted summary
// is present in its context.
type bgCompactionLLM struct {
	name     string
	toolName string

	mu           sync.Mutex
	mainCalls    int
	summaryCalls int
	returned     bool
	mainReqs     []*adkmodel.LLMRequest
	summaryReqs  []*adkmodel.LLMRequest
}

func (l *bgCompactionLLM) Name() string { return l.name }

func (l *bgCompactionLLM) GenerateContent(_ context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	isSummarizer := req != nil && (req.Config == nil || len(req.Config.Tools) == 0)
	l.mu.Lock()
	if isSummarizer {
		l.summaryCalls++
		l.summaryReqs = append(l.summaryReqs, req)
		l.mu.Unlock()
		return func(yield func(*adkmodel.LLMResponse, error) bool) {
			yield(&adkmodel.LLMResponse{
				Content: genai.NewContentFromText("# Current state\nCompacted background subagent history.", genai.RoleModel),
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
	hasSummary := bgReqHasSubstring(req, "[Conversation compacted.")
	hasRawToolResp := bgReqHasFunctionResponse(req, l.toolName)
	alreadyReturned := l.returned
	if hasSummary && !alreadyReturned {
		l.returned = true
	}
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
							ID:   fmt.Sprintf("bg-big-%d", callNo),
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
		if alreadyReturned {
			yield(&adkmodel.LLMResponse{
				Content: genai.NewContentFromText("done", genai.RoleModel),
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount:     1_600,
					CandidatesTokenCount: 10,
				},
				FinishReason: genai.FinishReasonStop,
				TurnComplete: true,
			}, nil)
			return
		}
		yield(&adkmodel.LLMResponse{
			Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{
					FunctionCall: &genai.FunctionCall{
						ID:   "bg-return-1",
						Name: "return_result",
						Args: map[string]any{"result": "cluster findings after compaction"},
					},
				}},
			},
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     1_500,
				CandidatesTokenCount: 60,
			},
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
		}, nil)
	}
}

func bgReqHasFunctionResponse(req *adkmodel.LLMRequest, toolName string) bool {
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

func bgReqHasSubstring(req *adkmodel.LLMRequest, needle string) bool {
	if req == nil {
		return false
	}
	for _, c := range req.Contents {
		if c == nil {
			continue
		}
		for _, p := range c.Parts {
			if p == nil {
				continue
			}
			if strings.Contains(p.Text, needle) {
				return true
			}
			if p.FunctionResponse != nil {
				for _, v := range p.FunctionResponse.Response {
					if s, ok := v.(string); ok && strings.Contains(s, needle) {
						return true
					}
				}
			}
		}
	}
	return false
}

// TestBackgroundSubagent_InheritsCompactionBoundsInTurnAndPreservesParentLast
// reproduces the #1298 soak defect on a background subagent:
//   - Parent configures a low compaction threshold (0.021 on 1M window ->
//     trigger ~22K, in-turn bound ~44K) and a SQLite eventlog.
//   - Background subagent inherits compaction, tracks its own context
//     fill on its own usage.Tracker, cuts Turn 1 before a 50K+ follow-up
//     call can be built, compacts its bg.<name>-branched history before
//     Turn 2, and completes cleanly via return_result.
//   - Durable context-reduction-degraded (turn-cut) and compaction
//     boundary rows land in the child session with Branch == "bg.cluster".
//   - Parent's Last(), ContextWindowSize(), and pending #975 estimate
//     remain completely intact (#1203), while parent Totals capture both
//     subagent turns and compaction summarizer spend.
func TestBackgroundSubagent_InheritsCompactionBoundsInTurnAndPreservesParentLast(t *testing.T) {
	t.Parallel()
	const (
		parentModel = "claude-opus-5"
		parentFill  = 90_000
		parentPend  = 30_000
		subModel    = "gemini-2.5-pro"
	)

	ctx := context.Background()
	dsn := filepath.Join(t.TempDir(), "eventlog-1298.db")
	el, err := eventlog.Open(ctx, sqlite.Open(dsn))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	defer func() { _ = el.Close() }()

	type emptyArgs struct{}
	bigPayload := strings.Repeat("G", 40_000*usage.BytesPerTokenEstimate)
	dumpTool, err := functiontool.New(
		functiontool.Config{Name: "cluster_dump", Description: "Returns large cluster telemetry."},
		func(_ adkagent.Context, _ emptyArgs) (map[string]any, error) {
			return map[string]any{"output": bigPayload}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	childLLM := &bgCompactionLLM{name: subModel, toolName: "cluster_dump"}
	prov := &recordingProvider{llm: childLLM}
	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo})
	mgr, err := NewManager(
		WithProvider(prov, subModel),
		WithGate(gate),
		WithCatalog([]tool.Tool{dumpTool}),
		WithAllowAdhoc(true),
		WithDefaultBudgets(Budgets{MaxTurns: 5, MaxWallclock: 30 * time.Second}),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	parentTr := usage.NewTracker()
	parentTr.AppendUsage(parentModel, usage.TurnUsage{InputTokens: parentFill, OutputTokens: 100}, usage.Pricing{InputPerMTok: 1, OutputPerMTok: 1})
	parentTr.AddPendingContextBytes(parentPend)
	beforeIn := parentTr.Totals().InputTokens
	beforeUsed := parentTr.ContextWindowUsed()

	parent, err := agent.New(&scriptedBGLLM{},
		agent.WithName("coordinator"),
		agent.WithEventLog(el),
		agent.WithSession("u-1298", "parent-1298-bg"),
		agent.WithUsageTracker(parentTr),
		agent.WithCompactor(&agent.DefaultCompactor{Threshold: 0.021}),
		agent.WithGate(gate),
		agent.WithBackgroundManager(mgr),
	)
	if err != nil {
		t.Fatalf("agent.New(parent): %v", err)
	}
	_ = parent

	h, err := mgr.Spawn(ctx, "", Spec{
		Name:         "cluster",
		SystemPrompt: "Inspect the cluster.",
		Goal:         "inspect cluster health",
		Tools:        []string{"cluster_dump"},
		Mode:         ModeBounded,
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	select {
	case <-h.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("background subagent timed out")
	}
	if h.Status() != StatusCompleted {
		t.Fatalf("Status = %s (err=%v, res=%+v), want completed", h.Status(), h.Err(), h.Result())
	}
	if res := h.Result(); res == nil || !strings.Contains(res.DoneDetail, "cluster findings after compaction") {
		t.Fatalf("Result = %+v, want cluster findings after compaction", res)
	} else if res.InputTokens != 63_100 {
		t.Errorf("Result.InputTokens = %d, want 63100 (10K + 50K summarizer + 1.5K + 1.6K)", res.InputTokens)
	}

	childLLM.mu.Lock()
	mainCalls := childLLM.mainCalls
	summaryCalls := childLLM.summaryCalls
	mainReqs := append([]*adkmodel.LLMRequest(nil), childLLM.mainReqs...)
	summaryReqs := append([]*adkmodel.LLMRequest(nil), childLLM.summaryReqs...)
	childLLM.mu.Unlock()

	if mainCalls != 3 {
		t.Fatalf("child mainCalls = %d, want 3 (turn 1 cut before oversized call 2; turn 2 compacted, called return_result, then finished)", mainCalls)
	}
	if summaryCalls != 1 {
		t.Fatalf("child summaryCalls = %d, want 1", summaryCalls)
	}
	if !bgReqHasSubstring(summaryReqs[0], bigPayload[:512]) {
		t.Errorf("background summarizer did not see bg.cluster-branched history")
	}
	if !bgReqHasSubstring(mainReqs[1], "[Conversation compacted.") {
		t.Errorf("turn 2 request did not carry compacted summary prefix")
	}
	if bgReqHasSubstring(mainReqs[1], bigPayload[:512]) {
		t.Errorf("turn 2 request still carried raw pre-compaction payload")
	}

	// Verify durable rows in the child session carry Branch == "bg.cluster".
	var sawTurnCut, sawBoundary bool
	for entry, serr := range el.Stream.Since(ctx, 0, eventlog.WithSessionTree(agent.DefaultAppName, "u-1298", "parent-1298-bg")) {
		if serr != nil {
			t.Fatalf("Stream.Since: %v", serr)
		}
		ev := entry.Event
		if ev == nil || ev.Branch != "bg.cluster" {
			continue
		}
		if op, detail, ok := wire.ContextReductionDegraded(ev); ok && op == wire.ContextReductionTurnCut {
			sawTurnCut = true
			if !strings.Contains(detail, "in-turn bound") {
				t.Errorf("turn-cut detail %q missing in-turn bound", detail)
			}
		}
		if tag, _ := ev.CustomMetadata[agent.CompactionMetadataKey].(string); tag == agent.CompactionEventTag {
			sawBoundary = true
		}
	}
	if !sawTurnCut {
		t.Errorf("no durable context-reduction-degraded turn-cut row found on branch bg.cluster")
	}
	if !sawBoundary {
		t.Errorf("no durable compaction boundary event found on branch bg.cluster")
	}

	// #1203: parent Last(), ContextWindowSize(), and pending #975 estimate
	// remain untouched, while parent Totals include child turns + summarizer
	// spend (10K + 50K + 1.5K + 1.6K = 63.1K input tokens).
	last, ok := parentTr.Last()
	if !ok || last.Model != parentModel || last.InputTokens != parentFill {
		t.Errorf("parent Last() = (%+v, %v), want {%s, %d in}", last, ok, parentModel, parentFill)
	}
	if used, est := parentTr.ContextWindowUsedEstimated(); !est || used != beforeUsed {
		t.Errorf("parent ContextWindowUsedEstimated() = (%d, %v), want (%d, true)", used, est, beforeUsed)
	}
	if added := parentTr.Totals().InputTokens - beforeIn; added != 63_100 {
		t.Errorf("parent Totals().InputTokens delta = %d, want 63100 (10K + 50K summarizer + 1.5K + 1.6K)", added)
	}
}

func TestBackgroundManager_WithCompactorOverridesParentCompactor(t *testing.T) {
	t.Parallel()
	const subModel = "gemini-2.5-pro"
	type emptyArgs struct{}
	bigPayload := strings.Repeat("M", 40_000*usage.BytesPerTokenEstimate)
	dumpTool, err := functiontool.New(
		functiontool.Config{Name: "cluster_dump", Description: "Returns large cluster telemetry."},
		func(_ adkagent.Context, _ emptyArgs) (map[string]any, error) {
			return map[string]any{"output": bigPayload}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	childLLM := &bgCompactionLLM{name: subModel, toolName: "cluster_dump"}
	prov := &recordingProvider{llm: childLLM}
	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo})
	mgr, err := NewManager(
		WithProvider(prov, subModel),
		WithGate(gate),
		WithCatalog([]tool.Tool{dumpTool}),
		WithAllowAdhoc(true),
		WithCompactor(&agent.DefaultCompactor{Threshold: 0.021}),
		WithDefaultBudgets(Budgets{MaxTurns: 5, MaxWallclock: 30 * time.Second}),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = mgr.Close() }()

	// Parent intentionally has NO compactor — manager's WithCompactor must apply.
	if _, err := agent.New(&scriptedBGLLM{},
		agent.WithName("coordinator"),
		agent.WithGate(gate),
		agent.WithBackgroundManager(mgr),
	); err != nil {
		t.Fatalf("agent.New(parent): %v", err)
	}

	h, err := mgr.Spawn(context.Background(), "", Spec{
		Name:         "override",
		SystemPrompt: "Inspect.",
		Goal:         "inspect",
		Tools:        []string{"cluster_dump"},
		Mode:         ModeBounded,
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	select {
	case <-h.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("background subagent timed out")
	}
	if h.Status() != StatusCompleted {
		t.Fatalf("Status = %s (err=%v), want completed", h.Status(), h.Err())
	}
	childLLM.mu.Lock()
	summaryCalls := childLLM.summaryCalls
	childLLM.mu.Unlock()
	if summaryCalls != 1 {
		t.Errorf("summaryCalls = %d, want 1 via manager WithCompactor", summaryCalls)
	}
}
