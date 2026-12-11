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
	"math"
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

	"github.com/go-steer/core-agent/v3/pkg/agent/internal/subsession"
	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

const soakModel1M = "gemini-2.5-pro"

type fixedCompactor struct {
	should bool
}

func (f fixedCompactor) ShouldCompact(context.Context, *Agent) bool { return f.should }
func (fixedCompactor) SummarizerInstruction(string) string          { return "summarize" }

func budgetAgentForModel(t *testing.T, sid, model string, usedTokens int, c Compactor) *Agent {
	t.Helper()
	h, cleanup := openTestEventLog(t)
	t.Cleanup(cleanup)
	createTestSession(t, h, "core-agent", "u", sid)

	tr := usage.NewTracker()
	tr.Append(model, usedTokens, 10, usage.Pricing{})
	a, err := New(&captureLLM{response: "unused"},
		WithEventLog(h),
		WithSession("u", sid),
		WithUsageTracker(tr),
		WithCompactor(c),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// budgetAgentInMemory builds a lightweight in-memory agent for tests
// that assert in-memory budget/compaction state without inspecting
// SQLite eventlog rows, avoiding unnecessary parallel SQLite contention.
func budgetAgentInMemory(t *testing.T, sid, model string, usedTokens int, c Compactor) *Agent {
	t.Helper()
	svc := session.InMemoryService()
	if _, err := svc.Create(context.Background(), &session.CreateRequest{
		AppName:   DefaultAppName,
		UserID:    "u",
		SessionID: sid,
	}); err != nil {
		t.Fatalf("Create session: %v", err)
	}
	tr := usage.NewTracker()
	tr.Append(model, usedTokens, 10, usage.Pricing{})
	a, err := New(&captureLLM{response: "unused"},
		WithSessionService(svc),
		WithSession("u", sid),
		WithUsageTracker(tr),
		WithCompactor(c),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

// TestInTurnBound_CutsAtMultiplierOfLowCompactionTrigger pins #1298's
// in-turn bound below the model window: with a 0.021 operator threshold
// on a 1M window (trigger ~22K), a turn that grows past 2x trigger (~44K)
// is cut immediately instead of ballooning to 95% of 1M.
func TestInTurnBound_CutsAtMultiplierOfLowCompactionTrigger(t *testing.T) {
	t.Parallel()
	window := usage.ContextWindowSizeFor(soakModel1M)
	if window < 1_000_000 {
		t.Fatalf("expected 1M+ window for %s, got %d", soakModel1M, window)
	}
	comp := &DefaultCompactor{Threshold: 0.021}
	trig := comp.TriggerFor(soakModel1M, window)
	wantCeiling := comp.InTurnCeilingFor(soakModel1M, window)
	if wantCeiling != int(DefaultInTurnContextBoundMultiplier*float64(trig.TriggerTokens)) {
		t.Fatalf("InTurnCeilingFor = %d, want %d (2x trigger %d)",
			wantCeiling, int(DefaultInTurnContextBoundMultiplier*float64(trig.TriggerTokens)), trig.TriggerTokens)
	}

	a := budgetAgentForModel(t, "s-1298-low-thr", soakModel1M, 10_000, comp)

	// Crossing trigger (~22K) while still under 2x (~44K) marks pending
	// without cutting the turn.
	a.observeContextGrowth(toolResultEvent("kubectl", bytesForTokens(20_000)))
	if !a.compactionPendingForTest() {
		t.Fatalf("compactionPending = false after crossing trigger %d", trig.TriggerTokens)
	}
	if a.ContextBudgetCut() {
		t.Fatalf("ContextBudgetCut = true at 30K, want false below ceiling %d", wantCeiling)
	}
	if n := countContextReductionDegradedRows(t, a); n != 0 {
		t.Fatalf("degraded rows = %d, want 0 below ceiling %d", n, wantCeiling)
	}

	// Next tool result pushes estimate past 2x trigger (~50K >= ~44K),
	// well under 5% of the 1M window — must cut now.
	a.observeContextGrowth(toolResultEvent("kubectl", bytesForTokens(20_000)))
	if !a.ContextBudgetCut() {
		t.Fatalf("ContextBudgetCut = false after crossing in-turn bound %d", wantCeiling)
	}
	op, detail := findContextReductionDegradedRow(t, a)
	if op != wire.ContextReductionTurnCut {
		t.Fatalf("degraded row operation = %q, want %q", op, wire.ContextReductionTurnCut)
	}
	for _, want := range []string{
		"compaction",
		"unmeasured",
		fmt.Sprintf("%d-token in-turn bound", wantCeiling),
		fmt.Sprintf("trigger %d", trig.TriggerTokens),
	} {
		if !strings.Contains(detail, want) {
			t.Errorf("cut detail %q missing %q", detail, want)
		}
	}
}

func TestInTurnBound_LongContextCliffDerivedCeiling(t *testing.T) {
	t.Parallel()
	window := usage.ContextWindowSizeFor(soakModel1M)
	comp := &DefaultCompactor{
		Threshold:               DefaultCompactionThreshold,
		LongContextThresholdFor: func(string) int { return 200_000 },
	}
	// Cliff 200K - 32K margin = 168K trigger -> 2x = 336K in-turn bound,
	// far below 95% of 1M (~996K).
	wantLimit := 2 * (200_000 - DefaultLongContextMarginTokens)
	if got := comp.InTurnCeilingFor(soakModel1M, window); got != wantLimit {
		t.Fatalf("InTurnCeilingFor = %d, want %d", got, wantLimit)
	}

	a := budgetAgentInMemory(t, "s-1298-cliff", soakModel1M, 200_000, comp)
	a.observeContextGrowth(toolResultEvent("kubectl", bytesForTokens(150_000)))
	if !a.ContextBudgetCut() {
		t.Fatalf("expected in-turn cut past cliff-derived ceiling %d (used 350K)", wantLimit)
	}
}

func TestInTurnBound_MultiplierOptionsAndCustomCompactorFallback(t *testing.T) {
	t.Parallel()
	window := usage.ContextWindowSizeFor(soakModel1M)

	// Custom multiplier 1.5x.
	c15 := &DefaultCompactor{Threshold: 0.02, InTurnBoundMultiplier: 1.5}
	trig := c15.TriggerFor(soakModel1M, window)
	if got, want := c15.InTurnCeilingFor(soakModel1M, window), int(1.5*float64(trig.TriggerTokens)); got != want {
		t.Errorf("1.5x ceiling = %d, want %d", got, want)
	}

	// Sub-1.0 multiplier clamps to 1.0x so cut ceiling never sits below trigger.
	cClamp := &DefaultCompactor{Threshold: 0.02, InTurnBoundMultiplier: 0.5}
	if got, want := cClamp.InTurnCeilingFor(soakModel1M, window), trig.TriggerTokens; got != want {
		t.Errorf("clamped ceiling = %d, want %d", got, want)
	}

	// NaN multiplier falls back to DefaultInTurnContextBoundMultiplier (2.0x)
	// rather than silently opting out to the 0.95 hard ceiling.
	cNaN := &DefaultCompactor{Threshold: 0.02, InTurnBoundMultiplier: math.NaN()}
	if got, want := cNaN.InTurnCeilingFor(soakModel1M, window), int(DefaultInTurnContextBoundMultiplier*float64(trig.TriggerTokens)); got != want {
		t.Errorf("NaN ceiling = %d, want default %d", got, want)
	}

	// Negative multiplier disables trigger-derived bound (0.95 hard ceiling only).
	cOff := &DefaultCompactor{Threshold: 0.02, InTurnBoundMultiplier: -1}
	hardLimit := int(ContextBudgetHardCeiling * float64(window))
	if got := cOff.InTurnCeilingFor(soakModel1M, window); got != hardLimit {
		t.Errorf("disabled ceiling = %d, want hardLimit %d", got, hardLimit)
	}
	aOff := budgetAgentInMemory(t, "s-1298-off", soakModel1M, 10_000, cOff)
	aOff.observeContextGrowth(toolResultEvent("kubectl", bytesForTokens(100_000)))
	if aOff.ContextBudgetCut() {
		t.Errorf("InTurnBoundMultiplier < 0 should not cut at 110K of 1M")
	}

	// Custom Compactor falls back to ContextBudgetHardCeiling.
	aCustom := budgetAgentInMemory(t, "s-1298-custom", soakModel1M, 10_000, fixedCompactor{should: true})
	aCustom.observeContextGrowth(toolResultEvent("kubectl", bytesForTokens(100_000)))
	if aCustom.ContextBudgetCut() {
		t.Errorf("custom Compactor should fall back to 0.95 hard ceiling, not cut at 110K of 1M")
	}
	if !aCustom.compactionPendingForTest() {
		t.Errorf("custom Compactor should still mark compactionPending via ShouldCompact")
	}
}

// TestInTurnBound_ZeroByteToolResultAfterMeasuredGrowthCutsBeforeNextCall
// verifies that when sequential small tool calls push measured
// Last().InputTokens itself past the in-turn bound and the next tool
// returns an empty payload (0 unmeasured bytes), observeContextGrowth
// still cuts before the next model call — while a final model text event
// does NOT cut.
func TestInTurnBound_ZeroByteToolResultAfterMeasuredGrowthCutsBeforeNextCall(t *testing.T) {
	t.Parallel()
	comp := &DefaultCompactor{Threshold: 0.021}
	a := budgetAgentInMemory(t, "s-1298-zero-byte", soakModel1M, 50_000, comp)

	// Final model text at 50K must NOT cut (turn is finishing cleanly).
	modelText := session.NewEvent(context.Background(), "model")
	modelText.Content = genai.NewContentFromText("done", genai.RoleModel)
	a.observeContextGrowth(modelText)
	if a.ContextBudgetCut() {
		t.Fatalf("model text event must not trigger an in-turn cut")
	}

	// Empty FunctionResponse ({} -> 0 pending bytes) means another model
	// call is about to run; must cut now.
	emptyToolEv := session.NewEvent(context.Background(), "tool")
	emptyToolEv.Content = &genai.Content{
		Role: genai.RoleUser,
		Parts: []*genai.Part{{
			FunctionResponse: &genai.FunctionResponse{
				Name:     "ping",
				Response: map[string]any{},
			},
		}},
	}
	a.observeContextGrowth(emptyToolEv)
	if !a.ContextBudgetCut() {
		t.Fatalf("expected cut on 0-byte FunctionResponse when measured input (50K) already exceeds in-turn bound")
	}
}

// TestInTurnBound_PendingBytesClearedByCompactionAndNoStaleCutOnModelText
// proves stale pending bytes from a cut turn cannot prematurely cut the
// next turn's streamed model deltas, and that writing a compaction
// boundary clears pendingContextBytes even on mechanical compaction.
func TestInTurnBound_PendingBytesClearedByCompactionAndNoStaleCutOnModelText(t *testing.T) {
	t.Parallel()
	comp := &DefaultCompactor{Threshold: 0.021}
	a := budgetAgentInMemory(t, "s-1298-stale-tail", soakModel1M, 10_000, comp)
	plantEvent(t, a, genai.RoleUser, "investigate cluster")

	a.observeContextGrowth(toolResultEvent("kubectl", bytesForTokens(40_000)))
	if !a.ContextBudgetCut() {
		t.Fatalf("expected turn 1 to cut")
	}
	if a.tracker.PendingContextBytes() == 0 {
		t.Fatalf("expected non-zero pendingContextBytes after cut")
	}

	// Clearing the per-turn latch and observing a streamed model text
	// chunk on the next turn must NOT immediately re-cut on stale bytes.
	a.clearContextBudgetCut()
	delta := session.NewEvent(context.Background(), "model")
	delta.Partial = true
	delta.Content = genai.NewContentFromText("starting...", genai.RoleModel)
	a.observeContextGrowth(delta)
	if a.ContextBudgetCut() {
		t.Fatalf("model text delta must not cut on stale pendingContextBytes")
	}

	// Mechanical compaction writes no model turn, yet must clear
	// pendingContextBytes and reset stale pre-boundary context fill while
	// preserving Last() and ContextWindowSize().
	if _, err := a.mechanicalCompact(context.Background()); err != nil {
		t.Fatalf("mechanicalCompact: %v", err)
	}
	if got := a.tracker.PendingContextBytes(); got != 0 {
		t.Errorf("PendingContextBytes after mechanicalCompact = %d, want 0", got)
	}
	if used, est := a.tracker.ContextWindowUsedEstimated(); used != 0 || est {
		t.Errorf("ContextWindowUsedEstimated after mechanicalCompact = (%d, %v), want (0, false)", used, est)
	}
	if comp.ShouldCompact(context.Background(), a) {
		t.Errorf("ShouldCompact = true immediately after mechanicalCompact; stale fill was not reset")
	}
	if size := a.tracker.ContextWindowSize(); size <= 0 {
		t.Errorf("ContextWindowSize after mechanicalCompact = %d, want > 0", size)
	}
}

// TestInTurnBound_CompactDoesNotClobberLastAndUrgentCutEscalatesImmediately
// verifies two post-cut invariants:
//  1. Compact() records summarizer spend via AppendSideUsage (never
//     overwriting Last() with pre-compaction prompt tokens) and resets
//     context fill to 0 until the next conversation turn commits.
//  2. If the summarizer fails transiently right after an in-turn cut,
//     runPendingCompaction escalates immediately to mechanical truncation
//     rather than re-entering the model with the uncompacted history.
func TestInTurnBound_CompactDoesNotClobberLastAndUrgentCutEscalatesImmediately(t *testing.T) {
	t.Parallel()
	svc := session.InMemoryService()
	if _, err := svc.Create(context.Background(), &session.CreateRequest{
		AppName: DefaultAppName, UserID: "u", SessionID: "s-1298-urgent",
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	tr := usage.NewTracker()
	tr.Append(soakModel1M, 10_000, 10, usage.Pricing{})
	a, err := New(&captureLLM{response: "# Current state\nSummary.", inputTokens: 60_000, outputTokens: 200},
		WithSessionService(svc),
		WithSession("u", "s-1298-urgent"),
		WithUsageTracker(tr),
		WithCompactor(&DefaultCompactor{Threshold: 0.021}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "investigate")

	if _, err := a.Compact(context.Background(), ""); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if last, ok := tr.Last(); !ok || last.InputTokens != 10_000 {
		t.Errorf("Last() after Compact = (%+v, %v), want original 10000 (not summarizer 60000)", last, ok)
	}
	if used := tr.ContextWindowUsed(); used != 0 {
		t.Errorf("ContextWindowUsed() after Compact = %d, want 0", used)
	}
	if tr.Totals().InputTokens != 70_000 {
		t.Errorf("Totals().InputTokens = %d, want 70000 (10K + 60K summarizer)", tr.Totals().InputTokens)
	}

	// Now arm an urgent cut on a failing summarizer: 1st transient error
	// must escalate immediately to mechanical truncation.
	if _, err := svc.Create(context.Background(), &session.CreateRequest{
		AppName: DefaultAppName, UserID: "u", SessionID: "s-1298-urgent-fail",
	}); err != nil {
		t.Fatalf("Create fail: %v", err)
	}
	failTr := usage.NewTracker()
	failTr.Append(soakModel1M, 10_000, 10, usage.Pricing{})
	failAgent, err := New(&errThenRecordLLM{err: errors.New("503 unavailable")},
		WithSessionService(svc),
		WithSession("u", "s-1298-urgent-fail"),
		WithUsageTracker(failTr),
		WithCompactor(&DefaultCompactor{Threshold: 0.021}),
	)
	if err != nil {
		t.Fatalf("New failAgent: %v", err)
	}
	plantEvent(t, failAgent, genai.RoleUser, "investigate failure")
	failAgent.observeContextGrowth(toolResultEvent("kubectl", bytesForTokens(40_000)))
	if !failAgent.ContextBudgetCut() {
		t.Fatalf("expected cut")
	}
	failAgent.runPendingCompaction(context.Background())
	if failAgent.CompactionsDone() != 1 {
		t.Fatalf("CompactionsDone after 1st transient failure post-cut = %d, want 1 (immediate mechanical fallback)", failAgent.CompactionsDone())
	}
}

// TestInTurnBound_ClearsCompactionCooldownOnCut verifies that an earlier
// transient compaction failure cooldown cannot cause the turn after an
// in-turn cut to skip compaction.
func TestInTurnBound_ClearsCompactionCooldownOnCut(t *testing.T) {
	t.Parallel()
	comp := &DefaultCompactor{Threshold: 0.021}
	a := budgetAgentInMemory(t, "s-1298-cooldown", soakModel1M, 10_000, comp)
	a.mu.Lock()
	a.compactionCooldown = 4
	a.mu.Unlock()

	a.observeContextGrowth(toolResultEvent("kubectl", bytesForTokens(40_000)))
	if !a.ContextBudgetCut() {
		t.Fatalf("expected in-turn cut")
	}
	a.mu.Lock()
	gotCooldown := a.compactionCooldown
	a.mu.Unlock()
	if gotCooldown != 0 {
		t.Errorf("compactionCooldown after cut = %d, want 0", gotCooldown)
	}
}

// multiToolBoundLLM calls a payload-returning tool on call 1, handles a
// tool-less summarizer call when compaction runs, and returns a final
// answer once the compacted summary is visible.
type multiToolBoundLLM struct {
	name     string
	toolName string

	mu            sync.Mutex
	mainCalls     int
	summaryCalls  int
	mainRequests  []*adkmodel.LLMRequest
	summaryPrompt []*adkmodel.LLMRequest
}

func (l *multiToolBoundLLM) Name() string { return l.name }

func (l *multiToolBoundLLM) GenerateContent(_ context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	isSummarizer := req != nil && (req.Config == nil || len(req.Config.Tools) == 0)
	l.mu.Lock()
	if isSummarizer {
		l.summaryCalls++
		l.summaryPrompt = append(l.summaryPrompt, req)
		l.mu.Unlock()
		return func(yield func(*adkmodel.LLMResponse, error) bool) {
			yield(&adkmodel.LLMResponse{
				Content: genai.NewContentFromText("# Current state\nCompacted big tool result.", genai.RoleModel),
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount:     50_000,
					CandidatesTokenCount: 200,
				},
				FinishReason: genai.FinishReasonStop,
				TurnComplete: true,
			}, nil)
		}
	}
	l.mainCalls++
	callNo := l.mainCalls
	l.mainRequests = append(l.mainRequests, req)
	l.mu.Unlock()

	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if callNo == 1 {
			yield(&adkmodel.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{
						FunctionCall: &genai.FunctionCall{
							ID:   "call-big-1",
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
			Content: genai.NewContentFromText("resolved after compaction", genai.RoleModel),
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     1_200,
				CandidatesTokenCount: 40,
			},
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
		}, nil)
	}
}

func (*multiToolBoundLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func requestHasSubstring(req *adkmodel.LLMRequest, needle string) bool {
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

// TestInTurnBound_EndToEndMultiToolTurnCutsBeforeBallooning drives real
// Agent.Run across two turns on a 1M-window model with a 0.021 compaction
// threshold: Turn 1 is cut right after the big tool result (never making
// a second model call in Turn 1), and Turn 2 compacts before calling the
// model cleanly.
func TestInTurnBound_EndToEndMultiToolTurnCutsBeforeBallooning(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-1298-e2e")

	type emptyArgs struct{}
	bigPayload := strings.Repeat("Z", bytesForTokens(40_000))
	bigTool, err := functiontool.New(
		functiontool.Config{Name: "dump_logs", Description: "Returns large cluster logs."},
		func(_ adkagent.Context, _ emptyArgs) (map[string]any, error) {
			return map[string]any{"output": bigPayload}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	llm := &multiToolBoundLLM{name: soakModel1M, toolName: "dump_logs"}
	tr := usage.NewTracker()
	a, err := New(llm,
		WithEventLog(h),
		WithSession("u", "s-1298-e2e"),
		WithUsageTracker(tr),
		WithCompactor(&DefaultCompactor{Threshold: 0.021}),
		WithTools([]tool.Tool{bigTool}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Turn 1: call 1 runs dump_logs (120KB -> ~40K tokens + 10K measured = 50K >= 44K).
	// In-turn bound cuts BEFORE call 2 can be built.
	var turn1Err error
	var tap usage.TurnTap
	for ev, rerr := range a.Run(context.Background(), "inspect logs") {
		if rerr != nil {
			turn1Err = rerr
			break
		}
		tap.Observe(ev)
		if u, ok := tap.Commit(ev); ok {
			tr.AppendUsage(soakModel1M, u, usage.Pricing{})
		}
	}
	if !a.ContextBudgetCut() {
		t.Fatalf("Turn 1 ContextBudgetCut = false, want true")
	}
	if turn1Err != nil && !errors.Is(turn1Err, context.Canceled) {
		t.Fatalf("Turn 1 err = %v, want nil or context.Canceled", turn1Err)
	}
	llm.mu.Lock()
	callsAfterTurn1 := llm.mainCalls
	llm.mu.Unlock()
	if callsAfterTurn1 != 1 {
		t.Fatalf("main model calls in Turn 1 = %d, want 1 (cut before second call with oversized payload)", callsAfterTurn1)
	}
	op, _ := findContextReductionDegradedRow(t, a)
	if op != wire.ContextReductionTurnCut {
		t.Fatalf("degraded op = %q, want %q", op, wire.ContextReductionTurnCut)
	}

	// Turn 2: pre-turn compaction runs, writes boundary, and the model
	// sees the compacted summary instead of the raw 120KB log dump.
	var turn2Text strings.Builder
	var tap2 usage.TurnTap
	for ev, rerr := range a.Run(context.Background(), "continue") {
		if rerr != nil {
			t.Fatalf("Turn 2 err = %v", rerr)
		}
		collectFinalText(&turn2Text, ev)
		tap2.Observe(ev)
		if u, ok := tap2.Commit(ev); ok {
			tr.AppendUsage(soakModel1M, u, usage.Pricing{})
		}
	}
	if !strings.Contains(turn2Text.String(), "resolved after compaction") {
		t.Errorf("Turn 2 text = %q, want resolved after compaction", turn2Text.String())
	}
	llm.mu.Lock()
	summaryCalls := llm.summaryCalls
	var summaryReq, turn2Req *adkmodel.LLMRequest
	if len(llm.summaryPrompt) >= 1 {
		summaryReq = llm.summaryPrompt[0]
	}
	if len(llm.mainRequests) >= 2 {
		turn2Req = llm.mainRequests[1]
	}
	llm.mu.Unlock()
	if summaryCalls != 1 {
		t.Fatalf("summaryCalls = %d, want 1", summaryCalls)
	}
	if !requestHasSubstring(summaryReq, bigPayload[:1024]) {
		t.Errorf("summarizer request did not receive pre-compaction payload prefix")
	}
	if !requestHasSubstring(turn2Req, "[Conversation compacted.") {
		t.Errorf("Turn 2 request did not carry compacted summary prefix")
	}
	if requestHasSubstring(turn2Req, bigPayload[:1024]) {
		t.Errorf("Turn 2 request still carried raw pre-compaction payload")
	}
}

// nonComparableSessionService is a value type carrying a slice field so
// interface equality (`svcA == svcB`) would panic at runtime without a
// comparability guard.
type nonComparableSessionService struct {
	session.Service
	tags []string
}

// embeddedSessionService is a statically-comparable struct whose
// reflect.Type.Comparable() is true even when its embedded session.Service
// holds a non-comparable dynamic value; reflect.Value.Comparable() is
// required to detect that before evaluating ==.
type embeddedSessionService struct {
	session.Service
}

// TestResolveServiceEventTarget_NonComparableServiceDoesNotPanic proves
// that out-of-band event draining and service identity checks never panic
// when a caller supplies a non-comparable session.Service implementation
// (either directly or nested inside a statically-comparable wrapper struct).
func TestResolveServiceEventTarget_NonComparableServiceDoesNotPanic(t *testing.T) {
	t.Parallel()
	base := session.InMemoryService()
	ctx := context.Background()
	if _, err := base.Create(ctx, &session.CreateRequest{
		AppName:   DefaultAppName,
		UserID:    "u-nc",
		SessionID: "s-nc",
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	ncSvc := nonComparableSessionService{Service: base, tags: []string{"custom"}}
	nestedNC := embeddedSessionService{Service: ncSvc}
	nestedComparable := embeddedSessionService{Service: base}
	handle := &eventlog.Handle{Service: ncSvc}
	wrapped := &subsession.BranchInjectingService{Inner: ncSvc, Branch: "sub"}

	a := &Agent{
		sessionService: ncSvc,
		eventLog:       handle,
		appName:        DefaultAppName,
		userID:         "u-nc",
		sessionID:      "s-nc",
	}
	// Direct match, nested interface-field struct, and BranchInjectingService
	// wrapper checks must not panic.
	if got := a.resolveServiceEventTarget(ncSvc); got == nil {
		t.Fatal("resolveServiceEventTarget(ncSvc) returned nil")
	}
	aWrapped := &Agent{
		sessionService: wrapped,
		eventLog:       handle,
		appName:        DefaultAppName,
		userID:         "u-nc",
		sessionID:      "s-nc",
	}
	if got := aWrapped.resolveServiceEventTarget(ncSvc); got == nil {
		t.Fatal("resolveServiceEventTarget(wrapped->ncSvc) returned nil")
	}
	if sameSessionService(ncSvc, ncSvc) {
		t.Errorf("sameSessionService(non-comparable, non-comparable) = true, want false")
	}
	if sameSessionService(nestedNC, nestedNC) {
		t.Errorf("sameSessionService(nested non-comparable, nested non-comparable) = true, want false")
	}
	if sameSessionService(nestedNC, nestedComparable) {
		t.Errorf("sameSessionService(nested non-comparable, nested comparable) = true, want false")
	}
	if !sameSessionService(nestedComparable, nestedComparable) {
		t.Errorf("sameSessionService(nested comparable, nested comparable) = false, want true")
	}
	if sessionServiceWraps(wrapped, ncSvc) {
		t.Errorf("sessionServiceWraps(wrapped, non-comparable) = true, want false")
	}
	aNested := &Agent{
		sessionService: nestedNC,
		eventLog:       &eventlog.Handle{Service: nestedNC},
		appName:        DefaultAppName,
		userID:         "u-nc",
		sessionID:      "s-nc",
	}
	if got := aNested.resolveServiceEventTarget(nestedNC); got == nil {
		t.Fatal("resolveServiceEventTarget(nestedNC) returned nil")
	}

	// End-to-end out-of-band drain + EnqueueOrAppendSessionEvent must not panic.
	a.cutTurnForContextBudgetAt(50_000, 1_000_000, 44_000, 22_000)
	a.drainOutOfBandEvents()
	turnCtx := withTurnAgent(ctx, a)
	ev := session.NewEvent(ctx, "inv-nc")
	ev.Author = "audit"
	ev.Content = genai.NewContentFromText("non-comparable audit row", genai.RoleUser)
	if err := EnqueueOrAppendSessionEvent(turnCtx, ncSvc, DefaultAppName, "u-nc", "s-nc", ev); err != nil {
		t.Fatalf("EnqueueOrAppendSessionEvent: %v", err)
	}
	a.drainOutOfBandEvents()

	resp, err := base.Get(ctx, &session.GetRequest{AppName: DefaultAppName, UserID: "u-nc", SessionID: "s-nc"})
	if err != nil || resp == nil || resp.Session == nil {
		t.Fatalf("Get: (%v, %v)", resp, err)
	}
	var sawCut, sawAudit bool
	for e := range resp.Session.Events().All() {
		if op, _, ok := wire.ContextReductionDegraded(e); ok && op == wire.ContextReductionTurnCut {
			sawCut = true
		}
		if e != nil && e.Author == "audit" {
			sawAudit = true
		}
	}
	if !sawCut || !sawAudit {
		t.Errorf("stored events: sawCut=%v sawAudit=%v, want both true", sawCut, sawAudit)
	}
}

// TestCostPreflight_PostCompactionPricesUncachedAndRefusesOverMaxTurnUSD
// pins #1298's post-compaction cost-preflight contract: after
// ResetContextWindowFill (compaction sliced history while Last() still
// points to pre-compaction Turn 1 with a large CachedInputTokens count),
// estimateRequestInput must treat cached=0 so MaxTurnUSD prices the
// post-compaction prompt at the uncached rate rather than the ~0.1x
// cache-read rate.
func TestCostPreflight_PostCompactionPricesUncachedAndRefusesOverMaxTurnUSD(t *testing.T) {
	t.Parallel()
	const modelID = "claude-opus-4-1"
	price := usage.Pricing{
		InputPerMTok:       15.0,
		CachedInputPerMTok: 1.5,
		OutputPerMTok:      75.0,
	}

	tr := usage.NewTracker()
	// Pre-compaction turn with 90K cached input tokens.
	tr.AppendUsage(modelID, usage.TurnUsage{
		InputTokens:       100_000,
		CachedInputTokens: 90_000,
		OutputTokens:      200,
	}, price)
	// Compaction writes a boundary: summarizer bills via AppendSideUsage
	// (leaving Last() on pre-compaction Turn 1) and calls ResetContextWindowFill.
	tr.AppendSideUsage(modelID, usage.TurnUsage{InputTokens: 95_000, OutputTokens: 300}, price)
	tr.ResetContextWindowFill()

	// Post-compaction prompt of ~10K tokens:
	//   uncached cost ~= 10_000 * $15/1M = $0.15 (> $0.05 MaxTurnUSD)
	//   stale cached cost ~= 10_000 * $1.5/1M = $0.015 (< $0.05 MaxTurnUSD)
	postCompactionReq := &adkmodel.LLMRequest{
		Model: modelID,
		Contents: []*genai.Content{
			genai.NewContentFromText(strings.Repeat("X", bytesForTokens(10_000)), genai.RoleUser),
		},
	}

	tokens, cached, ok := estimateRequestInput(postCompactionReq, modelID, tr, nil)
	if !ok {
		t.Fatal("estimateRequestInput = !ok, want ok")
	}
	if cached != 0 {
		t.Fatalf("estimateRequestInput after ResetContextWindowFill: cached = %d, want 0 (pre-compaction cache prefix invalidated)", cached)
	}
	if tokens < 10_000 {
		t.Fatalf("estimateRequestInput tokens = %d, want >= 10000", tokens)
	}
	cost, err := estimateInputCost(postCompactionReq, modelID, tr, nil, price)
	if err != nil {
		t.Fatalf("estimateInputCost: %v", err)
	}
	if cost < 0.14 {
		t.Fatalf("post-compaction estimated input cost = $%.4f, want >= $0.14 (uncached rate)", cost)
	}

	// Verify end-to-end preflight refusal against MaxTurnUSD = $0.05 using
	// a per-agent pricing catalog (parallel-safe, no global catalog state).
	cat, err := usage.NewCatalogFromConfig(&config.Config{
		Model: config.ModelConfig{
			Name: modelID,
			Pricing: config.PricingMap{
				modelID: {
					InputPerMTok:       15.0,
					CachedInputPerMTok: 1.5,
					OutputPerMTok:      75.0,
				},
			},
		},
	}, "", "")
	if err != nil {
		t.Fatalf("NewCatalogFromConfig: %v", err)
	}
	llm := &meteredLLM{
		name:   modelID,
		script: [][]*adkmodel.LLMResponse{{usedText("must not be sent", 10_000, 50)}},
	}
	a, err := New(llm,
		WithUsageTracker(tr),
		WithPricingCatalog(cat),
		WithCostCeiling(CostCeiling{MaxTurnUSD: 0.05}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var runErr error
	for _, rerr := range a.Run(context.Background(), strings.Repeat("P", bytesForTokens(10_000))) {
		if rerr != nil {
			runErr = rerr
			break
		}
	}
	if runErr == nil {
		t.Fatalf("Run succeeded past MaxTurnUSD=$0.05 after compaction, want preflight refusal")
	}
	llm.mu.Lock()
	calls := llm.calls
	llm.mu.Unlock()
	if calls != 0 {
		t.Errorf("LLM calls = %d, want 0 (preflight must refuse before calling provider)", calls)
	}
}

// TestInTurnBound_FixedOverheadAboveCeilingDoesNotCutLoopAfterCompaction
// verifies that when irreducible request overhead (system prompt + large
// MCP tool surface + compact summary) exceeds 2x trigger even immediately
// after compaction, the in-turn ceiling floors at min(hardLimit,
// baseline+trigger) so tool-using turns make forward progress instead of
// cutting on every FunctionResponse while still bounding growth well below
// the 0.95 hard ceiling.
func TestInTurnBound_FixedOverheadAboveCeilingDoesNotCutLoopAfterCompaction(t *testing.T) {
	t.Parallel()
	window := usage.ContextWindowSizeFor(soakModel1M)
	comp := &DefaultCompactor{Threshold: 0.021}
	trig := comp.TriggerFor(soakModel1M, window)
	nominalLimit := comp.InTurnCeilingFor(soakModel1M, window)
	const fixedOverhead = 45_000
	if fixedOverhead <= nominalLimit {
		t.Fatalf("test setup error: fixedOverhead=%d must exceed nominalLimit=%d", fixedOverhead, nominalLimit)
	}

	a := budgetAgentInMemory(t, "s-1298-overhead", soakModel1M, fixedOverhead, comp)
	plantEvent(t, a, genai.RoleUser, "investigate cluster")

	// Turn 1 cuts once because pre-compaction fill exceeds nominalLimit.
	emptyToolEv := session.NewEvent(context.Background(), "tool")
	emptyToolEv.Content = &genai.Content{
		Role: genai.RoleUser,
		Parts: []*genai.Part{{
			FunctionResponse: &genai.FunctionResponse{
				Name:     "ping",
				Response: map[string]any{},
			},
		}},
	}
	a.observeContextGrowth(emptyToolEv)
	if !a.ContextBudgetCut() {
		t.Fatalf("expected turn 1 cut before compaction baseline is known")
	}

	// Compaction runs between turns and resets fill.
	a.clearContextBudgetCut()
	if _, err := a.mechanicalCompact(context.Background()); err != nil {
		t.Fatalf("mechanicalCompact: %v", err)
	}

	// Turn 2's first model call still measures fixedOverhead (irreducible
	// system prompt + tool schemas).
	a.tracker.Append(soakModel1M, fixedOverhead, 50, usage.Pricing{})
	if got := a.tracker.ContextWindowBaseline(); got != fixedOverhead {
		t.Fatalf("ContextWindowBaseline = %d, want %d", got, fixedOverhead)
	}

	// Empty and moderate tool responses within one trigger above baseline
	// must NOT cut Turn 2.
	a.observeContextGrowth(emptyToolEv)
	if a.ContextBudgetCut() {
		t.Fatalf("Turn 2 cut immediately on empty tool result despite post-compaction baseline %d", fixedOverhead)
	}
	a.observeContextGrowth(toolResultEvent("kubectl", bytesForTokens(trig.TriggerTokens/2)))
	if a.ContextBudgetCut() {
		t.Fatalf("Turn 2 cut at %d tokens, want headroom up to baseline+trigger (%d)",
			fixedOverhead+trig.TriggerTokens/2, fixedOverhead+trig.TriggerTokens)
	}

	// Pushing growth past baseline + trigger (~67K, still far under 95% of 1M)
	// must cut cleanly.
	a.observeContextGrowth(toolResultEvent("kubectl", bytesForTokens(trig.TriggerTokens)))
	if !a.ContextBudgetCut() {
		t.Fatalf("expected Turn 2 cut once growth exceeded baseline+trigger (%d)", fixedOverhead+trig.TriggerTokens)
	}
}

// TestObserveContextGrowth_SkipsCutOnRequestedToolConfirmations proves that
// a FunctionResponse carrying Actions.RequestedToolConfirmations records its
// pending bytes without arming compactionPending or cutting the turn before
// ADK persists and yields the companion adk_request_confirmation park event,
// and that a FunctionResponse RunContent resume defers pending compaction so
// it cannot slice away the parked confirmation call (#1298).
func TestObserveContextGrowth_SkipsCutOnRequestedToolConfirmations(t *testing.T) {
	t.Parallel()
	comp := &DefaultCompactor{Threshold: 0.021}
	a := budgetAgentInMemory(t, "s-1298-park", soakModel1M, 10_000, comp)
	plantEvent(t, a, genai.RoleUser, "run write tool")

	parkedEv := toolResultEvent("kubectl", bytesForTokens(40_000))
	parkedEv.Actions.RequestedToolConfirmations = map[string]toolconfirmation.ToolConfirmation{
		"call-write-1": {Hint: "approve write"},
	}

	a.observeContextGrowth(parkedEv)
	if a.ContextBudgetCut() {
		t.Fatalf("ContextBudgetCut = true on FunctionResponse with RequestedToolConfirmations, want false")
	}
	if a.compactionPendingForTest() {
		t.Errorf("compactionPending = true on FunctionResponse with RequestedToolConfirmations, want false")
	}
	if got := a.tracker.PendingContextBytes(); got <= 0 {
		t.Errorf("PendingContextBytes = %d, want > 0", got)
	}

	// Even if compactionPending was armed at turn end (e.g. post-turn hook),
	// a FunctionResponse RunContent resume (such as adk_request_confirmation)
	// must defer pending-compaction instead of writing a boundary over the
	// parked confirmation call.
	a.ArmCompactionAfterCut()
	tpResume := &turnPrep{ctx: context.Background(), hasContent: true, hasFunctionResponse: true}
	if err := a.runPreTurn(tpResume, preTurnSteps); err != nil {
		t.Fatalf("runPreTurn(hasFunctionResponse=true): %v", err)
	}
	if !a.compactionPendingForTest() {
		t.Fatalf("compactionPending was drained during FunctionResponse RunContent resume; must defer to preserve parked confirmation")
	}
	if got := a.CompactionsDone(); got != 0 {
		t.Fatalf("CompactionsDone = %d during FunctionResponse RunContent resume, want 0", got)
	}

	// A subsequent normal FunctionResponse (without RequestedToolConfirmations)
	// still cuts as usual.
	a.observeContextGrowth(toolResultEvent("kubectl", bytesForTokens(1_000)))
	if !a.ContextBudgetCut() {
		t.Fatalf("ContextBudgetCut = false on normal FunctionResponse after park check, want true")
	}
}
