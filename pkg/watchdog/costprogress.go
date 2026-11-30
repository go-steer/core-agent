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

// Spend-without-progress / cost-rate alerting and enforcement (#713).
//
// Every existing spend guardrail in core-agent bounds a total: per-turn
// ceiling, per-session ceiling, and per-subagent budgets (#849/#850).
// None models the runaway pattern observed on live unattended GKE
// deployments (019ffc06: 22 turns / $0.73; 019ffc11: 46 turns / $1.29):
// dozens of individually cheap, individually distinct turns burning a
// multiple of a healthy run without producing a file edit, artifact,
// alert, or task checkpoint, while remaining far below the $5–$10
// session ceiling.
//
// SpendWithoutProgressSignal adds an optional SpendObserver /
// SignalSpendObserver extension (keeping the Watchdog and Signal
// interfaces strictly SemVer-compatible and pkg/watchdog free of
// non-stdlib imports). It tracks billed cost and billed model turns
// since the last substantive progress milestone:
//
//   - Stage 1 (WarnCostUSD, default $0.50 across >= 8 turns): emits a
//     Warn alert (operator log, watchdog-alert SSE event, OTel metric,
//     and [watchdog] model feedback under feedback/enforce) well before
//     the session ceiling.
//   - Stage 2 (MaxCostUSD, default 0 / opt-in via safety.progress_guard):
//     emits a Critical alert at ScopeTurn so --watchdog=enforce cuts the
//     runaway turn in flight, records a durable guardrail-turn-trip row,
//     and stands down auto-continue / AutoResumer (#1300) without
//     permanently halting the session for the next operator prompt.

package watchdog

import (
	"fmt"
	"math"
)

// Default tuning for SpendWithoutProgressSignal (#713).
//
// DefaultNoProgressWarnCostUSD ($0.50) and DefaultNoProgressMinTurns (8)
// sit comfortably above healthy GKE triage runs (~$0.15-$0.30, 1-4 turns
// in the recorded corpus) and catch #713's observed runaways ($0.73 / 22
// turns and $1.29 / 46 turns) while they are still cheap — long before
// the $5-$10 session ceiling. Hard turn-cutting (MaxCostUSD) defaults to
// 0 (opt-in) so existing deployments are never unexpectedly halted.
//
// Scope & side-usage contract: SpendWithoutProgressSignal implements
// SignalTurnObserver so each fresh operator/wake turn (Agent.Run) anchors
// a new baseline, matching NoNewStateSignal and PlanChurnSignal. A quiet
// monitoring daemon waking every N minutes to run 2-4 read-only checks
// therefore never accumulates spend across independent wakes into a false
// Warn or 3-cut session halt, while a single runaway wake/turn burning
// dollars across many inner model calls without progress still trips.
// SessionCostUSD includes side usage (delegated subagents, agentic
// subtasks) rolled up into usage.Tracker.Totals(): subagent work that
// returns a progress-marked result ("progress": true) or leads this agent
// to write an artifact/alert/checkpoint resets the baseline; unproductive
// delegated read loops count toward the turn's no-progress budget.
const (
	DefaultNoProgressWarnCostUSD = 0.50
	DefaultNoProgressMinTurns    = 8

	// spendEpsilonUSD absorbs IEEE-754 binary subtraction rounding at
	// exact dollar thresholds with nonzero baselines (for example
	// 0.30 - 0.20 = 0.09999999999999998 against a 0.10 limit) while
	// still rejecting materially below-threshold spend (e.g. $0.0999).
	spendEpsilonUSD = 1e-9
)

// SpendObservation carries cumulative session spend and billed model-turn
// counts from the host's usage tracker into the watchdog (#713).
type SpendObservation struct {
	// SessionCostUSD is the session's cumulative billed cost in USD,
	// including side usage (delegated/background subagents, subtasks).
	SessionCostUSD float64

	// Turns is the cumulative count of billed model turns in the session
	// (usage.Totals.Turns).
	Turns int

	// Baseline, when true, seeds the starting cost/turn anchor (for
	// example historical spend restored on a resumed session or current
	// spend after an operator reset) without evaluating thresholds.
	Baseline bool
}

