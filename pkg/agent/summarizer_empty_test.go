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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"

	"github.com/go-steer/core-models/profile"

	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/models"
	"github.com/go-steer/core-agent/v3/pkg/models/anthropic"
	"github.com/go-steer/core-agent/v3/pkg/models/gemini"
	"github.com/go-steer/core-agent/v3/pkg/models/profiles"
)

// emptySummaryLLM reproduces the response shape that reaches the
// summarizer's text-less branch in production, which is NOT "the
// iterator yielded nothing": ADK's Genai2LLMResponse turns a candidate
// with no content parts and a non-STOP finish reason into a SUCCESSFUL
// LLMResponse carrying ErrorCode + FinishReason and a nil Content, and
// the Gemini adapter's #220 empty-response retry classifies that as
// usable and passes it straight through.
//
// scripted lets a test hand back a different response per attempt, which
// is how the retry assertions distinguish "called twice" from "called
// twice and used the second answer".
type emptySummaryLLM struct {
	mu sync.Mutex
	// scripted is consumed in order; the last entry repeats once
	// exhausted, so a one-entry script means "always this".
	scripted []*adkmodel.LLMResponse
	calls    int
}

func (l *emptySummaryLLM) Name() string { return "empty-summary" }

func (l *emptySummaryLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.mu.Lock()
	idx := l.calls
	l.calls++
	if idx >= len(l.scripted) {
		idx = len(l.scripted) - 1
	}
	resp := l.scripted[idx]
	l.mu.Unlock()
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(resp, nil)
	}
}

func (*emptySummaryLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func (l *emptySummaryLLM) callCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

// textlessWithReason is the converter's second branch: no content, a
// finish reason, and the same string echoed as ErrorCode.
func textlessWithReason(reason genai.FinishReason) *adkmodel.LLMResponse {
	return &adkmodel.LLMResponse{
		FinishReason: reason,
		ErrorCode:    string(reason),
		TurnComplete: true,
	}
}

// textlessUnexplained is the other reachable shape: parts present but
// none carrying text (a thought-signature-only part), with no finish
// reason to explain it. This is the one a retry can fix.
func textlessUnexplained() *adkmodel.LLMResponse {
	return &adkmodel.LLMResponse{
		Content: &genai.Content{
			Role:  genai.RoleModel,
			Parts: []*genai.Part{{ThoughtSignature: []byte("sig")}},
		},
		TurnComplete: true,
	}
}

func summaryResponse(text string) *adkmodel.LLMResponse {
	return &adkmodel.LLMResponse{
		Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: text}}},
		FinishReason: genai.FinishReasonStop,
		TurnComplete: true,
	}
}

// A text-less summarizer response with no explanation is the shape #220
// documents as usually transient. It must be retried once, and the
// retry's answer must be the one that gets persisted.
//
// Fails on pre-#908 code: the summarizer gave up on the first empty
// response, so callCount is 1 and Compact returns an error.
func TestSummarizer_UnexplainedEmptyIsRetriedOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(*Agent) (string, error)
	}{
		{"compaction", func(a *Agent) (string, error) {
			res, err := a.Compact(context.Background(), "")
			return res.SummaryText, err
		}},
		{"checkpoint", func(a *Agent) (string, error) {
			res, err := a.Checkpoint(context.Background(), "shipped the thing")
			return res.SummaryText, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{
				textlessUnexplained(),
				summaryResponse("# Current state\nrecovered on the retry"),
			}}
			a, err := New(llm,
				WithCompactor(NewDefaultCompactor()),
				WithCheckpointer(NewDefaultCheckpointer()),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			plantEvent(t, a, genai.RoleUser, "some history worth summarizing")

			text, err := tc.run(a)
			if err != nil {
				t.Fatalf("after an unexplained empty response, want recovery, got error: %v", err)
			}
			if !strings.Contains(text, "recovered on the retry") {
				t.Errorf("summary = %q, want the retry's text", text)
			}
			if got := llm.callCount(); got != 2 {
				t.Errorf("summarizer called %d time(s), want 2 (one retry)", got)
			}
		})
	}
}

