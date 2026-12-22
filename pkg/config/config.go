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

// Package config defines the on-disk schema for `.agents/config.json` and
// the rules for discovering, parsing, and merging it with built-in defaults.
//
// A minimal config.json only needs to set what the consumer wants to override;
// all other fields fall back to DefaultConfig().
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-steer/core-models/profile"
	"github.com/google/jsonschema-go/jsonschema"

	"github.com/go-steer/core-agent/v3/pkg/hooks"
	"github.com/go-steer/core-agent/v3/pkg/modeltier"
	"github.com/go-steer/core-agent/v3/pkg/taskclass"
)

// SchemaVersion is the current major version of the on-disk config format.
// Bump when making a breaking change; older versions are rejected at load
// time with a clear error suggesting the upgrade path.
const SchemaVersion = 1

// Config is the in-memory representation of `.agents/config.json`.
//
// All sub-sections except Model have sensible zero-valued defaults, so a
// minimal `config.json` only needs to set what the user wants to override.
type Config struct {
	Version     int                `json:"version"`
	Model       ModelConfig        `json:"model"`
	Permissions PermissionsConfig  `json:"permissions,omitempty"`
	PathScope   PathScopeConfig    `json:"path_scope,omitempty"`
	Agent       AgentConfig        `json:"agent,omitempty"`
	ToolOutput  ToolOutputConfig   `json:"tool_output,omitempty"`
	Tools       ToolsConfig        `json:"tools,omitempty"`
	Subagents   []SubagentSpec     `json:"subagents,omitempty"`
	Hooks       hooks.Config       `json:"hooks,omitempty"`
	Mock        MockConfig         `json:"mock,omitempty"`
	OTEL        OTELConfig         `json:"otel,omitempty"`
	URLScope    URLScopeConfig     `json:"url_scope,omitempty"`
	Alerts      AlertsConfig       `json:"alerts,omitempty"`
	Attach      AttachConfig       `json:"attach,omitempty"`
	Pricing     PricingFileConfig  `json:"pricing,omitempty"`
	UI          UIConfig           `json:"ui,omitempty"`
	Compaction  CompactionConfig   `json:"compaction,omitempty"`
	Checkpoint  CheckpointConfig   `json:"checkpoint,omitempty"`
	Session     SessionConfig      `json:"session,omitempty"`
	State       StateConfig        `json:"state,omitempty" yaml:"state,omitempty"`
	Safety      SafetyConfig       `json:"safety,omitempty"`
	Schedule    *ScheduleConfig    `json:"schedule,omitempty" yaml:"schedule,omitempty"`
	Monitor     *MonitorConfig     `json:"monitor,omitempty" yaml:"monitor,omitempty"`
	A2A         A2AConfig          `json:"a2a,omitempty" yaml:"a2a,omitempty"`
	AgentEngine *AgentEngineConfig `json:"agent_engine,omitempty" yaml:"agent_engine,omitempty"`
	Memory      *MemoryConfig      `json:"memory,omitempty" yaml:"memory,omitempty"`
	VCS         VCSConfig          `json:"vcs,omitempty" yaml:"vcs,omitempty"`

	// Providers declares provider profiles: ways to reach models beyond
	// the built-in gemini / vertex / anthropic / anthropic-vertex paths
	// — an OpenAI-compatible endpoint, a self-hosted vLLM, SGLang or
	// Ollama server, a Vertex AI partner model. The schema is
	// core-models' profile.Profile; a declared profile is selected by
	// name with model.provider or --provider, exactly like a built-in
	// one. See providers.go and docs/archive/model-support-design.md.
	Providers []profile.Profile `json:"providers,omitempty"`

	// ContentRoots are operator-declared external directories trusted as
	// additional instruction/skill scopes, so an unmodified external agent
	// tree (e.g. a kube-agents checkout) can be consumed without vendoring a
	// copy. Paths are resolved relative to the agents dir. Each root is loaded
	// as its own trusted scope: instruction @include stays confined within the
	// root, and skills compose at precedence project > content_roots (listed
	// order) > home-agents > user. Empty = only the project root is trusted
	// (today's behavior exactly). CLI: --agents-content-dir (repeatable),
	// merged with this field. See docs/archive/external-content-root-design.md.
	ContentRoots []string `json:"content_roots,omitempty"`

	// workspaceUntrusted is set at runtime by ClampUntrustedWorkspace
	// when the discovered .agents/ directory has not been trusted by the
	// user (#1353). Never serialized to disk.
	workspaceUntrusted bool
}

// SafetyConfig carries operator-facing safety guardrails — things
// that are NOT permission gates (those live in PermissionsConfig)
// but rather "the operator probably misconfigured something" checks
// and runaway backstops: the small-tier-parent guard (#121) and the
// behavioral watchdog mode (#660).
type SafetyConfig struct {
	// SmallTierParent controls what happens when an interactive
	// session starts on a small-tier parent model (Flash/Haiku-class).
	// These models work well as agentic_* subtask workers (#118-122)
	// but loop and stall as the parent for long interactive sessions
	// — see #121 for the smoke that motivated this guard.
	//
	// Values: "warn" (default) logs a one-line operator notice but
	// proceeds; "refuse" exits with a config-error code; "allow"
	// suppresses the check entirely. Empty == "warn".
	//
	// The check is skipped regardless when:
	//   - `-p` one-shot mode (operator knows what they're doing;
	//     might be a script invoking Flash on purpose)
	//   - `--yolo` (trust-the-operator mode)
	//   - The parent's tier doesn't classify (unknown model)
	//
	// CLI override: --small-tier-parent=warn|refuse|allow.
	SmallTierParent string `json:"small_tier_parent,omitempty"`

	// Watchdog selects the behavioral watchdog's posture — the
	// runaway-tool-loop backstop from #123/#623.
	//
	// Values: "off" (no observation), "warn" (observe the tool-call
	// stream and log structured alerts, but never halt), "feedback"
	// (same, plus the alert is injected into the model's next-turn
	// context as a "[watchdog]" block so the party making the looping
	// call finds out about it — #159), "enforce" (all of that plus a
	// turn-error of kind=watchdog; the agent refuses new turns until
	// Agent.ResetWatchdog clears it).
	//
	// The values form a ladder — each includes the one before it. In
	// particular "enforce" injects too: an operator reset resumes a
	// model whose context still ends in the loop it was halted for,
	// and without the observation the next turn re-trips.
	//
	// "feedback" is a correction, not a backstop: nothing stops a model
	// that reads the observation and loops anyway. Unattended runs want
	// "enforce".
	//
	// Empty == unset, which resolves to a *mode-dependent* default:
	// "enforce" for unattended runs (-p one-shot, --no-repl daemon,
	// or a non-TTY stdin) and "warn" for interactive REPL/TUI runs.
	// An unattended daemon has no operator watching the alert stream,
	// so observe-and-log is not a backstop there (#642).
	//
	// This field exists so a recipe can ship its own backstop instead
	// of relying on every invocation and deploy manifest remembering
	// --watchdog=enforce (#660).
	//
	// CLI override: --watchdog=off|warn|feedback|enforce.
	Watchdog string `json:"watchdog,omitempty"`

	// BashSearchGate controls what happens when the model reaches for
	// a search-shaped shell command — `grep -rn foo .`, `find . -name
	// '*.go'`, `rg`, `ag`, `ack`, `fd` — while the native `grep` /
	// `glob` tools are registered to do the same job.
	//
	// Bash-as-grep is a training prior strong enough that advisory
	// tool-description hints bounce off it: probe data in
	// docs/archive/gemini-tier1-followup-plan.md measured a Gemini variant
	// picking `bash` for search 15/27 times with the structured tools
	// right there in its catalog, and the description literally saying
	// "PREFERRED over bash grep". A description is read once at
	// registration and never reinforced; a refusal is in-context,
	// immediate, and names the tool to use instead (#158).
	//
	// Values: "enforce" (default) refuses the call with a structured
	// error naming the native equivalent; "warn" runs the command but
	// attaches a notice to the tool result; "allow" disables the check.
	// Empty == "enforce".
	//
	// This is a steering control, not a security boundary: it refuses
	// a *shape*, and only the shape a model reaches for by reflex.
	// Everything else bash can do — tests, builds, git, formatters —
	// is untouched, which is the point. `--disable-tools=bash` is the
	// blunt version and it takes `go test` with it.
	//
	// The gate only refuses what it can redirect. Disable `grep` and
	// `glob` here in tools.disable and it goes inert rather than
	// refusing with a pointer to tools that aren't in the catalog.
	//
	// CLI override: --bash-search-gate=enforce|warn|allow.
	BashSearchGate string `json:"bash_search_gate,omitempty"`

	// ParallelSubagentWrites controls whether two background subagents
	// that can both write to the filesystem may run at the same time
	// (#653).
	//
	// Every in-process agent shares one working directory: there is no
	// per-agent cwd anywhere in pkg/tools (bash execs without a Dir,
	// file paths absolutize against the process cwd). Within a single
	// agent, #460's mutation serializer already makes writes mutually
	// exclusive, and that covers synchronous subagent delegation too,
	// because subagent tools are wrapped by the parent's serializer.
	// Background agents are the gap: each `spawn_agent` builds its own
	// agent with its own serializer, so two of them can land a
	// write_file — or a `bash` that runs `git checkout` — on the same
	// tree in the same instant.
	//
	// Values: "refuse" (default) rejects a spawn whose granted tools
	// can write while another write-capable background agent is still
	// running, with an error naming the agent already holding the tree;
	// "worktree" provisions a dedicated git worktree per write-capable
	// background subagent and isolates its cwd and file writes to that
	// worktree so multiple writers can run in parallel; "warn" allows
	// shared-tree writes and logs a structured alert; "allow" disables
	// the check.
	//
	// The check is on the *capability*, not on an observed collision —
	// it fires on a subagent granted `bash` even if that agent only
	// ever runs `go test`. That is deliberate: by the time a collision
	// is observable the tree is already wrong. Two background agents
	// granted only read-only or control-plane tools are never refused,
	// and neither is a second spawn after the first has terminated.
	//
	// What this does NOT do, and no value of it does: serialize the
	// parent's own writes against a background agent's, or prevent a
	// logical read-modify-write race between agents that interleave at
	// the turn level rather than the call level. The isolation this
	// setting approximates is a per-subagent worktree; until that
	// exists, refusing the shape is the guarantee on offer.
	//
	// The sanctioned escape for a genuinely parallel write workload is
	// out-of-process subagents (spawn_remote_agent), which get their
	// own filesystem, not "allow".
	ParallelSubagentWrites string `json:"parallel_subagent_writes,omitempty"`

	// Sandbox configures built-in execution sandboxing for bash and
	// mutating file tools (#651). By default (nil or Mode == "" or "auto"),
	// filesystem write containment (workspace + /tmp + explicit
	// writable_paths / write-granted path_scope entries, plus hard refusal
	// of writes to protected host credential/startup paths such as
	// ~/.ssh, ~/.gnupg, ~/.bashrc, /etc/cron*, and /etc/systemd) is
	// enforced on both bash and file-mutation tools even in acceptEdits
	// and yolo modes, and bash commands are wrapped in an OS/container
	// sandbox when Mode == "enforce" or an explicit Driver ("bwrap",
	// "seatbelt", "container") is configured.
	Sandbox *SandboxConfig `json:"sandbox,omitempty"`

	// ProgressGuard configures the watchdog's progress-based spend guard
	// (spend-without-progress, #713). Nil/omitted keeps the safe default:
	// early Warn alerting at $0.50 across >= 8 model turns with hard
	// turn-cutting disabled (max_cost_usd = 0).
	ProgressGuard *ProgressGuardConfig `json:"progress_guard,omitempty"`
}

// ProgressGuardConfig tunes the watchdog's spend-without-progress signal
// (#713). Pointer fields distinguish "unset" (use built-in default) from
// an explicit 0 ("disabled"), mirroring agent.max_turn_cost_usd and
// agent.max_session_cost_usd.
type ProgressGuardConfig struct {
	// WarnCostUSD is the spend (USD) without substantive progress that
	// emits a Warn alert (operator log, watchdog-alert SSE event, OTel
	// metric, and [watchdog] feedback under feedback/enforce). Nil uses
	// the default ($0.50); explicit 0 disables the warning stage.
	WarnCostUSD *float64 `json:"warn_cost_usd,omitempty"`

	// MaxCostUSD is the spend (USD) without substantive progress that
	// emits a Critical (turn-scoped) alert. Under safety.watchdog="enforce"
	// this cuts the turn in flight, records a durable guardrail-turn-trip
	// row, and stands down auto-continue / AutoResumer (#1300). Nil or 0
	// disables hard cuts (default). Must exceed WarnCostUSD when both are
	// positive.
	//
	// Like subagents[].budgets.max_cost_usd, spend thresholds do not bind
	// for unpriced models ($0/token); behavioral loop signals (including
	// near-duplicate-tool-call) still run regardless.
	MaxCostUSD *float64 `json:"max_cost_usd,omitempty"`

	// MinTurns is the minimum number of billed model turns since the last
	// progress milestone before WarnCostUSD or MaxCostUSD can fire. Nil
	// uses the default (8); explicit 0 disables the turn floor.
	MinTurns *int `json:"min_turns,omitempty"`
}

// SandboxConfig returns the configured SandboxConfig, or a zero-value
// SandboxConfig (mode="auto") when Sandbox is nil (#651).
func (s SafetyConfig) SandboxConfig() SandboxConfig {
	if s.Sandbox == nil {
		return SandboxConfig{}
	}
	return *s.Sandbox
}

// EnsureSandbox returns a non-nil *SandboxConfig on s, allocating one
// if s.Sandbox is nil (#651).
func (s *SafetyConfig) EnsureSandbox() *SandboxConfig {
	if s.Sandbox == nil {
		s.Sandbox = &SandboxConfig{}
	}
	return s.Sandbox
}

// SandboxConfig configures built-in execution sandboxing (#651).
type SandboxConfig struct {
	// Mode selects the sandbox enforcement posture:
	//   - "auto" (default when empty): enforces filesystem/network
	//     containment in the harness and wraps bash in the resolved
	//     OS/container driver (container when ContainerImage is set,
	//     bwrap on Linux when usable, or seatbelt on macOS), falling
	//     back cleanly to best-effort policy containment if no
	//     OS/container driver is usable on the host.
	//   - "enforce": requires a working OS/container sandbox driver
	//     (bwrap, seatbelt, or container) for bash and refuses shell
	//     execution when none is available on the host. When
	//     ScopeChildren is also enabled, unavailable Landlock ABI 2+
	//     likewise fails closed rather than running unscoped.
	//   - "off": disables built-in execution sandboxing (CLI override:
	//     --no-sandbox or --sandbox=off).
	Mode string `json:"mode,omitempty"`

	// Driver selects the OS/container sandbox backend for bash:
	//   - "auto" (default when empty): selects "container" when
	//     ContainerImage is set, "bwrap" on Linux when bubblewrap is
	//     usable with the required namespace flags, or "seatbelt" on
	//     macOS when sandbox-exec is present.
	//   - "policy": best-effort defense-in-depth harness checks only
	//     (no OS/container command wrapper). Not a security boundary:
	//     shell token inspection can be bypassed by interpreters or
	//     indirect invocations.
	//   - "bwrap": Linux bubblewrap isolation using mount, user, PID,
	//     IPC, and UTS namespaces (--unshare-user, --unshare-pid,
	//     --unshare-ipc, --unshare-uts, --new-session,
	//     --die-with-parent), an isolated /tmp (--tmpfs /tmp),
	//     read-only / with writable workspace/allowed binds, tmpfs
	//     credential-dir masking, read-only .agents/ and .git/hooks/,
	//     and read-only protected home paths when $HOME is writable.
	//   - "seatbelt": macOS sandbox-exec (Seatbelt profile).
	//   - "container": first-class OCI container execution via docker
	//     or podman (requires ContainerImage), hardened with
	//     --read-only, --tmpfs /tmp:rw,noexec,nosuid, --cap-drop=ALL,
	//     --security-opt=no-new-privileges, non-root --user,
	//     --pids-limit, and --memory bounds.
	Driver string `json:"driver,omitempty"`

	// Network controls network access inside the sandbox:
	//   - "allow" (default when empty): network access is permitted.
	//   - "none": isolates network access (--unshare-net in bwrap,
	//     (deny network*) in seatbelt, --network=none in container,
	//     and refuses outbound network CLI verbs in bash).
	Network string `json:"network,omitempty"`

	// WritablePaths lists additional host directory trees mounted or
	// permitted read-write inside the sandbox beyond the project root
	// (or active subagent worktree), os.TempDir(), and write-granted
	// path_scope.allow entries.
	WritablePaths []string `json:"writable_paths,omitempty"`

	// ContainerImage is the OCI image (e.g. "alpine:3.20" or
	// "debian:bookworm-slim") used when Driver resolves to "container".
	ContainerImage string `json:"container_image,omitempty"`

	// ContainerRuntime is the OCI runtime binary ("docker" or "podman")
	// used when Driver resolves to "container". Empty auto-detects
	// docker then podman on PATH.
	ContainerRuntime string `json:"container_runtime,omitempty"`

	// ScopeChildren starts each bash command in a Landlock domain of its
	// own (childenv.StartScoped), so the command and everything it starts
	// can't ptrace-attach to the agent, read its /proc/<pid> mem or
	// environ, follow its fd links, or (Landlock ABI 6+) signal it,
	// whatever the agent's dumpable flag. It doesn't restrict sockets or
	// other processes, so the agent's attach socket and listeners, other
	// processes that run code for the command (a per-user service manager,
	// git hooks and config, binaries on a writable PATH) and privileged
	// daemons are outside it. On Landlock ABI 2 to 5 the command can't
	// mount, so it doesn't combine there with a sandbox driver that mounts
	// (driver "bwrap", "container", "auto" with container_image, or mode
	// "enforce" with driver "auto"); config validation rejects those
	// combinations on ABI 2–5 kernels, and in mode "auto" with driver
	// "auto" the runtime skips bwrap and falls back cleanly to policy. The bash tool honours
	// it from this config or from its permissions.Gate's sandbox, either
	// one; mode "off" (--no-sandbox) in either turns it off. Off by
	// default. On a system without Landlock ABI 2 (non-Linux, or a kernel
	// before 5.19 or without Landlock enabled) commands run unscoped and
	// the agent warns once in mode "auto", or fail closed with an error in
	// mode "enforce". An agent binary with file capabilities, or run
	// setuid, can't use it: every scoped command exits 126 (the helper
	// refuses a secure exec).
	ScopeChildren bool `json:"scope_children,omitempty"`
}

// SessionConfig carries per-session presets — currently just the
// operator-declared task class (#123). CLI flag --task overrides
// this field; both default to unset, which leaves the substrate
// defaults in place.
type SessionConfig struct {
	// TaskClass is the operator-declared task class. Must be one
	// of pkg/taskclass.Classes() ("debug" | "implement" | "chat"
	// | "research" | "review") or empty. When set, the CLI applies
	// the matching Profile to whichever flags the operator left
	// unspecified (--model, --ask, compaction threshold, etc.).
	// Explicit CLI flags always win over the task profile.
	//
	// Useful for project-local defaults — e.g. an infra repo's
	// .agents/config.json sets "debug" because debugging is what
	// happens there; operators get the right defaults without
	// having to remember --task=debug on every invocation.
	TaskClass string `json:"task_class,omitempty"`
}

// CompactionConfig configures the automatic context-window compaction
// trigger. Both fields are optional — leave empty for the substrate
// defaults (per-tier thresholds from pkg/modeltier).
type CompactionConfig struct {
	// Threshold is the operator's single utilization threshold. It
	// applies to every model — it displaces the substrate per-tier
	// defaults — except a tier the operator set in ThresholdByTier
	// (#1226). Pointer so absence is distinguishable from the
	// deliberate value 0 (which would disable compaction).
	// Must be in (0, 1) when set.
	Threshold *float64 `json:"threshold,omitempty"`

	// ThresholdByTier overrides per-tier defaults. Keys are tier
	// labels from pkg/modeltier ("frontier", "mid", "small"). Set
	// only the tiers you want to override; the rest take Threshold
	// when it is set, else their package defaults (0.85 / 0.65 /
	// 0.35). Values must be in (0, 1).
	//
	// Example — keep frontier sessions on the historical default
	// while compacting Flash/Haiku much earlier:
	//   "compaction": {
	//     "threshold_by_tier": { "small": 0.30 }
	//   }
	ThresholdByTier map[string]float64 `json:"threshold_by_tier,omitempty"`
}

