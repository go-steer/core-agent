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

// Originally derived from go-steer/mast@d239f89 (internal/cli/autoresume.go).

package compose

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/internal/effects"
	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
)

const (
	// AutoResumeMaxAttempts is the maximum number of auto-resume attempts
	// allowed for a single session within AutoResumeAttemptWindow before the
	// M2 crash-loop breaker trips.
	AutoResumeMaxAttempts = 3

	// AutoResumeAttemptWindow is the rolling window for per-session M2
	// crash-loop attempt counting.
	AutoResumeAttemptWindow = 10 * time.Minute

	// AutoResumeBootCap bounds the number of sessions a single boot pass will
	// auto-resume, ordered oldest-first.
	AutoResumeBootCap = 50

	autoResumeOpsSuffix   = ":mast-ops"
	autoResumeSubInfix    = ":sub:"
	autoResumeAttemptsKey = "mast_autoresume_attempts"
	autoResumeLastKey     = "mast_autoresume_last_attempt"
)

// AutoResumeFunc drives one resumed continuation turn for sessionID.
// When repair is non-nil, it carries the synthetic FunctionResponse parts
// repairing dangling read-only tool calls from the trailing event.
type AutoResumeFunc func(ctx context.Context, userID, sessionID string, repair *genai.Content) error

// AutoResumeConfig configures a boot-time AutoResumer pass.
type AutoResumeConfig struct {
	Handle          *eventlog.Handle
	AppName         string
	UserID          string
	IsReadOnly      effects.ReadOnlyPredicate
	SubAgentNames   map[string]bool
	FreshnessWindow time.Duration
	MaxAttempts     int
	AttemptWindow   time.Duration
	MaxPerBoot      int
	LeaseLost       <-chan struct{}
	Logger          *slog.Logger
	Resume          AutoResumeFunc
	// MaxDailyCostUSD, when > 0, makes AutoResumer stand down whenever
	// rolling 24-hour spend across AppName has reached or exceeded the
	// daily cap (#1275). Queried via DailySpendSource when non-nil, else
	// Handle.Spend.FoldSince. AutoResumer is the exported boot-resume
	// helper for external embedders (core-agent's built-in daemon enforces
	// the same stand-down via AutoContinueBootScan / AutoContinueStartupSession).
	MaxDailyCostUSD  float64
	DailySpendSource func(context.Context) (float64, error)
	// BeforeResume is an optional test hook invoked after scan and before the
	// M1 supersession check on each candidate.
	BeforeResume func(sessionID string)
}

// AutoResumer scans durable sessions on boot and drives continuation turns for
// eligible interrupted sessions behind the fleet scheduling lease.
type AutoResumer struct {
	cfg AutoResumeConfig
	now func() time.Time
}

type autoResumeCandidate struct {
	userID            string
	sessionID         string
	interruptedAt     time.Time
	lastEventTime     time.Time
	eventCount        int
	repairable        []effects.DanglingIntent
	dailyExtensionUSD float64
}

// NewAutoResumer constructs a boot-time AutoResumer.
func NewAutoResumer(cfg AutoResumeConfig) *AutoResumer {
	if cfg.AppName == "" {
		cfg.AppName = "core-agent"
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = AutoResumeMaxAttempts
	}
	if cfg.AttemptWindow <= 0 {
		cfg.AttemptWindow = AutoResumeAttemptWindow
	}
	if cfg.MaxPerBoot <= 0 {
		cfg.MaxPerBoot = AutoResumeBootCap
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &AutoResumer{
		cfg: cfg,
		now: time.Now,
	}
}

// Run executes one sequential boot auto-resume pass and returns the number of
// sessions resumed. It stops immediately if ctx is cancelled or LeaseLost fires.
func (a *AutoResumer) Run(ctx context.Context) int {
	if a.cfg.Handle == nil || a.cfg.Handle.Service == nil || a.cfg.Resume == nil {
		return 0
	}
	if a.stopped(ctx) {
		return 0
	}
	dailySpent, err := a.queryDailySpend(ctx)
	if err != nil {
		a.cfg.Logger.Warn("auto-resume standing down: daily spend query failed (failing closed)",
			"max_daily_cost_usd", a.cfg.MaxDailyCostUSD, "error", err.Error())
		return 0
	}
	candidates, err := a.scanCandidates(ctx, dailySpent)
	if err != nil {
		a.cfg.Logger.Error("auto-resume boot scan failed", "error", err.Error())
		return 0
	}
	if len(candidates) == 0 {
		return 0
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].interruptedAt.Equal(candidates[j].interruptedAt) {
			return candidates[i].interruptedAt.Before(candidates[j].interruptedAt)
		}
		return candidates[i].sessionID < candidates[j].sessionID
	})
	if len(candidates) > a.cfg.MaxPerBoot {
		candidates = candidates[:a.cfg.MaxPerBoot]
	}

	resumed := 0
	for _, c := range candidates {
		if a.stopped(ctx) {
			a.cfg.Logger.Info("auto-resume pass stopped by context or lease loss")
			break
		}
		if a.cfg.MaxDailyCostUSD > 0 {
			curSpent, derr := a.queryDailySpend(ctx)
			if derr != nil {
				a.cfg.Logger.Warn("auto-resume standing down: daily spend query failed (failing closed)",
					"max_daily_cost_usd", a.cfg.MaxDailyCostUSD, "error", derr.Error())
				break
			}
			effCap := a.cfg.MaxDailyCostUSD + c.dailyExtensionUSD
			if curSpent >= effCap {
				a.cfg.Logger.Info("auto-resume standing down for session: rolling 24h daily cost ceiling exceeded",
					"session", c.sessionID, "daily_spend_usd", curSpent, "effective_max_daily_cost_usd", effCap)
				continue
			}
		}
		if a.resumeCandidate(ctx, c) {
			resumed++
		}
	}
	return resumed
}

