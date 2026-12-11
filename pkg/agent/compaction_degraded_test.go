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

// #974: compaction used to lose both of its dependencies silently — the
// context-window number and the model it summarizes with. These pin the
// two fallbacks and, as much as the fallbacks themselves, the fact that
// each one says out loud that it happened.

package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"

	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/models"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// ---------------------------------------------------------------
// Defect 1 — the window is unknown
// ---------------------------------------------------------------

// The assumption is worthless if nobody is told about it: an operator
// whose session is compacting at a guessed threshold needs to know so
// they can pin a catalogued model instead. Fails on pre-#974 code, which
// wrote nothing anywhere.
func TestUnknownContextWindow_AnnouncesItselfOnTheEventLog(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-974-window")

	tr := usage.NewTracker()
	tr.Append("some-future-llm-7b", 999_999, 100, usage.Pricing{})
	a, err := New(&captureLLM{response: "unused"},
		WithEventLog(h),
		WithSession("u", "s-974-window"),
		WithUsageTracker(tr),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if !a.compactor.ShouldCompact(context.Background(), a) {
		t.Fatalf("ShouldCompact = false on an unknown model far past the assumed window")
	}

	op, detail := findContextReductionDegradedRow(t, a)
	if op != wire.ContextReductionWindowUnknown {
		t.Errorf("degraded row operation = %q, want %q", op, wire.ContextReductionWindowUnknown)
	}
	// The two facts an operator needs to act: which model, and what we
	// guessed. "Compaction is degraded" on its own is not actionable.
	if !strings.Contains(detail, "some-future-llm-7b") {
		t.Errorf("detail = %q, want the model id that is missing from the table", detail)
	}
	if !strings.Contains(detail, "128000") {
		t.Errorf("detail = %q, want the assumed window size", detail)
	}
}

// A state, announced once. The post-turn hook calls ShouldCompact on
// every single turn, so a row per call would put thousands of identical
// rows in an overnight run's event log and bury the ones that matter.
func TestUnknownContextWindow_AnnouncedOncePerSession(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-974-once")

	tr := usage.NewTracker()
	tr.Append("some-future-llm-7b", 999_999, 100, usage.Pricing{})
	a, err := New(&captureLLM{response: "unused"},
		WithEventLog(h),
		WithSession("u", "s-974-once"),
		WithUsageTracker(tr),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for range 5 {
		a.compactor.ShouldCompact(context.Background(), a)
	}
	if got := countContextReductionDegradedRows(t, a); got != 1 {
		t.Errorf("degraded rows after 5 threshold checks = %d, want 1", got)
	}
}

// A model the table DOES know must stay on its real window. The
// assumption is a fallback, not a replacement — if it fired for
// catalogued models it would drag every 1M-window session down to
// compacting at 109K.
func TestKnownContextWindow_IsNotDegraded(t *testing.T) {
	t.Parallel()
	tr := usage.NewTracker()
	tr.Append("gemini-3.5-flash", 200_000, 100, usage.Pricing{})
	a := &Agent{tracker: tr}

	want := usage.ContextWindowSizeFor("gemini-3.5-flash")
	size, known := a.compactionWindowSize()
	if !known || size != want {
		t.Errorf("compactionWindowSize() = (%d, %v), want (%d, true)", size, known, want)
	}
	if a.warnedUnknownWindow {
		t.Errorf("a catalogued model announced a degraded context window")
	}
	// 200K of ~1M is 20%, under the mid-tier 0.65 trigger. Against the
	// assumed 128K window it would be 156% and would fire — which is
	// the regression this guards.
	if NewDefaultCompactor().ShouldCompact(context.Background(), a) {
		t.Errorf("ShouldCompact = true at 20%% of a known 1M window")
	}
}

// ---------------------------------------------------------------
// Defect 2 — the summarizer is the thing that is broken
// ---------------------------------------------------------------

// The headline: a summarizer that keeps failing must not leave history
// growing behind a 32-turn backoff. Fails on pre-#974 code, where the
// only outcome of repeated failure was a longer wait.
func TestPersistentSummarizerFailure_FallsBackToMechanicalTruncation(t *testing.T) {
	t.Parallel()
	llm := &captureLLM{response: "unused", err: errors.New("Error 429, Status: RESOURCE_EXHAUSTED")}
	a, err := New(llm, WithCompactor(NewDefaultCompactor()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "investigate the OOMKill in prod")
	plantEvent(t, a, genai.RoleModel, "checking the pod now")

	// Two consecutive failures, which is MechanicalCompactionAfterFailures.
	// The backoff parks the second attempt, so drive enough turns to get
	// past it.
	for range 4 {
		a.mu.Lock()
		a.compactionPending = true
		a.mu.Unlock()
		a.runPendingCompaction(context.Background())
	}

	boundary := latestBoundaryEvent(t, a)
	if boundary == nil {
		t.Fatal("no compaction boundary was written; history is still unbounded after a dead summarizer")
	}
	if boundary.CustomMetadata[MechanicalCompactionKey] != true {
		t.Errorf("boundary metadata = %v, want it marked mechanical", boundary.CustomMetadata)
	}
	text := boundaryText(boundary)
	if !strings.Contains(text, "MECHANICALLY") {
		t.Errorf("boundary text does not tell the model it is reading a truncation:\n%s", text)
	}
	if !strings.Contains(text, "investigate the OOMKill in prod") {
		t.Errorf("boundary text dropped the recent conversation it was supposed to carry:\n%s", text)
	}
}

// One failure is not enough. A transient that the next attempt clears
// should not cost a whole compaction window its handover summary —
// mechanical truncation is strictly worse than summarization and is only
// the right answer once summarization has stopped being available.
func TestSingleSummarizerFailure_DoesNotTruncateMechanically(t *testing.T) {
	t.Parallel()
	llm := &captureLLM{response: "unused", err: errors.New("transient")}
	a, err := New(llm, WithCompactor(NewDefaultCompactor()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "one turn of history")

	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(context.Background())

	if ev := latestBoundaryEvent(t, a); ev != nil {
		t.Errorf("a single failure truncated mechanically; want the backoff to get a second chance first")
	}
}

// Clearing the cooldown is load-bearing and easy to lose. The whole
// point of bounding the context was to stop waiting; leaving a 4-turn
// cooldown armed would skip the NEXT compaction too, mechanical or not.
func TestMechanicalFallback_ClearsTheCooldownButNotTheFailureCount(t *testing.T) {
	t.Parallel()
	llm := &captureLLM{response: "unused", err: errors.New("summarizer down")}
	a, err := New(llm, WithCompactor(NewDefaultCompactor()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history")

	for range 4 {
		a.mu.Lock()
		a.compactionPending = true
		a.mu.Unlock()
		a.runPendingCompaction(context.Background())
	}

	a.mu.Lock()
	cooldown, failures := a.compactionCooldown, a.compactionFailures
	a.mu.Unlock()
	if cooldown != 0 {
		t.Errorf("cooldown after a mechanical fallback = %d, want 0", cooldown)
	}
	// Kept, so the next over-threshold event escalates after one
	// summarizer attempt rather than serving another backoff. That one
	// attempt is the recovery probe.
	if failures < MechanicalCompactionAfterFailures {
		t.Errorf("consecutive-failure count = %d, want it kept at >= %d", failures, MechanicalCompactionAfterFailures)
	}
}

// Degrading in silence is the #974 complaint restated, so the mechanical
// path has to reach an attached operator the same way the failure does.
func TestMechanicalFallback_AnnouncesItselfOnTheEventLog(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-974-mechanical")

	llm := &captureLLM{response: "unused", err: errors.New("Error 429, Status: RESOURCE_EXHAUSTED")}
	a, err := New(llm,
		WithEventLog(h),
		WithSession("u", "s-974-mechanical"),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history over the threshold")

	for range 4 {
		a.mu.Lock()
		a.compactionPending = true
		a.mu.Unlock()
		a.runPendingCompaction(context.Background())
	}

	op, detail := findContextReductionDegradedRow(t, a)
	if op != wire.ContextReductionMechanical {
		t.Errorf("degraded row operation = %q, want %q", op, wire.ContextReductionMechanical)
	}
	if !strings.Contains(detail, "RESOURCE_EXHAUSTED") {
		t.Errorf("detail = %q, want the summarizer failure that caused it", detail)
	}
}

// ---------------------------------------------------------------
// The digest itself
// ---------------------------------------------------------------

// What survives is chosen by what a resuming turn cannot rebuild. A
// model can re-read a file; it cannot know that it already did. So the
// call ledger stays and the results go — which is also where the tokens
// are, and is the only reason the artifact is bounded at all.
func TestMechanicalSummary_KeepsTheCallLedgerAndDropsTheResults(t *testing.T) {
	t.Parallel()
	history := []*genai.Content{
		{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "why is the pod restarting"}}},
		{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
			Name: "kubectl_get", Args: map[string]any{"resource": "pod/api-7d9", "namespace": "prod"},
		}}}},
		{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{
			Name: "kubectl_get", Response: map[string]any{"output": "ENORMOUS-YAML-BLOB"},
		}}}},
	}
	got := mechanicalSummary(history)

	if !strings.Contains(got, "kubectl_get(namespace=prod, resource=pod/api-7d9)") {
		t.Errorf("digest lost the call ledger:\n%s", got)
	}
	if strings.Contains(got, "ENORMOUS-YAML-BLOB") {
		t.Errorf("digest carried a tool RESULT forward; that is the payload it exists to drop:\n%s", got)
	}
	if !strings.Contains(got, "why is the pod restarting") {
		t.Errorf("digest lost the conversation:\n%s", got)
	}
}

