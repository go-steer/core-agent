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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
)

// checkpointAuthorSuffix is what every checkpoint event's Author
// string ends with. Resume queries use eventlog.WithAuthorSuffix on
// this so a run started from one binary can be resumed from another
// (e.g. `core-agent/autonomous` → `scion-agent/autonomous`).
const checkpointAuthorSuffix = "/autonomous"

// checkpointPayload is the structured content stored in
// session.Event.CustomMetadata for every checkpoint emitted by the
// autonomous driver. Per-turn checkpoints have empty StopReason; the
// final checkpoint emitted on loop exit sets it to one of the
// StopReason values.
type checkpointPayload struct {
	Turn               int     `json:"turn"`
	InputTokens        int     `json:"input_tokens"`
	OutputTokens       int     `json:"output_tokens"`
	CostUSD            float64 `json:"cost_usd"`
	Goal               string  `json:"goal"`
	ContinuationPrompt string  `json:"continuation_prompt"`
	StopReason         string  `json:"stop_reason,omitempty"`
	DoneDetail         string  `json:"done_detail,omitempty"`
	FinalText          string  `json:"final_text,omitempty"`
	// FinalTextSubstantive records whether FinalText came from a turn
	// that used tools (#731). Carried across the checkpoint so a
	// resumed run knows whether a tool-less turn is allowed to replace
	// it; without it, Resume would re-derive "nothing substantive yet"
	// and the first idle turn after a restart would undo the fix.
	// Absent from pre-v2.9 checkpoints, which decode to false — the
	// safe direction, since it only permits an overwrite that the old
	// code would have made unconditionally.
	FinalTextSubstantive   bool      `json:"final_text_substantive,omitempty"`
	NextWakeAt             time.Time `json:"next_wake_at,omitempty"`
	AwaitingApproval       bool      `json:"awaiting_approval,omitempty"`
	Returned               bool      `json:"returned,omitempty"`
	ConsecutiveContextCuts int       `json:"consecutive_context_cuts,omitempty"`
	SoftNoticeEmitted      bool      `json:"soft_notice_emitted,omitempty"`
	HadModelWork           bool      `json:"had_model_work"`
	FinalReportUsed        bool      `json:"final_report_used,omitempty"`
	// hasHadModelWork distinguishes a checkpoint written by a version that
	// records HadModelWork explicitly from a pre-v3.3 legacy checkpoint.
	hasHadModelWork bool
}

// resolvedHadModelWork reports whether this checkpoint represents a run with
// at least one completed model call. Checkpoints carrying the explicit
// had_model_work field use it verbatim (so a failed first turn with Turn=1
// stays false); pre-v3.3 checkpoints fall back to observed output/usage.
func (p checkpointPayload) resolvedHadModelWork() bool {
	if p.hasHadModelWork {
		return p.HadModelWork
	}
	return p.InputTokens > 0 || p.OutputTokens > 0 || p.DoneDetail != ""
}

// toMap projects the typed payload into the untyped map[string]any
// shape ADK's session.Event.CustomMetadata uses on the wire.
func (p checkpointPayload) toMap() map[string]any {
	m := map[string]any{
		"turn":                p.Turn,
		"input_tokens":        p.InputTokens,
		"output_tokens":       p.OutputTokens,
		"cost_usd":            p.CostUSD,
		"goal":                p.Goal,
		"continuation_prompt": p.ContinuationPrompt,
		"stop_reason":         p.StopReason,
		"done_detail":         p.DoneDetail,
		"final_text":          p.FinalText,
	}
	if p.FinalTextSubstantive {
		m["final_text_substantive"] = true
	}
	if !p.NextWakeAt.IsZero() {
		m["next_wake_at"] = p.NextWakeAt.UTC().Format(time.RFC3339)
	}
	if p.AwaitingApproval {
		m["awaiting_approval"] = true
	}
	if p.Returned {
		m["returned"] = true
	}
	if p.ConsecutiveContextCuts > 0 {
		m["consecutive_context_cuts"] = p.ConsecutiveContextCuts
	}
	if p.SoftNoticeEmitted {
		m["soft_notice_emitted"] = true
	}
	m["had_model_work"] = p.HadModelWork
	if p.FinalReportUsed {
		m["final_report_used"] = true
	}
	return m
}

