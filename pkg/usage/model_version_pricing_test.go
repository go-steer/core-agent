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

package usage

import (
	"math"
	"testing"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/pricing"
)

func almostEqualUSD(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestResolvePricing_ServedFirstAndFallbacks(t *testing.T) {
	t.Parallel()

	hydrogen := PriceFor("gemini-4-hydrogen", nil)
	carbon := PriceFor("gemini-4-carbon", nil)
	if hydrogen.Unpriced || carbon.Unpriced {
		t.Fatalf("expected builtin rates for gemini-4-hydrogen (%+v) and gemini-4-carbon (%+v)", hydrogen, carbon)
	}
	if hydrogen.InputPerMTok == carbon.InputPerMTok {
		t.Fatalf("test requires distinct rates for hydrogen and carbon: both %v", hydrogen.InputPerMTok)
	}

	cases := []struct {
		name      string
		served    string
		requested string
		wantModel string
		wantIn    float64
		wantOut   float64
		wantUnp   bool
	}{
		{
			name:      "different priced served model bills at served rate",
			served:    "gemini-4-carbon",
			requested: "gemini-4-hydrogen",
			wantModel: "gemini-4-carbon",
			wantIn:    carbon.InputPerMTok,
			wantOut:   carbon.OutputPerMTok,
		},
		{
			name:      "unresolvable vertex resource path falls back to requested",
			served:    "projects/p/locations/us-central1/endpoints/123456",
			requested: "gemini-4-hydrogen",
			wantModel: "gemini-4-hydrogen",
			wantIn:    hydrogen.InputPerMTok,
			wantOut:   hydrogen.OutputPerMTok,
		},
		{
			name:      "unknown served model falls back to requested",
			served:    "unknown-model-v99",
			requested: "gemini-4-hydrogen",
			wantModel: "gemini-4-hydrogen",
			wantIn:    hydrogen.InputPerMTok,
			wantOut:   hydrogen.OutputPerMTok,
		},
		{
			name:      "empty echo behaves identically to requested",
			served:    "",
			requested: "gemini-4-hydrogen",
			wantModel: "gemini-4-hydrogen",
			wantIn:    hydrogen.InputPerMTok,
			wantOut:   hydrogen.OutputPerMTok,
		},
		{
			name:      "matching echo uses requested",
			served:    "gemini-4-hydrogen",
			requested: "gemini-4-hydrogen",
			wantModel: "gemini-4-hydrogen",
			wantIn:    hydrogen.InputPerMTok,
			wantOut:   hydrogen.OutputPerMTok,
		},
		{
			name:      "both unknown stays unpriced on requested",
			served:    "unknown-served-v99",
			requested: "unknown-requested-v99",
			wantModel: "unknown-requested-v99",
			wantUnp:   true,
		},
		{
			name:      "empty requested preserves unpriced served",
			served:    "unknown-served-v99",
			requested: "",
			wantModel: "unknown-served-v99",
			wantUnp:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotModel, gotPrice := ResolvePricingFor(tc.served, tc.requested, nil)
			if gotModel != tc.wantModel {
				t.Errorf("billedModel = %q, want %q", gotModel, tc.wantModel)
			}
			if gotPrice.Unpriced != tc.wantUnp {
				t.Errorf("Unpriced = %v, want %v (price=%+v)", gotPrice.Unpriced, tc.wantUnp, gotPrice)
			}
			if !tc.wantUnp {
				if gotPrice.InputPerMTok != tc.wantIn || gotPrice.OutputPerMTok != tc.wantOut {
					t.Errorf("rates = (%v, %v), want (%v, %v)",
						gotPrice.InputPerMTok, gotPrice.OutputPerMTok, tc.wantIn, tc.wantOut)
				}
			}
		})
	}
}

func TestResolvePricingRefreshed_WithAndWithoutInstalledCatalog(t *testing.T) {
	// Mutates globalCatalog — do not run in parallel.
	t.Cleanup(func() { SetCatalog(nil) })

	hydrogen := PriceFor("gemini-4-hydrogen", nil)
	carbon := PriceFor("gemini-4-carbon", nil)

	// Without installed catalog:
	SetCatalog(nil)
	// 1. Different priced served model bills at builtin Carbon rate.
	if m, p := ResolvePricingRefreshed("gemini-4-carbon", "gemini-4-hydrogen", hydrogen); m != "gemini-4-carbon" || p.InputPerMTok != carbon.InputPerMTok {
		t.Errorf("no-catalog switched = (%q, %+v), want carbon (%v)", m, p, carbon.InputPerMTok)
	}
	// 2. Unresolvable served model falls back to caller's fallback.
	customFallback := Pricing{InputPerMTok: 9.0, OutputPerMTok: 18.0}
	if m, p := ResolvePricingRefreshed("projects/p/locations/l/endpoints/1", "gemini-4-hydrogen", customFallback); m != "gemini-4-hydrogen" || p.InputPerMTok != 9.0 {
		t.Errorf("no-catalog unresolvable = (%q, %+v), want fallback 9.0", m, p)
	}
	// 3. Matching/empty echo preserves caller's explicit fallback.
	if m, p := ResolvePricingRefreshed("gemini-4-hydrogen", "gemini-4-hydrogen", customFallback); m != "gemini-4-hydrogen" || p.InputPerMTok != 9.0 {
		t.Errorf("no-catalog same = (%q, %+v), want fallback 9.0", m, p)
	}
	// 4. Zero unconfigured fallback (caller left pricing off) does not surprise-bill.
	if m, p := ResolvePricingRefreshed("gemini-4-carbon", "stub-model", Pricing{}); m != "stub-model" || !p.IsZero() {
		t.Errorf("no-catalog zero fallback = (%q, %+v), want stub-model zero", m, p)
	}

	// With installed catalog:
	cat, err := pricing.NewCatalog(pricing.Options{
		CfgOverride: map[string]pricing.ModelRates{
			"vertex/gemini-4-carbon": {InputPerMTok: 3.5, OutputPerMTok: 14.0},
		},
	})
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	SetCatalog(cat)

	vertexHydrogen := PriceOn("vertex", "gemini-4-hydrogen")
	m, p := ResolvePricingRefreshed("gemini-4-carbon", "gemini-4-hydrogen", vertexHydrogen)
	if m != "gemini-4-carbon" || p.InputPerMTok != 3.5 || p.Backend != "vertex" {
		t.Errorf("catalog vertex switch = (%q, %+v), want vertex carbon 3.5", m, p)
	}
	m, p = ResolvePricingRefreshed("projects/p/locations/l/endpoints/1", "gemini-4-hydrogen", vertexHydrogen)
	if m != "gemini-4-hydrogen" || p.InputPerMTok != hydrogen.InputPerMTok || p.Backend != "vertex" {
		t.Errorf("catalog vertex fallback = (%q, %+v), want vertex hydrogen %v", m, p, hydrogen.InputPerMTok)
	}
}

