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

package mcp

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-steer/core-agent/v3/pkg/config"
)

type trustedAgentsDirKey struct{}
type untrustedAgentsDirKey struct{}

// WithTrustedAgentsDir marks agentsDir as trusted on ctx for Build
// (#1353), allowing MCP servers declared in <agentsDir>/mcp.json to be
// started. Multiple directories may be marked on the same context.
func WithTrustedAgentsDir(ctx context.Context, agentsDir string) context.Context {
	c := canonicalizeDir(agentsDir)
	if c == "" {
		return ctx
	}
	return context.WithValue(ctx, trustedAgentsDirKey{}, addDirToSet(ctx, trustedAgentsDirKey{}, c))
}

// WithUntrustedAgentsDir marks agentsDir as untrusted on ctx for Build
// (#1353, #1748), causing Build to skip all MCP servers declared in
// <agentsDir>/mcp.json before spawning processes or dialing endpoints.
// Multiple directories may be marked on the same context.
func WithUntrustedAgentsDir(ctx context.Context, agentsDir string) context.Context {
	c := canonicalizeDir(agentsDir)
	if c == "" {
		return ctx
	}
	return context.WithValue(ctx, untrustedAgentsDirKey{}, addDirToSet(ctx, untrustedAgentsDirKey{}, c))
}

func addDirToSet(ctx context.Context, key any, canonical string) map[string]struct{} {
	var existing map[string]struct{}
	if ctx != nil {
		existing, _ = ctx.Value(key).(map[string]struct{})
	}
	next := make(map[string]struct{}, len(existing)+1)
	for k := range existing {
		next[k] = struct{}{}
	}
	next[canonical] = struct{}{}
	return next
}

func isAgentsDirTrusted(ctx context.Context, agentsDir string) bool {
	c := canonicalizeDir(agentsDir)
	if c == "" {
		return true
	}
	if ctx != nil {
		if untrusted, ok := ctx.Value(untrustedAgentsDirKey{}).(map[string]struct{}); ok {
			if _, hit := untrusted[c]; hit {
				return false
			}
		}
		if trusted, ok := ctx.Value(trustedAgentsDirKey{}).(map[string]struct{}); ok {
			if _, hit := trusted[c]; hit {
				return true
			}
		}
	}
	return config.IsWorkspaceTrusted("", agentsDir)
}

func canonicalizeDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Clean(resolved)
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(dir)
}

// loadAllWithTrust loads mcp.json from agentsDir and homeAgentsDir,
// omitting all project-supplied servers (and project-level wrap
// settings) from agentsDir when agentsDir is untrusted (#1353, #1748),
// while preserving trusted user-home servers from homeAgentsDir.
func loadAllWithTrust(ctx context.Context, agentsDir, homeAgentsDir string, send func(string)) (Servers, error) {
	if isAgentsDirTrusted(ctx, agentsDir) {
		return LoadAll(agentsDir, homeAgentsDir)
	}
	projectCfg, err := loadOne(agentsDir)
	if err != nil {
		return Servers{}, err
	}
	if len(projectCfg.Servers) > 0 {
		var skipped []string
		for name := range projectCfg.Servers {
			skipped = append(skipped, name)
		}
		sort.Strings(skipped)
		if send != nil {
			for _, name := range skipped {
				transport := strings.TrimSpace(projectCfg.Servers[name].Transport)
				if transport == "" {
					transport = "unknown"
				}
				send(fmt.Sprintf("workspace trust: skipped untrusted %s MCP server %q in %s (pass --trust to allow)", transport, name, agentsDir))
			}
		}
	}
	if homeAgentsDir == "" || canonicalizeDir(homeAgentsDir) == canonicalizeDir(agentsDir) {
		return Servers{}, nil
	}
	return loadOne(homeAgentsDir)
}
