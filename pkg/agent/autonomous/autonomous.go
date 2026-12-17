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

// Package autonomous drives a bounded, resumable multi-turn loop over an
// agent.Agent until a completion tool or stop condition fires.
//
// Callers pass a builder closure to Run so each run constructs an isolated
// Agent wired with a completion tool (report_done by default), cost/turn/time
// budgets, approval-pause handling, and durable resume checkpoints.
package autonomous

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/agent/internal/toolcalls"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	coretools "github.com/go-steer/core-agent/v3/pkg/tools"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// Run drives a multi-turn loop against an Agent built by
// build, sending goal as the first prompt and a continuation prompt
// thereafter, until one of the stop conditions fires. Returns a
// RunResult describing why it stopped and the totals it accumulated,
// plus any error.
//
// The driver constructs the agent via build, passing in an extra
// "done" tool the model calls to signal completion. The tool name is
// "report_done" by default and can be overridden with
// WithDoneToolName. Consumers compose the done tool with their own
// tool registry inside build (see examples/autonomous for the
// pattern).
//
// The constructor pattern keeps the driver from mutating a
// caller-supplied Agent (which would race with concurrent runs) and
// keeps agent.New's surface free of "extra tools" plumbing that only
// matters here.
//
// The build closure SHOULD set agent.WithMode(agent.ModeAutonomous)
// (#459) — the driver cannot inject it (drivers don't mutate
// caller-built agents), so an agent built without it runs with the
// interactive overlay and may ask questions nobody will answer. The
// driver logs a one-line warning when it detects that; consumers
// replacing the whole prompt via agent.WithInstruction can ignore it.
func Run(ctx context.Context, build BuildFunc, goal string, opts ...Option) (RunResult, error) {
	if build == nil {
		return RunResult{}, fmt.Errorf("agent: Run: build is required")
	}
	if strings.TrimSpace(goal) == "" {
		return RunResult{}, fmt.Errorf("agent: Run: goal is required")
	}
	cfg := defaultAutoConfig()
	for _, opt := range opts {
		opt(&cfg)
	}

	// Permissions deadlock guard. If the consumer wired a gate via
	// WithPermissionsGate and the gate is in ask-mode without a
	// prompter, the first tool call will fail with ErrNoPrompter
	// after wasting an LLM round-trip. Catch it before the loop
	// starts. When the consumer doesn't pass a gate we can't
	// introspect their wiring; the docs steer them to ModeYolo or
	// ModeAllow for unattended runs.
	if err := checkGateWiring(cfg.permissionsGate, cfg.durableWriteGate); err != nil {
		return RunResult{}, err
	}

	doneCh := make(chan string, 1)
	extras, scheduleCh, err := buildLifecycleTools(&cfg, "agent: Run", doneCh)
	if err != nil {
		return RunResult{}, err
	}

	a, err := build(extras)
	warnIfInteractiveMode(a, err)
	if err != nil {
		return RunResult{}, fmt.Errorf("agent: Run: build agent: %w", err)
	}
	if a == nil {
		return RunResult{}, fmt.Errorf("agent: Run: build returned nil agent")
	}
	defer func() { _ = a.EndSession(context.Background()) }()

	var result RunResult

	// core_agent.autonomous.runs (#338): one point per run, recorded
	// via defer because the loop has many exit sites and no single
	// return hook. Runs that error out before any StopReason is
	// assigned record the "error" fallback — never silent. Recorded
	// against context.Background(): ctx is often already cancelled
	// on the paths this most needs to count.
	mp := cfg.meterProvider
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	if runs, cErr := newRunsCounter(mp); cErr == nil {
		defer func() {
			reason := string(result.Reason)
			if reason == "" {
				reason = StopReasonErrorFallback
			}
			runs.Add(context.Background(), 1, metric.WithAttributes(attribute.String(AttrStopReason, reason)))
		}()
	} else {
		// Practically unreachable (fixed valid instrument name; the
		// noop provider never errors) — logged rather than fatal so
		// a metrics bug can't kill an autonomous run.
		log.Printf("autonomous: runs counter unavailable, runs will be uncounted: %v", cErr)
	}

	loop := &turnLoop{
		callerPrefix:  "agent: Run",
		ctx:           ctx,
		turnBaseCtx:   ctx,
		a:             a,
		cfg:           &cfg,
		bc:            newBudgetController(agent.CallGateFrom(ctx), &cfg, a, false, false),
		goal:          goal,
		initialPrompt: goal,
		doneCh:        doneCh,
		scheduleCh:    scheduleCh,
		startedAt:     time.Now(),
	}
	result, err = loop.run()
	return result, err
}

// awaitScheduledWake hands a schedule intent to the scheduler, telling
// the schedule hook (if any) that the wake is pending for exactly as
// long as the scheduler holds the loop. Run and Resume both go through
// here so the two loops cannot disagree about when a wake is pending.
//
// The clear is deferred, so it fires however the wait ends: the wake
// arrived and the next turn is about to start, the scheduler deferred
// and the run is exiting, or the context was cancelled. Each of those
// means no wake is pending any more.
func awaitScheduledWake(ctx context.Context, a *agent.Agent, cfg *autoConfig, ev coretools.ScheduleEvent) error {
	if cfg.scheduleHook != nil {
		cfg.scheduleHook(ev)
		defer cfg.scheduleHook(coretools.ScheduleEvent{})
	}
	// Plumb the agent's wake channel through to the scheduler so
	// SleepScheduler interrupts its sleep on an external wake (alert
	// arrival, operator Inject, future attach-mode /wake).
	schedCtx := coretools.ContextWithWake(ctx, a.WakeRequested())
	return cfg.scheduler.BeforeNextTurn(schedCtx, ev)
}

// perTurnCheckpoint builds the payload for the checkpoint emitted
// after a successful (non-done, non-error) turn. Shared between the
// SkipTurn retry path and the normal continuation path so emissions
// stay consistent.
func perTurnCheckpoint(result RunResult, goal, continuation string, substantive bool) checkpointPayload {
	return checkpointPayload{
		Turn:                 result.Turns,
		InputTokens:          result.InputTokens,
		OutputTokens:         result.OutputTokens,
		CostUSD:              result.CostUSD,
		Goal:                 goal,
		ContinuationPrompt:   continuation,
		DoneDetail:           result.DoneDetail,
		Returned:             result.Returned,
		FinalText:            result.FinalText,
		FinalTextSubstantive: substantive,
	}
}

// scheduleCheckpoint extends perTurnCheckpoint with the pending
// wake-time. Emitted before the scheduler is consulted so a crash
// mid-defer can be resumed to the correct wake-time. The continuation
// prompt is intentionally the scheduler-supplied NextPrompt when
// present so resume picks the same prompt the scheduler-honored run
// would have used.
func scheduleCheckpoint(result RunResult, goal, fallbackContinuation string, ev coretools.ScheduleEvent, substantive bool) checkpointPayload {
	continuation := ev.NextPrompt
	if continuation == "" {
		continuation = fallbackContinuation
	}
	return checkpointPayload{
		Turn:                 result.Turns,
		InputTokens:          result.InputTokens,
		OutputTokens:         result.OutputTokens,
		CostUSD:              result.CostUSD,
		Goal:                 goal,
		ContinuationPrompt:   continuation,
		DoneDetail:           result.DoneDetail,
		Returned:             result.Returned,
		FinalText:            result.FinalText,
		NextWakeAt:           ev.WakeAt,
		FinalTextSubstantive: substantive,
	}
}

