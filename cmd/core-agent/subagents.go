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

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	adkmodel "google.golang.org/adk/v2/model"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/agent/background"
	"github.com/go-steer/core-agent/v3/pkg/attach"
	"github.com/go-steer/core-agent/v3/pkg/compose"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/instruction"
	"github.com/go-steer/core-agent/v3/pkg/mcp"
	"github.com/go-steer/core-agent/v3/pkg/memory"
	"github.com/go-steer/core-agent/v3/pkg/models"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/skills"
	"github.com/go-steer/core-agent/v3/pkg/tools"
)

// defaultSyncWaitTimeout caps how long a synchronous spawn (spawn_agent
// {wait: true}, #626/D5) holds the parent turn open before the tool returns
// a partial/timeout result. Tighter than the async fire-and-continue
// wall-clock budget: a slow subagent shouldn't hang the parent turn, and its
// result is still delivered later by push.
//
// It is a default and no longer a ceiling: --subagent-sync-wait and
// tools.spawn_agent.sync_wait_timeout both override it (#692). Five
// minutes covers typical subagent latencies, and a deep cluster
// diagnostic against a remote API is not typical.
const defaultSyncWaitTimeout = 5 * time.Minute

// subagentOpts carries the subagent-tuning flags into run(), following
// guardrailOpts/toolProfileOpts (#685).
type subagentOpts struct {
	// syncWait is --subagent-sync-wait as the operator typed it;
	// empty == unset, which lets config then the built-in default
	// decide. Kept as the raw string so the parse error can name the
	// flag that carried the bad value.
	syncWait string
	// memory carries the --memory-* and --agent-engine CLI flags (#948).
	memory memoryFlags
}

// resolveSyncWaitTimeout picks the synchronous-spawn cap from, in
// order: the --subagent-sync-wait flag, tools.spawn_agent.sync_wait_timeout,
// then defaultSyncWaitTimeout. Flag beats config, as everywhere else.
//
// An explicit "0s" is honored as "no cap" rather than promoted back to
// the default: background.WithSyncWaitTimeout(0) means wait until the
// subagent finishes on its own budget, and silently overriding that
// would leave an operator with no way to express it. Negative durations
// are rejected — there is nothing they could sensibly mean, and
// time.Duration would carry one straight into an already-expired
// context.
func resolveSyncWaitTimeout(flagVal string, cfg *config.Config) (time.Duration, error) {
	raw, source := flagVal, "--subagent-sync-wait"
	if raw == "" && cfg != nil {
		raw, source = cfg.Tools.SpawnAgent.SyncWaitTimeout, "tools.spawn_agent.sync_wait_timeout"
	}
	if strings.TrimSpace(raw) == "" {
		return defaultSyncWaitTimeout, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("parse %s=%q: %w", source, raw, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("%s=%q: must be >= 0 (0 = no cap, omit the field for the %s default)", source, raw, defaultSyncWaitTimeout)
	}
	return d, nil
}

// sessionBackgroundRecipe captures everything the daemon knows about
// background subagents at startup, so each multi-session session can
// stand up its OWN background.Manager from it (#637). The zero value is
// inert: factory() returns nil, and compose then wires no manager at
// all — which is exactly what --no-background-agents should produce.
//
// It lives here rather than in pkg/compose so compose keeps no
// dependency on pkg/agent/background: the daemon already owns the
// provider, the small-model id, the ad-hoc policy and the resolved
// declarative templates, and hands compose one closure.
type sessionBackgroundRecipe struct {
	provider     models.Provider
	smallModelID string
	// spawnPricing is the daemon's unpriced-model check for spawns
	// (background.WithSpawnPricingCheck); a per-session manager must
	// refuse what the daemon's own would.
	spawnPricing func(background.SpawnPricing) error
	allowAdhoc   bool
	syncWait     time.Duration
	// parallelWrites is safety.parallel_subagent_writes, carried here
	// because a per-session manager is built from this recipe and would
	// otherwise silently fall back to the default instead of honoring
	// the operator's setting (#653).
	parallelWrites      string
	finalReport         bool
	softBudgetThreshold float64
	// spawnToolNames are the DAEMON-bound spawn tools baked into the
	// shared builtin list. They must be stripped from every session's
	// surface and replaced with session-bound ones, or the session's
	// spawns would run on the daemon manager (daemon-wide gate, wrong
	// parent, cross-tenant alert channel).
	spawnToolNames map[string]struct{}
	// templates are the declarative subagents, pre-resolved once at
	// startup. Safe to share across managers: each spawn builds a fresh
	// LLM from the template's ModelFactory, and toolsets are stateless
	// process-lifetime handles.
	//
	// Sharing is safe for the GATE too, which is the part that reads
	// wrong (#825 was filed on exactly this comment). These tools closed
	// over the daemon's template gate at startup and nothing rebinds
	// them — but a tool's gate is only where the check STARTS. Every
	// Gate.Check* entry point begins with resolveSessionGate(ctx), and
	// agent.Run stamps the per-session sub-gate onto the turn context;
	// Spawn carries it into the subagent's goroutine with
	// context.WithoutCancel, which drops cancellation and keeps values.
	// So a tenant's declarative subagent asks that tenant's sub-gate for
	// its mode, approvals, prompter and plan-first state, exactly as its
	// ad-hoc and catalog siblings do. Pinned by the regression tests in
	// pkg/agent/background/session_gate_test.go — which reproduce all
	// four of #825's predicted symptoms the moment that chain is cut.
	templates []background.SubagentTemplate
	// undigestedCatalog pairs each daemon digest-wrapped built-in survey
	// tool with its pre-digest counterpart so per-session background
	// managers hand ad-hoc spawns undigested survey tools (matching the
	// single-session daemon manager, whose catalog was snapshotted before
	// tools.NewDigester ran) without clobbering SessionCustomizer tools
	// (#1604).
	undigestedCatalog []undigestedToolPair
	// live tracks the managers currently handed out, so daemon shutdown
	// can drain them alongside the daemon's own.
	live *sessionManagerSet
}

// undigestedToolPair maps one digest-wrapped built-in tool instance back to
// its pre-digest counterpart. Matching by exact comparable tool identity keeps
// SessionCustomizer-replaced tools of the same name intact.
type undigestedToolPair struct {
	digested adktool.Tool
	raw      adktool.Tool
}

func buildUndigestedToolPairs(digested, undigested []adktool.Tool) []undigestedToolPair {
	n := min(len(digested), len(undigested))
	var pairs []undigestedToolPair
	for i := 0; i < n; i++ {
		d, raw := digested[i], undigested[i]
		if d == nil || raw == nil {
			continue
		}
		if !reflect.TypeOf(d).Comparable() {
			continue
		}
		if reflect.TypeOf(raw).Comparable() && d == raw {
			continue
		}
		pairs = append(pairs, undigestedToolPair{digested: d, raw: raw})
	}
	return pairs
}

func undigestCatalog(base []adktool.Tool, pairs []undigestedToolPair) []adktool.Tool {
	if len(base) == 0 || len(pairs) == 0 {
		return base
	}
	out := make([]adktool.Tool, len(base))
	for i, t := range base {
		out[i] = t
		if t == nil {
			continue
		}
		for _, p := range pairs {
			// p.digested is guaranteed comparable by buildUndigestedToolPairs,
			// so Go interface equality cannot panic even if t's dynamic type is
			// uncomparable (different dynamic types compare false).
			if t == p.digested {
				out[i] = p.raw
				break
			}
		}
	}
	return out
}

// sessionManagerSet tracks the live per-session managers so daemon
// shutdown drains them the way it drains the daemon's own: cancel every
// subagent, wait out the bounded window, log the stragglers. Without it
// a SIGTERM would tear in-flight session subagents down mid-tool-call —
// their goroutines run under context.WithoutCancel, so only a Close
// reaches them, and a session's Close is otherwise wired to eviction
// alone. Entries are removed on eviction so a long-lived daemon's set
// tracks live sessions, not every session it ever created.
type sessionManagerSet struct {
	mu   sync.Mutex
	live map[*background.Manager]struct{}
}

func newSessionManagerSet() *sessionManagerSet {
	return &sessionManagerSet{live: make(map[*background.Manager]struct{})}
}

func (s *sessionManagerSet) add(m *background.Manager) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.live[m] = struct{}{}
}

