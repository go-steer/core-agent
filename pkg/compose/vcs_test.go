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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/auth"
	"github.com/go-steer/core-agent/v3/pkg/childenv"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/mcp"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
	"github.com/go-steer/core-agent/v3/pkg/tools/vcs"
)

func TestBuildVCSTools_UpdatesRegisteredToolsAndHonorsExtraDisables(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig()
	cfg.VCS = config.VCSConfig{
		Forges: []config.VCSForgeConfig{{
			Name:     "gh",
			Provider: config.VCSProviderGitHub,
			TokenEnv: "GH_TOKEN",
		}},
		Repositories: []config.VCSRepositoryConfig{{
			Forge:      "gh",
			Repository: "acme/infra",
			Role:       config.VCSRoleGitOps,
			BaseBranch: "main",
		}},
	}
	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo})
	gate.SetRegisteredTools(map[string]bool{"read_file": true})

	built, err := BuildVCSTools(cfg, gate, t.TempDir(), []string{"vcs_publish"})
	if err != nil {
		t.Fatalf("BuildVCSTools: %v", err)
	}
	if len(built) != len(vcs.ToolNames())-1 {
		t.Fatalf("len(built) = %d, want %d", len(built), len(vcs.ToolNames())-1)
	}
	reg := gate.RegisteredTools()
	if !reg["read_file"] || !reg["vcs_clone"] || !reg["vcs_propose"] {
		t.Errorf("gate.RegisteredTools() = %v, missing expected tools", reg)
	}
	if reg["vcs_publish"] {
		t.Errorf("disabled vcs_publish should not be registered on gate: %v", reg)
	}
}

// The dirless Run path hands BuildVCSTools the caller's Config override as
// is. It must build from a config without the fields only whole-config
// validation demands (model.name), and must keep the forge token_env out of
// child processes, which compose.Run does not otherwise withhold.
func TestBuildVCSTools_PartialConfigAndWithholdsTokenEnv(t *testing.T) {
	const tokenEnv = "CORE_AGENT_TEST_COMPOSE_FORGE_TOKEN"
	t.Setenv(tokenEnv, "forge-token")
	cfg := &config.Config{VCS: config.VCSConfig{
		Forges:       []config.VCSForgeConfig{{Name: "gh", Provider: config.VCSProviderGitHub, TokenEnv: tokenEnv}},
		Repositories: []config.VCSRepositoryConfig{{Forge: "gh", Repository: "acme/infra", Role: config.VCSRoleGitOps}},
	}}
	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo})
	built, err := BuildVCSTools(cfg, gate, t.TempDir(), nil)
	if err != nil || len(built) == 0 {
		t.Fatalf("BuildVCSTools(partial config) = %d tools, %v", len(built), err)
	}
	if !childenv.IsWithheld(tokenEnv) {
		t.Fatalf("%s is not withheld from child processes", tokenEnv)
	}
}

func TestFormatVCSStartupLine(t *testing.T) {
	t.Parallel()
	if got := FormatVCSStartupLine(config.DefaultConfig()); got != "" {
		t.Errorf("FormatVCSStartupLine(default) = %q, want empty", got)
	}
	cfg := config.DefaultConfig()
	cfg.VCS = config.VCSConfig{
		BranchPrefix: "gitops/",
		Forges: []config.VCSForgeConfig{{
			Name:     "ghes",
			Provider: config.VCSProviderGitHub,
			Host:     "git.internal",
			TokenEnv: "GH_TOKEN",
		}},
		Repositories: []config.VCSRepositoryConfig{{
			Forge:      "ghes",
			Repository: "acme/infra",
			Role:       config.VCSRoleGitOps,
			BaseBranch: "main",
		}},
	}
	got := FormatVCSStartupLine(cfg)
	for _, want := range []string{"vcs: 1 forge(s)", "ghes=github/git.internal", "acme/infra@ghes[role=gitops,base=main]", `branch_prefix="gitops/"`} {
		if !strings.Contains(got, want) {
			t.Errorf("FormatVCSStartupLine = %q, want substring %q", got, want)
		}
	}
}

