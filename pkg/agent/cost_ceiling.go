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

// Cost-ceiling kill switch (#145, #1049, #1275, #1299).
//
// Three bounds, all optional:
//
//   - Per-turn ceiling caps the spend of a single conversation turn (one
//     operator inject → agent done). Bounds the read-file-loop class of
//     bug (issue #144) where a model loops on the same tool call within
//     one turn — total turn cost balloons.
//   - Per-session ceiling caps cumulative spend across the entire
//     session. Bounds slow-burn patterns where each turn is reasonable
//     but the session adds up to more than expected (typical for long-
//     running autonomous deploys).
//   - Per-day ceiling caps rolling 24-hour spend across all sessions
//     sharing the configured daily spend ledger (#1275). Bounds multi-
//     session and cron/soak workloads where fresh sessions each stay
//     inside their per-session bound.
//
// The bounds do NOT all have the same consequence (#1049, #1275):
//
//   - A per-SESSION or per-DAY actual-spend trip halts the tripping
//     session durably (#643) so a pod roll cannot hand a runaway a fresh
//     budget. Untouched sibling sessions are refused at preflight while
//     rolling 24h spend stays at or above MaxDailyUSD without latching a
//     permanent halt row, so they resume once spend ages past 24 hours.
//   - A per-TURN trip (or an estimate-only daily preflight cut where
//     actual rolling spend is still below MaxDailyUSD) ends its turn and
//     nothing more — no session flag, no durable halt row (its own
//     guardrail-turn-trip row is a record, not state — #1258).
//
// What keeps turn-scoped cuts from becoming an unbounded loop against a
// driver that re-drives is maxConsecutiveTurnCeilingTrips: N turns in a
// row each hitting a turn-scoped cut escalates to a durable session halt.
//
// Either way the trip emits a `guardrail-trip` event (#891) carrying
// the reason, and records it on costCeilingReason for /stats and
// similar surfaces. Ceilings are a "get human attention" signal, not a
// throttle: nothing clears a latched halt automatically.
//
// Enforcement runs at four points — pre-turn preflight (preturn.go),
// pre-request input estimation (preflightTurnRequest), Run's in-turn
// event tap (#720), and the post-turn / settle-time boundary (#362).
//
// Limitations:
//
//   - A per-turn request is refused when its estimated input cost would
//     meet or exceed the remaining ceiling (#1299). The estimate uses
//     the last measured input plus pending tool-result growth, or a
//     serialized request estimate when no measurement exists; an
//     observed cached prefix uses its cache-read rate. Only the agent's
//     own requests are priced at its measured window; a subagent's is
//     priced from its own request and on its own backend. Side calls
//     are not screened, the check ends with its turn (turnPreflight),
//     and an estimate is kept only for a request that produced usage.
//     This remains a floor, not a hard cap: output tokens are unknowable
//     before the call, and input estimates are not provider
//     tokenization.
//   - An unpriced model is not screened at all: refused where it is
//     configured (pkg/compose's CeilingPricing — startup, /model, a
//     spawn), and at runtime skipped with one warning (warnUnpricedOnce),
//     never counted toward the streak.
//   - Subtask costs (Mechanism-B agentic_* wrappers) are included in
//     the totals via usage.Tracker — they share the same accumulator.

package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"sync"
	"time"

	"google.golang.org/adk/v2/session"

	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// DailyCostWindow is the trailing rolling window enforced by
// CostCeiling.MaxDailyUSD (#1275).
const DailyCostWindow = 24 * time.Hour

// CostCeiling configures the per-turn / per-session / per-day spend caps
// enforcement checks against. Zero or negative values disable that
// specific ceiling — all fields default to disabled when constructed
// via the zero value.
type CostCeiling struct {
	// MaxTurnUSD is the cap on a single conversation turn's spend
	// (cumulative cost of every model call between one operator
	// inject and the next agent-done state). Tripped → the turn is
	// cut and a `guardrail-trip` event reports why. The session is
	// NOT halted and the next turn runs (#1049) — until
	// maxConsecutiveTurnCeilingTrips turns in a row trip it, which
	// escalates to the session halt below.
	MaxTurnUSD float64

	// MaxSessionUSD is the cap on the session's cumulative spend
	// across all turns (parent + subtask). Tripped → every subsequent
	// Run refuses with an ErrCostCeilingExceeded error until the
	// operator resets it, and the halt is durable across a restart.
	MaxSessionUSD float64

	// MaxDailyUSD is the cap on rolling 24-hour spend across all
	// sessions sharing the configured daily spend source (#1275).
	// Tripped → the active turn is cut, the tripping session halts,
	// and every session sharing the ledger refuses new turns until
	// older spend rolls out of the 24h window or an operator raises
	// the ceiling.
	MaxDailyUSD float64
}

// active reports whether any bound is set (enforcement runs).
func (c CostCeiling) active() bool {
	return c.MaxTurnUSD > 0 || c.MaxSessionUSD > 0 || c.MaxDailyUSD > 0
}

// ErrCostCeilingExceeded is returned by Agent.Run when a previous
// turn tripped the cost ceiling and the operator hasn't reset it.
// The error's message carries the specific ceiling that tripped and
// the spend that triggered it.
type costCeilingError struct {
	reason string
}

type costPreflightEstimate struct {
	id       uint64
	model    string
	side     bool
	usd      float64
	explicit bool
}

type preflightTurnKey struct {
	model string
	side  bool
}

func (e *costCeilingError) Error() string { return e.reason }

// AsTurnError reports a ceiling refusal as the cost_ceiling kind
// instead of leaving pkg/attach to infer one from the reason prose.
// The classifier is substring-based and the reason matches none of its
// needles, so before this a refused turn recorded `error.type: unknown`
// on gen_ai.agent.invocation.duration — the spend-cap series went dark
// during exactly the incident it exists for (#818).
//
// The payload is the same one maybeEnforceCostCeiling puts on the wire
// when the ceiling first trips, so the trip and the refusals that
// follow it read identically.
// Nil-receiver safe on purpose: both producers return a literal nil
// rather than a typed-nil pointer, so this is unreachable today, but
// the caller is ClassifyTurnError running inside Run's deferred
// cleanup — a panic there takes down the turn's teardown, which is a
// steep price for the classic typed-nil-in-an-error-chain slip.
func (e *costCeilingError) AsTurnError() wire.TurnError {
	if e == nil {
		return costCeilingTurnError("")
	}
	return costCeilingTurnError(e.reason)
}

// costCeilingTurnError is the one construction site for the
// cost_ceiling payload — shared by the trip emit and by the refusal
// classification above so the two cannot drift apart.
func costCeilingTurnError(reason string) wire.TurnError {
	return wire.TurnError{
		Kind:      wire.TurnErrorCostCeiling,
		Code:      "cost_ceiling",
		Message:   reason,
		Retryable: false, // operator must reset, not the host
	}
}

var _ wire.SelfClassifyingError = (*costCeilingError)(nil)

// IsCostCeilingExceeded returns true when err was returned by Run
// because a previous turn tripped a configured cost ceiling.
// Operators / hosts use this to distinguish "operator must reset the
// ceiling" from other Run errors that may warrant retry.
func IsCostCeilingExceeded(err error) bool {
	_, ok := err.(*costCeilingError)
	return ok
}

// WithCostCeiling wires per-turn, per-session, and per-day spend caps.
// Pass a zero-value CostCeiling{} (or 0 in any field) to disable the
// corresponding bound — at least one must be > 0 for enforcement to
// run at all. Mirrors the usual WithX option shape.
func WithCostCeiling(c CostCeiling) Option {
	return func(o *options) { o.costCeiling = c }
}

// WithDailySpendSource wires the rolling 24-hour spend query backing
// CostCeiling.MaxDailyUSD (#1275). The callback returns the aggregate
// USD spend across all sessions in the process / app within the
// trailing 24 hours. When omitted and MaxDailyUSD > 0, the agent falls
// back to summing turns within the trailing 24 hours from its own
// usage.Tracker. Pass nil to clear.
func WithDailySpendSource(fn func(context.Context) (float64, error)) Option {
	return func(o *options) { o.dailySpendSource = fn }
}

