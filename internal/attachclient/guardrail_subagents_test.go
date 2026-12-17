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

package attachclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-steer/core-agent/v3/pkg/attach"
)

func TestClient_Subagents(t *testing.T) {
	t.Parallel()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/sessions/s1/subagents" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"subagents": []attach.SubagentCatalogInfo{
				{
					Name:        "researcher",
					Description: "read-only codebase search",
					Model:       "gemini-2.5-flash",
					Root:        "/workspace",
					Modes:       []string{"sync", "async"},
					Tools: []attach.ToolInfo{
						{Name: "read_file", Source: attach.ToolSourceBuiltin},
					},
				},
			},
		})
	}))
	defer ts.Close()

	parsed, err := ParseURL(ts.URL)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	c := New(parsed, "", 0)
	got, err := c.Subagents(context.Background(), "/sessions/s1")
	if err != nil {
		t.Fatalf("Subagents: %v", err)
	}
	if len(got) != 1 || got[0].Name != "researcher" || got[0].Model != "gemini-2.5-flash" {
		t.Fatalf("Subagents = %+v, want researcher entry", got)
	}
}

func TestClient_GuardrailsAndReset(t *testing.T) {
	t.Parallel()

	var lastReq attach.GuardrailResetRequest
	var resetStatus int
	var resetBody any

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/sessions/s1/guardrails":
			_ = json.NewEncoder(w).Encode(attach.GuardrailInfo{
				Halted: true,
				Watchdog: attach.WatchdogInfo{
					Mode: "enforce",
				},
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
			if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
			_ = json.NewDecoder(r.Body).Decode(&lastReq)
			w.WriteHeader(resetStatus)
			switch v := resetBody.(type) {
			case string:
				_, _ = w.Write([]byte(v))
			default:
				_ = json.NewEncoder(w).Encode(v)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	parsed, err := ParseURL(ts.URL)
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	c := New(parsed, "", 0)

	info, err := c.Guardrails(context.Background(), "/sessions/s1")
	if err != nil {
		t.Fatalf("Guardrails: %v", err)
	}
	if !info.Halted || info.CostCeiling.MaxDailyUSD != 25 || info.CostCeiling.DailyCostUSD != 12.50 {
		t.Fatalf("Guardrails = %+v", info)
	}

	// 200 OK reset.
	resetStatus = http.StatusOK
	resetBody = attach.GuardrailResetResponse{
		Reset:          []string{attach.GuardrailCostCeiling},
		BudgetAddedUSD: 5,
		Message:        "Cleared cost_ceiling and added $5.00.",
		Guardrails:     attach.GuardrailInfo{CostCeiling: attach.CostCeilingInfo{MaxSessionUSD: 15, SessionCostUSD: 10.25}},
	}
	resp, err := c.ResetGuardrails(context.Background(), "/sessions/s1", attach.GuardrailResetRequest{
		Guardrail:           attach.GuardrailCostCeiling,
		AdditionalBudgetUSD: 5,
	})
	if err != nil {
		t.Fatalf("ResetGuardrails 200: %v", err)
	}
	if lastReq.Guardrail != attach.GuardrailCostCeiling || lastReq.AdditionalBudgetUSD != 5 {
		t.Fatalf("decoded request = %+v", lastReq)
	}
	if resp.BudgetAddedUSD != 5 || resp.Guardrails.CostCeiling.MaxSessionUSD != 15 {
		t.Fatalf("resp = %+v", resp)
	}

	// 409 Conflict with JSON GuardrailResetResponse wraps ErrGuardrailRetrip
	// without repeating the sentinel text when the daemon already embeds it.
	resetStatus = http.StatusConflict
	resetBody = attach.GuardrailResetResponse{
		Reset:   []string{},
		Message: attach.ErrGuardrailRetrip.Error() + ": spent $10.25 of $10.00 session ceiling; add budget",
		Guardrails: attach.GuardrailInfo{
			Halted:      true,
			CostCeiling: attach.CostCeilingInfo{MaxSessionUSD: 10, SessionCostUSD: 10.25, Tripped: true, WouldRetrip: true},
		},
	}
	resp, err = c.ResetGuardrails(context.Background(), "/sessions/s1", attach.GuardrailResetRequest{})
	if !errors.Is(err, attach.ErrGuardrailRetrip) {
		t.Fatalf("409 err = %v, want ErrGuardrailRetrip", err)
	}
	if strings.Count(err.Error(), attach.ErrGuardrailRetrip.Error()) != 1 {
		t.Fatalf("409 err duplicated sentinel: %q", err.Error())
	}
	if !strings.Contains(resp.Message, "spent $10.25") || !resp.Guardrails.Halted {
		t.Fatalf("409 decoded resp = %+v", resp)
	}

	// 409 Conflict with empty body returns ErrGuardrailRetrip without dangling ": ".
	resetBody = ""
	_, err = c.ResetGuardrails(context.Background(), "/sessions/s1", attach.GuardrailResetRequest{})
	if !errors.Is(err, attach.ErrGuardrailRetrip) || err.Error() != attach.ErrGuardrailRetrip.Error() {
		t.Fatalf("empty 409 err = %q, want %q", err, attach.ErrGuardrailRetrip)
	}

	// 409 Conflict with non-JSON body still wraps ErrGuardrailRetrip.
	resetBody = "would retrip"
	_, err = c.ResetGuardrails(context.Background(), "/sessions/s1", attach.GuardrailResetRequest{})
	if !errors.Is(err, attach.ErrGuardrailRetrip) || !strings.Contains(err.Error(), "would retrip") {
		t.Fatalf("plain 409 err = %v", err)
	}

	// 501 Not Implemented returns httpStatusError, not ErrGuardrailRetrip.
	resetStatus = http.StatusNotImplemented
	resetBody = "guardrail reset capability not registered"
	_, err = c.ResetGuardrails(context.Background(), "/sessions/s1", attach.GuardrailResetRequest{})
	if err == nil || errors.Is(err, attach.ErrGuardrailRetrip) {
		t.Fatalf("501 err = %v, want non-retrip error", err)
	}
}
