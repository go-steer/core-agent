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

package attachadapter

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"google.golang.org/adk/v2/session"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/attach"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/usage"
	"github.com/go-steer/core-agent/v3/pkg/watchdog"
)

// tripSessionCeiling builds an adapter over an agent whose session
// spend already exceeds a $10 ceiling, then drives one Run so the
// enforcement pass at the top of Run trips it — the same path a real
// runaway takes.
func tripSessionCeiling(t *testing.T, spentUSD float64) (*Adapter, *agent.Agent) {
	t.Helper()
	tr := usage.NewTracker()
	tr.Append("test", int(spentUSD*1_000_000), 0, usage.Pricing{InputPerMTok: 1})
	a := newEchoAgent(t,
		agent.WithUsageTracker(tr),
		agent.WithCostCeiling(agent.CostCeiling{MaxSessionUSD: 10}),
	)
	for range a.Run(context.Background(), "hello") { //nolint:revive // drain
	}
	if tripped, _ := a.CostCeilingTripped(); !tripped {
		t.Fatalf("setup: ceiling did not trip at $%.2f against $10", spentUSD)
	}
	return New(a), a
}

func TestAttachGuardrails_ReportsArmedAndTrippedState(t *testing.T) {
	t.Parallel()
	ad, _ := tripSessionCeiling(t, 12)

	info := ad.AttachGuardrails()
	if !info.Halted {
		t.Error("Halted = false with a tripped cost ceiling")
	}
	cc := info.CostCeiling
	if cc.MaxSessionUSD != 10 || cc.SessionCostUSD != 12 {
		t.Errorf("cost ceiling = %+v, want $12 of $10", cc)
	}
	if !cc.Tripped || !cc.WouldRetrip {
		t.Errorf("a $12-of-$10 trip must report tripped + would_retrip: %+v", cc)
	}
	if info.Watchdog.Mode != "off" {
		t.Errorf("watchdog mode = %q, want off (none wired)", info.Watchdog.Mode)
	}
}

func TestAttachGuardrails_NilAgentIsSafe(t *testing.T) {
	t.Parallel()
	info := New(nil).AttachGuardrails()
	if info.Halted || info.Watchdog.Mode != "off" {
		t.Errorf("capability-only adapter = %+v, want everything off", info)
	}
}

// The core refusal: clearing a per-session trip with no extra budget
// would be undone by the next turn, so it's refused with
// ErrGuardrailRetrip and the agent is left untouched.
func TestAttachResetGuardrail_RefusesBareResetOfSessionTrip(t *testing.T) {
	t.Parallel()
	ad, a := tripSessionCeiling(t, 12)

	_, err := ad.AttachResetGuardrail(attach.GuardrailResetRequest{})
	if !errors.Is(err, attach.ErrGuardrailRetrip) {
		t.Fatalf("err = %v, want ErrGuardrailRetrip", err)
	}
	if !strings.Contains(err.Error(), "12.0000") || !strings.Contains(err.Error(), "10.0000") {
		t.Errorf("refusal must carry spend + ceiling: %q", err)
	}
	if tripped, _ := a.CostCeilingTripped(); !tripped {
		t.Error("a refused reset must leave the trip in place")
	}
	if a.CostCeilingLimits().MaxSessionUSD != 10 {
		t.Error("a refused reset must not mutate the ceiling")
	}
}

// Too-small a budget is still a refusal — and still mutates nothing,
// so the operator doesn't have to guess how much of their request was
// applied before it failed.
func TestAttachResetGuardrail_InsufficientBudgetIsAtomic(t *testing.T) {
	t.Parallel()
	ad, a := tripSessionCeiling(t, 12)

	_, err := ad.AttachResetGuardrail(attach.GuardrailResetRequest{AdditionalBudgetUSD: 1})
	if !errors.Is(err, attach.ErrGuardrailRetrip) {
		t.Fatalf("err = %v, want ErrGuardrailRetrip ($10 + $1 < $12)", err)
	}
	if a.CostCeilingLimits().MaxSessionUSD != 10 {
		t.Errorf("ceiling = %v, want the untouched $10 — a refused reset is atomic",
			a.CostCeilingLimits().MaxSessionUSD)
	}
}

