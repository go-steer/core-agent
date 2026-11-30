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
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/models/anthropic"
)

// sseScript is a recording Anthropic Messages endpoint: it answers the
// n-th request with the n-th scripted SSE body and keeps every request
// body it saw, raw, so a test can compare the bytes of successive calls.
type sseScript struct {
	mu     sync.Mutex
	bodies [][]byte
	steps  []string
}

func (s *sseScript) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	n := len(s.bodies)
	s.bodies = append(s.bodies, raw)
	s.mu.Unlock()
	if n >= len(s.steps) {
		http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"unscripted call"}}`, http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, s.steps[n])
}

func (s *sseScript) requests(t *testing.T) []map[string]json.RawMessage {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]json.RawMessage, 0, len(s.bodies))
	for i, raw := range s.bodies {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("request %d: %v\n%s", i, err, raw)
		}
		out = append(out, m)
	}
	return out
}

// thinkingThenToolUse is a Claude turn that thinks (signed block, empty
// text as under display "omitted") and then calls ping_tool.
const thinkingThenToolUse = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":50,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-bound-to-turn-1-prefix"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"ping_tool","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}

event: message_stop
data: {"type":"message_stop"}

`

func textTurn(text string) string {
	return `event: message_start
data: {"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":80,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":` + mustJSON(text) + `}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`
}

// withoutCacheControl re-encodes raw with every cache_control key
// removed. Moving, adding or removing a breakpoint leaves thinking
// signatures valid; anything else that differs is a prefix edit.
func withoutCacheControl(t *testing.T, raw json.RawMessage) []byte {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	var strip func(any)
	strip = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			delete(x, "cache_control")
			for _, e := range x {
				strip(e)
			}
		case []any:
			for _, e := range x {
				strip(e)
			}
		}
	}
	strip(v)
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return out
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// functionCallingMode reports the function calling mode a request sets,
// or "" when it sets none.
func functionCallingMode(req *adkmodel.LLMRequest) genai.FunctionCallingConfigMode {
	if req == nil || req.Config == nil || req.Config.ToolConfig == nil || req.Config.ToolConfig.FunctionCallingConfig == nil {
		return ""
	}
	return req.Config.ToolConfig.FunctionCallingConfig.Mode
}

func newPingTool(t *testing.T, runs *atomic.Int32) adktool.Tool {
	t.Helper()
	type pingIn struct{}
	type pingOut struct {
		OK bool `json:"ok"`
	}
	pt, err := functiontool.New(functiontool.Config{
		Name:        "ping_tool",
		Description: "Pings a target.",
	}, func(_ adkagent.Context, _ pingIn) (pingOut, error) {
		runs.Add(1)
		return pingOut{OK: true}, nil
	})
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}
	return pt
}

