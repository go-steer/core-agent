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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/agent/workflowagent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/workflow"
	"google.golang.org/genai"
	"gopkg.in/yaml.v3"

	"github.com/go-steer/core-agent/v3/pkg/agent/internal/toolcalls"
	"github.com/go-steer/core-agent/v3/pkg/config"
)

// SubagentMode selects the ADK execution contract for a subagent (#1401).
type SubagentMode string

const (
	// SubagentModeChat is the default multi-turn conversational mode.
	SubagentModeChat SubagentMode = "chat"

	// SubagentModeTask runs the subagent in ADK's llmagent.ModeTask: a
	// multi-turn tool loop that terminates by calling the runtime-injected
	// finish_task tool and returns a structured (or string) output without
	// transferring control away from the parent.
	SubagentModeTask SubagentMode = "task"

	// SubagentModeSingleTurn runs the subagent in ADK's
	// llmagent.ModeSingleTurn: one LLM call with no tools, no subagents,
	// and optional OutputSchema validation on the reply.
	SubagentModeSingleTurn SubagentMode = "single_turn"
)

// WithSubagentMode sets the ADK execution mode (chat, task, single_turn)
// for this agent. Unset or SubagentModeChat preserves the default chat
// contract.
func WithSubagentMode(m SubagentMode) Option {
	return func(o *options) { o.subagentMode = m }
}

// WithOutputSchema constrains a SubagentModeTask or SubagentModeSingleTurn
// agent's terminal output to s. Passing a non-nil schema on a chat-mode
// agent returns an error from New.
func WithOutputSchema(s *genai.Schema) Option {
	return func(o *options) { o.outputSchema = s }
}

// WithBeforeModelCallbacks registers ADK BeforeModelCallbacks on the
// underlying llmagent.
func WithBeforeModelCallbacks(cbs ...llmagent.BeforeModelCallback) Option {
	return func(o *options) { o.beforeModelCallbacks = append(o.beforeModelCallbacks, cbs...) }
}

// WithThinkingLevel sets how hard the model thinks on this agent's own
// turns: "minimal", "low", "medium", "high", "xhigh" or "max",
// case-insensitive (config.IsThinkingLevel); New rejects anything else.
// Empty clears it. The last WithThinkingLevel wins. The level travels as
// genai.ThinkingConfig.ThinkingLevel, which core-models maps onto each
// model's own setting.
//
// It is applied by a BeforeModelCallback installed after every
// WithBeforeModelCallbacks callback, so it reaches only this agent's
// turns: side calls that drive the model directly (session titles, the
// approver, compaction, digests) keep their own settings, and it survives
// a mid-session model switch. A request that already carries a thinking
// level or budget, set by an earlier callback, is left alone.
func WithThinkingLevel(level string) Option {
	level = strings.TrimSpace(level)
	return func(o *options) { o.thinkingLevel = level }
}

func thinkingLevelCallback(level genai.ThinkingLevel) llmagent.BeforeModelCallback {
	return func(_ adkagent.Context, req *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
		if req == nil {
			return nil, nil
		}
		var cfg genai.GenerateContentConfig
		if req.Config != nil {
			cfg = *req.Config
		}
		var tc genai.ThinkingConfig
		if cfg.ThinkingConfig != nil {
			if cfg.ThinkingConfig.ThinkingLevel != "" || cfg.ThinkingConfig.ThinkingBudget != nil {
				return nil, nil
			}
			tc = *cfg.ThinkingConfig
		}
		tc.ThinkingLevel = level
		cfg.ThinkingConfig = &tc
		req.Config = &cfg
		return nil, nil
	}
}

// WithAfterModelCallbacks registers ADK AfterModelCallbacks on the
// underlying llmagent.
func WithAfterModelCallbacks(cbs ...llmagent.AfterModelCallback) Option {
	return func(o *options) { o.afterModelCallbacks = append(o.afterModelCallbacks, cbs...) }
}

// WithDisallowTransfer configures DisallowTransferToParent and
// DisallowTransferToPeers on the underlying llmagent. SubagentModeTask and
// SubagentModeSingleTurn force both true automatically.
func WithDisallowTransfer(toParent, toPeers bool) Option {
	return func(o *options) {
		o.disallowTransferSet = true
		o.disallowTransferToParent = toParent
		o.disallowTransferToPeers = toPeers
	}
}

// SubagentMode reports the ADK execution contract configured via
// WithSubagentMode (default SubagentModeChat).
func (a *Agent) SubagentMode() SubagentMode {
	if a == nil || a.subagentMode == "" {
		return SubagentModeChat
	}
	return a.subagentMode
}

// OutputSchema returns the output schema configured via WithOutputSchema,
// or nil when unset.
func (a *Agent) OutputSchema() *genai.Schema {
	if a == nil {
		return nil
	}
	return a.outputSchema
}

// DefaultChatInstruction is the fallback system prompt for a Chat-mode
// coordinator when its caller leaves Instruction empty.
const DefaultChatInstruction = "You are a helpful AI assistant. Answer the user's request clearly and concisely. " +
	"When specialist sub-agents or tools are available and the request falls in their domain, delegate to them and synthesize their findings."

// DefaultTaskInstruction is the fallback system prompt for a Task-mode
// specialist when its caller leaves Instruction empty.
const DefaultTaskInstruction = "Complete the delegated task using the available tools, then call finish_task with a clear, self-contained result for the caller."

// DefaultSingleTurnInstruction is the fallback system prompt for a
// SingleTurn-mode specialist when its caller leaves Instruction empty.
const DefaultSingleTurnInstruction = "Respond to the request in a single reply."

func modeInstructionProvider(explicit, fallback string) llmagent.InstructionProvider {
	text := explicit
	if strings.TrimSpace(text) == "" {
		text = fallback
	}
	return func(_ adkagent.ReadonlyContext) (string, error) {
		return text, nil
	}
}

// TaskAgentConfig configures a ModeTask specialist — a bounded sub-agent
// that runs a multi-turn tool loop, reports its result through the
// auto-installed finish_task tool, and never takes over the conversation.
type TaskAgentConfig struct {
	Name        string
	Description string
	Instruction string
	Model       adkmodel.LLM

	Tools        []tool.Tool
	Toolsets     []tool.Toolset
	SubAgents    []adkagent.Agent
	OutputSchema *genai.Schema
	OutputKey    string

	BeforeModelCallbacks []llmagent.BeforeModelCallback
	AfterModelCallbacks  []llmagent.AfterModelCallback
}

