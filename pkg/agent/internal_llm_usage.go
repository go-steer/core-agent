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
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// recordInternalLLMUsage rolls one internal-LLM call's token usage
// into the agent's tracker so /stats, /context, and the
// --max-turn-cost-usd / --max-session-cost-usd ceilings (see
// cost_ceiling.go and #145) see it. "Internal" here means an
// agent-driven LLM call that doesn't go through Agent.Run — today
// that's runSummarizer (compaction + checkpoint) and AskSideQuestion
// (the /btw flow). The original gap was reported as #61.
//
// Internal call sites invoke an LLM directly (one TurnComplete per call
// — no tool loop), so the caller's pattern is "capture last
// UsageMetadata and ModelVersion during the stream, call this helper
// after the loop", mirroring subtask.go's Run loop. requestedModel
// identifies the model the caller asked for (defaulting to
// a.model.Name() when empty, while callers like session title
// generation pass their dedicated model's Name()); servedModel is the
// provider's echoed ModelVersion, resolved served-first via
// a.resolvePrice (#1548).
//
// No-ops when the tracker isn't wired (tests / hand-constructed
// agents) or when both token counts are zero (some providers report
// usage only on the final response and may leave it empty on
// failure paths). The metadata argument may be nil for callers that
// don't have access to the full breakdown; cached/thoughts/tool-use
// then default to zero and the caller silently loses the cache
// attribution — no cost regression because CostUSDWithCache falls back
// to InputPerMTok when cached is zero.
//
// custom is the same response's CustomMetadata, carrying the cache-WRITE
// bucket genai's usage struct has no field for (#263). Passing it
// matters most here: the summarizer's prompt is the whole conversation,
// which makes compaction the single largest cache-write of a session.
// Dropping it would price the identical Anthropic turn differently
// depending on whether it arrived via Agent.Run or runSummarizer.
func (a *Agent) recordInternalLLMUsage(requestedModel, servedModel string, promptTokens, completionTokens int, meta *genai.GenerateContentResponseUsageMetadata, custom map[string]any) {
	if a == nil {
		return
	}
	if promptTokens <= 0 && completionTokens <= 0 {
		return
	}
	if requestedModel == "" && a.model != nil {
		requestedModel = a.model.Name()
	}
	if requestedModel == "" && servedModel == "" {
		return
	}
	if servedModel == "" && len(custom) > 0 {
		if mv, ok := custom[usage.ModelVersionMetadataKey].(string); ok {
			servedModel = mv
		}
	}
	turnUsage := usage.TurnUsageFromMetadata(meta, custom)
	if turnUsage.InputTokens == 0 {
		turnUsage.InputTokens = promptTokens
	}
	if turnUsage.OutputTokens == 0 {
		turnUsage.OutputTokens = completionTokens
	}
	billedModel, rate := a.resolvePrice(servedModel, requestedModel)
	turnUsage.ModelVersion = servedModel
	turnUsage.RequestedModel = requestedModel
	cost := rate.CostUSDForTurn(turnUsage)
	a.mu.Lock()
	a.internalInputTokens += turnUsage.InputTokens
	a.internalOutputTokens += turnUsage.OutputTokens
	a.internalCostUSD += cost
	a.mu.Unlock()
	// Record internal calls (compaction summarizer, checkpoint, /btw,
	// session title) via AppendSideUsage so totals, per-model breakdowns,
	// cost ceilings, and the spend ledger capture them without clobbering
	// the conversation's Last(), context gauge, or model tier (#1298).
	if a.tracker != nil {
		a.tracker.AppendSideUsage(billedModel, turnUsage, rate)
	}
	for _, st := range a.sideUsageTrackers {
		if st != nil && st != a.tracker {
			st.AppendSideUsage(billedModel, turnUsage, rate)
		}
	}
}

// InternalLLMUsage reports the cumulative input tokens, output tokens,
// and billed USD cost of internal LLM calls made directly by this Agent
// outside Agent.Run's event stream (compaction summarizer, checkpoint,
// side-question, and session-title calls, #1298). Multi-turn drivers
// such as pkg/agent/autonomous snapshot this O(1) counter across turns
// so RunResult and WithMaxCost include the agent's own internal spend
// without scanning shared usage.Tracker histories or counting sibling
// sessions.
func (a *Agent) InternalLLMUsage() (inputTokens, outputTokens int, costUSD float64) {
	if a == nil {
		return 0, 0, 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.internalInputTokens, a.internalOutputTokens, a.internalCostUSD
}