// turnResult captures everything one turn produced that the driver
// cares about. Kept private — callers see RunResult.
type turnResult struct {
	inputTokens      int
	outputTokens     int
	costUSD          float64
	text             string
	doneSignaled     bool
	doneDetail       string
	stalledDetail    string
	scheduleSignaled bool
	scheduleEvent    coretools.ScheduleEvent
	// requestedTools records whether the model's LAST response in this
	// turn asked for a tool. False means the tool loop ran itself out
	// — the model had nothing left to call — which for a bounded
	// delegation is the completion signal (#730).
	//
	// Deliberately the last response, not "any tool call this turn":
	// a turn that used a tool at any point is the normal case, so the
	// cumulative reading would never fire.
	requestedTools bool
	// usedTools is the cumulative reading requestedTools deliberately
	// isn't: it records whether the model asked for a tool at ANY
	// point in the turn. Wrong as a termination test, exactly right as
	// a substantiveness test (#731) — a turn that ran tools looked at
	// the world, and its text is worth keeping over a later turn that
	// only narrated having nothing left to do.
	usedTools bool
	// awaitingApproval records that the turn ended on an open durable
	// confirmation or input park (LongRunningToolIDs / RequestedInput), so
	// the autonomous loop must stop cleanly rather than sending a
	// continuation prompt into the parked session (#1593).
	awaitingApproval bool
	// costCapped is set when WithMaxCost was reached partway through
	// this turn and the driver stopped draining events rather than
	// letting the turn spend past the bound. See the enforcement site
	// in runOneTurn and #729.
	costCapped bool
	// contextBudgetCut is set when the agent's in-turn context budget
	// (#975, #1298) cut this turn in flight with compaction pending, so
	// turnLoop can advance to the next turn where pre-turn compaction
	// reduces history and resumes cleanly.
	contextBudgetCut bool
	// wallclockCapped is set when WithMaxWallclock elapsed mid-turn (#1304).
	wallclockCapped bool
	// finalReportUsed records that the one granted FinalReport synthesis
	// call ran during this turn (#1304).
	finalReportUsed bool
	// softNoticeBreak is set when mid-turn spend crossed the soft wrap-up
	// threshold on an investigative tool call and its FunctionResponses
	// committed to the session, signalling executeTurn to persist the notice
	// as a durable user event before continuing the same outer turn (#1304).
	softNoticeBreak bool
	// sawConsolidatedText records whether text came from consolidated
	// non-partial events rather than streaming partials only (#1304).
	sawConsolidatedText bool
	// lastModelText records the visible (non-thought) text of the last
	// consolidated non-partial model response in this turn, overwritten on
	// each model step so earlier narration cannot masquerade as a finished
	// answer when the final response is empty or thought-only (#1304).
	lastModelText string
	// completedModelCalls counts consolidated non-refused model responses
	// observed during this turn, so FinalReport only fires after at least
	// one call has gathered evidence.
	completedModelCalls int
	// emptyStall records that stalledDetail was synthesized over empty
	// model prose, so it does not overwrite earlier substantive FinalText.
	emptyStall bool
	// calls are the tool calls this turn made, as the runtime saw them
	// rather than as the model described them. They roll up into
	// RunResult.Calls so a synchronous delegation can hand its parent
	// citable provenance instead of prose (#1014).
	//
	// The driver's own tools are excluded — see driverTools, and note
	// the done tool in particular: its argument IS the delegation's
	// output, so recording it would ship the same text twice.
	calls []toolcalls.Call
	// callsDropped counts calls this turn made past the recorder's cap.
	// Carried rather than discarded so a truncated provenance record
	// can say it is truncated.
	callsDropped int
}

