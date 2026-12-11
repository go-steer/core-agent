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
	"fmt"
	"iter"
	"math"
	"sync"
	"testing"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/approver"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

type servedVersionLLM struct {
	mu           sync.Mutex
	requested    string
	servedPerReq []string
	text         string
	inTokens     int32
	outTokens    int32
	calls        int
}

func (m *servedVersionLLM) Name() string { return m.requested }

func (m *servedVersionLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	m.mu.Lock()
	idx := m.calls
	m.calls++
	var served string
	if idx < len(m.servedPerReq) {
		served = m.servedPerReq[idx]
	} else if len(m.servedPerReq) > 0 {
		served = m.servedPerReq[len(m.servedPerReq)-1]
	}
	text := m.text
	if text == "" {
		text = "ok"
	}
	inTok, outTok := m.inTokens, m.outTokens
	m.mu.Unlock()

	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{
			Content:      genai.NewContentFromText(text, genai.RoleModel),
			ModelVersion: served,
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     inTok,
				CandidatesTokenCount: outTok,
				TotalTokenCount:      inTok + outTok,
			},
			TurnComplete: true,
		}, nil)
	}
}

func (*servedVersionLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func sameDollar(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestInternalLLMUsage_PricesOnServedModelVersionAndFallsBack(t *testing.T) {
	t.Parallel()
	const requested = "gemini-4-hydrogen"
	const inTok, outTok = 1_000_000, 100_000
	hydrogenCost := usage.PriceFor(requested, nil).CostUSD(inTok, outTok)
	carbonCost := usage.PriceFor("gemini-4-carbon", nil).CostUSD(inTok, outTok)
	if sameDollar(hydrogenCost, carbonCost) {
		t.Fatalf("test needs distinct hydrogen (%f) and carbon (%f) costs", hydrogenCost, carbonCost)
	}

	cases := []struct {
		name          string
		served        string
		wantModel     string
		wantRequested string
		wantCost      float64
	}{
		{
			name:          "switched to priced model bills at served rate",
			served:        "gemini-4-carbon",
			wantModel:     "gemini-4-carbon",
			wantRequested: requested,
			wantCost:      carbonCost,
		},
		{
			name:          "unresolvable vertex path falls back to requested",
			served:        "projects/p/locations/us-central1/endpoints/123",
			wantModel:     requested,
			wantRequested: "",
			wantCost:      hydrogenCost,
		},
		{
			name:          "empty echo bills at requested",
			served:        "",
			wantModel:     requested,
			wantRequested: "",
			wantCost:      hydrogenCost,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// 1. /btw (AskSideQuestion)
			trBtw := usage.NewTracker()
			llmBtw := &servedVersionLLM{requested: requested, servedPerReq: []string{tc.served}, text: "side answer", inTokens: inTok, outTokens: outTok}
			aBtw, err := New(llmBtw, WithUsageTracker(trBtw))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if _, err := aBtw.AskSideQuestion(t.Context(), "quick question"); err != nil {
				t.Fatalf("AskSideQuestion: %v", err)
			}
			turns := trBtw.All()
			if len(turns) != 1 {
				t.Fatalf("/btw turns = %d, want 1", len(turns))
			}
			if turns[0].Model != tc.wantModel || turns[0].RequestedModel != tc.wantRequested || !sameDollar(turns[0].CostUSD, tc.wantCost) {
				t.Errorf("/btw turn = %+v, want Model=%q RequestedModel=%q CostUSD=%.6f",
					turns[0], tc.wantModel, tc.wantRequested, tc.wantCost)
			}

			// 2. GenerateSessionTitle (with explicit title model)
			trTitle := usage.NewTracker()
			titleLLM := &servedVersionLLM{requested: requested, servedPerReq: []string{tc.served}, text: "Short Title", inTokens: inTok, outTokens: outTok}
			aTitle, err := New(&servedVersionLLM{requested: "claude-opus-4-6"}, WithTitleModel(titleLLM), WithUsageTracker(trTitle))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if _, err := aTitle.GenerateSessionTitle(t.Context(), "investigate memory leak"); err != nil {
				t.Fatalf("GenerateSessionTitle: %v", err)
			}
			titleTurns := trTitle.All()
			if len(titleTurns) != 1 {
				t.Fatalf("title turns = %d, want 1", len(titleTurns))
			}
			if titleTurns[0].Model != tc.wantModel || titleTurns[0].RequestedModel != tc.wantRequested || !sameDollar(titleTurns[0].CostUSD, tc.wantCost) {
				t.Errorf("title turn = %+v, want Model=%q RequestedModel=%q CostUSD=%.6f",
					titleTurns[0], tc.wantModel, tc.wantRequested, tc.wantCost)
			}

			// 3. summarizeOnce (compaction/checkpoint path)
			trSum := usage.NewTracker()
			llmSum := &servedVersionLLM{requested: requested, servedPerReq: []string{tc.served}, text: "summary", inTokens: inTok, outTokens: outTok}
			aSum, err := New(llmSum, WithUsageTracker(trSum))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			req := &adkmodel.LLMRequest{Contents: []*genai.Content{genai.NewContentFromText("summarize", genai.RoleUser)}}
			if _, err := aSum.summarizeOnce(t.Context(), req); err != nil {
				t.Fatalf("summarizeOnce: %v", err)
			}
			sumTurns := trSum.All()
			if len(sumTurns) != 1 {
				t.Fatalf("summarizer turns = %d, want 1", len(sumTurns))
			}
			if sumTurns[0].Model != tc.wantModel || sumTurns[0].RequestedModel != tc.wantRequested || !sameDollar(sumTurns[0].CostUSD, tc.wantCost) {
				t.Errorf("summarizer turn = %+v, want Model=%q RequestedModel=%q CostUSD=%.6f",
					sumTurns[0], tc.wantModel, tc.wantRequested, tc.wantCost)
			}
		})
	}
}

func TestRunSubtask_PricesOnServedModelVersion(t *testing.T) {
	t.Parallel()
	const requested = "gemini-4-hydrogen"
	const inTok, outTok = 1_000_000, 100_000
	carbonCost := usage.PriceFor("gemini-4-carbon", nil).CostUSD(inTok, outTok)
	hydrogenCost := usage.PriceFor(requested, nil).CostUSD(inTok, outTok)

	for _, tc := range []struct {
		name          string
		served        string
		wantModel     string
		wantRequested string
		wantCost      float64
	}{
		{"switched", "gemini-4-carbon", "gemini-4-carbon", requested, carbonCost},
		{"unresolvable", "projects/p/locations/l/endpoints/99", requested, "", hydrogenCost},
		{"empty", "", requested, "", hydrogenCost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := usage.NewTracker()
			subLLM := &servedVersionLLM{requested: requested, servedPerReq: []string{tc.served}, text: "digest", inTokens: inTok, outTokens: outTok}
			a, err := New(subLLM, WithUsageTracker(tr))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			res, err := a.RunSubtask(t.Context(), SubtaskSpec{
				Name:         "digest",
				SystemPrompt: "summarize",
				UserMessage:  "payload",
				Model:        subLLM,
			})
			if err != nil {
				t.Fatalf("RunSubtask: %v", err)
			}
			if res.Model != tc.wantModel || res.RequestedModel != tc.wantRequested || !sameDollar(res.CostUSD, tc.wantCost) {
				t.Errorf("SubtaskResult = (Model=%q Requested=%q Cost=%.6f), want (%q, %q, %.6f)",
					res.Model, res.RequestedModel, res.CostUSD, tc.wantModel, tc.wantRequested, tc.wantCost)
			}
			turns := tr.All()
			if len(turns) != 1 || turns[0].Model != tc.wantModel || turns[0].RequestedModel != tc.wantRequested || !sameDollar(turns[0].CostUSD, tc.wantCost) || !turns[0].Side {
				t.Errorf("tracker turns = %+v, want 1 side turn (%q, req=%q, cost=%.6f)", turns, tc.wantModel, tc.wantRequested, tc.wantCost)
			}
		})
	}
}

