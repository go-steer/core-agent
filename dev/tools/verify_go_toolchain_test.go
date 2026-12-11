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

package tools_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func localGoVersion(t *testing.T) string {
	t.Helper()
	cmd := exec.Command("go", "env", "GOVERSION")
	cmd.Dir = t.TempDir()
	cmd.Env = append(cleanGitEnv(), "GOTOOLCHAIN=local")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go env GOVERSION: %v\n%s", err, out)
	}
	ver := strings.TrimPrefix(strings.TrimSpace(string(out)), "go")
	if idx := strings.Index(ver, "-X:"); idx >= 0 {
		ver = ver[:idx]
	} else if idx := strings.Index(ver, " X:"); idx >= 0 {
		ver = ver[:idx]
	}
	if ver == "" {
		t.Fatal("go env GOVERSION returned empty string")
	}
	return ver
}

func buildTestBinary(t *testing.T, dir, outPath, pkg string, extraEnv []string, extraArgs ...string) {
	t.Helper()
	args := append([]string{"build", "-ldflags", "-s -w", "-trimpath"}, extraArgs...)
	args = append(args, "-o", outPath, pkg)
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(cleanGitEnv(),
		"GOTOOLCHAIN=local",
		"CGO_ENABLED=0",
		"GOFLAGS=",
		"GOWORK=off",
		"GOOS=",
		"GOARCH=",
		"GOEXPERIMENT=",
	)
	cmd.Env = append(cmd.Env, extraEnv...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go %v in %s: %v\n%s", args, dir, err, stderr.String())
	}
}

func writeFakeGovulncheck(t *testing.T, binDir, payload string) (captureFile, payloadFile string) {
	t.Helper()
	captureFile = filepath.Join(binDir, "capture.txt")
	payloadFile = filepath.Join(binDir, "payload.json")
	writeFile(t, payloadFile, payload, 0o644)
	const script = "#!/usr/bin/env bash\n" +
		"set -euo pipefail\n" +
		"{\n" +
		"  printf 'ARGS=%s\\n' \"$*\"\n" +
		"  printf 'GOTOOLCHAIN=%s\\n' \"${GOTOOLCHAIN:-}\"\n" +
		"  printf 'GOVERSION=%s\\n' \"${GOVERSION:-}\"\n" +
		"  printf 'GOFLAGS=%s\\n' \"${GOFLAGS:-}\"\n" +
		"  printf 'GOWORK=%s\\n' \"${GOWORK:-}\"\n" +
		"  printf 'GOOS=%s\\n' \"${GOOS:-}\"\n" +
		"  printf 'GOARCH=%s\\n' \"${GOARCH:-}\"\n" +
		"  printf 'CGO_ENABLED=%s\\n' \"${CGO_ENABLED:-}\"\n" +
		"  printf 'GOEXPERIMENT=%s\\n' \"${GOEXPERIMENT:-}\"\n" +
		"} > \"$FAKE_CAPTURE_FILE\"\n" +
		"cat \"$FAKE_PAYLOAD_FILE\"\n" +
		"exit \"${FAKE_EXIT_CODE:-0}\"\n"
	writeFile(t, filepath.Join(binDir, "govulncheck"), script, 0o755)
	return captureFile, payloadFile
}

func fakeEnv(binDir, captureFile, payloadFile string, extra ...string) []string {
	env := []string{
		"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FAKE_CAPTURE_FILE=" + captureFile,
		"FAKE_PAYLOAD_FILE=" + payloadFile,
	}
	return append(env, extra...)
}

func setupVerifyBinaryRepo(t *testing.T, goVer string, buildEnv []string, buildArgs ...string) (string, string) {
	t.Helper()
	tmp := evalPath(t, t.TempDir())
	repo := filepath.Join(tmp, "repo")
	initGitRepo(t, repo)
	copyTool(t, repo, "common.sh")
	copyTool(t, repo, "verify-go-toolchain")
	writeFile(t, filepath.Join(repo, "go.mod"), "module example.com/demo\n\ngo "+goVer+"\n", 0o644)
	writeFile(t, filepath.Join(repo, "cmd", "app", "main.go"), "package main\n\nfunc main() {}\n", 0o644)
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-qm", "init demo")

	binPath := filepath.Join(tmp, "app")
	buildTestBinary(t, repo, binPath, "./cmd/app", buildEnv, buildArgs...)
	return repo, binPath
}

