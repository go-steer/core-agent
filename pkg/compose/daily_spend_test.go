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

package compose

import (
	"context"
	"errors"
	"iter"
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

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/attach"
	"github.com/go-steer/core-agent/v3/pkg/attachadapter"
	"github.com/go-steer/core-agent/v3/pkg/auth"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

func TestDailySpendLedger_InMemoryRolling24hExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var mu sync.Mutex
	cur := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	advance := func(d time.Duration) {
		mu.Lock()
		cur = cur.Add(d)
		mu.Unlock()
	}

	ledger := NewDailySpendLedger(nil, "").WithClock(nowFn)
	trA := usage.NewTracker()
	trB := usage.NewTracker()
	ledger.InstallOnTracker(ctx, trA, "alice", "sess-a")
	ledger.InstallOnTracker(ctx, trB, "bob", "sess-b")

	// Session A spends $30 at T0.
	ledger.Record(usage.Turn{CostUSD: 30.0, At: nowFn()})
	advance(12 * time.Hour)
	// Session B spends $15 at T0 + 12h.
	ledger.Record(usage.Turn{CostUSD: 15.0, At: nowFn()})

	got, err := ledger.Total(ctx)
	if err != nil || math.Abs(got-45.0) > 1e-9 {
		t.Fatalf("Total at T0+12h = (%v, %v), want $45.0", got, err)
	}

	// Advance to T0 + 24h + 1s: Session A's $30 expires, Session B's $15 remains.
	advance(12*time.Hour + time.Second)
	got, err = ledger.Total(ctx)
	if err != nil || math.Abs(got-15.0) > 1e-9 {
		t.Fatalf("Total at T0+24h+1s = (%v, %v), want $15.0", got, err)
	}

	// Advance another 12h: Session B's $15 also expires.
	advance(12 * time.Hour)
	got, err = ledger.Total(ctx)
	if err != nil || got != 0 {
		t.Fatalf("Total after 36h+1s = (%v, %v), want 0", got, err)
	}

	// Nil receiver is safe.
	var nilLedger *DailySpendLedger
	if total, err := nilLedger.Total(ctx); err != nil || total != 0 {
		t.Errorf("nil Total = (%v, %v), want (0, nil)", total, err)
	}
}

type billedTestLLM struct {
	name      string
	inTokens  int32
	calls     atomic.Int32
	replyText string
}

func (l *billedTestLLM) Name() string { return l.name }

func (l *billedTestLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.calls.Add(1)
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{
			Content: genai.NewContentFromText(l.replyText, genai.RoleModel),
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount: l.inTokens,
				TotalTokenCount:  l.inTokens,
			},
			TurnComplete: true,
		}, nil)
	}
}

