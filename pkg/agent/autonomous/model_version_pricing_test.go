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
	"iter"
	"math"
	"testing"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

type versionedStubLLM struct {
	requested string
	served    []string
	inTok     int32
	cachedTok int32
	outTok    int32
	calls     int
}

func (l *versionedStubLLM) Name() string { return l.requested }

func (l *versionedStubLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	idx := l.calls
	l.calls++
	var mv string
	if idx < len(l.served) {
		mv = l.served[idx]
	}
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{
			Content:      genai.NewContentFromText("working", genai.RoleModel),
			ModelVersion: mv,
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:        l.inTok,
				CachedContentTokenCount: l.cachedTok,
				CandidatesTokenCount:    l.outTok,
				TotalTokenCount:         l.inTok + l.outTok,
			},
			TurnComplete: true,
		}, nil)
	}
}

func (*versionedStubLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func TestRunAutonomous_PricesOnServedModelVersionAndFallsBack(t *testing.T) {
	t.Parallel()
	const requested = "gemini-4-hydrogen"
	const inTok, outTok = 1_000_000, 100_000
	hydrogen := usage.PriceFor(requested, nil)
	carbon := usage.PriceFor("gemini-4-carbon", nil)
	wantHydrogen := hydrogen.CostUSD(inTok, outTok)
	wantCarbon := carbon.CostUSD(inTok, outTok)

	cases := []struct {
		name          string
		served        string
		wantModel     string
		wantRequested string
		wantCost      float64
	}{
		{"switched to carbon", "gemini-4-carbon", "gemini-4-carbon", requested, wantCarbon},
		{"unresolvable path falls back", "projects/p/locations/l/endpoints/123", requested, "", wantHydrogen},
		{"empty echo unchanged", "", requested, "", wantHydrogen},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := usage.NewTracker()
			llm := &versionedStubLLM{requested: requested, served: []string{tc.served}, inTok: inTok, outTok: outTok}
			build := func(extras []tool.Tool) (*agent.Agent, error) {
				return agent.New(llm, agent.WithMode(agent.ModeAutonomous), agent.WithTools(extras), agent.WithUsageTracker(tr))
			}
			res, err := Run(t.Context(), build, "check cluster",
				WithMaxTurns(1),
				WithTracker(tr, hydrogen))
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if math.Abs(res.CostUSD-tc.wantCost) > 1e-9 {
				t.Errorf("RunResult.CostUSD = %.6f, want %.6f", res.CostUSD, tc.wantCost)
			}
			turns := tr.All()
			if len(turns) != 1 {
				t.Fatalf("turns = %d, want 1", len(turns))
			}
			if turns[0].Model != tc.wantModel || turns[0].RequestedModel != tc.wantRequested || math.Abs(turns[0].CostUSD-tc.wantCost) > 1e-9 {
				t.Errorf("turn = %+v, want Model=%q Requested=%q Cost=%.6f",
					turns[0], tc.wantModel, tc.wantRequested, tc.wantCost)
			}
		})
	}
}

func TestRunAutonomous_MaxCostTripsOnServedModelRate(t *testing.T) {
	t.Parallel()
	const requested = "gemini-4-hydrogen"
	const inTok, outTok = 1_000_000, 100_000
	hydrogen := usage.PriceFor(requested, nil)
	carbon := usage.PriceFor("gemini-4-carbon", nil)
	// Hydrogen costs $2.25/turn; Carbon costs $3.00/turn. A cap of $2.50
	// trips after 1 turn ONLY when billed at Carbon's served rate.
	hydrogenTurn := hydrogen.CostUSD(inTok, outTok)
	carbonTurn := carbon.CostUSD(inTok, outTok)
	capUSD := (hydrogenTurn + carbonTurn) / 2

	llm := &versionedStubLLM{
		requested: requested,
		served:    []string{"gemini-4-carbon", "gemini-4-carbon"},
		inTok:     inTok,
		outTok:    outTok,
	}
	build := func(extras []tool.Tool) (*agent.Agent, error) {
		return agent.New(llm, agent.WithMode(agent.ModeAutonomous), agent.WithTools(extras))
	}
	res, err := Run(t.Context(), build, "work",
		WithMaxTurns(3),
		WithPricing(hydrogen),
		WithMaxCost(capUSD))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Reason != StopReasonMaxCost || res.Turns != 1 {
		t.Errorf("res = (Reason=%q Turns=%d Cost=%.4f), want StopReasonMaxCost after 1 turn at carbon rate %.4f",
			res.Reason, res.Turns, res.CostUSD, carbonTurn)
	}
}

