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

package main

import (
	"context"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"go.opentelemetry.io/otel/metric/noop"
	adkagent "google.golang.org/adk/v2/agent"
	adkmodel "google.golang.org/adk/v2/model"
	adktool "google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
	"google.golang.org/genai"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/agent/background"
	"github.com/go-steer/core-agent/v3/pkg/attach"
	"github.com/go-steer/core-agent/v3/pkg/compose"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/eventlog"
	"github.com/go-steer/core-agent/v3/pkg/mcp"
	"github.com/go-steer/core-agent/v3/pkg/models/mock"
	"github.com/go-steer/core-agent/v3/pkg/skills"
	"github.com/go-steer/core-agent/v3/pkg/tools"
)

// fakeTool is a name-only adktool.Tool for exercising the built-in tool
// name filter without constructing real tools.
type fakeTool struct{ name string }

func (f fakeTool) Name() string        { return f.name }
func (f fakeTool) Description() string { return f.name + " (fake)" }
func (f fakeTool) IsLongRunning() bool { return false }

// fakeToolset is a name-only adktool.Toolset standing in for an MCP
// server's toolset; identity is compared by Name in the assertions.
type fakeToolset struct{ name string }

func (f fakeToolset) Name() string { return f.name }
func (f fakeToolset) Tools(adkagent.ReadonlyContext) ([]adktool.Tool, error) {
	return nil, nil
}

func toolsetNames(tss []adktool.Toolset) []string {
	out := make([]string, 0, len(tss))
	for _, ts := range tss {
		out = append(out, ts.Name())
	}
	return out
}

// identityInterp is the no-op interpolator: subagent tests don't exercise
// ${env:...} substitution (covered by pkg/instruction), only the plumbing.
func identityInterp(s string) string { return s }

// discard swallows the human-facing progress lines buildDeclaredSubagents
// emits — tests assert on returned agents, not on narration.
func discard(string) {}

// testDeps is the minimal subagentDeps for inline-path tests: identity
// interpolator, discarded narration, no gate/elicitor/root (the rooted path
// supplies those in its own tests).
func testDeps() subagentDeps {
	return subagentDeps{interp: identityInterp, send: discard}
}

// writeScript drops a one-turn JSONL transcript so the scripted provider
// resolves without a real recording. resolveSubagentModel only needs the
// provider to build; it never plays the turn back.
func writeScript(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "script.jsonl")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write script: %v", err)
	}
	return path
}

// TestBuildDeclaredSubagents_OwnModelAndIdentity is the γ.2 acceptance
// check: a declared subagent is built with its own name / description /
// instructions and, when it declares a Model, runs on that model — distinct
// from the parent's. Parent is echo; the "cluster" subagent is scripted, so
// the two are trivially distinguishable by LLM identity.
func TestBuildDeclaredSubagents_OwnModelAndIdentity(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Model: config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
		// Inherited by the scripted subagent's cfg copy in
		// resolveSubagentModel (newScripted reads Mock.Script).
		Mock: config.MockConfig{Script: writeScript(t)},
		Subagents: []config.SubagentSpec{{
			Name:         "cluster",
			Description:  "read-only cluster investigator",
			Instructions: "You are a read-only cluster investigator.\n",
			Model:        &config.ModelConfig{Provider: mock.ProviderScripted, Name: "scripted-x"},
		}},
	}

	subs, templates, _, err := buildDeclaredSubagents(
		context.Background(), cfg, mock.NewEcho(), t.TempDir(),
		parentSurface{}, testDeps(),
	)
	if err != nil {
		t.Fatalf("buildDeclaredSubagents: %v", err)
	}
	if len(subs) != 1 {
		t.Fatalf("expected exactly 1 subagent, got %d", len(subs))
	}
	sub := subs[0]
	if got := sub.Inner().Name(); got != "cluster" {
		t.Errorf("subagent name = %q, want %q", got, "cluster")
	}
	if got := sub.SubagentDescription(); got != "read-only cluster investigator" {
		t.Errorf("subagent tool description = %q, want %q", got, "read-only cluster investigator")
	}
	// #1607: router-facing spec.Description must not be set on ADK's inner
	// llmagent Description, where ADK's identity processor would inject it
	// into the subagent's own system instruction.
	if got := sub.Description(); got != "" {
		t.Errorf("subagent ADK description = %q, want empty", got)
	}
	if got := sub.Inner().Description(); got != "" {
		t.Errorf("subagent inner ADK description = %q, want empty", got)
	}
	if len(templates) != 1 || templates[0].Description != "read-only cluster investigator" {
		t.Errorf("async template description = %+v, want %q", templates, "read-only cluster investigator")
	}
	// Own model: scripted, NOT the parent's echo.
	if got := sub.Model().Name(); got != "scripted" {
		t.Errorf("subagent LLM = %q, want %q (its own model, not the parent's)", got, "scripted")
	}
	// And billed on its own provider's backend, through both doors:
	// priced on the parent's, a subagent on another provider reads the
	// wrong rows (or none, for OpenAI's and xAI's models).
	if got := sub.BillingBackend(); got != mock.ProviderScripted {
		t.Errorf("sync door billing backend = %q, want %q", got, mock.ProviderScripted)
	}
	if len(templates) != 1 || templates[0].Backend != mock.ProviderScripted {
		t.Errorf("async template backend = %+v, want %q", templates, mock.ProviderScripted)
	}
}

// TestBuildDeclaredSubagents_InheritsParentModel: when a spec omits Model,
// resolveSubagentModel reuses the parent provider — the subagent runs on the
// parent's model (echo here), the OQ2 "inherit when unset" default.
func TestBuildDeclaredSubagents_InheritsParentModel(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Model: config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
		Subagents: []config.SubagentSpec{{
			Name:        "helper",
			Description: "inherits the parent model",
		}},
	}
	subs, _, _, err := buildDeclaredSubagents(
		context.Background(), cfg, mock.NewEcho(), t.TempDir(),
		parentSurface{}, testDeps(),
	)
	if err != nil {
		t.Fatalf("buildDeclaredSubagents: %v", err)
	}
	if len(subs) != 1 {
		t.Fatalf("expected 1 subagent, got %d", len(subs))
	}
	if got := subs[0].Model().Name(); got != "echo" {
		t.Errorf("inherited LLM = %q, want %q (parent's model)", got, "echo")
	}
	if got := subs[0].BillingBackend(); got != mock.ProviderEcho {
		t.Errorf("inherited billing backend = %q, want the parent's %q", got, mock.ProviderEcho)
	}
}

// TestBuildDeclaredSubagents_NoneDeclared: an empty Subagents block returns
// (nil, nil) so the caller skips agent.WithSubagents entirely.
func TestBuildDeclaredSubagents_NoneDeclared(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Model: config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"}}
	subs, _, _, err := buildDeclaredSubagents(
		context.Background(), cfg, mock.NewEcho(), t.TempDir(),
		parentSurface{}, testDeps(),
	)
	if err != nil {
		t.Fatalf("buildDeclaredSubagents: %v", err)
	}
	if subs != nil {
		t.Errorf("expected nil slice when no subagents declared, got %v", subs)
	}
}

// TestBuildDeclaredSubagents_RegisteredAsParentTool wires the built
// subagents into a parent via agent.WithSubagents and asserts the named
// tool shows up on the parent — the "invoked by name" half of γ.2. The
// parent needs a session-backed event log for WithSubagents to resolve the
// subsession service, matching the real cmd path.
func TestBuildDeclaredSubagents_RegisteredAsParentTool(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Model: config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
		Subagents: []config.SubagentSpec{{
			Name:        "cluster",
			Description: "read-only cluster investigator",
		}},
	}
	subs, _, _, err := buildDeclaredSubagents(
		context.Background(), cfg, mock.NewEcho(), t.TempDir(),
		parentSurface{}, testDeps(),
	)
	if err != nil {
		t.Fatalf("buildDeclaredSubagents: %v", err)
	}

	dsn := filepath.Join(t.TempDir(), "session.db")
	h, err := eventlog.Open(context.Background(), sqlite.Open(dsn))
	if err != nil {
		t.Fatalf("eventlog.Open: %v", err)
	}
	defer func() { _ = h.Close() }()

	parentLLM, err := mock.NewEcho().Model(context.Background(), "echo")
	if err != nil {
		t.Fatalf("parent model: %v", err)
	}
	parent, err := agent.New(parentLLM,
		agent.WithName("platform"),
		agent.WithEventLog(h),
		agent.WithSession("u", "p"),
		agent.WithSubagents(subs),
	)
	if err != nil {
		t.Fatalf("New parent: %v", err)
	}
	var found bool
	for _, tl := range parent.Tools() {
		if tl.Name() == "cluster" {
			found = true
		}
	}
	if !found {
		t.Error("declared subagent should register as a parent tool named \"cluster\"")
	}
}

// --- γ.3: inline tools / mcp / skills filtering ---

