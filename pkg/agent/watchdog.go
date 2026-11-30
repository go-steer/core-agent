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

// Agent-side wiring for the behavioral watchdog (pkg/watchdog).
// The watchdog itself is concern-free of the agent's internals;
// this file is the bridge that extracts tool-call observations
// from session events as they stream and surfaces alerts via the
// post-turn hook. See pkg/watchdog/watchdog.go for the package
// docstring and the failure modes / v1 scoping.

package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/adk/v2/session"

	"github.com/go-steer/core-agent/v3/pkg/agent/internal/toolcalls"
	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/watchdog"
)

// WithWatchdog wires a behavioral watchdog. The agent calls
// w.ObserveToolCall as tool calls stream by, and w.Check from the
// post-turn hook. Returned alerts are passed to onAlert if non-nil;
// when onAlert is nil the alerts are collected and discarded each
// turn (useful for tests, or for hosts that read the watchdog's
// own state via a side channel).
//
// Composable with everything else: pass alongside WithCompactor /
// WithCheckpointer / WithCostCeiling / etc. The watchdog runs in
// the same post-turn hook the others use.
func WithWatchdog(w watchdog.Watchdog, onAlert func(watchdog.Alert)) Option {
	return func(o *options) {
		o.watchdog = w
		o.onWatchdogAlert = onAlert
	}
}

// WithWatchdogEnforce promotes the watchdog from observe-only ("warn"
// mode) to a kill switch ("enforce" mode, #623). When set, a Critical
// alert (today: the repeated-tool-call runaway signal) trips the agent:
// it emits a watchdog turn-error and refuses subsequent turns until the
// operator calls ResetWatchdog — the same halt contract as the cost
// ceiling. No-op unless a watchdog is also wired via WithWatchdog. Warn-
// mode alerts (non-Critical) never halt, even under enforce.
func WithWatchdogEnforce() Option {
	return func(o *options) {
		o.watchdogEnforce = true
	}
}

// WithWatchdogFeedback routes watchdog alerts back into the model's
// next-turn context ("feedback" mode, #159): after a turn that tripped
// a signal, the next Run prepends a "[watchdog]" block carrying each
// alert's model-facing Guidance to the prompt.
//
// The warn-mode surface it extends reaches an operator — who, on an
// unattended daemon, is not there, and who even at a terminal can only
// interrupt a turn already in flight. The party that can stop making
// the looping call is the model, and it never learned it was looping.
//
// Implied by WithWatchdogEnforce, which is deliberate rather than
// incidental: an enforce-mode halt is cleared by an operator reset,
// and a reset resumes a model whose context still ends in the loop it
// was halted for. Without the injected observation, the very next turn
// re-issues the same call and re-trips — the reset would be a treadmill.
//
// No-op unless a watchdog is also wired via WithWatchdog.
func WithWatchdogFeedback() Option {
	return func(o *options) {
		o.watchdogFeedback = true
	}
}

// maxPendingWatchdogFeedback caps the queue of alerts awaiting
// injection. The queue drains on every Run, so it only grows when a
// host observes turns without starting new ones; a bound keeps that
// case from turning into an ever-growing prompt prefix. Oldest are
// dropped: the newest observation describes the behavior the model is
// about to repeat.
const maxPendingWatchdogFeedback = 4

// watchdogError is returned by Agent.Run when a prior turn tripped the
// watchdog under enforce mode and the operator hasn't reset it. Mirrors
// costCeilingError: a distinct type so hosts can classify "operator must
// reset" apart from retryable failures.
type watchdogError struct {
	reason string
}

func (e *watchdogError) Error() string { return e.reason }

// AsTurnError reports a watchdog refusal as the watchdog kind rather
// than letting the substring classifier guess from the reason. Mirrors
// costCeilingError.AsTurnError and exists for the same reason (#818):
// the reason text matches none of the classifier's needles, so a
// refused turn recorded `error.type: unknown` — and the watchdog case
// is worse than the ceiling's, because the reason embeds arbitrary
// trigger prose, which made the recorded kind a lottery over whatever
// a runaway happened to be looping on.
// Nil-receiver safe for the same reason as costCeilingError's.
func (e *watchdogError) AsTurnError() wire.TurnError {
	if e == nil {
		return watchdogTurnError("")
	}
	return watchdogTurnError(e.reason)
}

// watchdogTurnError is the one construction site for the watchdog
// payload — shared by the trip emit and the refusal classification
// above so the two cannot drift apart.
func watchdogTurnError(reason string) wire.TurnError {
	return wire.TurnError{
		Kind:      wire.TurnErrorWatchdog,
		Code:      "watchdog",
		Message:   reason,
		Retryable: false, // operator must reset, not the host
	}
}

var _ wire.SelfClassifyingError = (*watchdogError)(nil)

// IsWatchdogTripped reports whether err was returned by Run because a
// prior turn tripped the behavioral watchdog under --watchdog=enforce.
// Hosts use this to distinguish "operator must reset the watchdog" from
// other Run errors that may warrant retry.
func IsWatchdogTripped(err error) bool {
	_, ok := err.(*watchdogError)
	return ok
}