// TestFinalReport_KeepsAnthropicRequestPrefix is the #1623 regression.
// Claude 5.5 binds each thinking block's signature to the prefix that
// produced it, the declared tools included, and 400s a request that
// replays the block under a different tool list ("The `tools` list
// differs from the one this block was created with"). The final-report
// call granted at the step cap replays the turn's thinking, so it must
// send the same tools bytes and an append-only messages prefix, and
// withdraw the tools with tool_choice "none" instead.
//
// It runs the real Anthropic adapter (core-agent's facade over
// core-models) against a recording endpoint, so it checks the wire
// body, not the genai request.
func TestFinalReport_KeepsAnthropicRequestPrefix(t *testing.T) {
	script := &sseScript{steps: []string{thinkingThenToolUse, textTurn("Final report from the evidence above.")}}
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
		WithName("capped"),
		WithTools([]adktool.Tool{newPingTool(t, &runs)}),
		WithMaxSteps(1),
		WithFinalReport(true),
		WithThinkingLevel("high"),
		WithoutSessionTitle(),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var sb strings.Builder
	for ev, err := range a.Run(context.Background(), "review this change") {
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		collectFinalText(&sb, ev)
	}
	if got := sb.String(); got != "Final report from the evidence above." {
		t.Errorf("final text = %q, want the final report", got)
	}
	if runs.Load() != 1 {
		t.Errorf("ping_tool ran %d times, want 1", runs.Load())
	}

	reqs := script.requests(t)
	if len(reqs) != 2 {
		t.Fatalf("got %d requests, want 2 (one step + one final report)", len(reqs))
	}
	first, final := reqs[0], reqs[1]

	if len(first["tools"]) == 0 || !bytes.Contains(first["tools"], []byte(`"ping_tool"`)) {
		t.Fatalf("first request tools = %s, want ping_tool declared", first["tools"])
	}
	if !bytes.Equal(first["tools"], final["tools"]) {
		t.Errorf("final-report request changed the tools list, which invalidates every earlier thinking block (#1623):\n first: %s\n final: %s",
			first["tools"], final["tools"])
	}
	if !bytes.Equal(first["system"], final["system"]) {
		t.Errorf("final-report request changed system:\n first: %s\n final: %s", first["system"], final["system"])
	}
	var choice struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(final["tool_choice"], &choice); err != nil || choice.Type != "none" {
		t.Errorf("final-report tool_choice = %s, want {\"type\":\"none\"}", final["tool_choice"])
	}
	if len(first["tool_choice"]) != 0 {
		t.Errorf("first request tool_choice = %s, want unset", first["tool_choice"])
	}

	// The messages are append-only: the first request's messages are a
	// prefix of the final request's, identical apart from cache_control
	// markers (the adapter moves its breakpoint to the newest turn, and
	// the API leaves markers out of the bound prefix), and the final
	// request replays the signed thinking block first in the assistant
	// turn.
	var firstMsgs, finalMsgs []json.RawMessage
	if err := json.Unmarshal(first["messages"], &firstMsgs); err != nil {
		t.Fatalf("first messages: %v", err)
	}
	if err := json.Unmarshal(final["messages"], &finalMsgs); err != nil {
		t.Fatalf("final messages: %v", err)
	}
	if len(finalMsgs) < len(firstMsgs)+2 {
		t.Fatalf("final request has %d messages, want at least %d", len(finalMsgs), len(firstMsgs)+2)
	}
	for i := range firstMsgs {
		if !bytes.Equal(withoutCacheControl(t, firstMsgs[i]), withoutCacheControl(t, finalMsgs[i])) {
			t.Errorf("messages.%d changed between calls:\n first: %s\n final: %s", i, firstMsgs[i], finalMsgs[i])
		}
	}
	var assistant struct {
		Role    string `json:"role"`
		Content []struct {
			Type      string `json:"type"`
			Signature string `json:"signature"`
		} `json:"content"`
	}
	if err := json.Unmarshal(finalMsgs[len(firstMsgs)], &assistant); err != nil {
		t.Fatalf("assistant turn: %v", err)
	}
	if assistant.Role != "assistant" || len(assistant.Content) == 0 ||
		assistant.Content[0].Type != "thinking" || assistant.Content[0].Signature != "sig-bound-to-turn-1-prefix" {
		t.Errorf("messages.%d = %s, want the assistant turn replaying the signed thinking block first",
			len(firstMsgs), finalMsgs[len(firstMsgs)])
	}
	if last := finalMsgs[len(finalMsgs)-1]; !bytes.Contains(last, []byte("reached your step limit")) {
		t.Errorf("last message = %s, want the final-report nudge", last)
	}
}

