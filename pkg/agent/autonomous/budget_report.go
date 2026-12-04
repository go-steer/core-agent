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

package autonomous

import (
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
)

// DefaultSoftBudgetThreshold is the recommended fraction of WithMaxCost at
// which WithSoftBudgetNotice injects a single wrap-up notice before the hard
// budget ceiling stops the run (#1304).
const DefaultSoftBudgetThreshold = 0.80

// DefaultSoftTurnsRemaining is the remaining-turns window within which
// WithSoftBudgetNotice injects a single wrap-up notice when WithMaxTurns is
// configured (and at least one turn has completed) (#1304).
const DefaultSoftTurnsRemaining = 2

// finalReportSynthesisTimeout bounds the synthesis window granted to the
// final-report call after any budget ceiling fires, so a wedged provider
// cannot hang teardown while an expired wall-clock budget does not immediately
// cancel the synthesis call (#1304). Any earlier deadline on the caller
// context is still honored.
const finalReportSynthesisTimeout = 30 * time.Second

// WithFinalReport configures whether hitting a budget ceiling (WithMaxTurns,
// WithMaxCost, WithMaxWallclock, or WithMaxTokens) after at least one model
// call has completed grants ONE final tool-withdrawn synthesis call (#1304).
//
// During the final-report call, all investigative tools are withdrawn from
// dispatch while keeping declared tool schemas intact (preserving signed
// thinking-block prefixes such as Claude 5.5, #1623); only the declared
// return/done tool(s) or finish_task remain callable (or none when no
// completion tool is registered). The run still records its honest budget
// StopReason alongside any banked return or synthesized final text.
func WithFinalReport(enabled bool) Option {
	return func(c *autoConfig) { c.finalReport = enabled }
}

// WithSoftBudgetNotice enables an optional soft wrap-up notice injected at
// most once per autonomous run when either:
//
//   - WithMaxCost is > 0 and cumulative spend reaches threshold * maxCostUSD
//     (checked both mid-turn after the crossing tool batch settles and between
//     outer turns), or
//   - WithMaxTurns is > 0, at least one turn has completed, and the remaining
//     turns (maxTurns - completedTurns) are <= DefaultSoftTurnsRemaining (2).
//
// threshold must lie in (0, 1) (for example DefaultSoftBudgetThreshold, 0.80);
// values <= 0, >= 1, or NaN disable the notice. The 100% hard budget ceilings
// remain intact if the model ignores the notice (#1304).
func WithSoftBudgetNotice(threshold float64) Option {
	return func(c *autoConfig) {
		if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold <= 0 || threshold >= 1 {
			c.softBudgetThreshold = 0
			return
		}
		c.softBudgetThreshold = threshold
	}
}

// budgetController coordinates per-run FinalReport gating (at most one
// tool-withdrawn synthesis call on budget exhaustion) and optional soft budget
// wrap-up notices (at most one per run) across both mid-turn and between-turn
// boundaries (#1304).
//
// It implements agent.CallGate, agent.FinalReportGate,
// agent.FinalReportPreparer, and agent.ContextCallGate. All checks are scoped
// to the autonomous agent's own AgentName and SessionID so nested subagents
// spawned from inside an autonomous turn are never gated by their parent's
// controller.
type budgetController struct {
	mu sync.Mutex

	parentGate          agent.CallGate
	targetAgentName     string
	targetSessionID     string
	allowFinal          bool
	allowedFinalTools   []string
	softBudgetThreshold float64
	maxCostUSD          float64
	maxTurns            int

	tripReason          string
	finalGranted        bool
	inFinalReport       bool
	lastRefusedByParent bool

	noticeEmitted bool
}

var (
	_ agent.CallGate            = (*budgetController)(nil)
	_ agent.FinalReportGate     = (*budgetController)(nil)
	_ agent.FinalReportPreparer = (*budgetController)(nil)
	_ agent.ContextCallGate     = (*budgetController)(nil)
)

func newBudgetController(parentGate agent.CallGate, cfg *autoConfig, a *agent.Agent, priorNoticeEmitted, priorFinalUsed bool) *budgetController {
	if cfg == nil || (!cfg.finalReport && cfg.softBudgetThreshold <= 0) {
		return nil
	}
	var (
		agentName string
		sessionID string
	)
	if a != nil {
		agentName = a.AgentName()
		sessionID = a.SessionID()
	}
	return &budgetController{
		parentGate:          parentGate,
		targetAgentName:     agentName,
		targetSessionID:     sessionID,
		allowFinal:          cfg.finalReport,
		allowedFinalTools:   slices.Clone(cfg.doneToolNames()),
		softBudgetThreshold: cfg.softBudgetThreshold,
		maxCostUSD:          cfg.maxCostUSD,
		maxTurns:            cfg.maxTurns,
		finalGranted:        priorFinalUsed,
		noticeEmitted:       priorNoticeEmitted,
	}
}