// ResetCostCeiling clears any tripped cost-ceiling flag, allowing
// the agent to accept new turns again. Typically wired to an
// operator slash command after the operator has reviewed why the
// ceiling tripped. Safe to call even if no ceiling is configured
// or no flag was set — no-op in that case.
//
// A bare reset is enough for a per-TURN escalation: the streak is
// cleared here and the next turn starts from a fresh baseline. It is
// NOT enough for a per-SESSION trip — the accumulator is already at or
// past the ceiling, so the very next turn re-trips. Pair it with
// AddSessionCostBudget (see WouldRetripCostCeiling) to hand the session
// real runway.
//
// Clearing the streak is the point of the reset on that arm: leaving it
// at the escalation threshold would re-halt the session on the very
// next per-turn trip, one turn after an operator looked at it and said
// carry on (#1049).
func (a *Agent) ResetCostCeiling() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.costCeilingExceeded = false
	a.costCeilingReason = ""
	a.turnCeilingStreak = 0
	a.turnCeilingTripped = false
	a.dailyPreflightCut = false
	a.dailyStreakIncremented = false
	a.mu.Unlock()
	// Release any wake the halt swallowed (#1040). No-op when the
	// watchdog is also tripped. Note this fires even when the reset
	// will immediately re-trip (WouldRetripCostCeiling) — the re-trip
	// happens on the next turn's enforcement pass, which is the
	// operator-visible way to learn that a bare reset was not enough;
	// swallowing the wake here would make that silent instead.
	a.releaseFencedWake()
}

