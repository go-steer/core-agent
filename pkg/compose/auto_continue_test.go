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

package compose

import (
	"context"
	"iter"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/attach"
	"github.com/go-steer/core-agent/v3/pkg/attachadapter"
	"github.com/go-steer/core-agent/v3/pkg/auth"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

const acUser = "alice"
const acSID = "sid-ac"

// seedAC opens a temp eventlog and seeds the (core-agent, alice,
// sid-ac) session with the given events.
func seedAC(t *testing.T, events ...*session.Event) *eventlog.Handle {
	t.Helper()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), "s.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if _, err := h.Service.Create(ctx, &session.CreateRequest{AppName: "core-agent", UserID: acUser, SessionID: acSID}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	resp, err := h.Service.Get(ctx, &session.GetRequest{AppName: "core-agent", UserID: acUser, SessionID: acSID})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	for _, ev := range events {
		if err := h.Service.AppendEvent(ctx, resp.Session, ev); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
	}
	return h
}

func acUserEvent(text string, ts time.Time) *session.Event {
	ev := session.NewEvent(context.Background(), "inv-u")
	ev.Author = "user"
	ev.Timestamp = ts
	ev.LLMResponse = adkmodel.LLMResponse{
		Content: &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: text}}},
	}
	return ev
}

// acModelEvent stamps ts explicitly: the session service orders
// events by timestamp, so fixtures must be monotonic like real
// histories (a "later" event with an older stamp would reorder).
func acModelEvent(text string, ts time.Time) *session.Event {
	ev := session.NewEvent(context.Background(), "inv-m")
	ev.Author = "core_agent"
	ev.Timestamp = ts
	ev.LLMResponse = adkmodel.LLMResponse{
		Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: text}}},
	}
	return ev
}

// acCallEvent is a model turn that ends in an unanswered functionCall
// (a mid-tool interruption) — the shape whose continuation note carries
// the "re-issue interrupted tool calls" nudge (#624).
func acCallEvent(toolName string, ts time.Time) *session.Event {
	ev := session.NewEvent(context.Background(), "inv-call")
	ev.Author = "core_agent"
	ev.Timestamp = ts
	ev.LLMResponse = adkmodel.LLMResponse{
		Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
			{Text: "calling a tool"},
			{FunctionCall: &genai.FunctionCall{ID: "c1", Name: toolName}},
		}},
	}
	return ev
}

// acAgent builds an agent bound to the seeded triple without starting
// a wake loop, so the test can observe the inbox deterministically.
func acAgent(t *testing.T, h *eventlog.Handle) *agent.Agent {
	t.Helper()
	ag, err := agent.New(stubLLM{}, agent.WithEventLog(h), agent.WithSession(acUser, acSID))
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	return ag
}

func acDeps(h *eventlog.Handle, freshness time.Duration) SessionFactoryDeps {
	return SessionFactoryDeps{
		DaemonCtx:             context.Background(),
		EventlogHandle:        h,
		AutoContinueEnabled:   true,
		AutoContinueFreshness: freshness,
	}
}

// scanDeps builds full boot-scan deps: real temp eventlog, real ACL
// store on the same DB, registry with the production resumer wired.
// The wake loops started by resumed agents run against stubLLM (their
// turns fail and log; the loop stays alive) — the scan's observable
// contract here is registry membership + the boot-log record.
func scanDeps(t *testing.T, h *eventlog.Handle) SessionFactoryDeps {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	// Cancel AND join. Cleanups run LIFO and openAC's h.Close() is
	// registered before this one, so this fires first — but cancelling
	// the daemon context only signals the wake loops the scan's resumes
	// started, and a signalled loop can still be mid-query against the
	// handle Close is about to tear down (#751). The join is what makes
	// the ordering real rather than probable.
	wakeLoops := &WakeLoopGroup{}
	t.Cleanup(func() {
		cancel()
		if !wakeLoops.WaitFor(30 * time.Second) {
			t.Error("wake loops did not return within 30s of daemon-context cancel; closing the eventlog under them would race")
		}
	})
	store, err := attach.NewSessionACLStore(context.Background(), h.DB)
	if err != nil {
		t.Fatalf("NewSessionACLStore: %v", err)
	}
	deps := SessionFactoryDeps{
		DaemonCtx:             ctx,
		WakeLoops:             wakeLoops,
		Model:                 stubLLM{},
		Template:              permissions.New(permissions.Options{}),
		EventlogHandle:        h,
		ACLStore:              store,
		AutoContinueEnabled:   true,
		AutoContinueFreshness: time.Hour,
	}
	deps.Registry = attach.NewSessionRegistryWithStore(store).WithResumer(BuildSessionResumer(deps))
	return deps
}

func putACLRow(t *testing.T, store attach.SessionACLStore, sid string) {
	t.Helper()
	if err := store.Put(context.Background(), attach.SessionACLRow{
		AppName: "core-agent", UserID: acUser, SessionID: sid, Owner: acUser,
	}); err != nil {
		t.Fatalf("ACL Put(%s): %v", sid, err)
	}
}

func seedACSession(t *testing.T, h *eventlog.Handle, sid string, events ...*session.Event) {
	t.Helper()
	ctx := context.Background()
	if _, err := h.Service.Create(ctx, &session.CreateRequest{AppName: "core-agent", UserID: acUser, SessionID: sid}); err != nil {
		t.Fatalf("Create(%s): %v", sid, err)
	}
	resp, err := h.Service.Get(ctx, &session.GetRequest{AppName: "core-agent", UserID: acUser, SessionID: sid})
	if err != nil {
		t.Fatalf("Get(%s): %v", sid, err)
	}
	for _, ev := range events {
		if err := h.Service.AppendEvent(ctx, resp.Session, ev); err != nil {
			t.Fatalf("AppendEvent(%s): %v", sid, err)
		}
	}
}

