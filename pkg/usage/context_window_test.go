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

package usage

import "testing"

// TestContextWindowSizeFor covers both resolution tiers. Anything in
// pricing's generated table answers with LiteLLM's exact
// max_input_tokens — 1,048,576 (2^20) for the Gemini line, where the
// hand-written fallback rounds to 1,000,000. Everything else falls
// through to the substring table.
func TestContextWindowSizeFor(t *testing.T) {
	t.Parallel()
	cases := []struct {
		model string
		want  int
	}{
		// Fallback tier: ids LiteLLM does not publish.
		{"gemini-3.5-flash-customtools", 1_000_000},
		// The only shape the 3.8 fallback entry can ever answer: the
		// bare id is catalogued, so it resolves in the generated tier
		// below and never reaches the switch. Without this row nothing
		// in the suite fails if that case is deleted. Note the round
		// 1,000,000 against the real 1,048,576 — every sibling flash
		// entry is the same conservative approximation, so an
		// un-catalogued variant compacts slightly early rather than
		// overshooting a window the provider hard-fails on.
		{"gemini-3.8-flash-customtools", 1_000_000},
		// Vertex publication name — one of the two shapes the fallback
		// exists for. Deliberately not a bare catalog id: an id LiteLLM
		// does publish would land in the generated table at 2^20 the
		// moment the next regen picks it up, and the case would be
		// testing the wrong tier.
		{"publishers/google/models/gemini-3-pro", 1_000_000},
		{"publishers/google/models/gemini-4-neon", 1_048_576},
		{"gemini-4-neon-customtools", 1_048_576},
		// Generated tier: exact 2^20, not the fallback's round number.
		{"gemini-4-neon", 1_048_576},     // taskclass frontier default (#936)
		{"gemini-4-hydrogen", 1_048_576}, // zero-config + taskclass mid/small default (#936)
		{"gemini-3.5-flash", 1_048_576},
		{"gemini-3.8-flash", 1_048_576},      // historical 3.x flash frontier
		{"gemini-3.7-flash", 1_048_576},      // previous frontier default
		{"gemini-3.6-flash", 1_048_576},      // previous frontier default (#530)
		{"gemini-3.5-flash-lite", 1_048_576}, // previous small default
		{"GEMINI-3.5-FLASH-LITE", 1_048_576}, // case-insensitive like modeltier/pricing
		{"claude-fable-5", 1_000_000},        // Mythos-class tier; 1M like the rest of the 5 family
		{"claude-mythos-preview", 1_000_000}, // Mythos preview; 1M in generated + fallback tiers
		{"gemini-2.5-pro", 1_048_576},
		{"gemini-2.5-flash", 1_048_576},
		// Current-gen Opus/Sonnet are 1M with no "-1m" suffix (#369).
		{"claude-opus-4-6", 1_000_000},
		{"claude-opus-4-7", 1_000_000},
		{"claude-opus-4-8", 1_000_000},
		{"claude-opus-4-7-1m", 1_000_000},
		{"claude-sonnet-4-6", 1_000_000},
		{"claude-sonnet-4-6-1m", 1_000_000},
		{"claude-opus-5", 1_000_000},
		{"claude-sonnet-5", 1_000_000},
		// Opus 4.5 is still 200K in the catalog. "-1m" is a spelling
		// LiteLLM has never published for it, so that row exercises
		// the fallback's long-context suffix rather than this tier.
		{"claude-opus-4-5", 200_000},
		{"claude-opus-4-5-1m", 1_000_000},
		// Sonnet 4.5's catalog window has moved twice: 200,000 until
		// the 2026-09-17 regen, 1,000,000 until the 2026-10-12 one,
		// 200,000 again since. Upstream still carries no "-1m" key for
		// anything. This row resolves in the generated tier, so the
		// number is the catalog's and not ours, which is the whole
		// reason that tier sits above the switch; when it moves, this
		// row moves with it.
		{"claude-sonnet-4-5", 200_000},
		// Haiku 4.5 has no 1M tier — stays 200K.
		{"claude-haiku-4-5-20251001", 200_000},
		// Legacy + unknown Claude default conservatively to 200K.
		{"claude-3-opus", 200_000},
		// Fallback tier for the 2.5-pro line — the id LiteLLM
		// publishes is bare "gemini-2.5-pro", so a dated or preview
		// spelling still exercises the substring case. It said
		// 2,000,000 until #774 (Gemini 1.5 Pro's window, carried
		// forward by hand): mid-tier compaction fires at 0.65 of the
		// window, so the trigger sat at ~1.3M on a model the provider
		// hard-fails past 2^20 — the session died on a context-length
		// error instead of compacting.
		{"gemini-2.5-pro-preview-06-05", 1_048_576},
		// Unknown models map to 0 so consumers can treat as "skip".
		{"some-future-llm-7b", 0},
		{"", 0},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			t.Parallel()
			if got := ContextWindowSizeFor(tc.model); got != tc.want {
				t.Errorf("ContextWindowSizeFor(%q) = %d, want %d", tc.model, got, tc.want)
			}
		})
	}
}

