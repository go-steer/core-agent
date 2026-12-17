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

// Package agent is the core runtime hub built on the Google ADK runner,
// coordinating multi-turn LLM execution, streaming, tool gating, compaction,
// checkpoints, guardrails, usage/cost budgets, and durable sessions.
//
// Callers construct an Agent with New and drive turns via Run (with optional
// durable eventlog-backed session services, permission gates, model/task
// routing, and remote-attach event emission).
package agent

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"iter"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/genai"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"

	"github.com/go-steer/core-agent/v3/pkg/approval"
	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/auth"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/memory"
	"github.com/go-steer/core-agent/v3/pkg/models"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/pricing"
	"github.com/go-steer/core-agent/v3/pkg/tools"
	"github.com/go-steer/core-agent/v3/pkg/usage"
	"github.com/go-steer/core-agent/v3/pkg/watchdog"
)

// DefaultAppName tags this process in the ADK runner. Telemetry and
// session stores key off this; override with WithAppName when embedding
// in a host that wants its own identity.
const DefaultAppName = "core-agent"

// The system prompt is assembled from ordered LAYERS, stable →
// volatile (docs/archive/system-prompt-layering-design.md, #459):
//
//	1. CoreInstruction        — always (harness contract + unenforced safety invariants)
//	2. provider quirks        — selected from the model identifier and enabled tool surface; WithoutProviderQuirks suppresses
//	3. mode overlay           — InteractiveOverlay (default) or AutonomousOverlay via WithMode
//	4. user memory            — WithUserInstruction (the pkg/instruction loader's output)
//	5. consumer/operator text — WithExtraInstruction (repeatable), config append_system_prompt, flags
//
// Later layers are more specific and, by ordinary instruction-following
// convention, win on conflict — a project's AGENTS.md can override the
// interactive overlay's communication defaults, but nothing silently
// overrides the compaction contract short of a WithInstruction full
// replace. Stable-first ordering is also the prompt-cache-friendly
// ordering: editing project memory never invalidates the cached core.
//
// Admission test for CoreInstruction (do not add lines that fail it):
// (1) harness contract the model cannot discover by looking, or
// (2) a safety invariant the runtime does not yet enforce, carrying a
// marked exit path for when it does. Everything else goes in quirks,
// overlays, tool descriptions, or user layers.

// CoreInstruction is layer 1 — the always-on core. Two items, both
// harness contract: the dispatch fact (read-only tools run
// concurrently; the runtime serializes state-mutating tools — the
// #460 enforcement whose landing DELETED the old edit-sequencing
// prompt rule, exactly per its marked exit path) and the
// compaction/handover contract (the paragraph spawned subagents
// were silently losing pre-#459).
const CoreInstruction = `Independent tool calls issued in the same response may execute concurrently; the runtime serializes state-mutating tools so writes cannot race. A call that depends on another call's result must go in a later response — results are never visible to sibling calls in the same response.

Earlier conversation may have been summarized into context for you in one of two shapes: "[Conversation compacted…]" framing (we hit the context wall mid-task and the prior turns were condensed), or "[The prior task is complete…]" framing (the prior task closed cleanly and a handover record replaces its history). Both arrive wrapped at the start of your context, both are authoritative shared history. Read FROM them when the user references prior work — what was discussed, what files were touched, what was decided — rather than re-running tools to rediscover what's already recorded there. The conversation continues in both cases; treat the framing as picking up an in-progress session, not as a fresh start.`

// GeminiParallelismQuirk is the full-suite reference text for the
// layer-2 provider quirk applied to Gemini-family models (model
// identifier containing "gemini").
//
// agent.New and RunSubtask tailor the injected quirk to the agent's
// enabled tool surface (#1608): file, grep, shell, and edit examples are
// included only when the corresponding built-in tools are registered,
// the "When investigating code, " lead-in is dropped for deployment
// neutrality (#909), non-builtin/MCP-only agents receive generic
// parallel-call guidance, and tool-less agents omit the quirk altogether.
//
// Probe evidence (dev/parallel-probe/): Gemini-3.1-pro-preview-
// customtools without this mandate never batched across 65 search
// turns; Claude models are "less affected, marginal benefit" and get
// no quirks. Retire this when a probe rerun shows the provider no
// longer needs the exhortation.
const GeminiParallelismQuirk = `Execute multiple independent tool calls in parallel when feasible — searching, reading files, independent shell commands, or editing different files. When investigating code, if you need to read multiple files or grep multiple directories, issue all the tool calls in a single response; do not execute them one by one.`

// InteractiveOverlay is layer 3a — the default mode overlay.
// Disposition only: a present user can redirect cheaply, so narrate
// before non-trivial work and ask focused questions when genuinely
// blocked. No tool names (tool mechanics live in tool descriptions).
const InteractiveOverlay = `A user is present. Before starting non-trivial work — multi-file edits, architectural choices, asks with multiple valid approaches — say what you're about to do in a sentence or two so they can redirect cheaply; skip the preamble for trivial asks. When blocked on a decision only the user can make, ask one focused question rather than guessing. Report outcomes plainly, including failures and steps you skipped.`

// AutonomousOverlay is layer 3b — selected by WithMode(ModeAutonomous).
// The narrate-before-acting line is deliberately here: the
// eventlog/OTel trace is a runtime property of every autonomous
// deployment, and stated intent is what makes a burst of tool calls
// legible in that record. The no-clarification line is scoped to
// questions in OUTPUT TEXT; a deliberately installed ask channel
// (tools.NewAskUserTool with a live prompter) carries its own
// exception in its tool description.
const AutonomousOverlay = `You are operating autonomously: no human reads your output in real time, and questions posed in it go unanswered — do not ask for clarification in your responses. Proceed on reversible actions that follow from the goal; gather missing information with your tools instead of asking, and prefer a recorded reasonable assumption over stalling. Before each multi-step or consequential series of actions, state in a sentence or two what you are about to do and why — nobody will approve it; your output is the audit record of the run. Verify your work before declaring it done: run the checks that exist rather than asserting success. End your turn only when the goal is complete or blocked on something no tool can resolve, and say which.`

// DefaultInstruction is the pre-#459 monolithic prompt, retained as
// a compositional alias through the v3.x series (deleted at v4.0
// alongside WithSystemInstructionPrefix). Close to today's semantics
// minus the persona and plan-sketch lines — see the disposition table
// in docs/archive/system-prompt-layering-design.md.
//
// Deprecated: build with the layer options (WithMode,
// WithExtraInstruction, WithUserInstruction) instead of composing
// against this constant. Removed in v4.0.
const DefaultInstruction = CoreInstruction + "\n\n" + InteractiveOverlay

// Mode selects the layer-3 overlay: how the agent should carry
// itself given who (if anyone) is watching. Set where the agent is
// built — drivers never mutate a caller-supplied agent (the
// autonomous driver warns when it sees an interactive-mode agent;
// see autonomous.Run).
type Mode int

const (
	// ModeInteractive (the default): a user is present and can
	// redirect / answer questions.
	ModeInteractive Mode = iota
	// ModeAutonomous: nobody reads output in real time; narrate for
	// the audit record and never ask questions in output text.
	ModeAutonomous
)

// assembleInstruction builds the layered system prompt for modelName
// (docs/archive/system-prompt-layering-design.md): core → provider quirks →
// mode overlay → user memory → extras, blank-line joined, empty
// layers omitted. Shared by agent.New and RunSubtask (which builds
// its llmagent directly).
func assembleInstruction(modelName string, mode Mode, noQuirks bool, surface quirkToolSurface, userInstruction string, extras []string) string {
	layers := make([]string, 0, 4+len(extras))
	layers = append(layers, CoreInstruction)
	if !noQuirks {
		layers = append(layers, providerQuirks(modelName, surface)...)
	}
	switch mode {
	case ModeAutonomous:
		layers = append(layers, AutonomousOverlay)
	default:
		layers = append(layers, InteractiveOverlay)
	}
	if userInstruction != "" {
		layers = append(layers, userInstruction)
	}
	layers = append(layers, extras...)
	return joinLayers(layers)
}

// providerQuirks selects the layer-2 workarounds for a model identifier
// and enabled tool surface (#1608). Quirk admission requires probe
// evidence cited on the quirk const, and each quirk names its models so
// it can be retired when the provider improves. Claude models get no
// quirks today.
func providerQuirks(modelName string, surface quirkToolSurface) []string {
	if isGeminiModel(modelName) {
		if q := geminiParallelismQuirk(surface); q != "" {
			return []string{q}
		}
	}
	return nil
}

