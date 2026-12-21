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
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"sync"

	"github.com/go-steer/core-agent/v3/pkg/childenv"
	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

// startScopedFunc starts a Landlock-scoped child process; overridden in tests.
var startScopedFunc = childenv.StartScoped

// scopeBashChildren reports whether a bash command starts scoped
// (safety.sandbox.scope_children): when the tool's config or the gate's
// sandbox asks for it, unless either one has sandboxing off. See
// Gate.ScopeBashChildren.
func scopeBashChildren(ctx context.Context, gate *permissions.Gate, cfg *config.Config) bool {
	requested := false
	if cfg != nil {
		sb := cfg.Safety.SandboxConfig()
		if sb.Mode == config.SandboxModeOff {
			return false
		}
		requested = sb.ScopeChildren
	}
	return gate.ScopeBashChildren(ctx, requested)
}

// sandboxEnforced reports whether safety.sandbox.mode is "enforce" on either
// the tool's config or the active (session) permission gate.
func sandboxEnforced(ctx context.Context, gate *permissions.Gate, cfg *config.Config) bool {
	if cfg != nil && strings.TrimSpace(cfg.Safety.SandboxConfig().Mode) == config.SandboxModeEnforce {
		return true
	}
	if gate != nil {
		if sb := gate.ResolveSessionGate(ctx).Sandbox(); sb != nil && sb.Mode() == config.SandboxModeEnforce {
			return true
		}
	}
	return false
}

// scopeUnsupportedOnce limits the "can't scope" warning to one per process.
var scopeUnsupportedOnce sync.Once

// runToolChild runs cmd, in a process scope of its own when scope is set
// (safety.sandbox.scope_children, childenv.StartScoped). Where the system
// can't scope a child, it warns once and runs cmd unscoped in auto mode, or
// fails closed with ErrSandboxUnavailable when enforce is true. Any other
// failure to scope fails the command rather than running it unscoped
// (StartScoped's error, or the helper exiting 126).
//
// When cmd never starts, the reason is written to cmd.Stderr, so the tool's
// result says why the command failed rather than only exiting -1.
func runToolChild(cmd *exec.Cmd, scope, enforce bool) error {
	err := startAndWait(cmd, scope, enforce)
	if err != nil && cmd.Process == nil && cmd.Stderr != nil {
		_, _ = fmt.Fprintf(cmd.Stderr, "core-agent: the command did not start: %v\n", err)
	}
	return err
}

// startAndWait is runToolChild without the reporting.
func startAndWait(cmd *exec.Cmd, scope, enforce bool) error {
	if !scope {
		return cmd.Run()
	}
	err := startScopedFunc(cmd)
	if errors.Is(err, childenv.ErrScopeUnsupported) {
		if enforce {
			return fmt.Errorf("%w: safety.sandbox.scope_children requires Landlock ABI 2+ in %q mode: %w",
				permissions.ErrSandboxUnavailable, config.SandboxModeEnforce, err)
		}
		scopeUnsupportedOnce.Do(func() {
			slog.Warn("core-agent: safety.sandbox.scope_children is set, but Landlock ABI 2+ isn't usable here (no Landlock, Landlock ABI 1, or blocked by seccomp); bash commands run unscoped")
		})
		return cmd.Run()
	}
	if err != nil {
		return err
	}
	return cmd.Wait()
}
