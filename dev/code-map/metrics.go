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
	"bytes"
	"fmt"
	"io"
	"os/exec"
	"path"
	"sort"
	"strings"
	"text/tabwriter"
)

type importRule struct {
	From           string
	Forbidden      string
	ForbidAllLocal bool
	Scope          string // "direct" or "transitive"
	Source         string
	Description    string
}

type ruleEval struct {
	Rule      importRule
	Passed    bool
	Offenders []string
}

type packageMetrics struct {
	Entry      packageEntry
	FanIn      int
	FanOut     int
	Depth      int
	Commits30d int
	Rules      []ruleEval
}

// writtenImportRules encodes the six written import rules documented in
// docs/archive/code-map-design.md (and enforced by internal/testutil/imports_test.go)
// as seven directional entries, splitting the symmetric pkg/mcp <-> pkg/skills
// rule into both directions. The permissions/ADK rule is direct here per
// settled decision 16 (transitive decoupling is tracked in #1689); the
// remaining rules check transitive dependencies.
var writtenImportRules = []importRule{
	{
		From:        "pkg/permissions",
		Forbidden:   "google.golang.org/adk",
		Scope:       "direct",
		Source:      "docs/DESIGN.md",
		Description: "pkg/permissions imports no ADK package directly",
	},
	{
		From:        "pkg/mcp",
		Forbidden:   "pkg/skills",
		Scope:       "transitive",
		Source:      "docs/DESIGN.md",
		Description: "pkg/mcp does not import pkg/skills",
	},
	{
		From:        "pkg/skills",
		Forbidden:   "pkg/mcp",
		Scope:       "transitive",
		Source:      "docs/DESIGN.md",
		Description: "pkg/skills does not import pkg/mcp",
	},
	{
		From:        "pkg/permissions",
		Forbidden:   "pkg/models",
		Scope:       "transitive",
		Source:      "pkg/permissions/auto.go",
		Description: "pkg/permissions does not import pkg/models",
	},
	{
		From:        "pkg/attach",
		Forbidden:   "pkg/usage",
		Scope:       "transitive",
		Source:      "pkg/attach/metrics.go",
		Description: "pkg/attach does not import pkg/usage",
	},
	{
		From:           "pkg/memory",
		ForbidAllLocal: true,
		Scope:          "transitive",
		Source:         "pkg/memory/memtools/memtools.go",
		Description:    "pkg/memory stays a leaf (0 internal imports)",
	},
	{
		From:        "pkg/digest",
		Forbidden:   "pkg/agent",
		Scope:       "transitive",
		Source:      "pkg/digest/digest.go",
		Description: "pkg/digest does not import pkg/agent",
	},
}

func runPrint(dir, modulePath string, entries []packageEntry, targets []string, stdout, stderr io.Writer) int {
	knownPkgs := make(map[string]bool, len(entries))
	for _, e := range entries {
		knownPkgs[e.RelPath] = true
	}
	commits := recentCommitCounts(dir, 30, knownPkgs)
	metrics := computeMetrics(entries, modulePath, commits)

	if len(targets) == 0 {
		printMetricsTable(stdout, metrics)
		return 0
	}

	byRel := make(map[string]packageMetrics, len(metrics))
	for _, m := range metrics {
		byRel[m.Entry.RelPath] = m
	}

	var missing []string
	var selected []packageMetrics
	for _, raw := range targets {
		norm := normalizeTargetArg(raw, modulePath)
		m, ok := byRel[norm]
		if !ok {
			missing = append(missing, raw)
			continue
		}
		selected = append(selected, m)
	}
	if len(missing) > 0 {
		fmt.Fprintf(stderr, "code-map: unknown package(s): %s\n", strings.Join(missing, ", "))
		return 1
	}

	for i, m := range selected {
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		printPackageDetail(stdout, m)
	}
	return 0
}

func normalizeTargetArg(raw, modulePath string) string {
	s := strings.TrimSpace(raw)
	if s == "." || s == "./" || (modulePath != "" && s == modulePath) {
		return "."
	}
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimSuffix(s, "/")
	if modulePath != "" && strings.HasPrefix(s, modulePath+"/") {
		s = strings.TrimPrefix(s, modulePath+"/")
	}
	return s
}

func computeMetrics(entries []packageEntry, modulePath string, commits map[string]int) []packageMetrics {
	fanIn := make(map[string]int, len(entries))
	graph := make(map[string][]string, len(entries))
	for _, e := range entries {
		graph[e.RelPath] = e.LocalImports
		for _, dep := range e.LocalImports {
			fanIn[dep]++
		}
	}

	depthMemo := make(map[string]int, len(entries))
	visiting := make(map[string]bool)
	var calcDepth func(pkg string) int
	calcDepth = func(pkg string) int {
		if d, ok := depthMemo[pkg]; ok {
			return d
		}
		if visiting[pkg] {
			return 0
		}
		visiting[pkg] = true
		maxChild := -1
		for _, dep := range graph[pkg] {
			if d := calcDepth(dep); d > maxChild {
				maxChild = d
			}
		}
		delete(visiting, pkg)
		depth := maxChild + 1
		depthMemo[pkg] = depth
		return depth
	}

	out := make([]packageMetrics, 0, len(entries))
	for _, e := range entries {
		out = append(out, packageMetrics{
			Entry:      e,
			FanIn:      fanIn[e.RelPath],
			FanOut:     len(e.LocalImports),
			Depth:      calcDepth(e.RelPath),
			Commits30d: commits[e.RelPath],
			Rules:      evaluateRules(e, modulePath, writtenImportRules),
		})
	}
	return out
}