func TestCollectFacadeTurn_PricesOnServedModelVersion(t *testing.T) {
	t.Parallel()
	const requested = "gemini-4-hydrogen"
	const inTok, outTok = 1_000_000, 100_000
	carbonCost := usage.PriceFor("gemini-4-carbon", nil).CostUSD(inTok, outTok)

	tr := usage.NewTracker()
	llm := &servedVersionLLM{requested: requested, servedPerReq: []string{"gemini-4-carbon"}, text: "done", inTokens: inTok, outTokens: outTok}
	a, err := New(llm, WithUsageTracker(tr))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res, err := collectFacadeTurn(t.Context(), a, "hi", tr, requested)
	if err != nil {
		t.Fatalf("collectFacadeTurn: %v", err)
	}
	if !sameDollar(res.Usage.CostUSD, carbonCost) {
		t.Errorf("facade CostUSD = %.6f, want carbon %.6f", res.Usage.CostUSD, carbonCost)
	}
	turns := tr.All()
	if len(turns) != 1 || turns[0].Model != "gemini-4-carbon" || turns[0].RequestedModel != requested {
		t.Errorf("facade turn = %+v, want Model=gemini-4-carbon RequestedModel=%q", turns, requested)
	}
}

type callToolOnceLLM struct {
	name     string
	toolName string
	called   bool
}

