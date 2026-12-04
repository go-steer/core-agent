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
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"google.golang.org/adk/v2/tool"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/agent/internal/toolcalls"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	coretools "github.com/go-steer/core-agent/v3/pkg/tools"
)

// buildLifecycleTools constructs the driver-injected done/return tool(s) and
// optional schedule tool shared by Run and Resume.
func buildLifecycleTools(cfg *autoConfig, callerPrefix string, doneCh chan string) ([]tool.Tool, <-chan coretools.ScheduleEvent, error) {
	doneTools, err := buildDoneTools(cfg, doneCh)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: build done tool: %w", callerPrefix, err)
	}
	extras := append([]tool.Tool(nil), doneTools...)
	var scheduleCh <-chan coretools.ScheduleEvent
	if cfg.scheduler != nil {
		schTool, ch, err := coretools.NewScheduleTool(coretools.ScheduleOptions{
			Name:        cfg.scheduleToolName,
			Description: cfg.scheduleToolDescription,
			MaxDefer:    cfg.scheduleToolMaxDefer,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("%s: build schedule tool: %w", callerPrefix, err)
		}
		extras = append(extras, schTool)
		scheduleCh = ch
	}
	return extras, scheduleCh, nil
}

// maxConsecutiveContextCuts caps how many turns in a row may be cut in
// flight by the in-turn context budget (#1298) without a single turn
// completing cleanly in between. Reset only on a clean non-cut turn so
// an autonomous or background run whose tool repeatedly returns an
// oversized payload stops cleanly instead of burning summarizer calls
// all the way to MaxTurns.
const maxConsecutiveContextCuts = 3

// turnLoop holds the state and dependencies shared by Run and Resume while
// driving the multi-turn autonomous loop (#1370). When lock is nil (Run),
// lease checks are no-ops and turnBaseCtx is ctx; when lock is non-nil
// (Resume), turnBaseCtx is the lease-bound context and checkpoint writes are
// gated on the session lease.
type turnLoop struct {
	callerPrefix           string
	ctx                    context.Context
	turnBaseCtx            context.Context
	a                      *agent.Agent
	cfg                    *autoConfig
	bc                     *budgetController
	goal                   string
	initialPrompt          string
	doneCh                 chan string
	scheduleCh             <-chan coretools.ScheduleEvent
	startedAt              time.Time
	result                 RunResult
	deferredPrompt         string
	haveSubstantive        bool
	hadWork                bool
	finalReportUsed        bool
	softNoticeEmitted      bool
	lock                   *eventlog.SessionLock
	consecutiveContextCuts int
}

var (
	// Wrap context.DeadlineExceeded so callers and ADK paths that surface
	// context.Cause(ctx) preserve errors.Is(err, context.DeadlineExceeded)
	// while still distinguishing max-wallclock from per-turn timeouts.
	errWallclockExpired = fmt.Errorf("autonomous: max wallclock exceeded: %w", context.DeadlineExceeded)
	errPerTurnTimeout   = fmt.Errorf("autonomous: per-turn timeout exceeded: %w", context.DeadlineExceeded)
)

