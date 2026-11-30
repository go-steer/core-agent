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

package watchdog

import (
	"fmt"
	"strings"
	"testing"
)

func defaultNearDup() *NearDuplicateToolCallSignal {
	return NewNearDuplicateToolCallSignal(
		DefaultNearDuplicateWindow,
		DefaultNearDuplicateThreshold,
		DefaultNearDuplicateSimilarity,
	)
}

func TestNearDuplicateToolCallSignal_CatchesBroadeningAndPaginationTweaks(t *testing.T) {
	t.Parallel()

	// #713 shape: broadening filters / tweaking limit/page_token on the
	// same cluster & namespace, with occasional other reads interleaved so
	// exact-arg detectors and consecutive repeated-tool-name both stay silent.
	calls := []ToolCall{
		call("gke_list_pods", `{"cluster":"prod-us-east","namespace":"payments","label_selector":"app=api","limit":10}`),
		call("gke_list_pods", `{"cluster":"prod-us-east","namespace":"payments","label_selector":"app=api","limit":20}`),
		call("gke_list_events", `{"cluster":"prod-us-east","namespace":"payments"}`),
		call("gke_list_pods", `{"cluster":"prod-us-east","namespace":"payments","label_selector":"app=api,tier=web","limit":20}`),
		call("gke_list_pods", `{"cluster":"prod-us-east","namespace":"payments","label_selector":"app=api","limit":50}`),
		call("gke_list_pods", `{"cluster":"prod-us-east","namespace":"payments","limit":50}`),
		call("gke_list_events", `{"cluster":"prod-us-east","namespace":"kube-system"}`),
		call("gke_list_pods", `{"cluster":"prod-us-east","namespace":"payments","limit":100}`),
		call("gke_list_pods", `{"cluster":"prod-us-east","namespace":"payments","limit":200,"page_token":"tok-2"}`),
	}

	alerts := feed(defaultNearDup(), calls...)
	if len(alerts) != 1 {
		t.Fatalf("got %d alerts, want exactly 1: %+v", len(alerts), alerts)
	}
	got := alerts[0]
	if got.Signal != "near-duplicate-tool-call" {
		t.Errorf("Signal = %q, want near-duplicate-tool-call", got.Signal)
	}
	if got.Severity != SeverityWarn {
		t.Errorf("Severity = %q, want warn", got.Severity)
	}
	if !strings.Contains(got.Reason, "gke_list_pods") {
		t.Errorf("Reason should name looping tool: %q", got.Reason)
	}
	if !strings.Contains(got.Guidance, "gke_list_pods") {
		t.Errorf("Guidance should name looping tool: %q", got.Guidance)
	}

	// Verify the gap: every exact-arg detector and repeated-tool-name stay silent.
	if a := feed(NewRepeatedToolCallSignal(DefaultRepeatThreshold), calls...); len(a) != 0 {
		t.Errorf("repeated-tool-call unexpectedly fired: %+v", a)
	}
	if a := feed(NewAlternatingCycleSignal(DefaultCycleMaxPeriod, DefaultCycleRepeats), calls...); len(a) != 0 {
		t.Errorf("alternating-tool-cycle unexpectedly fired: %+v", a)
	}
	if a := feed(NewDominantToolCallSignal(DefaultDominantWindow, DefaultDominantThreshold,
		DefaultDominantDeferRun, DefaultDominantDeferPeriod), calls...); len(a) != 0 {
		t.Errorf("dominant-tool-call unexpectedly fired: %+v", a)
	}
	if a := feed(NewRepeatedToolNameSignal(DefaultToolNameRun, DefaultRepeatThreshold), calls...); len(a) != 0 {
		t.Errorf("repeated-tool-name unexpectedly fired: %+v", a)
	}
}

