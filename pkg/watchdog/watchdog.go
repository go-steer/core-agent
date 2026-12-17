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

// Package watchdog implements the out-of-band behavioral observer
// from docs/archive/model-selection-design.md (issue #123, PR 2 of 2).
//
// The watchdog catches sessions going off the rails — repeated
// identical tool calls, tools without intervening assistant text,
// progress stalls — via pure heuristics on per-turn telemetry. No
// LLM calls. Pairs with #119's per-tier compaction (context signal)
// and #145's cost ceiling (dollar signal); this is the *behavioral*
// signal layer.
//
// v1 scope (this PR):
//
//   - Watchdog interface + Alert / Signal / Telemetry types.
//   - DefaultWatchdog implementing two loop detectors: repeated
//     identical tool calls (the read_file loop pattern from #144 +
//     family) and, since #649, alternating cycles (a → b → a → b) plus
//     path-canonicalized argument comparison, which are the two
//     evasions the v1 detector documented and could not catch.
//     The shape is built so adding signals is mechanical — each
//     signal is a small struct with an Observe/Check pair, the
//     DefaultWatchdog just fans observations across them.
//   - "Warn" mode: alerts are logged to stderr by the agent wiring.
//     No interactive prompt, no model swap.
//   - "Feedback" mode (#159): warn, plus the alert's model-facing
//     Guidance is injected into the agent's next-turn context as a
//     "[watchdog]" block. Detection is unchanged; the difference is
//     who reads the observation. A warn-mode alert reaches an
//     operator who may not be there, and even when they are, the
//     model — the only party that can stop making the call — never
//     learns it is looping.
//   - "Enforce" mode (#623): feedback, plus a Critical alert halts
//     the agent — the next turn is refused until the operator
//     resets, mirroring the cost-ceiling kill switch. The signal
//     detection is identical to warn mode; only the agent-side
//     reaction differs (see pkg/agent/watchdog.go).
//   - A third loop detector (#702): windowed density, for the shape
//     between the first two — mostly one repeated call, with
//     occasional other calls interleaved, which resets the repeat
//     detector's run and reads to the cycle detector as the repeat
//     detector's job. See dominant.go.
//   - Tool *outcome* observation (#639) via the optional
//     ToolResultObserver extension — see failure.go. Kept optional
//     rather than folded into Watchdog so a third-party
//     implementation doesn't break to gain one signal.
//   - A no-op streak detector (#907), the second consumer of that
//     outcome stream: three results in a row that each declare the
//     call changed nothing. Every detector above infers redundancy
//     from arguments and pays for the inference in precision, which
//     is what pins RepeatedToolName at Warn; a no-op is a claim the
//     tool makes about its own result, so this one infers nothing
//     and is Critical. See noop.go.
//
//   - A plan-churn detector (#1300), the third consumer of that
//     outcome stream: twelve consecutive in-place updates to the same
//     artifact within one turn with no other tool call in between.
//     Opt-in via the tool's own `updated_artifact` claim, matching
//     NoOpStreakSignal, and Critical at ScopeTurn so it cuts a
//     record_plan revise loop without halting the session. See
//     planchurn.go.
//
//   - A progress-stall detector (#655), the fourth consumer of that
//     outcome stream and the first that reads the result's *payload*:
//     six results in a row carrying data the turn has already seen. It
//     is the answer to the deferred "these two calls ask the same
//     question differently" — not by comparing the questions, which
//     needs semantics, but by noticing the answers are identical, which
//     does not. See stall.go.
//
//   - A tools-without-text detector (#655), the last of the designed
//     signals and the only one that compares nothing: twelve tool calls
//     in a row with not a word of assistant text between them. Every
//     detector above has an evasion because every one of them asks a
//     question about the calls; this one asks only whether anybody has
//     been told anything, and the only way to evade it is to answer.
//     See text.go, whose threshold is measured against the recorded
//     corpus rather than guessed.
//
//   - A near-duplicate tool-argument detector (#713): seven of the last
//     twelve tool calls targeting the same tool with near-duplicate
//     arguments (minor filter/pagination/parameter tweaks) without
//     intervening progress. Warn-only so legitimate deep sweeps are
//     never halted, while steering the model under feedback/enforce.
//     See neardup.go.
//
//   - A spend-without-progress detector (#713), consuming the optional
//     SpendObserver extension: tracks dollars and model turns burned
//     since the last substantive progress milestone (artifact write,
//     VCS commit/proposal, alert, fresh plan, checkpoint, or explicit
//     progress result). Ships Warn-only by default ($0.50 across >= 8
//     turns) so unattended runaways surface well before the session
//     ceiling, and supports an opt-in Critical (ScopeTurn) hard cut via
//     safety.progress_guard.max_cost_usd. See costprogress.go.
//
// Not built, and now closed rather than deferred (#655). Two signals
// from the design doc's table have shipped elsewhere, in stronger form
// than a watchdog warning could take (cost-burn-rate later returned in
// progress-normalized form as spend-without-progress in #713):
//
//   - files-not-touched ("turns since a new file path was read"). Its
//     generalization shipped above: NoNewState asks the same question —
//     is new information arriving — without assuming the workload has a
//     filesystem, which most of this project's agents do not. A signal
//     that fires whenever a read-only cluster agent does its job
//     correctly is not a signal.
//   - context-growth-rate. #119's per-tier compaction already watches
//     context utilization and compacts on it. Warning an operator that
//     a context is filling, next to a component whose job is to empty
//     it, is decoration.
//
// Future scope (deferred — see design doc §"Piece 2"):
//
//   - "Prompt" mode: pause turn, ask operator y/n via the existing
//     permissions prompter, resume on either path.
//   - "Auto" mode: invoke Agent.SwapModel (also unshipped) to
//     escalate to a frontier model without operator interaction.
//   - `/escalate [model]` slash for operator-driven model swaps.
//
// The interface is designed so consumers can plug in their own
// implementation — same composability pattern as Compactor /
// Checkpointer. Default ships sensible for most operators; specific
// deployments override.

