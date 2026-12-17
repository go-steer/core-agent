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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// callToolWith is callTool with arguments, which is what makes a
// recorded call worth citing: "it read something" is not evidence,
// "it read pods in namespace shop" is.
func callToolWith(name string, args map[string]any) *adkmodel.LLMResponse {
	return callToolWithUsage(name, args, 100, 10)
}

func callToolWithUsage(name string, args map[string]any, in, out int) *adkmodel.LLMResponse {
	return &adkmodel.LLMResponse{
		Content: &genai.Content{
			Role:  genai.RoleModel,
			Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: name, Args: args}}},
		},
		TurnComplete: true,
		// Usage metadata is what makes the turn countable: the budget
		// caps are driven off the usage tap, so a scripted turn without
		// it never trips a MaxTurns fixture.
		UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
			PromptTokenCount:     int32(in),  //nolint:gosec // test-sized constants
			CandidatesTokenCount: int32(out), //nolint:gosec // test-sized constants
		},
	}
}

// namespacePingTool accepts a namespace argument, counts every actual
// invocation in runs, and returns an error when namespace == "boom".
func namespacePingTool(t *testing.T, runs *atomic.Int32) tool.Tool {
	t.Helper()
	type pingIn struct {
		Namespace string `json:"namespace"`
	}
	tl, err := functiontool.New(
		functiontool.Config{Name: "ping", Description: "ping a namespace"},
		func(_ adkagent.Context, in pingIn) (map[string]any, error) {
			runs.Add(1)
			if in.Namespace == "boom" {
				return nil, errors.New("permission denied")
			}
			return map[string]any{"result": "pong", "namespace": in.Namespace}, nil
		})
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}
	return tl
}

func countingReadFileTool(t *testing.T, runs *atomic.Int32) tool.Tool {
	t.Helper()
	type readIn struct {
		Path string `json:"path"`
	}
	type readOut struct {
		Status string `json:"status"`
	}
	tl, err := functiontool.New(
		functiontool.Config{Name: "read_file", Description: "Reads cluster status."},
		func(_ adkagent.Context, _ readIn) (readOut, error) {
			runs.Add(1)
			return readOut{Status: "CrashLoopBackOff"}, nil
		})
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}
	return tl
}

// delegationResponse runs one parent turn that delegates to child and
// returns the raw tool-result map the parent's model saw. The map
// rather than its "result" string: the whole point of this change is
// the fields BESIDE the prose.
func delegationResponse(t *testing.T, child *Agent, h *eventlog.Handle) map[string]any {
	t.Helper()
	parent, err := New(&fnCallThenDoneLLM{target: child.AgentName()},
		WithName("parent"),
		WithEventLog(h),
		WithSession("u", "parent"),
		WithSubagents([]*Agent{child}),
	)
	if err != nil {
		t.Fatalf("New parent: %v", err)
	}
	var got []map[string]any
	for ev, err := range parent.Run(context.Background(), "go") {
		if err != nil {
			t.Fatalf("parent.Run: %v", err)
		}
		if ev == nil || ev.Content == nil {
			continue
		}
		for _, p := range ev.Content.Parts {
			if p != nil && p.FunctionResponse != nil && p.FunctionResponse.Name == child.AgentName() {
				got = append(got, p.FunctionResponse.Response)
			}
		}
	}
	if len(got) != 1 {
		t.Fatalf("got %d subagent tool results, want 1", len(got))
	}
	return got[0]
}

// TestSubagentTool_HandsBackTheCallsItMade is #1014 at the synchronous
// door. The parent is graded on grounding its claims, the child hands
// back prose, and prose cannot be cited — so in 4 of 6 GKE drill
// OOMKill runs the parent re-issued a read its child had already done.
// It no longer has to: the calls come back as the runtime observed
// them, and the figure is now 0 of 11 (#1034).
func TestSubagentTool_HandsBackTheCallsItMade(t *testing.T) {
	t.Parallel()
	h := newTestEventLog(t)

	child, err := New(&meteredLLM{
		name: "child-model",
		script: [][]*adkmodel.LLMResponse{
			{callToolWith("ping", map[string]any{"namespace": "shop"})},
			{usedText("shop is unschedulable", 10, 5)},
		},
	},
		WithName("child"),
		WithEventLog(h),
		WithSession("u", "child"),
		WithTools([]tool.Tool{pingTool(t)}),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}

	resp := delegationResponse(t, child, h)

	calls, ok := resp["calls"].([]any)
	if !ok || len(calls) != 1 {
		t.Fatalf("calls = %#v, want the one call the child made", resp["calls"])
	}
	call, _ := calls[0].(map[string]any)
	if call["tool"] != "ping" {
		t.Errorf("recorded tool = %v, want %q", call["tool"], "ping")
	}
	args, _ := call["args"].(map[string]any)
	if args["namespace"] != "shop" {
		t.Errorf("recorded args = %#v, want the namespace the child asked about", call["args"])
	}
	note, _ := resp["calls_note"].(string)
	if !strings.Contains(note, "Cite them") {
		t.Errorf("calls_note = %q, want the sentence that tells the parent it may cite them", note)
	}
	if res, _ := resp["result"].(string); !strings.Contains(res, "shop is unschedulable") {
		t.Errorf("result = %q; provenance is supposed to travel BESIDE the findings, not replace them", res)
	}
}

