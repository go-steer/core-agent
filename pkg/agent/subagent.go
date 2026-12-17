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

package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent/internal/subsession"
	"github.com/go-steer/core-agent/v3/pkg/agent/internal/toolcalls"
	"github.com/go-steer/core-agent/v3/pkg/approval"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// SubagentOptions configures NewSubagentTool. Inner is required;
// everything else has sensible defaults.
type SubagentOptions struct {
	// Inner is the *agent.Agent to expose as a tool the parent's
	// model can call. The tool's function name comes from
	// Inner.AgentName() (set via agent.WithName), unless overridden
	// via Name. The tool's description comes from
	// Inner.SubagentDescription() (set via agent.WithSubagentDescription),
	// falling back to Inner's llmagent.Description (set via
	// agent.WithDescription), unless overridden via Description.
	Inner *Agent

	// Name overrides the function name shown to the parent's model.
	// Empty falls back to Inner.AgentName().
	Name string

	// Description overrides the function description shown to the
	// parent's model. Empty falls back to Inner.SubagentDescription(),
	// then Inner's Description (or a generic fallback when both are
	// empty).
	Description string

	// MaxDepth caps recursion depth. A subagent at depth >= MaxDepth
	// that is invoked from another subagent gets an error result
	// rather than being allowed to recurse. Default 2; pass a
	// larger value if your agent topology genuinely needs deeper
	// nesting.
	MaxDepth int

	// Branch overrides the branch label appended to the parent's
	// branch on the subagent's events. Defaults to the tool name
	// (which is Inner.AgentName() unless Name overrides it). The
	// resulting branch is "<parent_branch>.<this>".
	Branch string

	// ParentService, when non-nil, overrides the session.Service
	// the subagent's runner uses. The agent.WithSubagents
	// convenience option fills this in automatically with the
	// parent agent's service so subagent events land in the
	// parent's audit log without any consumer plumbing.
	//
	// When nil, NewSubagentTool falls back to Inner.SessionService()
	// — which is fine for callers who construct subagents
	// pre-wired against the same Handle.
	ParentService session.Service

	// ParentAppName, ParentUserID, ParentSessionID identify the
	// parent's session triple. When set, the subagent runs through
	// the parent's session row (with branch isolation) so cross-
	// session audit queries find both. Empty values fall back to
	// Inner's own AppName/UserID/SessionID. Set automatically by
	// agent.WithSubagents.
	ParentAppName   string
	ParentUserID    string
	ParentSessionID string

	// Gate, when non-nil, is consulted before the subagent runs — so
	// plan-first, the allow/deny policy and the ask prompt apply to
	// the act of delegating and not only to what the delegate does
	// once it is running (#758).
	//
	// The lookup is deliberately made under the SAME policy bucket the
	// asynchronous door uses: a declarative subagent is reachable both
	// as this tool and as `spawn_agent {agent: "<name>"}`, and an
	// operator who wrote `deny: ["spawn_agent:cluster"]` meant that
	// `cluster` does not run — not that it does not run through one of
	// the two doors. So the rule is matched as
	// `spawn_agent:<subagent-name>` whichever door the model picked.
	//
	// agent.WithSubagents fills this in from the parent's
	// agent.WithGate. Consumers calling NewSubagentTool directly pass
	// their own; nil leaves the tool ungated, which is what a host that
	// wired no gate anywhere already has everywhere else.
	Gate *permissions.Gate

	// ParentTracker is the usage.Tracker the DELEGATING agent bills
	// to. Every model turn the subagent takes is appended to it as
	// side usage (AppendSideUsage, #1203), priced served-first
	// (ModelVersion before the subagent's requested model, #1548) on
	// the subagent's own billing backend — so a delegated turn lands
	// in /usage, in /stats, and, most importantly, under the session
	// and per-turn cost ceilings without overwriting the parent's
	// Tracker.Last(), context window size, compaction tier, or pending
	// #975 tool-result estimate. When Inner carries its own distinct
	// tracker, Inner's tracker still records normal turns (AppendUsage)
	// for its own fill.
	//
	// It has to be the parent's rather than Inner's, and it has to be
	// passed in rather than read off Inner, because a subagent
	// assembled declaratively is constructed with no tracker at all
	// (cmd/core-agent/subagents.go wires a model, a persona and a tool
	// surface, nothing else). Inner.Tracker() is nil in every
	// in-tree deployment.
	//
	// Why the tool has to do this itself: in library mode *Agent.Run
	// does not append usage — the harness consuming its event iterator
	// does (pkg/runner/headless.go, pkg/runner/wakeloop.go). A
	// subagent invoked as a tool runs on its OWN ADK runner inside
	// this handler, so its events never reach that iterator and no
	// harness can see them. The asynchronous door solves the same
	// problem the same way, one layer up
	// (pkg/agent/background/spawn.go rolls a spawned run into
	// parent.Tracker()).
	//
	// agent.WithSubagents fills this in from the parent's
	// agent.WithUsageTracker. Nil leaves the spend unaccounted, which
	// is what a host that wired no tracker anywhere already has
	// everywhere else.
	//
	// The roll-up is one level: it resolves at construction, so a
	// subagent that was itself built with WithSubagents bills ITS
	// subagents to whatever tracker IT held at the time — nil, for a
	// child assembled without one. That gap is library-only; the
	// declarative roster is flat (config.SubagentSpec has no nested
	// subagents, and a subagent is denied the spawn tool), so every
	// in-tree deployment is a single level.
	ParentTracker *usage.Tracker

	// Budgets bounds one delegation. Zero dimensions are unbounded,
	// which is what this door has always been.
	Budgets SubagentBudgets

	// Mode selects the ADK execution contract (chat, task, single_turn)
	// for this subagent tool. Empty falls back to Inner.SubagentMode()
	// (which defaults to SubagentModeChat).
	Mode SubagentMode

	// InheritInput automatically appends the parent turn's triggering
	// message verbatim to every request sent to this subagent (#1499).
	// When false, falls back to Inner.SubagentInheritInput().
	InheritInput bool

	// WorkDir, when non-empty, isolates the subagent's relative file-tool
	// resolution, bash cwd, and file-write scope to WorkDir (#653).
	WorkDir string

	// PluginConfig attaches optional ADK runner plugins (such as
	// internal/effects and pkg/approval) and a sub-run wrapper (such as
	// internal/effects.WrapSubRunner) onto the subagent runner (#1593).
	// Held behind a pointer so SubagentOptions remains comparable. When nil
	// or unset, falls back to Inner.Plugins() and Inner.SubRunWrapper().
	PluginConfig *SubagentPluginConfig

	// Compactor, when non-nil, drives automatic context-window compaction
	// and trigger-derived in-turn context bounding (#1298) during
	// synchronous subagent delegations. When nil, falls back to
	// Inner.Compactor(), and then to any active ancestor delegation's
	// compactor propagated through the tool context (so nested subagents
	// inherit the root's compactor even when intermediate templates set
	// none). agent.WithSubagents fills this in from the subagent's own
	// Compactor, or inherits the parent's Compactor when the subagent has
	// none.
	Compactor Compactor

	// ParentEventLog, when non-nil, records durable out-of-band rows
	// (such as context-reduction-degraded turn-cut and compaction-failure
	// rows) against the subagent's derived session row with its branch
	// label (#1298). When nil, falls back to Inner.EventLog().
	// agent.WithSubagents fills this in from the parent's WithEventLog.
	ParentEventLog *eventlog.Handle
}