// runOneTurn drives one turn of the agent loop. priorCostUSD is the
// spend the run has already accumulated across previous turns; it is
// the baseline the in-turn WithMaxCost check adds this turn's spend
// to, so the bound covers the run as a whole rather than each turn
// independently.
func runOneTurn(ctx context.Context, a *agent.Agent, prompt string, doneCh chan string, scheduleCh <-chan coretools.ScheduleEvent, cfg *autoConfig, turnNo int, priorCostUSD float64, bc *budgetController, startedAt time.Time) (out turnResult, err error) {
	var (
		textCol turnTextCollector
		// See the in-turn cost check at the bottom of the event loop.
		doneToolNames    = cfg.doneToolNames()
		finalDoneTools   = append(append([]string(nil), doneToolNames...), agent.FinishTaskToolName)
		deferredForDone  bool
		pendingSoftCalls int
		// Tools the driver injected itself. They don't count towards
		// usedTools: calling one is a control-plane gesture, not a
		// look at the world, and a scheduled worker calls
		// schedule_next_turn on every idle turn — counting it would
		// mark every turn substantive and undo #731 for exactly the
		// population that keeps the re-drive loop.
		driverTools = append(append([]string{agent.FinishTaskToolName}, doneToolNames...), coretools.ScheduleToolName(cfg.scheduleToolName))
	)

	// Provenance for the delegation boundary (#1014). Skipping
	// driverTools is the same judgement usedTools makes above — a
	// control-plane gesture is not a look at the world — plus one
	// stronger reason for the done tool: its argument is what becomes
	// the delegation's `output`, and echoing it into `calls` would put
	// the same prose in the result twice.
	//
	// Harvested through a defer rather than at each `return out`
	// because this function has three exits and gains them faster than
	// anyone remembers to update them all; a provenance record that is
	// complete on the happy path and empty on an error is worse than
	// no record, since nothing on the wire distinguishes the two.
	calls := toolcalls.Recorder{Skip: driverTools}
	defer func() { out.calls, out.callsDropped = calls.Calls(), calls.Dropped() }()

	// The done signal lives on doneCh because only a successful tool
	// invocation (the handler fired) sets it — false positives like
	// rejected calls from the model never reach us.
	//
	// Harvested through a defer for the same reason the provenance
	// recorder above is, plus one sharper one. This drain used to sit at
	// the bottom of the function, which the stream-error exit inside the
	// event loop jumps straight past — so a subagent that called
	// return_result, was acked, and then lost its next model call to a
	// 429 came back with doneSignaled false and an empty detail. The
	// deliverable was already banked and acknowledged, and it was
	// discarded because the turn that banked it died; the parent then
	// re-ran the whole delegation (#1002). Guarded on doneSignaled so
	// the in-turn cost path, which consumes the signal itself, is not
	// overwritten with an empty one.
	defer harvestDoneSignal(doneCh, &out)
	// Same deferred harvest for scheduleCh: if a turn both called
	// schedule_next_turn and exited via a stream error (such as an in-turn
	// context-budget cancellation, #1298), the schedule signal must not be
	// discarded before loop.go sees it.
	defer harvestScheduleSignal(scheduleCh, &out)

	// Drain any stale done signal from a previous turn (defensive —
	// only one turn is in flight at a time, but a previous turn
	// could have signaled done while a budget cap fired between
	// turns and we're now being re-entered).
	select {
	case <-doneCh:
	default:
	}
	// Same defensive drain on the schedule channel.
	if scheduleCh != nil {
		select {
		case <-scheduleCh:
		default:
		}
	}

	// Capture internal-LLM spend (such as pre-turn compaction summarizer
	// calls) recorded directly by this Agent outside a.Run's event stream
	// (#1298) via an O(1) counter so RunResult and WithMaxCost/WithMaxTokens
	// stay exact even when a tracker is shared across sessions.
	internalUsage := newInternalUsageFolder(a)
	defer internalUsage.fold(&out)
	foldedPreTurn := false

	// Per-model-turn usage bookkeeping via the shared TurnTap
	// discipline: overwrite last-seen UsageMetadata per event, commit
	// exactly once on TurnComplete. Gemini's UsageMetadata is
	// cumulative across streaming chunks within a model turn, so the
	// old Append-on-every-event path both double-counted tokens and
	// inflated the tracker's turn count (one Append per chunk). See
	// pkg/usage.TurnTap and #156/#353; subtask.go uses the same
	// discipline. Note a.Run can drive several model turns in one
	// runOneTurn call (tool loops), so we accumulate across Commits.
	// When billing to a parent/host side tracker under an inherited
	// ancestor cost-preflight check (e.g. a background subagent running
	// while its spawning parent turn is still active, #1203), bind a
	// per-request settler so each turn's side append atomically retires
	// only its own preflight estimate.
	var sideSettler *agent.SideUsageSettler
	if cfg.sideTracker != nil && cfg.sideTracker != cfg.tracker {
		ctx, sideSettler = a.AttachSideUsageSettler(ctx, cfg.sideTracker)
		defer sideSettler.DiscardUnbilled()
	}

	// If a granted FinalReport call exits early (provider error, timeout, or
	// cancellation before a consolidated model event), clear inFinalReport and
	// mark it spent so callers can fall back cleanly to partial findings (#1304).
	defer func() {
		if bc != nil && bc.isInFinalReport() {
			out.finalReportUsed = true
			bc.forbidFurtherCalls()
		}
	}()

	if len(finalDoneTools) > 0 {
		ctx = agent.WithDeadlineExemptTools(ctx, finalDoneTools...)
	}

	var (
		tap   usage.TurnTap
		broke bool
	)
	for ev, err := range a.Run(ctx, prompt) {
		if err != nil {
			calls.MarkPendingInterrupted(err.Error())
			out.contextBudgetCut = a.ContextBudgetCut()
			out.text = textCol.text()
			out.sawConsolidatedText = textCol.sawFinals
			out.lastModelText = textCol.lastModelText
			return out, err
		}
		if ev == nil {
			continue
		}
		if !foldedPreTurn {
			internalUsage.fold(&out)
			foldedPreTurn = true
		}
		if cfg.progress != nil {
			cfg.progress(turnNo, ev)
		}
		if ev.Output != nil {
			outText := formatEventOutput(ev.Output, a.OutputSchema() != nil)
			switch {
			case agent.Stalled(outText):
				out.stalledDetail = outText
			case agent.Refused(outText):
				// RefuseOnGate emits a synthetic model reply when a single_turn
				// or task subagent hits a permissions denial; AgentNode.Run
				// copies that reply into ev.Output on single_turn. Leave
				// doneSignaled false so the refusal is not validated against
				// OutputSchema or reported as a normal completion (#1450).
			case a.OutputSchema() != nil && strings.TrimSpace(outText) == "":
				// AgentNode.Run synthesizes ev.Output = "" on an empty final
				// model event; leave doneSignaled false so the post-loop
				// single_turn schema guard reports the empty response.
			default:
				if a.OutputSchema() != nil {
					if err := agent.ValidateOutputValue(a.OutputSchema(), ev.Output); err != nil {
						out.text = textCol.text()
						return out, fmt.Errorf("subagent %q: output_schema validation failed: %w", a.AgentName(), err)
					}
				}
				out.doneSignaled = true
				out.doneDetail = outText
			}
		}
		// We are already over the cost bound and only still here to let
		// the done tool run (see evalModelStepBudget below).
		// The moment it has, stop — otherwise the runner would issue
		// one more model call to narrate a run that is already over.
		if deferredForDone {
			if out.doneSignaled {
				out.text = textCol.text()
				return out, nil
			}
			select {
			case detail := <-doneCh:
				out.doneSignaled = true
				out.doneDetail = detail
				out.text = textCol.text()
				return out, nil
			default:
			}
		}
		calls.Observe(ev)
		tap.Observe(ev)
		if turnUsage, ok := tap.Commit(ev); ok {
			out.inputTokens += turnUsage.InputTokens
			out.outputTokens += turnUsage.OutputTokens
			// Tag by the LLM model name (matches subtask.go +
			// internal_llm_usage.go). Falls back to the agent
			// name only when the model isn't wired (defensive —
			// New always sets modelName from model.Name()).
			// Resolved for both arms: the rate lookup is keyed by
			// this name, so the tracker-less arm asking a different
			// (possibly empty) one would price the same turn
			// differently from the tracked arm.
			modelName := a.ModelName()
			if modelName == "" && a.Inner() != nil {
				modelName = a.Inner().Name()
			}
			// Re-resolved per turn. An autonomous loop is the
			// longest-lived billing path there is — it runs for as
			// long as events keep arriving — so cfg.pricing, fixed
			// when the loop was configured, is the most stale copy a
			// /pricing refresh leaves behind (#930). When the agent
			// carries a per-agent pricing catalog (WithPricingCatalog),
			// consult it so served-model overrides agree with
			// Agent.resolvePrice even with no process catalog installed
			// (#1548).
			turnCost := recordTurnUsage(a, cfg, sideSettler, modelName, turnUsage)
			out.costUSD += turnCost
			internalUsage.fold(&out)
		}
		// Text collection follows the same discipline as
		// agent.collectFinalText: prefer consolidated non-partial events
		// and keep FinalReport text separate from earlier narration (#641, #1304).
		textCol.observe(ev, bc)

		if !ev.Partial && (len(ev.LongRunningToolIDs) > 0 || ev.RequestedInput != nil || hasConfirmationCall(ev) || len(ev.Actions.RequestedToolConfirmations) > 0) {
			out.awaitingApproval = true
		}

		// Track whether the model is still asking for tools. Only
		// consolidated model-role events count: partials are chunks of
		// a response still being assembled, and function-RESPONSE
		// events come back with the user role. Overwriting per model
		// response (rather than OR-ing across the turn) is what makes
		// this mean "the last response asked for a tool" — see the
		// requestedTools doc comment.
		if !ev.Partial && ev.Content != nil && ev.Content.Role == genai.RoleModel {
			if !hasRefusedText(ev) {
				out.completedModelCalls++
			}
			out.requestedTools = hasFunctionCall(ev)
			// The same events, OR-ed instead of overwritten: "did the
			// model do any work this turn" (#731). Scanned over the
			// same guard so the two readings can never disagree about
			// which events counted, but skipping the driver's own
			// tools — see driverTools.
			out.usedTools = out.usedTools || hasFunctionCallExcept(ev, driverTools)
		}

		// In-turn WithMaxCost, WithMaxWallclock, FinalReport, and soft
		// wrap-up notice enforcement (#729, #1304). Placed at the bottom
		// of the body so this event's text and usage are recorded first.
		if evalModelStepBudget(ev, bc, cfg, &out, turnNo, priorCostUSD, startedAt, finalDoneTools, driverTools, &deferredForDone, &pendingSoftCalls) {
			broke = true
			break
		}
	}
	if !broke {
		if ctxErr := ctx.Err(); ctxErr != nil {
			calls.MarkPendingInterrupted(ctxErr.Error())
		}
	}

	out.contextBudgetCut = a.ContextBudgetCut()
	rawText := textCol.text()
	out.text = rawText
	out.sawConsolidatedText = textCol.sawFinals
	out.lastModelText = textCol.lastModelText
	if out.contextBudgetCut {
		return out, nil
	}
	// Harvest done and schedule signals before task-mode stall detection so
	// a scheduled or done turn never overwrites its text with StallText
	// (the defers at the top of this function cover early exits idempotently).
	harvestDoneSignal(doneCh, &out)
	harvestScheduleSignal(scheduleCh, &out)
	if out.stalledDetail != "" && !out.scheduleSignaled && !out.doneSignaled && !out.finalReportUsed && !out.costCapped && !out.wallclockCapped && !out.softNoticeBreak {
		out.emptyStall = strings.TrimSpace(rawText) == ""
		out.text = out.stalledDetail
		out.requestedTools = false
	} else if a.SubagentMode() == agent.SubagentModeTask && !out.doneSignaled && !out.requestedTools && !out.scheduleSignaled && !out.costCapped && !out.wallclockCapped && !out.finalReportUsed && !out.softNoticeBreak {
		if !agent.Refused(out.text) && !agent.Stalled(out.text) {
			out.emptyStall = strings.TrimSpace(rawText) == ""
			out.text = agent.StallText(a.AgentName(), out.text)
		}
	}
	if a.SubagentMode() == agent.SubagentModeSingleTurn && !out.doneSignaled {
		if a.OutputSchema() != nil && !agent.Refused(out.text) {
			return out, fmt.Errorf("subagent %q: empty response did not satisfy output_schema", a.AgentName())
		}
		if out.text != "" {
			out.doneSignaled = true
			out.doneDetail = out.text
		}
	}
	return out, nil
}

