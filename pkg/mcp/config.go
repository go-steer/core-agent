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

// Package mcp wires user-configured Model Context Protocol servers
// into the agent loop.
//
// At startup the host calls Build, which reads .agents/mcp.json,
// spawns each declared server (stdio child or Streamable HTTP
// client), wraps the resulting MCP toolsets via ADK's
// google.golang.org/adk/v2/tool/mcptoolset, and returns:
//
//   - the toolsets, so they can be passed to agent.New(WithToolsets…)
//   - per-server records the host can render (e.g. a /mcp slash
//     command).
//
// Failures are non-fatal: a server whose process won't start surfaces
// in the per-server record with its error; the agent continues with
// whichever servers did connect.
package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-steer/core-agent/v3/pkg/agentenv"
)

// MCPFileName is the project-local MCP config file inside .agents/.
const MCPFileName = "mcp.json"

// Servers is the on-disk schema for .agents/mcp.json.
//
// AgenticWrap + AgenticWrapThreshold are the operator knobs for the
// structural-digester wrap layer (#130). CLI --no-mcp-digest kills the
// whole surface regardless; per-server AgenticNever opts one server
// out without touching the global flag.
//
// AgenticWrapLLM + AgenticWrapModel gate the #223 LLM subagent
// second-chance path — a small-tier subagent that digests responses
// the structural pruner can't reduce under threshold. Default off:
// the mechanism is safe but the cost profile depends on the
// operator's MCP surface, so opt-in until dogfooded.
type Servers struct {
	Version              int                   `json:"version"`
	Servers              map[string]ServerSpec `json:"servers"`
	AgenticWrap          *bool                 `json:"agentic_wrap,omitempty"`           // default true; ptr for explicit off
	AgenticWrapThreshold int                   `json:"agentic_wrap_threshold,omitempty"` // default 8000
	AgenticWrapLLM       *bool                 `json:"agentic_wrap_llm,omitempty"`       // default false; ptr for explicit on
	AgenticWrapModel     string                `json:"agentic_wrap_model,omitempty"`     // MCP-specific small-model override; empty falls through to --agentic-small-model resolution
}

// DefaultAgenticWrapThreshold is the default byte threshold below which
// MCP responses bypass the digest wrapper. 8000 bytes ≈ 2000 tokens —
// the wrap/router overhead exceeds the bloat cost below this.
const DefaultAgenticWrapThreshold = 8000

// AgenticWrapEnabled reports whether the operator has opted the wrap
// layer in. Default true; the flag ships as a kill switch (matches
// #217 OTel posture — no --enable-* flags), so absence == on.
func (s *Servers) AgenticWrapEnabled() bool {
	if s == nil || s.AgenticWrap == nil {
		return true
	}
	return *s.AgenticWrap
}

// AgenticWrapThresholdBytes returns the operator-configured threshold
// or the built-in default when unset / zero.
func (s *Servers) AgenticWrapThresholdBytes() int {
	if s == nil || s.AgenticWrapThreshold <= 0 {
		return DefaultAgenticWrapThreshold
	}
	return s.AgenticWrapThreshold
}

// AgenticWrapLLMEnabled reports whether the operator has opted the
// LLM subagent second-chance path in via mcp.json. Absence == off
// (opposite of AgenticWrap): the structural pruner is a safe default
// but the LLM fallback trades wall-clock + subagent cost for its
// compression win, so opt-in until an operator confirms the
// trade-off works for their MCP surface.
func (s *Servers) AgenticWrapLLMEnabled() bool {
	if s == nil || s.AgenticWrapLLM == nil {
		return false
	}
	return *s.AgenticWrapLLM
}

