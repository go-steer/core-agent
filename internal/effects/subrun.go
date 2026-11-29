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

package effects

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

const subRunRecordTimeout = 5 * time.Second

// DeriveSubSessionID computes the deterministic child session ID used
// by synchronous subagent dispatches ("<parent>:sub:<subName>:<callID>").
func DeriveSubSessionID(parentSessionID, subName, callID string) string {
	id := "sub:" + subName
	if parentSessionID != "" {
		id = parentSessionID + ":" + id
	}
	if callID != "" {
		id = id + ":" + callID
	}
	return id
}

// SubSessionScannerFor builds a SubSessionScanner over svc that locates
// deterministic child sessions ("<parentSID>:sub:<subName>:<callID>",
// "<parentSID>:sub:<subName>", or "<parentSID>:sub:bg.<bgID>" for
// background spawns) and returns any dangling mutating intents inside them.
func SubSessionScannerFor(svc session.Service, appName, userID string, pred Predicate, subAgents map[string]bool) SubSessionScanner {
	if svc == nil || pred == nil {
		return nil
	}
	return func(ctx context.Context, parentSessionID string, spawn DanglingIntent) ([]DanglingIntent, bool) {
		effApp, effUser := resolveSubScanIdentity(ctx, appName, userID)
		candidates := []string{
			DeriveSubSessionID(parentSessionID, spawn.ToolName, spawn.CallID),
		}
		if spawn.CallID != "" {
			candidates = append(candidates, DeriveSubSessionID(parentSessionID, spawn.ToolName, ""))
		}
		for _, childID := range candidates {
			resp, err := svc.Get(ctx, &session.GetRequest{
				AppName:   effApp,
				UserID:    effUser,
				SessionID: childID,
			})
			if err == nil && resp != nil && resp.Session != nil {
				scan := ScanDangling(resp.Session.Events(), pred, subAgents)
				return scan.Mutating, true
			}
		}
		if spawn.ToolName == "spawn_agent" || spawn.ToolName == "spawn_subagent" {
			bgPrefix := DeriveSubSessionID(parentSessionID, "bg.", "")
			listResp, err := svc.List(ctx, &session.ListRequest{
				AppName: effApp,
				UserID:  effUser,
			})
			if err == nil && listResp != nil {
				var matched bool
				var partial bool
				var out []DanglingIntent
				for _, s := range listResp.Sessions {
					if s == nil || !strings.HasPrefix(s.ID(), bgPrefix) {
						continue
					}
					getResp, getErr := svc.Get(ctx, &session.GetRequest{
						AppName:   effApp,
						UserID:    effUser,
						SessionID: s.ID(),
					})
					if getErr != nil || getResp == nil || getResp.Session == nil {
						partial = true
						continue
					}
					matched = true
					scan := ScanDangling(getResp.Session.Events(), pred, subAgents)
					out = append(out, scan.Mutating...)
				}
				if matched && !partial {
					sortByTimestamp(out)
					return out, true
				}
			}
		}
		return nil, false
	}
}

func resolveSubScanIdentity(ctx context.Context, appName, userID string) (string, string) {
	if appName != "" && userID != "" {
		return appName, userID
	}
	if ictx, ok := ctx.(agent.InvocationContext); ok && ictx.Session() != nil {
		if appName == "" {
			appName = ictx.Session().AppName()
		}
		if userID == "" {
			userID = ictx.Session().UserID()
		}
	}
	return appName, userID
}

// SubRunnerFunc is the execution signature of runner.Runner.Run.
type SubRunnerFunc func(ctx context.Context, userID, sessionID string, msg *genai.Content, cfg agent.RunConfig, opts ...runner.RunOption) iter.Seq2[*session.Event, error]

// WrapSubRunner wraps a sub-runner's Run method so any mutating intent
// and completion emitted by the sub-runner is recorded via rec.
func WrapSubRunner(run SubRunnerFunc, rec *SubRunRecorder) SubRunnerFunc {
	if rec == nil {
		return run
	}
	return func(ctx context.Context, userID, sessionID string, msg *genai.Content, cfg agent.RunConfig, opts ...runner.RunOption) iter.Seq2[*session.Event, error] {
		return func(yield func(*session.Event, error) bool) {
			if err := rec.ObserveResumeMessage(ctx, userID, sessionID, msg); err != nil {
				yield(nil, err)
				return
			}
			for ev, err := range run(ctx, userID, sessionID, msg, cfg, opts...) {
				if err != nil {
					yield(ev, err)
					return
				}
				if obsErr := rec.Observe(ev); obsErr != nil {
					yield(nil, obsErr)
					return
				}
				if !yield(ev, nil) {
					return
				}
			}
		}
	}
}

// WrapADKRunner wraps *runner.Runner.Run with rec.
func WrapADKRunner(r *runner.Runner, rec *SubRunRecorder) SubRunnerFunc {
	return WrapSubRunner(r.Run, rec)
}