// SubagentPluginConfig configures ADK runner plugins and a sub-run wrapper
// for synchronous subagent executions constructed by NewSubagentTool (#1593).
type SubagentPluginConfig struct {
	// Plugins attaches ADK runner plugins onto the subagent runner's
	// PluginConfig. When empty, falls back to Inner.Plugins().
	Plugins []*plugin.Plugin

	// SubRunWrapper wraps the subagent runner's Run call so mutating intents
	// raised inside the sub-run are recorded against ParentSessionID. When
	// nil, falls back to Inner.SubRunWrapper().
	SubRunWrapper SubRunWrapper
}

// SubagentBudgets caps one synchronous delegation along the same three
// dimensions the asynchronous door bounds a spawned run with
// (background.Budgets). Zero means unbounded on that dimension.
//
// It is declared here rather than imported because pkg/agent/background
// imports pkg/agent, not the other way round; cmd/core-agent fills both
// from one config.SubagentBudgets so an operator's declared cap binds
// whichever door the subagent is reached through.
//
// A cap that fires does not fail the tool call. Whatever the subagent
// produced is returned, labelled as a partial and naming the cap that
// stopped it — discarding a partial makes the parent pay twice for work
// it already bought (#691), and the parent holds the goal, so it is the
// one that can re-ask with specifics (#730).
type SubagentBudgets struct {
	// MaxTurns caps the subagent's OWN model turns — its tool/model
	// loop, not the parent's turn count.
	MaxTurns int
	// MaxCostUSD caps the dollars one delegation may spend, priced per
	// turn exactly as the session ledger prices it. Enforcement needs a
	// cost signal on this door, which is why it could not exist before
	// the turns were billed at all (#713).
	//
	// A model the pricing catalog does not know prices at zero, so this
	// dimension never binds for it — the same property the asynchronous
	// door's MaxCost has. MaxTurns is the dimension that holds
	// regardless of pricing data, so a cost cap is worth pairing with
	// one.
	MaxCostUSD float64
	// MaxWallclock caps elapsed time from the start of the delegation.
	MaxWallclock time.Duration
	// FinalReport grants a task-mode subagent one extra model call, with
	// only finish_task allowed, to invoke it when it hits MaxTurns or MaxCostUSD
	// after already gathering evidence (#1402, #1455).
	FinalReport bool
}

const (
	defaultSubagentMaxDepth = 2
	defaultSubagentDesc     = "Run a focused subagent and return its result. Pass the request as a single string."

	// subagentGateBucket is the policy bucket delegation is matched
	// under, for both this synchronous door and background's
	// spawn_agent. Duplicated as a literal rather than imported from
	// pkg/agent/background, which imports this package. See
	// SubagentOptions.Gate for why the two doors share one bucket.
	subagentGateBucket = "spawn_agent"
)

// subagentArgs is the JSON shape the parent's model sees on every
// subagent tool call: a single "request" string carrying the task
// for the subagent.
type subagentArgs struct {
	Request      string   `json:"request" jsonschema:"the task for the subagent in plain language"`
	Attach       []string `json:"attach,omitempty" jsonschema:"optional parent context items to append verbatim to request. Pass [\"input\"] to append the triggering message that started this turn without re-typing it."`
	IncludeInput bool     `json:"include_input,omitempty" jsonschema:"when true, appends the triggering message that started this turn verbatim to request (shorthand for attach: [\"input\"])."`
}

// subagentResult is what comes back to the parent's model: the
// joined final text from the subagent's run, plus any error
// surfaced from the subagent runner, plus what the subagent did to
// arrive at it.
type subagentResult struct {
	Result string `json:"result"`
	// Calls is the provenance half of the return contract: every tool
	// call the subagent made, in order, as the runtime observed them.
	//
	// Result is prose and prose cannot be cited, so a parent required
	// to ground its claims re-issues the reads its child already made
	// (#1014). This door gets the same treatment as spawn_agent's
	// because a declarative subagent has two of them and a fix on one
	// is a fix a recipe can miss by wiring the other — the shape #758
	// had to gate twice for the same reason.
	Calls []toolcalls.Call `json:"calls,omitempty"`
	// CallsTruncated counts calls past the cap, so a shortened record
	// cannot be misread as a complete one.
	CallsTruncated int `json:"calls_truncated,omitempty"`
	// CallsNote tells the parent, in language, what Calls is for. A
	// bare array invites being ignored; see #710 and
	// [subagentPartial], which exists for the same reason.
	CallsNote string `json:"calls_note,omitempty"`
}

// withCalls attaches the observed provenance to a result.
//
// Applied at both return sites through one helper rather than
// assembled twice: the partial path is the one where provenance
// matters most (a budget-capped subagent hands back the least prose
// and the parent has the most reason to go looking), and it is also
// the path a second copy of this logic would be likeliest to miss.
func (r subagentResult) withCalls(rec *toolcalls.Recorder) subagentResult {
	r.Calls, r.CallsTruncated = rec.Calls(), rec.Dropped()
	r.CallsNote = toolcalls.NoteForCalls(r.Calls, r.CallsTruncated)
	return r
}