// The retry is capped at one extra attempt. A summarizer that is
// persistently empty must not be called a third time, and the error it
// finally returns must say how many attempts it took — otherwise a
// retried failure and a non-retried one read identically in the log.
func TestSummarizer_UnexplainedEmptyRetriesAtMostOnce(t *testing.T) {
	t.Parallel()
	llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{textlessUnexplained()}}
	a, err := New(llm, WithCompactor(NewDefaultCompactor()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "some history worth summarizing")

	_, err = a.Compact(context.Background(), "")
	if !errors.Is(err, ErrEmptySummary) {
		t.Fatalf("Compact error = %v, want one wrapping ErrEmptySummary", err)
	}
	if got := llm.callCount(); got != 2 {
		t.Errorf("summarizer called %d time(s), want exactly 2 (one retry, no more)", got)
	}
	if !strings.Contains(err.Error(), "after 2 attempts") {
		t.Errorf("error %q does not report the attempt count", err)
	}
	// The historical text is what operators and log greps key on; a
	// reword here is a silent break of everything watching for it.
	if !strings.Contains(err.Error(), "model returned no summary text") {
		t.Errorf("error %q dropped the established message", err)
	}
}

// The other half of the split: when the provider EXPLAINED the empty
// answer with a terminal reason, an identical retry buys a second bill
// and the same answer. It must not fire, and the reason must reach the
// error — that reason is the entire diagnostic the live #908 occurrence
// lacked.
//
// Fails on pre-#908 code on the reason assertion: the message was a
// bare "model returned no summary text" with the provider's explanation
// discarded.
func TestSummarizer_TerminalReasonIsNotRetriedAndIsNamed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		reason genai.FinishReason
	}{
		{"max_tokens", genai.FinishReasonMaxTokens},
		{"safety", genai.FinishReasonSafety},
		{"recitation", genai.FinishReasonRecitation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{textlessWithReason(tc.reason)}}
			a, err := New(llm, WithCompactor(NewDefaultCompactor()))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			plantEvent(t, a, genai.RoleUser, "some history worth summarizing")

			_, err = a.Compact(context.Background(), "")
			if !errors.Is(err, ErrEmptySummary) {
				t.Fatalf("Compact error = %v, want one wrapping ErrEmptySummary", err)
			}
			if got := llm.callCount(); got != 1 {
				t.Errorf("summarizer called %d time(s) for a terminal %s; want 1 (no retry)", got, tc.reason)
			}
			if !strings.Contains(err.Error(), string(tc.reason)) {
				t.Errorf("error %q does not name the provider's reason %s", err, tc.reason)
			}
		})
	}
}

