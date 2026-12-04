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
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/memory"
	"github.com/go-steer/core-agent/v3/pkg/models"
	"github.com/go-steer/core-agent/v3/pkg/modeltier"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/pricing"
	"github.com/go-steer/core-agent/v3/pkg/tools"
	"github.com/go-steer/core-agent/v3/pkg/usage"
	"github.com/go-steer/core-agent/v3/pkg/watchdog"
)

// OneShotConfig configures a single-call agent execution via RunOneShot,
// RunRecipe, or RunWorkload (#1404).
//
// It lives in pkg/agent (rather than only pkg/compose) so slim embedders can
// invoke a recipe or programmatic config in one call without pulling MCP,
// skills, OTel exporters, or the TUI into their binary dependency graph
// (enforced by dev/tools/verify-slim-deps).
type OneShotConfig struct {
	// Dir, when non-empty, loads .agents/config.json and .agents/subagents/*.md
	// from Dir (or Dir/.agents when present) before applying programmatic
	// overrides below.
	Dir string

	// Config supplies or overrides the loaded configuration. When Dir is empty
	// and Config is nil, config.DefaultConfig() is used.
	Config *config.Config

	// Model is a pre-built model.LLM. When nil, the model is resolved via
	// models.Resolve from the effective Config.Model (after applying Provider
	// and ModelName overrides).
	Model     adkmodel.LLM
	Provider  string
	ModelName string

	// Name and Description configure the root agent identity.
	Name        string
	Description string

	// Instruction is the user/project system instruction (e.g. AGENTS.md body).
	// When empty and Dir is set, RunOneShot reads AGENTS.md from Dir (and
	// Dir/.agents/AGENTS.md if present). Config.Agent.SystemPromptFile replaces
	// the built-in system prompt, and Config.Agent.AppendSystemPrompt is
	// appended as an extra instruction layer (supporting @path file references).
	Instruction string

	// EnableBuiltinTools registers the standard built-in file, shell, search,
	// and todo tools from pkg/tools (filtered by Config.Tools.Disable).
	EnableBuiltinTools bool

	// Tools and Toolsets are caller-supplied tools and toolsets. Every tool and
	// toolset is automatically wrapped through the permission Gate via
	// tools.GateTools / tools.GateToolset so nothing bypasses governance.
	Tools    []adktool.Tool
	Toolsets []adktool.Toolset

	// SubagentToolsets supplies optional pre-resolved per-subagent toolsets
	// keyed by SubagentSpec.Name (for example from compose.Run when per-subagent
	// MCP servers, mcp_tools allowlists, scoped skills, or rooted subagent
	// bundles are configured). Each toolset is automatically wrapped through
	// the permission Gate.
	SubagentToolsets map[string][]adktool.Toolset

	// Gate is an optional pre-constructed permission gate. When nil, a gate is
	// built from the effective Config via permissions.FromConfig and wired to
	// Prompter.
	Gate     *permissions.Gate
	Prompter permissions.Prompter

	// SessionService, EventLog, and SessionID configure optional durability.
	SessionService session.Service
	EventLog       *eventlog.Handle
	SessionID      string

	// MemoryRouter and MemorySettings configure optional long-term memory
	// (#948). When MemoryRouter is nil and the effective Config declares a
	// memory block, RunOneShot opens a Router from the config and closes its
	// backend when the turn completes.
	MemoryRouter   *memory.Router
	MemorySettings MemorySettings

	// AgentOptions are additional Option values passed to New for the root agent.
	AgentOptions []Option
}

// OneShotResult is the outcome of a single-call agent execution (#1404).
type OneShotResult struct {
	// Text is the final assistant text produced by the turn.
	Text string `json:"text"`

	// Output is the parsed structured output when the turn produced a JSON
	// object response (via WithOutputSchema or a JSON object final message).
	Output map[string]any `json:"output,omitempty"`

	// SessionID is the session identifier the turn ran under.
	SessionID string `json:"session_id"`

	// Usage holds the cumulative token and cost totals for the turn, including
	// any synchronous subagent delegations.
	Usage usage.Totals `json:"usage"`
}

// RunOneShot executes a single agent turn from cfg and prompt, wiring config
// discovery, model resolution, permission gating, tool wrapping, declarative
// subagents, and usage tracking in one call (#1404).
func RunOneShot(ctx context.Context, cfg OneShotConfig, prompt string) (*OneShotResult, error) {
	if strings.TrimSpace(prompt) == "" {
		return nil, errors.New("agent: prompt must not be empty")
	}

	projectRoot, agentsDir, err := resolveFacadeDir(cfg.Dir)
	if err != nil {
		return nil, err
	}

	loadedCfg, err := resolveFacadeConfig(cfg, projectRoot, agentsDir)
	if err != nil {
		return nil, err
	}

	pricingCatalog, _ := usage.NewCatalogFromConfig(loadedCfg, agentsDir, "")
	if cw := loadedCfg.ProfileContextWindows(); len(cw) > 0 {
		usage.SetDeclaredContextWindows(cw)
	}

	llm, provider, backend, err := resolveFacadeModel(ctx, cfg, loadedCfg)
	if err != nil {
		return nil, err
	}

	gate, err := resolveFacadeGate(cfg, loadedCfg, projectRoot)
	if err != nil {
		return nil, err
	}

	rootTools, rootToolsets, builtinTools, err := resolveFacadeTools(cfg, loadedCfg, gate, projectRoot, agentsDir)
	if err != nil {
		return nil, err
	}

	replacePrompt, appendPrompt, err := resolveFacadePrompts(loadedCfg, projectRoot)
	if err != nil {
		return nil, err
	}

	memRouter, memSettings, closeMem, err := resolveFacadeMemory(ctx, cfg, loadedCfg, projectRoot)
	if err != nil {
		return nil, err
	}
	defer closeMem()

	var appNameRef atomic.Pointer[string]
	defaultApp := DefaultAppName
	appNameRef.Store(&defaultApp)
	dailySpendSource := facadeDailySpendSource(cfg, &appNameRef)

	tracker := usage.NewTracker()
	subagents, closeSubMem, err := buildFacadeSubagents(
		ctx, cfg, loadedCfg, llm, provider, backend, gate, tracker, pricingCatalog,
		rootTools, builtinTools, rootToolsets, appendPrompt, projectRoot, agentsDir,
		memRouter, memSettings, dailySpendSource,
	)
	defer closeSubMem()
	if err != nil {
		return nil, err
	}

	userInst := cfg.Instruction
	if userInst == "" && cfg.Dir != "" {
		userInst, err = readDirInstruction(projectRoot, agentsDir)
		if err != nil {
			return nil, err
		}
	}

	allToolsets := append([]adktool.Toolset(nil), rootToolsets...)
	for _, tsList := range cfg.SubagentToolsets {
		allToolsets = append(allToolsets, tsList...)
	}
	durableOpts, err := buildFacadeDurableGateOptions(cfg, loadedCfg, gate, allToolsets, subagents, projectRoot)
	if err != nil {
		return nil, err
	}

	opts := buildFacadeAgentOptions(
		cfg, loadedCfg, backend, gate, tracker, pricingCatalog,
		rootTools, rootToolsets, subagents, userInst, replacePrompt, appendPrompt,
		memRouter, memSettings, durableOpts, dailySpendSource,
	)
	a, err := New(llm, opts...)
	if err != nil {
		return nil, err
	}
	resolvedApp := a.AppName()
	appNameRef.Store(&resolvedApp)
	// Chain the spend hook onto the Agent's active tracker via PushOnTurn so a
	// caller-supplied tracker (WithUsageTracker in cfg.AgentOptions) keeps its
	// own SetOnTurn observer intact while still recording turns into the
	// rolling 24h cap, and unregister cleanly after EndSession completes (#1275).
	effectiveTracker := a.Tracker()
	if effectiveTracker == nil {
		effectiveTracker = tracker
	}
	var detachSpendHook func()
	if cfg.EventLog != nil && cfg.EventLog.Spend != nil {
		detachSpendHook = wireFacadeSpendLedger(ctx, cfg.EventLog.Spend, effectiveTracker, resolvedApp, a.UserID(), a.SessionID())
	} else {
		detachSpendHook = effectiveTracker.PushOnTurn(func(turn usage.Turn) {
			RecordSharedDailySpend(resolvedApp, turn)
		})
	}
	defer detachSpendHook()
	defer func() { _ = a.EndSession(context.Background()) }()

	return collectFacadeTurn(ctx, a, prompt, effectiveTracker, llm.Name())
}

// RunRecipe loads the recipe directory dir (containing .agents/config.json,
// .agents/subagents/*.md, and/or AGENTS.md) and executes a single turn with
// prompt (#1404). Any non-zero fields on cfg act as programmatic overrides.
func RunRecipe(ctx context.Context, dir string, cfg OneShotConfig, prompt string) (*OneShotResult, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("agent: recipe dir must not be empty")
	}
	cfg.Dir = dir
	return RunOneShot(ctx, cfg, prompt)
}

