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

// Guardrail state + reset, bridging the agent's two halt switches —
// the enforce-mode behavioral watchdog and the cost ceiling — onto
// GET /guardrails and POST /guardrails/reset (#666, semantics per
// #331).
//
// Both switches have had in-process Reset methods since they shipped
// and no operator-reachable caller. #642 turned them on by default, so
// this is the difference between "the run halted, restart the process"
// and "the run halted, look at why, resume."

package attachadapter

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/attach"
)

// AttachGuardrails implements attach.GuardrailProvider. Projects the
// agent's watchdog + cost-ceiling state into the wire shape. Nil-safe:
// a capability-only adapter reports every backstop off and nothing
// tripped, which is the truthful answer for an agent with no
// guardrails.
func (ad *Adapter) AttachGuardrails() attach.GuardrailInfo {
	a := ad.Agent()
	if a == nil {
		return attach.GuardrailInfo{Watchdog: attach.WatchdogInfo{Mode: "off"}}
	}
	ctx := context.Background()
	_ = a.RestoreGuardrails(ctx)
	wdTripped, wdReason := a.WatchdogTripped()
	ccTripped, ccReason := a.CostCeilingTripped()
	lim := a.CostCeilingLimits()
	retrip, spent, _ := a.WouldRetripCostCeiling()
	var dailySpent float64
	if lim.MaxDailyUSD > 0 {
		dailyRetrip, ds, _, err := a.WouldRetripDailyCostCeiling(ctx)
		dailySpent = ds
		if err != nil {
			slog.Warn("attachadapter: daily cost ceiling query failed in AttachGuardrails",
				"session", a.SessionID(), "err", err)
			retrip = true
		} else if dailyRetrip {
			retrip = true
		}
	}
	return attach.GuardrailInfo{
		Watchdog: attach.WatchdogInfo{
			Mode:    a.WatchdogMode(),
			Tripped: wdTripped,
			Reason:  wdReason,
		},
		CostCeiling: attach.CostCeilingInfo{
			MaxTurnUSD:     lim.MaxTurnUSD,
			MaxSessionUSD:  lim.MaxSessionUSD,
			MaxDailyUSD:    lim.MaxDailyUSD,
			SessionCostUSD: spent,
			DailyCostUSD:   dailySpent,
			Tripped:        ccTripped,
			Reason:         ccReason,
			WouldRetrip:    retrip,
		},
		Halted: wdTripped || ccTripped,
	}
}

