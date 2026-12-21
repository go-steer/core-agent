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
)

// CredentialFiles returns every file this config makes the daemon read
// a caller credential from — a credential that authenticates someone to
// the daemon and so can answer the agent's permission prompts (#1201).
// The permission gate refuses every agent tool call that names one.
//
// Today that is the multi-session bearer table and the attach token file
// (attach.token_file). Each is returned whenever it is set, in use or
// not: a table the operator left configured but switched off still
// holds live tokens, and the first boot that turns multi-session on must
// not be the first boot that protects it.
//
// token_file passes through ${VAR} expansion when the attach options are
// built (compose.BuildAttachOptions), so both the literal and the
// expanded path are returned; an unset variable is kept literal there
// and here. A path given only by the --attach-token-file flag never
// reaches Config — cmd/core-agent registers that one itself.
//
// Unlike EnvRefs this is a hand-written list, because "is a file path"
// is not a property a field's name carries (system_prompt_file,
// peer_state_file and instructions_file are paths, not credentials).
// A new config field naming a file the daemon reads a caller credential
// from belongs here; a test pins the current set.
//
// Deliberately absent: attach.tls_key. It authenticates the daemon to
// its clients, not a caller to the daemon, so it answers no prompt.
// Provider and cloud credential files (ADC) are absent for the reason
// they are absent from EnvRefs' withheld set: SDKs consume them and a
// coding agent's own tooling needs them.
//
// A nil *Config returns nil.
func (c *Config) CredentialFiles() []string {
	if c == nil {
		return nil
	}
	var out []string
	if p := c.Attach.MultiSession.Auth.TableFile; p != "" {
		out = append(out, p)
	}
	if p := c.Attach.TokenFile; p != "" {
		out = append(out, p)
		if x := expandKeepUnset(p); x != p {
			out = append(out, x)
		}
	}
	return out
}

// ProtectedStateFiles returns the runtime session-store and workspace-trust
// paths under userRoot (typically ~/.core-agent) plus any explicit
// sessionDBPath — including SQLite -wal and -shm sidecar files — that agent
// tools must never read or write (#1749).
//
// Kept separate from CredentialFiles() so config-declared caller credentials
// remain distinct from local runtime state while still registering on the
// gate's ProtectCredentialFiles refusal set and childenv.WithholdFiles.
func ProtectedStateFiles(userRoot, sessionDBPath string) []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	addDB := func(db string) {
		db = strings.TrimSpace(db)
		if db == "" {
			return
		}
		add(db)
		add(db + "-wal")
		add(db + "-shm")
	}
	if root := strings.TrimSpace(userRoot); root != "" {
		addDB(filepath.Join(root, "sessions.db"))
		add(filepath.Join(root, TrustStoreFileName))
	}
	if envTrust := strings.TrimSpace(os.Getenv("CORE_AGENT_TRUST_FILE")); envTrust != "" {
		add(envTrust)
	}
	if sessionDBPath != "" {
		addDB(sessionDBPath)
	}
	return out
}

// expandKeepUnset expands $VAR / ${VAR} from the environment, keeping a
// reference to an unset variable literal — the rule
// compose.BuildAttachOptions applies to attach paths.
func expandKeepUnset(s string) string {
	return os.Expand(s, func(name string) string {
		if v, ok := os.LookupEnv(name); ok {
			return v
		}
		return "${" + name + "}"
	})
}
