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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/internal/testutil"
	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/models/anthropic"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

func pricedReturnCallTurn(toolName, result string, in int32) scenarioFn {
	return func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
		fc := &genai.FunctionCall{Name: toolName, Args: map[string]any{"result": result}}
		return []stubResp{{resp: &adkmodel.LLMResponse{
			Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: fc}}},
			TurnComplete: true,
			FinishReason: genai.FinishReasonStop,
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount: in,
				TotalTokenCount:  in,
			},
		}}}
	}
}

func textCostTurn(text string, in int32) scenarioFn {
	return func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
		return []stubResp{{resp: &adkmodel.LLMResponse{
			Content:      genai.NewContentFromText(text, genai.RoleModel),
			TurnComplete: true,
			FinishReason: genai.FinishReasonStop,
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount: in,
				TotalTokenCount:  in,
			},
		}}}
	}
}

func requestHasText(req *adkmodel.LLMRequest, needle string) bool {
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

func countRequestTexts(req *adkmodel.LLMRequest, needle string) int {
	if req == nil {
		return 0
	}
	n := 0
	for _, c := range req.Contents {
		if c == nil {
			continue
		}
		for _, p := range c.Parts {
			if p != nil && strings.Contains(p.Text, needle) {
				n++
			}
		}
	}
	return n
}

func TestFinalReport_MaxTurnsGrantsOneToolWithdrawnReturnCall(t *testing.T) {
	t.Parallel()
	var spinCalls atomic.Int32
	var finalReqChecked bool

	llm := &stubLLM{scenarios: []scenarioFn{
		// Turn 1: investigative work + interim narration.
		func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			return []stubResp{{resp: &adkmodel.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						{Text: "checking logs"},
						{FunctionCall: &genai.FunctionCall{Name: "spin", Args: map[string]any{}}},
					},
				},
				TurnComplete: true,
			}}}
		},
		textTurn("turn 1 done", 10, 10),
		// Turn 2: more work, hits MaxTurns=2 after turn 2 finishes.
		textTurn("turn 2 done", 10, 10),
		// FinalReport synthesis call: exploratory tool withdrawn, return_result + alias kept.
		func(_ context.Context, req *adkmodel.LLMRequest) []stubResp {
			if _, hasSpin := req.Tools["spin"]; hasSpin {
				t.Errorf("FinalReport kept exploratory tool spin in dispatch map")
			}
			if _, hasReturn := req.Tools[DefaultReturnToolName]; !hasReturn {
				t.Errorf("FinalReport dropped %s from dispatch map", DefaultReturnToolName)
			}
			if _, hasAlias := req.Tools["report_done"]; !hasAlias {
				t.Errorf("FinalReport dropped alias report_done from dispatch map")
			}
			// Tool declarations must stay intact (#1623).
			decls := declaredMatchingTools(req, []string{"spin", DefaultReturnToolName, "report_done"})
			if len(decls) != 3 {
				t.Errorf("declared tools altered: got %v", decls)
			}
			if req.Config == nil || req.Config.ToolConfig == nil || req.Config.ToolConfig.FunctionCallingConfig == nil {
				t.Errorf("expected VALIDATED FunctionCallingConfig on FinalReport request")
			} else {
				fcc := req.Config.ToolConfig.FunctionCallingConfig
				if fcc.Mode != genai.FunctionCallingConfigModeValidated {
					t.Errorf("FunctionCallingConfig.Mode = %q, want VALIDATED", fcc.Mode)
				}
				if slices.Contains(fcc.AllowedFunctionNames, "spin") {
					t.Errorf("spin must not be in AllowedFunctionNames: %v", fcc.AllowedFunctionNames)
				}
			}
			finalReqChecked = true
			return pricedReturnCallTurn(DefaultReturnToolName, "synthesized findings from turns 1-2", 10)(context.Background(), req)
		},
	}}

	res, err := Run(context.Background(),
		buildSpinAgent(llm, "fr-maxturns", &spinCalls),
		"investigate",
		WithReturnTool(ReturnToolConfig{Aliases: []string{"report_done"}}),
		WithMaxTurns(2),
		WithFinalReport(true),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !finalReqChecked {
		t.Fatal("FinalReport synthesis call did not run")
	}
	if res.Reason != StopReasonMaxTurns {
		t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxTurns)
	}
	if res.Turns != 2 {
		t.Errorf("Turns = %d, want 2 (synthesis call must not inflate Turns)", res.Turns)
	}
	if !res.Returned || res.DoneDetail != "synthesized findings from turns 1-2" {
		t.Errorf("Returned=%v DoneDetail=%q, want banked synthesis", res.Returned, res.DoneDetail)
	}
	if got := atomic.LoadInt32(&llm.calls); got != 4 {
		t.Errorf("model calls = %d, want 4", got)
	}
}

func TestFinalReport_MaxTurnsProseReplacesEarlierSubstantiveText(t *testing.T) {
	t.Parallel()
	var spinCalls atomic.Int32
	llm := &stubLLM{scenarios: []scenarioFn{
		spinCallTurn(10),
		textTurn("turn 1 raw tool narration", 10, 10),
		textTurn("Final synthesized report with evidence from turn 1.", 10, 10),
	}}
	res, err := Run(context.Background(),
		buildSpinAgent(llm, "fr-prose", &spinCalls),
		"diagnose",
		WithMaxTurns(1),
		WithFinalReport(true),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Reason != StopReasonMaxTurns {
		t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxTurns)
	}
	if res.FinalText != "Final synthesized report with evidence from turn 1." {
		t.Errorf("FinalText = %q, want prose final report to replace earlier tool narration", res.FinalText)
	}
}

func TestFinalReport_MidTurnMaxCostAllowsOneReturnAndNeverLoops(t *testing.T) {
	t.Parallel()
	pricing := usage.Pricing{InputPerMTok: 1.0}

	t.Run("returns findings via return_result", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			spinCallTurn(1_000_000), // $1.00 < $1.50 -> spin #1 runs
			spinCallTurn(1_000_000), // $2.00 >= $1.50 -> stops BEFORE spin #2, routes to bounded FinalReport
			func(ctx context.Context, req *adkmodel.LLMRequest) []stubResp {
				if _, hasSpin := req.Tools["spin"]; hasSpin {
					t.Error("mid-turn FinalReport kept spin in dispatch map")
				}
				if _, hasReturn := req.Tools[DefaultReturnToolName]; !hasReturn {
					t.Errorf("mid-turn FinalReport dropped %s", DefaultReturnToolName)
				}
				deadline, ok := ctx.Deadline()
				if !ok {
					t.Error("mid-turn FinalReport synthesis call must run with a bounded synthesis deadline")
				} else if rem := time.Until(deadline); rem <= 0 || rem > finalReportSynthesisTimeout+time.Second {
					t.Errorf("FinalReport synthesis deadline remaining = %s, want within (0, %s]", rem, finalReportSynthesisTimeout)
				}
				return pricedReturnCallTurn(DefaultReturnToolName, "mid-turn cost findings", 500_000)(ctx, req)
			},
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				t.Error("unexpected model call after FinalReport completed")
				return nil
			},
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "fr-midcost-return", &spinCalls),
			"spin",
			WithReturnTool(ReturnToolConfig{}),
			WithPricing(pricing),
			WithMaxCost(1.5),
			WithMaxTurns(4),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxCost {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxCost)
		}
		if res.Turns != 1 {
			t.Errorf("Turns = %d, want 1", res.Turns)
		}
		if !res.Returned || res.DoneDetail != "mid-turn cost findings" {
			t.Errorf("Returned=%v DoneDetail=%q, want mid-turn cost findings", res.Returned, res.DoneDetail)
		}
		if got := spinCalls.Load(); got != 1 {
			t.Errorf("spin calls = %d, want 1 (over-budget exploratory spin #2 must not execute)", got)
		}
		if got := atomic.LoadInt32(&llm.calls); got != 3 {
			t.Errorf("model calls = %d, want 3 (2 work + 1 final report)", got)
		}
	})

	t.Run("ignores withdrawal and tries spin again - never executes or loops", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			spinCallTurn(2_000_000), // $2.00 >= $1.50 -> stops BEFORE spin #1, routes to bounded FinalReport
			spinCallTurn(500_000),   // FinalReport call ignores withdrawal and asks for spin
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				t.Error("FinalReport must fire at most once")
				return nil
			},
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "fr-midcost-ignore", &spinCalls),
			"spin",
			WithReturnTool(ReturnToolConfig{}),
			WithPricing(pricing),
			WithMaxCost(1.5),
			WithMaxTurns(4),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxCost {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxCost)
		}
		if got := spinCalls.Load(); got != 0 {
			t.Errorf("spin calls = %d, want 0 (neither over-budget spin nor withdrawn FinalReport spin may execute)", got)
		}
		if got := atomic.LoadInt32(&llm.calls); got != 2 {
			t.Errorf("model calls = %d, want 2", got)
		}
	})

	t.Run("between-turn cost triggers dedicated FinalReport turn", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			textCostTurn("turn 1 findings", 2_000_000), // $2.00 >= $1.50, no tool call
			pricedReturnCallTurn(DefaultReturnToolName, "between-turn cost report", 100_000),
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "fr-betweencost", &spinCalls),
			"analyze",
			WithReturnTool(ReturnToolConfig{}),
			WithPricing(pricing),
			WithMaxCost(1.5),
			WithMaxTurns(4),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxCost {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxCost)
		}
		if !res.Returned || res.DoneDetail != "between-turn cost report" {
			t.Errorf("Returned=%v DoneDetail=%q, want between-turn cost report", res.Returned, res.DoneDetail)
		}
	})
}

func TestFinalReport_TaskModeFinishTask(t *testing.T) {
	t.Parallel()
	var spinCalls atomic.Int32
	buildTask := func(llm *stubLLM) BuildFunc {
		return func(_ []tool.Tool) (*agent.Agent, error) {
			type empty struct{}
			spin, err := functiontool.New(
				functiontool.Config{Name: "spin", Description: "no-op investigative tool"},
				func(_ adkagent.Context, _ empty) (empty, error) {
					spinCalls.Add(1)
					return empty{}, nil
				},
			)
			if err != nil {
				return nil, err
			}
			return agent.New(llm,
				agent.WithName("task-worker"),
				agent.WithSession("u-test", "s-task-fr"),
				agent.WithSubagentMode(agent.SubagentModeTask),
				agent.WithTools([]tool.Tool{spin}),
				agent.WithInstruction("investigate and finish_task"),
			)
		}
	}

	llm := &stubLLM{scenarios: []scenarioFn{
		spinCallTurn(2_000_000), // crosses $1.50 mid-turn
		func(_ context.Context, req *adkmodel.LLMRequest) []stubResp {
			if _, hasSpin := req.Tools["spin"]; hasSpin {
				t.Error("Task-mode FinalReport kept spin in req.Tools")
			}
			if _, hasFinish := req.Tools[agent.FinishTaskToolName]; !hasFinish {
				t.Error("Task-mode FinalReport dropped finish_task from req.Tools")
			}
			return pricedReturnCallTurn(agent.FinishTaskToolName, "task-mode synthesized findings", 100_000)(context.Background(), req)
		},
	}}
	res, err := Run(context.Background(),
		buildTask(llm),
		"diagnose pod",
		WithPricing(usage.Pricing{InputPerMTok: 1.0}),
		WithMaxCost(1.5),
		WithFinalReport(true),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Reason != StopReasonMaxCost {
		t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxCost)
	}
	if !res.Returned || res.DoneDetail != "task-mode synthesized findings" {
		t.Errorf("Returned=%v DoneDetail=%q, want task-mode synthesized findings", res.Returned, res.DoneDetail)
	}
}