func (*billedTestLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func TestDailySpendLedger_MultiSessionEnforcement(t *testing.T) {
	// Not parallel: tests both durable SQLite SpendStore and in-memory fallback
	// across three sessions created by BuildSessionFactory.
	for _, durable := range []bool{true, false} {
		name := "in_memory"
		if durable {
			name = "durable_sqlite"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)

			var h *eventlog.Handle
			if durable {
				var err error
				h, err = eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "daily-ms.db")))
				if err != nil {
					t.Fatalf("eventlog.Open: %v", err)
				}
				t.Cleanup(func() { _ = h.Close() })
			}

			// $1/MTok input -> 30M tokens = $30, 21M tokens = $21, against $50 daily cap.
			pricing := usage.Pricing{InputPerMTok: 1.0}
			llm := &billedTestLLM{name: "gemini-2.5-pro", inTokens: 30_000_000, replyText: "ok"}
			dailyCap := 50.0
			cfg := config.DefaultConfig()
			cfg.Agent.MaxDailyCostUSD = &dailyCap

			wakeLoops := &WakeLoopGroup{}
			t.Cleanup(func() {
				cancel()
				wakeLoops.WaitFor(5 * time.Second)
			})

			var (
				clockMu sync.Mutex
				nowTime = time.Now().UTC()
			)
			clockFn := func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return nowTime
			}
			var dailyLedger *DailySpendLedger
			if !durable {
				dailyLedger = NewDailySpendLedger(nil, "").WithClock(clockFn)
			}

			deps := SessionFactoryDeps{
				DaemonCtx:      ctx,
				WakeLoops:      wakeLoops,
				Model:          llm,
				Template:       permissions.New(permissions.Options{Mode: permissions.ModeYolo}),
				EventlogHandle: h,
				DailySpend:     dailyLedger,
				PricingRate:    pricing,
				Cfg:            cfg,
			}
			factory := BuildSessionFactory(deps)

			spawn := func(user string) *agent.Agent {
				t.Helper()
				reg, cancelSess, err := factory(ctx, auth.Caller{Identity: user})
				if err != nil {
					t.Fatalf("factory(%s): %v", user, err)
				}
				t.Cleanup(cancelSess)
				ad, ok := reg.(*attachadapter.Adapter)
				if !ok {
					t.Fatalf("registrant type = %T, want *attachadapter.Adapter", reg)
				}
				return ad.Agent()
			}

			runBilledTurn := func(ag *agent.Agent, prompt string) error {
				var turnErr error
				var tap usage.TurnTap
				for ev, err := range ag.Run(ctx, prompt) {
					if err != nil {
						turnErr = err
					}
					tap.Observe(ev)
					if u, ok := tap.Commit(ev); ok {
						ag.Tracker().AppendUsage(llm.Name(), u, pricing)
					}
				}
				return turnErr
			}

			// Session A spends $30 (30M input tokens @ $1/MTok) -> succeeds, under $50 cap.
			sessA := spawn("alice")
			if err := runBilledTurn(sessA, "session A work"); err != nil {
				t.Fatalf("Session A unexpected err: %v", err)
			}
			if tripped, reason := sessA.CostCeilingTripped(); tripped {
				t.Fatalf("Session A tripped early at $30/$50: %q", reason)
			}

			// Session B spends $21 -> cumulative rolling 24h spend is $51 >= $50 -> trips!
			llm.inTokens = 21_000_000
			sessB := spawn("bob")
			_ = runBilledTurn(sessB, "session B work")
			if tripped, reason := sessB.CostCeilingTripped(); !tripped || !strings.Contains(reason, "daily cost ceiling exceeded") {
				t.Fatalf("Session B CostCeilingTripped = (%v, %q), want tripped daily cost ceiling", tripped, reason)
			}

			// Session C attempts a fresh turn -> refused on preflight BEFORE invoking the model!
			callsBeforeC := llm.calls.Load()
			sessC := spawn("carol")
			errC := runBilledTurn(sessC, "session C work")
			if !agent.IsCostCeilingExceeded(errC) {
				t.Fatalf("Session C err = %v, want agent.IsCostCeilingExceeded", errC)
			}
			if llm.calls.Load() != callsBeforeC {
				t.Fatalf("Session C invoked model despite exhausted daily cap (calls %d -> %d)", callsBeforeC, llm.calls.Load())
			}
			// Session C was refused at preflight without latching a permanent halt:
			if tripped, reason := sessC.CostCeilingTripped(); tripped {
				t.Errorf("Session C CostCeilingTripped = (true, %q), want false (unlatched sibling)", reason)
			}

			// Previously active Session A (which settled cleanly at $30 before Session B
			// blew the cap) must also be refused at preflight without latching a halt.
			callsBeforeA2 := llm.calls.Load()
			errA2 := runBilledTurn(sessA, "session A turn 2 while cap blown")
			if !agent.IsCostCeilingExceeded(errA2) {
				t.Fatalf("Session A turn 2 err = %v, want agent.IsCostCeilingExceeded", errA2)
			}
			if llm.calls.Load() != callsBeforeA2 {
				t.Fatalf("Session A turn 2 invoked model despite exhausted daily cap")
			}
			if tripped, reason := sessA.CostCeilingTripped(); tripped {
				t.Errorf("Session A CostCeilingTripped = (true, %q), want false (already-settled sibling)", reason)
			}

			// - durable mode: Session B wrote durable cost_tripped=true; Session A and C did not.
			// - in-memory mode: advancing the rolling 24h clock lets Session A and C resume
			//   with no reset, while Session B stays halted until explicitly reset.
			if durable {
				stB, err := h.Guardrail.Load(ctx, sessB.AppName(), sessB.UserID(), sessB.SessionID())
				if err != nil {
					t.Fatalf("Guardrail.Load(sessB): %v", err)
				}
				if !stB.CostTripped {
					t.Error("Session B durable GuardrailState.CostTripped = false, want true")
				}
				for label, sib := range map[string]*agent.Agent{"A": sessA, "C": sessC} {
					st, err := h.Guardrail.Load(ctx, sib.AppName(), sib.UserID(), sib.SessionID())
					if err != nil {
						t.Fatalf("Guardrail.Load(sess%s): %v", label, err)
					}
					if st.CostTripped {
						t.Errorf("Session %s wrote durable CostTripped = true on preflight refusal; sibling must stay unlatched", label)
					}
				}
			} else {
				clockMu.Lock()
				nowTime = nowTime.Add(DailySpendWindow + time.Second)
				clockMu.Unlock()

				llm.inTokens = 1_000_000 // $1
				if err := runBilledTurn(sessA, "session A after 24h age-out"); err != nil {
					t.Fatalf("Session A after 24h age-out failed: %v (should resume without manual reset)", err)
				}
				if err := runBilledTurn(sessC, "session C after 24h age-out"); err != nil {
					t.Fatalf("Session C after 24h age-out failed: %v (should resume without manual reset)", err)
				}
				if tripped, _ := sessB.CostCeilingTripped(); !tripped {
					t.Error("Session B cleared its halt without a reset after 24h age-out; tripping session should stay halted until reset")
				}
			}
		})
	}
}

func TestAutoContinue_StandsDownWhenDailyCeilingExceeded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ag, err := agent.New(stubLLM{},
		agent.WithSession("alice", "s-ac-daily"),
		agent.WithUsageTracker(usage.NewTracker()),
		agent.WithCostCeiling(agent.CostCeiling{MaxDailyUSD: 50.0}),
		agent.WithDailySpendSource(func(context.Context) (float64, error) {
			return 52.0, nil
		}),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	outcome, skipped := checkLocalAgentStandDown(ctx, ag, "s-ac-daily")
	if !skipped || outcome != acSkippedGuardrailHalt {
		t.Fatalf("checkLocalAgentStandDown = (%v, %v), want (acSkippedGuardrailHalt, true)", outcome, skipped)
	}
	if !outcome.refundable() {
		t.Error("acSkippedGuardrailHalt must remain refundable")
	}
}

