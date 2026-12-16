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

package compose

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	adkmodel "google.golang.org/adk/v2/model"
	adktool "google.golang.org/adk/v2/tool"

	"github.com/go-steer/core-agent/v3/internal/effects"
	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/approval"
	"github.com/go-steer/core-agent/v3/pkg/attach"
	"github.com/go-steer/core-agent/v3/pkg/attachadapter"
	"github.com/go-steer/core-agent/v3/pkg/auth"
	"github.com/go-steer/core-agent/v3/pkg/childenv"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/instruction"
	"github.com/go-steer/core-agent/v3/pkg/mcp"
	"github.com/go-steer/core-agent/v3/pkg/memory"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/runner"
	"github.com/go-steer/core-agent/v3/pkg/skills"
	"github.com/go-steer/core-agent/v3/pkg/tools"
	"github.com/go-steer/core-agent/v3/pkg/usage"
	"github.com/go-steer/core-agent/v3/pkg/watchdog"
)

// BuildMultiSessionAuthn translates the operator's
// attach.multi_session config block into the pkg/auth Authenticator
// that the attach listener consults per-request. Returns:
//
//   - authn: the resolved Authenticator (or nil for single-user mode)
//   - fallback: the Caller stamped on requests that don't authenticate
//     (used by the host's caller middleware as the no-cred default)
//   - err: a fatal startup error if the config is internally
//     inconsistent OR a referenced file can't be loaded
//
// In single-user mode (multi_session.enabled = false), returns
// (nil, zero-Caller, nil) — the attach server defaults its own
// AnonymousAuth and the wiring is a no-op.
//
// A config with auth.token_identity needs the attach token, which
// lives outside the config: use BuildMultiSessionAuthnWithToken.
func BuildMultiSessionAuthn(cfg config.MultiSessionConfig) (auth.Authenticator, auth.Caller, error) {
	return BuildMultiSessionAuthnWithToken(cfg, "")
}

// BuildMultiSessionAuthnWithToken is BuildMultiSessionAuthn for a host
// that holds the daemon's attach token (--attach-token or
// --attach-token-file): with auth.token_identity set, the token becomes
// the bearer table's one row, authenticating as that identity (#1483).
// attachToken is ignored otherwise.
func BuildMultiSessionAuthnWithToken(cfg config.MultiSessionConfig, attachToken string) (auth.Authenticator, auth.Caller, error) {
	// Default Caller comes from the config knob (resolved to "anon"
	// when unset to match the design doc's documented default). Used
	// for the legacy / single-user path AND as the AllowAnonymous
	// fallback when multi-session is on.
	defaultCaller := auth.Caller{Identity: cfg.DefaultIdentity}
	if defaultCaller.Identity == "" {
		defaultCaller = auth.Anonymous
	}

	if !cfg.Enabled {
		return nil, defaultCaller, nil
	}
	if cfg.ProxyUnprovisioned && len(cfg.ProxyIdentities) == 0 {
		return nil, defaultCaller, errors.New("proxy_unprovisioned requires proxy_identities")
	}

	switch cfg.Auth.Kind {
	case "", config.MultiSessionAuthKindBearerTable:
		if cfg.Auth.TokenIdentity != "" {
			authn, err := buildTokenIdentityAuthn(cfg, attachToken)
			if err != nil {
				return nil, defaultCaller, err
			}
			return authn, defaultCaller, nil
		}
		authn, err := buildBearerTableAuthn(cfg, os.Stderr)
		if err != nil {
			return nil, defaultCaller, err
		}
		return authn, defaultCaller, nil
	default:
		// Validation in config.Validate() should catch this earlier;
		// guard anyway so a corrupted call path produces a clear error
		// instead of a silent fallback.
		return nil, defaultCaller, fmt.Errorf("unsupported auth.kind %q (only %q is shipped in this version)", cfg.Auth.Kind, config.MultiSessionAuthKindBearerTable)
	}
}

// buildBearerTableAuthn loads the bearer table and builds its
// Authenticator, writing the plaintext-token warning to warn when any
// row still stores its token in the clear (#1213).
func buildBearerTableAuthn(cfg config.MultiSessionConfig, warn io.Writer) (auth.Authenticator, error) {
	// The instruction loader refuses withheld files; registering here
	// covers a host that never calls permissions.FromConfig (#1201).
	// The gate half needs the host's gate: FromConfig does it, and a
	// host using permissions.New must call ProtectCredentialFiles.
	childenv.WithholdFiles(cfg.Auth.TableFile)
	users, err := auth.LoadUsersFile(cfg.Auth.TableFile)
	if err != nil {
		return nil, fmt.Errorf("load users file: %w", err)
	}
	if w := PlaintextTokenWarning(cfg.Auth.TableFile, users.PlaintextIdentities()); w != "" {
		fmt.Fprintln(warn, w)
	}
	authn := auth.NewBearerTokenAuth(users.Users, cfg.AdminIdentities, cfg.ProxyIdentities)
	if cfg.ProxyUnprovisioned {
		authn = authn.WithUnprovisionedProxyCallers()
	}
	return authn, nil
}

// buildTokenIdentityAuthn builds the one-row bearer table
// auth.token_identity asks for: the attach token, as its SHA-256, mapped
// to that identity. Without a token there is nothing to authenticate
// with, and serving multi-session with no credential at all is the
// silent-and-permissive failure this builder exists to refuse.
func buildTokenIdentityAuthn(cfg config.MultiSessionConfig, attachToken string) (auth.Authenticator, error) {
	if !auth.IsValidCallerIdentity(cfg.Auth.TokenIdentity) {
		return nil, fmt.Errorf("auth.token_identity %q must not contain whitespace or control characters", cfg.Auth.TokenIdentity)
	}
	if attachToken == "" {
		return nil, fmt.Errorf("auth.token_identity %q needs the attach token (--attach-token or --attach-token-file)", cfg.Auth.TokenIdentity)
	}
	if cfg.Auth.TableFile != "" {
		return nil, fmt.Errorf("auth.token_identity and auth.table_file are mutually exclusive")
	}
	users := []auth.User{{Identity: cfg.Auth.TokenIdentity, TokenSHA256: auth.HashToken(attachToken)}}
	authn := auth.NewBearerTokenAuth(users, cfg.AdminIdentities, cfg.ProxyIdentities)
	if cfg.ProxyUnprovisioned || len(cfg.ProxyIdentities) > 0 {
		authn = authn.WithUnprovisionedProxyCallers()
	}
	return authn, nil
}