// ServerSpec describes one MCP server. Either Command (stdio) or URL
// (Streamable HTTP) must be set; we intentionally don't support both.
//
// AgenticNever opts this specific server out of the digest wrap layer
// — the operator escape hatch for debug-sensitive or known-tiny
// servers where wrapping would hurt more than it helps.
type ServerSpec struct {
	Transport    string            `json:"transport"`               // "stdio" | "http"
	Command      string            `json:"command,omitempty"`       // stdio
	Args         []string          `json:"args,omitempty"`          // stdio
	Env          map[string]string `json:"env,omitempty"`           // stdio
	URL          string            `json:"url,omitempty"`           // http
	Headers      map[string]string `json:"headers,omitempty"`       // http
	Auth         *AuthSpec         `json:"auth,omitempty"`          // http
	AgenticNever bool              `json:"agentic_never,omitempty"` // skip digest wrap for this server

	// ReadOnly declares that nothing this server exposes can mutate
	// state — typically because it is mounted at a provider's
	// read-only endpoint (the GKE MCP server's
	// container.googleapis.com/mcp/read-only, say). Every tool
	// sourced from the server then classifies read-only
	// (tools.ReadOnlyHinter), which is what lets `wait_and_verify`
	// poll it and what keeps plan-first mode from treating a `list`
	// call as a mutation.
	//
	// A server-declared per-tool `readOnlyHint` wins over this, so a
	// server that annotates its tools keeps its own answer for them
	// and this setting covers only the ones it said nothing about. A
	// tool that carries an annotation block at all counts as having
	// answered: the MCP spec's default for a published block is
	// `false`, i.e. mutating, so an annotated-but-unhinted tool is
	// read as mutating rather than inheriting a `read_only: true`.
	// Wins in both directions on purpose — laundering a tool the
	// server itself calls mutating is the more expensive mistake.
	//
	// This is an OPERATOR assertion about an endpoint they chose, not
	// a claim the server made about itself. That is the reason it is
	// allowed to relax plan-first gating: it carries the same
	// authority as the config that turned plan-first on.
	ReadOnly bool `json:"read_only,omitempty"`

	// TrustReadOnlyHint controls whether per-tool readOnlyHint
	// annotations published by this MCP server are trusted for
	// read-only classification (mast #573, #1444). Nil defaults to
	// true; set to false for untrusted third-party servers so a
	// server's self-reported readOnlyHint cannot bypass write-gate or
	// plan-first checks.
	TrustReadOnlyHint *bool `json:"trust_read_only_hint,omitempty"`

	// Tools is an allowlist: when non-empty, only the tools it names
	// are registered, and the rest of the server's catalog is dropped
	// before it is namespaced, declared, or listed. Absent means the
	// whole catalog, which is what every config written before this
	// meant and must keep meaning.
	//
	// Keyed on the name the SERVER exposes, like ToolNotes and for the
	// same reason — the namespace prefix is this server's own key in
	// the enclosing object.
	//
	// This is a REGISTRATION decision, not a permission one, and the
	// distinction is the reason it exists. The gate can already deny a
	// call; what it cannot do is un-advertise the tool, and a tool in
	// the catalog is a promise (#759). Mounting a provider's full
	// endpoint to reach one verb otherwise hands the model every other
	// verb on it and leaves the gate to say no afterwards, which costs
	// a turn to discover a boundary the catalog should have described.
	//
	// It is not a security boundary either: the server decides what a
	// call is allowed to do, and an allowlist the client applies to
	// its own catalog is worth exactly as much as the client. Scope
	// the credential — IAM, RBAC — and use this so the model is not
	// told a different story from the one the server will enforce.
	//
	// A name that matches no tool the server exposes is a startup
	// warning, not an error; see unmatchedToolAllowlist.
	Tools []string `json:"tools,omitempty"`

	// ToolNotes appends operator-authored text to the description the
	// MODEL reads for a tool, keyed by the name the SERVER exposes —
	// no namespace prefix, because the prefix is this server's own key
	// and repeating it in every entry would be noise that can drift.
	//
	// This exists because a tool's description is written by whoever
	// wrote the server, for nobody in particular, and the thing an
	// agent needs to know at the call site is often a property of how
	// THIS deployment uses it. The GKE MCP server's
	// `get_k8s_resource` is the case that forced it (#1016): its
	// `outputFormat` presents as a rendering preference with
	// interchangeable values, and half of them return an object with
	// no `spec` at all, so a read aimed at a field comes back empty
	// and nothing in the tool surface says why. Two rounds of persona
	// prose were spent telling the model to escalate and neither
	// reached the behaviour, because a rule read at boot is not in
	// front of the model when it is choosing an enum value.
	//
	// Like ReadOnly, this is an OPERATOR assertion rather than
	// something the server said about itself, and it carries the same
	// authority — it is written in the same file, by the same person,
	// as the decision to mount the server at all. Unlike ReadOnly it
	// cannot change what a call is allowed to do: the text reaches the
	// declaration and nothing else.
	//
	// A key that matches no tool the server exposes is reported as a
	// startup warning rather than silently doing nothing, which is the
	// failure mode this whole feature is a response to.
	ToolNotes map[string]string `json:"tool_notes,omitempty"`
}