func TestTurnTap_CapturesModelVersionAndResetsBetweenTurns(t *testing.T) {
	t.Parallel()
	var tap TurnTap

	// Turn 1: earlier partial carries ModelVersion; terminal UsageMetadata chunk omits it.
	tap.Observe(&session.Event{
		LLMResponse: adkmodel.LLMResponse{
			Partial:      true,
			ModelVersion: "gemini-4-carbon",
		},
	})
	ev1 := eventWithUsage(1000, 200, true)
	ev1.ID = "ev-1"
	tap.Observe(ev1)
	u1, ok := tap.Commit(ev1)
	if !ok {
		t.Fatal("turn 1 Commit = false, want true")
	}
	if u1.ModelVersion != "gemini-4-carbon" {
		t.Errorf("turn 1 ModelVersion = %q, want gemini-4-carbon", u1.ModelVersion)
	}

	// Turn 2: no ModelVersion on any chunk — must NOT inherit turn 1's echo.
	ev2 := eventWithUsage(500, 100, true)
	ev2.ID = "ev-2"
	tap.Observe(ev2)
	u2, ok := tap.Commit(ev2)
	if !ok {
		t.Fatal("turn 2 Commit = false, want true")
	}
	if u2.ModelVersion != "" {
		t.Errorf("turn 2 ModelVersion = %q, want empty (no carryover from turn 1)", u2.ModelVersion)
	}

	// Zero-token TurnComplete clears any observed ModelVersion before turn 3.
	tap.Observe(&session.Event{
		LLMResponse: adkmodel.LLMResponse{ModelVersion: "stale-model", TurnComplete: true},
	})
	if _, ok := tap.Commit(eventBare(true)); ok {
		t.Fatal("zero-token Commit = true, want false")
	}
	// Turn 3: token-bearing event with neither ModelVersion nor CustomMetadata
	// must observe an empty ModelVersion (proving the zero-token Commit cleared "stale-model").
	ev3 := eventWithUsage(400, 50, true)
	tap.Observe(ev3)
	u3, ok := tap.Commit(ev3)
	if !ok {
		t.Fatal("turn 3 Commit = false, want true")
	}
	if u3.ModelVersion != "" {
		t.Errorf("turn 3 ModelVersion = %q, want empty after zero-token Commit reset", u3.ModelVersion)
	}

	// Turn 4: CustomMetadata[ModelVersionMetadataKey] is captured independently.
	ev4 := eventWithUsage(400, 50, true)
	ev4.CustomMetadata = map[string]any{ModelVersionMetadataKey: "gemini-4-hydrogen"}
	tap.Observe(ev4)
	u4, ok := tap.Commit(ev4)
	if !ok || u4.ModelVersion != "gemini-4-hydrogen" {
		t.Errorf("turn 4 = (%+v, %v), want ModelVersion=gemini-4-hydrogen from CustomMetadata", u4, ok)
	}
}

func TestTracker_NormalizesRequestedModel(t *testing.T) {
	t.Parallel()
	tr := NewTracker()
	p := Pricing{InputPerMTok: 2, OutputPerMTok: 10}

	t1 := tr.AppendUsage("gemini-4-carbon", TurnUsage{
		InputTokens:    1000,
		OutputTokens:   100,
		RequestedModel: "gemini-4-hydrogen",
	}, p)
	if t1.Model != "gemini-4-carbon" || t1.RequestedModel != "gemini-4-hydrogen" {
		t.Errorf("switched turn = %+v, want Model=gemini-4-carbon RequestedModel=gemini-4-hydrogen", t1)
	}

	t2 := tr.AppendUsage("gemini-4-hydrogen", TurnUsage{
		InputTokens:    1000,
		OutputTokens:   100,
		RequestedModel: "gemini-4-hydrogen",
	}, p)
	if t2.Model != "gemini-4-hydrogen" || t2.RequestedModel != "" {
		t.Errorf("same-model turn = %+v, want RequestedModel cleared to empty", t2)
	}
}