func (l *turnLoop) run() (RunResult, error) {
	prompt := l.initialPrompt
	for {
		if leaseLost(l.lock) {
			return l.loseLease()
		}
		// Pre-turn budget checks (applied to cumulative totals on Resume).
		if reason := budgetStop(l.cfg, &l.result, time.Since(l.startedAt)); reason != "" {
			if err := l.maybeRunFinalReport(reason); err != nil {
				return l.result, err
			}
			l.result.Reason = reason
			break
		}
		if err := l.ctx.Err(); err != nil {
			return l.finishWithError(StopReasonContextCancelled, err)
		}

		// BeforeTurn hook (used by Handle to implement Pause). Runs after
		// budget + ctx checks; may block and may return an error to abort.
		if l.cfg.beforeTurn != nil {
			if err := l.cfg.beforeTurn(l.turnBaseCtx, l.result.Turns+1); err != nil {
				if leaseLost(l.lock) {
					return l.loseLease()
				}
				reason := StopReasonRetryAborted
				if errors.Is(err, context.Canceled) && l.ctx.Err() != nil {
					reason = StopReasonContextCancelled
				}
				return l.finishWithError(reason, err)
			}
		}

		turnPrompt := l.withBetweenTurnSoftNotice(prompt)

		turnRes, turnErr := l.executeTurn(turnPrompt)
		if leaseLost(l.lock) {
			bankReturn(&l.result, turnRes)
			return l.loseLease()
		}

		// When the in-turn context budget (#975, #1298) cut this turn,
		// either honor a terminal/defer signal that already landed on the
		// same turn, advance to the next turn so pre-turn compaction
		// reduces context, or stop cleanly if compaction is absent or
		// consecutive turns keep cutting without completing a clean turn.
		if turnRes.contextBudgetCut {
			if l.hasTerminalOrDeferSignal(turnRes) {
				if turnErr != nil && l.ctx.Err() == nil && errors.Is(turnErr, context.Canceled) {
					turnErr = nil
				}
				// Count cut turns that also scheduled a wake so repeated
				// cut+schedule turns cannot wake indefinitely past
				// maxConsecutiveContextCuts; terminal signals (done,
				// awaitingApproval, costCapped) exit in checkStopAfterTurn
				// below, and ExitOnDefer exits with StopReasonDeferred.
				if turnRes.scheduleSignaled && l.cfg.scheduler != nil && turnErr == nil {
					l.consecutiveContextCuts++
				}
			} else if l.shouldContinueAfterContextCut(turnRes, turnErr) {
				l.emitTurn(perTurnCheckpoint(l.result, l.goal, l.cfg.continuationPrompt, l.haveSubstantive))
				prompt = l.cfg.continuationPrompt
				continue
			} else if l.ctx.Err() == nil && (turnErr == nil || errors.Is(turnErr, context.Canceled)) {
				return l.finishWithError(StopReasonRetryAborted, l.contextCutStopError())
			}
		} else if turnErr == nil {
			l.consecutiveContextCuts = 0
		}

		if turnErr != nil {
			cont, err := l.handleTurnError(turnRes, turnErr, &prompt)
			if !cont {
				return l.result, err
			}
			continue
		}

		stop, err := l.finishOrContinueAfterTurn(turnRes)
		if err != nil {
			return l.result, err
		}
		if stop {
			break
		}

		if turnRes.scheduleSignaled && l.cfg.scheduler != nil {
			// Enforce the consecutive context-cut limit (and compactor
			// presence) BEFORE waiting on or deferring to the scheduler so
			// a run that is certain to abort neither sleeps out a wake
			// interval nor defers past maxConsecutiveContextCuts across
			// Resume boundaries (#1298).
			if turnRes.contextBudgetCut && (!l.a.HasCompactor() || l.consecutiveContextCuts >= maxConsecutiveContextCuts) {
				return l.finishWithError(StopReasonRetryAborted, l.contextCutStopError())
			}
			cont, err := l.handleSchedule(turnRes.scheduleEvent, &prompt)
			if err != nil {
				return l.result, err
			}
			if !cont {
				break
			}
			continue
		}

		// Per-turn checkpoint after a clean (non-done, non-error) turn.
		l.emitTurn(perTurnCheckpoint(l.result, l.goal, l.cfg.continuationPrompt, l.haveSubstantive))
		prompt = l.cfg.continuationPrompt
	}

	if leaseLost(l.lock) {
		return l.loseLease()
	}
	l.result.Duration = time.Since(l.startedAt)
	l.emitFinal(l.result.Reason)
	return l.result, nil
}

