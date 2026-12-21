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

// Package tools provides ADK-side helpers and built-in tool
// implementations for the agent loop:
//   - GateToolset: bridges permissions.Gate to ADK Toolsets (used by mcp + skills)
//   - Built-in tool suite: file I/O, shell, todo tracking, output truncation
//
// All built-in tools share a common shape via
// google.golang.org/adk/v2/tool/functiontool and the helpers in this
// package: output truncation (Truncate) and gate consultation (via
// permissions.Gate). Tool authors define a typed Args + Result pair
// and a handler closing over any dependencies; builtins.go assembles
// them into the slice consumed by agent.WithTools.
package tools

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// Truncate caps s at the lower of maxBytes / maxLines. When truncation
// occurs, a marker line is appended so the model knows it received an
// abridged output and can ask for more (e.g. via offset/limit on a
// re-read or a narrower grep).
//
// maxBytes <= 0 means "no byte limit"; same for maxLines.
func Truncate(s string, maxBytes, maxLines int) string {
	if s == "" {
		return s
	}
	truncated := false
	originalBytes := len(s)
	originalLines := -1

	if maxBytes > 0 && len(s) > maxBytes {
		s = trimHeadUTF8(s, maxBytes)
		truncated = true
	}
	if maxLines > 0 {
		lines := strings.SplitAfter(s, "\n")
		if len(lines) > maxLines {
			originalLines = countLines(s) // lower bound; we already byte-truncated
			s = strings.Join(lines[:maxLines], "")
			truncated = true
		}
	}
	if !truncated {
		return s
	}
	marker := fmt.Sprintf("\n... [truncated by core-agent: original size %d bytes", originalBytes)
	if originalLines > 0 {
		marker += fmt.Sprintf(", %d lines", originalLines)
	}
	marker += "; ask with a narrower scope or read in chunks]"
	return s + marker
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// trimHeadUTF8 returns a prefix of s of at most maxBytes bytes without
// splitting a multi-byte UTF-8 rune. Continuation-byte scanning is bounded to
// utf8.UTFMax-1 bytes so non-UTF-8 binary input is not silently emptied.
func trimHeadUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	limit := max(0, cut-(utf8.UTFMax-1))
	for cut > limit && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if !utf8.RuneStart(s[cut]) {
		// Still on a continuation byte after UTFMax-1 steps (or at index 0): binary data.
		return s[:maxBytes]
	}
	return s[:cut]
}

// trimTailUTF8 returns a suffix of s of at most maxBytes bytes without
// splitting a multi-byte UTF-8 rune. Continuation-byte scanning is bounded to
// utf8.UTFMax-1 bytes so non-UTF-8 binary input is not silently emptied.
func trimTailUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	limit := min(len(s), start+(utf8.UTFMax-1))
	for start < limit && !utf8.RuneStart(s[start]) {
		start++
	}
	if start == len(s) && !utf8.ValidString(s[max(0, len(s)-maxBytes-utf8.UTFMax):]) {
		// All trailing bytes were continuation bytes of non-UTF-8 binary data.
		return s[len(s)-maxBytes:]
	}
	return s[start:]
}

func splitLinesKeepNewline(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.SplitAfter(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// truncateTail caps s at the lower of maxBytes / maxLines while preserving
// the tail (where compiler and test errors appear) on valid UTF-8 boundaries.
// priorDropped records bytes already discarded upstream (e.g. by capBuffer)
// so truncation markers are emitted even when len(s) <= maxBytes.
//
// maxBytes <= 0 means "no byte limit"; same for maxLines.
func truncateTail(s string, maxBytes, maxLines int, priorDropped int64) string {
	totalBytes := int64(len(s)) + priorDropped
	dropped := priorDropped

	if maxBytes > 0 && len(s) > maxBytes {
		trimmed := trimTailUTF8(s, maxBytes)
		dropped += int64(len(s) - len(trimmed))
		s = trimmed
	}

	droppedLines := 0
	if maxLines > 0 {
		lines := splitLinesKeepNewline(s)
		if len(lines) > maxLines {
			droppedLines = len(lines) - maxLines
			for _, l := range lines[:droppedLines] {
				dropped += int64(len(l))
			}
			s = strings.Join(lines[droppedLines:], "")
		}
	}

	if dropped == 0 && droppedLines == 0 {
		return s
	}
	marker := fmt.Sprintf("... [truncated by core-agent: dropped %d of %d bytes", dropped, totalBytes)
	if droppedLines > 0 {
		if priorDropped > 0 {
			marker += fmt.Sprintf(", %d+ lines", droppedLines)
		} else {
			marker += fmt.Sprintf(", %d lines", droppedLines)
		}
	}
	marker += "; showing tail; narrow the command or redirect to a file]\n"
	return marker + s
}