func TestLiveVsRebuildParity_ServedModelPricing(t *testing.T) {
	t.Parallel()
	const requested = "gemini-4-hydrogen"
	cfg := &config.Config{
		Model: config.ModelConfig{Provider: "vertex", Name: requested},
	}

	events := []*session.Event{
		// Turn 1: empty echo -> bills requested (hydrogen).
		func() *session.Event {
			ev := mkEvent(1_000_000, 100_000, true, "")
			ev.ID = "ev-1"
			return ev
		}(),
		// Turn 2: served model switched to gemini-4-carbon -> bills carbon.
		func() *session.Event {
			ev := mkEvent(1_000_000, 100_000, true, "gemini-4-carbon")
			ev.ID = "ev-2"
			return ev
		}(),
		// Turn 3: unresolvable endpoint resource path -> falls back to hydrogen.
		func() *session.Event {
			ev := mkEvent(1_000_000, 100_000, true, "projects/p/locations/us-central1/endpoints/999")
			ev.ID = "ev-3"
			return ev
		}(),
		// Turn 4: child subagent branch that requested hydrogen and was served carbon.
		func() *session.Event {
			ev := mkEvent(500_000, 50_000, true, "gemini-4-carbon")
			ev.ID = "ev-4"
			ev.Branch = "researcher"
			ev.CustomMetadata = map[string]any{
				RequestedModelMetadataKey: "gemini-4-hydrogen",
				ModelVersionMetadataKey:   "gemini-4-carbon",
				BillingBackendMetadataKey: "vertex",
			}
			return ev
		}(),
	}

	// Live path: TurnTap + ResolvePricingFor + AppendUsage.
	live := NewTracker()
	var tap TurnTap
	for _, ev := range events {
		tap.Observe(ev)
		if u, ok := tap.Commit(ev); ok {
			reqModel := requested
			if rm, ok := ev.CustomMetadata[RequestedModelMetadataKey].(string); ok && rm != "" {
				reqModel = rm
			}
			billed, rate := ResolvePricingFor(u.ModelVersion, reqModel, cfg)
			u.RequestedModel = reqModel
			live.AppendUsage(billed, u, rate)
		}
	}

	// Rebuild path: simulate ADK persistence stripping TurnComplete and ModelVersion (leaving CustomMetadata).
	persisted := make([]*session.Event, len(events))
	for i, ev := range events {
		cp := *ev
		cp.TurnComplete = false
		if cp.ModelVersion != "" {
			if cp.CustomMetadata == nil {
				cp.CustomMetadata = map[string]any{}
			}
			cp.CustomMetadata[ModelVersionMetadataKey] = cp.ModelVersion
			cp.ModelVersion = ""
		}
		persisted[i] = &cp
	}

	rebuilt := NewTracker()
	if err := RebuildTrackerFromEvents(
		t.Context(), rebuilt, seqFromEvents(persisted), requested,
		func(model string) Pricing { return PriceFor(model, cfg) },
	); err != nil {
		t.Fatalf("RebuildTrackerFromEvents: %v", err)
	}

	// Verify expected dollar amounts first:
	// Hydrogen: 1M in ($1.50) + 0.1M out ($0.75) = $2.25 (turns 1 and 3 -> $4.50)
	// Carbon:   1M in ($2.00) + 0.1M out ($1.00) = $3.00 (turn 2) + 0.5x ($1.50, turn 4) = $4.50
	// Total: $9.00
	wantHydrogen := 2 * PriceFor("gemini-4-hydrogen", cfg).CostUSD(1_000_000, 100_000)
	wantCarbon := PriceFor("gemini-4-carbon", cfg).CostUSD(1_000_000, 100_000) +
		PriceFor("gemini-4-carbon", cfg).CostUSD(500_000, 50_000)
	wantTotal := wantHydrogen + wantCarbon

	if !almostEqualUSD(live.Totals().CostUSD, wantTotal) {
		t.Fatalf("live CostUSD = %.6f, want %.6f", live.Totals().CostUSD, wantTotal)
	}
	if !almostEqualUSD(rebuilt.Totals().CostUSD, live.Totals().CostUSD) {
		t.Fatalf("parity mismatch: rebuilt CostUSD = %.6f, live = %.6f", rebuilt.Totals().CostUSD, live.Totals().CostUSD)
	}

	liveTurns := live.All()
	rebuiltTurns := rebuilt.All()
	if len(liveTurns) != len(rebuiltTurns) || len(liveTurns) != 4 {
		t.Fatalf("turn counts: live=%d rebuilt=%d, want 4", len(liveTurns), len(rebuiltTurns))
	}
	for i := range liveTurns {
		lt, rt := liveTurns[i], rebuiltTurns[i]
		if lt.Model != rt.Model || lt.RequestedModel != rt.RequestedModel ||
			!almostEqualUSD(lt.CostUSD, rt.CostUSD) || lt.Unpriced != rt.Unpriced ||
			lt.EventID != rt.EventID {
			t.Errorf("turn %d mismatch:\n  live:    %+v\n  rebuilt: %+v", i+1, lt, rt)
		}
	}
	// Turn 1: hydrogen, RequestedModel=""
	if liveTurns[0].Model != "gemini-4-hydrogen" || liveTurns[0].RequestedModel != "" {
		t.Errorf("turn 1 attribution = (%q, req=%q), want (gemini-4-hydrogen, '')", liveTurns[0].Model, liveTurns[0].RequestedModel)
	}
	// Turn 2: carbon, RequestedModel="gemini-4-hydrogen"
	if liveTurns[1].Model != "gemini-4-carbon" || liveTurns[1].RequestedModel != "gemini-4-hydrogen" {
		t.Errorf("turn 2 attribution = (%q, req=%q), want (gemini-4-carbon, gemini-4-hydrogen)", liveTurns[1].Model, liveTurns[1].RequestedModel)
	}
	// Turn 3: fallback to hydrogen, RequestedModel=""
	if liveTurns[2].Model != "gemini-4-hydrogen" || liveTurns[2].RequestedModel != "" {
		t.Errorf("turn 3 attribution = (%q, req=%q), want (gemini-4-hydrogen, '')", liveTurns[2].Model, liveTurns[2].RequestedModel)
	}
	// Turn 4: subagent switched to carbon, RequestedModel="gemini-4-hydrogen"
	if liveTurns[3].Model != "gemini-4-carbon" || liveTurns[3].RequestedModel != "gemini-4-hydrogen" {
		t.Errorf("turn 4 attribution = (%q, req=%q), want (gemini-4-carbon, gemini-4-hydrogen)", liveTurns[3].Model, liveTurns[3].RequestedModel)
	}

	liveByModel := live.TotalsByModel()
	rebuiltByModel := rebuilt.TotalsByModel()
	if len(liveByModel) != 2 || len(rebuiltByModel) != 2 {
		t.Fatalf("TotalsByModel len: live=%v rebuilt=%v, want 2", liveByModel, rebuiltByModel)
	}
	for m, lm := range liveByModel {
		rm, ok := rebuiltByModel[m]
		if !ok || lm.Turns != rm.Turns || !almostEqualUSD(lm.CostUSD, rm.CostUSD) {
			t.Errorf("TotalsByModel[%q]: live=%+v rebuilt=%+v", m, lm, rm)
		}
	}
}

func TestRebuildTrackerFromEvents_ChildUnpricedModelDoesNotFallBackToParent(t *testing.T) {
	t.Parallel()
	tr := NewTracker()
	childEv := mkEvent(100_000, 10_000, false, "")
	childEv.Branch = "local-worker"
	childEv.CustomMetadata = map[string]any{
		ModelVersionMetadataKey: "my-unpriced-local-vllm",
	}

	if err := RebuildTrackerFromEvents(
		t.Context(), tr, seqFromEvents([]*session.Event{childEv}),
		"claude-opus-4-6",
		func(m string) Pricing { return PriceFor(m, nil) },
	); err != nil {
		t.Fatalf("RebuildTrackerFromEvents: %v", err)
	}
	turns := tr.All()
	if len(turns) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns))
	}
	if turns[0].Model != "my-unpriced-local-vllm" || !turns[0].Unpriced || turns[0].CostUSD != 0 {
		t.Errorf("child unpriced turn = %+v, want unpriced my-unpriced-local-vllm at $0 (must not fall back to parent opus)", turns[0])
	}
}