// CheckpointConfig configures task-boundary checkpointing — Mechanism
// C of docs/archive/context-management-design.md. Distinct from compaction:
// compaction fires on context-window utilization with no model
// involvement, while a checkpoint slices at a *task boundary* and
// frames the handover record as "this task is now done". Turning
// checkpointing off does not turn off context reduction.
type CheckpointConfig struct {
	// Mode selects which parties can declare a task boundary.
	//
	// Values, strongest to weakest:
	//   - "model"    (default) — the model-facing mark_task_done tool,
	//     the operator's /done, and the Checkpointer heuristic are all
	//     live. Today's behavior.
	//   - "operator" — /done and the heuristic stay; mark_task_done is
	//     not registered, so the model cannot self-declare completion.
	//   - "off"      — no checkpointing at all. /done reports that the
	//     agent was built without a checkpointer.
	//
	// Empty == "model".
	//
	// "operator" exists for long-lived services (#905). mark_task_done's
	// description tells the model to use it "generously at natural task
	// boundaries", and its detail arg asks for a completion summary —
	// framing written for an interactive coding session. A daemon
	// consuming machine signals has no conversation about to shift to a
	// new task, so every inbox bundle after a closed incident looks like
	// a boundary; a live deployment produced sixteen mark_task_done
	// calls in one session and answered an unrelated operator question
	// with a completion report instead. A tool description outranks the
	// persona at the point of decision, and a recipe author cannot edit
	// it, so the lever has to be here.
	//
	// This field exists so a recipe can ship its posture instead of
	// relying on every invocation and deploy manifest remembering a
	// flag — same argument as SafetyConfig.Watchdog (#660). It also
	// splits what --no-checkpoint conflated: that flag removes the
	// model's trigger, the operator's /done, and the heuristic
	// together, which is not what its help text promised.
	//
	// CLI override: --checkpoint=model|operator|off. The older
	// --no-checkpoint is retained as an alias for "off".
	Mode string `json:"mode,omitempty"`
}

// UIConfig holds presentation choices for the in-process TUI
// (both internal/tui and the core-tui adapter). Every field is
// optional with sensible defaults — operators only need to set
// what they want to override.
type UIConfig struct {
	// Theme picks the rendering style for the core-tui surface.
	// Three reserved buckets:
	//   - "auto"  (default) — detect via terminal background query.
	//   - "dark"            — force dark theme; skips the OSC-11 query.
	//   - "light"           — force light theme; skips the OSC-11 query.
	// Any other lowercase identifier (letters, digits, dash,
	// underscore) is treated as a named theme from core-tui's
	// BuiltinThemes registry (e.g. "gopher", "google"). The /theme
	// picker writes back through PersistThemeChoice using these
	// names, so the field round-trips picker choices. Unknown
	// names fall back to the auto path at launch.
	Theme string `json:"theme,omitempty"`

	// Mouse enables terminal mouse capture so the wheel scrolls the
	// chat viewport. When enabled, plain click-drag no longer selects
	// text. Terminals route around the capture while a modifier is
	// held: Shift on most, Option on macOS in VS Code (behind a VS
	// Code setting). Pointer so unset means
	// "use the default" (true). Toggle at runtime with /mouse.
	Mouse *bool `json:"mouse,omitempty"`

	// PermissionLayout picks how the TUI draws a permission prompt:
	//   - "overlay" (default) — a centered modal that dims the chat.
	//   - "inline"            — a block in the chat flow, under the
	//                           tool call that asked.
	// Empty means overlay. core-tui's own default is inline; core-agent
	// defaults to the modal because an approval that blocks the agent
	// should not be something the operator can scroll past. Switch at
	// runtime with /permissions layout [inline|overlay], which writes
	// back here through PersistPermissionLayout.
	PermissionLayout string `json:"permission_layout,omitempty"`
}

// PermissionLayout values for UIConfig.PermissionLayout.
const (
	PermissionLayoutInline  = "inline"
	PermissionLayoutOverlay = "overlay"
)

// EffectivePermissionLayout returns the layout the TUI should start
// in: PermissionLayoutInline or PermissionLayoutOverlay. Unset (and,
// defensively, any value Validate would have rejected) maps to
// PermissionLayoutOverlay.
func (u UIConfig) EffectivePermissionLayout() string {
	if u.PermissionLayout == PermissionLayoutInline {
		return PermissionLayoutInline
	}
	return PermissionLayoutOverlay
}

// validatePermissionLayout rejects any ui.permission_layout other
// than "", "inline" or "overlay". Case-sensitive, like ui.theme's
// reserved buckets, so a typo fails loudly instead of silently
// falling back to the default.
func validatePermissionLayout(layout string) error {
	switch layout {
	case "", PermissionLayoutInline, PermissionLayoutOverlay:
		return nil
	default:
		return fmt.Errorf("config: invalid ui.permission_layout %q (want %q or %q; empty means %q)", layout, PermissionLayoutInline, PermissionLayoutOverlay, PermissionLayoutOverlay)
	}
}

// MouseEnabled reports whether mouse capture should be on at
// startup. Defaults to true when the field is unset.
func (u UIConfig) MouseEnabled() bool {
	if u.Mouse == nil {
		return true
	}
	return *u.Mouse
}

// Theme constants for UIConfig.Theme. Reserved buckets;
// any other lowercase identifier accepted by validateUI is
// passed through to core-tui as a named-theme lookup.
const (
	ThemeAuto  = "auto"
	ThemeDark  = "dark"
	ThemeLight = "light"
)

// PricingFileConfig governs the pricing-catalog refresh behavior —
// distinct from ModelConfig.Pricing (which is the per-model rate
// override map). Defaults: refresh enabled, daily cadence, LiteLLM
// upstream. See pkg/pricing and docs/archive/pricing-design.md.
type PricingFileConfig struct {
	// Refresh enables the daily background fetch from Source into
	// ~/.core-agent/pricing.json's external section. Defaults to
	// true (most operators want fresh rates). Disable for
	// air-gapped pods or CI where outbound network is blocked or
	// undesirable.
	//
	// Pointer so the JSON unmarshaler can distinguish "unset
	// (default true)" from "explicit false". A bare `null` or
	// missing field yields the default.
	Refresh *bool `json:"refresh,omitempty"`

	// Source overrides the upstream URL the refresher fetches from.
	// Empty defaults to pricing.DefaultRefreshSource (LiteLLM's
	// model_prices_and_context_window.json). Override for mirrors
	// or internal pricing services.
	Source string `json:"source,omitempty"`
}

// PathScopeConfig holds extra paths that file tools may read/write
// outside the default project + user-home scope. Patterns may be
// exact paths or directory globs (terminating "/...") and are
// typically appended via the "Always allow this path/tree" prompt
// path.
//
// Two shapes coexist:
//   - Allow: legacy untyped list; each entry implicitly grants
//     both read and write so behavior matches what existed before
//     the access-level work landed.
//   - AllowPaths: typed entries with per-path access spec
//     ("r" / "w" / "rw"). New configurations should prefer this
//     form — it lets the operator say "agent may read this tree
//     but writes still prompt", which the legacy list can't
//     express.
type PathScopeConfig struct {
	Allow      []string              `json:"allow,omitempty"`
	AllowPaths []PathScopeAllowEntry `json:"allow_paths,omitempty"`
}

// PathScopeAllowEntry is one typed allow-list entry. Access is one
// of "r" / "w" / "rw" (long forms "read" / "write" / "readwrite"
// also accepted); empty Access fails validation rather than
// silently broadening to rw. Path uses the same matching rules as
// Allow: exact path, "/.../" subtree, or filepath.Match glob.
type PathScopeAllowEntry struct {
	Path   string `json:"path"`
	Access string `json:"access"`
}

// ModelConfig selects the LLM provider and model.
//
// Provider: one of "gemini", "vertex", "anthropic". When empty, the resolver
// auto-detects from the environment (see models.Resolve).
// Name: a model ID, e.g. "gemini-3.7-flash" or "claude-opus-5".
// APIKey: optional inline key for Provider="gemini"; usually unset and
// read from GOOGLE_API_KEY at runtime.
// Vertex: required when Provider="vertex"; project + location.
// Anthropic: optional credentials for Provider="anthropic"; usually unset and
// read from ANTHROPIC_API_KEY at runtime.
// BuiltinTools: optional gate on the provider's server-side built-ins
// (web search, URL context, code execution).
type ModelConfig struct {
	Provider  string           `json:"provider,omitempty" yaml:"provider,omitempty"`
	Name      string           `json:"name" yaml:"name"`
	APIKey    string           `json:"api_key,omitempty" yaml:"api_key,omitempty"`
	Vertex    *VertexConfig    `json:"vertex,omitempty" yaml:"vertex,omitempty"`
	Anthropic *AnthropicConfig `json:"anthropic,omitempty" yaml:"anthropic,omitempty"`
	// Pricing is a per-model rate override keyed by model name
	// (case-insensitive). Survives /model switches mid-session —
	// every model the operator routes to can carry its own rates.
	// Layered with .agents/pricing.json + ~/.core-agent/pricing.json
	// + the compiled-in fallback; see pkg/pricing for the
	// lookup chain. Previously a single *PricingConfig that matched
	// only Model.Name; PR core-agent/#NN renamed the JSON key
	// `pricing` from "{input_per_mtok, output_per_mtok}" to a map.
	Pricing PricingMap `json:"pricing,omitempty" yaml:"pricing,omitempty"`

	// BuiltinTools gates the PROVIDER's server-side built-in tools.
	// Absent (the common case) means every tool keeps its provider
	// default. See BuiltinToolsConfig — and note this is a different
	// axis from `tools.disable` / `--no-builtin-tools`, which govern
	// core-agent's own function tools.
	BuiltinTools *BuiltinToolsConfig `json:"builtin_tools,omitempty" yaml:"builtin_tools,omitempty"`

	// ThinkingLevel is how hard the model thinks on the agent's own
	// turns: "minimal", "low", "medium", "high", "xhigh" or "max"
	// (case-insensitive). Empty leaves the provider's default. core-models
	// maps the level onto each model's own setting: Claude's effort and
	// Gemini 4's thinking level, fitted to what the model accepts (a level
	// the model lacks becomes the next lower one it has), and OpenAI's
	// reasoning effort. Gemini models before 4 receive the level as given.
	// On Claude 4.6 and later any level also turns adaptive thinking on.
	// Side calls (titles, the approver, compaction, digests) keep their
	// own settings. A subagent without its own model.thinking_level
	// inherits this one, including one resolved to a smaller tier model.
	ThinkingLevel string `json:"thinking_level,omitempty" yaml:"thinking_level,omitempty"`
}

// SubagentThinkingLevel is the thinking level spec runs at: its own
// model.thinking_level when set, otherwise the parent's, so a subagent
// that only changes its model name keeps the parent's level.
func (c *Config) SubagentThinkingLevel(spec SubagentSpec) string {
	if spec.Model != nil && strings.TrimSpace(spec.Model.ThinkingLevel) != "" {
		return spec.Model.ThinkingLevel
	}
	return c.Model.ThinkingLevel
}

// thinkingLevels are the accepted model.thinking_level values, lowest
// first.
var thinkingLevels = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

// IsThinkingLevel reports whether level is an accepted
// model.thinking_level value: one of minimal, low, medium, high, xhigh,
// max, case-insensitive and ignoring surrounding space. Empty is not a
// level (it means "unset").
func IsThinkingLevel(level string) bool {
	return slices.Contains(thinkingLevels, strings.ToLower(strings.TrimSpace(level)))
}

// validateThinkingLevel rejects a model.thinking_level core-models would
// not recognise, which it would otherwise ignore silently.
func validateThinkingLevel(level, path string) error {
	if strings.TrimSpace(level) == "" || IsThinkingLevel(level) {
		return nil
	}
	return fmt.Errorf("config: %s.thinking_level %q must be one of %s", path, level, strings.Join(thinkingLevels, ", "))
}

// validateModelBlock runs the per-model checks shared by the top-level
// model block and each subagent's.
func validateModelBlock(m ModelConfig, path string) error {
	if err := validatePromptCacheTTL(m.Anthropic, path); err != nil {
		return err
	}
	return validateThinkingLevel(m.ThinkingLevel, path)
}

// BuiltinToolsConfig gates the provider's server-side built-in tools —
// the ones the model invokes inside the provider's own infrastructure
// and whose results come back folded into the response. core-agent
// never sees a tool call for them, so nothing in the function-tool
// layer can reach them: not `tools.disable`, not a subagent's `tools`
// allowlist, not `--no-builtin-tools` (which is about core-agent's own
// suite). This block is the only lever.
//
// Every field is a tri-state *bool: absent leaves the provider default
// alone, and only an explicit `true` / `false` moves one. That matters
// because the defaults are NOT symmetric across providers — Gemini
// ships web search and URL context on, Anthropic ships web search off
// — so a deployment that switches providers silently switches the
// agent's internet reachability with them. Stating the posture here
// makes it hold across that switch.
//
// The names are provider-neutral, not provider-native:
//
//	web_search      Gemini google_search; Anthropic web_search
//	url_context     Gemini url_context; no Anthropic equivalent
//	code_execution  Gemini code_execution; no Anthropic equivalent
//
// A field with no equivalent on the resolved provider is ignored. That
// only ever fails safe: "no equivalent" means the provider has no such
// tool to leave on, so a `false` that lands nowhere describes a state
// that already holds. The startup summary prints the effective set, so
// an operator can confirm what actually took; unknown keys inside
// builtin_tools also fail config.Load (#1442).
//
// A subagent that declares its own `model` block inherits each field it
// does not set, per field. An operator who turned web search off for
// the project meant it for the whole process; declaring a model must
// not quietly hand it back.
type BuiltinToolsConfig struct {
	// WebSearch toggles server-side web search grounding.
	// Provider defaults: Gemini on, Anthropic off.
	WebSearch *bool `json:"web_search,omitempty" yaml:"web_search,omitempty"`

	// URLContext toggles fetching and grounding on URLs the model
	// decides to visit. Gemini only; default on.
	URLContext *bool `json:"url_context,omitempty" yaml:"url_context,omitempty"`

	// CodeExecution toggles sandboxed Python execution on the
	// provider's servers. Gemini only; default off.
	CodeExecution *bool `json:"code_execution,omitempty" yaml:"code_execution,omitempty"`
}

// PricingMap is the model-keyed override map used by ModelConfig.
// Aliased so future expansions (per-context rates, cached vs
// uncached, etc.) localize to one type.
type PricingMap map[string]PricingConfig

// VertexConfig holds GCP-specific settings for the vertex provider.
type VertexConfig struct {
	Project  string `json:"project" yaml:"project,omitempty"`
	Location string `json:"location" yaml:"location,omitempty"`

	// ContextCache toggles Vertex explicit context caching for the
	// stable request prefix (system instruction + tools). When nil
	// or Enabled != false, caching is ON — the daemon creates a
	// CachedContent resource on the first turn and stamps it onto
	// every subsequent turn's GenerateContentConfig.CachedContent.
	// See docs/archive/vertex-context-caching-design.md and
	// internal/vertexcache/manager.go.
	ContextCache *ContextCacheConfig `json:"context_cache,omitempty" yaml:"context_cache,omitempty"`
}