// TestResolveSubagentTools covers the nil=inherit / list=scope /
// empty=grant-none / unknown=error contract for the built-in tool filter.
func TestResolveSubagentTools(t *testing.T) {
	t.Parallel()
	parent := []adktool.Tool{fakeTool{"read_file"}, fakeTool{"bash"}, fakeTool{"write_file"}}

	// nil → inherit the full registry (same instances).
	got, dropped, err := resolveSubagentTools(config.SubagentSpec{Tools: nil}, parent)
	if err != nil {
		t.Fatalf("nil Tools: %v", err)
	}
	if len(got) != len(parent) {
		t.Errorf("nil Tools should inherit all %d, got %d", len(parent), len(got))
	}
	if len(dropped) != 0 {
		t.Errorf("dropped = %v, want none — a registry without spawn tools loses nothing to the carve-out", dropped)
	}

	// list → exactly those, in the order requested.
	got, _, err = resolveSubagentTools(config.SubagentSpec{Tools: []string{"bash", "read_file"}}, parent)
	if err != nil {
		t.Fatalf("list Tools: %v", err)
	}
	if len(got) != 2 || got[0].Name() != "bash" || got[1].Name() != "read_file" {
		t.Errorf("scoped tools = %v, want [bash read_file]", toolNames(got))
	}

	// empty (non-nil) → grant none.
	got, _, err = resolveSubagentTools(config.SubagentSpec{Tools: []string{}}, parent)
	if err != nil {
		t.Fatalf("empty Tools: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("empty Tools should grant none, got %v", toolNames(got))
	}

	// unknown → fail loud.
	if _, _, err := resolveSubagentTools(config.SubagentSpec{Tools: []string{"nope"}}, parent); err == nil {
		t.Error("unknown tool should error")
	}
}

// TestResolveSubagentTools_SpawnCarveOut is the #748 regression at the
// unit level: inheriting the parent's registry must not inherit its
// authority to delegate. The sibling ad-hoc path (factory(), which
// strips r.spawnToolNames from the catalog it hands each session's
// manager) has withheld the same two tools since it was written; which
// path built the list should not decide whether a subagent can build a
// fleet.
//
// Fails on pre-fix code: nil Tools returned the parent slice verbatim,
// spawn_agent and stop_agent included.
func TestResolveSubagentTools_SpawnCarveOut(t *testing.T) {
	t.Parallel()
	parent := []adktool.Tool{
		fakeTool{"read_file"},
		fakeTool{background.SpawnAgentToolName},
		fakeTool{"bash"},
		fakeTool{background.StopAgentToolName},
	}

	// tools: omitted → everything EXCEPT the delegation surface.
	got, dropped, err := resolveSubagentTools(config.SubagentSpec{Tools: nil}, parent)
	if err != nil {
		t.Fatalf("nil Tools: %v", err)
	}
	if names := toolNames(got); !slices.Equal(names, []string{"read_file", "bash"}) {
		t.Errorf("inherited tools = %v, want [read_file bash] — inheriting the parent's hardening is not inheriting its delegation surface", names)
	}
	if !slices.Equal(dropped, []string{background.SpawnAgentToolName, background.StopAgentToolName}) {
		t.Errorf("dropped = %v, want both spawn tools reported so the boot line can say so", dropped)
	}

	// tools: listed explicitly → the deliberate orchestrator-subagent
	// case still works. The carve-out is about what inheritance means,
	// not about a tool an operator may never grant.
	got, dropped, err = resolveSubagentTools(config.SubagentSpec{
		Tools: []string{"read_file", background.SpawnAgentToolName},
	}, parent)
	if err != nil {
		t.Fatalf("explicit Tools: %v", err)
	}
	if names := toolNames(got); !slices.Equal(names, []string{"read_file", background.SpawnAgentToolName}) {
		t.Errorf("explicit tools = %v, want [read_file spawn_agent]", names)
	}
	if len(dropped) != 0 {
		t.Errorf("dropped = %v, want none — an explicit list drops nothing", dropped)
	}
}

func toolNames(ts []adktool.Tool) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.Name())
	}
	return out
}

// TestResolveSubagentToolsets_MCP covers MCP-server name selection: nil
// inherits every started server (nil-toolset servers skipped), a list
// selects by name, an unknown server errors, and an explicit empty list
// grants none. Skills are left nil against an empty surface so only the
// MCP dimension varies.
func TestResolveSubagentToolsets_MCP(t *testing.T) {
	t.Parallel()
	surface := parentSurface{
		mcpToolsets: []namedToolset{
			{name: "gke", toolset: fakeToolset{"gke"}},
			{name: "gke-readonly", toolset: fakeToolset{"gke-readonly"}},
			{name: "broken", toolset: nil}, // started but failed → nil toolset
		},
	}

	// nil → inherit every server that has a toolset (broken skipped).
	res, err := resolveSubagentToolsets(context.Background(), config.SubagentSpec{}, surface)
	if err != nil {
		t.Fatalf("nil MCP: %v", err)
	}
	if names := toolsetNames(res.sets); len(names) != 2 || !strings.Contains(res.desc, "mcp=inherit") {
		t.Errorf("nil MCP inherit = %v (desc %q), want [gke gke-readonly]", names, res.desc)
	}

	// list → only the named server.
	res, err = resolveSubagentToolsets(context.Background(), config.SubagentSpec{MCP: []string{"gke-readonly"}}, surface)
	if err != nil {
		t.Fatalf("scoped MCP: %v", err)
	}
	if names := toolsetNames(res.sets); len(names) != 1 || names[0] != "gke-readonly" {
		t.Errorf("scoped MCP = %v, want [gke-readonly] (the read-only server only, not gke)", names)
	}

	// a named-but-broken server is not an error; it just contributes no
	// toolset (same as the parent sees).
	res, err = resolveSubagentToolsets(context.Background(), config.SubagentSpec{MCP: []string{"broken"}}, surface)
	if err != nil {
		t.Fatalf("broken MCP: %v", err)
	}
	if len(res.sets) != 0 {
		t.Errorf("broken server should contribute no toolset, got %v", toolsetNames(res.sets))
	}

	// empty (non-nil) → grant none.
	res, err = resolveSubagentToolsets(context.Background(), config.SubagentSpec{MCP: []string{}}, surface)
	if err != nil {
		t.Fatalf("empty MCP: %v", err)
	}
	if len(res.sets) != 0 {
		t.Errorf("empty MCP should grant none, got %v", toolsetNames(res.sets))
	}

	// unknown → fail loud.
	if _, err := resolveSubagentToolsets(context.Background(), config.SubagentSpec{MCP: []string{"nope"}}, surface); err == nil {
		t.Error("unknown mcp server should error")
	}
}

// writeSkill drops a minimal <dir>/skills/<name>/SKILL.md so skills.LoadAll
// discovers a real skill, letting the skills dimension of
// resolveSubagentToolsets run against a genuine skill.Source (not a stub).
func writeSkill(t *testing.T, dir, name string) {
	t.Helper()
	skillDir := filepath.Join(dir, skills.SkillDirName, name)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("mkdir skill: %v", err)
	}
	body := "---\nname: " + name + "\ndescription: the " + name + " skill\n---\n\nbody for " + name
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(body), 0o600); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
}

// TestResolveSubagentToolsets_Skills covers the skills dimension end-to-end
// through the wiring layer (not just skills.Scoped in isolation): nil
// inherits the parent's skill toolset, a list scopes to a filtered view, and
// an explicit empty list grants none — each reflected in both the returned
// toolsets and the human-readable scope description.
func TestResolveSubagentToolsets_Skills(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	writeSkill(t, project, "alpha")
	writeSkill(t, project, "beta")
	loaded, err := skills.LoadAll(context.Background(), project, "", nil)
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if loaded.Empty() {
		t.Fatal("expected a non-empty skill surface")
	}
	surface := parentSurface{skills: loaded}

	// nil → inherit the parent's (single) skill toolset.
	res, err := resolveSubagentToolsets(context.Background(), config.SubagentSpec{}, surface)
	if err != nil {
		t.Fatalf("nil Skills: %v", err)
	}
	if len(res.sets) != 1 || !strings.Contains(res.desc, "skills=inherit") {
		t.Errorf("nil Skills = %d toolsets (desc %q), want 1 inherited", len(res.sets), res.desc)
	}

	// list → a scoped skill toolset is present, and the description names it.
	res, err = resolveSubagentToolsets(context.Background(), config.SubagentSpec{Skills: []string{"alpha"}}, surface)
	if err != nil {
		t.Fatalf("scoped Skills: %v", err)
	}
	if len(res.sets) != 1 || !strings.Contains(res.desc, "skills=[alpha]") {
		t.Errorf("scoped Skills = %d toolsets (desc %q), want 1 scoped to alpha", len(res.sets), res.desc)
	}

	// empty (non-nil) → grant none: no skill toolset at all.
	res, err = resolveSubagentToolsets(context.Background(), config.SubagentSpec{Skills: []string{}}, surface)
	if err != nil {
		t.Fatalf("empty Skills: %v", err)
	}
	if len(res.sets) != 0 || !strings.Contains(res.desc, "skills=[]") {
		t.Errorf("empty Skills = %d toolsets (desc %q), want none", len(res.sets), res.desc)
	}

	// unknown → fail loud.
	if _, err := resolveSubagentToolsets(context.Background(), config.SubagentSpec{Skills: []string{"nope"}}, surface); err == nil {
		t.Error("unknown skill should error")
	}
}

// TestBuildDeclaredSubagents_ScopedToolsSurface is the end-to-end γ.3
// check: a subagent that names a built-in tool subset is constructed with
// exactly that subset (asserted via the parent-visible Tools() list on the
// subagent itself).
func TestBuildDeclaredSubagents_ScopedToolsSurface(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Model: config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
		Subagents: []config.SubagentSpec{{
			Name:  "reader",
			Tools: []string{"read_file"},
		}},
	}
	surface := parentSurface{
		builtinTools: []adktool.Tool{fakeTool{"read_file"}, fakeTool{"bash"}},
	}
	subs, _, _, err := buildDeclaredSubagents(
		context.Background(), cfg, mock.NewEcho(), t.TempDir(),
		surface, testDeps(),
	)
	if err != nil {
		t.Fatalf("buildDeclaredSubagents: %v", err)
	}
	if len(subs) != 1 {
		t.Fatalf("expected 1 subagent, got %d", len(subs))
	}
	var names []string
	for _, tl := range subs[0].Tools() {
		names = append(names, tl.Name())
	}
	if len(names) != 1 || names[0] != "read_file" {
		t.Errorf("scoped subagent tools = %v, want [read_file] (bash excluded)", names)
	}
}

