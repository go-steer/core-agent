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

package attachadapter

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"math"
	"reflect"
	"sort"
	"strings"
	"testing"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/attach"
	"github.com/go-steer/core-agent/v3/pkg/auth"
	"github.com/go-steer/core-agent/v3/pkg/models/mock"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// newEchoAgent constructs a real agent against the mock echo model —
// the same shape hosts wrap with New().
func newEchoAgent(t *testing.T, opts ...agent.Option) *agent.Agent {
	t.Helper()
	provider := mock.NewEcho()
	m, err := provider.Model(context.Background(), "echo")
	if err != nil {
		t.Fatalf("model: %v", err)
	}
	a, err := agent.New(m, opts...)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	return a
}

func TestAdapter_Registrant_ForwardsIdentity(t *testing.T) {
	t.Parallel()
	a := newEchoAgent(t, agent.WithSession("u-1", "s-1"))
	ad := New(a)
	if ad.Agent() != a {
		t.Fatalf("Agent() = %p, want the wrapped agent %p", ad.Agent(), a)
	}
	if ad.AppName() != a.AppName() || ad.UserID() != "u-1" || ad.SessionID() != "s-1" {
		t.Errorf("Registrant triple = (%s,%s,%s), want (%s,u-1,s-1)",
			ad.AppName(), ad.UserID(), ad.SessionID(), a.AppName())
	}
	// The adapter is what hosts register — it must satisfy Registrant
	// against a live registry, not just the compile-time assertion.
	reg := attach.NewSessionRegistry()
	if _, err := reg.Register(ad); err != nil {
		t.Fatalf("Register(adapter): %v", err)
	}
}

func TestAdapter_AttachReload_NotRegistered_ReturnsSentinel(t *testing.T) {
	t.Parallel()
	ad := New(newEchoAgent(t))
	resp := ad.AttachReload(context.Background())
	if resp.Memory || resp.Skills || resp.MCP {
		t.Errorf("AttachReload without reloader: surface flags = %+v, want all false", resp)
	}
	if len(resp.Errors) == 0 || !strings.Contains(resp.Errors[0], attach.ErrCapabilityNotRegistered.Error()) {
		t.Errorf("AttachReload without reloader: errors = %v, want one containing %q",
			resp.Errors, attach.ErrCapabilityNotRegistered.Error())
	}
}

func TestAdapter_AttachReload_Wired_DelegatesToClosure(t *testing.T) {
	t.Parallel()
	called := false
	ad := New(newEchoAgent(t), WithReloader(func(_ context.Context) attach.ReloadResponse {
		called = true
		return attach.ReloadResponse{Memory: true, Skills: true, MCP: false, Errors: []string{"mcp: not yet"}}
	}))
	resp := ad.AttachReload(context.Background())
	if !called {
		t.Fatal("AttachReload: closure was not invoked")
	}
	if !resp.Memory || !resp.Skills || resp.MCP {
		t.Errorf("AttachReload: got %+v, want Memory=true Skills=true MCP=false", resp)
	}
	if len(resp.Errors) != 1 || resp.Errors[0] != "mcp: not yet" {
		t.Errorf("AttachReload: errors = %v, want [\"mcp: not yet\"]", resp.Errors)
	}
}

