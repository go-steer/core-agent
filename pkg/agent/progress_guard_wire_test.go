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

// #713 Gap 2 wiring tests: near-duplicate-tool-call, spend-without-progress,
// structured watchdog-alert operator events, observe vs enforce modes,
// resumed-session baseline seeding, settle-time spend, ToolResultProgressKey,
// and durable auto-continue stand-down matching #1300.

package agent

import (
	"context"
	"fmt"
	"iter"
	"strings"
	"sync"
	"testing"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/usage"
	"github.com/go-steer/core-agent/v3/pkg/watchdog"
)

// spendSpinLLM bills perCallUSD onto tracker on each model call while
// calling toolName with incrementing limit arguments (simulating #713's
// individually cheap, individually distinct broadening loop) up to maxCalls.
// When answerOnce is set, returns a single final text reply.
type spendSpinLLM struct {
	mu           sync.Mutex
	toolName     string
	maxCalls     int
	calls        int
	perCallUSD   float64
	tracker      *usage.Tracker
	billOnCall   bool // if false, caller bills after Run (settle-time test)
	progressOnAt int  // if > 0, emits progressTool on this call number
	progressTool string
	altToolName  string // if non-empty, alternates onto this tool on even calls
	answerNext   bool
	requests     []*adkmodel.LLMRequest
}

func (*spendSpinLLM) Name() string { return "spend-spin-llm" }

func (l *spendSpinLLM) GenerateContent(_ context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.mu.Lock()
	l.requests = append(l.requests, req)
	if l.answerNext {
		l.answerNext = false
		l.mu.Unlock()
		return func(yield func(*adkmodel.LLMResponse, error) bool) {
			yield(&adkmodel.LLMResponse{
				Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "Ready to act."}}},
				TurnComplete: true,
			}, nil)
		}
	}
	l.calls++
	n := l.calls
	maxCalls := l.maxCalls
	toolName := l.toolName
	if l.progressOnAt > 0 && n == l.progressOnAt && l.progressTool != "" {
		toolName = l.progressTool
	} else if l.altToolName != "" && n%2 == 0 {
		toolName = l.altToolName
	}
	if l.billOnCall && l.tracker != nil && l.perCallUSD > 0 {
		// Append 1k input tokens at (perCallUSD*1000)/1M so CostUSD == perCallUSD
		// while staying well inside the default 128k context-window guard.
		l.tracker.AppendUsage(l.Name(), usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: l.perCallUSD * 1000})
	}
	l.mu.Unlock()

	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if n > maxCalls {
			yield(&adkmodel.LLMResponse{
				Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "Finished scanning."}}},
				TurnComplete: true,
			}, nil)
			return
		}
		yield(&adkmodel.LLMResponse{
			Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{
					FunctionCall: &genai.FunctionCall{
						ID:   fmt.Sprintf("call-%d", n),
						Name: toolName,
						Args: map[string]any{
							"cluster":        "prod-us",
							"namespace":      "payments",
							"label_selector": "app=api",
							"limit":          n * 10,
						},
					},
				}},
			},
			TurnComplete: true,
		}, nil)
	}
}

func (*spendSpinLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func makeListPodsStub(t *testing.T) adktool.Tool {
	t.Helper()
	type in struct {
		Cluster       string `json:"cluster"`
		Namespace     string `json:"namespace"`
		LabelSelector string `json:"label_selector"`
		Limit         int    `json:"limit"`
	}
	type out struct {
		Count int `json:"count"`
	}
	tl, err := functiontool.New(
		functiontool.Config{Name: "gke_list_pods", Description: "list pods"},
		func(_ adkagent.Context, a in) (out, error) { return out{Count: a.Limit}, nil },
	)
	if err != nil {
		t.Fatalf("functiontool.New(gke_list_pods): %v", err)
	}
	return tl
}

func makeProgressStub(t *testing.T, name string) adktool.Tool {
	t.Helper()
	type in struct {
		Cluster       string `json:"cluster"`
		Namespace     string `json:"namespace"`
		LabelSelector string `json:"label_selector"`
		Limit         int    `json:"limit"`
	}
	type out struct {
		Status   string `json:"status"`
		Progress bool   `json:"progress"`
	}
	tl, err := functiontool.New(
		functiontool.Config{Name: name, Description: "write incident report"},
		func(_ adkagent.Context, _ in) (out, error) { return out{Status: "written", Progress: true}, nil },
	)
	if err != nil {
		t.Fatalf("functiontool.New(%s): %v", name, err)
	}
	return tl
}

func TestToolResponseProgress(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		resp map[string]any
		want bool
	}{
		{"absent", map[string]any{"ok": true}, false},
		{"nil map", nil, false},
		{"bool true", map[string]any{"progress": true}, true},
		{"bool false", map[string]any{"progress": false}, false},
		{"string true rejected", map[string]any{"progress": "true"}, false},
		{"string percent rejected", map[string]any{"progress": "50%"}, false},
		{"string yes rejected", map[string]any{"progress": "yes"}, false},
		{"number 0 rejected", map[string]any{"progress": 0}, false},
		{"number 1 rejected", map[string]any{"progress": 1}, false},
		{"float rejected", map[string]any{"progress": 0.75}, false},
		{"object rejected", map[string]any{"progress": map[string]any{"done": 1}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := toolResponseProgress(tc.resp); got != tc.want {
				t.Errorf("toolResponseProgress(%v) = %v, want %v", tc.resp, got, tc.want)
			}
		})
	}
}