package watchdog

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
)

// Severity classifies the urgency of an alert. Warn is the operator-
// visible-but-not-action-blocking level; Critical marks a runaway the
// agent should act on — under --watchdog=enforce (#623) a Critical
// alert halts the agent (refuses further turns until the operator
// resets), while warn mode logs it like any other alert.
type Severity string

const (
	SeverityWarn     Severity = "warn"
	SeverityCritical Severity = "critical"
)

// AlertScope says how much a Critical alert entitles enforce mode to
// stop: the whole session, or only the turn the evidence came from
// (#1090).
//
// Severity says how sure the signal is that something is wrong; scope
// says what stopping it costs. They were the same question while every
// Critical meant the same thing, and the approval-gate drill showed
// they are not: a no-op streak is a loop inside one turn, and cutting
// the turn ends it exactly as dead as halting the session does, while
// the halt additionally takes the daemon off the air until a human
// arrives. A signal whose evidence spans turns has no such option.
type AlertScope int

const (
	// ScopeSession is the zero value, deliberately: a signal written
	// before this existed — or by a third party — keeps enforce's
	// original contract, where a Critical refuses every subsequent turn
	// until the operator resets. Opting DOWN to ScopeTurn is a claim a
	// signal has to earn.
	ScopeSession AlertScope = iota

	// ScopeTurn cuts the turn the alert arrived in and nothing further.
	// Only sound when ending the turn ends the behavior — which, for a
	// within-turn loop, it does, because the model cannot call a tool
	// inside a turn that is over. What it gives up is protection against
	// the model restarting the loop next turn; the agent covers that with
	// an escalation after consecutive turns end this way (see
	// maxConsecutiveWatchdogTurnCuts), not by widening the scope.
	ScopeTurn
)

// String renders the scope for a log line or a trip reason.
func (s AlertScope) String() string {
	if s == ScopeTurn {
		return "turn"
	}
	return "session"
}

