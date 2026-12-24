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

package permissions

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-steer/core-agent/v3/pkg/childenv"
	"github.com/go-steer/core-agent/v3/pkg/config"
)

// ApprovalLog is one entry in the gate's per-session approval audit.
// It records every interactive permission decision the user made
// (excluding denials) so callers can later offer a "review approvals
// + recommend" workflow.
type ApprovalLog struct {
	Tool     string
	Key      string
	Decision Decision
	At       time.Time

	// By names the principal that approved, when the prompter could
	// attribute the answer (see Approval.By). Empty for the ordinary
	// single-operator case — a person at a terminal is identified by
	// being the person at the terminal — and empty is also what an
	// unattributable answer records, never a guess.
	By string

	// Approver is the approver model's ID when that model, not a
	// person, allowed the call in ModeAuto (#1175). By stays reserved
	// for a verified human, so the two are never both set.
	Approver string
}

// Mode mirrors the permission modes recognized by config.PermissionsConfig.
type Mode string

const (
	ModeAsk   Mode = "ask"
	ModeAllow Mode = "allow"
	ModeYolo  Mode = "yolo"

	// ModePlan disables all tool execution — every gate call returns
	// an error. Used by core-tui's "plan" chip (R-PERM-7) for
	// read-and-think sessions that shouldn't touch the world. The
	// operator cycles out via Shift+Tab when ready to act.
	ModePlan Mode = "plan"

	// ModeAcceptEdits auto-allows file-write tool calls — INCLUDING
	// out-of-scope writes to ANY path (see promptForPath) — without
	// prompting; every other tool kind still flows through the
	// normal Ask path. Used by core-tui's "acceptEdits" chip so the
	// operator can stream a refactor without clicking through every
	// diff modal. This is "trust this agent with your filesystem"
	// mode; see the promptForPath comment for the full blast-radius
	// warning.
	ModeAcceptEdits Mode = "acceptEdits"

	// ModeAuto (auto.go) is ModeAsk with an approver model in front of
	// the prompt for calls the recipe made eligible.
)

// Refusal guidance. The errors below are read by a model as a tool
// result, and a refusal that describes an event without saying what
// follows from it reads to a model with an instruction as an obstacle
// to route around — the obvious route being to make the same call
// again. Observed on the cluster during the #647 gated-daemon UAT
// (#1068): one out-of-band denial produced five identical `alert`
// calls, a `repeated-tool-call` critical, three inert
// `mark_task_done`s, and a session the watchdog halted, after which
// every turn was refused until an operator POSTed guardrails/reset.
// On an unattended gated daemon that is a wedge reached from a single
// human "no". Neither sentence tells the model anything the runtime
// does not know for certain: a decision is scoped to the call it
// answered, and an expiry means the channel is unwatched, which a
// second prompt does not change.
const (
	denyGuidance = "This decision is final for this call — do not re-issue it. Choose a different approach, or end the turn and report the refusal."

	expiryGuidance = "Nobody is attached to answer a retry either — do not re-issue this call. End the turn and report that the action is still pending approval."

	// refusedGuidance follows a call refused under
	// permissions.auto.escalation "refuse". Unlike an expiry, nothing
	// is pending: the call was refused because of its shape or its
	// content, and a different call can still be judged.
	refusedGuidance = "This exact call will not run in this turn — do not re-issue it unchanged. If the same work can be done another way, do that; otherwise end the turn and report what needs a person."
)

// refusedEscalation is the error for a call refused under
// permissions.auto.escalation "refuse".
func refusedEscalation(req PromptRequest) error {
	return fmt.Errorf("%w (tool=%s detail=%q).%s No person is asked in this deployment (permissions.auto.escalation is %q). %s",
		ErrEscalationRefused, req.ToolName, req.Detail, whyAPerson(req), config.AutoEscalationRefuse, refusedGuidance)
}

// ErrEscalationRefused is the error for a call ModeAuto would have
// handed to a person, refused instead because permissions.auto.escalation
// is "refuse".
var ErrEscalationRefused = errors.New("permissions: not run, because this call needs a person's approval")

// whyAPerson is the sentence saying why req needed a person, or "" when
// the gate holds no reason. Led by a space so callers can splice it.
func whyAPerson(req PromptRequest) string {
	switch {
	case req.Ineligible != "":
		return fmt.Sprintf(" The approver did not judge it: %s.", req.Ineligible)
	case req.approverFailed:
		return fmt.Sprintf(" The approver model %s could not decide it.", req.ApproverModel)
	case req.ApproverModel != "" && req.ApproverReason != "":
		return fmt.Sprintf(" The approver model %s passed it to a person, saying: %q.", req.ApproverModel, req.ApproverReason)
	case req.ApproverModel != "":
		return fmt.Sprintf(" The approver model %s passed it to a person.", req.ApproverModel)
	}
	return ""
}

// Gate is the central permission chokepoint consulted before each tool
// call. It holds the configured policy, the path scope, the bash
// denylist (built-in), and an optional Prompter for interactive use.
//
// Gate is safe for concurrent use; tool handlers run in the agent's
// event-iteration goroutine, but the prompter call may yield while
// waiting for the user.
//
// Multi-session deployments build one template Gate at daemon start
// (typically via FromConfig) and derive a per-session sub-gate for
// each agent via DeriveForSession. Sub-gates share the template's
// daemon-wide configuration (configured policy / scope /
// requirePlanArtifact) but carry their own per-session mutable state
// (a runtime policy layer for patterns added while the session runs,
// sessionAllow / sessionAllowTools / sessionAllowVerbs / approvals /
// planRecorded / prompter / mode). See docs/archive/multi-session-design.md.
type Gate struct {
	mu sync.Mutex

	// sessionID is set when this gate was created by DeriveForSession.
	// Empty on template gates and on gates built directly via New /
	// FromConfig (single-session deployments). Used for diagnostics
	// and future audit-log threading.
	sessionID string

	mode   Mode
	policy *Policy
	scope  *PathScope

	// vcsWorkspaceDir is the absolute vcs.workspace_dir FromConfig added
	// to the path scope (#1490), so the vcs_* tools clone exactly where
	// the scope expects them to. Empty when vcs is not configured.
	vcsWorkspaceDir string

	// creds is the daemon's credential files, which no agent tool may
	// read or write in any mode (#1201). Shared by reference with every
	// derived gate; see credfiles.go.
	creds *credentialFiles

	// sessionPolicy holds the allow / deny patterns added at runtime
	// to this session alone (/allow, /deny, POST /perms/allow|deny),
	// layered over the shared policy: a deny in either wins, then an
	// allow in either. DeriveForSession gives every sub-gate its own,
	// so a pattern added in one session doesn't reach its siblings
	// (#1176). Nil on template gates and on gates built directly via
	// New / FromConfig, where runtime patterns go to policy itself.
	sessionPolicy *Policy
	prompter      Prompter

	// grants persists DecisionAllowAlways outcomes across restarts.
	// Nil disables persistence (the grant still applies in-memory
	// for the process lifetime). Shared by reference across
	// DeriveForSession sub-gates, consistent with the daemon-wide
	// Policy/PathScope mutation rules documented there.
	grants GrantStore

	// In-session allow set keyed by tool|key. Populated by
	// DecisionAllowSession choices so we don't re-prompt the same call
	// repeatedly within one session.
	sessionAllow map[string]struct{}
	// Tool-wide in-session allow set, keyed by tool name only.
	// Populated by DecisionAllowSessionTool when the user trusts an
	// entire tool for the rest of the session. Bash denylist still
	// applies — that pre-check runs before the gate ever sees the request.
	sessionAllowTools map[string]struct{}

	// Verb-scoped in-session allow set, keyed by "<tool>|<verb>".
	// Populated by DecisionAllowSessionVerb so the user can broaden
	// trust to "every `git *` command" without persisting an allowlist
	// entry. Bash denylist still applies (denylist pre-check runs
	// before the gate request).
	sessionAllowVerbs map[string]struct{}

	// In-turn refusal set keyed by tool|key, the same identity
	// sessionAllow uses. Populated by a deny or an expiry and cleared
	// at each turn boundary by ObserveTurnStart, so a refused call
	// cannot re-open its own prompt for the rest of the turn. See
	// turnrefusal.go for why this is scoped to the turn and why only a
	// refusal arms it (#1074).
	turnRefusals map[string]refusalKind

	// How many calls this turn have been suppressed by the set above.
	// Counted across keys rather than per key, and read by the agent to
	// decide the turn is over (#1081). Cleared with turnRefusals.
	turnRefusalRepeats int

	// Chronological log of every non-deny interactive approval.
	approvals []ApprovalLog

	// requirePlanArtifact + planRecorded implement the plan-first
	// gating pre-check. When requirePlanArtifact is true, mutating
	// tool calls are denied until planRecorded flips to true (via
	// MarkPlanRecorded, called by the record_plan tool's handler).
	// See docs/archive/plan-first-design.md.
	requirePlanArtifact bool
	planRecorded        bool

	// planGatedTools, when non-nil, is the set of tool names the host
	// registered that planFirstDenial would actually deny before a plan
	// exists. Populated additively by RegisterPlanGatedTools —
	// tools.Build for the built-ins, GateToolset for each namespaced
	// toolset — because the gate is constructed long before anyone
	// knows which catalog it will serve.
	//
	// The reason it exists is the same one behind nativeSearchTools:
	// operator- and model-facing text should be able to state what this
	// build gates rather than recite a category the config may have
	// emptied. record_plan used to answer "mutating tools are now
	// unblocked" unconditionally, which in the 2026-08-14 GKE recipe was
	// wrong twice over — bash/write_file/edit_file/delete_file were all
	// disabled, and what the plan actually unblocked was the entire
	// `gke` MCP read surface (#747).
	//
	// nil means "no host ever said", which is not the same as "nothing
	// is gated": a library caller that wires tools by hand gets prose
	// that declines to enumerate rather than a confident empty list.
	planGatedTools map[string]bool

	// bashSearchGate is the resolved search-gate posture ("enforce" |
	// "warn" | "allow"). Immutable after New, so it needs no lock and
	// is inherited as-is by DeriveForSession sub-gates. See
	// searchgate.go and #158.
	bashSearchGate string

	// approvalTimeout bounds one prompt. Zero means wait forever. Set
	// from Options.ApprovalTimeout, immutable after New, and inherited
	// by DeriveForSession — a daemon that dropped it would leave every
	// session it created unbounded, which is exactly the population the
	// bound exists for.
	approvalTimeout time.Duration

	// nativeSearchTools, when non-nil, is the set of native tool names
	// the host actually registered ("grep", "glob"). The search gate's
	// whole value is that its refusal names a replacement, so a build
	// that dropped `grep` from the catalog must not be told to use it —
	// that would be the same unenforceable-claim failure the gate exists
	// to prevent, pointed the other way. Set once by tools.Build before
	// the gate serves any call; nil means "assume registered", so a host
	// that wires tools by hand keeps the gate rather than silently
	// disarming it.
	nativeSearchTools map[string]bool
	// registeredTools, when non-nil, is the set of built-in tool names
	// this build actually registered. It exists for model-facing
	// DESCRIPTION text, not for gating: descriptions routinely
	// cross-reference other tools ("PREFERRED over `bash cat`", "call
	// this BEFORE any write_file / bash call"), and on a build that
	// dropped those tools the sentence is worse than noise — it asserts
	// a capability the model does not have. A distroless deployment
	// with no shell is the standard case.
	//
	// Same contract as nativeSearchTools: set once by tools.Build
	// before the gate serves a call, and nil means "assume registered"
	// so a host that wires tools by hand keeps today's text verbatim.
	//
	// SCOPE: only tools.Build's own catalog. Tools wired elsewhere
	// (spawn_agent, MCP tools) are absent from the map and must not be
	// filtered through it — HasTool would report them missing when
	// they are merely unknown.
	registeredTools map[string]bool

	// approver, autoEligible and autoProtected configure ModeAuto
	// (auto.go). Immutable after New and inherited by DeriveForSession:
	// the approver's configuration is daemon-wide, only the mode is
	// per session (#1175 decision 14).
	approver      Approver
	autoEligible  *Policy
	autoProtected []string
	autoTaskFrom  map[string]struct{}
	// autoRefuseEscalation refuses, at once and with the reason, a
	// call ModeAuto would hand to a person
	// (permissions.auto.escalation "refuse").
	autoRefuseEscalation bool

	// approverInstructions is the symlink-resolved path of the
	// approver's instructions file, or "". Writes to it take the
	// elevated control-plane path (checkFileWrite).
	approverInstructions string

	// toolClasses and mutatingMode configure the durable write gate
	// and recorded-effect outbox (#1400). Guarded by mu and inherited
	// by DeriveForSession.
	toolClasses         map[string]ToolClass
	mutatingMode        MutatingMode
	authorizedMutations map[string]mutationAuth
	requireLiveCalls    map[string]bool

	// sandbox enforces execution sandboxing and workspace write
	// containment (#651). Inherited by DeriveForSession.
	sandbox *Sandbox
}