// The no-infinite-retry property the pending drains depend on is
// unchanged by the in-call retry: a pending checkpoint that fails is
// still cleared, so the next turn does not re-attempt it.
func TestRunPendingCheckpoint_EmptySummaryClearsPendingAnyway(t *testing.T) {
	t.Parallel()
	llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{textlessWithReason(genai.FinishReasonMaxTokens)}}
	a, err := New(llm, WithCheckpointer(NewDefaultCheckpointer()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history to checkpoint")

	a.mu.Lock()
	a.checkpointPending = true
	a.mu.Unlock()
	a.runPendingCheckpoint(context.Background())

	a.mu.Lock()
	pending := a.checkpointPending
	a.mu.Unlock()
	if pending {
		t.Error("checkpointPending still set after an empty-summary failure; the next turn would retry-loop")
	}
	// Drive three more turns' worth of drains: none should call the
	// model, because nothing re-flagged pending.
	for i := 0; i < 3; i++ {
		a.runPendingCheckpoint(context.Background())
	}
	if got := llm.callCount(); got != 1 {
		t.Errorf("summarizer called %d time(s) across four drains; want 1", got)
	}
}

// An empty summary on the AUTOMATIC compaction path must reach an
// attached client, not only the daemon log. The mechanism is a durable
// eventlog row, which the attach broadcaster tails and GET /events
// serves.
//
// Fails on pre-#908 code: no row is written at all.
func TestRunPendingCompaction_EmptySummaryWritesTheFailureRow(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-908-compact")

	llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{textlessWithReason(genai.FinishReasonMaxTokens)}}
	a, err := New(llm,
		WithEventLog(h),
		WithSession("u", "s-908-compact"),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history over the threshold")

	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(context.Background())

	op, reason := findContextReductionRow(t, a)
	if op != wire.ContextReductionCompaction {
		t.Errorf("failure row operation = %q, want %q", op, wire.ContextReductionCompaction)
	}
	if !strings.Contains(reason, "model returned no summary text") {
		t.Errorf("failure row reason = %q, want the summarizer's message", reason)
	}
	if !strings.Contains(reason, string(genai.FinishReasonMaxTokens)) {
		t.Errorf("failure row reason = %q, want the provider's explanation carried verbatim", reason)
	}
}

// Same row on the checkpoint path. Both operations share one summarizer
// and fail the same way; a row for only one of them would read as "the
// other is fine" during an incident where the shared call is broken.
func TestRunPendingCheckpoint_EmptySummaryWritesTheFailureRow(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-908-checkpoint")

	llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{textlessWithReason(genai.FinishReasonSafety)}}
	a, err := New(llm,
		WithEventLog(h),
		WithSession("u", "s-908-checkpoint"),
		WithCheckpointer(NewDefaultCheckpointer()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history to checkpoint")

	a.mu.Lock()
	a.checkpointPending = true
	a.mu.Unlock()
	a.runPendingCheckpoint(context.Background())

	op, reason := findContextReductionRow(t, a)
	if op != wire.ContextReductionCheckpoint {
		t.Errorf("failure row operation = %q, want %q", op, wire.ContextReductionCheckpoint)
	}
	if !strings.Contains(reason, string(genai.FinishReasonSafety)) {
		t.Errorf("failure row reason = %q, want the provider's explanation", reason)
	}
}

// A successful reduction writes no row. A notice channel that fires on
// the happy path is one operators learn to ignore.
func TestRunPendingCompaction_SuccessWritesNoFailureRow(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, "core-agent", "u", "s-908-ok")

	llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{summaryResponse("# Current state\nfine")}}
	a, err := New(llm,
		WithEventLog(h),
		WithSession("u", "s-908-ok"),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history over the threshold")

	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(context.Background())

	if n := countContextReductionRows(t, a); n != 0 {
		t.Errorf("%d failure row(s) written for a successful compaction; want 0", n)
	}
}

// The daemon log stays authoritative too — the row is an addition, not a
// replacement. Not parallel: it captures the global logger.
func TestRunPendingCompaction_EmptySummaryStillLogs(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })

	llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{textlessWithReason(genai.FinishReasonMaxTokens)}}
	a, err := New(llm, WithCompactor(NewDefaultCompactor()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history over the threshold")

	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(context.Background())

	if !strings.Contains(buf.String(), "auto-compaction failed") {
		t.Errorf("compaction failure not surfaced to log; got %q", buf.String())
	}
}

func TestRetryableEmptySummary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		at   summarizerAttempt
		want bool
	}{
		{"no explanation at all", summarizerAttempt{}, true},
		{"bare STOP", summarizerAttempt{finishReason: genai.FinishReasonStop}, true},
		{"OTHER", summarizerAttempt{finishReason: genai.FinishReasonOther}, true},
		{"a reason we don't know", summarizerAttempt{finishReason: "SOME_FUTURE_REASON"}, true},
		{"quota code on the response", summarizerAttempt{errorCode: "RESOURCE_EXHAUSTED"}, true},
		{"MAX_TOKENS", summarizerAttempt{finishReason: genai.FinishReasonMaxTokens}, false},
		{"SAFETY", summarizerAttempt{finishReason: genai.FinishReasonSafety}, false},
		{"terminal on ErrorCode only", summarizerAttempt{errorCode: "RECITATION"}, false},
		{"lowercased terminal reason", summarizerAttempt{errorCode: "safety"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := retryableEmptySummary(tc.at); got != tc.want {
				t.Errorf("retryableEmptySummary(%+v) = %v, want %v", tc.at, got, tc.want)
			}
		})
	}
}

// ---------------------------------------------------------------
// #1234 — built-in suppression and STOP-no-text classification
// ---------------------------------------------------------------

