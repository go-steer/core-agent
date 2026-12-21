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

//go:build linux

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

// reachParentFd is a command that reports whether it could follow the
// link to its parent's (this test process's) stdout through /proc.
const reachParentFd = `readlink /proc/$PPID/fd/1 >/dev/null 2>&1 && echo REACHED || echo DENIED`

// With safety.sandbox.scope_children set, a bash command can't reach the
// agent's /proc fds, though the agent is dumpable here; with it unset, the
// same command can, which shows the check isn't failing for another reason.
func TestBash_ScopeChildrenKeepsCommandsFromTheAgentsFds(t *testing.T) {
	probe := exec.Command("/bin/true")
	if err := childenv.StartScoped(probe); errors.Is(err, childenv.ErrScopeUnsupported) {
		t.Skip("Landlock not available")
	} else if err == nil {
		_ = probe.Wait()
	}
	run := func(scope bool) string {
		cfg := config.DefaultConfig()
		cfg.Safety.EnsureSandbox().ScopeChildren = scope
		// A gate built without the config's sandbox (driver=policy so bwrap's
		// PID namespace doesn't replace $PPID before Landlock is tested).
		gate := permissions.New(permissions.Options{
			Mode:    permissions.ModeYolo,
			Sandbox: config.SandboxConfig{Driver: config.SandboxDriverPolicy},
		})
		res, err := bashFunc(gate, cfg)(adkagent.Context(nil), bashArgs{Command: reachParentFd})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(res.Stdout)
	}
	if got := run(false); got != "REACHED" {
		t.Fatalf("control: an unscoped command reported %q; want REACHED, or this test proves nothing", got)
	}
	if got := run(true); got != "DENIED" {
		t.Errorf("a scoped command reported %q; want DENIED", got)
	}
}

// The bash tool takes scope_children from the gate's sandbox, the way it
// takes the sandbox's other settings: a gate configured with it scopes
// commands even when the tool's config doesn't set it, and sandbox mode
// "off" turns it off.
func TestBash_ScopeChildrenComesFromTheGate(t *testing.T) {
	probe := exec.Command("/bin/true")
	if err := childenv.StartScoped(probe); errors.Is(err, childenv.ErrScopeUnsupported) {
		t.Skip("Landlock not available")
	} else if err == nil {
		_ = probe.Wait()
	}
	run := func(sb config.SandboxConfig) string {
		gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo, Sandbox: sb})
		res, err := bashFunc(gate, config.DefaultConfig())(adkagent.Context(nil), bashArgs{Command: reachParentFd})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(res.Stdout)
	}
	if got := run(config.SandboxConfig{Driver: config.SandboxDriverPolicy, ScopeChildren: true}); got != "DENIED" {
		t.Errorf("a gate with scope_children: the command reported %q; want DENIED", got)
	}
	if got := run(config.SandboxConfig{Driver: config.SandboxDriverPolicy, ScopeChildren: true, Mode: config.SandboxModeOff}); got != "REACHED" {
		t.Errorf("sandbox mode off: the command reported %q; want REACHED", got)
	}
	// The config's mode off wins over a gate that asks.
	cfg := config.DefaultConfig()
	cfg.Safety.EnsureSandbox().Mode = config.SandboxModeOff
	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo, Sandbox: config.SandboxConfig{Driver: config.SandboxDriverPolicy, ScopeChildren: true}})
	res, err := bashFunc(gate, cfg)(adkagent.Context(nil), bashArgs{Command: reachParentFd})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(res.Stdout); got != "REACHED" {
		t.Errorf("config mode off with a scoping gate: the command reported %q; want REACHED", got)
	}
}
