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
	"math"
	"sync"
	"testing"

	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// TestSetOperatorEventEmitter_UsageUpdatePopulatesLastTurn is the pin for
// authoritative per-turn cost delivery. When tracker.Append fires
// the emit callback wired by SetOperatorEventEmitter, the resulting
// UsageUpdate must carry LastTurn with the just-committed cost — so
// the remote TUI's per-turn footer renders without depending on a
// separate client-side pricing lookup.
func TestSetOperatorEventEmitter_UsageUpdatePopulatesLastTurn(t *testing.T) {
	t.Parallel()
	tracker := usage.NewTracker()
	a := &Agent{tracker: tracker}

	// Capture whatever gets emitted so we can inspect it.
	var (
		mu       sync.Mutex
		captured []wire.UsageUpdate
	)
	a.SetOperatorEventEmitter(func(eventType string, payload any) {
		if eventType != wire.EventUsageUpdate {
			return
		}
		p, ok := payload.(wire.UsageUpdate)
		if !ok {
			t.Errorf("payload wrong type: %T", payload)
			return
		}
		mu.Lock()
		captured = append(captured, p)
		mu.Unlock()
	})

	p := usage.Pricing{InputPerMTok: 1.25, CachedInputPerMTok: 0.3125, OutputPerMTok: 5.00}
	tracker.AppendUsage("gemini-3.1-pro", usage.TurnUsage{
		InputTokens:       10_000,
		CachedInputTokens: 8_000,
		OutputTokens:      500,
	}, p)

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 1 {
		t.Fatalf("expected exactly one UsageUpdate emission, got %d", len(captured))
	}
	got := captured[0]
	if got.LastTurn == nil {
		t.Fatal("LastTurn missing — remote TUI per-turn footer won't render")
	}
	if got.LastTurn.TokensIn != 10_000 || got.LastTurn.TokensOut != 500 {
		t.Errorf("LastTurn tokens = %+v, want in=10000 out=500", got.LastTurn)
	}
	if got.LastTurn.TokensInCached != 8_000 {
		t.Errorf("LastTurn.TokensInCached = %d, want 8_000", got.LastTurn.TokensInCached)
	}
	if got.LastTurn.Model != "gemini-3.1-pro" {
		t.Errorf("LastTurn.Model = %q, want gemini-3.1-pro", got.LastTurn.Model)
	}
	// Cost with cache discount: 2k uncached @ $1.25/M + 8k cached @ $0.3125/M + 500 @ $5/M.
	wantCost := 0.002*1.25 + 0.008*0.3125 + 0.0005*5.00
	if math.Abs(got.LastTurn.CostUSD-wantCost) > 1e-9 {
		t.Errorf("LastTurn.CostUSD = %v, want %v", got.LastTurn.CostUSD, wantCost)
	}
	// Cumulative totals still populated for the session-total path.
	if got.CostUSDTotal != got.LastTurn.CostUSD {
		t.Errorf("first-turn CostUSDTotal (%v) should equal LastTurn.CostUSD (%v)",
			got.CostUSDTotal, got.LastTurn.CostUSD)
	}
}