// Alert is what a triggered signal returns. Signal is the stable
// string ID the rest of the system can dispatch on (future "auto"
// mode picks behavior per signal).
//
// Reason and Guidance are the same observation addressed to two
// different readers, and the split is load-bearing. Reason is
// operator-facing — the agent's wiring logs it verbatim, and it may
// name operator affordances ("/interrupt", "--max-turn-cost-usd")
// that only a human at a terminal can act on. Guidance is model-
// facing: what the *agent* should do differently on its next turn,
// written as an instruction with no reference to operator controls,
// because under --watchdog=feedback (#159) it is injected into the
// model's next-turn context. An unattended daemon has no operator to
// read Reason, so for it Guidance is the only half that does work.
//
// Guidance is optional. A third-party Signal that leaves it empty
// still produces feedback — FormatFeedback falls back to Reason —
// but the fallback carries operator advice the model can't take, so
// built-in signals should always set it.
type Alert struct {
	Signal   string
	Severity Severity
	Reason   string
	Guidance string

	// Scope bounds what a Critical alert is allowed to stop. Zero value
	// (ScopeSession) is the original contract; see AlertScope. Read only
	// under --watchdog=enforce, and only for Critical alerts — a Warn
	// stops nothing either way.
	Scope AlertScope

	// ClearsOnText marks an alert whose condition ends when the model
	// produces text, as tools-without-text's does. A host that holds the
	// model-facing half for a later turn drops it once the model has
	// spoken, because by then it describes something no longer true: in
	// a turn that runs for hours, "the next turn" can be hours after the
	// silence it names (#1166).
	ClearsOnText bool

	// Cleared is set by DefaultWatchdog on a buffered ClearsOnText alert
	// when the model spoke before the alert was drained. Check still
	// returns it, so the operator log and the metric count it; only the
	// model-facing route should skip it.
	//
	// DefaultWatchdog does this for every Signal it runs. A custom
	// Watchdog that buffers ClearsOnText alerts must set Cleared itself:
	// the agent drops an alert it has already queued when the model
	// speaks, but it cannot see inside another implementation's buffer.
	Cleared bool
}

// ToolCall is the per-tool-call observation the watchdog needs.
// Name is the canonical tool name (e.g. "read_file",
// "mcp.gke.list_clusters"). Args is the JSON-serialized argument
// blob, passed through as the caller produced it: the detectors
// canonicalize path-shaped values themselves (#649, canonical.go)
// rather than requiring every caller to agree on a normal form, and a
// third-party Watchdog implementation still sees the raw args.
type ToolCall struct {
	Name string
	Args string
}

// Watchdog observes per-turn telemetry and returns any alerts that
// triggered during observation. Implementations must be safe for
// concurrent use — the agent calls Observe* methods from the
// streaming event handler and Check from the post-turn hook;
// concurrency is bounded but real.
//
// The interface is intentionally narrow for v1: just tool-call
// observation + alert reporting. Richer telemetry (turn timing,
// per-turn cost delta, files-touched diff) can be added as
// additional Observe* methods as new signals need them.
type Watchdog interface {
	// ObserveToolCall records one tool invocation. Called by the
	// agent's event-tap as tool calls stream by; safe to call from
	// any goroutine.
	ObserveToolCall(ToolCall)

	// Check returns alerts triggered since the last Check call and
	// resets the per-call alert buffer. Returns nil when no signal
	// has tripped. Typically called from the agent's post-turn
	// hook; an alert returned here is "for the turn just ended."
	Check() []Alert

	// Reset clears all accumulated state. Called when the agent
	// resets (e.g. via a hypothetical /clear that clears history)
	// so signals don't carry across a logical session boundary.
	Reset()
}

// DefaultWatchdog is the package-default implementation. Fans
// observations across the configured signals; Check collects
// alerts from each.
type DefaultWatchdog struct {
	mu      sync.Mutex
	signals []Signal
	alerts  []Alert
}

// Signal is the per-detector interface inside DefaultWatchdog. Each
// signal owns its own state and decides when to emit an alert.
// Implementations must be safe to call serially from
// DefaultWatchdog (which holds a mutex across observations); they
// do NOT need to be concurrency-safe themselves.
//
// Adding a new signal: implement Signal, append to NewDefaultWatchdog's
// signal list (or to a constructor variant). No changes to
// DefaultWatchdog itself.
type Signal interface {
	// Name returns the stable signal ID used in Alert.Signal.
	Name() string

	// ObserveToolCall updates the signal's internal state with one
	// tool invocation. Returning a non-nil Alert means the signal
	// tripped on this observation; DefaultWatchdog appends it to
	// the pending-alerts buffer.
	ObserveToolCall(ToolCall) *Alert

	// Reset clears the signal's state. Called from
	// DefaultWatchdog.Reset.
	Reset()
}

// DefaultRepeatThreshold is the consecutive-run length that trips
// RepeatedToolCallSignal in the default signal set. Exported because
// DominantToolCallSignal defers to that detector and has to know where
// its territory starts — see DominantToolCallSignal.DeferRun.
const DefaultRepeatThreshold = 5