func TestRebuildTrackerFromEvents_SideUsageAndSavingsPreserveRequestedModel(t *testing.T) {
	t.Parallel()
	tr := NewTracker()

	sideEv := &session.Event{
		ID: "ev-side",
		LLMResponse: adkmodel.LLMResponse{
			CustomMetadata: SideUsageMetadata("gemini-4-carbon", TurnUsage{InputTokens: 1_000_000, OutputTokens: 0, RequestedModel: "gemini-4-hydrogen"}),
		},
	}
	savingsEv := &session.Event{
		ID: "ev-sav",
		LLMResponse: adkmodel.LLMResponse{
			Content: &genai.Content{
				Role: "user",
				Parts: []*genai.Part{{
					FunctionResponse: &genai.FunctionResponse{
						Name: "mcp_tool",
						Response: map[string]any{
							"savings": map[string]any{
								"path":                     "llm_fallback",
								"original_tokens_est":      float64(10000),
								"digest_tokens_est":        float64(1000),
								"subagent_model":           "gemini-4-carbon",
								"subagent_requested_model": "gemini-4-hydrogen",
								"subagent_input_tokens":    float64(1_000_000),
								"subagent_output_tokens":   float64(0),
							},
						},
					},
				}},
			},
		},
	}

	if err := RebuildTrackerFromEvents(
		t.Context(), tr, seqFromEvents([]*session.Event{sideEv, savingsEv}),
		"gemini-4-hydrogen",
		func(m string) Pricing { return PriceFor(m, nil) },
	); err != nil {
		t.Fatalf("RebuildTrackerFromEvents: %v", err)
	}

	turns := tr.All()
	if len(turns) != 2 {
		t.Fatalf("turns = %d, want 2", len(turns))
	}
	wantCarbon := PriceFor("gemini-4-carbon", nil).CostUSD(1_000_000, 0)
	for i, turn := range turns {
		if turn.Model != "gemini-4-carbon" || turn.RequestedModel != "gemini-4-hydrogen" || !almostEqualUSD(turn.CostUSD, wantCarbon) || !turn.Side {
			t.Errorf("turn %d = %+v, want Side=true Model=gemini-4-carbon RequestedModel=gemini-4-hydrogen CostUSD=%.4f", i, turn, wantCarbon)
		}
	}
}

func TestIsVersionedVariant(t *testing.T) {
	t.Parallel()
	cases := []struct {
		served    string
		requested string
		want      bool
	}{
		{"claude-opus-4-6-20260205", "claude-opus-4-6", true},
		{"claude-opus-4-6-20260601", "claude-opus-4-6", true},
		{"claude-opus-4-5@20251101", "claude-opus-4-5", true},
		{"gemini-2.5-pro-001", "gemini-2.5-pro", true},
		{"gpt-5-2025-08-07", "gpt-5", true},
		{"claude-opus-4-6-latest", "claude-opus-4-6", true},
		{"claude-3-5-sonnet-v2:0", "claude-3-5-sonnet", true},
		{"gemini-2.5-pro-preview-05-06", "gemini-2.5-pro-preview", true},
		{"gpt-4-0613", "gpt-4", true},
		{"model-2025-08", "model", true},
		{"model-08-2025", "model", true},
		// Distinct models / minor releases (including dated minor releases) / capacity tiers must NOT classify as versioned variants.
		{"claude-opus-4-5-20251101", "claude-opus-4", false},
		{"claude-sonnet-4-5-20250929", "claude-sonnet-4", false},
		{"claude-opus-4-6-20260205", "claude-opus-4", false},
		{"claude-opus-4-10-20260205", "claude-opus-4", false},
		{"claude-opus-4-5@20251101", "claude-opus-4", false},
		{"gemini-2.5-pro-preview-99-99", "gemini-2.5-pro-preview", false},
		{"claude-opus-5-5", "claude-opus-5", false},
		{"claude-fable-5-2", "claude-fable-5", false},
		{"claude-mythos-5-2", "claude-mythos-5", false},
		{"claude-sonnet-5-5", "claude-sonnet-5", false},
		{"claude-opus-4-6-1m", "claude-opus-4-6", false},
		{"llama-3-8b", "llama-3", false},
		{"llama-3-70b", "llama-3", false},
		{"claude-opus-4-5-1", "claude-opus-4", false},
		{"claude-3-5-sonnet-v2-mini", "claude-3-5-sonnet", false},
		{"gemini-2.5-flash-lite", "gemini-2.5-flash", false},
		{"gpt-4o-mini", "gpt-4o", false},
		{"gpt-4-turbo", "gpt-4", false},
		{"gemini-4-carbon", "gemini-4-hydrogen", false},
		{"claude-opus-4-6", "claude-opus-4-6", false},
		{"", "claude-opus-4-6", false},
		{"claude-opus-4-6-20260205", "", false},
	}
	for _, tc := range cases {
		if got := IsVersionedVariant(tc.served, tc.requested); got != tc.want {
			t.Errorf("IsVersionedVariant(%q, %q) = %v, want %v", tc.served, tc.requested, got, tc.want)
		}
	}
}

