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

package usage

import (
	"context"
	"fmt"
	"iter"
	"strings"

	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/pricing"
)

const (
	// SkipParentUsageMetadataKey marks a subtask event whose spend is
	// attributed to a different session via a tool-response savings
	// sidecar (e.g. the primary agent's MCP digest LLM fallback, #717,
	// #1359) so a session-tree rebuild skips the subtask's own
	// UsageMetadata and does not double-count or mis-bill it.
	SkipParentUsageMetadataKey = "skip_parent_usage"

	// ModelVersionMetadataKey is the CustomMetadata key under which
	// eventlog and BranchInjectingService persist LLMResponse.ModelVersion
	// across ADK database serialization (#1359).
	ModelVersionMetadataKey = "model_version"

	// RequestedModelMetadataKey is the CustomMetadata key under which
	// BranchInjectingService persists a subagent's or subtask's
	// requested model ID across ADK database serialization (#1548), so
	// RebuildTrackerFromEvents falls back to the right requested model
	// when an echoed ModelVersion is unpriced and records when the
	// served model differed from the requested one.
	RequestedModelMetadataKey = "requested_model"

	// BillingBackendMetadataKey is the CustomMetadata key under which
	// BranchInjectingService persists a subagent's billing backend
	// across ADK database serialization (#1359).
	BillingBackendMetadataKey = "billing_backend"

	// toolSavingsResponseKey is the FunctionResponse map key carrying
	// MCP digest savings sidecars (#1359).
	toolSavingsResponseKey = "savings"
)

// RebuildTrackerFromEvents replays a persisted-event stream into t,
// reconstructing the per-turn totals via the same TurnTap.Observe +
// TurnTap.Commit pattern the live turn loop uses. Called on the
// session-resume path (pkg/compose/multi_session.go's ReproduceAgent
// when origin=="resumed") so the newly-minted per-session tracker
// carries the historical totals — including delegated and background
// subagent turns across the session tree (#1359) — instead of starting
// at zero.
//
// Motivation: PR #275 correctly isolated per-session usage.Trackers to
// stop cross-session contamination, but every session-resume path
// (SessionResumer / registry eviction miss / daemon restart) then
// began at zero — the eventlog was intact, but the tracker was fresh.
// The visible bug: /stats and the TUI's status-bar aggregate showed
// "0 in / 0 out / $0.00" for sessions with real historical work.
// Per-turn footers kept working because they replay from live SSE
// events, not from the tracker.
//
// Best-effort semantics:
//
//   - Events missing UsageMetadata: skipped by TurnTap.Observe (safe).
//   - Events with CustomMetadata["skip_parent_usage"] == true: skipped
//     so SkipParentUsage subtasks (such as the shared MCP digest LLM
//     fallback) are not billed to the host session on a session-tree
//     rebuild; the calling session's tool-response "savings" sidecar is
//     replayed instead (#1359).
//   - Model attribution and pricing: resolves served ModelVersion
//     (from ev.ModelVersion or CustomMetadata["model_version"], #1359)
//     before the requested model (CustomMetadata["requested_model"] on
//     child branches, or defaultModel on root events), falling back to
//     the requested model when the echoed ModelVersion is empty or
//     unpriced (#1548).
//   - Child branches (ev.Branch != ""): subtasks ("sub.<name>"),
//     delegated subagents ("<name>"), and background subagents
//     ("bg.<name>") replay via AppendSideUsage so Tracker.Last()
//     remains the root conversation's own turn (#1191, #1203, #1359).
//     Note: if a parked background child session is ever resumed directly
//     via this event-stream fallback (all rows carry Branch != ""), its
//     Tracker.Last() remains empty until its first post-resume turn.
//   - pricingFor returning zero: tracker records tokens but $0.00
//     cost for that model. Downstream cost totals reflect this;
//     operators re-appending after a pricing refresh land the
//     correct cost on the next real turn.
//   - Context cancellation: early return with ctx.Err().
//   - Iterator errors: early return with the error (caller decides
//     whether to fail-open or fail-loud).
//
// Caller MUST invoke this BEFORE wiring tracker.SetOnAppend /
// tracker.SetOnSideAppend (which happens later when an operator
// emitter is attached), otherwise each rebuild AppendUsage /
// AppendSideUsage would fire the callbacks and broadcast N synthetic
// usage-update SSE events. The compose.ReproduceAgent call site
// respects this ordering by construction.
func RebuildTrackerFromEvents(
	ctx context.Context,
	t *Tracker,
	events iter.Seq2[*session.Event, error],
	defaultModel string,
	pricingFor func(model string) Pricing,
) error {
	return RebuildTrackerFromEventsWithResolver(ctx, t, events, defaultModel,
		func(backend, served, requested string) (string, Pricing) {
			return resolveRebuildModelPricing(backend, served, requested, pricingFor)
		})
}

