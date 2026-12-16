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

package compose

import (
	"fmt"
	"sort"
	"strings"
	"time"

	adktool "google.golang.org/adk/v2/tool"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/models"
	"github.com/go-steer/core-agent/v3/pkg/tools/agentic"
)

// BuildAgenticTools constructs the agentic_* tool wrappers from
// docs/archive/context-management-design.md Mechanism B. The wrappers
// call Agent.RunSubtask so raw tool output stays in the subtask
// and only the digest reaches the parent's context.
//
// builtinTools is the already-constructed list (from tools.Build)
// — we pick out the canonical inner tools (read_file, fetch_url,
// grep, list_dir, glob) by name so the subtask shares the parent
// agent's permission gate and per-tool output caps. Wrappers
// whose required inner tool isn't in builtinTools are silently
// skipped (e.g. --no-builtin-tools, --disable-tools=read_file,
// or fetch_url disabled because url_scope.allow is empty).
//
// agentGetter is the late-binding closure that resolves *Agent
// once agent.New finishes. provider+smallModelID is the cost-
// efficiency lever: when smallModelID is non-empty, the wrappers
// route subtasks through that cheaper model. Empty smallModelID
// means subtasks inherit the parent's model — the wrappers still
// work, just without the cost win.
func BuildAgenticTools(
	builtinTools []adktool.Tool,
	agentGetter func() *agent.Agent,
	provider models.Provider,
	smallModelID string,
) ([]adktool.Tool, error) {
	byName := make(map[string]adktool.Tool, len(builtinTools))
	for _, t := range builtinTools {
		byName[t.Name()] = t
	}

	base := agentic.AgenticToolOpts{
		AgentGetter:  agentGetter,
		Provider:     provider,
		SmallModelID: smallModelID,
	}

	var out []adktool.Tool

	if readFile, ok := byName["read_file"]; ok {
		opts := base
		opts.InnerTools = []adktool.Tool{readFile}
		out = append(out, agentic.AgenticReadFile(opts))
	}

	if fetchURL, ok := byName["fetch_url"]; ok {
		opts := base
		opts.InnerTools = []adktool.Tool{fetchURL}
		out = append(out, agentic.AgenticFetchURL(opts))
	}

	if grep, ok := byName["grep"]; ok {
		inner := []adktool.Tool{grep}
		if rf, hasRF := byName["read_file"]; hasRF {
			inner = append(inner, rf)
		}
		opts := base
		opts.InnerTools = inner
		out = append(out, agentic.AgenticGrep(opts))
	}

	// Research wrapper needs the full read-only investigation
	// kit — skip it if any required tool is missing rather than
	// register a wrapper that calls a subtask with a degraded
	// toolset.
	if _, hasRead := byName["read_file"]; hasRead {
		if _, hasGrep := byName["grep"]; hasGrep {
			if _, hasList := byName["list_dir"]; hasList {
				if _, hasGlob := byName["glob"]; hasGlob {
					opts := base
					opts.InnerTools = []adktool.Tool{
						byName["read_file"],
						byName["grep"],
						byName["list_dir"],
						byName["glob"],
					}
					out = append(out, agentic.AgenticResearch(opts))
				}
			}
		}
	}

	if len(out) == 0 {
		return nil, fmt.Errorf("--agentic-tools requires at least one of read_file / fetch_url / grep to be enabled, but builtin tools are %v", toolNames(builtinTools))
	}
	return out, nil
}

func toolNames(ts []adktool.Tool) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = t.Name()
	}
	return out
}

