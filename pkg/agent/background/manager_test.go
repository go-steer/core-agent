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
	"errors"
	"iter"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/agent/internal/subsession"
	"github.com/go-steer/core-agent/v3/pkg/attach/wire"
	"github.com/go-steer/core-agent/v3/pkg/models"
	"github.com/go-steer/core-agent/v3/pkg/models/mock"
	"github.com/go-steer/core-agent/v3/pkg/usage"
)

// newNamedStubTool returns a no-op tool whose Name() is `name`. Used
// by catalog-lookup tests that need a tool with a controlled name
// outside the auto-wired set (schedule_next_turn, report_done, etc.).
func newNamedStubTool(t *testing.T, name string) tool.Tool {
	t.Helper()
	type empty struct{}
	tl, err := functiontool.New(
		functiontool.Config{Name: name, Description: "stub"},
		func(_ adkagent.Context, _ empty) (empty, error) { return empty{}, nil },
	)
	if err != nil {
		t.Fatalf("functiontool.New(%q): %v", name, err)
	}
	return tl
}

func newFakeManager(t *testing.T, extra ...ManagerOption) (*Manager, models.Provider) {
	t.Helper()
	prov := mock.NewEcho()
	opts := []ManagerOption{
		WithProvider(prov, "echo"),
		WithMaxConcurrent(4),
		WithAlertBuffer(16),
	}
	opts = append(opts, extra...)
	mgr, err := NewManager(opts...)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return mgr, prov
}

// newTestParent constructs a real *Agent wired to the manager and
// backed by the echo mock provider. Tests use this rather than a
// bare struct literal so the session.Service + agent wiring is
// realistic (Spawn dereferences both).
func newTestParent(t *testing.T, mgr *Manager) *agent.Agent {
	t.Helper()
	llm, err := mock.NewEcho().Model(context.Background(), "echo")
	if err != nil {
		t.Fatalf("mock provider Model: %v", err)
	}
	a, err := agent.New(llm, agent.WithBackgroundManager(mgr))
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	return a
}

func TestNewBackgroundAgentManager_ProviderRequired(t *testing.T) {
	t.Parallel()
	_, err := NewManager()
	if err == nil {
		t.Fatalf("expected error when provider is missing")
	}
}

func TestNewBackgroundAgentManager_ModelIDRequired(t *testing.T) {
	t.Parallel()
	_, err := NewManager(WithProvider(mock.NewEcho(), ""))
	if err == nil {
		t.Fatalf("expected error when modelID is empty")
	}
}

func TestSpawn_ParentRequired(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	_, err := mgr.Spawn(context.Background(), "", Spec{
		Name: "x", SystemPrompt: "go", Goal: "go",
	})
	if !errors.Is(err, ErrNoParent) {
		t.Errorf("expected ErrNoParent; got %v", err)
	}
}