func TestRunAutonomous_UnpricedRequestedAliasBillsServedModelAndTripsMaxCost(t *testing.T) {
	t.Parallel()
	const requested = "unknown-router-alias"
	const inTok, outTok = 1_000_000, 100_000
	unpricedReq := usage.PriceFor(requested, nil)
	if !unpricedReq.Unpriced {
		t.Fatalf("expected %q to be unpriced, got %+v", requested, unpricedReq)
	}
	carbonTurn := usage.PriceFor("gemini-4-carbon", nil).CostUSD(inTok, outTok)

	// Tracker-less run with WithPricing(unpricedReq) must still bill the
	// priced served ModelVersion and enforce WithMaxCost.
	llm := &versionedStubLLM{
		requested: requested,
		served:    []string{"gemini-4-carbon", "gemini-4-carbon"},
		inTok:     inTok,
		outTok:    outTok,
	}
	build := func(extras []tool.Tool) (*agent.Agent, error) {
		return agent.New(llm, agent.WithMode(agent.ModeAutonomous), agent.WithTools(extras))
	}
	res, err := Run(t.Context(), build, "work",
		WithMaxTurns(3),
		WithPricing(unpricedReq),
		WithMaxCost(carbonTurn*0.5))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Reason != StopReasonMaxCost || res.Turns != 1 || math.Abs(res.CostUSD-carbonTurn) > 1e-9 {
		t.Errorf("res = (Reason=%q Turns=%d Cost=%.4f), want StopReasonMaxCost after 1 turn at carbon rate %.4f",
			res.Reason, res.Turns, res.CostUSD, carbonTurn)
	}

	// Omitting WithPricing altogether must still leave cost accounting off ($0).
	llmZero := &versionedStubLLM{
		requested: requested,
		served:    []string{"gemini-4-carbon"},
		inTok:     inTok,
		outTok:    outTok,
	}
	buildZero := func(extras []tool.Tool) (*agent.Agent, error) {
		return agent.New(llmZero, agent.WithMode(agent.ModeAutonomous), agent.WithTools(extras))
	}
	resZero, err := Run(t.Context(), buildZero, "work", WithMaxTurns(1))
	if err != nil {
		t.Fatalf("Run(no pricing): %v", err)
	}
	if resZero.CostUSD != 0 {
		t.Errorf("omitted WithPricing CostUSD = %.6f, want 0", resZero.CostUSD)
	}
}

func TestRunAutonomous_ServedModelOverrideInAgentCatalogWithoutProcessCatalog(t *testing.T) {
	// Not parallel: explicitly verifies behavior with no process-wide catalog installed.
	usage.SetCatalog(nil)
	t.Cleanup(func() { usage.SetCatalog(nil) })

	const requested = "gemini-4-hydrogen"
	const served = "gemini-4-carbon"
	const inTok, outTok = 1_000_000, 100_000

	// Override gemini-4-carbon in an agent-local catalog to $100/$200 per MTok
	// (builtin is $2/$10 -> $3/turn vs override $120/turn).
	cat, err := usage.NewCatalogFromConfig(&config.Config{
		Model: config.ModelConfig{
			Provider: "vertex",
			Name:     requested,
			Pricing: config.PricingMap{
				served: {InputPerMTok: 100, OutputPerMTok: 200},
			},
		},
	}, "", "")
	if err != nil {
		t.Fatalf("NewCatalogFromConfig: %v", err)
	}
	overrideTurnCost := usage.Pricing{InputPerMTok: 100, OutputPerMTok: 200}.CostUSD(inTok, outTok)
	builtinCarbonCost := usage.PriceFor(served, nil).CostUSD(inTok, outTok)
	// MaxCost sits cleanly between builtin ($3) and override ($120): only trips
	// after 1 turn when autonomous consults the agent's local pricing catalog.
	capUSD := (builtinCarbonCost + overrideTurnCost) / 2
	hydrogenRate := usage.PriceOnCatalog(cat, "vertex", requested)

	// 1. Tracker-less run + WithMaxCost.
	llmNoTracker := &versionedStubLLM{
		requested: requested,
		served:    []string{served, served},
		inTok:     inTok,
		outTok:    outTok,
	}
	buildNoTracker := func(extras []tool.Tool) (*agent.Agent, error) {
		return agent.New(llmNoTracker,
			agent.WithMode(agent.ModeAutonomous),
			agent.WithTools(extras),
			agent.WithBillingBackend("vertex"),
			agent.WithPricingCatalog(cat),
		)
	}
	res, err := Run(t.Context(), buildNoTracker, "work",
		WithMaxTurns(3),
		WithPricing(hydrogenRate),
		WithMaxCost(capUSD))
	if err != nil {
		t.Fatalf("Run(no tracker): %v", err)
	}
	if res.Reason != StopReasonMaxCost || res.Turns != 1 || math.Abs(res.CostUSD-overrideTurnCost) > 1e-9 {
		t.Errorf("tracker-less res = (Reason=%q Turns=%d Cost=%.4f), want StopReasonMaxCost after 1 turn at agent-catalog override %.4f",
			res.Reason, res.Turns, res.CostUSD, overrideTurnCost)
	}

	// 2. Tracked run records the exact same agent-catalog override rate.
	tr := usage.NewTracker()
	llmTracked := &versionedStubLLM{
		requested: requested,
		served:    []string{served, served},
		inTok:     inTok,
		outTok:    outTok,
	}
	buildTracked := func(extras []tool.Tool) (*agent.Agent, error) {
		return agent.New(llmTracked,
			agent.WithMode(agent.ModeAutonomous),
			agent.WithTools(extras),
			agent.WithUsageTracker(tr),
			agent.WithBillingBackend("vertex"),
			agent.WithPricingCatalog(cat),
		)
	}
	resTracked, err := Run(t.Context(), buildTracked, "work",
		WithMaxTurns(3),
		WithTracker(tr, hydrogenRate),
		WithMaxCost(capUSD))
	if err != nil {
		t.Fatalf("Run(tracked): %v", err)
	}
	if resTracked.Reason != StopReasonMaxCost || resTracked.Turns != 1 || math.Abs(resTracked.CostUSD-overrideTurnCost) > 1e-9 {
		t.Errorf("tracked res = (Reason=%q Turns=%d Cost=%.4f), want StopReasonMaxCost after 1 turn at %.4f",
			resTracked.Reason, resTracked.Turns, resTracked.CostUSD, overrideTurnCost)
	}
	if turns := tr.All(); len(turns) != 1 || turns[0].Model != served || turns[0].RequestedModel != requested || math.Abs(turns[0].CostUSD-overrideTurnCost) > 1e-9 {
		t.Errorf("tracked turn = %+v, want Model=%q Requested=%q CostUSD=%.4f", turns, served, requested, overrideTurnCost)
	}
}
