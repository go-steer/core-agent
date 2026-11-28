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

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	interruptChildFlag = "CORE_AGENT_1597_INTERRUPT_CHILD"
	interruptPidVar    = "CORE_AGENT_1597_INTERRUPT_PID"
)

// TestHeadlessInterruptEndsTheRunningBashCommand: the bash tool runs its
// command in its own process group, so a terminal's Ctrl-C or hangup
// reaches core-agent alone. In a headless (-p) run, SIGINT and SIGHUP must
// cancel the turn so the tool's cleanup ends the command before
// core-agent exits; left uncaught, either kills core-agent at once and
// orphans the command. The run still exits 128+signal.
//
// This drives the real main() in a re-exec'd child with a scripted model
// whose one bash call starts a long sleep as the shell's foreground child
// and records its pid. The test signals core-agent alone, as the terminal
// would now that the command is in another group.
func TestHeadlessInterruptEndsTheRunningBashCommand(t *testing.T) {
	if os.Getenv(interruptChildFlag) == "1" {
		interruptChild()
		return
	}
	t.Parallel()
	for _, tc := range []struct {
		sig  syscall.Signal
		code int
	}{
		{syscall.SIGINT, 130},
		{syscall.SIGHUP, 129},
	} {
		t.Run(tc.sig.String(), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			pidFile := filepath.Join(dir, "pid")
			cmd := exec.Command(os.Args[0], "-test.run=^TestHeadlessInterruptEndsTheRunningBashCommand$", "-test.count=1")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), interruptChildFlag+"=1", interruptPidVar+"="+pidFile)
			cmd.Stdin = strings.NewReader("")
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan error, 1)
			go func() { exited <- cmd.Wait() }()

			var pid int
			for deadline := time.Now().Add(30 * time.Second); pid == 0; time.Sleep(20 * time.Millisecond) {
				if b, err := os.ReadFile(pidFile); err == nil {
					pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
				}
				if time.Now().After(deadline) {
					_ = cmd.Process.Kill()
					t.Fatalf("the scripted bash call never recorded its pid:\n%s", out.String())
				}
			}
			t.Cleanup(func() {
				if liveProcess(pid) {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})

			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatal(err)
			}
			var err error
			select {
			case err = <-exited:
			case <-time.After(15 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatalf("core-agent did not exit after %v:\n%s", tc.sig, out.String())
			}
			for deadline := time.Now().Add(2 * time.Second); liveProcess(pid); time.Sleep(50 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("after %v, core-agent exited but the bash command's child %d is still running", tc.sig, pid)
				}
			}
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != tc.code {
				t.Errorf("after %v, exit = %v, want exit code %d\n%s", tc.sig, err, tc.code, out.String())
			}
		})
	}
}

// liveProcess reports whether pid exists and is not a zombie.
func liveProcess(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	i := strings.LastIndexByte(string(b), ')')
	zombie := i >= 0 && i+2 < len(b) && b[i+2] == 'Z'
	return !zombie
}

// interruptChild is core-agent -p with a scripted model: its first turn
// calls bash, which records a foreground child's pid and then waits on it.
func interruptChild() {
	dir, _ := os.Getwd()
	pidFile := os.Getenv(interruptPidVar)
	// The trailing `true` keeps the shell from exec'ing the child in its
	// place, so the sleep is the shell's foreground child.
	probe := `sh -c 'echo $$ > ` + pidFile + `.tmp; mv ` + pidFile + `.tmp ` + pidFile + `; exec sleep 300'; true`
	lines := []map[string]any{
		{"responses": []any{map[string]any{
			"Content":      map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "bash", "args": map[string]any{"command": probe, "timeout_seconds": 600}}}}},
			"TurnComplete": true, "FinishReason": "STOP",
		}}},
		{"responses": []any{map[string]any{
			"Content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": "done"}}},
			"TurnComplete": true, "FinishReason": "STOP",
		}}},
	}
	var script bytes.Buffer
	for _, l := range lines {
		b, _ := json.Marshal(l)
		script.Write(append(b, '\n'))
	}
	scriptPath := filepath.Join(dir, "script.jsonl")
	cfgPath := filepath.Join(dir, ".agents", "config.json")
	_ = os.MkdirAll(filepath.Dir(cfgPath), 0o755)
	_ = os.WriteFile(scriptPath, script.Bytes(), 0o644)
	_ = os.WriteFile(cfgPath, []byte("{}\n"), 0o644)
	os.Args = []string{"core-agent", "-c", cfgPath, "--provider=scripted", "--script", scriptPath, "--yolo", "-p", "go"}
	main()
	os.Exit(0)
}