func TestVCSEventSink_AppendsDurableAuditEvents(t *testing.T) {
	t.Parallel()
	baseCtx := context.Background()
	dsn := filepath.Join(t.TempDir(), "eventlog.db")
	handle, err := eventlog.Open(baseCtx, sqlite.Open(dsn), eventlog.WithMetadataExtractor(agent.EventlogMetadataExtractor()))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	defer func() { _ = handle.Close() }()

	_, err = handle.Service.Create(baseCtx, &session.CreateRequest{
		AppName:   "core-agent",
		UserID:    "local",
		SessionID: "sess-vcs-1",
	})
	if err != nil {
		t.Fatalf("Create session: %v", err)
	}

	authedCtx := auth.WithProxyBy(auth.WithCaller(baseCtx, auth.Caller{Identity: "alice@example.com"}), "sa:slack-relay")
	sink := VCSEventSink(func() *eventlog.Handle { return handle })
	sink(authedCtx, vcs.Event{
		Kind:       vcs.EventKindPublished,
		Forge:      "gh",
		Repository: "acme/infra",
		Branch:     "agent/scale-up",
		Revision:   "abc1234",
		AppName:    "core-agent",
		UserID:     "local",
		SessionID:  "sess-vcs-1",
	})
	sink(authedCtx, vcs.Event{
		Kind:       vcs.EventKindProposed,
		Forge:      "gh",
		Repository: "acme/infra",
		Number:     42,
		URL:        "https://github.com/acme/infra/pull/42",
		AppName:    "core-agent",
		UserID:     "local",
		SessionID:  "sess-vcs-1",
	})

	getResp, err := handle.Service.Get(baseCtx, &session.GetRequest{
		AppName:   "core-agent",
		UserID:    "local",
		SessionID: "sess-vcs-1",
	})
	if err != nil {
		t.Fatalf("Get session: %v", err)
	}
	events := getResp.Session.Events()
	if events.Len() != 2 {
		t.Fatalf("session events len = %d, want 2", events.Len())
	}
	first := events.At(0)
	if first.CustomMetadata["core_agent_event_kind"] != vcs.EventKindPublished {
		t.Errorf("first event kind = %v, want %q", first.CustomMetadata["core_agent_event_kind"], vcs.EventKindPublished)
	}
	if first.Content != nil {
		t.Errorf("first audit event Content = %+v, want nil (content-less audit row)", first.Content)
	}
	firstMeta, _ := first.CustomMetadata["vcs_event"].(map[string]any)
	if want := "vcs.published gh/acme/infra branch=agent/scale-up revision=abc1234"; firstMeta["summary"] != want {
		t.Errorf("first vcs_event.summary = %v, want %q", firstMeta["summary"], want)
	}

	second := events.At(1)
	if second.CustomMetadata["core_agent_event_kind"] != vcs.EventKindProposed {
		t.Errorf("second event kind = %v, want %q", second.CustomMetadata["core_agent_event_kind"], vcs.EventKindProposed)
	}
	if second.Content != nil {
		t.Errorf("second audit event Content = %+v, want nil (content-less audit row)", second.Content)
	}
	secondMeta, _ := second.CustomMetadata["vcs_event"].(map[string]any)
	if want := "vcs.proposed gh/acme/infra #42 https://github.com/acme/infra/pull/42"; secondMeta["summary"] != want {
		t.Errorf("second vcs_event.summary = %v, want %q", secondMeta["summary"], want)
	}

	var matchedCaller int
	for entry, serr := range handle.Stream.Since(baseCtx, 0, eventlog.ForSession("core-agent", "local", "sess-vcs-1")) {
		if serr != nil {
			t.Fatalf("Stream.Since: %v", serr)
		}
		if entry.Metadata[eventlog.MetadataKeyCaller] == "alice@example.com" && entry.Metadata[eventlog.MetadataKeyProxyBy] == "sa:slack-relay" {
			matchedCaller++
		}
	}
	if matchedCaller != 2 {
		t.Fatalf("audit entries with caller+proxy_by metadata = %d, want 2", matchedCaller)
	}
}