// planExemptTools is the set of tool names that bypass the plan-
// first pre-check even when RequirePlanArtifact is set. Three
// categories:
//
//   - Read-only research tools — research has to happen BEFORE the
//     plan can be written; gating reads would deadlock the workflow.
//   - record_plan itself — the escape valve. The tool whose call
//     flips planRecorded can't itself be plan-gated.
//   - Read-only introspection: enumerating available skills. This is
//     the "what tools do I have?" question the model reasonably asks
//     before deciding what to plan.
//
// Note on namespaces: skill tools (list_skills / load_skill /
// load_skill_resource) and MCP tools are registered through
// GateToolset in pkg/tools/gate.go, which routes every underlying
// tool through gate.CheckGeneric with the namespace as the toolName.
// That's why the entry below is "skill" (the namespace) rather than
// each individual skill tool name — the gate never sees the
// underlying names for these categories. "mcp" is deliberately NOT
// exempt: MCP servers expose arbitrary tools including mutating
// ones, so recipes should judge case-by-case rather than blanket-
// exempt the namespace. The case-by-case answer arrived in #693 and
// does not live in this table: pkg/tools' gate wrapper classifies
// each call with tools.IsReadOnlyTool and routes read-only ones to
// CheckReadOnlyToolCall, which exempts them via planFirstDenial's
// readOnly parameter. A name table can't express that — the name is
// "mcp" for every tool from every server.
//
// Anything not in this set (write_file/edit_file/delete_file/bash,
// fetch_url, spawn_agent, spawn_remote_agent, every MCP tool) is
// plan-gated. This matches the original design's Q1 ("gate everything
// by default; per-server allowlist later if it bites") and Q3
// ("subagents inherit the parent's planRecorded flag — gate spawn
// family so subagents only run under an approved plan").
//
// This paragraph was aspirational until #758: pkg/agent/background
// consulted no gate at all, so under plan_mode=required a model was
// told spawn_agent would be denied, called it, and it ran. The spawn
// doors call CheckGeneric now. stop_agent, which the earlier wording
// swept in as "spawn_agent family", is deliberately NOT gated: it
// cancels, so every denial of it leaves running exactly what the model
// was trying to stop. See NewStopAgentTool for the full argument.
//
// fetch_url is deliberately NOT exempt (#385): it is network egress,
// and an outbound GET whose URL the model controls is an exfiltration
// channel — query strings can carry anything the model has read.
// Letting it run before a plan is recorded defeats the point of
// plan-first gating. Research that needs the network happens after
// record_plan, or the operator allowlists specific hosts and accepts
// the trade-off consciously.
var planExemptTools = map[string]bool{
	// Read-only filesystem + research tools
	"read_file":         true,
	"read_many_files":   true,
	"view_file_outline": true,
	"stat":              true,
	"list_dir":          true,
	"glob":              true,
	"grep":              true,
	"json_query":        true,
	"todo":              true,
	"record_plan":       true,

	// Read-only VCS tools (#1490, docs/archive/gitops-vcs-design.md decision 13).
	// vcs_clone is absent: a fresh clone is gated as a read, which plan-first
	// never blocks, while replacing an existing checkout is gated as a write
	// and so waits for record_plan like any other delete.
	"vcs_capabilities":  true,
	"vcs_status":        true,
	"vcs_diff":          true,
	"vcs_log":           true,
	"vcs_proposal_view": true,
	"vcs_proposal_list": true,

	// Read-only long-term memory search (#948, docs/memory-service-design.md).
	"recall_memory": true,

	// Read-only skill introspection, exempt at NAMESPACE level: skill
	// tools are registered through GateToolset(ts, gate, "skill") in
	// pkg/skills/load.go, so "skill" (the namespace) is the only
	// toolName planFirstDenial ever sees for them — a per-tool exempt
	// entry is impossible at this layer. The blanket exemption is safe
	// because every tool in the namespace today (list_skills /
	// load_skill / load_skill_resource) only READs from the skills
	// registry; none mutates state or touches the network. If a
	// mutating or network-capable skill tool is ever added to the
	// namespace, this entry must be revisited — the exemption would
	// silently cover it too.
	"skill": true,
}

// Options configures a Gate at construction time. All fields are
// optional; sensible defaults apply when omitted.
type Options struct {
	Mode     Mode
	Policy   *Policy
	Scope    *PathScope
	Prompter Prompter // nil = no interactive path; ask-mode unresolved → deny

	// GrantStore persists "allow always" grants beyond the process
	// lifetime. nil = grants apply in-memory only (pre-v2.8 behavior).
	// See the GrantStore interface docs; wire the bundled
	// config-backed implementation or your own.
	GrantStore GrantStore

	// RequirePlanArtifact, when true, denies mutating tool calls
	// (write_file/edit_file/delete_file/bash, spawn family, MCP
	// tools, and anything else not in planExemptTools) until the
	// model has called the record_plan tool at least once this
	// session. Read tools and record_plan itself are exempt so
	// research happens normally and the model has an escape valve.
	//
	// Composes with every existing Mode. Even ModeYolo respects
	// the plan-first pre-check; once a plan is recorded, the mode's
	// usual semantics resume. See docs/archive/plan-first-design.md.
	RequirePlanArtifact bool

	// BashSearchGate selects what CheckBash does with a search-shaped
	// command (`grep -rn foo .`, `find . -name '*.go'`) while native
	// grep/glob tools exist: "enforce" (default) refuses with a
	// structured error naming the replacement, "warn" allows it and
	// lets the caller surface a notice, "allow" disables the check.
	// Empty == "enforce". See searchgate.go and #158.
	BashSearchGate string

	// ApprovalTimeout bounds how long a single gated call waits for an
	// answer before giving up with ErrPromptExpired. Zero (the default)
	// means wait forever, which is the right answer for a human at a
	// terminal and the wrong one everywhere else.
	//
	// It exists because an unanswered prompt is not a slow prompt, it
	// is a stopped agent. The gate serializes prompts, and an ordinary
	// (non-autonomous) turn carries no deadline of its own, so one
	// gated write with nobody attached to /perms/stream blocks the turn
	// indefinitely — and the session goes on reporting `working` while
	// it does. From outside the process that is indistinguishable from
	// work in progress, which is precisely the wedge shape v3.0 box A1
	// watches for.
	//
	// Default off on purpose. Timing out an operator who is reading the
	// diff before approving it would be a regression of the case the
	// gate was built for; the deployments that need a bound are the
	// ones that opted into running unattended, and they say so.
	ApprovalTimeout time.Duration

	// Approver judges eligible prompts in ModeAuto (#1175). nil means
	// every auto-mode prompt goes to the Prompter, as in ModeAsk.
	Approver Approver

	// AutoEligible lists what the Approver may decide, in the policy
	// pattern grammar ("bash:go test *", "read_file:*"), built with
	// NewPolicy. Only a call its Match reports OutcomeAllow for is
	// eligible, so a deny rule in it carves calls out. nil or empty
	// makes nothing eligible: ModeAuto then behaves exactly like
	// ModeAsk.
	AutoEligible *Policy

	// ApproverInstructionsFile is the recipe's addition to the
	// approver's instructions. The gate keeps any call that names it
	// away from the approver, the way it does the control-plane files.
	ApproverInstructionsFile string

	// ApproverTaskFrom lists the caller identities whose injected
	// messages are the operator's task (permissions.auto.task_from).
	// The gate only holds it: the agent asks ApproverTaskSource when
	// it decides what a turn's task is.
	ApproverTaskFrom []string

	// AutoRefuseEscalation makes ModeAuto refuse, at once, every call it
	// would otherwise hand to the Prompter: one the Approver may not
	// judge, and one it passed on. The refusal carries the reason. For
	// a deployment where nobody answers prompts
	// (permissions.auto.escalation "refuse").
	AutoRefuseEscalation bool

	// Sandbox configures execution sandboxing and workspace write
	// containment (#651). Zero value defaults to mode="auto" (workspace
	// write containment in yolo/acceptEdits and host credential protection).
	Sandbox config.SandboxConfig
}

// New builds a Gate from the supplied options. The Mode defaults to
// "ask", as does ModeAuto with no ApprovalTimeout (see ValidateMode);
// missing Policy/Scope default to permissive empties.
func New(opts Options) *Gate {
	if opts.Mode == "" {
		opts.Mode = ModeAsk
	}
	if opts.Policy == nil {
		opts.Policy, _ = NewPolicy(nil, nil)
	}
	if opts.Scope == nil {
		opts.Scope, _ = NewPathScope("", "", nil)
	}
	if opts.BashSearchGate == "" {
		opts.BashSearchGate = config.BashSearchGateEnforce
	}
	if opts.Mode == ModeAuto && opts.ApprovalTimeout <= 0 {
		// The same refusal SetMode applies (decision 12). New cannot
		// return an error, so it builds the ask gate auto would have
		// been without its approver; FromConfig reports the cause.
		opts.Mode = ModeAsk
	}
	return &Gate{
		mode:                 opts.Mode,
		policy:               opts.Policy,
		scope:                opts.Scope,
		creds:                &credentialFiles{},
		prompter:             opts.Prompter,
		grants:               opts.GrantStore,
		sessionAllow:         make(map[string]struct{}),
		sessionAllowTools:    make(map[string]struct{}),
		sessionAllowVerbs:    make(map[string]struct{}),
		turnRefusals:         make(map[string]refusalKind),
		authorizedMutations:  make(map[string]mutationAuth),
		requireLiveCalls:     make(map[string]bool),
		requirePlanArtifact:  opts.RequirePlanArtifact,
		bashSearchGate:       opts.BashSearchGate,
		approvalTimeout:      opts.ApprovalTimeout,
		approver:             opts.Approver,
		autoEligible:         opts.AutoEligible,
		autoProtected:        protectedMentions(opts.ApproverInstructionsFile),
		approverInstructions: resolvedInstructionsPath(opts.ApproverInstructionsFile),
		autoTaskFrom:         identitySet(opts.ApproverTaskFrom),
		autoRefuseEscalation: opts.AutoRefuseEscalation,
		sandbox:              newSandbox(opts.Sandbox),
	}
}

