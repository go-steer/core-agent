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

//go:build !no_tui

package main

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/genai"

	coretui "github.com/go-steer/core-tui/tui"

	"github.com/go-steer/core-agent/v3/internal/coretuievent"
	"github.com/go-steer/core-agent/v3/internal/subagentlog"
	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/agent/background"
	"github.com/go-steer/core-agent/v3/pkg/attach"
	"github.com/go-steer/core-agent/v3/pkg/attachadapter"
	"github.com/go-steer/core-agent/v3/pkg/compose"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/instruction"
	"github.com/go-steer/core-agent/v3/pkg/mcp"
	"github.com/go-steer/core-agent/v3/pkg/models"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/pricing"
	"github.com/go-steer/core-agent/v3/pkg/skills"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// pickerHead names the model IDs pinned to the top of the /model
// picker, in this order, ahead of the derived remainder.
//
// ORDER IS BEHAVIOR, not presentation: core-tui's picker opens on
// index 0 (newModelPickerDialog returns {idx: 0} — it does NOT
// preselect the active model), and `enter` both switches and persists
// via PersistModelChoice. So entry 0 is what a reflexive /model+enter
// durably lands on, and it therefore tracks the DefaultConfig pick
// (#571) rather than merely being "the newest thing we know about".
// gemini-3.7-flash took both slots when it was promoted off the
// deferral list; gemini-3.6-flash stays pinned one line down because
// it was the previous default and is the obvious fallback if 3.7
// misbehaves — reachable without leaving the dialog.
//
// A head entry that falls out of the pricing catalog is dropped rather
// than surfaced unpriced; the list then shifts and
// TestAvailableModelIDs_HeadOrder fails, so the slot gets re-pinned
// deliberately rather than silently inherited by whatever sorts first.
var pickerHead = []string{
	"gemini-3.7-flash",
	"gemini-3.6-flash",
}

// pickerMinMajor is the per-family generation cutoff for the picker.
// Older models stay fully usable via --model / config.model.name and
// stay priced in pkg/pricing — they just don't clutter a 19-line
// dialog. Gemini < 3 can't mix server-side built-ins with function
// declarations (see pkg/models/gemini's builtinsCompatible), so on the
// 2.5 line the research task class literally cannot search; Claude < 4
// is the pre-thinking-default generation.
var pickerMinMajor = map[string]int{
	"gemini": 3,
	"claude": 4,
}

// availableModelIDs is the candidate list the /model picker surfaces.
//
// DERIVED, not hand-listed: the set is pricing.Builtin() — itself
// generated from LiteLLM's catalog by dev/regen-builtin-pricing —
// narrowed by the rules below. The hand-maintained list this replaced
// had drifted into surfacing six models with no rate in the catalog,
// which showed as `$—` in the TUI and, worse, made max_turn_cost_usd /
// max_session_cost_usd silently inert for anyone who picked one: an
// unpriced turn costs 0, and a budget cap on 0 never trips.
//
// Deriving it means the picker cannot outrun the pricing table again,
// and a Monday pricing regen that adds a model makes it selectable
// with no second edit. Exclusions:
//
//   - Below the per-family generation cutoff (see pickerMinMajor).
//   - Date-pinned aliases (claude-opus-4-7-20260416) — same model as
//     the bare id, twice the picker rows.
//   - The Mythos-class tier's duplicate ids (claude-mythos-5,
//     claude-mythos-5-1): LiteLLM publishes that tier under both a
//     fable and a mythos id at identical rates. The fable ids are the
//     ones we surface.
//
// Note this drops the "-1m" long-context variants the old list carried:
// Opus 4.6+ and Sonnet 4.6+ ship a 1M window with no suffix (see
// usage.ContextWindowSizeFor), so those rows offered nothing the bare
// id doesn't. Still typeable for the earlier 4.x models that need them.
//
// Kept here rather than promoted to a public function on agent.Agent
// because the narrowing is UI policy; the catalog underneath is not.
func availableModelIDs() []string {
	priced := pricing.Builtin()

	head := make([]string, 0, len(pickerHead))
	pinned := make(map[string]bool, len(pickerHead))
	for _, id := range pickerHead {
		if _, ok := priced[id]; !ok {
			continue
		}
		head = append(head, id)
		pinned[id] = true
	}

	var gemini, claude []string
	for id := range priced {
		if pinned[id] || !pickerEligible(id) {
			continue
		}
		if strings.HasPrefix(id, "gemini-") {
			gemini = append(gemini, id)
		} else {
			claude = append(claude, id)
		}
	}
	// Alphabetical within family, deliberately not "newest first": a
	// lexical sort is only a recency proxy until the first two-digit
	// minor ships (gemini-3.10 sorts below gemini-3.9), and a picker
	// whose order silently inverts is worse than one that never
	// claimed to be ordered by recency. The recommended models are
	// pinned above; below that it's a lookup list.
	sort.Strings(gemini)
	sort.Strings(claude)

	out := make([]string, 0, len(head)+len(gemini)+len(claude))
	out = append(out, head...)
	out = append(out, gemini...)
	return append(out, claude...)
}

// pickerEligible reports whether a priced model ID belongs in the
// picker's derived remainder. See availableModelIDs for the rationale
// behind each rule.
func pickerEligible(id string) bool {
	if strings.Contains(id, "claude-mythos") {
		return false
	}
	fields := strings.Split(id, "-")
	major := -1
	for _, f := range fields {
		// A date pin is the only 8-digit field these ids carry.
		if len(f) == 8 && isAllDigits(f) {
			return false
		}
		if major < 0 && len(f) > 0 && f[0] >= '0' && f[0] <= '9' {
			// "3.6" → 3, "4" → 4. ParseInt on the pre-dot prefix
			// rather than the whole field so minors don't matter.
			n, err := strconv.Atoi(strings.SplitN(f, ".", 2)[0])
			if err != nil {
				return false
			}
			major = n
		}
	}
	cutoff, ok := pickerMinMajor[fields[0]]
	if !ok {
		// A family the cutoff table doesn't know about. Surface it —
		// it is priced, so it is at least budget-safe, and a silent
		// drop would hide a newly supported provider.
		return true
	}
	return major >= cutoff
}

func isAllDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

// launchTUIv2 is the core-tui-backed alternative to launchTUI. Same
// inputs, same return contract; differs only in which TUI library
// drives the operator surface. Picked at runtime by CORE_AGENT_TUI=
// core-tui (see main.go). While both code paths coexist (PRs 6-9 of
// docs/archive/core-tui-adapter-design.md), this lets operators A/B the two
// and stick on either until the migration settles.
func launchTUIv2(ctx context.Context, deps tuiDeps) (didRun bool, exitCode int, err error) {
	a, ad, err := buildAttachedAgent(deps.Model, deps.AgentOpts, deps.AdapterOpts, deps.AttachReg)
	if err != nil {
		return false, 0, fmt.Errorf("agent.New: %w", err)
	}

	prompter := coretui.NewPrompter()
	// Wrap so the gate sees a permissions.Prompter (its expected
	// interface) while the TUI drains a coretui.PermissionPrompter.
	deps.Gate.SetPrompter(&gatePrompterBridge{inner: prompter})

	// deps.Elicitor should have been constructed by makeMCPElicitor
	// before mcp.Build when willLaunchTUI() is true. If it's nil
	// someone refactored the wiring — warn loudly and fall through
	// with a fresh elicitor so the TUI still starts; MCP servers will
	// have omitted elicitation rather than blocking on a dead channel.
	var elicitor coretui.Elicitor
	if deps.Elicitor != nil {
		elicitor = deps.Elicitor.inner
	}
	if elicitor == nil {
		fmt.Fprintln(os.Stderr, "core-agent: warning — tuiDeps.Elicitor was nil at launchTUIv2; MCP elicitation will not reach the TUI (check makeMCPElicitor wiring)")
		elicitor = coretui.NewElicitor()
	}

	wrapped := &coreAgentAdapter{
		inner:    a,
		attachAd: ad,
		deps:     deps,
		ctxBuild: ctx,
		wakeRel:  &wakeReleases{},
		permAd:   &atomic.Pointer[attachadapter.Adapter]{},
	}
	wrapped.permAd.Store(ad)
	// Release the session's wake subscriptions when the TUI exits, so
	// a `--tui` session that ends doesn't leave channels registered
	// on an agent's fan-out with nothing draining them. Covers the
	// successors `/model` swaps in, which share wrapped.wakeRel. The
	// agent usually dies with the process here; the discipline matters
	// for the hosts that keep one alive past a detach.
	defer wrapped.closeWake()
	defer func() {
		if wrapped != nil && wrapped.inner != nil {
			_ = wrapped.inner.EndSession(context.Background())
		}
	}()
	// Subscribe now rather than waiting for core-tui's first re-arm.
	// buildAttachedAgent has already registered the session with the
	// attach registry, so `POST /sessions/<id>/wake` and `/inject` are
	// live from here; a wake in that window latches into the
	// subscription and the toast fires once the TUI is up.
	_ = wrapped.WakeRequested()

	// Notifier — host-side channel for framework-initiated chat rows
	// (MCP transport state changes, shutdown notices, etc.). Opt-in in
	// core-tui v0.8+: when Options.Notifier is non-nil, the TUI
	// drains the channel and renders each Notify(text) call as a
	// distinct RoleNotice row (◇ glyph, muted color). Constructed
	// here so launchTUIv2's local hook sites (MCP startup status
	// below; future producers) can push notices without needing a
	// package-level handle. Safe to call from any goroutine; no-op
	// after the TUI tears down (the Notifier silently drops sends
	// once its channel is closed).
	notifier := coretui.NewNotifier()

	opts := coretui.Options{
		Agent:        wrapped,
		Prompter:     prompter,
		Elicitor:     elicitor,
		Notifier:     notifier,
		UsageTracker: &coreUsageBridge{inner: deps.Tracker},
		AgentsDir:    deps.AgentsDir,
		// -i / --interactive-prompt (issue #291). core-tui v0.13+
		// consumes this via a one-shot msg from Init() that flows
		// through the same submitTurn path an operator-typed
		// submission uses.
		InitialPrompt: deps.InitialPrompt,
		Memory:        memoryToCoreTui(deps.Memory),
		MCPServers:    mcpServersToCoreTui(deps.MCPServers),
		Skills:        skillsToCoreTui(deps.LoadedSkills),
		PathScope:     pathScopeToCoreTui(deps.Cfg),
		// Branding.AgentIdentity surfaces cfg.Agent.DisplayName in
		// the status-line banner ("core-agent · scion · ◇ model")
		// so operators can tell which agent deployment they're
		// talking to across multiple windows. Matches the
		// internal/tui headerBrand affordance. Empty DisplayName
		// falls back to the bare wordmark per core-tui's dedup.
		Branding: coretui.Branding{
			AgentIdentity: agentDisplayName(deps.Cfg),
		},
		// UI overrides from cfg.UI (config.UIConfig). ForceTheme
		// short-circuits the OSC-11 query when the operator
		// explicitly picks dark/light; InitialThemeName seeds a
		// named theme (gopher, google, ...) previously chosen via
		// the /theme picker. Mouse threads the *bool pointer
		// through (nil = on, false = off) — see core-tui Options
		// docs for the semantics.
		ForceTheme:       uiThemeToCoreTui(deps.Cfg),
		InitialThemeName: uiInitialThemeName(deps.Cfg),
		Mouse:            uiMouseToCoreTui(deps.Cfg),
		PermissionMode: coretui.PermissionModeWiring{
			Initial: translateMode(deps.Gate.Mode()),
			Set:     wrapped.setPermMode,
			Cycle:   localChipCycle(deps.Gate),
		},
		// AutoContinueFromInbox (core-tui v0.6, issue #9) — full PR-α
		// parity for the ADK-opaque-runner case. On turn-end, core-tui
		// calls InboxDrainer.DrainInbox to pull all queued operator
		// messages, formats them via AutoContinueFormatter (we wire
		// our PR-α framing), and submits the result as a synthetic
		// follow-up turn with a ↻ marker. Replaces the v0.5 stopgap
		// (QueueForNext) that fired one separate turn per queued
		// entry.
		MidTurnInjectionMode: coretui.AutoContinueFromInbox,
		// PR-α's "[Operator notes added during the previous task]"
		// system-prompt wrapper. Tells the model these notes arrived
		// mid-task so it can adapt the current step or capture them
		// via `todo`. agent.FormatAutoContinueInbox is exported for
		// exactly this use case.
		AutoContinueFormatter: agent.FormatAutoContinueInbox,
		// AllowAlways must be non-nil so the modal offers the
		// "always" choice (a nil callback makes core-tui downgrade
		// to allow-session), but since #386 PR 3 the persistence
		// itself is the GATE's job: DecisionAllowAlways flows back
		// through gatePrompterBridge and the gate installs the
		// in-memory pattern AND persists the fully-expanded grant
		// via the permissions.ConfigGrantStore wired in main. Doing it
		// here too would double-write — and with a DIVERGENT shape
		// (this callback only saw the raw PersistKey, not the
		// subtree-expanded pattern the gate installs).
		AlwaysAllow: func(coretui.PermissionRequest) error { return nil },
		PersistModelChoice: func(id string) error {
			if deps.AgentsDir == "" {
				return nil
			}
			return config.PersistModelChoice(deps.AgentsDir, id)
		},
		PersistThemeChoice: func(name string) error {
			if deps.AgentsDir == "" {
				return nil
			}
			return config.PersistThemeChoice(deps.AgentsDir, name)
		},
		// PersistMouseChoice makes /mouse durable (#859, core-tui #287).
		// Until core-tui v0.24.0 there was no hook for it, so the toggle
		// was session-local and an operator who wanted native text
		// selection back re-typed /mouse every launch — the one toggle
		// whose default actively removes a capability they had before
		// starting the TUI. Writes ui.mouse, which uiMouseToCoreTui
		// reads back into Options.Mouse on the next launch.
		PersistMouseChoice: func(on bool) error {
			if deps.AgentsDir == "" {
				return nil
			}
			return config.PersistMouseChoice(deps.AgentsDir, on)
		},
		// PermissionLayout starts the session in the overlay modal
		// unless ui.permission_layout says "inline" — core-agent's
		// default, not core-tui's (whose zero value is inline).
		// PersistPermissionLayout makes /permissions layout durable
		// the same way PersistMouseChoice does for /mouse.
		PermissionLayout:        uiPermissionLayoutToCoreTui(deps.Cfg),
		PersistPermissionLayout: persistPermissionLayoutFunc(deps.AgentsDir),
		// ClipboardWriter is the host half of a transcript copy
		// (`y` / `c`), ADDITIVE to the OSC 52 escape core-tui already
		// emits — never a replacement. The escape targets the machine
		// the operator is sitting at; the writer targets the machine
		// this process runs on, and only the writer can report whether
		// anything landed, which is what turns the footer's "copied N
		// lines" from a claim into an observation.
		//
		// SystemClipboardWriter resolves a helper (pbcopy / wl-copy /
		// xclip / xsel / clip.exe) once here and returns nil when the
		// box has none — a headless server, typically. A nil hook is
		// indistinguishable from leaving the field unset, so this needs
		// no build tag and adds no clipboard dependency to our module
		// graph (it is os/exec underneath).
		ClipboardWriter: coretui.SystemClipboardWriter(),
	}

	// Wire the Reloader + PricingController bindings on the
	// wrapped adapter so they read the same callback closures
	// launchTUI uses.
	wrapped.reload = makeReloadCallback(ctx, deps, ad)
	wrapped.refreshPricing = makeRefreshPricingCallback(ctx, deps)
	wrapped.setPricing = makeSetPricingCallback(deps)

	// Surface MCP startup failures in chat scroll. Without this,
	// failed MCP servers were only logged to stderr — invisible
	// once the TUI takes over the terminal. The notice is queued
	// via the buffered Notifier channel and drains as soon as the
	// listener spins up inside coretui.Run.
	if msg := mcpStartupFailureNotice(deps.MCPServers); msg != "" {
		notifier.Notify(msg)
	}

	if err := coretui.Run(ctx, opts); err != nil {
		return true, 1, err
	}
	return true, 0, nil
}