// --- v2: per-subagent content root (spec.Root) ---

// writeRootAGENTS drops <dir>/AGENTS.md so a subagent root has a persona to
// auto-assemble from.
func writeRootAGENTS(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(body), 0o600); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
}

// TestRootedSubagentInstruction_AutoAssemble: with no inline Instructions, a
// rooted subagent's persona is assembled from the root's own AGENTS.md.
func TestRootedSubagentInstruction_AutoAssemble(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeRootAGENTS(t, root, "You are the cluster specialist.\n")

	got, err := rootedSubagentInstruction(config.SubagentSpec{Name: "cluster", Root: root}, root, identityInterp)
	if err != nil {
		t.Fatalf("rootedSubagentInstruction: %v", err)
	}
	if !strings.Contains(got, "You are the cluster specialist.") {
		t.Errorf("auto-assembled persona = %q, want it to include the root's AGENTS.md body", got)
	}
}

// TestRootedSubagentInstruction_InlineOverrides: an inline Instructions field
// takes precedence over the root's AGENTS.md (the root still supplies skills +
// mcp, but the persona is operator-authored inline).
func TestRootedSubagentInstruction_InlineOverrides(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeRootAGENTS(t, root, "AUTO-ASSEMBLED PERSONA — should not appear.\n")

	got, err := rootedSubagentInstruction(
		config.SubagentSpec{Name: "cluster", Root: root, Instructions: "INLINE PERSONA WINS."},
		root, identityInterp,
	)
	if err != nil {
		t.Fatalf("rootedSubagentInstruction: %v", err)
	}
	if got != "INLINE PERSONA WINS." {
		t.Errorf("persona = %q, want the inline override (not the root's AGENTS.md)", got)
	}
	if strings.Contains(got, "AUTO-ASSEMBLED") {
		t.Error("inline Instructions must override the root's AGENTS.md, not concatenate with it")
	}
}

// TestLoadSubagentRoot_OwnSkills: a rooted subagent loads its OWN skills/ tree
// — independent of the parent surface. The returned surface carries the root's
// skills (both of them) and no MCP servers (the root has no mcp.json).
func TestLoadSubagentRoot_OwnSkills(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeSkill(t, root, "rootalpha")
	writeSkill(t, root, "rootbeta")

	deps := subagentDeps{interp: identityInterp, send: discard, rootBase: t.TempDir()}
	rootAbs, surface, servers, err := loadSubagentRoot(
		context.Background(), config.SubagentSpec{Name: "cluster", Root: root}, deps,
	)
	if err != nil {
		t.Fatalf("loadSubagentRoot: %v", err)
	}
	if rootAbs != filepath.Clean(root) {
		t.Errorf("rootAbs = %q, want %q (absolute root passes through)", rootAbs, filepath.Clean(root))
	}
	if len(servers) != 0 {
		t.Errorf("got %d MCP servers, want 0 (root has no mcp.json)", len(servers))
	}
	if surface.skills.Empty() {
		t.Fatal("root's skills surface should be non-empty")
	}
	// nil Skills → the subagent inherits ALL of the root's skills (one toolset).
	res, err := resolveSubagentToolsets(context.Background(), config.SubagentSpec{Root: root}, surface)
	if err != nil {
		t.Fatalf("resolveSubagentToolsets (nil skills): %v", err)
	}
	if len(res.sets) != 1 || !strings.Contains(res.desc, "skills=inherit") {
		t.Errorf("nil Skills over root surface = %d toolsets (desc %q), want 1 (all root skills)", len(res.sets), res.desc)
	}
	// A list scopes WITHIN the root.
	if _, err := resolveSubagentToolsets(context.Background(), config.SubagentSpec{Root: root, Skills: []string{"rootalpha"}}, surface); err != nil {
		t.Fatalf("scoped skills within root: %v", err)
	}
	// A name that isn't in the root fails loud — proving the scope is the
	// root's own tree, not the parent's.
	if _, err := resolveSubagentToolsets(context.Background(), config.SubagentSpec{Root: root, Skills: []string{"parentonly"}}, surface); err == nil {
		t.Error("a skill absent from the root should error (root scope, not parent scope)")
	}
}

// TestRootInventory_DistinguishesEmptyRoot: the rooted subagent's boot line
// must report what the root actually yielded. The mcp=/skills= scoping fields
// read IDENTICALLY for a root with skills and a root without — so without the
// counts, a misnamed `skill/` directory boots clean and silent and the
// subagent runs persona-only, surfacing much later as a specialist that
// mysteriously can't do its job.
func TestRootInventory_DistinguishesEmptyRoot(t *testing.T) {
	t.Parallel()

	load := func(root string) (parentSurface, string) {
		t.Helper()
		deps := subagentDeps{interp: identityInterp, send: discard, rootBase: t.TempDir()}
		_, surface, _, err := loadSubagentRoot(
			context.Background(), config.SubagentSpec{Name: "cluster", Root: root}, deps,
		)
		if err != nil {
			t.Fatalf("loadSubagentRoot(%s): %v", root, err)
		}
		res, err := resolveSubagentToolsets(context.Background(), config.SubagentSpec{Root: root}, surface)
		if err != nil {
			t.Fatalf("resolveSubagentToolsets(%s): %v", root, err)
		}
		return surface, res.desc
	}

	populated := t.TempDir()
	writeSkill(t, populated, "rootalpha")
	writeSkill(t, populated, "rootbeta")

	// Persona but no skills/ tree — the silent-boot case.
	bare := t.TempDir()
	writeRootAGENTS(t, bare, "persona only\n")

	popSurface, popScope := load(populated)
	bareSurface, bareScope := load(bare)

	// Precondition: the scoping fields alone cannot tell these apart.
	if !strings.Contains(popScope, "skills=inherit") || !strings.Contains(bareScope, "skills=inherit") {
		t.Fatalf("both scopes should read skills=inherit, got %q and %q", popScope, bareScope)
	}

	gotPop, gotBare := rootInventory(popSurface), rootInventory(bareSurface)
	if want := "skills: 2 loaded"; !strings.Contains(gotPop, want) {
		t.Errorf("populated root inventory = %q, want it to contain %q", gotPop, want)
	}
	if want := "skills: 0 loaded"; !strings.Contains(gotBare, want) {
		t.Errorf("bare root inventory = %q, want it to contain %q", gotBare, want)
	}
	if want := "mcp: 0 server(s)"; !strings.Contains(gotBare, want) {
		t.Errorf("bare root inventory = %q, want it to contain %q (no mcp.json)", gotBare, want)
	}
	if gotPop == gotBare {
		t.Errorf("inventory must distinguish a populated root from a bare one; both = %q", gotPop)
	}
}

// TestBuildDeclaredSubagents_SpawnCarveOutReachesBothTwins is the #748
// regression where it was observed: the live GKE UAT of main-81020e9 had
// the `cluster` specialist — a spec with no tools: key — call
// spawn_agent to delegate its own investigation to another `cluster`.
// #742's lineage guard refused that particular call, but the guard is a
// backstop for a tool the subagent should not have been holding, and it
// only covers SELF-spawn: with two specialists on the roster, one could
// delegate to the other, unbounded, from a spec that never asked to.
//
// Both twins are asserted because they are built from the same resolved
// slice and either one leaking is the whole bug: the sync subagent-tool
// the parent calls, and the async template spawn_agent {agent: "..."}
// spawns. The boot line is asserted too — a carve-out an operator can't
// see at startup is one they rediscover from a refused call mid-run.
//
// Fails on pre-fix code: both surfaces carry spawn_agent + stop_agent,
// and the boot line says only "tools=inherit".
func TestBuildDeclaredSubagents_SpawnCarveOutReachesBothTwins(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Model: config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
		Subagents: []config.SubagentSpec{{
			Name:        "cluster",
			Description: "read-only cluster investigator",
			// No Tools key: "inherit the parent's hardening".
		}},
	}
	// The parent's registry as main.go assembles it: built-ins with the
	// spawn tools appended (main.go:1262).
	surface := parentSurface{builtinTools: []adktool.Tool{
		fakeTool{"read_file"},
		fakeTool{"bash"},
		fakeTool{background.SpawnAgentToolName},
		fakeTool{background.StopAgentToolName},
	}}
	var lines []string
	deps := subagentDeps{interp: identityInterp, send: func(s string) { lines = append(lines, s) }}

	subs, templates, _, err := buildDeclaredSubagents(
		context.Background(), cfg, mock.NewEcho(), t.TempDir(), surface, deps,
	)
	if err != nil {
		t.Fatalf("buildDeclaredSubagents: %v", err)
	}
	if len(subs) != 1 || len(templates) != 1 {
		t.Fatalf("got %d subagents / %d templates, want 1 each", len(subs), len(templates))
	}

	for _, tc := range []struct {
		twin  string
		tools []adktool.Tool
	}{
		{"sync subagent-tool", subs[0].Tools()},
		{"async spawn template", templates[0].Tools},
	} {
		names := toolNames(tc.tools)
		for _, banned := range background.SpawnToolNames() {
			if slices.Contains(names, banned) {
				t.Errorf("%s holds %q; tools: was omitted, so delegation was never asked for (got %v)", tc.twin, banned, names)
			}
		}
		for _, want := range []string{"read_file", "bash"} {
			if !slices.Contains(names, want) {
				t.Errorf("%s lost %q — the carve-out must take the spawn tools and nothing else (got %v)", tc.twin, want, names)
			}
		}
	}

	if len(lines) != 1 || !strings.Contains(lines[0], "spawn=withheld") {
		t.Errorf("boot lines = %q, want one line reporting spawn=withheld", lines)
	}
}