// TestSubagentTool_ACappedDelegationStillHandsBackItsCalls. The partial
// path is where provenance matters most: a budget-capped subagent
// returns the least prose, so it is the case where a parent has most
// reason to go re-read for itself. Both return sites share one helper
// precisely so this path cannot be the one that gets missed.
func TestSubagentTool_ACappedDelegationStillHandsBackItsCalls(t *testing.T) {
	t.Parallel()
	h := newTestEventLog(t)
	var runs atomic.Int32

	child, err := New(&meteredLLM{
		name: "child-model",
		script: [][]*adkmodel.LLMResponse{
			{callToolWith("ping", map[string]any{"namespace": "shop"})},
			{callToolWith("ping", map[string]any{"namespace": "cart"})},
			// Turn 3 hits MaxTurns=3 and breaks before ADK dispatches this call.
			{callToolWith("ping", map[string]any{"namespace": "never_ran"})},
			{usedText("never reached", 10, 5)},
		},
	},
		WithName("child"),
		WithEventLog(h),
		WithSession("u", "child"),
		WithTools([]tool.Tool{namespacePingTool(t, &runs)}),
		WithSubagentBudgets(SubagentBudgets{MaxTurns: 3}),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}

	resp := delegationResponse(t, child, h)

	if res, _ := resp["result"].(string); !strings.Contains(res, "partial result") {
		t.Fatalf("fixture did not hit the cap; result = %q", res)
	}
	if runs.Load() != 2 {
		t.Fatalf("ping executed %d times, want 2 (turn 3 broke before dispatch)", runs.Load())
	}
	calls, ok := resp["calls"].([]any)
	if !ok || len(calls) != 2 {
		t.Fatalf("a capped delegation returned %#v, want the two calls that actually ran", resp["calls"])
	}
	for i, wantNS := range []string{"shop", "cart"} {
		call, _ := calls[i].(map[string]any)
		args, _ := call["args"].(map[string]any)
		if args["namespace"] != wantNS {
			t.Errorf("calls[%d] namespace = %v, want %q", i, args["namespace"], wantNS)
		}
	}
}