// PlaintextTokenWarning returns the startup warning for a bearer table
// whose rows for identities still store a plaintext "token", or "" when
// there are none. It names identities, never a token: the warning goes
// to the daemon log, which is the last place a credential belongs.
func PlaintextTokenWarning(path string, identities []string) string {
	if len(identities) == 0 {
		return ""
	}
	return fmt.Sprintf(`core-agent: warning: users file %s stores a plaintext bearer token for: %s. `+
		`Anyone who can read the file, including the agent's bash when it runs as this daemon's user, can authenticate with what it finds there. `+
		`Replace each "token" with "token_sha256": printf '%%s' "$TOKEN" | core-agent auth hash-token (#1213)`,
		path, strings.Join(identities, ", "))
}

// SessionFactoryDeps bundles the daemon-wide configuration the
// per-session SessionFactory closure needs to capture. Constructed
// once at daemon startup; the resulting factory builds fresh
// *agent.Agent values for each POST /sessions request.
//
// Substrate + config-only operator features are wired per-session:
// tools, eventlog, per-session sub-gate, per-caller instruction
// overlay, per-session prompter, plus Compactor / Checkpointer /
// CostCeiling (these are pure config, so per-session reconstruction
// is trivial and the alternative was /compact and /done erroring on
// every session-created agent). Background subagents are wired
// per-session too since #637 (see SessionBackground), the
// behavioral watchdog since #665 (see WatchdogMode — every mode on the
// ladder, alerts routed to the daemon log), and agentic_* tool wrappers
// plus the MCP digest LLM fallback since #1362 (resolved per turn via
// agent.FromContext on the turn context). Features that need
// per-session scoping decisions the daemon doesn't yet make (MCP
// custom auth) remain deferred — sessions created via POST /sessions
// see the substrate without them.
type SessionFactoryDeps struct {
	// DaemonCtx is the daemon's lifetime context — every per-session
	// wake loop spawned by the factory uses it as the cancellation
	// signal so SIGTERM / Ctrl-C ends them cleanly. Required.
	DaemonCtx context.Context

	// WakeLoops, when non-nil, is the join point for the wake loops
	// this factory starts: cancelling DaemonCtx only *signals* them,
	// and a signalled loop can still be mid-query against the
	// eventlog. A caller that tears down what those loops read —
	// closing the eventlog handle at daemon shutdown, or in a test —
	// should cancel, then WaitFor, then tear down (#751).
	//
	// Optional: nil means "no join point", the pre-#751 behavior.
	WakeLoops *WakeLoopGroup

	// LoopHealth, when non-nil, is the daemon's registry of live wake
	// loops, read by the aggregate `wake_loops` check on GET /healthz
	// (#978). The factory registers each loop it starts and deregisters
	// it when the loop returns, so an evicted session stops counting.
	//
	// Optional: nil means the loops keep no health state, which is the
	// right answer for a test or an embedding host with no probe.
	LoopHealth *runner.LoopHealthSet

	Model adkmodel.LLM
	// TitleModel is the cheap-tier model each session names itself
	// with (#808). Optional: nil means sessions fall back to a title
	// derived from the head of their first prompt, with no LLM call.
	// Multi-session daemons are where titles earn their keep — this is
	// the deployment whose picker has more than one row in it.
	TitleModel   adkmodel.LLM
	Template     *permissions.Gate
	BuiltinTools []adktool.Tool
	Toolsets     []adktool.Toolset
	// Subagents are the declarative subagents (config `subagents[]`,
	// built once at startup) exposed to every session as SYNCHRONOUS
	// tools the model can call by name — the door
	// agent.WithSubagents opens. Optional; nil leaves sessions with
	// the asynchronous door alone.
	//
	// They are shared, not rebuilt per session, and both halves of
	// that matter (#741):
	//
	//   - Shared, because a rooted subagent stands up its OWN MCP
	//     servers. Rebuilding one per session would multiply server
	//     processes by session count, which is why this looked like an
	//     architectural change rather than a wiring gap.
	//   - Safe to share, because nothing session-shaped is baked into
	//     the inner agent. agent.New resolves each subagent into a tool
	//     AFTER every option below has settled, so the wrapper captures
	//     THIS session's gate, session triple, eventlog service and
	//     usage tracker. Two sessions get two wrappers over one inner
	//     agent.
	//   - The inner agent's own tools were resolved at startup against
	//     the daemon template gate, and stay correct for the same
	//     reason the asynchronous door does: NewSubagentTool drives the
	//     inner ADK runner directly rather than through *Agent.Run, so
	//     the session-gate stamp agent.Run put on the parent's turn
	//     context is still the one resolveSessionGate reads (#825).
	Subagents      []*agent.Agent
	MemoryRouter   *memory.Router
	MemorySettings agent.MemorySettings
	EventlogHandle *eventlog.Handle
	// DailySpend is the shared daemon-wide rolling 24-hour spend ledger
	// wired onto every created and resumed session (#1275). Optional:
	// when left nil, BuildSessionFactory, BuildSessionResumer, direct
	// ReproduceAgent calls, and AutoContinueBootScan share a process-wide
	// default ledger keyed by (EventlogHandle.Spend, app).
	DailySpend    *DailySpendLedger
	PricingRate   usage.Pricing
	ProjectRoot   string
	UserRoot      string
	HomeAgentsDir string
	AgentsDir     string
	UsersDir      string
	// ContentRoots are operator-declared external directories trusted as
	// additional instruction/skill scopes (config content_roots +
	// --agents-content-dir), already resolved to absolute paths. Threaded
	// into every per-session and attach-provider loader call so multi-
	// session sessions see the same external content the daemon-wide
	// startup load did. Empty = no external scopes (default). See
	// docs/archive/external-content-root-design.md.
	ContentRoots []string
	// EnvInterp is the ${env:VAR} interpolator wired from the daemon's
	// env manifest (see pkg/agentenv, #322). May be nil when the
	// bundle doesn't ship an env.yaml / env.json — loaders treat nil
	// as "no interpolation."
	EnvInterp func(string) string
	Registry  *attach.SessionRegistry
	// Cfg + MCPServers feed the read-only AttachXProvider closures
	// (memory / skills / mcp / pricing) so the per-session /memory,
	// /skills, /mcp, /pricing slash commands return real data
	// instead of "no servers configured" for on-demand sessions.
	Cfg        *config.Config
	MCPServers []*mcp.Server
	// ACLStore is the persistent ACL backing for session-resume
	// (Phase 2 of docs/archive/session-resume-design.md). The factory
	// writes through it via RegisterOwned at session-creation time
	// (handled by the registry, not directly); the resumer reads
	// from it on Lookup miss to reconstruct evicted sessions. Nil
	// disables resume — the registry behaves as pre-v2.5.
	ACLStore attach.SessionACLStore
	// AutoContinueEnabled + AutoContinueFreshness switch on opt-in
	// continuation of restart-interrupted turns on the lazy-resume
	// path (#539, docs/archive/auto-continue-design.md). Freshness 0 means
	// "no window" (always continue); the daemon parses and validates
	// the config strings so these are ready-to-use values here.
	// Requires EventlogHandle — with no durable eventlog there is
	// nothing to detect against.
	AutoContinueEnabled   bool
	AutoContinueFreshness time.Duration
	// IsReadOnly classifies whether a tool name is read-only or mutating
	// when scanning interrupted tails for ambiguous mutating effects (#1405).
	IsReadOnly effects.ReadOnlyPredicate
	// SubAgentNames marks tool/author names belonging to delegated subagents
	// when scanning interrupted tails for dangling calls (#1405).
	SubAgentNames map[string]bool
	// LeaseLost, when non-nil, closes when this process loses the fleet
	// scheduling lease; AutoContinueBootScan and AutoContinueRetryLoop stop
	// immediately when it fires (#1405).
	LeaseLost <-chan struct{}
	// AutoContinueDeferInject suppresses ReproduceAgent's inline
	// continuation inject on the resumed path. Set per-call by the
	// resumer from a context marker (withDeferAutoContinueInject) when
	// the boot scan drives the resume: the scan then owns the
	// classify+inject step itself so it can observe the outcome
	// (injected vs. run-lock-held-elsewhere) and keep the boot-log
	// attempt accounting honest (#575). The lazy-touch resume path
	// leaves this false and injects inline as before.
	AutoContinueDeferInject bool
	// NoCompact mirrors the --no-compact CLI flag. When false (the
	// default), ReproduceAgent wires WithCompactor so /compact works
	// against session-created agents; when true the option is skipped,
	// so the disable flag applies uniformly to the main agent AND every
	// session-created agent under it.
	NoCompact bool

	// CheckpointMode is the resolved task-boundary-checkpoint posture
	// for every session this factory creates — one of
	// config.CheckpointModeModel / CheckpointModeOperator /
	// CheckpointModeOff. Empty is Model, which is both the substrate
	// default and the behavior a caller that predates this field
	// already had.
	//
	// It travels here for the same reason WatchdogMode does: a
	// multi-session daemon is the paradigm long-lived deployment, and
	// #905 is a long-lived-deployment failure. Resolving the posture
	// for the primary session and leaving every POST /sessions agent on
	// the default would put mark_task_done back in front of exactly the
	// tenants the setting exists to protect.
	CheckpointMode string

	// WatchdogMode is the resolved behavioral-watchdog posture for
	// every session this factory creates — one of config.WatchdogOff /
	// WatchdogWarn / WatchdogFeedback / WatchdogEnforce. Empty is Off so a
	// caller that predates this field keeps its old behavior (no
	// watchdog on session-created agents).
	//
	// A multi-session daemon is the paradigm unattended deployment, so
	// leaving its POST /sessions agents un-watchdogged made the #642
	// safe-default hollow: the primary session halted on a runaway and
	// every tenant session kept looping. Alerts go to daemon stderr —
	// per-tenant alert-sink routing is still deferred (see the type
	// doc), but "the operator can see it in the pod log" beats "no
	// signal at all", and enforce mode does not depend on the sink.
	WatchdogMode string

	// Customize, when non-nil, runs at the top of every session
	// construction — POST /sessions creations AND lazy resumes — with
	// the caller the session belongs to (#505). It receives a
	// SessionCustomization pre-filled from the daemon-wide deps and
	// may vary the per-tenant knobs: the model, the tools, and the
	// toolsets (skills ride as toolsets — load a per-tenant skills
	// tree into a toolset here). Per-tenant PERMISSIONS need no hook:
	// every session already runs a sub-gate derived from Template,
	// and per-caller instructions layer via UsersDir.
	//
	// An error aborts the construction (the client sees the 500 with
	// this error's text). The hook must be safe for concurrent calls.
	//
	// On RESUME, Identity is the only Caller field populated (it is
	// materialized from the persisted ACL owner — Labels and Admin
	// are not stored). Key customization decisions on Identity
	// alone, or re-derive tenant metadata from your own store;
	// a hook keyed on Labels would silently build a different
	// session shape on lazy resume than it did at creation.
	Customize SessionCustomizer

	// SessionBackground, when non-nil, gives every session its OWN
	// background-subagent manager (#637). Called once per construction,
	// after Customize has settled the session's model and tools.
	//
	// Leave nil to keep the pre-#637 behavior (no manager on
	// session-created agents); the daemon leaves it nil when
	// --no-background-agents is set.
	SessionBackground SessionBackgroundFactory

	// AttachApprovalNotifier, when non-nil, is called once per session
	// with that session's fresh prompt broker and id, so the daemon can
	// install out-of-band escalation for permission prompts that open
	// with nobody attached (#647).
	//
	// A func rather than the notifier itself so this package does not
	// have to know what a notification is: brokers are per session,
	// notifiers are per daemon, and this is the only seam where the two
	// meet. It also keeps the "can we deliver at all" question at
	// daemon startup, where it can still refuse to boot — resolving an
	// alert target per session would move that discovery to whichever
	// session happened to be created first.
	//
	// Leave nil for no escalation, which is the default.
	AttachApprovalNotifier func(broker *attach.PromptBroker, sessionID string)

	// NotifyPark, when non-nil, is called out of band when the durable write
	// gate parks a mutating tool call awaiting operator approval (#1593).
	NotifyPark func(context.Context, approval.ParkNotice)
}