// TestBuildDeclaredSubagents_ExplicitSpawnToolsStillGranted is the other
// half of #748: the carve-out changes what INHERITANCE means, not what an
// operator may grant. A spec that names the spawn tools gets them, which
// is how a deliberate orchestrator subagent is written.
func TestBuildDeclaredSubagents_ExplicitSpawnToolsStillGranted(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Model: config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
		Subagents: []config.SubagentSpec{{
			Name:  "orchestrator",
			Tools: []string{"read_file", background.SpawnAgentToolName},
		}},
	}
	surface := parentSurface{builtinTools: []adktool.Tool{
		fakeTool{"read_file"},
		fakeTool{"bash"},
		fakeTool{background.SpawnAgentToolName},
		fakeTool{background.StopAgentToolName},
	}}
	var lines []string
	deps := subagentDeps{interp: identityInterp, send: func(s string) { lines = append(lines, s) }}

	subs, _, _, err := buildDeclaredSubagents(
		context.Background(), cfg, mock.NewEcho(), t.TempDir(), surface, deps,
	)
	if err != nil {
		t.Fatalf("buildDeclaredSubagents: %v", err)
	}
	names := toolNames(subs[0].Tools())
	if !slices.Contains(names, background.SpawnAgentToolName) {
		t.Errorf("orchestrator tools = %v, want spawn_agent — an explicit grant must survive the carve-out", names)
	}
	if slices.Contains(names, background.StopAgentToolName) {
		t.Errorf("orchestrator tools = %v, want no stop_agent — the list is the whole grant", names)
	}
	if len(lines) != 1 || strings.Contains(lines[0], "spawn=withheld") {
		t.Errorf("boot lines = %q, want no withheld note when nothing was withheld", lines)
	}
}

// TestRootInventory_ReportsDownServers: a server that is configured but failed
// to start is listed with a nil toolset. The boot line must say so rather than
// counting it as healthy — "mcp: 2 server(s)" with both down looks the same as
// two working ones otherwise.
func TestRootInventory_ReportsDownServers(t *testing.T) {
	t.Parallel()
	got := rootInventory(parentSurface{mcpToolsets: []namedToolset{
		{name: "gke", toolset: fakeToolset{"gke"}},
		{name: "developer_knowledge", toolset: nil},
	}})
	if !strings.Contains(got, "mcp: 2 server(s)") || !strings.Contains(got, "1 down") {
		t.Errorf("inventory = %q, want 2 servers with 1 reported down", got)
	}
}

// TestLoadSubagentRoot_RelativeResolvesAgainstBase: a relative spec.Root joins
// deps.rootBase, mirroring content_roots resolution.
func TestLoadSubagentRoot_RelativeResolvesAgainstBase(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	child := filepath.Join(base, "cluster")
	writeRootAGENTS(t, child, "child persona\n")

	deps := subagentDeps{interp: identityInterp, send: discard, rootBase: base}
	rootAbs, _, _, err := loadSubagentRoot(
		context.Background(), config.SubagentSpec{Name: "cluster", Root: "cluster"}, deps,
	)
	if err != nil {
		t.Fatalf("loadSubagentRoot: %v", err)
	}
	if rootAbs != child {
		t.Errorf("relative root resolved to %q, want %q (joined against rootBase)", rootAbs, child)
	}
}

// TestLoadSubagentRoot_MissingRootErrors: an operator-declared root that does
// not exist is a loud error, not a silently-empty scope.
func TestLoadSubagentRoot_MissingRootErrors(t *testing.T) {
	t.Parallel()
	deps := subagentDeps{interp: identityInterp, send: discard, rootBase: t.TempDir()}
	if _, _, _, err := loadSubagentRoot(
		context.Background(),
		config.SubagentSpec{Name: "cluster", Root: filepath.Join(t.TempDir(), "does-not-exist")},
		deps,
	); err == nil {
		t.Error("a missing root should error (declared trust, so a typo must surface)")
	}
}

// TestBuildDeclaredSubagents_RootedEndToEnd wires a rooted subagent through the
// full builder: its persona comes from the root's AGENTS.md, its tools are the
// named built-in subset (built-ins always resolve against the parent binary),
// and no MCP servers are returned (the root has none).
func TestBuildDeclaredSubagents_RootedEndToEnd(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeRootAGENTS(t, root, "rooted cluster persona\n")
	writeSkill(t, root, "clusterskill")

	cfg := &config.Config{
		Model: config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
		Subagents: []config.SubagentSpec{{
			Name:  "cluster",
			Root:  root,
			Tools: []string{"read_file"},
		}},
	}
	// Parent surface deliberately carries DIFFERENT built-ins so the tools
	// filter is observable; the subagent must not pick up parent skills/mcp
	// (it has a root), which this test confirms via the returned server slice
	// and the scoped tool list.
	surface := parentSurface{builtinTools: []adktool.Tool{fakeTool{"read_file"}, fakeTool{"bash"}}}

	subs, _, servers, err := buildDeclaredSubagents(
		context.Background(), cfg, mock.NewEcho(), t.TempDir(),
		surface, subagentDeps{interp: identityInterp, send: discard, rootBase: t.TempDir()},
	)
	if err != nil {
		t.Fatalf("buildDeclaredSubagents: %v", err)
	}
	if len(subs) != 1 {
		t.Fatalf("expected 1 subagent, got %d", len(subs))
	}
	if len(servers) != 0 {
		t.Errorf("rooted subagent with no mcp.json should return 0 servers, got %d", len(servers))
	}
	var names []string
	for _, tl := range subs[0].Tools() {
		names = append(names, tl.Name())
	}
	// read_file (scoped built-in) + list_skills/load_skill from the root's
	// own skill toolset. Assert the built-in subset is exactly [read_file].
	var hasReadFile, hasBash bool
	for _, n := range names {
		switch n {
		case "read_file":
			hasReadFile = true
		case "bash":
			hasBash = true
		}
	}
	if !hasReadFile || hasBash {
		t.Errorf("rooted subagent built-ins = %v, want read_file present and bash excluded", names)
	}
}

// TestResolveSubagentToolsets_InfosNameTheToolsInside is the #768
// snapshot: this is the only layer that knows which toolset came from
// which MCP server, so it has to record the answer. Downstream —
// background.Catalog, GET .../subagents — a tool.Toolset is opaque, and
// a lost server name is not recoverable from a tool name (which is
// exactly the prefix-splitting guesswork #767 removed from /tools).
func TestResolveSubagentToolsets_InfosNameTheToolsInside(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	writeSkill(t, project, "alpha")
	loaded, err := skills.LoadAll(context.Background(), project, "", nil)
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	surface := parentSurface{
		mcpToolsets: []namedToolset{
			{name: "gke", toolset: fakeToolset{"gke"}, infos: []mcp.ToolInfo{
				{Name: "gke_list_clusters", Description: "list clusters"},
				{Name: "gke_get_pod", Description: "get a pod"},
			}},
			// Started but failed: nil toolset, and no infos to contribute.
			{name: "broken", toolset: nil, infos: []mcp.ToolInfo{{Name: "phantom"}}},
		},
		skills: loaded,
	}

	res, err := resolveSubagentToolsets(context.Background(), config.SubagentSpec{}, surface)
	if err != nil {
		t.Fatalf("resolveSubagentToolsets: %v", err)
	}

	byName := map[string]attach.ToolInfo{}
	for _, ti := range res.infos {
		byName[ti.Name] = ti
	}
	if got := byName["gke_list_clusters"]; got.Source != attach.ToolSourceMCP || got.Server != "gke" || got.Description == "" {
		t.Errorf("gke_list_clusters = %+v, want source=mcp server=gke with a description", got)
	}
	if _, ok := byName["phantom"]; ok {
		t.Error("a failed server contributed a tool the subagent cannot call")
	}
	// The skill toolset exposes its fixed trio, not one tool per skill.
	if got, ok := byName["list_skills"]; !ok || got.Source != attach.ToolSourceSkill {
		t.Errorf("list_skills = %+v (present=%v), want source=skill", got, ok)
	}
	if _, ok := byName["alpha"]; ok {
		t.Error("the SKILL alpha was reported as a tool; the model calls load_skill, not alpha")
	}
}

// TestResolveSubagentToolsets_InfosFollowTheScope: the snapshot must
// describe what this subagent got, not what the parent has. A subagent
// scoped to no MCP and no skills reporting the parent's roster would be
// worse than reporting nothing — it is a confident wrong answer to
// "what can this specialist reach?".
func TestResolveSubagentToolsets_InfosFollowTheScope(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	writeSkill(t, project, "alpha")
	loaded, err := skills.LoadAll(context.Background(), project, "", nil)
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	surface := parentSurface{
		mcpToolsets: []namedToolset{
			{name: "gke", toolset: fakeToolset{"gke"}, infos: []mcp.ToolInfo{{Name: "gke_get_pod"}}},
			{name: "fs", toolset: fakeToolset{"fs"}, infos: []mcp.ToolInfo{{Name: "fs_read_file"}}},
		},
		skills: loaded,
	}

	// Scoped to one server, no skills.
	res, err := resolveSubagentToolsets(context.Background(), config.SubagentSpec{
		MCP:    []string{"fs"},
		Skills: []string{},
	}, surface)
	if err != nil {
		t.Fatalf("scoped: %v", err)
	}
	if len(res.infos) != 1 || res.infos[0].Name != "fs_read_file" {
		t.Fatalf("scoped infos = %+v, want only fs_read_file", res.infos)
	}

	// Granted nothing at all: no infos, not the parent's.
	res, err = resolveSubagentToolsets(context.Background(), config.SubagentSpec{
		MCP:    []string{},
		Skills: []string{},
	}, surface)
	if err != nil {
		t.Fatalf("empty: %v", err)
	}
	if len(res.infos) != 0 {
		t.Errorf("ungranted subagent reported %+v, want nothing", res.infos)
	}
}

