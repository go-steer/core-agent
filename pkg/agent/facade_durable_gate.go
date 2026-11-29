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
	"fmt"
	"strings"
	"sync"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/session"
	adktool "google.golang.org/adk/v2/tool"

	"github.com/go-steer/core-agent/v3/internal/effects"
	"github.com/go-steer/core-agent/v3/pkg/approval"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/tools"
)

func buildFacadeDurableGateOptions(
	cfg OneShotConfig,
	loadedCfg *config.Config,
	gate *permissions.Gate,
	rootToolsets []adktool.Toolset,
	subagents []*Agent,
	projectRoot string,
) ([]Option, error) {
	if gate == nil {
		return nil, nil
	}
	if cfg.Gate == nil {
		gate.SetMutatingMode(approval.MutatingModeForConfig(loadedCfg))
	}

	caller := applyOptions(cfg.AgentOptions)
	hasEffects := hasPluginNamed(caller.plugins, "mast-effects-outbox")
	hasApproval := hasPluginNamed(caller.plugins, approval.PluginName)
	if hasEffects && hasApproval && caller.subRunWrapper != nil {
		return nil, nil
	}

	pred := buildFacadeEffectPredicate(loadedCfg, rootToolsets, subagents)
	store := effects.NewMemoryIntentStore()

	evLog := cfg.EventLog
	if evLog == nil {
		evLog = caller.eventLog
	}
	svc := cfg.SessionService
	if svc == nil {
		svc = caller.sessionService
	}
	if evLog != nil && evLog.Service != nil {
		svc = evLog.Service
	}
	appName := DefaultAppName
	if caller.appName != "" {
		appName = caller.appName
	}
	effCfg := effects.Config{
		Predicate:         pred,
		ExternalDangling:  store.Dangling,
		SubSessionScanner: effects.SubSessionScannerFor(svc, appName, "", pred, nil),
		AckedAt:           facadeEffectsAckedAt(evLog, appName),
	}

	var plugins []*plugin.Plugin
	if !hasEffects {
		effPlugin, err := effects.NewPlugin(effCfg)
		if err != nil {
			return nil, fmt.Errorf("agent: effects outbox plugin: %w", err)
		}
		plugins = append(plugins, effPlugin)
	}
	if !hasApproval {
		appPlugin, err := buildFacadeApprovalPlugin(cfg, loadedCfg, evLog, gate, pred, projectRoot)
		if err != nil {
			return nil, fmt.Errorf("agent: approval write-gate plugin: %w", err)
		}
		plugins = append(plugins, appPlugin)
	}

	var opts []Option
	if len(plugins) > 0 {
		opts = append(opts, WithPlugins(plugins...))
	}
	if caller.subRunWrapper == nil {
		opts = append(opts, WithSubRunWrapper(newEffectsSubRunWrapper(store, pred, svc, appName)))
	}
	return opts, nil
}

func buildFacadeApprovalPlugin(
	cfg OneShotConfig,
	loadedCfg *config.Config,
	evLog *eventlog.Handle,
	gate *permissions.Gate,
	pred effects.Predicate,
	projectRoot string,
) (*plugin.Plugin, error) {
	var policies []config.ToolPolicyConfig
	if loadedCfg != nil {
		policies = loadedCfg.Tools.Policies
	}
	appOpts := []approval.Option{
		approval.WithToolPolicies(policies),
		approval.WithPolicyResolver(approval.RuntimePolicyResolver(gate, policies)),
	}
	if evLog != nil && evLog.Decisions != nil {
		h := evLog
		appOpts = append(appOpts,
			approval.WithDecisionSink(h.RecordDecision),
			approval.WithDecisionLookup(h.HasDecision),
		)
	}
	return approval.NewPlugin(approval.Config{
		Policy:   approval.OnMutationRequireApproval,
		Mutating: func(name string) bool { return pred(name) == effects.ClassMutating },
		Gate:     gate,
		Workload: defaultFacadeAgentID(cfg, loadedCfg, projectRoot),
	}, appOpts...)
}

func buildFacadeEffectPredicate(loadedCfg *config.Config, toolsets []adktool.Toolset, subagents []*Agent) effects.Predicate {
	var overrides map[string]bool
	spawning := make(map[string]bool)
	if loadedCfg != nil {
		if len(loadedCfg.Tools.Policies) > 0 {
			overrides = make(map[string]bool, len(loadedCfg.Tools.Policies))
			for _, p := range loadedCfg.Tools.Policies {
				if name := strings.TrimSpace(p.Name); name != "" && p.Mutating != nil {
					overrides[name] = *p.Mutating
				}
			}
		}
		for _, sa := range loadedCfg.Subagents {
			if name := strings.TrimSpace(sa.Name); name != "" {
				spawning[name] = true
			}
		}
	}
	for _, sa := range subagents {
		if sa != nil {
			if name := strings.TrimSpace(sa.AgentName()); name != "" {
				spawning[name] = true
			}
		}
	}

	var hint effects.ReadOnlyHint
	if len(toolsets) > 0 {
		var (
			once        sync.Once
			readOnlyMap map[string]bool
		)
		hint = func(toolName string) (bool, bool) {
			once.Do(func() {
				readOnlyMap = collectFacadeReadOnlyTools(toolsets)
			})
			if readOnlyMap[toolName] {
				return true, true
			}
			return false, false
		}
	}

	basePred := effects.NewPredicateWithHints(overrides, hint)
	return func(name string) effects.Class {
		if _, ok := overrides[name]; ok || effects.IsBuiltinOrControl(name) {
			return basePred(name)
		}
		if spawning[name] {
			return effects.ClassSpawning
		}
		if mut, ok := suffixPolicyMatch(overrides, name); ok {
			if mut {
				return effects.ClassMutating
			}
			return effects.ClassReadOnly
		}
		return basePred(name)
	}
}

func collectFacadeReadOnlyTools(toolsets []adktool.Toolset) map[string]bool {
	out := make(map[string]bool)
	rctx := facadeReadonlyCtx{Context: context.Background()}
	for _, ts := range toolsets {
		if ts == nil {
			continue
		}
		list, err := ts.Tools(rctx)
		if err != nil {
			continue
		}
		for _, t := range list {
			if t != nil && tools.IsReadOnlyTool(t) {
				out[t.Name()] = true
			}
		}
	}
	return out
}

func suffixPolicyMatch(overrides map[string]bool, name string) (bool, bool) {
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

func facadeEffectsAckedAt(handle *eventlog.Handle, defaultApp string) func(context.Context, string) (time.Time, bool) {
	if handle == nil {
		return nil
	}
	if defaultApp == "" {
		defaultApp = DefaultAppName
	}
	return func(ctx context.Context, sessionID string) (time.Time, bool) {
		app, user := defaultApp, defaultUserID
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

func newEffectsSubRunWrapper(store effects.IntentStore, pred effects.Predicate, svc session.Service, appName string) SubRunWrapper {
	return func(parentSessionID, specialist string, run RunnerRunFunc) RunnerRunFunc {
		if parentSessionID == "" || store == nil || pred == nil {
			return run
		}
		rec, err := effects.NewSubRunRecorder(effects.SubRunRecorderConfig{
			Store:          store,
			SessionID:      parentSessionID,
			Specialist:     specialist,
			Predicate:      pred,
			SessionService: svc,
			AppName:        appName,
		})
		if err != nil {
			return run
		}
		return effects.WrapSubRunner(run, rec)
	}
}

func hasPluginNamed(plugins []*plugin.Plugin, name string) bool {
	for _, p := range plugins {
		if p != nil && p.Name() == name {
			return true
		}
	}
	return false
}