func TestFinalReport_MaxWallclockDetachedWindowAndParentCancel(t *testing.T) {
	t.Parallel()

	t.Run("mid-turn wallclock grants detached synthesis window", func(t *testing.T) {
		t.Parallel()
		buildBlocking := func(llm *stubLLM) BuildFunc {
			return func(extras []tool.Tool) (*agent.Agent, error) {
				type empty struct{}
				slow, err := functiontool.New(
					functiontool.Config{Name: "slow_probe", Description: "blocks until ctx expires"},
					func(ctx adkagent.Context, _ empty) (empty, error) {
						select {
						case <-time.After(5 * time.Second):
							return empty{}, nil
						case <-ctx.Done():
							return empty{}, ctx.Err()
						}
					},
				)
				if err != nil {
					return nil, err
				}
				return agent.New(llm,
					agent.WithName("wallclock-fr"),
					agent.WithSession("u-test", "s-wall-fr"),
					agent.WithTools(append(append([]tool.Tool(nil), extras...), slow)),
					agent.WithInstruction("probe and report"),
				)
			}
		}
		llm := &stubLLM{scenarios: []scenarioFn{
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "c1", Name: "slow_probe", Args: map[string]any{}}}},
					},
					TurnComplete: true,
				}}}
			},
			func(ctx context.Context, req *adkmodel.LLMRequest) []stubResp {
				if err := ctx.Err(); err != nil {
					t.Errorf("FinalReport synthesis context already expired: %v", err)
				}
				if _, hasSlow := req.Tools["slow_probe"]; hasSlow {
					t.Error("FinalReport kept slow_probe in req.Tools")
				}
				return pricedReturnCallTurn(DefaultReturnToolName, "partial wallclock findings", 10)(ctx, req)
			},
		}}
		res, err := Run(context.Background(),
			buildBlocking(llm),
			"probe",
			WithReturnTool(ReturnToolConfig{}),
			WithMaxWallclock(60*time.Millisecond),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonWallclockExceeded {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonWallclockExceeded)
		}
		if !res.Returned || res.DoneDetail != "partial wallclock findings" {
			t.Errorf("Returned=%v DoneDetail=%q, want partial wallclock findings", res.Returned, res.DoneDetail)
		}
	})

	t.Run("explicit parent cancel skips FinalReport", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		llm := &stubLLM{scenarios: []scenarioFn{
			func(callCtx context.Context, _ *adkmodel.LLMRequest) []stubResp {
				cancel()
				<-callCtx.Done()
				return []stubResp{{err: callCtx.Err()}}
			},
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				t.Error("FinalReport must not run on explicit parent context.Canceled")
				return nil
			},
		}}
		res, err := Run(ctx, buildAgent(llm, "cancel-no-fr"), "go", WithMaxWallclock(5*time.Second), WithFinalReport(true))
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
		if res.Reason != StopReasonContextCancelled {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonContextCancelled)
		}
	})

	t.Run("zero completed work skips FinalReport", func(t *testing.T) {
		t.Parallel()
		llm := &stubLLM{scenarios: []scenarioFn{
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				t.Error("FinalReport must not fire when wallclock expired before any work ran")
				return nil
			},
		}}
		res, err := Run(context.Background(), buildAgent(llm, "empty-wall"), "go", WithMaxWallclock(1*time.Nanosecond), WithFinalReport(true))
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonWallclockExceeded {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonWallclockExceeded)
		}
		if got := atomic.LoadInt32(&llm.calls); got != 0 {
			t.Errorf("model calls = %d, want 0", got)
		}
	})
}

func TestSoftBudgetNotice_MidTurnCostAndHardStop(t *testing.T) {
	t.Parallel()
	pricing := usage.Pricing{InputPerMTok: 1.0}

	t.Run("fires once mid-turn at 80% and subagent wraps up cleanly", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		var noticeCalls []int
		callNo := 0
		llm := &stubLLM{scenarios: []scenarioFn{
			func(ctx context.Context, req *adkmodel.LLMRequest) []stubResp {
				callNo++
				if requestHasText(req, "Budget notice:") {
					noticeCalls = append(noticeCalls, callNo)
				}
				return spinCallTurn(450_000)(ctx, req) // $0.45 / $1.00 = 45%
			},
			func(ctx context.Context, req *adkmodel.LLMRequest) []stubResp {
				callNo++
				if requestHasText(req, "Budget notice:") {
					noticeCalls = append(noticeCalls, callNo)
				}
				return spinCallTurn(400_000)(ctx, req) // $0.85 / $1.00 = 85% -> arms notice
			},
			func(ctx context.Context, req *adkmodel.LLMRequest) []stubResp {
				callNo++
				if requestHasText(req, "Budget notice:") {
					noticeCalls = append(noticeCalls, callNo)
				}
				if !requestHasText(req, "$0.8500") || !requestHasText(req, "$1.0000") {
					t.Errorf("soft notice missing cost details")
				}
				return pricedReturnCallTurn(DefaultReturnToolName, "wrapped up before hard stop", 50_000)(ctx, req)
			},
			textTurn("done", 10, 10),
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "soft-mid-wrap", &spinCalls),
			"investigate",
			WithReturnTool(ReturnToolConfig{}),
			WithPricing(pricing),
			WithMaxCost(1.0),
			WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonCompleted || !res.Returned || res.DoneDetail != "wrapped up before hard stop" {
			t.Errorf("got Reason=%q Returned=%v DoneDetail=%q", res.Reason, res.Returned, res.DoneDetail)
		}
		if !slices.Equal(noticeCalls, []int{3}) {
			t.Errorf("notice seen on calls %v, want [3]", noticeCalls)
		}
	})

	t.Run("hard stop still enforces 100% when model ignores soft notice", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		var noticeCountAtCall4 int
		llm := &stubLLM{scenarios: []scenarioFn{
			spinCallTurn(850_000), // $0.85 -> arms notice
			func(ctx context.Context, req *adkmodel.LLMRequest) []stubResp {
				if n := countRequestTexts(req, "Budget notice:"); n != 1 {
					t.Errorf("call 2 notice count = %d, want 1", n)
				}
				return spinCallTurn(100_000)(ctx, req) // $0.95 -> ignores notice
			},
			func(ctx context.Context, req *adkmodel.LLMRequest) []stubResp {
				// Re-spliced once for prefix stability, never emitted a second time.
				noticeCountAtCall4 = countRequestTexts(req, "Budget notice:")
				return spinCallTurn(100_000)(ctx, req) // $1.05 -> hard stop!
			},
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				t.Error("100% hard ceiling must stop model that ignored soft notice")
				return nil
			},
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "soft-ignore-hardstop", &spinCalls),
			"spin",
			WithPricing(pricing),
			WithMaxCost(1.0),
			WithSoftBudgetNotice(0.80),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxCost {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxCost)
		}
		if noticeCountAtCall4 != 1 {
			t.Errorf("call 3 notice count = %d, want 1 (never injected twice)", noticeCountAtCall4)
		}
		if got := atomic.LoadInt32(&llm.calls); got != 3 {
			t.Errorf("model calls = %d, want 3", got)
		}
	})

	t.Run("does not fire when unbounded or threshold invalid", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name      string
			threshold float64
		}{
			{"unbounded_cost_and_turns", DefaultSoftBudgetThreshold},
			{"disabled_zero", 0},
			{"disabled_negative", -0.5},
			{"disabled_one", 1.0},
			{"disabled_nan", math.NaN()},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var spinCalls atomic.Int32
				checkNoNotice := func(next scenarioFn) scenarioFn {
					return func(ctx context.Context, req *adkmodel.LLMRequest) []stubResp {
						if requestHasText(req, "Budget notice:") {
							t.Errorf("unexpected soft budget notice in %s", tc.name)
						}
						return next(ctx, req)
					}
				}
				llm := &stubLLM{scenarios: []scenarioFn{
					checkNoNotice(spinCallTurn(850_000)),
					checkNoNotice(pricedReturnCallTurn(DefaultReturnToolName, "done", 10)),
					checkNoNotice(textTurn("ack", 10, 10)),
				}}
				opts := []Option{
					WithReturnTool(ReturnToolConfig{}),
					WithPricing(pricing),
					WithMaxTurns(0),
					WithSoftBudgetNotice(tc.threshold),
				}
				if tc.name != "unbounded_cost_and_turns" {
					opts = append(opts, WithMaxCost(1.0))
				}
				res, err := Run(context.Background(), buildSpinAgent(llm, "soft-"+tc.name, &spinCalls), "go", opts...)
				if err != nil {
					t.Fatalf("Run: %v", err)
				}
				if res.Reason != StopReasonCompleted {
					t.Errorf("Reason = %q, want completed", res.Reason)
				}
			})
		}
	})
}

func TestSoftBudgetNotice_FinalTurnsBoundaries(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		maxTurns       int
		wantNoticeTurn int // 1-based outer turn where notice is first appended; 0 = never
	}{
		{"max_turns_5_fires_on_turn_4", 5, 4},
		{"max_turns_2_fires_on_turn_2", 2, 2},
		{"max_turns_1_never_nags_turn_1", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var seenOn []int
			scenarios := make([]scenarioFn, tc.maxTurns)
			for i := range scenarios {
				turn := i + 1
				scenarios[i] = func(_ context.Context, req *adkmodel.LLMRequest) []stubResp {
					// Check the latest user prompt for this outer turn.
					if len(req.Contents) > 0 {
						last := req.Contents[len(req.Contents)-1]
						for _, p := range last.Parts {
							if p != nil && strings.Contains(p.Text, "Budget notice:") {
								seenOn = append(seenOn, turn)
							}
						}
					}
					return textTurn("working", 10, 10)(context.Background(), req)
				}
			}
			llm := &stubLLM{scenarios: scenarios}
			res, err := Run(context.Background(),
				buildAgent(llm, "turns-"+tc.name),
				"go",
				WithMaxTurns(tc.maxTurns),
				WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
			)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.Reason != StopReasonMaxTurns {
				t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxTurns)
			}
			if tc.wantNoticeTurn == 0 {
				if len(seenOn) != 0 {
					t.Errorf("notice fired on turns %v, want never", seenOn)
				}
			} else if !slices.Equal(seenOn, []int{tc.wantNoticeTurn}) {
				t.Errorf("notice fired on turns %v, want [%d]", seenOn, tc.wantNoticeTurn)
			}
		})
	}
}

