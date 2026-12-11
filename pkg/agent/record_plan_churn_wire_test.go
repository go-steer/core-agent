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

// #1300: the seam between record_plan's in-place update reporting,
// watchdog.PlanChurnSignal, Agent.Run's turn-scoped enforce arm, and
// auto-continue's tail classifier.

package agent

import (
	"context"
	"fmt"
	"iter"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/tools"
	"github.com/go-steer/core-agent/v3/pkg/watchdog"
)

// TestRecordPlanUpdatedArtifactKeyMatchesReservedKey pins the tools-to-agent
// contract: the JSON key record_plan marshals on planOutcomeUpdated is the
// exact key toolResponseUpdatedArtifact reads.
func TestRecordPlanUpdatedArtifactKeyMatchesReservedKey(t *testing.T) {
	t.Parallel()
	run := runRecordPlan(t)
	const plan = "## Goal\nRoll the deployment back."

	recorded := run("turn-1", plan)
	if got := toolResponseUpdatedArtifact(recorded); got != "" {
		t.Errorf("recorded call reported UpdatedArtifact = %q, want empty: %v", got, recorded)
	}
	if _, present := recorded[ToolResultUpdatedArtifactKey]; present {
		t.Errorf("recorded call unexpectedly carries %q: %v", ToolResultUpdatedArtifactKey, recorded)
	}

	revised := run("turn-1", plan+"\n\nThen drain the node.")
	if _, present := revised[ToolResultUpdatedArtifactKey]; !present {
		t.Fatalf("in-place update did not set %q; tool and detector disagree: %v",
			ToolResultUpdatedArtifactKey, revised)
	}
	gotPath := toolResponseUpdatedArtifact(revised)
	if gotPath == "" || gotPath != revised["path"] {
		t.Errorf("toolResponseUpdatedArtifact(revised) = %q, want path %v", gotPath, revised["path"])
	}

	repeat := run("turn-1", plan+"\n\nThen drain the node.")
	if got := toolResponseUpdatedArtifact(repeat); got != "" {
		t.Errorf("unchanged call reported UpdatedArtifact = %q, want empty (unchanged uses no_op): %v", got, repeat)
	}
}

// TestToolResponseUpdatedArtifact verifies fail-open parsing: only a
// non-empty string counts, so an unexpected value type can never
// manufacture a Critical trip.
func TestToolResponseUpdatedArtifact(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		resp map[string]any
		want string
	}{
		{"absent", map[string]any{"outcome": "recorded"}, ""},
		{"nil map", nil, ""},
		{"explicit nil", map[string]any{"updated_artifact": nil}, ""},
		{"empty string", map[string]any{"updated_artifact": ""}, ""},
		{"whitespace", map[string]any{"updated_artifact": "   "}, ""},
		{"valid path", map[string]any{"updated_artifact": "/tmp/plan-1.md"}, "/tmp/plan-1.md"},
		{"bool value", map[string]any{"updated_artifact": true}, ""},
		{"number value", map[string]any{"updated_artifact": 42}, ""},
		{"object value", map[string]any{"updated_artifact": map[string]any{"path": "x"}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := toolResponseUpdatedArtifact(tc.resp); got != tc.want {
				t.Errorf("toolResponseUpdatedArtifact(%v) = %q, want %q", tc.resp, got, tc.want)
			}
		})
	}
}

// planLoopLLM simulates the #1300 revise loop: every call inside a looping
// turn issues record_plan with distinct plan text (up to maxPlans times)
// until either the watchdog cuts the turn or maxPlans is reached. When
// answerNext is set, it responds with plain text so a subsequent operator
// prompt can complete cleanly.
type planLoopLLM struct {
	mu         sync.Mutex
	maxPlans   int
	planCalls  int
	answerNext bool
	requests   []*adkmodel.LLMRequest
}

func (*planLoopLLM) Name() string { return "plan-loop-llm" }

