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
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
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

func sseThinkingToolCall(msgID, sig, toolID, toolName, inputJSON string) string {
	return `event: message_start
data: {"type":"message_start","message":{"id":` + mustJSON(msgID) + `,"type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":50,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Thinking before tool call."}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":` + mustJSON(sig) + `}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":` + mustJSON(toolID) + `,"name":` + mustJSON(toolName) + `,"input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":` + mustJSON(inputJSON) + `}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}

event: message_stop
data: {"type":"message_stop"}

`
}

type wireContentBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	Signature string `json:"signature"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	ToolUseID string `json:"tool_use_id"`
}

type wireMessage struct {
	Role    string             `json:"role"`
	Content []wireContentBlock `json:"content"`
}

// assertWireNoOpenToolLoop checks the Anthropic Messages JSON payload a
// side call sent through core-models' real Anthropic adapter:
//   - starts with a user message and strictly alternates user/assistant,
//   - every message has non-empty content and no empty text blocks,
//   - no thinking or redacted_thinking blocks anywhere (#1624),
//   - tool_use only appears in assistant messages and tool_result only
//     in user messages,
//   - no tool_use in the final assistant turn and no tool_result in any
//     trailing user turn (#1650 — what triggers Claude's 400 "Expected
//     thinking or redacted_thinking, but found tool_use"), and
//   - any earlier tool_use/tool_result blocks remain bidirectionally
//     paired across adjacent assistant/user messages.
func assertWireNoOpenToolLoop(t *testing.T, label string, rawMessages json.RawMessage) []wireMessage {
	t.Helper()
	var msgs []wireMessage
	if err := json.Unmarshal(rawMessages, &msgs); err != nil {
		t.Fatalf("%s: unmarshal messages: %v\n%s", label, err, rawMessages)
	}
	if len(msgs) == 0 {
		t.Fatalf("%s: empty messages array", label)
	}
	if msgs[0].Role != "user" {
		t.Errorf("%s: messages[0].role = %q, want user:\n%s", label, msgs[0].Role, rawMessages)
	}
	for i, m := range msgs {
		if m.Role != "user" && m.Role != "assistant" {
			t.Errorf("%s: messages[%d].role = %q, want user or assistant", label, i, m.Role)
		}
		if len(m.Content) == 0 {
			t.Errorf("%s: messages[%d] has empty content:\n%s", label, i, rawMessages)
		}
		if i > 0 && msgs[i-1].Role == m.Role {
			t.Errorf("%s: consecutive %q messages at %d and %d:\n%s", label, m.Role, i-1, i, rawMessages)
		}
		for j, b := range m.Content {
			if b.Type == "thinking" || b.Type == "redacted_thinking" || b.Signature != "" {
				t.Errorf("%s: messages[%d].content[%d] replays thinking block (#1624):\n%s", label, i, j, rawMessages)
			}
			if b.Type == "text" && b.Text == "" {
				t.Errorf("%s: messages[%d].content[%d] has empty text:\n%s", label, i, j, rawMessages)
			}
			if b.Type == "tool_use" && m.Role != "assistant" {
				t.Errorf("%s: messages[%d].content[%d] has tool_use on %q message:\n%s", label, i, j, m.Role, rawMessages)
			}
			if b.Type == "tool_result" && m.Role != "user" {
				t.Errorf("%s: messages[%d].content[%d] has tool_result on %q message:\n%s", label, i, j, m.Role, rawMessages)
			}
		}
	}
	assertWireTailClosed(t, label, msgs, rawMessages)
	assertWireToolPairsBidirectional(t, label, msgs, rawMessages)
	return msgs
}

func assertWireTailClosed(t *testing.T, label string, msgs []wireMessage, rawMessages json.RawMessage) {
	t.Helper()
	lastAssistant := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			lastAssistant = i
			break
		}
		for j, b := range msgs[i].Content {
			if b.Type == "tool_result" {
				t.Errorf("%s: trailing user message[%d].content[%d] carries tool_result (#1650):\n%s", label, i, j, rawMessages)
			}
		}
	}
	if lastAssistant >= 0 {
		for j, b := range msgs[lastAssistant].Content {
			if b.Type == "tool_use" {
				t.Errorf("%s: final assistant message[%d].content[%d] carries tool_use without thinking (#1650):\n%s", label, lastAssistant, j, rawMessages)
			}
		}
	}
}

func assertWireToolPairsBidirectional(t *testing.T, label string, msgs []wireMessage, rawMessages json.RawMessage) {
	t.Helper()
	for i, m := range msgs {
		var callIDs []string
		for _, b := range m.Content {
			if b.Type == "tool_use" {
				callIDs = append(callIDs, b.ID)
			}
			if b.Type == "tool_result" {
				if i == 0 || msgs[i-1].Role != "assistant" {
					t.Errorf("%s: orphaned tool_result %q at messages[%d] with no preceding assistant message:\n%s", label, b.ToolUseID, i, rawMessages)
					continue
				}
				found := false
				for _, prev := range msgs[i-1].Content {
					if prev.Type == "tool_use" && prev.ID == b.ToolUseID {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("%s: orphaned tool_result %q at messages[%d] missing matching tool_use in messages[%d]:\n%s", label, b.ToolUseID, i, i-1, rawMessages)
				}
			}
		}
		if len(callIDs) == 0 {
			continue
		}
		if i+1 >= len(msgs) || msgs[i+1].Role != "user" {
			t.Errorf("%s: tool_use at messages[%d] has no following user message:\n%s", label, i, rawMessages)
			continue
		}
		got := map[string]bool{}
		for _, b := range msgs[i+1].Content {
			if b.Type == "tool_result" {
				got[b.ToolUseID] = true
			}
		}
		for _, id := range callIDs {
			if !got[id] {
				t.Errorf("%s: tool_use %q at messages[%d] missing matching tool_result in messages[%d]:\n%s", label, id, i, i+1, rawMessages)
			}
		}
	}
}

// TestSideCalls_OpenToolLoopMidTurnBtw exercises /btw invoked mid-turn
// right after a tool call has committed its response and before the
// model produces a text turn (#1650). The real Anthropic adapter must
// send plain text instead of an unclosed tool_use/tool_result chain,
// while preserving the tool result so /btw can answer from it.
func TestSideCalls_OpenToolLoopMidTurnBtw(t *testing.T) {
	script := &sseScript{steps: []string{
		sseThinkingToolCall("msg_1", "sig-mid-1", "toolu_1", "ping_tool", `{"target":"web-1"}`),
		sseThinkingToolCall("msg_2", "sig-mid-2", "toolu_2", "probe_tool", `{}`),
		textTurn("ping_tool reported pod-crash-137."), // /btw answer while probe_tool is running
		textTurn("Finished investigating."),           // main turn completion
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

	type pingIn struct {
		Target string `json:"target"`
	}
	type pingOut struct {
		OK      bool   `json:"ok"`
		Finding string `json:"finding"`
	}
	pingTool, err := functiontool.New(functiontool.Config{
		Name:        "ping_tool",
		Description: "Pings a target.",
	}, func(_ adkagent.Context, _ pingIn) (pingOut, error) {
		return pingOut{OK: true, Finding: "pod-crash-137"}, nil
	})
	if err != nil {
		t.Fatalf("functiontool.New(ping_tool): %v", err)
	}

	var a *Agent
	var btwAnswer string
	var btwErr error
	probeTool, err := functiontool.New(functiontool.Config{
		Name:        "probe_tool",
		Description: "Runs a follow-up check.",
	}, func(_ adkagent.Context, _ struct{}) (struct{ OK bool }, error) {
		btwAnswer, btwErr = a.AskSideQuestion(context.Background(), "what did ping_tool find?")
		return struct{ OK bool }{OK: true}, nil
	})
	if err != nil {
		t.Fatalf("functiontool.New(probe_tool): %v", err)
	}

	a, err = New(m,
		WithName("thinker"),
		WithTools([]adktool.Tool{pingTool, probeTool}),
		WithThinkingLevel("high"),
		WithoutSessionTitle(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, err := range a.Run(context.Background(), "diagnose web-1") {
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	}
	if btwErr != nil {
		t.Fatalf("mid-turn AskSideQuestion: %v", btwErr)
	}
	if btwAnswer != "ping_tool reported pod-crash-137." {
		t.Errorf("btwAnswer = %q, want expected answer", btwAnswer)
	}

	reqs := script.requests(t)
	if len(reqs) != 4 {
		t.Fatalf("got %d requests, want 4 (step 1, step 2, mid-turn /btw, step 3)", len(reqs))
	}
	btwMsgs := reqs[2]["messages"]
	assertWireNoOpenToolLoop(t, "/btw mid-turn", btwMsgs)
	if bytes.Contains(btwMsgs, []byte(`"tool_use"`)) || bytes.Contains(btwMsgs, []byte(`"tool_result"`)) {
		t.Errorf("mid-turn /btw request still contains raw tool_use/tool_result blocks (#1650):\n%s", btwMsgs)
	}
	for _, want := range []string{"ping_tool", "web-1", "pod-crash-137", "what did ping_tool find?"} {
		if !bytes.Contains(btwMsgs, []byte(want)) {
			t.Errorf("mid-turn /btw request lost %q from trailing tool context:\n%s", want, btwMsgs)
		}
	}
}

// TestSideCalls_OpenToolLoopAfterTailRepair covers the post-cancel #537
// tail-repair path: an interrupted tool call gets a synthesized
// FunctionResponse at the history tail, leaving an open tool loop before
// /btw, Compact, or Checkpoint runs (#1650).
func TestSideCalls_OpenToolLoopAfterTailRepair(t *testing.T) {
	for _, op := range []string{"btw+compact", "checkpoint"} {
		t.Run(op, func(t *testing.T) {
			steps := []string{textTurn("Side answer."), textTurn("Handover summary.")}
			if op == "checkpoint" {
				steps = []string{textTurn("Checkpoint record.")}
			}
			script := &sseScript{steps: steps}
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

			svc := session.InMemoryService()
			danglingCall := session.NewEvent(context.Background(), "inv-cancel")
			danglingCall.Author = defaultAgentName
			danglingCall.LLMResponse = adkmodel.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						{Text: "Checking pod logs.", Thought: true, ThoughtSignature: []byte("sig-cancelled-turn")},
						{FunctionCall: &genai.FunctionCall{ID: "toolu_cancel_1", Name: "ping_tool", Args: map[string]any{"target": "api-1"}}},
					},
				},
			}
			seedTailSession(t, svc, userTextEvent("why is api-1 failing?"), danglingCall)

			a, err := New(m,
				WithSessionService(svc),
				WithSession("tail-user", "tail-sid"),
				WithCompactor(NewDefaultCompactor()),
				WithCheckpointer(NewDefaultCheckpointer()),
				WithThinkingLevel("high"),
				WithoutSessionTitle(),
			)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			// Run #537 tail repair so the session ends with the synthesized
			// FunctionResponse answering toolu_cancel_1.
			a.repairDanglingToolCalls(context.Background())

			switch op {
			case "btw+compact":
				if _, err := a.AskSideQuestion(context.Background(), "what was interrupted?"); err != nil {
					t.Fatalf("AskSideQuestion: %v", err)
				}
				if _, err := a.Compact(context.Background(), ""); err != nil {
					t.Fatalf("Compact: %v", err)
				}
			case "checkpoint":
				if _, err := a.Checkpoint(context.Background(), "cancelled turn"); err != nil {
					t.Fatalf("Checkpoint: %v", err)
				}
			}

			reqs := script.requests(t)
			if len(reqs) != len(steps) {
				t.Fatalf("got %d requests, want %d", len(reqs), len(steps))
			}
			for i, req := range reqs {
				msgs := req["messages"]
				assertWireNoOpenToolLoop(t, op, msgs)
				if bytes.Contains(msgs, []byte(`"tool_use"`)) || bytes.Contains(msgs, []byte(`"tool_result"`)) {
					t.Errorf("%s request %d still contains raw tool_use/tool_result after tail repair (#1650):\n%s", op, i, msgs)
				}
				if bytes.Contains(msgs, []byte(`sig-cancelled-turn`)) {
					t.Errorf("%s request %d replayed stripped thinking signature:\n%s", op, i, msgs)
				}
				for _, want := range []string{"ping_tool", "api-1", "tool execution was interrupted"} {
					if !bytes.Contains(msgs, []byte(want)) {
						t.Errorf("%s request %d lost %q from repaired tool exchange:\n%s", op, i, want, msgs)
					}
				}
			}
		})
	}
}

// TestSideCalls_MultiStepOpenToolLoop verifies a multi-step trailing open
// tool loop (two consecutive tool_use/tool_result rounds with no closing
// assistant text turn) is flattened end-to-end on both /btw and Compact.
func TestSideCalls_MultiStepOpenToolLoop(t *testing.T) {
	script := &sseScript{steps: []string{
		textTurn("Both alpha and beta were checked."),
		textTurn("Summary covering alpha and beta."),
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

	svc := session.InMemoryService()
	call1 := session.NewEvent(context.Background(), "inv-multi")
	call1.Author = defaultAgentName
	call1.LLMResponse = adkmodel.LLMResponse{Content: &genai.Content{
		Role: genai.RoleModel,
		Parts: []*genai.Part{
			{Text: "first thought", Thought: true, ThoughtSignature: []byte("sig-multi-1")},
			{FunctionCall: &genai.FunctionCall{ID: "toolu_m1", Name: "ping_tool", Args: map[string]any{"target": "alpha"}}},
		},
	}}
	resp1 := responseEvent(defaultAgentName, &genai.FunctionResponse{
		ID: "toolu_m1", Name: "ping_tool", Response: map[string]any{"status": "degraded-alpha"},
	})
	call2 := session.NewEvent(context.Background(), "inv-multi")
	call2.Author = defaultAgentName
	call2.LLMResponse = adkmodel.LLMResponse{Content: &genai.Content{
		Role: genai.RoleModel,
		Parts: []*genai.Part{
			{Text: "second thought", Thought: true, ThoughtSignature: []byte("sig-multi-2")},
			{FunctionCall: &genai.FunctionCall{ID: "toolu_m2", Name: "ping_tool", Args: map[string]any{"target": "beta"}}},
		},
	}}
	resp2 := responseEvent(defaultAgentName, &genai.FunctionResponse{
		ID: "toolu_m2", Name: "ping_tool", Response: map[string]any{"status": "healthy-beta"},
	})
	seedTailSession(t, svc, userTextEvent("check alpha and beta"), call1, resp1, call2, resp2)

	a, err := New(m,
		WithSessionService(svc),
		WithSession("tail-user", "tail-sid"),
		WithCompactor(NewDefaultCompactor()),
		WithThinkingLevel("high"),
		WithoutSessionTitle(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := a.AskSideQuestion(context.Background(), "what were the statuses?"); err != nil {
		t.Fatalf("AskSideQuestion: %v", err)
	}
	if _, err := a.Compact(context.Background(), ""); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	reqs := script.requests(t)
	if len(reqs) != 2 {
		t.Fatalf("got %d requests, want 2 (/btw, compaction)", len(reqs))
	}
	for i, name := range []string{"/btw", "compaction"} {
		msgs := reqs[i]["messages"]
		parsed := assertWireNoOpenToolLoop(t, name, msgs)
		if len(parsed) != 5 {
			t.Errorf("%s: got %d wire messages, want 5 (user, assistant, user, assistant, user):\n%s", name, len(parsed), msgs)
		}
		if bytes.Contains(msgs, []byte(`"tool_use"`)) || bytes.Contains(msgs, []byte(`"tool_result"`)) {
			t.Errorf("%s: multi-step open loop still carries raw tool_use/tool_result:\n%s", name, msgs)
		}
		for _, want := range []string{"alpha", "degraded-alpha", "beta", "healthy-beta"} {
			if !bytes.Contains(msgs, []byte(want)) {
				t.Errorf("%s: lost %q from multi-step tool loop:\n%s", name, want, msgs)
			}
		}
	}
}

// TestSideCalls_ClosedTurnThenOpenToolLoop verifies that an earlier
// closed tool loop stays structured while only the trailing open tool
// loop is flattened to plain text.
func TestSideCalls_ClosedTurnThenOpenToolLoop(t *testing.T) {
	script := &sseScript{steps: []string{
		textTurn("Turn 2 saw turn2-val."),
		textTurn("Summary of both turns."),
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

	svc := session.InMemoryService()
	call1 := callEvent(defaultAgentName, "inv-1", nil, &genai.FunctionCall{ID: "toolu_closed", Name: "ping_tool", Args: map[string]any{"n": 1}})
	resp1 := responseEvent(defaultAgentName, &genai.FunctionResponse{ID: "toolu_closed", Name: "ping_tool", Response: map[string]any{"v": "turn1-val"}})
	ans1 := session.NewEvent(context.Background(), "inv-1")
	ans1.Author = defaultAgentName
	ans1.LLMResponse = adkmodel.LLMResponse{Content: genai.NewContentFromText("Turn 1 complete.", genai.RoleModel)}

	call2 := callEvent(defaultAgentName, "inv-2", nil, &genai.FunctionCall{ID: "toolu_open", Name: "ping_tool", Args: map[string]any{"n": 2}})
	resp2 := responseEvent(defaultAgentName, &genai.FunctionResponse{ID: "toolu_open", Name: "ping_tool", Response: map[string]any{"v": "turn2-val"}})

	seedTailSession(t, svc, userTextEvent("turn 1"), call1, resp1, ans1, userTextEvent("turn 2"), call2, resp2)

	a, err := New(m,
		WithSessionService(svc),
		WithSession("tail-user", "tail-sid"),
		WithCompactor(NewDefaultCompactor()),
		WithThinkingLevel("high"),
		WithoutSessionTitle(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := a.AskSideQuestion(context.Background(), "what did turn 2 return?"); err != nil {
		t.Fatalf("AskSideQuestion: %v", err)
	}
	if _, err := a.Compact(context.Background(), ""); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	reqs := script.requests(t)
	if len(reqs) != 2 {
		t.Fatalf("got %d requests, want 2 (/btw, compaction)", len(reqs))
	}
	for i, name := range []string{"/btw", "compaction"} {
		msgs := reqs[i]["messages"]
		assertWireNoOpenToolLoop(t, name, msgs)
		if !bytes.Contains(msgs, []byte(`"toolu_closed"`)) {
			t.Errorf("%s: earlier closed tool exchange was unexpectedly flattened:\n%s", name, msgs)
		}
		if bytes.Contains(msgs, []byte(`"toolu_open"`)) {
			t.Errorf("%s: trailing open tool exchange still carries raw tool_use/tool_result id:\n%s", name, msgs)
		}
		if !bytes.Contains(msgs, []byte(`turn2-val`)) {
			t.Errorf("%s: trailing tool result value lost after flattening:\n%s", name, msgs)
		}
	}
}

// TestMechanicalCompact_OpenToolLoopPreservesLedgerAndDropsResult guards
// against folding trailing-loop flattening into summarizerHistory:
// mechanicalCompact does not call an LLM and must keep seeing
// FunctionCall parts for its call ledger and FunctionResponse parts so
// large tool outputs stay dropped from the literal digest.
func TestMechanicalCompact_OpenToolLoopPreservesLedgerAndDropsResult(t *testing.T) {
	t.Parallel()
	svc := session.InMemoryService()
	call := callEvent(defaultAgentName, "inv-mech", nil, &genai.FunctionCall{
		ID:   "toolu_mech",
		Name: "kubectl_get",
		Args: map[string]any{"resource": "pod/web-1"},
	})
	resp := responseEvent(defaultAgentName, &genai.FunctionResponse{
		ID:       "toolu_mech",
		Name:     "kubectl_get",
		Response: map[string]any{"output": "ENORMOUS-TOOL-RESULT-PAYLOAD"},
	})
	seedTailSession(t, svc, userTextEvent("inspect pod web-1"), call, resp)

	a, err := New(&recordingLLM{},
		WithSessionService(svc),
		WithSession("tail-user", "tail-sid"),
		WithCompactor(NewDefaultCompactor()),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	res, err := a.mechanicalCompact(context.Background())
	if err != nil {
		t.Fatalf("mechanicalCompact: %v", err)
	}
	if !strings.Contains(res.SummaryText, "kubectl_get(resource=pod/web-1)") {
		t.Errorf("mechanical summary lost trailing tool call in ledger:\n%s", res.SummaryText)
	}
	if strings.Contains(res.SummaryText, "ENORMOUS-TOOL-RESULT-PAYLOAD") {
		t.Errorf("mechanical summary leaked tool result payload:\n%s", res.SummaryText)
	}
}
