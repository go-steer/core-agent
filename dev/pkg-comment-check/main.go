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

// Command pkg-comment-check verifies that every Go package in the module has a
// non-empty package comment attached to a `package` clause (reading `_test.go`
// files when a package has no non-test Go files).
//
// Modes:
//
//	pkg-comment-check           # verify; non-zero exit on any missing comment
//	pkg-comment-check --print   # dump the package, kind, and synopsis table
//
// Run it through dev/tools/verify-package-comments, which is what
// dev/ci/presubmits/verify-package-comments and dev/tools/ci call.
package main

import (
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
	"text/tabwriter"
)

type listedPackage struct {
	Dir          string   `json:"Dir"`
	ImportPath   string   `json:"ImportPath"`
	Name         string   `json:"Name"`
	Doc          string   `json:"Doc"`
	GoFiles      []string `json:"GoFiles"`
	CgoFiles     []string `json:"CgoFiles"`
	TestGoFiles  []string `json:"TestGoFiles"`
	XTestGoFiles []string `json:"XTestGoFiles"`
}

type packageResult struct {
	ImportPath string
	Kind       string
	Synopsis   string
	Err        string
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pkg-comment-check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	printFlag := fs.Bool("print", false, "print the package, kind, and synopsis table")
	dirFlag := fs.String("dir", ".", "module directory to inspect")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}

	pkgs, err := listPackages(*dirFlag, patterns)
	if err != nil {
		fmt.Fprintf(stderr, "pkg-comment-check: %v\n", err)
		return 1
	}
	if len(pkgs) == 0 {
		fmt.Fprintf(stderr, "pkg-comment-check: matched 0 packages for %v\n", patterns)
		return 1
	}

	results := evaluatePackages(pkgs)
	if *printFlag {
		printTable(stdout, results)
		return 0
	}

	var failures []packageResult
	for _, r := range results {
		if r.Err != "" {
			failures = append(failures, r)
		}
	}
	if len(failures) == 0 {
		fmt.Fprintf(stdout, "ok: %d packages have attached package comments\n", len(results))
		return 0
	}

	fmt.Fprintf(stderr, "pkg-comment-check: %d of %d packages missing an attached package comment:\n", len(failures), len(results))
	for _, f := range failures {
		fmt.Fprintf(stderr, "  - %s (%s): %s\n", f.ImportPath, f.Kind, f.Err)
	}
	return 1
}

func listPackages(dir string, patterns []string) ([]listedPackage, error) {
	cmdArgs := append([]string{"list", "-json"}, patterns...)
	cmd := exec.Command("go", cmdArgs...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return nil, fmt.Errorf("go list: %w", err)
		}
		return nil, fmt.Errorf("go list: %w: %s", err, msg)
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

func evaluatePackages(pkgs []listedPackage) []packageResult {
	results := make([]packageResult, 0, len(pkgs))
	for _, p := range pkgs {
		results = append(results, evaluatePackage(p))
	}
	return results
}

func evaluatePackage(p listedPackage) packageResult {
	hasNonTest := len(p.GoFiles) > 0 || len(p.CgoFiles) > 0
	if hasNonTest {
		kind := "library"
		if p.Name == "main" {
			kind = "main"
		}
		return validateSynopsis(p.ImportPath, kind, p.Doc)
	}

	syn, err := testOnlySynopsis(p)
	if err != nil {
		return packageResult{
			ImportPath: p.ImportPath,
			Kind:       "test-only",
			Err:        err.Error(),
		}
	}
	return validateSynopsis(p.ImportPath, "test-only", syn)
}

func validateSynopsis(importPath, kind, raw string) packageResult {
	syn := strings.TrimSpace(raw)
	if syn == "" {
		return packageResult{
			ImportPath: importPath,
			Kind:       kind,
			Err:        "missing attached package comment (ensure no blank line separates '// Package ...' from the 'package' clause)",
		}
	}
	return packageResult{
		ImportPath: importPath,
		Kind:       kind,
		Synopsis:   syn,
	}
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

func printTable(w io.Writer, results []packageResult) {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "PACKAGE\tKIND\tSYNOPSIS")
	for _, r := range results {
		syn := r.Synopsis
		if r.Err != "" {
			syn = "MISSING: " + r.Err
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", r.ImportPath, r.Kind, syn)
	}
	_ = tw.Flush()
}