// TestFinalReport_ChatWithdrawnToolDoesNotRun: the final-report call
// keeps the tool declarations, so a model that calls a tool anyway must
// not get it run. The call comes back as an error result, the next call
// is refused, and the tool never executes a second time.
func TestFinalReport_ChatWithdrawnToolDoesNotRun(t *testing.T) {
	t.Parallel()
	var runs atomic.Int32
	callPing := func(id string) func(*adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
		return func(*adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
			return &adkmodel.LLMResponse{
				Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: id, Name: "ping_tool", Args: map[string]any{}}}},
				},
				TurnComplete: true,
			}, nil
		}
	}
	llm := &scriptedFacadeLLM{
		name: "claude-opus-5-5",
		steps: []func(*adkmodel.LLMRequest) (*adkmodel.LLMResponse, error){
			callPing("c1"),
			callPing("c2"), // final-report call ignores tool_choice none
			func(*adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
				t.Error("model called after the final report was spent")
				return &adkmodel.LLMResponse{Content: genai.NewContentFromText("unreachable", genai.RoleModel), TurnComplete: true}, nil
			},
		},
	}
	a, err := New(llm,
		WithName("capped"),
		WithTools([]adktool.Tool{newPingTool(t, &runs)}),
		WithMaxSteps(1),
		WithFinalReport(true),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var sb strings.Builder
	for ev, err := range a.Run(context.Background(), "review this change") {
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		collectFinalText(&sb, ev)
	}
	if runs.Load() != 1 {
		t.Errorf("ping_tool ran %d times, want 1 (the final-report call's tool call must not run)", runs.Load())
	}
	if !Refused(sb.String()) {
		t.Errorf("final text = %q, want the step-limit refusal", sb.String())
	}
}

// TestStripToFinalReport_KeepsDeclarations covers both helpers at the
// request level: declarations and their order are untouched, dispatch
// keeps only what the call may use, and Chat mode sets function calling
// to NONE without disturbing the rest of the ToolConfig.
func TestStripToFinalReport_KeepsDeclarations(t *testing.T) {
	t.Parallel()
	decls := func() []*genai.Tool {
		return []*genai.Tool{
			{FunctionDeclarations: []*genai.FunctionDeclaration{{Name: "read_file"}, {Name: FinishTaskToolName}, {Name: "grep"}}},
			{GoogleSearch: &genai.GoogleSearch{}},
		}
	}
	names := func(tools []*genai.Tool) []string {
		var out []string
		for _, gt := range tools {
			for _, fd := range gt.FunctionDeclarations {
				out = append(out, fd.Name)
			}
		}
		return out
	}
	retrieval := &genai.RetrievalConfig{LanguageCode: "en"}

	t.Run("chat", func(t *testing.T) {
		t.Parallel()
		shared := &genai.ToolConfig{RetrievalConfig: retrieval}
		req := &adkmodel.LLMRequest{
			Tools:  map[string]any{"read_file": 1, "grep": 2},
			Config: &genai.GenerateContentConfig{Tools: decls(), ToolConfig: shared},
		}
		stripToChatFinalReport(req, "max_steps limit of 1")
		if got := names(req.Config.Tools); strings.Join(got, ",") != "read_file,finish_task,grep" || req.Config.Tools[1].GoogleSearch == nil {
			t.Errorf("declarations = %v, want all kept in order", got)
		}
		if req.Tools != nil {
			t.Errorf("dispatch = %v, want nil", req.Tools)
		}
		tc := req.Config.ToolConfig
		if tc == nil || tc.FunctionCallingConfig == nil || tc.FunctionCallingConfig.Mode != genai.FunctionCallingConfigModeNone {
			t.Fatalf("ToolConfig = %+v, want function calling NONE", tc)
		}
		if tc.RetrievalConfig != retrieval {
			t.Error("RetrievalConfig dropped")
		}
		if shared.FunctionCallingConfig != nil {
			t.Error("caller's ToolConfig was mutated in place")
		}
	})
	t.Run("task without finish_task declared", func(t *testing.T) {
		t.Parallel()
		req := &adkmodel.LLMRequest{Config: &genai.GenerateContentConfig{
			Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{{Name: "read_file"}}}},
		}}
		stripToFinalReport(req, "max_turns limit of 1")
		if req.Config.ToolConfig != nil {
			t.Errorf("ToolConfig = %+v, want unset: allowing an undeclared function is a 400 on Gemini", req.Config.ToolConfig)
		}
	})
	t.Run("chat without declarations", func(t *testing.T) {
		t.Parallel()
		req := &adkmodel.LLMRequest{Config: &genai.GenerateContentConfig{}}
		stripToChatFinalReport(req, "max_steps limit of 1")
		if req.Config.ToolConfig != nil {
			t.Errorf("ToolConfig = %+v, want unset on a tool-less request", req.Config.ToolConfig)
		}
	})
	t.Run("task", func(t *testing.T) {
		t.Parallel()
		req := &adkmodel.LLMRequest{
			Tools:  map[string]any{"read_file": 1, FinishTaskToolName: 2, "grep": 3},
			Config: &genai.GenerateContentConfig{Tools: decls()},
		}
		stripToFinalReport(req, "max_turns limit of 1")
		if got := names(req.Config.Tools); strings.Join(got, ",") != "read_file,finish_task,grep" {
			t.Errorf("declarations = %v, want all kept in order", got)
		}
		if len(req.Tools) != 1 || req.Tools[FinishTaskToolName] != 2 {
			t.Errorf("dispatch = %v, want only %s", req.Tools, FinishTaskToolName)
		}
		// VALIDATED, not ANY: one allowed name under ANY is a forced
		// tool_choice, a 400 on Claude 5.5.
		fcc := req.Config.ToolConfig.FunctionCallingConfig
		if fcc == nil || fcc.Mode != genai.FunctionCallingConfigModeValidated ||
			strings.Join(fcc.AllowedFunctionNames, ",") != FinishTaskToolName {
			t.Errorf("FunctionCallingConfig = %+v, want VALIDATED allowing only %s", fcc, FinishTaskToolName)
		}
		last := req.Contents[len(req.Contents)-1]
		if last.Role != genai.RoleUser || !strings.Contains(last.Parts[0].Text, FinishTaskToolName) {
			t.Errorf("last content = %+v, want the finish_task nudge", last)
		}
	})
}