// joinLayers blank-line-joins the non-empty layers — no headers, no
// placeholders (the instruction loader emits its own scope headers
// inside layer 4).
func joinLayers(layers []string) string {
	out := make([]string, 0, len(layers))
	for _, l := range layers {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n\n")
}

// literalInstruction wraps an assembled system prompt so ADK treats it
// as text rather than as a template (#1139).
//
// llmagent.Config has two instruction fields and they are not two
// spellings of one thing. Instruction is documented as a template:
// ADK's instructionsRequestProcessor runs InjectSessionState over it on
// every request, `{key_name}` matching `^[a-zA-Z_][a-zA-Z0-9_]*$` is
// looked up in session state, and a key that does not exist is an
// ERROR, not a passthrough. InstructionProvider takes precedence when
// both are set and substitutes nothing.
//
// Layer 4 of what we assemble is an operator's AGENTS.md / CLAUDE.md /
// GEMINI.md, read off disk and never written as a template. A bare
// `{word}` in that prose therefore killed every turn of the session
// before a token was sent, with an error naming no file and no token —
// and the shape that triggers it is exactly how a shell variable gets
// written in documentation: `"${CORE_AGENT}"` trims to a valid state
// name. `{word?}` is quieter and no better, silently substituting the
// empty string. `{1,64}` and `{ return y }` are safe only because they
// fail the identifier regex.
//
// Nothing is lost by refusing the templating. No instruction file in
// the tree used it, and nothing in pkg/ or cmd/ ever writes session
// state, so no placeholder could have resolved. Deliberate templating
// in operator prose would need to be an opt-in with syntax someone
// chose, not a property of every markdown file we read.
//
// The closure ignores its context on purpose: the prompt is assembled
// once at construction and the provider exists to DISABLE per-request
// rewriting, not to enable it. Anything that genuinely varies per
// request belongs in a layer, not in a placeholder — and see
// docs/archive/anthropic-prompt-caching-design.md, where a system prefix that
// changes per request also costs every prompt-cache hit.
func literalInstruction(s string) llmagent.InstructionProvider {
	return func(adkagent.ReadonlyContext) (string, error) { return s, nil }
}

// DefaultSchedulingInstruction is the composable system-instruction
// constant for autonomous loops that have a tools.Scheduler installed
// (via RunAutonomous's WithScheduler option, or per-subagent via
// BackgroundAgentManager). It covers the cross-cutting cadence and
// state-persistence guidance that doesn't fit in the schedule_next_turn
// tool's per-call description.
//
// Opt-in by composition — the autonomous driver does NOT inject this
// automatically. Recommended consumer usage:
//
//	agent.New(m,
//	    agent.WithInstruction(
//	        agent.DefaultInstruction + "\n\n" +
//	        agent.DefaultSchedulingInstruction + "\n\n" +
//	        myConsumerInstruction,
//	    ),
//	    agent.WithTools(...),
//	)
//
// See docs/archive/scheduled-monitoring-design.md for the design rationale
// and the matching tool-description text (Layer 1 of the steering
// pattern).
const DefaultSchedulingInstruction = `When running a paced loop with schedule_next_turn:

1. Default to slow cadences. Most monitoring tasks tolerate 5-15 minute gaps; some tolerate hours. Cost scales linearly with wake frequency — start slow and tighten only when you observe active anomalies.

2. Adaptive cadence is encouraged. When you see anomalies in flight, shorten the cadence for the next few turns to track resolution. When the system has been quiet for several cycles, lengthen the cadence again.

3. State does not survive a defer except in the eventlog. The conversation context resets between turns; only files you wrote and todo entries you created persist. To carry a baseline ("deployments I saw last scan", "error counts at last poll") across turns, write it to a file or todo entry on this turn and read it back on the next.

4. The next_prompt is a hook, not a full restatement. Keep it short and action-oriented ("rescan and diff vs baseline.json"). The original goal and your system instructions are already in the next turn's context.

5. Don't call schedule_next_turn and report_done in the same turn. If you do, report_done wins and the loop exits.`

const (
	defaultUserID    = "local"
	defaultSessionID = "default"
)

// Agent is the wrapper around an ADK llmagent + runner. One Agent
// represents one configured LLM-driven role.
type Agent struct {
	inner          adkagent.Agent
	runner         *runner.Runner
	sessionService session.Service
	eventLog       *eventlog.Handle
	tools          []tool.Tool
	streaming      adkagent.StreamingMode
	thinkingLevel  string
	appName        string
	agentName      string
	// priorSuccess is marked once a model call in this session has
	// succeeded, and rides every turn's context so the provider's retry
	// policy can see it (#1247; prior_success.go). Nil on
	// hand-constructed Agents, which is valid and never succeeded.
	priorSuccess *models.PriorSuccess
	// invocationHist + toolInstrumenter are the #338 gen_ai.*
	// instruments; both are non-nil after New (noop-backed when
	// metrics are off; nil only on hand-constructed Agents, which
	// the record sites guard against). toolInstrumenter is reused
	// by RunSubtask so subtask tool calls land in the same
	// histogram. metricAgentName is the low-cardinality
	// gen_ai.agent.name attribute value (see WithMetricAgentName).
	invocationHist   metric.Float64Histogram
	toolInstrumenter *tools.DurationInstrumenter
	metricAgentName  string
	// meterProvider is the resolved MeterProvider these instruments were
	// built from (WithMeterProvider, else the process-global at New).
	// Stored so subagent construction sites can inherit it — a
	// background spawn threads it into the spawned agent's New so an
	// embedder's non-global provider propagates down the tree instead of
	// silently falling back to the global.
	meterProvider metric.MeterProvider
	// compactionsDone / checkpointsDone are process-lifetime metric
	// counters (#338), incremented on successful Compact/Checkpoint.
	// Deliberately not derived from ContextStats: the eventlog scan
	// is O(events) per read and its count survives restarts — the
	// wrong shape for an ObservableCounter.
	compactionsDone atomic.Int64
	checkpointsDone atomic.Int64
	// pendingInterruptAudit is set by MarkInterruptPending (the agent
	// side of wire.InterruptSelfAuditor) when an operator interrupt
	// fires, and drained in the post-turn cleanup once the interrupted
	// turn has fully unwound — the one window with no live runner handle
	// racing the audit write (#565). Atomic: set from the /interrupt
	// handler goroutine, read/cleared from the turn goroutine.
	pendingInterruptAudit atomic.Bool
	// approverTask is the operator-sent text the auto-mode approver
	// judges calls against (#1175 decision 6), oldest first. Only kept
	// when the gate has an approver; see approver_context.go.
	approverTaskMu sync.Mutex
	approverTask   []string
	// watchdogAlertCounter is the sync core_agent.watchdog.alerts
	// instrument; counted in drainWatchdogAlerts.
	watchdogAlertCounter metric.Int64Counter
	description          string
	userID               string
	sessionID            string
	model                adkmodel.LLM
	modelName            string
	mode                 Mode
	gate                 *permissions.Gate
	bgMgr                SubagentManager
	// subagentToolNames is the resolved name of each declarative subagent
	// tool registered via WithSubagents. Read by SubagentNames() to drive
	// the operator "subagent" tool-source classification (#627).
	subagentToolNames []string
	// subagentMaxDepth is this agent's recursion cap when wrapped as a
	// subagent tool (set via WithSubagentMaxDepth). Read by a parent's
	// WithSubagents resolution; 0 = substrate default.
	subagentMaxDepth int
	// subagentDescription is the parent-facing tool description used when
	// this agent is exposed as a subagent tool (set via
	// WithSubagentDescription). Kept separate from description (which feeds
	// ADK's llmagent.Config.Description and therefore identityRequestProcessor)
	// so parent routing prose is never echoed into the child's own system
	// instruction (#1607).
	subagentDescription string
	// subagentBudgets bounds one delegation to this agent when it is
	// wrapped as a subagent tool (set via WithSubagentBudgets). Read by
	// a parent's WithSubagents resolution; zero = unbounded.
	subagentBudgets      SubagentBudgets
	subagentMode         SubagentMode
	subagentInheritInput bool
	outputSchema         *genai.Schema
	lastTriggerInputMu   sync.Mutex
	lastTriggerInput     string
	// billingBackend is the backend that bills this agent's model
	// (WithBillingBackend); "" means the process backend.
	billingBackend    string
	pricingCatalog    *pricing.Catalog
	inbox             *inbox
	wake              *wakeSignal
	tracker           *usage.Tracker
	sideUsageTrackers []*usage.Tracker
	compactor         Compactor
	checkpointer      Checkpointer

	// Session title (see session_title.go). titleModel is the cheap-tier
	// model titling prefers, nil to use the parent's. titleAttempted is
	// the one-shot latch: generation fires at most once per session, so
	// a provider outage costs one wasted call rather than one per turn.
	// titleMu is its own lock rather than the general mu below because
	// the attach layer reads the title from an HTTP handler while a turn
	// goroutine may be writing it, and mu is held across paths titling
	// has no business blocking on.
	titleMu        sync.Mutex
	sessionTitle   string
	titleAttempted bool
	titleModel     adkmodel.LLM
	titleDisabled  bool
	// memory is WithMemory's resolved state; nil when memory is off (#948).
	memory *agentMemory

	// operatorEmit is the typed operator-event callback set by the
	// broadcaster on first subscribe (see the attach package's broadcaster Subscribe).
	// Nil when no SSE client is connected — the emit() helper drops
	// events to the floor in that case (no consumer = no work).
	// Guarded by emitMu so the broadcaster can swap or clear it
	// without racing the agent's per-turn emit calls.
	emitMu       sync.Mutex
	operatorEmit func(eventType string, payload any)

	// mu guards cancelInFlight + compactionPending + checkpoint
	// flags + subtask counters. Held only across short store-and-
	// clear operations; never across an LLM call.
	mu                   sync.Mutex
	cancelInFlight       context.CancelFunc
	cancelInFlightGen    uint64 // generation of the currently-registered cancel (0 = none)
	cancelSeq            uint64 // monotonic issuer for cancel generations (#359)
	lastDrainedIDs       []string
	lastTurnReachedDrain bool
	// Pause gate (see pause.go + docs/archive/operator-interrupt-design.md).
	// pauseCh non-nil IS the "paused" signal; Run blocks on it before
	// starting a turn and Resume closes it. The rest is the operator-
	// facing projection surfaced through PauseState.
	pauseCh            chan struct{}
	pauseSince         time.Time
	pauseReason        string
	pauseInterrupted   bool
	compactionPending  bool
	compactionAfterCut bool // true when compactionPending was armed by an in-turn context cut (#1298)
	compactionFailures int  // consecutive failed auto-compactions; drives backoff (#356)
	compactionCooldown int  // turns to skip before the next auto-compaction attempt (#356)
	// Degraded-mode latches (#974). Each condition announces itself
	// once per process: both describe a state rather than an attempt,
	// and a state re-announced every turn is one operators filter out.
	warnedUnknownWindow   bool   // the assumed-context-window notice has been emitted
	warnedMechanical      bool   // the mechanical-compaction notice has been emitted
	checkpointRequested   bool   // flipped by mark_task_done tool handler during a turn
	checkpointPending     bool   // promoted from checkpointRequested by post-turn hook
	pendingCheckpointNote string // detail from the mark_task_done call (or /done arg)
	// Subtask counters surface through ContextStats so /context can
	// show how much of the parent's reported cost came from
	// Mechanism-B subtasks vs parent turns. usage.Tracker bundles
	// both into one totals view because pricing per-turn doesn't
	// know whether the turn came from a subtask; these counters
	// give us the breakdown without touching the tracker.
	subtaskCount        int
	subtaskInputTokens  int
	subtaskOutputTokens int
	subtaskCostUSD      float64
	// Cumulative internal LLM usage (compaction summarizer, checkpoint,
	// /btw, session title) recorded directly by this Agent via
	// recordInternalLLMUsage (#1298). Exposed via InternalLLMUsage() so
	// multi-turn drivers fold only this agent's own internal spend in O(1)
	// without scanning shared usage.Tracker histories.
	internalInputTokens  int
	internalOutputTokens int
	internalCostUSD      float64

	// Guardrail configuration (WithCostCeiling, WithWatchdog,
	// WithWatchdogEnforce, WithWatchdogFeedback). Runtime latches,
	// streaks, preflight books, durability queue, and wake-fence state
	// live on the embedded guardrailState (#1389; see turn_outcome.go).
	costCeiling      CostCeiling
	dailySpendSource func(context.Context) (float64, error)
	dailyClock       func() time.Time
	watchdog         watchdog.Watchdog
	onWatchdogAlert  func(watchdog.Alert)
	watchdogEnforce  bool
	watchdogFeedback bool
	guardrailState

	// Event hook (WithEventHook). Optional callbacks that observe
	// session events as they stream (onEvent) and once per turn from
	// the post-turn cleanup (onTurnEnd). Both nil = no-op. The
	// pkg/hooks Dispatcher plugs its methods in here to fan events
	// out to operator-configured shell commands.
	onEvent   func(*session.Event)
	onTurnEnd func()

	// maxWallclock bounds the wall-clock duration of each Run invocation
	// (WithMaxWallclock). Zero or negative means unbounded.
	maxWallclock time.Duration

	// maxSteps bounds the number of tool-call cycles within a single Run /
	// RunWithContents turn (WithMaxSteps, #1500). Zero or negative means
	// unbounded. When finalReport is true (WithFinalReport), reaching
	// maxSteps grants one additional model call, with tools withdrawn and a
	// user-role synthesis nudge, before stopping the turn.
	maxSteps    int
	finalReport bool

	// plugins and subRunWrapper are stored so synchronous subagents
	// (subagent.go), subtasks (subtask.go), and background spawns inherit the
	// parent's ADK runner plugins (internal/effects, pkg/approval) and
	// effects.WrapSubRunner wrapping (#1593).
	plugins       []*plugin.Plugin
	subRunWrapper SubRunWrapper

	// isolatedWorktree, when non-empty, binds every turn of this Agent to an
	// isolated git worktree directory via permissions.WithIsolatedWorktree and
	// fails closed if the worktree directory is unavailable on disk.
	isolatedWorktree string
}

// RunnerRunFunc matches the execution signature of *runner.Runner.Run.
type RunnerRunFunc = func(ctx context.Context, userID, sessionID string, msg *genai.Content, cfg adkagent.RunConfig, opts ...runner.RunOption) iter.Seq2[*session.Event, error]

// SubRunWrapper wraps a synchronous subagent or subtask runner's Run call
// (for example via internal/effects.WrapSubRunner) so mutating intents raised
// during the sub-run are recorded against the parent session (#1593).
type SubRunWrapper func(parentSessionID, specialist string, run RunnerRunFunc) RunnerRunFunc

// Option mutates Agent construction. Use the With* helpers below.
type Option func(*options)

type options struct {
	appName                string
	name                   string
	description            string
	descriptionSet         bool
	subagentDescription    string
	subagentDescriptionSet bool
	instruction            string
	// instructionExplicit records that WithInstruction (or the
	// deprecated prefix path) supplied a full replacement — layers
	// 1–3 are skipped; layers 4–5 still append (#459).
	instructionExplicit bool
	mode                Mode
	userInstruction     string
	extraInstructions   []string
	noQuirks            bool
	streaming           adkagent.StreamingMode
	thinkingLevel       string
	userID              string
	sessionID           string
	tools               []tool.Tool
	toolsets            []tool.Toolset
	plugins             []*plugin.Plugin
	subRunWrapper       SubRunWrapper
	isolatedWorktree    string
	sessionService      session.Service
	eventLog            *eventlog.Handle
	subagents           []*Agent
	// subagentToolNames is the resolved tool name of each subagent
	// registered via WithSubagents, captured during construction. Backs
	// the parent's SubagentNames() accessor — which drives the "subagent"
	// tool-source classification on operator surfaces (#627) — so the
	// classification stays correct even when background spawning is off
	// (--no-background-agents nils the manager, but the sync subagent
	// tools still exist).
	subagentToolNames []string
	// subagentMaxDepth is this agent's own recursion cap when it is
	// wrapped as a subagent tool (WithSubagentMaxDepth). Read by the
	// PARENT's WithSubagents resolution, not used when this agent runs
	// as a parent. 0 = substrate default.
	subagentMaxDepth int
	// subagentBudgets is this agent's own per-delegation cap when it is
	// wrapped as a subagent tool (WithSubagentBudgets). Like
	// subagentMaxDepth, it is read by the PARENT at construction and is
	// inert when this agent runs as a parent.
	subagentBudgets          SubagentBudgets
	subagentMode             SubagentMode
	subagentInheritInput     bool
	outputSchema             *genai.Schema
	beforeModelCallbacks     []llmagent.BeforeModelCallback
	afterModelCallbacks      []llmagent.AfterModelCallback
	disallowTransferSet      bool
	disallowTransferToParent bool
	disallowTransferToPeers  bool
	// billingBackend prices this agent's own model calls
	// (WithBillingBackend). "" falls back to the process backend
	// usage.SetBackend installed, which is right whenever the agent
	// runs on the daemon's provider.
	billingBackend    string
	pricingCatalog    *pricing.Catalog
	bgMgr             SubagentManager
	gate              *permissions.Gate
	tracker           *usage.Tracker
	sideUsageTrackers []*usage.Tracker
	compactor         Compactor
	checkpointer      Checkpointer
	noMarkTaskDone    bool
	costCeiling       CostCeiling
	dailySpendSource  func(context.Context) (float64, error)
	maxWallclock      time.Duration
	maxSteps          int
	finalReport       bool
	watchdog          watchdog.Watchdog
	onWatchdogAlert   func(watchdog.Alert)
	watchdogEnforce   bool
	watchdogFeedback  bool
	onEvent           func(*session.Event)
	onTurnEnd         func()
	postConstruct     func(*Agent)
	meterProvider     metric.MeterProvider
	metricAgentName   string
	titleModel        adkmodel.LLM
	titleDisabled     bool
	// memoryRouter / memorySettings are WithMemory's values, resolved
	// in New by wireMemory once the gate is known (#948).
	memoryRouter   *memory.Router
	memorySettings MemorySettings
}

func defaultOptions() options {
	return options{
		appName:     DefaultAppName,
		name:        "core_agent",
		description: "core-agent conversational agent",
		streaming:   adkagent.StreamingModeSSE,
		userID:      defaultUserID,
		sessionID:   defaultSessionID,
	}
}

func applyOptions(opts []Option) options {
	o := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	// When configured as a subagent with WithSubagentDescription and no
	// explicit WithDescription, clear the default top-level description so
	// ADK's identity processor omits "The description about you is ..." from
	// the child's own system prompt (#1607).
	if o.subagentDescriptionSet && !o.descriptionSet {
		o.description = ""
	}
	return o
}

// WithAppName overrides the AppName handed to the ADK runner. Useful
// when embedding so telemetry and session stores can distinguish
// multiple agents inside one binary.
func WithAppName(s string) Option { return func(o *options) { o.appName = s } }

// WithName overrides the agent's display name (visible in OTEL spans).
func WithName(s string) Option { return func(o *options) { o.name = s } }

// WithDescription overrides the agent's description (fed to ADK's
// llmagent.Config.Description and Agent.Description / agent cards).
// For router-facing prose shown to a parent model when this agent is
// exposed as a subagent tool, use WithSubagentDescription instead so
// ADK's identity processor does not inject parent delegation guidance
// into the subagent's own system prompt (#1607).
func WithDescription(s string) Option {
	return func(o *options) {
		o.description = s
		o.descriptionSet = true
	}
}

// WithSubagentDescription sets the parent-facing tool description used
// when THIS agent is exposed as a subagent tool via WithSubagents or
// NewSubagentTool, without forwarding it to ADK's llmagent.Config.Description
// (#1607).
//
// ADK's identityRequestProcessor appends llmagent.Config.Description to the
// agent's own system instruction ("The description about you is ...").
// Subagent descriptions are written for the parent router ("Delegate here
// whenever..."), so passing them via WithDescription causes the child model
// to read instructions telling it to delegate to itself.
//
// When WithSubagentDescription is set without an explicit WithDescription,
// the underlying ADK llmagent receives an empty Description (instead of the
// default top-level description) so ADK omits the description clause from
// the child's identity block while keeping its name. Pass both
// WithSubagentDescription and WithDescription to supply a distinct
// child-facing identity description alongside the parent tool description.
func WithSubagentDescription(s string) Option {
	return func(o *options) {
		o.subagentDescription = s
		o.subagentDescriptionSet = true
	}
}

// WithInstruction replaces the assembled system instruction wholesale
// — the full-replace escape hatch. Layers 1–3 (core, provider quirks,
// mode overlay) are skipped ENTIRELY; you take on the harness
// contract yourself (compaction summaries, parallel-dispatch rules —
// tool-use degradation is on you). Layers 4–5 (WithUserInstruction /
// WithExtraInstruction) still append after the replacement so a
// custom base can compose with operator appends.
func WithInstruction(s string) Option {
	return func(o *options) {
		o.instruction = s
		o.instructionExplicit = true
	}
}

// WithMode selects the layer-3 overlay (default ModeInteractive).
// Autonomous consumers — anything driving the agent with no human
// reading output in real time — should set ModeAutonomous where they
// build the agent; the in-tree spawn paths (background subagents,
// RunSubtask, remote spawn) do.
func WithMode(m Mode) Option { return func(o *options) { o.mode = m } }

// WithExtraInstruction appends s as a layer-5 block (repeatable —
// each call appends another blank-line-separated block, in call
// order). The encouraged customization path: the harness contract
// and mode overlay stay intact underneath. Empty strings are
// dropped.
func WithExtraInstruction(s string) Option {
	return func(o *options) {
		if s == "" {
			return
		}
		o.extraInstructions = append(o.extraInstructions, s)
	}
}

// WithUserInstruction installs the pkg/instruction loader's output
// as layer 4 (user memory: AGENTS.md and friends). Deliberately
// AFTER the core/overlay layers — user instructions take precedence
// over our defaults by ordinary instruction-following convention,
// and the stable-first ordering keeps the cached core prefix intact
// across memory edits (this inverts the deprecated
// WithSystemInstructionPrefix arrangement on purpose).
func WithUserInstruction(s string) Option {
	return func(o *options) { o.userInstruction = s }
}

// WithoutProviderQuirks suppresses layer 2 — for consumers that have
// measured their model doesn't need the workarounds, or that are
// running their own probes.
func WithoutProviderQuirks() Option { return func(o *options) { o.noQuirks = true } }

// WithStreaming overrides the streaming mode. Default is StreamingModeSSE
// (required to receive Partial events).
func WithStreaming(m adkagent.StreamingMode) Option {
	return func(o *options) { o.streaming = m }
}

// WithSession overrides the user/session IDs handed to the ADK runner.
// Reuse the same pair across Run() calls to preserve conversation history.
func WithSession(userID, sessionID string) Option {
	return func(o *options) { o.userID = userID; o.sessionID = sessionID }
}

// WithTools registers a set of tools the agent may call. Order is
// preserved but immaterial; ADK keys tools by Name.
func WithTools(ts []tool.Tool) Option {
	return func(o *options) { o.tools = append(o.tools, ts...) }
}

// WithToolsets registers groups of tools (MCP servers, skills, etc.).
// Each Toolset implements google.golang.org/adk/v2/tool.Toolset and is
// passed to llmagent.Config.Toolsets.
func WithToolsets(ts []tool.Toolset) Option {
	return func(o *options) { o.toolsets = append(o.toolsets, ts...) }
}

// WithMaxWallclock sets a per-turn wall-clock timeout applied to each
// Run invocation. Zero or negative disables the timeout.
func WithMaxWallclock(d time.Duration) Option {
	return func(o *options) { o.maxWallclock = d }
}

// WithMaxSteps sets a per-turn tool-call cycle cap applied to each Run or
// RunWithContents invocation (#1500). Zero or negative disables the cap.
// When the agent reaches n tool-call cycles in a single turn and attempts
// another model call, the turn is stopped (or, when paired with
// WithFinalReport(true), granted one final model call, with tools
// withdrawn, to synthesize findings gathered so far).
func WithMaxSteps(n int) Option {
	return func(o *options) { o.maxSteps = n }
}

// WithFinalReport configures whether hitting WithMaxSteps grants one
// final model call with a user-role synthesis nudge rather than stopping
// the turn immediately (#1500). The call keeps the tool declarations the
// turn was sent with and withdraws the tools through function calling
// NONE, so models that bind thinking to the declared tool set (Claude
// 5.5) accept the turn's replayed thinking (#1623).
func WithFinalReport(enabled bool) Option {
	return func(o *options) { o.finalReport = enabled }
}

// IsolatedWorktreeStateKey is the durable session state key holding the
// isolated git worktree directory provisioned for a background subagent
// session. Session rebuild paths (such as compose.ReproduceAgent when an
// operator approves a parked child write via A2A) read this key and pass
// WithIsolatedWorktree so relative paths and worktree boundary checks stay
// confined to the child worktree rather than falling back to process cwd.
const IsolatedWorktreeStateKey = "core_agent_isolated_worktree"

// WithIsolatedWorktree binds every turn executed on this Agent to dir via
// permissions.WithIsolatedWorktree. If dir is missing or not a directory when
// a turn begins, the turn fails closed with an error rather than falling back
// to the process working directory.
func WithIsolatedWorktree(dir string) Option {
	return func(o *options) {
		o.isolatedWorktree = strings.TrimSpace(dir)
	}
}

// WithPlugins registers ADK runner plugins (such as pkg/approval and
// internal/effects) on the agent's underlying runner.Config.PluginConfig.
// Nil entries are ignored.
func WithPlugins(plugins ...*plugin.Plugin) Option {
	return func(o *options) {
		for _, p := range plugins {
			if p != nil {
				o.plugins = append(o.plugins, p)
			}
		}
	}
}

// WithSubRunWrapper installs a wrapper applied to every synchronous subagent
// (subagent.go) and subtask (subtask.go) runner.Run invocation, and inherited
// by background subagents (#1593).
func WithSubRunWrapper(w SubRunWrapper) Option {
	return func(o *options) { o.subRunWrapper = w }
}

// WithSessionService overrides the session.Service handed to the ADK
// runner. The default is session.InMemoryService(), which loses all
// state when the process exits. Pass a durable Service (typically the
// one returned by eventlog.Open(...).Service when wiring the audit
// log + crash-resume substrate) to persist sessions across runs.
//
// The supplied Service is also exposed via Agent.SessionService() so
// callers can query session state directly without keeping their own
// reference. Passing nil restores the default.
func WithSessionService(s session.Service) Option {
	return func(o *options) { o.sessionService = s }
}

// WithEventLog wires an eventlog.Handle into the agent — the Handle's
// Service becomes the agent's session.Service (so every event lands
// in the durable log), and the Handle is stored on the agent so
// callers can reach back to it for replay/watch via
// Agent.EventLog().
//
// Equivalent to WithSessionService(h.Service) plus a stash of the
// Handle for later access; passing nil is a no-op.
func WithEventLog(h *eventlog.Handle) Option {
	return func(o *options) {
		if h == nil {
			return
		}
		o.sessionService = h.Service
		o.eventLog = h
	}
}

// WithSubagents registers each agent as a callable tool the parent's
// model can invoke by name. The subagent runs through ADK's runner
// using the parent's session.Service (so its events stream live into
// the same audit log) with session.Event.Branch set to
// "<parent_branch>.<subagent_name>" — ADK's contents-processor
// branch filter then keeps the subagent's events from leaking back
// into the parent's next-turn LLM request, which preserves context
// isolation while keeping the audit log unified.
//
// Each subagent's tool name comes from its own WithName value, its tool
// description from its WithSubagentDescription value (falling back to
// WithDescription), and its recursion depth cap from its own
// WithSubagentMaxDepth value (default 2). Use NewSubagentTool directly
// for the remaining per-subagent overrides (custom tool name,
// description, branch label).
//
// Resolved at the end of New() so that the parent's session.Service
// and session triple — set by other With* options — are captured
// at the point the subagent tools are constructed.
func WithSubagents(agents []*Agent) Option {
	return func(o *options) { o.subagents = append(o.subagents, agents...) }
}

// WithSubagentMaxDepth sets the recursion depth cap applied when THIS
// agent is exposed as a subagent tool via WithSubagents — the value
// forwarded to SubagentOptions.MaxDepth at the parent's construction.
// A subagent at depth >= this cap that is invoked from another subagent
// gets an error result rather than being allowed to recurse.
//
// 0 (the default) means "use the substrate default" (NewSubagentTool's
// defaultSubagentMaxDepth, currently 2). Declarative subagents thread
// their config `max_depth` through this option so an operator-set value
// is honored rather than silently dropped; a plain WithSubagents caller
// who never sets it keeps the default.
func WithSubagentMaxDepth(n int) Option {
	return func(o *options) { o.subagentMaxDepth = n }
}

// WithSubagentBudgets bounds one delegation to THIS agent when it is
// exposed as a subagent tool via WithSubagents — the value forwarded to
// SubagentOptions.Budgets at the parent's construction. A cap that fires
// returns whatever the subagent produced, labelled as a partial.
//
// It lives on the subagent rather than on the parent for the same reason
// WithSubagentMaxDepth does: the cap is a property of the delegate, and a
// parent with several subagents needs a different one for each.
//
// The zero value leaves every dimension unbounded, which is what this
// door has always been. Declarative subagents thread their config
// `budgets` block through this option and through the async twin's
// SubagentTemplate.Budgets, so one declared cap binds whichever door the
// subagent is reached through.
func WithSubagentBudgets(b SubagentBudgets) Option {
	return func(o *options) { o.subagentBudgets = b }
}

// WithBillingBackend names the backend that bills this agent's model
// ("anthropic-vertex", "openai", a profile's backend; see
// models.BackendOf). Its spend, and a parent's roll-up of it when the
// agent is wrapped as a subagent tool, is priced on that backend's
// rows instead of the process backend's. A declarative subagent on a
// provider other than its parent's needs it: Claude on Vertex AI is
// priced differently from Claude on Anthropic's API, and OpenAI or xAI
// models have no bare rows at all.
//
// Empty (the default) keeps the process backend, which is right for an
// agent on the daemon's own provider.
func WithBillingBackend(backend string) Option {
	return func(o *options) { o.billingBackend = backend }
}

// WithPricingCatalog attaches a per-agent pricing catalog for cost-ceiling
// preflight and synchronous subagent cost tracking. When nil, the agent
// consults the process-wide catalog installed via usage.SetCatalog (or
// builtin rates when none is installed).
func WithPricingCatalog(c *pricing.Catalog) Option {
	return func(o *options) { o.pricingCatalog = c }
}

// WithBackgroundManager attaches a BackgroundAgentManager to the
// agent. The manager's parent back-reference is set during
// construction so its Spawn calls can read the agent's session
// triple + session.Service without the consumer plumbing them twice.
//
// Each turn of Agent.Run drains pending alerts from the manager's
// channel (non-blocking) and prepends them to the prompt the
// underlying ADK runner sees, so the parent's model is aware of
// what its background subagents have reported since the last turn.
//
// Pass nil to clear (e.g. for tests that re-construct an agent).
func WithBackgroundManager(mgr SubagentManager) Option {
	return func(o *options) { o.bgMgr = mgr }
}

// the agent's metadata, so it can be surfaced over the attach-mode
// /tools endpoint (each tool gets a pre-flight `gate_state` field —
// "allowed" / "denied" / "prompted" / "denied-allow-mode" — without
// actually consulting the gate at request time). Optional; without
// it, the /tools endpoint reports an empty gate_state per tool and
// the TUI's auditing column is blank.
//
// Metadata-only with one exception. The gate that mediates tool calls
// is normally the one wired into the tool constructors themselves, and
// the agent just exposes a read-only view of this one — but the
// subagent tools materialized by WithSubagents are constructed HERE,
// with no other constructor for a caller to wire a gate into, so they
// get this one (#758). Delegation is gated under the `spawn_agent`
// policy bucket regardless of which door the model used; see
// SubagentOptions.Gate.
func WithGate(g *permissions.Gate) Option {
	return func(o *options) { o.gate = g }
}

// WithSystemInstructionPrefix prepends prefix to the agent's
// instruction with the pre-#459 semantics: the result is a full
// replacement (prefix + whatever instruction was set, defaulting to
// the DefaultInstruction alias), so layer assembly is skipped.
//
// Deprecated: memory belongs AFTER the core, not before it — use
// WithUserInstruction (layer 4). This survives through v3.x for
// consumers that composed against the old prefix arrangement and is
// deleted together with DefaultInstruction. Removed in v4.0.
func WithSystemInstructionPrefix(prefix string) Option {
	return func(o *options) {
		if prefix == "" {
			return
		}
		base := o.instruction
		if !o.instructionExplicit {
			base = DefaultInstruction
		}
		if base == "" {
			o.instruction = prefix
		} else {
			o.instruction = prefix + "\n\n" + base
		}
		o.instructionExplicit = true
	}
}

// WithUsageTracker wires a shared *usage.Tracker into the agent so
// agent-level code (the compactor's threshold check, future per-turn
// rollups) can read context-window state without the consumer
// reaching in. The same tracker can be shared with a TUI host that
// already keeps one for /stats — both populate via usage.Append and
// read the same totals.
//
// Optional. Nil-safe: components that read the tracker check first
// and degrade gracefully ("don't trigger threshold-based compaction
// if we don't know how full the window is").
func WithUsageTracker(t *usage.Tracker) Option {
	return func(o *options) { o.tracker = t }
}

// WithSideUsageTracker wires an additional *usage.Tracker that receives
// internal-LLM calls (such as compaction summarizer calls) via
// AppendSideUsage (#1203, #1298). Delegated subagents use this alongside
// their own WithUsageTracker so the subagent tracks its own context
// window fill while its compaction spend still rolls into the parent's
// totals and cost ceilings without overwriting the parent's Last() or
// pending #975 estimate.
func WithSideUsageTracker(t *usage.Tracker) Option {
	return func(o *options) {
		if t == nil || slices.Contains(o.sideUsageTrackers, t) {
			return
		}
		o.sideUsageTrackers = append(o.sideUsageTrackers, t)
	}
}

// WithCompactor wires a Compactor implementation that drives
// context-window compaction (Mechanism A of
// docs/archive/context-management-design.md). When wired, the post-turn
// hook in Run checks Compactor.ShouldCompact(); if true, the next
// Run call fires Compact() before its actual work, replacing the
// pre-summary history with a single summary event.
//
// Pass agent.NewDefaultCompactor() for the package default
// (threshold 0.85, five-section handover prompt). Custom Compactor
// implementations let consumers swap in a different prompt or
// trigger logic.
//
// Optional. When nil, Agent.Compact returns ErrNoCompactor and the
// post-turn hook is a no-op — compaction has to be wired in
// explicitly.
func WithCompactor(c Compactor) Option {
	return func(o *options) { o.compactor = c }
}

// WithCheckpointer wires a Checkpointer implementation that drives
// task-boundary checkpoints (Mechanism C of
// docs/archive/context-management-design.md). When wired, the agent
// automatically registers the mark_task_done built-in tool — the
// model can call it to signal task completion, and the post-turn
// hook in Run promotes that into a pending checkpoint the next
// Run drains by writing a richer handover record. The TUI's
// /done slash drives the same path manually.
//
// Pass agent.NewDefaultCheckpointer() for the package default
// (heuristic off; mark_task_done + /done are the trigger paths;
// six-section completion-record prompt). Custom Checkpointer
// implementations let consumers swap in a different prompt or
// heuristic.
//
// Optional. When nil, Agent.Checkpoint returns ErrNoCheckpointer
// and the mark_task_done tool is not registered.
//
// To keep checkpointing but withhold the model's trigger, pair this
// with WithoutMarkTaskDoneTool.
func WithCheckpointer(c Checkpointer) Option {
	return func(o *options) { o.checkpointer = c }
}

// WithoutMarkTaskDoneTool keeps the checkpointer wired but does not
// register the model-facing mark_task_done tool. /done, the heuristic,
// and Agent.Checkpoint all keep working; only the model's ability to
// declare its own task boundary goes away.
//
// This is for long-lived services (#905). mark_task_done's description
// instructs the model to call it "generously at natural task
// boundaries", and its detail arg asks for a one-paragraph completion
// summary — framing that assumes an interactive coding session with a
// conversation about to shift to a new task. A daemon consuming machine
// signals has no such boundary, so it sees one everywhere: a live
// deployment produced sixteen mark_task_done calls in one session,
// thirteen of them rejected as no-ops, and answered an unrelated
// operator question with a completion report rather than an answer.
// A tool description outranks the persona at the point of decision.
//
// No-op without WithCheckpointer — there is no tool to suppress.
//
// Scoped to the parent's checkpoint tool only. Subagents never get a
// checkpointer, and the "mark_task_done" name they answer to is an
// alias for return_result wired by pkg/agent/background (#728) — a
// different tool that happens to share a name, and one this option
// must not and does not touch.
//
// The CLI spells this --checkpoint=operator (config: checkpoint.mode).
func WithoutMarkTaskDoneTool() Option {
	return func(o *options) { o.noMarkTaskDone = true }
}

// WithPostConstruct registers a callback invoked once the *Agent
// is fully built (right before New returns). Useful for late-
// binding patterns where the caller needs the agent pointer to
// wire something they registered earlier — e.g., an externally-
// constructed tool whose handler closure captured a *Agent
// placeholder. The hook fires on the happy path only; if New
// returns an error the hook is not called.
//
// One hook per agent. Calling WithPostConstruct twice keeps the
// last one (Option-pattern overwrite semantics, same as other
// scalar With* options).
func WithPostConstruct(f func(*Agent)) Option {
	return func(o *options) { o.postConstruct = f }
}

// WithMeterProvider overrides the OTel MeterProvider backing the
// agent's metric instruments (gen_ai.agent.invocation.duration and
// the per-tool gen_ai.tool.execution.duration wrapper). Defaults to
// otel.GetMeterProvider() resolved at construction time — the daemon
// installs its provider via telemetry.SetupMetrics before any agent
// is built, and when metrics are disabled the global is the noop
// provider, so recording costs nothing. Embedders wanting metrics
// must likewise install their provider (or pass one here) before
// calling New. Background subagents always bind to the global
// provider (the spawn path doesn't thread this option). Primarily
// useful for tests injecting a ManualReader.
func WithMeterProvider(mp metric.MeterProvider) Option {
	return func(o *options) { o.meterProvider = mp }
}

// WithMetricAgentName overrides the gen_ai.agent.name attribute value
// on the agent's metric instruments without changing the agent's
// actual name (WithName). Metric attribute values must stay
// low-cardinality: the spawn path names background subagents with
// MODEL-CHOSEN strings, and stamping those on a histogram would
// accrete one series per invented name on a long-lived daemon — it
// passes a fixed class-level value here instead. Defaults to the
// WithName value, which is operator-configured and bounded.
func WithMetricAgentName(name string) Option {
	return func(o *options) { o.metricAgentName = name }
}

// New constructs an Agent backed by model. Returns a clear error if the
// underlying ADK constructors reject the configuration.
func New(model adkmodel.LLM, opts ...Option) (*Agent, error) {
	if model == nil {
		return nil, fmt.Errorf("agent: model is required")
	}
	o := applyOptions(opts)
	// Strip role-less / invalid-role Content from every request before it
	// reaches the provider (#614). Wrapped here so the ONE model value is
	// sanitized on both the main-turn runner (llmagent below) and the
	// internal summarizer/side-question paths (a.model). Outermost of any
	// provider wrapper. See rolesanitize.go. After the options, because
	// the wrapper carries the billing backend to the cost preflight.
	owner := &preflightOwner{}
	model = newRoleSanitizingLLM(model, o.billingBackend, owner)

	// Resolve subagents into tools. Done after all options are
	// applied so each subagent tool captures the parent's final
	// session.Service + (app, user, session) triple — the values
	// the parent will be constructed with on the next line. The
	// subagent's events then land in the parent's session row,
	// branch-isolated.
	parentSvc := o.sessionService
	if parentSvc == nil {
		parentSvc = session.InMemoryService()
		o.sessionService = parentSvc
	}
	o.plugins = dedupePlugins(o.plugins)
	if err := wireSubagentTools(&o, parentSvc); err != nil {
		return nil, err
	}

	// Register the mark_task_done built-in BEFORE llmagent.New —
	// llmagent snapshots its tool list at construction time, so
	// adding the tool after would mean the model never sees it.
	// The handler needs to mutate the constructed Agent's
	// checkpoint flags; we resolve the agent pointer via late
	// binding (declared here, populated after the struct is
	// built below). See NewMarkTaskDoneTool docs for the
	// late-binding contract.
	//
	// WithoutMarkTaskDoneTool suppresses the registration without
	// unwiring the checkpointer, so /done and the heuristic survive
	// on a deployment where the model shouldn't self-declare
	// completion (#905).
	var agentRef *Agent
	if o.checkpointer != nil && !o.noMarkTaskDone {
		o.tools = append(o.tools, NewMarkTaskDoneTool(func() *Agent { return agentRef }))
	}
	// Memory tools join the list here for the same snapshot reason,
	// ahead of the serializer and instrumenter below (#948).
	mem, err := wireMemory(&o, func() *Agent { return agentRef })
	if err != nil {
		return nil, err
	}

	// Tools that call other tools (wait_and_verify, #648) need the
	// assembled catalog, which isn't known until every registration
	// above has landed. Collect the binders here — BEFORE the wrappers
	// go on, since none of them forward BindCatalog — and hand them
	// the WRAPPED slices below, so a polled call traverses exactly the
	// layers a direct model call would.
	//
	// Binding here rather than at each construction site is the same
	// argument as #643's lazy guardrail restore: a wiring step an
	// embedder can forget is a capability that silently isn't there.
	catalogBinders := tools.CatalogBinders(o.tools)

	// Mutating-tool serialization (#460): read-only tools keep ADK's
	// concurrent dispatch; state-mutating tools share one per-agent
	// lock so parallel writes can never race and corrupt state — the
	// runtime enforcement that retired CoreInstruction's old
	// edit-sequencing prompt rule. Wrapped last so every registered
	// tool (consumer tools, internal mark_task_done, spawn extras)
	// is covered by the same serializer.
	var mutationMu tools.MutationSerializer
	o.tools = tools.SerializeMutating(o.tools, &mutationMu)
	for i, ts := range o.toolsets {
		o.toolsets[i] = tools.SerializeMutatingToolset(ts, &mutationMu)
	}

	// Per-tool duration metrics (#338): wrap OUTSIDE the serializer
	// so the recorded latency includes mutation-lock wait (and, for
	// MCP tools gated inside mcp.Build, permission-prompt wait) —
	// the latency the model actually observes. When metrics are
	// disabled the resolved global provider is the noop one and
	// recording costs nothing.
	mp := o.meterProvider
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	toolInstrumenter, err := tools.NewDurationInstrumenter(mp)
	if err != nil {
		return nil, fmt.Errorf("agent: tool duration instrumenter: %w", err)
	}
	o.tools = toolInstrumenter.Instrument(o.tools)
	for i, ts := range o.toolsets {
		o.toolsets[i] = toolInstrumenter.InstrumentToolset(ts)
	}

	// The catalog is final now: hand it to the binders collected above.
	tools.BindCatalogs(catalogBinders, o.tools, o.toolsets)
	invocationHist, err := newInvocationHistogram(mp)
	if err != nil {
		return nil, fmt.Errorf("agent: invocation histogram: %w", err)
	}
	watchdogAlerts, err := newWatchdogAlertCounter(mp)
	if err != nil {
		return nil, fmt.Errorf("agent: watchdog alert counter: %w", err)
	}

	// Layer assembly (#459, #1608). WithInstruction / the deprecated prefix
	// path replace layers 1–3 wholesale; layers 4–5 append in both
	// arrangements so operator appends compose with a custom base.
	instructionProvider, llmToolsets := buildInstructionProvider(&o, model.Name(), o.toolsets)

	inner, runnerRoot, err := buildInnerLLMAgent(&o, model, instructionProvider, llmToolsets)
	if err != nil {
		return nil, err
	}

	// o.sessionService was guaranteed non-nil by the subagent
	// resolution block above (which materializes the default
	// in-memory service when no other was wired).
	svc := o.sessionService

	// Wrap the runner's view of the session.Service so the compactor
	// can slice history at the latest summary event before ADK builds
	// the LLM request. Other callers (direct Compact, AskSideQuestion,
	// subagent path) keep using the unwrapped svc on the Agent so
	// they see the full audit log. When no compactor is wired, the
	// wrapping is a no-op pass-through.
	runnerSvc := svc
	if o.compactor != nil {
		runnerSvc = &compactingService{inner: svc}
	}

	r, err := runner.New(runner.Config{
		AppName:           o.appName,
		Agent:             runnerRoot,
		SessionService:    runnerSvc,
		PluginConfig:      runner.PluginConfig{Plugins: o.plugins},
		MemoryService:     memoryService(&o),
		AutoCreateSession: true,
	})
	if err != nil {
		return nil, fmt.Errorf("agent: build runner: %w", err)
	}

	a := &Agent{
		inner:                inner,
		guardrailState:       guardrailState{preflightOwner: owner},
		runner:               r,
		sessionService:       svc,
		eventLog:             o.eventLog,
		tools:                o.tools,
		streaming:            o.streaming,
		thinkingLevel:        o.thinkingLevel,
		appName:              o.appName,
		agentName:            o.name,
		priorSuccess:         models.NewPriorSuccess(),
		description:          o.description,
		userID:               o.userID,
		sessionID:            o.sessionID,
		model:                model,
		modelName:            model.Name(),
		mode:                 o.mode,
		subagentToolNames:    o.subagentToolNames,
		subagentMaxDepth:     o.subagentMaxDepth,
		subagentDescription:  o.subagentDescription,
		subagentBudgets:      o.subagentBudgets,
		subagentMode:         o.subagentMode,
		subagentInheritInput: o.subagentInheritInput,
		outputSchema:         o.outputSchema,
		billingBackend:       o.billingBackend,
		pricingCatalog:       o.pricingCatalog,
		invocationHist:       invocationHist,
		toolInstrumenter:     toolInstrumenter,
		metricAgentName:      cmp.Or(o.metricAgentName, o.name),
		meterProvider:        mp,
		watchdogAlertCounter: watchdogAlerts,
		gate:                 o.gate,
		bgMgr:                o.bgMgr,
		inbox:                newInbox(),
		wake:                 newWakeSignal(),
		tracker:              o.tracker,
		sideUsageTrackers:    slices.Clone(o.sideUsageTrackers),
		compactor:            o.compactor,
		checkpointer:         o.checkpointer,
		costCeiling:          o.costCeiling,
		dailySpendSource:     o.dailySpendSource,
		maxWallclock:         o.maxWallclock,
		maxSteps:             o.maxSteps,
		finalReport:          o.finalReport,
		watchdog:             o.watchdog,
		onWatchdogAlert:      o.onWatchdogAlert,
		watchdogEnforce:      o.watchdogEnforce,
		watchdogFeedback:     o.watchdogFeedback || o.watchdogEnforce,
		onEvent:              o.onEvent,
		onTurnEnd:            o.onTurnEnd,
		titleModel:           o.titleModel,
		titleDisabled:        o.titleDisabled,
		memory:               mem,
		plugins:              slices.Clone(o.plugins),
		subRunWrapper:        o.subRunWrapper,
		isolatedWorktree:     o.isolatedWorktree,
	}
	// Before anything can publish `a` (AttachParent, agentRef,
	// postConstruct) and therefore before any push can race the read.
	a.inbox.logSuffix = a.logSessionSuffix()
	if a.bgMgr != nil {
		a.bgMgr.AttachParent(a)
	}
	// Late-bind the agent pointer so the mark_task_done tool
	// (registered above before llmagent.New) can resolve *Agent
	// when the model calls it. See NewMarkTaskDoneTool docs.
	agentRef = a
	if o.postConstruct != nil {
		o.postConstruct(a)
	}
	return a, nil
}

func wireSubagentTools(o *options, parentSvc session.Service) error {
	for _, sa := range o.subagents {
		if sa == nil {
			continue
		}
		var pluginCfg *SubagentPluginConfig
		if len(o.plugins) > 0 || o.subRunWrapper != nil {
			pluginCfg = &SubagentPluginConfig{
				Plugins:       o.plugins,
				SubRunWrapper: o.subRunWrapper,
			}
		}
		subCompactor := sa.compactor
		if subCompactor == nil {
			subCompactor = o.compactor
		}
		st, err := NewSubagentTool(SubagentOptions{
			Inner:           sa,
			Description:     sa.subagentDescription,
			Mode:            sa.subagentMode,
			InheritInput:    sa.subagentInheritInput,
			MaxDepth:        sa.subagentMaxDepth, // 0 → NewSubagentTool default
			Budgets:         sa.subagentBudgets,  // zero → unbounded
			Gate:            o.gate,
			ParentTracker:   o.tracker, // bill delegated turns to the parent (#713)
			ParentService:   parentSvc,
			ParentAppName:   o.appName,
			ParentUserID:    o.userID,
			ParentSessionID: o.sessionID,
			PluginConfig:    pluginCfg,
			Compactor:       subCompactor,
			ParentEventLog:  o.eventLog,
		})
		if err != nil {
			return fmt.Errorf("agent: WithSubagents: %w", err)
		}
		o.tools = append(o.tools, st)
		o.subagentToolNames = append(o.subagentToolNames, st.Name())
	}
	return nil
}

func (a *Agent) resetTurnGuardrails() {
	a.clearGuardrailHalt()
	a.clearContextBudgetCut()
	a.clearRefusalStorm()
}

// Tools returns the resolved tool list the agent was constructed
// with — including any subagent tools materialized by WithSubagents.
// Useful for diagnostics ("does my parent know about the research
// subagent?") without introspecting ADK internals.
func (a *Agent) Tools() []tool.Tool {
	if a == nil {
		return nil
	}
	out := make([]tool.Tool, len(a.tools))
	copy(out, a.tools)
	return out
}

// Plugins returns a shallow copy of the ADK runner plugins attached to a via
// WithPlugins (in registration order). Used by background subagent spawners
// and tests to verify or inherit plugin wiring (#1593).
func (a *Agent) Plugins() []*plugin.Plugin {
	if a == nil || len(a.plugins) == 0 {
		return nil
	}
	return slices.Clone(a.plugins)
}

// SubRunWrapper returns the sub-run wrapper installed via WithSubRunWrapper,
// or nil when unset (#1593).
func (a *Agent) SubRunWrapper() SubRunWrapper {
	if a == nil {
		return nil
	}
	return a.subRunWrapper
}

func validateIsolatedWorktreeDir(dir string) error {
	if dir == "" {
		return nil
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("agent: isolated worktree %q is unavailable: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("agent: isolated worktree %q is not a directory", dir)
	}
	return nil
}

func dedupePlugins(plugins []*plugin.Plugin) []*plugin.Plugin {
	if len(plugins) <= 1 {
		return plugins
	}
	seen := make(map[string]struct{}, len(plugins))
	out := make([]*plugin.Plugin, 0, len(plugins))
	for _, p := range plugins {
		if p == nil {
			continue
		}
		if name := p.Name(); name != "" {
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
		}
		out = append(out, p)
	}
	// Enforce Settled Decision 1 (docs/archive/durable-write-gate-design.md):
	// the effects outbox plugin MUST precede the durable write-gate plugin so
	// replayed completed calls are served from the outbox before re-gating.
	effIdx, appIdx := -1, -1
	for i, p := range out {
		switch p.Name() {
		case "mast-effects-outbox":
			effIdx = i
		case approval.PluginName:
			appIdx = i
		}
	}
	if effIdx > appIdx && appIdx >= 0 {
		eff := out[effIdx]
		copy(out[appIdx+1:effIdx+1], out[appIdx:effIdx])
		out[appIdx] = eff
	}
	return out
}

// DelegationBudgets returns the caps that bound one delegation TO this
// agent when a parent exposes it as a subagent tool — what
// WithSubagentBudgets set. Zero dimensions are unbounded.
//
// It reads back what was declared, not what a run has spent. The
// asynchronous twin's caps live on its background.SubagentTemplate;
// cmd/core-agent fills both from one config block, and this accessor is
// what lets a test assert the pair did not drift.
func (a *Agent) DelegationBudgets() SubagentBudgets {
	if a == nil {
		return SubagentBudgets{}
	}
	return a.subagentBudgets
}

// BillingBackend returns the backend this agent's model calls are
// priced on (WithBillingBackend); "" means the process backend.
func (a *Agent) BillingBackend() string {
	if a == nil {
		return ""
	}
	return a.billingBackend
}

// PricingCatalog returns the per-agent pricing catalog attached via
// WithPricingCatalog, or nil when the agent uses the process-wide
// catalog.
func (a *Agent) PricingCatalog() *pricing.Catalog {
	if a == nil {
		return nil
	}
	return a.pricingCatalog
}

// priceOn returns the rate for modelName on backend, consulting this agent's
// pricingCatalog when set before falling back to usage.PriceOn.
func (a *Agent) priceOn(backend, modelName string) usage.Pricing {
	if a != nil && a.pricingCatalog != nil {
		return usage.PriceOnCatalog(a.pricingCatalog, backend, modelName)
	}
	return usage.PriceOn(backend, modelName)
}

// price returns the rate for modelName on this agent's billing backend.
func (a *Agent) price(modelName string) usage.Pricing {
	return a.priceOn(a.BillingBackend(), modelName)
}

// resolvePrice picks the billed model ID and rate on this agent's
// billing backend, trying servedModel (the response's echoed
// ModelVersion) before requestedModel while preserving operator
// overrides over builtin exact snapshots (#1548).
func (a *Agent) resolvePrice(servedModel, requestedModel string) (string, usage.Pricing) {
	var cat *pricing.Catalog
	if a != nil {
		cat = a.pricingCatalog
	}
	return usage.ResolvePricingOnCatalog(cat, a.BillingBackend(), servedModel, requestedModel)
}

// SubagentNames returns the resolved tool names of the declarative
// subagents registered via WithSubagents (empty when none). These are
// synchronous parent-callable subagent tools; operator surfaces use the
// set to classify their tool-source as "subagent" (#627), distinct from
// ordinary built-ins. The result is a copy — callers may mutate it.
func (a *Agent) SubagentNames() []string {
	if a == nil || len(a.subagentToolNames) == 0 {
		return nil
	}
	out := make([]string, len(a.subagentToolNames))
	copy(out, a.subagentToolNames)
	return out
}

// MeterProvider returns the resolved OTel MeterProvider the agent's
// metric instruments were built from (the WithMeterProvider value, or
// the process-global resolved at New). Subagent construction sites use
// it to propagate an embedder's non-global provider down the tree — the
// background spawn path threads it into the spawned agent so subagent
// turns/tools land in the same provider as the parent rather than
// silently falling back to the global. Nil only on a hand-constructed
// Agent (tests); callers thread it conditionally.
func (a *Agent) MeterProvider() metric.MeterProvider {
	if a == nil {
		return nil
	}
	return a.meterProvider
}

// AppName returns the AppName the agent was constructed with (the
// value passed to runner.Config). Used by callers that need to
// identify the session triple (app, user, session) for queries
// against the event log or session.Service.
func (a *Agent) AppName() string { return a.appName }

// Description returns the one-line description set via WithDescription.
// Empty when unset. Satisfies wire.DescriptionProvider — the
// /.well-known/agent-card.json handler falls back to this when no
// explicit AgentCardConfig.Description override is supplied.
func (a *Agent) Description() string { return a.description }

// SubagentDescription returns the parent-facing tool description set via
// WithSubagentDescription. Empty when unset. Nil-safe.
func (a *Agent) SubagentDescription() string {
	if a == nil {
		return ""
	}
	return a.subagentDescription
}

// Compile-time check: *Agent satisfies wire.DescriptionProvider.
// If this assertion ever fails, the card endpoint's automatic
// description fallback would silently stop working in production.
var _ wire.DescriptionProvider = (*Agent)(nil)

// UserID returns the user identifier the agent was constructed with.
func (a *Agent) UserID() string { return a.userID }

// SessionID returns the session identifier the agent was constructed
// with. Combined with AppName + UserID this is the key the event log
// uses to scope ForSession queries.
func (a *Agent) SessionID() string { return a.sessionID }

// SessionService returns the session.Service backing this agent. When
// no WithSessionService option was passed at construction this is the
// default in-memory service. Useful for callers that want to query
// session state directly (e.g. listing prior events) without keeping
// their own reference to the Service they passed in.
func (a *Agent) SessionService() session.Service { return a.sessionService }

// EventLog returns the *eventlog.Handle the agent was constructed
// with via WithEventLog, or nil when no event log was wired. Use to
// reach back to Stream.Since / Stream.Watch for replay or live tail
// without keeping a separate reference.
func (a *Agent) EventLog() *eventlog.Handle { return a.eventLog }

// Streaming returns the ADK streaming mode the agent was constructed
// with. Part of the read-only accessor seam the split-out subagent
// packages (pkg/agent/background) use to build child agents that
// inherit the parent's streaming behavior without reaching the
// unexported field directly.
func (a *Agent) Streaming() adkagent.StreamingMode {
	if a == nil {
		var zero adkagent.StreamingMode
		return zero
	}
	return a.streaming
}

// ThinkingLevel returns the level WithThinkingLevel gave the agent, or
// "". Part of the same accessor seam: background subagents inherit it.
func (a *Agent) ThinkingLevel() string {
	if a == nil {
		return ""
	}
	return a.thinkingLevel
}

// Tracker returns the usage.Tracker the agent was constructed with via
// WithTracker, or nil when none was wired. Part of the read-only
// accessor seam pkg/agent/background uses to roll background subagent
// turns into the parent's usage totals.
func (a *Agent) Tracker() *usage.Tracker {
	if a == nil {
		return nil
	}
	return a.tracker
}

// Gate returns the permissions gate wired via WithGate, or nil when
// none was configured. Read-only seam for the split-out packages
// (pkg/attachadapter projects gate state onto the attach wire
// format); mutations go through the gate's own methods.
func (a *Agent) Gate() *permissions.Gate {
	if a == nil {
		return nil
	}
	return a.gate
}

// Inner returns the underlying ADK agent the turn loop drives. It is
// the read-only seam the split-out driver package (pkg/agent/autonomous,
// see docs/archive/agent-package-split-design.md) uses instead of reaching the
// unexported field directly; returns nil if the agent is nil or was
// constructed without an inner agent.
func (a *Agent) Inner() adkagent.Agent {
	if a == nil {
		return nil
	}
	return a.inner
}

// SetOperatorEventEmitter installs (or clears, when f is nil) the
// callback the agent uses to push typed operator events —
// status-update, usage-update, turn-complete, turn-error, inbox —
// to whatever transport is listening. The attach SSE broadcaster is
// today's only consumer (it wires its Emit on first subscriber and
// clears it when the last disconnects), but the seam itself is
// transport-neutral (#506; formerly SetAttachEmitter, which baked
// one transport's name into the frozen core surface).
//
// When a tracker is wired via WithUsageTracker, this
// also installs (or clears) tracker.SetOnAppend and
// tracker.SetOnSideAppend callbacks that emit usage-update events with
// cumulative + per-model totals. Conversation turns (AppendUsage)
// include LastTurn; side calls (AppendSideUsage — subagents, subtasks,
// approver, digest summarizers) omit LastTurn so attached surfaces
// update live session spend without clobbering the per-turn footer or
// context gauge (#1203). That's what carries the "running cost" the
// spec describes for the usage-update event type — the
// turn-complete event reports 0 for cost because the agent itself
// has no pricing reference (pricing lives in the harness).
//
// Optional. When no callback is installed, all agent-side emit calls
// are no-ops — events are dropped to the floor since no consumer
// can see them. This matches the protocol's design intent: typed
// events are operator-visible signals, not audit log entries; if
// there's no operator, there's nothing to signal.
//
// Safe to call concurrently with the agent's own emit path; the
// internal mutex serializes the swap and any in-flight emit reads.
func (a *Agent) SetOperatorEventEmitter(f func(eventType string, payload any)) {
	if a == nil {
		return
	}
	a.emitMu.Lock()
	a.operatorEmit = f
	a.emitMu.Unlock()

	if a.tracker == nil {
		return
	}
	if f == nil {
		a.tracker.SetOnAppend(nil)
		a.tracker.SetOnSideAppend(nil)
		return
	}
	a.tracker.SetOnAppend(func() {
		a.emitUsageUpdate(true)
	})
	a.tracker.SetOnSideAppend(func() {
		a.emitUsageUpdate(false)
	})
}

func (a *Agent) emitUsageUpdate(includeLastTurn bool) {
	// Read one atomic snapshot of turns under tracker.mu so Totals,
	// ByModel, and LastTurn are mutually consistent even when concurrent
	// background subagent side appends land mid-emission (#1203).
	turns := a.tracker.All()
	update := wire.UsageUpdate{
		TurnsTotal: len(turns),
	}
	var (
		last    usage.Turn
		hasLast bool
	)
	if len(turns) > 0 {
		update.ByModel = make(map[string]wire.UsageByModel)
		for _, t := range turns {
			update.TokensInTotal += t.InputTokens
			update.TokensOutTotal += t.OutputTokens
			update.CostUSDTotal += t.CostUSD
			b := update.ByModel[t.Model]
			b.TokensIn += t.InputTokens
			b.TokensOut += t.OutputTokens
			b.CostUSD += t.CostUSD
			b.Turns++
			update.ByModel[t.Model] = b
			if includeLastTurn && !t.Side {
				last = t
				hasLast = true
			}
		}
	}
	// The onAppend callback fires after tracker.AppendUsage lands a
	// conversation turn, so the last non-side turn gives the
	// just-committed record. Ship it inline as LastTurn so remote
	// surfaces can render authoritative per-turn cost (with cache
	// discount + operator pricing overrides applied server-side)
	// without duplicating the pricing catalog lookup. Side appends
	// (onSideAppend) omit LastTurn so totals tick live without
	// replacing the conversation's last turn on attached surfaces (#1203).
	if includeLastTurn && hasLast {
		update.LastTurn = &wire.UsageLastTurn{
			TokensIn:           last.InputTokens,
			TokensInCached:     last.CachedInputTokens,
			TokensInCacheWrite: last.CacheCreationInputTokens,
			TokensOut:          last.OutputTokens,
			CostUSD:            last.CostUSD,
			Model:              last.Model,
			RequestedModel:     last.RequestedModel,
		}
	}
	a.emit(wire.EventUsageUpdate, update)
}

// emit pushes one typed operator event to the installed emitter.
// No-op when none is wired (no operator listening, nothing to
// signal).
//
// The lock is held only across the callback read, not the call
// itself, so a fan-out-heavy emitter (the attach broadcaster's
// Emit) doesn't block agent progress and a SetOperatorEventEmitter
// swap can't race a long-running fan-out.
func (a *Agent) emit(eventType string, payload any) {
	if a == nil {
		return
	}
	a.emitMu.Lock()
	cb := a.operatorEmit
	a.emitMu.Unlock()
	if cb == nil {
		return
	}
	cb(eventType, payload)
}

// Emit is the exported seam over emit() for the packages that will
// split out of pkg/agent (pkg/agent/background's inbox lives outside
// the core type — see docs/archive/agent-package-split-design.md). It pushes a
// typed event onto the attach SSE stream, or is a no-op when no
// subscriber is connected. Safe on a nil receiver.
func (a *Agent) Emit(eventType string, payload any) {
	a.emit(eventType, payload)
}

// HasCompactor reports whether a Compactor was wired via
// WithCompactor. Hosts use this to gate operator-facing surfaces:
// don't list `/compact` in `/help` when there's nothing to invoke.
// Same idea as nil-checking a.compactor directly, but exported so
// adapters living outside the agent package don't need a
// reflection trick.
func (a *Agent) HasCompactor() bool {
	if a == nil {
		return false
	}
	return a.compactor != nil
}

// Compactor returns the Compactor wired via WithCompactor, or nil when
// none was configured. Part of the read-only accessor seam subagent
// spawners (pkg/agent/background) use so spawned subagents inherit the
// parent's compaction configuration (#1298).
func (a *Agent) Compactor() Compactor {
	if a == nil {
		return nil
	}
	return a.compactor
}

// ArmCompactionAfterCut marks compaction pending with urgent post-cut
// priority so the next Run compacts history before invoking the model
// (#1298). No-op when no compactor is configured. Used by autonomous.Resume
// when recovering from a checkpoint written after an in-turn context-budget
// cut so the newly built Agent preserves the cut-then-compact guarantee.
func (a *Agent) ArmCompactionAfterCut() {
	if a == nil || a.compactor == nil {
		return
	}
	a.mu.Lock()
	a.compactionPending = true
	a.compactionAfterCut = true
	a.mu.Unlock()
}

// CompactionsDone reports how many compaction boundaries (summarized or
// mechanical) this Agent has persisted in this process. Multi-turn
// drivers such as pkg/agent/autonomous read it across turns to confirm
// that a compaction landed after an in-turn context-budget cut (#1298).
func (a *Agent) CompactionsDone() int64 {
	if a == nil {
		return 0
	}
	return a.compactionsDone.Load()
}

// HasCheckpointer reports whether a Checkpointer was wired via
// WithCheckpointer. Hosts use this to gate `/done` (and the
// `/checkpoint` alias) out of `/help` and the slash palette when
// --no-checkpoint was passed. Same shape as HasCompactor.
func (a *Agent) HasCheckpointer() bool {
	if a == nil {
		return false
	}
	return a.checkpointer != nil
}

// ModelName returns the name of the LLM the agent was constructed
// with (sourced from model.Name() at New() time). Used by the
// attach-mode /status endpoint so the TUI usage panel can label the
// in/out/cost figures with the model in use.
func (a *Agent) ModelName() string {
	if a == nil {
		return ""
	}
	return a.modelName
}

// Mode reports the layer-3 overlay mode the agent was built with
// (#459). The autonomous driver consults this to warn when an
// interactive-mode agent is driven autonomously. Note a
// WithInstruction full-replace skips the overlay entirely; Mode
// still reports whatever WithMode set (default ModeInteractive) —
// the warning is advisory, and full-replace consumers know what
// they're doing.
func (a *Agent) Mode() Mode {
	if a == nil {
		return ModeInteractive
	}
	return a.mode
}

// Model returns the LLM the agent was constructed with (#510).
// Exposes the value New received so drivers that accept a pre-built
// Agent — runner.Run in particular — can derive the streaming model
// from the agent instead of demanding it be passed alongside (the
// agent/model mismatch hazard #492 flagged). Nil-safe.
func (a *Agent) Model() adkmodel.LLM {
	if a == nil {
		return nil
	}
	return a.model
}

// Run executes one turn of the agent against prompt and returns the event
// iterator straight from ADK's runner. Callers are expected to range over
// the returned iter.Seq2 and consume events as they arrive — partial text
// chunks, tool calls, and the final TurnComplete event.
//
// Multi-turn use: call Run() repeatedly on the same Agent. The configured
// session ID is reused across calls, so the ADK accumulates conversation
// history automatically.
//
// When a BackgroundAgentManager is wired via WithBackgroundManager,
// any alerts background subagents have emitted since the last turn
// are drained (non-blocking) and prepended to the prompt so the
// parent's model sees them before deciding what to do next. Inbox
// messages queued via Agent.Inject from external callers (harness,
// orchestrator, HTTP handler) are also drained and prepended, sibling
// to the alerts block.
//
// Those two prepends, the guardrail restores, the two preflights that
// can refuse the turn outright and everything else that happens before
// the runner sees a request are the pre-turn pipeline: an ordered slice
// of steps in preturn.go, each naming the constraint its position
// encodes. Read that file for the ordering; it is the contract, and
// preturn_test.go permutes it to keep it one (#659).
func (a *Agent) Run(ctx context.Context, prompt string) iter.Seq2[*session.Event, error] {
	return a.runTurn(ctx, prompt, nil)
}

// RunContent executes one turn of the agent on its existing session using an
// explicit user Content message (such as a FunctionResponse that resumes a
// durable write-gate confirmation or input park).
func (a *Agent) RunContent(ctx context.Context, msg *genai.Content) iter.Seq2[*session.Event, error] {
	if msg == nil {
		return func(yield func(*session.Event, error) bool) {
			yield(nil, fmt.Errorf("agent: RunContent: msg must not be nil"))
		}
	}
	return a.runTurn(ctx, "", msg)
}

func contentHasFunctionResponse(msg *genai.Content) bool {
	if msg == nil {
		return false
	}
	for _, p := range msg.Parts {
		if p != nil && p.FunctionResponse != nil {
			return true
		}
	}
	return false
}

func (a *Agent) runTurn(ctx context.Context, prompt string, msg *genai.Content) iter.Seq2[*session.Event, error] {
	// Everything between here and the runner call is the pre-turn
	// pipeline (#659): an ordered list of small steps whose sequence is
	// the design, expressed as data in preturn.go and held by the
	// permutation tests in preturn_test.go rather than by the comments
	// that used to be the only record of it. Each step names the
	// constraint its position encodes — the bug trail that accumulated
	// here (#362, #145, #144, #623, #537, #655) now lives next to the
	// tests that enforce it.
	//
	// A step returning an error refuses the turn: the pause gate does it
	// when ctx dies while parked, and the two preflights do it when a
	// prior turn tripped a cap or a Critical watchdog signal. All three
	// land on one refusal path, which still records the invocation
	// (#338) — the histogram must not go dark exactly during a spend-cap
	// or runaway incident, and a duration of 0 is accurate because no
	// work happened.
	// rawPrompt is deliberately NOT seeded here: capture-raw-prompt is a
	// step, and pre-seeding it would mask a pipeline that captured too
	// late.
	if err := validateIsolatedWorktreeDir(a.isolatedWorktree); err != nil {
		return func(yield func(*session.Event, error) bool) {
			a.recordInvocation(0, err)
			a.recordTurnError(wire.ClassifyTurnError(err), promptIDFrom(ctx), "")
			yield(nil, err)
		}
	}
	tp := &turnPrep{
		ctx:                 ctx,
		prompt:              prompt,
		hasContent:          msg != nil,
		hasFunctionResponse: contentHasFunctionResponse(msg),
	}
	if err := a.runPreTurn(tp, preTurnSteps); err != nil {
		return func(yield func(*session.Event, error) bool) {
			a.recordInvocation(0, err)
			// A refused turn is a turn error the driver logs, so it
			// gets a transcript row too (#1258). Still no frame: the
			// refusal never opened a turn, so there is nothing for a
			// terminal frame to terminate. promptIDOrCtx is empty on
			// ordinary pre-flight refusals above drain-inbox, and
			// carries a prompt_id only when messages were already
			// dequeued (a post-drain step failure or an external
			// DrainInboxWithID + WithPromptID caller).
			a.recordTurnError(wire.ClassifyTurnError(err), tp.drained.promptIDOrCtx(ctx), "")
			yield(nil, err)
		}
	}
	prompt = tp.prompt
	drained := tp.drained
	if msg == nil {
		msg = genai.NewContentFromText(prompt, genai.RoleUser)
	}

	// Per-turn correlation handle: reuse the drained inbox batch's
	// prompt_id (or a pre-drained WithPromptID on ctx) so turn-complete
	// and the durable turn-error row correlate back to POST /inject and
	// inbox/queued|dequeued (#943). Direct turns mint a fresh id.
	promptID := drained.turnPromptID(ctx)
	started := time.Now()
	// Fresh per-turn guardrail-halt marker (#818), in-turn context
	// backstop (#975), and gate refusal-storm arm (#1081).
	a.resetTurnGuardrails()

	// Announce the turn entering the streaming state. Only fields
	// that change since the last emission need to be present
	// (spec merge semantics); turn_state is always required.
	a.emit(wire.EventStatusUpdate, wire.StatusUpdate{
		Model:     a.modelName,
		TurnState: wire.TurnStateStreaming,
	})

	// Track the cancel func so Interrupt() can fire it during the
	// turn. Wrap the iterator so the cancel is cleared when the
	// consumer is done draining events (cleanly or via early
	// return) — otherwise a second Interrupt() call after the
	// turn ended would invoke a no-op cancel against the wrong
	// context.
	var (
		runCtx context.Context
		cancel context.CancelFunc
	)
	if a.maxWallclock > 0 {
		runCtx, cancel = context.WithTimeout(ctx, a.maxWallclock)
	} else {
		runCtx, cancel = context.WithCancel(ctx)
	}
	// Thread the turn originator (most-recent caller in the drained
	// inbox batch) onto the turn context so the eventlog metadata
	// extractor, the MCP outbound path, and any other caller-aware
	// substrate sees the identity that triggered this turn. Zero
	// originator (legacy / single-user / out-of-band Run callers)
	// leaves runCtx unwrapped: any caller already on the parent ctx
	// propagates via context-value inheritance, so the no-inbox-
	// originator + ctx-caller case (an attach handler calling Run
	// directly with the request context) Just Works.
	if drained.originator.Identity != "" {
		runCtx = auth.WithCaller(runCtx, drained.originator)
	}
	// Thread the per-session gate onto runCtx so tool wrappers
	// constructed against the daemon-wide template gate (every MCP
	// toolset and the daemon-startup built-in tool registry) route
	// their permission checks through THIS session's sub-gate
	// instead of the template's. The receiver is pkg/tools.gatedTool
	// which prefers permissions.SessionGateFromContext(ctx) over
	// gt.gate when present. Without this, every multi-session tool
	// call's prompt would go to the daemon's startup PromptBroker
	// (no per-session subscriber → hang forever).
	//
	// a.gate may be nil for hand-constructed Agent values in tests;
	// permissions.WithSessionGate(nil) is a no-op so the guard is
	// covered by the helper.
	runCtx = permissions.WithSessionGate(runCtx, a.gate)
	if a.isolatedWorktree != "" && permissions.IsolatedWorktreeFromContext(runCtx) == "" {
		runCtx = permissions.WithIsolatedWorktree(runCtx, a.isolatedWorktree)
	}
	// Stamp this session's *Agent onto runCtx so tool wrappers and
	// callbacks built at daemon startup (e.g. pkg/tools/agentic and
	// pkg/compose.BuildMCPDigestLLMFallback) can resolve the running
	// session's agent from tool.Context rather than a daemon-global
	// pointer (#1362).
	runCtx = withTurnAgent(runCtx, a)
	runCtx = a.memoryUser(runCtx, drained.originator.Identity)
	// Stamp this turn's triggering message onto runCtx so delegated
	// subagents can attach it verbatim without the parent model
	// transcribing it into tool arguments (#1499).
	runCtx = a.withTurnParentInput(runCtx, tp, msg)
	// This session's record of a served model call (#1247), for the
	// provider's retry policy. Always installed, even nil, so a Run
	// nested under another agent's turn never reads that agent's.
	runCtx = models.WithPriorSuccess(runCtx, a.priorSuccess)
	preflight, endPreflight := a.turnPreflight()
	runCtx = withCostPreflight(runCtx, preflight)
	runCtx = withTurnStepGate(runCtx, a.agentName, a.sessionID, a.maxSteps, a.finalReport)
	// And the auto-mode approver's view of this turn (#1175): the
	// operator's task, the turn's earlier calls, the bill and the
	// audit. Only with an approver wired; without it the gate never
	// asks, and a turn that recorded calls for nobody would be waste.
	// The operator's task text has been read (capture-approver-task);
	// a subagent or nested Run started from this turn's context must
	// not inherit it as its own.
	if operatorTaskFrom(runCtx) != "" {
		runCtx = WithOperatorTask(runCtx, "")
	}
	if promptIDFrom(runCtx) != "" {
		runCtx = WithPromptID(runCtx, "")
	}
	var approverTurn *turnApprover
	if a.gate != nil && a.gate.HasApprover() {
		approverTurn = newTurnApprover(a)
		runCtx = permissions.WithApproverContext(runCtx, approverTurn)
	}
	// Open core-agent's own turn span LAST, so it sits on the fully
	// layered per-turn context that goes to runner.Run. Two things
	// follow from that ordering: ADK's runner invocation and
	// `invoke_agent <name>` spans descend from it (ADK reads the parent
	// off the context we hand it — see turnspan.go), and the injects
	// this turn is answering are attached to it as span links. Closed in
	// the cleanup hook below. No-op cost when tracing is off.
	if a.watchdog != nil {
		runCtx = withParentProgressHook(runCtx, a.rebaselineWatchdogSpend)
	}
	runCtx, endTurnSpan := startTurnSpan(runCtx, a.sessionID, a.agentName, drained)
	var turnStopped atomic.Bool
	runCtx = withTurnStopped(runCtx, &turnStopped)
	cancelGen := a.setCancelInFlight(cancel)
	inner := a.runner.Run(runCtx, a.userID, a.sessionID, msg, adkagent.RunConfig{
		StreamingMode: a.streaming,
	})

	// Tap UsageMetadata + error state as events flow so the post-turn
	// emit can carry per-turn token totals without depending on the
	// harness's tracker.Append timing (which happens AFTER cleanup).
	var (
		promptTokens, completionTokens int
		turnErr                        error
	)
	// Per-Run dedup for watchdog observations (#363), keyed on call and
	// response IDs. It is a backstop only: what actually keeps ADK's
	// streaming aggregator from double-counting a re-emitted part is
	// the Partial filter in observeToolCallsForWatchdog (#915).
	//
	// Scoped to this Run, and the loop detectors count repetition
	// within exactly that window — a Run under the agentic loop spans
	// many model turns, which is where a runaway lives.
	watchdogSeen := map[string]struct{}{}
	tapped := func(yield func(*session.Event, error) bool) {
		var inYield bool
		defer func() {
			if r := recover(); r != nil {
				// Per-turn panic bulkhead (#1365): convert an unexpected
				// panic inside a tool handler, provider stream, or
				// observer into a regular turn error so wrapWithCleanup's
				// deferred cleanup still runs (cancelling runCtx, writing
				// the durable EventTurnError row, and emitting the
				// terminal turn-error + status-update idle frames) and
				// the hosting daemon / sibling sessions stay alive.
				//
				// If the caller's range body panicked inside yield(ev, err),
				// Go's rangefunc contract forbids calling yield a second
				// time; record turnErr so wrapWithCleanup's post-turn hooks
				// run, and re-panic to the caller's own recovery boundary
				// (such as WakeLoop's outer bulkhead).
				pErr := fmt.Errorf("panic in agent turn: %v\n%s", r, debug.Stack())
				turnErr = pErr
				if inYield {
					panic(r)
				}
				yield(nil, pErr)
			}
		}()
		for ev, err := range inner {
			if ev != nil && ev.UsageMetadata != nil {
				promptTokens = int(ev.UsageMetadata.PromptTokenCount)
				completionTokens = int(ev.UsageMetadata.CandidatesTokenCount)
			}
			// Cost-ceiling enforcement while the turn is still running
			// (#720). A runaway loops inside one turn and the tracker
			// grows on every model call within it, so the two boundary
			// checks (post-turn hook, and #362's settle-time pass at
			// the top of the next Run) both sit idle through exactly
			// the spend they exist to cap. No-op when no ceiling is
			// configured.
			a.enforceCostCeilingInTurn(runCtx, ev)
			if err != nil {
				turnErr = err
			}
			// A served model call licenses the provider's retry of an
			// ambiguous rejection later in this session (#1247).
			markIfServed(a.priorSuccess, ev, err)
			// The approver's record of earlier calls: a call is
			// pending until its result arrives. Nil-safe.
			approverTurn.observe(ev)
			// Watchdog observation (#123 PR 2). Extract tool calls
			// (FunctionCall parts) from this event and feed them to
			// the watchdog so its signals can fire on the post-turn
			// hook. No-op when no watchdog is wired.
			if a.watchdog != nil && ev != nil {
				observed := a.observeToolCallsForWatchdog(ev, watchdogSeen)
				// Tool *outcomes* (#639), for signals that read them.
				// Same event, same dedup set, separate key space.
				observed = a.observeToolResultsForWatchdog(ev, watchdogSeen) || observed
				// Billed spend + model turns (#713), for progress-based cost
				// alerting and turn enforcement. Skip partial streaming text
				// chunks so tracker.Totals() is not walked per token delta.
				if !ev.Partial {
					observed = a.observeSpendForWatchdog() || observed
				}
				// What the model SAID (#655), for the signal that
				// measures its absence. Deliberately NOT folded into
				// `observed`: assistant text can only clear a run,
				// never start or extend one, so re-running the enforce
				// pass on it would be work that cannot change an
				// outcome.
				a.observeAssistantTextForWatchdog(ev)
				// Enforce mode halts a loop WHILE it loops (#705). A
				// tool-call loop inside one turn never reaches the
				// post-turn drain below, so a boundary-only backstop
				// cannot fire on the shape it exists to catch. Gated on
				// a fresh observation — nothing can newly trip without
				// one, and streaming turns emit far more text deltas
				// than tool calls.
				if observed {
					a.enforceWatchdogInTurn()
				}
			}
			// The gate's own in-turn arm (#1081), on the same kind of
			// trigger as the watchdog's and for the same reason — its
			// count cannot move without a tool result — but on a
			// condition of its own rather than on `observed` above,
			// because that is scoped by `a.watchdog != nil` and the
			// gate's protection must not depend on whether an operator
			// wired a watchdog. Deliberately after the watchdog arm, so
			// that on a turn where both would fire the watchdog's
			// operator log line still goes out first and says the more
			// general thing.
			if hasToolResult(ev) {
				a.enforceRefusalStormInTurn(runCtx)
			}
			// Digest-savings observation. Walk FunctionResponse
			// parts for the `savings` sidecar the MCP digest wrap
			// stamps on every wrapped tool response, and append to
			// the session-scoped tracker. Fixes the multi-session
			// gap where the process-level `DigestOptions.OnResult`
			// callback wired in main.go never reached per-session
			// trackers (see tool_savings_observer.go's file
			// docstring for the full rationale).
			a.observeToolSavings(ev)
			// Context growth inside the turn (#975). Tool results enter
			// history between two usage measurements, so nothing else in
			// this loop sees them arrive; this is the only point at which
			// an oversized result can be noticed before the next request
			// is built around it.
			a.observeContextGrowth(ev)
			// Event-hook observation (WithEventHook). Fires alongside
			// watchdog observation so both observers see the same
			// event stream in the same order. Callback is expected
			// to be synchronous and quick (pkg/hooks bounds its
			// subprocess calls with per-hook timeouts).
			if a.onEvent != nil && ev != nil {
				a.onEvent(ev)
			}
			inYield = true
			cont := yield(ev, err)
			inYield = false
			if !cont {
				turnStopped.Store(true)
				cancel()
				return
			}
		}
	}

	return wrapWithCleanup(tapped, func() {
		a.runPostTurn(&turnCleanup{
			cancel:           cancel,
			endPreflight:     endPreflight,
			endTurnSpan:      endTurnSpan,
			approverTurn:     approverTurn,
			cancelGen:        cancelGen,
			promptID:         promptID,
			started:          started,
			promptTokens:     promptTokens,
			completionTokens: completionTokens,
			turnErr:          turnErr,
		}, postTurnSteps)
	})
}

// BackgroundManager returns the SubagentManager the agent was
// constructed with via WithBackgroundManager, or nil when none was
// wired. Used by spawn tools + the runner's REPL alert display to
// reach the manager without keeping a separate reference. Callers that
// need the concrete *background.Manager recover it with
// background.ManagerOf.
func (a *Agent) BackgroundManager() SubagentManager {
	if a == nil {
		return nil
	}
	return a.bgMgr
}

// RunWithContents drives one agent turn from a pre-built conversation
// history (genai.Contents) instead of a single prompt string. The
// trailing message is treated as the new user input; everything before
// it is pre-populated into a fresh session as history events.
//
// Each call uses a fresh sessionID so prior calls don't accumulate
// state — the caller-supplied history is authoritative. Use this when
// integrating with a runtime (the AX adapter is the motivating
// example) that supplies the full conversation history per turn
// rather than relying on a session-managed prompt.
//
// The last content's Role must be genai.RoleUser; non-user trailing
// messages return an error. Empty contents return an error.
func (a *Agent) RunWithContents(ctx context.Context, contents []*genai.Content) iter.Seq2[*session.Event, error] {
	return func(yield func(*session.Event, error) bool) {
		if len(contents) == 0 {
			yield(nil, fmt.Errorf("agent: RunWithContents: contents is empty"))
			return
		}
		last := contents[len(contents)-1]
		if last == nil || last.Role != genai.RoleUser {
			role := ""
			if last != nil {
				role = last.Role
			}
			yield(nil, fmt.Errorf("agent: RunWithContents: last content must be a user message, got role=%q", role))
			return
		}
		history := contents[:len(contents)-1]

		// gen_ai.agent.invocation.duration (#338) for the
		// RunWithContents path too (the AX adapter drives turns
		// exclusively through here). Timing starts after argument
		// validation — a contract violation isn't a turn. turnErr
		// tracks the last error yielded so the deferred record
		// carries error.type on failed turns.
		started := time.Now()
		var turnErr error
		defer func() { a.recordInvocation(time.Since(started).Seconds(), turnErr) }()

		sessionID, err := freshSessionID()
		if err != nil {
			turnErr = err
			yield(nil, err)
			return
		}

		createResp, err := a.sessionService.Create(ctx, &session.CreateRequest{
			AppName:   a.appName,
			UserID:    a.userID,
			SessionID: sessionID,
		})
		if err != nil {
			turnErr = fmt.Errorf("agent: RunWithContents: create session: %w", err)
			yield(nil, turnErr)
			return
		}
		sess := createResp.Session
		// This call created the session, so this call deletes it once
		// the iterator finishes (success, error, or early caller stop).
		// Without the cleanup every RunWithContents turn left one
		// durable session row behind — the AX adapter calls this
		// per-turn, so rows grew without bound. Best-effort and
		// detached from ctx so an interrupted turn still cleans up;
		// a failed delete just leaves one orphan row (the pre-fix
		// behavior for every row), so the error is dropped.
		defer func() {
			_ = a.sessionService.Delete(context.WithoutCancel(ctx), &session.DeleteRequest{
				AppName:   a.appName,
				UserID:    a.userID,
				SessionID: sessionID,
			})
		}()

		for i, c := range history {
			if c == nil {
				continue
			}
			ev := session.NewEvent(ctx, fmt.Sprintf("rwc-history-%d", i))
			ev.Author = authorFor(c.Role, a.agentName)
			ev.LLMResponse = adkmodel.LLMResponse{Content: c}
			if err := a.sessionService.AppendEvent(ctx, sess, ev); err != nil {
				turnErr = fmt.Errorf("agent: RunWithContents: append history event %d: %w", i, err)
				yield(nil, turnErr)
				return
			}
		}

		// Track the cancel func so Interrupt() can fire it during the
		// turn — mirrors Run(). Clearing happens via defer here
		// since we're already inside the closure.
		var (
			runCtx context.Context
			cancel context.CancelFunc
		)
		if a.maxWallclock > 0 {
			runCtx, cancel = context.WithTimeout(ctx, a.maxWallclock)
		} else {
			runCtx, cancel = context.WithCancel(ctx)
		}
		// defer cancel() releases the per-turn context on return —
		// without it every RunWithContents turn leaked a live
		// cancellable child ctx (#359). clearCancelInFlight is keyed
		// by generation so a late defer can't clobber a newer turn.
		cancelGen := a.setCancelInFlight(cancel)
		defer cancel()
		defer a.clearCancelInFlight(cancelGen)
		// No served call precedes this one: the session was created
		// above. Shadow any record inherited from a caller's turn, so a
		// bare 400 here is never retried (#1247).
		runCtx = models.WithPriorSuccess(runCtx, nil)
		a.snapshotTurnStartCost()
		preflight, endPreflight := a.turnPreflight()
		defer endPreflight()
		var flushSessionEvents func()
		runCtx, flushSessionEvents = a.prepareRunWithContentsContext(runCtx, preflight, sessionID)
		defer flushSessionEvents()
		for ev, err := range a.runner.Run(runCtx, a.userID, sessionID, last, adkagent.RunConfig{
			StreamingMode: a.streaming,
		}) {
			if err != nil {
				turnErr = err
			}
			if !yield(ev, err) {
				return
			}
		}
	}
}

// authorFor maps a genai role to the ADK Event.Author convention used
// by the runner: user messages → "user"; everything else (model, tool
// responses) → the agent's name.
func authorFor(role string, agentName string) string {
	if role == genai.RoleUser {
		return "user"
	}
	return agentName
}

// freshSessionID generates a unique session ID for one RunWithContents
// call. Uses crypto/rand so concurrent callers don't collide.
func freshSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("agent: generate session id: %w", err)
	}
	return "rwc-" + hex.EncodeToString(b[:]), nil
}