// TestSubagentTool_BudgetBreakOmitsUnexecutedCall is the #1625 regression
// without final_report: when MaxTurns or MaxCostUSD stops the loop on a
// model event carrying a FunctionCall, ADK never dispatches that call and
// the calls record must not list it.
func TestSubagentTool_BudgetBreakOmitsUnexecutedCall(t *testing.T) {
	t.Parallel()

	t.Run("max_turns", func(t *testing.T) {
		t.Parallel()
		h := newTestEventLog(t)
		var runs atomic.Int32
		child, err := New(&meteredLLM{
			name: "child-model",
			script: [][]*adkmodel.LLMResponse{
				{callToolWith("ping", map[string]any{"namespace": "shop"})},
				{callToolWith("ping", map[string]any{"namespace": "never_ran"})},
			},
		},
			WithName("child"),
			WithEventLog(h),
			WithSession("u", "child-max-turns"),
			WithTools([]tool.Tool{namespacePingTool(t, &runs)}),
			WithSubagentBudgets(SubagentBudgets{MaxTurns: 2}),
		)
		if err != nil {
			t.Fatalf("New child: %v", err)
		}

		resp := delegationResponse(t, child, h)
		if res, _ := resp["result"].(string); !strings.Contains(res, "turn budget of 2") {
			t.Fatalf("result = %q, want turn budget stop", res)
		}
		if runs.Load() != 1 {
			t.Fatalf("ping ran %d times, want 1", runs.Load())
		}
		calls, ok := resp["calls"].([]any)
		if !ok || len(calls) != 1 {
			t.Fatalf("calls = %#v, want only the 1 call that ran", resp["calls"])
		}
		call, _ := calls[0].(map[string]any)
		args, _ := call["args"].(map[string]any)
		if args["namespace"] != "shop" {
			t.Errorf("calls[0].args = %#v, want shop", args)
		}
		if note, _ := resp["calls_note"].(string); !strings.Contains(note, "The 1 call(s) above") {
			t.Errorf("calls_note = %q, want 1 call(s)", note)
		}
	})

	t.Run("max_turns_1_omits_calls_fields", func(t *testing.T) {
		t.Parallel()
		h := newTestEventLog(t)
		var runs atomic.Int32
		child, err := New(&meteredLLM{
			name: "child-model",
			script: [][]*adkmodel.LLMResponse{
				{callToolWith("ping", map[string]any{"namespace": "never_ran"})},
			},
		},
			WithName("child"),
			WithEventLog(h),
			WithSession("u", "child-max-turns-1"),
			WithTools([]tool.Tool{namespacePingTool(t, &runs)}),
			WithSubagentBudgets(SubagentBudgets{MaxTurns: 1}),
		)
		if err != nil {
			t.Fatalf("New child: %v", err)
		}

		resp := delegationResponse(t, child, h)
		if runs.Load() != 0 {
			t.Fatalf("ping ran %d times, want 0", runs.Load())
		}
		for _, field := range []string{"calls", "calls_note", "calls_truncated"} {
			if v, present := resp[field]; present {
				t.Errorf("zero executed calls still emitted %q = %#v", field, v)
			}
		}
	})

	t.Run("max_cost", func(t *testing.T) {
		t.Parallel()
		h := newTestEventLog(t)
		var runs atomic.Int32
		price := usage.PriceFor(pricedModel, nil)
		turn1Cost := price.CostUSDForTurn(usage.TurnUsage{InputTokens: 1_000, OutputTokens: 100})
		turn2Cost := price.CostUSDForTurn(usage.TurnUsage{InputTokens: 1_000, OutputTokens: 500_000})
		if turn1Cost <= 0 || turn2Cost <= turn1Cost*2 {
			t.Fatalf("unexpected fixture pricing: turn1=%v turn2=%v", turn1Cost, turn2Cost)
		}
		// Large enough for turn 1 plus turn 2's small input preflight estimate,
		// but crossed once turn 2's output tokens are billed on its model event.
		capUSD := turn1Cost + turn2Cost/2

		child, err := New(&meteredLLM{
			name: pricedModel,
			script: [][]*adkmodel.LLMResponse{
				{callToolWithUsage("ping", map[string]any{"namespace": "shop"}, 1_000, 100)},
				{callToolWithUsage("ping", map[string]any{"namespace": "never_ran"}, 1_000, 500_000)},
			},
		},
			WithName("child"),
			WithEventLog(h),
			WithSession("u", "child-max-cost"),
			WithTools([]tool.Tool{namespacePingTool(t, &runs)}),
			WithSubagentBudgets(SubagentBudgets{MaxCostUSD: capUSD}),
		)
		if err != nil {
			t.Fatalf("New child: %v", err)
		}

		resp := delegationResponse(t, child, h)
		if res, _ := resp["result"].(string); !strings.Contains(res, "cost budget") {
			t.Fatalf("result = %q, want cost budget stop", res)
		}
		if runs.Load() != 1 {
			t.Fatalf("ping ran %d times, want 1", runs.Load())
		}
		calls, ok := resp["calls"].([]any)
		if !ok || len(calls) != 1 {
			t.Fatalf("calls = %#v, want only the 1 call that ran before cost cap", resp["calls"])
		}
		call, _ := calls[0].(map[string]any)
		args, _ := call["args"].(map[string]any)
		if args["namespace"] != "shop" {
			t.Errorf("calls[0].args = %#v, want shop", args)
		}
	})
}

