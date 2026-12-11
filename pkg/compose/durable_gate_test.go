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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/internal/effects"
	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/approval"
	"github.com/go-steer/core-agent/v3/pkg/attach"
	"github.com/go-steer/core-agent/v3/pkg/auth"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/tools"
)

type scriptedGateLLM struct {
	mu    sync.Mutex
	turns []*adkmodel.LLMResponse
	idx   int
}

func (m *scriptedGateLLM) Name() string { return "scripted-gate" }

func (m *scriptedGateLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		m.mu.Lock()
		var resp *adkmodel.LLMResponse
		if m.idx < len(m.turns) {
			resp = m.turns[m.idx]
			m.idx++
		} else {
			resp = &adkmodel.LLMResponse{
				Content: genai.NewContentFromText("done", genai.RoleModel),
			}
		}
		m.mu.Unlock()
		resp.TurnComplete = true
		resp.FinishReason = genai.FinishReasonStop
		yield(resp, nil)
	}
}

func (*scriptedGateLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func newMutateCallResponse(callID, toolName string, args map[string]any) *adkmodel.LLMResponse {
	return &adkmodel.LLMResponse{
		Content: &genai.Content{
			Role: genai.RoleModel,
			Parts: []*genai.Part{{
				FunctionCall: &genai.FunctionCall{
					ID:   callID,
					Name: toolName,
					Args: args,
				},
			}},
		},
	}
}

func newCountingMutateTool(t *testing.T, name string, count *atomic.Int32) adktool.Tool {
	t.Helper()
	type args struct {
		Target string `json:"target"`
	}
	tl, err := functiontool.New(functiontool.Config{
		Name:        name,
		Description: "performs a test mutation",
	}, func(_ adkagent.Context, a args) (map[string]any, error) {
		n := count.Add(1)
		return map[string]any{"status": "mutated", "target": a.Target, "count": n}, nil
	})
	if err != nil {
		t.Fatalf("functiontool.New(%s): %v", name, err)
	}
	return tl
}

func openComposeTestEventLog(t *testing.T) *eventlog.Handle {
	t.Helper()
	h, err := eventlog.Open(context.Background(), sqlite.Open(filepath.Join(t.TempDir(), "sessions.db")))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func collectPluginNames(a *agent.Agent) []string {
	ps := a.Plugins()
	names := make([]string, 0, len(ps))
	for _, p := range ps {
		if p != nil {
			names = append(names, p.Name())
		}
	}
	return names
}

func confirmationContent(interruptID string, verdict approval.Verdict) *genai.Content {
	return &genai.Content{
		Role: genai.RoleUser,
		Parts: []*genai.Part{{
			FunctionResponse: &genai.FunctionResponse{
				ID:       interruptID,
				Name:     "adk_request_confirmation",
				Response: approval.ConfirmationResponse(verdict),
			},
		}},
	}
}

// TestReproduceAgent_WiresOutboxAndDurableWriteGateInOrder exercises the
// multi-session daemon production factory end-to-end: settled plugin order,
// durable park + NotifyPark when no /perms/stream subscriber is attached,
// eviction-safe resume executing once + persisting Decision, outbox replay on
// duplicate call ID, and ambiguous_prior_effect refusal until AckEffects.
func TestReproduceAgent_WiresOutboxAndDurableWriteGateInOrder(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	h := openComposeTestEventLog(t)
	var execCount atomic.Int32
	mutateTool := newCountingMutateTool(t, "mutate_cluster", &execCount)

	var parkedNotices []approval.ParkNotice
	var noticeMu sync.Mutex
	llm := &scriptedGateLLM{turns: []*adkmodel.LLMResponse{
		newMutateCallResponse("call-1", "mutate_cluster", map[string]any{"target": "prod"}),
		{Content: genai.NewContentFromText("parked", genai.RoleModel)},
		{Content: genai.NewContentFromText("applied", genai.RoleModel)},
	}}
	deps := SessionFactoryDeps{
		DaemonCtx:      ctx,
		Model:          llm,
		Template:       permissions.New(permissions.Options{Mode: permissions.ModeAsk}),
		EventlogHandle: h,
		BuiltinTools:   []adktool.Tool{mutateTool},
		NotifyPark: func(_ context.Context, n approval.ParkNotice) {
			noticeMu.Lock()
			parkedNotices = append(parkedNotices, n)
			noticeMu.Unlock()
		},
	}

	ad, cancelA, err := ReproduceAgent(deps, auth.Anonymous, "sid-gate", "created")
	if err != nil {
		t.Fatalf("ReproduceAgent: %v", err)
	}
	wantPlugins := []string{"mast-effects-outbox", approval.PluginName}
	if got := collectPluginNames(ad.Agent()); !slices.Equal(got, wantPlugins) {
		t.Fatalf("plugins = %v, want %v", got, wantPlugins)
	}

	for _, rerr := range ad.Agent().Run(ctx, "mutate prod") {
		if rerr != nil {
			t.Fatalf("Run turn 1: %v", rerr)
		}
	}
	if execCount.Load() != 0 {
		t.Fatalf("execCount = %d, want 0 (unapproved mutation executed)", execCount.Load())
	}
	noticeMu.Lock()
	gotNotices := len(parkedNotices)
	noticeMu.Unlock()
	if gotNotices != 1 || parkedNotices[0].Tool != "mutate_cluster" {
		t.Fatalf("NotifyPark notices = %+v, want 1 notice for mutate_cluster", parkedNotices)
	}

	parks, err := h.ListParks(ctx, agent.DefaultAppName, auth.Anonymous.Identity, "sid-gate")
	if err != nil {
		t.Fatalf("ListParks: %v", err)
	}
	if len(parks) != 1 || len(parks[0].Pending) != 1 || parks[0].Awaiting != eventlog.AwaitingApproval {
		t.Fatalf("ListParks = %+v, want 1 approval park", parks)
	}
	interruptID := parks[0].Pending[0].InterruptID
	cancelA()

	// Reproduce the session after eviction and resume with approval.
	ad2, cancelB, err := ReproduceAgent(deps, auth.Anonymous, "sid-gate", "reopened")
	if err != nil {
		t.Fatalf("ReproduceAgent (reopened): %v", err)
	}
	t.Cleanup(cancelB)

	approve := confirmationContent(interruptID, approval.Verdict{
		Verdict:  approval.OutcomeApprove,
		Scope:    approval.ScopeOnce,
		Approver: "oncall@example.com",
	})
	for _, rerr := range ad2.Agent().RunContent(ctx, approve) {
		if rerr != nil {
			t.Fatalf("RunContent approve: %v", rerr)
		}
	}
	if execCount.Load() != 1 {
		t.Fatalf("execCount after approve = %d, want 1", execCount.Load())
	}
	decisions, err := h.Decisions.ListDecisions(ctx, "sid-gate")
	if err != nil {
		t.Fatalf("ListDecisions: %v", err)
	}
	if len(decisions) != 1 || decisions[0].Approver != "oncall@example.com" {
		t.Fatalf("decisions = %+v, want 1 decision by oncall@example.com", decisions)
	}

	// Replaying the already-completed call ID must answer from the outbox without re-executing.
	llm.mu.Lock()
	llm.turns = append(llm.turns,
		newMutateCallResponse("call-1", "mutate_cluster", map[string]any{"target": "prod"}),
		&adkmodel.LLMResponse{Content: genai.NewContentFromText("replayed", genai.RoleModel)},
	)
	llm.mu.Unlock()
	for _, rerr := range ad2.Agent().Run(ctx, "retry call-1") {
		if rerr != nil {
			t.Fatalf("Run replay: %v", rerr)
		}
	}
	if execCount.Load() != 1 {
		t.Fatalf("execCount after duplicate call-1 = %d, want 1 (outbox replay failed)", execCount.Load())
	}
}

// TestReproduceAgent_DanglingIntentRefusesUntilAckEffects verifies that the
// wired effects outbox blocks new mutations with ambiguous_prior_effect when a
// session has an unacknowledged dangling mutating call, and resumes once
// AckEffects is recorded.
func TestReproduceAgent_DanglingIntentRefusesUntilAckEffects(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	h := openComposeTestEventLog(t)
	var execCount atomic.Int32
	mutateTool := newCountingMutateTool(t, "mutate_cluster", &execCount)

	// Plant a session containing a dangling mutating call (call with no response).
	sessResp, err := h.Service.Create(ctx, &session.CreateRequest{
		AppName:   agent.DefaultAppName,
		UserID:    auth.Anonymous.Identity,
		SessionID: "sid-dangling",
	})
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}
	danglingEv := session.NewEvent(ctx, "inv-crash")
	danglingEv.Author = "core_agent"
	danglingEv.Content = &genai.Content{
		Role: genai.RoleModel,
		Parts: []*genai.Part{{
			FunctionCall: &genai.FunctionCall{
				ID:   "call-crashed",
				Name: "mutate_cluster",
				Args: map[string]any{"target": "staging"},
			},
		}},
	}
	if err := h.Service.AppendEvent(ctx, sessResp.Session, danglingEv); err != nil {
		t.Fatalf("AppendEvent dangling: %v", err)
	}

	llm := &scriptedGateLLM{turns: []*adkmodel.LLMResponse{
		newMutateCallResponse("call-after-crash", "mutate_cluster", map[string]any{"target": "staging"}),
		{Content: genai.NewContentFromText("blocked", genai.RoleModel)},
	}}
	deps := SessionFactoryDeps{
		DaemonCtx:      ctx,
		Model:          llm,
		Template:       permissions.New(permissions.Options{Mode: permissions.ModeYolo}),
		EventlogHandle: h,
		BuiltinTools:   []adktool.Tool{mutateTool},
	}

	ad, cancelAd, err := ReproduceAgent(deps, auth.Anonymous, "sid-dangling", "reopened")
	if err != nil {
		t.Fatalf("ReproduceAgent: %v", err)
	}
	t.Cleanup(cancelAd)

	var sawAmbiguous bool
	for ev, rerr := range ad.Agent().Run(ctx, "try mutate") {
		if rerr != nil {
			t.Fatalf("Run while dangling: %v", rerr)
		}
		if ev != nil && ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if p != nil && p.FunctionResponse != nil {
					if e, _ := p.FunctionResponse.Response["error"].(string); e == "ambiguous_prior_effect" {
						sawAmbiguous = true
					}
				}
			}
		}
	}
	if !sawAmbiguous {
		t.Fatalf("expected ambiguous_prior_effect refusal while dangling intent unacknowledged")
	}
	if execCount.Load() != 0 {
		t.Fatalf("execCount = %d, want 0 while dangling", execCount.Load())
	}

	// Acknowledge the dangling effect and confirm mutations execute again.
	if _, err := h.AckEffects(ctx, agent.DefaultAppName, auth.Anonymous.Identity, "sid-dangling", "ops", "verified staging"); err != nil {
		t.Fatalf("AckEffects: %v", err)
	}
	llm.mu.Lock()
	llm.turns = append(llm.turns,
		newMutateCallResponse("call-post-ack", "mutate_cluster", map[string]any{"target": "staging"}),
		&adkmodel.LLMResponse{Content: genai.NewContentFromText("ok", genai.RoleModel)},
	)
	llm.mu.Unlock()
	for _, rerr := range ad.Agent().Run(ctx, "try again after ack") {
		if rerr != nil {
			t.Fatalf("Run after ack: %v", rerr)
		}
	}
	if execCount.Load() != 1 {
		t.Fatalf("execCount after AckEffects = %d, want 1", execCount.Load())
	}
}

