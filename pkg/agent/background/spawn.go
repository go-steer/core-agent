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

package background

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"strings"
	"time"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/agent/autonomous"
	"github.com/go-steer/core-agent/v3/pkg/agent/internal/subsession"
	"github.com/go-steer/core-agent/v3/pkg/approval"
	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/memory"
	"github.com/go-steer/core-agent/v3/pkg/models"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	coretools "github.com/go-steer/core-agent/v3/pkg/tools"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// subagentDoneToolDescription replaces the autonomous driver's default
// done-tool prose for spawned subagents (#641, restated for the
// result-style return tool in #728).
//
// The default used to ask for "a one-sentence detail explaining what
// you accomplished". #909 brought it into line with this one — both now
// ask for findings and both forbid the status line — so what this
// override still carries is the part specific to delegation, below. A
// subagent's caller is another MODEL: its completion report is handed
// back as the spawn_agent tool result,
// and a one-sentence status line leaves the parent with no findings, so
// it redoes the work it delegated. Stating that the report is the
// deliverable makes the useful content arrive by construction rather
// than depending on how the subagent's persona happens to write.
const subagentDoneToolDescription = "Return your result to the agent that delegated this task, and finish. " +
	"Put YOUR ACTUAL FINDINGS in the result argument — it is handed back to the delegating agent and " +
	"is the only thing it is guaranteed to receive. Write the answer, the root-cause analysis, the " +
	"proposed change, or the specific reason you stopped, with the evidence that supports it. Do not " +
	"write a status line like \"investigated the issue and found the cause\": the delegating agent " +
	"cannot see your work, so a summary of what you did forces it to redo it."

// subagentReturnToolAliases are the additional names wired to the same
// return signal as return_result (#728).
//
// Each one is a name a subagent's model has actually reached for:
//
//   - report_done — the autonomous driver's historical done tool, and
//     the name every existing subagent prompt in the wild names.
//   - report_completed — used to be a SEPARATE tool that pushed a
//     "completed" alert to the parent WITHOUT ending the loop, whose
//     own description told the model to "call report_done separately
//     to actually terminate". Calling it now returns, which is what a
//     model calling it always meant. The parent still gets a
//     "completed" alert: the terminal alert fired by the goroutine
//     wrapper in launch covers it.
//   - mark_task_done — the PARENT's checkpoint tool, deliberately not
//     registered on subagents (subtask.go). In the 2026-08-13 GKE UAT
//     the cluster subagent reached for it anyway, got tool-not-found,
//     and never recovered onto a real done tool: it had the answer and
//     no way to hand it back.
var subagentReturnToolAliases = []string{"report_done", "report_completed", "mark_task_done"}

// subagentReturnContract is the #727 instruction block, rendered for
// every spawned subagent — bounded and standing alike, since #745 gave
// both a return tool. A declarative subagent invoked synchronously as a
// parent tool has none and renders the last-message form instead
// (cmd/core-agent/subagents.go). Both paths render from
// agent.SubagentReturnContract so the same declared subagent can't be
// told two different things depending on how it was reached.
var subagentReturnContract = agent.SubagentReturnContract(autonomous.DefaultReturnToolName)

// resolvedSpawn is a fully-resolved launch recipe — everything the
// per-spawn goroutine needs after kind-specific resolution has run.
// Two callers build it: Spawn, from a catalog Spec (tools resolved by
// name against m.catalog, model built from m.provider); and
// SpawnTemplate, from a predefined SubagentTemplate (tools + toolsets
// pre-resolved by the declarative-subagent builder, model built from
// the template's own factory). Both then funnel through launch, which
// owns the shared reservation + goroutine machinery (#626).
type resolvedSpawn struct {
	// name is the per-instance name (Spec.Name, or a template's
	// auto-derived "<spec>-<n>"). goal is the task.
	name string
	goal string
	// specName is the DECLARED name behind the instance: the template
	// or predefined-spec this spawn references ("cluster" for instance
	// "cluster-2"), or the instance name itself for an ad-hoc spec,
	// which has no declaration to point back to. It is what the
	// self-spawn guard matches on — instance names are unique by
	// construction, so matching those would catch nothing (#732).
	specName string
	// instrOpts install the persona: WithExtraInstruction /
	// WithInstruction for a catalog Spec, WithUserInstruction for a
	// template (layer 4, matching the sync declarative path). Empty when
	// the subagent carries no persona layer.
	instrOpts    []agent.Option
	subagentMode agent.SubagentMode
	// tools are the built-in tools (already resolved to instances);
	// toolsets are MCP + skills groups (nil for the catalog path, which
	// has no toolset dimension). Both are shared, stateless handles safe
	// to reuse across concurrent instances.
	tools    []tool.Tool
	toolsets []tool.Toolset
	// toolsetTools is the name+source snapshot of what toolsets expose,
	// taken by the builder at registration (SubagentTemplate.
	// ToolsetTools). The parallel-write guard classifies the toolset
	// dimension from this rather than enumerating a live MCP server at
	// spawn time; empty means "unknown surface", which classifies as
	// writing. Nil on the catalog path, which has no toolsets.
	toolsetTools []wire.ToolInfo
	// buildModel builds a fresh LLM for this spawn. Called after the
	// reservation so a Stop arriving during its (network) I/O still
	// cancels cleanly (#366). priceModelID labels the model for /usage,
	// and priceBackend names the backend that bills it ("" = the
	// process backend).
	buildModel   func(context.Context) (adkmodel.LLM, error)
	priceModelID string
	priceBackend string
	// maxCostExplicit reports that an operator wrote budgets.MaxCost
	// (SpawnPricing.MaxCostExplicit).
	maxCostExplicit bool
	// maxDepth caps the subagent's OWN nesting (0 = substrate default).
	maxDepth int
	// budgets + scheduler bound and pace the run.
	budgets   Budgets
	scheduler coretools.Scheduler
	// mode is the termination contract, already resolved past
	// ModeAuto by the time launch reads it.
	mode           Mode
	memoryRouter   *memory.Router
	memorySettings agent.MemorySettings
	memoryCfg      *config.SubagentMemoryConfig
	capability     string
	adHoc          bool
	worktreeDir    string
	ownTracker     *usage.Tracker
}