func (l *turnLoop) executeTurn(prompt string) (turnResult, error) {
	turnCtx := l.turnBaseCtx
	var (
		wallCancel context.CancelFunc
		turnCancel context.CancelFunc
	)
	if l.cfg.maxWallclock > 0 {
		turnCtx, wallCancel = context.WithDeadlineCause(turnCtx, l.startedAt.Add(l.cfg.maxWallclock), errWallclockExpired)
		defer wallCancel()
	}
	if l.cfg.perTurnTimeout > 0 {
		turnCtx, turnCancel = context.WithTimeoutCause(turnCtx, l.cfg.perTurnTimeout, errPerTurnTimeout)
		defer turnCancel()
	}
	// A goal a person wrote governs every turn of the run, so every turn
	// hands it to the auto-mode approver as the task (#1175). The
	// continuation prompts never are: the loop wrote them.
	if l.cfg.operatorGoal && l.goal != "" {
		turnCtx = agent.WithOperatorTask(turnCtx, l.goal)
	}
	if l.bc != nil {
		turnCtx = agent.WithCallGate(turnCtx, l.bc)
	}
	turnNo := l.result.Turns + 1
	turnRes, turnErr := runOneTurn(turnCtx, l.a, prompt, l.doneCh, l.scheduleCh, l.cfg, turnNo, l.result.CostUSD, l.bc, l.startedAt)
	if turnErr == nil && turnRes.softNoticeBreak && !turnRes.contextBudgetCut && !turnRes.doneSignaled && !turnRes.scheduleSignaled && !turnRes.awaitingApproval {
		// Pass 1 stopped right after the crossing investigative tool batch's
		// FunctionResponses committed to the session. Roll up pass 1 without
		// advancing Turns, then persist the soft wrap-up notice as a durable
		// user event in the same outer turn so session history and signed
		// thinking-block prefixes stay intact across Resume and FinalReport (#1304).
		pass1UsedTools := turnRes.usedTools
		pass1Text := turnRes.text
		pass1Consolidated := turnRes.sawConsolidatedText
		l.rollUpTurn(turnRes, false, false, true)
		if leaseLost(l.lock) {
			l.result.Turns++
			return turnResult{}, nil
		}
		if err := l.turnBaseCtx.Err(); err != nil {
			l.result.Turns++
			return turnResult{}, err
		}
		if errors.Is(context.Cause(turnCtx), errWallclockExpired) {
			turnRes.wallclockCapped = true
			l.result.Turns++
			return turnRes, nil
		}
		if err := turnCtx.Err(); err != nil {
			l.result.Turns++
			return turnRes, err
		}
		notice := l.bc.takeMidTurnCostNotice(l.result.CostUSD, agentPrimaryReturnTool(l.a, l.cfg))
		if notice == "" {
			l.result.Turns++
			return turnRes, nil
		}
		turnRes, turnErr = runOneTurn(turnCtx, l.a, notice, l.doneCh, l.scheduleCh, l.cfg, turnNo, l.result.CostUSD, l.bc, l.startedAt)
		turnRes.usedTools = turnRes.usedTools || pass1UsedTools
		turnRes.text, turnRes.sawConsolidatedText, turnRes.emptyStall = mergeSplitTurnText(
			pass1Text, pass1Consolidated, turnRes.text, turnRes.sawConsolidatedText, turnRes.emptyStall,
		)
	}
	if turnErr != nil && isDeadlineError(turnErr) && errors.Is(context.Cause(turnCtx), errWallclockExpired) && l.turnBaseCtx.Err() == nil && !leaseLost(l.lock) {
		if l.hasFinishedNaturalAnswer(turnRes) {
			// The final no-tool model response already completed and committed
			// before the wall-clock timer fired on trailing turn teardown;
			// preserve the natural completion rather than hijacking it into
			// wallclock_exceeded + a redundant FinalReport (#1304).
			turnErr = nil
		} else {
			// MaxWallclock fired while this turn was in flight (#1304). Convert
			// the deadline error into a budget cap so finishOrContinueAfterTurn
			// can grant the bounded FinalReport synthesis window (when enabled)
			// and exit cleanly with StopReasonWallclockExceeded instead of
			// StopReasonRetryAborted.
			turnRes.wallclockCapped = true
			turnErr = nil
		}
	}
	allowFinalText := turnErr == nil || turnRes.sawConsolidatedText || l.result.FinalText == ""
	l.rollUpTurn(turnRes, false, true, allowFinalText)
	return turnRes, turnErr
}