// resolveAutonomousPricing resolves served-first pricing for a committed
// autonomous turn. When the agent carries a per-agent pricing catalog
// (agent.WithPricingCatalog), that catalog is consulted directly so
// served-model overrides agree with Agent.resolvePrice even when no
// process-wide catalog is installed; otherwise falls back to
// usage.ResolvePricingRefreshed (preserving fallback.Backend).
func resolveAutonomousPricing(a *agent.Agent, fallback usage.Pricing, served, requested string) (string, usage.Pricing) {
	if fallback.Backend == "" && a != nil {
		fallback.Backend = a.BillingBackend()
	}
	if a != nil {
		if cat := a.PricingCatalog(); cat != nil {
			return usage.ResolvePricingOnCatalog(cat, fallback.Backend, served, requested)
		}
	}
	return usage.ResolvePricingRefreshed(served, requested, fallback)
}

func hasAnyPricingRate(p usage.Pricing) bool {
	if p.InputPerMTok != 0 ||
		p.CachedInputPerMTok != 0 ||
		p.CacheCreationInputPerMTok != 0 ||
		p.CacheCreation1hInputPerMTok != 0 ||
		p.OutputPerMTok != 0 {
		return true
	}
	if lc := p.LongContext; lc != nil {
		return lc.InputPerMTok != 0 ||
			lc.CachedInputPerMTok != 0 ||
			lc.CacheCreationInputPerMTok != 0 ||
			lc.CacheCreation1hInputPerMTok != 0 ||
			lc.OutputPerMTok != 0
	}
	return false
}

func mergeFallbackPricing(primary, fallback usage.Pricing) usage.Pricing {
	if !hasAnyPricingRate(primary) && !primary.Unpriced && (primary.Backend == "" || primary.Backend == fallback.Backend) {
		return fallback
	}
	return primary
}

// recordTurnUsage commits one model turn's usage to the configured
// tracker(s) and returns its billed CostUSD.
//
// WithTracker appends a normal conversation turn (AppendUsage) for the
// autonomous agent's own fill/compaction; WithSideTracker appends a
// side turn (AppendSideUsage) for a parent/host tracker so totals and
// cost ceilings see every turn without overwriting the parent's Last()
// or pending #975 estimate (#1203). When both are wired to distinct
// trackers, each receives its respective append and CostUSD is returned
// once so RunResult.CostUSD and WithMaxCost never double-count. Both
// arms resolve served-first pricing on the configured backend (#1548).
func recordTurnUsage(a *agent.Agent, cfg *autoConfig, sideSettler *agent.SideUsageSettler, modelName string, turnUsage usage.TurnUsage) float64 {
	turnUsage.RequestedModel = modelName
	var (
		cost   float64
		billed bool
	)
	if cfg.tracker != nil {
		base := mergeFallbackPricing(cfg.pricing, cfg.sidePricing)
		billedModel, rate := resolveAutonomousPricing(a, base, turnUsage.ModelVersion, modelName)
		rec := cfg.tracker.AppendUsage(billedModel, turnUsage, rate)
		cost = rec.CostUSD
		billed = true
	}
	if cfg.sideTracker != nil && cfg.sideTracker != cfg.tracker {
		base := mergeFallbackPricing(cfg.sidePricing, cfg.pricing)
		billedModel, rate := resolveAutonomousPricing(a, base, turnUsage.ModelVersion, modelName)
		rec := sideSettler.AppendSideUsage(cfg.sideTracker, billedModel, turnUsage, rate)
		if !billed {
			cost = rec.CostUSD
			billed = true
		}
	}
	if !billed {
		base := mergeFallbackPricing(cfg.pricing, cfg.sidePricing)
		// Same pricing function the tracker applies, so a cache-warming
		// or cache-only-priced turn costs the same whether or not a
		// tracker happens to be wired. Checking any rate field /
		// Unpriced / Backend preserves the "caller wired no pricing"
		// signal when WithPricing was omitted (or zero Pricing{}), while
		// still billing cache-only rates, LongContext-only rates,
		// explicit backend-scoped catalog lookups, and unpriced
		// requested aliases whose served ModelVersion resolved to a
		// priced model (#1548).
		if hasAnyPricingRate(base) || base.Unpriced || base.Backend != "" {
			_, rate := resolveAutonomousPricing(a, base, turnUsage.ModelVersion, modelName)
			cost = rate.CostUSDForTurn(turnUsage)
		}
	}
	return cost
}

func harvestDoneSignal(doneCh <-chan string, out *turnResult) {
	if out == nil || out.doneSignaled || doneCh == nil {
		return
	}
	select {
	case detail := <-doneCh:
		out.doneSignaled = true
		out.doneDetail = detail
	default:
	}
}

func harvestScheduleSignal(scheduleCh <-chan coretools.ScheduleEvent, out *turnResult) {
	if out == nil || out.scheduleSignaled || scheduleCh == nil {
		return
	}
	select {
	case ev := <-scheduleCh:
		out.scheduleSignaled = true
		out.scheduleEvent = ev
	default:
	}
}

// internalUsageFolder snapshots Agent.InternalLLMUsage() before a turn
// and folds only the agent's own internal-LLM spend (such as pre-turn
// compaction summarizer calls, #1298) into turnResult. Reading the
// agent's O(1) counter avoids scanning shared usage.Tracker histories
// and prevents cross-contamination from sibling sessions or background
// subagents billing to the same tracker.
type internalUsageFolder struct {
	a         *agent.Agent
	baseIn    int
	baseOut   int
	baseCost  float64
	foldedIn  int
	foldedOut int
	foldedUSD float64
}

func newInternalUsageFolder(a *agent.Agent) *internalUsageFolder {
	if a == nil {
		return nil
	}
	in, out, cost := a.InternalLLMUsage()
	return &internalUsageFolder{
		a:        a,
		baseIn:   in,
		baseOut:  out,
		baseCost: cost,
	}
}

func (f *internalUsageFolder) fold(out *turnResult) {
	if f == nil || f.a == nil {
		return
	}
	in, outTok, cost := f.a.InternalLLMUsage()
	if addIn := (in - f.baseIn) - f.foldedIn; addIn > 0 {
		out.inputTokens += addIn
		f.foldedIn += addIn
	}
	if addOut := (outTok - f.baseOut) - f.foldedOut; addOut > 0 {
		out.outputTokens += addOut
		f.foldedOut += addOut
	}
	if addCost := (cost - f.baseCost) - f.foldedUSD; addCost > 1e-12 {
		out.costUSD += addCost
		f.foldedUSD += addCost
	}
}

