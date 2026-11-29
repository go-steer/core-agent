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

package effects

import (
	"context"
	"errors"
	"iter"
	"sync"
	"testing"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"
)

func TestMemoryIntentStore_LifecycleAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoryIntentStore()

	now := time.Now().UTC()
	if err := store.RecordSubRunIntents(ctx, "sess-1", "worker", []DanglingIntent{
		{CallID: "c1", ToolName: "write_file", Timestamp: now},
		{CallID: "c2", ToolName: "bash", Timestamp: now},
	}); err != nil {
		t.Fatalf("RecordSubRunIntents: %v", err)
	}
	if err := store.RecordSubRunIntents(ctx, "sess-2", "other", []DanglingIntent{
		{CallID: "c3", ToolName: "bash", Timestamp: now},
	}); err != nil {
		t.Fatalf("RecordSubRunIntents sess-2: %v", err)
	}

	got1 := store.Dangling(ctx, "sess-1")
	if len(got1) != 2 {
		t.Fatalf("Dangling(sess-1) = %+v, want 2 intents", got1)
	}

	if err := store.CompleteSubRunIntents(ctx, "sess-1", []string{"c1"}); err != nil {
		t.Fatalf("CompleteSubRunIntents: %v", err)
	}
	got1 = store.Dangling(ctx, "sess-1")
	if len(got1) != 1 || got1[0].CallID != "c2" {
		t.Fatalf("Dangling after complete = %+v, want [c2]", got1)
	}

	store.ClearSession("sess-1")
	got1 = store.Dangling(ctx, "sess-1")
	if len(got1) != 0 {
		t.Fatalf("Dangling after ClearSession = %+v, want empty", got1)
	}

	// Verify concurrent recording/completing/reading is race-free under -race.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			callID := "conc-" + string(rune('a'+id))
			_ = store.RecordSubRunIntents(ctx, "sess-conc", "w", []DanglingIntent{{CallID: callID, ToolName: "write_file"}})
			_ = store.Dangling(ctx, "sess-conc")
			_ = store.CompleteSubRunIntents(ctx, "sess-conc", []string{callID})
		}(i)
	}
	wg.Wait()
}

func TestSubRunRecorder_ObserveClearsParkedConfirmations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoryIntentStore()
	rec, err := NewSubRunRecorder(SubRunRecorderConfig{
		Store:      store,
		SessionID:  "parent-1",
		Specialist: "worker",
		Predicate:  NewPredicate(nil),
	})
	if err != nil {
		t.Fatalf("NewSubRunRecorder: %v", err)
	}

	// 1. Child emits a mutating function call.
	callEv := session.NewEvent(ctx, "inv-1")
	callEv.Content = &genai.Content{
		Role: genai.RoleModel,
		Parts: []*genai.Part{{
			FunctionCall: &genai.FunctionCall{
				ID:   "child-c1",
				Name: "write_file",
				Args: map[string]any{"path": "/tmp/a"},
			},
		}},
	}
	rec.Observe(callEv)
	dangling := store.Dangling(ctx, "parent-1")
	if len(dangling) != 1 {
		t.Fatalf("expected 1 in-flight intent after FunctionCall, got %+v", dangling)
	}

	// 2. Approval plugin parks the call via RequestedToolConfirmations (unexecuted).
	parkEv := session.NewEvent(ctx, "inv-1")
	parkEv.Actions.RequestedToolConfirmations = map[string]toolconfirmation.ToolConfirmation{
		"child-c1": {Hint: "Approve write_file"},
	}
	rec.Observe(parkEv)

	dangling = store.Dangling(ctx, "parent-1")
	if len(dangling) != 0 {
		t.Fatalf("parked confirmation should clear dangling intent, got %+v", dangling)
	}
}

