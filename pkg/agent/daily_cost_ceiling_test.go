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
	"math"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

func TestDailyCostCeiling_PostTurnTripAndPreflightRefusal(t *testing.T) {
	t.Parallel()
	var dailySpend atomic.Int64 // stored in micro-dollars
	dailySpend.Store(45_000_000)

	llm := &countedCostLLM{
		name: pricedModel,
		response: &adkmodel.LLMResponse{
			Content:      genai.NewContentFromText("hello", genai.RoleModel),
			TurnComplete: true,
		},
	}
	tr := usage.NewTracker()
	a, err := New(llm,
		WithSession("u-daily", "s-daily-trip"),
		WithUsageTracker(tr),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 50.0}),
		WithDailySpendSource(func(context.Context) (float64, error) {
			return float64(dailySpend.Load()) / 1e6, nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var rec terminalRecorder
	rec.attachTo(a)

	// First turn starts under the $50 cap, then bills $6 pushing daily spend
	// across $51 before post-turn enforcement runs.
	for _, err := range a.Run(context.Background(), "turn 1") {
		if err != nil {
			t.Fatalf("turn 1 unexpected error: %v", err)
		}
		tr.Append(pricedModel, 1_000_000, 0, usage.Pricing{InputPerMTok: 6.0})
		dailySpend.Store(51_000_000)
	}
	if llm.callCount() != 1 {
		t.Fatalf("turn 1 model calls = %d, want 1", llm.callCount())
	}
	tripped, reason := a.CostCeilingTripped()
	if !tripped || !strings.Contains(reason, "daily cost ceiling exceeded") {
		t.Fatalf("CostCeilingTripped = (%v, %q), want tripped daily reason", tripped, reason)
	}
	trips := rec.guardrailTrips()
	if len(trips) != 1 || trips[0].Guardrail != wire.GuardrailCostCeiling {
		t.Fatalf("guardrail trips = %+v, want 1 cost_ceiling trip", trips)
	}

	// Next turn is refused at preflight without invoking the model.
	var turn2Err error
	for _, err := range a.Run(context.Background(), "turn 2") {
		if err != nil {
			turn2Err = err
		}
	}
	if !IsCostCeilingExceeded(turn2Err) {
		t.Fatalf("turn 2 err = %v, want IsCostCeilingExceeded", turn2Err)
	}
	if llm.callCount() != 1 {
		t.Fatalf("turn 2 invoked model despite daily trip (calls=%d)", llm.callCount())
	}
}

func TestDailyCostCeiling_PreflightsInputEstimateBeforeModelCall(t *testing.T) {
	t.Parallel()
	modelName := pricedModel
	price := usage.PriceFor(modelName, nil)
	if price.Unpriced || price.InputPerMTok <= 0 {
		t.Fatalf("test model %q has no input price: %+v", modelName, price)
	}
	const inputTokens = 100_000
	estimatedCost := price.CostUSD(inputTokens, 0)

	// Set daily ceiling to $10.00 and prior rolling spend so remaining headroom
	// is half of the estimated input cost of the next request.
	const dailyCap = 10.0
	var priorSpend atomic.Int64 // micro-USD
	priorSpend.Store(int64((dailyCap - estimatedCost/2) * 1e6))

	tr := usage.NewTracker()
	llm := &countedCostLLM{
		name: modelName,
		response: &adkmodel.LLMResponse{
			Content: genai.NewContentFromText("done", genai.RoleModel),
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount: inputTokens,
			},
			TurnComplete: true,
		},
	}
	a, err := New(llm,
		WithSession("u-daily-pf", "s-daily-pf"),
		WithUsageTracker(tr),
		WithCostCeiling(CostCeiling{MaxDailyUSD: dailyCap}),
		WithDailySpendSource(func(context.Context) (float64, error) {
			return float64(priorSpend.Load()) / 1e6, nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var rec terminalRecorder
	rec.attachTo(a)

	// Large prompt whose estimated input cost exceeds remaining daily headroom.
	// Actual rolling spend (priorSpend) is still BELOW dailyCap, so preflight
	// must refuse the request and cut the turn WITHOUT latching a permanent
	// session halt (#1275).
	hugePrompt := strings.Repeat("word ", inputTokens)
	var runErr error
	for _, err := range a.Run(context.Background(), hugePrompt) {
		if err != nil {
			runErr = err
		}
	}
	if !errors.Is(runErr, context.Canceled) {
		t.Fatalf("Run err = %v, want context.Canceled from preflight cut", runErr)
	}
	if llm.callCount() != 0 {
		t.Fatalf("model was called %d times; preflight should have refused before sending", llm.callCount())
	}
	if tripped, reason := a.CostCeilingTripped(); tripped {
		t.Fatalf("estimate-only daily preflight latched permanent halt: %q", reason)
	}
	assertOneTrip(t, &rec, wire.GuardrailCostCeiling, true)

	// Because the session was NOT permanently halted, once rolling headroom
	// opens up (older spend ages out) the next turn runs with NO manual reset.
	priorSpend.Store(0)
	for _, err := range a.Run(context.Background(), "hi") {
		if err != nil {
			t.Fatalf("subsequent turn failed after non-latching estimate refusal: %v", err)
		}
	}
	if llm.callCount() != 1 {
		t.Fatalf("model calls after headroom reopened = %d, want 1", llm.callCount())
	}
}

func TestDailyCostCeiling_PreflightLatchesHaltOnlyWhenActualSpendReachesCap(t *testing.T) {
	t.Parallel()
	var dailySpend atomic.Int64 // micro-USD
	dailySpend.Store(5_000_000) // $5 < $10 cap at Run entry

	llm := &countedCostLLM{
		name: pricedModel,
		response: &adkmodel.LLMResponse{
			Content:      genai.NewContentFromText("done", genai.RoleModel),
			TurnComplete: true,
		},
	}
	tr := usage.NewTracker()
	a, err := New(llm,
		WithSession("u-daily-actual", "s-daily-actual"),
		WithUsageTracker(tr),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 10.0}),
		WithDailySpendSource(func(context.Context) (float64, error) {
			return float64(dailySpend.Load()) / 1e6, nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.snapshotTurnStartCost()
	// This session bills a call pushing actual rolling spend across the $10 cap
	// before the next pre-request preflight runs -> latches permanent halt.
	tr.Append(pricedModel, 1_000_000, 0, usage.Pricing{InputPerMTok: 5.5})
	dailySpend.Store(10_500_000)
	req := &adkmodel.LLMRequest{
		Model:    pricedModel,
		Contents: []*genai.Content{genai.NewContentFromText("small prompt", genai.RoleUser)},
	}
	if _, err := a.preflightCostCeilingRequest(preflightCall{ctx: context.Background(), req: req, model: pricedModel}); !errors.Is(err, context.Canceled) {
		t.Fatalf("preflight err = %v, want context.Canceled when actual rolling spend >= cap", err)
	}
	if tripped, reason := a.CostCeilingTripped(); !tripped || !strings.Contains(reason, "daily cost ceiling exceeded") {
		t.Fatalf("CostCeilingTripped = (%v, %q), want latched daily halt when this session crossed cap", tripped, reason)
	}
}

func TestDailyCostCeiling_TransientStoreErrorFailsClosedWithoutLatchingHalt(t *testing.T) {
	t.Parallel()
	var failDB atomic.Bool
	failDB.Store(true)
	dbErr := errors.New("sqlite busy")

	llm := &countedCostLLM{
		name: pricedModel,
		response: &adkmodel.LLMResponse{
			Content:      genai.NewContentFromText("recovered", genai.RoleModel),
			TurnComplete: true,
		},
	}
	a, err := New(llm,
		WithSession("u-daily-err", "s-daily-err"),
		WithUsageTracker(usage.NewTracker()),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 50.0}),
		WithDailySpendSource(func(context.Context) (float64, error) {
			if failDB.Load() {
				return 0, dbErr
			}
			return 10.0, nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// While DB is failing: preflight refuses, GuardrailHalted + costCeilingReached
	// fail closed, and WouldRetripDailyCostCeiling returns the error.
	if halted, _ := a.GuardrailHalted(); !halted {
		t.Error("GuardrailHalted = false while daily spend query fails; want fail-closed true")
	}
	if !a.costCeilingReached() {
		t.Error("costCeilingReached = false while daily spend query fails; want fail-closed true")
	}
	if retrip, _, _, err := a.WouldRetripDailyCostCeiling(context.Background()); err == nil || !retrip {
		t.Errorf("WouldRetripDailyCostCeiling = (%v, %v), want (true, non-nil err)", retrip, err)
	}
	var turnErr error
	for _, err := range a.Run(context.Background(), "hello") {
		if err != nil {
			turnErr = err
		}
	}
	if !errors.Is(turnErr, dbErr) {
		t.Fatalf("Run err while DB down = %v, want wrapped %v", turnErr, dbErr)
	}
	if llm.callCount() != 0 {
		t.Fatalf("model called %d times while DB down; want 0", llm.callCount())
	}
	// Crucial: transient DB error must NOT permanently latch costCeilingExceeded.
	if tripped, reason := a.CostCeilingTripped(); tripped {
		t.Fatalf("transient DB error latched permanent halt: %q", reason)
	}

	// Once DB recovers, the session runs cleanly with no manual reset.
	failDB.Store(false)
	if halted, _ := a.GuardrailHalted(); halted {
		t.Error("GuardrailHalted still true after DB recovered under cap")
	}
	for _, err := range a.Run(context.Background(), "hello again") {
		if err != nil {
			t.Fatalf("Run after DB recovery failed: %v", err)
		}
	}
	if llm.callCount() != 1 {
		t.Fatalf("model calls after recovery = %d, want 1", llm.callCount())
	}
}

func TestDailyCostCeiling_FallbackToOwnTrackerRolling24h(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	tr := usage.NewTracker()
	tr.RestoreTurns(
		usage.Turn{Model: pricedModel, CostUSD: 80.0, At: now.Add(-25 * time.Hour)},
		usage.Turn{Model: pricedModel, CostUSD: 15.0, At: now.Add(-2 * time.Hour)},
	)
	a, err := New(&countedCostLLM{name: pricedModel},
		WithSession("u-fallback", "s-fallback"),
		WithUsageTracker(tr),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 20.0}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.dailyClock = func() time.Time { return now }

	spent, err := a.DailyCostUSD(context.Background())
	if err != nil {
		t.Fatalf("DailyCostUSD: %v", err)
	}
	if spent != 15.0 {
		t.Fatalf("DailyCostUSD = %v, want 15.0 (excluding 25h-old $80 turn)", spent)
	}
	if retrip, _, _, err := a.WouldRetripDailyCostCeiling(context.Background()); err != nil || retrip {
		t.Fatalf("WouldRetripDailyCostCeiling = (%v, %v), want (false, nil)", retrip, err)
	}
}

func TestDailyCostCeiling_AddBudgetAndPersistAcrossRestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "daily-persist.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	dailySource := func(context.Context) (float64, error) { return 52.0, nil }
	llm := &countedCostLLM{
		name: pricedModel,
		response: &adkmodel.LLMResponse{
			Content:      genai.NewContentFromText("ok", genai.RoleModel),
			TurnComplete: true,
		},
	}
	first, err := New(llm,
		WithEventLog(h),
		WithSession("u-persist", "s-daily-persist"),
		WithUsageTracker(usage.NewTracker()),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 50.0}),
		WithDailySpendSource(dailySource),
	)
	if err != nil {
		t.Fatalf("New first: %v", err)
	}
	if _, err := h.Service.Create(ctx, &session.CreateRequest{
		AppName: first.AppName(), UserID: "u-persist", SessionID: "s-daily-persist",
	}); err != nil {
		t.Fatalf("Create session: %v", err)
	}

	// Trip + raise daily cap by $10 -> $60, then persist.
	if _, err := first.AddDailyCostBudget(10.0); err != nil {
		t.Fatalf("AddDailyCostBudget: %v", err)
	}
	first.RecordGuardrailResetWithDaily([]string{wire.GuardrailCostCeiling}, 0, 10.0, "operator@example.com")

	// Restarted agent restores the +$10 daily extension -> effective cap $60.
	restarted, err := New(llm,
		WithEventLog(h),
		WithSession("u-persist", "s-daily-persist"),
		WithUsageTracker(usage.NewTracker()),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 50.0}),
		WithDailySpendSource(dailySource),
	)
	if err != nil {
		t.Fatalf("New restarted: %v", err)
	}
	if err := restarted.RestoreGuardrails(ctx); err != nil {
		t.Fatalf("RestoreGuardrails: %v", err)
	}
	if got := restarted.CostCeilingLimits().MaxDailyUSD; got != 60.0 {
		t.Fatalf("restarted MaxDailyUSD = %v, want 60.0", got)
	}
	for _, err := range restarted.Run(ctx, "after raise") {
		if err != nil {
			t.Fatalf("Run after restored daily budget raise failed: %v", err)
		}
	}
	if llm.callCount() != 1 {
		t.Fatalf("restarted model calls = %d, want 1", llm.callCount())
	}
}

