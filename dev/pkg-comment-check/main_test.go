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

func writeModuleFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

func TestRunAllValidPackages(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeModuleFile(t, dir, "go.mod", "module example.com/testmod\n\ngo 1.24\n")
	writeModuleFile(t, dir, "lib/lib.go", "// Copyright 2026 Google LLC\n\n// Package lib provides library helpers.\npackage lib\n")
	writeModuleFile(t, dir, "cmd/app/main.go", "// Command app runs the example binary.\npackage main\n\nfunc main() {}\n")
	writeModuleFile(t, dir, "testonly/internal_test.go", "// Copyright 2026 Google LLC\n\n// Package testonly validates internal test fixtures.\npackage testonly\n\nimport \"testing\"\n\nfunc TestOK(t *testing.T) {}\n")
	writeModuleFile(t, dir, "xtestonly/ext_test.go", "// Copyright 2026 Google LLC\n\n// Package xtestonly_test validates external test fixtures.\npackage xtestonly_test\n\nimport \"testing\"\n\nfunc TestOK(t *testing.T) {}\n")

	var stdout, stderr bytes.Buffer
	code := run([]string{"-dir", dir}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "ok: 4 packages have attached package comments") {
		t.Errorf("unexpected stdout: %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"-dir", dir, "--print"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected --print exit 0, got %d\nstderr:\n%s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"example.com/testmod/cmd/app",
		"main",
		"Command app runs the example binary.",
		"example.com/testmod/lib",
		"library",
		"Package lib provides library helpers.",
		"example.com/testmod/testonly",
		"test-only",
		"Package testonly validates internal test fixtures.",
		"example.com/testmod/xtestonly",
		"Package xtestonly_test validates external test fixtures.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("--print output missing %q:\n%s", want, out)
		}
	}
}

func TestRunDetectsMissingDetachedAndLicenseComments(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeModuleFile(t, dir, "go.mod", "module example.com/failmod\n\ngo 1.24\n")
	writeModuleFile(t, dir, "good/good.go", "// Package good has a valid comment.\npackage good\n")
	writeModuleFile(t, dir, "missing/missing.go", "// Copyright 2026 Google LLC\n\npackage missing\n")
	writeModuleFile(t, dir, "detached/detached.go", "// Package detached is separated by a blank line.\n\npackage detached\n")
	writeModuleFile(t, dir, "license/license.go", "// Copyright 2026 Google LLC\npackage license\n")
	writeModuleFile(t, dir, "testmissing/a_test.go", "// Copyright 2026 Google LLC\n\npackage testmissing_test\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n")
	writeModuleFile(t, dir, "testdetached/a_test.go", "// Package testdetached is separated by a blank line.\n\npackage testdetached\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n")
	writeModuleFile(t, dir, "testlicense/a_test.go", "// Copyright 2026 Google LLC\npackage testlicense_test\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n")
	writeModuleFile(t, dir, "nontestwithcommentintest/code.go", "package nontestwithcommentintest\n")
	writeModuleFile(t, dir, "nontestwithcommentintest/code_test.go", "// Package nontestwithcommentintest should not satisfy a non-test package.\npackage nontestwithcommentintest\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n")

	var stdout, stderr bytes.Buffer
	code := run([]string{"-dir", dir}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1, got %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}

	errOut := stderr.String()
	if strings.Contains(errOut, "example.com/failmod/good") {
		t.Errorf("valid package 'good' should not fail:\n%s", errOut)
	}
	for _, want := range []string{
		"7 of 8 packages missing an attached package comment",
		"example.com/failmod/missing (library)",
		"example.com/failmod/detached (library)",
		"example.com/failmod/license (library)",
		"example.com/failmod/testmissing (test-only)",
		"example.com/failmod/testdetached (test-only)",
		"example.com/failmod/testlicense (test-only)",
		"example.com/failmod/nontestwithcommentintest (library)",
	} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr missing %q:\n%s", want, errOut)
		}
	}
}

func TestRunFailsOnZeroMatchedPackages(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeModuleFile(t, dir, "go.mod", "module example.com/emptymod\n\ngo 1.24\n")

	var stdout, stderr bytes.Buffer
	code := run([]string{"-dir", dir}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1 on 0 matched packages, got %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "matched 0 packages") {
		t.Errorf("expected 'matched 0 packages' in stderr, got:\n%s", stderr.String())
	}
}
