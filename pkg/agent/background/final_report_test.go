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
	"math"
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
	"github.com/go-steer/core-agent/v3/pkg/agent/autonomous"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

type finalReportBGLLM struct {
	name  string
	mu    sync.Mutex
	idx   int
	steps []func(context.Context, *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error)
}

func (l *finalReportBGLLM) Name() string {
	if l.name != "" {
		return l.name
	}
	return "final-report-bg"
}

func (l *finalReportBGLLM) GenerateContent(ctx context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(nil, err)
			return
		}
		l.mu.Lock()
		i := l.idx
		l.idx++
		l.mu.Unlock()
		if i >= len(l.steps) {
			yield(&adkmodel.LLMResponse{
				Content:      genai.NewContentFromText("fallback", genai.RoleModel),
				TurnComplete: true,
			}, nil)
			return
		}
		resp, err := l.steps[i](ctx, req)
		yield(resp, err)
	}
}

func (*finalReportBGLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

type finalReportBGProvider struct {
	llm adkmodel.LLM
}

func (p finalReportBGProvider) Name() string { return "final-report-bg" }

func (p finalReportBGProvider) Model(_ context.Context, _ string) (adkmodel.LLM, error) {
	return p.llm, nil
}

func bgFuncCallResp(name string, args map[string]any, inTok int32) *adkmodel.LLMResponse {
	return &adkmodel.LLMResponse{
		Content: &genai.Content{
			Role:  genai.RoleModel,
			Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: name, Args: args}}},
		},
		TurnComplete: true,
		FinishReason: genai.FinishReasonStop,
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount: inTok,
			TotalTokenCount:  inTok,
		},
	}
}

func bgReqContains(req *adkmodel.LLMRequest, needle string) bool {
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

func waitHandleDone(t *testing.T, h *Handle) {
	t.Helper()
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for subagent %q", h.Name)
	}
}

func tokensForUSD(t *testing.T, modelID string, targetUSD float64) int32 {
	t.Helper()
	p := usage.PriceFor(modelID, nil)
	if p.InputPerMTok <= 0 {
		t.Fatalf("model %q has no positive input price: %+v", modelID, p)
	}
	return int32(math.Ceil((targetUSD / p.InputPerMTok) * 1_000_000))
}