// NewSubagentTool wraps an *agent.Agent as a tool the parent's
// model can call. The subagent runs through ADK's runner using the
// parent's session.Service (so its events stream live into the same
// audit log as the parent), with session.Event.Branch set to
// "<parent_branch>.<this>" so the audit log stays distinguishable
// and ADK's contents-processor branch filter keeps the subagent's
// events from leaking into the parent's next-turn LLM request.
//
// The parent's session.Service is captured from Inner — Inner is
// expected to have been constructed with the same WithEventLog (or
// WithSessionService) the parent uses. The agent.WithSubagents
// convenience option handles this wiring automatically; consumers
// who construct subagent tools directly via NewSubagentTool need to
// share the session.Service themselves.
func NewSubagentTool(opts SubagentOptions) (tool.Tool, error) {
	if opts.Inner == nil {
		return nil, errors.New("agent: NewSubagentTool: Inner is required")
	}
	if opts.Inner.inner == nil {
		return nil, errors.New("agent: NewSubagentTool: Inner has no underlying ADK agent")
	}

	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = opts.Inner.AgentName()
	}
	if name == "" {
		return nil, errors.New("agent: NewSubagentTool: subagent has no name (set via agent.WithName or SubagentOptions.Name)")
	}

	desc := subagentToolDescription(opts)

	maxDepth := opts.MaxDepth
	if maxDepth <= 0 {
		maxDepth = defaultSubagentMaxDepth
	}

	branch := strings.TrimSpace(opts.Branch)
	if branch == "" {
		branch = name
	}

	parentService := opts.ParentService
	if parentService == nil {
		parentService = opts.Inner.SessionService()
	}
	if parentService == nil {
		return nil, errors.New("agent: NewSubagentTool: no session.Service available (set SubagentOptions.ParentService or construct Inner with WithEventLog / WithSessionService)")
	}
	innerAgent := opts.Inner.inner
	innerAppName := firstNonEmpty(opts.ParentAppName, opts.Inner.AppName())
	innerUserID := firstNonEmpty(opts.ParentUserID, opts.Inner.UserID())
	// The model name the delegated turns are priced and attributed
	// under. Captured once: Agent.model is set by New and never
	// reassigned, and a declarative subagent commonly runs a cheaper
	// tier than its parent, so per-model attribution in /usage only
	// stays honest if the SUBAGENT's model labels the row.
	//
	// Empty (an Agent built with a nil model) disables the roll-up
	// rather than filing the spend under "": a nameless bucket in
	// /usage prices at zero and reads as a bug in the ledger. Such an
	// agent cannot serve a turn anyway — the runner below fails first.
	var innerModelName string
	if m := opts.Inner.Model(); m != nil {
		innerModelName = m.Name()
	}
	// The subagent runs in its own session row derived from the
	// parent's so two concurrent runners don't trip ADK's
	// stale-session optimistic-concurrency check. Events still land
	// in the same database — audit queries find the subagent via
	// WithBranchPrefix(branch) across sessions.
	//
	// The derived session ID is computed per invocation (below, in
	// the handler) with an invocation-unique component: DefaultInstruction
	// urges parallel tool calls, so two concurrent invocations of the
	// same subagent would otherwise share one deterministic session
	// row — interleaving each other's in-flight history and racing
	// ADK's optimistic-concurrency check — and sequential invocations
	// would silently accumulate history across independent requests
	// (#364).
	parentSessionID := firstNonEmpty(opts.ParentSessionID, opts.Inner.SessionID())

	mode := opts.Mode
	if mode == "" {
		mode = opts.Inner.SubagentMode()
	}
	switch mode {
	case "", SubagentModeChat:
	case SubagentModeTask, SubagentModeSingleTurn:
		dispatched, err := newSubagentDispatcher(name, innerAgent)
		if err != nil {
			return nil, fmt.Errorf("agent: NewSubagentTool %q: %w", name, err)
		}
		taskHandler := func(toolCtx adkagent.Context, args subagentArgs) (subagentTaskResult, error) {
			reqText, err := resolveSubagentRequest(toolCtx, name, args, opts)
			if err != nil {
				return subagentTaskResult{}, err
			}
			args.Request = reqText
			text, lastOutput, stopReason, calls, refused, err := runSubagentInvocation(
				toolCtx, args, opts, name, maxDepth, branch, parentService,
				dispatched, innerAppName, innerUserID, innerModelName, parentSessionID, true,
			)
			if err != nil {
				return subagentTaskResult{}, err
			}
			if refused != "" {
				return subagentTaskResult{Result: refused}, nil
			}
			resText, outMap := formatTaskOutput(lastOutput, text, opts.Inner.outputSchema != nil)
			if mode == SubagentModeSingleTurn && opts.Inner.outputSchema != nil && outMap == nil && stopReason == "" && !Refused(resText) {
				return subagentTaskResult{}, fmt.Errorf("subagent %q: empty response did not satisfy output_schema", name)
			}
			if mode == SubagentModeTask && lastOutput == nil && stopReason == "" && !Refused(resText) && !Stalled(resText) {
				resText = StallText(name, text)
				outMap = nil
			}
			if opts.Inner.outputSchema != nil && !Refused(resText) && !Stalled(resText) {
				if outMap == nil {
					if stopReason == "" {
						return subagentTaskResult{}, fmt.Errorf("subagent %q: empty response did not satisfy output_schema", name)
					}
				} else if err := ValidateOutputValue(opts.Inner.outputSchema, outMap); err != nil {
					return subagentTaskResult{}, fmt.Errorf("subagent %q: output_schema validation failed: %w", name, err)
				}
			}
			if stopReason != "" {
				return subagentTaskResult{
					Result: subagentPartial(resText, name, stopReason),
					Output: outMap,
				}.withCalls(&calls), nil
			}
			return subagentTaskResult{
				Result: resText,
				Output: outMap,
			}.withCalls(&calls), nil
		}
		tl, err := functiontool.New(functiontool.Config{
			Name:        name,
			Description: desc,
		}, taskHandler)
		if err != nil {
			return nil, err
		}
		return subagentToolWrapper{Tool: tl}, nil
	default:
		return nil, fmt.Errorf("agent: NewSubagentTool %q: unknown mode %q", name, mode)
	}

	handler := func(toolCtx adkagent.Context, args subagentArgs) (subagentResult, error) {
		reqText, err := resolveSubagentRequest(toolCtx, name, args, opts)
		if err != nil {
			return subagentResult{}, err
		}
		args.Request = reqText
		text, _, stopReason, calls, refused, err := runSubagentInvocation(
			toolCtx, args, opts, name, maxDepth, branch, parentService,
			innerAgent, innerAppName, innerUserID, innerModelName, parentSessionID, false,
		)
		if err != nil {
			return subagentResult{}, err
		}
		if refused != "" {
			return subagentResult{Result: refused}, nil
		}
		if stopReason != "" {
			return subagentResult{Result: subagentPartial(text, name, stopReason)}.withCalls(&calls), nil
		}
		return subagentResult{Result: text}.withCalls(&calls), nil
	}

	tl, err := functiontool.New(functiontool.Config{
		Name:        name,
		Description: desc,
	}, handler)
	if err != nil {
		return nil, err
	}
	return subagentToolWrapper{Tool: tl}, nil
}

// subagentToolWrapper preserves ADK's tool execution/declaration contracts while
// exposing GateNamespace ("spawn_agent") so the durable write gate's deferred
// check evaluates allow/auto.eligible rules under the same "spawn_agent" bucket
// that runSubagentInvocation checks internally.
type subagentToolWrapper struct {
	tool.Tool
}

func (w subagentToolWrapper) GateNamespace() string { return subagentGateBucket }
func (w subagentToolWrapper) Unwrap() tool.Tool     { return w.Tool }

