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
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/session"
	adktool "google.golang.org/adk/v2/tool"

	"github.com/go-steer/core-agent/v3/internal/effects"
	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/approval"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/mcp"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/tools"
)

// DurableGateDeps bundles the inputs needed to construct the recorded-effect
// outbox (internal/effects) and durable write-gate (pkg/approval) plugins and
// synchronous sub-run recorder wrapper (effects.WrapSubRunner) for a production
// agent runner (#1593).
type DurableGateDeps struct {
	Cfg            *config.Config
	Gate           *permissions.Gate
	EventLog       *eventlog.Handle
	SessionService session.Service
	Toolsets       []adktool.Toolset
	Subagents      []*agent.Agent
	IsReadOnly     effects.ReadOnlyPredicate
	AppName        string
	UserID         string
	Workload       string
	NotifyPark     func(context.Context, approval.ParkNotice)
}

// BuildDurableGateOptions constructs the ADK runner plugins in settled order —
// internal/effects outbox FIRST, pkg/approval durable write gate SECOND — along
// with an agent.WithSubRunWrapper that wraps every synchronous subagent and
// subtask runner via effects.WrapSubRunner (docs/archive/durable-write-gate-design.md
// decisions 1 & 6, #1593).
func BuildDurableGateOptions(deps DurableGateDeps) ([]agent.Option, error) {
	if deps.Gate == nil {
		return nil, nil
	}
	syncGateMutatingMode(deps.Gate, deps.Cfg)

	pred := resolveComposeEffectPredicate(deps)
	store := effects.NewMemoryIntentStore()

	appName := strings.TrimSpace(deps.AppName)
	if appName == "" {
		appName = agent.DefaultAppName
	}
	svc := deps.SessionService
	if deps.EventLog != nil && deps.EventLog.Service != nil {
		svc = deps.EventLog.Service
	}

	effPlugin, err := effects.NewPlugin(effects.Config{
		Predicate:         pred,
		ExternalDangling:  store.Dangling,
		SubSessionScanner: effects.SubSessionScannerFor(svc, appName, deps.UserID, pred, nil),
		AckedAt:           composeEffectsAckedAt(deps.EventLog, appName, deps.UserID),
	})
	if err != nil {
		return nil, fmt.Errorf("compose: effects outbox plugin: %w", err)
	}

	appPlugin, err := buildComposeApprovalPlugin(deps, pred, appName)
	if err != nil {
		return nil, fmt.Errorf("compose: approval write-gate plugin: %w", err)
	}

	wrap := func(parentSessionID, specialist string, run agent.RunnerRunFunc) agent.RunnerRunFunc {
		if parentSessionID == "" {
			return run
		}
		rec, recErr := effects.NewSubRunRecorder(effects.SubRunRecorderConfig{
			Store:          store,
			SessionID:      parentSessionID,
			Specialist:     specialist,
			Predicate:      pred,
			SessionService: svc,
			AppName:        appName,
		})
		if recErr != nil {
			return run
		}
		return effects.WrapSubRunner(run, rec)
	}

	return []agent.Option{
		agent.WithPlugins(effPlugin, appPlugin),
		agent.WithSubRunWrapper(wrap),
	}, nil
}

// BuildEffectPredicate builds a unified effects.Predicate honoring config
// tools.policies (with suffix fallback for namespaced MCP tools), MCP
// readOnlyHint annotations on toolsets, and ClassSpawning classification for
// synchronous declarative subagent tools.
func BuildEffectPredicate(cfg *config.Config, toolsets []adktool.Toolset, subagentNames ...string) effects.Predicate {
	var overrides map[string]bool
	spawning := make(map[string]bool, len(subagentNames))
	for _, n := range subagentNames {
		if trimmed := strings.TrimSpace(n); trimmed != "" {
			spawning[trimmed] = true
		}
	}
	if cfg != nil {
		if len(cfg.Tools.Policies) > 0 {
			overrides = make(map[string]bool, len(cfg.Tools.Policies))
			for _, p := range cfg.Tools.Policies {
				if name := strings.TrimSpace(p.Name); name != "" && p.Mutating != nil {
					overrides[name] = *p.Mutating
				}
			}
		}
		for _, sa := range cfg.Subagents {
			if name := strings.TrimSpace(sa.Name); name != "" {
				spawning[name] = true
			}
		}
	}

	hint := buildToolsetReadOnlyHint(toolsets)
	basePred := effects.NewPredicateWithHints(overrides, hint)
	return func(name string) effects.Class {
		if _, ok := overrides[name]; ok || effects.IsBuiltinOrControl(name) {
			return basePred(name)
		}
		if spawning[name] {
			return effects.ClassSpawning
		}
		if mut, ok := matchSuffixOverride(overrides, name); ok {
			if mut {
				return effects.ClassMutating
			}
			return effects.ClassReadOnly
		}
		return basePred(name)
	}
}

