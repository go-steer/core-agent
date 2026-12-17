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
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/attach"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/models/mock"
	"github.com/go-steer/core-agent/v3/pkg/runner"
)

type promptIDSSEFrame struct {
	Event string
	Data  string
}

func newPromptIDEchoLLM(t *testing.T) adkmodel.LLM {
	t.Helper()
	m, err := mock.NewEcho().Model(context.Background(), "echo")
	if err != nil {
		t.Fatalf("mock echo model: %v", err)
	}
	return m
}

func startPromptIDFixture(t *testing.T, sid string, llm adkmodel.LLM) (base string, a *agent.Agent, frames <-chan promptIDSSEFrame) {
	t.Helper()
	ctx := context.Background()
	h, err := eventlog.Open(ctx, sqlite.Open(filepath.Join(t.TempDir(), sid+".db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	a, err = agent.New(llm, agent.WithEventLog(h), agent.WithSession("u-943", sid))
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	if _, err := h.Service.Create(ctx, &session.CreateRequest{
		AppName: a.AppName(), UserID: "u-943", SessionID: sid,
	}); err != nil {
		t.Fatalf("session Create: %v", err)
	}

	reg := attach.NewSessionRegistry()
	if _, err := reg.Register(New(a)); err != nil {
		t.Fatalf("Register: %v", err)
	}
	srvCtx, srvCancel := context.WithCancel(context.Background())
	srv, err := attach.NewServer(attach.Options{
		Registry:  reg,
		Addr:      "127.0.0.1:0",
		DaemonCtx: srvCtx,
	})
	if err != nil {
		srvCancel()
		t.Fatalf("NewServer: %v", err)
	}
	go func() { _ = srv.ListenAndServe() }()
	t.Cleanup(func() {
		srvCancel()
		_ = srv.Close()
	})

	for deadline := time.Now().Add(2 * time.Second); base == "" && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if addr := srv.Addr(); addr != "" {
			base = "http://" + addr
		}
	}
	if base == "" {
		t.Fatal("attach listener never bound")
	}

	sseCtx, sseCancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(sseCtx, http.MethodGet, base+"/sessions/"+sid+"/events", nil)
	if err != nil {
		sseCancel()
		t.Fatalf("NewRequest: %v", err)
	}
	sseClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := sseClient.Do(req)
	if err != nil {
		sseCancel()
		t.Fatalf("subscribe /events: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		sseCancel()
		t.Fatalf("subscribe status %d: %s", resp.StatusCode, body)
	}

	ch := make(chan promptIDSSEFrame, 64)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(ch)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		var cur promptIDSSEFrame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				cur.Event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				cur.Data = strings.TrimPrefix(line, "data: ")
			case line == "":
				if cur.Event != "" || cur.Data != "" {
					select {
					case ch <- cur:
					case <-sseCtx.Done():
						return
					}
					cur = promptIDSSEFrame{}
				}
			}
		}
	}()
	t.Cleanup(func() {
		sseCancel()
		_ = resp.Body.Close()
		<-readerDone
	})

	// Wait for capabilities + status-update so the broadcaster has wired
	// SetOperatorEventEmitter onto the agent before any POST /inject lands.
	var sawCaps, sawStatus bool
	deadline := time.After(5 * time.Second)
	for !sawCaps || !sawStatus {
		select {
		case f, ok := <-ch:
			if !ok {
				t.Fatal("SSE stream closed before boot frames arrived")
			}
			switch f.Event {
			case attach.EventCapabilities:
				sawCaps = true
			case attach.EventStatusUpdate:
				sawStatus = true
			}
		case <-deadline:
			t.Fatalf("timeout waiting for boot frames (caps=%v status=%v)", sawCaps, sawStatus)
		}
	}
	return base, a, ch
}

func startTestWakeLoop(t *testing.T, a *agent.Agent) {
	t.Helper()
	loopCtx, loopCancel := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		runner.WakeLoop(loopCtx, a, runner.WakeLoopOptions{
			FailureBackoff: -1,
			OnTurnError:    func(error) {},
		})
	}()
	t.Cleanup(func() {
		loopCancel()
		<-loopDone
	})
}

func postJSONForTest[T any](t *testing.T, url, body string) T {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST %s: status %d: %s", url, resp.StatusCode, raw)
	}
	var out T
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode response from %s: %v", url, err)
	}
	return out
}

