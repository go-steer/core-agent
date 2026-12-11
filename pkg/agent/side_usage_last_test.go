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
	"iter"
	"strings"
	"sync"
	"testing"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// #1191. Tracker.Last() stands for the conversation: the context gauge
// reads its input count, the window is looked up by its model, the
// compaction tier is classified from its model, and the #975 estimate of
// tool results appended since the parent's last call is cleared by it.
//
// An agentic_* subtask turn and a digest-summarizer call are model calls
// made mid-turn on someone else's behalf. Recorded as ordinary turns,
// each one became Last(): the gauge reported the subtask's prompt as the
// conversation's fill, the window and tier came from a cheaper model,
// and the pending tool-result estimate was thrown away — under-reporting
// fill in exactly the direction where compaction fails to fire before
// the provider rejects the request. The soak recipe sets
// agentic_wrap_llm, so this is the A1 path, not a corner.
//
// The spend still counts: both must still move Totals, which is what
// the cost ceilings read.

const (
	conversationModel = "claude-opus-5"
	conversationFill  = 90_000
	pendingToolBytes  = 40_000
)

// seedConversation lands one parent turn and a large tool result after
// it, the state a subtask or digest call interrupts.
func seedConversation(t *testing.T) *usage.Tracker {
	t.Helper()
	tr := usage.NewTracker()
	tr.AppendUsage(conversationModel, usage.TurnUsage{InputTokens: conversationFill, OutputTokens: 100}, usage.Pricing{InputPerMTok: 1, OutputPerMTok: 1})
	tr.AddPendingContextBytes(pendingToolBytes)
	return tr
}

func assertStillTheConversation(t *testing.T, tr *usage.Tracker, inputBefore int, who string) {
	t.Helper()
	last, ok := tr.Last()
	if !ok || last.Model != conversationModel || last.InputTokens != conversationFill {
		t.Errorf("after a %s call, Last() = {%s, %d in}; want the conversation's {%s, %d in}", who, last.Model, last.InputTokens, conversationModel, conversationFill)
	}
	used, estimated := tr.ContextWindowUsedEstimated()
	if !estimated || used <= conversationFill {
		t.Errorf("after a %s call the context gauge reads %d (estimated=%v); want more than %d — the tool result appended since the parent's last call was dropped from the estimate", who, used, estimated, conversationFill)
	}
	// Tokens rather than dollars, so the assertion does not depend on
	// the test model carrying a price.
	if tr.Totals().InputTokens <= inputBefore {
		t.Errorf("the %s call's usage did not reach Totals (%d input tokens before, %d after), so the cost ceilings would not see its spend", who, inputBefore, tr.Totals().InputTokens)
	}
}

func TestASubtaskTurnDoesNotStandInForTheConversation(t *testing.T) {
	t.Parallel()
	tr := seedConversation(t)
	before := tr.Totals().InputTokens
	a, err := New(&captureLLM{response: "ok", inputTokens: 500, outputTokens: 50}, WithUsageTracker(tr))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.RunSubtask(context.Background(), SubtaskSpec{Name: "s", SystemPrompt: "x", UserMessage: "y"}); err != nil {
		t.Fatal(err)
	}
	assertStillTheConversation(t, tr, before, "subtask")
}

func TestADigestCallDoesNotStandInForTheConversation(t *testing.T) {
	t.Parallel()
	tr := seedConversation(t)
	before := tr.Totals().InputTokens
	a, err := New(&captureLLM{response: "ok"}, WithUsageTracker(tr))
	if err != nil {
		t.Fatal(err)
	}
	a.chargeDigestSubagent(recordFromSidecar(t, thinkingSidecar(4_000, 120, 0)))
	assertStillTheConversation(t, tr, before, "digest")
}

