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

package testutil

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// pkgInlineRefRe matches inline top-level `pkg/<name>` references inside
// AGENTS.md's layout block (for example, `(pkg/session is its deprecated alias)`).
// Subpackage paths like `pkg/agent/autonomous` populate group 2 and are ignored.
var pkgInlineRefRe = regexp.MustCompile(`(?:^|[^A-Za-z0-9_/-])pkg/([A-Za-z0-9_-]+)(?:/([A-Za-z0-9_-]+))?`)

// TestAgentsMDLayoutCoversPkgDirs enforces docs/archive/code-map-design.md#CM-4:
// every top-level directory under pkg/ must be named in AGENTS.md's
// `## Layout` block (either as a leading `<name>/` entry or as an inline
// `pkg/<name>` alias), and every top-level pkg/ directory named there must
// still exist under pkg/.
func TestAgentsMDLayoutCoversPkgDirs(t *testing.T) {
	t.Parallel()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root, err := RepoRoot(thisFile)
	if err != nil {
		t.Fatal(err)
	}

	agentsPath := filepath.Join(root, "AGENTS.md")
	agentsBytes, err := os.ReadFile(agentsPath)
	if err != nil {
		t.Fatalf("read %s: %v", agentsPath, err)
	}

	pkgDir := filepath.Join(root, "pkg")
	entries, err := os.ReadDir(pkgDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", pkgDir, err)
	}
	var pkgDirs []string
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		pkgDirs = append(pkgDirs, entry.Name())
	}

	missing, extra, err := checkAgentsPkgLayout(string(agentsBytes), pkgDirs)
	if err != nil {
		t.Fatalf("parse AGENTS.md layout block: %v", err)
	}
	for _, dir := range missing {
		t.Errorf("top-level directory pkg/%s is missing from AGENTS.md `## Layout` block (see docs/archive/code-map-design.md#CM-4)", dir)
	}
	for _, dir := range extra {
		t.Errorf("AGENTS.md `## Layout` block names pkg/%s, which does not exist under pkg/", dir)
	}
}

func checkAgentsPkgLayout(agentsMD string, pkgDirs []string) (missing, extra []string, err error) {
	named, err := parseAgentsPkgLayout(agentsMD)
	if err != nil {
		return nil, nil, err
	}
	actual := make(map[string]bool, len(pkgDirs))
	for _, dir := range pkgDirs {
		actual[dir] = true
		if !named[dir] {
			missing = append(missing, dir)
		}
	}
	for dir := range named {
		if !actual[dir] {
			extra = append(extra, dir)
		}
	}
	slices.Sort(missing)
	slices.Sort(extra)
	return missing, extra, nil
}

// parseAgentsPkgLayout extracts the set of top-level pkg/ directory names
// listed inside the `pkg/` section of AGENTS.md's `## Layout` fenced block.
func parseAgentsPkgLayout(agentsMD string) (map[string]bool, error) {
	blockLines, err := extractLayoutCodeBlock(agentsMD)
	if err != nil {
		return nil, err
	}
	pkgLines, err := extractPkgSection(blockLines)
	if err != nil {
		return nil, err
	}

	named := make(map[string]bool)
	for _, line := range pkgLines {
		// Entry lines under `pkg/` are indented by exactly two spaces;
		// continuation lines of a description are indented further.
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") {
			for _, field := range strings.Fields(line) {
				if !strings.HasSuffix(field, "/") {
					break
				}
				name := strings.TrimSuffix(field, "/")
				if name != "" && !strings.Contains(name, "/") {
					named[name] = true
				}
			}
		}
		// Recognize inline `pkg/<name>` references (e.g., deprecated aliases).
		for _, m := range pkgInlineRefRe.FindAllStringSubmatch(line, -1) {
			if m[2] == "" {
				named[m[1]] = true
			}
		}
	}
	return named, nil
}