// SessionBackgroundFactory is SessionFactoryDeps.SessionBackground — it
// builds the background-subagent surface for ONE session.
//
// Per-session, not one shared daemon-wide manager, because sharing
// breaks four ways at once:
//
//   - AttachParent is last-writer-wins, so every session's subagents
//     would branch off whichever session was constructed last — wrong
//     (app, user, sid) triple, wrong eventlog branch.
//   - One alert channel is multiplexed across tenants, so tenant A's
//     "[Background reports]" block can land in tenant B's turn.
//   - The shared manager carries the DAEMON-WIDE gate, so a session's
//     subagents would run outside that session's own mode, approvals
//     and plan-first state.
//   - ListSubagents / ListSubagentCatalog would return the union across
//     every tenant.
//
// The returned Tools, when non-nil, REPLACE the session's tool list:
// deps.BuiltinTools carries the daemon-bound spawn tools, and leaving
// them in place would route this session's spawns back into the shared
// daemon manager. Close is invoked on eviction — spawned subagents run
// under context.WithoutCancel, so nothing else terminates them.
type SessionBackgroundFactory func(scope SessionScope) (SessionSubagents, error)

// SessionScope is the settled per-session context a
// SessionBackgroundFactory builds against: the identity the session
// belongs to, the sub-gate its tools run behind, and the model + tool
// surface Customize left in place.
type SessionScope struct {
	SessionID string
	Caller    auth.Caller
	Gate      *permissions.Gate
	ModelName string
	Tools     []adktool.Tool
}