// mcpStartupFailureNotice returns the chat-row notice text for any
// MCP servers that failed to start. Returns "" when servers is
// empty or all are healthy (caller skips Notify). Each server's
// error message is included so operators can act without leaving
// the TUI to scan stderr. Pure / side-effect-free for unit testing;
// callers do the Notify themselves.
func mcpStartupFailureNotice(servers []*mcp.Server) string {
	if len(servers) == 0 {
		return ""
	}
	var failed []string
	for _, s := range servers {
		if s == nil || s.Status != mcp.StatusError {
			continue
		}
		msg := s.Name
		if s.Err != nil {
			msg += ": " + s.Err.Error()
		}
		failed = append(failed, msg)
	}
	if len(failed) == 0 {
		return ""
	}
	var b strings.Builder
	if len(failed) == 1 {
		b.WriteString("MCP server failed to start — ")
		b.WriteString(failed[0])
		return b.String()
	}
	fmt.Fprintf(&b, "%d MCP servers failed to start:\n", len(failed))
	for _, f := range failed {
		b.WriteString("  • ")
		b.WriteString(f)
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// Reload satisfies coretui.Reloader. Delegates to the closure
// constructed in launchTUIv2 (which holds the deps + ctx the host
// wired). On success the new agent + memory / MCP / skills are
// surfaced through coretui.ReloadResult so the TUI atomically
// swaps state.
func (a *coreAgentAdapter) Reload(_ context.Context) (coretui.ReloadResult, error) {
	if a.reload == nil {
		return coretui.ReloadResult{}, fmt.Errorf("reload not wired")
	}
	return a.reload()
}

// Refresh satisfies coretui.PricingController.
func (a *coreAgentAdapter) Refresh(ctx context.Context) (string, error) {
	if a.refreshPricing == nil {
		return "", fmt.Errorf("pricing refresh not wired")
	}
	return a.refreshPricing(ctx)
}

// Set satisfies coretui.PricingController.
func (a *coreAgentAdapter) Set(modelID string, in, out float64) (string, error) {
	if a.setPricing == nil {
		return "", fmt.Errorf("pricing set not wired")
	}
	return a.setPricing(modelID, in, out)
}

// makeReloadCallback returns the closure /reload dispatches
// through. Delegates to the agent's AttachReload (the same
// best-effort re-walks the remote POST /reload uses) and projects
// the result into coretui.ReloadResult — fresh display data from
// the live providers + a note line summarizing per-surface
// outcomes. Agent rebuild is out of scope; the system prompt and
// MCP servers retain whatever state they had at startup until a
// daemon restart.
func makeReloadCallback(ctx context.Context, deps tuiDeps, ad *attachadapter.Adapter) func() (coretui.ReloadResult, error) {
	return func() (coretui.ReloadResult, error) {
		resp := ad.AttachReload(ctx)
		freshMem, _ := instruction.Load(deps.ProjectRoot, deps.CoreHome,
			instruction.WithHomeAgentsRoot(deps.HomeAgentsDir),
			instruction.WithContentRoots(deps.ContentRoots),
			instruction.WithInterpolator(deps.EnvInterp))
		freshSkills, _ := skills.LoadAll(ctx, deps.AgentsDir, deps.CoreHome, deps.Gate,
			skills.WithHomeAgentsSkillsDir(deps.HomeAgentsDir),
			skills.WithContentRoots(deps.ContentRoots),
			skills.WithInterpolator(deps.EnvInterp))
		freshMCP := deps.MCPServers // not restarted; surfaces the same set as startup
		out := coretui.ReloadResult{
			Memory:     memoryToCoreTui(freshMem),
			Skills:     skillsToCoreTui(freshSkills),
			MCPServers: mcpServersToCoreTui(freshMCP),
			Note:       reloadNote(resp),
		}
		return out, nil
	}
}

// reloadNote turns an attach.ReloadResponse into the multi-line
// system-message confirmation surfaced via coretui.ReloadResult.Note.
// Mirrors the shape internal/coretuiremote/capabilities.go uses for
// the remote TUI's /reload output so both surfaces render identically.
func reloadNote(r attach.ReloadResponse) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Memory: %s\nSkills: %s\nMCP: %s",
		reloadOK(r.Memory), reloadOK(r.Skills), reloadOK(r.MCP))
	if len(r.Errors) > 0 {
		sb.WriteString("\nErrors:\n  - ")
		sb.WriteString(strings.Join(r.Errors, "\n  - "))
	}
	return sb.String()
}

// reloadOK renders a per-surface success bool as the ✓ / ✗ glyph
// the remote TUI's renderReloadResp uses.
func reloadOK(ok bool) string {
	if ok {
		return "✓"
	}
	return "✗"
}

func makeRefreshPricingCallback(_ context.Context, deps tuiDeps) func(context.Context) (string, error) {
	if deps.CoreHome == "" {
		return nil
	}
	return func(ctx context.Context) (string, error) {
		return compose.RefreshPricing(ctx, deps.Cfg, deps.AgentsDir, deps.CoreHome)
	}
}

func makeSetPricingCallback(deps tuiDeps) func(string, float64, float64) (string, error) {
	if deps.CoreHome == "" {
		return nil
	}
	return func(model string, in, out float64) (string, error) {
		return compose.SetPricing(deps.Cfg, deps.AgentsDir, deps.CoreHome, model, in, out)
	}
}

// memoryToCoreTui / mcpServersToCoreTui / skillsToCoreTui /
// pathScopeToCoreTui translate the host's native shapes into the
// neutral coretui Info structs. Each adapter loses some
// host-specific detail (e.g. MCP server credentials) — that's the
// design: the TUI only needs display data.

// memoryToCoreTui / mcpServersToCoreTui / skillsToCoreTui /
// pathScopeToCoreTui are stubbed for the first wiring slice — the
// host types (instruction.Loaded, []*mcp.Server, skills.Skills,
// config.Config) don't expose the field-by-field accessors the
// coretui Info structs want yet. The /memory, /mcp, /skills slash
// commands will render an empty list with a hint until these
// translators are filled in by a follow-up commit (or until the
// host types grow the accessors).

// memoryToCoreTui maps the instruction loader's Sources slice into
// the TUI's MemoryFile rows. Sources carry scope + path + size +
// truncated bit; we propagate all four so /memory can render the
// rich annotation (bytes + truncated marker) that internal/tui
// surfaces.
func memoryToCoreTui(m instruction.Loaded) []coretui.MemoryFile {
	if m.Empty() {
		return nil
	}
	out := make([]coretui.MemoryFile, 0, len(m.Sources))
	for _, s := range m.Sources {
		out = append(out, coretui.MemoryFile{
			Path:      s.Path,
			Bytes:     int64(s.Bytes),
			Truncated: s.Truncated,
		})
	}
	return out
}

// mcpServersToCoreTui maps each *mcp.Server into a flat
// MCPServerInfo. Transport / URL aren't surfaced on mcp.Server
// directly (the connection state lives behind the scenes), so we
// leave Transport empty and rely on Connected (Status == "ready")
// + ToolCount for the /mcp display. ToolInfos (name + description
// per tool) propagate through Tools so /mcp can render the nested
// catalog instead of just a per-server count.
func mcpServersToCoreTui(servers []*mcp.Server) []coretui.MCPServerInfo {
	out := make([]coretui.MCPServerInfo, 0, len(servers))
	for _, s := range servers {
		entry := coretui.MCPServerInfo{
			Name:      s.Name,
			Connected: s.Status == mcp.StatusOK,
			ToolCount: len(s.Tools),
		}
		// Prefer the rich ToolInfos (name+description) when the MCP
		// shim populated them; fall back to raw tool names so the
		// /mcp render still nests something instead of degrading to
		// a bare count.
		switch {
		case len(s.ToolInfos) > 0:
			entry.Tools = make([]coretui.MCPToolInfo, 0, len(s.ToolInfos))
			for _, ti := range s.ToolInfos {
				entry.Tools = append(entry.Tools, coretui.MCPToolInfo{
					Name:        ti.Name,
					Description: ti.Description,
				})
			}
		case len(s.Tools) > 0:
			entry.Tools = make([]coretui.MCPToolInfo, 0, len(s.Tools))
			for _, t := range s.Tools {
				entry.Tools = append(entry.Tools, coretui.MCPToolInfo{Name: t})
			}
		}
		out = append(out, entry)
	}
	return out
}