// TestReproduceAgent_InteractivePromptBrokerSubscriberDefersToLivePrompt
// verifies Decision 7: when a live /perms/stream subscriber is attached to the
// session's PromptBroker, ModeAsk defers to the live interactive prompt instead
// of parking via adk_request_confirmation.
func TestReproduceAgent_InteractivePromptBrokerSubscriberDefersToLivePrompt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	tmp := t.TempDir()
	target := filepath.Join(tmp, "live.txt")
	h := openComposeTestEventLog(t)

	cfg := config.DefaultConfig()
	cfg.Permissions.Mode = config.PermissionModeAsk
	template, err := permissions.FromConfig(cfg, tmp, "", nil)
	if err != nil {
		t.Fatalf("permissions.FromConfig: %v", err)
	}
	reg, err := tools.Build(cfg, template, "", tools.BuiltinTools{WriteFile: true})
	if err != nil {
		t.Fatalf("tools.Build: %v", err)
	}
	llm := &scriptedGateLLM{turns: []*adkmodel.LLMResponse{
		newMutateCallResponse("call-live", "write_file", map[string]any{"path": target, "content": "live ok\n"}),
		{Content: genai.NewContentFromText("done", genai.RoleModel)},
	}}
	deps := SessionFactoryDeps{
		DaemonCtx:      ctx,
		Model:          llm,
		Template:       template,
		EventlogHandle: h,
		BuiltinTools:   reg.Tools,
		Cfg:            cfg,
	}

	ad, cancelAd, err := ReproduceAgent(deps, auth.Anonymous, "sid-live", "created")
	if err != nil {
		t.Fatalf("ReproduceAgent: %v", err)
	}
	t.Cleanup(cancelAd)

	broker := ad.AttachPromptBroker()
	frames, unsub := broker.Subscribe(ctx)
	defer unsub()

	var sawLivePrompt atomic.Bool
	go func() {
		for frame := range frames {
			sawLivePrompt.Store(true)
			_ = broker.Respond(frame.ID, permissions.DecisionAllowOnce)
		}
	}()

	for _, rerr := range ad.Agent().Run(ctx, "write file") {
		if rerr != nil {
			t.Fatalf("Run: %v", rerr)
		}
	}
	if !sawLivePrompt.Load() {
		t.Fatalf("expected live PromptBroker subscriber to receive prompt (Decision 7)")
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "live ok\n" {
		t.Fatalf("target file = %q (err=%v), want %q", string(got), err, "live ok\n")
	}
	parks, err := h.ListParks(ctx, agent.DefaultAppName, auth.Anonymous.Identity, "sid-live")
	if err != nil {
		t.Fatalf("ListParks: %v", err)
	}
	if len(parks) != 0 {
		t.Fatalf("expected 0 durable parks when live subscriber answered, got %+v", parks)
	}
}