// Deterministic by construction, which is what makes the fallback
// testable — and a fallback nobody can test is one nobody finds out is
// broken until the night it is needed. Go randomizes map iteration, so
// unsorted args would make this flaky rather than wrong, which is worse.
func TestMechanicalSummary_IsDeterministic(t *testing.T) {
	t.Parallel()
	history := []*genai.Content{
		{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
			Name: "read_file",
			Args: map[string]any{"a": 1, "b": 2, "c": 3, "d": 4, "e": 5, "f": 6, "g": 7, "h": 8},
		}}}},
	}
	first := mechanicalSummary(history)
	for range 20 {
		if got := mechanicalSummary(history); got != first {
			t.Fatalf("mechanicalSummary is not deterministic:\n%q\nvs\n%q", first, got)
		}
	}
}

// Bounded output is the entire product here. A truncation that grows
// with the history it truncates has done nothing.
func TestMechanicalSummary_IsBounded(t *testing.T) {
	t.Parallel()
	var history []*genai.Content
	for i := range 500 {
		history = append(history,
			&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{
				{Text: strings.Repeat("x", 2000)},
			}},
			&genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
				{FunctionCall: &genai.FunctionCall{Name: "read_file", Args: map[string]any{
					"path": strings.Repeat("p", 500), "i": i,
				}}},
			}},
		)
	}
	got := mechanicalSummary(history)
	// Generous ceiling: the header, the capped ledger, and the text
	// budget. The input here is over 2MB.
	const ceiling = 32_000
	if len(got) > ceiling {
		t.Errorf("digest is %d chars from a 2MB window; want under %d", len(got), ceiling)
	}
	if !strings.Contains(got, "earlier calls omitted") {
		t.Errorf("digest capped the ledger without saying so:\n%s", got[:min(len(got), 2000)])
	}
}

// A single message longer than the whole budget must still come through
// clipped rather than dropped. A truncation that returns no content is
// worse than one slightly over its budget.
func TestMechanicalSummary_KeepsAnOversizedFinalMessage(t *testing.T) {
	t.Parallel()
	history := []*genai.Content{
		{Role: genai.RoleModel, Parts: []*genai.Part{{Text: strings.Repeat("z", mechanicalDigestBudget*3)}}},
	}
	got := mechanicalSummary(history)
	if !strings.Contains(got, "zzz") {
		t.Errorf("an oversized final message was dropped entirely:\n%s", got)
	}
	if len(got) > mechanicalDigestBudget*2 {
		t.Errorf("oversized final message was not clipped: digest is %d chars", len(got))
	}
}