func TestSoftBudgetNotice_ResumeDoesNotDuplicateEmittedNotice(t *testing.T) {
	t.Parallel()
	handle, cleanup := openTestEventLog(t)
	t.Cleanup(cleanup)

	var firstRunNotices int
	llm1 := &stubLLM{scenarios: []scenarioFn{
		textTurn("turn 1", 10, 10),
		func(ctx context.Context, req *adkmodel.LLMRequest) []stubResp {
			if requestHasText(req, "Budget notice:") {
				firstRunNotices++
			}
			return textTurn("turn 2", 10, 10)(ctx, req)
		},
	}}
	res1, err := Run(context.Background(),
		func(extras []tool.Tool) (*agent.Agent, error) {
			return agent.New(llm1,
				agent.WithName("resume-soft"),
				agent.WithAppName("app"),
				agent.WithSession("user", "sess-soft"),
				agent.WithEventLog(handle),
				agent.WithTools(extras),
				agent.WithInstruction("test"),
			)
		},
		"go",
		WithMaxTurns(2),
		WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res1.Reason != StopReasonMaxTurns || firstRunNotices != 1 {
		t.Fatalf("Run1 Reason=%q notices=%d, want max_turns and 1", res1.Reason, firstRunNotices)
	}

	var resumedTurn3SawNewNotice bool
	llm2 := &stubLLM{scenarios: []scenarioFn{
		func(ctx context.Context, req *adkmodel.LLMRequest) []stubResp {
			if len(req.Contents) > 0 {
				last := req.Contents[len(req.Contents)-1]
				for _, p := range last.Parts {
					if p != nil && strings.Contains(p.Text, "Budget notice:") {
						resumedTurn3SawNewNotice = true
					}
				}
			}
			return doneCallTurn("done after resume")(ctx, req)
		},
		textTurn("ack", 10, 10),
	}}
	res2, err := Resume(context.Background(),
		resumeBuilder(llm2, handle, "app", "user"),
		SessionRef{Handle: handle, AppName: "app", UserID: "user", SessionID: "sess-soft"},
		WithMaxTurns(4),
		WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
	)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if res2.Reason != StopReasonCompleted {
		t.Errorf("Resume Reason = %q, want completed", res2.Reason)
	}
	if resumedTurn3SawNewNotice {
		t.Error("Resume re-emitted a second soft budget notice despite prior checkpoint recording SoftNoticeEmitted=true")
	}
}

type stubADKContext struct {
	adkagent.Context
	agentName string
	sessionID string
}

func (c stubADKContext) AgentName() string { return c.agentName }
func (c stubADKContext) SessionID() string { return c.sessionID }

type hardRefuseGate struct{ err error }

func (g hardRefuseGate) Allow(string) error { return g.err }

func TestBudgetController_ScopesToOwnAgentAndSession(t *testing.T) {
	t.Parallel()
	bc := &budgetController{
		targetAgentName:     "parent-auto",
		targetSessionID:     "sess-parent",
		allowFinal:          true,
		softBudgetThreshold: 0.80,
		maxCostUSD:          1.0,
		tripReason:          "cost budget of $1.00",
	}
	sameNameChildCtx := stubADKContext{agentName: "parent-auto", sessionID: "sess-parent__bg.parent-auto"}
	otherNameCtx := stubADKContext{agentName: "child-subagent", sessionID: "sess-child"}
	parentCtx := stubADKContext{agentName: "parent-auto", sessionID: "sess-parent"}

	if err := bc.AllowContext(otherNameCtx); err != nil {
		t.Errorf("different-name child was gated: %v", err)
	}
	if err := bc.AllowContext(sameNameChildCtx); err != nil {
		t.Errorf("same-name child in derived session was gated: %v", err)
	}
	if bc.AllowFinalReportContext(sameNameChildCtx) {
		t.Error("same-name child stole parent's FinalReport latch")
	}

	if err := bc.AllowContext(parentCtx); err == nil {
		t.Error("target agent in target session should be gated when tripped")
	}
	if !bc.AllowFinalReportContext(parentCtx) {
		t.Error("target agent should still get its one FinalReport call")
	}
}

func TestBudgetController_CannotBypassHardRefusingParentGate(t *testing.T) {
	t.Parallel()
	parentCtx := stubADKContext{agentName: "worker", sessionID: "sess-1"}
	bc := &budgetController{
		parentGate:      hardRefuseGate{err: errors.New("outer harness hard cap")},
		targetAgentName: "worker",
		targetSessionID: "sess-1",
		allowFinal:      true,
		tripReason:      "inner cost budget",
	}
	if err := bc.AllowContext(parentCtx); err == nil || !strings.Contains(err.Error(), "outer harness") {
		t.Fatalf("AllowContext = %v, want outer harness refusal", err)
	}
	if bc.AllowFinalReportContext(parentCtx) {
		t.Error("inner budgetController bypassed hard-refusing parentGate")
	}
}

func TestFinalReport_MidTurnMaxCostProviderErrorFallsBackToPartialFindings(t *testing.T) {
	t.Parallel()
	var spinCalls atomic.Int32
	llm := &stubLLM{scenarios: []scenarioFn{
		func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			return []stubResp{{resp: &adkmodel.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						{Text: "pre-trip evidence: pod crashlooping on OOM"},
						{FunctionCall: &genai.FunctionCall{Name: "spin", Args: map[string]any{}}},
					},
				},
				TurnComplete: true,
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount: 2_000_000, // $2.00 >= $1.50 -> trips FinalReport
					TotalTokenCount:  2_000_000,
				},
			}}}
		},
		func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			return []stubResp{{err: errors.New("429 rate limit during final report")}}
		},
	}}
	res, err := Run(context.Background(),
		buildSpinAgent(llm, "fr-midcost-err", &spinCalls),
		"diagnose",
		WithReturnTool(ReturnToolConfig{}),
		WithPricing(usage.Pricing{InputPerMTok: 1.0}),
		WithMaxCost(1.5),
		WithFinalReport(true),
	)
	if err != nil {
		t.Fatalf("Run err = %v, want nil (fallback to partial findings)", err)
	}
	if res.Reason != StopReasonMaxCost {
		t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxCost)
	}
	if !strings.Contains(res.FinalText, "pod crashlooping on OOM") {
		t.Errorf("FinalText = %q, want pre-trip partial findings preserved", res.FinalText)
	}
}

func TestFinalReport_MaxTokensAndThoughtFilteringAndNonDeadlineWallclock(t *testing.T) {
	t.Parallel()

	t.Run("max_tokens grants FinalReport", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			textTurn("turn 1 findings", 500, 100),
			pricedReturnCallTurn(DefaultReturnToolName, "token-cap synthesis", 10),
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "fr-maxtok", &spinCalls),
			"analyze",
			WithReturnTool(ReturnToolConfig{}),
			WithMaxTokens(400, 0),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxTokens {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxTokens)
		}
		if !res.Returned || res.DoneDetail != "token-cap synthesis" {
			t.Errorf("Returned=%v DoneDetail=%q, want token-cap synthesis", res.Returned, res.DoneDetail)
		}
	})

	t.Run("thought parts during FinalReport do not overwrite substantive FinalText", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			spinCallTurn(10),
			textTurn("visible substantive finding", 10, 10),
			// FinalReport returns only a Thought part + withdrawn tool call, no visible text.
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{Text: "private chain of thought", Thought: true},
							{FunctionCall: &genai.FunctionCall{Name: "spin", Args: map[string]any{}}},
						},
					},
					TurnComplete: true,
				}}}
			},
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "fr-thought", &spinCalls),
			"analyze",
			WithMaxTurns(1),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.FinalText != "visible substantive finding" {
			t.Errorf("FinalText = %q, want visible substantive finding (not thought text)", res.FinalText)
		}
	})

	t.Run("task mode with OutputSchema does not wrap FinalReport prose as stalled", func(t *testing.T) {
		t.Parallel()
		schema := &genai.Schema{
			Type:       genai.TypeObject,
			Properties: map[string]*genai.Schema{"summary": {Type: genai.TypeString}},
			Required:   []string{"summary"},
		}
		var spinCalls atomic.Int32
		build := func(_ []tool.Tool) (*agent.Agent, error) {
			type empty struct{}
			spin, err := functiontool.New(functiontool.Config{Name: "spin", Description: "spin"}, func(_ adkagent.Context, _ empty) (empty, error) {
				spinCalls.Add(1)
				return empty{}, nil
			})
			if err != nil {
				return nil, err
			}
			return agent.New(
				&stubLLM{scenarios: []scenarioFn{
					spinCallTurn(10),
					textTurn("turn 1 partial", 10, 10),
					textTurn("plain prose synthesis", 10, 10),
				}},
				agent.WithName("task-schema-fr"),
				agent.WithSession("u-test", "s-task-schema-fr"),
				agent.WithSubagentMode(agent.SubagentModeTask),
				agent.WithOutputSchema(schema),
				agent.WithTools([]tool.Tool{spin}),
				agent.WithInstruction("investigate"),
			)
		}
		res, err := Run(context.Background(), build, "investigate", WithMaxTurns(1), WithFinalReport(true))
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxTurns {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxTurns)
		}
		if agent.Stalled(res.FinalText) || res.FinalText != "plain prose synthesis" {
			t.Errorf("FinalText = %q, want unwrapped plain prose synthesis", res.FinalText)
		}
	})

	t.Run("non-deadline error after wallclock expiry is not misclassified as wallclock", func(t *testing.T) {
		t.Parallel()
		authErr := errors.New("401 unauthorized")
		llm := &stubLLM{scenarios: []scenarioFn{
			func(ctx context.Context, _ *adkmodel.LLMRequest) []stubResp {
				<-ctx.Done()
				return []stubResp{{err: authErr}}
			},
		}}
		res, err := Run(context.Background(), buildAgent(llm, "wall-nondeadline"), "go", WithMaxWallclock(80*time.Millisecond), WithFinalReport(true))
		if !errors.Is(err, authErr) {
			t.Fatalf("err = %v, want %v", err, authErr)
		}
		if res.Reason != StopReasonRetryAborted {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonRetryAborted)
		}
	})
}

func TestBudgetReportPrompts_ModelFacingBans(t *testing.T) {
	t.Parallel()
	prompts := map[string]string{
		"final_report_with_tool": formatFinalReportWithToolNudge("cost budget of $1.00 (spent $1.05)", DefaultReturnToolName),
		"final_report_prose":     formatFinalReportProseNudge("turn budget of 5"),
		"soft_notice_cost":       formatSoftBudgetNotice(0.85, 1.00, 0, 0, DefaultReturnToolName),
		"soft_notice_turns":      formatSoftBudgetNotice(0, 0, 2, 5, DefaultReturnToolName),
		"soft_notice_both_prose": formatSoftBudgetNotice(0.85, 1.00, 1, 5, ""),
	}
	for name, text := range prompts {
		if violations := testutil.ModelFacingBanViolations(text); len(violations) > 0 {
			t.Errorf("%s violates ModelFacingBans: %v\ntext: %s", name, violations, text)
		}
	}
}

type anthropicSSERecorder struct {
	mu     sync.Mutex
	bodies [][]byte
	steps  []string
}

