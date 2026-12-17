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
	"errors"
	"iter"
	"slices"
	"sync"
	"testing"

	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/auth"
)

// The prompt_id an inject returns has to be THE id — the one stamped
// on the queued message and published on the `inbox`/queued event —
// not a second one minted for the caller. An id that names nothing on
// the wire is worse than no id: the client keys state on it and waits
// for a turn that can never mention it (#840).

// captureInboxIDs wires an operator emitter that records the PromptID
// of every `inbox` event, and returns the accessor.
func captureInboxIDs(a *Agent) func() []string {
	var ids []string
	a.SetOperatorEventEmitter(func(eventType string, payload any) {
		if eventType != wire.EventInbox {
			return
		}
		ev, ok := payload.(wire.InboxEvent)
		if !ok {
			return
		}
		ids = append(ids, ev.PromptID)
	})
	return func() []string { return ids }
}

func TestInjectWithID_ReturnsTheIDOnTheQueuedMessage(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(*Agent) (string, error)
	}{
		{"waking", func(a *Agent) (string, error) {
			return a.InjectAsContextWithID(context.Background(), "hello", auth.Caller{Identity: "op"})
		}},
		{"deferred", func(a *Agent) (string, error) {
			return a.QueueAsContextWithID(context.Background(), "hello", auth.Caller{Identity: "op"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := &Agent{inbox: newInbox()}
			events := captureInboxIDs(a)

			id, err := tc.call(a)
			if err != nil {
				t.Fatalf("inject: %v", err)
			}
			if id == "" {
				t.Fatal("returned prompt id is empty")
			}
			msgs := a.inbox.drain()
			if len(msgs) != 1 {
				t.Fatalf("drained %d messages, want 1", len(msgs))
			}
			if msgs[0].id != id {
				t.Errorf("returned id = %q, queued id = %q; they must be the same handle", id, msgs[0].id)
			}
			if got := events(); len(got) != 1 || got[0] != id {
				t.Errorf("`inbox` event ids = %v, want exactly [%q]", got, id)
			}
		})
	}
}

// The id-returning entry points must be the SAME operation as the ones
// they shadow, not a third delivery mode. QueueAsContextWithID in
// particular must keep not waking — an id is not worth a preemption.
func TestInjectWithID_KeepsTheDeliverySemantics(t *testing.T) {
	t.Parallel()
	a := &Agent{inbox: newInbox()}
	if _, err := a.QueueAsContextWithID(context.Background(), "fyi", auth.Caller{}); err != nil {
		t.Fatalf("QueueAsContextWithID: %v", err)
	}
	select {
	case <-a.InboxArrived():
		t.Fatal("QueueAsContextWithID fired InboxArrived; the deferred path must not drive a turn")
	default:
	}

	b := &Agent{inbox: newInbox()}
	if _, err := b.InjectAsContextWithID(context.Background(), "act on this", auth.Caller{}); err != nil {
		t.Fatalf("InjectAsContextWithID: %v", err)
	}
	select {
	case <-b.InboxArrived():
	default:
		t.Error("InjectAsContextWithID did not fire InboxArrived; the waking path must")
	}
}

// The error paths return no id, so a caller can't mistake a
// zero-value string for a real handle on a message that was never
// queued.
func TestInjectWithID_ReturnsNoIDOnFailure(t *testing.T) {
	t.Parallel()
	a := &Agent{inbox: newInbox()}
	a.inbox.close()

	id, err := a.InjectAsContextWithID(context.Background(), "hello", auth.Caller{})
	if err == nil {
		t.Fatal("inject into a closed inbox succeeded, want ErrInboxClosed")
	}
	if id != "" {
		t.Errorf("prompt id = %q on a failed inject, want empty", id)
	}
}

// promptIDCapture records inbox queued/dequeued events, turn-complete
// frames, and turn-error frames emitted during Agent.Run (#943).
type promptIDCapture struct {
	mu       sync.Mutex
	queued   []string
	dequeued []string
	complete []wire.TurnComplete
	turnErrs []wire.TurnError
}

func (c *promptIDCapture) attach(a *Agent) {
	a.SetOperatorEventEmitter(func(eventType string, payload any) {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch eventType {
		case wire.EventInbox:
			ev, ok := payload.(wire.InboxEvent)
			if !ok {
				return
			}
			switch ev.State {
			case wire.InboxStateQueued:
				c.queued = append(c.queued, ev.PromptID)
			case wire.InboxStateDequeued:
				c.dequeued = append(c.dequeued, ev.PromptID)
			}
		case wire.EventTurnComplete:
			if ev, ok := payload.(wire.TurnComplete); ok {
				c.complete = append(c.complete, ev)
			}
		case wire.EventTurnError:
			if ev, ok := payload.(wire.TurnError); ok {
				c.turnErrs = append(c.turnErrs, ev)
			}
		}
	})
}

func (c *promptIDCapture) queuedIDs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.queued...)
}