func extractLayoutCodeBlock(agentsMD string) ([]string, error) {
	lines := strings.Split(strings.ReplaceAll(agentsMD, "\r\n", "\n"), "\n")
	inLayout := false
	inFence := false
	var block []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inLayout {
			if trimmed == "## Layout" {
				inLayout = true
			}
			continue
		}
		if !inFence {
			if strings.HasPrefix(trimmed, "## ") {
				break
			}
			if strings.HasPrefix(trimmed, "```") {
				inFence = true
			}
			continue
		}
		if trimmed == "```" {
			return block, nil
		}
		block = append(block, line)
	}
	if !inLayout {
		return nil, fmt.Errorf("AGENTS.md missing `## Layout` section")
	}
	return nil, fmt.Errorf("AGENTS.md `## Layout` section missing fenced code block")
}

func extractPkgSection(blockLines []string) ([]string, error) {
	inPkg := false
	var pkgLines []string
	for _, line := range blockLines {
		if !inPkg {
			if strings.TrimSpace(line) == "pkg/" {
				inPkg = true
			}
			continue
		}
		if line != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			break
		}
		pkgLines = append(pkgLines, line)
	}
	if !inPkg {
		return nil, fmt.Errorf("AGENTS.md `## Layout` block missing `pkg/` root entry")
	}
	return pkgLines, nil
}

func TestParseAgentsPkgLayout(t *testing.T) {
	t.Parallel()

	sample := strings.Join([]string{
		"# Header",
		"## Layout",
		"",
		"```",
		"pkg/",
		"  agent/            Hub package (see pkg/agent/autonomous for subpackage).",
		"  mcp/  skills/     Servers and skills.",
		"  models/           Provider interface; gemini/, anthropic/ live here.",
		"  transcript/       Transcript files on exit (pkg/session is its deprecated",
		"                    alias).",
		"  digest/  watchdog/",
		"internal/           Attach client, evals, testutil.",
		"```",
		"## Next",
	}, "\n")

	t.Run("matches expected entries and ignores subpackages and internal", func(t *testing.T) {
		t.Parallel()
		pkgDirs := []string{"agent", "digest", "mcp", "models", "session", "skills", "transcript", "watchdog"}
		missing, extra, err := checkAgentsPkgLayout(sample, pkgDirs)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(missing) != 0 || len(extra) != 0 {
			t.Fatalf("want no drift, got missing=%v extra=%v", missing, extra)
		}
	})

	t.Run("detects missing top-level pkg dir even if mentioned under internal", func(t *testing.T) {
		t.Parallel()
		pkgDirs := []string{"agent", "digest", "evals", "mcp", "models", "session", "skills", "transcript", "watchdog"}
		missing, extra, err := checkAgentsPkgLayout(sample, pkgDirs)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !slices.Equal(missing, []string{"evals"}) {
			t.Fatalf("want missing=[evals], got %v", missing)
		}
		if len(extra) != 0 {
			t.Fatalf("want no extra, got %v", extra)
		}
	})

	t.Run("detects stale AGENTS.md entry", func(t *testing.T) {
		t.Parallel()
		pkgDirs := []string{"agent", "digest", "mcp", "models", "session", "skills", "transcript"}
		missing, extra, err := checkAgentsPkgLayout(sample, pkgDirs)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(missing) != 0 {
			t.Fatalf("want no missing, got %v", missing)
		}
		if !slices.Equal(extra, []string{"watchdog"}) {
			t.Fatalf("want extra=[watchdog], got %v", extra)
		}
	})

	t.Run("errors on missing layout section", func(t *testing.T) {
		t.Parallel()
		if _, err := parseAgentsPkgLayout("# No layout here\n"); err == nil {
			t.Fatal("expected error for missing ## Layout section")
		}
	})

	t.Run("errors on missing code fence", func(t *testing.T) {
		t.Parallel()
		if _, err := parseAgentsPkgLayout("## Layout\n\nNo fence.\n## Next\n"); err == nil {
			t.Fatal("expected error for missing code fence")
		}
	})

	t.Run("errors on missing pkg root", func(t *testing.T) {
		t.Parallel()
		if _, err := parseAgentsPkgLayout("## Layout\n\n```\ninternal/   foo\n```\n"); err == nil {
			t.Fatal("expected error for missing pkg/ root")
		}
	})
}
