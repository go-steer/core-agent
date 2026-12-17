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

// File subtask.go implements Mechanism B (micro-subagents) from
// docs/archive/context-management-design.md. The companion mechanism to
// compaction: where compaction is REACTIVE (clean up bloat after
// it lands in the parent's context), micro-subagents are
// PROACTIVE (prevent the bloat from entering the parent's
// context in the first place).
//
// The primitive is Agent.RunSubtask — a synchronous, single-
// purpose, fresh-context LLM call. Caller blocks until the
// subtask returns its digested text answer. Differs from
// BackgroundAgentManager.Spawn in three ways:
//
//   1. Synchronous. Caller waits for the answer rather than
//      consuming alerts later.
//   2. Single-purpose. Tight turn cap (default 5). If it can't
//      answer in 5 turns the PARENT's model is the right place
//      to reason about it.
//   3. Tool-restricted. The spec carries the allowed tool set;
//      typically a narrow read-only subset. Writes still gate
//      via the parent's permissions if the parent's gate is
//      shared, but the wrapper tools (AgenticReadFile etc.)
//      pre-restrict the toolset before RunSubtask sees it.
//
// The fresh-context property is the load-bearing one. Each
// subtask gets its own sessionID branch — the subtask's events
// land in the same eventlog under that branch, the parent's Run
// never sees them. The subtask model gets the full attention
// budget for the narrow question; the parent's context never
// holds the subtask's intermediate reasoning. See the
// "fresh-context property" subsection in
// docs/archive/context-management-design.md for the full motivation.

package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/genai"

	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"

	"github.com/go-steer/core-agent/v3/pkg/agent/internal/subsession"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/models"
	"github.com/go-steer/core-agent/v3/pkg/tools"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// SubtaskSpec configures one RunSubtask call.
type SubtaskSpec struct {
	// Name attributes cost + traces. Required (non-empty) so the
	// audit log can distinguish subtask events; the subtask's
	// session-branch derives from this name.
	Name string

	// SystemPrompt is the subtask's role instruction. Since #459 it
	// COMPOSES: the subtask runs on the layered baseline
	// (CoreInstruction + provider quirks + AutonomousOverlay) with
	// this text appended, so it understands compaction summaries and
	// edit sequencing like any other agent. The parent's own
	// instruction is still NOT inherited (fresh context). Set
	// ReplaceSystemPrompt for the pre-#459 bare-prompt behavior.
	SystemPrompt string

	// ReplaceSystemPrompt, when true, makes SystemPrompt a full
	// replacement — no harness layers. Use only when supplying a
	// complete prompt of your own.
	ReplaceSystemPrompt bool

	// UserMessage is the question / instruction the subtask
	// receives. Treated as the operator's first user message in
	// the subtask's brand-new session.
	UserMessage string

	// Tools is the restricted set the subtask may call.
	// Typically a small read-only subset (read_file, grep,
	// fetch_url, etc.). Empty means tool-less.
	Tools []tool.Tool

	// Model overrides the parent's model for this subtask. Nil
	// (the default) means "use the parent's model." Wrapper tools
	// like AgenticReadFile typically point this at a smaller,
	// faster model (haiku-tier / flash-tier) so a "summarize this
	// file" subtask doesn't burn opus tokens.
	Model adkmodel.LLM

	// Budgets caps the subtask's resource use. Zero fields fall
	// back to SubtaskBudgetDefaults.
	Budgets SubtaskBudgets

	// SkipParentUsage suppresses the roll-up of this subtask's cost
	// into the *running* agent's usage.Tracker and ContextStats
	// counters. The subtask's own SubtaskResult still carries full
	// token + cost figures, so callers lose nothing.
	//
	// Set this when the agent executing the subtask is NOT the agent
	// that should be billed. The MCP digest wrap is the motivating
	// case (#717): its LLMFallback closure is bound to the primary
	// agent at boot, but it fires on behalf of whichever session made
	// the MCP call. Rolling up here would bill the primary session for
	// every other session's digests — and, because
	// maybeEnforceCostCeiling reads the tracker, could trip the
	// primary's cost ceiling on traffic it never generated.
	//
	// The correct session recovers the cost from the `savings` sidecar
	// riding on the tool result (pkg/agent/tool_savings_observer.go),
	// so suppressing here moves the charge onto the right books rather
	// than dropping it.
	SkipParentUsage bool
}

