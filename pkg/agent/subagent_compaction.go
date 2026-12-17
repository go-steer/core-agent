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
	"errors"
	"fmt"
	"strings"

	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent/internal/toolcalls"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/models"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

type delegatedCompactorKey struct{}

func withDelegatedCompactor(ctx context.Context, c Compactor) context.Context {
	if c == nil {
		return ctx
	}
	return context.WithValue(ctx, delegatedCompactorKey{}, c)
}

func delegatedCompactorFrom(ctx context.Context) Compactor {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(delegatedCompactorKey{}).(Compactor)
	return c
}

func resolveSubagentCompactor(ctx context.Context, opts SubagentOptions) Compactor {
	if opts.Compactor != nil {
		return opts.Compactor
	}
	if opts.Inner != nil && opts.Inner.compactor != nil {
		return opts.Inner.compactor
	}
	return delegatedCompactorFrom(ctx)
}

func resolveSubagentEventLog(opts SubagentOptions, parentService, wrapped session.Service) *eventlog.Handle {
	bind := func(el *eventlog.Handle) *eventlog.Handle {
		if wrapped == nil {
			return el
		}
		return &eventlog.Handle{
			Stream:  el.Stream,
			Service: wrapped,
		}
	}
	if el := opts.ParentEventLog; el != nil && el.Service != nil {
		// Explicit ParentEventLog (from WithSubagents or direct caller):
		// route out-of-band writes through wrapped (BranchInjectingService
		// over parentService) so custom forwarding wrappers around
		// el.Service preserve both the wrapper and the subagent's Branch.
		return bind(el)
	}
	if opts.ParentEventLog == nil && opts.Inner != nil {
		if el := opts.Inner.eventLog; el != nil && el.Service != nil {
			// When ParentService was omitted, parentService IS
			// Inner.SessionService() (even if wrapped in a custom
			// forwarding service). When ParentService was supplied,
			// only reuse Inner.eventLog if parentService wraps el.Service
			// so durable rows are never misrouted to a different store.
			if opts.ParentService == nil || sessionServiceWraps(parentService, el.Service) {
				return bind(el)
			}
		}
	}
	return nil
}

// maxSyncSubagentCompactionPasses bounds how many times a single
// synchronous subagent delegation may compact and resume after in-turn
// context-budget cuts (#1298). Unlike autonomous/background runs (which
// carry a default MaxTurns cap), SubagentOptions.Budgets defaults to
// zero (unbounded), so this safety cap prevents an infinite cut-compact-
// re-read loop when a tool repeatedly blows the in-turn ceiling.
const maxSyncSubagentCompactionPasses = 8

// newSubagentInvocationAgent constructs an ephemeral, per-invocation
// *Agent that owns this delegation's in-turn context budget, compaction,
// and out-of-band durable event queue without mutating the shared
// opts.Inner (#741, #1298).
func newSubagentInvocationAgent(
	opts SubagentOptions,
	parentService session.Service,
	wrapped session.Service,
	compactor Compactor,
	ownTracker *usage.Tracker,
	appName, userID, subSessionID, modelName string,
) *Agent {
	var sideTrackers []*usage.Tracker
	if opts.ParentTracker != nil {
		sideTrackers = append(sideTrackers, opts.ParentTracker)
	}
	if innerTr := opts.Inner.Tracker(); innerTr != nil && innerTr != opts.ParentTracker {
		sideTrackers = append(sideTrackers, innerTr)
	}
	return &Agent{
		sessionService:    wrapped,
		eventLog:          resolveSubagentEventLog(opts, parentService, wrapped),
		appName:           appName,
		agentName:         opts.Inner.agentName,
		userID:            userID,
		sessionID:         subSessionID,
		model:             opts.Inner.model,
		modelName:         modelName,
		billingBackend:    opts.Inner.billingBackend,
		pricingCatalog:    opts.Inner.pricingCatalog,
		tracker:           ownTracker,
		sideUsageTrackers: sideTrackers,
		compactor:         compactor,
	}
}

type subagentInvocationState struct {
	opts           SubagentOptions
	name           string
	innerUserID    string
	innerModelName string
	subSessionID   string
	skipFinishTask bool
	childCtx       context.Context
	runCtx         context.Context
	runFn          RunnerRunFunc
	served         *models.PriorSuccess
	invAgent       *Agent
	ownTracker     *usage.Tracker
	finalGate      *subagentFinalReportGate
	budget         *subagentCostBook
	history        *requestUsageHistory
	settlers       *SideUsageSettler
	calls          *toolcalls.Recorder
	sb             *strings.Builder
	turns          int
	lastOutput     any
	stopReason     string
	childPark      *childConfirmationPark
}