// Interrupt cancels the in-flight turn (if any) by invoking the
// stored cancel func. Returns true if there was something to cancel
// (a turn was in flight when called), false if the agent was idle
// (no-op). Safe for concurrent callers.
//
// Repeatable for as long as the turn is actually alive: the cancel
// func stays registered until the turn's own gen-keyed
// clearCancelInFlight fires from cleanup, so a second Interrupt while
// the first is still unwinding reports true again instead of "nothing
// in flight". It used to clear the func itself, which meant an
// operator whose first cancel didn't bite promptly — a tool ignoring
// its context, a model call mid-retry — pressed again and was told the
// agent was idle while it visibly kept working. context.CancelFunc is
// idempotent, so the repeat cancel costs nothing.
//
// Note this also keeps turnInFlight() true through the unwind, so
// Compact / Checkpoint keep refusing their mid-turn boundary writes
// (#355) until the turn has genuinely finished flushing — which is the
// window those refusals exist to protect.
//
// Cancellation propagates through context.Canceled to the in-flight
// model call. The agent's tools (bash, fetch_url, etc.) cancel
// their I/O when they see the cancel; the model call returns
// immediately with a partial response; the run loop emits any
// already-accumulated content and exits. Sessions, the event log,
// background subagents, and the attach registry all survive
// untouched.
//
// Interrupt cancels but does not hold: the driver is free to start
// another turn on the next wake. Use InterruptAndHold for the operator
// "stop and wait for my next instruction" gesture (see pause.go).
func (a *Agent) Interrupt() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	cancel := a.cancelInFlight
	a.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// setCancelInFlight stores the cancel func for the current turn and