// TestSetOperatorEventEmitter_SideAppendEmitsTotalsOnlyUsageUpdate pins
// Option 1 of #1203: side appends (subagents, subtasks, approver, digest
// summarizers) emit a live totals-only usage-update frame (LastTurn == nil)
// so attached operators see running spend tick up while the parent's
// per-turn footer and context gauge remain untouched.
func TestSetOperatorEventEmitter_SideAppendEmitsTotalsOnlyUsageUpdate(t *testing.T) {
	t.Parallel()
	tracker := usage.NewTracker()
	a := &Agent{tracker: tracker}

	var (
		mu       sync.Mutex
		captured []wire.UsageUpdate
	)
	a.SetOperatorEventEmitter(func(eventType string, payload any) {
		if eventType != wire.EventUsageUpdate {
			return
		}
		p, ok := payload.(wire.UsageUpdate)
		if !ok {
			t.Errorf("payload wrong type: %T", payload)
			return
		}
		mu.Lock()
		captured = append(captured, p)
		mu.Unlock()
	})

	parentPrice := usage.Pricing{InputPerMTok: 10.0, OutputPerMTok: 30.0}
	sidePrice := usage.Pricing{InputPerMTok: 1.0, OutputPerMTok: 4.0}
	parentTurn := tracker.AppendUsage("claude-opus-5", usage.TurnUsage{
		InputTokens:  20_000,
		OutputTokens: 500,
	}, parentPrice)
	sideTurn := tracker.AppendSideUsage("gemini-3.5-flash", usage.TurnUsage{
		InputTokens:  100_000,
		OutputTokens: 2_000,
	}, sidePrice)

	mu.Lock()
	if len(captured) != 2 {
		t.Fatalf("captured %d UsageUpdate frames, want 2", len(captured))
	}
	first, second := captured[0], captured[1]
	mu.Unlock()

	if first.LastTurn == nil || first.LastTurn.Model != "claude-opus-5" {
		t.Errorf("first frame LastTurn = %+v, want claude-opus-5", first.LastTurn)
	}
	if second.LastTurn != nil {
		t.Errorf("side-append frame LastTurn = %+v, want nil (totals-only frame)", second.LastTurn)
	}
	if second.TurnsTotal != 2 || second.TokensInTotal != 120_000 || second.TokensOutTotal != 2_500 {
		t.Errorf("side-append totals = %+v, want turns=2 in=120000 out=2500", second)
	}
	wantCost := parentTurn.CostUSD + sideTurn.CostUSD
	if math.Abs(second.CostUSDTotal-wantCost) > 1e-9 {
		t.Errorf("side-append CostUSDTotal = %v, want %v", second.CostUSDTotal, wantCost)
	}
	if len(second.ByModel) != 2 || second.ByModel["gemini-3.5-flash"].TokensIn != 100_000 {
		t.Errorf("side-append ByModel = %+v, want both parent and side models", second.ByModel)
	}

	// Clearing the emitter must unregister SetOnSideAppend too.
	a.SetOperatorEventEmitter(nil)
	tracker.AppendSideUsage("gemini-3.5-flash", usage.TurnUsage{InputTokens: 5_000, OutputTokens: 50}, sidePrice)
	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 2 {
		t.Errorf("captured %d frames after SetOperatorEventEmitter(nil), want 2", len(captured))
	}
}

// TestSetOperatorEventEmitter_ConcurrentSideAppendsStayConsistent pins that
// emitUsageUpdate reads Totals, ByModel, and LastTurn from a single atomic
// tracker snapshot so cumulative totals and per-model sums never disagree when
// background subagent side appends run concurrently (#1203).
func TestSetOperatorEventEmitter_ConcurrentSideAppendsStayConsistent(t *testing.T) {
	t.Parallel()
	tracker := usage.NewTracker()
	a := &Agent{tracker: tracker}

	var (
		mu       sync.Mutex
		captured []wire.UsageUpdate
	)
	a.SetOperatorEventEmitter(func(eventType string, payload any) {
		if eventType != wire.EventUsageUpdate {
			return
		}
		if p, ok := payload.(wire.UsageUpdate); ok {
			mu.Lock()
			captured = append(captured, p)
			mu.Unlock()
		}
	})

	parentPrice := usage.Pricing{InputPerMTok: 10.0, OutputPerMTok: 30.0}
	sidePrice := usage.Pricing{InputPerMTok: 1.0, OutputPerMTok: 4.0}
	const n = 50
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range n {
			tracker.AppendUsage("claude-opus-5", usage.TurnUsage{InputTokens: 1_000, OutputTokens: 100}, parentPrice)
		}
	}()
	go func() {
		defer wg.Done()
		for range n {
			tracker.AppendSideUsage("gemini-3.5-flash", usage.TurnUsage{InputTokens: 2_000, OutputTokens: 50}, sidePrice)
		}
	}()
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 2*n {
		t.Fatalf("captured %d frames, want %d", len(captured), 2*n)
	}
	for i, frame := range captured {
		var sumIn, sumOut, sumTurns int
		var sumCost float64
		for _, b := range frame.ByModel {
			sumIn += b.TokensIn
			sumOut += b.TokensOut
			sumTurns += b.Turns
			sumCost += b.CostUSD
		}
		if sumIn != frame.TokensInTotal || sumOut != frame.TokensOutTotal || sumTurns != frame.TurnsTotal || math.Abs(sumCost-frame.CostUSDTotal) > 1e-9 {
			t.Fatalf("frame %d inconsistent snapshot: totals=(in=%d out=%d turns=%d cost=%.9f) != sum(ByModel)=(in=%d out=%d turns=%d cost=%.9f)",
				i, frame.TokensInTotal, frame.TokensOutTotal, frame.TurnsTotal, frame.CostUSDTotal,
				sumIn, sumOut, sumTurns, sumCost)
		}
	}
}
