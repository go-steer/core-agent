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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	adkagent "google.golang.org/adk/v2/agent"

	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

func TestBash_RunsAndCapturesOutput(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig()
	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo})
	fn := bashFunc(gate, cfg)
	res, err := fn(adkagent.Context(nil), bashArgs{Command: "printf hello"})
	if err != nil {
		t.Fatalf("bash: %v", err)
	}
	if res.ExitCode != 0 {
		t.Errorf("exit = %d, want 0", res.ExitCode)
	}
	if res.Stdout != "hello" {
		t.Errorf("stdout = %q", res.Stdout)
	}
}

func TestBash_RefusesDenylist(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig()
	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo}) // even yolo
	fn := bashFunc(gate, cfg)
	_, err := fn(adkagent.Context(nil), bashArgs{Command: "rm -rf /"})
	if err == nil || !strings.Contains(err.Error(), "filesystem root") {
		t.Errorf("expected denylist refusal, got %v", err)
	}
}

// TestBash_RefusesSearchShapedByDefault pins the #158 default at the
// tool boundary, not just inside the gate: a stock agent that reaches
// for `grep -rn` gets an error naming the native tool instead of a
// shell subprocess and a wrong-looking result set.
func TestBash_RefusesSearchShapedByDefault(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig()
	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo})
	fn := bashFunc(gate, cfg)
	_, err := fn(adkagent.Context(nil), bashArgs{Command: "grep -rn TODO ."})
	if err == nil {
		t.Fatal("bash ran a search-shaped command under the default gate")
	}
	if !strings.Contains(err.Error(), "native `grep` tool") {
		t.Errorf("refusal must name the replacement, got: %v", err)
	}
}

// In warn mode the command runs and the advice rides along on the
// result. A notice that never reaches the model would make warn mode
// indistinguishable from allow.
func TestBash_WarnModeAttachesNotice(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig()
	gate := permissions.New(permissions.Options{
		Mode:           permissions.ModeYolo,
		BashSearchGate: config.BashSearchGateWarn,
	})
	fn := bashFunc(gate, cfg)
	res, err := fn(adkagent.Context(nil), bashArgs{Command: "grep -rn TODO /nonexistent-path-for-test"})
	if err != nil {
		t.Fatalf("warn mode must not refuse: %v", err)
	}
	// The grep exits non-zero on a missing path; the notice must survive
	// that, because a failed bash-as-grep is exactly when the model most
	// needs to be told there is a better tool.
	if res.ExitCode == 0 {
		t.Fatalf("expected a non-zero exit from grep on a missing path, got %d", res.ExitCode)
	}
	if !strings.Contains(res.Notice, "native `grep` tool") {
		t.Errorf("notice = %q, want it to name the native tool", res.Notice)
	}
}

func TestBash_NoNoticeOnOrdinaryCommands(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig()
	gate := permissions.New(permissions.Options{
		Mode:           permissions.ModeYolo,
		BashSearchGate: config.BashSearchGateWarn,
	})
	fn := bashFunc(gate, cfg)
	res, err := fn(adkagent.Context(nil), bashArgs{Command: "printf hello"})
	if err != nil {
		t.Fatalf("bash: %v", err)
	}
	if res.Notice != "" {
		t.Errorf("notice = %q on a non-search command, want empty", res.Notice)
	}
}