func (m *callToolOnceLLM) Name() string { return m.name }

func (m *callToolOnceLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if !m.called {
			m.called = true
			yield(&adkmodel.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{
						FunctionCall: &genai.FunctionCall{
							ID:   "call-sub-1",
							Name: m.toolName,
							Args: map[string]any{"request": "check status"},
						},
					}},
				},
				TurnComplete: true,
			}, nil)
			return
		}
		yield(&adkmodel.LLMResponse{
			Content:      genai.NewContentFromText("all clear", genai.RoleModel),
			TurnComplete: true,
		}, nil)
	}
}

func (*callToolOnceLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func TestSubagentTool_PricesAndEnforcesBudgetOnServedModelVersion(t *testing.T) {
	t.Parallel()
	const requested = "gemini-4-hydrogen"
	const inTok, outTok = 100_000, 10_000
	carbonCost := usage.PriceFor("gemini-4-carbon", nil).CostUSD(inTok, outTok)

	parentTr := usage.NewTracker()
	innerLLM := &servedVersionLLM{requested: requested, servedPerReq: []string{"gemini-4-carbon"}, text: "found it", inTokens: inTok, outTokens: outTok}
	inner, err := New(innerLLM, WithName("worker"), WithSubagentMode(SubagentModeSingleTurn))
	if err != nil {
		t.Fatalf("New inner: %v", err)
	}
	parent, err := New(
		&callToolOnceLLM{name: "claude-opus-4-6", toolName: "worker"},
		WithUsageTracker(parentTr),
		WithSubagents([]*Agent{inner}),
	)
	if err != nil {
		t.Fatalf("New parent: %v", err)
	}

	for _, runErr := range parent.Run(t.Context(), "delegate check") {
		if runErr != nil {
			t.Fatalf("parent.Run: %v", runErr)
		}
	}

	turns := parentTr.All()
	if len(turns) != 1 {
		t.Fatalf("parent turns = %d, want 1", len(turns))
	}
	if turns[0].Model != "gemini-4-carbon" || turns[0].RequestedModel != requested || !sameDollar(turns[0].CostUSD, carbonCost) {
		t.Errorf("subagent turn = %+v, want Model=gemini-4-carbon RequestedModel=%q CostUSD=%.6f",
			turns[0], requested, carbonCost)
	}
}

func TestApprover_PricesOnServedModelVersionAndMatchesRebuild(t *testing.T) {
	t.Parallel()
	const requested = "gemini-4-hydrogen"
	const inTok, outTok = 1_000_000, 100_000
	carbonCost := usage.PriceFor("gemini-4-carbon", nil).CostUSD(inTok, outTok)

	liveTr := usage.NewTracker()
	a, err := New(&servedVersionLLM{requested: "claude-opus-4-6"}, WithUsageTracker(liveTr))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ta := newTurnApprover(a)
	ctx := permissions.WithApproverContext(t.Context(), ta)

	judgeLLM := &servedVersionLLM{
		requested:    requested,
		servedPerReq: []string{"gemini-4-carbon"},
		text:         `{"verdict":"allow","reason":"safe read"}`,
		inTokens:     inTok,
		outTokens:    outTok,
	}
	ap, err := approver.New(approver.Options{Model: judgeLLM, ModelID: requested})
	if err != nil {
		t.Fatalf("approver.New: %v", err)
	}
	v, err := ap.Judge(ctx, permissions.ApproverRequest{Task: "read logs", ToolName: "bash", Detail: "ls"})
	if err != nil || v.Outcome != permissions.VerdictAllow {
		t.Fatalf("Judge = (%+v, %v), want allow", v, err)
	}

	liveTurns := liveTr.All()
	if len(liveTurns) != 1 {
		t.Fatalf("live turns = %d, want 1", len(liveTurns))
	}
	if liveTurns[0].Model != "gemini-4-carbon" || liveTurns[0].RequestedModel != requested || !sameDollar(liveTurns[0].CostUSD, carbonCost) || !liveTurns[0].Side {
		t.Fatalf("live approver turn = %+v, want Side=true Model=gemini-4-carbon RequestedModel=%q CostUSD=%.6f",
			liveTurns[0], requested, carbonCost)
	}

	// Verify durable side_usage replay reproduces exact cost and attribution.
	ta.mu.Lock()
	bills := append([]approverBill(nil), ta.bills...)
	ta.mu.Unlock()
	if len(bills) != 1 {
		t.Fatalf("queued bills = %d, want 1", len(bills))
	}
	ev := session.NewEvent(t.Context(), "gate-approver-usage")
	ev.CustomMetadata = usage.SideUsageMetadata(bills[0].model, bills[0].usage)

	rebuiltTr := usage.NewTracker()
	seq := func(yield func(*session.Event, error) bool) { yield(ev, nil) }
	if err := usage.RebuildTrackerFromEvents(t.Context(), rebuiltTr, seq, "claude-opus-4-6",
		func(m string) usage.Pricing { return usage.PriceFor(m, nil) }); err != nil {
		t.Fatalf("RebuildTrackerFromEvents: %v", err)
	}
	rebuiltTurns := rebuiltTr.All()
	if len(rebuiltTurns) != 1 {
		t.Fatalf("rebuilt turns = %d, want 1", len(rebuiltTurns))
	}
	if rebuiltTurns[0].Model != liveTurns[0].Model ||
		rebuiltTurns[0].RequestedModel != liveTurns[0].RequestedModel ||
		!sameDollar(rebuiltTurns[0].CostUSD, liveTurns[0].CostUSD) ||
		!rebuiltTurns[0].Side {
		t.Errorf("parity mismatch:\n  live:    %+v\n  rebuilt: %+v", liveTurns[0], rebuiltTurns[0])
	}
}

func TestObserveToolSavings_PricesOnServedModelAndFallsBack(t *testing.T) {
	t.Parallel()
	const requested = "gemini-4-hydrogen"
	const inTok, outTok = 1_000_000, 100_000
	carbonCost := usage.PriceFor("gemini-4-carbon", nil).CostUSD(inTok, outTok)
	hydrogenCost := usage.PriceFor(requested, nil).CostUSD(inTok, outTok)

	for _, tc := range []struct {
		name          string
		subModel      string
		subReq        string
		wantModel     string
		wantRequested string
		wantCost      float64
	}{
		{"switched", "gemini-4-carbon", requested, "gemini-4-carbon", requested, carbonCost},
		{"unresolvable falls back", "projects/p/locations/l/endpoints/1", requested, requested, "", hydrogenCost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := usage.NewTracker()
			a, err := New(&servedVersionLLM{requested: requested}, WithUsageTracker(tr))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ev := &session.Event{
				ID: "ev-tool",
				LLMResponse: adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: "user",
						Parts: []*genai.Part{{
							FunctionResponse: &genai.FunctionResponse{
								Name: "mcp_list",
								Response: map[string]any{
									"savings": map[string]any{
										"path":                     "llm_fallback",
										"original_tokens_est":      5000,
										"digest_tokens_est":        500,
										"subagent_model":           tc.subModel,
										"subagent_requested_model": tc.subReq,
										"subagent_input_tokens":    inTok,
										"subagent_output_tokens":   outTok,
									},
								},
							},
						}},
					},
				},
			}
			a.observeToolSavings(ev)
			turns := tr.All()
			if len(turns) != 1 {
				t.Fatalf("turns = %d, want 1", len(turns))
			}
			if turns[0].Model != tc.wantModel || turns[0].RequestedModel != tc.wantRequested || !sameDollar(turns[0].CostUSD, tc.wantCost) {
				t.Errorf("savings turn = %+v, want Model=%q Requested=%q Cost=%.6f",
					turns[0], tc.wantModel, tc.wantRequested, tc.wantCost)
			}
		})
	}
}