// RebuildTrackerFromEventsWithResolver is RebuildTrackerFromEvents with
// a pair-and-backend-aware pricing resolver. Callers that have access to
// the full pricing catalog (such as compose's event-stream resume path)
// use this so operator overrides on any requested model — root, child
// subagent, approver side_usage, or digest savings — beat builtin exact
// snapshots on replay just as they do on live turns (#1548).
func RebuildTrackerFromEventsWithResolver(
	ctx context.Context,
	t *Tracker,
	events iter.Seq2[*session.Event, error],
	defaultModel string,
	resolve func(backend, served, requested string) (billedModel string, price Pricing),
) error {
	if t == nil {
		return nil
	}
	if resolve == nil {
		resolve = ResolvePricingOn
	}
	// Persisted events differ from live-stream events: the ADK
	// eventlog serialization strips TurnComplete / Partial /
	// FinishReason (all zero-valued in rehydrated events). So the
	// live TurnTap.Commit pattern that keys off TurnComplete can't
	// fire on rebuild.
	//
	// Fortunately, Vertex + ADK only emit UsageMetadata on the
	// FINAL response chunk per model call, and ADK persists the
	// terminal chunk (not intermediates), so every event we see
	// carrying UsageMetadata represents exactly one committed
	// model response — one turn's worth of usage. AppendUsage per
	// UsageMetadata-bearing event reconstructs the tracker's
	// cumulative totals without needing the TurnComplete signal
	// that persistence dropped.
	for ev, err := range events {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if ev == nil {
			continue
		}
		if skipParentUsageFrom(ev.CustomMetadata) {
			continue
		}
		backend := eventBillingBackend(ev)
		if model, u, ok := sideUsageFrom(ev.CustomMetadata); ok {
			u.EventID = ev.ID
			if !ev.Timestamp.IsZero() {
				u.At = ev.Timestamp.UTC()
			}
			billedModel, price := resolve(backend, model, u.RequestedModel)
			t.AppendSideUsage(billedModel, u, price)
			continue
		}
		if ev.Branch == "" {
			replayToolSavings(t, ev, backend, resolve)
		}
		if ev.UsageMetadata == nil {
			continue
		}
		u := TurnUsageFromMetadata(ev.UsageMetadata, ev.CustomMetadata)
		if u.InputTokens == 0 && u.OutputTokens == 0 {
			// Vertex occasionally emits a UsageMetadata block with
			// zero token counts on error paths. Skip — appending
			// would inflate the turn count without adding real cost.
			continue
		}
		// The replayed turn keeps its event's identity and historical
		// timestamp, so a spend ledger seeded from this replay keys each
		// row on the same event ID the live TurnTap would have (#1433)
		// and never counts weeks-old spend against today's rolling 24h
		// daily cost cap (#1275).
		u.EventID = ev.ID
		if !ev.Timestamp.IsZero() {
			u.At = ev.Timestamp.UTC()
		}
		served := eventModelVersion(ev)
		u.ModelVersion = served
		requested := resolveRebuildRequestedModel(ev, served, defaultModel)
		billedModel, price := resolve(backend, served, requested)
		u.RequestedModel = requested
		if ev.Branch != "" {
			t.AppendSideUsage(billedModel, u, price)
		} else {
			t.AppendUsage(billedModel, u, price)
		}
	}
	return nil
}