// mergeSplitTurnText combines visible text from the two passes of a mid-turn
// soft-notice split so findings from pass 1 are never discarded when pass 2
// only emits a brief acknowledgment, matching turnTextCollector's multi-step
// concatenation while preferring consolidated responses over streaming partials.
func mergeSplitTurnText(pass1Text string, pass1Consolidated bool, pass2Text string, pass2Consolidated, pass2EmptyStall bool) (string, bool, bool) {
	if pass1Text == "" {
		return pass2Text, pass2Consolidated, pass2EmptyStall
	}
	if pass2Text == "" || pass2EmptyStall || agent.Refused(pass2Text) {
		return pass1Text, pass1Consolidated, false
	}
	if pass1Consolidated && !pass2Consolidated {
		return pass1Text, true, false
	}
	if !pass1Consolidated && pass2Consolidated {
		return pass2Text, true, false
	}
	return pass1Text + "\n" + pass2Text, pass1Consolidated || pass2Consolidated, false
}

// hasFinishedNaturalAnswer reports whether turnRes ended on a completed
// visible (non-thought, non-refused) no-tool model response under
// WithStopOnNaturalEnd (non-Task), as opposed to earlier narration followed by
// an empty or thought-only final step (#1304).
func (l *turnLoop) hasFinishedNaturalAnswer(turnRes turnResult) bool {
	return l.cfg.stopOnNaturalEnd && l.a.SubagentMode() != agent.SubagentModeTask &&
		turnRes.completedModelCalls > 0 && !turnRes.requestedTools &&
		!turnRes.scheduleSignaled && !turnRes.awaitingApproval &&
		turnRes.sawConsolidatedText &&
		strings.TrimSpace(turnRes.lastModelText) != "" && !agent.Refused(turnRes.lastModelText)
}

// isDeadlineError reports whether err is context.DeadlineExceeded, including
// ADK workflowagent dynamic-scheduler errors that format emitUp failures with
// %v instead of %w.
func isDeadlineError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), context.DeadlineExceeded.Error())
}

func (l *turnLoop) rollUpTurn(turnRes turnResult, isFinalReport, countTurn, allowFinalText bool) {
	// Roll up usage and provenance from this turn into the overall result
	// before any early error/lease return so callers see what ran.
	l.result.InputTokens += turnRes.inputTokens
	l.result.OutputTokens += turnRes.outputTokens
	l.result.CostUSD += turnRes.costUSD
	if countTurn {
		l.result.Turns++
	}
	if !isFinalReport && turnRes.completedModelCalls > 0 {
		l.hadWork = true
		if l.finalReportUsed {
			l.finalReportUsed = false
			l.result.DoneDetail = ""
			l.result.Returned = false
			l.bc.resetFinalReportForNewWork()
		}
	}
	if isFinalReport || turnRes.finalReportUsed {
		l.finalReportUsed = true
	}
	var dropped int
	l.result.Calls, dropped = toolcalls.Append(l.result.Calls, turnRes.calls, toolcalls.DefaultMaxCalls)
	l.result.CallsDropped += turnRes.callsDropped + dropped
	if !allowFinalText {
		return
	}
	if (isFinalReport || turnRes.finalReportUsed) && turnRes.text != "" && !agent.Refused(turnRes.text) && (!turnRes.emptyStall || l.result.FinalText == "") {
		l.result.FinalText = turnRes.text
		return
	}
	if keepFinalText(turnRes.text, turnRes.usedTools, l.haveSubstantive) {
		l.result.FinalText = turnRes.text
		l.haveSubstantive = l.haveSubstantive || turnRes.usedTools
	}
}

func (l *turnLoop) canRunFinalReport() bool {
	return l.bc != nil && l.cfg.finalReport && l.hadWork && !l.finalReportUsed && l.turnBaseCtx.Err() == nil && !leaseLost(l.lock)
}