// Spawn launches a new background subagent under spec. parentBranch
// is the branch the calling tool's context carries (typically empty
// for the top-level parent, "bg.<name>" when nested); the subagent's
// own branch becomes "<parentBranch>.bg.<spec.Name>" via composeBranch
// so the eventlog audit trail remains hierarchical.
//
// Returns the handle immediately; the subagent's goroutine runs
// autonomous.Run against spec.Goal until budgets fire, the model
// signals done via report_completed, the parent calls Stop, or the
// goroutine's context is cancelled.
//
// Returned errors are pre-flight: invalid spec, depth or concurrency
// cap exceeded, unknown tool name, or manager not yet attached to a
// parent. Once the goroutine is running, terminal errors land on the
// handle (h.Err()) and a corresponding Alert is pushed.
func (m *Manager) Spawn(ctx context.Context, parentBranch string, spec Spec) (*Handle, error) {
	return m.spawn(ctx, parentBranch, false, spec)
}

// spawn is Spawn; maxCostExplicit reports that an operator, not a
// default or the parent's model, wrote spec.Budgets.MaxCost.
func (m *Manager) spawn(ctx context.Context, parentBranch string, maxCostExplicit bool, spec Spec) (*Handle, error) {
	if spec.InheritInput {
		spec.Goal = agent.SpliceParentInput(spec.Goal, agent.ParentInputFromContext(ctx))
	}
	if err := validateSpec(spec); err != nil {
		return nil, err
	}
	// Resolve the catalog Spec's per-kind pieces: built-in tools by name,
	// scheduler choice, and the model id (the spec's own when set — a
	// predefined spec's configured model or a "small" downshift resolved
	// at reference time, #626 — else the manager's, typically the
	// parent's). These are fast + read-only, so they run before the
	// reservation; the slow model build happens inside launch, after.
	tools, err := m.resolveTools(append([]string{}, append(spec.Tools, spec.Extras...)...))
	if err != nil {
		return nil, err
	}
	sched, err := m.resolveScheduler(spec.Scheduler)
	if err != nil {
		return nil, err
	}
	resolvedModelID := m.modelID
	if id := strings.TrimSpace(spec.ModelID); id != "" {
		resolvedModelID = id
	}
	var instrOpts []agent.Option
	if strings.TrimSpace(spec.SystemPrompt) != "" {
		if spec.ReplaceSystemPrompt {
			// Pre-#459 escape hatch: bare prompt, no harness layers.
			instrOpts = []agent.Option{agent.WithInstruction(spec.SystemPrompt)}
		} else {
			instrOpts = []agent.Option{agent.WithExtraInstruction(spec.SystemPrompt)}
		}
	}
	// Ref is set by resolvePredefinedSpec and survives the caller's
	// rewrite of Name to a per-instance name; an ad-hoc spec has none,
	// and its own name is the closest thing to a declaration it has.
	specName := strings.TrimSpace(spec.Ref)
	if specName == "" {
		specName = spec.Name
	}
	return m.launch(ctx, parentBranch, resolvedSpawn{
		name:            spec.Name,
		specName:        specName,
		goal:            spec.Goal,
		instrOpts:       instrOpts,
		tools:           tools,
		buildModel:      func(c context.Context) (adkmodel.LLM, error) { return m.provider.Model(c, resolvedModelID) },
		priceModelID:    resolvedModelID,
		priceBackend:    models.BackendOf(m.provider),
		maxCostExplicit: (maxCostExplicit || spec.curatedMaxCost) && spec.Budgets.MaxCost > 0,
		budgets:         mergeBudgets(m.defaultBudgets, spec.Budgets),
		scheduler:       sched,
		mode:            spec.Mode,
		memoryCfg:       spec.Memory,
		capability:      spec.Capability,
		adHoc:           strings.TrimSpace(spec.Ref) == "",
	})
}