// ContextCacheConfig tunes Vertex explicit context caching. All
// fields have sensible defaults — an empty struct enables caching
// with the design-doc defaults (6h TTL, 30min refresh window).
//
// Enabled is a pointer so the config surface distinguishes "unset"
// (default ON) from an explicit "off" — operators typing
// `"enabled": false` disable caching while leaving TTL/Refresh in
// place for future re-enabling. The --no-context-cache CLI flag
// takes precedence over both.
type ContextCacheConfig struct {
	// Enabled defaults to true (nil = ON). Set to false to disable
	// caching without touching the other fields.
	Enabled *bool `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	// TTL is how long each Create/Update requests the cache live for.
	// Format: any string time.ParseDuration accepts (e.g. "6h", "30m").
	// Empty → 6h. Vertex caps at 24h.
	TTL string `json:"ttl,omitempty" yaml:"ttl,omitempty"`
	// Refresh triggers a background Update when time-to-expiry drops
	// below this value. Format matches TTL. Empty → 30min.
	Refresh string `json:"refresh,omitempty" yaml:"refresh,omitempty"`
}

// IsEnabled reports whether caching should be turned on given this
// config. Nil receiver → true (default ON when the whole block is
// absent from config.json). Set Enabled to false to disable.
func (c *ContextCacheConfig) IsEnabled() bool {
	if c == nil {
		return true
	}
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// AnthropicConfig holds Claude-specific settings for the anthropic
// provider family. APIKey is used by the first-party "anthropic"
// provider (api.anthropic.com); Vertex is used by "anthropic-vertex"
// (Claude served via Google Vertex AI).
//
// PromptCache toggles Anthropic prompt caching (cache_control
// breakpoints on the stable prefix and the conversation tail). When nil
// or Enabled != false, caching is ON. Unlike Vertex context caching
// this needs no separate resource — the breakpoints ride the ordinary
// Messages request — so it applies to both backends in the family.
// See docs/archive/anthropic-prompt-caching-design.md.
type AnthropicConfig struct {
	APIKey      string             `json:"api_key,omitempty" yaml:"api_key,omitempty"`
	Vertex      *VertexConfig      `json:"vertex,omitempty" yaml:"vertex,omitempty"`
	PromptCache *PromptCacheConfig `json:"prompt_cache,omitempty" yaml:"prompt_cache,omitempty"`
}

// PromptCacheConfig tunes Anthropic prompt caching. An empty struct
// enables caching with the defaults, matching ContextCacheConfig's
// shape so the two provider families read the same way in a config
// file.
//
// Enabled is a pointer so "unset" (default ON) is distinguishable from
// an explicit "off". The --no-prompt-cache CLI flag takes precedence
// over both.
type PromptCacheConfig struct {
	// Enabled defaults to true (nil = ON). Set to false to disable
	// caching for this provider.
	Enabled *bool `json:"enabled,omitempty" yaml:"enabled,omitempty"`

	// TTL is the breakpoint lifetime requested on cache writes:
	// "5m" (default) or "1h". Empty means 5m.
	//
	// The trade is a real one and the reason this is a knob rather
	// than a default: a 1-hour breakpoint bills writes at 2x base
	// input where a 5-minute one bills 1.25x, so it pays only when
	// the gaps between turns routinely exceed five minutes — a
	// human-paced review session, a cron-driven agent, an operator
	// approving each tool call. A tight agentic loop refreshes the
	// 5-minute window on every turn and should stay on the default,
	// where the extra 0.75x would be pure loss.
	//
	// Both TTLs are priced separately and the response reports which
	// one each write used, so the ledger tells the truth either way
	// (#770).
	TTL string `json:"ttl,omitempty" yaml:"ttl,omitempty"`
}

// Prompt-cache breakpoint TTLs accepted by PromptCacheConfig.TTL.
const (
	PromptCacheTTL5m = "5m"
	PromptCacheTTL1h = "1h"
)

// CacheTTL returns the normalized breakpoint TTL — PromptCacheTTL5m or
// PromptCacheTTL1h. Nil receiver, empty value, and (defensively) any
// value Validate would have rejected all resolve to 5m: the cheaper
// TTL is the safe reading of an unclear config.
func (c *PromptCacheConfig) CacheTTL() string {
	if c == nil {
		return PromptCacheTTL5m
	}
	if strings.TrimSpace(c.TTL) == PromptCacheTTL1h {
		return PromptCacheTTL1h
	}
	return PromptCacheTTL5m
}

// validatePromptCacheTTL rejects a TTL that CacheTTL would silently
// resolve to 5m. Falling back would honour a budget the operator did
// not ask for — the two TTLs differ by 60% on write cost — and the only
// place the downgrade would surface is the invoice. path names the
// config location for the message ("model" or "subagents[N].model"),
// since a subagent block is validated by the same rule.
func validatePromptCacheTTL(a *AnthropicConfig, path string) error {
	if a == nil || a.PromptCache == nil {
		return nil
	}
	switch strings.TrimSpace(a.PromptCache.TTL) {
	case "", PromptCacheTTL5m, PromptCacheTTL1h:
		return nil // "" means the 5-minute default.
	default:
		return fmt.Errorf("config: %s.anthropic.prompt_cache.ttl %q must be %q or %q",
			path, a.PromptCache.TTL, PromptCacheTTL5m, PromptCacheTTL1h)
	}
}

// IsEnabled reports whether prompt caching should be turned on given
// this config. Nil receiver → true (default ON when the block is absent
// from config.json).
func (c *PromptCacheConfig) IsEnabled() bool {
	if c == nil || c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// PricingConfig overrides the built-in price table for cost estimation.
// CachedInputPerMTok is the rate for prompt-cache-hit input tokens; when
// zero, cache hits are billed at InputPerMTok (no assumed discount).
// CacheCreationInputPerMTok is the rate for input tokens that WRITE a
// cache entry (Anthropic's cache_creation_input_tokens, a premium over
// base input); when zero, written tokens are billed at InputPerMTok,
// which understates the real bill. It is the 5-minute-TTL rate;
// CacheCreation1hInputPerMTok overrides the 1-hour one, and falls back
// to the 5-minute rate when zero rather than to base input.
type PricingConfig struct {
	InputPerMTok                float64 `json:"input_per_mtok,omitempty"`
	CachedInputPerMTok          float64 `json:"cached_input_per_mtok,omitempty"`
	CacheCreationInputPerMTok   float64 `json:"cache_creation_input_per_mtok,omitempty"`
	CacheCreation1hInputPerMTok float64 `json:"cache_creation_1h_input_per_mtok,omitempty"`
	OutputPerMTok               float64 `json:"output_per_mtok,omitempty"`
}

// PermissionsConfig configures the permission gate.
type PermissionsConfig struct {
	Mode  string   `json:"mode,omitempty"`  // "ask" | "allow" | "yolo" | "plan" | "acceptEdits"
	Allow []string `json:"allow,omitempty"` // pattern allowlist
	Deny  []string `json:"deny,omitempty"`  // pattern denylist

	// UseBuiltinAllow toggles core-agent's built-in conservative
	// read-only allowlist bundle. Defaults to true when nil (the
	// pointer carries an explicit "off" signal vs "unset"). false
	// drops the entire built-in bundle including any opt-ins in
	// BuiltinAllowExtras. See permissions/builtin_allow.go for the
	// bundle catalog.
	UseBuiltinAllow *bool `json:"use_builtin_allow,omitempty"`

	// BuiltinAllowExtras names additional built-in bundles to merge
	// on top of read_only when UseBuiltinAllow is on. Unknown names
	// fail at config-validation time rather than silently dropping
	// permissions. Known bundles: see permissions.KnownBundles().
	BuiltinAllowExtras []string `json:"builtin_allow_extras,omitempty"`

	// RequirePlanArtifact is the deprecated two-state spelling of
	// PlanMode: true means PlanModeRequired, absent/false means "no
	// opinion" (PlanMode, then the task profile, then off). It cannot
	// express PlanModeAdvisory, which is why PlanMode exists.
	//
	// Read it through ResolvedPlanMode rather than directly — a
	// consumer switching on this bool sees "off" for an advisory run
	// and would skip registering record_plan.
	//
	// Deprecated: set PlanMode instead. Removed in v4.0.
	RequirePlanArtifact bool `json:"require_plan_artifact,omitempty"`

	// PlanMode controls the two things record_plan does — persist a
	// plan artifact, and gate mutating tools on one existing —
	// independently, because operators need them independently
	// (#215).
	//
	//   "off"       record_plan is not registered; no artifact, no gate.
	//   "advisory"  record_plan IS registered and the artifact persists
	//               to .agents/plans/plan-N.md, but NO mutating call is
	//               ever blocked on plan state. The audit surface
	//               without the two-turn ceremony — the shape an
	//               autonomous triage or alert-response agent wants.
	//   "required"  advisory plus the plan-first gating pre-check:
	//               mutating tool calls (write/edit/delete/bash, spawn
	//               family, MCP tools) are denied until the model calls
	//               record_plan. Read-only tools and record_plan itself
	//               remain allowed so research happens normally.
	//               Composes with every Mode — even ModeYolo denies
	//               before a plan is recorded; once recorded, the
	//               mode's usual semantics resume.
	//
	// Empty means unset: ResolvedPlanMode falls back to
	// RequirePlanArtifact, then to off. Prompting the model to
	// actually call record_plan in advisory mode is the recipe's job
	// (AGENTS.md / skill instructions) — the runtime only guarantees
	// the tool is there and the artifact lands.
	// See docs/archive/plan-first-design.md.
	PlanMode string `json:"plan_mode,omitempty"`

	// ApprovalTimeout bounds how long one gated call waits for an
	// answer before failing with permissions.ErrPromptExpired. A Go
	// duration string ("10m", "30s"); empty or "0" means wait forever,
	// which is the default and the right answer for a human at a
	// terminal.
	//
	// Set it when the deployment is unattended. An unanswered prompt
	// there is not a slow prompt, it is a stopped agent: the gate
	// serializes prompts and an ordinary turn carries no deadline, so
	// one gated write with nobody attached to /perms/stream blocks the
	// turn indefinitely while the session goes on reporting `working`.
	// From outside the process that is indistinguishable from progress.
	//
	// Pick it from how long the approval channel takes a human to
	// reach, not from how long the tool call takes to run — the clock
	// is measuring the operator, not the cluster.
	ApprovalTimeout string `json:"approval_timeout,omitempty"`

	// ApprovalNotify names a target in the alerts registry to notify
	// when a gated call opens a prompt and nobody is there to see it.
	// Empty (the default) means no out-of-band escalation.
	//
	// The bound ApprovalTimeout sets stops an unwatched prompt from
	// hanging forever; it does not tell anyone the prompt happened.
	// Those are two halves of the same gap and only together do they
	// make a gated daemon operable: without the bound the agent stops,
	// and without the notification it gives up on an approval nobody
	// was ever asked for. An operator running unattended and gated
	// wants both.
	//
	// Deliberately a target NAME rather than a URL. The alerts registry
	// already owns destinations, their auth and their templates, and it
	// is what makes SSRF impossible by construction here as well:
	// nothing in this path can be pointed at an address an operator did
	// not pre-register.
	//
	// Validated eagerly. An unknown name is a config error, and a name
	// whose target this process cannot deliver to (its webhook env is
	// unset) is a startup error where it is wired. Both fail loudly
	// because the failure mode of accepting them is the one the field
	// exists to fix: a deployment that believes it has an approval
	// channel and finds out otherwise from a stalled agent.
	ApprovalNotify string `json:"approval_notify,omitempty"`

	// ApprovalNotifyAfter also sends a prompt that DID reach an attached
	// client to the ApprovalNotify target, once it has gone this long
	// without an answer (#1167). A Go duration string ("15m"); empty,
	// the default, keeps notification to prompts that reached nobody.
	//
	// Being attached is not the same as watching: a TUI left attached
	// while its operator is away absorbs every prompt, and without this
	// the approval channel never hears about any of them. It requires
	// ApprovalNotify, and when ApprovalTimeout is set it must be
	// shorter, since a notification due after the prompt has expired
	// can never be sent.
	ApprovalNotifyAfter string `json:"approval_notify_after,omitempty"`

	// Auto configures the approver model that permission mode "auto"
	// puts in front of a person (#1175, docs/archive/auto-mode-design.md).
	// nil, the default, wires no approver, and permissions.mode "auto"
	// is then a config error.
	Auto *AutoApproverConfig `json:"auto,omitempty"`
}

// AutoApproverConfig configures permission mode "auto"'s approver.
type AutoApproverConfig struct {
	// Model is the approver's model ID, resolved through the session's
	// own provider. Empty uses model.name: the approver then judges
	// with the same model the agent runs on, which is the safer
	// default than a smaller one an operator did not pick.
	Model string `json:"model,omitempty"`

	// Timeout bounds one approver call, as a Go duration string. Empty
	// is DefaultAutoApproverTimeout. A call that runs out escalates to
	// a person, and approval_timeout only starts then.
	Timeout string `json:"timeout,omitempty"`

	// Eligible lists the calls the approver may decide, in the
	// permissions pattern grammar ("bash:go test *", "edit_file:*").
	// Anything else goes to a person without an approver call. Empty
	// makes nothing eligible, so auto behaves exactly like ask.
	Eligible []string `json:"eligible,omitempty"`

	// EligibleBundles names built-in eligibility presets merged with
	// Eligible (#1252): "coding", "k8s_read", "github". See
	// permissions.AutoBundles for what each contains. An unknown name
	// is a startup error. Empty adds nothing.
	EligibleBundles []string `json:"eligible_bundles,omitempty"`

	// TaskFrom lists the caller identities whose injected messages
	// are the operator's task, the text the approver judges a call
	// against. A message counts only when its caller authenticated as
	// one of these identities directly: a proxy asserting the identity
	// on someone's behalf (X-Asserted-Caller) does not count, nor does
	// an anonymous caller. The -p prompt, the REPL, the local TUI and
	// an autonomous run's goal are the task without being listed. Empty
	// means no injected message is the task, so on a daemon every call
	// escalates.
	TaskFrom []string `json:"task_from,omitempty"`

	// InstructionsFile is a file whose text is added to the approver's
	// built-in instructions. A relative path resolves against the
	// agents dir, like content_roots. The file is read once at startup
	// and a missing one is a startup error. Because it steers the gate,
	// a write to it through the file tools takes the same elevated
	// approval as .agents/config.json, and the approver never judges a
	// call that names it. A bash write outside mode "auto" is not
	// covered, as it is not for .agents/config.json.
	InstructionsFile string `json:"instructions_file,omitempty"`

	// Escalation is what happens to a call auto would hand to a person:
	// one the approver may not judge, or one it passed on. "person"
	// (the default, also when empty) asks one, and the call waits up to
	// approval_timeout. "refuse" refuses the call at once and tells the
	// agent why, for a deployment where nobody answers prompts. Whether
	// anybody will is a fact about the deployment, not something the
	// gate can see: a daemon has a prompter whether or not a person is
	// behind it.
	Escalation string `json:"escalation,omitempty"`
}

// Values of AutoApproverConfig.Escalation.
const (
	AutoEscalationPerson = "person"
	AutoEscalationRefuse = "refuse"
)

// RefusesEscalation reports whether permissions.auto.escalation is
// "refuse". Nil-safe.
func (a *AutoApproverConfig) RefusesEscalation() bool {
	return a != nil && a.Escalation == AutoEscalationRefuse
}

// DefaultAutoApproverTimeout is the approver call bound when
// permissions.auto.timeout is unset.
const DefaultAutoApproverTimeout = 30 * time.Second

// ResolvedTimeout parses Timeout: empty is DefaultAutoApproverTimeout,
// and zero or a negative duration is an error, since an unbounded
// approver call would hold the tool call with no prompt open.
func (a AutoApproverConfig) ResolvedTimeout() (time.Duration, error) {
	if a.Timeout == "" {
		return DefaultAutoApproverTimeout, nil
	}
	d, err := time.ParseDuration(a.Timeout)
	if err != nil {
		return 0, fmt.Errorf("permissions.auto.timeout %q: %w (want a Go duration like \"30s\")", a.Timeout, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("permissions.auto.timeout %q must be positive; omit it for the %s default", a.Timeout, DefaultAutoApproverTimeout)
	}
	return d, nil
}

// InstructionsPath is InstructionsFile resolved against agentsDir, or
// "" when no file is configured. A leading "~/" is the user's home
// directory. A relative path with no agentsDir is returned as written,
// relative to the process's working directory.
func (a AutoApproverConfig) InstructionsPath(agentsDir string) string {
	p := strings.TrimSpace(a.InstructionsFile)
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, rest)
		}
	}
	if p == "" || filepath.IsAbs(p) || agentsDir == "" {
		return p
	}
	return filepath.Join(agentsDir, p)
}

func (a *AutoApproverConfig) validate() error {
	if a == nil {
		return nil
	}
	if _, err := a.ResolvedTimeout(); err != nil {
		return err
	}
	for i, e := range a.Eligible {
		if strings.TrimSpace(e) == "" {
			return fmt.Errorf("permissions.auto.eligible[%d] is empty", i)
		}
	}
	for i, b := range a.EligibleBundles {
		if strings.TrimSpace(b) == "" {
			return fmt.Errorf("permissions.auto.eligible_bundles[%d] is empty", i)
		}
	}
	for i, id := range a.TaskFrom {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("permissions.auto.task_from[%d] is empty", i)
		}
		if id != strings.TrimSpace(id) {
			return fmt.Errorf("permissions.auto.task_from[%d] %q has surrounding spaces, and identities match exactly", i, id)
		}
	}
	if a.InstructionsFile != "" && strings.TrimSpace(a.InstructionsFile) == "" {
		return fmt.Errorf("permissions.auto.instructions_file is blank; omit it, or name a file")
	}
	switch a.Escalation {
	case "", AutoEscalationPerson, AutoEscalationRefuse:
	default:
		return fmt.Errorf("permissions.auto.escalation %q: want %q or %q", a.Escalation, AutoEscalationPerson, AutoEscalationRefuse)
	}
	return nil
}

// validateAutoMode is what permissions.mode "auto" requires (#1175).
// Without an approver it would ask a person about every call while the
// chip said a model was approving them; without approval_timeout an
// escalated call on a daemon would wait forever (decision 12).
func (p PermissionsConfig) validateAutoMode() error {
	if p.Auto == nil {
		return errors.New(`config: permissions.mode "auto" requires a permissions.auto block: it configures the approver model that decides calls before a person is asked`)
	}
	d, err := p.ResolvedApprovalTimeout()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if d <= 0 {
		return errors.New(`config: permissions.mode "auto" requires permissions.approval_timeout: an escalated call would otherwise wait for an answer forever`)
	}
	return nil
}

// ResolvedApprovalTimeout parses ApprovalTimeout. Empty is zero (wait
// forever) rather than an error, so an omitted field keeps the
// pre-existing behaviour; a negative duration is an error rather than
// silently clamped, because "-10m" is a typo for "10m" often enough
// that treating it as "no bound" would hand an operator the opposite of
// what they asked for on a deployment they cannot watch.
func (p PermissionsConfig) ResolvedApprovalTimeout() (time.Duration, error) {
	if p.ApprovalTimeout == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(p.ApprovalTimeout)
	if err != nil {
		return 0, fmt.Errorf("permissions.approval_timeout %q: %w (want a Go duration like \"10m\")", p.ApprovalTimeout, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("permissions.approval_timeout %q is negative; use a positive duration, or omit the field to wait indefinitely", p.ApprovalTimeout)
	}
	return d, nil
}

// validateApprovalNotifyAfter rejects a notify-after that could never
// send anything: one with no target to send to, and one due at or after
// the moment the prompt expires.
func (p PermissionsConfig) validateApprovalNotifyAfter() error {
	after, err := p.ResolvedApprovalNotifyAfter()
	if err != nil || after == 0 {
		return err
	}
	if p.ApprovalNotify == "" {
		return fmt.Errorf("permissions.approval_notify_after=%q has no permissions.approval_notify target to send to", p.ApprovalNotifyAfter)
	}
	timeout, err := p.ResolvedApprovalTimeout()
	if err != nil {
		return err
	}
	if timeout > 0 && after >= timeout {
		return fmt.Errorf("permissions.approval_notify_after=%q is not shorter than permissions.approval_timeout=%q, so the prompt would expire before the notification is due", p.ApprovalNotifyAfter, p.ApprovalTimeout)
	}
	return nil
}

// ResolvedApprovalNotifyAfter parses ApprovalNotifyAfter. Empty is zero
// (off). A negative duration is an error for the reason
// ResolvedApprovalTimeout gives.
func (p PermissionsConfig) ResolvedApprovalNotifyAfter() (time.Duration, error) {
	if p.ApprovalNotifyAfter == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(p.ApprovalNotifyAfter)
	if err != nil {
		return 0, fmt.Errorf("permissions.approval_notify_after %q: %w (want a Go duration like \"15m\")", p.ApprovalNotifyAfter, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("permissions.approval_notify_after %q is negative; use a positive duration, or omit the field", p.ApprovalNotifyAfter)
	}
	return d, nil
}

// ResolvedPlanMode reports the effective plan mode, folding the
// deprecated RequirePlanArtifact bool forward. This is the ONLY
// supported way to ask "is record_plan registered" or "is the gate
// armed" — reading either field raw is how the two spellings drift.
//
// PlanMode wins when set, since it is the more expressive field and an
// operator who wrote it meant it. An unknown value can't reach here:
// Validate rejects it at load.
func (p PermissionsConfig) ResolvedPlanMode() string {
	switch p.PlanMode {
	case PlanModeOff, PlanModeAdvisory, PlanModeRequired:
		return p.PlanMode
	}
	if p.RequirePlanArtifact {
		return PlanModeRequired
	}
	return PlanModeOff
}

// PlanToolRegistered reports whether record_plan should be registered
// for this config. True in both advisory and required — the artifact is
// the point of advisory mode.
func (p PermissionsConfig) PlanToolRegistered() bool {
	return p.ResolvedPlanMode() != PlanModeOff
}

// PlanGateArmed reports whether mutating tool calls are denied until a
// plan is recorded. True in required mode only.
func (p PermissionsConfig) PlanGateArmed() bool {
	return p.ResolvedPlanMode() == PlanModeRequired
}

// PlanModeSet reports whether the config expressed an opinion about
// plan mode at all, in either spelling. Distinct from
// ResolvedPlanMode() != PlanModeOff, which cannot tell "the operator
// wrote off" from "the operator said nothing" — a precedence chain
// with a task-class default underneath it needs that difference.
func (p PermissionsConfig) PlanModeSet() bool {
	return p.PlanMode != "" || p.RequirePlanArtifact
}

// PlanModeSpelling reports which field supplied the resolved mode:
// "plan_mode", "require_plan_artifact", or "" when neither was set.
// Only for operator-facing provenance messages; behavior must come
// from ResolvedPlanMode and its two predicates.
func (p PermissionsConfig) PlanModeSpelling() string {
	switch {
	case p.PlanMode != "":
		return "plan_mode"
	case p.RequirePlanArtifact:
		return "require_plan_artifact"
	default:
		return ""
	}
}

// NormalizePlanMode collapses the two spellings into PlanMode alone
// and clears the deprecated bool, making PlanMode the single source of
// truth for everything downstream. Call it once, after CLI flags have
// been folded in. Keeping two fields *in sync* is the drift this whole
// pair exists to prevent, so nothing re-reads the bool afterwards.
func (p *PermissionsConfig) NormalizePlanMode(mode string) {
	p.PlanMode = mode
	p.RequirePlanArtifact = false
}

// AgentConfig tunes runtime agent behavior.
type AgentConfig struct {
	MaxSteps int `json:"max_steps,omitempty"`

	// AppendSystemPrompt is layer-5 operator text appended to the
	// assembled system prompt (agent.WithExtraInstruction) — the
	// documented, encouraged customization path: the harness
	// contract and mode overlay stay intact underneath. Mirrored by
	// the --append-system-prompt flag (flag beats config). #459.
	AppendSystemPrompt string `json:"append_system_prompt,omitempty"`

	// SystemPromptFile names a file whose contents REPLACE the
	// assembled system prompt wholesale (agent.WithInstruction).
	// You lose the harness contract — compaction summaries arrive
	// unexplained and tool-use degradation is on you; prefer
	// AppendSystemPrompt. Mirrored by --system-prompt-file (flag
	// beats config). #459.
	SystemPromptFile string `json:"system_prompt_file,omitempty"`

	// MaxTurnCostUSD caps a single conversation turn's cumulative
	// spend. When the post-turn hook detects spend ≥ this value, the
	// agent emits a structured turn-error (kind=cost_ceiling) and
	// refuses new turns until the operator clears the flag via
	// Agent.ResetCostCeiling. Pointer so unset is distinguishable
	// from the deliberate 0 (which would mean "no budget — refuse
	// every turn", which we treat as "disabled"). 0 or negative ==
	// disabled. Defense against the read-file-loop class of bug
	// (#144) within a single turn.
	MaxTurnCostUSD *float64 `json:"max_turn_cost_usd,omitempty"`

	// MaxSessionCostUSD caps the session's cumulative spend across
	// all turns (parent + subtask). Tripped → same behavior as
	// MaxTurnCostUSD. Useful for long-running autonomous deploys
	// where individual turns are reasonable but the session adds up.
	MaxSessionCostUSD *float64 `json:"max_session_cost_usd,omitempty"`

	// MaxDailyCostUSD caps the process-wide rolling 24-hour spend across
	// all sessions in the daemon (and standalone CLI runs sharing a
	// session database) (#1275). Pointer so unset is distinguishable
	// from an explicit 0 (disabled). Negative values are rejected at
	// load time. Mirrored by --max-daily-cost-usd (flag beats config).
	MaxDailyCostUSD *float64 `json:"max_daily_cost_usd,omitempty"`

	// AutoContinue controls continuing restart-interrupted turns
	// automatically (#539, #559, docs/archive/auto-continue-design.md). Nil/absent
	// leaves the feature at its precondition-gated default (on for a
	// multi-session or --no-repl daemon with a durable eventlog, off
	// elsewhere — see AutoContinueConfig.Enabled). A session interrupted
	// mid-turn by a daemon restart resumes with intact history; whether it
	// then finishes the turn or waits for the next message is what this
	// controls. Applies to lazily-resumed multi-session agents; autonomous
	// runs have their own checkpoint/resume machinery.
	AutoContinue *AutoContinueConfig `json:"auto_continue,omitempty"`

	// SessionTitle controls whether each session gets a short label
	// derived from its first prompt, so a session picker lists work
	// instead of IDs (#808). Nil/absent = on: the cost is one
	// cheap-tier call per session, and a picker full of UUIDs is not
	// a picker. Set false to turn the call off — the session keeps
	// whatever an operator names it by hand, so this disables
	// inference, not titles.
	//
	// Pointer for the usual reason: absent has to be distinguishable
	// from a deliberate false.
	SessionTitle *bool `json:"session_title,omitempty"`

	// DisplayName overrides the brand line at the top of the TUI. By
	// default the TUI shows the AppName (e.g. "core-agent"); set this
	// to give the agent a human-friendly identity ("Triage Bot",
	// "Code Reviewer", etc.). Empty falls back to AppName.
	DisplayName string `json:"display_name,omitempty"`

	// Description is a one-line summary of what this agent does.
	// Used in two places: (1) ADK's llmagent.Config.Description, which
	// becomes part of the system prompt ("you are an agent named X,
	// description: ..."), and (2) the /.well-known/agent-card.json
	// `description` field if the card endpoint is enabled. Set once,
	// fanned out to both. Empty = no description in the system prompt
	// and the card endpoint stays off unless --agent-card-description
	// overrides.
	Description string `json:"description,omitempty"`

	// MaxWallclockSeconds bounds one turn / session wall-clock runtime
	// in seconds when imported from a workload bundle (#1402). Zero
	// means unset.
	MaxWallclockSeconds int `json:"max_wallclock_seconds,omitempty"`

	// FinalReport grants a capped agent or subagent (sync task subagent,
	// per-turn max_steps, or async/autonomous background subagent) one final
	// tool-withdrawn synthesis call at its turn, cost, or wallclock ceiling
	// — keeping only finish_task or return_result dispatchable when present
	// while preserving declared tools (#1402, #1500, #1623, #1304).
	FinalReport bool `json:"final_report,omitempty"`

	// SoftBudgetThreshold optionally arms a single soft wrap-up notice for
	// autonomous/background subagents once cumulative spend reaches this
	// fraction of budgets.max_cost_usd (in (0, 1), e.g. 0.80 for 80%) or
	// within the final 2 turns of budgets.max_turns (#1304). Zero disables.
	SoftBudgetThreshold float64 `json:"soft_budget_threshold,omitempty"`
}

// AutoContinueConfig tunes opt-in continuation of restart-interrupted
// turns (#539). See docs/archive/auto-continue-design.md for the full
// semantics, including the crash-loop breaker that ships with the
// boot scan.
type AutoContinueConfig struct {
	// Enabled turns the feature on. A *bool tristate (#559): nil (unset,
	// or a nil parent pointer) means "on by default when the feature can
	// apply" — i.e. a multi-session daemon or a --no-repl single-user
	// daemon with a durable eventlog; interactive REPL/TUI and in-process
	// library use are excluded by that precondition, so they never
	// auto-continue by default. An explicit false is a hard opt-out; an
	// explicit true forces it on (and, in a mode where it cannot apply,
	// warns and is ignored). The precondition gate lives in
	// pkg/compose.ResolveAutoContinue since config alone cannot see the
	// run mode or eventlog presence.
	Enabled *bool `json:"enabled,omitempty"`

	// Freshness bounds how old an interruption may be and still get
	// auto-continued, as a time.Duration string. Omitted/empty
	// defaults to "1h". Explicit "0s" disables the window (always
	// continue). Staler interruptions wait for the next real
	// message.
	Freshness string `json:"freshness,omitempty"`

	// MaxPerBoot caps how many sessions the boot-time scan will
	// continue in one daemon start, oldest interruption first.
	// Omitted/0 defaults to 10. (The scan itself lands with the
	// design doc's PR 2; the lazy-resume trigger ignores this cap —
	// a touched session is one the operator is already paying
	// attention to.)
	MaxPerBoot int `json:"max_per_boot,omitempty"`

	// Retry controls the in-lifetime retry driver: a background pass
	// that re-attempts a stranded continuation without waiting for a
	// reboot or a human message (#575 defect B), so a transient
	// continuation failure self-heals on a long-lived daemon. It stays
	// bounded by the crash-loop breaker + per-session cumulative cap —
	// a daemon-killing turn kills the driver too, so only survivable
	// failures are ever re-fired.
	//
	// A *bool so the default (nil) can be "on wherever auto-continue is
	// enabled": with the driver on, the promise shifts from "one
	// automatic retry, then wait for a human" to "self-heal up to the
	// cap, minutes apart, unattended". Set an explicit false to keep the
	// one-shot-then-wait contract.
	Retry *bool `json:"retry,omitempty"`

	// RetryInterval is how often the retry driver re-runs a guarded
	// pass, as a time.Duration string. Omitted/empty defaults to "5m".
	// The per-session single-retry guard (breakerWindow, 10m) is the
	// effective per-session cadence, so values below it simply no-op on
	// recently-attempted sessions. Must parse and be > 0.
	RetryInterval string `json:"retry_interval,omitempty"`
}

// RetryEnabled reports whether the in-lifetime retry driver should run.
// Nil (unset) defaults to on — the driver is enabled wherever
// auto-continue itself is enabled; an explicit false opts out. Callers
// must have already checked Enabled.
func (c *AutoContinueConfig) RetryEnabled() bool {
	if c == nil {
		return false
	}
	return c.Retry == nil || *c.Retry
}

// ToolOutputConfig caps tool result size before it enters model context.
type ToolOutputConfig struct {
	MaxBytes int                              `json:"max_bytes,omitempty"`
	MaxLines int                              `json:"max_lines,omitempty"`
	PerTool  map[string]ToolOutputPerToolCaps `json:"per_tool,omitempty"`
}

// ToolOutputPerToolCaps overrides global tool-output limits for one tool.
type ToolOutputPerToolCaps struct {
	MaxBytes int `json:"max_bytes,omitempty"`
	MaxLines int `json:"max_lines,omitempty"`
}

// ToolsConfig configures the bundled CLI's built-in tool suite.
//
// Disable lists tools to turn off. Names must match the canonical
// built-in names (see tools.BuiltinToolNames). Unknown names cause
// a startup error from tools.BuiltinTools.Disable, so typos fail
// loudly rather than silently leaving a tool on.
//
// The CLI's --disable-tools flag composes with this list by union;
// --no-builtin-tools disables the entire suite and makes Disable moot.
type ToolsConfig struct {
	Disable       []string            `json:"disable,omitempty"`
	WaitAndVerify WaitAndVerifyConfig `json:"wait_and_verify,omitempty"`
	CallPeer      CallPeerConfig      `json:"call_peer,omitempty"`
	SpawnAgent    SpawnAgentConfig    `json:"spawn_agent,omitempty"`
	Policies      []ToolPolicyConfig  `json:"policies,omitempty"`
}

// ToolPolicyConfig declares a per-tool mutation classification,
// freshness precondition, and prior-state capture rule (#1402).
type ToolPolicyConfig struct {
	Name           string                  `json:"name" yaml:"name"`
	Mutating       *bool                   `json:"mutating,omitempty" yaml:"mutating,omitempty"`
	ParkHintFields []string                `json:"park_hint_fields,omitempty" yaml:"park_hint_fields,omitempty"`
	Precondition   *ToolPreconditionConfig `json:"precondition,omitempty" yaml:"precondition,omitempty"`
	Capture        *ToolCaptureConfig      `json:"capture,omitempty" yaml:"capture,omitempty"`
}

// ToolPreconditionConfig declares a read-only freshness check before a
// mutating tool call consumes a change-set grant (#1402).
type ToolPreconditionConfig struct {
	Read     string            `json:"read" yaml:"read"`
	Args     map[string]any    `json:"args,omitempty" yaml:"args,omitempty"`
	ArgsFrom map[string]string `json:"args_from,omitempty" yaml:"args_from,omitempty"`
	Fields   []string          `json:"fields,omitempty" yaml:"fields,omitempty"`
}

// ToolCaptureConfig declares prior-state capture and optional revert
// synthesis before a mutating tool executes (#1402).
type ToolCaptureConfig struct {
	Read     string            `json:"read" yaml:"read"`
	Args     map[string]any    `json:"args,omitempty" yaml:"args,omitempty"`
	ArgsFrom map[string]string `json:"args_from,omitempty" yaml:"args_from,omitempty"`
	Fields   []string          `json:"fields,omitempty" yaml:"fields,omitempty"`
	Revert   *ToolRevertConfig `json:"revert,omitempty" yaml:"revert,omitempty"`
}

// ToolRevertConfig declares the inverse tool call recorded in a prior-state
// capture (#1402).
type ToolRevertConfig struct {
	Call            string            `json:"call" yaml:"call"`
	Args            map[string]any    `json:"args,omitempty" yaml:"args,omitempty"`
	ArgsFromChange  map[string]string `json:"args_from_change,omitempty" yaml:"args_from_change,omitempty"`
	ArgsFromCapture map[string]string `json:"args_from_capture,omitempty" yaml:"args_from_capture,omitempty"`
}

// SpawnAgentConfig tunes the `spawn_agent` built-in — in-process
// delegation to a subagent (#626). It sits beside CallPeerConfig
// because the two are the same shape of thing: a delegation tool whose
// blocking form has to be bounded so a slow callee can't pin the
// parent's turn open.
//
// The subagents themselves are declared in the top-level `subagents`
// array; this is only the tool's own knobs.
type SpawnAgentConfig struct {
	// SyncWaitTimeout bounds how long `spawn_agent {wait: true}` holds
	// the parent's turn open, as a time.Duration string ("10m").
	// Omitted/empty keeps the 5m default.
	//
	// The cap is on the *wait*, not on the subagent: past it the tool
	// returns and the subagent keeps running, its result delivered on
	// a later turn as a pushed report. So raising this trades parent
	// latency for the parent seeing the answer in the turn that asked
	// for it — which is what a deep diagnostic wants, since a parent
	// that gets a timeout tends to redo the work itself (#692).
	//
	// An explicit "0s" removes the cap: the wait then ends when the
	// subagent finishes on its own turn/wallclock budget, or when the
	// parent's context is canceled. That is a real setting for a
	// recipe with tight per-subagent budgets, not a way to hang — but
	// it does mean the subagent's budgets are the only bound left.
	// Negative is rejected.
	SyncWaitTimeout string `json:"sync_wait_timeout,omitempty"`
}

// CallPeerConfig configures the `call_peer` built-in — named
// delegation to another core-agent daemon registered with this one's
// peer hub (#595, docs/archive/kube-agents-platform-fit.md Gap 2).
//
// Off by default, and Enabled alone is not enough: the daemon must
// also be running as a peer hub (--attach-peer-hub), because the
// registry is the only place the tool will accept a destination from.
// Asking for the tool without a hub is a startup error, not a silently
// inert tool.
type CallPeerConfig struct {
	// Enabled registers the tool. Absent it, a hub daemon can still be
	// registered WITH by peers; it just can't call them.
	Enabled bool `json:"enabled,omitempty"`

	// Name renames the tool (default "call_peer"). Recipes with their
	// own vocabulary for delegation can match it. Note the permission
	// key follows the name: rename to "ask_operator" and the allow
	// pattern becomes "ask_operator:<peer>".
	Name string `json:"name,omitempty"`

	// Description replaces the model-facing description. Use it to
	// pin the prompt shape a fleet expects ("always name the cluster
	// and the namespace"); the built-in text explains the mechanics
	// but knows nothing about the deployment.
	Description string `json:"description,omitempty"`

	// TokenEnv names the env var holding the bearer token this agent
	// presents to peers. Empty means unauthenticated calls, which only
	// makes sense when the peers themselves run without
	// attach.token_env. Named-but-empty at call time is an error, not
	// an anonymous request.
	TokenEnv string `json:"token_env,omitempty"`

	// TimeoutSeconds bounds one delegated call end to end. Default 120;
	// ceiling 900. The callee runs a full agent turn, so this is not an
	// HTTP timeout — but it must stay short enough that a wedged peer
	// can't pin this agent's turn open indefinitely.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`

	// MaxResponseBytes caps how much of the peer's answer enters this
	// agent's context. Default 16384. Over the cap the answer is cut
	// and flagged truncated; the peer's session ID comes back either
	// way, so the full transcript stays reachable.
	MaxResponseBytes int `json:"max_response_bytes,omitempty"`
}