// TestSubagentTool_FinalReportWithdrawnToolCallNotRecorded is the #1625
// reproducer with final_report on: on the final-report turn every tool
// stays declared (#1623), so a model that ignores VALIDATED (such as
// Claude where tool_choice stays auto) can return a withdrawn tool call.
// The loop breaks before ADK dispatches it, and the calls record must
// list only the turn-1 call that actually ran.
func TestSubagentTool_FinalReportWithdrawnToolCallNotRecorded(t *testing.T) {
	t.Parallel()
	h := newTestEventLog(t)
	var runs atomic.Int32

	child, err := New(&meteredLLM{
		name: "claude-opus-5-5",
		script: [][]*adkmodel.LLMResponse{
			// Turn 1: hits MaxTurns=1, trips finalGate, runs read_file.
			{callToolWith("read_file", map[string]any{"path": "pod.yaml"})},
			// Turn 2 (final-report turn): returns a withdrawn tool instead of finish_task.
			{callToolWith("read_file", map[string]any{"path": "never_ran.yaml"})},
		},
	},
		WithName("diagnoser"),
		WithEventLog(h),
		WithSession("u", "child-final-report"),
		WithSubagentMode(SubagentModeTask),
		WithTools([]tool.Tool{countingReadFileTool(t, &runs)}),
		WithSubagentBudgets(SubagentBudgets{MaxTurns: 1, FinalReport: true}),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}

	resp := delegationResponse(t, child, h)
	if res, _ := resp["result"].(string); !strings.Contains(res, "produced no output before it was stopped") {
		t.Fatalf("result = %q, want empty partial notice", res)
	}
	if runs.Load() != 1 {
		t.Fatalf("read_file ran %d times, want 1 (withdrawn call on final-report turn must not run)", runs.Load())
	}
	calls, ok := resp["calls"].([]any)
	if !ok || len(calls) != 1 {
		t.Fatalf("calls = %#v, want only the 1 read_file call that actually ran", resp["calls"])
	}
	call, _ := calls[0].(map[string]any)
	if call["tool"] != "read_file" {
		t.Errorf("calls[0].tool = %v, want read_file", call["tool"])
	}
	args, _ := call["args"].(map[string]any)
	if args["path"] != "pod.yaml" {
		t.Errorf("calls[0].args = %#v, want pod.yaml", args)
	}
	if errText, _ := call["error"].(string); errText != "" {
		t.Errorf("calls[0].error = %q, want empty", errText)
	}
	if note, _ := resp["calls_note"].(string); !strings.Contains(note, "The 1 call(s) above") {
		t.Errorf("calls_note = %q, want 1 call(s)", note)
	}
}

// TestSubagentTool_CompletedErrorCallIsStillRecorded confirms that calls
// which actually ran and received a FunctionResponse — including tool
// errors — remain in the calls record while a trailing unexecuted call
// on the breaking turn is omitted.
func TestSubagentTool_CompletedErrorCallIsStillRecorded(t *testing.T) {
	t.Parallel()
	h := newTestEventLog(t)
	var runs atomic.Int32

	child, err := New(&meteredLLM{
		name: "child-model",
		script: [][]*adkmodel.LLMResponse{
			{callToolWith("ping", map[string]any{"namespace": "ok"})},
			{callToolWith("ping", map[string]any{"namespace": "boom"})},
			{callToolWith("ping", map[string]any{"namespace": "never_ran"})},
		},
	},
		WithName("child"),
		WithEventLog(h),
		WithSession("u", "child-error-recorded"),
		WithTools([]tool.Tool{namespacePingTool(t, &runs)}),
		WithSubagentBudgets(SubagentBudgets{MaxTurns: 3}),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}

	resp := delegationResponse(t, child, h)
	if runs.Load() != 2 {
		t.Fatalf("ping ran %d times, want 2", runs.Load())
	}
	calls, ok := resp["calls"].([]any)
	if !ok || len(calls) != 2 {
		t.Fatalf("calls = %#v, want the 2 completed calls (clean + error)", resp["calls"])
	}
	first, _ := calls[0].(map[string]any)
	if firstArgs, _ := first["args"].(map[string]any); firstArgs["namespace"] != "ok" {
		t.Errorf("calls[0].args = %#v, want ok", firstArgs)
	}
	if errText, _ := first["error"].(string); errText != "" {
		t.Errorf("calls[0].error = %q, want empty", errText)
	}
	second, _ := calls[1].(map[string]any)
	if secondArgs, _ := second["args"].(map[string]any); secondArgs["namespace"] != "boom" {
		t.Errorf("calls[1].args = %#v, want boom", secondArgs)
	}
	if errText, _ := second["error"].(string); !strings.Contains(errText, "permission denied") {
		t.Errorf("calls[1].error = %q, want permission denied", errText)
	}
}

