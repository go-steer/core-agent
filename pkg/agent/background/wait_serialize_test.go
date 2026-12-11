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

package background

import (
	"context"
	"fmt"
	"iter"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	coretools "github.com/go-steer/core-agent/v3/pkg/tools"
)

// overlapBarrier deterministically proves two concurrent runs actually
// overlap in time. Each entrant increments inFlight and waits for a
// second entrant to arrive before leaving; if runs execute serially the
// first entrant times out waiting and maxInFlight stays 1.
type overlapBarrier struct {
	timeout     time.Duration
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	ran         atomic.Int32
	timedOut    atomic.Bool
	overlapped  chan struct{}
	once        sync.Once
}

func newOverlapBarrier(timeout time.Duration) *overlapBarrier {
	return &overlapBarrier{
		timeout:    timeout,
		overlapped: make(chan struct{}),
	}
}

func (b *overlapBarrier) recordMax(cur int32) {
	for {
		prev := b.maxInFlight.Load()
		if cur <= prev || b.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
}

func (b *overlapBarrier) enterAndWait(ctx context.Context) {
	b.ran.Add(1)
	cur := b.inFlight.Add(1)
	b.recordMax(cur)
	if cur >= 2 {
		b.once.Do(func() { close(b.overlapped) })
	}
	select {
	case <-b.overlapped:
	case <-time.After(b.timeout):
		b.timedOut.Store(true)
	case <-ctx.Done():
	}
	b.inFlight.Add(-1)
}

type barrierProvider struct{ b *overlapBarrier }

func (*barrierProvider) Name() string { return "barrier" }
func (p *barrierProvider) Model(context.Context, string) (adkmodel.LLM, error) {
	return &barrierLLM{b: p.b}, nil
}

type barrierLLM struct{ b *overlapBarrier }

func (*barrierLLM) Name() string { return "barrier-llm" }
func (l *barrierLLM) GenerateContent(ctx context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		l.b.enterAndWait(ctx)
		yield(&adkmodel.LLMResponse{
			Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "ok"}}},
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
		}, nil)
	}
}

func (*barrierLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// dwellGauge measures peak concurrency across operations that dwell
// long enough for any concurrent sibling to overlap.
type dwellGauge struct {
	dwell       time.Duration
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	ran         atomic.Int32
}

func (g *dwellGauge) visit(ctx context.Context) {
	g.ran.Add(1)
	cur := g.inFlight.Add(1)
	for {
		prev := g.maxInFlight.Load()
		if cur <= prev || g.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	select {
	case <-time.After(g.dwell):
	case <-ctx.Done():
	}
	g.inFlight.Add(-1)
}

type dwellProvider struct {
	g       *dwellGauge
	onEnter func(context.Context)
}

func (*dwellProvider) Name() string { return "dwell" }
func (p *dwellProvider) Model(context.Context, string) (adkmodel.LLM, error) {
	return &dwellLLM{g: p.g, onEnter: p.onEnter}, nil
}

type dwellLLM struct {
	g       *dwellGauge
	onEnter func(context.Context)
}

func (*dwellLLM) Name() string { return "dwell-llm" }
func (l *dwellLLM) GenerateContent(ctx context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if l.onEnter != nil {
			l.onEnter(ctx)
		}
		l.g.visit(ctx)
		yield(&adkmodel.LLMResponse{
			Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "ok"}}},
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
		}, nil)
	}
}

func (*dwellLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// multiCallParentLLM emits all configured FunctionCalls in one model
// response (so ADK fans them out on concurrent goroutines), records
// every FunctionResponse it receives on the second turn, and then ends.
type multiCallParentLLM struct {
	calls     []*genai.FunctionCall
	turn      atomic.Int32
	mu        sync.Mutex
	responses []*genai.FunctionResponse
}

func (*multiCallParentLLM) Name() string { return "multi-call-parent" }
func (m *multiCallParentLLM) GenerateContent(_ context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	n := m.turn.Add(1)
	if n == 2 && req != nil {
		m.mu.Lock()
		for _, c := range req.Contents {
			for _, p := range c.Parts {
				if p.FunctionResponse != nil {
					m.responses = append(m.responses, p.FunctionResponse)
				}
			}
		}
		m.mu.Unlock()
	}
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		if n == 1 {
			parts := make([]*genai.Part, 0, len(m.calls))
			for _, fc := range m.calls {
				parts = append(parts, &genai.Part{FunctionCall: fc})
			}
			yield(&adkmodel.LLMResponse{
				Content:      &genai.Content{Role: genai.RoleModel, Parts: parts},
				FinishReason: genai.FinishReasonStop,
				TurnComplete: true,
			}, nil)
			return
		}
		yield(&adkmodel.LLMResponse{
			Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "done"}}},
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
		}, nil)
	}
}

func (*multiCallParentLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

func (m *multiCallParentLLM) functionResponses() []*genai.FunctionResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*genai.FunctionResponse, len(m.responses))
	copy(out, m.responses)
	return out
}

func runParentTurn(t *testing.T, parent *agent.Agent) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, err := range parent.Run(ctx, "go") {
		if err != nil {
			t.Fatalf("parent.Run: %v", err)
		}
	}
}