func (a *AutoResumer) queryDailySpend(ctx context.Context) (float64, error) {
	if a.cfg.MaxDailyCostUSD <= 0 {
		return 0, nil
	}
	qctx, cancel := withDailySpendQueryTimeout(ctx)
	defer cancel()
	switch {
	case a.cfg.DailySpendSource != nil:
		return a.cfg.DailySpendSource(qctx)
	case a.cfg.Handle != nil && a.cfg.Handle.Spend != nil:
		if l := lookupDefaultDailySpendLedger(a.cfg.Handle.Spend, a.cfg.AppName); l != nil {
			return l.Total(qctx)
		}
		cutoff := a.now().UTC().Add(-DailySpendWindow)
		st, err := a.cfg.Handle.Spend.FoldSince(qctx, a.cfg.AppName, cutoff)
		if err != nil {
			return 0, err
		}
		return st.Session.CostUSD, nil
	default:
		return 0, errors.New("auto-resume: daily cost ceiling configured without spend source or durable spend store")
	}
}

func (a *AutoResumer) stopped(ctx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	select {
	case <-a.cfg.LeaseLost:
		return true
	default:
		return false
	}
}

func (a *AutoResumer) scanCandidates(ctx context.Context, dailySpent float64) ([]autoResumeCandidate, error) {
	resp, err := a.cfg.Handle.Service.List(ctx, &session.ListRequest{
		AppName: a.cfg.AppName,
		UserID:  a.cfg.UserID,
	})
	if err != nil {
		return nil, err
	}
	var out []autoResumeCandidate
	for _, s := range resp.Sessions {
		if a.stopped(ctx) {
			break
		}
		if isSkippedSessionID(s.ID()) {
			continue
		}
		if c, ok := a.inspectSession(ctx, s.UserID(), s.ID(), dailySpent); ok {
			out = append(out, c)
		}
	}
	return out, nil
}

func isSkippedSessionID(sessionID string) bool {
	return strings.HasSuffix(sessionID, autoResumeOpsSuffix) ||
		strings.Contains(sessionID, autoResumeSubInfix) ||
		sessionID == schedulingLeaseSessionID
}