// #1203. A synchronous delegated subagent (WithSubagents / NewSubagentTool)
// bills every inner model turn to opts.ParentTracker via AppendSideUsage so
// parent Totals, TotalsByModel, cost ceilings, and live totals-only
// usage-update frames see the spend while parent Last(), ContextWindowSize(),
// pending #975 tool-result bytes, and compaction threshold stay anchored on
// the parent conversation.
func TestASyncSubagentTurnDoesNotStandInForTheConversation(t *testing.T) {
	t.Parallel()
	const subModel = "claude-haiku-4-5" // 200K window vs parent's 1M
	h := newTestEventLog(t)
	tr := seedConversation(t)
	beforeIn := tr.Totals().InputTokens
	beforeCost := tr.Totals().CostUSD
	beforeUsed := tr.ContextWindowUsed()

	child, err := New(&meteredLLM{
		name:   subModel,
		script: [][]*adkmodel.LLMResponse{{usedText("child answer", 150_000, 400)}},
	}, WithName("child"), WithEventLog(h), WithSession("u", "child"))
	if err != nil {
		t.Fatalf("New child: %v", err)
	}

	compactor := NewDefaultCompactor()
	parent, err := New(
		&fnCallThenDoneLLM{target: child.AgentName()},
		WithName("parent"),
		WithEventLog(h),
		WithSession("u", "parent"),
		WithSubagents([]*Agent{child}),
		WithUsageTracker(tr),
		WithCompactor(compactor),
	)
	if err != nil {
		t.Fatalf("New parent: %v", err)
	}

	var (
		mu           sync.Mutex
		usageUpdates []wire.UsageUpdate
	)
	parent.SetOperatorEventEmitter(func(eventType string, payload any) {
		if eventType != wire.EventUsageUpdate {
			return
		}
		if u, ok := payload.(wire.UsageUpdate); ok {
			mu.Lock()
			usageUpdates = append(usageUpdates, u)
			mu.Unlock()
		}
	})

	for _, runErr := range parent.Run(context.Background(), "delegate") {
		if runErr != nil {
			t.Fatalf("parent.Run: %v", runErr)
		}
	}

	assertStillTheConversation(t, tr, beforeIn, "sync subagent")
	if got := tr.ContextWindowSize(); got != usage.ContextWindowSizeFor(conversationModel) {
		t.Errorf("ContextWindowSize() = %d, want parent's %d (not %s's %d)",
			got, usage.ContextWindowSizeFor(conversationModel), subModel, usage.ContextWindowSizeFor(subModel))
	}
	if got := tr.PendingContextBytes(); got < pendingToolBytes {
		t.Errorf("PendingContextBytes() = %d, want >= %d (#975 estimate wiped by sync subagent)", got, pendingToolBytes)
	}
	if used := tr.ContextWindowUsed(); used < beforeUsed {
		t.Errorf("ContextWindowUsed() = %d, want >= %d", used, beforeUsed)
	}
	if parent.SessionCostUSD() <= beforeCost {
		t.Errorf("SessionCostUSD() = %v, want > %v", parent.SessionCostUSD(), beforeCost)
	}
	if compactor.ShouldCompact(context.Background(), parent) {
		t.Errorf("ShouldCompact() = true after sync subagent on %s; parent fill should not inherit subagent window", subModel)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(usageUpdates) == 0 {
		t.Fatal("expected totals-only usage-update frame from sync subagent turn")
	}
	if got := usageUpdates[len(usageUpdates)-1]; got.LastTurn != nil {
		t.Errorf("sync subagent usage-update LastTurn = %+v, want nil (totals-only)", got.LastTurn)
	} else if got.TokensInTotal <= beforeIn {
		t.Errorf("sync subagent usage-update TokensInTotal = %d, want > %d", got.TokensInTotal, beforeIn)
	}
}

// TestSyncSubagentWithOwnTrackerAndParentTracker verifies that when a
// delegated subagent carries its own distinct tracker alongside ParentTracker,
// ParentTracker receives side usage (leaving parent Last() intact) while the
// subagent's own tracker records normal turns for its own fill/compaction.
func TestSyncSubagentWithOwnTrackerAndParentTracker(t *testing.T) {
	t.Parallel()
	h := newTestEventLog(t)
	parentTr := seedConversation(t)
	ownTr := usage.NewTracker()

	child, err := New(&meteredLLM{
		name:   "claude-haiku-4-5",
		script: [][]*adkmodel.LLMResponse{{usedText("child answer", 12_000, 300)}},
	}, WithName("child"), WithEventLog(h), WithSession("u", "child"), WithUsageTracker(ownTr))
	if err != nil {
		t.Fatalf("New child: %v", err)
	}
	runParentDelegating(t, child, parentTr, h)

	parentLast, ok := parentTr.Last()
	if !ok || parentLast.Model != conversationModel || parentLast.InputTokens != conversationFill {
		t.Errorf("parent Last() = (%+v, %v), want conversation turn", parentLast, ok)
	}
	if tot := parentTr.Totals(); tot.InputTokens != conversationFill+12_000 {
		t.Errorf("parent Totals().InputTokens = %d, want %d", tot.InputTokens, conversationFill+12_000)
	}

	ownLast, ok := ownTr.Last()
	if !ok || ownLast.Model != "claude-haiku-4-5" || ownLast.InputTokens != 12_000 || ownLast.Side {
		t.Errorf("own tracker Last() = (%+v, %v), want normal turn {claude-haiku-4-5, 12000, Side=false}", ownLast, ok)
	}
}

type namedFnCallThenDoneLLM struct {
	name string
	*fnCallThenDoneLLM
}

func (l namedFnCallThenDoneLLM) Name() string { return l.name }

// TestSyncSubagentPreflightSettlesSideUsageWithoutDoubleCounting pins
// preflight estimate settlement when a screened sync subagent running a
// different model from its parent bills through AppendSideUsage (#1203):
// the child's settled side turn must retire the child's preflight estimate
// rather than leaving it pending alongside the billed turn cost for the rest
// of the parent's turn.
func TestSyncSubagentPreflightSettlesSideUsageWithoutDoubleCounting(t *testing.T) {
	t.Parallel()
	const parentModel = "claude-opus-5"
	price := usage.PriceFor(pricedModel, nil)
	if price.Unpriced || price.InputPerMTok <= 0 {
		t.Skipf("%q has no builtin input price", pricedModel)
	}
	h := newTestEventLog(t)
	parentTr := usage.NewTracker()

	// Large instruction gives each child request a substantial input estimate
	// (~200K tokens ≈ 600K bytes / 3). Two child turns each billed at 150K
	// input tokens stay comfortably inside a ceiling of 2.6x one call, whereas
	// leaving turn 1's ~200K estimate unsettled alongside turn 1's billed 150K
	// cost plus turn 2's ~200K estimate (~550K total) would trip it.
	bigPrompt := strings.Repeat("x", 600_000)
	estOneCall := price.CostUSD(usage.EstimateTokensFromBytes(len(bigPrompt)), 0)
	billedOneCall := price.CostUSD(150_000, 100)
	ceiling := billedOneCall + estOneCall*1.3
	if billedOneCall+estOneCall*2 <= ceiling {
		t.Fatalf("test ceiling math did not isolate double-counting: billed=%f est=%f ceiling=%f",
			billedOneCall, estOneCall, ceiling)
	}

	childModel := &meteredLLM{
		name: pricedModel,
		script: [][]*adkmodel.LLMResponse{
			{callTool("ping", 150_000, 100)},
			{usedText("child done", 150_000, 100)},
		},
	}
	child, err := New(childModel,
		WithName("child"),
		WithInstruction(bigPrompt),
		WithEventLog(h),
		WithSession("u", "child-preflight"),
		WithTools([]tool.Tool{pingTool(t)}),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}
	parent, err := New(namedFnCallThenDoneLLM{name: parentModel, fnCallThenDoneLLM: &fnCallThenDoneLLM{target: child.AgentName()}},
		WithName("parent"),
		WithEventLog(h),
		WithSession("u", "parent-preflight"),
		WithSubagents([]*Agent{child}),
		WithUsageTracker(parentTr),
		WithCostCeiling(CostCeiling{MaxTurnUSD: ceiling}),
	)
	if err != nil {
		t.Fatalf("New parent: %v", err)
	}
	var rec terminalRecorder
	rec.attachTo(parent)

	for _, runErr := range parent.Run(context.Background(), "go") {
		if runErr != nil {
			t.Fatalf("parent.Run: %v", runErr)
		}
	}

	childModel.mu.Lock()
	calls := childModel.calls
	childModel.mu.Unlock()
	if calls != 2 {
		t.Errorf("child calls = %d, want 2 (turn 2 was likely refused by unsettled turn 1 preflight estimate)", calls)
	}
	if trips := rec.guardrailTrips(); len(trips) != 0 {
		t.Errorf("guardrail trips = %+v, want none", trips)
	}
	parent.mu.Lock()
	defer parent.mu.Unlock()
	for _, est := range parent.turnPreflightEstimates {
		if est.side {
			t.Errorf("unsettled child preflight estimate remained after parent follow-up call: %+v", est)
		}
	}
}

// TestPreflight_UnscreenedSideCallDuringParentStepDoesNotRetireChildEstimate
// pins two preflight edge cases caught during review (#1203):
//  1. While the parent's own LLM iterator is open during ADK's tool-call phase
//     (side=false in flight), an earlier unscreened side call (approver /
//     subtask / digest) on the child's model advances the side=true watermark
//     so it cannot prematurely retire a later screened child request's
//     unsettled estimate.
//  2. When a child's LLMRequest leaves req.Model empty, call.model (the
//     requesting roleSanitizingLLM's Name) is used rather than the parent's
//     a.modelName so pricing and settlement stay under the child's model.
func TestPreflight_UnscreenedSideCallDuringParentStepDoesNotRetireChildEstimate(t *testing.T) {
	t.Parallel()
	const parentModel = "claude-opus-5"
	tr := usage.NewTracker()
	parent := &Agent{
		tracker:   tr,
		modelName: parentModel,
		costCeiling: CostCeiling{
			MaxTurnUSD: 10.0,
		},
		guardrailState: guardrailState{
			preflightOwner: &preflightOwner{},
		},
	}
	parent.snapshotTurnStartCost()

	// Step 1: Parent's own LLM call is in flight (suspended inside ADK's
	// handleFunctionCalls — release has not run yet).
	parentRelease, err := parent.preflightCostCeilingRequest(preflightCall{
		req:   smallPreflightRequest(),
		model: parentModel,
		owner: parent.preflightOwner,
	})
	if err != nil {
		t.Fatalf("parent preflight: %v", err)
	}
	defer parentRelease(true)

	// Step 2: An unscreened side call (e.g. approver or subtask) runs on
	// pricedModel during handleFunctionCalls and bills via AppendSideUsage.
	tr.AppendSideUsage(pricedModel, usage.TurnUsage{InputTokens: 1_000, OutputTokens: 50}, usage.PriceFor(pricedModel, nil))

	// Step 3: Child makes a screened call with req.Model == "" (relying on
	// call.model == pricedModel). Its response produces usage, pushing an
	// unsettled estimate before AppendSideUsage commits.
	childOwner := &preflightOwner{}
	emptyModelReq := &adkmodel.LLMRequest{Contents: smallPreflightRequest().Contents}
	childRelease1, err := parent.preflightCostCeilingRequest(preflightCall{
		req:   emptyModelReq,
		model: pricedModel,
		owner: childOwner,
	})
	if err != nil {
		t.Fatalf("child preflight 1: %v", err)
	}
	childRelease1(true)

	// Step 4: A second screened child call runs preflight BEFORE child call 1's
	// AppendSideUsage lands. The earlier unscreened side turn must NOT have
	// banked credit to retire child call 1's estimate, and child call 1's
	// estimate must be filed under pricedModel (not parentModel).
	childRelease2, err := parent.preflightCostCeilingRequest(preflightCall{
		req:   emptyModelReq,
		model: pricedModel,
		owner: childOwner,
	})
	if err != nil {
		t.Fatalf("child preflight 2: %v", err)
	}
	parent.mu.Lock()
	if len(parent.turnPreflightEstimates) != 1 {
		t.Errorf("unsettled estimates = %+v, want 1 (unscreened side call prematurely retired child estimate)", parent.turnPreflightEstimates)
	} else if got := parent.turnPreflightEstimates[0]; got.model != pricedModel || !got.side {
		t.Errorf("estimate = %+v, want {model:%q, side:true}", got, pricedModel)
	}
	parent.mu.Unlock()
	childRelease2(false)

	// Step 5: Once child call 1's real AppendSideUsage lands, the next
	// preflight settles child call 1's estimate cleanly.
	tr.AppendSideUsage(pricedModel, usage.TurnUsage{InputTokens: 2_000, OutputTokens: 50}, usage.PriceFor(pricedModel, nil))
	childRelease3, err := parent.preflightCostCeilingRequest(preflightCall{
		req:   emptyModelReq,
		model: pricedModel,
		owner: childOwner,
	})
	if err != nil {
		t.Fatalf("child preflight 3: %v", err)
	}
	childRelease3(false)
	if n, usd := retainedEstimates(parent); n != 0 {
		t.Errorf("retained estimates after child AppendSideUsage = %d ($%.6f), want 0", n, usd)
	}
}

// TestPreflight_UnscreenedSideCallDuringScreenedChildRequestDoesNotRetireEstimate
// proves that an unscreened same-model side append landing WHILE a screened
// subagent request is in flight cannot consume that subagent's preflight
// estimate before its own billSubagentTurn commits (#1203):
//  1. Child request passes preflight via subagentPreflightQueue.attach.
//  2. An unrelated unscreened side call on the same model appends usage while
//     the child request is still in flight.
//  3. Child request releases with produced=true before billSubagentTurn runs.
//  4. A concurrent preflight must still count the child's unsettled estimate
//     and refuse an over-ceiling request.
//  5. Only the child's own billSubagentTurn + settleOldest() retires the
//     estimate (tested in both release-before-settle and settle-before-release
//     orderings, plus end-to-end through NewSubagentTool).
func TestPreflight_UnscreenedSideCallDuringScreenedChildRequestDoesNotRetireEstimate(t *testing.T) {
	t.Parallel()
	price := usage.PriceFor(pricedModel, nil)
	bigReq := bigPreflightRequest(400_000)
	estCost, err := estimateInputCost(bigReq, pricedModel, nil, nil, price)
	if err != nil || estCost <= 0 {
		t.Fatalf("estimateInputCost(%q) = ($%.6f, %v), want positive cost", pricedModel, estCost, err)
	}

	t.Run("enforces_ceiling_when_unscreened_append_lands_in_flight", func(t *testing.T) {
		t.Parallel()
		tr := usage.NewTracker()
		parent := &Agent{
			tracker:     tr,
			modelName:   "claude-opus-5",
			costCeiling: CostCeiling{MaxTurnUSD: 1.5 * estCost},
			guardrailState: guardrailState{
				preflightOwner: &preflightOwner{},
			},
		}
		parent.snapshotTurnStartCost()

		childOwner := &preflightOwner{}
		child := &Agent{guardrailState: guardrailState{preflightOwner: childOwner}}
		ctx := withCostPreflight(context.Background(), parent.preflightCostCeilingRequest)
		ctx, _ = child.AttachSideUsageSettler(ctx, tr)
		check := costPreflightFromContext(ctx)

		// 1. Screened child request passes preflight and is now in flight.
		rel1, err := check(preflightCall{req: bigReq, model: pricedModel, owner: childOwner})
		if err != nil {
			t.Fatalf("child preflight 1: %v", err)
		}

		// 2. While child request 1 is in flight, an unrelated unscreened side
		// call on the exact same model appends tiny usage.
		tr.AppendSideUsage(pricedModel, usage.TurnUsage{InputTokens: 1_000, OutputTokens: 50}, price)

		// 3. Child request 1 finishes GenerateContent and releases before its
		// own billSubagentTurn commits.
		rel1(true)

		// 4. Before child request 1 settles, another request runs preflight.
		// The unrelated same-model side append must NOT have retired child 1's
		// estimate, so projected spend (tiny + estCost + estCost) exceeds the
		// 1.5*estCost ceiling and is refused.
		if _, err := parent.preflightCostCeilingRequest(preflightCall{
			req:   bigReq,
			model: pricedModel,
			owner: &preflightOwner{},
		}); err == nil {
			t.Fatalf("second preflight passed despite unsettled child estimate + in-flight unscreened side append; want ceiling refusal")
		}
	})

	t.Run("explicit_settler_retires_only_own_request_both_orders", func(t *testing.T) {
		t.Parallel()
		tr := usage.NewTracker()
		parent := &Agent{
			tracker:     tr,
			modelName:   "claude-opus-5",
			costCeiling: CostCeiling{MaxTurnUSD: 10 * estCost},
			guardrailState: guardrailState{
				preflightOwner: &preflightOwner{},
			},
		}
		parent.snapshotTurnStartCost()

		childOwner := &preflightOwner{}
		child := &Agent{guardrailState: guardrailState{preflightOwner: childOwner}}
		ctx := withCostPreflight(context.Background(), parent.preflightCostCeilingRequest)
		ctx, settlers := child.AttachSideUsageSettler(ctx, tr)
		check := costPreflightFromContext(ctx)

		// Order A: release(true) before billSubagentTurn.
		relA, err := check(preflightCall{req: bigReq, model: pricedModel, owner: childOwner})
		if err != nil {
			t.Fatalf("child preflight A: %v", err)
		}
		tr.AppendSideUsage(pricedModel, usage.TurnUsage{InputTokens: 1_000, OutputTokens: 50}, price)
		relA(true)

		// Probe preflight runs settlePreflightEstimates: child A's explicit
		// estimate must survive the unrelated side append.
		probeRel, err := parent.preflightCostCeilingRequest(preflightCall{
			req:   smallPreflightRequest(),
			model: pricedModel,
			owner: &preflightOwner{},
		})
		if err != nil {
			t.Fatalf("probe preflight: %v", err)
		}
		probeRel(false)
		if n, usd := retainedEstimates(parent); n != 1 || usd <= 0 {
			t.Fatalf("after in-flight unscreened append: retained = %d ($%.6f), want 1 ($%.6f)", n, usd, estCost)
		}

		// Now child A's own billSubagentTurn atomically appends + settles.
		billSubagentTurn(tr, nil, settlers, pricedModel, usage.TurnUsage{InputTokens: 10_000, OutputTokens: 100}, price)
		if n, usd := retainedEstimates(parent); n != 0 {
			t.Fatalf("after child A billSubagentTurn: retained = %d ($%.6f), want 0", n, usd)
		}

		// Order B: billSubagentTurn inside yield BEFORE release(true)
		// (the synchronous ADK runner order).
		relB, err := check(preflightCall{req: bigReq, model: pricedModel, owner: childOwner})
		if err != nil {
			t.Fatalf("child preflight B: %v", err)
		}
		tr.AppendSideUsage(pricedModel, usage.TurnUsage{InputTokens: 1_000, OutputTokens: 50}, price)
		billSubagentTurn(tr, nil, settlers, pricedModel, usage.TurnUsage{InputTokens: 10_000, OutputTokens: 100}, price)
		parent.mu.Lock()
		reservedAfterSettle := parent.turnPreflightReservedUSD
		parent.mu.Unlock()
		if reservedAfterSettle != 0 {
			t.Fatalf("reservedUSD after early billSubagentTurn = $%.6f, want 0", reservedAfterSettle)
		}
		relB(true)
		if n, usd := retainedEstimates(parent); n != 0 {
			t.Fatalf("after late release(true): retained = %d ($%.6f), want 0", n, usd)
		}
		parent.mu.Lock()
		reservedAfterRelease := parent.turnPreflightReservedUSD
		parent.mu.Unlock()
		if reservedAfterRelease != 0 {
			t.Fatalf("reservedUSD after late release(true) = $%.6f, want 0", reservedAfterRelease)
		}
	})
}

// TestPreflight_AtomicSubagentSettlementCountsChargeExactlyOnce pins that
// billSubagentTurn's tracker append and estimate retirement execute atomically
// with respect to concurrent preflightTurnRequest snapshots, while tracker
// observers run strictly after mutex release, and that an unbilled released
// entry does not shift FIFO pairing (#1203).
func TestPreflight_AtomicSubagentSettlementCountsChargeExactlyOnce(t *testing.T) {
	t.Parallel()
	price := usage.PriceFor(pricedModel, nil)
	bigReq := bigPreflightRequest(400_000)
	estCost, err := estimateInputCost(bigReq, pricedModel, nil, nil, price)
	if err != nil || estCost <= 0 {
		t.Fatalf("estimateInputCost(%q) = ($%.6f, %v), want positive cost", pricedModel, estCost, err)
	}
	// Pick an actual turn input token count that bills to ~estCost.
	actualTokens := int(estCost / price.InputPerMTok * 1_000_000)
	if actualTokens <= 0 {
		actualTokens = 100_000
	}

	t.Run("no_undercount_when_bill_settles_before_preflight_locks", func(t *testing.T) {
		t.Parallel()
		tr := usage.NewTracker()
		parent := &Agent{
			tracker:     tr,
			modelName:   "claude-opus-5",
			costCeiling: CostCeiling{MaxTurnUSD: 1.5 * estCost},
			guardrailState: guardrailState{
				preflightOwner: &preflightOwner{},
			},
		}
		parent.snapshotTurnStartCost()

		childOwner := &preflightOwner{}
		child := &Agent{guardrailState: guardrailState{preflightOwner: childOwner}}
		ctx := withCostPreflight(context.Background(), parent.preflightCostCeilingRequest)
		ctx, settlers := child.AttachSideUsageSettler(ctx, tr)
		check := costPreflightFromContext(ctx)

		rel1, err := check(preflightCall{req: bigReq, model: pricedModel, owner: childOwner})
		if err != nil {
			t.Fatalf("child preflight 1: %v", err)
		}
		rel1(true)

		// Fire billSubagentTurn right before the second preflight acquires
		// a.mu. If the second preflight snapshotted tracker.All() before
		// a.mu, it would see neither the appended turn nor the retired
		// estimate and admit a request that exceeds 1.5*estCost.
		parent.testPreflightBeforeReserve = func() {
			parent.testPreflightBeforeReserve = nil
			billSubagentTurn(tr, nil, settlers, pricedModel, usage.TurnUsage{InputTokens: actualTokens}, price)
		}
		if _, err := parent.preflightCostCeilingRequest(preflightCall{
			req:   bigReq,
			model: pricedModel,
			owner: &preflightOwner{},
		}); err == nil {
			t.Fatal("second preflight admitted despite child charge settling mid-check; want ceiling refusal")
		}
	})

	t.Run("no_overcount_and_observer_callback_does_not_deadlock", func(t *testing.T) {
		t.Parallel()
		tr := usage.NewTracker()
		// Ceiling allows child charge (estCost) + second request (estCost) =
		// 2*estCost, but rejects double-counting child as both estimate and
		// tracker spend (3*estCost > 2.5*estCost).
		parent := &Agent{
			tracker:     tr,
			modelName:   "claude-opus-5",
			costCeiling: CostCeiling{MaxTurnUSD: 2.5 * estCost},
			guardrailState: guardrailState{
				preflightOwner: &preflightOwner{},
			},
		}
		parent.snapshotTurnStartCost()

		childOwner := &preflightOwner{}
		child := &Agent{guardrailState: guardrailState{preflightOwner: childOwner}}
		ctx := withCostPreflight(context.Background(), parent.preflightCostCeilingRequest)
		ctx, settlers := child.AttachSideUsageSettler(ctx, tr)
		check := costPreflightFromContext(ctx)

		// Re-enter parent.preflightCostCeilingRequest from SetOnSideAppend:
		// proves notify() runs after a.mu and tracker.mu are released, and
		// sees the settled state with zero double-counting. Uses a small
		// probe so it cannot legitimately overlap with the concurrent
		// bigReq goroutine's reservation to exceed 2.5*estCost.
		var callbackErr error
		callbackFired := false
		tr.SetOnSideAppend(func() {
			callbackFired = true
			rel, err := parent.preflightCostCeilingRequest(preflightCall{
				req:   smallPreflightRequest(),
				model: pricedModel,
				owner: &preflightOwner{},
			})
			if err != nil {
				callbackErr = err
				return
			}
			rel(false)
		})

		rel1, err := check(preflightCall{req: bigReq, model: pricedModel, owner: childOwner})
		if err != nil {
			t.Fatalf("child preflight 1: %v", err)
		}
		rel1(true)

		// Race a concurrent preflight against billSubagentTurn under -race.
		var wg sync.WaitGroup
		var concurrentErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, err := parent.preflightCostCeilingRequest(preflightCall{
				req:   bigReq,
				model: pricedModel,
				owner: &preflightOwner{},
			})
			if err != nil {
				concurrentErr = err
				return
			}
			rel(false)
		}()
		billSubagentTurn(tr, nil, settlers, pricedModel, usage.TurnUsage{InputTokens: actualTokens}, price)
		wg.Wait()

		if !callbackFired {
			t.Fatal("SetOnSideAppend callback did not fire")
		}
		if callbackErr != nil {
			t.Fatalf("preflight from SetOnSideAppend failed: %v", callbackErr)
		}
		if concurrentErr != nil {
			t.Fatalf("concurrent preflight falsely tripped (overcount): %v", concurrentErr)
		}
	})

	t.Run("stale_released_unbilled_entry_retires_without_leak_or_fifo_shift", func(t *testing.T) {
		t.Parallel()
		tr := usage.NewTracker()
		parent := &Agent{
			tracker:     tr,
			modelName:   "claude-opus-5",
			costCeiling: CostCeiling{MaxTurnUSD: 1.5 * estCost},
			guardrailState: guardrailState{
				preflightOwner: &preflightOwner{},
			},
		}
		parent.snapshotTurnStartCost()

		childOwner := &preflightOwner{}
		child := &Agent{guardrailState: guardrailState{preflightOwner: childOwner}}
		ctx := withCostPreflight(context.Background(), parent.preflightCostCeilingRequest)
		ctx, settlers := child.AttachSideUsageSettler(ctx, tr)
		check := costPreflightFromContext(ctx)

		// Request 1 releases with produced=true but never triggers
		// billSubagentTurn.
		rel1, err := check(preflightCall{req: bigReq, model: pricedModel, owner: childOwner})
		if err != nil {
			t.Fatalf("child preflight 1: %v", err)
		}
		rel1(true)

		// Request 2 (also estCost against a 1.5*estCost ceiling) must retire
		// Request 1's stale unbilled estimate BEFORE screening Request 2 (so
		// Request 2 is admitted rather than tripping on Request 1's phantom
		// estimate) and billSubagentTurn must settle Request 2 cleanly.
		rel2, err := check(preflightCall{req: bigReq, model: pricedModel, owner: childOwner})
		if err != nil {
			t.Fatalf("child preflight 2 tripped on stale unbilled request 1 estimate: %v", err)
		}
		rel2(true)
		billSubagentTurn(tr, nil, settlers, pricedModel, usage.TurnUsage{InputTokens: actualTokens}, price)

		if n, usd := retainedEstimates(parent); n != 0 {
			t.Fatalf("retained estimates = %d ($%.6f), want 0 (neither request 1 nor request 2 leaked)", n, usd)
		}
	})
}