func (c *promptIDCapture) dequeuedIDs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.dequeued...)
}

func (c *promptIDCapture) completes() []wire.TurnComplete {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]wire.TurnComplete(nil), c.complete...)
}

func (c *promptIDCapture) turnErrors() []wire.TurnError {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]wire.TurnError(nil), c.turnErrs...)
}

func TestDrainInboxFull_PromptIDSelection(t *testing.T) {
	t.Parallel()

	t.Run("empty inbox returns empty promptID", func(t *testing.T) {
		t.Parallel()
		a := &Agent{inbox: newInbox()}
		if got := a.drainInboxFull().promptID; got != "" {
			t.Errorf("promptID = %q, want empty", got)
		}
	})

	t.Run("multiple waking injects pick the last non-empty promptID", func(t *testing.T) {
		t.Parallel()
		a := &Agent{inbox: newInbox()}
		id1, err := a.InjectAsContextWithID(context.Background(), "first", auth.Caller{Identity: "alice"})
		if err != nil {
			t.Fatalf("inject 1: %v", err)
		}
		id2, err := a.InjectAsContextWithID(context.Background(), "second", auth.Caller{Identity: "bob"})
		if err != nil {
			t.Fatalf("inject 2: %v", err)
		}
		// Anonymous waking inject after a named caller: originator stays bob,
		// but promptID tracks the most recent waking ask regardless of identity.
		id3, err := a.InjectAsContextWithID(context.Background(), "third", auth.Caller{})
		if err != nil {
			t.Fatalf("inject 3: %v", err)
		}
		if id1 == "" || id2 == "" || id3 == "" {
			t.Fatalf("empty prompt id minted: %q %q %q", id1, id2, id3)
		}
		d := a.drainInboxFull()
		if d.promptID != id3 {
			t.Errorf("promptID = %q, want %q (last waking inject)", d.promptID, id3)
		}
		if d.originator.Identity != "bob" {
			t.Errorf("originator = %q, want bob", d.originator.Identity)
		}
	})

	t.Run("trailing deferred message does not steal promptID from waking inject", func(t *testing.T) {
		t.Parallel()
		a := &Agent{inbox: newInbox()}
		w1, err := a.InjectAsContextWithID(context.Background(), "restart deployment", auth.Caller{Identity: "alice"})
		if err != nil {
			t.Fatalf("waking inject: %v", err)
		}
		if _, err := a.QueueAsContextWithID(context.Background(), "metric spike", auth.Caller{Identity: "watcher"}); err != nil {
			t.Fatalf("deferred inject: %v", err)
		}
		d := a.drainInboxFull()
		if d.promptID != w1 {
			t.Errorf("promptID = %q, want %q (waking inject beats trailing deferred)", d.promptID, w1)
		}
		if d.originator.Identity != "alice" {
			t.Errorf("originator = %q, want alice", d.originator.Identity)
		}
	})

	t.Run("waking inject beats earlier deferred message", func(t *testing.T) {
		t.Parallel()
		a := &Agent{inbox: newInbox()}
		if _, err := a.QueueAsContextWithID(context.Background(), "fyi", auth.Caller{Identity: "watcher"}); err != nil {
			t.Fatalf("deferred inject: %v", err)
		}
		w2, err := a.InjectAsContextWithID(context.Background(), "check pods", auth.Caller{Identity: "alice"})
		if err != nil {
			t.Fatalf("waking inject: %v", err)
		}
		if got := a.drainInboxFull().promptID; got != w2 {
			t.Errorf("promptID = %q, want %q", got, w2)
		}
	})

	t.Run("all-deferred batch picks last deferred promptID", func(t *testing.T) {
		t.Parallel()
		a := &Agent{inbox: newInbox()}
		if _, err := a.QueueAsContextWithID(context.Background(), "signal 1", auth.Caller{Identity: "watcher-a"}); err != nil {
			t.Fatalf("deferred 1: %v", err)
		}
		q2, err := a.QueueAsContextWithID(context.Background(), "signal 2", auth.Caller{Identity: "watcher-b"})
		if err != nil {
			t.Fatalf("deferred 2: %v", err)
		}
		d := a.drainInboxFull()
		if d.promptID != q2 {
			t.Errorf("promptID = %q, want %q (last deferred when nothing woke)", d.promptID, q2)
		}
		if d.originator.Identity != "watcher-b" {
			t.Errorf("originator = %q, want watcher-b", d.originator.Identity)
		}
	})

	t.Run("empty trailing message id does not clobber earlier id", func(t *testing.T) {
		t.Parallel()
		a := &Agent{inbox: newInbox()}
		a.inbox.messages = []inboxMessage{
			{id: "id-1", text: "first"},
			{id: "", text: "no id"},
		}
		if got := a.drainInboxFull().promptID; got != "id-1" {
			t.Errorf("promptID = %q, want %q", got, "id-1")
		}
	})
}