// SubtaskBudgets caps subtask cost in three dimensions. Whichever
// hits first wins. Returns SubtaskResult{Truncated: true} on
// budget exhaustion (not an error — caller's model can choose to
// retry with a wider budget or fall back to running the raw
// tool).
type SubtaskBudgets struct {
	// MaxTurns caps how many model turns the subtask may take.
	// Default is SubtaskDefaultMaxTurns. Subtasks are meant to be
	// single-purpose; >5 turns usually means the question is too
	// open-ended for a subtask and belongs in the parent's loop.
	MaxTurns int

	// MaxWallclock caps wall-clock duration. Default is
	// SubtaskDefaultMaxWallclock. Belt-and-suspenders against a
	// flaky model that streams forever without producing a final
	// turn.
	MaxWallclock time.Duration
}

// Defaults for SubtaskBudgets. Aimed at "narrow tool wrapper"
// shape (AgenticReadFile etc.); broader-research wrappers can
// override.
const (
	SubtaskDefaultMaxTurns     = 5
	SubtaskDefaultMaxWallclock = 60 * time.Second
)

// SubtaskResult is what RunSubtask hands back. Digest is the
// distilled text the subtask's model produced; Truncated flags
// budget exhaustion so the caller can decide whether the partial
// answer is useful.
type SubtaskResult struct {
	// Name echoes SubtaskSpec.Name for trace correlation.
	Name string

	// Digest is the model's final text output across all turns
	// (joined). Empty when Truncated is true and the model
	// produced no final-turn text before the budget hit.
	Digest string

	// Truncated reports that a budget (MaxTurns / MaxWallclock)
	// fired before the model emitted a final TurnComplete.
	// Digest may still hold partial text from earlier turns.
	Truncated bool

	// InputTokens / OutputTokens accumulate across every turn of
	// the subtask. Subtask cost rolls up to the parent's
	// usage.Tracker if WithUsageTracker is wired, so /stats
	// totals reflect everything. Model is the model ID that priced
	// the subtask's last turn (served ModelVersion when priced, else
	// the requested model), and RequestedModel is set when Model
	// differed from the requested one (#1548).
	Model          string
	RequestedModel string
	InputTokens    int
	OutputTokens   int
	CostUSD        float64

	// CachedInputTokens / CacheCreationInputTokens are the two cache
	// buckets inside InputTokens, summed across the subtask's turns
	// and already clamped ([usage.TurnUsage.Clamped]).
	//
	// Reported rather than left implicit because CostUSD does not
	// survive every hop a subtask's numbers take. The MCP digest wrap
	// carries token counts across a JSON sidecar and re-prices on the
	// far side; without the buckets that re-pricing bills the whole
	// prompt at the uncached rate, which on Anthropic is wrong by up
	// to 25% and moves the session cost ceiling with it (#771).
	// Anything re-deriving cost from this struct should feed all six
	// numbers to [usage.Pricing.CostUSDForTurn] rather than reach for
	// CostUSD's two-argument sibling.
	//
	// CacheCreation1hInputTokens is the share of
	// CacheCreationInputTokens written at Anthropic's 1-hour
	// breakpoint TTL — a SUBSET of the write bucket, billed at 2x
	// base input rather than 1.25x (#770). Zero unless the operator
	// selected that TTL.
	CachedInputTokens          int
	CacheCreationInputTokens   int
	CacheCreation1hInputTokens int

	// ThoughtsTokens is the reasoning bucket, reported ADDITIVE to
	// OutputTokens and billed at the output rate (#927). Zero on
	// providers that fold thinking into their output count.
	//
	// It is the sixth number, and it is here for the same reason the
	// cache buckets are: on a small-tier thinking model a digest
	// subtask can spend more of it than it spends on candidates, so a
	// far side that re-prices from this struct without it charges the
	// calling session a fraction of what the subtask cost.
	ThoughtsTokens int

	// Duration is wall-clock time spent in the subtask. Useful
	// for the "fresh-context is fast" claim — typical subtask
	// completes in <2s on a flash-tier model.
	Duration time.Duration

	// TurnsUsed is the number of model turns the subtask actually
	// took. Useful for budget tuning ("am I hitting MaxTurns
	// often?").
	TurnsUsed int

	// SessionID is the isolated child session ID created for this
	// subtask. Populated whenever the subtask executed, including when
	// it parked awaiting operator approval so callers can inspect or
	// resume the parked child session.
	SessionID string

	// PendingApproval reports that the subtask ended with one or more
	// open durable approval or input parks on SessionID. When true,
	// RunSubtask also returns a *SubtaskPendingApprovalError wrapping
	// ErrSubtaskPendingApproval (carrying the full InterruptIDs list)
	// and PendingInterruptID holds the primary open interrupt ID.
	PendingApproval bool

	// PendingInterruptID holds the first open durable interrupt ID on
	// SessionID when PendingApproval is true. Kept as a comparable
	// string to preserve SubtaskResult comparability; inspect
	// (*SubtaskPendingApprovalError).InterruptIDs when multiple parks
	// are open concurrently.
	PendingInterruptID string
}

