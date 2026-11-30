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

// The summarizer's text-less-response path (#908, #1234).
//
// `model returned no summary text` can arrive by two routes:
//
//  1. A response the Gemini adapter judged usable (core-models
//     dialect/gemini/wrap.go:usable — it carries parts, a non-STOP
//     finish reason, or an error code) that still yields no answer text:
//     a candidate with no parts and MAX_TOKENS / SAFETY / RECITATION, a
//     thought-signature-only or thought-only part, or (before #1234
//     added models.WithoutBuiltins to runSummarizer) a server-side
//     built-in invocation.
//
//  2. A bare STOP or candidate-less response that the Gemini adapter
//     synthesises into models.ErrEmptyResponse after its own single
//     retry (#220). summarizeWithRetry classifies models.ErrEmptyResponse
//     as *EmptySummaryError too (without burning another retry on top of
//     the adapter's), matching /btw in btw.go so every empty-summary
//     shape lands under ErrEmptySummary.
//
// Note what this rules out. A Vertex 429, 5xx, or network timeout
// reaches runSummarizer through the `err != nil` arm without matching
// models.ErrEmptyResponse, stays wrapped as `generate: <err>`, and does
// NOT match ErrEmptySummary.
//
// Three things follow:
//
//   - Suppress server-side built-ins (models.WithoutBuiltins in
//     runSummarizer) so the summarizer cannot invoke google_search /
//     url_context / web_search instead of writing summary prose (#1234).
//
//   - Say why. The provider's explanation is right there on the response
//     and is carried into EmptySummaryError.Detail in the same vocabulary
//     /btw uses (emptyAnswerDetail in btw.go).
//
//   - Retry the ones a retry can fix, and fall back mechanically when
//     summarization still comes back empty. An empty summary with no
//     terminal explanation is retried once inside a single call; an
//     empty summary the provider EXPLAINED with a terminal reason is not
//     retried. On the automatic compaction path (runPendingCompaction),
//     any ErrEmptySummary falls back to mechanical truncation
//     immediately rather than waiting behind a multi-turn backoff (#1234),
//     while transient provider errors still back off exponentially.

package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"google.golang.org/genai"

	adkmodel "google.golang.org/adk/v2/model"

	"github.com/go-steer/core-agent/v3/pkg/models"
)

// ErrEmptySummary is the sentinel every text-less summarizer result
// wraps. Match on it (errors.Is) to tell "the model said nothing" apart
// from a transport, auth, or persistence failure — the callers that
// swallow a failed reduction want to report the two differently, and the
// difference is invisible in a wrapped error string.
var ErrEmptySummary = errors.New("model returned no summary text")

// EmptySummaryError reports a summarizer call that produced no summary
// text — either a completed response carrying no answer text, or a
// provider-synthesized models.ErrEmptyResponse (bare STOP / empty
// candidate list).
//
// Detail is the provider's own explanation, in the vocabulary /btw
// already uses: "finish_reason=STOP", "finish_reason=MAX_TOKENS",
// "error=SAFETY: ...". It is empty when the provider offered none,
// which is itself a signal — that is the unexplained shape, and the
// one this code retries.
//
// Attempts is how many summarizer calls were made before giving up, so a
// reader can tell a retried-and-still-empty failure from one that was
// classified as terminal on the first response and deliberately not
// retried.
type EmptySummaryError struct {
	Operation string
	Detail    string
	Attempts  int
}

func (e *EmptySummaryError) Error() string {
	if e == nil {
		return ErrEmptySummary.Error()
	}
	var b strings.Builder
	b.WriteString("agent: ")
	b.WriteString(e.Operation)
	b.WriteString(": ")
	b.WriteString(ErrEmptySummary.Error())
	if e.Detail != "" {
		b.WriteString(" (")
		b.WriteString(e.Detail)
		b.WriteString(")")
	}
	if e.Attempts > 1 {
		fmt.Fprintf(&b, " after %d attempts", e.Attempts)
	}
	return b.String()
}

func (e *EmptySummaryError) Unwrap() error { return ErrEmptySummary }

