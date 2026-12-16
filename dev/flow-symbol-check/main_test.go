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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupFixtureModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/testmod\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "pkg", "alpha", "alpha.go"), `// Package alpha provides alpha helpers.
package alpha

// Gate authorizes actions.
type Gate struct {
	Mode string
}

// Check validates a request.
func (g *Gate) Check() error { return nil }

// FromConfig builds a Gate.
func FromConfig() *Gate { return &Gate{} }
`)
	writeFile(t, filepath.Join(dir, "pkg", "dup1", "dup.go"), `// Package dup is copy one.
package dup

// One is exported.
func One() {}
`)
	writeFile(t, filepath.Join(dir, "pkg", "dup2", "dup.go"), `// Package dup is copy two.
package dup

// Two is exported.
func Two() {}
`)
	return dir
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestRunValidWalkthroughPasses(t *testing.T) {
	dir := setupFixtureModule(t)
	writeFile(t, filepath.Join(dir, "docs", "flows", "sample.md"), `# Sample flow

Calls `+"`alpha.FromConfig`"+`, then `+"`alpha.Gate.Check`"+`, `+"`(*alpha.Gate).Check`"+`, checks `+"`alpha.Gate.Mode`"+`,
uses `+"`net/http.Client`"+` and `+"`(*net/http.Client).Do`"+`,
and qualifies `+"`pkg/dup1.One`"+` and `+"`pkg/dup2.Two`"+`.

Ignores filenames like `+"`config.json`"+`, `+"`main.go`"+`, flags like `+"`--serve`"+`,
and URLs like `+"`https://example.com/foo/bar.Baz`"+`, while resolving stdlib symbols like `+"`context.WithoutCancel`"+`.

`+"```go"+`
// Fenced code blocks are ignored even with fake symbols:
alpha.DoesNotExist()
`+"```"+`
`)

	var stdout, stderr bytes.Buffer
	code := run([]string{"-dir", dir}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "9 symbol references") {
		t.Fatalf("unexpected stdout: %s", stdout.String())
	}
}

func TestRunPrintMode(t *testing.T) {
	dir := setupFixtureModule(t)
	writeFile(t, filepath.Join(dir, "docs", "flows", "sample.md"), "Calls `alpha.FromConfig`.\n")

	var stdout, stderr bytes.Buffer
	code := run([]string{"-dir", dir, "--print"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d\nstderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "example.com/testmod/pkg/alpha.FromConfig") {
		t.Fatalf("expected resolved target in --print output, got:\n%s", stdout.String())
	}
}

func TestRunFailsOnRenamedOrMissingSymbol(t *testing.T) {
	dir := setupFixtureModule(t)
	writeFile(t, filepath.Join(dir, "docs", "flows", "broken.md"), "Calls `alpha.RenamedFunc`.\n")

	var stdout, stderr bytes.Buffer
	code := run([]string{"-dir", dir}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1, got %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "alpha.RenamedFunc") {
		t.Fatalf("expected missing symbol in stderr, got:\n%s", stderr.String())
	}
}

func TestRunFailsOnAmbiguousShortPackageName(t *testing.T) {
	dir := setupFixtureModule(t)
	writeFile(t, filepath.Join(dir, "docs", "flows", "ambiguous.md"), "Calls `dup.One`.\n")

	var stdout, stderr bytes.Buffer
	code := run([]string{"-dir", dir}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1, got %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "ambiguous package name") {
		t.Fatalf("expected ambiguity error in stderr, got:\n%s", stderr.String())
	}
}

func TestRunFailsOnUnknownRepoRelativePackage(t *testing.T) {
	dir := setupFixtureModule(t)
	writeFile(t, filepath.Join(dir, "docs", "flows", "unknown.md"), "Calls `pkg/missing.Func`.\n")

	var stdout, stderr bytes.Buffer
	code := run([]string{"-dir", dir}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1, got %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "unknown package path") {
		t.Fatalf("expected unknown package error in stderr, got:\n%s", stderr.String())
	}
}

func TestRunFailsOnUnknownShortPackageName(t *testing.T) {
	dir := setupFixtureModule(t)
	writeFile(t, filepath.Join(dir, "docs", "flows", "renamed.md"), "Calls `missingpkg.Func`.\n")

	var stdout, stderr bytes.Buffer
	code := run([]string{"-dir", dir}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1, got %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "unknown package") {
		t.Fatalf("expected unknown package error in stderr, got:\n%s", stderr.String())
	}
}

func TestRunFailsOnWrongCaseSymbol(t *testing.T) {
	dir := setupFixtureModule(t)
	writeFile(t, filepath.Join(dir, "docs", "flows", "wrongcase.md"), "Calls `alpha.Fromconfig` and `alpha.Gate.check`.\n")

	var stdout, stderr bytes.Buffer
	code := run([]string{"-dir", dir}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1, got %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "alpha.Fromconfig") || !strings.Contains(stderr.String(), "alpha.Gate.check") {
		t.Fatalf("expected both wrong-case symbols in stderr, got:\n%s", stderr.String())
	}
}

func TestRunFailsOnInvalidStdlibSubpackageAndPointerReceiver(t *testing.T) {
	dir := setupFixtureModule(t)
	writeFile(t, filepath.Join(dir, "docs", "flows", "subpkg.md"), "Calls `net/http.NonExistent`, `io/fs.Bogus`, `bogus/subpkg.Foo`, and `(*alpha.Gate).NonExistent`.\n")

	var stdout, stderr bytes.Buffer
	code := run([]string{"-dir", dir}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1, got %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}
	for _, want := range []string{"net/http.NonExistent", "io/fs.Bogus", "bogus/subpkg.Foo", "alpha.Gate.NonExistent"} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("expected %q in stderr, got:\n%s", want, stderr.String())
		}
	}
}

func TestRunFailsOnWalkthroughWithZeroSymbols(t *testing.T) {
	dir := setupFixtureModule(t)
	writeFile(t, filepath.Join(dir, "docs", "flows", "empty.md"), "# Empty\n\nNo symbols here.\n")

	var stdout, stderr bytes.Buffer
	code := run([]string{"-dir", dir}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1, got %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "0 named Go symbols") {
		t.Fatalf("expected empty walkthrough error in stderr, got:\n%s", stderr.String())
	}
}

func TestRunFailsWhenNoWalkthroughFilesExist(t *testing.T) {
	dir := setupFixtureModule(t)

	var stdout, stderr bytes.Buffer
	code := run([]string{"-dir", dir}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1, got %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "no walkthrough files found") {
		t.Fatalf("expected missing files error in stderr, got:\n%s", stderr.String())
	}
}