// returns a generation token identifying this registration. The token
// is passed back to clearCancelInFlight so a late-firing older-turn
// cleanup can't clobber a newer turn's cancel (#359). Replaces any
// prior value — concurrent Run() calls on the same Agent are not
// supported (the agent's session ID is per-Agent, so a parallel Run
// would interleave events on the same session anyway).
func (a *Agent) setCancelInFlight(cancel context.CancelFunc) uint64 {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cancelSeq++
	a.cancelInFlight = cancel
	a.cancelInFlightGen = a.cancelSeq
	return a.cancelInFlightGen
}

// TurnInFlight reports whether a Run turn is currently executing on
// this agent — the same signal Interrupt() acts on, exported so callers
// that must not act on a session mid-turn can ask instead of guessing.
//
// The guarantee it carries is narrow but exact: registration happens in
// Run before runner.Run is handed the turn's message, and the clear
// happens in the post-drain cleanup, after the last event has been
// yielded (and therefore committed). Every event the RUNNER writes for
// the turn — the user message that opens it included — is thus written
// inside the interval where this reports true. That is what lets
// pkg/compose's auto-continue tell "the tail is an unanswered user
// message because the turn was interrupted" from "…because the turn is
// still generating" (#796), which the tail shape alone cannot
// distinguish (see ClassifyInterruptedTail). Events Run commits BEFORE
// registration are outside the interval — today that is #537's tail
// repair, which writes synthesized responses for a turn that was
// already interrupted, so a reader that sees them and no in-flight turn
// draws the same conclusion it would have drawn a moment earlier.
//
// It is per-Agent, and therefore per-session, and it knows only about
// turns THIS process is driving: a turn running in a peer daemon
// against a shared eventlog reports false here. Cross-daemon exclusion
// is the eventlog run lock's job (eventlog.Handle.AcquireLock), not
// this method's.
//
// Returns false for a nil agent.
func (a *Agent) TurnInFlight() bool { return a.turnInFlight() }

