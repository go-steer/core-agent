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
	"sync/atomic"
	"testing"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/internal/effects"
	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/approval"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	coretools "github.com/go-steer/core-agent/v3/pkg/tools"
)

func buildApprovalTestAgent(
	t *testing.T,
	llm adkmodel.LLM,
	h *eventlog.Handle,
	gate *permissions.Gate,
	mutateTool tool.Tool,
	app, user, sid string,
	extras []tool.Tool,
) (*agent.Agent, error) {
	t.Helper()
	pred := effects.NewPredicate(nil)
	eff, err := effects.NewPlugin(effects.Config{Predicate: pred})
	if err != nil {
		return nil, err
	}
	appPlugin, err := approval.NewPlugin(approval.Config{
		Policy:   approval.OnMutationRequireApproval,
		Mutating: func(name string) bool { return pred(name) == effects.ClassMutating },
		Gate:     gate,
		Workload: "autonomous-test",
	}, approval.WithPolicyResolver(approval.RuntimePolicyResolver(gate, nil)))
	if err != nil {
		return nil, err
	}
	allTools := append([]tool.Tool{mutateTool}, extras...)
	return agent.New(llm,
		agent.WithAppName(app),
		agent.WithSession(user, sid),
		agent.WithEventLog(h),
		agent.WithGate(gate),
		agent.WithTools(allTools),
		agent.WithPlugins(eff, appPlugin),
		agent.WithInstruction("test autonomous agent"),
	)
}

func newTestAutonomousMutateTool(t *testing.T, execCount *atomic.Int32) tool.Tool {
	t.Helper()
	type args struct {
		Target string `json:"target"`
	}
	tl, err := functiontool.New(functiontool.Config{
		Name:        "mutate_cluster",
		Description: "mutates a test target",
	}, func(_ adkagent.Context, a args) (map[string]any, error) {
		execCount.Add(1)
		return map[string]any{"status": "mutated", "target": a.Target}, nil
	})
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}
	return tl
}

// TestRunAutonomous_ApprovalParkTakesPrecedenceOverDoneAndPreservesResult
// verifies Thread 3: when a single turn both calls the done/return tool AND
// opens a durable approval park, the loop stops with StopReasonDeferred and
// AwaitingApproval=true (not terminal StopReasonCompleted) while preserving
// the banked return deliverable (DoneDetail + Returned=true).
func TestRunAutonomous_ApprovalParkTakesPrecedenceOverDoneAndPreservesResult(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()

	var execCount atomic.Int32
	mutateTool := newTestAutonomousMutateTool(t, &execCount)
	gate := permissions.New(permissions.Options{Mode: permissions.ModeAsk})

	llm := &stubLLM{scenarios: []scenarioFn{
		func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			return []stubResp{{
				resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{FunctionCall: &genai.FunctionCall{
								ID:   "fc-done",
								Name: DefaultReturnToolName,
								Args: map[string]any{"result": "deliverable-alpha"},
							}},
							{FunctionCall: &genai.FunctionCall{
								ID:   "fc-mut",
								Name: "mutate_cluster",
								Args: map[string]any{"target": "prod"},
							}},
						},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
				},
			}}
		},
		textTurn("awaiting approval", 1, 1),
	}}

	res, err := Run(context.Background(), func(extras []tool.Tool) (*agent.Agent, error) {
		return buildApprovalTestAgent(t, llm, h, gate, mutateTool, "app", "u", "park-and-done", extras)
	}, "finish and mutate",
		WithReturnTool(ReturnToolConfig{}),
		WithPermissionsGate(gate),
		WithDurableWriteGate(),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Reason != StopReasonDeferred {
		t.Fatalf("Reason = %q, want %q", res.Reason, StopReasonDeferred)
	}
	if !res.AwaitingApproval {
		t.Fatalf("AwaitingApproval = false, want true")
	}
	if !res.Returned || res.DoneDetail != "deliverable-alpha" {
		t.Fatalf("preserved return = (Returned=%v, DoneDetail=%q), want (true, %q)", res.Returned, res.DoneDetail, "deliverable-alpha")
	}
	if execCount.Load() != 0 {
		t.Fatalf("mutate_cluster executed %d times before approval, want 0", execCount.Load())
	}
}

