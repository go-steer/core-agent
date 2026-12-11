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

package runner

import (
	"bytes"
	"context"
	"iter"
	"math"
	"testing"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

func TestTapTracker_PricesOnServedModelVersionAndFallsBack(t *testing.T) {
	t.Parallel()
	const requested = "gemini-4-hydrogen"
	const inTok, outTok = 1_000_000, 100_000
	hydrogen := usage.PriceFor(requested, nil)
	carbon := usage.PriceFor("gemini-4-carbon", nil)
	wantHydrogen := hydrogen.CostUSD(inTok, outTok)
	wantCarbon := carbon.CostUSD(inTok, outTok)

	events := []*session.Event{
		{
			ID: "ev-carbon",
			LLMResponse: adkmodel.LLMResponse{
				ModelVersion: "gemini-4-carbon",
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount: inTok, CandidatesTokenCount: outTok, TotalTokenCount: inTok + outTok,
				},
				TurnComplete: true,
			},
		},
		{
			ID: "ev-unresolvable",
			LLMResponse: adkmodel.LLMResponse{
				ModelVersion: "projects/p/locations/l/endpoints/123",
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount: inTok, CandidatesTokenCount: outTok, TotalTokenCount: inTok + outTok,
				},
				TurnComplete: true,
			},
		},
		{
			ID: "ev-empty",
			LLMResponse: adkmodel.LLMResponse{
				ModelVersion: "",
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount: inTok, CandidatesTokenCount: outTok, TotalTokenCount: inTok + outTok,
				},
				TurnComplete: true,
			},
		},
	}

	seq := func(yield func(*session.Event, error) bool) {
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}

	tr := usage.NewTracker()
	for _, err := range tapTracker(seq, tr, requested, hydrogen) {
		if err != nil {
			t.Fatalf("tapTracker: %v", err)
		}
	}

	turns := tr.All()
	if len(turns) != 3 {
		t.Fatalf("turns = %d, want 3", len(turns))
	}
	if turns[0].Model != "gemini-4-carbon" || turns[0].RequestedModel != requested || math.Abs(turns[0].CostUSD-wantCarbon) > 1e-9 {
		t.Errorf("turn 0 = %+v, want carbon (%.6f) with RequestedModel=%q", turns[0], wantCarbon, requested)
	}
	if turns[1].Model != requested || turns[1].RequestedModel != "" || math.Abs(turns[1].CostUSD-wantHydrogen) > 1e-9 {
		t.Errorf("turn 1 = %+v, want fallback hydrogen (%.6f)", turns[1], wantHydrogen)
	}
	if turns[2].Model != requested || turns[2].RequestedModel != "" || math.Abs(turns[2].CostUSD-wantHydrogen) > 1e-9 {
		t.Errorf("turn 2 = %+v, want empty-echo hydrogen (%.6f)", turns[2], wantHydrogen)
	}
}

type wakeServedLLM struct {
	requested string
	served    string
}

func (l wakeServedLLM) Name() string { return l.requested }

func (l wakeServedLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{
			Content:      genai.NewContentFromText("done", genai.RoleModel),
			ModelVersion: l.served,
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount: 1_000_000, CandidatesTokenCount: 100_000, TotalTokenCount: 1_100_000,
			},
			TurnComplete: true,
		}, nil)
	}
}

func (wakeServedLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func TestWakeLoop_PricesOnServedModelVersion(t *testing.T) {
	t.Parallel()
	const requested = "gemini-4-hydrogen"
	hydrogen := usage.PriceFor(requested, nil)
	wantCarbon := usage.PriceFor("gemini-4-carbon", nil).CostUSD(1_000_000, 100_000)

	tr := usage.NewTracker()
	a, err := agent.New(wakeServedLLM{requested: requested, served: "gemini-4-carbon"}, agent.WithUsageTracker(tr))
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		WakeLoop(ctx, a, WakeLoopOptions{
			Tracker: tr,
			Model:   requested,
			Pricing: hydrogen,
			OnTurnDone: func(_ string, _ error) {
				cancel()
			},
		})
	}()
	a.RequestWake()
	<-done

	turns := tr.All()
	if len(turns) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns))
	}
	if turns[0].Model != "gemini-4-carbon" || turns[0].RequestedModel != requested || math.Abs(turns[0].CostUSD-wantCarbon) > 1e-9 {
		t.Errorf("wake turn = %+v, want Model=gemini-4-carbon RequestedModel=%q CostUSD=%.6f",
			turns[0], requested, wantCarbon)
	}
}