// TestStripToFinalReport_AnthropicWire sends a task-mode request and its
// final-report rewrite through the real Anthropic adapter: the tools
// bytes are unchanged and no tool_choice is sent (VALIDATED is auto to
// Anthropic; a forced choice would be a 400 on Claude 5.5). The Chat
// rewrite sends tool_choice none over the same tools bytes.
func TestStripToFinalReport_AnthropicWire(t *testing.T) {
	script := &sseScript{steps: []string{textTurn("a"), textTurn("b"), textTurn("c")}}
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
	newReq := func() *adkmodel.LLMRequest {
		return &adkmodel.LLMRequest{
			Contents: []*genai.Content{genai.NewContentFromText("diagnose the pod", genai.RoleUser)},
			Tools:    map[string]any{"read_file": 1, FinishTaskToolName: 2},
			Config: &genai.GenerateContentConfig{Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{
				{Name: "read_file", Description: "Reads a file."},
				{Name: FinishTaskToolName, Description: "Reports the result."},
			}}}},
		}
	}
	task, chat := newReq(), newReq()
	stripToFinalReport(task, "max_turns limit of 1")
	stripToChatFinalReport(chat, "max_steps limit of 1")
	for _, req := range []*adkmodel.LLMRequest{newReq(), task, chat} {
		for _, err := range m.GenerateContent(context.Background(), req, false) {
			if err != nil {
				t.Fatalf("GenerateContent: %v", err)
			}
		}
	}
	reqs := script.requests(t)
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3", len(reqs))
	}
	for i, name := range []string{"task", "chat"} {
		if got := reqs[i+1]["tools"]; !bytes.Equal(reqs[0]["tools"], got) {
			t.Errorf("%s final-report tools = %s, want %s", name, got, reqs[0]["tools"])
		}
	}
	if tc := reqs[1]["tool_choice"]; len(tc) != 0 {
		t.Errorf("task final-report tool_choice = %s, want unset", tc)
	}
	if tc := string(reqs[2]["tool_choice"]); !strings.Contains(tc, `"none"`) {
		t.Errorf("chat final-report tool_choice = %s, want none", tc)
	}
}