func TestCostPreflight_KeepsMeasuredBaselineAcrossServedModelSwitch(t *testing.T) {
	t.Parallel()
	tr := usage.NewTracker()
	tr.AppendUsage("gemini-4-carbon", usage.TurnUsage{
		InputTokens:       50_000,
		CachedInputTokens: 40_000,
		OutputTokens:      500,
		RequestedModel:    "gemini-4-hydrogen",
	}, usage.PriceFor("gemini-4-carbon", nil))

	req := &adkmodel.LLMRequest{
		Contents: []*genai.Content{genai.NewContentFromText("short follow-up", genai.RoleUser)},
	}
	tokens, cached, ok := estimateRequestInput(req, "gemini-4-hydrogen", tr, nil)
	if !ok {
		t.Fatal("estimateRequestInput = !ok, want ok")
	}
	if tokens < 50_000 || cached != 40_000 {
		t.Errorf("estimateRequestInput = (tokens=%d, cached=%d), want tokens>=50000 cached=40000", tokens, cached)
	}
}

func TestTrackerModelTurnCounts_KeysOnRequestedModelWhenServedDiffers(t *testing.T) {
	t.Parallel()
	turns := []usage.Turn{
		{Model: "claude-opus-4-6-20260205", RequestedModel: "claude-opus-4-6"},
		{Model: "claude-opus-4-6-20260205", RequestedModel: "claude-opus-4-6"},
		{Model: "gemini-4-carbon", RequestedModel: "gemini-4-hydrogen"},
		{Model: "gemini-4-hydrogen"},
		{Model: "gemini-4-carbon", RequestedModel: "gemini-4-hydrogen", Side: true},
	}
	counts := trackerModelTurnCounts(turns)
	if got := counts[preflightTurnKey{model: "claude-opus-4-6"}]; got != 2 {
		t.Errorf("counts[{claude-opus-4-6, false}] = %d, want 2 (got %v)", got, counts)
	}
	if got := counts[preflightTurnKey{model: "gemini-4-hydrogen"}]; got != 2 {
		t.Errorf("counts[{gemini-4-hydrogen, false}] = %d, want 2 (got %v)", got, counts)
	}
	if got := counts[preflightTurnKey{model: "gemini-4-hydrogen", side: true}]; got != 1 {
		t.Errorf("counts[{gemini-4-hydrogen, true}] = %d, want 1 (got %v)", got, counts)
	}
	if counts[preflightTurnKey{model: "claude-opus-4-6-20260205"}] != 0 ||
		counts[preflightTurnKey{model: "gemini-4-carbon"}] != 0 ||
		counts[preflightTurnKey{model: "gemini-4-carbon", side: true}] != 0 {
		t.Errorf("served model keys must not accumulate separate preflight counts: %v", counts)
	}
}

