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

package agentic

import (
	"context"
	"iter"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/internal/testutil"
	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/models"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// stubTool is a no-op tool.Tool used as a placeholder in
// InnerTools — the agentic constructors check the slice is non-
// empty but never invoke the tools at construction time.
type stubTool struct{ name string }

func (s stubTool) Name() string          { return s.name }
func (s stubTool) Description() string   { return "stub for tests" }
func (s stubTool) IsLongRunning() bool   { return false }
func (s stubTool) Confirmation() *string { return nil }

// stubLLM is a minimal adkmodel.LLM that returns one canned
// response — enough to construct an agent.Agent via agent.New for
// the AgentGetter wiring.
type stubLLM struct {
	mu       sync.Mutex
	response string
}

func (l *stubLLM) Name() string { return "stub" }

func (l *stubLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.mu.Lock()
	resp := l.response
	l.mu.Unlock()
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{
			Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: resp}}},
			TurnComplete: true,
		}, nil)
	}
}

func (*stubLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func newTestAgent(t *testing.T) *agent.Agent {
	t.Helper()
	a, err := agent.New(&stubLLM{response: "ok"})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	return a
}

func okOpts(t *testing.T) AgenticToolOpts {
	t.Helper()
	a := newTestAgent(t)
	return AgenticToolOpts{
		AgentGetter: func() *agent.Agent { return a },
		InnerTools:  []tool.Tool{stubTool{name: "read_file"}},
	}
}

// --- name + description sanity ---

func TestAgenticReadFile_NameAndDescription(t *testing.T) {
	t.Parallel()
	tl := AgenticReadFile(okOpts(t))
	if tl.Name() != "agentic_read_file" {
		t.Errorf("Name = %q, want agentic_read_file", tl.Name())
	}
	if !strings.Contains(tl.Description(), "INSTEAD OF read_file") {
		t.Errorf("Description missing 'INSTEAD OF read_file' steer:\n%s", tl.Description())
	}
}

func TestAgenticFetchURL_NameAndDescription(t *testing.T) {
	t.Parallel()
	opts := okOpts(t)
	opts.InnerTools = []tool.Tool{stubTool{name: "fetch_url"}}
	tl := AgenticFetchURL(opts)
	if tl.Name() != "agentic_fetch_url" {
		t.Errorf("Name = %q, want agentic_fetch_url", tl.Name())
	}
	if !strings.Contains(tl.Description(), "INSTEAD OF fetch_url") {
		t.Errorf("Description missing 'INSTEAD OF fetch_url' steer")
	}
}

func TestAgenticGrep_NameAndDescription(t *testing.T) {
	t.Parallel()
	opts := okOpts(t)
	opts.InnerTools = []tool.Tool{stubTool{name: "grep"}, stubTool{name: "read_file"}}
	tl := AgenticGrep(opts)
	if tl.Name() != "agentic_grep" {
		t.Errorf("Name = %q, want agentic_grep", tl.Name())
	}
	if !strings.Contains(tl.Description(), "INSTEAD OF grep") {
		t.Errorf("Description missing 'INSTEAD OF grep' steer")
	}
}

func TestAgenticResearch_NameAndDescription(t *testing.T) {
	t.Parallel()
	opts := okOpts(t)
	opts.InnerTools = []tool.Tool{
		stubTool{name: "read_file"},
		stubTool{name: "grep"},
		stubTool{name: "list_dir"},
		stubTool{name: "glob"},
	}
	tl := AgenticResearch(opts)
	if tl.Name() != "agentic_research" {
		t.Errorf("Name = %q, want agentic_research", tl.Name())
	}
	if !strings.Contains(tl.Description(), "open-ended question") {
		t.Errorf("Description missing 'open-ended question' framing")
	}
}

// All four descriptions must carry the anti-verify framing from
// #59: the "Treat the digest as authoritative" + "DO NOT re-X" +
// "NOT IN ADDITION TO" trio. Without this, frontier models tend to
// pair an agentic_* call with a verifying bare-tool call (read_file
// after agentic_read_file, etc.), defeating the wrapper's
// context-savings purpose. The smoke that produced #59 found this
// pattern on Gemini 3 Pro; the description strengthening is the
// fix. If you're loosening any of these phrases, surface that as
// a deliberate design change in the PR — the wording is load-
// bearing.
func TestAgenticTools_DescriptionsDiscourageBareToolVerify(t *testing.T) {
	t.Parallel()
	opts := okOpts(t)
	cases := []struct {
		name string
		tool tool.Tool
	}{
		{"agentic_read_file", AgenticReadFile(opts)},
		{"agentic_fetch_url", AgenticFetchURL(AgenticToolOpts{
			AgentGetter: opts.AgentGetter,
			InnerTools:  []tool.Tool{stubTool{name: "fetch_url"}},
		})},
		{"agentic_grep", AgenticGrep(AgenticToolOpts{
			AgentGetter: opts.AgentGetter,
			InnerTools:  []tool.Tool{stubTool{name: "grep"}, stubTool{name: "read_file"}},
		})},
		{"agentic_research", AgenticResearch(AgenticToolOpts{
			AgentGetter: opts.AgentGetter,
			InnerTools: []tool.Tool{
				stubTool{name: "read_file"}, stubTool{name: "grep"},
				stubTool{name: "list_dir"}, stubTool{name: "glob"},
			},
		})},
	}
	wantPhrases := []string{
		"authoritative",   // digest framing
		"NOT IN ADDITION", // explicit forbiddance of pairing with bare tool
		"DO NOT",          // capitalized warning
		"narrower",        // recommended remedy when the digest doesn't cover something
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			desc := tc.tool.Description()
			for _, phrase := range wantPhrases {
				if !strings.Contains(desc, phrase) {
					t.Errorf("description missing required phrase %q:\n%s", phrase, desc)
				}
			}
		})
	}
}