// SessionSubagents is a SessionBackgroundFactory's output: the manager
// to wire via agent.WithBackgroundManager, an optional replacement tool
// list, and the teardown hook eviction runs.
type SessionSubagents struct {
	Manager agent.SubagentManager
	Tools   []adktool.Tool
	Close   func()
}

// SessionCustomizer is SessionFactoryDeps.Customize — the per-caller
// hook that varies session construction without forking
// ReproduceAgent. ctx is the daemon lifetime context (construction
// may outlive the triggering request; a resume's work certainly
// does).
type SessionCustomizer func(ctx context.Context, caller auth.Caller, c *SessionCustomization) error

// SessionCustomization is the per-caller slice of the session recipe
// a SessionCustomizer may change. Every field arrives pre-filled with
// the daemon-wide default (the slices are copies — append extends,
// reassign replaces, and neither corrupts the shared deps).
type SessionCustomization struct {
	// Model drives the session's turns. Defaults to deps.Model.
	// When changed, per-turn cost attribution follows the new
	// model's name and its pricing is re-resolved from the layered
	// catalog (deps.Cfg overrides, pricing files, builtin).
	Model adkmodel.LLM
	// Tools is the flat tool list (defaults to deps.BuiltinTools).
	Tools []adktool.Tool
	// Toolsets is the toolset list (defaults to deps.Toolsets) —
	// MCP servers and skills bundles live here.
	Toolsets []adktool.Toolset
}

// newSessionTracker constructs the *usage.Tracker each on-demand
// session-created agent gets. Var (not const-func) so
// multi_session_test.go can wrap it to capture the per-session
// instances and assert they're distinct — the regression gate for
// issue #275. Never nil; callers assume a working tracker.
var newSessionTracker = usage.NewTracker

// BuildSessionFactory returns an attach.SessionFactory closure that
// constructs a fresh *agent.Agent per POST /sessions request. The
// closure captures the deps by value (slices + pointers); per-call
// it generates a unique sessionID, derives a per-session sub-gate +
// prompter, loads the per-caller instruction overlay, and assembles
// a minimal-but-functional agent.
//
// The handler is responsible for calling RegisterOwned on the
// returned Registrant with the originating Caller.Identity — this
// factory deliberately does NOT register with the session registry
// itself, because that would self-register via the legacy Register()
// (no Owner stamp), losing the ACL ownership that's the whole point.
func BuildSessionFactory(deps SessionFactoryDeps) attach.SessionFactory {
	deps.DailySpend = deps.resolvedDailySpend()
	return func(_ context.Context, caller auth.Caller) (attach.Registrant, context.CancelFunc, error) {
		return ReproduceAgent(deps, caller, newSessionID(), "created")
	}
}