func openAC(t *testing.T) *eventlog.Handle {
	t.Helper()
	h, err := eventlog.Open(context.Background(), sqlite.Open(filepath.Join(t.TempDir(), "s.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func TestAutoContinueBootScan_ContinuesInterruptedSkipsCompleted(t *testing.T) {
	t.Parallel()
	h := openAC(t)
	seedACSession(t, h, "sid-hung", acUserEvent("hello?", time.Now().Add(-5*time.Minute)))
	seedACSession(t, h, "sid-done",
		acUserEvent("q", time.Now().Add(-10*time.Minute)),
		acModelEvent("answered", time.Now().Add(-9*time.Minute)))
	deps := scanDeps(t, h)
	putACLRow(t, deps.ACLStore, "sid-hung")
	putACLRow(t, deps.ACLStore, "sid-done")

	AutoContinueBootScan(deps, 10)

	boots, err := h.RecentBoots(context.Background(), time.Now().Add(-time.Minute))
	if err != nil || len(boots) != 1 {
		t.Fatalf("boot log = (%v, %v), want exactly one record", boots, err)
	}
	if len(boots[0].Attempted) != 1 || boots[0].Attempted[0] != "sid-hung" {
		t.Errorf("attempted = %v, want [sid-hung] (completed session must not be touched)", boots[0].Attempted)
	}
}

func TestAutoContinueBootScan_BreakerAndSingleRetry(t *testing.T) {
	t.Parallel()
	t.Run("breaker trips after repeated attempting boots", func(t *testing.T) {
		t.Parallel()
		h := openAC(t)
		seedACSession(t, h, "sid-hung", acUserEvent("hello?", time.Now()))
		deps := scanDeps(t, h)
		putACLRow(t, deps.ACLStore, "sid-hung")
		for i := 0; i < 3; i++ {
			if _, err := h.RecordBoot(context.Background(), time.Now().Add(-time.Duration(i+1)*time.Minute), []string{"other-sid"}); err != nil {
				t.Fatalf("RecordBoot: %v", err)
			}
		}
		AutoContinueBootScan(deps, 10)
		boots, _ := h.RecentBoots(context.Background(), time.Now().Add(-breakerWindow))
		if len(boots) != 3 {
			t.Errorf("boot log has %d records, want 3 — a tripped breaker must stand down without recording an attempt", len(boots))
		}
	})
	t.Run("session attempted in a recent boot is skipped", func(t *testing.T) {
		t.Parallel()
		h := openAC(t)
		seedACSession(t, h, "sid-hung", acUserEvent("hello?", time.Now()))
		deps := scanDeps(t, h)
		putACLRow(t, deps.ACLStore, "sid-hung")
		if _, err := h.RecordBoot(context.Background(), time.Now().Add(-time.Minute), []string{"sid-hung"}); err != nil {
			t.Fatalf("RecordBoot: %v", err)
		}
		AutoContinueBootScan(deps, 10)
		boots, _ := h.RecentBoots(context.Background(), time.Now().Add(-breakerWindow))
		if len(boots) != 2 {
			t.Fatalf("boot log has %d records, want 2", len(boots))
		}
		if len(boots[1].Attempted) != 0 {
			t.Errorf("second boot attempted = %v, want empty (single automatic retry already spent)", boots[1].Attempted)
		}
	})
	t.Run("cumulative cap stops a self-renewing session", func(t *testing.T) {
		t.Parallel()
		h := openAC(t)
		// Fresh interrupted tail every time (a poisoned continuation
		// that makes partial progress before dying renews itself) —
		// only the attempt COUNT can terminate this.
		seedACSession(t, h, "sid-poison", acUserEvent("hello?", time.Now()))
		deps := scanDeps(t, h)
		putACLRow(t, deps.ACLStore, "sid-poison")
		// Three prior attempts spread outside the breaker window but
		// inside the lookback: single-retry and breaker both pass,
		// the cumulative cap must not.
		for i := 0; i < 3; i++ {
			if _, err := h.RecordBoot(context.Background(), time.Now().Add(-time.Duration(15+10*i)*time.Minute), []string{"sid-poison"}); err != nil {
				t.Fatalf("RecordBoot: %v", err)
			}
		}
		AutoContinueBootScan(deps, 10)
		boots, _ := h.RecentBoots(context.Background(), time.Now().Add(-time.Minute))
		if len(boots) != 1 || len(boots[0].Attempted) != 0 {
			t.Errorf("this boot's record = %+v, want empty attempted (cumulative cap reached)", boots)
		}
	})
	t.Run("boot intent is recorded before resumes are driven", func(t *testing.T) {
		t.Parallel()
		h := openAC(t)
		seedACSession(t, h, "sid-hung", acUserEvent("hello?", time.Now()))
		deps := scanDeps(t, h)
		putACLRow(t, deps.ACLStore, "sid-hung")
		// Nil out the registry's resumer path by using a fresh
		// registry with NO resumer: Lookup will fail — but the boot
		// record must exist anyway (write-ahead), listing the intent.
		deps.Registry = attach.NewSessionRegistryWithStore(deps.ACLStore)
		AutoContinueBootScan(deps, 10)
		boots, _ := h.RecentBoots(context.Background(), time.Now().Add(-time.Minute))
		if len(boots) != 1 || len(boots[0].Attempted) != 1 || boots[0].Attempted[0] != "sid-hung" {
			t.Errorf("boot log = %+v, want write-ahead intent [sid-hung] even though the resume failed", boots)
		}
	})
	t.Run("max_per_boot caps oldest-first", func(t *testing.T) {
		t.Parallel()
		h := openAC(t)
		seedACSession(t, h, "sid-older", acUserEvent("hello?", time.Now().Add(-30*time.Minute)))
		seedACSession(t, h, "sid-newer", acUserEvent("hello?", time.Now().Add(-5*time.Minute)))
		deps := scanDeps(t, h)
		putACLRow(t, deps.ACLStore, "sid-older")
		putACLRow(t, deps.ACLStore, "sid-newer")
		AutoContinueBootScan(deps, 1)
		boots, _ := h.RecentBoots(context.Background(), time.Now().Add(-breakerWindow))
		if len(boots) != 1 || len(boots[0].Attempted) != 1 || boots[0].Attempted[0] != "sid-older" {
			t.Errorf("attempted = %+v, want exactly [sid-older]", boots)
		}
	})
}

// countAttempted totals how many times sid appears across all boot
// records — i.e. how deep the per-session cumulative cap has been
// charged. The #575 fleet fix must keep this at 0 for a session no
// daemon ever actually continued (every peer lost the run lock).
func countAttempted(boots []eventlog.BootRecord, sid string) int {
	n := 0
	for _, b := range boots {
		for _, s := range b.Attempted {
			if s == sid {
				n++
			}
		}
	}
	return n
}

// TestAutoContinueBootScan_FleetLockLoserRefundsCap is the #575 defect-B
// accounting gate. A daemon that boot-scans a session another daemon
// already owns (run lock held) made NO real continuation attempt — yet
// the write-ahead record charged one. In a fleet all sharing one
// eventlog, every boot-scanning peer but the lock winner burns an attempt
// this way; after maxAttemptsPerSession such boots the session is capped
// out having never once been continued. The lock-loser must REFUND its
// write-ahead charge.
//
// Fails-first: pre-fix records the candidate unconditionally, so a
// lock-held scan leaves Attempted == [sid] and repeated scans exhaust the
// cap.
func TestAutoContinueBootScan_FleetLockLoserRefundsCap(t *testing.T) {
	t.Parallel()
	h := openAC(t)
	seedACSession(t, h, "sid-hung", acUserEvent("hello?", time.Now()))
	deps := scanDeps(t, h)
	putACLRow(t, deps.ACLStore, "sid-hung")

	// A peer daemon owns the run lock across every scan below.
	lock, err := h.AcquireLock(context.Background(), "core-agent", acUser, "sid-hung")
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}

	// Three lock-losing boots (a three-daemon fleet, or one daemon
	// retrying three times) must not charge the session even once.
	for i := 0; i < 3; i++ {
		AutoContinueBootScan(deps, 10)
	}
	boots, err := h.RecentBoots(context.Background(), time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("RecentBoots: %v", err)
	}
	if got := countAttempted(boots, "sid-hung"); got != 0 {
		t.Fatalf("sid-hung charged %d times across lock-held scans, want 0 — a fleet of lock-losers must not burn the cap", got)
	}

	// Cap intact: once the lock frees, a scan continues the session for
	// real (a fresh attempt is now recorded).
	lock.Release()
	AutoContinueBootScan(deps, 10)
	boots, err = h.RecentBoots(context.Background(), time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("RecentBoots: %v", err)
	}
	if got := countAttempted(boots, "sid-hung"); got != 1 {
		t.Errorf("sid-hung charged %d times after the lock freed, want exactly 1 (the cap was preserved, so the real attempt still lands)", got)
	}
}

// TestAutoContinueRetryLoop_SelfHealsAfterTransientLock is the #575
// defect-B retry gate. A continuation that fails for a TRANSIENT reason
// (here: the run lock briefly held by a peer) is stranded until a reboot
// or a human message, because the boot scan is one-shot per boot. The
// in-lifetime retry loop must self-heal it once the transient condition
// clears.
//
// Fails-first: pre-fix has no retry driver, so nothing re-attempts after
// the lock frees and the poll times out.
func TestAutoContinueRetryLoop_SelfHealsAfterTransientLock(t *testing.T) {
	t.Parallel()
	h := openAC(t)
	seedACSession(t, h, "sid-hung", acUserEvent("hello?", time.Now()))
	deps := scanDeps(t, h)
	putACLRow(t, deps.ACLStore, "sid-hung")

	// Hold the lock so the first ticks can't continue the session (each
	// must refund, per the accounting gate above), then release it.
	lock, err := h.AcquireLock(context.Background(), "core-agent", acUser, "sid-hung")
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		AutoContinueRetryLoop(ctx, 20*time.Millisecond, func() { AutoContinueBootScan(deps, 10) })
	}()
	// Honor AutoContinueRetryLoop's contract: cancel THEN join before the
	// eventlog Handle closes. cancel() only signals — a tick already inside
	// AutoContinueBootScan → AcquireLock keeps running, so without the join
	// openAC's LIFO h.Close() cleanup can nil the Handle mid-pass and race
	// (go test -race). This cleanup is registered after openAC's, so LIFO
	// runs it first: loop fully drained before the DB tears down.
	t.Cleanup(func() { cancel(); <-loopDone })

	// Let a few ticks fire against the held lock, then free it.
	time.Sleep(80 * time.Millisecond)
	lock.Release()

	// A later tick must now continue the session. Poll the boot log for
	// the recorded attempt.
	deadline := time.Now().Add(3 * time.Second)
	for {
		boots, err := h.RecentBoots(context.Background(), time.Now().Add(-time.Minute))
		if err != nil {
			t.Fatalf("RecentBoots: %v", err)
		}
		if countAttempted(boots, "sid-hung") >= 1 {
			return // self-healed after the transient lock cleared
		}
		if time.Now().After(deadline) {
			t.Fatal("retry loop never continued the session after the lock freed — no in-lifetime self-heal")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// blockingLLM holds a turn open: GenerateContent closes entered (once)
// and then blocks until release is closed. That gives a test a real turn
// in flight with a channel handshake instead of a sleep — the agent's
// cancel-in-flight registration happens before the runner is driven, so
// once entered fires, Agent.TurnInFlight is true and stays true until
// the response below has been yielded and drained.
type blockingLLM struct {
	enteredOnce sync.Once
	entered     chan struct{}
	release     chan struct{}
}

func newBlockingLLM() *blockingLLM {
	return &blockingLLM{entered: make(chan struct{}), release: make(chan struct{})}
}

func (*blockingLLM) Name() string { return "blocking" }

func (l *blockingLLM) GenerateContent(ctx context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		l.enteredOnce.Do(func() { close(l.entered) })
		select {
		case <-l.release:
		case <-ctx.Done():
			return
		}
		yield(&adkmodel.LLMResponse{
			Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "the long answer, at last"}}},
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
		}, nil)
	}
}