// observeToolCallsForWatchdog walks ev's content parts and feeds
// any function-call parts to the wired watchdog.
//
// Partial events are skipped, and that is what keeps the aggregator's
// re-emission (#363) out of the count without a content key (#915).
// In streaming mode ADK yields one event per chunk with Partial set,
// then one aggregated event with it clear, and the aggregated event
// carries every part of the model call — so a call reaches the
// watchdog exactly once, on the same event ADK itself executes the
// tool from (base_flow: `if resp.Partial { continue }` guards
// handleFunctionCalls). Counting what the runtime runs is the whole
// definition the loop detectors want. It is also what the rest of the
// tree already does with partials: subagent.go, autonomous.go,
// compactor.go and the TUI adapter all gate on ev.Partial.
//
// seen then only has to guard a genuine duplicate emission of the
// same part at non-partial level, so calls dedup on ID alone and an
// ID-LESS call is observed unconditionally — the same reversal #907
// made on the response side, for the same reason: a name+args key
// cannot tell "the same part twice" from "the same call twice", and
// the second is precisely the runaway signal. `repeated-tool-call`
// (5 consecutive identical calls), `alternating-tool-cycle` and
// `dominant-tool-call` all count repetition WITHIN a Run, which is
// the window `seen` spans — it is allocated once per Run, not per
// model turn (agent.go), so a key that collapses repeats inside it
// silences the detectors outright.
//
// Note that ADK does synthesize IDs for providers that omit them
// (finalizeModelResponseEvent → utils.PopulateClientFunctionCallID,
// an `adk-`-prefixed UUID stamped on the part before the event is
// yielded), so ID-less calls are the exception here rather than the
// Gemini norm. That synthesis is also why the partial filter is
// needed and ID dedup alone is not: when the aggregator rebuilds a
// part from streamed PartialArgs instead of forwarding the chunk's
// own pointer, the chunk and the aggregate are two distinct parts and
// get two distinct synthesized IDs. Each real call then arrives twice
// under different args — once with the chunk's empty args, once
// complete — which cannot reach five consecutive identical calls and
// reads to the cycle detector as an a→b→a→b alternation that the
// model never made.
//
// Args are JSON-serialized so the watchdog's literal-string-compare
// detector has stable input — Go's map iteration order would
// otherwise make logically-identical calls compare unequal.
// Best-effort: if a part's args don't JSON-marshal cleanly we
// fall back to a recognizable placeholder; the alternative would
// be skipping the observation entirely, which silently weakens
// the signal. Better to compare on the placeholder than miss
// observations.
func (a *Agent) observeToolCallsForWatchdog(ev *session.Event, seen map[string]struct{}) bool {
	if a.watchdog == nil || ev == nil || ev.Content == nil || ev.Partial {
		return false
	}
	observed := false
	for _, p := range ev.Content.Parts {
		if p == nil || p.FunctionCall == nil {
			continue
		}
		args := serializeArgsForWatchdog(p.FunctionCall.Args)
		if id := p.FunctionCall.ID; id != "" {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
		}
		observed = true
		a.watchdog.ObserveToolCall(watchdog.ToolCall{
			Name: p.FunctionCall.Name,
			Args: args,
		})
	}
	return observed
}

// observeTurnStartForWatchdog tells the watchdog a turn is beginning,
// for the signals that scope their evidence to one (#655). Called from
// Run once the preflights have passed, so a refused turn is not a
// boundary. A watchdog that does not implement watchdog.TurnObserver —
// including every one written before this existed — is left alone.
//
// It also rolls the turn-scoped trip bookkeeping over to the new turn
// (#1090), the way snapshotTurnStartCost does for the per-turn cost
// ceiling. Sitting after the preflights is what makes the streak mean
// what it says: a refused turn never ran, so it neither clears the
// streak nor is one of the turns counted into it.
func (a *Agent) observeTurnStartForWatchdog() {
	if a == nil {
		return
	}
	a.mu.Lock()
	w := a.watchdog
	// A turn that ended without a cut clears the streak; a turn that was
	// cut leaves it standing for this turn to add to.
	if !a.watchdogTurnCut {
		a.watchdogTurnCutStreak = 0
	}
	a.watchdogTurnCut = false
	a.mu.Unlock()

	a.watchdogSpendMu.Lock()
	a.watchdogTurnMadeProgress = false
	if to, ok := w.(watchdog.TurnObserver); ok {
		to.ObserveTurnStart()
	}
	// Anchor the spend-without-progress baseline at every turn/wake boundary
	// (including Turn 1 of a resumed session and post-reset turns) BEFORE any
	// model calls of this turn run, so quiet periodic wakes and historical
	// restored spend start from the current watermark rather than $0 (#713).
	a.anchorWatchdogSpendLocked(w)
	a.watchdogSpendMu.Unlock()
}

func (a *Agent) nonSideTurnCount() int {
	if a == nil || a.tracker == nil {
		return 0
	}
	n := 0
	for _, t := range a.tracker.All() {
		if !t.Side {
			n++
		}
	}
	return n
}

// anchorWatchdogSpendLocked atomically snapshots tracker totals and delivers a
// Baseline SpendObservation before marking watchdogSpendSeeded=true. Caller
// MUST hold a.watchdogSpendMu.
func (a *Agent) anchorWatchdogSpendLocked(w watchdog.Watchdog) {
	if a.tracker == nil {
		return
	}
	so, ok := w.(watchdog.SpendObserver)
	if !ok {
		return
	}
	totals := a.tracker.Totals()
	so.ObserveSpend(watchdog.SpendObservation{
		SessionCostUSD: totals.CostUSD,
		Turns:          totals.Turns,
		Baseline:       true,
	})
	a.watchdogLastCostUSD = totals.CostUSD
	a.watchdogLastTurns = totals.Turns
	a.watchdogLastNonSideTurns = a.nonSideTurnCount()
	a.watchdogSpendSeeded = true
}

// observeSpendForWatchdog feeds updated cumulative spend and billed model
// turn totals to the wired watchdog when it implements watchdog.SpendObserver
// (#713). Returns true when totals changed since the last observation so
// Run's event tap can trigger in-turn enforcement only on real spend updates.
//
// Serialized with ResetWatchdog / resetWatchdogSignals / turn boundaries via
// a.watchdogSpendMu so a concurrent reset cannot zero the signal baseline
// between checking watchdogSpendSeeded and delivering ObserveSpend.
func (a *Agent) observeSpendForWatchdog() bool {
	if a == nil || a.tracker == nil {
		return false
	}
	a.watchdogSpendMu.Lock()
	defer a.watchdogSpendMu.Unlock()
	if !a.watchdogSpendSeeded {
		return false
	}
	a.mu.Lock()
	w := a.watchdog
	a.mu.Unlock()

	so, ok := w.(watchdog.SpendObserver)
	if !ok {
		return false
	}
	totals := a.tracker.Totals()
	if totals.Turns == a.watchdogLastTurns && totals.CostUSD == a.watchdogLastCostUSD {
		return false
	}
	a.watchdogLastCostUSD = totals.CostUSD
	a.watchdogLastTurns = totals.Turns
	a.watchdogLastNonSideTurns = a.nonSideTurnCount()
	so.ObserveSpend(watchdog.SpendObservation{
		SessionCostUSD: totals.CostUSD,
		Turns:          totals.Turns,
	})
	return true
}

