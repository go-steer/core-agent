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

package approval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/plugin"
	"google.golang.org/adk/v2/runner"
	adksession "google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/adk/v2/tool/toolconfirmation"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

type deferredTestPrompter struct {
	mu       sync.Mutex
	decision permissions.Decision
	calls    int
	onAsk    func(permissions.PromptRequest)
}

func (p *deferredTestPrompter) AskApproval(_ context.Context, req permissions.PromptRequest) (permissions.Decision, error) {
	p.mu.Lock()
	p.calls++
	d := p.decision
	cb := p.onAsk
	p.mu.Unlock()
	if cb != nil {
		cb(req)
	}
	return d, nil
}

func (p *deferredTestPrompter) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

type deferredStubApprover struct {
	mu      sync.Mutex
	verdict permissions.Verdict
	calls   int
}

func (a *deferredStubApprover) Judge(_ context.Context, _ permissions.ApproverRequest) (permissions.Verdict, error) {
	a.mu.Lock()
	a.calls++
	v := a.verdict
	a.mu.Unlock()
	return v, nil
}

type deferredApproverCtx struct {
	task string
}

func (c deferredApproverCtx) Task() string                                             { return c.task }
func (c deferredApproverCtx) RecentCalls() []permissions.ApproverCall                  { return nil }
func (c deferredApproverCtx) Bill(string, *genai.GenerateContentResponseUsageMetadata) {}
func (c deferredApproverCtx) CeilingReached() bool                                     { return false }
func (c deferredApproverCtx) Audit(permissions.ApproverAudit)                          {}