// TestAttachUsage_CachedFieldsAndPerTurn is the on-the-wire spec test
// for issue #222: /sessions/<id>/usage must expose cached vs uncached
// input tokens, cost-usd + a counterfactual "if nothing had cached"
// reference, and one entry per model call in a per_turn array.
func TestAttachUsage_CachedFieldsAndPerTurn(t *testing.T) {
	t.Parallel()
	tr := usage.NewTracker()
	// Rates match builtin gemini-3.5-flash ($1.50/$0.15/$9.00) so the
	// numbers are the same operators will see against a real Vertex
	// session; the reference-cost check depends on PriceFor resolving
	// against the same builtin entry.
	p := usage.Pricing{InputPerMTok: 1.50, CachedInputPerMTok: 0.15, OutputPerMTok: 9.00}

	// Turn 1: cold. No cache.
	tr.AppendUsage("gemini-3.5-flash", usage.TurnUsage{
		InputTokens:  10_000,
		OutputTokens: 500,
	}, p)
	// Turn 2: warm. 8k of the 10k input from cache.
	tr.AppendUsage("gemini-3.5-flash", usage.TurnUsage{
		InputTokens:       10_000,
		CachedInputTokens: 8_000,
		OutputTokens:      500,
	}, p)

	ad := New(newEchoAgent(t, agent.WithUsageTracker(tr)))
	info := ad.AttachUsage()

	// Overall aggregates.
	if info.Overall.Turns != 2 {
		t.Errorf("Overall.Turns = %d, want 2", info.Overall.Turns)
	}
	if info.Overall.InputTokens != 20_000 {
		t.Errorf("Overall.InputTokens = %d, want 20_000", info.Overall.InputTokens)
	}
	if info.Overall.InputTokensCached != 8_000 {
		t.Errorf("Overall.InputTokensCached = %d, want 8_000", info.Overall.InputTokensCached)
	}
	if info.Overall.InputTokensUncached != 12_000 {
		t.Errorf("Overall.InputTokensUncached = %d, want 12_000", info.Overall.InputTokensUncached)
	}
	if info.Overall.OutputTokens != 1_000 {
		t.Errorf("Overall.OutputTokens = %d, want 1_000", info.Overall.OutputTokens)
	}

	// Actual cost: turn1 (10k * 1.50 + 500 * 9)/1e6 + turn2 (2k * 1.50 + 8k * 0.15 + 500 * 9)/1e6
	wantCost := (0.01*1.50 + 0.0005*9.00) + (0.002*1.50 + 0.008*0.15 + 0.0005*9.00)
	if math.Abs(info.Overall.CostUSD-wantCost) > 1e-9 {
		t.Errorf("Overall.CostUSD = %f, want %f", info.Overall.CostUSD, wantCost)
	}
	// Reference cost: both turns billed at input rate for all inputs.
	// (10k * 1.50 + 500 * 9)/1e6 * 2 = 2 * (0.015 + 0.0045) = 0.039
	wantRef := 2 * (0.01*1.50 + 0.0005*9.00)
	// PriceFor("gemini-3.5-flash", nil) may or may not resolve — depends on
	// whether SetCatalog was called by any test that ran first. If it
	// hasn't, PriceFor still falls back to a fresh builtin catalog per
	// the pkg/usage/pricing.go path, so the answer is stable.
	if math.Abs(info.Overall.CostUSDUncachedReference-wantRef) > 1e-9 {
		t.Errorf("Overall.CostUSDUncachedReference = %f, want %f",
			info.Overall.CostUSDUncachedReference, wantRef)
	}
	// The whole point of #222: reference > actual = caching win visible.
	if info.Overall.CostUSDUncachedReference <= info.Overall.CostUSD {
		t.Errorf("cache savings should be visible: ref=%f actual=%f",
			info.Overall.CostUSDUncachedReference, info.Overall.CostUSD)
	}

	// PerTurn shape.
	if len(info.PerTurn) != 2 {
		t.Fatalf("len(PerTurn) = %d, want 2", len(info.PerTurn))
	}
	if info.PerTurn[0].Turn != 1 || info.PerTurn[1].Turn != 2 {
		t.Errorf("PerTurn indexes wrong: %d, %d", info.PerTurn[0].Turn, info.PerTurn[1].Turn)
	}
	if info.PerTurn[0].InputTokensCached != 0 {
		t.Errorf("cold turn should have 0 cached: %+v", info.PerTurn[0])
	}
	if info.PerTurn[1].InputTokensCached != 8_000 {
		t.Errorf("warm turn cached = %d, want 8_000", info.PerTurn[1].InputTokensCached)
	}
	if info.PerTurn[0].Model != "gemini-3.5-flash" {
		t.Errorf("PerTurn[0].Model = %q, want gemini-3.5-flash", info.PerTurn[0].Model)
	}
	// TotalTokens = input + output (+ thoughts + tool-use, both zero here).
	if info.PerTurn[0].TotalTokens != 10_500 {
		t.Errorf("PerTurn[0].TotalTokens = %d, want 10_500", info.PerTurn[0].TotalTokens)
	}
}

// TestAttachUsage_NoTracker exercises the nil-tracker path. Must
// return a zero UsageInfo without panicking or allocating a PerTurn
// slice. Also pins the nil-adapter and nil-agent paths every
// capability method promises.
func TestAttachUsage_NoTracker(t *testing.T) {
	t.Parallel()
	ad := New(newEchoAgent(t))
	info := ad.AttachUsage()
	if info.Overall.Turns != 0 || info.PerTurn != nil || info.PerModel != nil {
		t.Errorf("nil-tracker AttachUsage should be zero: %+v", info)
	}
	var nilAd *Adapter
	if got := nilAd.AttachUsage(); got.Overall.Turns != 0 {
		t.Errorf("nil-adapter AttachUsage should be zero: %+v", got)
	}
	if got := New(nil).AttachUsage(); got.Overall.Turns != 0 {
		t.Errorf("nil-agent AttachUsage should be zero: %+v", got)
	}
}

// TestSessionTitle forwards to the wrapped agent and holds the same
// nil-safety line every capability method does — the attach layer
// reaches this through a type assertion on a value it did not
// construct, so a nil receiver has to answer rather than panic inside
// an HTTP handler.
func TestSessionTitle(t *testing.T) {
	t.Parallel()
	ad := New(newEchoAgent(t))
	if got := ad.SessionTitle(); got != "" {
		t.Errorf("fresh session title = %q, want empty", got)
	}
	ad.Agent().SetSessionTitle("Rotate the staging certs")
	if got, want := ad.SessionTitle(), "Rotate the staging certs"; got != want {
		t.Errorf("SessionTitle = %q, want %q", got, want)
	}

	var nilAd *Adapter
	if got := nilAd.SessionTitle(); got != "" {
		t.Errorf("nil-adapter SessionTitle = %q, want empty", got)
	}
	if got := New(nil).SessionTitle(); got != "" {
		t.Errorf("nil-agent SessionTitle = %q, want empty", got)
	}
}

