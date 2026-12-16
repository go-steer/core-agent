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

// Command code-map generates and verifies docs/PACKAGES.md from `go list ./...`,
// package comments, and dev/api-surface.txt, and prints volatile package graph
// metrics on demand.
//
// Modes:
//
//	code-map                     # regenerate in memory and fail on diff
//	code-map --write             # regenerate docs/PACKAGES.md in place
//	code-map --print [package]   # print volatile metrics and import-rule status
//
// Run it through dev/tools/verify-code-map, which is what
// dev/ci/presubmits/verify-code-map and dev/tools/ci call.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/doc"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const (
	defaultOutputFile  = "docs/PACKAGES.md"
	defaultSurfaceFile = "dev/api-surface.txt"
)

type listedPackage struct {
	Dir          string   `json:"Dir"`
	ImportPath   string   `json:"ImportPath"`
	Name         string   `json:"Name"`
	Doc          string   `json:"Doc"`
	Imports      []string `json:"Imports"`
	Deps         []string `json:"Deps"`
	GoFiles      []string `json:"GoFiles"`
	CgoFiles     []string `json:"CgoFiles"`
	TestGoFiles  []string `json:"TestGoFiles"`
	XTestGoFiles []string `json:"XTestGoFiles"`
	Module       *struct {
		Path string `json:"Path"`
	} `json:"Module"`
}

type packageEntry struct {
	RelPath      string
	ImportPath   string
	Kind         string
	Surface      string
	Synopsis     string
	AllImports   []string
	LocalImports []string
	AllDeps      []string
	LocalDeps    []string
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("code-map", flag.ContinueOnError)
	fs.SetOutput(stderr)
	writeFlag := fs.Bool("write", false, "regenerate docs/PACKAGES.md in place")
	printFlag := fs.Bool("print", false, "print volatile metrics (direct imports, fan-in, fan-out, depth, 30-day commits, import rules)")
	dirFlag := fs.String("dir", ".", "module directory to inspect")
	outFlag := fs.String("out", defaultOutputFile, "output markdown path relative to -dir")
	surfaceFlag := fs.String("surface", defaultSurfaceFile, "api-surface classification file relative to -dir")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *writeFlag && *printFlag {
		fmt.Fprintln(stderr, "code-map: --write and --print are mutually exclusive")
		return 2
	}
	if !*printFlag && fs.NArg() > 0 {
		fmt.Fprintf(stderr, "code-map: unexpected positional arguments %v (positional package arguments are only valid with --print)\n", fs.Args())
		return 2
	}

	surface, err := loadAPISurface(resolvePath(*dirFlag, *surfaceFlag))
	if err != nil {
		fmt.Fprintf(stderr, "code-map: %v\n", err)
		return 1
	}

	pkgs, err := listPackages(*dirFlag)
	if err != nil {
		fmt.Fprintf(stderr, "code-map: %v\n", err)
		return 1
	}
	if len(pkgs) == 0 {
		fmt.Fprintln(stderr, "code-map: go list ./... matched 0 packages")
		return 1
	}

	modulePath := detectModulePath(pkgs)
	entries, err := buildEntries(pkgs, modulePath, surface)
	if err != nil {
		fmt.Fprintf(stderr, "code-map: %v\n", err)
		return 1
	}

	if *printFlag {
		return runPrint(*dirFlag, modulePath, entries, fs.Args(), stdout, stderr)
	}

	rendered := renderPackagesMarkdown(modulePath, entries)
	outPath := resolvePath(*dirFlag, *outFlag)

	if *writeFlag {
		if err := os.MkdirAll(filepath.Dir(outPath), 0o750); err != nil {
			fmt.Fprintf(stderr, "code-map: create output dir: %v\n", err)
			return 1
		}
		if err := os.WriteFile(outPath, []byte(rendered), 0o644); err != nil { // #nosec G306 -- committed documentation file
			fmt.Fprintf(stderr, "code-map: write %s: %v\n", outPath, err)
			return 1
		}
		fmt.Fprintf(stdout, "wrote %s (%d packages)\n", *outFlag, len(entries))
		return 0
	}

	return verifyFreshness(outPath, *outFlag, rendered, len(entries), stdout, stderr)
}

