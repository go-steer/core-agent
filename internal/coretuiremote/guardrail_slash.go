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

package coretuiremote

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	coretui "github.com/go-steer/core-tui/tui"

	"github.com/go-steer/core-agent/v3/pkg/attach"
)

// invokeGuardrail implements /guardrail (alias /guardrails) over the
// attach HTTP endpoints GET /guardrails and POST /guardrails/reset,
// matching the in-process TUI's grammar and rendering.
func (a *Adapter) invokeGuardrail(ctx context.Context, args string) (coretui.SlashResult, error) {
	if args == "" {
		info, err := a.client.Guardrails(ctx, a.sessionPath)
		if err != nil {
			return coretui.SlashResult{}, err
		}
		return coretui.SlashResult{SystemMessage: attach.RenderGuardrails(info)}, nil
	}
	req, usageMsg := parseGuardrailResetArgs(args)
	if usageMsg != "" {
		return coretui.SlashResult{SystemMessage: usageMsg}, nil
	}
	resp, err := a.client.ResetGuardrails(ctx, a.sessionPath, req)
	if err != nil {
		if errors.Is(err, attach.ErrGuardrailRetrip) {
			if resp.Message != "" {
				return coretui.SlashResult{
					SystemMessage: "/guardrail reset refused: " + resp.Message + "\n" + attach.RenderGuardrails(resp.Guardrails),
				}, nil
			}
			return coretui.SlashResult{SystemMessage: "/guardrail reset refused: " + err.Error()}, nil
		}
		return coretui.SlashResult{}, err
	}
	msg := resp.Message
	if msg == "" {
		msg = "Guardrails reset."
	}
	return coretui.SlashResult{SystemMessage: msg + "\n" + attach.RenderGuardrails(resp.Guardrails)}, nil
}

// parseGuardrailResetArgs parses the arguments to `/guardrail reset ...`.
// Returns a non-empty usageMsg on syntax/validation errors so the caller
// renders it as a system message without issuing a network request.
func parseGuardrailResetArgs(args string) (attach.GuardrailResetRequest, string) {
	fields := strings.Fields(args)
	if len(fields) == 0 {
		return attach.GuardrailResetRequest{}, "/guardrail: usage: /guardrail [reset [watchdog|cost_ceiling|all] [+<usd>]]"
	}
	if !strings.EqualFold(fields[0], "reset") {
		return attach.GuardrailResetRequest{}, fmt.Sprintf(
			"/guardrail: unknown subcommand %q — usage: /guardrail [reset [watchdog|cost_ceiling|all] [+<usd>]]", fields[0])
	}
	req := attach.GuardrailResetRequest{}
	for _, f := range fields[1:] {
		switch {
		case strings.HasPrefix(f, "+"):
			usd, err := strconv.ParseFloat(strings.TrimPrefix(f, "+"), 64)
			if err != nil || math.IsNaN(usd) || math.IsInf(usd, 0) || usd <= 0 {
				return attach.GuardrailResetRequest{}, fmt.Sprintf(
					"/guardrail: %q is not a positive dollar amount — write it as +5 or +2.50", f)
			}
			req.AdditionalBudgetUSD = usd
		case f == attach.GuardrailWatchdog, f == attach.GuardrailCostCeiling, f == attach.GuardrailAll:
			req.Guardrail = f
		default:
			return attach.GuardrailResetRequest{}, fmt.Sprintf(
				"/guardrail reset: unknown argument %q — expected watchdog, cost_ceiling, all, or +<usd>", f)
		}
	}
	return req, ""
}

// invokeSubagentCatalog handles bare `/subagent` (no arguments) by
// fetching GET /sessions/<sid>/subagents and formatting the daemon's
// configured subagent catalog.
func (a *Adapter) invokeSubagentCatalog(ctx context.Context) (coretui.SlashResult, error) {
	cat, err := a.client.Subagents(ctx, a.sessionPath)
	if err != nil {
		return coretui.SlashResult{}, err
	}
	if len(cat) == 0 {
		return coretui.SlashResult{
			SystemMessage: "/subagent: no configured sub-agents on this daemon. Pass /subagent <name> <goal> to spawn one.",
		}, nil
	}
	return coretui.SlashResult{SystemMessage: formatSubagentCatalog(cat)}, nil
}

func formatSubagentCatalog(cat []attach.SubagentCatalogInfo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d configured sub-agent(s) on this daemon (remote /subagent <name> <goal> spawns an ad-hoc subagent):", len(cat))
	for _, e := range cat {
		attrs := make([]string, 0, 4)
		model := e.Model
		if model == "" {
			model = "inherit"
		}
		attrs = append(attrs, "model="+model)
		if e.Root != "" {
			attrs = append(attrs, "root="+e.Root)
		}
		if len(e.Modes) > 0 {
			attrs = append(attrs, strings.Join(e.Modes, "+"))
		}
		if len(e.Tools) > 0 {
			attrs = append(attrs, summarizeToolSources(e.Tools))
		} else {
			attrs = append(attrs, "no tools")
		}
		line := fmt.Sprintf("\n  • %s [%s]", e.Name, strings.Join(attrs, ", "))
		if e.Description != "" {
			line += " — " + e.Description
		}
		b.WriteString(line)
	}
	return b.String()
}

func summarizeToolSources(tools []attach.ToolInfo) string {
	counts := map[string]int{}
	for _, t := range tools {
		src := t.Source
		if src == "" {
			src = attach.ToolSourceOther
		}
		counts[src]++
	}
	var parts []string
	for _, src := range []string{
		attach.ToolSourceBuiltin,
		attach.ToolSourceMCP,
		attach.ToolSourceSkill,
		attach.ToolSourceSubagent,
		attach.ToolSourceOther,
	} {
		if n := counts[src]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, src))
		}
	}
	return fmt.Sprintf("%d tools: %s", len(tools), strings.Join(parts, ", "))
}