func TestNearDuplicateToolCallSignal_CatchesGrepAndBashTweaks(t *testing.T) {
	t.Parallel()

	t.Run("grep regex casing and glob tweaks on same path", func(t *testing.T) {
		t.Parallel()
		calls := []ToolCall{
			call("grep", `{"path":"pkg/agent","pattern":"costCeiling"}`),
			call("grep", `{"path":"pkg/agent","pattern":"cost_ceiling"}`),
			call("grep", `{"path":"pkg/agent","pattern":"CostCeiling"}`),
			call("grep", `{"path":"pkg/agent","pattern":"costCeiling","glob":"*.go"}`),
			call("grep", `{"path":"pkg/agent","pattern":"costCeilingUSD"}`),
			call("grep", `{"path":"pkg/agent","pattern":"cost_ceiling_usd"}`),
			call("grep", `{"path":"pkg/agent","pattern":"costCeiling","context":3}`),
		}
		alerts := feed(defaultNearDup(), calls...)
		if len(alerts) != 1 || alerts[0].Signal != "near-duplicate-tool-call" {
			t.Fatalf("alerts = %+v, want 1 near-duplicate-tool-call", alerts)
		}
	})

	t.Run("bash kubectl logs tail and since tweaks", func(t *testing.T) {
		t.Parallel()
		calls := []ToolCall{
			call("bash", `{"command":"kubectl logs deploy/api -n payments --tail=50"}`),
			call("bash", `{"command":"kubectl logs deploy/api -n payments --tail=100"}`),
			call("bash", `{"command":"kubectl logs deploy/api -n payments --tail=200"}`),
			call("bash", `{"command":"kubectl logs deploy/api -n payments --tail=500"}`),
			call("bash", `{"command":"kubectl logs deploy/api -n payments --tail=1000"}`),
			call("bash", `{"command":"kubectl logs deploy/api -n payments --tail=1500"}`),
			call("bash", `{"command":"kubectl logs deploy/api -n payments --tail=2000"}`),
		}
		alerts := feed(defaultNearDup(), calls...)
		if len(alerts) != 1 || alerts[0].Signal != "near-duplicate-tool-call" {
			t.Fatalf("alerts = %+v, want 1 near-duplicate-tool-call", alerts)
		}
	})

	t.Run("fetch_url same base path with query pagination", func(t *testing.T) {
		t.Parallel()
		var calls []ToolCall
		for i := 1; i <= DefaultNearDuplicateThreshold; i++ {
			calls = append(calls, call("fetch_url", fmt.Sprintf(`{"url":"https://api.example.com/v1/incidents/42/events?page=%d&limit=50"}`, i)))
		}
		alerts := feed(defaultNearDup(), calls...)
		if len(alerts) != 1 || alerts[0].Signal != "near-duplicate-tool-call" {
			t.Fatalf("alerts = %+v, want 1 near-duplicate-tool-call", alerts)
		}
	})
}

func TestNearDuplicateToolCallSignal_DoesNotTripOnLegitimateWork(t *testing.T) {
	t.Parallel()

	var distinctFiles []ToolCall
	for i := 0; i < 12; i++ {
		distinctFiles = append(distinctFiles, call("read_file", fmt.Sprintf(`{"path":"pkg/file_%d.go","offset":1,"limit":200}`, i)))
	}

	var sequentialFilePages []ToolCall
	for i := 0; i < 12; i++ {
		sequentialFilePages = append(sequentialFilePages, call("read_file", fmt.Sprintf(`{"path":"pkg/agent/agent.go","offset":%d,"limit":200}`, 1+i*200)))
	}

	var distinctPods []ToolCall
	for i := 0; i < 12; i++ {
		distinctPods = append(distinctPods, call("gke_get_k8s_resource", fmt.Sprintf(`{"cluster":"prod","namespace":"payments","kind":"Pod","name":"api-pod-%d"}`, i)))
	}

	var distinctNamespaces []ToolCall
	for i := 0; i < 12; i++ {
		distinctNamespaces = append(distinctNamespaces, call("gke_list_pods", fmt.Sprintf(`{"cluster":"prod","namespace":"ns-%d","limit":50}`, i)))
	}

	var distinctGrepPatterns []ToolCall
	for _, pat := range []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta", "eta", "theta", "iota", "kappa"} {
		distinctGrepPatterns = append(distinctGrepPatterns, call("grep", fmt.Sprintf(`{"path":"pkg/agent","pattern":"%s"}`, pat)))
	}

	var distinctEdits []ToolCall
	for i := 0; i < 10; i++ {
		distinctEdits = append(distinctEdits, call("edit_file", fmt.Sprintf(`{"path":"pkg/agent/agent.go","old_str":"func oldFunc%d() { return %d }","new_str":"func newHandler%d() { return %d }"}`, i, i*10, i, i*10+1)))
	}

	var distinctURLs []ToolCall
	for i := 0; i < 10; i++ {
		distinctURLs = append(distinctURLs, call("fetch_url", fmt.Sprintf(`{"url":"https://docs.example.com/guide/page-%d?format=md"}`, i)))
	}

	var waitAndVerifyCalls []ToolCall
	for i := 0; i < 10; i++ {
		waitAndVerifyCalls = append(waitAndVerifyCalls, call("wait_and_verify", fmt.Sprintf(`{"tool":"gke_get_pod","cluster":"prod","timeout_seconds":%d}`, 10+i)))
	}

	var opaqueHashes []ToolCall
	for i := 0; i < 12; i++ {
		opaqueHashes = append(opaqueHashes, call("gke_get_k8s_resource", fmt.Sprintf("%016x", i+1)))
	}

	tests := []struct {
		name  string
		calls []ToolCall
	}{
		{"distinct files with shared limit/offset", distinctFiles},
		{"sequential non-overlapping file pagination", sequentialFilePages},
		{"distinct pods in same cluster and namespace", distinctPods},
		{"distinct namespaces in same cluster", distinctNamespaces},
		{"distinct grep patterns in same directory", distinctGrepPatterns},
		{"distinct edits to the same file", distinctEdits},
		{"distinct URLs with same query param", distinctURLs},
		{"wait_and_verify is exempt", waitAndVerifyCalls},
		{"opaque single-token hex hashes", opaqueHashes},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if alerts := feed(defaultNearDup(), tc.calls...); len(alerts) != 0 {
				t.Errorf("fired on legitimate work: %+v", alerts)
			}
		})
	}
}