// NewDefaultWatchdog returns a DefaultWatchdog wired with the
// default signal set:
//
//   - RepeatedToolCall (threshold 5): 5 consecutive calls to the same
//     tool with path-canonicalized-identical args.
//   - AlternatingCycle (period ≤ 4, 3 laps): the same short sequence
//     of calls repeated three times — the a → b → a → b shape the
//     repeat detector structurally cannot see (#649).
//   - DominantToolCall (8 of the last 12): one call dominating recent
//     activity even though interleaves keep breaking its run — the
//     shape that falls between the two detectors above and that
//     neither converges on quickly (#702).
//   - RepeatedToolName (15 in a row): the same tool ground on with
//     varying arguments, which every detector above misses because
//     they all key on (name, args) and a model-authored free-text
//     argument hashes differently each iteration.
//   - ToolFailureStreak (3 in a row): every call erroring with none
//     succeeding in between, i.e. an agent with no verified evidence
//     about anything (#639).
//   - NoOpStreak (3 in a row): three tool RESULTS each declaring the
//     call changed nothing. Needs no inference — the tools said it
//     themselves — and reaches the free-text loop the four above
//     structurally cannot (#907).
//   - PlanChurn (12 in a row): twelve consecutive in-place updates to
//     the same artifact within one turn with no other tool call in
//     between, read from the tool's own `updated_artifact` claim
//     (#1300). Turn-scoped Critical so a record_plan revise loop is cut
//     without halting the session.
//   - NoNewState (6 in a row): six results whose payloads this turn has
//     already seen. Keys on the ANSWER rather than the call, which is
//     how it catches "these two calls ask the same question
//     differently" without having to understand either one (#655).
//   - ToolsWithoutText (12 in a row): twelve calls with no assistant
//     text between them. The only signal that compares nothing, so the
//     only one with no evasion other than talking (#655).
//   - NearDuplicateToolCall (7 of the last 12, similarity ≥ 0.75):
//     repeated minor parameter/filter/pagination variations on the same
//     tool without intervening progress (#713). Defers to the exact-match
//     loop detectors and stays quiet on distinct files/resources.
//   - SpendWithoutProgress ($0.50 across ≥ 8 turns, Warn-only by default):
//     tracks billed spend and model turns since the last substantive
//     progress milestone so unattended runaways surface well before the
//     session ceiling; opt-in MaxCostUSD promotes it to Critical
//     (ScopeTurn) (#713).
//
// Five of the eleven default signals are Critical, so they stop under
// --watchdog=enforce (three session-scoped, and NoOpStreak + PlanChurn
// turn-scoped; SpendWithoutProgress adds a sixth turn-scoped Critical
// only when MaxCostUSD is explicitly configured). The three args-keyed
// loop detectors qualify because each can prove the calls are identical,
// so the agent is provably learning nothing; NoOpStreak and PlanChurn
// qualify for the opposite reason — they read facts the tool reported
// about its own results rather than guessing from arguments.
// RepeatedToolName, NearDuplicateToolCall, and default
// SpendWithoutProgress are Warn, because heuristic similarity or read-
// heavy investigation cannot distinguish a runaway from a deep sweep
// without an operator-configured cap, and halting a working agent is
// worse than warning on a slow one. ToolFailureStreak is Warn for a
// related reason: a run of denials may be a legitimate RBAC probe, and
// see NoOpStreakSignal for why that argument does not carry across to
// it. NoNewState is Warn on the RepeatedToolName argument transposed
// from the call to the result: a repeated payload cannot distinguish a
// loop from a poll, and polling a cluster until it converges is most of
// what this project's agents legitimately do. ToolsWithoutText is Warn
// for the same reason at its limit: it has made no comparison at all,
// so a sweep and a runaway are the same observation to it. A Warn never
// halts; it reaches the operator log, the watchdog-alert event stream,
// and — under --watchdog=feedback — the model's own next turn. Operators
// wanting different thresholds, or a subset, construct DefaultWatchdog
// via NewWatchdog or ConfigureSpendWithoutProgress.
func NewDefaultWatchdog() *DefaultWatchdog {
	return &DefaultWatchdog{
		signals: []Signal{
			NewRepeatedToolCallSignal(DefaultRepeatThreshold),
			NewAlternatingCycleSignal(DefaultCycleMaxPeriod, DefaultCycleRepeats),
			NewDominantToolCallSignal(DefaultDominantWindow, DefaultDominantThreshold,
				DefaultDominantDeferRun, DefaultDominantDeferPeriod),
			NewNearDuplicateToolCallSignal(DefaultNearDuplicateWindow, DefaultNearDuplicateThreshold,
				DefaultNearDuplicateSimilarity),
			NewRepeatedToolNameSignal(DefaultToolNameRun, DefaultRepeatThreshold),
			NewToolFailureStreakSignal(DefaultFailureStreak),
			NewNoOpStreakSignal(DefaultNoOpStreak),
			NewPlanChurnSignal(DefaultPlanChurnThreshold),
			NewNoNewStateSignal(DefaultStallRun, DefaultStallMemory),
			NewToolsWithoutTextSignal(DefaultToolsWithoutText),
			NewSpendWithoutProgressSignal(DefaultNoProgressWarnCostUSD, 0, DefaultNoProgressMinTurns),
		},
	}
}