func (w subagentToolWrapper) Declaration() *genai.FunctionDeclaration {
	if rn, ok := w.Tool.(interface {
		Declaration() *genai.FunctionDeclaration
	}); ok {
		return rn.Declaration()
	}
	return nil
}

func (w subagentToolWrapper) Run(ctx adkagent.Context, args any) (map[string]any, error) {
	rn, ok := w.Tool.(interface {
		Run(ctx adkagent.Context, args any) (map[string]any, error)
	})
	if !ok {
		return nil, fmt.Errorf("agent: subagent tool %q is not runnable", w.Name())
	}
	return rn.Run(ctx, args)
}

func (w subagentToolWrapper) ProcessRequest(ctx adkagent.Context, req *adkmodel.LLMRequest) error {
	if rp, ok := w.Tool.(interface {
		ProcessRequest(ctx adkagent.Context, req *adkmodel.LLMRequest) error
	}); ok {
		if err := rp.ProcessRequest(ctx, req); err != nil {
			return err
		}
		if req != nil && req.Tools != nil {
			req.Tools[w.Name()] = w
		}
	}
	return nil
}

func subagentToolDescription(opts SubagentOptions) string {
	if desc := strings.TrimSpace(opts.Description); desc != "" {
		return desc
	}
	if desc := strings.TrimSpace(opts.Inner.subagentDescription); desc != "" {
		return desc
	}
	if desc := strings.TrimSpace(opts.Inner.inner.Description()); desc != "" {
		return desc
	}
	return defaultSubagentDesc
}

func runSubagentInvocation(
	toolCtx adkagent.Context,
	args subagentArgs,
	opts SubagentOptions,
	name string,
	maxDepth int,
	branch string,
	parentService session.Service,
	innerAgent adkagent.Agent,
	innerAppName string,
	innerUserID string,
	innerModelName string,
	parentSessionID string,
	skipFinishTask bool,
) (text string, lastOutput any, stopReason string, calls toolcalls.Recorder, refused string, err error) {
	// adkagent.Context embeds agent.ReadonlyContext which embeds
	// context.Context, so we can read context values and pass
	// it to runner.Run directly.
	//
	// Depth is checked before the gate deliberately: it is the
	// cheaper refusal and the one the caller cannot approve away,
	// so asking a human to authorize a delegation the next line
	// would refuse anyway is pure prompt noise.
	if depth := subsession.CurrentDepth(toolCtx); depth >= maxDepth {
		return "", nil, "", calls, fmt.Sprintf("subagent %q refused: depth limit reached (%d)", name, maxDepth), nil
	}
	// Gate the delegation itself (#758). Unlike the depth refusal
	// above — a runtime condition the model is expected to route
	// around, so it reads better as a result — a permission denial
	// propagates as a Go error, which is what every other gated
	// tool in the tree does (see pkg/tools/fetch.go) and what makes
	// the flow trace, the watchdog and both TUIs treat it as the
	// failed call it is.
	if opts.Gate != nil {
		if err := opts.Gate.CheckToolCallWithArgs(toolCtx, subagentGateBucket, name, name, args); err != nil {
			return "", nil, "", calls, "", err
		}
	}
	// Wrap the parent's session.Service so every event the
	// inner runner appends gets the right Branch before
	// landing in storage. ADK's contents-processor uses Branch
	// to decide which events show up in the LLM request — see
	// internal/llminternal/contents_processor.go in ADK.
	parentBranch := toolCtx.Branch()
	fullBranch := subsession.ComposeBranch(parentBranch, branch)
	wrapped := &subsession.BranchInjectingService{
		Inner:   parentService,
		Branch:  fullBranch,
		Model:   innerModelName,
		Backend: opts.Inner.BillingBackend(),
	}

	// Derive a per-invocation session row. The invocation-unique
	// component keeps concurrent and sequential invocations of the
	// same subagent isolated from one another (#364).
	subagentSessionID := subsession.DeriveSessionID(parentSessionID, branch, subagentInvocationID(toolCtx.FunctionCallID()))

	// Build a fresh runner per invocation so concurrent
	// subagent calls (ADK dispatches function calls in
	// parallel goroutines) don't share mutable runner state.
	// The runner reads from the wrapped service (wrapped in
	// compactingService when a compactor is wired so post-compaction
	// passes slice at the latest summary boundary, #1298), which
	// transparently writes to the parent's storage with our Branch tag.
	compactor := resolveSubagentCompactor(toolCtx, opts)
	runnerSvc := session.Service(wrapped)
	if compactor != nil {
		runnerSvc = &compactingService{inner: wrapped}
	}
	plugins := resolveSubagentPlugins(opts)
	r, err := runner.New(runner.Config{
		AppName:           innerAppName,
		Agent:             innerAgent,
		SessionService:    runnerSvc,
		PluginConfig:      runner.PluginConfig{Plugins: plugins},
		MemoryService:     opts.Inner.memoryRunnerService(),
		AutoCreateSession: true,
	})
	if err != nil {
		return "", nil, "", calls, "", fmt.Errorf("subagent %q: build runner: %w", name, err)
	}

	childCtx, served := buildSubagentChildContext(toolCtx, name, args.Request)
	childCtx = withDelegatedCompactor(childCtx, compactor)
	childCtx, reqText, finishTurn := opts.Inner.prepareSubagentTurn(childCtx, wrapped, fullBranch, innerAppName, innerUserID, subagentSessionID, args.Request, opts.Gate)

	msg, staleRefusal, msgErr := buildSubagentTurnMessage(childCtx, toolCtx, parentService, innerAppName, innerUserID, parentSessionID, subagentSessionID, name, reqText)
	if msgErr != nil {
		finishTurn(msgErr)
		return "", nil, "", calls, "", msgErr
	}
	if staleRefusal != "" {
		finishTurn(nil)
		return "", nil, "", calls, staleRefusal, nil
	}
	runFn := resolveSubagentRunFn(r, opts, parentSessionID, name)
	var sb strings.Builder
	// gen_ai.agent.invocation.duration (#338): the sync subagent
	// drives the inner ADK runner directly here, bypassing the inner
	// *Agent.Run wrapper that owns recordInvocation — so without this
	// a synchronously-invoked subagent's turns never land in the
	// histogram, unlike the async/background path (which runs through
	// autonomous.Run → *Agent.Run). Record against the inner agent's
	// own instrument (its metricAgentName, bounded by config), timed
	// over the run only — the depth refusal and runner-build failure
	// above are pre-turn, matching RunWithContents' validation-first
	// posture. turnErr carries error.type on a failed run.
	started := time.Now()
	var turnErr error
	defer func() {
		finishTurn(turnErr)
		opts.Inner.recordInvocation(time.Since(started).Seconds(), turnErr)
	}()

	// Budget enforcement (SubagentOptions.Budgets). ADK's
	// runner.RunConfig has no turn or cost cap — only StreamingMode
	// and SaveInputBlobsAsArtifacts — so all three dimensions are
	// counted here, the same way pkg/agent/subtask.go counts them
	// for the agentic wrappers.
	//
	// Wall-clock is the one the runner can enforce for us: it rides
	// a derived context, and its expiry surfaces as an error on the
	// range, distinguished from a real failure below.
	runCtx := childCtx
	if opts.WorkDir != "" {
		runCtx = permissions.WithIsolatedWorktree(runCtx, opts.WorkDir)
	}
	if opts.Budgets.MaxWallclock > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(runCtx, opts.Budgets.MaxWallclock)
		defer cancel()
	}
	if skipFinishTask {
		calls.Skip = []string{FinishTaskToolName}
	}
	var finalGate *subagentFinalReportGate
	if skipFinishTask && (opts.Budgets.MaxTurns > 0 || opts.Budgets.MaxCostUSD > 0) {
		targetName := opts.Inner.AgentName()
		if targetName == "" {
			targetName = name
		}
		finalGate = &subagentFinalReportGate{
			parent:          CallGateFrom(runCtx),
			targetName:      targetName,
			targetSessionID: subagentSessionID,
			allowFinal:      opts.Budgets.FinalReport,
		}
		runCtx = WithCallGate(runCtx, finalGate)
	}

	var (
		budget     = subagentCostBook{price: opts.Inner.price(innerModelName)}
		history    requestUsageHistory
		settlers   *SideUsageSettler
		ownTracker = usage.NewTracker()
	)
	if opts.Budgets.MaxCostUSD > 0 {
		runCtx = attachSubagentCostPreflight(runCtx, opts, innerModelName, &budget, &history, finalGate)
	}
	if innerModelName != "" {
		billTracker := opts.ParentTracker
		if billTracker == nil {
			billTracker = opts.Inner.Tracker()
		}
		runCtx, settlers = opts.Inner.AttachSideUsageSettler(runCtx, billTracker)
		defer settlers.DiscardUnbilled()
	}
	invAgent := newSubagentInvocationAgent(opts, parentService, wrapped, compactor, ownTracker, innerAppName, innerUserID, subagentSessionID, innerModelName)
	state := &subagentInvocationState{
		opts:           opts,
		name:           name,
		innerUserID:    innerUserID,
		innerModelName: innerModelName,
		subSessionID:   subagentSessionID,
		skipFinishTask: skipFinishTask,
		childCtx:       childCtx,
		runCtx:         runCtx,
		runFn:          runFn,
		served:         served,
		invAgent:       invAgent,
		ownTracker:     ownTracker,
		finalGate:      finalGate,
		budget:         &budget,
		history:        &history,
		settlers:       settlers,
		calls:          &calls,
		sb:             &sb,
	}
	if err := state.runSubagentPasses(msg); err != nil {
		turnErr = err
		return "", nil, "", calls, "", turnErr
	}
	lastOutput = state.lastOutput
	stopReason = state.stopReason
	childPark := state.childPark
	if finalGate != nil && finalGate.tripped() {
		if isSyntheticSubagentOutput(lastOutput) {
			lastOutput = nil
		} else if lastOutput != nil {
			stopReason = ""
		}
	}
	// A runner that ends its iteration cleanly on a cancelled context
	// rather than yielding the error would otherwise hand back a
	// truncated result with nothing saying so. The label is the whole
	// point of the cap, so it does not depend on which of the two the
	// runner does.
	if parkRefused, parkErr, parked := handleChildConfirmationParks(childCtx, toolCtx, parentService, innerAppName, innerUserID, subagentSessionID, name, childPark); parked {
		return "", nil, "", calls, parkRefused, parkErr
	}
	if stopReason == "" && opts.Budgets.MaxWallclock > 0 &&
		errors.Is(runCtx.Err(), context.DeadlineExceeded) && childCtx.Err() == nil {
		stopReason = fmt.Sprintf("wall-clock budget of %s", opts.Budgets.MaxWallclock)
	}
	return sb.String(), lastOutput, stopReason, calls, "", nil
}

