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

package watchdog_test

import (
	"math"
	"strings"
	"testing"

	"github.com/go-steer/core-agent/v3/pkg/watchdog"
)

func TestSpendWithoutProgressSignal_WarnAndCriticalStages(t *testing.T) {
	t.Parallel()

	s := watchdog.NewSpendWithoutProgressSignal(0.50, 1.00, 8)

	// Below turn floor even though spend exceeds warn — single expensive
	// frontier call is owned by max_turn_cost_usd, not no-progress.
	if a := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 0.60, Turns: 3}); a != nil {
		t.Fatalf("alerted before MinTurns floor: %+v", a)
	}

	// Below spend threshold even past MinTurns.
	if a := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 0.49, Turns: 10}); a != nil {
		t.Fatalf("alerted below WarnCostUSD: %+v", a)
	}

	// Crosses WarnCostUSD at >= MinTurns -> Warn alert once.
	a := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 0.55, Turns: 10})
	if a == nil {
		t.Fatal("expected Warn alert when crossing WarnCostUSD across >= MinTurns")
	}
	if a.Signal != "spend-without-progress" || a.Severity != watchdog.SeverityWarn {
		t.Fatalf("got %+v, want spend-without-progress Warn", a)
	}
	if !strings.Contains(a.Reason, "$0.55") || !strings.Contains(a.Reason, "10 model turns") {
		t.Errorf("Reason should report delta spend and turns: %q", a.Reason)
	}
	for _, forbidden := range []string{"/interrupt", "safety.progress_guard", "--watchdog"} {
		if strings.Contains(a.Guidance, forbidden) {
			t.Errorf("Warn Guidance names operator affordance %q: %q", forbidden, a.Guidance)
		}
	}

	// One Warn per no-progress stretch (no spam on subsequent turns below MaxCostUSD).
	if dup := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 0.75, Turns: 14}); dup != nil {
		t.Fatalf("re-emitted Warn before progress: %+v", dup)
	}

	// Crosses MaxCostUSD -> Critical at ScopeTurn.
	crit := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 1.05, Turns: 18})
	if crit == nil {
		t.Fatal("expected Critical alert when crossing MaxCostUSD")
	}
	if crit.Signal != "spend-without-progress" || crit.Severity != watchdog.SeverityCritical || crit.Scope != watchdog.ScopeTurn {
		t.Fatalf("got %+v, want Critical ScopeTurn", crit)
	}
	// One Critical per stretch.
	if dup := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 1.50, Turns: 25}); dup != nil {
		t.Fatalf("re-emitted Critical before progress: %+v", dup)
	}
}

func TestSpendWithoutProgressSignal_SingleJumpAcrossBothTriggersCritical(t *testing.T) {
	t.Parallel()

	s := watchdog.NewSpendWithoutProgressSignal(0.50, 1.00, 5)
	a := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 1.25, Turns: 10})
	if a == nil || a.Severity != watchdog.SeverityCritical || a.Scope != watchdog.ScopeTurn {
		t.Fatalf("single jump past MaxCostUSD got %+v, want Critical ScopeTurn", a)
	}
	// Must not retroactively emit Warn after Critical already tripped.
	if dup := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 1.30, Turns: 11}); dup != nil {
		t.Fatalf("emitted alert after Critical already latched: %+v", dup)
	}
}

func TestSpendWithoutProgressSignal_ProgressResetsBaselineAndReArms(t *testing.T) {
	t.Parallel()

	s := watchdog.NewSpendWithoutProgressSignal(0.50, 1.00, 4)

	// Spend $0.55 across 6 turns -> Warn fires.
	if a := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 0.55, Turns: 6}); a == nil || a.Severity != watchdog.SeverityWarn {
		t.Fatalf("first Warn got %+v, want Warn", a)
	}

	// Non-progress results must NOT reset baseline:
	// read-only tools, bash, failed writes, no-op checkpoints, and plan-churn updates.
	for _, nonProgress := range []watchdog.ToolResult{
		{Name: "read_file"},
		{Name: "gke_list_pods"},
		{Name: "bash"},
		{Name: "spawn_agent"},
		{Name: "write_file", Error: "denied"},
		{Name: "mark_task_done", NoOp: true},
		{Name: "record_plan", UpdatedArtifact: "/tmp/plan.md"},
		{Name: "custom_report", Progress: true, Error: "failed"},
		{Name: "custom_report", Progress: true, NoOp: true},
	} {
		s.ObserveToolResult(nonProgress)
	}
	// Still at the same stretch -> crossing $1.00 triggers Critical immediately.
	if a := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 1.02, Turns: 10}); a == nil || a.Severity != watchdog.SeverityCritical {
		t.Fatalf("non-progress results must not reset baseline; got %+v, want Critical", a)
	}

	// Substantive progress (e.g. edit_file, or explicit Progress: true) resets baseline to ($1.02, 10) and re-arms.
	s.ObserveToolResult(watchdog.ToolResult{Name: "edit_file"})

	// Spending $0.45 across 5 more turns (total $1.47, 15 turns) stays below $0.50 delta.
	if a := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 1.47, Turns: 15}); a != nil {
		t.Fatalf("unexpected alert within fresh post-progress window: %+v", a)
	}
	// Crossing $0.50 delta ($1.55, 16 turns) re-fires Warn cleanly.
	if a := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 1.55, Turns: 16}); a == nil || a.Severity != watchdog.SeverityWarn {
		t.Fatalf("expected re-armed Warn after fresh no-progress stretch; got %+v", a)
	}

	// Explicit opt-in Progress flag on a custom tool also resets.
	s.ObserveToolResult(watchdog.ToolResult{Name: "publish_incident_report", Progress: true})
	if a := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 1.90, Turns: 22}); a != nil {
		t.Fatalf("explicit Progress tool should reset baseline; got %+v", a)
	}
}

