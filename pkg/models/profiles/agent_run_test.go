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

package profiles

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	adkagent "google.golang.org/adk/v2/agent"

	"github.com/go-steer/core-models/profile"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/models"
)

func runAgentWithProfile(t *testing.T, cfg *config.Config, mode adkagent.StreamingMode) string {
	t.Helper()
	p, err := models.Resolve(cfg)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	m, err := p.Model(context.Background(), cfg.Model.Name)
	if err != nil {
		t.Fatalf("Model: %v", err)
	}
	a, err := agent.New(m, agent.WithStreaming(mode))
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	var got strings.Builder
	for ev, err := range a.Run(context.Background(), "hi") {
		if err != nil {
			t.Fatalf("Agent.Run: %v", err)
		}
		if ev != nil && !ev.Partial && ev.Content != nil {
			for _, part := range ev.Content.Parts {
				if part != nil {
					got.WriteString(part.Text)
				}
			}
		}
	}
	return got.String()
}

// TestAgentRun_OpenAIChatProfile_AcceptsADKAgentNameLabel drives real
// agent.New + Agent.Run against an openai-chat provider profile in both
// SSE streaming (default) and unary modes. ADK v2.9.0 unconditionally
// stamps req.Config.Labels["adk_agent_name"] on every model call;
// core-models v0.17.1 ignores that ADK metadata label instead of
// refusing the turn, and never forwards a "labels" field on the wire.
//
// Not parallel: profileConfig calls t.Setenv.
func TestAgentRun_OpenAIChatProfile_AcceptsADKAgentNameLabel(t *testing.T) {
	modes := []struct {
		name string
		mode adkagent.StreamingMode
	}{
		{name: "sse", mode: adkagent.StreamingModeSSE},
		{name: "unary", mode: adkagent.StreamingModeNone},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu     sync.Mutex
				bodies []map[string]any
			)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var body map[string]any
				_ = json.Unmarshal(raw, &body)
				mu.Lock()
				bodies = append(bodies, body)
				mu.Unlock()
				if stream, _ := body["stream"].(bool); stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: "+`{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"google/gemma-4-26B-A4B-it","choices":[{"index":0,"delta":{"role":"assistant","content":"chat ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`+"\n\ndata: [DONE]\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"google/gemma-4-26B-A4B-it","choices":[{"index":0,"message":{"role":"assistant","content":"chat ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`)
			}))
			defer ts.Close()

			cfg := profileConfig(t, "test-agent-chat-"+tc.name, ts.URL)
			if got := runAgentWithProfile(t, cfg, tc.mode); !strings.Contains(got, "chat ok") {
				t.Fatalf("reply = %q, want %q", got, "chat ok")
			}
			mu.Lock()
			defer mu.Unlock()
			if len(bodies) != 1 {
				t.Fatalf("server saw %d requests, want 1", len(bodies))
			}
			if _, hasLabels := bodies[0]["labels"]; hasLabels {
				t.Errorf("wire request unexpectedly carried labels: %v", bodies[0]["labels"])
			}
			gotStream, _ := bodies[0]["stream"].(bool)
			wantStream := tc.mode == adkagent.StreamingModeSSE
			if gotStream != wantStream {
				t.Errorf("wire stream = %v, want %v", gotStream, wantStream)
			}
		})
	}
}

// TestAgentRun_OpenAIResponsesProfile_AcceptsADKAgentNameLabel drives
// real agent.New + Agent.Run against an openai-responses provider
// profile in both SSE streaming and unary modes, verifying ADK v2.9.0's
// stamped "adk_agent_name" label does not fail the turn and is never
// forwarded on the wire.
//
// Not parallel: t.Setenv.
func TestAgentRun_OpenAIResponsesProfile_AcceptsADKAgentNameLabel(t *testing.T) {
	modes := []struct {
		name string
		mode adkagent.StreamingMode
	}{
		{name: "sse", mode: adkagent.StreamingModeSSE},
		{name: "unary", mode: adkagent.StreamingModeNone},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu     sync.Mutex
				bodies []map[string]any
			)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var body map[string]any
				_ = json.Unmarshal(raw, &body)
				mu.Lock()
				bodies = append(bodies, body)
				mu.Unlock()
				if stream, _ := body["stream"].(bool); stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "event: response.completed\ndata: "+`{"type":"response.completed","response":{"id":"resp-1","status":"completed","model":"gpt-5.4","output":[{"type":"message","id":"msg-1","role":"assistant","content":[{"type":"output_text","text":"responses ok"}]}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`+"\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"resp-1","status":"completed","model":"gpt-5.4","output":[{"type":"message","id":"msg-1","role":"assistant","content":[{"type":"output_text","text":"responses ok"}]}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}`)
			}))
			defer ts.Close()

			t.Setenv("TEST_OPENAI_RESP_KEY", "sekret")
			cfg := config.DefaultConfig()
			cfg.Model.Provider = "test-agent-resp-" + tc.name
			cfg.Model.Name = "gpt-5.4"
			cfg.Providers = []profile.Profile{{
				Name:    cfg.Model.Provider,
				Extends: "openai",
				BaseURL: ts.URL + "/v1",
			}}
			cfg.Providers[0].Auth.Kind = "api_key"
			cfg.Providers[0].Auth.Env = "TEST_OPENAI_RESP_KEY"

			if got := runAgentWithProfile(t, cfg, tc.mode); !strings.Contains(got, "responses ok") {
				t.Fatalf("reply = %q, want %q", got, "responses ok")
			}
			mu.Lock()
			defer mu.Unlock()
			if len(bodies) != 1 {
				t.Fatalf("server saw %d requests, want 1", len(bodies))
			}
			if _, hasLabels := bodies[0]["labels"]; hasLabels {
				t.Errorf("wire request unexpectedly carried labels: %v", bodies[0]["labels"])
			}
			gotStream, _ := bodies[0]["stream"].(bool)
			wantStream := tc.mode == adkagent.StreamingModeSSE
			if gotStream != wantStream {
				t.Errorf("wire stream = %v, want %v", gotStream, wantStream)
			}
		})
	}
}
