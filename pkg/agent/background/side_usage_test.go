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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

type namedUsageProvider struct {
	providerName string
	in           int32
	out          int32
}

func (p *namedUsageProvider) Name() string { return p.providerName }

func (p *namedUsageProvider) Model(_ context.Context, modelID string) (adkmodel.LLM, error) {
	return &namedUsageLLM{modelID: modelID, in: p.in, out: p.out}, nil
}

type namedUsageLLM struct {
	modelID string
	in      int32
	out     int32
}

func (l *namedUsageLLM) Name() string { return l.modelID }

func (l *namedUsageLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		content := &genai.Content{
			Role:  genai.RoleModel,
			Parts: []*genai.Part{{Text: "subagent findings"}},
		}
		yield(&adkmodel.LLMResponse{
			Content:      content,
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     l.in,
				CandidatesTokenCount: l.out,
				TotalTokenCount:      l.in + l.out,
			},
		}, nil)
	}
}

func (*namedUsageLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// TestSpawn_BackgroundSubagentDoesNotClobberParentLastOrContextWindow pins
// #1203 (including the 2026-10-03 A1 soak shape where a 791K-token background
// subagent overwrote the parent's Last() and context gauge):
//
//   - Parent Totals(), TotalsByModel(), and SessionCostUSD() immediately
//     include the background subagent's turns.
//   - Parent Last(), ContextWindowSize(), pending #975 tool-result bytes,
//     ContextWindowUsedEstimated(), and compaction ShouldCompact/tier remain
//     anchored on the parent conversation.
//   - An attached operator receives a live totals-only usage-update frame
//     (LastTurn == nil) so cost ticks up without clobbering the parent's
//     per-turn footer or context gauge.
func TestSpawn_BackgroundSubagentDoesNotClobberParentLastOrContextWindow(t *testing.T) {
	t.Parallel()
	const (
		parentModel  = "claude-opus-5"
		parentFill   = 90_000
		pendingBytes = 40_000
	)
	cases := []struct {
		name        string
		subModel    string
		subIn       int32
		subOut      int32
		useTemplate bool
	}{
		{
			// 2026-10-03 A1 soak shape: massive background subagent prompt
			// that would exceed the parent's compaction threshold if it
			// became Tracker.Last().
			name:     "a1_soak_791k_prompt",
			subModel: "gemini-3.7-flash",
			subIn:    791_000,
			subOut:   2_000,
		},
		{
			// Smaller-window subagent model (200K window vs parent's 1M):
			// would shrink ContextWindowSize() and reclassify compaction tier
			// if it became Tracker.Last().
			name:        "smaller_window_template_model",
			subModel:    "claude-haiku-4-5",
			subIn:       150_000,
			subOut:      500,
			useTemplate: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			prov := &namedUsageProvider{providerName: "mock", in: tc.subIn, out: tc.subOut}
			mgr, err := NewManager(
				WithProvider(prov, tc.subModel),
				WithMaxConcurrent(2),
				WithAlertBuffer(4),
				WithDefaultBudgets(Budgets{MaxTurns: 1}),
			)
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			defer mgr.Close()

			if tc.useTemplate {
				if err := mgr.SetSubagentTemplates([]SubagentTemplate{{
					Name:         "worker",
					Instruction:  "inspect",
					ModelFactory: func(c context.Context) (adkmodel.LLM, error) { return prov.Model(c, tc.subModel) },
					ModelID:      tc.subModel,
				}}); err != nil {
					t.Fatalf("SetSubagentTemplates: %v", err)
				}
			}

			tr := usage.NewTracker()
			tr.AppendUsage(parentModel, usage.TurnUsage{InputTokens: parentFill, OutputTokens: 100}, usage.Pricing{InputPerMTok: 10, OutputPerMTok: 30})
			tr.AddPendingContextBytes(pendingBytes)
			beforeUsed := tr.ContextWindowUsed()
			beforeCost := tr.Totals().CostUSD

			compactor := agent.NewDefaultCompactor()
			parentLLM, _ := prov.Model(context.Background(), parentModel)
			parent, err := agent.New(
				parentLLM,
				agent.WithBackgroundManager(mgr),
				agent.WithUsageTracker(tr),
				agent.WithCompactor(compactor),
				agent.WithCostCeiling(agent.CostCeiling{MaxSessionUSD: 100}),
			)
			if err != nil {
				t.Fatalf("agent.New: %v", err)
			}

			var (
				mu           sync.Mutex
				usageUpdates []wire.UsageUpdate
			)
			parent.SetOperatorEventEmitter(func(eventType string, payload any) {
				if eventType != wire.EventUsageUpdate {
					return
				}
				if u, ok := payload.(wire.UsageUpdate); ok {
					mu.Lock()
					usageUpdates = append(usageUpdates, u)
					mu.Unlock()
				}
			})

			var h *Handle
			if tc.useTemplate {
				h, err = mgr.SpawnTemplate(context.Background(), "", "worker", RefOverrides{Goal: "run"}, "")
			} else {
				h, err = mgr.Spawn(context.Background(), "", Spec{
					Name: "cluster-2", SystemPrompt: "inspect", Goal: "run",
					ModelID: tc.subModel, Budgets: Budgets{MaxTurns: 1},
				})
			}
			if err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			select {
			case <-h.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("background subagent did not finish")
			}

			// Totals and cost ceilings must include the background turn.
			tot := tr.Totals()
			if tot.Turns < 2 || tot.InputTokens != parentFill+int(tc.subIn) {
				t.Errorf("Totals() = %+v, want >=2 turns and InputTokens=%d", tot, parentFill+int(tc.subIn))
			}
			if parent.SessionCostUSD() <= beforeCost {
				t.Errorf("SessionCostUSD() = %v, want > %v so cost ceilings see background spend", parent.SessionCostUSD(), beforeCost)
			}
			if by := tr.TotalsByModel()[tc.subModel]; by.InputTokens != int(tc.subIn) {
				t.Errorf("TotalsByModel()[%q] = %+v, want %d in", tc.subModel, by, tc.subIn)
			}

			// Parent Last(), window size, #975 estimate, and compaction decision
			// must remain anchored on the parent conversation.
			last, ok := tr.Last()
			if !ok || last.Model != parentModel || last.InputTokens != parentFill {
				t.Errorf("Last() = (%+v, %v), want parent {%s, %d in}", last, ok, parentModel, parentFill)
			}
			if got := tr.ContextWindowSize(); got != usage.ContextWindowSizeFor(parentModel) {
				t.Errorf("ContextWindowSize() = %d, want parent's %d", got, usage.ContextWindowSizeFor(parentModel))
			}
			if got := tr.PendingContextBytes(); got != pendingBytes {
				t.Errorf("PendingContextBytes() = %d, want %d (#975 estimate cleared)", got, pendingBytes)
			}
			if used, est := tr.ContextWindowUsedEstimated(); !est || used != beforeUsed {
				t.Errorf("ContextWindowUsedEstimated() = (%d, %v), want (%d, true)", used, est, beforeUsed)
			}
			if compactor.ShouldCompact(context.Background(), parent) {
				t.Errorf("ShouldCompact() = true after background turn on %s (%d in); parent is only at %d/%d",
					tc.subModel, tc.subIn, beforeUsed, tr.ContextWindowSize())
			}

			// Live totals-only usage-update frame must have arrived with LastTurn == nil.
			mu.Lock()
			defer mu.Unlock()
			if len(usageUpdates) == 0 {
				t.Fatal("expected at least one live usage-update frame from background subagent")
			}
			lastFrame := usageUpdates[len(usageUpdates)-1]
			if lastFrame.LastTurn != nil {
				t.Errorf("background usage-update frame LastTurn = %+v, want nil (totals-only)", lastFrame.LastTurn)
			}
			if lastFrame.TokensInTotal != parentFill+int(tc.subIn) || lastFrame.CostUSDTotal <= beforeCost {
				t.Errorf("background usage-update totals = %+v, want in=%d and cost > %v",
					lastFrame, parentFill+int(tc.subIn), beforeCost)
			}
		})
	}
}