// NewTaskAgent builds an llmagent in ModeTask with transfers disabled.
func NewTaskAgent(cfg TaskAgentConfig) (adkagent.Agent, error) {
	if cfg.Model == nil {
		return nil, fmt.Errorf("agent: TaskAgent %q requires a Model", cfg.Name)
	}
	return llmagent.New(llmagent.Config{
		Name:                     cfg.Name,
		Description:              cfg.Description,
		Model:                    cfg.Model,
		Mode:                     llmagent.ModeTask,
		InstructionProvider:      modeInstructionProvider(cfg.Instruction, DefaultTaskInstruction),
		Tools:                    cfg.Tools,
		Toolsets:                 cfg.Toolsets,
		SubAgents:                cfg.SubAgents,
		OutputSchema:             cfg.OutputSchema,
		OutputKey:                cfg.OutputKey,
		DisallowTransferToParent: true,
		DisallowTransferToPeers:  true,
		BeforeModelCallbacks:     gated(cfg.Name, cfg.OutputSchema, true, cfg.BeforeModelCallbacks),
		BeforeToolCallbacks:      append([]llmagent.BeforeToolCallback{cancelBeforeToolCallback}, finishTaskToolCallbacks(cfg.OutputSchema)...),
		AfterModelCallbacks:      cfg.AfterModelCallbacks,
	})
}

// SingleTurnAgentConfig configures a ModeSingleTurn specialist — a pure
// one-shot classifier, extractor or router with no tools, no sub-agents
// and no iteration loop.
type SingleTurnAgentConfig struct {
	Name        string
	Description string
	Instruction string
	Model       adkmodel.LLM

	OutputSchema *genai.Schema
	OutputKey    string

	BeforeModelCallbacks []llmagent.BeforeModelCallback
	AfterModelCallbacks  []llmagent.AfterModelCallback
}

// NewSingleTurnAgent builds an llmagent in ModeSingleTurn with transfers
// disabled.
func NewSingleTurnAgent(cfg SingleTurnAgentConfig) (adkagent.Agent, error) {
	if cfg.Model == nil {
		return nil, fmt.Errorf("agent: SingleTurnAgent %q requires a Model", cfg.Name)
	}
	return llmagent.New(llmagent.Config{
		Name:                     cfg.Name,
		Description:              cfg.Description,
		Model:                    cfg.Model,
		Mode:                     llmagent.ModeSingleTurn,
		InstructionProvider:      modeInstructionProvider(cfg.Instruction, DefaultSingleTurnInstruction),
		OutputSchema:             cfg.OutputSchema,
		OutputKey:                cfg.OutputKey,
		DisallowTransferToParent: true,
		DisallowTransferToPeers:  true,
		BeforeModelCallbacks:     gated(cfg.Name, cfg.OutputSchema, false, cfg.BeforeModelCallbacks),
		AfterModelCallbacks:      cfg.AfterModelCallbacks,
	})
}

// CoordinatorConfig configures the root Chat-mode agent that owns the user
// conversation and delegates bounded work to ModeTask / ModeSingleTurn
// sub-agents.
type CoordinatorConfig struct {
	Name        string
	Description string
	Instruction string
	Model       adkmodel.LLM

	Tools     []tool.Tool
	Toolsets  []tool.Toolset
	SubAgents []adkagent.Agent

	BeforeModelCallbacks []llmagent.BeforeModelCallback
	AfterModelCallbacks  []llmagent.AfterModelCallback
}

// NewCoordinator builds the root Chat-mode llmagent.
func NewCoordinator(cfg CoordinatorConfig) (adkagent.Agent, error) {
	if cfg.Model == nil {
		return nil, fmt.Errorf("agent: Coordinator %q requires a Model", cfg.Name)
	}
	return llmagent.New(llmagent.Config{
		Name:                 cfg.Name,
		Description:          cfg.Description,
		Model:                cfg.Model,
		Mode:                 llmagent.ModeChat,
		InstructionProvider:  modeInstructionProvider(cfg.Instruction, DefaultChatInstruction),
		Tools:                cfg.Tools,
		Toolsets:             cfg.Toolsets,
		SubAgents:            cfg.SubAgents,
		BeforeModelCallbacks: gated(cfg.Name, nil, false, cfg.BeforeModelCallbacks),
		AfterModelCallbacks:  cfg.AfterModelCallbacks,
	})
}

// FinishTaskToolName is the name under which ADK's ModeTask installs its
// completion tool.
const FinishTaskToolName = "finish_task"

// StallMarker prefixes every synthetic completion FinishOnStall writes.
const StallMarker = "[stalled: specialist ended its turn without calling finish_task]"

// StallInstruction is the parent-facing guidance that accompanies a
// stalled delegation result.
const StallInstruction = "Treat this delegation as incomplete. Do not re-invoke this specialist with the same " +
	"request; either answer the question below from other evidence, delegate a narrower check to a different " +
	"specialist, or note the gap in your response."

// Stalled reports whether s carries StallMarker.
func Stalled(s string) bool {
	return strings.Contains(s, StallMarker)
}

// StallPayload builds the finish_task arguments FinishOnStall injects when
// agentName ends a turn with no tool call.
type StallPayload func(agentName, lastWords string) map[string]any

// DefaultStallPayload is the StallPayload for a Task agent with no
// OutputSchema, where ADK's finish_task takes `{"result": <string>}`.
func DefaultStallPayload(agentName, lastWords string) map[string]any {
	return map[string]any{"result": StallText(agentName, lastWords)}
}

// StallText formats the stall notice for agentName around lastWords.
func StallText(agentName, lastWords string) string {
	if lastWords == "" {
		return fmt.Sprintf("%s\n\n%s\n\nSpecialist %q produced no final report and made no tool call on its last turn.",
			StallMarker, StallInstruction, agentName)
	}
	return fmt.Sprintf("%s\n\n%s\n\nSpecialist %q stopped without reporting and said:\n%s",
		StallMarker, StallInstruction, agentName, lastWords)
}

