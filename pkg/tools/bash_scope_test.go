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
	"os/exec"
	"strings"
	"testing"
)

// A command that never starts leaves the reason in its stderr, so the bash
// tool's result says why rather than only exiting -1. A command that starts
// and fails gets no such note.
func TestRunToolChildReportsWhyACommandDidNotStart(t *testing.T) {
	var stderr strings.Builder
	cmd := exec.Command("/nonexistent/program")
	cmd.Stderr = &stderr
	if err := runToolChild(cmd, false); err == nil {
		t.Fatal("a missing program started")
	}
	if !strings.Contains(stderr.String(), "did not start") || !strings.Contains(stderr.String(), "/nonexistent/program") {
		t.Errorf("stderr %q; want the reason the command didn't start", stderr.String())
	}

	stderr.Reset()
	ran := exec.Command("/bin/sh", "-c", "exit 3")
	ran.Stderr = &stderr
	if err := runToolChild(ran, false); err == nil {
		t.Fatal("exit 3 reported success")
	}
	if strings.Contains(stderr.String(), "did not start") {
		t.Errorf("a command that ran and failed got a start note: %q", stderr.String())
	}
}