// launch reserves the subagent slot, builds a fresh LLM, and starts the
// goroutine that runs autonomous.Run against rs.goal. It is the single
// path both Spawn (catalog Spec) and SpawnTemplate (predefined template)
// funnel through, so all the concurrency-safety fixes live in one place:
// the depth + concurrency caps and same-name eviction under the lock, the
// cancel registered before the handle becomes visible (#366), the
// identity-checked rollback on a pre-launch model error (#488/#502), and
// the shouldAlert suppression of a stale incarnation's terminal alert.
func (m *Manager) launch(ctx context.Context, parentBranch string, rs resolvedSpawn) (*Handle, error) {
	// The model must be one the host's cost ceilings, and the spawn's own
	// budget, can price (WithSpawnPricingCheck). Asked before the lock:
	// it is the host's code, and it may print.
	if m.spawnPricing != nil {
		if err := m.spawnPricing(SpawnPricing{
			ModelID:         rs.priceModelID,
			Backend:         rs.priceBackend,
			MaxCost:         rs.budgets.MaxCost,
			MaxCostExplicit: rs.maxCostExplicit,
		}); err != nil {
			return nil, err
		}
	}
	// Validation + caps + parent presence are all checked under the
	// manager lock so a burst of concurrent launches can't all pass the
	// cap check before any registers a handle.
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrManagerClosed
	}
	parent := m.parent
	if parent == nil {
		m.mu.Unlock()
		return nil, ErrNoParent
	}
	if err := validateSpawnName(rs.name); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	if strings.TrimSpace(rs.goal) == "" {
		m.mu.Unlock()
		return nil, errors.New("background: goal is required")
	}
	if depth := subsession.CurrentDepth(ctx); depth >= m.maxDepth {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w (depth=%d, max=%d)", ErrDepthExceeded, depth, m.maxDepth)
	}
	// No depth cap can catch recursion that stays shallow: the observed
	// failure was a subagent spawning ITSELF at depth 1, under a cap of
	// 2, with a byte-identical goal — two agents investigating the same
	// incident and both billing the parent (#732). The lineage check is
	// structural and matches on the declared name, so "cluster-1"
	// spawning "cluster-2" is caught even though the instance names
	// differ.
	if subsession.InLineage(ctx, rs.specName) {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %q is already running as an ancestor of this spawn — do the work in this run, or delegate to a different subagent", ErrSelfSpawn, rs.specName)
	}
	if existing, exists := m.agents[rs.name]; exists {
		if existing.Status() == StatusRunning {
			m.mu.Unlock()
			return nil, fmt.Errorf("%w: %q", ErrSubagentExists, rs.name)
		}
		// The previous holder of this name reached a terminal state
		// (completed / failed / stopped / deferred) — evict its handle
		// so the name is reusable. Without the eviction a name was
		// burned forever once its subagent finished, which broke
		// re-spawn-with-same-name workflows.
		existing.cleanupWorktree()
		delete(m.agents, rs.name)
	}
	if m.maxConcurrent > 0 && m.runningCount() >= m.maxConcurrent {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w (running=%d, max=%d)", ErrTooManyConcurrent, m.runningCount(), m.maxConcurrent)
	}
	// Two background subagents that can both write share one working
	// directory unless safety.parallel_subagent_writes is "worktree",
	// and unlike two tool calls inside one agent they are not covered
	// by #460's mutation serializer — each launch builds its own (#653).
	// Checked here, under the same lock as the caps, so a burst of
	// concurrent launches cannot all observe "no writer running".
	useWorktree, writesSharedFS, holdsParentLock := m.classifySpawnWriteExposure(rs)
	warnHolder := ""
	if writesSharedFS && m.parallelWrites != policyAllow {
		if holder := m.runningWriterLocked(); holder != "" {
			if m.parallelWrites == policyRefuse {
				m.mu.Unlock()
				return nil, concurrentWriterRefusal(rs.name, holder)
			}
			// policyWarn: proceed, but say so once the lock is dropped.
			warnHolder = holder
		}
	}
	// Reserve the slot before we drop the lock so a concurrent launch
	// of the same name (or contending for the last concurrency slot)
	// sees us already registered.
	branch := subsession.ComposeBranch(parentBranch, "bg."+rs.name)
	// Create the goroutine's cancellable context and register its
	// cancel on the handle BEFORE the handle becomes visible in
	// m.agents. Otherwise a Stop() arriving during the slow model build
	// below (which does network I/O) would find handle.cancel == nil,
	// mark the subagent Stopped, and return — while the goroutine still
	// launched and ran the full autonomous loop, burning budget under a
	// "stopped" status (#366). With cancel registered up front, such a
	// Stop() cancels goCtx, so when the goroutine launches autonomous.Run
	// exits immediately and the status stays Stopped.
	goCtx, cancel := context.WithCancel(contextWithoutCancel(ctx))
	goCtx = subsession.WithDepth(goCtx, subsession.CurrentDepth(ctx)+1)
	// Record the declaration, not the instance: what a nested spawn is
	// checked against is "which subagents am I inside of" (#732).
	goCtx = subsession.WithLineage(goCtx, rs.specName)
	goCtx = permissions.WithSubagentSource(goCtx, rs.name)
	goCtx = agent.WithRunningAgent(goCtx, parent)
	handle := &Handle{
		Name:            rs.name,
		Branch:          branch,
		StartedAt:       time.Now(),
		status:          StatusRunning,
		done:            make(chan struct{}),
		cancel:          cancel,
		writesFS:        writesSharedFS,
		holdsParentLock: holdsParentLock,
	}
	m.agents[rs.name] = handle
	m.mu.Unlock()

	if warnHolder != "" {
		log.Printf("Manager: safety.parallel_subagent_writes=warn: starting write-capable subagent %q while %q is already running; both write to the same working directory",
			rs.name, warnHolder)
	}

	if useWorktree {
		wtDir, wtCleanup, err := provisionSubagentWorktree(ctx, m.worktreeBaseDir, rs.name)
		if err != nil {
			m.abortSpawn(rs.name, handle, cancel)
			return nil, err
		}
		handle.setWorktree(wtDir, wtCleanup)
		rs.worktreeDir = wtDir
		goCtx = permissions.WithIsolatedWorktree(goCtx, wtDir)
	}

	// Build a fresh LLM per subagent — see docs/background-subagents-design.md
	// "LLM instance per subagent" for the rationale. For a catalog Spec this
	// goes to the provider's Model factory (which caches auth handles + HTTP
	// transport, so it's cheap); for a template it calls the declarative
	// builder's factory (same provider.Model underneath). Done after the
	// reservation so a Stop during its I/O cancels cleanly (#366).
	subModel, err := rs.buildModel(coretools.WithoutMutationLock(ctx))
	if err != nil {
		// Undo the reservation since the goroutine never launches, and
		// release the goroutine context we registered up front (#366).
		m.abortSpawn(rs.name, handle, cancel)
		return nil, fmt.Errorf("background: build subagent model: %w", err)
	}

	// Branch-wrap the parent's session.Service so every event the
	// subagent emits picks up the correct Branch label (and model +
	// backend attribution for session-tree spend rebuilds, #1359).
	// The session row itself is derived from the parent's so two
	// concurrent runners don't collide on ADK's optimistic-concurrency
	// check.
	subModelName := rs.priceModelID
	if subModelName == "" && subModel != nil {
		subModelName = subModel.Name()
	}
	parentSvc := parent.SessionService()
	wrappedSvc := &subsession.BranchInjectingService{
		Inner:   parentSvc,
		Branch:  branch,
		Model:   subModelName,
		Backend: rs.priceBackend,
	}
	// No invocation-unique component: a background agent is addressed
	// (and resumed/reported on) by its stable name, so its derived row
	// is intentionally deterministic (unlike the parallel-tool-call
	// subagent path in subagent.go, #364).
	subSessionID := subsession.DeriveSessionID(parent.SessionID(), "bg."+rs.name, "")
	if err := persistChildIsolatedWorktree(ctx, wrappedSvc, parent.AppName(), parent.UserID(), subSessionID, rs.worktreeDir); err != nil {
		m.abortSpawn(rs.name, handle, cancel)
		return nil, fmt.Errorf("background: persist worktree metadata for %q: %w", rs.name, err)
	}

	name := rs.name
	goal := rs.goal
	sched := rs.scheduler
	budgets := rs.budgets
	priceModelID, priceBackend := rs.priceModelID, rs.priceBackend
	// Resolved here rather than in the two callers so ModeAuto's rule
	// has exactly one implementation (#730).
	bounded := resolveMode(rs.mode, rs.scheduler) != ModeStanding
	// Each background subagent tracks its own context-window fill on its
	// own usage.Tracker (for compaction and the in-turn context bound,
	// #1298) while still billing spend onto the parent tracker as side
	// usage via autonomous.WithSideTracker (#1203).
	ownTracker := usage.NewTracker()
	rs.ownTracker = ownTracker
	build := m.newSpawnAgentBuilder(parent, subModel, wrappedSvc, subSessionID, rs, handle)

	go func() {
		defer handle.finishDone()
		defer cancel()

		// A subagent's completion report is a deliverable handed to
		// another agent, not a status line for a human scanning a log.
		// The driver's default prose used to ask for "a one-sentence
		// detail", which is what produced the content-free "successfully
		// diagnosed the issue" reports the parent then had to re-derive
		// (#641; the default was fixed in #909, the override predates it).
		//
		// A bounded delegation adds the other termination rule on top
		// (#730): it also ends when the model stops calling tools, so
		// forgetting the return tool cannot hang the run.
		//
		// It gets the return tool all the same (#745). #730 dropped it
		// from bounded runs on the argument that one exit is simpler
		// than two, which took the aliases with it — and bounded is the
		// default for declarative-subagent spawns, so the #728 alias net
		// covered only the path models rarely take. In the 2026-08-14
		// GKE UAT a bounded `cluster` called mark_task_done with a
		// finished RCA and was told it had hallucinated the tool. The
		// two rules are ordered, not competing: a call returns a curated
		// result, silence still ends the run.
		opts := []autonomous.Option{
			autonomous.WithoutCheckpoints(),
			autonomous.WithReturnTool(autonomous.ReturnToolConfig{
				Aliases:     subagentReturnToolAliases,
				Description: subagentDoneToolDescription,
			}),
		}
		if bounded {
			opts = append(opts, autonomous.WithStopOnNaturalEnd())
		}
		if budgets.MaxTurns > 0 {
			opts = append(opts, autonomous.WithMaxTurns(budgets.MaxTurns))
		}
		if budgets.MaxCost > 0 {
			opts = append(opts, autonomous.WithMaxCost(budgets.MaxCost))
		}
		if budgets.MaxWallclock > 0 {
			opts = append(opts, autonomous.WithMaxWallclock(budgets.MaxWallclock))
		}
		if budgets.PerTurnTimeout > 0 {
			opts = append(opts, autonomous.WithPerTurnTimeout(budgets.PerTurnTimeout))
		}
		if m.gate != nil {
			opts = append(opts, autonomous.WithPermissionsGate(m.gate))
			if parentHasWriteGate(parent) {
				opts = append(opts, autonomous.WithDurableWriteGate())
			}
		}
		if sched != nil {
			opts = append(opts, autonomous.WithScheduler(sched), autonomous.WithScheduleHook(handle.setWake))
		}
		// Feeds Handle.LastReport while the run is live, so the roster
		// row an operator sees has progress text before the subagent
		// finishes (#1283), and re-anchors the parent's no-progress spend
		// window whenever the background subagent completes a real
		// progress tool call (#713).
		opts = append(opts, autonomous.WithProgress(func(_ int, ev *session.Event) {
			handle.noteModelEvent(ev)
			parent.ObserveDelegatedEvent(ev)
		}))
		// Roll background subagent turns into the parent agent's usage
		// tracker as side usage (WithSideTracker -> AppendSideUsage,
		// #1203) so /usage, /stats, cost ceilings, and live totals-only
		// usage-update frames reflect the actual session cost without
		// overwriting the parent's Tracker.Last(), context window,
		// compaction tier, or pending #975 estimate. Pricing is looked
		// up per the subagent's own model ID (may differ from parent
		// when the manager was constructed with a cheaper flash-tier
		// model) and on its own backend (a declared template may run on
		// another provider), so the per-model attribution in /usage
		// stays accurate.
		//
		// Pricing goes on whether or not the parent has a tracker
		// (#729). The driver computes the run's cost from it, and
		// budgets.MaxCost is checked against that number — so a
		// tracker-less parent used to hand its subagents a MaxCost the
		// driver could never evaluate, because every turn priced out
		// at exactly $0. A budget that silently doesn't apply is worse
		// than no budget: the caller believes the delegation is bounded.
		price := usage.PriceOn(priceBackend, priceModelID)
		opts = append(opts, autonomous.WithTracker(ownTracker, price))
		if parent.Tracker() != nil {
			opts = append(opts, autonomous.WithSideTracker(parent.Tracker(), price))
		}

		var (
			result autonomous.RunResult
			runErr error
		)
		func() {
			defer func() {
				if r := recover(); r != nil {
					runErr = fmt.Errorf("panic in background subagent %q: %v\n%s", name, r, debug.Stack())
				}
			}()
			result, runErr = autonomous.Run(goCtx, build, goal, opts...)
		}()

		handle.mu.Lock()
		handle.result = &result
		handle.err = runErr
		// Status precedence: an explicit Stop already set Stopped;
		// otherwise classify by outcome.
		if handle.status == StatusRunning {
			switch {
			case runErr != nil:
				handle.status = StatusFailed
			case result.Reason == autonomous.StopReasonCompleted:
				handle.status = StatusCompleted
			case result.Reason == autonomous.StopReasonDeferred,
				result.Reason == autonomous.StopReasonWallclockExceeded,
				result.Reason == autonomous.StopReasonMaxTurns,
				result.Reason == autonomous.StopReasonMaxTokens,
				result.Reason == autonomous.StopReasonMaxCost:
				handle.status = StatusDeferred
			default:
				handle.status = StatusFailed
			}
		}
		finalStatus := handle.status
		handle.mu.Unlock()

		kind, text, class := terminalAlertOutcome(finalStatus, result, runErr)
		if !m.shouldAlert(name, handle) {
			return
		}
		// A spawn_agent {wait: true} caller consumes this completion
		// inline as its tool result, so pushing the terminal alert too
		// would deliver the same outcome twice — once in the tool result
		// and again as a "[Background reports]" line on the parent's next
		// turn (#646). Skip it; the claim is marked consumed so a waiter
		// that times out in this exact window still delivers the result.
		if handle.takeSyncClaim() {
			return
		}
		m.pushTerminalAlert(handle, Alert{
			From:      name,
			Text:      text,
			Kind:      kind,
			Timestamp: time.Now(),
			stopClass: class,
		})
	}()

	return handle, nil
}