// len reports how many managers are currently tracked.
func (s *sessionManagerSet) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.live)
}

func (s *sessionManagerSet) remove(m *background.Manager) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.live, m)
}

// closeAll drains every live manager concurrently, so total shutdown
// latency stays one Close window rather than one per session. Close is
// idempotent, so racing with an eviction that is closing the same
// manager is safe.
func (s *sessionManagerSet) closeAll() {
	s.mu.Lock()
	mgrs := make([]*background.Manager, 0, len(s.live))
	for m := range s.live {
		mgrs = append(mgrs, m)
	}
	clear(s.live)
	s.mu.Unlock()

	var wg sync.WaitGroup
	for _, m := range mgrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := m.Close(); err != nil {
				fmt.Fprintf(os.Stderr, "core-agent: shutdown: session subagents: %v\n", err)
			}
		}()
	}
	wg.Wait()
}

// factory adapts the recipe into the compose seam. Returns nil when the
// daemon has no provider for background work, which leaves the
// pre-#637 behavior in place.
func (r sessionBackgroundRecipe) factory() compose.SessionBackgroundFactory {
	if r.provider == nil {
		return nil
	}
	return func(scope compose.SessionScope) (compose.SessionSubagents, error) {
		// The catalog a subagent may draw from is the session's own tool
		// surface MINUS the spawn tools, matching the daemon manager's
		// posture (its catalog was snapshotted before its spawn tools
		// were appended) — a subagent must not spawn subagents by
		// picking the spawn tool out of the catalog.
		base := make([]adktool.Tool, 0, len(scope.Tools))
		for _, t := range scope.Tools {
			if t == nil {
				continue
			}
			if _, isSpawn := r.spawnToolNames[t.Name()]; isSpawn {
				continue
			}
			base = append(base, t)
		}
		// Keep base (digested) on the session parent's own tool surface
		// (which holds retrieve_raw), while handing the background manager
		// an undigested catalog so ad-hoc spawns that omit retrieve_raw do
		// not receive dead call_ids (#1604).
		catalog := undigestCatalog(base, r.undigestedCatalog)
		mgr, err := background.NewManager(
			background.WithProvider(r.provider, scope.ModelName),
			// THIS session's sub-gate, so its subagents inherit its mode,
			// approvals and plan-first state instead of the daemon's.
			background.WithGate(scope.Gate),
			background.WithCatalog(catalog),
			background.WithAllowAdhoc(r.allowAdhoc),
			background.WithSmallModelID(r.smallModelID),
			background.WithSpawnPricingCheck(r.spawnPricing),
			background.WithSyncWaitTimeout(r.syncWait),
			background.WithParallelWritePolicy(r.parallelWrites),
			background.WithFinalReport(r.finalReport),
			background.WithSoftBudgetNotice(r.softBudgetThreshold),
		)
		if err != nil {
			return compose.SessionSubagents{}, err
		}
		if len(r.templates) > 0 {
			if err := mgr.SetSubagentTemplates(r.templates); err != nil {
				_ = mgr.Close()
				return compose.SessionSubagents{}, fmt.Errorf("register async templates: %w", err)
			}
		}
		sid := scope.SessionID
		if r.live != nil {
			r.live.add(mgr)
		}
		return compose.SessionSubagents{
			Manager: mgr,
			Tools:   append(base, background.NewSpawnTools(mgr)...),
			Close: func() {
				if r.live != nil {
					r.live.remove(mgr)
				}
				if err := mgr.Close(); err != nil {
					fmt.Fprintf(os.Stderr, "core-agent: session %s subagents: %v\n", sid, err)
				}
			},
		}, nil
	}
}

// retrieveRawToolName is the built-in tool name models call to recover raw
// payloads from a digest call_id (pkg/tools/retrieve.go).
const retrieveRawToolName = "retrieve_raw"

// namedToolset pairs an MCP server's name with its already-started
// toolset, so a scoped subagent can select servers by name. Built from
// the parent's []*mcp.Server at the call site; a server that failed to
// start carries a nil toolset (still listed so name selection can tell
// "exists but down" from "unknown server").
type namedToolset struct {
	name    string
	toolset adktool.Toolset
	// undigestedToolset is the same gated, namespaced MCP server without
	// the response-digest wrapper (mcp.Server.UndigestedToolset). Selected
	// for inline subagents whose resolved built-in tool list omits
	// retrieve_raw so they never receive an uncallable call_id (#1604).
	// Nil falls back to toolset.
	undigestedToolset adktool.Toolset
	// infos is the server's startup tool snapshot (mcp.Server.ToolInfos),
	// carried alongside so a subagent's operator catalog can name the
	// tools it inherited and which server they came from (#768) without
	// re-enumerating a live toolset. Empty for a server that failed.
	infos []mcp.ToolInfo
}

// parentSurface is the parent agent's fully-resolved tool surface, handed
// to buildDeclaredSubagents so each subagent can inherit it whole or take
// a name-scoped subset. It is the single source both the parent and its
// declarative subagents draw from — one config.json + one mcp.json + one
// skills/ tree (docs/archive/declarative-subagents-design.md, resolved OQ1).
type parentSurface struct {
	// builtinTools is the parent's built-in registry (read_file, bash,
	// spawn tools, agentic wrappers, …) after all disable/append passes.
	builtinTools []adktool.Tool
	// undigestedBuiltinTools holds the pre-digest built-in instances
	// corresponding to builtinTools. Substituted for subagents whose
	// resolved tool list omits retrieve_raw so survey built-ins (grep,
	// glob, list_dir, read_many_files) never emit a dead call_id (#1604).
	undigestedBuiltinTools []adktool.Tool
	// mcpToolsets is the parent's already-started MCP servers as (name,
	// toolset) pairs; a scoped subagent selects among them by name and
	// reuses each server's existing toolset (no second mcp.Build, no
	// per-subagent lifecycle).
	mcpToolsets []namedToolset
	// skills is the parent's loaded skill bundle; a scoped subagent gets
	// a name-filtered view via skills.Scoped (no filesystem re-walk).
	skills skills.Skills
}

