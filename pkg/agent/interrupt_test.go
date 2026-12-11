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
	"context"
	"iter"
	"sync"
	"testing"
	"time"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/models/mock"
)

// ctxCaptureLLM records the context it was invoked with so tests can
// assert on the per-turn context's lifecycle. Yields one final text
// response.
type ctxCaptureLLM struct {
	mu  sync.Mutex
	ctx context.Context
}

func (l *ctxCaptureLLM) Name() string { return "ctxcap" }

func (l *ctxCaptureLLM) GenerateContent(ctx context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.mu.Lock()
	l.ctx = ctx
	l.mu.Unlock()
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{
			Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "done"}}},
			TurnComplete: true,
		}, nil)
	}
}

func (*ctxCaptureLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func (l *ctxCaptureLLM) capturedCtx() context.Context {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ctx
}

// TestAgent_Run_CancelsPerTurnContextOnCompletion is the #359
// leak regression: an uninterrupted turn must release its per-turn
// cancellable context on cleanup. Before the fix only Interrupt()
// called cancel(), so every completed turn leaked a live cancellable
// child of the process-lifetime parent ctx (classic lostcancel).
func TestAgent_Run_CancelsPerTurnContextOnCompletion(t *testing.T) {
	t.Parallel()

	llm := &ctxCaptureLLM{}
	a, err := New(llm, WithSession("u-leak", "s-leak"))
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	// Parent ctx that stays alive for the whole test — proves the
	// cancellation comes from cleanup, not from the parent.
	parent, parentCancel := context.WithCancel(context.Background())
	defer parentCancel()

	for _, err := range a.Run(parent, "hi") {
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	}

	turnCtx := llm.capturedCtx()
	if turnCtx == nil {
		t.Fatal("model was never invoked; cannot assert on per-turn ctx")
	}
	select {
	case <-turnCtx.Done():
		// expected: cleanup cancelled the per-turn context tree.
	default:
		t.Errorf("per-turn context still live after turn completion (lostcancel leak)")
	}
	if a.turnInFlight() {
		t.Errorf("cancelInFlight not cleared after turn completion")
	}
}

// TestAgent_ClearCancelInFlight_StaleCleanupDoesNotClobber is the
// #359 generation regression: a late-firing older-turn cleanup must
// NOT clear a newer turn's registered cancel. The old pointer-identity
// guard (reflect.Value.Pointer on a CancelFunc) compared every cancel
// as equal, so a stale cleanup silently clobbered the live turn's
// cancel and Interrupt() became a no-op.
func TestAgent_ClearCancelInFlight_StaleCleanupDoesNotClobber(t *testing.T) {
	t.Parallel()

	provider := mock.NewEcho()
	m, err := provider.Model(context.Background(), "echo")
	if err != nil {
		t.Fatalf("model: %v", err)
	}
	a, err := New(m)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	// Turn A registers its cancel, then a follow-up turn B replaces it.
	_, cancelA := context.WithCancel(context.Background())
	genA := a.setCancelInFlight(cancelA)
	turnB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	_ = a.setCancelInFlight(cancelB)

	// Turn A's cleanup fires LATE (after B started). It must be a no-op
	// against B's generation.
	a.clearCancelInFlight(genA)

	// Interrupt must still fire turn B's cancel.
	if !a.Interrupt() {
		t.Fatalf("Interrupt was a no-op after a stale cleanup; turn B's cancel was clobbered (#359)")
	}
	select {
	case <-turnB.Done():
		// expected
	case <-time.After(100 * time.Millisecond):
		t.Errorf("turn B ctx not cancelled by Interrupt within 100ms")
	}
}

func TestAgent_Interrupt_NoOpWhenIdle(t *testing.T) {
	t.Parallel()

	provider := mock.NewEcho()
	m, err := provider.Model(context.Background(), "echo")
	if err != nil {
		t.Fatalf("model: %v", err)
	}
	a, err := New(m)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	// No turn in flight → Interrupt is a clean no-op returning false.
	if got := a.Interrupt(); got {
		t.Errorf("Interrupt on idle agent returned true, want false")
	}
	// Second call also a no-op — there was never a cancel to store.
	if got := a.Interrupt(); got {
		t.Errorf("second Interrupt on idle agent returned true, want false")
	}
}

func TestAgent_Interrupt_CancelsInFlightContext(t *testing.T) {
	t.Parallel()

	provider := mock.NewEcho()
	m, err := provider.Model(context.Background(), "echo")
	if err != nil {
		t.Fatalf("model: %v", err)
	}
	a, err := New(m)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	// Stage a cancel func directly (the wrapping pattern from
	// Run() — we don't drive a full turn here because the echo
	// provider returns immediately and there's no opportunity to
	// race in an interrupt before the iterator completes). What
	// we're testing: Interrupt() invokes the stored cancel and
	// reports true.
	parent, parentCancel := context.WithCancel(context.Background())
	defer parentCancel()
	turnCtx, turnCancel := context.WithCancel(parent)
	a.setCancelInFlight(turnCancel)

	if got := a.Interrupt(); !got {
		t.Errorf("Interrupt with stored cancel returned false, want true")
	}
	select {
	case <-turnCtx.Done():
		// expected: ctx is now canceled
	case <-time.After(100 * time.Millisecond):
		t.Errorf("turnCtx not canceled within 100ms of Interrupt")
	}
	// Repeatable while the turn is still registered: an operator whose
	// first cancel hasn't visibly bitten yet (a tool ignoring its ctx, a
	// model call mid-retry) presses again and must be told the interrupt
	// landed — not "nothing in flight". Interrupt used to nil the stored
	// cancel itself, so this returned false.
	if got := a.Interrupt(); !got {
		t.Errorf("second Interrupt during an unwinding turn returned false; want true (cancel stays registered until the turn's own cleanup)")
	}
	// The turn's gen-keyed cleanup is what actually deregisters it.
	a.clearCancelInFlight(a.cancelInFlightGen)
	if got := a.Interrupt(); got {
		t.Errorf("Interrupt after clearCancelInFlight returned true, want false")
	}
}

// TestAgent_Interrupt_TurnInFlightSurvivesUnwind pins the deliberate
// side effect of keeping the cancel registered: turnInFlight stays true
// through the unwind, so Compact / Checkpoint keep refusing their
// mid-turn boundary writes (#355) during exactly the window those
// refusals protect. Before the fix, an interrupt made the agent look
// idle instantly and a /compact could land while the runner was still
// flushing.
func TestAgent_Interrupt_TurnInFlightSurvivesUnwind(t *testing.T) {
	t.Parallel()

	provider := mock.NewEcho()
	m, err := provider.Model(context.Background(), "echo")
	if err != nil {
		t.Fatalf("model: %v", err)
	}
	a, err := New(m)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	_, turnCancel := context.WithCancel(context.Background())
	gen := a.setCancelInFlight(turnCancel)
	if !a.Interrupt() {
		t.Fatalf("Interrupt returned false with a cancel registered")
	}
	if !a.turnInFlight() {
		t.Errorf("turnInFlight false immediately after Interrupt; want true until the turn unwinds")
	}
	a.clearCancelInFlight(gen)
	if a.turnInFlight() {
		t.Errorf("turnInFlight true after the turn's cleanup ran")
	}
}

// TestAgent_TurnInFlight_ExportedTracksRegistration pins the exported
// accessor #796 added: pkg/compose's auto-continue asks it whether a
// session's "unanswered user message" tail is an interrupted turn or one
// still generating, so it has to track the same registration Interrupt
// acts on — including on a nil receiver, which the auto-continue call
// sites can reach for a hand-constructed agent.
func TestAgent_TurnInFlight_ExportedTracksRegistration(t *testing.T) {
	t.Parallel()

	var nilAgent *Agent
	if nilAgent.TurnInFlight() {
		t.Errorf("TurnInFlight on a nil agent = true, want false")
	}

	provider := mock.NewEcho()
	m, err := provider.Model(context.Background(), "echo")
	if err != nil {
		t.Fatalf("model: %v", err)
	}
	a, err := New(m)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	if a.TurnInFlight() {
		t.Errorf("TurnInFlight = true on a fresh agent, want false")
	}
	_, turnCancel := context.WithCancel(context.Background())
	defer turnCancel()
	gen := a.setCancelInFlight(turnCancel)
	if !a.TurnInFlight() {
		t.Errorf("TurnInFlight = false with a turn registered, want true")
	}
	a.clearCancelInFlight(gen)
	if a.TurnInFlight() {
		t.Errorf("TurnInFlight = true after the turn's cleanup ran, want false")
	}
}
