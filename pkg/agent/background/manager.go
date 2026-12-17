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

// Package background manages in-process and remote (A2A) background subagents
// spawned at runtime by a parent agent.
//
// A Manager owns subagent lifecycle, session-branch isolation, roster caps,
// parallel-write coordination, and the spawn_agent tool family exposed to the
// parent model.
package background

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/agent/autonomous"
	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/models"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	coretools "github.com/go-steer/core-agent/v3/pkg/tools"
)

// defaultMaxDepth caps how deep the background subagent tree can go by
// default. Mirrors the parallel-tool-call subagent depth cap in pkg/agent.
const defaultMaxDepth = 2

// DefaultMaxTerminalHandles is the default cap on how many terminal
// (completed / failed / stopped / deferred) subagent handles a Manager
// retains in its roster (#1366). Running handles are never evicted;
// when terminal entries exceed the cap, the oldest by StartedAt are
// evicted.
const DefaultMaxTerminalHandles = 64

// Manager owns the lifecycle of in-process background
// subagents that the parent agent's model decides to spawn at runtime
// via the spawn_agent tool family (see background_tools.go).
//
// One manager backs one parent agent. The manager:
//
//   - constructs each spawned subagent against the parent's session
//     service (with branch isolation), the parent's permissions gate
//     (inherited wholesale), and a fresh model.LLM (one client per
//     spawn, see docs/archive/background-subagents-design.md);
//
//   - runs each subagent in its own goroutine via RunAutonomous with
//     per-subagent budgets;
//
//   - multiplexes alert + completion messages from every running
//     subagent onto a single channel the parent's run loop drains
//     before each turn (see Agent.Run);
//
//   - enforces a configurable max-concurrent cap on top of the
//     subagent depth cap (the existing CurrentSubagentDepth check
//     from subagent.go) so a runaway model can't spawn unboundedly.
//
// Construction order is intentional: the manager is built first
// (without a parent reference), the spawn-related tools are built
// against the manager, the parent agent.New is called with those
// tools registered and the manager wired via WithBackgroundManager.
// agent.New stamps the parent back-reference onto the manager during
// construction so Spawn can read parent.SessionService / AppName /
// UserID / SessionID without the consumer plumbing them twice.
type Manager struct {
	mu sync.Mutex

	// Set by WithBackgroundManager when the parent agent is built.
	parent *agent.Agent

	// Required at construction.
	provider models.Provider
	modelID  string

	// Required for the autonomous deadlock guard and (transitively)
	// for tools that read it via the chain established at parent
	// construction. Inherited by every spawned subagent.
	gate *permissions.Gate

	// compactor, when non-nil, overrides the parent agent's Compactor
	// for every spawned subagent (#1298). When nil, each spawn inherits
	// parent.Compactor().
	compactor agent.Compactor

	// Catalog of tools the model may list in spawn_agent.tools /
	// spawn_agent.extras. Lookup is by Name(). The manager always
	// adds report_alert + report_completed regardless of what the
	// model requested.
	catalog map[string]tool.Tool

	maxDepth         int
	maxConcurrent    int
	maxTerminal      int
	defaultBudgets   Budgets
	defaultScheduler coretools.Scheduler

	// parallelWrites is the resolved safety.parallel_subagent_writes
	// policy: refuse (default) / warn / allow / worktree. See parallelwrites.go.
	parallelWrites  string
	worktreeBaseDir string

	// predefined is the operator-curated roster the model can spawn by
	// reference (spawn_agent {agent: "<name>"}), keyed by spec name.
	// Templates: each carries a persona, tool grant, model, and budgets
	// a reference spawn may only narrow. Read-only after construction.
	predefined map[string]Spec
	// templates is the richer roster of DECLARATIVE subagents — those with
	// pre-resolved instruction + model factory + toolsets (MCP + skills),
	// including rooted subagents with their own content root. Keyed by
	// name; disjoint from predefined. Populated by the declarative-subagent
	// builder via SetSubagentTemplates so the same subagent the parent can
	// call synchronously (agent.WithSubagents) is also spawnable async by
	// reference (#626, option B).
	templates map[string]SubagentTemplate
	// allowAdhoc gates inline-persona (ad-hoc) spawns. Off by default so
	// an unattended daemon's model can only spawn operator-vetted specs.
	allowAdhoc bool
	// smallModelID backs the "small" model override; empty means the
	// small tier isn't configured and "small" spawns are rejected.
	smallModelID string
	// spawnPricing vets the model a spawn is about to run on against the
	// host's cost ceilings (WithSpawnPricingCheck); nil checks nothing.
	spawnPricing func(SpawnPricing) error
	// syncWaitTimeout bounds how long a synchronous spawn (spawn_agent
	// {wait: true}, #626/D5) may hold the parent turn open before the tool
	// returns a partial/timeout result. Distinct from — and typically
	// tighter than — a subagent's own fire-and-continue wall-clock budget:
	// the subagent keeps running (its result later pushed), only the parent's
	// wait is capped. Zero means wait indefinitely (until the subagent's own
	// budget or the parent ctx ends it).
	syncWaitTimeout time.Duration
	// instanceSeq gives each predefined spec a monotonic instance
	// counter for auto-derived names ("cluster-1", "cluster-2", ...).
	instanceSeq map[string]int

	agents       map[string]*Handle
	alerts       chan Alert
	alertMeta    []queuedAlert // parallel queue identity mirror under mu; bounded by cap(alerts)
	nextAlertSeq uint64        // monotonic sequence ID assigned to queued alerts under mu
	onAlert      func(Alert)   // optional synchronous hook, set via OnAlert
	closed       bool

	// droppedAlerts counts alerts pushAlert evicted to make room
	// since the last PrependPendingAlerts drain. Read-and-cleared
	// there so the parent's model is told its subagents reported
	// things it will never see, instead of the drop being a line in
	// the daemon's stderr nobody reads (#780).
	droppedAlerts int
}

// OnAlert installs a synchronous hook called from pushAlert before
// the channel send. Useful for surfacing alerts to side channels
// (e.g. the REPL's inline display) without competing with the model-
// context drain on Alerts() / PrependPendingAlerts. Pass nil to
// clear.
//
// The hook runs in whichever goroutine triggered the alert
// (typically a subagent's goroutine for report_alert, the Spawn
// goroutine for completion). Hooks should not block.
func (m *Manager) OnAlert(h func(Alert)) {
	m.mu.Lock()
	m.onAlert = h
	m.mu.Unlock()
}

// Handle is the lifecycle record for one spawned subagent.
// Exposed read-only via Manager.List / Manager.Get so operator
// surfaces (attach hub, TUI) and the stop_agent tool can introspect
// status without reaching into internal state.
type Handle struct {
	Name      string
	Branch    string
	StartedAt time.Time

	// writesFS records whether this subagent's granted tools could
	// modify the shared working directory (#653). Set at construction,
	// never mutated, so the parallel-write guard can read it while
	// holding only m.mu.
	writesFS bool

	// holdsParentLock records whether a waiting spawn_agent must retain
	// the parent's mutation lock through awaitResult (#1563). True when
	// writesFS is true, OR when the child can spawn in-process writer
	// grandchildren into the parent's shared tree (holds spawn_agent
	// under a non-worktree parallel-write policy). Set at construction,
	// never mutated.
	holdsParentLock bool

	// worktreeDir and worktreeCleanup hold the isolated git worktree
	// provisioned for this subagent when safety.parallel_subagent_writes
	// is "worktree" (#653). Empty/nil when the subagent shares the
	// parent's working directory. Guarded by mu.
	worktreeDir     string
	worktreeCleanup func()
	cleanupOnDone   bool

	mu               sync.Mutex
	status           Status
	result           *autonomous.RunResult
	err              error
	cancel           context.CancelFunc
	done             chan struct{}
	sync             syncClaim
	terminalAlertSeq uint64

	// wake is the schedule event the subagent is sleeping on, zero when
	// no wake is pending. Fed by the autonomous driver's schedule hook,
	// which clears it as soon as the scheduler returns (#1283).
	wake coretools.ScheduleEvent
	// lastAlert and lastText back LastReport while the subagent runs:
	// the text of its latest report_alert, and of its latest
	// consolidated model message (#1283).
	lastAlert string
	lastText  string
}