// WaitAndVerifyConfig bounds the wait_and_verify poll loop (#648).
// Zero values mean the built-in defaults; see pkg/tools.
type WaitAndVerifyConfig struct {
	// PollAllow names tools that may be polled despite not being
	// classified read-only by the runtime, which would otherwise
	// refuse them at the fail-safe "mutating" side of
	// tools.IsReadOnlyTool. Listing a tool here is the operator
	// asserting it only observes state.
	//
	// Try the two cheaper doors first. A server that publishes MCP
	// readOnlyHint annotations classifies its own tools and needs
	// nothing here at all; a server that publishes none but is
	// read-only in its entirety — a provider's /mcp/read-only
	// endpoint — wants `read_only: true` on the ServerSpec in
	// mcp.json (#693). This list is what is left: a pollable tool on
	// an unannotated server that also mutates.
	//
	// Names are the ones the model sees, i.e. namespaced for MCP
	// ("gke_get_pod" and not "get_pod").
	PollAllow []string `json:"poll_allow,omitempty"`

	// MaxTimeoutSeconds caps the total wall clock one wait may spend.
	// Default 300. A call asking for more is rejected rather than
	// silently shortened.
	MaxTimeoutSeconds int `json:"max_timeout_seconds,omitempty"`

	// MaxAttempts caps how many times one wait may call its target.
	// Default 60.
	MaxAttempts int `json:"max_attempts,omitempty"`
}

// SubagentSpec declares one in-process subagent the parent agent may call
// by name. Subagents are wired in cmd/core-agent onto the shipped subagent
// substrate (agent.WithSubagents / agent.NewSubagentTool) — see
// docs/archive/declarative-subagents-design.md. This type is the on-disk schema;
// it carries no runtime behavior.
//
// A subagent runs on its own Model (or the parent's, when Model is nil)
// and its own Instructions (which support the @include directive).
//
// There are two ways to give a subagent a tool surface:
//
//   - Inline refs against the SHARED config (Root unset). MCP names servers
//     from .agents/mcp.json, Skills names skills from .agents/skills/, Tools
//     is a built-in allowlist. Each dimension inherits the parent's full
//     surface when unset, selects a subset when a non-empty list, or grants
//     none when an explicit empty list (e.g. "mcp": []). The whole recipe
//     stays in one config.json + one mcp.json + one skills/ tree.
//   - A dedicated content root (Root set). Root names a trusted directory
//     the subagent loads as its OWN scope, independent of the parent: its
//     persona auto-assembles from <root>/AGENTS.md (Instructions overrides),
//     skills load from <root>/skills/, and MCP servers from <root>/mcp.json.
//     The parent loads none of it — this is how a subagent gets a persona,
//     skills, or servers the parent must NOT have (e.g. a read-only
//     single-cluster specialist under a fleet parent). With Root set, MCP
//     and Skills (when non-empty) filter WITHIN the root; Tools remains a
//     built-in allowlist (built-ins live in the binary, not a directory).
//     See docs/archive/declarative-subagents-design.md, "Per-subagent content root".
//
// A declarative subagent is operator-authored and trusted, but still bound
// by the same permission gate (and require_plan_artifact) as the parent, so
// it cannot escalate.
// Subagent execution modes for SubagentSpec.Mode (#1401).
const (
	SubagentModeChat       = "chat"
	SubagentModeTask       = "task"
	SubagentModeSingleTurn = "single_turn"
)

// Subagent capability declarations for SubagentSpec.Capability (#1401).
const (
	CapabilityReadOnly       = "read_only"
	CapabilityChangeExecutor = "change_executor"
)

// MCPToolAllowlist narrows a subagent's access to a specific MCP server
// down to an explicit list of upstream tool names (#1401).
type MCPToolAllowlist struct {
	Server string   `json:"server" yaml:"server"`
	Tools  []string `json:"tools" yaml:"tools"`
}