func TestResolvePricing_OperatorOverrideOutranksBuiltinExactSnapshot(t *testing.T) {
	// Not parallel: mutates globalCatalog in the installed-catalog subtest.
	t.Cleanup(func() { SetCatalog(nil) })

	// "claude-opus-4-6-20260205" is an exact key in core-models' builtin table;
	// an operator override on "claude-opus-4-6" must still govern it (#1548).
	cfg := &config.Config{
		Model: config.ModelConfig{
			Provider: "anthropic",
			Name:     "claude-opus-4-6",
			Pricing: config.PricingMap{
				"claude-opus-4-6":   {InputPerMTok: 40, OutputPerMTok: 80},
				"gemini-4-hydrogen": {InputPerMTok: 40, OutputPerMTok: 80},
				"gemini-2.5-flash":  {InputPerMTok: 40, OutputPerMTok: 80},
			},
		},
	}

	// 1. ResolvePricingFor (one-shot catalog): operator override on requested
	// beats builtin exact snapshot for dated variant.
	m, p := ResolvePricingFor("claude-opus-4-6-20260205", "claude-opus-4-6", cfg)
	if m != "claude-opus-4-6-20260205" || p.Unpriced || p.InputPerMTok != 40 || p.OutputPerMTok != 80 {
		t.Fatalf("ResolvePricingFor(dated snapshot) = (%q, %+v), want operator override $40/$80", m, p)
	}

	// 2. ResolvePricingOnCatalog matches ResolvePricingFor.
	cat, err := NewCatalogFromConfig(cfg, "", "")
	if err != nil {
		t.Fatalf("NewCatalogFromConfig: %v", err)
	}
	m, p = ResolvePricingOnCatalog(cat, "anthropic", "claude-opus-4-6-20260205", "claude-opus-4-6")
	if m != "claude-opus-4-6-20260205" || p.Unpriced || p.InputPerMTok != 40 || p.OutputPerMTok != 80 {
		t.Fatalf("ResolvePricingOnCatalog(dated snapshot) = (%q, %+v), want operator override $40/$80", m, p)
	}

	// 3. Explicit operator override on the snapshot itself still wins over the alias override.
	cfgWithExact := &config.Config{
		Model: config.ModelConfig{
			Provider: "anthropic",
			Pricing: config.PricingMap{
				"claude-opus-4-6":          {InputPerMTok: 40, OutputPerMTok: 80},
				"claude-opus-4-6-20260205": {InputPerMTok: 99, OutputPerMTok: 199},
			},
		},
	}
	m, p = ResolvePricingFor("claude-opus-4-6-20260205", "claude-opus-4-6", cfgWithExact)
	if m != "claude-opus-4-6-20260205" || p.InputPerMTok != 99 || p.OutputPerMTok != 199 {
		t.Fatalf("explicit snapshot override = (%q, %+v), want $99/$199", m, p)
	}

	// 4. Genuine model switch (hydrogen -> carbon) is NOT a versioned variant,
	// so Carbon bills at Carbon's rate, not Hydrogen's override.
	carbon := PriceFor("gemini-4-carbon", nil)
	m, p = ResolvePricingFor("gemini-4-carbon", "gemini-4-hydrogen", cfg)
	if m != "gemini-4-carbon" || p.InputPerMTok != carbon.InputPerMTok || p.OutputPerMTok != carbon.OutputPerMTok {
		t.Fatalf("model switch with requested override = (%q, %+v), want carbon rate %+v", m, p, carbon)
	}

	// 5. Distinct tier (flash -> flash-lite) is NOT a versioned variant,
	// so flash-lite bills at flash-lite's rate.
	flashLite := PriceFor("gemini-2.5-flash-lite", nil)
	m, p = ResolvePricingFor("gemini-2.5-flash-lite", "gemini-2.5-flash", cfg)
	if m != "gemini-2.5-flash-lite" || p.InputPerMTok != flashLite.InputPerMTok {
		t.Fatalf("tier switch with requested override = (%q, %+v), want flash-lite rate %+v", m, p, flashLite)
	}

	// 5b. Distinct minor release ("claude-opus-5" -> "claude-opus-5-5") is NOT
	// a dated snapshot, so claude-opus-5-5 bills at its own rate rather than
	// claude-opus-5's override.
	cfgOpus5 := &config.Config{
		Model: config.ModelConfig{
			Provider: "anthropic",
			Pricing: config.PricingMap{
				"claude-opus-5": {InputPerMTok: 99, OutputPerMTok: 199},
			},
		},
	}
	opus55 := PriceFor("claude-opus-5-5", nil)
	m, p = ResolvePricingFor("claude-opus-5-5", "claude-opus-5", cfgOpus5)
	if m != "claude-opus-5-5" || p.InputPerMTok != opus55.InputPerMTok || p.OutputPerMTok != opus55.OutputPerMTok {
		t.Fatalf("minor release switch with requested override = (%q, %+v), want claude-opus-5-5 rate %+v", m, p, opus55)
	}

	// 5c. Distinct minor release with a dated ID ("claude-opus-4" ->
	// "claude-opus-4-5-20251101") is NOT a snapshot of "claude-opus-4", so
	// neither an operator override nor a no-catalog pinned fallback on
	// "claude-opus-4" may mask Opus 4.5's rate.
	cfgOpus4 := &config.Config{
		Model: config.ModelConfig{
			Provider: "anthropic",
			Pricing: config.PricingMap{
				"claude-opus-4": {InputPerMTok: 99, OutputPerMTok: 199},
			},
		},
	}
	opus45 := PriceFor("claude-opus-4-5-20251101", nil)
	m, p = ResolvePricingFor("claude-opus-4-5-20251101", "claude-opus-4", cfgOpus4)
	if m != "claude-opus-4-5-20251101" || p.InputPerMTok != opus45.InputPerMTok || p.OutputPerMTok != opus45.OutputPerMTok {
		t.Fatalf("dated minor release with requested override = (%q, %+v), want opus 4.5 rate %+v", m, p, opus45)
	}
	SetCatalog(nil)
	m, p = ResolvePricingRefreshed("claude-opus-4-5-20251101", "claude-opus-4", Pricing{InputPerMTok: 99, OutputPerMTok: 199, Backend: "anthropic"})
	if m != "claude-opus-4-5-20251101" || p.InputPerMTok != opus45.InputPerMTok || p.OutputPerMTok != opus45.OutputPerMTok {
		t.Fatalf("no-catalog ResolvePricingRefreshed(dated minor release) = (%q, %+v), want opus 4.5 rate %+v", m, p, opus45)
	}

	// 6. No-catalog ResolvePricingRefreshed preserves embedder's pinned fallback
	// on dated snapshots (including real builtin snapshots like -20260205).
	SetCatalog(nil)
	pinned := Pricing{InputPerMTok: 40, OutputPerMTok: 80, Backend: "anthropic"}
	m, p = ResolvePricingRefreshed("claude-opus-4-6-20260205", "claude-opus-4-6", pinned)
	if m != "claude-opus-4-6-20260205" || p.InputPerMTok != 40 || p.OutputPerMTok != 80 {
		t.Fatalf("no-catalog ResolvePricingRefreshed(dated snapshot) = (%q, %+v), want pinned $40/$80", m, p)
	}

	// 7. Installed catalog ResolvePricingRefreshed also honors operator overrides
	// over builtin exact snapshots.
	SetCatalog(cat)
	m, p = ResolvePricingRefreshed("claude-opus-4-6-20260205", "claude-opus-4-6", Pricing{Backend: "anthropic"})
	if m != "claude-opus-4-6-20260205" || p.InputPerMTok != 40 || p.OutputPerMTok != 80 {
		t.Fatalf("installed-catalog ResolvePricingRefreshed(dated snapshot) = (%q, %+v), want operator override $40/$80", m, p)
	}
}