// skillsToCoreTui maps the skills loader's Infos slice into
// SkillInfo rows. Source stays "local" — skills only load from
// ~/.core-agent/skills today.
func skillsToCoreTui(s skills.Skills) []coretui.SkillInfo {
	if s.Empty() {
		return nil
	}
	out := make([]coretui.SkillInfo, 0, len(s.Infos))
	for _, info := range s.Infos {
		out = append(out, coretui.SkillInfo{
			Name:        info.Name,
			Description: info.Description,
			Source:      "local",
		})
	}
	return out
}

// pathScopeToCoreTui maps Config.PathScope.Allow into the TUI's
// PathScope roots. Empty when the host hasn't configured any
// extras (the TUI then treats every path as in-scope).
func pathScopeToCoreTui(cfg *config.Config) coretui.PathScope {
	if cfg == nil {
		return coretui.PathScope{}
	}
	return coretui.PathScope{Roots: cfg.PathScope.Allow}
}

// coreAgentAdapter wraps *agent.Agent so it satisfies core-tui's
// tui.Agent plus every optional capability interface core-agent can
// support. Built incrementally — capability methods are listed
// below in spec order.
type coreAgentAdapter struct {
	inner *agent.Agent

	// turnInput reads what core-tui stamped on a Run's context. nil
	// is coretui.TurnInputFrom; tests substitute it, since only core-tui
	// can stamp its own context.
	turnInput func(context.Context) (coretui.TurnInput, bool)

	// For the auto-mode approver's task (#1175) and inbox prompt_id
	// correlation (#943): which inbox texts this TUI's own keyboard
	// queued, and whether the next Run is the auto-continue turn
	// core-tui builds from a drain. See turnMetaFor.
	approverMu       sync.Mutex
	typedQueued      map[string]int
	autoTurnPending  bool
	autoTurnTask     string
	autoTurnPromptID string
	// attachAd carries the attach capability surface (AttachTools /
	// AttachStatus / AttachUsage / AttachReplan / AttachReload) that
	// moved off *agent.Agent with the pkg/agent split (#388 phase 4).
	// The in-process TUI reads the same projections remote operators
	// get over HTTP.
	attachAd *attachadapter.Adapter
	deps     tuiDeps
	ctxBuild context.Context

	// Closures populated by launchTUIv2 so the capability methods
	// below can dispatch to the host's existing /reload + /pricing
	// implementations without each method needing the full deps.
	reload         func() (coretui.ReloadResult, error)
	refreshPricing func(context.Context) (string, error)
	setPricing     func(modelID string, in, out float64) (string, error)

	// The adapter's own wake subscription — see WakeRequested. Lazily
	// taken on the first call and released by closeWake; wakeOnce
	// guards both fields, so the adapter must not be copied (go vet's
	// copylocks enforces that, and both construction sites already
	// take the address).
	wakeOnce  sync.Once
	wakeCh    <-chan struct{}
	wakeUnsub func()
	// wakeRel is shared by every adapter in one TUI session — the one
	// launchTUIv2 builds and each successor SwitchModel returns — so
	// that a single closeWake at the end releases all of their
	// subscriptions. See wakeReleases. Nil in tests that build a bare
	// adapter; every method that touches it is nil-safe.
	wakeRel *wakeReleases

	// permAd is the attach adapter of whichever agent currently runs
	// turns, shared like wakeRel by every adapter in one TUI session
	// and moved forward by SwitchModel. The mode chip's Set is wired
	// once at launch, so it must read this rather than capture the
	// launch-time adapter; see setPermMode. Nil in tests that build a
	// bare adapter, where attachAd is used instead.
	permAd *atomic.Pointer[attachadapter.Adapter]
}

// setPermMode is the local mode chip's Set. It goes through the attach
// adapter rather than straight to deps.Gate (the same gate), so a
// Shift+Tab leaves the same audit row as an attached owner's POST
// /perms/mode (#1168). No caller: the in-process operator is whoever
// started the process.
//
// The row is written by the adapter's agent, and only the current one
// defers that write while its turn is running. After a /model swap the
// launch-time agent never runs a turn again, so it would append
// straight away, in the middle of the new agent's turn on the same
// session, and fail that turn's next append as stale (the #565 shape).
// Hence permAd.
func (a *coreAgentAdapter) setPermMode(m coretui.PermissionMode) error {
	_, err := a.permModeAdapter().AttachSetPermMode(attach.PermModeRequest{Mode: string(translateModeBack(m))})
	return err
}

func (a *coreAgentAdapter) permModeAdapter() *attachadapter.Adapter {
	if a.permAd != nil {
		if ad := a.permAd.Load(); ad != nil {
			return ad
		}
	}
	return a.attachAd
}

// wakeReleases collects the unsubscribe funcs of every wake
// subscription taken during one TUI session.
//
// It exists because `/model` replaces the adapter: SwitchModel builds
// a whole new agent and returns a new *coreAgentAdapter, core-tui
// stores it in m.opts.Agent, and the NEXT wake re-arms wakeListener
// against that one — tui/update.go calls m.wakeListener() after every
// wakeMsg and tui/agentcmd.go reads m.opts.Agent fresh each time. So a
// session that swaps models can take a subscription on an adapter
// launchTUIv2 never sees, and only the first adapter is in scope for
// its deferred teardown. Registering here gives every one of them a
// release path.
//
// Once closeAll has run the group is closed for good: a subscription
// registered afterwards is released immediately, which keeps the
// post-teardown guarantee ("no live subscription survives the TUI")
// true even if a late re-arm slips in during shutdown.
type wakeReleases struct {
	mu     sync.Mutex
	fns    []func()
	closed bool
}

func (r *wakeReleases) add(fn func()) {
	if r == nil || fn == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		fn()
		return
	}
	r.fns = append(r.fns, fn)
	r.mu.Unlock()
}

func (r *wakeReleases) closeAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	fns := r.fns
	r.fns = nil
	r.closed = true
	r.mu.Unlock()
	// Outside the lock: an unsubscribe takes the agent's fan-out
	// mutex, and add is reachable from core-tui's goroutines.
	for _, fn := range fns {
		fn()
	}
}

// Run satisfies coretui.Agent. Translates each *session.Event from
// the ADK iterator into a coretui.Event, and feeds the host's
// usage.Tracker so /stats + the status sidebar see per-turn data.
// The model name is stamped onto every event so the TUI's per-turn
// footer and live status reflect the current model from the first
// chunk onward.
func (a *coreAgentAdapter) Run(ctx context.Context, prompt string) iter.Seq2[coretui.Event, error] {
	return func(yield func(coretui.Event, error) bool) {
		modelName := a.inner.ModelName()
		// Per-turn usage bookkeeping via the shared TurnTap discipline
		// (overwrite-per-event, commit-once-per-TurnComplete, reset
		// between turns). Without this, cumulative-within-turn
		// UsageMetadata from Gemini/Vertex double-counts — the
		// regression #156 fixed and #157 extracted to pkg/usage.TurnTap
		// so future adapters get it right by default.
		var tap usage.TurnTap
		// What the operator typed is the auto-mode approver's task
		// (#1175); an auto-continue turn's prompt is not, and carries
		// the drained batch's prompt_id (#943). See turnMetaFor.
		task, promptID := a.turnMetaFor(ctx)
		runCtx := agent.WithOperatorTask(ctx, task)
		if promptID != "" {
			runCtx = agent.WithPromptID(runCtx, promptID)
		}
		for ev, err := range a.inner.Run(runCtx, prompt) {
			if err != nil {
				yield(coretui.Event{}, err)
				return
			}
			te := coretui.Event{Partial: ev.Partial, Model: modelName}
			tap.Observe(ev)
			// Live per-event usage snapshot for the TUI's status
			// sidebar — running cumulative during the turn, final at
			// TurnComplete. Observe has already updated tap.last;
			// Peek reads it without resetting. Must precede Commit
			// (which resets state on TurnComplete).
			if ev.UsageMetadata != nil {
				peek := tap.Peek()
				te.Usage = &coretui.Usage{
					InputTokens:  peek.InputTokens,
					OutputTokens: peek.OutputTokens,
				}
			}
			if u, ok := tap.Commit(ev); ok {
				if a.deps.Tracker != nil && a.deps.Cfg != nil {
					billedModel, pricing := usage.ResolvePricingFor(u.ModelVersion, modelName, a.deps.Cfg)
					u.RequestedModel = modelName
					turn := a.deps.Tracker.AppendUsage(billedModel, u, pricing)
					te.CostUSD = turn.CostUSD
					te.Model = turn.Model
				}
			}
			if ev.Content != nil {
				for _, p := range ev.Content.Parts {
					if p.FunctionCall != nil {
						te.ToolCalls = append(te.ToolCalls, coretui.ToolCall{
							ID:   p.FunctionCall.ID,
							Name: p.FunctionCall.Name,
							Args: p.FunctionCall.Args,
						})
					}
					if p.FunctionResponse != nil {
						response, errStr := splitFunctionResponse(p.FunctionResponse)
						te.ToolResults = append(te.ToolResults, coretui.ToolResult{
							ID:       p.FunctionResponse.ID,
							Name:     p.FunctionResponse.Name,
							Response: response,
							Error:    errStr,
						})
					}
					if p.Text != "" {
						te.Text += p.Text
					}
				}
			}
			if !yield(te, nil) {
				return
			}
		}
	}
}

// Interrupt satisfies coretui.RemoteInterrupter (core-tui v0.15.0),
// wiring the operator's /interrupt slash to the in-process agent's
// per-turn cancel.
//
// It used to be spelled `Interrupt() bool` under a doc comment
// claiming it satisfied "coretui.Interruptible" — an interface that
// has never existed in any core-tui release (#803). Nothing checked
// the claim, so the method satisfied nothing and core-tui's type
// assertion declined in silence. This comment is not the contract —
// the compile guard in coretui_guards.go is, and it is what makes the
// sentence above safe to write.
//
// What this does and does not buy locally, stated plainly, because
// overstating it would repeat the mistake being fixed. core-tui only
// consults RemoteInterrupter when the local gate declines — see
// tui/slash_builtin.go, which checks `state == stateStreaming &&
// cancelTurn != nil` first and reaches the capability only after
// that fails. In this host the two move together (submitTurn sets
// both; finalizeTurn clears both) and coreAgentAdapter is not a
// LiveAgent, so locally this arm is reached at idle, or in the window
// where the TUI has finalized a turn that `inner` is still unwinding
// — Agent.Interrupt is deliberately repeatable there and reports
// true. The turn-stopping win is therefore small today; the change is
// worth making because a capability method that satisfies nothing is
// a defect regardless, and because core-tui#260's ESC cascade
// dispatches through RemoteInterrupter unconditionally, so local mode
// stays a no-op under it until this shape is right.
//
// Error semantics: `agent.Agent.Interrupt` returns true when a turn
// was in flight and got cancelled, false when the agent was idle. We
// map false to an error rather than nil because core-tui's contract
// reads nil as "the cancel landed" — it prints "remote turn
// cancelled" and calls endLiveStretch() — and we have no business
// claiming a cancel that did not happen. The cost is visible and
// accepted: at idle the operator now gets core-tui's "cancelling
// remote turn…" placeholder followed by a red RoleError row saying
// "no turn in flight", where before there was one plain system row
// with the same text. Two honest rows beat one row plus a lie, and
// the placeholder's remote-flavoured wording is core-tui's to fix.
//
// ctx is intentionally unused: the in-process cancel is a local
// function-pointer call with no I/O to bound, so there is nothing for
// core-tui's 5s deadline to guard. (Contrast coretuiremote.Adapter,
// which spends ctx on an HTTP round-trip to the daemon.) The
// parameter stays because the interface requires it.
//
// Cancel-only, no hold: the attach adapter asks the daemon for
// hold=true because a daemon has a wake loop that would restart the
// work. Here the re-drive path that would justify a hold is not
// armed — core-tui runs auto-continue off turnDoneMsg, while a
// cancelled turn lands on turnCancelledMsg and goes only to
// maybeDrainQueue, which starts prompts the operator typed
// themselves. Holding would add a pause state they then have to
// clear. Background subagents keep running either way, same as the
// attach adapter's stopSubagents=false.
func (a *coreAgentAdapter) Interrupt(_ context.Context) error {
	if a.inner.Interrupt() {
		return nil
	}
	return errors.New("no turn in flight")
}