// ReproduceAgent constructs an *agent.Agent under (caller, sid) using
// the shared SessionFactoryDeps shape. Used both by the on-demand
// session factory (sid is freshly minted) and by the resumer (sid
// comes from the persisted ACL row — ADK's session.Service reattaches
// the prior conversation history when the same triple opens the
// eventlog).
//
// origin is "created" (factory path) or "resumed" (resumer path) and
// flows into the operator-visible stderr log line so the daemon log
// distinguishes the two.
//
// Returns the constructed agent wrapped in its attach adapter (the
// registry entry the handler registers via RegisterOwnedWithCancel /
// registerResumed — recover the agent with Adapter.Agent()) + a
// CancelFunc that stops the per-session wake-loop goroutine. The
// caller hands the cancel to the registry so eviction terminates the
// loop cleanly instead of leaking it past the session's lifetime.
// The wake loop's ctx is derived from deps.DaemonCtx — either source
// of cancellation (daemon shutdown or per-session evict) closes
// ctx.Done and the loop exits.
func ReproduceAgent(deps SessionFactoryDeps, caller auth.Caller, sid string, origin string) (*attachadapter.Adapter, context.CancelFunc, error) {
	// Per-caller customization first (#505): fail-fast before any
	// per-session resource (broker, gate, instruction I/O) exists,
	// so an aborting hook needs no cleanup. The slices are cloned so
	// a hook that appends can never write through into the shared
	// deps backing arrays and leak one tenant's tools to another.
	cust := SessionCustomization{
		Model:    deps.Model,
		Tools:    slices.Clone(deps.BuiltinTools),
		Toolsets: slices.Clone(deps.Toolsets),
	}
	if deps.Customize != nil {
		if err := deps.Customize(deps.DaemonCtx, caller, &cust); err != nil {
			return nil, nil, fmt.Errorf("customize session for %q: %w", caller.Identity, err)
		}
		if cust.Model == nil {
			// Defensive: a hook that nils the model gets the default
			// back rather than a construction panic downstream.
			cust.Model = deps.Model
		}
	}
	// Cost attribution follows the effective model. When the hook
	// swapped it, the daemon-wide PricingRate (resolved for
	// deps.Model at startup) would misprice every turn — re-resolve
	// from the same layered catalog the startup path used.
	pricingRate := deps.PricingRate
	if cust.Model.Name() != deps.Model.Name() {
		// Name comparison, not interface identity: pricing depends
		// only on the model name, and comparing interface values
		// panics on non-comparable host-supplied LLM types.
		pricingRate = usage.PriceFor(cust.Model.Name(), deps.Cfg)
	}

	// Per-session HTTP prompt broker. Each new session gets its
	// own broker so prompts route to the right per-session
	// /perms/stream subscriber.
	broker := attach.NewPromptBroker()

	// Before the gate is derived, so the first prompt this session can
	// possibly raise already has somewhere to escalate to (#647).
	if deps.AttachApprovalNotifier != nil {
		deps.AttachApprovalNotifier(broker, sid)
	}

	// Per-session sub-gate isolates sessionAllow / planRecorded
	// / mode / approvals / runtime allow+deny patterns from
	// sibling sessions. Shares the configured Policy / PathScope /
	// requirePlanArtifact via the template (see
	// docs/archive/multi-session-design.md). A resume after idle eviction
	// derives a fresh gate, so runtime patterns do not survive it.
	sessionGate := deps.Template.DeriveForSession(sid, broker)

	// Per-caller instruction overlay: the operator's
	// <UsersDir>/<caller.Identity>/.agents/ tree layered on
	// top of project + user scopes. Empty UsersDir, unknown
	// caller, or an identity that cannot map to a single directory
	// under UsersDir (e.g. Google Chat's "users/1234567890") falls
	// through to the daemon-wide instruction stack.
	instr, err := instruction.LoadForSession(deps.ProjectRoot, deps.UserRoot, caller.Identity, deps.UsersDir,
		instruction.WithHomeAgentsRoot(deps.HomeAgentsDir),
		instruction.WithContentRoots(deps.ContentRoots),
		instruction.WithInterpolator(deps.EnvInterp))
	if errors.Is(err, instruction.ErrInvalidCallerIdentity) {
		instr, err = instruction.LoadForSession(deps.ProjectRoot, deps.UserRoot, "", "",
			instruction.WithHomeAgentsRoot(deps.HomeAgentsDir),
			instruction.WithContentRoots(deps.ContentRoots),
			instruction.WithInterpolator(deps.EnvInterp))
	}
	if err != nil {
		broker.Close()
		return nil, nil, fmt.Errorf("load per-caller instructions: %w", err)
	}

	// This session's OWN background-subagent manager (#637): built after
	// Customize has settled the model + tools, and before agent.New so
	// its replacement spawn tools are the ones the agent registers.
	var (
		bgClose          func()
		bgOpts           []agent.Option
		releaseResidency func()
	)
	if deps.SessionBackground != nil {
		sub, err := deps.SessionBackground(SessionScope{
			SessionID: sid,
			Caller:    caller,
			Gate:      sessionGate,
			ModelName: cust.Model.Name(),
			Tools:     cust.Tools,
		})
		if err != nil {
			broker.Close()
			return nil, nil, fmt.Errorf("build session subagents: %w", err)
		}
		if sub.Tools != nil {
			cust.Tools = sub.Tools
		}
		bgClose = sub.Close
		if sub.Manager != nil {
			bgOpts = append(bgOpts, agent.WithBackgroundManager(sub.Manager))
		}
	}

	opts := []agent.Option{
		agent.WithTools(cust.Tools),
		agent.WithToolsets(cust.Toolsets),
		agent.WithUserInstruction(instr.Instruction), // layer 4 since #459 — memory AFTER the core, the intended precedence flip
		agent.WithGate(sessionGate),
		agent.WithSession(caller.Identity, sid),
		agent.WithMemory(deps.MemoryRouter, deps.MemorySettings),
	}
	if deps.Cfg != nil {
		// Every session a daemon creates runs at the configured level,
		// not just the primary one (#1605).
		opts = append(opts, agent.WithThinkingLevel(deps.Cfg.Model.ThinkingLevel))
	}
	// The synchronous half of the declarative-subagent surface (#741).
	// Placed in the option list rather than assembled by hand so the
	// tools pick up the gate, triple, service and tracker set above and
	// below — New() materializes them last, once every option has been
	// applied — and so Agent.SubagentNames reports them, which is what
	// lets GET /sessions/<sid>/subagents claim "sync" honestly (#743).
	if len(deps.Subagents) > 0 {
		opts = append(opts, agent.WithSubagents(deps.Subagents))
	}
	opts = append(opts, bgOpts...)
	// Session titling (#808). Config wins over a wired model, so an
	// operator who turned titles off in config gets no LLM call even
	// from a host that handed a title model down anyway.
	switch {
	case deps.Cfg != nil && deps.Cfg.Agent.SessionTitle != nil && !*deps.Cfg.Agent.SessionTitle:
		opts = append(opts, agent.WithoutSessionTitle())
	case deps.TitleModel != nil:
		opts = append(opts, agent.WithTitleModel(deps.TitleModel))
	}
	// Per-session adapter options: the prompt broker plus the
	// AttachXProvider closures that power the operator-state slashes
	// (/memory, /skills, /mcp, /pricing). Without the providers the
	// per-session slashes report "no <thing> configured" even though
	// the underlying state is wired correctly into the agent
	// (toolsets include MCP, instructions are loaded, etc.) — the
	// slashes just have nothing to look at.
	// /replan is wired after agent.New below, where the agent whose
	// name and session ID identify its plan actually exists.
	adOpts := append(attachProviderOpts(deps, cust.Model.Name(), pricingRate),
		attachadapter.WithPromptBroker(broker))
	if deps.EventlogHandle != nil {
		opts = append(opts, agent.WithEventLog(deps.EventlogHandle))
	}
	// Fresh tracker per session (issue #275). The Tracker's own godoc
	// says it "accumulates per-turn usage for one session"; sharing
	// one across every session-created agent made AttachUsage,
	// broadcaster's usage-update snapshot, and cost_ceiling all
	// return the union of every session's turns. Indirected through
	// a package var so multi_session_test.go can observe / capture
	// the per-session instances.
	sessionTracker := newSessionTracker()

	// On resume (session evicted from memory, brought back by
	// SessionResumer), restore the fresh tracker's history so /stats
	// + AttachUsage return real historical totals instead of
	// "0 in / 0 out / $0.00". Fixes the aggregate-totals regression
	// that shipped alongside #275 — per-turn footers kept working
	// because they replay from live SSE events, but the aggregate
	// started at zero on every resume. The spend ledger is the source
	// when it has rows (cost as billed, never re-priced, #1433); the
	// event stream is the fallback for sessions that predate it, and
	// seeds the ledger atomically once the full replay succeeds. Only
	// runs when origin=="resumed"; freshly-created sessions have no
	// history to rebuild.
	if origin == "resumed" && deps.EventlogHandle != nil {
		path, n := restoreResumedTracker(deps, caller.Identity, sid, sessionTracker, cust.Model.Name(), pricingRate)
		fmt.Fprintf(os.Stderr, "core-agent: session %s spend restored from %s (%d turns)\n", sid, path, n)
	}

	// Durable spend ledger (#1433) and shared rolling 24h daily ledger
	// (#1275): installed after restoreResumedTracker so a mid-stream
	// failure during event-fallback replay never commits a partial ledger.
	opts = wireSessionSpendLedger(deps, caller, sid, sessionTracker, opts)
	// Context-window compaction (Mechanism A). Default-on unless
	// --no-compact was passed. Without this wiring, /compact against
	// session-created agents errored with agent.ErrNoCompactor even
	// though the CLI defaults advertise the feature.
	if !deps.NoCompact {
		var compactionCfg config.CompactionConfig
		if deps.Cfg != nil {
			compactionCfg = deps.Cfg.Compaction
		}
		opts = append(opts, agent.WithCompactor(BuildCompactor(compactionCfg)))
	}
	// Task-boundary checkpoints (Mechanism C). Default-on. Without
	// this wiring, /done and the model-facing mark_task_done tool
	// were unavailable on session-created agents. CheckpointMode
	// picks which triggers are live — see SessionFactoryDeps and #905.
	if deps.CheckpointMode != config.CheckpointModeOff {
		opts = append(opts, agent.WithCheckpointer(agent.NewDefaultCheckpointer()))
		if deps.CheckpointMode == config.CheckpointModeOperator {
			opts = append(opts, agent.WithoutMarkTaskDoneTool())
		}
	}
	// Cost-ceiling kill switch (#145, #1275) + wallclock/step limits.
	// CLI flags (--max-turn-cost-usd / --max-session-cost-usd /
	// --max-daily-cost-usd) are already merged into Cfg.Agent before
	// deps is built.
	opts = appendSessionCeilingAndLimits(deps.Cfg, opts)
	// Behavioral watchdog (#123/#623), resolved once by the CLI and
	// applied uniformly to every session-created agent (#642). Alerts
	// carry the session ID so a pod log with many tenants stays
	// attributable.
	// The ladder is applied additively, matching cmd/core-agent: a
	// stronger mode includes every weaker one. A daemon whose primary
	// session corrects itself while its POST /sessions tenants loop
	// silently is the #642 failure with a different label.
	switch deps.WatchdogMode {
	case config.WatchdogWarn, config.WatchdogFeedback, config.WatchdogEnforce:
		w := watchdog.NewDefaultWatchdog()
		if deps.Cfg != nil && deps.Cfg.Safety.ProgressGuard != nil {
			warnUSD, maxUSD, minTurns, perr := ResolveProgressGuard(deps.Cfg.Safety.ProgressGuard)
			if perr != nil {
				broker.Close()
				if bgClose != nil {
					bgClose()
				}
				return nil, nil, fmt.Errorf("compose: progress_guard: %w", perr)
			}
			w.ConfigureSpendWithoutProgress(warnUSD, maxUSD, minTurns)
		}
		opts = append(opts, agent.WithWatchdog(w, func(a watchdog.Alert) {
			fmt.Fprintf(os.Stderr, "core-agent: session %s watchdog %s\n", sid, a.String())
		}))
		if deps.WatchdogMode == config.WatchdogFeedback || deps.WatchdogMode == config.WatchdogEnforce {
			opts = append(opts, agent.WithWatchdogFeedback())
		}
		if deps.WatchdogMode == config.WatchdogEnforce {
			opts = append(opts, agent.WithWatchdogEnforce())
		}
	}

	durableOpts, err := buildSessionDurableGateOpts(deps, sessionGate, cust.Toolsets, caller.Identity, sid)
	if err != nil {
		broker.Close()
		if bgClose != nil {
			bgClose()
		}
		return nil, nil, err
	}
	opts = append(opts, durableOpts...)

	ag, err := agent.New(cust.Model, opts...)
	if err != nil {
		err = fmt.Errorf("agent.New: %w", err)
	} else {
		releaseResidency, err = holdResidency(deps, ag)
	}
	if err != nil {
		broker.Close()
		if bgClose != nil {
			bgClose()
		}
		return nil, nil, err
	}
	// /replan, against this session's own sub-gate (#763). The hub left
	// this closure unwired, so every session-created /replan answered
	// 501 — survivable until a recipe ran plan_mode "required" under
	// the hub, where the gate can then be armed by a tenant who has no
	// way to revoke it. Owner scoping matters more here than in the
	// single-session CLI: <agentsDir>/plans/ is process-global while
	// the gate is per-session, so an owner-blind revoke would archive
	// whichever tenant planned most recently.
	adOpts = append(adOpts, attachadapter.WithReplanner(
		attachadapter.ReplanHandler(sessionGate, deps.AgentsDir, func() tools.PlanOwner {
			return tools.PlanOwner{Agent: ag.AgentName(), Session: ag.SessionID()}
		})))
	ad := attachadapter.New(ag, adOpts...)
	// Operator-visible log line that mirrors the startup-time
	// "--no-repl: attach-only mode, session <sid>" message so the
	// daemon stderr reflects every long-lived agent it's hosting.
	fmt.Fprintf(os.Stderr, "core-agent: session %s (owner=%s, id=%s)\n", origin, caller.Identity, sid)
	// Derive the wake-loop ctx from DaemonCtx so both daemon
	// shutdown AND per-session eviction terminate the loop
	// through the same <-ctx.Done() branch. cancelOnEvict is
	// handed to the registry, which invokes it when the eviction
	// sweep removes this session.
	//
	// runner.WakeLoop drains the inbox into a real turn on every
	// WakeRequested and commits per-turn usage into the session
	// tracker via usage.TurnTap; its default OnTurnError writes
	// "core-agent: session <sid> turn: ..." to stderr and keeps the
	// loop alive — one bad turn must not kill the session.
	// Auto-continue (#539 PR 1): if this resume finds a fresh
	// interrupted turn in the committed tail, queue a synthesized
	// continuation before the wake loop starts — the injected note
	// latches the wake signal, so the loop's first drain runs it.
	// Created sessions have no history to be interrupted; only the
	// resumed path checks. AutoContinueDeferInject hands the
	// classify+inject to the boot scan (see the field's doc) so it can
	// account the outcome; the lazy-touch path leaves it false.
	if origin == "resumed" && deps.AutoContinueEnabled && !deps.AutoContinueDeferInject &&
		deps.EventlogHandle != nil && deps.EventlogHandle.Service != nil {
		maybeAutoContinue(deps, caller, sid, ag)
	}
	loopCtx, cancelOnEvict := context.WithCancel(deps.DaemonCtx)
	// Register before the `go` so a WaitFor that races this
	// construction can't see a count of zero and report a drain that
	// never happened (#751).
	deps.WakeLoops.add()
	// Registered on this goroutine too, for the same reason: a
	// /healthz probe that races construction must not read an aggregate
	// this session is missing from. Deregistering when the loop returns
	// keeps an evicted session's last failure out of the aggregate
	// forever (#978).
	loopHealth, unregisterHealth := deps.LoopHealth.Register(sid)
	go func() {
		defer deps.WakeLoops.done()
		defer unregisterHealth()
		touchRegistry := func() {
			if deps.Registry != nil {
				deps.Registry.TouchEntry(ag.AppName(), ag.SessionID())
			}
		}
		runner.WakeLoop(loopCtx, ag, runner.WakeLoopOptions{
			Tracker: sessionTracker,
			Model:   cust.Model.Name(),
			Pricing: pricingRate,
			Health:  loopHealth,
			OnTurnDone: func(_ string, _ error) {
				touchRegistry()
			},
			OnTurnError: func(err error) {
				touchRegistry()
				fmt.Fprintf(os.Stderr, "core-agent: session %s turn: %v\n", ag.SessionID(), err)
			},
		})
	}()
	return ad, evictFunc(cancelOnEvict, bgClose, releaseResidency), nil
}