// rebaselineWatchdogSpend anchors the spend observer's progress baseline to
// the usage tracker's current totals without evaluating thresholds (#713).
// Used for delegated subagent progress (synchronous and background), which
// absorbs the completed milestone without setting watchdogTurnMadeProgress
// so an idle background subagent cannot suppress settle-time checks for the
// parent's finished turn.
func (a *Agent) rebaselineWatchdogSpend() {
	a.rebaselineWatchdogSpendMarked(false)
}

func (a *Agent) rebaselineWatchdogSpendMarked(markTurnProgress bool) {
	if a == nil || a.tracker == nil {
		return
	}
	a.watchdogSpendMu.Lock()
	defer a.watchdogSpendMu.Unlock()
	if !a.watchdogSpendSeeded {
		return
	}
	if markTurnProgress {
		a.watchdogTurnMadeProgress = true
	}
	a.mu.Lock()
	w := a.watchdog
	a.mu.Unlock()
	a.anchorWatchdogSpendLocked(w)
}

// clearWatchdogTurnProgress clears the per-turn progress marker whenever a
// non-progress tool result lands after an earlier progress call (#713), so a
// harness-billed turn that writes early and then spins read-only is still
// evaluated at settle time.
func (a *Agent) clearWatchdogTurnProgress() {
	if a == nil {
		return
	}
	a.watchdogSpendMu.Lock()
	a.watchdogTurnMadeProgress = false
	a.watchdogSpendMu.Unlock()
}

type parentProgressHookKey struct{}

// withParentProgressHook attaches a callback notified whenever a delegated
// subagent running under ctx performs a substantive progress tool call (#713).
// Composes with any outer hook already present on ctx so nested delegations
// (grandchild -> child -> parent) re-baseline every ancestor sharing spend.
func withParentProgressHook(ctx context.Context, fn func()) context.Context {
	if fn == nil {
		return ctx
	}
	prev, _ := ctx.Value(parentProgressHookKey{}).(func())
	if prev == nil {
		return context.WithValue(ctx, parentProgressHookKey{}, fn)
	}
	return context.WithValue(ctx, parentProgressHookKey{}, func() {
		prev()
		fn()
	})
}

func notifyParentProgress(ctx context.Context) {
	if ctx == nil {
		return
	}
	if fn, ok := ctx.Value(parentProgressHookKey{}).(func()); ok && fn != nil {
		fn()
	}
}

// isDelegatedReturnTool reports whether name is a subagent loop-termination
// tool (kept in sync with pkg/agent/background's subagentReturnToolAliases).
// Completing a read-only subagent with one of these return signals must NOT
// clear the parent's spend-without-progress window (#713).
func isDelegatedReturnTool(name string) bool {
	switch name {
	case FinishTaskToolName, "return_result", "report_done", "report_completed", "mark_task_done":
		return true
	}
	return false
}

// eventHasDelegatedProgress reports whether ev carries a substantive progress
// tool result from a delegated subagent (#713). Delegated loop-termination
// tools (finish_task, return_result, report_done, report_completed,
// mark_task_done) are excluded so a purely read-only subagent returning text
// after spinning does not clear the parent's no-progress spend window, while
// real file edits, VCS writes, alerts, fresh plans, or explicit boolean
// "progress": true tool responses do.
func eventHasDelegatedProgress(ev *session.Event) bool {
	if ev == nil || ev.Content == nil {
		return false
	}
	for _, p := range ev.Content.Parts {
		if p == nil || p.FunctionResponse == nil {
			continue
		}
		name := p.FunctionResponse.Name
		if isDelegatedReturnTool(name) {
			continue
		}
		tr := watchdog.ToolResult{
			Name:            name,
			Error:           toolResponseError(p.FunctionResponse.Response),
			NoOp:            toolResponseNoOp(p.FunctionResponse.Response),
			UpdatedArtifact: toolResponseUpdatedArtifact(p.FunctionResponse.Response),
			Progress:        toolResponseProgress(p.FunctionResponse.Response),
		}
		if watchdog.IsProgressResult(tr) {
			return true
		}
	}
	return false
}

// ObserveDelegatedEvent inspects an event emitted by a delegated background
// subagent sharing this agent's usage tracker (#713). When the subagent
// completes a substantive progress tool call (e.g. write_file, edit_file,
// delete_file removal, alert, vcs_commit, or boolean "progress": true), the
// parent's spend-without-progress baseline re-anchors to current totals so
// productive delegating orchestrators do not trip spurious no-progress alerts,
// while wandering read-only subagents remain caught.
func (a *Agent) ObserveDelegatedEvent(ev *session.Event) {
	if a == nil || !eventHasDelegatedProgress(ev) {
		return
	}
	a.rebaselineWatchdogSpend()
}

// settleWatchdogSpend is the pre-turn settle pass mirroring
// settle-cost-ceiling (#362, #713). In harness-driven deployments the
// harness commits the just-finished turn's main-model spend after Run's
// post-turn cleanup; observing and draining here (before turn-boundary
// re-anchors the next turn, and only when a prior turn already seeded a
// baseline) ensures both early warnings and opt-in no-progress breaches
// surface before the next turn starts.
//
// Passing haltedTurn=false matches settle-cost-ceiling: no turn is in
// flight so Interrupt() is not called and guardrail-trip reports
// halted_turn=false, while a turn-scoped Critical breach still counts
// once toward maxConsecutiveWatchdogTurnCuts so a re-driven harness loop
// that keeps crossing max_cost_usd escalates to a session halt on turn 3.
// A turn already cut in-turn or post-turn cannot double-count here
// because reduceWatchdogTurn both sets watchdogTurnCut=true and scrubs
// watchdogSpendSeeded=false.
func (a *Agent) settleWatchdogSpend() {
	if a == nil || a.tracker == nil {
		return
	}
	a.watchdogSpendMu.Lock()
	seeded := a.watchdogSpendSeeded
	madeProgress := a.watchdogTurnMadeProgress
	lastNonSide := a.watchdogLastNonSideTurns
	a.watchdogSpendMu.Unlock()
	if !seeded || madeProgress {
		// Either no turn has seeded a baseline yet, or the prior turn ended
		// on a substantive progress tool call without subsequent non-progress
		// tool work; late harness spend from that turn is absorbed cleanly
		// when turn-boundary re-anchors the next turn (#713).
		return
	}
	// Only settle when the harness appended new main-model (non-side) spend
	// after Run exited. Side-only spend billed by idle background subagents
	// between turns is bounded by per-subagent budgets and must not cause a
	// phantom turn cut for a turn that never ran (#713).
	if a.nonSideTurnCount() <= lastNonSide {
		return
	}
	if a.observeSpendForWatchdog() {
		a.drainWatchdogAlerts(false)
	}
}