func TestVCSEventSink_InFlightSQLiteTurnDoesNotStaleSessionOrPolluteModelHistory(t *testing.T) {
	t.Parallel()
	baseCtx := context.Background()
	dsn := filepath.Join(t.TempDir(), "eventlog.db")
	handle, err := eventlog.Open(baseCtx, sqlite.Open(dsn), eventlog.WithMetadataExtractor(agent.EventlogMetadataExtractor()))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	defer func() { _ = handle.Close() }()

	sink := VCSEventSink(func() *eventlog.Handle { return handle })
	type emptyArgs struct{}
	proposeTool, err := functiontool.New(
		functiontool.Config{Name: "simulate_vcs_flow", Description: "Simulates publish and propose audit events."},
		func(tctx adkagent.Context, _ emptyArgs) (map[string]any, error) {
			sink(tctx, vcs.Event{
				Kind:       vcs.EventKindPublished,
				Forge:      "gh",
				Repository: "acme/infra",
				Branch:     "agent/fix-probe",
				Revision:   "deadbeef",
				AppName:    tctx.AppName(),
				UserID:     tctx.UserID(),
				SessionID:  tctx.SessionID(),
			})
			sink(tctx, vcs.Event{
				Kind:       vcs.EventKindProposed,
				Forge:      "gh",
				Repository: "acme/infra",
				Branch:     "agent/fix-probe",
				Revision:   "deadbeef",
				Number:     3,
				URL:        "https://github.com/acme/infra/pull/3",
				AppName:    tctx.AppName(),
				UserID:     tctx.UserID(),
				SessionID:  tctx.SessionID(),
			})
			return map[string]any{"url": "https://github.com/acme/infra/pull/3"}, nil
		},
	)
	if err != nil {
		t.Fatalf("functiontool.New: %v", err)
	}

	llm := &twoTurnVCSProbeLLM{toolName: "simulate_vcs_flow"}
	ag, err := agent.New(llm,
		agent.WithEventLog(handle),
		agent.WithSession("local", "sess-sqlite-1571"),
		agent.WithGate(permissions.New(permissions.Options{Mode: permissions.ModeYolo})),
		agent.WithTools([]adktool.Tool{proposeTool}),
	)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	authedCtx := auth.WithProxyBy(auth.WithCaller(baseCtx, auth.Caller{Identity: "bob@example.com"}), "sa:switchboard")
	for _, runErr := range ag.Run(authedCtx, "open fix pull request") {
		if runErr != nil {
			t.Fatalf("turn 1 Run failed (stale session regression): %v", runErr)
		}
	}
	for _, runErr := range ag.Run(authedCtx, "what did you just propose?") {
		if runErr != nil {
			t.Fatalf("turn 2 Run failed: %v", runErr)
		}
	}

	getResp, err := handle.Service.Get(baseCtx, &session.GetRequest{
		AppName:   agent.DefaultAppName,
		UserID:    "local",
		SessionID: "sess-sqlite-1571",
	})
	if err != nil {
		t.Fatalf("Get session: %v", err)
	}
	var kinds []string
	for ev := range getResp.Session.Events().All() {
		if k, ok := ev.CustomMetadata["core_agent_event_kind"].(string); ok {
			kinds = append(kinds, k)
		}
	}
	if strings.Join(kinds, ",") != "vcs.published,vcs.proposed" {
		t.Fatalf("persisted kinds = %v, want [vcs.published vcs.proposed]", kinds)
	}

	var vcsEntriesWithCaller int
	for entry, serr := range handle.Stream.Since(baseCtx, 0, eventlog.ForSession(agent.DefaultAppName, "local", "sess-sqlite-1571")) {
		if serr != nil {
			t.Fatalf("Stream.Since: %v", serr)
		}
		if entry.Event != nil && entry.Event.CustomMetadata["core_agent_event_kind"] != nil {
			if entry.Metadata[eventlog.MetadataKeyCaller] != "bob@example.com" || entry.Metadata[eventlog.MetadataKeyProxyBy] != "sa:switchboard" {
				t.Fatalf("deferred VCS entry metadata = %v, want caller=bob@example.com and proxy_by=sa:switchboard", entry.Metadata)
			}
			vcsEntriesWithCaller++
		}
	}
	if vcsEntriesWithCaller != 2 {
		t.Fatalf("deferred VCS entries in stream = %d, want 2", vcsEntriesWithCaller)
	}

	lastReq := llm.lastRequest()
	for _, c := range lastReq.Contents {
		for _, p := range c.Parts {
			if strings.Contains(p.Text, "vcs.published") || strings.Contains(p.Text, "vcs.proposed") {
				t.Fatalf("audit event leaked into model history on follow-up turn: %q", p.Text)
			}
		}
	}
}