// An empty window is not a failure. It means the escalation had nothing
// to do, and reporting it would put noise on the one channel that exists
// to carry signal.
func TestMechanicalCompact_EmptyWindowIsNotReportedAsAFailure(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-974-empty")

	a, err := New(&captureLLM{response: "unused"},
		WithEventLog(h),
		WithSession("u", "s-974-empty"),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = a.mechanicalCompact(context.Background())
	if !errors.Is(err, errNothingToTruncate) {
		t.Fatalf("mechanicalCompact on an empty session = %v, want errNothingToTruncate", err)
	}
	a.fallBackToMechanicalCompaction(context.Background(), errors.New("summarizer down"), false)
	if got := countContextReductionDegradedRows(t, a); got != 0 {
		t.Errorf("degraded rows for an empty window = %d, want 0", got)
	}
}

// ---------------------------------------------------------------
// #1234 — immediate mechanical fallback on empty summary
// ---------------------------------------------------------------

// A short per-incident session lives 2–3 turns and never outlives a
// two-turn backoff to reach MechanicalCompactionAfterFailures. When the
// summarizer returns an empty summary (STOP-no-text, provider
// ErrEmptyResponse, or terminal MAX_TOKENS), auto-compaction must fall
// back to mechanical truncation on the FIRST failure, clear cooldown,
// and record both the failure row (without cooldown_turns) and the
// degraded row (#1234).
func TestEmptySummary_FallsBackMechanicallyOnFirstAttempt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		llm  func() adkmodel.LLM
	}{
		{
			name: "STOP with thought-signature-only part",
			llm:  func() adkmodel.LLM { return &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{textlessStop()}} },
		},
		{
			name: "provider ErrEmptyResponse on bare STOP",
			llm: func() adkmodel.LLM {
				return &providerEmptyLLM{
					flushed: &adkmodel.LLMResponse{FinishReason: genai.FinishReasonStop, TurnComplete: true},
					err:     fmt.Errorf("gemini: empty (%w)", models.ErrEmptyResponse),
				}
			},
		},
		{
			name: "terminal MAX_TOKENS",
			llm: func() adkmodel.LLM {
				return &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{textlessWithReason(genai.FinishReasonMaxTokens)}}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, cleanup := openTestEventLog(t)
			defer cleanup()
			sid := "s-1234-" + strings.ReplaceAll(tc.name, " ", "-")
			createTestSession(t, h, "core-agent", "u", sid)

			a, err := New(tc.llm(),
				WithEventLog(h),
				WithSession("u", sid),
				WithCompactor(NewDefaultCompactor()),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			plantEvent(t, a, genai.RoleUser, "investigate pod crashloop in prod")
			plantEvent(t, a, genai.RoleModel, "checked events, saw OOMKill")

			// Single compaction attempt — no extra turns to burn off a backoff.
			a.mu.Lock()
			a.compactionPending = true
			a.mu.Unlock()
			a.runPendingCompaction(context.Background())

			boundary := latestBoundaryEvent(t, a)
			if boundary == nil {
				t.Fatal("no mechanical boundary written on first empty summary; short session stayed unbounded")
			}
			if boundary.CustomMetadata[MechanicalCompactionKey] != true {
				t.Errorf("boundary metadata = %v, want %s=true", boundary.CustomMetadata, MechanicalCompactionKey)
			}
			text := boundaryText(boundary)
			if !strings.Contains(text, "MECHANICALLY") || !strings.Contains(text, "investigate pod crashloop in prod") {
				t.Errorf("unexpected mechanical boundary text:\n%s", text)
			}

			a.mu.Lock()
			cooldown, failures := a.compactionCooldown, a.compactionFailures
			a.mu.Unlock()
			if cooldown != 0 {
				t.Errorf("compactionCooldown = %d after immediate mechanical fallback, want 0", cooldown)
			}
			if failures != 1 {
				t.Errorf("compactionFailures = %d, want 1", failures)
			}

			// Both durable rows land: failure (with no cooldown_turns) + degraded.
			var failEv *session.Event
			for _, ev := range allEventLogEvents(t, a) {
				if op, _, ok := wire.ContextReductionFailure(ev); ok && op == wire.ContextReductionCompaction {
					failEv = ev
					break
				}
			}
			if failEv == nil {
				t.Fatal("missing context-reduction-failed row")
			}
			if _, hasCooldown := failEv.CustomMetadata["cooldown_turns"]; hasCooldown {
				t.Errorf("failure row carried cooldown_turns=%v on immediate fallback, want omitted", failEv.CustomMetadata["cooldown_turns"])
			}
			op, detail := findContextReductionDegradedRow(t, a)
			if op != wire.ContextReductionMechanical {
				t.Errorf("degraded op = %q, want %q", op, wire.ContextReductionMechanical)
			}
			if !strings.Contains(detail, "model returned no summary text") {
				t.Errorf("degraded detail = %q, want empty-summary cause", detail)
			}
		})
	}
}

// End-to-end short-session check via Agent.Run: turn 1 pushes context
// over threshold; turn 2's pre-turn compaction gets finish_reason=STOP
// with no text and must bound the window mechanically BEFORE turn 2's
// model call runs, so turn 2's request sees the mechanical summary
// instead of the full pre-boundary history (#1234).
type sideCallSplitLLM struct {
	mu           sync.Mutex
	mainResp     string
	mainTokensIn int32
	summarizer   *adkmodel.LLMResponse
	mainReqs     []*adkmodel.LLMRequest
}

func (l *sideCallSplitLLM) Name() string { return "gemini-3.5-flash" }

func (l *sideCallSplitLLM) GenerateContent(ctx context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.mu.Lock()
	isSide := models.SideCallName(ctx) == "summarizer"
	if isSide {
		resp := l.summarizer
		l.mu.Unlock()
		return func(yield func(*adkmodel.LLMResponse, error) bool) {
			yield(resp, nil)
		}
	}
	l.mainReqs = append(l.mainReqs, req)
	text := l.mainResp
	inTok := l.mainTokensIn
	l.mu.Unlock()
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{
			Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: text}}},
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     inTok,
				CandidatesTokenCount: 50,
				TotalTokenCount:      inTok + 50,
			},
		}, nil)
	}
}