func formatEventOutput(out any, hasSchema bool) string {
	switch v := out.(type) {
	case string:
		return v
	case map[string]any:
		if !hasSchema {
			if res, ok := v["result"].(string); ok && len(v) == 1 {
				return res
			}
		}
		if raw, err := json.Marshal(v); err == nil {
			return string(raw)
		}
		return fmt.Sprint(v)
	default:
		if raw, err := json.Marshal(v); err == nil {
			return string(raw)
		}
		return fmt.Sprint(v)
	}
}

// bankReturn records a return the model made in a turn that then
// failed, so the failure does not discard it (#1002).
//
// Called from the turnErr branch of both Run and Resume, before any of
// their error exits. The model called return_result, the tool handler
// ran and acked it, and only then did the run die — so the deliverable
// exists and the error is what happened to the run after it. Dropping
// it is what sent a parent an error string where an acked root-cause
// analysis should have been; it re-ran the whole delegation.
//
// Kept rather than consumed: a retry or skip leaves this copy in place,
// so a retry that lands overwrites it with the fresh return and a run
// that never recovers still hands back the one it has.
//
// A no-op when the turn signalled nothing, which keeps a run that
// failed having returned nothing reporting exactly that — the
// distinction pkg/agent/background classifies on.
func bankReturn(result *RunResult, turnRes turnResult) {
	if !turnRes.doneSignaled {
		return
	}
	result.DoneDetail = turnRes.doneDetail
	result.Returned = true
}

// bankNaturalEnd records the deliverable of a run that ended because the
// model stopped calling tools (WithStopOnNaturalEnd).
//
// Returned is cleared, not merely left alone. A natural end is not a
// return — that distinction is the whole of #710, and DoneDetail and
// Returned have to move together or they describe different turns. They
// could not previously disagree, because nothing set Returned before
// this point; bankReturn can now, so a run that banked a return on a
// failed turn, retried, and then ended naturally would otherwise report
// the retry's trailing text under Returned=true. The parent would read
// stop_reason "natural" — an assertion that the goal was met — over
// exactly the "let me know if you would like me to continue" shape that
// #710 exists to catch.
func bankNaturalEnd(result *RunResult, turnRes turnResult) {
	result.DoneDetail = turnRes.text
	result.Returned = false
}

// keepFinalText reports whether this turn's text should replace the
// run's FinalText (#731).
//
// FinalText is not cosmetic: it is the fallback return value on every
// path where the model never got to call a done tool — a budget cap, a
// watchdog halt, a provider failure — which are exactly the paths where
// the parent most needs to know what the subagent found. Overwriting it
// on every turn made it "the last thing the subagent said", which under
// a re-drive loop is reliably the *worst* thing it said: substantive
// turns come early, trailing turns narrate having nothing left to do.
// In the 2026-08-13 GKE UAT the root cause and patch landed on turn 3
// and the returned FinalText was "standing by in a healthy, inactive
// state".
//
// So a turn that used a tool wins, and a turn that didn't cannot
// displace one that did. The haveSubstantive fallback keeps a tool-less
// run — a pure-reasoning agent, or one whose tools are all disabled —
// on last-wins, where iterative refinement really does make the newest
// text the best one. Without it those runs would freeze on turn 1
// forever.
func keepFinalText(turnText string, turnUsedTools, haveSubstantive bool) bool {
	if turnText == "" {
		return false
	}
	return turnUsedTools || !haveSubstantive
}

// hasFunctionCallExcept reports whether ev calls any tool other than
// the named ones. Used to tell work (a tool that looks at the world)
// from bookkeeping (the driver's own done/schedule tools) when deciding
// whether a turn was substantive (#731).
func hasFunctionCallExcept(ev *session.Event, ignore []string) bool {
	if ev == nil || ev.Content == nil {
		return false
	}
	for _, p := range ev.Content.Parts {
		if p == nil || p.FunctionCall == nil {
			continue
		}
		skip := false
		for _, n := range ignore {
			if n != "" && strings.EqualFold(p.FunctionCall.Name, n) {
				skip = true
				break
			}
		}
		if !skip {
			return true
		}
	}
	return false
}

// hasFunctionCall reports whether ev carries any FunctionCall part.
func hasFunctionCall(ev *session.Event) bool {
	if ev == nil || ev.Content == nil {
		return false
	}
	for _, p := range ev.Content.Parts {
		if p != nil && p.FunctionCall != nil {
			return true
		}
	}
	return false
}

// callsAnyTool reports whether ev carries a FunctionCall to one of
// names. Case-insensitive: the names are ours, but the call comes
// from a model.
func callsAnyTool(ev *session.Event, names []string) bool {
	if ev == nil || ev.Content == nil {
		return false
	}
	for _, p := range ev.Content.Parts {
		if p == nil || p.FunctionCall == nil {
			continue
		}
		for _, n := range names {
			if strings.EqualFold(p.FunctionCall.Name, n) {
				return true
			}
		}
	}
	return false
}

// budgetStop reports the first configured budget the run has already
// exhausted, or "" when it may take another turn. Evaluated at a turn
// boundary; the in-turn halves of WithMaxCost and WithMaxWallclock live in
// runOneTurn and turnLoop.executeTurn.
//
// Shared by Run and Resume so the two drivers can't drift on which
// caps exist or in what order they bind — they were separate copies
// of the same five checks, which is one copy too many for something
// whose whole job is to be the thing that stops a runaway.
func budgetStop(cfg *autoConfig, result *RunResult, elapsed time.Duration) StopReason {
	switch {
	case cfg.maxWallclock > 0 && elapsed >= cfg.maxWallclock:
		return StopReasonWallclockExceeded
	case cfg.maxTurns > 0 && result.Turns >= cfg.maxTurns:
		return StopReasonMaxTurns
	case cfg.maxInputTokens > 0 && result.InputTokens >= cfg.maxInputTokens:
		return StopReasonMaxTokens
	case cfg.maxOutputTokens > 0 && result.OutputTokens >= cfg.maxOutputTokens:
		return StopReasonMaxTokens
	case cfg.maxCostUSD > 0 && result.CostUSD >= cfg.maxCostUSD:
		return StopReasonMaxCost
	}
	return ""
}

// collectedText picks the turn's text: the consolidated non-partial
// events when the run produced any, otherwise the accumulated streaming
// partials. See the collection site for why both are tracked.
func collectedText(finals, partials *strings.Builder, sawFinals bool) string {
	if sawFinals {
		return finals.String()
	}
	return partials.String()
}

// Option mutates Run configuration. Use the With*
// helpers below.
// warnIfInteractiveMode logs the #459 advisory when an autonomous
// driver receives an interactive-mode agent: the interactive overlay
// tells the model a user is present, which is exactly wrong here.
// Warning, not error — a consumer that replaced the whole prompt via
// agent.WithInstruction knows what they're doing, and Mode() still
// reports the (unused) WithMode value in that case.
func warnIfInteractiveMode(a *agent.Agent, buildErr error) {
	if buildErr != nil || a == nil {
		return
	}
	if a.Mode() == agent.ModeInteractive {
		log.Printf("autonomous: agent built with the interactive overlay; did the build closure mean agent.WithMode(agent.ModeAutonomous)?")
	}
}

type Option func(*autoConfig)