// CostCeilingLimits returns the ceilings currently in force, including
// any runway added since construction via AddSessionCostBudget. Zero
// fields mean that bound is disabled.
func (a *Agent) CostCeilingLimits() CostCeiling {
	if a == nil {
		return CostCeiling{}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.costCeiling
}

// SessionCostUSD reports the session's cumulative spend as the ceiling
// enforcement sees it — the same accumulator a per-session trip is
// measured against. 0 when no usage tracker is wired.
func (a *Agent) SessionCostUSD() float64 {
	if a == nil || a.tracker == nil {
		return 0
	}
	return a.tracker.Totals().CostUSD
}

// AddSessionCostBudget raises the per-session ceiling by usd and
// returns the ceilings that result. This is the ONLY mutation the
// reset surface offers, and deliberately so: the alternatives — zeroing
// the accumulator, or restarting a spend "window" — would make
// Agent.SessionCostUSD, /usage and the eventlog-derived cost disagree
// about what the session actually spent. Raising the bar keeps every
// dollar counted and still hands the operator runway.
//
// usd must be > 0. Raising a disabled (0) session ceiling is refused:
// that would silently ARM a bound the operator never configured, which
// is a tighter posture than they asked for, not a looser one.
func (a *Agent) AddSessionCostBudget(usd float64) (CostCeiling, error) {
	if a == nil {
		return CostCeiling{}, errors.New("agent: nil agent")
	}
	if usd <= 0 {
		return a.CostCeilingLimits(), fmt.Errorf("additional budget must be > 0, got %.4f", usd)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.costCeiling.MaxSessionUSD <= 0 {
		return a.costCeiling, errors.New("no per-session cost ceiling is configured; nothing to raise")
	}
	a.costCeiling.MaxSessionUSD += usd
	return a.costCeiling, nil
}

// WouldRetripCostCeiling reports whether clearing the trip flag right
// now would be immediately undone — the session's accumulated spend is
// already at or past the per-session ceiling, so the next turn's
// enforcement pass trips again before the operator sees any progress.
// Returns the spend and the ceiling so the caller can say so precisely.
//
// This is the check that keeps the reset affordance honest: offering a
// button that provably does nothing is the same
// state-a-property-you-don't-enforce pattern the reset exists to fix.
func (a *Agent) WouldRetripCostCeiling() (retrip bool, spent, ceiling float64) {
	if a == nil {
		return false, 0, 0
	}
	spent = a.SessionCostUSD()
	a.mu.Lock()
	ceiling = a.costCeiling.MaxSessionUSD
	a.mu.Unlock()
	if ceiling <= 0 {
		return false, spent, 0
	}
	return spent >= ceiling, spent, ceiling
}

// DailyCostUSD reports the rolling 24-hour spend as daily cost-ceiling
// enforcement sees it (#1275). Consults the WithDailySpendSource hook
// when wired, otherwise sums turns within the trailing 24 hours from
// this agent's usage.Tracker. Returns (0, nil) when neither is wired.
func (a *Agent) DailyCostUSD(ctx context.Context) (float64, error) {
	return a.dailySpendUSD(ctx)
}

// dailySpendQueryTimeout bounds rolling 24-hour spend queries when the caller
// supplies a context without a deadline (for example context.Background() from
// GuardrailHalted, costCeilingReached, or AttachGuardrails), so a stalled DB
// cannot hang hot paths indefinitely (#1275).
const dailySpendQueryTimeout = 5 * time.Second

func (a *Agent) dailySpendUSD(ctx context.Context) (float64, error) {
	if a == nil {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if a.dailySpendSource != nil {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, dailySpendQueryTimeout)
			defer cancel()
		}
		return a.dailySpendSource(ctx)
	}
	if a.tracker == nil {
		return 0, nil
	}
	return a.rollingDailyCostFromTurns(a.tracker.All()), nil
}

func (a *Agent) rollingDailyCostFromTurns(turns []usage.Turn) float64 {
	nowFn := a.dailyClock
	if nowFn == nil {
		nowFn = time.Now
	}
	cutoff := nowFn().Add(-DailyCostWindow)
	var total float64
	for _, turn := range turns {
		if turn.At.IsZero() || !turn.At.Before(cutoff) {
			total += turn.CostUSD
		}
	}
	return total
}

// AddDailyCostBudget raises this agent's rolling 24-hour daily ceiling
// by usd and returns the ceilings that result (#1275). Mirrors
// AddSessionCostBudget: usd must be > 0, and raising a disabled (0)
// daily ceiling is refused so a reset cannot silently arm a bound the
// operator never configured.
func (a *Agent) AddDailyCostBudget(usd float64) (CostCeiling, error) {
	if a == nil {
		return CostCeiling{}, errors.New("agent: nil agent")
	}
	if math.IsNaN(usd) || math.IsInf(usd, 0) || usd <= 0 {
		return a.CostCeilingLimits(), fmt.Errorf("additional budget must be a finite number > 0, got %v", usd)
	}
	a.mu.Lock()
	if a.costCeiling.MaxDailyUSD <= 0 {
		lim := a.costCeiling
		a.mu.Unlock()
		return lim, errors.New("no daily cost ceiling is configured; nothing to raise")
	}
	a.costCeiling.MaxDailyUSD += usd
	lim := a.costCeiling
	a.mu.Unlock()
	// Wake a loop whose inbox messages or background alerts were stranded by
	// prior daily-cap preflight refusals on an unlatched sibling session
	// (#1275). No-op when another halt stands or both queues are empty.
	a.releaseFencedWake()
	return lim, nil
}

// WouldRetripDailyCostCeiling reports whether rolling 24-hour spend is
// currently at or above the configured daily ceiling (#1275). Returns
// (false, 0, 0, nil) when no daily ceiling is configured. Fails closed
// (retrip=true, err!=nil) when the daily spend source query fails.
func (a *Agent) WouldRetripDailyCostCeiling(ctx context.Context) (retrip bool, spent, ceiling float64, err error) {
	if a == nil {
		return false, 0, 0, nil
	}
	a.mu.Lock()
	ceiling = a.costCeiling.MaxDailyUSD
	a.mu.Unlock()
	if ceiling <= 0 {
		return false, 0, 0, nil
	}
	spent, err = a.dailySpendUSD(ctx)
	if err != nil {
		return true, 0, ceiling, err
	}
	return spent >= ceiling, spent, ceiling, nil
}

func dailyCeilingExceededReason(dailyCost, ceilingUSD float64) string {
	return fmt.Sprintf(
		"daily cost ceiling exceeded: rolling 24h spend is $%.4f, daily ceiling is $%.4f. Agent will refuse new turns until older spend rolls out of the 24h window and an operator resets it, or until an operator resets it WITH additional budget (/guardrail reset +N, or POST /sessions/{id}/guardrails/reset with additional_budget_usd) — a bare reset while rolling 24h spend is still at or above the ceiling would re-trip on the next turn.",
		dailyCost, ceilingUSD,
	)
}

func dailySiblingCapReachedReason(dailyCost, ceilingUSD float64) string {
	return fmt.Sprintf(
		"daily cost ceiling reached: rolling 24h spend is $%.4f, daily ceiling is $%.4f. This session is NOT halted and will resume automatically once older spend rolls out of the 24h window — no reset is needed after age-out (an operator can also raise this session's daily ceiling immediately with /guardrail reset +N or POST /sessions/{id}/guardrails/reset with additional_budget_usd).",
		dailyCost, ceilingUSD,
	)
}

func dailyPreflightExceededReason(dailyCost, ceilingUSD float64) string {
	return fmt.Sprintf(
		"daily cost ceiling exceeded before the model call: rolling 24h spend is $%.4f, daily ceiling is $%.4f. The request was refused before it was sent. Agent will refuse new turns until older spend rolls out of the 24h window and an operator resets it, or until an operator resets it WITH additional budget (/guardrail reset +N, or POST /sessions/{id}/guardrails/reset with additional_budget_usd).",
		dailyCost, ceilingUSD,
	)
}

func dailyPreflightProjectedReason(effectiveDaily, pendingEstimate, reservedUSD, inputCost, projectedDaily, ceilingUSD float64) string {
	return fmt.Sprintf(
		"daily cost ceiling would be exceeded before the model call: rolling 24h spend $%.4f plus $%.4f in unsettled input estimates, $%.4f reserved for concurrent calls, and $%.4f estimated input cost is $%.4f, daily ceiling is $%.4f. The request was refused before it was sent; output tokens remain unknowable, so the bound is still a floor for output spend. Actual rolling spend is still below the daily ceiling, so the session is NOT halted. "+turnCutNoNextTurn,
		effectiveDaily, pendingEstimate, reservedUSD, inputCost, projectedDaily, ceilingUSD,
	)
}

// CostCeilingTripped reports whether the agent is currently blocking
// new turns because a configured ceiling was exceeded. Exposed for
// /stats and similar UI surfaces; operators surface this alongside
// the totals so the "why is the agent refusing my prompts?" question
// has an obvious answer.
//
// Returns (true, reason) when blocked; (false, "") otherwise.
//
// It answers "is this session halted", which since #1049 is a narrower
// question than "did a cost ceiling trip". A per-turn trip ends its
// turn and leaves this false; only the per-session bound, a rolling
// 24-hour daily trip on this session (#1275), and a
// maxConsecutiveTurnCeilingTrips escalation latch it. Untouched sibling
// sessions whose turns are refused at preflight while another session's
// spend exceeds MaxDailyUSD stay unlatched here (see
// WouldRetripDailyCostCeiling / GuardrailHalted).
func (a *Agent) CostCeilingTripped() (bool, string) {
	if a == nil {
		return false, ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.costCeilingExceeded, a.costCeilingReason
}

// maybeEnforceCostCeiling checks the configured ceilings against the
// current tracker totals + the snapshot taken at turn start, and emits
// a `guardrail-trip` when either is met or exceeded. What else it does
// depends on which one tripped — see the two-bounds note below.
//
// Idempotent within a halt and within a turn: a session already halted
// short-circuits at the top, and a turn already over its per-turn bound
// is latched by turnCeilingTripped, so neither re-emits.
//
// Called from two spots, both against the same turnStartCost baseline:
//
//   - The post-turn hook (alongside maybeMarkCompactionPending), right
//     after the user-visible turn boundary closes. This catches in-turn
//     internal appends (subtasks, summarizer) immediately.
//   - The top of the next Run, before turnStartCost is re-snapshotted.
//     In harness-driven deployments the harness appends the just-finished
//     turn's main-model cost AFTER the post-turn hook, so only this
//     settle-time pass sees the full per-turn spend (#362).
//
// ...and, since #720, from Run's event tap while the turn is still
// running — see enforceCostCeilingInTurn. Both boundary call sites are
// kept: the tap only fires on events, so the last append of a turn
// (and anything a harness appends after the stream drains) still needs
// a post-turn and a settle-time pass behind it.
//
// haltedTurn says which of those shapes the caller is (#891): true only
// from the in-turn tap, which cuts the running turn the moment this
// trips, false from both boundary passes, where the turn either already
// completed or has not started. It rides out on the `guardrail-trip`
// event so a client knows whether to expect a `canceled` turn-error or
// a `turn-complete` next. A parameter rather than a turnInFlight()
// probe on purpose: the post-turn hook's in-flight state is an artifact
// of where Run clears its cancel func, and hanging an operator-visible
// field off that is the kind of coupling that breaks silently when the
// cleanup order is rearranged. The call sites know the answer.
//
// Returns true when this pass tripped something, so the in-turn tap
// knows to cut the turn. That used to be read back off
// CostCeilingTripped, which stopped being the same question once a
// per-turn trip stopped setting the session flag (#1049).
//
// THE TWO BOUNDS ARE NOT THE SAME KIND OF EVENT (#1049). A per-SESSION
// trip halts the session: the accumulator it measures does not reset,
// so the next turn would trip it again, and the halt is written durably
// because a pod roll must not hand a runaway a fresh budget. A per-TURN
// trip ends its turn and nothing more — the bound is named for a turn,
// the next turn starts from a fresh baseline, and one expensive turn in
// an eight-hour unattended run should not end the run. It sets no flag
// and writes no halt row; a client learns about it from the
// `guardrail-trip` event, or from the guardrail-turn-trip row it leaves
// in the transcript (#1258), which nothing restores.
//
// What stops a driver from re-driving into the ceiling forever is
// maxConsecutiveTurnCeilingTrips, not the per-turn halt that used to be
// there. See its doc comment for why the streak and not the bound.
func (a *Agent) maybeEnforceCostCeiling(haltedTurn bool) bool {
	return a.maybeEnforceCostCeilingWithContext(context.Background(), haltedTurn, true)
}

func (a *Agent) maybeEnforceCostCeilingWithContext(ctx context.Context, haltedTurn, checkDaily bool) bool {
	if a == nil || (a.tracker == nil && a.dailySpendSource == nil) {
		return false
	}
	// Snapshot the ceilings under the lock: AddSessionCostBudget and
	// AddDailyCostBudget can raise ceilings at any time from an operator
	// reset (#666, #1275).
	a.mu.Lock()
	if a.costCeilingExceeded {
		// Already halted — no need to re-check or re-emit.
		a.mu.Unlock()
		return false
	}
	ceiling := a.costCeiling
	turnStart := a.turnStartCost
	turnStartSet := a.turnStartCostSet
	turnTripped := a.turnCeilingTripped
	prevDailyTurns := a.lastDailyCheckTurns
	a.mu.Unlock()
	if !ceiling.active() {
		return false
	}

	var sessionCost, turnCost float64
	if a.tracker != nil {
		sessionCost = a.tracker.Totals().CostUSD
		turnCost = sessionCost - turnStart
	}

	switch {
	// The per-turn check needs a baseline from a turn this process
	// actually ran (#643). On a resumed session the tracker is rebuilt
	// with the entire prior spend before the first Run, so with a zero
	// baseline the first turn's "delta" is the whole session history —
	// enough to trip a per-turn ceiling for a turn that has not yet
	// cost a cent. The per-SESSION check below is unaffected: it reads
	// the accumulator directly, which is exactly what should carry
	// across a restart.
	//
	// turnTripped is this turn's once-only latch. costCeilingExceeded
	// used to serve, because a per-turn trip set it; now that one does
	// not, the tap would otherwise re-trip on every remaining event of
	// a turn whose cost is already over the bound.
	case a.tracker != nil && !turnTripped && turnStartSet && ceiling.MaxTurnUSD > 0 && turnCost >= ceiling.MaxTurnUSD:
		return a.applyTurnSignal(turnSignal{
			kind:       signalCostCeilingTurn,
			inTurn:     haltedTurn,
			turnCost:   turnCost,
			ceilingUSD: ceiling.MaxTurnUSD,
		}).stoppedTurn()
	case a.tracker != nil && ceiling.MaxSessionUSD > 0 && sessionCost >= ceiling.MaxSessionUSD:
		return a.applyTurnSignal(turnSignal{
			kind:        signalCostCeilingSession,
			inTurn:      haltedTurn,
			sessionCost: sessionCost,
			ceilingUSD:  ceiling.MaxSessionUSD,
		}).stoppedTurn()
	case checkDaily && ceiling.MaxDailyUSD > 0:
		return a.enforceDailyCostCeiling(ctx, haltedTurn, prevDailyTurns, ceiling.MaxDailyUSD)
	default:
		return false
	}
}

func committedTurnsUpTo(seqs []uint64, wm uint64) int {
	n := 0
	for _, seq := range seqs {
		if seq > 0 && seq <= wm {
			n++
		}
	}
	return n
}

func (a *Agent) enforceDailyCostCeiling(ctx context.Context, haltedTurn bool, prevDailyTurns int, maxDaily float64) bool {
	var (
		wmBefore    uint64
		turnsBefore int
	)
	if a.tracker != nil {
		if a.dailySpendSource != nil {
			wmBefore = a.tracker.OnTurnWatermark()
		} else {
			turnsBefore = a.tracker.Totals().Turns
		}
	}
	dailyCost, err := a.dailySpendUSD(ctx)
	if err != nil {
		if ctx == nil || ctx.Err() == nil {
			log.Printf("agent:%s daily cost ceiling check failed: %v", a.logSessionSuffix(), err)
		}
		return false
	}
	if dailyCost < maxDaily {
		if a.tracker != nil {
			committed := turnsBefore
			if a.dailySpendSource != nil {
				_, seqs := a.tracker.AllWithOnTurnSeq()
				committed = committedTurnsUpTo(seqs, wmBefore)
			}
			a.mu.Lock()
			a.lastDailyCheckTurns = committed
			a.mu.Unlock()
		}
		return false
	}
	billedHere := false
	if a.tracker != nil {
		curTurns := a.tracker.Totals().Turns
		billedHere = curTurns != prevDailyTurns
		if billedHere {
			a.mu.Lock()
			a.lastDailyCheckTurns = curTurns
			a.mu.Unlock()
		}
	}
	if billedHere {
		return a.applyTurnSignal(turnSignal{
			kind:       signalCostCeilingDaily,
			inTurn:     haltedTurn,
			dailyCost:  dailyCost,
			ceilingUSD: maxDaily,
		}).stoppedTurn()
	}
	// Another session pushed rolling 24h spend over the cap while this session
	// had not billed any new turn since its last clean check (#1275): cut an
	// active turn cleanly without latching a durable halt so this sibling
	// resumes automatically after age-out.
	if !haltedTurn {
		return false
	}
	return a.applyTurnSignal(turnSignal{
		kind:       signalCostCeilingDailySibling,
		inTurn:     true,
		dailyCost:  dailyCost,
		ceilingUSD: maxDaily,
	}).stoppedTurn()
}

// maxConsecutiveTurnCeilingTrips is how many turns may end in a per-turn
// ceiling trip, back to back, before the session halts (#1049).
//
// The streak exists because "a per-turn bound bounds a turn" is only
// half an answer. Take it literally and an agent whose driver re-drives
// — a wake loop, auto-continue — spends up to the ceiling per turn,
// forever, and a hard stop has become an unbounded spend loop. That is
// worse than the halt being removed here, and it is the exact shape
// --max-turn-cost-usd was added to bound (#144's read-file loop).
//
// So the bound stays a turn-level bound and the RUNAWAY is what gets a
// session-level answer. Three is deliberately small: one trip is an
// expensive turn, two is a coincidence, three is a pattern nobody is
// watching. A turn that finishes inside its bound clears the count, so
// an agent that occasionally runs hot never reaches it.
//
// MaxSessionUSD remains the primary session bound and is untouched by
// any of this; the streak is what protects an operator who configured
// only a per-turn cap.
const maxConsecutiveTurnCeilingTrips = 3

// recordTurnCeilingTrip latches this turn as tripped and returns the
// resulting consecutive-trip count. Only the caller that sets the latch
// owns the trip's side effects; parallel checks for the same turn observe
// the existing count without advancing the streak again.
//
// gen is the preflight turn the trip belongs to (turnPreflight), 0 for
// whatever turn is live. A trip for a turn that has since ended is
// stale: it latches nothing, and stale reports it so the caller skips
// the trip's side effects, the Interrupt above all, which would cut the
// turn now running. Checked here, under the lock that sets the latch,
// because a refusal decided under an earlier hold of a.mu can be
// overtaken by the turn's end before it gets here.
func (a *Agent) recordTurnCeilingTrip(gen uint64) (streak int, tripped, stale bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if gen != 0 && a.turnPreflightGen != gen {
		return a.turnCeilingStreak, false, true
	}
	if a.turnCeilingTripped {
		return a.turnCeilingStreak, false, false
	}
	a.turnCeilingTripped = true
	a.turnCeilingStreak++
	return a.turnCeilingStreak, true, false
}

// enforceCostCeilingInTurn is the in-turn arm of the cost ceiling
// (#720). It runs from Run's event tap and halts a turn that is still
// spending, rather than waiting for a boundary the turn may never
// reach.
//
// Why a third call site. Both boundary checks fire between turns, and
// a runaway is a loop INSIDE one turn: the model emits a tool call,
// the flow runs it and calls the model again, all within a single Run.
// The tracker grows on every one of those model calls — ADK's
// streaming aggregator marks each call's final chunk TurnComplete, so
// the harness's usage.TurnTap commits per call — so the spend is
// visible in real time while both boundary checks sit idle. #362
// already found boundary-only enforcement insufficient and worked
// around it by re-checking at the top of the FOLLOWING Run, which
// still cannot help a turn that is still running. --max-turn-cost-usd
// is documented as the hard backstop for exactly this shape (the
// watchdog's own alert text points operators at it), so it has to be
// able to fire during the turn it is capping.
//
// A trip cancels the turn in flight via Interrupt, which only cancels
// the per-turn context — it does not mark an operator-interrupt audit,
// so the halt is recorded as a cost-ceiling trip and not mislabeled.
// The cancellation it causes IS reported as a `canceled` turn-error —
// that is the cut turn's accurate outcome and its only terminal frame,
// now that the trip has its own non-terminal event to ride (#891,
// replacing #818's suppression).
//
// Cheap when unarmed: one uncontended lock read decides it, so a
// session with no ceiling configured (the default) pays nothing per
// event beyond that.
func (a *Agent) enforceCostCeilingInTurn(ctx context.Context, ev *session.Event) {
	if a == nil || (a.tracker == nil && a.dailySpendSource == nil) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	armed := a.costCeiling.active() && !a.costCeilingExceeded
	hasDaily := a.costCeiling.MaxDailyUSD > 0
	prevTurns := a.lastDailyCheckTurns
	a.mu.Unlock()
	if !armed {
		return
	}
	checkDaily := false
	if hasDaily {
		curTurns := 0
		if a.tracker != nil {
			curTurns = a.tracker.Totals().Turns
		}
		// Skip querying the rolling daily spend store on streaming text
		// deltas where no model call or side call settled; check on every
		// non-partial event, usage-carrying event, or tracker turn change.
		checkDaily = ev == nil || !ev.Partial || ev.UsageMetadata != nil || curTurns != prevTurns
	}
	a.maybeEnforceCostCeilingWithContext(ctx, true, checkDaily)
}

// turnPreflight returns a's per-turn cost check bound to the turn that
// installs it, and the func that ends that binding.
//
// The check reaches every model call made under the turn's context,
// including a background subagent's: background/spawn.go starts the
// subagent's goroutine from contextWithoutCancel(ctx), which keeps the
// context's values on purpose. While the spawning turn is live that is
// right, because the subagent bills into this agent's tracker and its
// spend already counts toward the turn after the fact. Once the turn is
// over it is wrong: one background request then tripped the idle
// parent's per-turn ceiling, latched turnCeilingTripped and advanced the
// streak, and a parent already in a later turn had that unrelated turn
// cut. Binding the check to its turn keeps the first and drops the
// second, without guessing at the background boundary which calls
// should count.
//
// The release is bound too: a request still in flight when the turn
// ends must not leave its estimate in the next turn's books, which
// snapshotTurnStartCost has already reset.
//
// The binding is a generation (turnPreflightGen) checked under a.mu in
// the same critical section that reserves or releases, not a flag read
// before it: with a flag, the next turn's reset could land between the
// read and the reservation, and the ended turn's request then reserved
// into the new turn's books with a release that would never retire it.
func (a *Agent) turnPreflight() (costPreflightCheck, func()) {
	a.mu.Lock()
	a.turnPreflightGen++
	gen := a.turnPreflightGen
	a.mu.Unlock()
	check := func(call preflightCall) (preflightRelease, error) {
		return a.preflightTurnRequest(call, gen)
	}
	return check, func() {
		a.mu.Lock()
		if a.turnPreflightGen == gen {
			a.turnPreflightGen++
		}
		a.mu.Unlock()
	}
}

// preflightCostCeilingRequest screens call against whatever turn is
// live, bound to none.
func (a *Agent) preflightCostCeilingRequest(call preflightCall) (preflightRelease, error) {
	return a.preflightTurnRequest(call, 0)
}

// preflightTurnRequest screens call for the turn turnPreflight bound as
// gen; once gen's turn ends, per-turn screening stops while MaxDailyUSD
// continues screening detached background requests without touching the ended
// turn's books (#1275). gen 0 is no binding.
func (a *Agent) preflightTurnRequest(call preflightCall, gen uint64) (preflightRelease, error) {
	if a == nil || (a.tracker == nil && a.dailySpendSource == nil) {
		return nil, nil
	}
	// live reports whether gen's turn is still the one these books
	// belong to. Call with a.mu held.
	live := func() bool { return gen == 0 || a.turnPreflightGen == gen }
	req, backend := call.req, call.backend
	a.mu.Lock()
	if !live() {
		maxDaily := a.costCeiling.MaxDailyUSD
		a.mu.Unlock()
		return a.preflightDailyDetached(call, maxDaily)
	}
	ceiling := a.costCeiling
	turnStart, turnStartSet := a.turnStartCost, a.turnStartCostSet
	turnTripped, dailyCut, halted := a.turnCeilingTripped, a.dailyPreflightCut, a.costCeilingExceeded
	a.mu.Unlock()
	if halted {
		return nil, context.Canceled
	}
	checkTurn := a.tracker != nil && ceiling.MaxTurnUSD > 0 && turnStartSet
	checkDaily := ceiling.MaxDailyUSD > 0
	if !checkTurn && !checkDaily {
		return nil, nil
	}
	if (checkTurn && turnTripped) || (checkDaily && dailyCut) {
		return nil, context.Canceled
	}

	modelName := a.preflightModelName(call)
	// Priced on the requesting model's backend, not a's: this check also
	// screens subagents' requests, and one on another provider bills there.
	price := a.priceOn(backend, modelName)
	if price.Unpriced {
		a.warnUnpricedOnce(modelName, backend)
		return nil, nil
	}
	// This agent's measured conversation describes only its own
	// requests; a subagent's carries its own context and settles into
	// the parent tracker as a side turn (#1203).
	isChild := a.preflightOwner != nil && call.owner != a.preflightOwner
	var history *usage.Tracker
	if !isChild {
		history = a.tracker
	}
	inputCost, err := estimateInputCost(req, modelName, history, nil, price)
	if err != nil {
		return nil, a.refuseUnestimablePreflight(gen, checkTurn, checkDaily, turnStart, ceiling, err)
	}
	refreshDaily := func() (dailyPreflightSnapshot, error) {
		if !checkDaily || a.dailySpendSource == nil {
			return dailyPreflightSnapshot{}, nil
		}
		// Snapshot the tracker's SetOnTurn completion watermark BEFORE
		// reading the external daily spend source (#1275):
		//   - turns with 0 < onTurnSeq <= wmBefore finished onTurn before
		//     the external query started and are already reflected in spent;
		//   - turns with onTurnSeq == 0 (in-flight onTurn) or
		//     onTurnSeq > wmBefore (completed concurrently or after the
		//     query) are added to upperBoundDaily only (never definiteDaily),
		//     so a committed-but-unmarked turn can disambiguate via re-query
		//     while an uncommitted seq == 0 turn stays in upperBoundDaily
		//     across all retries and still fails closed.
		var wmBefore uint64
		if a.tracker != nil {
			wmBefore = a.tracker.OnTurnWatermark()
		}
		spent, dailyErr := a.queryDailySpendForModelPreflight(call.ctx)
		if dailyErr != nil {
			return dailyPreflightSnapshot{}, dailyErr
		}
		return dailyPreflightSnapshot{spent: spent, wmBefore: wmBefore}, nil
	}
	dailySnap, err := refreshDaily()
	if err != nil {
		return nil, err
	}
	if a.testPreflightBeforeReserve != nil {
		a.testPreflightBeforeReserve()
	}
	return a.reserveOrRefusePreflight(call, gen, modelName, isChild, inputCost, dailySnap, refreshDaily, live)
}

func (a *Agent) queryDailySpendForModelPreflight(ctx context.Context) (float64, error) {
	if ctx != nil && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	spent, err := a.dailySpendUSD(ctx)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return 0, ctx.Err()
		}
		log.Printf("agent:%s daily cost ceiling check failed; refusing model call to fail closed: %v", a.logSessionSuffix(), err)
		return 0, fmt.Errorf("daily cost ceiling check failed (refusing model call to fail closed): %w", err)
	}
	return spent, nil
}