// TestResumeAutonomous_DoesNotSkipOpenApprovalPark verifies Thread 4: calling
// Resume while a durable approval park is still open must NOT skip the pause
// or send a continuation prompt; once the park is answered, Resume continues
// normally and completes.
func TestResumeAutonomous_DoesNotSkipOpenApprovalPark(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, cleanup := openTestEventLog(t)
	defer cleanup()

	var execCount atomic.Int32
	mutateTool := newTestAutonomousMutateTool(t, &execCount)
	gate := permissions.New(permissions.Options{Mode: permissions.ModeAsk})

	// Phase 1: Run parks on mutate_cluster.
	llm1 := &stubLLM{scenarios: []scenarioFn{
		func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			return []stubResp{{
				resp: &adkmodel.LLMResponse{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{
								ID:   "fc-mut-1",
								Name: "mutate_cluster",
								Args: map[string]any{"target": "prod"},
							},
						}},
					},
					TurnComplete: true,
					FinishReason: genai.FinishReasonStop,
				},
			}}
		},
		textTurn("waiting for approval", 1, 1),
	}}
	res1, err := Run(ctx, func(extras []tool.Tool) (*agent.Agent, error) {
		return buildApprovalTestAgent(t, llm1, h, gate, mutateTool, "app", "u", "approval-pause-sid", extras)
	}, "mutate prod",
		WithPermissionsGate(gate),
		WithDurableWriteGate(),
	)
	if err != nil {
		t.Fatalf("phase 1 Run: %v", err)
	}
	if res1.Reason != StopReasonDeferred || !res1.AwaitingApproval {
		t.Fatalf("phase 1 result = %+v, want Reason=deferred AwaitingApproval=true", res1)
	}
	if !res1.NextWakeAt.IsZero() {
		t.Fatalf("phase 1 NextWakeAt = %v, want zero for approval pause", res1.NextWakeAt)
	}

	// Phase 2: Resume BEFORE anyone answers the park must hold the pause and
	// never construct the agent or send a continuation prompt.
	var builtWhileParked atomic.Bool
	res2, err := Resume(ctx, func(extras []tool.Tool, sid string) (*agent.Agent, error) {
		builtWhileParked.Store(true)
		return buildApprovalTestAgent(t, &stubLLM{}, h, gate, mutateTool, "app", "u", sid, extras)
	}, SessionRef{Handle: h, AppName: "app", UserID: "u", SessionID: "approval-pause-sid"})
	if err != nil {
		t.Fatalf("phase 2 Resume while parked: %v", err)
	}
	if builtWhileParked.Load() {
		t.Fatalf("Resume constructed agent and attempted continuation while approval park was still open")
	}
	if res2.Reason != StopReasonDeferred || !res2.AwaitingApproval {
		t.Fatalf("phase 2 result = %+v, want Reason=deferred AwaitingApproval=true", res2)
	}
	if res2.Turns != res1.Turns {
		t.Fatalf("phase 2 Turns = %d, want preserved %d", res2.Turns, res1.Turns)
	}

	// Phase 3: Answer the park on the session, then Resume continues cleanly.
	parks, err := h.ListParks(ctx, "app", "u", "approval-pause-sid")
	if err != nil || len(parks) != 1 || len(parks[0].Pending) != 1 {
		t.Fatalf("ListParks = %+v (err=%v), want 1 open park", parks, err)
	}
	interruptID := parks[0].Pending[0].InterruptID

	sessResp, err := h.Service.Get(ctx, &session.GetRequest{
		AppName:   "app",
		UserID:    "u",
		SessionID: "approval-pause-sid",
	})
	if err != nil {
		t.Fatalf("Get session: %v", err)
	}
	verdictEv := session.NewEvent(ctx, "inv-resolve")
	verdictEv.Author = "user"
	verdictEv.Content = &genai.Content{
		Role: genai.RoleUser,
		Parts: []*genai.Part{{
			FunctionResponse: &genai.FunctionResponse{
				ID:       interruptID,
				Name:     "adk_request_confirmation",
				Response: approval.ConfirmationResponse(approval.Verdict{Verdict: approval.OutcomeReject, Approver: "ops"}),
			},
		}},
	}
	if err := h.Service.AppendEvent(ctx, sessResp.Session, verdictEv); err != nil {
		t.Fatalf("AppendEvent verdict: %v", err)
	}

	llm3 := &stubLLM{scenarios: []scenarioFn{
		doneCallTurn("continued after park cleared"),
		textTurn("done", 1, 1),
	}}
	res3, err := Resume(ctx, func(extras []tool.Tool, sid string) (*agent.Agent, error) {
		return buildApprovalTestAgent(t, llm3, h, gate, mutateTool, "app", "u", sid, extras)
	}, SessionRef{Handle: h, AppName: "app", UserID: "u", SessionID: "approval-pause-sid"})
	if err != nil {
		t.Fatalf("phase 3 Resume after park resolved: %v", err)
	}
	if res3.Reason != StopReasonCompleted || res3.DoneDetail != "continued after park cleared" {
		t.Fatalf("phase 3 result = %+v, want completed with 'continued after park cleared'", res3)
	}
}