// checkpointFromMap is the inverse — used by Resume to
// rehydrate the payload from a loaded session.Event. Defensively
// handles type drift (e.g. JSON round-trip turning ints into
// float64s).
func checkpointFromMap(m map[string]any) checkpointPayload {
	getInt := func(k string) int {
		switch v := m[k].(type) {
		case int:
			return v
		case int64:
			return int(v)
		case float64:
			return int(v)
		}
		return 0
	}
	getFloat := func(k string) float64 {
		switch v := m[k].(type) {
		case float64:
			return v
		case int:
			return float64(v)
		case int64:
			return float64(v)
		}
		return 0
	}
	getStr := func(k string) string {
		s, _ := m[k].(string)
		return s
	}
	getBool := func(k string) bool {
		b, _ := m[k].(bool)
		return b
	}
	getTime := func(k string) time.Time {
		switch v := m[k].(type) {
		case string:
			if v == "" {
				return time.Time{}
			}
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				return time.Time{}
			}
			return t
		case time.Time:
			return v
		}
		return time.Time{}
	}
	_, hasHadModelWork := m["had_model_work"]
	return checkpointPayload{
		Turn:                   getInt("turn"),
		InputTokens:            getInt("input_tokens"),
		OutputTokens:           getInt("output_tokens"),
		CostUSD:                getFloat("cost_usd"),
		Goal:                   getStr("goal"),
		ContinuationPrompt:     getStr("continuation_prompt"),
		StopReason:             getStr("stop_reason"),
		DoneDetail:             getStr("done_detail"),
		FinalText:              getStr("final_text"),
		FinalTextSubstantive:   getBool("final_text_substantive"),
		NextWakeAt:             getTime("next_wake_at"),
		AwaitingApproval:       getBool("awaiting_approval"),
		Returned:               getBool("returned"),
		ConsecutiveContextCuts: getInt("consecutive_context_cuts"),
		SoftNoticeEmitted:      getBool("soft_notice_emitted"),
		HadModelWork:           getBool("had_model_work"),
		FinalReportUsed:        getBool("final_report_used"),
		hasHadModelWork:        hasHadModelWork,
	}
}

// finalCheckpointWriteTimeout bounds the detached write of the final
// checkpoint. The final checkpoint is emitted on every exit path,
// including context cancellation/shutdown — exactly when crash-resume
// matters most — so its write must not ride the (possibly already
// cancelled) run context. See emitFinalCheckpointDetached (#365).
const finalCheckpointWriteTimeout = 5 * time.Second

// emitFinalCheckpointDetached writes the loop's final checkpoint on a
// context detached from ctx's cancellation. It keeps ctx's values (so
// tracing/telemetry stays correlated) but drops its deadline and
// cancellation and bounds the write with finalCheckpointWriteTimeout,
// so a checkpoint still lands when the loop is exiting because ctx was
// cancelled — and a wedged session service still can't hang shutdown
// (#365). Errors are swallowed like the other checkpoint call sites:
// a failed checkpoint should not change the loop's stop reason.
func emitFinalCheckpointDetached(ctx context.Context, a *agent.Agent, payload checkpointPayload) {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalCheckpointWriteTimeout)
	defer cancel()
	_ = emitCheckpoint(writeCtx, a, payload)
}