type SubagentSpec struct {
	Name         string             `json:"name" yaml:"name,omitempty"`
	Description  string             `json:"description,omitempty" yaml:"description,omitempty"`
	Instructions string             `json:"instructions,omitempty" yaml:"instructions,omitempty"`
	Mode         string             `json:"mode,omitempty" yaml:"mode,omitempty"`
	OutputSchema string             `json:"output_schema,omitempty" yaml:"output_schema,omitempty"`
	Tier         string             `json:"tier,omitempty" yaml:"tier,omitempty"`
	Capability   string             `json:"capability,omitempty" yaml:"capability,omitempty"`
	Model        *ModelConfig       `json:"model,omitempty" yaml:"model,omitempty"`
	MaxDepth     int                `json:"max_depth,omitempty" yaml:"max_depth,omitempty"`
	Tools        []string           `json:"tools,omitempty" yaml:"tools,omitempty"`
	MCP          []string           `json:"mcp,omitempty" yaml:"mcp,omitempty"`
	MCPTools     []MCPToolAllowlist `json:"mcp_tools,omitempty" yaml:"mcp_tools,omitempty"`
	Skills       []string           `json:"skills,omitempty" yaml:"skills,omitempty"`
	Root         string             `json:"root,omitempty" yaml:"root,omitempty"`

	// Budgets bounds one delegation to this subagent. Honored on BOTH
	// doors the subagent is reachable through — as a parent tool call
	// and by spawn_agent reference — because a cap that binds only one
	// of them is worse than none: the operator reads the config and
	// believes the subagent is bounded.
	//
	// Zero/omitted means "no declared cap": the async door then falls
	// back to the manager's defaults (50 turns / $1 / 10m), and the
	// synchronous door stays unbounded, which is what it has always
	// been. A per-spawn override may only tighten what is declared here.
	Budgets *SubagentBudgets `json:"budgets,omitempty" yaml:"budgets,omitempty"`

	// Scheduler picks the between-turn scheduler for a spawn_agent
	// spawn of this subagent: "sleep" (sleep in-process until the wake
	// the subagent asks for with schedule_next_turn), "none", or
	// "default"/"" (the manager's default, which core-agent leaves
	// unset). With a scheduler the subagent is a standing worker that
	// loops until a budget or an explicit return; without one it
	// finishes as soon as it stops calling tools. The async budget
	// defaults (10m wall-clock among them, sleep included) still apply,
	// so a long-lived worker needs Budgets raised.
	//
	// It is the operator-vetted way to get a standing worker on a daemon
	// started with --no-repl, where an ad-hoc spawn_agent can't pick a
	// scheduler because ad-hoc spawns are off. Only the spawn_agent door
	// reads it: calling the subagent as a parent tool runs one
	// delegation, which has no turns to schedule between.
	Scheduler string `json:"scheduler,omitempty" yaml:"scheduler,omitempty"`

	// Inherit lists parent context items automatically appended verbatim
	// to every delegation to this subagent on both the synchronous
	// parent-tool door and the spawn_agent reference door (#1499).
	// Supported values: SubagentInheritInput ("input"), which appends
	// the parent turn's triggering message without the parent model
	// re-typing it.
	Inherit []string `json:"inherit,omitempty" yaml:"inherit,omitempty"`

	// Remote configures this subagent as an out-of-process A2A v0.3
	// delegate (#1396). When set, spawn_agent {agent: "<name>"} routes
	// to the configured A2A endpoint (message/stream when the remote
	// card advertises streaming, else message/send + tasks/get polling)
	// instead of launching an in-process ADK agent. Mutually exclusive
	// with in-process fields (root, instructions, model, tools, mcp,
	// skills, scheduler, max_depth, memory).
	Remote *SubagentRemoteConfig `json:"remote,omitempty" yaml:"remote,omitempty"`

	// Memory configures per-subagent private and shared memory mounts.
	// Honored identically on both synchronous tool delegations and
	// predefined spawn_agent calls (#948, #1192).
	Memory *SubagentMemoryConfig `json:"memory,omitempty" yaml:"memory,omitempty"`

	fromMarkdown bool   `json:"-" yaml:"-"`
	baseDir      string `json:"-" yaml:"-"`
}

// SubagentInheritInput is the SubagentSpec.Inherit item that appends the
// parent turn's triggering message verbatim to the subagent's prompt (#1499).
const SubagentInheritInput = "input"

// InheritsInput reports whether s.Inherit includes SubagentInheritInput.
func (s SubagentSpec) InheritsInput() bool {
	for _, item := range s.Inherit {
		if strings.TrimSpace(item) == SubagentInheritInput {
			return true
		}
	}
	return false
}

// EffectiveMode returns the subagent's execution mode, defaulting to
// SubagentModeChat ("chat") when Mode is unset.
func (s SubagentSpec) EffectiveMode() string {
	if s.Mode == "" {
		return SubagentModeChat
	}
	return s.Mode
}

// FromMarkdown reports whether this SubagentSpec was loaded from a
// .agents/subagents/<name>.md file rather than inline in config.json.
func (s SubagentSpec) FromMarkdown() bool {
	return s.fromMarkdown
}

// BaseDir returns the directory against which relative file references
// on this SubagentSpec (such as OutputSchema) resolve.
func (s SubagentSpec) BaseDir() string {
	return s.baseDir
}

// SetBaseDir sets the base directory used to resolve relative paths on
// this SubagentSpec (such as OutputSchema).
func (s *SubagentSpec) SetBaseDir(dir string) {
	s.baseDir = dir
}