// WorktreeDir returns the isolated git worktree directory provisioned
// for this subagent when safety.parallel_subagent_writes is "worktree",
// or "" when the subagent shares the parent's working directory (#653).
func (h *Handle) WorktreeDir() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.worktreeDir
}

func (h *Handle) setWorktree(dir string, cleanup func()) {
	h.mu.Lock()
	h.worktreeDir = dir
	h.worktreeCleanup = cleanup
	runNow := h.cleanupOnDone
	h.mu.Unlock()
	if runNow && cleanup != nil {
		cleanup()
	}
}

func (h *Handle) cleanupWorktree() {
	if h == nil {
		return
	}
	h.mu.Lock()
	select {
	case <-h.done:
		fn := h.worktreeCleanup
		h.mu.Unlock()
		if fn != nil {
			fn()
		}
	default:
		h.cleanupOnDone = true
		h.mu.Unlock()
	}
}

func (h *Handle) finishDone() {
	h.mu.Lock()
	close(h.done)
	var fn func()
	if h.cleanupOnDone {
		fn = h.worktreeCleanup
	}
	h.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// syncClaim tracks whether a spawn_agent {wait: true} caller is going
// to consume this subagent's completion inline, so the completion
// goroutine can skip the redundant terminal alert (#646). Without it a
// successful synchronous spawn surfaces its result twice: once as the
// tool result, and again as a "[Background reports]" line on the
// parent's next turn.
//
// The three states exist to resolve the race between the waiter timing
// out and the goroutine finishing. Both transitions happen under
// Handle.mu, so exactly one of them wins:
//
//   - the goroutine wins → syncConsumed, alert suppressed, and a waiter
//     that was mid-timeout learns it must deliver inline after all;
//   - the waiter wins → syncNone, and the goroutine pushes the alert as
//     it would for a fire-and-continue spawn.
type syncClaim int

const (
	// syncNone: no synchronous waiter; terminal alerts go to the parent
	// inbox as usual.
	syncNone syncClaim = iota
	// syncClaimed: a wait:true caller intends to consume the completion
	// inline and has not yet given up.
	syncClaimed
	// syncConsumed: the completion goroutine honored a claim and skipped
	// the terminal alert. The waiter MUST deliver the result inline.
	syncConsumed
	// syncPassed: the completion goroutine passed takeSyncClaim with no
	// active claim and is delivering the terminal alert to the inbox.
	syncPassed
)

// claimSync registers a synchronous waiter's intent to consume this
// subagent's completion inline. Returns false when the handle is
// already terminal — the completion goroutine has passed the
// suppression check, so its alert is already on its way and the waiter
// must not assume it was suppressed.
func (h *Handle) claimSync() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	select {
	case <-h.done:
		return false
	default:
	}
	if h.sync != syncNone {
		// A second concurrent waiter on the same handle can't happen via
		// spawn_agent (one tool call owns one fresh handle), but SpawnRef
		// hands handles to operator surfaces too. Leave the first claim.
		return false
	}
	h.sync = syncClaimed
	return true
}

// takeSyncClaim is called by the completion goroutine just before it
// would push the terminal alert. It reports whether a synchronous
// waiter claimed this completion, in which case the alert is skipped
// and the claim is marked consumed so a racing timeout can tell that
// the result was suppressed on its behalf.
func (h *Handle) takeSyncClaim() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sync != syncClaimed {
		h.sync = syncPassed
		return false
	}
	h.sync = syncConsumed
	return true
}

// releaseSync is called by a synchronous waiter that is giving up
// (sync-wait timeout or parent cancellation). It returns true when the
// claim was still outstanding — the completion, whenever it lands, will
// alert normally. It returns false when the goroutine already consumed
// the claim in the race window, meaning the alert was suppressed and
// the waiter must deliver the result inline instead of reporting
// "still running".
func (h *Handle) releaseSync() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sync == syncClaimed {
		h.sync = syncNone
		return true
	}
	return false
}

// Status is the lifecycle state of a background subagent.
type Status int

const (
	// StatusRunning — goroutine alive, RunAutonomous loop active.
	StatusRunning Status = iota
	// StatusCompleted — RunAutonomous returned with Reason==Completed.
	StatusCompleted
	// StatusFailed — RunAutonomous returned with a non-Completed
	// terminal reason (MaxTurns, MaxCost, error, etc.).
	StatusFailed
	// StatusStopped — explicit Stop() canceled the run.
	StatusStopped
	// StatusDeferred — RunAutonomous cleanly deferred or hit a budget cap.
	StatusDeferred
)

// String renders the status for tool results and diagnostics.
func (s Status) String() string {
	switch s {
	case StatusRunning:
		return "running"
	case StatusCompleted:
		return "completed"
	case StatusFailed:
		return "failed"
	case StatusStopped:
		return "stopped"
	case StatusDeferred:
		return "deferred"
	default:
		return "?"
	}
}

// Status returns the current status (safe for concurrent callers).
func (h *Handle) Status() Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.status
}

// Result returns the terminal RunResult if the subagent has finished,
// or nil if it's still running.
func (h *Handle) Result() *autonomous.RunResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.result == nil {
		return nil
	}
	r := *h.result
	return &r
}

// PendingWake returns the wake the subagent is sleeping on, and false
// when none is pending. Only a subagent spawned with a scheduler that
// waits in-process (scheduler "sleep") ever has one; its Status stays
// "running" while it sleeps (#1283).
func (h *Handle) PendingWake() (coretools.ScheduleEvent, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.wake, !h.wake.WakeAt.IsZero()
}

func (h *Handle) setWake(ev coretools.ScheduleEvent) {
	h.mu.Lock()
	h.wake = ev
	h.mu.Unlock()
}

// LastReport returns the text an operator surface should show as the
// subagent's progress. Once the run has finished, what it handed back
// through its return tool, else its final text. Until then, the latest
// report_alert text, or failing that the latest model message, so a
// running subagent's roster row is not blank (#1283).
//
// A finished run that left neither reports "": the live text described
// work in progress, and pairing it with a terminal status would present
// mid-run narration as the outcome.
func (h *Handle) LastReport() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.result != nil {
		if banked := bankedResult(h.result); banked != "" {
			return banked
		}
		return h.result.FinalText
	}
	if h.lastAlert != "" {
		return h.lastAlert
	}
	return h.lastText
}

// maxLiveReportBytes caps the live text LastReport carries. It rides on
// every GET /agents row, which TUIs poll, and they show only the first
// line of it anyway.
const maxLiveReportBytes = 1024

// clipLiveReport trims text and cuts it to maxLiveReportBytes without
// splitting a UTF-8 sequence.
func clipLiveReport(text string) string {
	text = strings.TrimSpace(text)
	if len(text) <= maxLiveReportBytes {
		return text
	}
	cut := maxLiveReportBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}

func (h *Handle) noteAlert(text string) {
	if text = clipLiveReport(text); text == "" {
		return
	}
	h.mu.Lock()
	h.lastAlert = text
	h.mu.Unlock()
}

// noteModelEvent records the text of a consolidated model message.
// Partials are skipped because ADK emits the consolidated event in both
// streaming and non-streaming mode, and thoughts because they are not
// what the subagent said.
func (h *Handle) noteModelEvent(ev *session.Event) {
	if ev == nil || ev.Partial || ev.Content == nil || ev.Content.Role != genai.RoleModel {
		return
	}
	var b strings.Builder
	for _, p := range ev.Content.Parts {
		if p == nil || p.Thought || p.Text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(p.Text)
	}
	text := clipLiveReport(b.String())
	if text == "" {
		return
	}
	h.mu.Lock()
	h.lastText = text
	h.mu.Unlock()
}