// RunWorkload is an alias for RunRecipe providing API parity with mast's
// RunWorkload entry point (#1404).
func RunWorkload(ctx context.Context, dir string, cfg OneShotConfig, prompt string) (*OneShotResult, error) {
	return RunRecipe(ctx, dir, cfg, prompt)
}

func resolveFacadeDir(dir string) (projectRoot, agentsDir string, err error) {
	if strings.TrimSpace(dir) == "" {
		cwd, _ := os.Getwd()
		return cwd, "", nil
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", "", fmt.Errorf("agent: resolve dir %q: %w", dir, err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return "", "", fmt.Errorf("agent: stat dir %q: %w", dir, err)
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("agent: %q is not a directory", dir)
	}
	dotAgents := filepath.Join(absDir, config.AgentsDirName)
	if fi, err := os.Stat(dotAgents); err == nil && fi.IsDir() {
		return absDir, dotAgents, nil
	}
	if filepath.Base(absDir) == config.AgentsDirName {
		return filepath.Dir(absDir), absDir, nil
	}
	return absDir, absDir, nil
}

func resolveFacadeConfig(cfg OneShotConfig, projectRoot, agentsDir string) (*config.Config, error) {
	var base *config.Config
	if agentsDir != "" {
		loaded, err := loadFacadeDirConfig(projectRoot, agentsDir)
		if err != nil {
			return nil, err
		}
		base = loaded
	} else {
		base = config.DefaultConfig()
	}

	out := base
	if cfg.Config != nil {
		out = mergeFacadeConfig(base, cfg.Config)
	}
	if cfg.Provider != "" {
		out.Model.Provider = cfg.Provider
	}
	if cfg.ModelName != "" {
		out.Model.Name = cfg.ModelName
	}
	explicitModelName := cfg.ModelName != "" || (cfg.Config != nil && cfg.Config.Model.Name != "") || agentsDir != ""
	if !explicitModelName && cfg.Model != nil && cfg.Model.Name() != "" {
		out.Model.Name = cfg.Model.Name()
	}
	if out.Model.Name == "" {
		out.Model.Name = config.DefaultConfig().Model.Name
	}
	if err := out.Validate(); err != nil {
		return nil, err
	}
	return out, nil
}

func mergeFacadeConfig(base, override *config.Config) *config.Config {
	cp := *base
	if override.Version != 0 {
		cp.Version = override.Version
	}
	mergeFacadeModelConfig(&cp.Model, &override.Model)
	mergeFacadePermissionsConfig(&cp.Permissions, &override.Permissions)
	mergeFacadeAgentConfig(&cp.Agent, &override.Agent)
	mergeFacadeToolsConfig(&cp, override)
	mergeFacadeScopesAndRuntime(&cp, override)
	return &cp
}

func mergeFacadeModelConfig(dst, src *config.ModelConfig) {
	if src == nil {
		return
	}
	if src.Provider != "" {
		dst.Provider = src.Provider
	}
	if src.Name != "" {
		dst.Name = src.Name
	}
	if src.APIKey != "" {
		dst.APIKey = src.APIKey
	}
	if src.Vertex != nil {
		dst.Vertex = mergeFacadeVertexConfig(dst.Vertex, src.Vertex)
	}
	if src.Anthropic != nil {
		dst.Anthropic = mergeFacadeAnthropicConfig(dst.Anthropic, src.Anthropic)
	}
	if len(src.Pricing) > 0 {
		merged := make(config.PricingMap, len(dst.Pricing)+len(src.Pricing))
		maps.Copy(merged, dst.Pricing)
		maps.Copy(merged, src.Pricing)
		dst.Pricing = merged
	}
	if src.BuiltinTools != nil {
		dst.BuiltinTools = mergeFacadeBuiltinToolsConfig(dst.BuiltinTools, src.BuiltinTools)
	}
	// A blank level means "inherit" (as in SubagentThinkingLevel), so it
	// keeps the base's.
	if strings.TrimSpace(src.ThinkingLevel) != "" {
		dst.ThinkingLevel = src.ThinkingLevel
	}
}

func mergeFacadeVertexConfig(base, over *config.VertexConfig) *config.VertexConfig {
	if over == nil {
		return base
	}
	if base == nil {
		cp := *over
		return &cp
	}
	cp := *base
	if over.Project != "" {
		cp.Project = over.Project
	}
	if over.Location != "" {
		cp.Location = over.Location
	}
	if over.ContextCache != nil {
		cp.ContextCache = over.ContextCache
	}
	return &cp
}

func mergeFacadeAnthropicConfig(base, over *config.AnthropicConfig) *config.AnthropicConfig {
	if over == nil {
		return base
	}
	if base == nil {
		cp := *over
		return &cp
	}
	cp := *base
	if over.APIKey != "" {
		cp.APIKey = over.APIKey
	}
	if over.Vertex != nil {
		cp.Vertex = mergeFacadeVertexConfig(cp.Vertex, over.Vertex)
	}
	if over.PromptCache != nil {
		cp.PromptCache = over.PromptCache
	}
	return &cp
}

func mergeFacadeBuiltinToolsConfig(base, over *config.BuiltinToolsConfig) *config.BuiltinToolsConfig {
	if over == nil {
		return base
	}
	if base == nil {
		cp := *over
		return &cp
	}
	cp := *base
	if over.WebSearch != nil {
		cp.WebSearch = over.WebSearch
	}
	if over.URLContext != nil {
		cp.URLContext = over.URLContext
	}
	if over.CodeExecution != nil {
		cp.CodeExecution = over.CodeExecution
	}
	return &cp
}

func mergeFacadePermissionsConfig(dst, src *config.PermissionsConfig) {
	if src.Mode != "" {
		dst.Mode = src.Mode
	}
	if src.Allow != nil {
		dst.Allow = src.Allow
	}
	if src.Deny != nil {
		dst.Deny = src.Deny
	}
	if src.UseBuiltinAllow != nil {
		dst.UseBuiltinAllow = src.UseBuiltinAllow
	}
	if src.BuiltinAllowExtras != nil {
		dst.BuiltinAllowExtras = src.BuiltinAllowExtras
	}
	if src.PlanModeSet() {
		dst.NormalizePlanMode(src.ResolvedPlanMode())
	}
	if src.ApprovalTimeout != "" {
		dst.ApprovalTimeout = src.ApprovalTimeout
	}
	if src.ApprovalNotify != "" {
		dst.ApprovalNotify = src.ApprovalNotify
	}
	if src.ApprovalNotifyAfter != "" {
		dst.ApprovalNotifyAfter = src.ApprovalNotifyAfter
	}
	if src.Auto != nil {
		dst.Auto = src.Auto
	}
}

func mergeFacadeAgentConfig(dst, src *config.AgentConfig) {
	defaultMaxSteps := config.DefaultConfig().Agent.MaxSteps
	if src.MaxSteps != 0 && (dst.MaxSteps == 0 || dst.MaxSteps == defaultMaxSteps || src.MaxSteps != defaultMaxSteps) {
		dst.MaxSteps = src.MaxSteps
	}
	if src.AppendSystemPrompt != "" {
		dst.AppendSystemPrompt = src.AppendSystemPrompt
	}
	if src.SystemPromptFile != "" {
		dst.SystemPromptFile = src.SystemPromptFile
	}
	if src.MaxTurnCostUSD != nil {
		dst.MaxTurnCostUSD = src.MaxTurnCostUSD
	}
	if src.MaxSessionCostUSD != nil {
		dst.MaxSessionCostUSD = src.MaxSessionCostUSD
	}
	if src.MaxDailyCostUSD != nil {
		dst.MaxDailyCostUSD = src.MaxDailyCostUSD
	}
	if src.AutoContinue != nil {
		dst.AutoContinue = src.AutoContinue
	}
	if src.SessionTitle != nil {
		dst.SessionTitle = src.SessionTitle
	}
	if src.DisplayName != "" {
		dst.DisplayName = src.DisplayName
	}
	if src.Description != "" {
		dst.Description = src.Description
	}
	if src.MaxWallclockSeconds != 0 {
		dst.MaxWallclockSeconds = src.MaxWallclockSeconds
	}
	if src.FinalReport {
		dst.FinalReport = true
	}
	if src.SoftBudgetThreshold != 0 {
		dst.SoftBudgetThreshold = src.SoftBudgetThreshold
	}
}