// observeAssistantTextForWatchdog feeds the model's own output to the
// wired watchdog, when it implements the optional
// watchdog.AssistantTextObserver extension (#655). A watchdog that only
// reads calls and results is left alone.
//
// Three filters decide what counts as the model saying something, and
// each is the difference between this signal measuring silence and it
// measuring nothing:
//
// Partial events are skipped, for the reason the call tap skips them —
// in streaming mode ADK emits one event per chunk plus an aggregated
// event carrying every part, so a sentence would otherwise arrive once
// per token. Here that would not merely overcount, it would make the
// signal unfireable: a streaming turn emits text deltas constantly, and
// each one would clear the run.
//
// Author must be this agent. A session's event stream carries the
// user's turns, injected inbox messages and (under --watchdog=feedback)
// our own guidance block, all of them text parts on events that are not
// the model's. Counting those would mean an agent grinding away in
// silence gets its run cleared every time somebody talks TO it, which
// is the opposite of the thing being measured. The comparison is
// against a.agentName because that is what the llmagent is constructed
// with, and therefore the Author ADK stamps on the events this agent's
// own flow produces.
//
// Thought parts are skipped. The question is whether anyone has been
// told anything, and a reasoning trace the operator never sees is not
// an answer to it. Providers that do not mark their reasoning are
// indistinguishable from ones with none, and the signal is a warning,
// so the failure direction is a run cleared early — quieter, not louder.
func (a *Agent) observeAssistantTextForWatchdog(ev *session.Event) bool {
	if a == nil || ev == nil || ev.Content == nil || ev.Partial {
		return false
	}
	obs, ok := a.watchdog.(watchdog.AssistantTextObserver)
	if !ok {
		return false
	}
	if ev.Author != a.agentName {
		return false
	}
	observed := false
	for _, p := range ev.Content.Parts {
		if p == nil || p.Thought || strings.TrimSpace(p.Text) == "" {
			continue
		}
		observed = true
		obs.ObserveAssistantText(p.Text)
	}
	if observed {
		a.dropTextClearedFeedback()
	}
	return observed
}

// dropTextClearedFeedback removes queued model-facing observations that
// the model's own words have just made false (#1166). Under enforce the
// in-turn drain queues an alert the moment it trips, and the queue is
// only read when the NEXT turn starts. In a turn that runs for hours,
// tools-without-text would otherwise reach the model long after it had
// started talking again, telling it that it had said nothing. The
// operator log already has the alert, so only the model-facing half is
// dropped.
func (a *Agent) dropTextClearedFeedback() {
	a.mu.Lock()
	defer a.mu.Unlock()
	var kept []watchdog.Alert
	for _, al := range a.watchdogPending {
		if !al.ClearsOnText {
			kept = append(kept, al)
		}
	}
	a.watchdogPending = kept
}

// observeToolResultsForWatchdog walks ev's content parts and feeds any
// function-response parts to the wired watchdog, when it implements
// the optional watchdog.ToolResultObserver extension (#639). A
// watchdog that only counts calls is left alone.
//
// Success vs failure follows ADK's convention (base_flow.go): a tool
// error is a reserved "error" key inside FunctionResponse.Response.
// Flattening it here means the watchdog never has to know a provider's
// response shape, and one place decides what "failed" means.
//
// Shares the per-Run dedup set with call observation, under a
// distinct key prefix, so a re-emitted FunctionResponse cannot trip a
// streak signal at half its threshold.
//
// A response with NO ID is observed unconditionally, and that is a
// deliberate reversal of what this function used to do (#907). It
// previously fell back to name+error, on the reasoning that
// undercounting is the safe direction to be wrong in. It is not: since
// a rejection is not an error, thirteen consecutive "already recorded
// for this turn" no-ops all hashed to one key and arrived at the
// watchdog as a single observation. The runaway this file exists to
// see is one that repeats WITHIN a Run, so a key that collapses
// repeats within a Run cannot see it.
//
// #907 argued that from "ADK never synthesizes call IDs, so on every
// Gemini deployment EVERY response takes the fallback". That premise
// is wrong and is corrected here (#915): finalizeModelResponseEvent
// calls utils.PopulateClientFunctionCallID, which stamps an
// `adk-`-prefixed UUID on every ID-less call before the event is
// yielded, and handleFunctionCalls copies that ID onto the response.
// The empty-ID shape is real in REPLAYED histories — the ID is
// stripped again on the way back to the model — but not on the live
// event stream this tap reads. The fix stands on its own reasoning:
// an ID-less part is a part nothing can tell apart from a genuine
// repeat, and a repeat is the signal.
//
// Dropping the fallback is safe because the duplication it guarded
// against is a FunctionCall phenomenon, not a FunctionResponse one:
// responses are emitted once, by handleFunctionCalls, and never go
// through the streaming aggregator that re-emits an intermediate
// aggregate plus a final (pkg/runner/events.go says the same, and
// dedups them only symmetrically-in-case). Responses that DO carry an
// ID keep exact ID dedup, so if a future ADK change starts re-emitting
// them, the path where that is detectable is still guarded. Counting
// ID-less parts positionally also matches how history_pairing.go
// handles the identical empty-ID Gemini shape (#367).
func (a *Agent) observeToolResultsForWatchdog(ev *session.Event, seen map[string]struct{}) bool {
	if ev == nil || ev.Content == nil {
		return false
	}
	obs, ok := a.watchdog.(watchdog.ToolResultObserver)
	if !ok {
		return false
	}
	observed := false
	batchProgress := false
	for _, p := range ev.Content.Parts {
		if p == nil || p.FunctionResponse == nil {
			continue
		}
		errText := toolResponseError(p.FunctionResponse.Response)
		if id := p.FunctionResponse.ID; id != "" {
			key := "result\x00" + id
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
		}
		observed = true
		tr := watchdog.ToolResult{
			Name:            p.FunctionResponse.Name,
			Error:           errText,
			NoOp:            toolResponseNoOp(p.FunctionResponse.Response),
			Digest:          toolResponseDigest(p.FunctionResponse.Response),
			UpdatedArtifact: toolResponseUpdatedArtifact(p.FunctionResponse.Response),
			Progress:        toolResponseProgress(p.FunctionResponse.Response),
		}
		obs.ObserveToolResult(tr)
		if watchdog.IsProgressResult(tr) {
			batchProgress = true
		}
	}
	// Evaluate turn progress at the batch (event) boundary rather than
	// per-part so a parallel [write_file, read_file] tool-response batch
	// does not clear watchdogTurnMadeProgress set by an earlier sibling
	// in the same concurrent batch (#713).
	if observed {
		if batchProgress {
			a.rebaselineWatchdogSpendMarked(true)
		} else {
			a.clearWatchdogTurnProgress()
		}
	}
	return observed
}