// AttachResetGuardrail implements attach.GuardrailResetter.
//
// Order of operations matters and is deliberate:
//
//  1. Decide whether the reset can work BEFORE mutating anything. A
//     per-session cost trip whose spend already exceeds ceiling +
//     requested budget is refused with attach.ErrGuardrailRetrip and
//     leaves the agent untouched — no half-applied budget, and no 200
//     that the next turn undoes.
//  2. Raise the ceiling, then clear the flag. The reverse order leaves
//     a window where a concurrent post-turn enforcement pass re-trips
//     against the old ceiling.
//
// The refusal in (1) is whole-request, not per-guardrail: an
// under-budget guardrail=all on a session that ALSO tripped the
// watchdog clears neither. Clearing just the watchdog would leave the
// session halted anyway (the ceiling still refuses the next turn), so
// a partial 200 would only obscure that the operator's request didn't
// work. Scope to guardrail=watchdog to clear one in isolation.
//
// Budget is applied whenever cost_ceiling is in scope, tripped or not:
// raising the bar before a long run hits it is the same affordance as
// raising it after, and refusing the pre-emptive case would just teach
// operators to wait for the halt.
func (ad *Adapter) AttachResetGuardrail(req attach.GuardrailResetRequest) (attach.GuardrailResetResponse, error) {
	a := ad.Agent()
	if a == nil {
		return attach.GuardrailResetResponse{}, attach.ErrCapabilityNotRegistered
	}
	ctx := context.Background()
	_ = a.RestoreGuardrails(ctx)
	target := req.Guardrail
	if target == "" {
		target = attach.GuardrailAll
	}
	wantWatchdog := target == attach.GuardrailAll || target == attach.GuardrailWatchdog
	wantCost := target == attach.GuardrailAll || target == attach.GuardrailCostCeiling
	if !wantCost && req.AdditionalBudgetUSD > 0 {
		return attach.GuardrailResetResponse{Reset: []string{}, Guardrails: ad.AttachGuardrails()},
			fmt.Errorf("additional_budget_usd applies to the cost ceiling; use guardrail=%q or %q",
				attach.GuardrailCostCeiling, attach.GuardrailAll)
	}

	var resp attach.GuardrailResetResponse
	resp.Reset = []string{}

	// Step 1 — refuse a provably futile cost reset before touching
	// anything. Disabled session/daily ceilings report retrip=false, so
	// a per-TURN trip still clears on a bare reset.
	var sessRetrip, dailyRetrip bool
	if wantCost {
		var retripErr error
		sessRetrip, dailyRetrip, retripErr = checkCostCeilingResetRetrip(ctx, a, req.AdditionalBudgetUSD)
		if retripErr != nil {
			return attach.GuardrailResetResponse{
				Reset:          []string{},
				BudgetAddedUSD: 0,
				Guardrails:     ad.AttachGuardrails(),
			}, retripErr
		}
	}

	// Step 2 — raise the ceiling(s), then clear flags.
	var sessionAdded, dailyAdded float64
	if wantCost && req.AdditionalBudgetUSD > 0 {
		var err error
		sessionAdded, dailyAdded, err = applyCostCeilingBudgetRaise(a, sessRetrip, dailyRetrip, req.AdditionalBudgetUSD)
		if err != nil {
			return attach.GuardrailResetResponse{Reset: []string{}, Guardrails: ad.AttachGuardrails()}, err
		}
		resp.BudgetAddedUSD = sessionAdded
		resp.DailyBudgetAddedUSD = dailyAdded
	}
	if wantWatchdog {
		if tripped, _ := a.WatchdogTripped(); tripped {
			a.ResetWatchdog()
			resp.Reset = append(resp.Reset, attach.GuardrailWatchdog)
		}
	}
	if wantCost {
		if tripped, _ := a.CostCeilingTripped(); tripped {
			a.ResetCostCeiling()
			resp.Reset = append(resp.Reset, attach.GuardrailCostCeiling)
		}
	}

	// Step 3 — persist. One row per operator action, written here rather
	// than at each surface so the TUI's /guardrail and the HTTP endpoint
	// leave the same trail, and so the agent (not an out-of-band caller)
	// owns the append — see pkg/agent/guardrail_persist.go for why that
	// matters. The row is both the #331 audit record and the state
	// transition that keeps the halt cleared across a restart (#643).
	// No-op when the reset cleared nothing and added nothing.
	a.RecordGuardrailResetWithDaily(resp.Reset, sessionAdded, dailyAdded, req.Caller)

	resp.Guardrails = ad.AttachGuardrails()
	resp.Message = guardrailResetMessage(resp, sessionAdded, dailyAdded)
	return resp, nil
}

func checkCostCeilingResetRetrip(ctx context.Context, a *agent.Agent, addUSD float64) (sessRetrip, dailyRetrip bool, err error) {
	if math.IsNaN(addUSD) || math.IsInf(addUSD, 0) {
		return false, false, fmt.Errorf("additional_budget_usd must be a finite number")
	}
	ccTripped, ccReason := a.CostCeilingTripped()
	lim := a.CostCeilingLimits()
	trippedDaily := ccTripped && lim.MaxDailyUSD > 0 && strings.Contains(strings.ToLower(ccReason), "daily")
	var sessSpent, sessCeiling float64
	sessRetrip, sessSpent, sessCeiling = a.WouldRetripCostCeiling()
	if ccTripped && sessRetrip && sessSpent >= sessCeiling+addUSD {
		need := sessSpent - sessCeiling
		return sessRetrip, false, fmt.Errorf(
			"%w: session has spent $%.4f against a $%.4f ceiling; add more than $%.4f via additional_budget_usd",
			attach.ErrGuardrailRetrip, sessSpent, sessCeiling, need,
		)
	}
	if lim.MaxDailyUSD > 0 && (ccTripped || addUSD > 0) {
		var dailySpent, dailyCeiling float64
		var derr error
		dailyRetrip, dailySpent, dailyCeiling, derr = a.WouldRetripDailyCostCeiling(ctx)
		if derr != nil {
			// Only fail-closed with 503 when the halt or budget raise actually
			// targets the daily ceiling. When a session halted for a non-daily
			// reason (per-session cap or per-turn streak) or an operator is
			// raising a configured session cap while the spend DB is degraded,
			// log and let the session-level reset proceed (#1275).
			if trippedDaily || (addUSD > 0 && lim.MaxSessionUSD <= 0) {
				return sessRetrip, true, fmt.Errorf(
					"%w: rolling 24h daily spend query failed: %w", attach.ErrGuardrailUnavailable, derr,
				)
			}
			slog.Warn("attachadapter: daily spend query failed during non-daily guardrail reset; proceeding with session reset",
				"session", a.SessionID(), "err", derr)
			return sessRetrip, false, nil
		}
		if (ccTripped || addUSD > 0) && dailyRetrip && dailySpent >= dailyCeiling+addUSD {
			need := dailySpent - dailyCeiling
			return sessRetrip, dailyRetrip, fmt.Errorf(
				"%w: rolling 24h spend is $%.4f against a $%.4f daily ceiling; add more than $%.4f via additional_budget_usd",
				attach.ErrGuardrailRetrip, dailySpent, dailyCeiling, need,
			)
		}
	}
	return sessRetrip, dailyRetrip, nil
}