// subagentDeps bundles the process-scoped collaborators buildDeclaredSubagents
// needs beyond the parent surface — chiefly to stand up a rooted subagent's
// OWN mcp.json + skills/ + persona from a dedicated content root. They are the
// same instances the parent used (one permission gate, one elicitor, and — when
// the subagent's resolved built-in tools include retrieve_raw — one digest
// config), so a rooted subagent's servers and skills are gated identically and
// digested only when the subagent can recover raw payloads; it gains its own
// scope, never its own privileges.
type subagentDeps struct {
	// gate is the shared permission gate every subagent's tools run behind.
	gate *permissions.Gate
	// elicitor is handed to mcp.Build for a rooted subagent's own servers,
	// and digestOpts is forwarded only when the subagent's resolved
	// built-in toolset includes retrieve_raw (#1604).
	elicitor   mcp.ElicitorFn
	digestOpts *mcp.DigestOptions
	// interp substitutes ${env:VAR} in loaded instruction + skill bodies.
	interp func(string) string
	// send emits a startup line per subagent (and per rooted-MCP hiccup).
	send func(string)
	// rootBase resolves a relative spec.Root, mirroring content_roots: the
	// agents dir when the config was discovered under one, else the cwd.
	rootBase string
	// noPromptCache is the parent's --no-prompt-cache kill switch. A
	// subagent with its own model resolves its own provider, which never
	// sees the parent's CLI flags, so it has to be carried here for the
	// switch to mean "off everywhere" rather than "off for the parent".
	noPromptCache bool
	// promptCacheTTL is the parent's --prompt-cache-ttl override, carried
	// for the same reason as noPromptCache: a subagent with its own model
	// resolves its own provider and never sees the parent's CLI flags.
	promptCacheTTL string
	// memoryRouter and memorySettings are the parent's resolved memory
	// router and settings, used to derive each subagent's memory mounts (#948).
	memoryRouter   *memory.Router
	memorySettings agent.MemorySettings
	// onClose registers a cleanup callback when a rooted subagent opens a
	// standalone memory backend (#948).
	onClose func(func())
}

// buildDeclaredSubagents turns the config's declarative subagents[] block
// into fully-constructed *agent.Agent values, ready to hand to the parent
// via agent.WithSubagents. It is the one piece of glue that makes
// docs/archive/declarative-subagents-design.md real; pkg/agent's subagent
// substrate is reused essentially unchanged.
//
// Each subagent gets:
//   - its own name / description (shown to the parent's model),
//   - its own instruction — inline or an @include chain expanded through
//     pkg/instruction, or (with a root) auto-assembled from the root's own
//     AGENTS.md,
//   - its own model (its ModelConfig, or the parent's when unset),
//   - a recursion depth cap (spec.MaxDepth, honored via
//     WithSubagentMaxDepth; 0 = substrate default), and
//   - a tool surface drawn from one of two sources. Inline (spec.Root
//     unset) resolves MCP + skills by name against the SHARED parent
//     surface — each dimension inherited whole when the field is nil,
//     name-scoped when a non-empty list, or none when an explicit empty
//     list. Rooted (spec.Root set) loads the subagent's OWN mcp.json and
//     skills/ from a dedicated content root, then applies that same
//     nil/list/empty contract WITHIN the root. Built-in tools (spec.Tools)
//     always resolve against the parent registry — built-ins live in the
//     binary, not a directory — minus the spawn tools, which inheritance
//     withholds and only an explicit tools: list grants (#748). Every tool
//     instance carries the shared permission gate, so a subagent cannot
//     escalate.
//
// Returns the subagents, the async-spawn templates (one per subagent, so
// the same subagent the parent can call synchronously is also spawnable
// by reference via spawn_agent {agent: "<name>"} — #626, wire with
// background.Manager.SetSubagentTemplates), and the MCP servers stood up
// for rooted subagents (empty for the all-inline case). The caller owns
// the servers' lifecycle: close them on shutdown and fold them into the
// one RegisterMetrics call. On error the already-started servers are
// still returned so the caller can close them.
//
// Returns (nil, nil, nil, nil) when no subagents are declared — the
// caller then skips agent.WithSubagents entirely.
func buildDeclaredSubagents(
	ctx context.Context,
	cfg *config.Config,
	parentProvider models.Provider,
	projectRoot string,
	surface parentSurface,
	deps subagentDeps,
) (subs []*agent.Agent, templates []background.SubagentTemplate, rootedServers []*mcp.Server, retErr error) {
	if len(cfg.Subagents) == 0 {
		return nil, nil, nil, nil
	}
	subs = make([]*agent.Agent, 0, len(cfg.Subagents))
	templates = make([]background.SubagentTemplate, 0, len(cfg.Subagents))
	var unownedClosers []func()
	defer func() {
		if retErr != nil {
			for _, fn := range unownedClosers {
				fn()
			}
		}
	}()
	for i, spec := range cfg.Subagents {
		if spec.Remote != nil {
			tmpl, err := buildRemoteSubagentTemplate(spec, deps.send)
			if err != nil {
				return nil, nil, rootedServers, fmt.Errorf("subagents[%d] %q: remote: %w", i, spec.Name, err)
			}
			templates = append(templates, tmpl)
			continue
		}
		// Resolve the provider + model name once; the sync path builds one
		// LLM from it, the async template a fresh-LLM-per-spawn factory.
		subProvider, modelName, err := resolveSubagentProvider(cfg, parentProvider, spec, deps.noPromptCache, deps.promptCacheTTL, deps.send)
		if err != nil {
			return nil, nil, rootedServers, fmt.Errorf("subagents[%d] %q: model: %w", i, spec.Name, err)
		}
		llm, err := subProvider.Model(ctx, modelName)
		if err != nil {
			return nil, nil, rootedServers, fmt.Errorf("subagents[%d] %q: model: %w", i, spec.Name, err)
		}

		var rootAbs string
		if spec.Root != "" {
			rootAbs, err = resolveSubagentRootPath(spec.Root, deps.rootBase)
			if err != nil {
				return nil, nil, rootedServers, fmt.Errorf("subagents[%d] %q: %w", i, spec.Name, err)
			}
		}

		subMemRouter, subMemSettings, closeSubMem, err := agent.ResolveSubagentMemory(
			ctx, deps.memoryRouter, deps.memorySettings, spec, rootAbs, os.Getenv,
		)
		if closeSubMem != nil {
			if deps.onClose != nil {
				deps.onClose(closeSubMem)
			} else {
				unownedClosers = append(unownedClosers, closeSubMem)
			}
		}
		if err != nil {
			return nil, nil, rootedServers, fmt.Errorf("subagents[%d] %q: memory: %w", i, spec.Name, err)
		}

		// Resolve built-ins BEFORE standing up MCP servers so digest wrapping
		// is gated on whether this subagent actually holds retrieve_raw (#1604).
		// Built-ins always resolve against the parent registry — they ship
		// in the binary, not in any content root. droppedTools is the
		// spawn-tool carve-out (#748), reported on the boot line below.
		subTools, droppedTools, err := resolveSubagentToolsWithMemory(spec, surface.builtinTools, subMemRouter != nil)
		if err != nil {
			return nil, nil, rootedServers, fmt.Errorf("subagents[%d] %q: tools: %w", i, spec.Name, err)
		}
		canRetrieveRaw := hasToolNamed(subTools, retrieveRawToolName)
		if !canRetrieveRaw && len(surface.undigestedBuiltinTools) > 0 {
			subTools = replaceWithUndigestedTools(subTools, surface.undigestedBuiltinTools)
		}

		var (
			subToolsets     subagentToolsets
			userInstruction string
			scopeDesc       string
		)
		if spec.Root != "" {
			var rootSurface parentSurface
			var servers []*mcp.Server
			rootSurface, servers, err = loadSubagentRootDir(ctx, spec, rootAbs, subagentDepsForTools(deps, subTools))
			// servers may be non-nil even on a later error (skills load fails
			// after mcp.Build succeeded) — collect them for shutdown either way.
			rootedServers = append(rootedServers, servers...)
			if err != nil {
				return nil, nil, rootedServers, fmt.Errorf("subagents[%d] %q: %w", i, spec.Name, err)
			}
			subToolsets, err = resolveSubagentToolsets(ctx, spec, rootSurface)
			if err != nil {
				return nil, nil, rootedServers, fmt.Errorf("subagents[%d] %q: %w", i, spec.Name, err)
			}
			scopeDesc = subToolsets.desc
			userInstruction, err = rootedSubagentInstruction(spec, rootAbs, deps.interp)
			if err != nil {
				return nil, nil, rootedServers, fmt.Errorf("subagents[%d] %q: instructions: %w", i, spec.Name, err)
			}
			scopeDesc = fmt.Sprintf("root=%s (%s), %s", rootAbs, rootInventory(rootSurface), scopeDesc)
		} else {
			inlineSurface := surface
			if !canRetrieveRaw {
				inlineSurface = surfaceWithoutMCPDigest(surface)
			}
			subToolsets, err = resolveSubagentToolsets(ctx, spec, inlineSurface)
			if err != nil {
				return nil, nil, rootedServers, fmt.Errorf("subagents[%d] %q: %w", i, spec.Name, err)
			}
			scopeDesc = subToolsets.desc
			if spec.Instructions != "" {
				userInstruction, err = expandInlineSubagentInstruction(spec, projectRoot, deps.interp)
				if err != nil {
					return nil, nil, rootedServers, fmt.Errorf("subagents[%d] %q: instructions: %w", i, spec.Name, err)
				}
			}
		}

		if err := checkSubagentCapability(ctx, spec, cfg.Tools.Policies, subTools, subToolsets.mcpSets); err != nil {
			return nil, nil, rootedServers, fmt.Errorf("subagents[%d] %q: %w", i, spec.Name, err)
		}

		// The backend that bills the subagent's model: its own provider's,
		// which differs from the parent's when spec.Model names another
		// provider. Both doors price on it.
		backend := models.BackendOf(subProvider)
		sub, err := assembleSubagent(spec, cfg.Agent.FinalReport, cfg.SubagentThinkingLevel(spec), llm, backend, userInstruction, subTools, subToolsets.sets, projectRoot, rootAbs, deps.rootBase, deps.gate, subMemRouter, subMemSettings)
		if err != nil {
			return nil, nil, rootedServers, fmt.Errorf("subagents[%d] %q: %w", i, spec.Name, err)
		}
		subs = append(subs, sub)

		// The async-spawn twin (#626): same persona, model, and tool
		// surface, resolved once here. ModelFactory rebuilds a fresh LLM
		// per spawn (provider.Model caches transport, so cheap) so
		// concurrent instances don't share one client; the toolsets ARE
		// shared (stateless, process-long-lived handles). Capture the
		// provider/name per iteration — the closure must not close over
		// the loop variables.
		p, mn := subProvider, modelName
		templates = append(templates, background.SubagentTemplate{
			Name:          spec.Name,
			Description:   spec.Description,
			ModelFactory:  func(c context.Context) (adkmodel.LLM, error) { return p.Model(c, mn) },
			ModelID:       mn,
			Backend:       backend,
			Instruction:   userInstruction,
			ThinkingLevel: cfg.SubagentThinkingLevel(spec),
			Tools:         subTools,
			Toolsets:      subToolsets.sets,
			ToolsetTools:  subToolsets.infos,
			MaxDepth:      spec.MaxDepth,
			Root:          spec.Root,
			// The declared cap binds this door too. Zero leaves the
			// manager's defaults (50 turns / $1 / 10m) in place via
			// mergeBudgets; a per-spawn override may only tighten.
			Budgets: asyncBudgets(spec.Budgets),
			// Validated against the accepted set at config load; Mode is
			// left empty so it derives from this (a scheduler makes a
			// standing worker).
			Scheduler:      spec.Scheduler,
			SubagentMode:   sub.SubagentMode(),
			OutputSchema:   sub.OutputSchema(),
			InheritInput:   spec.InheritsInput(),
			Capability:     spec.Capability,
			Memory:         spec.Memory,
			MemoryRouter:   subMemRouter,
			MemorySettings: subMemSettings,
		})
		if spec.Scheduler != "" {
			scopeDesc += ", scheduler=" + spec.Scheduler
		}

		if len(droppedTools) > 0 {
			// Say out loud what inheritance withheld, so an operator who
			// wants a delegating subagent learns the remedy at boot rather
			// than from a refused spawn_agent call mid-run.
			scopeDesc += fmt.Sprintf(", spawn=withheld (%s; list them in tools: to grant)", strings.Join(droppedTools, "+"))
		}
		deps.send(fmt.Sprintf("subagent %q: model=%s, %s", spec.Name, llm.Name(), scopeDesc))
	}
	return subs, templates, rootedServers, nil
}