// #943 regression: turn-complete must carry the prompt_id assigned by
// InjectAsContextWithID (matching inbox/queued and inbox/dequeued), and
// a subsequent direct turn with an empty inbox must mint a fresh id
// instead of reusing the prior turn's handle.
func TestRun_TurnCompletePromptIDMatchesInject(t *testing.T) {
	t.Parallel()
	a := newDeferredTestAgent(t)
	var cap promptIDCapture
	cap.attach(a)

	id, err := a.InjectAsContextWithID(context.Background(), "what is the cluster doing", auth.Caller{Identity: "op"})
	if err != nil {
		t.Fatalf("InjectAsContextWithID: %v", err)
	}
	for _, runErr := range a.Run(context.Background(), "") {
		if runErr != nil {
			t.Fatalf("Run (injected): %v", runErr)
		}
	}

	if got := cap.queuedIDs(); !slices.Equal(got, []string{id}) {
		t.Errorf("inbox/queued ids = %v, want [%q]", got, id)
	}
	if got := cap.dequeuedIDs(); !slices.Equal(got, []string{id}) {
		t.Errorf("inbox/dequeued ids = %v, want [%q]", got, id)
	}
	completes := cap.completes()
	if len(completes) != 1 {
		t.Fatalf("turn-complete count = %d, want 1", len(completes))
	}
	if completes[0].PromptID != id {
		t.Errorf("turn-complete.PromptID = %q, want %q (the id returned by inject)", completes[0].PromptID, id)
	}

	// Direct turn with an empty inbox mints a fresh, distinct prompt_id.
	for _, runErr := range a.Run(context.Background(), "direct follow-up") {
		if runErr != nil {
			t.Fatalf("Run (direct): %v", runErr)
		}
	}
	completes = cap.completes()
	if len(completes) != 2 {
		t.Fatalf("turn-complete count = %d, want 2", len(completes))
	}
	if got := completes[1].PromptID; got == "" || got == id {
		t.Errorf("direct turn prompt_id = %q, want non-empty and distinct from prior inject %q", got, id)
	}
}