// ResolveDanglingScan resolves any ClassSpawning dangling entries in scan
// against deterministic child sessions via effects.SubSessionScannerFor and
// folds optional external intents via DanglingScan.WithExternal.
func ResolveDanglingScan(
	ctx context.Context,
	svc session.Service,
	appName, userID, sessionID string,
	pred effects.Predicate,
	subAgents map[string]bool,
	scan effects.DanglingScan,
	external []effects.DanglingIntent,
) effects.DanglingScan {
	if pred == nil {
		pred = effects.NewPredicate(nil)
	}
	if svc != nil && (len(scan.Mutating) > 0 || len(scan.Deferred) > 0) {
		scanner := effects.SubSessionScannerFor(svc, appName, userID, pred, subAgents)
		if scanner != nil {
			if len(scan.Mutating) > 0 {
				resolved := make([]effects.DanglingIntent, 0, len(scan.Mutating))
				for _, d := range scan.Mutating {
					if pred(d.ToolName) == effects.ClassSpawning {
						if child, ok := scanner(ctx, sessionID, d); ok {
							resolved = append(resolved, child...)
							continue
						}
					}
					resolved = append(resolved, d)
				}
				scan.Mutating = resolved
			}
			if len(scan.Deferred) > 0 {
				remaining := make([]effects.DanglingIntent, 0, len(scan.Deferred))
				for _, d := range scan.Deferred {
					if pred(d.ToolName) == effects.ClassSpawning || subAgents[d.ToolName] {
						if child, ok := scanner(ctx, sessionID, d); ok {
							scan.Mutating = append(scan.Mutating, child...)
							continue
						}
					}
					remaining = append(remaining, d)
				}
				scan.Deferred = remaining
			}
		}
	}
	return scan.WithExternal(external)
}

func syncGateMutatingMode(gate *permissions.Gate, cfg *config.Config) {
	if gate == nil || cfg == nil {
		return
	}
	if gate.MutatingMode() == permissions.MutatingModeDryRun {
		return
	}
	gate.SetMutatingMode(approval.MutatingModeForConfig(cfg))
}

func resolveComposeEffectPredicate(deps DurableGateDeps) effects.Predicate {
	subNames := make([]string, 0, len(deps.Subagents))
	subSet := make(map[string]bool, len(deps.Subagents))
	for _, sa := range deps.Subagents {
		if sa == nil {
			continue
		}
		if name := strings.TrimSpace(sa.AgentName()); name != "" {
			subNames = append(subNames, name)
			subSet[name] = true
		}
	}
	if deps.Cfg != nil {
		for _, sa := range deps.Cfg.Subagents {
			if name := strings.TrimSpace(sa.Name); name != "" && !subSet[name] {
				subNames = append(subNames, name)
				subSet[name] = true
			}
		}
	}
	if deps.IsReadOnly == nil {
		return BuildEffectPredicate(deps.Cfg, deps.Toolsets, subNames...)
	}
	base := deps.IsReadOnly
	hint := buildToolsetReadOnlyHint(deps.Toolsets)
	var overrides map[string]bool
	if deps.Cfg != nil && len(deps.Cfg.Tools.Policies) > 0 {
		overrides = make(map[string]bool, len(deps.Cfg.Tools.Policies))
		for _, p := range deps.Cfg.Tools.Policies {
			if name := strings.TrimSpace(p.Name); name != "" && p.Mutating != nil {
				overrides[name] = *p.Mutating
			}
		}
	}
	if len(subSet) == 0 && hint == nil {
		return base
	}
	return func(name string) effects.Class {
		if _, explicit := overrides[name]; explicit || effects.IsBuiltinOrControl(name) {
			return base(name)
		}
		if subSet[name] {
			return effects.ClassSpawning
		}
		cls := base(name)
		if hint != nil {
			if _, sufExplicit := matchSuffixOverride(overrides, name); !sufExplicit {
				if ro, known := hint(name); known {
					if cls == effects.ClassMutating && ro {
						return effects.ClassReadOnly
					}
					if cls == effects.ClassReadOnly && !ro {
						return effects.ClassMutating
					}
				}
			}
		}
		return cls
	}
}