func buildRemoteSubagentTemplate(spec config.SubagentSpec, send func(string)) (background.SubagentTemplate, error) {
	r := spec.Remote
	var auth *background.A2AAuthConfig
	if r.Auth != nil {
		auth = &background.A2AAuthConfig{
			Type:     r.Auth.Type,
			TokenEnv: r.Auth.TokenEnv,
		}
	}
	timeoutSec := r.TimeoutSeconds
	if timeoutSec == 0 && spec.Budgets != nil && spec.Budgets.MaxWallclockSeconds > 0 {
		timeoutSec = spec.Budgets.MaxWallclockSeconds
	}
	client, err := background.NewA2AClient(background.A2AConfig{
		Name:                 spec.Name,
		AgentCardURL:         r.A2A,
		Endpoint:             r.Endpoint,
		Skill:                r.Skill,
		Skills:               r.Skills,
		Auth:                 auth,
		TimeoutSeconds:       timeoutSec,
		AllowCardHostChange:  r.AllowCardHostChange,
		PropagateMemoryScope: r.PropagateMemoryScope,
	})
	if err != nil {
		return background.SubagentTemplate{}, err
	}
	target := r.A2A
	if target == "" {
		target = r.Endpoint
	}
	if send != nil {
		line := fmt.Sprintf("subagent %q: remote=a2a (%s)", spec.Name, target)
		if r.Skill != "" {
			line += fmt.Sprintf(", skill=%s", r.Skill)
		}
		send(line)
	}
	return background.SubagentTemplate{
		Name:         spec.Name,
		Description:  spec.Description,
		Remote:       client,
		Budgets:      asyncBudgets(spec.Budgets),
		InheritInput: spec.InheritsInput(),
	}, nil
}