func (a *AutoResumer) inspectSession(ctx context.Context, userID, sessionID string, dailySpent float64) (autoResumeCandidate, bool) {
	full, err := a.cfg.Handle.Service.Get(ctx, &session.GetRequest{
		AppName:   a.cfg.AppName,
		UserID:    userID,
		SessionID: sessionID,
	})
	if err != nil || full == nil || full.Session == nil {
		return autoResumeCandidate{}, false
	}
	events := full.Session.Events()
	if len(eventlog.ScanPendingParks(events)) > 0 {
		return autoResumeCandidate{}, false
	}
	halted, dailyExt := a.sessionGuardrailState(ctx, userID, sessionID, events)
	if halted {
		return autoResumeCandidate{}, false
	}
	if a.cfg.MaxDailyCostUSD > 0 {
		effCap := a.cfg.MaxDailyCostUSD + dailyExt
		if dailySpent >= effCap {
			a.cfg.Logger.Info("auto-resume standing down for session: rolling 24h daily cost ceiling exceeded",
				"session", sessionID, "daily_spend_usd", dailySpent, "effective_max_daily_cost_usd", effCap)
			return autoResumeCandidate{}, false
		}
	}
	lastEv, unhandled := lastEventIsUnhandledCall(events, a.cfg.SubAgentNames)
	if !unhandled {
		return autoResumeCandidate{}, false
	}
	interruptedAt := lastEv.Timestamp
	if interruptedAt.IsZero() {
		interruptedAt = full.Session.LastUpdateTime()
	}
	if a.cfg.FreshnessWindow > 0 && !interruptedAt.IsZero() && a.now().Sub(interruptedAt) > a.cfg.FreshnessWindow {
		return autoResumeCandidate{}, false
	}
	scan := effects.ScanDangling(events, a.cfg.IsReadOnly, a.cfg.SubAgentNames)
	scan = ResolveDanglingScan(ctx, a.cfg.Handle.Service, a.cfg.AppName, userID, sessionID, a.cfg.IsReadOnly, a.cfg.SubAgentNames, scan, nil)
	if len(scan.Mutating) > 0 {
		ackedAt, ok := a.cfg.Handle.EffectsAckedAt(ctx, a.cfg.AppName, userID, sessionID)
		if !ok || len(scan.Unacked(ackedAt)) > 0 {
			a.cfg.Logger.Warn("auto-resume skipped: unacknowledged mutating tool call (ambiguous effect)",
				"session", sessionID, "dangling_mutating", len(scan.Mutating))
			return autoResumeCandidate{}, false
		}
	}
	if len(scan.Deferred) > 0 {
		return autoResumeCandidate{}, false
	}
	priorRepaired := nonTrailingRepairedCallIDs(events)
	var repairable []effects.DanglingIntent
	for _, d := range scan.Repairable {
		if priorRepaired[d.CallID] {
			continue
		}
		if d.EventIndex != scan.LastCallEventIndex {
			return autoResumeCandidate{}, false
		}
		repairable = append(repairable, d)
	}
	if len(repairable) > 0 && lastEv.Content.Role != genai.RoleModel {
		return autoResumeCandidate{}, false
	}
	count, lastTime := snapshotCountAndTime(events)
	return autoResumeCandidate{
		userID:            userID,
		sessionID:         sessionID,
		interruptedAt:     interruptedAt,
		lastEventTime:     lastTime,
		eventCount:        count,
		repairable:        repairable,
		dailyExtensionUSD: dailyExt,
	}, true
}

func (a *AutoResumer) resumeCandidate(ctx context.Context, c autoResumeCandidate) bool {
	if a.cfg.BeforeResume != nil {
		a.cfg.BeforeResume(c.sessionID)
	}
	if a.stopped(ctx) {
		return false
	}
	attempts, lastAttempt := a.attempts(ctx, c.userID, c.sessionID)
	if attempts >= a.cfg.MaxAttempts && a.now().Sub(lastAttempt) < a.cfg.AttemptWindow {
		a.cfg.Logger.Warn("auto-resume skipped: restart-loop breaker tripped",
			"session", c.sessionID, "attempts", attempts)
		return false
	}
	if sessionUpdatedSince(ctx, a.cfg.Handle, a.cfg.AppName, c.userID, c.sessionID, c.eventCount, c.lastEventTime) {
		a.cfg.Logger.Info("auto-resume skipped: session superseded since scan", "session", c.sessionID)
		return false
	}
	if err := a.recordAttempt(ctx, c.userID, c.sessionID); err != nil {
		a.cfg.Logger.Error("auto-resume: failed to record attempt", "session", c.sessionID, "error", err.Error())
		return false
	}
	var repair *genai.Content
	if len(c.repairable) > 0 {
		repair = repairContent(c.repairable)
		if err := a.appendRepair(ctx, c.userID, c.sessionID, repair); err != nil {
			a.cfg.Logger.Error("auto-resume: failed to append repair content", "session", c.sessionID, "error", err.Error())
			return false
		}
	}
	if err := a.cfg.Resume(ctx, c.userID, c.sessionID, repair); err != nil {
		a.cfg.Logger.Error("auto-resume turn failed", "session", c.sessionID, "error", err.Error())
		return false
	}
	return true
}