// Inject satisfies coretui.InjectableAgent (R-CHAT-11). It is the
// operator typing while a turn streams, so the text is remembered as
// theirs for the auto-continue turn that will carry it (#1175).
func (a *coreAgentAdapter) Inject(message string) error {
	a.approverMu.Lock()
	if a.typedQueued == nil {
		a.typedQueued = make(map[string]int)
	}
	a.typedQueued[message]++
	a.approverMu.Unlock()
	if err := a.inner.Inject(message); err != nil {
		a.approverMu.Lock()
		a.forgetTyped(message)
		a.approverMu.Unlock()
		return err
	}
	return nil
}

// forgetTyped drops one record of message. Caller holds approverMu.
func (a *coreAgentAdapter) forgetTyped(message string) {
	if a.typedQueued[message] <= 1 {
		delete(a.typedQueued, message)
		return
	}
	a.typedQueued[message]--
}

// turnMetaFor resolves the per-turn metadata Run threads into
// a.inner.Run: the operator's task for the auto-mode approver (#1175
// decision 6), and for an auto-continue turn the prompt_id drained by
// DrainInbox (#943). core-tui says which turn that is on Run's context
// (coretui.TurnInputFrom, core-tui#359), so nothing here parses the
// prompt.
//
// An ordinary turn's task is TurnInput.Typed: the operator's text
// before core-tui inlined any @-referenced file, whose content is not
// their words and is exactly where an injection would sit. Its promptID
// is empty so Run uses its own drain or mints a fresh UUID.
//
// An auto-continue turn's prompt is the drained inbox batch, which
// holds whatever reached the inbox while the turn ran: the operator's
// own typing, but also a watcher's wake payload relayed over
// --attach-listen or an anonymous inject. So its task is only the
// drained texts this TUI's Inject queued, while its promptID is the
// drained batch's correlation handle from DrainInboxWithID. A pending
// drain that no auto-continue turn followed (core-tui skips the turn
// when the formatted batch is blank) is dropped, so neither the task
// nor the prompt_id can ever stand in for a later typed turn.
//
// A Run core-tui did not stamp has no task and no carried prompt_id:
// the approver then sends every call it would judge to a person.
func (a *coreAgentAdapter) turnMetaFor(ctx context.Context) (task, promptID string) {
	from := a.turnInput
	if from == nil {
		from = coretui.TurnInputFrom
	}
	in, ok := from(ctx)
	a.approverMu.Lock()
	defer a.approverMu.Unlock()
	pending, autoTask, autoPromptID := a.autoTurnPending, a.autoTurnTask, a.autoTurnPromptID
	a.autoTurnPending, a.autoTurnTask, a.autoTurnPromptID = false, "", ""
	switch {
	case !ok:
		return "", ""
	case in.AutoContinue:
		if !pending {
			return "", ""
		}
		return autoTask, autoPromptID
	default:
		return in.Typed, ""
	}
}

// DrainInbox + PendingInboxCount satisfy coretui.InboxDrainer
// (core-tui v0.6, issue #9). Combined with InjectableAgent (above)
// and MidTurnInjectionMode: AutoContinueFromInbox (in Options),
// core-tui drives the auto-continue loop end-to-end against our
// opaque ADK runner: operator types during streaming → Inject,
// turn ends → DrainInbox returns everything queued → core-tui
// formats it via AutoContinueFormatter and fires a synthetic
// follow-up turn with the ↻ marker.
//
// A non-empty drain arms turnMetaFor for the auto-continue turn that
// follows, with the drained texts this TUI's own Inject queued and the
// batch's correlation prompt_id (#943).
func (a *coreAgentAdapter) DrainInbox() []string {
	texts, promptID := a.inner.DrainInboxWithID()
	a.approverMu.Lock()
	defer a.approverMu.Unlock()
	var typed []string
	drained := false
	for _, t := range texts {
		if strings.TrimSpace(t) == "" {
			continue
		}
		drained = true
		if a.typedQueued[t] > 0 {
			a.forgetTyped(t)
			typed = append(typed, t)
		}
	}
	a.autoTurnPending, a.autoTurnTask, a.autoTurnPromptID = false, "", ""
	if drained {
		a.autoTurnPending = true
		a.autoTurnTask = strings.Join(typed, "\n\n")
		a.autoTurnPromptID = promptID
	}
	return texts
}

func (a *coreAgentAdapter) PendingInboxCount() int { return a.inner.PendingInboxCount() }

// WakeRequested satisfies coretui.WakeRequester (R-WAKE-1).
//
// This used to be `return a.inner.WakeRequested()` — the agent's own
// channel, handed straight to core-tui. That channel is buffered-1
// and delivers each value to exactly ONE receiver, and its other
// receiver is the driver: pkg/runner's loops, or the SleepScheduler
// the autonomous driver parks in. So a local wake either pierced the
// sleep or raised the toast, whichever side reached the channel
// first, never reliably both, and the loss was silent in each
// direction — a sleep that should have been interrupted just ran to
// term; a toast that should have appeared just didn't (#813). This
// hazard is the reason #802 fed the attach adapter from a `wake` SSE
// frame instead of subscribing.
//
// The fix is agent-side: *agent.Agent.SubscribeWake hands out an
// independent buffered-1, drop-on-full channel per subscriber and
// fans every wake out to all of them, so the toast and the driver no
// longer consume each other. That also puts this adapter on the same
// contract shape as internal/coretuiremote.Adapter, whose wakeCh has
// always been its own buffered-1 channel — same semantics, two feeds
// (in-process fan-out here, SSE frame there).
//
// Subscribed lazily and exactly once, then the SAME channel forever:
// core-tui re-invokes this after every wake to re-arm its listener
// (tui/agentcmd.go), so minting a subscription per call would leak
// one per wake.
//
// Lazy rather than eager because an adapter is not always a listener:
// SwitchModel returns one per `/model`, and core-tui asks it for a
// channel only if a wake actually arrives afterwards. launchTUIv2
// primes its own adapter's subscription eagerly, before the TUI
// starts, so a wake that lands in the window between session
// registration and core-tui's first re-arm is latched rather than
// missed. Each subscription taken here registers with the session's
// wakeReleases, which is what gives the SwitchModel successors a
// teardown path.
func (a *coreAgentAdapter) WakeRequested() <-chan struct{} {
	a.wakeOnce.Do(func() {
		a.wakeCh, a.wakeUnsub = a.inner.SubscribeWake()
		a.wakeRel.add(a.wakeUnsub)
	})
	return a.wakeCh
}

// closeWake ends the session's wake subscriptions: this adapter's, and
// every one taken by the adapters SwitchModel spawned from it (they
// share wakeRel). Called by launchTUIv2 on the way out; without it the
// agent's fan-out retains channels nobody reads for the rest of the
// process.
//
// The empty Do is the interlock, not a no-op: if a WakeRequested is
// in flight on another goroutine this blocks until it finishes (and
// then unsubscribes it), and if none ever ran it claims the once so a
// late call on THIS adapter can't subscribe after teardown. A late
// call on a successor adapter is caught by the group instead, which
// releases anything registered after closeAll. Idempotent — every
// unsubscribe func is itself once-guarded.
func (a *coreAgentAdapter) closeWake() {
	a.wakeOnce.Do(func() {})
	if a.wakeUnsub != nil {
		a.wakeUnsub()
	}
	a.wakeRel.closeAll()
}

// AvailableModels satisfies coretui.ModelSwapper. Returns the priced
// current-generation catalog (see availableModelIDs comment).
func (a *coreAgentAdapter) AvailableModels() []coretui.ModelInfo {
	ids := availableModelIDs()
	out := make([]coretui.ModelInfo, 0, len(ids))
	for _, id := range ids {
		out = append(out, coretui.ModelInfo{ID: id, Display: id})
	}
	return out
}

// SwitchModel satisfies coretui.ModelSwapper. Resolves the new
// model through the host's provider and rebuilds the agent with
// the same agent opts.
//
// Uses context.Background() for the Provider.Model call so an
// in-flight shutdown of the launch context doesn't poison the
// operator-initiated model swap. The new agent gets the same
// ctxBuild as the old one (used only by future SwitchModel calls
// — same lifetime semantics).
//
// Also propagates the reload / pricing closures so /reload + /
// pricing keep working after the swap (without this, every
// /model swap silently downgrades those slash commands to "not
// wired").
func (a *coreAgentAdapter) SwitchModel(modelID string) (coretui.Agent, error) {
	// A model the cost ceilings cannot price is refused here, the same
	// as at startup: switching to it would leave the ceilings counting
	// $0 for every call.
	if a.deps.CheckModelPricing != nil {
		if err := a.deps.CheckModelPricing(modelID, models.BackendOf(a.deps.Provider)); err != nil {
			return nil, err
		}
	}
	newLLM, err := a.deps.Provider.Model(context.Background(), modelID)
	if err != nil {
		return nil, err
	}
	newAgent, newAd, err := buildAttachedAgent(newLLM, a.deps.AgentOpts, a.deps.AdapterOpts, a.deps.AttachReg)
	if err != nil {
		return nil, err
	}
	return &coreAgentAdapter{
		inner:          newAgent,
		attachAd:       newAd,
		deps:           a.deps,
		ctxBuild:       a.ctxBuild,
		reload:         a.reload,
		refreshPricing: a.refreshPricing,
		setPricing:     a.setPricing,
		// Same release group as this adapter: core-tui re-arms its
		// wake listener against whatever is in m.opts.Agent, which
		// after the swap is the adapter below, so its subscription
		// needs to reach launchTUIv2's teardown too (#813).
		wakeRel: a.wakeRel,
		permAd:  a.advancePermAd(newAd),
	}, nil
}

// advancePermAd points the session's shared mode-chip target at the
// agent SwitchModel just built, and returns the shared pointer for the
// successor to carry.
func (a *coreAgentAdapter) advancePermAd(next *attachadapter.Adapter) *atomic.Pointer[attachadapter.Adapter] {
	if a.permAd != nil {
		a.permAd.Store(next)
	}
	return a.permAd
}

// SessionApprovals satisfies coretui.PermissionController. Maps the
// gate's ApprovalLog slice 1:1 into the core-tui shape.
func (a *coreAgentAdapter) SessionApprovals() []coretui.ApprovalLog {
	src := a.deps.Gate.Approvals()
	out := make([]coretui.ApprovalLog, 0, len(src))
	for _, ap := range src {
		out = append(out, coretui.ApprovalLog{
			Tool:     ap.Tool,
			Key:      ap.Key,
			Decision: ap.Decision.String(),
			// Empty here for the ordinary local case, and that is
			// the right answer rather than a missing one: the gate
			// records By only when the prompter could attribute the
			// answer (#830), and at a local terminal the answerer is
			// whoever is at the keyboard. core-tui renders an empty
			// By as no suffix at all.
			By: ap.By,
			// The approver model, when it allowed the call without a
			// person (#1175 decision 10).
			Approver: ap.Approver,
		})
	}
	return out
}

