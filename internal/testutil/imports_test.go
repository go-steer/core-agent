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
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

type listedPackage struct {
	ImportPath string   `json:"ImportPath"`
	Imports    []string `json:"Imports"`
	Deps       []string `json:"Deps"`
}

type importScope int

const (
	scopeDirect importScope = iota
	scopeTransitive
)

func (s importScope) String() string {
	switch s {
	case scopeDirect:
		return "direct"
	case scopeTransitive:
		return "transitive"
	default:
		return fmt.Sprintf("unknown(%d)", int(s))
	}
}

type importRule struct {
	name         string
	fromPkg      string
	forbidPrefix string
	scope        importScope
	source       string
}

type edgeCategory string

const (
	edgePkgToInternal         edgeCategory = "pkg-to-internal"
	edgePromisedToUnsupported edgeCategory = "promised-to-unsupported"
)

type crossBoundaryEdge struct {
	category edgeCategory
	from     string
	to       string
}

func (e crossBoundaryEdge) String() string {
	return fmt.Sprintf("%s %s -> %s", e.category, e.from, e.to)
}

// TestImportRules enforces the six written architectural import rules
// cataloged in docs/code-map-design.md#CM-5. Each rule declares whether it
// inspects direct imports or transitive dependencies and cites its source
// document or code comment on failure.
func TestImportRules(t *testing.T) {
	t.Parallel()
	root := mustRepoRoot(t)
	pkgs := loadModulePackages(t, root)

	rules := []importRule{
		{
			name:         "permissions must not directly import ADK",
			fromPkg:      "pkg/permissions",
			forbidPrefix: "google.golang.org/adk/v2",
			scope:        scopeDirect,
			source:       "docs/DESIGN.md (Package layout + dependency rules; transitive breach via pkg/config tracked in #1689)",
		},
		{
			name:         "mcp must not import skills",
			fromPkg:      "pkg/mcp",
			forbidPrefix: modulePath + "/pkg/skills",
			scope:        scopeTransitive,
			source:       "docs/DESIGN.md (Package layout + dependency rules)",
		},
		{
			name:         "skills must not import mcp",
			fromPkg:      "pkg/skills",
			forbidPrefix: modulePath + "/pkg/mcp",
			scope:        scopeTransitive,
			source:       "docs/DESIGN.md (Package layout + dependency rules)",
		},
		{
			name:         "permissions must not import models",
			fromPkg:      "pkg/permissions",
			forbidPrefix: modulePath + "/pkg/models",
			scope:        scopeTransitive,
			source:       "pkg/permissions/auto.go (Approver doc comment) and docs/archive/auto-mode-design.md",
		},
		{
			name:         "attach must not import usage",
			fromPkg:      "pkg/attach",
			forbidPrefix: modulePath + "/pkg/usage",
			scope:        scopeTransitive,
			source:       "pkg/attach/metrics.go (AttrMetricSessionID doc comment)",
		},
		{
			name:         "memory stays a leaf with zero intra-module imports",
			fromPkg:      "pkg/memory",
			forbidPrefix: modulePath,
			scope:        scopeTransitive,
			source:       "pkg/memory/memtools/memtools.go (package comment)",
		},
		{
			name:         "digest must not import agent",
			fromPkg:      "pkg/digest",
			forbidPrefix: modulePath + "/pkg/agent",
			scope:        scopeTransitive,
			source:       "pkg/digest/digest.go (package comment)",
		},
	}

	for _, rule := range rules {
		t.Run(rule.name, func(t *testing.T) {
			t.Parallel()
			violations, err := checkImportRule(pkgs, rule)
			if err != nil {
				t.Fatalf("rule %q setup error: %v", rule.name, err)
			}
			if len(violations) > 0 {
				t.Errorf(
					"%s has forbidden %s import(s) matching %q: %s\nrule source: %s",
					rule.fromPkg,
					rule.scope,
					rule.forbidPrefix,
					strings.Join(violations, ", "),
					rule.source,
				)
			}
		})
	}
}