// IntentStore persists a sub-run's mutating intents somewhere the
// workload's own session can be scanned for them later.
type IntentStore interface {
	RecordSubRunIntents(ctx context.Context, sessionID, specialist string, intents []DanglingIntent) error
	CompleteSubRunIntents(ctx context.Context, sessionID string, callIDs []string) error
}

// SubRunRecorderConfig configures a recorder.
type SubRunRecorderConfig struct {
	Store          IntentStore
	SessionID      string
	Specialist     string
	Predicate      Predicate
	SubAgentNames  map[string]bool
	SessionService session.Service
	AppName        string
	Logger         *slog.Logger
}

// NewSubRunRecorder builds the recording half of the dispatch seam.
func NewSubRunRecorder(cfg SubRunRecorderConfig) (*SubRunRecorder, error) {
	if cfg.Store == nil {
		return nil, fmt.Errorf("effects: SubRunRecorderConfig.Store is required")
	}
	if cfg.Predicate == nil {
		return nil, fmt.Errorf("effects: SubRunRecorderConfig.Predicate is required")
	}
	if cfg.SessionID == "" {
		return nil, fmt.Errorf("effects: SubRunRecorderConfig.SessionID is required (a dispatch's own session is a throwaway and cannot be the filing key)")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &SubRunRecorder{cfg: cfg}, nil
}

// SubRunRecorder writes one dispatch's mutating intents and completions
// to an IntentStore.
type SubRunRecorder struct {
	cfg SubRunRecorderConfig
}

// ObserveResumeMessage re-records the underlying mutating intent when a
// sub-run is resumed with an approved adk_request_confirmation response so an
// interruption mid-execution after approval still registers as an ambiguous
// prior effect on the parent session (closing the mast #561 window on resumed
// sub-runs).
func (r *SubRunRecorder) ObserveResumeMessage(ctx context.Context, userID, subSessionID string, msg *genai.Content) error {
	if r == nil || msg == nil || r.cfg.SessionService == nil || subSessionID == "" {
		return nil
	}
	approvedIDs := approvedConfirmationResponseIDs(msg)
	if len(approvedIDs) == 0 {
		return nil
	}
	appName, effUser := resolveSubScanIdentity(ctx, r.cfg.AppName, userID)
	resp, err := r.cfg.SessionService.Get(ctx, &session.GetRequest{
		AppName:   appName,
		UserID:    effUser,
		SessionID: subSessionID,
	})
	if err != nil {
		if errors.Is(err, session.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("effects: reading sub-session %s for resumed %s intent: %w", subSessionID, r.cfg.Specialist, err)
	}
	if resp == nil || resp.Session == nil {
		return nil
	}
	intents := findApprovedSubRunIntents(resp.Session.Events(), approvedIDs, r.cfg.Predicate, r.cfg.SubAgentNames)
	if len(intents) == 0 {
		return nil
	}
	recCtx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), subRunRecordTimeout)
	defer cancel()
	if err := r.cfg.Store.RecordSubRunIntents(recCtx, r.cfg.SessionID, r.cfg.Specialist, intents); err != nil {
		return fmt.Errorf("effects: recording resumed %s intent %s: %w", r.cfg.Specialist, describe(intents), err)
	}
	return nil
}

func approvedConfirmationResponseIDs(msg *genai.Content) map[string]bool {
	var ids map[string]bool
	for _, p := range msg.Parts {
		if p == nil || p.FunctionResponse == nil || p.FunctionResponse.Name != toolconfirmation.FunctionCallName || p.FunctionResponse.ID == "" {
			continue
		}
		if !confirmationResponseApproved(p.FunctionResponse.Response) {
			continue
		}
		if ids == nil {
			ids = make(map[string]bool)
		}
		ids[p.FunctionResponse.ID] = true
	}
	return ids
}

func confirmationResponseApproved(resp map[string]any) bool {
	confirmed, _ := resp["confirmed"].(bool)
	if !confirmed {
		return false
	}
	if payload, ok := resp["payload"].(map[string]any); ok {
		if v, _ := payload["verdict"].(string); v == "reject" {
			return false
		}
	}
	return true
}

func findApprovedSubRunIntents(events session.Events, approvedIDs map[string]bool, pred Predicate, subAgents map[string]bool) []DanglingIntent {
	if events == nil || pred == nil {
		return nil
	}
	var out []DanglingIntent
	seen := make(map[string]bool)
	for ev := range events.All() {
		if ev == nil || ev.Content == nil {
			continue
		}
		for _, p := range ev.Content.Parts {
			if p == nil || p.FunctionCall == nil || p.FunctionCall.Name != toolconfirmation.FunctionCallName || !approvedIDs[p.FunctionCall.ID] {
				continue
			}
			callID, toolName := extractOriginalCallFromConfirmation(p.FunctionCall.Args)
			if callID == "" || toolName == "" || seen[callID] || controlCalls[toolName] || subAgents[toolName] {
				continue
			}
			if c := pred(toolName); c != ClassMutating && c != ClassSpawning {
				continue
			}
			seen[callID] = true
			out = append(out, DanglingIntent{
				ToolName:     toolName,
				CallID:       callID,
				InvocationID: ev.InvocationID,
				// Stamp execution-resume time rather than the earlier park
				// timestamp so an AckEffects recorded before operator approval
				// cannot clear an intent that only begins executing now.
				Timestamp:  time.Now().UTC(),
				EventIndex: -1,
			})
		}
	}
	return out
}