// TestBuildDeclaredSubagents_TemplateCarriesToolsetSnapshot closes the
// loop: the async template the builder hands the manager must carry the
// snapshot, or Catalog() reports built-ins only and the MCP/skill half
// of #768 silently never ships.
func TestBuildDeclaredSubagents_TemplateCarriesToolsetSnapshot(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	writeSkill(t, project, "alpha")
	loaded, err := skills.LoadAll(context.Background(), project, "", nil)
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	cfg := &config.Config{
		Model: config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
		Subagents: []config.SubagentSpec{{
			Name:  "cluster",
			Tools: []string{"read_file"},
		}},
	}
	surface := parentSurface{
		builtinTools: []adktool.Tool{fakeTool{"read_file"}},
		mcpToolsets: []namedToolset{
			{name: "gke", toolset: fakeToolset{"gke"}, infos: []mcp.ToolInfo{{Name: "gke_get_pod", Description: "get a pod"}}},
		},
		skills: loaded,
	}

	_, templates, _, err := buildDeclaredSubagents(
		context.Background(), cfg, mock.NewEcho(), t.TempDir(), surface, testDeps(),
	)
	if err != nil {
		t.Fatalf("buildDeclaredSubagents: %v", err)
	}
	if len(templates) != 1 {
		t.Fatalf("expected 1 template, got %d", len(templates))
	}
	var sawMCP, sawSkill bool
	for _, ti := range templates[0].ToolsetTools {
		switch ti.Source {
		case attach.ToolSourceMCP:
			sawMCP = ti.Name == "gke_get_pod" && ti.Server == "gke"
		case attach.ToolSourceSkill:
			sawSkill = true
		}
	}
	if !sawMCP || !sawSkill {
		t.Errorf("template ToolsetTools = %+v, want the gke MCP tool (attributed) and the skill tools", templates[0].ToolsetTools)
	}
}

// TestBuildDeclaredSubagents_BudgetsReachBothTwins is the #713 gap-1
// wiring test. One subagent is reachable two ways — as a parent tool call
// and by spawn_agent reference — and a cap that binds only one of them is
// worse than no cap at all: the config says the subagent is bounded, so
// nobody goes looking (#759/#762). The two projections live side by side
// in subagents.go for the same reason this asserts them together.
func TestBuildDeclaredSubagents_BudgetsReachBothTwins(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Model: config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
		Subagents: []config.SubagentSpec{{
			Name: "cluster",
			Budgets: &config.SubagentBudgets{
				MaxTurns:            12,
				MaxCostUSD:          0.4,
				MaxWallclockSeconds: 90,
			},
		}},
	}
	subs, templates, _, err := buildDeclaredSubagents(
		context.Background(), cfg, mock.NewEcho(), t.TempDir(), parentSurface{}, testDeps(),
	)
	if err != nil {
		t.Fatalf("buildDeclaredSubagents: %v", err)
	}
	if len(subs) != 1 || len(templates) != 1 {
		t.Fatalf("got %d subagents / %d templates, want 1 each", len(subs), len(templates))
	}

	wantSync := agent.SubagentBudgets{MaxTurns: 12, MaxCostUSD: 0.4, MaxWallclock: 90 * time.Second}
	if got := subs[0].DelegationBudgets(); got != wantSync {
		t.Errorf("sync subagent-tool budgets = %+v, want %+v", got, wantSync)
	}
	wantAsync := background.Budgets{MaxTurns: 12, MaxCost: 0.4, MaxWallclock: 90 * time.Second}
	if got := templates[0].Budgets; got != wantAsync {
		t.Errorf("async spawn template budgets = %+v, want %+v", got, wantAsync)
	}
}

// TestBuildDeclaredSubagents_NoBudgetsLeavesBothDoorsAtTheirDefault: an
// omitted block is not a cap of zero. The sync door stays unbounded (what
// it has always been) and the async door keeps falling back to the
// manager's defaults, which mergeBudgets applies only to zero fields.
func TestBuildDeclaredSubagents_NoBudgetsLeavesBothDoorsAtTheirDefault(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Model:     config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
		Subagents: []config.SubagentSpec{{Name: "cluster"}},
	}
	subs, templates, _, err := buildDeclaredSubagents(
		context.Background(), cfg, mock.NewEcho(), t.TempDir(), parentSurface{}, testDeps(),
	)
	if err != nil {
		t.Fatalf("buildDeclaredSubagents: %v", err)
	}
	if got := subs[0].DelegationBudgets(); got != (agent.SubagentBudgets{}) {
		t.Errorf("sync subagent-tool budgets = %+v, want zero (unbounded)", got)
	}
	if got := templates[0].Budgets; got != (background.Budgets{}) {
		t.Errorf("async spawn template budgets = %+v, want zero (manager defaults apply)", got)
	}
}

// TestBuildDeclaredSubagents_SchedulerReachesTheSpawnTemplate: a declared
// scheduler is what lets a --no-repl daemon run a standing worker at all,
// since ad-hoc spawns (the only other way to pick one) are off there. It
// has to land on the async template, and the boot line has to say so.
func TestBuildDeclaredSubagents_SchedulerReachesTheSpawnTemplate(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Model:     config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
		Subagents: []config.SubagentSpec{{Name: "cluster-watch", Scheduler: "sleep"}, {Name: "cluster"}},
	}
	var lines []string
	deps := testDeps()
	deps.send = func(s string) { lines = append(lines, s) }
	_, templates, _, err := buildDeclaredSubagents(
		context.Background(), cfg, mock.NewEcho(), t.TempDir(), parentSurface{}, deps,
	)
	if err != nil {
		t.Fatalf("buildDeclaredSubagents: %v", err)
	}
	if templates[0].Scheduler != "sleep" {
		t.Errorf("cluster-watch template Scheduler = %q, want \"sleep\"", templates[0].Scheduler)
	}
	if templates[1].Scheduler != "" {
		t.Errorf("cluster template Scheduler = %q, want empty — an undeclared scheduler stays the manager default", templates[1].Scheduler)
	}
	var sawWatch, sawPlain bool
	for _, l := range lines {
		switch {
		case strings.Contains(l, `"cluster-watch"`):
			sawWatch = strings.Contains(l, "scheduler=sleep")
		case strings.Contains(l, `"cluster"`):
			sawPlain = !strings.Contains(l, "scheduler=")
		}
	}
	if !sawWatch || !sawPlain {
		t.Errorf("boot lines = %q, want scheduler=sleep on cluster-watch's line only", lines)
	}
}

func TestBuildDeclaredSubagents_RemoteA2A(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Model: config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
		Subagents: []config.SubagentSpec{{
			Name:        "remote-reviewer",
			Description: "Remote A2A code review delegate.",
			Remote: &config.SubagentRemoteConfig{
				A2A:            "https://reviewer.example.com/.well-known/agent-card.json",
				Skill:          "code-review",
				Skills:         []string{"code-review"},
				Auth:           &config.SubagentRemoteAuthConfig{Type: config.SubagentRemoteAuthBearer, TokenEnv: "A2A_TOKEN"},
				TimeoutSeconds: 45,
			},
			Budgets: &config.SubagentBudgets{MaxWallclockSeconds: 120},
		}},
	}
	var lines []string
	deps := testDeps()
	deps.send = func(s string) { lines = append(lines, s) }
	subs, templates, _, err := buildDeclaredSubagents(
		context.Background(), cfg, mock.NewEcho(), t.TempDir(), parentSurface{}, deps,
	)
	if err != nil {
		t.Fatalf("buildDeclaredSubagents: %v", err)
	}
	if len(subs) != 0 {
		t.Errorf("remote A2A subagent should not register an in-process sync *agent.Agent, got %d", len(subs))
	}
	if len(templates) != 1 {
		t.Fatalf("expected 1 template, got %d", len(templates))
	}
	tmpl := templates[0]
	if tmpl.Name != "remote-reviewer" {
		t.Errorf("template Name = %q, want %q", tmpl.Name, "remote-reviewer")
	}
	if tmpl.Remote == nil {
		t.Fatal("template Remote = nil, want non-nil RemoteAgentSpawner")
	}
	if tmpl.Budgets.MaxWallclock != 120*time.Second {
		t.Errorf("template Budgets.MaxWallclock = %v, want 120s", tmpl.Budgets.MaxWallclock)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "remote=a2a") || !strings.Contains(lines[0], "skill=code-review") {
		t.Errorf("boot lines = %q, want remote=a2a and skill=code-review", lines)
	}
}

type fakeMCPTool struct {
	name     string
	readOnly bool
}

func (f fakeMCPTool) Name() string        { return f.name }
func (f fakeMCPTool) Description() string { return f.name }
func (f fakeMCPTool) IsLongRunning() bool { return false }
func (f fakeMCPTool) ReadOnlyHint() bool  { return f.readOnly }