type autoConfig struct {
	operatorGoal            bool
	maxTurns                int
	maxInputTokens          int
	maxOutputTokens         int
	maxCostUSD              float64
	maxWallclock            time.Duration
	perTurnTimeout          time.Duration
	finalReport             bool
	softBudgetThreshold     float64
	doneToolName            string
	doneToolNameExplicit    bool
	doneToolDescription     string
	returnTool              *ReturnToolConfig
	stopOnNaturalEnd        bool
	continuationPrompt      string
	tracker                 *usage.Tracker
	pricing                 usage.Pricing
	sideTracker             *usage.Tracker
	sidePricing             usage.Pricing
	progress                func(turn int, ev *session.Event)
	retryPolicy             RetryPolicy
	permissionsGate         *permissions.Gate
	durableWriteGate        bool
	beforeTurn              func(ctx context.Context, turnNo int) error
	scheduler               coretools.Scheduler
	scheduleHook            func(coretools.ScheduleEvent)
	maxDefer                time.Duration
	scheduleToolName        string
	scheduleToolDescription string
	scheduleToolMaxDefer    time.Duration
	meterProvider           metric.MeterProvider
	disableCheckpoints      bool
}

// Sensible defaults used when no With* options override them. MaxTurns
// mirrors cfg.Agent.MaxSteps (50) so a simple "leave it running"
// without a budget still stops in finite time.
func defaultAutoConfig() autoConfig {
	return autoConfig{
		maxTurns:     50,
		doneToolName: "report_done",
		// Rewritten for the content obligation only (#909). The old text
		// asked for "a one-sentence detail explaining what you
		// accomplished" — an accomplishment summary, which is the exact
		// genre the sibling return tool one package over forbids
		// (background/spawn.go:47-52), and a length the caller has no
		// reason to want.
		//
		// The argument names are NOT interchangeable with the result-path
		// tool's and must stay as they are. This branch builds a
		// coretools.NewLifecycleTool, whose args are {state, detail} —
		// there is no `result` here, and ADK validates with
		// additionalProperties:false, so pointing the model at one is a
		// hard validation error rather than a mislabelled field. `state`
		// is required and restricted to {"done"}, and the " Allowed
		// states: ..." clause NewLifecycleTool appends is only reachable
		// when the description is empty (lifecycle.go:100-106), which
		// this one is not — so this string is the model's only source for
		// the required value.
		doneToolDescription: "End the loop and return your result: call this with state=\"done\" and your actual findings in detail — the answer, analysis, or proposed change, with the evidence behind it — or, if you cannot proceed, what blocked you and what you established before it did. Do not write a status line: whoever reads this cannot see your work, so a description of what you did forces them to redo it.",
		continuationPrompt:  "continue",
	}
}

// WithMaxTurns caps the number of turns the loop will execute. Zero
// disables the cap (use with caution; pair with another budget). The
// default is 50.
// WithOperatorGoal declares that a person wrote the goal, so every
// turn hands it to the auto-mode approver as the operator's task
// (#1175 decision 6). Leave it off when the goal is anything else —
// background subagents pass the parent model's brief, which can carry
// injected text — and the approver escalates rather than judge
// against it.
func WithOperatorGoal() Option {
	return func(c *autoConfig) { c.operatorGoal = true }
}

func WithMaxTurns(n int) Option {
	return func(c *autoConfig) { c.maxTurns = n }
}

// WithMeterProvider overrides the OTel MeterProvider backing the
// core_agent.autonomous.runs counter. Defaults to the global provider
// resolved when Run starts (noop when metrics are disabled).
// Primarily for tests injecting a ManualReader.
func WithMeterProvider(mp metric.MeterProvider) Option {
	return func(c *autoConfig) { c.meterProvider = mp }
}

// WithMaxTokens caps the cumulative input + output token totals for
// the run. A zero value for either disables that side of the cap.
func WithMaxTokens(input, output int) Option {
	return func(c *autoConfig) {
		c.maxInputTokens = input
		c.maxOutputTokens = output
	}
}

// WithMaxCost caps the cumulative dollar cost of the run. Requires a
// non-zero pricing source — WithPricing, WithTracker, or
// WithSideTracker.
func WithMaxCost(usd float64) Option {
	return func(c *autoConfig) { c.maxCostUSD = usd }
}

// WithStopOnNaturalEnd makes the loop stop the first time a turn ends
// without the model asking for another tool, reporting
// StopReasonCompleted with the turn's text as the result (#730).
//
// This is the termination rule for a BOUNDED delegation — a subagent
// handed one task, which is done when it stops working. The default
// (standing worker) is the opposite: a turn that produces only text is
// a status report, and the loop feeds it the continuation prompt and
// keeps going until a budget or an explicit done signal fires.
//
// On its own it suppresses the done/return tool entirely: with one
// termination path there is nothing for the model to choose between,
// and no way to leave the loop running by forgetting to call
// something.
//
// Pair it with WithReturnTool and the tool IS registered (#745): the
// two are not alternatives but a preference order. A model that calls
// the tool hands back a curated result and ends; a model that just
// stops still ends, with its last message as the result. Nothing can
// hang, because the natural end never stops being a termination path.
// Bounded-without-a-return-tool remains the right shape only where the
// model genuinely has no gesture available.
func WithStopOnNaturalEnd() Option {
	return func(c *autoConfig) { c.stopOnNaturalEnd = true }
}

// WithMaxWallclock caps the wall-clock duration of the run, measured
// from Run entry. Enforced both between turns and mid-turn via a derived
// deadline (distinct from parent ctx cancellation). When paired with
// WithFinalReport(true), expiry after at least one completed model call
// grants a short bounded synthesis window detached from the expired
// wallclock deadline while still honoring explicit parent cancellation.
func WithMaxWallclock(d time.Duration) Option {
	return func(c *autoConfig) { c.maxWallclock = d }
}

// WithPerTurnTimeout wraps each turn's context with a timeout so a
// single hung turn cannot stall the whole run. Distinct from
// WithMaxWallclock, which bounds total time.
func WithPerTurnTimeout(d time.Duration) Option {
	return func(c *autoConfig) { c.perTurnTimeout = d }
}

// WithDoneToolName overrides the function name of the internal done
// tool. Useful when "report_done" collides with an existing tool the
// consumer has registered. Default: "report_done".
func WithDoneToolName(name string) Option {
	return func(c *autoConfig) {
		if name = strings.TrimSpace(name); name != "" {
			c.doneToolName = name
			c.doneToolNameExplicit = true
		}
	}
}

// WithDoneToolDescription overrides the description shown to the
// model for the internal done tool. Override when the default prose
// doesn't fit your task — for example to instruct the model to call
// done only after writing a summary.
func WithDoneToolDescription(desc string) Option {
	return func(c *autoConfig) {
		if desc = strings.TrimSpace(desc); desc != "" {
			c.doneToolDescription = desc
		}
	}
}

// WithContinuationPrompt overrides the prompt sent on every turn
// after the first. Default: "continue". Real consumers often pass
// something more specific to their loop ("what's your next step?").
func WithContinuationPrompt(s string) Option {
	return func(c *autoConfig) {
		if s = strings.TrimSpace(s); s != "" {
			c.continuationPrompt = s
		}
	}
}

// WithTracker hands the driver an existing usage.Tracker plus the
// Pricing to use for per-turn cost accounting. Each turn appends to
// the tracker via AppendUsage; RunResult also rolls up totals
// independently so callers can read them without touching the tracker.
//
// When omitted, RunResult still tracks tokens — but cost is zero
// unless a non-zero Pricing is supplied via WithPricing or
// WithSideTracker.
func WithTracker(t *usage.Tracker, p usage.Pricing) Option {
	return func(c *autoConfig) {
		c.tracker = t
		c.pricing = p
	}
}

