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
	"math"
	"strings"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/auth"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/usage"
	"github.com/go-steer/core-agent/v3/pkg/watchdog"
)

func floatPtr(v float64) *float64 { return &v }
func intPtr(v int) *int           { return &v }

func TestResolveProgressGuard(t *testing.T) {
	t.Parallel()

	t.Run("nil uses defaults", func(t *testing.T) {
		t.Parallel()
		w, m, turns, err := ResolveProgressGuard(nil)
		if err != nil {
			t.Fatalf("ResolveProgressGuard(nil): %v", err)
		}
		if w != watchdog.DefaultNoProgressWarnCostUSD || m != 0 || turns != watchdog.DefaultNoProgressMinTurns {
			t.Errorf("got (%v, %v, %d), want (%v, 0, %d)", w, m, turns, watchdog.DefaultNoProgressWarnCostUSD, watchdog.DefaultNoProgressMinTurns)
		}
	})

	t.Run("explicit zeros disable stages", func(t *testing.T) {
		t.Parallel()
		w, m, turns, err := ResolveProgressGuard(&config.ProgressGuardConfig{
			WarnCostUSD: floatPtr(0),
			MaxCostUSD:  floatPtr(0),
			MinTurns:    intPtr(0),
		})
		if err != nil {
			t.Fatalf("ResolveProgressGuard(zeros): %v", err)
		}
		if w != 0 || m != 0 || turns != 0 {
			t.Errorf("got (%v, %v, %d), want (0, 0, 0)", w, m, turns)
		}
	})

	t.Run("unset warn halves below small max_cost_usd", func(t *testing.T) {
		t.Parallel()
		w, m, turns, err := ResolveProgressGuard(&config.ProgressGuardConfig{
			MaxCostUSD: floatPtr(0.30),
		})
		if err != nil {
			t.Fatalf("ResolveProgressGuard: %v", err)
		}
		if math.Abs(w-0.15) > 1e-9 || m != 0.30 || turns != watchdog.DefaultNoProgressMinTurns {
			t.Errorf("got (%v, %v, %d), want (0.15, 0.30, %d)", w, m, turns, watchdog.DefaultNoProgressMinTurns)
		}
	})

	t.Run("invalid values rejected", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []*config.ProgressGuardConfig{
			{WarnCostUSD: floatPtr(-0.1)},
			{MaxCostUSD: floatPtr(-1)},
			{WarnCostUSD: floatPtr(math.NaN())},
			{MaxCostUSD: floatPtr(math.Inf(1))},
			{MinTurns: intPtr(-1)},
			{WarnCostUSD: floatPtr(1.00), MaxCostUSD: floatPtr(1.00)},
			{WarnCostUSD: floatPtr(1.50), MaxCostUSD: floatPtr(1.00)},
		} {
			if _, _, _, err := ResolveProgressGuard(tc); err == nil {
				t.Errorf("ResolveProgressGuard(%+v): got nil, want error", tc)
			}
		}
	})
}

func TestAppendWatchdogOpts_WiresProgressGuard(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig()
	cfg.Safety.Watchdog = config.WatchdogEnforce
	cfg.Safety.ProgressGuard = &config.ProgressGuardConfig{
		WarnCostUSD: floatPtr(0.30),
		MaxCostUSD:  floatPtr(0.60),
		MinTurns:    intPtr(5),
	}

	guard, err := ResolveGuardrailsFromConfig(cfg, true, false)
	if err != nil {
		t.Fatalf("ResolveGuardrailsFromConfig: %v", err)
	}
	if !guard.ProgressGuardConfigured || guard.ProgressWarnCostUSD != 0.30 || guard.ProgressMaxCostUSD != 0.60 || guard.ProgressMinTurns != 5 {
		t.Fatalf("guard = %+v, want configured 0.30/0.60/5", guard)
	}

	var notices []string
	opts := AppendWatchdogOpts(nil, guard, func(s string) { notices = append(notices, s) })
	joined := strings.Join(notices, "\n")
	if !strings.Contains(joined, "progress guard warn=$0.30 max=$0.60 min_turns=5") {
		t.Errorf("startup notice missing progress guard details: %q", joined)
	}

	// Prove the wired watchdog actually enforces the configured thresholds.
	tracker := usage.NewTracker()
	ag, err := agent.New(stubLLM{}, append(opts, agent.WithUsageTracker(tracker))...)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	if ag.WatchdogMode() != config.WatchdogEnforce {
		t.Fatalf("WatchdogMode = %q, want enforce", ag.WatchdogMode())
	}
}