// runSubagentPasses drives one or more passes of a synchronous subagent
// delegation. A single pass covers normal execution; when the in-turn
// context budget cuts a pass in flight (#1298) and a compactor is wired,
// the subagent repairs any dangling tool calls, compacts its derived
// session, and resumes in a follow-up pass.
func (s *subagentInvocationState) runSubagentPasses(initialMsg *genai.Content) error {
	passMsg := initialMsg
	compactionPasses := 0
	for {
		cut, err := s.runPass(passMsg)
		if err != nil {
			return err
		}
		if !cut {
			return nil
		}
		if ctxErr := s.runCtx.Err(); ctxErr != nil {
			if s.opts.Budgets.MaxWallclock > 0 && errors.Is(ctxErr, context.DeadlineExceeded) && s.childCtx.Err() == nil {
				if s.stopReason == "" {
					s.stopReason = fmt.Sprintf("wall-clock budget of %s", s.opts.Budgets.MaxWallclock)
				}
				return nil
			}
			return fmt.Errorf("subagent %q: run: %w", s.name, ctxErr)
		}
		if s.childPark != nil {
			return nil
		}
		if s.skipFinishTask && s.lastOutput != nil && !isSyntheticSubagentOutput(s.lastOutput) {
			return nil
		}
		finalReportPending := s.finalGate != nil && s.finalGate.pendingFinalReport()
		if !finalReportPending && (s.stopReason != "" || (s.finalGate != nil && s.finalGate.tripped())) {
			return nil
		}
		if compactionPasses >= maxSyncSubagentCompactionPasses {
			if s.stopReason == "" {
				s.stopReason = fmt.Sprintf("in-turn context budget (%d compaction passes)", maxSyncSubagentCompactionPasses)
			}
			return nil
		}
		cont, reason, compactErr := s.compactAfterCut()
		if compactErr != nil {
			return compactErr
		}
		if !cont {
			if s.stopReason == "" && reason != "" {
				s.stopReason = reason
			}
			return nil
		}
		compactionPasses++
		passMsg = genai.NewContentFromText("continue", genai.RoleUser)
	}
}

func (s *subagentInvocationState) runPass(msg *genai.Content) (contextCut bool, err error) {
	s.invAgent.clearContextBudgetCut()
	passCtx, passCancel := context.WithCancel(s.runCtx)
	cancelGen := s.invAgent.setCancelInFlight(passCancel)
	defer func() {
		passCancel()
		s.invAgent.clearCancelInFlight(cancelGen)
		s.invAgent.drainOutOfBandEvents()
		s.calls.DiscardPending()
	}()

	var (
		tap   usage.TurnTap
		broke bool
	)
	for ev, runErr := range s.runFn(passCtx, s.innerUserID, s.subSessionID, msg, adkagent.RunConfig{
		StreamingMode: s.opts.Inner.streaming,
	}) {
		if runErr != nil {
			s.calls.MarkPendingInterrupted(runErr.Error())
			return s.handlePassError(runErr)
		}
		if s.observePassEvent(ev, &tap) {
			broke = true
			break
		}
	}
	if !broke {
		if ctxErr := passCtx.Err(); ctxErr != nil {
			s.calls.MarkPendingInterrupted(ctxErr.Error())
		}
	}
	return s.invAgent.ContextBudgetCut(), nil
}

func (s *subagentInvocationState) handlePassError(runErr error) (contextCut bool, err error) {
	if s.invAgent.ContextBudgetCut() && errors.Is(runErr, context.Canceled) && s.runCtx.Err() == nil {
		return true, nil
	}
	// Our own wall-clock cap, not a failure: the deadline is on runCtx,
	// and childCtx being live is what separates it from the parent's turn
	// being cancelled out from under the delegation.
	if s.opts.Budgets.MaxWallclock > 0 && errors.Is(s.runCtx.Err(), context.DeadlineExceeded) && s.childCtx.Err() == nil {
		s.stopReason = fmt.Sprintf("wall-clock budget of %s", s.opts.Budgets.MaxWallclock)
		return false, nil
	}
	if isCostPreflightError(runErr) {
		s.stopReason = runErr.Error()
		return false, nil
	}
	return false, fmt.Errorf("subagent %q: run: %w", s.name, runErr)
}

// observePassEvent processes one event from a pass and returns true when
// a turn/cost budget or final-report gate stops the pass.
func (s *subagentInvocationState) observePassEvent(ev *session.Event, tap *usage.TurnTap) bool {
	if cp := extractChildConfirmationPark(ev); cp != nil {
		s.childPark = cp
	}
	if ev != nil && ev.Output != nil {
		s.lastOutput = ev.Output
	}
	s.history.addPendingContextBytes(contextGrowthBytes(ev))
	if s.finalGate == nil || !s.finalGate.tripped() || !hasRefusedText(ev) {
		collectFinalText(s.sb, ev)
	}
	markIfServed(s.served, ev, nil)
	s.calls.Observe(ev)
	delegatedProgress := eventHasDelegatedProgress(ev)
	tap.Observe(ev)
	if u, ok := tap.Commit(ev); ok {
		if s.recordCommittedTurn(ev, u, delegatedProgress) {
			return true
		}
	} else if delegatedProgress {
		notifyParentProgress(s.runCtx)
	}
	// Evaluate the subagent's own in-turn context budget (#1298) after
	// any committed turn updates ownTracker so tool results arriving in
	// this delegation are bounded against the subagent's own window.
	s.invAgent.observeContextGrowth(ev)
	return s.invAgent.ContextBudgetCut()
}