func (*blockingLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// TestAutoContinueBootScan_SkipsSessionWithLocalTurnInFlight is the #796
// gate. The in-lifetime retry driver re-runs this exact pass on a timer,
// and a session that is MID-TURN presents the same committed tail as one
// that was interrupted: the user's message with no model reply yet. Live
// evidence from a v2.9.0-dev daemon shows a ~22s generation declared
// interrupted 10s in, a continuation note queued on the inbox, and a
// duplicate reply the moment the real turn finished.
//
// Fails-first: pre-fix, lockClassifyInject consults only the tail (plus
// the run lock, which an ordinary attach/wake-loop turn does not hold),
// so the in-flight subtest gets the continuation note injected.
func TestAutoContinueBootScan_SkipsSessionWithLocalTurnInFlight(t *testing.T) {
	t.Parallel()
	const sid = "sid-live"

	// scanWithTurn seeds one session whose committed tail is an
	// unanswered user message, registers a real agent for it, optionally
	// starts a turn that is still generating, runs the pass the retry
	// driver runs, and reports what landed in the inbox.
	scanWithTurn := func(t *testing.T, inFlight bool) []string {
		t.Helper()
		h := openAC(t)
		seedACSession(t, h, sid, acUserEvent("write me a long answer", time.Now()))
		deps := scanDeps(t, h)
		putACLRow(t, deps.ACLStore, sid)

		llm := newBlockingLLM()
		ag, err := agent.New(llm,
			agent.WithEventLog(h),
			agent.WithSession(acUser, sid),
			agent.WithoutSessionTitle())
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}
		// Register the live agent so the scan's Lookup returns THIS
		// object rather than resuming a fresh one — the multi-session
		// daemon shape, where the session answering a chat message is
		// already in memory.
		if _, err := deps.Registry.RegisterOwned(attachadapter.New(ag), acUser); err != nil {
			t.Fatalf("RegisterOwned: %v", err)
		}

		if inFlight {
			turnDone := make(chan struct{})
			go func() {
				defer close(turnDone)
				for range ag.Run(context.Background(), "write me a long answer") { //nolint:revive // an empty body IS the drain
				}
			}()
			// Registered last, so LIFO runs it FIRST — ahead of
			// scanDeps' daemon-context join and openAC's handle close.
			// The turn is therefore fully unwound before the DB it is
			// writing to is torn down.
			t.Cleanup(func() { close(llm.release); <-turnDone })
			<-llm.entered // the turn is now generating
		}

		AutoContinueBootScan(deps, 10)
		return ag.DrainInbox()
	}

	t.Run("turn still generating gets no continuation note", func(t *testing.T) {
		t.Parallel()
		if msgs := scanWithTurn(t, true); len(msgs) != 0 {
			t.Errorf("inbox = %v, want empty — the session is mid-turn, not interrupted; a note here is the duplicate reply", msgs)
		}
	})

	t.Run("same tail with no turn running is still continued", func(t *testing.T) {
		t.Parallel()
		msgs := scanWithTurn(t, false)
		if len(msgs) != 1 || !strings.Contains(msgs[0], "previous turn did not complete") {
			t.Fatalf("inbox = %v, want the continuation note — a genuinely interrupted turn must still be found", msgs)
		}
	})
}

func TestAutoContinueStartupSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("interrupted tail queues note and records intent", func(t *testing.T) {
		t.Parallel()
		h := seedAC(t, acUserEvent("hello?", time.Now().Add(-5*time.Minute)))
		ag := acAgent(t, h) // triple = (core-agent, alice, sid-ac) via WithSession
		AutoContinueStartupSession(ctx, h, ag, time.Hour)
		msgs := ag.DrainInbox()
		if len(msgs) != 1 || !strings.Contains(msgs[0], "previous turn did not complete") {
			t.Fatalf("inbox = %v, want the continuation note", msgs)
		}
		boots, _ := h.RecentBoots(ctx, time.Now().Add(-time.Minute))
		if len(boots) != 1 || len(boots[0].Attempted) != 1 || boots[0].Attempted[0] != acSID {
			t.Errorf("boot log = %+v, want write-ahead intent [%s]", boots, acSID)
		}
	})
	t.Run("clean tail burns no attempt", func(t *testing.T) {
		t.Parallel()
		// This trigger fires EVERY boot — recording an attempt for a
		// healthy restart would exhaust the cumulative cap and block
		// a real interruption later.
		h := seedAC(t,
			acUserEvent("q", time.Now().Add(-10*time.Minute)),
			acModelEvent("answered", time.Now().Add(-9*time.Minute)))
		ag := acAgent(t, h)
		AutoContinueStartupSession(ctx, h, ag, time.Hour)
		if msgs := ag.DrainInbox(); len(msgs) != 0 {
			t.Errorf("inbox = %v, want empty for a completed tail", msgs)
		}
		boots, _ := h.RecentBoots(ctx, time.Now().Add(-time.Minute))
		if len(boots) != 0 {
			t.Errorf("boot log = %+v, want no record for a clean boot", boots)
		}
	})
	t.Run("cumulative cap blocks the fourth attempt", func(t *testing.T) {
		t.Parallel()
		h := seedAC(t, acUserEvent("hello?", time.Now()))
		for i := 0; i < 3; i++ {
			if _, err := h.RecordBoot(ctx, time.Now().Add(-time.Duration(15+10*i)*time.Minute), []string{acSID}); err != nil {
				t.Fatalf("RecordBoot: %v", err)
			}
		}
		ag := acAgent(t, h)
		AutoContinueStartupSession(ctx, h, ag, time.Hour)
		if msgs := ag.DrainInbox(); len(msgs) != 0 {
			t.Errorf("inbox = %v, want empty (cumulative cap reached)", msgs)
		}
	})
	t.Run("stale interruption burns no attempt", func(t *testing.T) {
		t.Parallel()
		h := seedAC(t, acUserEvent("hello?", time.Now().Add(-3*time.Hour)))
		ag := acAgent(t, h)
		AutoContinueStartupSession(ctx, h, ag, time.Hour)
		if msgs := ag.DrainInbox(); len(msgs) != 0 {
			t.Errorf("inbox = %v, want empty beyond freshness", msgs)
		}
		boots, _ := h.RecentBoots(ctx, time.Now().Add(-time.Minute))
		if len(boots) != 0 {
			t.Errorf("boot log = %+v, want no record — a stale skip must not charge the cumulative cap", boots)
		}
	})
	t.Run("breaker stands the startup trigger down", func(t *testing.T) {
		t.Parallel()
		h := seedAC(t, acUserEvent("hello?", time.Now()))
		for i := 0; i < 3; i++ {
			if _, err := h.RecordBoot(ctx, time.Now().Add(-time.Duration(i+1)*time.Minute), []string{"other-sid"}); err != nil {
				t.Fatalf("RecordBoot: %v", err)
			}
		}
		ag := acAgent(t, h)
		AutoContinueStartupSession(ctx, h, ag, time.Hour)
		if msgs := ag.DrainInbox(); len(msgs) != 0 {
			t.Errorf("inbox = %v, want empty while the breaker is tripped", msgs)
		}
		boots, _ := h.RecentBoots(ctx, time.Now().Add(-breakerWindow))
		if len(boots) != 3 {
			t.Errorf("boot log has %d records, want 3 — stand-down must not record", len(boots))
		}
	})
}

func TestMaybeAutoContinue_QueuesNoteForFreshInterruption(t *testing.T) {
	t.Parallel()
	h := seedAC(t,
		acModelEvent("earlier answer", time.Now().Add(-10*time.Minute)),
		acUserEvent("hello? anyone?", time.Now().Add(-5*time.Minute)),
	)
	ag := acAgent(t, h)
	maybeAutoContinue(acDeps(h, time.Hour), auth.Caller{Identity: acUser}, acSID, ag)

	msgs := ag.DrainInbox()
	if len(msgs) != 1 {
		t.Fatalf("inbox has %d messages, want 1 continuation note", len(msgs))
	}
	if !strings.Contains(msgs[0], "previous turn did not complete") {
		t.Errorf("inbox message = %q, want the continuation system note", msgs[0])
	}
	// The note must NOT assert an unverifiable cause (#615): no "daemon
	// restart" claim, even though this can fire from the in-lifetime
	// retry loop with zero restarts.
	if strings.Contains(msgs[0], "daemon restart") {
		t.Errorf("inbox message = %q, must not claim a daemon restart", msgs[0])
	}
	// The run lock must be released again — a held lease would block
	// autonomous resume and the next auto-continue attempt.
	lock, err := h.AcquireLock(context.Background(), "core-agent", acUser, acSID)
	if err != nil {
		t.Fatalf("run lock still held after maybeAutoContinue: %v", err)
	}
	lock.Release()
}