type multiStepServedVersionLLM struct {
	requested string
	served    string
	steps     int
	inTokens  int32
	outTokens int32
	calls     int
}

func (m *multiStepServedVersionLLM) Name() string { return m.requested }

func (m *multiStepServedVersionLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	idx := m.calls
	m.calls++
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		usageMeta := &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount:     m.inTokens,
			CandidatesTokenCount: m.outTokens,
			TotalTokenCount:      m.inTokens + m.outTokens,
		}
		if idx < m.steps-1 {
			yield(&adkmodel.LLMResponse{
				ModelVersion: m.served,
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{
						FunctionCall: &genai.FunctionCall{
							ID:   fmt.Sprintf("call-%d", idx),
							Name: "noop_tool",
							Args: map[string]any{},
						},
					}},
				},
				UsageMetadata: usageMeta,
				TurnComplete:  true,
			}, nil)
			return
		}
		yield(&adkmodel.LLMResponse{
			ModelVersion:  m.served,
			Content:       genai.NewContentFromText("all done", genai.RoleModel),
			UsageMetadata: usageMeta,
			TurnComplete:  true,
		}, nil)
	}
}

func (*multiStepServedVersionLLM) Capabilities() adkmodel.Capabilities {
	return adkmodel.Capabilities{}
}