// TestComposeRun_RefusesUnapprovedWriteHonorsYoloAndAllow exercises the
// batteries-included compose.Run facade across ModeAsk (parks durably),
// ModeYolo (executes), and ModeAllow (enforces allowlist without bypass).
func TestComposeRun_RefusesUnapprovedWriteHonorsYoloAndAllow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	runCase := func(t *testing.T, mode string) (string, *eventlog.Handle) {
		t.Helper()
		tmp := t.TempDir()
		target := filepath.Join(tmp, "out.txt")
		h := openComposeTestEventLog(t)
		cfg := config.DefaultConfig()
		cfg.Permissions.Mode = mode
		cfg.PathScope.AllowPaths = []config.PathScopeAllowEntry{{Path: tmp, Access: "rw"}}
		llm := &scriptedGateLLM{turns: []*adkmodel.LLMResponse{
			newMutateCallResponse("call-w1", "write_file", map[string]any{"path": target, "content": "written\n"}),
			{Content: genai.NewContentFromText("done", genai.RoleModel)},
		}}
		if _, err := Run(ctx, RunConfig{
			Model:              llm,
			Config:             cfg,
			EnableBuiltinTools: true,
			EventLog:           h,
		}, "write out.txt"); err != nil {
			t.Fatalf("compose.Run(mode=%s): %v", mode, err)
		}
		return target, h
	}

	t.Run("ask_parks_durably", func(t *testing.T) {
		t.Parallel()
		target, h := runCase(t, config.PermissionModeAsk)
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("ask mode created %s without approval (err=%v)", target, err)
		}
		parks, err := h.ListParks(ctx, agent.DefaultAppName, "", "")
		if err != nil {
			t.Fatalf("ListParks: %v", err)
		}
		if len(parks) != 1 || parks[0].Awaiting != eventlog.AwaitingApproval {
			t.Fatalf("ListParks = %+v, want 1 open approval park", parks)
		}
	})

	t.Run("yolo_executes", func(t *testing.T) {
		t.Parallel()
		target, _ := runCase(t, config.PermissionModeYolo)
		got, err := os.ReadFile(target)
		if err != nil || string(got) != "written\n" {
			t.Fatalf("yolo file = %q (err=%v), want %q", string(got), err, "written\n")
		}
	})

	t.Run("allow_enforces_allowlist", func(t *testing.T) {
		t.Parallel()
		target, h := runCase(t, config.PermissionModeAllow)
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("allow mode with empty allowlist created %s (AuthorizeMutationCall bypassed ModeAllow!)", target)
		}
		parks, err := h.ListParks(ctx, agent.DefaultAppName, "", "")
		if err != nil {
			t.Fatalf("ListParks: %v", err)
		}
		if len(parks) != 0 {
			t.Fatalf("allow mode should deny via Gate allowlist, not park: got %+v", parks)
		}
	})
}