// Err returns the terminal error if the subagent's RunAutonomous
// returned one. Nil while running or on clean completion.
func (h *Handle) Err() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err
}

// Done returns a channel that closes when the subagent's goroutine
// exits. Use to wait for completion from the parent without polling.
func (h *Handle) Done() <-chan struct{} {
	return h.done
}

// Budgets bounds a single spawned subagent's run. Zero
// values mean no cap for that dimension. The manager's
// WithDefaultBudgets supplies the defaults; per-spawn
// overrides come from the spawn_agent tool args.
type Budgets struct {
	MaxTurns       int
	MaxCost        float64
	MaxWallclock   time.Duration
	PerTurnTimeout time.Duration
	// FinalReport, when true, grants ONE tool-withdrawn synthesis call
	// (keeping only return/done or finish_task callable) when a budget
	// ceiling (MaxTurns, MaxCost, or MaxWallclock) is reached after work
	// has started (#1304).
	FinalReport bool
	// SoftBudgetThreshold, when in (0, 1) (for example
	// autonomous.DefaultSoftBudgetThreshold, 0.80), enables a single
	// wrap-up notice once spend reaches SoftBudgetThreshold*MaxCost or
	// within the final autonomous.DefaultSoftTurnsRemaining turns of
	// MaxTurns (#1304). Zero disables the notice.
	SoftBudgetThreshold float64
}

// Alert is one report message a spawned subagent (or the manager
// itself on completion) emitted upward to the parent.
type Alert struct {
	From      string
	Text      string
	Timestamp time.Time
	Kind      string // "alert" (default) | "completed" | "failed" | "stopped"

	// stopClass is runtime-stamped by terminal alert emitters so
	// compactAlertGuidance never mistakes model-authored payload text for
	// framework outcome metadata (#1053). Empty on mid-run/synthetic alerts.
	stopClass StopClass
}

// Spec is the request shape a single Spawn call expects.
// Built from the spawn_agent tool args by the tool handler.
type Spec struct {
	Name string
	// Description is a one-line summary of what this subagent is for.
	// Surfaced to the operator catalog (#627) and — for a predefined
	// spec, which the parent can reference by name — into the
	// spawn_agent schema the model routes from (#640). Optional, but a
	// spec without one is harder for the parent to route to.
	Description string
	// SystemPrompt is the subagent's task-specific instruction.
	// Since #459 it COMPOSES: the built agent gets the layered
	// baseline (agent.CoreInstruction + provider quirks +
	// agent.AutonomousOverlay) with this text appended as a layer-5
	// block — so spawned subagents keep the compaction contract and
	// edit-safety rules they previously lost to the full replace.
	// Set ReplaceSystemPrompt for the old bare-prompt behavior.
	SystemPrompt string
	// ReplaceSystemPrompt, when true, restores the pre-#459
	// semantics: SystemPrompt fully replaces the layered baseline
	// (agent.WithInstruction). The subagent then carries NO harness
	// contract — compaction summaries arrive unexplained — so use
	// only when you are supplying your own complete prompt.
	ReplaceSystemPrompt bool
	Goal                string
	Tools               []string
	Extras              []string
	Budgets             Budgets
	// ModelID selects the model this subagent runs on. Empty means
	// "inherit the manager's model" (m.modelID — typically the parent's).
	// A predefined spec carries its operator-configured model here; a
	// per-spawn "small" override rewrites it to the manager's small-tier
	// model id (see resolvePredefinedSpec / WithSmallModelID, #626).
	ModelID string
	// Scheduler selects the between-turn scheduler the subagent's
	// RunAutonomous loop honors. Valid values: "" or "default" (use
	// the manager's WithDefaultScheduler — may itself be
	// nil), "sleep" (in-process goroutine sleep), "exit_on_defer"
	// (orchestrator-managed exit), "none" (no scheduler — the
	// schedule_next_turn tool won't be registered for this subagent).
	Scheduler string
	// Mode selects how the subagent's loop terminates. Empty derives
	// it from Scheduler; see Mode.
	Mode Mode
	// InheritInput automatically appends the parent turn's triggering
	// message verbatim to Goal before launching (#1499).
	InheritInput bool
	// Memory narrows the parent's memory router for this subagent (#948).
	Memory *config.SubagentMemoryConfig
	// Capability is the subagent's capability preset used as the default
	// when deriving shared memory scopes (#948).
	Capability string
	// Ref is the predefined-spec name this spec was resolved from, set
	// by the reference path (resolvePredefinedSpec) and empty for an
	// ad-hoc, inline-authored one. Name is rewritten to a per-instance
	// name before the spawn ("triage-2"), so Ref is what survives to
	// say WHICH configured subagent is running — the self-spawn guard
	// matches on it (#732).
	Ref string
	// curatedMaxCost is set by resolvePredefinedSpec when Budgets.MaxCost
	// descends from the operator-curated spec's own budget (tightening
	// can lower it, never raise it), so the spawn pricing check treats it
	// as explicit (SpawnPricing.MaxCostExplicit), as it does a declarative
	// template's. Unexported: a library caller's own Spec cannot claim it.
	curatedMaxCost bool
}

// Mode distinguishes the two things "background subagent" has always
// meant, which want opposite termination rules (#730).
//
// A BOUNDED delegation is handed one task and is done when it stops
// working: the first turn that ends without the model asking for
// another tool ends the run, and its last message is the deliverable.
// The return tool is registered too and ranked above that (#745), so a
// model that calls it hands back a curated result instead — but a model
// that forgets still ends, which is the property that matters.
//
// A STANDING worker is a loop that watches something. A turn that
// produces only text is a status report, so the driver feeds it the
// continuation prompt and keeps going until a budget fires, the
// scheduler defers it, or it calls the return tool. This is the
// pre-#730 behavior, unchanged.
type Mode string

const (
	// ModeAuto derives the mode: standing when a scheduler is
	// installed (an agent that asks to be re-run later is by
	// definition not finished when it stops talking), bounded
	// otherwise. This is the zero value, and the default for every
	// spawn that doesn't say.
	ModeAuto Mode = ""
	// ModeBounded forces the one-task delegation contract.
	ModeBounded Mode = "bounded"
	// ModeStanding forces the watch-loop contract.
	ModeStanding Mode = "standing"
)

// ManagerOption configures NewManager.
type ManagerOption func(*bgMgrConfig)

type bgMgrConfig struct {
	provider            models.Provider
	modelID             string
	gate                *permissions.Gate
	compactor           agent.Compactor
	catalog             []tool.Tool
	maxDepth            int
	maxConcurrent       int
	maxTerminal         int
	defaultBudgets      Budgets
	finalReportSet      bool
	finalReport         bool
	softBudgetSet       bool
	softBudgetThreshold float64
	defaultScheduler    coretools.Scheduler
	alertBuffer         int
	predefined          []Spec
	templates           []SubagentTemplate
	allowAdhoc          bool
	smallModelID        string
	spawnPricing        func(SpawnPricing) error
	syncWaitTimeout     time.Duration
	parallelWrites      string
	worktreeBaseDir     string
}

// WithProvider wires the model provider + model ID used to
// build a fresh LLM client per spawn. Required.
func WithProvider(p models.Provider, modelID string) ManagerOption {
	return func(c *bgMgrConfig) { c.provider = p; c.modelID = modelID }
}

