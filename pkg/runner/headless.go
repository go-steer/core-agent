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

// Package runner drives the agent through a real conversation —
// either a single one-shot prompt (Headless) or a multi-turn stdin
// REPL (REPL). Both share an Agent under the hood and route partial
// text + tool-call summaries through the same streaming consumer.
package runner

import (
	"context"
	"fmt"
	"io"
	"iter"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// Exit codes — kept distinct so CI can disambiguate failure modes.
const (
	ExitOK          = 0
	ExitAgentError  = 1
	ExitConfigError = 2
)

// Headless executes prompt against m and streams the assistant's text
// to stdout as partial events arrive. Tool-call summaries are written
// to stderr as one line per call. Returns an exit code suitable for
// os.Exit.
//
// agentOpts lets the caller pass extra agent.Options (typically
// WithTools, WithToolsets, WithSystemInstructionPrefix). Pass nil for
// no tools and the default instruction.
//
// tracker (optional) records per-turn usage; when supplied, the caller
// can write a summary using its totals after Headless returns. Pass
// nil to skip accounting.
//
// eventsOpts forwards through to WriteEvents (e.g. WithColor) so
// callers can opt into ANSI styling without reaching into the
// formatter directly.
//
// A trailing newline is always added to stdout when at least one chunk
// was written, so shell pipelines see a clean terminator.
func Headless(ctx context.Context, m adkmodel.LLM, prompt string, stdout, stderr io.Writer, tracker *usage.Tracker, pricing usage.Pricing, agentOpts []agent.Option, eventsOpts ...EventsOption) (int, error) {
	if prompt == "" {
		return ExitConfigError, fmt.Errorf("runner: prompt is required")
	}

	a, err := agent.New(m, agentOpts...)
	if err != nil {
		return ExitAgentError, err
	}
	defer func() { _ = a.EndSession(context.Background()) }()

	// Default the `asst › ` prefix to TTY-detection on stdout so piped
	// `-p` invocations receive raw assistant text without a chat sigil
	// (#1379). Prepending lets an explicit WithPrefix(...) in eventsOpts
	// still override when a caller wants it.
	mergedOpts := append([]EventsOption{WithPrefix(IsTerminal(stdout))}, eventsOpts...)
	return streamTurn(ctx, a, m, prompt, stdout, stderr, tracker, pricing, mergedOpts)
}

// streamTurn is the shared one-turn driver used by Headless and REPL.
// Wraps the agent's event iterator so per-turn usage lands in tracker
// via the shared TurnTap discipline (overwrite-per-event, commit-once-
// per-TurnComplete, reset between turns — see pkg/usage.TurnTap), then
// hands the wrapped iterator to WriteEvents (or writeJSONTurn when a
// structured output format is selected) for formatting.
func streamTurn(ctx context.Context, a *agent.Agent, m adkmodel.LLM, prompt string, stdout, stderr io.Writer, tracker *usage.Tracker, pricing usage.Pricing, eventsOpts []EventsOption) (int, error) {
	cfg := eventsConfigFromOpts(eventsOpts)
	effectiveTracker := tracker
	if effectiveTracker == nil && (cfg.format == OutputFormatJSON || cfg.format == OutputFormatStreamJSON) {
		effectiveTracker = usage.NewTracker()
	}
	// Headless's -p prompt and the REPL's typed lines are the
	// operator's own words, the auto-mode approver's task (#1175). A
	// REPL wake turn arrives here with an empty prompt and adds none.
	events := tapTrackerForAgent(a.Run(agent.WithOperatorTask(ctx, prompt), prompt), a, effectiveTracker, m.Name(), pricing)
	if cfg.format == OutputFormatJSON || cfg.format == OutputFormatStreamJSON {
		if err := writeJSONTurn(tapMessages(events, cfg.onMessage()), stdout, effectiveTracker, m.Name(), cfg.format); err != nil {
			return ExitAgentError, fmt.Errorf("runner: agent run: %w", err)
		}
		return ExitOK, nil
	}
	if err := WriteEvents(events, stdout, stderr, eventsOpts...); err != nil {
		return ExitAgentError, fmt.Errorf("runner: agent run: %w", err)
	}
	return ExitOK, nil
}

// tapTracker wraps an event iterator so per-turn usage is appended to
// tracker exactly once per TurnComplete. Events pass through unchanged
// so WriteEvents (an opaque consumer) sees the raw stream. A nil
// tracker makes the wrapper a straight passthrough.
//
// The rate is re-resolved per turn rather than taken from the pricing
// argument, so a `/pricing refresh` mid-session bills at the new rate
// instead of the one captured at startup (#930). This tap serves the
// REPL as well as one-shot headless — replCore drives every turn
// through streamTurn — so the stale window was the whole life of an
// interactive session, not a single prompt. pricing stays the fallback
// for callers with no installed catalog; see usage.ResolvePricingRefreshed.
func tapTracker(events iter.Seq2[*session.Event, error], tracker *usage.Tracker, modelName string, pricing usage.Pricing) iter.Seq2[*session.Event, error] {
	return tapTrackerForAgent(events, nil, tracker, modelName, pricing)
}

func tapTrackerForAgent(events iter.Seq2[*session.Event, error], a *agent.Agent, tracker *usage.Tracker, modelName string, pricing usage.Pricing) iter.Seq2[*session.Event, error] {
	return func(yield func(*session.Event, error) bool) {
		var tap usage.TurnTap
		for ev, err := range events {
			tap.Observe(ev)
			if u, ok := tap.Commit(ev); ok && tracker != nil {
				billedModel, rate := resolveRunnerPricing(a, pricing, u.ModelVersion, modelName)
				u.RequestedModel = modelName
				tracker.AppendUsage(billedModel, u, rate)
			}
			if !yield(ev, err) {
				return
			}
		}
	}
}

func resolveRunnerPricing(a *agent.Agent, fallback usage.Pricing, served, requested string) (string, usage.Pricing) {
	if fallback.Backend == "" && a != nil {
		fallback.Backend = a.BillingBackend()
	}
	if a != nil {
		if cat := a.PricingCatalog(); cat != nil {
			return usage.ResolvePricingOnCatalog(cat, fallback.Backend, served, requested)
		}
	}
	return usage.ResolvePricingRefreshed(served, requested, fallback)
}

// WriteSummary emits a one-line usage tally suitable for shell
// pipelines / CI logs. No-op when no turns were recorded.
//
// When the resolved pricing for the model used during the session
// is zero (e.g. a custom / fine-tuned variant not in the built-in
// rate table and without a cfg.Model.Pricing override), we surface
// "$—" rather than "$0.0000" — the latter implied "free", which is
// misleading and historically confusing for operators who actually
// spent money.
func WriteSummary(w io.Writer, t *usage.Tracker, modelID string) {
	if t == nil {
		return
	}
	tot := t.Totals()
	if tot.Turns == 0 {
		return
	}
	cost := fmt.Sprintf("$%.4f", tot.CostUSD)
	if tot.CostUSD == 0 && (tot.InputTokens > 0 || tot.OutputTokens > 0) {
		cost = "$— (pricing not configured for this model)"
	}
	fmt.Fprintf(w, "core-agent: %d turn(s) · ↑%d ↓%d tokens · %s (%s)%s\n",
		tot.Turns, tot.InputTokens, tot.OutputTokens, cost, modelID, thinkingSegment(tot.ThoughtsTokens))
}

// thinkingSegment names the reasoning tokens a provider reported
// separately from its output (Gemini's thoughtsTokenCount). They are
// additive to ↓ and billed at the output rate, so without this the
// dollar figure includes spend the arrows do not show — one measured
// agentic turn spent 6,449 of them.
//
// Appended at the END of the line, after the model, rather than beside
// ↓ where it reads most naturally: this line is documented as suitable
// for shell pipelines, and a pattern written against
// `↓N tokens · $X (model)` keeps matching. Empty when zero, which is
// every Anthropic turn — Anthropic bills thinking inside output_tokens
// and reports no separate count, so there is nothing to add. Totals
// spans every row in the tracker, so an Anthropic parent that routes a
// subtask or the digest summarizer to Gemini does print it: those
// thoughts are real spend and are not inside ↓, so that is correct
// rather than a double count.
func thinkingSegment(thoughts int) string {
	if thoughts <= 0 {
		return ""
	}
	return fmt.Sprintf(" · +%d thinking tokens (billed as output)", thoughts)
}
