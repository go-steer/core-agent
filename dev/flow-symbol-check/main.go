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

// Command flow-symbol-check verifies that every Go symbol named in
// docs/flows/*.md resolves via `go doc`.
//
// Modes:
//
//	flow-symbol-check           # verify; non-zero exit on any unresolved symbol
//	flow-symbol-check --print   # print every extracted symbol and its go doc target
//
// Run it through dev/tools/verify-flow-symbols, which is what
// dev/ci/presubmits/verify-flow-symbols and dev/tools/ci call.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
)

const defaultFlowsGlob = "docs/flows/*.md"

type listedPackage struct {
	ImportPath string   `json:"ImportPath"`
	Name       string   `json:"Name"`
	GoFiles    []string `json:"GoFiles"`
	CgoFiles   []string `json:"CgoFiles"`
}

type pkgIndex struct {
	modulePath string
	byRelPath  map[string]string
	byPkgName  map[string][]string
	stdPkgs    map[string]bool
}

type symbolRef struct {
	File       string
	Line       int
	Raw        string
	ImportPath string
	Symbol     string
	Err        string
}

func (r symbolRef) target() string {
	return r.ImportPath + "." + r.Symbol
}

var (
	inlineCodeRe = regexp.MustCompile("`([^`]+)`")
	// Strips URLs so web links inside inline code are never misparsed as Go import paths.
	urlRe = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://\S+`)
	// Normalizes pointer-receiver method expressions like (*agent.Agent).Run -> agent.Agent.Run.
	ptrRecvRe = regexp.MustCompile(`\(\*\s*([A-Za-z0-9_./-]+)\s*\)\.([A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*)`)
	// Matches full import-path qualified symbols, e.g. google.golang.org/adk/v2/runner.Runner.Run.
	fullImportSymRe = regexp.MustCompile(`(?:[a-z0-9-]+\.)+[a-z0-9-]+(?:/[A-Za-z0-9_.-]+)+\.[A-Z][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*`)
	// Matches repo-relative package-path qualified symbols, e.g. pkg/permissions.FromConfig.
	relPathSymRe = regexp.MustCompile(`(?:^|[^A-Za-z0-9_./-])((?:pkg|internal|cmd|dev|examples)(?:/[A-Za-z0-9_.-]+)+)\.([A-Z][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*)`)
	// Matches non-repo multi-segment package paths such as Go stdlib subpackages (e.g. net/http.Client, io/fs.FS).
	subpkgSymRe = regexp.MustCompile(`(?:^|[^A-Za-z0-9_./-])([a-z][a-z0-9_]*(?:/[a-z][a-z0-9_-]*)+)\.([A-Z][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*)`)
	// Matches short package-name qualified symbols, e.g. permissions.FromConfig or agent.Agent.Run.
	shortPkgSymRe = regexp.MustCompile(`(?:^|[^A-Za-z0-9_./-])([a-z][a-z0-9_]*)\.([A-Z][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*)`)
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("flow-symbol-check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	printFlag := fs.Bool("print", false, "print extracted symbols and their go doc targets")
	dirFlag := fs.String("dir", ".", "module directory to inspect")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	files, err := resolveFlowFiles(*dirFlag, fs.Args())
	if err != nil {
		fmt.Fprintf(stderr, "flow-symbol-check: %v\n", err)
		return 1
	}

	idx, err := loadPackageIndex(*dirFlag)
	if err != nil {
		fmt.Fprintf(stderr, "flow-symbol-check: %v\n", err)
		return 1
	}

	refs, emptyFiles, err := collectAllRefs(*dirFlag, files, idx)
	if err != nil {
		fmt.Fprintf(stderr, "flow-symbol-check: %v\n", err)
		return 1
	}

	if *printFlag {
		printRefs(stdout, refs)
		return 0
	}

	docErrs := verifyWithGoDoc(*dirFlag, refs)
	return reportResults(stdout, stderr, files, refs, emptyFiles, docErrs)
}

func resolveFlowFiles(dir string, args []string) ([]string, error) {
	if len(args) > 0 {
		files := make([]string, 0, len(args))
		for _, a := range args {
			p := a
			if !filepath.IsAbs(p) {
				p = filepath.Join(dir, a)
			}
			matches, err := filepath.Glob(p)
			if err != nil {
				return nil, fmt.Errorf("glob %q: %w", a, err)
			}
			if len(matches) == 0 {
				return nil, fmt.Errorf("no files matched %q", a)
			}
			files = append(files, matches...)
		}
		sort.Strings(files)
		return files, nil
	}

	matches, err := filepath.Glob(filepath.Join(dir, defaultFlowsGlob))
	if err != nil {
		return nil, fmt.Errorf("glob %q: %w", defaultFlowsGlob, err)
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("no walkthrough files found under %s", defaultFlowsGlob)
	}
	sort.Strings(matches)
	return matches, nil
}

func loadPackageIndex(dir string) (*pkgIndex, error) {
	modPath, err := readModulePath(dir)
	if err != nil {
		return nil, err
	}

	pkgs, err := listPackages(dir)
	if err != nil {
		return nil, err
	}

	stdPkgs, err := listStdPackages(dir)
	if err != nil {
		return nil, err
	}

	idx := &pkgIndex{
		modulePath: modPath,
		byRelPath:  make(map[string]string, len(pkgs)),
		byPkgName:  make(map[string][]string, len(pkgs)),
		stdPkgs:    stdPkgs,
	}
	seenName := make(map[string]map[string]bool)
	for _, p := range pkgs {
		if len(p.GoFiles) == 0 && len(p.CgoFiles) == 0 {
			continue
		}
		rel := strings.TrimPrefix(p.ImportPath, modPath+"/")
		if rel != p.ImportPath {
			idx.byRelPath[rel] = p.ImportPath
		}
		if p.Name == "" || p.Name == "main" {
			continue
		}
		if seenName[p.Name] == nil {
			seenName[p.Name] = make(map[string]bool)
		}
		if !seenName[p.Name][p.ImportPath] {
			seenName[p.Name][p.ImportPath] = true
			idx.byPkgName[p.Name] = append(idx.byPkgName[p.Name], p.ImportPath)
		}
	}
	for name := range idx.byPkgName {
		sort.Strings(idx.byPkgName[name])
	}
	return idx, nil
}

func readModulePath(dir string) (string, error) {
	cmd := exec.Command("go", "list", "-m", "-f", "{{.Path}}")
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("go list -m: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	mod := strings.TrimSpace(stdout.String())
	if mod == "" {
		return "", errors.New("go list -m returned empty module path")
	}
	return mod, nil
}

func listPackages(dir string) ([]listedPackage, error) {
	cmd := exec.Command("go", "list", "-json", "./...")
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("go list ./...: %w: %s", err, strings.TrimSpace(stderr.String()))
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
	return pkgs, nil
}

func listStdPackages(dir string) (map[string]bool, error) {
	cmd := exec.Command("go", "list", "std")
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("go list std: %w: %s", err, strings.TrimSpace(stderr.String()))
	}

	std := make(map[string]bool)
	scanner := bufio.NewScanner(&stdout)
	for scanner.Scan() {
		p := strings.TrimSpace(scanner.Text())
		if p == "" || strings.HasPrefix(p, "vendor/") || strings.HasPrefix(p, "internal/") || strings.Contains(p, "/internal/") {
			continue
		}
		std[p] = true
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan go list std: %w", err)
	}
	return std, nil
}

func collectAllRefs(dir string, files []string, idx *pkgIndex) ([]symbolRef, []string, error) {
	var all []symbolRef
	var emptyFiles []string
	for _, f := range files {
		relFile, err := filepath.Rel(dir, f)
		if err != nil {
			relFile = f
		}
		relFile = filepath.ToSlash(relFile)

		refs, err := extractFileRefs(f, relFile, idx)
		if err != nil {
			return nil, nil, err
		}
		if len(refs) == 0 {
			emptyFiles = append(emptyFiles, relFile)
		}
		all = append(all, refs...)
	}
	return all, emptyFiles, nil
}

func extractFileRefs(path, displayPath string, idx *pkgIndex) ([]symbolRef, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", displayPath, err)
	}
	defer f.Close()

	var refs []symbolRef
	scanner := bufio.NewScanner(f)
	fenceMarker := ""
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if fenceMarker == "" {
			if strings.HasPrefix(trimmed, "```") {
				fenceMarker = "```"
				continue
			}
			if strings.HasPrefix(trimmed, "~~~") {
				fenceMarker = "~~~"
				continue
			}
		} else {
			if strings.HasPrefix(trimmed, fenceMarker) {
				fenceMarker = ""
			}
			continue
		}
		for _, m := range inlineCodeRe.FindAllStringSubmatch(line, -1) {
			span := m[1]
			refs = append(refs, extractSpanRefs(displayPath, lineNum, span, idx)...)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", displayPath, err)
	}
	return refs, nil
}