// toolResponseError extracts the tool error from an ADK function
// response, returning "" for a successful call. Mirrors the split the
// TUI adapter does for rendering; both read the same reserved key.
//
// Delegates so the watchdog's reading of a failed tool call and the
// delegation record's reading of one cannot diverge: two copies of
// "what counts as an error" would eventually disagree, and the pair
// that disagreed would be a watchdog that counts a failure against the
// streak beside a `calls` entry that reports the same call as clean.
func toolResponseError(resp map[string]any) string {
	return toolcalls.ResponseError(resp)
}

// ToolResultNoOpKey is the reserved response key a tool sets to declare
// that an invocation changed nothing (#907). It sits alongside ADK's
// reserved "error" key and is read by exactly one consumer,
// watchdog.NoOpStreakSignal.
//
// A tool opts in. The alternative — a registry of (tool, status) pairs
// the runtime knows to mean no-op, or matching the status prose — puts
// the knowledge somewhere that goes stale the first time a status
// string is reworded, and mark_task_done's repeat status carries a doc
// comment actively inviting that rewording.
//
// The value is a claim about THIS call, not about the tool. A tool that
// sometimes does work and sometimes does not sets it per invocation;
// that is the whole shape the signal reads.
const ToolResultNoOpKey = "no_op"

// toolResponseNoOp reports whether a tool declared its own call inert.
//
// Only a literal true counts. Unlike toolResponseError, which treats an
// unrecognized shape under "error" as a failure, an unrecognized shape
// here is NOT read as a no-op: the failure path is fail-safe (an
// unreadable error still gets counted as an error), while this one is
// fail-open by necessity. NoOpStreakSignal raises Critical alerts,
// which halt the agent under --watchdog=enforce, so a garbled value
// must never be able to manufacture a halt.
//
// JSON round-trips through ADK as bool, but a response that has been
// through a generic map may carry the string "true"; both are accepted
// because both are unambiguous, and nothing else is.
func toolResponseNoOp(resp map[string]any) bool {
	v, ok := resp[ToolResultNoOpKey]
	if !ok || v == nil {
		return false
	}
	switch b := v.(type) {
	case bool:
		return b
	case string:
		return b == "true"
	default:
		return false
	}
}

// ToolResultUpdatedArtifactKey is the reserved response key a tool sets
// to declare that an invocation overwrote an existing artifact in place
// (#1300). Mirrors ToolResultNoOpKey: the value is the target artifact
// identifier (for record_plan, the artifact path) so
// watchdog.PlanChurnSignal can count consecutive rewrites of the SAME
// artifact without parsing any tool's private outcome vocabulary.
const ToolResultUpdatedArtifactKey = "updated_artifact"