func TestSpendWithoutProgressSignal_BaselineSeedProtectsResumedSession(t *testing.T) {
	t.Parallel()

	s := watchdog.NewSpendWithoutProgressSignal(0.50, 1.00, 4)

	// Resumed session already spent $3.00 across 25 turns before daemon restart.
	if a := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 3.00, Turns: 25, Baseline: true}); a != nil {
		t.Fatalf("Baseline seed must not alert: %+v", a)
	}
	// First post-resume turn spends $0.10 -> delta $0.10 / 1 turn -> silent.
	if a := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 3.10, Turns: 26}); a != nil {
		t.Fatalf("post-resume delta $0.10 alerted: %+v", a)
	}
	// After $0.52 / 5 turns without progress -> alerts on delta ($0.52), quoting total ($3.52).
	a := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 3.52, Turns: 30})
	if a == nil || a.Severity != watchdog.SeverityWarn {
		t.Fatalf("post-resume delta $0.52 got %+v, want Warn", a)
	}
	if !strings.Contains(a.Reason, "$0.52") || !strings.Contains(a.Reason, "$3.52") {
		t.Errorf("Reason should show both delta and total spend: %q", a.Reason)
	}
}

func TestSpendWithoutProgressSignal_SanitizesBadInputsAndDisabled(t *testing.T) {
	t.Parallel()

	s := watchdog.NewSpendWithoutProgressSignal(math.NaN(), -5, -2)
	if s.WarnCostUSD != 0 || s.MaxCostUSD != 0 || s.MinTurns != 0 {
		t.Fatalf("sanitized = (%v, %v, %d), want (0, 0, 0)", s.WarnCostUSD, s.MaxCostUSD, s.MinTurns)
	}
	// Disabled signal stays silent.
	if a := s.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 100, Turns: 100}); a != nil {
		t.Fatalf("disabled signal alerted: %+v", a)
	}

	// NaN / Inf / negative observations are ignored safely.
	active := watchdog.NewSpendWithoutProgressSignal(0.10, 0.20, 1)
	for _, obs := range []watchdog.SpendObservation{
		{SessionCostUSD: math.NaN(), Turns: 10},
		{SessionCostUSD: math.Inf(1), Turns: 10},
		{SessionCostUSD: -1, Turns: 10},
	} {
		if a := active.ObserveSpend(obs); a != nil {
			t.Fatalf("invalid observation %+v alerted: %+v", obs, a)
		}
	}
}

func TestDefaultWatchdog_ConfigureSpendWithoutProgress(t *testing.T) {
	t.Parallel()

	w := watchdog.NewDefaultWatchdog()
	// Default is Warn-only at $0.50 / 8 turns.
	w.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 1.50, Turns: 20})
	alerts := w.Check()
	if len(alerts) != 1 || alerts[0].Signal != "spend-without-progress" || alerts[0].Severity != watchdog.SeverityWarn {
		t.Fatalf("default watchdog spend alerts = %+v, want single Warn", alerts)
	}

	// Configuring MaxCostUSD enables turn-scoped Critical enforcement.
	w.ConfigureSpendWithoutProgress(0.40, 0.80, 6)
	w.ObserveSpend(watchdog.SpendObservation{SessionCostUSD: 0.85, Turns: 8})
	alerts = w.Check()
	if len(alerts) != 1 || alerts[0].Severity != watchdog.SeverityCritical || alerts[0].Scope != watchdog.ScopeTurn {
		t.Fatalf("configured watchdog alerts = %+v, want Critical ScopeTurn", alerts)
	}
}