func TestNearDuplicateToolCallSignal_DefersToExactDetectors(t *testing.T) {
	t.Parallel()

	t.Run("exact consecutive repeat defers by default", func(t *testing.T) {
		t.Parallel()
		calls := make([]ToolCall, DefaultNearDuplicateThreshold)
		for i := range calls {
			calls[i] = call("gke_list_clusters", `{"project":"prod"}`)
		}
		if alerts := feed(defaultNearDup(), calls...); len(alerts) != 0 {
			t.Errorf("exact repeat should defer to repeated-tool-call; got %+v", alerts)
		}
		// Standalone with deference disabled catches exact repeats too.
		standalone := NewNearDuplicateToolCallSignal(DefaultNearDuplicateWindow, DefaultNearDuplicateThreshold, DefaultNearDuplicateSimilarity)
		standalone.DeferRun = 0
		standalone.DeferCyclePeriod = 0
		standalone.DeferDominant = 0
		if alerts := feed(standalone, calls...); len(alerts) != 1 {
			t.Errorf("standalone near-dup got %d alerts on exact repeat, want 1", len(alerts))
		}
	})

	t.Run("exact path-suffix equivalents defer", func(t *testing.T) {
		t.Parallel()
		paths := []string{"main.go", "./main.go", "/workspace/main.go", "dir/../main.go", "main.go", "/workspace/main.go", "./main.go"}
		var calls []ToolCall
		for _, p := range paths {
			calls = append(calls, call("read_file", fmt.Sprintf(`{"path":%q}`, p)))
		}
		if alerts := feed(defaultNearDup(), calls...); len(alerts) != 0 {
			t.Errorf("path-equivalent repeat should defer to repeated-tool-call; got %+v", alerts)
		}
	})

	t.Run("exact dominant interleaved cluster defers", func(t *testing.T) {
		t.Parallel()
		var calls []ToolCall
		for i := 0; i < 4; i++ {
			calls = append(calls,
				call("gke_list_clusters", `{"project":"prod"}`),
				call("gke_list_clusters", `{"project":"prod"}`),
				call("gke_get_pod", fmt.Sprintf(`{"name":"p-%d"}`, i)),
			)
		}
		if alerts := feed(defaultNearDup(), calls...); len(alerts) != 0 {
			t.Errorf("pure exact dominant cluster should defer to dominant-tool-call; got %+v", alerts)
		}
	})
}