func TestSubRunRecorder_ObserveResumeMessageReRecordsApprovedIntent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := session.InMemoryService()
	childResp, err := svc.Create(ctx, &session.CreateRequest{
		AppName:   "test-app",
		UserID:    "alice",
		SessionID: "parent-1:sub:worker:call-1",
	})
	if err != nil {
		t.Fatalf("Create child session: %v", err)
	}
	confEv := session.NewEvent(ctx, "inv-1")
	confEv.LongRunningToolIDs = []string{"conf-1"}
	confEv.Content = &genai.Content{
		Role: genai.RoleModel,
		Parts: []*genai.Part{{
			FunctionCall: &genai.FunctionCall{
				ID:   "conf-1",
				Name: toolconfirmation.FunctionCallName,
				Args: map[string]any{
					"originalFunctionCall": map[string]any{
						"id":   "child-c1",
						"name": "write_file",
						"args": map[string]any{"path": "/tmp/a"},
					},
				},
			},
		}},
	}
	if err := svc.AppendEvent(ctx, childResp.Session, confEv); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	store := NewMemoryIntentStore()
	rec, err := NewSubRunRecorder(SubRunRecorderConfig{
		Store:          store,
		SessionID:      "parent-1",
		Specialist:     "worker",
		Predicate:      NewPredicate(nil),
		SessionService: svc,
		AppName:        "test-app",
	})
	if err != nil {
		t.Fatalf("NewSubRunRecorder: %v", err)
	}

	resumeMsg := &genai.Content{
		Role: genai.RoleUser,
		Parts: []*genai.Part{{
			FunctionResponse: &genai.FunctionResponse{
				ID:   "conf-1",
				Name: toolconfirmation.FunctionCallName,
				Response: map[string]any{
					"confirmed": true,
					"payload":   map[string]any{"verdict": "approve", "scope": "once"},
				},
			},
		}},
	}
	if err := rec.ObserveResumeMessage(ctx, "alice", "parent-1:sub:worker:call-1", resumeMsg); err != nil {
		t.Fatalf("ObserveResumeMessage: %v", err)
	}
	dangling := store.Dangling(ctx, "parent-1")
	if len(dangling) != 1 || dangling[0].CallID != "child-c1" || dangling[0].ToolName != "write_file" {
		t.Fatalf("dangling after approved resume = %+v, want [write_file:child-c1]", dangling)
	}
}

type failingGetSessionService struct {
	session.Service
	err  error
	resp *session.GetResponse
}

func (f *failingGetSessionService) Get(context.Context, *session.GetRequest) (*session.GetResponse, error) {
	return f.resp, f.err
}

func TestSubRunRecorder_ObserveResumeMessagePropagatesGetErrorAndAllowsNotFound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	resumeMsg := &genai.Content{
		Role: genai.RoleUser,
		Parts: []*genai.Part{{
			FunctionResponse: &genai.FunctionResponse{
				ID:   "conf-1",
				Name: toolconfirmation.FunctionCallName,
				Response: map[string]any{
					"confirmed": true,
					"payload":   map[string]any{"verdict": "approve", "scope": "once"},
				},
			},
		}},
	}

	t.Run("propagates_read_error_and_skips_child_run", func(t *testing.T) {
		t.Parallel()
		dbErr := errors.New("sqlite busy: transient read error")
		store := NewMemoryIntentStore()
		rec, err := NewSubRunRecorder(SubRunRecorderConfig{
			Store:          store,
			SessionID:      "parent-err",
			Specialist:     "worker",
			Predicate:      NewPredicate(nil),
			SessionService: &failingGetSessionService{err: dbErr},
			AppName:        "test-app",
		})
		if err != nil {
			t.Fatalf("NewSubRunRecorder: %v", err)
		}

		dispatched := false
		wrapped := WrapSubRunner(func(context.Context, string, string, *genai.Content, adkagent.RunConfig, ...runner.RunOption) iter.Seq2[*session.Event, error] {
			dispatched = true
			return func(func(*session.Event, error) bool) {}
		}, rec)

		var gotErr error
		for _, rerr := range wrapped(ctx, "alice", "parent-err:sub:worker:call-1", resumeMsg, adkagent.RunConfig{}) {
			gotErr = rerr
		}
		if !errors.Is(gotErr, dbErr) {
			t.Fatalf("WrapSubRunner error = %v, want wrapped %v", gotErr, dbErr)
		}
		if dispatched {
			t.Fatalf("WrapSubRunner dispatched child run despite SessionService.Get error")
		}
	})

	t.Run("ignores_missing_session_not_found", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			svc  session.Service
		}{
			{name: "ErrNotFound", svc: &failingGetSessionService{err: session.ErrNotFound}},
			{name: "nil_session", svc: &failingGetSessionService{resp: &session.GetResponse{}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				store := NewMemoryIntentStore()
				rec, err := NewSubRunRecorder(SubRunRecorderConfig{
					Store:          store,
					SessionID:      "parent-missing",
					Specialist:     "worker",
					Predicate:      NewPredicate(nil),
					SessionService: tc.svc,
					AppName:        "test-app",
				})
				if err != nil {
					t.Fatalf("NewSubRunRecorder: %v", err)
				}
				dispatched := false
				wrapped := WrapSubRunner(func(context.Context, string, string, *genai.Content, adkagent.RunConfig, ...runner.RunOption) iter.Seq2[*session.Event, error] {
					dispatched = true
					return func(func(*session.Event, error) bool) {}
				}, rec)
				for _, rerr := range wrapped(ctx, "alice", "parent-missing:sub:worker:call-1", resumeMsg, adkagent.RunConfig{}) {
					if rerr != nil {
						t.Fatalf("unexpected error for missing session (%s): %v", tc.name, rerr)
					}
				}
				if !dispatched {
					t.Fatalf("expected child run to dispatch when session is genuinely missing (%s)", tc.name)
				}
			})
		}
	})
}