// The spawn door of the host's unpriced-model policy: the check sees the
// model and backend the spawn would bill on, and its refusal stops the
// spawn before a slot is reserved or a model is built.
func TestSpawn_PricingCheckRefusesBeforeLaunch(t *testing.T) {
	t.Parallel()
	prov := mock.NewEcho()
	refusal := errors.New("cost ceiling: model has no price")
	var got SpawnPricing
	mgr, err := NewManager(
		WithProvider(prov, "echo"),
		WithSpawnPricingCheck(func(s SpawnPricing) error {
			got = s
			return refusal
		}),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	newTestParent(t, mgr)
	h, err := mgr.Spawn(context.Background(), "", Spec{Name: "x", SystemPrompt: "go", Goal: "go", ModelID: "house/model"})
	if !errors.Is(err, refusal) || h != nil {
		t.Fatalf("Spawn = (%v, %v), want the pricing check's refusal and no handle", h, err)
	}
	if got.ModelID != "house/model" || got.Backend != models.BackendOf(prov) {
		t.Errorf("check asked about (%q, %q), want the spawn's model on the provider's backend %q", got.ModelID, got.Backend, models.BackendOf(prov))
	}
	if n := len(mgr.ListSubagents()); n != 0 {
		t.Errorf("a refused spawn left %d subagent(s) registered", n)
	}
}

// TestSpawn_PricingCheckIsToldWhoWroteTheBudget pins what the host's
// unpriced-model policy needs from each door: the budget a spawn runs
// under, and whether an operator wrote it. An attach caller's
// max_cost_usd, a declared subagent's configured budget and a predefined
// spec's own budget (even tightened) are explicit, so the host refuses
// them on a model nobody prices; the manager default and a budget the
// parent's model chose in spawn_agent are not, so the host only warns. If every door reported explicit=false, an operator's
// budget would be silently counted at $0.
func TestSpawn_PricingCheckIsToldWhoWroteTheBudget(t *testing.T) {
	t.Parallel()
	prov := mock.NewEcho()
	refusal := errors.New("stop here")
	echoFactory := func(c context.Context) (adkmodel.LLM, error) { return prov.Model(c, "m") }
	var got []SpawnPricing
	mgr, err := NewManager(
		WithProvider(prov, "echo"),
		WithSmallModelID("small-model"),
		WithSubagentTemplates([]SubagentTemplate{
			{Name: "budgeted", ModelFactory: echoFactory, ModelID: "m", Budgets: Budgets{MaxCost: 0.5}},
			{Name: "plain", ModelFactory: echoFactory, ModelID: "m"},
		}),
		WithPredefinedSpecs([]Spec{
			{Name: "curated", SystemPrompt: "go", Budgets: Budgets{MaxCost: 0.4}},
			{Name: "uncurated", SystemPrompt: "go"},
		}),
		WithSpawnPricingCheck(func(s SpawnPricing) error {
			got = append(got, s)
			return refusal
		}),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	newTestParent(t, mgr)
	ctx := context.Background()
	spec := func(budgets Budgets) Spec {
		return Spec{Name: "x", SystemPrompt: "go", Goal: "go", Budgets: budgets}
	}
	steps := []struct {
		door  string
		spawn func() error
		want  SpawnPricing
	}{
		{"spawn_agent, default budget", func() error { _, err := mgr.Spawn(ctx, "", spec(Budgets{})); return err },
			SpawnPricing{MaxCost: 1.0}},
		{"spawn_agent, model-written budget", func() error { _, err := mgr.Spawn(ctx, "", spec(Budgets{MaxCost: 3})); return err },
			SpawnPricing{MaxCost: 3}},
		{"attach, no budget", func() error {
			_, err := mgr.SpawnSubagent(ctx, wire.SubagentSpec{Name: "x", SystemPrompt: "go", Goal: "go"})
			return err
		},
			SpawnPricing{MaxCost: 1.0}},
		{"attach, caller's budget", func() error {
			_, err := mgr.SpawnSubagent(ctx, wire.SubagentSpec{Name: "x", SystemPrompt: "go", Goal: "go", Budgets: wire.SubagentBudget{MaxCostUSD: 2.5}})
			return err
		}, SpawnPricing{MaxCost: 2.5, MaxCostExplicit: true}},
		{"declared subagent downshifted to small", func() error {
			_, err := mgr.SpawnTemplate(ctx, "", "budgeted", RefOverrides{Goal: "go", Model: "small"}, "")
			return err
		}, SpawnPricing{ModelID: "small-model", MaxCost: 0.5, MaxCostExplicit: true}},
		{"declared subagent with no budget", func() error {
			_, err := mgr.SpawnTemplate(ctx, "", "plain", RefOverrides{Goal: "go"}, "")
			return err
		}, SpawnPricing{ModelID: "m", MaxCost: 1.0}},
		{"predefined spec with its own budget", func() error {
			_, err := mgr.SpawnRef(ctx, "", "curated", "go", RefOverrides{}, "")
			return err
		}, SpawnPricing{MaxCost: 0.4, MaxCostExplicit: true}},
		{"predefined spec's budget tightened by the model", func() error {
			_, err := mgr.SpawnRef(ctx, "", "curated", "go", RefOverrides{Budgets: Budgets{MaxCost: 0.2}}, "")
			return err
		}, SpawnPricing{MaxCost: 0.2, MaxCostExplicit: true}},
		{"predefined spec with no budget, model-written", func() error {
			_, err := mgr.SpawnRef(ctx, "", "uncurated", "go", RefOverrides{Budgets: Budgets{MaxCost: 3}}, "")
			return err
		}, SpawnPricing{MaxCost: 3}},
	}
	for i, step := range steps {
		if err := step.spawn(); !errors.Is(err, refusal) {
			t.Fatalf("%s: err = %v, want the pricing check's refusal", step.door, err)
		}
		if len(got) != i+1 {
			t.Fatalf("%s: pricing check asked %d time(s), want %d", step.door, len(got), i+1)
		}
		g := got[i]
		if g.MaxCost != step.want.MaxCost || g.MaxCostExplicit != step.want.MaxCostExplicit {
			t.Errorf("%s: check saw MaxCost=$%.2f explicit=%v, want $%.2f explicit=%v", step.door, g.MaxCost, g.MaxCostExplicit, step.want.MaxCost, step.want.MaxCostExplicit)
		}
		if step.want.ModelID != "" && g.ModelID != step.want.ModelID {
			t.Errorf("%s: check saw model %q, want %q", step.door, g.ModelID, step.want.ModelID)
		}
	}
}

func TestSpawn_RejectsInvalidName(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	// Attach a parent so we get past the parent-presence check.
	newTestParent(t, mgr)

	cases := []string{"", " ", "has space", "has.dot", "has/slash"}
	for _, name := range cases {
		_, err := mgr.Spawn(context.Background(), "", Spec{
			Name: name, SystemPrompt: "go", Goal: "go",
		})
		if err == nil {
			t.Errorf("expected error for invalid name %q", name)
		}
	}
}

func TestSpawn_RejectsMissingSystemPromptOrGoal(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	newTestParent(t, mgr)

	if _, err := mgr.Spawn(context.Background(), "", Spec{Name: "n", Goal: "g"}); err == nil {
		t.Errorf("expected error when SystemPrompt is missing")
	}
	if _, err := mgr.Spawn(context.Background(), "", Spec{Name: "n", SystemPrompt: "p"}); err == nil {
		t.Errorf("expected error when Goal is missing")
	}
}

func TestSpawn_DepthCap(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	newTestParent(t, mgr)
	// Default cap is 2; simulate depth 2 in ctx so Spawn rejects.
	ctx := subsession.WithDepth(context.Background(), 2)
	_, err := mgr.Spawn(ctx, "", Spec{Name: "n", SystemPrompt: "p", Goal: "g"})
	if !errors.Is(err, ErrDepthExceeded) {
		t.Errorf("expected ErrDepthExceeded; got %v", err)
	}
}

func TestSpawn_UnknownToolReturnsError(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	newTestParent(t, mgr)
	_, err := mgr.Spawn(context.Background(), "", Spec{
		Name: "n", SystemPrompt: "p", Goal: "g",
		Tools: []string{"no_such_tool"},
	})
	if !errors.Is(err, ErrUnknownTool) {
		t.Errorf("expected ErrUnknownTool; got %v", err)
	}
	// The reservation should have been undone.
	if _, ok := mgr.Get("n"); ok {
		t.Errorf("manager should not have a handle after a failed Spawn")
	}
}

func TestSpawn_NameMustBeUnique(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	parent := newTestParent(t, mgr)
	_ = parent
	// First Spawn should succeed (echo provider means RunAutonomous
	// runs against a no-op model).
	h, err := mgr.Spawn(context.Background(), "", Spec{
		Name: "shared", SystemPrompt: "p", Goal: "g",
	})
	if err != nil {
		t.Fatalf("first Spawn: %v", err)
	}
	defer mgr.Close()
	if h == nil {
		t.Fatal("Spawn returned nil handle on success")
	}
	// Second Spawn with the same name should reject before launching.
	_, err = mgr.Spawn(context.Background(), "", Spec{
		Name: "shared", SystemPrompt: "p", Goal: "g",
	})
	if !errors.Is(err, ErrSubagentExists) {
		t.Errorf("expected ErrSubagentExists on duplicate name; got %v", err)
	}
}

func TestManager_Stop_TransitionsToStopped(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	parent := newTestParent(t, mgr)
	_ = parent
	h, err := mgr.Spawn(context.Background(), "", Spec{
		Name: "stopme", SystemPrompt: "p", Goal: "g",
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if err := mgr.Stop("stopme"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case <-h.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("subagent goroutine didn't exit after Stop")
	}
	if h.Status() != StatusStopped {
		t.Errorf("status after Stop = %v, want StatusStopped", h.Status())
	}
}

func TestManager_Close_StopsEverything(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	newTestParent(t, mgr)
	for _, name := range []string{"a", "b", "c"} {
		if _, err := mgr.Spawn(context.Background(), "", Spec{
			Name: name, SystemPrompt: "p", Goal: "g",
		}); err != nil {
			t.Fatalf("spawn %s: %v", name, err)
		}
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Second Close is a no-op.
	if err := mgr.Close(); err != nil {
		t.Errorf("Close second call: %v", err)
	}
	// New Spawn after Close should reject.
	_, err := mgr.Spawn(context.Background(), "", Spec{
		Name: "after", SystemPrompt: "p", Goal: "g",
	})
	if !errors.Is(err, ErrManagerClosed) {
		t.Errorf("expected ErrManagerClosed after Close; got %v", err)
	}
}

func TestManager_Close_AbandonsWedgedSubagent(t *testing.T) {
	// Not t.Parallel(): mutates the package-level closeDrainTimeout.
	old := closeDrainTimeout
	closeDrainTimeout = 100 * time.Millisecond
	t.Cleanup(func() { closeDrainTimeout = old })

	mgr, _ := newFakeManager(t)
	newTestParent(t, mgr)
	// A healthy subagent that exits on cancel...
	if _, err := mgr.Spawn(context.Background(), "", Spec{
		Name: "healthy", SystemPrompt: "p", Goal: "g",
	}); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	// ...plus a wedged handle whose done channel never closes — the
	// stand-in for a tool stuck in uninterruptible I/O.
	wedged := &Handle{Name: "wedged", done: make(chan struct{})}
	mgr.mu.Lock()
	mgr.agents["wedged"] = wedged
	mgr.mu.Unlock()

	start := time.Now()
	err := mgr.Close()
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Close = nil, want straggler error for the wedged subagent")
	}
	if !strings.Contains(err.Error(), "1 subagent(s) still running") {
		t.Errorf("Close error = %q, want it to count 1 straggler", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("Close blocked %v; the drain wait must be bounded", elapsed)
	}
	// Second Close stays a no-op even after a timed-out first Close.
	if err := mgr.Close(); err != nil {
		t.Errorf("Close second call: %v", err)
	}
}

func TestPushAlert_DropsOldestWhenFull(t *testing.T) {
	t.Parallel()
	mgr, err := NewManager(
		WithProvider(mock.NewEcho(), "echo"),
		WithAlertBuffer(2),
	)
	if err != nil {
		t.Fatalf("manager: %v", err)
	}
	// Fill the buffer.
	mgr.pushAlert(Alert{From: "a", Text: "1"})
	mgr.pushAlert(Alert{From: "a", Text: "2"})
	// Third push triggers drop-oldest.
	mgr.pushAlert(Alert{From: "a", Text: "3"})

	got := []string{}
drain:
	for {
		select {
		case a := <-mgr.alerts:
			got = append(got, a.Text)
		case <-time.After(50 * time.Millisecond):
			break drain
		}
	}
	if len(got) != 2 || got[0] != "2" || got[1] != "3" {
		t.Errorf("expected [\"2\", \"3\"] after drop-oldest; got %v", got)
	}
}

func TestPrependPendingAlerts_NoAlertsNoChange(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	got := mgr.PrependPendingAlerts("hello")
	if got != "hello" {
		t.Errorf("expected unchanged prompt; got %q", got)
	}
}

func TestPrependPendingAlerts_PrependsAndDrains(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	mgr.pushAlert(Alert{From: "watch-prod", Text: "pod restarted"})
	mgr.pushAlert(Alert{From: "watch-staging", Text: "all clear", Kind: "completed"})

	got := mgr.PrependPendingAlerts("what should I do?")

	if !strings.Contains(got, "[Background reports]") {
		t.Errorf("expected header in prompt; got %q", got)
	}
	if !strings.Contains(got, "[watch-prod] pod restarted") {
		t.Errorf("expected first alert; got %q", got)
	}
	if !strings.Contains(got, "[watch-staging] (completed) all clear") {
		t.Errorf("expected second alert with kind; got %q", got)
	}
	if !strings.HasSuffix(got, "what should I do?") {
		t.Errorf("expected original prompt at end; got %q", got)
	}
	// Second call should now find an empty channel.
	got2 := mgr.PrependPendingAlerts("again")
	if got2 != "again" {
		t.Errorf("second call should be no-op; got %q", got2)
	}
}

// TestHasPendingAlerts_ReadsWithoutConsuming pins both halves of the
// contract agent.SubagentManager states for it (#1040): it must answer
// the same question PrependPendingAlerts would, and it must NOT drain.
//
// The non-consuming half is the one worth a test. Its caller is
// releaseFencedWake, which asks "is a turn owed?" in order to decide
// whether to WAKE one — so an implementation that answered by draining
// would discard every queued subagent report at each guardrail reset,
// and the turn it then woke would find nothing to deliver.
func TestHasPendingAlerts_ReadsWithoutConsuming(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	if mgr.HasPendingAlerts() {
		t.Errorf("an empty manager owes no turn")
	}

	mgr.pushAlert(Alert{From: "watch-prod", Text: "pod restarted"})

	if !mgr.HasPendingAlerts() {
		t.Fatalf("a queued alert must report as pending")
	}
	// Asked twice, because a draining implementation passes the first
	// call and fails here.
	if !mgr.HasPendingAlerts() {
		t.Errorf("HasPendingAlerts consumed the alert; it is read-only by contract")
	}
	if got := mgr.PrependPendingAlerts("what now?"); !strings.Contains(got, "pod restarted") {
		t.Errorf("the alert must still be deliverable to the turn; got %q", got)
	}
	if mgr.HasPendingAlerts() {
		t.Errorf("after a real drain nothing is owed")
	}
}

// TestHasPendingAlerts_CountsDropNotice covers the arm the doc comment
// argues hardest for. An eviction leaves no alert in the channel, only
// a counter, but "some reports were lost" is itself a report (#780) —
// a reset that skipped the wake because the channel happened to be
// empty would strand it.
func TestHasPendingAlerts_CountsDropNotice(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	mgr.mu.Lock()
	mgr.droppedAlerts = 2
	mgr.mu.Unlock()

	if !mgr.HasPendingAlerts() {
		t.Errorf("an evicted-alert notice is pending work; the turn has to carry it")
	}
}

func TestSpawn_TerminalAlertIsPushed(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	parent := newTestParent(t, mgr)
	_ = parent
	h, err := mgr.Spawn(context.Background(), "", Spec{
		Name: "echoer", SystemPrompt: "say hi", Goal: "say hi",
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer mgr.Close()
	// Wait for the goroutine to finish (echo provider eventually
	// exhausts budgets or returns).
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("subagent goroutine didn't finish")
	}
	// The terminal goroutine wrapper should have pushed one Alert
	// (Kind one of completed/failed/stopped depending on what
	// RunAutonomous decided). Drain Alerts() once with a short
	// timeout — the channel is unbuffered for tests with size 16.
	select {
	case a := <-mgr.Alerts():
		if a.From != "echoer" {
			t.Errorf("alert.From = %q, want echoer", a.From)
		}
		if a.Kind == "" {
			t.Errorf("alert.Kind should be set (completed/failed/stopped); got empty")
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("no terminal alert was pushed after subagent finished")
	}
}

func TestResolveTools_LooksUpByName(t *testing.T) {
	t.Parallel()
	// Use a name outside the auto-wired set so the catalog lookup
	// path is exercised (auto-wired names are silently skipped — see
	// TestResolveTools_SkipsAutoWiredNames below).
	dummy := newNamedStubTool(t, "custom_inspector")
	mgr, err := NewManager(
		WithProvider(mock.NewEcho(), "echo"),
		WithCatalog([]tool.Tool{dummy}),
	)
	if err != nil {
		t.Fatalf("manager: %v", err)
	}
	got, err := mgr.resolveTools([]string{"custom_inspector"})
	if err != nil {
		t.Fatalf("resolveTools: %v", err)
	}
	if len(got) != 1 || got[0] != dummy {
		t.Errorf("expected the catalog instance; got %v", got)
	}
	if _, err := mgr.resolveTools([]string{"unknown"}); !errors.Is(err, ErrUnknownTool) {
		t.Errorf("expected ErrUnknownTool; got %v", err)
	}
}

func TestResolveTools_SkipsAutoWiredNames(t *testing.T) {
	t.Parallel()
	// The runtime auto-wires schedule_next_turn / report_alert /
	// return_result (+ its report_done / report_completed /
	// mark_task_done aliases) into every subagent, so a model listing
	// them in spec.Tools must NOT fail (and must not duplicate
	// either). Asserts:
	//   - auto-wired names are accepted (no ErrUnknownTool)
	//   - they're dropped from the returned slice (auto-wired instance
	//     is what actually runs)
	//   - catalog tools alongside them still resolve normally
	custom := newNamedStubTool(t, "custom_inspector")
	mgr, err := NewManager(
		WithProvider(mock.NewEcho(), "echo"),
		WithCatalog([]tool.Tool{custom}),
	)
	if err != nil {
		t.Fatalf("manager: %v", err)
	}
	got, err := mgr.resolveTools([]string{
		"schedule_next_turn", "report_done", "report_alert",
		"report_completed", "mark_task_done", "return_result",
		"custom_inspector",
	})
	if err != nil {
		t.Fatalf("resolveTools: %v", err)
	}
	if len(got) != 1 || got[0] != custom {
		t.Errorf("expected only the catalog custom_inspector after auto-wired skipping; got %v", got)
	}
}

// usageProvider is a test-local models.Provider whose LLM emits a
// UsageMetadata block on the final response so the parent tracker's
// AppendUsage path exercises end-to-end. Used to prove that background
// subagent turns roll into the parent tracker after issue #222's
// wiring in background_spawn.go.
type usageProvider struct {
	name string
	in   int32
	out  int32
}

func (p *usageProvider) Name() string { return p.name }
func (p *usageProvider) Model(_ context.Context, _ string) (adkmodel.LLM, error) {
	return &usageEmittingLLM{in: p.in, out: p.out}, nil
}

type usageEmittingLLM struct {
	in  int32
	out int32
}

func (usageEmittingLLM) Name() string { return "usage-emitter" }
func (l usageEmittingLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		content := &genai.Content{
			Role:  genai.RoleModel,
			Parts: []*genai.Part{{Text: "done"}},
		}
		yield(&adkmodel.LLMResponse{Content: content, Partial: true}, nil)
		yield(&adkmodel.LLMResponse{
			Content:      content,
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     l.in,
				CandidatesTokenCount: l.out,
				TotalTokenCount:      l.in + l.out,
			},
		}, nil)
	}
}

func (usageEmittingLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// TestSpawn_RollsUsageIntoParentTracker is the wire-through for the
// #222 follow-up: background subagent turns must land in the parent
// agent's usage.Tracker so /usage + /stats reflect the actual session
// cost, not just the parent conversation's cost.
//
// Uses a UsageMetadata-emitting stub provider (echoLLM never sets
// usage, so the default mock can't exercise this path).
func TestSpawn_RollsUsageIntoParentTracker(t *testing.T) {
	t.Parallel()
	prov := &usageProvider{name: "usage", in: 1234, out: 56}
	mgr, err := NewManager(
		WithProvider(prov, "usage-emitter"),
		WithMaxConcurrent(2),
		WithAlertBuffer(4),
		WithDefaultBudgets(Budgets{MaxTurns: 1}),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Parent has its own usage tracker wired — the whole point of
	// this test is that background subagent turns show up in it.
	parentLLM, err := prov.Model(context.Background(), "usage-emitter")
	if err != nil {
		t.Fatalf("provider Model: %v", err)
	}
	tracker := usage.NewTracker()
	parent, err := agent.New(parentLLM, agent.WithBackgroundManager(mgr), agent.WithUsageTracker(tracker))
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	_ = parent

	if tot := tracker.Totals(); tot.Turns != 0 {
		t.Fatalf("pre-spawn tracker should be empty: %+v", tot)
	}

	h, err := mgr.Spawn(context.Background(), "", Spec{
		Name: "usage-sub", SystemPrompt: "go", Goal: "go",
		Budgets: Budgets{MaxTurns: 1},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer mgr.Close()

	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("subagent goroutine didn't finish")
	}

	tot := tracker.Totals()
	if tot.Turns == 0 {
		t.Fatalf("parent tracker didn't see any subagent turns: %+v", tot)
	}
	// The subagent's model name should show up in TotalsByModel so
	// mixed-model sessions (parent frontier + background flash) can
	// render the per-model split in /usage's PerModel section.
	byModel := tracker.TotalsByModel()
	if _, ok := byModel["usage-emitter"]; !ok {
		t.Errorf("TotalsByModel missing subagent model: %+v", byModel)
	}
	// At least one turn should have carried real input tokens (the
	// stub returned 1234; RunAutonomous drives >=1 turn before the
	// max-turns cap fires).
	if tot.InputTokens == 0 {
		t.Errorf("expected non-zero InputTokens rolled into parent tracker: %+v", tot)
	}
}

// blockingModelProvider blocks inside Model() until release is closed,
// signalling entry on `entered`. This lets a test freeze Spawn in the
// exact window between handle registration (m.agents[name] = handle) and
// the goroutine launch, so it can call Stop() there — the race that used
// to strand a "stopped" subagent that kept running (#366).
type blockingModelProvider struct {
	entered chan struct{}
	release chan struct{}
	llm     *stopRaceLLM
}

func (p *blockingModelProvider) Name() string { return "blocking" }
func (p *blockingModelProvider) Model(_ context.Context, _ string) (adkmodel.LLM, error) {
	close(p.entered)
	<-p.release
	return p.llm, nil
}

// stopRaceLLM records whether GenerateContent was ever called, so a test
// can assert the autonomous loop never ran a turn.
type stopRaceLLM struct {
	genCalled atomic.Bool
}

func (*stopRaceLLM) Name() string { return "stop-race" }
func (l *stopRaceLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.genCalled.Store(true)
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		content := &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "done"}}}
		yield(&adkmodel.LLMResponse{
			Content:      content,
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
		}, nil)
	}
}

func (*stopRaceLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// TestSpawn_StopDuringResolutionCancelsBeforeLoop is the #366 regression:
// a Stop() arriving while Spawn is still resolving tools/scheduler/model
// (slow, network-capable work that runs after the handle is visible but
// before the goroutine launches) must cancel the goroutine's context so
// RunAutonomous exits immediately. Before the fix, handle.cancel was wired
// only after resolution, so such a Stop found cancel == nil, marked the
// handle Stopped, and returned — while the goroutine still launched and
// ran a full turn, burning budget under a "stopped" status.
func TestSpawn_StopDuringResolutionCancelsBeforeLoop(t *testing.T) {
	t.Parallel()
	llm := &stopRaceLLM{}
	prov := &blockingModelProvider{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		llm:     llm,
	}
	mgr, err := NewManager(
		WithProvider(prov, "stop-race"),
		WithMaxConcurrent(2),
		WithAlertBuffer(4),
		// Bound the loop so a regressed build (which runs a turn) still
		// terminates instead of spinning.
		WithDefaultBudgets(Budgets{MaxTurns: 1}),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	// Parent uses a separate echo LLM so the blocking provider's Model
	// is only invoked by Spawn (the window under test).
	parentLLM, err := mock.NewEcho().Model(context.Background(), "echo")
	if err != nil {
		t.Fatalf("parent Model: %v", err)
	}
	parent, err := agent.New(parentLLM, agent.WithBackgroundManager(mgr))
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	_ = parent

	type spawnResult struct {
		h   *Handle
		err error
	}
	done := make(chan spawnResult, 1)
	go func() {
		h, err := mgr.Spawn(context.Background(), "", Spec{
			Name: "racer", SystemPrompt: "go", Goal: "go",
		})
		done <- spawnResult{h, err}
	}()

	// Wait until Spawn is blocked inside provider.Model — the handle is
	// already registered in m.agents but the goroutine hasn't launched.
	select {
	case <-prov.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("provider.Model was never entered")
	}

	if err := mgr.Stop("racer"); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// Let resolution finish; the goroutine now launches with an
	// already-cancelled context.
	close(prov.release)

	res := <-done
	if res.err != nil {
		t.Fatalf("Spawn returned error: %v", res.err)
	}
	select {
	case <-res.h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("subagent goroutine didn't exit")
	}

	if res.h.Status() != StatusStopped {
		t.Errorf("status = %v, want StatusStopped", res.h.Status())
	}
	// Core regression assertion: because Stop cancelled the context during
	// resolution, RunAutonomous must exit before ever calling the model.
	if llm.genCalled.Load() {
		t.Error("model was invoked after Stop during resolution window; goroutine ran despite being stopped (#366)")
	}
}

func TestSpawn_BudgetExceedanceClassifiedAsDeferred(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	parent := newTestParent(t, mgr)
	_ = parent
	h, err := mgr.Spawn(context.Background(), "", Spec{
		Name:         "budget-exceeder",
		SystemPrompt: "say hi",
		Goal:         "say hi",
		Budgets: Budgets{
			MaxWallclock: 1 * time.Nanosecond,
		},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer mgr.Close()

	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("subagent goroutine didn't finish")
	}

	if h.Status() != StatusDeferred {
		t.Errorf("status = %v, want StatusDeferred", h.Status())
	}

	select {
	case a := <-mgr.Alerts():
		if a.From != "budget-exceeder" {
			t.Errorf("alert.From = %q, want budget-exceeder", a.From)
		}
		if a.Kind != "deferred" {
			t.Errorf("alert.Kind = %q, want deferred", a.Kind)
		}
		if !strings.Contains(a.Text, "stopped: wallclock_exceeded") {
			t.Errorf("alert.Text = %q, want containing 'stopped: wallclock_exceeded'", a.Text)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("no terminal alert was pushed after subagent finished")
	}
}

// TestSpawn_NameReusableAfterTerminal pins the eviction contract on
// Spawn's name-collision check: a handle in a terminal state
// (completed / failed / stopped / deferred) no longer burns its name
// forever — the next Spawn of that name evicts it and proceeds. A
// RUNNING holder still collides (#372). A synthetic handle keeps the
// running/terminal transitions deterministic instead of racing a real
// subagent's completion.
func TestSpawn_NameReusableAfterTerminal(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	newTestParent(t, mgr)
	defer mgr.Close()

	stale := &Handle{Name: "shared", status: StatusRunning, done: make(chan struct{})}
	mgr.mu.Lock()
	mgr.agents["shared"] = stale
	mgr.mu.Unlock()

	// Running holder: still a collision.
	_, err := mgr.Spawn(context.Background(), "", Spec{
		Name: "shared", SystemPrompt: "p", Goal: "g",
	})
	if !errors.Is(err, ErrSubagentExists) {
		t.Fatalf("Spawn over RUNNING holder: err = %v, want ErrSubagentExists", err)
	}

	// Terminal holder: evicted, spawn succeeds.
	stale.mu.Lock()
	stale.status = StatusStopped
	stale.mu.Unlock()

	h, err := mgr.Spawn(context.Background(), "", Spec{
		Name: "shared", SystemPrompt: "p", Goal: "g",
	})
	if err != nil {
		t.Fatalf("Spawn after terminal holder: %v", err)
	}
	if h == stale {
		t.Fatal("Spawn returned the stale handle; want a fresh one")
	}
	got, ok := mgr.Get("shared")
	if !ok || got != h {
		t.Errorf("Get(shared) = (%p, %v), want the fresh handle %p", got, ok, h)
	}
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("re-spawned subagent never finished")
	}
}

type panicProvider struct{}

func (panicProvider) Name() string { return "panic-prov" }

func (panicProvider) Model(_ context.Context, name string) (adkmodel.LLM, error) {
	return &panicLLM{name: name}, nil
}

type panicLLM struct {
	name  string
	calls atomic.Int32
}

func (p *panicLLM) Name() string {
	if p.calls.Add(1) > 1 {
		panic("synthetic subagent panic (#1365)")
	}
	return p.name
}

func (*panicLLM) GenerateContent(_ context.Context, _ *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{
			Content:      &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{Text: "ok"}}},
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
		}, nil)
	}
}

func (*panicLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// TestSpawn_SubagentPanicRecoversToFailedStatus (#1365): a panic inside
// a background subagent goroutine must be caught by the per-subagent
// bulkhead, mark the handle StatusFailed, and push a "failed" terminal
// alert to the parent instead of crashing the hosting process.
func TestSpawn_SubagentPanicRecoversToFailedStatus(t *testing.T) {
	t.Parallel()
	mgr, err := NewManager(
		WithProvider(panicProvider{}, "panic-model"),
		WithMaxConcurrent(4),
		WithAlertBuffer(16),
	)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	newTestParent(t, mgr)
	defer mgr.Close()

	h, err := mgr.Spawn(context.Background(), "", Spec{
		Name: "panicker", SystemPrompt: "p", Goal: "g",
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("panicking subagent did not finish")
	}
	if h.Status() != StatusFailed {
		t.Errorf("Status() = %v, want StatusFailed", h.Status())
	}
	select {
	case a := <-mgr.Alerts():
		if a.From != "panicker" || a.Kind != "failed" || !strings.Contains(a.Text, "synthetic subagent panic (#1365)") {
			t.Errorf("terminal alert = %+v, want failed alert naming the panic", a)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("no terminal alert pushed after subagent panic")
	}
}