// summarizerAttempt is what one summarizer LLM call produced: the text
// (empty when the call is the case this file is about) plus whatever the
// provider said about why there wasn't any.
type summarizerAttempt struct {
	// text is the trimmed concatenation of every text part on every
	// non-partial response in the stream.
	text string

	// detail is the last non-empty emptyAnswerDetail seen — the same
	// "finish_reason=X" / "error=CODE: msg" rendering /btw surfaces.
	detail string

	// finishReason and errorCode are the raw fields detail was rendered
	// from, kept separately because the retry decision is made on them
	// and classifying off a formatted string would be a parser.
	finishReason genai.FinishReason
	errorCode    string
}

// terminalEmptyReasons are the provider explanations for a text-less
// response that re-sending the SAME request cannot change.
//
// The safety family is deterministic over the input: the history that
// tripped a filter trips it again. MAX_TOKENS is a budget statement —
// the same window against the same cap overflows again, and the fix is
// a smaller window or a bigger cap, not another call. MALFORMED_
// FUNCTION_CALL and UNEXPECTED_TOOL_CALL describe a request/tool
// mismatch that a retry reproduces.
//
// Everything absent from this table — including no explanation at all,
// OTHER, and any reason a future provider adds — is treated as
// retryable. That default is deliberate: the cost of a wrong "retryable"
// is one extra summarizer call, capped at one, while the cost of a wrong
// "terminal" is a compaction that never happens on a session heading for
// the context wall.
//
// MAX_TOKENS is the debatable member. With a thinking model the output
// split between thought and answer is not fully deterministic, so a
// retry could produce text where the first call produced only thoughts.
// It is classified terminal anyway because the retry is a full second
// pass over a window that is at ~85% of the context by construction —
// the most expensive call the session makes — for a coin flip, and
// because naming MAX_TOKENS in the log and the eventlog row points at
// the actual fix. Revisit if the reason shows up in the field.
var terminalEmptyReasons = map[string]bool{
	string(genai.FinishReasonSafety):                 true,
	string(genai.FinishReasonRecitation):             true,
	string(genai.FinishReasonBlocklist):              true,
	string(genai.FinishReasonProhibitedContent):      true,
	string(genai.FinishReasonSPII):                   true,
	string(genai.FinishReasonImageSafety):            true,
	string(genai.FinishReasonImageProhibitedContent): true,
	string(genai.FinishReasonImageRecitation):        true,
	string(genai.FinishReasonLanguage):               true,
	string(genai.FinishReasonMalformedFunctionCall):  true,
	string(genai.FinishReasonUnexpectedToolCall):     true,
	string(genai.FinishReasonMaxTokens):              true,
}

// retryableEmptySummary reports whether a second identical call could
// plausibly produce text. See terminalEmptyReasons for the split.
func retryableEmptySummary(at summarizerAttempt) bool {
	for _, reason := range []string{string(at.finishReason), at.errorCode} {
		if reason == "" {
			continue
		}
		if terminalEmptyReasons[strings.ToUpper(strings.TrimSpace(reason))] {
			return false
		}
	}
	return true
}

// summarizeWithRetry runs the summarizer call, retrying ONCE when the
// first call came back with no text and no terminal explanation.
//
// Every attempt's usage is recorded, including a doomed one: a retry is
// real spend and the /stats total (and therefore the cost ceilings that
// read it) must not under-report because the call produced nothing.
//
// A cancelled context ends the loop and returns ctx.Err() rather than
// spending a retry or reporting an empty summary on a caller that has
// already gone away.
func (a *Agent) summarizeWithRetry(ctx context.Context, operation string, req *adkmodel.LLMRequest) (string, error) {
	const maxAttempts = 2
	var last summarizerAttempt
	attempts := 0
	for attempts < maxAttempts {
		attempts++
		at, err := a.summarizeOnce(ctx, req)
		if err != nil {
			if ctx.Err() != nil {
				if errors.Is(err, ctx.Err()) {
					return "", fmt.Errorf("agent: %s: generate: %w", operation, err)
				}
				return "", fmt.Errorf("agent: %s: generate: %w", operation, ctx.Err())
			}
			if errors.Is(err, models.ErrEmptyResponse) {
				// The provider adapter already synthesized and retried a
				// bare empty response (#220, #1234). Classify it as
				// ErrEmptySummary without burning another retry on top
				// of the adapter's, matching AskSideQuestion in btw.go
				// so callers and auto-compaction's immediate mechanical
				// fallback treat every text-less outcome uniformly.
				detail := at.detail
				if detail == "" {
					detail = last.detail
				}
				return "", &EmptySummaryError{Operation: operation, Detail: detail, Attempts: attempts}
			}
			return "", fmt.Errorf("agent: %s: generate: %w", operation, err)
		}
		if at.text != "" {
			if attempts > 1 {
				log.Printf("agent:%s %s: empty summary recovered on retry (attempt %d/%d)",
					a.logSessionSuffix(), operation, attempts, maxAttempts)
			}
			return at.text, nil
		}
		// A stream that ended empty because the caller's context was
		// cancelled or timed out is a cancellation, not an empty summary;
		// returning ErrEmptySummary here would trigger immediate lossy
		// mechanical truncation on an aborted turn.
		if ctx.Err() != nil {
			return "", fmt.Errorf("agent: %s: generate: %w", operation, ctx.Err())
		}
		last = at
		if attempts >= maxAttempts || !retryableEmptySummary(at) {
			break
		}
		log.Printf("agent:%s %s: model returned no summary text (%s) — retrying once",
			a.logSessionSuffix(), operation, emptyDetailOrUnknown(at.detail))
	}
	return "", &EmptySummaryError{Operation: operation, Detail: last.detail, Attempts: attempts}
}