// toolResponseUpdatedArtifact extracts the target artifact a tool
// declared it updated in place (#1300).
//
// Fail-open like toolResponseNoOp: only a non-empty string counts, so
// an unexpected value type can never manufacture a Critical trip.
func toolResponseUpdatedArtifact(resp map[string]any) string {
	v, ok := resp[ToolResultUpdatedArtifactKey]
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

// ToolResultProgressKey is the reserved response key a custom tool (or
// built-in delete_file on actual removal) sets to declare that an invocation
// made substantive forward progress (#713). Strictly requires a JSON boolean
// true so unrelated tools emitting string/numeric/object "progress" fields
// (e.g. "50%", 0.75, 0) never silently disarm no-progress guardrails.
const ToolResultProgressKey = "progress"

func toolResponseProgress(resp map[string]any) bool {
	v, ok := resp[ToolResultProgressKey]
	if !ok || v == nil {
		return false
	}
	b, ok := v.(bool)
	return ok && b
}

// toolResponseDigest fingerprints what a tool call actually returned,
// for watchdog.NoNewStateSignal (#655). Two calls that ask the same
// question differently come back with the same payload, and that is the
// only thing the digest has to capture.
//
// Returns "" when there is nothing to fingerprint or the payload will
// not encode. Empty is read downstream as "unknown", never as
// "unchanged" — the signal resets on it — so every failure here costs
// recall and none of it costs precision. That direction is chosen
// rather than inherited: a digest the tap guessed at would let an
// encoding quirk manufacture a stall alert out of two unrelated calls.
//
// The name is deliberately NOT part of the digest. Two different tools
// returning the identical payload is the interesting case, not a
// collision to be defended against: it is what a model rewording its
// way around one tool into another looks like, and keying on the name
// would blind the signal to exactly that.
//
// encoding/json sorts map keys, so a map that round-tripped through a
// different iteration order still hashes the same. Any value json
// cannot encode (a channel, a func, a cycle) yields "" via the error
// path rather than a partial hash.
func toolResponseDigest(resp map[string]any) string {
	if len(resp) == 0 {
		return ""
	}
	b, err := json.Marshal(resp)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	// Half the hash. A stall needs the last few dozen digests to be
	// distinguishable from each other, not to be collision-proof
	// against an adversary, and 128 bits is already far past what that
	// asks for.
	return hex.EncodeToString(sum[:16])
}

// drainWatchdogAlerts is the post-turn hook entry point. Pulls any
// alerts the watchdog accumulated during the just-ended turn and
// dispatches them to the configured onWatchdogAlert callback. No-op
// when no watchdog is wired or no callback is set.
//
// haltedTurn is passed straight through to a trip this drain causes
// (#891): true from enforceWatchdogInTurn, which cuts the running turn
// immediately after, false from the post-turn hook, where the turn has
// already produced its answer and will emit `turn-complete`.
//
// Returns true when this drain decided the turn in flight must stop —
// whether by halting the session or by cutting only the turn (#1090).
// The in-turn arm acts on the return rather than re-reading
// WatchdogTripped, because a turn-scoped trip deliberately leaves that
// flag clear; see maybeEnforceCostCeiling, which reports the same
// distinction the same way.
func (a *Agent) drainWatchdogAlerts(haltedTurn bool) bool {
	if a.watchdog == nil {
		return false
	}
	a.observeSpendForWatchdog()
	alerts := a.watchdog.Check()
	// Count BEFORE the nil-callback early return (#338): the metric
	// covers every alert the watchdog raised, whether or not a host
	// callback consumes them. The internal buffer drains on Check(),
	// so a sync counter here is the only place these can be counted.
	if a.watchdogAlertCounter != nil {
		for _, alert := range alerts {
			a.watchdogAlertCounter.Add(context.Background(), 1, metric.WithAttributes(
				attribute.String(AttrWatchdogSignal, alert.Signal),
				attribute.String(AttrWatchdogSeverity, string(alert.Severity)),
				attribute.String(AttrMetricSessionID, a.sessionID),
			))
		}
	}
	// Structured non-terminal operator SSE event (#713, protocol v1.21.0).
	// Runs outside the onWatchdogAlert==nil guard so attached operators
	// receive early Warn alerts (such as spend-without-progress and
	// near-duplicate-tool-call) well before any ceiling or halt.
	for _, alert := range alerts {
		scope := ""
		if alert.Severity == watchdog.SeverityCritical {
			scope = alert.Scope.String()
		}
		a.emit(wire.EventWatchdogAlert, wire.WatchdogAlert{
			Signal:   alert.Signal,
			Severity: string(alert.Severity),
			Scope:    scope,
			Reason:   redactWatchdogReasonForSSE(alert.Reason),
			Cleared:  alert.Cleared,
		})
	}
	// Operator callback (the warn-mode surface). Runs regardless of
	// enforce mode so operators still see the alert logged.
	if a.onWatchdogAlert != nil {
		for _, alert := range alerts {
			a.onWatchdogAlert(alert)
		}
	}
	// Feedback mode (#159): queue the alerts for injection into the next
	// turn's prompt. Outside the onWatchdogAlert==nil guard for the same
	// reason enforcement is — the model-facing route must not depend on
	// whether a host wired the operator-facing one.
	if a.watchdogFeedback {
		a.queueWatchdogFeedback(alerts)
	}
	// Enforce mode (#623): a Critical alert halts the agent. Kept after
	// the callback so the operator sees the log line before the refusal,
	// and outside the onWatchdogAlert==nil guard above so enforcement
	// fires even when no warn-mode callback is wired.
	if a.watchdogEnforce {
		return a.maybeTripWatchdog(alerts, haltedTurn)
	}
	return false
}

// redactWatchdogReasonForSSE strips embedded raw tool argument payloads
// ("Args: ...") and raw tool error text ("Last error: ...") from a watchdog
// Reason before broadcasting it on the attach SSE watchdog-alert stream (#713).
// Pre-existing detectors embed up to 200 bytes of raw args or error text for
// local operator logs; stripping them here keeps credentials, URLs with
// embedded tokens, or secrets out of broadcast frames while preserving the
// diagnostic prefix and operator-guidance suffix.
func redactWatchdogReasonForSSE(reason string) string {
	reason = redactWatchdogMarker(reason, "Args: ", ". If the agent is stuck")
	reason = redactWatchdogMarker(reason, "Last error: ", "")
	return reason
}

func redactWatchdogMarker(reason, label, trailingAnchor string) string {
	idx := -1
	if strings.HasPrefix(reason, label) {
		idx = 0
	} else if i := strings.Index(reason, " "+label); i >= 0 {
		idx = i + 1
	}
	if idx < 0 {
		return reason
	}
	prefix := reason[:idx] + label + "[redacted]"
	rest := reason[idx+len(label):]
	if trailingAnchor != "" {
		// Use LastIndex so even if a raw payload contained the guidance
		// phrase, only the real trailing operator guidance sentence survives.
		if tailIdx := strings.LastIndex(rest, trailingAnchor); tailIdx >= 0 {
			return prefix + rest[tailIdx:]
		}
	}
	return prefix
}

// enforceWatchdogInTurn is the in-turn watchdog drain arm (#705, #713). It
// runs from Run's event tap right after tool-call, tool-result, or spend
// observations land so alerts surface live mid-turn across warn, feedback,
// and enforce modes, and Critical alerts under enforce halt a looping turn
// WHILE it loops.
//
// Why live in-turn draining matters for every mode (#705, #713): an agent
// loop runs inside one Agent.Run turn (model -> tool -> model -> tool), so
// draining only at the post-turn boundary delays operator stderr logs and
// watchdog-alert SSE events until after a runaway has already finished
// burning budget, and leaves enforce unable to cancel an in-flight loop.
// Under warn and feedback modes, drainWatchdogAlerts emits watchdog-alert,
// updates OTel counters, runs the operator callback, and (for feedback)
// queues next-turn guidance without cutting the turn — halting remains
// gated on a.watchdogEnforce inside drainWatchdogAlerts. If the model later
// speaks during the same turn, observeAssistantTextForWatchdog drops any
// queued ClearsOnText feedback (#1166).
//
// Called only when an observation actually landed this event (see the
// bool the observe helpers return): a signal can only newly trip on a
// new observation, so re-checking on every text delta of a streaming
// turn would be pure mutex traffic.
//
// Under enforce, Interrupt() uses the same mechanism as an operator
// /interrupt, so the turn unwinds through the ordinary cancelled-runCtx
// path without setting pendingInterruptAudit.
func (a *Agent) enforceWatchdogInTurn() {
	if a == nil || a.watchdog == nil {
		return
	}
	if a.watchdogEnforce && a.watchdogStopped() {
		return
	}
	a.drainWatchdogAlerts(a.watchdogEnforce)
}

// watchdogStopped reports whether the watchdog has already stopped
// something this turn — either the session (watchdogTripped) or just
// this turn (watchdogTurnCut).
func (a *Agent) watchdogStopped() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.watchdogTripped || a.watchdogTurnCut
}