// identitySet is ids as a set, or nil when there are none.
func identitySet(ids []string) map[string]struct{} {
	if len(ids) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

// FromConfig builds a Gate from a Config plus the resolved project root
// and user-global root. The Prompter is wired separately since it
// depends on whether we're running interactively or headless.
//
// Built-in allow bundles are merged on top of the configured Allow
// patterns: the read_only bundle is on by default and can be turned
// off with permissions.use_builtin_allow=false; additional bundles
// listed in permissions.builtin_allow_extras add to the merge. See
// builtin_allow.go for the bundle catalog.
//
// permissions.mode "auto" needs an approver, which FromConfig cannot
// build (pkg/permissions must not import pkg/models). A host that loads
// such a config wires one with SetApprover — approver.FromConfig builds
// it from permissions.auto — before the gate is used, as cmd/core-agent
// does. Without it the gate reports "auto" and asks a person about
// every call.
func FromConfig(cfg *config.Config, projectRoot, userRoot string, prompter Prompter) (*Gate, error) {
	useBuiltin := true
	if cfg.Permissions.UseBuiltinAllow != nil {
		useBuiltin = *cfg.Permissions.UseBuiltinAllow
	}
	builtin, err := ResolveBuiltinAllow(useBuiltin, cfg.Permissions.BuiltinAllowExtras)
	if err != nil {
		return nil, fmt.Errorf("permissions: %w", err)
	}
	builtinNormal, builtinPathScoped := splitBuiltinReadOnlyRules(builtin)
	merged := make([]string, 0, len(builtinNormal)+len(cfg.Permissions.Allow))
	merged = append(merged, builtinNormal...)
	merged = append(merged, cfg.Permissions.Allow...)
	policy, err := newPolicyWithPathScoped(merged, builtinPathScoped, cfg.Permissions.Deny)
	if err != nil {
		return nil, fmt.Errorf("permissions policy: %w", err)
	}
	entries := make([]pathEntry, 0, len(cfg.PathScope.Allow)+len(cfg.PathScope.AllowPaths)+1)
	for _, p := range cfg.PathScope.Allow {
		entries = append(entries, pathEntry{Pattern: p, Access: AccessReadWrite})
	}
	for _, e := range cfg.PathScope.AllowPaths {
		access, err := ParseAccess(e.Access)
		if err != nil {
			return nil, fmt.Errorf("permissions: path_scope.allow_paths[%s]: %w", e.Path, err)
		}
		entries = append(entries, pathEntry{Pattern: e.Path, Access: access})
	}
	vcsWorkspaceDir := ""
	if cfg.VCS.Enabled() {
		if absWS := cfg.VCS.EffectiveWorkspaceDir(projectRoot); absWS != "" {
			vcsWorkspaceDir = filepath.Clean(absWS)
			entries = append(entries, pathEntry{Pattern: strings.TrimRight(vcsWorkspaceDir, "/") + "/...", Access: AccessReadWrite})
			// The scope classifies a path by where it really is, so a
			// workspace_dir under a symbolic link (macOS /tmp, /var) needs
			// its resolved form too.
			if real, err := ResolvePath(vcsWorkspaceDir); err == nil && real != vcsWorkspaceDir {
				entries = append(entries, pathEntry{Pattern: strings.TrimRight(real, "/") + "/...", Access: AccessReadWrite})
			}
		}
	}
	scope, err := NewPathScopeFromEntries(projectRoot, userRoot, entries)
	if err != nil {
		return nil, err
	}
	mode := Mode(cfg.Permissions.Mode)
	if mode == "" {
		mode = ModeAsk
	}
	// Parsed here rather than trusted: config validation already
	// rejects a malformed duration, and a second error return from a
	// constructor beats a silent zero, which would read as "no bound"
	// — the exact posture the operator wrote the field to leave.
	approvalTimeout, err := cfg.Permissions.ResolvedApprovalTimeout()
	if err != nil {
		return nil, fmt.Errorf("permissions: %w", err)
	}
	if mode == ModeAuto && approvalTimeout <= 0 {
		return nil, fmt.Errorf("permissions: %w", ErrAutoNeedsApprovalTimeout)
	}
	autoEligible, err := autoEligibleFromConfig(cfg.Permissions.Auto)
	if err != nil {
		return nil, err
	}
	g := New(Options{
		Mode:             mode,
		Policy:           policy,
		Scope:            scope,
		Prompter:         prompter,
		AutoEligible:     autoEligible,
		ApproverTaskFrom: autoTaskFromConfig(cfg.Permissions.Auto),
		// Read here like the rest of the auto block, so no host has to
		// remember to wire it.
		AutoRefuseEscalation: cfg.Permissions.Auto.RefusesEscalation(),
		// PlanGateArmed, not the raw RequirePlanArtifact bool: advisory
		// mode registers record_plan and persists the artifact but must
		// never deny a mutating call on plan state.
		RequirePlanArtifact: cfg.Permissions.PlanGateArmed(),
		BashSearchGate:      cfg.Safety.BashSearchGate,
		ApprovalTimeout:     approvalTimeout,
		Sandbox:             cfg.Safety.SandboxConfig(),
	})
	// Derived from config here, not wired by the host, so every gate a
	// config builds protects the files that config makes the daemon
	// read a credential from — no wiring site can forget it (#1201).
	// The process-wide copy is for the instruction loader, which takes
	// no gate: a library host that builds its gate here gets the
	// @include refusal too. Add-only and idempotent.
	g.vcsWorkspaceDir = vcsWorkspaceDir
	g.ProtectCredentialFiles(cfg.CredentialFiles()...)
	g.protectVCSTokenFiles(cfg.VCSCredentialFiles()...)
	stateFiles := config.ProtectedStateFiles(userRoot, "")
	g.ProtectCredentialFiles(stateFiles...)
	childenv.WithholdFiles(cfg.CredentialFiles()...)
	childenv.WithholdFiles(cfg.VCSCredentialFiles()...)
	childenv.WithholdFiles(stateFiles...)
	if len(cfg.Tools.Policies) > 0 {
		classes := make(map[string]ToolClass, len(cfg.Tools.Policies))
		for _, p := range cfg.Tools.Policies {
			if p.Mutating == nil {
				continue
			}
			if *p.Mutating {
				classes[p.Name] = ClassMutating
			} else {
				classes[p.Name] = ClassReadOnly
			}
		}
		if len(classes) > 0 {
			g.SetToolClasses(classes)
		}
	}
	return g, nil
}

// autoEligibleFromConfig builds the approver's eligible list from
// permissions.auto.eligible, or nil when there is none. The
// instructions file is not set here: it resolves against the agents
// dir, which FromConfig is not given (see SetApprover).
func autoEligibleFromConfig(auto *config.AutoApproverConfig) (*Policy, error) {
	if auto == nil {
		return nil, nil
	}
	patterns, err := ResolveAutoEligible(auto.Eligible, auto.EligibleBundles)
	if err != nil {
		return nil, err
	}
	if len(patterns) == 0 {
		return nil, nil
	}
	p, err := NewPolicy(patterns, nil)
	if err != nil {
		return nil, fmt.Errorf("permissions.auto.eligible: %w", err)
	}
	return p, nil
}

// autoTaskFromConfig is permissions.auto.task_from, or nil.
func autoTaskFromConfig(auto *config.AutoApproverConfig) []string {
	if auto == nil {
		return nil
	}
	return auto.TaskFrom
}

// Mode reports the active permission mode. Acquires g.mu to pair
// with SetMode's writer — without the read lock, SetMode would race
// with every other mode reader (gateRequest, promptForPath,
// ToolGateState).
func (g *Gate) Mode() Mode {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.mode
}

// SetMode replaces the gate's permission mode at runtime. Used by
// the embedded TUI when the operator cycles the permission-mode
// chip (R-PERM-6 in core-tui). A mode ValidateMode refuses is
// silently ignored, so a future TUI value can't smuggle in semantics
// the gate doesn't recognize, and ModeAuto can't be entered on a gate
// with no approval timeout.
func (g *Gate) SetMode(m Mode) {
	if g.switchableTo(m) != nil {
		return
	}
	g.mu.Lock()
	g.mode = m
	if m == ModePlan {
		g.clearSessionGrantsLocked()
	}
	if m != ModeYolo && g.mutatingMode == MutatingModeApply {
		g.mutatingMode = MutatingModeRequireApproval
	}
	g.mu.Unlock()
}

// SwapMode is SetMode that also returns the mode it replaced, read
// under the same lock so two concurrent changes each report the
// transition they actually made — which is what an audit row of
// "from → to" needs. A mode ValidateMode refuses changes nothing and
// returns the current mode.
func (g *Gate) SwapMode(m Mode) (previous Mode) {
	valid := g.switchableTo(m) == nil
	g.mu.Lock()
	defer g.mu.Unlock()
	previous = g.mode
	if valid {
		g.mode = m
		if m == ModePlan {
			g.clearSessionGrantsLocked()
		}
		if m != ModeYolo && g.mutatingMode == MutatingModeApply {
			g.mutatingMode = MutatingModeRequireApproval
		}
	}
	return previous
}

// clearSessionGrantsLocked clears per-session standing grants when
// transitioning into ModePlan so prior grants cannot bypass plan mode (#1749).
func (g *Gate) clearSessionGrantsLocked() {
	g.sessionAllow = make(map[string]struct{})
	g.sessionAllowTools = make(map[string]struct{})
	g.sessionAllowVerbs = make(map[string]struct{})
}

// switchableTo is whether a running gate may change into m: ValidateMode,
// and for ModeAuto also an approver (AutoSelectable). Auto with no
// approver decides nothing, so a switch into it would put a chip
// reading "auto" in front of a gate that asks a person about every
// call. A gate built in auto by New keeps it: an approver can still be
// wired with SetApprover before the gate is used, as cmd/core-agent does.
func (g *Gate) switchableTo(m Mode) error {
	if m == ModeAuto {
		return g.AutoSelectable()
	}
	return g.ValidateMode(m)
}

// DeriveForSession returns a per-session sub-gate derived from this
// (template) gate. The sub-gate shares the template's daemon-wide
// configuration by reference — Policy, PathScope, requirePlanArtifact
// — and carries its own per-session mutable state: sessionAllow /
// sessionAllowTools / sessionAllowVerbs / approvals / planRecorded
// start empty, and Mode is copied so per-session SetMode (e.g., a
// TUI chip toggle) doesn't bleed into the template or sibling sessions.
//
// prompter is the per-session interactive handler — typically the
// HTTP-driven broker for an attach-mode session, or stdin for a
// local interactive run. nil disables interactive prompting on this
// sub-gate (ask-mode calls then fail with ErrNoPrompter, same as a
// directly-constructed Gate without a prompter).
//
// sessionID is stored for diagnostics; an empty string is accepted
// for back-compat with callers that haven't threaded it through yet.
//
// Patterns added at runtime through AddAllowPatterns /
// AddDenyPatterns go to the sub-gate's own sessionPolicy, so /allow,
// /deny and POST /perms/allow|deny change this session only (#1176).
//
// Limitations (documented because operators read this surface):
//   - An "allow always" answer (DecisionAllowAlways) is still
//     daemon-wide: a non-path grant is installed in the shared
//     Policy, a path grant in the shared PathScope, and both persist
//     through the shared GrantStore, which reloads them for every
//     session after a restart. "Always" means beyond this session.
//
// The typical operator model is "one config, many users" with
// per-user authorization on top of a shared substrate.
func (template *Gate) DeriveForSession(sessionID string, prompter Prompter) *Gate {
	template.mu.Lock()
	mode := template.mode
	toolClasses := template.toolClasses
	mutatingMode := template.mutatingMode
	sandbox := template.sandbox
	template.mu.Unlock()
	return &Gate{
		sessionID:     sessionID,
		mode:          mode,
		toolClasses:   toolClasses,
		mutatingMode:  mutatingMode,
		policy:        template.policy,
		sessionPolicy: &Policy{},
		scope:         template.scope,
		// Shared, not copied: a session whose gate dropped this could
		// read the bearer table that authenticates every caller.
		creds:               template.creds,
		prompter:            prompter,
		grants:              template.grants,
		sessionAllow:        make(map[string]struct{}),
		sessionAllowTools:   make(map[string]struct{}),
		sessionAllowVerbs:   make(map[string]struct{}),
		turnRefusals:        make(map[string]refusalKind),
		authorizedMutations: make(map[string]mutationAuth),
		requireLiveCalls:    make(map[string]bool),
		requirePlanArtifact: template.requirePlanArtifact,
		// Inherited, not defaulted: a sub-gate that dropped this would
		// leave the search gate off for every daemon-created session
		// while --print-config still reported it on.
		bashSearchGate: template.bashSearchGate,
		// Inherited for the same reason, and it matters more here:
		// DeriveForSession is how the DAEMON makes gates, and the daemon
		// is the deployment that has nobody at a terminal. A sub-gate
		// that defaulted this back to zero would leave the unbounded
		// wait in place for exactly the sessions it was configured to
		// bound.
		approvalTimeout:   template.approvalTimeout,
		nativeSearchTools: template.nativeSearchTools,
		registeredTools:   template.registeredTools,
		// Also inherited: the catalog is daemon-wide, so a sub-gate
		// that dropped this would make record_plan stop naming what it
		// unblocked for exactly the sessions an operator is watching.
		planGatedTools: template.planGatedToolSet(),
		// The approver's configuration is daemon-wide (#1175 decision
		// 14): a sub-gate that dropped it would put every auto-mode
		// session's eligible calls in front of a person, and one that
		// dropped autoProtected would let the approver see calls the
		// template keeps from it.
		approver:      template.approver,
		autoEligible:  template.autoEligible,
		autoProtected: template.autoProtected,
		// And a sub-gate that dropped this would let any session's
		// model rewrite the approver's instructions with an ordinary
		// write prompt, or none at all in yolo.
		approverInstructions: template.approverInstructions,
		// Read-only after construction, so shared by reference. A
		// sub-gate without it would give its session no task, and
		// every eligible call there would escalate.
		autoTaskFrom: template.autoTaskFrom,
		// Daemon-wide like the rest of the approver's configuration. A
		// sub-gate that dropped it would put back, for exactly the
		// daemon's sessions, the wait for a person the operator said
		// is not there.
		autoRefuseEscalation: template.autoRefuseEscalation,
		sandbox:              sandbox,
		// The vcs_* tools clone where the scope expects them; a sub-gate
		// that dropped this would send them to a different root (#1490).
		vcsWorkspaceDir: template.vcsWorkspaceDir,
	}
}

// planGatedToolSet returns the raw set under lock, for DeriveForSession.
// Shares the map by reference: registration happens at startup, before
// any session is derived, and RegisterPlanGatedTools copy-on-writes so
// a late registration can't race a reader.
func (g *Gate) planGatedToolSet() map[string]bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.planGatedTools
}

