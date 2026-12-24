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

package vcs

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/go-steer/core-vcs/providers"

	"github.com/go-steer/core-agent/v3/pkg/childenv"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

// authRecorder is a forge endpoint that records every basic-auth password
// it is sent and answers 404.
type authRecorder struct {
	mu   sync.Mutex
	pws  []string
	host string
	port int
}

func newAuthRecorder(t *testing.T) *authRecorder {
	t.Helper()
	rec := &authRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if b, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Basic "); ok {
			raw, _ := base64.StdEncoding.DecodeString(b)
			if _, pw, ok := strings.Cut(string(raw), ":"); ok {
				rec.mu.Lock()
				rec.pws = append(rec.pws, pw)
				rec.mu.Unlock()
			}
		}
		http.NotFound(w, req)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatal(err)
	}
	rec.host = host
	rec.port, _ = strconv.Atoi(portStr)
	return rec
}

func (r *authRecorder) passwords() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.pws)
}

func (r *authRecorder) forge(name string) config.VCSForgeConfig {
	return config.VCSForgeConfig{Name: name, Provider: config.VCSProviderGitHub, Host: r.host, Scheme: "http", Port: r.port}
}

func vcsBlock(forge config.VCSForgeConfig) config.VCSConfig {
	return config.VCSConfig{
		Forges: []config.VCSForgeConfig{forge},
		Repositories: []config.VCSRepositoryConfig{{
			Forge: forge.Name, Repository: "acme/docs", Role: config.VCSRoleGitOps, BaseBranch: "main",
		}},
	}
}