func (l *turnLoop) maybeRunFinalReport(reason StopReason) error {
	if !l.canRunFinalReport() {
		return nil
	}
	reasonDesc := formatBudgetStopReason(reason, l.cfg, l.result)
	if !l.bc.armFinalReportTurn(reasonDesc) {
		return nil
	}
	timeout := finalReportSynthesisTimeout
	if l.cfg.perTurnTimeout > 0 && l.cfg.perTurnTimeout < timeout {
		timeout = l.cfg.perTurnTimeout
	}
	finalCtx, cancel := context.WithTimeout(l.turnBaseCtx, timeout)
	defer cancel()
	if l.cfg.operatorGoal && l.goal != "" {
		finalCtx = agent.WithOperatorTask(finalCtx, l.goal)
	}
	finalCtx = agent.WithCallGate(finalCtx, l.bc)

	prompt := formatBetweenTurnFinalPrompt(l.a, l.cfg, reasonDesc)
	turnRes, turnErr := runOneTurn(finalCtx, l.a, prompt, l.doneCh, nil, l.cfg, l.result.Turns+1, l.result.CostUSD, l.bc, time.Time{})
	l.bc.forbidFurtherCalls()
	l.rollUpTurn(turnRes, true, false, turnErr == nil)
	bankReturn(&l.result, turnRes)
	if leaseLost(l.lock) {
		_, err := l.loseLease()
		return err
	}
	if callerErr := l.ctx.Err(); callerErr != nil {
		err := turnErr
		if err == nil {
			err = callerErr
		}
		_, ferr := l.finishWithError(StopReasonContextCancelled, err)
		return ferr
	}
	if turnErr != nil {
		log.Printf("%s: final-report synthesis after %s failed (falling back to partial findings): %v", l.callerPrefix, reason, turnErr)
	}
	return nil
}

func (l *turnLoop) withBetweenTurnSoftNotice(basePrompt string) string {
	if l.bc == nil {
		return basePrompt
	}
	notice := l.bc.takeBetweenTurnNotice(l.result.CostUSD, l.result.Turns, agentPrimaryReturnTool(l.a, l.cfg))
	if notice == "" {
		return basePrompt
	}
	if strings.TrimSpace(basePrompt) == "" {
		return notice
	}
	return basePrompt + "\n\n" + notice
}

func (l *turnLoop) handleTurnError(turnRes turnResult, turnErr error, prompt *string) (bool, error) {
	bankReturn(&l.result, turnRes)
	// Context cancellation propagates immediately regardless of retry policy.
	if errors.Is(turnErr, context.Canceled) && l.ctx.Err() != nil {
		_, err := l.finishWithError(StopReasonContextCancelled, turnErr)
		return false, err
	}
	decision := AbortRun
	if l.cfg.retryPolicy != nil {
		decision = l.cfg.retryPolicy(turnErr, l.result.Turns)
	}
	switch decision {
	case RetryTurn:
		return true, nil
	case SkipTurn:
		*prompt = l.cfg.continuationPrompt
		l.emitTurn(perTurnCheckpoint(l.result, l.goal, l.cfg.continuationPrompt, l.haveSubstantive))
		return true, nil
	default:
		_, err := l.finishWithError(StopReasonRetryAborted, turnErr)
		return false, err
	}
}