// RegisterPlanGatedTools tells the gate which tool names this build
// actually registered, so operator- and model-facing text can name the
// set plan-first gating covers instead of asserting a category (#747).
// Names in planExemptTools are dropped — the caller declares what it
// registered and the gate decides what that means, the same split
// SetNativeSearchTools uses.
//
// Additive, and safe to call more than once: the built-ins land at
// tools.Build time and each namespaced toolset (mcp, skill) registers
// as it is wrapped, which happens at several points during startup.
// Calling it with no names still marks the set as known — that is how
// a host says "I registered nothing plan-gated", which is a true and
// useful thing for record_plan to be able to report.
func (g *Gate) RegisterPlanGatedTools(names ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	// Copy-on-write: DeriveForSession hands the map out by reference.
	next := make(map[string]bool, len(g.planGatedTools)+len(names))
	for k, v := range g.planGatedTools {
		next[k] = v
	}
	for _, n := range names {
		if n == "" || planExemptTools[n] {
			continue
		}
		next[n] = true
	}
	g.planGatedTools = next
}

// PlanGatedTools returns the registered plan-gated tool names, sorted.
// known is false when no host ever called RegisterPlanGatedTools, which
// callers must render as "can't say" rather than "nothing" — see the
// field comment. known is true with an empty slice when the host did
// call it and every name it registered was exempt.
func (g *Gate) PlanGatedTools() (names []string, known bool) {
	g.mu.Lock()
	set := g.planGatedTools
	g.mu.Unlock()
	if set == nil {
		return nil, false
	}
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, true
}

// SessionID returns the session identifier this gate was derived for,
// or "" when the gate was built directly via New / FromConfig (i.e.,
// it IS the template). Useful for diagnostics; not exposed in the
// JSON Snapshot.
func (g *Gate) SessionID() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sessionID
}

// MarkPlanRecorded flips the per-gate planRecorded flag. Called by
// the record_plan tool's handler after the plan artifact has been
// written. Idempotent — calling twice is harmless.
//
// After this returns, subsequent mutating tool calls bypass the
// plan-first pre-check and resume the configured Mode's normal
// gating semantics.
func (g *Gate) MarkPlanRecorded() {
	g.MarkPlanRecordedOnce()
}

// MarkPlanRecordedOnce is MarkPlanRecorded plus the answer to "did
// this call open the gate?" — true only for the transition, false if a
// plan was already recorded.
//
// It exists because reading IsPlanRecorded and then marking is two
// operations, and ADK dispatches a turn's function calls concurrently:
// two record_plan calls in one turn could both observe an unset flag
// and both announce an unblock that only happened once. record_plan
// uses the answer to decide whether to announce at all (#906) — a
// re-announcement of a transition that didn't happen is what a loop
// reads as progress.
func (g *Gate) MarkPlanRecordedOnce() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	opened := !g.planRecorded
	g.planRecorded = true
	return opened
}

// ClearPlanRecorded resets the per-gate planRecorded flag. Called
// by the /replan slash handler when the operator rejects the
// current plan; the model is forced back through record_plan
// before any further mutating tool call.
func (g *Gate) ClearPlanRecorded() {
	g.mu.Lock()
	g.planRecorded = false
	g.mu.Unlock()
}

// IsPlanRecorded reports whether a plan has been recorded this
// session. Exposed so the TUI can render a "plan recorded" badge
// and so /replan can short-circuit if no plan exists to revoke.
func (g *Gate) IsPlanRecorded() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.planRecorded
}

// PlanRequired reports whether RequirePlanArtifact was set at
// construction. Exposed so TUI / config-introspection code can tell
// the difference between "no plan recorded but it's not required"
// and "no plan recorded and we're gated".
func (g *Gate) PlanRequired() bool {
	// Read-only after construction; no lock needed.
	return g.requirePlanArtifact
}

// planFirstDenial returns a non-nil error if the plan-first gating
// rule blocks this tool call. Called early in gateRequest and
// promptForPath so the pre-check runs BEFORE mode-based logic —
// even ModeYolo denies until the plan is recorded.
//
// Returns nil (allow continuation) in four cases:
//  1. RequirePlanArtifact wasn't set at construction.
//  2. The tool is in planExemptTools (research tools + record_plan).
//  3. The caller classified this call read-only. Plan-first gates
//     MUTATION; a read is research, and research is what produces the
//     plan. Built-in reads get this from planExemptTools by name; the
//     parameter is how a namespaced toolset — where the only name the
//     gate ever sees is the namespace, "mcp" — says the same thing per
//     call (#693). Callers pass the tools.IsReadOnlyTool verdict, which
//     is fail-safe mutating for anything that hasn't declared itself.
//  4. A plan has already been recorded this session.
func (g *Gate) planFirstDenial(toolName string, readOnly bool) error {
	if !g.requirePlanArtifact {
		return nil
	}
	if readOnly || planExemptTools[toolName] {
		return nil
	}
	g.mu.Lock()
	recorded := g.planRecorded
	g.mu.Unlock()
	if recorded {
		return nil
	}
	return denial(ErrPlanRequired, "%s denied: plan-first mode requires record_plan to be called before any mutating tool. Call record_plan(plan: <your-markdown-plan>) first, then retry", toolName)
}

// livePrompter is optionally implemented by Prompters whose interactive
// channel is only live when an operator client is currently attached (for
// example attach.PromptBroker with at least one active /perms/stream
// subscriber).
type livePrompter interface {
	HasLiveSubscribers() bool
}

func (g *Gate) currentPrompter() Prompter {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	p := g.prompter
	g.mu.Unlock()
	return p
}

// HasPrompter reports whether an interactive Prompter is wired. False
// means an ask-mode call would fail with ErrNoPrompter rather than
// reach a human — useful for callers (e.g. autonomous drivers) that
// want to fail fast at startup instead of on the first tool call.
func (g *Gate) HasPrompter() bool { return g.currentPrompter() != nil }

// HasLiveInteractivePrompter reports whether a live interactive prompter
// can answer a permission prompt right now (e.g., a local TUI/stdin prompter,
// or an attach.PromptBroker with at least one active /perms/stream
// subscriber). Returns false when no prompter is configured or when a remote
// broker has no attached subscribers.
func (g *Gate) HasLiveInteractivePrompter() bool {
	p := g.currentPrompter()
	if p == nil {
		return false
	}
	if lp, ok := p.(livePrompter); ok {
		return lp.HasLiveSubscribers()
	}
	return true
}

// ResolveSessionGate returns the per-session sub-gate attached to ctx via
// WithSessionGate, falling back to g when none is present.
func (g *Gate) ResolveSessionGate(ctx context.Context) *Gate {
	return g.resolveSessionGate(ctx)
}

// SetPrompter swaps the gate's interactive prompter. Used when the
// process changes UI mode mid-startup — e.g. core-agent's main.go
// constructs the gate with a stdin prompter for the headless path,
// then the TUI replaces it with one that sends messages into the
// bubble-tea program. Set to nil to disable interactive prompting
// (ask-mode calls then fail with ErrNoPrompter).
func (g *Gate) SetPrompter(p Prompter) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.prompter = p
	g.mu.Unlock()
}

// SetGrantStore swaps the gate's grant persistence backend. Mirrors
// SetPrompter for hosts that construct the gate before the store's
// dependencies (e.g. the resolved .agents dir) are known. Set to nil
// to disable persistence — DecisionAllowAlways grants then apply for
// the process lifetime only.
func (g *Gate) SetGrantStore(s GrantStore) { g.grants = s }

// SetApprover wires ModeAuto's approver and its instructions file
// (Options.Approver and Options.ApproverInstructionsFile), for hosts
// that build the gate with FromConfig before the approver's model is
// resolved. Like SetGrantStore it is construction-time only: call it
// before DeriveForSession, which is how sub-gates inherit both, and
// before any check runs.
//
// instructionsFile joins the privilege-bearing tier whether or not a
// is nil: writes to it take the control-plane approval, and the
// approver never judges a call that names it.
func (g *Gate) SetApprover(a Approver, instructionsFile string) {
	g.approver = a
	g.autoProtected = protectedMentions(instructionsFile)
	g.approverInstructions = resolvedInstructionsPath(instructionsFile)
}

// ApproverTaskSource reports whether a message from identity, which
// authenticated as that identity directly, is the operator's task
// (permissions.auto.task_from, #1175 decision 6). "" is never one.
// Nil-safe.
func (g *Gate) ApproverTaskSource(identity string) bool {
	if g == nil || identity == "" {
		return false
	}
	_, ok := g.autoTaskFrom[identity]
	return ok
}

// AddAllowPatterns extends the live policy with additional allow
// patterns and is safe to call concurrently with in-flight Match
// calls. Used by the TUI's /allow slash command to make new
// permissions take effect immediately rather than only after a
// restart. Returns the same error shape as NewPolicy when a pattern
// is malformed. On a DeriveForSession sub-gate the patterns apply to
// that session only.
func (g *Gate) AddAllowPatterns(patterns []string) error {
	return g.runtimePolicy().AddAllow(patterns)
}

// AddDenyPatterns is the symmetric extension for deny entries, used
// by /deny. Deny always wins in Match so adding here can override a
// previously-allowed pattern mid-session, including one in the shared
// policy.
func (g *Gate) AddDenyPatterns(patterns []string) error {
	return g.runtimePolicy().AddDeny(patterns)
}

// runtimePolicy is where runtime-added patterns go.
func (g *Gate) runtimePolicy() *Policy {
	if g.sessionPolicy != nil {
		return g.sessionPolicy
	}
	return g.policy
}

func (g *Gate) effectiveWorkDir(ctx context.Context) string {
	if wd := WorkDirFromContext(ctx); wd != "" {
		return wd
	}
	if g != nil && g.scope != nil && len(g.scope.rwRoots) > 0 {
		return g.scope.rwRoots[0]
	}
	return ""
}

// matchPolicy is Policy.Match over the shared policy and this
// session's own patterns together. A deny in either wins, so a
// session-level deny narrows a shared allow; then an allow in either.
func (g *Gate) matchPolicy(tool, key string) Outcome {
	return g.matchPolicyInDir(tool, key, "")
}

func (g *Gate) matchPolicyInCtx(ctx context.Context, tool, key string) Outcome {
	var pathAllowed func(string) bool
	if tool == "bash" {
		pathAllowed = func(cmd string) bool {
			return g.bashReadOnlyPathsAllowed(ctx, cmd)
		}
	}
	return g.matchPolicyInDirWithPathCheck(tool, key, g.effectiveWorkDir(ctx), pathAllowed)
}

func (g *Gate) matchPolicyInDir(tool, key, baseDir string) Outcome {
	return g.matchPolicyInDirWithPathCheck(tool, key, baseDir, nil)
}

func (g *Gate) matchPolicyInDirWithPathCheck(tool, key, baseDir string, pathAllowed func(string) bool) Outcome {
	shared := g.policy.matchInDirWithPathCheck(tool, key, baseDir, pathAllowed)
	if g.sessionPolicy == nil || shared == OutcomeDeny {
		return shared
	}
	switch g.sessionPolicy.matchInDirWithPathCheck(tool, key, baseDir, pathAllowed) {
	case OutcomeDeny:
		return OutcomeDeny
	case OutcomeAllow:
		return OutcomeAllow
	}
	return shared
}