// The description has to agree with the gate. Advertising "prefer the
// structured tools" while enforce mode refuses outright makes the model
// spend a turn discovering the rule from an error.
func TestBashDescription_TracksTheGate(t *testing.T) {
	t.Parallel()
	enforce := bashDescription(permissions.New(permissions.Options{BashSearchGate: config.BashSearchGateEnforce}))
	if !strings.Contains(enforce, "REFUSED") {
		t.Errorf("enforce-mode description doesn't mention the refusal: %s", enforce)
	}
	if !strings.Contains(enforce, "grep") || !strings.Contains(enforce, "find") {
		t.Errorf("enforce-mode description doesn't name the gated verbs: %s", enforce)
	}
	for _, mode := range []string{config.BashSearchGateWarn, config.BashSearchGateAllow} {
		got := bashDescription(permissions.New(permissions.Options{BashSearchGate: mode}))
		if strings.Contains(got, "REFUSED") {
			t.Errorf("%s-mode description claims a refusal that won't happen: %s", mode, got)
		}
	}
	if got := bashDescription(nil); strings.Contains(got, "REFUSED") {
		t.Errorf("nil gate should fall back to the advisory text: %s", got)
	}

	inert := permissions.New(permissions.Options{BashSearchGate: config.BashSearchGateEnforce})
	inert.SetNativeSearchTools(map[string]bool{"grep": false, "glob": false})
	if got := bashDescription(inert); strings.Contains(got, "REFUSED") {
		t.Errorf("description threatens a refusal the gate can't make: %s", got)
	}

	// Half-registered: `glob` is gone, so the model must be sent at
	// `grep` and nothing else. Naming a dropped tool in the redirect
	// is the same unenforceable claim the gate exists to prevent.
	grepOnly := permissions.New(permissions.Options{BashSearchGate: config.BashSearchGateEnforce})
	grepOnly.SetNativeSearchTools(map[string]bool{"grep": true, "glob": false})
	got := bashDescription(grepOnly)
	_, refusal, ok := strings.Cut(got, "REFUSED here:")
	if !ok {
		t.Fatalf("grep-only build should still refuse the grep family: %s", got)
	}
	if !strings.Contains(refusal, "the native `grep` tool instead") {
		t.Errorf("grep-only build should redirect at `grep` alone: %s", refusal)
	}
	if strings.Contains(refusal, "`glob`") {
		t.Errorf("refusal names `glob`, which this build didn't register: %s", refusal)
	}
	if strings.Contains(refusal, "find") {
		t.Errorf("refusal gates `find`, whose replacement (`glob`) is gone: %s", refusal)
	}
}

// tools.Build is the wiring that makes the previous test's premise
// true at runtime: it must tell the gate what it registered, or the
// gate falls back to "assume registered" and refuses with no
// replacement to name.
func TestBuild_TellsGateWhichNativeSearchToolsExist(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig()
	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo})
	b := Default()
	b.Grep = false
	b.Glob = false
	if _, err := Build(cfg, gate, "", b); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if err := gate.CheckBash(context.Background(), "grep -rn foo ."); err != nil {
		t.Errorf("gate still refuses bash grep after a build that registered no native grep: %v", err)
	}

	full := permissions.New(permissions.Options{Mode: permissions.ModeYolo})
	if _, err := Build(cfg, full, "", Default()); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if err := full.CheckBash(context.Background(), "grep -rn foo ."); err == nil {
		t.Error("default build registers grep, so bash grep should be refused")
	}
}

func TestBash_TimesOut(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig()
	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo})
	fn := bashFunc(gate, cfg)
	res, err := fn(adkagent.Context(nil), bashArgs{
		Command:        "printf 'partial-out\\n'; printf 'partial-err\\n' >&2; sleep 5",
		TimeoutSeconds: 1,
	})
	if err != nil {
		t.Fatalf("timeout must return result with nil error so partial output is preserved, got err: %v", err)
	}
	if !res.TimedOut {
		t.Errorf("TimedOut = false, want true")
	}
	if res.ExitCode == 0 {
		t.Errorf("ExitCode = 0 on timeout, want non-zero")
	}
	if !strings.Contains(res.Notice, "timed out") {
		t.Errorf("Notice = %q, want timeout message", res.Notice)
	}
	if !strings.Contains(res.Stdout, "partial-out") {
		t.Errorf("Stdout = %q, want partial stdout preserved", res.Stdout)
	}
	if !strings.Contains(res.Stderr, "partial-err") {
		t.Errorf("Stderr = %q, want partial stderr preserved", res.Stderr)
	}
}

func TestBash_NonzeroExitNotAnError(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig()
	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo})
	fn := bashFunc(gate, cfg)
	res, err := fn(adkagent.Context(nil), bashArgs{Command: "false"})
	if err != nil {
		t.Errorf("non-zero exit should not be a Go error: %v", err)
	}
	if res.ExitCode != 1 {
		t.Errorf("exit = %d, want 1", res.ExitCode)
	}
}