// BuildSessionResumer wires the attach server's SessionResumer.
// Reads the persisted ACL row from deps.ACLStore; materializes the
// original Caller from row.Owner; reconstructs the agent via
// ReproduceAgent with the EXPLICIT sessionID so ADK's
// session.Service reattaches the prior conversation history from
// the eventlog.
//
// Returns nil when deps.ACLStore is nil — session-resume is opt-in.
// The attach server's Options.Resumer being nil leaves the legacy
// "Lookup miss = 404" behavior in place, no behavior change for
// pre-v2.5 deployments.
//
// Resumer failures propagate to the registry; the registry's
// resumeAndRegister handles ErrSessionACLNotFound → ErrSessionNotFound
// translation. Other errors surface as 500 with the underlying
// cause (per docs/archive/session-resume-design.md OQ #2).
func BuildSessionResumer(deps SessionFactoryDeps) attach.SessionResumer {
	if deps.ACLStore == nil {
		return nil
	}
	deps.DailySpend = deps.resolvedDailySpend()
	return &sessionResumer{deps: deps}
}

func (deps SessionFactoryDeps) resolvedDailySpend() *DailySpendLedger {
	if deps.DailySpend != nil {
		return deps.DailySpend
	}
	return defaultDailySpendLedger(spendStoreFromHandle(deps.EventlogHandle), spendLedgerApp)
}