// terminalAlertText renders a finished subagent's outcome as the
// (kind, text) pair its terminal [Background reports] alert carries.
//
// This is the async twin of completionResult (pkg/agent/background/
// tools.go) and must stay in step with it: a spawn_agent {wait: true}
// whose wait times out is delivered HERE instead, so anything only the
// sync path renders is unreachable exactly when the subagent took long
// enough to be worth waiting for. That was #691 — the alert read
// DoneDetail alone, so a 6-minute subagent's findings reached the
// parent as the one-line status "successfully diagnosed the issue and
// provided the patch" (no patch included), and the parent re-derived
// the whole diagnosis over 91 turns and $1.31.
//
// The two renderings differ only in shape, not content: the tool result
// has two JSON fields, an alert has one text blob, so the same
// supplementary text is appended under the sync path's field name
// rather than beside it.
func terminalAlertText(status Status, result autonomous.RunResult, runErr error) (kind, text string) {
	kind, text, _ = terminalAlertOutcome(status, result, runErr)
	return kind, text
}

func terminalAlertOutcome(status Status, result autonomous.RunResult, runErr error) (kind, text string, class StopClass) {
	kind, text = "completed", result.DoneDetail
	banked := bankedResult(&result)
	switch status {
	case StatusStopped:
		// An explicit parent Stop: the parent asked for this and the
		// run was cancelled mid-thought, so partial text is noise.
		return "stopped", "stopped by parent", StopStopped
	case StatusDeferred:
		kind = "deferred"
		text = "stopped: " + string(result.Reason)
	case StatusFailed:
		kind = "failed"
		switch {
		case banked != "":
			// The subagent returned this and the run died afterwards
			// (#1002). The deliverable leads, because it is the thing
			// the parent asked for and the error is what happened to
			// the run after it was handed over; the error follows under
			// the same field name the sync tool result gives it, so the
			// two surfaces stay one thing a model has to understand.
			text = banked
			if runErr != nil {
				text += "\n\nrun_error: " + runErr.Error()
			}
		case runErr != nil:
			text = runErr.Error()
		default:
			text = "stopped: " + string(result.Reason)
		}
	}
	// Whatever the outcome line says, the work itself still has to
	// reach the parent. A budget-capped or failed subagent never calls
	// return_result, so its last assistant text is the ONLY record of
	// what it found — which is why subagentReturnContract tells it so
	// in the instruction rather than only in that tool's description.
	if status != StatusCompleted && result.DoneDetail != "" && !strings.Contains(text, result.DoneDetail) {
		text += "\n\n" + result.DoneDetail
	}
	if result.FinalText != "" && result.FinalText != text && !strings.Contains(text, result.FinalText) {
		if text == "" {
			text = result.FinalText
		} else {
			// Same field name the sync tool result uses, so the two
			// surfaces are one thing a model has to understand.
			text += "\n\nfinal_text: " + result.FinalText
		}
	}
	if text == "" {
		text = "(no detail provided)"
	}
	// Machine-readable outcome, last so it can't be mistaken for part
	// of the deliverable. The async twin of spawnAgentResult.StopReason
	// (#730): a parent reading an alert has to make the same
	// finished-vs-partial call as one reading a sync tool result.
	//
	// Rendered only when the stop was NOT a natural end (StatusStopped
	// already returned early above). Every alert lands in the parent's
	// next prompt as one bullet, so a trailer on benign cases is pure
	// noise — and it loses nothing: `kind` already separates completed
	// from failed/deferred/stopped, so the only ambiguity left is *inside*
	// completed, and those are exactly the classes that still get
	// annotated. No trailer under kind=completed therefore means
	// "natural", unambiguously.
	//
	// no_return is inside completed and DOES get one (#710): the alert
	// otherwise reads as a finished report, which is precisely the
	// thing a subagent that stopped to ask a question should not be
	// able to look like.
	//
	// The sync path (spawnAgentResult.StopReason) always populates it:
	// a JSON field costs nothing and machine readers shouldn't infer.
	class = stopClass(status, result.Reason, runErr, result.Returned, banked)
	if class != StopNatural {
		text += "\n\nstop_reason: " + string(class)
		// Pair non-benign stop reasons with concise parent-facing guidance
		// (#1036, #1053). An alert carries no separate `guidance` field, so
		// without prose next to the trailer the async path would hand the
		// parent a bare enum — the shape #710 established does not steer a
		// language model. StopError and StopNoReturn keep AbsorbDisclosure
		// verbatim; StopMaxSteps, StopBudget, StopDeferred, and
		// StopReturnedThenFailed carry short action guidance; benign classes
		// get none. formatAlertsForPrompt deduplicates repeated guidance
		// lines when several alerts drain into one block.
		if g := asyncStopGuidance(class); g != "" {
			text += "\n" + g
		}
	}
	return kind, text, class
}