// TestBash_OrphanedBackgroundProcessDoesntHang reproduces the
// classic shell-pipe-inheritance bug: when a bash command spawns a
// background process that inherits stdout/stderr, that orphan keeps
// the pipe write-end open after its parent shell exits. Without
// WaitDelay, cmd.Wait's internal pipe-copy goroutine blocks forever
// reading from a pipe that never sees EOF — defeating the timeout.
//
// The test runs a command that:
//  1. Forks `sleep 30` into the background (would outlive the test)
//  2. The orphan inherits stdout/stderr from the bash tool's shell
//  3. The shell exits immediately
//
// With WaitDelay set, the tool must return within
// shell-exit + bashWaitDelay, NOT wait for sleep 30 to finish.
func TestBash_OrphanedBackgroundProcessDoesntHang(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig()
	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo})
	fn := bashFunc(gate, cfg)

	// Wall-clock the call. Must finish in well under sleep's
	// duration (30s) — anything over a couple seconds of grace
	// past WaitDelay means we re-introduced the hang.
	start := time.Now()
	done := make(chan struct{})
	var res bashResult
	var err error
	go func() {
		res, err = fn(adkagent.Context(nil), bashArgs{
			// Background `sleep 30` and let the shell exit immediately.
			// The orphan still holds stdout/stderr; the tool must
			// SIGKILL it via WaitDelay rather than wait 30s.
			Command:        "sleep 30 &",
			TimeoutSeconds: 60, // tool-level timeout — should NOT fire
		})
		close(done)
	}()

	select {
	case <-done:
		// expected — tool returned despite orphan holding pipes
	case <-time.After(bashWaitDelay + 5*time.Second):
		t.Fatalf("bash tool hung past WaitDelay (%v) — orphan likely held stdout/stderr; got elapsed %v",
			bashWaitDelay, time.Since(start))
	}
	elapsed := time.Since(start)

	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if res.TimedOut {
		t.Errorf("TimedOut = true; the *tool* timeout (60s) should not have fired — WaitDelay should reap the orphan first")
	}
	// Sanity: orphan-reap should be FAST (shell exits in <100ms,
	// then WaitDelay grace). Anything past WaitDelay+1s suggests the
	// fix didn't engage.
	if elapsed > bashWaitDelay+2*time.Second {
		t.Errorf("elapsed = %v, expected ≤ %v (shell exit + WaitDelay grace)",
			elapsed, bashWaitDelay+2*time.Second)
	}
}

// TestBash_TimeoutKillsOrphans is the harder variant: the orphan
// outlives both the shell AND the context deadline. Both the
// context-cancel path and the orphan-reap path have to fire for the
// tool to return. Without WaitDelay, context cancel SIGKILLs only
// the immediate shell; the orphan keeps the pipes open and Wait
// hangs anyway.
func TestBash_TimeoutKillsOrphans(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig()
	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo})
	fn := bashFunc(gate, cfg)

	start := time.Now()
	done := make(chan struct{})
	var res bashResult
	var err error
	go func() {
		// Foreground sleep keeps the shell alive past TimeoutSeconds,
		// AND a backgrounded sleep orphan inherits the pipes. Both
		// cleanup paths must run.
		res, err = fn(adkagent.Context(nil), bashArgs{
			Command:        "sleep 60 & sleep 30",
			TimeoutSeconds: 1,
		})
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(time.Second + bashWaitDelay + 5*time.Second):
		t.Fatalf("bash tool hung past timeout+WaitDelay; got elapsed %v", time.Since(start))
	}
	elapsed := time.Since(start)

	if err != nil {
		t.Errorf("expected nil error with TimedOut=true, got err: %v", err)
	}
	if !res.TimedOut {
		t.Errorf("expected TimedOut=true, got false")
	}
	if elapsed > time.Second+bashWaitDelay+2*time.Second {
		t.Errorf("elapsed = %v, expected ≤ %v (timeout + WaitDelay grace)",
			elapsed, time.Second+bashWaitDelay+2*time.Second)
	}
}