func spendStoreFromHandle(h *eventlog.Handle) *eventlog.SpendStore {
	if h == nil {
		return nil
	}
	return h.Spend
}

func wireSessionSpendLedger(deps SessionFactoryDeps, caller auth.Caller, sid string, sessionTracker *usage.Tracker, opts []agent.Option) []agent.Option {
	durableStore := spendStoreFromHandle(deps.EventlogHandle)
	daily := deps.resolvedDailySpend()
	switch {
	case durableStore != nil && daily != nil && daily.store == durableStore && daily.app == spendLedgerApp:
		// DailySpend shares the exact same (store, app): installing its writer
		// feeds both per-session durable resume (#1433) and FoldSince without
		// duplicate DB writes.
		daily.InstallOnTracker(deps.DaemonCtx, sessionTracker, caller.Identity, sid)
	case durableStore != nil && daily != nil:
		// DailySpend is in-memory or scoped to a different store/app: compose
		// both writers so per-session durable persistence (#1433) is never lost.
		durableWrite := newSpendLedgerTurnWriter(deps.DaemonCtx, durableStore, spendLedgerApp, caller.Identity, sid)
		dailyWrite := daily.turnWriter(deps.DaemonCtx, caller.Identity, sid)
		sessionTracker.SetOnTurn(func(turn usage.Turn) {
			durableWrite(turn)
			if dailyWrite != nil {
				dailyWrite(turn)
			}
		})
	case durableStore != nil:
		installSpendLedger(deps.DaemonCtx, durableStore, sessionTracker, caller.Identity, sid)
	case daily != nil:
		daily.InstallOnTracker(deps.DaemonCtx, sessionTracker, caller.Identity, sid)
	}
	if daily != nil {
		opts = append(opts, agent.WithDailySpendSource(daily.Total))
	}
	return append(opts, agent.WithUsageTracker(sessionTracker))
}

func appendSessionCeilingAndLimits(cfg *config.Config, opts []agent.Option) []agent.Option {
	if cfg == nil {
		return opts
	}
	ceiling := agent.CostCeiling{}
	if cfg.Agent.MaxTurnCostUSD != nil {
		ceiling.MaxTurnUSD = *cfg.Agent.MaxTurnCostUSD
	}
	if cfg.Agent.MaxSessionCostUSD != nil {
		ceiling.MaxSessionUSD = *cfg.Agent.MaxSessionCostUSD
	}
	if cfg.Agent.MaxDailyCostUSD != nil {
		ceiling.MaxDailyUSD = *cfg.Agent.MaxDailyCostUSD
	}
	if ceiling.MaxTurnUSD > 0 || ceiling.MaxSessionUSD > 0 || ceiling.MaxDailyUSD > 0 {
		opts = append(opts, agent.WithCostCeiling(ceiling))
	}
	if cfg.Agent.MaxWallclockSeconds > 0 {
		opts = append(opts, agent.WithMaxWallclock(time.Duration(cfg.Agent.MaxWallclockSeconds)*time.Second))
	}
	if cfg.Agent.MaxSteps > 0 {
		opts = append(opts, agent.WithMaxSteps(cfg.Agent.MaxSteps))
	}
	if cfg.Agent.FinalReport {
		opts = append(opts, agent.WithFinalReport(true))
	}
	return opts
}

// sessionResumer implements attach.SessionResumer using the shared
// SessionFactoryDeps. The same store the factory writes through (via
// the registry's RegisterOwned path) is the store this reads from on
// miss — guaranteed-consistent because they share the eventlog DB
// connection.
type sessionResumer struct {
	deps SessionFactoryDeps
}