// FinishOnStall returns an AfterModelCallback that closes the delegation when
// a ModeTask agent ends a turn with no function call. If payload is nil,
// DefaultStallPayload is used.
func FinishOnStall(agentName string, payload StallPayload) llmagent.AfterModelCallback {
	if payload == nil {
		payload = DefaultStallPayload
	}
	return func(_ adkagent.Context, resp *adkmodel.LLMResponse, respErr error) (*adkmodel.LLMResponse, error) {
		if respErr != nil || resp == nil || resp.Partial || resp.Content == nil {
			return nil, nil
		}
		if resp.TurnComplete && hasFunctionCall(resp.Content) {
			return nil, nil
		}
		if !resp.TurnComplete && resp.FinishReason != genai.FinishReasonStop {
			return nil, nil
		}
		if hasFunctionCall(resp.Content) {
			return nil, nil
		}

		args := payload(agentName, nonThoughtText(resp.Content))
		parts := make([]*genai.Part, 0, len(resp.Content.Parts)+1)
		parts = append(parts, resp.Content.Parts...)
		parts = append(parts, genai.NewPartFromFunctionCall(FinishTaskToolName, args))

		out := *resp
		out.Content = &genai.Content{
			Role:  resp.Content.Role,
			Parts: parts,
		}
		return &out, nil
	}
}

func hasFunctionCall(c *genai.Content) bool {
	for _, p := range c.Parts {
		if p != nil && p.FunctionCall != nil {
			return true
		}
	}
	return false
}

func nonThoughtText(c *genai.Content) string {
	if c == nil {
		return ""
	}
	var b strings.Builder
	for _, p := range c.Parts {
		if p == nil || p.Thought || p.Text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(p.Text)
	}
	return strings.TrimSpace(b.String())
}

// RefusalMarker prefixes every synthetic response RefuseOnGate writes.
const RefusalMarker = "[refused: model call blocked before reaching the provider]"

// RefusalInstruction is the caller-facing guidance that accompanies a
// refused delegation.
const RefusalInstruction = "This agent was stopped at its call boundary before the request was sent. " +
	"Do not re-delegate to it; synthesize from the findings already in hand or note the gap."

// Refused reports whether s carries RefusalMarker.
func Refused(s string) bool {
	return strings.Contains(s, RefusalMarker)
}

// RefusalText formats the refusal notice for agentName around reason.
func RefusalText(agentName, reason string) string {
	return fmt.Sprintf("%s\n\n%s\n\nAgent %q was not called: %s",
		RefusalMarker, RefusalInstruction, agentName, reason)
}

// CallGate decides whether an agent may make its next model call.
type CallGate interface {
	Allow(agentName string) error
}

type callGateKey struct{}

// WithCallGate attaches gate to ctx so every agent constructed with
// NewCoordinator, NewTaskAgent, NewSingleTurnAgent, or New consults it
// before each model call. Passing a nil gate returns ctx unchanged.
func WithCallGate(ctx context.Context, gate CallGate) context.Context {
	if gate == nil {
		return ctx
	}
	return context.WithValue(ctx, callGateKey{}, gate)
}

// CallGateFrom returns the CallGate attached to ctx, or nil if none was set.
func CallGateFrom(ctx context.Context) CallGate {
	if ctx == nil {
		return nil
	}
	g, _ := ctx.Value(callGateKey{}).(CallGate)
	return g
}

// RefusalPayload builds the finish_task arguments RefuseOnGate injects when a
// ModeTask agent is refused before its model call.
type RefusalPayload func(agentName, reason string) map[string]any

// DefaultRefusalPayload is the RefusalPayload for a ModeTask agent with no
// OutputSchema, where ADK's finish_task takes `{"result": <string>}`.
func DefaultRefusalPayload(agentName, reason string) map[string]any {
	return map[string]any{"result": RefusalText(agentName, reason)}
}

// UnreportableRefusal is the RefusalPayload for a ModeTask agent whose
// OutputSchema cannot honestly represent a refusal.
func UnreportableRefusal(_, _ string) map[string]any { return nil }

// RefuseOnGate returns a BeforeModelCallback that consults CallGateFrom(ctx)
// and short-circuits the model call when the gate refuses.
func RefuseOnGate(agentName string, taskMode bool, payload RefusalPayload) llmagent.BeforeModelCallback {
	if payload == nil {
		payload = DefaultRefusalPayload
	}
	return func(ctx adkagent.Context, req *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
		gate := CallGateFrom(ctx)
		if gate == nil {
			return nil, nil
		}
		err := callGateAllow(gate, ctx, agentName)
		if err == nil {
			return nil, nil
		}
		reason := err.Error()

		if callGateAllowFinalReport(gate, ctx, agentName) {
			callGatePrepareFinalReport(gate, ctx, agentName, taskMode, req, reason)
			return nil, nil
		}
		if taskMode {
			if args := payload(agentName, reason); args != nil {
				return &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromFunctionCall(FinishTaskToolName, args)},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
				}, nil
			}
		}

		return &adkmodel.LLMResponse{
			Content:      genai.NewContentFromText(RefusalText(agentName, reason), genai.RoleModel),
			TurnComplete: true,
			FinishReason: genai.FinishReasonStop,
		}, nil
	}
}

func callGateAllow(gate CallGate, ctx adkagent.Context, agentName string) error {
	if gate == nil {
		return nil
	}
	if ctx != nil {
		if cg, ok := gate.(ContextCallGate); ok {
			return cg.AllowContext(ctx)
		}
	}
	return gate.Allow(agentName)
}

func callGateAllowFinalReport(gate CallGate, ctx adkagent.Context, agentName string) bool {
	if gate == nil {
		return false
	}
	if ctx != nil {
		if cg, ok := gate.(ContextCallGate); ok {
			return cg.AllowFinalReportContext(ctx)
		}
	}
	if frg, ok := gate.(FinalReportGate); ok {
		return frg.AllowFinalReport(agentName)
	}
	return false
}

func callGatePrepareFinalReport(gate CallGate, ctx adkagent.Context, agentName string, taskMode bool, req *adkmodel.LLMRequest, reason string) {
	if ctx != nil {
		if cg, ok := gate.(ContextCallGate); ok {
			cg.PrepareFinalReportContext(ctx, taskMode, req, reason)
			return
		}
	}
	if prep, ok := gate.(FinalReportPreparer); ok {
		prep.PrepareFinalReport(agentName, taskMode, req, reason)
		return
	}
	if taskMode {
		stripToFinalReport(req, reason)
		return
	}
	stripToChatFinalReport(req, reason)
}