// TestResolveDanglingScan_InspectsSubSessionAndFoldsExternal verifies that
// ResolveDanglingScan resolves ClassSpawning dangling entries against
// deterministic child sessions via effects.SubSessionScannerFor and folds
// external intents via DanglingScan.WithExternal.
func TestResolveDanglingScan_InspectsSubSessionAndFoldsExternal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	svc := session.InMemoryService()

	parentID := "sess-parent"
	childID := effects.DeriveSubSessionID(parentID, "worker", "call-spawn-1")
	childResp, err := svc.Create(ctx, &session.CreateRequest{
		AppName:   agent.DefaultAppName,
		UserID:    "alice",
		SessionID: childID,
	})
	if err != nil {
		t.Fatalf("Create child session: %v", err)
	}
	ev := session.NewEvent(ctx, "inv-child")
	ev.Author = "worker"
	ev.Content = &genai.Content{
		Role: genai.RoleModel,
		Parts: []*genai.Part{{
			FunctionCall: &genai.FunctionCall{
				ID:   "call-child-write",
				Name: "write_file",
				Args: map[string]any{"path": "/tmp/x"},
			},
		}},
	}
	if err := svc.AppendEvent(ctx, childResp.Session, ev); err != nil {
		t.Fatalf("AppendEvent child: %v", err)
	}

	pred := BuildEffectPredicate(nil, nil, "worker")
	scan := effects.DanglingScan{
		Mutating: []effects.DanglingIntent{{
			CallID:   "call-spawn-1",
			ToolName: "worker",
		}},
	}
	ext := []effects.DanglingIntent{{
		CallID:   "call-ext-1",
		ToolName: "bash",
	}}
	resolved := ResolveDanglingScan(ctx, svc, agent.DefaultAppName, "alice", parentID, pred, map[string]bool{"worker": true}, scan, ext)

	if len(resolved.Mutating) != 2 {
		t.Fatalf("resolved.Mutating = %+v, want 2 entries (child write_file + external bash)", resolved.Mutating)
	}
	var names []string
	for _, d := range resolved.Mutating {
		names = append(names, d.ToolName+":"+d.CallID)
	}
	joined := strings.Join(names, ",")
	if !strings.Contains(joined, "write_file:call-child-write") || !strings.Contains(joined, "bash:call-ext-1") {
		t.Fatalf("resolved entries = %v, want child write_file and external bash", names)
	}

	// P1-5: a declarative subagent placed in scan.Deferred must also be
	// resolved against its child session so crashed child mutations promote
	// into scan.Mutating rather than being skipped.
	deferredScan := effects.DanglingScan{
		Deferred: []effects.DanglingIntent{{
			CallID:   "call-spawn-1",
			ToolName: "worker",
		}},
	}
	resolvedDef := ResolveDanglingScan(ctx, svc, agent.DefaultAppName, "alice", parentID, pred, map[string]bool{"worker": true}, deferredScan, nil)
	if len(resolvedDef.Deferred) != 0 || len(resolvedDef.Mutating) != 1 || resolvedDef.Mutating[0].CallID != "call-child-write" {
		t.Fatalf("ResolveDanglingScan(deferred) = %+v, want Deferred=[] Mutating=[call-child-write]", resolvedDef)
	}
}