// StopClass is the machine-readable answer to the one question a
// delegating agent has to answer about a returned result: is this
// finished, or is it a partial (#730)?
//
// Removing the "continue" re-drive from a bounded delegation means a
// subagent that runs out of room hands back what it has. That is the
// right contract — the parent holds the goal and can re-ask with
// specifics, which a blind "continue" injected inside the subagent
// cannot — but only if the parent can tell the two apart. Prose in a
// text blob is not sufficient.
type StopClass string

const (
	// StopNatural: the subagent signalled completion by calling its
	// return tool. The output is the deliverable, and somebody said so.
	StopNatural StopClass = "natural"
	// StopNoReturn: the subagent's loop ended because it stopped asking
	// for tools, without ever calling return_result (#710).
	//
	// Not an error, and not necessarily a partial: for a persona that
	// answers in prose, the last message IS the answer. What it means
	// is that nothing asserted the goal was met — which is also what a
	// subagent that trailed off mid-task looks like, and what one that
	// ended by asking a question looks like. The live GKE run that
	// filed this returned "Please let me know if you would like me to
	// continue and audit any of the other clusters" as a synchronous
	// spawn's result; in an unattended session nobody was ever going to
	// answer, and the parent redid the investigation itself after
	// paying $1.33 for the delegation.
	//
	// Separating it from StopNatural is the whole fix: the parent can
	// check whether the text answers the goal before building on it,
	// which is a judgment it can only make if it knows to make it.
	StopNoReturn StopClass = "no_return"
	// StopMaxSteps: the turn cap fired. A partial; re-ask with what is
	// still missing, or raise MaxTurns.
	StopMaxSteps StopClass = "max_steps"
	// StopBudget: a cost, token, or wall-clock bound fired. A partial.
	StopBudget StopClass = "budget"
	// StopDeferred: the subagent paused (scheduled a later turn via
	// exit_on_defer or parked awaiting approval) and exited before finishing.
	// Not a final answer; no later report is pushed automatically for this run.
	StopDeferred StopClass = "deferred"
	// StopStopped: the parent (or operator) stopped it. Whatever text
	// exists was cut mid-thought.
	StopStopped StopClass = "stopped"
	// StopError: the run failed, was cancelled, or exhausted its retry
	// policy, and it had returned nothing before it did.
	StopError StopClass = "error"
	// StopReturnedThenFailed: the subagent handed back a result through
	// its return tool, and the run failed after that (#1002).
	//
	// Split from StopError because the two ask opposite things of the
	// parent. StopError's guidance says the text is incidental and not a
	// result, which is correct when a run died with nothing banked and
	// wrong here: the deliverable was written, the tool handler acked
	// it, and only the model call after it failed. In the run that filed
	// this a Vertex 429 landed one call past an acked root-cause
	// analysis; the parent read "whatever text is here is incidental",
	// threw the analysis away and re-ran the whole delegation for seven
	// extra cluster reads.
	//
	// What it does not assert is that the run finished everything. The
	// return happened; the failure after it may still have cut work the
	// goal needs, which is what this class tells the parent to check.
	StopReturnedThenFailed StopClass = "returned_then_failed"
)