// ErrSubtaskSpecInvalid is returned when SubtaskSpec fails
// validation (empty Name / SystemPrompt / UserMessage). Pre-
// flight check so the caller gets a clear error rather than a
// confusing downstream ADK failure.
var ErrSubtaskSpecInvalid = errors.New("agent: invalid SubtaskSpec")

// ErrSubtaskPendingApproval is returned (wrapped by
// *SubtaskPendingApprovalError) when RunSubtask ends with an open
// durable approval or operator-input park in its child session so
// callers never mistake a parked mutating subtask for an empty
// completion.
var ErrSubtaskPendingApproval = errors.New("agent: RunSubtask: awaiting operator approval")

// SubtaskPendingApprovalError reports that a subtask parked one or
// more mutating calls awaiting operator approval in SessionID.
type SubtaskPendingApprovalError struct {
	SubtaskName  string
	SessionID    string
	InterruptIDs []string
}

// Error formats the pending-approval outcome with the child session
// and open interrupt IDs.
func (e *SubtaskPendingApprovalError) Error() string {
	return fmt.Sprintf("agent: RunSubtask(%s): awaiting operator approval in session %s (interrupts: %s)",
		e.SubtaskName, e.SessionID, strings.Join(e.InterruptIDs, ", "))
}

// Unwrap allows errors.Is(err, ErrSubtaskPendingApproval).
func (e *SubtaskPendingApprovalError) Unwrap() error { return ErrSubtaskPendingApproval }