func TestCostCeiling_PreflightSettlesWhenServedModelDiffersFromRequested(t *testing.T) {
	t.Parallel()
	// Regression test for #1548 preflight settlement:
	// Requesting "claude-opus-4-6" while the server echoes
	// "claude-opus-4-6-20260205" across 3 tool-loop steps in one turn.
	// Each step bills 10,000 input + 1,000 output tokens at Opus rates
	// (~$0.075/step, total ~$0.225). With a $0.30 MaxTurnUSD ceiling,
	// settled preflight estimates allow all 3 steps comfortably; if
	// trackerModelTurnCounts keyed on Turn.Model instead of
	// Turn.RequestedModel, unsettled estimates would stack and falsely
	// trip the ceiling before step 3.
	const requested = "claude-opus-4-6"
	const served = "claude-opus-4-6-20260205"
	const inTok, outTok = 10_000, 1_000

	opusRate := usage.PriceFor(requested, nil)
	singleStepCost := opusRate.CostUSD(inTok, outTok)
	// Ceiling comfortably above 4 real calls (~3*singleStepCost + 1 input
	// estimate on step 4), yet below 3 real calls + 3 stacked unsettled
	// estimates (which would double-count input cost by >$0.05 on step 4).
	inputEst := opusRate.CostUSD(inTok, 0)
	maxTurnUSD := 4*singleStepCost + 0.5*inputEst

	noopTool, err := functiontool.New(functiontool.Config{
		Name:        "noop_tool",
		Description: "Return ok.",
	}, func(_ adkagent.Context, _ struct{}) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	})
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	tr := usage.NewTracker()
	llm := &multiStepServedVersionLLM{
		requested: requested,
		served:    served,
		steps:     4,
		inTokens:  inTok,
		outTokens: outTok,
	}
	a, err := New(llm,
		WithUsageTracker(tr),
		WithTools([]tool.Tool{noopTool}),
		WithCostCeiling(CostCeiling{MaxTurnUSD: maxTurnUSD}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var tap usage.TurnTap
	for ev, runErr := range a.Run(t.Context(), "run 4 steps") {
		if runErr != nil {
			t.Fatalf("Run tripped ceiling unexpectedly: %v", runErr)
		}
		tap.Observe(ev)
		if u, ok := tap.Commit(ev); ok {
			billed, rate := a.resolvePrice(u.ModelVersion, requested)
			u.RequestedModel = requested
			tr.AppendUsage(billed, u, rate)
		}
	}

	if llm.calls != 4 {
		t.Fatalf("llm.calls = %d, want 4 (preflight estimates should settle across served snapshot echoes)", llm.calls)
	}
	a.mu.Lock()
	remaining := len(a.turnPreflightEstimates)
	settled := a.turnPreflightSettled[preflightTurnKey{model: requested}]
	a.mu.Unlock()
	if settled != 3 || remaining > 1 {
		t.Errorf("preflight settlement = (settled=%d, remaining=%d), want settled=3 remaining<=1", settled, remaining)
	}
}