func readCapture(t *testing.T, captureFile string) string {
	t.Helper()
	data, err := os.ReadFile(captureFile)
	if err != nil {
		t.Fatalf("read capture file: %v", err)
	}
	return string(data)
}

func TestVerifyGoToolchainBinary(t *testing.T) {
	t.Parallel()
	goVer := localGoVersion(t)

	t.Run("ignores_non_symbol_stdlib_findings_and_isolates_ambient_env", func(t *testing.T) {
		t.Parallel()
		repo, binPath := setupVerifyBinaryRepo(t, goVer, nil, "-tags", "extra")
		// Drop a real go.work alongside the repo to verify GOWORK=off prevents
		// multi-module `go list -m` failure and workspace graph skew.
		other := filepath.Join(filepath.Dir(repo), "other")
		writeFile(t, filepath.Join(other, "go.mod"), "module example.com/other\n\ngo "+goVer+"\n", 0o644)
		goWork := filepath.Join(filepath.Dir(repo), "go.work")
		writeFile(t, goWork, "go "+goVer+"\n\nuse (\n\t./repo\n\t./other\n)\n", 0o644)

		binDir := filepath.Join(t.TempDir(), "bin")
		payload := strings.Join([]string{
			`{"config":{"protocol_version":"v1.0.0","go_version":"go` + goVer + `"}}`,
			`{"finding":{"osv":"GO-2026-7038","fixed_version":"v1.27.5","trace":[{"module":"stdlib","version":"v` + goVer + `"}]}}`,
			`{"finding":{"osv":"GO-2026-9001","trace":[{"module":"stdlib","version":"v` + goVer + `","package":"net/http"}]}}`,
			`{"finding":{"osv":"GO-2026-9002","trace":[{"module":"github.com/example/dep","version":"v1.0.0","package":"github.com/example/dep","function":"Handle"},{"module":"stdlib","version":"v` + goVer + `","package":"net/http","function":"ServeHTTP"}]}}`,
		}, "\n") + "\n"
		capFile, payFile := writeFakeGovulncheck(t, binDir, payload)

		env := fakeEnv(binDir, capFile, payFile,
			"GOEXPERIMENT=jsonv2",
			"GOVERSION=go1.0.0",
			"GOFLAGS=-json -tags=poison",
			"GOWORK="+goWork,
		)
		out, stderr, err := runBash(t, repo, env, "dev/tools/verify-go-toolchain", "--binary", binPath)
		if err != nil {
			t.Fatalf("verify-go-toolchain --binary failed: %v\nstdout: %s\nstderr: %s", err, out, stderr)
		}
		if !strings.Contains(out, "no reachable stdlib advisories") {
			t.Errorf("unexpected stdout: %q", out)
		}

		captured := readCapture(t, capFile)
		for _, want := range []string{
			"ARGS=-format=json -mode=source -tags extra ./cmd/app",
			"GOTOOLCHAIN=go" + goVer,
			"GOVERSION=go" + goVer,
			"GOFLAGS=\n",
			"GOWORK=off\n",
			"GOOS=" + runtime.GOOS,
			"GOARCH=" + runtime.GOARCH,
			"CGO_ENABLED=0",
			"GOEXPERIMENT=\n",
		} {
			if !strings.Contains(captured, want) {
				t.Errorf("captured govulncheck invocation missing %q\ngot:\n%s", want, captured)
			}
		}
	})

	t.Run("replays_goexperiment_with_clean_goversion", func(t *testing.T) {
		t.Parallel()
		repo, binPath := setupVerifyBinaryRepo(t, goVer, []string{"GOEXPERIMENT=arenas"})
		binDir := filepath.Join(t.TempDir(), "bin")
		payload := `{"config":{"protocol_version":"v1.0.0","go_version":"go` + goVer + `"}}` + "\n"
		capFile, payFile := writeFakeGovulncheck(t, binDir, payload)

		env := fakeEnv(binDir, capFile, payFile)
		out, stderr, err := runBash(t, repo, env, "dev/tools/verify-go-toolchain", "--binary", binPath)
		if err != nil {
			t.Fatalf("verify-go-toolchain --binary (GOEXPERIMENT) failed: %v\nstdout: %s\nstderr: %s", err, out, stderr)
		}
		captured := readCapture(t, capFile)
		for _, want := range []string{
			"GOTOOLCHAIN=go" + goVer + "\n",
			"GOVERSION=go" + goVer + "\n",
			"GOEXPERIMENT=arenas\n",
		} {
			if !strings.Contains(captured, want) {
				t.Errorf("captured govulncheck invocation missing %q\ngot:\n%s", want, captured)
			}
		}
	})

	t.Run("root_main_package_and_relative_binary_from_subdir", func(t *testing.T) {
		t.Parallel()
		tmp := evalPath(t, t.TempDir())
		repo := filepath.Join(tmp, "repo")
		initGitRepo(t, repo)
		copyTool(t, repo, "common.sh")
		copyTool(t, repo, "verify-go-toolchain")
		writeFile(t, filepath.Join(repo, "go.mod"), "module example.com/rootapp\n\ngo "+goVer+"\n", 0o644)
		writeFile(t, filepath.Join(repo, "main.go"), "package main\n\nfunc main() {}\n", 0o644)
		subDir := filepath.Join(repo, "sub", "dir")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatal(err)
		}
		buildTestBinary(t, repo, filepath.Join(subDir, "localbin"), ".", nil)

		binDir := filepath.Join(t.TempDir(), "bin")
		payload := `{"config":{"protocol_version":"v1.0.0","go_version":"go` + goVer + `"}}` + "\n"
		capFile, payFile := writeFakeGovulncheck(t, binDir, payload)

		env := fakeEnv(binDir, capFile, payFile)
		_, stderr, err := runBash(t, subDir, env, "../../dev/tools/verify-go-toolchain", "--binary", "./localbin")
		if err != nil {
			t.Fatalf("relative --binary from subdir failed: %v\nstderr: %s", err, stderr)
		}
		captured := readCapture(t, capFile)
		if !strings.Contains(captured, "ARGS=-format=json -mode=source .\n") {
			t.Errorf("expected root package '.', got:\n%s", captured)
		}
	})

	t.Run("fails_on_reachable_stdlib_symbol_finding", func(t *testing.T) {
		t.Parallel()
		repo, binPath := setupVerifyBinaryRepo(t, goVer, nil)
		binDir := filepath.Join(t.TempDir(), "bin")
		payload := strings.Join([]string{
			`{"config":{"protocol_version":"v1.0.0","go_version":"go` + goVer + `"}}`,
			`{"finding":{"osv":"GO-2026-9999","trace":[{"module":"stdlib","version":"v` + goVer + `","package":"encoding/json","function":"Unmarshal"},{"module":"example.com/demo","package":"example.com/demo/cmd/app","function":"main"}]}}`,
		}, "\n") + "\n"
		capFile, payFile := writeFakeGovulncheck(t, binDir, payload)

		_, stderr, err := runBash(t, repo, fakeEnv(binDir, capFile, payFile), "dev/tools/verify-go-toolchain", "--binary", binPath)
		if err == nil {
			t.Fatal("expected verify-go-toolchain --binary to fail on reachable stdlib symbol finding")
		}
		if !strings.Contains(stderr, "https://pkg.go.dev/vuln/GO-2026-9999") {
			t.Errorf("stderr missing advisory URL:\n%s", stderr)
		}
	})
}