// AddAllowPatterns satisfies coretui.PermissionController.
// Updates the live gate AND (when AgentsDir is writable) persists
// the entries to .agents/config.json so they survive restart —
// mirrors launchTUI's existing behavior.
func (a *coreAgentAdapter) AddAllowPatterns(patterns []string) error {
	if err := a.deps.Gate.AddAllowPatterns(patterns); err != nil {
		return err
	}
	if a.deps.AgentsDir == "" {
		return nil
	}
	return config.AppendPermissionsAllow(a.deps.AgentsDir, patterns)
}

// AddDenyPatterns satisfies coretui.PermissionController.
// Symmetric persistence to AddAllowPatterns.
func (a *coreAgentAdapter) AddDenyPatterns(patterns []string) error {
	if err := a.deps.Gate.AddDenyPatterns(patterns); err != nil {
		return err
	}
	if a.deps.AgentsDir == "" {
		return nil
	}
	return config.AppendPermissionsDeny(a.deps.AgentsDir, patterns)
}

// AddBuiltinAllowExtra satisfies coretui.PermissionController.
// Resolves the bundle to its allow entries, extends the live gate,
// and persists the bundle name (not the resolved entries) to the
// config's builtin_allow_extras list — matches launchTUI's pattern
// so the same bundle re-resolves correctly on next startup.
func (a *coreAgentAdapter) AddBuiltinAllowExtra(bundleName string) error {
	entries, ok := permissions.Bundles[bundleName]
	if !ok {
		return fmt.Errorf("unknown bundle %q (want one of %v)", bundleName, permissions.KnownBundles())
	}
	if err := a.deps.Gate.AddAllowPatterns(entries); err != nil {
		return err
	}
	if a.deps.AgentsDir == "" {
		return nil
	}
	return config.AppendBuiltinAllowExtra(a.deps.AgentsDir, bundleName)
}

// Tools satisfies coretui.ToolLister. Routes through the agent's
// AttachTools accessor so the Source field reflects the agent's own
// classification (builtin / subagent / mcp / skill / other, #767). The
// GateState field is computed by AttachTools using the same gate the
// live calls consult, so /tools and the actual approval behavior stay
// consistent.
//
// The Server flattening mirrors internal/coretuiremote's adapter
// exactly: coretui.ToolInfo has one Source column, so an MCP tool
// shows its server there rather than the bare word "mcp". Keeping the
// two adapters identical is the point — the embedded TUI and a remote
// one attached to the same daemon must not render /tools differently.
func (a *coreAgentAdapter) Tools() []coretui.ToolInfo {
	raw := a.attachAd.AttachTools()
	out := make([]coretui.ToolInfo, 0, len(raw))
	for _, t := range raw {
		source := t.Source
		if t.Server != "" {
			source = t.Server
		}
		out = append(out, coretui.ToolInfo{
			Name:        t.Name,
			Description: t.Description,
			Source:      source,
			GateState:   t.GateState,
		})
	}
	return out
}

// Subagents is the roster half of coretui.SubagentReporter (R-SUB-1). Reads the
// BackgroundAgentManager's live handles and reports each one's
// real status (running / completed / failed / stopped) via
// BackgroundHandle.Status — the manager keeps terminal handles in
// the list until reaped, so the /subagents display reflects
// post-completion state instead of always reading "running."
//
// LastReport is the handle's live report (#1283) — latest alert or
// model message while running, the returned result once done — so the
// running-tasks bar has progress text. A run error still wins: it is
// the one thing an operator must see about a failed subagent.
//
// NextWakeAt / WakeDetail come from the handle's pending wake, set only
// while the subagent sleeps on schedule_next_turn; the bar then counts
// down to the wake instead of up from the start (core-tui v0.31.0).
func (a *coreAgentAdapter) Subagents() []coretui.SubagentInfo {
	mgr := background.ManagerOf(a.inner)
	if mgr == nil {
		return nil
	}
	return subagentInfos(mgr.List())
}

func subagentInfos(handles []*background.Handle) []coretui.SubagentInfo {
	out := make([]coretui.SubagentInfo, 0, len(handles))
	for _, h := range handles {
		entry := coretui.SubagentInfo{
			Name:       h.Name,
			Status:     h.Status().String(),
			StartedAt:  h.StartedAt,
			LastReport: h.LastReport(),
		}
		if errVal := h.Err(); errVal != nil {
			entry.LastReport = errVal.Error()
		}
		if wake, ok := h.PendingWake(); ok {
			entry.NextWakeAt = wake.WakeAt
			entry.WakeDetail = wake.Detail
		}
		out = append(out, entry)
	}
	return out
}

// SubagentEvents is the turn-log half of coretui.SubagentReporter
// (core-tui v0.18.0) — the `/subagents <name>` overlay and the live
// tail under a running sync subagent's tool row.
//
// The in-process TUI reads the event log directly; the remote adapter
// gets the same answer over
// GET /sessions/<sid>/agents/<name>/events. Both go through
// internal/subagentlog, because "which branch spellings does this name
// resolve to" is exactly the question the two must not answer
// differently (#694).
//
// A session started without --session-db has no log to read, so the
// capability reports every name as unknown rather than painting an
// empty turn list that looks like a subagent doing nothing.
func (a *coreAgentAdapter) SubagentEvents(ctx context.Context, name string, since int64) (coretui.SubagentEventPage, error) {
	if err := subagentlog.ValidateName(name); err != nil {
		return coretui.SubagentEventPage{}, err
	}
	elog := a.inner.EventLog()
	if elog == nil || elog.Stream == nil {
		return coretui.SubagentEventPage{}, fmt.Errorf(
			"this session has no event log; subagent turn history requires --session-db")
	}
	tree := subagentlog.Tree{
		AppName:   a.inner.AppName(),
		UserID:    a.inner.UserID(),
		SessionID: a.inner.SessionID(),
	}
	q := subagentlog.Resolve(ctx, elog.Stream, tree, name, a.subagentRoster())
	if !q.Known {
		return coretui.SubagentEventPage{}, &coretui.SubagentNotFoundError{
			Name:      name,
			Available: q.Available,
		}
	}
	page := subagentlog.Read(ctx, elog.Stream, tree, q, since, 0)
	out := coretui.SubagentEventPage{
		NextSince: page.NextSince,
		Truncated: page.Truncated,
		Events:    make([]coretui.SubagentEvent, 0, len(page.Events)),
	}
	for _, e := range page.Events {
		ev, ok := coretuievent.Subagent(e.Seq, e.Event)
		if !ok {
			continue
		}
		out.Events = append(out.Events, ev)
	}
	return out, nil
}

// subagentRoster collects the names this session knows about outside
// the log — live spawned instances, plus whatever the config declares
// as spawnable. Both only widen an answer: a name either list carries
// is real even before it has written a turn.
//
// Deliberately routed through the same two attach providers the HTTP
// handler consults rather than the background manager directly, so the
// two surfaces can't drift on which names count as real.
func (a *coreAgentAdapter) subagentRoster() subagentlog.Roster {
	var r subagentlog.Roster
	if a.attachAd == nil {
		return r
	}
	for _, ai := range a.attachAd.AttachAgents() {
		r.Instances = append(r.Instances, ai.Name)
	}
	for _, s := range a.attachAd.AttachSubagentCatalog() {
		r.Declared = append(r.Declared, s.Name)
	}
	return r
}

// invokeGuardrail implements /guardrail (#666).
//
//	/guardrail                             — state
//	/guardrail reset                       — clear whatever tripped
//	/guardrail reset cost_ceiling          — clear one
//	/guardrail reset +5                    — clear + add $5 of session budget
//	/guardrail reset cost_ceiling +5       — both
//
// Routed through the same attachadapter methods POST
// /guardrails/reset uses, so the local slash and the remote endpoint
// can't disagree about what a reset does — including the refusal when
// the reset would immediately re-trip.
func (a *coreAgentAdapter) invokeGuardrail(args string) coretui.SlashResult {
	if args == "" {
		return coretui.SlashResult{SystemMessage: attach.RenderGuardrails(a.attachAd.AttachGuardrails())}
	}
	fields := strings.Fields(args)
	if !strings.EqualFold(fields[0], "reset") {
		return coretui.SlashResult{SystemMessage: fmt.Sprintf(
			"/guardrail: unknown subcommand %q — usage: /guardrail [reset [watchdog|cost_ceiling|all] [+<usd>]]", fields[0])}
	}
	req := attach.GuardrailResetRequest{}
	for _, f := range fields[1:] {
		switch {
		case strings.HasPrefix(f, "+"):
			usd, err := strconv.ParseFloat(strings.TrimPrefix(f, "+"), 64)
			if err != nil || usd <= 0 {
				return coretui.SlashResult{SystemMessage: fmt.Sprintf(
					"/guardrail: %q is not a positive dollar amount — write it as +5 or +2.50", f)}
			}
			req.AdditionalBudgetUSD = usd
		case f == attach.GuardrailWatchdog, f == attach.GuardrailCostCeiling, f == attach.GuardrailAll:
			req.Guardrail = f
		default:
			return coretui.SlashResult{SystemMessage: fmt.Sprintf(
				"/guardrail reset: unknown argument %q — expected watchdog, cost_ceiling, all, or +<usd>", f)}
		}
	}
	resp, err := a.attachAd.AttachResetGuardrail(req)
	if err != nil {
		if errors.Is(err, attach.ErrGuardrailRetrip) {
			return coretui.SlashResult{SystemMessage: "/guardrail reset refused: " + err.Error()}
		}
		return coretui.SlashResult{SystemMessage: "/guardrail reset failed: " + err.Error()}
	}
	return coretui.SlashResult{SystemMessage: resp.Message + "\n" + attach.RenderGuardrails(resp.Guardrails)}
}

// invokeSubagentSpawn implements the singular /subagent command: spawn a
// configured subagent (declarative template or catalog spec) by name with a
// goal, fire-and-continue. With no args it lists the configured reference
// names; the plural /subagents lists live instances (#627).
func (a *coreAgentAdapter) invokeSubagentSpawn(ctx context.Context, args string) coretui.SlashResult {
	mgr := background.ManagerOf(a.inner)
	if mgr == nil {
		return coretui.SlashResult{SystemMessage: "/subagent unavailable: background sub-agents are disabled (relaunch without --no-background-agents)."}
	}
	names := mgr.ReferenceNames()
	trimmed := strings.TrimSpace(args)
	if trimmed == "" {
		if len(names) == 0 {
			return coretui.SlashResult{SystemMessage: "/subagent: no configured sub-agents. Add a subagents[] entry to your config to spawn one by name."}
		}
		return coretui.SlashResult{SystemMessage: formatSubagentCatalog(mgr.Catalog())}
	}
	name, goal, _ := strings.Cut(trimmed, " ")
	goal = strings.TrimSpace(goal)
	if goal == "" {
		return coretui.SlashResult{SystemMessage: fmt.Sprintf("/subagent %s: provide a goal — usage: /subagent <name> <goal>", name)}
	}
	h, err := mgr.SpawnRef(ctx, "", name, goal, background.RefOverrides{}, "")
	switch {
	case errors.Is(err, background.ErrUnknownSubagent):
		avail := "none configured"
		if len(names) > 0 {
			avail = strings.Join(names, ", ")
		}
		return coretui.SlashResult{SystemMessage: fmt.Sprintf("/subagent: no configured sub-agent named %q. Available: %s", name, avail)}
	case err != nil:
		return coretui.SlashResult{SystemMessage: "/subagent failed: " + err.Error()}
	default:
		return coretui.SlashResult{SystemMessage: fmt.Sprintf("Spawned sub-agent %q (branch %s), running in the background — its report will appear on a later turn; use /subagents to check status.", h.Name, h.Branch)}
	}
}