type staticRespLLM struct {
	name string
	resp *adkmodel.LLMResponse
}

func (l *staticRespLLM) Name() string { return l.name }
func (l *staticRespLLM) GenerateContent(context.Context, *adkmodel.LLMRequest, bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(l.resp, nil)
	}
}

func (*staticRespLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// TestPreflight_ZeroTokenOrIncompleteResponseLeavesNoExplicitEstimate proves
// roleSanitizingLLM.screened matches usage.TurnTap.Commit: a response carrying
// zero tokens or TurnComplete=false releases with produced=false and leaves no
// phantom explicit estimate on the parent, and DiscardUnbilled cleans up any
// trailing unbilled entry when a subagent run exits (#1203).
func TestPreflight_ZeroTokenOrIncompleteResponseLeavesNoExplicitEstimate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		resp *adkmodel.LLMResponse
	}{
		{
			name: "zero_token_usage_metadata",
			resp: &adkmodel.LLMResponse{
				Content:       genai.NewContentFromText("empty", genai.RoleModel),
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 0, CandidatesTokenCount: 0},
				TurnComplete:  true,
			},
		},
		{
			name: "incomplete_non_partial_usage_metadata",
			resp: &adkmodel.LLMResponse{
				Content:       genai.NewContentFromText("partial-like", genai.RoleModel),
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 5_000, CandidatesTokenCount: 50},
				TurnComplete:  false,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := usage.NewTracker()
			parent := &Agent{
				tracker:     tr,
				modelName:   "claude-opus-5",
				costCeiling: CostCeiling{MaxTurnUSD: 10.0},
				guardrailState: guardrailState{
					preflightOwner: &preflightOwner{},
				},
			}
			parent.snapshotTurnStartCost()

			childOwner := &preflightOwner{}
			child := &Agent{guardrailState: guardrailState{preflightOwner: childOwner}}
			ctx := withCostPreflight(context.Background(), parent.preflightCostCeilingRequest)
			ctx, _ = child.AttachSideUsageSettler(ctx, tr)

			llm := newRoleSanitizingLLM(&staticRespLLM{name: pricedModel, resp: tc.resp}, "", childOwner)
			var gotResps int
			for resp, err := range llm.GenerateContent(ctx, bigPreflightRequest(400_000), false) {
				if err != nil {
					t.Fatalf("%s: GenerateContent error: %v", tc.name, err)
				}
				if resp != tc.resp {
					t.Errorf("%s: got response %+v, want %+v", tc.name, resp, tc.resp)
				}
				gotResps++
			}
			if gotResps != 1 {
				t.Fatalf("%s: got %d responses, want 1", tc.name, gotResps)
			}
			if n, usd := retainedEstimates(parent); n != 0 {
				t.Errorf("%s left %d phantom explicit estimate(s) ($%.6f), want 0", tc.name, n, usd)
			}
			parent.mu.Lock()
			reserved := parent.turnPreflightReservedUSD
			parent.mu.Unlock()
			if reserved != 0 {
				t.Errorf("%s left reserved spend $%.6f, want 0", tc.name, reserved)
			}
		})
	}

	t.Run("discard_unbilled_clears_trailing_estimate", func(t *testing.T) {
		t.Parallel()
		tr := usage.NewTracker()
		parent := &Agent{
			tracker:     tr,
			modelName:   "claude-opus-5",
			costCeiling: CostCeiling{MaxTurnUSD: 10.0},
			guardrailState: guardrailState{
				preflightOwner: &preflightOwner{},
			},
		}
		parent.snapshotTurnStartCost()
		childOwner := &preflightOwner{}
		child := &Agent{guardrailState: guardrailState{preflightOwner: childOwner}}
		ctx := withCostPreflight(context.Background(), parent.preflightCostCeilingRequest)
		ctx, settlers := child.AttachSideUsageSettler(ctx, tr)
		check := costPreflightFromContext(ctx)
		rel, err := check(preflightCall{req: bigPreflightRequest(400_000), model: pricedModel, owner: childOwner})
		if err != nil {
			t.Fatalf("preflight: %v", err)
		}
		rel(true)
		if n, _ := retainedEstimates(parent); n != 1 {
			t.Fatalf("retained before DiscardUnbilled = %d, want 1", n)
		}
		settlers.DiscardUnbilled()
		if n, usd := retainedEstimates(parent); n != 0 {
			t.Fatalf("retained after DiscardUnbilled = %d ($%.6f), want 0", n, usd)
		}
	})
}