// TestCrossBoundaryEdgeRatchet enforces docs/code-map-design.md#CM-6:
// every pkg/ -> top-level internal/ import (excluding intra-subtree
// pkg/.../internal/... packages) and every promised -> unsupported import
// (classified by dev/api-surface.txt) must be listed in
// dev/cross-boundary-edges.txt with a stated reason, and every listed edge
// must still exist so the allowlist ratchets down as edges are removed.
func TestCrossBoundaryEdgeRatchet(t *testing.T) {
	t.Parallel()
	root := mustRepoRoot(t)
	pkgs := loadModulePackages(t, root)

	surface, err := parseAPISurfaceFile(filepath.Join(root, "dev", "api-surface.txt"))
	if err != nil {
		t.Fatalf("parse dev/api-surface.txt: %v", err)
	}
	allowed, err := parseCrossBoundaryAllowlistFile(filepath.Join(root, "dev", "cross-boundary-edges.txt"))
	if err != nil {
		t.Fatalf("parse dev/cross-boundary-edges.txt: %v", err)
	}

	actual := findCrossBoundaryEdges(pkgs, surface)
	unlisted, stale := diffCrossBoundaryEdges(actual, allowed)

	for _, e := range unlisted {
		t.Errorf(
			"unlisted cross-boundary edge %q: remove the import or add an entry with `# <reason>` to dev/cross-boundary-edges.txt (see docs/code-map-design.md#CM-6)",
			e,
		)
	}
	for _, e := range stale {
		t.Errorf(
			"stale cross-boundary edge %q in dev/cross-boundary-edges.txt no longer exists: delete the entry to tighten the ratchet",
			e,
		)
	}
}

func mustRepoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root, err := RepoRoot(thisFile)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func loadModulePackages(t *testing.T, root string) map[string]listedPackage {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("go", "list", "-json", "./...")
	cmd.Dir = root
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go list -json ./...: %v\nstderr:\n%s", err, stderr.String())
	}
	pkgs, err := decodeListedPackages(&stdout)
	if err != nil {
		t.Fatalf("decode go list output: %v\nstderr:\n%s", err, stderr.String())
	}
	if len(pkgs) == 0 {
		t.Fatal("go list -json ./... returned zero module packages")
	}
	return pkgs
}

func decodeListedPackages(r io.Reader) (map[string]listedPackage, error) {
	dec := json.NewDecoder(r)
	pkgs := make(map[string]listedPackage)
	prefix := modulePath + "/"
	for {
		var p listedPackage
		err := dec.Decode(&p)
		if err == io.EOF {
			return pkgs, nil
		}
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(p.ImportPath, prefix) {
			continue
		}
		rel := strings.TrimPrefix(p.ImportPath, prefix)
		pkgs[rel] = p
	}
}

func matchesImportPrefix(imp, prefix string) bool {
	return imp == prefix || strings.HasPrefix(imp, prefix+"/")
}

func checkImportRule(pkgs map[string]listedPackage, rule importRule) ([]string, error) {
	p, ok := pkgs[rule.fromPkg]
	if !ok {
		return nil, fmt.Errorf("package %q not found in go list output", rule.fromPkg)
	}
	var candidates []string
	switch rule.scope {
	case scopeDirect:
		candidates = p.Imports
	case scopeTransitive:
		candidates = p.Deps
	default:
		return nil, fmt.Errorf("unsupported import scope %v", rule.scope)
	}
	var violations []string
	for _, imp := range candidates {
		if matchesImportPrefix(imp, rule.forbidPrefix) {
			violations = append(violations, imp)
		}
	}
	slices.Sort(violations)
	return violations, nil
}

func parseAPISurfaceFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseAPISurface(f)
}

func parseAPISurface(r io.Reader) (map[string]string, error) {
	surface := make(map[string]string)
	scanner := bufio.NewScanner(r)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || (fields[0] != "promised" && fields[0] != "unsupported") {
			return nil, fmt.Errorf("line %d: want '<promised|unsupported> <pkg>', got %q", lineNo, line)
		}
		surface[fields[1]] = fields[0]
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return surface, nil
}

func parseCrossBoundaryAllowlistFile(path string) (map[crossBoundaryEdge]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseCrossBoundaryAllowlist(f)
}