func awaitTurnCompleteSSE(t *testing.T, frames <-chan promptIDSSEFrame) (queued, dequeued []string, done attach.TurnComplete) {
	t.Helper()
	var got *attach.TurnComplete
	deadline := time.After(10 * time.Second)
	for got == nil {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatal("SSE stream closed before turn-complete")
			}
			switch f.Event {
			case attach.EventInbox:
				var ev attach.InboxEvent
				if err := json.Unmarshal([]byte(f.Data), &ev); err != nil {
					t.Fatalf("decode inbox frame: %v", err)
				}
				switch ev.State {
				case attach.InboxStateQueued:
					queued = append(queued, ev.PromptID)
				case attach.InboxStateDequeued:
					dequeued = append(dequeued, ev.PromptID)
				}
			case attach.EventTurnComplete:
				var tc attach.TurnComplete
				if err := json.Unmarshal([]byte(f.Data), &tc); err != nil {
					t.Fatalf("decode turn-complete frame: %v", err)
				}
				got = &tc
			}
		case <-deadline:
			t.Fatalf("timeout waiting for turn-complete (queued=%v dequeued=%v)", queued, dequeued)
		}
	}
	return queued, dequeued, *got
}

// #943 end-to-end through the real HTTP attach server, Adapter, WakeLoop,
// and SSE /events stream: POST /inject's prompt_id matches inbox/queued,
// inbox/dequeued, and turn-complete.
func TestInject_PromptIDCorrelatesToTurnCompleteOverSSE(t *testing.T) {
	t.Parallel()
	base, a, frames := startPromptIDFixture(t, "s-943-ok", newPromptIDEchoLLM(t))
	startTestWakeLoop(t, a)

	injectResp := postJSONForTest[attach.InjectResponse](t, base+"/sessions/s-943-ok/inject", `{"message":"ping"}`)
	if injectResp.PromptID == "" {
		t.Fatal("POST /inject returned empty prompt_id")
	}

	queued, dequeued, done := awaitTurnCompleteSSE(t, frames)
	if !slices.Equal(queued, []string{injectResp.PromptID}) {
		t.Errorf("inbox/queued prompt_ids = %v, want [%q]", queued, injectResp.PromptID)
	}
	if !slices.Equal(dequeued, []string{injectResp.PromptID}) {
		t.Errorf("inbox/dequeued prompt_ids = %v, want [%q]", dequeued, injectResp.PromptID)
	}
	if done.PromptID != injectResp.PromptID {
		t.Errorf("turn-complete.prompt_id = %q, want %q (from POST /inject)", done.PromptID, injectResp.PromptID)
	}
}

// POST /wake with a prompt is an inject and must correlate end-to-end
// through inbox/queued, inbox/dequeued, and turn-complete (#943).
func TestWakeWithPrompt_PromptIDCorrelatesToTurnCompleteOverSSE(t *testing.T) {
	t.Parallel()
	base, a, frames := startPromptIDFixture(t, "s-943-wake", newPromptIDEchoLLM(t))
	startTestWakeLoop(t, a)

	wakeResp := postJSONForTest[attach.WakeResponse](t, base+"/sessions/s-943-wake/wake", `{"prompt":"rescan now"}`)
	if wakeResp.PromptID == "" {
		t.Fatal("POST /wake returned empty prompt_id")
	}

	queued, dequeued, done := awaitTurnCompleteSSE(t, frames)
	if !slices.Equal(queued, []string{wakeResp.PromptID}) {
		t.Errorf("inbox/queued prompt_ids = %v, want [%q]", queued, wakeResp.PromptID)
	}
	if !slices.Equal(dequeued, []string{wakeResp.PromptID}) {
		t.Errorf("inbox/dequeued prompt_ids = %v, want [%q]", dequeued, wakeResp.PromptID)
	}
	if done.PromptID != wakeResp.PromptID {
		t.Errorf("turn-complete.prompt_id = %q, want %q (from POST /wake)", done.PromptID, wakeResp.PromptID)
	}
}