type twoTurnVCSProbeLLM struct {
	mu       sync.Mutex
	calls    int
	toolName string
	last     *adkmodel.LLMRequest
}

func (*twoTurnVCSProbeLLM) Name() string { return "two-turn-vcs-probe" }

func (l *twoTurnVCSProbeLLM) lastRequest() *adkmodel.LLMRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.last
}

func (l *twoTurnVCSProbeLLM) GenerateContent(_ context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.mu.Lock()
	l.calls++
	n := l.calls
	l.last = req
	l.mu.Unlock()
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		var content *genai.Content
		if n == 1 {
			content = &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: l.toolName, Args: map[string]any{}}}},
			}
		} else {
			content = &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{{Text: "done"}},
			}
		}
		yield(&adkmodel.LLMResponse{Content: content, FinishReason: genai.FinishReasonStop, TurnComplete: true}, nil)
	}
}

func (*twoTurnVCSProbeLLM) Capabilities() adkmodel.Capabilities { return adkmodel.Capabilities{} }

// vcs.SessionTree strips the fire time ScheduledSessionID appends, so every
// fire of one workload shares a vcs working copy instead of leaving one
// clone per fire behind. Pins the two formats together.
func TestScheduledSessionIDsShareOneVCSTree(t *testing.T) {
	t.Parallel()
	t1 := time.Date(2026, 12, 24, 1, 2, 3, 0, time.UTC)
	t2 := t1.Add(25 * time.Hour)
	a1 := vcs.SessionTree(ScheduledSessionID("nightly-sync", t1))
	a2 := vcs.SessionTree(ScheduledSessionID("nightly-sync", t2))
	b := vcs.SessionTree(ScheduledSessionID("weekly", t1))
	if a1 != a2 {
		t.Errorf("fires of one workload map to trees %q and %q, want one", a1, a2)
	}
	if a1 == b {
		t.Errorf("workloads nightly-sync and weekly share tree %q", a1)
	}
	if sub := vcs.SessionTree(ScheduledSessionID("nightly-sync", t1) + ":sub:helper:inv-1"); sub != a1 {
		t.Errorf("subagent of a fire maps to %q, want %q", sub, a1)
	}
}

// compose.Run starts the directory's stdio MCP servers before it builds
// the vcs suite; the forge token variable must already be withheld then.
//
// Not parallel: t.Setenv.
func TestRun_WithholdsForgeTokenEnvBeforeMCPServersStart(t *testing.T) {
	const tokenEnv = "CORE_AGENT_TEST_COMPOSE_MCP_FORGE_TOKEN"
	t.Setenv(tokenEnv, "forge-token-value")
	dir := t.TempDir()
	agentsDir := filepath.Join(dir, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dump := filepath.Join(t.TempDir(), "mcp-env")
	cfgJSON := `{"version":1,"vcs":{"forges":[{"name":"gh","provider":"github","token_env":"` + tokenEnv + `"}],` +
		`"repositories":[{"forge":"gh","repository":"acme/infra","role":"gitops"}]}}`
	mcpJSON := `{"version":1,"servers":{"dump":{"transport":"stdio","command":"sh","args":["-c","env > '` + dump + `'"]}}}`
	for name, body := range map[string]string{config.ConfigFileName: cfgJSON, "mcp.json": mcpJSON} {
		if err := os.WriteFile(filepath.Join(agentsDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = mcp.WithTrustedAgentsDir(ctx, agentsDir)
	_, runErr := Run(ctx, RunConfig{Dir: dir}, "hi") // the server is no MCP server; only its environment matters
	t.Logf("Run: %v", runErr)
	env, err := os.ReadFile(dump)
	if err != nil {
		t.Fatalf("the stdio server did not run: %v", err)
	}
	if strings.Contains(string(env), tokenEnv+"=") {
		t.Fatalf("a stdio MCP server started by compose.Run inherited %s", tokenEnv)
	}
}