func TestNearDuplicateToolCallSignal_ResetsOnMeaningfulProgress(t *testing.T) {
	t.Parallel()

	s := defaultNearDup()
	// Feed Threshold-1 near-duplicate calls — one short of tripping.
	for i := 1; i < DefaultNearDuplicateThreshold; i++ {
		if a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(`{"cluster":"prod","namespace":"pay","limit":%d}`, i*10))); a != nil {
			t.Fatalf("unexpected early alert on call %d: %+v", i, a)
		}
	}

	// Failed or no-op result must NOT reset the window.
	s.ObserveToolResult(ToolResult{Name: "write_file", Error: "permission denied"})
	s.ObserveToolResult(ToolResult{Name: "mark_task_done", NoOp: true})
	s.ObserveToolResult(ToolResult{Name: "record_plan", UpdatedArtifact: "/tmp/plan.md"})

	// A genuine progress result clears the window completely.
	s.ObserveToolResult(ToolResult{Name: "edit_file"})

	// Feeding Threshold-1 more near-duplicates must NOT trip because the
	// progress reset cleared the prior 6 calls.
	for i := 1; i < DefaultNearDuplicateThreshold; i++ {
		if a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(`{"cluster":"prod","namespace":"pay","limit":%d}`, (i+10)*10))); a != nil {
			t.Fatalf("window survived meaningful progress on call %d: %+v", i, a)
		}
	}
	// One more crosses Threshold cleanly (proving re-arming works).
	if a := s.ObserveToolCall(call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":999}`)); a == nil {
		t.Fatal("expected near-duplicate-tool-call after fresh cluster reached threshold")
	}
}

func TestNearDuplicateToolCallSignal_GuidanceIsModelFacing(t *testing.T) {
	t.Parallel()

	var calls []ToolCall
	for i := 1; i <= DefaultNearDuplicateThreshold; i++ {
		calls = append(calls, call("gke_list_pods", fmt.Sprintf(`{"cluster":"prod","namespace":"pay","limit":%d}`, i*10)))
	}
	alerts := feed(defaultNearDup(), calls...)
	if len(alerts) != 1 {
		t.Fatalf("got %d alerts, want 1", len(alerts))
	}
	for _, forbidden := range []string{"/interrupt", "--watchdog", "safety.progress_guard", "operator"} {
		if strings.Contains(alerts[0].Guidance, forbidden) {
			t.Errorf("Guidance mentions operator control %q: %q", forbidden, alerts[0].Guidance)
		}
	}
	if !strings.Contains(alerts[0].Reason, "/interrupt") {
		t.Errorf("Reason should mention /interrupt for operator: %q", alerts[0].Reason)
	}
}

func TestNewDefaultWatchdog_WiresNearDuplicateSignal(t *testing.T) {
	t.Parallel()

	w := NewDefaultWatchdog()
	for i := 1; i <= DefaultNearDuplicateThreshold; i++ {
		w.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(`{"cluster":"prod","namespace":"pay","limit":%d}`, i*10)))
	}
	alerts := callsOnly(w.Check())
	if len(alerts) != 1 || alerts[0].Signal != "near-duplicate-tool-call" {
		t.Fatalf("default watchdog alerts = %+v, want exactly one near-duplicate-tool-call", alerts)
	}
	if alerts[0].Severity != SeverityWarn {
		t.Errorf("Severity = %q, want warn", alerts[0].Severity)
	}
}

func TestNewNearDuplicateToolCallSignal_Clamps(t *testing.T) {
	t.Parallel()

	s := NewNearDuplicateToolCallSignal(1, 0, -1)
	if s.Window != 2 || s.Threshold != 2 || s.Similarity != DefaultNearDuplicateSimilarity {
		t.Errorf("clamped = (%d, %d, %v), want (2, 2, %v)", s.Window, s.Threshold, s.Similarity, DefaultNearDuplicateSimilarity)
	}
	s2 := NewNearDuplicateToolCallSignal(5, 99, 2.5)
	if s2.Window != 5 || s2.Threshold != 5 || s2.Similarity != DefaultNearDuplicateSimilarity {
		t.Errorf("clamped = (%d, %d, %v), want (5, 5, %v)", s2.Window, s2.Threshold, s2.Similarity, DefaultNearDuplicateSimilarity)
	}
}

func TestNearDuplicateToolCallSignal_OversizedArgsBounded(t *testing.T) {
	t.Parallel()

	s := defaultNearDup()
	blob := strings.Repeat("x", nearDupMaxArgBytes+256)
	for i := 1; i <= DefaultNearDuplicateWindow; i++ {
		if a := s.ObserveToolCall(call("write_file", fmt.Sprintf(`{"path":"a.txt","content":"%s-%d"}`, blob, i))); a != nil {
			t.Fatalf("oversized args should not fuzzily cluster; got %+v", a)
		}
	}
	for i, e := range s.history {
		if !e.oversized || e.raw != "" || len(e.key) > 128 {
			t.Errorf("history[%d] did not bound oversized entry: oversized=%v len(raw)=%d len(key)=%d", i, e.oversized, len(e.raw), len(e.key))
		}
	}
}