// #624 part (b): an operator who queued input (e.g. `stop`) while a turn
// was interrupted must drive the next turn on their own — auto-continue
// must NOT inject a competing "continue the task" note into the same
// batch. Fails on pre-change code, which injects the note regardless.
func TestMaybeAutoContinue_OperatorInputOutranksNote(t *testing.T) {
	t.Parallel()
	h := seedAC(t,
		acUserEvent("do it", time.Now().Add(-5*time.Minute)),
		acCallEvent("grep", time.Now().Add(-1*time.Minute)),
	)
	ag := acAgent(t, h)
	// Operator typed `stop` (queued into the inbox) before auto-continue
	// runs — mirrors the #624 UAT sequence (stop, then /interrupt).
	if err := ag.InjectAs("stop", auth.Caller{Identity: acUser}); err != nil {
		t.Fatalf("InjectAs stop: %v", err)
	}
	maybeAutoContinue(acDeps(h, time.Hour), auth.Caller{Identity: acUser}, acSID, ag)

	msgs := ag.DrainInbox()
	if len(msgs) != 1 {
		t.Fatalf("inbox has %d messages, want only the operator's stop (no continuation note)", len(msgs))
	}
	if msgs[0] != "stop" {
		t.Errorf("inbox[0] = %q, want the operator's %q", msgs[0], "stop")
	}
	for _, m := range msgs {
		if strings.Contains(m, "previous turn did not complete") {
			t.Errorf("a continuation note was injected alongside operator input: %q", m)
		}
	}
}

// #1040: auto-continue must not queue a continuation note into a
// session a guardrail is refusing turns for. Nothing can deliver it —
// both pre-flights refuse above drainInboxFull — so the note sits in a
// bounded, drop-oldest inbox, one per retry tick, evicting the
// operator's real messages to make room for our own.
//
// The halt here comes from DURABLE state with no turn ever having run,
// which is the shape that actually happens: a pod restarted while a
// session was halted reaches this pass through Registry.Lookup with the
// in-memory flags still false, because Agent.Run is the only thing that
// folds the persisted guardrail events back in. A guard that reads the
// flags without restoring first is blind on exactly the path it was
// written for.
//
// Fails on pre-fix code, which injects the note regardless.
func TestMaybeAutoContinue_StandsDownWhileAGuardrailIsTripped(t *testing.T) {
	t.Parallel()
	// The trip row lands last, the way a post-turn cost trip actually
	// does: it carries no Content, so the tail classifier walks past it
	// and still sees the interrupted call. The session is genuinely
	// continuable — the halt is the only reason not to.
	h := seedAC(t,
		acUserEvent("keep digging", time.Now().Add(-5*time.Minute)),
		acCallEvent("kubectl_get", time.Now().Add(-1*time.Minute)),
		attach.NewGuardrailTripEvent(attach.GuardrailCostCeiling,
			"per-session cost ceiling exceeded: session has cost $5.0000, limit $5.0000"),
	)

	// A ceiling must be configured for the restore to arm the halt:
	// durable state restores a trip, it does not enable a bound the
	// operator turned off. acAgent sets no ceiling, so this builds its
	// own agent.
	ag, err := agent.New(stubLLM{},
		agent.WithEventLog(h),
		agent.WithSession(acUser, acSID),
		agent.WithCostCeiling(agent.CostCeiling{MaxSessionUSD: 5}))
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	// Precondition, and the whole point of the test: nothing has run a
	// turn, so the in-memory flags are still clear. A guard that only
	// read them would sail straight past.
	if halted, _ := ag.GuardrailHalted(); halted {
		t.Fatalf("precondition: a freshly constructed agent has not folded durable state yet")
	}

	got := lockClassifyInject(context.Background(), AutoContinueConfig{EventLog: h, Freshness: time.Hour}, ag, "core-agent", acUser, acSID)

	if got != acSkippedGuardrailHalt {
		t.Errorf("outcome = %v, want acSkippedGuardrailHalt (%v)", got, acSkippedGuardrailHalt)
	}
	if msgs := ag.DrainInbox(); len(msgs) != 0 {
		t.Errorf("a halted session must get no continuation note; inbox = %q", msgs)
	}
	// The pass must have folded the durable halt in, not merely missed
	// it — that fold is what makes the stand-down reachable at all.
	if halted, _ := ag.GuardrailHalted(); !halted {
		t.Errorf("the pass must restore the durable halt")
	}
	// And it must not have parked the run lock on the way out.
	lock, err := h.AcquireLock(context.Background(), "core-agent", acUser, acSID)
	if err != nil {
		t.Fatalf("run lock still held after a stand-down: %v", err)
	}
	lock.Release()
}

// TestGuardrailHaltSkip_IsRefundable pins the accounting half. A
// stand-down injected nothing, so charging it would spend the session's
// hourly cap on ticks that did no work — and a session reset inside the
// freshness window would come back with auto-continue already dead.
func TestGuardrailHaltSkip_IsRefundable(t *testing.T) {
	t.Parallel()
	if !acSkippedGuardrailHalt.refundable() {
		t.Errorf("a guardrail stand-down must refund the write-ahead attempt charge")
	}
	if acSkippedGuardrailHalt.injected() {
		t.Errorf("a guardrail stand-down injected nothing")
	}
}

// #624 part (a): a tail interrupted mid read-only call gets a
// continuation note that does NOT nudge re-issuing it. Fails on
// pre-change code, whose note always says "re-issue interrupted tool
// calls".
func TestMaybeAutoContinue_ReadOnlyInterruptedCallSoftensNote(t *testing.T) {
	t.Parallel()
	h := seedAC(t,
		acUserEvent("search the config", time.Now().Add(-5*time.Minute)),
		acCallEvent("grep", time.Now().Add(-1*time.Minute)),
	)
	ag := acAgent(t, h)
	maybeAutoContinue(acDeps(h, time.Hour), auth.Caller{Identity: acUser}, acSID, ag)

	msgs := ag.DrainInbox()
	if len(msgs) != 1 {
		t.Fatalf("inbox has %d messages, want 1 continuation note", len(msgs))
	}
	if !strings.Contains(msgs[0], "previous turn did not complete") {
		t.Errorf("note missing loop-breaker marker: %q", msgs[0])
	}
	if strings.Contains(msgs[0], "re-issue interrupted tool calls") {
		t.Errorf("read-only interrupted call must not be nudged to re-issue: %q", msgs[0])
	}
}