// preflightDailyDetached enforces MaxDailyUSD for a request whose spawning
// turn has already ended (for example, a background subagent running under
// contextWithoutCancel after the parent's turn completed, #1275). Unlike
// turn-scoped preflight it never touches the ended turn's reservation books,
// streak, Interrupt, or costCeilingExceeded latch; it simply refuses the
// request before sending when rolling 24h spend (or rolling spend plus
// estimated input cost) meets or exceeds the live daily ceiling.
func (a *Agent) preflightDailyDetached(call preflightCall, maxDaily float64) (preflightRelease, error) {
	if maxDaily <= 0 {
		return nil, nil
	}
	dailySpent, err := a.queryDailySpendForModelPreflight(call.ctx)
	if err != nil {
		return nil, err
	}
	liveMax := a.CostCeilingLimits().MaxDailyUSD
	if liveMax <= 0 {
		return nil, nil
	}
	if dailySpent >= liveMax {
		return nil, &costCeilingError{reason: refusalReason(dailySiblingCapReachedReason(dailySpent, liveMax))}
	}
	modelName := a.preflightModelName(call)
	price := a.priceOn(call.backend, modelName)
	if price.Unpriced {
		a.warnUnpricedOnce(modelName, call.backend)
		return nil, nil
	}
	inputCost, err := estimateInputCost(call.req, modelName, nil, nil, price)
	if err != nil {
		return nil, fmt.Errorf("daily cost ceiling cannot be estimated safely (refusing model call before sending): %w", err)
	}
	liveMax = a.CostCeilingLimits().MaxDailyUSD
	if liveMax > 0 && dailySpent+inputCost >= liveMax {
		return nil, &costCeilingError{
			reason: refusalReason(dailyPreflightProjectedReason(dailySpent, 0, 0, inputCost, dailySpent+inputCost, liveMax)),
		}
	}
	return nil, nil
}