func extractOriginalCallFromConfirmation(args map[string]any) (callID, toolName string) {
	switch fc := args["originalFunctionCall"].(type) {
	case *genai.FunctionCall:
		if fc != nil {
			return fc.ID, fc.Name
		}
	case genai.FunctionCall:
		return fc.ID, fc.Name
	case map[string]any:
		id, _ := fc["id"].(string)
		name, _ := fc["name"].(string)
		return id, name
	}
	return "", ""
}

// Observe records the mutating intents an event raises and pairs the
// ones it completes (or parks awaiting operator confirmation without
// executing).
func (r *SubRunRecorder) Observe(ev *session.Event) error {
	raised, completed := MutatingCalls(ev, r.cfg.Predicate, r.cfg.SubAgentNames)
	if parked := parkedConfirmationCallIDs(ev); len(parked) > 0 {
		completed = append(completed, parked...)
	}
	if len(completed) > 0 {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), subRunRecordTimeout)
		err := r.cfg.Store.CompleteSubRunIntents(ctx, r.cfg.SessionID, completed)
		cancel()
		if err != nil {
			r.cfg.Logger.Error("could not pair a dispatched specialist's completed effect; it stays dangling and the next turn will refuse mutating calls until an operator acks",
				"session", r.cfg.SessionID, "specialist", r.cfg.Specialist,
				"calls", completed, "error", err.Error())
		}
	}
	if len(raised) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), subRunRecordTimeout)
	defer cancel()
	if err := r.cfg.Store.RecordSubRunIntents(ctx, r.cfg.SessionID, r.cfg.Specialist, raised); err != nil {
		r.cfg.Logger.Error("stopping a planner dispatch: its mutating call could not be recorded, and an unrecorded mutation is the hole this seam exists to close",
			"session", r.cfg.SessionID, "specialist", r.cfg.Specialist,
			"calls", describe(raised), "error", err.Error())
		return fmt.Errorf("effects: recording %s's intent to call %s could not be made durable, so the call was not made: %w",
			r.cfg.Specialist, describe(raised), err)
	}
	return nil
}

func parkedConfirmationCallIDs(ev *session.Event) []string {
	if ev == nil || len(ev.Actions.RequestedToolConfirmations) == 0 {
		return nil
	}
	parked := make([]string, 0, len(ev.Actions.RequestedToolConfirmations))
	for callID := range ev.Actions.RequestedToolConfirmations {
		if callID != "" {
			parked = append(parked, callID)
		}
	}
	return parked
}

// MutatingCalls splits one event into the mutating- or spawning-class
// FunctionCalls it raises and the call IDs its FunctionResponses
// complete.
func MutatingCalls(ev *session.Event, pred Predicate, subAgents map[string]bool) (raised []DanglingIntent, completed []string) {
	if ev == nil || ev.Content == nil || pred == nil || isSyntheticRepairEvent(ev) {
		return nil, nil
	}
	longRunning := make(map[string]bool, len(ev.LongRunningToolIDs))
	for _, id := range ev.LongRunningToolIDs {
		longRunning[id] = true
	}
	for _, part := range ev.Content.Parts {
		if part == nil {
			continue
		}
		if fc := part.FunctionCall; fc != nil && fc.ID != "" {
			if longRunning[fc.ID] || controlCalls[fc.Name] || subAgents[fc.Name] {
				continue
			}
			if c := pred(fc.Name); c != ClassMutating && c != ClassSpawning {
				continue
			}
			raised = append(raised, DanglingIntent{
				ToolName:     fc.Name,
				CallID:       fc.ID,
				InvocationID: ev.InvocationID,
				Timestamp:    ev.Timestamp,
				EventIndex:   -1,
			})
		}
		if fr := part.FunctionResponse; fr != nil && fr.ID != "" {
			if _, pending := ev.Actions.RequestedToolConfirmations[fr.ID]; pending {
				continue
			}
			if fr.Name == toolconfirmation.FunctionCallName {
				continue
			}
			if isAmbiguousRefusalResponse(fr.Response) {
				continue
			}
			completed = append(completed, fr.ID)
		}
	}
	return raised, completed
}

// WithExternal folds intents recorded outside this session's event log
// into a scan.
func (s DanglingScan) WithExternal(external []DanglingIntent) DanglingScan {
	if len(external) == 0 {
		return s
	}
	out := s
	out.Mutating = append(append([]DanglingIntent(nil), s.Mutating...), external...)
	sortByTimestamp(out.Mutating)
	return out
}