func TestMaybeAutoContinue_SkipsCompletedAndStaleAndLocked(t *testing.T) {
	t.Parallel()
	t.Run("completed turn", func(t *testing.T) {
		t.Parallel()
		h := seedAC(t, acUserEvent("q", time.Now().Add(-2*time.Minute)), acModelEvent("done", time.Now().Add(-time.Minute)))
		ag := acAgent(t, h)
		maybeAutoContinue(acDeps(h, time.Hour), auth.Caller{Identity: acUser}, acSID, ag)
		if msgs := ag.DrainInbox(); len(msgs) != 0 {
			t.Errorf("inbox = %v, want empty for a completed tail", msgs)
		}
	})
	t.Run("stale interruption", func(t *testing.T) {
		t.Parallel()
		h := seedAC(t, acUserEvent("hello?", time.Now().Add(-3*time.Hour)))
		ag := acAgent(t, h)
		maybeAutoContinue(acDeps(h, time.Hour), auth.Caller{Identity: acUser}, acSID, ag)
		if msgs := ag.DrainInbox(); len(msgs) != 0 {
			t.Errorf("inbox = %v, want empty beyond the freshness window", msgs)
		}
	})
	t.Run("zero freshness disables the window", func(t *testing.T) {
		t.Parallel()
		h := seedAC(t, acUserEvent("hello?", time.Now().Add(-3*time.Hour)))
		ag := acAgent(t, h)
		maybeAutoContinue(acDeps(h, 0), auth.Caller{Identity: acUser}, acSID, ag)
		if msgs := ag.DrainInbox(); len(msgs) != 1 {
			t.Errorf("inbox = %v, want the note (freshness 0 = always continue)", msgs)
		}
	})
	t.Run("run lock held elsewhere", func(t *testing.T) {
		t.Parallel()
		h := seedAC(t, acUserEvent("hello?", time.Now()))
		lock, err := h.AcquireLock(context.Background(), "core-agent", acUser, acSID)
		if err != nil {
			t.Fatalf("AcquireLock: %v", err)
		}
		defer lock.Release()
		ag := acAgent(t, h)
		maybeAutoContinue(acDeps(h, time.Hour), auth.Caller{Identity: acUser}, acSID, ag)
		if msgs := ag.DrainInbox(); len(msgs) != 0 {
			t.Errorf("inbox = %v, want empty while another holder owns the session", msgs)
		}
	})
}

// acErrorEvent is a turn that ended with an in-band model error: an
// LLMResponse carrying an ErrorCode and no content, the shape ADK's
// converter produces for a candidate the provider refused or dropped.
func acErrorEvent(code string, ts time.Time) *session.Event {
	ev := session.NewEvent(context.Background(), "inv-err")
	ev.Author = "core_agent"
	ev.Timestamp = ts
	ev.LLMResponse = adkmodel.LLMResponse{ErrorCode: code}
	return ev
}

// #969, end to end through the real trigger: a session parked by a
// transient provider error gets a continuation note, and one parked by a
// safety block does not. Fails on pre-fix code, where every ErrorCode
// tail leaves the inbox empty and the session silent forever.
func TestMaybeAutoContinue_TransientModelErrorIsReDriven(t *testing.T) {
	t.Parallel()
	h := seedAC(t,
		acUserEvent("what is wrong with the payments deployment?", time.Now().Add(-5*time.Minute)),
		acErrorEvent("UNAVAILABLE", time.Now().Add(-1*time.Minute)),
	)
	ag := acAgent(t, h)
	maybeAutoContinue(acDeps(h, time.Hour), auth.Caller{Identity: acUser}, acSID, ag)

	msgs := ag.DrainInbox()
	if len(msgs) != 1 {
		t.Fatalf("inbox has %d messages, want 1 continuation note — a 503 must not park the session forever", len(msgs))
	}
	if !strings.Contains(msgs[0], "previous turn did not complete") {
		t.Errorf("inbox message = %q, want the continuation system note", msgs[0])
	}
}

func TestMaybeAutoContinue_TerminalModelErrorIsNotReDriven(t *testing.T) {
	t.Parallel()
	h := seedAC(t,
		acUserEvent("write me something the provider will refuse", time.Now().Add(-5*time.Minute)),
		acErrorEvent("SAFETY", time.Now().Add(-1*time.Minute)),
	)
	ag := acAgent(t, h)
	maybeAutoContinue(acDeps(h, time.Hour), auth.Caller{Identity: acUser}, acSID, ag)

	if msgs := ag.DrainInbox(); len(msgs) != 0 {
		t.Fatalf("inbox = %v, want empty — re-driving a safety block only re-triggers it", msgs)
	}
}

// The bound, through the real trigger: once the transient budget is
// spent, the session stops re-driving on its own rather than looping
// until the freshness window closes.
func TestMaybeAutoContinue_TransientBudgetStopsReDriving(t *testing.T) {
	t.Parallel()
	base := time.Now().Add(-30 * time.Minute)
	events := []*session.Event{acUserEvent("what is wrong with the cluster?", base)}
	for i := 0; i < 3; i++ {
		events = append(events,
			acUserEvent(agent.AutoContinueNote(base), base.Add(time.Duration(2*i+1)*time.Minute)),
			acErrorEvent("UNAVAILABLE", base.Add(time.Duration(2*i+2)*time.Minute)),
		)
	}
	h := seedAC(t, events...)
	ag := acAgent(t, h)
	maybeAutoContinue(acDeps(h, time.Hour), auth.Caller{Identity: acUser}, acSID, ag)

	if msgs := ag.DrainInbox(); len(msgs) != 0 {
		t.Fatalf("inbox = %v, want empty — the transient re-drive budget is not bounding anything", msgs)
	}
}