func extractSpanRefs(file string, line int, span string, idx *pkgIndex) []symbolRef {
	cleaned := urlRe.ReplaceAllString(span, " ")
	cleaned = ptrRecvRe.ReplaceAllString(cleaned, "$1.$2")

	var refs []symbolRef
	consumed := make([]bool, len(cleaned))

	markConsumed := func(start, end int) {
		for i := start; i < end && i < len(consumed); i++ {
			consumed[i] = true
		}
	}
	isConsumed := func(start, end int) bool {
		for i := start; i < end && i < len(consumed); i++ {
			if consumed[i] {
				return true
			}
		}
		return false
	}

	// 1. Full import-path qualified symbols (e.g. google.golang.org/adk/v2/runner.Runner.Run).
	for _, loc := range fullImportSymRe.FindAllStringIndex(cleaned, -1) {
		raw := cleaned[loc[0]:loc[1]]
		imp, sym, ok := splitImportAndSymbol(raw)
		if !ok {
			continue
		}
		markConsumed(loc[0], loc[1])
		refs = append(refs, symbolRef{
			File:       file,
			Line:       line,
			Raw:        raw,
			ImportPath: imp,
			Symbol:     sym,
		})
	}

	// 2. Repo-relative package-path qualified symbols (e.g. pkg/permissions.FromConfig).
	for _, loc := range relPathSymRe.FindAllStringSubmatchIndex(cleaned, -1) {
		if isConsumed(loc[2], loc[5]) {
			continue
		}
		relPkg := cleaned[loc[2]:loc[3]]
		sym := cleaned[loc[4]:loc[5]]
		raw := relPkg + "." + sym
		markConsumed(loc[2], loc[5])
		imp, ok := idx.byRelPath[relPkg]
		if !ok {
			refs = append(refs, symbolRef{
				File: file,
				Line: line,
				Raw:  raw,
				Err:  fmt.Sprintf("unknown package path %q", relPkg),
			})
			continue
		}
		refs = append(refs, symbolRef{
			File:       file,
			Line:       line,
			Raw:        raw,
			ImportPath: imp,
			Symbol:     sym,
		})
	}

	// 3. Stdlib subpackage qualified symbols (e.g. net/http.Client, io/fs.FS).
	for _, loc := range subpkgSymRe.FindAllStringSubmatchIndex(cleaned, -1) {
		if isConsumed(loc[2], loc[5]) {
			continue
		}
		pkgPath := cleaned[loc[2]:loc[3]]
		sym := cleaned[loc[4]:loc[5]]
		raw := pkgPath + "." + sym
		markConsumed(loc[2], loc[5])
		if !idx.stdPkgs[pkgPath] {
			refs = append(refs, symbolRef{
				File: file,
				Line: line,
				Raw:  raw,
				Err:  fmt.Sprintf("unknown package path %q", pkgPath),
			})
			continue
		}
		refs = append(refs, symbolRef{
			File:       file,
			Line:       line,
			Raw:        raw,
			ImportPath: pkgPath,
			Symbol:     sym,
		})
	}

	// 4. Short package-name qualified symbols (e.g. permissions.FromConfig, context.WithoutCancel).
	// Resolved strictly against this module's packages and Go stdlib so a renamed
	// or removed repo package cannot silently bind to a third-party dependency.
	for _, loc := range shortPkgSymRe.FindAllStringSubmatchIndex(cleaned, -1) {
		if isConsumed(loc[2], loc[5]) {
			continue
		}
		pkgName := cleaned[loc[2]:loc[3]]
		sym := cleaned[loc[4]:loc[5]]
		raw := pkgName + "." + sym
		markConsumed(loc[2], loc[5])
		refs = append(refs, resolveShortPkgRef(file, line, pkgName, sym, raw, idx))
	}

	return refs
}