// bankedResult is the deliverable a run handed back through its return
// tool before it stopped, or "" when it never handed one back.
//
// Both conditions are required. Returned alone is not enough: under
// WithStopOnNaturalEnd a run that simply stopped calling tools also
// reports a DoneDetail, and the lifecycle-style done tool — the branch
// taken when a driver did not ask for WithReturnTool — signals whatever
// detail it was handed, empty included (the result-style return tool
// refuses an empty payload instead). An empty banked result is not a
// deliverable, and reporting one as though it were would hand the
// parent an outcome class promising findings that are not there.
func bankedResult(r *autonomous.RunResult) string {
	if r == nil || !r.Returned {
		return ""
	}
	return r.DoneDetail
}

// stopClass classifies a terminal run. Status is consulted first,
// because the launch goroutine has already resolved the cases where
// status carries information the reason does not: an explicit Stop and
// a context cancellation reach the driver as the same StopReason but
// mean different things to the parent, and a run that failed is a
// failure whatever reason it recorded on the way out.
// returned says whether the model ended the run through its return
// tool (autonomous.RunResult.Returned). It only ever distinguishes
// StopNatural from StopNoReturn — every other class describes a stop
// the model didn't choose, so how it would have finished is moot.
// banked is that return's payload (see bankedResult), and it is what
// splits a failure that discarded a real deliverable from one that had
// nothing to discard (#1002).
func stopClass(status Status, reason autonomous.StopReason, runErr error, returned bool, banked string) StopClass {
	natural := StopNatural
	if !returned {
		natural = StopNoReturn
	}
	// A run that failed AFTER banking a result is not the same outcome
	// as one that failed with nothing in hand, and the difference is
	// the whole of what the parent does next.
	failed := StopError
	if banked != "" {
		failed = StopReturnedThenFailed
	}
	switch status {
	case StatusStopped:
		return StopStopped
	case StatusCompleted:
		return natural
	case StatusFailed:
		return failed
	}
	if runErr != nil {
		return failed
	}
	switch reason {
	case autonomous.StopReasonCompleted:
		return natural
	case autonomous.StopReasonMaxTurns:
		return StopMaxSteps
	case autonomous.StopReasonMaxCost,
		autonomous.StopReasonMaxTokens,
		autonomous.StopReasonWallclockExceeded:
		return StopBudget
	case autonomous.StopReasonDeferred:
		return StopDeferred
	default:
		// StopReasonContextCancelled, StopReasonRetryAborted, and any
		// reason added later: the run did not reach an ending of its
		// own. Erring toward "error" keeps a parent from treating an
		// unrecognized outcome as a finished result.
		//
		// StopError rather than `failed`, deliberately: this arm is
		// only reachable with runErr == nil and a non-terminal status,
		// so nothing failed and "returned_then_failed" would name an
		// event that did not happen.
		return StopError
	}
}

// shouldAlert reports whether handle's terminal alert should still
// be delivered: yes unless the name is now owned by a DIFFERENT
// handle (#488). The parent consumes alerts by name, so an old
// incarnation's "completed" arriving after a same-name re-spawn
// would read as the NEW subagent finishing. A name that is merely
// gone (terminal-evicted, never re-spawned) still alerts — only a
// different handle owning the name suppresses.
func (m *Manager) shouldAlert(name string, handle *Handle) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	current, occupied := m.agents[name]
	m.evictTerminalHandlesLocked()
	return !occupied || current == handle
}