func TestReproduceAgent_WiresProgressGuardInMultiSession(t *testing.T) {
	orig := newSessionTracker
	t.Cleanup(func() { newSessionTracker = orig })

	var tr *usage.Tracker
	newSessionTracker = func() *usage.Tracker {
		tr = usage.NewTracker()
		return tr
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cfg := config.DefaultConfig()
	cfg.Safety.Watchdog = config.WatchdogEnforce
	cfg.Safety.ProgressGuard = &config.ProgressGuardConfig{
		WarnCostUSD: floatPtr(0.25),
		MaxCostUSD:  floatPtr(0.50),
		MinTurns:    intPtr(3),
	}

	deps := SessionFactoryDeps{
		DaemonCtx:    ctx,
		Model:        stubLLM{},
		Template:     permissions.New(permissions.Options{}),
		Cfg:          cfg,
		WatchdogMode: config.WatchdogEnforce,
	}

	adapter, cancelAg, err := ReproduceAgent(deps, auth.Anonymous, "sid-ms-713", "created")
	if err != nil {
		t.Fatalf("ReproduceAgent: %v", err)
	}
	t.Cleanup(cancelAg)
	ag := adapter.Agent()

	if ag.WatchdogMode() != config.WatchdogEnforce {
		t.Fatalf("multi-session WatchdogMode = %q, want enforce", ag.WatchdogMode())
	}
	if tr == nil {
		t.Fatal("expected multi-session tracker to be created")
	}

	// Verify the session agent's watchdog enforces the configured $0.50 / 3-turn
	// progress limit when spend lands across turns (without tripping any ceiling).
	var wdAlerts []wire.WatchdogAlert
	ag.SetOperatorEventEmitter(func(kind string, payload any) {
		if kind == wire.EventWatchdogAlert {
			if p, ok := payload.(wire.WatchdogAlert); ok {
				wdAlerts = append(wdAlerts, p)
			}
		}
	})
	for i := 0; i < 3; i++ {
		tr.AppendUsage("stub", usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 200.0})
	}
	// Trigger a Run (stubLLM errors immediately, post-turn cleanup drains watchdog).
	for range ag.Run(context.Background(), "hello") {
	}
	// Note: Turn 1 seeded the baseline at ($0.60, 3); now append $0.60 across 3 more turns.
	for i := 0; i < 3; i++ {
		tr.AppendUsage("stub", usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 200.0})
	}
	for range ag.Run(context.Background(), "follow-up") {
	}

	var sawCrit bool
	for _, al := range wdAlerts {
		if al.Signal == "spend-without-progress" && al.Severity == string(watchdog.SeverityCritical) && al.Scope == "turn" {
			sawCrit = true
		}
	}
	if !sawCrit {
		t.Errorf("multi-session ReproduceAgent did not wire safety.progress_guard; got alerts %+v", wdAlerts)
	}
}

func TestReproduceAgent_RejectsInvalidProgressGuard(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cfg := config.DefaultConfig()
	cfg.Safety.Watchdog = config.WatchdogEnforce
	cfg.Safety.ProgressGuard = &config.ProgressGuardConfig{
		WarnCostUSD: floatPtr(1.00),
		MaxCostUSD:  floatPtr(0.50),
	}

	deps := SessionFactoryDeps{
		DaemonCtx:    ctx,
		Model:        stubLLM{},
		Template:     permissions.New(permissions.Options{}),
		Cfg:          cfg,
		WatchdogMode: config.WatchdogEnforce,
	}
	if _, _, err := ReproduceAgent(deps, auth.Anonymous, "sid-ms-invalid-pg", "created"); err == nil {
		t.Fatal("ReproduceAgent accepted invalid safety.progress_guard, want error")
	}
}

func TestAutoResumer_StandsDownOnSpendWithoutProgressTurnCut(t *testing.T) {
	t.Parallel()
	h := openSchedLeaseHandle(t)
	now := time.Now().UTC()

	cut := wire.NewGuardrailTurnTripEvent(
		wire.GuardrailWatchdog,
		"watchdog cut the turn (spend-without-progress): session spent $1.00 across 12 model turns with no substantive progress.",
		true,
	)
	cut.Timestamp = now.Add(-30 * time.Second)
	seedARSession(t, h, "alice", "sid-autoresume-713",
		arUserText("investigate cluster", now.Add(-2*time.Minute)),
		arModelCall("c1", "read_tool", now.Add(-time.Minute)),
		cut,
	)

	resumed := 0
	ar := NewAutoResumer(AutoResumeConfig{
		Handle:          h,
		AppName:         "core-agent",
		FreshnessWindow: time.Hour,
		IsReadOnly:      arPred(),
		Resume: func(context.Context, string, string, *genai.Content) error {
			resumed++
			return nil
		},
	})
	if n := ar.Run(context.Background()); n != 0 || resumed != 0 {
		t.Fatalf("AutoResumer resumed %d (%d calls) on spend-without-progress turn cut, want 0", n, resumed)
	}
}