func TestBash_SandboxConfinesWorkspaceWrites(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig()
	workspace := t.TempDir()
	outside := t.TempDir()
	scope, err := permissions.NewPathScope(workspace, "", nil)
	if err != nil {
		t.Fatalf("NewPathScope: %v", err)
	}
	gate := permissions.New(permissions.Options{
		Mode:  permissions.ModeYolo,
		Scope: scope,
		Sandbox: config.SandboxConfig{
			Mode: config.SandboxModeAuto,
		},
	})
	fn := bashFunc(gate, cfg)

	// Out-of-workspace write redirection is refused at the gate.
	outTarget := filepath.Join(outside, "escaped.txt")
	if _, err := fn(adkagent.Context(nil), bashArgs{Command: "echo pwned > " + outTarget}); err == nil {
		t.Fatalf("expected sandbox refusal for out-of-workspace write %q", outTarget)
	}

	// In-workspace write succeeds.
	inTarget := filepath.Join(workspace, "allowed.txt")
	res, err := fn(adkagent.Context(nil), bashArgs{Command: "printf ok > " + inTarget})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("in-workspace write failed: res=%+v err=%v", res, err)
	}
	got, err := os.ReadFile(inTarget)
	if err != nil || string(got) != "ok" {
		t.Errorf("in-workspace file = %q (err=%v), want \"ok\"", string(got), err)
	}
}

func TestCapBuffer_RetainsTailAndUTF8Boundaries(t *testing.T) {
	t.Parallel()

	t.Run("sliding tail across chunks", func(t *testing.T) {
		t.Parallel()
		var b capBuffer
		b.maxBytes = 8
		_, _ = b.Write([]byte("12345"))
		_, _ = b.Write([]byte("67890"))
		_, _ = b.Write([]byte("AB"))
		tail, dropped := b.tail()
		if tail != "567890AB" || dropped != 4 {
			t.Errorf("tail=%q dropped=%d, want %q / 4", tail, dropped, "567890AB")
		}
	})

	t.Run("oversized single write keeps tail on UTF-8 boundary", func(t *testing.T) {
		t.Parallel()
		var b capBuffer
		b.maxBytes = 5
		// "€" is 3 bytes: [0xE2 0x82 0xAC]. Input = "€€X" (7 bytes).
		// Last 5 bytes start mid-rune inside the first "€", so tail() skips
		// the 1 trailing continuation byte and keeps "€X" (4 bytes), dropped=3.
		_, _ = b.Write([]byte("€€X"))
		tail, dropped := b.tail()
		if !utf8.ValidString(tail) {
			t.Fatalf("tail is not valid UTF-8: %q", tail)
		}
		if tail != "€X" || dropped != 3 {
			t.Errorf("tail=%q dropped=%d, want %q / 3", tail, dropped, "€X")
		}
	})

	t.Run("unlimited when maxBytes <= 0", func(t *testing.T) {
		t.Parallel()
		var b capBuffer
		b.maxBytes = 0
		_, _ = b.Write([]byte("hello world"))
		tail, dropped := b.tail()
		if tail != "hello world" || dropped != 0 {
			t.Errorf("tail=%q dropped=%d, want full string / 0", tail, dropped)
		}
	})
}

func TestBash_ByteOverflowUnderLineCapEmitsMarkerAndKeepsTail(t *testing.T) {
	t.Parallel()
	cfg := config.DefaultConfig()
	cfg.ToolOutput.PerTool = map[string]config.ToolOutputPerToolCaps{
		"bash": {MaxBytes: 128, MaxLines: 2000},
	}
	gate := permissions.New(permissions.Options{Mode: permissions.ModeYolo})
	fn := bashFunc(gate, cfg)

	// Emit ~600 bytes across only 6 lines (well under MaxLines=2000),
	// ending with a recognizable error sentinel at the tail.
	cmd := `for i in 1 2 3 4 5; do printf 'prefix-%d-%0100d\n' "$i" 0; done; printf 'FINAL_ERROR_SENTINEL\n'`
	res, err := fn(adkagent.Context(nil), bashArgs{Command: cmd})
	if err != nil {
		t.Fatalf("bash: %v", err)
	}
	if !strings.Contains(res.Stdout, "[truncated by core-agent:") {
		t.Errorf("expected truncation marker when bytes exceed cap under line limit; got:\n%s", res.Stdout)
	}
	if !strings.Contains(res.Stdout, "FINAL_ERROR_SENTINEL") {
		t.Errorf("expected tail sentinel to be retained; got:\n%s", res.Stdout)
	}
	if !utf8.ValidString(res.Stdout) {
		t.Errorf("stdout is not valid UTF-8")
	}
}