// ResolveTierModel resolves a subagent tier ("small", "mid", "frontier")
// against the parent's provider (or model family when provider is empty)
// and returns a ModelConfig inheriting the parent's provider/credentials
// with the resolved model ID (#1401).
func (c *Config) ResolveTierModel(tier string) (*ModelConfig, error) {
	if err := modeltier.Tier(tier).Validate(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	provider := c.Model.Provider
	if provider == ProviderEcho || provider == ProviderScripted || c.Model.Name == "echo" {
		mc := c.Model
		return &mc, nil
	}
	if p, ok := c.Profile(provider); ok {
		expanded, err := profile.Expand(p)
		if err != nil {
			return nil, fmt.Errorf("config: tier %q: %w", tier, err)
		}
		id := expanded.Tiers[profile.Tier(tier)]
		if id == "" {
			return nil, fmt.Errorf("config: provider profile %q declares no %q tier (declare tiers.%s in the profile, or name the model)", p.Name, tier, tier)
		}
		mc := c.Model
		mc.Name = id
		return &mc, nil
	}
	family := provider
	if family == "" {
		switch {
		case strings.HasPrefix(c.Model.Name, "gemini-"):
			family = ProviderGemini
		case strings.HasPrefix(c.Model.Name, "claude-"):
			family = ProviderAnthropic
		default:
			return nil, fmt.Errorf("config: tier %q: cannot determine provider family from root model %q (set model.provider)", tier, c.Model.Name)
		}
	}
	name := taskclass.ModelForTier(family, tier)
	if name == "" {
		return nil, fmt.Errorf("config: tier %q: no model mapped for provider %q", tier, family)
	}
	mc := c.Model
	mc.Name = name
	return &mc, nil
}

// SubagentRemoteAuthBearer is the supported authentication scheme for
// remote A2A subagents.
const SubagentRemoteAuthBearer = "bearer"

// SubagentRemoteConfig configures an out-of-process A2A v0.3 subagent.
type SubagentRemoteConfig struct {
	// A2A is the remote agent card URL (or base URL, to which
	// /.well-known/agent-card.json is appended automatically).
	A2A string `json:"a2a,omitempty" yaml:"a2a,omitempty"`

	// Endpoint is the JSON-RPC 2.0 endpoint URL, bypassing card
	// discovery when A2A is unset.
	Endpoint string `json:"endpoint,omitempty" yaml:"endpoint,omitempty"`

	// Skill is the default skill ID sent in message metadata when
	// invoking the remote agent.
	Skill string `json:"skill,omitempty" yaml:"skill,omitempty"`

	// Skills is an optional allowlist of skill IDs on the remote agent.
	Skills []string `json:"skills,omitempty" yaml:"skills,omitempty"`

	// Auth configures request authentication; nil means unauthenticated.
	Auth *SubagentRemoteAuthConfig `json:"auth,omitempty" yaml:"auth,omitempty"`

	// TimeoutSeconds bounds each remote invocation; 0 uses the client
	// default (120s).
	TimeoutSeconds int `json:"timeout_seconds,omitempty" yaml:"timeout_seconds,omitempty"`

	// AllowCardHostChange permits the JSON-RPC endpoint named by the
	// agent card to be on a different host than the card. Off by
	// default: the bearer token goes to whichever endpoint is chosen, so
	// a card pointing elsewhere is refused. An https→http downgrade is
	// refused regardless.
	AllowCardHostChange bool `json:"allow_card_host_change,omitempty" yaml:"allow_card_host_change,omitempty"`

	// PropagateMemoryScope attaches non-secret memory scope metadata
	// (namespace, user_id, and allowed shared pool names) in A2A
	// Message.Metadata["core_agent.memory_scope"] for first-party A2A
	// fleets sharing a Memory Bank under Workload Identity. Raw
	// MemoryRef URIs are never sent across A2A boundaries.
	PropagateMemoryScope bool `json:"propagate_memory_scope,omitempty" yaml:"propagate_memory_scope,omitempty"`
}

// SubagentRemoteAuthConfig configures authentication for a remote A2A
// subagent. The secret is referenced via TokenEnv, never stored in
// config.json.
type SubagentRemoteAuthConfig struct {
	Type     string `json:"type" yaml:"type"`
	TokenEnv string `json:"token_env,omitempty" yaml:"token_env,omitempty"`
}

// SubagentBudgets caps one delegation. Field names mirror spawn_agent's
// tool arguments (max_turns / max_cost_usd / max_wallclock_seconds) so an
// operator reading a recipe and a model reading the tool schema are
// looking at the same three dimensions under the same three names.
//
// Each dimension is independent and each zero value means unset. Turns
// are the subagent's own model turns, not the parent's; the dollar cap is
// evaluated against the same per-turn pricing the session ledger uses;
// wall-clock is measured from the start of the delegation.
//
// A cap that fires does not fail the delegation. Whatever the subagent
// produced up to that point is returned, labelled as a partial and naming
// the cap that stopped it — the parent holds the goal and can re-ask with
// specifics, where a discarded partial makes it pay twice for the same
// work (#691).
type SubagentBudgets struct {
	MaxTurns            int     `json:"max_turns,omitempty" yaml:"max_turns,omitempty"`
	MaxCostUSD          float64 `json:"max_cost_usd,omitempty" yaml:"max_cost_usd,omitempty"`
	MaxWallclockSeconds int     `json:"max_wallclock_seconds,omitempty" yaml:"max_wallclock_seconds,omitempty"`
	// FinalReport enables one tool-withdrawn final synthesis call when this
	// subagent hits its turn, cost, or wallclock budget (#1304). Inherits
	// agent.final_report when false.
	FinalReport bool `json:"final_report,omitempty" yaml:"final_report,omitempty"`
	// SoftBudgetThreshold optionally overrides agent.soft_budget_threshold
	// for this subagent: fraction in (0, 1) (e.g. 0.80) at which a single
	// soft wrap-up notice is injected (#1304). Zero inherits agent default.
	SoftBudgetThreshold float64 `json:"soft_budget_threshold,omitempty" yaml:"soft_budget_threshold,omitempty"`
}

// MockConfig configures the mock providers (echo, scripted) and the
// orthogonal recording wrapper.
//
// Script is the path to a JSONL transcript consumed by the scripted
// provider; it's required when model.provider is "scripted".
//
// Strict makes the scripted provider assert that each incoming
// request's Contents JSON-equal the recorded request. Off by default
// — the typical use is replaying without caring about prompt drift.
//
// Record is a path to write a JSONL recording of every LLM turn.
// Works with any provider, not just the mocks; lives in MockConfig
// because it shares the file format the scripted provider consumes.
type MockConfig struct {
	Script string `json:"script,omitempty"`
	Strict bool   `json:"strict,omitempty"`
	Record string `json:"record,omitempty"`
}

// OTELConfig configures the OpenTelemetry exporter.
//
// Exporter/Endpoint govern trace export. Metrics is an independent
// nested block for the metric pipeline — separate because the traces
// path delegates to ADK while metrics do not (see docs/archive/metrics-design.md).
type OTELConfig struct {
	Exporter string            `json:"exporter,omitempty"` // "none" | "console" | "otlp"
	Endpoint string            `json:"endpoint,omitempty"`
	Metrics  OTELMetricsConfig `json:"metrics,omitempty"`
}

// OTELMetricsConfig configures the OpenTelemetry metrics pipeline.
//
// Exporter values:
//   - "none"       — default; no MeterProvider is installed
//   - "otlp"       — OTLP metrics via HTTP; honors OTEL_EXPORTER_OTLP_METRICS_ENDPOINT
//   - "prometheus" — served at PrometheusAddr for scrape
//   - "both"       — OTLP push + Prometheus pull on the same MeterProvider
//
// The standard OTel env var OTEL_METRICS_EXPORTER overrides Exporter
// when set — matches the OTEL_TRACES_EXPORTER convention (#315) and
// lets K8s Deployments with shared ConfigMaps flip the metrics
// surface per-Pod without duplicating config.json.
//
// PrometheusAddr is the bind address for the /metrics scrape
// endpoint (e.g. ":9464"). Ignored unless Exporter is "prometheus"
// or "both". Empty + Prometheus mode selected implies ":9464"
// (the OTel-conventional Prometheus reader port).
type OTELMetricsConfig struct {
	Exporter       string `json:"exporter,omitempty"`
	PrometheusAddr string `json:"prometheus_addr,omitempty"`

	// SessionLabels controls whether per-session identity attributes
	// (session.id, app.name, user.id) are stamped on the usage
	// metrics. Absent/true — the default — preserves the per-session
	// series shape; false aggregates across sessions before export,
	// for fleet operators where per-session labels would blow up
	// series cardinality (many short-lived attach sessions × models).
	// Per-tool and per-turn histograms never carry session labels
	// regardless of this setting.
	SessionLabels *bool `json:"session_labels,omitempty"`
}

// SessionLabelsEnabled reports whether usage metrics carry per-session
// identity attributes. Nil field → true (default ON; same tri-state
// convention as ContextCacheConfig.IsEnabled).
func (c OTELMetricsConfig) SessionLabelsEnabled() bool {
	if c.SessionLabels == nil {
		return true
	}
	return *c.SessionLabels
}

// URLScopeConfig governs which URLs the fetch_url built-in is allowed
// to reach. Same Allow/Deny grammar + precedence as PathScopeConfig:
// Deny wins on overlap; an empty Allow list with the tool registered
// is treated as default-deny (the tool refuses every fetch and returns
// a clear error pointing at this config field).
//
// Patterns are host-only globs (e.g. "github.com", "*.example.com",
// "*.svc.cluster.local"). HTTPS is assumed unless the pattern is
// prefixed with "http://", in which case plain HTTP is allowed for
// that pattern only (intentionally awkward — operators have to type
// the prefix to opt out of TLS).
//
// MaxBodyBytes caps the response body the tool returns to the model;
// zero means use the built-in default (64 KiB).
// TimeoutSeconds caps the HTTP timeout; zero means 30s.
//
// Headers maps host patterns to header bundles. Header values pass
// through os.ExpandEnv at request time, so values like
// "Bearer ${GITHUB_TOKEN}" pick up rotated env vars without a
// restart. The model never sets headers directly — keeps credential
// exfiltration off the tool argument surface.
//
// AllowMetadataEndpoints opts back into fetching link-local and
// cloud-metadata addresses (169.254.0.0/16 — including the
// 169.254.169.254 metadata service — plus fe80::/10 and the AWS
// IMDS IPv6 address fd00:ec2::254). fetch_url hard-blocks those
// ranges in every permission mode regardless of the allowlist;
// this flag is the only way to reach them. Default false — leave
// it off unless you are deliberately building a metadata-service
// integration and understand the credential-theft blast radius.
type URLScopeConfig struct {
	Allow                  []string                     `json:"allow,omitempty"`
	Deny                   []string                     `json:"deny,omitempty"`
	MaxBodyBytes           int                          `json:"max_body_bytes,omitempty"`
	TimeoutSeconds         int                          `json:"timeout_seconds,omitempty"`
	Headers                map[string]map[string]string `json:"headers,omitempty"`
	AllowMetadataEndpoints bool                         `json:"allow_metadata_endpoints,omitempty"`

	// Proxy controls outbound proxying for fetch_url (#429):
	//
	//   ""       (default) — no proxy. HTTP_PROXY/HTTPS_PROXY env
	//            vars are deliberately IGNORED: with a proxy in the
	//            path, hostname targets are resolved AT the proxy,
	//            outside the SSRF guard's resolve-validate-pin dial,
	//            so proxying must be an explicit operator decision,
	//            not ambient environment.
	//   "env"    — honor the standard proxy environment variables
	//            (HTTP_PROXY / HTTPS_PROXY / NO_PROXY).
	//   <url>    — route through this fixed proxy URL
	//            (http://, https://, or socks5://).
	//
	// In either non-empty mode the operator delegates private/
	// metadata-range SSRF policy for hostname targets to the proxy;
	// literal-IP targets are still screened locally on the initial
	// URL and every redirect hop.
	Proxy string `json:"proxy,omitempty"`
}

// AttachConfig holds defaults for the attach-mode listener and the
// peer-registration client. Every field is also exposed as a CLI flag
// (--attach-*); the CLI flag wins when set, otherwise the config value
// supplies the default. Fields holding URLs / addresses pass through
// os.ExpandEnv so per-pod values like "https://${POD_IP}:7777" can live
// in a shared ConfigMap.
//
// BearerToken is intentionally NOT a field here. The CLI flag form is
// --attach-token=ENVVAR (the name of the env var holding the secret),
// not the secret itself, and that env-var indirection should not be
// duplicated in a config file. Configure the env var via your secret
// manager (K8s Secret, sealed-secret, etc.) and set TokenEnv if you
// want to nail the env-var name down per-deployment.
type AttachConfig struct {
	// Server-side: where the attach listener binds. Set at most one.
	// Non-loopback listen addresses (e.g. "0.0.0.0:7777") refuse to
	// start without authentication (TokenEnv bearer token, mTLS, or
	// enforced multi-session auth) — see pkg/attach.NewServer (#376).
	Listen     string `json:"listen,omitempty"`      // e.g. "127.0.0.1:7777"
	UnixSocket string `json:"unix_socket,omitempty"` // e.g. "/var/run/core-agent.sock"

	// AllowedHosts lists additional hostnames (without port) that a
	// loopback TCP listener accepts in the HTTP Host header (#1358).
	// Loopback addresses (127.0.0.0/8, ::1) and "localhost" are always
	// accepted; any other Host header on a loopback listener is
	// rejected with 421 Misdirected Request to block DNS-rebinding
	// attacks from a browser tab unless the hostname is listed here
	// (e.g. for a reverse proxy terminating on loopback).
	AllowedHosts []string `json:"allowed_hosts,omitempty"`

	// TLS material. TLSCert + TLSKey enable HTTPS; ClientCA additionally
	// enables mTLS (client cert required). Paths only — keys live on disk.
	TLSCert  string `json:"tls_cert,omitempty"`
	TLSKey   string `json:"tls_key,omitempty"`
	ClientCA string `json:"client_ca,omitempty"`

	// TokenEnv is the name of the env var that holds the bearer token
	// clients must present. The secret itself never lives in config.
	TokenEnv string `json:"token_env,omitempty"`

	// TokenFile is the path of a file holding the bearer token, read
	// once at startup (#1201). Unlike TokenEnv the token never sits in
	// any process environment — not the daemon's, and not the shell that
	// launched it. Mutually exclusive with TokenEnv. A regular file must
	// not be accessible to other users; the daemon never deletes it, so
	// it is out of the agent's reach only if the agent cannot read the
	// path (a FIFO or process substitution leaves nothing to read).
	TokenFile string `json:"token_file,omitempty"`

	// ReadOnly disables POST /inject and /wake; read endpoints stay open.
	ReadOnly bool `json:"readonly,omitempty"`

	// PeerHub turns on the peer-registration endpoints on this listener.
	PeerHub bool `json:"peer_hub,omitempty"`

	// PeerStateFile makes the hub's peer registry durable across
	// restarts (#595): registrations are snapshotted here on every
	// change and reloaded at startup, so a hub restart doesn't blank
	// the fleet until every peer's next heartbeat fails. Ignored
	// unless PeerHub is set. Put it on a volume that outlives the
	// pod; the file holds registration IDs, so it is written 0600 and
	// wants a directory to match. Empty keeps the registry in-memory.
	PeerStateFile string `json:"peer_state_file,omitempty"`

	// Peer-side: this agent registers with a remote hub.
	RegisterTo       string `json:"register_to,omitempty"`       // hub URL
	RegisterEndpoint string `json:"register_endpoint,omitempty"` // expanded via os.ExpandEnv
	RegisterName     string `json:"register_name,omitempty"`     // defaults to hostname when empty

	// MultiSession enables per-caller authentication + per-session
	// ACL on the attach listener. Zero value (disabled) keeps the
	// daemon in single-user mode — the listener treats every request
	// as the same anonymous Caller and TokenEnv / BearerToken still
	// gate at the transport layer as today. See
	// docs/archive/multi-session-design.md.
	MultiSession MultiSessionConfig `json:"multi_session,omitempty"`

	// CostRateLimit tunes the per-caller token bucket that bounds the
	// COST-BEARING attach endpoints (the five slash ops, POST
	// /sessions, pricing/refresh) — see #463. Omitted (nil) keeps the
	// library defaults: burst 5, 10/minute per caller. Reads, /events
	// streams, /inject, and /wake are never limited.
	CostRateLimit *CostRateLimitConfig `json:"cost_rate_limit,omitempty"`

	// ShutdownTimeout caps how long the attach listener's graceful
	// HTTP shutdown waits for in-flight requests once SSE streams are
	// hung up, as a time.Duration string (e.g. "5s"). Omitted/empty
	// keeps the library default (5s). Counts toward the daemon's
	// total teardown budget — keep it comfortably under the
	// supervisor's kill timeout (K8s terminationGracePeriodSeconds,
	// default 30s). See #538.
	ShutdownTimeout string `json:"shutdown_timeout,omitempty"`

	// MaxInjectBytes caps the request body of POST /inject and POST
	// /resume, in bytes (#1676). Omitted/0 keeps the library default
	// (attach.DefaultMaxInjectBytes, 64 KiB); negative or above
	// AttachMaxInjectBytesCeiling (128 KiB) fails validation. POST
	// /wake keeps its fixed 8 KiB cap.
	MaxInjectBytes int64 `json:"max_inject_bytes,omitempty"`
}

// AttachMaxInjectBytesCeiling is the largest attach.max_inject_bytes
// accepted. An accepted inject comes back out of GET /events as one
// SSE data line, grown up to six-fold by JSON escaping (`&`, `<`, `>`
// and control bytes become \u00XX), and the agent's inbox can coalesce
// several queued injects into one turn's event. 128 KiB bounds one
// request's share; the attach client's SSE line limit (16 MiB,
// internal/attachclient) leaves room for a turn that carries many.
const AttachMaxInjectBytesCeiling int64 = 128 * 1024

// validateTuning checks the attach listener's numeric tuning fields.
// Zero always means "library default", so only negatives (and an
// inject cap above AttachMaxInjectBytesCeiling) are refused.
func (a *AttachConfig) validateTuning() error {
	if rl := a.CostRateLimit; rl != nil {
		if rl.PerMinute < 0 || rl.Burst < 0 {
			return fmt.Errorf("config: attach.cost_rate_limit: per_minute (%d) and burst (%d) must be >= 0 (0 = library default; use disabled: true to turn enforcement off)", rl.PerMinute, rl.Burst)
		}
	}
	if a.MaxInjectBytes < 0 || a.MaxInjectBytes > AttachMaxInjectBytesCeiling {
		return fmt.Errorf("config: attach.max_inject_bytes (%d) must be between 0 and %d (0 = library default, 64 KiB)", a.MaxInjectBytes, AttachMaxInjectBytesCeiling)
	}
	return nil
}

// MultiSessionConfig configures the per-caller authentication +
// per-session ACL surface introduced in v2.4. Disabled (zero value)
// preserves single-user behavior. When enabled, the attach server
// authenticates every request against the configured Authenticator
// (typically a bearer table loaded from users.json) and threads the
// resolved Caller through audit logs, per-session permission grants,
// and outbound MCP context.
//
// Field-by-field detail in docs/archive/multi-session-design.md §"Config
// surface".
// CostRateLimitConfig is the config-file form of the attach
// listener's per-caller cost rate limit (attach.CostRateLimit).
// PerMinute/Burst <= 0 fall back to the library defaults (10/min,
// burst 5); Disabled switches enforcement off entirely.
type CostRateLimitConfig struct {
	PerMinute int  `json:"per_minute,omitempty"`
	Burst     int  `json:"burst,omitempty"`
	Disabled  bool `json:"disabled,omitempty"`
}

type MultiSessionConfig struct {
	// Enabled switches the attach listener from single-user mode
	// (daemon-level bearer token, no per-caller threading) to
	// multi-session mode (per-caller authentication, ACL enforcement,
	// audit log identity threading). Default false.
	Enabled bool `json:"enabled,omitempty"`

	// UsersDir is the directory holding per-caller instruction
	// overlays (Phase 3 / PR γ). Each subdirectory named after a
	// Caller's Identity may contain an .agents/ tree merged on top of
	// the daemon-wide instruction stack for sessions belonging to
	// that Caller. Empty disables the overlay path.
	UsersDir string `json:"users_dir,omitempty"`

	// Auth selects the Authenticator implementation and its
	// configuration. Only "bearer_table" is shipped in v2.4; OIDC /
	// JWT / mTLS / K8s ServiceAccount kinds are designed but
	// deferred.
	Auth MultiSessionAuthConfig `json:"auth,omitempty"`

	// AdminIdentities lists the Caller identities that bypass every
	// per-session authorization check (Admin role). Use sparingly —
	// these identities can read every session in the daemon.
	AdminIdentities []string `json:"admin_identities,omitempty"`

	// AllowAnonymous, when true, lets requests without a valid
	// credential resolve to the DefaultIdentity Caller instead of
	// returning 401. Dangerous in shared environments where every
	// unauthenticated request becomes the same Caller. Default false.
	AllowAnonymous bool `json:"allow_anonymous,omitempty"`

	// DefaultIdentity is the Caller.Identity stamped onto the
	// implicit anonymous Caller (when multi-session is disabled or
	// AllowAnonymous=true). Default "anon".
	DefaultIdentity string `json:"default_identity,omitempty"`

	// ProxyIdentities lists Caller identities permitted to assert
	// other Callers via the AssertedCallerHeader. Typical use:
	// chat-bot service-account identities ("sa:slack-bot") that
	// authenticate as themselves but speak on behalf of human users.
	// Empty disables the proxy path.
	ProxyIdentities []string `json:"proxy_identities,omitempty"`

	// ProxyUnprovisioned, when true, lets a Caller in ProxyIdentities
	// assert identities that are not pre-provisioned in the bearer
	// table (receiving no Labels and Admin: false). Requires
	// ProxyIdentities to be non-empty (#1485).
	ProxyUnprovisioned bool `json:"proxy_unprovisioned,omitempty"`

	// AssertedCallerHeader is the header name a proxy Caller uses to
	// assert the effective identity. Default "X-Asserted-Caller".
	AssertedCallerHeader string `json:"asserted_caller_header,omitempty"`

	// SessionIdleTimeout bounds how long an in-memory session may
	// sit untouched before the eviction sweep removes it. Evicted
	// sessions remain resumable from disk (the ACL row stays);
	// the next Lookup re-resumes them lazily via the SessionResumer.
	//
	// Parsed via time.ParseDuration ("24h", "30m", "7d" all work).
	// Omitted or empty → default 24h. Explicit "0s" DISABLES the
	// sweep entirely — sessions stay in memory until the daemon
	// stops. Use "0s" for tiny local-dev daemons where memory
	// isn't a concern; use a shorter value for tight-budget pods.
	//
	// Only meaningful when Enabled=true and the daemon has an
	// aclStore wired (i.e., --session-db is set). See
	// docs/archive/session-resume-design.md §"Lifecycle primitive".
	SessionIdleTimeout string `json:"session_idle_timeout,omitempty"`

	// AllowNonAdminYolo, when true, lets a non-admin session Owner or
	// Writer switch the session's permission mode to "yolo" via
	// POST /sessions/{id}/perms/mode (#1355). Default false: because all
	// sessions share the daemon's OS user and working directory until
	// per-session sandboxing (#651) lands, "yolo" is a host-level
	// capability that requires an admin identity by default.
	AllowNonAdminYolo bool `json:"allow_non_admin_yolo,omitempty"`

	// AllowNonAdminBash, when true, lets a non-admin session Owner or
	// Writer approve a "bash" permission prompt via
	// POST /sessions/{id}/perms/respond or grant a "bash" allow pattern
	// via POST /sessions/{id}/perms/allow (#1355). Default false: raw
	// shell execution runs as the daemon's OS user across all tenant
	// sessions and requires an admin identity by default.
	AllowNonAdminBash bool `json:"allow_non_admin_bash,omitempty"`

	// MaxMode caps the highest permission mode a non-admin caller may
	// switch a session into via POST /sessions/{id}/perms/mode on a
	// multi-session daemon (#1749). Recognized values from most
	// restrictive to most permissive: "plan", "ask", "auto",
	// "acceptEdits", "yolo". Empty keeps the default ceiling
	// ("acceptEdits" unless allow_non_admin_yolo is true). Setting
	// max_mode to "ask" or "plan" prevents non-admin callers from
	// switching to "acceptEdits" as well as "yolo".
	MaxMode string `json:"max_mode,omitempty"`
}

// MultiSessionAuthConfig selects which Authenticator implementation
// the multi-session attach listener uses. Only "bearer_table" is
// shipped in v2.4; the other kinds are designed but deferred (see
// docs/archive/multi-session-design.md §"Non-goals").
type MultiSessionAuthConfig struct {
	// Kind selects the Authenticator implementation.
	// Recognized values:
	//   - "" or "bearer_table" — static token → identity table loaded
	//     from TableFile (default; v2.4)
	// Future: "oidc" / "mtls" / "k8s_sa" (interfaces designed; not
	// shipped in v2.4).
	Kind string `json:"kind,omitempty"`

	// TableFile is the path to users.json when Kind="bearer_table".
	// File must be mode 0600 or stricter (the loader rejects anything
	// laxer). Required when Kind="bearer_table" and Enabled=true,
	// unless TokenIdentity is set instead.
	TableFile string `json:"table_file,omitempty"`

	// TokenIdentity serves the daemon's attach token (--attach-token or
	// --attach-token-file) as a one-row bearer table: a request
	// presenting it authenticates as this identity. It is for a daemon
	// with one client credential and nowhere to keep a 0600 table file,
	// such as an AX task, which still needs POST /sessions and session
	// ACLs (#1483). Every turn is attributed to this one identity. The row holds the token's SHA-256,
	// as token_sha256 rows do (#1213). Mutually exclusive with TableFile.
	TokenIdentity string `json:"token_identity,omitempty"`
}

// Recognized values for MultiSessionAuthConfig.Kind. Only the bearer
// table is implemented in v2.4; other kinds are reserved and return
// a validation error.
const (
	MultiSessionAuthKindBearerTable = "bearer_table"
)

// Permission modes.
const (
	PermissionModeAsk         = "ask"
	PermissionModeAllow       = "allow"
	PermissionModeYolo        = "yolo"
	PermissionModePlan        = "plan"
	PermissionModeAcceptEdits = "acceptEdits"
	// PermissionModeAuto is ask with an approver model in front of the
	// person (#1175, docs/archive/auto-mode-design.md). It needs
	// permissions.auto and permissions.approval_timeout.
	PermissionModeAuto = "auto"
)

// Provider names recognized by the resolver.
const (
	ProviderGemini          = "gemini"
	ProviderVertex          = "vertex"
	ProviderAnthropic       = "anthropic"
	ProviderAnthropicVertex = "anthropic-vertex"
	ProviderEcho            = "echo"
	ProviderScripted        = "scripted"
)

// DefaultConfig returns a Config with all fields populated by sensible
// defaults. Override-then-merge happens at Load time.
func DefaultConfig() *Config {
	return &Config{
		Version: SchemaVersion,
		Model: ModelConfig{
			// Provider intentionally empty — resolver auto-detects from env.
			// gemini-3.7-flash is the zero-config default (#571): a
			// current-generation, generally-available flash model (the
			// taskclass `frontier` tier) that combines server-side search
			// built-ins with function tools out of the box — a better
			// first impression than the prior 3.1-pro *preview* /
			// `-customtools` build. It satisfies Gemini's "3.0+ required
			// when combining built-ins with function tools" constraint, so
			// zero-config users need not think about it. Override via
			// Model.Name for a pro-class model or the `-customtools`
			// variant (which prefers registered tools over raw bash) when a
			// consumer wants that behavior; revisit the default toward
			// gemini-3.6-pro when it ships.
			//
			// Tracks the frontier tier deliberately — this and
			// ModelForTier("gemini", frontier) answer the same question
			// ("what do we pick when nobody said") and were bumped
			// together off 3.6-flash. Not pinned by a test: the comment
			// above contemplates moving this one to a pro-class model
			// while the tier stays flash-first, and a hard coupling
			// would block that.
			Name: "gemini-3.7-flash",
		},
		Permissions: PermissionsConfig{
			Mode: PermissionModeAsk,
		},
		Agent: AgentConfig{
			MaxSteps: 50,
		},
		ToolOutput: ToolOutputConfig{
			MaxBytes: 32 * 1024,
			MaxLines: 500,
			PerTool: map[string]ToolOutputPerToolCaps{
				"bash":              {MaxBytes: 64 * 1024, MaxLines: 2000},
				"read_file":         {MaxBytes: 256 * 1024, MaxLines: 5000},
				"read_many_files":   {MaxBytes: 256 * 1024, MaxLines: 5000},
				"view_file_outline": {MaxBytes: 64 * 1024, MaxLines: 2000},
				"glob":              {MaxBytes: 32 * 1024, MaxLines: 500},
				"grep":              {MaxBytes: 256 * 1024, MaxLines: 5000},
			},
		},
		OTEL: OTELConfig{
			Exporter: "none",
			Metrics: OTELMetricsConfig{
				Exporter: "none",
			},
		},
		UI: UIConfig{
			Theme: ThemeAuto,
			// Mouse left nil so MouseEnabled() returns the default
			// (true). Explicit override via config or /mouse.
		},
	}
}

// Validate returns an error if the config is internally inconsistent.
// Validation here is structural; environmental concerns (is GOOGLE_API_KEY
// set? does the GCP project exist?) are checked at provider-construction
// time so test fixtures don't need real creds.
func (c *Config) Validate() error {
	if c.Version != 0 && c.Version != SchemaVersion {
		return fmt.Errorf("config: unsupported schema version %d (expected %d); upgrade your .agents/config.json", c.Version, SchemaVersion)
	}
	if c.Model.Name == "" {
		return fmt.Errorf("config: model.name is required")
	}
	if err := c.validateBackends(); err != nil {
		return err
	}
	if !c.KnownProvider(c.Model.Provider) {
		return fmt.Errorf("config: unknown model.provider %q (want one of %s)", c.Model.Provider, c.providerChoices())
	}
	if c.Model.Provider == ProviderScripted && c.Mock.Script == "" {
		return fmt.Errorf("config: mock.script is required when provider is %q (or pass --script PATH)", ProviderScripted)
	}
	if c.Model.Provider == ProviderVertex && c.Model.Vertex != nil {
		if c.Model.Vertex.Project == "" || c.Model.Vertex.Location == "" {
			return fmt.Errorf("config: model.vertex.project and model.vertex.location are required when provider is %q (or set GOOGLE_CLOUD_PROJECT / GOOGLE_CLOUD_LOCATION)", ProviderVertex)
		}
	}
	if c.Model.Provider == ProviderAnthropicVertex && c.Model.Anthropic != nil && c.Model.Anthropic.Vertex != nil {
		if c.Model.Anthropic.Vertex.Project == "" || c.Model.Anthropic.Vertex.Location == "" {
			return fmt.Errorf("config: model.anthropic.vertex.project and model.anthropic.vertex.location are required when provider is %q (or set ANTHROPIC_VERTEX_PROJECT_ID / CLOUD_ML_REGION)", ProviderAnthropicVertex)
		}
	}
	if err := validateModelBlock(c.Model, "model"); err != nil {
		return err
	}
	switch c.Permissions.Mode {
	case "", PermissionModeAsk, PermissionModeAllow, PermissionModeYolo, PermissionModePlan, PermissionModeAcceptEdits:
		// ok
	case PermissionModeAuto:
		if err := c.Permissions.validateAutoMode(); err != nil {
			return err
		}
	default:
		return fmt.Errorf("config: unknown permissions.mode %q", c.Permissions.Mode)
	}
	// Validated at load rather than at first prompt. A duration typo
	// that surfaced lazily would surface on the first gated write of an
	// unattended run — hours in, with nobody reading the log.
	if _, err := c.Permissions.ResolvedApprovalTimeout(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	// Same reasoning, one field over: a misspelled target name would
	// otherwise be discovered by the first prompt nobody answers, which
	// is precisely the event it was supposed to report.
	if n := c.Permissions.ApprovalNotify; n != "" {
		known := make([]string, 0, len(c.Alerts.Targets))
		found := false
		for _, t := range c.Alerts.Targets {
			known = append(known, t.Name)
			if t.Name == n {
				found = true
			}
		}
		if !found {
			if len(known) == 0 {
				return fmt.Errorf("config: permissions.approval_notify=%q names an alert target but alerts.targets is empty; register the target before pointing the approval channel at it", n)
			}
			return fmt.Errorf("config: permissions.approval_notify=%q is not a configured alert target (have: %s)", n, strings.Join(known, ", "))
		}
	}
	if err := c.Permissions.validateApprovalNotifyAfter(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if err := c.Permissions.Auto.validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	for i, e := range c.PathScope.AllowPaths {
		if e.Path == "" {
			return fmt.Errorf("config: path_scope.allow_paths[%d].path is required", i)
		}
		if !validAccessSpec(e.Access) {
			return fmt.Errorf("config: path_scope.allow_paths[%d].access=%q must be r, w, or rw (read / write / readwrite accepted)", i, e.Access)
		}
	}
	if err := c.Attach.validateTuning(); err != nil {
		return err
	}
	switch c.URLScope.Proxy {
	case "", "env":
		// ok — no proxy / delegate to the standard env vars.
	default:
		u, err := url.Parse(c.URLScope.Proxy)
		if err != nil {
			return fmt.Errorf("config: url_scope.proxy %q: %v", c.URLScope.Proxy, err)
		}
		switch u.Scheme {
		case "http", "https", "socks5":
			if u.Host == "" {
				return fmt.Errorf("config: url_scope.proxy %q has no host", c.URLScope.Proxy)
			}
		default:
			return fmt.Errorf("config: url_scope.proxy %q must be \"env\" or an http(s)/socks5 URL", c.URLScope.Proxy)
		}
	}
	if c.Compaction.Threshold != nil {
		v := *c.Compaction.Threshold
		if v <= 0 || v >= 1 {
			return fmt.Errorf("config: compaction.threshold=%v must be in (0, 1) exclusive", v)
		}
	}
	for tier, v := range c.Compaction.ThresholdByTier {
		if v <= 0 || v >= 1 {
			return fmt.Errorf("config: compaction.threshold_by_tier[%q]=%v must be in (0, 1) exclusive", tier, v)
		}
	}
	switch c.Checkpoint.Mode {
	case "", CheckpointModeModel, CheckpointModeOperator, CheckpointModeOff:
		// ok; "" defaults to model (see CheckpointConfig.Mode).
	default:
		return fmt.Errorf("config: unknown checkpoint.mode %q (want one of %q, %q, %q)",
			c.Checkpoint.Mode, CheckpointModeModel, CheckpointModeOperator, CheckpointModeOff)
	}
	if wv := c.Tools.WaitAndVerify; wv.MaxTimeoutSeconds < 0 || wv.MaxAttempts < 0 {
		return fmt.Errorf("config: tools.wait_and_verify: max_timeout_seconds (%d) and max_attempts (%d) must be >= 0 (0 = built-in default)", wv.MaxTimeoutSeconds, wv.MaxAttempts)
	}
	for i, n := range c.Tools.WaitAndVerify.PollAllow {
		if strings.TrimSpace(n) == "" {
			return fmt.Errorf("config: tools.wait_and_verify.poll_allow[%d] is empty", i)
		}
	}
	if err := validateAgentBudgets(&c.Agent); err != nil {
		return err
	}
	if c.Session.TaskClass != "" {
		// Validation matches pkg/taskclass.Classes() but we don't
		// import taskclass here (would pull a new dep into a
		// foundational config package). Keep the list in sync;
		// pkg/taskclass has tests pinning the canonical names so
		// a drift here would be obvious at build time.
		switch c.Session.TaskClass {
		case "debug", "implement", "chat", "research", "review":
			// ok
		default:
			return fmt.Errorf("config: session.task_class=%q is not a known class (want one of debug, implement, chat, research, review)", c.Session.TaskClass)
		}
	}
	switch c.UI.Theme {
	case "", ThemeAuto, ThemeDark, ThemeLight:
		// ok; "" is equivalent to "auto".
	default:
		if !validNamedTheme(c.UI.Theme) {
			return fmt.Errorf("config: invalid ui.theme %q (want %q/%q/%q or a lowercase named theme [a-z0-9_-]{1,64})", c.UI.Theme, ThemeAuto, ThemeDark, ThemeLight)
		}
	}
	if err := validatePermissionLayout(c.UI.PermissionLayout); err != nil {
		return err
	}
	if err := validateSafetyConfig(c.Safety); err != nil {
		return err
	}
	switch c.Permissions.PlanMode {
	case "", PlanModeOff, PlanModeAdvisory, PlanModeRequired:
		// ok; "" falls back to require_plan_artifact then off
		// (see PermissionsConfig.ResolvedPlanMode).
	default:
		return fmt.Errorf("config: unknown permissions.plan_mode %q (want one of %q, %q, %q)",
			c.Permissions.PlanMode, PlanModeOff, PlanModeAdvisory, PlanModeRequired)
	}
	// A config that says both "off" and "true" is a migration left
	// half-done; guessing which one the operator meant is how a gate
	// silently disarms. Make them say it once.
	if c.Permissions.PlanMode == PlanModeOff && c.Permissions.RequirePlanArtifact {
		return fmt.Errorf("config: permissions.plan_mode=%q contradicts the deprecated permissions.require_plan_artifact=true (drop require_plan_artifact, or set plan_mode=%q)",
			PlanModeOff, PlanModeRequired)
	}
	for i, root := range c.ContentRoots {
		// Environment-free per the Validate contract: no existence/stat
		// check here (the instruction loader errors loudly on a missing
		// root at load time). We only reject entries that could never be
		// a usable path — empty or whitespace-only.
		if strings.TrimSpace(root) == "" {
			return fmt.Errorf("config: content_roots[%d] is empty (each content root must be a non-empty path)", i)
		}
	}
	if err := c.validateSubagents(); err != nil {
		return err
	}
	if err := c.validateToolPolicies(); err != nil {
		return err
	}
	if err := c.validateAlerts(); err != nil {
		return err
	}
	if err := c.validateCallPeer(); err != nil {
		return err
	}
	if err := c.validateA2A(); err != nil {
		return err
	}
	if err := c.Hooks.Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if err := c.Schedule.Validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if err := c.validateMonitor(); err != nil {
		return err
	}
	if err := c.validateVCS(); err != nil {
		return err
	}
	return c.validateMemoryAndMultiSession()
}

// validateMemoryAndMultiSession runs the agent_engine / memory checks
// (#948), sandbox checks (#651), and then the multi-session checks. Split out
// of Validate to keep it under the funlen statement ratchet.
func (c *Config) validateMemoryAndMultiSession() error {
	if err := c.validateSandbox(); err != nil {
		return err
	}
	if err := c.validateAgentEngine(); err != nil {
		return err
	}
	if err := c.validateMemory(); err != nil {
		return err
	}
	return c.validateMultiSession()
}

// landlockABIFunc queries the host Landlock ABI version; overridden in tests.
var landlockABIFunc = hostLandlockABI

func (c *Config) validateSandbox() error {
	sb := c.Safety.SandboxConfig()
	switch sb.Mode {
	case "", SandboxModeAuto, SandboxModeEnforce, SandboxModeOff:
	default:
		return fmt.Errorf("config: unknown safety.sandbox.mode %q (want one of %q, %q, %q)",
			sb.Mode, SandboxModeAuto, SandboxModeEnforce, SandboxModeOff)
	}
	switch sb.Driver {
	case "", SandboxDriverAuto, SandboxDriverPolicy, SandboxDriverBwrap, SandboxDriverSeatbelt, SandboxDriverContainer:
	default:
		return fmt.Errorf("config: unknown safety.sandbox.driver %q (want one of %q, %q, %q, %q, %q)",
			sb.Driver, SandboxDriverAuto, SandboxDriverPolicy, SandboxDriverBwrap, SandboxDriverSeatbelt, SandboxDriverContainer)
	}
	if sb.Driver == SandboxDriverContainer && strings.TrimSpace(sb.ContainerImage) == "" {
		return fmt.Errorf("config: safety.sandbox.driver=%q requires a non-empty safety.sandbox.container_image", SandboxDriverContainer)
	}
	switch sb.Network {
	case "", SandboxNetworkAllow, SandboxNetworkNone:
	default:
		return fmt.Errorf("config: unknown safety.sandbox.network %q (want one of %q, %q)",
			sb.Network, SandboxNetworkAllow, SandboxNetworkNone)
	}
	for i, wp := range sb.WritablePaths {
		if strings.TrimSpace(wp) == "" {
			return fmt.Errorf("config: safety.sandbox.writable_paths[%d] must not be empty", i)
		}
	}
	return validateSandboxScopeCompat(sb)
}

// validateSandboxScopeCompat rejects combinations of safety.sandbox.scope_children
// with mount-based sandbox drivers (bwrap/container) on Linux Landlock ABI 2–5,
// where Landlock handles LANDLOCK_ACCESS_FS_REFER and therefore denies mount.
func validateSandboxScopeCompat(sb SandboxConfig) error {
	if !sb.ScopeChildren || sb.Mode == SandboxModeOff {
		return nil
	}
	abi, err := landlockABIFunc()
	if err != nil || abi < 2 || abi >= 6 {
		return nil
	}
	switch sb.Driver {
	case SandboxDriverBwrap, SandboxDriverContainer:
		return fmt.Errorf("config: safety.sandbox.scope_children is incompatible with driver=%q on Landlock ABI %d (ABI 2–5 denies mount; upgrade to Linux 6.12+/ABI 6+ or set driver=%q)",
			sb.Driver, abi, SandboxDriverPolicy)
	case "", SandboxDriverAuto:
		if strings.TrimSpace(sb.ContainerImage) != "" || sb.Mode == SandboxModeEnforce {
			return fmt.Errorf("config: safety.sandbox.scope_children is incompatible with mount-based sandbox drivers on Landlock ABI %d (ABI 2–5 denies mount; upgrade to Linux 6.12+/ABI 6+, disable scope_children, or set driver=%q)",
				abi, SandboxDriverPolicy)
		}
	}
	return nil
}

func (c *Config) validateMultiSession() error {
	if c.Attach.MultiSession.Enabled {
		// Only "bearer_table" (or empty → bearer_table default) is
		// shipped in v2.4. Future kinds (oidc / mtls / k8s_sa) are
		// designed in docs/archive/multi-session-design.md but the
		// implementations are explicitly deferred.
		switch c.Attach.MultiSession.Auth.Kind {
		case "", MultiSessionAuthKindBearerTable:
			a := c.Attach.MultiSession.Auth
			switch {
			case a.TableFile != "" && a.TokenIdentity != "":
				return errors.New("config: attach.multi_session.auth.table_file and token_identity are mutually exclusive: one names a table file, the other serves the attach token as a one-row table")
			case a.TableFile == "" && a.TokenIdentity == "":
				return fmt.Errorf("config: attach.multi_session.auth.table_file is required when multi_session is enabled with kind=%q (or set token_identity to serve the attach token as a one-row table)", MultiSessionAuthKindBearerTable)
			case a.TokenIdentity != "" && strings.TrimSpace(a.TokenIdentity) != a.TokenIdentity:
				return fmt.Errorf("config: attach.multi_session.auth.token_identity %q has surrounding whitespace", a.TokenIdentity)
			case a.TokenIdentity != "" && (len(a.TokenIdentity) > 256 || !utf8.ValidString(a.TokenIdentity) || strings.IndexFunc(a.TokenIdentity, func(r rune) bool {
				return unicode.IsSpace(r) || unicode.IsControl(r)
			}) >= 0):
				return fmt.Errorf("config: attach.multi_session.auth.token_identity %q must not contain whitespace or control characters", a.TokenIdentity)
			}
		default:
			return fmt.Errorf("config: attach.multi_session.auth.kind=%q is not shipped in this version (only %q is supported; oidc/mtls/k8s_sa are designed but deferred)", c.Attach.MultiSession.Auth.Kind, MultiSessionAuthKindBearerTable)
		}
		if c.Attach.MultiSession.ProxyUnprovisioned && len(c.Attach.MultiSession.ProxyIdentities) == 0 {
			return errors.New("config: attach.multi_session.proxy_unprovisioned requires proxy_identities")
		}
	}
	if m := c.Attach.MultiSession.MaxMode; m != "" {
		switch m {
		case PermissionModePlan, PermissionModeAsk, PermissionModeAuto, PermissionModeAcceptEdits, PermissionModeYolo:
			// valid ceiling
		default:
			return fmt.Errorf("config: unknown attach.multi_session.max_mode %q (want one of %q, %q, %q, %q, %q)",
				m, PermissionModePlan, PermissionModeAsk, PermissionModeAuto, PermissionModeAcceptEdits, PermissionModeYolo)
		}
	}
	return nil
}

// Small-tier-parent mode constants. See SafetyConfig.SmallTierParent
// for behavior. Exported so consumers (CLI, library) can reference
// the canonical strings.
const (
	SmallTierParentWarn   = "warn"
	SmallTierParentRefuse = "refuse"
	SmallTierParentAllow  = "allow"
)

// Watchdog mode constants. See SafetyConfig.Watchdog for behavior.
// Exported so consumers (CLI, library, recipes) can reference the
// canonical strings rather than re-spelling them. Listed weakest to
// strongest; each mode includes the behavior of the one before it.
const (
	WatchdogOff      = "off"
	WatchdogWarn     = "warn"
	WatchdogFeedback = "feedback"
	WatchdogEnforce  = "enforce"
)

func validateSafetyConfig(s SafetyConfig) error {
	switch s.SmallTierParent {
	case "", SmallTierParentWarn, SmallTierParentRefuse, SmallTierParentAllow:
		// ok; "" defaults to warn.
	default:
		return fmt.Errorf("config: unknown safety.small_tier_parent %q (want one of %q, %q, %q)", s.SmallTierParent, SmallTierParentWarn, SmallTierParentRefuse, SmallTierParentAllow)
	}
	switch s.Watchdog {
	case "", WatchdogOff, WatchdogWarn, WatchdogFeedback, WatchdogEnforce:
		// ok; "" resolves to the mode-dependent default (see SafetyConfig.Watchdog).
	default:
		return fmt.Errorf("config: unknown safety.watchdog %q (want one of %q, %q, %q, %q)", s.Watchdog, WatchdogOff, WatchdogWarn, WatchdogFeedback, WatchdogEnforce)
	}
	switch s.BashSearchGate {
	case "", BashSearchGateEnforce, BashSearchGateWarn, BashSearchGateAllow:
		// ok; "" defaults to enforce (see SafetyConfig.BashSearchGate).
	default:
		return fmt.Errorf("config: unknown safety.bash_search_gate %q (want one of %q, %q, %q)",
			s.BashSearchGate, BashSearchGateEnforce, BashSearchGateWarn, BashSearchGateAllow)
	}
	switch s.ParallelSubagentWrites {
	case "", ParallelSubagentWritesRefuse, ParallelSubagentWritesWarn, ParallelSubagentWritesAllow, ParallelSubagentWritesWorktree:
		// ok; "" defaults to refuse (see SafetyConfig.ParallelSubagentWrites).
	default:
		return fmt.Errorf("config: unknown safety.parallel_subagent_writes %q (want one of %q, %q, %q, %q)",
			s.ParallelSubagentWrites, ParallelSubagentWritesRefuse, ParallelSubagentWritesWarn, ParallelSubagentWritesAllow, ParallelSubagentWritesWorktree)
	}
	return validateProgressGuardConfig(s.ProgressGuard)
}

func validateProgressGuardConfig(pg *ProgressGuardConfig) error {
	if pg == nil {
		return nil
	}
	if pg.WarnCostUSD != nil {
		v := *pg.WarnCostUSD
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return fmt.Errorf("config: safety.progress_guard.warn_cost_usd=%v must be a finite number >= 0 (0 disables)", v)
		}
	}
	if pg.MaxCostUSD != nil {
		v := *pg.MaxCostUSD
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return fmt.Errorf("config: safety.progress_guard.max_cost_usd=%v must be a finite number >= 0 (0 disables)", v)
		}
	}
	if pg.MinTurns != nil && *pg.MinTurns < 0 {
		return fmt.Errorf("config: safety.progress_guard.min_turns=%d must be >= 0 (0 disables turn floor)", *pg.MinTurns)
	}
	if pg.WarnCostUSD != nil && *pg.WarnCostUSD > 0 && pg.MaxCostUSD != nil && *pg.MaxCostUSD > 0 && *pg.WarnCostUSD >= *pg.MaxCostUSD {
		return fmt.Errorf("config: safety.progress_guard.warn_cost_usd ($%.4f) must be less than max_cost_usd ($%.4f)", *pg.WarnCostUSD, *pg.MaxCostUSD)
	}
	return nil
}

// Checkpoint mode constants. See CheckpointConfig.Mode for behavior.
// Listed strongest to weakest; each mode is a subset of the one
// before it.
const (
	CheckpointModeModel    = "model"
	CheckpointModeOperator = "operator"
	CheckpointModeOff      = "off"
)

// Bash search-gate mode constants. See SafetyConfig.BashSearchGate.
const (
	BashSearchGateEnforce = "enforce"
	BashSearchGateWarn    = "warn"
	BashSearchGateAllow   = "allow"
)

// Parallel-subagent-write policy constants. See
// SafetyConfig.ParallelSubagentWrites. Listed strongest to weakest.
const (
	ParallelSubagentWritesRefuse   = "refuse"
	ParallelSubagentWritesWarn     = "warn"
	ParallelSubagentWritesAllow    = "allow"
	ParallelSubagentWritesWorktree = "worktree"
)

// Sandbox configuration constants (#651). See SafetyConfig.Sandbox.
const (
	SandboxModeAuto    = "auto"
	SandboxModeEnforce = "enforce"
	SandboxModeOff     = "off"

	SandboxDriverAuto      = "auto"
	SandboxDriverPolicy    = "policy"
	SandboxDriverBwrap     = "bwrap"
	SandboxDriverSeatbelt  = "seatbelt"
	SandboxDriverContainer = "container"

	SandboxNetworkAllow = "allow"
	SandboxNetworkNone  = "none"
)

// Plan-mode constants. See PermissionsConfig.PlanMode for behavior.
// Listed weakest to strongest; each includes the one before it.
const (
	PlanModeOff      = "off"
	PlanModeAdvisory = "advisory"
	PlanModeRequired = "required"
)

// validNamedTheme accepts the shape core-tui's BuiltinThemes
// registry uses: lowercase letters, digits, dash, underscore;
// 1-64 chars. Permissive on the set (core-tui owns the registry)
// but strict on the shape so a typo like "DARK" still fails.
func validNamedTheme(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_':
		default:
			return false
		}
	}
	return true
}

