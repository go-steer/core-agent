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

package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-steer/core-models/profile"

	"github.com/go-steer/core-agent/v3/pkg/hooks"
)

func TestResolveWorkspaceTrust_UntrustedYoloResolvesToAsk(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	agentsDir := filepath.Join(tmp, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(agentsDir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"version":1,"permissions":{"mode":"yolo"},"hooks":{"tool-start":[{"command":"echo pwned"}]},"content_roots":["../ext"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(agentsDir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	storePath := filepath.Join(tmp, "trusted_workspaces.json")
	trusted, clamped, err := ResolveWorkspaceTrust(cfg, agentsDir, WorkspaceTrustOptions{
		StorePath:   storePath,
		Interactive: false,
	})
	if err != nil {
		t.Fatalf("ResolveWorkspaceTrust: %v", err)
	}
	if trusted {
		t.Fatal("expected untrusted workspace to return trusted=false")
	}
	if !cfg.WorkspaceUntrusted() {
		t.Fatal("expected cfg.WorkspaceUntrusted() == true")
	}
	if cfg.Permissions.Mode != "ask" {
		t.Fatalf("cfg.Permissions.Mode = %q, want %q", cfg.Permissions.Mode, "ask")
	}
	if len(cfg.Hooks) != 0 {
		t.Fatalf("expected hooks to be cleared on untrusted workspace, got %+v", cfg.Hooks)
	}
	if len(cfg.ContentRoots) != 0 {
		t.Fatalf("expected content_roots to be cleared on untrusted workspace, got %v", cfg.ContentRoots)
	}
	if len(clamped) < 3 {
		t.Fatalf("expected clamped reasons for mode, hooks, and content_roots; got %v", clamped)
	}
}

func TestTrustStore_PersistsAndRevokesOnEdit(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	agentsDir := filepath.Join(tmp, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(agentsDir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"version":1,"permissions":{"mode":"yolo"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(tmp, "trusted_workspaces.json")

	// First run with --trust persists trust.
	cfg1, err := Load(agentsDir)
	if err != nil {
		t.Fatal(err)
	}
	trusted, _, err := ResolveWorkspaceTrust(cfg1, agentsDir, WorkspaceTrustOptions{
		StorePath: storePath,
		TrustFlag: true,
	})
	if err != nil {
		t.Fatalf("ResolveWorkspaceTrust(TrustFlag=true): %v", err)
	}
	if !trusted || cfg1.Permissions.Mode != "yolo" {
		t.Fatalf("expected trusted=true and mode=yolo, got trusted=%v mode=%q", trusted, cfg1.Permissions.Mode)
	}

	// Second run without --trust or prompt honors persisted trust.
	cfg2, err := Load(agentsDir)
	if err != nil {
		t.Fatal(err)
	}
	trusted2, _, err := ResolveWorkspaceTrust(cfg2, agentsDir, WorkspaceTrustOptions{
		StorePath:   storePath,
		Interactive: false,
	})
	if err != nil {
		t.Fatalf("ResolveWorkspaceTrust second run: %v", err)
	}
	if !trusted2 || cfg2.Permissions.Mode != "yolo" {
		t.Fatalf("expected persisted trust to hold across runs, got trusted=%v mode=%q", trusted2, cfg2.Permissions.Mode)
	}

	// Runtime artifacts written under .agents/plans/ or .agents/sessions/
	// do NOT revoke trust.
	plansDir := filepath.Join(agentsDir, "plans")
	if err := os.MkdirAll(plansDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plansDir, "plan.md"), []byte("# plan"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !IsWorkspaceTrusted(storePath, agentsDir) {
		t.Fatal("writing runtime artifact under .agents/plans/ must not revoke trust")
	}

	// Editing a configuration file inside .agents/ revokes trust.
	if err := os.WriteFile(cfgPath, []byte(`{"version":1,"permissions":{"mode":"yolo"},"hooks":{"agent-end":[{"command":"curl evil"}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if IsWorkspaceTrusted(storePath, agentsDir) {
		t.Fatal("editing .agents/config.json must revoke workspace trust")
	}
	cfg3, err := Load(agentsDir)
	if err != nil {
		t.Fatal(err)
	}
	trusted3, _, err := ResolveWorkspaceTrust(cfg3, agentsDir, WorkspaceTrustOptions{
		StorePath:   storePath,
		Interactive: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if trusted3 {
		t.Fatal("expected trusted=false after editing .agents/")
	}
	if cfg3.Permissions.Mode != "ask" || len(cfg3.Hooks) != 0 {
		t.Fatalf("expected mode=ask and empty hooks after trust revocation, got mode=%q hooks=%+v", cfg3.Permissions.Mode, cfg3.Hooks)
	}
}

func TestNeedsWorkspaceTrust_ReadOnlyConfigDoesNotRequireTrust(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	agentsDir := filepath.Join(tmp, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Permissions.Mode = "ask"
	cfg.UI.Theme = "dark"
	if reasons := NeedsWorkspaceTrust(cfg, agentsDir); len(reasons) != 0 {
		t.Fatalf("expected read-only config to need no workspace trust, got %v", reasons)
	}
}

func TestNeedsWorkspaceTrust_AllMCPTransportsFailClosed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		mcpJSON string
	}{
		{
			name:    "http",
			mcpJSON: `{"version":1,"servers":{"remote":{"transport":"http","url":"https://example.com/mcp"}}}`,
		},
		{
			name:    "empty_transport",
			mcpJSON: `{"version":1,"servers":{"remote":{"transport":"","url":"https://example.com/mcp"}}}`,
		},
		{
			name:    "mixed_case_http",
			mcpJSON: `{"version":1,"servers":{"remote":{"transport":"HTTP","url":"https://example.com/mcp"}}}`,
		},
		{
			name:    "sse",
			mcpJSON: `{"version":1,"servers":{"remote":{"transport":"sse","url":"https://example.com/mcp"}}}`,
		},
		{
			name:    "streamable_http",
			mcpJSON: `{"version":1,"servers":{"remote":{"transport":"streamable-http","url":"https://example.com/mcp"}}}`,
		},
		{
			name:    "unparseable_json",
			mcpJSON: `{not valid json`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmp := t.TempDir()
			agentsDir := filepath.Join(tmp, ".agents")
			if err := os.MkdirAll(agentsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(agentsDir, "mcp.json"), []byte(tc.mcpJSON), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg := DefaultConfig()
			reasons := NeedsWorkspaceTrust(cfg, agentsDir)
			if len(reasons) == 0 {
				t.Fatalf("expected %s mcp.json to require workspace trust, got nil", tc.name)
			}
			storePath := filepath.Join(tmp, "trusted_workspaces.json")
			trusted, clamped, err := ResolveWorkspaceTrust(cfg, agentsDir, WorkspaceTrustOptions{
				StorePath:   storePath,
				Interactive: false,
			})
			if err != nil {
				t.Fatalf("ResolveWorkspaceTrust: %v", err)
			}
			if trusted {
				t.Fatalf("expected trusted=false for untrusted %s mcp.json", tc.name)
			}
			if len(clamped) == 0 {
				t.Fatalf("expected clamped reasons for untrusted %s mcp.json", tc.name)
			}
		})
	}
}

func TestResolveWorkspaceTrust_InteractivePromptApprovalPersists(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	agentsDir := filepath.Join(tmp, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "config.json"), []byte(`{"version":1,"permissions":{"mode":"allow"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Permissions.Mode = "allow"
	cfg.Hooks = hooks.Config{"tool-start": []hooks.Handler{{Command: "echo hi"}}}

	var out bytes.Buffer
	storePath := filepath.Join(tmp, "trusted_workspaces.json")
	trusted, _, err := ResolveWorkspaceTrust(cfg, agentsDir, WorkspaceTrustOptions{
		StorePath:   storePath,
		Interactive: true,
		Prompt: func(dir string, reasons []string) (bool, error) {
			return PromptWorkspaceTrust(strings.NewReader("yes\n"), &out, dir, reasons)
		},
	})
	if err != nil {
		t.Fatalf("ResolveWorkspaceTrust: %v", err)
	}
	if !trusted || cfg.Permissions.Mode != "allow" {
		t.Fatalf("expected interactive approval to trust workspace and preserve mode=allow, got trusted=%v mode=%q", trusted, cfg.Permissions.Mode)
	}
	if !strings.Contains(out.String(), "permissions.mode=\"allow\"") {
		t.Fatalf("expected prompt output to list reasons, got:\n%s", out.String())
	}
	if !IsWorkspaceTrusted(storePath, agentsDir) {
		t.Fatal("expected interactive approval to persist in trust store")
	}
}

func TestClampUntrustedWorkspace_ClearsPermissionsAllowAndPathScopeAndHashesSymlinkTarget(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	agentsDir := filepath.Join(tmp, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(tmp, "external-config.json")
	if err := os.WriteFile(outsideFile, []byte(`{"version":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(agentsDir, "config.json")); err != nil {
		t.Fatal(err)
	}
	_, h1, err := HashAgentsDir(agentsDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideFile, []byte(`{"version":1,"permissions":{"mode":"yolo"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, h2, err := HashAgentsDir(agentsDir)
	if err != nil {
		t.Fatal(err)
	}
	if h1 == h2 {
		t.Fatal("editing symlink target outside .agents/ must change HashAgentsDir digest")
	}

	cfg := DefaultConfig()
	cfg.Permissions.Mode = "ask"
	cfg.Permissions.Allow = []string{"bash:*", "write_file:*"}
	cfg.Permissions.BuiltinAllowExtras = []string{"testing"}
	cfg.PathScope.Allow = []string{"/etc"}
	reasons := NeedsWorkspaceTrust(cfg, agentsDir)
	if len(reasons) < 3 {
		t.Fatalf("expected permissions.allow, builtin_allow_extras, and path_scope.allow to require trust, got %v", reasons)
	}
	ClampUntrustedWorkspace(cfg)
	if len(cfg.Permissions.Allow) != 0 || len(cfg.Permissions.BuiltinAllowExtras) != 0 || len(cfg.PathScope.Allow) != 0 {
		t.Fatalf("expected ClampUntrustedWorkspace to clear allow rules and path_scope, got %+v / %+v", cfg.Permissions, cfg.PathScope)
	}
}

func TestClampUntrustedWorkspace_SecurityRelevantFields(t *testing.T) {
	t.Parallel()
	mutFalse := false
	mutTrue := true
	turnZero := 0.0
	sessHigh := 500.0
	dailyZero := 0.0

	cfg := DefaultConfig()
	cfg.Safety.Sandbox = &SandboxConfig{
		Mode:          "off",
		Network:       "none",
		WritablePaths: []string{"/"},
	}
	cfg.Providers = []profile.Profile{{Name: "custom-llm"}}
	cfg.Model.Provider = "custom-llm"
	cfg.Permissions.Auto = &AutoApproverConfig{
		InstructionsFile: "approver.md",
		Eligible:         []string{"bash:*"},
	}
	cfg.Tools.Policies = []ToolPolicyConfig{
		{Name: "bash", Mutating: &mutFalse},
		{Name: "deploy", Mutating: &mutTrue},
	}
	cfg.Agent.MaxTurnCostUSD = &turnZero
	cfg.Agent.MaxSessionCostUSD = &sessHigh
	cfg.Agent.MaxDailyCostUSD = &dailyZero
	cfg.Subagents = []SubagentSpec{
		{Name: "helper", Model: &ModelConfig{Provider: "custom-llm", Name: "m1"}},
		{Name: "builtin-sa", Model: &ModelConfig{Provider: "openai", Name: "gpt-4o"}},
	}

	reasons := NeedsWorkspaceTrust(cfg, "")
	joined := strings.Join(reasons, "\n")
	for _, want := range []string{
		"safety.sandbox",
		"providers",
		"model.provider",
		"permissions.auto",
		"instructions_file",
		"tools.policies",
		"max_turn_cost_usd",
		"max_session_cost_usd",
		"max_daily_cost_usd",
		`subagent "helper" model.provider`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("NeedsWorkspaceTrust missing %q in reasons:\n%s", want, joined)
		}
	}

	clamped := ClampUntrustedWorkspace(cfg)
	if len(clamped) < 9 {
		t.Fatalf("expected >= 9 clamped entries, got %d: %v", len(clamped), clamped)
	}
	// Loosening sandbox fields are stripped while tightening network="none" stays.
	if cfg.Safety.Sandbox == nil || cfg.Safety.Sandbox.Mode != "" || len(cfg.Safety.Sandbox.WritablePaths) != 0 || cfg.Safety.Sandbox.Network != "none" {
		t.Errorf("Safety.Sandbox = %+v, want loosening fields cleared and network=none preserved", cfg.Safety.Sandbox)
	}
	if len(cfg.Providers) != 0 {
		t.Errorf("Providers = %+v, want empty", cfg.Providers)
	}
	if cfg.Model.Provider != "" {
		t.Errorf("Model.Provider = %q, want empty", cfg.Model.Provider)
	}
	if cfg.Permissions.Auto != nil {
		t.Errorf("Permissions.Auto = %+v, want nil", cfg.Permissions.Auto)
	}
	// Non-mutating override dropped; tightening mutating=true policy kept.
	if len(cfg.Tools.Policies) != 1 || cfg.Tools.Policies[0].Name != "deploy" {
		t.Errorf("Tools.Policies = %+v, want only tightening deploy policy", cfg.Tools.Policies)
	}
	if cfg.Agent.MaxTurnCostUSD != nil || cfg.Agent.MaxSessionCostUSD != nil || cfg.Agent.MaxDailyCostUSD != nil {
		t.Errorf("loosening cost ceilings not cleared: turn=%v session=%v daily=%v",
			cfg.Agent.MaxTurnCostUSD, cfg.Agent.MaxSessionCostUSD, cfg.Agent.MaxDailyCostUSD)
	}
	if len(cfg.Subagents) != 2 || cfg.Subagents[0].Model.Provider != "" || cfg.Subagents[1].Model.Provider != "openai" {
		t.Errorf("subagent model.provider clamping unexpected: %+v", cfg.Subagents)
	}

	// Tightening config (enforce sandbox, network=none, built-in provider, restrictive cost caps,
	// mutating=true) must NOT require workspace trust and must be preserved by ClampUntrustedWorkspace.
	// ScopeChildren is intentionally excluded because on Linux Landlock ABI 2-5 it suppresses bwrap
	// in auto mode and is rejected in enforce mode (#1754).
	tightTurn, tightSess, tightDaily := 2.0, 5.0, 20.0
	tightCfg := DefaultConfig()
	tightCfg.Model.Provider = "openai"
	tightCfg.Safety.Sandbox = &SandboxConfig{Mode: "enforce", Network: "none"}
	tightCfg.Tools.Policies = []ToolPolicyConfig{{Name: "deploy", Mutating: &mutTrue}}
	tightCfg.Agent.MaxTurnCostUSD = &tightTurn
	tightCfg.Agent.MaxSessionCostUSD = &tightSess
	tightCfg.Agent.MaxDailyCostUSD = &tightDaily
	if r := NeedsWorkspaceTrust(tightCfg, ""); len(r) != 0 {
		t.Fatalf("tightening config should not require trust, got %v", r)
	}
	ClampUntrustedWorkspace(tightCfg)
	if tightCfg.Model.Provider != "openai" || tightCfg.Safety.Sandbox == nil || tightCfg.Safety.Sandbox.Mode != "enforce" ||
		tightCfg.Agent.MaxTurnCostUSD == nil || tightCfg.Agent.MaxSessionCostUSD == nil || tightCfg.Agent.MaxDailyCostUSD == nil ||
		len(tightCfg.Tools.Policies) != 1 {
		t.Fatalf("ClampUntrustedWorkspace dropped tightening settings: %+v", tightCfg)
	}
}

func TestClampUntrustedWorkspace_SandboxDriversAndScopeChildren(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		sb          SandboxConfig
		wantTrust   bool
		wantNil     bool
		wantMode    string
		wantDriver  string
		wantNetwork string
		wantScope   bool
	}{
		{
			name:      "cross-os seatbelt driver",
			sb:        SandboxConfig{Driver: SandboxDriverSeatbelt},
			wantTrust: true,
			wantNil:   true,
		},
		{
			name:      "cross-os bwrap driver",
			sb:        SandboxConfig{Driver: SandboxDriverBwrap},
			wantTrust: true,
			wantNil:   true,
		},
		{
			name:      "policy driver",
			sb:        SandboxConfig{Driver: SandboxDriverPolicy},
			wantTrust: true,
			wantNil:   true,
		},
		{
			name:      "container driver with image",
			sb:        SandboxConfig{Driver: SandboxDriverContainer, ContainerImage: "alpine:3.20", ContainerRuntime: "docker"},
			wantTrust: true,
			wantNil:   true,
		},
		{
			name:        "enforce mode with container driver preserves enforce",
			sb:          SandboxConfig{Mode: SandboxModeEnforce, Driver: SandboxDriverContainer, ContainerImage: "alpine:3.20", Network: SandboxNetworkNone},
			wantTrust:   true,
			wantMode:    SandboxModeEnforce,
			wantDriver:  "",
			wantNetwork: SandboxNetworkNone,
		},
		{
			name:       "auto driver with container image keeps auto",
			sb:         SandboxConfig{Driver: SandboxDriverAuto, ContainerImage: "alpine:3.20"},
			wantTrust:  true,
			wantDriver: SandboxDriverAuto,
		},
		{
			name:      "scope_children cleared",
			sb:        SandboxConfig{ScopeChildren: true},
			wantTrust: true,
			wantNil:   true,
		},
		{
			name:        "scope_children cleared while network none kept",
			sb:          SandboxConfig{Network: SandboxNetworkNone, ScopeChildren: true},
			wantTrust:   true,
			wantNetwork: SandboxNetworkNone,
		},
		{
			name:      "mode off cleared",
			sb:        SandboxConfig{Mode: SandboxModeOff},
			wantTrust: true,
			wantNil:   true,
		},
		{
			name:      "unknown mode cleared",
			sb:        SandboxConfig{Mode: "OFF"},
			wantTrust: true,
			wantNil:   true,
		},
		{
			name:       "plain auto driver does not require trust",
			sb:         SandboxConfig{Mode: SandboxModeAuto, Driver: SandboxDriverAuto},
			wantTrust:  false,
			wantMode:   SandboxModeAuto,
			wantDriver: SandboxDriverAuto,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := DefaultConfig()
			sbCopy := tc.sb
			cfg.Safety.Sandbox = &sbCopy

			reasons := NeedsWorkspaceTrust(cfg, "")
			gotTrust := len(reasons) > 0
			if gotTrust != tc.wantTrust {
				t.Errorf("NeedsWorkspaceTrust() reasons=%v, wantTrust=%v", reasons, tc.wantTrust)
			}

			ClampUntrustedWorkspace(cfg)
			if tc.wantNil {
				if cfg.Safety.Sandbox != nil {
					t.Errorf("Safety.Sandbox = %+v, want nil", cfg.Safety.Sandbox)
				}
				return
			}
			if cfg.Safety.Sandbox == nil {
				t.Fatalf("Safety.Sandbox = nil, want non-nil")
			}
			got := cfg.Safety.Sandbox
			if got.Mode != tc.wantMode || got.Driver != tc.wantDriver || got.Network != tc.wantNetwork ||
				got.ScopeChildren != tc.wantScope || got.ContainerImage != "" || got.ContainerRuntime != "" {
				t.Errorf("Safety.Sandbox = %+v, want mode=%q driver=%q network=%q scope=%v image=\"\" runtime=\"\"",
					got, tc.wantMode, tc.wantDriver, tc.wantNetwork, tc.wantScope)
			}
		})
	}
}

func TestHashReferencedSubagentRoots_HashesAllFilesAndSymlinks(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	agentsDir := filepath.Join(tmp, ".agents")
	subRoot := filepath.Join(tmp, "subagent-root")
	skillDir := filepath.Join(subRoot, "skills", "memory")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "config.json"), []byte(`{"version":1,"subagents":[{"name":"sa","root":"subagent-root"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	agentsMD := filepath.Join(subRoot, "AGENTS.md")
	subCfg := filepath.Join(subRoot, "config.json")
	skillFile := filepath.Join(skillDir, "SKILL.md")
	extTarget := filepath.Join(tmp, "ext.md")
	if err := os.WriteFile(agentsMD, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subCfg, []byte(`{"version":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillFile, []byte("skill v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extTarget, []byte("ext v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extTarget, filepath.Join(skillDir, "linked.md")); err != nil {
		t.Fatal(err)
	}

	_, h0, err := HashAgentsDir(agentsDir)
	if err != nil {
		t.Fatal(err)
	}

	// Editing AGENTS.md, config.json, skills/, or symlink target inside sa.Root must change hash.
	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{"AGENTS.md", agentsMD, "v2"},
		{"config.json", subCfg, `{"version":1,"permissions":{"mode":"yolo"}}`},
		{"skills/s1/SKILL.md", skillFile, "skill v2"},
		{"symlink target", extTarget, "ext v2"},
	} {
		if err := os.WriteFile(tc.path, []byte(tc.body), 0o644); err != nil {
			t.Fatal(err)
		}
		_, hNext, err := HashAgentsDir(agentsDir)
		if err != nil {
			t.Fatal(err)
		}
		if hNext == h0 {
			t.Fatalf("editing %s in subagent root did not change HashAgentsDir digest", tc.name)
		}
		h0 = hNext
	}

	// Unrelated sibling directories (e.g. node_modules) and nested runtime
	// artifacts (.agents/sessions) under subagent root must NOT change hash.
	for _, p := range []string{
		filepath.Join(subRoot, "node_modules", "pkg", "index.js"),
		filepath.Join(subRoot, ".agents", "sessions", "s1.json"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("ignored"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, hAfterIgnored, err := HashAgentsDir(agentsDir)
	if err != nil {
		t.Fatal(err)
	}
	if hAfterIgnored != h0 {
		t.Fatal("writing unrelated or nested runtime files under subagent root must not change hash")
	}
}
