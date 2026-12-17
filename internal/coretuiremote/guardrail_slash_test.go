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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-steer/core-agent/v3/internal/attachclient"
	"github.com/go-steer/core-agent/v3/pkg/attach"
)

func TestSlashCommands_AdvertisesGuardrailAndSubagentAlias(t *testing.T) {
	t.Parallel()

	a := &Adapter{}
	var foundGuardrail, foundSubagent bool
	for _, spec := range a.SlashCommands() {
		if spec.Name == "guardrail" {
			foundGuardrail = true
			if !slices.Contains(spec.Aliases, "guardrails") {
				t.Errorf("/guardrail missing guardrails alias: %+v", spec.Aliases)
			}
		}
		if spec.Name == "subagent" {
			foundSubagent = true
			if !slices.Contains(spec.Aliases, "sub") {
				t.Errorf("/subagent missing sub alias: %+v", spec.Aliases)
			}
		}
	}
	if !foundGuardrail {
		t.Error("SlashCommands() does not advertise /guardrail")
	}
	if !foundSubagent {
		t.Error("SlashCommands() does not advertise /subagent")
	}
}

func TestInvokeSlash_Guardrail(t *testing.T) {
	t.Parallel()

	var resetHits int
	var lastReq attach.GuardrailResetRequest
	resetStatus := http.StatusOK
	resetResp := attach.GuardrailResetResponse{
		Reset:          []string{attach.GuardrailCostCeiling},
		BudgetAddedUSD: 5,
		Message:        "Cleared cost_ceiling (+$5.00).",
		Guardrails: attach.GuardrailInfo{
			Watchdog:    attach.WatchdogInfo{Mode: "enforce"},
			CostCeiling: attach.CostCeilingInfo{MaxSessionUSD: 15, SessionCostUSD: 10.25},
		},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sessions/s1/guardrails":
			_ = json.NewEncoder(w).Encode(attach.GuardrailInfo{
				Halted:   true,
				Watchdog: attach.WatchdogInfo{Mode: "enforce"},
				CostCeiling: attach.CostCeilingInfo{
					MaxSessionUSD:  10,
					SessionCostUSD: 10.25,
					MaxDailyUSD:    25,
					DailyCostUSD:   12.50,
					Tripped:        true,
					Reason:         "session ceiling reached",
					WouldRetrip:    true,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/sessions/s1/guardrails/reset":
			resetHits++
			_ = json.NewDecoder(r.Body).Decode(&lastReq)
			w.WriteHeader(resetStatus)
			_ = json.NewEncoder(w).Encode(resetResp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	parsed, err := attachclient.ParseURL(ts.URL)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	a := New(attachclient.New(parsed, "", 0), "/sessions/s1")

	// Bare /guardrail reads state.
	res, err := a.InvokeSlash(context.Background(), "guardrail", "")
	if err != nil {
		t.Fatalf("bare /guardrail: %v", err)
	}
	if !strings.Contains(res.SystemMessage, "session ceiling reached") || !strings.Contains(res.SystemMessage, "$25.00") {
		t.Fatalf("bare /guardrail output = %q", res.SystemMessage)
	}

	// Alias /guardrails reset cost_ceiling +5.
	res, err = a.InvokeSlash(context.Background(), "guardrails", "reset cost_ceiling +5")
	if err != nil {
		t.Fatalf("/guardrails reset: %v", err)
	}
	if lastReq.Guardrail != attach.GuardrailCostCeiling || lastReq.AdditionalBudgetUSD != 5 {
		t.Fatalf("reset req = %+v", lastReq)
	}
	if !strings.Contains(res.SystemMessage, "Cleared cost_ceiling") {
		t.Fatalf("reset output = %q", res.SystemMessage)
	}

	// 409 retrip refusal renders refusal + post-refusal state cleanly.
	resetStatus = http.StatusConflict
	resetResp = attach.GuardrailResetResponse{
		Reset:   []string{},
		Message: "spent $10.25 of $10.00; add budget",
		Guardrails: attach.GuardrailInfo{
			Halted:      true,
			CostCeiling: attach.CostCeilingInfo{MaxSessionUSD: 10, SessionCostUSD: 10.25, Tripped: true, WouldRetrip: true},
		},
	}
	res, err = a.InvokeSlash(context.Background(), "guardrail", "reset")
	if err != nil {
		t.Fatalf("409 /guardrail reset returned unexpected err: %v", err)
	}
	if !strings.Contains(res.SystemMessage, "refused") || !strings.Contains(res.SystemMessage, "$10.25") {
		t.Fatalf("409 output = %q", res.SystemMessage)
	}

	// Empty/whitespace input to parseGuardrailResetArgs never panics.
	if _, msg := parseGuardrailResetArgs("   "); msg == "" {
		t.Error("parseGuardrailResetArgs(whitespace) returned empty usage message")
	}

	// Bad syntax never hits the server.
	hitsBefore := resetHits
	for _, bad := range []string{"status", "reset bogus", "reset +0", "reset +-2", "reset +NaN", "reset +Inf"} {
		res, err := a.InvokeSlash(context.Background(), "guardrail", bad)
		if err != nil {
			t.Fatalf("bad args %q returned err: %v", bad, err)
		}
		if res.SystemMessage == "" {
			t.Errorf("bad args %q produced empty message", bad)
		}
	}
	if resetHits != hitsBefore {
		t.Errorf("bad syntax made %d server calls, want 0", resetHits-hitsBefore)
	}
}

func TestInvokeSlashAsync_SubagentCatalogAndSpawn(t *testing.T) {
	t.Parallel()

	catalog := []attach.SubagentCatalogInfo{
		{
			Name:        "researcher",
			Description: "read-only codebase search",
			Model:       "gemini-2.5-flash",
			Root:        "/workspace",
			Modes:       []string{"sync", "async"},
			Tools: []attach.ToolInfo{
				{Name: "read_file", Source: attach.ToolSourceBuiltin},
				{Name: "grep", Source: attach.ToolSourceBuiltin},
			},
		},
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sessions/s1/subagents":
			_ = json.NewEncoder(w).Encode(map[string]any{"subagents": catalog})
		case r.Method == http.MethodPost && r.URL.Path == "/sessions/s1/slash/subagent":
			var spec attach.SubagentSpec
			_ = json.NewDecoder(r.Body).Decode(&spec)
			_ = json.NewEncoder(w).Encode(attach.SubagentSpawnResponse{
				Name:      spec.Name,
				StartedAt: time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	parsed, err := attachclient.ParseURL(ts.URL)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	a := New(attachclient.New(parsed, "", 0), "/sessions/s1")

	// Bare /subagent lists configured catalog.
	preamble, ch := a.InvokeSlashAsync(context.Background(), "subagent", "")
	if preamble != "Fetching configured subagents…" {
		t.Errorf("preamble = %q, want %q", preamble, "Fetching configured subagents…")
	}
	out := <-ch
	if out.Err != nil {
		t.Fatalf("bare /subagent err: %v", out.Err)
	}
	for _, want := range []string{"1 configured sub-agent(s)", "researcher", "model=gemini-2.5-flash", "root=/workspace", "sync+async", "2 tools: 2 builtin"} {
		if !strings.Contains(out.Res.SystemMessage, want) {
			t.Errorf("catalog output missing %q:\n%s", want, out.Res.SystemMessage)
		}
	}

	// Empty catalog via /sub alias.
	catalog = nil
	_, ch = a.InvokeSlashAsync(context.Background(), "sub", "   ")
	out = <-ch
	if out.Err != nil {
		t.Fatalf("empty /sub err: %v", out.Err)
	}
	if !strings.Contains(out.Res.SystemMessage, "no configured sub-agents") {
		t.Errorf("empty catalog output = %q", out.Res.SystemMessage)
	}

	// Non-empty /subagent still spawns via POST /slash/subagent.
	preamble, ch = a.InvokeSlashAsync(context.Background(), "subagent", "researcher check pods")
	if preamble != "Spawning subagent…" {
		t.Errorf("spawn preamble = %q, want %q", preamble, "Spawning subagent…")
	}
	out = <-ch
	if out.Err != nil {
		t.Fatalf("spawn err: %v", out.Err)
	}
	if !strings.Contains(out.Res.SystemMessage, `spawned "researcher"`) {
		t.Errorf("spawn output = %q", out.Res.SystemMessage)
	}
}