func TestRebuildTrackerFromEvents_IsolatedBackendChildDoesNotLeakParentRate(t *testing.T) {
	t.Parallel()

	// Parent on vertex; child subagent on sap-ai-core (a built-in isolated
	// backend that must never fall back to bare builtin rows).
	parentCfg := &config.Config{
		Model: config.ModelConfig{Provider: "vertex", Name: "gemini-4-hydrogen"},
	}
	sapChild := mkEvent(1_000_000, 100_000, false, "")
	sapChild.ID = "ev-sap"
	sapChild.Branch = "sap-worker"
	sapChild.CustomMetadata = map[string]any{
		RequestedModelMetadataKey: "gemini-4-hydrogen",
		ModelVersionMetadataKey:   "gemini-4-carbon",
		BillingBackendMetadataKey: "sap-ai-core",
	}

	tr := NewTracker()
	if err := RebuildTrackerFromEvents(
		t.Context(), tr, seqFromEvents([]*session.Event{sapChild}),
		"gemini-4-hydrogen",
		func(m string) Pricing { return PriceFor(m, parentCfg) },
	); err != nil {
		t.Fatalf("RebuildTrackerFromEvents(sap): %v", err)
	}
	turns := tr.All()
	if len(turns) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns))
	}
	if !turns[0].Unpriced || turns[0].CostUSD != 0 || turns[0].Backend != "sap-ai-core" {
		t.Errorf("isolated sap-ai-core child = %+v, want Unpriced=true CostUSD=0 Backend=sap-ai-core (must not leak vertex rate)", turns[0])
	}

	// Bare-backend parent (Backend == "") + anthropic-vertex child with 250K
	// prompt tokens must resolve anthropic-vertex's qualified row rather than
	// skipping PriceOn because parent's Backend was empty.
	vertexChild := mkEvent(250_000, 10_000, false, "")
	vertexChild.ID = "ev-av"
	vertexChild.Branch = "av-worker"
	vertexChild.CustomMetadata = map[string]any{
		RequestedModelMetadataKey: "claude-sonnet-4-5",
		ModelVersionMetadataKey:   "claude-sonnet-4-5",
		BillingBackendMetadataKey: "anthropic-vertex",
	}
	wantAV := PriceOn("anthropic-vertex", "claude-sonnet-4-5").CostUSD(250_000, 10_000)
	trBare := NewTracker()
	if err := RebuildTrackerFromEvents(
		t.Context(), trBare, seqFromEvents([]*session.Event{vertexChild}),
		"gemini-4-hydrogen",
		func(m string) Pricing {
			// Explicitly empty Backend to simulate bare-backend parent.
			p := PriceFor(m, nil)
			p.Backend = ""
			return p
		},
	); err != nil {
		t.Fatalf("RebuildTrackerFromEvents(anthropic-vertex): %v", err)
	}
	avTurns := trBare.All()
	if len(avTurns) != 1 {
		t.Fatalf("avTurns = %d, want 1", len(avTurns))
	}
	if avTurns[0].Backend != "anthropic-vertex" || !almostEqualUSD(avTurns[0].CostUSD, wantAV) {
		t.Errorf("anthropic-vertex child = %+v, want Backend=anthropic-vertex CostUSD=%.6f", avTurns[0], wantAV)
	}
}

func TestTracker_ContextWindowSize_ServedVariantPreservesDeclaredAndFallsBack(t *testing.T) {
	// Not parallel: mutates declaredWindows.
	t.Cleanup(func() { SetDeclaredContextWindows(nil) })

	SetDeclaredContextWindows(map[string]int{
		"claude-opus-4-6": 65_536,
	})
	tr := NewTracker()
	tr.AppendUsage("claude-opus-4-6-20260205", TurnUsage{
		InputTokens:    1000,
		OutputTokens:   100,
		RequestedModel: "claude-opus-4-6",
	}, Pricing{InputPerMTok: 5, OutputPerMTok: 25})
	if got := tr.ContextWindowSize(); got != 65_536 {
		t.Errorf("ContextWindowSize(dated variant with declared cap) = %d, want 65536", got)
	}

	// Unknown served ID falls back to RequestedModel's context window.
	SetDeclaredContextWindows(nil)
	tr2 := NewTracker()
	tr2.AppendUsage("custom-serving-alias-xyz", TurnUsage{
		InputTokens:    1000,
		OutputTokens:   100,
		RequestedModel: "claude-opus-4-6",
	}, Pricing{InputPerMTok: 5, OutputPerMTok: 25})
	if got, want := tr2.ContextWindowSize(), ContextWindowSizeFor("claude-opus-4-6"); got != want || want == 0 {
		t.Errorf("ContextWindowSize(unknown served) = %d, want requested window %d", got, want)
	}
}