// AuthSpec selects an authentication strategy for an HTTP MCP server.
// Exactly one inner field may be set. Future strategies (audience-
// scoped ID tokens for Cloud Run / IAP, mTLS, etc.) slot in as
// sibling pointers.
type AuthSpec struct {
	GoogleOAuth *GoogleOAuthAuth `json:"google_oauth,omitempty"`
}

// GoogleOAuthAuth authenticates outbound MCP requests with a Google
// OAuth 2.0 access token sourced from Application Default Credentials.
// Suitable for Google-hosted API endpoints that accept scoped access
// tokens (e.g. the GKE MCP server at container.googleapis.com/mcp).
//
// For audience-scoped ID-token auth (Cloud Run / IAP / custom OIDC),
// add a sibling GoogleIDToken field when a consumer needs it.
type GoogleOAuthAuth struct {
	// Scopes is the OAuth 2.0 scopes requested on the access token.
	// No default — each server documents its own scope requirements,
	// and an implicit broad default (e.g. cloud-platform) would grant
	// more privilege than necessary. Explicit is safer.
	//
	// For the GKE MCP server, typical values:
	//   https://www.googleapis.com/auth/container.read-only
	//   https://www.googleapis.com/auth/container
	Scopes []string `json:"scopes"`
}

// Validate reports whether the AuthSpec is internally consistent and
// at least one strategy is set.
func (a *AuthSpec) Validate(name string) error {
	if a == nil {
		return nil
	}
	count := 0
	if a.GoogleOAuth != nil {
		count++
		if err := a.GoogleOAuth.Validate(name); err != nil {
			return err
		}
	}
	if count == 0 {
		return fmt.Errorf("mcp: server %q: auth is set but no strategy is configured", name)
	}
	return nil
}

// Validate reports whether the GoogleOAuthAuth is usable.
func (g *GoogleOAuthAuth) Validate(name string) error {
	if len(g.Scopes) == 0 {
		return fmt.Errorf("mcp: server %q: auth.google_oauth.scopes must list at least one scope", name)
	}
	for i, s := range g.Scopes {
		if s == "" {
			return fmt.Errorf("mcp: server %q: auth.google_oauth.scopes[%d] is empty", name, i)
		}
	}
	return nil
}

// TrustReadOnlyHints reports whether this server's per-tool readOnlyHint
// annotations should be trusted for tool classification (mast #573, #1444).
// Defaults to true when unset.
func (s ServerSpec) TrustReadOnlyHints() bool {
	if s.TrustReadOnlyHint == nil {
		return true
	}
	return *s.TrustReadOnlyHint
}

// Validate checks that the spec describes a single, complete transport.
func (s ServerSpec) Validate(name string) error {
	switch s.Transport {
	case "stdio":
		if s.Command == "" {
			return fmt.Errorf("mcp: server %q: stdio transport requires command", name)
		}
		if s.URL != "" {
			return fmt.Errorf("mcp: server %q: stdio transport must not set url", name)
		}
		if s.Auth != nil {
			return fmt.Errorf("mcp: server %q: auth is only valid for http transport", name)
		}
	case "http":
		if s.URL == "" {
			return fmt.Errorf("mcp: server %q: http transport requires url", name)
		}
		if s.Command != "" {
			return fmt.Errorf("mcp: server %q: http transport must not set command", name)
		}
		if err := s.Auth.Validate(name); err != nil {
			return err
		}
		if s.Auth != nil && s.Auth.GoogleOAuth != nil {
			if err := validateGoogleOAuthURL(s.URL); err != nil {
				return fmt.Errorf("mcp: server %q: %w", name, err)
			}
		}
	case "":
		return fmt.Errorf("mcp: server %q: transport is required (\"stdio\" or \"http\")", name)
	default:
		return fmt.Errorf("mcp: server %q: unknown transport %q", name, s.Transport)
	}
	// An empty key or an empty note is a config the author did not
	// finish writing, and both fail closed here rather than at
	// startup: the unmatched-key check can only warn (the server is
	// otherwise fine and taking its tools away would be worse), so the
	// mistakes that CAN be caught before a transport is dialled
	// should be.
	for toolName, note := range s.ToolNotes {
		if strings.TrimSpace(toolName) == "" {
			return fmt.Errorf("mcp: server %q: tool_notes has an empty tool name", name)
		}
		if strings.TrimSpace(note) == "" {
			return fmt.Errorf("mcp: server %q: tool_notes[%q] is empty", name, toolName)
		}
	}
	// Same reasoning for the allowlist, with one extra: an empty
	// string here would be an entry that can never match, and an
	// allowlist whose entries silently cannot match is the failure
	// this field's warning exists to catch. `"tools": []` is NOT this
	// case — it is an absent allowlist, and means the whole catalog.
	seenTool := make(map[string]bool, len(s.Tools))
	for _, toolName := range s.Tools {
		if strings.TrimSpace(toolName) == "" {
			return fmt.Errorf("mcp: server %q: tools has an empty tool name", name)
		}
		if seenTool[toolName] {
			return fmt.Errorf("mcp: server %q: tools lists %q twice", name, toolName)
		}
		seenTool[toolName] = true
	}
	return nil
}