func TestAutoResumer_StandsDownWhenDailyCeilingExceeded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "autoresume-daily.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	// Create an interrupted session (trailing user message) that would normally be resumed.
	created, err := h.Service.Create(ctx, &session.CreateRequest{
		AppName: "core-agent", UserID: "alice", SessionID: "s-interrupted",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	userEv := session.NewEvent(ctx, "inv-1")
	userEv.Author = "user"
	userEv.Timestamp = time.Now().UTC().Add(-time.Minute)
	userEv.Content = genai.NewContentFromText("unfinished prompt", genai.RoleUser)
	if err := h.Service.AppendEvent(ctx, created.Session, userEv); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	// Seed $55 of recent spend into SpendStore across another session.
	if err := h.Spend.Append(ctx, "core-agent", "bob", "s-other", eventlog.SpendRecord{
		Author: "gemini-2.5-pro", Tokens: 1000, CostUSD: 55.0, At: time.Now().UTC().Add(-30 * time.Minute),
	}); err != nil {
		t.Fatalf("Spend.Append: %v", err)
	}

	var resumedCalls int
	ar := NewAutoResumer(AutoResumeConfig{
		Handle:          h,
		AppName:         "core-agent",
		UserID:          "alice",
		MaxDailyCostUSD: 50.0,
		Resume: func(context.Context, string, string, *genai.Content) error {
			resumedCalls++
			return nil
		},
	})
	if n := ar.Run(ctx); n != 0 || resumedCalls != 0 {
		t.Fatalf("AutoResumer.Run under exceeded daily cap = %d (calls=%d), want 0", n, resumedCalls)
	}
	// Must not have burned an auto-resume attempt.
	if attempts, _ := ar.attempts(ctx, "alice", "s-interrupted"); attempts != 0 {
		t.Errorf("attempts recorded while stood down on daily cap = %d, want 0", attempts)
	}

	// Transient daily spend query error must also fail closed.
	arErr := NewAutoResumer(AutoResumeConfig{
		Handle:          h,
		AppName:         "core-agent",
		UserID:          "alice",
		MaxDailyCostUSD: 50.0,
		DailySpendSource: func(context.Context) (float64, error) {
			return 0, errors.New("db unavailable")
		},
		Resume: func(context.Context, string, string, *genai.Content) error {
			resumedCalls++
			return nil
		},
	})
	if n := arErr.Run(ctx); n != 0 || resumedCalls != 0 {
		t.Fatalf("AutoResumer.Run on daily spend error = %d (calls=%d), want 0 (fail closed)", n, resumedCalls)
	}

	// Raising MaxDailyCostUSD above $55 lets AutoResumer proceed normally.
	arOK := NewAutoResumer(AutoResumeConfig{
		Handle:          h,
		AppName:         "core-agent",
		UserID:          "alice",
		MaxDailyCostUSD: 100.0,
		Resume: func(context.Context, string, string, *genai.Content) error {
			resumedCalls++
			return nil
		},
	})
	if n := arOK.Run(ctx); n != 1 || resumedCalls != 1 {
		t.Fatalf("AutoResumer.Run under $100 cap = %d (calls=%d), want 1", n, resumedCalls)
	}
}

func TestCeilingPricing_DailyCapRefusesUnpricedModel(t *testing.T) {
	t.Parallel()
	p := CeilingPricing{
		Ceiling:       agent.CostCeiling{MaxDailyUSD: 50.0},
		SessionSource: SessionCostSourceUnset,
	}
	if !p.OperatorSet() {
		t.Fatal("OperatorSet = false with MaxDailyUSD > 0; want true")
	}
	if _, err := p.Check("model", "unpriced-daily-test-model", "gemini", 0); err == nil {
		t.Error("Check allowed unpriced model under MaxDailyUSD > 0; want error")
	}
}

func TestResolveGuardrails_DailyCostPrecedenceAndValidation(t *testing.T) {
	t.Parallel()
	f := func(v float64) *float64 { return &v }

	// Unset stays 0 even when unattended (no surprise cross-session default).
	res, err := ResolveGuardrails(GuardrailInputs{Unattended: true})
	if err != nil {
		t.Fatalf("ResolveGuardrails(unattended): %v", err)
	}
	if res.DailyCostUSD != 0 || res.DailyCostSource != DailyCostSourceUnset {
		t.Errorf("unattended DailyCost = (%v, %q), want (0, %q)", res.DailyCostUSD, res.DailyCostSource, DailyCostSourceUnset)
	}

	// Config applies when flag is unset.
	res, err = ResolveGuardrails(GuardrailInputs{DailyCostConfig: f(50)})
	if err != nil || res.DailyCostUSD != 50 || res.DailyCostSource != DailyCostSourceConfig {
		t.Errorf("config DailyCost = (%v, %q, %v), want (50, config, nil)", res.DailyCostUSD, res.DailyCostSource, err)
	}

	// Explicit --max-daily-cost-usd=0 overrides config.
	res, err = ResolveGuardrails(GuardrailInputs{DailyCostFlag: 0, DailyCostFlagSet: true, DailyCostConfig: f(50)})
	if err != nil || res.DailyCostUSD != 0 || res.DailyCostSource != DailyCostSourceFlag {
		t.Errorf("flag=0 override = (%v, %q, %v), want (0, flag, nil)", res.DailyCostUSD, res.DailyCostSource, err)
	}

	// Negative / NaN values are rejected cleanly from both flag and config.
	if _, err := ResolveGuardrails(GuardrailInputs{DailyCostFlag: -5, DailyCostFlagSet: true}); err == nil {
		t.Error("negative --max-daily-cost-usd should be rejected")
	}
	if _, err := ResolveGuardrails(GuardrailInputs{DailyCostFlag: math.NaN(), DailyCostFlagSet: true}); err == nil {
		t.Error("NaN --max-daily-cost-usd should be rejected")
	}
	if _, err := ResolveGuardrails(GuardrailInputs{DailyCostConfig: f(-1)}); err == nil {
		t.Error("negative agent.max_daily_cost_usd should be rejected")
	}
}

func TestWireSessionSpendLedger_PreservesDurableResumeWithInjectedInMemoryDaily(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "dual-writer.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	wakeLoops := &WakeLoopGroup{}
	t.Cleanup(func() {
		cancel()
		wakeLoops.WaitFor(5 * time.Second)
	})

	inMemDaily := NewDailySpendLedger(nil, "")
	deps := SessionFactoryDeps{
		DaemonCtx:      ctx,
		WakeLoops:      wakeLoops,
		Model:          stubLLM{},
		Template:       permissions.New(permissions.Options{Mode: permissions.ModeYolo}),
		EventlogHandle: h,
		DailySpend:     inMemDaily,
		Cfg:            config.DefaultConfig(),
	}
	ad, cancelSess, err := ReproduceAgent(deps, auth.Caller{Identity: "alice"}, "sid-dual", "created")
	if err != nil {
		t.Fatalf("ReproduceAgent: %v", err)
	}
	t.Cleanup(cancelSess)

	ad.Agent().Tracker().Append("gemini-2.5-pro", 1_000_000, 0, usage.Pricing{InputPerMTok: 7.50})

	// Both durable SpendStore (#1433 resume) AND injected in-memory DailySpend must record it.
	hist, err := h.Spend.History(ctx, spendLedgerApp, "alice", "sid-dual")
	if err != nil || len(hist) != 1 || math.Abs(hist[0].CostUSD-7.50) > 1e-9 {
		t.Fatalf("durable SpendStore History = (%+v, %v), want 1 row @ $7.50", hist, err)
	}
	dailyTotal, err := inMemDaily.Total(ctx)
	if err != nil || math.Abs(dailyTotal-7.50) > 1e-9 {
		t.Fatalf("inMemDaily.Total = (%v, %v), want $7.50", dailyTotal, err)
	}
}

func TestDailySpendLedger_BuffersAndRetriesFailedAppend(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "retry-spend.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	ledger := NewDailySpendLedger(h.Spend, spendLedgerApp)
	tr := usage.NewTracker()
	ledger.InstallOnTracker(ctx, tr, "alice", "sid-retry")

	// Simulate transient SQLite write failure while reads still succeed.
	if err := h.DB.Exec(`CREATE TRIGGER block_spend_insert BEFORE INSERT ON agent_budget_spend BEGIN SELECT RAISE(ABORT, 'simulated write failure'); END`).Error; err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	tr.Append("gemini-2.5-pro", 1_000_000, 0, usage.Pricing{InputPerMTok: 30.0})

	// Even though DB has 0 rows, Total() must include the buffered $30 spend (no undercounting!).
	totalDuringOutage, err := ledger.Total(ctx)
	if err != nil || math.Abs(totalDuringOutage-30.0) > 1e-9 {
		t.Fatalf("Total during write outage = (%v, %v), want $30.0", totalDuringOutage, err)
	}

	// Lift the transient write failure; Total() must flush pending rows into DB without double-counting.
	if err := h.DB.Exec(`DROP TRIGGER block_spend_insert`).Error; err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	totalAfterRecovery, err := ledger.Total(ctx)
	if err != nil || math.Abs(totalAfterRecovery-30.0) > 1e-9 {
		t.Fatalf("Total after recovery = (%v, %v), want $30.0 (no double-count)", totalAfterRecovery, err)
	}
	st, err := h.Spend.FoldSince(ctx, spendLedgerApp, time.Now().UTC().Add(-DailySpendWindow))
	if err != nil || math.Abs(st.Session.CostUSD-30.0) > 1e-9 || st.Session.Calls != 1 {
		t.Fatalf("SpendStore after flush = (%+v, %v), want $30.0 / 1 call", st.Session, err)
	}
}

func TestRestoreResumedTracker_OldPreLedgerSessionDoesNotTripDailyCap(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "preledger-old.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	// Create a pre-ledger session with a $40 event from 48 hours ago (no rows in agent_budget_spend).
	created, err := h.Service.Create(ctx, &session.CreateRequest{
		AppName: spendLedgerApp, UserID: "alice", SessionID: "sid-old-preledger",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	oldAt := time.Now().UTC().Add(-48 * time.Hour)
	ev := session.NewEvent(ctx, "inv-old")
	ev.ID = "ev-old-40"
	ev.Author = "agent"
	ev.Timestamp = oldAt
	ev.Content = genai.NewContentFromText("old reply", genai.RoleModel)
	ev.UsageMetadata = &genai.GenerateContentResponseUsageMetadata{
		PromptTokenCount: 40_000_000,
		TotalTokenCount:  40_000_000,
	}
	if err := h.Service.AppendEvent(ctx, created.Session, ev); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	// Resuming rebuilds from events and seeds SpendStore with the historical 48h-old timestamp.
	tr := usage.NewTracker()
	path, n := restoreResumedTracker(SessionFactoryDeps{
		DaemonCtx:      ctx,
		EventlogHandle: h,
		Cfg:            config.DefaultConfig(),
	}, "alice", "sid-old-preledger", tr, "gemini-2.5-pro", usage.Pricing{InputPerMTok: 1.0})
	if path != spendRestoredFromEvents || n != 1 {
		t.Fatalf("restoreResumedTracker = (%q, %d), want (events, 1)", path, n)
	}
	if math.Abs(tr.Totals().CostUSD-40.0) > 1e-9 {
		t.Fatalf("restored session total = %v, want $40.0", tr.Totals().CostUSD)
	}

	// Historical 48h-old spend must NOT count against today's rolling 24h daily cap!
	ledger := NewDailySpendLedger(h.Spend, spendLedgerApp)
	dailyTotal, err := ledger.Total(ctx)
	if err != nil {
		t.Fatalf("ledger.Total: %v", err)
	}
	if dailyTotal != 0 {
		t.Fatalf("DailySpendLedger.Total after resuming 48h-old pre-ledger session = %v, want $0.00", dailyTotal)
	}
}

func TestDailySpendLedger_PreservesExpiredPendingRowsUntilFlush(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "expired-pending.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	var clockMu sync.Mutex
	nowTime := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	clockFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return nowTime
	}

	ledger := NewDailySpendLedger(h.Spend, spendLedgerApp).WithClock(clockFn)
	tr := usage.NewTracker()
	ledger.InstallOnTracker(ctx, tr, "alice", "sid-outage")

	// Simulate a >24h DB write outage where reads still succeed.
	if err := h.DB.Exec(`CREATE TRIGGER block_outage BEFORE INSERT ON agent_budget_spend BEGIN SELECT RAISE(ABORT, 'outage'); END`).Error; err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	tr.AppendUsage("gemini-2.5-pro", usage.TurnUsage{InputTokens: 1_000_000, At: nowTime}, usage.Pricing{InputPerMTok: 20.0})

	// Advance clock by 25 hours and read Total() while writes are still failing:
	// the expired row must NOT count toward the rolling 24h total, AND must stay
	// in l.pending so it flushes once writes recover.
	clockMu.Lock()
	nowTime = nowTime.Add(25 * time.Hour)
	clockMu.Unlock()

	got, err := ledger.Total(ctx)
	if err != nil || got != 0 {
		t.Fatalf("Total after 25h outage = (%v, %v), want (0, nil)", got, err)
	}

	// Lift the write outage and call Total(): durable spend history must recover the $20 row.
	if err := h.DB.Exec(`DROP TRIGGER block_outage`).Error; err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	got, err = ledger.Total(ctx)
	if err != nil || got != 0 {
		t.Fatalf("Total after recovery (still >24h old) = (%v, %v), want (0, nil)", got, err)
	}
	hist, err := h.Spend.History(ctx, spendLedgerApp, "alice", "sid-outage")
	if err != nil || len(hist) != 1 || math.Abs(hist[0].CostUSD-20.0) > 1e-9 {
		t.Fatalf("expired pending row lost after outage recovery: hist=%+v err=%v", hist, err)
	}
}

func TestDailySpendLedger_ConcurrentTotalAndFlushConsistent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "concurrent-flush.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	ledger := NewDailySpendLedger(h.Spend, spendLedgerApp)
	tr := usage.NewTracker()
	ledger.InstallOnTracker(ctx, tr, "alice", "sid-conc")

	if err := h.DB.Exec(`CREATE TRIGGER block_conc BEFORE INSERT ON agent_budget_spend BEGIN SELECT RAISE(ABORT, 'outage'); END`).Error; err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	tr.Append("gemini-2.5-pro", 1_000_000, 0, usage.Pricing{InputPerMTok: 12.0})
	if err := h.DB.Exec(`DROP TRIGGER block_conc`).Error; err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			ledger.flushPending(ctx)
		}()
		go func() {
			defer wg.Done()
			v, terr := ledger.Total(ctx)
			if terr != nil {
				errCh <- terr
				return
			}
			if math.Abs(v-12.0) > 1e-6 {
				errCh <- errors.New("concurrent Total observed double-count or undercount")
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for rerr := range errCh {
		t.Fatal(rerr)
	}
}

func TestAutoContinueBootScan_StandsDownUpfrontWhenDailyCeilingExceeded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := openAC(t)
	seedACSession(t, h, "sid-hung-daily", acUserEvent("hello?", time.Now().Add(-5*time.Minute)))

	// Seed $55 of recent spend across another session against a $50 daily cap.
	if err := h.Spend.Append(ctx, spendLedgerApp, "bob", "sid-big", eventlog.SpendRecord{
		Author: "gemini-2.5-pro", Tokens: 1000, CostUSD: 55.0, At: time.Now().UTC().Add(-10 * time.Minute),
	}); err != nil {
		t.Fatalf("Spend.Append: %v", err)
	}

	deps := scanDeps(t, h)
	dailyCap := 50.0
	deps.Cfg = config.DefaultConfig()
	deps.Cfg.Agent.MaxDailyCostUSD = &dailyCap
	deps.DailySpend = NewDailySpendLedger(h.Spend, spendLedgerApp)
	putACLRow(t, deps.ACLStore, "sid-hung-daily")

	// Under exceeded daily cap: BootScan must stand down upfront without
	// recording any boot attempts or waking sid-hung-daily.
	AutoContinueBootScan(deps, 10)
	boots, err := h.RecentBoots(ctx, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("RecentBoots: %v", err)
	}
	if len(boots) != 0 {
		t.Fatalf("boot log under exceeded daily cap = %+v, want empty (upfront stand-down)", boots)
	}

	// Raising MaxDailyCostUSD above $55 lets BootScan proceed normally.
	higherCap := 100.0
	deps.Cfg.Agent.MaxDailyCostUSD = &higherCap
	AutoContinueBootScan(deps, 10)
	boots, err = h.RecentBoots(ctx, time.Now().Add(-time.Minute))
	if err != nil || len(boots) != 1 || len(boots[0].Attempted) != 1 || boots[0].Attempted[0] != "sid-hung-daily" {
		t.Fatalf("boot log after raising daily cap = (%+v, %v), want [sid-hung-daily]", boots, err)
	}
}

func TestDefaultDailySpendLedger_SharedAcrossFactoryResumerAndReproduceAgent(t *testing.T) {
	// Not parallel: exercises process-wide defaultDailySpendLedger registry.
	resetDefaultDailySpendLedgers()
	t.Cleanup(resetDefaultDailySpendLedgers)

	for _, durable := range []bool{false, true} {
		name := "in_memory"
		if durable {
			name = "durable_sqlite"
		}
		t.Run(name, func(t *testing.T) {
			resetDefaultDailySpendLedgers()
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)

			var h *eventlog.Handle
			if durable {
				var err error
				h, err = eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "default-shared.db")))
				if err != nil {
					t.Fatalf("eventlog.Open: %v", err)
				}
				t.Cleanup(func() { _ = h.Close() })
			}
			aclDB, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "acl.db")))
			if err != nil {
				t.Fatalf("open acl db: %v", err)
			}
			t.Cleanup(func() { _ = aclDB.Close() })
			aclStore, err := attach.NewSessionACLStore(ctx, aclDB.DB)
			if err != nil {
				t.Fatalf("NewSessionACLStore: %v", err)
			}

			wakeLoops := &WakeLoopGroup{}
			t.Cleanup(func() {
				cancel()
				wakeLoops.WaitFor(5 * time.Second)
			})

			pricing := usage.Pricing{InputPerMTok: 1.0}
			llm := &billedTestLLM{name: "gemini-2.5-pro", inTokens: 30_000_000, replyText: "ok"}
			dailyCap := 50.0
			if !durable {
				// Account for any prior in-process shared spend (safe under -count=N).
				dailyCap += agent.SharedDailySpendUSD(spendLedgerApp)
			}
			cfg := config.DefaultConfig()
			cfg.Agent.MaxDailyCostUSD = &dailyCap

			// DailySpend intentionally left nil: BuildSessionFactory, BuildSessionResumer,
			// and direct ReproduceAgent must all share ONE default *DailySpendLedger.
			deps := SessionFactoryDeps{
				DaemonCtx:      ctx,
				WakeLoops:      wakeLoops,
				Model:          llm,
				Template:       permissions.New(permissions.Options{Mode: permissions.ModeYolo}),
				EventlogHandle: h,
				ACLStore:       aclStore,
				PricingRate:    pricing,
				Cfg:            cfg,
			}
			factory := BuildSessionFactory(deps)
			resumer := BuildSessionResumer(deps)

			if err := aclStore.Put(ctx, attach.SessionACLRow{
				AppName: spendLedgerApp, UserID: "bob", SessionID: "sid-resumed-default", Owner: "bob",
			}); err != nil {
				t.Fatalf("aclStore.Put: %v", err)
			}

			runBilled := func(ag *agent.Agent, prompt string) error {
				var turnErr error
				var tap usage.TurnTap
				for ev, err := range ag.Run(ctx, prompt) {
					if err != nil {
						turnErr = err
					}
					tap.Observe(ev)
					if u, ok := tap.Commit(ev); ok {
						ag.Tracker().AppendUsage(llm.Name(), u, pricing)
					}
				}
				return turnErr
			}

			// 1. Factory session spends $30.
			regA, cancelA, err := factory(ctx, auth.Caller{Identity: "alice"})
			if err != nil {
				t.Fatalf("factory: %v", err)
			}
			t.Cleanup(cancelA)
			if err := runBilled(regA.(*attachadapter.Adapter).Agent(), "factory work"); err != nil {
				t.Fatalf("factory turn: %v", err)
			}

			// 2. Resumed session sees $30 and spends $21 -> cumulative $51 >= $50.
			llm.inTokens = 21_000_000
			regB, _, cancelB, err := resumer.Resume(ctx, spendLedgerApp, "sid-resumed-default")
			if err != nil {
				t.Fatalf("resumer.Resume: %v", err)
			}
			t.Cleanup(cancelB)
			_ = runBilled(regB.(*attachadapter.Adapter).Agent(), "resumed work")
			if tripped, _ := regB.(*attachadapter.Adapter).Agent().CostCeilingTripped(); !tripped {
				t.Fatal("resumed session did not observe factory session spend and trip shared $50 daily cap")
			}

			// 3. Direct ReproduceAgent (scheduler path) sees $51 >= $50 and refuses at preflight.
			callsBefore := llm.calls.Load()
			adC, cancelC, err := ReproduceAgent(deps, auth.Caller{Identity: "carol"}, "sid-direct-default", "created")
			if err != nil {
				t.Fatalf("ReproduceAgent: %v", err)
			}
			t.Cleanup(cancelC)
			if err := runBilled(adC.Agent(), "direct work"); !agent.IsCostCeilingExceeded(err) {
				t.Fatalf("direct ReproduceAgent err = %v, want IsCostCeilingExceeded", err)
			}
			if llm.calls.Load() != callsBefore {
				t.Fatal("direct ReproduceAgent invoked model despite shared daily cap being exceeded")
			}

			// 4. In-memory mode: agent.RunOneShot (with no EventLog) also shares
			//    the exact same process-wide in-memory ledger and refuses at preflight.
			if !durable {
				callsBeforeOneShot := llm.calls.Load()
				zero := 0.0
				_, oneShotErr := agent.RunOneShot(ctx, agent.OneShotConfig{
					Model: llm,
					Config: &config.Config{
						Agent: config.AgentConfig{
							MaxSessionCostUSD: &zero,
							MaxDailyCostUSD:   &dailyCap,
						},
					},
				}, "oneshot after compose spend")
				if !agent.IsCostCeilingExceeded(oneShotErr) {
					t.Fatalf("RunOneShot after compose default spend err = %v, want IsCostCeilingExceeded", oneShotErr)
				}
				if llm.calls.Load() != callsBeforeOneShot {
					t.Fatal("RunOneShot invoked model despite exceeded shared in-memory daily cap")
				}
			}
		})
	}
}