// NewWatchdog constructs a DefaultWatchdog wired with the supplied
// signals (plain nil and typed-nil entries are skipped). Use this when
// a deployment wants a custom subset or custom signal thresholds
// without mutating the package defaults (#713).
func NewWatchdog(signals ...Signal) *DefaultWatchdog {
	kept := make([]Signal, 0, len(signals))
	for _, s := range signals {
		if !isNilSignal(s) {
			kept = append(kept, s)
		}
	}
	return &DefaultWatchdog{signals: kept}
}

func isNilSignal(s Signal) bool {
	if s == nil {
		return true
	}
	v := reflect.ValueOf(s)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return v.IsNil()
	default:
		return false
	}
}

// ObserveToolCall fans the observation across every wired signal.
func (w *DefaultWatchdog) ObserveToolCall(tc ToolCall) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, s := range w.signals {
		if alert := s.ObserveToolCall(tc); alert != nil {
			w.alerts = append(w.alerts, *alert)
		}
	}
}

// Check returns any alerts that accumulated since the last Check
// and resets the buffer. Returns nil (not an empty slice) when no
// alerts are pending — lets the caller skip work cheaply.
func (w *DefaultWatchdog) Check() []Alert {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.alerts) == 0 {
		return nil
	}
	out := w.alerts
	w.alerts = nil
	return out
}

// Reset clears alerts + every signal's state. Called on logical
// session boundaries (e.g. operator-initiated /clear).
func (w *DefaultWatchdog) Reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.alerts = nil
	for _, s := range w.signals {
		s.Reset()
	}
}

// RepeatedToolCallSignal trips when the same (name, args) tool call
// appears Threshold times consecutively. Catches the read_file loop
// pattern from issue #144 and similar runaway-tool-call shapes.
//
// "Consecutive" is the key word: a → b → a → b → a doesn't trip
// (no run of identical calls), but a → a → a → a → a does. This
// matches operator intuition ("the agent is stuck on the same
// thing") without flagging legitimate patterns like
// alternating-tool exploration loops.
//
// Args comparison is path-canonicalized (#649, see canonical.go),
// not literal-string as in v1: "main.go", "./main.go" and
// "/workspace/main.go" are one call, because an agent re-reading one
// file under three spellings is as stuck as one re-reading it under
// the same spelling. Everything else still compares exactly — a
// detector that generalizes too eagerly halts legitimate work.
type RepeatedToolCallSignal struct {
	Threshold int

	lastCall  ToolCall
	runLength int
	tripped   bool // emit one alert per run, not one per observation past threshold
}

// NewRepeatedToolCallSignal constructs a signal with the given
// threshold. Threshold must be ≥ 2 (a "repeated call" requires at
// least two of the same in a row); values < 2 are clamped to 2 to
// avoid the degenerate case where every tool call trips the signal.
func NewRepeatedToolCallSignal(threshold int) *RepeatedToolCallSignal {
	if threshold < 2 {
		threshold = 2
	}
	return &RepeatedToolCallSignal{Threshold: threshold}
}

// Name implements Signal.
func (s *RepeatedToolCallSignal) Name() string { return "repeated-tool-call" }