func eventBillingBackend(ev *session.Event) string {
	if ev == nil || len(ev.CustomMetadata) == 0 {
		return ""
	}
	backend, _ := ev.CustomMetadata[BillingBackendMetadataKey].(string)
	return backend
}

func skipParentUsageFrom(meta map[string]any) bool {
	if len(meta) == 0 {
		return false
	}
	skip, _ := meta[SkipParentUsageMetadataKey].(bool)
	return skip
}

func eventModelVersion(ev *session.Event) string {
	if ev == nil {
		return ""
	}
	if mv := strings.TrimSpace(ev.ModelVersion); mv != "" {
		return mv
	}
	if mv, ok := ev.CustomMetadata[ModelVersionMetadataKey].(string); ok {
		return strings.TrimSpace(mv)
	}
	return ""
}

func resolveRebuildRequestedModel(ev *session.Event, served, defaultModel string) string {
	if ev != nil {
		if rm, ok := ev.CustomMetadata[RequestedModelMetadataKey].(string); ok {
			if rm = strings.TrimSpace(rm); rm != "" {
				return rm
			}
		}
	}
	// On root events defaultModel is the session's requested model. On
	// child/subagent branches defaultModel is the parent's model, so
	// only fall back to it when the event recorded neither
	// requested_model nor model_version (legacy pre-#1359 rows) — never
	// for an unpriced child model (#1434, #1548).
	if ev == nil || ev.Branch == "" || served == "" {
		return defaultModel
	}
	return ""
}

func resolveRebuildModelPricing(backend, served, requested string, pricingFor func(string) Pricing) (string, Pricing) {
	if pricingFor == nil {
		if backend != "" {
			return ResolvePricingOn(backend, served, requested)
		}
		return ResolvePricing(served, requested, func(string) Pricing { return Pricing{} })
	}
	if backend != "" && !pricingForMatchesBackend(pricingFor, backend, served, requested) {
		// When the event explicitly carries a billing backend (e.g. a
		// subagent on a provider other than its parent's), price against
		// that backend authoritatively so an isolated backend's Unpriced
		// answer never leaks back to the parent's rate and a parent with
		// an empty Backend still resolves qualified rows on backend.
		return ResolvePricingOn(backend, served, requested)
	}
	billedModel, price := ResolvePricing(served, requested, pricingFor)
	if served != "" && requested != "" && IsVersionedVariant(served, requested) && billedModel == served && !price.Unpriced {
		// Preserve #1434 + operator overrides (including explicit $0 free
		// alias overrides) for callers of the public
		// RebuildTrackerFromEvents: when pricingFor(served) simply fell
		// through to the default catalog rate while pricingFor(requested)
		// carries a caller-pinned rate or operator override, keep that
		// rate on the served snapshot ID rather than silently dropping to
		// builtin (#1434, #1548).
		pReq := pricingFor(requested)
		if !pReq.Unpriced && samePricingRates(price, PriceOn(price.Backend, served)) {
			if !samePricingRates(pReq, PriceOn(pReq.Backend, requested)) {
				return served, pReq
			}
			if globalCatalog.Load() != nil {
				return ResolvePricingOn(pReq.Backend, served, requested)
			}
		}
	}
	return billedModel, price
}

func samePricingRates(a, b Pricing) bool {
	return a.Unpriced == b.Unpriced &&
		a.InputPerMTok == b.InputPerMTok &&
		a.CachedInputPerMTok == b.CachedInputPerMTok &&
		a.CacheCreationInputPerMTok == b.CacheCreationInputPerMTok &&
		a.CacheCreation1hInputPerMTok == b.CacheCreation1hInputPerMTok &&
		a.OutputPerMTok == b.OutputPerMTok &&
		sameLongContext(a.LongContext, b.LongContext)
}