// SpendObserver is the optional extension of Watchdog for spend telemetry
// (#713). Deliberately separate from Watchdog so third-party Watchdog
// implementations remain SemVer-compatible.
type SpendObserver interface {
	ObserveSpend(SpendObservation)
}

// SignalSpendObserver is the signal-level counterpart inside
// DefaultWatchdog.
type SignalSpendObserver interface {
	ObserveSpend(SpendObservation) *Alert
}

// ObserveSpend fans a spend observation across every wired signal that
// implements SignalSpendObserver. Implements SpendObserver.
func (w *DefaultWatchdog) ObserveSpend(obs SpendObservation) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, s := range w.signals {
		so, ok := s.(SignalSpendObserver)
		if !ok {
			continue
		}
		if alert := so.ObserveSpend(obs); alert != nil {
			w.alerts = append(w.alerts, *alert)
		}
	}
}

// ConfigureSpendWithoutProgress updates (or adds) the
// SpendWithoutProgressSignal inside w to use the given thresholds (#713).
// Safe for concurrent use; carries over any already-seeded cost/turn
// baseline from a previously wired SpendWithoutProgressSignal so late
// reconfiguration does not count historical session spend as no-progress
// spend, while re-arming alert latches against the new thresholds.
func (w *DefaultWatchdog) ConfigureSpendWithoutProgress(warnCostUSD, maxCostUSD float64, minTurns int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	replacement := NewSpendWithoutProgressSignal(warnCostUSD, maxCostUSD, minTurns)
	for i, s := range w.signals {
		if prev, ok := s.(*SpendWithoutProgressSignal); ok {
			replacement.baselineCost = prev.baselineCost
			replacement.baselineTurns = prev.baselineTurns
			replacement.lastCost = prev.lastCost
			replacement.lastTurns = prev.lastTurns
			w.signals[i] = replacement
			return
		}
	}
	w.signals = append(w.signals, replacement)
}

// SpendWithoutProgressSignal tracks billed spend and model turns elapsed
// since the last substantive progress milestone (file/artifact write,
// VCS commit/proposal, operator alert, fresh plan, checkpoint, completion
// report, durable memory write, or an explicit Progress tool result) (#713).
//
// Two stages:
//   - WarnCostUSD (> 0): emits SeverityWarn once per no-progress stretch.
//   - MaxCostUSD (> 0): emits SeverityCritical at ScopeTurn once per
//     no-progress stretch. Checked before WarnCostUSD so a single jump
//     across both bounds triggers Critical immediately.
type SpendWithoutProgressSignal struct {
	WarnCostUSD float64
	MaxCostUSD  float64
	MinTurns    int

	baselineCost  float64
	baselineTurns int
	lastCost      float64
	lastTurns     int
	warned        bool
	tripped       bool
}

// NewSpendWithoutProgressSignal constructs a progress-based cost detector.
// Negative or non-finite USD values are sanitized to 0 (disabled); negative
// minTurns is clamped to 0 (no turn floor).
func NewSpendWithoutProgressSignal(warnCostUSD, maxCostUSD float64, minTurns int) *SpendWithoutProgressSignal {
	if math.IsNaN(warnCostUSD) || math.IsInf(warnCostUSD, 0) || warnCostUSD < 0 {
		warnCostUSD = 0
	}
	if math.IsNaN(maxCostUSD) || math.IsInf(maxCostUSD, 0) || maxCostUSD < 0 {
		maxCostUSD = 0
	}
	if minTurns < 0 {
		minTurns = 0
	}
	return &SpendWithoutProgressSignal{
		WarnCostUSD: warnCostUSD,
		MaxCostUSD:  maxCostUSD,
		MinTurns:    minTurns,
	}
}

// Name implements Signal.
func (s *SpendWithoutProgressSignal) Name() string { return "spend-without-progress" }

// ObserveToolCall implements Signal. Spend and progress arrive via
// ObserveSpend and ObserveToolResult.
func (s *SpendWithoutProgressSignal) ObserveToolCall(ToolCall) *Alert { return nil }

// Reset implements Signal. Clears accumulated baselines and alert latches.
func (s *SpendWithoutProgressSignal) Reset() {
	s.baselineCost = 0
	s.baselineTurns = 0
	s.lastCost = 0
	s.lastTurns = 0
	s.warned = false
	s.tripped = false
}