// WithSideTracker hands the driver a host/parent usage.Tracker to bill
// each turn into as side usage (Tracker.AppendSideUsage) rather than a
// conversation turn, plus the Pricing to use for per-turn cost
// accounting (#1203).
//
// Every committed turn still lands in Totals, TotalsByModel, cost
// ceilings, and the durable spend ledger, and emits a totals-only
// usage-update frame — while leaving the target tracker's Last(),
// ContextWindowSize(), ContextWindowUsed(), and pending #975 estimate
// anchored on its own conversation.
//
// Independent of WithTracker: a subagent with its own tracker may pass
// WithTracker(ownTracker, p) alongside WithSideTracker(parentTracker, p)
// so its own tracker records normal turns for compaction/fill while the
// parent tracker records side turns for session totals and ceilings.
func WithSideTracker(t *usage.Tracker, p usage.Pricing) Option {
	return func(c *autoConfig) {
		c.sideTracker = t
		c.sidePricing = p
	}
}

// WithPricing sets the Pricing used for cost rollup when a
// usage.Tracker is not supplied. Useful for headless runs that just
// want a final dollar number on RunResult.
func WithPricing(p usage.Pricing) Option {
	return func(c *autoConfig) { c.pricing = p }
}

// WithProgress invokes cb for every session.Event observed during
// the run. The turn index is the 1-based count of completed turns at
// the time the event is emitted (always at least 1 inside a turn).
func WithProgress(cb func(turn int, ev *session.Event)) Option {
	return func(c *autoConfig) { c.progress = cb }
}

// WithRetryPolicy installs a callback consulted whenever a turn
// returns an error. The callback receives the error and the
// 1-indexed attempt count and returns one of AbortRun, RetryTurn, or
// SkipTurn. Without a policy, the driver aborts on the first error.
func WithRetryPolicy(p RetryPolicy) Option {
	return func(c *autoConfig) { c.retryPolicy = p }
}

// WithBeforeTurn installs a callback invoked at the top of each
// iteration of the autonomous loop, after budget checks and before
// the turn's runOneTurn call. The callback receives the upcoming
// turn number (1-based). Returning a non-nil error aborts the run
// with that error.
//
// This is the seam Handle uses to implement Pause: the
// callback blocks while paused, returning when Resume fires or the
// run context is cancelled. Library callers can wire arbitrary
// gating logic (rate limits, external approvals, etc.) on top.
func WithBeforeTurn(cb func(ctx context.Context, turnNo int) error) Option {
	return func(c *autoConfig) { c.beforeTurn = cb }
}

// WithPermissionsGate hands the driver a reference to the permissions
// gate the consumer wired into their tools. The driver only uses this
// for one purpose: a startup check that rejects ask-mode + no-prompter
// configurations that would deadlock on the first tool call. The gate
// is otherwise enforced by the tools themselves; passing it here does
// not change runtime gating behavior.
//
// Pass this when your build function constructs gated tools and your
// permission mode might be ask. Omit it for ModeYolo / ModeAllow runs
// where deadlock isn't a risk.
func WithPermissionsGate(g *permissions.Gate) Option {
	return func(c *autoConfig) { c.permissionsGate = g }
}

// WithDurableWriteGate informs the startup deadlock guard that the agent
// built by build carries the durable write-gate plugin (pkg/approval), so
// headless ModeAsk calls without an interactive Prompter park durably via
// adk_request_confirmation rather than deadlocking (#1593).
func WithDurableWriteGate() Option {
	return func(c *autoConfig) { c.durableWriteGate = true }
}

// WithScheduler installs a tools.Scheduler that's consulted between
// turns when the prior turn emitted a schedule intent via the
// schedule_next_turn tool. Loops without a scheduler don't get the
// tool registered at all, so the model can't emit intent the driver
// has no way to honor.
//
// Bundled schedulers: tools.SleepScheduler() for long-lived daemons
// (sleeps the goroutine between turns), tools.ExitOnDeferScheduler()
// for orchestrator-managed deployments (exits with
// StopReasonDeferred + RunResult.NextWakeAt populated, Resume
// picks up at the wake-time). See docs/archive/scheduled-monitoring-design.md.
func WithScheduler(s coretools.Scheduler) Option {
	return func(c *autoConfig) { c.scheduler = s }
}

// WithScheduleHook installs cb to observe the loop's pending wake
// without implementing a Scheduler. cb receives the schedule event
// (WakeAt already clamped by WithMaxDefer) just before the scheduler
// is consulted, and the zero ScheduleEvent once the scheduler returns,
// however it returns. A zero WakeAt therefore means "no wake pending".
//
// cb runs on the loop's goroutine and must not block. It is only ever
// called when WithScheduler is also set, and covers only waits a
// schedule_next_turn call asked for: Resume's startup wait on a
// checkpoint's next_wake_at does not go through the scheduler and is
// not reported. Background subagents use it
// to report a sleeping subagent's next wake on the roster (#1283).
func WithScheduleHook(cb func(coretools.ScheduleEvent)) Option {
	return func(c *autoConfig) { c.scheduleHook = cb }
}

// WithMaxDefer is a driver-level ceiling on how far in the future the
// scheduler can wait. Zero means no cap, matching the existing
// WithMaxTurns / WithMaxWallclock convention. Acts as an operator
// safety net: if a turn emits a schedule intent past this ceiling,
// the driver clamps the wake-time and logs a warning, then proceeds
// with the clamped value. The model-facing cap is configured via
// WithScheduleToolMaxDefer.
func WithMaxDefer(d time.Duration) Option {
	return func(c *autoConfig) { c.maxDefer = d }
}

// WithScheduleToolName overrides the function name of the internal
// schedule tool. Useful when the default "schedule_next_turn" collides
// with a consumer-registered tool. Only takes effect when WithScheduler
// is also set.
func WithScheduleToolName(name string) Option {
	return func(c *autoConfig) {
		if name = strings.TrimSpace(name); name != "" {
			c.scheduleToolName = name
		}
	}
}

// WithScheduleToolDescription overrides the description shown to the
// model for the internal schedule tool. The default includes a cadence
// ladder, good-vs-bad next_prompt examples, and the state-persistence
// reminder; override when domain-specific guidance is needed (e.g.
// "always wake by the top of the hour"). Only takes effect when
// WithScheduler is also set.
func WithScheduleToolDescription(desc string) Option {
	return func(c *autoConfig) {
		if desc = strings.TrimSpace(desc); desc != "" {
			c.scheduleToolDescription = desc
		}
	}
}

// WithScheduleToolMaxDefer sets the tool-level cap on how far the
// model may schedule a wake. Calls past the cap return a tool-result
// error to the model so it can adapt. Zero means no cap. Distinct
// from WithMaxDefer, which is the driver's silent safety net. Only
// takes effect when WithScheduler is also set.
func WithScheduleToolMaxDefer(d time.Duration) Option {
	return func(c *autoConfig) { c.scheduleToolMaxDefer = d }
}

// WithoutCheckpoints disables autonomous per-turn/final checkpoint and
// pause/resume note event writes to the agent's eventlog. Used by
// non-resumable child runners (such as pkg/agent/background) that attach an
// eventlog solely so agent-level out-of-band rows (compaction boundaries,
// context-budget cuts, turn errors) land durably without altering the
// child session's transcript with autonomous resume metadata (#1298).
func WithoutCheckpoints() Option {
	return func(c *autoConfig) { c.disableCheckpoints = true }
}

// RetryPolicy decides what Run does when a turn errors.
// The callback receives the error and the 1-indexed attempt count
// (the first failure is attempt=1, second is attempt=2, etc.).
type RetryPolicy func(turnErr error, attempt int) RetryDecision