func (*sideCallSplitLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func TestEmptySummary_ShortSessionEndToEndBoundsContextOnTurn2(t *testing.T) {
	t.Parallel()
	// gemini-3.5-flash has a 1M window and mid-tier threshold 0.65
	// (650K tokens). Turn 1 reports 700K input tokens so post-turn
	// flags compactionPending; turn 2's summarizer returns STOP-no-text.
	tr := usage.NewTracker()
	llm := &sideCallSplitLLM{
		mainResp:     "turn 1 reply",
		mainTokensIn: 700_000,
		summarizer:   textlessStop(),
	}
	a, err := New(llm,
		WithUsageTracker(tr),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Turn 1: lands an incident prompt and crosses the compaction threshold.
	// Feed usage through usage.TurnTap inline (the same discipline
	// pkg/runner uses) so wrapWithCleanup's real post-turn hook
	// (maybeMarkCompactionPending) sees the 700K fill and flags pending.
	var tap usage.TurnTap
	for ev, err := range a.Run(context.Background(), "INCIDENT-TURN-1-PAYLOAD") {
		if err != nil {
			t.Fatalf("turn 1 Run: %v", err)
		}
		tap.Observe(ev)
		if u, ok := tap.Commit(ev); ok {
			tr.AppendUsage(llm.Name(), u, usage.Pricing{})
		}
	}
	if !a.compactionPendingForTest() {
		t.Fatalf("compactionPending = false after turn 1 crossed threshold (used=%d)", tr.ContextWindowUsed())
	}

	// Turn 2: follow-up in the same short session. Pre-turn compaction
	// hits STOP-no-text and must fall back mechanically immediately.
	llm.mu.Lock()
	llm.mainResp = "turn 2 reply"
	llm.mainTokensIn = 5_000
	llm.mu.Unlock()
	for _, err := range a.Run(context.Background(), "follow-up check") {
		if err != nil {
			t.Fatalf("turn 2 Run: %v", err)
		}
	}

	llm.mu.Lock()
	reqs := append([]*adkmodel.LLMRequest(nil), llm.mainReqs...)
	llm.mu.Unlock()
	if len(reqs) != 2 {
		t.Fatalf("main requests = %d, want 2", len(reqs))
	}
	turn2Text := contentsText(reqs[1].Contents)
	if !strings.Contains(turn2Text, "MECHANICALLY") {
		t.Errorf("turn 2 request did not receive the mechanical compaction boundary; session stayed over threshold:\n%s", turn2Text)
	}
	// Slicing must drop the raw pre-boundary turn 1 user+model contents
	// so turn 2 receives only [framed mechanical boundary, follow-up].
	if got := len(reqs[1].Contents); got != 2 {
		t.Errorf("turn 2 Contents len = %d, want 2 (sliced mechanical boundary + follow-up prompt)", got)
	}
}

// After an immediate empty-summary mechanical fallback, cooldown is 0
// so the next refill cycle probes the summarizer once; if it recovers,
// compactionFailures resets to 0 and the new boundary is a real summary.
func TestEmptySummary_RecoveryProbeResetsFailureCount(t *testing.T) {
	t.Parallel()
	llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{
		textlessStop(), // attempt 1 of cycle 1
		textlessStop(), // retry of cycle 1
		summaryResponse("# Current state\nreal summary recovered"),
	}}
	a, err := New(llm, WithCompactor(NewDefaultCompactor()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "turn 1")

	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(context.Background())

	if b := latestBoundaryEvent(t, a); b == nil || b.CustomMetadata[MechanicalCompactionKey] != true {
		t.Fatalf("cycle 1 boundary = %v, want mechanical boundary", b)
	}

	// Refill cycle 2: summarizer now answers.
	plantEvent(t, a, genai.RoleUser, "turn 2")
	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(context.Background())

	b := latestBoundaryEvent(t, a)
	if b == nil {
		t.Fatal("cycle 2 wrote no boundary")
	}
	if b.CustomMetadata[MechanicalCompactionKey] == true {
		t.Errorf("cycle 2 boundary is still mechanical; want recovered real summary")
	}
	if !strings.Contains(boundaryText(b), "real summary recovered") {
		t.Errorf("cycle 2 boundary text = %q, want recovered summary", boundaryText(b))
	}
	a.mu.Lock()
	failures, cooldown := a.compactionFailures, a.compactionCooldown
	a.mu.Unlock()
	if failures != 0 || cooldown != 0 {
		t.Errorf("after recovery: failures=%d cooldown=%d, want 0/0", failures, cooldown)
	}
}

// When immediate mechanical fallback engages, the daemon log must say
// so rather than claiming "backing off 2 turns" (#1234).
// Not parallel: captures global logger.
func TestEmptySummary_FallbackLogOmitsBackoff(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })

	llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{textlessStop()}}
	a, err := New(llm, WithCompactor(NewDefaultCompactor()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history over threshold")

	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(context.Background())

	got := buf.String()
	if !strings.Contains(got, "auto-compaction failed") || !strings.Contains(got, "falling back to mechanical compaction") {
		t.Errorf("log = %q, want auto-compaction failed + falling back to mechanical compaction", got)
	}
	if strings.Contains(got, "backing off") {
		t.Errorf("log = %q, must not claim backing off on immediate fallback", got)
	}
}

// Guard: if ErrEmptySummary triggers immediate mechanical fallback AND
// mechanicalCompact itself fails (e.g. broken session store), the
// backoff cooldown stays armed so subsequent turns don't retry-loop.
type failAppendOnceService struct {
	session.Service
	mu         sync.Mutex
	failAppend bool
}

func (s *failAppendOnceService) AppendEvent(ctx context.Context, sess session.Session, ev *session.Event) error {
	s.mu.Lock()
	fail := s.failAppend
	s.mu.Unlock()
	if fail {
		return errors.New("simulated storage write failure")
	}
	return s.Service.AppendEvent(ctx, sess, ev)
}

func TestEmptySummary_MechanicalFallbackFailureKeepsBackoffArmed(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-1234-mechfail")

	svc := &failAppendOnceService{Service: h.Service}
	llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{textlessStop()}}
	a, err := New(llm,
		WithEventLog(h),
		WithSessionService(svc),
		WithSession("u", "s-1234-mechfail"),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history to compact")

	svc.mu.Lock()
	svc.failAppend = true
	svc.mu.Unlock()

	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(context.Background())

	a.mu.Lock()
	cooldown, failures := a.compactionCooldown, a.compactionFailures
	a.mu.Unlock()
	if cooldown != 2 {
		t.Errorf("compactionCooldown = %d after failed mechanical fallback, want 2 to avoid retry loop", cooldown)
	}
	if failures != 1 {
		t.Errorf("compactionFailures = %d, want 1", failures)
	}
	// The fallback-failure row written to the durable eventlog must
	// surface the backoff that stayed armed in memory.
	var fallbackRow *session.Event
	for _, ev := range allEventLogEvents(t, a) {
		if op, reason, ok := wire.ContextReductionFailure(ev); ok && op == wire.ContextReductionCompaction && strings.Contains(reason, "mechanicalCompact") {
			fallbackRow = ev
			break
		}
	}
	if fallbackRow == nil {
		t.Fatal("missing fallback context-reduction-failed row")
	}
	if got := fallbackRow.CustomMetadata["cooldown_turns"]; got != float64(2) && got != 2 {
		t.Errorf("fallback failure row cooldown_turns = %v (%T), want 2", got, got)
	}
	if got := fallbackRow.CustomMetadata["consecutive_failures"]; got != float64(1) && got != 1 {
		t.Errorf("fallback failure row consecutive_failures = %v (%T), want 1", got, got)
	}
}

// Contrast guard for #1234: a transient 429 rate-limit error must STILL
// back off on failure 1 (no mechanical truncation yet, cooldown_turns
// recorded on the failure row) and only escalate to mechanical
// compaction once MechanicalCompactionAfterFailures consecutive
// failures accumulate.
func TestTransientRateLimit_StillBacksOffBeforeMechanicalFallback(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-1234-429")

	llm := &captureLLM{err: errors.New("Error 429, Status: RESOURCE_EXHAUSTED")}
	a, err := New(llm,
		WithEventLog(h),
		WithSession("u", "s-1234-429"),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history over threshold")

	// Turn 1: transient 429 -> backs off 2 turns, NO mechanical boundary.
	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(context.Background())

	if b := latestBoundaryEvent(t, a); b != nil {
		t.Fatalf("transient 429 truncated mechanically on first failure; want backoff first")
	}
	a.mu.Lock()
	cooldown, failures := a.compactionCooldown, a.compactionFailures
	a.mu.Unlock()
	if failures != 1 || cooldown != 2 {
		t.Errorf("after 1st 429: failures=%d cooldown=%d, want 1/2", failures, cooldown)
	}
	var sawCooldown bool
	for _, ev := range allEventLogEvents(t, a) {
		if op, _, ok := wire.ContextReductionFailure(ev); ok && op == wire.ContextReductionCompaction {
			if ev.CustomMetadata["cooldown_turns"] != nil {
				sawCooldown = true
			}
		}
	}
	if !sawCooldown {
		t.Errorf("failure row after transient 429 missing cooldown_turns")
	}

	// Turns 2 and 3: skipped by cooldown (still 1 LLM attempt).
	for range 2 {
		a.mu.Lock()
		a.compactionPending = true
		a.mu.Unlock()
		a.runPendingCompaction(context.Background())
	}
	llm.mu.Lock()
	callsDuringCooldown := len(llm.reqs)
	llm.mu.Unlock()
	if callsDuringCooldown != 1 {
		t.Errorf("LLM calls during 2-turn cooldown = %d, want 1", callsDuringCooldown)
	}

	// Turn 4: 2nd failure reaches MechanicalCompactionAfterFailures -> mechanical fallback.
	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(context.Background())

	if b := latestBoundaryEvent(t, a); b == nil || b.CustomMetadata[MechanicalCompactionKey] != true {
		t.Fatalf("after %d consecutive 429s, boundary = %v, want mechanical boundary", MechanicalCompactionAfterFailures, b)
	}
	// The 2nd failure escalated straight to mechanical compaction
	// (clearing cooldown to 0), so its failure row must omit cooldown_turns.
	var failRows []*session.Event
	for _, ev := range allEventLogEvents(t, a) {
		if op, _, ok := wire.ContextReductionFailure(ev); ok && op == wire.ContextReductionCompaction {
			failRows = append(failRows, ev)
		}
	}
	if len(failRows) != 2 {
		t.Fatalf("failure rows = %d, want 2", len(failRows))
	}
	if _, hasCooldown := failRows[1].CustomMetadata["cooldown_turns"]; hasCooldown {
		t.Errorf("2nd failure row carried cooldown_turns=%v despite immediate mechanical fallback, want omitted", failRows[1].CustomMetadata["cooldown_turns"])
	}
}

// An explicitly cancelled caller context (context.Canceled, e.g.
// operator interrupt) during pre-turn compaction must never trigger
// lossy mechanical truncation, increment failure counts, or write
// failure/degraded rows — even when a prior failure already sat one
// step below MechanicalCompactionAfterFailures. Pending is re-armed so
// the next uncancelled turn compacts cleanly.
func TestCancelledContext_DoesNotTriggerMechanicalFallback(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		priorFailures int
	}{
		{"cancelled on fresh session", 0},
		{"cancelled with prior failure at threshold minus one", MechanicalCompactionAfterFailures - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, cleanup := openTestEventLog(t)
			defer cleanup()
			sid := "s-1234-cancel-" + strings.ReplaceAll(tc.name, " ", "-")
			createTestSession(t, h, "core-agent", "u", sid)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			llm := &cancelOnCallLLM{
				cancel: cancel,
				resp:   textlessStop(),
			}
			a, err := New(llm,
				WithEventLog(h),
				WithSession("u", sid),
				WithCompactor(NewDefaultCompactor()),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			plantEvent(t, a, genai.RoleUser, "history that must not be mechanically truncated on cancel")

			a.mu.Lock()
			a.compactionFailures = tc.priorFailures
			a.compactionPending = true
			a.mu.Unlock()

			a.runPendingCompaction(ctx)
			if got := llm.callCount(); got != 1 {
				t.Errorf("summarizer callCount = %d, want 1 (should reach summarizer before cancel)", got)
			}

			if b := latestBoundaryEvent(t, a); b != nil {
				t.Fatalf("cancelled compaction wrote a mechanical boundary: %v", b)
			}
			a.mu.Lock()
			pending, failures, cooldown := a.compactionPending, a.compactionFailures, a.compactionCooldown
			a.mu.Unlock()
			if !pending {
				t.Errorf("compactionPending = false after cancel, want true (re-armed for next turn)")
			}
			if failures != tc.priorFailures {
				t.Errorf("compactionFailures = %d, want unchanged %d", failures, tc.priorFailures)
			}
			if cooldown != 0 {
				t.Errorf("compactionCooldown = %d, want 0", cooldown)
			}
			if n := countContextReductionRows(t, a); n != 0 {
				t.Errorf("failure rows = %d after cancel, want 0", n)
			}
			if n := countContextReductionDegradedRows(t, a); n != 0 {
				t.Errorf("degraded rows = %d after cancel, want 0", n)
			}
		})
	}
}

// triggerDeadlineCtx is a deterministic deadline-bearing context whose
// DeadlineExceeded fires only when expire() is called, avoiding wall-clock
// races against SQLite pre-summarizer reads under load.
type triggerDeadlineCtx struct {
	context.Context
	once sync.Once
	done chan struct{}
	mu   sync.Mutex
	err  error
	dl   time.Time
}

func newTriggerDeadlineCtx(parent context.Context, remaining time.Duration) *triggerDeadlineCtx {
	return &triggerDeadlineCtx{
		Context: parent,
		done:    make(chan struct{}),
		dl:      time.Now().Add(remaining),
	}
}

func (c *triggerDeadlineCtx) Deadline() (time.Time, bool) {
	c.mu.Lock()
	dl := c.dl
	c.mu.Unlock()
	return dl, true
}

func (c *triggerDeadlineCtx) Done() <-chan struct{} { return c.done }

func (c *triggerDeadlineCtx) Err() error {
	c.mu.Lock()
	err := c.err
	c.mu.Unlock()
	return err
}

func (c *triggerDeadlineCtx) expire() {
	c.once.Do(func() {
		c.mu.Lock()
		c.err = context.DeadlineExceeded
		c.dl = time.Now()
		c.mu.Unlock()
		close(c.done)
	})
}

// Unlike explicit context.Canceled, a caller deadline expiry (e.g. the
// autonomous loop's perTurnTimeout) during a slow summarizer call IS a
// real timeout: turn 1 must NOT silently re-arm and must NOT
// immediately truncate — it records a transient failure with backoff —
// and once MechanicalCompactionAfterFailures consecutive timeouts
// accumulate, mechanical truncation bounds the window against the real
// ctx-aware eventlog store (#974, #1234).
func TestDeadlineExceeded_CountsAsTransientFailureAndEscalatesMechanically(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-1234-deadline")

	var curCtxMu sync.Mutex
	var curCtx *triggerDeadlineCtx
	llm := &cancelOnCallLLM{
		cancel: func() {
			curCtxMu.Lock()
			c := curCtx
			curCtxMu.Unlock()
			c.expire()
		},
		resp: textlessStop(),
	}
	a, err := New(llm,
		WithEventLog(h),
		WithSession("u", "s-1234-deadline"),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history over threshold during slow summarizer")

	runTimedOutTurn := func() {
		ctx := newTriggerDeadlineCtx(context.Background(), time.Hour)
		curCtxMu.Lock()
		curCtx = ctx
		curCtxMu.Unlock()
		a.mu.Lock()
		a.compactionPending = true
		a.mu.Unlock()
		a.runPendingCompaction(ctx)
	}

	// Turn 1: deadline exceeded -> transient failure, backoff=2, NO mechanical truncation yet.
	runTimedOutTurn()
	if got := llm.callCount(); got != 1 {
		t.Fatalf("turn 1 callCount = %d, want 1", got)
	}
	if b := latestBoundaryEvent(t, a); b != nil {
		t.Fatalf("turn 1 deadline exceeded truncated mechanically; want backoff first")
	}
	a.mu.Lock()
	pending, failures, cooldown := a.compactionPending, a.compactionFailures, a.compactionCooldown
	a.mu.Unlock()
	if pending {
		t.Errorf("compactionPending = true after deadline exceeded, want false (must back off, not re-arm silently)")
	}
	if failures != 1 || cooldown != 2 {
		t.Errorf("after 1st deadline exceeded: failures=%d cooldown=%d, want 1/2", failures, cooldown)
	}
	if n := countContextReductionRows(t, a); n != 1 {
		t.Errorf("failure rows after 1st timeout = %d, want 1", n)
	}

	// Turns 2 and 3: skipped by cooldown (no new LLM calls).
	for range 2 {
		a.mu.Lock()
		a.compactionPending = true
		a.mu.Unlock()
		a.runPendingCompaction(context.Background())
	}
	if got := llm.callCount(); got != 1 {
		t.Errorf("callCount during cooldown = %d, want 1", got)
	}

	// Turn 4: 2nd consecutive deadline exceeded -> escalates to mechanical truncation
	// and succeeds against the ctx-aware SQLite eventlog.
	runTimedOutTurn()
	if got := llm.callCount(); got != 2 {
		t.Fatalf("turn 4 callCount = %d, want 2", got)
	}
	b := latestBoundaryEvent(t, a)
	if b == nil || b.CustomMetadata[MechanicalCompactionKey] != true {
		t.Fatalf("after %d consecutive timeouts, boundary = %v, want mechanical boundary", MechanicalCompactionAfterFailures, b)
	}
	a.mu.Lock()
	failures, cooldown = a.compactionFailures, a.compactionCooldown
	a.mu.Unlock()
	if failures != 2 || cooldown != 0 {
		t.Errorf("after mechanical fallback on 2nd timeout: failures=%d cooldown=%d, want 2/0", failures, cooldown)
	}
	if op, _ := findContextReductionDegradedRow(t, a); op != wire.ContextReductionMechanical {
		t.Errorf("degraded op = %q, want %q", op, wire.ContextReductionMechanical)
	}
}

// cancelOnAppendService cancels the caller's context when AppendEvent
// is invoked for a compaction boundary and returns ctx.Err(), simulating
// an operator interrupt landing while mechanicalCompact is writing to a
// ctx-aware session store.
type cancelOnAppendService struct {
	session.Service
	mu     sync.Mutex
	armed  bool
	cancel func()
}

func (s *cancelOnAppendService) AppendEvent(ctx context.Context, sess session.Session, ev *session.Event) error {
	s.mu.Lock()
	armed := s.armed
	cancel := s.cancel
	s.mu.Unlock()
	if armed && ev != nil && ev.CustomMetadata != nil && ev.CustomMetadata[MechanicalCompactionKey] == true {
		if cancel != nil {
			cancel()
		}
		return ctx.Err()
	}
	return s.Service.AppendEvent(ctx, sess, ev)
}

// If the caller explicitly cancels ctx while mechanicalCompact is
// executing inside fallBackToMechanicalCompaction, storage did not
// fail: prior compactionFailures must be restored, cooldown cleared,
// compactionPending re-armed, and NO "mechanical compaction fallback
// also failed" log or fallback failure row written.
// Not parallel: captures global logger.
func TestCancelledDuringMechanicalFallback_RestoresStateAndRearmsPending(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })

	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-1234-cancel-mech")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc := &cancelOnAppendService{Service: h.Service, cancel: cancel}
	llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{textlessStop()}}
	a, err := New(llm,
		WithEventLog(h),
		WithSessionService(svc),
		WithSession("u", "s-1234-cancel-mech"),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history to compact")

	svc.mu.Lock()
	svc.armed = true
	svc.mu.Unlock()

	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(ctx)

	if b := latestBoundaryEvent(t, a); b != nil {
		t.Fatalf("cancelled mechanical fallback wrote boundary: %v", b)
	}
	a.mu.Lock()
	pending, failures, cooldown := a.compactionPending, a.compactionFailures, a.compactionCooldown
	a.mu.Unlock()
	if !pending {
		t.Errorf("compactionPending = false after cancelled fallback, want true")
	}
	if failures != 0 {
		t.Errorf("compactionFailures = %d, want 0 (restored)", failures)
	}
	if cooldown != 0 {
		t.Errorf("compactionCooldown = %d, want 0 (backoff cleared)", cooldown)
	}
	if strings.Contains(buf.String(), "mechanical compaction fallback also failed") {
		t.Errorf("cancelled fallback logged spurious storage failure: %q", buf.String())
	}
	for _, ev := range allEventLogEvents(t, a) {
		if op, reason, ok := wire.ContextReductionFailure(ev); ok && op == wire.ContextReductionCompaction && strings.Contains(reason, "mechanicalCompact") {
			t.Errorf("cancelled fallback wrote spurious fallback failure row: %q", reason)
		}
	}
}