// queueWatchdogFeedback appends alerts to the pending-injection queue,
// trimming to maxPendingWatchdogFeedback from the front.
//
// An alert the watchdog marked Cleared is skipped: the model spoke after
// it tripped and before this drain, so the condition it names had
// already ended (#1166).
func (a *Agent) queueWatchdogFeedback(alerts []watchdog.Alert) {
	if len(alerts) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, al := range alerts {
		if !al.Cleared {
			a.watchdogPending = append(a.watchdogPending, al)
		}
	}
	if n := len(a.watchdogPending) - maxPendingWatchdogFeedback; n > 0 {
		a.watchdogPending = a.watchdogPending[n:]
	}
}

// prependWatchdogFeedback drains the pending queue and, when non-empty,
// returns prompt with the "[watchdog]" block in front. Called from Run,
// after the inbox and background-report prepends, so the correction
// about the model's own last turn is the first thing it reads.
//
// Draining on read (rather than on turn success) means an observation
// is delivered exactly once even if the turn it lands in fails. Losing
// it in that case is the right trade: the signal describes behavior
// several turns back by the time a retry lands, and a block that
// re-appears every turn until some turn succeeds is a prompt leak.
func (a *Agent) prependWatchdogFeedback(prompt string) string {
	a.mu.Lock()
	pending := a.watchdogPending
	a.watchdogPending = nil
	a.mu.Unlock()
	block := watchdog.FormatFeedback(pending)
	if block == "" {
		return prompt
	}
	return block + "\n\n---\n\n" + prompt
}

// maybeTripWatchdog acts on the Critical alerts from one drain. Emits a
// non-terminal `guardrail-trip` event, exactly mirroring
// maybeEnforceCostCeiling — including haltedTurn, which is true only
// from the in-turn arm that is about to cut the running turn (#891) —
// and returns true when the turn in flight must stop. Non-Critical
// alerts never trip.
//
// THE TWO KINDS OF CRITICAL ARE NOT THE SAME EVENT (#1090), the same
// way the two cost ceilings are not (#1049). A ScopeSession Critical
// halts the session: sets watchdogTripped + watchdogReason, writes a
// durable row, and every later turn is refused at preflight until an
// operator resets. A ScopeTurn Critical ends its turn and nothing more
// — no flag, no halt row (a guardrail-turn-trip row records it, #1258,
// which RestoreGuardrails never restores as a halt, though auto-continue
// reads it to stand down on watchdog-cut turns, #1300) — because the loop
// it names is inside the turn and does not survive it, and because taking
// an unattended daemon off the air for the rest of the night is a bigger
// consequence than the behavior warrants.
//
// A session-scoped Critical wins over a turn-scoped one in the same
// drain: the scan below takes the first ScopeSession Critical if there
// is one, and only falls back to the first ScopeTurn. Picking whichever
// came first in the slice would let a signal that asked for the smaller
// consequence downgrade one that asked for the larger.
//
// Idempotent in both directions: once the session is halted later
// drains are a no-op, and once this turn has been cut a second cut
// cannot re-count it toward the escalation streak.
func (a *Agent) maybeTripWatchdog(alerts []watchdog.Alert, haltedTurn bool) bool {
	if len(alerts) == 0 {
		return false
	}
	a.mu.Lock()
	tripped, cut := a.watchdogTripped, a.watchdogTurnCut
	a.mu.Unlock()
	if tripped || cut {
		return false
	}

	var trigger *watchdog.Alert
	for i := range alerts {
		if alerts[i].Severity != watchdog.SeverityCritical {
			continue
		}
		if alerts[i].Scope == watchdog.ScopeSession {
			trigger = &alerts[i]
			break
		}
		if trigger == nil {
			trigger = &alerts[i]
		}
	}
	if trigger == nil {
		return false
	}

	kind := signalWatchdogSession
	if trigger.Scope == watchdog.ScopeTurn {
		kind = signalWatchdogTurn
	}
	return a.applyTurnSignal(turnSignal{
		kind:           kind,
		inTurn:         haltedTurn,
		watchdogSignal: trigger.Signal,
		rawReason:      trigger.Reason,
	}).stoppedTurn()
}

// maxConsecutiveWatchdogTurnCuts is how many turns may end in a
// turn-scoped watchdog cut, back to back, before the session halts
// (#1090). Three, for the reasons maxConsecutiveTurnCeilingTrips gives
// at length: one is an incident, two is a coincidence, three is a
// pattern nobody is watching, and a turn that ends without a cut clears
// the count so an agent that occasionally trips never reaches it.
//
// It is what keeps the narrowed scope safe. A turn-scoped cut stops the
// loop inside its turn; what it cannot do on its own is stop a driver
// that re-drives — auto-continue, a wake loop — into the same loop
// forever, which would turn a hard stop into an unbounded one. The
// streak is the session-level answer to that, so the per-turn decision
// can stay proportionate to a per-turn problem.
const maxConsecutiveWatchdogTurnCuts = 3