// checkDailyDetached enforces MaxDailyUSD after a turn generation expired
// mid-preflight, when inputCost has already been estimated (#1275).
func (a *Agent) checkDailyDetached(ctx context.Context, inputCost float64) error {
	liveMax := a.CostCeilingLimits().MaxDailyUSD
	if liveMax <= 0 {
		return nil
	}
	dailySpent, err := a.queryDailySpendForModelPreflight(ctx)
	if err != nil {
		return err
	}
	liveMax = a.CostCeilingLimits().MaxDailyUSD
	if liveMax <= 0 {
		return nil
	}
	if dailySpent >= liveMax {
		return &costCeilingError{reason: refusalReason(dailySiblingCapReachedReason(dailySpent, liveMax))}
	}
	if dailySpent+inputCost >= liveMax {
		return &costCeilingError{
			reason: refusalReason(dailyPreflightProjectedReason(dailySpent, 0, 0, inputCost, dailySpent+inputCost, liveMax)),
		}
	}
	return nil
}

func (a *Agent) preflightModelName(call preflightCall) string {
	if call.req != nil && call.req.Model != "" {
		return call.req.Model
	}
	if call.model != "" {
		return call.model
	}
	return a.modelName
}

func (a *Agent) refuseUnestimablePreflight(gen uint64, checkTurn, checkDaily bool, turnStart float64, ceiling CostCeiling, err error) error {
	if checkTurn {
		turnCost := a.tracker.Totals().CostUSD - turnStart
		reason := fmt.Sprintf("per-turn cost ceiling cannot be estimated safely: %s. The request was refused before it was sent. "+turnCutNoNextTurn, err)
		if tripErr := a.tripCostCeilingBeforeRequest(gen, turnCost, 0, ceiling.MaxTurnUSD, reason); tripErr != nil {
			return tripErr
		}
		if !checkDaily {
			return nil
		}
	}
	// Under a daily ceiling (or after a turn-scoped refusal became stale while
	// MaxDailyUSD is armed), input-estimation failure is a per-request
	// fail-closed refusal — never latch a permanent daily cost-ceiling halt
	// when rolling spend has not exceeded the cap (#1275).
	return fmt.Errorf("daily cost ceiling cannot be estimated safely (refusing model call before sending): %w", err)
}