// seedACAt is seedAC against a caller-chosen database path, so a test
// can open a SECOND handle on the same file — two daemons sharing one
// session DB, which is the whole subject of #977.
func seedACAt(t *testing.T, path string, events ...*session.Event) *eventlog.Handle {
	t.Helper()
	ctx := context.Background()
	h := openACAt(t, path)
	if _, err := h.Service.Create(ctx, &session.CreateRequest{AppName: "core-agent", UserID: acUser, SessionID: acSID}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	resp, err := h.Service.Get(ctx, &session.GetRequest{AppName: "core-agent", UserID: acUser, SessionID: acSID})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	for _, ev := range events {
		if err := h.Service.AppendEvent(ctx, resp.Session, ev); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
	}
	return h
}

// openACAt attaches a handle to a session DB at a known path, the way a
// peer daemon does.
func openACAt(t *testing.T, path string) *eventlog.Handle {
	t.Helper()
	h, err := eventlog.Open(context.Background(), sqlite.Open(path))
	if err != nil {
		t.Fatalf("eventlog.Open(%s): %v", path, err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// peerAgent is a second daemon's agent object for the same session.
func peerAgent(t *testing.T, h *eventlog.Handle) *agent.Agent {
	t.Helper()
	ag, err := agent.New(stubLLM{}, agent.WithEventLog(h), agent.WithSession(acUser, acSID))
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	return ag
}

// TestTwoDaemonsOnOneDBContinueAnInterruptionOnce is #977.
//
// No concurrency, and that is a finding rather than a shortcut: the bug
// is not a race. agent_run_lock is released before the continuation turn
// runs, and the turn runs asynchronously in the wake loop, so the second
// daemon's pass — a whole tick later — acquires the lock with no
// contention at all, reads a tail that still looks interrupted because
// the first daemon's turn has committed nothing yet, and injects a
// second continuation. Two sequential calls reproduce it every time.
//
// Fails on pre-fix code: both inboxes get the note.
func TestTwoDaemonsOnOneDBContinueAnInterruptionOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shared.db")

	ha := seedACAt(t, path, acUserEvent("what is wrong with the cluster?", time.Now().Add(-5*time.Minute)))
	hb := openACAt(t, path)
	agA, agB := peerAgent(t, ha), peerAgent(t, hb)

	if got := lockClassifyInject(ctx, AutoContinueConfig{EventLog: ha, Freshness: time.Hour}, agA, "core-agent", acUser, acSID); got != acInjected {
		t.Fatalf("daemon A outcome = %v, want acInjected (%v) — the fixture is not interrupted", got, acInjected)
	}
	// Daemon A's lock is long since released and its turn has committed
	// nothing: from the database, the tail is exactly what A saw.
	if got := lockClassifyInject(ctx, AutoContinueConfig{EventLog: hb, Freshness: time.Hour}, agB, "core-agent", acUser, acSID); got != acSkippedClaimed {
		t.Errorf("daemon B outcome = %v, want acSkippedClaimed (%v)", got, acSkippedClaimed)
	}

	if msgs := agA.DrainInbox(); len(msgs) != 1 {
		t.Errorf("daemon A inbox = %v, want the one continuation note", msgs)
	}
	if msgs := agB.DrainInbox(); len(msgs) != 0 {
		t.Errorf("daemon B inbox = %v, want empty — that is the duplicated continuation turn", msgs)
	}
}

// The claim is about one interruption, not about the session. A session
// that goes quiet AGAIN after a continuation has run must be continued
// again, or the first claim silently disables auto-continue for that
// session for the rest of its life.
func TestAClaimedSessionIsStillContinuedOnItsNextInterruption(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := time.Now().Add(-10 * time.Minute)

	h := seedACAt(t, filepath.Join(t.TempDir(), "shared.db"), acUserEvent("first question", base))
	ag := acAgent(t, h)
	if got := lockClassifyInject(ctx, AutoContinueConfig{EventLog: h, Freshness: time.Hour}, ag, "core-agent", acUser, acSID); got != acInjected {
		t.Fatalf("first pass = %v, want acInjected", got)
	}
	ag.DrainInbox()

	// The continuation ran and answered, the operator asked again, and
	// that turn was interrupted too. A later tail, so a later instant.
	resp, err := h.Service.Get(ctx, &session.GetRequest{AppName: "core-agent", UserID: acUser, SessionID: acSID})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	for _, ev := range []*session.Event{
		acModelEvent("here is the answer", base.Add(time.Minute)),
		acUserEvent("and what about the other namespace?", base.Add(2*time.Minute)),
	} {
		if err := h.Service.AppendEvent(ctx, resp.Session, ev); err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
	}

	if got := lockClassifyInject(ctx, AutoContinueConfig{EventLog: h, Freshness: time.Hour}, ag, "core-agent", acUser, acSID); got != acInjected {
		t.Errorf("second interruption = %v, want acInjected — the claim keyed on the session, not the interruption", got)
	}
	if msgs := ag.DrainInbox(); len(msgs) != 1 {
		t.Errorf("inbox = %v, want the second continuation note", msgs)
	}
}

// A failed inject hands the claim back. Otherwise one transient inject
// failure strands the session until it is interrupted again — and the
// retry driver, whose entire job is to recover exactly this, would find
// the interruption permanently claimed by the attempt that failed.
func TestAFailedInjectHandsTheClaimBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shared.db")

	h := seedACAt(t, path, acUserEvent("what is wrong with the cluster?", time.Now().Add(-5*time.Minute)))
	ag := acAgent(t, h)

	// A closed inbox is how InjectAs fails on a session that is shutting
	// down, and it is the only inject failure this path has.
	ag.CloseInbox()
	if got := lockClassifyInject(ctx, AutoContinueConfig{EventLog: h, Freshness: time.Hour}, ag, "core-agent", acUser, acSID); got != acSkippedInjectErr {
		t.Fatalf("outcome = %v, want acSkippedInjectErr (%v)", got, acSkippedInjectErr)
	}

	hb := openACAt(t, path)
	agB := peerAgent(t, hb)
	if got := lockClassifyInject(ctx, AutoContinueConfig{EventLog: hb, Freshness: time.Hour}, agB, "core-agent", acUser, acSID); got != acInjected {
		t.Errorf("after a failed inject = %v, want acInjected — the claim was never handed back", got)
	}
	if msgs := agB.DrainInbox(); len(msgs) != 1 {
		t.Errorf("inbox = %v, want the continuation note", msgs)
	}
}

// A stand-down must NOT claim. The in-process guards — #796
// turn-in-flight, #624 queued operator input, an operator pause — are
// facts about THIS daemon that a peer neither sees nor shares, so
// claiming on the way past would let one daemon's local state suppress
// a continuation a peer is perfectly able to run.
func TestAStandDownDoesNotClaimTheInterruption(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shared.db")

	h := seedACAt(t, path, acUserEvent("what is wrong with the cluster?", time.Now().Add(-5*time.Minute)))
	ag := acAgent(t, h)
	ag.Pause("operator parked this daemon")
	if got := lockClassifyInject(ctx, AutoContinueConfig{EventLog: h, Freshness: time.Hour}, ag, "core-agent", acUser, acSID); got != acSkippedPaused {
		t.Fatalf("outcome = %v, want acSkippedPaused (%v)", got, acSkippedPaused)
	}

	hb := openACAt(t, path)
	agB := peerAgent(t, hb)
	if got := lockClassifyInject(ctx, AutoContinueConfig{EventLog: hb, Freshness: time.Hour}, agB, "core-agent", acUser, acSID); got != acInjected {
		t.Errorf("peer daemon = %v, want acInjected — one daemon's local pause claimed the interruption", got)
	}
}

// TestClaimedSkip_IsRefundable pins the accounting half, for the #575
// reason the run-lock skip refunds: the loser made no attempt and the
// winner is handling it, so charging the loser spends the shared
// per-session cap on daemons that never got a fair shot. A claim ERROR
// stays charged, because a persistent one is a crash-loop vector that
// only the cap can bound.
func TestClaimedSkip_IsRefundable(t *testing.T) {
	t.Parallel()
	if !acSkippedClaimed.refundable() {
		t.Error("acSkippedClaimed must refund the write-ahead attempt charge")
	}
	if acSkippedClaimErr.refundable() {
		t.Error("acSkippedClaimErr must stay charged")
	}
	if acSkippedClaimed.injected() || acSkippedClaimErr.injected() {
		t.Error("a claim skip queued no continuation and must not count as one")
	}
}

func TestAutoContinue_SkipsAmbiguousMutatingEffectUntilAcked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Now().UTC()
	h := seedAC(t,
		acUserEvent("deploy service", now.Add(-5*time.Minute)),
		acCallEvent("bash", now.Add(-1*time.Minute)),
	)
	ag := acAgent(t, h)

	if !acSkippedAmbiguousEffect.refundable() {
		t.Fatal("acSkippedAmbiguousEffect must be refundable")
	}
	if got := lockClassifyInject(ctx, AutoContinueConfig{EventLog: h, Freshness: time.Hour}, ag, "core-agent", acUser, acSID); got != acSkippedAmbiguousEffect {
		t.Fatalf("outcome before AckEffects = %v, want acSkippedAmbiguousEffect (%v)", got, acSkippedAmbiguousEffect)
	}
	if msgs := ag.DrainInbox(); len(msgs) != 0 {
		t.Fatalf("inbox before AckEffects = %v, want empty", msgs)
	}

	// Startup pass must also refund the write-ahead attempt charge when blocked by ambiguous effects.
	AutoContinueStartupSession(ctx, h, ag, time.Hour)
	boots, err := h.RecentBoots(ctx, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("RecentBoots: %v", err)
	}
	if got := countAttempted(boots, acSID); got != 0 {
		t.Fatalf("charged attempts before AckEffects = %d, want 0 (refunded)", got)
	}

	// Once operator acknowledges the ambiguous effect, auto-continue unblocks.
	if _, err := h.AckEffects(ctx, "core-agent", acUser, acSID, "operator", "verified safe"); err != nil {
		t.Fatalf("AckEffects: %v", err)
	}
	AutoContinueStartupSession(ctx, h, ag, time.Hour)
	if msgs := ag.DrainInbox(); len(msgs) != 1 {
		t.Fatalf("inbox after AckEffects = %v, want 1 continuation note", msgs)
	}
}

func TestAutoContinue_StopsOnLeaseLost(t *testing.T) {
	t.Parallel()
	h := openAC(t)
	seedACSession(t, h, "sid-lease", acUserEvent("hello?", time.Now().Add(-time.Minute)))
	deps := scanDeps(t, h)
	putACLRow(t, deps.ACLStore, "sid-lease")

	leaseLost := make(chan struct{})
	close(leaseLost)
	deps.LeaseLost = leaseLost

	AutoContinueBootScan(deps, 10)
	boots, err := h.RecentBoots(context.Background(), time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("RecentBoots: %v", err)
	}
	if len(boots) != 0 {
		t.Errorf("AutoContinueBootScan ran after LeaseLost: boots = %+v, want empty", boots)
	}

	retryLeaseLost := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		AutoContinueRetryLoop(context.Background(), 5*time.Millisecond, func() {}, retryLeaseLost)
	}()
	close(retryLeaseLost)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("AutoContinueRetryLoop did not exit when LeaseLost closed")
	}
}