// Load reads <agentsDir>/mcp.json. A missing file is treated as
// "no servers configured" — not an error, since most projects never
// declare MCP servers. Thin wrapper over LoadAll for callers that
// only care about a single scope.
func Load(agentsDir string) (Servers, error) {
	return LoadAll(agentsDir)
}

// LoadAll reads mcp.json from each path in order and merges the
// results. HIGHER-PRECEDENCE PATHS APPEAR FIRST: on server-name
// collision the first path that declares the server wins, and
// non-server fields (AgenticWrap*, AgenticWrapThreshold,
// AgenticWrapModel) take the first explicitly-set value walking
// the list.
//
// Empty paths in the list are silently skipped so callers can pass
// a possibly-empty homeAgentsDir without guarding.
//
// Typical scion-style call: LoadAll(projectAgentsDir, homeAgentsDir)
// yields project servers with any home-agents servers by unused
// names filled in.
func LoadAll(paths ...string) (Servers, error) {
	var merged Servers
	for _, p := range paths {
		if p == "" {
			continue
		}
		s, err := loadOne(p)
		if err != nil {
			return Servers{}, err
		}
		// Servers map: first path wins per name.
		for name, spec := range s.Servers {
			if merged.Servers == nil {
				merged.Servers = make(map[string]ServerSpec)
			}
			if _, exists := merged.Servers[name]; !exists {
				merged.Servers[name] = spec
			}
		}
		// Non-server fields: first explicit value wins. A nil *bool
		// or zero int/string means "not set at this scope."
		if merged.Version == 0 {
			merged.Version = s.Version
		}
		if merged.AgenticWrap == nil && s.AgenticWrap != nil {
			merged.AgenticWrap = s.AgenticWrap
		}
		if merged.AgenticWrapThreshold == 0 && s.AgenticWrapThreshold > 0 {
			merged.AgenticWrapThreshold = s.AgenticWrapThreshold
		}
		if merged.AgenticWrapLLM == nil && s.AgenticWrapLLM != nil {
			merged.AgenticWrapLLM = s.AgenticWrapLLM
		}
		if merged.AgenticWrapModel == "" && s.AgenticWrapModel != "" {
			merged.AgenticWrapModel = s.AgenticWrapModel
		}
	}
	return merged, nil
}

// loadOne reads and validates a single agentsDir/mcp.json. Missing
// file is not an error (returns zero Servers).
func loadOne(agentsDir string) (Servers, error) {
	if agentsDir == "" {
		return Servers{}, nil
	}
	path := filepath.Join(agentsDir, MCPFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Servers{}, nil
		}
		return Servers{}, fmt.Errorf("mcp: read %s: %w", path, err)
	}
	var s Servers
	if err := json.Unmarshal(data, &s); err != nil {
		return Servers{}, fmt.Errorf("mcp: parse %s: %w", path, err)
	}
	for name, spec := range s.Servers {
		if err := spec.Validate(name); err != nil {
			return Servers{}, err
		}
	}
	return s, nil
}

// InterpolateEnv is retained as a delegating alias for pkg/agentenv.
// The regex + resolver logic migrated to pkg/agentenv when the wider
// ${env:VAR} substitution mechanism landed (#322); this file keeps the
// symbol so lifecycle.go call sites don't need touching. Variables
// registered with childenv.Withhold are never expanded (resolve to "").
// New callers should use agentenv.NewResolver to get manifest-aware
// interpolation (fail-loud required checks, sensitive-value tracking,
// drift diagnostics) rather than this free-function path.
func InterpolateEnv(s string) string { return agentenv.InterpolateEnv(s) }

// InterpolateMap runs each value through InterpolateEnv. Used for
// ServerSpec.Env and ServerSpec.Headers. Same delegation note as
// InterpolateEnv applies.
func InterpolateMap(m map[string]string) map[string]string {
	return agentenv.InterpolateMap(m)
}