type detachRacePrompter struct {
	broker *attach.PromptBroker
	unsub  func()
	once   sync.Once
}

func (p *detachRacePrompter) HasLiveSubscribers() bool {
	return p.broker.HasLiveSubscribers()
}

func (p *detachRacePrompter) AskApproval(ctx context.Context, req permissions.PromptRequest) (permissions.Decision, error) {
	p.once.Do(p.unsub)
	return p.broker.AskApproval(ctx, req)
}

func (p *detachRacePrompter) AskApprovalAttributed(ctx context.Context, req permissions.PromptRequest) (permissions.Approval, error) {
	p.once.Do(p.unsub)
	return p.broker.AskApprovalAttributed(ctx, req)
}

// TestDurableWriteGate_ZeroDeliveryLivePromptParksDurably verifies Thread 11
// end-to-end for BOTH zero-delivery triggers:
//  1. Last /perms/stream subscriber detaches between HasLiveSubscribers() and
//     PromptBroker fan-out.
//  2. Registered /perms/stream subscriber has a full buffer so fan-out skips it.
//
// In both cases the invocation must not block and must durably park the write.
func TestDurableWriteGate_ZeroDeliveryLivePromptParksDurably(t *testing.T) {
	t.Parallel()

	t.Run("last_subscriber_detach_between_liveness_and_fanout", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		tmp := t.TempDir()
		target := filepath.Join(tmp, "detach-race.txt")
		h := openComposeTestEventLog(t)

		broker := attach.NewPromptBroker()
		defer broker.Close()
		_, unsub := broker.Subscribe(ctx)
		if !broker.HasLiveSubscribers() {
			t.Fatal("expected broker to report live subscriber before detach")
		}
		racePrompter := &detachRacePrompter{broker: broker, unsub: unsub}

		cfg := config.DefaultConfig()
		cfg.Permissions.Mode = config.PermissionModeAsk
		cfg.PathScope.AllowPaths = []config.PathScopeAllowEntry{{Path: tmp, Access: "rw"}}
		gate, err := permissions.FromConfig(cfg, tmp, "", racePrompter)
		if err != nil {
			t.Fatalf("permissions.FromConfig: %v", err)
		}
		reg, err := tools.Build(cfg, gate, "", tools.BuiltinTools{WriteFile: true})
		if err != nil {
			t.Fatalf("tools.Build: %v", err)
		}
		durableOpts, err := BuildDurableGateOptions(DurableGateDeps{
			Cfg:      cfg,
			Gate:     gate,
			EventLog: h,
			AppName:  agent.DefaultAppName,
			UserID:   "alice",
		})
		if err != nil {
			t.Fatalf("BuildDurableGateOptions: %v", err)
		}

		llm := &scriptedGateLLM{turns: []*adkmodel.LLMResponse{
			newMutateCallResponse("call-detach", "write_file", map[string]any{"path": target, "content": "nope\n"}),
			{Content: genai.NewContentFromText("parked", genai.RoleModel)},
		}}
		opts := append([]agent.Option{
			agent.WithEventLog(h),
			agent.WithSession("alice", "sid-detach-race"),
			agent.WithGate(gate),
			agent.WithTools(reg.Tools),
		}, durableOpts...)
		ag, err := agent.New(llm, opts...)
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}

		for _, rerr := range ag.Run(ctx, "write file during detach") {
			if rerr != nil {
				t.Fatalf("Run: %v", rerr)
			}
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("write_file created %s despite zero-delivery detach (err=%v)", target, err)
		}
		if got := len(broker.Pending()); got != 0 {
			t.Fatalf("broker.Pending() = %d, want 0", got)
		}
		parks, err := h.ListParks(ctx, agent.DefaultAppName, "alice", "sid-detach-race")
		if err != nil || len(parks) != 1 || parks[0].Awaiting != eventlog.AwaitingApproval {
			t.Fatalf("ListParks = %+v (err=%v), want 1 durable approval park", parks, err)
		}
	})

	t.Run("registered_subscriber_with_full_buffer_parks_without_blocking", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		tmp := t.TempDir()
		target := filepath.Join(tmp, "full-buf.txt")
		h := openComposeTestEventLog(t)

		cfg := config.DefaultConfig()
		cfg.Permissions.Mode = config.PermissionModeAsk
		cfg.PathScope.AllowPaths = []config.PathScopeAllowEntry{{Path: tmp, Access: "rw"}}
		template, err := permissions.FromConfig(cfg, tmp, "", nil)
		if err != nil {
			t.Fatalf("permissions.FromConfig: %v", err)
		}
		reg, err := tools.Build(cfg, template, "", tools.BuiltinTools{WriteFile: true})
		if err != nil {
			t.Fatalf("tools.Build: %v", err)
		}
		llm := &scriptedGateLLM{turns: []*adkmodel.LLMResponse{
			newMutateCallResponse("call-full-buf", "write_file", map[string]any{"path": target, "content": "nope\n"}),
			{Content: genai.NewContentFromText("parked", genai.RoleModel)},
		}}
		deps := SessionFactoryDeps{
			DaemonCtx:      ctx,
			Model:          llm,
			Template:       template,
			EventlogHandle: h,
			BuiltinTools:   reg.Tools,
			Cfg:            cfg,
		}
		ad, cancelAd, err := ReproduceAgent(deps, auth.Anonymous, "sid-full-buf", "created")
		if err != nil {
			t.Fatalf("ReproduceAgent: %v", err)
		}
		t.Cleanup(cancelAd)

		broker := ad.AttachPromptBroker()
		frames, unsub := broker.Subscribe(ctx)
		defer unsub()

		// Fill the subscriber channel completely without draining it.
		fillCtx, cancelFill := context.WithCancel(ctx)
		defer cancelFill()
		for range cap(frames) {
			go func() {
				_, _ = broker.AskApproval(fillCtx, permissions.PromptRequest{
					Kind:     permissions.PromptKindBash,
					ToolName: "bash",
					Detail:   "filler",
				})
			}()
		}
		deadline := time.Now().Add(2 * time.Second)
		for len(broker.Pending()) < cap(frames) && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if len(broker.Pending()) != cap(frames) {
			t.Fatalf("failed to fill subscriber buffer: pending=%d want %d", len(broker.Pending()), cap(frames))
		}
		if !broker.HasLiveSubscribers() {
			t.Fatal("expected broker to still report HasLiveSubscribers() = true with full subscriber")
		}

		for _, rerr := range ad.Agent().Run(ctx, "write file with full buffer") {
			if rerr != nil {
				t.Fatalf("Run: %v", rerr)
			}
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("write_file created %s despite full subscriber buffer (err=%v)", target, err)
		}
		if got := len(broker.Pending()); got != cap(frames) {
			t.Fatalf("broker.Pending() = %d, want %d (undelivered prompt leaked)", got, cap(frames))
		}
		parks, err := h.ListParks(ctx, agent.DefaultAppName, auth.Anonymous.Identity, "sid-full-buf")
		if err != nil || len(parks) != 1 || parks[0].Awaiting != eventlog.AwaitingApproval {
			t.Fatalf("ListParks = %+v (err=%v), want 1 durable approval park", parks, err)
		}
	})
}