// RunSubtask runs a synchronous, fresh-context, single-purpose
// LLM call against the parent's session.Service (with a distinct
// branch so events don't leak into the parent's next Run
// request). Returns the model's digested answer.
//
// Properties:
//   - Caller blocks until the subtask returns.
//   - The subtask runs in its own ADK session (deriveSubagentSessionID
//     produces a parent-prefixed ID; the audit log can correlate).
//   - The subtask sees NO parent history; its model gets only the
//     SystemPrompt + UserMessage from the spec.
//   - The subtask's tool set is the spec's Tools — nothing
//     inherited from the parent.
//   - Cost rolls up to the parent's usage.Tracker (when one is
//     wired via WithUsageTracker) so /stats reflects everything.
//   - On budget exhaustion: returns SubtaskResult{Truncated: true}
//     with whatever partial Digest accumulated. NOT a Go error.
//   - On model failure or other unrecoverable error: returns the
//     wrapped error; caller can errors.Is on transport vs API
//     vs spec-validation failure.
//
// Used by the agentic tool wrappers in core-agent/tools (
// AgenticReadFile, AgenticFetchURL, AgenticGrep, AgenticResearch);
// also directly callable by host code that wants to spawn a
// one-shot research subagent without going through a tool.
func (a *Agent) RunSubtask(ctx context.Context, spec SubtaskSpec) (SubtaskResult, error) {
	if a == nil {
		return SubtaskResult{}, errors.New("agent: RunSubtask: nil receiver")
	}
	if strings.TrimSpace(spec.Name) == "" {
		return SubtaskResult{}, fmt.Errorf("%w: Name is required", ErrSubtaskSpecInvalid)
	}
	if strings.TrimSpace(spec.SystemPrompt) == "" {
		return SubtaskResult{}, fmt.Errorf("%w: SystemPrompt is required", ErrSubtaskSpecInvalid)
	}
	if strings.TrimSpace(spec.UserMessage) == "" {
		return SubtaskResult{}, fmt.Errorf("%w: UserMessage is required", ErrSubtaskSpecInvalid)
	}
	if a.sessionService == nil {
		return SubtaskResult{}, errors.New("agent: RunSubtask: no session.Service wired")
	}

	// Apply budget defaults.
	maxTurns := spec.Budgets.MaxTurns
	if maxTurns <= 0 {
		maxTurns = SubtaskDefaultMaxTurns
	}
	maxWallclock := spec.Budgets.MaxWallclock
	if maxWallclock <= 0 {
		maxWallclock = SubtaskDefaultMaxWallclock
	}

	// Resolve the subtask's model — spec override wins, falling
	// through to the parent's model when nil. This is the cost-
	// efficiency lever: wrapper tools point Model at a cheaper
	// flash/haiku-tier model while the parent runs on a frontier
	// model.
	subModel := spec.Model
	if subModel == nil {
		subModel = a.model
	}
	if subModel == nil {
		return SubtaskResult{}, errors.New("agent: RunSubtask: no model wired (construct parent via agent.New)")
	}
	// Strip provider-level auto-injected tools (Gemini's
	// GoogleSearch + URLContext, etc.) when the wrapped model
	// supports it. Subtasks pass their own tool set as the WHOLE
	// point — auto-injection from the parent's provider wrapper
	// either bloats the subtask's tool surface (Gemini 3, where
	// the API tolerates the mix) or rejects the request outright
	// (Gemini 2.5 Flash: "Multiple tools are supported only when
	// they are all search tools."). Duck-typed via a tiny
	// interface so this stays import-cycle-free; the gemini
	// provider's builtinsLLM satisfies it, anything else passes
	// through unchanged.
	if u, ok := subModel.(interface {
		WithoutBuiltins() adkmodel.LLM
	}); ok {
		subModel = u.WithoutBuiltins()
	}

	// Build an isolated llmagent for the subtask. We DON'T go
	// through agent.New — that would re-register the
	// mark_task_done tool, run subagent-tool resolution, and
	// generally drag along parent-scope wiring the subtask
	// doesn't want. Direct llmagent.New + runner.New gives us
	// the minimal stack.
	subInstruction := spec.SystemPrompt
	if !spec.ReplaceSystemPrompt {
		// Layered baseline + the task-specific role (#459) — subtasks
		// are autonomous by construction (nobody reads their output
		// mid-flight; the parent consumes the result).
		subInstruction = assembleInstruction(subModel.Name(), ModeAutonomous, false, quirkSurfaceFromTools(spec.Tools), "", []string{spec.SystemPrompt})
	}
	// Mutating-tool serialization (#460), same guarantee the parent
	// gets from agent.New — subtasks usually run read-only subsets,
	// but the invariant must hold wherever a model response fans out.
	var subMutationMu tools.MutationSerializer
	// Same catalog late-binding the parent gets in New (#648): a
	// subtask handed wait_and_verify polls its OWN tool subset, not the
	// parent's, so the refusal to poll a mutating tool is evaluated
	// against what this subtask can actually reach.
	subBinders := tools.CatalogBinders(spec.Tools)
	subTools := a.toolInstrumenter.Instrument(tools.SerializeMutating(spec.Tools, &subMutationMu))
	tools.BindCatalogs(subBinders, subTools, nil)
	subInner, err := llmagent.New(llmagent.Config{
		Name:        "subtask_" + spec.Name,
		Model:       subModel,
		Description: "core-agent subtask: " + spec.Name,
		// Provider, not Instruction — spec.SystemPrompt is caller text
		// and assembleInstruction may have folded operator layers in
		// beside it. See literalInstruction (#1139).
		InstructionProvider: literalInstruction(subInstruction),
		// Timed outside the serializer, same as the parent's tools in
		// New — subtask tool calls land in the shared
		// gen_ai.tool.execution.duration histogram (#338).
		Tools: subTools,
	})
	if err != nil {
		return SubtaskResult{}, fmt.Errorf("agent: RunSubtask: build llmagent: %w", err)
	}

	// Distinct session ID so the subtask's events don't collide
	// with the parent's optimistic-concurrency check on shared
	// session.Service rows. Branch label keeps the audit log
	// correlated to the parent.
	branch := subsession.ComposeBranch("", "sub."+spec.Name)
	// Invocation-unique component, matching the parallel-tool-call
	// subagent path (subagent.go, #364). This row used to be derived
	// from the subtask's stable name alone, which contradicted this
	// type's own contract — UserMessage is documented as "the
	// operator's first user message in the subtask's brand-new
	// session," but with AutoCreateSession on a shared session.Service
	// the second invocation of a given subtask name reopened the first
	// one's row and inherited its history.
	//
	// Two costs, both observed live (#717): every subsequent digest
	// re-sent the previous digest's payload as context, and once the
	// MCP wrap started routing every session's digests through one
	// shared agent, concurrent invocations contended on a single row.
	// The branch label still carries the stable name, so audit
	// correlation is unaffected.
	subSessionID := subsession.DeriveSessionID(a.sessionID, "sub."+spec.Name, uuid.NewString())

	// Use the UNWRAPPED parent session service (a.sessionService,
	// not the compactingService the runner uses). The subtask has
	// no summary events of its own; running through compactingService
	// would do unnecessary scanning + risk slicing on a parent's
	// summary event that doesn't belong to this subtask.
	subSvc := &subsession.BranchInjectingService{
		Inner:           a.sessionService,
		Branch:          branch,
		Model:           subModel.Name(),
		Backend:         a.BillingBackend(),
		SkipParentUsage: spec.SkipParentUsage,
	}

	subRunner, err := runner.New(runner.Config{
		AppName:           a.appName,
		Agent:             subInner,
		SessionService:    subSvc,
		PluginConfig:      runner.PluginConfig{Plugins: a.plugins},
		AutoCreateSession: true,
	})
	if err != nil {
		return SubtaskResult{}, fmt.Errorf("agent: RunSubtask: build runner: %w", err)
	}
	subRunFn := subRunner.Run
	if a.subRunWrapper != nil {
		subRunFn = a.subRunWrapper(a.sessionID, spec.Name, subRunner.Run)
	}

	// A tight-budget subtask loses money on prompt caching (#714).
	// Its session ID is invocation-unique, so the prefix never recurs
	// across calls, and with a 2-turn budget the terminal turn writes
	// the wrapper's whole reason for existing — a large tool_result —
	// at the 1.25x premium for a read that never comes. That write
	// exceeds the one read the first turn's small prefix earns
	// whenever the result is more than ~2.6x the prompt, which is the
	// normal case for agentic_read_file / agentic_grep and for the MCP
	// digest fallback. Subtasks with a longer budget replay their
	// prefix enough times to pay it back, so they keep caching.
	if maxTurns <= 2 {
		ctx = models.WithoutPromptCache(ctx)
	}

	subCtx, served, finishSubtask := prepareSubtaskContext(ctx, maxWallclock, branch, a.appName, a.userID, subSessionID)
	defer finishSubtask()

	msg := genai.NewContentFromText(spec.UserMessage, genai.RoleUser)
	start := time.Now()

	var (
		digest  strings.Builder
		totalIn int
		// The two cache buckets are summed alongside the raw input
		// count, not derived from it. A caller that re-prices from
		// InputTokens/OutputTokens alone bills every input token at the
		// uncached rate, which is off by up to 25% on Anthropic in
		// whichever direction the dominant bucket points (#771).
		totalCachedIn     int
		totalCacheWrite   int
		totalCacheWrite1h int
		totalOut          int
		totalThoughts     int
		totalCostUSD      float64
		billedModel       string
		requestedModel    string
		turnsUsed         int
		turnComplete      bool
		runErr            error
		streamParkIDs     []string
	)
	// Per-turn usage bookkeeping via the shared TurnTap discipline:
	// overwrite last-seen UsageMetadata per event, commit once on
	// TurnComplete, reset between turns so multi-turn subtasks
	// (e.g. read_file + summarize) attribute each turn separately.
	// See pkg/usage.TurnTap for the underlying reason (Gemini's
	// UsageMetadata is cumulative within a turn, not per-chunk).
	var tap usage.TurnTap

	// ADK's runner.Run iterates events for ONE turn-as-the-runner-
	// sees-it. Multi-turn = call Run multiple times with each new
	// user message. For a subtask we issue ONE user message and
	// let ADK drive however many model<->tool round trips it
	// needs — that's all one Run call to us. The turn count we
	// cap on is model turns (counted via TurnComplete events),
	// not Run calls.
	for ev, err := range subRunFn(subCtx, a.userID, subSessionID, msg, adkagent.RunConfig{
		StreamingMode: a.streaming,
	}) {
		if err != nil {
			runErr = err
			break
		}
		if ev == nil {
			continue
		}
		markIfServed(served, ev, nil)
		streamParkIDs = appendSubtaskEventParkIDs(streamParkIDs, ev)
		// Capture final text. collectFinalText filters out
		// partials so we don't double-count streaming chunks.
		collectFinalText(&digest, ev)
		// Count completed model turns + bail on the budget cap.
		// TurnComplete fires once per finished model turn (after
		// any tool-call loops inside the turn).
		tap.Observe(ev)
		if u, ok := tap.Commit(ev); ok {
			// Commit this turn's usage exactly once. Roll cost
			// up to the parent tracker so /stats shows it;
			// pricing comes from the subtask's model name. When
			// the parent has no tracker wired, the local totals
			// still flow into SubtaskResult/ContextStats.
			// Clamped first, for the same reason AppendUsage and
			// CostUSDForTurn clamp: a provider that over-reports a cache
			// counter must not push the uncached remainder negative once
			// these sums are re-assembled downstream.
			c := u.Clamped()
			totalIn += c.InputTokens
			totalCachedIn += c.CachedInputTokens
			totalCacheWrite += c.CacheCreationInputTokens
			totalCacheWrite1h += c.CacheCreation1hInputTokens
			totalOut += c.OutputTokens
			totalThoughts += c.ThoughtsTokens
			turnBilled, turnReq, turnCost := a.billSubtaskTurn(subModel.Name(), u, spec.SkipParentUsage)
			if turnBilled != "" {
				billedModel, requestedModel = turnBilled, turnReq
			}
			totalCostUSD += turnCost
		}
		if ev.TurnComplete {
			turnsUsed++
			if turnsUsed >= maxTurns {
				turnComplete = true
				break
			}
			turnComplete = true
		}
	}

	elapsed := time.Since(start)

	// Wall-clock timeout produces a context error — treat as
	// truncation, not failure (we still have whatever digest
	// accumulated up to the cap), unless an open durable approval
	// park was already persisted before the budget expired.
	if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(subCtx.Err(), context.DeadlineExceeded) {
		res := SubtaskResult{
			Name:                       spec.Name,
			Model:                      billedModel,
			RequestedModel:             requestedModel,
			Digest:                     strings.TrimSpace(digest.String()),
			Truncated:                  true,
			InputTokens:                totalIn,
			CachedInputTokens:          totalCachedIn,
			CacheCreationInputTokens:   totalCacheWrite,
			CacheCreation1hInputTokens: totalCacheWrite1h,
			OutputTokens:               totalOut,
			ThoughtsTokens:             totalThoughts,
			CostUSD:                    totalCostUSD,
			Duration:                   elapsed,
			TurnsUsed:                  turnsUsed,
			SessionID:                  subSessionID,
		}
		lookupCtx, lookupCancel := context.WithTimeout(context.WithoutCancel(ctx), subtaskPostExpiryParkReadTimeout)
		defer lookupCancel()
		return a.finishSubtaskResult(lookupCtx, res, spec.Name, subSessionID, streamParkIDs)
	}
	if runErr != nil {
		return SubtaskResult{}, fmt.Errorf("agent: RunSubtask: %w", runErr)
	}

	// Hit the turn cap without TurnComplete? That's truncation.
	// (The break above also triggers turnComplete=true for the
	// natural-finish case; we use turnsUsed to distinguish.)
	truncated := !turnComplete || (turnsUsed >= maxTurns && !lastEventWasTurnComplete(turnsUsed, maxTurns))

	if !spec.SkipParentUsage {
		a.recordSubtaskUsage(totalIn, totalOut, totalCostUSD)
	}

	res := SubtaskResult{
		Name:                       spec.Name,
		Model:                      billedModel,
		RequestedModel:             requestedModel,
		Digest:                     strings.TrimSpace(digest.String()),
		Truncated:                  truncated && strings.TrimSpace(digest.String()) == "",
		InputTokens:                totalIn,
		CachedInputTokens:          totalCachedIn,
		CacheCreationInputTokens:   totalCacheWrite,
		CacheCreation1hInputTokens: totalCacheWrite1h,
		OutputTokens:               totalOut,
		ThoughtsTokens:             totalThoughts,
		CostUSD:                    totalCostUSD,
		Duration:                   elapsed,
		TurnsUsed:                  turnsUsed,
		SessionID:                  subSessionID,
	}
	return a.finishSubtaskResult(subCtx, res, spec.Name, subSessionID, streamParkIDs)
}