func TestAutoContinueBootScanAndAutoResumer_HonorPersistedDailyBudgetExtension(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. AutoContinueBootScan: rolling spend is $55 against $50 base cap.
	//    sid-no-ext has no extension ($50 cap -> stands down), while sid-extended
	//    has persisted DailyBudgetExtensionUSD=$20 ($70 cap -> resumes!).
	h := openAC(t)
	seedACSession(t, h, "sid-no-ext", acUserEvent("unfinished A", time.Now().Add(-5*time.Minute)))
	seedACSession(t, h, "sid-extended", acUserEvent("unfinished B", time.Now().Add(-4*time.Minute)))
	if err := h.Guardrail.AddDailyBudgetExtension(ctx, spendLedgerApp, acUser, "sid-extended", 20.0); err != nil {
		t.Fatalf("AddDailyBudgetExtension: %v", err)
	}
	if err := h.Spend.Append(ctx, spendLedgerApp, "other", "sid-big", eventlog.SpendRecord{
		Author: "gemini-2.5-pro", Tokens: 1000, CostUSD: 55.0, At: time.Now().UTC().Add(-10 * time.Minute),
	}); err != nil {
		t.Fatalf("Spend.Append: %v", err)
	}

	deps := scanDeps(t, h)
	baseCap := 50.0
	deps.Cfg = config.DefaultConfig()
	deps.Cfg.Agent.MaxDailyCostUSD = &baseCap
	deps.DailySpend = NewDailySpendLedger(h.Spend, spendLedgerApp)
	deps.Registry = attach.NewSessionRegistryWithStore(deps.ACLStore).WithResumer(BuildSessionResumer(deps))
	putACLRow(t, deps.ACLStore, "sid-no-ext")
	putACLRow(t, deps.ACLStore, "sid-extended")

	AutoContinueBootScan(deps, 10)
	boots, err := h.RecentBoots(ctx, time.Now().Add(-time.Minute))
	if err != nil || len(boots) != 1 {
		t.Fatalf("RecentBoots = (%+v, %v), want 1 boot record", boots, err)
	}
	if len(boots[0].Attempted) != 1 || boots[0].Attempted[0] != "sid-extended" {
		t.Fatalf("Attempted = %v, want [sid-extended] only (sid-no-ext must stand down)", boots[0].Attempted)
	}

	// 2. AutoResumer: same scenario — resumes sid-extended ($70 cap) and skips sid-no-ext ($50 cap).
	hAR := openAC(t)
	seedACSession(t, hAR, "sid-ar-no-ext", acUserEvent("unfinished A", time.Now().Add(-5*time.Minute)))
	seedACSession(t, hAR, "sid-ar-extended", acUserEvent("unfinished B", time.Now().Add(-4*time.Minute)))
	if err := hAR.Guardrail.AddDailyBudgetExtension(ctx, spendLedgerApp, acUser, "sid-ar-extended", 20.0); err != nil {
		t.Fatalf("AddDailyBudgetExtension (AR): %v", err)
	}
	if err := hAR.Spend.Append(ctx, spendLedgerApp, "other", "sid-big", eventlog.SpendRecord{
		Author: "gemini-2.5-pro", Tokens: 1000, CostUSD: 55.0, At: time.Now().UTC().Add(-10 * time.Minute),
	}); err != nil {
		t.Fatalf("Spend.Append (AR): %v", err)
	}
	var resumedIDs []string
	ar := NewAutoResumer(AutoResumeConfig{
		Handle:          hAR,
		AppName:         spendLedgerApp,
		UserID:          acUser,
		MaxDailyCostUSD: 50.0,
		Resume: func(_ context.Context, _ string, sid string, _ *genai.Content) error {
			resumedIDs = append(resumedIDs, sid)
			return nil
		},
	})
	if n := ar.Run(ctx); n != 1 || len(resumedIDs) != 1 || resumedIDs[0] != "sid-ar-extended" {
		t.Fatalf("AutoResumer.Run = (%d, %v), want (1, [sid-ar-extended])", n, resumedIDs)
	}
	if attempts, _ := ar.attempts(ctx, acUser, "sid-ar-no-ext"); attempts != 0 {
		t.Errorf("sid-ar-no-ext attempts = %d, want 0", attempts)
	}

	// 3. AutoContinueStartupSession: restarted single-session agent restores
	//    its persisted +$20 daily extension before checking the daily cap.
	hStart := openAC(t)
	seedACSession(t, hStart, "sid-startup-ext", acUserEvent("unfinished startup", time.Now().Add(-2*time.Minute)))
	if err := hStart.Guardrail.AddDailyBudgetExtension(ctx, spendLedgerApp, acUser, "sid-startup-ext", 20.0); err != nil {
		t.Fatalf("AddDailyBudgetExtension (startup): %v", err)
	}
	if err := hStart.Spend.Append(ctx, spendLedgerApp, "other", "sid-big", eventlog.SpendRecord{
		Author: "gemini-2.5-pro", Tokens: 1000, CostUSD: 55.0, At: time.Now().UTC().Add(-10 * time.Minute),
	}); err != nil {
		t.Fatalf("Spend.Append (startup): %v", err)
	}
	startLedger := NewDailySpendLedger(hStart.Spend, spendLedgerApp)
	agStart, err := agent.New(stubLLM{},
		agent.WithEventLog(hStart),
		agent.WithSession(acUser, "sid-startup-ext"),
		agent.WithUsageTracker(usage.NewTracker()),
		agent.WithCostCeiling(agent.CostCeiling{MaxDailyUSD: 50.0}),
		agent.WithDailySpendSource(startLedger.Total),
	)
	if err != nil {
		t.Fatalf("agent.New startup: %v", err)
	}
	AutoContinueStartupSession(ctx, hStart, agStart, time.Hour)
	startBoots, err := hStart.RecentBoots(ctx, time.Now().Add(-time.Minute))
	if err != nil || len(startBoots) != 1 || len(startBoots[0].Attempted) != 1 || startBoots[0].Attempted[0] != "sid-startup-ext" {
		t.Fatalf("startup RecentBoots = (%+v, %v), want [sid-startup-ext]", startBoots, err)
	}
}