func (s *anthropicSSERecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	n := len(s.bodies)
	s.bodies = append(s.bodies, raw)
	s.mu.Unlock()
	if n >= len(s.steps) {
		http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"unscripted call"}}`, http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, s.steps[n])
}

func sseThinkingToolUse(msgID, sig, toolID, toolName, inputJSON string, inTok int) string {
	return "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"` + msgID + `","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":` + itoa(inTok) + `,"output_tokens":1}}}` + "\n\n" +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"` + sig + `"}}` + "\n\n" +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"` + toolID + `","name":"` + toolName + `","input":{}}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":` + mustJSONTest(inputJSON) + `}}` + "\n\n" +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":1}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":10}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func mustJSONTest(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func stripCacheControlJSON(t *testing.T, raw json.RawMessage) []byte {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var walk func(any)
	walk = func(x any) {
		switch m := x.(type) {
		case map[string]any:
			delete(m, "cache_control")
			for _, val := range m {
				walk(val)
			}
		case []any:
			for _, val := range m {
				walk(val)
			}
		}
	}
	walk(v)
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return out
}

// TestAutonomousFinalReportAndSoftNotice_AnthropicWirePrefix verifies the #1623
// invariant end-to-end through the real Anthropic adapter when a mid-turn soft
// budget notice is ignored and the next call crosses MaxCost into FinalReport:
// tools, system, and every prior message prefix (including the re-spliced soft
// notice before the signed thinking block) remain byte-identical.
func TestAutonomousFinalReportAndSoftNotice_AnthropicWirePrefix(t *testing.T) {
	script := &anthropicSSERecorder{steps: []string{
		sseThinkingToolUse("msg_1", "sig-1", "toolu_1", "ping_tool", "{}", 850_000),                                  // $0.85 -> arms soft notice
		sseThinkingToolUse("msg_2", "sig-2", "toolu_2", "ping_tool", "{}", 250_000),                                  // sees soft notice, ignores -> $1.10 >= $1.00 -> trips FinalReport
		sseThinkingToolUse("msg_3", "sig-3", "toolu_3", DefaultReturnToolName, `{"result":"wire findings"}`, 10_000), // FinalReport calls return_result
	}}
	srv := httptest.NewServer(script)
	t.Cleanup(srv.Close)
	t.Setenv(anthropic.EnvBaseURL, srv.URL)

	p, err := anthropic.New("test-key")
	if err != nil {
		t.Fatalf("anthropic.New: %v", err)
	}
	m, err := p.Model(context.Background(), "claude-opus-5-5")
	if err != nil {
		t.Fatalf("Model: %v", err)
	}
	var pingRuns atomic.Int32
	build := func(extras []tool.Tool) (*agent.Agent, error) {
		type empty struct{}
		pt, err := functiontool.New(functiontool.Config{Name: "ping_tool", Description: "Pings a target."}, func(_ adkagent.Context, _ empty) (empty, error) {
			pingRuns.Add(1)
			return empty{}, nil
		})
		if err != nil {
			return nil, err
		}
		return agent.New(m,
			agent.WithName("wire-auto"),
			agent.WithTools(append(append([]tool.Tool(nil), extras...), pt)),
			agent.WithThinkingLevel("high"),
			agent.WithoutSessionTitle(),
		)
	}
	res, err := Run(context.Background(), build, "inspect the cluster",
		WithReturnTool(ReturnToolConfig{}),
		WithPricing(usage.Pricing{InputPerMTok: 1.0}),
		WithMaxCost(1.0),
		WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
		WithFinalReport(true),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Reason != StopReasonMaxCost || !res.Returned || res.DoneDetail != "wire findings" {
		t.Fatalf("got Reason=%q Returned=%v DoneDetail=%q", res.Reason, res.Returned, res.DoneDetail)
	}
	if pingRuns.Load() != 1 {
		t.Errorf("ping_tool runs = %d, want 1 (over-budget ping_tool #2 must not execute)", pingRuns.Load())
	}

	script.mu.Lock()
	bodies := slices.Clone(script.bodies)
	script.mu.Unlock()
	if len(bodies) != 3 {
		t.Fatalf("got %d Anthropic requests, want 3", len(bodies))
	}
	reqs := make([]map[string]json.RawMessage, len(bodies))
	for i, b := range bodies {
		if err := json.Unmarshal(b, &reqs[i]); err != nil {
			t.Fatalf("unmarshal req %d: %v", i, err)
		}
	}
	for i := 1; i < len(reqs); i++ {
		if !bytes.Equal(reqs[0]["tools"], reqs[i]["tools"]) {
			t.Errorf("request %d altered tools declarations (#1623)", i)
		}
		if !bytes.Equal(reqs[0]["system"], reqs[i]["system"]) {
			t.Errorf("request %d altered system prompt", i)
		}
	}
	var msgs1, msgs2, msgs3 []json.RawMessage
	if err := json.Unmarshal(reqs[0]["messages"], &msgs1); err != nil {
		t.Fatalf("msgs1: %v", err)
	}
	if err := json.Unmarshal(reqs[1]["messages"], &msgs2); err != nil {
		t.Fatalf("msgs2: %v", err)
	}
	if err := json.Unmarshal(reqs[2]["messages"], &msgs3); err != nil {
		t.Fatalf("msgs3: %v", err)
	}
	if len(msgs2) < len(msgs1)+2 {
		t.Fatalf("request 2 messages=%d, want >= %d", len(msgs2), len(msgs1)+2)
	}
	if len(msgs3) < len(msgs2)+2 {
		t.Fatalf("request 3 messages=%d, want >= %d", len(msgs3), len(msgs2)+2)
	}
	// Request 1's entire messages slice MUST be a byte-identical prefix of
	// Request 2's messages, and Request 2's entire messages slice (including
	// the persisted mid-turn soft notice at its end) MUST be a byte-identical
	// prefix of Request 3's messages so sig-1 and sig-2 stay valid on Claude 5.5!
	for i := range msgs1 {
		if !bytes.Equal(stripCacheControlJSON(t, msgs1[i]), stripCacheControlJSON(t, msgs2[i])) {
			t.Errorf("messages[%d] drifted between call 1 and call 2:\n call1: %s\n call2: %s", i, msgs1[i], msgs2[i])
		}
	}
	for i := range msgs2 {
		if !bytes.Equal(stripCacheControlJSON(t, msgs2[i]), stripCacheControlJSON(t, msgs3[i])) {
			t.Errorf("messages[%d] drifted between call 2 and FinalReport call 3:\n call2: %s\n call3: %s", i, msgs2[i], msgs3[i])
		}
	}
	if !bytes.Contains(msgs2[len(msgs2)-1], []byte("Budget notice:")) {
		t.Errorf("call 2 last message missing soft budget notice: %s", msgs2[len(msgs2)-1])
	}
	if !bytes.Contains(msgs3[len(msgs3)-1], []byte("budget limit")) {
		t.Errorf("call 3 last message missing final-report nudge: %s", msgs3[len(msgs3)-1])
	}
}

func TestFinalReport_MidTurnMaxCostHonorsEarlierCallerDeadline(t *testing.T) {
	t.Parallel()
	var spinCalls atomic.Int32
	callerCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	callerDeadline, _ := callerCtx.Deadline()

	var sawDeadline time.Time
	llm := &stubLLM{scenarios: []scenarioFn{
		spinCallTurn(2_000_000), // $2.00 >= $1.50 -> stops before spin, runs bounded maybeRunFinalReport
		func(ctx context.Context, req *adkmodel.LLMRequest) []stubResp {
			var ok bool
			sawDeadline, ok = ctx.Deadline()
			if !ok {
				t.Error("expected deadline on synthesis ctx")
			}
			return pricedReturnCallTurn(DefaultReturnToolName, "bounded synthesis", 10_000)(ctx, req)
		},
	}}
	res, err := Run(callerCtx,
		buildSpinAgent(llm, "fr-caller-deadline", &spinCalls),
		"spin",
		WithReturnTool(ReturnToolConfig{}),
		WithPricing(usage.Pricing{InputPerMTok: 1.0}),
		WithMaxCost(1.5),
		WithFinalReport(true),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Reason != StopReasonMaxCost || !res.Returned || res.DoneDetail != "bounded synthesis" {
		t.Fatalf("got Reason=%q Returned=%v DoneDetail=%q", res.Reason, res.Returned, res.DoneDetail)
	}
	if spinCalls.Load() != 0 {
		t.Errorf("spinCalls = %d, want 0", spinCalls.Load())
	}
	if sawDeadline.After(callerDeadline) {
		t.Errorf("synthesis deadline %v exceeded earlier caller deadline %v", sawDeadline, callerDeadline)
	}
}

func TestFinalReport_CallerDeadlinePropagatesWhileSynthesisTimeoutFallsBack(t *testing.T) {
	t.Parallel()

	t.Run("caller deadline expiration during FinalReport propagates DeadlineExceeded", func(t *testing.T) {
		t.Parallel()
		callerCtx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel()
		llm := &stubLLM{scenarios: []scenarioFn{
			textTurn("turn 1 evidence", 10, 10),
			func(ctx context.Context, _ *adkmodel.LLMRequest) []stubResp {
				<-ctx.Done()
				return []stubResp{{err: ctx.Err()}}
			},
		}}
		res, err := Run(callerCtx,
			buildAgent(llm, "fr-caller-timeout"),
			"go",
			WithMaxTurns(1),
			WithFinalReport(true),
		)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if res.Reason != StopReasonContextCancelled {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonContextCancelled)
		}
	})

	t.Run("synthesis-only sub-timeout falls back to prior findings", func(t *testing.T) {
		t.Parallel()
		llm := &stubLLM{scenarios: []scenarioFn{
			textTurn("turn 1 evidence", 10, 10),
			func(ctx context.Context, _ *adkmodel.LLMRequest) []stubResp {
				<-ctx.Done()
				return []stubResp{{err: ctx.Err()}}
			},
		}}
		res, err := Run(context.Background(),
			buildAgent(llm, "fr-sub-timeout"),
			"go",
			WithMaxTurns(1),
			WithPerTurnTimeout(50*time.Millisecond),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run err = %v, want nil fallback when only synthesis sub-timeout expired", err)
		}
		if res.Reason != StopReasonMaxTurns {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxTurns)
		}
		if res.FinalText != "turn 1 evidence" {
			t.Errorf("FinalText = %q, want %q", res.FinalText, "turn 1 evidence")
		}
	})
}

func TestFinalReport_ResumeAfterFailedFirstTurnSkipsSynthesis(t *testing.T) {
	t.Parallel()
	handle, cleanup := openTestEventLog(t)
	t.Cleanup(cleanup)

	// Legacy checkpoint fallback check: partial FinalText alone does not prove
	// a completed model response; only usage or a banked DoneDetail does.
	if (checkpointPayload{Turn: 1}).resolvedHadModelWork() {
		t.Error("legacy checkpoint with zero tokens/detail must report resolvedHadModelWork=false")
	}
	if (checkpointPayload{Turn: 1, FinalText: "partial streamed chunk"}).resolvedHadModelWork() {
		t.Error("legacy checkpoint with only FinalText and zero tokens/detail must report resolvedHadModelWork=false")
	}
	if !(checkpointPayload{Turn: 1, InputTokens: 10}).resolvedHadModelWork() {
		t.Error("legacy checkpoint with non-zero tokens must report resolvedHadModelWork=true")
	}
	if !(checkpointPayload{Turn: 1, DoneDetail: "banked"}).resolvedHadModelWork() {
		t.Error("legacy checkpoint with DoneDetail must report resolvedHadModelWork=true")
	}

	llm1 := &stubLLM{scenarios: []scenarioFn{
		func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			return []stubResp{{err: errors.New("provider 503 on first call")}}
		},
	}}
	res1, err := Run(context.Background(),
		func(extras []tool.Tool) (*agent.Agent, error) {
			return agent.New(llm1,
				agent.WithName("resume-failed-t1"),
				agent.WithAppName("app"),
				agent.WithSession("user", "sess-failed-t1"),
				agent.WithEventLog(handle),
				agent.WithTools(extras),
				agent.WithInstruction("test"),
			)
		},
		"go",
		WithMaxTurns(1),
		WithFinalReport(true),
	)
	if err == nil || res1.Reason != StopReasonRetryAborted {
		t.Fatalf("Run1 err=%v Reason=%q, want error + retry_aborted", err, res1.Reason)
	}

	llm2 := &stubLLM{scenarios: []scenarioFn{
		func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			t.Error("Resume after failed first turn with zero completed work must not run FinalReport")
			return nil
		},
	}}
	res2, err := Resume(context.Background(),
		resumeBuilder(llm2, handle, "app", "user"),
		SessionRef{Handle: handle, AppName: "app", UserID: "user", SessionID: "sess-failed-t1"},
		WithMaxTurns(1),
		WithFinalReport(true),
	)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if res2.Reason != StopReasonMaxTurns {
		t.Errorf("Resume Reason = %q, want %q", res2.Reason, StopReasonMaxTurns)
	}
	if got := atomic.LoadInt32(&llm2.calls); got != 0 {
		t.Errorf("Resume model calls = %d, want 0", got)
	}
}

func TestFinalReport_ResumeAfterFinalReportDoesNotReFire(t *testing.T) {
	t.Parallel()
	handle, cleanup := openTestEventLog(t)
	t.Cleanup(cleanup)

	llm1 := &stubLLM{scenarios: []scenarioFn{
		textTurn("turn 1 work", 10, 10),
		pricedReturnCallTurn(DefaultReturnToolName, "original banked synthesis", 10),
	}}
	res1, err := Run(context.Background(),
		func(extras []tool.Tool) (*agent.Agent, error) {
			return agent.New(llm1,
				agent.WithName("resume-fr-once"),
				agent.WithAppName("app"),
				agent.WithSession("user", "sess-fr-once"),
				agent.WithEventLog(handle),
				agent.WithTools(extras),
				agent.WithInstruction("test"),
			)
		},
		"go",
		WithReturnTool(ReturnToolConfig{}),
		WithMaxTurns(1),
		WithFinalReport(true),
	)
	if err != nil {
		t.Fatalf("Run1: %v", err)
	}
	if res1.Reason != StopReasonMaxTurns || !res1.Returned || res1.DoneDetail != "original banked synthesis" {
		t.Fatalf("Run1 got Reason=%q Returned=%v DoneDetail=%q", res1.Reason, res1.Returned, res1.DoneDetail)
	}

	// Resuming with the same exhausted cap must burn 0 model calls and preserve
	// the original banked synthesis.
	llm2 := &stubLLM{scenarios: []scenarioFn{
		func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			t.Error("Resume of already-synthesized capped run must not fire another FinalReport")
			return nil
		},
	}}
	res2, err := Resume(context.Background(),
		resumeBuilder(llm2, handle, "app", "user"),
		SessionRef{Handle: handle, AppName: "app", UserID: "user", SessionID: "sess-fr-once"},
		WithReturnTool(ReturnToolConfig{}),
		WithMaxTurns(1),
		WithFinalReport(true),
	)
	if err != nil {
		t.Fatalf("Resume(same budget): %v", err)
	}
	if res2.Reason != StopReasonMaxTurns || !res2.Returned || res2.DoneDetail != "original banked synthesis" {
		t.Errorf("Resume(same budget) got Reason=%q Returned=%v DoneDetail=%q", res2.Reason, res2.Returned, res2.DoneDetail)
	}
	if got := atomic.LoadInt32(&llm2.calls); got != 0 {
		t.Errorf("Resume(same budget) model calls = %d, want 0", got)
	}

	// Resuming with a raised budget that performs real new work re-arms
	// FinalReport for the new ceiling.
	llm3 := &stubLLM{scenarios: []scenarioFn{
		textTurn("turn 2 new work", 10, 10),
		pricedReturnCallTurn(DefaultReturnToolName, "updated synthesis after turn 2", 10),
	}}
	res3, err := Resume(context.Background(),
		resumeBuilder(llm3, handle, "app", "user"),
		SessionRef{Handle: handle, AppName: "app", UserID: "user", SessionID: "sess-fr-once"},
		WithReturnTool(ReturnToolConfig{}),
		WithMaxTurns(2),
		WithFinalReport(true),
	)
	if err != nil {
		t.Fatalf("Resume(raised budget): %v", err)
	}
	if res3.Reason != StopReasonMaxTurns || !res3.Returned || res3.DoneDetail != "updated synthesis after turn 2" {
		t.Errorf("Resume(raised budget) got Reason=%q Returned=%v DoneDetail=%q", res3.Reason, res3.Returned, res3.DoneDetail)
	}
	if got := atomic.LoadInt32(&llm3.calls); got != 2 {
		t.Errorf("Resume(raised budget) model calls = %d, want 2", got)
	}

	// Resuming again with a raised budget where Turn 3 performs new work and
	// hits the new cap without calling return_result (prose-only FinalReport)
	// must clear Turn 2's stale DoneDetail and Returned=true so callers see
	// Turn 3's fresh FinalText instead of the prior FinalReport synthesis.
	llm4 := &stubLLM{scenarios: []scenarioFn{
		textTurn("turn 3 new work", 10, 10),
		textTurn("turn 3 prose synthesis", 10, 10),
	}}
	res4, err := Resume(context.Background(),
		resumeBuilder(llm4, handle, "app", "user"),
		SessionRef{Handle: handle, AppName: "app", UserID: "user", SessionID: "sess-fr-once"},
		WithReturnTool(ReturnToolConfig{}),
		WithMaxTurns(3),
		WithFinalReport(true),
	)
	if err != nil {
		t.Fatalf("Resume(raised budget prose FinalReport): %v", err)
	}
	if res4.Reason != StopReasonMaxTurns {
		t.Errorf("Resume(prose FinalReport) Reason = %q, want %q", res4.Reason, StopReasonMaxTurns)
	}
	if res4.Returned || res4.DoneDetail != "" {
		t.Errorf("Resume(prose FinalReport) got Returned=%v DoneDetail=%q, want false and empty (must clear prior FinalReport return)", res4.Returned, res4.DoneDetail)
	}
	if res4.FinalText != "turn 3 prose synthesis" {
		t.Errorf("Resume(prose FinalReport) FinalText = %q, want %q", res4.FinalText, "turn 3 prose synthesis")
	}
}