// Scope exposes the path scope. Callers that mutate the scope should
// also persist the change via the config layer.
func (g *Gate) Scope() *PathScope { return g.scope }

// VCSWorkspaceDir returns the absolute vcs.workspace_dir that FromConfig
// resolved against its project root and added to the path scope, or ""
// when the gate was not built from a config with vcs enabled. The vcs_*
// tools clone under this directory so the two cannot disagree about a
// relative workspace_dir (#1490).
func (g *Gate) VCSWorkspaceDir() string {
	if g == nil {
		return ""
	}
	return g.vcsWorkspaceDir
}

// resolveSessionGate returns the per-session sub-gate threaded on
// ctx via permissions.WithSessionGate, falling back to g itself when
// no override is present. The single-line check at the top of every
// public Check* method is how tool wrappers constructed against the
// daemon-wide template gate route their permission checks through
// the per-session sub-gate's prompter (the per-session attach
// broker) without each tool having to know about session gating.
//
// The sg != g guard prevents the trivial self-loop when a session
// gate calls its own Check* method (which would recurse into
// itself); any other "chained" override case isn't possible in our
// architecture because WithSessionGate is only called once per turn
// by agent.Run.
func (g *Gate) resolveSessionGate(ctx context.Context) *Gate {
	if sg, ok := SessionGateFromContext(ctx); ok && sg != g {
		return sg
	}
	return g
}

// CheckPolicyDeny returns a non-nil error if a configured or session-scoped
// deny rule matches (tool, key), or if the gate is in 'plan' mode. Used by
// read-only VCS metadata tools (vcs_capabilities, vcs_proposal_view,
// vcs_proposal_list) that do not touch a local path and do not prompt in 'ask'
// mode unless explicitly denied (#1490).
func (g *Gate) CheckPolicyDeny(ctx context.Context, toolName, key string) error {
	g = g.resolveSessionGate(ctx)
	if g.matchPolicy(toolName, key) == OutcomeDeny {
		return fmt.Errorf("%s denied by config policy: %q", toolName, key)
	}
	if g.Mode() == ModePlan {
		return denial(ErrPlanMode, "%s denied: tool execution disabled in 'plan' mode — cycle the permission chip (Shift+Tab) to leave plan mode", toolName)
	}
	return nil
}

// CheckGeneric gates an arbitrary tool call (used by MCP and skill
// toolsets, where we don't have a dedicated Check<Tool> method).
//
// toolName is the namespace under which policy lookups happen
// (typically "mcp" or "skill"); key is the human-readable detail
// shown in prompts (typically the tool's full namespaced name plus
// a brief argument summary).
//
// A DecisionAllowSessionTool grant made through this entry point is
// keyed by toolName (the whole namespace). Prefer CheckToolCall for
// namespaced toolsets so the grant is scoped per underlying tool.
func (g *Gate) CheckGeneric(ctx context.Context, toolName, key string) error {
	return g.checkGeneric(ctx, toolName, key, nil)
}

func (g *Gate) checkGeneric(ctx context.Context, toolName, key string, args lazyArgs) error {
	g = g.resolveSessionGate(ctx)
	return g.gateRequest(ctx, PromptKindGeneric, toolName, key, toolName, key, toolName, false, args)
}

// CheckToolCall gates a call to a specific tool within a namespaced
// toolset (MCP, skills). namespace is the policy bucket used for
// allow/deny lookups ("mcp"/"skill"); tool is the underlying tool's
// name; key is the prompt detail (typically tool + arg summary).
//
// Unlike CheckGeneric, a DecisionAllowSessionTool grant here is keyed
// per underlying tool ("<namespace>/<tool>"), so "allow every call to
// this tool for the session" trusts only the tool the user actually
// saw named in the prompt — not every tool from every MCP server or
// the whole skills surface (#379). Policy allow/deny matching still
// uses namespace, preserving the "mcp:<tool>" / "skill:<tool>"
// pattern grammar.
func (g *Gate) CheckToolCall(ctx context.Context, namespace, tool, key string) error {
	return g.checkToolCall(ctx, namespace, tool, key, false, nil)
}

// CheckReadOnlyToolCall is CheckToolCall for a call the caller has
// classified read-only (tools.IsReadOnlyTool). Everything about the
// check is identical except plan-first gating, which the classification
// exempts: plan-first is a rule about mutating before there is a plan,
// and a namespaced toolset is the one place the gate can't tell reads
// from writes on its own, because the only name it sees is the
// namespace (#693).
//
// It is a sibling rather than a fifth parameter on CheckToolCall
// because pkg/permissions is inside the stability promise — hosts
// embedding the gate keep compiling, and a caller that doesn't know
// about dispatch classes keeps getting the conservative answer.
//
// Policy allow/deny, permission mode, and prompting are untouched: a
// read-only MCP tool in ask mode still prompts.
func (g *Gate) CheckReadOnlyToolCall(ctx context.Context, namespace, tool, key string) error {
	return g.checkToolCall(ctx, namespace, tool, key, true, nil)
}

func (g *Gate) checkToolCall(ctx context.Context, namespace, tool, key string, readOnly bool, args lazyArgs) error {
	g = g.resolveSessionGate(ctx)
	return g.gateRequest(ctx, PromptKindGeneric, namespace, key, namespace, key, sessionToolKey(namespace, tool), readOnly, args)
}

// sessionToolKey builds the per-underlying-tool session-grant key for
// a namespaced toolset. The "/" separator can't appear in a bare
// namespace, so the key is unambiguous and stable across grant and
// check time (#379).
func sessionToolKey(namespace, tool string) string {
	return namespace + "/" + tool
}

// CheckBash gates a bash invocation. The built-in denylist is checked
// first; it is not overridable by config, but it is best-effort
// defense-in-depth, NOT a security boundary — a small pattern set that
// is trivially evadable (see denylist.go). Then the search gate (#158)
// refuses search-shaped commands in enforce mode. After that, policy +
// mode determine whether the call needs a prompt. For a real bash
// boundary, run in allow/ask mode with an explicit allowlist rather
// than relying on the denylist.
func (g *Gate) CheckBash(ctx context.Context, command string) error {
	return g.checkBash(ctx, command, nil)
}

func (g *Gate) checkBash(ctx context.Context, command string, args lazyArgs) error {
	g = g.resolveSessionGate(ctx)
	command = strings.TrimSpace(command)
	if err := g.credentialBashDenial(command); err != nil {
		return err
	}
	if denied, reason := IsBashDenied(command); denied {
		return fmt.Errorf("bash refused: %s", reason)
	}
	if err := g.checkSandboxBash(ctx, command); err != nil {
		return err
	}
	if g.bashSearchGate == config.BashSearchGateEnforce {
		if binary, native, hit := SearchShapedCommand(command); hit && g.nativeRegistered(native) {
			return fmt.Errorf("bash refused: %s", SearchGateMessage(binary, native))
		}
	}
	// Defense-in-depth control-plane protection for bash (#1749): parse
	// redirection and mutating-verb targets via mvdan.cc/sh/v3 and route
	// control-plane targets through checkControlPlaneWriteBash in every mode
	// (including yolo and matching allow grants). Runs AFTER sandbox/search
	// checks and checks config deny on the full command before prompting
	// with the full command text. AST extraction complements OS sandboxing
	// and is not a substitute for it against variable/glob indirection or
	// arbitrary interpreters such as `python3 -c`.
	if targets := g.findBashControlPlaneTargets(ctx, command); len(targets) > 0 {
		return g.checkControlPlaneWriteBash(ctx, command, targets, args)
	}
	return g.gateRequest(ctx, PromptKindBash, "bash", command, "bash", command, "bash", false, args)
}

// BashSearchGate reports the resolved search-gate posture.
func (g *Gate) BashSearchGate() string { return g.bashSearchGate }

// SetNativeSearchTools tells the gate which native search tools the
// host registered, keyed by tool name ("grep", "glob"). Called by
// tools.Build at construction time, before the gate serves a call, so
// no lock is taken — mirrors SetPrompter / SetGrantStore.
func (g *Gate) SetNativeSearchTools(registered map[string]bool) {
	g.nativeSearchTools = registered
}

// NativeSearchTools returns what SetNativeSearchTools was given, so a
// host that built its catalog against a derived gate can forward the
// same knowledge to the template every later session derives from.
func (g *Gate) NativeSearchTools() map[string]bool { return g.nativeSearchTools }

// SetRegisteredTools tells the gate which built-in tools the host
// registered, so description text can drop cross-references to tools
// that aren't there. Same timing contract as SetNativeSearchTools:
// called by tools.Build at construction, before the gate serves a
// call, so no lock is taken.
func (g *Gate) SetRegisteredTools(registered map[string]bool) {
	g.registeredTools = registered
}

// RegisteredTools returns what SetRegisteredTools was given, so a host
// that built its catalog against a derived gate can forward the same
// knowledge to the template every later session derives from.
func (g *Gate) RegisteredTools() map[string]bool { return g.registeredTools }

// HasTool reports whether name is registered in this build, for
// description text that would otherwise point the model at a tool it
// cannot call. Unset map means "assume registered" — an unconfigured
// gate must not silently strip every cross-reference.
//
// Only ask about tools tools.Build registers; see registeredTools.
func (g *Gate) HasTool(name string) bool {
	// Nil-receiver-safe: bashDescription and friends already tolerate a
	// nil gate, and "assume registered" is the same answer an unset map
	// gives — a description must never lose text just because a caller
	// wired tools without a gate.
	if g == nil || g.registeredTools == nil {
		return true
	}
	return g.registeredTools[name]
}

func (g *Gate) nativeRegistered(name string) bool {
	if g.nativeSearchTools == nil {
		return true
	}
	return g.nativeSearchTools[name]
}

// ActiveSearchBinaries lists the search binaries this gate would
// actually act on — the gated set minus any whose native replacement
// isn't registered. Empty means the gate is inert no matter what the
// posture says, which is a thing operator-facing output should be able
// to state plainly rather than let an operator infer.
func (g *Gate) ActiveSearchBinaries() []string {
	out := make([]string, 0, len(searchBinaries))
	for _, name := range SearchGatedBinaries() {
		if g.nativeRegistered(searchBinaries[name]) {
			out = append(out, name)
		}
	}
	return out
}

// ActiveNativeSearchTools lists the native tools ActiveSearchBinaries
// would redirect to, deduped and sorted. Operator- and model-facing
// text uses this rather than a literal "grep/glob" so a build that
// registered only one of them doesn't advertise the other.
func (g *Gate) ActiveNativeSearchTools() []string {
	var out []string
	seen := map[string]bool{}
	for _, name := range g.ActiveSearchBinaries() {
		native := searchBinaries[name]
		if seen[native] {
			continue
		}
		seen[native] = true
		out = append(out, native)
	}
	sort.Strings(out)
	return out
}

// BashSearchNotice returns the advisory text for a search-shaped
// command in "warn" mode, or "" when the gate is not in warn mode or
// the command isn't search-shaped.
//
// Warn mode needs a channel back to the model, and the tool result is
// the one that already exists and is guaranteed in-context on the very
// next inference — the whole point of #158 is feedback at the moment
// of the wrong choice, and a notice delivered a turn later is a notice
// delivered after the model has already built on the result. Callers
// (the bash tool) attach this to their output; CheckBash itself stays
// a pure allow/deny so hooks and other callers are unaffected.
//
// Resolves the ctx session gate for the same reason CheckBash does:
// in a multi-session daemon the shared bash tool closes over the
// daemon's gate, and the advice has to come from the gate that would
// have made the decision.
func (g *Gate) BashSearchNotice(ctx context.Context, command string) string {
	g = g.resolveSessionGate(ctx)
	if g.bashSearchGate != config.BashSearchGateWarn {
		return ""
	}
	binary, native, hit := SearchShapedCommand(strings.TrimSpace(command))
	if !hit || !g.nativeRegistered(native) {
		return ""
	}
	return SearchGateMessage(binary, native)
}