// TestSetSessionTitle is the write half, and it is the half a compile
// guard alone doesn't cover: the adapter is what gets registered with
// the attach registry, so POST /sessions/{sid}/title asserts
// SessionTitleSetter against *this* type, and a forward that went
// nowhere would answer 200 while the title never changed. The clear
// case is checked because "" is a real instruction (it re-arms
// automatic titling), not a no-op the forward may skip.
func TestSetSessionTitle(t *testing.T) {
	t.Parallel()
	ad := New(newEchoAgent(t))

	var setter attach.SessionTitleSetter = ad
	setter.SetSessionTitle("  Bisect the latency spike  ")
	// Read through the agent, not the adapter, so the assertion can't
	// be satisfied by adapter-local state the agent never saw.
	if got, want := ad.Agent().SessionTitle(), "Bisect the latency spike"; got != want {
		t.Errorf("agent title after SetSessionTitle = %q, want %q (normalized)", got, want)
	}
	setter.SetSessionTitle("")
	if got := ad.Agent().SessionTitle(); got != "" {
		t.Errorf("agent title after a clear = %q, want empty", got)
	}

	var nilAd *Adapter
	nilAd.SetSessionTitle("x")    // must not panic
	New(nil).SetSessionTitle("x") // must not panic
}

// The adapter, not *agent.Agent, is what hosts register with the
// attach registry, so the handler's DeferredInjector assertion runs
// against it. Asserted THROUGH the interface and read back off the
// agent: an adapter that forwarded only the waking half would answer
// every {"wake": false} inject with 501 in production while a
// direct-agent test stayed green.
func TestQueueAsContext(t *testing.T) {
	t.Parallel()
	ad := New(newEchoAgent(t))

	var deferrer attach.DeferredInjector = ad
	if err := deferrer.QueueAsContext(context.Background(), "node pool drained", auth.Caller{Identity: "watcher"}); err != nil {
		t.Fatalf("QueueAsContext: %v", err)
	}
	if n := ad.Agent().PendingInboxCount(); n != 1 {
		t.Fatalf("agent PendingInboxCount = %d, want the message queued on the agent itself", n)
	}
	select {
	case <-ad.Agent().WakeRequested():
		t.Error("the deferred path woke the agent")
	default:
	}

	var nilAd *Adapter
	if err := nilAd.QueueAsContext(context.Background(), "x", auth.Caller{}); err == nil {
		t.Error("QueueAsContext on a nil adapter returned no error")
	}
	if err := New(nil).QueueAsContext(context.Background(), "x", auth.Caller{}); err == nil {
		t.Error("QueueAsContext on an adapter over a nil agent returned no error")
	}
}

// Same shape as TestQueueAsContext, for the same reason: the handler
// asserts IdentifyingInjector against the ADAPTER, so an unforwarded
// pair would omit `prompt_id` from every response in production while
// the direct-agent tests stayed green (#840).
func TestInjectAsContextWithID(t *testing.T) {
	t.Parallel()
	ad := New(newEchoAgent(t))

	var injector attach.IdentifyingInjector = ad
	id, err := injector.InjectAsContextWithID(context.Background(), "what is it doing", auth.Caller{Identity: "op"})
	if err != nil {
		t.Fatalf("InjectAsContextWithID: %v", err)
	}
	if id == "" {
		t.Error("prompt id is empty; the adapter must report the id the agent assigned")
	}

	var queuer attach.IdentifyingDeferredInjector = ad
	qid, err := queuer.QueueAsContextWithID(context.Background(), "fyi", auth.Caller{Identity: "watcher"})
	if err != nil {
		t.Fatalf("QueueAsContextWithID: %v", err)
	}
	if qid == "" || qid == id {
		t.Errorf("deferred prompt id = %q, want a distinct non-empty id (waking was %q)", qid, id)
	}
	if n := ad.Agent().PendingInboxCount(); n != 2 {
		t.Errorf("agent PendingInboxCount = %d, want both messages queued on the agent itself", n)
	}

	var nilAd *Adapter
	if _, err := nilAd.InjectAsContextWithID(context.Background(), "x", auth.Caller{}); err == nil {
		t.Error("InjectAsContextWithID on a nil adapter returned no error")
	}
	if _, err := New(nil).QueueAsContextWithID(context.Background(), "x", auth.Caller{}); err == nil {
		t.Error("QueueAsContextWithID on an adapter over a nil agent returned no error")
	}
}

// TestAttachUsage_PerModelWhenMultipleModels covers the mixed-model
// path (parent frontier + subtask flash). PerModel must be populated
// and CostUSDUncachedReference must roll up per-model too.
func TestAttachUsage_PerModelWhenMultipleModels(t *testing.T) {
	t.Parallel()
	tr := usage.NewTracker()
	// Use rates the pricing catalog knows: gemini-3.5-flash + gemini-3.1-flash-lite.
	flash := usage.PriceFor("gemini-3.5-flash", nil)
	lite := usage.PriceFor("gemini-3.1-flash-lite", nil)
	if flash.IsZero() || lite.IsZero() {
		t.Skip("catalog didn't resolve gemini rates; skipping in this env")
	}
	tr.AppendUsage("gemini-3.5-flash", usage.TurnUsage{InputTokens: 10_000, OutputTokens: 500}, flash)
	tr.AppendUsage("gemini-3.1-flash-lite", usage.TurnUsage{InputTokens: 5_000, OutputTokens: 200}, lite)

	ad := New(newEchoAgent(t, agent.WithUsageTracker(tr)))
	info := ad.AttachUsage()
	if len(info.PerModel) != 2 {
		t.Fatalf("PerModel has %d models, want 2", len(info.PerModel))
	}
	// Sanity: each per-model row should carry a positive uncached-ref
	// cost since both models are priced.
	for name, row := range info.PerModel {
		if row.CostUSDUncachedReference <= 0 {
			t.Errorf("PerModel[%s].CostUSDUncachedReference = %v, want > 0",
				name, row.CostUSDUncachedReference)
		}
	}
}