func TestMaxCost_FailedDeferredDoneToolDoesNotAllowExtraModelCall(t *testing.T) {
	t.Parallel()
	pricing := usage.Pricing{InputPerMTok: 1.0}

	t.Run("FinalReport disabled stops on failed return_result without extra model call", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			// Empty result fails return_result handler validation -> never signals doneCh.
			pricedReturnCallTurn(DefaultReturnToolName, "", 2_000_000),
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				t.Error("failed deferred return_result must not allow an extra over-budget model call")
				return nil
			},
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "cost-failed-done-no-fr", &spinCalls),
			"go",
			WithReturnTool(ReturnToolConfig{}),
			WithPricing(pricing),
			WithMaxCost(1.5),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxCost || res.Returned {
			t.Errorf("got Reason=%q Returned=%v, want max_cost + Returned=false", res.Reason, res.Returned)
		}
		if got := atomic.LoadInt32(&llm.calls); got != 1 {
			t.Errorf("model calls = %d, want 1", got)
		}
	})

	t.Run("FinalReport enabled stops failed return_result inside FinalReport without looping", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			pricedReturnCallTurn(DefaultReturnToolName, "", 2_000_000), // over budget, validation fails -> costCapped
			pricedReturnCallTurn(DefaultReturnToolName, "", 100_000),   // FinalReport also fails validation -> must stop immediately
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				t.Error("failed return_result inside FinalReport must not allow a third model call")
				return nil
			},
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "cost-failed-done-with-fr", &spinCalls),
			"go",
			WithReturnTool(ReturnToolConfig{}),
			WithPricing(pricing),
			WithMaxCost(1.5),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxCost || res.Returned {
			t.Errorf("got Reason=%q Returned=%v, want max_cost + Returned=false", res.Reason, res.Returned)
		}
		if got := atomic.LoadInt32(&llm.calls); got != 2 {
			t.Errorf("model calls = %d, want 2", got)
		}
	})
}

func TestSoftBudgetNotice_MidTurnPersistedAcrossResume(t *testing.T) {
	t.Parallel()
	handle, cleanup := openTestEventLog(t)
	t.Cleanup(cleanup)

	var spinCalls atomic.Int32
	buildWithSpin := func(llm *stubLLM) BuildFunc {
		return func(extras []tool.Tool) (*agent.Agent, error) {
			type empty struct{}
			spin, err := functiontool.New(functiontool.Config{Name: "spin", Description: "spin"}, func(_ adkagent.Context, _ empty) (empty, error) {
				spinCalls.Add(1)
				return empty{}, nil
			})
			if err != nil {
				return nil, err
			}
			return agent.New(llm,
				agent.WithName("resume-midsoft"),
				agent.WithAppName("app"),
				agent.WithSession("user", "sess-midsoft"),
				agent.WithEventLog(handle),
				agent.WithTools(append(append([]tool.Tool(nil), extras...), spin)),
				agent.WithInstruction("test"),
			)
		}
	}

	pricing := usage.Pricing{InputPerMTok: 1.0}
	llm1 := &stubLLM{scenarios: []scenarioFn{
		spinCallTurn(850_000), // $0.85 >= 80% -> spin runs, then notice persisted as durable user event
		func(ctx context.Context, req *adkmodel.LLMRequest) []stubResp {
			if n := countRequestTexts(req, "Budget notice:"); n != 1 {
				t.Errorf("call 2 notice count = %d, want 1", n)
			}
			return textCostTurn("turn 1 partial after notice", 50_000)(ctx, req)
		},
	}}
	res1, err := Run(context.Background(),
		buildWithSpin(llm1),
		"investigate",
		WithPricing(pricing),
		WithMaxCost(1.0),
		WithMaxTurns(1),
		WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
	)
	if err != nil {
		t.Fatalf("Run1: %v", err)
	}
	if res1.Reason != StopReasonMaxTurns || res1.Turns != 1 {
		t.Fatalf("Run1 Reason=%q Turns=%d, want max_turns + 1", res1.Reason, res1.Turns)
	}

	// Verify the mid-turn soft notice was durably persisted in the session.
	gotSess, err := handle.Service.Get(context.Background(), &session.GetRequest{
		AppName:   "app",
		UserID:    "user",
		SessionID: "sess-midsoft",
	})
	if err != nil {
		t.Fatalf("Get session: %v", err)
	}
	var persistedNotices int
	for ev := range gotSess.Session.Events().All() {
		if ev != nil && ev.Content != nil && ev.Content.Role == genai.RoleUser {
			for _, p := range ev.Content.Parts {
				if p != nil && strings.Contains(p.Text, "Budget notice:") {
					persistedNotices++
				}
			}
		}
	}
	if persistedNotices != 1 {
		t.Fatalf("persisted user Budget notice events = %d, want 1", persistedNotices)
	}

	// Resuming must keep the persisted mid-turn notice in history (before call
	// 2's assistant reply) without emitting a second notice.
	var noticeIdx, replyIdx int
	noticeIdx, replyIdx = -1, -1
	var resumeNoticeCount int
	llm2 := &stubLLM{scenarios: []scenarioFn{
		func(ctx context.Context, req *adkmodel.LLMRequest) []stubResp {
			resumeNoticeCount = countRequestTexts(req, "Budget notice:")
			for i, c := range req.Contents {
				if c == nil {
					continue
				}
				for _, p := range c.Parts {
					if p == nil {
						continue
					}
					if strings.Contains(p.Text, "Budget notice:") && noticeIdx == -1 {
						noticeIdx = i
					}
					if strings.Contains(p.Text, "turn 1 partial after notice") && replyIdx == -1 {
						replyIdx = i
					}
				}
			}
			return doneCallTurn("done after resume")(ctx, req)
		},
		textTurn("ack", 10, 10),
	}}
	res2, err := Resume(context.Background(),
		resumeBuilder(llm2, handle, "app", "user"),
		SessionRef{Handle: handle, AppName: "app", UserID: "user", SessionID: "sess-midsoft"},
		WithPricing(pricing),
		WithMaxCost(2.0),
		WithMaxTurns(2),
		WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
	)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if res2.Reason != StopReasonCompleted {
		t.Errorf("Resume Reason = %q, want completed", res2.Reason)
	}
	if resumeNoticeCount != 1 {
		t.Errorf("Resume saw %d Budget notice entries, want 1", resumeNoticeCount)
	}
	if noticeIdx == -1 || replyIdx == -1 || noticeIdx >= replyIdx {
		t.Errorf("persisted notice order drifted on Resume: noticeIdx=%d replyIdx=%d", noticeIdx, replyIdx)
	}
}

func TestMaxWallclock_DoesNotHijackNaturalNoToolCompletion(t *testing.T) {
	t.Parallel()
	llm := &stubLLM{scenarios: []scenarioFn{
		textTurn("natural final answer", 10, 10),
		func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			t.Error("redundant FinalReport must not fire on a completed natural no-tool answer")
			return nil
		},
	}}
	// Advance past MaxWallclock right after ADK yields the completed no-tool
	// model event (before evalModelStepBudget runs) so we deterministically
	// exercise the mid-turn wallclock boundary on a natural completion.
	var slept atomic.Bool
	res, err := Run(context.Background(),
		buildAgent(llm, "wall-natural"),
		"answer directly",
		WithStopOnNaturalEnd(),
		WithMaxWallclock(80*time.Millisecond),
		WithFinalReport(true),
		WithProgress(func(_ int, ev *session.Event) {
			if ev != nil && !ev.Partial && ev.Content != nil && ev.Content.Role == genai.RoleModel && slept.CompareAndSwap(false, true) {
				time.Sleep(100 * time.Millisecond)
			}
		}),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Reason != StopReasonCompleted {
		t.Errorf("Reason = %q, want %q", res.Reason, StopReasonCompleted)
	}
	if res.DoneDetail != "natural final answer" {
		t.Errorf("DoneDetail = %q, want %q", res.DoneDetail, "natural final answer")
	}
	if got := atomic.LoadInt32(&llm.calls); got != 1 {
		t.Errorf("model calls = %d, want 1", got)
	}
}

func TestFinalReport_TaskModeNoSchemaProseAndSyntheticStall(t *testing.T) {
	t.Parallel()

	buildTaskNoSchema := func(llm *stubLLM, name string, spinCalls *atomic.Int32) BuildFunc {
		return func(_ []tool.Tool) (*agent.Agent, error) {
			type empty struct{}
			spin, err := functiontool.New(functiontool.Config{Name: "spin", Description: "spin"}, func(_ adkagent.Context, _ empty) (empty, error) {
				spinCalls.Add(1)
				return empty{}, nil
			})
			if err != nil {
				return nil, err
			}
			return agent.New(llm,
				agent.WithName(name),
				agent.WithSession("u-test", "s-"+name),
				agent.WithSubagentMode(agent.SubagentModeTask),
				agent.WithTools([]tool.Tool{spin}),
				agent.WithInstruction("investigate and finish_task"),
			)
		}
	}

	t.Run("prose FinalReport in ModeTask without OutputSchema is not wrapped as stalled", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			spinCallTurn(10),
			textTurn("turn 1 findings", 10, 10),
			textTurn("unwrapped prose final synthesis", 10, 10),
		}}
		res, err := Run(context.Background(),
			buildTaskNoSchema(llm, "task-noschema-prose", &spinCalls),
			"investigate",
			WithMaxTurns(1),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxTurns {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxTurns)
		}
		if agent.Stalled(res.FinalText) || res.FinalText != "unwrapped prose final synthesis" {
			t.Errorf("FinalText = %q, want unwrapped prose final synthesis", res.FinalText)
		}
	})

	t.Run("synthetic FinishOnStall call cannot bypass MaxCost and still grants FinalReport", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			// Plain prose triggers FinishOnStall's synthetic finish_task while crossing MaxCost.
			textCostTurn("partial prose before stall", 2_000_000),
			pricedReturnCallTurn(agent.FinishTaskToolName, "real task synthesis after cost cap", 10_000),
		}}
		res, err := Run(context.Background(),
			buildTaskNoSchema(llm, "task-stall-cost", &spinCalls),
			"investigate",
			WithPricing(usage.Pricing{InputPerMTok: 1.0}),
			WithMaxCost(1.5),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxCost {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxCost)
		}
		if !res.Returned || res.DoneDetail != "real task synthesis after cost cap" {
			t.Errorf("Returned=%v DoneDetail=%q, want real task synthesis after cost cap", res.Returned, res.DoneDetail)
		}
	})

	t.Run("synthetic FinishOnStall call cannot bypass MaxWallclock and still grants FinalReport", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			textTurn("stalled past wallclock", 10, 10),
			pricedReturnCallTurn(agent.FinishTaskToolName, "wallclock task synthesis", 10),
		}}
		var slept atomic.Bool
		res, err := Run(context.Background(),
			buildTaskNoSchema(llm, "task-stall-wall", &spinCalls),
			"investigate",
			WithMaxWallclock(80*time.Millisecond),
			WithFinalReport(true),
			WithProgress(func(_ int, ev *session.Event) {
				if ev != nil && !ev.Partial && ev.Content != nil && ev.Content.Role == genai.RoleModel && slept.CompareAndSwap(false, true) {
					time.Sleep(100 * time.Millisecond)
				}
			}),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonWallclockExceeded {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonWallclockExceeded)
		}
		if !res.Returned || res.DoneDetail != "wallclock task synthesis" {
			t.Errorf("Returned=%v DoneDetail=%q, want wallclock task synthesis", res.Returned, res.DoneDetail)
		}
	})

	t.Run("ModeTask wallclock expiry during workflow emitUp still grants FinalReport", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			spinCallTurn(10),
			func(ctx context.Context, _ *adkmodel.LLMRequest) []stubResp {
				<-ctx.Done() // wallclockCtx expires before workflow emitUp
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content:      genai.NewContentFromText("late reply", genai.RoleModel),
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
				}}}
			},
			pricedReturnCallTurn(agent.FinishTaskToolName, "emitup wallclock synthesis", 10),
		}}
		res, err := Run(context.Background(),
			buildTaskNoSchema(llm, "task-emitup-wall", &spinCalls),
			"investigate",
			WithMaxWallclock(80*time.Millisecond),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonWallclockExceeded {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonWallclockExceeded)
		}
		if !res.Returned || res.DoneDetail != "emitup wallclock synthesis" {
			t.Errorf("Returned=%v DoneDetail=%q, want emitup wallclock synthesis", res.Returned, res.DoneDetail)
		}
	})
}

