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

package attach

import (
	"fmt"
	"strings"
	"time"
)

// RenderUsage projects a UsageInfo into the plain-text block the TUI's
// custom /usage slash prints. Lives in package attach rather than in a
// TUI-specific package so both the embedded (cmd/core-agent) and remote
// (internal/coretuiremote) adapters render identical output — this is
// the operator-facing view of GET /sessions/<id>/usage.
//
// Layout (three sections; sections with nothing to say are omitted):
//
//	Session totals
//	  <turns> turns · <in>/<cached>/<uncached> in tokens · <out> out
//	  cost $<actual>  (uncached ref $<ref>  → cache saved $<delta>)
//
//	Per model
//	  <name>: <turns> turns · in <in> (<cached> cached) · $<cost>
//
//	Per turn
//	  #<n> <hh:mm:ss> <model> · in <in> (<cached> cached) · out <out> · $<cost>
//
// A provider that bills cache WRITES separately (Anthropic) adds a
// "<n> cache-write" clause to each input breakdown; see
// cacheWriteClause. Providers that don't render exactly as before.
//
// Numbers use grouping commas + fixed 4-decimal dollar amounts to
// match the existing /stats formatting so operators can eyeball the
// two side-by-side without unit-conversion friction.
func RenderUsage(info UsageInfo) string {
	var sb strings.Builder

	// Section 1: session totals.
	sb.WriteString("Session totals\n")
	if info.Overall.Turns == 0 {
		sb.WriteString("  (no turns recorded yet)\n")
	} else {
		fmt.Fprintf(&sb, "  %d turn(s) · in %s (%s cached%s / %s uncached) · out %s\n",
			info.Overall.Turns,
			commas(info.Overall.InputTokens),
			commas(info.Overall.InputTokensCached),
			cacheWriteClause(info.Overall.InputTokensCacheWrite),
			commas(info.Overall.InputTokensUncached),
			commas(info.Overall.OutputTokens),
		)
		if info.Overall.ThoughtsTokens > 0 {
			fmt.Fprintf(&sb, "  thoughts: %s tokens\n", commas(info.Overall.ThoughtsTokens))
		}
		fmt.Fprintf(&sb, "  cost $%.4f", info.Overall.CostUSD)
		if info.Overall.CostUSDUncachedReference > info.Overall.CostUSD {
			saved := info.Overall.CostUSDUncachedReference - info.Overall.CostUSD
			fmt.Fprintf(&sb, "  (uncached ref $%.4f → cache saved $%.4f)",
				info.Overall.CostUSDUncachedReference, saved)
		}
		sb.WriteString("\n")
	}

	// Section 2: per-model breakdown (only when populated; matches
	// AttachUsage's rule of emitting PerModel only for mixed sessions).
	if len(info.PerModel) > 0 {
		sb.WriteString("\nPer model\n")
		for name, t := range info.PerModel {
			fmt.Fprintf(&sb, "  %s: %d turn(s) · in %s (%s cached%s) · $%.4f",
				name, t.Turns, commas(t.InputTokens), commas(t.InputTokensCached),
				cacheWriteClause(t.InputTokensCacheWrite), t.CostUSD)
			if t.CostUSDUncachedReference > t.CostUSD {
				fmt.Fprintf(&sb, "  (ref $%.4f)", t.CostUSDUncachedReference)
			}
			sb.WriteString("\n")
		}
	}

	// Section 3: per-turn history. Cap at the tail for long sessions
	// — a 500-turn autonomous run would otherwise blow past the
	// scrollback. Operators who want the full array can curl the
	// endpoint directly.
	if n := len(info.PerTurn); n > 0 {
		sb.WriteString("\nPer turn")
		const maxRows = 20
		start := 0
		if n > maxRows {
			start = n - maxRows
			fmt.Fprintf(&sb, " (last %d of %d)", maxRows, n)
		}
		sb.WriteString("\n")
		for _, t := range info.PerTurn[start:] {
			modelLabel := abbrevModel(t.Model)
			if t.RequestedModel != "" && t.RequestedModel != t.Model {
				modelLabel += " (requested " + abbrevModel(t.RequestedModel) + ")"
			}
			if t.Side {
				modelLabel += " [side]"
			}
			fmt.Fprintf(&sb, "  #%d %s %s · in %s",
				t.Turn, t.At.Format(time.TimeOnly), modelLabel, commas(t.InputTokens))
			if t.InputTokensCached > 0 || t.InputTokensCacheWrite > 0 {
				fmt.Fprintf(&sb, " (%s cached%s)",
					commas(t.InputTokensCached), cacheWriteClause(t.InputTokensCacheWrite))
			}
			fmt.Fprintf(&sb, " · out %s · $%.4f\n",
				commas(t.OutputTokens), t.CostUSD)
		}
	}

	return strings.TrimRight(sb.String(), "\n")
}

// cacheWriteClause renders the cache-WRITE bucket as a clause to append
// after the cached count, or "" when the provider reported none.
//
// It has to appear somewhere: cached, cache-write and uncached are
// three disjoint subsets of the input total (#263), so omitting the
// middle one leaves the line visibly failing to add up — an Anthropic
// session showed "in 12,450 (8,320 cached / 130 uncached)" with 4,000
// tokens unaccounted for. Empty for every provider that doesn't bill
// writes per token, so Gemini output is byte-identical to before.
func cacheWriteClause(n int64) string {
	if n <= 0 {
		return ""
	}
	return " / " + commas(n) + " cache-write"
}

// commas renders an int64 with thousands separators. Small helper
// keeps RenderUsage's format strings readable.
func commas(n int64) string {
	if n < 0 {
		return "-" + commas(-n)
	}
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	first := len(s) % 3
	if first > 0 {
		b.WriteString(s[:first])
		if len(s) > first {
			b.WriteByte(',')
		}
	}
	for i := first; i < len(s); i += 3 {
		b.WriteString(s[i : i+3])
		if i+3 < len(s) {
			b.WriteByte(',')
		}
	}
	return b.String()
}

// abbrevModel drops the common gemini-3.1- prefix so per-turn rows
// stay narrow enough for typical terminal widths. Passes through
// anything shorter or that doesn't match the prefix.
func abbrevModel(name string) string {
	if name == "" {
		return "-"
	}
	const prefix = "gemini-"
	if strings.HasPrefix(name, prefix) {
		return name[len(prefix):]
	}
	return name
}