// #943 coalescing: N injects drained by one turn emit dequeued for every
// id and name the turn on turn-complete with the last waking inject's id
// (or the last deferred inject's id when nothing woke).
func TestRun_TurnCompletePromptID_CoalescedBatch(t *testing.T) {
	t.Parallel()

	t.Run("waking batch with trailing deferred selects last waking id", func(t *testing.T) {
		t.Parallel()
		a := newDeferredTestAgent(t)
		var cap promptIDCapture
		cap.attach(a)

		w1, err := a.InjectAsContextWithID(context.Background(), "ask 1", auth.Caller{Identity: "alice"})
		if err != nil {
			t.Fatalf("inject 1: %v", err)
		}
		w2, err := a.InjectAsContextWithID(context.Background(), "ask 2", auth.Caller{Identity: "bob"})
		if err != nil {
			t.Fatalf("inject 2: %v", err)
		}
		q3, err := a.QueueAsContextWithID(context.Background(), "passive signal", auth.Caller{Identity: "watcher"})
		if err != nil {
			t.Fatalf("deferred 3: %v", err)
		}

		for _, runErr := range a.Run(context.Background(), "") {
			if runErr != nil {
				t.Fatalf("Run: %v", runErr)
			}
		}
		if got := cap.dequeuedIDs(); !slices.Equal(got, []string{w1, w2, q3}) {
			t.Errorf("inbox/dequeued ids = %v, want [%q %q %q]", got, w1, w2, q3)
		}
		if got := cap.completes(); len(got) != 1 || got[0].PromptID != w2 {
			t.Errorf("turn-complete = %+v, want PromptID = %q", got, w2)
		}
	})

	t.Run("all-deferred batch drained by next turn selects last deferred id", func(t *testing.T) {
		t.Parallel()
		a := newDeferredTestAgent(t)
		var cap promptIDCapture
		cap.attach(a)

		q1, err := a.QueueAsContextWithID(context.Background(), "signal 1", auth.Caller{Identity: "watcher-a"})
		if err != nil {
			t.Fatalf("deferred 1: %v", err)
		}
		q2, err := a.QueueAsContextWithID(context.Background(), "signal 2", auth.Caller{Identity: "watcher-b"})
		if err != nil {
			t.Fatalf("deferred 2: %v", err)
		}

		for _, runErr := range a.Run(context.Background(), "periodic check") {
			if runErr != nil {
				t.Fatalf("Run: %v", runErr)
			}
		}
		if got := cap.dequeuedIDs(); !slices.Equal(got, []string{q1, q2}) {
			t.Errorf("inbox/dequeued ids = %v, want [%q %q]", got, q1, q2)
		}
		if got := cap.completes(); len(got) != 1 || got[0].PromptID != q2 {
			t.Errorf("turn-complete = %+v, want PromptID = %q", got, q2)
		}
	})
}

// #943 on failing turns: the durable turn-error row persisted alongside
// EventTurnError must carry the drained inject's prompt_id rather than
// a fresh UUID, while a pre-flight refusal (above drain-inbox) keeps
// leaving the message queued and omitting prompt_id.
func TestRun_TurnErrorRowPromptIDMatchesInject(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, DefaultAppName, "u", "s-943-err")

	llm := &errThenRecordLLM{err: errors.New("Error 429, RESOURCE_EXHAUSTED: quota exceeded")}
	a, err := New(llm, WithEventLog(h), WithSession("u", "s-943-err"))
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	var cap promptIDCapture
	cap.attach(a)

	id, err := a.InjectAsContextWithID(context.Background(), "failing ask", auth.Caller{Identity: "alice"})
	if err != nil {
		t.Fatalf("InjectAsContextWithID: %v", err)
	}
	for range a.Run(context.Background(), "") { //nolint:revive // draining failed turn
	}

	if got := cap.dequeuedIDs(); !slices.Equal(got, []string{id}) {
		t.Errorf("inbox/dequeued ids = %v, want [%q]", got, id)
	}
	errs := rowsBy(sessionEvents(t, a), wire.TurnErrorEventAuthor)
	if len(errs) != 1 {
		t.Fatalf("durable turn-error rows = %d, want 1", len(errs))
	}
	if got, _ := errs[0].CustomMetadata["prompt_id"].(string); got != id {
		t.Errorf("turn-error row prompt_id = %q, want %q", got, id)
	}
	if got := cap.turnErrors(); len(got) != 1 || got[0].EventID != errs[0].ID {
		t.Errorf("typed turn-error frames = %+v, want EventID = %q", got, errs[0].ID)
	}
}