func resolveShortPkgRef(file string, line int, pkgName, sym, raw string, idx *pkgIndex) symbolRef {
	if paths, ok := idx.byPkgName[pkgName]; ok {
		if len(paths) > 1 {
			return symbolRef{
				File: file,
				Line: line,
				Raw:  raw,
				Err:  fmt.Sprintf("ambiguous package name %q (matches %s); qualify with its repo-relative path", pkgName, strings.Join(paths, ", ")),
			}
		}
		return symbolRef{
			File:       file,
			Line:       line,
			Raw:        raw,
			ImportPath: paths[0],
			Symbol:     sym,
		}
	}
	if idx.stdPkgs[pkgName] {
		return symbolRef{
			File:       file,
			Line:       line,
			Raw:        raw,
			ImportPath: pkgName,
			Symbol:     sym,
		}
	}
	return symbolRef{
		File: file,
		Line: line,
		Raw:  raw,
		Err:  fmt.Sprintf("unknown package %q (not in this module or Go stdlib; qualify external packages with their full import path)", pkgName),
	}
}

func splitImportAndSymbol(raw string) (string, string, bool) {
	lastSlash := strings.LastIndex(raw, "/")
	if lastSlash < 0 || lastSlash+1 >= len(raw) {
		return "", "", false
	}
	dotOffset := strings.Index(raw[lastSlash+1:], ".")
	if dotOffset <= 0 {
		return "", "", false
	}
	dotIdx := lastSlash + 1 + dotOffset
	imp := raw[:dotIdx]
	sym := raw[dotIdx+1:]
	if sym == "" {
		return "", "", false
	}
	return imp, sym, true
}