func gated(agentName string, schema *genai.Schema, taskMode bool, caller []llmagent.BeforeModelCallback) []llmagent.BeforeModelCallback {
	var payload RefusalPayload
	if schema != nil {
		payload = UnreportableRefusal
	}
	out := make([]llmagent.BeforeModelCallback, 0, 1+len(caller))
	out = append(out, RefuseOnGate(agentName, taskMode, payload))
	out = append(out, caller...)
	return out
}

// FinalReportInstruction is the user-role nudge appended to a refused
// specialist's last request when the gate grants it one more call to report.
const FinalReportInstruction = "You have reached your call limit for this delegation (%s) and your investigation " +
	"tools have been removed. Call " + FinishTaskToolName + " now to report what you have already found from the " +
	"evidence above. If an aspect of the request was not yet checked, say so in the report rather than guessing."

// ChatFinalReportInstruction is the user-role nudge appended to a Chat-mode
// agent's last request when it hits its per-turn step limit (WithMaxSteps)
// and FinalReport is enabled (#1500).
const ChatFinalReportInstruction = "You have reached your step limit for this turn (%s) and your tools " +
	"have been removed. Respond now with your final report based on the evidence already gathered above. " +
	"If an aspect of the request was not yet checked, say so in the response rather than guessing."

// FinalReportGate is an optional extension of CallGate for agents that have
// already gathered evidence when the ceiling hits and are granted one final
// report call.
type FinalReportGate interface {
	CallGate
	AllowFinalReport(agentName string) bool
}

// FinalReportPreparer is an optional extension of FinalReportGate that
// customizes how a granted final-report LLMRequest is prepared (for example
// keeping return_result / report_done dispatchable on an autonomous run while
// withdrawing exploratory tools, #1304).
type FinalReportPreparer interface {
	FinalReportGate
	PrepareFinalReport(agentName string, taskMode bool, req *adkmodel.LLMRequest, reason string)
}

// ContextCallGate is an optional extension of CallGate for gates that scope
// enforcement to a specific ADK invocation context (such as both AgentName
// and SessionID, preventing a parent run's gate from leaking into a nested
// subagent that shares the same name in a derived session, #1304).
// RefuseOnGate prefers ContextCallGate when implemented.
type ContextCallGate interface {
	CallGate
	AllowContext(ctx adkagent.Context) error
	AllowFinalReportContext(ctx adkagent.Context) bool
	PrepareFinalReportContext(ctx adkagent.Context, taskMode bool, req *adkmodel.LLMRequest, reason string)
}

type turnStepGate struct {
	parent              CallGate
	targetName          string
	targetSessionID     string
	maxSteps            int
	allowFinal          bool
	mu                  sync.Mutex
	steps               int
	granted             bool
	lastRefusedByParent bool
}

var _ ContextCallGate = (*turnStepGate)(nil)

func (g *turnStepGate) matches(ctx adkagent.Context, agentName string) bool {
	if ctx != nil && g.targetSessionID != "" && ctx.SessionID() != "" && ctx.SessionID() != g.targetSessionID {
		return false
	}
	if g.targetName != "" && agentName != "" && agentName != g.targetName {
		return false
	}
	return true
}

func (g *turnStepGate) Allow(agentName string) error {
	return g.allow(nil, agentName)
}

func (g *turnStepGate) AllowContext(ctx adkagent.Context) error {
	name := ""
	if ctx != nil {
		name = ctx.AgentName()
	}
	return g.allow(ctx, name)
}

func (g *turnStepGate) allow(ctx adkagent.Context, agentName string) error {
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
	g.steps++
	if g.steps > g.maxSteps {
		return fmt.Errorf("max_steps limit of %d", g.maxSteps)
	}
	return nil
}

func (g *turnStepGate) AllowFinalReport(agentName string) bool {
	return g.allowFinalReport(nil, agentName)
}

func (g *turnStepGate) AllowFinalReportContext(ctx adkagent.Context) bool {
	name := ""
	if ctx != nil {
		name = ctx.AgentName()
	}
	return g.allowFinalReport(ctx, name)
}

func (g *turnStepGate) allowFinalReport(ctx adkagent.Context, agentName string) bool {
	if !g.matches(ctx, agentName) {
		return callGateAllowFinalReport(g.parent, ctx, agentName)
	}
	g.mu.Lock()
	if g.lastRefusedByParent {
		g.mu.Unlock()
		return callGateAllowFinalReport(g.parent, ctx, agentName)
	}
	if g.steps > g.maxSteps {
		if g.allowFinal && !g.granted {
			g.granted = true
			g.mu.Unlock()
			return true
		}
		g.mu.Unlock()
		return false
	}
	g.mu.Unlock()
	return callGateAllowFinalReport(g.parent, ctx, agentName)
}

func (g *turnStepGate) PrepareFinalReport(agentName string, taskMode bool, req *adkmodel.LLMRequest, reason string) {
	g.prepareFinalReport(nil, agentName, taskMode, req, reason)
}

func (g *turnStepGate) PrepareFinalReportContext(ctx adkagent.Context, taskMode bool, req *adkmodel.LLMRequest, reason string) {
	name := ""
	if ctx != nil {
		name = ctx.AgentName()
	}
	g.prepareFinalReport(ctx, name, taskMode, req, reason)
}

func (g *turnStepGate) prepareFinalReport(ctx adkagent.Context, agentName string, taskMode bool, req *adkmodel.LLMRequest, reason string) {
	delegate := !g.matches(ctx, agentName)
	if !delegate {
		g.mu.Lock()
		delegate = g.lastRefusedByParent || g.steps <= g.maxSteps
		g.mu.Unlock()
	}
	if delegate {
		callGatePrepareFinalReport(g.parent, ctx, agentName, taskMode, req, reason)
		return
	}
	if taskMode {
		stripToFinalReport(req, reason)
		return
	}
	stripToChatFinalReport(req, reason)
}

func withTurnStepGate(ctx context.Context, agentName, sessionID string, maxSteps int, finalReport bool) context.Context {
	if maxSteps <= 0 {
		return ctx
	}
	return WithCallGate(ctx, &turnStepGate{
		parent:          CallGateFrom(ctx),
		targetName:      agentName,
		targetSessionID: sessionID,
		maxSteps:        maxSteps,
		allowFinal:      finalReport,
	})
}