// On a failing turn over SSE, the durable turn-error eventlog row streamed
// ahead of the typed turn-error frame must carry the injected prompt_id
// and link to turn-error via event_id (#943, #1258).
func TestInject_PromptIDCorrelatesToTurnErrorOverSSE(t *testing.T) {
	t.Parallel()
	llm := &erroringLLM{err: errors.New("Error 429, RESOURCE_EXHAUSTED: quota exceeded")}
	base, a, frames := startPromptIDFixture(t, "s-943-err", llm)
	startTestWakeLoop(t, a)

	injectResp := postJSONForTest[attach.InjectResponse](t, base+"/sessions/s-943-err/inject", `{"message":"fail me"}`)
	if injectResp.PromptID == "" {
		t.Fatal("POST /inject returned empty prompt_id")
	}

	var queued, dequeued []string
	var durableRow *session.Event
	var typedErr *attach.TurnError
	deadline := time.After(10 * time.Second)
	for typedErr == nil {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatal("SSE stream closed before turn-error")
			}
			switch f.Event {
			case attach.EventInbox:
				var ev attach.InboxEvent
				if err := json.Unmarshal([]byte(f.Data), &ev); err != nil {
					t.Fatalf("decode inbox frame: %v", err)
				}
				switch ev.State {
				case attach.InboxStateQueued:
					queued = append(queued, ev.PromptID)
				case attach.InboxStateDequeued:
					dequeued = append(dequeued, ev.PromptID)
				}
			case attach.EventAgent:
				var fr struct {
					Event *session.Event `json:"event"`
				}
				if err := json.Unmarshal([]byte(f.Data), &fr); err != nil {
					t.Fatalf("decode agent frame: %v", err)
				}
				if _, _, ok := attach.TurnErrorRow(fr.Event); ok {
					durableRow = fr.Event
				}
			case attach.EventTurnError:
				var te attach.TurnError
				if err := json.Unmarshal([]byte(f.Data), &te); err != nil {
					t.Fatalf("decode turn-error frame: %v", err)
				}
				typedErr = &te
			}
		case <-deadline:
			t.Fatalf("timeout waiting for turn-error (queued=%v dequeued=%v durableRow=%v)", queued, dequeued, durableRow != nil)
		}
	}

	if !slices.Equal(queued, []string{injectResp.PromptID}) {
		t.Errorf("inbox/queued prompt_ids = %v, want [%q]", queued, injectResp.PromptID)
	}
	if !slices.Equal(dequeued, []string{injectResp.PromptID}) {
		t.Errorf("inbox/dequeued prompt_ids = %v, want [%q]", dequeued, injectResp.PromptID)
	}
	if typedErr.Kind != attach.TurnErrorRateLimited {
		t.Errorf("turn-error.kind = %q, want %q", typedErr.Kind, attach.TurnErrorRateLimited)
	}
	if durableRow == nil {
		t.Fatal("durable turn-error agent frame did not arrive ahead of typed turn-error")
	}
	if typedErr.EventID != durableRow.ID {
		t.Errorf("turn-error.event_id = %q, want durable row id %q", typedErr.EventID, durableRow.ID)
	}
	if got, _ := durableRow.CustomMetadata["prompt_id"].(string); got != injectResp.PromptID {
		t.Errorf("durable turn-error row prompt_id = %q, want %q (from POST /inject)", got, injectResp.PromptID)
	}
}

// Coalesced POST /inject batch with a trailing deferred message: all three
// ids appear on inbox/queued and inbox/dequeued, and turn-complete names
// the last waking inject rather than the trailing deferred context (#943).
func TestInject_CoalescedBatchSelectsLastWakingPromptIDOverSSE(t *testing.T) {
	t.Parallel()
	base, a, frames := startPromptIDFixture(t, "s-943-coalesce", newPromptIDEchoLLM(t))

	r1 := postJSONForTest[attach.InjectResponse](t, base+"/sessions/s-943-coalesce/inject", `{"message":"ask 1"}`)
	r2 := postJSONForTest[attach.InjectResponse](t, base+"/sessions/s-943-coalesce/inject", `{"message":"ask 2"}`)
	r3 := postJSONForTest[attach.InjectResponse](t, base+"/sessions/s-943-coalesce/inject", `{"message":"fyi","wake":false}`)

	runCtx, runCancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	var runErr error
	go func() {
		defer close(runDone)
		for _, err := range a.Run(runCtx, "") {
			if err != nil {
				runErr = err
			}
		}
	}()
	t.Cleanup(func() {
		runCancel()
		<-runDone
	})

	queued, dequeued, done := awaitTurnCompleteSSE(t, frames)
	<-runDone
	if runErr != nil {
		t.Fatalf("Run: %v", runErr)
	}

	wantAll := []string{r1.PromptID, r2.PromptID, r3.PromptID}
	if !slices.Equal(queued, wantAll) {
		t.Errorf("inbox/queued prompt_ids = %v, want %v", queued, wantAll)
	}
	if !slices.Equal(dequeued, wantAll) {
		t.Errorf("inbox/dequeued prompt_ids = %v, want %v", dequeued, wantAll)
	}
	if done.PromptID != r2.PromptID {
		t.Errorf("turn-complete.prompt_id = %q, want %q (last waking inject, not trailing deferred %q)",
			done.PromptID, r2.PromptID, r3.PromptID)
	}
}