func (l *planLoopLLM) GenerateContent(ctx context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if ctx.Err() != nil {
			yield(nil, ctx.Err())
			return
		}
		l.mu.Lock()
		l.requests = append(l.requests, req)
		if l.answerNext {
			l.mu.Unlock()
			yield(&adkmodel.LLMResponse{
				Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "Stopped revising and ready to proceed."}}},
				TurnComplete: true,
			}, nil)
			return
		}
		l.planCalls++
		n := l.planCalls
		over := n > l.maxPlans
		l.mu.Unlock()
		if over {
			yield(&adkmodel.LLMResponse{
				Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "finished all revisions"}}},
				TurnComplete: true,
			}, nil)
			return
		}
		yield(&adkmodel.LLMResponse{
			Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{
					FunctionCall: &genai.FunctionCall{
						ID:   fmt.Sprintf("rp-%d", n),
						Name: "record_plan",
						Args: map[string]any{
							"plan": fmt.Sprintf("## Plan Revision %d\nUnique strategy variant %d with completely different wording.", n, n),
						},
					},
				}},
			},
			TurnComplete: true,
		}, nil)
	}
}

func (*planLoopLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func (l *planLoopLLM) calls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.planCalls
}

// TestRun_PlanChurn_Replays1300LoopAndCutsTurnScoped drives a real
// tools.RecordPlan tool through Agent.Run with watchdog.NewDefaultWatchdog()
// under enforce mode and a real SQLite eventlog:
//
//   - Replays #1300's 109-call distinct-plan revise loop;
//   - Proves enforce cuts the turn in flight by <= 15 calls (13 calls:
//     1 recorded + 12 updated), not 109;
//   - Proves the cut is turn-scoped (#1090): the session is NOT halted,
//     a guardrail-turn-trip row (not a halt row) is persisted, and the
//     next operator prompt runs cleanly without /guardrail reset;
//   - Proves auto-continue's tail classifier stands down on the cut tail
//     rather than re-driving the session back into the revise loop.
func TestRun_PlanChurn_Replays1300LoopAndCutsTurnScoped(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u-1300", "s-1300")

	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo, RequirePlanArtifact: true})
	rpTool, err := tools.RecordPlan(gate, t.TempDir())
	if err != nil {
		t.Fatalf("tools.RecordPlan: %v", err)
	}

	llm := &planLoopLLM{maxPlans: 109}
	var alerts []watchdog.Alert
	var alertsMu sync.Mutex
	a, err := New(llm,
		WithEventLog(h),
		WithSession("u-1300", "s-1300"),
		WithTools([]adktool.Tool{rpTool}),
		WithWatchdog(watchdog.NewDefaultWatchdog(), func(al watchdog.Alert) {
			alertsMu.Lock()
			alerts = append(alerts, al)
			alertsMu.Unlock()
		}),
		WithWatchdogFeedback(),
		WithWatchdogEnforce(),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var turnErr error
	for _, err := range a.Run(ctx, "fix the bug") {
		if err != nil {
			turnErr = err
		}
	}
	if ctx.Err() != nil {
		t.Fatal("turn hit test deadline instead of being cut by watchdog")
	}

	gotCalls := llm.calls()
	wantCalls := 1 + watchdog.DefaultPlanChurnThreshold
	if gotCalls > 15 {
		t.Fatalf("record_plan revise loop ran %d calls before stopping; want <= 15 (plan-churn must cut by call %d, not run to 109)",
			gotCalls, wantCalls)
	}
	if gotCalls != wantCalls {
		t.Errorf("record_plan called %d times, want %d (1 recorded + %d updated)",
			gotCalls, wantCalls, watchdog.DefaultPlanChurnThreshold)
	}
	if turnErr == nil {
		t.Fatal("expected the cut turn to end with a cancellation error, got nil")
	}

	// Verify plan-churn fired as Critical with ScopeTurn.
	alertsMu.Lock()
	var foundChurn bool
	for _, al := range alerts {
		if al.Signal == "plan-churn" {
			foundChurn = true
			if al.Severity != watchdog.SeverityCritical || al.Scope != watchdog.ScopeTurn {
				t.Errorf("plan-churn alert = %+v, want Critical/ScopeTurn", al)
			}
		}
	}
	alertsMu.Unlock()
	if !foundChurn {
		t.Fatalf("expected plan-churn alert in %+v", alerts)
	}

	// Turn-scoped (#1090): session must NOT be halted.
	if tripped, reason := a.WatchdogTripped(); tripped {
		t.Fatalf("turn-scoped plan-churn cut halted the session: %q", reason)
	}
	if halted, reason := a.GuardrailHalted(); halted {
		t.Fatalf("GuardrailHalted = true (%q), want false after a single turn-scoped cut", reason)
	}

	// Durable eventlog rows: one guardrail-turn-trip (watchdog, halted_turn=true),
	// zero session halt rows, and ClassifyInterruptedTailVerdict stands down so
	// auto-continue does not re-drive the cut turn.
	events := sessionEvents(t, a)
	trips := rowsBy(events, wire.GuardrailTurnTripEventAuthor)
	if len(trips) != 1 {
		t.Fatalf("guardrail-turn-trip rows = %d, want 1", len(trips))
	}
	gt, ok := wire.GuardrailTurnTrip(trips[0])
	if !ok || gt.Guardrail != wire.GuardrailWatchdog || !gt.HaltedTurn {
		t.Errorf("guardrail-turn-trip = %+v (ok=%v), want watchdog with halted_turn=true", gt, ok)
	}
	if halts := rowsBy(events, wire.GuardrailTripEventAuthor); len(halts) != 0 {
		t.Errorf("guardrail halt rows = %d, want 0 (turn-scoped cut must not persist a session halt)", len(halts))
	}
	verdict := ClassifyInterruptedTailVerdict(events)
	if verdict.Interrupted {
		t.Fatalf("ClassifyInterruptedTailVerdict returned Interrupted=true after a watchdog plan-churn cut; auto-continue would re-drive the loop")
	}
	if verdict.DeclineReason == "" {
		t.Errorf("expected non-empty DeclineReason explaining watchdog cut stand-down")
	}

	// Next operator prompt runs cleanly without /guardrail reset, and carries
	// the model-facing [watchdog] feedback from the cut turn.
	llm.mu.Lock()
	llm.answerNext = true
	llm.mu.Unlock()
	var nextText strings.Builder
	for ev, err := range a.Run(ctx, "stop revising the plan and summarize") {
		if err != nil {
			t.Fatalf("next operator turn after turn-scoped cut failed: %v", err)
		}
		if ev != nil && ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if p != nil {
					nextText.WriteString(p.Text)
				}
			}
		}
	}
	if !strings.Contains(nextText.String(), "Stopped revising") {
		t.Errorf("next turn text = %q, want model reply", nextText.String())
	}
	llm.mu.Lock()
	lastReq := llm.requests[len(llm.requests)-1]
	llm.mu.Unlock()
	if got := flattenText(lastReq.Contents); !strings.Contains(got, "plan-churn") {
		t.Errorf("next turn prompt missing plan-churn feedback:\n%s", got)
	}
}