// WithGate wires the permissions gate that spawned
// subagents inherit (by reference; same instance). Required when
// running in ask/allow mode; the manager rejects spawn requests when
// the gate is in ask-mode without a prompter (same deadlock guard as
// RunAutonomous).
func WithGate(g *permissions.Gate) ManagerOption {
	return func(c *bgMgrConfig) { c.gate = g }
}

// WithCompactor wires an explicit Compactor for every spawned
// background subagent (#1298). When omitted (or nil), each spawned
// subagent inherits the parent agent's Compactor (parent.Compactor()).
func WithCompactor(comp agent.Compactor) ManagerOption {
	return func(c *bgMgrConfig) { c.compactor = comp }
}

// WithCatalog registers the tool instances spawn_agent
// arguments can refer to by name. Pass the parent's already-gated
// tool list (typically tools.Default() plus any MCP/skill tools
// flattened to a single slice); the manager looks up each requested
// tool by Tool.Name(). Tools not listed here can't be requested.
func WithCatalog(tools []tool.Tool) ManagerOption {
	return func(c *bgMgrConfig) { c.catalog = tools }
}

// WithMaxDepth caps how deep the subagent tree can go.
// A spawn from a context already at depth>=N returns an error result
// instead of nesting further. Default 2.
func WithMaxDepth(n int) ManagerOption {
	return func(c *bgMgrConfig) { c.maxDepth = n }
}

// WithMaxConcurrent caps how many subagents can be Running
// at once. Spawn calls that would exceed this return a clean tool-
// result error the model can adapt to. Default 8.
func WithMaxConcurrent(n int) ManagerOption {
	return func(c *bgMgrConfig) { c.maxConcurrent = n }
}

// WithMaxTerminalHandles caps how many terminal subagent handles remain
// in the manager's roster (#1366). Running subagents are never evicted;
// when terminal entries exceed n, the oldest by StartedAt are removed.
// Default DefaultMaxTerminalHandles (64).
func WithMaxTerminalHandles(n int) ManagerOption {
	return func(c *bgMgrConfig) { c.maxTerminal = n }
}

// WithParallelWritePolicy selects what happens when a write-capable
// subagent would start while another write-capable subagent is still
// running (#653).
//
// One of "refuse" (default), "worktree", "warn", or "allow"; empty or
// unrecognized resolves to "refuse". See config.SafetyConfig.ParallelSubagentWrites
// for the operator-facing description.
func WithParallelWritePolicy(mode string) ManagerOption {
	return func(c *bgMgrConfig) { c.parallelWrites = mode }
}

// WithWorktreeBaseDir overrides the git repository directory from which
// per-subagent git worktrees are created when WithParallelWritePolicy("worktree")
// is active (#653). Empty defaults to the process working directory.
func WithWorktreeBaseDir(dir string) ManagerOption {
	return func(c *bgMgrConfig) { c.worktreeBaseDir = dir }
}

// WithDefaultBudgets sets the budgets a spawn request
// inherits when its own per-call args don't override. Default:
// 50 turns / $1.00 / 10 minutes, no per-turn timeout.
func WithDefaultBudgets(b Budgets) ManagerOption {
	return func(c *bgMgrConfig) { c.defaultBudgets = b }
}

// WithFinalReport sets the default FinalReport behavior inherited by spawned
// subagents when their own Spec.Budgets or SubagentTemplate.Budgets leaves
// FinalReport false (#1304). Unlike WithDefaultBudgets, this preserves the
// default turn/cost/wall-clock caps regardless of option order.
func WithFinalReport(enabled bool) ManagerOption {
	return func(c *bgMgrConfig) {
		c.finalReportSet = true
		c.finalReport = enabled
	}
}

// WithSoftBudgetNotice sets the default soft budget wrap-up threshold
// inherited by spawned subagents (see autonomous.WithSoftBudgetNotice, #1304).
// Values in (0, 1) enable the notice; values <= 0, >= 1, or NaN disable it.
// Unlike WithDefaultBudgets, this preserves the default turn/cost/wall-clock
// caps regardless of option order.
func WithSoftBudgetNotice(threshold float64) ManagerOption {
	return func(c *bgMgrConfig) {
		c.softBudgetSet = true
		if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold <= 0 || threshold >= 1 {
			c.softBudgetThreshold = 0
			return
		}
		c.softBudgetThreshold = threshold
	}
}

// WithDefaultScheduler sets the tools.Scheduler that spawned
// subagents inherit when the per-spawn Spec.Scheduler is
// empty or "default". Pass tools.SleepScheduler() for the canonical
// in-process supervisor topology where the parent runs as a long-lived
// daemon and children sleep between scans. Pass tools.ExitOnDeferScheduler()
// for orchestrator-managed deployments. Pass nil (or leave unset) to
// run subagents without between-turn pacing — the schedule_next_turn
// tool is then unavailable to those subagents.
//
// Per-spawn overrides via Spec.Scheduler win when supplied;
// see Spawn / NewSpawnAgentTool.
func WithDefaultScheduler(s coretools.Scheduler) ManagerOption {
	return func(c *bgMgrConfig) { c.defaultScheduler = s }
}

// WithAlertBuffer sets the alert channel buffer. When full,
// the oldest pending alert is dropped to make room (with a warning
// logged). Default 256; non-positive values fall back to the default
// so the drop-oldest queue is always buffered.
func WithAlertBuffer(n int) ManagerOption {
	return func(c *bgMgrConfig) { c.alertBuffer = n }
}

// WithPredefinedSpecs registers the operator-curated subagent roster
// the parent's model can spawn by reference (spawn_agent {agent:
// "<name>"}, #626). Each spec is a template: its SystemPrompt, tool
// grant, model (Spec.ModelID), and budgets are what a reference spawn
// inherits and may only narrow. Names must be unique and non-empty;
// each spec needs a SystemPrompt (its persona). Goal may be empty — the
// parent supplies the task per spawn. Duplicate or invalid specs make
// NewManager return an error.
func WithPredefinedSpecs(specs []Spec) ManagerOption {
	return func(c *bgMgrConfig) { c.predefined = specs }
}

// WithAllowAdhoc permits inline-persona (ad-hoc) spawns — the parent's
// model authoring a fresh system_prompt at spawn time rather than
// referencing a predefined spec. Off by default (the daemon posture):
// an unattended daemon should only spawn operator-vetted specs. Turn it
// on for interactive/dev sessions where a human is steering.
func WithAllowAdhoc(allow bool) ManagerOption {
	return func(c *bgMgrConfig) { c.allowAdhoc = allow }
}

// WithSmallModelID sets the model id the "small" per-spawn model
// override resolves to (D2). Without it, spawns requesting model:
// "small" are rejected with ErrNoSmallModel.
func WithSmallModelID(id string) ManagerOption {
	return func(c *bgMgrConfig) { c.smallModelID = id }
}

// WithSpawnPricingCheck vets the model each spawn is about to run on,
// with the backend that will bill it, before anything is reserved or
// built. A non-nil error refuses the spawn and is returned to the caller
// as-is (the parent's model sees it as the tool result).
//
// It is the runtime door of the host's unpriced-model policy: an
// ad-hoc spawn may name any model, and "small" downshifts to the small
// tier, so a model the host vetted at startup is not the only one a
// spawn can reach. The host owns the policy because only it knows where
// its ceilings came from (operator-set, or an unattended default that
// only warns); the manager just asks.
func WithSpawnPricingCheck(check func(SpawnPricing) error) ManagerOption {
	return func(c *bgMgrConfig) { c.spawnPricing = check }
}