// Pre-flight refusals run above drain-inbox (#145): a queued inject stays
// in the inbox and the refusal row still carries no prompt_id (#1258).
func TestRun_PreflightRefusalWithQueuedInjectOmitsPromptID(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, DefaultAppName, "u", "s-943-refused")

	a, err := New(oneShotLLM{}, WithEventLog(h), WithSession("u", "s-943-refused"),
		WithCostCeiling(CostCeiling{MaxSessionUSD: 1}))
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	a.mu.Lock()
	a.costCeilingExceeded, a.costCeilingReason = true, "per-session cost ceiling exceeded"
	a.mu.Unlock()

	if _, err := a.InjectAsContextWithID(context.Background(), "queued while halted", auth.Caller{Identity: "alice"}); err != nil {
		t.Fatalf("InjectAsContextWithID: %v", err)
	}
	for range a.Run(context.Background(), "") { //nolint:revive // draining refused turn
	}
	if got := a.PendingInboxCount(); got != 1 {
		t.Errorf("PendingInboxCount = %d, want 1 (refusal must not drain inbox)", got)
	}
	errs := rowsBy(sessionEvents(t, a), wire.TurnErrorEventAuthor)
	if len(errs) != 1 {
		t.Fatalf("turn-error rows = %d, want 1", len(errs))
	}
	if got, has := errs[0].CustomMetadata["prompt_id"]; has {
		t.Errorf("refused turn-error row has prompt_id = %v, want omitted", got)
	}
}

// RunContent leaves the inbox intact (#1469), so it must mint a fresh
// prompt_id instead of claiming a still-queued inbox message's id.
func TestRunContent_DoesNotClaimQueuedInboxPromptID(t *testing.T) {
	t.Parallel()
	a := newDeferredTestAgent(t)
	var cap promptIDCapture
	cap.attach(a)

	id, err := a.InjectAsContextWithID(context.Background(), "queued for next text turn", auth.Caller{Identity: "alice"})
	if err != nil {
		t.Fatalf("InjectAsContextWithID: %v", err)
	}
	msg := genai.NewContentFromText("resume content", genai.RoleUser)
	for _, runErr := range a.RunContent(context.Background(), msg) {
		if runErr != nil {
			t.Fatalf("RunContent: %v", runErr)
		}
	}
	completes := cap.completes()
	if len(completes) != 1 {
		t.Fatalf("turn-complete after RunContent = %d, want 1", len(completes))
	}
	if got := completes[0].PromptID; got == "" || got == id {
		t.Errorf("RunContent turn-complete.PromptID = %q, want non-empty and != queued %q", got, id)
	}
	if got := a.PendingInboxCount(); got != 1 {
		t.Fatalf("PendingInboxCount = %d, want 1", got)
	}

	// Next text turn drains the queued message and reports its id.
	for _, runErr := range a.Run(context.Background(), "") {
		if runErr != nil {
			t.Fatalf("Run: %v", runErr)
		}
	}
	if got := cap.completes(); len(got) != 2 || got[1].PromptID != id {
		t.Errorf("subsequent Run turn-complete = %+v, want second PromptID = %q", got, id)
	}
}

// promptIDCheckLLM records promptIDFrom(ctx) seen inside GenerateContent so
// tests can assert WithPromptID is stripped before reaching model/tool calls
// and nested Runs (#943).
type promptIDCheckLLM struct {
	mu    sync.Mutex
	sawID []string
}

func (*promptIDCheckLLM) Name() string { return "prompt-id-check" }

func (l *promptIDCheckLLM) GenerateContent(ctx context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.mu.Lock()
	l.sawID = append(l.sawID, promptIDFrom(ctx))
	l.mu.Unlock()
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{
			Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "ok"}}},
			TurnComplete: true,
		}, nil)
	}
}