func TestVerifyGoToolchainBinary_FailClosed(t *testing.T) {
	t.Parallel()
	goVer := localGoVersion(t)

	t.Run("mismatched_config_go_version", func(t *testing.T) {
		t.Parallel()
		repo, binPath := setupVerifyBinaryRepo(t, goVer, nil)
		binDir := filepath.Join(t.TempDir(), "bin")
		capFile, payFile := writeFakeGovulncheck(t, binDir, `{"config":{"protocol_version":"v1.0.0","go_version":"go9.9.9"}}`+"\n")

		_, stderr, err := runBash(t, repo, fakeEnv(binDir, capFile, payFile), "dev/tools/verify-go-toolchain", "--binary", binPath)
		if err == nil {
			t.Fatal("expected failure on mismatched config.go_version")
		}
		if !strings.Contains(stderr, "reported go_version 'go9.9.9'") {
			t.Errorf("stderr missing go_version mismatch diagnostic:\n%s", stderr)
		}
	})

	t.Run("empty_output", func(t *testing.T) {
		t.Parallel()
		repo, binPath := setupVerifyBinaryRepo(t, goVer, nil)
		binDir := filepath.Join(t.TempDir(), "bin")
		capFile, payFile := writeFakeGovulncheck(t, binDir, "")

		_, stderr, err := runBash(t, repo, fakeEnv(binDir, capFile, payFile), "dev/tools/verify-go-toolchain", "--binary", binPath)
		if err == nil {
			t.Fatal("expected failure on empty govulncheck output")
		}
		if !strings.Contains(stderr, "empty output") {
			t.Errorf("stderr missing empty-output diagnostic:\n%s", stderr)
		}
	})

	t.Run("invalid_json", func(t *testing.T) {
		t.Parallel()
		repo, binPath := setupVerifyBinaryRepo(t, goVer, nil)
		binDir := filepath.Join(t.TempDir(), "bin")
		capFile, payFile := writeFakeGovulncheck(t, binDir, "not-json\n")

		if _, _, err := runBash(t, repo, fakeEnv(binDir, capFile, payFile), "dev/tools/verify-go-toolchain", "--binary", binPath); err == nil {
			t.Fatal("expected failure on invalid JSON output")
		}
	})

	t.Run("nonzero_govulncheck_exit", func(t *testing.T) {
		t.Parallel()
		repo, binPath := setupVerifyBinaryRepo(t, goVer, nil)
		binDir := filepath.Join(t.TempDir(), "bin")
		payload := `{"config":{"protocol_version":"v1.0.0","go_version":"go` + goVer + `"}}` + "\n"
		capFile, payFile := writeFakeGovulncheck(t, binDir, payload)

		env := fakeEnv(binDir, capFile, payFile, "FAKE_EXIT_CODE=1")
		if _, _, err := runBash(t, repo, env, "dev/tools/verify-go-toolchain", "--binary", binPath); err == nil {
			t.Fatal("expected failure when govulncheck exits non-zero")
		}
	})

	t.Run("foreign_module_binary", func(t *testing.T) {
		t.Parallel()
		repo, _ := setupVerifyBinaryRepo(t, goVer, nil)
		other := filepath.Join(evalPath(t, t.TempDir()), "other")
		writeFile(t, filepath.Join(other, "go.mod"), "module example.com/other\n\ngo "+goVer+"\n", 0o644)
		writeFile(t, filepath.Join(other, "cmd", "other", "main.go"), "package main\n\nfunc main() {}\n", 0o644)
		otherBin := filepath.Join(other, "other")
		buildTestBinary(t, other, otherBin, "./cmd/other", nil)

		_, stderr, err := runBash(t, repo, nil, "dev/tools/verify-go-toolchain", "--binary", otherBin)
		if err == nil {
			t.Fatal("expected foreign-module binary to be rejected")
		}
		if !strings.Contains(stderr, "not built from this module") {
			t.Errorf("stderr missing module-mismatch diagnostic:\n%s", stderr)
		}
	})

	t.Run("wrong_toolchain_version", func(t *testing.T) {
		t.Parallel()
		repo, binPath := setupVerifyBinaryRepo(t, goVer, nil)
		writeFile(t, filepath.Join(repo, "go.mod"), "module example.com/demo\n\ngo "+goVer+"\n\ntoolchain go1.99.0\n", 0o644)

		_, stderr, err := runBash(t, repo, []string{"GOTOOLCHAIN=local"}, "dev/tools/verify-go-toolchain", "--binary", binPath)
		if err == nil {
			t.Fatal("expected mismatched Go toolchain to be rejected")
		}
		if !strings.Contains(stderr, "built with the wrong Go") {
			t.Errorf("stderr missing toolchain-mismatch diagnostic:\n%s", stderr)
		}
	})

	t.Run("stale_commit_binary", func(t *testing.T) {
		t.Parallel()
		repo, binPath := setupVerifyBinaryRepo(t, goVer, nil)
		writeFile(t, filepath.Join(repo, "README.md"), "later commit\n", 0o644)
		runGit(t, repo, "add", "README.md")
		runGit(t, repo, "commit", "-qm", "advance HEAD")

		_, stderr, err := runBash(t, repo, nil, "dev/tools/verify-go-toolchain", "--binary", binPath)
		if err == nil {
			t.Fatal("expected binary built from an earlier commit to be rejected")
		}
		if !strings.Contains(stderr, "built from a different commit") {
			t.Errorf("stderr missing commit-mismatch diagnostic:\n%s", stderr)
		}
	})

	t.Run("missing_binary_arg_exits_2", func(t *testing.T) {
		t.Parallel()
		repo, _ := setupVerifyBinaryRepo(t, goVer, nil)
		_, stderr, err := runBash(t, repo, nil, "dev/tools/verify-go-toolchain", "--binary")
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
			t.Fatalf("expected exit code 2, got err=%v\nstderr: %s", err, stderr)
		}
		if !strings.Contains(stderr, "--binary needs a path") {
			t.Errorf("stderr missing usage diagnostic:\n%s", stderr)
		}
	})
}