// ObserveToolCall implements Signal. Tracks the running count of
// consecutive identical calls; emits an alert when count reaches
// Threshold. Returns nil on subsequent observations within the
// same run (already-tripped guard) so we don't re-emit on every
// extra call — operators want one notice per stuck pattern, not
// one per tool call past the threshold.
func (s *RepeatedToolCallSignal) ObserveToolCall(tc ToolCall) *Alert {
	if s.matches(tc) {
		s.runLength++
	} else {
		s.lastCall = tc
		s.runLength = 1
		s.tripped = false
	}
	if s.runLength >= s.Threshold && !s.tripped {
		s.tripped = true
		return &Alert{
			Signal: s.Name(),
			// Critical: a run of identical calls is a genuine runaway,
			// not advisory noise. Under --watchdog=enforce this halts
			// the agent (#623); under warn mode it's logged like any
			// other alert. Kept Critical regardless of mode so severity
			// stays an intrinsic property of the pattern, not the wiring.
			Severity: SeverityCritical,
			Reason: fmt.Sprintf(
				"agent has called %s with identical args %d times in a row — possible tool loop. Args: %s. If the agent is stuck, consider /interrupt and a different prompt phrasing. Cost ceiling (see --max-turn-cost-usd) is the hard backstop.",
				tc.Name, s.runLength, truncate(tc.Args, 200),
			),
			// Model-facing half. Deliberately says nothing about
			// /interrupt or cost ceilings: the reader here is the
			// agent, and the only lever it has is its own next call.
			Guidance: fmt.Sprintf(
				"You called %s %d times in a row with byte-identical arguments (%s). The same call with the same arguments returns the same result, so repeating it cannot make progress. Change the arguments, use a different tool, or — if you have no next step that differs — stop calling tools and say what you are stuck on. Do not repeat this call unchanged.",
				tc.Name, s.runLength, truncate(tc.Args, 200),
			),
		}
	}
	return nil
}

// Reset implements Signal.
func (s *RepeatedToolCallSignal) Reset() {
	s.lastCall = ToolCall{}
	s.runLength = 0
	s.tripped = false
}

// matches reports whether tc is the same call as the run's lastCall,
// comparing args through argsEquivalent so path spellings of one file
// don't split a run. Returns false when there is no run in flight
// (runLength == 0).
func (s *RepeatedToolCallSignal) matches(tc ToolCall) bool {
	if s.runLength == 0 {
		return false
	}
	return s.lastCall.Name == tc.Name && argsEquivalent(s.lastCall.Args, tc.Args)
}

// truncate caps s at maxLen, replacing the middle with "…" so the
// shape stays recognizable. Used to keep Alert.Reason bounded — a
// 10KB JSON blob in the alert text isn't useful and inflates log
// volume.
func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	const ellipsis = "…" // 3 bytes UTF-8
	if maxLen <= len(ellipsis) {
		return ellipsis[:maxLen]
	}
	half := (maxLen - len(ellipsis)) / 2
	return s[:half] + ellipsis + s[len(s)-half:]
}

// FeedbackHeader opens the block FormatFeedback renders. Exported so
// hosts, tests and transcript tooling can find the boundary without
// re-typing the literal.
const FeedbackHeader = "[watchdog]"

// FormatFeedback renders alerts as the model-facing block
// --watchdog=feedback prepends to the next turn's prompt. Returns ""
// for an empty slice so callers can skip the prepend cheaply.
//
// Two things the wording has to do. It must be unmistakably *about
// the model's own last turn* rather than a message from the user —
// a model that reads "you called grep 5 times" as a user complaint
// will apologize instead of changing behavior. And it must carry an
// instruction, not a description: the whole point of routing this to
// the model is that a description of a loop is what it already had.
//
// Not a trust boundary. A user prompt can contain the literal
// "[watchdog]" string, exactly as it can contain "[Inbox]" or
// "[Background reports]"; this block is a steering signal, and
// nothing downstream grants authority based on it.
func FormatFeedback(alerts []Alert) string {
	if len(alerts) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(FeedbackHeader)
	b.WriteString(" Automated observation about your own previous turn — this is not a message from the user, and the user cannot see it.\n")
	for _, a := range alerts {
		text := a.Guidance
		if text == "" {
			// Third-party signal with no model-facing half. Reason is
			// worse (it may name operator controls) but it is the
			// observation, and dropping the alert entirely would make
			// a custom signal silently inert under feedback mode.
			text = a.Reason
		}
		b.WriteString("- ")
		b.WriteString(a.Signal)
		b.WriteString(": ")
		b.WriteString(text)
		b.WriteString("\n")
	}
	b.WriteString("Adjust your approach on this turn accordingly.")
	return b.String()
}

// String implements fmt.Stringer for Alert so log lines stay
// uniform. Format: "[severity] signal: reason".
func (a Alert) String() string {
	var b strings.Builder
	b.WriteString("[")
	b.WriteString(string(a.Severity))
	b.WriteString("] ")
	b.WriteString(a.Signal)
	b.WriteString(": ")
	b.WriteString(a.Reason)
	if a.Cleared {
		// So an operator reading the log can tell a trip the model has
		// already answered from one that is still true (#1166).
		b.WriteString(" (the model has spoken since)")
	}
	return b.String()
}