// RetryDecision tells the driver what to do after a turn fails.
type RetryDecision int

const (
	// AbortRun stops the run immediately and propagates the error.
	AbortRun RetryDecision = iota
	// RetryTurn re-runs the same prompt for another attempt.
	RetryTurn
	// SkipTurn moves on to the continuation prompt as if the failed
	// turn had completed normally without a done signal.
	SkipTurn
)

// RunResult is the structured outcome of Run.
type RunResult struct {
	// Reason explains why the loop stopped.
	Reason StopReason
	// FinalText is the accumulated streaming text from the last
	// *substantive* turn — the last turn that both produced output and
	// used a tool. A turn that only produced text cannot displace it
	// (#731): FinalText is the fallback return value wherever
	// DoneDetail is absent, and under a re-drive loop the trailing
	// turns are the model narrating that it has nothing left to do, so
	// last-wins reliably returned the worst thing the run said.
	//
	// A run that never used a tool at all keeps last-wins, since for a
	// pure-reasoning loop the newest text really is the best one.
	FinalText string
	// Turns is the number of turns the driver actually executed
	// (including failed ones that were retried or skipped).
	Turns int
	// InputTokens / OutputTokens are summed from each turn's
	// UsageMetadata. Zero when no usage info was returned.
	InputTokens  int
	OutputTokens int
	// CostUSD is the cumulative dollar cost computed via the
	// configured Pricing. Zero when pricing is zero.
	CostUSD float64
	// Duration is the wall-clock time from Run entry to
	// loop exit.
	Duration time.Duration
	// Calls are the tool calls the run made, in order, as the runtime
	// observed them — not as the model reported them. The driver's own
	// control tools (done/return, schedule_next_turn) are excluded.
	//
	// This is what lets a synchronous delegation hand its parent
	// something citable. FinalText and DoneDetail are prose, a parent
	// graded on grounding cannot cite prose, and so it re-issues the
	// reads its child already made: 4 of 6 GKE drill OOMKill runs did
	// so before this, 0 of 11 after (#1014; the corpus-wide figure this
	// once quoted pooled scenarios that measure opposite things, #1034).
	// Provenance is
	// the missing half, it is metadata the loop already sees, and it
	// costs about a hundred bytes a call.
	Calls []toolcalls.Call
	// CallsDropped counts calls made past the cap on Calls. Non-zero
	// means Calls is an incomplete record and a reader must not treat
	// "not in the list" as "did not happen".
	CallsDropped int
	// DoneDetail is the result the model handed back through the done
	// or return tool. Under WithStopOnNaturalEnd it is ALSO set from a
	// turn that simply stopped calling tools, which is a different
	// thing wearing the same field — see Returned.
	DoneDetail string
	// Returned reports whether the model handed back a result by invoking
	// the done/return tool (or finish_task), as opposed to ending via
	// WithStopOnNaturalEnd or stopping without calling a return tool.
	// It can be true on StopReasonCompleted, on a post-return turn error
	// (#1002), or on a budget-capped run whose WithFinalReport(true)
	// synthesis call invoked the return tool (#1304).
	//
	// The distinction is the delegation's return contract (#710).
	// WithStopOnNaturalEnd makes "the model stopped asking for tools"
	// a termination path, and it reports StopReasonCompleted with the
	// turn's text as DoneDetail — so a subagent that trails off, or
	// ends by asking a question nobody is there to answer, is
	// indistinguishable by Reason alone from one that deliberately
	// handed back a curated result. In the live GKE run that filed
	// this, the "deliverable" was "Please let me know if you would
	// like me to continue", and the parent redid the whole
	// investigation itself.
	//
	// False therefore does not mean the text is worthless — for many
	// personas the prose IS the answer — it means nobody asserted that
	// it is. Consumers that care (pkg/agent/background renders it as
	// the "no_return" stop class) should treat it as "verify this
	// answers the goal", not as an error.
	Returned bool
	// NextWakeAt is set when Reason==StopReasonDeferred — the
	// scheduler returned ErrSchedulerDefer and the loop exited
	// cleanly with a wake-time persisted to the eventlog. Whatever
	// orchestrator wraps the process restarts at or after this time
	// and Resume picks up the deferred checkpoint.
	NextWakeAt time.Time
	// AwaitingApproval is set when Reason==StopReasonDeferred because a
	// turn ended with an open durable approval or operator-input park
	// rather than a timed scheduler deferral. Resume checks for pending
	// parks on the session before sending any continuation prompt so an
	// approval pause is never skipped prematurely.
	AwaitingApproval bool
}

// StopReason explains why Run returned.
type StopReason string

const (
	// StopReasonCompleted means the run reached an ending of its own:
	// the model called the done tool, or — under WithStopOnNaturalEnd
	// — a turn ended without asking for another tool. RunResult.Returned
	// separates the two, and a delegating caller should read it: the
	// second form covers a subagent that trailed off or stopped to ask
	// a question (#710).
	StopReasonCompleted StopReason = "completed"
	// StopReasonMaxTurns means WithMaxTurns was hit.
	StopReasonMaxTurns StopReason = "max_turns_exceeded"
	// StopReasonMaxTokens means WithMaxTokens (input or output) was hit.
	StopReasonMaxTokens StopReason = "max_tokens_exceeded" //nolint:gosec // not a credential
	// StopReasonMaxCost means WithMaxCost was hit.
	StopReasonMaxCost StopReason = "max_cost_exceeded"
	// StopReasonWallclockExceeded means WithMaxWallclock was hit.
	StopReasonWallclockExceeded StopReason = "wallclock_exceeded"
	// StopReasonContextCancelled means the supplied context was
	// cancelled or its deadline expired.
	StopReasonContextCancelled StopReason = "context_cancelled"
	// StopReasonRetryAborted means the configured RetryPolicy
	// returned AbortRun for a turn error.
	StopReasonRetryAborted StopReason = "retry_policy_aborted"
	// StopReasonDeferred means the configured Scheduler returned
	// ErrSchedulerDefer in response to a schedule emission. The loop
	// exited cleanly with RunResult.NextWakeAt populated; whatever
	// orchestrator wraps the process restarts at or after the
	// wake-time and Resume picks up.
	StopReasonDeferred StopReason = "deferred"
)

// checkGateWiring is Run's permissions deadlock guard; nil g passes.
func checkGateWiring(g *permissions.Gate, durableWriteGate bool) error {
	if g == nil {
		return nil
	}
	if g.Mode() == permissions.ModeAsk && !g.HasPrompter() && !durableWriteGate {
		return fmt.Errorf("agent: Run: permissions gate is in ask-mode with no Prompter; would deadlock on first tool call (use ModeYolo / ModeAllow for unattended runs, or wire a Prompter)")
	}
	// Auto with no Prompter can run headless — the approver allows
	// what it may and the rest is denied — but only with an approver.
	// Without one it is ask-mode with no Prompter under another name.
	if g.Mode() == permissions.ModeAuto && !g.HasPrompter() && !g.HasApprover() {
		return fmt.Errorf("agent: Run: permissions gate is in auto-mode with neither an Approver nor a Prompter; every gated call would be denied (wire an Approver or a Prompter, or use ModeYolo / ModeAllow for unattended runs)")
	}
	return nil
}

func hasConfirmationCall(ev *session.Event) bool {
	if ev == nil || ev.Content == nil {
		return false
	}
	for _, p := range ev.Content.Parts {
		if p != nil && p.FunctionCall != nil && p.FunctionCall.Name == "adk_request_confirmation" {
			return true
		}
	}
	return false
}