// TestDeferredMutation_EnforcesPriorStateCaptureAfterLiveAuthorization verifies
// Thread 9: in ModeAsk with a live prompter, write_file returns OnMutationDefer
// from RuntimePolicyResolver, runs live inner authorization first, and MUST
// enforce configured prior-state capture after authorization and before tool
// dispatch (recording prior state on success, refusing dispatch on capture
// failure, and skipping capture when the live operator denies).
func TestDeferredMutation_EnforcesPriorStateCaptureAfterLiveAuthorization(t *testing.T) {
	t.Parallel()

	runWriteCase := func(t *testing.T, decision permissions.Decision, captureErr error) (
		fileBody string,
		fileExists bool,
		order []string,
		promptCalls int,
		state map[string]any,
		responses []map[string]any,
	) {
		t.Helper()
		dir := t.TempDir()
		target := filepath.Join(dir, "config.txt")
		if err := os.WriteFile(target, []byte("before\n"), 0o644); err != nil {
			t.Fatalf("seed file: %v", err)
		}

		var mu sync.Mutex
		record := func(step string) {
			mu.Lock()
			order = append(order, step)
			mu.Unlock()
		}

		prompter := &deferredTestPrompter{
			decision: decision,
			onAsk:    func(permissions.PromptRequest) { record("prompt") },
		}
		cfg := config.DefaultConfig()
		cfg.Permissions.Mode = config.PermissionModeAsk
		cfg.PathScope.AllowPaths = []config.PathScopeAllowEntry{{Path: dir, Access: "rw"}}
		gate, err := permissions.FromConfig(cfg, dir, "", prompter)
		if err != nil {
			t.Fatalf("permissions.FromConfig: %v", err)
		}
		type writeArgs struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		writeTool, err := functiontool.New(functiontool.Config{
			Name:        "write_file",
			Description: "writes a file on disk",
		}, func(tctx adkagent.Context, in writeArgs) (map[string]any, error) {
			if err := gate.CheckFileWriteWithArgs(tctx, "write_file", in.Path, in); err != nil {
				return nil, err
			}
			if err := os.WriteFile(in.Path, []byte(in.Content), 0o644); err != nil {
				return nil, err
			}
			return map[string]any{"status": "wrote " + in.Path}, nil
		})
		if err != nil {
			t.Fatalf("functiontool.New(write_file): %v", err)
		}

		captures := &CaptureRules{
			For: func(name string) (*Capture, error) {
				if name != "write_file" {
					return nil, nil
				}
				return &Capture{
					Read:     "read_file",
					ArgsFrom: map[string]string{"path": "path"},
				}, nil
			},
			Read: func(_ adkagent.Context, _ string, args map[string]any) (map[string]any, error) {
				record("capture")
				if captureErr != nil {
					return nil, captureErr
				}
				raw, rerr := os.ReadFile(args["path"].(string))
				if rerr != nil {
					return nil, rerr
				}
				return map[string]any{"content": string(raw)}, nil
			},
			Now: fixedClock(t),
		}

		appPlugin, err := NewPlugin(Config{
			Policy:   OnMutationRequireApproval,
			Mutating: func(name string) bool { return name == "write_file" },
			Gate:     gate,
			Captures: captures,
			Workload: "capture-defer-test",
		}, WithPolicyResolver(RuntimePolicyResolver(gate, nil)))
		if err != nil {
			t.Fatalf("NewPlugin: %v", err)
		}

		m := &scriptedModel{name: "capture-defer", calls: []*model.LLMResponse{
			{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromFunctionCall("write_file", map[string]any{
						"path":    target,
						"content": "after\n",
					})},
				},
			},
			{Content: genai.NewContentFromText("done", genai.RoleModel)},
		}}
		a, err := llmagent.New(llmagent.Config{
			Name:  "writer",
			Model: m,
			Tools: []tool.Tool{writeTool},
		})
		if err != nil {
			t.Fatalf("llmagent.New: %v", err)
		}
		svc := adksession.InMemoryService()
		r, err := runner.New(runner.Config{
			AppName:           "test-app",
			Agent:             a,
			SessionService:    svc,
			PluginConfig:      runner.PluginConfig{Plugins: []*plugin.Plugin{appPlugin}},
			AutoCreateSession: true,
		})
		if err != nil {
			t.Fatalf("runner.New: %v", err)
		}

		ctx := context.Background()
		for ev, rerr := range r.Run(ctx, "alice", "sess-cap", genai.NewContentFromText("edit config.txt", genai.RoleUser), adkagent.RunConfig{}) {
			if rerr != nil {
				t.Fatalf("runner.Run: %v", rerr)
			}
			if ev != nil && ev.Content != nil {
				for _, p := range ev.Content.Parts {
					if p != nil && p.FunctionResponse != nil {
						responses = append(responses, p.FunctionResponse.Response)
					}
				}
			}
		}
		gotResp, gerr := svc.Get(ctx, &adksession.GetRequest{AppName: "test-app", UserID: "alice", SessionID: "sess-cap"})
		if gerr != nil {
			t.Fatalf("svc.Get: %v", gerr)
		}
		state = map[string]any{}
		for k, v := range gotResp.Session.State().All() {
			state[k] = v
		}
		raw, rerr := os.ReadFile(target)
		return string(raw), rerr == nil, order, prompter.count(), state, responses
	}

	t.Run("live_approve_captures_before_write_without_double_prompt", func(t *testing.T) {
		t.Parallel()
		body, exists, order, prompts, state, _ := runWriteCase(t, permissions.DecisionAllowOnce, nil)
		if !exists || body != "after\n" {
			t.Fatalf("target file = (%q, exists=%v), want %q", body, exists, "after\n")
		}
		if prompts != 1 {
			t.Fatalf("live prompt count = %d, want 1 (no double prompt)", prompts)
		}
		if len(order) != 2 || order[0] != "prompt" || order[1] != "capture" {
			t.Fatalf("order = %v, want [prompt capture]", order)
		}
		rec := wantOneCapture(t, state)
		if rec.Prior["content"] != "before\n" {
			t.Fatalf("captured prior content = %v, want %q (capture must run before write_file)", rec.Prior["content"], "before\n")
		}
	})

	t.Run("live_approve_capture_failure_blocks_write", func(t *testing.T) {
		t.Parallel()
		body, _, order, prompts, _, responses := runWriteCase(t, permissions.DecisionAllowOnce, errors.New("read failed"))
		if body != "before\n" {
			t.Fatalf("target file modified to %q despite capture failure, want %q", body, "before\n")
		}
		if prompts != 1 {
			t.Fatalf("live prompt count = %d, want 1", prompts)
		}
		if len(order) != 2 || order[0] != "prompt" || order[1] != "capture" {
			t.Fatalf("order = %v, want [prompt capture]", order)
		}
		var sawCaptureFailed bool
		for _, r := range responses {
			if r["error"] == "capture_failed" {
				sawCaptureFailed = true
			}
		}
		if !sawCaptureFailed {
			t.Fatalf("responses = %+v, want capture_failed refusal", responses)
		}
	})

	t.Run("live_deny_skips_capture_and_blocks_write", func(t *testing.T) {
		t.Parallel()
		body, _, order, prompts, state, _ := runWriteCase(t, permissions.DecisionDeny, nil)
		if body != "before\n" {
			t.Fatalf("target file modified to %q despite operator deny, want %q", body, "before\n")
		}
		if prompts != 1 {
			t.Fatalf("live prompt count = %d, want 1", prompts)
		}
		if len(order) != 1 || order[0] != "prompt" {
			t.Fatalf("order = %v, want [prompt] (capture must not run on denied call)", order)
		}
		if recs := captureRecords(t, state); len(recs) != 0 {
			t.Fatalf("expected 0 capture records on denied call, got %+v", recs)
		}
	})
}