// emitCheckpoint writes a checkpoint event to the agent's
// session.Service. No-op when the agent has no event log wired
// (in-memory sessions can't survive a process restart, so the
// checkpoint would be lost anyway).
//
// Returns nil on the no-op path; surfaces the underlying
// AppendEvent error otherwise. Callers typically ignore the error
// because checkpoint failure should not abort an otherwise healthy
// run.
func emitCheckpoint(ctx context.Context, a *agent.Agent, payload checkpointPayload) error {
	if a == nil || a.EventLog() == nil {
		return nil
	}
	svc := a.SessionService()
	if svc == nil {
		return nil
	}
	resp, err := svc.Get(ctx, &session.GetRequest{
		AppName:         a.AppName(),
		UserID:          a.UserID(),
		SessionID:       a.SessionID(),
		NumRecentEvents: 1,
	})
	if err != nil {
		return fmt.Errorf("checkpoint: load session: %w", err)
	}
	if resp == nil || resp.Session == nil {
		// Session doesn't exist yet — race during first turn. Try
		// to create it so the first checkpoint can land.
		_, cerr := svc.Create(ctx, &session.CreateRequest{
			AppName:   a.AppName(),
			UserID:    a.UserID(),
			SessionID: a.SessionID(),
		})
		if cerr != nil {
			return fmt.Errorf("checkpoint: create session: %w", cerr)
		}
		resp, err = svc.Get(ctx, &session.GetRequest{
			AppName:         a.AppName(),
			UserID:          a.UserID(),
			SessionID:       a.SessionID(),
			NumRecentEvents: 1,
		})
		if err != nil || resp == nil || resp.Session == nil {
			return errors.New("checkpoint: session unavailable after create")
		}
	}
	ev := &session.Event{
		ID:        newEventID(),
		Author:    binaryAuthor(),
		Timestamp: time.Now(),
		LLMResponse: adkmodel.LLMResponse{
			CustomMetadata: payload.toMap(),
		},
	}
	if err := svc.AppendEvent(ctx, resp.Session, ev); err != nil {
		return fmt.Errorf("checkpoint: append: %w", err)
	}
	return nil
}

// emitNoteEvent writes a short text event to the agent's session
// service, authored by the autonomous binary, with a `kind` field on
// CustomMetadata for filtering. Used by Handle to record
// Pause and Resume events for audit. Same no-op-on-no-eventlog +
// session-create-on-first-write semantics as emitCheckpoint.
//
// Content.Role is left empty so ADK's content processor skips this
// from the LLM context — these are audit-only annotations.
func emitNoteEvent(ctx context.Context, a *agent.Agent, kind, text string) error {
	if a == nil || a.EventLog() == nil {
		return nil
	}
	svc := a.SessionService()
	if svc == nil {
		return nil
	}
	resp, err := svc.Get(ctx, &session.GetRequest{
		AppName:         a.AppName(),
		UserID:          a.UserID(),
		SessionID:       a.SessionID(),
		NumRecentEvents: 1,
	})
	if err != nil {
		return fmt.Errorf("note: load session: %w", err)
	}
	if resp == nil || resp.Session == nil {
		_, cerr := svc.Create(ctx, &session.CreateRequest{
			AppName:   a.AppName(),
			UserID:    a.UserID(),
			SessionID: a.SessionID(),
		})
		if cerr != nil {
			return fmt.Errorf("note: create session: %w", cerr)
		}
		resp, err = svc.Get(ctx, &session.GetRequest{
			AppName:         a.AppName(),
			UserID:          a.UserID(),
			SessionID:       a.SessionID(),
			NumRecentEvents: 1,
		})
		if err != nil || resp == nil || resp.Session == nil {
			return errors.New("note: session unavailable after create")
		}
	}
	ev := &session.Event{
		ID:        newEventID(),
		Author:    binaryAuthor(),
		Timestamp: time.Now(),
		LLMResponse: adkmodel.LLMResponse{
			Content: &genai.Content{
				Parts: []*genai.Part{{Text: text}},
			},
			CustomMetadata: map[string]any{"kind": kind},
		},
	}
	if err := svc.AppendEvent(ctx, resp.Session, ev); err != nil {
		return fmt.Errorf("note: append: %w", err)
	}
	return nil
}

// binaryAuthor returns the Author string used on every checkpoint
// event: "<binary>/autonomous". The binary name comes from
// os.Executable() so forks land with their own identity in the audit
// log; resume queries match by suffix so cross-binary handoffs work.
func binaryAuthor() string {
	name := "core-agent"
	if exe, err := os.Executable(); err == nil {
		base := filepath.Base(exe)
		base = strings.TrimSuffix(base, ".exe")
		if base != "" {
			name = base
		}
	}
	return name + checkpointAuthorSuffix
}

// newEventID returns a hex-encoded random ID for a manually
// constructed event. ADK's runner-emitted events get IDs from the
// agent.Context implementation; manually constructed checkpoints
// need their own.
func newEventID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Extremely unlikely; fall back to a timestamp-based ID
		// so downstream constraints (unique index on event_id)
		// keep working under exotic failure modes.
		return fmt.Sprintf("checkpoint-%d", time.Now().UnixNano())
	}
	return "checkpoint-" + hex.EncodeToString(b[:])
}