func TestAutoContinue_AmbiguousMutatingBeyondTailWindowAndNoBreakerInflation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Now().UTC()

	events := make([]*session.Event, 0, autoContinueScanWindow+10)
	events = append(events,
		acUserEvent("start deployment", now.Add(-30*time.Minute)),
		acCallEvent("bash", now.Add(-29*time.Minute)),
	)
	for i := range autoContinueScanWindow + 5 {
		ts := now.Add(-28*time.Minute + time.Duration(i)*time.Second)
		events = append(events, acUserEvent("follow-up", ts))
	}
	h := seedAC(t, events...)
	ag := acAgent(t, h)

	if got := lockClassifyInject(ctx, AutoContinueConfig{EventLog: h, Freshness: time.Hour}, ag, "core-agent", acUser, acSID); got != acSkippedAmbiguousEffect {
		t.Fatalf("outcome with dangling mutating call beyond tail window = %v, want acSkippedAmbiguousEffect", got)
	}

	// Repeated startup passes while blocked on ambiguous effects must not record
	// attempted boots that trip the fleet crash-loop breaker.
	for range breakerBootThreshold + 1 {
		AutoContinueStartupSession(ctx, h, ag, time.Hour)
	}
	guards, err := loadAttemptGuards(ctx, h)
	if err != nil {
		t.Fatalf("loadAttemptGuards: %v", err)
	}
	if guards.breakerTripped() {
		t.Errorf("breakerTripped() = true (bootsWithAttempts=%d); ambiguous-effect stand-downs must not inflate the boot breaker", guards.bootsWithAttempts)
	}
}

// #1300: a turn cut in flight by a turn-scoped watchdog signal (plan-churn or
// no-op-streak) leaves the session unhalted for the next operator prompt, but
// auto-continue must stand down — both in-process and after a restart — rather
// than re-driving the session back into the same revise loop.
func TestAutoContinue_StandsDownAfterWatchdogTurnCutAcrossRestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Now().UTC()

	tripEv := attach.NewGuardrailTurnTripEvent(
		attach.GuardrailWatchdog,
		"watchdog cut the turn (plan-churn): record_plan updated the same artifact 12 times in a row",
		true,
	)
	tripEv.Timestamp = now.Add(-30 * time.Second)
	errEv := attach.NewTurnErrorEvent(
		attach.TurnError{Kind: attach.TurnErrorCanceled, Message: "turn canceled"},
		"p-1300",
		attach.TurnErrorWatchdog,
	)
	errEv.Timestamp = now.Add(-29 * time.Second)

	h := seedAC(t,
		acUserEvent("fix the bug", now.Add(-5*time.Minute)),
		acCallEvent("record_plan", now.Add(-time.Minute)),
		tripEv,
		errEv,
	)

	// Fresh agent simulating a post-restart daemon with zero in-memory
	// watchdogTurnCutStreak and no queued feedback.
	restarted := acAgent(t, h)
	if halted, reason := restarted.GuardrailHalted(); halted {
		t.Fatalf("precondition: turn-scoped cut must not restore as a session halt (%q)", reason)
	}

	// Lazy-resume path (maybeAutoContinue) must stand down without injecting.
	if got := lockClassifyInject(ctx, AutoContinueConfig{EventLog: h, Freshness: time.Hour}, restarted, "core-agent", acUser, acSID); got != acSkippedNotInterrupted {
		t.Fatalf("lockClassifyInject after watchdog turn cut = %v, want acSkippedNotInterrupted", got)
	}
	if msgs := restarted.DrainInbox(); len(msgs) != 0 {
		t.Fatalf("auto-continue injected %v after a watchdog turn cut, want empty inbox", msgs)
	}

	// Startup-session path must also stand down without burning boot-log attempts.
	AutoContinueStartupSession(ctx, h, restarted, time.Hour)
	if msgs := restarted.DrainInbox(); len(msgs) != 0 {
		t.Fatalf("AutoContinueStartupSession injected %v after a watchdog turn cut, want empty inbox", msgs)
	}

	// Boot-scan path must not even resume or enqueue the watchdog-cut session,
	// nor burn an attempt in the boot log.
	deps := scanDeps(t, h)
	putACLRow(t, deps.ACLStore, acSID)
	AutoContinueBootScan(deps, 10)
	boots, err := h.RecentBoots(ctx, time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("RecentBoots: %v", err)
	}
	for _, b := range boots {
		if len(b.Attempted) != 0 {
			t.Fatalf("AutoContinueBootScan attempted %v after a watchdog turn cut, want none", b.Attempted)
		}
	}
}