func TestNearDuplicateToolCallSignal_TargetBridgeAndSweepGuards(t *testing.T) {
	t.Parallel()

	t.Run("omitted target key cannot bridge distinct namespaces", func(t *testing.T) {
		t.Parallel()
		calls := []ToolCall{
			call("gke_list_pods", `{"project":"p","location":"us-central1","cluster":"prod","kind":"Pod"}`),
		}
		for i := 1; i <= 8; i++ {
			calls = append(calls, call("gke_list_pods", fmt.Sprintf(
				`{"project":"p","location":"us-central1","cluster":"prod","kind":"Pod","namespace":"ns-%d"}`, i,
			)))
		}
		if alerts := feed(defaultNearDup(), calls...); len(alerts) != 0 {
			t.Errorf("cluster-wide call bridged distinct namespaces into false cluster: %+v", alerts)
		}
	})

	t.Run("bare filename cannot bridge distinct directory paths", func(t *testing.T) {
		t.Parallel()
		calls := []ToolCall{
			call("read_file", `{"path":"main.go","limit":100}`),
		}
		for i := 1; i <= 8; i++ {
			calls = append(calls, call("read_file", fmt.Sprintf(`{"path":"pkg/mod%d/main.go","limit":100}`, i)))
		}
		if alerts := feed(defaultNearDup(), calls...); len(alerts) != 0 {
			t.Errorf("bare filename bridged distinct paths into false cluster: %+v", alerts)
		}
	})

	t.Run("sweeping distinct clusters stays silent", func(t *testing.T) {
		t.Parallel()
		var calls []ToolCall
		for i := 1; i <= 10; i++ {
			calls = append(calls, call("gke_list_pods", fmt.Sprintf(
				`{"project":"p","location":"us-central1","cluster":"prod-%d","namespace":"default","kind":"Pod","limit":50}`, i,
			)))
		}
		if alerts := feed(defaultNearDup(), calls...); len(alerts) != 0 {
			t.Errorf("distinct cluster sweep triggered false near-duplicate alert: %+v", alerts)
		}
	})
}

func TestNearDuplicateToolCallSignal_CycleDeferenceBothDirections(t *testing.T) {
	t.Parallel()

	t.Run("exact 2-cycle after unrelated leading call defers to alternating-tool-cycle", func(t *testing.T) {
		t.Parallel()
		w := NewDefaultWatchdog()
		calls := []ToolCall{
			call("read_file", `{"path":"README.md"}`),
			call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":10}`),
			call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":20}`),
			call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":10}`),
			call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":20}`),
			call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":10}`),
			call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":20}`),
			call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":10}`),
		}
		for _, c := range calls {
			w.ObserveToolCall(c)
		}
		alerts := callsOnly(w.Check())
		for _, a := range alerts {
			if a.Signal == "near-duplicate-tool-call" {
				t.Errorf("near-duplicate-tool-call double-fired alongside alternating-tool-cycle: %+v", alerts)
			}
		}
	})

	t.Run("short period-4 partial repeat does not falsely defer", func(t *testing.T) {
		t.Parallel()
		// 7 calls (1.75 laps of 4 variants): AlternatingCycleSignal requires 12 calls
		// so it does NOT fire; near-duplicate-tool-call must still catch it.
		calls := []ToolCall{
			call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":10}`),
			call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":20}`),
			call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":30}`),
			call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":40}`),
			call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":10}`),
			call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":20}`),
			call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":30}`),
		}
		alerts := feed(defaultNearDup(), calls...)
		if len(alerts) != 1 || alerts[0].Signal != "near-duplicate-tool-call" {
			t.Errorf("expected near-duplicate-tool-call on 1.75-lap period-4 repeat; got %+v", alerts)
		}
	})
}

func TestNearDuplicateToolCallSignal_EmptyToolNameAlertsOnce(t *testing.T) {
	t.Parallel()

	s := defaultNearDup()
	var alerts []Alert
	for i := 1; i <= DefaultNearDuplicateThreshold+2; i++ {
		if a := s.ObserveToolCall(call("", fmt.Sprintf(`{"cluster":"prod","namespace":"pay","limit":%d}`, i*10))); a != nil {
			alerts = append(alerts, *a)
		}
	}
	if len(alerts) != 1 {
		t.Fatalf("empty tool name got %d alerts, want 1: %+v", len(alerts), alerts)
	}
	if !strings.Contains(alerts[0].Reason, "unnamed tool") {
		t.Errorf("Reason = %q, want mention of unnamed tool", alerts[0].Reason)
	}
}