// abortSpawn rolls back a reservation whose goroutine will never
// launch: cancels the pre-registered goroutine context, releases the
// identity-checked reservation (#488), and closes handle.done —
// without that close, a Manager.Close that snapshotted the handle in
// the window between the reservation and this rollback would block
// on <-h.done forever, because the goroutine that normally closes it
// never starts (#502).
func (m *Manager) newSpawnAgentBuilder(parent *agent.Agent, subModel adkmodel.LLM, wrappedSvc session.Service, subSessionID string, rs resolvedSpawn, handle *Handle) func([]tool.Tool) (*agent.Agent, error) {
	name := rs.name
	baseTools := rs.tools
	toolsets := rs.toolsets
	instrOpts := rs.instrOpts
	subagentMode := rs.subagentMode
	maxDepth := rs.maxDepth
	return func(extraTools []tool.Tool) (*agent.Agent, error) {
		memRouter, memSettings, err := resolveSpawnMemory(parent, rs)
		if err != nil {
			return nil, fmt.Errorf("background: derive subagent memory: %w", err)
		}
		ownTracker := rs.ownTracker
		if ownTracker == nil {
			ownTracker = usage.NewTracker()
		}
		compactor := m.compactor
		if compactor == nil {
			compactor = parent.Compactor()
		}
		all := buildSpawnTools(subagentMode, baseTools, extraTools, newReportAlertTool(m, name, handle.noteAlert))
		opts := make([]agent.Option, 0, len(instrOpts)+18)
		// Wire a minimal eventlog handle (Stream + wrappedSvc only, matching
		// synchronous subagents in resolveSubagentEventLog) so durable
		// out-of-band rows (context-reduction-degraded turn-cut, compaction
		// failures, turn errors) traverse custom forwarding SessionService
		// wrappers with the subagent's Branch label without attaching the
		// parent's Guardrail/Spend/Decisions stores to ephemeral child
		// sessions (#1298).
		if el := parent.EventLog(); el != nil && el.Service != nil {
			svc := el.Service
			if wrappedSvc != nil {
				svc = wrappedSvc
			}
			opts = append(opts, agent.WithEventLog(&eventlog.Handle{
				Stream:  el.Stream,
				Service: svc,
			}))
		}
		opts = append(opts,
			agent.WithAppName(parent.AppName()),
			agent.WithName(name),
			// Clear the default top-level description so ADK's identity
			// processor does not tell a headless background subagent it is
			// "core-agent conversational agent" (#1607).
			agent.WithDescription(""),
			agent.WithMetricAgentName("background_subagent"),
			agent.WithMode(agent.ModeAutonomous),
			agent.WithStreaming(parent.Streaming()),
			agent.WithThinkingLevel(parent.ThinkingLevel()),
			agent.WithSession(parent.UserID(), subSessionID),
			agent.WithTools(all),
			agent.WithSessionService(wrappedSvc),
			agent.WithGate(m.gate),
			agent.WithUsageTracker(ownTracker),
		)
		if rs.priceBackend != "" {
			opts = append(opts, agent.WithBillingBackend(rs.priceBackend))
		}
		if cat := parent.PricingCatalog(); cat != nil {
			opts = append(opts, agent.WithPricingCatalog(cat))
		}
		if pt := parent.Tracker(); pt != nil {
			opts = append(opts, agent.WithSideUsageTracker(pt))
		}
		if compactor != nil {
			opts = append(opts, agent.WithCompactor(compactor))
		}
		if memRouter != nil {
			opts = append(opts, agent.WithMemory(memRouter, memSettings))
		}
		if mp := parent.MeterProvider(); mp != nil {
			opts = append(opts, agent.WithMeterProvider(mp))
		}
		opts = append(opts, instrOpts...)
		opts = append(opts, agent.WithExtraInstruction(spawnReturnContract(subagentMode)))
		if len(toolsets) > 0 && subagentMode != agent.SubagentModeSingleTurn {
			opts = append(opts, agent.WithToolsets(toolsets))
		}
		if maxDepth > 0 {
			opts = append(opts, agent.WithSubagentMaxDepth(maxDepth))
		}
		if plugins := parent.Plugins(); len(plugins) > 0 {
			opts = append(opts, agent.WithPlugins(plugins...))
		}
		if wrap := parent.SubRunWrapper(); wrap != nil {
			opts = append(opts, agent.WithSubRunWrapper(wrap))
		}
		if rs.worktreeDir != "" {
			opts = append(opts, agent.WithIsolatedWorktree(rs.worktreeDir))
		}
		return agent.New(subModel, opts...)
	}
}

func persistChildIsolatedWorktree(ctx context.Context, svc session.Service, appName, userID, sessionID, wtDir string) error {
	if svc == nil || sessionID == "" {
		return nil
	}
	resp, err := svc.Get(ctx, &session.GetRequest{
		AppName:   appName,
		UserID:    userID,
		SessionID: sessionID,
	})
	if err != nil {
		if !errors.Is(err, session.ErrNotFound) {
			return err
		}
		if wtDir == "" {
			return nil
		}
		_, err = svc.Create(ctx, &session.CreateRequest{
			AppName:   appName,
			UserID:    userID,
			SessionID: sessionID,
			State: map[string]any{
				agent.IsolatedWorktreeStateKey: wtDir,
			},
		})
		return err
	}
	if resp == nil || resp.Session == nil {
		return nil
	}
	cur, _ := resp.Session.State().Get(agent.IsolatedWorktreeStateKey)
	curStr, _ := cur.(string)
	if curStr == wtDir {
		return nil
	}
	ev := session.NewEvent(ctx, "background-worktree")
	ev.Author = "background"
	ev.Actions.StateDelta = map[string]any{
		agent.IsolatedWorktreeStateKey: wtDir,
	}
	return svc.AppendEvent(ctx, resp.Session, ev)
}

func parentHasWriteGate(parent *agent.Agent) bool {
	if parent == nil {
		return false
	}
	for _, p := range parent.Plugins() {
		if p != nil && p.Name() == approval.PluginName {
			return true
		}
	}
	return false
}