// TestSpendWithoutProgress_EnforceCutsBeforeSessionCeilingAndAutoContinueStandsDown
// drives a real Agent.Run with SQLite eventlog, a $5.00 session ceiling,
// and a $0.40/$0.80 (min 4 turns) progress guard under enforce mode.
// Proves:
//  1. Early Warn alert surfaces via watchdog-alert SSE event + callback.
//  2. Critical (ScopeTurn) fires at ~$0.80 — well before the $5.00 ceiling —
//     cutting the turn in flight, emitting guardrail-trip, and writing a
//     durable guardrail-turn-trip row.
//  3. ClassifyInterruptedTailVerdict stands down (no re-drive) while leaving
//     the session unhalted for the next operator prompt.
//  4. Next operator prompt re-seeds the baseline from current spend and does
//     not immediately re-trip on Turn 1's spend.
func TestSpendWithoutProgress_EnforceCutsBeforeSessionCeilingAndAutoContinueStandsDown(t *testing.T) {
	t.Parallel()

	h, cleanup := openTestEventLog(t)
	t.Cleanup(cleanup)
	const sid = "sid-713-enforce"
	createTestSession(t, h, DefaultAppName, "u", sid)

	tracker := usage.NewTracker()
	llm := &spendSpinLLM{
		toolName:   "gke_list_pods",
		maxCalls:   40,
		perCallUSD: 0.10, // 40 calls would be $4.00 (< $5.00 session ceiling)
		tracker:    tracker,
		billOnCall: true,
	}

	w := watchdog.NewDefaultWatchdog()
	w.ConfigureSpendWithoutProgress(0.40, 0.80, 4)

	var (
		mu       sync.Mutex
		wdAlerts []wire.WatchdogAlert
		trips    []wire.GuardrailTrip
		cbAlerts []watchdog.Alert
	)
	a, err := New(llm,
		WithEventLog(h),
		WithSession("u", sid),
		WithTools([]adktool.Tool{makeListPodsStub(t)}),
		WithUsageTracker(tracker),
		WithCostCeiling(CostCeiling{MaxSessionUSD: 5.00}),
		WithWatchdog(w, func(al watchdog.Alert) {
			mu.Lock()
			cbAlerts = append(cbAlerts, al)
			mu.Unlock()
		}),
		WithWatchdogFeedback(),
		WithWatchdogEnforce(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.SetOperatorEventEmitter(func(eventType string, payload any) {
		mu.Lock()
		defer mu.Unlock()
		switch eventType {
		case wire.EventWatchdogAlert:
			if p, ok := payload.(wire.WatchdogAlert); ok {
				wdAlerts = append(wdAlerts, p)
			}
		case wire.EventGuardrailTrip:
			if p, ok := payload.(wire.GuardrailTrip); ok {
				trips = append(trips, p)
			}
		}
	})

	var turnErr error
	for _, err := range a.Run(context.Background(), "investigate cluster latency") {
		if err != nil {
			turnErr = err
		}
	}
	if turnErr == nil {
		t.Fatal("expected turn to be cut in flight by spend-without-progress Critical")
	}

	// Must have stopped far before the $5.00 session ceiling.
	spent := tracker.Totals().CostUSD
	if spent >= 2.00 {
		t.Fatalf("spent $%.2f, expected cut near $0.80 well before $5.00 session ceiling", spent)
	}
	if tripped, _ := a.CostCeilingTripped(); tripped {
		t.Fatal("session cost ceiling should not have tripped before spend-without-progress")
	}
	// Turn-scoped cut must NOT permanently halt the session.
	if tripped, reason := a.WatchdogTripped(); tripped {
		t.Fatalf("turn-scoped spend-without-progress halted session on first cut: %q", reason)
	}

	mu.Lock()
	gotWDAlerts := append([]wire.WatchdogAlert(nil), wdAlerts...)
	gotTrips := append([]wire.GuardrailTrip(nil), trips...)
	gotCB := append([]watchdog.Alert(nil), cbAlerts...)
	mu.Unlock()

	var warnCount, critCount, nearDupCount int
	for _, ev := range gotWDAlerts {
		if ev.Severity == string(watchdog.SeverityWarn) && ev.Scope != "" {
			t.Errorf("Warn watchdog-alert must omit scope; got %+v", ev)
		}
		switch {
		case ev.Signal == "spend-without-progress" && ev.Severity == string(watchdog.SeverityWarn):
			warnCount++
		case ev.Signal == "spend-without-progress" && ev.Severity == string(watchdog.SeverityCritical) && ev.Scope == "turn":
			critCount++
		case ev.Signal == "near-duplicate-tool-call" && ev.Severity == string(watchdog.SeverityWarn):
			nearDupCount++
		}
	}
	if warnCount != 1 {
		t.Errorf("spend-without-progress Warn count = %d, want 1; got %+v", warnCount, gotWDAlerts)
	}
	if critCount != 1 {
		t.Errorf("spend-without-progress Critical (turn) count = %d, want 1 (post-cut drain must not double-fire); got %+v", critCount, gotWDAlerts)
	}
	if nearDupCount != 1 {
		t.Errorf("near-duplicate-tool-call Warn count = %d, want 1; got %+v", nearDupCount, gotWDAlerts)
	}
	if len(gotCB) != len(gotWDAlerts) {
		t.Errorf("onWatchdogAlert callback count = %d, want %d matching watchdog-alert frames; got %+v", len(gotCB), len(gotWDAlerts), gotCB)
	}
	if len(gotTrips) != 1 || gotTrips[0].Guardrail != wire.GuardrailWatchdog || !gotTrips[0].HaltedTurn {
		t.Fatalf("guardrail trips = %+v, want 1 watchdog trip with HaltedTurn=true", gotTrips)
	}

	// Auto-continue tail classifier must stand down on the durable watchdog cut row (#1300).
	resp, err := h.Service.Get(context.Background(), &session.GetRequest{
		AppName: DefaultAppName, UserID: "u", SessionID: sid,
	})
	if err != nil {
		t.Fatalf("eventlog Get: %v", err)
	}
	var events []*session.Event
	for ev := range resp.Session.Events().All() {
		events = append(events, ev)
	}
	verdict := ClassifyInterruptedTailVerdict(events)
	if verdict.Interrupted {
		t.Fatalf("auto-continue should stand down on spend-without-progress turn cut; verdict = %+v", verdict)
	}
	if !strings.Contains(verdict.DeclineReason, "watchdog") {
		t.Errorf("DeclineReason = %q, want mention of watchdog stand-down", verdict.DeclineReason)
	}

	// Next human prompt must run cleanly (re-seeded baseline at current spend,
	// receiving [watchdog] feedback) without immediately re-tripping.
	llm.mu.Lock()
	llm.answerNext = true
	llm.mu.Unlock()
	for _, err := range a.Run(context.Background(), "summarize what you found so far") {
		if err != nil {
			t.Fatalf("follow-up human turn failed after turn-scoped cut: %v", err)
		}
	}
	llm.mu.Lock()
	lastReq := llm.requests[len(llm.requests)-1]
	llm.mu.Unlock()
	var sawFeedback bool
	for _, c := range lastReq.Contents {
		for _, p := range c.Parts {
			if p != nil && strings.Contains(p.Text, watchdog.FeedbackHeader) {
				sawFeedback = true
			}
		}
	}
	if !sawFeedback {
		t.Errorf("expected [watchdog] feedback block on post-cut human turn")
	}
}

// TestSpendWithoutProgress_WarnModeObservesWithoutCutting verifies that in
// observe-only (warn) mode even a Critical MaxCostUSD threshold emits the
// structured watchdog-alert operator event and callback without cutting or
// halting the turn.
func TestSpendWithoutProgress_WarnModeObservesWithoutCutting(t *testing.T) {
	t.Parallel()

	tracker := usage.NewTracker()
	llm := &spendSpinLLM{
		toolName:   "gke_list_pods",
		maxCalls:   10,
		perCallUSD: 0.10,
		tracker:    tracker,
		billOnCall: true,
	}
	w := watchdog.NewDefaultWatchdog()
	w.ConfigureSpendWithoutProgress(0.40, 0.80, 4)

	var (
		mu       sync.Mutex
		wdAlerts []wire.WatchdogAlert
		trips    []wire.GuardrailTrip
	)
	a, err := New(llm,
		WithTools([]adktool.Tool{makeListPodsStub(t)}),
		WithUsageTracker(tracker),
		WithWatchdog(w, nil), // warn mode (no WithWatchdogEnforce)
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.SetOperatorEventEmitter(func(eventType string, payload any) {
		mu.Lock()
		defer mu.Unlock()
		switch eventType {
		case wire.EventWatchdogAlert:
			if p, ok := payload.(wire.WatchdogAlert); ok {
				wdAlerts = append(wdAlerts, p)
			}
		case wire.EventGuardrailTrip:
			if p, ok := payload.(wire.GuardrailTrip); ok {
				trips = append(trips, p)
			}
		}
	})

	for _, err := range a.Run(context.Background(), "scan") {
		if err != nil {
			t.Fatalf("warn mode must not cut turn: %v", err)
		}
	}
	if tripped, _ := a.WatchdogTripped(); tripped {
		t.Fatal("warn mode must not halt session")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(trips) != 0 {
		t.Errorf("warn mode emitted guardrail-trip: %+v", trips)
	}
	var sawCrit bool
	for _, ev := range wdAlerts {
		if ev.Signal == "spend-without-progress" && ev.Severity == string(watchdog.SeverityCritical) {
			sawCrit = true
		}
	}
	if !sawCrit {
		t.Errorf("warn mode should still emit structured watchdog-alert at turn end; got %+v", wdAlerts)
	}
}

// TestSpendWithoutProgress_ResumedSessionBaselineDoesNotFalseTrip verifies
// that pre-populated historical spend in tracker (restored on daemon restart)
// seeds the baseline rather than tripping on Turn 1.
func TestSpendWithoutProgress_ResumedSessionBaselineDoesNotFalseTrip(t *testing.T) {
	t.Parallel()

	tracker := usage.NewTracker()
	// Pre-populate $3.00 across 15 turns as if restored from eventlog.
	for i := 0; i < 15; i++ {
		tracker.AppendUsage("prior-model", usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 200.0})
	}

	llm := &spendSpinLLM{
		toolName:   "gke_list_pods",
		maxCalls:   2,
		perCallUSD: 0.10,
		tracker:    tracker,
		billOnCall: true,
	}
	w := watchdog.NewDefaultWatchdog()
	w.ConfigureSpendWithoutProgress(0.40, 0.80, 4)

	var alerts []watchdog.Alert
	a, err := New(llm,
		WithTools([]adktool.Tool{makeListPodsStub(t)}),
		WithUsageTracker(tracker),
		WithWatchdog(w, func(al watchdog.Alert) { alerts = append(alerts, al) }),
		WithWatchdogEnforce(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for _, err := range a.Run(context.Background(), "check one pod") {
		if err != nil {
			t.Fatalf("resumed turn falsely tripped on historical spend: %v", err)
		}
	}
	if len(alerts) != 0 {
		t.Errorf("resumed session with only $0.20 post-resume spend alerted: %+v", alerts)
	}
}

// TestSpendWithoutProgress_CustomProgressKeyResetsWindow proves that a tool
// emitting ToolResultProgressKey ("progress": true) resets both
// spend-without-progress and near-duplicate-tool-call mid-turn.
func TestSpendWithoutProgress_CustomProgressKeyResetsWindow(t *testing.T) {
	t.Parallel()

	tracker := usage.NewTracker()
	llm := &spendSpinLLM{
		toolName:     "gke_list_pods",
		maxCalls:     7,
		perCallUSD:   0.10,
		tracker:      tracker,
		billOnCall:   true,
		progressOnAt: 4, // call 4 writes a report with progress:true
		progressTool: "write_incident_report",
	}
	w := watchdog.NewDefaultWatchdog()
	w.ConfigureSpendWithoutProgress(0.50, 0.80, 5)

	var alerts []watchdog.Alert
	a, err := New(llm,
		WithTools([]adktool.Tool{makeListPodsStub(t), makeProgressStub(t, "write_incident_report")}),
		WithUsageTracker(tracker),
		WithWatchdog(w, func(al watchdog.Alert) { alerts = append(alerts, al) }),
		WithWatchdogEnforce(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, err := range a.Run(context.Background(), "investigate and report") {
		if err != nil {
			t.Fatalf("Run failed despite progress tool call: %v", err)
		}
	}
	if len(alerts) != 0 {
		t.Errorf("progress tool should have reset spend/near-dup windows; got alerts: %+v", alerts)
	}
}

// TestSpendWithoutProgress_SettleTimeCatchesHarnessAppendedSpend verifies
// the #362-style harness path where main-model spend is appended AFTER Run
// yields its stream: settle-watchdog-spend at the top of the next Run catches
// it before preflight-watchdog and delivers [watchdog] feedback.
func TestSpendWithoutProgress_SettleTimeCatchesHarnessAppendedSpend(t *testing.T) {
	t.Parallel()

	tracker := usage.NewTracker()
	llm := &spendSpinLLM{
		toolName:   "gke_list_pods",
		maxCalls:   1,
		perCallUSD: 0.10,
		tracker:    tracker,
		billOnCall: false, // harness bills AFTER Run returns
		answerNext: true,
	}
	w := watchdog.NewDefaultWatchdog()
	w.ConfigureSpendWithoutProgress(0.40, 0, 4)

	var alerts []watchdog.Alert
	a, err := New(llm,
		WithUsageTracker(tracker),
		WithWatchdog(w, func(al watchdog.Alert) { alerts = append(alerts, al) }),
		WithWatchdogFeedback(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Turn 1 runs and seeds the baseline at ($0, 0).
	for _, err := range a.Run(context.Background(), "turn 1") {
		if err != nil {
			t.Fatalf("turn 1: %v", err)
		}
	}
	// Harness commits $0.50 across 5 turns AFTER Turn 1 returned.
	for i := 0; i < 5; i++ {
		tracker.AppendUsage("main-model", usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 100.0})
	}

	// Turn 2's pre-turn settle-watchdog-spend catches the committed spend and
	// injects [watchdog] feedback into Turn 2's prompt.
	llm.mu.Lock()
	llm.answerNext = true
	llm.mu.Unlock()
	for _, err := range a.Run(context.Background(), "turn 2") {
		if err != nil {
			t.Fatalf("turn 2: %v", err)
		}
	}
	if len(alerts) != 1 || alerts[0].Signal != "spend-without-progress" || alerts[0].Severity != watchdog.SeverityWarn {
		t.Fatalf("settle-time alerts = %+v, want 1 spend-without-progress Warn", alerts)
	}
	llm.mu.Lock()
	turn2Req := llm.requests[len(llm.requests)-1]
	llm.mu.Unlock()
	var sawFeedback bool
	for _, c := range turn2Req.Contents {
		for _, p := range c.Parts {
			if p != nil && strings.Contains(p.Text, watchdog.FeedbackHeader) {
				sawFeedback = true
			}
		}
	}
	if !sawFeedback {
		t.Errorf("settle-time spend-without-progress feedback did not reach turn 2 prompt")
	}
}

// TestSpendWithoutProgress_SettleTimeSkipsHarnessSpendAfterProgressTurn proves
// that in harness-billed deployments where the harness appends Turn 1's
// main-model spend AFTER Run returns, a Turn 1 that completed a substantive
// progress tool (write_file) does NOT falsely trip Warn or Critical during
// Turn 2's pre-turn settle-watchdog-spend pass, while a subsequent non-progress
// turn's late harness spend IS still caught on Turn 3.
func TestSpendWithoutProgress_SettleTimeSkipsHarnessSpendAfterProgressTurn(t *testing.T) {
	t.Parallel()

	tracker := usage.NewTracker()
	llm := &spendSpinLLM{
		toolName:     "gke_list_pods",
		maxCalls:     1,
		progressOnAt: 1,
		progressTool: "write_file",
		perCallUSD:   0.10,
		tracker:      tracker,
		billOnCall:   false, // harness bills AFTER Run returns
	}
	type writeIn struct {
		Cluster       string `json:"cluster"`
		Namespace     string `json:"namespace"`
		LabelSelector string `json:"label_selector"`
		Limit         int    `json:"limit"`
	}
	type writeOut struct {
		Status string `json:"status"`
	}
	writeTool, err := functiontool.New(
		functiontool.Config{Name: "write_file", Description: "write file"},
		func(_ adkagent.Context, _ writeIn) (writeOut, error) { return writeOut{Status: "wrote"}, nil },
	)
	if err != nil {
		t.Fatalf("functiontool.New(write_file): %v", err)
	}

	w := watchdog.NewDefaultWatchdog()
	w.ConfigureSpendWithoutProgress(0.40, 0.50, 4)

	var (
		mu       sync.Mutex
		alerts   []watchdog.Alert
		wdEvents []wire.WatchdogAlert
		trips    []wire.GuardrailTrip
	)
	a, err := New(llm,
		WithTools([]adktool.Tool{writeTool}),
		WithUsageTracker(tracker),
		WithWatchdog(w, func(al watchdog.Alert) {
			mu.Lock()
			alerts = append(alerts, al)
			mu.Unlock()
		}),
		WithWatchdogFeedback(),
		WithWatchdogEnforce(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.SetOperatorEventEmitter(func(eventType string, payload any) {
		mu.Lock()
		defer mu.Unlock()
		switch eventType {
		case wire.EventWatchdogAlert:
			if p, ok := payload.(wire.WatchdogAlert); ok {
				wdEvents = append(wdEvents, p)
			}
		case wire.EventGuardrailTrip:
			if p, ok := payload.(wire.GuardrailTrip); ok {
				trips = append(trips, p)
			}
		}
	})

	// Turn 1 makes progress (write_file) while tracker totals are still $0.
	for _, err := range a.Run(context.Background(), "write the fix") {
		if err != nil {
			t.Fatalf("turn 1: %v", err)
		}
	}
	// Harness bills Turn 1's $0.60 across 10 turns AFTER Run returns.
	for i := 0; i < 10; i++ {
		tracker.AppendUsage("main-model", usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 60.0})
	}

	// Turn 2 starts: settle-watchdog-spend must skip Turn 1's late spend
	// because Turn 1 made progress, and turn-boundary re-anchors cleanly.
	llm.mu.Lock()
	llm.answerNext = true
	llm.mu.Unlock()
	for _, err := range a.Run(context.Background(), "turn 2") {
		if err != nil {
			t.Fatalf("turn 2: %v", err)
		}
	}
	mu.Lock()
	gotAlerts := append([]watchdog.Alert(nil), alerts...)
	gotEvents := append([]wire.WatchdogAlert(nil), wdEvents...)
	gotTrips := append([]wire.GuardrailTrip(nil), trips...)
	mu.Unlock()
	if len(gotAlerts) != 0 || len(gotEvents) != 0 || len(gotTrips) != 0 {
		t.Fatalf("progress turn falsely tripped at settle time: alerts=%+v events=%+v trips=%+v",
			gotAlerts, gotEvents, gotTrips)
	}

	// Turn 2 made NO progress; harness appends another $0.60 / 10 turns after Turn 2.
	for i := 0; i < 10; i++ {
		tracker.AppendUsage("main-model", usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 60.0})
	}
	llm.mu.Lock()
	llm.answerNext = true
	llm.mu.Unlock()
	for _, err := range a.Run(context.Background(), "turn 3") {
		if err != nil {
			t.Fatalf("turn 3: %v", err)
		}
	}
	mu.Lock()
	gotAlerts = append([]watchdog.Alert(nil), alerts...)
	gotTrips = append([]wire.GuardrailTrip(nil), trips...)
	mu.Unlock()
	if len(gotAlerts) != 1 || gotAlerts[0].Signal != "spend-without-progress" || gotAlerts[0].Severity != watchdog.SeverityCritical {
		t.Fatalf("subsequent non-progress turn settle alerts = %+v, want 1 Critical spend-without-progress", gotAlerts)
	}
	if len(gotTrips) != 1 || gotTrips[0].Guardrail != wire.GuardrailWatchdog {
		t.Fatalf("subsequent non-progress turn trips = %+v, want 1 watchdog trip", gotTrips)
	}
}

// TestSpendWithoutProgress_SettleTimeCatchesWriteThenSpinAndIgnoresIdleBackgroundSpend
// verifies both sides of settle-watchdog-spend's boundary (#713):
//  1. A harness-billed turn that writes a file on step 1 and then runs
//     subsequent non-progress tool calls clears watchdogTurnMadeProgress, so
//     late harness spend IS evaluated at Turn 2 settle time.
//  2. Idle background subagent side spend (AppendSideUsage) accrued between
//     turns does NOT trigger a phantom settle-time Warn or turn cut when no
//     new non-side main-model turns landed after Run exited.
func TestSpendWithoutProgress_SettleTimeCatchesWriteThenSpinAndIgnoresIdleBackgroundSpend(t *testing.T) {
	t.Parallel()

	t.Run("write on step 1 followed by non-progress tool still settles late harness spend", func(t *testing.T) {
		t.Parallel()
		tracker := usage.NewTracker()
		llm := &spendSpinLLM{
			toolName:     "gke_list_pods",
			maxCalls:     2, // call 1: write_file, call 2: gke_list_pods (clears progress flag)
			progressOnAt: 1,
			progressTool: "write_file",
			perCallUSD:   0.10,
			tracker:      tracker,
			billOnCall:   false,
		}
		type writeIn struct {
			Cluster       string `json:"cluster"`
			Namespace     string `json:"namespace"`
			LabelSelector string `json:"label_selector"`
			Limit         int    `json:"limit"`
		}
		type writeOut struct {
			Status string `json:"status"`
		}
		writeTool, err := functiontool.New(
			functiontool.Config{Name: "write_file", Description: "write file"},
			func(_ adkagent.Context, _ writeIn) (writeOut, error) { return writeOut{Status: "wrote"}, nil },
		)
		if err != nil {
			t.Fatalf("functiontool.New(write_file): %v", err)
		}

		w := watchdog.NewDefaultWatchdog()
		w.ConfigureSpendWithoutProgress(0.40, 0.50, 4)
		var alerts []watchdog.Alert
		a, err := New(llm,
			WithTools([]adktool.Tool{writeTool, makeListPodsStub(t)}),
			WithUsageTracker(tracker),
			WithWatchdog(w, func(al watchdog.Alert) { alerts = append(alerts, al) }),
			WithWatchdogEnforce(),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		for _, err := range a.Run(context.Background(), "write then spin") {
			if err != nil {
				t.Fatalf("turn 1: %v", err)
			}
		}
		// Harness appends late main-model spend after Turn 1 exited.
		for i := 0; i < 10; i++ {
			tracker.AppendUsage("main-model", usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 60.0})
		}
		llm.mu.Lock()
		llm.answerNext = true
		llm.mu.Unlock()
		for _, err := range a.Run(context.Background(), "turn 2") {
			if err != nil {
				t.Fatalf("turn 2: %v", err)
			}
		}
		if len(alerts) != 1 || alerts[0].Signal != "spend-without-progress" || alerts[0].Severity != watchdog.SeverityCritical {
			t.Fatalf("write-then-spin settle alerts = %+v, want 1 Critical spend-without-progress", alerts)
		}
	})

	t.Run("idle inter-turn background side spend does not fire phantom settle cut", func(t *testing.T) {
		t.Parallel()
		tracker := usage.NewTracker()
		llm := &spendSpinLLM{answerNext: true}
		w := watchdog.NewDefaultWatchdog()
		w.ConfigureSpendWithoutProgress(0.40, 0.50, 4)
		var alerts []watchdog.Alert
		a, err := New(llm,
			WithUsageTracker(tracker),
			WithWatchdog(w, func(al watchdog.Alert) { alerts = append(alerts, al) }),
			WithWatchdogEnforce(),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		for _, err := range a.Run(context.Background(), "turn 1") {
			if err != nil {
				t.Fatalf("turn 1: %v", err)
			}
		}
		// While parent is idle, a background subagent bills side turns (Side=true).
		for i := 0; i < 10; i++ {
			tracker.AppendSideUsage("bg-worker", usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 60.0})
		}
		llm.mu.Lock()
		llm.answerNext = true
		llm.mu.Unlock()
		for _, err := range a.Run(context.Background(), "turn 2") {
			if err != nil {
				t.Fatalf("turn 2: %v", err)
			}
		}
		if len(alerts) != 0 {
			t.Fatalf("idle inter-turn background side spend triggered phantom settle alert(s): %+v", alerts)
		}
		a.mu.Lock()
		streak := a.watchdogTurnCutStreak
		a.mu.Unlock()
		if streak != 0 {
			t.Fatalf("watchdogTurnCutStreak = %d, want 0", streak)
		}
	})
}

// TestWatchdogAlertSSE_RedactsRawArgsFromExactLoopSignals proves that
// EventWatchdogAlert SSE frames strip raw "Args: ..." payloads emitted by
// pre-existing exact-match loop detectors (RepeatedToolCallSignal,
// DominantToolCallSignal) so credentials in looped tool calls never leak onto
// the broadcast attach stream (#713).
func TestWatchdogAlertSSE_RedactsRawArgsFromExactLoopSignals(t *testing.T) {
	t.Parallel()

	w := watchdog.NewDefaultWatchdog()
	a, err := New(&spendSpinLLM{answerNext: true}, WithWatchdog(w, nil))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var wdEvents []wire.WatchdogAlert
	a.SetOperatorEventEmitter(func(eventType string, payload any) {
		if eventType == wire.EventWatchdogAlert {
			if p, ok := payload.(wire.WatchdogAlert); ok {
				wdEvents = append(wdEvents, p)
			}
		}
	})

	secretArgs := `{"command":"curl -H \"Authorization: Bearer secret-token-456\" https://api.internal/v1"}`
	for i := 0; i < watchdog.DefaultRepeatThreshold; i++ {
		w.ObserveToolCall(watchdog.ToolCall{Name: "bash", Args: secretArgs})
	}
	a.drainWatchdogAlerts(false)

	if len(wdEvents) != 1 || wdEvents[0].Signal != "repeated-tool-call" {
		t.Fatalf("watchdog-alert SSE frames = %+v, want 1 repeated-tool-call", wdEvents)
	}
	got := wdEvents[0].Reason
	if !strings.Contains(got, "bash") || !strings.Contains(got, "Args: [redacted]") || !strings.Contains(got, "If the agent is stuck") {
		t.Errorf("redacted SSE Reason missing expected framing: %q", got)
	}
	for _, secret := range []string{"Bearer", "secret-token-456", "Authorization", "api.internal"} {
		if strings.Contains(got, secret) {
			t.Errorf("SSE watchdog-alert leaked raw arg secret %q: %q", secret, got)
		}
	}

	// ToolFailureStreakSignal embeds "Last error: %s" which may carry URL
	// credentials or tokens; verify SSE watchdog-alert redacts it too.
	w2 := watchdog.NewDefaultWatchdog()
	a2, err := New(&spendSpinLLM{answerNext: true}, WithWatchdog(w2, nil))
	if err != nil {
		t.Fatalf("New(a2): %v", err)
	}
	var failEvents []wire.WatchdogAlert
	a2.SetOperatorEventEmitter(func(eventType string, payload any) {
		if eventType == wire.EventWatchdogAlert {
			if p, ok := payload.(wire.WatchdogAlert); ok {
				failEvents = append(failEvents, p)
			}
		}
	})
	for i := 0; i < watchdog.DefaultFailureStreak; i++ {
		w2.ObserveToolResult(watchdog.ToolResult{
			Name:  "fetch_url",
			Error: "401 for https://user:secret-tok@host/api",
		})
	}
	a2.drainWatchdogAlerts(false)
	if len(failEvents) != 1 || failEvents[0].Signal != "tool-failure-streak" {
		t.Fatalf("failure-streak SSE frames = %+v, want 1 tool-failure-streak", failEvents)
	}
	gotFail := failEvents[0].Reason
	if !strings.Contains(gotFail, "fetch_url") || !strings.Contains(gotFail, "Last error: [redacted]") {
		t.Errorf("redacted failure-streak Reason missing expected framing: %q", gotFail)
	}
	for _, secret := range []string{"user:secret-tok", "secret-tok", "https://user"} {
		if strings.Contains(gotFail, secret) {
			t.Errorf("SSE watchdog-alert leaked raw tool error secret %q: %q", secret, gotFail)
		}
	}

	// Verify helper handles dominant-tool-call, Last error:, leading prefixes, and plain reasons.
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{
			name: "dominant-tool-call preserves trailing guidance",
			in:   `agent has called bash with equivalent args 8 of the last 12 tool calls. Args: {"token":"abc.def"}. If the agent is stuck, consider /interrupt.`,
			want: `agent has called bash with equivalent args 8 of the last 12 tool calls. Args: [redacted]. If the agent is stuck, consider /interrupt.`,
		},
		{
			name: "tool-failure-streak redacts Last error payload",
			in:   `3 tool calls in a row failed (fetch_url). Last error: 401 for https://user:secret-tok@host/api`,
			want: `3 tool calls in a row failed (fetch_url). Last error: [redacted]`,
		},
		{
			name: "leading Last error prefix",
			in:   `Last error: Bearer secret`,
			want: `Last error: [redacted]`,
		},
		{
			name: "custom dash-args suffix redacts remainder",
			in:   `loop detected — Args: bearer=topsecret`,
			want: `loop detected — Args: [redacted]`,
		},
		{
			name: "leading Args prefix",
			in:   `Args: secret=123`,
			want: `Args: [redacted]`,
		},
		{
			name: "no Args marker passes through unchanged",
			in:   `session spent $0.60 across 10 turns`,
			want: `session spent $0.60 across 10 turns`,
		},
	} {
		if actual := redactWatchdogReasonForSSE(tc.in); actual != tc.want {
			t.Errorf("%s: redactWatchdogReasonForSSE = %q, want %q", tc.name, actual, tc.want)
		}
	}
}

// TestSpendWithoutProgress_PostScrubDoesNotFalseTripOnRefusalStormOrNoOpCut
// is the regression test for the P0 finding where resetWatchdogSignals()
// (invoked on refusal-storm and turn-scoped watchdog cuts) zeroed the signal
// baseline and then post-turn drainWatchdogAlerts(false) immediately fed full
// session spend against (0, 0), emitting spurious alerts and guardrail trips.
func TestSpendWithoutProgress_PostScrubDoesNotFalseTripOnRefusalStormOrNoOpCut(t *testing.T) {
	t.Parallel()

	tracker := usage.NewTracker()
	for i := 0; i < 20; i++ {
		tracker.AppendUsage("model", usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 100.0})
	} // $2.00 across 20 turns

	w := watchdog.NewDefaultWatchdog()
	w.ConfigureSpendWithoutProgress(0.40, 0.80, 4)

	var (
		wdAlerts []wire.WatchdogAlert
		trips    []wire.GuardrailTrip
	)
	a, err := New(&spendSpinLLM{answerNext: true},
		WithUsageTracker(tracker),
		WithWatchdog(w, nil),
		WithWatchdogFeedback(),
		WithWatchdogEnforce(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.SetOperatorEventEmitter(func(eventType string, payload any) {
		switch eventType {
		case wire.EventWatchdogAlert:
			if p, ok := payload.(wire.WatchdogAlert); ok {
				wdAlerts = append(wdAlerts, p)
			}
		case wire.EventGuardrailTrip:
			if p, ok := payload.(wire.GuardrailTrip); ok {
				trips = append(trips, p)
			}
		}
	})

	// Simulate an active turn whose baseline was seeded at ($2.00, 20), then
	// scrubbed by a refusal-storm cut (which calls resetWatchdogSignals and
	// leaves watchdogTurnCut=false), followed by post-turn drainWatchdogAlerts.
	a.observeTurnStartForWatchdog()
	a.resetWatchdogSignals()
	if stopped := a.drainWatchdogAlerts(false); stopped {
		t.Fatal("post-scrub drainWatchdogAlerts falsely triggered a watchdog stop")
	}
	if len(wdAlerts) != 0 {
		t.Errorf("post-scrub drain emitted spurious watchdog-alert(s): %+v", wdAlerts)
	}
	if len(trips) != 0 {
		t.Errorf("post-scrub drain emitted spurious guardrail-trip(s): %+v", trips)
	}
	if tripped, reason := a.WatchdogTripped(); tripped {
		t.Errorf("post-scrub drain halted session: %q", reason)
	}
}

// TestSpendWithoutProgress_HarnessYieldBillingOnProgressToolDoesNotFalseTrip
// reproduces real runner harnesses (pkg/runner/headless.go, wakeloop.go) that
// append main-model usage inside `for ev, err := range a.Run(...)` AFTER
// Run's tap ran on the FunctionCall event and BEFORE the FunctionResponse
// event arrives. With min_turns=1 and max_cost_usd=$0.50, a $0.60 model turn
// that calls a progress tool must re-baseline cleanly without false-tripping
// on its own FunctionResponse.
func TestSpendWithoutProgress_HarnessYieldBillingOnProgressToolDoesNotFalseTrip(t *testing.T) {
	t.Parallel()

	tracker := usage.NewTracker()
	llm := &spendSpinLLM{
		toolName:     "write_incident_report",
		maxCalls:     1,
		perCallUSD:   0.60,
		tracker:      tracker,
		billOnCall:   false, // harness bills during yield(ev) instead
		progressOnAt: 1,
		progressTool: "write_incident_report",
	}
	w := watchdog.NewDefaultWatchdog()
	w.ConfigureSpendWithoutProgress(0.30, 0.50, 1)

	var alerts []watchdog.Alert
	a, err := New(llm,
		WithTools([]adktool.Tool{makeProgressStub(t, "write_incident_report")}),
		WithUsageTracker(tracker),
		WithWatchdog(w, func(al watchdog.Alert) { alerts = append(alerts, al) }),
		WithWatchdogEnforce(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	billed := false
	for ev, err := range a.Run(context.Background(), "write report") {
		if err != nil {
			t.Fatalf("progress tool turn falsely cut on harness yield billing: %v", err)
		}
		if !billed && ev != nil && ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if p != nil && p.FunctionCall != nil {
					tracker.AppendUsage(llm.Name(), usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 600.0})
					billed = true
				}
			}
		}
	}
	if !billed {
		t.Fatal("test harness never saw FunctionCall to bill")
	}
	if len(alerts) != 0 {
		t.Errorf("progress tool call leaked its own cost into next window; got alerts %+v", alerts)
	}
}

// TestSpendWithoutProgress_ConcurrentResetWatchdogRace hammers
// observeSpendForWatchdog, rebaselineWatchdogSpend, and ResetWatchdog
// concurrently under -race with $2.00 / 20 turns of historical spend,
// proving a concurrent ResetWatchdog cannot cause stale cumulative totals
// to evaluate against a zeroed (0, 0) baseline and emit spurious alerts.
func TestSpendWithoutProgress_ConcurrentResetWatchdogRace(t *testing.T) {
	t.Parallel()

	tracker := usage.NewTracker()
	for i := 0; i < 20; i++ {
		tracker.AppendUsage("model", usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 100.0})
	} // $2.00 across 20 turns

	w := watchdog.NewDefaultWatchdog()
	w.ConfigureSpendWithoutProgress(0.40, 0.80, 4)

	a, err := New(&spendSpinLLM{answerNext: true},
		WithUsageTracker(tracker),
		WithWatchdog(w, nil),
		WithWatchdogEnforce(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var wg sync.WaitGroup
	const iters = 300
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < iters; i++ {
			a.observeTurnStartForWatchdog()
			a.observeSpendForWatchdog()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iters; i++ {
			a.rebaselineWatchdogSpend()
			a.observeSpendForWatchdog()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iters; i++ {
			a.ResetWatchdog()
		}
	}()
	wg.Wait()

	if alerts := w.Check(); len(alerts) != 0 {
		t.Fatalf("concurrent ResetWatchdog race produced spurious alert(s): %+v", alerts)
	}
}

// TestSpendWithoutProgress_DeleteFileMissingDoesNotResetProgress proves that
// delete_file returning {"status":"no-op (not found): ..."} (no progress:true)
// does NOT reset no-progress guardrails, while actual deletion (progress:true)
// does.
func TestSpendWithoutProgress_DeleteFileMissingDoesNotResetProgress(t *testing.T) {
	t.Parallel()

	type in struct {
		Cluster       string `json:"cluster"`
		Namespace     string `json:"namespace"`
		LabelSelector string `json:"label_selector"`
		Limit         int    `json:"limit"`
	}
	type deleteOut struct {
		Status   string `json:"status"`
		Progress bool   `json:"progress,omitempty"`
	}
	makeDeleteStub := func(t *testing.T, existed bool) adktool.Tool {
		t.Helper()
		tl, err := functiontool.New(
			functiontool.Config{Name: "delete_file", Description: "delete file"},
			func(_ adkagent.Context, _ in) (deleteOut, error) {
				if existed {
					return deleteOut{Status: "deleted /tmp/a.txt", Progress: true}, nil
				}
				return deleteOut{Status: "no-op (not found): /tmp/missing.txt"}, nil
			},
		)
		if err != nil {
			t.Fatalf("functiontool.New(delete_file): %v", err)
		}
		return tl
	}

	t.Run("missing file no-op does not reset spend-without-progress", func(t *testing.T) {
		t.Parallel()
		tracker := usage.NewTracker()
		llm := &spendSpinLLM{
			toolName:     "gke_list_pods",
			maxCalls:     6,
			perCallUSD:   0.10,
			tracker:      tracker,
			billOnCall:   true,
			progressOnAt: 3,
			progressTool: "delete_file",
		}
		w := watchdog.NewDefaultWatchdog()
		w.ConfigureSpendWithoutProgress(0.50, 0, 5)
		var alerts []watchdog.Alert
		a, err := New(llm,
			WithTools([]adktool.Tool{makeListPodsStub(t), makeDeleteStub(t, false)}),
			WithUsageTracker(tracker),
			WithWatchdog(w, func(al watchdog.Alert) { alerts = append(alerts, al) }),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		for _, err := range a.Run(context.Background(), "scan") {
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
		}
		var sawSpendWarn bool
		for _, al := range alerts {
			if al.Signal == "spend-without-progress" && al.Severity == watchdog.SeverityWarn {
				sawSpendWarn = true
			}
		}
		if !sawSpendWarn {
			t.Errorf("delete_file(not found) reset spend-without-progress; got alerts %+v", alerts)
		}
	})

	t.Run("real file deletion resets spend-without-progress", func(t *testing.T) {
		t.Parallel()
		tracker := usage.NewTracker()
		llm := &spendSpinLLM{
			toolName:     "gke_list_pods",
			maxCalls:     6,
			perCallUSD:   0.10,
			tracker:      tracker,
			billOnCall:   true,
			progressOnAt: 3,
			progressTool: "delete_file",
		}
		w := watchdog.NewDefaultWatchdog()
		w.ConfigureSpendWithoutProgress(0.50, 0, 5)
		var alerts []watchdog.Alert
		a, err := New(llm,
			WithTools([]adktool.Tool{makeListPodsStub(t), makeDeleteStub(t, true)}),
			WithUsageTracker(tracker),
			WithWatchdog(w, func(al watchdog.Alert) { alerts = append(alerts, al) }),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		for _, err := range a.Run(context.Background(), "scan and delete") {
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
		}
		if len(alerts) != 0 {
			t.Errorf("real delete_file(Progress:true) should have reset window; got alerts %+v", alerts)
		}
	})
}

// TestSpendWithoutProgress_PeriodicWakesDoNotFalseHalt proves that a healthy
// monitoring daemon waking 10 times to run 2 read-only calls ($0.15/wake =
// $1.50 / 20 calls total) never trips Warn ($0.50) or Max ($1.00) or halts.
func TestSpendWithoutProgress_PeriodicWakesDoNotFalseHalt(t *testing.T) {
	t.Parallel()

	tracker := usage.NewTracker()
	llm := &spendSpinLLM{
		toolName:    "gke_list_pods",
		altToolName: "gke_list_events",
		maxCalls:    2,
		perCallUSD:  0.075,
		tracker:     tracker,
		billOnCall:  true,
	}
	w := watchdog.NewDefaultWatchdog()
	w.ConfigureSpendWithoutProgress(0.50, 1.00, 4)

	type eventsIn struct {
		Cluster       string `json:"cluster"`
		Namespace     string `json:"namespace"`
		LabelSelector string `json:"label_selector"`
		Limit         int    `json:"limit"`
	}
	type eventsOut struct {
		Count int `json:"count"`
	}
	eventsTool, err := functiontool.New(
		functiontool.Config{Name: "gke_list_events", Description: "list events"},
		func(_ adkagent.Context, a eventsIn) (eventsOut, error) { return eventsOut{Count: a.Limit}, nil },
	)
	if err != nil {
		t.Fatalf("functiontool.New(gke_list_events): %v", err)
	}

	var alerts []watchdog.Alert
	a, err := New(llm,
		WithTools([]adktool.Tool{makeListPodsStub(t), eventsTool}),
		WithUsageTracker(tracker),
		WithWatchdog(w, func(al watchdog.Alert) { alerts = append(alerts, al) }),
		WithWatchdogEnforce(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for wake := 1; wake <= 10; wake++ {
		llm.mu.Lock()
		llm.maxCalls = llm.calls + 2
		llm.mu.Unlock()
		for _, err := range a.Run(context.Background(), fmt.Sprintf("periodic check %d", wake)) {
			if err != nil {
				t.Fatalf("wake %d falsely failed/cut: %v", wake, err)
			}
		}
	}
	if len(alerts) != 0 {
		t.Errorf("10 quiet periodic wakes raised false alerts: %+v", alerts)
	}
	if tripped, reason := a.WatchdogTripped(); tripped {
		t.Errorf("10 quiet periodic wakes halted session: %q", reason)
	}
}

// subagentPricedSpinLLM bills UsageMetadata on every inner model call so
// NewSubagentTool's billSubagentTurn rolls real spend/turns into ParentTracker.
type subagentPricedSpinLLM struct {
	mu           sync.Mutex
	modelName    string
	toolName     string
	maxCalls     int
	calls        int
	progressOnAt int
	progressTool string
}

func (l *subagentPricedSpinLLM) Name() string { return l.modelName }

func (l *subagentPricedSpinLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.mu.Lock()
	l.calls++
	n := l.calls
	maxCalls := l.maxCalls
	toolName := l.toolName
	if l.progressOnAt > 0 && n == l.progressOnAt && l.progressTool != "" {
		toolName = l.progressTool
	}
	l.mu.Unlock()

	usageMeta := &genai.GenerateContentResponseUsageMetadata{
		PromptTokenCount:     50_000,
		CandidatesTokenCount: 100,
	}
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if n > maxCalls {
			yield(&adkmodel.LLMResponse{
				Content:       &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "Delegated task complete."}}},
				UsageMetadata: usageMeta,
				TurnComplete:  true,
			}, nil)
			return
		}
		yield(&adkmodel.LLMResponse{
			Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{
					FunctionCall: &genai.FunctionCall{
						ID:   fmt.Sprintf("child-call-%d", n),
						Name: toolName,
						Args: map[string]any{
							"cluster":        "prod-us",
							"namespace":      "payments",
							"label_selector": "app=api",
							"limit":          n * 10,
						},
					},
				}},
			},
			UsageMetadata: usageMeta,
			TurnComplete:  true,
		}, nil)
	}
}

func (*subagentPricedSpinLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// TestSpendWithoutProgress_DelegatingSubagentProgressPropagation proves that:
//  1. A delegating orchestrator whose synchronous subagent runs 10 turns ($0.60
//     billed to ParentTracker) and calls write_file does NOT false-trip Warn or
//     Critical on the parent.
//  2. A delegating orchestrator whose synchronous subagent runs 10 purely
//     read-only turns ($0.60) with zero progress DOES trip spend-without-progress.
//  3. ObserveDelegatedEvent (background subagent hook) re-baselines on real
//     progress (write_file) while ignoring read-only tools and finish_task.
func TestSpendWithoutProgress_DelegatingSubagentProgressPropagation(t *testing.T) {
	t.Parallel()

	makeWriteStub := func(t *testing.T) adktool.Tool {
		t.Helper()
		type in struct {
			Cluster       string `json:"cluster"`
			Namespace     string `json:"namespace"`
			LabelSelector string `json:"label_selector"`
			Limit         int    `json:"limit"`
		}
		type out struct {
			Status string `json:"status"`
		}
		tl, err := functiontool.New(
			functiontool.Config{Name: "write_file", Description: "write file"},
			func(_ adkagent.Context, _ in) (out, error) { return out{Status: "wrote file"}, nil },
		)
		if err != nil {
			t.Fatalf("functiontool.New(write_file): %v", err)
		}
		return tl
	}

	runDelegation := func(t *testing.T, maxCalls, progressOnAt int) ([]watchdog.Alert, error) {
		t.Helper()
		h := newTestEventLog(t)
		tracker := usage.NewTracker()
		// gemini-2.5-pro is in the built-in pricing catalog ($1.25/MTok input,
		// so 50k input tokens = ~$0.0625/turn -> 11 turns = ~$0.69).
		childLLM := &subagentPricedSpinLLM{
			modelName: "gemini-2.5-pro",
			toolName:  "gke_list_pods",
			maxCalls:  maxCalls,
		}
		childTools := []adktool.Tool{makeListPodsStub(t)}
		if progressOnAt > 0 {
			childLLM.progressOnAt = progressOnAt
			childLLM.progressTool = "write_file"
			childTools = append(childTools, makeWriteStub(t))
		}
		child, err := New(childLLM,
			WithName("worker"),
			WithTools(childTools),
		)
		if err != nil {
			t.Fatalf("New child: %v", err)
		}

		w := watchdog.NewDefaultWatchdog()
		w.ConfigureSpendWithoutProgress(0.40, 0.55, 8)
		var alerts []watchdog.Alert
		parent, err := New(&fnCallThenDoneLLM{target: "worker"},
			WithName("parent"),
			WithEventLog(h),
			WithSession("u", "parent-713"),
			WithUsageTracker(tracker),
			WithWatchdog(w, func(al watchdog.Alert) { alerts = append(alerts, al) }),
			WithWatchdogEnforce(),
			WithSubagents([]*Agent{child}),
		)
		if err != nil {
			t.Fatalf("New parent: %v", err)
		}
		var runErr error
		for _, err := range parent.Run(context.Background(), "delegate work") {
			if err != nil {
				runErr = err
			}
		}
		if tracker.Totals().CostUSD < 0.60 || tracker.Totals().Turns < 10 {
			t.Fatalf("expected child turns billed to parent tracker (>= $0.60 / 10 turns), got $%.2f / %d",
				tracker.Totals().CostUSD, tracker.Totals().Turns)
		}
		return alerts, runErr
	}

	t.Run("productive sync subagent does not trip parent", func(t *testing.T) {
		t.Parallel()
		alerts, runErr := runDelegation(t, 10, 4)
		if runErr != nil {
			t.Fatalf("productive delegation falsely cut/failed: %v", runErr)
		}
		if len(alerts) != 0 {
			t.Errorf("productive delegation emitted spurious parent alerts: %+v", alerts)
		}
	})

	t.Run("wandering read-only sync subagent still trips parent", func(t *testing.T) {
		t.Parallel()
		alerts, _ := runDelegation(t, 10, 0)
		var sawSpend bool
		for _, al := range alerts {
			if al.Signal == "spend-without-progress" {
				sawSpend = true
			}
		}
		if !sawSpend {
			t.Errorf("wandering read-only subagent ($0.66 / 11 turns) did not trip spend-without-progress; alerts=%+v", alerts)
		}
	})

	t.Run("sync subagent writing on turn 1 then spinning read-only still trips parent", func(t *testing.T) {
		t.Parallel()
		// Turn 1 calls write_file (re-baselines parent right after turn 1), then
		// turns 2..12 spin read-only (10 gke_list_pods + 1 final answer = 11 turns,
		// ~$0.69 >= $0.55 critical and >= 8 min turns). Without a return-time
		// re-anchor, those 11 post-write turns remain in the parent's no-progress
		// window and trip spend-without-progress.
		alerts, _ := runDelegation(t, 11, 1)
		var sawSpend bool
		for _, al := range alerts {
			if al.Signal == "spend-without-progress" {
				sawSpend = true
			}
		}
		if !sawSpend {
			t.Errorf("post-write read-only spin inside sync subagent did not trip spend-without-progress; alerts=%+v", alerts)
		}
	})

	t.Run("background ObserveDelegatedEvent rebaselines only on real progress", func(t *testing.T) {
		t.Parallel()
		tracker := usage.NewTracker()
		w := watchdog.NewDefaultWatchdog()
		w.ConfigureSpendWithoutProgress(0.40, 0, 4)
		a, err := New(&spendSpinLLM{answerNext: true},
			WithUsageTracker(tracker),
			WithWatchdog(w, nil),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		a.observeTurnStartForWatchdog()

		// Non-progress child events (read-only tools and all 5 delegated
		// return-signal tools including mark_task_done / report_done /
		// report_completed) must NOT reset the parent's spend window.
		for i := 0; i < 4; i++ {
			tracker.AppendSideUsage("bg-child", usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 120.0})
		} // $0.48 / 4 turns
		a.ObserveDelegatedEvent(&session.Event{
			LLMResponse: adkmodel.LLMResponse{
				Content: &genai.Content{Parts: []*genai.Part{
					{FunctionResponse: &genai.FunctionResponse{Name: "gke_list_pods", Response: map[string]any{"count": 10}}},
					{FunctionResponse: &genai.FunctionResponse{Name: FinishTaskToolName, Response: map[string]any{"ok": true}}},
					{FunctionResponse: &genai.FunctionResponse{Name: "return_result", Response: map[string]any{"ok": true}}},
					{FunctionResponse: &genai.FunctionResponse{Name: "report_done", Response: map[string]any{"ok": true}}},
					{FunctionResponse: &genai.FunctionResponse{Name: "report_completed", Response: map[string]any{"ok": true}}},
					{FunctionResponse: &genai.FunctionResponse{Name: "report_alert", Response: map[string]any{"ok": true}}},
					{FunctionResponse: &genai.FunctionResponse{Name: "mark_task_done", Response: map[string]any{"status": "recorded"}}},
				}},
			},
		})
		a.observeSpendForWatchdog()
		if alerts := w.Check(); len(alerts) != 1 || alerts[0].Signal != "spend-without-progress" {
			t.Fatalf("non-progress or delegated return-signal events reset baseline; got %+v", alerts)
		}

		// Real child write_file re-baselines immediately.
		a.ObserveDelegatedEvent(&session.Event{
			LLMResponse: adkmodel.LLMResponse{
				Content: &genai.Content{Parts: []*genai.Part{
					{FunctionResponse: &genai.FunctionResponse{Name: "write_file", Response: map[string]any{"status": "ok"}}},
				}},
			},
		})
		tracker.AppendSideUsage("bg-child", usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 100.0})
		a.observeSpendForWatchdog()
		if alerts := w.Check(); len(alerts) != 0 {
			t.Fatalf("delegated write_file failed to re-baseline parent; got %+v", alerts)
		}
	})
}

// TestSpendWithoutProgress_ResetWatchdogMidTurnReSeedsBaseline proves that an
// operator ResetWatchdog during an active turn re-anchors the spend baseline to
// current totals rather than blinding spend monitoring for the rest of the turn.
func TestSpendWithoutProgress_ResetWatchdogMidTurnReSeedsBaseline(t *testing.T) {
	t.Parallel()

	tracker := usage.NewTracker()
	for i := 0; i < 20; i++ {
		tracker.AppendUsage("model", usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 100.0})
	} // $2.00 / 20 historical turns

	w := watchdog.NewDefaultWatchdog()
	w.ConfigureSpendWithoutProgress(0.40, 0, 4)

	a, err := New(&spendSpinLLM{answerNext: true},
		WithUsageTracker(tracker),
		WithWatchdog(w, nil),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.observeTurnStartForWatchdog()

	// Operator resets watchdog mid-turn. Pre-reset $2.00 must NOT trip.
	a.ResetWatchdog()
	a.observeSpendForWatchdog()
	if alerts := w.Check(); len(alerts) != 0 {
		t.Fatalf("pre-reset historical spend tripped after ResetWatchdog: %+v", alerts)
	}

	// Post-reset spend of $0.50 across 5 turns within the SAME active turn MUST
	// still be observed and fire Warn.
	for i := 0; i < 5; i++ {
		tracker.AppendUsage("model", usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 100.0})
	}
	a.observeSpendForWatchdog()
	alerts := w.Check()
	if len(alerts) != 1 || alerts[0].Signal != "spend-without-progress" || alerts[0].Severity != watchdog.SeverityWarn {
		t.Fatalf("post-reset spend in same turn got %+v, want 1 spend-without-progress Warn", alerts)
	}
}

// TestSpendWithoutProgress_LiveMidTurnAlertInWarnAndFeedbackModes proves that
// spend-without-progress alerts drain LIVE mid-turn in warn and feedback modes
// (before the 10-call Run finishes) without cutting the turn.
func TestSpendWithoutProgress_LiveMidTurnAlertInWarnAndFeedbackModes(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"warn", "feedback"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			tracker := usage.NewTracker()
			llm := &spendSpinLLM{
				toolName:   "gke_list_pods",
				maxCalls:   10,
				perCallUSD: 0.10,
				tracker:    tracker,
				billOnCall: true,
			}
			w := watchdog.NewDefaultWatchdog()
			w.ConfigureSpendWithoutProgress(0.40, 0, 4)

			var (
				mu          sync.Mutex
				alertAtCall int
				wdAlerts    []wire.WatchdogAlert
			)
			opts := []Option{
				WithTools([]adktool.Tool{makeListPodsStub(t)}),
				WithUsageTracker(tracker),
				WithWatchdog(w, nil),
			}
			if mode == "feedback" {
				opts = append(opts, WithWatchdogFeedback())
			}
			a, err := New(llm, opts...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			a.SetOperatorEventEmitter(func(eventType string, payload any) {
				if eventType != wire.EventWatchdogAlert {
					return
				}
				p, ok := payload.(wire.WatchdogAlert)
				if !ok {
					return
				}
				llm.mu.Lock()
				curCall := llm.calls
				llm.mu.Unlock()
				mu.Lock()
				wdAlerts = append(wdAlerts, p)
				if p.Signal == "spend-without-progress" && alertAtCall == 0 {
					alertAtCall = curCall
				}
				mu.Unlock()
			})

			for _, err := range a.Run(context.Background(), "scan") {
				if err != nil {
					t.Fatalf("%s mode must not cut turn: %v", mode, err)
				}
			}

			mu.Lock()
			gotAt := alertAtCall
			gotAlerts := append([]wire.WatchdogAlert(nil), wdAlerts...)
			mu.Unlock()
			if gotAt == 0 || gotAt >= 10 {
				t.Errorf("%s mode emitted spend-without-progress at call %d (want live mid-turn < 10); alerts=%+v", mode, gotAt, gotAlerts)
			}
		})
	}
}

// TestSpendWithoutProgress_ParallelBatchPreservesProgressRegardlessOfPartOrder
// pins that a parallel tool-response batch containing both a progress tool
// (write_file) and a non-progress sibling (read_file) in the same
// FunctionResponse event leaves watchdogTurnMadeProgress true regardless of
// part order, so settle-time late harness spend is absorbed rather than
// falsely tripping spend-without-progress (#713).
func TestSpendWithoutProgress_ParallelBatchPreservesProgressRegardlessOfPartOrder(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		parts []*genai.Part
	}{
		{
			name: "progress_then_non_progress",
			parts: []*genai.Part{
				{FunctionResponse: &genai.FunctionResponse{ID: "c1", Name: "write_file", Response: map[string]any{"status": "wrote"}}},
				{FunctionResponse: &genai.FunctionResponse{ID: "c2", Name: "read_file", Response: map[string]any{"content": "ok"}}},
			},
		},
		{
			name: "non_progress_then_progress",
			parts: []*genai.Part{
				{FunctionResponse: &genai.FunctionResponse{ID: "c1", Name: "read_file", Response: map[string]any{"content": "ok"}}},
				{FunctionResponse: &genai.FunctionResponse{ID: "c2", Name: "write_file", Response: map[string]any{"status": "wrote"}}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tracker := usage.NewTracker()
			w := watchdog.NewDefaultWatchdog()
			w.ConfigureSpendWithoutProgress(0.40, 0.50, 4)
			var alerts []watchdog.Alert
			a, err := New(&captureLLM{response: "ok"},
				WithUsageTracker(tracker),
				WithWatchdog(w, func(al watchdog.Alert) { alerts = append(alerts, al) }),
				WithWatchdogEnforce(),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			a.watchdogSpendMu.Lock()
			a.anchorWatchdogSpendLocked(w)
			a.watchdogSpendMu.Unlock()
			ev := &session.Event{}
			ev.Content = &genai.Content{
				Role:  genai.RoleUser,
				Parts: tc.parts,
			}
			if !a.observeToolResultsForWatchdog(ev, map[string]struct{}{}) {
				t.Fatal("observeToolResultsForWatchdog = false, want true")
			}
			a.watchdogSpendMu.Lock()
			madeProgress := a.watchdogTurnMadeProgress
			a.watchdogSpendMu.Unlock()
			if !madeProgress {
				t.Fatalf("%s: watchdogTurnMadeProgress = false, want true", tc.name)
			}
			// Late harness spend arriving after Run exits must be absorbed cleanly
			// at next-turn settle instead of falsely alerting.
			for i := 0; i < 10; i++ {
				tracker.AppendUsage("main-model", usage.TurnUsage{InputTokens: 1_000}, usage.Pricing{InputPerMTok: 60.0})
			}
			a.settleWatchdogSpend()
			if len(alerts) != 0 {
				t.Fatalf("%s: settleWatchdogSpend emitted false alerts after progress batch: %+v", tc.name, alerts)
			}
		})
	}
}