// The rationale for the ban list lives with the list itself, in
// internal/testutil.ModelFacingBans (#909). These four are the fourth
// model-facing tool surface, and the one most steeped in the
// interactive-coding frame it was written for: agentic_grep opened
// "Search the codebase for a pattern" and agentic_research offered
// "what's the convention for Y in this codebase" as an exemplar, on a
// deployment whose only files are YAML manifests.
//
// This runs over the same table as the test above deliberately: the two
// pull in opposite directions — that one requires phrases, this one
// forbids them — and a rewrite that satisfies only one is the drift
// worth catching.
func TestAgenticTools_DescriptionsAreDeploymentNeutral(t *testing.T) {
	t.Parallel()
	opts := okOpts(t)
	cases := []struct {
		name string
		tool tool.Tool
	}{
		{"agentic_read_file", AgenticReadFile(opts)},
		{"agentic_fetch_url", AgenticFetchURL(AgenticToolOpts{
			AgentGetter: opts.AgentGetter,
			InnerTools:  []tool.Tool{stubTool{name: "fetch_url"}},
		})},
		{"agentic_grep", AgenticGrep(AgenticToolOpts{
			AgentGetter: opts.AgentGetter,
			InnerTools:  []tool.Tool{stubTool{name: "grep"}, stubTool{name: "read_file"}},
		})},
		{"agentic_research", AgenticResearch(AgenticToolOpts{
			AgentGetter: opts.AgentGetter,
			InnerTools: []tool.Tool{
				stubTool{name: "read_file"}, stubTool{name: "grep"},
				stubTool{name: "list_dir"}, stubTool{name: "glob"},
			},
		})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			texts, scanned := testutil.ModelFacingText(tc.tool)
			if !scanned {
				t.Errorf("tool %q exposes no arg schema to scan", tc.name)
			}
			for _, text := range texts {
				for _, bad := range testutil.ModelFacingBanViolations(text) {
					t.Errorf("tool %q: %s\n  %s", tc.name, bad, text)
				}
			}
			refs, checked := testutil.UndeclaredArgRefs(tc.tool)
			if !checked {
				t.Errorf("tool %q exposes no arg schema to cross-check its description against", tc.name)
			}
			for _, ref := range refs {
				t.Errorf("tool %q description tells the model to set %q, which it does not declare:\n  %s", tc.name, ref, tc.tool.Description())
			}
		})
	}
}

// --- panic-on-misconfiguration ---