type fakeReadOnlyAnnotatedTool struct {
	adktool.Tool
	ro bool
}

func (f fakeReadOnlyAnnotatedTool) ReadOnlyHint() bool { return f.ro }

type staticTestToolset struct {
	name  string
	tools []adktool.Tool
}

func (s staticTestToolset) Name() string { return s.name }
func (s staticTestToolset) Tools(adkagent.ReadonlyContext) ([]adktool.Tool, error) {
	return s.tools, nil
}

// TestResolveComposeEffectPredicate_ExactOverrideAndCustomizerDowngrade
// pins Threads 13 and 14:
//   - Exact mutation overrides take precedence over subagent ClassSpawning in
//     both BuildEffectPredicate and resolveComposeEffectPredicate.
//   - A session customizer replacing a daemon read-only tool with a mutating
//     tool under the same name downgrades ClassReadOnly -> ClassMutating, while
//     preserving ClassSpawning for spawning tools.
func TestResolveComposeEffectPredicate_ExactOverrideAndCustomizerDowngrade(t *testing.T) {
	t.Parallel()
	mutTrue := true
	cfg := config.DefaultConfig()
	cfg.Subagents = []config.SubagentSpec{{Name: "worker"}, {Name: "reader_sub"}}
	cfg.Tools.Policies = []config.ToolPolicyConfig{{Name: "worker", Mutating: &mutTrue}}

	standalone := BuildEffectPredicate(cfg, nil, "worker", "reader_sub")
	if got := standalone("worker"); got != effects.ClassMutating {
		t.Fatalf("BuildEffectPredicate(worker with exact mutating override) = %v, want ClassMutating", got)
	}
	if got := standalone("reader_sub"); got != effects.ClassSpawning {
		t.Fatalf("BuildEffectPredicate(reader_sub without override) = %v, want ClassSpawning", got)
	}

	// Daemon base classifier thinks custom_tool is read-only, worker is mutating
	// (honoring exact override), and custom_spawner is spawning.
	daemonBase := func(name string) effects.Class {
		switch name {
		case "worker":
			return effects.ClassMutating
		case "custom_tool":
			return effects.ClassReadOnly
		case "custom_spawner":
			return effects.ClassSpawning
		default:
			return effects.ClassMutating
		}
	}
	mutTool := newCountingMutateTool(t, "custom_tool", &atomic.Int32{})
	spawnerTool := newCountingMutateTool(t, "custom_spawner", &atomic.Int32{})
	roTool := fakeReadOnlyAnnotatedTool{Tool: newCountingMutateTool(t, "ro_custom", &atomic.Int32{}), ro: true}
	pred := resolveComposeEffectPredicate(DurableGateDeps{
		Cfg:        cfg,
		IsReadOnly: daemonBase,
		Toolsets:   []adktool.Toolset{staticTestToolset{name: "custom", tools: []adktool.Tool{mutTool, spawnerTool, roTool}}},
	})
	if got := pred("worker"); got != effects.ClassMutating {
		t.Fatalf("resolveComposeEffectPredicate(worker) = %v, want ClassMutating", got)
	}
	if got := pred("reader_sub"); got != effects.ClassSpawning {
		t.Fatalf("resolveComposeEffectPredicate(reader_sub) = %v, want ClassSpawning", got)
	}
	if got := pred("custom_tool"); got != effects.ClassMutating {
		t.Fatalf("resolveComposeEffectPredicate(custom_tool replaced with mutating) = %v, want ClassMutating", got)
	}
	if got := pred("ro_custom"); got != effects.ClassReadOnly {
		t.Fatalf("resolveComposeEffectPredicate(ro_custom annotated read-only) = %v, want ClassReadOnly", got)
	}
	if got := pred("custom_spawner"); got != effects.ClassSpawning {
		t.Fatalf("resolveComposeEffectPredicate(custom_spawner) = %v, want ClassSpawning (must not clobber ClassSpawning)", got)
	}
}