// assembleSubagent builds the *agent.Agent from a resolved model, persona,
// and tool surface — the common tail shared by the inline and rooted paths.
func assembleSubagent(spec config.SubagentSpec, finalReport bool, thinkingLevel string, llm adkmodel.LLM, backend, userInstruction string, subTools []adktool.Tool, subToolsets []adktool.Toolset, projectRoot, rootAbs, rootBase string, gate *permissions.Gate, memRouter *memory.Router, memSettings agent.MemorySettings) (*agent.Agent, error) {
	returnContract := agent.SubagentReturnContract("")
	if spec.EffectiveMode() == config.SubagentModeTask {
		returnContract = agent.SubagentReturnContract(agent.FinishTaskToolName)
	}
	opts := []agent.Option{
		agent.WithName(spec.Name),
		agent.WithBillingBackend(backend),
		// #1607: spec.Description is router-facing prose written for the
		// parent ("Delegate here whenever..."). Keep it on the parent's
		// subagent tool declaration without passing it to ADK's
		// llmagent.Config.Description, which ADK's identity processor
		// would echo into the child's own system instruction.
		agent.WithSubagentDescription(spec.Description),
		// A declarative subagent is invoked as a tool with no human
		// reading its output in real time — run it headless, like
		// the other in-tree spawn paths.
		agent.WithMode(agent.ModeAutonomous),
		agent.WithTools(subTools),
		agent.WithToolsets(subToolsets),
		// #727: the same return contract the async spawn path installs.
		// A chat/single_turn subagent reached as a tool has no return
		// tool (its last message IS the value); a task subagent reports
		// through ADK's finish_task tool (#1401).
		agent.WithExtraInstruction(returnContract),
	}
	opts = append(opts, agent.WithThinkingLevel(thinkingLevel))
	if gate != nil {
		opts = append(opts, agent.WithGate(gate))
	}
	if memRouter != nil {
		opts = append(opts, agent.WithMemory(memRouter, memSettings))
	}
	if spec.Mode != "" {
		opts = append(opts, agent.WithSubagentMode(agent.SubagentMode(spec.Mode)))
	}
	if spec.InheritsInput() {
		opts = append(opts, agent.WithSubagentInheritInput(true))
	}
	if spec.OutputSchema != "" {
		schemaDirs := []string{spec.BaseDir(), rootAbs, rootBase}
		if spec.BaseDir() == "" && rootAbs == "" && rootBase == "" {
			schemaDirs = append(schemaDirs, projectRoot)
		}
		schema, err := loadSubagentOutputSchema(spec.OutputSchema, schemaDirs...)
		if err != nil {
			return nil, err
		}
		opts = append(opts, agent.WithOutputSchema(schema))
	}
	if userInstruction != "" {
		// Layer 4 (user memory), same slot the parent's AGENTS.md lands in
		// — the harness contract (layers 1–3) stays intact beneath the
		// subagent's persona.
		opts = append(opts, agent.WithUserInstruction(userInstruction))
	}
	if spec.MaxDepth > 0 {
		opts = append(opts, agent.WithSubagentMaxDepth(spec.MaxDepth))
	}
	if spec.Budgets != nil {
		b := syncBudgets(spec.Budgets)
		b.FinalReport = finalReport || b.FinalReport
		opts = append(opts, agent.WithSubagentBudgets(b))
	}
	return agent.New(llm, opts...)
}