func TestAttachUsage_SurfacesServedVsRequestedModel(t *testing.T) {
	t.Parallel()
	tr := usage.NewTracker()
	hydrogen := usage.PriceFor("gemini-4-hydrogen", nil)
	carbon := usage.PriceFor("gemini-4-carbon", nil)
	if hydrogen.Unpriced || carbon.Unpriced {
		t.Fatal("expected builtin rates for gemini-4-hydrogen and gemini-4-carbon")
	}
	tr.AppendUsage("gemini-4-hydrogen", usage.TurnUsage{
		InputTokens: 100_000, OutputTokens: 10_000, RequestedModel: "gemini-4-hydrogen",
	}, hydrogen)
	tr.AppendUsage("gemini-4-carbon", usage.TurnUsage{
		InputTokens: 100_000, CachedInputTokens: 50_000, OutputTokens: 10_000, RequestedModel: "gemini-4-hydrogen",
	}, carbon)

	ad := New(newEchoAgent(t, agent.WithUsageTracker(tr)))
	info := ad.AttachUsage()
	if len(info.PerModel) != 2 {
		t.Fatalf("PerModel = %+v, want 2 models (hydrogen + carbon)", info.PerModel)
	}
	if len(info.PerTurn) != 2 {
		t.Fatalf("PerTurn len = %d, want 2", len(info.PerTurn))
	}
	if info.PerTurn[0].Model != "gemini-4-hydrogen" || info.PerTurn[0].RequestedModel != "" {
		t.Errorf("PerTurn[0] = %+v, want Model=gemini-4-hydrogen RequestedModel=''", info.PerTurn[0])
	}
	if info.PerTurn[1].Model != "gemini-4-carbon" || info.PerTurn[1].RequestedModel != "gemini-4-hydrogen" {
		t.Errorf("PerTurn[1] = %+v, want Model=gemini-4-carbon RequestedModel=gemini-4-hydrogen", info.PerTurn[1])
	}
	// Uncached reference for turn 2 must be priced at Carbon (not Hydrogen),
	// so cache savings are positive.
	if info.PerTurn[1].CostUSDUncachedReference <= info.PerTurn[1].CostUSD {
		t.Errorf("PerTurn[1] CostUSDUncachedReference (%f) <= CostUSD (%f); want > actual cost",
			info.PerTurn[1].CostUSDUncachedReference, info.PerTurn[1].CostUSD)
	}
}

// TestUsageTotalsToAttach_UncachedMathIsHonest guards the projection
// math: if a caller ever manages to smuggle in Totals with cached >
// input (shouldn't happen post-AppendUsage but the projection helper
// runs unconditionally), InputTokensUncached must not underflow into
// a garbage negative int64.
func TestUsageTotalsToAttach_UncachedMathIsHonest(t *testing.T) {
	t.Parallel()
	// This test pins the current invariant: AppendUsage clamps at
	// the record site, so Totals().CachedInputTokens can never exceed
	// InputTokens for any tracker built via the public API. If that
	// changes, revisit usageTotalsToAttach.
	got := usageTotalsToAttach(usage.Totals{
		Turns:             1,
		InputTokens:       1000,
		CachedInputTokens: 400,
		OutputTokens:      100,
	})
	if got.InputTokensUncached != 600 {
		t.Errorf("InputTokensUncached = %d, want 600", got.InputTokensUncached)
	}
	if got.InputTokens != 1000 || got.InputTokensCached != 400 {
		t.Errorf("field mapping wrong: %+v", got)
	}
	// Zero-cache case leaves omitempty fields at zero.
	got2 := usageTotalsToAttach(usage.Totals{Turns: 1, InputTokens: 100, OutputTokens: 10})
	if got2.InputTokensCached != 0 || got2.InputTokensUncached != 100 {
		t.Errorf("cold-only case: %+v", got2)
	}
}