func (*promptIDCheckLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// #943 external-drain seam: harnesses that drain the inbox before Run to
// apply custom framing (such as core-tui's AutoContinueFromInbox loop)
// use DrainInboxWithID + WithPromptID so turn-complete and durable
// turn-error rows still correlate with POST /inject, while newer in-Run
// injects still win and nested Runs do not inherit WithPromptID.
func TestDrainInboxWithID_AndWithPromptID(t *testing.T) {
	t.Parallel()

	t.Run("DrainInboxWithID + WithPromptID correlates turn-complete and strips runCtx", func(t *testing.T) {
		t.Parallel()
		llm := &promptIDCheckLLM{}
		a, err := New(llm)
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}
		var cap promptIDCapture
		cap.attach(a)

		w1, err := a.InjectAsContextWithID(context.Background(), "check pods", auth.Caller{Identity: "alice"})
		if err != nil {
			t.Fatalf("InjectAsContextWithID: %v", err)
		}
		if _, err := a.QueueAsContextWithID(context.Background(), "fyi context", auth.Caller{Identity: "watcher"}); err != nil {
			t.Fatalf("QueueAsContextWithID: %v", err)
		}

		texts, pid := a.DrainInboxWithID()
		if len(texts) != 2 || pid != w1 {
			t.Fatalf("DrainInboxWithID = (%v, %q), want 2 texts and %q", texts, pid, w1)
		}
		for _, runErr := range a.Run(WithPromptID(context.Background(), pid), FormatAutoContinueInbox(texts)) {
			if runErr != nil {
				t.Fatalf("Run: %v", runErr)
			}
		}
		if got := cap.completes(); len(got) != 1 || got[0].PromptID != w1 {
			t.Errorf("turn-complete = %+v, want PromptID = %q", got, w1)
		}
		if len(llm.sawID) != 1 || llm.sawID[0] != "" {
			t.Errorf("model saw promptIDFrom(runCtx) = %q, want empty (stripped from runCtx)", llm.sawID)
		}
	})

	t.Run("newer inbox inject drained by Run overrides carried WithPromptID", func(t *testing.T) {
		t.Parallel()
		a := newDeferredTestAgent(t)
		var cap promptIDCapture
		cap.attach(a)

		id1, err := a.InjectAsContextWithID(context.Background(), "first", auth.Caller{Identity: "alice"})
		if err != nil {
			t.Fatalf("inject 1: %v", err)
		}
		texts, pid := a.DrainInboxWithID()
		if pid != id1 {
			t.Fatalf("DrainInboxWithID pid = %q, want %q", pid, id1)
		}
		// Second inject arrives between external drain and Run.
		id2, err := a.InjectAsContextWithID(context.Background(), "second", auth.Caller{Identity: "bob"})
		if err != nil {
			t.Fatalf("inject 2: %v", err)
		}
		for _, runErr := range a.Run(WithPromptID(context.Background(), pid), FormatAutoContinueInbox(texts)) {
			if runErr != nil {
				t.Fatalf("Run: %v", runErr)
			}
		}
		if got := cap.completes(); len(got) != 1 || got[0].PromptID != id2 {
			t.Errorf("turn-complete = %+v, want newer drained PromptID = %q", got, id2)
		}
	})

	t.Run("DrainInboxWithID + WithPromptID correlates durable turn-error row", func(t *testing.T) {
		t.Parallel()
		h, cleanup := openTestEventLog(t)
		defer cleanup()
		createTestSession(t, h, DefaultAppName, "u", "s-943-withid-err")

		llm := &errThenRecordLLM{err: errors.New("Error 429, RESOURCE_EXHAUSTED: quota")}
		a, err := New(llm, WithEventLog(h), WithSession("u", "s-943-withid-err"))
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}
		id, err := a.InjectAsContextWithID(context.Background(), "failing ask", auth.Caller{Identity: "alice"})
		if err != nil {
			t.Fatalf("InjectAsContextWithID: %v", err)
		}
		texts, pid := a.DrainInboxWithID()
		if pid != id {
			t.Fatalf("DrainInboxWithID pid = %q, want %q", pid, id)
		}
		for range a.Run(WithPromptID(context.Background(), pid), FormatAutoContinueInbox(texts)) { //nolint:revive // draining failed turn
		}
		errs := rowsBy(sessionEvents(t, a), wire.TurnErrorEventAuthor)
		if len(errs) != 1 {
			t.Fatalf("turn-error rows = %d, want 1", len(errs))
		}
		if got, _ := errs[0].CustomMetadata["prompt_id"].(string); got != id {
			t.Errorf("turn-error row prompt_id = %q, want %q", got, id)
		}
	})
}