type customPreparerGate struct {
	mu          sync.Mutex
	allowErr    error
	allowFinal  bool
	granted     bool
	prepared    bool
	allowedList []string
}

func (g *customPreparerGate) Allow(string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.allowErr
}

func (g *customPreparerGate) AllowFinalReport(string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.allowFinal || g.granted {
		return false
	}
	g.granted = true
	return true
}

func (g *customPreparerGate) PrepareFinalReport(_ string, _ bool, req *adkmodel.LLMRequest, reason string) {
	g.mu.Lock()
	g.prepared = true
	allowed := g.allowedList
	g.mu.Unlock()
	StripRequestForFinalReport(req, allowed, "custom nudge: "+reason)
}

func TestStripRequestForFinalReport_CustomAllowedTools(t *testing.T) {
	t.Parallel()
	req := &adkmodel.LLMRequest{
		Tools: map[string]any{"read_file": 1, "return_result": 2, "report_done": 3, "grep": 4},
		Config: &genai.GenerateContentConfig{
			Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{
				{Name: "read_file"},
				{Name: "return_result"},
				{Name: "report_done"},
				{Name: "grep"},
			}}},
		},
	}
	StripRequestForFinalReport(req, []string{"return_result", "report_done", "undeclared_alias"}, "wrap up now")
	if len(req.Tools) != 2 || req.Tools["return_result"] != 2 || req.Tools["report_done"] != 3 {
		t.Errorf("req.Tools = %v, want only return_result and report_done", req.Tools)
	}
	if len(req.Config.Tools[0].FunctionDeclarations) != 4 {
		t.Errorf("declarations altered: got %d, want 4", len(req.Config.Tools[0].FunctionDeclarations))
	}
	fcc := req.Config.ToolConfig.FunctionCallingConfig
	if fcc == nil || fcc.Mode != genai.FunctionCallingConfigModeValidated ||
		strings.Join(fcc.AllowedFunctionNames, ",") != "return_result,report_done" {
		t.Errorf("FunctionCallingConfig = %+v, want VALIDATED [return_result, report_done]", fcc)
	}
	if len(req.Contents) != 1 || req.Contents[0].Parts[0].Text != "wrap up now" {
		t.Errorf("Contents = %+v, want single nudge", req.Contents)
	}
}

func TestStripRequestForFinalReport_ClearsPreExistingAnyConfigWhenNoAllowedToolDeclared(t *testing.T) {
	t.Parallel()
	req := &adkmodel.LLMRequest{
		Tools: map[string]any{"read_file": 1},
		Config: &genai.GenerateContentConfig{
			Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{
				{Name: "read_file"},
			}}},
			ToolConfig: &genai.ToolConfig{
				FunctionCallingConfig: &genai.FunctionCallingConfig{
					Mode:                 genai.FunctionCallingConfigModeAny,
					AllowedFunctionNames: []string{"read_file"},
				},
			},
		},
	}
	StripRequestForFinalReport(req, []string{"return_result"}, "wrap up now")
	if req.Tools != nil {
		t.Errorf("req.Tools = %v, want nil", req.Tools)
	}
	if req.Config.ToolConfig == nil || req.Config.ToolConfig.FunctionCallingConfig == nil {
		t.Fatal("expected FunctionCallingConfig to be set to NONE")
	}
	fcc := req.Config.ToolConfig.FunctionCallingConfig
	if fcc.Mode != genai.FunctionCallingConfigModeNone {
		t.Errorf("FunctionCallingConfig.Mode = %q, want NONE", fcc.Mode)
	}
	if len(fcc.AllowedFunctionNames) != 0 {
		t.Errorf("AllowedFunctionNames = %v, want empty", fcc.AllowedFunctionNames)
	}
}