// TestSpawnAgentWait_ReadOnlyChildrenOverlapConcurrently is the #1563
// regression gate (docs/subagent-coordination-design.md D2).
//
// Two read-only children spawned with wait: true in ONE parent model
// response must overlap concurrently: after each child launches, the
// spawn tool releases the parent's mutation lock before blocking in
// awaitResult. On pre-fix code, the first waiting spawn held the
// mutation lock through awaitResult, serializing both children so the
// cross-barrier timed out with maxInFlight == 1.
func TestSpawnAgentWait_ReadOnlyChildrenOverlapConcurrently(t *testing.T) {
	t.Parallel()

	barrier := newOverlapBarrier(3 * time.Second)
	mgr, err := NewManager(
		WithProvider(&barrierProvider{b: barrier}, "barrier"),
		WithMaxConcurrent(8),
		WithAlertBuffer(16),
		WithCatalog([]tool.Tool{newNamedStubTool(t, "grep")}),
		WithPredefinedSpecs([]Spec{
			{Name: "reader_a", SystemPrompt: "read", Tools: []string{"grep"}},
			{Name: "reader_b", SystemPrompt: "read", Tools: []string{"grep"}},
		}),
		WithSyncWaitTimeout(15*time.Second),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	parentLLM := &multiCallParentLLM{
		calls: []*genai.FunctionCall{
			{ID: "call-a", Name: SpawnAgentToolName, Args: map[string]any{"agent": "reader_a", "goal": "check A", "wait": true}},
			{ID: "call-b", Name: SpawnAgentToolName, Args: map[string]any{"agent": "reader_b", "goal": "check B", "wait": true}},
		},
	}
	parent, err := agent.New(parentLLM,
		agent.WithTools(NewSpawnTools(mgr)),
		agent.WithBackgroundManager(mgr),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	runParentTurn(t, parent)

	if ran := barrier.ran.Load(); ran != 2 {
		t.Fatalf("children ran = %d, want 2 (test would be vacuous)", ran)
	}
	if barrier.timedOut.Load() || barrier.maxInFlight.Load() < 2 {
		t.Fatalf("read-only wait:true fan-out did not overlap concurrently: maxInFlight=%d timedOut=%v, want maxInFlight=2 timedOut=false (#1563)",
			barrier.maxInFlight.Load(), barrier.timedOut.Load())
	}
	resps := parentLLM.functionResponses()
	if len(resps) != 2 {
		t.Fatalf("got %d tool responses, want 2", len(resps))
	}
	for _, fr := range resps {
		if gotErr, _ := fr.Response["error"].(string); gotErr != "" {
			t.Errorf("tool response %s returned unexpected error: %s", fr.ID, gotErr)
		}
		if status, _ := fr.Response["status"].(string); status != "completed" {
			t.Errorf("tool response %s status = %q, want completed", fr.ID, status)
		}
	}
}

// TestSpawnAgentWait_WorktreeIsolatedWritersOverlapConcurrently verifies
// the second arm of D2: write-capable children isolated into their own
// git worktrees under safety.parallel_subagent_writes="worktree" cannot
// touch the parent's working tree, so wait: true releases the parent's
// mutation lock before blocking and both writers overlap concurrently.
func TestSpawnAgentWait_WorktreeIsolatedWritersOverlapConcurrently(t *testing.T) {
	t.Parallel()

	repo := initTestGitRepo(t)
	scope, err := permissions.NewPathScope(repo, "", nil)
	if err != nil {
		t.Fatalf("NewPathScope: %v", err)
	}
	gate := permissions.New(permissions.Options{
		Mode:  permissions.ModeYolo,
		Scope: scope,
	})
	reg, err := coretools.Build(config.DefaultConfig(), gate, repo, coretools.Default())
	if err != nil {
		t.Fatalf("tools.Build: %v", err)
	}

	barrier := newOverlapBarrier(3 * time.Second)
	mgr, err := NewManager(
		WithProvider(&barrierProvider{b: barrier}, "barrier"),
		WithGate(gate),
		WithMaxConcurrent(8),
		WithAlertBuffer(16),
		WithCatalog(reg.Tools),
		WithParallelWritePolicy("worktree"),
		WithWorktreeBaseDir(repo),
		WithPredefinedSpecs([]Spec{
			{Name: "writer_a", SystemPrompt: "write", Tools: []string{"write_file"}},
			{Name: "writer_b", SystemPrompt: "write", Tools: []string{"write_file"}},
		}),
		WithSyncWaitTimeout(15*time.Second),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	parentLLM := &multiCallParentLLM{
		calls: []*genai.FunctionCall{
			{ID: "call-a", Name: SpawnAgentToolName, Args: map[string]any{"agent": "writer_a", "name": "wt-a", "goal": "edit A", "wait": true}},
			{ID: "call-b", Name: SpawnAgentToolName, Args: map[string]any{"agent": "writer_b", "name": "wt-b", "goal": "edit B", "wait": true}},
		},
	}
	parent, err := agent.New(parentLLM,
		agent.WithGate(gate),
		agent.WithTools(NewSpawnTools(mgr)),
		agent.WithBackgroundManager(mgr),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	runParentTurn(t, parent)

	if ran := barrier.ran.Load(); ran != 2 {
		t.Fatalf("worktree writers ran = %d, want 2", ran)
	}
	if barrier.timedOut.Load() || barrier.maxInFlight.Load() < 2 {
		t.Fatalf("worktree-isolated writer wait:true fan-out did not overlap concurrently: maxInFlight=%d timedOut=%v, want maxInFlight=2 timedOut=false (#1563)",
			barrier.maxInFlight.Load(), barrier.timedOut.Load())
	}
	ha, okA := mgr.Get("wt-a")
	hb, okB := mgr.Get("wt-b")
	if !okA || !okB {
		t.Fatalf("expected handles wt-a (%v) and wt-b (%v)", okA, okB)
	}
	if ha.WorktreeDir() == "" || hb.WorktreeDir() == "" || ha.WorktreeDir() == hb.WorktreeDir() {
		t.Fatalf("expected distinct isolated worktrees, got wt-a=%q wt-b=%q", ha.WorktreeDir(), hb.WorktreeDir())
	}
	resps := parentLLM.functionResponses()
	if len(resps) != 2 {
		t.Fatalf("got %d tool responses, want 2", len(resps))
	}
	for _, fr := range resps {
		if gotErr, _ := fr.Response["error"].(string); gotErr != "" {
			t.Errorf("tool response %s returned unexpected error: %s", fr.ID, gotErr)
		}
		if status, _ := fr.Response["status"].(string); status != "completed" {
			t.Errorf("tool response %s status = %q, want completed", fr.ID, status)
		}
	}
}

type barrierRemoteSpawner struct {
	b *overlapBarrier
}

func (s *barrierRemoteSpawner) Spawn(ctx context.Context, spec RemoteAgentSpec) (RemoteAgentHandle, error) {
	rh := &fakeRemoteHandle{
		id:     spec.ID,
		events: make(chan RemoteAgentEvent, 2),
		stat:   RemoteStatusRunning,
	}
	go func() {
		s.b.enterAndWait(ctx)
		rh.mu.Lock()
		rh.stat = RemoteStatusCompleted
		rh.mu.Unlock()
		rh.events <- RemoteAgentEvent{Kind: "completed", Text: "remote ok"}
		close(rh.events)
	}()
	return rh, nil
}

// TestSpawnAgentWait_RemoteTemplatesOverlapConcurrently verifies D1 + D2
// for remote templates: out-of-process children cannot write the
// parent's working tree, so wait: true fan-out overlaps concurrently.
func TestSpawnAgentWait_RemoteTemplatesOverlapConcurrently(t *testing.T) {
	t.Parallel()

	barrier := newOverlapBarrier(3 * time.Second)
	spawner := &barrierRemoteSpawner{b: barrier}
	mgr, err := NewManager(
		WithProvider(&barrierProvider{b: barrier}, "unused"),
		WithMaxConcurrent(8),
		WithAlertBuffer(16),
		WithSubagentTemplates([]SubagentTemplate{
			{Name: "remote_a", Remote: spawner},
			{Name: "remote_b", Remote: spawner},
		}),
		WithSyncWaitTimeout(15*time.Second),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	parentLLM := &multiCallParentLLM{
		calls: []*genai.FunctionCall{
			{ID: "call-a", Name: SpawnAgentToolName, Args: map[string]any{"agent": "remote_a", "goal": "remote A", "wait": true}},
			{ID: "call-b", Name: SpawnAgentToolName, Args: map[string]any{"agent": "remote_b", "goal": "remote B", "wait": true}},
		},
	}
	parent, err := agent.New(parentLLM,
		agent.WithTools(NewSpawnTools(mgr)),
		agent.WithBackgroundManager(mgr),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	runParentTurn(t, parent)

	if ran := barrier.ran.Load(); ran != 2 {
		t.Fatalf("remote children ran = %d, want 2", ran)
	}
	if barrier.timedOut.Load() || barrier.maxInFlight.Load() < 2 {
		t.Fatalf("remote wait:true fan-out did not overlap concurrently: maxInFlight=%d timedOut=%v, want maxInFlight=2 timedOut=false (#1563)",
			barrier.maxInFlight.Load(), barrier.timedOut.Load())
	}
	resps := parentLLM.functionResponses()
	if len(resps) != 2 {
		t.Fatalf("got %d tool responses, want 2", len(resps))
	}
	for _, fr := range resps {
		if gotErr, _ := fr.Response["error"].(string); gotErr != "" {
			t.Errorf("tool response %s returned unexpected error: %s", fr.ID, gotErr)
		}
		if status, _ := fr.Response["status"].(string); status != "completed" {
			t.Errorf("tool response %s status = %q, want completed", fr.ID, status)
		}
	}
}

// TestSpawnAgentWait_SharedTreeWritersUnderRefuseSerialize pins D2's
// first safety guarantee: under safety.parallel_subagent_writes="refuse",
// two write-capable children sharing the parent's working tree keep
// holding the parent's mutation lock through awaitResult, so they run
// serially (maxInFlight == 1) and BOTH succeed instead of the second
// being refused with ErrConcurrentWriters.
func TestSpawnAgentWait_SharedTreeWritersUnderRefuseSerialize(t *testing.T) {
	t.Parallel()

	gauge := &dwellGauge{dwell: 150 * time.Millisecond}
	mgr, err := NewManager(
		WithProvider(&dwellProvider{g: gauge}, "dwell"),
		WithMaxConcurrent(8),
		WithAlertBuffer(16),
		WithCatalog([]tool.Tool{newNamedStubTool(t, "write_file")}),
		WithParallelWritePolicy("refuse"),
		WithPredefinedSpecs([]Spec{
			{Name: "writer_a", SystemPrompt: "write", Tools: []string{"write_file"}},
			{Name: "writer_b", SystemPrompt: "write", Tools: []string{"write_file"}},
		}),
		WithSyncWaitTimeout(15*time.Second),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	parentLLM := &multiCallParentLLM{
		calls: []*genai.FunctionCall{
			{ID: "call-a", Name: SpawnAgentToolName, Args: map[string]any{"agent": "writer_a", "goal": "edit A", "wait": true}},
			{ID: "call-b", Name: SpawnAgentToolName, Args: map[string]any{"agent": "writer_b", "goal": "edit B", "wait": true}},
		},
	}
	parent, err := agent.New(parentLLM,
		agent.WithTools(NewSpawnTools(mgr)),
		agent.WithBackgroundManager(mgr),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	runParentTurn(t, parent)

	if ran := gauge.ran.Load(); ran != 2 {
		t.Fatalf("writers ran = %d, want 2 (second writer should serialize and succeed, not be refused)", ran)
	}
	if max := gauge.maxInFlight.Load(); max != 1 {
		t.Fatalf("shared-tree writers maxInFlight = %d, want 1 — waiting writer children must hold the mutation lock", max)
	}
	resps := parentLLM.functionResponses()
	if len(resps) != 2 {
		t.Fatalf("got %d tool responses, want 2", len(resps))
	}
	for _, fr := range resps {
		if gotErr, _ := fr.Response["error"].(string); gotErr != "" {
			t.Errorf("tool response %s unexpectedly errored: %s", fr.ID, gotErr)
		}
		if status, _ := fr.Response["status"].(string); status != "completed" {
			t.Errorf("tool response %s status = %q, want completed", fr.ID, status)
		}
	}
}

// TestSpawnAgentWait_ParentMutationWaitsBehindSharedTreeWriter pins D2's
// second safety guarantee: a parent mutating tool in the same response
// never overlaps a waiting writer child sharing the parent's working
// tree — both under "refuse" and under "allow" (the child still shares
// the parent's tree).
func TestSpawnAgentWait_ParentMutationWaitsBehindSharedTreeWriter(t *testing.T) {
	t.Parallel()

	for _, policy := range []string{"refuse", "allow"} {
		t.Run(policy, func(t *testing.T) {
			t.Parallel()
			gauge := &dwellGauge{dwell: 150 * time.Millisecond}
			mgr, err := NewManager(
				WithProvider(&dwellProvider{g: gauge}, "dwell"),
				WithMaxConcurrent(8),
				WithAlertBuffer(16),
				WithCatalog([]tool.Tool{newNamedStubTool(t, "write_file")}),
				WithParallelWritePolicy(policy),
				WithPredefinedSpecs([]Spec{
					{Name: "writer", SystemPrompt: "write", Tools: []string{"write_file"}},
				}),
				WithSyncWaitTimeout(15*time.Second),
			)
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			defer mgr.Close()

			type empty struct{}
			parentMut, err := functiontool.New(
				functiontool.Config{Name: "mutate_tree", Description: "mutating parent tool"},
				func(ctx adkagent.Context, _ empty) (empty, error) {
					gauge.visit(ctx)
					return empty{}, nil
				},
			)
			if err != nil {
				t.Fatalf("functiontool.New: %v", err)
			}

			parentLLM := &multiCallParentLLM{
				calls: []*genai.FunctionCall{
					{ID: "call-spawn", Name: SpawnAgentToolName, Args: map[string]any{"agent": "writer", "goal": "edit", "wait": true}},
					{ID: "call-mut", Name: "mutate_tree", Args: map[string]any{}},
				},
			}
			allTools := append(NewSpawnTools(mgr), parentMut)
			parent, err := agent.New(parentLLM,
				agent.WithTools(allTools),
				agent.WithBackgroundManager(mgr),
			)
			if err != nil {
				t.Fatalf("agent.New: %v", err)
			}
			runParentTurn(t, parent)

			if ran := gauge.ran.Load(); ran != 2 {
				t.Fatalf("operations ran = %d, want 2 (writer child + parent mutate_tree)", ran)
			}
			if max := gauge.maxInFlight.Load(); max != 1 {
				t.Fatalf("policy=%s: maxInFlight = %d, want 1 — parent mutation overlapped a waiting shared-tree writer child", policy, max)
			}
		})

		// Deterministic lock-hold check: start the shared-tree writer
		// first, wait until it is provably running, and assert the
		// mutation lock is STILL held (independent of goroutine arrival
		// order in ADK fan-out).
		t.Run(policy+"_holds_lock_while_waiting", func(t *testing.T) {
			t.Parallel()
			childEntered := make(chan struct{})
			allowChildFinish := make(chan struct{})
			var enterOnce, finishOnce sync.Once
			finishChild := func() { finishOnce.Do(func() { close(allowChildFinish) }) }
			defer finishChild()

			prov := &dwellProvider{
				g: &dwellGauge{dwell: 0},
				onEnter: func(ctx context.Context) {
					enterOnce.Do(func() { close(childEntered) })
					select {
					case <-allowChildFinish:
					case <-ctx.Done():
					}
				},
			}
			mgr, err := NewManager(
				WithProvider(prov, "controlled"),
				WithMaxConcurrent(8),
				WithAlertBuffer(16),
				WithCatalog([]tool.Tool{newNamedStubTool(t, "write_file")}),
				WithParallelWritePolicy(policy),
				WithPredefinedSpecs([]Spec{
					{Name: "writer", SystemPrompt: "write", Tools: []string{"write_file"}},
				}),
				WithSyncWaitTimeout(15*time.Second),
			)
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			newTestParent(t, mgr)
			defer mgr.Close()

			var mu coretools.MutationSerializer
			wrapped := coretools.SerializeMutating([]tool.Tool{NewSpawnAgentTool(mgr)}, &mu)
			spawnRN := wrapped[0].(interface {
				Run(adkagent.Context, any) (map[string]any, error)
			})

			enteredSelect := make(chan struct{})
			var selectOnce sync.Once
			waitCtx := &selectCheckpointCtx{
				Context: context.Background(),
				onDone: func() {
					if h, ok := mgr.Get("writer-1"); ok && h != nil {
						h.mu.Lock()
						claimed := h.sync == syncClaimed
						h.mu.Unlock()
						if claimed {
							selectOnce.Do(func() { close(enteredSelect) })
						}
					}
				},
			}

			spawnDone := make(chan error, 1)
			go func() {
				_, runErr := spawnRN.Run(&refusalToolCtx{StrictContextMock: adkagent.NewStrictContextMock(waitCtx)}, map[string]any{
					"agent": "writer",
					"goal":  "edit",
					"wait":  true,
				})
				spawnDone <- runErr
			}()

			select {
			case <-childEntered:
			case <-time.After(5 * time.Second):
				t.Fatal("writer child never started")
			}

			// Wait deterministically until awaitResultWithRelease has claimed
			// the handle, bypassed beforeWait, and entered its blocking select.
			select {
			case <-enteredSelect:
			case <-time.After(5 * time.Second):
				t.Fatal("spawn_agent never reached awaitResult select after sync claim")
			}

			if mu.TryLock() {
				mu.Unlock()
				t.Fatalf("policy=%s: mutation lock was released while shared-tree writer child is still running", policy)
			}
			finishChild()
			if err := <-spawnDone; err != nil {
				t.Fatalf("spawn_agent Run: %v", err)
			}
			if !mu.TryLock() {
				t.Fatalf("policy=%s: mutation lock still held after spawn_agent returned", policy)
			}
			mu.Unlock()
		})
	}
}

// TestSpawnAgentWait_ParentMutationProceedsWhileReadOnlyChildWaits
// proves deterministically that a parent mutating tool can acquire the
// mutation lock while spawn_agent {wait: true} is blocked on a
// read-only child (failing on pre-fix code where spawn_agent held the
// lock through awaitResult).
func TestSpawnAgentWait_ParentMutationProceedsWhileReadOnlyChildWaits(t *testing.T) {
	t.Parallel()

	childEntered := make(chan struct{})
	allowChildFinish := make(chan struct{})
	var enterOnce, finishOnce sync.Once
	finishChild := func() { finishOnce.Do(func() { close(allowChildFinish) }) }
	defer finishChild()

	prov := &dwellProvider{
		g: &dwellGauge{dwell: 0},
		onEnter: func(ctx context.Context) {
			enterOnce.Do(func() { close(childEntered) })
			select {
			case <-allowChildFinish:
			case <-ctx.Done():
			}
		},
	}
	mgr, err := NewManager(
		WithProvider(prov, "controlled"),
		WithMaxConcurrent(8),
		WithAlertBuffer(16),
		WithCatalog([]tool.Tool{newNamedStubTool(t, "grep")}),
		WithPredefinedSpecs([]Spec{
			{Name: "reader", SystemPrompt: "read", Tools: []string{"grep"}},
		}),
		WithSyncWaitTimeout(15*time.Second),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	newTestParent(t, mgr)
	defer mgr.Close()

	type empty struct{}
	parentMutEntered := make(chan struct{})
	parentMut, err := functiontool.New(
		functiontool.Config{Name: "mutate_tree", Description: "mutating parent tool"},
		func(_ adkagent.Context, _ empty) (empty, error) {
			close(parentMutEntered)
			finishChild()
			return empty{}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	var mu coretools.MutationSerializer
	wrapped := coretools.SerializeMutating([]tool.Tool{NewSpawnAgentTool(mgr), parentMut}, &mu)
	spawnRN := wrapped[0].(interface {
		Run(adkagent.Context, any) (map[string]any, error)
	})
	mutRN := wrapped[1].(interface {
		Run(adkagent.Context, any) (map[string]any, error)
	})

	spawnDone := make(chan error, 1)
	go func() {
		_, runErr := spawnRN.Run(&refusalToolCtx{StrictContextMock: adkagent.NewStrictContextMock(context.Background())}, map[string]any{
			"agent": "reader",
			"goal":  "read",
			"wait":  true,
		})
		spawnDone <- runErr
	}()

	select {
	case <-childEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("read-only child never started")
	}

	// Now invoke parentMut on the same MutationSerializer while the
	// read-only child is still blocked waiting for allowChildFinish.
	mutDone := make(chan error, 1)
	go func() {
		_, runErr := mutRN.Run(&refusalToolCtx{StrictContextMock: adkagent.NewStrictContextMock(context.Background())}, map[string]any{})
		mutDone <- runErr
	}()

	select {
	case <-parentMutEntered:
	case <-time.After(2 * time.Second):
		finishChild()
		<-spawnDone
		<-mutDone
		t.Fatal("parent mutating tool blocked behind waiting read-only spawn_agent (#1563)")
	}

	if err := <-mutDone; err != nil {
		t.Fatalf("parentMut Run: %v", err)
	}
	if err := <-spawnDone; err != nil {
		t.Fatalf("spawn_agent Run: %v", err)
	}
}

// TestSpawnAgentWait_ChildCannotReleaseParentMutationLock verifies that
// contextWithoutCancel strips the parent's mutation-lock release hook
// when launching a background child, so a waiting shared-tree writer
// child calling tools.ReleaseMutationLock(ctx) cannot unlock the
// parent's mutation serializer (#1563).
func TestSpawnAgentWait_ChildCannotReleaseParentMutationLock(t *testing.T) {
	t.Parallel()

	childTriedUnlock := make(chan struct{})
	allowChildFinish := make(chan struct{})
	var unlockOnce, finishOnce sync.Once
	finishChild := func() { finishOnce.Do(func() { close(allowChildFinish) }) }
	defer finishChild()

	mgr, err := NewManager(
		WithProvider(&dwellProvider{
			g: &dwellGauge{dwell: 0},
			onEnter: func(ctx context.Context) {
				// Must NOT unlock the parent's mutation lock.
				coretools.ReleaseMutationLock(ctx)
				unlockOnce.Do(func() { close(childTriedUnlock) })
				select {
				case <-allowChildFinish:
				case <-ctx.Done():
				}
			},
		}, "dwell"),
		WithMaxConcurrent(8),
		WithAlertBuffer(16),
		WithCatalog([]tool.Tool{newNamedStubTool(t, "write_file")}),
		WithParallelWritePolicy("refuse"),
		WithPredefinedSpecs([]Spec{
			{Name: "writer", SystemPrompt: "write", Tools: []string{"write_file"}},
		}),
		WithSyncWaitTimeout(15*time.Second),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	newTestParent(t, mgr)
	defer mgr.Close()

	var mu coretools.MutationSerializer
	wrapped := coretools.SerializeMutating([]tool.Tool{NewSpawnAgentTool(mgr)}, &mu)
	spawnRN := wrapped[0].(interface {
		Run(adkagent.Context, any) (map[string]any, error)
	})

	spawnDone := make(chan error, 1)
	go func() {
		_, runErr := spawnRN.Run(&refusalToolCtx{StrictContextMock: adkagent.NewStrictContextMock(context.Background())}, map[string]any{
			"agent": "writer",
			"goal":  "edit",
			"wait":  true,
		})
		spawnDone <- runErr
	}()

	select {
	case <-childTriedUnlock:
	case <-time.After(5 * time.Second):
		t.Fatal("writer child never entered")
	}

	if mu.TryLock() {
		mu.Unlock()
		t.Fatal("child goroutine unlocked parent's mutation lock through inherited context (#1563)")
	}
	finishChild()
	if err := <-spawnDone; err != nil {
		t.Fatalf("spawn_agent Run: %v", err)
	}
}

// TestSpawnAgent_RemainsClassifiedMutating pins that spawn_agent is NOT
// reclassified via ReadOnlyHinter (D2).
func TestSpawnAgent_RemainsClassifiedMutating(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	tl := NewSpawnAgentTool(mgr)
	if coretools.IsReadOnlyTool(tl) {
		t.Fatal("NewSpawnAgentTool must stay classified mutating, not read-only via ReadOnlyHinter")
	}
	if coretools.IsReadOnlyToolName(SpawnAgentToolName) {
		t.Fatal("spawn_agent must stay classified mutating in readOnlyBuiltins")
	}
}

// TestAwaitResultWithRelease_ReusedNamePreservesOtherHandleAlerts pins
// handle-scoped terminal-alert reclamation and lock retention on a
// failed sync claim (#1563):
//  1. When claimSync fails (already-closed handle OR syncPassed with
//     Done still open), awaitResultWithRelease keeps the mutation lock
//     held (does not call beforeWait) until Done closes and reclaim runs.
//  2. Reclaiming a later same-name handle (h2) preserves an earlier
//     unread fire-and-continue alert (h1) in m.alerts.
//  3. Reclaiming an earlier handle (h1) preserves a subsequent
//     same-name respawn's alert (h2) in m.alerts.
func TestAwaitResultWithRelease_ReusedNamePreservesOtherHandleAlerts(t *testing.T) {
	t.Parallel()

	drainAll := func(mgr *Manager) []Alert {
		var out []Alert
		for {
			select {
			case a := <-mgr.alerts:
				out = append(out, a)
			default:
				return out
			}
		}
	}

	t.Run("failed_claim_skips_early_release_until_reclaim_completes", func(t *testing.T) {
		t.Parallel()
		mgr, _ := newFakeManager(t)
		newTestParent(t, mgr)
		defer mgr.Close()

		// Handle passed takeSyncClaim (syncPassed) with Done still open,
		// about to push its terminal alert and close Done. Use a context
		// whose Done() signals once awaitResultWithRelease enters select,
		// deterministically keeping h.Done() open past claimSync.
		enteredSelect := make(chan struct{})
		var selectOnce sync.Once
		waitCtx := &selectCheckpointCtx{
			Context: context.Background(),
			onDone:  func() { selectOnce.Do(func() { close(enteredSelect) }) },
		}

		done := make(chan struct{})
		h := &Handle{
			Name:   "check",
			Branch: "bg.check",
			status: StatusCompleted,
			done:   done,
			sync:   syncPassed,
		}
		go func() {
			<-enteredSelect
			mgr.pushTerminalAlert(h, Alert{From: "check", Kind: "completed", Text: "fast", Timestamp: time.Now()})
			close(done)
		}()

		beforeWaitCalled := false
		res := mgr.awaitResultWithRelease(waitCtx, h, func() {
			beforeWaitCalled = true
		})
		if res.Status != "completed" {
			t.Fatalf("status = %q, want completed", res.Status)
		}
		if beforeWaitCalled {
			t.Fatal("beforeWait ran on a failed claimSync — mutation lock must stay held until reclaim completes")
		}
		if rem := drainAll(mgr); len(rem) != 0 {
			t.Fatalf("expected terminal alert reclaimed, got %+v", rem)
		}
	})

	t.Run("handle_without_terminal_alert_reclaims_nothing", func(t *testing.T) {
		t.Parallel()
		mgr, _ := newFakeManager(t)
		newTestParent(t, mgr)
		defer mgr.Close()

		// h1 never pushed a terminal alert (e.g. shouldAlert was false);
		// h2 reused the name and pushed its own alert. Reclaiming h1 must
		// NOT evict h2's alert.
		h1Done := make(chan struct{})
		close(h1Done)
		h1 := &Handle{Name: "check", Branch: "bg.check", status: StatusCompleted, done: h1Done}
		h2Done := make(chan struct{})
		close(h2Done)
		h2 := &Handle{Name: "check", Branch: "bg.check", status: StatusCompleted, done: h2Done}

		mgr.pushTerminalAlert(h2, Alert{From: "check", Kind: "completed", Text: "h2-done", Timestamp: time.Now()})
		mgr.reclaimTerminalAlert(h1)

		rem := drainAll(mgr)
		if len(rem) != 1 || rem[0].Text != "h2-done" {
			t.Fatalf("remaining alerts = %+v, want [h2-done] preserved when h1 never pushed an alert", rem)
		}
	})

	t.Run("reclaim_second_handle_preserves_earlier_unread_alert", func(t *testing.T) {
		t.Parallel()
		mgr, _ := newFakeManager(t)
		newTestParent(t, mgr)
		defer mgr.Close()

		h1Done := make(chan struct{})
		close(h1Done)
		h1 := &Handle{Name: "check", Branch: "bg.check", status: StatusCompleted, done: h1Done}
		h2Done := make(chan struct{})
		close(h2Done)
		h2 := &Handle{Name: "check", Branch: "bg.check", status: StatusCompleted, done: h2Done}

		t1 := time.Now().Add(-time.Second)
		t2 := time.Now()
		mgr.pushTerminalAlert(h1, Alert{From: "check", Kind: "completed", Text: "h1-fire-and-continue", Timestamp: t1})
		mgr.pushAlert(Alert{From: "check", Kind: "alert", Text: "progress", Timestamp: t2})
		mgr.pushTerminalAlert(h2, Alert{From: "check", Kind: "completed", Text: "h2-wait-true", Timestamp: t2})

		mgr.reclaimTerminalAlert(h2)
		rem := drainAll(mgr)
		if len(rem) != 2 {
			t.Fatalf("remaining alerts = %+v, want 2 (h1 terminal + progress)", rem)
		}
		if rem[0].Kind != "completed" || rem[0].Text != "h1-fire-and-continue" {
			t.Errorf("rem[0] = %+v, want h1-fire-and-continue preserved", rem[0])
		}
		if rem[1].Kind != "alert" || rem[1].Text != "progress" {
			t.Errorf("rem[1] = %+v, want progress preserved", rem[1])
		}
	})

	t.Run("reclaim_first_handle_preserves_later_respawn_alert", func(t *testing.T) {
		t.Parallel()
		mgr, _ := newFakeManager(t)
		newTestParent(t, mgr)
		defer mgr.Close()

		h1Done := make(chan struct{})
		close(h1Done)
		h1 := &Handle{Name: "check", Branch: "bg.check", status: StatusCompleted, done: h1Done}
		h2Done := make(chan struct{})
		close(h2Done)
		h2 := &Handle{Name: "check", Branch: "bg.check", status: StatusCompleted, done: h2Done}

		t1 := time.Now().Add(-time.Second)
		t2 := time.Now()
		mgr.pushAlert(Alert{From: "check", Kind: "alert", Text: "progress", Timestamp: t1})
		mgr.pushTerminalAlert(h1, Alert{From: "check", Kind: "completed", Text: "h1-done", Timestamp: t1})
		mgr.pushTerminalAlert(h2, Alert{From: "check", Kind: "completed", Text: "h2-done", Timestamp: t2})

		mgr.reclaimTerminalAlert(h1)
		rem := drainAll(mgr)
		if len(rem) != 2 {
			t.Fatalf("remaining alerts = %+v, want 2 (progress + h2-done)", rem)
		}
		if rem[0].Kind != "alert" || rem[0].Text != "progress" {
			t.Errorf("rem[0] = %+v, want progress alert", rem[0])
		}
		if rem[1].Kind != "completed" || rem[1].Text != "h2-done" {
			t.Errorf("rem[1] = %+v, want h2-done terminal alert", rem[1])
		}
	})

	t.Run("equal_timestamp_same_name_reclaims_only_exact_entry", func(t *testing.T) {
		t.Parallel()
		mgr, _ := newFakeManager(t)
		newTestParent(t, mgr)
		defer mgr.Close()

		h1Done := make(chan struct{})
		close(h1Done)
		h1 := &Handle{Name: "remote-w", Branch: "remote.remote-w", status: StatusCompleted, done: h1Done}
		h2Done := make(chan struct{})
		close(h2Done)
		h2 := &Handle{Name: "remote-w", Branch: "remote.remote-w", status: StatusCompleted, done: h2Done}

		// Identical wall-clock timestamp (no monotonic reading) and identical
		// From/Kind/Text, matching two remote spawner completions sharing a
		// coarse timestamp (#1563).
		fixedTS := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		mgr.pushTerminalAlert(h1, Alert{From: "remote-w", Kind: "completed", Text: "ok", Timestamp: fixedTS})
		mgr.pushAlert(Alert{From: "other", Kind: "alert", Text: "between", Timestamp: fixedTS})
		mgr.pushTerminalAlert(h2, Alert{From: "remote-w", Kind: "completed", Text: "ok", Timestamp: fixedTS})

		// Reclaiming h1 must remove ONLY h1's entry (index 0), preserving
		// "between" followed by h2's entry in exact order.
		mgr.reclaimTerminalAlert(h1)
		// Calling reclaimTerminalAlert(h1) again must NOT touch h2's entry
		// even though all exported Alert fields are identical.
		mgr.reclaimTerminalAlert(h1)

		rem := drainAll(mgr)
		if len(rem) != 2 {
			t.Fatalf("remaining alerts = %+v, want 2 ([between, h2])", rem)
		}
		if rem[0].From != "other" || rem[0].Text != "between" {
			t.Errorf("rem[0] = %+v, want other/between first (proving h1 was dropped, not h2)", rem[0])
		}
		if rem[1].From != "remote-w" || rem[1].Kind != "completed" || rem[1].Text != "ok" {
			t.Errorf("rem[1] = %+v, want h2's completed alert preserved", rem[1])
		}
	})
}

// TestPushAlertAndReclaimTerminalAlert_ConcurrentNoSilentDrop stresses
// concurrent pushAlert and reclaimTerminalAlert calls under -race to prove
// serialization under m.mu prevents pushAlert from racing reclaim's
// drain/restore and silently discarding an unrelated alert (#1563).
func TestPushAlertAndReclaimTerminalAlert_ConcurrentNoSilentDrop(t *testing.T) {
	t.Parallel()
	const (
		reclaimers = 40
		pushers    = 40
	)
	mgr, err := NewManager(
		WithProvider(&dwellProvider{g: &dwellGauge{}}, "m"),
		WithAlertBuffer(reclaimers+pushers+16),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	newTestParent(t, mgr)
	defer mgr.Close()

	handles := make([]*Handle, reclaimers)
	for i := range handles {
		done := make(chan struct{})
		close(done)
		handles[i] = &Handle{Name: "r", Branch: "bg.r", status: StatusCompleted, done: done}
		mgr.pushTerminalAlert(handles[i], Alert{From: "r", Kind: "completed", Text: "reclaim-me", Timestamp: time.Now()})
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for _, h := range handles {
			mgr.reclaimTerminalAlert(h)
		}
	}()
	go func() {
		defer wg.Done()
		for i := range pushers {
			mgr.pushAlert(Alert{From: "keep", Kind: "alert", Text: fmt.Sprintf("keep-%d", i), Timestamp: time.Now()})
		}
	}()
	wg.Wait()

	var kept int
	for {
		select {
		case a := <-mgr.alerts:
			if a.From != "keep" {
				t.Errorf("unexpected non-reclaimed alert: %+v", a)
			}
			kept++
		default:
			if kept != pushers {
				t.Fatalf("kept %d pushed alerts, want %d (alert dropped during concurrent reclaim)", kept, pushers)
			}
			return
		}
	}
}

type selectCheckpointCtx struct {
	context.Context
	onDone func()
}

func (c *selectCheckpointCtx) Done() <-chan struct{} {
	if c.onDone != nil {
		c.onDone()
	}
	return c.Context.Done()
}

type lockProbingRemoteSpawner struct {
	mu              *coretools.MutationSerializer
	events          chan RemoteAgentEvent
	closeOnce       sync.Once
	spawnCalled     atomic.Bool
	statusCalled    atomic.Bool
	spawnLockErr    atomic.Bool
	statLockErr     atomic.Bool
	spawnHasActx    atomic.Bool
	spawnHasInvCtx  atomic.Bool
	statusHasActx   atomic.Bool
	statusHasInvCtx atomic.Bool
}

func (s *lockProbingRemoteSpawner) closeEvents() {
	s.closeOnce.Do(func() {
		if s.events != nil {
			close(s.events)
		}
	})
}

func (s *lockProbingRemoteSpawner) Spawn(ctx context.Context, spec RemoteAgentSpec) (RemoteAgentHandle, error) {
	s.spawnCalled.Store(true)
	_, okActx := ctx.(adkagent.Context)
	s.spawnHasActx.Store(okActx)
	_, okInv := ctx.(adkagent.InvocationContext)
	s.spawnHasInvCtx.Store(okInv)
	coretools.ReleaseMutationLock(ctx)
	if s.mu.TryLock() {
		s.mu.Unlock()
		s.spawnLockErr.Store(true)
	}
	return &lockProbingRemoteHandle{id: spec.ID, events: s.events, spawner: s}, nil
}

type lockProbingRemoteHandle struct {
	id      string
	events  chan RemoteAgentEvent
	spawner *lockProbingRemoteSpawner
}

func (h *lockProbingRemoteHandle) ID() string { return h.id }
func (h *lockProbingRemoteHandle) Status(ctx context.Context) (RemoteAgentStatus, error) {
	h.spawner.statusCalled.Store(true)
	_, okActx := ctx.(adkagent.Context)
	h.spawner.statusHasActx.Store(okActx)
	_, okInv := ctx.(adkagent.InvocationContext)
	h.spawner.statusHasInvCtx.Store(okInv)
	coretools.ReleaseMutationLock(ctx)
	if h.spawner.mu.TryLock() {
		h.spawner.mu.Unlock()
		h.spawner.statLockErr.Store(true)
	}
	return RemoteStatusRunning, nil
}
func (h *lockProbingRemoteHandle) Stop(context.Context) error {
	h.spawner.closeEvents()
	return nil
}
func (h *lockProbingRemoteHandle) Events() <-chan RemoteAgentEvent { return h.events }

// TestSpawnRemoteAgent_SpawnerCannotReleaseParentMutationLock pins that
// NewSpawnRemoteAgentTool strips the mutation-lock release hook before
// handing ctx to a consumer RemoteAgentSpawner while preserving
// adkagent.Context / adkagent.InvocationContext type-assertability (#1563).
func TestSpawnRemoteAgent_SpawnerCannotReleaseParentMutationLock(t *testing.T) {
	t.Parallel()

	mgr, _ := newFakeManager(t)
	newTestParent(t, mgr)
	defer mgr.Close()

	var mu coretools.MutationSerializer
	spawner := &lockProbingRemoteSpawner{
		mu:     &mu,
		events: make(chan RemoteAgentEvent),
	}
	// Close the fake remote stream before mgr.Close() (LIFO defer order),
	// keeping it open across all spawn/status/lock assertions below.
	defer spawner.closeEvents()

	tl, err := NewSpawnRemoteAgentTool(spawner, mgr)
	if err != nil {
		t.Fatalf("NewSpawnRemoteAgentTool: %v", err)
	}
	wrapped := coretools.SerializeMutating([]tool.Tool{tl}, &mu)
	rn := wrapped[0].(interface {
		Run(adkagent.Context, any) (map[string]any, error)
	})
	res, err := rn.Run(&refusalToolCtx{StrictContextMock: adkagent.NewStrictContextMock(context.Background())}, map[string]any{
		"name":          "remote-1",
		"system_prompt": "do work",
		"goal":          "run",
	})
	if err != nil {
		t.Fatalf("spawn_remote_agent Run: %v", err)
	}
	if gotErr, _ := res["error"].(string); gotErr != "" {
		t.Fatalf("spawn_remote_agent returned refusal error: %s", gotErr)
	}
	if !spawner.spawnCalled.Load() || !spawner.statusCalled.Load() {
		t.Fatalf("probes did not execute: spawnCalled=%v statusCalled=%v", spawner.spawnCalled.Load(), spawner.statusCalled.Load())
	}
	if !spawner.spawnHasActx.Load() || !spawner.spawnHasInvCtx.Load() {
		t.Fatalf("RemoteAgentSpawner.Spawn lost agent.Context/InvocationContext type-assertability: actx=%v inv=%v",
			spawner.spawnHasActx.Load(), spawner.spawnHasInvCtx.Load())
	}
	if !spawner.statusHasActx.Load() || !spawner.statusHasInvCtx.Load() {
		t.Fatalf("RemoteAgentHandle.Status lost agent.Context/InvocationContext type-assertability: actx=%v inv=%v",
			spawner.statusHasActx.Load(), spawner.statusHasInvCtx.Load())
	}
	if spawner.spawnLockErr.Load() {
		t.Fatal("RemoteAgentSpawner.Spawn unlocked parent's mutation lock")
	}
	if spawner.statLockErr.Load() {
		t.Fatal("RemoteAgentHandle.Status unlocked parent's mutation lock")
	}
}

// TestSpawnAgentWait_OrchestratorChildPreventsGrandchildOverlapWithParent
// pins that a child granted only read-only tools plus spawn_agent (not
// itself a direct writer) still retains the parent's mutation lock
// across wait: true under "refuse" so the parent's own same-response
// mutations cannot overlap a writer grandchild spawned by that child,
// while still keeping writesFS=false so the orchestrator can spawn a
// writer grandchild under "refuse" without self-refusing (#1563).
func TestSpawnAgentWait_OrchestratorChildPreventsGrandchildOverlapWithParent(t *testing.T) {
	t.Parallel()
	gauge := &dwellGauge{dwell: 150 * time.Millisecond}
	var grandchildRan, parentMutRan atomic.Int32
	var orchRespErr atomic.Value

	// orch calls spawn_agent {agent: "writer", wait: true} once, then finishes.
	orchLLM := &multiCallParentLLM{
		calls: []*genai.FunctionCall{
			{ID: "gc-1", Name: SpawnAgentToolName, Args: map[string]any{"agent": "writer", "goal": "edit", "wait": true}},
		},
	}
	writerProv := &dwellProvider{
		g: gauge,
		onEnter: func(context.Context) {
			grandchildRan.Add(1)
		},
	}

	mgr, err := NewManager(
		WithProvider(writerProv, "writer"),
		WithMaxConcurrent(8),
		WithMaxDepth(2),
		WithAlertBuffer(16),
		WithParallelWritePolicy("refuse"),
		WithSyncWaitTimeout(15*time.Second),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	if err := mgr.SetSubagentTemplates([]SubagentTemplate{
		{
			Name:        "orch",
			Instruction: "delegate to writer",
			Tools:       []tool.Tool{newNamedStubTool(t, "grep"), NewSpawnAgentTool(mgr)},
			ModelFactory: func(context.Context) (adkmodel.LLM, error) {
				return orchLLM, nil
			},
		},
		{
			Name:        "writer",
			Instruction: "write files",
			Tools:       []tool.Tool{newNamedStubTool(t, "write_file")},
			ModelFactory: func(ctx context.Context) (adkmodel.LLM, error) {
				return writerProv.Model(ctx, "writer")
			},
		},
	}); err != nil {
		t.Fatalf("SetSubagentTemplates: %v", err)
	}

	type empty struct{}
	parentMut, err := functiontool.New(
		functiontool.Config{Name: "mutate_tree", Description: "mutating parent tool"},
		func(ctx adkagent.Context, _ empty) (empty, error) {
			parentMutRan.Add(1)
			gauge.visit(ctx)
			return empty{}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	parentLLM := &multiCallParentLLM{
		calls: []*genai.FunctionCall{
			{ID: "call-orch", Name: SpawnAgentToolName, Args: map[string]any{"agent": "orch", "goal": "orchestrate", "wait": true}},
			{ID: "call-mut", Name: "mutate_tree", Args: map[string]any{}},
		},
	}
	parent, err := agent.New(parentLLM,
		agent.WithTools(append(NewSpawnTools(mgr), parentMut)),
		agent.WithBackgroundManager(mgr),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	runParentTurn(t, parent)

	for _, fr := range orchLLM.functionResponses() {
		if e, _ := fr.Response["error"].(string); e != "" {
			orchRespErr.Store(e)
		}
	}
	if e, _ := orchRespErr.Load().(string); e != "" {
		t.Fatalf("orchestrator failed to spawn writer grandchild under refuse: %s", e)
	}
	if grandchildRan.Load() != 1 || parentMutRan.Load() != 1 {
		t.Fatalf("expected grandchildRan=1 parentMutRan=1, got %d and %d", grandchildRan.Load(), parentMutRan.Load())
	}
	if max := gauge.maxInFlight.Load(); max != 1 {
		t.Fatalf("maxInFlight = %d, want 1 — parent mutation overlapped writer grandchild spawned by read-only orchestrator", max)
	}
}

// TestSpawnAgentWait_OrchestratorChildHoldsParentLockUnderRefuse
// deterministically verifies that a spawner-capable read-only child
// keeps the parent's mutation lock held while waiting under "refuse"
// while leaving h.writesFS == false (#1563).
func TestSpawnAgentWait_OrchestratorChildHoldsParentLockUnderRefuse(t *testing.T) {
	t.Parallel()
	childEntered := make(chan struct{})
	allowChildFinish := make(chan struct{})
	var enterOnce, finishOnce sync.Once
	finishChild := func() { finishOnce.Do(func() { close(allowChildFinish) }) }
	defer finishChild()

	prov := &dwellProvider{
		g: &dwellGauge{dwell: 0},
		onEnter: func(ctx context.Context) {
			enterOnce.Do(func() { close(childEntered) })
			select {
			case <-allowChildFinish:
			case <-ctx.Done():
			}
		},
	}
	mgr, err := NewManager(
		WithProvider(prov, "controlled"),
		WithMaxConcurrent(8),
		WithAlertBuffer(16),
		WithParallelWritePolicy("refuse"),
		WithSyncWaitTimeout(15*time.Second),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := mgr.SetSubagentTemplates([]SubagentTemplate{{
		Name:        "orch",
		Instruction: "orchestrate",
		Tools:       []tool.Tool{newNamedStubTool(t, "grep"), NewSpawnAgentTool(mgr)},
		ModelFactory: func(ctx context.Context) (adkmodel.LLM, error) {
			return prov.Model(ctx, "controlled")
		},
	}}); err != nil {
		t.Fatalf("SetSubagentTemplates: %v", err)
	}
	newTestParent(t, mgr)
	defer mgr.Close()

	var mu coretools.MutationSerializer
	wrapped := coretools.SerializeMutating([]tool.Tool{NewSpawnAgentTool(mgr)}, &mu)
	spawnRN := wrapped[0].(interface {
		Run(adkagent.Context, any) (map[string]any, error)
	})

	enteredSelect := make(chan struct{})
	var selectOnce sync.Once
	waitCtx := &selectCheckpointCtx{
		Context: context.Background(),
		onDone: func() {
			if h, ok := mgr.Get("orch-1"); ok && h != nil {
				h.mu.Lock()
				claimed := h.sync == syncClaimed
				h.mu.Unlock()
				if claimed {
					selectOnce.Do(func() { close(enteredSelect) })
				}
			}
		},
	}

	spawnDone := make(chan error, 1)
	go func() {
		_, runErr := spawnRN.Run(&refusalToolCtx{StrictContextMock: adkagent.NewStrictContextMock(waitCtx)}, map[string]any{
			"agent": "orch",
			"goal":  "orchestrate",
			"wait":  true,
		})
		spawnDone <- runErr
	}()

	select {
	case <-childEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("orchestrator child never started")
	}

	select {
	case <-enteredSelect:
	case <-time.After(5 * time.Second):
		t.Fatal("spawn_agent never reached awaitResult select after sync claim")
	}

	h, ok := mgr.Get("orch-1")
	if !ok || h == nil {
		t.Fatal("missing orch-1 handle")
	}
	if h.writesFS {
		t.Fatal("orchestrator writesFS = true, want false so it can spawn a writer grandchild under refuse")
	}
	if mu.TryLock() {
		mu.Unlock()
		t.Fatal("parent mutation lock released while spawner-capable orchestrator child is waiting under refuse")
	}
	finishChild()
	if err := <-spawnDone; err != nil {
		t.Fatalf("spawn_agent Run: %v", err)
	}
}

// TestSpawnAgentWait_OrchestratorChildReleasesLockUnderWorktreePolicy
// verifies that under safety.parallel_subagent_writes="worktree",
// spawner-capable read-only children release the parent's mutation lock
// and overlap concurrently because any writer grandchild they spawn
// receives its own isolated git worktree (#1563).
func TestSpawnAgentWait_OrchestratorChildReleasesLockUnderWorktreePolicy(t *testing.T) {
	t.Parallel()
	barrier := newOverlapBarrier(3 * time.Second)
	prov := &barrierProvider{b: barrier}
	mgr, err := NewManager(
		WithProvider(prov, "barrier"),
		WithMaxConcurrent(8),
		WithAlertBuffer(16),
		WithParallelWritePolicy("worktree"),
		WithSyncWaitTimeout(15*time.Second),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	if err := mgr.SetSubagentTemplates([]SubagentTemplate{
		{
			Name:        "orch_a",
			Instruction: "orchestrate A",
			Tools:       []tool.Tool{newNamedStubTool(t, "grep"), NewSpawnAgentTool(mgr)},
			ModelFactory: func(ctx context.Context) (adkmodel.LLM, error) {
				return prov.Model(ctx, "barrier")
			},
		},
		{
			Name:        "orch_b",
			Instruction: "orchestrate B",
			Tools:       []tool.Tool{newNamedStubTool(t, "grep"), NewSpawnAgentTool(mgr)},
			ModelFactory: func(ctx context.Context) (adkmodel.LLM, error) {
				return prov.Model(ctx, "barrier")
			},
		},
	}); err != nil {
		t.Fatalf("SetSubagentTemplates: %v", err)
	}

	parentLLM := &multiCallParentLLM{
		calls: []*genai.FunctionCall{
			{ID: "call-a", Name: SpawnAgentToolName, Args: map[string]any{"agent": "orch_a", "goal": "A", "wait": true}},
			{ID: "call-b", Name: SpawnAgentToolName, Args: map[string]any{"agent": "orch_b", "goal": "B", "wait": true}},
		},
	}
	parent, err := agent.New(parentLLM,
		agent.WithTools(NewSpawnTools(mgr)),
		agent.WithBackgroundManager(mgr),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	runParentTurn(t, parent)

	if ran := barrier.ran.Load(); ran != 2 {
		t.Fatalf("orchestrators ran = %d, want 2", ran)
	}
	if barrier.timedOut.Load() || barrier.maxInFlight.Load() < 2 {
		t.Fatalf("worktree-policy orchestrator wait:true fan-out did not overlap: maxInFlight=%d timedOut=%v",
			barrier.maxInFlight.Load(), barrier.timedOut.Load())
	}
}

// TestSpawn_BuildModelCannotReleaseParentMutationLock pins that launch passes
// WithoutMutationLock(ctx) to rs.buildModel so a consumer ModelFactory or
// Provider.Model cannot release the parent's mutation lock while preserving
// unrelated context values (#1563).
func TestSpawn_BuildModelCannotReleaseParentMutationLock(t *testing.T) {
	t.Parallel()

	type customKey struct{}
	var (
		mu             coretools.MutationSerializer
		factoryCalled  atomic.Bool
		factoryLockErr atomic.Bool
		factorySawVal  atomic.Bool
	)
	prov := &dwellProvider{g: &dwellGauge{dwell: 0}}
	mgr, err := NewManager(
		WithProvider(prov, "controlled"),
		WithMaxConcurrent(4),
		WithAlertBuffer(8),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := mgr.SetSubagentTemplates([]SubagentTemplate{{
		Name:        "probe",
		Instruction: "probe model factory",
		Tools:       []tool.Tool{newNamedStubTool(t, "grep")},
		ModelFactory: func(ctx context.Context) (adkmodel.LLM, error) {
			factoryCalled.Store(true)
			factorySawVal.Store(ctx.Value(customKey{}) == "kept")
			coretools.ReleaseMutationLock(ctx)
			if mu.TryLock() {
				mu.Unlock()
				factoryLockErr.Store(true)
			}
			return prov.Model(ctx, "controlled")
		},
	}}); err != nil {
		t.Fatalf("SetSubagentTemplates: %v", err)
	}
	newTestParent(t, mgr)
	defer mgr.Close()

	wrapped := coretools.SerializeMutating([]tool.Tool{NewSpawnAgentTool(mgr)}, &mu)
	rn := wrapped[0].(interface {
		Run(adkagent.Context, any) (map[string]any, error)
	})
	baseCtx := context.WithValue(context.Background(), customKey{}, "kept")
	res, err := rn.Run(&refusalToolCtx{StrictContextMock: adkagent.NewStrictContextMock(baseCtx)}, map[string]any{
		"agent": "probe",
		"goal":  "check",
		"wait":  false,
	})
	if err != nil {
		t.Fatalf("spawn_agent Run: %v", err)
	}
	if gotErr, _ := res["error"].(string); gotErr != "" {
		t.Fatalf("spawn_agent refused: %s", gotErr)
	}
	if !factoryCalled.Load() {
		t.Fatal("ModelFactory was not called")
	}
	if !factorySawVal.Load() {
		t.Fatal("ModelFactory lost unrelated context value")
	}
	if factoryLockErr.Load() {
		t.Fatal("ModelFactory unlocked parent's mutation lock")
	}
}

// TestSpawnAgentWait_SingleTurnTemplateReleasesLockUnderRefuse pins that a
// single_turn template registered with spawn_agent (or write tools) cannot
// actually invoke them (buildSpawnTools discards tools for single_turn), so
// classifySpawnWriteExposure does not retain the parent mutation lock under
// "refuse" (#1563).
func TestSpawnAgentWait_SingleTurnTemplateReleasesLockUnderRefuse(t *testing.T) {
	t.Parallel()
	barrier := newOverlapBarrier(3 * time.Second)
	prov := &barrierProvider{b: barrier}
	mgr, err := NewManager(
		WithProvider(prov, "barrier"),
		WithMaxConcurrent(8),
		WithAlertBuffer(16),
		WithParallelWritePolicy("refuse"),
		WithSyncWaitTimeout(15*time.Second),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	// Unit-level classification check on effective tool grant.
	useWT, writesFS, holdsLock := mgr.classifySpawnWriteExposure(resolvedSpawn{
		subagentMode: agent.SubagentModeSingleTurn,
		tools:        []tool.Tool{NewSpawnAgentTool(mgr), newNamedStubTool(t, "write_file")},
	})
	if useWT || writesFS || holdsLock {
		t.Fatalf("single_turn classifySpawnWriteExposure = (useWT=%v, writesFS=%v, holdsLock=%v), want all false",
			useWT, writesFS, holdsLock)
	}

	if err := mgr.SetSubagentTemplates([]SubagentTemplate{
		{
			Name:         "single_a",
			Instruction:  "single turn A",
			SubagentMode: agent.SubagentModeSingleTurn,
			Tools:        []tool.Tool{newNamedStubTool(t, "grep"), NewSpawnAgentTool(mgr)},
			ModelFactory: func(ctx context.Context) (adkmodel.LLM, error) {
				return prov.Model(ctx, "barrier")
			},
		},
		{
			Name:         "single_b",
			Instruction:  "single turn B",
			SubagentMode: agent.SubagentModeSingleTurn,
			Tools:        []tool.Tool{newNamedStubTool(t, "grep"), NewSpawnAgentTool(mgr)},
			ModelFactory: func(ctx context.Context) (adkmodel.LLM, error) {
				return prov.Model(ctx, "barrier")
			},
		},
	}); err != nil {
		t.Fatalf("SetSubagentTemplates: %v", err)
	}

	parentLLM := &multiCallParentLLM{
		calls: []*genai.FunctionCall{
			{ID: "call-a", Name: SpawnAgentToolName, Args: map[string]any{"agent": "single_a", "goal": "A", "wait": true}},
			{ID: "call-b", Name: SpawnAgentToolName, Args: map[string]any{"agent": "single_b", "goal": "B", "wait": true}},
		},
	}
	parent, err := agent.New(parentLLM,
		agent.WithTools(NewSpawnTools(mgr)),
		agent.WithBackgroundManager(mgr),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	runParentTurn(t, parent)

	if ran := barrier.ran.Load(); ran != 2 {
		t.Fatalf("single_turn children ran = %d, want 2", ran)
	}
	if barrier.timedOut.Load() || barrier.maxInFlight.Load() < 2 {
		t.Fatalf("single_turn wait:true fan-out under refuse did not overlap: maxInFlight=%d timedOut=%v",
			barrier.maxInFlight.Load(), barrier.timedOut.Load())
	}
}

func TestPushAlert_NonPositiveAlertBufferDoesNotDeadlock(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t, WithAlertBuffer(0))
	if cap(mgr.Alerts()) <= 0 {
		t.Fatalf("cap(mgr.Alerts()) = %d, want > 0 default buffer", cap(mgr.Alerts()))
	}
	mgr.pushAlert(Alert{From: "w1", Kind: "alert", Text: "hello"})
	select {
	case got := <-mgr.Alerts():
		if got.Text != "hello" {
			t.Fatalf("alert text = %q, want hello", got.Text)
		}
	default:
		t.Fatal("expected buffered alert after pushAlert")
	}

	// Defensive guard: even a hand-constructed unbuffered alert channel must
	// drop instead of spinning forever while holding m.mu.
	unbuf := &Manager{alerts: make(chan Alert)}
	unbuf.mu.Lock()
	dropped := unbuf.enqueueAlertLocked(nil, Alert{From: "w2", Kind: "alert", Text: "dropped"})
	gotDropped := unbuf.droppedAlerts
	unbuf.mu.Unlock()
	if len(dropped) != 1 || gotDropped != 1 {
		t.Fatalf("unbuffered enqueue: dropped=%d droppedAlerts=%d, want 1/1", len(dropped), gotDropped)
	}
}