func TestAgenticReadFile_PanicsWithoutAgentGetter(t *testing.T) {
	t.Parallel()
	opts := AgenticToolOpts{
		// AgentGetter intentionally nil
		InnerTools: []tool.Tool{stubTool{name: "read_file"}},
	}
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("expected panic for nil AgentGetter, got none")
		}
		msg, ok := r.(string)
		if !ok {
			t.Fatalf("panic value = %T, want string", r)
		}
		if !strings.Contains(msg, "AgentGetter") {
			t.Errorf("panic msg = %q, want it to mention AgentGetter", msg)
		}
	}()
	_ = AgenticReadFile(opts)
}

func TestAgenticReadFile_PanicsWithoutInnerTools(t *testing.T) {
	t.Parallel()
	opts := AgenticToolOpts{
		AgentGetter: func() *agent.Agent { return nil }, // returning nil is fine; the empty-slice check fires first
		// InnerTools intentionally empty
	}
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("expected panic for empty InnerTools, got none")
		}
		msg, ok := r.(string)
		if !ok {
			t.Fatalf("panic value = %T, want string", r)
		}
		if !strings.Contains(msg, "InnerTools") {
			t.Errorf("panic msg = %q, want it to mention InnerTools", msg)
		}
	}()
	_ = AgenticReadFile(opts)
}

// --- defaults ---

// TestAgenticReadFile_DefaultsTwoTurns confirms the preset sets
// MaxTurns=2 when the caller leaves Budgets zero. We can't read
// the field back off the tool.Tool, so we inspect the closure
// indirectly via reflection-free trickery: re-construct opts with
// MaxTurns explicitly 0 and verify the preset constructor
// modifies the input opts before constructing the tool. (The
// preset takes opts by value, so the only way to verify is to
// poke at the implementation. Lightweight: just check the
// constructor doesn't panic with zero budgets.)
func TestAgenticReadFile_ZeroBudgetsConstructs(t *testing.T) {
	t.Parallel()
	opts := okOpts(t)
	opts.Budgets = agent.SubtaskBudgets{} // explicitly zero
	tl := AgenticReadFile(opts)
	if tl == nil {
		t.Errorf("expected non-nil tool with zero budgets")
	}
}

// --- end-to-end plumbing via a real functiontool dispatch ---
//
// The agenticTool implementation builds a functiontool.New —
// proving the tool is well-formed JSON-schema-wise + accepts the
// expected args. We verify this by serializing the tool through
// functiontool's declaration export. If the args schema or
// handler signature were misaligned, functiontool.New would have
// errored out (we'd see a panic at construction).
//
// This is a smoke test: it doesn't actually fire the subtask, but
// it catches construction-level regressions (e.g., changing
// agenticArgs in a way that breaks JSON schema generation).
func TestAgenticTool_FunctionToolConstruction(t *testing.T) {
	t.Parallel()
	// Verify that functiontool.New is in scope and our handlers
	// don't fail it. AgenticReadFile already does the call;
	// constructing it without panic is the assertion. A nil
	// return from AgenticReadFile would indicate functiontool
	// rejected the handler signature or args type.
	if AgenticReadFile(okOpts(t)) == nil {
		t.Errorf("expected non-nil tool.Tool, got nil")
	}
}

// Compile-time check: keep functiontool imported so a future
// refactor that drops it from agentic.go's import list trips
// this test file too. (The agentic package uses functiontool
// internally — this is a structural canary.)
var _ = functiontool.New[struct{}, struct{}]

type countingProvider struct {
	calls atomic.Int32
	llm   adkmodel.LLM
}

func (p *countingProvider) Name() string { return "counting" }

func (p *countingProvider) Model(_ context.Context, _ string) (adkmodel.LLM, error) {
	p.calls.Add(1)
	return p.llm, nil
}

var _ models.Provider = (*countingProvider)(nil)

// parentCallingAgenticLLM issues two parallel agentic_read_file tool calls on
// its first turn and returns a final text response once their results arrive.
type parentCallingAgenticLLM struct {
	name string
}

func (m *parentCallingAgenticLLM) Name() string { return m.name }

func (m *parentCallingAgenticLLM) GenerateContent(_ context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	hasToolResp := false
	for _, c := range req.Contents {
		if c == nil {
			continue
		}
		for _, p := range c.Parts {
			if p != nil && p.FunctionResponse != nil {
				hasToolResp = true
				break
			}
		}
	}
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if !hasToolResp {
			yield(&adkmodel.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						{FunctionCall: &genai.FunctionCall{ID: "call-1", Name: "agentic_read_file", Args: map[string]any{"request": "read file A"}}},
						{FunctionCall: &genai.FunctionCall{ID: "call-2", Name: "agentic_read_file", Args: map[string]any{"request": "read file B"}}},
					},
				},
				TurnComplete: true,
			}, nil)
			return
		}
		yield(&adkmodel.LLMResponse{
			Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "done"}}},
			TurnComplete: true,
		}, nil)
	}
}