// CheckFileRead gates a read-only file operation. An allow-list
// entry that grants read (r or rw) short-circuits the prompt;
// write-only entries (w) for the same path still escalate via
// promptForPath.
func (g *Gate) CheckFileRead(ctx context.Context, toolName, path string) error {
	g = g.resolveSessionGate(ctx)
	path = resolveAgainstWorkDir(ctx, path)
	// Scope is consulted BEFORE any per-tool session grant (#380): a
	// session-tool grant may suppress the mode prompt for in-scope
	// operations, but it must not silently drop the path boundary and
	// let the tool read arbitrary out-of-scope files. In-scope reads
	// already pass without a prompt; out-of-scope reads still escalate
	// via promptForPath even when the tool is trusted for the session.
	if err := g.credentialFileDenial(toolName, path); err != nil {
		return err
	}
	if wt := IsolatedWorktreeFromContext(ctx); wt != "" {
		if abs, err := ResolvePath(path); err == nil && isInsideWorktree(abs, wt) {
			return nil
		}
	}
	access, err := g.scope.AccessFor(path)
	if err != nil {
		return err
	}
	if access.Allows(AccessRead) {
		return nil
	}
	return g.promptForPath(ctx, toolName, path, AccessRead)
}

// CheckFileWrite gates a mutating file operation. Paths the scope
// grants write to (w or rw) still go through mode-aware approval
// (ask mode prompts; allow/yolo proceed unless deny rule hits).
// Paths not covered for writes — even if the same scope entry
// permits reads — escalate via the path-scope prompt.
func (g *Gate) CheckFileWrite(ctx context.Context, toolName, path string) error {
	return g.checkFileWrite(ctx, toolName, path, nil)
}

func (g *Gate) checkFileWrite(ctx context.Context, toolName, path string, args lazyArgs) error {
	g = g.resolveSessionGate(ctx)
	path = resolveAgainstWorkDir(ctx, path)
	// A credential file is refused before anything else, the
	// control-plane tier included: that tier can still be approved, and
	// a model that could write the bearer table could add its own token.
	if err := g.credentialFileDenial(toolName, path); err != nil {
		return err
	}
	if err := g.checkSandboxProtectedWrite(toolName, path); err != nil {
		return err
	}
	// Control-plane classification runs next, on the symlink-
	// resolved path, before any mode/session/allowlist short-circuit,
	// so a write (or a symlink laundering one) to any boot-loaded or
	// host-steering control-plane file cannot be auto-approved by yolo,
	// acceptEdits, a session-tool grant, or an allowlist entry (#378, #1354).
	//
	// The approver's instructions file is in the same tier (#1175
	// decision 7): it steers the gate, so a model that could rewrite it
	// could approve its own next calls.
	if resolved, err := ResolvePath(path); err == nil && (isControlPlanePath(resolved) || g.isApproverInstructions(resolved)) {
		return g.checkControlPlaneWrite(ctx, toolName, resolved)
	}
	// Scope is consulted BEFORE the per-tool session grant (#380).
	// An out-of-scope write always escalates via promptForPath, even
	// when the tool is trusted for the session — the grant suppresses
	// the mode prompt for in-scope writes only, it does not widen the
	// path boundary.
	var (
		access Access
		err    error
	)
	if wt := IsolatedWorktreeFromContext(ctx); wt != "" {
		if abs, rerr := ResolvePath(path); rerr == nil {
			if isInsideWorktree(abs, wt) {
				access = AccessReadWrite
			} else if g.scope != nil && g.scope.matchesProjectRootOnly(abs) {
				return fmt.Errorf("%s refused: subagent is isolated in worktree %q and cannot write to shared parent tree path %q; write to a relative path or inside %q", toolName, wt, path, wt)
			}
		} else if lexAbs, lerr := filepath.Abs(expandUser(strings.TrimSpace(path))); lerr == nil {
			lexAbs = filepath.Clean(lexAbs)
			if !isInsideWorktree(lexAbs, wt) && g.scope != nil && g.scope.matchesProjectRootOnly(lexAbs) {
				return fmt.Errorf("%s refused: subagent is isolated in worktree %q and cannot write to shared parent tree path %q; write to a relative path or inside %q", toolName, wt, path, wt)
			}
		}
	}
	if access == AccessNone {
		access, err = g.scope.AccessFor(path)
		if err != nil {
			return err
		}
	}
	if !access.Allows(AccessWrite) {
		return g.promptForPath(ctx, toolName, path, AccessWrite)
	}
	return g.gateRequest(ctx, PromptKindFileWrite, toolName, path, toolName, path, toolName, false, args)
}

// checkControlPlaneWrite is the elevated gate for privilege-bearing
// control-plane files (#378). It deliberately bypasses every
// auto-approval path: mode (yolo/acceptEdits), session/verb/tool
// grants, allowlist entries, and built-in bundles are all ignored.
// A configured deny rule still wins (deny is always maximal), the
// plan-first pre-check still applies, and otherwise the write
// requires a fresh interactive approval every time. With no prompter
// wired the write is denied with a clear, actionable error.
//
// A non-deny decision authorizes only THIS write — nothing is
// remembered, so a session-tool/always choice on a control-plane
// prompt can't install a standing bypass.
func (g *Gate) checkControlPlaneWrite(ctx context.Context, toolName, path string) error {
	if err := g.planFirstDenial(toolName, false); err != nil {
		return err
	}
	if g.matchPolicy(toolName, path) == OutcomeDeny {
		return fmt.Errorf("%s denied by config policy: %q", toolName, path)
	}
	if g.Mode() == ModePlan {
		return denial(ErrPlanMode, "%s denied: tool execution disabled in 'plan' mode — cycle the permission chip (Shift+Tab) to leave plan mode", toolName)
	}
	// An explicit operator approval carried through the durable write gate
	// (RecordMutationVerdict or deferred live prompt for this exact path;
	// never policy-apply or a non-file-write deferred check) authorizes this
	// single control-plane write without re-prompting or blocking on an
	// unwatched PromptBroker.
	if kind, ok := g.consumeMutationAuthForPath(ctx, path, true); ok {
		if kind != authDeferredLive {
			g.recordApproval(toolName, path, DecisionAllowOnce, "")
		}
		return nil
	}
	prompter := g.currentPrompter()
	if prompter == nil {
		return fmt.Errorf("%s denied: %q is a privilege-bearing control-plane file (%w); it can only be modified with an explicit interactive approval, which is unavailable in this session. Edit it directly outside the agent if the change is intended", toolName, path, ErrControlPlaneWrite)
	}
	requireLive := RequireLiveDeliveryFromContext(ctx) || g.isRequireLiveCall(ctx)
	if requireLive {
		ctx = WithRequireLiveDelivery(ctx)
		if lp, ok := prompter.(livePrompter); ok && !lp.HasLiveSubscribers() {
			return fmt.Errorf("%s denied: %q is a privilege-bearing control-plane file (%w); it can only be modified with an explicit interactive approval, which reached no live operator in this session", toolName, path, ErrControlPlaneWrite)
		}
	}
	detail := fmt.Sprintf("modify control-plane file %s", path)
	// The elevated path bypasses Gate.prompt, so it carries its own
	// copy of the turn-scoped refusal check (#1074). It is the path
	// that needs it most: a re-issued control-plane write pages the
	// operator, repeatedly, about the file that controls the agent's
	// own permissions. Remembering a *refusal* here does not weaken
	// the "nothing is remembered" rule above it — that rule exists so
	// an approval cannot install a standing bypass, and this is the
	// opposite direction.
	if kind, refused := g.turnRefusal(PromptRequest{ToolName: toolName, Detail: detail}); refused {
		return repeatRefusalError(kind, toolName, detail)
	}
	if g.autoRefuseEscalation && g.Mode() == ModeAuto {
		// This path never reaches Gate.prompt, so it needs its own copy
		// of the escalation refusal: otherwise it would be the one call
		// that still waits for a person the operator said is not there,
		// and with no approval_timeout here, for good.
		req := PromptRequest{Kind: PromptKindControlPlaneWrite, ToolName: toolName, Detail: detail,
			Ineligible: "control-plane writes are never the approver's to grant"}
		g.rememberTurnRefusal(req, refusedNoPersonAsked)
		return refusedEscalation(req)
	}
	approval, err := askApproval(ctx, prompter, PromptRequest{
		Kind:        PromptKindControlPlaneWrite,
		ToolName:    toolName,
		Detail:      detail,
		PersistTool: toolName,
		PersistKey:  path,
		Source:      SubagentSourceFromContext(ctx),
		Access:      AccessWrite,
	})
	if err != nil {
		if errors.Is(err, ErrPromptUndelivered) {
			return fmt.Errorf("%s denied: %q is a privilege-bearing control-plane file (%w); it can only be modified with an explicit interactive approval, which reached no live operator in this session", toolName, path, ErrControlPlaneWrite)
		}
		return fmt.Errorf("permissions: %w", err)
	}
	if approval.Decision == DecisionDeny {
		g.rememberTurnRefusal(PromptRequest{ToolName: toolName, Detail: detail}, refusedByDeny)
		return denial(ErrDeniedByUser, "%s denied by user: control-plane write to %s.%s %s", toolName, path, operatorReason(approval), denyGuidance)
	}
	// Any non-deny decision authorizes exactly this write. We record
	// the approval for the audit log but intentionally do NOT remember
	// it (no rememberSession / rememberSessionTool / allowlist persist)
	// so the elevated gate re-prompts on the next control-plane write.
	g.recordApproval(toolName, path, DecisionAllowOnce, approval.By)
	return nil
}

// checkControlPlaneWriteBash applies elevated control-plane approval to a
// bash command targeting one or more control-plane paths (#1749). It checks
// plan-first, policy deny against both the full command and every target, and
// ModePlan first, then prompts with the full command text so an operator
// cannot be tricked into approving a hidden chained command.
func (g *Gate) checkControlPlaneWriteBash(ctx context.Context, command string, targets []string, args lazyArgs) error {
	if err := g.planFirstDenial("bash", false); err != nil {
		return err
	}
	if g.matchPolicyInCtx(ctx, "bash", command) == OutcomeDeny {
		return fmt.Errorf("bash denied by config policy: %q", command)
	}
	for _, target := range targets {
		if g.matchPolicy("bash", target) == OutcomeDeny {
			return fmt.Errorf("bash denied by config policy: %q", target)
		}
	}
	if g.Mode() == ModePlan {
		return denial(ErrPlanMode, "bash denied: tool execution disabled in 'plan' mode — cycle the permission chip (Shift+Tab) to leave plan mode")
	}
	if kind, ok := g.consumeMutationAuthKind(ctx, true); ok {
		if kind != authDeferredLive {
			g.recordApproval("bash", command, DecisionAllowOnce, "")
		}
		return nil
	}
	targetSummary := strings.Join(targets, ", ")
	prompter := g.currentPrompter()
	if prompter == nil {
		return fmt.Errorf("bash denied: %q is a privilege-bearing control-plane file (%w); it can only be modified with an explicit interactive approval, which is unavailable in this session. Edit it directly outside the agent if the change is intended", targetSummary, ErrControlPlaneWrite)
	}
	if g.Mode() == ModeAllow && g.matchPolicyInCtx(ctx, "bash", command) != OutcomeAllow {
		return fmt.Errorf("bash requires an allowlist entry in 'allow' mode: %q", command)
	}
	requireLive := RequireLiveDeliveryFromContext(ctx) || g.isRequireLiveCall(ctx)
	if requireLive {
		ctx = WithRequireLiveDelivery(ctx)
		if lp, ok := prompter.(livePrompter); ok && !lp.HasLiveSubscribers() {
			return fmt.Errorf("bash denied: %q is a privilege-bearing control-plane file (%w); it can only be modified with an explicit interactive approval, which reached no live operator in this session", targetSummary, ErrControlPlaneWrite)
		}
	}
	detail := fmt.Sprintf("modify control-plane file(s) %s via bash: %s", targetSummary, command)
	if kind, refused := g.turnRefusal(PromptRequest{ToolName: "bash", Detail: detail}); refused {
		return repeatRefusalError(kind, "bash", detail)
	}
	if g.autoRefuseEscalation && g.Mode() == ModeAuto {
		req := PromptRequest{Kind: PromptKindControlPlaneWrite, ToolName: "bash", Detail: detail,
			Ineligible: "control-plane writes are never the approver's to grant"}
		g.rememberTurnRefusal(req, refusedNoPersonAsked)
		return refusedEscalation(req)
	}
	approval, err := askApproval(ctx, prompter, PromptRequest{
		Kind:        PromptKindControlPlaneWrite,
		ToolName:    "bash",
		Detail:      detail,
		PersistTool: "bash",
		PersistKey:  command,
		Source:      SubagentSourceFromContext(ctx),
		Access:      AccessWrite,
		Args:        args.get(),
	})
	if err != nil {
		if errors.Is(err, ErrPromptUndelivered) {
			return fmt.Errorf("bash denied: %q is a privilege-bearing control-plane file (%w); it can only be modified with an explicit interactive approval, which reached no live operator in this session", targetSummary, ErrControlPlaneWrite)
		}
		return fmt.Errorf("permissions: %w", err)
	}
	if approval.Decision == DecisionDeny {
		g.rememberTurnRefusal(PromptRequest{ToolName: "bash", Detail: detail}, refusedByDeny)
		return denial(ErrDeniedByUser, "bash denied by user: control-plane write to %s.%s %s", targetSummary, operatorReason(approval), denyGuidance)
	}
	g.recordApproval("bash", command, DecisionAllowOnce, approval.By)
	return nil
}

