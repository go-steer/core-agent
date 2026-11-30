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
	"math"
	"testing"

	"github.com/go-steer/core-models/profile"
	"google.golang.org/adk/v2/tool"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/pricing"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// TestRunAutonomous_WithSideTrackerPreservesParentLastTurn pins #1203 at the
// autonomous-driver seam: billing a spawned subagent to its parent's tracker
// via WithSideTracker must update parent Totals, TotalsByModel, and RunResult
// while leaving parent Last(), ContextWindowSize(), and pending #975
// tool-result bytes anchored on the parent conversation.
func TestRunAutonomous_WithSideTrackerPreservesParentLastTurn(t *testing.T) {
	t.Parallel()
	const (
		parentModel  = "claude-opus-5"
		parentFill   = 90_000
		pendingBytes = 40_000
	)
	parentTr := usage.NewTracker()
	parentTr.AppendUsage(parentModel, usage.TurnUsage{InputTokens: parentFill, OutputTokens: 100}, usage.Pricing{InputPerMTok: 10, OutputPerMTok: 30})
	parentTr.AddPendingContextBytes(pendingBytes)
	beforeUsed := parentTr.ContextWindowUsed()

	var (
		onAppendCount     int
		onSideAppendCount int
	)
	parentTr.SetOnAppend(func() { onAppendCount++ })
	parentTr.SetOnSideAppend(func() { onSideAppendCount++ })

	llm := &stubLLM{scenarios: []scenarioFn{
		textTurn("work", 150_000, 400),
		doneCallTurn("done"),
		textTurn("ok", 10_000, 50),
	}}
	subPrice := usage.Pricing{InputPerMTok: 2.0, OutputPerMTok: 8.0}
	res, err := Run(context.Background(),
		buildAgent(llm, "side-billed"),
		"go",
		WithSideTracker(parentTr, subPrice),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Reason != StopReasonCompleted {
		t.Fatalf("Reason = %q, want completed", res.Reason)
	}

	wantSubIn, wantSubOut := 160_000, 450
	wantSubCost := subPrice.CostUSD(wantSubIn, wantSubOut)
	if math.Abs(res.CostUSD-wantSubCost) > 1e-9 {
		t.Errorf("RunResult.CostUSD = %v, want %v", res.CostUSD, wantSubCost)
	}
	if tot := parentTr.Totals(); tot.InputTokens != parentFill+wantSubIn || tot.OutputTokens != 100+wantSubOut || tot.Turns != 3 {
		t.Errorf("parent Totals() = %+v, want 3 turns / %d in / %d out", tot, parentFill+wantSubIn, 100+wantSubOut)
	}
	if by := parentTr.TotalsByModel()["stub"]; by.InputTokens != wantSubIn || by.Turns != 2 {
		t.Errorf("parent TotalsByModel()[stub] = %+v, want 2 turns / %d in", by, wantSubIn)
	}

	last, ok := parentTr.Last()
	if !ok || last.Model != parentModel || last.InputTokens != parentFill {
		t.Errorf("parent Last() = (%+v, %v), want {%s, %d in}", last, ok, parentModel, parentFill)
	}
	if got := parentTr.ContextWindowSize(); got != usage.ContextWindowSizeFor(parentModel) {
		t.Errorf("parent ContextWindowSize() = %d, want %d", got, usage.ContextWindowSizeFor(parentModel))
	}
	if got := parentTr.PendingContextBytes(); got != pendingBytes {
		t.Errorf("parent PendingContextBytes() = %d, want %d", got, pendingBytes)
	}
	if used, est := parentTr.ContextWindowUsedEstimated(); !est || used != beforeUsed {
		t.Errorf("parent ContextWindowUsedEstimated() = (%d, %v), want (%d, true)", used, est, beforeUsed)
	}
	if onAppendCount != 0 || onSideAppendCount != 2 {
		t.Errorf("callbacks: onAppend=%d onSideAppend=%d, want 0/2", onAppendCount, onSideAppendCount)
	}
}

// TestRunAutonomous_WithTrackerAndSideTracker keeps the subagent's own tracker
// recording normal turns (for its own compaction/context gauge) while billing
// the parent tracker as side usage, without double-counting RunResult.CostUSD.
func TestRunAutonomous_WithTrackerAndSideTracker(t *testing.T) {
	t.Parallel()
	parentTr := usage.NewTracker()
	parentTr.AppendUsage("claude-opus-5", usage.TurnUsage{InputTokens: 50_000, OutputTokens: 100}, usage.Pricing{InputPerMTok: 10})
	ownTr := usage.NewTracker()

	llm := &stubLLM{scenarios: []scenarioFn{
		textTurn("step", 20_000, 300),
		doneCallTurn("done"),
		textTurn("ok", 22_000, 100),
	}}
	price := usage.Pricing{InputPerMTok: 1.0, OutputPerMTok: 4.0}
	res, err := Run(context.Background(),
		buildAgent(llm, "dual-tracker"),
		"go",
		WithTracker(ownTr, price),
		WithSideTracker(parentTr, price),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	wantCost := price.CostUSD(42_000, 400)
	if math.Abs(res.CostUSD-wantCost) > 1e-9 {
		t.Errorf("RunResult.CostUSD = %v, want %v (must not double-count across both trackers)", res.CostUSD, wantCost)
	}
	ownLast, ok := ownTr.Last()
	if !ok || ownLast.Model != "stub" || ownLast.InputTokens != 22_000 || ownLast.Side {
		t.Errorf("ownTr.Last() = (%+v, %v), want normal subagent turn {stub, 22000 in, Side=false}", ownLast, ok)
	}
	parentLast, ok := parentTr.Last()
	if !ok || parentLast.Model != "claude-opus-5" || parentLast.InputTokens != 50_000 {
		t.Errorf("parentTr.Last() = (%+v, %v), want parent turn {claude-opus-5, 50000 in}", parentLast, ok)
	}
	if tot := parentTr.Totals(); tot.InputTokens != 92_000 || tot.Turns != 3 {
		t.Errorf("parentTr.Totals() = %+v, want 3 turns / 92000 in", tot)
	}
}

// TestRunAutonomous_WithSideTrackerEnforcesMaxCost pins WithMaxCost enforcement
// both when WithSideTracker is the sole pricing source and when WithTracker
// carries zero pricing alongside a priced WithSideTracker (#1203).
func TestRunAutonomous_WithSideTrackerEnforcesMaxCost(t *testing.T) {
	t.Parallel()
	price := usage.Pricing{InputPerMTok: 10.0, OutputPerMTok: 20.0}
	cases := []struct {
		name    string
		withOwn bool
	}{
		{name: "side_tracker_only", withOwn: false},
		{name: "zero_priced_own_plus_priced_side", withOwn: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parentTr := usage.NewTracker()
			ownTr := usage.NewTracker()
			llm := &stubLLM{scenarios: []scenarioFn{
				textTurn("expensive", 100_000, 0), // $1.00
				textTurn("should-not-run", 100_000, 0),
			}}
			opts := []Option{
				WithMaxTurns(5),
				WithMaxCost(0.50),
				WithSideTracker(parentTr, price),
			}
			if tc.withOwn {
				opts = append(opts, WithTracker(ownTr, usage.Pricing{}))
			}
			res, err := Run(context.Background(), buildAgent(llm, "maxcost"), "go", opts...)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if res.Reason != StopReasonMaxCost {
				t.Errorf("Reason = %q, want %q", res.Reason, StopReasonMaxCost)
			}
			if res.Turns != 1 {
				t.Errorf("Turns = %d, want 1", res.Turns)
			}
			if math.Abs(res.CostUSD-1.0) > 1e-9 {
				t.Errorf("CostUSD = %v, want 1.0", res.CostUSD)
			}
			if tc.withOwn && math.Abs(ownTr.Totals().CostUSD-1.0) > 1e-9 {
				t.Errorf("ownTr.Totals().CostUSD = %v, want 1.0 (fallback to sidePricing)", ownTr.Totals().CostUSD)
			}
		})
	}
}

// TestRunAutonomous_WithSideTrackerPreservesChildBackendPricing proves that
// refreshing side-usage pricing against a multi-backend catalog preserves the
// child backend carried on WithSideTracker's Pricing rather than falling back
// to a different parent/default backend rate for the same model ID (#1203).
func TestRunAutonomous_WithSideTrackerPreservesChildBackendPricing(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Model: config.ModelConfig{Provider: "house-a"},
		Providers: []profile.Profile{
			{
				Name: "house-a", Extends: "vllm", BaseURL: "http://10.0.0.2:8000/v1",
				Models: []profile.Model{{ID: "shared-model", Rates: &profile.Rates{InputPerMTok: 1, OutputPerMTok: 2}}},
			},
			{
				Name: "house-b", Extends: "vllm", BaseURL: "http://10.0.0.3:8000/v1",
				Models: []profile.Model{{ID: "shared-model", Rates: &profile.Rates{InputPerMTok: 5, OutputPerMTok: 10}}},
			},
		},
	}
	cat, err := pricing.NewCatalog(pricing.Options{Declared: usage.DeclaredRates(cfg)})
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	houseBRate := usage.PriceOnCatalog(cat, "house-b", "shared-model")
	if houseBRate.InputPerMTok != 5 || houseBRate.Backend != "house-b" {
		t.Fatalf("houseBRate = %+v, want InputPerMTok=5 Backend=house-b", houseBRate)
	}

	parentTr := usage.NewTracker()
	llm := &versionedStubLLM{
		requested: "shared-model",
		served:    []string{"shared-model", "shared-model"},
		inTok:     1_000_000,
		outTok:    0,
	}
	build := func(extras []tool.Tool) (*agent.Agent, error) {
		return agent.New(llm,
			agent.WithMode(agent.ModeAutonomous),
			agent.WithTools(extras),
			agent.WithBillingBackend("house-a"), // parent/default differs from side pricing's backend
			agent.WithPricingCatalog(cat),
		)
	}
	// MaxCost=$3 sits between house-a ($1/turn) and house-b ($5/turn): stops
	// after 1 turn only when house-b's backend rate is preserved.
	res, err := Run(context.Background(), build, "work",
		WithMaxTurns(3),
		WithMaxCost(3.0),
		WithSideTracker(parentTr, houseBRate),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Reason != StopReasonMaxCost || res.Turns != 1 {
		t.Errorf("res = (Reason=%q Turns=%d Cost=%.4f), want StopReasonMaxCost after 1 turn", res.Reason, res.Turns, res.CostUSD)
	}
	if math.Abs(res.CostUSD-5.0) > 1e-9 || math.Abs(parentTr.Totals().CostUSD-5.0) > 1e-9 {
		t.Errorf("billed cost: RunResult=%.4f parentTr=%.4f, want 5.0000 (house-b rate)", res.CostUSD, parentTr.Totals().CostUSD)
	}
	if turns := parentTr.All(); len(turns) != 1 || !turns[0].Side || turns[0].Backend != "house-b" {
		t.Errorf("parentTr turns = %+v, want 1 Side turn on Backend=house-b", turns)
	}
}

// TestRunAutonomous_SidePricingPreservesBackendWhenRatesZero proves that a
// zero-rate sidePricing carrying an explicit Backend (e.g.
// Pricing{Backend: "house-b"}) keeps that backend after falling back to an
// empty cfg.pricing instead of dropping it and falling back to the agent's
// BillingBackend (#1203, #1548).
func TestRunAutonomous_SidePricingPreservesBackendWhenRatesZero(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Model: config.ModelConfig{Provider: "house-a"},
		Providers: []profile.Profile{
			{
				Name: "house-a", Extends: "vllm", BaseURL: "http://10.0.0.2:8000/v1",
				Models: []profile.Model{{ID: "shared-model", Rates: &profile.Rates{InputPerMTok: 1, OutputPerMTok: 2}}},
			},
			{
				Name: "house-b", Extends: "vllm", BaseURL: "http://10.0.0.3:8000/v1",
				Models: []profile.Model{{ID: "shared-model", Rates: &profile.Rates{InputPerMTok: 5, OutputPerMTok: 10}}},
			},
		},
	}
	cat, err := pricing.NewCatalog(pricing.Options{Declared: usage.DeclaredRates(cfg)})
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}

	parentTr := usage.NewTracker()
	llm := &versionedStubLLM{
		requested: "shared-model",
		served:    []string{"shared-model"},
		inTok:     1_000_000,
	}
	build := func(extras []tool.Tool) (*agent.Agent, error) {
		return agent.New(llm,
			agent.WithMode(agent.ModeAutonomous),
			agent.WithTools(extras),
			agent.WithBillingBackend("house-a"),
			agent.WithPricingCatalog(cat),
		)
	}
	res, err := Run(context.Background(), build, "work",
		WithMaxTurns(1),
		WithSideTracker(parentTr, usage.Pricing{Backend: "house-b"}),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if math.Abs(res.CostUSD-5.0) > 1e-9 || math.Abs(parentTr.Totals().CostUSD-5.0) > 1e-9 {
		t.Errorf("billed cost: RunResult=%.4f parentTr=%.4f, want 5.0000 (house-b rate)", res.CostUSD, parentTr.Totals().CostUSD)
	}
	if turns := parentTr.All(); len(turns) != 1 || !turns[0].Side || turns[0].Backend != "house-b" {
		t.Errorf("parentTr turns = %+v, want 1 Side turn on Backend=house-b", turns)
	}

	// Also verify paired WithTracker(ownTr, houseARate) + WithSideTracker(parentTr, Pricing{Backend: "house-b"})
	// keeps each tracker on its own backend rather than clobbering house-b with house-a.
	houseARate := usage.PriceOnCatalog(cat, "house-a", "shared-model")
	ownTr := usage.NewTracker()
	parentTr2 := usage.NewTracker()
	llm2 := &versionedStubLLM{
		requested: "shared-model",
		served:    []string{"shared-model"},
		inTok:     1_000_000,
	}
	build2 := func(extras []tool.Tool) (*agent.Agent, error) {
		return agent.New(llm2,
			agent.WithMode(agent.ModeAutonomous),
			agent.WithTools(extras),
			agent.WithBillingBackend("house-a"),
			agent.WithPricingCatalog(cat),
		)
	}
	if _, err := Run(context.Background(), build2, "work",
		WithMaxTurns(1),
		WithTracker(ownTr, houseARate),
		WithSideTracker(parentTr2, usage.Pricing{Backend: "house-b"}),
	); err != nil {
		t.Fatalf("Run(paired): %v", err)
	}
	if math.Abs(ownTr.Totals().CostUSD-1.0) > 1e-9 {
		t.Errorf("ownTr CostUSD = %.4f, want 1.0000 (house-a)", ownTr.Totals().CostUSD)
	}
	if math.Abs(parentTr2.Totals().CostUSD-5.0) > 1e-9 {
		t.Errorf("parentTr2 CostUSD = %.4f, want 5.0000 (house-b preserved over own house-a)", parentTr2.Totals().CostUSD)
	}
	if turns := parentTr2.All(); len(turns) != 1 || !turns[0].Side || turns[0].Backend != "house-b" {
		t.Errorf("parentTr2 turns = %+v, want 1 Side turn on Backend=house-b", turns)
	}
}