// validAccessSpec mirrors permissions.ParseAccess's accept set
// without importing permissions (which would create a config →
// permissions dependency cycle: permissions already imports
// config). Keep this in sync with ParseAccess.
func validAccessSpec(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "r", "w", "rw", "wr", "read", "write", "readwrite", "read+write":
		return true
	default:
		return false
	}
}

// validateSubagents checks the declarative subagents[] block. Structural
// only (per Validate's contract): names must be unique and tool-name-safe,
// max_depth non-negative, an inline model (if set) must name a known
// provider, and inline tool/mcp/skills refs must be non-empty strings.
// Whether a referenced MCP server or skill actually exists is resolved at
// wiring time in cmd/core-agent (it depends on the loaded mcp.json /
// skills dir), not here. Likewise whether a `root` directory exists is a
// wiring-time check (it depends on the resolution base, which Validate has
// no access to) — here we only reject a whitespace-only path, which would
// otherwise silently resolve to the base itself.
func (c *Config) validateSubagents() error {
	seen := make(map[string]struct{}, len(c.Subagents))
	for i, sa := range c.Subagents {
		if sa.Name == "" {
			return fmt.Errorf("config: subagents[%d].name is required", i)
		}
		if !validSubagentName(sa.Name) {
			return fmt.Errorf("config: subagents[%d].name=%q must be [A-Za-z0-9_-]{1,64} (it becomes the tool name the parent calls)", i, sa.Name)
		}
		if _, dup := seen[sa.Name]; dup {
			return fmt.Errorf("config: subagents[%d]: duplicate name %q", i, sa.Name)
		}
		seen[sa.Name] = struct{}{}
		if sa.MaxDepth < 0 {
			return fmt.Errorf("config: subagents[%d].max_depth=%d must be >= 0 (0 = substrate default)", i, sa.MaxDepth)
		}
		if sa.Model != nil {
			if sa.Model.Name == "" {
				return fmt.Errorf("config: subagents[%d].model.name is required when model is set", i)
			}
			// "" means inherit the parent's auto-detected provider.
			if !c.KnownProvider(sa.Model.Provider) {
				return fmt.Errorf("config: subagents[%d].model.provider %q is unknown (want one of %s)", i, sa.Model.Provider, c.providerChoices())
			}
			// A subagent's block reaches the same CacheTTL fallback the
			// parent's does, so it has to reach the same check — a typo
			// here would downgrade the delegate silently while the
			// parent's identical typo stopped the run.
			if err := validateModelBlock(*sa.Model, fmt.Sprintf("subagents[%d].model", i)); err != nil {
				return err
			}
		}
		for j, n := range sa.Tools {
			if n == "" {
				return fmt.Errorf("config: subagents[%d].tools[%d] is empty", i, j)
			}
		}
		for j, n := range sa.MCP {
			if n == "" {
				return fmt.Errorf("config: subagents[%d].mcp[%d] is empty", i, j)
			}
		}
		for j, n := range sa.Skills {
			if n == "" {
				return fmt.Errorf("config: subagents[%d].skills[%d] is empty", i, j)
			}
		}
		if sa.Root != "" && strings.TrimSpace(sa.Root) == "" {
			return fmt.Errorf("config: subagents[%d].root is whitespace-only (omit it, or name a real directory)", i)
		}
		// Checked here so a typo stops the daemon at boot instead of
		// failing every spawn of this subagent later. A subset of what
		// background.resolveScheduler accepts: "exit_on_defer" is left
		// out because nothing in the core-agent binary restarts a
		// deferred background subagent, so the worker would end after
		// one cycle while the parent is told its result arrives later.
		switch sa.Scheduler {
		case "", "default", "sleep", "none":
		default:
			return fmt.Errorf("config: subagents[%d].scheduler %q is unknown (want one of \"default\", \"sleep\", \"none\")", i, sa.Scheduler)
		}
		if err := validateSubagentBudgets(i, sa.Budgets); err != nil {
			return err
		}
		if err := c.validateSubagentFields(i, sa); err != nil {
			return err
		}
		if sa.Remote != nil {
			if err := validateRemoteSubagent(i, sa); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Config) validateSubagentFields(i int, sa SubagentSpec) error {
	if sa.fromMarkdown && sa.Mode == "" {
		return fmt.Errorf("config: subagents[%d] (%s): mode is required in Markdown subagent files (want %q, %q, or %q)",
			i, sa.Name, SubagentModeChat, SubagentModeTask, SubagentModeSingleTurn)
	}
	switch sa.Mode {
	case "", SubagentModeChat, SubagentModeTask, SubagentModeSingleTurn:
	default:
		return fmt.Errorf("config: subagents[%d].mode %q is unknown (want %q, %q, or %q)",
			i, sa.Mode, SubagentModeChat, SubagentModeTask, SubagentModeSingleTurn)
	}
	if sa.OutputSchema != "" {
		if strings.TrimSpace(sa.OutputSchema) == "" {
			return fmt.Errorf("config: subagents[%d].output_schema is whitespace-only", i)
		}
		if sa.EffectiveMode() == SubagentModeChat {
			return fmt.Errorf("config: subagents[%d].output_schema requires mode %q or %q (got mode %q)",
				i, SubagentModeTask, SubagentModeSingleTurn, sa.EffectiveMode())
		}
		if filepath.IsAbs(sa.OutputSchema) {
			return fmt.Errorf("config: subagents[%d].output_schema %q must be a relative path, not absolute", i, sa.OutputSchema)
		}
		if sa.baseDir != "" {
			if _, err := LoadOutputSchema(sa.baseDir, sa.OutputSchema); err != nil {
				return fmt.Errorf("config: subagents[%d].output_schema: %w", i, err)
			}
		}
	}
	if sa.Scheduler != "" && sa.Scheduler != "none" && (sa.EffectiveMode() == SubagentModeTask || sa.EffectiveMode() == SubagentModeSingleTurn) {
		return fmt.Errorf("config: subagents[%d]: scheduler %q cannot be combined with mode %q (standing schedulers require chat mode)",
			i, sa.Scheduler, sa.EffectiveMode())
	}
	if sa.EffectiveMode() == SubagentModeSingleTurn {
		if len(sa.Tools) > 0 || len(sa.MCP) > 0 || len(sa.MCPTools) > 0 || len(sa.Skills) > 0 {
			return fmt.Errorf("config: subagents[%d] (%s): mode %q allows no tools, mcp, mcp_tools, or skills",
				i, sa.Name, SubagentModeSingleTurn)
		}
	}
	if sa.Tier != "" {
		if err := modeltier.Tier(sa.Tier).Validate(); err != nil {
			return fmt.Errorf("config: subagents[%d].tier: %w", i, err)
		}
		if sa.Model != nil {
			return fmt.Errorf("config: subagents[%d]: tier %q and model cannot both be set (tier resolves per provider; model pins an exact ID)",
				i, sa.Tier)
		}
	}
	switch sa.Capability {
	case "", CapabilityReadOnly, CapabilityChangeExecutor:
	default:
		return fmt.Errorf("config: subagents[%d].capability %q is unknown (want %q or %q)",
			i, sa.Capability, CapabilityReadOnly, CapabilityChangeExecutor)
	}
	if err := validateSubagentInherit(i, sa.Inherit); err != nil {
		return err
	}
	if err := validateSubagentMemory(i, sa); err != nil {
		return err
	}
	return validateSubagentMCPTools(i, sa.MCP, sa.MCPTools)
}

func validateSubagentInherit(i int, inherit []string) error {
	for j, item := range inherit {
		if strings.TrimSpace(item) != SubagentInheritInput {
			return fmt.Errorf("config: subagents[%d].inherit[%d] %q is unknown (want %q)", i, j, item, SubagentInheritInput)
		}
	}
	return nil
}

func (c *Config) validateToolPolicies() error {
	seen := make(map[string]struct{}, len(c.Tools.Policies))
	for i, p := range c.Tools.Policies {
		if strings.TrimSpace(p.Name) == "" {
			return fmt.Errorf("config: tools.policies[%d].name is required", i)
		}
		if _, dup := seen[p.Name]; dup {
			return fmt.Errorf("config: tools.policies[%d]: duplicate name %q", i, p.Name)
		}
		seen[p.Name] = struct{}{}
		for j, f := range p.ParkHintFields {
			if strings.TrimSpace(f) == "" {
				return fmt.Errorf("config: tools.policies[%d].park_hint_fields[%d] is empty", i, j)
			}
		}
		if err := validateWorkloadToolPolicy(p); err != nil {
			return fmt.Errorf("config: %w", err)
		}
	}
	return nil
}

func validateSubagentMCPTools(i int, mcpServers []string, mcpTools []MCPToolAllowlist) error {
	var inMCP map[string]bool
	if mcpServers != nil {
		inMCP = make(map[string]bool, len(mcpServers))
		for _, srv := range mcpServers {
			inMCP[srv] = true
		}
	}
	seen := make(map[string]struct{}, len(mcpTools))
	for j, mt := range mcpTools {
		if strings.TrimSpace(mt.Server) == "" {
			return fmt.Errorf("config: subagents[%d].mcp_tools[%d].server is required", i, j)
		}
		if _, dup := seen[mt.Server]; dup {
			return fmt.Errorf("config: subagents[%d].mcp_tools[%d]: duplicate server %q", i, j, mt.Server)
		}
		seen[mt.Server] = struct{}{}
		if inMCP != nil && !inMCP[mt.Server] {
			return fmt.Errorf("config: subagents[%d].mcp_tools[%d]: server %q is not in subagents[%d].mcp (%v)",
				i, j, mt.Server, i, mcpServers)
		}
		for k, tName := range mt.Tools {
			if strings.TrimSpace(tName) == "" {
				return fmt.Errorf("config: subagents[%d].mcp_tools[%d].tools[%d] is empty", i, j, k)
			}
		}
	}
	return nil
}

func validateRemoteSubagent(i int, sa SubagentSpec) error {
	r := sa.Remote
	if strings.TrimSpace(r.A2A) == "" && strings.TrimSpace(r.Endpoint) == "" {
		return fmt.Errorf("config: subagents[%d].remote requires a2a (agent card URL) or endpoint", i)
	}
	if err := validateRemoteHTTPURL(r.A2A); err != nil {
		return fmt.Errorf("config: subagents[%d].remote.a2a: %w", i, err)
	}
	if err := validateRemoteHTTPURL(r.Endpoint); err != nil {
		return fmt.Errorf("config: subagents[%d].remote.endpoint: %w", i, err)
	}
	if sa.Root != "" || sa.Instructions != "" || sa.Model != nil || sa.Tools != nil || sa.MCP != nil || sa.Skills != nil || sa.Scheduler != "" || sa.MaxDepth != 0 || sa.Mode != "" || sa.OutputSchema != "" || sa.Tier != "" || sa.Capability != "" || sa.MCPTools != nil || sa.Memory != nil {
		return fmt.Errorf("config: subagents[%d]: remote cannot be combined with in-process fields (root, instructions, mode, output_schema, tier, capability, model, tools, mcp, mcp_tools, skills, scheduler, max_depth, memory; use remote.propagate_memory_scope for A2A scope metadata)", i)
	}
	if r.Auth != nil {
		if r.Auth.Type != SubagentRemoteAuthBearer {
			return fmt.Errorf("config: subagents[%d].remote.auth.type %q is unknown (want %q)", i, r.Auth.Type, SubagentRemoteAuthBearer)
		}
		if strings.TrimSpace(r.Auth.TokenEnv) == "" {
			return fmt.Errorf("config: subagents[%d].remote.auth.token_env is required when auth.type is %q", i, SubagentRemoteAuthBearer)
		}
	}
	if r.TimeoutSeconds < 0 {
		return fmt.Errorf("config: subagents[%d].remote.timeout_seconds=%d must be >= 0", i, r.TimeoutSeconds)
	}
	for j, s := range r.Skills {
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("config: subagents[%d].remote.skills[%d] is empty", i, j)
		}
	}
	if s := strings.TrimSpace(r.Skill); s != "" && len(r.Skills) > 0 {
		allowed := false
		for _, a := range r.Skills {
			if a == s {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("config: subagents[%d].remote.skill %q is not in remote.skills %v", i, s, r.Skills)
		}
	}
	return nil
}

func validateRemoteHTTPURL(raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("must be an http:// or https:// URL with a host, got %q", raw)
	}
	return nil
}

// validSubagentName reports whether s is safe to register as a tool name
// (the parent model calls a subagent by this name). Mirrors the hand-rolled
// charset style of validNamedTheme; regexp is intentionally avoided to keep
// this foundational package dependency-light.
func validSubagentName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_':
		default:
			return false
		}
	}
	return true
}