// The final-report call withdraws an agent's tools without touching
// the tool declarations the model sees (req.Config.Tools). Claude 5.5
// binds every thinking block's signature to the conversation prefix
// that produced it, and the declared tool set is part of that prefix:
// a request that replays earlier thinking under a different tool list
// is a 400 ("The `tools` list differs from the one this block was
// created with", #1623). The final-report call always replays the
// turn's thinking, so removing declarations there failed every capped
// run that had thought before. Instead:
//
//   - dispatch (req.Tools, which ADK consults to run a call and which
//     never reaches the wire) keeps only what the call may still use,
//     so a call to a withdrawn tool comes back as an error result and
//     nothing runs;
//   - in Chat mode with no allowed return tool, the call also sets
//     function calling to NONE (Anthropic tool_choice "none"), which
//     lies outside the bound prefix;
//   - when completion tools (such as finish_task or return_result) remain
//     allowed, the call sets function calling to VALIDATED with the
//     declared subset of allowed names. Gemini constrains the call to
//     them, OpenAI Responses sends them as allowed_tools, and core-models
//     sends Anthropic no tool_choice at all. ANY with one allowed name
//     would be a forced tool_choice, which Claude 5.5 and thinking
//     requests refuse.

// StripRequestForFinalReport withdraws all tools from req except those listed
// in allowedTools without altering req.Config.Tools declarations (preserving
// signed thinking-block prefixes such as Claude 5.5, #1623).
//
// Dispatch (req.Tools) keeps only entries whose names appear in allowedTools
// (nil when none match). When allowedTools is empty, FunctionCallingConfig is
// set to NONE (if req declares any tools); when allowedTools is non-empty and
// at least one allowed tool is declared in req.Config.Tools,
// FunctionCallingConfig is set to VALIDATED with those declared names. If
// nudge is non-empty, it is appended to req.Contents as a user-role message.
func StripRequestForFinalReport(req *adkmodel.LLMRequest, allowedTools []string, nudge string) {
	if req == nil {
		return
	}
	if len(allowedTools) == 0 {
		req.Tools = nil
		setFunctionCalling(req, &genai.FunctionCallingConfig{Mode: genai.FunctionCallingConfigModeNone})
	} else {
		allowSet := make(map[string]struct{}, len(allowedTools))
		for _, name := range allowedTools {
			if name != "" {
				allowSet[name] = struct{}{}
			}
		}
		if req.Tools != nil {
			kept := make(map[string]any, len(allowSet))
			for name, t := range req.Tools {
				if _, ok := allowSet[name]; ok {
					kept[name] = t
				}
			}
			if len(kept) == 0 {
				req.Tools = nil
			} else {
				req.Tools = kept
			}
		}
		var declaredAllowed []string
		seen := make(map[string]struct{}, len(allowSet))
		for _, name := range declaredFunctionNames(req) {
			if _, ok := allowSet[name]; !ok {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			declaredAllowed = append(declaredAllowed, name)
		}
		if len(declaredAllowed) > 0 {
			setFunctionCalling(req, &genai.FunctionCallingConfig{
				Mode:                 genai.FunctionCallingConfigModeValidated,
				AllowedFunctionNames: declaredAllowed,
			})
		} else if req.Config != nil && req.Config.ToolConfig != nil && req.Config.ToolConfig.FunctionCallingConfig != nil {
			// Clear any pre-existing FunctionCallingConfig (such as ANY) so a
			// disallowed tool can never be forced when none of allowedTools
			// are declared; leave an unset ToolConfig nil so undeclared names
			// are never sent on Gemini.
			setFunctionCalling(req, &genai.FunctionCallingConfig{Mode: genai.FunctionCallingConfigModeNone})
		}
	}
	if nudge != "" {
		req.Contents = append(slices.Clone(req.Contents), genai.NewContentFromText(nudge, genai.RoleUser))
	}
}

func stripToChatFinalReport(req *adkmodel.LLMRequest, reason string) {
	StripRequestForFinalReport(req, nil, fmt.Sprintf(ChatFinalReportInstruction, reason))
}

func stripToFinalReport(req *adkmodel.LLMRequest, reason string) {
	StripRequestForFinalReport(req, []string{FinishTaskToolName}, fmt.Sprintf(FinalReportInstruction, reason))
}

// setFunctionCalling sets fcc on a request that declares tools, copying
// the ToolConfig so the rest of it (retrieval, server-side tool flags)
// is kept and a shared one is never written through.
func setFunctionCalling(req *adkmodel.LLMRequest, fcc *genai.FunctionCallingConfig) {
	if req.Config == nil || len(req.Config.Tools) == 0 {
		return
	}
	var tc genai.ToolConfig
	if req.Config.ToolConfig != nil {
		tc = *req.Config.ToolConfig
	}
	tc.FunctionCallingConfig = fcc
	req.Config.ToolConfig = &tc
}

// declaredFunctionNames lists the function declarations req sends.
func declaredFunctionNames(req *adkmodel.LLMRequest) []string {
	var out []string
	if req.Config == nil {
		return out
	}
	for _, gt := range req.Config.Tools {
		if gt == nil {
			continue
		}
		for _, fd := range gt.FunctionDeclarations {
			if fd != nil {
				out = append(out, fd.Name)
			}
		}
	}
	return out
}

// newSubagentDispatcher wraps a ModeTask or ModeSingleTurn adkagent.Agent
// in a single-node workflowagent so ADK's runner.New accepts it as a
// runner root. ADK's runner requires a root LlmAgent to be in ModeChat,
// whereas workflowagent.New has no such restriction and delegates directly
// to workflow.RunNode.
//
// Passing nil as the node input causes RunLLMAgentAsNode to consume the
// user message runner.Run already appended to the session, avoiding a
// duplicate user event in the subsession.
func newSubagentDispatcher(name string, sp adkagent.Agent) (adkagent.Agent, error) {
	if sp == nil {
		return nil, fmt.Errorf("agent: subagent %q is nil", name)
	}
	spNode, err := workflow.NewAgentNode(sp, workflow.NodeConfig{})
	if err != nil {
		return nil, err
	}
	dyn := workflow.NewDynamicNode[any, any](name+"_dispatch",
		func(ctx adkagent.Context, _ any, _ func(*session.Event) error) (any, error) {
			return workflow.RunNode[any](ctx, spNode, nil)
		}, workflow.NodeConfig{})
	return workflowagent.New(workflowagent.Config{
		Name:        name + "_runner",
		Description: "Single-subagent workflow wrapper for " + name + ".",
		Edges:       workflow.Chain(workflow.Start, dyn),
		SubAgents:   []adkagent.Agent{sp},
	})
}

func buildInnerLLMAgent(o *options, model adkmodel.LLM, instructionProvider llmagent.InstructionProvider, toolsets []tool.Toolset) (inner, runnerRoot adkagent.Agent, err error) {
	switch o.subagentMode {
	case "", SubagentModeChat:
		if o.outputSchema != nil {
			return nil, nil, fmt.Errorf("agent: OutputSchema requires SubagentModeTask or SubagentModeSingleTurn")
		}
	case SubagentModeTask:
	case SubagentModeSingleTurn:
		if len(o.tools) > 0 || len(o.toolsets) > 0 || len(o.subagents) > 0 {
			return nil, nil, fmt.Errorf("agent: SubagentModeSingleTurn allows no tools, toolsets, or subagents")
		}
	default:
		return nil, nil, fmt.Errorf("agent: unknown SubagentMode %q", o.subagentMode)
	}
	if o.thinkingLevel != "" && !config.IsThinkingLevel(o.thinkingLevel) {
		return nil, nil, fmt.Errorf("agent: unknown thinking level %q (want minimal, low, medium, high, xhigh or max)", o.thinkingLevel)
	}

	cfg := llmagent.Config{
		Name:                o.name,
		Model:               model,
		Description:         o.description,
		Tools:               o.tools,
		Toolsets:            toolsets,
		OutputSchema:        o.outputSchema,
		BeforeToolCallbacks: []llmagent.BeforeToolCallback{cancelBeforeToolCallback},
		AfterModelCallbacks: o.afterModelCallbacks,
	}
	switch o.subagentMode {
	case SubagentModeTask:
		cfg.Mode = llmagent.ModeTask
		cfg.DisallowTransferToParent = true
		cfg.DisallowTransferToPeers = true
		cfg.BeforeModelCallbacks = gated(o.name, o.outputSchema, true, o.beforeModelCallbacks)
		cfg.BeforeToolCallbacks = append(cfg.BeforeToolCallbacks, finishTaskToolCallbacks(o.outputSchema)...)
		if o.outputSchema == nil && len(o.afterModelCallbacks) == 0 {
			cfg.AfterModelCallbacks = []llmagent.AfterModelCallback{FinishOnStall(o.name, nil)}
		}
	case SubagentModeSingleTurn:
		cfg.Mode = llmagent.ModeSingleTurn
		cfg.DisallowTransferToParent = true
		cfg.DisallowTransferToPeers = true
		cfg.BeforeModelCallbacks = gated(o.name, o.outputSchema, false, o.beforeModelCallbacks)
	default:
		cfg.BeforeModelCallbacks = gated(o.name, nil, false, o.beforeModelCallbacks)
		if o.disallowTransferSet {
			cfg.DisallowTransferToParent = o.disallowTransferToParent
			cfg.DisallowTransferToPeers = o.disallowTransferToPeers
		}
	}
	// Last, after the caller's callbacks: a level fills only what they
	// left unset (WithThinkingLevel).
	if o.thinkingLevel != "" {
		cfg.BeforeModelCallbacks = append(cfg.BeforeModelCallbacks,
			thinkingLevelCallback(genai.ThinkingLevel(strings.ToUpper(o.thinkingLevel))))
	}
	// Left nil when there is no prompt, which is not the same as a
	// provider that returns "". ADK's Instruction branch skips an empty
	// string; the provider branch does not, so setting it
	// unconditionally would append an empty system part where a
	// consumer previously got no system instruction at all — reachable
	// via WithInstruction("") or a whitespace-only --system-prompt-file.
	// The Anthropic adapter drops empty parts; Gemini forwards them.
	if instructionProvider != nil {
		cfg.InstructionProvider = instructionProvider
	}
	inner, err = llmagent.New(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("agent: build llmagent: %w", err)
	}
	runnerRoot = inner
	if o.subagentMode == SubagentModeTask || o.subagentMode == SubagentModeSingleTurn {
		runnerRoot, err = newSubagentDispatcher(o.name, inner)
		if err != nil {
			return nil, nil, fmt.Errorf("agent: wrap subagent dispatcher: %w", err)
		}
	}
	return inner, runnerRoot, nil
}

// subagentTaskResult is the tool return value for a SubagentModeTask or
// SubagentModeSingleTurn subagent tool call (#1401). When the subagent
// produces a structured object (via OutputSchema), Output carries the
// validated map and Result carries its JSON serialization for callers
// that read Result.
type subagentTaskResult struct {
	Result         string           `json:"result"`
	Output         map[string]any   `json:"output,omitempty"`
	Calls          []toolcalls.Call `json:"calls,omitempty"`
	CallsTruncated int              `json:"calls_truncated,omitempty"`
	CallsNote      string           `json:"calls_note,omitempty"`
}

func (r subagentTaskResult) withCalls(rec *toolcalls.Recorder) subagentTaskResult {
	r.Calls, r.CallsTruncated = rec.Calls(), rec.Dropped()
	r.CallsNote = toolcalls.NoteForCalls(r.Calls, r.CallsTruncated)
	return r
}

func formatTaskOutput(lastOutput any, fallbackText string, hasSchema bool) (string, map[string]any) {
	switch v := lastOutput.(type) {
	case map[string]any:
		if !hasSchema {
			if res, ok := v["result"].(string); ok && len(v) == 1 {
				return res, nil
			}
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return fallbackText, v
		}
		return string(raw), v
	case string:
		if hasSchema {
			var parsed map[string]any
			if err := json.Unmarshal([]byte(v), &parsed); err == nil && parsed != nil {
				return v, parsed
			}
		}
		return v, nil
	default:
		if lastOutput != nil {
			if raw, err := json.Marshal(lastOutput); err == nil {
				var parsed map[string]any
				if json.Unmarshal(raw, &parsed) == nil && parsed != nil {
					return string(raw), parsed
				}
				return string(raw), nil
			}
		}
		return fallbackText, nil
	}
}

var (
	supportedSchemaTypes = map[genai.Type]bool{
		genai.TypeString:  true,
		genai.TypeInteger: true,
		genai.TypeNumber:  true,
		genai.TypeBoolean: true,
		genai.TypeArray:   true,
		genai.TypeObject:  true,
	}
	schemaExts = map[string]bool{".json": true, ".yaml": true, ".yml": true}
)

// ParseOutputSchema parses an inline JSON Schema string ("{...}") or loads
// a .json/.yaml/.yml schema file resolved against baseDirs, normalizes type
// names to uppercase genai.Type constants, and validates that every node is
// supported by ADK's output validator (#1401, #1450).
func ParseOutputSchema(raw string, baseDirs ...string) (*genai.Schema, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var data []byte
	if strings.HasPrefix(trimmed, "{") {
		data = []byte(trimmed)
	} else {
		ext := strings.ToLower(filepath.Ext(trimmed))
		if !schemaExts[ext] {
			return nil, fmt.Errorf("output_schema %q has extension %q (want .json, .yaml, or .yml)", raw, ext)
		}
		path, err := resolveSchemaPath(trimmed, baseDirs)
		if err != nil {
			return nil, err
		}
		data, err = os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("output_schema %q: %w", raw, err)
		}
	}
	var doc any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("output_schema: parse: %w", err)
	}
	if doc == nil {
		return nil, errors.New("output_schema: document is empty")
	}
	buf, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("output_schema: re-encode: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(buf))
	dec.DisallowUnknownFields()
	var schema genai.Schema
	if err := dec.Decode(&schema); err != nil {
		return nil, fmt.Errorf("output_schema: decode: %w", err)
	}
	normalizeOutputSchema(&schema)
	if err := checkOutputSchema(&schema, "$"); err != nil {
		return nil, fmt.Errorf("output_schema: %w", err)
	}
	return &schema, nil
}

