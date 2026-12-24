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
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// sessionsDirName is the directory below workspace_dir that holds the
	// per-session-tree directories.
	sessionsDirName = "sessions"
	// maxSegmentName bounds the readable part of a session directory
	// name, keeping it well inside NAME_MAX.
	maxSegmentName = 64
	// sessionDirWarnThreshold is the number of session directories under
	// <workspace_dir>/sessions past which the suite logs a warning. It
	// warns again each time the count doubles. Nothing is removed
	// automatically.
	sessionDirWarnThreshold = 32
)

// scheduledSuffix matches the fire time compose.ScheduledSessionID appends
// to a scheduled session ID.
var scheduledSuffix = regexp.MustCompile(`-[0-9]{8}T[0-9]{6}Z$`)

// sessionSegmentName matches the directory names sessionSegment produces.
var sessionSegmentName = regexp.MustCompile(`-[0-9a-f]{16}$`)

// SessionTree returns the session tree a session ID belongs to, which is
// the unit vcs working copies are kept per: the part of the ID before its
// first ":sub:" (the separator subagent sessions are derived with;
// eventlog.RootOf states the same rule), with the fire time of a scheduled
// session ("scheduled-<workload>-<UTC time>", compose.ScheduledSessionID)
// removed so every fire of one workload reuses one working copy.
func SessionTree(sessionID string) string {
	sid := strings.TrimSpace(sessionID)
	if i := strings.Index(sid, ":sub:"); i >= 0 {
		sid = sid[:i]
	}
	if strings.HasPrefix(sid, "scheduled-") {
		if loc := scheduledSuffix.FindStringIndex(sid); loc != nil && loc[0] > len("scheduled-") {
			sid = sid[:loc[0]]
		}
	}
	return sid
}

// sessionSegment is the directory name for a session tree under
// <workspace_dir>/sessions: a readable, sanitized prefix of the tree plus
// a hash of the whole tree, so two trees that sanitize alike still get
// different directories.
func sessionSegment(tree string) string {
	sum := sha256.Sum256([]byte(tree))
	name := sanitizeSegment(tree)
	if len(name) > maxSegmentName {
		name = name[:maxSegmentName]
	}
	return name + "-" + hex.EncodeToString(sum[:8])
}

// sessionDir is <workspace_dir>/sessions/<tree segment>.
func (s *Suite) sessionDir(tree string) string {
	return filepath.Join(s.workspaceDir, sessionsDirName, sessionSegment(tree))
}

// sessionDirExists reports whether tree already has a session directory.
func (s *Suite) sessionDirExists(tree string) bool {
	_, err := os.Lstat(s.sessionDir(tree))
	return err == nil
}

// noteNewSessionDir is called after a session tree's first clone. It
// counts the session directories under <workspace_dir>/sessions and logs a
// warning the first time the count passes sessionDirWarnThreshold, and
// again each time it doubles. The suite never removes session directories
// itself: a session's working copy may hold unpublished commits, and only
// the operator knows which sessions are finished.
func (s *Suite) noteNewSessionDir() {
	root := filepath.Join(s.workspaceDir, sessionsDirName)
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() && sessionSegmentName.MatchString(e.Name()) {
			n++
		}
	}
	s.warnMu.Lock()
	defer s.warnMu.Unlock()
	if s.warnAbove == 0 {
		s.warnAbove = sessionDirWarnThreshold
	}
	if n <= s.warnAbove {
		return
	}
	for s.warnAbove < n {
		s.warnAbove *= 2
	}
	s.warn("vcs: session working copies are accumulating; nothing removes them automatically. Directories of sessions no longer in use can be removed by hand",
		"dir", root, "session_dirs", n)
}