func parseCrossBoundaryAllowlist(r io.Reader) (map[crossBoundaryEdge]string, error) {
	allowed := make(map[crossBoundaryEdge]string)
	scanner := bufio.NewScanner(r)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		raw := strings.TrimSpace(scanner.Text())
		if raw == "" || strings.HasPrefix(raw, "#") {
			continue
		}
		body, reason, hasComment := strings.Cut(raw, "#")
		reason = strings.TrimSpace(reason)
		if !hasComment || reason == "" {
			return nil, fmt.Errorf("line %d: missing required '# <reason>' comment in %q", lineNo, raw)
		}
		fields := strings.Fields(body)
		if len(fields) != 4 || fields[2] != "->" {
			return nil, fmt.Errorf("line %d: want '<category> <from> -> <to> # <reason>', got %q", lineNo, raw)
		}
		cat := edgeCategory(fields[0])
		if cat != edgePkgToInternal && cat != edgePromisedToUnsupported {
			return nil, fmt.Errorf("line %d: unknown category %q (want %q or %q)", lineNo, fields[0], edgePkgToInternal, edgePromisedToUnsupported)
		}
		edge := crossBoundaryEdge{category: cat, from: fields[1], to: fields[3]}
		if _, dup := allowed[edge]; dup {
			return nil, fmt.Errorf("line %d: duplicate entry %q", lineNo, edge)
		}
		allowed[edge] = reason
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return allowed, nil
}

func findCrossBoundaryEdges(pkgs map[string]listedPackage, surface map[string]string) map[crossBoundaryEdge]bool {
	edges := make(map[crossBoundaryEdge]bool)
	prefix := modulePath + "/"
	for fromRel, p := range pkgs {
		fromUnderPkg := strings.HasPrefix(fromRel, "pkg/")
		fromPromised := surface[fromRel] == "promised"
		if !fromUnderPkg && !fromPromised {
			continue
		}
		for _, imp := range p.Imports {
			if !strings.HasPrefix(imp, prefix) {
				continue
			}
			toRel := strings.TrimPrefix(imp, prefix)
			if fromUnderPkg && (toRel == "internal" || strings.HasPrefix(toRel, "internal/")) {
				edges[crossBoundaryEdge{category: edgePkgToInternal, from: fromRel, to: toRel}] = true
			}
			if fromPromised && surface[toRel] == "unsupported" {
				edges[crossBoundaryEdge{category: edgePromisedToUnsupported, from: fromRel, to: toRel}] = true
			}
		}
	}
	return edges
}

func diffCrossBoundaryEdges(actual map[crossBoundaryEdge]bool, allowed map[crossBoundaryEdge]string) (unlisted, stale []crossBoundaryEdge) {
	for e := range actual {
		if _, ok := allowed[e]; !ok {
			unlisted = append(unlisted, e)
		}
	}
	for e := range allowed {
		if !actual[e] {
			stale = append(stale, e)
		}
	}
	sortEdges := func(a, b crossBoundaryEdge) int {
		if a.category != b.category {
			return strings.Compare(string(a.category), string(b.category))
		}
		if a.from != b.from {
			return strings.Compare(a.from, b.from)
		}
		return strings.Compare(a.to, b.to)
	}
	slices.SortFunc(unlisted, sortEdges)
	slices.SortFunc(stale, sortEdges)
	return unlisted, stale
}

func TestCheckImportRuleLogic(t *testing.T) {
	t.Parallel()
	pkgs := map[string]listedPackage{
		"pkg/permissions": {
			ImportPath: modulePath + "/pkg/permissions",
			Imports:    []string{modulePath + "/pkg/config"},
			Deps:       []string{modulePath + "/pkg/config", "google.golang.org/adk/v2/model"},
		},
		"pkg/digest": {
			ImportPath: modulePath + "/pkg/digest",
			Imports:    []string{modulePath + "/pkg/agentenv"},
			Deps:       []string{modulePath + "/pkg/agentenv"},
		},
		"pkg/bad": {
			ImportPath: modulePath + "/pkg/bad",
			Imports:    []string{modulePath + "/pkg/agent/autonomous"},
			Deps:       []string{modulePath + "/pkg/agent/autonomous"},
		},
	}

	// Direct rule passes when forbidden package is only a transitive dep.
	v, err := checkImportRule(pkgs, importRule{
		fromPkg:      "pkg/permissions",
		forbidPrefix: "google.golang.org/adk/v2",
		scope:        scopeDirect,
	})
	if err != nil || len(v) != 0 {
		t.Fatalf("direct rule with transitive-only dep: got (%v, %v), want empty", v, err)
	}

	// Transitive rule catches the same dependency.
	v, err = checkImportRule(pkgs, importRule{
		fromPkg:      "pkg/permissions",
		forbidPrefix: "google.golang.org/adk/v2",
		scope:        scopeTransitive,
	})
	if err != nil || !slices.Equal(v, []string{"google.golang.org/adk/v2/model"}) {
		t.Fatalf("transitive rule: got (%v, %v), want [google.golang.org/adk/v2/model]", v, err)
	}

	// Prefix boundary: pkg/agentenv must NOT match pkg/agent.
	v, err = checkImportRule(pkgs, importRule{
		fromPkg:      "pkg/digest",
		forbidPrefix: modulePath + "/pkg/agent",
		scope:        scopeTransitive,
	})
	if err != nil || len(v) != 0 {
		t.Fatalf("prefix boundary false positive on pkg/agentenv: got (%v, %v), want empty", v, err)
	}

	// Subpackage match: pkg/agent/autonomous MUST match pkg/agent.
	v, err = checkImportRule(pkgs, importRule{
		fromPkg:      "pkg/bad",
		forbidPrefix: modulePath + "/pkg/agent",
		scope:        scopeDirect,
	})
	if err != nil || !slices.Equal(v, []string{modulePath + "/pkg/agent/autonomous"}) {
		t.Fatalf("subpackage match: got (%v, %v), want [%s/pkg/agent/autonomous]", v, err, modulePath)
	}

	// Missing package returns an error instead of vacuously passing.
	if _, err := checkImportRule(pkgs, importRule{fromPkg: "pkg/missing", forbidPrefix: modulePath, scope: scopeDirect}); err == nil {
		t.Fatal("missing fromPkg: expected error, got nil")
	}
}