func mergeFacadeToolsConfig(dst, src *config.Config) {
	if src.ToolOutput.MaxBytes != 0 {
		dst.ToolOutput.MaxBytes = src.ToolOutput.MaxBytes
	}
	if src.ToolOutput.MaxLines != 0 {
		dst.ToolOutput.MaxLines = src.ToolOutput.MaxLines
	}
	if len(src.ToolOutput.PerTool) > 0 {
		merged := make(map[string]config.ToolOutputPerToolCaps, len(dst.ToolOutput.PerTool)+len(src.ToolOutput.PerTool))
		maps.Copy(merged, dst.ToolOutput.PerTool)
		maps.Copy(merged, src.ToolOutput.PerTool)
		dst.ToolOutput.PerTool = merged
	}
	if src.Tools.Disable != nil {
		dst.Tools.Disable = src.Tools.Disable
	}
	if src.Tools.WaitAndVerify.PollAllow != nil {
		dst.Tools.WaitAndVerify.PollAllow = src.Tools.WaitAndVerify.PollAllow
	}
	if src.Tools.WaitAndVerify.MaxTimeoutSeconds != 0 {
		dst.Tools.WaitAndVerify.MaxTimeoutSeconds = src.Tools.WaitAndVerify.MaxTimeoutSeconds
	}
	if src.Tools.WaitAndVerify.MaxAttempts != 0 {
		dst.Tools.WaitAndVerify.MaxAttempts = src.Tools.WaitAndVerify.MaxAttempts
	}
	if src.Tools.CallPeer != (config.CallPeerConfig{}) {
		dst.Tools.CallPeer = src.Tools.CallPeer
	}
	if src.Tools.SpawnAgent.SyncWaitTimeout != "" {
		dst.Tools.SpawnAgent.SyncWaitTimeout = src.Tools.SpawnAgent.SyncWaitTimeout
	}
	if src.Tools.Policies != nil {
		dst.Tools.Policies = src.Tools.Policies
	}
	if src.Subagents != nil {
		dst.Subagents = src.Subagents
	}
}

func mergeFacadeScopesAndRuntime(dst, src *config.Config) {
	if src.PathScope.Allow != nil {
		dst.PathScope.Allow = src.PathScope.Allow
	}
	if src.PathScope.AllowPaths != nil {
		dst.PathScope.AllowPaths = src.PathScope.AllowPaths
	}
	if src.URLScope.Allow != nil {
		dst.URLScope.Allow = src.URLScope.Allow
	}
	if src.URLScope.Deny != nil {
		dst.URLScope.Deny = src.URLScope.Deny
	}
	if src.URLScope.MaxBodyBytes != 0 {
		dst.URLScope.MaxBodyBytes = src.URLScope.MaxBodyBytes
	}
	if src.URLScope.TimeoutSeconds != 0 {
		dst.URLScope.TimeoutSeconds = src.URLScope.TimeoutSeconds
	}
	if src.URLScope.Headers != nil {
		dst.URLScope.Headers = src.URLScope.Headers
	}
	if src.URLScope.AllowMetadataEndpoints {
		dst.URLScope.AllowMetadataEndpoints = true
	}
	if src.URLScope.Proxy != "" {
		dst.URLScope.Proxy = src.URLScope.Proxy
	}
	if src.Safety.SmallTierParent != "" {
		dst.Safety.SmallTierParent = src.Safety.SmallTierParent
	}
	if src.Safety.Watchdog != "" {
		dst.Safety.Watchdog = src.Safety.Watchdog
	}
	if src.Safety.BashSearchGate != "" {
		dst.Safety.BashSearchGate = src.Safety.BashSearchGate
	}
	if src.Safety.ParallelSubagentWrites != "" {
		dst.Safety.ParallelSubagentWrites = src.Safety.ParallelSubagentWrites
	}
	if src.Safety.ProgressGuard != nil {
		if dst.Safety.ProgressGuard == nil {
			cp := *src.Safety.ProgressGuard
			dst.Safety.ProgressGuard = &cp
		} else {
			if src.Safety.ProgressGuard.WarnCostUSD != nil {
				v := *src.Safety.ProgressGuard.WarnCostUSD
				dst.Safety.ProgressGuard.WarnCostUSD = &v
			}
			if src.Safety.ProgressGuard.MaxCostUSD != nil {
				v := *src.Safety.ProgressGuard.MaxCostUSD
				dst.Safety.ProgressGuard.MaxCostUSD = &v
			}
			if src.Safety.ProgressGuard.MinTurns != nil {
				v := *src.Safety.ProgressGuard.MinTurns
				dst.Safety.ProgressGuard.MinTurns = &v
			}
		}
	}
	if src.Providers != nil {
		dst.Providers = src.Providers
	}
	if src.ContentRoots != nil {
		dst.ContentRoots = src.ContentRoots
	}
	if src.Mock.Script != "" {
		dst.Mock.Script = src.Mock.Script
	}
	if src.Mock.Strict {
		dst.Mock.Strict = true
	}
	if src.Mock.Record != "" {
		dst.Mock.Record = src.Mock.Record
	}
	if src.Alerts.Targets != nil {
		dst.Alerts.Targets = src.Alerts.Targets
	}
	if src.Session.TaskClass != "" {
		dst.Session.TaskClass = src.Session.TaskClass
	}
	if src.Checkpoint.Mode != "" {
		dst.Checkpoint.Mode = src.Checkpoint.Mode
	}
	if src.Compaction.Threshold != nil {
		dst.Compaction.Threshold = src.Compaction.Threshold
	}
	if src.Compaction.ThresholdByTier != nil {
		dst.Compaction.ThresholdByTier = src.Compaction.ThresholdByTier
	}
	if src.Schedule != nil {
		dst.Schedule = src.Schedule
	}
	if src.Monitor != nil {
		dst.Monitor = src.Monitor
	}
	if src.AgentEngine != nil {
		dst.AgentEngine = src.AgentEngine
	}
	if src.Memory != nil {
		dst.Memory = src.Memory
	}
	dst.VCS.MergeFrom(src.VCS)
}

func resolveFacadeMemory(
	ctx context.Context,
	cfg OneShotConfig,
	loadedCfg *config.Config,
	projectRoot string,
) (*memory.Router, MemorySettings, func(), error) {
	noop := func() {}
	if cfg.MemoryRouter != nil {
		s := cfg.MemorySettings
		if s.Preload == "" && s.Consolidate == "" && s.PreloadTopK == 0 && loadedCfg.Memory != nil {
			s = MemorySettings{
				Preload:          loadedCfg.Memory.Preload,
				PreloadTopK:      loadedCfg.Memory.TopK,
				Consolidate:      loadedCfg.Memory.Consolidate,
				ConsolidateMount: loadedCfg.Memory.ConsolidateMount,
				DisabledTools:    loadedCfg.Tools.Disable,
			}
		}
		if !CanConsolidateMount(cfg.MemoryRouter, s.ConsolidateMount) {
			s.Consolidate = MemoryConsolidateOff
		}
		return cfg.MemoryRouter, s, noop, nil
	}
	return OpenConfigMemoryRouter(ctx, loadedCfg, defaultFacadeAgentID(cfg, loadedCfg, projectRoot), os.Getenv)
}

func defaultFacadeAgentID(cfg OneShotConfig, loadedCfg *config.Config, projectRoot string) string {
	if name := strings.TrimSpace(cfg.Name); name != "" {
		return name
	}
	if loadedCfg != nil {
		if name := strings.TrimSpace(loadedCfg.Agent.DisplayName); name != "" {
			return name
		}
	}
	if projectRoot != "" {
		if base := filepath.Base(projectRoot); base != "" && base != "." && base != string(filepath.Separator) {
			return base
		}
	}
	return "default"
}

func resolveFacadeModel(ctx context.Context, cfg OneShotConfig, loadedCfg *config.Config) (adkmodel.LLM, models.Provider, string, error) {
	if cfg.Model != nil {
		return cfg.Model, nil, usage.BackendFor(loadedCfg), nil
	}
	provider, err := models.Resolve(loadedCfg)
	if err != nil {
		return nil, nil, "", err
	}
	llm, err := provider.Model(ctx, loadedCfg.Model.Name)
	if err != nil {
		return nil, nil, "", err
	}
	return llm, provider, models.BackendOf(provider), nil
}

func resolveFacadeGate(cfg OneShotConfig, loadedCfg *config.Config, projectRoot string) (*permissions.Gate, error) {
	if cfg.Gate != nil {
		if cfg.Prompter != nil {
			cfg.Gate.SetPrompter(cfg.Prompter)
		}
		return cfg.Gate, nil
	}
	return permissions.FromConfig(loadedCfg, projectRoot, "", cfg.Prompter)
}

func resolveFacadeTools(
	cfg OneShotConfig,
	loadedCfg *config.Config,
	gate *permissions.Gate,
	projectRoot, agentsDir string,
) (rootTools []adktool.Tool, rootToolsets []adktool.Toolset, builtinTools []adktool.Tool, err error) {
	needBuiltins := cfg.EnableBuiltinTools
	if !needBuiltins {
		for _, sub := range loadedCfg.Subagents {
			if len(sub.Tools) > 0 {
				needBuiltins = true
				break
			}
		}
	}
	if needBuiltins {
		b := tools.Default()
		for _, name := range loadedCfg.Tools.Disable {
			if err := b.Disable(name); err != nil {
				return nil, nil, nil, err
			}
		}
		stateDir := agentsDir
		if stateDir == "" && projectRoot != "" {
			stateDir = filepath.Join(projectRoot, config.AgentsDirName)
		}
		reg, err := tools.Build(loadedCfg, gate, stateDir, b)
		if err != nil {
			return nil, nil, nil, err
		}
		builtinTools = reg.Tools
	}

	if cfg.EnableBuiltinTools {
		rootTools = append(rootTools, builtinTools...)
	}
	if len(cfg.Tools) > 0 {
		rootTools = append(rootTools, tools.GateTools(cfg.Tools, gate, "")...)
	}
	for _, ts := range cfg.Toolsets {
		if ts == nil {
			continue
		}
		rootToolsets = append(rootToolsets, tools.GateToolset(ts, gate, ts.Name()))
	}
	return rootTools, rootToolsets, builtinTools, nil
}

func resolveFacadePrompts(loadedCfg *config.Config, projectRoot string) (replacePrompt, appendPrompt string, err error) {
	if loadedCfg.Agent.SystemPromptFile != "" {
		p := loadedCfg.Agent.SystemPromptFile
		if !filepath.IsAbs(p) && projectRoot != "" {
			p = filepath.Join(projectRoot, p)
		}
		raw, readErr := os.ReadFile(p) //nolint:gosec // operator-configured system_prompt_file path
		if readErr != nil {
			return "", "", fmt.Errorf("agent: system_prompt_file %q: %w", loadedCfg.Agent.SystemPromptFile, readErr)
		}
		replacePrompt = string(raw)
	}
	appendPrompt = loadedCfg.Agent.AppendSystemPrompt
	if strings.HasPrefix(appendPrompt, "@") {
		p := strings.TrimPrefix(appendPrompt, "@")
		if !filepath.IsAbs(p) && projectRoot != "" {
			p = filepath.Join(projectRoot, p)
		}
		raw, readErr := os.ReadFile(p) //nolint:gosec // operator-configured @path append_system_prompt
		if readErr != nil {
			return "", "", fmt.Errorf("agent: append_system_prompt %q: %w", loadedCfg.Agent.AppendSystemPrompt, readErr)
		}
		appendPrompt = string(raw)
	}
	return replacePrompt, appendPrompt, nil
}

func buildFacadeSubagents(
	ctx context.Context,
	cfg OneShotConfig,
	loadedCfg *config.Config,
	rootLLM adkmodel.LLM,
	provider models.Provider,
	backend string,
	gate *permissions.Gate,
	tracker *usage.Tracker,
	pricingCatalog *pricing.Catalog,
	rootTools, builtinTools []adktool.Tool,
	rootToolsets []adktool.Toolset,
	appendPrompt string,
	projectRoot, agentsDir string,
	memRouter *memory.Router,
	memSettings MemorySettings,
	dailySpendSource func(context.Context) (float64, error),
) ([]*Agent, func(), error) {
	noop := func() {}
	if len(loadedCfg.Subagents) == 0 {
		return nil, noop, nil
	}

	candidateTools := mergeUniqueTools(builtinTools, rootTools)
	if len(cfg.Tools) > 0 {
		candidateTools = mergeUniqueTools(candidateTools, tools.GateTools(cfg.Tools, gate, ""))
	}
	out := make([]*Agent, 0, len(loadedCfg.Subagents))
	var closers []func()
	closeAll := func() {
		for _, fn := range closers {
			fn()
		}
	}
	for _, spec := range loadedCfg.Subagents {
		if spec.Remote != nil {
			return nil, closeAll, fmt.Errorf("agent: subagent %q: remote subagents are not supported in RunOneShot", spec.Name)
		}
		subLLM, subBackend, err := resolveFacadeSubagentModel(ctx, spec, loadedCfg, rootLLM, provider, backend)
		if err != nil {
			return nil, closeAll, err
		}
		sub, closeSub, err := buildSingleFacadeSubagent(
			ctx, cfg, spec, loadedCfg, subLLM, subBackend, gate, tracker, pricingCatalog,
			rootTools, candidateTools, rootToolsets, appendPrompt, projectRoot, agentsDir,
			memRouter, memSettings, dailySpendSource,
		)
		closers = append(closers, closeSub)
		if err != nil {
			return nil, closeAll, err
		}
		out = append(out, sub)
	}
	return out, closeAll, nil
}

func resolveFacadeSubagentModel(
	ctx context.Context,
	spec config.SubagentSpec,
	loadedCfg *config.Config,
	rootLLM adkmodel.LLM,
	provider models.Provider,
	backend string,
) (adkmodel.LLM, string, error) {
	if spec.Model == nil && spec.Tier == "" {
		return rootLLM, backend, nil
	}
	mc := spec.Model
	if mc == nil && spec.Tier != "" {
		resolved, err := loadedCfg.ResolveTierModel(spec.Tier)
		if err != nil {
			return nil, "", fmt.Errorf("agent: subagent %q: %w", spec.Name, err)
		}
		if provider != nil {
			llm, err := provider.Model(ctx, resolved.Name)
			if err != nil {
				return nil, "", fmt.Errorf("agent: subagent %q model: %w", spec.Name, err)
			}
			return llm, backend, nil
		}
		return withFacadeLLMName(rootLLM, resolved.Name), backend, nil
	}
	if mc == nil {
		return rootLLM, backend, nil
	}
	if provider == nil && (mc.Provider == "" || mc.Provider == loadedCfg.Model.Provider || mc.Provider == backend) &&
		mc.Provider != config.ProviderEcho && mc.Provider != config.ProviderScripted &&
		mc.APIKey == "" && mc.Vertex == nil && mc.Anthropic == nil {
		return withFacadeLLMName(rootLLM, mc.Name), backend, nil
	}
	subCfg := *loadedCfg
	mergeFacadeModelConfig(&subCfg.Model, mc)
	subProv, err := models.Resolve(&subCfg)
	if err != nil {
		return nil, "", fmt.Errorf("agent: subagent %q model: %w", spec.Name, err)
	}
	llm, err := subProv.Model(ctx, subCfg.Model.Name)
	if err != nil {
		return nil, "", fmt.Errorf("agent: subagent %q model: %w", spec.Name, err)
	}
	return llm, models.BackendOf(subProv), nil
}

type facadeRenamedLLM struct {
	adkmodel.LLM
	name string
}

func (m facadeRenamedLLM) Name() string { return m.name }

func (m facadeRenamedLLM) WithoutBuiltins() adkmodel.LLM {
	if wb, ok := m.LLM.(interface{ WithoutBuiltins() adkmodel.LLM }); ok {
		return facadeRenamedLLM{LLM: wb.WithoutBuiltins(), name: m.name}
	}
	return m
}

func withFacadeLLMName(llm adkmodel.LLM, name string) adkmodel.LLM {
	if llm == nil || name == "" || llm.Name() == name {
		return llm
	}
	return facadeRenamedLLM{LLM: llm, name: name}
}

func buildSingleFacadeSubagent(
	ctx context.Context,
	cfg OneShotConfig,
	spec config.SubagentSpec,
	loadedCfg *config.Config,
	subLLM adkmodel.LLM,
	subBackend string,
	gate *permissions.Gate,
	tracker *usage.Tracker,
	pricingCatalog *pricing.Catalog,
	rootTools, candidateTools []adktool.Tool,
	rootToolsets []adktool.Toolset,
	appendPrompt string,
	projectRoot, agentsDir string,
	memRouter *memory.Router,
	memSettings MemorySettings,
	dailySpendSource func(context.Context) (float64, error),
) (*Agent, func(), error) {
	noop := func() {}
	preResolvedToolsets, hasPreResolved := cfg.SubagentToolsets[spec.Name]
	if spec.Root != "" && !hasPreResolved {
		return nil, noop, fmt.Errorf("agent: subagent %q declares root %q; rooted subagents require compose.Run (or OneShotConfig.SubagentToolsets)", spec.Name, spec.Root)
	}
	rootDir := subagentRootIfSet(spec.Root, agentsDir, projectRoot)
	subMemRouter, subMemSettings, closeSubMem, err := ResolveSubagentMemory(ctx, memRouter, memSettings, spec, rootDir, os.Getenv)
	if err != nil {
		return nil, closeSubMem, fmt.Errorf("agent: subagent %q memory: %w", spec.Name, err)
	}

	mode := SubagentMode(spec.EffectiveMode())
	maxTurnUSD := derefFloat64(loadedCfg.Agent.MaxTurnCostUSD)
	var budgets SubagentBudgets
	if spec.Budgets != nil {
		if spec.Budgets.MaxTurns > 0 {
			budgets.MaxTurns = spec.Budgets.MaxTurns
		}
		if spec.Budgets.MaxCostUSD > 0 {
			maxTurnUSD = spec.Budgets.MaxCostUSD
			budgets.MaxCostUSD = spec.Budgets.MaxCostUSD
		}
		if spec.Budgets.MaxWallclockSeconds > 0 {
			budgets.MaxWallclock = time.Duration(spec.Budgets.MaxWallclockSeconds) * time.Second
		}
		budgets.FinalReport = loadedCfg.Agent.FinalReport || spec.Budgets.FinalReport
	}

	returnContract := SubagentReturnContract("")
	if mode == SubagentModeTask {
		returnContract = SubagentReturnContract(FinishTaskToolName)
	}

	subOpts := []Option{
		WithName(spec.Name),
		// #1607: keep router-facing spec.Description on the parent tool
		// declaration rather than forwarding it into ADK's child identity
		// prompt.
		WithSubagentDescription(spec.Description),
		WithSubagentMode(mode),
		WithSubagentInheritInput(spec.InheritsInput()),
		WithSubagentMaxDepth(spec.MaxDepth),
		WithSubagentBudgets(budgets),
		WithMode(ModeAutonomous),
		WithUserInstruction(spec.Instructions),
		WithExtraInstruction(appendPrompt),
		WithExtraInstruction(returnContract),
		WithGate(gate),
		WithUsageTracker(tracker),
		WithPricingCatalog(pricingCatalog),
		WithBillingBackend(subBackend),
		WithCostCeiling(CostCeiling{
			MaxTurnUSD:    maxTurnUSD,
			MaxSessionUSD: derefFloat64(loadedCfg.Agent.MaxSessionCostUSD),
			MaxDailyUSD:   derefFloat64(loadedCfg.Agent.MaxDailyCostUSD),
		}),
		WithDailySpendSource(dailySpendSource),
		WithThinkingLevel(loadedCfg.SubagentThinkingLevel(spec)),
	}
	if spec.OutputSchema != "" {
		schema, err := loadFacadeOutputSchema(
			spec.OutputSchema,
			spec.BaseDir(),
			subagentsDirIfSet(agentsDir),
			agentsDir,
			rootDir,
		)
		if err != nil {
			return nil, closeSubMem, fmt.Errorf("agent: subagent %q: %w", spec.Name, err)
		}
		subOpts = append(subOpts, WithOutputSchema(schema))
	}
	if mode != SubagentModeSingleTurn {
		selectedTools, err := selectFacadeSubagentTools(spec, rootTools, candidateTools, subMemRouter != nil)
		if err != nil {
			return nil, closeSubMem, err
		}
		var selectedToolsets []adktool.Toolset
		if hasPreResolved {
			for _, ts := range preResolvedToolsets {
				if ts == nil {
					continue
				}
				selectedToolsets = append(selectedToolsets, tools.GateToolset(ts, gate, ts.Name()))
			}
		} else {
			selectedToolsets, err = selectFacadeSubagentToolsets(ctx, spec, rootToolsets)
			if err != nil {
				return nil, closeSubMem, err
			}
		}
		if err := checkFacadeSubagentCapability(ctx, spec, loadedCfg.Tools.Policies, selectedTools, selectedToolsets); err != nil {
			return nil, closeSubMem, err
		}
		if len(selectedTools) > 0 {
			subOpts = append(subOpts, WithTools(selectedTools))
		}
		if len(selectedToolsets) > 0 {
			subOpts = append(subOpts, WithToolsets(selectedToolsets))
		}
	}
	if subMemRouter != nil {
		subOpts = append(subOpts, WithMemory(subMemRouter, subMemSettings))
	}
	sub, err := New(subLLM, subOpts...)
	return sub, closeSubMem, err
}

func subagentsDirIfSet(agentsDir string) string {
	if agentsDir == "" {
		return ""
	}
	return filepath.Join(agentsDir, config.SubagentsDirName)
}

func subagentRootIfSet(root, agentsDir, projectRoot string) string {
	if root == "" {
		return ""
	}
	if filepath.IsAbs(root) {
		return filepath.Clean(root)
	}
	base := agentsDir
	if base == "" {
		base = projectRoot
	}
	if base == "" {
		return ""
	}
	return filepath.Clean(filepath.Join(base, root))
}

func loadFacadeOutputSchema(ref string, baseDirs ...string) (*genai.Schema, error) {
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
		if strings.Contains(err.Error(), "path escapes scope root") {
			return nil, err
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return config.LoadOutputSchema("", ref)
}

func derefFloat64(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

var facadeSpawnToolCarveOut = map[string]bool{
	"spawn_agent":        true,
	"spawn_remote_agent": true,
}

func selectFacadeSubagentTools(spec config.SubagentSpec, rootTools, candidateTools []adktool.Tool, hasMemory bool) ([]adktool.Tool, error) {
	if spec.Tools == nil {
		out := make([]adktool.Tool, 0, len(rootTools))
		for _, t := range rootTools {
			if t == nil || facadeSpawnToolCarveOut[t.Name()] {
				continue
			}
			out = append(out, t)
		}
		return out, nil
	}
	if len(spec.Tools) == 0 {
		return nil, nil
	}
	byName := make(map[string]adktool.Tool, len(candidateTools))
	for _, t := range candidateTools {
		if t != nil {
			byName[t.Name()] = t
		}
	}
	out := make([]adktool.Tool, 0, len(spec.Tools))
	for _, name := range spec.Tools {
		t, ok := byName[name]
		if !ok {
			if hasMemory && IsMemoryToolName(name) {
				continue
			}
			return nil, fmt.Errorf("agent: subagent %q: unknown tool %q (not among the %d available tools)", spec.Name, name, len(candidateTools))
		}
		out = append(out, t)
	}
	return out, nil
}

func selectFacadeSubagentToolsets(ctx context.Context, spec config.SubagentSpec, rootToolsets []adktool.Toolset) ([]adktool.Toolset, error) {
	if len(rootToolsets) == 0 {
		if len(spec.MCPTools) > 0 {
			return nil, fmt.Errorf("agent: subagent %q: unknown mcp server %q", spec.Name, spec.MCPTools[0].Server)
		}
		return nil, nil
	}
	var skillSets, mcpSets []adktool.Toolset
	for _, ts := range rootToolsets {
		if ts == nil {
			continue
		}
		if ts.Name() == "skill_toolset" {
			skillSets = append(skillSets, ts)
		} else {
			mcpSets = append(mcpSets, ts)
		}
	}
	if len(spec.Skills) > 0 && len(skillSets) > 0 {
		return nil, fmt.Errorf("agent: subagent %q declares skills subset %v; skill scoping requires compose.Run (or OneShotConfig.SubagentToolsets)", spec.Name, spec.Skills)
	}

	mcpToolsByServer := make(map[string][]string, len(spec.MCPTools))
	for _, mt := range spec.MCPTools {
		if !hasMatchingFacadeToolset(mcpSets, mt.Server) {
			return nil, fmt.Errorf("agent: subagent %q: unknown mcp server %q", spec.Name, mt.Server)
		}
		mcpToolsByServer[mt.Server] = mt.Tools
	}

	takeToolset := func(ts adktool.Toolset, serverName string) (adktool.Toolset, error) {
		allowed, hasFilter := lookupFacadeServerAllowlist(mcpToolsByServer, ts.Name(), serverName)
		if !hasFilter {
			return ts, nil
		}
		if len(allowed) == 0 {
			return nil, nil
		}
		srv := serverName
		if srv == "" {
			srv = ts.Name()
		}
		tsTools, err := ts.Tools(facadeReadonlyCtx{Context: ctx})
		if err != nil {
			return nil, fmt.Errorf("agent: subagent %q: failed to list tools on toolset %q: %w", spec.Name, ts.Name(), err)
		}
		for _, want := range allowed {
			matched := false
			for _, t := range tsTools {
				if t != nil && matchesFacadeMCPTool(t.Name(), srv, []string{want}) {
					matched = true
					break
				}
			}
			if !matched {
				return nil, fmt.Errorf("agent: subagent %q: mcp_tools server %q has no tool matching %q", spec.Name, srv, want)
			}
		}
		return &facadeFilteredToolset{inner: ts, server: srv, allowed: allowed}, nil
	}

	var out []adktool.Toolset
	switch {
	case spec.MCP == nil && len(spec.MCPTools) > 0:
		for _, mt := range spec.MCPTools {
			for _, ts := range mcpSets {
				if matchesFacadeMCPServer(ts.Name(), mt.Server) {
					filtered, err := takeToolset(ts, mt.Server)
					if err != nil {
						return nil, err
					}
					if filtered != nil {
						out = append(out, filtered)
					}
				}
			}
		}
	case spec.MCP == nil:
		out = append(out, mcpSets...)
	case len(spec.MCP) == 0:
		// Explicit empty mcp: [] withholds MCP/custom toolsets.
	default:
		for _, name := range spec.MCP {
			matched := false
			for _, ts := range mcpSets {
				if matchesFacadeMCPServer(ts.Name(), name) {
					filtered, err := takeToolset(ts, name)
					if err != nil {
						return nil, err
					}
					if filtered != nil {
						out = append(out, filtered)
					}
					matched = true
				}
			}
			if !matched {
				return nil, fmt.Errorf("agent: subagent %q: unknown mcp server %q", spec.Name, name)
			}
		}
	}

	if spec.Skills == nil {
		out = append(out, skillSets...)
	}
	return out, nil
}

func matchesFacadeMCPServer(tsName, serverName string) bool {
	if tsName == serverName {
		return true
	}
	sanitized := sanitizeFacadeServerName(serverName)
	if tsName == sanitized {
		return true
	}
	if base, ok := strings.CutSuffix(tsName, "_mcp_tool_set"); ok {
		return base == serverName || base == sanitized
	}
	if base, ok := strings.CutSuffix(tsName, "_toolset"); ok {
		return base == serverName || base == sanitized
	}
	return false
}

func checkFacadeSubagentCapability(
	ctx context.Context,
	spec config.SubagentSpec,
	policies []config.ToolPolicyConfig,
	subTools []adktool.Tool,
	subToolsets []adktool.Toolset,
) error {
	if (spec.Capability != config.CapabilityReadOnly && spec.Capability != "diagnoser") || spec.EffectiveMode() == config.SubagentModeSingleTurn {
		return nil
	}
	for _, t := range subTools {
		if t == nil {
			continue
		}
		if !isFacadeToolReadOnly(t, policies) {
			return fmt.Errorf("agent: subagent %q: capability %q forbids mutating built-in tool %q; drop it or declare capability: %q", spec.Name, spec.Capability, t.Name(), config.CapabilityChangeExecutor)
		}
	}
	for _, ts := range subToolsets {
		if ts == nil || ts.Name() == "skill_toolset" {
			continue
		}
		tsTools, err := ts.Tools(facadeReadonlyCtx{Context: ctx})
		if err != nil {
			return fmt.Errorf("agent: subagent %q: capability %q: failed to list tools on toolset %q: %w", spec.Name, spec.Capability, ts.Name(), err)
		}
		for _, t := range tsTools {
			if t == nil {
				continue
			}
			if !isFacadeToolReadOnly(t, policies) {
				return fmt.Errorf("agent: subagent %q: capability %q forbids mutating tool %q on toolset %q; narrow tools to read-only or declare capability: %q", spec.Name, spec.Capability, t.Name(), ts.Name(), config.CapabilityChangeExecutor)
			}
		}
	}
	return nil
}

func isFacadeToolReadOnly(t adktool.Tool, policies []config.ToolPolicyConfig) bool {
	if mutating, ok := lookupToolMutatingPolicy(t.Name(), policies); ok {
		return !mutating
	}
	return tools.IsReadOnlyTool(t)
}

func lookupToolMutatingPolicy(toolName string, policies []config.ToolPolicyConfig) (bool, bool) {
	toolName = strings.TrimSpace(toolName)
	isBuiltin := permissions.IsBuiltinTool(toolName)
	for i := len(policies) - 1; i >= 0; i-- {
		p := policies[i]
		name := strings.TrimSpace(p.Name)
		if p.Mutating == nil || name == "" {
			continue
		}
		if name == toolName || (!isBuiltin && strings.HasSuffix(toolName, "_"+name)) {
			return *p.Mutating, true
		}
	}
	return false, false
}

func loadFacadeDirConfig(projectRoot, agentsDir string) (*config.Config, error) {
	cfgFile := filepath.Join(agentsDir, config.ConfigFileName)
	if _, err := os.Stat(cfgFile); errors.Is(err, fs.ErrNotExist) {
		for _, dir := range []string{projectRoot, agentsDir} {
			if dir == "" {
				continue
			}
			if _, werr := os.Stat(filepath.Join(dir, "workload.yaml")); werr == nil {
				return config.LoadWorkloadConfig(dir)
			}
		}
	}
	return config.Load(agentsDir)
}

type facadeFilteredToolset struct {
	inner   adktool.Toolset
	server  string
	allowed []string
}

func (f *facadeFilteredToolset) Name() string                   { return f.inner.Name() }
func (f *facadeFilteredToolset) UnwrapToolset() adktool.Toolset { return f.inner }

func (f *facadeFilteredToolset) Tools(ctx adkagent.ReadonlyContext) ([]adktool.Tool, error) {
	all, err := f.inner.Tools(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]adktool.Tool, 0, len(all))
	for _, t := range all {
		if t != nil && matchesFacadeMCPTool(t.Name(), f.server, f.allowed) {
			out = append(out, t)
		}
	}
	return out, nil
}

func hasMatchingFacadeToolset(sets []adktool.Toolset, server string) bool {
	for _, ts := range sets {
		if ts != nil && matchesFacadeMCPServer(ts.Name(), server) {
			return true
		}
	}
	return false
}

func lookupFacadeServerAllowlist(byServer map[string][]string, tsName, serverName string) ([]string, bool) {
	if serverName != "" {
		if list, ok := byServer[serverName]; ok {
			return list, true
		}
	}
	for srv, list := range byServer {
		if matchesFacadeMCPServer(tsName, srv) {
			return list, true
		}
	}
	return nil, false
}

func matchesFacadeMCPTool(toolName, server string, allowed []string) bool {
	prefix := sanitizeFacadeServerName(server) + "_"
	rawPrefix := server + "_"
	for _, a := range allowed {
		want := strings.TrimSpace(a)
		if want == "" {
			continue
		}
		if toolName == want || toolName == prefix+want || toolName == rawPrefix+want {
			return true
		}
	}
	return false
}

func sanitizeFacadeServerName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

type facadeReadonlyCtx struct{ context.Context }

func (facadeReadonlyCtx) UserContent() *genai.Content          { return nil }
func (facadeReadonlyCtx) InvocationID() string                 { return "" }
func (facadeReadonlyCtx) AgentName() string                    { return "" }
func (facadeReadonlyCtx) UserID() string                       { return "" }
func (facadeReadonlyCtx) AppName() string                      { return "" }
func (facadeReadonlyCtx) SessionID() string                    { return "" }
func (facadeReadonlyCtx) Branch() string                       { return "" }
func (facadeReadonlyCtx) ReadonlyState() session.ReadonlyState { return facadeEmptyState{} }

type facadeEmptyState struct{}

func (facadeEmptyState) Get(string) (any, error) { return nil, session.ErrStateKeyNotExist }
func (facadeEmptyState) All() iter.Seq2[string, any] {
	return func(yield func(string, any) bool) {}
}

func mergeUniqueTools(primary, secondary []adktool.Tool) []adktool.Tool {
	seen := make(map[string]bool, len(primary)+len(secondary))
	var out []adktool.Tool
	for _, t := range primary {
		if t == nil || seen[t.Name()] {
			continue
		}
		seen[t.Name()] = true
		out = append(out, t)
	}
	for _, t := range secondary {
		if t == nil || seen[t.Name()] {
			continue
		}
		seen[t.Name()] = true
		out = append(out, t)
	}
	return out
}

func readDirInstruction(projectRoot, agentsDir string) (string, error) {
	var paths []string
	if projectRoot != "" {
		paths = append(paths, filepath.Join(projectRoot, "AGENTS.md"))
	}
	if agentsDir != "" && agentsDir != projectRoot {
		paths = append(paths, filepath.Join(agentsDir, "AGENTS.md"))
	}
	var sections []string
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return "", fmt.Errorf("agent: read instruction %q: %w", p, err)
		}
		if trimmed := strings.TrimSpace(string(data)); trimmed != "" {
			sections = append(sections, trimmed)
		}
	}
	if len(sections) == 0 && projectRoot != "" {
		if data, err := os.ReadFile(filepath.Join(projectRoot, "coordinator.md")); err == nil {
			if trimmed := strings.TrimSpace(string(data)); trimmed != "" {
				sections = append(sections, trimmed)
			}
		}
	}
	return strings.Join(sections, "\n\n"), nil
}

func buildFacadeAgentOptions(
	cfg OneShotConfig,
	loadedCfg *config.Config,
	backend string,
	gate *permissions.Gate,
	tracker *usage.Tracker,
	pricingCatalog *pricing.Catalog,
	rootTools []adktool.Tool,
	rootToolsets []adktool.Toolset,
	subagents []*Agent,
	userInst, replacePrompt, appendPrompt string,
	memRouter *memory.Router,
	memSettings MemorySettings,
	durableOpts []Option,
	dailySpendSource func(context.Context) (float64, error),
) []Option {
	opts := []Option{
		WithMode(ModeAutonomous),
		WithGate(gate),
		WithUsageTracker(tracker),
		WithPricingCatalog(pricingCatalog),
		WithBillingBackend(backend),
		WithCostCeiling(CostCeiling{
			MaxTurnUSD:    derefFloat64(loadedCfg.Agent.MaxTurnCostUSD),
			MaxSessionUSD: derefFloat64(loadedCfg.Agent.MaxSessionCostUSD),
			MaxDailyUSD:   derefFloat64(loadedCfg.Agent.MaxDailyCostUSD),
		}),
		WithCompactor(buildFacadeCompactor(loadedCfg.Compaction)),
		WithMemory(memRouter, memSettings),
		WithThinkingLevel(loadedCfg.Model.ThinkingLevel),
	}
	opts = appendFacadeGuardrailOptions(opts, loadedCfg)
	if loadedCfg.Agent.MaxWallclockSeconds > 0 {
		opts = append(opts, WithMaxWallclock(time.Duration(loadedCfg.Agent.MaxWallclockSeconds)*time.Second))
	}
	if loadedCfg.Agent.MaxSteps > 0 {
		opts = append(opts, WithMaxSteps(loadedCfg.Agent.MaxSteps))
	}
	if loadedCfg.Agent.FinalReport {
		opts = append(opts, WithFinalReport(true))
	}
	name := cfg.Name
	if name == "" && loadedCfg.Agent.DisplayName != "" {
		name = loadedCfg.Agent.DisplayName
	}
	if name != "" {
		opts = append(opts, WithName(name))
	}
	desc := cfg.Description
	if desc == "" && loadedCfg.Agent.Description != "" {
		desc = loadedCfg.Agent.Description
	}
	if desc != "" {
		opts = append(opts, WithDescription(desc))
	}
	if replacePrompt != "" {
		opts = append(opts, WithInstruction(replacePrompt))
	}
	if userInst != "" {
		opts = append(opts, WithUserInstruction(userInst))
	}
	if appendPrompt != "" {
		opts = append(opts, WithExtraInstruction(appendPrompt))
	}
	if len(rootTools) > 0 {
		opts = append(opts, WithTools(rootTools))
	}
	if len(rootToolsets) > 0 {
		opts = append(opts, WithToolsets(rootToolsets))
	}
	if len(subagents) > 0 {
		opts = append(opts, WithSubagents(subagents))
	}
	if cfg.SessionService != nil {
		opts = append(opts, WithSessionService(cfg.SessionService))
	}
	if cfg.EventLog != nil {
		opts = append(opts, WithEventLog(cfg.EventLog))
	}
	if dailySpendSource != nil {
		opts = append(opts, WithDailySpendSource(dailySpendSource))
	}
	if cfg.SessionID != "" {
		opts = append(opts, WithSession(defaultUserID, cfg.SessionID))
	}
	opts = append(opts, durableOpts...)
	opts = append(opts, cfg.AgentOptions...)
	return opts
}

func facadeDailySpendSource(cfg OneShotConfig, appNameRef *atomic.Pointer[string]) func(context.Context) (float64, error) {
	resolveApp := func() string {
		if appNameRef != nil {
			if p := appNameRef.Load(); p != nil && *p != "" {
				return *p
			}
		}
		return DefaultAppName
	}
	if cfg.EventLog != nil && cfg.EventLog.Spend != nil {
		spendStore := cfg.EventLog.Spend
		return func(callCtx context.Context) (float64, error) {
			return facadeDurableSpendTotal(callCtx, spendStore, resolveApp())
		}
	}
	return func(context.Context) (float64, error) {
		return SharedDailySpendUSD(resolveApp()), nil
	}
}

const (
	facadeSpendWriteTimeout      = 10 * time.Second
	maxFacadePendingSpendRecords = 10_000
	maxFacadePendingFlushBatch   = 64
	maxFacadeConsecutiveFlushErr = 3
)

type facadeDailySpendEntry struct {
	at      time.Time
	costUSD float64
}

type facadeDailySpendLedger struct {
	mu           sync.Mutex
	entriesByApp map[string][]facadeDailySpendEntry
	now          func() time.Time
}

var defaultFacadeDailySpend = &facadeDailySpendLedger{now: time.Now}

// RecordSharedDailySpend records a billed turn in the process-wide in-memory
// rolling 24-hour ledger for app (#1275). Shared between RunOneShot and
// pkg/compose's default no-store DailySpendLedger so both APIs enforce one
// process-wide cap when no durable SpendStore is configured.
func RecordSharedDailySpend(app string, turn usage.Turn) {
	defaultFacadeDailySpend.recordForApp(app, turn)
}

// SharedDailySpendUSD returns rolling 24-hour spend for app from the
// process-wide in-memory ledger (#1275).
func SharedDailySpendUSD(app string) float64 {
	return defaultFacadeDailySpend.totalForApp(app)
}

func (l *facadeDailySpendLedger) currentTime() time.Time {
	if l.now == nil {
		return time.Now().UTC()
	}
	return l.now().UTC()
}

func (l *facadeDailySpendLedger) recordForApp(app string, turn usage.Turn) {
	if turn.CostUSD <= 0 {
		return
	}
	if app == "" {
		app = DefaultAppName
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.currentTime()
	at := turn.At.UTC()
	if at.IsZero() {
		at = now
	}
	cutoff := now.Add(-DailyCostWindow)
	l.pruneAppLocked(app, cutoff)
	if !at.Before(cutoff) {
		if l.entriesByApp == nil {
			l.entriesByApp = make(map[string][]facadeDailySpendEntry)
		}
		l.entriesByApp[app] = append(l.entriesByApp[app], facadeDailySpendEntry{at: at, costUSD: turn.CostUSD})
	}
}

func (l *facadeDailySpendLedger) totalForApp(app string) float64 {
	if app == "" {
		app = DefaultAppName
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := l.currentTime().Add(-DailyCostWindow)
	l.pruneAppLocked(app, cutoff)
	var sum float64
	for _, e := range l.entriesByApp[app] {
		sum += e.costUSD
	}
	return sum
}

func (l *facadeDailySpendLedger) reset() {
	l.mu.Lock()
	l.entriesByApp = nil
	l.now = time.Now
	l.mu.Unlock()
}

func (l *facadeDailySpendLedger) pruneAppLocked(app string, cutoff time.Time) {
	entries := l.entriesByApp[app]
	if len(entries) == 0 {
		return
	}
	kept := entries[:0]
	for _, e := range entries {
		if !e.at.Before(cutoff) {
			kept = append(kept, e)
		}
	}
	if len(kept) == 0 {
		delete(l.entriesByApp, app)
		return
	}
	l.entriesByApp[app] = kept
}

type facadePendingSpend struct {
	id   uint64
	app  string
	user string
	sid  string
	rec  eventlog.SpendRecord
}

// facadeStorePending isolates retry synchronization and pending-count tracking
// to one *eventlog.SpendStore so reads/retries on one store never block another.
type facadeStorePending struct {
	flushMu      sync.Mutex
	mu           sync.Mutex
	nextID       uint64
	pendingCount atomic.Int64
	items        []facadePendingSpend
}

type facadePendingSpendStore struct {
	mu           sync.Mutex
	nextWriteSeq atomic.Uint64
	byStore      map[*eventlog.SpendStore]*facadeStorePending
}

var facadePendingSpendBuf = &facadePendingSpendStore{}

func (p *facadePendingSpendStore) bucket(store *eventlog.SpendStore, create bool) *facadeStorePending {
	p.mu.Lock()
	defer p.mu.Unlock()
	if b, ok := p.byStore[store]; ok {
		return b
	}
	if !create {
		return nil
	}
	if p.byStore == nil {
		p.byStore = make(map[*eventlog.SpendStore]*facadeStorePending)
	}
	b := &facadeStorePending{}
	p.byStore[store] = b
	return b
}

func (p *facadePendingSpendStore) add(store *eventlog.SpendStore, app, user, sid string, rec eventlog.SpendRecord) {
	b := p.bucket(store, true)
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.items) >= maxFacadePendingSpendRecords {
		dropped := b.items[0]
		b.items = b.items[1:]
		slog.Warn("agent: pending facade spend buffer full; dropping oldest record",
			"session", dropped.sid, "cost_usd", dropped.rec.CostUSD, "limit", maxFacadePendingSpendRecords)
	}
	b.nextID++
	b.items = append(b.items, facadePendingSpend{
		id:   b.nextID,
		app:  app,
		user: user,
		sid:  sid,
		rec:  rec,
	})
	b.pendingCount.Store(int64(len(b.items)))
}

func (p *facadePendingSpendStore) flush(ctx context.Context, store *eventlog.SpendStore) {
	if store == nil {
		return
	}
	b := p.bucket(store, false)
	if b == nil || b.pendingCount.Load() == 0 {
		return
	}
	b.flushMu.Lock()
	defer b.flushMu.Unlock()
	b.flushLocked(ctx, store)
}

// flushLocked retries buffered writes while the caller holds b.flushMu.
// Strict lock order is b.flushMu -> b.mu; b.mu is never held across store I/O.
// Makes bounded non-head-of-line progress: a single failing record is retained
// and rotated to the tail while subsequent writable records continue flushing,
// stopping after maxFacadeConsecutiveFlushErr consecutive errors so a full DB
// outage never hammers storage.
func (b *facadeStorePending) flushLocked(ctx context.Context, store *eventlog.SpendStore) {
	b.mu.Lock()
	snap := append([]facadePendingSpend(nil), b.items...)
	b.mu.Unlock()
	if len(snap) == 0 {
		return
	}
	limit := len(snap)
	if limit > maxFacadePendingFlushBatch {
		limit = maxFacadePendingFlushBatch
	}
	flushed := make(map[uint64]bool, limit)
	failed := make(map[uint64]bool)
	consecutiveErrs := 0
	for _, item := range snap[:limit] {
		if err := store.Append(ctx, item.app, item.user, item.sid, item.rec); err != nil {
			failed[item.id] = true
			consecutiveErrs++
			if consecutiveErrs >= maxFacadeConsecutiveFlushErr {
				break
			}
			continue
		}
		consecutiveErrs = 0
		flushed[item.id] = true
	}
	if len(flushed) == 0 && len(failed) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	kept := make([]facadePendingSpend, 0, len(b.items))
	var rotated []facadePendingSpend
	for _, item := range b.items {
		if flushed[item.id] {
			continue
		}
		if failed[item.id] {
			rotated = append(rotated, item)
			continue
		}
		kept = append(kept, item)
	}
	kept = append(kept, rotated...)
	if len(kept) == 0 {
		b.items = nil
	} else {
		b.items = kept
	}
	b.pendingCount.Store(int64(len(b.items)))
}

// sumSince sums buffered spend for app inside [cutoff, now]. It does NOT drop
// expired records from b.items so durable spend history is still retried by
// flushLocked once writes recover (#1275).
func (b *facadeStorePending) sumSince(app string, cutoff time.Time) float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	var sum float64
	for _, item := range b.items {
		if item.app != app {
			continue
		}
		if !item.rec.At.IsZero() && item.rec.At.UTC().Before(cutoff) {
			continue
		}
		sum += item.rec.CostUSD
	}
	return sum
}

func (p *facadePendingSpendStore) total(ctx context.Context, store *eventlog.SpendStore, app string) (float64, error) {
	b := p.bucket(store, false)
	// Fast path: when no failed writes are buffered for this store, query
	// SpendStore directly without acquiring b.flushMu.
	if b == nil || b.pendingCount.Load() == 0 {
		cutoff := time.Now().UTC().Add(-DailyCostWindow)
		st, err := store.FoldSince(ctx, app, cutoff)
		if err != nil {
			return 0, err
		}
		b = p.bucket(store, false)
		if b == nil || b.pendingCount.Load() == 0 {
			return st.Session.CostUSD, nil
		}
	}
	b.flushMu.Lock()
	defer b.flushMu.Unlock()
	b.flushLocked(ctx, store)
	cutoff := time.Now().UTC().Add(-DailyCostWindow)
	st, err := store.FoldSince(ctx, app, cutoff)
	if err != nil {
		return 0, err
	}
	return st.Session.CostUSD + b.sumSince(app, cutoff), nil
}

func facadeDurableSpendTotal(ctx context.Context, store *eventlog.SpendStore, app string) (float64, error) {
	if store == nil {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return facadePendingSpendBuf.total(ctx, store, app)
}

func wireFacadeSpendLedger(ctx context.Context, store *eventlog.SpendStore, tracker *usage.Tracker, app, user, sid string) func() {
	if store == nil || tracker == nil {
		return func() {}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	baseCtx := context.WithoutCancel(ctx)
	return tracker.PushOnTurn(func(turn usage.Turn) {
		writeCtx, cancel := context.WithTimeout(baseCtx, facadeSpendWriteTimeout)
		defer cancel()
		at := turn.At.UTC()
		if at.IsZero() {
			at = time.Now().UTC()
		}
		rec := eventlog.SpendRecord{
			EventID:                  turn.EventID,
			Author:                   turn.Model,
			Model:                    turn.Model,
			RequestedModel:           turn.RequestedModel,
			Backend:                  turn.Backend,
			Side:                     turn.Side,
			Tokens:                   int64(turn.InputTokens + turn.OutputTokens + turn.ThoughtsTokens),
			InputTokens:              int64(turn.InputTokens),
			CachedInputTokens:        int64(turn.CachedInputTokens),
			CacheCreationInputTokens: int64(turn.CacheCreationInputTokens),
			OutputTokens:             int64(turn.OutputTokens),
			ThoughtsTokens:           int64(turn.ThoughtsTokens),
			ToolUseTokens:            int64(turn.ToolUseTokens),
			CostUSD:                  turn.CostUSD,
			Unpriced:                 turn.Unpriced,
			At:                       at,
		}
		if rec.EventID == "" {
			// Synthesize a deterministic per-write key before the first Append
			// so a retry after an ambiguous write timeout deduplicates cleanly
			// on idx_budget_spend_event (#1275).
			rec.EventID = fmt.Sprintf("facade-spend-%d-%d-%d", os.Getpid(), at.UnixNano(), facadePendingSpendBuf.nextWriteSeq.Add(1))
		}
		// Persist the current charge first so a slow pending backlog cannot
		// exhaust writeCtx before this charge reaches durable storage (#1275).
		if err := store.Append(writeCtx, app, user, sid, rec); err != nil {
			slog.Warn("agent: facade spend ledger append failed; buffering pending spend for retry",
				"session", sid, "model", turn.Model, "event_id", rec.EventID, "err", err)
			facadePendingSpendBuf.add(store, app, user, sid, rec)
			return
		}
		if writeCtx.Err() == nil {
			facadePendingSpendBuf.flush(writeCtx, store)
		}
	})
}

func buildFacadeCompactor(cc config.CompactionConfig) *DefaultCompactor {
	threshold := DefaultCompactionThreshold
	tierThresholds := modeltier.DefaultCompactionThresholds()
	if cc.Threshold != nil {
		threshold = *cc.Threshold
		tierThresholds = map[string]float64{}
	}
	for tier, v := range cc.ThresholdByTier {
		tierThresholds[tier] = v
	}
	return &DefaultCompactor{
		Threshold:       threshold,
		ThresholdByTier: tierThresholds,
	}
}

func appendFacadeGuardrailOptions(opts []Option, loadedCfg *config.Config) []Option {
	newWatchdog := func() *watchdog.DefaultWatchdog {
		w := watchdog.NewDefaultWatchdog()
		configureFacadeProgressGuard(w, loadedCfg.Safety.ProgressGuard)
		return w
	}
	switch loadedCfg.Safety.Watchdog {
	case "", config.WatchdogEnforce:
		opts = append(opts, WithWatchdog(newWatchdog(), nil), WithWatchdogFeedback(), WithWatchdogEnforce())
	case config.WatchdogFeedback:
		opts = append(opts, WithWatchdog(newWatchdog(), nil), WithWatchdogFeedback())
	case config.WatchdogWarn:
		opts = append(opts, WithWatchdog(newWatchdog(), nil))
	case config.WatchdogOff:
	}

	switch loadedCfg.Checkpoint.Mode {
	case config.CheckpointModeModel:
		opts = append(opts, WithCheckpointer(NewDefaultCheckpointer()))
	case config.CheckpointModeOperator:
		opts = append(opts, WithCheckpointer(NewDefaultCheckpointer()), WithoutMarkTaskDoneTool())
	case config.CheckpointModeOff:
		opts = append(opts, WithoutMarkTaskDoneTool())
	}
	return opts
}

func configureFacadeProgressGuard(w *watchdog.DefaultWatchdog, pg *config.ProgressGuardConfig) {
	if w == nil || pg == nil {
		return
	}
	warnUSD := watchdog.DefaultNoProgressWarnCostUSD
	maxUSD := 0.0
	minTurns := watchdog.DefaultNoProgressMinTurns
	if pg.MaxCostUSD != nil {
		maxUSD = *pg.MaxCostUSD
	}
	if pg.WarnCostUSD != nil {
		warnUSD = *pg.WarnCostUSD
	} else if maxUSD > 0 && warnUSD >= maxUSD {
		warnUSD = maxUSD / 2
	}
	if pg.MinTurns != nil {
		minTurns = *pg.MinTurns
	}
	w.ConfigureSpendWithoutProgress(warnUSD, maxUSD, minTurns)
}

func collectFacadeTurn(
	ctx context.Context,
	a *Agent,
	prompt string,
	tracker *usage.Tracker,
	modelName string,
) (*OneShotResult, error) {
	var (
		sb           strings.Builder
		lastTurnText string
		lastOutput   any
		tap          usage.TurnTap
	)
	for ev, err := range a.Run(WithOperatorTask(ctx, prompt), prompt) {
		if err != nil {
			return nil, err
		}
		if ev != nil && ev.Output != nil {
			lastOutput = ev.Output
		}
		if turnText := extractEventText(ev); turnText != "" {
			lastTurnText = turnText
		}
		collectFinalText(&sb, ev)
		tap.Observe(ev)
		if turnUsage, ok := tap.Commit(ev); ok {
			billedModel, rate := a.resolvePrice(turnUsage.ModelVersion, modelName)
			turnUsage.RequestedModel = modelName
			tracker.AppendUsage(billedModel, turnUsage, rate)
		}
	}

	text := strings.TrimSpace(sb.String())
	output := extractStructuredOutput(lastOutput, lastTurnText, text)
	return &OneShotResult{
		Text:      text,
		Output:    output,
		SessionID: a.SessionID(),
		Usage:     tracker.Totals(),
	}, nil
}

func extractEventText(ev *session.Event) string {
	if ev == nil || ev.Content == nil || ev.Partial {
		return ""
	}
	var b strings.Builder
	for _, p := range ev.Content.Parts {
		if p == nil || p.Text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(p.Text)
	}
	return strings.TrimSpace(b.String())
}

func extractStructuredOutput(lastOutput any, lastTurnText, fullText string) map[string]any {
	if m, ok := facadeToMap(lastOutput); ok && len(m) > 0 {
		return m
	}
	for _, candidate := range []string{lastTurnText, fullText} {
		trimmed := strings.TrimSpace(candidate)
		if !strings.HasPrefix(trimmed, "{") || !strings.HasSuffix(trimmed, "}") {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(trimmed), &m); err == nil && m != nil {
			return m
		}
	}
	return nil
}

func facadeToMap(v any) (map[string]any, bool) {
	if v == nil {
		return nil, false
	}
	if m, ok := v.(map[string]any); ok {
		return m, true
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, false
	}
	return m, true
}