func verifyFreshness(outPath, displayPath, want string, count int, stdout, stderr io.Writer) int {
	gotBytes, err := os.ReadFile(outPath) // #nosec G304 -- path is controlled by CLI flags
	if err != nil {
		fmt.Fprintf(stderr, "code-map: read %s: %v\n", displayPath, err)
		fmt.Fprintln(stderr, "Run `dev/tools/verify-code-map --write` to generate it.")
		return 1
	}
	got := string(gotBytes)
	if got == want {
		fmt.Fprintf(stdout, "ok: %s is up to date (%d packages)\n", displayPath, count)
		return 0
	}
	fmt.Fprintf(stderr, "code-map: %s is out of date.\n", displayPath)
	reportFirstDiff(stderr, got, want)
	fmt.Fprintln(stderr, "Run `dev/tools/verify-code-map --write` to regenerate it.")
	return 1
}

func reportFirstDiff(w io.Writer, got, want string) {
	gotLines := strings.Split(got, "\n")
	wantLines := strings.Split(want, "\n")
	limit := len(gotLines)
	if len(wantLines) < limit {
		limit = len(wantLines)
	}
	for i := 0; i < limit; i++ {
		if gotLines[i] != wantLines[i] {
			fmt.Fprintf(w, "  first diff at line %d:\n", i+1)
			fmt.Fprintf(w, "    committed: %s\n", gotLines[i])
			fmt.Fprintf(w, "    generated: %s\n", wantLines[i])
			return
		}
	}
	fmt.Fprintf(w, "  line count differs: committed=%d, generated=%d\n", len(gotLines), len(wantLines))
}

func loadAPISurface(path string) (map[string]string, error) {
	f, err := os.Open(path) // #nosec G304 -- path is controlled by CLI flags
	if err != nil {
		return nil, fmt.Errorf("open api surface %s: %w", path, err)
	}
	defer f.Close()

	surface := make(map[string]string)
	scanner := bufio.NewScanner(f)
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
			return nil, fmt.Errorf("%s:%d: want '<promised|unsupported> <pkg>', got %q", path, lineNo, line)
		}
		disposition, pkg := fields[0], fields[1]
		if prev, dup := surface[pkg]; dup {
			return nil, fmt.Errorf("%s:%d: duplicate entry for %s (already %s)", path, lineNo, pkg, prev)
		}
		surface[pkg] = disposition
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", path, err)
	}
	return surface, nil
}

func listPackages(dir string) ([]listedPackage, error) {
	cmd := exec.Command("go", "list", "-json", "./...")
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return nil, fmt.Errorf("go list ./...: %w", err)
		}
		return nil, fmt.Errorf("go list ./...: %w: %s", err, msg)
	}

	var pkgs []listedPackage
	dec := json.NewDecoder(&stdout)
	for {
		var p listedPackage
		if err := dec.Decode(&p); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("decode go list output: %w", err)
		}
		pkgs = append(pkgs, p)
	}
	sort.Slice(pkgs, func(i, j int) bool {
		return pkgs[i].ImportPath < pkgs[j].ImportPath
	})
	return pkgs, nil
}

func detectModulePath(pkgs []listedPackage) string {
	for _, p := range pkgs {
		if p.Module != nil && p.Module.Path != "" {
			return p.Module.Path
		}
	}
	return ""
}

func relPackagePath(importPath, modulePath string) string {
	if modulePath == "" {
		return importPath
	}
	if importPath == modulePath {
		return "."
	}
	return strings.TrimPrefix(importPath, modulePath+"/")
}

func buildEntries(pkgs []listedPackage, modulePath string, surface map[string]string) ([]packageEntry, error) {
	entries := make([]packageEntry, 0, len(pkgs))
	for _, p := range pkgs {
		rel := relPackagePath(p.ImportPath, modulePath)
		kind, syn, err := classifyAndSummarize(p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rel, err)
		}

		allImports, localImports := splitImports(p.Imports, modulePath)
		allDeps, localDeps := splitImports(p.Deps, modulePath)

		entries = append(entries, packageEntry{
			RelPath:      rel,
			ImportPath:   p.ImportPath,
			Kind:         kind,
			Surface:      surface[rel],
			Synopsis:     normalizeSynopsis(syn),
			AllImports:   allImports,
			LocalImports: localImports,
			AllDeps:      allDeps,
			LocalDeps:    localDeps,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].RelPath < entries[j].RelPath
	})
	return entries, nil
}

func resolvePath(dir, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(dir, p)
}

func splitImports(raw []string, modulePath string) ([]string, []string) {
	all := append([]string(nil), raw...)
	sort.Strings(all)
	var local []string
	for _, imp := range all {
		if modulePath != "" && (imp == modulePath || strings.HasPrefix(imp, modulePath+"/")) {
			local = append(local, relPackagePath(imp, modulePath))
		}
	}
	return all, local
}