func TestFinalReport_FailedStreamingPartialDoesNotOverwritePriorFinalText(t *testing.T) {
	t.Parallel()
	var spinCalls atomic.Int32
	llm := &stubLLM{scenarios: []scenarioFn{
		spinCallTurn(10),
		textTurn("verified root cause: OOM in auth", 10, 10),
		func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			return []stubResp{
				{resp: &adkmodel.LLMResponse{
					Content: genai.NewContentFromText("half-writ", genai.RoleModel),
					Partial: true,
				}},
				{err: errors.New("stream reset mid-synthesis")},
			}
		},
	}}
	res, err := Run(context.Background(),
		buildSpinAgent(llm, "fr-partial-err", &spinCalls),
		"diagnose",
		WithMaxTurns(1),
		WithFinalReport(true),
	)
	if err != nil {
		t.Fatalf("Run err = %v, want nil fallback", err)
	}
	if res.Reason != StopReasonMaxTurns {
		t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxTurns)
	}
	if res.FinalText != "verified root cause: OOM in auth" {
		t.Errorf("FinalText = %q, want prior consolidated text preserved (not partial %q)", res.FinalText, "half-writ")
	}
}

func TestSoftBudgetNotice_RetryTurnDoesNotDuplicateBetweenTurnNotice(t *testing.T) {
	t.Parallel()
	var retryNoticeCount int
	attempt := 0
	llm := &stubLLM{scenarios: []scenarioFn{
		textTurn("turn 1", 10, 10),
		textTurn("turn 2", 10, 10),
		// Turn 3 attempt 1: receives between-turn notice (2 turns remaining), fails transiently.
		func(_ context.Context, req *adkmodel.LLMRequest) []stubResp {
			attempt++
			if n := countRequestTexts(req, "Budget notice:"); n != 1 {
				t.Errorf("turn 3 attempt 1 notice count = %d, want 1", n)
			}
			return []stubResp{{err: errors.New("transient 503")}}
		},
		// Turn 3 retry: base prompt must NOT have a second Budget notice appended.
		func(ctx context.Context, req *adkmodel.LLMRequest) []stubResp {
			attempt++
			retryNoticeCount = countRequestTexts(req, "Budget notice:")
			if len(req.Contents) > 0 {
				last := req.Contents[len(req.Contents)-1]
				for _, p := range last.Parts {
					if p != nil && strings.Contains(p.Text, "Budget notice:") {
						t.Errorf("retry prompt duplicated Budget notice: %q", p.Text)
					}
				}
			}
			return doneCallTurn("done on retry")(ctx, req)
		},
		textTurn("ack", 10, 10),
	}}
	var retried bool
	res, err := Run(context.Background(),
		buildAgent(llm, "retry-soft-nodup"),
		"go",
		WithMaxTurns(4),
		WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
		WithRetryPolicy(func(_ error, _ int) RetryDecision {
			if !retried {
				retried = true
				return RetryTurn
			}
			return AbortRun
		}),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Reason != StopReasonCompleted {
		t.Errorf("Reason = %q, want completed", res.Reason)
	}
	if attempt != 2 || retryNoticeCount != 1 {
		t.Errorf("attempt=%d retryNoticeCount=%d, want 2 and 1", attempt, retryNoticeCount)
	}
}

func TestSoftBudgetNotice_SplitTurnPreservesPass1FindingsAndAllowsFinalReport(t *testing.T) {
	t.Parallel()
	pricing := usage.Pricing{InputPerMTok: 1.0}

	pass1FindingAndSpin := func() scenarioFn {
		return func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			return []stubResp{{resp: &adkmodel.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						{Text: "root cause: pod auth-0 OOMKilled"},
						{FunctionCall: &genai.FunctionCall{Name: "spin", Args: map[string]any{}}},
					},
				},
				TurnComplete: true,
				FinishReason: genai.FinishReasonStop,
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount: 850_000, // 85% of $1.00 -> triggers mid-turn soft notice
					TotalTokenCount:  850_000,
				},
			}}}
		}
	}

	t.Run("pass 2 brief acknowledgment preserves pass 1 finding", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			pass1FindingAndSpin(),
			textCostTurn("I need more time", 10_000),
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "split-preserve-finding", &spinCalls),
			"investigate",
			WithPricing(pricing),
			WithMaxCost(1.0),
			WithMaxTurns(1),
			WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxTurns {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxTurns)
		}
		if !strings.Contains(res.FinalText, "root cause: pod auth-0 OOMKilled") {
			t.Errorf("FinalText = %q, lost pass 1 finding", res.FinalText)
		}
		if !strings.Contains(res.FinalText, "I need more time") {
			t.Errorf("FinalText = %q, missing pass 2 response", res.FinalText)
		}
	})

	t.Run("genuine FinalReport still replaces combined split-turn text", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			pass1FindingAndSpin(),
			textCostTurn("I need more time", 10_000),
			textCostTurn("Final synthesized report with evidence.", 10_000),
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "split-final-report-wins", &spinCalls),
			"investigate",
			WithPricing(pricing),
			WithMaxCost(1.0),
			WithMaxTurns(1),
			WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxTurns {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxTurns)
		}
		if res.FinalText != "Final synthesized report with evidence." {
			t.Errorf("FinalText = %q, want FinalReport text to replace split-turn text", res.FinalText)
		}
	})

	t.Run("pass 2 failed stream partial does not corrupt pass 1 consolidated finding", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			pass1FindingAndSpin(),
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{
					{resp: &adkmodel.LLMResponse{
						Content: genai.NewContentFromText("half-ack", genai.RoleModel),
						Partial: true,
					}},
					{err: errors.New("stream reset on pass 2")},
				}
			},
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "split-partial-err", &spinCalls),
			"investigate",
			WithPricing(pricing),
			WithMaxCost(1.0),
			WithMaxTurns(1),
			WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
		)
		if err == nil {
			t.Fatal("expected stream error from pass 2")
		}
		if res.FinalText != "root cause: pod auth-0 OOMKilled" {
			t.Errorf("FinalText = %q, want consolidated pass 1 finding preserved", res.FinalText)
		}
	})
}

func TestSoftBudgetNotice_ResumeWithNoticesDisabledPreservesEmittedFlag(t *testing.T) {
	t.Parallel()
	handle, cleanup := openTestEventLog(t)
	t.Cleanup(cleanup)

	// Run 1: emits soft notice on turn 2 (2 turns max -> 1 turn remaining).
	llm1 := &stubLLM{scenarios: []scenarioFn{
		textTurn("turn 1", 10, 10),
		textTurn("turn 2", 10, 10),
	}}
	res1, err := Run(context.Background(),
		func(extras []tool.Tool) (*agent.Agent, error) {
			return agent.New(llm1,
				agent.WithName("resume-preserve-flag"),
				agent.WithAppName("app"),
				agent.WithSession("user", "sess-preserve-flag"),
				agent.WithEventLog(handle),
				agent.WithTools(extras),
				agent.WithInstruction("test"),
			)
		},
		"go",
		WithMaxTurns(2),
		WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
	)
	if err != nil || res1.Reason != StopReasonMaxTurns {
		t.Fatalf("Run1 err=%v Reason=%q, want nil + max_turns", err, res1.Reason)
	}

	// Resume 1: both FinalReport and SoftBudgetNotice disabled (bc == nil).
	// Checkpoint written here must preserve SoftNoticeEmitted=true.
	llm2 := &stubLLM{scenarios: []scenarioFn{
		textTurn("turn 3 without bc", 10, 10),
	}}
	res2, err := Resume(context.Background(),
		resumeBuilder(llm2, handle, "app", "user"),
		SessionRef{Handle: handle, AppName: "app", UserID: "user", SessionID: "sess-preserve-flag"},
		WithMaxTurns(3),
	)
	if err != nil || res2.Reason != StopReasonMaxTurns {
		t.Fatalf("Resume1 err=%v Reason=%q, want nil + max_turns", err, res2.Reason)
	}

	// Resume 2: re-enables SoftBudgetNotice within final 2 turns; must NOT
	// append a second notice.
	var turn4SawNewNotice bool
	llm3 := &stubLLM{scenarios: []scenarioFn{
		func(ctx context.Context, req *adkmodel.LLMRequest) []stubResp {
			if len(req.Contents) > 0 {
				last := req.Contents[len(req.Contents)-1]
				for _, p := range last.Parts {
					if p != nil && strings.Contains(p.Text, "Budget notice:") {
						turn4SawNewNotice = true
					}
				}
			}
			return doneCallTurn("done on turn 4")(ctx, req)
		},
		textTurn("ack", 10, 10),
	}}
	res3, err := Resume(context.Background(),
		resumeBuilder(llm3, handle, "app", "user"),
		SessionRef{Handle: handle, AppName: "app", UserID: "user", SessionID: "sess-preserve-flag"},
		WithMaxTurns(4),
		WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
	)
	if err != nil || res3.Reason != StopReasonCompleted {
		t.Fatalf("Resume2 err=%v Reason=%q, want nil + completed", err, res3.Reason)
	}
	if turn4SawNewNotice {
		t.Error("Resume2 emitted a duplicate soft budget notice after intermediate Resume with notices disabled cleared SoftNoticeEmitted")
	}
}

func TestPerTurnTimeout_NotMisclassifiedAsWallclockWhenWallclockAlsoExpires(t *testing.T) {
	t.Parallel()
	llm := &stubLLM{scenarios: []scenarioFn{
		func(ctx context.Context, _ *adkmodel.LLMRequest) []stubResp {
			// Wait for the earlier per-turn timeout (40ms) to cancel ctx, then
			// sleep past maxWallclock (80ms) before returning ctx.Err().
			<-ctx.Done()
			time.Sleep(70 * time.Millisecond)
			return []stubResp{{err: ctx.Err()}}
		},
		func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			t.Error("per-turn timeout must not be reclassified as wallclock_exceeded or trigger FinalReport")
			return nil
		},
	}}
	res, err := Run(context.Background(),
		buildAgent(llm, "per-turn-not-wallclock"),
		"go",
		WithPerTurnTimeout(40*time.Millisecond),
		WithMaxWallclock(80*time.Millisecond),
		WithFinalReport(true),
	)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if res.Reason != StopReasonRetryAborted {
		t.Errorf("Reason = %q, want %q (not wallclock_exceeded)", res.Reason, StopReasonRetryAborted)
	}
	if got := atomic.LoadInt32(&llm.calls); got != 1 {
		t.Errorf("model calls = %d, want 1", got)
	}
}