func TestDailySpendLedger_RetryWithEmptyEventIDIsIdempotent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "idempotent-retry.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	ledger := NewDailySpendLedger(h.Spend, spendLedgerApp)
	tr := usage.NewTracker()
	ledger.InstallOnTracker(ctx, tr, "alice", "sid-idem")

	// Append a turn with an empty EventID: turnWriter synthesizes a deterministic
	// EventID before calling store.Append.
	tr.Append("gemini-2.5-pro", 1_000_000, 0, usage.Pricing{InputPerMTok: 14.0})
	hist, err := h.Spend.History(ctx, spendLedgerApp, "alice", "sid-idem")
	if err != nil || len(hist) != 1 || hist[0].EventID == "" {
		t.Fatalf("History after initial append = (%+v, %v), want 1 row with synthesized EventID", hist, err)
	}

	// Simulate an ambiguous timeout where the row ALREADY committed before being
	// buffered for retry: buffering the same SpendRecord and flushing must NOT double-count.
	ledger.bufferPending("alice", "sid-idem", hist[0])
	got, err := ledger.Total(ctx)
	if err != nil || math.Abs(got-14.0) > 1e-9 {
		t.Fatalf("Total after idempotent retry = (%v, %v), want 14.0 (no double-count)", got, err)
	}
	histAfter, err := h.Spend.History(ctx, spendLedgerApp, "alice", "sid-idem")
	if err != nil || len(histAfter) != 1 {
		t.Fatalf("History after idempotent retry = (%d rows, %v), want 1 row", len(histAfter), err)
	}
	// Restoring event-less turns via turnFromSpendRecord / RestoreResumedTracker
	// must strip the internal synthetic retry prefix so Turn.EventID stays "".
	if restoredTurn := turnFromSpendRecord(histAfter[0]); restoredTurn.EventID != "" {
		t.Fatalf("restored event-less Turn.EventID = %q, want empty string", restoredTurn.EventID)
	}
	restoredTr := usage.NewTracker()
	if n := RestoreResumedTracker(ctx, h, config.DefaultConfig(), "alice", "sid-idem", restoredTr, "gemini-2.5-pro", usage.Pricing{InputPerMTok: 1.0}); n != 1 {
		t.Fatalf("RestoreResumedTracker = %d, want 1", n)
	}
	if gotID := restoredTr.All()[0].EventID; gotID != "" {
		t.Fatalf("RestoreResumedTracker event-less Turn.EventID = %q, want empty string", gotID)
	}
}