func buildComposeApprovalPlugin(deps DurableGateDeps, pred effects.Predicate, defaultWorkload string) (*plugin.Plugin, error) {
	var policies []config.ToolPolicyConfig
	workload := strings.TrimSpace(deps.Workload)
	if deps.Cfg != nil {
		policies = deps.Cfg.Tools.Policies
		if workload == "" {
			workload = strings.TrimSpace(deps.Cfg.Agent.DisplayName)
		}
	}
	if workload == "" {
		workload = defaultWorkload
	}

	appOpts := []approval.Option{
		approval.WithToolPolicies(policies),
		approval.WithPolicyResolver(approval.RuntimePolicyResolver(deps.Gate, policies)),
	}
	if deps.EventLog != nil && deps.EventLog.Decisions != nil {
		h := deps.EventLog
		appOpts = append(appOpts,
			approval.WithDecisionSink(h.RecordDecision),
			approval.WithDecisionLookup(h.HasDecision),
		)
	}
	return approval.NewPlugin(approval.Config{
		Policy:     approval.OnMutationRequireApproval,
		Mutating:   func(name string) bool { return pred(name) == effects.ClassMutating },
		Gate:       deps.Gate,
		NotifyPark: deps.NotifyPark,
		Workload:   workload,
	}, appOpts...)
}

func buildToolsetReadOnlyHint(toolsets []adktool.Toolset) effects.ReadOnlyHint {
	if len(toolsets) == 0 {
		return nil
	}
	var (
		hintOnce    sync.Once
		readOnlyMap map[string]bool
		mutatingMap map[string]bool
	)
	return func(toolName string) (bool, bool) {
		hintOnce.Do(func() {
			readOnlyMap = make(map[string]bool)
			mutatingMap = make(map[string]bool)
			for _, ts := range toolsets {
				if ts == nil {
					continue
				}
				list, err := mcp.ListTools(context.Background(), ts)
				if err != nil {
					continue
				}
				for _, t := range list {
					if t == nil {
						continue
					}
					if tools.IsReadOnlyTool(t) {
						readOnlyMap[t.Name()] = true
					} else {
						mutatingMap[t.Name()] = true
					}
				}
			}
		})
		if mutatingMap[toolName] {
			return false, true
		}
		if readOnlyMap[toolName] {
			return true, true
		}
		return false, false
	}
}

func matchSuffixOverride(overrides map[string]bool, name string) (bool, bool) {
	if len(overrides) == 0 {
		return false, false
	}
	bestLen := 0
	var bestMutating bool
	for policyName, mutating := range overrides {
		if len(policyName) > bestLen && strings.HasSuffix(name, "_"+policyName) {
			bestLen = len(policyName)
			bestMutating = mutating
		}
	}
	return bestMutating, bestLen > 0
}

func composeEffectsAckedAt(handle *eventlog.Handle, defaultApp, defaultUser string) func(context.Context, string) (time.Time, bool) {
	if handle == nil {
		return nil
	}
	return func(ctx context.Context, sessionID string) (time.Time, bool) {
		app, user := defaultApp, defaultUser
		if ictx, ok := ctx.(adkagent.InvocationContext); ok && ictx.Session() != nil {
			if a := ictx.Session().AppName(); a != "" {
				app = a
			}
			if u := ictx.Session().UserID(); u != "" {
				user = u
			}
		}
		return handle.EffectsAckedAt(ctx, app, user, sessionID)
	}
}

