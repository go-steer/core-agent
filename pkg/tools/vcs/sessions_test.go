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

package vcs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSessionTree(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"":                                     "",
		"abc":                                  "abc",
		"abc:sub:helper:inv-1":                 "abc",
		"scheduled-nightly-20261224T010203Z":   "scheduled-nightly",
		"scheduled-a-b-20261224T010203Z:sub:x": "scheduled-a-b",
		"scheduled--20261224T010203Z":          "scheduled--20261224T010203Z",
		"abc-20261224T010203Z":                 "abc-20261224T010203Z",
		"scheduled-nightly":                    "scheduled-nightly",
	}
	for sid, want := range cases {
		if got := SessionTree(sid); got != want {
			t.Errorf("SessionTree(%q) = %q, want %q", sid, got, want)
		}
	}
}

// Two session trees whose names sanitize to the same string get
// different working copies: a re-clone in one must not delete the other's.
func TestWorkspaces_SanitizedTreeNamesDoNotCollide(t *testing.T) {
	t.Parallel()
	srv := newTestGHServer(t, "acme/infra", nil)
	_, _, byName := buildYoloSuite(t, ghVCSConfig(t, srv, ""), t.TempDir())

	outA, err := invokeToolAs(t, byName, "vcs_clone", "team/a", nil)
	if err != nil {
		t.Fatalf("clone as team/a: %v", err)
	}
	keep := filepath.Join(outA["path"].(string), "a-work.txt")
	writeFile(t, keep, "team/a\n")
	outB, err := invokeToolAs(t, byName, "vcs_clone", "team_a", nil)
	if err != nil {
		t.Fatalf("clone as team_a: %v", err)
	}
	if outA["path"] == outB["path"] {
		t.Fatalf("team/a and team_a share working copy %v", outA["path"])
	}
	mustExist(t, keep)

	long := strings.Repeat("x", 300)
	seg := sessionSegment(long)
	if len(seg) > maxSegmentName+17 || seg == sessionSegment(long+"y") {
		t.Errorf("sessionSegment(long) = %q: want bounded and distinct", seg)
	}
}

// Every fire of a scheduled workload reuses one working copy instead of
// leaving a clone per fire behind.
func TestWorkspaces_ScheduledFiresShareOneCopy(t *testing.T) {
	t.Parallel()
	srv := newTestGHServer(t, "acme/infra", nil)
	_, _, byName := buildYoloSuite(t, ghVCSConfig(t, srv, ""), t.TempDir())
	first, err := invokeToolAs(t, byName, "vcs_clone", "scheduled-nightly-20261224T010000Z", nil)
	if err != nil {
		t.Fatalf("first fire: %v", err)
	}
	second, err := invokeToolAs(t, byName, "vcs_clone", "scheduled-nightly-20261225T010000Z", nil)
	if err != nil {
		t.Fatalf("second fire: %v", err)
	}
	if first["path"] != second["path"] {
		t.Errorf("fires cloned to %v and %v, want one working copy", first["path"], second["path"])
	}
}

// The suite never removes session directories itself; when they pile up
// it warns, naming the directory, the first time the count passes the
// threshold and again only when it doubles. Counting happens only on a
// tree's first clone.
func TestSessionDirs_AccumulationWarns(t *testing.T) {
	t.Parallel()
	srv := newTestGHServer(t, "acme/infra", nil)
	suite, _, byName := buildYoloSuite(t, ghVCSConfig(t, srv, ""), t.TempDir())
	var warnings []string
	suite.warn = func(msg string, args ...any) {
		warnings = append(warnings, fmt.Sprint(append([]any{msg}, args...)...))
	}
	sessions := filepath.Join(suite.workspaceDir, sessionsDirName)
	// Directories earlier sessions (or processes) left behind count too.
	for i := range sessionDirWarnThreshold {
		if err := os.MkdirAll(filepath.Join(sessions, sessionSegment(fmt.Sprintf("old-%d", i))), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := invokeToolAs(t, byName, "vcs_clone", "new-1", nil); err != nil {
		t.Fatalf("vcs_clone: %v", err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], sessions) || !strings.Contains(warnings[0], "removed by hand") {
		t.Fatalf("warnings after crossing the threshold = %q, want one naming %s", warnings, sessions)
	}
	// Re-clones and further sessions below double the threshold stay quiet.
	if _, err := invokeToolAs(t, byName, "vcs_clone", "new-1", nil); err != nil {
		t.Fatalf("re-clone: %v", err)
	}
	if _, err := invokeToolAs(t, byName, "vcs_clone", "new-2", nil); err != nil {
		t.Fatalf("vcs_clone new-2: %v", err)
	}
	if len(warnings) != 1 {
		t.Fatalf("warned again before the count doubled: %q", warnings)
	}
	for i := range sessionDirWarnThreshold {
		if err := os.MkdirAll(filepath.Join(sessions, sessionSegment(fmt.Sprintf("more-%d", i))), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := invokeToolAs(t, byName, "vcs_clone", "new-3", nil); err != nil {
		t.Fatalf("vcs_clone new-3: %v", err)
	}
	if len(warnings) != 2 {
		t.Fatalf("warnings after the count doubled = %q, want a second", warnings)
	}
	// Nothing was removed.
	entries, err := os.ReadDir(sessions)
	if err != nil {
		t.Fatal(err)
	}
	if want := 2*sessionDirWarnThreshold + 3; len(entries) != want {
		t.Errorf("%d session directories, want all %d kept", len(entries), want)
	}
}