func TestMaxCost_StopOnNaturalEndDoesNotRunRedundantFinalReportOnFinishedAnswer(t *testing.T) {
	t.Parallel()
	pricing := usage.Pricing{InputPerMTok: 1.0}

	t.Run("final no-tool prose answer crossing MaxCost preserves answer without redundant FinalReport", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			spinCallTurn(400_000), // $0.40 < $1.00
			textCostTurn("root cause: memory leak in worker pool", 800_000), // $1.20 >= $1.00, no tools -> finished answer
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				t.Error("redundant FinalReport must not run after a finished natural answer")
				return nil
			},
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "cost-natural-end", &spinCalls),
			"diagnose",
			WithStopOnNaturalEnd(),
			WithPricing(pricing),
			WithMaxCost(1.0),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxCost {
			t.Errorf("Reason = %q, want honest %q (#729)", res.Reason, StopReasonMaxCost)
		}
		if res.FinalText != "root cause: memory leak in worker pool" {
			t.Errorf("FinalText = %q, want original finished answer preserved", res.FinalText)
		}
		if got := atomic.LoadInt32(&llm.calls); got != 2 {
			t.Errorf("model calls = %d, want 2 (no redundant FinalReport call)", got)
		}
	})

	t.Run("thought-only no-tool response crossing MaxCost still trips cost cap", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			spinCallTurn(400_000), // $0.40
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{{Text: "internal thinking only", Thought: true}},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount: 800_000, // $1.20 >= $1.00
						TotalTokenCount:  800_000,
					},
				}}}
			},
			textCostTurn("synthesized final answer", 10_000),
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "cost-thought-only", &spinCalls),
			"diagnose",
			WithStopOnNaturalEnd(),
			WithPricing(pricing),
			WithMaxCost(1.0),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxCost {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxCost)
		}
		if res.FinalText != "synthesized final answer" {
			t.Errorf("FinalText = %q, want %q", res.FinalText, "synthesized final answer")
		}
	})

	t.Run("earlier narration plus thought-only over-budget response still triggers FinalReport", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			// Step 1 emits visible narration AND calls spin (sawConsolidatedText=true, text non-empty).
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{Text: "Let me inspect the cluster first."},
							{FunctionCall: &genai.FunctionCall{ID: "fc-spin-narr", Name: "spin", Args: map[string]any{}}},
						},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount: 400_000, // $0.40
						TotalTokenCount:  400_000,
					},
				}}}
			},
			// Step 2 emits only internal thinking (no visible text, no tool call) and crosses MaxCost.
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{{Text: "hidden reasoning only", Thought: true}},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount: 800_000, // $1.20 >= $1.00
						TotalTokenCount:  800_000,
					},
				}}}
			},
			textCostTurn("synthesized after thought-only cap", 10_000),
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "cost-narr-thought", &spinCalls),
			"diagnose",
			WithStopOnNaturalEnd(),
			WithPricing(pricing),
			WithMaxCost(1.0),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxCost {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxCost)
		}
		if res.FinalText != "synthesized after thought-only cap" {
			t.Errorf("FinalText = %q, want %q", res.FinalText, "synthesized after thought-only cap")
		}
		if got := atomic.LoadInt32(&llm.calls); got != 3 {
			t.Errorf("model calls = %d, want 3 (FinalReport must not be suppressed by earlier narration)", got)
		}
	})

	t.Run("turn 2 no-tool finished answer crossing MaxCost replaces turn 1 tool narration without redundant FinalReport", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			// Turn 1: narration + spin tool call, then empty finish so Turn 1 ends cleanly with usedTools=true, haveSubstantive=true.
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{Text: "Let me check the worker pool."},
							{FunctionCall: &genai.FunctionCall{ID: "fc-spin-t1", Name: "spin", Args: map[string]any{}}},
						},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount: 400_000, // $0.40
						TotalTokenCount:  400_000,
					},
				}}}
			},
			// Turn 1 step 2 calls schedule_next_turn so outer Turn 1 ends with haveSubstantive=true and advances to Turn 2.
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{FunctionCall: &genai.FunctionCall{ID: "fc-sched-t1", Name: "schedule_next_turn", Args: map[string]any{"wake_in_sec": 1, "next_prompt": "continue"}}},
						},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount: 100_000, // $0.50
						TotalTokenCount:  100_000,
					},
				}}}
			},
			textCostTurn("continuing on next turn", 10_000),
			// Turn 2: no-tool finished answer crossing MaxCost ($0.51 + $0.60 = $1.11 >= $1.00).
			textCostTurn("root cause: memory leak in worker pool", 600_000),
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				t.Error("unexpected redundant FinalReport call after finished no-tool answer")
				return nil
			},
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "cost-t2-natural", &spinCalls),
			"diagnose",
			WithMaxTurns(3),
			WithScheduler(&recordingScheduler{}),
			WithStopOnNaturalEnd(),
			WithPricing(pricing),
			WithMaxCost(1.0),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxCost {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxCost)
		}
		if res.FinalText != "root cause: memory leak in worker pool" {
			t.Errorf("FinalText = %q, want finished Turn 2 answer (not Turn 1 narration)", res.FinalText)
		}
		if got := atomic.LoadInt32(&llm.calls); got != 4 {
			t.Errorf("model calls = %d, want 4 (no redundant FinalReport)", got)
		}
	})
}

func TestSoftBudgetNotice_DoesNotBreakBeforeDurableApprovalPark(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()

	var execCount atomic.Int32
	mutateTool := newTestAutonomousMutateTool(t, &execCount)
	gate := permissions.New(permissions.Options{Mode: permissions.ModeAsk})

	llm := &stubLLM{scenarios: []scenarioFn{
		func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			return []stubResp{{
				resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{FunctionCall: &genai.FunctionCall{
								ID:   "fc-mut-soft",
								Name: "mutate_cluster",
								Args: map[string]any{"target": "prod"},
							}},
						},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount: 850_000, // 85% of $1.00 -> would arm softNoticeBreak
						TotalTokenCount:  850_000,
					},
				},
			}}
		},
		func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			t.Error("soft-notice pass 2 must not run when tool requested durable approval")
			return nil
		},
	}}

	res, err := Run(context.Background(), func(extras []tool.Tool) (*agent.Agent, error) {
		return buildApprovalTestAgent(t, llm, h, gate, mutateTool, "app", "u", "soft-approval-park", extras)
	}, "mutate prod",
		WithReturnTool(ReturnToolConfig{}),
		WithPermissionsGate(gate),
		WithDurableWriteGate(),
		WithPricing(usage.Pricing{InputPerMTok: 1.0}),
		WithMaxCost(1.0),
		WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Reason != StopReasonDeferred || !res.AwaitingApproval {
		t.Fatalf("got Reason=%q AwaitingApproval=%v, want deferred + AwaitingApproval=true", res.Reason, res.AwaitingApproval)
	}
	if execCount.Load() != 0 {
		t.Errorf("mutate_cluster executed %d times before approval, want 0", execCount.Load())
	}
	if got := atomic.LoadInt32(&llm.calls); got != 1 {
		t.Errorf("model calls = %d, want 1", got)
	}
	sessResp, err := h.Service.Get(context.Background(), &session.GetRequest{
		AppName:   "app",
		UserID:    "u",
		SessionID: "soft-approval-park",
	})
	if err != nil {
		t.Fatalf("Get session: %v", err)
	}
	if parks := eventlog.ScanPendingParks(sessResp.Session.Events()); len(parks) == 0 {
		t.Fatal("expected durable confirmation park persisted in session events; softNoticeBreak broke before toolConfirmationEvent")
	}
}

func TestMaxCost_NaturalAnswerPreservesSplitTurnAndKeepFinalText(t *testing.T) {
	t.Parallel()
	pricing := usage.Pricing{InputPerMTok: 1.0}

	buildSpinAgent := func(llm *stubLLM, name string, spinCalls *atomic.Int32) BuildFunc {
		return func(extras []tool.Tool) (*agent.Agent, error) {
			type empty struct{}
			spin, err := functiontool.New(functiontool.Config{Name: "spin", Description: "spin"}, func(_ adkagent.Context, _ empty) (empty, error) {
				spinCalls.Add(1)
				return empty{}, nil
			})
			if err != nil {
				return nil, err
			}
			tools := append([]tool.Tool{spin}, extras...)
			return agent.New(llm,
				agent.WithName(name),
				agent.WithSession("u-test", "s-"+name),
				agent.WithTools(tools),
				agent.WithInstruction("investigate and answer"),
			)
		}
	}

	t.Run("mid-turn soft-notice split preserves pass-1 findings when pass 2 crosses MaxCost", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			// Pass 1 emits substantive findings + calls spin at 85% of $1.00,
			// triggering the mid-turn soft wrap-up notice split.
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{Text: "Finding: worker pool leaks goroutines in worker.go:42."},
							{FunctionCall: &genai.FunctionCall{ID: "fc-spin-split", Name: "spin", Args: map[string]any{}}},
						},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount: 850_000, // $0.85 >= 80% of $1.00
						TotalTokenCount:  850_000,
					},
				}}}
			},
			// Pass 2 acknowledges the wrap-up notice with no tools and crosses MaxCost ($1.05 >= $1.00).
			textCostTurn("Understood, wrapping up.", 200_000),
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				t.Error("unexpected redundant FinalReport call after split-turn natural wrap-up")
				return nil
			},
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "cost-split-preserve", &spinCalls),
			"diagnose",
			WithStopOnNaturalEnd(),
			WithPricing(pricing),
			WithMaxCost(1.0),
			WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxCost {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxCost)
		}
		if !strings.Contains(res.FinalText, "Finding: worker pool leaks goroutines in worker.go:42.") {
			t.Errorf("FinalText = %q, want pass-1 findings preserved", res.FinalText)
		}
		if !strings.Contains(res.FinalText, "Understood, wrapping up.") {
			t.Errorf("FinalText = %q, want merged pass-2 reply preserved", res.FinalText)
		}
		if got := atomic.LoadInt32(&llm.calls); got != 2 {
			t.Errorf("model calls = %d, want 2 (pass 1 + pass 2, no redundant FinalReport)", got)
		}
	})

	t.Run("FinalReport disabled preserves keepFinalText gating on over-budget tool-less turn 2", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			// Turn 1 uses spin and records substantive findings, then schedules Turn 2.
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{Text: "Substantive finding from turn 1 tool run."},
							{FunctionCall: &genai.FunctionCall{ID: "fc-spin-nof", Name: "spin", Args: map[string]any{}}},
						},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount: 400_000, // $0.40
						TotalTokenCount:  400_000,
					},
				}}}
			},
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{FunctionCall: &genai.FunctionCall{ID: "fc-sched-nof", Name: "schedule_next_turn", Args: map[string]any{"wake_in_sec": 1, "next_prompt": "continue"}}},
						},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount: 100_000, // $0.50
						TotalTokenCount:  100_000,
					},
				}}}
			},
			textCostTurn("Scheduled follow-up.", 10_000),
			// Turn 2 emits a tool-less sign-off crossing MaxCost; with FinalReport disabled,
			// #731 keepFinalText/haveSubstantive must keep Turn 1's substantive text.
			textCostTurn("Standing by.", 600_000),
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "cost-no-fr-keep", &spinCalls),
			"diagnose",
			WithMaxTurns(3),
			WithScheduler(&recordingScheduler{}),
			WithStopOnNaturalEnd(),
			WithPricing(pricing),
			WithMaxCost(1.0),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonMaxCost {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxCost)
		}
		if !strings.Contains(res.FinalText, "Substantive finding from turn 1 tool run.") {
			t.Errorf("FinalText = %q, want Turn 1 substantive text retained when FinalReport is disabled", res.FinalText)
		}
		if strings.Contains(res.FinalText, "Standing by.") {
			t.Errorf("FinalText = %q, should not be overwritten by tool-less Turn 2 sign-off when FinalReport is disabled", res.FinalText)
		}
	})
}