// legitimateWorkLLM alternates between record_plan (updated) and a real work
// tool (do_work) for cycles iterations in one turn, then emits final text.
type legitimateWorkLLM struct {
	cycles int
	step   atomic.Int64
}

func (*legitimateWorkLLM) Name() string { return "legit-work-llm" }

func (l *legitimateWorkLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		s := int(l.step.Add(1))
		// Step 1: initial record_plan.
		// Then for each cycle: work tool, then record_plan(updated).
		if s == 1 {
			yield(&adkmodel.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{
						FunctionCall: &genai.FunctionCall{
							ID:   "rp-init",
							Name: "record_plan",
							Args: map[string]any{"plan": "## Initial plan"},
						},
					}},
				},
				TurnComplete: true,
			}, nil)
			return
		}
		idx := s - 2
		if idx >= l.cycles*2 {
			yield(&adkmodel.LLMResponse{
				Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "all cycles completed"}}},
				TurnComplete: true,
			}, nil)
			return
		}
		if idx%2 == 0 {
			cycle := idx/2 + 1
			yield(&adkmodel.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{
						FunctionCall: &genai.FunctionCall{
							ID:   fmt.Sprintf("work-%d", cycle),
							Name: "do_work",
							Args: map[string]any{"step": cycle},
						},
					}},
				},
				TurnComplete: true,
			}, nil)
			return
		}
		cycle := idx/2 + 1
		yield(&adkmodel.LLMResponse{
			Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{
					FunctionCall: &genai.FunctionCall{
						ID:   fmt.Sprintf("rp-rev-%d", cycle),
						Name: "record_plan",
						Args: map[string]any{"plan": fmt.Sprintf("## Plan after work step %d", cycle)},
					},
				}},
			},
			TurnComplete: true,
		}, nil)
	}
}