func TestAttachResetGuardrail_BudgetClearsTheTrip(t *testing.T) {
	t.Parallel()
	ad, a := tripSessionCeiling(t, 12)

	resp, err := ad.AttachResetGuardrail(attach.GuardrailResetRequest{AdditionalBudgetUSD: 5})
	if err != nil {
		t.Fatalf("AttachResetGuardrail: %v", err)
	}
	if len(resp.Reset) != 1 || resp.Reset[0] != attach.GuardrailCostCeiling {
		t.Errorf("Reset = %v, want [cost_ceiling]", resp.Reset)
	}
	if resp.BudgetAddedUSD != 5 {
		t.Errorf("BudgetAddedUSD = %v, want 5", resp.BudgetAddedUSD)
	}
	if tripped, _ := a.CostCeilingTripped(); tripped {
		t.Error("trip flag should be clear")
	}
	if resp.Guardrails.CostCeiling.MaxSessionUSD != 15 {
		t.Errorf("echoed ceiling = %v, want 15", resp.Guardrails.CostCeiling.MaxSessionUSD)
	}
	// Raising the bar must not rewrite what the session actually
	// spent — /usage and the eventlog keep counting the same dollars.
	if resp.Guardrails.CostCeiling.SessionCostUSD != 12 {
		t.Errorf("spend = %v, want the untouched $12", resp.Guardrails.CostCeiling.SessionCostUSD)
	}
	// And the next turn must not immediately re-trip.
	for range a.Run(context.Background(), "again") { //nolint:revive // drain
	}
	if tripped, reason := a.CostCeilingTripped(); tripped {
		t.Errorf("re-tripped after a budgeted reset: %s", reason)
	}
}

func TestAttachResetGuardrail_UntrippedIsANoOpSuccess(t *testing.T) {
	t.Parallel()
	ad := New(newEchoAgent(t))
	resp, err := ad.AttachResetGuardrail(attach.GuardrailResetRequest{})
	if err != nil {
		t.Fatalf("a defensive reset should succeed: %v", err)
	}
	if len(resp.Reset) != 0 {
		t.Errorf("Reset = %v, want empty", resp.Reset)
	}
	if !strings.Contains(resp.Message, "nothing to reset") {
		t.Errorf("Message = %q, want it to say nothing was tripped", resp.Message)
	}
}

// Scoping: /guardrail reset watchdog must not touch the cost ceiling.
// An operator clearing one backstop hasn't consented to clearing the
// other, and the retrip guard must not fire for an out-of-scope
// ceiling either — that would make a watchdog reset impossible on any
// session that had also blown its budget.
func TestAttachResetGuardrail_WatchdogScopeLeavesTheCeilingAlone(t *testing.T) {
	t.Parallel()
	ad, a := tripSessionCeiling(t, 12)

	resp, err := ad.AttachResetGuardrail(attach.GuardrailResetRequest{Guardrail: attach.GuardrailWatchdog})
	if err != nil {
		t.Fatalf("watchdog-scoped reset must not be blocked by a cost trip: %v", err)
	}
	if len(resp.Reset) != 0 {
		t.Errorf("Reset = %v, want empty (no watchdog was tripped)", resp.Reset)
	}
	if tripped, _ := a.CostCeilingTripped(); !tripped {
		t.Error("a watchdog-scoped reset cleared the cost ceiling too")
	}
	// "nothing to reset" while the session stays halted is exactly
	// the message that makes operators think the command is broken.
	if !strings.Contains(resp.Message, "still halted by cost_ceiling") {
		t.Errorf("Message = %q, want it to say the session is still halted", resp.Message)
	}
}

// Budget only means something for the cost ceiling. Silently dropping
// it on a watchdog-scoped reset would let an operator believe they'd
// bought runway they hadn't.
func TestAttachResetGuardrail_RejectsBudgetOnWatchdogScope(t *testing.T) {
	t.Parallel()
	ad, a := tripSessionCeiling(t, 12)

	_, err := ad.AttachResetGuardrail(attach.GuardrailResetRequest{
		Guardrail:           attach.GuardrailWatchdog,
		AdditionalBudgetUSD: 5,
	})
	if err == nil {
		t.Fatal("want an error for budget on a watchdog-scoped reset")
	}
	if errors.Is(err, attach.ErrGuardrailRetrip) {
		t.Errorf("wrong error class (that maps to 409, not 400): %v", err)
	}
	if a.CostCeilingLimits().MaxSessionUSD != 10 {
		t.Error("the rejected budget was applied anyway")
	}
}

// cost_ceiling in the capabilities frame was hardcoded false before
// #666; it must now track whether a bound is actually armed.
func TestAttachCapabilities_ReportsGuardrails(t *testing.T) {
	t.Parallel()
	rep := New(newEchoAgent(t)).AttachCapabilities()
	if !rep.Guardrails {
		t.Error("Guardrails = false for a live agent")
	}
	if rep.CostCeiling {
		t.Error("CostCeiling = true with no ceiling configured")
	}

	armed := New(newEchoAgent(t, agent.WithCostCeiling(agent.CostCeiling{MaxTurnUSD: 1}))).AttachCapabilities()
	if !armed.CostCeiling {
		t.Error("CostCeiling = false with a $1 per-turn ceiling armed")
	}
}