func applyCostCeilingBudgetRaise(a *agent.Agent, sessRetrip, dailyRetrip bool, addUSD float64) (sessionAdded, dailyAdded float64, err error) {
	lim := a.CostCeilingLimits()
	ccTripped, ccReason := a.CostCeilingTripped()
	trippedDaily := ccTripped && lim.MaxDailyUSD > 0 && strings.Contains(strings.ToLower(ccReason), "daily")
	raiseSession := false
	raiseDaily := false
	switch {
	case sessRetrip && (dailyRetrip || trippedDaily):
		raiseSession = true
		raiseDaily = true
	case dailyRetrip || trippedDaily:
		raiseDaily = true
	case lim.MaxSessionUSD > 0:
		raiseSession = true
	case lim.MaxDailyUSD > 0:
		raiseDaily = true
	default:
		return 0, 0, fmt.Errorf("cannot add budget: no session or daily cost ceiling is configured")
	}
	if raiseSession {
		if _, err := a.AddSessionCostBudget(addUSD); err != nil {
			return 0, 0, err
		}
		sessionAdded = addUSD
	}
	if raiseDaily {
		if _, err := a.AddDailyCostBudget(addUSD); err != nil {
			return sessionAdded, 0, err
		}
		dailyAdded = addUSD
	}
	return sessionAdded, dailyAdded, nil
}

// guardrailResetMessage renders the one-liner an operator surface
// echoes back. Says "nothing was tripped" explicitly rather than
// staying silent — a reset that found nothing to clear is a legitimate
// outcome, and silence reads like a failure.
func guardrailResetMessage(resp attach.GuardrailResetResponse, sessionAdded, dailyAdded float64) string {
	var parts []string
	if len(resp.Reset) > 0 {
		parts = append(parts, "cleared "+strings.Join(resp.Reset, " + "))
	}
	if sessionAdded > 0 {
		parts = append(parts, fmt.Sprintf(
			"session ceiling raised by $%.2f to $%.2f",
			sessionAdded, resp.Guardrails.CostCeiling.MaxSessionUSD,
		))
	}
	if dailyAdded > 0 {
		parts = append(parts, fmt.Sprintf(
			"daily ceiling raised by $%.2f to $%.2f",
			dailyAdded, resp.Guardrails.CostCeiling.MaxDailyUSD,
		))
	}
	if len(parts) == 0 {
		// Distinguish "healthy" from "you scoped the reset to a
		// backstop that wasn't the one holding the session" — the
		// latter looks identical from the Reset list alone, and an
		// operator who reads "nothing to reset" while the session
		// stays halted would reasonably conclude the reset is broken.
		if still := stillTripped(resp.Guardrails); len(still) > 0 {
			return "nothing in scope to reset; session is still halted by " + strings.Join(still, " + ")
		}
		return "no guardrail was tripped; nothing to reset"
	}
	if still := stillTripped(resp.Guardrails); len(still) > 0 {
		parts = append(parts, "still halted by "+strings.Join(still, " + "))
	}
	return strings.Join(parts, "; ")
}

// stillTripped names the guardrails that remain tripped after a
// reset.
func stillTripped(info attach.GuardrailInfo) []string {
	var out []string
	if info.Watchdog.Tripped {
		out = append(out, attach.GuardrailWatchdog)
	}
	if info.CostCeiling.Tripped {
		out = append(out, attach.GuardrailCostCeiling)
	}
	return out
}

// AttachCostCeilingArmed implements attach.CostCeilingArmedProvider.
// Reads only in-memory ceiling configuration so capabilities frames
// never trigger RestoreGuardrails or rolling-spend DB queries (#1275).
func (ad *Adapter) AttachCostCeilingArmed() bool {
	if ad == nil {
		return false
	}
	return guardrailCostCeilingArmed(ad.Agent())
}

// guardrailCostCeilingArmed reports whether a spend bound can actually
// refuse a turn — the honest source for the capabilities frame's
// cost_ceiling feature key, which was hardcoded false before #666.
func guardrailCostCeilingArmed(a *agent.Agent) bool {
	if a == nil {
		return false
	}
	lim := a.CostCeilingLimits()
	return lim.MaxTurnUSD > 0 || lim.MaxSessionUSD > 0 || lim.MaxDailyUSD > 0
}