func TestDailySpendLedger_FlushContinuesPastPoisonedRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "poison-daily.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	// Trigger blocks ONLY sid-poison while allowing sid-good.
	if err := h.DB.Exec(`CREATE TRIGGER block_poison_daily BEFORE INSERT ON agent_budget_spend WHEN NEW.session_id = 'sid-poison' BEGIN SELECT RAISE(ABORT, 'poison row'); END`).Error; err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	ledger := NewDailySpendLedger(h.Spend, spendLedgerApp)
	now := time.Now().UTC()
	ledger.bufferPending("alice", "sid-poison", eventlog.SpendRecord{
		Author: "gemini-2.5-pro", Tokens: 100, CostUSD: 11.0, At: now,
	})
	ledger.bufferPending("bob", "sid-good", eventlog.SpendRecord{
		Author: "gemini-2.5-pro", Tokens: 100, CostUSD: 8.0, At: now,
	})

	total, err := ledger.Total(ctx)
	if err != nil || math.Abs(total-19.0) > 1e-9 {
		t.Fatalf("Total with poisoned head = (%v, %v), want 19.0", total, err)
	}
	histGood, err := h.Spend.History(ctx, spendLedgerApp, "bob", "sid-good")
	if err != nil || len(histGood) != 1 || math.Abs(histGood[0].CostUSD-8.0) > 1e-9 {
		t.Fatalf("sid-good durable history = (%+v, %v), want 1 flushed row @ $8.0", histGood, err)
	}
	// Once trigger is dropped, sid-poison flushes cleanly too.
	if err := h.DB.Exec(`DROP TRIGGER block_poison_daily`).Error; err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	totalAfter, err := ledger.Total(ctx)
	if err != nil || math.Abs(totalAfter-19.0) > 1e-9 {
		t.Fatalf("Total after recovery = (%v, %v), want 19.0", totalAfter, err)
	}
	histPoison, err := h.Spend.History(ctx, spendLedgerApp, "alice", "sid-poison")
	if err != nil || len(histPoison) != 1 || math.Abs(histPoison[0].CostUSD-11.0) > 1e-9 {
		t.Fatalf("sid-poison durable history after recovery = (%+v, %v), want 1 row @ $11.0", histPoison, err)
	}
}