func resolveSchemaPath(ref string, baseDirs []string) (string, error) {
	if filepath.IsAbs(ref) {
		if len(baseDirs) > 0 {
			return "", fmt.Errorf("output_schema %q must be a relative path, not absolute", ref)
		}
		return ref, nil
	}
	fromSlash := filepath.FromSlash(ref)
	var firstScopeErr error
	for _, base := range baseDirs {
		if base == "" {
			continue
		}
		absBase, err := filepath.Abs(base)
		if err != nil {
			continue
		}
		scopeRoot := absBase
		if b := filepath.Base(absBase); (b == "subagents" || b == "specialists") && filepath.Base(filepath.Dir(absBase)) == ".agents" {
			scopeRoot = filepath.Dir(absBase)
		}
		cand := filepath.Join(absBase, fromSlash)
		if scopeRoot != absBase && !strings.HasPrefix(filepath.ToSlash(ref), "../") {
			if _, err := os.Stat(cand); errors.Is(err, os.ErrNotExist) {
				alt := filepath.Join(scopeRoot, fromSlash)
				if _, aerr := os.Stat(alt); aerr == nil {
					cand = alt
				}
			}
		}
		if err := ensureAgentSchemaWithinScope(cand, scopeRoot); err != nil {
			if firstScopeErr == nil {
				firstScopeErr = fmt.Errorf("output_schema %q: %w", ref, err)
			}
			continue
		}
		if _, err := os.Stat(cand); err == nil {
			return cand, nil
		}
	}
	if firstScopeErr != nil {
		return "", firstScopeErr
	}
	if len(baseDirs) > 0 && baseDirs[0] != "" {
		return filepath.Join(baseDirs[0], fromSlash), nil
	}
	if strings.HasPrefix(filepath.ToSlash(filepath.Clean(fromSlash)), "../") || filepath.Clean(fromSlash) == ".." {
		return "", fmt.Errorf("output_schema %q: path escapes base directory", ref)
	}
	return fromSlash, nil
}