// emptyDetailOrUnknown renders a possibly-absent provider explanation
// for a log line. Absence is the interesting case, so it gets words
// rather than an empty pair of parentheses.
func emptyDetailOrUnknown(detail string) string {
	if detail == "" {
		return "no explanation from the provider"
	}
	return detail
}

// summarizeOnce drives one summarizer LLM call and accumulates its
// non-partial text, its usage, and — for the case where there is no text
// — whatever the provider said about why.
//
// Usage is committed here rather than by the caller so each attempt is
// billed exactly once. The summarizer is a single logical call per
// attempt (one TurnComplete), so the last usage-bearing response wins;
// same shape as the subtask tracker.Append in subtask.go's Run loop.
// Without it, summarizer turns escape /stats accounting (#61) and
// therefore the --max-turn-cost-usd / --max-session-cost-usd ceilings
// from #145.
func (a *Agent) summarizeOnce(ctx context.Context, req *adkmodel.LLMRequest) (summarizerAttempt, error) {
	var out summarizerAttempt
	var b strings.Builder
	var lastIn, lastOut int
	var lastMeta *genai.GenerateContentResponseUsageMetadata
	var lastCustom map[string]any
	var lastModelVersion string
	for resp, err := range a.model.GenerateContent(models.AsSideCall(ctx, "summarizer"), req, false) {
		if err != nil {
			// Record what the failed attempt already burned before
			// bailing — a partial stream that then errors still cost
			// prompt tokens. Return whatever diagnostic detail was
			// already observed (e.g. a flushed finish_reason=STOP
			// preceding models.ErrEmptyResponse).
			a.recordInternalLLMUsage(a.model.Name(), lastModelVersion, lastIn, lastOut, lastMeta, lastCustom)
			return out, err
		}
		if resp != nil && resp.ModelVersion != "" {
			lastModelVersion = resp.ModelVersion
		}
		if resp != nil && resp.UsageMetadata != nil {
			lastIn = int(resp.UsageMetadata.PromptTokenCount)
			lastOut = int(resp.UsageMetadata.CandidatesTokenCount)
			lastMeta = resp.UsageMetadata
			lastCustom = resp.CustomMetadata
		}
		// Capture the explanation BEFORE the content guard below: the
		// shape this whole file is about is a response with a finish
		// reason and no Content at all, which the guard skips.
		if d := emptyAnswerDetail(resp); d != "" {
			out.detail = d
		}
		if resp != nil {
			if resp.FinishReason != "" {
				out.finishReason = resp.FinishReason
			}
			if resp.ErrorCode != "" {
				out.errorCode = resp.ErrorCode
			}
		}
		if resp == nil || resp.Content == nil || resp.Partial {
			continue
		}
		for _, p := range resp.Content.Parts {
			if p != nil && !p.Thought && p.Text != "" {
				b.WriteString(p.Text)
			}
		}
	}
	a.recordInternalLLMUsage(a.model.Name(), lastModelVersion, lastIn, lastOut, lastMeta, lastCustom)
	out.text = strings.TrimSpace(b.String())
	return out, nil
}