// turnInFlight reports whether a Run turn is currently executing on
// this agent. A turn registers its cancel func via setCancelInFlight
// once it starts driving the runner and clears it on cleanup, so a
// non-nil cancelInFlight is the in-flight signal. Used by Compact /
// Checkpoint to refuse mid-turn boundary writes (#355) and, via the
// exported TurnInFlight above, by auto-continue (#796).
func (a *Agent) turnInFlight() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cancelInFlight != nil
}

// clearCancelInFlight clears the stored cancel func only when gen
// matches the currently-registered generation. Avoids clobbering a
// newer turn's cancel when an older turn's cleanup runs late (the
// iter.Seq2 wrapper's defer might fire after the consumer has already
// started a follow-up turn — though see the no-concurrent-Run-per-
// Agent rule).
//
// Generation matching replaces the old pointer-identity check
// (reflect.Value.Pointer() on a context.CancelFunc returns the shared
// code pointer for every context.WithCancel cancel, so the guard was
// always true and a stale cleanup could silently clobber a live
// turn's cancel — making Interrupt a no-op; see #359).
func (a *Agent) clearCancelInFlight(gen uint64) {
	if a == nil || gen == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cancelInFlightGen == gen {
		a.cancelInFlight = nil
		a.cancelInFlightGen = 0
	}
}