// args yields the call's full arguments as JSON, or is nil when the
// call site does not pass them. It is evaluated only on the prompt
// path, into PromptRequest.Args, and in ModeAuto a request without it
// never goes to the approver (#1175).
func (g *Gate) gateRequest(ctx context.Context, kind PromptKind, toolName, key, persistTool, persistKey, sessToolKey string, readOnly bool, args lazyArgs) error {
	// Plan-first, explicit policy deny, and ModePlan all take precedence
	// over allowlists, pre-authorizations, and session grants (#1749).
	if err := g.planFirstDenial(toolName, readOnly); err != nil {
		return err
	}
	policyOutcome := g.matchPolicyInCtx(ctx, toolName, key)
	if policyOutcome == OutcomeDeny {
		return fmt.Errorf("%s denied by config policy: %q", toolName, key)
	}
	mode := g.Mode()
	if mode == ModePlan {
		return denial(ErrPlanMode, "%s denied: tool execution disabled in 'plan' mode — cycle the permission chip (Shift+Tab) to leave plan mode", toolName)
	}
	preAuth := false
	if !readOnly {
		if kind == PromptKindFileWrite {
			preAuth = g.consumeMutationAuthForFileRequest(ctx, key)
		} else {
			preAuth = g.consumeMutationAuth(ctx, false)
		}
	}
	if policyOutcome == OutcomeAllow {
		return nil
	}
	if preAuth {
		return nil
	}
	if g.sessionToolAllowed(sessToolKey) {
		return nil
	}
	if g.sessionAllowed(toolName, key) {
		return nil
	}
	// Verb-scoped session allow (bash only today). Sits between the
	// per-call session allow and the prompt: if the user previously
	// chose DecisionAllowSessionVerb for "<verb>", every subsequent
	// command starting with that verb is approved without re-prompting.
	//
	// The grant only applies when safecmd confirms the command is a
	// single simple command — `git status; evil` extracts verb "git"
	// but must NOT ride a `git` session grant past the prompt, since
	// the user trusted "git *", not "git-then-anything". Compound or
	// non-literal commands fall through to normal prompting.
	var verb string
	if kind == PromptKindBash && hasOnlySafeEnvAssigns(key) {
		verb = extractBashVerb(key)
		if verb != "" && g.sessionVerbAllowed(toolName, verb) {
			if bashSafeForAutoAllow(key) {
				return nil
			}
		}
	}
	switch mode {
	case ModeYolo:
		return nil
	case ModeAllow:
		return fmt.Errorf("%s requires an allowlist entry in 'allow' mode: %q", toolName, key)
	case ModeAcceptEdits:
		// AcceptEdits auto-approves file-write tool calls (R-PERM-7
		// "accept all edits" semantics). Everything else still goes
		// through the ask path so the operator stays in control of
		// shell / generic tool calls.
		if kind == PromptKindFileWrite {
			return nil
		}
		fallthrough
	case ModeAsk, ModeAuto:
		return g.prompt(ctx, mode, PromptRequest{
			Kind:           kind,
			ToolName:       toolName,
			Detail:         key,
			PersistTool:    persistTool,
			PersistKey:     persistKey,
			Verb:           verb,
			SessionToolKey: sessToolKey,
			Source:         SubagentSourceFromContext(ctx),
			Args:           args.get(),
		})
	}
	return fmt.Errorf("%s denied: unknown permission mode %q", toolName, mode)
}

func (g *Gate) promptForPath(ctx context.Context, toolName, path string, op Access) error {
	// Plan-first pre-check first. Out-of-scope writes / reads under
	// the plan-first regime go through the same denial as gated
	// tools, so a clever bypass via "write to a path outside scope"
	// doesn't escape the gate.
	if err := g.planFirstDenial(toolName, false); err != nil {
		return err
	}
	mode := g.Mode()
	if mode == ModePlan {
		return denial(ErrPlanMode, "%s denied: tool execution disabled in 'plan' mode (path %q)", toolName, path)
	}
	if op == AccessWrite && g.matchPolicy("path_scope", path) != OutcomeDeny {
		if _, ok := g.consumeMutationAuthForPath(ctx, path, true); ok {
			return nil
		}
	}
	if mode == ModeYolo {
		if op == AccessWrite {
			return g.checkSandboxWorkspaceWrite(ctx, toolName, path)
		}
		return nil
	}
	if mode == ModeAllow {
		return denial(ErrOutsideScope, "%s denied: path %q is outside scope and 'allow' mode does not prompt", toolName, path)
	}
	// AcceptEdits auto-allows in-workspace (and sandbox-permitted) writes
	// without prompting. Out-of-workspace writes are confined by the execution
	// sandbox (#651) unless sandboxing is disabled (--no-sandbox /
	// safety.sandbox.mode="off") or the path is granted via path_scope /
	// safety.sandbox.writable_paths. Reads outside scope still prompt.
	if mode == ModeAcceptEdits && op == AccessWrite {
		return g.checkSandboxWorkspaceWrite(ctx, toolName, path)
	}
	// ModeAsk and ModeAuto both reach the prompt. In auto the approver
	// never decides a path-scope request (#1175 decision 4), so the
	// prompt escalates it straight to a person.
	return g.prompt(ctx, mode, PromptRequest{
		Kind:           PromptKindPathScope,
		ToolName:       toolName,
		Detail:         fmt.Sprintf("%s %s (out of scope)", opLabel(op), path),
		PersistTool:    "path_scope",
		PersistKey:     path,
		SessionToolKey: toolName,
		Source:         SubagentSourceFromContext(ctx),
		Access:         op,
	})
}

// opLabel renders an Access op as the verb the prompt UI shows in
// the Detail line ("read /path" / "write /path"). Kept tight so the
// path stays visible inside the modal width budget.
func opLabel(a Access) string {
	switch a {
	case AccessRead:
		return "read"
	case AccessWrite:
		return "write"
	default:
		return a.String()
	}
}

// askWithTimeout runs one prompt under the gate's approval timeout, if
// it has one, and translates a timeout into ErrPromptExpired.
//
// Two things here are load-bearing and each has a test that fails
// without them.
//
// The cause is attached to the derived context rather than only
// inspected after the fact. A Prompter blocked inside AskApproval sees
// nothing but ctx.Done(), and the difference between "the operator
// pressed stop" and "nobody answered" is invisible from there — yet a
// broker holding the request needs it, because an operator who approves
// at minute eleven of a ten-minute window must be told their answer was
// too late rather than that their request id does not exist. Passing it
// as context.Cause hands that fact to every prompter without widening
// the Prompter interface.
//
// And a parent that was ALREADY cancelled wins over the expiry. Both
// deadlines fire on the same Done channel, so the naive check reports
// an expiry for a turn the operator stopped themselves — telling them
// their approval channel is unwatched when in fact they are watching it
// closely enough to have pressed stop. The parent is checked first for
// that reason, not for tidiness.
func (g *Gate) askWithTimeout(ctx context.Context, prompter Prompter, req PromptRequest) (Approval, error) {
	if g.approvalTimeout <= 0 {
		return askApproval(ctx, prompter, req)
	}
	pctx, cancel := context.WithTimeoutCause(ctx, g.approvalTimeout, ErrPromptExpired)
	defer cancel()

	approval, err := askApproval(pctx, prompter, req)
	if err == nil {
		return approval, nil
	}
	if ctx.Err() != nil {
		return approval, err
	}
	if errors.Is(context.Cause(pctx), ErrPromptExpired) {
		return Approval{Decision: DecisionDeny}, fmt.Errorf(
			"%w after %s (tool=%s detail=%q); nobody answered on the approval channel.%s %s Operator: attach a client to /perms/stream, or set permissions.mode=\"allow\" with an explicit allowlist if this deployment should not be asking",
			ErrPromptExpired, g.approvalTimeout, req.ToolName, req.Detail, whyAPerson(req), expiryGuidance)
	}
	return approval, err
}