func (l *turnLoop) finishOrContinueAfterTurn(turnRes turnResult) (bool, error) {
	if turnRes.awaitingApproval {
		l.result.Reason = StopReasonDeferred
		l.result.AwaitingApproval = true
		bankReturn(&l.result, turnRes)
		return true, nil
	}
	if turnRes.doneSignaled && !turnRes.finalReportUsed {
		l.result.Reason = StopReasonCompleted
		bankReturn(&l.result, turnRes)
		return true, nil
	}
	if turnRes.costCapped {
		bankReturn(&l.result, turnRes)
		// On WithStopOnNaturalEnd (non-Task), if the over-budget model
		// response itself delivered a finished visible no-tool answer (not
		// merely earlier narration followed by an empty/thought-only final
		// response), preserve honest StopReasonMaxCost (#729) without
		// spending a redundant FinalReport call. When FinalReport is enabled
		// and skipped for this reason, retain this turn's full merged text in
		// FinalText even if the turn used no tools after an earlier
		// substantive turn (#731), preserving pass-1 findings on a split turn.
		naturalAnswerReady := l.hasFinishedNaturalAnswer(turnRes)
		if l.cfg.finalReport && naturalAnswerReady && !turnRes.doneSignaled && !turnRes.finalReportUsed &&
			strings.TrimSpace(turnRes.text) != "" && !agent.Refused(turnRes.text) {
			l.result.FinalText = turnRes.text
		}
		if !turnRes.doneSignaled && !turnRes.finalReportUsed && !naturalAnswerReady {
			if err := l.maybeRunFinalReport(StopReasonMaxCost); err != nil {
				return true, err
			}
		}
		l.result.Reason = StopReasonMaxCost
		return true, nil
	}
	if turnRes.wallclockCapped {
		bankReturn(&l.result, turnRes)
		if !turnRes.doneSignaled && !turnRes.finalReportUsed {
			if err := l.maybeRunFinalReport(StopReasonWallclockExceeded); err != nil {
				return true, err
			}
		}
		l.result.Reason = StopReasonWallclockExceeded
		return true, nil
	}
	if turnRes.doneSignaled {
		l.result.Reason = StopReasonCompleted
		bankReturn(&l.result, turnRes)
		return true, nil
	}
	if l.cfg.stopOnNaturalEnd && !turnRes.requestedTools && !turnRes.scheduleSignaled && !turnRes.contextBudgetCut {
		l.result.Reason = StopReasonCompleted
		bankNaturalEnd(&l.result, turnRes)
		return true, nil
	}
	return false, nil
}

func (l *turnLoop) hasTerminalOrDeferSignal(turnRes turnResult) bool {
	return turnRes.awaitingApproval || turnRes.doneSignaled || turnRes.costCapped || turnRes.wallclockCapped || (turnRes.scheduleSignaled && l.cfg.scheduler != nil)
}

func (l *turnLoop) shouldContinueAfterContextCut(turnRes turnResult, turnErr error) bool {
	if !turnRes.contextBudgetCut || !l.a.HasCompactor() || l.ctx.Err() != nil {
		return false
	}
	if turnErr != nil && !errors.Is(turnErr, context.Canceled) {
		return false
	}
	if l.hasTerminalOrDeferSignal(turnRes) {
		return false
	}
	l.consecutiveContextCuts++
	return l.consecutiveContextCuts < maxConsecutiveContextCuts
}

func (l *turnLoop) contextCutStopError() error {
	if !l.a.HasCompactor() {
		return errors.New("autonomous: turn cut by in-turn context budget with no compactor configured")
	}
	return fmt.Errorf("autonomous: %d consecutive turns cut by in-turn context budget without completing a clean turn", l.consecutiveContextCuts)
}

func (l *turnLoop) handleSchedule(ev coretools.ScheduleEvent, prompt *string) (bool, error) {
	if l.cfg.maxDefer > 0 {
		ceiling := time.Now().Add(l.cfg.maxDefer)
		if ev.WakeAt.After(ceiling) {
			log.Printf("%s: clamping scheduler wake-time from %s to driver MaxDefer ceiling %s (max_defer=%s)",
				l.callerPrefix, ev.WakeAt.Format(time.RFC3339), ceiling.Format(time.RFC3339), l.cfg.maxDefer)
			ev.WakeAt = ceiling
		}
	}
	l.emitTurn(scheduleCheckpoint(l.result, l.goal, l.cfg.continuationPrompt, ev, l.haveSubstantive))

	serr := awaitScheduledWake(l.turnBaseCtx, l.a, l.cfg, ev)
	if leaseLost(l.lock) {
		_, err := l.loseLease()
		return false, err
	}
	switch {
	case serr == nil:
		if ev.NextPrompt != "" {
			*prompt = ev.NextPrompt
		} else {
			*prompt = l.cfg.continuationPrompt
		}
		return true, nil
	case errors.Is(serr, coretools.ErrSchedulerDefer):
		l.result.Reason = StopReasonDeferred
		l.result.NextWakeAt = ev.WakeAt
		l.deferredPrompt = ev.NextPrompt
		return false, nil
	case errors.Is(serr, context.Canceled) && l.ctx.Err() != nil:
		_, err := l.finishWithError(StopReasonContextCancelled, serr)
		return false, err
	default:
		_, err := l.finishWithError(StopReasonRetryAborted, fmt.Errorf("%s: scheduler: %w", l.callerPrefix, serr))
		return false, err
	}
}