type fakeMCPToolset struct {
	name  string
	tools []adktool.Tool
}

func (f fakeMCPToolset) Name() string { return f.name }
func (f fakeMCPToolset) Tools(adkagent.ReadonlyContext) ([]adktool.Tool, error) {
	return f.tools, nil
}

type recordingProvider struct {
	backend string
	asked   []string
}

func (p *recordingProvider) Name() string { return p.backend }
func (p *recordingProvider) Model(ctx context.Context, modelID string) (adkmodel.LLM, error) {
	p.asked = append(p.asked, modelID)
	return mock.NewEcho().Model(ctx, modelID)
}

func TestBuildDeclaredSubagents_HonorsTierAndMCPTools(t *testing.T) {
	t.Parallel()

	k8sToolset := fakeMCPToolset{
		name: "k8s",
		tools: []adktool.Tool{
			fakeMCPTool{name: "k8s_get_pods", readOnly: true},
			fakeMCPTool{name: "k8s_list_events", readOnly: true},
			fakeMCPTool{name: "k8s_delete_pod", readOnly: false},
		},
	}
	surface := parentSurface{
		builtinTools: []adktool.Tool{
			fakeTool{name: "read_file"},
			fakeTool{name: "write_file"},
		},
		mcpToolsets: []namedToolset{{
			name:    "k8s",
			toolset: k8sToolset,
			infos: []mcp.ToolInfo{
				{Name: "k8s_get_pods", Description: "get pods"},
				{Name: "k8s_list_events", Description: "list events"},
				{Name: "k8s_delete_pod", Description: "delete pod"},
			},
		}},
	}

	t.Run("resolves tier, narrows mcp_tools, and passes read_only capability check on read-only subset", func(t *testing.T) {
		prov := &recordingProvider{backend: "anthropic"}
		cfg := &config.Config{
			Model: config.ModelConfig{Provider: "anthropic", Name: "claude-sonnet-5-5"},
			Subagents: []config.SubagentSpec{{
				Name:        "pod-inspector",
				Description: "Inspect pods",
				Tier:        "small",
				Mode:        config.SubagentModeTask,
				Capability:  config.CapabilityReadOnly,
				Tools:       []string{"read_file"},
				MCP:         []string{"k8s"},
				MCPTools: []config.MCPToolAllowlist{{
					Server: "k8s",
					Tools:  []string{"get_pods"},
				}},
				OutputSchema: `{"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"]}`,
			}},
		}
		subs, templates, _, err := buildDeclaredSubagents(
			context.Background(), cfg, prov, t.TempDir(), surface, testDeps(),
		)
		if err != nil {
			t.Fatalf("buildDeclaredSubagents: %v", err)
		}
		if len(prov.asked) != 1 || prov.asked[0] != "claude-haiku-5-5" {
			t.Errorf("provider Model called with %v, want [claude-haiku-5-5]", prov.asked)
		}
		if len(subs) != 1 {
			t.Fatalf("got %d subs, want 1", len(subs))
		}
		if got := subs[0].SubagentMode(); got != agent.SubagentModeTask {
			t.Errorf("SubagentMode = %q, want %q", got, agent.SubagentModeTask)
		}
		if subs[0].OutputSchema() == nil {
			t.Error("OutputSchema is nil, want parsed schema")
		}
		if len(templates) != 1 || len(templates[0].ToolsetTools) != 1 || templates[0].ToolsetTools[0].Name != "k8s_get_pods" {
			t.Errorf("template ToolsetTools = %+v, want [k8s_get_pods]", templates[0].ToolsetTools)
		}
		filteredTools, err := mcp.ListTools(context.Background(), templates[0].Toolsets[0])
		if err != nil {
			t.Fatalf("ListTools: %v", err)
		}
		if len(filteredTools) != 1 || filteredTools[0].Name() != "k8s_get_pods" {
			t.Errorf("filtered MCP toolset exposed %v, want [k8s_get_pods]", filteredTools)
		}
	})

	t.Run("read_only capability rejects mutating MCP tool", func(t *testing.T) {
		cfg := &config.Config{
			Model: config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
			Subagents: []config.SubagentSpec{{
				Name:       "bad-diagnoser",
				Capability: config.CapabilityReadOnly,
				Tools:      []string{"read_file"},
				MCP:        []string{"k8s"},
				MCPTools: []config.MCPToolAllowlist{{
					Server: "k8s",
					Tools:  []string{"get_pods", "delete_pod"},
				}},
			}},
		}
		_, _, _, err := buildDeclaredSubagents(
			context.Background(), cfg, mock.NewEcho(), t.TempDir(), surface, testDeps(),
		)
		if err == nil || !strings.Contains(err.Error(), "k8s_delete_pod") {
			t.Fatalf("expected error naming mutating MCP tool k8s_delete_pod, got %v", err)
		}
	})

	t.Run("read_only capability rejects mutating built-in tool", func(t *testing.T) {
		cfg := &config.Config{
			Model: config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
			Subagents: []config.SubagentSpec{{
				Name:       "bad-builtin",
				Capability: config.CapabilityReadOnly,
				Tools:      []string{"read_file", "write_file"},
				MCP:        []string{},
			}},
		}
		_, _, _, err := buildDeclaredSubagents(
			context.Background(), cfg, mock.NewEcho(), t.TempDir(), surface, testDeps(),
		)
		if err == nil || !strings.Contains(err.Error(), "write_file") {
			t.Fatalf("expected error naming mutating built-in tool write_file, got %v", err)
		}
	})

	t.Run("loads yaml output_schema from disk via config.Load and fails closed when MCP ListTools errors under read_only", func(t *testing.T) {
		tmp := t.TempDir()
		agentsDir := filepath.Join(tmp, ".agents")
		schemasDir := filepath.Join(agentsDir, "schemas")
		if err := os.MkdirAll(schemasDir, 0o755); err != nil {
			t.Fatal(err)
		}
		yamlSchema := "type: object\nrequired:\n  - summary\nproperties:\n  summary:\n    type: string\n"
		if err := os.WriteFile(filepath.Join(schemasDir, "finding.yaml"), []byte(yamlSchema), 0o600); err != nil {
			t.Fatal(err)
		}
		cfgJSON := `{
			"model": {"provider": "echo", "name": "echo"},
			"subagents": [{
				"name": "yaml-diag",
				"description": "yaml schema test",
				"mode": "task",
				"capability": "read_only",
				"output_schema": "schemas/finding.yaml",
				"tools": ["read_file"],
				"mcp": []
			}]
		}`
		if err := os.WriteFile(filepath.Join(agentsDir, "config.json"), []byte(cfgJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		loaded, err := config.Load(agentsDir)
		if err != nil {
			t.Fatalf("config.Load: %v", err)
		}
		subs, _, _, err := buildDeclaredSubagents(
			context.Background(), loaded, mock.NewEcho(), tmp, surface, testDeps(),
		)
		if err != nil {
			t.Fatalf("buildDeclaredSubagents with yaml schema: %v", err)
		}
		if len(subs) != 1 || subs[0].OutputSchema() == nil {
			t.Fatalf("expected parsed YAML OutputSchema on subagent, got %v", subs)
		}
	})
}

// TestNewSubagentTool_ModeUnsetIsChat verifies the #1401 zero-regression
// requirement across shipped recipes (.agents and examples/gke-platform-agent):
// every declared subagent with mode unset builds an identical tool surface
// and NewSubagentTool declaration to explicit mode: "chat".
func TestNewSubagentTool_ModeUnsetIsChat(t *testing.T) {
	t.Parallel()
	recipes := []string{
		filepath.Join("..", "..", ".agents"),
		filepath.Join("..", "..", "examples", "gke-platform-agent", ".agents"),
	}
	builtin := []adktool.Tool{
		fakeTool{name: "read_file"},
		fakeTool{name: "read_many_files"},
		fakeTool{name: "grep"},
		fakeTool{name: "glob"},
		fakeTool{name: "list_dir"},
		fakeTool{name: "bash"},
		fakeTool{name: "todo"},
		fakeTool{name: "json_query"},
		fakeTool{name: "retrieve_raw"},
		fakeTool{name: "record_plan"},
	}
	for _, agentsDir := range recipes {
		t.Run(agentsDir, func(t *testing.T) {
			absAgents, err := filepath.Abs(agentsDir)
			if err != nil {
				t.Fatalf("Abs(%s): %v", agentsDir, err)
			}
			cfgUnset, err := config.Load(absAgents)
			if err != nil {
				t.Fatalf("config.Load(%s): %v", absAgents, err)
			}
			cfgUnset.Model = config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"}
			for i := range cfgUnset.Subagents {
				cfgUnset.Subagents[i].Model = nil
			}
			cfgChat := *cfgUnset
			cfgChat.Subagents = slices.Clone(cfgUnset.Subagents)
			for i := range cfgChat.Subagents {
				if cfgChat.Subagents[i].Mode == "" {
					cfgChat.Subagents[i].Mode = config.SubagentModeChat
				}
			}

			deps := testDeps()
			deps.rootBase = absAgents
			projectRoot := filepath.Dir(absAgents)
			surface := parentSurface{builtinTools: builtin}

			subsUnset, tmplUnset, srvUnset, err := buildDeclaredSubagents(
				context.Background(), cfgUnset, mock.NewEcho(), projectRoot, surface, deps,
			)
			for _, s := range srvUnset {
				if s != nil {
					s.Close()
				}
			}
			if err != nil {
				t.Fatalf("buildDeclaredSubagents(unset): %v", err)
			}
			subsChat, tmplChat, srvChat, err := buildDeclaredSubagents(
				context.Background(), &cfgChat, mock.NewEcho(), projectRoot, surface, deps,
			)
			for _, s := range srvChat {
				if s != nil {
					s.Close()
				}
			}
			if err != nil {
				t.Fatalf("buildDeclaredSubagents(chat): %v", err)
			}
			if len(subsUnset) != len(subsChat) || len(subsUnset) == 0 {
				t.Fatalf("subagent count = %d vs %d, want >0 and equal", len(subsUnset), len(subsChat))
			}
			for i := range subsUnset {
				if got, want := toolNames(subsUnset[i].Tools()), toolNames(subsChat[i].Tools()); !slices.Equal(got, want) {
					t.Errorf("subagent %q tools unset=%v != chat=%v", subsUnset[i].AgentName(), got, want)
				}
				if got, want := tmplUnset[i].SubagentMode, tmplChat[i].SubagentMode; got != want {
					t.Errorf("template %q SubagentMode unset=%q != chat=%q", tmplUnset[i].Name, got, want)
				}
				tUnset, err := agent.NewSubagentTool(agent.SubagentOptions{Inner: subsUnset[i]})
				if err != nil {
					t.Fatalf("NewSubagentTool(unset): %v", err)
				}
				tChat, err := agent.NewSubagentTool(agent.SubagentOptions{Inner: subsChat[i]})
				if err != nil {
					t.Fatalf("NewSubagentTool(chat): %v", err)
				}
				if tUnset.Name() != tChat.Name() || tUnset.Description() != tChat.Description() {
					t.Errorf("subagent tool metadata mismatch: (%q, %q) vs (%q, %q)",
						tUnset.Name(), tUnset.Description(), tChat.Name(), tChat.Description())
				}
			}
		})
	}
}

func newFakeBuiltinFunctionTool(t *testing.T, name string) adktool.Tool {
	t.Helper()
	ft, err := functiontool.New(functiontool.Config{Name: name, Description: name},
		func(_ adkagent.Context, _ struct{}) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		})
	if err != nil {
		t.Fatalf("functiontool.New(%s): %v", name, err)
	}
	return ft
}

func TestSubagentsHardening_1450(t *testing.T) {
	t.Parallel()

	t.Run("loadConfig with -c and --agents-dir discovers Markdown subagents", func(t *testing.T) {
		tmp := t.TempDir()
		cfgDir := filepath.Join(tmp, "etc")
		agentsDir := filepath.Join(tmp, "bundle", ".agents")
		subDir := filepath.Join(agentsDir, "subagents")
		if err := os.MkdirAll(cfgDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		md := "---\ndescription: Discovered via loadConfig\nmode: task\n---\nInspect cluster.\n"
		if err := os.WriteFile(filepath.Join(subDir, "diag.md"), []byte(md), 0o600); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(cfgDir, "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"model":{"provider":"echo","name":"echo"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, _, err := loadConfig(cfgPath, agentsDir, tmp)
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if len(cfg.Subagents) != 1 || cfg.Subagents[0].Name != "diag" {
			t.Fatalf("loadConfig(-c, --agents-dir) Subagents = %+v, want [diag]", cfg.Subagents)
		}
	})

	t.Run("read_only capability accepts digest-wrapped and timed built-in read-only tools", func(t *testing.T) {
		builtins := []adktool.Tool{
			newFakeBuiltinFunctionTool(t, "grep"),
			newFakeBuiltinFunctionTool(t, "glob"),
			newFakeBuiltinFunctionTool(t, "list_dir"),
			newFakeBuiltinFunctionTool(t, "read_many_files"),
			newFakeBuiltinFunctionTool(t, "retrieve_raw"),
			newFakeBuiltinFunctionTool(t, "agentic_read_file"),
		}
		digested := tools.NewDigester(&tools.DigestOptions{}).Wrap(builtins)
		inst, err := tools.NewDurationInstrumenter(noop.NewMeterProvider())
		if err != nil {
			t.Fatalf("NewDurationInstrumenter: %v", err)
		}
		timed := inst.Instrument(digested)
		surface := parentSurface{builtinTools: timed}
		cfg := &config.Config{
			Model: config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
			Subagents: []config.SubagentSpec{{
				Name:        "ro-surveyor",
				Description: "Survey files",
				Capability:  config.CapabilityReadOnly,
				Tools:       []string{"grep", "glob", "list_dir", "read_many_files", "retrieve_raw", "agentic_read_file"},
				MCP:         []string{},
			}},
		}
		subs, _, _, err := buildDeclaredSubagents(
			context.Background(), cfg, mock.NewEcho(), t.TempDir(), surface, testDeps(),
		)
		if err != nil {
			t.Fatalf("buildDeclaredSubagents with digest-wrapped read-only tools failed: %v", err)
		}
		if len(subs) != 1 {
			t.Fatalf("got %d subagents, want 1", len(subs))
		}
	})

	t.Run("mcp_tools rejects unknown tool name on server", func(t *testing.T) {
		k8sToolset := fakeMCPToolset{
			name: "k8s",
			tools: []adktool.Tool{
				fakeMCPTool{name: "k8s_get_pods", readOnly: true},
			},
		}
		surface := parentSurface{
			mcpToolsets: []namedToolset{{
				name:    "k8s",
				toolset: k8sToolset,
				infos: []mcp.ToolInfo{
					{Name: "k8s_get_pods", Description: "get pods"},
				},
			}},
		}
		cfg := &config.Config{
			Model: config.ModelConfig{Provider: mock.ProviderEcho, Name: "echo"},
			Subagents: []config.SubagentSpec{{
				Name:  "typo-mcp-tool",
				Tools: []string{},
				MCP:   []string{"k8s"},
				MCPTools: []config.MCPToolAllowlist{{
					Server: "k8s",
					Tools:  []string{"get_podz"},
				}},
			}},
		}
		_, _, _, err := buildDeclaredSubagents(
			context.Background(), cfg, mock.NewEcho(), t.TempDir(), surface, testDeps(),
		)
		if err == nil || !strings.Contains(err.Error(), "get_podz") {
			t.Fatalf("buildDeclaredSubagents(unknown mcp_tools entry) = %v, want error naming get_podz", err)
		}
	})

	t.Run("tier uses parentProvider.Name() when cfg.Model.Provider is empty", func(t *testing.T) {
		prov := &recordingProvider{backend: "gemini"}
		cfg := &config.Config{
			Model: config.ModelConfig{}, // empty Provider and Name (env auto-detected at boot)
			Subagents: []config.SubagentSpec{{
				Name:        "small-helper",
				Description: "Helper",
				Tier:        "small",
				Tools:       []string{},
				MCP:         []string{},
			}},
		}
		_, _, _, err := buildDeclaredSubagents(
			context.Background(), cfg, prov, t.TempDir(), parentSurface{}, testDeps(),
		)
		if err != nil {
			t.Fatalf("buildDeclaredSubagents(tier with empty cfg.Model.Provider): %v", err)
		}
		if len(prov.asked) != 1 || prov.asked[0] != "gemini-3.5-flash-lite" {
			t.Errorf("provider asked = %v, want [gemini-3.5-flash-lite]", prov.asked)
		}
	})

	t.Run("Markdown @include resolves relative to subagents dir and rejects stale placeholders after expansion", func(t *testing.T) {
		tmp := t.TempDir()
		agentsDir := filepath.Join(tmp, ".agents")
		subDir := filepath.Join(agentsDir, "subagents")
		incDir := filepath.Join(subDir, "includes")
		if err := os.MkdirAll(incDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(incDir, "shared.md"), []byte("Shared checklist line."), 0o600); err != nil {
			t.Fatal(err)
		}
		md := "---\ndescription: Includes sibling file\nmode: task\n---\nFollow:\n@include includes/shared.md\n"
		if err := os.WriteFile(filepath.Join(subDir, "inc.md"), []byte(md), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(agentsDir, "config.json"), []byte(`{"model":{"provider":"echo","name":"echo"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(agentsDir)
		if err != nil {
			t.Fatalf("config.Load: %v", err)
		}
		_, templates, _, err := buildDeclaredSubagents(
			context.Background(), cfg, mock.NewEcho(), tmp, parentSurface{}, testDeps(),
		)
		if err != nil {
			t.Fatalf("buildDeclaredSubagents(@includes/shared.md): %v", err)
		}
		if len(templates) != 1 || !strings.Contains(templates[0].Instruction, "Shared checklist line.") {
			t.Errorf("template Instruction = %q, want included text", templates[0].Instruction)
		}

		// Now include a file with a stale ADK placeholder {cluster_name?}:
		if err := os.WriteFile(filepath.Join(incDir, "shared.md"), []byte("Check {cluster_name?}."), 0o600); err != nil {
			t.Fatal(err)
		}
		_, _, _, err = buildDeclaredSubagents(
			context.Background(), cfg, mock.NewEcho(), tmp, parentSurface{}, testDeps(),
		)
		if err == nil || !strings.Contains(err.Error(), "cluster_name") {
			t.Fatalf("buildDeclaredSubagents(stale placeholder via @include) = %v, want error naming cluster_name", err)
		}
	})

	t.Run("loadSubagentOutputSchema does not fall back to projectRoot on scope escape", func(t *testing.T) {
		tmp := t.TempDir()
		agentsDir := filepath.Join(tmp, ".agents")
		subDir := filepath.Join(agentsDir, "subagents")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmp, "outside.json"), []byte(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := loadSubagentOutputSchema("../../outside.json", subDir, agentsDir)
		if err == nil || !strings.Contains(err.Error(), "escapes scope root") {
			t.Fatalf("loadSubagentOutputSchema(../../outside.json) = %v, want scope escape error", err)
		}
	})
}

type subagentIdentityCaptureLLM struct {
	name  string
	mu    sync.Mutex
	reqs  []*adkmodel.LLMRequest
	reply func(call int, req *adkmodel.LLMRequest) *genai.Content
}

func (l *subagentIdentityCaptureLLM) Name() string { return l.name }

func (l *subagentIdentityCaptureLLM) GenerateContent(_ context.Context, req *adkmodel.LLMRequest, _ bool) iter.Seq2[*adkmodel.LLMResponse, error] {
	l.mu.Lock()
	l.reqs = append(l.reqs, req)
	call := len(l.reqs)
	l.mu.Unlock()
	content := l.reply(call, req)
	return func(yield func(*adkmodel.LLMResponse, error) bool) {
		yield(&adkmodel.LLMResponse{
			Content:      content,
			FinishReason: genai.FinishReasonStop,
			TurnComplete: true,
		}, nil)
	}
}

func (*subagentIdentityCaptureLLM) Capabilities() adkmodel.Capabilities {
	return adkmodel.Capabilities{}
}

type captureLLMProvider struct {
	llm adkmodel.LLM
}

func (p captureLLMProvider) Name() string { return "capture" }
func (p captureLLMProvider) Model(context.Context, string) (adkmodel.LLM, error) {
	return p.llm, nil
}

func extractSystemInstruction(req *adkmodel.LLMRequest) string {
	if req == nil || req.Config == nil || req.Config.SystemInstruction == nil {
		return ""
	}
	var parts []string
	for _, p := range req.Config.SystemInstruction.Parts {
		if p != nil && p.Text != "" {
			parts = append(parts, p.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func findDeclDescription(req *adkmodel.LLMRequest, toolName string) (string, bool) {
	if req == nil || req.Config == nil {
		return "", false
	}
	for _, gt := range req.Config.Tools {
		if gt == nil {
			continue
		}
		for _, fd := range gt.FunctionDeclarations {
			if fd != nil && fd.Name == toolName {
				return fd.Description, true
			}
		}
	}
	return "", false
}

// TestBuildDeclaredSubagents_RouterDescriptionNotInjectedIntoChildPrompt is the
// end-to-end #1607 regression test through buildDeclaredSubagents ->
// assembleSubagent -> agent.WithSubagents + background.Manager:
//   - the child's actual ADK LLMRequest.Config.SystemInstruction never echoes
//     router-facing prose from spec.Description;
//   - the parent's sync subagent tool declaration, spawn_agent roster
//     declaration, and operator catalog all retain spec.Description.
func TestBuildDeclaredSubagents_RouterDescriptionNotInjectedIntoChildPrompt(t *testing.T) {
	t.Parallel()
	const routerDesc = "Delegate here whenever a person asks for a posture review. Hand it the whole question."

	for _, mode := range []string{"", config.SubagentModeTask} {
		label := mode
		if label == "" {
			label = "chat-default"
		}
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			childLLM := &subagentIdentityCaptureLLM{
				name: "child-capture",
				reply: func(_ int, _ *adkmodel.LLMRequest) *genai.Content {
					if mode == config.SubagentModeTask {
						return &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: agent.FinishTaskToolName,
									Args: map[string]any{"result": "posture clean"},
								},
							}},
						}
					}
					return genai.NewContentFromText("posture clean", genai.RoleModel)
				},
			}
			cfg := &config.Config{
				Model: config.ModelConfig{Provider: "capture", Name: "capture"},
				Subagents: []config.SubagentSpec{{
					Name:         "posture-audit",
					Description:  routerDesc,
					Mode:         mode,
					Tools:        []string{},
					MCP:          []string{},
					Skills:       []string{},
					Instructions: "Audit the cluster posture directly.",
				}},
			}
			subs, templates, _, err := buildDeclaredSubagents(
				context.Background(), cfg, captureLLMProvider{llm: childLLM}, t.TempDir(),
				parentSurface{}, testDeps(),
			)
			if err != nil {
				t.Fatalf("buildDeclaredSubagents: %v", err)
			}

			mgr, err := background.NewManager(background.WithProvider(captureLLMProvider{llm: childLLM}, "capture"))
			if err != nil {
				t.Fatalf("background.NewManager: %v", err)
			}
			defer mgr.Close()
			if err := mgr.SetSubagentTemplates(templates); err != nil {
				t.Fatalf("SetSubagentTemplates: %v", err)
			}

			parentLLM := &subagentIdentityCaptureLLM{
				name: "parent-capture",
				reply: func(call int, _ *adkmodel.LLMRequest) *genai.Content {
					if call == 1 {
						return &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "posture-audit",
									Args: map[string]any{"request": "audit posture"},
								},
							}},
						}
					}
					return genai.NewContentFromText("complete", genai.RoleModel)
				},
			}
			parent, err := agent.New(parentLLM,
				agent.WithName("platform"),
				agent.WithTools(background.NewSpawnTools(mgr)),
				agent.WithBackgroundManager(mgr),
				agent.WithSubagents(subs),
			)
			if err != nil {
				t.Fatalf("agent.New(parent): %v", err)
			}
			for _, err := range parent.Run(context.Background(), "please do a posture review") {
				if err != nil {
					t.Fatalf("parent.Run: %v", err)
				}
			}

			if len(parentLLM.reqs) == 0 {
				t.Fatal("parent LLM received no requests")
			}
			syncDesc, ok := findDeclDescription(parentLLM.reqs[0], "posture-audit")
			if !ok {
				t.Fatal("parent LLM request missing sync posture-audit declaration")
			}
			if syncDesc != routerDesc {
				t.Errorf("parent sync tool description = %q, want %q", syncDesc, routerDesc)
			}
			spawnDesc, ok := findDeclDescription(parentLLM.reqs[0], "spawn_agent")
			if !ok {
				t.Fatal("parent LLM request missing spawn_agent declaration")
			}
			if !strings.Contains(spawnDesc, routerDesc) {
				t.Errorf("spawn_agent roster description missing spec.Description:\n%s", spawnDesc)
			}
			cat := mgr.Catalog()
			if len(cat) != 1 || cat[0].Description != routerDesc {
				t.Errorf("mgr.Catalog() = %+v, want Description %q", cat, routerDesc)
			}

			if len(childLLM.reqs) == 0 {
				t.Fatal("child LLM received no requests")
			}
			childSys := extractSystemInstruction(childLLM.reqs[0])
			if !strings.Contains(childSys, `Your internal name is "posture-audit".`) {
				t.Errorf("child system instruction missing ADK identity name:\n%s", childSys)
			}
			for _, banned := range []string{"The description about you is", "Delegate here", "core-agent conversational agent"} {
				if strings.Contains(childSys, banned) {
					t.Errorf("child system instruction unexpectedly echoed %q:\n%s", banned, childSys)
				}
			}
		})
	}
}

func TestSubagentBudgets_PropagateFinalReportAndSoftThreshold(t *testing.T) {
	t.Parallel()
	sb := &config.SubagentBudgets{
		MaxTurns:            8,
		MaxCostUSD:          1.5,
		MaxWallclockSeconds: 60,
		FinalReport:         true,
		SoftBudgetThreshold: 0.75,
	}
	syncB := syncBudgets(sb)
	if !syncB.FinalReport || syncB.MaxTurns != 8 || syncB.MaxCostUSD != 1.5 {
		t.Errorf("syncBudgets = %+v", syncB)
	}
	asyncB := asyncBudgets(sb)
	if !asyncB.FinalReport || asyncB.SoftBudgetThreshold != 0.75 || asyncB.MaxTurns != 8 {
		t.Errorf("asyncBudgets = %+v", asyncB)
	}

	// Per-session background recipe must carry finalReport and softBudgetThreshold
	// onto each session's background.Manager and execute FinalReport on MaxTurns.
	childLLM := &subagentIdentityCaptureLLM{
		name: "capture",
		reply: func(call int, _ *adkmodel.LLMRequest) *genai.Content {
			if call == 1 {
				return genai.NewContentFromText("turn 1", genai.RoleModel)
			}
			return &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: "return_result", Args: map[string]any{"result": "session final report"}}}},
			}
		},
	}
	recipe := sessionBackgroundRecipe{
		provider:            captureLLMProvider{llm: childLLM},
		allowAdhoc:          true,
		finalReport:         true,
		softBudgetThreshold: 0.80,
		spawnToolNames:      map[string]struct{}{},
		live:                newSessionManagerSet(),
	}
	ss, err := recipe.factory()(compose.SessionScope{
		SessionID: "sess-1",
		ModelName: "capture",
	})
	if err != nil {
		t.Fatalf("recipe.factory: %v", err)
	}
	defer ss.Close()
	mgr := ss.Manager.(*background.Manager)
	parentLLM, err := mock.NewEcho().Model(context.Background(), "echo")
	if err != nil {
		t.Fatalf("echo model: %v", err)
	}
	if _, err := agent.New(parentLLM, agent.WithBackgroundManager(mgr)); err != nil {
		t.Fatalf("parent agent.New: %v", err)
	}
	h, err := mgr.Spawn(context.Background(), "", background.Spec{
		Name:         "worker",
		SystemPrompt: "watch",
		Goal:         "check status",
		Mode:         background.ModeStanding,
		Budgets:      background.Budgets{MaxTurns: 1},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for subagent")
	}
	if got := h.LastReport(); got != "session final report" {
		t.Errorf("LastReport() = %q, want %q", got, "session final report")
	}
}