// TestResumeAutonomous_TimedSchedulerDeferralPreservesWakeWait verifies that
// distinguishing approval pauses from scheduler deferrals preserves timed
// wake waiting on ExitOnDeferScheduler checkpoints.
func TestResumeAutonomous_TimedSchedulerDeferralPreservesWakeWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h, cleanup := openTestEventLog(t)
	defer cleanup()

	llm1 := &stubLLM{scenarios: []scenarioFn{
		scheduleCallTurn(60, "rescan", "short cadence"),
		textTurn("scheduled", 1, 1),
	}}
	res1, err := Run(ctx,
		runBuilder(llm1, h, "app", "u", "timed-defer-sid"),
		"monitor",
		WithScheduler(coretools.ExitOnDeferScheduler()),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res1.Reason != StopReasonDeferred || res1.AwaitingApproval || res1.NextWakeAt.IsZero() {
		t.Fatalf("Run result = %+v, want Reason=deferred AwaitingApproval=false NextWakeAt!=0", res1)
	}

	latest, found, err := loadLatestCheckpoint(ctx, SessionRef{Handle: h, AppName: "app", UserID: "u", SessionID: "timed-defer-sid"})
	if err != nil || !found {
		t.Fatalf("loadLatestCheckpoint: found=%v err=%v", found, err)
	}
	if latest.AwaitingApproval || latest.NextWakeAt.IsZero() || latest.ContinuationPrompt != "rescan" {
		t.Fatalf("latest checkpoint = %+v, want AwaitingApproval=false, NextWakeAt!=0, ContinuationPrompt='rescan'", latest)
	}

	// Cancel before the wake fires to prove Resume honors NextWakeAt rather than
	// skipping straight to a continuation turn.
	shortCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	var llm2Calls atomic.Int32
	llm2 := &stubLLM{scenarios: []scenarioFn{
		func(_ context.Context, _ *adkmodel.LLMRequest) []stubResp {
			llm2Calls.Add(1)
			return []stubResp{{resp: &adkmodel.LLMResponse{Content: genai.NewContentFromText("too early", genai.RoleModel), TurnComplete: true}}}
		},
	}}
	res2, err := Resume(shortCtx,
		resumeBuilder(llm2, h, "app", "u"),
		SessionRef{Handle: h, AppName: "app", UserID: "u", SessionID: "timed-defer-sid"},
	)
	if err == nil {
		t.Fatalf("expected deadline error while honoring timed wake wait, got res=%+v", res2)
	}
	if llm2Calls.Load() != 0 {
		t.Fatalf("Resume invoked LLM %d times before NextWakeAt elapsed, want 0", llm2Calls.Load())
	}
}

func TestIntermediateCheckpointsPreserveBankedReturn(t *testing.T) {
	t.Parallel()
	res := RunResult{
		Turns:      2,
		DoneDetail: "banked finding",
		Returned:   true,
	}
	pt := checkpointFromMap(perTurnCheckpoint(res, "goal", "continue", true).toMap())
	if !pt.Returned || pt.DoneDetail != "banked finding" {
		t.Fatalf("perTurnCheckpoint lost return fields: %+v", pt)
	}
	sc := checkpointFromMap(scheduleCheckpoint(res, "goal", "continue", coretools.ScheduleEvent{
		WakeAt:     time.Now().Add(time.Minute).UTC().Truncate(time.Second),
		NextPrompt: "next",
	}, true).toMap())
	if !sc.Returned || sc.DoneDetail != "banked finding" {
		t.Fatalf("scheduleCheckpoint lost return fields: %+v", sc)
	}
}