// ObserveTurnStart implements SignalTurnObserver. Anchors the progress
// baseline to the most recently observed cumulative totals and re-arms both
// stages at each turn/wake boundary so periodic read-only monitoring wakes
// never accumulate spend across turns into a false alert or 3-cut halt
// (#713, matching NoNewStateSignal and PlanChurnSignal).
func (s *SpendWithoutProgressSignal) ObserveTurnStart() {
	s.baselineCost = s.lastCost
	s.baselineTurns = s.lastTurns
	s.warned = false
	s.tripped = false
}

// ObserveToolResult implements SignalResultObserver. Substantive progress
// advances the cost/turn baseline to the most recently observed totals and
// re-arms both warning and enforcement stages.
func (s *SpendWithoutProgressSignal) ObserveToolResult(tr ToolResult) *Alert {
	if !isProgressResult(tr) {
		return nil
	}
	s.baselineCost = s.lastCost
	s.baselineTurns = s.lastTurns
	s.warned = false
	s.tripped = false
	return nil
}

// ObserveSpend implements SignalSpendObserver.
func (s *SpendWithoutProgressSignal) ObserveSpend(obs SpendObservation) *Alert {
	if math.IsNaN(obs.SessionCostUSD) || math.IsInf(obs.SessionCostUSD, 0) || obs.SessionCostUSD < 0 {
		return nil
	}
	if obs.Turns < 0 {
		obs.Turns = 0
	}
	s.lastCost = obs.SessionCostUSD
	s.lastTurns = obs.Turns
	if obs.Baseline {
		s.baselineCost = obs.SessionCostUSD
		s.baselineTurns = obs.Turns
		s.warned = false
		s.tripped = false
		return nil
	}
	if s.WarnCostUSD <= 0 && s.MaxCostUSD <= 0 {
		return nil
	}

	deltaCost := obs.SessionCostUSD - s.baselineCost
	if deltaCost < 0 {
		deltaCost = 0
	}
	deltaTurns := obs.Turns - s.baselineTurns
	if deltaTurns < 0 {
		deltaTurns = 0
	}
	if s.MinTurns > 0 && deltaTurns < s.MinTurns {
		return nil
	}

	if s.MaxCostUSD > 0 && deltaCost+spendEpsilonUSD >= s.MaxCostUSD && !s.tripped {
		s.tripped = true
		s.warned = true
		return &Alert{
			Signal:   s.Name(),
			Severity: SeverityCritical,
			Scope:    ScopeTurn,
			Reason: fmt.Sprintf(
				"session spent $%.2f across %d model turns (total session spend $%.2f) with no substantive progress (no file/artifact write, report, alert, or task checkpoint) — reached the $%.2f no-progress cost limit well before the session ceiling.",
				deltaCost, deltaTurns, obs.SessionCostUSD, s.MaxCostUSD,
			),
			Guidance: fmt.Sprintf(
				"You spent $%.2f across %d model turns without writing an artifact, editing state, sending an alert, or recording a checkpoint. Stop issuing exploratory calls — either act directly on the evidence you already have, or summarize your findings and what is blocking you now.",
				deltaCost, deltaTurns,
			),
		}
	}

	if s.WarnCostUSD > 0 && deltaCost+spendEpsilonUSD >= s.WarnCostUSD && !s.warned {
		s.warned = true
		return &Alert{
			Signal:   s.Name(),
			Severity: SeverityWarn,
			Reason: fmt.Sprintf(
				"session spent $%.2f across %d model turns (total session spend $%.2f) with no substantive progress (no file/artifact write, report, alert, or task checkpoint) — early cost-rate alert ($%.2f threshold, before the session ceiling). If the session is wandering, consider /interrupt or setting safety.progress_guard.max_cost_usd.",
				deltaCost, deltaTurns, obs.SessionCostUSD, s.WarnCostUSD,
			),
			Guidance: fmt.Sprintf(
				"You have spent $%.2f across %d model turns without writing an artifact, mutating state, sending an alert, or recording a checkpoint. Avoid broadening searches indefinitely — synthesize what you have already observed, take a concrete step, or tell the user plainly what you found and what is missing.",
				deltaCost, deltaTurns,
			),
		}
	}

	return nil
}