func classifyAndSummarize(p listedPackage) (string, string, error) {
	if len(p.GoFiles) > 0 || len(p.CgoFiles) > 0 {
		kind := "library"
		if p.Name == "main" {
			kind = "main"
		}
		return kind, p.Doc, nil
	}
	syn, err := testOnlySynopsis(p)
	if err != nil {
		return "", "", err
	}
	return "test-only", syn, nil
}

func testOnlySynopsis(p listedPackage) (string, error) {
	files := make([]string, 0, len(p.TestGoFiles)+len(p.XTestGoFiles))
	files = append(files, p.TestGoFiles...)
	files = append(files, p.XTestGoFiles...)
	sort.Strings(files)

	fset := token.NewFileSet()
	var docPkg doc.Package
	for _, name := range files {
		fullPath := filepath.Join(p.Dir, name)
		f, err := parser.ParseFile(fset, fullPath, nil, parser.PackageClauseOnly|parser.ParseComments)
		if err != nil {
			return "", fmt.Errorf("parse %s: %w", name, err)
		}
		if f.Doc == nil {
			continue
		}
		if syn := strings.TrimSpace(docPkg.Synopsis(f.Doc.Text())); syn != "" {
			return syn, nil
		}
	}
	return "", nil
}

func normalizeSynopsis(raw string) string {
	return strings.Join(strings.Fields(raw), " ")
}

// escapeMarkdownCell escapes characters that would break a GFM table cell or
// be parsed/stripped as raw HTML by GitHub's Markdown renderer. Pipes are
// always escaped (required by GFM even inside code spans); HTML-significant
// characters (&, <, >) are escaped outside backtick code spans so text like
// `.agents/skills/<name>/` renders verbatim.
func escapeMarkdownCell(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '`' {
			ticks := countRun(s, i, '`')
			if end := findClosingTicks(s, i+ticks, ticks); end >= 0 {
				b.WriteString(s[i : i+ticks])
				for j := i + ticks; j < end; j++ {
					if s[j] == '|' {
						b.WriteString(`\|`)
					} else {
						b.WriteByte(s[j])
					}
				}
				b.WriteString(s[end : end+ticks])
				i = end + ticks
				continue
			}
			b.WriteString(s[i : i+ticks])
			i += ticks
			continue
		}
		switch s[i] {
		case '|':
			b.WriteString(`\|`)
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		default:
			b.WriteByte(s[i])
		}
		i++
	}
	return b.String()
}

func countRun(s string, start int, ch byte) int {
	n := 0
	for start+n < len(s) && s[start+n] == ch {
		n++
	}
	return n
}

func findClosingTicks(s string, start, ticks int) int {
	for i := start; i < len(s); {
		if s[i] == '`' {
			n := countRun(s, i, '`')
			if n == ticks {
				return i
			}
			i += n
			continue
		}
		i++
	}
	return -1
}

func renderPackagesMarkdown(modulePath string, entries []packageEntry) string {
	var b strings.Builder
	b.WriteString("<!-- Code generated by dev/tools/verify-code-map --write. DO NOT EDIT. -->\n\n")
	b.WriteString("# Package index\n\n")
	if modulePath != "" {
		fmt.Fprintf(&b, "Generated from `go list ./...`, package comments, and [`dev/api-surface.txt`](../dev/api-surface.txt) for module `%s`.\n", modulePath)
	} else {
		b.WriteString("Generated from `go list ./...`, package comments, and [`dev/api-surface.txt`](../dev/api-surface.txt).\n")
	}
	b.WriteString("Regenerate with `dev/tools/verify-code-map --write`. For volatile metrics (direct imports, fan-in, fan-out, depth, 30-day commit count, and import-rule status), run `dev/tools/verify-code-map --print [package]`.\n\n")
	b.WriteString("| Package | Kind | Surface | Synopsis |\n")
	b.WriteString("|---|---|---|---|\n")
	for _, e := range entries {
		surfaceCell := ""
		if e.Surface != "" {
			surfaceCell = "`" + e.Surface + "`"
		}
		fmt.Fprintf(&b, "| `%s` | `%s` | %s | %s |\n",
			escapeMarkdownCell(e.RelPath),
			e.Kind,
			surfaceCell,
			escapeMarkdownCell(e.Synopsis),
		)
	}
	return b.String()
}