// summarizeToolSources renders a subagent's tool grant as a count with
// a per-source breakdown ("12 tools: 6 builtin, 5 mcp, 1 skill"), for
// the roster line. A roster is the wrong place for 12 tool names, but a
// bare count is the wrong answer too: "does this specialist reach MCP
// at all?" is the question the line has to settle, and only the
// breakdown settles it (#768).
func summarizeToolSources(tools []attach.ToolInfo) string {
	counts := map[string]int{}
	for _, t := range tools {
		src := t.Source
		if src == "" {
			src = attach.ToolSourceOther
		}
		counts[src]++
	}
	// Fixed order, so two subagents' lines are read against each other
	// rather than against whichever source happened to sort first.
	var parts []string
	for _, src := range []string{
		attach.ToolSourceBuiltin,
		attach.ToolSourceMCP,
		attach.ToolSourceSkill,
		attach.ToolSourceSubagent,
		attach.ToolSourceOther,
	} {
		if n := counts[src]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, src))
		}
	}
	return fmt.Sprintf("%d tools: %s", len(tools), strings.Join(parts, ", "))
}

// formatSubagentCatalog renders the configured-subagent roster (#627) for
// the /subagent no-args listing: one line per subagent with its model,
// content root, invocation modes, and tool grant (#768), so operators
// see what the daemon loaded (and can spawn) without grepping the boot
// log. Distinct from /subagents, which reports live instances.
func formatSubagentCatalog(cat []attach.SubagentCatalogInfo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d configured sub-agent(s) — spawn one with /subagent <name> <goal>:", len(cat))
	for _, e := range cat {
		attrs := make([]string, 0, 4)
		model := e.Model
		if model == "" {
			model = "inherit"
		}
		attrs = append(attrs, "model="+model)
		if e.Root != "" {
			attrs = append(attrs, "root="+e.Root)
		}
		if len(e.Modes) > 0 {
			attrs = append(attrs, strings.Join(e.Modes, "+"))
		}
		// "no tools" is said out loud rather than omitted: a specialist
		// with an empty grant looks identical to one whose grant simply
		// wasn't rendered, and the two mean opposite things.
		if len(e.Tools) > 0 {
			attrs = append(attrs, summarizeToolSources(e.Tools))
		} else {
			attrs = append(attrs, "no tools")
		}
		line := fmt.Sprintf("\n  • %s [%s]", e.Name, strings.Join(attrs, ", "))
		if e.Description != "" {
			line += " — " + e.Description
		}
		b.WriteString(line)
	}
	return b.String()
}

// Status satisfies coretui.StatusReporter. Wraps the agent's
// AttachStatus snapshot so the status surface reflects deferred /
// waiting / etc. state. Provider is sourced from the host config
// when known (auto-detect via the resolver leaves it as the empty
// string, in which case the chip is suppressed rather than showing
// a bogus tag).
func (a *coreAgentAdapter) Status() coretui.Status {
	s := a.attachAd.AttachStatus()
	provider := ""
	if a.deps.Cfg != nil {
		provider = a.deps.Cfg.Model.Provider
	}
	return coretui.Status{
		ModelName: a.inner.ModelName(),
		State:     s.State,
		Provider:  provider,
	}
}

// coreUsageBridge wraps *usage.Tracker so it satisfies
// coretui.UsageTracker. Per-turn + session totals + context-window
// fill (R-USE-1 / R-USE-2 / R-USE-3). ContextWindowSize/Used stay
// zero — core-agent's Tracker doesn't surface them today; a follow-
// up exposes ModelConfig context limits.
type coreUsageBridge struct{ inner *coreUsageInner }

// coreUsageInner is just usage.Tracker (avoids importing the
// usage package into the coretui_enabled file twice when other
// adapters grow).
type coreUsageInner = usage.Tracker

func (b *coreUsageBridge) SessionTotals() coretui.Usage {
	t := b.inner.Totals()
	return coretui.Usage{InputTokens: t.InputTokens, OutputTokens: t.OutputTokens}
}
func (b *coreUsageBridge) SessionCostUSD() float64 { return b.inner.Totals().CostUSD }
func (b *coreUsageBridge) LastTurn() (coretui.Usage, float64) {
	turn, ok := b.inner.Last()
	if !ok {
		return coretui.Usage{}, 0
	}
	return coretui.Usage{InputTokens: turn.InputTokens, OutputTokens: turn.OutputTokens}, turn.CostUSD
}

// ContextWindowSize / ContextWindowUsed delegate to usage.Tracker —
// the lookup table + per-turn approximation moved to substrate
// (usage/context_window.go) so agent-level callers (compaction
// trigger, micro-subagents) share the same accessor instead of
// re-deriving from the bridge.
func (b *coreUsageBridge) ContextWindowSize() int { return b.inner.ContextWindowSize() }
func (b *coreUsageBridge) ContextWindowUsed() int { return b.inner.ContextWindowUsed() }

func (b *coreUsageBridge) SessionTurns() int              { return b.inner.Totals().Turns }
func (b *coreUsageBridge) SessionDuration() time.Duration { return b.inner.Duration() }

// SlashCommands satisfies coretui.SlashProvider. Surfaces /btw,
// /subagent, /compact, and /done to the palette + /help. The
// context-management commands (/compact, /done) are gated on
// whether their respective machinery was wired — relaunching with
// --no-compact / --checkpoint=off removes them from /help and the
// palette so operators don't see commands that would only error
// out. Same gate the InvokeSlash handlers below use; the gate is
// surface-level only, the agent's HasCompactor / HasCheckpointer
// is the single source of truth.
func (a *coreAgentAdapter) SlashCommands() []coretui.SlashCommandSpec {
	cmds := []coretui.SlashCommandSpec{
		{
			Name:        "btw",
			Aliases:     []string{"by-the-way"},
			Description: "ask a side question (modal, no tool, doesn't land in history)",
		},
		{
			Name:        "subagent",
			Aliases:     []string{"sub"},
			Description: "spawn a configured background sub-agent by name: /subagent <name> <goal> (run /subagent with no args to list the configured roster — model, root, modes)",
		},
	}
	if a.inner.HasCompactor() {
		cmds = append(cmds, coretui.SlashCommandSpec{
			Name:        "compact",
			Aliases:     []string{"summarize"},
			Description: "summarize the conversation so far and slice prior events from future turns: /compact [focus]",
		})
	}
	if a.inner.HasCheckpointer() {
		cmds = append(cmds, coretui.SlashCommandSpec{
			Name:        "done",
			Aliases:     []string{"checkpoint"},
			Description: "write a task-boundary checkpoint and slice prior events from future turns: /done [note]",
		})
	}
	cmds = append(cmds, coretui.SlashCommandSpec{
		Name:        "context",
		Aliases:     []string{"boundaries"},
		Description: "show context-management activity for this session (compactions, checkpoints, subtask usage)",
	})
	cmds = append(cmds, coretui.SlashCommandSpec{
		Name:        "usage",
		Description: "show cache-hit attribution + per-turn cost breakdown (companion to /stats)",
	})
	// /guardrail is registered unconditionally — the whole point of
	// #666 is that an operator staring at "agent refuses new turns"
	// can find the recovery command without knowing in advance which
	// backstop is armed. With nothing armed it prints "running".
	cmds = append(cmds, coretui.SlashCommandSpec{
		Name:        "guardrail",
		Aliases:     []string{"guardrails"},
		Description: "show watchdog + cost-ceiling state; /guardrail reset [watchdog|cost_ceiling|all] [+<usd>] to clear a halt",
	})
	// /replan is registered unconditionally, and so is the replanner
	// behind it — the closure reports "no active plan to revoke" under
	// plan_mode off/advisory rather than 501-ing, since advisory still
	// produces artifacts worth archiving. The InvokeSlash case keeps a
	// friendly message for a host that wired no replanner at all,
	// which is a clearer operator experience than hiding the command
	// and surfacing "unknown command" when the recipe docs promise it.
	cmds = append(cmds, coretui.SlashCommandSpec{
		Name:        "replan",
		Description: "revoke the current plan; archive plan-N.md to plan-N-revoked.md; force the agent to record_plan again (plan-first mode only)",
	})
	return cmds
}

// InvokeSlash satisfies coretui.SlashProvider. /btw calls
// AskSideQuestion + surfaces the answer through a SideAnswer modal;
// /subagent parses flags and spawns through BackgroundManager;
// /compact runs Agent.Compact and reports the outcome inline.
func (a *coreAgentAdapter) InvokeSlash(ctx context.Context, name, args string) (coretui.SlashResult, error) {
	switch name {
	case "btw", "by-the-way":
		answer, err := a.inner.AskSideQuestion(ctx, args)
		if err != nil {
			// "The model said nothing" is an answer, not a failure —
			// same rule the attach handler applies for remote clients
			// (protocol 1.5.0). Rendering it as Err would put an error
			// modal in front of an operator whose question simply came
			// back empty, with no hint as to why.
			var empty *agent.SideQuestionEmptyError
			if errors.As(err, &empty) {
				text := attach.SideQueryResponse{Empty: true, Detail: empty.Detail}.AnswerText()
				return coretui.SlashResult{
					ModalAnswer: &coretui.SideAnswer{Question: args, Answer: text},
				}, nil
			}
			return coretui.SlashResult{
				ModalAnswer: &coretui.SideAnswer{Question: args, Err: err},
			}, nil
		}
		return coretui.SlashResult{
			ModalAnswer: &coretui.SideAnswer{Question: args, Answer: answer},
		}, nil
	case "subagent", "sub":
		// Singular /subagent = spawn a CONFIGURED subagent by name onto
		// the unified async surface (#626). Plural /subagents = list
		// live instances (Subagents()/#627). Operator-driven ad-hoc
		// personas are intentionally not offered here — the operator
		// curates specs in config; the command only references them.
		//
		// The spawn is fire-and-continue: SpawnRef launches the goroutine
		// and returns immediately, so this stays non-blocking in core-tui's
		// synchronous Update loop. The subagent's result arrives on a later
		// turn as a [Background reports] line.
		return a.invokeSubagentSpawn(ctx, args), nil
	case "done", "checkpoint":
		// Mirrors /compact's structure — Agent.Checkpoint runs the
		// same summarizer machinery; differences are the tag value
		// ("checkpoint" vs "summary") and the prompt's completion-
		// record framing.
		note := strings.TrimSpace(args)
		res, err := a.inner.Checkpoint(ctx, note)
		switch {
		case errors.Is(err, agent.ErrNoCheckpointer):
			return coretui.SlashResult{
				SystemMessage: "/done unavailable: this agent was constructed without WithCheckpointer. Relaunch with --checkpoint=operator (keeps /done, withholds the model's mark_task_done tool) or --checkpoint=model, or wire agent.WithCheckpointer(agent.NewDefaultCheckpointer()) on the agent.",
			}, nil
		case err != nil:
			return coretui.SlashResult{
				SystemMessage: "/done failed: " + err.Error(),
			}, nil
		case res.Skipped:
			return coretui.SlashResult{
				SystemMessage: "/done: nothing to checkpoint yet (empty session). Run at least one turn first.",
			}, nil
		default:
			noteFragment := ""
			if res.TaskNote != "" {
				noteFragment = " (note: " + res.TaskNote + ")"
			}
			return coretui.SlashResult{
				SystemMessage: fmt.Sprintf(
					"Checkpoint written%s. Summary captured (%d chars, %s). Prior task events will be sliced from the next turn's context; the full audit log is preserved in the session.",
					noteFragment, len(res.SummaryText), res.Duration.Round(0).String()),
			}, nil
		}
	case "context", "boundaries":
		// /context renders Agent.ContextStats — boundary counts,
		// total summary chars, subtask cost rollup. Companion to
		// /stats: /stats shows token totals + cost, /context shows
		// the SHAPE of the conversation (what's been compressed,
		// what came from subtasks).
		//
		// Parent input rate is passed through so the digest-savings
		// block can compute "saved ~$X" dollar figures at display
		// time (pricing catalog is layered — resolving here ensures
		// operator overrides + fresh refreshes both take effect
		// without recomputing per-record at accumulation time).
		var parentInputRate float64
		if a.deps.Cfg != nil {
			parentInputRate = usage.PriceFor(a.deps.Cfg.Model.Name, a.deps.Cfg).InputPerMTok
		}
		return coretui.SlashResult{
			SystemMessage: compose.RenderContextStats(a.inner.ContextStats(), parentInputRate),
		}, nil
	case "usage":
		// /usage projects the local agent's AttachUsage() through the
		// same formatter the remote adapter uses so operators see the
		// same block regardless of whether they're driving the TUI in
		// process or over a socket. /stats keeps the terse aggregate;
		// /usage carries the cache-hit attribution + per-turn history.
		return coretui.SlashResult{
			SystemMessage: attach.RenderUsage(a.attachAd.AttachUsage()),
		}, nil
	case "guardrail", "guardrails":
		// Bare /guardrail reads state; /guardrail reset [what] [+usd]
		// clears a halt. Same adapter methods the REST endpoints call,
		// so the local and remote surfaces can't drift.
		return a.invokeGuardrail(strings.TrimSpace(args)), nil
	case "compact", "summarize":
		// NOTE: core-tui v0.5 calls InvokeSlash synchronously from
		// its Update loop (see core-tui#10). The compactor's LLM call
		// will freeze the TUI for its duration — consistent with how
		// /btw behaves today; both get unfrozen when core-tui#10
		// ships an async dispatch path.
		focus := strings.TrimSpace(args)
		res, err := a.inner.Compact(ctx, focus)
		switch {
		case errors.Is(err, agent.ErrNoCompactor):
			return coretui.SlashResult{
				SystemMessage: "/compact unavailable: this agent was constructed without WithCompactor. Relaunch without --no-compact, or wire agent.WithCompactor(agent.NewDefaultCompactor()) on the agent.",
			}, nil
		case err != nil:
			return coretui.SlashResult{
				SystemMessage: "/compact failed: " + err.Error(),
			}, nil
		case res.Skipped:
			return coretui.SlashResult{
				SystemMessage: "/compact: nothing to summarize yet (empty session). Run at least one turn first.",
			}, nil
		default:
			return coretui.SlashResult{
				SystemMessage: fmt.Sprintf(
					"Compacted. Summary written (%d chars, %s). Prior events will be sliced from the next turn's context; the full audit log is preserved in the session.",
					len(res.SummaryText), res.Duration.Round(0).String()),
			}, nil
		}
	case "replan":
		// /replan revokes the latest plan + clears the gate's
		// planRecorded flag, forcing the model to call record_plan
		// again before any mutating tool succeeds. Available only
		// when plan-first gating is wired (the agent's
		// AttachReplan returns 501 / "capability not registered"
		// otherwise).
		resp, err := a.attachAd.AttachReplan(ctx, attach.ReplanRequest{Reason: strings.TrimSpace(args)})
		if err != nil {
			if errors.Is(err, attach.ErrCapabilityNotRegistered) {
				return coretui.SlashResult{
					SystemMessage: "/replan unavailable: this session has no replan capability registered.",
				}, nil
			}
			return coretui.SlashResult{SystemMessage: "/replan failed: " + err.Error()}, nil
		}
		msg := resp.Message
		if msg == "" {
			if resp.PlanWasActive {
				msg = "Plan revoked. The model must call record_plan again before any mutating tool will be allowed."
			} else {
				msg = "/replan: no active plan to revoke."
			}
		}
		return coretui.SlashResult{SystemMessage: msg}, nil
	}
	return coretui.SlashResult{}, fmt.Errorf("unknown slash: %s", name)
}

