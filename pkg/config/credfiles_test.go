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
	"slices"
	"testing"
)

// The bearer table is protected whenever it is configured — switched
// off or not, since it still holds live tokens — and the TLS key, which
// authenticates the daemon rather than a caller, is not.
func TestCredentialFiles(t *testing.T) {
	t.Parallel()
	var nilCfg *Config
	if got := nilCfg.CredentialFiles(); got != nil {
		t.Errorf("nil config: %v", got)
	}
	c := DefaultConfig()
	if got := c.CredentialFiles(); len(got) != 0 {
		t.Errorf("default config names credential files: %v", got)
	}
	c.Attach.TLSKey = "/etc/tls/key.pem"
	c.Attach.MultiSession.Auth.TableFile = "/etc/core-agent/users.json"
	if got, want := c.CredentialFiles(), []string{"/etc/core-agent/users.json"}; !slices.Equal(got, want) {
		t.Errorf("CredentialFiles() = %v, want %v", got, want)
	}
	c.Attach.MultiSession.Enabled = true
	if got := c.CredentialFiles(); len(got) != 1 {
		t.Errorf("enabling multi-session changed the set: %v", got)
	}
}

// The attach token file is a caller credential too, and token_file is
// ${VAR}-expanded when the attach options are built, so both spellings
// are protected. Not parallel: t.Setenv.
func TestCredentialFilesIncludeTheAttachTokenFile(t *testing.T) {
	t.Setenv("CORE_AGENT_1201_SECRETS_DIR", "/run/secrets")
	c := DefaultConfig()
	c.Attach.TokenFile = "${CORE_AGENT_1201_SECRETS_DIR}/attach"
	got := c.CredentialFiles()
	want := []string{"${CORE_AGENT_1201_SECRETS_DIR}/attach", "/run/secrets/attach"}
	if !slices.Equal(got, want) {
		t.Errorf("CredentialFiles() = %v, want %v", got, want)
	}
	c.Attach.TokenFile = "/run/secrets/plain"
	if got := c.CredentialFiles(); !slices.Equal(got, []string{"/run/secrets/plain"}) {
		t.Errorf("CredentialFiles() = %v", got)
	}
}

func TestProtectedStateFiles(t *testing.T) {
	t.Setenv("CORE_AGENT_TRUST_FILE", "/custom/trust.json")
	got := ProtectedStateFiles("/home/u/.core-agent", "/var/lib/custom.db")
	want := []string{
		"/home/u/.core-agent/sessions.db",
		"/home/u/.core-agent/sessions.db-wal",
		"/home/u/.core-agent/sessions.db-shm",
		"/home/u/.core-agent/trusted_workspaces.json",
		"/custom/trust.json",
		"/var/lib/custom.db",
		"/var/lib/custom.db-wal",
		"/var/lib/custom.db-shm",
	}
	if !slices.Equal(got, want) {
		t.Errorf("ProtectedStateFiles() = %v, want %v", got, want)
	}
}

func TestValidateMultiSessionMaxMode(t *testing.T) {
	t.Parallel()
	for _, valid := range []string{"", "plan", "ask", "auto", "acceptEdits", "yolo"} {
		c := DefaultConfig()
		c.Attach.MultiSession.MaxMode = valid
		if err := c.Validate(); err != nil {
			t.Errorf("MaxMode=%q rejected: %v", valid, err)
		}
	}
	c := DefaultConfig()
	c.Attach.MultiSession.MaxMode = "invalid"
	if err := c.Validate(); err == nil {
		t.Error("invalid MaxMode was accepted")
	}
}