// SpawnPricing is the spawn WithSpawnPricingCheck is asked about: the
// model it will run on, and the dollar budget it will run under. A
// budget on a model nobody prices can never hold, since the subagent's
// spend is counted at $0.
type SpawnPricing struct {
	ModelID string
	// Backend names the backend that bills ModelID ("" = the process
	// backend).
	Backend string
	// MaxCost is the spawn's effective budgets.max_cost_usd, defaults
	// merged in; 0 for none.
	MaxCost float64
	// MaxCostExplicit reports that an operator wrote MaxCost: an attach
	// caller's max_cost_usd (SpawnSubagent), a declarative subagent's
	// configured budget, or a predefined spec's own (WithPredefinedSpecs).
	// A manager default or a budget the parent's model chose in a
	// spawn_agent call is not.
	MaxCostExplicit bool
}

// WithSyncWaitTimeout bounds how long a synchronous spawn (spawn_agent
// {wait: true}, #626) holds the parent turn open before returning a
// partial/timeout result. The subagent keeps running in the background
// past the timeout (its result later pushed via [Background reports]); only
// the parent's blocking wait is capped. Zero (the default) waits until the
// subagent finishes on its own budget or the parent context is canceled.
func WithSyncWaitTimeout(d time.Duration) ManagerOption {
	return func(c *bgMgrConfig) { c.syncWaitTimeout = d }
}

