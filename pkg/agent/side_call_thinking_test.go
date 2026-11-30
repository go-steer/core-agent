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
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/models/anthropic"
)

// thinkingTextThenToolUse is thinkingThenToolUse with the thinking text
// present, as under the "summarized" display (or a Gemini thought summary).
// Under the default "omitted" display the thinking part has no text and
// the history filter already dropped it as carrying no data; with text it
// survived and reached the side calls.
var thinkingTextThenToolUse = strings.Replace(thinkingThenToolUse,
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-bound-to-turn-1-prefix"}}`,
	`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Let me check the tool."}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-bound-to-turn-1-prefix"}}`, 1)

// TestSideCalls_DropThinkingBlocks runs a Claude turn that thinks (a signed
// thinking block, then a tool call), then a /btw side question and a
// compaction. Both side calls send the history under a different system
// prompt and tool set, which Claude 5.5 rejects for any replayed thinking
// block (#1624), so neither may carry one. The check is on the wire body
// core-models' Anthropic adapter builds.
func TestSideCalls_DropThinkingBlocks(t *testing.T) {
	// Without thinking text the part would be dropped as data-less anyway
	// and this test would pass even without the fix: make sure the
	// fixture swap took.
	if !strings.Contains(thinkingTextThenToolUse, "thinking_delta") {
		t.Fatal("thinkingTextThenToolUse lost its thinking text; the shared fixture's signature line changed")
	}
	script := &sseScript{steps: []string{
		thinkingTextThenToolUse,
		textTurn("Done."),
		textTurn("Side answer."),
		textTurn("Summary of the session."),
	}}
	srv := httptest.NewServer(script)
	t.Cleanup(srv.Close)
	t.Setenv(anthropic.EnvBaseURL, srv.URL)

	p, err := anthropic.New("test-key")
	if err != nil {
		t.Fatalf("anthropic.New: %v", err)
	}
	m, err := p.Model(context.Background(), "claude-opus-5-5")
	if err != nil {
		t.Fatalf("Model: %v", err)
	}
	var runs atomic.Int32
	a, err := New(m,
		WithName("thinker"),
		WithTools([]adktool.Tool{newPingTool(t, &runs)}),
		WithCompactor(NewDefaultCompactor()),
		WithThinkingLevel("high"),
		WithoutSessionTitle(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, err := range a.Run(context.Background(), "look into this") {
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	}
	if _, err := a.AskSideQuestion(context.Background(), "what did you find?"); err != nil {
		t.Fatalf("AskSideQuestion: %v", err)
	}
	if _, err := a.Compact(context.Background(), ""); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	reqs := script.requests(t)
	if len(reqs) != 4 {
		t.Fatalf("got %d requests, want 4 (two turn steps, /btw, compaction)", len(reqs))
	}
	if !bytes.Contains(reqs[1]["messages"], []byte(`"type":"thinking"`)) {
		t.Fatalf("the main turn's second step should replay the signed thinking block (precondition):\n%s", reqs[1]["messages"])
	}
	for i, name := range map[int]string{2: "/btw", 3: "compaction"} {
		msgs := reqs[i]["messages"]
		if bytes.Contains(msgs, []byte(`"type":"thinking"`)) || bytes.Contains(msgs, []byte(`sig-bound-to-turn-1-prefix`)) {
			t.Errorf("%s request replays a thinking block under a different system prompt and tools (#1624):\n%s", name, msgs)
		}
		if !bytes.Contains(msgs, []byte(`"tool_use"`)) || !bytes.Contains(msgs, []byte(`"tool_result"`)) {
			t.Errorf("%s request lost the tool exchange; only thinking should go:\n%s", name, msgs)
		}
	}
}

func TestNormalizeToolPairs_DropsThoughts(t *testing.T) {
	in := []*genai.Content{
		{Role: genai.RoleUser, Parts: []*genai.Part{{Text: "hi"}}},
		{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "reasoning", Thought: true, ThoughtSignature: []byte("sig")}, {Text: "answer"}}},
		{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "only thinking", Thought: true}}},
	}
	out := normalizeToolPairs(in)
	if len(out) != 2 || len(out[1].Parts) != 1 || out[1].Parts[0].Text != "answer" {
		t.Errorf("normalizeToolPairs = %+v; want thought parts dropped and the thought-only content gone", out)
	}
	if len(in[1].Parts) != 2 {
		t.Error("the input content (live event data) must not be mutated")
	}
}

// A thought part that also carries a tool call stays, so its response is
// not stranded (pass 1 counted the pair).
func TestNormalizeToolPairs_KeepsThoughtToolParts(t *testing.T) {
	in := []*genai.Content{
		{Role: genai.RoleModel, Parts: []*genai.Part{{Thought: true, FunctionCall: &genai.FunctionCall{ID: "c1", Name: "ping"}}}},
		{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "c1", Name: "ping"}}}},
	}
	out := normalizeToolPairs(in)
	if len(out) != 2 || out[0].Parts[0].FunctionCall == nil || out[1].Parts[0].FunctionResponse == nil {
		t.Errorf("normalizeToolPairs = %+v; want the call and its response kept", out)
	}
}