func (r *sessionResumer) Resume(ctx context.Context, app, sid string) (attach.Registrant, auth.SessionACL, context.CancelFunc, error) {
	row, err := r.deps.ACLStore.FindByAppSID(ctx, app, sid)
	if err != nil {
		// ErrSessionACLNotFound propagates as-is; the registry
		// translates it to ErrSessionNotFound. Any other store
		// error propagates to the 500 surface.
		return nil, auth.SessionACL{}, nil, err
	}
	caller := auth.Caller{Identity: row.Owner}
	// A boot-scan-driven resume marks the ctx so we defer the inline
	// continuation inject to the scan (which then accounts its outcome).
	// Mutate a per-call copy, never the shared r.deps.
	deps := r.deps
	if deferAutoContinueInject(ctx) {
		deps.AutoContinueDeferInject = true
	}
	ag, cancelOnEvict, err := ReproduceAgent(deps, caller, sid, "resumed")
	if err != nil {
		return nil, auth.SessionACL{}, nil, fmt.Errorf("resume: %w", err)
	}
	return ag, row.ACL(), cancelOnEvict, nil
}

// attachProviderOpts builds the daemon-wide read-only AttachXProvider
// closures (memory / skills / pricing snapshot / MCP) for on-demand
// sessions. Mirrors the startup-agent's closures in cmd/core-agent's
// main.go so the per-session /memory, /skills, /pricing, /mcp slashes
// return real data instead of empty placeholders.
//
// Replanner is NOT here — it needs the constructed agent to name the
// plan's owner, so ReproduceAgent appends it after agent.New (#763).
//
// The remaining mutating closures (RefreshPricer, PricingSetter,
// Reloader) are still deferred — those blockers are about scope, not
// threading: PricingSetter writes the user's config file daemon-wide,
// and Reloader's MCP-restart story is itself unresolved upstream.
// Sessions can observe that state via the providers; those slashes 501
// until wired in a follow-up.
func attachProviderOpts(deps SessionFactoryDeps, modelName string, rate usage.Pricing) []attachadapter.Option {
	var opts []attachadapter.Option

	if deps.ProjectRoot != "" || deps.UserRoot != "" {
		opts = append(opts, attachadapter.WithMemoryProvider(func() []attach.MemorySource {
			fresh, _ := instruction.Load(deps.ProjectRoot, deps.UserRoot,
				instruction.WithHomeAgentsRoot(deps.HomeAgentsDir),
				instruction.WithContentRoots(deps.ContentRoots),
				instruction.WithInterpolator(deps.EnvInterp))
			out := make([]attach.MemorySource, 0, len(fresh.Sources))
			for _, s := range fresh.Sources {
				out = append(out, attach.MemorySource{Scope: s.Scope, Path: s.Path, Size: s.Bytes})
			}
			return out
		}))
	}

	if deps.AgentsDir != "" || deps.UserRoot != "" {
		opts = append(opts, attachadapter.WithSkillsProvider(func() []attach.SkillInfo {
			fresh, err := skills.LoadAll(deps.DaemonCtx, deps.AgentsDir, deps.UserRoot, deps.Template,
				skills.WithHomeAgentsSkillsDir(deps.HomeAgentsDir),
				skills.WithContentRoots(deps.ContentRoots),
				skills.WithInterpolator(deps.EnvInterp))
			if err != nil {
				return nil
			}
			out := make([]attach.SkillInfo, 0, len(fresh.Infos))
			for _, s := range fresh.Infos {
				out = append(out, attach.SkillInfo{Name: s.Name, Description: s.Description})
			}
			return out
		}))
		opts = append(opts, attachadapter.WithSkillToolsProvider(func() []attach.ToolInfo {
			// The TOOLS the skill toolset exposes, not the skills — see
			// WithSkillsProvider just above for that list (#767).
			fresh, err := skills.LoadAll(deps.DaemonCtx, deps.AgentsDir, deps.UserRoot, deps.Template,
				skills.WithHomeAgentsSkillsDir(deps.HomeAgentsDir),
				skills.WithContentRoots(deps.ContentRoots),
				skills.WithInterpolator(deps.EnvInterp))
			if err != nil {
				return nil
			}
			infos := fresh.ToolInfos()
			out := make([]attach.ToolInfo, 0, len(infos))
			for _, t := range infos {
				out = append(out, attach.ToolInfo{Name: t.Name, Description: t.Description})
			}
			return out
		}))
	}

	if deps.Cfg != nil {
		// modelName/rate are the SESSION's effective values — after a
		// Customize model swap they differ from deps.Cfg.Model.Name /
		// deps.PricingRate, and /pricing must agree with what /status
		// reports and what the tracker bills (#505).
		opts = append(opts, attachadapter.WithPricingProvider(func() attach.PricingInfo {
			// Re-resolved per call, for the same reason the wake loop
			// re-resolves per turn (#930): `rate` was fixed when this
			// session was constructed, and a /pricing refresh swaps
			// the catalog underneath it. Reporting the captured value
			// while the tracker bills the refreshed one would break
			// the agreement this block exists to keep — and would
			// invert #930 rather than fix it, since here it is the
			// report that goes stale.
			current := usage.PriceForRefreshed(modelName, rate)
			info := attach.PricingInfo{CurrentModel: modelName}
			if !current.IsZero() {
				info.Current = &attach.ModelPricing{
					InputUSDPerMTok:  current.InputPerMTok,
					OutputUSDPerMTok: current.OutputPerMTok,
				}
			}
			return info
		}))
	}

	if len(deps.MCPServers) > 0 {
		opts = append(opts, attachadapter.WithMCPProvider(func() attach.MCPInfo {
			servers := make([]attach.MCPServerInfo, 0, len(deps.MCPServers))
			for _, s := range deps.MCPServers {
				tools := make([]attach.MCPToolInfo, 0, len(s.ToolInfos))
				for _, t := range s.ToolInfos {
					tools = append(tools, attach.MCPToolInfo{Name: t.Name, Description: t.Description})
				}
				// Mirror the startup-agent's status mapping
				// (pkg/mcp internal "ok"/"error" → wire-format
				// "running"/"failed") so the remote TUI's
				// Connected detection works the same way.
				status := "running"
				if s.Status == mcp.StatusError {
					status = "failed"
				}
				servers = append(servers, attach.MCPServerInfo{
					Name:      s.Name,
					Status:    status,
					Transport: "",
					Tools:     tools,
				})
			}
			return attach.MCPInfo{Servers: servers}
		}))
	}

	return opts
}

// newSessionID returns a unique session identifier suitable for the
// (app, user, sid) triple. UUID v7 is sortable by creation time so
// "newest session" queries are free; V4 fallback only fires on a
// genuinely broken OS clock.
func newSessionID() string {
	id, err := uuid.NewV7()
	if err != nil {
		// Fallback to V4 — V7 only fails when the OS clock is
		// unrecoverably broken. A V4 still uniquely identifies the
		// session; we just lose the time-sortable property.
		return uuid.NewString()
	}
	return id.String()
}