// NewManager builds a manager from the supplied
// options. Required: provider + modelID (WithProvider).
// The parent agent reference is established later by
// WithBackgroundManager when the parent is constructed via agent.New
// — until that wiring happens, Spawn returns ErrNoParent.
func NewManager(opts ...ManagerOption) (*Manager, error) {
	cfg := bgMgrConfig{
		maxDepth:      defaultMaxDepth,
		maxConcurrent: 8,
		maxTerminal:   DefaultMaxTerminalHandles,
		alertBuffer:   256,
		defaultBudgets: Budgets{
			MaxTurns:     50,
			MaxCost:      1.0,
			MaxWallclock: 10 * time.Minute,
		},
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.finalReportSet {
		cfg.defaultBudgets.FinalReport = cfg.finalReport
	}
	if cfg.softBudgetSet {
		cfg.defaultBudgets.SoftBudgetThreshold = cfg.softBudgetThreshold
	}
	if cfg.provider == nil {
		return nil, errors.New("background: WithProvider is required")
	}
	if cfg.modelID == "" {
		return nil, errors.New("background: WithProvider needs a non-empty modelID")
	}
	catalog := make(map[string]tool.Tool, len(cfg.catalog))
	for _, t := range cfg.catalog {
		if t == nil {
			continue
		}
		catalog[t.Name()] = t
	}
	predefined := make(map[string]Spec, len(cfg.predefined))
	for _, s := range cfg.predefined {
		if err := validatePredefinedSpec(s); err != nil {
			return nil, err
		}
		if _, dup := predefined[s.Name]; dup {
			return nil, fmt.Errorf("background: duplicate predefined subagent name %q", s.Name)
		}
		predefined[s.Name] = s
	}
	if cfg.alertBuffer <= 0 {
		cfg.alertBuffer = 256
	}
	m := &Manager{
		provider:         cfg.provider,
		modelID:          cfg.modelID,
		gate:             cfg.gate,
		compactor:        cfg.compactor,
		catalog:          catalog,
		maxDepth:         cfg.maxDepth,
		maxConcurrent:    cfg.maxConcurrent,
		maxTerminal:      cfg.maxTerminal,
		parallelWrites:   resolveWritePolicy(cfg.parallelWrites),
		worktreeBaseDir:  cfg.worktreeBaseDir,
		defaultBudgets:   cfg.defaultBudgets,
		defaultScheduler: cfg.defaultScheduler,
		predefined:       predefined,
		templates:        make(map[string]SubagentTemplate),
		allowAdhoc:       cfg.allowAdhoc,
		smallModelID:     cfg.smallModelID,
		spawnPricing:     cfg.spawnPricing,
		syncWaitTimeout:  cfg.syncWaitTimeout,
		instanceSeq:      make(map[string]int),
		agents:           make(map[string]*Handle),
		alerts:           make(chan Alert, cfg.alertBuffer),
	}
	// Declarative-subagent templates passed at construction (rare — most
	// callers use SetSubagentTemplates because the builder runs after the
	// manager exists). Validated + collision-checked the same way.
	if len(cfg.templates) > 0 {
		if err := m.SetSubagentTemplates(cfg.templates); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// validatePredefinedSpec checks a roster entry at construction time.
// Unlike validateSpec (the per-spawn check), Goal may be empty here — a
// template spec typically has its goal supplied per spawn — but Name
// and SystemPrompt are required, and Name must be branch-safe since it
// seeds auto-derived instance names.
func validatePredefinedSpec(spec Spec) error {
	if err := validateSpawnName(spec.Name); err != nil {
		return err
	}
	if strings.TrimSpace(spec.SystemPrompt) == "" {
		return fmt.Errorf("background: predefined spec %q needs a SystemPrompt", spec.Name)
	}
	return nil
}

// ErrUnknownScheduler is wrapped and returned by Spawn when a
// spec.Scheduler value isn't one of the recognized choices.
var ErrUnknownScheduler = errors.New("background: unknown scheduler choice")

// resolveScheduler maps a Spec.Scheduler string to a
// tools.Scheduler instance. Recognized values: "" / "default" / "sleep"
// / "exit_on_defer" / "none". Returns ErrUnknownScheduler for
// anything else.
func (m *Manager) resolveScheduler(choice string) (coretools.Scheduler, error) {
	switch choice {
	case "", "default":
		return m.defaultScheduler, nil
	case "sleep":
		return coretools.SleepScheduler(), nil
	case "exit_on_defer":
		return coretools.ExitOnDeferScheduler(), nil
	case "none":
		return nil, nil
	default:
		return nil, fmt.Errorf("%w: %q (allowed: default, sleep, exit_on_defer, none)", ErrUnknownScheduler, choice)
	}
}

// ErrNoParent is returned by Spawn when the manager hasn't been
// attached to an agent yet (i.e. agent.New(... WithBackgroundManager
// ...) hasn't run).
var ErrNoParent = errors.New("background: parent agent not wired (use agent.WithBackgroundManager)")

// ErrSubagentExists is returned by Spawn when a RUNNING subagent with
// the requested name is already registered. Names must be unique among
// live subagents within a manager; a handle in a terminal state
// (completed / failed / stopped / deferred) is evicted by the next
// Spawn of the same name, so names become reusable once their previous
// run has finished.
var ErrSubagentExists = errors.New("background: subagent with this name already exists")

// ErrDepthExceeded is returned by Spawn when the calling context is
// already at the max subagent depth.
var ErrDepthExceeded = errors.New("background: max subagent depth exceeded")

// ErrSelfSpawn is returned by Spawn when a subagent tries to spawn a
// subagent it is itself an instance of. Recursion at depth 1 sits
// inside any sensible depth cap, so the cap can't see it: what stops it
// is the declared-name lineage the spawn context carries (#732).
var ErrSelfSpawn = errors.New("background: a subagent may not spawn itself")

// ErrTooManyConcurrent is returned by Spawn when the manager already
// has MaxConcurrent running subagents.
var ErrTooManyConcurrent = errors.New("background: max concurrent subagents reached")

// ErrManagerClosed is returned by Spawn after Close has been called.
var ErrManagerClosed = errors.New("background: closed")

// ErrUnknownTool is wrapped and returned by Spawn when a spec.Tools
// or spec.Extras entry isn't present in the catalog.
var ErrUnknownTool = errors.New("background: unknown tool")

// AttachParent records the parent agent on the manager. Called by
// agent.New when WithBackgroundManager is set (via the
// agent.SubagentManager seam). Safe to call once; subsequent calls
// overwrite (last-writer-wins so re-construction in tests works
// cleanly).
func (m *Manager) AttachParent(a *agent.Agent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.parent = a
}

// Parent returns the agent the manager is attached to, or nil if no
// agent.New has wired it yet. Exposed for tests + diagnostics.
func (m *Manager) Parent() *agent.Agent {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.parent
}

// Alerts returns the channel external consumers (the runner's REPL
// alert display goroutine, library consumers building their own UIs)
// drain to surface alerts as they arrive. The pre-turn drain inside
// Agent.Run uses PrependPendingAlerts instead — that path uses a
// non-blocking drain so it doesn't compete with this channel.
//
// Note: a single alert lands on this channel exactly once. Consumers
// must agree on who drains it; today the runner.WriteEvents alert-
// display goroutine drains for REPL display, and Agent.Run drains
// for pre-turn injection. They're separated by which path is active
// (REPL vs headless vs autonomous).
func (m *Manager) Alerts() <-chan Alert { return m.alerts }

// queuedAlert pairs a queued Alert with its monotonic sequence ID so
// reclaimTerminalAlert removes only the exact entry belonging to its
// handle without modifying the exported Alert struct (#1563).
type queuedAlert struct {
	seq   uint64
	alert Alert
}

// pushAlert enqueues a non-blocking with drop-oldest backpressure.
// When the channel is full, the oldest pending alert is dropped (and
// the drop is logged and counted for the next drain) so a stuck
// consumer can't deadlock a runaway spawner. Calls any installed
// OnAlert hook synchronously before the channel send so side-channel
// display consumers see every alert.
//
// After a successful send it wakes the parent (see wakeParent). The
// queue is only ever drained at the top of a parent turn, so without
// that the enqueue is a push into something nothing is scheduled to
// read.
func (m *Manager) pushAlert(a Alert) {
	m.pushAlertForHandle(nil, a)
}

// pushTerminalAlert enqueues a on m.alerts and records its monotonic
// sequence ID on h so reclaimTerminalAlert can remove this exact
// handle's entry without touching earlier or later handles that reused
// the same name or shared a timestamp (#1551, #1563).
func (m *Manager) pushTerminalAlert(h *Handle, a Alert) {
	m.pushAlertForHandle(h, a)
}

func (m *Manager) pushAlertForHandle(h *Handle, a Alert) {
	m.mu.Lock()
	hook := m.onAlert
	m.mu.Unlock()
	if hook != nil {
		hook(a)
	}
	m.mu.Lock()
	dropped := m.enqueueAlertLocked(h, a)
	m.mu.Unlock()
	for _, d := range dropped {
		log.Printf("Manager: alert buffer full, dropped: from=%q kind=%q", d.From, d.Kind)
	}
	m.wakeParent()
}

// enqueueAlertLocked sends a onto m.alerts with drop-oldest eviction
// while holding m.mu so pushAlert cannot race reclaimTerminalAlert's
// drain/restore (#1563). Returns any evicted alerts so the caller can
// log them outside m.mu.
func (m *Manager) enqueueAlertLocked(h *Handle, a Alert) []Alert {
	m.nextAlertSeq++
	seq := m.nextAlertSeq
	if cap(m.alerts) == 0 {
		// Defensive guard against an unbuffered channel: never busy-spin
		// while holding m.mu.
		select {
		case m.alerts <- a:
		default:
			m.droppedAlerts++
			return []Alert{a}
		}
		return nil
	}
	var dropped []Alert
	for {
		select {
		case m.alerts <- a:
			m.alertMeta = append(m.alertMeta, queuedAlert{seq: seq, alert: a})
			m.trimAlertMetaLocked()
			if h != nil {
				h.mu.Lock()
				h.terminalAlertSeq = seq
				h.mu.Unlock()
			}
			return dropped
		default:
			// Drop oldest, retry.
			select {
			case ev := <-m.alerts:
				m.droppedAlerts++
				dropped = append(dropped, ev)
			default:
				// An external Alerts() reader freed a slot between the
				// failed send and our drop attempt — retry the send.
			}
		}
	}
}

// trimAlertMetaLocked keeps m.alertMeta aligned with the remaining tail
// of the FIFO m.alerts channel (bounded by cap(m.alerts)) even when
// external readers drain Alerts() directly without holding m.mu.
func (m *Manager) trimAlertMetaLocked() {
	keep := len(m.alerts)
	if excess := len(m.alertMeta) - keep; excess > 0 {
		copy(m.alertMeta, m.alertMeta[excess:])
		clear(m.alertMeta[keep:])
		m.alertMeta = m.alertMeta[:keep]
	}
}

// reclaimTerminalAlert removes h's already-enqueued terminal alert from
// m.alerts by its monotonic entry ID while preserving intermediate
// "alert" messages, alerts from other subagents, and terminal alerts
// belonging to earlier or later handles that reused the same name or
// carried an identical timestamp (#1551, #1563). A handle that never
// pushed a terminal alert (e.g. shouldAlert was false) reclaims nothing.
func (m *Manager) reclaimTerminalAlert(h *Handle) {
	if m == nil || h == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	h.mu.Lock()
	targetSeq := h.terminalAlertSeq
	h.mu.Unlock()
	if targetSeq == 0 {
		return
	}

	var all []Alert
drain:
	for {
		select {
		case a := <-m.alerts:
			all = append(all, a)
		default:
			break drain
		}
	}
	if len(all) == 0 {
		clear(m.alertMeta)
		m.alertMeta = m.alertMeta[:0]
		return
	}

	aligned := alignQueuedAlerts(all, m.alertMeta)
	kept := make([]queuedAlert, 0, len(aligned))
	for _, entry := range aligned {
		if entry.seq == targetSeq {
			continue
		}
		select {
		case m.alerts <- entry.alert:
			kept = append(kept, entry)
		default:
		}
	}
	m.alertMeta = kept
	m.trimAlertMetaLocked()
}

func alertEqual(a, b Alert) bool {
	return a.From == b.From && a.Kind == b.Kind && a.Text == b.Text && a.Timestamp.Equal(b.Timestamp)
}

func alignQueuedAlerts(all []Alert, meta []queuedAlert) []queuedAlert {
	if len(all) <= len(meta) {
		tail := meta[len(meta)-len(all):]
		match := true
		for i := range all {
			if !alertEqual(all[i], tail[i].alert) {
				match = false
				break
			}
		}
		if match {
			return tail
		}
	}
	out := make([]queuedAlert, len(all))
	j := 0
	for i, a := range all {
		for j < len(meta) && !alertEqual(a, meta[j].alert) {
			j++
		}
		if j < len(meta) {
			out[i] = meta[j]
			j++
		} else {
			out[i] = queuedAlert{alert: a}
		}
	}
	return out
}

// wakeParent fires the parent agent's wake signal so a driver parked
// between turns runs one now, which is what gives PrependPendingAlerts
// something to be called from.
//
// This is the delivery half of the promise spawn_agent {wait: true}
// makes when its wait times out ("still running in background, result
// will be pushed", tools.go). Before #780 nothing kept it: alerts are
// PULLED at the top of a parent turn (agent.Run calls
// PrependPendingAlerts), so a subagent that finished after the parent's
// last turn reported into a queue with no scheduled reader. Waiting is
// also self-selecting for the failure — a wait times out precisely
// because the subagent was slow, which is when the parent has most
// likely already wrapped up.
//
// RequestWake rather than the unexported fire, deliberately: it also
// publishes a `wake` event, and nothing else this package does reaches
// the wire at all, so for a remote operator this frame is the only
// evidence a child report moved the parent (see RequestWake's own
// doc — it is "for the wakes nothing else on the wire accounts for").
//
// Every alert wakes, not just terminal ones. That matches the shape
// wake.go describes and dev/uat/scheduled-monitor demonstrated by hand
// before this existed: a supervisor asleep on a 30-minute timer should
// hear a child's mid-run finding, not sit on it.
//
// The cost is real and worth stating plainly. Wakes coalesce (the
// signal is buffered-1 per subscriber), so a BURST arriving during one
// parent turn lands as a single wake — but a steady trickle across
// idle time costs a parent turn apiece, where before it cost nothing
// until something else started a turn. That is the intended trade (a
// report the parent doesn't read is a report that didn't happen), and
// the parent's own cost ceiling and watchdog are the backstop against
// a child chatty enough to matter. There is no knob: one would be an
// operator-facing choice between "reports arrive" and "reports are
// cheap", and nothing has asked for the second.
//
// A wake fired in the instant a turn drains the queue can also leave
// the driver one empty turn to find nothing pending — the window is
// between this send and the fire below, so it is nanoseconds wide, and
// the alternative ordering (fire, then send) trades it for the failure
// that matters: an alert landing with no wake behind it.
//
// Safe from any goroutine and while a turn is running: RequestWake
// takes no agent lock, the wake fan-out is a non-blocking send per
// subscriber, and emit is non-blocking per attach subscriber.
func (m *Manager) wakeParent() {
	if p := m.Parent(); p != nil {
		p.RequestWake()
	}
}

// drainPendingAlerts drains every currently-queued alert from m.alerts,
// clears the parallel sequence metadata, and returns the count of alerts
// evicted since the last drain under a single m.mu acquisition.
func (m *Manager) drainPendingAlerts() ([]Alert, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var pending []Alert
drain:
	for {
		select {
		case a := <-m.alerts:
			pending = append(pending, a)
		default:
			break drain
		}
	}
	clear(m.alertMeta)
	m.alertMeta = m.alertMeta[:0]
	n := m.droppedAlerts
	m.droppedAlerts = 0
	return pending, n
}

// HasPendingAlerts reports whether PrependPendingAlerts would return
// anything if it ran now. Read-only by contract (agent.SubagentManager):
// it must not consume, because the caller is deciding whether to WAKE a
// turn, and the turn is what does the draining.
//
// Counts an evicted-alert notice as pending for the same reason
// PrependPendingAlerts renders one: "some reports were lost" is a report
// in its own right (#780), and a reset that skipped the wake because the
// channel happened to be empty would strand it.
func (m *Manager) HasPendingAlerts() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.alerts) > 0 || m.droppedAlerts > 0
}

// List returns all currently-tracked handles, sorted by start time.
// Terminal handles remain in the list until Close (so operator
// surfaces can still report final status), capped at the manager's
// maxTerminal limit (DefaultMaxTerminalHandles by default; oldest by
// StartedAt evicted first, #1366). Defensive copy of slice.
func (m *Manager) List() []*Handle {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Handle, 0, len(m.agents))
	for _, h := range m.agents {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].StartedAt.Before(out[j].StartedAt)
	})
	return out
}