func sameLongContext(a, b *pricing.LongContext) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func pricingForMatchesBackend(pricingFor func(string) Pricing, backend, served, requested string) bool {
	for _, candidate := range []string{served, requested} {
		if candidate == "" {
			continue
		}
		if strings.EqualFold(pricingFor(candidate).Backend, backend) {
			return true
		}
	}
	return false
}

// replayToolSavings restores the calling session's token and dollar
// spend from MCP digest "savings" sidecars via AppendSideUsage (#1359).
// Only invoked on root-session events (ev.Branch == "") because during
// live execution a delegated subagent's Inner agent has a nil tracker
// and does not bill its own MCP digest savings to the parent (#1434).
// It deliberately does NOT call AppendDigestSavings: in
// WithoutSessionLabels mode, aggregatedObserver.retiredDigest retains
// evicted sessions' digest-cost baseline across lazy resume
// (pkg/usage/metrics.go), so replaying into DigestSavings here would
// double-count core_agent.digest.subagent.cost_usd.
func replayToolSavings(t *Tracker, ev *session.Event, backend string, resolve func(backend, served, requested string) (string, Pricing)) {
	if t == nil || ev == nil || ev.Content == nil || ev.Partial {
		return
	}
	for i, p := range ev.Content.Parts {
		rec, ok := extractSavingsRecordFromPart(p, backend, resolve)
		if !ok {
			continue
		}
		if (rec.SubagentModel != "" || rec.SubagentRequestedModel != "") && (rec.SubagentInputTokens > 0 || rec.SubagentOutputTokens > 0) {
			u := rec.SubagentTurn()
			// One event can carry several sidecars, so the part index
			// keeps each one's ledger key distinct (#1433).
			if ev.ID != "" {
				u.EventID = fmt.Sprintf("%s:savings:%d", ev.ID, i)
			}
			if !ev.Timestamp.IsZero() {
				u.At = ev.Timestamp.UTC()
			}
			billedModel, price := resolve(backend, rec.SubagentModel, rec.SubagentRequestedModel)
			u.RequestedModel = rec.SubagentRequestedModel
			t.AppendSideUsage(billedModel, u, price)
		}
	}
}

func extractSavingsRecordFromPart(p *genai.Part, backend string, resolve func(backend, served, requested string) (string, Pricing)) (DigestSavingsRecord, bool) {
	if p == nil || p.FunctionResponse == nil {
		return DigestSavingsRecord{}, false
	}
	raw, ok := p.FunctionResponse.Response[toolSavingsResponseKey].(map[string]any)
	if !ok {
		return DigestSavingsRecord{}, false
	}
	path, _ := raw["path"].(string)
	if path == "" {
		return DigestSavingsRecord{}, false
	}
	origTokens := intField(raw["original_tokens_est"])
	digestTokens := intField(raw["digest_tokens_est"])
	subModel, _ := raw["subagent_model"].(string)
	subRequested, _ := raw["subagent_requested_model"].(string)
	rec := DigestSavingsRecord{
		Path:                               path,
		ParentTokensSaved:                  origTokens - digestTokens,
		SubagentModel:                      subModel,
		SubagentRequestedModel:             subRequested,
		SubagentInputTokens:                intField(raw["subagent_input_tokens"]),
		SubagentOutputTokens:               intField(raw["subagent_output_tokens"]),
		SubagentCachedInputTokens:          intField(raw["subagent_cached_input_tokens"]),
		SubagentCacheCreationInputTokens:   intField(raw["subagent_cache_creation_input_tokens"]),
		SubagentCacheCreation1hInputTokens: intField(raw["subagent_cache_creation_1h_input_tokens"]),
		SubagentThoughtsTokens:             intField(raw["subagent_thoughts_tokens"]),
	}
	if subModel != "" || subRequested != "" {
		_, price := resolve(backend, subModel, subRequested)
		rec.SubagentCostUSD = price.CostUSDForTurn(rec.SubagentTurn())
	}
	return rec, true
}
