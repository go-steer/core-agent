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

package gemini

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"

	"github.com/go-steer/core-agent/v3/pkg/agent"
)

// newFakeGenerateWithSSE handles both unary (:generateContent) and
// streaming (:streamGenerateContent) Gemini requests, recording each
// JSON request body and URL path for wire-level assertions.
func newFakeGenerateWithSSE(t *testing.T) (*fakeGenerate, *[]string) {
	t.Helper()
	const payload = `{"candidates":[{"content":{"role":"model","parts":[{"text":"gemini ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":3,"totalTokenCount":15}}`
	f := &fakeGenerate{}
	var paths []string
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		f.bodies = append(f.bodies, body)
		paths = append(paths, r.URL.Path)
		f.mu.Unlock()
		if strings.HasSuffix(r.URL.Path, ":streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: %s\n\n", payload)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, payload)
	}))
	t.Cleanup(f.srv.Close)
	return f, &paths
}

// TestAgentRun_GeminiAPI_StripsADKAgentNameLabel verifies that when
// ADK v2.9.0 stamps req.Config.Labels["adk_agent_name"] during a real
// Agent.Run turn, the Gemini Developer API backend omits "labels" on
// the wire in both SSE streaming and unary modes (the Developer API
// rejects unknown "labels" fields), while Vertex AI keeps the label.
func TestAgentRun_GeminiAPI_StripsADKAgentNameLabel(t *testing.T) {
	t.Parallel()

	modes := []struct {
		name string
		mode adkagent.StreamingMode
	}{
		{name: "sse", mode: adkagent.StreamingModeSSE},
		{name: "unary", mode: adkagent.StreamingModeNone},
	}

	for _, tc := range modes {
		t.Run("gemini-api/"+tc.name, func(t *testing.T) {
			t.Parallel()
			f, paths := newFakeGenerateWithSSE(t)
			p, err := NewAPIKey("test-key")
			if err != nil {
				t.Fatalf("NewAPIKey: %v", err)
			}
			p.baseURL = f.srv.URL
			m, err := p.Model(context.Background(), "gemini-3.5-flash")
			if err != nil {
				t.Fatalf("Model: %v", err)
			}
			a, err := agent.New(m, agent.WithStreaming(tc.mode))
			if err != nil {
				t.Fatalf("agent.New: %v", err)
			}
			var gotText strings.Builder
			for ev, err := range a.Run(context.Background(), "hi") {
				if err != nil {
					t.Fatalf("Agent.Run: %v", err)
				}
				if ev != nil && !ev.Partial && ev.Content != nil {
					for _, part := range ev.Content.Parts {
						if part != nil {
							gotText.WriteString(part.Text)
						}
					}
				}
			}
			if !strings.Contains(gotText.String(), "gemini ok") {
				t.Fatalf("reply = %q, want %q", gotText.String(), "gemini ok")
			}
			body := f.last(t)
			if _, hasLabels := body["labels"]; hasLabels {
				t.Errorf("Gemini Developer API request unexpectedly carried labels: %v", body["labels"])
			}
			f.mu.Lock()
			gotPath := (*paths)[len(*paths)-1]
			f.mu.Unlock()
			wantSuffix := ":generateContent"
			if tc.mode == adkagent.StreamingModeSSE {
				wantSuffix = ":streamGenerateContent"
			}
			if !strings.HasSuffix(gotPath, wantSuffix) {
				t.Errorf("Gemini Developer API path = %q, want suffix %q", gotPath, wantSuffix)
			}
		})

		t.Run("vertex-ai/"+tc.name, func(t *testing.T) {
			t.Parallel()
			f, paths := newFakeGenerateWithSSE(t)
			p := testVertex(t, f)
			m, err := p.Model(context.Background(), "gemini-3.5-flash")
			if err != nil {
				t.Fatalf("Model: %v", err)
			}
			a, err := agent.New(m, agent.WithName("vertex-label-test"), agent.WithStreaming(tc.mode))
			if err != nil {
				t.Fatalf("agent.New: %v", err)
			}
			var gotText strings.Builder
			for ev, err := range a.Run(context.Background(), "hi") {
				if err != nil {
					t.Fatalf("Agent.Run: %v", err)
				}
				if ev != nil && !ev.Partial && ev.Content != nil {
					for _, part := range ev.Content.Parts {
						if part != nil {
							gotText.WriteString(part.Text)
						}
					}
				}
			}
			if !strings.Contains(gotText.String(), "gemini ok") {
				t.Fatalf("reply = %q, want %q", gotText.String(), "gemini ok")
			}
			body := f.last(t)
			labels, _ := body["labels"].(map[string]any)
			if got := labels[adkmodel.AgentNameLabel]; got != "vertex-label-test" {
				t.Errorf("Vertex AI request labels[%q] = %v, want %q (all labels: %v)", adkmodel.AgentNameLabel, got, "vertex-label-test", body["labels"])
			}
			f.mu.Lock()
			gotPath := (*paths)[len(*paths)-1]
			f.mu.Unlock()
			wantSuffix := ":generateContent"
			if tc.mode == adkagent.StreamingModeSSE {
				wantSuffix = ":streamGenerateContent"
			}
			if !strings.HasSuffix(gotPath, wantSuffix) {
				t.Errorf("Vertex AI path = %q, want suffix %q", gotPath, wantSuffix)
			}
		})
	}

	t.Run("vertex-ai/sanitizes-uppercase-and-64-char-name", func(t *testing.T) {
		t.Parallel()
		f, _ := newFakeGenerateWithSSE(t)
		p := testVertex(t, f)
		m, err := p.Model(context.Background(), "gemini-3.5-flash")
		if err != nil {
			t.Fatalf("Model: %v", err)
		}
		longUpperName := "SRE_Investigator_" + strings.Repeat("A", 47) // 64 chars (max allowed by pkg/config)
		a, err := agent.New(m, agent.WithName(longUpperName), agent.WithStreaming(adkagent.StreamingModeNone))
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}
		for _, err := range a.Run(context.Background(), "hi") {
			if err != nil {
				t.Fatalf("Agent.Run: %v", err)
			}
		}
		labels, _ := f.last(t)["labels"].(map[string]any)
		want := "sre_investigator_" + strings.Repeat("a", 46) // lowercased and truncated to 63 bytes
		if got := labels[adkmodel.AgentNameLabel]; got != want {
			t.Errorf("Vertex AI sanitized labels[%q] = %q (len %d), want %q (len %d)",
				adkmodel.AgentNameLabel, got, len(fmt.Sprint(got)), want, len(want))
		}
	})
}