// The reset surface is the only writer of the durable reset row (#643 /
// #331): both operator paths — the TUI's /guardrail and POST
// /guardrails/reset — go through AttachResetGuardrail, so persisting
// here is what keeps the two from drifting. Fails on pre-#643 code:
// nothing wrote the row, so the halt came back on the next restart.
func TestAttachResetGuardrail_PersistsOneRow(t *testing.T) {
	t.Parallel()
	h, err := eventlog.Open(context.Background(),
		sqlite.Open(filepath.Join(t.TempDir(), "session.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	tr := usage.NewTracker()
	tr.Append("test", 12_000_000, 0, usage.Pricing{InputPerMTok: 1}) // $12 of $10
	a := newEchoAgent(t,
		agent.WithEventLog(h),
		agent.WithSession("u", "s-reset-row"),
		agent.WithUsageTracker(tr),
		agent.WithCostCeiling(agent.CostCeiling{MaxSessionUSD: 10}),
	)
	if _, err := h.Service.Create(context.Background(), &session.CreateRequest{
		AppName: a.AppName(), UserID: "u", SessionID: "s-reset-row",
	}); err != nil {
		t.Fatalf("session Create: %v", err)
	}
	for range a.Run(context.Background(), "hello") { //nolint:revive // drain
	}
	if tripped, _ := a.CostCeilingTripped(); !tripped {
		t.Fatal("setup: ceiling did not trip")
	}

	resp, err := New(a).AttachResetGuardrail(attach.GuardrailResetRequest{
		Guardrail:           attach.GuardrailCostCeiling,
		AdditionalBudgetUSD: 5,
		Caller:              "alice@example.com",
	})
	if err != nil {
		t.Fatalf("AttachResetGuardrail: %v", err)
	}
	if len(resp.Reset) != 1 || resp.BudgetAddedUSD != 5 {
		t.Fatalf("reset response = %+v, want the ceiling cleared and $5 added", resp)
	}

	getResp, err := h.Service.Get(context.Background(), &session.GetRequest{
		AppName: a.AppName(), UserID: "u", SessionID: "s-reset-row",
	})
	if err != nil {
		t.Fatalf("session Get: %v", err)
	}
	var rows int
	for ev := range getResp.Session.Events().All() {
		if ev.Author != attach.GuardrailResetEventAuthor {
			continue
		}
		rows++
		if ev.CustomMetadata["caller"] != "alice@example.com" {
			t.Errorf("caller = %v, want the authenticated identity", ev.CustomMetadata["caller"])
		}
		if ev.CustomMetadata["budget_added_usd"] != 5.0 {
			t.Errorf("budget_added_usd = %v, want 5", ev.CustomMetadata["budget_added_usd"])
		}
	}
	if rows != 1 {
		t.Errorf("durable reset rows = %d, want exactly 1 per operator action", rows)
	}
}

// TestAttachResetGuardrail_BeforeFirstRunRestoresPreExistingState verifies that
// GET /guardrails and POST /guardrails/reset on a freshly restarted process
// (before the first Run) restore durable guardrail state — including any
// pre-upgrade legacy guardrail events — so the operator sees the halt and can
// clear it without losing pre-existing budget extensions (#1439).
func TestAttachResetGuardrail_BeforeFirstRunRestoresPreExistingState(t *testing.T) {
	t.Parallel()
	h, err := eventlog.Open(context.Background(),
		sqlite.Open(filepath.Join(t.TempDir(), "session.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	tr := usage.NewTracker()
	tr.Append("test", 12_000_000, 0, usage.Pricing{InputPerMTok: 1}) // $12 of $10
	first := newEchoAgent(t,
		agent.WithEventLog(h),
		agent.WithSession("u", "s-1439-attach"),
		agent.WithUsageTracker(tr),
		agent.WithCostCeiling(agent.CostCeiling{MaxSessionUSD: 10}),
	)
	if _, err := h.Service.Create(context.Background(), &session.CreateRequest{
		AppName: first.AppName(), UserID: "u", SessionID: "s-1439-attach",
	}); err != nil {
		t.Fatalf("session Create: %v", err)
	}
	for range first.Run(context.Background(), "hello") { //nolint:revive // drain
	}
	// Simulate a pre-upgrade DB by deleting agent_guardrail_state while leaving
	// the legacy cost-trip event in agent_eventlog.
	if err := h.DB.Exec("DELETE FROM agent_guardrail_state").Error; err != nil {
		t.Fatalf("clear agent_guardrail_state: %v", err)
	}

	restarted := newEchoAgent(t,
		agent.WithEventLog(h),
		agent.WithSession("u", "s-1439-attach"),
		agent.WithUsageTracker(tr),
		agent.WithCostCeiling(agent.CostCeiling{MaxSessionUSD: 10}),
	)
	ad := New(restarted)

	// Before any Run, AttachGuardrails must report the restored halt.
	info := ad.AttachGuardrails()
	if !info.Halted || !info.CostCeiling.Tripped {
		t.Fatalf("AttachGuardrails before first Run = %+v, want Halted=true CostCeiling.Tripped=true", info)
	}

	// And AttachResetGuardrail on another fresh restart must clear the restored halt.
	restarted2 := newEchoAgent(t,
		agent.WithEventLog(h),
		agent.WithSession("u", "s-1439-attach"),
		agent.WithUsageTracker(tr),
		agent.WithCostCeiling(agent.CostCeiling{MaxSessionUSD: 10}),
	)
	resp, err := New(restarted2).AttachResetGuardrail(attach.GuardrailResetRequest{
		Guardrail:           attach.GuardrailCostCeiling,
		AdditionalBudgetUSD: 5,
		Caller:              "alice@example.com",
	})
	if err != nil {
		t.Fatalf("AttachResetGuardrail before first Run: %v", err)
	}
	if len(resp.Reset) != 1 || resp.Reset[0] != attach.GuardrailCostCeiling {
		t.Errorf("Reset = %v, want [cost_ceiling]", resp.Reset)
	}
	if resp.Guardrails.Halted || resp.Guardrails.CostCeiling.MaxSessionUSD != 15 {
		t.Errorf("Guardrails after reset = %+v, want Halted=false MaxSessionUSD=15", resp.Guardrails)
	}
}

func TestAttachGuardrails_DailyCapRetripRaiseAndAgeOut(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "daily-attach.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	var dailySpent atomic.Int64
	dailySpent.Store(10) // start under cap, then cross during turn to genuinely trip
	tr := usage.NewTracker()
	a := newEchoAgent(t,
		agent.WithEventLog(h),
		agent.WithSession("u", "s-daily-attach"),
		agent.WithUsageTracker(tr),
		agent.WithCostCeiling(agent.CostCeiling{MaxDailyUSD: 50}),
		agent.WithDailySpendSource(func(context.Context) (float64, error) { return float64(dailySpent.Load()), nil }),
	)
	if _, err := h.Service.Create(ctx, &session.CreateRequest{
		AppName: a.AppName(), UserID: "u", SessionID: "s-daily-attach",
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	ad := New(a)
	if !ad.AttachCapabilities().CostCeiling {
		t.Fatal("AttachCapabilities().CostCeiling = false when only MaxDailyUSD is set")
	}

	// Drive one turn that bills on this session and crosses the $50 daily cap so CostCeilingTripped latches.
	for range a.Run(ctx, "hello") { //nolint:revive // drain
		tr.Append("echo", 1_000_000, 0, usage.Pricing{InputPerMTok: 42})
		dailySpent.Store(52)
	}
	if tripped, _ := a.CostCeilingTripped(); !tripped {
		t.Fatal("setup: daily ceiling did not trip")
	}
	info := ad.AttachGuardrails()
	if info.CostCeiling.MaxDailyUSD != 50 || info.CostCeiling.DailyCostUSD != 52 || !info.CostCeiling.WouldRetrip {
		t.Fatalf("AttachGuardrails = %+v, want MaxDaily=50 DailyCost=52 WouldRetrip=true", info.CostCeiling)
	}

	// Bare reset on the tripped session must be refused with ErrGuardrailRetrip while daily spend >= cap.
	if _, err := ad.AttachResetGuardrail(attach.GuardrailResetRequest{
		Guardrail: attach.GuardrailCostCeiling,
	}); !errors.Is(err, attach.ErrGuardrailRetrip) {
		t.Fatalf("bare reset err = %v, want ErrGuardrailRetrip", err)
	}

	// Insufficient budget (+$1 -> $51 <= $52) must also be refused without mutating,
	// reporting the unchanged $50 ceiling and the total >$2 addition required.
	_, err = ad.AttachResetGuardrail(attach.GuardrailResetRequest{
		Guardrail:           attach.GuardrailCostCeiling,
		AdditionalBudgetUSD: 1,
	})
	if !errors.Is(err, attach.ErrGuardrailRetrip) {
		t.Fatalf("under-budget reset err = %v, want ErrGuardrailRetrip", err)
	}
	if !strings.Contains(err.Error(), "$50.0000") || !strings.Contains(err.Error(), "$2.0000") {
		t.Errorf("under-budget error = %q, want unchanged $50.0000 ceiling and total $2.0000 shortfall", err)
	}
	if a.CostCeilingLimits().MaxDailyUSD != 50 {
		t.Fatalf("rejected budget mutated MaxDailyUSD to %v", a.CostCeilingLimits().MaxDailyUSD)
	}

	// Transient daily spend query failure on a tripped session must return a server error, NOT ErrGuardrailRetrip (409).
	var errSpend atomic.Int64
	var failQuery atomic.Bool
	errSpend.Store(10)
	trErr := usage.NewTracker()
	aErr := newEchoAgent(t,
		agent.WithSession("u", "s-daily-err-reset"),
		agent.WithUsageTracker(trErr),
		agent.WithCostCeiling(agent.CostCeiling{MaxDailyUSD: 50}),
		agent.WithDailySpendSource(func(context.Context) (float64, error) {
			if failQuery.Load() {
				return 0, errors.New("db unavailable")
			}
			return float64(errSpend.Load()), nil
		}),
	)
	for range aErr.Run(ctx, "hello") { //nolint:revive // drain
		trErr.Append("echo", 1_000_000, 0, usage.Pricing{InputPerMTok: 42})
		errSpend.Store(52)
	}
	if tripped, _ := aErr.CostCeilingTripped(); !tripped {
		t.Fatal("setup: aErr did not trip daily cap")
	}
	failQuery.Store(true)
	if _, derr := New(aErr).AttachResetGuardrail(attach.GuardrailResetRequest{
		Guardrail: attach.GuardrailCostCeiling,
	}); !errors.Is(derr, attach.ErrGuardrailUnavailable) || errors.Is(derr, attach.ErrGuardrailRetrip) {
		t.Fatalf("reset on DB error = %v, want ErrGuardrailUnavailable (503, not 409)", derr)
	}

	// Sufficient budget (+$10 -> $60 > $52) succeeds and raises ONLY the daily ceiling.
	resp, err := ad.AttachResetGuardrail(attach.GuardrailResetRequest{
		Guardrail:           attach.GuardrailCostCeiling,
		AdditionalBudgetUSD: 10,
		Caller:              "ops@example.com",
	})
	if err != nil {
		t.Fatalf("reset +10: %v", err)
	}
	if resp.BudgetAddedUSD != 0 || resp.DailyBudgetAddedUSD != 10 {
		t.Fatalf("daily-only reset budgets = (session=%v, daily=%v), want (0, 10)", resp.BudgetAddedUSD, resp.DailyBudgetAddedUSD)
	}
	if resp.Guardrails.CostCeiling.MaxDailyUSD != 60 || resp.Guardrails.CostCeiling.WouldRetrip {
		t.Fatalf("post-raise guardrails = %+v, want MaxDaily=60 WouldRetrip=false", resp.Guardrails.CostCeiling)
	}
	if !strings.Contains(resp.Message, "daily ceiling raised by $10.00 to $60.00") {
		t.Errorf("reset message = %q, want daily ceiling raise description", resp.Message)
	}

	// Dual retrip (both session and daily exceeded): raises BOTH ceilings atomically.
	trDual := usage.NewTracker()
	trDual.Append("test", 12_000_000, 0, usage.Pricing{InputPerMTok: 1}) // $12 >= $10 session cap
	aDual := newEchoAgent(t,
		agent.WithEventLog(h),
		agent.WithSession("u", "s-dual-attach"),
		agent.WithUsageTracker(trDual),
		agent.WithCostCeiling(agent.CostCeiling{MaxSessionUSD: 10, MaxDailyUSD: 50}),
		agent.WithDailySpendSource(func(context.Context) (float64, error) { return 52.0, nil }),
	)
	if _, err := h.Service.Create(ctx, &session.CreateRequest{
		AppName: aDual.AppName(), UserID: "u", SessionID: "s-dual-attach",
	}); err != nil {
		t.Fatalf("Create dual: %v", err)
	}
	for range aDual.Run(ctx, "hello") { //nolint:revive // drain
	}
	respDual, err := New(aDual).AttachResetGuardrail(attach.GuardrailResetRequest{
		Guardrail:           attach.GuardrailCostCeiling,
		AdditionalBudgetUSD: 5,
		Caller:              "ops@example.com",
	})
	if err != nil {
		t.Fatalf("dual reset +5: %v", err)
	}
	if respDual.BudgetAddedUSD != 5 || respDual.DailyBudgetAddedUSD != 5 {
		t.Fatalf("dual reset budgets = (session=%v, daily=%v), want (5, 5)", respDual.BudgetAddedUSD, respDual.DailyBudgetAddedUSD)
	}
	if respDual.Guardrails.CostCeiling.MaxSessionUSD != 15 || respDual.Guardrails.CostCeiling.MaxDailyUSD != 55 {
		t.Fatalf("dual reset limits = %+v, want session=15 daily=55", respDual.Guardrails.CostCeiling)
	}

	// Bare reset succeeds once rolling 24h spend ages below the daily cap.
	var agedSpend atomic.Int64
	agedSpend.Store(55)
	trAged := usage.NewTracker()
	aAged := newEchoAgent(t,
		agent.WithEventLog(h),
		agent.WithSession("u", "s-aged-attach"),
		agent.WithUsageTracker(trAged),
		agent.WithCostCeiling(agent.CostCeiling{MaxDailyUSD: 50}),
		agent.WithDailySpendSource(func(context.Context) (float64, error) { return float64(agedSpend.Load()), nil }),
	)
	if _, err := h.Service.Create(ctx, &session.CreateRequest{
		AppName: aAged.AppName(), UserID: "u", SessionID: "s-aged-attach",
	}); err != nil {
		t.Fatalf("Create aged: %v", err)
	}
	// Trip while spend is $55 (start under cap, cross during turn, then age out).
	agedSpend.Store(10)
	for range aAged.Run(ctx, "hello") { //nolint:revive // drain
		trAged.Append("echo", 1_000_000, 0, usage.Pricing{InputPerMTok: 45})
		agedSpend.Store(55)
	}
	if tripped, _ := aAged.CostCeilingTripped(); !tripped {
		t.Fatal("setup: aged agent did not trip daily cap")
	}
	// Spend ages out of the 24h window -> bare reset clears the halt.
	agedSpend.Store(0)
	respBare, err := New(aAged).AttachResetGuardrail(attach.GuardrailResetRequest{
		Guardrail: attach.GuardrailCostCeiling,
		Caller:    "ops@example.com",
	})
	if err != nil {
		t.Fatalf("bare reset after 24h age-out: %v", err)
	}
	if respBare.Guardrails.Halted || len(respBare.Reset) != 1 || respBare.Reset[0] != attach.GuardrailCostCeiling {
		t.Fatalf("bare reset response = %+v, want Halted=false Reset=[cost_ceiling]", respBare)
	}
}

func TestAttachResetGuardrail_WatchdogAndHealthySessionUnblockedBySiblingDailyCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "sibling-daily-reset.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	blownDaily := func(context.Context) (float64, error) { return 52.0, nil }

	// 1. Watchdog-tripped (cost-unlatched) sibling session while shared daily cap is exhausted:
	//    default guardrail=all reset must clear watchdog instead of returning 409.
	aWD := newEchoAgent(t,
		agent.WithEventLog(h),
		agent.WithSession("u", "s-wd-sib"),
		agent.WithUsageTracker(usage.NewTracker()),
		agent.WithWatchdog(watchdog.NewDefaultWatchdog(), nil),
		agent.WithWatchdogEnforce(),
		agent.WithCostCeiling(agent.CostCeiling{MaxDailyUSD: 50}),
		agent.WithDailySpendSource(blownDaily),
	)
	if _, err := h.Service.Create(ctx, &session.CreateRequest{
		AppName: aWD.AppName(), UserID: "u", SessionID: "s-wd-sib",
	}); err != nil {
		t.Fatalf("Create watchdog sibling: %v", err)
	}
	if err := h.Guardrail.TripWatchdog(ctx, aWD.AppName(), "u", "s-wd-sib", "loop detected"); err != nil {
		t.Fatalf("TripWatchdog: %v", err)
	}
	respWD, err := New(aWD).AttachResetGuardrail(attach.GuardrailResetRequest{
		Caller: "ops@example.com", // default guardrail=all
	})
	if err != nil {
		t.Fatalf("watchdog reset with exhausted sibling daily cap failed: %v", err)
	}
	if len(respWD.Reset) != 1 || respWD.Reset[0] != attach.GuardrailWatchdog {
		t.Fatalf("watchdog reset = %v, want [watchdog]", respWD.Reset)
	}
	if tripped, _ := aWD.WatchdogTripped(); tripped {
		t.Fatal("watchdog remained tripped after reset")
	}

	// 2. Healthy unlatched sibling session while shared daily cap is exhausted:
	//    bare no-op reset must return 200 ("nothing to reset"), NOT 409.
	aHealthy := newEchoAgent(t,
		agent.WithSession("u", "s-healthy-sib"),
		agent.WithUsageTracker(usage.NewTracker()),
		agent.WithCostCeiling(agent.CostCeiling{MaxDailyUSD: 50}),
		agent.WithDailySpendSource(blownDaily),
	)
	respNoop, err := New(aHealthy).AttachResetGuardrail(attach.GuardrailResetRequest{})
	if err != nil {
		t.Fatalf("no-op reset on healthy sibling failed: %v", err)
	}
	if len(respNoop.Reset) != 0 || !strings.Contains(respNoop.Message, "nothing to reset") {
		t.Fatalf("healthy sibling no-op reset = %+v, want empty Reset + nothing-to-reset message", respNoop)
	}

	// 3. Insufficient explicit additional_budget_usd (+$1 -> $51 <= $52) on an
	//    unlatched sibling while daily cap is exhausted must be refused with
	//    ErrGuardrailRetrip (409) without mutating MaxDailyUSD.
	aRaise := newEchoAgent(t,
		agent.WithSession("u", "s-raise-sib"),
		agent.WithUsageTracker(usage.NewTracker()),
		agent.WithCostCeiling(agent.CostCeiling{MaxSessionUSD: 10, MaxDailyUSD: 50}),
		agent.WithDailySpendSource(blownDaily),
	)
	if _, err := New(aRaise).AttachResetGuardrail(attach.GuardrailResetRequest{
		Guardrail:           attach.GuardrailCostCeiling,
		AdditionalBudgetUSD: 1,
		Caller:              "ops@example.com",
	}); !errors.Is(err, attach.ErrGuardrailRetrip) {
		t.Fatalf("insufficient budget on unlatched sibling err = %v, want ErrGuardrailRetrip", err)
	}
	if aRaise.CostCeilingLimits().MaxDailyUSD != 50 {
		t.Fatalf("rejected budget mutated unlatched sibling MaxDailyUSD to %v", aRaise.CostCeilingLimits().MaxDailyUSD)
	}

	// 4. Sufficient pre-emptive budget raise (+$10 -> $60 > $52) on an unlatched
	//    sibling while daily cap is blown raises MaxDailyUSD cleanly (even when
	//    MaxSessionUSD is also configured).
	respRaise, err := New(aRaise).AttachResetGuardrail(attach.GuardrailResetRequest{
		Guardrail:           attach.GuardrailCostCeiling,
		AdditionalBudgetUSD: 10,
		Caller:              "ops@example.com",
	})
	if err != nil {
		t.Fatalf("pre-emptive daily raise on unlatched sibling failed: %v", err)
	}
	if respRaise.BudgetAddedUSD != 0 || respRaise.DailyBudgetAddedUSD != 10 {
		t.Fatalf("pre-emptive raise budgets = (session=%v, daily=%v), want (0, 10)", respRaise.BudgetAddedUSD, respRaise.DailyBudgetAddedUSD)
	}
	if respRaise.Guardrails.CostCeiling.MaxDailyUSD != 60 || respRaise.Guardrails.CostCeiling.MaxSessionUSD != 10 {
		t.Fatalf("pre-emptive raise limits = %+v, want daily=60 session=10", respRaise.Guardrails.CostCeiling)
	}
}

func TestAttachResetGuardrail_DailyTrippedAgedOutRoutesRaiseToDailyCeiling(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var dailySpend atomic.Int64
	dailySpend.Store(10)

	tr := usage.NewTracker()
	tr.Append("test", 2_000_000, 0, usage.Pricing{InputPerMTok: 1}) // $2 < $10 session cap
	a := newEchoAgent(t,
		agent.WithSession("u", "s-daily-aged-raise"),
		agent.WithUsageTracker(tr),
		agent.WithCostCeiling(agent.CostCeiling{MaxSessionUSD: 10, MaxDailyUSD: 50}),
		agent.WithDailySpendSource(func(context.Context) (float64, error) {
			return float64(dailySpend.Load()), nil
		}),
	)
	// Trip specifically on the daily ceiling ($52 >= $50) while session spend stays $3 < $10.
	for range a.Run(ctx, "hello") { //nolint:revive // drain
		tr.Append("test", 1_000_000, 0, usage.Pricing{InputPerMTok: 1})
		dailySpend.Store(52)
	}
	if tripped, reason := a.CostCeilingTripped(); !tripped || !strings.Contains(reason, "daily") {
		t.Fatalf("setup: CostCeilingTripped = (%v, %q), want daily trip", tripped, reason)
	}
	// Rolling 24h spend ages slightly below $50 right before the operator resets with +$10.
	dailySpend.Store(45)
	resp, err := New(a).AttachResetGuardrail(attach.GuardrailResetRequest{
		Guardrail:           attach.GuardrailCostCeiling,
		AdditionalBudgetUSD: 10,
		Caller:              "ops@example.com",
	})
	if err != nil {
		t.Fatalf("AttachResetGuardrail: %v", err)
	}
	if resp.BudgetAddedUSD != 0 || resp.DailyBudgetAddedUSD != 10 {
		t.Fatalf("budgets = (session=%v, daily=%v), want (0, 10)", resp.BudgetAddedUSD, resp.DailyBudgetAddedUSD)
	}
	if resp.Guardrails.CostCeiling.MaxDailyUSD != 60 || resp.Guardrails.CostCeiling.MaxSessionUSD != 10 {
		t.Fatalf("limits = %+v, want daily=60 session=10", resp.Guardrails.CostCeiling)
	}
}

// nonReportingGuardrailWrapper exposes attach.Registrant, GuardrailProvider,
// and CostCeilingArmedProvider without CapabilityReporter, exercising the
// interface-probing branch of GET /capabilities.
type nonReportingGuardrailWrapper struct {
	attach.Registrant
	attach.GuardrailProvider
	attach.CostCeilingArmedProvider
}

func TestCapabilities_MaxDailyUSDPerformsZeroDailySpendQueries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "caps-zero-db.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	var dailyQueries atomic.Int64
	a := newEchoAgent(t,
		agent.WithEventLog(h),
		agent.WithSession("u", "s-cap-zero-db"),
		agent.WithUsageTracker(usage.NewTracker()),
		agent.WithCostCeiling(agent.CostCeiling{MaxDailyUSD: 50}),
		agent.WithDailySpendSource(func(context.Context) (float64, error) {
			dailyQueries.Add(1)
			return 12.0, nil
		}),
	)
	if _, err := h.Service.Create(ctx, &session.CreateRequest{
		AppName: a.AppName(), UserID: "u", SessionID: "s-cap-zero-db",
	}); err != nil {
		t.Fatalf("Create session: %v", err)
	}
	ad := New(a)
	if !ad.AttachCapabilities().CostCeiling || !ad.AttachCostCeilingArmed() {
		t.Fatal("expected cost_ceiling armed when MaxDailyUSD > 0")
	}

	// Subscribe to SSE /events (which emits the capabilities frame first) via
	// both Adapter (CapabilityReporter) and a non-CapabilityReporter
	// GuardrailProvider+CostCeilingArmedProvider wrapper.
	for name, regAgent := range map[string]attach.Registrant{
		"adapter": ad,
		"non_reporting_probe": nonReportingGuardrailWrapper{
			Registrant:               ad,
			GuardrailProvider:        ad,
			CostCeilingArmedProvider: ad,
		},
	} {
		reg := attach.NewSessionRegistry()
		if _, err := reg.Register(regAgent); err != nil {
			t.Fatalf("%s register: %v", name, err)
		}
		srv, err := attach.NewServer(attach.Options{Registry: reg, Addr: "127.0.0.1:0"})
		if err != nil {
			t.Fatalf("%s NewServer: %v", name, err)
		}
		go func() { _ = srv.ListenAndServe() }()
		var base string
		for deadline := time.Now().Add(2 * time.Second); base == "" && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if addr := srv.Addr(); addr != "" {
				base = "http://" + addr
			}
		}
		if base == "" {
			_ = srv.Close()
			t.Fatalf("%s server failed to bind", name)
		}
		reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet,
			base+"/sessions/"+a.AppName()+"/s-cap-zero-db/events", nil)
		if err != nil {
			cancel()
			_ = srv.Close()
			t.Fatalf("%s request: %v", name, err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			_ = srv.Close()
			t.Fatalf("%s GET /events: %v", name, err)
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			cancel()
			_ = srv.Close()
			t.Fatalf("%s GET /events status = %d, want 200", name, resp.StatusCode)
		}
		// Read the first SSE frame (event: capabilities\ndata: {...}\n\n).
		var evName, dataLine string
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			line := sc.Text()
			if line == "" && evName != "" {
				break
			}
			if after, ok := strings.CutPrefix(line, "event: "); ok {
				evName = after
			} else if after, ok := strings.CutPrefix(line, "data: "); ok {
				dataLine = after
			}
		}
		_ = resp.Body.Close()
		cancel()
		_ = srv.Close()
		if evName != attach.EventCapabilities {
			t.Fatalf("%s first SSE event = %q, want %q", name, evName, attach.EventCapabilities)
		}
		var caps attach.Capabilities
		if err := json.Unmarshal([]byte(dataLine), &caps); err != nil {
			t.Fatalf("%s decode capabilities frame: %v (data=%q)", name, err, dataLine)
		}
		if !caps.Features["cost_ceiling"] {
			t.Fatalf("%s features[cost_ceiling] = false, want true", name)
		}
	}
	if got := dailyQueries.Load(); got != 0 {
		t.Fatalf("capabilities SSE frame invoked DailySpendSource %d times, want 0", got)
	}
}

// TestAttachResetGuardrail_NonDailyHaltClearsDuringDailySpendOutage proves that
// when a session is halted by a per-session cap or per-turn streak (NOT the
// daily cap), a transient daily spend query failure does not return 503 and
// block the operator from clearing or raising the session-level halt (#1275).
func TestAttachResetGuardrail_NonDailyHaltClearsDuringDailySpendOutage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Case 1: halted by per-session cap while daily spend DB is unavailable.
	trSess := usage.NewTracker()
	trSess.Append("echo", 12_000_000, 0, usage.Pricing{InputPerMTok: 1}) // $12 >= $10 session cap
	aSess := newEchoAgent(t,
		agent.WithSession("u", "s-nondaily-sess"),
		agent.WithUsageTracker(trSess),
		agent.WithCostCeiling(agent.CostCeiling{MaxSessionUSD: 10, MaxDailyUSD: 50}),
		agent.WithDailySpendSource(func(context.Context) (float64, error) {
			return 0, errors.New("spend db unavailable")
		}),
	)
	// Trip the session cap via Run (session preflight trips on $12 >= $10).
	for range aSess.Run(ctx, "hello") { //nolint:revive // drain
	}
	if tripped, reason := aSess.CostCeilingTripped(); !tripped || strings.Contains(strings.ToLower(reason), "daily") {
		t.Fatalf("setup: session halt = (%v, %q), want non-daily session halt", tripped, reason)
	}
	resp, err := New(aSess).AttachResetGuardrail(attach.GuardrailResetRequest{
		Guardrail:           attach.GuardrailCostCeiling,
		AdditionalBudgetUSD: 5,
		Caller:              "ops@example.com",
	})
	if err != nil {
		t.Fatalf("AttachResetGuardrail session halt during daily DB outage = %v, want nil", err)
	}
	if resp.BudgetAddedUSD != 5 || resp.DailyBudgetAddedUSD != 0 {
		t.Fatalf("budgets = (session=%v, daily=%v), want (5, 0)", resp.BudgetAddedUSD, resp.DailyBudgetAddedUSD)
	}
	if tripped, _ := aSess.CostCeilingTripped(); tripped {
		t.Fatalf("session remained tripped after non-daily reset")
	}
}
