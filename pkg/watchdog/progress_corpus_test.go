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

// Progress-guardrail corpus tests (#713): realistic negative (healthy)
// and positive (runaway) session replays carrying real JSON tool arguments
// and per-turn spend, complementing testdata/corpus/gke-drill.jsonl (whose
// args are redacted to 16-char opaque hashes).

package watchdog_test

import (
	"fmt"
	"testing"

	"github.com/go-steer/core-agent/v3/pkg/watchdog"
)

type progressStep struct {
	turnStart bool
	call      *watchdog.ToolCall
	result    *watchdog.ToolResult
	text      string
	spend     *watchdog.SpendObservation
}

func replayProgress(w *watchdog.DefaultWatchdog, steps []progressStep) []watchdog.Alert {
	var got []watchdog.Alert
	for _, st := range steps {
		if st.turnStart {
			w.ObserveTurnStart()
		}
		if st.call != nil {
			w.ObserveToolCall(*st.call)
		}
		if st.result != nil {
			w.ObserveToolResult(*st.result)
		}
		if st.text != "" {
			w.ObserveAssistantText(st.text)
		}
		if st.spend != nil {
			w.ObserveSpend(*st.spend)
		}
		got = append(got, w.Check()...)
	}
	return got
}

// TestProgressCorpus_HealthySessionsRemainSilent verifies zero false
// positives on realistic healthy iterative coding and Kubernetes triage
// sessions under NewDefaultWatchdog (and with an opt-in MaxCostUSD cap).
func TestProgressCorpus_HealthySessionsRemainSilent(t *testing.T) {
	t.Parallel()

	t.Run("healthy iterative coding session", func(t *testing.T) {
		t.Parallel()
		var steps []progressStep
		cost := 0.0
		turns := 0
		stepSpend := func(delta float64) *watchdog.SpendObservation {
			cost += delta
			turns++
			return &watchdog.SpendObservation{SessionCostUSD: cost, Turns: turns}
		}

		steps = append(steps, progressStep{turnStart: true})
		// Read 10 distinct files + paginate one large file across 4 slices.
		for i := 0; i < 6; i++ {
			c := watchdog.ToolCall{Name: "read_file", Args: fmt.Sprintf(`{"path":"pkg/mod%d.go","offset":1,"limit":200}`, i)}
			r := watchdog.ToolResult{Name: "read_file", Digest: fmt.Sprintf("file-%d", i)}
			steps = append(steps, progressStep{call: &c, result: &r, text: "Inspecting module."})
		}
		steps = append(steps, progressStep{spend: stepSpend(0.12)})
		for i := 0; i < 4; i++ {
			c := watchdog.ToolCall{Name: "read_file", Args: fmt.Sprintf(`{"path":"pkg/agent/agent.go","offset":%d,"limit":200}`, 1+i*200)}
			r := watchdog.ToolResult{Name: "read_file", Digest: fmt.Sprintf("slice-%d", i)}
			steps = append(steps, progressStep{call: &c, result: &r, text: "Reading next chunk."})
		}
		steps = append(steps, progressStep{spend: stepSpend(0.14)})

		// Iterative edit -> test -> edit -> test across 5 cycles ($0.75 total,
		// but each edit resets the no-progress baseline).
		for i := 0; i < 5; i++ {
			ec := watchdog.ToolCall{
				Name: "edit_file",
				Args: fmt.Sprintf(`{"path":"pkg/mod0.go","old_str":"func step%d() { return %d }","new_str":"func step%d() { return %d }"}`, i, i, i, i+100),
			}
			er := watchdog.ToolResult{Name: "edit_file", Digest: fmt.Sprintf("edit-%d", i)}
			bc := watchdog.ToolCall{Name: "bash", Args: fmt.Sprintf(`{"command":"go test -race ./pkg/mod%d"}`, i)}
			br := watchdog.ToolResult{Name: "bash", Digest: fmt.Sprintf("test-%d", i)}
			steps = append(steps,
				progressStep{call: &ec, result: &er, spend: stepSpend(0.10), text: "Applied edit."},
				progressStep{call: &bc, result: &br, spend: stepSpend(0.08), text: "Tests passed."},
			)
		}

		w := watchdog.NewDefaultWatchdog()
		w.ConfigureSpendWithoutProgress(0.50, 1.00, 8)
		if alerts := replayProgress(w, steps); len(alerts) != 0 {
			t.Fatalf("healthy iterative coding session raised alerts: %+v", alerts)
		}
	})

	t.Run("healthy GKE multi-pod triage ending in alert", func(t *testing.T) {
		t.Parallel()
		var steps []progressStep
		steps = append(steps, progressStep{turnStart: true})
		// Record plan (progress), inspect 8 distinct pods across namespaces,
		// check logs on 2 crashing pods, send alert — total ~$0.32 / 5 turns.
		rpCall := watchdog.ToolCall{Name: "record_plan", Args: `{"plan":"Inspect failing pods in payments"}`}
		rpRes := watchdog.ToolResult{Name: "record_plan", Digest: "plan-1"}
		steps = append(steps, progressStep{
			call: &rpCall, result: &rpRes,
			spend: &watchdog.SpendObservation{SessionCostUSD: 0.06, Turns: 1},
			text:  "Plan recorded.",
		})
		for i := 0; i < 8; i++ {
			c := watchdog.ToolCall{
				Name: "gke_get_k8s_resource",
				Args: fmt.Sprintf(`{"cluster":"prod-us","namespace":"payments","kind":"Pod","name":"api-%d"}`, i),
			}
			r := watchdog.ToolResult{Name: "gke_get_k8s_resource", Digest: fmt.Sprintf("pod-%d", i)}
			steps = append(steps, progressStep{call: &c, result: &r, text: "Checked pod."})
		}
		steps = append(steps, progressStep{spend: &watchdog.SpendObservation{SessionCostUSD: 0.22, Turns: 4}})
		alCall := watchdog.ToolCall{Name: "alert", Args: `{"target":"oncall","summary":"OOMKilled in api-3"}`}
		alRes := watchdog.ToolResult{Name: "alert", Digest: "alert-1"}
		steps = append(steps, progressStep{
			call: &alCall, result: &alRes,
			spend: &watchdog.SpendObservation{SessionCostUSD: 0.30, Turns: 5},
			text:  "Alert sent.",
		})

		w := watchdog.NewDefaultWatchdog()
		w.ConfigureSpendWithoutProgress(0.50, 1.00, 8)
		if alerts := replayProgress(w, steps); len(alerts) != 0 {
			t.Fatalf("healthy GKE triage session raised alerts: %+v", alerts)
		}
	})
}