func verifyWithGoDoc(dir string, refs []symbolRef) map[string]string {
	unique := make(map[string]struct{})
	for _, r := range refs {
		if r.Err != "" {
			continue
		}
		unique[r.target()] = struct{}{}
	}

	targets := make([]string, 0, len(unique))
	for t := range unique {
		targets = append(targets, t)
	}
	sort.Strings(targets)

	workers := runtime.NumCPU()
	if workers < 2 {
		workers = 2
	}
	if workers > 8 {
		workers = 8
	}

	jobs := make(chan string, len(targets))
	for _, t := range targets {
		jobs <- t
	}
	close(jobs)

	var mu sync.Mutex
	errs := make(map[string]string)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for target := range jobs {
				if msg := runGoDoc(dir, target); msg != "" {
					mu.Lock()
					errs[target] = msg
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return errs
}

func runGoDoc(dir, target string) string {
	cmd := exec.Command("go", "doc", "-c", target)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return err.Error()
		}
		// Keep stderr compact on one line for readable failure reports.
		return strings.Join(strings.Fields(msg), " ")
	}
	return ""
}

func reportResults(stdout, stderr io.Writer, files []string, refs []symbolRef, emptyFiles []string, docErrs map[string]string) int {
	var failures []string
	for _, f := range emptyFiles {
		failures = append(failures, fmt.Sprintf("  - %s: contains 0 named Go symbols", f))
	}
	for _, r := range refs {
		if r.Err != "" {
			failures = append(failures, fmt.Sprintf("  - %s:%d: `%s`: %s", r.File, r.Line, r.Raw, r.Err))
			continue
		}
		if msg, failed := docErrs[r.target()]; failed {
			failures = append(failures, fmt.Sprintf("  - %s:%d: `%s` -> `go doc %s`: %s", r.File, r.Line, r.Raw, r.target(), msg))
		}
	}

	if len(failures) == 0 {
		uniqueCount := countUniqueResolved(refs)
		fmt.Fprintf(stdout, "ok: %d symbol references (%d unique) across %d flow walkthrough(s) resolved via go doc\n", len(refs), uniqueCount, len(files))
		return 0
	}

	fmt.Fprintf(stderr, "flow-symbol-check: %d unresolved or invalid symbol reference(s):\n", len(failures))
	for _, line := range failures {
		fmt.Fprintln(stderr, line)
	}
	return 1
}

func countUniqueResolved(refs []symbolRef) int {
	seen := make(map[string]struct{}, len(refs))
	for _, r := range refs {
		if r.Err == "" {
			seen[r.target()] = struct{}{}
		}
	}
	return len(seen)
}

func printRefs(w io.Writer, refs []symbolRef) {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "LOCATION\tRAW\tGO DOC TARGET")
	for _, r := range refs {
		target := r.target()
		if r.Err != "" {
			target = "ERROR: " + r.Err
		}
		fmt.Fprintf(tw, "%s:%d\t%s\t%s\n", r.File, r.Line, r.Raw, target)
	}
	_ = tw.Flush()
}