// A passive deferred (wake: false) message arriving in the window between
// DrainInboxWithID and Run's drain-inbox (e.g., while pre-turn compaction
// runs) must not steal prompt_id from the waking inject carried on ctx (#943).
func TestDrainInboxWithID_DeferredBetweenDrainAndRunDoesNotStealPromptID(t *testing.T) {
	t.Parallel()
	a := newDeferredTestAgent(t)
	var cap promptIDCapture
	cap.attach(a)

	w1, err := a.InjectAsContextWithID(context.Background(), "check pods", auth.Caller{Identity: "alice"})
	if err != nil {
		t.Fatalf("InjectAsContextWithID: %v", err)
	}
	texts, pid := a.DrainInboxWithID()
	if pid != w1 {
		t.Fatalf("DrainInboxWithID pid = %q, want %q", pid, w1)
	}
	// Deferred watcher note lands after external drain, before Run reaches drain-inbox.
	q2, err := a.QueueAsContextWithID(context.Background(), "metric context", auth.Caller{Identity: "watcher"})
	if err != nil {
		t.Fatalf("QueueAsContextWithID: %v", err)
	}
	for _, runErr := range a.Run(WithPromptID(context.Background(), pid), FormatAutoContinueInbox(texts)) {
		if runErr != nil {
			t.Fatalf("Run: %v", runErr)
		}
	}
	if got := cap.completes(); len(got) != 1 || got[0].PromptID != w1 {
		t.Errorf("turn-complete = %+v, want carried waking PromptID %q (not deferred %q)", got, w1, q2)
	}
}

// When an external caller already drained via DrainInboxWithID (emitting
// inbox/dequeued) and passed WithPromptID, a pre-flight refusal on that
// Run records the carried prompt_id on the durable turn-error row (#943).
func TestDrainInboxWithID_PreflightRefusalRecordsCarriedPromptID(t *testing.T) {
	t.Parallel()
	h, cleanup := openTestEventLog(t)
	defer cleanup()
	createTestSession(t, h, DefaultAppName, "u", "s-943-withid-refused")

	a, err := New(oneShotLLM{}, WithEventLog(h), WithSession("u", "s-943-withid-refused"),
		WithCostCeiling(CostCeiling{MaxSessionUSD: 1}))
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	a.mu.Lock()
	a.costCeilingExceeded, a.costCeilingReason = true, "per-session cost ceiling exceeded"
	a.mu.Unlock()

	id, err := a.InjectAsContextWithID(context.Background(), "already dequeued", auth.Caller{Identity: "alice"})
	if err != nil {
		t.Fatalf("InjectAsContextWithID: %v", err)
	}
	texts, pid := a.DrainInboxWithID()
	if pid != id {
		t.Fatalf("DrainInboxWithID pid = %q, want %q", pid, id)
	}
	for range a.Run(WithPromptID(context.Background(), pid), FormatAutoContinueInbox(texts)) { //nolint:revive // draining refused turn
	}
	errs := rowsBy(sessionEvents(t, a), wire.TurnErrorEventAuthor)
	if len(errs) != 1 {
		t.Fatalf("turn-error rows = %d, want 1", len(errs))
	}
	if got, _ := errs[0].CustomMetadata["prompt_id"].(string); got != id {
		t.Errorf("refusal turn-error row prompt_id = %q, want carried %q", got, id)
	}
}