// Get returns the handle for the named subagent. ok=false when the
// name isn't registered.
func (m *Manager) Get(name string) (*Handle, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.agents[name]
	return h, ok
}

// Stop cancels the named subagent's context. The goroutine exits at
// the next ctx-aware checkpoint inside RunAutonomous. Returns nil
// even when the subagent is already terminal; surfaces "not found"
// when the name isn't registered.
func (m *Manager) Stop(name string) error {
	_, err := m.StopAndReport(name)
	return err
}

// StopAndReport is Stop, additionally reporting whether THIS call was
// the one that halted a live subagent. False with a nil error means
// the subagent was already terminal — it completed, failed, or was
// stopped by an earlier call — and this call changed nothing but the
// (already cancelled) context.
//
// The distinction can only be drawn under the handle's own lock, which
// is why it lives here rather than in a read-status-then-Stop at the
// caller: a subagent that finishes in the window between those two
// reads would otherwise be reported as stopped by an operator who
// merely arrived late ([#897]). Everything above this line — the
// stop_agent tool, the attach route, /interrupt's stop_subagents —
// wants to tell the truth about what the operator's action did, and
// none of them can reconstruct it after the fact.
//
// [#897]: https://github.com/go-steer/core-agent/issues/897
func (m *Manager) StopAndReport(name string) (bool, error) {
	m.mu.Lock()
	h, ok := m.agents[name]
	m.mu.Unlock()
	if !ok {
		return false, fmt.Errorf("background: no subagent named %q", name)
	}
	h.mu.Lock()
	cancel := h.cancel
	stopped := h.status == StatusRunning
	if stopped {
		h.status = StatusStopped
	}
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return stopped, nil
}

// closeDrainTimeout bounds how long Close waits for cancelled
// subagent goroutines to observe their ctx and exit. Unbounded, a
// single wedged subagent (a tool stuck in uninterruptible I/O) held
// daemon teardown hostage until the supervisor's SIGKILL (#538);
// bounded, teardown latency stays predictable and inside K8s' default
// 30s termination grace period. Per-event persistence means an
// abandoned goroutine loses nothing already committed — it dies with
// the process moments later.
// Var, not const, so tests can shrink it.
var closeDrainTimeout = 5 * time.Second

// Close stops every running subagent and prevents new spawns. Blocks
// until each goroutine has exited or closeDrainTimeout elapses —
// stragglers are abandoned (their contexts stay cancelled) and
// reported in the returned error so the caller can log them.
// Idempotent.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	handles := make([]*Handle, 0, len(m.agents))
	for _, h := range m.agents {
		handles = append(handles, h)
	}
	m.mu.Unlock()

	for _, h := range handles {
		h.mu.Lock()
		cancel := h.cancel
		h.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}
	drained := make(chan struct{})
	go func() {
		for _, h := range handles {
			<-h.done
		}
		close(drained)
	}()
	select {
	case <-drained:
		for _, h := range handles {
			h.cleanupWorktree()
		}
		return nil
	case <-time.After(closeDrainTimeout):
		stuck := 0
		for _, h := range handles {
			select {
			case <-h.done:
				h.cleanupWorktree()
			default:
				stuck++
			}
		}
		if stuck == 0 {
			// The last handle drained in the window between the timer
			// firing and the recount (or the select picked the timer
			// arm with both cases ready). Clean drain, not an error.
			return nil
		}
		return fmt.Errorf("background: %d subagent(s) still running after %s close drain; abandoning wait (their contexts remain cancelled)", stuck, closeDrainTimeout)
	}
}

// runningCount returns the number of handles in StatusRunning.
// Caller holds m.mu.
func (m *Manager) runningCount() int {
	n := 0
	for _, h := range m.agents {
		if h.Status() == StatusRunning {
			n++
		}
	}
	return n
}

// evictTerminalHandlesLocked removes the oldest terminal handles (by
// StartedAt, breaking ties by Name) when more than m.maxTerminal
// terminal handles are retained (#1366). Running handles are never
// evicted. Caller holds m.mu.
func (m *Manager) evictTerminalHandlesLocked() {
	if m.maxTerminal <= 0 || len(m.agents) <= m.maxTerminal {
		return
	}
	var terminal []*Handle
	for _, h := range m.agents {
		if h.Status() != StatusRunning {
			terminal = append(terminal, h)
		}
	}
	if len(terminal) <= m.maxTerminal {
		return
	}
	sort.Slice(terminal, func(i, j int) bool {
		if !terminal[i].StartedAt.Equal(terminal[j].StartedAt) {
			return terminal[i].StartedAt.Before(terminal[j].StartedAt)
		}
		return terminal[i].Name < terminal[j].Name
	})
	excess := len(terminal) - m.maxTerminal
	for i := 0; i < excess; i++ {
		terminal[i].cleanupWorktree()
		delete(m.agents, terminal[i].Name)
	}
}