const (
	minScheduledInterval = time.Second
	defaultMaxJitter     = 30 * time.Second
)

// ScheduleConfig declares that the daemon wakes itself on an anchored
// periodic cadence behind the fleet scheduling lease (#1405, closing #202).
//
// Fires land on anchor + k*interval, where the anchor is persisted in the
// durable event log when the schedule is first observed. A daemon restart
// resumes the original phase rather than re-phasing to boot time, and ticks
// missed while the daemon was down are skipped to the next future lattice tick
// with skipped=N reported on the next fire.
type ScheduleConfig struct {
	// Every is the cadence as a Go duration string ("15m", "1h", "24h").
	// Synonym for Interval; at most one of Every or Interval may be set
	// (unless both are set to the same value).
	Every string `json:"every,omitempty" yaml:"every,omitempty"`

	// Interval is the cadence as a Go duration string ("15m", "1h", "24h").
	Interval string `json:"interval,omitempty" yaml:"interval,omitempty"`

	// Jitter bounds a random offset added to each fire in [tick, tick+jitter).
	// Defaults to min(interval/10, 30s) when omitted; set "0s" for an exact
	// on-the-tick cadence.
	Jitter string `json:"jitter,omitempty" yaml:"jitter,omitempty"`

	// Prompt is the text each scheduled fire opens with.
	Prompt string `json:"prompt,omitempty" yaml:"prompt,omitempty"`

	// MaxFires caps the total number of scheduled fires (0 = unlimited).
	MaxFires int `json:"max_fires,omitempty" yaml:"max_fires,omitempty"`

	// Timeout bounds each scheduled turn's wall-clock duration.
	Timeout string `json:"timeout,omitempty" yaml:"timeout,omitempty"`
}

func (s *ScheduleConfig) rawInterval() (string, error) {
	if s == nil {
		return "", nil
	}
	every := strings.TrimSpace(s.Every)
	interval := strings.TrimSpace(s.Interval)
	if every != "" && interval != "" && every != interval {
		return "", fmt.Errorf("schedule sets both every (%q) and interval (%q); keep one", s.Every, s.Interval)
	}
	if every != "" {
		return every, nil
	}
	return interval, nil
}

// EffectiveInterval parses the schedule's cadence duration. A nil receiver
// returns (0, nil).
func (s *ScheduleConfig) EffectiveInterval() (time.Duration, error) {
	if s == nil {
		return 0, nil
	}
	raw, err := s.rawInterval()
	if err != nil {
		return 0, err
	}
	if raw == "" {
		return 0, errors.New("schedule names no interval (want something like \"15m\"); a schedule without a cadence never fires")
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("schedule.interval %q is not a duration (want something like \"15m\"): %w", raw, err)
	}
	if d < minScheduledInterval {
		return 0, fmt.Errorf("schedule.interval %q is under %s; every fire is a full model run, so this is a bill, not a cadence", raw, minScheduledInterval)
	}
	return d, nil
}

// EffectiveJitter resolves the schedule's jitter duration against its
// interval. An omitted jitter defaults to min(interval/10, 30s); an explicit
// "0s" yields 0.
func (s *ScheduleConfig) EffectiveJitter() (time.Duration, error) {
	if s == nil {
		return 0, nil
	}
	interval, err := s.EffectiveInterval()
	if err != nil {
		return 0, err
	}
	if strings.TrimSpace(s.Jitter) == "" {
		return min(interval/10, defaultMaxJitter), nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(s.Jitter))
	if err != nil {
		return 0, fmt.Errorf("schedule.jitter %q is not a duration (want something like \"30s\"): %w", s.Jitter, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("schedule.jitter %q is negative; jitter delays a fire, it cannot pull one earlier", s.Jitter)
	}
	if d >= interval {
		raw, _ := s.rawInterval()
		return 0, fmt.Errorf("schedule.jitter %q is not smaller than the interval %q; a fire that can slip past the next tick has no cadence left to keep", s.Jitter, raw)
	}
	return d, nil
}

// EffectiveTimeout parses the schedule's per-turn timeout duration. An omitted
// or empty timeout returns (0, nil).
func (s *ScheduleConfig) EffectiveTimeout() (time.Duration, error) {
	if s == nil || strings.TrimSpace(s.Timeout) == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(s.Timeout))
	if err != nil {
		return 0, fmt.Errorf("schedule.timeout %q is not a duration (want something like \"5m\"): %w", s.Timeout, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("schedule.timeout %q must be > 0", s.Timeout)
	}
	return d, nil
}

// Validate checks that the schedule's interval, jitter, max_fires, and timeout
// are well-formed.
func (s *ScheduleConfig) Validate() error {
	if s == nil {
		return nil
	}
	if _, err := s.EffectiveJitter(); err != nil {
		return err
	}
	if s.MaxFires < 0 {
		return fmt.Errorf("schedule.max_fires %d is negative; use 0 for unlimited or a positive count", s.MaxFires)
	}
	_, err := s.EffectiveTimeout()
	return err
}

// A2AConfig configures inbound A2A v0.3 JSON-RPC server exposure on the
// attach mux (POST /a2a and /.well-known/agent-card.json). Absent or
// Expose=false (the default) leaves the A2A endpoint unmounted and keeps
// the Agent Card in its passive attach-discovery shape (#1407).
type A2AConfig struct {
	// Expose mounts POST /a2a on the attach listener and populates the
	// A2A v0.3 transport and skill metadata on /.well-known/agent-card.json.
	Expose bool `json:"expose,omitempty" yaml:"expose,omitempty"`

	// SkillName is the A2A skill id and name advertised on the Agent Card
	// and matched by inbound message/send and message/stream requests.
	// Defaults to agent.display_name (or the binary default) at serve time.
	SkillName string `json:"skill_name,omitempty" yaml:"skill_name,omitempty"`

	// SkillDescription is the human-readable summary advertised for the
	// A2A skill on the Agent Card. Defaults to agent.description.
	SkillDescription string `json:"skill_description,omitempty" yaml:"skill_description,omitempty"`

	// InputSchema and OutputSchema are optional JSON Schema objects.
	// Inbound task payloads (DataPart or JSON-encoded TextPart) are
	// validated against InputSchema before starting a turn, and both
	// schemas are rendered into the Agent Card's human-readable skill
	// description so strict A2A v0.3 card validators (which forbid extra
	// properties on AgentSkill) still accept the card.
	InputSchema  map[string]any `json:"input_schema,omitempty" yaml:"input_schema,omitempty"`
	OutputSchema map[string]any `json:"output_schema,omitempty" yaml:"output_schema,omitempty"`

	// Auth configures per-skill authentication and scope requirements on
	// POST /a2a.
	Auth A2AAuthConfig `json:"auth,omitempty" yaml:"auth,omitempty"`
}

// A2AAuthConfig configures authentication and required token scopes for
// the inbound A2A endpoint (#1407).
type A2AAuthConfig struct {
	// Required refuses unauthenticated (anonymous) callers on POST /a2a
	// with HTTP 401 and WWW-Authenticate: Bearer realm="a2a".
	Required bool `json:"required,omitempty" yaml:"required,omitempty"`

	// Scopes lists the token scopes a caller must carry (in
	// Caller.Labels["scopes"] or Caller.Labels["scope"]) to invoke the
	// skill; missing scope returns HTTP 403. Admin callers bypass scope
	// checks.
	Scopes []string `json:"scopes,omitempty" yaml:"scopes,omitempty"`
}

var validJSONSchemaTypes = map[string]bool{
	"object":  true,
	"array":   true,
	"string":  true,
	"number":  true,
	"integer": true,
	"boolean": true,
	"null":    true,
}

func validateJSONSchemaNode(s *jsonschema.Schema, path string) error {
	if s == nil {
		return nil
	}
	if s.Type != "" && !validJSONSchemaTypes[s.Type] {
		return fmt.Errorf("%s: unknown type %q", path, s.Type)
	}
	for _, t := range s.Types {
		if !validJSONSchemaTypes[t] {
			return fmt.Errorf("%s: unknown type %q", path, t)
		}
	}
	for _, pair := range []struct {
		sub  *jsonschema.Schema
		name string
	}{
		{s.Items, ".items"},
		{s.AdditionalProperties, ".additionalProperties"},
		{s.PropertyNames, ".propertyNames"},
		{s.Not, ".not"},
	} {
		if err := validateJSONSchemaNode(pair.sub, path+pair.name); err != nil {
			return err
		}
	}
	for _, list := range []struct {
		subs []*jsonschema.Schema
		name string
	}{
		{s.AllOf, ".allOf"},
		{s.AnyOf, ".anyOf"},
		{s.OneOf, ".oneOf"},
		{s.PrefixItems, ".prefixItems"},
	} {
		for i, sub := range list.subs {
			if err := validateJSONSchemaNode(sub, fmt.Sprintf("%s%s[%d]", path, list.name, i)); err != nil {
				return err
			}
		}
	}
	for _, m := range []struct {
		subs map[string]*jsonschema.Schema
		name string
	}{
		{s.Properties, ".properties."},
		{s.PatternProperties, ".patternProperties."},
		{s.DependentSchemas, ".dependentSchemas."},
		{s.Defs, ".$defs."},
		{s.Definitions, ".definitions."},
	} {
		for k, sub := range m.subs {
			if err := validateJSONSchemaNode(sub, path+m.name+k); err != nil {
				return err
			}
		}
	}
	return nil
}

// CompileJSONSchemaMap compiles a JSON Schema map into a resolved validator
// using github.com/google/jsonschema-go/jsonschema. Returns (nil, nil) when
// m is empty.
func CompileJSONSchemaMap(m map[string]any) (*jsonschema.Resolved, error) {
	if len(m) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("unmarshal: %w", err)
	}
	if err := validateJSONSchemaNode(&s, "$"); err != nil {
		return nil, err
	}
	return s.Resolve(nil)
}

func (c *Config) validateA2A() error {
	if c.A2A.SkillName != "" && strings.TrimSpace(c.A2A.SkillName) == "" {
		return fmt.Errorf("config: a2a.skill_name is whitespace-only")
	}
	for i, sc := range c.A2A.Auth.Scopes {
		if strings.TrimSpace(sc) == "" {
			return fmt.Errorf("config: a2a.auth.scopes[%d] is empty", i)
		}
	}
	if _, err := CompileJSONSchemaMap(c.A2A.InputSchema); err != nil {
		return fmt.Errorf("config: a2a.input_schema: %w", err)
	}
	if _, err := CompileJSONSchemaMap(c.A2A.OutputSchema); err != nil {
		return fmt.Errorf("config: a2a.output_schema: %w", err)
	}
	return nil
}

func validateAgentBudgets(a *AgentConfig) error {
	for _, bound := range []struct {
		name string
		val  *float64
	}{
		{"agent.max_turn_cost_usd", a.MaxTurnCostUSD},
		{"agent.max_session_cost_usd", a.MaxSessionCostUSD},
		{"agent.max_daily_cost_usd", a.MaxDailyCostUSD},
	} {
		if bound.val == nil {
			continue
		}
		v := *bound.val
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return fmt.Errorf("config: %s=%v must be >= 0 (0 disables, positive enforces)", bound.name, v)
		}
	}
	if a.MaxWallclockSeconds < 0 {
		return fmt.Errorf("config: agent.max_wallclock_seconds=%d must be >= 0 (0 disables, positive enforces)", a.MaxWallclockSeconds)
	}
	return validateSoftBudgetThreshold("agent.soft_budget_threshold", a.SoftBudgetThreshold)
}

func validateSubagentBudgets(i int, b *SubagentBudgets) error {
	if b == nil {
		return nil
	}
	// Negative is rejected rather than clamped: every dimension treats 0 as
	// "unset", so a clamp would turn a typo'd -1 into an uncapped subagent
	// the operator believes is bounded.
	if b.MaxTurns < 0 {
		return fmt.Errorf("config: subagents[%d].budgets.max_turns=%d must be >= 0 (0 = no declared cap)", i, b.MaxTurns)
	}
	if b.MaxCostUSD < 0 {
		return fmt.Errorf("config: subagents[%d].budgets.max_cost_usd=%v must be >= 0 (0 = no declared cap)", i, b.MaxCostUSD)
	}
	if b.MaxWallclockSeconds < 0 {
		return fmt.Errorf("config: subagents[%d].budgets.max_wallclock_seconds=%d must be >= 0 (0 = no declared cap)", i, b.MaxWallclockSeconds)
	}
	return validateSoftBudgetThreshold(fmt.Sprintf("subagents[%d].budgets.soft_budget_threshold", i), b.SoftBudgetThreshold)
}

func validateSoftBudgetThreshold(field string, v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v >= 1 {
		return fmt.Errorf("config: %s=%v must be in [0, 1) (0 disables, e.g. 0.8 for 80%%)", field, v)
	}
	return nil
}