func TestRebuildTrackerFromEvents_PreservesCallerPinnedRateOnDatedSnapshot(t *testing.T) {
	// Not parallel: subtest mutates globalCatalog.
	t.Cleanup(func() { SetCatalog(nil) })

	const inTok, outTok = 100_000, 10_000
	pinned := Pricing{InputPerMTok: 40, OutputPerMTok: 80}
	wantPinned := pinned.CostUSD(inTok, outTok)

	// 1. Classic #1434 embedder closure: pinned rate for defaultModel, else PriceFor(m, nil).
	// Both a future dated snapshot (-20260601) and a real builtin snapshot (-20260205)
	// must keep the caller's pinned rate.
	for _, snap := range []string{"claude-opus-4-6-20260601", "claude-opus-4-6-20260205"} {
		t.Run("pinned closure "+snap, func(t *testing.T) {
			SetCatalog(nil)
			tr := NewTracker()
			ev := mkEvent(inTok, outTok, false, snap)
			ev.ID = "ev-1"
			err := RebuildTrackerFromEvents(t.Context(), tr, seqFromEvents([]*session.Event{ev}), "claude-opus-4-6",
				func(m string) Pricing {
					if m == "claude-opus-4-6" {
						return pinned
					}
					return PriceFor(m, nil)
				})
			if err != nil {
				t.Fatalf("RebuildTrackerFromEvents: %v", err)
			}
			turns := tr.All()
			if len(turns) != 1 || turns[0].Model != snap || turns[0].RequestedModel != "claude-opus-4-6" || !almostEqualUSD(turns[0].CostUSD, wantPinned) {
				t.Fatalf("turn = %+v, want Model=%q Requested=claude-opus-4-6 CostUSD=%.6f", turns, snap, wantPinned)
			}
		})
	}

	// 2. Installed global catalog with cfg-override on alias + PriceFor(m, cfg):
	// public RebuildTrackerFromEvents must honor the operator override over builtin exact snapshot.
	t.Run("installed global catalog operator override", func(t *testing.T) {
		cfg := &config.Config{
			Model: config.ModelConfig{
				Provider: "anthropic",
				Name:     "claude-opus-4-6",
				Pricing: config.PricingMap{
					"claude-opus-4-6": {InputPerMTok: 40, OutputPerMTok: 80},
				},
			},
		}
		cat, err := NewCatalogFromConfig(cfg, "", "")
		if err != nil {
			t.Fatalf("NewCatalogFromConfig: %v", err)
		}
		SetCatalog(cat)
		defer SetCatalog(nil)

		tr := NewTracker()
		ev := mkEvent(inTok, outTok, false, "claude-opus-4-6-20260205")
		ev.ID = "ev-2"
		if err := RebuildTrackerFromEvents(t.Context(), tr, seqFromEvents([]*session.Event{ev}), "claude-opus-4-6",
			func(m string) Pricing { return PriceFor(m, cfg) }); err != nil {
			t.Fatalf("RebuildTrackerFromEvents: %v", err)
		}
		turns := tr.All()
		if len(turns) != 1 || turns[0].Model != "claude-opus-4-6-20260205" || !almostEqualUSD(turns[0].CostUSD, wantPinned) {
			t.Fatalf("turn = %+v, want operator override CostUSD=%.6f", turns, wantPinned)
		}
	})

	// 3. Distinct served model (gemini-4-carbon) and distinct dated minor release
	// (claude-opus-4-5-20251101 for claude-opus-4) must NOT inherit the pinned rate.
	t.Run("distinct served models still bill at served rate", func(t *testing.T) {
		SetCatalog(nil)
		tr := NewTracker()
		evCarbon := mkEvent(inTok, outTok, false, "gemini-4-carbon")
		evCarbon.ID = "ev-carbon"
		err := RebuildTrackerFromEvents(t.Context(), tr, seqFromEvents([]*session.Event{evCarbon}), "gemini-4-hydrogen",
			func(m string) Pricing {
				if m == "gemini-4-hydrogen" {
					return pinned
				}
				return PriceFor(m, nil)
			})
		if err != nil {
			t.Fatalf("RebuildTrackerFromEvents(carbon): %v", err)
		}
		wantCarbon := PriceFor("gemini-4-carbon", nil).CostUSD(inTok, outTok)
		if got := tr.Totals().CostUSD; !almostEqualUSD(got, wantCarbon) {
			t.Errorf("distinct model CostUSD = %.6f, want carbon %.6f", got, wantCarbon)
		}

		trMinor := NewTracker()
		evOpus45 := mkEvent(inTok, outTok, false, "claude-opus-4-5-20251101")
		evOpus45.ID = "ev-opus45"
		err = RebuildTrackerFromEvents(t.Context(), trMinor, seqFromEvents([]*session.Event{evOpus45}), "claude-opus-4",
			func(m string) Pricing {
				if m == "claude-opus-4" {
					return pinned
				}
				return PriceFor(m, nil)
			})
		if err != nil {
			t.Fatalf("RebuildTrackerFromEvents(opus45): %v", err)
		}
		wantOpus45 := PriceFor("claude-opus-4-5-20251101", nil).CostUSD(inTok, outTok)
		if got := trMinor.Totals().CostUSD; !almostEqualUSD(got, wantOpus45) {
			t.Errorf("dated minor release CostUSD = %.6f, want opus45 %.6f", got, wantOpus45)
		}
	})
}

func TestResolvePricingRefreshed_NonZeroCacheOrLongContextDoesNotOptOut(t *testing.T) {
	// Not parallel: clears process-wide globalCatalog.
	SetCatalog(nil)
	t.Cleanup(func() { SetCatalog(nil) })

	carbon := PriceFor("gemini-4-carbon", nil)
	if carbon.Unpriced {
		t.Fatalf("expected builtin rate for gemini-4-carbon, got %+v", carbon)
	}

	// Each non-base rate field alone must keep Pricing.IsZero() unchanged
	// while NOT triggering ResolvePricingRefreshed's all-zero opt-out.
	cases := []struct {
		name     string
		fallback Pricing
	}{
		{"cached_read_only", Pricing{CachedInputPerMTok: 0.30}},
		{"cache_write_only", Pricing{CacheCreationInputPerMTok: 1.50}},
		{"cache_write_1h_only", Pricing{CacheCreation1hInputPerMTok: 2.50}},
		{"long_context_only", Pricing{LongContext: &pricing.LongContext{ThresholdTokens: 200_000, InputPerMTok: 4.0}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.fallback.IsZero() {
				t.Fatalf("Pricing.IsZero() = false for %s, want unchanged true", tc.name)
			}
			// Distinct served model resolves builtin rate rather than opting out.
			m, p := ResolvePricingRefreshed("gemini-4-carbon", "custom-alias", tc.fallback)
			if m != "gemini-4-carbon" || p.InputPerMTok != carbon.InputPerMTok {
				t.Errorf("ResolvePricingRefreshed(distinct) = (%q, %+v), want gemini-4-carbon (%v)", m, p, carbon.InputPerMTok)
			}
			// Versioned snapshot keeps caller's fallback rate attributed to served.
			m, p = ResolvePricingRefreshed("custom-alias-20260205", "custom-alias", tc.fallback)
			if m != "custom-alias-20260205" || !samePricingRates(p, tc.fallback) {
				t.Errorf("ResolvePricingRefreshed(versioned) = (%q, %+v), want custom-alias-20260205 with fallback %+v", m, p, tc.fallback)
			}
		})
	}

	// All-zero !Unpriced fallback still opts out cleanly.
	m, p := ResolvePricingRefreshed("gemini-4-carbon", "custom-alias", Pricing{})
	if m != "custom-alias" || !hasZeroRates(p) || p.Unpriced {
		t.Errorf("all-zero opt-out = (%q, %+v), want (custom-alias, zero !Unpriced)", m, p)
	}
}