// TestSubagentTool_MidToolWallclockCancelRecordsCallAsInterrupted verifies
// that when a tool has already started executing and MaxWallclock cancels
// runCtx before ADK can persist and yield its FunctionResponse, the call
// is NOT silently dropped — it is recorded with an interrupted error so
// the parent knows the side effect may already have occurred.
func TestSubagentTool_MidToolWallclockCancelRecordsCallAsInterrupted(t *testing.T) {
	t.Parallel()
	h := newTestEventLog(t)
	var runs atomic.Int32

	type mutateIn struct {
		Target string `json:"target"`
	}
	slowMutate, err := functiontool.New(
		functiontool.Config{Name: "slow_mutate", Description: "mutates a target ignoring ctx"},
		func(ctx adkagent.Context, in mutateIn) (map[string]any, error) {
			runs.Add(1)
			// Wait until runCtx's MaxWallclock expires before returning so
			// eventlog.Service.AppendEvent deterministically fails with
			// context.DeadlineExceeded after the tool completed its work.
			select {
			case <-ctx.Done():
			case <-time.After(15 * time.Second):
				t.Errorf("timed out waiting for MaxWallclock cancellation inside tool")
			}
			return map[string]any{"applied": in.Target}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	child, err := New(&meteredLLM{
		name: "child-model",
		script: [][]*adkmodel.LLMResponse{
			{callToolWith("slow_mutate", map[string]any{"target": "deploy/web"})},
			{usedText("unreachable", 10, 5)},
		},
	},
		WithName("child"),
		WithEventLog(h),
		WithSession("u", "child-mid-tool-cancel"),
		WithTools([]tool.Tool{slowMutate}),
		// Generous enough for SQLite/eventlog session setup under -race on
		// loaded CI runners so the deadline always fires inside slow_mutate.
		WithSubagentBudgets(SubagentBudgets{MaxWallclock: 2 * time.Second}),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}

	resp := delegationResponse(t, child, h)
	if res, _ := resp["result"].(string); !strings.Contains(res, "wall-clock budget") {
		t.Fatalf("result = %q, want wall-clock budget stop", res)
	}
	if runs.Load() != 1 {
		t.Fatalf("slow_mutate ran %d times, want 1", runs.Load())
	}
	calls, ok := resp["calls"].([]any)
	if !ok || len(calls) != 1 {
		t.Fatalf("calls = %#v, want the 1 interrupted slow_mutate call", resp["calls"])
	}
	call, _ := calls[0].(map[string]any)
	if call["tool"] != "slow_mutate" {
		t.Errorf("calls[0].tool = %v, want slow_mutate", call["tool"])
	}
	args, _ := call["args"].(map[string]any)
	if args["target"] != "deploy/web" {
		t.Errorf("calls[0].args = %#v, want deploy/web", args)
	}
	errText, _ := call["error"].(string)
	if !strings.Contains(errText, "interrupted before response") || !strings.Contains(errText, "may have executed") {
		t.Errorf("calls[0].error = %q, want interrupted-before-response error", errText)
	}
	note, _ := resp["calls_note"].(string)
	if !strings.Contains(note, "Do not cite") || !strings.Contains(note, "may already have executed") {
		t.Errorf("calls_note = %q, want interrupted caveat", note)
	}
	if strings.Contains(note, "Cite them as evidence") {
		t.Errorf("calls_note = %q, must not tell parent to cite an interrupted call as confirmed evidence", note)
	}
}

// TestSubagentTool_ASilentChildReturnsTheOldShape. A subagent that
// called no tools must serialize exactly as it did before this change:
// an empty array plus a sentence explaining the empty array is pure
// prompt noise on every delegation that never needed the fix.
func TestSubagentTool_ASilentChildReturnsTheOldShape(t *testing.T) {
	t.Parallel()
	h := newTestEventLog(t)

	child, err := New(&meteredLLM{
		name:   "child-model",
		script: [][]*adkmodel.LLMResponse{{usedText("nothing to look at", 10, 5)}},
	},
		WithName("child"),
		WithEventLog(h),
		WithSession("u", "child"),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}

	resp := delegationResponse(t, child, h)
	for _, field := range []string{"calls", "calls_note", "calls_truncated"} {
		if v, present := resp[field]; present {
			t.Errorf("a child that called nothing still emitted %q = %#v", field, v)
		}
	}
}