func evaluateRules(e packageEntry, modulePath string, rules []importRule) []ruleEval {
	var evals []ruleEval
	for _, r := range rules {
		if r.From != e.RelPath {
			continue
		}
		allSet, localSet := e.AllImports, e.LocalImports
		if r.Scope == "transitive" {
			allSet, localSet = e.AllDeps, e.LocalDeps
		}
		var offenders []string
		if r.ForbidAllLocal {
			offenders = append(offenders, localSet...)
		} else {
			for _, imp := range allSet {
				if matchesForbidden(imp, r.Forbidden, modulePath) {
					offenders = append(offenders, imp)
				}
			}
		}
		sort.Strings(offenders)
		evals = append(evals, ruleEval{
			Rule:      r,
			Passed:    len(offenders) == 0,
			Offenders: offenders,
		})
	}
	return evals
}

func matchesForbidden(imp, forbidden, modulePath string) bool {
	if imp == forbidden || strings.HasPrefix(imp, forbidden+"/") {
		return true
	}
	if modulePath != "" {
		rel := relPackagePath(imp, modulePath)
		if rel == forbidden || strings.HasPrefix(rel, forbidden+"/") {
			return true
		}
	}
	return false
}

func recentCommitCounts(dir string, days int, knownPkgs map[string]bool) map[string]int {
	counts := make(map[string]int)
	since := fmt.Sprintf("%d days ago", days)
	cmd := exec.Command("git", "-c", "core.quotepath=false", "log", "--no-renames", "--relative", "--since="+since, "--name-only", "--pretty=tformat:---COMMIT---") // #nosec G204 -- since is formatted from an internal integer day count
	cmd.Dir = dir
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return counts
	}
	return parseGitLogCommitCounts(stdout.String(), knownPkgs)
}

// parseGitLogCommitCounts counts unique commits touching each package in
// knownPkgs. A file inside a non-package subdirectory (such as testdata/ or an
// embedded prompts directory) is attributed to its nearest ancestor in
// knownPkgs, while a file inside a subpackage counts only for that subpackage.
func parseGitLogCommitCounts(raw string, knownPkgs map[string]bool) map[string]int {
	counts := make(map[string]int)
	var seen map[string]bool
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if line == "---COMMIT---" {
			seen = make(map[string]bool)
			continue
		}
		if seen == nil {
			seen = make(map[string]bool)
		}
		owner := owningPackage(line, knownPkgs)
		if owner != "" && !seen[owner] {
			seen[owner] = true
			counts[owner]++
		}
	}
	return counts
}

func owningPackage(filePath string, knownPkgs map[string]bool) string {
	dir := path.Dir(filePath)
	if len(knownPkgs) == 0 {
		return dir
	}
	for {
		if knownPkgs[dir] {
			return dir
		}
		if dir == "." || dir == "/" || dir == "" {
			return ""
		}
		parent := path.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func printMetricsTable(w io.Writer, metrics []packageMetrics) {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "PACKAGE\tKIND\tSURFACE\tFAN-IN\tFAN-OUT\tDEPTH\tCOMMITS(30D)\tRULES")
	for _, m := range metrics {
		surface := m.Entry.Surface
		if surface == "" {
			surface = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%s\n",
			m.Entry.RelPath,
			m.Entry.Kind,
			surface,
			m.FanIn,
			m.FanOut,
			m.Depth,
			m.Commits30d,
			formatRuleSummary(m.Rules),
		)
	}
	_ = tw.Flush()
}

func formatRuleSummary(evals []ruleEval) string {
	if len(evals) == 0 {
		return "-"
	}
	failed := 0
	for _, ev := range evals {
		if !ev.Passed {
			failed++
		}
	}
	if failed == 0 {
		return fmt.Sprintf("PASS (%d)", len(evals))
	}
	return fmt.Sprintf("FAIL (%d/%d)", failed, len(evals))
}

func printPackageDetail(w io.Writer, m packageMetrics) {
	surface := m.Entry.Surface
	if surface == "" {
		surface = "(none)"
	}
	fmt.Fprintf(w, "Package:      %s\n", m.Entry.RelPath)
	fmt.Fprintf(w, "Kind:         %s\n", m.Entry.Kind)
	fmt.Fprintf(w, "Surface:      %s\n", surface)
	fmt.Fprintf(w, "Synopsis:     %s\n", m.Entry.Synopsis)
	fmt.Fprintf(w, "Fan-in:       %d\n", m.FanIn)
	fmt.Fprintf(w, "Fan-out:      %d\n", m.FanOut)
	fmt.Fprintf(w, "Depth:        %d\n", m.Depth)
	fmt.Fprintf(w, "Commits(30d): %d\n", m.Commits30d)

	fmt.Fprintln(w, "Direct internal imports:")
	if len(m.Entry.LocalImports) == 0 {
		fmt.Fprintln(w, "  (none)")
	} else {
		for _, imp := range m.Entry.LocalImports {
			fmt.Fprintf(w, "  - %s\n", imp)
		}
	}

	fmt.Fprintln(w, "Import rules:")
	if len(m.Rules) == 0 {
		fmt.Fprintln(w, "  (none)")
		return
	}
	for _, ev := range m.Rules {
		status := "PASS"
		if !ev.Passed {
			status = "FAIL"
		}
		fmt.Fprintf(w, "  - [%s] (%s) %s (source: %s)\n", status, ev.Rule.Scope, ev.Rule.Description, ev.Rule.Source)
		if len(ev.Offenders) > 0 {
			fmt.Fprintf(w, "      offenders: %s\n", strings.Join(ev.Offenders, ", "))
		}
	}
}