// billSubagentTurn records one delegated subagent turn's spend.
// Billing to parentTracker goes through settlers.AppendSideUsage (which uses
// AppendSideUsageDeferred + atomic ancestor preflight settlement and invokes
// tracker observers only after releasing ancestor preflight mutexes) so
// totals, cost ceilings, the spend ledger, and totals-only usage-update frames
// include the turn while the parent's Last(), context window, compaction tier,
// and pending #975 estimate stay anchored on the parent conversation (#1203).
// When innerTracker is a distinct tracker belonging to the subagent itself, it
// records a normal turn via AppendUsage for the subagent's own context-fill
// accounting.
func billSubagentTurn(
	parentTracker, innerTracker *usage.Tracker,
	settlers *SideUsageSettler,
	model string,
	u usage.TurnUsage,
	p usage.Pricing,
) {
	if model == "" {
		return
	}
	if parentTracker != nil {
		settlers.AppendSideUsage(parentTracker, model, u, p)
	}
	if innerTracker != nil && innerTracker != parentTracker {
		if parentTracker == nil {
			settlers.AppendUsage(innerTracker, model, u, p)
		} else {
			innerTracker.AppendUsage(model, u, p)
		}
	}
}

type subagentCostBook struct {
	mu          sync.Mutex
	price       usage.Pricing
	spentUSD    float64
	reservedUSD float64
}

func (b *subagentCostBook) addSpent(delta float64) float64 {
	b.mu.Lock()
	b.spentUSD += delta
	spent := b.spentUSD
	b.mu.Unlock()
	return spent
}

func attachSubagentCostPreflight(
	runCtx context.Context,
	opts SubagentOptions,
	innerModelName string,
	book *subagentCostBook,
	history *requestUsageHistory,
	finalGate *subagentFinalReportGate,
) context.Context {
	return withCostPreflight(runCtx, func(call preflightCall) (preflightRelease, error) {
		reqModel, reqPrice, reqHistory := innerModelName, book.price, history
		if call.owner != opts.Inner.preflightOwner {
			reqHistory = nil
			if call.req != nil && call.req.Model != "" {
				reqModel = call.req.Model
			} else if call.model != "" {
				reqModel = call.model
			}
			reqPrice = opts.Inner.priceOn(call.backend, reqModel)
		}
		if reqPrice.Unpriced {
			backend := opts.Inner.BillingBackend()
			if reqHistory == nil {
				backend = call.backend
			}
			opts.Inner.warnUnpricedOnce(reqModel, backend)
			return nil, nil
		}
		inputCost, err := estimateInputCost(call.req, reqModel, nil, reqHistory, reqPrice)
		if err != nil {
			return nil, err
		}
		book.mu.Lock()
		projected := book.spentUSD + book.reservedUSD + inputCost
		if projected >= opts.Budgets.MaxCostUSD && (finalGate == nil || !finalGate.inFinalReport()) {
			spent := book.spentUSD
			book.mu.Unlock()
			return nil, &costPreflightError{reason: fmt.Sprintf(
				"cost budget of $%.4f would be exceeded: $%.4f spent plus estimated input cost $%.4f is $%.4f; request refused before it was sent",
				opts.Budgets.MaxCostUSD, spent, inputCost, projected,
			)}
		}
		book.reservedUSD += inputCost
		book.mu.Unlock()
		var once sync.Once
		return func(bool) {
			once.Do(func() {
				book.mu.Lock()
				book.reservedUSD -= inputCost
				if book.reservedUSD < 0 {
					book.reservedUSD = 0
				}
				book.mu.Unlock()
			})
		}, nil
	})
}