func (l *turnLoop) finishWithError(reason StopReason, err error) (RunResult, error) {
	l.result.Reason = reason
	l.result.Duration = time.Since(l.startedAt)
	l.emitFinal(reason)
	return l.result, err
}

func (l *turnLoop) noticeEmitted() bool {
	return l.softNoticeEmitted || l.bc.noticeWasEmitted()
}

// emitTurn writes a per-turn or schedule checkpoint unless the session lease
// has been lost.
func (l *turnLoop) emitTurn(payload checkpointPayload) {
	if l.cfg.disableCheckpoints || leaseLost(l.lock) {
		return
	}
	payload.ConsecutiveContextCuts = l.consecutiveContextCuts
	payload.SoftNoticeEmitted = l.noticeEmitted()
	payload.HadModelWork = l.hadWork
	payload.FinalReportUsed = l.finalReportUsed
	_ = emitCheckpoint(l.turnBaseCtx, l.a, payload)
}

// writeFinal is the unguarded detached final checkpoint write; emitFinal and
// loseLease decide whether it may run.
func (l *turnLoop) writeFinal(reason StopReason) {
	if l.cfg.disableCheckpoints {
		return
	}
	// Detached write: the final checkpoint is the crash-resume anchor and is
	// emitted even when the loop exits because ctx was cancelled (#365).
	contPrompt := l.cfg.continuationPrompt
	if l.deferredPrompt != "" {
		contPrompt = l.deferredPrompt
	}
	emitFinalCheckpointDetached(l.ctx, l.a, checkpointPayload{
		Turn:                   l.result.Turns,
		InputTokens:            l.result.InputTokens,
		OutputTokens:           l.result.OutputTokens,
		CostUSD:                l.result.CostUSD,
		Goal:                   l.goal,
		ContinuationPrompt:     contPrompt,
		StopReason:             string(reason),
		DoneDetail:             l.result.DoneDetail,
		FinalText:              l.result.FinalText,
		FinalTextSubstantive:   l.haveSubstantive,
		NextWakeAt:             l.result.NextWakeAt,
		AwaitingApproval:       l.result.AwaitingApproval,
		Returned:               l.result.Returned,
		ConsecutiveContextCuts: l.consecutiveContextCuts,
		SoftNoticeEmitted:      l.noticeEmitted(),
		HadModelWork:           l.hadWork,
		FinalReportUsed:        l.finalReportUsed,
	})
}

// emitFinal writes the terminal checkpoint for a run that still holds its
// lease (or an unleased Run). Never after losing a lease: another process may
// own the session, and appending to its eventlog would commit a split-brain
// write (#1361).
func (l *turnLoop) emitFinal(reason StopReason) {
	if leaseLost(l.lock) {
		return
	}
	l.writeFinal(reason)
}

// loseLease is the exit for every lease-lost path. Reaffirm proves whether the
// row was stolen or heartbeats merely stalled during a DB outage; only a
// proven-still-held lease gets the final checkpoint (#1361).
func (l *turnLoop) loseLease() (RunResult, error) {
	if held, err := l.lock.Reaffirm(l.ctx); err == nil && held {
		l.result.Duration = time.Since(l.startedAt)
		l.writeFinal(StopReasonContextCancelled)
	}
	var err error
	l.result, err = leaseLostResult(l.result, l.startedAt)
	return l.result, err
}