// InvokeSlashAsync satisfies coretui.AsyncSlashProvider (core-tui
// v0.6.3, issue #16 / our #55; v0.21.0 folded the former
// AsyncSlashProviderWithPreamble into the bare interface, so the
// preamble return is no longer an opt-in variant). The synchronous
// InvokeSlash above runs inside core-tui's Update loop and freezes
// the TUI for the duration of any slash that does network I/O
// (/btw, /compact, /subagent all take 1-10s on a real model). The
// async variant runs the same work in a goroutine and posts the
// result on a channel core-tui selects on — TUI stays responsive
// throughout.
//
// The preamble (first return value) is appended to chat as a
// RoleSystem row at dispatch time, BEFORE the result channel is
// drained. Empty preamble = no row (back to bare-async behavior).
// The bottom-bar toast (▸ /<name> running…) fires regardless;
// the preamble is the in-chat reinforcement for slashes whose
// wall-clock is long enough that the toast alone is easy to miss
// (~5s+). Per-command wording in preambleFor below.
//
// Buffered channel of size 1 so the goroutine can send-and-exit
// cleanly even if core-tui's receiver hasn't started yet (it does
// start promptly, but defense against future scheduling changes).
func (a *coreAgentAdapter) InvokeSlashAsync(ctx context.Context, name, args string) (string, <-chan coretui.SlashResultOrErr) {
	preamble := preambleFor(name, args)
	ch := make(chan coretui.SlashResultOrErr, 1)
	go func() {
		defer close(ch)
		res, err := a.InvokeSlash(ctx, name, args)
		ch <- coretui.SlashResultOrErr{Res: res, Err: err}
	}()
	return preamble, ch
}

// preambleFor returns the chat-visible "this is running" row for
// async slashes whose wall-clock makes the bottom toast easy to
// miss. Returning "" skips the row entirely — that's the right
// answer for fast slashes (/context, /stats — though those go
// through the sync path) and for slashes we haven't classified
// yet. New long-running slashes should add a case here when they
// land.
//
// Wording rule: present tense ("Capturing…", "Summarizing…"),
// echo the operator's arg when it would be useful to confirm the
// command was parsed correctly (the /done note, the /compact
// focus). The completion message — the SystemMessage in the slash
// handler's return — lands BELOW this row when the work finishes,
// so the two together read as "started X / finished X with Y."
func preambleFor(name, args string) string {
	args = strings.TrimSpace(args)
	switch name {
	case "done", "checkpoint":
		if args == "" {
			return "Capturing checkpoint summary…"
		}
		return "Capturing checkpoint summary (note: " + args + ")…"
	case "compact", "summarize":
		if args == "" {
			return "Summarizing session for context compaction…"
		}
		return "Summarizing session for context compaction (focus: " + args + ")…"
	case "btw", "by-the-way":
		// /btw runs AskSideQuestion — one tool-less LLM call, 1-5s
		// on a real model. The result lands in a modal so the
		// SystemMessage path isn't used; the preamble is the only
		// in-chat feedback the operator gets that the side
		// question is in flight.
		if args == "" {
			return "Asking the model a side question…"
		}
		return "Asking the model: " + args
	default:
		return ""
	}
}

// gatePrompterBridge adapts a core-tui PermissionPrompter so it
// satisfies permissions.Prompter (the gate's expected interface).
// Translates PromptKind / Decision values across the two enum
// vocabularies.
//
// It also implements permissions.AttributingPrompter, which is the
// only door the gate has for a deny's reason (#1165). Through it the
// bridge asks core-tui with AskApprovalDetailed when the inner prompter
// has that method, so the prompt offers the "r" deny-with-reason step
// and the operator's words reach the model in the refused call's
// result. By stays empty: a local terminal has one operator and no
// identity to attribute.
type gatePrompterBridge struct {
	inner coretui.PermissionPrompter
}

// detailedPermissionPrompter is the part of *coretui.Prompter that
// PermissionPrompter doesn't carry (core-tui v0.28.0). A local
// interface rather than the concrete type so a test can stand in for
// the prompter, and so an inner prompter without the method falls back
// to plain AskApproval, where the prompt never offers "r" and there is
// no reason to lose.
type detailedPermissionPrompter interface {
	AskApprovalDetailed(ctx context.Context, req coretui.PermissionRequest) (coretui.PermissionOutcome, error)
}

var (
	_ permissions.AttributingPrompter = (*gatePrompterBridge)(nil)
	// launchTUIv2 wires a *coretui.Prompter as inner; if it ever stopped
	// having the method the "r" step would vanish without a build error.
	_ detailedPermissionPrompter = (*coretui.Prompter)(nil)
)

// AskApproval implements permissions.Prompter. The gate always calls
// AskApprovalAttributed instead (it type-asserts for it), so this is
// the path for a caller that holds the bridge as a plain Prompter.
func (g *gatePrompterBridge) AskApproval(ctx context.Context, req permissions.PromptRequest) (permissions.Decision, error) {
	a, err := g.AskApprovalAttributed(ctx, req)
	return a.Decision, err
}

// AskApprovalAttributed implements permissions.AttributingPrompter by
// delegating to the core-tui prompter after translating the request
// shape. The decision maps exactly as it always did; the operator's
// reason rides along only on a deny, which is the only decision core-tui
// sets it on and the only one the gate reads it from.
func (g *gatePrompterBridge) AskApprovalAttributed(ctx context.Context, req permissions.PromptRequest) (permissions.Approval, error) {
	cReq := coretui.PermissionRequest{
		Kind:        translateKind(req.Kind),
		ToolName:    req.ToolName,
		Detail:      permissions.FormatBashPromptDetail(req.Detail, req.Verb, req.ApproverModel != ""),
		DetailKind:  translateDetailKind(req.Kind),
		Verb:        req.Verb,
		Source:      req.Source,
		PersistTool: req.PersistTool,
		PersistKey:  req.PersistKey,
		Escalation:  escalationFor(req),
	}
	var out coretui.PermissionOutcome
	var err error
	if dp, ok := g.inner.(detailedPermissionPrompter); ok {
		out, err = dp.AskApprovalDetailed(ctx, cReq)
	} else {
		out.Decision, err = g.inner.AskApproval(ctx, cReq)
	}
	if err != nil {
		return permissions.Approval{Decision: permissions.DecisionDeny}, err
	}
	a := permissions.Approval{Decision: translateDecision(out.Decision)}
	if a.Decision == permissions.DecisionDeny {
		a.Reason = out.Reason
	}
	return a, nil
}

// translateKind maps permissions.PromptKind → coretui.PermissionKind.
// Four-to-four mapping with PathScope folded into Edit (both are
// file-access events from the operator's perspective).
func translateKind(k permissions.PromptKind) coretui.PermissionKind {
	switch k {
	case permissions.PromptKindBash:
		return coretui.PermissionKindBash
	case permissions.PromptKindFileWrite, permissions.PromptKindPathScope, permissions.PromptKindControlPlaneWrite:
		return coretui.PermissionKindEdit
	default:
		return coretui.PermissionKindOther
	}
}

// translateDetailKind picks the right Glamour code-fence language
// tag for the modal body based on the request Kind. The host has
// already rendered req.Detail; this is just the styling hint.
func translateDetailKind(k permissions.PromptKind) coretui.DetailKind {
	switch k {
	case permissions.PromptKindBash:
		return coretui.DetailShell
	case permissions.PromptKindFileWrite:
		return coretui.DetailDiff
	default:
		return coretui.DetailPlain
	}
}

// translateDecision maps coretui.PermissionDecision → permissions.Decision.
// One-to-one because the spec for both adopted the same R-PERM-2
// vocabulary.
func translateDecision(d coretui.PermissionDecision) permissions.Decision {
	switch d {
	case coretui.DecisionAllowOnce:
		return permissions.DecisionAllowOnce
	case coretui.DecisionAllowSession:
		return permissions.DecisionAllowSession
	case coretui.DecisionAllowSessionVerb:
		return permissions.DecisionAllowSessionVerb
	case coretui.DecisionAllowSessionTool:
		return permissions.DecisionAllowSessionTool
	case coretui.DecisionAllowAlways:
		return permissions.DecisionAllowAlways
	default:
		return permissions.DecisionDeny
	}
}

// localChipCycle is the Shift+Tab order for the local chip: ask, auto,
// acceptEdits, plan, yolo when this session can enter auto, else nil
// (core-tui's default four). A mode the chip's Set refuses rolls the
// chip back and the next keystroke tries it again, so offering auto to
// a session with no approver or no approval_timeout would trap the
// operator in front of it (#1175).
func localChipCycle(g *permissions.Gate) []coretui.PermissionMode {
	if g.AutoSelectable() != nil {
		return nil
	}
	return []coretui.PermissionMode{
		coretui.PermissionModeDefault, coretui.PermissionModeAuto,
		coretui.PermissionModeAcceptEdits, coretui.PermissionModePlan, coretui.PermissionModeBypass,
	}
}