func TestCrossBoundaryEdgeRatchetLogic(t *testing.T) {
	t.Parallel()
	pkgs := map[string]listedPackage{
		"pkg/agent": {
			ImportPath: modulePath + "/pkg/agent",
			Imports: []string{
				modulePath + "/internal/effects",
				modulePath + "/pkg/agent/internal/toolcalls", // intra-subtree: must NOT be flagged
				modulePath + "/pkg/approval",
				modulePath + "/pkg/config",
			},
		},
		"pkg/compose": {
			ImportPath: modulePath + "/pkg/compose",
			Imports: []string{
				modulePath + "/pkg/approval", // unsupported -> unsupported: must NOT be flagged
			},
		},
	}
	surface := map[string]string{
		"pkg/agent":    "promised",
		"pkg/config":   "promised",
		"pkg/approval": "unsupported",
		"pkg/compose":  "unsupported",
	}

	actual := findCrossBoundaryEdges(pkgs, surface)
	wantPkgToInt := crossBoundaryEdge{category: edgePkgToInternal, from: "pkg/agent", to: "internal/effects"}
	wantPromToUnsup := crossBoundaryEdge{category: edgePromisedToUnsupported, from: "pkg/agent", to: "pkg/approval"}
	if len(actual) != 2 || !actual[wantPkgToInt] || !actual[wantPromToUnsup] {
		t.Fatalf("findCrossBoundaryEdges: got %v, want exactly {%v, %v}", actual, wantPkgToInt, wantPromToUnsup)
	}

	staleEdge := crossBoundaryEdge{category: edgePkgToInternal, from: "pkg/old", to: "internal/old"}
	allowed := map[crossBoundaryEdge]string{
		wantPkgToInt: "baseline",
		staleEdge:    "removed",
	}
	unlisted, stale := diffCrossBoundaryEdges(actual, allowed)
	if !slices.Equal(unlisted, []crossBoundaryEdge{wantPromToUnsup}) {
		t.Errorf("unlisted: got %v, want [%v]", unlisted, wantPromToUnsup)
	}
	if !slices.Equal(stale, []crossBoundaryEdge{staleEdge}) {
		t.Errorf("stale: got %v, want [%v]", stale, staleEdge)
	}
}

func TestParseCrossBoundaryAllowlistErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		input string
	}{
		{name: "missing reason comment", input: "pkg-to-internal pkg/a -> internal/b\n"},
		{name: "empty reason comment", input: "pkg-to-internal pkg/a -> internal/b #   \n"},
		{name: "bad arrow", input: "pkg-to-internal pkg/a => internal/b # reason\n"},
		{name: "unknown category", input: "other pkg/a -> internal/b # reason\n"},
		{name: "duplicate edge", input: "pkg-to-internal pkg/a -> internal/b # r1\npkg-to-internal pkg/a -> internal/b # r2\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := parseCrossBoundaryAllowlist(strings.NewReader(tc.input)); err == nil {
				t.Errorf("expected error for %q, got nil", tc.input)
			}
		})
	}
}
