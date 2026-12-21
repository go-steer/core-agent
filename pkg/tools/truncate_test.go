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
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncate_NoLimit(t *testing.T) {
	t.Parallel()
	in := "abc\n"
	if got := Truncate(in, 0, 0); got != in {
		t.Errorf("no-cap should be identity")
	}
}

func TestTruncate_BytesCap(t *testing.T) {
	t.Parallel()
	in := strings.Repeat("x", 100)
	got := Truncate(in, 10, 0)
	if !strings.HasPrefix(got, "xxxxxxxxxx\n... [truncated") {
		t.Errorf("unexpected output: %q", got)
	}
}

func TestTruncate_LinesCap(t *testing.T) {
	t.Parallel()
	in := "a\nb\nc\nd\ne\n"
	got := Truncate(in, 0, 3)
	if !strings.HasPrefix(got, "a\nb\nc\n") {
		t.Errorf("expected first 3 lines preserved, got: %q", got)
	}
	if !strings.Contains(got, "[truncated by core-agent") {
		t.Errorf("missing truncation marker: %q", got)
	}
}

func TestTruncate_BothCaps(t *testing.T) {
	t.Parallel()
	in := strings.Repeat("line\n", 100)
	got := Truncate(in, 200, 5)
	// Lines cap should fire (5 lines = ~25 bytes well under 200).
	lineCount := strings.Count(got, "\n")
	// 5 lines + 1 marker line; marker is appended without trailing \n.
	if lineCount < 5 || lineCount > 6 {
		t.Errorf("expected ~5 lines, got %d", lineCount)
	}
}

func TestTruncate_UTF8Boundary(t *testing.T) {
	t.Parallel()
	// Each '€' is 3 bytes in UTF-8.
	in := strings.Repeat("€", 10) // 30 bytes
	got := Truncate(in, 10, 0)    // mid-rune at byte 10
	if !utf8.ValidString(got) {
		t.Fatalf("Truncate split a multi-byte UTF-8 rune: %q", got)
	}
	if !strings.HasPrefix(got, "€€€\n... [truncated") {
		t.Errorf("unexpected truncated UTF-8 head: %q", got)
	}
	// Binary data (all continuation bytes) with maxBytes < utf8.UTFMax is not silently emptied.
	bin := "\x80\x80\x80\x80"
	if head := trimHeadUTF8(bin, 2); head != "\x80\x80" {
		t.Errorf("trimHeadUTF8(binary, 2) = %x, want 8080", head)
	}
	if tail := trimTailUTF8(bin, 2); tail != "\x80\x80" {
		t.Errorf("trimTailUTF8(binary, 2) = %x, want 8080", tail)
	}
}

func TestTruncateTail_PreservesTailUTF8AndMarker(t *testing.T) {
	t.Parallel()

	t.Run("no limit no prior drop", func(t *testing.T) {
		t.Parallel()
		in := "hello\nworld\n"
		if got := truncateTail(in, 0, 0, 0); got != in {
			t.Errorf("got %q, want %q", got, in)
		}
	})

	t.Run("priorDropped forces marker even under caps", func(t *testing.T) {
		t.Parallel()
		got := truncateTail("tail-error\n", 1024, 2000, 500)
		if !strings.Contains(got, "[truncated by core-agent: dropped 500 of 511 bytes") {
			t.Errorf("missing expected marker: %q", got)
		}
		if !strings.HasSuffix(got, "tail-error\n") {
			t.Errorf("tail not preserved: %q", got)
		}
	})

	t.Run("bytes cap keeps UTF-8 aligned tail", func(t *testing.T) {
		t.Parallel()
		// "€" is 3 bytes; 10 of them = 30 bytes + "END".
		in := strings.Repeat("€", 10) + "END"
		got := truncateTail(in, 10, 0, 0)
		if !utf8.ValidString(got) {
			t.Fatalf("truncateTail produced invalid UTF-8: %q", got)
		}
		if !strings.Contains(got, "[truncated by core-agent:") {
			t.Errorf("missing truncation marker: %q", got)
		}
		if !strings.HasSuffix(got, "€€END") {
			t.Errorf("expected UTF-8-aligned tail ending in €€END, got %q", got)
		}
	})

	t.Run("lines cap keeps last lines", func(t *testing.T) {
		t.Parallel()
		in := "l1\nl2\nl3\nl4\nl5\n"
		got := truncateTail(in, 0, 2, 0)
		if !strings.Contains(got, "[truncated by core-agent:") || !strings.Contains(got, "3 lines") {
			t.Errorf("missing line truncation marker: %q", got)
		}
		if !strings.HasSuffix(got, "l4\nl5\n") {
			t.Errorf("expected tail lines l4/l5, got %q", got)
		}
	})

	t.Run("both bytes and lines caps fire", func(t *testing.T) {
		t.Parallel()
		in := "a1\na2\na3\na4\na5\na6\n"
		got := truncateTail(in, 12, 2, 10)
		if !strings.Contains(got, "[truncated by core-agent:") || !strings.Contains(got, "2+ lines") {
			t.Errorf("missing combined truncation marker: %q", got)
		}
		if !strings.HasSuffix(got, "a5\na6\n") {
			t.Errorf("expected last 2 lines, got %q", got)
		}
	})
}