// prompt takes the mode gateRequest or promptForPath already resolved
// rather than re-reading g.mode: a re-read would race SwapMode and
// could disagree with the mode that routed the call here (#1175).
func (g *Gate) prompt(ctx context.Context, mode Mode, req PromptRequest) error {
	// Turn-scoped refusal memory (#1074). This is the single choke
	// point every interactive path funnels through, so the check and
	// the arming both live here and no caller can route around them.
	// It sits ahead of the prompter-nil check only for readability —
	// a gate with no prompter never armed anything.
	//
	// Note what this is *after*: gateRequest consults sessionAllow,
	// sessionAllowTools and the verb grants before it calls prompt, so
	// a request the operator approved earlier short-circuits above and
	// a refusal cannot shadow a standing grant.
	if kind, refused := g.turnRefusal(req); refused {
		return repeatRefusalError(kind, req.ToolName, req.Detail)
	}
	// ModeAuto: the approver goes after the refusal check and before
	// the nil-prompter check, so auto works on a host with no prompter
	// — eligible routine calls proceed and everything else is denied
	// below (#1175 decision 2).
	if mode == ModeAuto {
		if handled, err := g.approverStep(ctx, &req); handled {
			return err
		}
		if g.autoRefuseEscalation {
			// Armed like the no-prompter refusal below: nobody will
			// answer, so a retry in this turn can only reach the same
			// answer. Not when the approver failed, though: that is not
			// an answer, and a retry may find it working.
			if !req.approverFailed {
				g.rememberTurnRefusal(req, refusedNoPersonAsked)
			}
			return refusedEscalation(req)
		}
	}
	requireLive := RequireLiveDeliveryFromContext(ctx) || g.isRequireLiveCall(ctx)
	prompter := g.currentPrompter()
	if prompter == nil {
		if mode == ModeAuto {
			// When RequireLiveDelivery is active (the durable write gate's
			// deferred check), do not arm turn refusal — the caller is about
			// to hand this call off to durable confirmation parking.
			if !requireLive {
				// Armed like an expiry: nothing in this turn can change the
				// answer, and unlike ask mode a retry is not free — an
				// eligible call goes back to the approver, a paid model
				// call, every time. Arming routes the repeat through
				// turnRefusal, which also counts it for the #1081 cut.
				g.rememberTurnRefusal(req, refusedNoPerson)
			}
			// The --yolo advice below is wrong here: the operator chose
			// auto so that calls like this one reach a person.
			return fmt.Errorf("%w (tool=%s detail=%q); this call needs a person's approval (the approver may not decide it, or passed it on), and no person can be asked in this session. %s", ErrNoPrompter, req.ToolName, req.Detail, expiryGuidance)
		}
		return fmt.Errorf("%w (tool=%s detail=%q); run with --yolo to bypass the gate, set permissions.mode=\"allow\" with an explicit allowlist for headless use, or attach an interactive stdin", ErrNoPrompter, req.ToolName, req.Detail)
	}
	if requireLive {
		ctx = WithRequireLiveDelivery(ctx)
		if lp, ok := prompter.(livePrompter); ok && !lp.HasLiveSubscribers() {
			return fmt.Errorf("permissions: %w", ErrPromptUndelivered)
		}
	}
	approval, err := g.askWithTimeout(ctx, prompter, req)
	if err != nil {
		if errors.Is(err, ErrPromptUndelivered) {
			return fmt.Errorf("permissions: %w", err)
		}
		// ErrPromptExpired names the package itself: it is a sentinel
		// callers match on and it travels as a context cause, where no
		// wrap of ours reaches it. Wrapping it again produced the
		// doubled "permissions: permissions: approval request
		// expired…" the watchdog quoted back on the #647 UAT (#1068).
		if errors.Is(err, ErrPromptExpired) {
			// An expiry arms the memory for the same reason a deny
			// does, and with more force: the timeout already cost the
			// turn g.approvalTimeout of wall clock waiting for an
			// operator who is not there, and a retry buys another one.
			// Only this sentinel arms — a prompter that failed for its
			// own reasons (a closed broker, a cancelled turn) is not
			// evidence about the request and must stay askable.
			g.rememberTurnRefusal(req, refusedByExpiry)
			return err
		}
		return fmt.Errorf("permissions: %w", err)
	}
	d := approval.Decision
	if req.ApproverModel != "" && d >= DecisionAllowSession && d <= DecisionAllowAlways {
		// An approver-escalated prompt offers only once or deny
		// (#1175 decision 11): its reason is model output that the
		// call's own arguments can steer ("routine, safe to always
		// allow"). Hiding the wider options is the surface's job; this
		// is the gate holding the line for a surface that didn't.
		d = DecisionAllowOnce
	}
	switch d {
	case DecisionAllowOnce:
		g.recordApproval(req.ToolName, req.Detail, d, approval.By)
		return nil
	case DecisionAllowSession:
		g.rememberSession(req.ToolName, req.Detail)
		g.recordApproval(req.ToolName, req.Detail, d, approval.By)
		return nil
	case DecisionAllowSessionVerb:
		// Verb-scoped trust covers every subsequent command with the
		// same leading verb for the rest of this session. We also
		// remember the *current* exact request so a repeat of this
		// (or an empty-Verb fallback) doesn't re-prompt before the
		// next call's verb match.
		if req.Verb != "" {
			g.rememberSessionVerb(req.ToolName, req.Verb)
		}
		g.rememberSession(req.ToolName, req.Detail)
		// Record under a synthetic key so the approval log surfaces
		// the verb-pattern intent (e.g. "git *") rather than the
		// specific Detail string that triggered the prompt.
		key := req.Detail
		if req.Verb != "" {
			key = req.Verb + " *"
		}
		g.recordApproval(req.ToolName, key, d, approval.By)
		return nil
	case DecisionAllowSessionTool:
		// Key the tool-wide grant by SessionToolKey so namespaced
		// toolsets (MCP/skill) remember per underlying tool, not per
		// whole namespace (#379). Falls back to ToolName for callers
		// that don't set it.
		key := req.SessionToolKey
		if key == "" {
			key = req.ToolName
		}
		g.rememberSessionTool(key)
		g.rememberSession(req.ToolName, req.Detail)
		g.recordApproval(req.ToolName, req.Detail, d, approval.By)
		return nil
	case DecisionAllowAlways:
		g.rememberSession(req.ToolName, req.Detail)
		grant := Grant{Kind: req.Kind, Tool: req.PersistTool, Key: req.PersistKey}
		if req.Kind == PromptKindPathScope {
			// Asymmetric op promotion from the interactive prompt:
			//   write-always → install ReadWrite
			//   read-always  → install Read (writes still gate)
			//
			// Rationale: every realistic workflow that writes a
			// file also reads it back (verify, then edit, then
			// re-read). The reverse is NOT true — granting write
			// from a read prompt would surprise the operator who
			// said "always allow this read" and silently broaden
			// their grant.
			//
			// Write-only paths are a deliberate security posture
			// (append-only logs, credential-drop dirs, one-way
			// exports) and are still expressible directly in
			// .agents/config.json with `"path:w"` syntax. We just
			// don't reach that state through an interactive
			// always-allow click — operators who want it
			// configure it explicitly.
			access := req.Access
			switch access {
			case AccessNone:
				access = AccessRead
			case AccessWrite:
				access = AccessReadWrite
			}
			grant.Pattern = expandAlwaysAllowPattern(req.PersistKey)
			grant.Access = access
			g.scope.AddAlwaysAllow(grant.Pattern, access)
		} else {
			// Non-path grants become a real in-memory policy
			// pattern, closing the pre-v2.8 gap where "allow
			// always" for bash/generic prompts only remembered the
			// session (the persistent half of the contract lived
			// exclusively in the bundled TUI's callbacks). With
			// this, the very next identical call short-circuits at
			// the policy layer regardless of which prompter the
			// host wired.
			// The key is escaped so it matches only itself (#1179):
			// a `*` in an approved command is part of the command.
			grant.Pattern = req.PersistTool + ":" + escapeGlob(req.PersistKey)
			if err := g.policy.AddAllow([]string{grant.Pattern}); err != nil {
				return fmt.Errorf("permissions: install always-allow pattern %q: %w", grant.Pattern, err)
			}
		}
		if g.grants != nil {
			// The in-memory grant above already applies; a persist
			// failure must still surface, not silently downgrade
			// the operator's "always" to "this session" — they can
			// retry, fix the config dir, or re-answer with a
			// session-scoped choice.
			if err := g.grants.Persist(ctx, grant); err != nil {
				return fmt.Errorf("permissions: persist always-allow grant %q: %w", grant.Pattern, err)
			}
		}
		g.recordApproval(req.ToolName, req.Detail, d, approval.By)
		return nil
	default:
		// The operator said no to this exact request. Nobody is asked
		// about it again this turn.
		g.rememberTurnRefusal(req, refusedByDeny)
		return denial(ErrDeniedByUser, "%s denied by user: %s.%s %s", req.ToolName, req.Detail, operatorReason(approval), denyGuidance)
	}
}

// operatorReason renders a deny's reason for the error the model reads,
// with its leading space, or "" when the operator gave none — so a
// reasonless deny reads byte-for-byte as it did before #1165. The
// reason is quoted: it is the operator's text, and the model should
// be able to see where it starts and stops.
func operatorReason(a Approval) string {
	if a.Reason == "" {
		return ""
	}
	return fmt.Sprintf(" The operator's reason: %q.", a.Reason)
}

func (g *Gate) sessionAllowed(toolName, key string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.sessionAllow[toolName+"|"+key]
	return ok
}

func (g *Gate) rememberSession(toolName, key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sessionAllow[toolName+"|"+key] = struct{}{}
}

func (g *Gate) sessionToolAllowed(toolName string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.sessionAllowTools[toolName]
	return ok
}

func (g *Gate) rememberSessionTool(toolName string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sessionAllowTools[toolName] = struct{}{}
}

// sessionVerbAllowed reports whether the user has trusted toolName for
// every command starting with verb for the rest of this session via
// DecisionAllowSessionVerb.
func (g *Gate) sessionVerbAllowed(toolName, verb string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.sessionAllowVerbs[toolName+"|"+verb]
	return ok
}

func (g *Gate) rememberSessionVerb(toolName, verb string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sessionAllowVerbs[toolName+"|"+verb] = struct{}{}
}

func (g *Gate) recordApproval(toolName, key string, d Decision, by string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.approvals = append(g.approvals, ApprovalLog{
		Tool:     toolName,
		Key:      key,
		Decision: d,
		At:       time.Now(),
		By:       by,
	})
}

// recordApproverAllow logs a call the approver model allowed. By stays
// empty: it is reserved for a verified human.
func (g *Gate) recordApproverAllow(toolName, key, model string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.approvals = append(g.approvals, ApprovalLog{
		Tool:     toolName,
		Key:      key,
		Decision: DecisionAllowOnce,
		At:       time.Now(),
		Approver: model,
	})
}

// Approvals returns a defensive copy of the in-session approval log.
// Order is chronological. Safe for concurrent callers.
func (g *Gate) Approvals() []ApprovalLog {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]ApprovalLog, len(g.approvals))
	copy(out, g.approvals)
	return out
}

// Snapshot is a read-only view of the gate's configured policy + mode,
// suitable for surfacing to operators (attach-mode /tools endpoint, the
// TUI's tool catalog) without exposing the gate's internal state. The
// returned slices are defensive copies. Does not include session-level
// approvals (those are inherently fleeting and per-request); use
// Approvals() for the per-session audit log.
type Snapshot struct {
	Mode  Mode     `json:"mode"`
	Allow []string `json:"allow,omitempty"`
	Deny  []string `json:"deny,omitempty"`
}

// Snapshot returns the current gate configuration.
func (g *Gate) Snapshot() Snapshot {
	allow, deny := g.policy.RawPatterns()
	if g.sessionPolicy != nil {
		sa, sd := g.sessionPolicy.RawPatterns()
		allow = appendNew(allow, sa)
		deny = appendNew(deny, sd)
	}
	return Snapshot{
		Mode:  g.Mode(),
		Allow: allow,
		Deny:  deny,
	}
}

// ToolGateState classifies a tool name against the configured policy
// without actually requesting permission. Used by the attach-mode
// /tools endpoint so the TUI / WebUI / operator can see whether a tool
// would be allowed, denied, or prompted before the model tries it.
//
// Semantics:
//   - "denied"   — a deny pattern matches the bare tool name (no key).
//     Denials with key globs (e.g. "bash:sudo *") cannot be
//     pre-computed without a candidate key and are reported
//     as "prompted".
//   - "allowed"  — mode is "yolo" (gate is bypassed), OR an allow
//     pattern matches the bare tool name + no deny does.
//   - "prompted" — mode is "ask" and no preempting allow/deny applies.
//   - "denied-allow-mode" — mode is "allow" and no allowlist entry covers
//     the tool (so it would be refused with a
//     "requires an allowlist entry" error).
//
// This is a pre-flight projection, not a guarantee — interactive
// approvals at runtime can grant access that's not in the snapshot.
func (g *Gate) ToolGateState(toolName string) string {
	if g.policyMatchesBare(toolName, (*Policy).denyRules) {
		return ToolGateDenied
	}
	mode := g.Mode()
	if mode == ModeYolo {
		return ToolGateAllowed
	}
	if mode == ModePlan {
		// Plan mode disables every tool call regardless of policy.
		return ToolGateDenied
	}
	if g.policyMatchesBare(toolName, (*Policy).allowRules) {
		return ToolGateAllowed
	}
	if mode == ModeAllow {
		return ToolGateDeniedInAllowMode
	}
	// Auto prompts like ask; whether the approver or a person answers
	// depends on the call's arguments, which a key-less projection
	// doesn't have, so it reports "prompted" too (#1175).
	//
	// AcceptEdits would auto-allow file-write tools, but ToolGateState
	// runs without the call's Kind so it can't distinguish edit
	// tools from other tools — degrades to "prompted".
	return ToolGatePrompted
}

// Tool-gate state strings exposed via the attach-mode /tools endpoint.
// Kept as bare strings (not a typed enum) so JSON consumers downstream
// (TUI, WebUI, operator scripts) don't have to import a Go package to
// reason about them.
const (
	ToolGateAllowed           = "allowed"
	ToolGateDenied            = "denied"
	ToolGatePrompted          = "prompted"
	ToolGateDeniedInAllowMode = "denied-allow-mode"
)

// expandAlwaysAllowPattern broadens a path argument from a
// DecisionAllowAlways prompt into a subtree pattern so a single
// approval covers sibling files / nested subdirectories — what
// the operator almost certainly wants. Matches the conventions
// in Cursor / VS Code / Claude Code's prompt UX.
//
// Rules:
//   - Path is an existing directory → "<path>/...".
//   - Path is anything else (existing file, or a not-yet-created
//     write_file target) → "<parent>/..." so siblings in the same
//     directory don't re-prompt.
//
// One os.Stat per always-allow decision is cheap; we trade one
// syscall on grant-time for not asking the same question N times
// over the rest of the session.
func expandAlwaysAllowPattern(path string) string {
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return strings.TrimRight(path, string(filepath.Separator)) + "/..."
	}
	return filepath.Dir(path) + "/..."
}

// policyMatchesBare reports whether a rule set, picked from the shared
// policy and from this session's own patterns, matches the bare tool
// name. Used by ToolGateState's key-less projection.
func (g *Gate) policyMatchesBare(toolName string, rules func(*Policy) []rule) bool {
	for _, p := range []*Policy{g.policy, g.sessionPolicy} {
		if p != nil && matchAny(rules(p), toolName, "") {
			return true
		}
	}
	return false
}

// appendNew appends each of add not already in dst.
func appendNew(dst, add []string) []string {
	for _, s := range add {
		if !slices.Contains(dst, s) {
			dst = append(dst, s)
		}
	}
	return dst
}