// TestCancelledDuringUrgentMechanicalFallback_RestoresUrgentFlag proves
// that if the caller cancels ctx while an urgent post-cut mechanical
// fallback is running, compactionAfterCut is restored alongside
// compactionPending so the next turn still escalates immediately on a
// transient summarizer error instead of backing off (#1298).
func TestCancelledDuringUrgentMechanicalFallback_RestoresUrgentFlag(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-1298-cancel-urgent-mech")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc := &cancelOnAppendService{Service: h.Service, cancel: cancel}
	llm := &captureLLM{
		response: "unused",
		err:      errors.New("503 service unavailable"),
	}
	a, err := New(llm,
		WithEventLog(h),
		WithSessionService(svc),
		WithSession("u", "s-1298-cancel-urgent-mech"),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history to compact urgently")

	svc.mu.Lock()
	svc.armed = true
	svc.mu.Unlock()

	a.mu.Lock()
	a.compactionPending = true
	a.compactionAfterCut = true
	a.mu.Unlock()
	a.runPendingCompaction(ctx)

	if b := latestBoundaryEvent(t, a); b != nil {
		t.Fatalf("cancelled urgent fallback wrote boundary: %v", b)
	}
	a.mu.Lock()
	pending, urgent, failures, cooldown := a.compactionPending, a.compactionAfterCut, a.compactionFailures, a.compactionCooldown
	a.mu.Unlock()
	if !pending || !urgent {
		t.Fatalf("after cancelled urgent fallback: pending=%v urgent=%v, want true, true", pending, urgent)
	}
	if failures != 0 || cooldown != 0 {
		t.Errorf("after cancelled urgent fallback: failures=%d cooldown=%d, want 0, 0", failures, cooldown)
	}

	// Next uncancelled attempt with the same transient 503 error must
	// still escalate immediately to mechanical truncation.
	svc.mu.Lock()
	svc.armed = false
	svc.mu.Unlock()
	a.runPendingCompaction(context.Background())
	if b := latestBoundaryEvent(t, a); b == nil {
		t.Fatalf("next runPendingCompaction did not write urgent mechanical boundary")
	} else if b.CustomMetadata[MechanicalCompactionKey] != true {
		t.Errorf("boundary CustomMetadata[compaction_mechanical] = %v, want true", b.CustomMetadata[MechanicalCompactionKey])
	}
}

// hookAppendService intercepts AppendEvent calls for mechanical
// compaction boundaries so tests can simulate deadline expiry, explicit
// cancellation, or storage errors occurring mid-fallback.
type hookAppendService struct {
	session.Service
	mu     sync.Mutex
	onMech func(ctx context.Context, next func(context.Context) error) error
}

func (s *hookAppendService) AppendEvent(ctx context.Context, sess session.Session, ev *session.Event) error {
	s.mu.Lock()
	fn := s.onMech
	s.mu.Unlock()
	if fn != nil && ev != nil && ev.CustomMetadata != nil && ev.CustomMetadata[MechanicalCompactionKey] == true {
		return fn(ctx, func(c context.Context) error {
			return s.Service.AppendEvent(c, sess, ev)
		})
	}
	return s.Service.AppendEvent(ctx, sess, ev)
}

// If the caller's turn deadline has less than mechanicalFallbackTimeout
// left on entry to fallBackToMechanicalCompaction and expires
// mid-mechanicalCompact, the detached mechanicalFallbackTimeout context
// must still persist the mechanical boundary against the ctx-aware
// SQLite store.
func TestDeadlineExpiresDuringMechanicalFallback_StillPersistsBoundary(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-1234-dl-mid")

	callerCtx := newTriggerDeadlineCtx(context.Background(), mechanicalFallbackTimeout/2)
	svc := &hookAppendService{
		Service: h.Service,
		onMech: func(mechCtx context.Context, next func(context.Context) error) error {
			callerCtx.expire()
			if !errors.Is(callerCtx.Err(), context.DeadlineExceeded) {
				return errors.New("expected callerCtx to be expired")
			}
			if mechCtx.Err() != nil {
				return fmt.Errorf("mechCtx expired with caller deadline: %w", mechCtx.Err())
			}
			return next(mechCtx)
		},
	}
	llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{textlessStop()}}
	a, err := New(llm,
		WithEventLog(h),
		WithSessionService(svc),
		WithSession("u", "s-1234-dl-mid"),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history with shrinking turn deadline")

	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(callerCtx)

	b := latestBoundaryEvent(t, a)
	if b == nil || b.CustomMetadata[MechanicalCompactionKey] != true {
		t.Fatalf("boundary = %v, want persisted mechanical boundary despite caller deadline expiry", b)
	}
	a.mu.Lock()
	cooldown := a.compactionCooldown
	a.mu.Unlock()
	if cooldown != 0 {
		t.Errorf("compactionCooldown = %d, want 0 after successful mechanical fallback", cooldown)
	}
	for _, ev := range allEventLogEvents(t, a) {
		if op, reason, ok := wire.ContextReductionFailure(ev); ok && op == wire.ContextReductionCompaction && strings.Contains(reason, "mechanicalCompact") {
			t.Errorf("unexpected fallback failure row: %q", reason)
		}
	}
}

// When the caller's turn deadline still has plenty of time remaining
// (>= mechanicalFallbackTimeout), fallBackToMechanicalCompaction must
// keep the caller's longer deadline rather than shrinking it to 5s.
func TestFarCallerDeadline_PreservedDuringMechanicalFallback(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-1234-dl-far")

	callerCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	callerDL, _ := callerCtx.Deadline()

	var seenDL time.Time
	var seenOK bool
	svc := &hookAppendService{
		Service: h.Service,
		onMech: func(mechCtx context.Context, next func(context.Context) error) error {
			seenDL, seenOK = mechCtx.Deadline()
			return next(mechCtx)
		},
	}
	llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{textlessStop()}}
	a, err := New(llm,
		WithEventLog(h),
		WithSessionService(svc),
		WithSession("u", "s-1234-dl-far"),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history with long turn deadline")

	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(callerCtx)

	if !seenOK || !seenDL.Equal(callerDL) {
		t.Fatalf("mechCtx deadline = (%v, %v), want preserved caller deadline %v", seenDL, seenOK, callerDL)
	}
	if b := latestBoundaryEvent(t, a); b == nil || b.CustomMetadata[MechanicalCompactionKey] != true {
		t.Fatalf("boundary = %v, want persisted mechanical boundary", b)
	}
}

// A deadline-bearing caller context that detaches into
// mechanicalFallbackTimeout (<5s remaining) and is explicitly canceled
// while mechanicalCompact runs must propagate cancellation to mechCtx
// via AfterFunc and roll back cleanly without logging a storage failure.
func TestDeadlineContextCanceledDuringMechanicalFallback_StillAborts(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-1234-dl-cancel")

	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	callerCtx, cancelTimeout := context.WithTimeout(parent, mechanicalFallbackTimeout-500*time.Millisecond)
	defer cancelTimeout()

	svc := &hookAppendService{
		Service: h.Service,
		onMech: func(mechCtx context.Context, next func(context.Context) error) error {
			cancelParent()
			select {
			case <-mechCtx.Done():
			case <-time.After(2 * time.Second):
				return errors.New("mechCtx did not observe parent cancellation")
			}
			return next(mechCtx)
		},
	}
	llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{textlessStop()}}
	a, err := New(llm,
		WithEventLog(h),
		WithSessionService(svc),
		WithSession("u", "s-1234-dl-cancel"),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history interrupted while deadline active")

	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(callerCtx)

	if b := latestBoundaryEvent(t, a); b != nil {
		t.Fatalf("canceled deadline fallback wrote boundary: %v", b)
	}
	a.mu.Lock()
	pending, failures, cooldown := a.compactionPending, a.compactionFailures, a.compactionCooldown
	a.mu.Unlock()
	if !pending || failures != 0 || cooldown != 0 {
		t.Errorf("after canceled fallback: pending=%v failures=%d cooldown=%d, want true/0/0", pending, failures, cooldown)
	}
}

// If a non-cancellation storage error coincides with caller cancellation,
// fallBackToMechanicalCompaction must NOT discard the storage failure.
func TestStorageErrorCoincidingWithCancel_ReportsFailureNotSwallowed(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-1234-cancel-storage-err")

	callerCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc := &hookAppendService{
		Service: h.Service,
		onMech: func(_ context.Context, _ func(context.Context) error) error {
			cancel()
			return errors.New("simulated disk full")
		},
	}
	llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{textlessStop()}}
	a, err := New(llm,
		WithEventLog(h),
		WithSessionService(svc),
		WithSession("u", "s-1234-cancel-storage-err"),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history hitting disk error at cancel")

	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(callerCtx)

	a.mu.Lock()
	failures, cooldown := a.compactionFailures, a.compactionCooldown
	a.mu.Unlock()
	if failures != 1 || cooldown != 2 {
		t.Errorf("after storage error at cancel: failures=%d cooldown=%d, want 1/2", failures, cooldown)
	}
	var sawStorageRow bool
	for _, ev := range allEventLogEvents(t, a) {
		if op, reason, ok := wire.ContextReductionFailure(ev); ok && op == wire.ContextReductionCompaction && strings.Contains(reason, "simulated disk full") {
			sawStorageRow = true
		}
	}
	if !sawStorageRow {
		t.Errorf("expected fallback storage error row to be recorded, not swallowed by concurrent cancel")
	}
}

// Contrast guard: when the caller's context is still LIVE (ctx.Err() == nil)
// and the provider/transport returns a wrapped context.Canceled (e.g.
// cancelling an internal derived context), runPendingCompaction must
// treat it as a normal transient failure with backoff and escalation —
// NOT re-arm pending without backoff on every turn.
func TestProviderCanceledError_WithLiveCallerContextStillBacksOffAndEscalates(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-1234-provider-cancel")

	llm := &captureLLM{err: fmt.Errorf("transport aborted internal stream: %w", context.Canceled)}
	a, err := New(llm,
		WithEventLog(h),
		WithSession("u", "s-1234-provider-cancel"),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history over threshold")

	// Turn 1: live caller ctx + provider-internal context.Canceled ->
	// normal transient failure (failures=1, cooldown=2, pending cleared,
	// failure row written, no mechanical boundary yet).
	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(context.Background())

	if b := latestBoundaryEvent(t, a); b != nil {
		t.Fatalf("turn 1 truncated mechanically on provider-internal cancel; want backoff first")
	}
	a.mu.Lock()
	pending, failures, cooldown := a.compactionPending, a.compactionFailures, a.compactionCooldown
	a.mu.Unlock()
	if pending {
		t.Errorf("compactionPending = true, want false (must not hot-loop without backoff)")
	}
	if failures != 1 || cooldown != 2 {
		t.Errorf("after 1st provider cancel: failures=%d cooldown=%d, want 1/2", failures, cooldown)
	}
	if n := countContextReductionRows(t, a); n != 1 {
		t.Errorf("failure rows = %d, want 1", n)
	}

	// Turns 2 and 3: skipped by cooldown (still 1 LLM call).
	for range 2 {
		a.mu.Lock()
		a.compactionPending = true
		a.mu.Unlock()
		a.runPendingCompaction(context.Background())
	}
	llm.mu.Lock()
	callsDuringCooldown := len(llm.reqs)
	llm.mu.Unlock()
	if callsDuringCooldown != 1 {
		t.Errorf("LLM calls during 2-turn cooldown = %d, want 1", callsDuringCooldown)
	}

	// Turn 4: 2nd consecutive failure escalates to mechanical truncation.
	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(context.Background())

	if b := latestBoundaryEvent(t, a); b == nil || b.CustomMetadata[MechanicalCompactionKey] != true {
		t.Fatalf("after %d consecutive provider cancels, boundary = %v, want mechanical boundary", MechanicalCompactionAfterFailures, b)
	}
}

// ---------------------------------------------------------------
// helpers
// ---------------------------------------------------------------

func findContextReductionDegradedRow(t *testing.T, a *Agent) (operation, detail string) {
	t.Helper()
	for _, ev := range allEventLogEvents(t, a) {
		if op, d, ok := wire.ContextReductionDegraded(ev); ok {
			return op, d
		}
	}
	t.Fatal("no context-reduction degraded row in the event log")
	return "", ""
}

func countContextReductionDegradedRows(t *testing.T, a *Agent) int {
	t.Helper()
	n := 0
	for _, ev := range allEventLogEvents(t, a) {
		if _, _, ok := wire.ContextReductionDegraded(ev); ok {
			n++
		}
	}
	return n
}

// latestBoundaryEvent reads the newest compaction/checkpoint boundary
// out of the agent's own session, or nil when none was written.
func latestBoundaryEvent(t *testing.T, a *Agent) *session.Event {
	t.Helper()
	resp, err := a.sessionService.Get(context.Background(), &session.GetRequest{
		AppName:   a.appName,
		UserID:    a.userID,
		SessionID: a.sessionID,
	})
	if err != nil {
		t.Fatalf("session Get: %v", err)
	}
	var all []*session.Event
	for ev := range resp.Session.Events().All() {
		all = append(all, ev)
	}
	_, ev, _ := findLatestBoundary(all)
	return ev
}

func boundaryText(ev *session.Event) string {
	if ev == nil || ev.Content == nil {
		return ""
	}
	var b strings.Builder
	for _, p := range ev.Content.Parts {
		if p != nil {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}