type dailyPreflightSnapshot struct {
	spent    float64
	wmBefore uint64
}

const maxDailyDisambiguateRetries = 3

func (a *Agent) dailySpendBoundsLocked(turns []usage.Turn, seqs []uint64, snap dailyPreflightSnapshot) (actualDaily, definiteDaily, upperBoundDaily float64) {
	if a.dailySpendSource == nil {
		localDaily := a.rollingDailyCostFromTurns(turns)
		return localDaily, localDaily, localDaily
	}
	nowFn := a.dailyClock
	if nowFn == nil {
		nowFn = time.Now
	}
	cutoff := nowFn().Add(-DailyCostWindow)
	actualDaily = snap.spent
	definiteDaily = snap.spent
	upperBoundDaily = snap.spent
	for i, tr := range turns {
		if tr.Unpriced || tr.CostUSD <= 0 {
			continue
		}
		if !tr.At.IsZero() && tr.At.Before(cutoff) {
			continue
		}
		var seq uint64
		if i < len(seqs) {
			seq = seqs[i]
		}
		if seq == 0 || seq > snap.wmBefore {
			// Either onTurn has not yet finished (seq == 0) or it completed
			// after wmBefore was captured (> wmBefore). Include only in
			// upperBoundDaily so already-committed turns disambiguate on
			// re-query without double-counting, while uncommitted seq == 0
			// turns remain in upperBoundDaily across all retries and fail
			// closed once disambiguation retries are exhausted (#1275).
			upperBoundDaily += tr.CostUSD
		}
	}
	return actualDaily, definiteDaily, upperBoundDaily
}

func (a *Agent) reserveOrRefusePreflight(
	call preflightCall,
	gen uint64,
	modelName string,
	isChild bool,
	inputCost float64,
	dailySnap dailyPreflightSnapshot,
	refreshDaily func() (dailyPreflightSnapshot, error),
	live func() bool,
) (preflightRelease, error) {
	disambiguateRetries := 0
	for {
		release, retry, disambiguate, err := a.tryReservePreflightOnce(
			call, gen, modelName, isChild, inputCost, dailySnap,
			disambiguateRetries < maxDailyDisambiguateRetries, live,
		)
		if disambiguate {
			disambiguateRetries++
		}
		if !retry {
			return release, err
		}
		// Refresh external shared spend outside a.mu before retrying admission
		// against a raised ceiling or to disambiguate concurrent local turns
		// that settled while the prior query was in flight (#1275).
		if refreshDaily != nil {
			var rerr error
			dailySnap, rerr = refreshDaily()
			if rerr != nil {
				return nil, rerr
			}
		}
	}
}

func (a *Agent) tryReservePreflightOnce(
	call preflightCall,
	gen uint64,
	modelName string,
	isChild bool,
	inputCost float64,
	dailySnap dailyPreflightSnapshot,
	allowDisambiguate bool,
	live func() bool,
) (preflightRelease, bool, bool, error) {
	a.mu.Lock()
	if !live() {
		maxDaily := a.costCeiling.MaxDailyUSD
		a.mu.Unlock()
		if maxDaily <= 0 {
			return nil, false, false, nil
		}
		return nil, false, false, a.checkDailyDetached(call.ctx, inputCost)
	}
	if a.costCeilingExceeded {
		a.mu.Unlock()
		return nil, false, false, context.Canceled
	}
	ceiling := a.costCeiling
	checkTurn := a.tracker != nil && ceiling.MaxTurnUSD > 0 && a.turnStartCostSet
	checkDaily := ceiling.MaxDailyUSD > 0
	if (checkTurn && a.turnCeilingTripped) || (checkDaily && a.dailyPreflightCut) {
		a.mu.Unlock()
		return nil, false, false, context.Canceled
	}
	if !checkTurn && !checkDaily {
		a.mu.Unlock()
		return nil, false, false, nil
	}
	// Snapshot tracker turns inside a.mu so the spend total and
	// turnPreflightEstimates are read as one consistent state with
	// billSubagentTurn's atomic AppendSideUsageDeferred + settle.
	// Lock order is strictly a.mu -> tracker.mu; tracker.All() never
	// runs callbacks or acquires any Agent lock (#1203).
	var turnCost, localDaily float64
	actualDaily := dailySnap.spent
	definiteDaily := dailySnap.spent
	effectiveDaily := dailySnap.spent
	billedHere := false
	var (
		turnCount  int
		onTurnSeqs []uint64
	)
	if a.tracker != nil {
		var turns []usage.Turn
		turns, onTurnSeqs = a.tracker.AllWithOnTurnSeq()
		turnCount = len(turns)
		billedHere = turnCount != a.lastDailyCheckTurns
		turnCost = trackerTurnCost(turns) - a.turnStartCost
		if turnCost < 0 {
			turnCost = 0
		}
		if checkDaily {
			localDaily = a.rollingDailyCostFromTurns(turns)
			actualDaily, definiteDaily, effectiveDaily = a.dailySpendBoundsLocked(turns, onTurnSeqs, dailySnap)
		}
		a.settlePreflightEstimates(trackerModelTurnCounts(turns))
	}
	pendingEstimate := 0.0
	for _, estimate := range a.turnPreflightEstimates {
		pendingEstimate += estimate.usd
	}
	reservedUSD := a.turnPreflightReservedUSD
	if checkTurn {
		projectedTurn := turnCost + pendingEstimate + reservedUSD + inputCost
		if projectedTurn >= ceiling.MaxTurnUSD {
			a.mu.Unlock()
			reason := fmt.Sprintf(
				"per-turn cost ceiling exceeded before the model call: current turn cost $%.4f plus $%.4f in unsettled input estimates, $%.4f reserved for concurrent calls, and $%.4f estimated input cost is $%.4f, ceiling is $%.4f. The request was refused; output tokens remain unknowable, so the bound is still a floor for output spend. "+turnCutNoNextTurn,
				turnCost, pendingEstimate, reservedUSD, inputCost, projectedTurn, ceiling.MaxTurnUSD,
			)
			err := a.tripCostCeilingBeforeRequest(gen, turnCost, inputCost, ceiling.MaxTurnUSD, reason)
			if err == nil && checkDaily {
				return nil, false, false, a.checkDailyDetached(call.ctx, inputCost)
			}
			return nil, false, false, err
		}
	}
	if checkDaily {
		projectedDaily := effectiveDaily + pendingEstimate + reservedUSD + inputCost
		definiteProjected := definiteDaily + pendingEstimate + reservedUSD + inputCost
		ownProjectedDaily := localDaily + pendingEstimate + reservedUSD + inputCost
		if projectedDaily >= ceiling.MaxDailyUSD {
			if allowDisambiguate && definiteProjected < ceiling.MaxDailyUSD {
				a.mu.Unlock()
				return nil, true, true, nil
			}
			a.mu.Unlock()
			retry, err := a.refuseDailyPreflight(call.ctx, gen, billedHere, actualDaily, effectiveDaily, pendingEstimate, reservedUSD, inputCost, projectedDaily, ownProjectedDaily, ceiling.MaxDailyUSD)
			return nil, retry, false, err
		}
		if a.tracker != nil {
			if a.dailySpendSource != nil {
				a.lastDailyCheckTurns = committedTurnsUpTo(onTurnSeqs, dailySnap.wmBefore)
			} else {
				a.lastDailyCheckTurns = turnCount
			}
		}
	}
	release, settle := a.reservePreflightEstimateLocked(call, modelName, isChild, inputCost, live)
	a.mu.Unlock()
	if settle != nil {
		call.registerSettler(settle)
	}
	return release, false, false, nil
}