func (c *budgetController) matchesAgent(agentName string) bool {
	return c.targetAgentName == "" || agentName == "" || agentName == c.targetAgentName
}

func (c *budgetController) matches(ctx adkagent.Context, agentName string) bool {
	if ctx != nil && c.targetSessionID != "" && ctx.SessionID() != "" && ctx.SessionID() != c.targetSessionID {
		return false
	}
	return c.matchesAgent(agentName)
}

func parentGateAllow(parent agent.CallGate, ctx adkagent.Context, agentName string) error {
	if parent == nil {
		return nil
	}
	if ctx != nil {
		if cg, ok := parent.(agent.ContextCallGate); ok {
			return cg.AllowContext(ctx)
		}
	}
	return parent.Allow(agentName)
}

func parentGateAllowFinalReport(parent agent.CallGate, ctx adkagent.Context, agentName string) bool {
	if parent == nil {
		return false
	}
	if ctx != nil {
		if cg, ok := parent.(agent.ContextCallGate); ok {
			return cg.AllowFinalReportContext(ctx)
		}
	}
	if frg, ok := parent.(agent.FinalReportGate); ok {
		return frg.AllowFinalReport(agentName)
	}
	return false
}

func parentGatePrepareFinalReport(parent agent.CallGate, ctx adkagent.Context, agentName string, taskMode bool, req *adkmodel.LLMRequest, reason string) {
	if ctx != nil {
		if cg, ok := parent.(agent.ContextCallGate); ok {
			cg.PrepareFinalReportContext(ctx, taskMode, req, reason)
			return
		}
	}
	if prep, ok := parent.(agent.FinalReportPreparer); ok {
		prep.PrepareFinalReport(agentName, taskMode, req, reason)
		return
	}
	if taskMode {
		agent.StripRequestForFinalReport(req, []string{agent.FinishTaskToolName}, fmt.Sprintf(agent.FinalReportInstruction, reason))
		return
	}
	agent.StripRequestForFinalReport(req, nil, fmt.Sprintf(agent.ChatFinalReportInstruction, reason))
}

// Allow implements agent.CallGate.
func (c *budgetController) Allow(agentName string) error {
	return c.allow(nil, agentName)
}

// AllowContext implements agent.ContextCallGate.
func (c *budgetController) AllowContext(ctx adkagent.Context) error {
	name := ""
	if ctx != nil {
		name = ctx.AgentName()
	}
	return c.allow(ctx, name)
}

func (c *budgetController) allow(ctx adkagent.Context, agentName string) error {
	if c.parentGate != nil {
		if err := parentGateAllow(c.parentGate, ctx, agentName); err != nil {
			if c.matches(ctx, agentName) {
				c.mu.Lock()
				c.lastRefusedByParent = true
				c.mu.Unlock()
			}
			return err
		}
	}
	if !c.matches(ctx, agentName) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastRefusedByParent = false
	if c.tripReason != "" {
		return errors.New(c.tripReason)
	}
	return nil
}

// AllowFinalReport implements agent.FinalReportGate.
func (c *budgetController) AllowFinalReport(agentName string) bool {
	return c.allowFinalReport(nil, agentName)
}

// AllowFinalReportContext implements agent.ContextCallGate.
func (c *budgetController) AllowFinalReportContext(ctx adkagent.Context) bool {
	name := ""
	if ctx != nil {
		name = ctx.AgentName()
	}
	return c.allowFinalReport(ctx, name)
}

func (c *budgetController) allowFinalReport(ctx adkagent.Context, agentName string) bool {
	if !c.matches(ctx, agentName) {
		return parentGateAllowFinalReport(c.parentGate, ctx, agentName)
	}
	c.mu.Lock()
	if c.lastRefusedByParent {
		c.mu.Unlock()
		return parentGateAllowFinalReport(c.parentGate, ctx, agentName)
	}
	if c.tripReason != "" {
		if c.allowFinal && !c.finalGranted {
			c.finalGranted = true
			c.inFinalReport = true
			c.mu.Unlock()
			return true
		}
		c.inFinalReport = false
		c.mu.Unlock()
		return false
	}
	c.mu.Unlock()
	return parentGateAllowFinalReport(c.parentGate, ctx, agentName)
}