type childConfirmationPark struct {
	interruptID string
	hint        string
	payload     any
}

const bubbledChildInterruptKey = "child_interrupt_id"

func resolveSubagentPlugins(opts SubagentOptions) []*plugin.Plugin {
	if opts.PluginConfig != nil && len(opts.PluginConfig.Plugins) > 0 {
		return opts.PluginConfig.Plugins
	}
	if opts.Inner != nil {
		return opts.Inner.Plugins()
	}
	return nil
}

func resolveSubagentRunFn(r *runner.Runner, opts SubagentOptions, parentSessionID, name string) RunnerRunFunc {
	var wrap SubRunWrapper
	if opts.PluginConfig != nil {
		wrap = opts.PluginConfig.SubRunWrapper
	}
	if wrap == nil && opts.Inner != nil {
		wrap = opts.Inner.SubRunWrapper()
	}
	if wrap == nil {
		return r.Run
	}
	return wrap(parentSessionID, name, r.Run)
}

func buildSubagentTurnMessage(
	ctx context.Context,
	toolCtx adkagent.Context,
	parentService session.Service,
	appName, userID, parentSessionID, subagentSessionID, name, reqText string,
) (*genai.Content, string, error) {
	if toolCtx != nil {
		if c := toolCtx.ToolConfirmation(); c != nil {
			// Distinguish confirmations bound to a bubbled child interrupt
			// (which carry child_interrupt_id on the parent's confirmation
			// request) from parent-direct confirmations (for example when an
			// exact tools.policies override marks the subagent itself as
			// mutating before any child session exists). Confirmations with
			// no stored child interrupt metadata are intentionally NOT routed
			// to child-park resume so a parent-direct approval starts the
			// child turn normally and an unbound confirmation can never
			// guess or match an unrelated child interrupt.
			expectedID, err := bubbledChildInterruptID(ctx, toolCtx, parentService, appName, userID, parentSessionID)
			if err != nil {
				return nil, "", fmt.Errorf("subagent %q: %w", name, err)
			}
			if expectedID != "" {
				return buildChildConfirmationResumeMessage(ctx, parentService, appName, userID, subagentSessionID, name, expectedID, c)
			}
			if !c.Confirmed {
				return nil, fmt.Sprintf("subagent %q delegation was rejected by operator confirmation and was not started", name), nil
			}
		}
	}
	return genai.NewContentFromText(reqText, genai.RoleUser), "", nil
}

func buildChildConfirmationResumeMessage(
	ctx context.Context,
	svc session.Service,
	appName, userID, subagentSessionID, name, expectedID string,
	c *toolconfirmation.ToolConfirmation,
) (*genai.Content, string, error) {
	if svc == nil {
		return nil, "", fmt.Errorf("subagent %q: cannot resume confirmation without session service", name)
	}
	resp, err := svc.Get(ctx, &session.GetRequest{
		AppName:   appName,
		UserID:    userID,
		SessionID: subagentSessionID,
	})
	if err != nil {
		return nil, "", fmt.Errorf("subagent %q: load child session %s for confirmation resume: %w", name, subagentSessionID, err)
	}
	if resp == nil || resp.Session == nil {
		return nil, "", fmt.Errorf("subagent %q: child session %s not found for confirmation resume", name, subagentSessionID)
	}
	var approvalParks []eventlog.ParkedCall
	for _, park := range eventlog.ScanPendingParks(resp.Session.Events()) {
		if park.Awaiting != eventlog.AwaitingApproval || park.InterruptID == "" {
			continue
		}
		approvalParks = append(approvalParks, park)
		if park.InterruptID == expectedID {
			fr := genai.NewPartFromFunctionResponse(toolconfirmation.FunctionCallName, map[string]any{
				"confirmed": c.Confirmed,
				"payload":   c.Payload,
			})
			fr.FunctionResponse.ID = park.InterruptID
			return &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{fr}}, "", nil
		}
	}
	if len(approvalParks) > 0 {
		hints := make([]string, 0, len(approvalParks))
		for _, p := range approvalParks {
			hints = append(hints, p.Message)
		}
		return nil, fmt.Sprintf("subagent %q refused stale approval verdict for interrupt %s (already resolved or changed); open child approval park(s) in session %s require fresh review: %s",
			name, expectedID, subagentSessionID, strings.Join(hints, "; ")), nil
	}
	return nil, fmt.Sprintf("subagent %q confirmation for session %s has no open approval park (verdict is stale and was not replayed)", name, subagentSessionID), nil
}

func bubbledChildInterruptID(
	ctx context.Context,
	toolCtx adkagent.Context,
	parentService session.Service,
	fallbackApp, fallbackUser, fallbackParentSID string,
) (string, error) {
	if toolCtx == nil || toolCtx.FunctionCallID() == "" || parentService == nil {
		return "", nil
	}
	appName := toolCtx.AppName()
	if appName == "" {
		appName = fallbackApp
	}
	userID := toolCtx.UserID()
	if userID == "" {
		userID = fallbackUser
	}
	parentSID := toolCtx.SessionID()
	if parentSID == "" {
		parentSID = fallbackParentSID
	}
	if appName == "" || userID == "" || parentSID == "" {
		return "", nil
	}
	// ADK's toolContextWrapper.Session() is unsupported and returns nil, so
	// read the parent session through parentService to inspect the persisted
	// adk_request_confirmation event for this FunctionCallID.
	resp, err := parentService.Get(ctx, &session.GetRequest{
		AppName:   appName,
		UserID:    userID,
		SessionID: parentSID,
	})
	if err != nil {
		if eventlog.IsSessionNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("load parent session %s to inspect confirmation metadata: %w", parentSID, err)
	}
	if resp == nil || resp.Session == nil {
		return "", nil
	}
	parentCallID := toolCtx.FunctionCallID()
	var events []*session.Event
	for ev := range resp.Session.Events().All() {
		events = append(events, ev)
	}
	answeredIDs, confIdx := latestAnsweredConfirmationIDs(events)
	if len(answeredIDs) == 0 {
		return "", nil
	}
	agentName := toolCtx.AgentName()
	for i := confIdx - 1; i >= 0; i-- {
		ev := events[i]
		if ev == nil || ev.Content == nil {
			continue
		}
		if agentName != "" && ev.Author != agentName {
			continue
		}
		for _, p := range ev.Content.Parts {
			if p == nil || p.FunctionCall == nil || p.FunctionCall.Name != toolconfirmation.FunctionCallName {
				continue
			}
			if !answeredIDs[p.FunctionCall.ID] {
				continue
			}
			d := approval.DescribeConfirmation(p.FunctionCall.Args)
			if d.CallID != parentCallID {
				continue
			}
			cid, _ := d.Request[bubbledChildInterruptKey].(string)
			return cid, nil
		}
	}
	return "", nil
}