// reservePreflightEstimateLocked records an in-flight preflight reservation
// under a.mu and returns the release closure plus (when the caller supplies
// per-request settlement for a.tracker) an explicit settle closure that runs
// the caller's tracker append (commit) and retires this request's estimate
// atomically under a.mu.
func (a *Agent) reservePreflightEstimateLocked(
	call preflightCall,
	modelName string,
	isChild bool,
	inputCost float64,
	live func() bool,
) (preflightRelease, func(commit func())) {
	key := preflightTurnKey{model: modelName, side: isChild}
	explicit := call.registerSettler != nil && call.settlerTracker == a.tracker
	var estID uint64
	if explicit {
		a.nextPreflightEstimateID++
		estID = a.nextPreflightEstimateID
	} else {
		if a.turnPreflightInFlight == nil {
			a.turnPreflightInFlight = make(map[preflightTurnKey]int)
		}
		a.turnPreflightInFlight[key]++
	}
	a.turnPreflightReservedUSD += inputCost
	reserved := true
	settled := false

	var settle func(commit func())
	if explicit {
		settle = func(commit func()) {
			a.mu.Lock()
			if commit != nil {
				commit()
			}
			if !settled && live() {
				settled = true
				if reserved {
					reserved = false
					a.subtractPreflightReservedLocked(inputCost)
				} else {
					a.removePreflightEstimateLocked(estID)
				}
			}
			a.mu.Unlock()
		}
	}

	var once sync.Once
	release := func(produced bool) {
		once.Do(func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			if !live() {
				return // the books it reserved in were reset with its turn
			}
			if reserved {
				reserved = false
				a.subtractPreflightReservedLocked(inputCost)
			}
			if !explicit && a.turnPreflightInFlight[key] > 0 {
				a.turnPreflightInFlight[key]--
			}
			// Kept only for a request whose usage is on its way to
			// the tracker; settlement retires it when that usage
			// lands. When a.tracker is nil nothing can retire estimates,
			// so do not accumulate unretirable entries.
			if produced && !settled && a.tracker != nil {
				a.turnPreflightEstimates = append(a.turnPreflightEstimates, costPreflightEstimate{
					id:       estID,
					model:    modelName,
					side:     isChild,
					usd:      inputCost,
					explicit: explicit,
				})
			}
		})
	}
	return release, settle
}

func (a *Agent) subtractPreflightReservedLocked(inputCost float64) {
	a.turnPreflightReservedUSD -= inputCost
	if a.turnPreflightReservedUSD < 0 {
		a.turnPreflightReservedUSD = 0
	}
}

func (a *Agent) removePreflightEstimateLocked(id uint64) {
	for i, est := range a.turnPreflightEstimates {
		if est.id == id {
			a.turnPreflightEstimates = append(a.turnPreflightEstimates[:i], a.turnPreflightEstimates[i+1:]...)
			return
		}
	}
}

func trackerTurnCost(turns []usage.Turn) float64 {
	var cost float64
	for _, turn := range turns {
		cost += turn.CostUSD
	}
	return cost
}

func trackerModelTurnCounts(turns []usage.Turn) map[preflightTurnKey]int {
	counts := make(map[preflightTurnKey]int)
	for _, turn := range turns {
		// Preflight estimates are tagged with the requested model
		// (before the response arrives), so count completed turns
		// under RequestedModel when the server echoed a different
		// served ModelVersion (#1548). Otherwise every call whose
		// ModelVersion differs from the requested alias would leave
		// its preflight estimate permanently unsettled.
		modelKey := turn.RequestedModel
		if modelKey == "" {
			modelKey = turn.Model
		}
		counts[preflightTurnKey{model: modelKey, side: turn.Side}]++
	}
	return counts
}

// settlePreflightEstimates drops estimates for completed model calls once
// their usage appears in the tracker. Explicit estimates (registered by
// subagent.go per request) are retired only by their own request's settler
// callback, never by tracker turn counts, so an unrelated concurrent side
// append on the same model cannot consume them. Non-explicit estimates match
// newest first against their (model, side) bucket (#1203).
func (a *Agent) settlePreflightEstimates(modelTurns map[preflightTurnKey]int) {
	remaining := make([]costPreflightEstimate, 0, len(a.turnPreflightEstimates))
	for i := len(a.turnPreflightEstimates) - 1; i >= 0; i-- {
		estimate := a.turnPreflightEstimates[i]
		if estimate.explicit {
			remaining = append(remaining, estimate)
			continue
		}
		key := preflightTurnKey{model: estimate.model, side: estimate.side}
		settled := modelTurns[key] - a.turnPreflightBaseTurns[key]
		if settled > a.turnPreflightSettled[key] {
			a.turnPreflightSettled[key]++
			continue
		}
		remaining = append(remaining, estimate)
	}
	for i, j := 0, len(remaining)-1; i < j; i, j = i+1, j-1 {
		remaining[i], remaining[j] = remaining[j], remaining[i]
	}
	a.turnPreflightEstimates = remaining
	a.advanceUnscreenedPreflightWatermark(modelTurns)
}

// advanceUnscreenedPreflightWatermark consumes settled turns in buckets with
// no pending non-explicit estimates and no in-flight screened call, preventing
// earlier unscreened calls (approver, subtask, digest, summarizer) from
// banking credit that could prematurely retire a later screened request's
// estimate. Keyed per preflightTurnKey so an open parent LLM iterator during
// ADK's handleFunctionCalls (side=false) does not block advancing child
// side-call buckets (side=true).
func (a *Agent) advanceUnscreenedPreflightWatermark(modelTurns map[preflightTurnKey]int) {
	hasPending := make(map[preflightTurnKey]bool, len(a.turnPreflightEstimates))
	for _, est := range a.turnPreflightEstimates {
		if !est.explicit {
			hasPending[preflightTurnKey{model: est.model, side: est.side}] = true
		}
	}
	for key, count := range modelTurns {
		if hasPending[key] || a.turnPreflightInFlight[key] > 0 {
			continue
		}
		if delta := count - a.turnPreflightBaseTurns[key]; delta > a.turnPreflightSettled[key] {
			a.turnPreflightSettled[key] = delta
		}
	}
}

// tripCostCeilingBeforeRequest trips the per-turn ceiling for a request
// refused before it was sent, for the preflight turn gen. A refusal whose
// turn ended first is no refusal at all: the request passes unscreened,
// like any other call from a turn that is over (nil error).
func (a *Agent) tripCostCeilingBeforeRequest(gen uint64, turnCost, inputCost, ceiling float64, reason string) error {
	if a.testPreflightBeforeTrip != nil {
		a.testPreflightBeforeTrip()
	}
	outcome := a.applyTurnSignal(turnSignal{
		kind:       signalCostCeilingPreflight,
		inTurn:     true,
		gen:        gen,
		turnCost:   turnCost,
		inputCost:  inputCost,
		ceilingUSD: ceiling,
		rawReason:  reason,
	})
	if outcome.stale {
		return nil
	}
	return context.Canceled
}

// refuseDailyPreflight rejects a model request whose projected rolling 24h
// spend would reach ceiling. When actual settled rolling spend has already
// reached ceiling AND this session billed a new turn since its last clean
// daily check (billedHere), it latches the durable daily cost-ceiling halt on
// this session. When another session pushed shared rolling spend over ceiling
// (!billedHere), or when actual rolling spend is still below ceiling and only
// the estimated input/reserved spend pushed projectedDaily over, it cuts only
// the active turn without latching a permanent session halt (#1275).
//
// Returns retry=true when the live ceiling changed concurrently (so the caller
// must re-check admission against the live ceiling and reserve inputCost if it
// now fits). When the preflight turn generation expired concurrently, still
// enforces the detached daily cap via checkDailyDetached without mutating the
// ended turn's state.
func (a *Agent) refuseDailyPreflight(ctx context.Context, gen uint64, billedHere bool, actualDaily, effectiveDaily, pendingEstimate, reservedUSD, inputCost, projectedDaily, ownProjectedDaily, ceiling float64) (bool, error) {
	if actualDaily >= ceiling {
		if billedHere {
			return a.tripDailyCostCeilingBeforeRequest(ctx, gen, actualDaily, inputCost, ceiling)
		}
		return a.cutDailySiblingBeforeRequest(ctx, gen, actualDaily, inputCost, ceiling)
	}
	return a.cutDailyPreflightBeforeRequest(ctx, gen, effectiveDaily, pendingEstimate, reservedUSD, inputCost, projectedDaily, ownProjectedDaily, ceiling)
}