// billSubtaskTurn resolves served-first pricing for one committed
// subtask turn, appends it as side usage unless skipParentUsage is set,
// and returns (billedModel, requestedModelIfDifferent, costUSD).
func (a *Agent) billSubtaskTurn(requestedModel string, u usage.TurnUsage, skipParentUsage bool) (string, string, float64) {
	billedModel, pricing := a.resolvePrice(u.ModelVersion, requestedModel)
	u.RequestedModel = requestedModel
	var diffRequested string
	if billedModel != "" && billedModel != requestedModel {
		diffRequested = requestedModel
	}
	if a.tracker != nil && !skipParentUsage {
		// Side usage, not a conversation turn (#1191): it counts toward
		// Totals and cost ceilings without replacing Last().
		turn := a.tracker.AppendSideUsage(billedModel, u, pricing)
		return billedModel, diffRequested, turn.CostUSD
	}
	return billedModel, diffRequested, pricing.CostUSDForTurn(u)
}

const subtaskPostExpiryParkReadTimeout = 2 * time.Second

func (a *Agent) finishSubtaskResult(
	lookupCtx context.Context,
	res SubtaskResult,
	subtaskName, subSessionID string,
	streamParkIDs []string,
) (SubtaskResult, error) {
	if pendingIDs := pendingSubtaskInterruptIDs(lookupCtx, a.sessionService, a.appName, a.userID, subSessionID, streamParkIDs); len(pendingIDs) > 0 {
		res.Truncated = false
		res.PendingApproval = true
		res.PendingInterruptID = pendingIDs[0]
		return res, &SubtaskPendingApprovalError{
			SubtaskName:  subtaskName,
			SessionID:    subSessionID,
			InterruptIDs: pendingIDs,
		}
	}
	return res, nil
}