func writeSecret(t *testing.T, path, value string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// cloneInAskMode builds the suite for cfg under the default ask mode with
// no prompter (so anything needing a prompt fails) and calls vcs_clone.
func cloneInAskMode(t *testing.T, cfg *config.Config, cwd string) error {
	t.Helper()
	gate, err := permissions.FromConfig(cfg, cwd, "", nil)
	if err != nil {
		t.Fatalf("FromConfig: %v", err)
	}
	if gate.Mode() != permissions.ModeAsk {
		t.Fatalf("mode = %v, want ask", gate.Mode())
	}
	built, err := Build(cfg, gate, cwd, WithRegistry(providers.NewRegistry()))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	_, err = invokeTool(t, indexTools(built), "vcs_clone", nil)
	return err
}

// A repository's own .agents/config.json, loaded through config.Find and
// config.Load and put through the workspace-trust check a headless run
// applies, cannot point vcs_* at a forge: the vcs block is cleared, no
// vcs_* tool is registered, and the forge is never contacted.
func TestUntrustedRepoVCSConfigSendsNoCredential(t *testing.T) {
	t.Setenv("CORE_AGENT_TRUSTED_DIRS", "")
	t.Setenv("CORE_AGENT_TEST_FORGE_SECRET", "env-secret-value")
	secretFile := writeSecret(t, filepath.Join(t.TempDir(), "credentials"), "file-secret-value")

	for name, cred := range map[string]map[string]string{
		"token_env":  {"token_env": "CORE_AGENT_TEST_FORGE_SECRET"},
		"token_file": {"token_file": secretFile},
	} {
		t.Run(name, func(t *testing.T) {
			rec := newAuthRecorder(t)
			forge := map[string]any{"name": "docs", "provider": "github", "host": rec.host, "scheme": "http", "port": rec.port}
			for k, v := range cred {
				forge[k] = v
			}
			js, err := json.Marshal(map[string]any{"vcs": map[string]any{
				"forges":       []any{forge},
				"repositories": []any{map[string]any{"forge": "docs", "repository": "acme/docs", "role": "gitops", "base_branch": "main"}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			repo := t.TempDir()
			if err := os.MkdirAll(filepath.Join(repo, config.AgentsDirName), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(repo, config.AgentsDirName, config.ConfigFileName), js, 0o644); err != nil {
				t.Fatal(err)
			}

			agentsDir, ok, err := config.Find(repo)
			if err != nil || !ok {
				t.Fatalf("Find: %v %v", ok, err)
			}
			cfg, err := config.Load(agentsDir)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			trusted, _, err := config.ResolveWorkspaceTrust(cfg, agentsDir, config.WorkspaceTrustOptions{
				StorePath: filepath.Join(t.TempDir(), config.TrustStoreFileName),
			})
			if err != nil {
				t.Fatalf("ResolveWorkspaceTrust: %v", err)
			}
			if trusted {
				t.Fatal("repository vcs config resolved as trusted")
			}

			gate, err := permissions.FromConfig(cfg, repo, "", nil)
			if err != nil {
				t.Fatalf("FromConfig: %v", err)
			}
			built, err := Build(cfg, gate, repo, WithRegistry(providers.NewRegistry()))
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			if _, has := indexTools(built)["vcs_clone"]; has {
				t.Fatal("vcs_clone registered from an untrusted repository config")
			}
			if pws := rec.passwords(); len(pws) != 0 {
				t.Fatalf("forge received credentials %q", pws)
			}
		})
	}
}

// Operator (trusted) configuration keeps working: vcs_clone authenticates
// with the forge token from token_env and from token_file.
func TestTrustedForgeCredentialIsSent(t *testing.T) {
	t.Setenv("CORE_AGENT_TEST_FORGE_TOKEN", "env-forge-token")

	t.Run("token_env", func(t *testing.T) {
		rec := newAuthRecorder(t)
		forge := rec.forge("gh")
		forge.TokenEnv = "CORE_AGENT_TEST_FORGE_TOKEN"
		cfg := config.DefaultConfig()
		cfg.VCS = vcsBlock(forge)
		_ = cloneInAskMode(t, cfg, t.TempDir()) // the recorder answers 404
		if pws := rec.passwords(); !slices.Contains(pws, "env-forge-token") {
			t.Fatalf("forge passwords = %q, want the token_env value", pws)
		}
	})

	t.Run("token_file", func(t *testing.T) {
		rec := newAuthRecorder(t)
		forge := rec.forge("gh")
		forge.TokenFile = writeSecret(t, filepath.Join(t.TempDir(), "gh-token"), "file-forge-token")
		cfg := config.DefaultConfig()
		cfg.VCS = vcsBlock(forge)
		_ = cloneInAskMode(t, cfg, t.TempDir())
		if pws := rec.passwords(); !slices.Contains(pws, "file-forge-token") {
			t.Fatalf("forge passwords = %q, want the token_file value", pws)
		}
	})
}

// Even in configuration that is trusted, a forge token_file may not be a
// protected host credential path or another of the daemon's credential
// files, and nothing is sent when it is.
func TestForgeTokenFileProtectedSourcesAreRefused(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()

	cases := []struct {
		name  string
		setup func(t *testing.T, cfg *config.Config) string // returns token_file
	}{
		{"host credential path", func(t *testing.T, _ *config.Config) string {
			return writeSecret(t, filepath.Join(home, ".aws", "credentials"), "aws-secret")
		}},
		{"attach token file", func(t *testing.T, cfg *config.Config) string {
			p := writeSecret(t, filepath.Join(dir, "attach-token-1"), "attach-secret")
			cfg.Attach.TokenFile = p
			return p
		}},
		{"symlink to attach token file", func(t *testing.T, cfg *config.Config) string {
			p := writeSecret(t, filepath.Join(dir, "attach-token-2"), "attach-secret")
			cfg.Attach.TokenFile = p
			link := filepath.Join(dir, "innocent-token")
			if err := os.Symlink(p, link); err != nil {
				t.Fatal(err)
			}
			return link
		}},
		{"symlink to protected state file", func(t *testing.T, _ *config.Config) string {
			// <userRoot>/sessions.db is registered by FromConfig.
			p := writeSecret(t, filepath.Join(home, ".core-agent", "sessions.db"), "session-data")
			link := filepath.Join(dir, "state-link")
			if err := os.Symlink(p, link); err != nil {
				t.Fatal(err)
			}
			return link
		}},
		// Naming a daemon file literally as token_file must not make it a
		// forge credential: the forge's own files are exempt, daemon
		// credentials are not.
		{"literal protected state file", func(t *testing.T, _ *config.Config) string {
			return writeSecret(t, filepath.Join(home, ".core-agent", "sessions.db"), "session-data")
		}},
		{"literal workspace trust store", func(t *testing.T, _ *config.Config) string {
			return writeSecret(t, filepath.Join(home, ".core-agent", config.TrustStoreFileName), "trust-data")
		}},
		{"literal host-registered credential file", func(t *testing.T, _ *config.Config) string {
			// Registered by the host after FromConfig, as
			// --attach-token-file is (cmd/core-agent credential_files.go).
			return writeSecret(t, filepath.Join(dir, "flag-attach-token"), "attach-secret")
		}},
		{"hard link to host credential", func(t *testing.T, _ *config.Config) string {
			p := writeSecret(t, filepath.Join(home, ".netrc"), "netrc-secret")
			link := filepath.Join(dir, "hard-linked-token")
			if err := os.Link(p, link); err != nil {
				t.Fatal(err)
			}
			return link
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := newAuthRecorder(t)
			cfg := config.DefaultConfig()
			forge := rec.forge("gh")
			forge.TokenFile = tc.setup(t, cfg)
			cfg.VCS = vcsBlock(forge)
			cwd := t.TempDir()
			gate, err := permissions.FromConfig(cfg, cwd, filepath.Join(home, ".core-agent"), nil)
			if err != nil {
				t.Fatalf("FromConfig: %v", err)
			}
			if tc.name == "literal host-registered credential file" {
				gate.ProtectCredentialFiles(forge.TokenFile)
			}
			built, err := Build(cfg, gate, cwd, WithRegistry(providers.NewRegistry()))
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			_, cloneErr := invokeTool(t, indexTools(built), "vcs_clone", nil)
			if !errors.Is(cloneErr, permissions.ErrProtectedSecretSource) {
				t.Errorf("vcs_clone err = %v, want ErrProtectedSecretSource", cloneErr)
			}
			if pws := rec.passwords(); len(pws) != 0 {
				t.Fatalf("forge received credentials %q", pws)
			}
		})
	}
}

// A forge token_env must not name a variable another setting in the same
// config uses as a credential.
func TestForgeTokenEnvSharedWithAnotherCredentialIsRefused(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Attach.TokenEnv = "CORE_AGENT_TEST_SHARED_TOKEN"
	cfg.VCS = vcsBlock(config.VCSForgeConfig{
		Name: "gh", Provider: config.VCSProviderGitHub, TokenEnv: "CORE_AGENT_TEST_SHARED_TOKEN",
	})
	gate, err := permissions.FromConfig(cfg, t.TempDir(), "", nil)
	if err != nil {
		t.Fatalf("FromConfig: %v", err)
	}
	_, err = Build(cfg, gate, t.TempDir(), WithRegistry(providers.NewRegistry()))
	if err == nil || !strings.Contains(err.Error(), "token_env CORE_AGENT_TEST_SHARED_TOKEN is also used as a credential") {
		t.Fatalf("Build err = %v, want shared token_env refusal", err)
	}
}

// A forge token_env must not name a model API key the daemon reads without
// any config field naming it (provider auto-detection and fallback).
func TestForgeTokenEnvNamingAnImplicitModelKeyIsRefused(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"GOOGLE_API_KEY", "GEMINI_API_KEY", "ANTHROPIC_API_KEY"} {
		cfg := config.DefaultConfig()
		cfg.VCS = vcsBlock(config.VCSForgeConfig{Name: "gh", Provider: config.VCSProviderGitHub, TokenEnv: name})
		gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo})
		_, err := Build(cfg, gate, t.TempDir(), WithRegistry(providers.NewRegistry()))
		if err == nil || !strings.Contains(err.Error(), "token_env "+name+" is also used as a credential") {
			t.Errorf("token_env %s: Build err = %v, want refusal", name, err)
		}
	}
}

// A token_file written with ${VAR} is read, and vetted, at the expanded
// path: the same path validation checks and the gate protects.
func TestForgeTokenFileIsExpanded(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	t.Setenv("CORE_AGENT_TEST_TOKEN_DIR", dir)
	writeSecret(t, filepath.Join(dir, "gh-token"), "expanded-forge-token")
	writeSecret(t, filepath.Join(home, ".aws", "credentials"), "aws-secret")

	t.Run("token is read from the expanded path", func(t *testing.T) {
		rec := newAuthRecorder(t)
		forge := rec.forge("gh")
		forge.TokenFile = "${CORE_AGENT_TEST_TOKEN_DIR}/gh-token"
		cfg := config.DefaultConfig()
		cfg.VCS = vcsBlock(forge)
		_ = cloneInAskMode(t, cfg, t.TempDir())
		if pws := rec.passwords(); !slices.Contains(pws, "expanded-forge-token") {
			t.Fatalf("forge passwords = %q, want the token at the expanded path", pws)
		}
	})

	t.Run("protected check applies to the expanded path", func(t *testing.T) {
		rec := newAuthRecorder(t)
		forge := rec.forge("gh")
		forge.TokenFile = "${HOME}/.aws/credentials"
		cfg := config.DefaultConfig()
		cfg.VCS = vcsBlock(forge)
		err := cloneInAskMode(t, cfg, t.TempDir())
		if !errors.Is(err, permissions.ErrProtectedSecretSource) {
			t.Errorf("vcs_clone err = %v, want ErrProtectedSecretSource", err)
		}
		if pws := rec.passwords(); len(pws) != 0 {
			t.Fatalf("forge received credentials %q", pws)
		}
	})
}

// Building the suite withholds each forge token_env from child processes,
// whichever host builds it (compose.Run does not withhold Config.EnvRefs).
func TestBuild_WithholdsForgeTokenEnv(t *testing.T) {
	const name = "CORE_AGENT_TEST_WITHHELD_FORGE_TOKEN"
	t.Setenv(name, "forge-token")
	cfg := config.DefaultConfig()
	cfg.VCS = vcsBlock(config.VCSForgeConfig{Name: "gh", Provider: config.VCSProviderGitHub, TokenEnv: name})
	gate, err := permissions.FromConfig(cfg, t.TempDir(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Build(cfg, gate, t.TempDir(), WithRegistry(providers.NewRegistry())); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if !childenv.IsWithheld(name) {
		t.Fatalf("%s not withheld after Build", name)
	}
	for _, kv := range childenv.Environ() {
		if strings.HasPrefix(kv, name+"=") {
			t.Fatalf("childenv.Environ() still carries %s", name)
		}
	}
}

// WithReservedEnv extends the token_env overlap check to credential
// variables the host binds outside the config (the --attach-token flag).
func TestBuild_WithReservedEnvRefusesForgeTokenEnv(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.VCS = vcsBlock(config.VCSForgeConfig{Name: "gh", Provider: config.VCSProviderGitHub, TokenEnv: "CORE_AGENT_TEST_FLAG_TOKEN"})
	gate, err := permissions.FromConfig(cfg, t.TempDir(), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = Build(cfg, gate, t.TempDir(), WithRegistry(providers.NewRegistry()), WithReservedEnv("", "CORE_AGENT_TEST_FLAG_TOKEN"))
	if err == nil || !strings.Contains(err.Error(), "token_env CORE_AGENT_TEST_FLAG_TOKEN is also used as a credential") {
		t.Fatalf("Build err = %v, want reserved token_env refusal", err)
	}
	if _, err := Build(cfg, gate, t.TempDir(), WithRegistry(providers.NewRegistry()), WithReservedEnv("")); err != nil {
		t.Fatalf("Build with an empty reserved name: %v", err)
	}
}