// latestAnsweredConfirmationIDs mirrors ADK's RequestConfirmationRequestProcessor
// by locating the most recent user-authored event and collecting the
// adk_request_confirmation function-response IDs answered in this turn.
func latestAnsweredConfirmationIDs(events []*session.Event) (map[string]bool, int) {
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if ev == nil || ev.Author != "user" {
			continue
		}
		if ev.Content == nil {
			return nil, -1
		}
		var ids map[string]bool
		for _, p := range ev.Content.Parts {
			if p == nil || p.FunctionResponse == nil {
				continue
			}
			if p.FunctionResponse.Name == toolconfirmation.FunctionCallName && p.FunctionResponse.ID != "" {
				if ids == nil {
					ids = make(map[string]bool)
				}
				ids[p.FunctionResponse.ID] = true
			}
		}
		return ids, i
	}
	return nil, -1
}

func attachChildInterruptID(payload any, childInterruptID string) any {
	if childInterruptID == "" {
		return payload
	}
	if m, ok := payload.(map[string]any); ok {
		cloned := maps.Clone(m)
		if cloned == nil {
			cloned = make(map[string]any, 1)
		}
		cloned[bubbledChildInterruptKey] = childInterruptID
		return cloned
	}
	return map[string]any{
		bubbledChildInterruptKey: childInterruptID,
		"request":                payload,
	}
}

func extractChildConfirmationPark(ev *session.Event) *childConfirmationPark {
	if ev == nil || ev.Content == nil || len(ev.LongRunningToolIDs) == 0 {
		return nil
	}
	lr := make(map[string]bool, len(ev.LongRunningToolIDs))
	for _, id := range ev.LongRunningToolIDs {
		lr[id] = true
	}
	for _, p := range ev.Content.Parts {
		if p == nil || p.FunctionCall == nil || p.FunctionCall.Name != toolconfirmation.FunctionCallName {
			continue
		}
		if p.FunctionCall.ID != "" && !lr[p.FunctionCall.ID] {
			continue
		}
		d := approval.DescribeConfirmation(p.FunctionCall.Args)
		hint := d.Hint
		if hint == "" {
			hint = d.Summary()
		}
		var payload any
		if d.Request != nil {
			payload = d.Request
		} else {
			payload = p.FunctionCall.Args
		}
		return &childConfirmationPark{interruptID: p.FunctionCall.ID, hint: hint, payload: payload}
	}
	return nil
}

func handleChildConfirmationParks(
	ctx context.Context,
	toolCtx adkagent.Context,
	svc session.Service,
	appName, userID, subagentSessionID, name string,
	eventPark *childConfirmationPark,
) (string, error, bool) {
	parks := collectChildApprovalParks(ctx, svc, appName, userID, subagentSessionID, eventPark)
	if len(parks) == 0 {
		return "", nil, false
	}
	// ADK v2.6.0's RequestConfirmationRequestProcessor yields the resumed
	// tool response event directly in preprocess without calling
	// generateRequestConfirmationEvent, so calling toolCtx.RequestConfirmation
	// on a resumed tool pass would silently drop the parent confirmation event
	// while setting SkipSummarization=true. Instead, report the open child
	// session park(s) explicitly so the parent stops and /parks surfaces the
	// child session directly.
	if toolCtx.ToolConfirmation() != nil {
		hints := make([]string, 0, len(parks))
		for _, p := range parks {
			hints = append(hints, p.hint)
		}
		return fmt.Sprintf("subagent %q has %d follow-up mutating call(s) parked awaiting operator approval in session %s (%s); the mutating call(s) have NOT been made — report the pending approval and stop without retrying",
			name, len(parks), subagentSessionID, strings.Join(hints, "; ")), nil, true
	}
	primary := parks[0]
	hint := primary.hint
	if len(parks) > 1 {
		hint = fmt.Sprintf("%s (+%d additional parked call(s) in subagent session %s)", hint, len(parks)-1, subagentSessionID)
	}
	payload := attachChildInterruptID(primary.payload, primary.interruptID)
	if err := toolCtx.RequestConfirmation(hint, payload); err != nil {
		return "", fmt.Errorf("subagent %q: bubble confirmation park: %w", name, err), true
	}
	return fmt.Sprintf("subagent %q parked awaiting operator approval: %s (the mutating call has NOT been made; finish read-only work and wait for operator decision)", name, hint), nil, true
}

func collectChildApprovalParks(
	ctx context.Context,
	svc session.Service,
	appName, userID, subagentSessionID string,
	eventPark *childConfirmationPark,
) []childConfirmationPark {
	if svc != nil {
		if resp, err := svc.Get(ctx, &session.GetRequest{
			AppName:   appName,
			UserID:    userID,
			SessionID: subagentSessionID,
		}); err == nil && resp != nil && resp.Session != nil {
			var out []childConfirmationPark
			for _, p := range eventlog.ScanPendingParks(resp.Session.Events()) {
				if p.Awaiting != eventlog.AwaitingApproval {
					continue
				}
				hint := p.Message
				if hint == "" {
					hint = approval.CallKey(p.ProposedTool, p.ProposedArgs)
				}
				out = append(out, childConfirmationPark{interruptID: p.InterruptID, hint: hint, payload: p.Payload})
			}
			if len(out) > 0 {
				return out
			}
		}
	}
	if eventPark != nil {
		return []childConfirmationPark{*eventPark}
	}
	return nil
}

// subagentPartial labels a delegation that a budget cut short, so the
// parent's model knows the text in its hands is unfinished and what to
// do about it.
//
// The wording carries a guidance clause for the same reason
// spawn_agent's stop_reason does (#710): the reader is a language model,
// and a bare label two lines down does not steer it. The prefix goes
// FIRST — a model reading a long result skims the head, and the fact
// that the work is incomplete changes how it should read everything
// after it.
func subagentPartial(text, name, reason string) string {
	header := fmt.Sprintf("[partial result: subagent %q hit its %s and was stopped. "+
		"Treat what follows as unfinished: check it against what you asked for, and either "+
		"re-delegate the remaining part with specifics or finish it yourself.]", name, reason)
	if strings.TrimSpace(text) == "" {
		// Nothing was produced at all. Saying so plainly beats handing
		// back a header describing content that isn't there.
		return header + "\n\nThe subagent produced no output before it was stopped."
	}
	return header + "\n\n" + text
}