// TestRunAutonomous_CacheOnlyPricingTrackerLessMatchesTracked pins that a
// caller supplying cache-only pricing (InputPerMTok=0, OutputPerMTok=0,
// CachedInputPerMTok>0) gets identical cost accounting on tracker-less and
// tracked runs while omitting WithPricing stays unbilled (#1203, #1548).
func TestRunAutonomous_CacheOnlyPricingTrackerLessMatchesTracked(t *testing.T) {
	// Not parallel: verifies behavior with no process-wide catalog installed.
	usage.SetCatalog(nil)
	t.Cleanup(func() { usage.SetCatalog(nil) })

	cacheOnly := usage.Pricing{CachedInputPerMTok: 0.30}
	wantCost := 0.30 // 1,000,000 cached tokens @ $0.30/MTok

	runWith := func(opts ...Option) RunResult {
		t.Helper()
		llm := &versionedStubLLM{
			requested: "custom-cache-model",
			served:    []string{"custom-cache-model"},
			inTok:     1_000_000,
			cachedTok: 1_000_000,
		}
		build := func(extras []tool.Tool) (*agent.Agent, error) {
			return agent.New(llm, agent.WithMode(agent.ModeAutonomous), agent.WithTools(extras))
		}
		res, err := Run(context.Background(), build, "work", append([]Option{WithMaxTurns(1)}, opts...)...)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		return res
	}

	tr := usage.NewTracker()
	tracked := runWith(WithTracker(tr, cacheOnly))
	untracked := runWith(WithPricing(cacheOnly))
	omitted := runWith()

	if math.Abs(tracked.CostUSD-wantCost) > 1e-9 {
		t.Errorf("tracked CostUSD = %.6f, want %.6f", tracked.CostUSD, wantCost)
	}
	if math.Abs(untracked.CostUSD-wantCost) > 1e-9 {
		t.Errorf("tracker-less WithPricing(cacheOnly) CostUSD = %.6f, want %.6f (must match tracked)", untracked.CostUSD, wantCost)
	}
	if omitted.CostUSD != 0 {
		t.Errorf("omitted WithPricing CostUSD = %.6f, want 0", omitted.CostUSD)
	}
}

func TestMergeFallbackPricing_SameBackendInheritsRatesCrossBackendIsolates(t *testing.T) {
	t.Parallel()
	same := mergeFallbackPricing(
		usage.Pricing{Backend: "house-a"},
		usage.Pricing{Backend: "house-a", InputPerMTok: 2.5},
	)
	if same.InputPerMTok != 2.5 || same.Backend != "house-a" {
		t.Errorf("same-backend fallback = %+v, want InputPerMTok=2.5 Backend=house-a", same)
	}
	cross := mergeFallbackPricing(
		usage.Pricing{Backend: "house-b"},
		usage.Pricing{Backend: "house-a", InputPerMTok: 2.5},
	)
	if cross.InputPerMTok != 0 || cross.Backend != "house-b" {
		t.Errorf("cross-backend fallback = %+v, want InputPerMTok=0 Backend=house-b", cross)
	}
}