func TestTurnStepGate_ForwardsFinalReportPreparer(t *testing.T) {
	t.Parallel()
	parent := &customPreparerGate{
		allowErr:    context.DeadlineExceeded,
		allowFinal:  true,
		allowedList: []string{"return_result"},
	}
	var sawReturnOnly bool
	llm := &scriptedFacadeLLM{
		name: "stub",
		steps: []func(*adkmodel.LLMRequest) (*adkmodel.LLMResponse, error){
			func(req *adkmodel.LLMRequest) (*adkmodel.LLMResponse, error) {
				_, hasReturn := req.Tools["return_result"]
				_, hasPing := req.Tools["ping_tool"]
				sawReturnOnly = hasReturn && !hasPing
				return &adkmodel.LLMResponse{
					Content:      genai.NewContentFromText("synthesized", genai.RoleModel),
					TurnComplete: true,
				}, nil
			},
		},
	}
	var runs atomic.Int32
	type retIn struct {
		Result string `json:"result"`
	}
	retTool, err := functiontool.New(functiontool.Config{Name: "return_result", Description: "return"}, func(_ adkagent.Context, _ retIn) (retIn, error) {
		return retIn{}, nil
	})
	if err != nil {
		t.Fatalf("return_result tool: %v", err)
	}
	a, err := New(llm,
		WithName("worker"),
		WithTools([]adktool.Tool{newPingTool(t, &runs), retTool}),
		WithMaxSteps(5),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := WithCallGate(context.Background(), parent)
	var sb strings.Builder
	for ev, err := range a.Run(ctx, "go") {
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		collectFinalText(&sb, ev)
	}
	if !parent.prepared {
		t.Error("expected parent FinalReportPreparer to run through turnStepGate")
	}
	if !sawReturnOnly {
		t.Error("expected FinalReportPreparer to keep return_result and withdraw ping_tool")
	}
	if got := sb.String(); got != "synthesized" {
		t.Errorf("final text = %q, want %q", got, "synthesized")
	}
}

type stubSubagentGateCtx struct {
	adkagent.Context
	agentName string
	sessionID string
}

func (c stubSubagentGateCtx) AgentName() string { return c.agentName }
func (c stubSubagentGateCtx) SessionID() string { return c.sessionID }

type selectiveRefuseGate struct {
	refuseName string
	err        error
}

func (g selectiveRefuseGate) Allow(agentName string) error {
	if agentName == g.refuseName {
		return g.err
	}
	return nil
}

func TestSubagentFinalReportGate_ScopesToTargetAgentAndSession(t *testing.T) {
	t.Parallel()
	parentGate := selectiveRefuseGate{refuseName: "other-child", err: errors.New("outer child cap")}
	g := &subagentFinalReportGate{
		parent:          parentGate,
		targetName:      "parent-specialist",
		targetSessionID: "sess-parent-1",
		allowFinal:      true,
		reason:          "turn budget of 3",
	}

	diffNameChild := stubSubagentGateCtx{agentName: "nested-child", sessionID: "sess-child-1"}
	sameNameChild := stubSubagentGateCtx{agentName: "parent-specialist", sessionID: "sess-parent-1__bg.parent-specialist"}
	parentRefusedChild := stubSubagentGateCtx{agentName: "other-child", sessionID: "sess-child-2"}
	targetParent := stubSubagentGateCtx{agentName: "parent-specialist", sessionID: "sess-parent-1"}

	// Unrelated child and same-name child in derived session must NOT be refused
	// and must NOT steal the target parent's FinalReport latch.
	if err := g.AllowContext(diffNameChild); err != nil {
		t.Errorf("different-name child was refused by parent subagentFinalReportGate: %v", err)
	}
	if err := g.AllowContext(sameNameChild); err != nil {
		t.Errorf("same-name child in derived session was refused: %v", err)
	}
	if g.AllowFinalReportContext(diffNameChild) {
		t.Error("different-name child stole parent's FinalReport latch")
	}
	if g.AllowFinalReportContext(sameNameChild) {
		t.Error("same-name child stole parent's FinalReport latch")
	}

	// A parent-gate refusal for a child must NOT taint g.lastRefusedByParent for
	// the target parent.
	if err := g.AllowContext(parentRefusedChild); err == nil {
		t.Fatal("expected outer parentGate refusal for other-child")
	}

	// Target parent is still refused by its own tripped reason and keeps its one
	// FinalReport synthesis grant intact.
	if err := g.AllowContext(targetParent); err == nil || !strings.Contains(err.Error(), "turn budget of 3") {
		t.Fatalf("target AllowContext = %v, want turn budget of 3", err)
	}
	if !g.AllowFinalReportContext(targetParent) {
		t.Error("target parent should receive its one FinalReport grant")
	}
	if g.AllowFinalReportContext(targetParent) {
		t.Error("target parent must not receive a second FinalReport grant")
	}
}

type stubErrAgentCtx struct {
	adkagent.Context
	err  error
	vals context.Context
}

func (c stubErrAgentCtx) Err() error { return c.err }
func (c stubErrAgentCtx) Value(key any) any {
	if c.vals != nil {
		return c.vals.Value(key)
	}
	return nil
}

func TestCancelBeforeToolCallback_RefusesDeadContext(t *testing.T) {
	t.Parallel()
	var runs atomic.Int32
	ping := newPingTool(t, &runs)
	retTool, err := functiontool.New(functiontool.Config{Name: "return_result", Description: "return"}, func(_ adkagent.Context, _ struct{}) (struct{}, error) {
		return struct{}{}, nil
	})
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	if res, err := cancelBeforeToolCallback(stubErrAgentCtx{}, ping, nil); res != nil || err != nil {
		t.Fatalf("live ctx = (%v, %v), want (nil, nil)", res, err)
	}
	if res, err := cancelBeforeToolCallback(stubErrAgentCtx{err: context.Canceled}, ping, nil); res != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx = (%v, %v), want (nil, context.Canceled)", res, err)
	}
	// Ordinary/exploratory tool on DeadlineExceeded must be refused even without turnStopped.
	if res, err := cancelBeforeToolCallback(stubErrAgentCtx{err: context.DeadlineExceeded}, ping, nil); res != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ordinary tool on deadline ctx = (%v, %v), want (nil, context.DeadlineExceeded)", res, err)
	}
	// Exempt completion tool on DeadlineExceeded (without consumer stop) must be allowed
	// so MaxWallclock-deferred return_result/finish_task can still bank DoneDetail.
	exemptCtx := stubErrAgentCtx{
		err:  context.DeadlineExceeded,
		vals: WithDeadlineExemptTools(context.Background(), "return_result"),
	}
	if res, err := cancelBeforeToolCallback(exemptCtx, retTool, nil); res != nil || err != nil {
		t.Fatalf("exempt tool on deadline ctx = (%v, %v), want (nil, nil)", res, err)
	}
	// Ordinary tool on the same DeadlineExceeded ctx with exempt completion tools must still be refused.
	if res, err := cancelBeforeToolCallback(exemptCtx, ping, nil); res != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("non-exempt tool on deadline ctx = (%v, %v), want (nil, context.DeadlineExceeded)", res, err)
	}
	// Exempt completion tool on Canceled or with turnStopped must still be refused.
	var stopped atomic.Bool
	stopped.Store(true)
	stoppedExemptCtx := stubErrAgentCtx{
		err:  context.DeadlineExceeded,
		vals: withTurnStopped(WithDeadlineExemptTools(context.Background(), "return_result"), &stopped),
	}
	if res, err := cancelBeforeToolCallback(stoppedExemptCtx, retTool, nil); res != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("exempt tool with turnStopped = (%v, %v), want (nil, context.DeadlineExceeded)", res, err)
	}
}