// PrepareFinalReport implements agent.FinalReportPreparer.
func (c *budgetController) PrepareFinalReport(agentName string, taskMode bool, req *adkmodel.LLMRequest, reason string) {
	c.prepareFinalReport(nil, agentName, taskMode, req, reason)
}

// PrepareFinalReportContext implements agent.ContextCallGate.
func (c *budgetController) PrepareFinalReportContext(ctx adkagent.Context, taskMode bool, req *adkmodel.LLMRequest, reason string) {
	name := ""
	if ctx != nil {
		name = ctx.AgentName()
	}
	c.prepareFinalReport(ctx, name, taskMode, req, reason)
}

func (c *budgetController) prepareFinalReport(ctx adkagent.Context, agentName string, taskMode bool, req *adkmodel.LLMRequest, reason string) {
	c.mu.Lock()
	ours := c.matches(ctx, agentName) && !c.lastRefusedByParent && c.tripReason != ""
	allowed := c.allowedFinalTools
	c.mu.Unlock()

	if !ours {
		parentGatePrepareFinalReport(c.parentGate, ctx, agentName, taskMode, req, reason)
		return
	}

	// maybeRunFinalReport sends the synthesis instruction as the persisted user
	// prompt for this turn, so nudge is empty here to avoid duplicating it.
	if taskMode {
		agent.StripRequestForFinalReport(req, []string{agent.FinishTaskToolName}, "")
		return
	}
	declared := declaredMatchingTools(req, allowed)
	if len(declared) > 0 {
		agent.StripRequestForFinalReport(req, declared, "")
		return
	}
	agent.StripRequestForFinalReport(req, nil, "")
}

// armFinalReportTurn configures the gate for the dedicated bounded final-report
// synthesis turn. Returns false if FinalReport is disabled or already spent.
func (c *budgetController) armFinalReportTurn(reason string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.allowFinal || c.finalGranted {
		return false
	}
	c.tripReason = reason
	return true
}

// resetFinalReportForNewWork re-arms FinalReport eligibility only after a
// resumed run with a raised budget completes real new model work.
func (c *budgetController) resetFinalReportForNewWork() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tripReason == "" && !c.finalGranted && !c.inFinalReport {
		return
	}
	c.tripReason = ""
	c.finalGranted = false
	c.inFinalReport = false
}

func (c *budgetController) forbidFurtherCalls() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finalGranted = true
	c.inFinalReport = false
}

func (c *budgetController) isInFinalReport() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inFinalReport
}

func (c *budgetController) tripped() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tripReason != ""
}

func (c *budgetController) noticeWasEmitted() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.noticeEmitted
}

func (c *budgetController) shouldBreakForSoftNotice(spentUSD float64) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.noticeEmitted && c.softBudgetThreshold > 0 && c.maxCostUSD > 0 &&
		spentUSD >= c.maxCostUSD*c.softBudgetThreshold && spentUSD < c.maxCostUSD
}

// takeMidTurnCostNotice consumes the one-shot soft-notice latch for a mid-turn
// cost crossing and returns the user prompt to persist into the session.
func (c *budgetController) takeMidTurnCostNotice(spentUSD float64, primaryTool string) string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.noticeEmitted || c.softBudgetThreshold <= 0 || c.maxCostUSD <= 0 {
		return ""
	}
	if spentUSD < c.maxCostUSD*c.softBudgetThreshold {
		return ""
	}
	c.noticeEmitted = true
	return formatSoftBudgetNotice(spentUSD, c.maxCostUSD, 0, c.maxTurns, primaryTool)
}

// takeBetweenTurnNotice checks whether a soft wrap-up notice should be
// appended to the upcoming outer turn's prompt, consuming the one-shot latch
// when triggered.
func (c *budgetController) takeBetweenTurnNotice(spentUSD float64, completedTurns int, primaryTool string) string {
	if c == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.noticeEmitted || c.softBudgetThreshold <= 0 {
		return ""
	}
	costHit := c.maxCostUSD > 0 && spentUSD >= c.maxCostUSD*c.softBudgetThreshold
	turnsRem := 0
	turnsHit := c.maxTurns > 0 && completedTurns > 0 && c.maxTurns-completedTurns <= DefaultSoftTurnsRemaining
	if turnsHit {
		turnsRem = c.maxTurns - completedTurns
	}
	if !costHit && !turnsHit {
		return ""
	}
	c.noticeEmitted = true
	costArg := 0.0
	if costHit {
		costArg = spentUSD
	}
	return formatSoftBudgetNotice(costArg, c.maxCostUSD, turnsRem, c.maxTurns, primaryTool)
}