func ensureAgentSchemaWithinScope(target, scopeRoot string) error {
	canonScope := evalSymlinksPrefix(scopeRoot)
	canonTarget := evalSymlinksPrefix(target)
	rel, err := filepath.Rel(canonScope, canonTarget)
	if err != nil {
		return err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("path escapes scope root (%s)", canonScope)
	}
	return nil
}

func evalSymlinksPrefix(p string) string {
	cur := filepath.Clean(p)
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func normalizeOutputSchema(s *genai.Schema) {
	if s == nil {
		return
	}
	s.Type = genai.Type(strings.ToUpper(string(s.Type)))
	normalizeOutputSchema(s.Items)
	for _, p := range s.Properties {
		normalizeOutputSchema(p)
	}
	for _, a := range s.AnyOf {
		normalizeOutputSchema(a)
	}
}

func checkOutputSchema(s *genai.Schema, path string) error {
	if s == nil {
		return fmt.Errorf("%s: null schema", path)
	}
	if s.Type == "" {
		return fmt.Errorf("%s: missing type", path)
	}
	if !supportedSchemaTypes[s.Type] {
		return fmt.Errorf("%s: type %q is not one of object, array, string, integer, number, boolean", path, s.Type)
	}
	if path == "$" && s.Type != genai.TypeObject {
		return fmt.Errorf("$: top-level type must be object, got %q", s.Type)
	}
	if len(s.Enum) > 0 && s.Type != genai.TypeString {
		return fmt.Errorf("%s: enum is only supported on string type, got %q", path, s.Type)
	}
	for i, branch := range s.AnyOf {
		if err := checkOutputSchema(branch, fmt.Sprintf("%s.anyOf[%d]", path, i)); err != nil {
			return err
		}
	}
	switch s.Type {
	case genai.TypeArray:
		if s.Items == nil {
			return fmt.Errorf("%s: array has no items schema", path)
		}
		if err := checkOutputSchema(s.Items, path+"[]"); err != nil {
			return err
		}
	case genai.TypeObject:
		if len(s.Properties) == 0 && len(s.AnyOf) == 0 {
			return fmt.Errorf("%s: object has no properties", path)
		}
		keys := make([]string, 0, len(s.Properties))
		for k := range s.Properties {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, name := range keys {
			if err := checkOutputSchema(s.Properties[name], path+"."+name); err != nil {
				return err
			}
		}
		for _, req := range s.Required {
			if _, ok := s.Properties[req]; !ok {
				return fmt.Errorf("%s: required property %q is not in properties (%s)", path, req, strings.Join(keys, ", "))
			}
		}
	}
	return nil
}

type turnStoppedKey struct{}

func withTurnStopped(ctx context.Context, flag *atomic.Bool) context.Context {
	if ctx == nil || flag == nil {
		return ctx
	}
	return context.WithValue(ctx, turnStoppedKey{}, flag)
}

func isTurnStopped(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	flag, ok := ctx.Value(turnStoppedKey{}).(*atomic.Bool)
	return ok && flag != nil && flag.Load()
}

type deadlineExemptToolsKey struct{}

// WithDeadlineExemptTools marks the named completion tools as exempt from
// cancelBeforeToolCallback's DeadlineExceeded guard (while still refusing
// when the consumer explicitly stopped the iterator or cancelled ctx with
// context.Canceled). Used by pkg/agent/autonomous so MaxWallclock-deferred
// return_result/finish_task calls can still bank DoneDetail without allowing
// ordinary exploratory or mutating tools to dispatch past a deadline (#1304).
func WithDeadlineExemptTools(ctx context.Context, names ...string) context.Context {
	if ctx == nil || len(names) == 0 {
		return ctx
	}
	set := make(map[string]struct{}, len(names))
	for _, n := range names {
		if n != "" {
			set[n] = struct{}{}
		}
	}
	if len(set) == 0 {
		return ctx
	}
	return context.WithValue(ctx, deadlineExemptToolsKey{}, set)
}

func isDeadlineExemptTool(ctx context.Context, t tool.Tool) bool {
	if ctx == nil || t == nil {
		return false
	}
	set, _ := ctx.Value(deadlineExemptToolsKey{}).(map[string]struct{})
	_, ok := set[t.Name()]
	return ok
}

// cancelBeforeToolCallback refuses to dispatch a tool handler once the turn
// context is dead or the consumer has stopped the Run iterator. ADK's
// workflow scheduler closes both ctx.Done() and eventItem.processed when a
// consumer breaks out of Runner.Run (for example on a mid-turn MaxCost or
// MaxWallclock exploratory-tool cutoff), so a random select pick on
// <-processed can otherwise enter handleFunctionCalls with a dead context
// and invoke a non-ctx-checking tool handler. Only tools explicitly marked
// via WithDeadlineExemptTools (return_result/finish_task) may proceed on
// bare DeadlineExceeded when the consumer did not stop the iterator (#1304).
func cancelBeforeToolCallback(ctx adkagent.Context, t tool.Tool, _ map[string]any) (map[string]any, error) {
	if ctx == nil {
		return nil, nil
	}
	if isTurnStopped(ctx) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, context.Canceled
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) && isDeadlineExemptTool(ctx, t) {
			return nil, nil
		}
		return nil, err
	}
	return nil, nil
}

