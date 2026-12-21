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

package tools

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	adkagent "google.golang.org/adk/v2/agent"

	"github.com/go-steer/core-agent/v3/pkg/childenv"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

// A command that never starts leaves the reason in its stderr, so the bash
// tool's result says why rather than only exiting -1. A command that starts
// and fails gets no such note.
func TestRunToolChildReportsWhyACommandDidNotStart(t *testing.T) {
	var stderr strings.Builder
	cmd := exec.Command("/nonexistent/program")
	cmd.Stderr = &stderr
	if err := runToolChild(cmd, false, false); err == nil {
		t.Fatal("a missing program started")
	}
	if !strings.Contains(stderr.String(), "did not start") || !strings.Contains(stderr.String(), "/nonexistent/program") {
		t.Errorf("stderr %q; want the reason the command didn't start", stderr.String())
	}

	stderr.Reset()
	ran := exec.Command("/bin/sh", "-c", "exit 3")
	ran.Stderr = &stderr
	if err := runToolChild(ran, false, false); err == nil {
		t.Fatal("exit 3 reported success")
	}
	if strings.Contains(stderr.String(), "did not start") {
		t.Errorf("a command that ran and failed got a start note: %q", stderr.String())
	}
}

// When safety.sandbox.scope_children is enabled and Landlock is unavailable:
// - mode="enforce" fails closed with ErrSandboxUnavailable (and never runs cmd);
// - mode="auto" warns once and falls back to running cmd unscoped.
func TestRunToolChild_ScopeUnsupportedEnforceVsAuto(t *testing.T) {
	orig := startScopedFunc
	t.Cleanup(func() { startScopedFunc = orig })
	startScopedFunc = func(*exec.Cmd) error { return childenv.ErrScopeUnsupported }

	// Enforce mode fails closed without starting the process.
	var stderr strings.Builder
	enforcedCmd := exec.Command("/bin/sh", "-c", "echo ran")
	enforcedCmd.Stderr = &stderr
	err := runToolChild(enforcedCmd, true, true)
	if !errors.Is(err, permissions.ErrSandboxUnavailable) || !errors.Is(err, childenv.ErrScopeUnsupported) {
		t.Fatalf("enforce runToolChild = %v, want ErrSandboxUnavailable wrapping ErrScopeUnsupported", err)
	}
	if enforcedCmd.Process != nil {
		t.Errorf("enforce mode started the process unscoped")
	}

	// Auto mode falls back to running unscoped.
	var stdout strings.Builder
	autoCmd := exec.Command("/bin/sh", "-c", "echo ran")
	autoCmd.Stdout = &stdout
	if err := runToolChild(autoCmd, true, false); err != nil {
		t.Fatalf("auto runToolChild = %v, want nil fallback", err)
	}
	if strings.TrimSpace(stdout.String()) != "ran" {
		t.Errorf("auto fallback stdout = %q, want %q", stdout.String(), "ran")
	}

	// End-to-end through bashFunc: enforce mode with scope_children returns an error.
	cfg := config.DefaultConfig()
	cfg.Safety.EnsureSandbox().Mode = config.SandboxModeEnforce
	cfg.Safety.EnsureSandbox().ScopeChildren = true
	gate := permissions.New(permissions.Options{
		Mode: permissions.ModeYolo,
		Sandbox: config.SandboxConfig{
			Mode:   config.SandboxModeAuto,
			Driver: config.SandboxDriverPolicy,
		},
	})
	_, toolErr := bashFunc(gate, cfg)(adkagent.Context(nil), bashArgs{Command: "echo should-not-run"})
	if !errors.Is(toolErr, permissions.ErrSandboxUnavailable) || !errors.Is(toolErr, childenv.ErrScopeUnsupported) {
		t.Fatalf("bashFunc(enforce+scope_children, unsupported) err = %v, want ErrSandboxUnavailable wrapping ErrScopeUnsupported", toolErr)
	}
}
