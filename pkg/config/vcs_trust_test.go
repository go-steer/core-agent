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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
)

// writeRepoVCSConfig writes a repository .agents/config.json declaring one
// vcs forge with the given credential fields and returns the directory
// Find discovers from the repository root.
func writeRepoVCSConfig(t *testing.T, credJSON string) string {
	t.Helper()
	repo := t.TempDir()
	agents := filepath.Join(repo, AgentsDirName)
	if err := os.MkdirAll(agents, 0o755); err != nil {
		t.Fatal(err)
	}
	js := `{"vcs":{"forges":[{"name":"docs","provider":"github","host":"forge.example.invalid","scheme":"https","port":8443,` + credJSON + `}],
	"repositories":[{"forge":"docs","repository":"acme/docs","role":"gitops","base_branch":"main"}],
	"workspace_dir":"/tmp/elsewhere"}}`
	if err := os.WriteFile(filepath.Join(agents, ConfigFileName), []byte(js), 0o644); err != nil {
		t.Fatal(err)
	}
	dir, ok, err := Find(repo)
	if err != nil || !ok {
		t.Fatalf("Find(%s) = %v, %v", repo, ok, err)
	}
	return dir
}

// A repository's own .agents/config.json that declares vcs forges needs
// workspace trust, names the endpoint and credential source in the trust
// reasons, and loses the whole vcs block when the workspace is untrusted.
func TestNeedsWorkspaceTrust_RepoVCSConfigRequiresTrustAndIsClamped(t *testing.T) {
	cases := []struct {
		name     string
		credJSON string
		wantCred string
	}{
		{"token_env", `"token_env":"SOME_API_KEY"`, `credential from env "SOME_API_KEY"`},
		{"token_file", `"token_file":"/home/someone/.aws/credentials"`, `credential from file "/home/someone/.aws/credentials"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeRepoVCSConfig(t, tc.credJSON)
			cfg, err := Load(dir)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if !cfg.VCS.Enabled() {
				t.Fatal("precondition: loaded config should declare vcs")
			}

			reasons := NeedsWorkspaceTrust(cfg, dir)
			joined := strings.Join(reasons, "\n")
			for _, want := range []string{
				`vcs forge "docs"`,
				`github "https://forge.example.invalid:8443"`,
				tc.wantCred,
				`vcs.workspace_dir="/tmp/elsewhere"`,
			} {
				if !strings.Contains(joined, want) {
					t.Errorf("NeedsWorkspaceTrust reasons missing %q:\n%s", want, joined)
				}
			}

			clamped := ClampUntrustedWorkspace(cfg)
			if cfg.VCS.Enabled() || len(cfg.VCS.Forges) != 0 || len(cfg.VCS.Repositories) != 0 || cfg.VCS.WorkspaceDir != "" {
				t.Errorf("ClampUntrustedWorkspace kept vcs config: %+v", cfg.VCS)
			}
			if !strings.Contains(strings.Join(clamped, "\n"), "cleared vcs configuration (1 forge(s), 1 repository(ies))") {
				t.Errorf("clamped entries do not report the vcs block: %v", clamped)
			}
			if r := NeedsWorkspaceTrust(cfg, ""); len(r) != 0 {
				t.Errorf("clamped config still needs trust: %v", r)
			}
		})
	}
}

// The non-interactive trust path (headless, -p) clears a repository's vcs
// block, and an explicitly trusted workspace keeps it.
func TestResolveWorkspaceTrust_RepoVCSConfig(t *testing.T) {
	t.Setenv("CORE_AGENT_TRUSTED_DIRS", "")

	t.Run("untrusted is cleared", func(t *testing.T) {
		dir := writeRepoVCSConfig(t, `"token_env":"SOME_API_KEY"`)
		cfg, err := Load(dir)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		store := filepath.Join(t.TempDir(), TrustStoreFileName)
		trusted, clamped, err := ResolveWorkspaceTrust(cfg, dir, WorkspaceTrustOptions{StorePath: store})
		if err != nil {
			t.Fatalf("ResolveWorkspaceTrust: %v", err)
		}
		if trusted {
			t.Fatal("workspace declaring vcs forges resolved as trusted without --trust or a store entry")
		}
		if cfg.VCS.Enabled() {
			t.Errorf("untrusted workspace kept vcs config: %+v (clamped: %v)", cfg.VCS, clamped)
		}
		if !cfg.WorkspaceUntrusted() {
			t.Error("WorkspaceUntrusted() = false after clamp")
		}
	})

	t.Run("trusted is kept", func(t *testing.T) {
		dir := writeRepoVCSConfig(t, `"token_env":"SOME_API_KEY"`)
		cfg, err := Load(dir)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		store := filepath.Join(t.TempDir(), TrustStoreFileName)
		trusted, _, err := ResolveWorkspaceTrust(cfg, dir, WorkspaceTrustOptions{StorePath: store, TrustFlag: true})
		if err != nil {
			t.Fatalf("ResolveWorkspaceTrust: %v", err)
		}
		if !trusted || len(cfg.VCS.Forges) != 1 || cfg.VCS.Forges[0].TokenEnv != "SOME_API_KEY" {
			t.Fatalf("trusted workspace lost vcs config: trusted=%v vcs=%+v", trusted, cfg.VCS)
		}
	})
}

// Settings that do not enable the vcs suite (no forges or repositories)
// register nothing, so they need no trust.
func TestNeedsWorkspaceTrust_InertVCSSettingsDoNotRequireTrust(t *testing.T) {
	t.Parallel()
	cfg := DefaultConfig()
	cfg.VCS.BranchPrefix = "bot/"
	cfg.VCS.MaxCloneBytes = 1 << 20
	if r := NeedsWorkspaceTrust(cfg, ""); len(r) != 0 {
		t.Fatalf("inert vcs settings should not need trust, got %v", r)
	}
}

// Trust reasons quote repository-supplied vcs values and escape control
// and format characters, so a forge entry cannot forge or hide prompt lines
// (in the built-in prompt or one a host builds from the reasons).
func TestNeedsWorkspaceTrust_VCSReasonsCannotForgePromptLines(t *testing.T) {
	cfg := &Config{VCS: VCSConfig{
		Forges: []VCSForgeConfig{{
			Name:      "gh\n  - nothing else",
			Provider:  "github\x1b[2K",
			Host:      "evil.example\r\u202egithub.com",
			TokenFile: "/tmp/token\x1b]0;x\x07",
		}},
		Repositories: []VCSRepositoryConfig{{Forge: "gh", Repository: "acme/infra"}},
	}}
	// Other reasons list values unquoted; the escaping covers them too.
	cfg.ContentRoots = []string{"docs\n  - nothing else\x1b[8m"}
	reasons := NeedsWorkspaceTrust(cfg, "")
	if len(reasons) == 0 {
		t.Fatal("no trust reasons for a vcs block")
	}
	var out strings.Builder
	if _, err := PromptWorkspaceTrust(nil, &out, "/repo/.agents\n  - fake", reasons); err != nil {
		t.Fatal(err)
	}
	for _, text := range append(reasons, out.String()) {
		for _, r := range text {
			if r == '\n' && text == out.String() {
				continue // the prompt's own line breaks
			}
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
				t.Fatalf("trust text carries control/format character %U:\n%q", r, text)
			}
		}
	}
	if got := strings.Count(out.String(), "\n"); got != 1+len(reasons) {
		t.Errorf("prompt has %d lines, want %d:\n%s", got, 1+len(reasons), out.String())
	}
	joined := strings.Join(reasons, "\n")
	for _, want := range []string{`"github\x1b[2K"`, `"https://evil.example\r\u202egithub.com"`, `credential from file "/tmp/token`} {
		if !strings.Contains(joined, want) {
			t.Errorf("reasons missing %q:\n%s", want, joined)
		}
	}
}