// TestProgressCorpus_RunawaySessionsCaughtBeforeCeiling replays #713's
// observed failure mode: 22+ cheap, individually distinct broadening query
// calls burning $0.73+ without writing an artifact, alert, or checkpoint.
func TestProgressCorpus_RunawaySessionsCaughtBeforeCeiling(t *testing.T) {
	t.Parallel()

	var steps []progressStep
	steps = append(steps, progressStep{turnStart: true})

	// 22 turns at ~$0.07/turn ($1.54 total, far below a $5.00 session ceiling),
	// alternating slightly broadened gke_list_pods queries with brief narration
	// and an occasional gke_list_events interleave so tools-without-text,
	// no-new-state, repeated-tool-call, dominant-tool-call, and
	// repeated-tool-name all stay silent.
	for i := 1; i <= 22; i++ {
		var c watchdog.ToolCall
		if i%5 == 0 {
			c = watchdog.ToolCall{
				Name: "gke_list_events",
				Args: fmt.Sprintf(`{"cluster":"prod-us","namespace":"ns-%d"}`, i),
			}
		} else {
			c = watchdog.ToolCall{
				Name: "gke_list_pods",
				Args: fmt.Sprintf(`{"cluster":"prod-us","namespace":"payments","label_selector":"app=api","limit":%d,"page_token":"p-%d"}`, i*10, i),
			}
		}
		r := watchdog.ToolResult{Name: c.Name, Digest: fmt.Sprintf("resp-%d", i)}
		sp := watchdog.SpendObservation{SessionCostUSD: float64(i) * 0.07, Turns: i}
		steps = append(steps, progressStep{
			call:   &c,
			result: &r,
			text:   fmt.Sprintf("Turn %d: broadening search slightly.", i),
			spend:  &sp,
		})
	}

	w := watchdog.NewDefaultWatchdog()
	w.ConfigureSpendWithoutProgress(0.50, 1.00, 8)

	type emitted struct {
		alert watchdog.Alert
		turn  int
		cost  float64
	}
	var log []emitted
	var curTurn int
	var curCost float64
	for _, s := range steps {
		if s.turnStart {
			w.ObserveTurnStart()
		}
		if s.call != nil {
			w.ObserveToolCall(*s.call)
		}
		if s.result != nil {
			w.ObserveToolResult(*s.result)
		}
		if s.text != "" {
			w.ObserveAssistantText(s.text)
		}
		if s.spend != nil {
			curTurn = s.spend.Turns
			curCost = s.spend.SessionCostUSD
			w.ObserveSpend(*s.spend)
		}
		for _, a := range w.Check() {
			log = append(log, emitted{alert: a, turn: curTurn, cost: curCost})
		}
	}

	var gotNearDup bool
	var warnTurn, critTurn int
	var warnCost, critCost float64
	for _, e := range log {
		switch {
		case e.alert.Signal == "near-duplicate-tool-call" && e.alert.Severity == watchdog.SeverityWarn:
			gotNearDup = true
		case e.alert.Signal == "spend-without-progress" && e.alert.Severity == watchdog.SeverityWarn:
			warnTurn, warnCost = e.turn, e.cost
		case e.alert.Signal == "spend-without-progress" && e.alert.Severity == watchdog.SeverityCritical && e.alert.Scope == watchdog.ScopeTurn:
			critTurn, critCost = e.turn, e.cost
		}
	}
	if !gotNearDup {
		t.Errorf("expected near-duplicate-tool-call Warn on #713 broadening replay; got %+v", log)
	}
	if warnTurn != 8 || warnCost < 0.55 || warnCost > 0.57 {
		t.Errorf("spend-without-progress Warn fired at turn=%d cost=$%.2f, want turn=8 cost=$0.56; log=%+v", warnTurn, warnCost, log)
	}
	if critTurn != 15 || critCost < 1.04 || critCost > 1.06 {
		t.Errorf("spend-without-progress Critical fired at turn=%d cost=$%.2f, want turn=15 cost=$1.05; log=%+v", critTurn, critCost, log)
	}
}