// textlessStop reproduces the #1234 soak response: finish_reason=STOP
// with a part that carries no .Text (e.g. thought-signature-only).
func textlessStop() *adkmodel.LLMResponse {
	return &adkmodel.LLMResponse{
		Content: &genai.Content{
			Role:  genai.RoleModel,
			Parts: []*genai.Part{{ThoughtSignature: []byte("sig")}},
		},
		FinishReason: genai.FinishReasonStop,
		TurnComplete: true,
	}
}

// thoughtOnlyStop reproduces a thinking model that spent its output on
// a Thought: true part and emitted no answer text.
func thoughtOnlyStop() *adkmodel.LLMResponse {
	return &adkmodel.LLMResponse{
		Content: &genai.Content{
			Role:  genai.RoleModel,
			Parts: []*genai.Part{{Text: "internal chain of thought", Thought: true}},
		},
		FinishReason: genai.FinishReasonStop,
		TurnComplete: true,
	}
}

// providerEmptyLLM yields an optional response followed by a provider
// error, matching core-models/dialect/gemini/wrap.go's retryOnceOnEmpty
// flush before yielding ErrEmptyResponse.
type providerEmptyLLM struct {
	mu      sync.Mutex
	flushed *adkmodel.LLMResponse
	err     error
	calls   int
}

func (l *providerEmptyLLM) Name() string { return "provider-empty" }

func (l *providerEmptyLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.mu.Lock()
	l.calls++
	flushed := l.flushed
	err := l.err
	l.mu.Unlock()
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if flushed != nil {
			if !yield(flushed, nil) {
				return
			}
		}
		yield(nil, err)
	}
}

func (*providerEmptyLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func (l *providerEmptyLLM) callCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

// Both Compact and Checkpoint must explicitly suppress server-side
// built-in tools on the summarizer request (models.WithoutBuiltins +
// nil Tools on a non-nil Config), matching /btw and session titling
// (#1234). Without WithoutBuiltins, Gemini injects google_search and
// url_context because the summarizer declares no function tools.
func TestSummarizer_SuppressesBuiltins(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(*Agent) error
	}{
		{"compaction", func(a *Agent) error {
			_, err := a.Compact(context.Background(), "")
			return err
		}},
		{"checkpoint", func(a *Agent) error {
			_, err := a.Checkpoint(context.Background(), "done")
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			llm := &captureLLM{response: "# Current state\nsummarized"}
			a, err := New(llm,
				WithCompactor(NewDefaultCompactor()),
				WithCheckpointer(NewDefaultCheckpointer()),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			plantEvent(t, a, genai.RoleUser, "some history worth summarizing")

			if err := tc.run(a); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			req := llm.lastRequest()
			if req == nil || req.Config == nil {
				t.Fatalf("req.Config is nil; want explicit Config with no tools")
			}
			if len(req.Tools) != 0 || len(req.Config.Tools) != 0 {
				t.Errorf("tools = (%d, %d), want (0, 0)", len(req.Tools), len(req.Config.Tools))
			}
			if req.Config.ToolConfig != nil {
				t.Errorf("req.Config.ToolConfig = %+v, want nil on a tool-less request", req.Config.ToolConfig)
			}
			llm.mu.Lock()
			noBuiltins := append([]bool(nil), llm.noBuiltins...)
			noCache := append([]bool(nil), llm.noPromptCache...)
			llm.mu.Unlock()
			if len(noBuiltins) != 1 || !noBuiltins[0] {
				t.Errorf("noBuiltins = %v, want [true] — WithoutBuiltins must be set on summarizer calls", noBuiltins)
			}
			if len(noCache) != 1 || !noCache[0] {
				t.Errorf("noPromptCache = %v, want [true]", noCache)
			}
		})
	}
}

// End-to-end wire check through the real Gemini and Anthropic facades
// with server-side built-ins ENABLED by default: the HTTP JSON body
// sent for Compact must carry zero tools and no toolConfig (#1234).
// Not parallel: uses t.Setenv for base URL override.
func TestSummarizer_SuppressesBuiltinsThroughCoreModelsFacades(t *testing.T) {
	t.Run("gemini", func(t *testing.T) {
		srv, last := recordingServer(t, "application/json",
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"# Current state\nsummary"}]},"finishReason":"STOP"}]}`)
		t.Setenv("GOOGLE_GEMINI_BASE_URL", srv.URL)
		// Default built-ins ON (GoogleSearch + URLContext).
		p, err := gemini.NewAPIKey("test-key")
		if err != nil {
			t.Fatalf("NewAPIKey: %v", err)
		}
		m, err := p.Model(context.Background(), "gemini-3.7-flash")
		if err != nil {
			t.Fatalf("Model: %v", err)
		}
		a, err := New(m, WithCompactor(NewDefaultCompactor()))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		plantEvent(t, a, genai.RoleUser, "investigate the failing pod")
		if _, err := a.Compact(context.Background(), ""); err != nil {
			t.Fatalf("Compact: %v", err)
		}
		body := last()
		if tools, ok := body["tools"]; ok && tools != nil {
			t.Errorf("Gemini summarizer wire request injected tools = %#v, want omitted", tools)
		}
		if tc, ok := body["toolConfig"]; ok && tc != nil {
			t.Errorf("Gemini summarizer wire request sent toolConfig = %#v, want omitted", tc)
		}
	})

	t.Run("anthropic", func(t *testing.T) {
		srv, last := recordingServer(t, "text/event-stream", `event: message_start