func finishTaskToolCallbacks(schema *genai.Schema) []llmagent.BeforeToolCallback {
	if schema == nil {
		return nil
	}
	return []llmagent.BeforeToolCallback{
		func(_ adkagent.Context, t tool.Tool, args map[string]any) (map[string]any, error) {
			if t == nil || t.Name() != FinishTaskToolName {
				return nil, nil
			}
			if err := ValidateOutputValue(schema, args); err != nil {
				return map[string]any{"error": fmt.Sprintf("invalid %s arguments: %v", FinishTaskToolName, err)}, nil
			}
			return nil, nil
		},
	}
}

// ValidateOutputValue checks val against schema, including enum and anyOf
// constraints that ADK's built-in ValidateMapOnSchema skips (#1450).
func ValidateOutputValue(schema *genai.Schema, val any) error {
	if schema == nil {
		return nil
	}
	if s, ok := val.(string); ok {
		var parsed any
		if err := json.Unmarshal([]byte(s), &parsed); err != nil {
			return fmt.Errorf("invalid JSON output: %w", err)
		}
		val = parsed
	}
	return validateSchemaNode(schema, val, "$")
}

func validateSchemaNode(s *genai.Schema, val any, path string) error {
	if s == nil {
		return nil
	}
	if val == nil {
		if s.Nullable != nil && *s.Nullable {
			return nil
		}
		return fmt.Errorf("%s: value is null", path)
	}
	if len(s.AnyOf) > 0 {
		var branchErrs []string
		matched := false
		for _, branch := range s.AnyOf {
			if err := validateSchemaNode(branch, val, path); err == nil {
				matched = true
				break
			} else {
				branchErrs = append(branchErrs, err.Error())
			}
		}
		if !matched {
			return fmt.Errorf("%s: value %v did not match anyOf (%s)", path, val, strings.Join(branchErrs, "; "))
		}
		if s.Type == "" {
			return nil
		}
	}
	if len(s.Enum) > 0 {
		strVal, ok := val.(string)
		if !ok || !slices.Contains(s.Enum, strVal) {
			return fmt.Errorf("%s: value %v is not one of enum %v", path, val, s.Enum)
		}
	}
	switch s.Type {
	case genai.TypeString:
		if _, ok := val.(string); !ok {
			return fmt.Errorf("%s: expected string, got %T", path, val)
		}
	case genai.TypeBoolean:
		if _, ok := val.(bool); !ok {
			return fmt.Errorf("%s: expected boolean, got %T", path, val)
		}
	case genai.TypeInteger:
		if !isIntegerValue(val) {
			return fmt.Errorf("%s: expected integer, got %v (%T)", path, val, val)
		}
	case genai.TypeNumber:
		if !isNumberValue(val) {
			return fmt.Errorf("%s: expected number, got %v (%T)", path, val, val)
		}
	case genai.TypeArray:
		arr, ok := val.([]any)
		if !ok {
			return fmt.Errorf("%s: expected array, got %T", path, val)
		}
		for i, elem := range arr {
			if err := validateSchemaNode(s.Items, elem, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case genai.TypeObject:
		obj, ok := val.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: expected object, got %T", path, val)
		}
		for _, req := range s.Required {
			if _, present := obj[req]; !present {
				return fmt.Errorf("%s: missing required field %q", path, req)
			}
		}
		for k, v := range obj {
			propSchema, ok := s.Properties[k]
			if !ok {
				return fmt.Errorf("%s: unexpected property %q", path, k)
			}
			if err := validateSchemaNode(propSchema, v, path+"."+k); err != nil {
				return err
			}
		}
	}
	return nil
}

func isIntegerValue(v any) bool {
	switch n := v.(type) {
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return true
	case float64:
		return !math.IsNaN(n) && !math.IsInf(n, 0) && math.Trunc(n) == n
	case json.Number:
		_, err := n.Int64()
		return err == nil
	default:
		return false
	}
}

func isNumberValue(v any) bool {
	if isIntegerValue(v) {
		return true
	}
	switch n := v.(type) {
	case float32:
		return !math.IsNaN(float64(n)) && !math.IsInf(float64(n), 0)
	case float64:
		return !math.IsNaN(n) && !math.IsInf(n, 0)
	case json.Number:
		_, err := n.Float64()
		return err == nil
	default:
		return false
	}
}