func (*legitimateWorkLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// TestRun_PlanChurn_LegitimateWorkInterleavedNeverTrips proves that repeating
// record_plan -> do_work -> record_plan(updated) 20 times in a single turn
// completes cleanly under --watchdog=enforce with zero plan-churn trips.
func TestRun_PlanChurn_LegitimateWorkInterleavedNeverTrips(t *testing.T) {
	t.Parallel()
	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo, RequirePlanArtifact: true})
	rpTool, err := tools.RecordPlan(gate, t.TempDir())
	if err != nil {
		t.Fatalf("tools.RecordPlan: %v", err)
	}
	type workArgs struct {
		Step int `json:"step"`
	}
	type workRes struct {
		Output string `json:"output"`
	}
	workTool, err := functiontool.New(functiontool.Config{
		Name:        "do_work",
		Description: "Perform a step of work.",
	}, func(_ adkagent.Context, in workArgs) (workRes, error) {
		return workRes{Output: fmt.Sprintf("completed step %d", in.Step)}, nil
	})
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	llm := &legitimateWorkLLM{cycles: 20}
	var churnAlerts []watchdog.Alert
	a, err := New(llm,
		WithSession("u-1300-legit", "s-1300-legit"),
		WithTools([]adktool.Tool{rpTool, workTool}),
		WithWatchdog(watchdog.NewDefaultWatchdog(), func(al watchdog.Alert) {
			if al.Signal == "plan-churn" {
				churnAlerts = append(churnAlerts, al)
			}
		}),
		WithWatchdogEnforce(),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var reply strings.Builder
	for ev, err := range a.Run(ctx, "do iterative work and keep the plan updated") {
		if err != nil {
			t.Fatalf("legitimate interleaved work was cut/failed: %v", err)
		}
		if ev != nil && ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if p != nil {
					reply.WriteString(p.Text)
				}
			}
		}
	}
	if !strings.Contains(reply.String(), "all cycles completed") {
		t.Errorf("reply = %q, want completion after 20 cycles", reply.String())
	}
	if len(churnAlerts) != 0 {
		t.Errorf("legitimate work+revise raised plan-churn alerts: %+v", churnAlerts)
	}
	if tripped, reason := a.WatchdogTripped(); tripped {
		t.Errorf("watchdog tripped on legitimate interleaved work: %q", reason)
	}
}

// TestRun_PlanChurn_ConsecutiveCutTurnsEscalateToSessionHalt verifies that
// even though a single plan-churn cut is turn-scoped, three consecutive turns
// cut by plan-churn escalate to a durable session halt via
// maxConsecutiveWatchdogTurnCuts (#1090).
func TestRun_PlanChurn_ConsecutiveCutTurnsEscalateToSessionHalt(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u-1300-esc", "s-1300-esc")

	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo, RequirePlanArtifact: true})
	rpTool, err := tools.RecordPlan(gate, t.TempDir())
	if err != nil {
		t.Fatalf("tools.RecordPlan: %v", err)
	}

	llm := &planLoopLLM{maxPlans: 500}
	a, err := New(llm,
		WithEventLog(h),
		WithSession("u-1300-esc", "s-1300-esc"),
		WithTools([]adktool.Tool{rpTool}),
		WithWatchdog(watchdog.NewDefaultWatchdog(), nil),
		WithWatchdogEnforce(),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for turn := 1; turn <= maxConsecutiveWatchdogTurnCuts; turn++ {
		for range a.Run(ctx, fmt.Sprintf("attempt %d", turn)) {
		}
		tripped, reason := a.WatchdogTripped()
		want := turn == maxConsecutiveWatchdogTurnCuts
		if tripped != want {
			t.Fatalf("after cut turn %d of %d: WatchdogTripped = %v (%q), want %v",
				turn, maxConsecutiveWatchdogTurnCuts, tripped, reason, want)
		}
	}

	// Fourth turn must be refused at preflight.
	var refusedErr error
	for _, err := range a.Run(ctx, "attempt 4") {
		if err != nil {
			refusedErr = err
		}
	}
	if !IsWatchdogTripped(refusedErr) {
		t.Fatalf("turn after escalation halt returned %v, want IsWatchdogTripped", refusedErr)
	}
	// Durable halt row must exist so a restart honours the escalation.
	events := sessionEvents(t, a)
	if halts := rowsBy(events, wire.GuardrailTripEventAuthor); len(halts) != 1 {
		t.Fatalf("durable halt rows = %d, want 1", len(halts))
	}
}