type midTurnParentLLM struct {
	modelName    string
	onSecondCall func()
	mu           sync.Mutex
	calls        int
}

func (l *midTurnParentLLM) Name() string { return l.modelName }

func (l *midTurnParentLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.mu.Lock()
	l.calls++
	n := l.calls
	l.mu.Unlock()
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if n == 1 {
			yield(&adkmodel.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{
						FunctionCall: &genai.FunctionCall{Name: "big_read", Args: map[string]any{}},
					}},
				},
				TurnComplete: true,
			}, nil)
			return
		}
		if l.onSecondCall != nil {
			l.onSecondCall()
		}
		yield(&adkmodel.LLMResponse{
			Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{{Text: "parent finished"}},
			},
			TurnComplete: true,
		}, nil)
	}
}

func (*midTurnParentLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// TestSpawn_BackgroundSubagentMidTurnPreservesPendingEstimate exercises the
// exact mid-turn interleaving from #1203: the parent receives a large tool
// result (adding #975 pending bytes), a background subagent bills into the
// parent tracker BEFORE the parent's next model call, and the parent's
// pending #975 estimate and Last() must survive intact.
func TestSpawn_BackgroundSubagentMidTurnPreservesPendingEstimate(t *testing.T) {
	t.Parallel()
	const (
		parentModel = "claude-opus-5"
		parentFill  = 90_000
		payloadSize = 120_000
	)
	prov := &namedUsageProvider{providerName: "mock", in: 25_000, out: 300}
	mgr, err := NewManager(
		WithProvider(prov, "claude-haiku-4-5"),
		WithMaxConcurrent(2),
		WithAlertBuffer(4),
		WithDefaultBudgets(Budgets{MaxTurns: 1}),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	tr := usage.NewTracker()
	tr.AppendUsage(parentModel, usage.TurnUsage{InputTokens: parentFill, OutputTokens: 100}, usage.Pricing{InputPerMTok: 10, OutputPerMTok: 30})

	bigRead, err := functiontool.New(
		functiontool.Config{Name: "big_read", Description: "return large payload"},
		func(_ adkagent.Context, _ struct{}) (map[string]any, error) {
			return map[string]any{"body": strings.Repeat("a", payloadSize)}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	var (
		midTurnPending int
		midTurnUsed    int
		midTurnEst     bool
		midTurnLast    usage.Turn
		midTurnTotIn   int
	)
	parentLLM := &midTurnParentLLM{
		modelName: parentModel,
		onSecondCall: func() {
			// Tool result just landed in the parent's turn and added
			// #975 pending bytes. Now a background subagent bills into
			// the parent tracker mid-turn.
			h, spawnErr := mgr.Spawn(context.Background(), "", Spec{
				Name: "midturn-bg", SystemPrompt: "work", Goal: "work",
				ModelID: "claude-haiku-4-5", Budgets: Budgets{MaxTurns: 1},
			})
			if spawnErr != nil {
				t.Errorf("Spawn mid-turn: %v", spawnErr)
				return
			}
			select {
			case <-h.Done():
			case <-time.After(5 * time.Second):
				t.Error("mid-turn background subagent timed out")
				return
			}
			midTurnPending = tr.PendingContextBytes()
			midTurnUsed, midTurnEst = tr.ContextWindowUsedEstimated()
			midTurnLast, _ = tr.Last()
			midTurnTotIn = tr.Totals().InputTokens
		},
	}

	parent, err := agent.New(
		parentLLM,
		agent.WithBackgroundManager(mgr),
		agent.WithUsageTracker(tr),
		agent.WithTools([]tool.Tool{bigRead}),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	for _, runErr := range parent.Run(context.Background(), "run tool") {
		if runErr != nil {
			t.Fatalf("parent.Run: %v", runErr)
		}
	}

	if midTurnPending < payloadSize {
		t.Errorf("mid-turn PendingContextBytes = %d, want >= %d (background turn wiped #975 tool-result estimate)", midTurnPending, payloadSize)
	}
	wantMinUsed := parentFill + usage.EstimateTokensFromBytes(payloadSize)
	if !midTurnEst || midTurnUsed < wantMinUsed {
		t.Errorf("mid-turn ContextWindowUsedEstimated = (%d, %v), want (>= %d, true)", midTurnUsed, midTurnEst, wantMinUsed)
	}
	if midTurnLast.Model != parentModel || midTurnLast.InputTokens != parentFill {
		t.Errorf("mid-turn Last() = %+v, want {%s, %d in}", midTurnLast, parentModel, parentFill)
	}
	if midTurnTotIn != parentFill+25_000 {
		t.Errorf("mid-turn Totals().InputTokens = %d, want %d", midTurnTotIn, parentFill+25_000)
	}
}

type gatedUsageLLM struct {
	modelID    string
	in, out    int32
	onCall     func()
	afterYield func()
}

func (l *gatedUsageLLM) Name() string { return l.modelID }
func (l *gatedUsageLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if l.onCall != nil {
			l.onCall()
		}
		if !yield(&adkmodel.LLMResponse{
			Content: genai.NewContentFromText("bg done", genai.RoleModel),
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     l.in,
				CandidatesTokenCount: l.out,
			},
			TurnComplete: true,
		}, nil) {
			return
		}
		if l.afterYield != nil {
			l.afterYield()
		}
	}
}

func (*gatedUsageLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

type gatedUsageProvider struct {
	mu    sync.Mutex
	llms  []*gatedUsageLLM
	index int
}

func (p *gatedUsageProvider) Name() string { return "gated-provider" }
func (p *gatedUsageProvider) Model(_ context.Context, _ string) (adkmodel.LLM, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	idx := p.index
	if idx >= len(p.llms) {
		idx = len(p.llms) - 1
	}
	p.index++
	return p.llms[idx], nil
}

// TestSpawn_BackgroundSubagentDuringActiveParentTurnSettlesPreflightExplicitly
// proves that a background subagent spawned from a parent tool call (inheriting
// the parent's active turnPreflight via contextWithoutCancel in spawn.go)
// settles its parent preflight estimate atomically via AttachSideUsageSettler
// when autonomous.recordTurnUsage bills AppendSideUsage:
//   - An unrelated same-model side append landing while bg-1 is in flight does
//     not disturb settlement.
//   - Right after bg-1's recordTurnUsage commits (inside afterYield, before
//     roleSanitizingLLM's deferred release runs), bg-1's reservation is already
//     retired so bg-2 is admitted without double-counting bg-1's reservation.
func TestSpawn_BackgroundSubagentDuringActiveParentTurnSettlesPreflightExplicitly(t *testing.T) {
	t.Parallel()
	const bgModel = "gemini-2.5-flash"
	const parentModel = "claude-opus-5"
	bgPrice := usage.PriceFor(bgModel, nil)
	if bgPrice.Unpriced || bgPrice.InputPerMTok <= 0 {
		t.Fatalf("expected catalog price for %q, got %+v", bgModel, bgPrice)
	}

	// Goal sizes tuned to gemini-2.5-flash's catalog input rate:
	// bg-1 (~400KB -> ~$0.03-0.04 estimate) + bg-2 (~250KB -> ~$0.02-0.025 estimate).
	// Under MaxTurnUSD=0.055, bg-1's actual spend (~$0.003) + bg-2's estimate
	// (~$0.025) stays well below $0.055, whereas keeping bg-1's $0.035+
	// reservation alive during afterYield pushes projection past $0.055.
	bg1Goal := strings.Repeat("x", 400_000)
	bg2Goal := strings.Repeat("y", 250_000)
	tr := usage.NewTracker()

	var (
		mgr     *Manager
		toolCtx context.Context
		bg2Err  error
	)
	bg1LLM := &gatedUsageLLM{
		modelID: bgModel,
		in:      10_000,
		out:     100,
		onCall: func() {
			// Unrelated unscreened same-model side append while bg-1 is in flight.
			tr.AppendSideUsage(bgModel, usage.TurnUsage{InputTokens: 1_000, OutputTokens: 50}, bgPrice)
		},
		afterYield: func() {
			// Runs after autonomous.recordTurnUsage committed bg-1's turn,
			// before roleSanitizingLLM's defer release(true). Without
			// AttachSideUsageSettler, bg-1's ~$0.04 reservation is still held
			// and bg-2 trips the parent's $0.055 MaxTurnUSD ceiling.
			h2, err := mgr.Spawn(toolCtx, "", Spec{
				Name:         "active-turn-bg-2",
				SystemPrompt: "work",
				Goal:         bg2Goal,
				ModelID:      bgModel,
				Budgets:      Budgets{MaxTurns: 1},
			})
			if err != nil {
				bg2Err = err
				return
			}
			select {
			case <-h2.Done():
			case <-time.After(5 * time.Second):
				t.Error("bg-2 did not finish")
			}
		},
	}
	bg2LLM := &gatedUsageLLM{
		modelID: bgModel,
		in:      5_000,
		out:     50,
	}
	var err error
	mgr, err = NewManager(
		WithProvider(&gatedUsageProvider{llms: []*gatedUsageLLM{bg1LLM, bg2LLM}}, bgModel),
		WithMaxConcurrent(4),
		WithAlertBuffer(4),
		WithDefaultBudgets(Budgets{MaxTurns: 1}),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	var bg1Done atomic.Bool
	// Tool executes during parent's active turn, so tctx carries parent's
	// turnPreflight() check (and spawn.go propagates it via contextWithoutCancel).
	spawnAndWait, err := functiontool.New(
		functiontool.Config{Name: "spawn_bg_and_wait", Description: "spawn bg subagent under active parent turn"},
		func(tctx adkagent.Context, _ struct{}) (map[string]any, error) {
			toolCtx = tctx
			h, spawnErr := mgr.Spawn(tctx, "", Spec{
				Name:         "active-turn-bg-1",
				SystemPrompt: "work",
				Goal:         bg1Goal,
				ModelID:      bgModel,
				Budgets:      Budgets{MaxTurns: 1},
			})
			if spawnErr != nil {
				return nil, spawnErr
			}
			select {
			case <-h.Done():
				bg1Done.Store(true)
			case <-time.After(5 * time.Second):
				t.Error("bg-1 did not finish")
			}
			return map[string]any{"status": h.Status().String()}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	parentLLM := &toolCallingParentLLM{
		modelName: parentModel,
		toolName:  "spawn_bg_and_wait",
	}
	parent, err := agent.New(
		parentLLM,
		agent.WithBackgroundManager(mgr),
		agent.WithUsageTracker(tr),
		agent.WithTools([]tool.Tool{spawnAndWait}),
		agent.WithCostCeiling(agent.CostCeiling{MaxTurnUSD: 0.055}),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	for _, runErr := range parent.Run(context.Background(), "delegate") {
		if runErr != nil {
			t.Fatalf("parent.Run failed (bg reservation not retired atomically on recordTurnUsage): %v", runErr)
		}
	}
	if !bg1Done.Load() {
		t.Fatal("bg-1 did not finish before parent.Run returned")
	}
	if bg2Err != nil {
		t.Fatalf("bg-2 spawn failed: %v", bg2Err)
	}
	var sideCount int
	for _, turn := range tr.All() {
		if turn.Side && turn.Model == bgModel {
			sideCount++
		}
	}
	if sideCount != 3 {
		t.Errorf("side turns for %q = %d, want 3 (1 unrelated + bg-1 + bg-2)", bgModel, sideCount)
	}
}

type toolCallingParentLLM struct {
	modelName string
	toolName  string
	calls     int
}

func (l *toolCallingParentLLM) Name() string { return l.modelName }
func (l *toolCallingParentLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.calls++
	call := l.calls
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if call == 1 {
			yield(&adkmodel.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						genai.NewPartFromFunctionCall(l.toolName, map[string]any{}),
					},
				},
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 100, CandidatesTokenCount: 20},
				TurnComplete:  true,
			}, nil)
			return
		}
		yield(&adkmodel.LLMResponse{
			Content:       genai.NewContentFromText("all done", genai.RoleModel),
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 120, CandidatesTokenCount: 10},
			TurnComplete:  true,
		}, nil)
	}
}

func (*toolCallingParentLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }
