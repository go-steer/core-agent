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
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/go-steer/core-agent/v3/pkg/config"
)

// ToolClass classifies a tool's side-effect posture for the durable
// write gate and recorded-effect outbox (#1400).
//
// Zero value is ClassMutating (DefaultClass) so any unclassified tool
// fails closed as mutating.
type ToolClass int

const (
	// ClassMutating tools get intent/completion records in the session
	// outbox, require operator approval under require_approval, and are
	// refused when the session has an unacknowledged dangling effect.
	ClassMutating ToolClass = iota

	// ClassReadOnly tools do not mutate external state and never pay the
	// write-gate park or outbox replay check.
	ClassReadOnly

	// ClassSpawning tools start synchronous sub-runs whose inner tool
	// calls are governed by the sub-run's own outbox and write gate.
	ClassSpawning

	// DefaultClass is the fail-closed default for any unknown tool.
	DefaultClass = ClassMutating
)

// String renders ToolClass for diagnostics and logs.
func (c ToolClass) String() string {
	switch c {
	case ClassReadOnly:
		return "read_only"
	case ClassSpawning:
		return "spawning"
	default:
		return "mutating"
	}
}

// MutatingMode configures how the write gate handles mutating tool calls
// (hitl_policy.on_mutation).
type MutatingMode string

const (
	// MutatingModeRequireApproval parks mutating calls for operator approval.
	MutatingModeRequireApproval MutatingMode = "require_approval"
	// MutatingModeApply executes mutating calls without operator approval
	// after policy/plan-first checks pass.
	MutatingModeApply MutatingMode = "apply"
	// MutatingModeDryRun refuses mutating execution and reports what would
	// have been called.
	MutatingModeDryRun MutatingMode = "dry_run"
)

// Valid reports whether m is a recognized MutatingMode.
func (m MutatingMode) Valid() bool {
	switch m {
	case MutatingModeRequireApproval, MutatingModeApply, MutatingModeDryRun:
		return true
	default:
		return false
	}
}

// MutatingDecision is the outcome of a mutating tool policy check.
type MutatingDecision int

const (
	// MutatingDeny refuses the call outright.
	MutatingDeny MutatingDecision = iota
	// MutatingPark requires durable operator approval before execution.
	MutatingPark
	// MutatingAllow permits execution without parking.
	MutatingAllow
)

// ErrApprovalRequired reports that policy has no objection to a mutating
// tool call but that the call may not proceed until an operator approves
// it. It is the "ask a human" answer, not a denial, and it is the only
// non-denial answer CheckMutatingToolCall gives under require_approval.
var ErrApprovalRequired = errors.New("permissions: mutating tool call requires operator approval")

// ErrGrantScopeRefused reports that an operator's verdict on a mutating
// tool call came back with a grant scope broader than "this one call".
// See RecordMutationVerdict.
var ErrGrantScopeRefused = errors.New("permissions: grant scope not admissible for a mutating tool")

// engineControlCalls are ADK and runtime control-flow function calls,
// never external tool effects. They are unconditionally ClassReadOnly
// and cannot be overridden by configuration.
var engineControlCalls = map[string]bool{
	"adk_request_input":        true,
	"adk_request_credential":   true,
	"adk_request_confirmation": true,
	"finish_task":              true,
	"mark_task_done":           true,
	"transfer_to_agent":        true,
	"task_completed":           true,
	"exit_loop":                true,
	"pause_session":            true,
	"request_operator_input":   true,
}

// IsEngineControlCall reports whether name is an engine or harness
// control-flow function call rather than an external tool effect.
func IsEngineControlCall(name string) bool {
	return engineControlCalls[strings.TrimSpace(name)]
}

// builtinToolClasses classifies core-agent's built-in tools and mast's
// orchestration tools. Anything absent from this table defaults to
// ClassMutating.
var builtinToolClasses = map[string]ToolClass{
	// Read-only built-in tools.
	"read_file":              ClassReadOnly,
	"read_many_files":        ClassReadOnly,
	"view_file_outline":      ClassReadOnly,
	"grep":                   ClassReadOnly,
	"glob":                   ClassReadOnly,
	"stat":                   ClassReadOnly,
	"list_dir":               ClassReadOnly,
	"json_query":             ClassReadOnly,
	"todo":                   ClassReadOnly,
	"record_plan":            ClassReadOnly,
	"wait_and_verify":        ClassReadOnly,
	"ask_user":               ClassReadOnly,
	"retrieve_raw":           ClassReadOnly,
	"list_skills":            ClassReadOnly,
	"load_skill":             ClassReadOnly,
	"load_skill_resource":    ClassReadOnly,
	"read_skill_resource":    ClassReadOnly,
	"schedule_next_turn":     ClassReadOnly,
	"report_done":            ClassReadOnly,
	"return_result":          ClassReadOnly,
	"check_subagent":         ClassReadOnly,
	"list_subagents":         ClassReadOnly,
	"read_subagent_logs":     ClassReadOnly,
	"check_agent":            ClassReadOnly,
	"list_agents":            ClassReadOnly,
	"read_agent_logs":        ClassReadOnly,
	"request_operator_input": ClassReadOnly,
	"sciontool_status":       ClassReadOnly,
	"vcs_capabilities":       ClassReadOnly,
	"vcs_clone":              ClassReadOnly,
	"vcs_status":             ClassReadOnly,
	"vcs_diff":               ClassReadOnly,
	"vcs_log":                ClassReadOnly,
	"vcs_proposal_view":      ClassReadOnly,
	"vcs_proposal_list":      ClassReadOnly,
	"recall_memory":          ClassReadOnly,

	// Spawning tools (synchronous or background sub-runs whose inner
	// mutating calls are governed by the sub-run's own gate/outbox).
	"task":                     ClassSpawning,
	"single_turn":              ClassSpawning,
	"spawn_subagent":           ClassSpawning,
	"spawn_agent":              ClassSpawning,
	"invoke_specialist":        ClassSpawning,
	"run_shape_llm_router":     ClassSpawning,
	"run_shape_fan_out_fan_in": ClassSpawning,

	// Mutating built-in and remote tools.
	"write_file":           ClassMutating,
	"edit_file":            ClassMutating,
	"delete_file":          ClassMutating,
	"bash":                 ClassMutating,
	"fetch_url":            ClassMutating,
	"alert":                ClassMutating,
	"spawn_remote_agent":   ClassMutating,
	"invoke_remote_agent":  ClassMutating,
	"call_peer":            ClassMutating,
	"stop_subagent":        ClassMutating,
	"stop_agent":           ClassMutating,
	"send_message":         ClassMutating,
	"vcs_commit":           ClassMutating,
	"vcs_publish":          ClassMutating,
	"vcs_propose":          ClassMutating,
	"vcs_proposal_comment": ClassMutating,
	"persist_memory":       ClassMutating,
	"forget_memory":        ClassMutating,
}

// DefaultToolClass returns the built-in ToolClass for name. Engine
// control calls are always ClassReadOnly; known built-ins return their
// registered class; unknown tools return DefaultClass (ClassMutating).
func DefaultToolClass(name string) ToolClass {
	name = strings.TrimSpace(name)
	if IsEngineControlCall(name) {
		return ClassReadOnly
	}
	if c, ok := builtinToolClasses[name]; ok {
		return c
	}
	return DefaultClass
}

// MCPToolClass returns the ToolClass for an MCP tool given its server's
// readOnlyHint annotation and whether the server is configured to trust
// readOnlyHint annotations (mast #573). Untrusted servers always
// classify as ClassMutating unless overridden by operator config.
func MCPToolClass(readOnlyHint, trustServerHint bool) ToolClass {
	if trustServerHint && readOnlyHint {
		return ClassReadOnly
	}
	return ClassMutating
}

// SetToolClasses configures per-tool classification overrides on the
// gate. Engine control calls remain ClassReadOnly regardless of
// overrides. Safe for concurrent use.
func (g *Gate) SetToolClasses(classes map[string]ToolClass) {
	if g == nil {
		return
	}
	copied := make(map[string]ToolClass, len(classes))
	for k, v := range classes {
		k = strings.TrimSpace(k)
		if k == "" || IsEngineControlCall(k) {
			continue
		}
		copied[k] = v
	}
	g.mu.Lock()
	g.toolClasses = copied
	g.mu.Unlock()
}

// IsBuiltinTool reports whether name is a built-in tool in core-agent's
// standard tool classification table.
func IsBuiltinTool(name string) bool {
	_, ok := builtinToolClasses[strings.TrimSpace(name)]
	return ok
}

// ToolClass returns the resolved ToolClass for toolName on this gate.
// Precedence: engine control calls (always ClassReadOnly) > explicit
// per-gate overrides > DefaultToolClass (built-in table, then
// ClassMutating).
func (g *Gate) ToolClass(toolName string) ToolClass {
	toolName = strings.TrimSpace(toolName)
	if IsEngineControlCall(toolName) {
		return ClassReadOnly
	}
	if g != nil {
		g.mu.Lock()
		classes := g.toolClasses
		g.mu.Unlock()
		if c, ok := classes[toolName]; ok {
			return c
		}
		if _, isBuiltin := builtinToolClasses[toolName]; !isBuiltin {
			for i := 0; i < len(toolName); i++ {
				if toolName[i] == '_' && i+1 < len(toolName) {
					if c, ok := classes[toolName[i+1:]]; ok {
						return c
					}
				}
			}
		}
	}
	return DefaultToolClass(toolName)
}

// SetMutatingMode sets the gate's mutating-tool policy mode.
func (g *Gate) SetMutatingMode(m MutatingMode) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.mutatingMode = m
	g.mu.Unlock()
}

// MutatingMode returns the gate's mutating-tool policy mode, defaulting
// to MutatingModeRequireApproval when unset.
func (g *Gate) MutatingMode() MutatingMode {
	if g == nil {
		return MutatingModeRequireApproval
	}
	g.mu.Lock()
	m := g.mutatingMode
	g.mu.Unlock()
	if m == "" {
		return MutatingModeRequireApproval
	}
	return m
}

// CheckMutatingToolCall applies policy to a call the workload's mutation
// predicate classifies as mutating.
//
// Under the default MutatingModeRequireApproval it never returns nil:
// either the call is refused outright — the error says why — or the
// answer is ErrApprovalRequired, meaning "policy is satisfied, now go
// ask a human". No mutation is auto-approved by ModeYolo, ModeAllow,
// ModeAcceptEdits, session grants, or policy allowlists.
//
// What does apply, in order: the plan-first pre-check, the deny policy,
// and ModePlan, under which nothing executes at all.
func (g *Gate) CheckMutatingToolCall(ctx context.Context, toolName, key string) error {
	return g.CheckMutatingToolCallWithArgs(ctx, toolName, key, nil)
}

// CheckMutatingToolCallWithArgs applies policy and tool-specific safety
// pre-checks (bash denylist, credential file protection, control-plane
// write refusal, bash search gate, path-scope deny rules, and MCP deny
// patterns) to a mutating tool call before parking or executing (#1447).
func (g *Gate) CheckMutatingToolCallWithArgs(ctx context.Context, toolName, key string, args map[string]any) error {
	g = g.resolveSessionGate(ctx)
	if err := g.planFirstDenial(toolName, false); err != nil {
		return err
	}
	if err := g.checkMutatingToolSpecific(ctx, toolName, key, args); err != nil {
		return err
	}
	if g.matchPolicy(toolName, key) == OutcomeDeny {
		return fmt.Errorf("%s denied by config policy: %q", toolName, key)
	}
	if g.matchPolicy("mcp", toolName+" "+key) == OutcomeDeny || g.matchPolicy("mcp", toolName) == OutcomeDeny {
		return fmt.Errorf("%s denied by config policy: %q", toolName, key)
	}
	if g.Mode() == ModePlan {
		return denial(ErrPlanMode, "%s denied: tool execution disabled in 'plan' mode (%q)", toolName, key)
	}
	switch g.MutatingMode() {
	case MutatingModeApply:
		return nil
	case MutatingModeDryRun:
		return fmt.Errorf("%s denied: mutating tool execution disabled in 'dry_run' mode (%q)", toolName, key)
	}
	return fmt.Errorf("%w (tool=%s detail=%q)", ErrApprovalRequired, toolName, key)
}

func (g *Gate) checkMutatingToolSpecific(ctx context.Context, toolName, key string, args map[string]any) error {
	switch toolName {
	case "bash":
		return g.checkMutatingBash(ctx, key, args)
	case "write_file", "edit_file", "delete_file":
		return g.checkMutatingFileWrite(ctx, toolName, key, args)
	case "fetch_url":
		rawURL := firstStringFromMap(args, "url")
		if rawURL == "" && args == nil {
			rawURL = key
		}
		if rawURL != "" && g.matchPolicy("fetch_url", rawURL) == OutcomeDeny {
			return fmt.Errorf("fetch_url denied by config policy: %q", rawURL)
		}
	}
	return nil
}

func (g *Gate) checkMutatingBash(ctx context.Context, key string, args map[string]any) error {
	cmd := strings.TrimSpace(firstStringFromMap(args, "command"))
	if cmd == "" {
		cmd = strings.TrimSpace(key)
	}
	if cmd == "" {
		return nil
	}
	if err := g.credentialBashDenial(cmd); err != nil {
		return err
	}
	if denied, reason := IsBashDenied(cmd); denied {
		return fmt.Errorf("bash refused: %s", reason)
	}
	if target := g.findBashControlPlaneTarget(ctx, cmd); target != "" {
		if !g.HasLiveInteractivePrompter() {
			return fmt.Errorf("bash denied: %q is a privilege-bearing control-plane file (%w); it can only be modified with an explicit interactive approval, which is unavailable in this session", target, ErrControlPlaneWrite)
		}
	}
	if err := g.checkSandboxBash(ctx, cmd); err != nil {
		return err
	}
	if g.bashSearchGate == config.BashSearchGateEnforce {
		if binary, native, hit := SearchShapedCommand(cmd); hit && g.nativeRegistered(native) {
			return fmt.Errorf("bash refused: %s", SearchGateMessage(binary, native))
		}
	}
	if g.matchPolicy("bash", cmd) == OutcomeDeny {
		return fmt.Errorf("bash denied by config policy: %q", cmd)
	}
	return nil
}

func (g *Gate) checkMutatingFileWrite(ctx context.Context, toolName, key string, args map[string]any) error {
	path := firstStringFromMap(args, "path", "file_path")
	if path == "" && args == nil {
		path = key
	}
	if path == "" {
		return nil
	}
	path = resolveAgainstWorkDir(ctx, path)
	if err := g.credentialFileDenial(toolName, path); err != nil {
		return err
	}
	if err := g.checkSandboxProtectedWrite(toolName, path); err != nil {
		return err
	}
	if resolved, err := ResolvePath(path); err == nil && (isControlPlanePath(resolved) || g.isApproverInstructions(resolved)) {
		if !g.HasLiveInteractivePrompter() {
			return fmt.Errorf("%s denied: %q is a privilege-bearing control-plane file (%w); it can only be modified with an explicit interactive approval, which is unavailable in this session", toolName, path, ErrControlPlaneWrite)
		}
	}
	for _, candidate := range mutatingPathCandidates(path) {
		if g.matchPolicy(toolName, candidate) == OutcomeDeny || g.matchPolicy("path_scope", candidate) == OutcomeDeny {
			return fmt.Errorf("%s denied by config policy: %q", toolName, path)
		}
	}
	return g.checkMutatingFileScope(ctx, toolName, path)
}

func (g *Gate) checkMutatingFileScope(ctx context.Context, toolName, path string) error {
	mode := g.Mode()
	if mode == ModeYolo || mode == ModeAcceptEdits {
		return g.checkSandboxWorkspaceWrite(ctx, toolName, path)
	}
	if wt := IsolatedWorktreeFromContext(ctx); wt != "" {
		if abs, err := ResolvePath(path); err == nil {
			if isInsideWorktree(abs, wt) {
				return nil
			}
			if g.scope != nil && g.scope.matchesProjectRootOnly(abs) {
				return fmt.Errorf("%s refused: subagent is isolated in worktree %q and cannot write to shared parent tree path %q; write to a relative path or inside %q", toolName, wt, path, wt)
			}
		}
	}
	if g.scope == nil {
		return nil
	}
	access, err := g.scope.AccessFor(path)
	if err != nil {
		return err
	}
	if !access.Allows(AccessWrite) && (mode == ModeAllow || g.MutatingMode() == MutatingModeApply || g.isPolicyApplyAuth(ctx)) {
		return denial(ErrOutsideScope, "%s denied: path %q is outside scope and current mode does not prompt", toolName, path)
	}
	return nil
}

// IsPreAllowedMutatingCall reports whether a mutating tool call is already
// pre-authorized by configured allowlists or in-session grants without
// triggering any deny rule, plan-first gate, credential/control-plane guard,
// or out-of-scope write boundary. Used by the durable write gate's runtime
// policy resolver to avoid parking calls an operator explicitly allowlisted
// (for example read-only bash commands in use_builtin_allow or allowlisted
// MCP tools in config.json) while still failing closed on everything else.
func (g *Gate) IsPreAllowedMutatingCall(ctx context.Context, toolName string, args map[string]any) bool {
	if g == nil {
		return false
	}
	g = g.resolveSessionGate(ctx)
	if g.planFirstDenial(toolName, false) != nil {
		return false
	}
	if g.Mode() == ModePlan {
		return false
	}
	switch toolName {
	case "bash":
		return g.isPreAllowedBash(ctx, args)
	case "write_file", "edit_file", "delete_file":
		return g.isPreAllowedFileWrite(ctx, toolName, args)
	case "fetch_url":
		return g.isPreAllowedFetchURL(ctx, args)
	default:
		return g.isPreAllowedGeneric(ctx, toolName, args)
	}
}

func (g *Gate) isPreAllowedBash(ctx context.Context, args map[string]any) bool {
	cmd := strings.TrimSpace(firstStringFromMap(args, "command"))
	if cmd == "" {
		return false
	}
	if g.credentialBashDenial(cmd) != nil {
		return false
	}
	if denied, _ := IsBashDenied(cmd); denied {
		return false
	}
	if g.findBashControlPlaneTarget(ctx, cmd) != "" {
		return false
	}
	if g.checkSandboxBash(ctx, cmd) != nil {
		return false
	}
	switch g.matchPolicyInCtx(ctx, "bash", cmd) {
	case OutcomeDeny:
		return false
	case OutcomeAllow:
		return true
	}
	if g.sessionToolAllowed("bash") || g.sessionAllowed("bash", cmd) {
		return true
	}
	if hasOnlySafeEnvAssigns(cmd) {
		if verb := extractBashVerb(cmd); verb != "" && g.sessionVerbAllowed("bash", verb) && bashSafeForAutoAllow(cmd) {
			return true
		}
	}
	return false
}

func (g *Gate) isPreAllowedFileWrite(ctx context.Context, toolName string, args map[string]any) bool {
	path := firstStringFromMap(args, "path", "file_path")
	if path == "" {
		return false
	}
	path = resolveAgainstWorkDir(ctx, path)
	if g.credentialFileDenial(toolName, path) != nil || g.checkSandboxProtectedWrite(toolName, path) != nil {
		return false
	}
	if resolved, err := ResolvePath(path); err == nil && (isControlPlanePath(resolved) || g.isApproverInstructions(resolved)) {
		return false
	}
	for _, candidate := range mutatingPathCandidates(path) {
		if g.matchPolicyInCtx(ctx, toolName, candidate) == OutcomeDeny || g.matchPolicyInCtx(ctx, "path_scope", candidate) == OutcomeDeny {
			return false
		}
	}
	var access Access
	if wt := IsolatedWorktreeFromContext(ctx); wt != "" {
		if abs, rerr := ResolvePath(path); rerr == nil {
			if isInsideWorktree(abs, wt) {
				access = AccessReadWrite
			} else if g.scope != nil && g.scope.matchesProjectRootOnly(abs) {
				return false
			}
		} else if lexAbs, lerr := filepath.Abs(expandUser(strings.TrimSpace(path))); lerr == nil {
			lexAbs = filepath.Clean(lexAbs)
			if !isInsideWorktree(lexAbs, wt) && g.scope != nil && g.scope.matchesProjectRootOnly(lexAbs) {
				return false
			}
		}
	}
	if access == AccessNone && g.scope != nil {
		var err error
		access, err = g.scope.AccessFor(path)
		if err != nil || !access.Allows(AccessWrite) {
			return false
		}
	}
	if g.sessionToolAllowed(toolName) || g.sessionAllowed(toolName, path) {
		return true
	}
	return g.matchPolicyInCtx(ctx, toolName, path) == OutcomeAllow
}

func (g *Gate) isPreAllowedFetchURL(ctx context.Context, args map[string]any) bool {
	rawURL := firstStringFromMap(args, "url")
	if rawURL == "" {
		return false
	}
	switch g.matchPolicyInCtx(ctx, "fetch_url", rawURL) {
	case OutcomeDeny:
		return false
	case OutcomeAllow:
		return true
	}
	return g.sessionToolAllowed("fetch_url") || g.sessionAllowed("fetch_url", rawURL)
}

func (g *Gate) isPreAllowedGeneric(ctx context.Context, toolName string, args map[string]any) bool {
	if !IsBuiltinTool(toolName) {
		// Mirror pkg/tools/gate.go::summarizeRequest so MCP policy allowlists
		// match identically to Gate.CheckToolCallWithArgs and never defer a
		// call that Gate would subsequently fail with ErrNoPrompter.
		summary := summarizeGenericToolKey(toolName, args)
		if g.matchPolicyInCtx(ctx, "mcp", summary) == OutcomeDeny || g.matchPolicyInCtx(ctx, toolName, summary) == OutcomeDeny {
			return false
		}
		if g.matchPolicyInCtx(ctx, "mcp", summary) == OutcomeAllow {
			return true
		}
		return g.sessionToolAllowed(sessionToolKey("mcp", toolName)) || g.sessionAllowed("mcp", summary)
	}
	key, ok := builtinGenericPolicyKey(toolName, args)
	if !ok {
		return false
	}
	switch g.matchPolicyInCtx(ctx, toolName, key) {
	case OutcomeDeny:
		return false
	case OutcomeAllow:
		return true
	}
	return g.sessionToolAllowed(toolName) || g.sessionAllowed(toolName, key)
}

func summarizeGenericToolKey(name string, args map[string]any) string {
	if args == nil {
		return name
	}
	body, err := json.Marshal(args)
	if err != nil {
		return name
	}
	const maxLen = 200
	if len(body) > maxLen {
		body = append(body[:maxLen], []byte("...")...)
	}
	return name + " " + string(body)
}

func builtinGenericPolicyKey(toolName string, args map[string]any) (string, bool) {
	switch toolName {
	case "alert":
		if target := firstStringFromMap(args, "target"); target != "" {
			return target, true
		}
		return "", false
	case "call_peer":
		if target := firstStringFromMap(args, "target", "peer"); target != "" {
			return target, true
		}
		return "", false
	case "stop_agent", "stop_subagent", "send_message":
		if target := firstStringFromMap(args, "agent", "name", "to"); target != "" {
			return target, true
		}
		return "", false
	default:
		// Built-in mutating tools whose Gate key is computed from repo/mount
		// internals (vcs_*, persist_memory, forget_memory, etc.) fail closed
		// to durable approval rather than risking a false-positive defer.
		return "", false
	}
}

func firstStringFromMap(m map[string]any, keys ...string) string {
	if len(m) == 0 {
		return ""
	}
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

type mutationCallContext interface {
	SessionID() string
	InvocationID() string
	FunctionCallID() string
}

func mutationCallKey(ctx context.Context) (key string, ok bool) {
	if ctx == nil {
		return "", false
	}
	tc, matches := ctx.(mutationCallContext)
	if !matches {
		return "", false
	}
	defer func() {
		if recover() != nil {
			key, ok = "", false
		}
	}()
	callID := tc.FunctionCallID()
	if callID == "" {
		return "", false
	}
	return tc.SessionID() + "|" + tc.InvocationID() + "|" + callID, true
}

func mutatingPathCandidates(path string) []string {
	out := []string{path}
	if abs, err := filepath.Abs(path); err == nil && abs != path {
		out = append(out, abs)
	}
	if resolved, err := ResolvePath(path); err == nil && resolved != path {
		out = append(out, resolved)
	}
	return out
}

type mutationAuthKind uint8

const (
	authPolicyApply mutationAuthKind = iota + 1
	authOperatorVerdict
	authDeferredLive
)

type mutationAuth struct {
	kind mutationAuthKind
	// filePath is non-empty ONLY when authDeferredLive was minted by
	// CheckFileWriteWithArgs for this exact resolved target path. Elevated
	// path checks (checkControlPlaneWrite and promptForPath) refuse any
	// authDeferredLive token whose filePath is empty or differs, so a
	// non-file deferred check (e.g. ModeAuto/ModeAllow on a custom tool) can
	// never bypass control-plane or path-scope enforcement.
	filePath string
}

// AuthorizeMutationCall records that the durable write gate has authorized
// the current tool call so the inner per-tool permission gate does not
// double-prompt or fail with ErrNoPrompter on headless runs (#1447).
func (g *Gate) AuthorizeMutationCall(ctx context.Context) {
	g.authorizeMutationCall(ctx, mutationAuth{kind: authPolicyApply})
}

// CheckDeferredMutatingCall evaluates a mutating tool call against the inner
// permission gate (policy, allowlists, session grants, ModeAuto approver, or
// live interactive prompter) on behalf of the durable write gate before tool
// dispatch.
//
// When the call is authorized, it records a single-use authorization token for
// ctx so the tool's own inner Gate check does not double-prompt or re-invoke
// the approver model. When a human operator is required and cannot be reached
// (no prompter, unwatched broker, or zero live deliveries), it returns
// ErrNoPrompter or ErrPromptUndelivered so the durable write gate can park the
// call via adk_request_confirmation.
//
// handled is false when the tool is deliberately ungated (stop_agent), computes
// its own inner gate key or diff from runtime workspace state (vcs_*,
// persist_memory, forget_memory, spawn_remote_agent, alert, call_peer), is an
// unwrapped non-builtin under ModeAllow, or has missing required arguments that
// the tool itself should reject. For tools that still gate themselves in
// tool.Run, CheckDeferredMutatingCall arms require-live-delivery on ctx's
// function call ID so an unwatched PromptBroker still fast-fails into durable
// parking rather than blocking.
func (g *Gate) CheckDeferredMutatingCall(ctx context.Context, toolName, namespace, key string, args map[string]any) (bool, error) {
	if g == nil {
		return false, nil
	}
	g = g.resolveSessionGate(ctx)
	liveCtx := WithRequireLiveDelivery(ctx)
	handled, filePath, err := g.runDeferredGateCheck(liveCtx, toolName, namespace, key, args)
	if err != nil {
		return handled, err
	}
	if !handled {
		if toolName != "stop_agent" && toolName != "stop_subagent" {
			g.markRequireLiveCall(ctx)
		}
		return false, nil
	}
	g.authorizeMutationCall(ctx, mutationAuth{kind: authDeferredLive, filePath: filePath})
	return true, nil
}

func (g *Gate) runDeferredGateCheck(ctx context.Context, toolName, namespace, _ string, args map[string]any) (bool, string, error) {
	nonNilArgs := args
	if nonNilArgs == nil {
		nonNilArgs = map[string]any{}
	}
	switch toolName {
	case "write_file", "edit_file", "delete_file":
		path := firstStringFromMap(args, "path", "file_path")
		if path == "" {
			return false, "", nil
		}
		absPath, err := absolutizeDeferredPath(ctx, path)
		if err != nil {
			return true, "", err
		}
		return true, absPath, g.CheckFileWriteWithArgs(ctx, toolName, absPath, nonNilArgs)
	case "bash":
		cmd := strings.TrimSpace(firstStringFromMap(args, "command"))
		if cmd == "" {
			return false, "", nil
		}
		return true, "", g.CheckBashWithArgs(ctx, cmd, nonNilArgs)
	case "fetch_url":
		rawURL := firstStringFromMap(args, "url")
		if rawURL == "" {
			return false, "", nil
		}
		return true, "", g.CheckGenericWithArgs(ctx, "fetch_url", rawURL, nonNilArgs)
	case "stop_agent", "stop_subagent":
		// Pure de-escalation: deliberately ungated (#758).
		return false, "", nil
	}
	if namespace != "" {
		summary := summarizeGenericToolKey(toolName, args)
		if namespace == "spawn_agent" {
			// Declarative subagents gate under bucket "spawn_agent" with
			// key == subagent name (pkg/agent/subagent.go).
			summary = toolName
		}
		return true, "", g.CheckToolCallWithArgs(ctx, namespace, toolName, summary, nonNilArgs)
	}
	if !IsBuiltinTool(toolName) {
		if g.Mode() == ModeAllow {
			return false, "", nil
		}
		summary := summarizeGenericToolKey(toolName, args)
		if g.matchPolicyInCtx(ctx, "mcp", summary) != OutcomeUnmatched {
			return true, "", g.CheckToolCallWithArgs(ctx, "mcp", toolName, summary, nonNilArgs)
		}
		return true, "", g.CheckGenericWithArgs(ctx, toolName, summary, nonNilArgs)
	}
	// Remaining built-ins (vcs_*, persist_memory, forget_memory,
	// spawn_remote_agent, invoke_remote_agent, alert, call_peer, send_message)
	// perform pre-gate validation or synthesize runtime gate keys and live git
	// diffs inside tool.Run. Let them run their own gate check cleanly.
	return false, "", nil
}

func absolutizeDeferredPath(ctx context.Context, path string) (string, error) {
	path = expandUser(path)
	if !filepath.IsAbs(path) {
		if wd := WorkDirFromContext(ctx); wd != "" {
			path = filepath.Join(wd, path)
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	if resolved, err := ResolvePath(abs); err == nil {
		return resolved, nil
	}
	return abs, nil
}

func sameResolvedPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	norm := func(p string) string {
		if r, err := ResolvePath(p); err == nil {
			return r
		}
		if abs, err := filepath.Abs(expandUser(strings.TrimSpace(p))); err == nil {
			return filepath.Clean(abs)
		}
		return filepath.Clean(strings.TrimSpace(p))
	}
	return norm(a) == norm(b)
}

// RevokeMutationCall removes any unconsumed mutation authorization or
// require-live-delivery marker for ctx.
func (g *Gate) RevokeMutationCall(ctx context.Context) {
	if g == nil {
		return
	}
	g = g.resolveSessionGate(ctx)
	g.mu.Lock()
	defer g.mu.Unlock()
	k, ok := mutationCallKey(ctx)
	if !ok {
		return
	}
	delete(g.authorizedMutations, k)
	delete(g.requireLiveCalls, k)
}

func (g *Gate) markRequireLiveCall(ctx context.Context) {
	if g == nil {
		return
	}
	g = g.resolveSessionGate(ctx)
	k, ok := mutationCallKey(ctx)
	if !ok {
		return
	}
	g.mu.Lock()
	if g.requireLiveCalls == nil {
		g.requireLiveCalls = make(map[string]bool)
	}
	g.requireLiveCalls[k] = true
	g.mu.Unlock()
}

func (g *Gate) isRequireLiveCall(ctx context.Context) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.requireLiveCalls) == 0 {
		return false
	}
	k, ok := mutationCallKey(ctx)
	if !ok {
		return false
	}
	return g.requireLiveCalls[k]
}

func (g *Gate) authorizeMutationCallKind(ctx context.Context, kind mutationAuthKind) {
	g.authorizeMutationCall(ctx, mutationAuth{kind: kind})
}

func (g *Gate) authorizeMutationCall(ctx context.Context, auth mutationAuth) {
	if g == nil {
		return
	}
	g = g.resolveSessionGate(ctx)
	k, ok := mutationCallKey(ctx)
	if !ok {
		return
	}
	g.mu.Lock()
	if g.authorizedMutations == nil {
		g.authorizedMutations = make(map[string]mutationAuth)
	}
	g.authorizedMutations[k] = auth
	g.mu.Unlock()
}

func (g *Gate) isPolicyApplyAuth(ctx context.Context) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.authorizedMutations) == 0 {
		return false
	}
	k, ok := mutationCallKey(ctx)
	if !ok {
		return false
	}
	auth, exists := g.authorizedMutations[k]
	return exists && auth.kind == authPolicyApply
}

func (g *Gate) consumeMutationAuth(ctx context.Context, requireOperatorApproval bool) bool {
	_, ok := g.consumeMutationAuthKind(ctx, requireOperatorApproval)
	return ok
}

func (g *Gate) consumeMutationAuthKind(ctx context.Context, requireOperatorApproval bool) (mutationAuthKind, bool) {
	if g == nil {
		return 0, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.authorizedMutations) == 0 {
		return 0, false
	}
	k, ok := mutationCallKey(ctx)
	if !ok {
		return 0, false
	}
	auth, ok := g.authorizedMutations[k]
	if !ok {
		return 0, false
	}
	if requireOperatorApproval && auth.kind == authPolicyApply {
		delete(g.authorizedMutations, k)
		return 0, false
	}
	delete(g.authorizedMutations, k)
	return auth.kind, true
}