func TestMaxWallclock_TrailingTeardownRequiresLastModelVisibleText(t *testing.T) {
	t.Parallel()

	buildSpinAgent := func(llm *stubLLM, name string, spinCalls *atomic.Int32) BuildFunc {
		return func(extras []tool.Tool) (*agent.Agent, error) {
			type empty struct{}
			spin, err := functiontool.New(functiontool.Config{Name: "spin", Description: "spin"}, func(_ adkagent.Context, _ empty) (empty, error) {
				spinCalls.Add(1)
				return empty{}, nil
			})
			if err != nil {
				return nil, err
			}
			tools := append([]tool.Tool{spin}, extras...)
			return agent.New(llm,
				agent.WithName(name),
				agent.WithSession("u-test", "s-"+name),
				agent.WithTools(tools),
				agent.WithInstruction("investigate and answer"),
			)
		}
	}

	t.Run("earlier narration plus thought-only last response triggers FinalReport on teardown deadline", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			// Step 1 emits visible narration + calls spin (sawConsolidatedText=true).
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{Text: "Let me inspect the cluster first."},
							{FunctionCall: &genai.FunctionCall{ID: "fc-spin-wt", Name: "spin", Args: map[string]any{}}},
						},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
				}}}
			},
			// Step 2 emits only hidden thinking (no visible text, no tools), then stalls
			// during trailing teardown until MaxWallclock cancels turnCtx with errWallclockExpired.
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{
					{resp: &adkmodel.LLMResponse{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{{Text: "hidden reasoning only", Thought: true}},
						},
						TurnComplete: true,
						FinishReason: genai.FinishReasonStop,
					}},
					{delay: 250 * time.Millisecond},
				}
			},
			textTurn("synthesized after wallclock thought-only", 10, 10),
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "wall-narr-thought", &spinCalls),
			"diagnose",
			WithStopOnNaturalEnd(),
			WithMaxWallclock(60*time.Millisecond),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonWallclockExceeded {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonWallclockExceeded)
		}
		if res.FinalText != "synthesized after wallclock thought-only" {
			t.Errorf("FinalText = %q, want %q", res.FinalText, "synthesized after wallclock thought-only")
		}
		if got := atomic.LoadInt32(&llm.calls); got != 3 {
			t.Errorf("model calls = %d, want 3 (FinalReport must run when last response has no visible text)", got)
		}
	})

	t.Run("completed visible last response survives teardown deadline without redundant FinalReport", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{
					{resp: &adkmodel.LLMResponse{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{{Text: "final visible answer"}},
						},
						TurnComplete: true,
						FinishReason: genai.FinishReasonStop,
					}},
					{delay: 250 * time.Millisecond},
				}
			},
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				t.Error("redundant FinalReport must not fire after visible natural answer")
				return nil
			},
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "wall-vis-teardown", &spinCalls),
			"diagnose",
			WithStopOnNaturalEnd(),
			WithMaxWallclock(60*time.Millisecond),
			WithFinalReport(true),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonCompleted {
			t.Errorf("Reason = %q, want %q", res.Reason, StopReasonCompleted)
		}
		if res.DoneDetail != "final visible answer" {
			t.Errorf("DoneDetail = %q, want %q", res.DoneDetail, "final visible answer")
		}
		if got := atomic.LoadInt32(&llm.calls); got != 1 {
			t.Errorf("model calls = %d, want 1", got)
		}
	})
}

func TestSoftBudgetNotice_DoesNotDiscardPass1ReturnOrSchedule(t *testing.T) {
	t.Parallel()
	pricing := usage.Pricing{InputPerMTok: 1.0}

	buildSpinAgent := func(llm *stubLLM, name string, spinCalls *atomic.Int32) BuildFunc {
		return func(extras []tool.Tool) (*agent.Agent, error) {
			type empty struct{}
			spin, err := functiontool.New(functiontool.Config{Name: "spin", Description: "spin"}, func(_ adkagent.Context, _ empty) (empty, error) {
				spinCalls.Add(1)
				return empty{}, nil
			})
			if err != nil {
				return nil, err
			}
			tools := append([]tool.Tool{spin}, extras...)
			return agent.New(llm,
				agent.WithName(name),
				agent.WithSession("u-test", "s-"+name),
				agent.WithTools(tools),
				agent.WithInstruction("investigate and return"),
			)
		}
	}

	t.Run("preserves pass-1 return_result when later step triggers softNoticeBreak", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		llm := &stubLLM{scenarios: []scenarioFn{
			// Step 1 calls return_result (pushes onto doneCh); ADK continues after FunctionResponse.
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							ID:   "fc-ret-p1",
							Name: "return_result",
							Args: map[string]any{"result": "pass-1 final findings"},
						}}},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount: 200_000, // $0.20
						TotalTokenCount:  200_000,
					},
				}}}
			},
			// Step 2 calls spin pushing cumulative spend to $0.85 (>= 80% of $1.00), arming softNoticeBreak.
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							ID:   "fc-spin-p1",
							Name: "spin",
							Args: map[string]any{},
						}}},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount: 650_000, // $0.85 cumulative
						TotalTokenCount:  650_000,
					},
				}}}
			},
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				t.Error("pass 2 soft-notice split must not run after pass 1 already signaled return_result")
				return nil
			},
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "soft-preserve-return", &spinCalls),
			"diagnose",
			WithReturnTool(ReturnToolConfig{}),
			WithPricing(pricing),
			WithMaxCost(1.0),
			WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonCompleted || !res.Returned {
			t.Fatalf("got Reason=%q Returned=%v, want completed + Returned=true", res.Reason, res.Returned)
		}
		if res.DoneDetail != "pass-1 final findings" {
			t.Errorf("DoneDetail = %q, want %q", res.DoneDetail, "pass-1 final findings")
		}
		if got := atomic.LoadInt32(&llm.calls); got != 2 {
			t.Errorf("model calls = %d, want 2", got)
		}
	})

	t.Run("preserves pass-1 schedule_next_turn when later step triggers softNoticeBreak", func(t *testing.T) {
		t.Parallel()
		var spinCalls atomic.Int32
		sched := &recordingScheduler{}
		var turn2Prompt string
		llm := &stubLLM{scenarios: []scenarioFn{
			// Step 1 calls schedule_next_turn (pushes onto scheduleCh).
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							ID:   "fc-sched-p1",
							Name: "schedule_next_turn",
							Args: map[string]any{"wake_in_sec": 1, "next_prompt": "scheduled check"},
						}}},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount: 200_000, // $0.20
						TotalTokenCount:  200_000,
					},
				}}}
			},
			// Step 2 calls spin pushing cumulative spend to $0.85 (>= 80% of $1.00).
			func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							ID:   "fc-spin-sched",
							Name: "spin",
							Args: map[string]any{},
						}}},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount: 650_000, // $0.85 cumulative
						TotalTokenCount:  650_000,
					},
				}}}
			},
			// Turn 2 runs after the scheduled wake and should receive the between-turn soft wrap-up notice.
			func(_ context.Context, req *adkmodel.LLMRequest) []stubResp {
				if req != nil && len(req.Contents) > 0 {
					last := req.Contents[len(req.Contents)-1]
					for _, p := range last.Parts {
						if p != nil && p.Text != "" {
							turn2Prompt += p.Text
						}
					}
				}
				return []stubResp{{resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							ID:   "fc-ret-t2",
							Name: "return_result",
							Args: map[string]any{"result": "done on turn 2"},
						}}},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount: 50_000, // $0.90 cumulative
						TotalTokenCount:  50_000,
					},
				}}}
			},
			textCostTurn("all done", 10_000),
		}}
		res, err := Run(context.Background(),
			buildSpinAgent(llm, "soft-preserve-schedule", &spinCalls),
			"diagnose",
			WithMaxTurns(3),
			WithReturnTool(ReturnToolConfig{}),
			WithScheduler(sched),
			WithPricing(pricing),
			WithMaxCost(1.0),
			WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
		)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if res.Reason != StopReasonCompleted || !res.Returned {
			t.Fatalf("got Reason=%q Returned=%v, want completed + Returned=true", res.Reason, res.Returned)
		}
		if res.DoneDetail != "done on turn 2" {
			t.Errorf("DoneDetail = %q, want %q", res.DoneDetail, "done on turn 2")
		}
		sched.mu.Lock()
		schedCount := len(sched.calls)
		sched.mu.Unlock()
		if schedCount != 1 {
			t.Errorf("scheduled wakes = %d, want 1 (pass-1 schedule_next_turn must not be discarded)", schedCount)
		}
		if !strings.Contains(turn2Prompt, "scheduled check") {
			t.Errorf("turn 2 prompt = %q, want scheduled next_prompt preserved", turn2Prompt)
		}
	})
}

func TestMaxWallclock_DeferredReturnResultStillBanksPastDeadline(t *testing.T) {
	t.Parallel()
	llm := &stubLLM{scenarios: []scenarioFn{
		pricedReturnCallTurn(DefaultReturnToolName, "banked at wallclock boundary", 10),
		func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			t.Error("model must not be called again after deferred return_result succeeds")
			return nil
		},
	}}
	cfg := defaultAutoConfig()
	cfg.maxWallclock = 50 * time.Millisecond
	cfg.returnTool = &ReturnToolConfig{}
	cfg.finalReport = true
	doneCh := make(chan string, 1)
	extras, _, err := buildLifecycleTools(&cfg, "test", doneCh)
	if err != nil {
		t.Fatalf("buildLifecycleTools: %v", err)
	}
	a, err := buildAgent(llm, "wall-deferred-return")(extras)
	if err != nil {
		t.Fatalf("buildAgent: %v", err)
	}
	// Pass startedAt in the past so evalModelStepBudget hits the MaxWallclock
	// deferredForDone path and lets return_result run and bank DoneDetail
	// without issuing a second model call.
	res, err := runOneTurn(context.Background(), a, "finish", doneCh, nil, &cfg, 1, 0, nil, time.Now().Add(-time.Second))
	if err != nil {
		t.Fatalf("runOneTurn: %v", err)
	}
	if !res.doneSignaled || res.doneDetail != "banked at wallclock boundary" {
		t.Fatalf("got doneSignaled=%v doneDetail=%q, want true + %q", res.doneSignaled, res.doneDetail, "banked at wallclock boundary")
	}
	if got := atomic.LoadInt32(&llm.calls); got != 1 {
		t.Errorf("model calls = %d, want 1", got)
	}
}

// TestSoftBudgetNotice_PerTurnTimeoutBetweenPassesPreservesNoticeLatch proves
// that if perTurnTimeout expires between pass 1 (softNoticeBreak) and pass 2
// in executeTurn, executeTurn returns turnCtx.Err() without consuming the
// one-shot soft budget notice latch so a retried/skipped next turn still
// receives the wrap-up notice (#1304).
func TestSoftBudgetNotice_PerTurnTimeoutBetweenPassesPreservesNoticeLatch(t *testing.T) {
	t.Parallel()
	const perTurn = 60 * time.Millisecond
	pricing := usage.Pricing{InputPerMTok: 10.0} // 85,000 tokens = $0.85 (>= 80% of $1.00)
	var sawNoticeOnTurn2 atomic.Bool
	var spinCalls atomic.Int32
	build := func(extras []tool.Tool) (*agent.Agent, error) {
		type empty struct{}
		slowSpin, err := functiontool.New(functiontool.Config{Name: "spin", Description: "slow spin"}, func(_ adkagent.Context, _ empty) (empty, error) {
			if spinCalls.Add(1) == 1 {
				// Sleep past perTurnTimeout so turnCtx expires before pass 2 starts.
				time.Sleep(perTurn + 30*time.Millisecond)
			}
			return empty{}, nil
		})
		if err != nil {
			return nil, err
		}
		all := append([]tool.Tool{slowSpin}, extras...)
		llm := &stubLLM{scenarios: []scenarioFn{
			// Turn 1 pass 1: crosses 80% ($0.85/$1.00) and invokes slowSpin.
			spinCallTurn(85_000),
			// Turn 2 (after RetryPolicy skips/retries the timed-out turn 1):
			// must still receive the soft budget notice in the user prompt!
			func(_ context.Context, req *adkmodel.LLMRequest) []stubResp {
				for _, c := range req.Contents {
					for _, p := range c.Parts {
						if p != nil && strings.Contains(p.Text, "cost budget") && strings.Contains(p.Text, "remaining") {
							sawNoticeOnTurn2.Store(true)
						}
					}
				}
				return pricedReturnCallTurn(DefaultReturnToolName, "wrapped cleanly on turn 2", 1_000)(context.Background(), req)
			},
			textCostTurn("all done", 1_000),
		}}
		return agent.New(llm,
			agent.WithName("soft-perturn-timeout"),
			agent.WithSession("u-test", "s-soft-perturn-timeout"),
			agent.WithMode(agent.ModeAutonomous),
			agent.WithTools(all),
			agent.WithInstruction("investigate"),
		)
	}

	res, err := Run(context.Background(), build, "diagnose",
		WithMaxTurns(3),
		WithReturnTool(ReturnToolConfig{}),
		WithPricing(pricing),
		WithMaxCost(1.0),
		WithPerTurnTimeout(perTurn),
		WithSoftBudgetNotice(DefaultSoftBudgetThreshold),
		WithRetryPolicy(func(err error, _ int) RetryDecision {
			if errors.Is(err, context.DeadlineExceeded) {
				return SkipTurn
			}
			return AbortRun
		}),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Reason != StopReasonCompleted || !res.Returned {
		t.Fatalf("got Reason=%q Returned=%v, want completed + Returned=true", res.Reason, res.Returned)
	}
	if !sawNoticeOnTurn2.Load() {
		t.Fatalf("turn 2 did not receive the soft budget notice after turn 1 perTurnTimeout expired before pass 2")
	}
}