func appendSubtaskEventParkIDs(ids []string, ev *session.Event) []string {
	if ev == nil || ev.Partial {
		return ids
	}
	if cp := extractChildConfirmationPark(ev); cp != nil && cp.interruptID != "" {
		ids = appendUniqueString(ids, cp.interruptID)
	}
	if ev.RequestedInput != nil && ev.RequestedInput.InterruptID != "" {
		ids = appendUniqueString(ids, ev.RequestedInput.InterruptID)
	}
	for _, lrID := range ev.LongRunningToolIDs {
		if lrID != "" {
			ids = appendUniqueString(ids, lrID)
		}
	}
	return ids
}

func appendUniqueString(dst []string, s string) []string {
	for _, existing := range dst {
		if existing == s {
			return dst
		}
	}
	return append(dst, s)
}

func pendingSubtaskInterruptIDs(ctx context.Context, svc session.Service, appName, userID, subSessionID string, streamFallback []string) []string {
	if svc != nil {
		resp, err := svc.Get(ctx, &session.GetRequest{
			AppName:   appName,
			UserID:    userID,
			SessionID: subSessionID,
		})
		if err == nil && resp != nil && resp.Session != nil {
			parks := eventlog.ScanPendingParks(resp.Session.Events())
			if len(parks) == 0 {
				return nil
			}
			out := make([]string, 0, len(parks))
			for _, p := range parks {
				if p.InterruptID != "" {
					out = appendUniqueString(out, p.InterruptID)
				}
			}
			return out
		}
	}
	return streamFallback
}

// recordSubtaskUsage bumps the Agent's subtask counters that
// ContextStats surfaces. Called once per RunSubtask after the
// per-event totals are summed. Safe to call with zeros — the
// subtask still happened (caller can show it in /context as a
// count even when usage tracking was off).
func (a *Agent) recordSubtaskUsage(inputTokens, outputTokens int, costUSD float64) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.subtaskCount++
	a.subtaskInputTokens += inputTokens
	a.subtaskOutputTokens += outputTokens
	a.subtaskCostUSD += costUSD
	a.mu.Unlock()
}

// lastEventWasTurnComplete is a stub for the "did we naturally
// finish vs hit the cap on the last completed turn" question.
// The current loop sets turnComplete=true whenever any TurnComplete
// fires, so we can't actually distinguish; for now, treat
// "hit the cap exactly" as natural completion (a subtask that
// uses every budget turn AND produces a final response on its
// last allowed turn IS a complete subtask, not a truncated one).
// If we need real truncation detection later, track a separate
// flag inside the loop.
func lastEventWasTurnComplete(turnsUsed, maxTurns int) bool {
	return turnsUsed >= maxTurns
}