// preflightWatchdog returns a non-nil watchdogError when a prior turn
// tripped the watchdog under enforce mode and the operator hasn't
// reset it. Called at the very top of Run, before any model calls —
// the refusal is structural, so an auto-continue re-drive of the
// looping turn is refused here rather than re-issuing the runaway call.
//
// The message leads with the refusal rather than repeating the halt
// verbatim (#1040). A refused turn is not a new detection, and a log
// that says "watchdog halted the agent" thirteen times for one halt
// reads as thirteen runaways — which is exactly how long the live
// livelock took to identify. The halt's own text still follows so the
// line stays self-contained for whoever is reading it.
//
// That reader is a log reader. A refused turn emits no frame (Run
// records the invocation and yields), so this error reaches
// WakeLoop.OnTurnError and the daemon's stderr, plus `error.type` on
// gen_ai.agent.invocation.duration via #818 — not an attached operator.
// Telling the operator is #891's job.
func (a *Agent) preflightWatchdog() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.watchdogTripped {
		return nil
	}
	return &watchdogError{reason: refusalReason(a.watchdogReason)}
}

// ResetWatchdog clears a tripped enforce-mode watchdog, letting the
// agent accept new turns again. Typically wired to an operator slash
// command after the operator has reviewed why the watchdog tripped.
// Also resets the underlying watchdog's signal state so the next run
// of identical calls has to build back up to the threshold. Safe to
// call when nothing tripped — no-op in that case.
//
// Deliberately does NOT drop queued feedback (#159). A reset resumes a
// model whose context still ends in the loop it was halted for; the
// queued observation is the only thing that stops the first post-reset
// turn from re-issuing the same call. Clearing it here would make the
// reset undo the correction along with the halt.
//
// It DOES clear the turn-cut streak (#1090), for the reason
// ResetCostCeiling clears its own: leaving the count at the escalation
// threshold would re-halt the session on the very next turn-scoped cut,
// one turn after an operator looked at it and said carry on.
func (a *Agent) ResetWatchdog() {
	if a == nil {
		return
	}
	a.watchdogSpendMu.Lock()
	a.mu.Lock()
	a.watchdogTripped = false
	a.watchdogReason = ""
	a.watchdogTurnCut = false
	a.watchdogTurnCutStreak = 0
	w := a.watchdog
	a.mu.Unlock()
	a.watchdogSpendSeeded = false
	a.watchdogTurnMadeProgress = false
	a.watchdogLastCostUSD = 0
	a.watchdogLastTurns = 0
	a.watchdogLastNonSideTurns = 0
	if w != nil {
		w.Reset()
	}
	// Re-anchor the spend baseline atomically to current tracker totals so
	// an operator ResetWatchdog invoked while a turn is active continues
	// monitoring post-reset spend within that turn without counting
	// pre-reset historical spend (#713). When a.tracker == nil this is a
	// no-op and watchdogSpendSeeded stays false.
	a.anchorWatchdogSpendLocked(w)
	a.watchdogSpendMu.Unlock()
	// Release any wake the halt swallowed, so input queued behind the
	// trip drives the next turn instead of waiting for the next inject
	// to arrive (#1040). No-op when the cost ceiling is also tripped —
	// the next turn would just be refused by that instead.
	a.releaseFencedWake()
}

// resetWatchdogSignals clears the watchdog's accumulated evidence
// without clearing a halt. ResetWatchdog above is the operator's lever
// and does three things: un-halt, scrub the signals, release the wake
// the halt swallowed. This is only the middle one, for a caller that
// has disposed of a run of tool calls by other means and must not leave
// the watchdog holding them against the next turn (#1086).
//
// Separate from ResetWatchdog rather than a flag on it because the two
// have opposite safety properties. Un-halting on the agent's own
// initiative would let the agent overrule the operator; scrubbing
// signal state on its own cannot, because the state is evidence for a
// conclusion the agent has already reached by a tighter route.
func (a *Agent) resetWatchdogSignals() {
	if a == nil {
		return
	}
	a.watchdogSpendMu.Lock()
	a.mu.Lock()
	w := a.watchdog
	a.mu.Unlock()
	a.watchdogSpendSeeded = false
	a.watchdogTurnMadeProgress = false
	a.watchdogLastCostUSD = 0
	a.watchdogLastTurns = 0
	a.watchdogLastNonSideTurns = 0
	if w != nil {
		w.Reset()
	}
	a.watchdogSpendMu.Unlock()
}

// WatchdogTripped reports whether the agent is currently blocking new
// turns because the enforce-mode watchdog fired. Exposed for /stats and
// similar surfaces so "why is the agent refusing my prompts?" has an
// obvious answer. Returns (true, reason) when blocked; (false, "")
// otherwise.
func (a *Agent) WatchdogTripped() (bool, string) {
	if a == nil {
		return false, ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.watchdogTripped, a.watchdogReason
}

// WatchdogMode reports the agent's configured watchdog posture as one
// of the config.Watchdog* strings: "off" (no watchdog wired), "warn"
// (observe and alert), "feedback" (observe, alert, and tell the model
// on its next turn), or "enforce" (all of that, and halt).
//
// Exposed because "is the backstop actually on?" is the question #642
// exists to answer, and the answer must be checkable from outside the
// package — by the startup summary, by operator surfaces, and by the
// wiring tests that keep a future refactor from quietly dropping the
// WithWatchdogEnforce option on a daemon's session-created agents.
func (a *Agent) WatchdogMode() string {
	if a == nil {
		return "off"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.watchdog == nil:
		return "off"
	case a.watchdogEnforce:
		return "enforce"
	case a.watchdogFeedback:
		return "feedback"
	default:
		return "warn"
	}
}

// serializeArgsForWatchdog produces a stable JSON serialization of
// args. Sorted map keys come for free with encoding/json on
// map[string]any (it sorts alphabetically). On marshal failure,
// returns a placeholder rather than skipping the observation —
// the watchdog needs *some* comparable string per call.
func serializeArgsForWatchdog(args map[string]any) string {
	if len(args) == 0 {
		return "{}"
	}
	b, err := json.Marshal(args)
	if err != nil {
		return "<unmarshalable-args>"
	}
	return string(b)
}