// collectFinalText walks one event's content and appends any final
// (non-partial) text parts to sb. We deliberately ignore partial
// text streams to avoid double-counting tokens — ADK emits both
// streaming partials and a consolidated TurnComplete event.
func collectFinalText(sb *strings.Builder, ev *session.Event) {
	if ev == nil || ev.Content == nil || ev.Partial {
		return
	}
	for _, p := range ev.Content.Parts {
		if p == nil || p.Text == "" {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(p.Text)
	}
}

// AgentName returns the configured agent name (the WithName value)
// stored on construction. Used by NewSubagentTool to derive a
// default tool name.
func (a *Agent) AgentName() string {
	if a == nil {
		return ""
	}
	return a.agentName
}

// firstNonEmpty returns the first non-empty string from its
// arguments. Used in NewSubagentTool to pick parent-supplied
// session info over the subagent's own when WithSubagents wires
// the override.
func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// subagentInvocationID returns a per-invocation unique component for
// the derived subagent session ID. It prefers ADK's FunctionCallID
// (stable, ties the derived row to the triggering tool call for audit)
// and falls back to a fresh UUID when that's empty — some non-Gemini
// or synthetic invocation paths don't populate it, and an empty
// component would collapse concurrent invocations back onto one shared
// row (#364).
func subagentInvocationID(functionCallID string) string {
	if id := strings.TrimSpace(functionCallID); id != "" {
		return id
	}
	return uuid.NewString()
}

func hasFinishTaskCall(ev *session.Event) bool {
	if ev == nil || ev.Content == nil {
		return false
	}
	for _, p := range ev.Content.Parts {
		if p == nil || p.FunctionCall == nil || p.FunctionCall.Name != FinishTaskToolName {
			continue
		}
		if res, ok := p.FunctionCall.Args["result"].(string); ok && (Stalled(res) || Refused(res)) {
			continue
		}
		return true
	}
	return false
}

func isSyntheticSubagentOutput(output any) bool {
	if output == nil {
		return false
	}
	if s, ok := output.(string); ok {
		return Stalled(s) || Refused(s)
	}
	if m, ok := output.(map[string]any); ok {
		if s, ok := m["result"].(string); ok {
			return Stalled(s) || Refused(s)
		}
	}
	return false
}

func hasRefusedText(ev *session.Event) bool {
	if ev == nil || ev.Content == nil {
		return false
	}
	for _, p := range ev.Content.Parts {
		if p != nil && Refused(p.Text) {
			return true
		}
	}
	return false
}

type subagentFinalReportGate struct {
	parent              CallGate
	targetName          string
	targetSessionID     string
	allowFinal          bool
	mu                  sync.Mutex
	reason              string
	granted             bool
	active              bool
	forbidDone          bool
	lastRefusedByParent bool
}

var _ ContextCallGate = (*subagentFinalReportGate)(nil)

func (g *subagentFinalReportGate) matches(ctx adkagent.Context, agentName string) bool {
	if ctx != nil && g.targetSessionID != "" && ctx.SessionID() != "" && ctx.SessionID() != g.targetSessionID {
		return false
	}
	if g.targetName != "" && agentName != "" && agentName != g.targetName {
		return false
	}
	return true
}

func (g *subagentFinalReportGate) Allow(agentName string) error {
	return g.allow(nil, agentName)
}

func (g *subagentFinalReportGate) AllowContext(ctx adkagent.Context) error {
	name := ""
	if ctx != nil {
		name = ctx.AgentName()
	}
	return g.allow(ctx, name)
}

func (g *subagentFinalReportGate) allow(ctx adkagent.Context, agentName string) error {
	if g.parent != nil {
		if err := callGateAllow(g.parent, ctx, agentName); err != nil {
			if g.matches(ctx, agentName) {
				g.mu.Lock()
				g.lastRefusedByParent = true
				g.mu.Unlock()
			}
			return err
		}
	}
	if !g.matches(ctx, agentName) {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lastRefusedByParent = false
	if g.reason != "" {
		return errors.New(g.reason)
	}
	return nil
}

func (g *subagentFinalReportGate) AllowFinalReport(agentName string) bool {
	return g.allowFinalReport(nil, agentName)
}

func (g *subagentFinalReportGate) AllowFinalReportContext(ctx adkagent.Context) bool {
	name := ""
	if ctx != nil {
		name = ctx.AgentName()
	}
	return g.allowFinalReport(ctx, name)
}

func (g *subagentFinalReportGate) allowFinalReport(ctx adkagent.Context, agentName string) bool {
	if !g.matches(ctx, agentName) {
		return callGateAllowFinalReport(g.parent, ctx, agentName)
	}
	g.mu.Lock()
	if g.lastRefusedByParent {
		g.mu.Unlock()
		return callGateAllowFinalReport(g.parent, ctx, agentName)
	}
	if g.reason != "" {
		if g.allowFinal && !g.granted {
			g.granted = true
			g.active = true
			g.mu.Unlock()
			return true
		}
		g.mu.Unlock()
		return false
	}
	g.mu.Unlock()
	return callGateAllowFinalReport(g.parent, ctx, agentName)
}

func (g *subagentFinalReportGate) PrepareFinalReportContext(ctx adkagent.Context, taskMode bool, req *adkmodel.LLMRequest, reason string) {
	name := ""
	if ctx != nil {
		name = ctx.AgentName()
	}
	delegate := !g.matches(ctx, name)
	if !delegate {
		g.mu.Lock()
		delegate = g.lastRefusedByParent || g.reason == ""
		g.mu.Unlock()
	}
	if delegate {
		callGatePrepareFinalReport(g.parent, ctx, name, taskMode, req, reason)
		return
	}
	if taskMode {
		stripToFinalReport(req, reason)
		return
	}
	stripToChatFinalReport(req, reason)
}

func (g *subagentFinalReportGate) trip(reason string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.allowFinal || g.reason != "" {
		return false
	}
	g.reason = reason
	return true
}

func (g *subagentFinalReportGate) forbidFurtherCalls(reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reason == "" {
		g.reason = reason
	}
	g.granted = true
	g.active = false
	g.forbidDone = true
}

func (g *subagentFinalReportGate) forbidOccurred() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.forbidDone
}

func (g *subagentFinalReportGate) tripReason() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reason
}

func (g *subagentFinalReportGate) tripped() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reason != ""
}

func (g *subagentFinalReportGate) inFinalReport() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}

func (g *subagentFinalReportGate) pendingFinalReport() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reason != "" && g.allowFinal && !g.granted && !g.forbidDone
}