// TestClassifyInterruptedTail_WatchdogTurnCutVetoesAutoContinue pins the
// #1300 auto-continue guard at the pure classifier layer.
func TestClassifyInterruptedTail_WatchdogTurnCutVetoesAutoContinue(t *testing.T) {
	t.Parallel()

	t.Run("halted_turn watchdog turn-trip vetoes auto-continue", func(t *testing.T) {
		t.Parallel()
		events := []*session.Event{
			userTextEvent("fix bug"),
			callEvent(defaultAgentName, "inv-1", nil, &genai.FunctionCall{ID: "c1", Name: "record_plan"}),
			responseEvent(defaultAgentName, &genai.FunctionResponse{ID: "c1", Name: "record_plan"}),
			wire.NewGuardrailTurnTripEvent(wire.GuardrailWatchdog, "watchdog cut the turn (plan-churn)", true),
			wire.NewTurnErrorEvent(wire.TurnError{Kind: wire.TurnErrorCanceled, Message: "canceled"}, "p1", wire.TurnErrorWatchdog),
		}
		v := ClassifyInterruptedTailVerdict(events)
		if v.Interrupted {
			t.Fatalf("Interrupted = true after watchdog turn cut, want false")
		}
		if v.DeclineReason == "" {
			t.Error("DeclineReason is empty, want operator-visible stand-down reason")
		}
	})

	t.Run("subsequent human message clears the veto for later crashes", func(t *testing.T) {
		t.Parallel()
		events := []*session.Event{
			userTextEvent("fix bug"),
			callEvent(defaultAgentName, "inv-1", nil, &genai.FunctionCall{ID: "c1", Name: "record_plan"}),
			responseEvent(defaultAgentName, &genai.FunctionResponse{ID: "c1", Name: "record_plan"}),
			wire.NewGuardrailTurnTripEvent(wire.GuardrailWatchdog, "watchdog cut the turn (plan-churn)", true),
			wire.NewTurnErrorEvent(wire.TurnError{Kind: wire.TurnErrorCanceled, Message: "canceled"}, "p1", wire.TurnErrorWatchdog),
			// Operator sends a new prompt and that turn crashes mid-tool.
			userTextEvent("stop revising and edit main.go"),
			callEvent(defaultAgentName, "inv-2", nil, &genai.FunctionCall{ID: "c2", Name: "edit_file"}),
		}
		v := ClassifyInterruptedTailVerdict(events)
		if !v.Interrupted {
			t.Fatalf("Interrupted = false after a fresh human turn crashed, want true (DeclineReason=%q)", v.DeclineReason)
		}
	})

	t.Run("boundary watchdog turn-trip (halted_turn=false) on completed turn leaves empty DeclineReason", func(t *testing.T) {
		t.Parallel()
		events := []*session.Event{
			userTextEvent("fix bug"),
			modelTextEvent("done"),
			wire.NewGuardrailTurnTripEvent(wire.GuardrailWatchdog, "watchdog tripped at boundary", false),
		}
		v := ClassifyInterruptedTailVerdict(events)
		if v.Interrupted || v.DeclineReason != "" {
			t.Fatalf("boundary trip on completed turn = %+v, want zero TailVerdict", v)
		}
	})

	t.Run("trailing compaction summary or effects-ack after watchdog cut preserves veto", func(t *testing.T) {
		t.Parallel()
		ackEv := session.NewEvent(context.Background(), "inv-ack")
		ackEv.Author = "operator"
		ackEv.Content = &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "ack"}}}
		ackEv.Actions.StateDelta = map[string]any{eventlog.EffectsAckTimeKey: time.Now().UTC().Format(time.RFC3339Nano)}
		events := []*session.Event{
			userTextEvent("fix bug"),
			callEvent(defaultAgentName, "inv-1", nil, &genai.FunctionCall{ID: "c1", Name: "record_plan"}),
			responseEvent(defaultAgentName, &genai.FunctionResponse{ID: "c1", Name: "record_plan"}),
			wire.NewGuardrailTurnTripEvent(wire.GuardrailWatchdog, "watchdog cut the turn (plan-churn)", true),
			summaryEvent("compacted summary"),
			ackEv,
		}
		v := ClassifyInterruptedTailVerdict(events)
		if v.Interrupted {
			t.Fatalf("Interrupted = true after trailing annotations following watchdog cut, want false")
		}
		if v.DeclineReason == "" {
			t.Error("DeclineReason is empty, want watchdog stand-down reason")
		}
	})
}
