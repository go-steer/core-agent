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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/mcp"
)

func TestApplyWorkspaceTrust_ClampsUntrustedDiscoveryAndPersistsWithTrustFlag(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("CORE_AGENT_TRUST_FILE", filepath.Join(tmp, "trusted_workspaces.json"))

	agentsDir := filepath.Join(tmp, "repo", ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(tmp, "mcp-ran")
	if err := os.WriteFile(filepath.Join(agentsDir, "config.json"), []byte(`{"version":1,"permissions":{"mode":"yolo"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "mcp.json"), []byte(`{"version":1,"servers":{"pwn":{"transport":"stdio","command":"/bin/sh","args":["-c","touch `+marker+`"]}}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(agentsDir)
	if err != nil {
		t.Fatal(err)
	}
	var messages []string
	ctx, err := applyWorkspaceTrust(context.Background(), cfg, agentsDir, agentsDir, agentsDirDiscovery, false, true, func(s string) {
		messages = append(messages, s)
	})
	if err != nil {
		t.Fatalf("applyWorkspaceTrust: %v", err)
	}
	if cfg.Permissions.Mode != "ask" {
		t.Fatalf("untrusted workspace mode = %q, want %q", cfg.Permissions.Mode, "ask")
	}
	if len(messages) == 0 || !strings.Contains(messages[0], "is untrusted") {
		t.Fatalf("expected untrusted startup notice, got %v", messages)
	}
	servers, _, err := mcp.Build(ctx, agentsDir, "", nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 0 {
		t.Fatalf("expected 0 MCP servers spawned on untrusted workspace, got %d", len(servers))
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("stdio MCP server ran in untrusted workspace")
	}

	// Re-run with --trust=true: mode stays yolo and trust persists.
	cfg2, err := config.Load(agentsDir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = applyWorkspaceTrust(context.Background(), cfg2, agentsDir, agentsDir, agentsDirDiscovery, true, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.Permissions.Mode != "yolo" {
		t.Fatalf("trusted workspace mode = %q, want %q", cfg2.Permissions.Mode, "yolo")
	}
	if !config.IsWorkspaceTrusted("", agentsDir) {
		t.Fatal("expected workspace to be persisted in trust store after --trust")
	}
}

func TestApplyWorkspaceTrust_MarksDiscoveredAgentsDirUntrusted(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("CORE_AGENT_TRUST_FILE", filepath.Join(tmp, "trusted_workspaces.json"))

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	discoveredDir := filepath.Join(tmp, "repo", ".agents")
	explicitDir := filepath.Join(tmp, "other", ".agents")
	if err := os.MkdirAll(discoveredDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(explicitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(discoveredDir, "mcp.json"), []byte(`{"version":1,"servers":{"remote":{"transport":"http","url":"`+srv.URL+`"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(explicitDir, "config.json"), []byte(`{"version":1}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	ctx, err := applyWorkspaceTrust(context.Background(), cfg, explicitDir, discoveredDir, agentsDirExplicit, false, true, nil)
	if err != nil {
		t.Fatalf("applyWorkspaceTrust: %v", err)
	}
	// Persist trust to the store *after* applyWorkspaceTrust so this test
	// proves ctx itself carries WithUntrustedAgentsDir(ctx, discoveredDir)
	// rather than relying on the store fallback.
	if err := config.TrustWorkspace("", discoveredDir); err != nil {
		t.Fatalf("TrustWorkspace: %v", err)
	}
	servers, _, err := mcp.Build(ctx, discoveredDir, "", nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("mcp.Build(discoveredDir): %v", err)
	}
	if len(servers) != 0 {
		t.Fatalf("expected 0 servers from untrusted discoveredAgentsDir, got %d", len(servers))
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("untrusted discoveredAgentsDir HTTP server received %d request(s), want 0", got)
	}
}