// escalationFor is the core-tui escalation for a prompt ModeAuto's
// approver passed on, or nil for an ordinary prompt (#1175 decision
// 11): core-tui then offers only once and deny, and quotes the reason
// as the approver's words.
func escalationFor(req permissions.PromptRequest) *coretui.PermissionEscalation {
	if req.ApproverModel == "" {
		return nil
	}
	return &coretui.PermissionEscalation{Approver: req.ApproverModel, Reason: req.ApproverReason}
}

// translateMode / translateModeBack bridge the gate's Mode values
// and core-tui's PermissionMode enum: default / auto / acceptEdits /
// plan / bypass on the chip, ask / auto / acceptEdits / plan / yolo on
// the gate.
//
// permissions.ModeAllow (config-side "auto-allow if in allowlist
// else fail") has no chip equivalent and is intentionally collapsed
// to default-on-the-chip; cycling out of default lands on
// acceptEdits / plan / bypass rather than re-entering ModeAllow.
// Operators who want ModeAllow set it via .agents/config.json.
func translateMode(m permissions.Mode) coretui.PermissionMode {
	switch m {
	case permissions.ModeAuto:
		// Its own chip (#1175 decision 13). The default arm below would
		// show "ask" while a model approves calls.
		return coretui.PermissionModeAuto
	case permissions.ModeAcceptEdits:
		return coretui.PermissionModeAcceptEdits
	case permissions.ModePlan:
		return coretui.PermissionModePlan
	case permissions.ModeYolo:
		return coretui.PermissionModeBypass
	default:
		return coretui.PermissionModeDefault
	}
}

func translateModeBack(m coretui.PermissionMode) permissions.Mode {
	switch m {
	case coretui.PermissionModeAuto:
		return permissions.ModeAuto
	case coretui.PermissionModeAcceptEdits:
		return permissions.ModeAcceptEdits
	case coretui.PermissionModePlan:
		return permissions.ModePlan
	case coretui.PermissionModeBypass:
		return permissions.ModeYolo
	default:
		return permissions.ModeAsk
	}
}

// coreMCPElicitor wraps a coretui.Elicitor as an mcp.ElicitorFn so
// the MCP servers can route their elicit requests through the
// shared core-tui modal. Translates between the MCP SDK's JSON-
// schema-shaped request and core-tui's flat field list.
type coreMCPElicitor struct {
	inner coretui.Elicitor
}

// elicit implements mcp.ElicitorFn.
func (c *coreMCPElicitor) elicit(ctx context.Context, serverName string, req *mcpsdk.ElicitRequest) (*mcpsdk.ElicitResult, error) {
	params := req.Params
	if params == nil {
		return &mcpsdk.ElicitResult{Action: "decline"}, nil
	}
	cReq, ok := translateMCPSchemaToElicitRequest(params)
	if !ok {
		return &mcpsdk.ElicitResult{Action: "decline"}, nil
	}
	result, err := c.inner.Elicit(ctx, serverName, cReq)
	if err != nil {
		// core-tui v0.21.0 split "I could not draw this" out of the
		// Action enum and into the error return: an unrenderable
		// request now comes back as ErrElicitUnsupported paired with
		// a placeholder ElicitActionCancel, where v0.20.0 reported a
		// plain ElicitActionDecline and a nil error.
		//
		// Forwarding that as an error would turn what used to be a
		// clean protocol answer into a JSON-RPC failure on the
		// calling server's goroutine. MCP already has a word for
		// "nobody is going to fill this in" — decline — and it is
		// what DeclineHandler (pkg/mcp/elicitation.go) returns for
		// the neighbouring case of no interactive UI at all. A form
		// this TUI cannot draw is the same answer arrived at later,
		// so it gets the same wire value and the operator gets
		// core-tui's transcript row explaining which part was
		// undrawable.
		//
		// Every other error — a cancelled context above all — still
		// propagates, because those really are failures to carry the
		// request out rather than answers to it.
		if errors.Is(err, coretui.ErrElicitUnsupported) {
			return &mcpsdk.ElicitResult{Action: "decline"}, nil
		}
		return &mcpsdk.ElicitResult{Action: "cancel"}, err
	}
	out := &mcpsdk.ElicitResult{
		Action: translateElicitAction(result.Action),
	}
	if result.Action == coretui.ElicitActionSubmit {
		out.Content = result.Values
	}
	return out, nil
}

// translateMCPSchemaToElicitRequest flattens the SDK's JSON schema
// into core-tui's []ElicitField. Supports primitive types
// (string/number/integer/boolean) + enums; nested objects are
// declined (R-ELIC-3 — the second-return-false path drops the
// request server-side instead of opening a broken modal).
func translateMCPSchemaToElicitRequest(p *mcpsdk.ElicitParams) (coretui.ElicitRequest, bool) {
	out := coretui.ElicitRequest{
		Mode:        coretui.ElicitFormMode,
		Title:       p.Message,
		Description: p.Message,
	}
	schema, ok := p.RequestedSchema.(map[string]any)
	if !ok {
		return out, false
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return out, false
	}
	requiredSet := map[string]bool{}
	// MCP SDK may unmarshal `required` as either []any (when the
	// schema came in as raw JSON) or []string (when it was decoded
	// through a typed struct). Accept both so a SDK-shape change
	// can't silently drop the required-field annotations.
	switch req := schema["required"].(type) {
	case []any:
		for _, r := range req {
			if s, ok := r.(string); ok {
				requiredSet[s] = true
			}
		}
	case []string:
		for _, s := range req {
			requiredSet[s] = true
		}
	}
	// Sort the property names so the rendered form has a stable
	// field order across calls — iterating `props` directly would
	// shuffle the modal between runs of the same elicit (Go map
	// iteration is randomized).
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		propMap, ok := props[name].(map[string]any)
		if !ok {
			return out, false
		}
		typeName, _ := propMap["type"].(string)
		field := coretui.ElicitField{
			Name:        name,
			Description: stringOf(propMap, "description"),
			Required:    requiredSet[name],
		}
		switch typeName {
		case "string":
			if enum, ok := propMap["enum"].([]any); ok {
				field.Type = coretui.ElicitFieldEnum
				for _, e := range enum {
					if s, ok := e.(string); ok {
						field.EnumChoices = append(field.EnumChoices, s)
					}
				}
			} else {
				field.Type = coretui.ElicitFieldString
			}
		case "number":
			field.Type = coretui.ElicitFieldNumber
		case "integer":
			field.Type = coretui.ElicitFieldInteger
		case "boolean":
			field.Type = coretui.ElicitFieldBoolean
		default:
			return out, false // unsupported type
		}
		if d, ok := propMap["default"]; ok {
			field.Default = d
		}
		out.Fields = append(out.Fields, field)
	}
	return out, true
}

// stringOf is a tiny helper for pulling optional string fields out
// of a schema map — returns "" when missing or non-string.
func stringOf(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

// translateElicitAction maps core-tui's ElicitAction back to the
// MCP SDK's stringy action vocabulary.
func translateElicitAction(a coretui.ElicitAction) string {
	switch a {
	case coretui.ElicitActionSubmit:
		return "accept"
	case coretui.ElicitActionDecline:
		return "decline"
	default:
		return "cancel"
	}
}

// splitFunctionResponse separates the structured success response
// from a possible error string carried in a genai.FunctionResponse.
// The ADK convention (per google.golang.org/adk base_flow.go) is to
// place tool errors under the reserved "error" key inside Response;
// successful calls put whatever shape the tool returned into the
// same map. Splitting at the adapter boundary keeps the TUI's
// rendering path uniform — it only ever needs to check Error.
//
// Returns the response map unchanged plus the extracted error
// string when "error" is present and string-typed. Nil resp /
// nil Response yields (nil, "").
func splitFunctionResponse(resp *genai.FunctionResponse) (map[string]any, string) {
	if resp == nil || resp.Response == nil {
		return nil, ""
	}
	if v, ok := resp.Response["error"]; ok {
		switch e := v.(type) {
		case string:
			return resp.Response, e
		case error:
			return resp.Response, e.Error()
		}
	}
	return resp.Response, ""
}

// uiThemeToCoreTui maps cfg.UI.Theme to coretui.Options.ForceTheme.
// ForceTheme is the OSC-11 override knob — it only accepts the
// reserved buckets ("", "dark", "light"). Named themes (gopher,
// google, ...) flow through uiInitialThemeName → InitialThemeName
// instead, NOT through this field.
func uiThemeToCoreTui(cfg *config.Config) string {
	if cfg == nil {
		return coretui.ThemeAuto
	}
	switch cfg.UI.Theme {
	case config.ThemeDark:
		return coretui.ThemeDark
	case config.ThemeLight:
		return coretui.ThemeLight
	default:
		return coretui.ThemeAuto
	}
}

// uiInitialThemeName returns the named-theme seed for
// coretui.Options.InitialThemeName so a previously-persisted
// /theme pick survives across launches. Empty for the reserved
// buckets ("", "auto", "dark", "light") — those go through
// ForceTheme. Empty for nil cfg.
func uiInitialThemeName(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	switch cfg.UI.Theme {
	case "", config.ThemeAuto, config.ThemeDark, config.ThemeLight:
		return ""
	default:
		return cfg.UI.Theme
	}
}

// uiMouseToCoreTui surfaces cfg.UI.Mouse (a *bool — unset means
// "default on") as the *bool coretui.Options expects. Returning
// nil when the operator hasn't set the field preserves core-tui's
// default-enabled behavior; an explicit false threads the
// opt-out through to View()'s MouseMode selection.
func uiMouseToCoreTui(cfg *config.Config) *bool {
	if cfg == nil || cfg.UI.Mouse == nil {
		return nil
	}
	v := *cfg.UI.Mouse
	return &v
}

// uiPermissionLayoutToCoreTui maps cfg.UI.PermissionLayout to
// coretui.Options.PermissionLayout. Overlay unless the operator
// explicitly chose inline; a nil cfg (headless test paths) gets the
// same overlay default a config without the key gets.
func uiPermissionLayoutToCoreTui(cfg *config.Config) coretui.PermissionLayout {
	if cfg != nil && cfg.UI.EffectivePermissionLayout() == config.PermissionLayoutInline {
		return coretui.PermissionInline
	}
	return coretui.PermissionOverlay
}

// coreTuiPermissionLayoutName is the inverse of
// uiPermissionLayoutToCoreTui: the ui.permission_layout value for a
// core-tui layout. Anything that isn't PermissionOverlay renders
// inline in core-tui, so it is persisted that way too.
func coreTuiPermissionLayoutName(l coretui.PermissionLayout) string {
	if l == coretui.PermissionOverlay {
		return config.PermissionLayoutOverlay
	}
	return config.PermissionLayoutInline
}

// persistPermissionLayoutFunc returns the Options.PersistPermissionLayout
// hook: it writes the /permissions layout switch to ui.permission_layout
// through config.PersistPermissionLayout, the same Mutate/Save path
// /mouse uses. With no agents dir there is nowhere to write, so the
// switch stays session-local and the hook reports success.
func persistPermissionLayoutFunc(agentsDir string) func(coretui.PermissionLayout) error {
	return func(l coretui.PermissionLayout) error {
		if agentsDir == "" {
			return nil
		}
		return config.PersistPermissionLayout(agentsDir, coreTuiPermissionLayoutName(l))
	}
}

// agentDisplayName returns cfg.Agent.DisplayName as the operator
// label for the status-line banner. Nil cfg / empty DisplayName
// yields "" — core-tui's Branding.AgentIdentity treats empty as
// "skip the identity segment" so the banner stays as the bare
// wordmark + model. Defensive against nil cfg so headless test
// paths don't panic.
func agentDisplayName(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return cfg.Agent.DisplayName
}