// TestAttachUsage_CacheWriteTokensAreTheirOwnBucket is the wire spec
// for #263: a turn that wrote cache entries must report those tokens as
// input_tokens_cache_write and must NOT leave them in
// input_tokens_uncached, where an operator reading the snapshot would
// price them at the base input rate.
func TestAttachUsage_CacheWriteTokensAreTheirOwnBucket(t *testing.T) {
	t.Parallel()
	tr := usage.NewTracker()
	// Claude-shaped rates: writes cost 1.25x input, reads 0.1x.
	p := usage.Pricing{
		InputPerMTok:              5.00,
		CachedInputPerMTok:        0.50,
		CacheCreationInputPerMTok: 6.25,
		OutputPerMTok:             25.00,
	}
	// One cache-warming turn: 1k fresh + 20k read + 4k written = 25k prompt.
	tr.AppendUsage("claude-opus-5", usage.TurnUsage{
		InputTokens:              25_000,
		CachedInputTokens:        20_000,
		CacheCreationInputTokens: 4_000,
		OutputTokens:             500,
	}, p)

	ad := New(newEchoAgent(t, agent.WithUsageTracker(tr)))
	info := ad.AttachUsage()

	for _, tc := range []struct {
		field string
		got   int64
		want  int64
	}{
		{"InputTokens", info.Overall.InputTokens, 25_000},
		{"InputTokensCached", info.Overall.InputTokensCached, 20_000},
		{"InputTokensCacheWrite", info.Overall.InputTokensCacheWrite, 4_000},
		{"InputTokensUncached", info.Overall.InputTokensUncached, 1_000},
	} {
		if tc.got != tc.want {
			t.Errorf("Overall.%s = %d, want %d", tc.field, tc.got, tc.want)
		}
	}
	// The three buckets are disjoint and account for the whole prompt.
	if sum := info.Overall.InputTokensCached + info.Overall.InputTokensCacheWrite +
		info.Overall.InputTokensUncached; sum != info.Overall.InputTokens {
		t.Errorf("buckets sum to %d, want InputTokens = %d", sum, info.Overall.InputTokens)
	}

	if len(info.PerTurn) != 1 {
		t.Fatalf("len(PerTurn) = %d, want 1", len(info.PerTurn))
	}
	turn := info.PerTurn[0]
	if turn.InputTokensCacheWrite != 4_000 || turn.InputTokensUncached != 1_000 {
		t.Errorf("PerTurn[0] buckets = write:%d uncached:%d, want 4000/1000",
			turn.InputTokensCacheWrite, turn.InputTokensUncached)
	}
	// Cost carries the write premium: 1k*5 + 20k*0.5 + 4k*6.25 + 500*25.
	wantCost := (0.001 * 5.00) + (0.020 * 0.50) + (0.004 * 6.25) + (0.0005 * 25.00)
	if math.Abs(turn.CostUSD-wantCost) > 1e-9 {
		t.Errorf("PerTurn[0].CostUSD = %f, want %f", turn.CostUSD, wantCost)
	}

	// Wire keys, so a rename breaks here rather than in a consumer.
	raw, err := json.Marshal(turn)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"input_tokens_cache_write":4000`) {
		t.Errorf("per-turn JSON missing input_tokens_cache_write: %s", raw)
	}
	// omitempty: turns that wrote nothing don't grow the payload.
	cold, err := json.Marshal(turnToAttach(1, usage.Turn{InputTokens: 100, OutputTokens: 10}, 0))
	if err != nil {
		t.Fatalf("marshal cold: %v", err)
	}
	if strings.Contains(string(cold), "input_tokens_cache_write") {
		t.Errorf("cold turn JSON should omit input_tokens_cache_write: %s", cold)
	}
}

func TestAttachInterrupt_IdleAgentReturnsFalse(t *testing.T) {
	t.Parallel()
	ad := New(newEchoAgent(t))
	if ad.AttachInterrupt() {
		t.Errorf("AttachInterrupt on idle agent returned true, want false")
	}
}

// silentLLM answers every request with no text — the shape a provider
// produces when it declines (safety block, empty candidate list).
// finish, when set, is the provider's stated reason.
type silentLLM struct{ finish genai.FinishReason }

func (silentLLM) Name() string { return "silent" }

func (l silentLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{
			Content:      &genai.Content{Role: genai.RoleModel},
			TurnComplete: true,
			FinishReason: l.finish,
		}, nil)
	}
}

func (silentLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// TestAttachAskSideQuestion_EmptyAnswerCrossesThePackageBoundary is
// the seam that makes the /btw 200-with-empty response possible:
// pkg/attach can't import pkg/agent, so the adapter has to restate the
// agent's typed empty-answer error in the wire package's vocabulary.
// If this translation is lost the handler sees an unrecognized error
// and answers 500 — the "infra error instead of an answer" symptom.
func TestAttachAskSideQuestion_EmptyAnswerCrossesThePackageBoundary(t *testing.T) {
	t.Parallel()
	a, err := agent.New(silentLLM{finish: genai.FinishReasonSafety})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	ad := New(a)

	answer, err := ad.AttachAskSideQuestion(context.Background(), "why did that fail?")
	if answer != "" {
		t.Errorf("answer = %q, want empty", answer)
	}
	var empty *attach.SideQueryEmptyError
	if !errors.As(err, &empty) {
		t.Fatalf("err = %v (%T), want *attach.SideQueryEmptyError", err, err)
	}
	if empty.Detail != "finish_reason=SAFETY" {
		t.Errorf("Detail = %q, want the provider's stated reason", empty.Detail)
	}
	// The agent-side type must NOT leak across: pkg/attach classifies
	// on its own error, and a caller that only knows the wire package
	// has to be able to tell empty from broken.
	var agentSide *agent.SideQuestionEmptyError
	if errors.As(err, &agentSide) {
		t.Error("the agent-side error leaked through the adapter untranslated")
	}
}

// A genuine provider failure must stay a failure — the translation
// above must not swallow errors into a quiet "no answer".
func TestAttachAskSideQuestion_ProviderErrorPassesThrough(t *testing.T) {
	t.Parallel()
	boom := errors.New("dial tcp: connection refused")
	a, err := agent.New(&erroringLLM{err: boom})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	_, err = New(a).AttachAskSideQuestion(context.Background(), "still there?")
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the provider error", err)
	}
	var empty *attach.SideQueryEmptyError
	if errors.As(err, &empty) {
		t.Error("a provider error was misreported as an empty answer")
	}
}

type erroringLLM struct{ err error }

func (erroringLLM) Name() string { return "erroring" }

func (l *erroringLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) { yield(nil, l.err) }
}

func (*erroringLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func TestAttachSpawnSubagent_NoManager_ReturnsSentinel(t *testing.T) {
	t.Parallel()
	ad := New(newEchoAgent(t))
	_, err := ad.AttachSpawnSubagent(context.Background(), attach.SubagentSpec{Name: "probe", Goal: "x"})
	if err != ErrSubagentSpawnerUnavailable {
		t.Fatalf("err = %v, want ErrSubagentSpawnerUnavailable", err)
	}
	// The message string is load-bearing — pkg/attach's slash handler
	// matches it literally. Pin it.
	const want = "attachadapter: subagent spawner unavailable (no BackgroundAgentManager wired)"
	if err.Error() != want {
		t.Fatalf("sentinel message drifted: %q, want %q", err.Error(), want)
	}
}

func TestAttachStatus_ReportsModelName(t *testing.T) {
	t.Parallel()
	ad := New(newEchoAgent(t))
	got := ad.AttachStatus()
	if got.State != attach.AgentStateIdle {
		t.Errorf("State = %q, want %q", got.State, attach.AgentStateIdle)
	}
	if got.ModelName == "" {
		t.Errorf("ModelName empty, want the wrapped agent's model id")
	}
}

func TestCapabilities_UnwiredReturnEmptyOrSentinel(t *testing.T) {
	t.Parallel()
	ad := New(newEchoAgent(t))
	if got := ad.AttachMemory(); got != nil {
		t.Errorf("AttachMemory unwired = %v, want nil", got)
	}
	if got := ad.AttachSkills(); got != nil {
		t.Errorf("AttachSkills unwired = %v, want nil", got)
	}
	if got := ad.AttachMCP(); len(got.Servers) != 0 {
		t.Errorf("AttachMCP unwired = %+v, want empty", got)
	}
	if _, err := ad.AttachRefreshPricing(context.Background()); err != attach.ErrCapabilityNotRegistered {
		t.Errorf("AttachRefreshPricing unwired err = %v, want ErrCapabilityNotRegistered", err)
	}
	if err := ad.AttachSetManualPricing(attach.PricingSetRequest{}); err != attach.ErrCapabilityNotRegistered {
		t.Errorf("AttachSetManualPricing unwired err = %v, want ErrCapabilityNotRegistered", err)
	}
	if _, err := ad.AttachReplan(context.Background(), attach.ReplanRequest{}); err != attach.ErrCapabilityNotRegistered {
		t.Errorf("AttachReplan unwired err = %v, want ErrCapabilityNotRegistered", err)
	}
	if got := ad.AttachPromptBroker(); got != nil {
		t.Errorf("AttachPromptBroker unwired = %v, want nil", got)
	}
}

func TestCapabilities_WiredProvidersDelegate(t *testing.T) {
	t.Parallel()
	broker := attach.NewPromptBroker()
	t.Cleanup(broker.Close)
	ad := New(newEchoAgent(t),
		WithMemoryProvider(func() []attach.MemorySource {
			return []attach.MemorySource{{Scope: "project", Path: "AGENTS.md"}}
		}),
		WithSkillsProvider(func() []attach.SkillInfo {
			return []attach.SkillInfo{{Name: "deploy"}}
		}),
		WithMCPProvider(func() attach.MCPInfo {
			return attach.MCPInfo{Servers: []attach.MCPServerInfo{{Name: "k8s"}}}
		}),
		WithPricingProvider(func() attach.PricingInfo {
			return attach.PricingInfo{CurrentModel: "echo"}
		}),
		WithPromptBroker(broker),
	)
	if got := ad.AttachMemory(); len(got) != 1 || got[0].Path != "AGENTS.md" {
		t.Errorf("AttachMemory = %+v", got)
	}
	if got := ad.AttachSkills(); len(got) != 1 || got[0].Name != "deploy" {
		t.Errorf("AttachSkills = %+v", got)
	}
	if got := ad.AttachMCP(); len(got.Servers) != 1 || got.Servers[0].Name != "k8s" {
		t.Errorf("AttachMCP = %+v", got)
	}
	if got := ad.AttachPricing(); got.CurrentModel != "echo" {
		t.Errorf("AttachPricing = %+v", got)
	}
	if got := ad.AttachPromptBroker(); got != broker {
		t.Errorf("AttachPromptBroker = %p, want %p", got, broker)
	}
}

// TestAdapter_AttachCapabilities_ReportsWiredness pins the #490 fix:
// the adapter satisfies every optional attach interface by type, so
// the capabilities frame must come from this report — which states
// what is actually wired — not from interface presence.
func TestAdapter_AttachCapabilities_ReportsWiredness(t *testing.T) {
	t.Parallel()

	// Bare adapter over a bare agent: only the core capabilities.
	bare := New(newEchoAgent(t))
	rep := bare.AttachCapabilities()
	if rep.PermsStream || rep.MCP || rep.Specialists {
		t.Errorf("bare adapter reports %+v, want no optional capabilities (nothing is wired)", rep)
	}
	if !rep.Interrupt {
		t.Error("bare adapter must still report interrupt — it forwards to the core agent")
	}
	wantBare := []string{"btw"} // AskSideQuestion is core; compact/done/subagent/replan need wiring
	sort.Strings(rep.SlashCommands)
	if !reflect.DeepEqual(rep.SlashCommands, wantBare) {
		t.Errorf("bare adapter slash = %v, want %v", rep.SlashCommands, wantBare)
	}

	// Wired adapter: broker + mcp + replanner flip their bits.
	wired := New(newEchoAgent(t),
		WithPromptBroker(attach.NewPromptBroker()),
		WithMCPProvider(func() attach.MCPInfo { return attach.MCPInfo{} }),
		WithReplanner(func(context.Context, attach.ReplanRequest) (attach.ReplanResponse, error) {
			return attach.ReplanResponse{}, nil
		}),
	)
	rep = wired.AttachCapabilities()
	if !rep.PermsStream || !rep.MCP {
		t.Errorf("wired adapter reports %+v, want perms_stream + mcp true", rep)
	}
	sort.Strings(rep.SlashCommands)
	if !reflect.DeepEqual(rep.SlashCommands, []string{"btw", "replan"}) {
		t.Errorf("wired adapter slash = %v, want [btw replan]", rep.SlashCommands)
	}

	// Nil adapter / nil agent degrade to an empty report.
	var nilAd *Adapter
	if got := nilAd.AttachCapabilities(); !reflect.DeepEqual(got, attach.CapabilityReport{}) {
		t.Errorf("nil adapter report = %+v, want zero", got)
	}
}

// fakeSubagentManager is a minimal agent.SubagentManager for exercising
// the catalog projection without standing up a real background.Manager.
type fakeSubagentManager struct {
	catalog []attach.SubagentCatalogInfo
	live    []attach.AgentInfo
	stopped []string
	// terminal names subagents that are registered but already
	// finished, mapped to the status they finished with — the case
	// the route used to report as a successful stop (#897).
	terminal map[string]string
}

func (f *fakeSubagentManager) AttachParent(*agent.Agent)            {}
func (f *fakeSubagentManager) PrependPendingAlerts(p string) string { return p }
func (f *fakeSubagentManager) HasPendingAlerts() bool               { return false }
func (f *fakeSubagentManager) ListSubagents() []attach.AgentInfo    { return f.live }
func (f *fakeSubagentManager) ListSubagentCatalog() []attach.SubagentCatalogInfo {
	return f.catalog
}
func (f *fakeSubagentManager) SpawnSubagent(context.Context, attach.SubagentSpec) (attach.SubagentSpawnResponse, error) {
	return attach.SubagentSpawnResponse{}, nil
}

// StopSubagent mirrors the real manager's three answers: unknown name
// (zero outcome), a live subagent this call halts, and a registered
// but already-terminal one that reports its own status instead.
func (f *fakeSubagentManager) StopSubagent(name string) (attach.StopAgentOutcome, error) {
	if st, ok := f.terminal[name]; ok {
		return attach.StopAgentOutcome{Found: true, Status: st}, nil
	}
	for _, a := range f.live {
		if a.Name != name {
			continue
		}
		f.stopped = append(f.stopped, name)
		return attach.StopAgentOutcome{Found: true, Stopped: true, Status: "stopped"}, nil
	}
	return attach.StopAgentOutcome{}, nil
}

func TestAttachSubagentCatalog_NoManager_Empty(t *testing.T) {
	t.Parallel()
	ad := New(newEchoAgent(t))
	if got := ad.AttachSubagentCatalog(); got != nil {
		t.Errorf("AttachSubagentCatalog with no manager = %v, want nil", got)
	}
}

func TestAttachSubagentCatalog_Wired_Delegates(t *testing.T) {
	t.Parallel()
	want := []attach.SubagentCatalogInfo{
		{Name: "cluster", Description: "read-only GKE", Model: "gemini-3.5-flash", Root: "../cluster", Modes: []string{"sync", "async"}},
	}
	ad := New(newEchoAgent(t, agent.WithBackgroundManager(&fakeSubagentManager{catalog: want})))
	got := ad.AttachSubagentCatalog()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("AttachSubagentCatalog() = %+v, want %+v", got, want)
	}
}

// TestAttachStopAgentOutcome_Delegates covers the seam between the
// attach handler and the background manager. The interesting row is
// the already-finished one: Found without Stopped is what keeps the
// handler off a 404 while still refusing to credit the operator with a
// stop they did not perform (#897).
func TestAttachStopAgentOutcome_Delegates(t *testing.T) {
	t.Parallel()
	mgr := &fakeSubagentManager{
		live:     []attach.AgentInfo{{Name: "cluster", ID: "cluster"}},
		terminal: map[string]string{"scribe": "completed"},
	}
	ad := New(newEchoAgent(t, agent.WithBackgroundManager(mgr)))

	cases := []struct {
		name string
		want attach.StopAgentOutcome
	}{
		{"cluster", attach.StopAgentOutcome{Found: true, Stopped: true, Status: "stopped"}},
		{"scribe", attach.StopAgentOutcome{Found: true, Status: "completed"}},
		{"ghost", attach.StopAgentOutcome{}},
	}
	for _, tc := range cases {
		got, err := ad.AttachStopAgentOutcome(tc.name)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("AttachStopAgentOutcome(%q) = %+v, want %+v", tc.name, got, tc.want)
		}
	}

	// The pre-1.12.0 spelling still answers, and answers what it
	// always did — "is this name registered" — so a caller holding
	// only AgentStopper is unaffected.
	if found, err := ad.AttachStopAgent("scribe"); err != nil || !found {
		t.Errorf("AttachStopAgent(scribe) = (%v, %v), want (true, nil)", found, err)
	}
	if found, err := ad.AttachStopAgent("ghost"); err != nil || found {
		t.Errorf("AttachStopAgent(ghost) = (%v, %v), want (false, nil)", found, err)
	}
}

// TestAttachStopAgentOutcome_NoManager — an agent with no background
// surface reports not-found rather than erroring, which the handler
// turns into the same 404 an unknown name gets.
func TestAttachStopAgentOutcome_NoManager(t *testing.T) {
	t.Parallel()
	ad := New(newEchoAgent(t))
	got, err := ad.AttachStopAgentOutcome("cluster")
	if err != nil {
		t.Fatalf("AttachStopAgentOutcome: %v", err)
	}
	if got != (attach.StopAgentOutcome{}) {
		t.Errorf("got %+v, want a zero outcome", got)
	}
}

func TestAttachTools_ClassifiesSubagentSource(t *testing.T) {
	t.Parallel()
	child := newEchoAgent(t, agent.WithName("cluster"))
	parent := newEchoAgent(t, agent.WithName("parent"), agent.WithSubagents([]*agent.Agent{child}))
	ad := New(parent)

	clusterSource := ""
	found := false
	for _, ti := range ad.AttachTools() {
		if ti.Name == "cluster" {
			clusterSource = ti.Source
			found = true
			break
		}
	}
	if !found {
		t.Fatal("cluster subagent tool absent from AttachTools()")
	}
	if clusterSource != attach.ToolSourceSubagent {
		t.Errorf("cluster tool source = %q, want %q", clusterSource, attach.ToolSourceSubagent)
	}
}

// TestAttachUsage_TheUncachedReferenceCountsThinkingToo. The reference
// is the SAME turn with the cache switched off, not a cheaper turn.
// Once thoughts are billed at the output rate (#927) a reference that
// omits them can land BELOW the actual cost, which inverts the
// documented savings percentage (1 - cost / reference) into a negative
// "saving" on a session that used no cache at all — and, on one that
// did, silently hides the savings line, because the renderer only
// prints it when reference > cost.
func TestAttachUsage_TheUncachedReferenceCountsThinkingToo(t *testing.T) {
	t.Parallel()
	tr := usage.NewTracker()
	p := usage.PriceFor("gemini-3.5-flash", nil)
	if p.IsZero() {
		t.Skip("gemini-3.5-flash carries no builtin rate")
	}
	// A thinking turn with no cache activity whatsoever: reference and
	// actual must come out identical, because there is nothing to save.
	tr.AppendUsage("gemini-3.5-flash", usage.TurnUsage{
		InputTokens:    100_000,
		OutputTokens:   1_180,
		ThoughtsTokens: 6_449,
	}, p)

	info := New(newEchoAgent(t, agent.WithUsageTracker(tr))).AttachUsage()
	if math.Abs(info.Overall.CostUSDUncachedReference-info.Overall.CostUSD) > 1e-9 {
		t.Errorf("reference %v != cost %v on a turn that used no cache; the savings percentage reads %.1f%%",
			info.Overall.CostUSDUncachedReference, info.Overall.CostUSD,
			100*(1-info.Overall.CostUSD/info.Overall.CostUSDUncachedReference))
	}
	if info.Overall.CostUSDUncachedReference < info.Overall.CostUSD {
		t.Errorf("reference %v is BELOW cost %v: the reference is the same turn uncached, so it can never be cheaper",
			info.Overall.CostUSDUncachedReference, info.Overall.CostUSD)
	}
}

// The same field on a turn that DID read cache: the reference has to
// stay above cost, so the savings line renders at all.
func TestAttachUsage_AThinkingCachedTurnStillShowsASaving(t *testing.T) {
	t.Parallel()
	tr := usage.NewTracker()
	p := usage.PriceFor("gemini-3.5-flash", nil)
	if p.IsZero() {
		t.Skip("gemini-3.5-flash carries no builtin rate")
	}
	tr.AppendUsage("gemini-3.5-flash", usage.TurnUsage{
		InputTokens:       100_000,
		CachedInputTokens: 90_000,
		OutputTokens:      1_180,
		ThoughtsTokens:    6_449,
	}, p)

	info := New(newEchoAgent(t, agent.WithUsageTracker(tr))).AttachUsage()
	if info.Overall.CostUSDUncachedReference <= info.Overall.CostUSD {
		t.Errorf("reference %v <= cost %v; a 90%%-cached turn's saving would not render",
			info.Overall.CostUSDUncachedReference, info.Overall.CostUSD)
	}
}

func TestAttachUsage_MarksSideTurnsInPerTurn(t *testing.T) {
	t.Parallel()
	tr := usage.NewTracker()
	p := usage.Pricing{InputPerMTok: 1, OutputPerMTok: 2}
	tr.AppendUsage("claude-opus-5", usage.TurnUsage{InputTokens: 40_000, OutputTokens: 200}, p)
	tr.AppendSideUsage("claude-haiku-4-5", usage.TurnUsage{InputTokens: 150_000, OutputTokens: 400}, p)

	info := New(newEchoAgent(t, agent.WithUsageTracker(tr))).AttachUsage()
	if info.Overall.Turns != 2 || info.Overall.InputTokens != 190_000 {
		t.Fatalf("Overall = %+v, want 2 turns / 190000 in", info.Overall)
	}
	if len(info.PerTurn) != 2 {
		t.Fatalf("len(PerTurn) = %d, want 2", len(info.PerTurn))
	}
	if info.PerTurn[0].Side {
		t.Errorf("PerTurn[0].Side = true, want false for conversation turn")
	}
	if !info.PerTurn[1].Side {
		t.Errorf("PerTurn[1].Side = false, want true for side turn")
	}
}