func (s *subagentInvocationState) recordCommittedTurn(ev *session.Event, u usage.TurnUsage, delegatedProgress bool) bool {
	s.history.record(s.innerModelName, u)
	s.turns++
	billedModel, turnPrice := s.opts.Inner.resolvePrice(u.ModelVersion, s.innerModelName)
	u.RequestedModel = s.innerModelName
	if billedModel != "" {
		s.ownTracker.AppendUsage(billedModel, u, turnPrice)
	}
	billSubagentTurn(s.opts.ParentTracker, s.opts.Inner.Tracker(), s.settlers, billedModel, u, turnPrice)
	if delegatedProgress {
		notifyParentProgress(s.runCtx)
	}
	// Priced whether or not there is a tracker: a cost cap is a safety
	// limit, and it has to hold for a host that wired no ledger just as
	// much as for one that did.
	spent := s.budget.addSpent(turnPrice.CostUSDForTurn(u))

	if s.opts.Budgets.MaxTurns > 0 && s.turns >= s.opts.Budgets.MaxTurns {
		return s.applyBudgetStop(ev, fmt.Sprintf("turn budget of %d", s.opts.Budgets.MaxTurns))
	}
	if s.opts.Budgets.MaxCostUSD > 0 && spent >= s.opts.Budgets.MaxCostUSD {
		return s.applyBudgetStop(ev, fmt.Sprintf("cost budget of $%.4f (spent $%.4f)", s.opts.Budgets.MaxCostUSD, spent))
	}
	if s.finalGate != nil && s.finalGate.tripped() {
		if hasFinishTaskCall(ev) && !s.finalGate.forbidOccurred() {
			s.finalGate.forbidFurtherCalls(s.finalGate.tripReason())
			return false
		}
		return true
	}
	return false
}

func (s *subagentInvocationState) applyBudgetStop(ev *session.Event, reason string) bool {
	if s.finalGate != nil && s.lastOutput == nil && !hasFinishTaskCall(ev) && s.finalGate.trip(reason) {
		s.stopReason = reason
		return false
	}
	if s.finalGate != nil && hasFinishTaskCall(ev) && !s.finalGate.forbidOccurred() {
		s.finalGate.forbidFurtherCalls(reason)
		s.stopReason = reason
		return false
	}
	s.stopReason = reason
	return true
}

func (s *subagentInvocationState) compactAfterCut() (continued bool, stopReason string, err error) {
	if s.invAgent.compactor == nil {
		return false, "in-turn context budget", nil
	}
	s.invAgent.repairDanglingToolCalls(s.runCtx)
	beforeCompactions := s.invAgent.CompactionsDone()
	_, _, beforeCost := s.invAgent.InternalLLMUsage()

	// compactionAfterCut is armed by reduceContextBudget, so if the
	// summarizer fails transiently, runPendingCompaction escalates
	// immediately to mechanical truncation rather than re-entering the
	// model uncompacted.
	s.invAgent.runPendingCompaction(s.runCtx)
	s.invAgent.drainOutOfBandEvents()

	_, _, afterCost := s.invAgent.InternalLLMUsage()
	if delta := afterCost - beforeCost; delta > 0 {
		spent := s.budget.addSpent(delta)
		if s.opts.Budgets.MaxCostUSD > 0 && spent >= s.opts.Budgets.MaxCostUSD {
			reason := fmt.Sprintf("cost budget of $%.4f (spent $%.4f)", s.opts.Budgets.MaxCostUSD, spent)
			if s.finalGate != nil && s.finalGate.pendingFinalReport() {
				// Final report was already granted before the cut; allow the
				// compacted final-report pass to run below.
			} else if s.finalGate != nil && s.lastOutput == nil && s.finalGate.trip(reason) {
				if s.stopReason == "" {
					s.stopReason = reason
				}
			} else {
				return false, reason, nil
			}
		}
	}
	if ctxErr := s.runCtx.Err(); ctxErr != nil {
		if s.opts.Budgets.MaxWallclock > 0 && errors.Is(ctxErr, context.DeadlineExceeded) && s.childCtx.Err() == nil {
			return false, fmt.Sprintf("wall-clock budget of %s", s.opts.Budgets.MaxWallclock), nil
		}
		return false, "", fmt.Errorf("subagent %q: compact: %w", s.name, ctxErr)
	}
	if s.invAgent.CompactionsDone() == beforeCompactions {
		return false, "in-turn context budget", nil
	}
	s.history.reset()
	return true, "", nil
}