func declaredMatchingTools(req *adkmodel.LLMRequest, allowed []string) []string {
	if req == nil || req.Config == nil || len(allowed) == 0 {
		return nil
	}
	declaredSet := make(map[string]struct{})
	for _, gt := range req.Config.Tools {
		if gt == nil {
			continue
		}
		for _, fd := range gt.FunctionDeclarations {
			if fd != nil && fd.Name != "" {
				declaredSet[fd.Name] = struct{}{}
			}
		}
	}
	if len(declaredSet) == 0 {
		return nil
	}
	out := make([]string, 0, len(allowed))
	seen := make(map[string]struct{}, len(allowed))
	for _, name := range allowed {
		if name == "" {
			continue
		}
		if _, ok := declaredSet[name]; !ok {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

func formatFinalReportWithToolNudge(reason, toolName string) string {
	return fmt.Sprintf(
		"You have reached your budget limit for this run (%s) and your investigative tools have been withdrawn. "+
			"Call %s now with your findings and supporting evidence from the work already completed above. "+
			"If part of the goal was not yet checked, state what remains unchecked rather than guessing.",
		reason, toolName,
	)
}

func formatFinalReportProseNudge(reason string) string {
	return fmt.Sprintf(
		"You have reached your budget limit for this run (%s) and your tools have been withdrawn. "+
			"Respond now with your final report containing the findings and supporting evidence from the work already completed above. "+
			"If part of the goal was not yet checked, state what remains unchecked rather than guessing.",
		reason,
	)
}

func formatSoftBudgetNotice(spentUSD, maxCostUSD float64, turnsRemaining, maxTurns int, primaryTool string) string {
	var parts []string
	if maxCostUSD > 0 && spentUSD > 0 {
		rem := maxCostUSD - spentUSD
		if rem < 0 {
			rem = 0
		}
		parts = append(parts, fmt.Sprintf("used $%.4f of your $%.4f cost budget ($%.4f remaining)", spentUSD, maxCostUSD, rem))
	}
	if maxTurns > 0 && turnsRemaining > 0 {
		noun := "turns"
		if turnsRemaining == 1 {
			noun = "turn"
		}
		if len(parts) > 0 {
			parts = append(parts, fmt.Sprintf("have %d %s remaining of your %d-turn budget", turnsRemaining, noun, maxTurns))
		} else {
			parts = append(parts, fmt.Sprintf("%d %s remaining of your %d-turn budget", turnsRemaining, noun, maxTurns))
		}
	}
	prefix := "Budget notice:"
	if len(parts) > 0 {
		prefix = "Budget notice: you have " + strings.Join(parts, " and ") + "."
	}
	if primaryTool != "" {
		return fmt.Sprintf(
			"%s Stop exploratory tool calls and call %s now with your findings, supporting evidence, and anything still unchecked before the hard budget ceiling stops this run.",
			prefix, primaryTool,
		)
	}
	return fmt.Sprintf(
		"%s Stop exploratory tool calls and respond now with your final report containing your findings, supporting evidence, and anything still unchecked before the hard budget ceiling stops this run.",
		prefix,
	)
}

func formatCostBudgetReason(maxCostUSD, spentUSD float64) string {
	return fmt.Sprintf("cost budget of $%.4f (spent $%.4f)", maxCostUSD, spentUSD)
}

func formatBudgetStopReason(reason StopReason, cfg *autoConfig, res RunResult) string {
	switch reason {
	case StopReasonMaxTurns:
		return fmt.Sprintf("turn budget of %d", cfg.maxTurns)
	case StopReasonMaxCost:
		return formatCostBudgetReason(cfg.maxCostUSD, res.CostUSD)
	case StopReasonWallclockExceeded:
		return fmt.Sprintf("wall-clock budget of %s", cfg.maxWallclock)
	case StopReasonMaxTokens:
		return "token budget"
	default:
		return string(reason)
	}
}

func agentPrimaryReturnTool(a *agent.Agent, cfg *autoConfig) string {
	if a != nil {
		switch a.SubagentMode() {
		case agent.SubagentModeTask:
			return agent.FinishTaskToolName
		case agent.SubagentModeSingleTurn:
			return ""
		}
	}
	names := cfg.doneToolNames()
	if len(names) == 0 {
		return ""
	}
	if a == nil {
		return names[0]
	}
	registered := make(map[string]struct{})
	for _, t := range a.Tools() {
		if t != nil {
			registered[t.Name()] = struct{}{}
		}
	}
	for _, name := range names {
		if _, ok := registered[name]; ok {
			return name
		}
	}
	return ""
}

func formatBetweenTurnFinalPrompt(a *agent.Agent, cfg *autoConfig, reasonDesc string) string {
	if a != nil && a.SubagentMode() == agent.SubagentModeTask {
		return fmt.Sprintf(agent.FinalReportInstruction, reasonDesc)
	}
	if primary := agentPrimaryReturnTool(a, cfg); primary != "" {
		return formatFinalReportWithToolNudge(reasonDesc, primary)
	}
	return formatFinalReportProseNudge(reasonDesc)
}

func hasRefusedText(ev *session.Event) bool {
	if ev == nil || ev.Content == nil {
		return false
	}
	for _, p := range ev.Content.Parts {
		if p == nil {
			continue
		}
		if agent.Refused(p.Text) {
			return true
		}
		if p.FunctionCall != nil && strings.EqualFold(p.FunctionCall.Name, agent.FinishTaskToolName) {
			if res, ok := p.FunctionCall.Args["result"].(string); ok && agent.Refused(res) {
				return true
			}
		}
	}
	return false
}

// isSyntheticFinishTaskCall reports whether fc is a synthetic finish_task call
// injected by agent.FinishOnStall or agent.RefuseOnGate rather than a real
// completion call produced by the model (#1304).
func isSyntheticFinishTaskCall(fc *genai.FunctionCall) bool {
	if fc == nil || !strings.EqualFold(fc.Name, agent.FinishTaskToolName) {
		return false
	}
	res, ok := fc.Args["result"].(string)
	return ok && (agent.Stalled(res) || agent.Refused(res))
}

// callsOnlyRealDoneTools reports whether ev carries at least one genuine
// FunctionCall to one of names (ignoring FinishOnStall/RefuseOnGate synthetic
// finish_task calls) and NO FunctionCalls outside names. Requiring exclusivity
// prevents an over-budget or FinalReport response from smuggling an exploratory
// or delegation tool call alongside a completion tool (#1304).
func callsOnlyRealDoneTools(ev *session.Event, names []string) bool {
	if ev == nil || ev.Content == nil {
		return false
	}
	sawRealDone := false
	for _, p := range ev.Content.Parts {
		if p == nil || p.FunctionCall == nil {
			continue
		}
		if isSyntheticFinishTaskCall(p.FunctionCall) {
			return false
		}
		matched := false
		for _, n := range names {
			if n != "" && strings.EqualFold(p.FunctionCall.Name, n) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
		sawRealDone = true
	}
	return sawRealDone
}

// turnTextCollector accumulates visible (non-thought, non-refused) model text
// during runOneTurn, preferring consolidated non-partial events over streaming
// partials (#641, #1304).
type turnTextCollector struct {
	finals        strings.Builder
	partials      strings.Builder
	sawFinals     bool
	lastModelText string
}

func (c *turnTextCollector) observe(ev *session.Event, bc *budgetController) {
	if ev == nil || ev.Content == nil {
		return
	}
	if bc != nil && bc.tripped() && hasRefusedText(ev) {
		return
	}
	isConsolidatedModel := !ev.Partial && ev.Content.Role == genai.RoleModel
	var stepBuf strings.Builder
	for _, p := range ev.Content.Parts {
		if p == nil || p.Thought || p.Text == "" {
			continue
		}
		if ev.Partial {
			c.partials.WriteString(p.Text)
			continue
		}
		c.sawFinals = true
		if c.finals.Len() > 0 {
			c.finals.WriteByte('\n')
		}
		c.finals.WriteString(p.Text)
		if isConsolidatedModel {
			if stepBuf.Len() > 0 {
				stepBuf.WriteByte('\n')
			}
			stepBuf.WriteString(p.Text)
		}
	}
	if isConsolidatedModel {
		c.lastModelText = stepBuf.String()
	}
}

func (c *turnTextCollector) text() string {
	return collectedText(&c.finals, &c.partials, c.sawFinals)
}

func evalModelStepBudget(
	ev *session.Event,
	bc *budgetController,
	cfg *autoConfig,
	out *turnResult,
	turnNo int,
	priorCostUSD float64,
	startedAt time.Time,
	finalDoneTools []string,
	driverTools []string,
	deferredForDone *bool,
	pendingSoftCalls *int,
) bool {
	if ev == nil || ev.Partial {
		return false
	}
	isModelEvent := ev.Content != nil && ev.Content.Role == genai.RoleModel

	// Inside a granted FinalReport synthesis turn: allow at most one model
	// response (letting an exclusive genuine completion tool execute, while
	// blocking any withdrawn/exploratory or synthetic stall call before dispatch).
	if bc != nil && bc.isInFinalReport() {
		if isModelEvent && !hasRefusedText(ev) {
			out.finalReportUsed = true
			bc.forbidFurtherCalls()
			if !*deferredForDone && callsOnlyRealDoneTools(ev, finalDoneTools) {
				*deferredForDone = true
				return false
			}
			return hasFunctionCall(ev)
		}
		return false
	}
	if bc != nil && bc.tripped() {
		return *deferredForDone && !isModelEvent
	}

	// Hard MaxCost cap: stop immediately before dispatching exploratory tools
	// (matching FinalReport=false and #729); only an exclusive genuine
	// completion tool call is deferred to finish, and if it fails/is denied,
	// stop on its tool-response event before any additional model call.
	spent := priorCostUSD + out.costUSD
	if cfg.maxCostUSD > 0 && spent >= cfg.maxCostUSD {
		if !*deferredForDone && isModelEvent && callsOnlyRealDoneTools(ev, finalDoneTools) {
			*deferredForDone = true
			return false
		}
		out.costCapped = true
		log.Printf("autonomous: turn %d stopped mid-turn: cost $%.4f reached the $%.4f max-cost bound", turnNo, spent, cfg.maxCostUSD)
		return true
	}

	// Hard MaxWallclock cap: stop mid-turn only when the model asks for a tool
	// (or emits a stalled ModeTask synthetic call), never hijacking a Chat
	// natural no-tool completion response.
	if cfg.maxWallclock > 0 && !startedAt.IsZero() && time.Since(startedAt) >= cfg.maxWallclock {
		if *deferredForDone && !isModelEvent {
			out.wallclockCapped = true
			return true
		}
		if isModelEvent && hasFunctionCall(ev) {
			if !*deferredForDone && callsOnlyRealDoneTools(ev, finalDoneTools) {
				*deferredForDone = true
				return false
			}
			out.wallclockCapped = true
			log.Printf("autonomous: turn %d stopped mid-turn: wall-clock %s reached the %s max-wallclock bound", turnNo, time.Since(startedAt), cfg.maxWallclock)
			return true
		}
	}

	return evalSoftNoticeStep(ev, isModelEvent, bc, out, spent, driverTools, pendingSoftCalls)
}

// evalSoftNoticeStep tracks a mid-turn soft-threshold crossing on an
// investigative tool call batch, breaking cleanly once all FunctionResponses
// for that batch commit to the session so executeTurn can persist the soft
// wrap-up notice as a durable user event in the same outer turn (#1304).
func evalSoftNoticeStep(
	ev *session.Event,
	isModelEvent bool,
	bc *budgetController,
	out *turnResult,
	spent float64,
	driverTools []string,
	pendingSoftCalls *int,
) bool {
	if *pendingSoftCalls > 0 {
		if out.awaitingApproval || len(ev.Actions.RequestedToolConfirmations) > 0 || isModelEvent {
			*pendingSoftCalls = 0
			return false
		}
		if ev.Content != nil {
			sawFR := false
			for _, p := range ev.Content.Parts {
				if p != nil && p.FunctionResponse != nil {
					sawFR = true
					*pendingSoftCalls--
				}
			}
			if sawFR && *pendingSoftCalls <= 0 {
				*pendingSoftCalls = 0
				out.softNoticeBreak = true
				return true
			}
		}
		return false
	}
	if bc != nil && isModelEvent && !out.awaitingApproval && bc.shouldBreakForSoftNotice(spent) {
		if hasFunctionCallExcept(ev, driverTools) && !callsAnyTool(ev, driverTools) {
			count := 0
			for _, p := range ev.Content.Parts {
				if p != nil && p.FunctionCall != nil {
					count++
				}
			}
			*pendingSoftCalls = count
		}
	}
	return false
}