func (a *AutoResumer) appendRepair(ctx context.Context, userID, sessionID string, repair *genai.Content) error {
	resp, err := a.cfg.Handle.Service.Get(ctx, &session.GetRequest{
		AppName:         a.cfg.AppName,
		UserID:          userID,
		SessionID:       sessionID,
		NumRecentEvents: 1,
	})
	if err != nil {
		return err
	}
	if events := resp.Session.Events(); events != nil {
		var last *session.Event
		for ev := range events.All() {
			if ev != nil {
				last = ev
			}
		}
		if isAutoResumeRepairEvent(last) {
			return nil
		}
	}
	ev := session.NewEvent(ctx, "autoresume-repair")
	ev.Author = "user"
	ev.Timestamp = a.now().UTC()
	ev.Content = repair
	ev.CustomMetadata = map[string]any{
		effects.SyntheticRepairMetadataKey: true,
	}
	return a.cfg.Handle.Service.AppendEvent(ctx, resp.Session, ev)
}

func isAutoResumeRepairEvent(ev *session.Event) bool {
	if ev == nil || ev.CustomMetadata == nil {
		return false
	}
	v, ok := ev.CustomMetadata[effects.SyntheticRepairMetadataKey]
	if !ok {
		return false
	}
	b, ok := v.(bool)
	return ok && b
}

// nonTrailingRepairedCallIDs returns the set of FunctionResponse call IDs from
// synthetic repair events that are followed by at least one visible non-repair
// event (meaning the repaired turn already advanced past the repair).
func nonTrailingRepairedCallIDs(events session.Events) map[string]bool {
	if events == nil {
		return nil
	}
	var pending []string
	var out map[string]bool
	for ev := range events.All() {
		if ev == nil || ev.Content == nil || ev.Content.Role == "" {
			continue
		}
		if isAutoResumeRepairEvent(ev) {
			for _, p := range ev.Content.Parts {
				if p != nil && p.FunctionResponse != nil && p.FunctionResponse.ID != "" {
					pending = append(pending, p.FunctionResponse.ID)
				}
			}
			continue
		}
		if len(pending) > 0 {
			if out == nil {
				out = make(map[string]bool, len(pending))
			}
			for _, id := range pending {
				out[id] = true
			}
			pending = pending[:0]
		}
	}
	return out
}

func (a *AutoResumer) attempts(ctx context.Context, userID, sessionID string) (int, time.Time) {
	opsID := sessionID + autoResumeOpsSuffix
	resp, err := a.cfg.Handle.Service.Get(ctx, &session.GetRequest{
		AppName:         a.cfg.AppName,
		UserID:          userID,
		SessionID:       opsID,
		NumRecentEvents: 1,
	})
	if err != nil || resp == nil || resp.Session == nil {
		return 0, time.Time{}
	}
	var count int
	if v, err := resp.Session.State().Get(autoResumeAttemptsKey); err == nil {
		if s, ok := v.(string); ok && s != "" {
			_, _ = fmt.Sscanf(s, "%d", &count)
		}
	}
	var last time.Time
	if v, err := resp.Session.State().Get(autoResumeLastKey); err == nil {
		if s, ok := v.(string); ok && s != "" {
			if parsed, perr := time.Parse(time.RFC3339Nano, s); perr == nil {
				last = parsed
			}
		}
	}
	return count, last
}

func (a *AutoResumer) recordAttempt(ctx context.Context, userID, sessionID string) error {
	now := a.now().UTC()
	count, last := a.attempts(ctx, userID, sessionID)
	if !last.IsZero() && now.Sub(last) >= a.cfg.AttemptWindow {
		count = 0
	}
	count++
	opsID := sessionID + autoResumeOpsSuffix
	var sess session.Session
	if resp, err := a.cfg.Handle.Service.Get(ctx, &session.GetRequest{
		AppName:         a.cfg.AppName,
		UserID:          userID,
		SessionID:       opsID,
		NumRecentEvents: 1,
	}); err == nil && resp != nil && resp.Session != nil {
		sess = resp.Session
	} else {
		created, cerr := a.cfg.Handle.Service.Create(ctx, &session.CreateRequest{
			AppName:   a.cfg.AppName,
			UserID:    userID,
			SessionID: opsID,
		})
		if cerr != nil {
			return cerr
		}
		sess = created.Session
	}
	ev := session.NewEvent(ctx, "autoresume-attempt")
	ev.Author = "daemon"
	ev.Timestamp = now
	ev.Content = genai.NewContentFromText(fmt.Sprintf("boot-time auto-resume attempt %d", count), genai.RoleUser)
	ev.Actions.StateDelta = map[string]any{
		autoResumeAttemptsKey: fmt.Sprintf("%d", count),
		autoResumeLastKey:     now.Format(time.RFC3339Nano),
	}
	return a.cfg.Handle.Service.AppendEvent(ctx, sess, ev)
}