func TestAutoResumer_FailsClosedWithoutSpendSourceWhenDailyCapArmed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := openAC(t)
	seedACSession(t, h, "sid-no-store", acUserEvent("unfinished", time.Now().Add(-time.Minute)))
	noSpendHandle := &eventlog.Handle{Service: h.Service, Guardrail: h.Guardrail}

	resumed := 0
	ar := NewAutoResumer(AutoResumeConfig{
		Handle:          noSpendHandle,
		AppName:         spendLedgerApp,
		UserID:          acUser,
		MaxDailyCostUSD: 50.0,
		Resume: func(context.Context, string, string, *genai.Content) error {
			resumed++
			return nil
		},
	})
	if n := ar.Run(ctx); n != 0 || resumed != 0 {
		t.Fatalf("AutoResumer.Run with MaxDailyCostUSD>0 and no spend store/source = (%d, %d), want (0, 0) fail-closed", n, resumed)
	}
}

func TestDailySpendLedger_TurnWriterPersistsCurrentChargeBeforeBacklogFlush(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "write-first.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	// Trigger blocks ONLY sid-poison while allowing sid-live and sid-pending-ok.
	if err := h.DB.Exec(`CREATE TRIGGER block_poison_first BEFORE INSERT ON agent_budget_spend WHEN NEW.session_id = 'sid-poison' BEGIN SELECT RAISE(ABORT, 'poison row'); END`).Error; err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	ledger := NewDailySpendLedger(h.Spend, spendLedgerApp)
	now := time.Now().UTC()
	ledger.bufferPending("alice", "sid-poison", eventlog.SpendRecord{
		Author: "gemini-2.5-pro", Tokens: 100, CostUSD: 5.0, At: now,
	})
	ledger.bufferPending("bob", "sid-pending-ok", eventlog.SpendRecord{
		Author: "gemini-2.5-pro", Tokens: 100, CostUSD: 4.0, At: now,
	})

	tr := usage.NewTracker()
	ledger.InstallOnTracker(ctx, tr, "carol", "sid-live")
	tr.Append("gemini-2.5-pro", 1_000_000, 0, usage.Pricing{InputPerMTok: 7.0})

	// Current charge ($7) MUST have been written first (lowest seq), followed by
	// the healthy pending backlog item ($4).
	histLive, err := h.Spend.History(ctx, spendLedgerApp, "carol", "sid-live")
	if err != nil || len(histLive) != 1 || math.Abs(histLive[0].CostUSD-7.0) > 1e-9 {
		t.Fatalf("sid-live history = (%+v, %v), want 1 row @ $7.0", histLive, err)
	}
	histPending, err := h.Spend.History(ctx, spendLedgerApp, "bob", "sid-pending-ok")
	if err != nil || len(histPending) != 1 || math.Abs(histPending[0].CostUSD-4.0) > 1e-9 {
		t.Fatalf("sid-pending-ok history = (%+v, %v), want 1 flushed row @ $4.0", histPending, err)
	}
	// Verify write order by DB seq: sid-live wrote before sid-pending-ok.
	var orderedSIDs []string
	if err := h.DB.Raw(`SELECT session_id FROM agent_budget_spend ORDER BY seq ASC`).Scan(&orderedSIDs).Error; err != nil {
		t.Fatalf("query ordered seqs: %v", err)
	}
	if len(orderedSIDs) != 2 || orderedSIDs[0] != "sid-live" || orderedSIDs[1] != "sid-pending-ok" {
		t.Fatalf("DB insert order = %v, want [sid-live sid-pending-ok]", orderedSIDs)
	}
}