func TestIsVersionedVariant_HyphenatedDateCalendarValidation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		served    string
		requested string
		want      bool
	}{
		// Valid Gregorian YYYY-MM-DD (including leap years).
		{"gpt-5-2025-08-07", "gpt-5", true},
		{"gpt-5-2024-02-29", "gpt-5", true},
		{"gpt-5-2000-02-29", "gpt-5", true},
		{"gpt-5-2025-02-28", "gpt-5", true},
		{"gpt-5-2025-04-30", "gpt-5", true},
		// Invalid Gregorian YYYY-MM-DD.
		{"gpt-5-2025-02-29", "gpt-5", false},
		{"gpt-5-1900-02-29", "gpt-5", false},
		{"gpt-5-2025-04-31", "gpt-5", false},
		{"gpt-5-2025-06-31", "gpt-5", false},
		{"gpt-5-2025-09-31", "gpt-5", false},
		{"gpt-5-2025-11-31", "gpt-5", false},
		{"gpt-5-2025-02-30", "gpt-5", false},
		{"gpt-5-2025-01-00", "gpt-5", false},
		// Year-less MM-DD: 02-29 allowed explicitly; impossible dates rejected.
		{"gemini-2.5-pro-02-29", "gemini-2.5-pro", true},
		{"gemini-2.5-pro-05-06", "gemini-2.5-pro", true},
		{"gemini-2.5-pro-02-30", "gemini-2.5-pro", false},
		{"gemini-2.5-pro-04-31", "gemini-2.5-pro", false},
		{"gemini-2.5-pro-01-00", "gemini-2.5-pro", false},
		// YYYY-MM and MM-YYYY unchanged.
		{"gpt-5-2025-08", "gpt-5", true},
		{"gpt-5-08-2025", "gpt-5", true},
	}
	for _, tc := range cases {
		if got := IsVersionedVariant(tc.served, tc.requested); got != tc.want {
			t.Errorf("IsVersionedVariant(%q, %q) = %v, want %v", tc.served, tc.requested, got, tc.want)
		}
	}
}

func TestRebuildTrackerFromEvents_FreeAliasOverrideAndLongContextValueCompare(t *testing.T) {
	// Not parallel: clears/restores process-wide globalCatalog.
	SetCatalog(nil)
	t.Cleanup(func() { SetCatalog(nil) })

	const (
		requested = "claude-opus-4-6"
		served    = "claude-opus-4-6-20260205"
		inTok     = 300_000 // above 200K long-context threshold
		outTok    = 10_000
	)

	// 1. Explicit $0 free alias rate from pricingFor(requested) must be preserved
	// on a versioned served snapshot rather than falling back to builtin rates.
	t.Run("explicit free alias override preserved", func(t *testing.T) {
		SetCatalog(nil)
		tr := NewTracker()
		ev := mkEvent(inTok, outTok, false, served)
		ev.ID = "ev-free"
		err := RebuildTrackerFromEvents(t.Context(), tr, seqFromEvents([]*session.Event{ev}), requested,
			func(m string) Pricing {
				if m == requested {
					return Pricing{InputPerMTok: 0, OutputPerMTok: 0, Unpriced: false}
				}
				return PriceFor(m, nil)
			})
		if err != nil {
			t.Fatalf("RebuildTrackerFromEvents: %v", err)
		}
		turns := tr.All()
		if len(turns) != 1 || turns[0].Model != served || turns[0].RequestedModel != requested || turns[0].CostUSD != 0 || turns[0].Unpriced {
			t.Fatalf("turn = %+v, want Model=%q Requested=%q CostUSD=0 Unpriced=false", turns, served, requested)
		}
	})

	// 2. nil pricingFor callback still defaults to $0 (and is not hijacked by globalCatalog).
	t.Run("nil pricingFor stays zero", func(t *testing.T) {
		cat, err := NewCatalogFromConfig(&config.Config{
			Model: config.ModelConfig{Name: requested, Pricing: config.PricingMap{
				requested: {InputPerMTok: 99, OutputPerMTok: 199},
			}},
		}, "", "")
		if err != nil {
			t.Fatalf("NewCatalogFromConfig: %v", err)
		}
		SetCatalog(cat)
		defer SetCatalog(nil)

		tr := NewTracker()
		ev := mkEvent(inTok, outTok, false, served)
		ev.ID = "ev-nil-cb"
		if err := RebuildTrackerFromEvents(t.Context(), tr, seqFromEvents([]*session.Event{ev}), requested, nil); err != nil {
			t.Fatalf("RebuildTrackerFromEvents(nil): %v", err)
		}
		if got := tr.Totals().CostUSD; got != 0 {
			t.Errorf("nil pricingFor CostUSD = %.6f, want 0", got)
		}
	})

	// 3. samePricingRates compares LongContext by value (threshold + rates), not pointer identity.
	t.Run("long context compared by value", func(t *testing.T) {
		SetCatalog(nil)
		base := PriceFor(served, nil)
		lcA := &pricing.LongContext{ThresholdTokens: 200_000, InputPerMTok: 10, OutputPerMTok: 30}
		lcSameVal := &pricing.LongContext{ThresholdTokens: 200_000, InputPerMTok: 10, OutputPerMTok: 30}
		lcDiffRate := &pricing.LongContext{ThresholdTokens: 200_000, InputPerMTok: 50, OutputPerMTok: 100}
		lcDiffThresh := &pricing.LongContext{ThresholdTokens: 100_000, InputPerMTok: 10, OutputPerMTok: 30}

		pA := base
		pA.LongContext = lcA
		pSame := base
		pSame.LongContext = lcSameVal
		pDiffRate := base
		pDiffRate.LongContext = lcDiffRate
		pDiffThresh := base
		pDiffThresh.LongContext = lcDiffThresh

		if !samePricingRates(pA, pSame) {
			t.Error("samePricingRates = false for distinct LongContext pointers with identical values, want true")
		}
		if samePricingRates(pA, pDiffRate) {
			t.Error("samePricingRates = true for differing LongContext rates, want false")
		}
		if samePricingRates(pA, pDiffThresh) {
			t.Error("samePricingRates = true for differing LongContext thresholds, want false")
		}
		pNilLC := base
		pNilLC.LongContext = nil
		if samePricingRates(pA, pNilLC) {
			t.Error("samePricingRates = true when one LongContext is nil and the other is non-nil, want false")
		}

		// End-to-end rebuild: a LongContext-only override on requested must beat
		// builtin's served snapshot rates for a >200K prompt turn.
		reqWithLCOverride := PriceFor(requested, nil)
		reqWithLCOverride.LongContext = &pricing.LongContext{
			ThresholdTokens: 200_000,
			InputPerMTok:    75,
			OutputPerMTok:   150,
		}
		wantCost := reqWithLCOverride.CostUSD(inTok, outTok)

		tr := NewTracker()
		ev := mkEvent(inTok, outTok, false, served)
		ev.ID = "ev-lc"
		err := RebuildTrackerFromEvents(t.Context(), tr, seqFromEvents([]*session.Event{ev}), requested,
			func(m string) Pricing {
				if m == requested {
					return reqWithLCOverride
				}
				return PriceFor(m, nil)
			})
		if err != nil {
			t.Fatalf("RebuildTrackerFromEvents(lc): %v", err)
		}
		if got := tr.Totals().CostUSD; !almostEqualUSD(got, wantCost) {
			t.Errorf("LongContext override CostUSD = %.6f, want %.6f", got, wantCost)
		}
	})
}
