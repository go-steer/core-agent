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
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	adkagent "google.golang.org/adk/v2/agent"

	"github.com/go-steer/core-agent/v3/pkg/config"
	"github.com/go-steer/core-agent/v3/pkg/permissions"
)

const reaperChildFlag = "CORE_AGENT_1599_REAPER_CHILD"

// prSetChildSubreaper is prctl's PR_SET_CHILD_SUBREAPER.
const prSetChildSubreaper = 36

// TestBash_CancelDoesNotWaitOnZombiesItInherits: where core-agent is a
// container's pid 1 with no init, the command's orphaned processes are
// re-parented to it and nothing else reaps them. A zombie still counts as
// a group member, so a cleanup that only polled the group would wait out
// the whole grace on every cancelled call. A child subreaper inherits
// orphans the same way, so the test runs the tool in a re-exec'd child that
// makes itself one, and times the call: a one-second timeout must not take
// the grace on top.
func TestBash_CancelDoesNotWaitOnZombiesItInherits(t *testing.T) {
	if os.Getenv(reaperChildFlag) == "1" {
		reaperChild()
		return
	}
	t.Parallel()
	cmd := exec.Command(os.Args[0], "-test.run=^TestBash_CancelDoesNotWaitOnZombiesItInherits$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), reaperChildFlag+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child failed: %v\n%s", err, out)
	}
	var ms int
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(line, "ELAPSED_MS="); ok {
			ms, _ = strconv.Atoi(strings.TrimSpace(v))
		}
	}
	if ms == 0 {
		t.Fatalf("child reported no timing:\n%s", out)
	}
	if limit := time.Second + bashGroupGrace/2; time.Duration(ms)*time.Millisecond >= limit {
		t.Fatalf("a call with a 1s timeout took %dms (limit %v): the cleanup waited on zombies it inherited", ms, limit)
	}
}

func reaperChild() {
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0); errno != 0 {
		fmt.Printf("prctl: %v\n", errno)
		os.Exit(1)
	}
	fn := bashFunc(permissions.New(permissions.Options{Mode: permissions.ModeYolo}), config.DefaultConfig())
	start := time.Now()
	// The background sleep's stdout is /dev/null, so Wait returns as soon
	// as the shell dies; the sleep, killed by the same SIGTERM, becomes
	// this process's zombie once the shell is gone.
	_, _ = fn(adkagent.Context(nil), bashArgs{Command: `sleep 30 >/dev/null 2>&1 & sleep 30`, TimeoutSeconds: 1})
	fmt.Printf("ELAPSED_MS=%d\n", time.Since(start).Milliseconds())
	os.Exit(0)
}