// TestRuntimePolicy_ModeAutoEscalationBranches verifies Thread 10 across all
// four ModeAuto outcomes:
//  1. Model approval executes in-turn without parking.
//  2. Explicit escalation:"refuse" refuses without parking.
//  3. Escalation with a live prompter prompts live and executes without parking.
//  4. Escalation with no prompter durably parks via adk_request_confirmation
//     instead of failing with ErrNoPrompter.
func TestRuntimePolicy_ModeAutoEscalationBranches(t *testing.T) {
	t.Parallel()

	runAutoCase := func(t *testing.T, verdict permissions.Verdict, refuseEscalation bool, prompter permissions.Prompter) (
		execCount int32,
		confID string,
		responses []map[string]any,
	) {
		t.Helper()
		eligible, err := permissions.NewPolicy([]string{"mutate_auto:*"}, nil)
		if err != nil {
			t.Fatalf("NewPolicy: %v", err)
		}
		approver := &deferredStubApprover{verdict: verdict}
		gate := permissions.New(permissions.Options{
			Mode:                 permissions.ModeAuto,
			Approver:             approver,
			AutoEligible:         eligible,
			AutoRefuseEscalation: refuseEscalation,
			ApprovalTimeout:      time.Minute,
			Prompter:             prompter,
		})

		var count atomic.Int32
		type mutArgs struct {
			Target string `json:"target"`
		}
		rawTool, err := functiontool.New(functiontool.Config{
			Name:        "mutate_auto",
			Description: "performs an auto-gated test mutation",
		}, func(tctx adkagent.Context, a mutArgs) (map[string]any, error) {
			if err := gate.CheckGenericWithArgs(tctx, "mutate_auto", a.Target, a); err != nil {
				return nil, err
			}
			n := count.Add(1)
			return map[string]any{"status": "ok", "count": n}, nil
		})
		if err != nil {
			t.Fatalf("functiontool.New: %v", err)
		}

		appPlugin, err := NewPlugin(Config{
			Policy:   OnMutationRequireApproval,
			Mutating: func(name string) bool { return name == "mutate_auto" },
			Gate:     gate,
			Workload: "auto-test",
		}, WithPolicyResolver(RuntimePolicyResolver(gate, nil)))
		if err != nil {
			t.Fatalf("NewPlugin: %v", err)
		}

		m := &scriptedModel{name: "auto-model", calls: []*model.LLMResponse{
			{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromFunctionCall("mutate_auto", map[string]any{
						"target": "prod",
					})},
				},
			},
			{Content: genai.NewContentFromText("done", genai.RoleModel)},
		}}
		a, err := llmagent.New(llmagent.Config{
			Name:  "auto_worker",
			Model: m,
			Tools: []tool.Tool{rawTool},
		})
		if err != nil {
			t.Fatalf("llmagent.New: %v", err)
		}
		svc := adksession.InMemoryService()
		r, err := runner.New(runner.Config{
			AppName:           "test-app",
			Agent:             a,
			SessionService:    svc,
			PluginConfig:      runner.PluginConfig{Plugins: []*plugin.Plugin{appPlugin}},
			AutoCreateSession: true,
		})
		if err != nil {
			t.Fatalf("runner.New: %v", err)
		}

		ctx := permissions.WithApproverContext(context.Background(), deferredApproverCtx{task: "deploy prod"})
		for ev, rerr := range r.Run(ctx, "alice", "sess-auto", genai.NewContentFromText("run mutation", genai.RoleUser), adkagent.RunConfig{}) {
			if rerr != nil {
				t.Fatalf("runner.Run: %v", rerr)
			}
			if ev == nil || ev.Content == nil {
				continue
			}
			for _, p := range ev.Content.Parts {
				if p == nil {
					continue
				}
				if p.FunctionCall != nil && p.FunctionCall.Name == toolconfirmation.FunctionCallName {
					confID = p.FunctionCall.ID
				}
				if p.FunctionResponse != nil {
					responses = append(responses, p.FunctionResponse.Response)
				}
			}
		}
		return count.Load(), confID, responses
	}

	t.Run("model_approve_executes_without_parking", func(t *testing.T) {
		t.Parallel()
		execs, confID, _ := runAutoCase(t, permissions.Verdict{Outcome: permissions.VerdictAllow, Model: "approver-1"}, false, nil)
		if execs != 1 {
			t.Fatalf("execCount = %d, want 1", execs)
		}
		if confID != "" {
			t.Fatalf("unexpected durable park %q on model approval", confID)
		}
	})

	t.Run("escalation_refuse_denies_without_parking", func(t *testing.T) {
		t.Parallel()
		execs, confID, responses := runAutoCase(t, permissions.Verdict{Outcome: permissions.VerdictEscalate, Reason: "risky", Model: "approver-1"}, true, nil)
		if execs != 0 {
			t.Fatalf("execCount = %d, want 0", execs)
		}
		if confID != "" {
			t.Fatalf("unexpected durable park %q under escalation:refuse", confID)
		}
		var sawRefused bool
		for _, r := range responses {
			if msg, _ := r["error"].(string); strings.Contains(msg, permissions.ErrEscalationRefused.Error()) {
				sawRefused = true
			}
		}
		if !sawRefused {
			t.Fatalf("responses = %+v, want ErrEscalationRefused denial", responses)
		}
	})

	t.Run("escalation_with_live_prompter_prompts_live_without_parking", func(t *testing.T) {
		t.Parallel()
		prompter := &deferredTestPrompter{decision: permissions.DecisionAllowOnce}
		execs, confID, _ := runAutoCase(t, permissions.Verdict{Outcome: permissions.VerdictEscalate, Reason: "needs human", Model: "approver-1"}, false, prompter)
		if execs != 1 {
			t.Fatalf("execCount = %d, want 1", execs)
		}
		if confID != "" {
			t.Fatalf("unexpected durable park %q when live prompter answered", confID)
		}
		if prompter.count() != 1 {
			t.Fatalf("live prompter calls = %d, want 1", prompter.count())
		}
	})

	t.Run("escalation_without_prompter_parks_durably_instead_of_ErrNoPrompter", func(t *testing.T) {
		t.Parallel()
		execs, confID, responses := runAutoCase(t, permissions.Verdict{Outcome: permissions.VerdictEscalate, Reason: "needs human", Model: "approver-1"}, false, nil)
		if execs != 0 {
			t.Fatalf("execCount = %d, want 0", execs)
		}
		if confID == "" {
			t.Fatalf("expected durable confirmation park when ModeAuto escalates without prompter; responses=%+v", responses)
		}
		for _, r := range responses {
			if msg, _ := r["error"].(string); strings.Contains(msg, permissions.ErrNoPrompter.Error()) {
				t.Fatalf("ModeAuto escalation returned ErrNoPrompter instead of parking durably: %+v", responses)
			}
		}
	})
}