func loadSubagentOutputSchema(ref string, baseDirs ...string) (*genai.Schema, error) {
	if strings.HasPrefix(strings.TrimSpace(ref), "{") {
		return config.LoadOutputSchema("", ref)
	}
	var lastErr error
	for _, dir := range baseDirs {
		if dir == "" {
			continue
		}
		s, err := config.LoadOutputSchema(dir, ref)
		if err == nil {
			return s, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return agent.ParseOutputSchema(ref, baseDirs...)
}

func checkSubagentCapability(ctx context.Context, spec config.SubagentSpec, policies []config.ToolPolicyConfig, subTools []adktool.Tool, mcpSets []adktool.Toolset) error {
	if spec.Capability != config.CapabilityReadOnly || spec.EffectiveMode() == config.SubagentModeSingleTurn {
		return nil
	}
	for _, t := range subTools {
		if t == nil {
			continue
		}
		if !isSubagentToolReadOnly(t, policies) {
			return fmt.Errorf("capability %q forbids mutating built-in tool %q; drop it or declare capability: %q", spec.Capability, t.Name(), config.CapabilityChangeExecutor)
		}
	}
	for _, ts := range mcpSets {
		if ts == nil {
			continue
		}
		tsTools, err := mcp.ListTools(ctx, ts)
		if err != nil {
			return fmt.Errorf("capability %q: failed to list tools on MCP server %q: %w", spec.Capability, ts.Name(), err)
		}
		for _, t := range tsTools {
			if t == nil {
				continue
			}
			if !isSubagentToolReadOnly(t, policies) {
				return fmt.Errorf("capability %q forbids mutating MCP tool %q on server %q; narrow mcp_tools to read-only tools or declare capability: %q", spec.Capability, t.Name(), ts.Name(), config.CapabilityChangeExecutor)
			}
		}
	}
	return nil
}

func isSubagentToolReadOnly(t adktool.Tool, policies []config.ToolPolicyConfig) bool {
	toolName := strings.TrimSpace(t.Name())
	isBuiltin := permissions.IsBuiltinTool(toolName)
	for i := len(policies) - 1; i >= 0; i-- {
		p := policies[i]
		name := strings.TrimSpace(p.Name)
		if p.Mutating == nil || name == "" {
			continue
		}
		if name == toolName || (!isBuiltin && strings.HasSuffix(toolName, "_"+name)) {
			return !*p.Mutating
		}
	}
	return tools.IsReadOnlyTool(t)
}

// syncBudgets and asyncBudgets project one declared config.SubagentBudgets
// onto the two doors the same subagent is reachable through. They exist as
// a pair, next to each other, because the failure this guards against is
// one of them being forgotten: a cap that binds only the door the operator
// didn't use is worse than no cap, since the config says the subagent is
// bounded (#759/#762 — don't advertise what you can't do).
//
// Nil (no budgets block) is the identity: the sync door stays unbounded,
// and the async door keeps falling back to the manager's defaults.
func syncBudgets(b *config.SubagentBudgets) agent.SubagentBudgets {
	if b == nil {
		return agent.SubagentBudgets{}
	}
	return agent.SubagentBudgets{
		MaxTurns:     b.MaxTurns,
		MaxCostUSD:   b.MaxCostUSD,
		MaxWallclock: time.Duration(b.MaxWallclockSeconds) * time.Second,
		FinalReport:  b.FinalReport,
	}
}

func asyncBudgets(b *config.SubagentBudgets) background.Budgets {
	if b == nil {
		return background.Budgets{}
	}
	return background.Budgets{
		MaxTurns:            b.MaxTurns,
		MaxCost:             b.MaxCostUSD,
		MaxWallclock:        time.Duration(b.MaxWallclockSeconds) * time.Second,
		FinalReport:         b.FinalReport,
		SoftBudgetThreshold: b.SoftBudgetThreshold,
	}
}

// subagentDepsForTools disables MCP digest wrapping when a subagent's resolved
// built-in toolset does not include retrieve_raw (#1604). Passing nil
// DigestOptions turns off digestingTool completely while keeping namespacing,
// read-only hints, and permission gating intact — unlike passing Store: nil,
// which still prunes responses with no recovery path.
func subagentDepsForTools(deps subagentDeps, subTools []adktool.Tool) subagentDeps {
	if deps.digestOpts == nil || hasToolNamed(subTools, retrieveRawToolName) {
		return deps
	}
	deps.digestOpts = nil
	return deps
}

// surfaceWithoutMCPDigest returns a shallow copy of surface whose parent MCP
// entries point to their undigested (still gated and namespaced) toolsets,
// for inline subagents without retrieve_raw (#1604).
func surfaceWithoutMCPDigest(surface parentSurface) parentSurface {
	if len(surface.mcpToolsets) == 0 {
		return surface
	}
	out := surface
	out.mcpToolsets = make([]namedToolset, len(surface.mcpToolsets))
	for i, s := range surface.mcpToolsets {
		if s.undigestedToolset != nil {
			s.toolset = s.undigestedToolset
		}
		out.mcpToolsets[i] = s
	}
	return out
}

// replaceWithUndigestedTools swaps resolved built-in tools for their pre-digest
// equivalents by name when a subagent lacks retrieve_raw (#1604).
func replaceWithUndigestedTools(resolved, undigested []adktool.Tool) []adktool.Tool {
	if len(resolved) == 0 || len(undigested) == 0 {
		return resolved
	}
	byName := make(map[string]adktool.Tool, len(undigested))
	for _, t := range undigested {
		if t != nil {
			byName[t.Name()] = t
		}
	}
	out := make([]adktool.Tool, len(resolved))
	for i, t := range resolved {
		if t != nil {
			if raw, ok := byName[t.Name()]; ok {
				out[i] = raw
				continue
			}
		}
		out[i] = t
	}
	return out
}

func resolveSubagentRootPath(root, rootBase string) (string, error) {
	rootAbs := root
	if !filepath.IsAbs(rootAbs) {
		rootAbs = filepath.Join(rootBase, rootAbs)
	}
	rootAbs = filepath.Clean(rootAbs)
	info, err := os.Stat(rootAbs)
	if err != nil {
		return "", fmt.Errorf("root: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("root %q is not a directory", rootAbs)
	}
	return rootAbs, nil
}

// loadSubagentRoot stands up a rooted subagent's OWN scope from a dedicated
// content root: its mcp.json servers and skills/ tree, returned as a
// parentSurface the shared resolveSubagentToolsets can scope exactly as it
// scopes the inline path — the only difference is the surface is the root's,
// not the parent's. A relative spec.Root resolves against deps.rootBase
// (mirroring content_roots); an absolute path passes through. A missing or
// non-directory root is a loud error: the operator declared it, so a typo
// must surface rather than silently yield an empty scope.
//
// The MCP servers are returned (even when a later step errors) so the caller
// can terminate their stdio children on shutdown. mcp.Build errors are
// non-fatal, matching the parent: a down server surfaces as StatusError with
// a nil toolset and is skipped by name selection.
func loadSubagentRoot(ctx context.Context, spec config.SubagentSpec, deps subagentDeps) (string, parentSurface, []*mcp.Server, error) {
	rootAbs, err := resolveSubagentRootPath(spec.Root, deps.rootBase)
	if err != nil {
		return "", parentSurface{}, nil, err
	}
	rootSurface, servers, err := loadSubagentRootDir(ctx, spec, rootAbs, deps)
	if err != nil {
		return "", parentSurface{}, servers, err
	}
	return rootAbs, rootSurface, servers, nil
}

func loadSubagentRootDir(ctx context.Context, spec config.SubagentSpec, rootAbs string, deps subagentDeps) (parentSurface, []*mcp.Server, error) {
	// Own MCP servers from <root>/mcp.json (no home-agents overlay — the
	// root is self-contained, which is the point of an independent scope).
	servers, _, mcpErr := mcp.Build(mcp.WithTrustedAgentsDir(ctx, rootAbs), rootAbs, "", deps.send, deps.gate, deps.elicitor, deps.digestOpts)
	if mcpErr != nil {
		deps.send(fmt.Sprintf("subagent %q: mcp: %v", spec.Name, mcpErr))
	}
	// Same reason as the parent's copy in main.go, and more likely to
	// fire here: a content root owns both the server and the notes
	// written about its tools, so a rename on either side lands in
	// this scope first (#1016).
	for _, w := range mcp.Warnings(servers) {
		deps.send(fmt.Sprintf("subagent %q: mcp: %s", spec.Name, w))
	}
	named := make([]namedToolset, 0, len(servers))
	for _, s := range servers {
		if s == nil {
			continue
		}
		named = append(named, namedToolset{
			name:              s.Name,
			toolset:           s.Toolset(),
			undigestedToolset: s.UndigestedToolset(),
			infos:             s.ToolInfos,
		})
	}

	// Own skills from <root>/skills/ (again no home/user overlay).
	rootSkills, err := skills.LoadAll(ctx, rootAbs, "", deps.gate, skills.WithInterpolator(deps.interp))
	if err != nil {
		return parentSurface{}, servers, fmt.Errorf("skills: %w", err)
	}
	// Named in full, one per line — rootInventory only counts them, and a
	// count doesn't tell the author which binary to install (#962). Same
	// channel as the mcp warnings just above, for the same reason: a
	// content root's promises get reconciled out loud at boot.
	for _, d := range rootSkills.Dropped {
		deps.send(fmt.Sprintf("subagent %q: skills: %s — NOT loaded", spec.Name, d))
	}

	// builtinTools intentionally nil: resolveSubagentTools already resolved
	// built-ins against the parent registry; resolveSubagentToolsets reads
	// only mcpToolsets + skills from the surface.
	return parentSurface{mcpToolsets: named, skills: rootSkills}, servers, nil
}

// rootInventory reports what a content root actually yielded — server and
// skill counts — for the rooted subagent's boot line.
//
// This is not redundant with the mcp=/skills= fields printed beside it: those
// describe the *scoping policy* (inherit the root's surface whole, or take a
// named subset) and read identically whether the root supplied six skills or
// none. Without a count, a misnamed `skill/` directory or an absent mcp.json
// boots clean and silent, and the subagent runs persona-only — the failure
// only shows up later as a subagent that mysteriously can't do its job. The
// parent gets the same courtesy from compose's "skills: N loaded" line.
func rootInventory(surface parentSurface) string {
	down := 0
	for _, s := range surface.mcpToolsets {
		if s.toolset == nil {
			down++
		}
	}
	mcpDesc := fmt.Sprintf("mcp: %d server(s)", len(surface.mcpToolsets))
	if down > 0 {
		mcpDesc += fmt.Sprintf(", %d down", down)
	}
	skillDesc := fmt.Sprintf("skills: %d loaded", len(surface.skills.Infos))
	// A skill the root shipped but this runtime withheld for an unmet
	// `requires:` (#962) is the same class of fact as a down MCP server:
	// the root promised a surface and the boot line is where that promise
	// gets reconciled with what the subagent actually got. Counted here
	// and named in full on the lines below.
	if n := len(surface.skills.Dropped); n > 0 {
		skillDesc += fmt.Sprintf(", %d withheld", n)
	}
	return fmt.Sprintf("%s, %s", mcpDesc, skillDesc)
}

// expandInlineSubagentInstruction resolves @include directives in an
// inline subagent's instruction body and checks the expanded text for
// stale ADK-style placeholders (#1450). Markdown-authored subagents
// (.agents/subagents/<name>.md) resolve relative @include targets against
// their own directory first, falling back to projectRoot when the target
// lives at project scope.
func expandInlineSubagentInstruction(spec config.SubagentSpec, projectRoot string, interp func(string) string) (string, error) {
	var expanded string
	var err error
	if spec.FromMarkdown() && spec.BaseDir() != "" {
		scopeRoot := filepath.Dir(spec.BaseDir())
		if projectRoot != "" {
			if rel, relErr := filepath.Rel(projectRoot, spec.BaseDir()); relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				scopeRoot = projectRoot
			}
		}
		expanded, _, err = instruction.Expand(spec.Instructions, spec.BaseDir(), scopeRoot, instruction.WithInterpolator(interp))
		if err != nil && errors.Is(err, fs.ErrNotExist) && projectRoot != "" {
			expanded, _, err = instruction.Expand(spec.Instructions, projectRoot, projectRoot, instruction.WithInterpolator(interp))
		}
	} else {
		expanded, _, err = instruction.Expand(spec.Instructions, projectRoot, projectRoot, instruction.WithInterpolator(interp))
	}
	if err != nil {
		return "", err
	}
	if err := config.CheckSubagentPlaceholders(spec.Name, expanded); err != nil {
		return "", err
	}
	return expanded, nil
}

// rootedSubagentInstruction resolves a rooted subagent's persona. An inline
// spec.Instructions overrides the root's memory files (with @include confined
// to the root); otherwise the persona auto-assembles from the root's own
// AGENTS.md + AGENTS.d/, loaded as a self-contained content root so an
// @include cannot escape it.
func rootedSubagentInstruction(spec config.SubagentSpec, rootAbs string, interp func(string) string) (string, error) {
	var text string
	if spec.Instructions != "" {
		expanded, _, err := instruction.Expand(spec.Instructions, rootAbs, rootAbs, instruction.WithInterpolator(interp))
		if err != nil {
			return "", err
		}
		text = expanded
	} else {
		loaded, err := instruction.Load("", "", instruction.WithContentRoots([]string{rootAbs}), instruction.WithInterpolator(interp))
		if err != nil {
			return "", err
		}
		text = loaded.Instruction
	}
	if err := config.CheckSubagentPlaceholders(spec.Name, text); err != nil {
		return "", err
	}
	return text, nil
}

// spawnToolCarveOut is what an inheriting subagent does NOT get: the
// delegation surface. See resolveSubagentTools.
var spawnToolCarveOut = func() map[string]struct{} {
	m := make(map[string]struct{}, 2)
	for _, n := range background.SpawnToolNames() {
		m[n] = struct{}{}
	}
	return m
}()

// resolveSubagentTools returns the built-in tool subset a subagent runs
// with. Per the nil-vs-empty contract (pinned by config's
// TestSubagents_EmptyVsOmittedRefs): a nil spec.Tools inherits the
// parent's registry; a non-nil list selects those tools by name; an
// explicit empty list grants none. An unknown name is a config error
// (fail loud rather than silently dropping a tool the operator asked for).
//
// Inheritance has one carve-out: the spawn tools (#748). Omitting
// `tools:` says "give me the parent's hardening", not "give me the
// parent's authority to build a fleet" — and the sibling ad-hoc path has
// withheld them from its catalog since it was written (see factory()
// above, which strips r.spawnToolNames for the same reason). Delegation
// stays available to a spec that asks for it by name, which is the
// deliberate orchestrator-subagent case; the returned dropped names let
// the caller say so in the startup summary, since a carve-out invisible
// at boot is one an operator rediscovers from a live run.
func resolveSubagentTools(spec config.SubagentSpec, parent []adktool.Tool) (tools []adktool.Tool, dropped []string, err error) {
	return resolveSubagentToolsWithMemory(spec, parent, false)
}

func resolveSubagentToolsWithMemory(spec config.SubagentSpec, parent []adktool.Tool, hasMemory bool) (tools []adktool.Tool, dropped []string, err error) {
	if spec.Mode == "single_turn" && len(spec.Tools) == 0 {
		return nil, nil, nil
	}
	if spec.Tools == nil {
		out := make([]adktool.Tool, 0, len(parent))
		for _, t := range parent {
			if _, isSpawn := spawnToolCarveOut[t.Name()]; isSpawn {
				dropped = append(dropped, t.Name())
				continue
			}
			out = append(out, t)
		}
		return out, dropped, nil
	}
	byName := make(map[string]adktool.Tool, len(parent))
	for _, t := range parent {
		byName[t.Name()] = t
	}
	out := make([]adktool.Tool, 0, len(spec.Tools))
	for _, name := range spec.Tools {
		t, ok := byName[name]
		if !ok {
			if hasMemory && agent.IsMemoryToolName(name) {
				continue
			}
			return nil, nil, fmt.Errorf("unknown tool %q (not among the %d built-in tools)", name, len(parent))
		}
		out = append(out, t)
	}
	return out, nil, nil
}

// subagentToolsets is what resolveSubagentToolsets produces: the
// toolsets themselves, a snapshot naming the tools inside them, and a
// short human-readable scope line for the startup log.
type subagentToolsets struct {
	sets    []adktool.Toolset
	mcpSets []adktool.Toolset
	// infos names every tool the sets expose, classified by source and —
	// for MCP — attributed to its server. Captured here, at resolution
	// time, because this is the only place that knows which toolset came
	// from which server; downstream (background.Catalog, GET
	// .../subagents) a tool.Toolset is opaque (#768).
	infos []attach.ToolInfo
	desc  string
}

// resolveSubagentToolsets assembles a subagent's MCP + skills toolsets
// from the shared parent surface, honoring the same nil=inherit /
// list=scope / empty=none contract per dimension.
func resolveSubagentToolsets(ctx context.Context, spec config.SubagentSpec, surface parentSurface) (subagentToolsets, error) {
	if spec.EffectiveMode() == config.SubagentModeSingleTurn {
		return subagentToolsets{desc: "mcp=[], skills=[], tools=[]"}, nil
	}
	var out subagentToolsets
	var desc []string

	byName := make(map[string]namedToolset, len(surface.mcpToolsets))
	for _, s := range surface.mcpToolsets {
		byName[s.name] = s
	}

	var mcpToolsByServer map[string][]string
	if len(spec.MCPTools) > 0 {
		mcpToolsByServer = make(map[string][]string, len(spec.MCPTools))
		for _, mt := range spec.MCPTools {
			if _, ok := byName[mt.Server]; !ok {
				return subagentToolsets{}, fmt.Errorf("mcp_tools: unknown server %q (not in mcp.json)", mt.Server)
			}
			mcpToolsByServer[mt.Server] = mt.Tools
		}
	}

	// take records both halves at once: a toolset the subagent runs with,
	// and the operator-visible names inside it. A failed server has a nil
	// toolset and no infos, so it contributes neither.
	take := func(s namedToolset) error {
		if s.toolset == nil {
			return nil
		}
		if allowed, hasFilter := mcpToolsByServer[s.name]; hasFilter {
			if len(allowed) == 0 {
				return nil
			}
			if len(s.infos) > 0 {
				for _, want := range allowed {
					matched := false
					for _, ti := range s.infos {
						if mcp.MatchesToolAllowlist(ti.Name, s.name, []string{want}) {
							matched = true
							break
						}
					}
					if !matched {
						avail := make([]string, 0, len(s.infos))
						for _, ti := range s.infos {
							avail = append(avail, ti.Name)
						}
						return fmt.Errorf("mcp_tools: server %q has no tool matching %q (available: %s)", s.name, want, strings.Join(avail, ", "))
					}
				}
			}
			ts := mcp.FilterToolset(s.toolset, s.name, allowed)
			out.sets = append(out.sets, ts)
			out.mcpSets = append(out.mcpSets, ts)
			for _, ti := range s.infos {
				if mcp.MatchesToolAllowlist(ti.Name, s.name, allowed) {
					out.infos = append(out.infos, attach.ToolInfo{
						Name:        ti.Name,
						Description: ti.Description,
						Source:      attach.ToolSourceMCP,
						Server:      s.name,
					})
				}
			}
			return nil
		}
		out.sets = append(out.sets, s.toolset)
		out.mcpSets = append(out.mcpSets, s.toolset)
		for _, ti := range s.infos {
			out.infos = append(out.infos, attach.ToolInfo{
				Name:        ti.Name,
				Description: ti.Description,
				Source:      attach.ToolSourceMCP,
				Server:      s.name,
			})
		}
		return nil
	}

	// MCP: reuse each already-started server's toolset — never a second
	// mcp.Build. A named server that exists but failed to start has a nil
	// toolset; skip it silently (the parent skips it too, and its
	// StatusError is already surfaced in the startup summary).
	switch {
	case spec.MCP == nil && len(spec.MCPTools) > 0:
		names := make([]string, 0, len(spec.MCPTools))
		for _, mt := range spec.MCPTools {
			if err := take(byName[mt.Server]); err != nil {
				return subagentToolsets{}, err
			}
			names = append(names, mt.Server)
		}
		desc = append(desc, fmt.Sprintf("mcp=[%s]", strings.Join(names, " ")))
	case spec.MCP == nil:
		for _, s := range surface.mcpToolsets {
			if err := take(s); err != nil {
				return subagentToolsets{}, err
			}
		}
		desc = append(desc, "mcp=inherit")
	default:
		for _, name := range spec.MCP {
			s, ok := byName[name]
			if !ok {
				return subagentToolsets{}, fmt.Errorf("mcp: unknown server %q (not in mcp.json)", name)
			}
			if err := take(s); err != nil {
				return subagentToolsets{}, err
			}
		}
		desc = append(desc, fmt.Sprintf("mcp=[%s]", strings.Join(spec.MCP, " ")))
	}

	// Skills: inherit the full toolset, or a name-scoped view. The tools
	// are the bundle's fixed trio (list_skills / load_skill / ...), not
	// one per skill — scoping changes which skills those tools can reach,
	// not the tool list.
	takeSkills := func(b skills.Skills) {
		if b.Empty() {
			return
		}
		out.sets = append(out.sets, b.Toolset)
		for _, ti := range b.ToolInfos() {
			out.infos = append(out.infos, attach.ToolInfo{
				Name:        ti.Name,
				Description: ti.Description,
				Source:      attach.ToolSourceSkill,
			})
		}
	}
	switch spec.Skills {
	case nil:
		takeSkills(surface.skills)
		desc = append(desc, "skills=inherit")
	default:
		scoped, err := surface.skills.Scoped(ctx, spec.Skills)
		if err != nil {
			return subagentToolsets{}, err
		}
		takeSkills(scoped)
		desc = append(desc, fmt.Sprintf("skills=[%s]", strings.Join(spec.Skills, " ")))
	}

	if spec.Tools == nil {
		desc = append(desc, "tools=inherit")
	} else {
		desc = append(desc, fmt.Sprintf("tools=[%s]", strings.Join(spec.Tools, " ")))
	}

	out.desc = strings.Join(desc, ", ")
	return out, nil
}

// resolveSubagentProvider returns the provider + model name a subagent
// runs on: its own ModelConfig when spec.Model is set, otherwise the
// parent's provider + model. When the subagent declares its own model, a
// provider is resolved for it through the same models.Resolve path the
// parent used — so provider-specific config (Vertex project/location,
// Anthropic-Vertex, scripted transcript) and env auto-detection behave
// identically.
//
// Returning the (provider, name) pair rather than a built LLM lets both
// the synchronous path (build one LLM for the subagent-tool) and the
// async template path (a factory that builds a fresh LLM per spawn, #626)
// draw from the same resolution — provider.Model caches auth + transport
// internally, so per-spawn calls are cheap.
func resolveSubagentProvider(cfg *config.Config, parentProvider models.Provider, spec config.SubagentSpec, noPromptCache bool, promptCacheTTL string, send func(string)) (models.Provider, string, error) {
	if spec.Tier != "" {
		subCfg := *cfg
		if subCfg.Model.Provider == "" && parentProvider != nil {
			subCfg.Model.Provider = parentProvider.Name()
		}
		tierModel, err := subCfg.ResolveTierModel(spec.Tier)
		if err != nil {
			return nil, "", err
		}
		return parentProvider, tierModel.Name, nil
	}
	if spec.Model == nil {
		// The parent provider already went through MaybeWirePromptCache.
		return parentProvider, cfg.Model.Name, nil
	}
	// Own model: shallow-copy cfg with the subagent's Model so
	// models.Resolve reads the right provider + provider-specific
	// sub-blocks. Only Model is overwritten; the copy shares the rest of
	// cfg by value, which Resolve does not mutate.
	subCfg := *cfg
	subCfg.Model = *spec.Model
	// Overwriting Model also drops the parent's prompt_cache setting,
	// since that block hangs off model.anthropic. An operator who turned
	// caching off project-wide means it for the whole process, so
	// inherit it — unless the subagent's own model block says otherwise,
	// which is a deliberate per-subagent override.
	subCfg.Model.Anthropic = inheritPromptCache(cfg.Model.Anthropic, spec.Model.Anthropic)
	// Same argument for the provider's server-side built-ins, which hang
	// off model directly: an operator who turned web search off for the
	// project meant it for the whole process, and declaring a model must
	// not quietly hand it back. Merged per field rather than per block —
	// the fields are tri-state, so a subagent that sets code_execution
	// has said nothing about web_search and should still inherit it.
	subCfg.Model.BuiltinTools = inheritBuiltinTools(cfg.Model.BuiltinTools, spec.Model.BuiltinTools)
	p, err := models.Resolve(&subCfg)
	if err != nil {
		return nil, "", fmt.Errorf("resolve provider: %w", err)
	}
	// Announce a built-in set that differs from the parent's, for the
	// same reason the parent prints its own: nothing else in the log
	// mentions these tools. Silence therefore means "same as the parent",
	// which is the common case and not worth a line per subagent.
	if send != nil {
		sub, parent := compose.BuiltinToolsSummary(p), compose.BuiltinToolsSummary(parentProvider)
		if sub != "" && sub != parent {
			if parent == "" {
				// Parent backend has no server-side built-ins at all
				// (echo, scripted) — there is no set to differ from.
				parent = "n/a"
			}
			send(fmt.Sprintf("subagent %q: builtin-tools=%s (parent: %s)", spec.Name, sub, parent))
		}
	}
	// Announce only a deviation: the daemon already printed its own
	// prompt-cache line, and repeating "enabled" once per declared
	// subagent is noise on every default run.
	if status, enabled := compose.MaybeWirePromptCacheTTL(p, noPromptCache, promptCacheTTL); status != "" && !enabled && send != nil {
		send(fmt.Sprintf("subagent %q: %s", spec.Name, status))
	}
	return p, spec.Model.Name, nil
}

// inheritPromptCache returns the subagent's Anthropic block with the
// parent's prompt_cache filled in where the subagent didn't set one.
// Returns sub unchanged when there is nothing to inherit, and never
// mutates either input — subCfg is a shallow copy, so writing through
// the parent's pointer would corrupt the real config.
func inheritPromptCache(parent, sub *config.AnthropicConfig) *config.AnthropicConfig {
	if parent == nil || parent.PromptCache == nil {
		return sub
	}
	if sub == nil {
		return &config.AnthropicConfig{PromptCache: parent.PromptCache}
	}
	if sub.PromptCache != nil {
		return sub
	}
	merged := *sub
	merged.PromptCache = parent.PromptCache
	return &merged
}

// inheritBuiltinTools fills each field the subagent left unset from the
// parent's model.builtin_tools block. Per field, not per block: the
// fields are independent tri-states, so a subagent that names one has
// said nothing about the others and must not lose them.
//
// Never mutates either input — subCfg is a shallow copy of the real
// config, so writing through the parent's pointer would corrupt it.
func inheritBuiltinTools(parent, sub *config.BuiltinToolsConfig) *config.BuiltinToolsConfig {
	if parent == nil {
		return sub
	}
	if sub == nil {
		// Copy rather than hand back the parent's pointer: subCfg is a
		// shallow copy of the real config, and a shared block is one
		// future in-place edit away from leaking across subagents.
		inherited := *parent
		return &inherited
	}
	merged := *sub
	if merged.WebSearch == nil {
		merged.WebSearch = parent.WebSearch
	}
	if merged.URLContext == nil {
		merged.URLContext = parent.URLContext
	}
	if merged.CodeExecution == nil {
		merged.CodeExecution = parent.CodeExecution
	}
	return &merged
}