data: {"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"# Current state\nsummary"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}

event: message_stop
data: {"type":"message_stop"}

`)
		t.Setenv(anthropic.EnvBaseURL, srv.URL)
		p, err := anthropic.New("test-key", anthropic.WithWebSearch(true))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		m, err := p.Model(context.Background(), "claude-test")
		if err != nil {
			t.Fatalf("Model: %v", err)
		}
		a, err := New(m, WithCompactor(NewDefaultCompactor()))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		plantEvent(t, a, genai.RoleUser, "investigate the failing pod")
		if _, err := a.Compact(context.Background(), ""); err != nil {
			t.Fatalf("Compact: %v", err)
		}
		body := last()
		if tools, ok := body["tools"]; ok && tools != nil {
			t.Errorf("Anthropic summarizer wire request injected tools = %#v, want omitted", tools)
		}
	})
}

// STOP with non-text parts (thought-signature-only or Thought: true
// reasoning-only) retries once, never persists internal thinking as a
// summary, and classifies as *EmptySummaryError wrapping
// ErrEmptySummary with finish_reason=STOP (#1234).
func TestSummarizer_StopNoTextClassifiedAsEmptySummary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		resp *adkmodel.LLMResponse
	}{
		{"thought_signature_only", textlessStop()},
		{"thought_text_only", thoughtOnlyStop()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{tc.resp}}
			a, err := New(llm, WithCompactor(NewDefaultCompactor()))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			plantEvent(t, a, genai.RoleUser, "history to summarize")

			res, err := a.Compact(context.Background(), "")
			if !errors.Is(err, ErrEmptySummary) {
				t.Fatalf("Compact error = %v (res=%+v), want ErrEmptySummary", err, res)
			}
			var empty *EmptySummaryError
			if !errors.As(err, &empty) {
				t.Fatalf("Compact error %T does not match *EmptySummaryError", err)
			}
			if empty.Detail != "finish_reason=STOP" {
				t.Errorf("Detail = %q, want %q", empty.Detail, "finish_reason=STOP")
			}
			if empty.Attempts != 2 {
				t.Errorf("Attempts = %d, want 2", empty.Attempts)
			}
			if got := llm.callCount(); got != 2 {
				t.Errorf("callCount = %d, want 2 (retried once)", got)
			}
		})
	}
}

// Mixed thinking + answer parts must strip Thought: true text while
// preserving all non-thought answer text in the persisted summary.
func TestSummarizer_MixedThoughtAndTextKeepsOnlyAnswerText(t *testing.T) {
	t.Parallel()
	llm := &emptySummaryLLM{scripted: []*adkmodel.LLMResponse{{
		Content: &genai.Content{
			Role: genai.RoleModel,
			Parts: []*genai.Part{
				{Text: "private reasoning trace", Thought: true},
				{Text: "# Current state\npart one. "},
				{Text: "part two."},
			},
		},
		FinishReason: genai.FinishReasonStop,
		TurnComplete: true,
	}}}
	a, err := New(llm, WithCompactor(NewDefaultCompactor()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history to summarize")

	res, err := a.Compact(context.Background(), "")
	if err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if strings.Contains(res.SummaryText, "private reasoning trace") {
		t.Errorf("SummaryText leaked thought part: %q", res.SummaryText)
	}
	want := "# Current state\npart one. part two."
	if res.SummaryText != want {
		t.Errorf("SummaryText = %q, want %q", res.SummaryText, want)
	}
}

// A bare STOP / candidate-less response that the provider adapter
// converts into models.ErrEmptyResponse (after its own retry) must also
// classify as *EmptySummaryError wrapping ErrEmptySummary, preserve any
// flushed finish_reason detail, and NOT burn another retry on top of
// the adapter's (#1234).
func TestSummarizer_ProviderEmptyResponseClassifiedAsEmptySummary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		flushed    *adkmodel.LLMResponse
		wantDetail string
	}{
		{
			name:       "flushed bare STOP before ErrEmptyResponse",
			flushed:    &adkmodel.LLMResponse{FinishReason: genai.FinishReasonStop, TurnComplete: true},
			wantDetail: "finish_reason=STOP",
		},
		{
			name:       "bare ErrEmptyResponse with no flushed response",
			flushed:    nil,
			wantDetail: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			llm := &providerEmptyLLM{
				flushed: tc.flushed,
				err:     fmt.Errorf("gemini: empty (%w)", models.ErrEmptyResponse),
			}
			a, err := New(llm, WithCompactor(NewDefaultCompactor()))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			plantEvent(t, a, genai.RoleUser, "history to summarize")

			_, err = a.Compact(context.Background(), "")
			if !errors.Is(err, ErrEmptySummary) {
				t.Fatalf("Compact error = %v, want ErrEmptySummary", err)
			}
			if errors.Is(err, models.ErrEmptyResponse) {
				t.Errorf("adapter error leaked through: %v", err)
			}
			var empty *EmptySummaryError
			if !errors.As(err, &empty) {
				t.Fatalf("Compact error %T does not match *EmptySummaryError", err)
			}
			if empty.Detail != tc.wantDetail {
				t.Errorf("Detail = %q, want %q", empty.Detail, tc.wantDetail)
			}
			if got := llm.callCount(); got != 1 {
				t.Errorf("callCount = %d, want 1 (adapter already retried once)", got)
			}
		})
	}
}

// Real Gemini wire test for bare STOP with no parts: core-models'
// emptyTail + retryOnceOnEmpty retries once (2 HTTP calls total) and
// yields models.ErrEmptyResponse after flushing the STOP response;
// Compact must classify that as *EmptySummaryError(finish_reason=STOP)
// without burning a second pair of calls (#1234).
// Not parallel: uses t.Setenv.
func TestSummarizer_GeminiBareStopWireClassifiesAsEmptySummary(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"finishReason":"STOP"}]}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GOOGLE_GEMINI_BASE_URL", srv.URL)

	p, err := gemini.NewAPIKey("test-key")
	if err != nil {
		t.Fatalf("NewAPIKey: %v", err)
	}
	m, err := p.Model(context.Background(), "gemini-3.7-flash")
	if err != nil {
		t.Fatalf("Model: %v", err)
	}
	a, err := New(m, WithCompactor(NewDefaultCompactor()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "history to summarize")

	_, err = a.Compact(context.Background(), "")
	if !errors.Is(err, ErrEmptySummary) {
		t.Fatalf("Compact error = %v, want ErrEmptySummary", err)
	}
	var empty *EmptySummaryError
	if !errors.As(err, &empty) {
		t.Fatalf("Compact error %T does not match *EmptySummaryError", err)
	}
	if empty.Detail != "finish_reason=STOP" {
		t.Errorf("Detail = %q, want %q", empty.Detail, "finish_reason=STOP")
	}
	if got := hits.Load(); got != 2 {
		t.Errorf("HTTP attempts = %d, want 2 (Gemini adapter retry-once, no double retry)", got)
	}
}

// Same bare-STOP wire test through a Gemini-dialect provider profile
// (pkg/models/profiles -> models.Adapt): core-models' llm.ErrEmptyResponse
// must match models.ErrEmptyResponse so both Compact (classified as
// *EmptySummaryError) and runPendingCompaction (immediate mechanical
// fallback on failure 1) work identically on profiles like
// vertex-express or custom Gemini profiles (#1234).
// Not parallel: uses t.Setenv.
func TestSummarizer_GeminiProfileBareStopTriggersImmediateMechanicalFallback(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"finishReason":"STOP"}]}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("TEST_GEMINI_PROFILE_KEY_1234", "test-key")

	cfg := config.DefaultConfig()
	cfg.Model.Provider = "test-gemini-profile-1234"
	cfg.Model.Name = "gemini-3.7-flash"
	cfg.Providers = []profile.Profile{{
		Name:    "test-gemini-profile-1234",
		Extends: "gemini",
		BaseURL: srv.URL,
	}}
	cfg.Providers[0].Auth.Kind = "api_key"
	cfg.Providers[0].Auth.Env = "TEST_GEMINI_PROFILE_KEY_1234"

	p, err := profiles.New(cfg)
	if err != nil {
		t.Fatalf("profiles.New: %v", err)
	}
	m, err := p.Model(context.Background(), cfg.Model.Name)
	if err != nil {
		t.Fatalf("Model: %v", err)
	}
	a, err := New(m, WithCompactor(NewDefaultCompactor()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	plantEvent(t, a, genai.RoleUser, "investigate alert over threshold")

	// 1. Direct Compact classifies bare STOP as *EmptySummaryError in 2 HTTP calls.
	_, err = a.Compact(context.Background(), "")
	if !errors.Is(err, ErrEmptySummary) {
		t.Fatalf("profile Compact error = %v, want ErrEmptySummary", err)
	}
	var empty *EmptySummaryError
	if !errors.As(err, &empty) {
		t.Fatalf("profile Compact error %T does not match *EmptySummaryError", err)
	}
	if empty.Detail != "finish_reason=STOP" {
		t.Errorf("Detail = %q, want %q", empty.Detail, "finish_reason=STOP")
	}
	if got := hits.Load(); got != 2 {
		t.Errorf("HTTP attempts for Compact = %d, want 2", got)
	}

	// 2. Auto-compaction falls back mechanically on the FIRST failure.
	a.mu.Lock()
	a.compactionPending = true
	a.mu.Unlock()
	a.runPendingCompaction(context.Background())

	b := latestBoundaryEvent(t, a)
	if b == nil || b.CustomMetadata[MechanicalCompactionKey] != true {
		t.Fatalf("profile first empty summary boundary = %v, want mechanical boundary", b)
	}
}

// Guard the boundary: transient provider/transport errors must NOT
// classify as ErrEmptySummary so auto-compaction keeps exponential
// backoff for them (#1234).
func TestSummarizer_TransientErrorNotClassifiedAsEmptySummary(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"429 rate limit", errors.New("Error 429, Status: RESOURCE_EXHAUSTED")},
		{"503 overloaded", errors.New("Error 503, Status: UNAVAILABLE")},
		{"network timeout", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			llm := &captureLLM{err: tc.err}
			a, err := New(llm, WithCompactor(NewDefaultCompactor()))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			plantEvent(t, a, genai.RoleUser, "history to summarize")

			_, err = a.Compact(context.Background(), "")
			if err == nil {
				t.Fatal("Compact returned nil error for transient failure")
			}
			if errors.Is(err, ErrEmptySummary) {
				t.Errorf("transient error %v was misclassified as ErrEmptySummary", err)
			}
			var empty *EmptySummaryError
			if errors.As(err, &empty) {
				t.Errorf("transient error %v matched *EmptySummaryError", err)
			}
		})
	}
}

// cancelOnCallLLM cancels the caller's context inside GenerateContent
// and then yields a scripted response/error, simulating a stream that
// ends empty when the operator interrupts or the turn deadline fires.
type cancelOnCallLLM struct {
	mu     sync.Mutex
	cancel func()
	resp   *adkmodel.LLMResponse
	err    error
	calls  int
}

func (l *cancelOnCallLLM) Name() string { return "cancel-on-call" }

func (l *cancelOnCallLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.mu.Lock()
	l.calls++
	cancel := l.cancel
	resp := l.resp
	err := l.err
	l.mu.Unlock()
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if cancel != nil {
			cancel()
		}
		if resp != nil {
			if !yield(resp, nil) {
				return
			}
		}
		if err != nil {
			yield(nil, err)
		}
	}
}

func (*cancelOnCallLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func (l *cancelOnCallLLM) callCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

// A cancelled or deadline-exceeded context during a summarizer call
// whose stream ends empty (or yields models.ErrEmptyResponse) must
// return ctx.Err(), NOT ErrEmptySummary, and must not spend a retry.
func TestSummarizer_CancelledContextDuringEmptyAttemptReturnsContextError(t *testing.T) {
	t.Parallel()
	t.Run("silent empty stream on cancel", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		llm := &cancelOnCallLLM{cancel: cancel, resp: textlessStop()}
		a, err := New(llm, WithCompactor(NewDefaultCompactor()))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		plantEvent(t, a, genai.RoleUser, "history to summarize")

		_, err = a.Compact(ctx, "")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Compact error = %v, want context.Canceled", err)
		}
		if errors.Is(err, ErrEmptySummary) {
			t.Errorf("cancelled summarizer call was misclassified as ErrEmptySummary: %v", err)
		}
		if got := llm.callCount(); got != 1 {
			t.Errorf("callCount = %d, want 1 (must not retry after cancel)", got)
		}
	})

	t.Run("ErrEmptyResponse on cancelled context", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		llm := &cancelOnCallLLM{
			cancel: cancel,
			err:    fmt.Errorf("gemini: empty (%w)", models.ErrEmptyResponse),
		}
		a, err := New(llm, WithCompactor(NewDefaultCompactor()))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		plantEvent(t, a, genai.RoleUser, "history to summarize")

		_, err = a.Compact(ctx, "")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Compact error = %v, want context.Canceled", err)
		}
		if errors.Is(err, ErrEmptySummary) {
			t.Errorf("cancelled ErrEmptyResponse was misclassified as ErrEmptySummary: %v", err)
		}
	})

	t.Run("unexpected EOF on cancelled context", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		llm := &cancelOnCallLLM{
			cancel: cancel,
			err:    io.ErrUnexpectedEOF,
		}
		a, err := New(llm, WithCompactor(NewDefaultCompactor()))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		plantEvent(t, a, genai.RoleUser, "history to summarize")

		_, err = a.Compact(ctx, "")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Compact error = %v, want context.Canceled", err)
		}
		if errors.Is(err, ErrEmptySummary) {
			t.Errorf("cancelled unexpected EOF was misclassified as ErrEmptySummary: %v", err)
		}
	})

	t.Run("silent empty stream on deadline exceeded", func(t *testing.T) {
		t.Parallel()
		var ctx context.Context
		llm := &cancelOnCallLLM{
			cancel: func() { <-ctx.Done() },
			resp:   textlessStop(),
		}
		a, err := New(llm, WithCompactor(NewDefaultCompactor()))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		plantEvent(t, a, genai.RoleUser, "history to summarize")

		var cancel func()
		ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		_, err = a.Compact(ctx, "")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Compact error = %v, want context.DeadlineExceeded", err)
		}
		if errors.Is(err, ErrEmptySummary) {
			t.Errorf("deadline-exceeded summarizer call was misclassified as ErrEmptySummary: %v", err)
		}
	})
}

func findContextReductionRow(t *testing.T, a *Agent) (operation, reason string) {
	t.Helper()
	for _, ev := range allEventLogEvents(t, a) {
		if op, r, ok := wire.ContextReductionFailure(ev); ok {
			return op, r
		}
	}
	t.Fatal("no context-reduction failure row in the event log")
	return "", ""
}

func countContextReductionRows(t *testing.T, a *Agent) int {
	t.Helper()
	n := 0
	for _, ev := range allEventLogEvents(t, a) {
		if _, _, ok := wire.ContextReductionFailure(ev); ok {
			n++
		}
	}
	return n
}

func allEventLogEvents(t *testing.T, a *Agent) []*session.Event {
	t.Helper()
	resp, err := a.eventLog.Service.Get(context.Background(), &session.GetRequest{
		AppName:   a.appName,
		UserID:    a.userID,
		SessionID: a.sessionID,
	})
	if err != nil {
		t.Fatalf("session Get: %v", err)
	}
	var out []*session.Event
	for ev := range resp.Session.Events().All() {
		out = append(out, ev)
	}
	return out
}