// wrapWithCleanup wraps a session.Event iterator so cleanup runs
// when the consumer is done draining (cleanly or via early return).
// Used by Run() / RunWithContents to clear cancelInFlight when a
// turn ends.
func wrapWithCleanup(seq iter.Seq2[*session.Event, error], cleanup func()) iter.Seq2[*session.Event, error] {
	return func(yield func(*session.Event, error) bool) {
		defer cleanup()
		for ev, err := range seq {
			if !yield(ev, err) {
				return
			}
		}
	}
}

// SetAttachEmitter is the pre-#506 name of SetOperatorEventEmitter —
// the typed operator-event seam is transport-neutral; only its
// first consumer was attach.
//
// Deprecated: use SetOperatorEventEmitter. Removed in v4.0.
func (a *Agent) SetAttachEmitter(f func(eventType string, payload any)) {
	a.SetOperatorEventEmitter(f)
}

type runningAgentCtxKey struct{}

// WithRunningAgent attaches the executing *Agent to ctx so tool wrappers
// and callbacks shared across sessions can resolve the owning session's
// agent via FromContext (#1362). A nil agent is a no-op, and an outer
// session *Agent already on ctx is preserved so nested child-agent runs
// (e.g. background subagents whose inner *Agent has no standalone
// tracker) keep resolving to the owning session's *Agent.
func WithRunningAgent(ctx context.Context, a *Agent) context.Context {
	if a == nil || FromContext(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, runningAgentCtxKey{}, a)
}

// FromContext returns the *Agent attached to ctx by WithRunningAgent, or
// nil when none is present.
func FromContext(ctx context.Context) *Agent {
	if ctx == nil {
		return nil
	}
	a, _ := ctx.Value(runningAgentCtxKey{}).(*Agent)
	return a
}