func (*parentCallingAgenticLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

type subtaskEchoLLM struct {
	name string
}

func (m *subtaskEchoLLM) Name() string { return m.name }

func (m *subtaskEchoLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{
			Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "subtask digest"}}},
			TurnComplete: true,
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     100,
				CandidatesTokenCount: 20,
			},
		}, nil)
	}
}

func (*subtaskEchoLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func newReadStubTool(t *testing.T) tool.Tool {
	t.Helper()
	type readArgs struct {
		Path string `json:"path"`
	}
	type readRes struct {
		Content string `json:"content"`
	}
	tl, err := functiontool.New(functiontool.Config{
		Name:        "read_file",
		Description: "stub read_file",
	}, func(_ adkagent.Context, _ readArgs) (readRes, error) {
		return readRes{Content: "hello"}, nil
	})
	if err != nil {
		t.Fatalf("functiontool.New(read_file): %v", err)
	}
	return tl
}

// TestAgenticTool_MultiSessionAndConcurrentRace verifies (#1362):
//  1. Concurrent invocations of a single agentic_* tool instance (both within
//     a turn via parallel read-only tool dispatch and across two concurrent
//     multi-session tenants) initialize resolvedModel without data races.
//  2. A shared agentic_* tool built with an AgentGetter returning nil (the
//     --multi-session --no-repl daemon shape where the startup agentRef is
//     never populated) resolves each calling tenant's *agent.Agent from the
//     turn context (agent.FromContext) so subtasks run and record side usage
//     against the right tenant's session and tracker.
func TestAgenticTool_MultiSessionAndConcurrentRace(t *testing.T) {
	t.Parallel()
	prov := &countingProvider{llm: &subtaskEchoLLM{name: "small-subtask-model"}}
	innerRead := newReadStubTool(t)

	// Shared agentic_read_file built with AgentGetter returning nil,
	// reproducing the multi-session daemon where agentRef is nil forever.
	sharedAgenticRead := AgenticReadFile(AgenticToolOpts{
		AgentGetter:  func() *agent.Agent { return nil },
		Provider:     prov,
		SmallModelID: "small-subtask-model",
		InnerTools:   []tool.Tool{innerRead},
	})

	makeTenant := func(sid string) (*agent.Agent, *usage.Tracker) {
		tr := usage.NewTracker()
		a, err := agent.New(
			&parentCallingAgenticLLM{name: "parent-model"},
			agent.WithTools([]tool.Tool{innerRead, sharedAgenticRead}),
			agent.WithUsageTracker(tr),
			agent.WithSession("user-"+sid, sid),
		)
		if err != nil {
			t.Fatalf("agent.New(%s): %v", sid, err)
		}
		return a, tr
	}

	tenantA, trackerA := makeTenant("tenant-a")
	tenantB, trackerB := makeTenant("tenant-b")

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, a := range []*agent.Agent{tenantA, tenantB} {
		wg.Add(1)
		go func(ag *agent.Agent) {
			defer wg.Done()
			for _, err := range ag.Run(context.Background(), "summarize both files") {
				if err != nil {
					errs <- err
					return
				}
			}
		}(a)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent tenant Run failed: %v", err)
	}

	if got := prov.calls.Load(); got != 1 {
		t.Errorf("Provider.Model calls = %d, want 1 (lazy init must run once under mutex)", got)
	}

	for name, tr := range map[string]*usage.Tracker{"tenant-a": trackerA, "tenant-b": trackerB} {
		byModel := tr.TotalsByModel()
		subTotals, ok := byModel["small-subtask-model"]
		if !ok {
			t.Fatalf("%s: expected small-subtask-model usage in tracker, got %+v", name, byModel)
		}
		if subTotals.Turns != 2 {
			t.Errorf("%s: small-subtask-model turns = %d, want 2 (isolated per tenant)", name, subTotals.Turns)
		}
	}
}