func (g *Gate) consumeMutationAuthForPath(ctx context.Context, targetPath string, requireOperatorApproval bool) (mutationAuthKind, bool) {
	if g == nil {
		return 0, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.authorizedMutations) == 0 {
		return 0, false
	}
	k, ok := mutationCallKey(ctx)
	if !ok {
		return 0, false
	}
	auth, ok := g.authorizedMutations[k]
	if !ok {
		return 0, false
	}
	if requireOperatorApproval && auth.kind == authPolicyApply {
		delete(g.authorizedMutations, k)
		return 0, false
	}
	if auth.kind == authDeferredLive && !sameResolvedPath(auth.filePath, targetPath) {
		// Never let a deferred check for a different path or non-file tool
		// bypass control-plane or out-of-scope file write enforcement.
		return 0, false
	}
	delete(g.authorizedMutations, k)
	return auth.kind, true
}

func (g *Gate) consumeMutationAuthForFileRequest(ctx context.Context, targetPath string) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.authorizedMutations) == 0 {
		return false
	}
	k, ok := mutationCallKey(ctx)
	if !ok {
		return false
	}
	auth, ok := g.authorizedMutations[k]
	if !ok {
		return false
	}
	if auth.kind == authDeferredLive && auth.filePath != "" && !sameResolvedPath(auth.filePath, targetPath) {
		return false
	}
	delete(g.authorizedMutations, k)
	return true
}

// RecordMutationVerdict closes the loop CheckMutatingToolCall opened: an
// operator has answered, and this decides whether that answer authorizes
// the call.
//
// The admissible answers are exactly DecisionAllowOnce and
// DecisionDeny. Anything broader is refused with ErrGrantScopeRefused
// rather than silently narrowed to allow-once, so a UI that offers the
// wrong buttons fails loudly instead of granting more than the operator
// was told they were granting.
//
// Nothing is remembered on any path. An allow-once is recorded in the
// approval audit log and nowhere else, so the next mutating call asks
// again even for a byte-identical request.
func (g *Gate) RecordMutationVerdict(ctx context.Context, toolName, key string, d Decision) error {
	g = g.resolveSessionGate(ctx)
	switch d {
	case DecisionDeny:
		return denial(ErrDeniedByUser, "%s denied by operator: %q", toolName, key)
	case DecisionAllowOnce:
		g.recordApproval(toolName, key, d, "")
		g.authorizeMutationCallKind(ctx, authOperatorVerdict)
		return nil
	default:
		return fmt.Errorf("%w: %s for mutating tool %s (%q); only allow-once is admissible for a mutation", ErrGrantScopeRefused, d, toolName, key)
	}
}