// TestDeferredMutation_UnhandledToolParksCaptureAndToolErrors pins Findings 4 & 5:
//   - When CheckDeferredMutatingCall returns handled=false (e.g. runtime-keyed
//     vcs_publish) and a capture rule is configured, prior-state capture MUST NOT
//     run before authorization — the call falls through to durable parking.
//   - When no capture rule is configured and the runtime-keyed tool's own gate
//     check escalates in ModeAuto with ErrNoPrompter, OnToolErrorCallback catches
//     it and durably parks the call instead of surfacing ErrNoPrompter.
func TestDeferredMutation_UnhandledToolParksCaptureAndToolErrors(t *testing.T) {
	t.Parallel()
	ctx := permissions.WithApproverContext(context.Background(), deferredApproverCtx{task: "publish fix"})

	runCase := func(t *testing.T, withCapture bool) (captureCalls, toolExecs int32, confID string) {
		t.Helper()
		var capCount, execCount atomic.Int32
		eligible, err := permissions.NewPolicy([]string{"vcs_publish:*"}, nil)
		if err != nil {
			t.Fatalf("NewPolicy: %v", err)
		}
		gate := permissions.New(permissions.Options{
			Mode:         permissions.ModeAuto,
			AutoEligible: eligible,
			Approver: &deferredStubApprover{verdict: permissions.Verdict{
				Outcome: permissions.VerdictEscalate,
				Reason:  "requires human review",
				Model:   "approver-1",
			}},
		})
		vcsTool, err := functiontool.New(functiontool.Config{
			Name:        "vcs_publish",
			Description: "test runtime-keyed vcs_publish",
		}, func(tctx adkagent.Context, args struct {
			Branch string `json:"branch"`
		}) (map[string]any, error) {
			if gerr := gate.CheckGenericWithArgs(tctx, "vcs_publish", "org/repo:"+args.Branch, map[string]any{
				"branch": args.Branch,
				"diff":   "+live diff",
			}); gerr != nil {
				return nil, gerr
			}
			execCount.Add(1)
			return map[string]any{"ok": true}, nil
		})
		if err != nil {
			t.Fatalf("functiontool.New: %v", err)
		}
		var captures *CaptureRules
		if withCapture {
			captures = &CaptureRules{
				For: func(toolName string) (*Capture, error) {
					if toolName == "vcs_publish" {
						return &Capture{Read: "read_branch"}, nil
					}
					return nil, nil
				},
				Read: func(adkagent.Context, string, map[string]any) (map[string]any, error) {
					capCount.Add(1)
					return map[string]any{"head": "abc"}, nil
				},
			}
		}
		p, err := New(Config{
			Policy:         OnMutationRequireApproval,
			PolicyResolver: RuntimePolicyResolver(gate, nil),
			Mutating:       func(name string) bool { return name == "vcs_publish" },
			Gate:           gate,
			Captures:       captures,
		})
		if err != nil {
			t.Fatalf("approval.New: %v", err)
		}
		m := &scriptedModel{name: "vcs-model", calls: []*model.LLMResponse{
			{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromFunctionCall("vcs_publish", map[string]any{
						"branch": "agent/fix",
					})},
				},
				TurnComplete: true,
			},
			{Content: genai.NewContentFromText("parked", genai.RoleModel), TurnComplete: true},
		}}
		a, err := llmagent.New(llmagent.Config{Name: "test_agent", Model: m, Tools: []tool.Tool{vcsTool}})
		if err != nil {
			t.Fatalf("llmagent.New: %v", err)
		}
		svc := adksession.InMemoryService()
		if _, err := svc.Create(ctx, &adksession.CreateRequest{AppName: "app", UserID: "u", SessionID: "s"}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		r, err := runner.New(runner.Config{
			AppName:        "app",
			Agent:          a,
			SessionService: svc,
			PluginConfig:   runner.PluginConfig{Plugins: []*plugin.Plugin{p}},
		})
		if err != nil {
			t.Fatalf("runner.New: %v", err)
		}
		for ev, rerr := range r.Run(ctx, "u", "s", genai.NewContentFromText("publish", genai.RoleUser), adkagent.RunConfig{}) {
			if rerr != nil {
				t.Fatalf("runner.Run: %v", rerr)
			}
			if ev == nil || ev.Content == nil {
				continue
			}
			for _, part := range ev.Content.Parts {
				if part != nil && part.FunctionCall != nil && part.FunctionCall.Name == toolconfirmation.FunctionCallName {
					confID = part.FunctionCall.ID
				}
			}
		}
		return capCount.Load(), execCount.Load(), confID
	}

	t.Run("capture_rule_does_not_run_before_auth", func(t *testing.T) {
		t.Parallel()
		caps, execs, confID := runCase(t, true)
		if caps != 0 || execs != 0 || confID == "" {
			t.Fatalf("caps=%d execs=%d confID=%q, want caps=0 execs=0 non-empty confID", caps, execs, confID)
		}
	})

	t.Run("tool_run_ErrNoPrompter_parks_via_OnToolError", func(t *testing.T) {
		t.Parallel()
		_, execs, confID := runCase(t, false)
		if execs != 0 || confID == "" {
			t.Fatalf("execs=%d confID=%q, want execs=0 non-empty confID", execs, confID)
		}
	})
}