func (a *Agent) cutDailySiblingBeforeRequest(ctx context.Context, gen uint64, dailyCost, inputCost, ceiling float64) (bool, error) {
	if a.testPreflightBeforeTrip != nil {
		a.testPreflightBeforeTrip()
	}
	outcome := a.applyTurnSignal(turnSignal{
		kind:       signalCostCeilingDailySibling,
		inTurn:     true,
		gen:        gen,
		dailyCost:  dailyCost,
		inputCost:  inputCost,
		ceilingUSD: ceiling,
	})
	if outcome.ceilingChanged {
		return true, nil
	}
	if outcome.stale {
		return false, a.checkDailyDetached(ctx, inputCost)
	}
	return false, context.Canceled
}

func (a *Agent) tripDailyCostCeilingBeforeRequest(ctx context.Context, gen uint64, dailyCost, inputCost, ceiling float64) (bool, error) {
	if a.testPreflightBeforeTrip != nil {
		a.testPreflightBeforeTrip()
	}
	outcome := a.applyTurnSignal(turnSignal{
		kind:               signalCostCeilingDaily,
		inTurn:             true,
		gen:                gen,
		dailyCost:          dailyCost,
		inputCost:          inputCost,
		ceilingUSD:         ceiling,
		preflightBeforeReq: true,
	})
	if outcome.ceilingChanged {
		return true, nil
	}
	if outcome.stale {
		return false, a.checkDailyDetached(ctx, inputCost)
	}
	return false, context.Canceled
}

func (a *Agent) cutDailyPreflightBeforeRequest(ctx context.Context, gen uint64, dailyCost, pendingEstimate, reservedUSD, inputCost, projectedDaily, ownProjectedDaily, ceiling float64) (bool, error) {
	if a.testPreflightBeforeTrip != nil {
		a.testPreflightBeforeTrip()
	}
	outcome := a.applyTurnSignal(turnSignal{
		kind:            signalCostCeilingDailyPreflight,
		inTurn:          true,
		gen:             gen,
		dailyCost:       dailyCost,
		pendingUSD:      pendingEstimate,
		reservedUSD:     reservedUSD,
		inputCost:       inputCost,
		projectedUSD:    projectedDaily,
		ownProjectedUSD: ownProjectedDaily,
		ceilingUSD:      ceiling,
	})
	if outcome.ceilingChanged {
		return true, nil
	}
	if outcome.stale {
		return false, a.checkDailyDetached(ctx, inputCost)
	}
	return false, context.Canceled
}

// costCeilingReached reports whether a configured ceiling is already
// met: the session halted, this turn already tripped, or the spend at
// or over any configured bound. It decides nothing and trips nothing;
// the auto-mode approver asks it so it does not spend on a judgement
// once the money is gone (#1175 decision 8, #1275). Fails closed if the
// daily spend source returns an error.
func (a *Agent) costCeilingReached() bool {
	if a == nil || (a.tracker == nil && a.dailySpendSource == nil) {
		return false
	}
	a.mu.Lock()
	ceiling := a.costCeiling
	exceeded, turnTripped := a.costCeilingExceeded, a.turnCeilingTripped
	turnStart, turnStartSet := a.turnStartCost, a.turnStartCostSet
	a.mu.Unlock()
	if exceeded || turnTripped {
		return true
	}
	if !ceiling.active() {
		return false
	}
	if a.tracker != nil {
		spent := a.tracker.Totals().CostUSD
		if ceiling.MaxSessionUSD > 0 && spent >= ceiling.MaxSessionUSD {
			return true
		}
		if ceiling.MaxTurnUSD > 0 && turnStartSet && spent-turnStart >= ceiling.MaxTurnUSD {
			return true
		}
	}
	if ceiling.MaxDailyUSD > 0 {
		dailySpent, err := a.dailySpendUSD(context.Background())
		if err != nil || dailySpent >= ceiling.MaxDailyUSD {
			return true
		}
	}
	return false
}

// snapshotTurnStartCost captures the current session cost so the
// post-turn hook can compute the delta (turn cost). Called from
// Agent.Run at turn start, before the model is invoked. No-op when
// no ceiling is configured (avoid touching the tracker's mutex when
// we'd ignore the value anyway).
//
// It also rolls the per-turn ceiling bookkeeping over to the new turn
// (#1049), and the placement is load-bearing. Run calls this AFTER the
// settle-time enforcement pass, which is where a harness-driven
// deployment's previous turn is finally judged (#362) — so by the time
// this runs, turnCeilingTripped is the finished turn's verdict, not a
// half-formed one. A turn that ended inside its bound clears the
// streak; a turn that tripped leaves it standing for this turn to add
// to.
func (a *Agent) snapshotTurnStartCost() {
	a.snapshotTurnStartCostWithDailyChecked(false)
}

func (a *Agent) snapshotTurnStartCostWithDailyChecked(dailyPreflightChecked bool) {
	if a == nil || (a.tracker == nil && a.dailySpendSource == nil) || !a.CostCeilingLimits().active() {
		return
	}
	a.mu.Lock()
	if a.tracker != nil {
		turns, seqs := a.tracker.AllWithOnTurnSeq()
		a.turnStartCost = trackerTurnCost(turns)
		a.turnPreflightBaseTurns = trackerModelTurnCounts(turns)
		if !dailyPreflightChecked {
			if a.dailySpendSource != nil {
				// Exclude turns whose SetOnTurn store write is still in flight
				// (seq == 0) so a concurrent side turn appended right before
				// turn start cannot evade durable halt latching (#1275).
				committed := 0
				for _, seq := range seqs {
					if seq > 0 {
						committed++
					}
				}
				a.lastDailyCheckTurns = committed
			} else {
				a.lastDailyCheckTurns = len(turns)
			}
		}
	} else {
		a.turnStartCost = 0
		a.turnPreflightBaseTurns = make(map[preflightTurnKey]int)
		a.lastDailyCheckTurns = 0
	}
	a.turnStartCostSet = true
	a.turnPreflightReservedUSD = 0
	a.turnPreflightInFlight = make(map[preflightTurnKey]int)
	a.turnPreflightEstimates = nil
	a.turnPreflightSettled = make(map[preflightTurnKey]int)
	if !a.turnCeilingTripped && !a.dailyStreakIncremented {
		a.turnCeilingStreak = 0
	}
	a.turnCeilingTripped = false
	a.dailyPreflightCut = false
	a.dailyStreakIncremented = false
	a.mu.Unlock()
}

// preflightCostCeiling returns a non-nil costCeilingError when a
// previous turn tripped the ceiling and the operator hasn't reset
// it, or when the process-wide rolling 24h daily ceiling is already
// met or exceeded (#1275). Called at the very top of Run, before any
// tracker writes or model calls — the refusal is structural, not driven
// by a fresh attempt that might also fail.
//
// Leads with the refusal rather than repeating the trip verbatim —
// see preflightWatchdog for why (#1040). Same defect on this arm: the
// spend line is identical whether the ceiling just tripped or tripped
// an hour ago, so a log cannot tell one incident from N.
func (a *Agent) preflightCostCeiling() error {
	_, err := a.preflightCostCeilingWithContext(context.Background())
	return err
}

func (a *Agent) preflightCostCeilingWithContext(ctx context.Context) (bool, error) {
	if a == nil {
		return false, nil
	}
	a.mu.Lock()
	exceeded, reason := a.costCeilingExceeded, a.costCeilingReason
	maxDaily := a.costCeiling.MaxDailyUSD
	a.mu.Unlock()
	if exceeded {
		return false, &costCeilingError{reason: refusalReason(reason)}
	}
	if maxDaily <= 0 {
		return false, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	var wmBefore uint64
	if a.tracker != nil && a.dailySpendSource != nil {
		wmBefore = a.tracker.OnTurnWatermark()
	}
	dailySpent, err := a.dailySpendUSD(ctx)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return false, ctx.Err()
		}
		log.Printf("agent:%s daily cost ceiling check failed; refusing turn to fail closed: %v", a.logSessionSuffix(), err)
		return false, fmt.Errorf("daily cost ceiling check failed (refusing turn to fail closed): %w", err)
	}
	if dailySpent >= maxDaily {
		return false, &costCeilingError{reason: refusalReason(dailySiblingCapReachedReason(dailySpent, maxDaily))}
	}
	if a.tracker != nil && a.dailySpendSource != nil {
		_, seqs := a.tracker.AllWithOnTurnSeq()
		committed := committedTurnsUpTo(seqs, wmBefore)
		a.mu.Lock()
		a.lastDailyCheckTurns = committed
		a.mu.Unlock()
		return true, nil
	}
	return false, nil
}