// TestProgressCorpus_QuietPeriodicMonitorStaysSilent verifies that a healthy
// monitoring daemon waking 15 times to run 4 read-only checks with a fresh
// `since` timestamp and $0.10 spend per wake ($1.50 / 60 calls total) stays
// 100% silent under NewDefaultWatchdog + opt-in MaxCostUSD.
func TestProgressCorpus_QuietPeriodicMonitorStaysSilent(t *testing.T) {
	t.Parallel()

	w := watchdog.NewDefaultWatchdog()
	w.ConfigureSpendWithoutProgress(0.50, 1.00, 8)

	var steps []progressStep
	turns := 0
	cost := 0.0
	for wake := 1; wake <= 15; wake++ {
		steps = append(steps, progressStep{turnStart: true})
		for q := 1; q <= 4; q++ {
			turns++
			cost += 0.025
			name := "gke_list_pods"
			if q == 4 {
				name = "gke_list_events"
			}
			c := watchdog.ToolCall{
				Name: name,
				Args: fmt.Sprintf(`{"cluster":"prod-us","namespace":"payments","since":"2026-11-30T12:%02d:00Z","limit":%d}`, wake, q*10),
			}
			r := watchdog.ToolResult{Name: c.Name, Digest: fmt.Sprintf("wake-%d-q-%d", wake, q)}
			sp := watchdog.SpendObservation{SessionCostUSD: cost, Turns: turns}
			steps = append(steps, progressStep{call: &c, result: &r, spend: &sp})
		}
		steps = append(steps, progressStep{text: "All pods healthy."})
	}
	if alerts := replayProgress(w, steps); len(alerts) != 0 {
		t.Fatalf("quiet periodic monitor daemon raised false alerts: %+v", alerts)
	}
}