// TestDeferredModeAutoRepeatRefusalDoesNotPark verifies that a turn-scoped
// repeat of a no-prompter refusal (which carries permissions.ErrNoPrompter
// for callers classing failures, and matches permissions.IsRepeatRefusal)
// stays refused instead of being parked for operator approval.
func TestDeferredModeAutoRepeatRefusalDoesNotPark(t *testing.T) {
	t.Parallel()

	runRepeatCase := func(t *testing.T, toolName string, toolArgs map[string]any, gate *permissions.Gate, ttool tool.Tool) (parked, sawRepeat bool) {
		t.Helper()
		ctx := permissions.WithApproverContext(context.Background(), deferredApproverCtx{task: "run"})
		p, err := New(Config{
			Policy:         OnMutationRequireApproval,
			PolicyResolver: RuntimePolicyResolver(gate, nil),
			Mutating:       func(name string) bool { return name == toolName },
			Gate:           gate,
		})
		if err != nil {
			t.Fatalf("approval.New: %v", err)
		}
		m := &scriptedModel{name: "repeat-model", calls: []*model.LLMResponse{
			{
				Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromFunctionCall(toolName, toolArgs)},
				},
				TurnComplete: true,
			},
			{Content: genai.NewContentFromText("done", genai.RoleModel), TurnComplete: true},
		}}
		a, err := llmagent.New(llmagent.Config{Name: "test_agent", Model: m, Tools: []tool.Tool{ttool}})
		if err != nil {
			t.Fatalf("llmagent.New: %v", err)
		}
		svc := adksession.InMemoryService()
		if _, err := svc.Create(ctx, &adksession.CreateRequest{AppName: "app", UserID: "u", SessionID: "s"}); err != nil {
			t.Fatalf("Create: %v", err)
		}
		r, err := runner.New(runner.Config{
			AppName:        "app",
			Agent:          a,
			SessionService: svc,
			PluginConfig:   runner.PluginConfig{Plugins: []*plugin.Plugin{p}},
		})
		if err != nil {
			t.Fatalf("runner.New: %v", err)
		}
		for ev, rerr := range r.Run(ctx, "u", "s", genai.NewContentFromText("go", genai.RoleUser), adkagent.RunConfig{}) {
			if rerr != nil {
				t.Fatalf("runner.Run: %v", rerr)
			}
			if ev == nil || ev.Content == nil {
				continue
			}
			for _, part := range ev.Content.Parts {
				if part == nil {
					continue
				}
				if part.FunctionCall != nil && part.FunctionCall.Name == toolconfirmation.FunctionCallName {
					parked = true
				}
				if part.FunctionResponse != nil {
					if msg, _ := part.FunctionResponse.Response["error"].(string); strings.Contains(msg, "not attempted") {
						sawRepeat = true
					}
				}
			}
		}
		return parked, sawRepeat
	}

	t.Run("handleDeferredMutation_refuses_repeat", func(t *testing.T) {
		t.Parallel()
		ctx := permissions.WithApproverContext(context.Background(), deferredApproverCtx{task: "deploy"})
		gate := permissions.New(permissions.Options{
			Mode:            permissions.ModeAuto,
			Approver:        &deferredStubApprover{verdict: permissions.Verdict{Outcome: permissions.VerdictEscalate, Reason: "needs person"}},
			ApprovalTimeout: time.Minute,
		})
		// Arm refusedNoPerson on the gate via a non-deferred check (no require-live),
		// e.g. a subagent sharing the gate without the approval plugin.
		args := map[string]any{"command": "kubectl apply -f prod.yaml"}
		if err := gate.CheckBash(ctx, "kubectl apply -f prod.yaml"); !errors.Is(err, permissions.ErrNoPrompter) {
			t.Fatalf("arming check: got %v, want ErrNoPrompter", err)
		}

		var execCount atomic.Int32
		bashTool, err := functiontool.New(functiontool.Config{
			Name:        "bash",
			Description: "test bash",
		}, func(_ adkagent.Context, _ struct {
			Command string `json:"command"`
		}) (map[string]any, error) {
			execCount.Add(1)
			return map[string]any{"ok": true}, nil
		})
		if err != nil {
			t.Fatalf("functiontool.New: %v", err)
		}

		parked, sawRepeat := runRepeatCase(t, "bash", args, gate, bashTool)
		if parked {
			t.Fatalf("repeat refusal was parked for approval; want refusal without parking")
		}
		if execCount.Load() != 0 {
			t.Fatalf("bash executed %d times, want 0", execCount.Load())
		}
		if !sawRepeat {
			t.Fatalf("expected repeat refusal error in tool response")
		}
	})

	t.Run("onToolError_refuses_repeat", func(t *testing.T) {
		t.Parallel()
		ctx := permissions.WithApproverContext(context.Background(), deferredApproverCtx{task: "publish"})
		gate := permissions.New(permissions.Options{
			Mode:            permissions.ModeAuto,
			Approver:        &deferredStubApprover{verdict: permissions.Verdict{Outcome: permissions.VerdictEscalate, Reason: "needs person"}},
			ApprovalTimeout: time.Minute,
		})
		if err := gate.CheckGeneric(ctx, "vcs_publish", "org/repo:agent/fix"); !errors.Is(err, permissions.ErrNoPrompter) {
			t.Fatalf("arming check: got %v, want ErrNoPrompter", err)
		}

		var execCount atomic.Int32
		vcsTool, err := functiontool.New(functiontool.Config{
			Name:        "vcs_publish",
			Description: "test runtime-keyed vcs_publish",
		}, func(tctx adkagent.Context, args struct {
			Branch string `json:"branch"`
		}) (map[string]any, error) {
			if gerr := gate.CheckGeneric(tctx, "vcs_publish", "org/repo:"+args.Branch); gerr != nil {
				return nil, gerr
			}
			execCount.Add(1)
			return map[string]any{"ok": true}, nil
		})
		if err != nil {
			t.Fatalf("functiontool.New: %v", err)
		}

		parked, sawRepeat := runRepeatCase(t, "vcs_publish", map[string]any{"branch": "agent/fix"}, gate, vcsTool)
		if parked {
			t.Fatalf("repeat refusal was parked via OnToolError; want refusal without parking")
		}
		if execCount.Load() != 0 {
			t.Fatalf("vcs_publish executed %d times, want 0", execCount.Load())
		}
		if !sawRepeat {
			t.Fatalf("expected repeat refusal error in tool response")
		}
	})
}