func TestDailyCostCeiling_NilTrackerDoesNotLeakPreflightEstimates(t *testing.T) {
	t.Parallel()
	price := usage.PriceFor(pricedModel, nil)
	if price.Unpriced || price.InputPerMTok <= 0 {
		t.Fatalf("test model %q has no input price: %+v", pricedModel, price)
	}
	// Each call's estimated input cost is ~0.05; daily cap is 0.12 so two
	// sequential calls at dailySpend 0.00 -> 0.05 both fit (0.05 + 0.05 = 0.10 < 0.12),
	// whereas leaking Call 1's estimate would falsely project 0.05 + 0.05 + 0.05 = 0.15 >= 0.12.
	var dailySpend atomic.Int64 // micro-USD
	a, err := New(&countedCostLLM{name: pricedModel},
		WithSession("u-nil-tr", "s-nil-tr"),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 0.12}),
		WithDailySpendSource(func(context.Context) (float64, error) {
			return float64(dailySpend.Load()) / 1e6, nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.snapshotTurnStartCost()
	req := &adkmodel.LLMRequest{
		Model:    pricedModel,
		Contents: []*genai.Content{genai.NewContentFromText(strings.Repeat("word ", 50_000), genai.RoleUser)},
	}
	rel1, err := a.preflightCostCeilingRequest(preflightCall{ctx: context.Background(), req: req, model: pricedModel})
	if err != nil {
		t.Fatalf("preflight call 1: %v", err)
	}
	rel1(true)
	a.mu.Lock()
	leaked := len(a.turnPreflightEstimates)
	a.mu.Unlock()
	if leaked != 0 {
		t.Fatalf("nil-tracker release retained %d unretirable preflight estimates, want 0", leaked)
	}
	dailySpend.Store(50_000) // $0.05 committed to external daily source
	rel2, err := a.preflightCostCeilingRequest(preflightCall{ctx: context.Background(), req: req, model: pricedModel})
	if err != nil {
		t.Fatalf("preflight call 2 falsely refused after call 1 settled: %v", err)
	}
	rel2(true)
}

func TestDailyCostCeiling_AddBudgetRejectsNaNAndInf(t *testing.T) {
	t.Parallel()
	a, err := New(&countedCostLLM{name: pricedModel},
		WithCostCeiling(CostCeiling{MaxDailyUSD: 50}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, bad := range []float64{0, -5, math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, err := a.AddDailyCostBudget(bad); err == nil {
			t.Errorf("AddDailyCostBudget(%v) = nil, want error", bad)
		}
	}
	if got := a.CostCeilingLimits().MaxDailyUSD; got != 50 {
		t.Fatalf("MaxDailyUSD mutated to %v after rejected calls, want 50", got)
	}
}

func TestDailyCostCeiling_RunOneShotSharesEventLogSpend(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "oneshot-daily.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	// 100K input tokens of pricedModel costs > $0; set daily cap just below 2x one call
	// so RunOneShot #1 succeeds and persists its spend, and RunOneShot #2 is refused at preflight.
	price := usage.PriceFor(pricedModel, nil)
	const inTok = 1_000_000
	callCost := price.CostUSD(inTok, 0)
	dailyCap := callCost * 0.5

	llm := &countedCostLLM{
		name: pricedModel,
		response: &adkmodel.LLMResponse{
			Content: genai.NewContentFromText("done", genai.RoleModel),
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount: inTok,
				TotalTokenCount:  inTok,
			},
			TurnComplete: true,
		},
	}
	baseCfg := func(sid string) OneShotConfig {
		zero := 0.0
		return OneShotConfig{
			Model:     llm,
			EventLog:  h,
			SessionID: sid,
			Config: &config.Config{
				Agent: config.AgentConfig{
					MaxSessionCostUSD: &zero,
					MaxDailyCostUSD:   &dailyCap,
				},
			},
		}
	}

	// Run 1 starts at $0 daily spend -> succeeds and records callCost (> dailyCap) to EventLog.Spend.
	if _, err := RunOneShot(ctx, baseCfg("oneshot-1"), "first"); err != nil {
		t.Fatalf("RunOneShot #1: %v", err)
	}
	st, err := h.Spend.FoldSince(ctx, DefaultAppName, time.Now().UTC().Add(-DailyCostWindow))
	if err != nil || st.Session.CostUSD < dailyCap {
		t.Fatalf("EventLog.Spend after RunOneShot #1 = (%+v, %v), want >= %v", st.Session, err, dailyCap)
	}

	// Run 2 (distinct session on the same EventLog) sees Run 1's durable spend and refuses at preflight.
	callsBefore := llm.callCount()
	_, err = RunOneShot(ctx, baseCfg("oneshot-2"), "second")
	if !IsCostCeilingExceeded(err) {
		t.Fatalf("RunOneShot #2 err = %v, want IsCostCeilingExceeded", err)
	}
	if llm.callCount() != callsBefore {
		t.Fatalf("RunOneShot #2 invoked model despite exceeded daily cap")
	}
}

func TestDailyCostCeiling_RunOneShotInMemoryProcessWide(t *testing.T) {
	// Not parallel: exercises process-wide defaultFacadeDailySpend.
	defaultFacadeDailySpend.reset()
	t.Cleanup(defaultFacadeDailySpend.reset)

	ctx := context.Background()
	price := usage.PriceFor(pricedModel, nil)
	const inTok = 1_000_000
	callCost := price.CostUSD(inTok, 0)
	// Cap allows one call (~callCost) but blocks the second call once call 1 bills >= cap/2?
	// Specifically: set cap = callCost * 1.5 so call 1 (1x) succeeds, call 2 (would be 2x) exceeds on preflight/post-turn!
	// Even clearer: set cap = callCost * 0.8 -> call 1 starts at $0 (input est ~0 -> actually tiny prompt),
	// bills callCost (> cap), and call 2 is refused at preflight before invoking the model!
	dailyCap := callCost * 0.8
	zero := 0.0

	llm := &countedCostLLM{
		name: pricedModel,
		response: &adkmodel.LLMResponse{
			Content: genai.NewContentFromText("ok", genai.RoleModel),
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount: inTok,
				TotalTokenCount:  inTok,
			},
			TurnComplete: true,
		},
	}
	cfg := OneShotConfig{
		Model: llm,
		Config: &config.Config{
			Agent: config.AgentConfig{
				MaxSessionCostUSD: &zero,
				MaxDailyCostUSD:   &dailyCap,
			},
		},
	}

	if _, err := RunOneShot(ctx, cfg, "first in-memory call"); err != nil {
		t.Fatalf("RunOneShot #1: %v", err)
	}
	callsBefore := llm.callCount()
	_, err := RunOneShot(ctx, cfg, "second in-memory call")
	if !IsCostCeilingExceeded(err) {
		t.Fatalf("RunOneShot #2 err = %v, want IsCostCeilingExceeded across in-memory calls", err)
	}
	if llm.callCount() != callsBefore {
		t.Fatalf("RunOneShot #2 invoked model despite exceeded in-memory process-wide daily cap")
	}
}

func TestDailyCostCeiling_RunOneShotDurableBuffersFailedAppend(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "oneshot-retry.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	price := usage.PriceFor(pricedModel, nil)
	const inTok = 1_000_000
	callCost := price.CostUSD(inTok, 0)
	dailyCap := callCost * 0.8
	zero := 0.0

	llm := &countedCostLLM{
		name: pricedModel,
		response: &adkmodel.LLMResponse{
			Content: genai.NewContentFromText("ok", genai.RoleModel),
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount: inTok,
				TotalTokenCount:  inTok,
			},
			TurnComplete: true,
		},
	}
	mkCfg := func(sid string) OneShotConfig {
		return OneShotConfig{
			Model:     llm,
			EventLog:  h,
			SessionID: sid,
			Config: &config.Config{
				Agent: config.AgentConfig{
					MaxSessionCostUSD: &zero,
					MaxDailyCostUSD:   &dailyCap,
				},
			},
		}
	}

	// Simulate transient SpendStore write failure during RunOneShot #1.
	if err := h.DB.Exec(`CREATE TRIGGER block_facade_spend BEFORE INSERT ON agent_budget_spend BEGIN SELECT RAISE(ABORT, 'simulated write failure'); END`).Error; err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	if _, err := RunOneShot(ctx, mkCfg("os-retry-1"), "first"); err != nil {
		t.Fatalf("RunOneShot #1: %v", err)
	}

	// Even with writes still failing, RunOneShot #2 must see Run #1's buffered spend and refuse!
	callsBefore := llm.callCount()
	if _, err := RunOneShot(ctx, mkCfg("os-retry-2"), "second"); !IsCostCeilingExceeded(err) {
		t.Fatalf("RunOneShot #2 during write outage err = %v, want IsCostCeilingExceeded", err)
	}
	if llm.callCount() != callsBefore {
		t.Fatal("RunOneShot #2 invoked model while buffered spend exceeded daily cap")
	}

	// Lift the write failure -> next total flushes the buffered spend cleanly with no double-count.
	if err := h.DB.Exec(`DROP TRIGGER block_facade_spend`).Error; err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	got, err := facadeDurableSpendTotal(ctx, h.Spend, DefaultAppName)
	if err != nil {
		t.Fatalf("facadeDurableSpendTotal after recovery: %v", err)
	}
	if math.Abs(got-callCost) > 1e-6 {
		t.Fatalf("facadeDurableSpendTotal after recovery = %v, want %v (no double-count)", got, callCost)
	}
}