func resolveSpawnMemory(parent *agent.Agent, rs resolvedSpawn) (*memory.Router, agent.MemorySettings, error) {
	if rs.memoryRouter != nil {
		s := rs.memorySettings
		if rs.subagentMode == agent.SubagentModeSingleTurn {
			s.DisableTools = true
		}
		if !agent.CanConsolidateMount(rs.memoryRouter, s.ConsolidateMount) {
			s.Consolidate = agent.MemoryConsolidateOff
		}
		return rs.memoryRouter, s, nil
	}
	if parent == nil || parent.MemoryRouter() == nil {
		return nil, agent.MemorySettings{}, nil
	}
	return agent.DeriveSubagentMemory(
		parent.MemoryRouter(),
		parent.MemorySettings(),
		rs.specName,
		string(rs.subagentMode),
		rs.capability,
		rs.adHoc,
		rs.memoryCfg,
	)
}

func (m *Manager) abortSpawn(name string, handle *Handle, cancel context.CancelFunc) {
	cancel()
	m.unreserve(name, handle)
	// Leave the orphan self-consistent for any holder that Get()'d
	// it mid-resolution: a terminal status (preserving an explicit
	// Stop's StatusStopped from the #366 flow) rather than a
	// forever-"running" handle whose done channel is closed.
	handle.mu.Lock()
	if handle.status == StatusRunning {
		handle.status = StatusFailed
		if handle.err == nil {
			handle.err = errors.New("background: spawn aborted before launch")
		}
	}
	handle.cleanupOnDone = true
	handle.mu.Unlock()
	handle.finishDone()
}

// unreserve rolls back a Spawn reservation after a pre-launch
// failure (tool/scheduler/model resolution), deleting the map slot
// ONLY if it still holds this attempt's handle. The identity check
// matters (#488): resolution runs outside m.mu and can do network
// I/O, so in the gap a Stop can mark this handle terminal, a
// same-name re-Spawn can evict it and register a NEW handle — and an
// unconditional delete would then remove the new subagent's handle
// (it keeps running, unreachable by name, with the name freed for a
// duplicate).
func (m *Manager) unreserve(name string, handle *Handle) {
	m.mu.Lock()
	if m.agents[name] == handle {
		delete(m.agents, name)
	}
	m.mu.Unlock()
}

// validateSpawnName rejects names that can't seed a branch label: empty,
// whitespace-padded, or carrying separators that would confuse branch
// parsing. Shared by validateSpec, validatePredefinedSpec, and launch.
func validateSpawnName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return fmt.Errorf("background: subagent name is required")
	}
	if trimmed != name {
		return fmt.Errorf("background: subagent name must not have leading/trailing whitespace: %q", name)
	}
	if strings.ContainsAny(trimmed, ". /") {
		return fmt.Errorf("background: subagent name must not contain '.', '/' or spaces: %q", trimmed)
	}
	return nil
}

// validateSpec rejects invalid Spec values early. Names are required
// and must be reasonable (no whitespace; no separators that would
// confuse branch parsing); a catalog Spec also needs a SystemPrompt and
// Goal (the per-spawn form always carries both).
func validateSpec(spec Spec) error {
	if err := validateSpawnName(spec.Name); err != nil {
		return err
	}
	if strings.TrimSpace(spec.SystemPrompt) == "" {
		return fmt.Errorf("background: spec.SystemPrompt is required")
	}
	if strings.TrimSpace(spec.Goal) == "" {
		return fmt.Errorf("background: spec.Goal is required")
	}
	switch spec.Mode {
	case ModeAuto, ModeBounded, ModeStanding:
	default:
		return fmt.Errorf("background: unknown spec.Mode %q (want %q, %q, or empty)", spec.Mode, ModeBounded, ModeStanding)
	}
	return nil
}

// resolveMode applies ModeAuto's rule: a subagent that can ask to be
// re-run later is a standing worker; everything else is a bounded
// delegation. Explicit modes pass through.
func resolveMode(mode Mode, sched coretools.Scheduler) Mode {
	if mode != ModeAuto {
		return mode
	}
	if sched != nil {
		return ModeStanding
	}
	return ModeBounded
}

// mergeBudgets returns a budget that uses spec's non-zero values and
// falls back to defaults for any zero field.
func mergeBudgets(defaults, spec Budgets) Budgets {
	out := defaults
	if spec.MaxTurns > 0 {
		out.MaxTurns = spec.MaxTurns
	}
	if spec.MaxCost > 0 {
		out.MaxCost = spec.MaxCost
	}
	if spec.MaxWallclock > 0 {
		out.MaxWallclock = spec.MaxWallclock
	}
	if spec.PerTurnTimeout > 0 {
		out.PerTurnTimeout = spec.PerTurnTimeout
	}
	return out
}

// contextWithoutCancel returns a context that carries ctx's values
// (minus any parent mutation-lock release hook, #1563) and is NOT
// cancelled when ctx is. The goroutine keeps running even if the spawn
// tool's caller goes away (e.g., the parent's turn completes while the
// subagent is still working).
//
// Go 1.21 added context.WithoutCancel for this exact purpose.
func contextWithoutCancel(ctx context.Context) context.Context {
	return coretools.WithoutMutationLock(context.WithoutCancel(ctx))
}

func buildSpawnTools(mode agent.SubagentMode, baseTools, extraTools []tool.Tool, alertTool tool.Tool) []tool.Tool {
	switch mode {
	case agent.SubagentModeSingleTurn:
		return nil
	case agent.SubagentModeTask:
		all := make([]tool.Tool, 0, len(baseTools)+1)
		all = append(all, baseTools...)
		return append(all, alertTool)
	default:
		all := make([]tool.Tool, 0, len(baseTools)+len(extraTools)+1)
		all = append(all, baseTools...)
		all = append(all, extraTools...)
		return append(all, alertTool)
	}
}

func spawnReturnContract(mode agent.SubagentMode) string {
	switch mode {
	case agent.SubagentModeSingleTurn:
		return agent.SubagentReturnContract("")
	case agent.SubagentModeTask:
		return agent.SubagentReturnContract(agent.FinishTaskToolName)
	default:
		return subagentReturnContract
	}
}