// TestSyncSubagentNilParentTrackerFallbackSettlesSharedTrackerPreflight pins
// the documented fallback where SubagentOptions.ParentTracker is nil and Inner
// carries the delegating parent's tracker directly: billSubagentTurn records a
// normal turn via settlers.AppendUsage and atomically retires the parent's
// preflight estimate so repeated child turns never double-count (#1203).
func TestSyncSubagentNilParentTrackerFallbackSettlesSharedTrackerPreflight(t *testing.T) {
	t.Parallel()
	const parentModel = "claude-opus-5"
	price := usage.PriceFor(pricedModel, nil)
	if price.Unpriced || price.InputPerMTok <= 0 {
		t.Skipf("%q has no builtin input price", pricedModel)
	}
	h := newTestEventLog(t)
	sharedTr := usage.NewTracker()

	bigPrompt := strings.Repeat("x", 600_000)
	estOneCall := price.CostUSD(usage.EstimateTokensFromBytes(len(bigPrompt)), 0)
	billedOneCall := price.CostUSD(150_000, 100)
	ceiling := billedOneCall + estOneCall*1.3
	if billedOneCall+estOneCall*2 <= ceiling {
		t.Fatalf("test ceiling math did not isolate double-counting: billed=%f est=%f ceiling=%f",
			billedOneCall, estOneCall, ceiling)
	}

	childModel := &meteredLLM{
		name: pricedModel,
		script: [][]*adkmodel.LLMResponse{
			{callTool("ping", 150_000, 100)},
			{usedText("child done", 150_000, 100)},
		},
	}
	// Fallback configuration: Inner carries the parent's shared tracker directly,
	// and SubagentOptions.ParentTracker is left nil.
	child, err := New(childModel,
		WithName("fallback_worker"),
		WithInstruction(bigPrompt),
		WithEventLog(h),
		WithSession("u", "child-fallback-preflight"),
		WithTools([]tool.Tool{pingTool(t)}),
		WithUsageTracker(sharedTr),
	)
	if err != nil {
		t.Fatalf("New child: %v", err)
	}
	subTool, err := NewSubagentTool(SubagentOptions{
		Name:          "fallback_worker",
		Description:   "delegate",
		Inner:         child,
		ParentTracker: nil,
	})
	if err != nil {
		t.Fatalf("NewSubagentTool: %v", err)
	}
	parent, err := New(namedFnCallThenDoneLLM{name: parentModel, fnCallThenDoneLLM: &fnCallThenDoneLLM{target: "fallback_worker"}},
		WithName("parent"),
		WithEventLog(h),
		WithSession("u", "parent-fallback-preflight"),
		WithTools([]tool.Tool{subTool}),
		WithUsageTracker(sharedTr),
		WithCostCeiling(CostCeiling{MaxTurnUSD: ceiling}),
	)
	if err != nil {
		t.Fatalf("New parent: %v", err)
	}
	for _, runErr := range parent.Run(context.Background(), "delegate") {
		if runErr != nil {
			t.Fatalf("parent.Run failed (nil-ParentTracker fallback estimate leaked): %v", runErr)
		}
	}
	if n, usd := retainedEstimates(parent); n != 0 {
		t.Errorf("retainedEstimates after turn = %d ($%.6f), want 0", n, usd)
	}
	if got := sharedTr.Totals().Turns; got != 2 {
		t.Errorf("tracker turns = %d, want 2 from inner fallback", got)
	}
}