func TestDailyCostCeiling_UnestimableDailyPreflightDoesNotLatchHalt(t *testing.T) {
	t.Parallel()
	a, err := New(&countedCostLLM{name: pricedModel},
		WithSession("u-unest", "s-unest"),
		WithUsageTracker(usage.NewTracker()),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 50.0}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = a.refuseUnestimablePreflight(1, false, true, 0, CostCeiling{MaxDailyUSD: 50.0}, errors.New("bad part"))
	if err == nil {
		t.Fatal("refuseUnestimablePreflight returned nil, want refusal error")
	}
	if tripped, reason := a.CostCeilingTripped(); tripped {
		t.Fatalf("unestimable input under daily-only cap latched permanent halt: %q", reason)
	}
}

func TestDailyCostCeiling_FallbackPreflightReadsTrackerAtomicallyInsideLock(t *testing.T) {
	t.Parallel()
	price := usage.PriceFor(pricedModel, nil)
	const inTok = 50_000
	estCost := price.CostUSD(inTok, 0)
	dailyCap := estCost * 1.5

	tr := usage.NewTracker()
	a, err := New(&countedCostLLM{name: pricedModel},
		WithSession("u-atomic", "s-atomic"),
		WithUsageTracker(tr),
		WithCostCeiling(CostCeiling{MaxDailyUSD: dailyCap}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.snapshotTurnStartCost()
	// Simulate a concurrent child settling $estCost into tr right after
	// preflightTurnRequest finishes estimating inputCost and BEFORE reserveOrRefusePreflight
	// acquires a.mu. Because fallback daily spend is read inside a.mu, the combined
	// spend (estCost + estCost = 2*estCost >= 1.5*estCost) must be refused!
	a.testPreflightBeforeReserve = func() {
		tr.AppendSideUsage(pricedModel, usage.TurnUsage{InputTokens: inTok}, price)
	}
	req := &adkmodel.LLMRequest{
		Model:    pricedModel,
		Contents: []*genai.Content{genai.NewContentFromText(strings.Repeat("word ", inTok), genai.RoleUser)},
	}
	_, err = a.preflightCostCeilingRequest(preflightCall{ctx: context.Background(), req: req, model: pricedModel})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("preflight err = %v, want context.Canceled after concurrent tracker append", err)
	}
	if tripped, reason := a.CostCeilingTripped(); tripped {
		t.Fatalf("estimate-driven fallback refusal latched permanent halt: %q", reason)
	}
}

func TestDailyCostCeiling_ExternalSourceRaceWithConcurrentTrackerSettlement(t *testing.T) {
	t.Parallel()
	price := usage.PriceFor(pricedModel, nil)
	const inTok = 50_000
	req := &adkmodel.LLMRequest{
		Model:    pricedModel,
		Contents: []*genai.Content{genai.NewContentFromText(strings.Repeat("word ", inTok), genai.RoleUser)},
	}
	estCost, err := estimateInputCost(req, pricedModel, nil, nil, price)
	if err != nil || estCost <= 0 {
		t.Fatalf("estimateInputCost = (%v, %v), want > 0", estCost, err)
	}
	// Cap is 1.5 * estCost: Request A ($estCost) fits, Request B ($estCost)
	// must NOT also be admitted when Request A settles between B's external
	// dailySpendSource read ($0) and B's reserveOrRefusePreflight lock.
	dailyCap := estCost * 1.5

	tr := usage.NewTracker()
	a, err := New(&countedCostLLM{name: pricedModel},
		WithSession("u-ext-race", "s-ext-race"),
		WithUsageTracker(tr),
		WithCostCeiling(CostCeiling{MaxDailyUSD: dailyCap}),
		WithDailySpendSource(func(context.Context) (float64, error) {
			// Stale external read taken before Request A committed to the ledger.
			return 0, nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.snapshotTurnStartCost()

	// Request A reserves its estimate and finishes its model call (produced=true),
	// leaving its estimate in turnPreflightEstimates awaiting tracker settlement.
	relA, err := a.preflightCostCeilingRequest(preflightCall{ctx: context.Background(), req: req, model: pricedModel})
	if err != nil {
		t.Fatalf("Request A preflight: %v", err)
	}
	relA(true)

	// Request B reads external dailySpendSource ($0), then BEFORE Request B
	// takes a.mu in reserveOrRefusePreflight, Request A bills $estCost into tr
	// so Request B's snapshot retires Request A's pending estimate.
	a.testPreflightBeforeReserve = func() {
		tr.AppendUsage(pricedModel, usage.TurnUsage{InputTokens: 1_000_000}, usage.Pricing{InputPerMTok: estCost})
	}
	if _, err := a.preflightCostCeilingRequest(preflightCall{ctx: context.Background(), req: req, model: pricedModel}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Request B preflight err = %v, want context.Canceled (concurrent settlement must not be undercounted)", err)
	}
	// Actual external spend was still below cap (projection crossed), so no permanent halt.
	if tripped, reason := a.CostCeilingTripped(); tripped {
		t.Fatalf("Request B estimate refusal latched permanent halt: %q", reason)
	}
}

func TestDailyCostCeiling_DailySpendQueryBoundsUnboundedContext(t *testing.T) {
	t.Parallel()
	var sawDeadline atomic.Bool
	var sawShortDeadline atomic.Bool
	a, err := New(&countedCostLLM{name: pricedModel},
		WithSession("u-timeout", "s-timeout"),
		WithUsageTracker(usage.NewTracker()),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 50.0}),
		WithDailySpendSource(func(ctx context.Context) (float64, error) {
			dl, ok := ctx.Deadline()
			sawDeadline.Store(ok)
			if ok && time.Until(dl) < 500*time.Millisecond {
				sawShortDeadline.Store(true)
			}
			return 1.0, nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := a.DailyCostUSD(context.Background()); err != nil {
		t.Fatalf("DailyCostUSD: %v", err)
	}
	if !sawDeadline.Load() {
		t.Fatal("DailyCostUSD(context.Background()) did not attach a query timeout deadline")
	}
	sawDeadline.Store(false)
	_ = a.costCeilingReached()
	if !sawDeadline.Load() {
		t.Fatal("costCeilingReached() did not attach a query timeout deadline")
	}
	// Caller's existing shorter deadline must be preserved.
	shortCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := a.DailyCostUSD(shortCtx); err != nil {
		t.Fatalf("DailyCostUSD(shortCtx): %v", err)
	}
	if !sawShortDeadline.Load() {
		t.Fatal("DailyCostUSD overwrote caller's existing shorter deadline")
	}
}

func TestFacadePendingSpend_PreservesExpiredRowsAndConsistentTotal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "facade-expired.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	buf := &facadePendingSpendStore{}
	oldAt := time.Now().UTC().Add(-26 * time.Hour)
	recentAt := time.Now().UTC().Add(-time.Hour)
	buf.add(h.Spend, DefaultAppName, "u", "sid-exp", eventlog.SpendRecord{
		Author: pricedModel, Tokens: 100, CostUSD: 15.0, At: oldAt,
	})
	buf.add(h.Spend, DefaultAppName, "u", "sid-rec", eventlog.SpendRecord{
		Author: pricedModel, Tokens: 100, CostUSD: 7.0, At: recentAt,
	})

	// While DB writes are blocked, total excludes the 26h-old row ($7, not $22)
	// WITHOUT dropping the expired row from the retry buffer.
	if err := h.DB.Exec(`CREATE TRIGGER block_facade_exp BEFORE INSERT ON agent_budget_spend BEGIN SELECT RAISE(ABORT, 'blocked'); END`).Error; err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	got, err := buf.total(ctx, h.Spend, DefaultAppName)
	if err != nil || math.Abs(got-7.0) > 1e-9 {
		t.Fatalf("total during outage = (%v, %v), want 7.0 (excluding 26h-old row)", got, err)
	}

	// Lift the write block and race concurrent total() + flush() calls:
	// every total() must observe exactly $7.0 (never $0 or $14), and BOTH rows
	// (including the 26h-old durable history row) must land in SpendStore.
	if err := h.DB.Exec(`DROP TRIGGER block_facade_exp`).Error; err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			buf.flush(ctx, h.Spend)
		}()
		go func() {
			defer wg.Done()
			v, terr := buf.total(ctx, h.Spend, DefaultAppName)
			if terr != nil {
				errCh <- terr
				return
			}
			if math.Abs(v-7.0) > 1e-6 {
				errCh <- errors.New("inconsistent rolling total during concurrent flush")
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for rerr := range errCh {
		t.Fatal(rerr)
	}

	histExp, err := h.Spend.History(ctx, DefaultAppName, "u", "sid-exp")
	if err != nil || len(histExp) != 1 || math.Abs(histExp[0].CostUSD-15.0) > 1e-9 {
		t.Fatalf("expired pending row lost after outage recovery: hist=%+v err=%v", histExp, err)
	}
}

func TestDailyCostCeiling_ReduceRevalidatesLiveCeilingOnConcurrentRaise(t *testing.T) {
	t.Parallel()
	a, err := New(&countedCostLLM{name: pricedModel},
		WithSession("u-live-ceil", "s-live-ceil"),
		WithUsageTracker(usage.NewTracker()),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 50.0}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Simulate AddDailyCostBudget raising the ceiling from $50 to $80 concurrently
	// before reduceCostCeilingDaily runs for a $52 signal.
	if _, err := a.AddDailyCostBudget(30.0); err != nil {
		t.Fatalf("AddDailyCostBudget: %v", err)
	}
	outcome := a.applyTurnSignal(turnSignal{
		kind:       signalCostCeilingDaily,
		inTurn:     true,
		dailyCost:  52.0,
		ceilingUSD: 50.0,
	})
	if outcome.action != turnActionContinue || !outcome.ceilingChanged {
		t.Fatalf("applyTurnSignal after concurrent raise = %+v, want Continue+ceilingChanged", outcome)
	}
	if tripped, reason := a.CostCeilingTripped(); tripped {
		t.Fatalf("stale daily signal latched halt after concurrent raise: %q", reason)
	}
}

func TestDailyCostCeiling_ConcurrentCeilingRaiseReChecksAdmissionAndReserves(t *testing.T) {
	t.Parallel()
	price := usage.PriceFor(pricedModel, nil)
	const inTok = 50_000
	req := &adkmodel.LLMRequest{
		Model:    pricedModel,
		Contents: []*genai.Content{genai.NewContentFromText(strings.Repeat("word ", inTok), genai.RoleUser)},
	}
	inputCost, err := estimateInputCost(req, pricedModel, nil, nil, price)
	if err != nil || inputCost <= 0 {
		t.Fatalf("estimateInputCost = (%v, %v), want > 0", inputCost, err)
	}

	// Case 1: Initial cap = inputCost, actual daily spend = 1.2*inputCost,
	// projected = 2.2*inputCost. Concurrently raise cap by +0.8*inputCost -> 1.8*inputCost:
	// actual (1.2x) < live cap (1.8x), so reduceCostCeilingDaily returns ceilingChanged,
	// and preflight MUST re-check admission and refuse (projected 2.2x >= 1.8x) without
	// latching a permanent halt or admitting unreserved!
	t.Run("raised ceiling still exceeded by projected input is refused", func(t *testing.T) {
		t.Parallel()
		a, err := New(&countedCostLLM{name: pricedModel},
			WithSession("u-raise-refuse", "s-raise-refuse"),
			WithUsageTracker(usage.NewTracker()),
			WithCostCeiling(CostCeiling{MaxDailyUSD: inputCost}),
			WithDailySpendSource(func(context.Context) (float64, error) {
				return 1.2 * inputCost, nil
			}),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		a.snapshotTurnStartCost()
		var raised atomic.Bool
		a.testPreflightBeforeTrip = func() {
			if raised.CompareAndSwap(false, true) {
				_, _ = a.AddDailyCostBudget(0.8 * inputCost)
			}
		}
		rel, err := a.preflightCostCeilingRequest(preflightCall{ctx: context.Background(), req: req, model: pricedModel})
		if !errors.Is(err, context.Canceled) || rel != nil {
			t.Fatalf("preflight after partial raise = (%v, %v), want (nil, context.Canceled)", rel, err)
		}
		if tripped, reason := a.CostCeilingTripped(); tripped {
			t.Fatalf("estimate-driven refusal after partial raise latched permanent halt: %q", reason)
		}
	})

	// Case 2: Raise cap high enough that projected (2.2x) now fits under live cap (4x):
	// preflight MUST admit the request AND record its inputCost reservation!
	t.Run("raised ceiling that accommodates projected input reserves inputCost", func(t *testing.T) {
		t.Parallel()
		a, err := New(&countedCostLLM{name: pricedModel},
			WithSession("u-raise-admit", "s-raise-admit"),
			WithUsageTracker(usage.NewTracker()),
			WithCostCeiling(CostCeiling{MaxDailyUSD: inputCost}),
			WithDailySpendSource(func(context.Context) (float64, error) {
				return 1.2 * inputCost, nil
			}),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		a.snapshotTurnStartCost()
		var raised atomic.Bool
		a.testPreflightBeforeTrip = func() {
			if raised.CompareAndSwap(false, true) {
				_, _ = a.AddDailyCostBudget(3.0 * inputCost)
			}
		}
		rel, err := a.preflightCostCeilingRequest(preflightCall{ctx: context.Background(), req: req, model: pricedModel})
		if err != nil || rel == nil {
			t.Fatalf("preflight after sufficient raise = (%v, %v), want non-nil release and nil err", rel, err)
		}
		a.mu.Lock()
		reserved := a.turnPreflightReservedUSD
		a.mu.Unlock()
		if math.Abs(reserved-inputCost) > 1e-9 {
			t.Fatalf("turnPreflightReservedUSD = %v, want %v (must reserve inputCost on retry)", reserved, inputCost)
		}
		rel(false)
	})

	// Case 3: Turn generation expires concurrently while over daily cap ->
	// detached daily cap STILL refuses the request without halting the parent
	// or reserving into the ended turn's books (#1275).
	t.Run("expired turn generation still enforces daily cap without touching parent books", func(t *testing.T) {
		t.Parallel()
		a, err := New(&countedCostLLM{name: pricedModel},
			WithSession("u-gen-exp", "s-gen-exp"),
			WithUsageTracker(usage.NewTracker()),
			WithCostCeiling(CostCeiling{MaxDailyUSD: inputCost}),
			WithDailySpendSource(func(context.Context) (float64, error) {
				return 1.2 * inputCost, nil
			}),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		a.snapshotTurnStartCost()
		check, endTurn := a.turnPreflight()
		a.testPreflightBeforeTrip = func() {
			endTurn()
		}
		rel, err := check(preflightCall{ctx: context.Background(), req: req, model: pricedModel})
		if !IsCostCeilingExceeded(err) || rel != nil {
			t.Fatalf("preflight after turn end while over daily cap = (%v, %v), want (nil, IsCostCeilingExceeded)", rel, err)
		}
		if tripped, reason := a.CostCeilingTripped(); tripped {
			t.Fatalf("detached refusal after turn end latched parent halt: %q", reason)
		}
		a.mu.Lock()
		reserved := a.turnPreflightReservedUSD
		a.mu.Unlock()
		if reserved != 0 {
			t.Fatalf("expired turn reserved %v, want 0", reserved)
		}
	})

	// Case 3b: Turn generation expires concurrently AND cap was raised above
	// spend + inputCost -> admitted cleanly with 0 reservation.
	t.Run("expired turn generation admits when under daily cap with zero reservation", func(t *testing.T) {
		t.Parallel()
		a, err := New(&countedCostLLM{name: pricedModel},
			WithSession("u-gen-exp-ok", "s-gen-exp-ok"),
			WithUsageTracker(usage.NewTracker()),
			WithCostCeiling(CostCeiling{MaxDailyUSD: inputCost}),
			WithDailySpendSource(func(context.Context) (float64, error) {
				return 1.2 * inputCost, nil
			}),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		a.snapshotTurnStartCost()
		check, endTurn := a.turnPreflight()
		a.testPreflightBeforeTrip = func() {
			_, _ = a.AddDailyCostBudget(5.0 * inputCost)
			endTurn()
		}
		rel, err := check(preflightCall{ctx: context.Background(), req: req, model: pricedModel})
		if err != nil || rel != nil {
			t.Fatalf("preflight after turn end while under raised daily cap = (%v, %v), want (nil, nil)", rel, err)
		}
		a.mu.Lock()
		reserved := a.turnPreflightReservedUSD
		a.mu.Unlock()
		if reserved != 0 {
			t.Fatalf("expired turn reserved %v, want 0", reserved)
		}
	})

	// Case 4: Operator raises cap concurrently AND a sibling commits extra
	// spend before retry -> retry MUST refresh external dailySpendSource
	// outside a.mu and refuse when refreshed spend + inputCost >= raised cap!
	t.Run("retry refreshes external shared spend before admitting", func(t *testing.T) {
		t.Parallel()
		var extSpend atomic.Int64 // micro-USD
		extSpend.Store(int64(1.2 * inputCost * 1e6))
		a, err := New(&countedCostLLM{name: pricedModel},
			WithSession("u-raise-refresh", "s-raise-refresh"),
			WithUsageTracker(usage.NewTracker()),
			WithCostCeiling(CostCeiling{MaxDailyUSD: inputCost}),
			WithDailySpendSource(func(context.Context) (float64, error) {
				return float64(extSpend.Load()) / 1e6, nil
			}),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		a.snapshotTurnStartCost()
		var raised atomic.Bool
		a.testPreflightBeforeTrip = func() {
			if raised.CompareAndSwap(false, true) {
				// Raise cap from 1x -> 2.5x (stale 1.2x + 1x = 2.2x would fit!),
				// while sibling commits +1x so real shared spend is now 2.2x
				// (refreshed 2.2x + 1x = 3.2x >= 2.5x -> MUST REFUSE!).
				_, _ = a.AddDailyCostBudget(1.5 * inputCost)
				extSpend.Store(int64(2.2 * inputCost * 1e6))
			}
		}
		rel, err := a.preflightCostCeilingRequest(preflightCall{ctx: context.Background(), req: req, model: pricedModel})
		if !errors.Is(err, context.Canceled) || rel != nil {
			t.Fatalf("retry with refreshed sibling spend = (%v, %v), want (nil, context.Canceled)", rel, err)
		}
	})

	// Case 5: Concurrent partial raise where actual spend STILL exceeds liveCeiling
	// must report liveCeiling in the persisted/emitted reason, not the stale cap.
	t.Run("retained daily trip after partial raise reports live ceiling", func(t *testing.T) {
		t.Parallel()
		tr5 := usage.NewTracker()
		a, err := New(&countedCostLLM{name: pricedModel},
			WithSession("u-live-msg", "s-live-msg"),
			WithUsageTracker(tr5),
			WithCostCeiling(CostCeiling{MaxDailyUSD: 50.0}),
			WithDailySpendSource(func(context.Context) (float64, error) {
				return 65.0, nil
			}),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		a.snapshotTurnStartCost()
		tr5.Append(pricedModel, 1_000_000, 0, usage.Pricing{InputPerMTok: 15.0})
		var raised atomic.Bool
		a.testPreflightBeforeTrip = func() {
			if raised.CompareAndSwap(false, true) {
				_, _ = a.AddDailyCostBudget(10.0) // $50 -> $60 (still < $65)
			}
		}
		if _, err := a.preflightCostCeilingRequest(preflightCall{ctx: context.Background(), req: req, model: pricedModel}); !errors.Is(err, context.Canceled) {
			t.Fatalf("preflight err = %v, want context.Canceled", err)
		}
		tripped, reason := a.CostCeilingTripped()
		if !tripped {
			t.Fatal("expected session halt at $65 >= live $60 ceiling")
		}
		if !strings.Contains(reason, "$60.0000") || strings.Contains(reason, "$50.0000") {
			t.Fatalf("reason = %q, want live ceiling $60.0000 (not stale $50.0000)", reason)
		}
	})
}

func TestDailyCostCeiling_ConsecutiveDailyPreflightCutsEscalateToHalt(t *testing.T) {
	t.Parallel()
	price := usage.PriceFor(pricedModel, nil)
	const inTok = 100_000
	estCost := price.CostUSD(inTok, 0)
	const dailyCap = 10.0
	priorSpend := dailyCap - estCost/2

	// Seed THIS session's own tracker with priorSpend so ownProjectedDaily >= dailyCap:
	// repeated preflight refusals caused by this session's own spend escalate after
	// maxConsecutiveTurnCeilingTrips consecutive cuts.
	tr := usage.NewTracker()
	tr.AppendUsage(pricedModel, usage.TurnUsage{InputTokens: 1_000_000}, usage.Pricing{InputPerMTok: priorSpend})

	llm := &countedCostLLM{
		name: pricedModel,
		response: &adkmodel.LLMResponse{
			Content:      genai.NewContentFromText("done", genai.RoleModel),
			TurnComplete: true,
		},
	}
	a, err := New(llm,
		WithSession("u-daily-streak", "s-daily-streak"),
		WithUsageTracker(tr),
		WithCostCeiling(CostCeiling{MaxDailyUSD: dailyCap}),
		WithDailySpendSource(func(context.Context) (float64, error) {
			return priorSpend, nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	hugePrompt := strings.Repeat("word ", inTok)

	// Turns 1 and 2: cut without latching a session halt.
	for turn := 1; turn < maxConsecutiveTurnCeilingTrips; turn++ {
		var runErr error
		for _, err := range a.Run(context.Background(), hugePrompt) {
			if err != nil {
				runErr = err
			}
		}
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("turn %d err = %v, want context.Canceled", turn, runErr)
		}
		if tripped, reason := a.CostCeilingTripped(); tripped {
			t.Fatalf("turn %d latched halt early: %q", turn, reason)
		}
	}

	// Turn 3 (maxConsecutiveTurnCeilingTrips): escalates to a durable session halt.
	var turn3Err error
	for _, err := range a.Run(context.Background(), hugePrompt) {
		if err != nil {
			turn3Err = err
		}
	}
	if !errors.Is(turn3Err, context.Canceled) {
		t.Fatalf("turn 3 err = %v, want context.Canceled", turn3Err)
	}
	if tripped, reason := a.CostCeilingTripped(); !tripped || !strings.Contains(reason, "daily cost ceiling preflight halted") {
		t.Fatalf("turn 3 CostCeilingTripped = (%v, %q), want escalated daily preflight halt", tripped, reason)
	}

	// Turn 4: refused immediately at pre-turn preflight with IsCostCeilingExceeded.
	var turn4Err error
	for _, err := range a.Run(context.Background(), "hi") {
		if err != nil {
			turn4Err = err
		}
	}
	if !IsCostCeilingExceeded(turn4Err) {
		t.Fatalf("turn 4 err = %v, want IsCostCeilingExceeded after streak escalation", turn4Err)
	}
	if llm.callCount() != 0 {
		t.Fatalf("model called %d times, want 0", llm.callCount())
	}
}

// TestDailyCostCeiling_SiblingNearCapPreflightNeverPermanentlyHalts proves
// that an innocent sibling session (which has not billed enough on its own to
// cross MaxDailyUSD) waking while OTHER sessions hold rolling 24h spend just
// below MaxDailyUSD (e.g. $49.99 / $50.00) is cut per-turn without latching a
// permanent halt — even across more than maxConsecutiveTurnCeilingTrips wakes —
// and resumes automatically once older spend rolls out of the 24h window (#1275).
func TestDailyCostCeiling_SiblingNearCapPreflightNeverPermanentlyHalts(t *testing.T) {
	t.Parallel()
	price := usage.PriceFor(pricedModel, nil)
	const inTok = 10_000
	estCost := price.CostUSD(inTok, 0)
	const dailyCap = 50.0
	var sharedSpend atomic.Int64 // micro-dollars
	sharedSpend.Store(int64((dailyCap - estCost/2) * 1e6))

	llm := &countedCostLLM{
		name: pricedModel,
		response: &adkmodel.LLMResponse{
			Content:      genai.NewContentFromText("resumed cleanly", genai.RoleModel),
			TurnComplete: true,
		},
	}
	a, err := New(llm,
		WithSession("u-sibling-near", "s-sibling-near"),
		WithUsageTracker(usage.NewTracker()),
		WithCostCeiling(CostCeiling{MaxDailyUSD: dailyCap}),
		WithDailySpendSource(func(context.Context) (float64, error) {
			return float64(sharedSpend.Load()) / 1e6, nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	prompt := strings.Repeat("word ", inTok)

	for turn := 1; turn <= maxConsecutiveTurnCeilingTrips+2; turn++ {
		var runErr error
		for _, err := range a.Run(context.Background(), prompt) {
			if err != nil {
				runErr = err
			}
		}
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("turn %d err = %v, want context.Canceled", turn, runErr)
		}
		if tripped, reason := a.CostCeilingTripped(); tripped {
			t.Fatalf("turn %d permanently halted innocent sibling near daily cap: %q", turn, reason)
		}
	}
	if llm.callCount() != 0 {
		t.Fatalf("model called %d times while near cap, want 0", llm.callCount())
	}

	// Simulate older spend aging out of the 24h window: sibling must resume
	// automatically on the next turn with NO manual /guardrail reset.
	sharedSpend.Store(int64(10.0 * 1e6))
	for _, err := range a.Run(context.Background(), "resume after age-out") {
		if err != nil {
			t.Fatalf("post-age-out turn failed: %v", err)
		}
	}
	if llm.callCount() != 1 {
		t.Fatalf("post-age-out model calls = %d, want 1", llm.callCount())
	}
}

func TestDailyCostCeiling_FacadeSubagentSharesDurableDailySpendSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "subagent-daily.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	// Seed $55 of prior durable spend under DefaultAppName against a $50 cap.
	if err := h.Spend.Append(ctx, DefaultAppName, "u", "prior-sess", eventlog.SpendRecord{
		Author: pricedModel, Tokens: 1000, CostUSD: 55.0, At: time.Now().UTC().Add(-5 * time.Minute),
	}); err != nil {
		t.Fatalf("Spend.Append: %v", err)
	}

	dailyCap := 50.0
	loadedCfg := config.DefaultConfig()
	loadedCfg.Agent.MaxDailyCostUSD = &dailyCap
	loadedCfg.Subagents = []config.SubagentSpec{{
		Name:         "helper",
		Description:  "helper subagent",
		Instructions: "assist",
	}}

	llm := &countedCostLLM{
		name: pricedModel,
		response: &adkmodel.LLMResponse{
			Content:      genai.NewContentFromText("sub reply", genai.RoleModel),
			TurnComplete: true,
		},
	}
	var appRef atomic.Pointer[string]
	app := DefaultAppName
	appRef.Store(&app)
	cfg := OneShotConfig{Model: llm, EventLog: h}
	dailySrc := facadeDailySpendSource(cfg, &appRef)

	subs, closeSub, err := buildFacadeSubagents(
		ctx, cfg, loadedCfg, llm, nil, "", permissions.New(permissions.Options{Mode: permissions.ModeYolo}),
		usage.NewTracker(), nil, nil, nil, nil, "", t.TempDir(), "", nil, MemorySettings{}, dailySrc,
	)
	if err != nil {
		t.Fatalf("buildFacadeSubagents: %v", err)
	}
	t.Cleanup(closeSub)
	if len(subs) != 1 {
		t.Fatalf("subagents len = %d, want 1", len(subs))
	}
	got, err := subs[0].DailyCostUSD(ctx)
	if err != nil || math.Abs(got-55.0) > 1e-6 {
		t.Fatalf("subagent DailyCostUSD = (%v, %v), want 55.0", got, err)
	}
	var runErr error
	for _, err := range subs[0].Run(ctx, "do work") {
		if err != nil {
			runErr = err
		}
	}
	if !IsCostCeilingExceeded(runErr) {
		t.Fatalf("subagent Run err = %v, want IsCostCeilingExceeded", runErr)
	}
	if llm.callCount() != 0 {
		t.Fatalf("subagent invoked model %d times despite exceeded durable daily cap", llm.callCount())
	}
}

func TestFacadePendingSpend_ContinuesPastPoisonedRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "facade-poison.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	// Trigger blocks ONLY sid-poison while allowing sid-good inserts.
	if err := h.DB.Exec(`CREATE TRIGGER block_poison_facade BEFORE INSERT ON agent_budget_spend WHEN NEW.session_id = 'sid-poison' BEGIN SELECT RAISE(ABORT, 'poison row'); END`).Error; err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	buf := &facadePendingSpendStore{}
	now := time.Now().UTC()
	buf.add(h.Spend, DefaultAppName, "u", "sid-poison", eventlog.SpendRecord{
		EventID: "ev-p", Author: pricedModel, Tokens: 100, CostUSD: 9.0, At: now,
	})
	buf.add(h.Spend, DefaultAppName, "u", "sid-good", eventlog.SpendRecord{
		EventID: "ev-g", Author: pricedModel, Tokens: 100, CostUSD: 6.0, At: now,
	})

	total, err := buf.total(ctx, h.Spend, DefaultAppName)
	if err != nil || math.Abs(total-15.0) > 1e-9 {
		t.Fatalf("total with poisoned head = (%v, %v), want 15.0", total, err)
	}
	// sid-good must have flushed durably despite sid-poison failing at index 0.
	histGood, err := h.Spend.History(ctx, DefaultAppName, "u", "sid-good")
	if err != nil || len(histGood) != 1 || math.Abs(histGood[0].CostUSD-6.0) > 1e-9 {
		t.Fatalf("sid-good durable history = (%+v, %v), want 1 flushed row @ $6.0", histGood, err)
	}
	// sid-poison stays retained in pending and flushes once the trigger is lifted.
	if err := h.DB.Exec(`DROP TRIGGER block_poison_facade`).Error; err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	buf.flush(ctx, h.Spend)
	histPoison, err := h.Spend.History(ctx, DefaultAppName, "u", "sid-poison")
	if err != nil || len(histPoison) != 1 || math.Abs(histPoison[0].CostUSD-9.0) > 1e-9 {
		t.Fatalf("sid-poison durable history after recovery = (%+v, %v), want 1 row @ $9.0", histPoison, err)
	}
}

func TestDailyCostCeiling_BackgroundSubagentOutlivingTurnStillEnforcesDailyCap(t *testing.T) {
	t.Parallel()
	price := usage.PriceFor(pricedModel, nil)
	req := &adkmodel.LLMRequest{
		Model:    pricedModel,
		Contents: []*genai.Content{genai.NewContentFromText(strings.Repeat("word ", 50_000), genai.RoleUser)},
	}
	inputCost, err := estimateInputCost(req, pricedModel, nil, nil, price)
	if err != nil || inputCost <= 0 {
		t.Fatalf("estimateInputCost = (%v, %v), want > 0", inputCost, err)
	}

	var spendMicro atomic.Int64
	capUSD := 2.0 * inputCost
	a, err := New(&countedCostLLM{name: pricedModel},
		WithSession("u-bg-daily", "s-bg-daily"),
		WithUsageTracker(usage.NewTracker()),
		WithCostCeiling(CostCeiling{MaxTurnUSD: 100.0, MaxDailyUSD: capUSD}),
		WithDailySpendSource(func(context.Context) (float64, error) {
			return float64(spendMicro.Load()) / 1e6, nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.snapshotTurnStartCost()
	check, endTurn := a.turnPreflight()
	// Spawning parent turn finishes before the background subagent sends its
	// next model request under contextWithoutCancel(ctx).
	endTurn()

	// 1. Rolling spend already >= cap: detached subagent request MUST be refused.
	spendMicro.Store(int64(2.1 * inputCost * 1e6))
	if rel, err := check(preflightCall{ctx: context.Background(), req: req, model: pricedModel}); !IsCostCeilingExceeded(err) || rel != nil {
		t.Fatalf("detached call at/over daily cap = (%v, %v), want (nil, IsCostCeilingExceeded)", rel, err)
	}

	// 2. Rolling spend < cap, but rolling + estimated input >= cap: MUST be refused.
	spendMicro.Store(int64(1.5 * inputCost * 1e6))
	if rel, err := check(preflightCall{ctx: context.Background(), req: req, model: pricedModel}); !IsCostCeilingExceeded(err) || rel != nil {
		t.Fatalf("detached call projected over daily cap = (%v, %v), want (nil, IsCostCeilingExceeded)", rel, err)
	}

	// 3. Rolling spend + estimated input < cap: admitted cleanly with nil release.
	spendMicro.Store(int64(0.2 * inputCost * 1e6))
	if rel, err := check(preflightCall{ctx: context.Background(), req: req, model: pricedModel}); err != nil || rel != nil {
		t.Fatalf("detached call under daily cap = (%v, %v), want (nil, nil)", rel, err)
	}

	// None of the detached checks may latch the parent or mutate its ended turn books.
	if tripped, reason := a.CostCeilingTripped(); tripped {
		t.Fatalf("detached background daily check latched parent halt: %q", reason)
	}
	a.mu.Lock()
	reserved, streak, turnTripped := a.turnPreflightReservedUSD, a.turnCeilingStreak, a.turnCeilingTripped
	a.mu.Unlock()
	if reserved != 0 || streak != 0 || turnTripped {
		t.Fatalf("parent ended turn books mutated by detached check: reserved=%v streak=%d turnTripped=%v", reserved, streak, turnTripped)
	}
}

func TestDailyCostCeiling_UnlatchedSiblingRefusalDoesNotTellOperatorToReset(t *testing.T) {
	t.Parallel()
	llm := &countedCostLLM{
		name: pricedModel,
		response: &adkmodel.LLMResponse{
			Content:      genai.NewContentFromText("unused", genai.RoleModel),
			TurnComplete: true,
		},
	}
	a, err := New(llm,
		WithSession("u-sib-msg", "s-sib-msg"),
		WithUsageTracker(usage.NewTracker()),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 20.0}),
		WithDailySpendSource(func(context.Context) (float64, error) { return 25.0, nil }),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var runErr error
	for _, err := range a.Run(context.Background(), "hello") {
		if err != nil {
			runErr = err
		}
	}
	if !IsCostCeilingExceeded(runErr) {
		t.Fatalf("Run err = %v, want IsCostCeilingExceeded", runErr)
	}
	if tripped, reason := a.CostCeilingTripped(); tripped {
		t.Fatalf("untouched sibling latched CostCeilingTripped: %q", reason)
	}
	msg := runErr.Error()
	if !strings.Contains(msg, "NOT halted") || !strings.Contains(msg, "no reset is needed") {
		t.Fatalf("unlatched sibling refusal message = %q, want clear NOT halted / no reset is needed wording", msg)
	}
	if strings.Contains(msg, "and an operator resets it") {
		t.Fatalf("unlatched sibling refusal message must not instruct operator to reset after age-out: %q", msg)
	}
	halted, ghReason := a.GuardrailHalted()
	if !halted || !strings.Contains(ghReason, "NOT halted") {
		t.Fatalf("GuardrailHalted on unlatched sibling = (%v, %q), want (true, containing NOT halted)", halted, ghReason)
	}
}

func TestDailyCostCeiling_MidTurnSiblingRemainsUnlatchedWhenAnotherSessionCrossesCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "midturn-sibling.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	var sharedSpend atomic.Int64 // micro-USD
	sharedSpend.Store(9_900_000) // $9.90 < $10.00 cap
	dailySrc := func(context.Context) (float64, error) {
		return float64(sharedSpend.Load()) / 1e6, nil
	}

	makeSession := func(sid string) (*Agent, *usage.Tracker, *countedCostLLM) {
		t.Helper()
		tr := usage.NewTracker()
		llm := &countedCostLLM{
			name: pricedModel,
			response: &adkmodel.LLMResponse{
				Content:      genai.NewContentFromText("ok", genai.RoleModel),
				TurnComplete: true,
			},
		}
		ag, err := New(llm,
			WithEventLog(h),
			WithSession("u-midturn", sid),
			WithUsageTracker(tr),
			WithCostCeiling(CostCeiling{MaxDailyUSD: 10.0}),
			WithDailySpendSource(dailySrc),
		)
		if err != nil {
			t.Fatalf("New(%s): %v", sid, err)
		}
		if _, err := h.Service.Create(ctx, &session.CreateRequest{
			AppName: ag.AppName(), UserID: "u-midturn", SessionID: sid,
		}); err != nil {
			t.Fatalf("Create(%s): %v", sid, err)
		}
		return ag, tr, llm
	}

	// Session A1 (hits in-turn tap) and Session A2 (hits pre-request preflight)
	// are both mid-turn at $9.90 and have NOT billed any new turn since their
	// last clean check.
	sessA1, _, llmA1 := makeSession("s-midturn-a1")
	sessA2, _, llmA2 := makeSession("s-midturn-a2")
	sessB, trB, _ := makeSession("s-midturn-b")

	sessA1.snapshotTurnStartCost()
	sessA2.snapshotTurnStartCost()

	var recA1, recA2 terminalRecorder
	recA1.attachTo(sessA1)
	recA2.attachTo(sessA2)

	// Session B bills $0.30 -> rolling 24h spend crosses to $10.20 >= $10.00!
	for _, err := range sessB.Run(ctx, "push over cap") {
		if err != nil {
			t.Fatalf("Session B Run unexpected err: %v", err)
		}
		trB.Append(pricedModel, 1_000_000, 0, usage.Pricing{InputPerMTok: 0.30})
		sharedSpend.Store(10_200_000)
	}
	if tripped, reason := sessB.CostCeilingTripped(); !tripped || !strings.Contains(reason, "daily cost ceiling exceeded") {
		t.Fatalf("Session B CostCeilingTripped = (%v, %q), want latched daily halt", tripped, reason)
	}

	// 1. Mid-turn Session A1 hits in-turn tap on a non-partial event:
	//    must cut the active turn cleanly WITHOUT latching CostCeilingTripped
	//    or persisting a durable session halt row!
	var a1Canceled atomic.Bool
	sessA1.setCancelInFlight(func() { a1Canceled.Store(true) })
	nonPartialEv := &session.Event{}
	sessA1.enforceCostCeilingInTurn(ctx, nonPartialEv)
	sessA1.setCancelInFlight(nil)
	if !a1Canceled.Load() {
		t.Fatal("Session A1 in-turn tap did not interrupt active turn when shared daily cap was exhausted")
	}
	if tripped, reason := sessA1.CostCeilingTripped(); tripped {
		t.Fatalf("mid-turn sibling A1 latched permanent halt: %q", reason)
	}
	assertOneTrip(t, &recA1, wire.GuardrailCostCeiling, true)

	// 2. Mid-turn Session A2 hits per-request preflight:
	//    must refuse (context.Canceled) and cut the turn cleanly WITHOUT
	//    latching CostCeilingTripped or persisting a durable session halt row!
	req := &adkmodel.LLMRequest{
		Model:    pricedModel,
		Contents: []*genai.Content{genai.NewContentFromText("next step", genai.RoleUser)},
	}
	if rel, err := sessA2.preflightCostCeilingRequest(preflightCall{ctx: ctx, req: req, model: pricedModel}); !errors.Is(err, context.Canceled) || rel != nil {
		t.Fatalf("mid-turn sibling A2 preflight = (%v, %v), want (nil, context.Canceled)", rel, err)
	}
	if tripped, reason := sessA2.CostCeilingTripped(); tripped {
		t.Fatalf("mid-turn sibling A2 latched permanent halt: %q", reason)
	}
	assertOneTrip(t, &recA2, wire.GuardrailCostCeiling, true)

	// Neither A1 nor A2 wrote a durable halt row in GuardrailStore; Session B did.
	for _, sid := range []string{"s-midturn-a1", "s-midturn-a2"} {
		st, err := h.Guardrail.Load(ctx, sessB.AppName(), "u-midturn", sid)
		if err != nil {
			t.Fatalf("Guardrail.Load(%s): %v", sid, err)
		}
		if st.CostTripped {
			t.Fatalf("sibling %s persisted durable CostTripped=true (reason=%q), want false", sid, st.CostReason)
		}
	}
	stB, err := h.Guardrail.Load(ctx, sessB.AppName(), "u-midturn", "s-midturn-b")
	if err != nil || !stB.CostTripped {
		t.Fatalf("Session B durable guardrail state = (%+v, %v), want CostTripped=true", stB, err)
	}

	// Once rolling 24h spend ages below $10, BOTH A1 and A2 resume automatically
	// (even after RestoreGuardrails) with NO /guardrail reset, while Session B
	// remains halted until explicitly reset!
	sharedSpend.Store(0)
	for _, pair := range []struct {
		name string
		ag   *Agent
		llm  *countedCostLLM
	}{
		{"A1", sessA1, llmA1},
		{"A2", sessA2, llmA2},
	} {
		if err := pair.ag.RestoreGuardrails(ctx); err != nil {
			t.Fatalf("%s RestoreGuardrails: %v", pair.name, err)
		}
		for _, err := range pair.ag.Run(ctx, "resume after age-out") {
			if err != nil {
				t.Fatalf("%s Run after age-out failed without reset: %v", pair.name, err)
			}
		}
		if pair.llm.callCount() != 1 {
			t.Fatalf("%s model calls after age-out = %d, want 1", pair.name, pair.llm.callCount())
		}
	}
	var bErr error
	for _, err := range sessB.Run(ctx, "still halted") {
		if err != nil {
			bErr = err
		}
	}
	if !IsCostCeilingExceeded(bErr) {
		t.Fatalf("Session B Run after age-out without reset = %v, want IsCostCeilingExceeded", bErr)
	}
}

// TestDailyCostCeiling_PreflightDoesNotDoubleCountOwnConcurrentTurn proves that
// when a local turn settles into a.tracker AND the external daily spend source
// between the pre-query turn-count snapshot and the query returning, preflight
// disambiguates by re-querying once instead of double-counting that turn and
// falsely refusing a request that fits under MaxDailyUSD (#1275).
func TestDailyCostCeiling_PreflightDoesNotDoubleCountOwnConcurrentTurn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tr := usage.NewTracker()

	var ledgerSpend atomic.Int64 // integer USD
	var queryCount atomic.Int32
	a, err := New(&countedCostLLM{name: pricedModel},
		WithSession("u-double-count", "s-double-count"),
		WithUsageTracker(tr),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 10.0}),
		WithDailySpendSource(func(context.Context) (float64, error) {
			n := queryCount.Add(1)
			if n == 1 {
				// Simulate a concurrent turn on this agent settling into BOTH
				// the tracker and the spend ledger between turnsBefore and
				// query completion: $6 settled, leaving $4 headroom (< $10).
				// Double-counting ($6 + $6 = $12) would falsely refuse.
				tr.AppendUsage(pricedModel, usage.TurnUsage{InputTokens: 1_000_000}, usage.Pricing{InputPerMTok: 6.0})
				ledgerSpend.Store(6)
			}
			return float64(ledgerSpend.Load()), nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.snapshotTurnStartCost()
	req := &adkmodel.LLMRequest{
		Model:    pricedModel,
		Contents: []*genai.Content{genai.NewContentFromText("short prompt", genai.RoleUser)},
	}
	rel, err := a.preflightCostCeilingRequest(preflightCall{ctx: ctx, req: req, model: pricedModel})
	if err != nil {
		t.Fatalf("preflight falsely refused ($6 settled vs $10 cap): %v", err)
	}
	if rel != nil {
		rel(false)
	}
	if got := queryCount.Load(); got != 2 {
		t.Fatalf("daily spend queryCount = %d, want 2 (1 initial + 1 disambiguation re-query)", got)
	}
}

// TestDailyCostCeiling_PreflightDoesNotDropInFlightOnTurnWrite proves that
// when a concurrent turn has settled into a.tracker via Append*Deferred (and
// retired its preflight estimate) while its SetOnTurn store write has NOT yet
// completed, preflight includes it in definiteDaily (seq == 0) and refuses the
// over-cap request without dropping the uncommitted turn across retries (#1275).
func TestDailyCostCeiling_PreflightDoesNotDropInFlightOnTurnWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tr := usage.NewTracker()

	var ledgerSpend atomic.Int64
	var queryCount atomic.Int32
	var deferredNotify func()
	tr.SetOnTurn(func(turn usage.Turn) {
		ledgerSpend.Add(int64(math.Round(turn.CostUSD)))
	})
	a, err := New(&countedCostLLM{name: pricedModel},
		WithSession("u-inflight-onturn", "s-inflight-onturn"),
		WithUsageTracker(tr),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 10.0}),
		WithDailySpendSource(func(context.Context) (float64, error) {
			if queryCount.Add(1) == 1 {
				// Simulate a concurrent turn settling into a.tracker while its
				// onTurn store write has not yet finished (notify deferred):
				// $11 settled in tracker, $0 in external store so far.
				_, deferredNotify = tr.AppendSideUsageDeferred(pricedModel, usage.TurnUsage{InputTokens: 1_000_000}, usage.Pricing{InputPerMTok: 11.0})
			}
			return float64(ledgerSpend.Load()), nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.snapshotTurnStartCost()
	req := &adkmodel.LLMRequest{
		Model:    pricedModel,
		Contents: []*genai.Content{genai.NewContentFromText("short prompt", genai.RoleUser)},
	}
	rel, err := a.preflightCostCeilingRequest(preflightCall{ctx: ctx, req: req, model: pricedModel})
	if !errors.Is(err, context.Canceled) || rel != nil {
		t.Fatalf("preflight bypassed MaxDailyUSD on in-flight onTurn write: rel=%v err=%v, want (nil, context.Canceled)", rel, err)
	}
	if deferredNotify != nil {
		deferredNotify()
	}
	if got := ledgerSpend.Load(); got != 11 {
		t.Fatalf("ledgerSpend after notify = %d, want 11", got)
	}
}

// TestDailyCostCeiling_PreflightDisambiguatesCommittedButUnmarkedOnTurn proves
// that if a concurrent turn's onTurn already committed $6 to the external
// spend store before query #1 returned while its onTurnSeq is still 0
// (markOnTurnDone has not run yet), preflight disambiguates via re-query once
// markOnTurnDone runs instead of double-counting $6+$6=$12 against a $10 cap (#1275).
func TestDailyCostCeiling_PreflightDisambiguatesCommittedButUnmarkedOnTurn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	tr := usage.NewTracker()

	var ledgerSpend atomic.Int64
	var queryCount atomic.Int32
	var deferredNotify func()
	a, err := New(&countedCostLLM{name: pricedModel},
		WithSession("u-committed-unmarked", "s-committed-unmarked"),
		WithUsageTracker(tr),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 10.0}),
		WithDailySpendSource(func(context.Context) (float64, error) {
			n := queryCount.Add(1)
			switch n {
			case 1:
				// Append to tracker with notify deferred (seq == 0), while
				// the external store already reflects the committed $6.
				_, deferredNotify = tr.AppendSideUsageDeferred(pricedModel, usage.TurnUsage{InputTokens: 1_000_000}, usage.Pricing{InputPerMTok: 6.0})
				ledgerSpend.Store(6)
			case 2:
				// markOnTurnDone runs before retry #2 reads wmBefore/store,
				// OR runs right here before query #3.
				if deferredNotify != nil {
					deferredNotify()
					deferredNotify = nil
				}
			}
			return float64(ledgerSpend.Load()), nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.snapshotTurnStartCost()
	req := &adkmodel.LLMRequest{
		Model:    pricedModel,
		Contents: []*genai.Content{genai.NewContentFromText("short prompt", genai.RoleUser)},
	}
	rel, err := a.preflightCostCeilingRequest(preflightCall{ctx: ctx, req: req, model: pricedModel})
	if err != nil {
		t.Fatalf("preflight falsely refused committed-but-unmarked $6 turn vs $10 cap: %v", err)
	}
	if rel != nil {
		rel(false)
	}
	if got := queryCount.Load(); got < 2 {
		t.Fatalf("daily spend queryCount = %d, want >= 2 (disambiguation retry)", got)
	}
}

// TestDailyCostCeiling_InnocentSiblingCutResetsPerTurnStreak proves that a
// daily-cap cut on an innocent session (caused by another session exhausting
// shared spend) does not freeze turnCeilingStreak across turns (#1275).
func TestDailyCostCeiling_InnocentSiblingCutResetsPerTurnStreak(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	price := usage.PriceFor(pricedModel, nil)
	if price.Unpriced || price.InputPerMTok <= 0 {
		t.Fatalf("pricedModel %q unpriced", pricedModel)
	}
	// Make a prompt whose estimated input cost (~$2) trips MaxTurnUSD ($1)
	// while staying well under MaxDailyUSD ($100).
	perTurnCap := 1.0
	dailyCap := 100.0
	bigTokens := int(math.Ceil((2.0 / price.InputPerMTok) * 1_000_000))
	bigPrompt := strings.Repeat("word ", bigTokens)

	var sharedSpend atomic.Int64
	tr := usage.NewTracker()
	a, err := New(&countedCostLLM{
		name: pricedModel,
		response: &adkmodel.LLMResponse{
			Content:      genai.NewContentFromText("ok", genai.RoleModel),
			TurnComplete: true,
		},
	},
		WithSession("u-streak-reset", "s-streak-reset"),
		WithUsageTracker(tr),
		WithCostCeiling(CostCeiling{MaxTurnUSD: perTurnCap, MaxDailyUSD: dailyCap}),
		WithDailySpendSource(func(context.Context) (float64, error) {
			return float64(sharedSpend.Load()), nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Turns 1 & 2: two consecutive per-turn trips (streak = 2 < 3).
	for i := 1; i <= 2; i++ {
		for range a.Run(ctx, bigPrompt) {
		}
		if tripped, reason := a.CostCeilingTripped(); tripped {
			t.Fatalf("turn %d halted early: %q", i, reason)
		}
	}

	// Turn 3: another session pushes shared daily spend to $99.9999 so a tiny
	// prompt is cut at daily preflight as an innocent sibling (own spend = $0).
	// This must NOT preserve the per-turn streak across the turn boundary.
	sharedSpend.Store(100)
	a.snapshotTurnStartCost()
	// Simulate an in-turn innocent sibling daily cut during turn 3.
	if rel, err := a.preflightCostCeilingRequest(preflightCall{
		ctx: ctx,
		req: &adkmodel.LLMRequest{
			Model:    pricedModel,
			Contents: []*genai.Content{genai.NewContentFromText("hi", genai.RoleUser)},
		},
		model: pricedModel,
	}); !errors.Is(err, context.Canceled) || rel != nil {
		t.Fatalf("turn 3 sibling daily preflight = (%v, %v), want (nil, context.Canceled)", rel, err)
	}
	sharedSpend.Store(0)

	// Turn 4: one more per-turn trip. Because turn 3 cleared the streak, this
	// must be streak=1 and must NOT escalate to a permanent session halt.
	for range a.Run(ctx, bigPrompt) {
	}
	if tripped, reason := a.CostCeilingTripped(); tripped {
		t.Fatalf("turn 4 escalated to session halt after innocent sibling daily cut: %q", reason)
	}
}

// TestRunOneShot_WithUsageTrackerOverrideRecordsDailySpend proves that when a
// caller supplies a custom tracker via OneShotConfig.AgentOptions
// (WithUsageTracker), RunOneShot chains its rolling 24h spend hook via
// PushOnTurn so BOTH the caller's existing SetOnTurn observer AND daily spend
// tracking receive turns, and detaches cleanly on exit (#1275).
func TestRunOneShot_WithUsageTrackerOverrideRecordsDailySpend(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	appName := "app-oneshot-custom-tracker-" + t.Name()
	customTr := usage.NewTracker()
	var callerObserved atomic.Int32
	customTr.SetOnTurn(func(usage.Turn) {
		callerObserved.Add(1)
	})

	llm := &countedCostLLM{
		name: pricedModel,
		response: &adkmodel.LLMResponse{
			Content: genai.NewContentFromText("done", genai.RoleModel),
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     1_000_000,
				CandidatesTokenCount: 0,
			},
			TurnComplete: true,
		},
	}
	res, err := RunOneShot(ctx, OneShotConfig{
		Model: llm,
		AgentOptions: []Option{
			WithAppName(appName),
			WithUsageTracker(customTr),
			WithCostCeiling(CostCeiling{MaxDailyUSD: 100.0}),
		},
	}, "hello")
	if err != nil {
		t.Fatalf("RunOneShot: %v", err)
	}
	if res.Usage.CostUSD <= 0 {
		t.Fatalf("OneShotResult.Usage.CostUSD = %v, want > 0 from custom tracker", res.Usage.CostUSD)
	}
	if got := callerObserved.Load(); got != 1 {
		t.Fatalf("caller SetOnTurn observer count = %d, want 1 (RunOneShot must not clobber caller observer)", got)
	}
	beforeAfter := SharedDailySpendUSD(appName)
	if beforeAfter <= 0 {
		t.Fatalf("SharedDailySpendUSD(%q) = %v, want > 0 (custom tracker turns must be recorded)", appName, beforeAfter)
	}
	// After RunOneShot returns, the facade hook must be detached while the
	// caller's own SetOnTurn observer continues receiving turns.
	customTr.AppendUsage(pricedModel, usage.TurnUsage{InputTokens: 1_000_000}, usage.Pricing{InputPerMTok: 1.0})
	if got := callerObserved.Load(); got != 2 {
		t.Fatalf("caller SetOnTurn observer count after RunOneShot = %d, want 2", got)
	}
	if after := SharedDailySpendUSD(appName); after != beforeAfter {
		t.Fatalf("SharedDailySpendUSD changed after RunOneShot exit (%v -> %v); facade hook leaked", beforeAfter, after)
	}
}

// TestAddDailyCostBudget_WakesStrandedInboxOnUnlatchedSibling proves that
// raising MaxDailyUSD via AddDailyCostBudget on an unlatched sibling session
// releases a wake when inbox messages were stranded by prior daily-cap
// preflight refusals (#1275).
func TestAddDailyCostBudget_WakesStrandedInboxOnUnlatchedSibling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, err := New(&countedCostLLM{name: pricedModel},
		WithSession("u-wake-daily", "s-wake-daily"),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 50.0}),
		WithDailySpendSource(func(context.Context) (float64, error) { return 55.0, nil }),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	wakeCh := a.WakeRequested()
	if err := a.Inject("stranded prompt"); err != nil {
		t.Fatalf("Inject: %v", err)
	}
	// Drain the initial inject wake as WakeLoop would before preflight refuses.
	select {
	case <-wakeCh:
	default:
		t.Fatal("expected initial wake from Inject")
	}
	// Run refuses at preflight-cost-ceiling, leaving the message in inbox.
	var runErr error
	for _, err := range a.Run(ctx, "") {
		if err != nil {
			runErr = err
		}
	}
	if !IsCostCeilingExceeded(runErr) {
		t.Fatalf("Run err = %v, want IsCostCeilingExceeded", runErr)
	}
	if tripped, _ := a.CostCeilingTripped(); tripped {
		t.Fatal("expected unlatched sibling session (CostCeilingTripped=false)")
	}
	if a.PendingInboxCount() == 0 {
		t.Fatal("expected stranded message still in inbox")
	}
	// Raising MaxDailyUSD must fire WakeRequested so WakeLoop drains the inbox.
	if _, err := a.AddDailyCostBudget(10.0); err != nil {
		t.Fatalf("AddDailyCostBudget: %v", err)
	}
	select {
	case <-wakeCh:
	default:
		t.Fatal("AddDailyCostBudget did not fire WakeRequested for stranded inbox message")
	}
}

// TestEnforceDailyCostCeiling_DoesNotAdvancePastUncommittedOnTurn proves that
// enforceDailyCostCeiling only advances lastDailyCheckTurns for turns whose
// SetOnTurn store write completed before the clean dailySpendUSD read, so a
// concurrent side turn whose SpendStore write commits later still latches a
// durable daily halt on the post-turn enforcement pass (#1275).
func TestEnforceDailyCostCeiling_DoesNotAdvancePastUncommittedOnTurn(t *testing.T) {
	t.Parallel()
	tr := usage.NewTracker()
	var storeSpend atomic.Int64
	tr.SetOnTurn(func(turn usage.Turn) {
		storeSpend.Add(int64(math.Round(turn.CostUSD)))
	})
	a, err := New(&countedCostLLM{name: pricedModel},
		WithSession("u-enforce-wm", "s-enforce-wm"),
		WithUsageTracker(tr),
		WithCostCeiling(CostCeiling{MaxDailyUSD: 10.0}),
		WithDailySpendSource(func(context.Context) (float64, error) {
			return float64(storeSpend.Load()), nil
		}),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.snapshotTurnStartCost()
	// Concurrent subagent appends $12 to parent tracker with notify deferred
	// (onTurnSeq == 0, store still at $0).
	_, notify := tr.AppendSideUsageDeferred(pricedModel, usage.TurnUsage{InputTokens: 1_000_000}, usage.Pricing{InputPerMTok: 12.0})
	// In-turn check, pre-turn preflight, and snapshotTurnStartCost see $0 < $10;
	// none of them may advance lastDailyCheckTurns past the uncommitted seq == 0 turn,
	// even when notify() commits between preflight and snapshotTurnStartCost.
	if a.maybeEnforceCostCeiling(true) {
		t.Fatal("unexpected trip while storeSpend=0")
	}
	checked, err := a.preflightCostCeilingWithContext(context.Background())
	if err != nil || !checked {
		t.Fatalf("preflightCostCeilingWithContext while storeSpend=0 = (%v, %v), want (true, nil)", checked, err)
	}
	// Commit $12 right between preflight-cost-ceiling and snapshot-turn-start-cost.
	notify()
	a.snapshotTurnStartCostWithDailyChecked(checked)
	// Post-turn check sees $12 >= $10 and billedHere=true -> must latch halt!
	if !a.maybeEnforceCostCeiling(false) {
		t.Fatal("post-turn enforceDailyCostCeiling failed to trip after deferred onTurn committed $12")
	}
	if tripped, _ := a.CostCeilingTripped(); !tripped {
		t.Fatal("CostCeilingTripped = false after post-turn daily over-cap commit, want true")
	}

	// Verify an aborted preflight (where snapshotTurnStartCost never runs)
	// leaves NO sticky state on Agent: a later direct snapshotTurnStartCost()
	// (e.g. RunWithContents) re-seeds lastDailyCheckTurns from committed turns.
	a.ResetCostCeiling()
	storeSpend.Store(0)
	if _, err := a.preflightCostCeilingWithContext(context.Background()); err != nil {
		t.Fatalf("preflight before abort: %v", err)
	}
	// Another already-committed turn lands before a direct snapshotTurnStartCost().
	tr.AppendUsage(pricedModel, usage.TurnUsage{InputTokens: 1_000_000}, usage.Pricing{InputPerMTok: 1.0})
	a.snapshotTurnStartCost()
	a.mu.Lock()
	gotTurns := a.lastDailyCheckTurns
	a.mu.Unlock()
	if gotTurns != 2 {
		t.Fatalf("direct snapshotTurnStartCost after aborted preflight set lastDailyCheckTurns = %d, want 2", gotTurns)
	}
}