// sessionGuardrailState reports whether durable guardrail state leaves
// sessionID halted alongside any persisted per-session daily budget extension
// (#1275, #1300). Mirrors Agent.RestoreGuardrails: reads GuardrailStore first
// when present (falling back to FoldGuardrailEvents on legacy sessions or read
// errors) so direct GuardrailStore mutations stay consistent with folded state.
func (a *AutoResumer) sessionGuardrailState(ctx context.Context, userID, sessionID string, events session.Events) (halted bool, dailyExtUSD float64) {
	if a.cfg.Handle != nil && a.cfg.Handle.Guardrail != nil {
		gs, needsLegacy, err := a.cfg.Handle.Guardrail.LoadWithLegacyCheck(ctx, a.cfg.AppName, userID, sessionID)
		if err == nil && !needsLegacy {
			return gs.WatchdogTripped || gs.CostTripped, gs.DailyBudgetExtensionUSD
		}
	}
	if events == nil {
		return false, 0
	}
	st := wire.FoldGuardrailEvents(events.All())
	return st.Halted(), st.DailyBudgetAddedUSD
}

// lastEventIsUnhandledCall reports whether the trailing visible event in events
// represents an unfinished turn (a user turn/tool response awaiting a model
// reply, or a model turn containing a FunctionCall), excluding sub-agent turns
// and turns deliberately cut in flight by the behavioral watchdog (#1300).
func lastEventIsUnhandledCall(events session.Events, subAgentNames map[string]bool) (*session.Event, bool) {
	if events == nil {
		return nil, false
	}
	var last *session.Event
	watchdogCut := false
	for ev := range events.All() {
		if ev == nil || ev.Branch != "" || ev.Partial {
			continue
		}
		if gt, ok := wire.GuardrailTurnTrip(ev); ok && gt.Guardrail == wire.GuardrailWatchdog && gt.HaltedTurn {
			watchdogCut = true
			continue
		}
		if ev.Content == nil || ev.Content.Role == "" {
			continue
		}
		if _, isAck := ev.Actions.StateDelta[eventlog.EffectsAckTimeKey]; isAck {
			continue
		}
		if _, isSummary := ev.CustomMetadata[agent.CompactionMetadataKey]; isSummary {
			continue
		}
		if isAutoResumeRepairEvent(ev) {
			continue
		}
		last = ev
		watchdogCut = false
	}
	if last == nil || watchdogCut {
		return nil, false
	}
	if subAgentNames[last.Author] {
		return last, false
	}
	if last.Content.Role == genai.RoleUser {
		return last, true
	}
	if last.Content.Role == genai.RoleModel {
		for _, p := range last.Content.Parts {
			if p != nil && p.FunctionCall != nil {
				return last, true
			}
		}
	}
	return last, false
}

func snapshotCountAndTime(events session.Events) (int, time.Time) {
	if events == nil {
		return 0, time.Time{}
	}
	count := 0
	var lastTime time.Time
	for ev := range events.All() {
		if ev == nil {
			continue
		}
		count++
		if !ev.Timestamp.IsZero() {
			lastTime = ev.Timestamp
		}
	}
	return count, lastTime
}

// sessionUpdatedSince reports whether sessionID has advanced (or acquired a
// pending park) since the scan snapshot (wantCount, wantLast).
func sessionUpdatedSince(ctx context.Context, h *eventlog.Handle, appName, userID, sessionID string, wantCount int, wantLast time.Time) bool {
	if h == nil || h.Service == nil {
		return true
	}
	full, err := h.Service.Get(ctx, &session.GetRequest{
		AppName:   appName,
		UserID:    userID,
		SessionID: sessionID,
	})
	if err != nil || full == nil || full.Session == nil {
		return true
	}
	events := full.Session.Events()
	if len(eventlog.ScanPendingParks(events)) > 0 {
		return true
	}
	gotCount, gotLast := snapshotCountAndTime(events)
	return gotCount != wantCount || !gotLast.Equal(wantLast)
}

// repairContent builds the H3 repair message: one synthetic error
// FunctionResponse per dangling read-only call in the last function-call event.
func repairContent(repairable []effects.DanglingIntent) *genai.Content {
	parts := make([]*genai.Part, 0, len(repairable))
	for _, d := range repairable {
		p := genai.NewPartFromFunctionResponse(d.ToolName, map[string]any{
			"error": "interrupted before completion",
		})
		p.FunctionResponse.ID = d.CallID
		parts = append(parts, p)
	}
	return &genai.Content{Role: genai.RoleUser, Parts: parts}
}
