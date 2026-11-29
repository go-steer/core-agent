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

// Per-agent observer for digest-wrap savings on tool responses.
//
// Background (2026-07-18): the original savings-accumulator wiring
// (PR #290) plumbed `DigestOptions.OnResult` in main.go to increment
// the *process-level* `usage.Tracker`. That works in single-session
// mode where the daemon has one tracker. In multi-session mode each
// on-demand session gets its own `usage.Tracker` (`multi_session.go`),
// and `agent.ContextStats().DigestSavings` reads the *session-scoped*
// tracker — which never sees the OnResult callbacks, because those
// still fire against the process-level one captured in the closure
// at mcp.Build time.
//
// Fix (option B, chosen 2026-07-18 in a demo debug session): read the
// savings data from the tool-result event itself, on the agent's
// event-tapping goroutine. The `savings` sidecar already rides on
// `FunctionResponse.Response` (that's how core-tui renders the
// per-tool chip), so no new plumbing is required at the digest layer.
// Each session's agent observes its own tool results, extracts the
// sidecar, computes any subagent cost against the layered pricing
// catalog, and appends to the *session's* tracker. Multi-session and
// single-session both behave identically.

package agent

import (
	"fmt"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// toolSavingsResponseKey is the well-known sidecar key core-agent's
// MCP digest wrap stamps on every wrapped tool response. Duplicated
// (not imported) from `pkg/mcp` to keep `pkg/agent` from taking a
// dependency on `pkg/mcp` — the sidecar is a wire contract, not an
// API. Matches `pkg/mcp/digest_wrap.go`'s outbound map key AND the
// `toolSavingsResponseKey` used by core-tui's `tool_savings.go`
// consumer.
const toolSavingsResponseKey = "savings"

// observeToolSavings walks a session.Event for FunctionResponse parts
// carrying a digest `savings` sidecar and appends each one to the
// agent's usage.Tracker. Cheap and additive — no-op when the event
// isn't a tool result, or when the response has no sidecar (single-
// tool built-ins that skip the wrap layer, MCP servers with
// `agentic_never: true`).
//
// Cost math for the agentic path resolves subagent pricing via the
// process-installed catalog (`usage.SetCatalog`) on this agent's
// billing backend (WithBillingBackend): the digest model is built from
// the same provider as the agent it serves, so it bills on the same
// rows. The per-Agent value has no config handle, so the backend, not
// a cfg, names them.
//
// Called from the per-turn event-tap in Agent.Run (alongside
// watchdog + onEvent observers) so multi-session, single-session, and
// autonomous k8s-event-injected sessions all populate their local
// tracker uniformly. Replaces the per-process
// `DigestOptions.OnResult` wiring from PR #290 which only worked in
// single-session mode.
// Partial events are skipped for the same reason the watchdog skips
// them (#915) and the hook dispatcher does (#926): the streaming
// aggregator can hand the tap the same part twice, and a double append
// here is a double *bill*. Today it cannot happen — tool results are
// emitted by handleFunctionCalls, which never runs on a partial
// response, so no FunctionResponse rides one — which is precisely why
// the guard belongs here rather than in a test nobody will write when
// that stops being true.
func (a *Agent) observeToolSavings(ev *session.Event) {
	if a == nil || a.tracker == nil || ev == nil || ev.Content == nil || ev.Partial {
		return
	}
	for i, p := range ev.Content.Parts {
		rec, ok := extractSavingsRecordWith(p, a.resolvePrice)
		if !ok {
			continue
		}
		a.tracker.AppendDigestSavings(rec)
		var eventID string
		if ev.ID != "" {
			eventID = fmt.Sprintf("%s:savings:%d", ev.ID, i)
		}
		a.chargeDigestSubagentWithEventID(rec, eventID)
	}
}

// chargeDigestSubagent bills an agentic-wrap digest to THIS session —
// the one whose tool call triggered it.
//
// AppendDigestSavings alone is not enough. It accumulates into the
// tracker's separate `digestSavings` block, and Totals() walks only
// `turns` — so the digest's spend never reached the session's totals
// and never counted against its cost ceiling
// (maybeEnforceCostCeiling reads Totals().CostUSD).
//
// Meanwhile the subtask itself runs on the primary agent, because the
// MCP wrap's LLMFallback closure is bound at boot. Before #717 that
// side did the roll-up, so the charge landed as real turns on the
// primary session regardless of who caused it. RunSubtask now sets
// SkipParentUsage there, and this is the other half: the calling
// agent appends the turn to its own tracker.
//
// Exactly one of the two fires for any given digest, in both
// single-session and multi-session mode, so there is no double count.
//
// Structural and passthrough paths carry no subagent model and are
// skipped — they spend no tokens.
func (a *Agent) chargeDigestSubagent(rec usage.DigestSavingsRecord) {
	a.chargeDigestSubagentWithEventID(rec, "")
}

func (a *Agent) chargeDigestSubagentWithEventID(rec usage.DigestSavingsRecord, eventID string) {
	if rec.SubagentModel == "" && rec.SubagentRequestedModel == "" {
		return
	}
	if rec.SubagentInputTokens <= 0 && rec.SubagentOutputTokens <= 0 {
		return
	}
	// The full turn, cache buckets included. Building a TurnUsage with
	// both buckets zeroed billed every input token at the uncached
	// rate — on Anthropic that is off by up to 25% in whichever
	// direction the dominant bucket points, and it moved
	// --max-session-cost-usd by the same margin, because
	// maybeEnforceCostCeiling reads these totals (#771).
	u := rec.SubagentTurn()
	u.EventID = eventID
	billedModel, rate := a.resolvePrice(rec.SubagentModel, rec.SubagentRequestedModel)
	u.RequestedModel = rec.SubagentRequestedModel
	// Side usage (#1191): the summarizer's prompt is one tool result,
	// not the conversation, so it must not become Last() — that would
	// report its input as the context fill, look the window up by the
	// small digest model, and drop the #975 pending estimate. Its cost
	// still lands in Totals, which is what the ceilings read.
	a.tracker.AppendSideUsage(billedModel, u, rate)
	a.recordSubtaskUsage(rec.SubagentInputTokens, rec.SubagentOutputTokens, rec.SubagentCostUSD)
}

// extractSavingsRecord pulls a DigestSavingsRecord out of one Content
// Part. Returns (_, false) when the part isn't a function response,
// has no response map, or has no `savings` sidecar — the common cases
// on non-wrapped tools + built-ins.
//
// SubagentCostUSD resolves at extraction time against the layered
// pricing catalog, on backend (the agent's billing backend; "" for the
// process one). Zero on structural / passthrough paths where
// SubagentModel is empty (which is the shipped default until the
// operator opts in via `--mcp-agentic-wrap-llm`).
//
// Type tolerance mirrors core-tui's `resolveToolSavings` — numeric
// values arrive as float64 through JSON, int / int64 in-process.
// Both accepted; unknown shapes are silently dropped so a malformed
// sidecar can't crash the tap goroutine.
func extractSavingsRecord(p *genai.Part, backend string) (usage.DigestSavingsRecord, bool) {
	return extractSavingsRecordWith(p, func(served, requested string) (string, usage.Pricing) {
		return usage.ResolvePricingOn(backend, served, requested)
	})
}

func extractSavingsRecordWith(p *genai.Part, resolveFn func(served, requested string) (string, usage.Pricing)) (usage.DigestSavingsRecord, bool) {
	if p == nil || p.FunctionResponse == nil {
		return usage.DigestSavingsRecord{}, false
	}
	raw, ok := p.FunctionResponse.Response[toolSavingsResponseKey].(map[string]any)
	if !ok {
		return usage.DigestSavingsRecord{}, false
	}
	path, _ := raw["path"].(string)
	if path == "" {
		return usage.DigestSavingsRecord{}, false
	}
	origTokens := savingsIntField(raw, "original_tokens_est")
	digestTokens := savingsIntField(raw, "digest_tokens_est")
	subModel, _ := raw["subagent_model"].(string)
	subRequested, _ := raw["subagent_requested_model"].(string)
	subIn := savingsIntField(raw, "subagent_input_tokens")
	subOut := savingsIntField(raw, "subagent_output_tokens")
	subCachedIn := savingsIntField(raw, "subagent_cached_input_tokens")
	subCacheWrite := savingsIntField(raw, "subagent_cache_creation_input_tokens")
	subCacheWrite1h := savingsIntField(raw, "subagent_cache_creation_1h_input_tokens")
	subThoughts := savingsIntField(raw, "subagent_thoughts_tokens")

	rec := usage.DigestSavingsRecord{
		Path:                               path,
		ParentTokensSaved:                  origTokens - digestTokens,
		SubagentModel:                      subModel,
		SubagentRequestedModel:             subRequested,
		SubagentInputTokens:                subIn,
		SubagentOutputTokens:               subOut,
		SubagentCachedInputTokens:          subCachedIn,
		SubagentCacheCreationInputTokens:   subCacheWrite,
		SubagentCacheCreation1hInputTokens: subCacheWrite1h,
		SubagentThoughtsTokens:             subThoughts,
	}
	if subModel != "" || subRequested != "" {
		billedModel, rate := resolveFn(subModel, subRequested)
		rec.SubagentModel = billedModel
		if rec.SubagentRequestedModel == billedModel {
			rec.SubagentRequestedModel = ""
		}
		// CostUSDForTurn, not CostUSD. CostUSD takes (in, out) and
		// bills the whole prompt at the base input rate; this path is
		// the session's ledger and its cost ceiling, so it has to use
		// the same single definition of turn cost as everything else
		// (#263, #771). A sidecar from an older producer carries no
		// buckets, which prices identically to the old behaviour —
		// correctly, since a turn with no cache activity has none.
		rec.SubagentCostUSD = rate.CostUSDForTurn(rec.SubagentTurn())
	}
	return rec, true
}

// savingsIntField pulls an integer out of the sidecar map. Handles
// the three shapes numeric values arrive as: int (in-process), int64
// (in-process, some producers), float64 (JSON-decoded). Returns 0 on
// unknown / missing / wrong type — safe default for token counts.
func savingsIntField(m map[string]any, key string) int {
	switch v := m[key].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	}
	return 0
}