func TestHeadless_PropagatesAgentBillingBackendToServedPricing(t *testing.T) {
	t.Parallel()
	const requested = "gemini-4-hydrogen"
	llm := wakeServedLLM{requested: requested, served: "gemini-4-carbon"}
	tr := usage.NewTracker()
	// sap-ai-core is a built-in isolated backend: bare gemini-4-carbon rows
	// must NOT bill when streamTurn propagates a.BillingBackend().
	var stdout, stderr bytes.Buffer
	code, err := Headless(t.Context(), llm, "hello", &stdout, &stderr, tr, usage.Pricing{Unpriced: true},
		[]agent.Option{agent.WithUsageTracker(tr), agent.WithBillingBackend("sap-ai-core")})
	if err != nil || code != ExitOK {
		t.Fatalf("Headless = (%d, %v), want ExitOK", code, err)
	}
	turns := tr.All()
	if len(turns) != 1 {
		t.Fatalf("turns = %d, want 1", len(turns))
	}
	if !turns[0].Unpriced || turns[0].CostUSD != 0 || turns[0].Backend != "sap-ai-core" {
		t.Errorf("isolated headless turn = %+v, want Unpriced=true CostUSD=0 Backend=sap-ai-core", turns[0])
	}
}

func TestHeadlessAndWakeLoop_ConsultAgentPricingCatalogWithoutProcessCatalog(t *testing.T) {
	// Not parallel: verifies behavior with no process-wide catalog installed.
	usage.SetCatalog(nil)
	t.Cleanup(func() { usage.SetCatalog(nil) })

	const requested = "gemini-4-hydrogen"
	const served = "gemini-4-carbon"
	cat, err := usage.NewCatalogFromConfig(&config.Config{
		Model: config.ModelConfig{
			Provider: "vertex",
			Name:     requested,
			Pricing: config.PricingMap{
				served: {InputPerMTok: 100, OutputPerMTok: 200},
			},
		},
	}, "", "")
	if err != nil {
		t.Fatalf("NewCatalogFromConfig: %v", err)
	}
	wantOverride := usage.Pricing{InputPerMTok: 100, OutputPerMTok: 200}.CostUSD(1_000_000, 100_000)
	hydrogen := usage.PriceOnCatalog(cat, "vertex", requested)

	// Headless
	trHeadless := usage.NewTracker()
	var stdout, stderr bytes.Buffer
	llm := wakeServedLLM{requested: requested, served: served}
	code, err := Headless(t.Context(), llm, "hello", &stdout, &stderr, trHeadless, hydrogen,
		[]agent.Option{agent.WithUsageTracker(trHeadless), agent.WithBillingBackend("vertex"), agent.WithPricingCatalog(cat)})
	if err != nil || code != ExitOK {
		t.Fatalf("Headless = (%d, %v), want ExitOK", code, err)
	}
	if turns := trHeadless.All(); len(turns) != 1 || turns[0].Model != served || math.Abs(turns[0].CostUSD-wantOverride) > 1e-9 {
		t.Errorf("headless turn = %+v, want override CostUSD=%.4f", turns, wantOverride)
	}

	// WakeLoop
	trWake := usage.NewTracker()
	a, err := agent.New(llm, agent.WithUsageTracker(trWake), agent.WithBillingBackend("vertex"), agent.WithPricingCatalog(cat))
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		WakeLoop(ctx, a, WakeLoopOptions{
			Tracker:    trWake,
			Model:      requested,
			Pricing:    hydrogen,
			OnTurnDone: func(_ string, _ error) { cancel() },
		})
	}()
	a.RequestWake()
	<-done
	if turns := trWake.All(); len(turns) != 1 || turns[0].Model != served || math.Abs(turns[0].CostUSD-wantOverride) > 1e-9 {
		t.Errorf("wake turn = %+v, want override CostUSD=%.4f", turns, wantOverride)
	}
}