func TestTracker_ContextWindow_EmptyIsZero(t *testing.T) {
	t.Parallel()
	tr := NewTracker()
	if got := tr.ContextWindowSize(); got != 0 {
		t.Errorf("ContextWindowSize() with no turns = %d, want 0", got)
	}
	if got := tr.ContextWindowUsed(); got != 0 {
		t.Errorf("ContextWindowUsed() with no turns = %d, want 0", got)
	}
}

func TestTracker_ContextWindow_TracksLastTurn(t *testing.T) {
	t.Parallel()
	tr := NewTracker()
	tr.Append("gemini-3.5-flash", 12345, 678, Pricing{})
	if got := tr.ContextWindowSize(); got != 1_048_576 {
		t.Errorf("ContextWindowSize() = %d, want 1_048_576 (Gemini Flash)", got)
	}
	if got := tr.ContextWindowUsed(); got != 12345 {
		t.Errorf("ContextWindowUsed() = %d, want 12345 (last turn's input)", got)
	}
	// Newer turn updates both — even if the model changed mid-session.
	// Current-gen Opus is 1M context with no "-1m" suffix (#369).
	tr.Append("claude-opus-4-7", 50000, 100, Pricing{})
	if got := tr.ContextWindowSize(); got != 1_000_000 {
		t.Errorf("ContextWindowSize() after model switch = %d, want 1_000_000 (Claude Opus 4.7)", got)
	}
	if got := tr.ContextWindowUsed(); got != 50000 {
		t.Errorf("ContextWindowUsed() after model switch = %d, want 50000", got)
	}
}

// TestDeclaredContextWindowsOutrankTheCatalog: a provider profile's
// declared window is what its server serves, so it answers ahead of the
// generated table and the substring fallback, case-insensitively, and a
// nil install clears it. Not parallel: it swaps a process global, and
// Go holds the parallel tests until the serial ones are done.
func TestDeclaredContextWindowsOutrankTheCatalog(t *testing.T) {
	t.Cleanup(func() { SetDeclaredContextWindows(nil) })
	const catalogued = "gemini-2.5-flash"
	published := ContextWindowSizeFor(catalogued)
	if published == 0 {
		t.Fatalf("%s is not in the generated table; pick a catalogued id", catalogued)
	}
	if got := ContextWindowSizeFor("google/gemma-4-26B-A4B-it"); got != 0 {
		t.Fatalf("uncatalogued id resolved to %d before any declaration; pick another", got)
	}

	SetDeclaredContextWindows(map[string]int{
		"google/gemma-4-26B-A4B-it": 65536,
		catalogued:                  32768,
		"ignored-zero":              0,
	})
	for _, tc := range []struct {
		model string
		want  int
	}{
		{"google/gemma-4-26B-A4B-it", 65536},
		{"GOOGLE/GEMMA-4-26B-A4B-IT", 65536},
		{catalogued, 32768},
		{"ignored-zero", 0},
	} {
		if got := ContextWindowSizeFor(tc.model); got != tc.want {
			t.Errorf("declared: ContextWindowSizeFor(%q) = %d, want %d", tc.model, got, tc.want)
		}
	}

	SetDeclaredContextWindows(nil)
	if got := ContextWindowSizeFor(catalogued); got != published {
		t.Errorf("after clearing: ContextWindowSizeFor(%q) = %d, want the published %d", catalogued, got, published)
	}
	if got := ContextWindowSizeFor("google/gemma-4-26B-A4B-it"); got != 0 {
		t.Errorf("after clearing: the declared-only id still resolves to %d", got)
	}
}