// autoWiredSubagentTools are tool names the autonomous driver and the
// background manager wire automatically into every spawned subagent
// when applicable — the model sometimes lists them in spec.Tools
// anyway because it doesn't know they're auto-wired. Silently skipping
// them in resolveTools means a well-intentioned-but-confused request
// doesn't fail spawn with ErrUnknownTool.
//
//   - schedule_next_turn: registered by RunAutonomous whenever
//     WithScheduler is set on the child (which it is, by default,
//     when WithDefaultScheduler is configured).
//   - return_result, plus its report_done / report_completed /
//     mark_task_done aliases: registered by RunAutonomous always (the
//     loop's termination signal, #728).
//   - report_alert: registered by the manager in spawn.go so the child
//     can push back to the parent mid-run.
var autoWiredSubagentTools = func() map[string]struct{} {
	m := map[string]struct{}{
		"schedule_next_turn":             {},
		autonomous.DefaultReturnToolName: {},
		"report_alert":                   {},
	}
	for _, alias := range subagentReturnToolAliases {
		m[alias] = struct{}{}
	}
	return m
}()

// resolveTools maps spec.Tools + spec.Extras to actual tool.Tool
// instances by Name() lookup in the catalog. Unknown names return
// ErrUnknownTool. The two slices are concatenated; duplicates are
// preserved by lookup result (i.e. same instance returned twice).
// Names in autoWiredSubagentTools are silently dropped from the
// returned slice — the manager / autonomous driver register their
// real implementations elsewhere.
func (m *Manager) resolveTools(names []string) ([]tool.Tool, error) {
	out := make([]tool.Tool, 0, len(names))
	for _, n := range names {
		if _, autoWired := autoWiredSubagentTools[n]; autoWired {
			continue
		}
		t, ok := m.catalog[n]
		if !ok {
			return nil, fmt.Errorf("%w: %q; %s", ErrUnknownTool, n, m.grantableHint())
		}
		out = append(out, t)
	}
	return out, nil
}

// grantableHint completes an ErrUnknownTool with what IS grantable. A
// bare "unknown tool" leaves the model nothing to do but guess the next
// name, and a parent with no tools of its own will guess its way through
// kubectl, bash, shell, exec, ... one spawn at a time, each one rejected
// the same way.
func (m *Manager) grantableHint() string {
	names := m.GrantableToolNames()
	if len(names) == 0 {
		// Phrased as a fact about the catalog, not an instruction to the
		// caller: this error is also how a configured subagent whose own
		// grant names a missing tool fails, and that caller passed no
		// tools at all.
		return "this build has no tools that can be granted to a subagent, so an inline subagent must leave tools and extras empty"
	}
	return "the names a subagent can be granted here are: " + joinNames(names)
}

// maxListedNames caps a name list carried in a spawn error. The error
// reaches the model twice per rejection (status and error), and a
// library consumer can put hundreds of MCP tools in the catalog; the
// full list is in the spawn_agent schema anyway.
const maxListedNames = 50

func joinNames(names []string) string {
	if len(names) <= maxListedNames {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:maxListedNames], ", ") +
		fmt.Sprintf(", and %d more (the spawn_agent parameters list them all)", len(names)-maxListedNames)
}

// GrantableToolNames returns the sorted names an ad-hoc subagent's
// `tools` list may draw from — exactly the set resolveTools accepts,
// minus the auto-wired names it silently drops.
//
// It exists so spawn_agent's own parameter description can name the
// real catalog instead of a hard-coded example. The shipped example
// listed `bash`, which on a distroless build is a name the model can
// pass and resolveTools will then reject with ErrUnknownTool — a
// wasted spawn to learn something the description could have said.
func (m *Manager) GrantableToolNames() []string {
	if m == nil {
		return nil
	}
	out := make([]string, 0, len(m.catalog))
	for n := range m.catalog {
		if _, autoWired := autoWiredSubagentTools[n]; autoWired {
			continue
		}
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Compile-time check that *Manager satisfies the core seam.
var _ agent.SubagentManager = (*Manager)(nil)

// ListSubagents implements agent.SubagentManager. Returns attach-facing
// metadata for the manager's live subagents; backs Agent.AttachAgents.
func (m *Manager) ListSubagents() []wire.AgentInfo {
	if m == nil {
		return nil
	}
	parentSessionID := ""
	if p := m.Parent(); p != nil {
		parentSessionID = p.SessionID()
	}
	handles := m.List()
	out := make([]wire.AgentInfo, 0, len(handles))
	for _, h := range handles {
		ai := wire.AgentInfo{
			ID:              h.Name, // Handle keys by name
			Name:            h.Name,
			Status:          h.Status().String(),
			StartedAt:       h.StartedAt,
			ParentSessionID: parentSessionID,
		}
		ai.LastReport = h.LastReport()
		if wake, ok := h.PendingWake(); ok {
			ai.NextWakeAt = wake.WakeAt
			ai.WakeDetail = wake.Detail
		}
		out = append(out, ai)
	}
	return out
}

// StopSubagent implements agent.SubagentManager. Thin wrapper over
// StopAndReport that reports the three answers an operator route has
// to tell apart: the name isn't registered (Found=false — a 404, they
// aimed at something that doesn't exist), this call halted a live
// subagent (Stopped=true), or the subagent had already finished on its
// own (Found=true, Stopped=false, Status naming what it finished as).
//
// The last of those used to be indistinguishable from the middle one,
// so an operator who stopped a subagent thirty seconds after it
// completed was told they had stopped it (#897). Handles stay
// registered after they terminate — that is what makes the completed
// case reachable at all, and also what makes it answerable.
//
// A real failure is an error; there are none today, since not-found is
// the only thing StopAndReport can fail with and it is a Found=false
// answer rather than a fault.
func (m *Manager) StopSubagent(name string) (wire.StopAgentOutcome, error) {
	if m == nil {
		return wire.StopAgentOutcome{}, nil
	}
	// Small window between the stop and the status read: if the handle
	// is unregistered in between, StopAndReport's not-found error is
	// the same "nothing to stop" answer, so report it as such rather
	// than a 500.
	stopped, err := m.StopAndReport(name)
	if err != nil {
		return wire.StopAgentOutcome{}, nil //nolint:nilerr // not-found is the only failure StopAndReport returns
	}
	out := wire.StopAgentOutcome{Found: true, Stopped: stopped}
	if h, ok := m.Get(name); ok {
		out.Status = h.Status().String()
	}
	return out, nil
}

// SpawnSubagent implements agent.SubagentManager. Translates an attach
// spec into a background Spec and delegates to Spawn; backs
// attachadapter.AttachSpawnSubagent.
//
// A max_cost_usd here is the attach caller's own, so the pricing check
// is told the budget is explicit (SpawnPricing.MaxCostExplicit).
func (m *Manager) SpawnSubagent(ctx context.Context, spec wire.SubagentSpec) (wire.SubagentSpawnResponse, error) {
	handle, err := m.spawn(ctx, "" /* parentBranch */, spec.Budgets.MaxCostUSD > 0, Spec{
		Name:         spec.Name,
		SystemPrompt: spec.SystemPrompt,
		Goal:         spec.Goal,
		Tools:        spec.Tools,
		Extras:       spec.Extras,
		Budgets: Budgets{
			MaxTurns:     spec.Budgets.MaxTurns,
			MaxCost:      spec.Budgets.MaxCostUSD,
			MaxWallclock: time.Duration(spec.Budgets.MaxWallClockS) * time.Second,
		},
		Scheduler: spec.Scheduler,
	})
	if err != nil {
		return wire.SubagentSpawnResponse{}, err
	}
	return wire.SubagentSpawnResponse{Name: handle.Name, StartedAt: handle.StartedAt}, nil
}

// ManagerOf recovers the concrete *Manager from an agent's
// SubagentManager seam, or nil when the agent has no manager wired (or a
// different implementation). Rich callers (the runner's REPL, the
// embedded TUI) use this to reach Manager methods beyond the
// agent.SubagentManager interface (List, Get, Stop, Alerts, OnAlert).
func ManagerOf(a *agent.Agent) *Manager {
	if a == nil {
		return nil
	}
	m, _ := a.BackgroundManager().(*Manager)
	return m
}