// RenderContextStats formats Agent.ContextStats as a multi-line
// SystemMessage for the /context (alias /boundaries) slash. Empty
// sections collapse to a one-line "no X yet" so a fresh session
// still gets a meaningful response. Format intentionally mirrors
// /stats' two-column key-value layout for visual parity.
//
// parentInputRate is the parent model's per-million-token input rate
// (in USD), used to compute the "savings vs. no-digest baseline"
// dollar figure for the Digest savings block. Zero means "unknown"
// (fresh session, provider-less pricing, or an unpriced model) —
// the block still renders but omits the dollar figures.
func RenderContextStats(s agent.ContextStats, parentInputRate float64) string {
	var b strings.Builder
	b.WriteString("Context-management activity:\n")

	// Compactions section.
	if s.CompactionCount == 0 {
		b.WriteString("  Compactions:  none yet (fires when context utilization crosses the threshold; manual via /compact)\n")
	} else {
		fmt.Fprintf(&b, "  Compactions:  %d", s.CompactionCount)
		if !s.LastCompactionTime.IsZero() {
			fmt.Fprintf(&b, " (last %s ago", time.Since(s.LastCompactionTime).Round(time.Second).String())
			if s.LastCompactionFocus != "" {
				fmt.Fprintf(&b, ", focus: %s", s.LastCompactionFocus)
			}
			b.WriteString(")")
		}
		b.WriteByte('\n')
	}

	// Checkpoints section.
	if s.CheckpointCount == 0 {
		// Deliberately does not name mark_task_done: under
		// --checkpoint=operator the model has no such tool, and an
		// operator hunting for why it never fires one it was never
		// given is a support question this line would have caused.
		b.WriteString("  Checkpoints:  none yet (fired by /done, or by the model at a task boundary)\n")
	} else {
		fmt.Fprintf(&b, "  Checkpoints:  %d", s.CheckpointCount)
		if !s.LastCheckpointTime.IsZero() {
			fmt.Fprintf(&b, " (last %s ago", time.Since(s.LastCheckpointTime).Round(time.Second).String())
			if s.LastCheckpointNote != "" {
				note := s.LastCheckpointNote
				if len(note) > 80 {
					note = note[:77] + "..."
				}
				fmt.Fprintf(&b, ", note: %s", note)
			}
			b.WriteString(")")
		}
		b.WriteByte('\n')
	}

	// Total chars summarized — the "how much got compressed"
	// proxy. Hidden when nothing's compressed yet.
	if s.TotalSummaryChars > 0 {
		fmt.Fprintf(&b, "  Summarized:   %d chars across all boundaries\n", s.TotalSummaryChars)
	}

	// Subtask rollup. Only show when subtasks actually ran —
	// most sessions won't use agentic_* wrappers and this row
	// would just be noise.
	if s.SubtaskCount == 0 {
		b.WriteString("  Subtasks:     none yet (fires when the model calls agentic_read_file/grep/fetch_url/research — default on; disable via --agentic-tools=false)\n")
	} else {
		fmt.Fprintf(&b, "  Subtasks:     %d (%d in / %d out tokens, $%.4f rolled up to /stats total)\n",
			s.SubtaskCount, s.SubtaskInputTokens, s.SubtaskOutputTokens, s.SubtaskCostUSD)
	}

	// Per-model breakdown — only populated when >1 model was
	// used (typically parent on Pro/Opus + subtasks on Flash/
	// Haiku via --agentic-small-model). Sorted by descending
	// cost so the priciest model leads the row.
	if len(s.ModelBreakdown) > 0 {
		models := make([]string, 0, len(s.ModelBreakdown))
		for m := range s.ModelBreakdown {
			models = append(models, m)
		}
		sort.Slice(models, func(i, j int) bool {
			return s.ModelBreakdown[models[i]].CostUSD > s.ModelBreakdown[models[j]].CostUSD
		})
		b.WriteString("  Models:       ")
		for i, m := range models {
			t := s.ModelBreakdown[m]
			if i > 0 {
				b.WriteString(" + ")
			}
			fmt.Fprintf(&b, "%s (%d turns, %d in / %d out, $%.4f)", m, t.Turns, t.InputTokens, t.OutputTokens, t.CostUSD)
		}
		b.WriteByte('\n')
	}

	// Digest savings block (#223 Phase 4). Hidden when the wrap
	// layer has recorded nothing — a fresh session or a session
	// with no MCP tool calls.
	//
	// Labeling: "savings vs. no-digest baseline" makes the
	// hypothetical nature explicit — this is what it WOULD have
	// cost without the wrap infra, not a reduction in real spend.
	// Real spend is /stats' totals.
	ds := s.DigestSavings
	if ds.StructuralCalls+ds.AgenticCalls+ds.PassthroughCalls > 0 {
		fmt.Fprintf(&b, "  Digest savings (vs. no-digest baseline):\n")
		if ds.StructuralCalls > 0 {
			fmt.Fprintf(&b, "    Structural: %d calls, %d tokens saved",
				ds.StructuralCalls, ds.StructuralTokensSaved)
			if parentInputRate > 0 {
				gross := float64(ds.StructuralTokensSaved) * parentInputRate / 1_000_000
				fmt.Fprintf(&b, " (~$%.4f)", gross)
			}
			b.WriteByte('\n')
		}
		if ds.AgenticCalls > 0 {
			fmt.Fprintf(&b, "    Agentic:    %d calls, %d tokens saved",
				ds.AgenticCalls, ds.AgenticTokensSaved)
			if parentInputRate > 0 {
				gross := float64(ds.AgenticTokensSaved) * parentInputRate / 1_000_000
				net := gross - ds.AgenticSubagentCostUSD
				fmt.Fprintf(&b, " (~$%.4f net after $%.4f subagent cost)", net, ds.AgenticSubagentCostUSD)
			}
			b.WriteByte('\n')
		}
		if ds.PassthroughCalls > 0 {
			fmt.Fprintf(&b, "    Passthrough: %d calls under threshold (skipped wrap)\n",
				ds.PassthroughCalls)
		}
	}

	return strings.TrimRight(b.String(), "\n")
}