func buildSessionDurableGateOpts(deps SessionFactoryDeps, sessionGate *permissions.Gate, toolsets []adktool.Toolset, userID, sid string) ([]agent.Option, error) {
	wtDir, bgAgentName, err := resolveSavedSessionRuntime(deps, userID, sid)
	if err != nil {
		return nil, err
	}
	opts, err := BuildDurableGateOptions(DurableGateDeps{
		Cfg:        deps.Cfg,
		Gate:       sessionGate,
		EventLog:   deps.EventlogHandle,
		Toolsets:   toolsets,
		Subagents:  deps.Subagents,
		IsReadOnly: deps.IsReadOnly,
		AppName:    agent.DefaultAppName,
		UserID:     userID,
		NotifyPark: deps.NotifyPark,
	})
	if err != nil {
		return nil, err
	}
	if bgAgentName != "" {
		opts = append(opts, agent.WithName(bgAgentName))
	}
	if wtDir != "" {
		opts = append(opts, agent.WithIsolatedWorktree(wtDir))
	}
	return opts, nil
}

func resolveSavedSessionRuntime(deps SessionFactoryDeps, userID, sid string) (wtDir, bgAgentName string, err error) {
	if deps.EventlogHandle == nil || deps.EventlogHandle.Service == nil || sid == "" {
		return "", "", nil
	}
	ctx := deps.DaemonCtx
	if ctx == nil {
		ctx = context.Background()
	}
	resp, err := deps.EventlogHandle.Service.Get(ctx, &session.GetRequest{
		AppName:   agent.DefaultAppName,
		UserID:    userID,
		SessionID: sid,
	})
	if err != nil {
		if eventlog.IsSessionNotFound(err) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("compose: read saved worktree for session %s: %w", sid, err)
	}
	if resp == nil || resp.Session == nil {
		return "", "", nil
	}
	bgAgentName = savedBackgroundAgentName(sid, resp.Session)
	wtDir = savedIsolatedWorktreeFromSession(resp.Session)
	if wtDir == "" {
		return "", bgAgentName, nil
	}
	info, statErr := os.Stat(wtDir)
	if statErr != nil {
		return "", "", fmt.Errorf("compose: session %s isolated worktree %q is unavailable: %w", sid, wtDir, statErr)
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("compose: session %s isolated worktree %q is not a directory", sid, wtDir)
	}
	return wtDir, bgAgentName, nil
}

// savedBackgroundAgentName recovers a background child's agent name when
// ReproduceAgent rebuilds a persisted background child session ("...:sub:bg.<name>")
// so ADK's RequestConfirmationRequestProcessor matches the child's parked
// confirmation events (which enforce event.Author == ctx.Agent().Name()).
// Requires both the derived session ID suffix and a session event stamped by
// subsession.BranchInjectingService for that exact branch and author.
func savedBackgroundAgentName(sid string, sess session.Session) string {
	if sess == nil {
		return ""
	}
	var candidate string
	switch {
	case strings.Contains(sid, ":sub:bg."):
		candidate = sid[strings.LastIndex(sid, ":sub:bg.")+len(":sub:bg."):]
	case strings.HasPrefix(sid, "sub:bg."):
		candidate = strings.TrimPrefix(sid, "sub:bg.")
	default:
		return ""
	}
	if candidate == "" || strings.Contains(candidate, ":") {
		return ""
	}
	wantBranch := "bg." + candidate
	wantSuffix := "." + wantBranch
	for ev := range sess.Events().All() {
		if ev == nil || ev.Author != candidate {
			continue
		}
		if ev.Branch == wantBranch || strings.HasSuffix(ev.Branch, wantSuffix) {
			return candidate
		}
	}
	return ""
}

func savedIsolatedWorktreeFromSession(sess session.Session) string {
	if sess == nil {
		return ""
	}
	if v, err := sess.State().Get(agent.IsolatedWorktreeStateKey); err == nil {
		if s, ok := v.(string); ok {
			return strings.TrimSpace(s)
		}
	}
	var wtDir string
	for ev := range sess.Events().All() {
		if ev == nil || ev.Actions.StateDelta == nil {
			continue
		}
		if raw, exists := ev.Actions.StateDelta[agent.IsolatedWorktreeStateKey]; exists {
			if s, ok := raw.(string); ok {
				wtDir = strings.TrimSpace(s)
			}
		}
	}
	return wtDir
}