func TestBackgroundFinalReport_MidTurnMaxCostAndAlert(t *testing.T) {
	t.Parallel()
	const modelID = "gemini-2.5-flash"
	underTokens := tokensForUSD(t, modelID, 0.005) // $0.005 < $0.01
	overTokens := tokensForUSD(t, modelID, 0.007)  // cumulative $0.012 >= $0.01

	var probeRuns atomic.Int32
	type empty struct{}
	probeTool, err := functiontool.New(functiontool.Config{Name: "probe", Description: "probes state"}, func(_ adkagent.Context, _ empty) (empty, error) {
		probeRuns.Add(1)
		return empty{}, nil
	})
	if err != nil {
		t.Fatalf("probe tool: %v", err)
	}
	llm := &finalReportBGLLM{
		name: modelID,
		steps: []func(context.Context, *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error){
			func(_ context.Context, _ *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
				return bgFuncCallResp("probe", map[string]any{}, underTokens), nil
			},
			func(_ context.Context, _ *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
				return bgFuncCallResp("probe", map[string]any{}, overTokens), nil
			},
			func(_ context.Context, req *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
				if _, hasProbe := req.Tools["probe"]; hasProbe {
					t.Error("FinalReport kept exploratory tool probe")
				}
				return bgFuncCallResp(autonomous.DefaultReturnToolName, map[string]any{"result": "async cost synthesis"}, 100), nil
			},
		},
	}
	mgr, err := NewManager(
		WithProvider(finalReportBGProvider{llm: llm}, modelID),
		WithCatalog([]tool.Tool{probeTool}),
		WithFinalReport(true),
		WithAlertBuffer(8),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	_ = newTestParent(t, mgr)

	h, err := mgr.Spawn(context.Background(), "", Spec{
		Name:         "cost-fr",
		SystemPrompt: "investigate",
		Goal:         "inspect pods",
		Tools:        []string{"probe"},
		Budgets:      Budgets{MaxCost: 0.01},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	waitHandleDone(t, h)

	if h.Status() != StatusDeferred {
		t.Errorf("Status = %v, want StatusDeferred", h.Status())
	}
	if got := h.LastReport(); got != "async cost synthesis" {
		t.Errorf("LastReport() = %q, want %q", got, "async cost synthesis")
	}
	comp := completionResult(h)
	if comp.StopReason != StopBudget {
		t.Errorf("completionResult.StopReason = %q, want %q", comp.StopReason, StopBudget)
	}
	if comp.Output != "async cost synthesis" {
		t.Errorf("completionResult.Output = %q, want %q", comp.Output, "async cost synthesis")
	}
	select {
	case alert := <-mgr.Alerts():
		if alert.stopClass != StopBudget {
			t.Errorf("Alert.stopClass = %q, want %q", alert.stopClass, StopBudget)
		}
		if !strings.Contains(alert.Text, "async cost synthesis") {
			t.Errorf("Alert.Text = %q, want synthesized findings", alert.Text)
		}
	case <-time.After(time.Second):
		t.Fatal("expected terminal alert")
	}
	if probeRuns.Load() != 1 {
		t.Errorf("probe ran %d times, want 1", probeRuns.Load())
	}
}

func TestBackgroundFinalReport_MaxTurnsAndWallclock(t *testing.T) {
	t.Parallel()

	t.Run("max_turns on standing worker", func(t *testing.T) {
		t.Parallel()
		llm := &finalReportBGLLM{
			steps: []func(context.Context, *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error){
				func(_ context.Context, _ *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
					return &adkmodel.LLMResponse{Content: genai.NewContentFromText("turn 1", genai.RoleModel), TurnComplete: true}, nil
				},
				func(_ context.Context, _ *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
					return bgFuncCallResp(autonomous.DefaultReturnToolName, map[string]any{"result": "max-turns synthesis"}, 10), nil
				},
			},
		}
		mgr, err := NewManager(
			WithProvider(finalReportBGProvider{llm: llm}, "m"),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		t.Cleanup(func() { _ = mgr.Close() })
		_ = newTestParent(t, mgr)

		h, err := mgr.Spawn(context.Background(), "", Spec{
			Name:         "turns-fr",
			SystemPrompt: "watch",
			Goal:         "watch cluster",
			Mode:         ModeStanding,
			Budgets:      Budgets{MaxTurns: 1},
		})
		if err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		waitHandleDone(t, h)
		comp := completionResult(h)
		if comp.StopReason != StopMaxSteps {
			t.Errorf("StopReason = %q, want %q", comp.StopReason, StopMaxSteps)
		}
		if comp.Output != "max-turns synthesis" {
			t.Errorf("Output = %q, want %q", comp.Output, "max-turns synthesis")
		}
	})

	t.Run("max_wallclock detached synthesis window", func(t *testing.T) {
		t.Parallel()
		type empty struct{}
		slowTool, err := functiontool.New(functiontool.Config{Name: "slow_op", Description: "blocks"}, func(ctx adkagent.Context, _ empty) (empty, error) {
			select {
			case <-time.After(5 * time.Second):
				return empty{}, nil
			case <-ctx.Done():
				return empty{}, ctx.Err()
			}
		})
		if err != nil {
			t.Fatalf("slow_op: %v", err)
		}
		llm := &finalReportBGLLM{
			steps: []func(context.Context, *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error){
				func(_ context.Context, _ *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
					return bgFuncCallResp("slow_op", map[string]any{}, 10), nil
				},
				func(_ context.Context, _ *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
					return bgFuncCallResp(autonomous.DefaultReturnToolName, map[string]any{"result": "wallclock synthesis"}, 10), nil
				},
			},
		}
		mgr, err := NewManager(
			WithProvider(finalReportBGProvider{llm: llm}, "m"),
			WithCatalog([]tool.Tool{slowTool}),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		t.Cleanup(func() { _ = mgr.Close() })
		_ = newTestParent(t, mgr)

		h, err := mgr.Spawn(context.Background(), "", Spec{
			Name:         "wall-fr",
			SystemPrompt: "probe",
			Goal:         "probe slow target",
			Tools:        []string{"slow_op"},
			Budgets:      Budgets{MaxWallclock: 60 * time.Millisecond},
		})
		if err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		waitHandleDone(t, h)
		comp := completionResult(h)
		if comp.StopReason != StopBudget {
			t.Errorf("StopReason = %q, want %q", comp.StopReason, StopBudget)
		}
		if comp.Output != "wallclock synthesis" {
			t.Errorf("Output = %q, want %q", comp.Output, "wallclock synthesis")
		}
	})
}

func TestBackgroundSoftBudgetNotice_TemplateWrapsUpBeforeHardStop(t *testing.T) {
	t.Parallel()
	const modelID = "gemini-2.5-flash"
	softTokens := tokensForUSD(t, modelID, 0.0085) // 85% of $0.01

	type empty struct{}
	probeTool, err := functiontool.New(functiontool.Config{Name: "probe", Description: "probes state"}, func(_ adkagent.Context, _ empty) (empty, error) {
		return empty{}, nil
	})
	if err != nil {
		t.Fatalf("probe tool: %v", err)
	}
	var sawSoftNotice bool
	llm := &finalReportBGLLM{
		name: modelID,
		steps: []func(context.Context, *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error){
			func(_ context.Context, _ *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
				return bgFuncCallResp("probe", map[string]any{}, softTokens), nil
			},
			func(_ context.Context, req *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
				sawSoftNotice = bgReqContains(req, "Budget notice:")
				return bgFuncCallResp(agent.FinishTaskToolName, map[string]any{"result": "early wrap-up findings"}, 100), nil
			},
		},
	}
	mgr, err := NewManager(
		WithProvider(finalReportBGProvider{llm: llm}, modelID),
		WithFinalReport(true),
		WithSoftBudgetNotice(autonomous.DefaultSoftBudgetThreshold),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	_ = newTestParent(t, mgr)

	if err := mgr.SetSubagentTemplates([]SubagentTemplate{{
		Name:         "diag",
		ModelFactory: func(context.Context) (adkmodel.LLM, error) { return llm, nil },
		ModelID:      modelID,
		Instruction:  "diagnose and finish_task",
		Tools:        []tool.Tool{probeTool},
		SubagentMode: agent.SubagentModeTask,
		Budgets:      Budgets{MaxCost: 0.01},
	}}); err != nil {
		t.Fatalf("SetSubagentTemplates: %v", err)
	}

	h, err := mgr.SpawnTemplate(context.Background(), "", "diag", RefOverrides{Goal: "diagnose latency"}, "diag-1")
	if err != nil {
		t.Fatalf("SpawnTemplate: %v", err)
	}
	waitHandleDone(t, h)
	if !sawSoftNotice {
		t.Error("expected 80% soft wrap-up notice on second model call")
	}
	if h.Status() != StatusCompleted {
		t.Errorf("Status = %v, want StatusCompleted", h.Status())
	}
	comp := completionResult(h)
	if comp.StopReason != StopNatural {
		t.Errorf("StopReason = %q, want %q", comp.StopReason, StopNatural)
	}
	if comp.Output != "early wrap-up findings" {
		t.Errorf("Output = %q, want %q", comp.Output, "early wrap-up findings")
	}
}

func TestBackgroundOptions_OrderIndependentAndTighten(t *testing.T) {
	t.Parallel()
	mgr1, err := NewManager(
		WithProvider(finalReportBGProvider{}, "m"),
		WithFinalReport(true),
		WithSoftBudgetNotice(0.80),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr1.Close() })
	if mgr1.defaultBudgets.MaxTurns != 50 || mgr1.defaultBudgets.MaxCost != 1.0 || mgr1.defaultBudgets.MaxWallclock != 10*time.Minute {
		t.Errorf("WithFinalReport/WithSoftBudgetNotice wiped default caps: %+v", mgr1.defaultBudgets)
	}
	if !mgr1.defaultBudgets.FinalReport || mgr1.defaultBudgets.SoftBudgetThreshold != 0.80 {
		t.Errorf("unexpected flags: %+v", mgr1.defaultBudgets)
	}

	mgr2, err := NewManager(
		WithProvider(finalReportBGProvider{}, "m"),
		WithFinalReport(true),
		WithSoftBudgetNotice(0.75),
		WithDefaultBudgets(Budgets{MaxTurns: 12, MaxCost: 2.0}),
	)
	if err != nil {
		t.Fatalf("NewManager order test: %v", err)
	}
	t.Cleanup(func() { _ = mgr2.Close() })
	if mgr2.defaultBudgets.MaxTurns != 12 || !mgr2.defaultBudgets.FinalReport || mgr2.defaultBudgets.SoftBudgetThreshold != 0.75 {
		t.Errorf("option order dropped settings: %+v", mgr2.defaultBudgets)
	}

	// tightenBudgets must not widen/flip FinalReport and may only lower SoftBudgetThreshold.
	base := Budgets{MaxTurns: 10, FinalReport: false, SoftBudgetThreshold: 0.80}
	got := tightenBudgets(base, Budgets{FinalReport: true, SoftBudgetThreshold: 0.90})
	if got.FinalReport {
		t.Error("tightenBudgets allowed FinalReport=true to widen base FinalReport=false")
	}
	if got.SoftBudgetThreshold != 0.80 {
		t.Errorf("tightenBudgets loosened SoftBudgetThreshold to %v, want 0.80", got.SoftBudgetThreshold)
	}
	gotTighter := tightenBudgets(base, Budgets{SoftBudgetThreshold: 0.60})
	if gotTighter.SoftBudgetThreshold != 0.60 {
		t.Errorf("tightenBudgets = %v, want tighter 0.60", gotTighter.SoftBudgetThreshold)
	}
}

func TestPredefinedSpec_SoftBudgetOverrideCannotLoosenManagerDefault(t *testing.T) {
	t.Parallel()
	mgr, err := NewManager(
		WithProvider(finalReportBGProvider{}, "m"),
		WithSoftBudgetNotice(0.80),
		WithPredefinedSpecs([]Spec{{
			Name:         "inspector",
			SystemPrompt: "inspect",
			Goal:         "check",
			Budgets:      Budgets{MaxCost: 1.0}, // SoftBudgetThreshold intentionally unset -> inherits manager 0.80
		}}),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })

	looser, err := mgr.resolvePredefinedSpec("inspector", RefOverrides{
		Budgets: Budgets{SoftBudgetThreshold: 0.90},
	})
	if err != nil {
		t.Fatalf("resolvePredefinedSpec(looser): %v", err)
	}
	if looser.Budgets.SoftBudgetThreshold != 0.80 {
		t.Errorf("looser override yielded SoftBudgetThreshold = %v, want manager default 0.80", looser.Budgets.SoftBudgetThreshold)
	}

	tighter, err := mgr.resolvePredefinedSpec("inspector", RefOverrides{
		Budgets: Budgets{SoftBudgetThreshold: 0.60},
	})
	if err != nil {
		t.Fatalf("resolvePredefinedSpec(tighter): %v", err)
	}
	if tighter.Budgets.SoftBudgetThreshold != 0.60 {
		t.Errorf("tighter override yielded SoftBudgetThreshold = %v, want 0.60", tighter.Budgets.SoftBudgetThreshold)
	}
}
