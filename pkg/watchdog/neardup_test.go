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
	"math"
	"strings"
	"testing"
	"time"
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

	t.Run("grep regex casing and secondary filter tweaks on same path", func(t *testing.T) {
		t.Parallel()
		calls := []ToolCall{
			call("grep", `{"path":"pkg/agent","pattern":"costCeiling"}`),
			call("grep", `{"path":"pkg/agent","pattern":"cost_ceiling"}`),
			call("grep", `{"path":"pkg/agent","pattern":"CostCeiling"}`),
			call("grep", `{"path":"pkg/agent","pattern":"costCeiling","glob":"*.go"}`),
			call("grep", `{"path":"pkg/agent","pattern":"costCeiling","file_type":"go"}`),
			call("grep", `{"path":"pkg/agent","pattern":"costCeiling","file_type":"md"}`),
			call("grep", `{"path":"pkg/agent","pattern":"costCeiling","include":"*_test.go"}`),
			call("grep", `{"path":"pkg/agent","pattern":"costCeiling","context_lines":5,"limit":50}`),
			call("grep", `{"path":"pkg/agent","pattern":"costCeiling","offset":20,"context":3}`),
		}
		alerts := feed(defaultNearDup(), calls...)
		if len(alerts) != 1 || alerts[0].Signal != "near-duplicate-tool-call" {
			t.Fatalf("alerts = %+v, want 1 near-duplicate-tool-call", alerts)
		}
	})

	t.Run("search query secondary filter and pagination tweaks on same query", func(t *testing.T) {
		t.Parallel()
		calls := []ToolCall{
			call("log_search", `{"path":"prod/payments","query":"severity=ERROR timeout","limit":20,"since":"1h"}`),
			call("log_search", `{"path":"prod/payments","query":"severity=ERROR timeout","limit":50,"since":"2h"}`),
			call("log_search", `{"path":"prod/payments","query":"severity=ERROR timeout","limit":100,"since":"6h"}`),
			call("log_search", `{"path":"prod/payments","query":"severity=ERROR timeout","include":"api","glob":"*.log"}`),
			call("log_search", `{"path":"prod/payments","query":"severity=ERROR timeout","context_lines":5,"limit":100}`),
			call("log_search", `{"path":"prod/payments","query":"severity=ERROR timeout","offset":50,"limit":100}`),
			call("log_search", `{"path":"prod/payments","query":"severity=ERROR timeout","offset":100,"limit":200}`),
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

	var structuredSymbolSweep []ToolCall
	for _, pat := range []string{
		"type Foo struct",
		"type Bar struct",
		"type FooHandler struct",
		"type BarHandler struct",
		"type FooService struct",
		"type FooClient struct",
		"type FooStore struct",
		"type BazRunner struct",
	} {
		structuredSymbolSweep = append(structuredSymbolSweep, call("grep", fmt.Sprintf(`{"path":"pkg/agent","pattern":%q,"glob":"*.go"}`, pat)))
	}

	var spawnAgentFanOut []ToolCall
	for i := 1; i <= 8; i++ {
		spawnAgentFanOut = append(spawnAgentFanOut, call("spawn_agent", fmt.Sprintf(
			`{"agent":"cluster-%d","goal":"Check pod readiness and recent restart loops in payments","wait":true,"tools":["gke_list_pods","gke_list_events"]}`, i,
		)))
	}

	var distinctLocations []ToolCall
	for _, loc := range []string{"us-central1", "us-east1", "us-east4", "us-west1", "europe-west1", "europe-west4", "asia-east1", "asia-northeast1"} {
		distinctLocations = append(distinctLocations, call("gke_list_clusters", fmt.Sprintf(`{"project":"prod","location":%q,"limit":50}`, loc)))
	}

	var distinctRegions []ToolCall
	for _, reg := range []string{"us-central1", "us-east1", "us-east4", "us-west1", "europe-west1", "europe-west4", "asia-east1", "asia-northeast1"} {
		distinctRegions = append(distinctRegions, call("gce_list_instances", fmt.Sprintf(`{"project":"prod","region":%q,"limit":50}`, reg)))
	}

	var distinctZones []ToolCall
	for _, z := range []string{"us-central1-a", "us-central1-b", "us-central1-c", "us-central1-f", "us-east1-b", "us-east1-c", "us-east1-d", "us-west1-a"} {
		distinctZones = append(distinctZones, call("gce_list_disks", fmt.Sprintf(`{"project":"prod","zone":%q,"limit":50}`, z)))
	}

	var distinctDirs []ToolCall
	for _, d := range []string{"/srv/a", "/srv/b", "/srv/c", "/srv/d", "/srv/e", "/srv/f", "/srv/g", "/srv/h"} {
		distinctDirs = append(distinctDirs, call("mcp_search", fmt.Sprintf(`{"pattern":"TODO","dir":%q}`, d)))
	}

	var distinctDirectories []ToolCall
	for _, d := range []string{"/srv/a", "/srv/b", "/srv/c", "/srv/d", "/srv/e", "/srv/f", "/srv/g"} {
		distinctDirectories = append(distinctDirectories, call("mcp_search", fmt.Sprintf(`{"pattern":"TODO","directory":%q}`, d)))
	}

	var distinctRoots []ToolCall
	for _, r := range []string{"/srv/a", "/srv/b", "/srv/c", "/srv/d", "/srv/e", "/srv/f", "/srv/g"} {
		distinctRoots = append(distinctRoots, call("mcp_search", fmt.Sprintf(`{"pattern":"TODO","root":%q}`, r)))
	}

	var distinctRepos []ToolCall
	for i := 1; i <= 8; i++ {
		distinctRepos = append(distinctRepos, call("vcs_status", fmt.Sprintf(`{"repository":"go-steer/repo-%d","against_base":true}`, i)))
	}

	var distinctBranches []ToolCall
	for i := 1; i <= 8; i++ {
		distinctBranches = append(distinctBranches, call("vcs_clone", fmt.Sprintf(`{"repository":"go-steer/core-agent","branch":"release-v%d"}`, i)))
	}

	var distinctBuckets []ToolCall
	for i := 1; i <= 8; i++ {
		distinctBuckets = append(distinctBuckets, call("gcs_list_objects", fmt.Sprintf(`{"project":"prod","bucket":"logs-shard-%d","limit":50}`, i)))
	}

	var distinctTables []ToolCall
	for i := 1; i <= 8; i++ {
		distinctTables = append(distinctTables, call("bq_query", fmt.Sprintf(`{"project":"prod","table":"events_%d","query":"SELECT count(*)"}`, i)))
	}

	var distinctHosts []ToolCall
	for i := 1; i <= 8; i++ {
		distinctHosts = append(distinctHosts, call("ssh_check", fmt.Sprintf(`{"host":"node-%d.internal","command":"uptime"}`, i)))
	}

	var distinctPeers []ToolCall
	for i := 1; i <= 8; i++ {
		distinctPeers = append(distinctPeers, call("call_peer", fmt.Sprintf(`{"peer":"cluster-peer-%d","prompt":"Check pod readiness and restart counts"}`, i)))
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
		{"structured symbol grep sweep in same directory", structuredSymbolSweep},
		{"spawn_agent roster fan-out over distinct agents", spawnAgentFanOut},
		{"multi-location sweep in same project", distinctLocations},
		{"multi-region sweep in same project", distinctRegions},
		{"multi-zone sweep in same project", distinctZones},
		{"directory sweep with same pattern via dir key", distinctDirs},
		{"directory sweep with same pattern via directory key", distinctDirectories},
		{"directory sweep with same pattern via root key", distinctRoots},
		{"vcs sweep over distinct repositories", distinctRepos},
		{"vcs sweep over distinct branches", distinctBranches},
		{"storage sweep over distinct buckets", distinctBuckets},
		{"sql sweep over distinct tables with same query", distinctTables},
		{"host sweep with same command", distinctHosts},
		{"call_peer fan-out over distinct peers", distinctPeers},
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

	// Each non-progress result must preserve a 6-call window so the 7th call
	// still warns (tested individually so a reset cannot be masked).
	nonProgress := []struct {
		name string
		res  ToolResult
	}{
		{"failed write_file", ToolResult{Name: "write_file", Error: "permission denied"}},
		{"no_op mark_task_done", ToolResult{Name: "mark_task_done", NoOp: true}},
		{"in-place updated record_plan", ToolResult{Name: "record_plan", UpdatedArtifact: "/tmp/plan.md"}},
		{"delete_file not found (no Progress)", ToolResult{Name: "delete_file"}},
	}
	for _, tc := range nonProgress {
		t.Run("preserves window on "+tc.name, func(t *testing.T) {
			t.Parallel()
			s := defaultNearDup()
			for i := 1; i < DefaultNearDuplicateThreshold; i++ {
				if a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(`{"cluster":"prod","namespace":"pay","limit":%d}`, i*10))); a != nil {
					t.Fatalf("unexpected early alert on call %d: %+v", i, a)
				}
			}
			s.ObserveToolResult(tc.res)
			if a := s.ObserveToolCall(call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":70}`)); a == nil {
				t.Fatalf("non-progress result %+v unexpectedly cleared window", tc.res)
			}
		})
	}

	// Genuine progress (edit_file or delete_file with Progress:true) clears the
	// window completely and restarts counting from zero.
	for _, tc := range []struct {
		name string
		res  ToolResult
	}{
		{"edit_file", ToolResult{Name: "edit_file"}},
		{"delete_file removed", ToolResult{Name: "delete_file", Progress: true}},
	} {
		t.Run("resets window on "+tc.name, func(t *testing.T) {
			t.Parallel()
			s := defaultNearDup()
			for i := 1; i < DefaultNearDuplicateThreshold; i++ {
				if a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(`{"cluster":"prod","namespace":"pay","limit":%d}`, i*10))); a != nil {
					t.Fatalf("unexpected early alert on call %d: %+v", i, a)
				}
			}
			s.ObserveToolResult(tc.res)
			for i := 1; i < DefaultNearDuplicateThreshold; i++ {
				if a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(`{"cluster":"prod","namespace":"pay","limit":%d}`, (i+10)*10))); a != nil {
					t.Fatalf("window survived meaningful progress on call %d: %+v", i, a)
				}
			}
			if a := s.ObserveToolCall(call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":999}`)); a == nil {
				t.Fatal("expected near-duplicate-tool-call after fresh cluster reached threshold")
			}
		})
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
	sNaN := NewNearDuplicateToolCallSignal(10, 6, math.NaN())
	if sNaN.Similarity != DefaultNearDuplicateSimilarity {
		t.Errorf("NaN similarity = %v, want default %v", sNaN.Similarity, DefaultNearDuplicateSimilarity)
	}
	sCustom := NewNearDuplicateToolCallSignal(10, 6, 0.85)
	if sCustom.Similarity != 0.85 {
		t.Errorf("custom similarity = %v, want 0.85", sCustom.Similarity)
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
		if !e.oversized || e.parsed.isObj || len(e.key) > 128 {
			t.Errorf("history[%d] did not bound oversized entry: oversized=%v isObj=%v len(key)=%d", i, e.oversized, e.parsed.isObj, len(e.key))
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
		var sawCycle bool
		for _, a := range alerts {
			if a.Signal == "alternating-tool-cycle" {
				sawCycle = true
			}
			if a.Signal == "near-duplicate-tool-call" {
				t.Errorf("near-duplicate-tool-call double-fired alongside alternating-tool-cycle: %+v", alerts)
			}
		}
		if !sawCycle {
			t.Errorf("expected alternating-tool-cycle to fire so deference is actually exercised; got %+v", alerts)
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

func TestNearDuplicateToolCallSignal_TurnBoundaryClearsPeriodicWakes(t *testing.T) {
	t.Parallel()

	s := defaultNearDup()
	for wake := 1; wake <= 6; wake++ {
		s.ObserveTurnStart()
		for i := 1; i <= 4; i++ {
			a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(
				`{"cluster":"prod","namespace":"pay","since":"2026-11-30T12:%02d:00Z","limit":%d}`, wake, i*10,
			)))
			if a != nil {
				t.Fatalf("wake %d call %d leaked across ObserveTurnStart: %+v", wake, i, a)
			}
		}
	}
}

func TestNearDuplicateToolCallSignal_WaitAndVerifyBreaksExactRun(t *testing.T) {
	t.Parallel()

	// 3 identical A calls + wait_and_verify + 2 identical A calls + 2 varied A
	// calls = 7 near-duplicate calls total, max contiguous exact run = 3 (< 5).
	// RepeatedToolCallSignal resets on wait_and_verify, so near-duplicate must
	// NOT falsely defer by bridging across the exempt call, while wait_and_verify
	// stays out of the sliding window.
	s := defaultNearDup()
	calls := []ToolCall{
		call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":10}`),
		call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":10}`),
		call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":10}`),
		call("wait_and_verify", `{"tool":"gke_list_pods","timeout_seconds":30}`),
		call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":10}`),
		call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":10}`),
		call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":20}`),
		call("gke_list_pods", `{"cluster":"prod","namespace":"pay","limit":30}`),
	}
	alerts := feed(s, calls...)
	if len(alerts) != 1 || alerts[0].Signal != "near-duplicate-tool-call" {
		t.Fatalf("got %+v, want 1 near-duplicate-tool-call (wait_and_verify broke exact run)", alerts)
	}
	if len(s.history) != 7 {
		t.Errorf("history len = %d, want 7 (wait_and_verify must stay out of window)", len(s.history))
	}
}

func TestNearDuplicateToolCallSignal_DeferredExactClusterDoesNotMaskVariedCluster(t *testing.T) {
	t.Parallel()

	// Window=16, Threshold=7: 8 exact calls on tool A (owned by dominant/repeat)
	// plus 7 near-duplicate calls on tool B. Skipping deferred clusters ensures
	// tool B still raises near-duplicate-tool-call.
	s := NewNearDuplicateToolCallSignal(16, 7, DefaultNearDuplicateSimilarity)
	var calls []ToolCall
	for i := 0; i < 8; i++ {
		calls = append(calls, call("gke_list_clusters", `{"project":"prod"}`))
	}
	for i := 1; i <= 7; i++ {
		calls = append(calls, call("gke_list_pods", fmt.Sprintf(`{"cluster":"prod","namespace":"pay","limit":%d}`, i*10)))
	}
	alerts := feed(s, calls...)
	if len(alerts) != 1 || !strings.Contains(alerts[0].Reason, "gke_list_pods") {
		t.Fatalf("deferred exact cluster masked varied cluster; got %+v", alerts)
	}
}

func TestNearDuplicateToolCallSignal_ClusterTargetLatchAllowsDistinctTargetBurst(t *testing.T) {
	t.Parallel()

	// Window=16, Threshold=7: 7 near-dup calls on namespace "alpha", then 2 more
	// on "alpha" (must stay latched = 1 alert), then 7 near-dup calls on "beta"
	// (distinct target -> must emit a 2nd alert). Neither alert leaks raw arg values.
	s := NewNearDuplicateToolCallSignal(16, 7, DefaultNearDuplicateSimilarity)
	var alphaAlerts, betaAlerts []Alert
	for i := 1; i <= 9; i++ {
		if a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(`{"cluster":"prod","namespace":"alpha","limit":%d}`, i*10))); a != nil {
			alphaAlerts = append(alphaAlerts, *a)
		}
	}
	for i := 1; i <= 7; i++ {
		if a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(`{"cluster":"prod","namespace":"beta","limit":%d}`, i*10))); a != nil {
			betaAlerts = append(betaAlerts, *a)
		}
	}
	if len(alphaAlerts) != 1 || len(betaAlerts) != 1 {
		t.Fatalf("got alpha=%d beta=%d alerts across two distinct-target bursts, want 1 each: alpha=%+v beta=%+v",
			len(alphaAlerts), len(betaAlerts), alphaAlerts, betaAlerts)
	}
	for _, al := range append(alphaAlerts, betaAlerts...) {
		if strings.Contains(al.Reason, "alpha") || strings.Contains(al.Reason, "beta") ||
			strings.Contains(al.Guidance, "alpha") || strings.Contains(al.Guidance, "beta") {
			t.Errorf("alert leaked raw argument value: %+v", al)
		}
	}
}

func TestNearDuplicateToolCallSignal_ParsedArgsEquivalentMatchesCanonical(t *testing.T) {
	t.Parallel()

	pairs := [][2]string{
		{`{"path":"main.go","limit":10}`, `{"limit":10,"path":"./main.go"}`},
		{`{"path":"main.go","limit":10}`, `{"path":"/workspace/main.go","limit":10}`},
		{`{"path":"a/main.go"}`, `{"path":"b/main.go"}`},
		{`{"a":1,"nested":{"x":[1,2]}}`, `{"nested":{"x":[1,2]},"a":1}`},
		{`{"path":123}`, `{"path":"123"}`},
		{`not json`, `not json`},
		{`not json a`, `not json b`},
	}
	for _, p := range pairs {
		want := argsEquivalent(p[0], p[1])
		got := parsedArgsEquivalent(parseNearDupArgs(p[0]), parseNearDupArgs(p[1]))
		if got != want {
			t.Errorf("parsedArgsEquivalent(%s, %s) = %v, want %v", p[0], p[1], got, want)
		}
	}
}

func TestNearDuplicateToolCallSignal_LargeArgsFast(t *testing.T) {
	t.Parallel()

	s := defaultNearDup()
	pad := strings.Repeat("token_word ", 1200) // ~13.2 KiB (< 16 KiB cap)
	start := time.Now()
	for i := 1; i <= 24; i++ {
		s.ObserveToolCall(call("gke_query", fmt.Sprintf(`{"cluster":"prod","namespace":"pay","notes":"%s %d","limit":%d}`, pad, i, i*10)))
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("24x 13 KiB near-dup observations took %v, want < 2s", elapsed)
	}
}

func BenchmarkNearDuplicateToolCallSignal_LargeArgs(b *testing.B) {
	pad := strings.Repeat("token_word ", 1200)
	calls := make([]ToolCall, DefaultNearDuplicateWindow)
	for i := range calls {
		calls[i] = call("gke_query", fmt.Sprintf(`{"cluster":"prod","namespace":"pay","notes":"%s %d","limit":%d}`, pad, i, (i+1)*10))
	}
	s := defaultNearDup()
	for _, c := range calls {
		s.ObserveToolCall(c)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.ObserveToolCall(calls[i%len(calls)])
	}
}

type valueOnlySignal struct {
	name string
}

func (v valueOnlySignal) Name() string                    { return v.name }
func (v valueOnlySignal) ObserveToolCall(ToolCall) *Alert { return nil }
func (v valueOnlySignal) Reset()                          {}

func TestNewWatchdog_SkipsTypedNilAndKeepsValueSignals(t *testing.T) {
	t.Parallel()

	var typedNil *NearDuplicateToolCallSignal
	valSig := valueOnlySignal{name: "custom-val"}
	realSig := NewRepeatedToolCallSignal(2)
	w := NewWatchdog(nil, typedNil, valSig, realSig)
	if len(w.signals) != 2 {
		t.Fatalf("len(signals) = %d, want 2 (plain nil and typed nil skipped, value signal kept)", len(w.signals))
	}
	// Exercising ObserveToolCall/Reset must not panic on skipped typed-nil.
	w.ObserveToolCall(call("read_file", `{"path":"a.go"}`))
	w.ObserveToolCall(call("read_file", `{"path":"a.go"}`))
	if alerts := w.Check(); len(alerts) != 1 || alerts[0].Signal != "repeated-tool-call" {
		t.Fatalf("alerts = %+v, want 1 repeated-tool-call", alerts)
	}
	w.Reset()
}

func TestNearDuplicateToolCallSignal_GrowingClusterAddingTargetKeyDoesNotReAlert(t *testing.T) {
	t.Parallel()

	// Calls 1..7 share enough stable fields (project, location, cluster, kind,
	// label_selector, output) that adding optional namespace="payments" on calls
	// 8..10 keeps cross-group similarity >= 0.75 (4.75/6.00 = 0.792). Call 7
	// must alert once, and calls 8..10 must stay silent via overlap latching.
	s := defaultNearDup()
	var calls []ToolCall
	for i := 1; i <= 7; i++ {
		calls = append(calls, call("gke_list_pods", fmt.Sprintf(
			`{"project":"p","location":"us-central1","cluster":"prod","kind":"Pod","label_selector":"app=api","output":"json","limit":%d}`, i*10,
		)))
	}
	for i := 8; i <= 10; i++ {
		calls = append(calls, call("gke_list_pods", fmt.Sprintf(
			`{"project":"p","location":"us-central1","cluster":"prod","kind":"Pod","label_selector":"app=api","output":"json","namespace":"payments","limit":%d}`, i*10,
		)))
	}
	if sim := nearDupSimilarityParsed(parseNearDupArgs(calls[0].Args), parseNearDupArgs(calls[7].Args)); sim < DefaultNearDuplicateSimilarity {
		t.Fatalf("test setup error: cross-group similarity = %.3f, want >= %.2f", sim, DefaultNearDuplicateSimilarity)
	}
	for i, c := range calls {
		a := s.ObserveToolCall(c)
		if i == 6 {
			if a == nil || a.Signal != "near-duplicate-tool-call" {
				t.Fatalf("call 7 alert = %+v, want near-duplicate-tool-call", a)
			}
		} else if a != nil {
			t.Fatalf("call %d unexpectedly alerted: %+v", i+1, a)
		}
	}
}

func TestNearDuplicateToolCallSignal_ZeroValueLiteralSafe(t *testing.T) {
	t.Parallel()

	var s NearDuplicateToolCallSignal
	var alerts []Alert
	for i := 1; i <= DefaultNearDuplicateThreshold; i++ {
		if a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(`{"cluster":"prod","namespace":"pay","limit":%d}`, i*10))); a != nil {
			alerts = append(alerts, *a)
		}
	}
	if s.Window != DefaultNearDuplicateWindow || s.Threshold != DefaultNearDuplicateThreshold || s.Similarity != DefaultNearDuplicateSimilarity {
		t.Errorf("zero-value defaults = (%d, %d, %v), want (%d, %d, %v)",
			s.Window, s.Threshold, s.Similarity,
			DefaultNearDuplicateWindow, DefaultNearDuplicateThreshold, DefaultNearDuplicateSimilarity)
	}
	if len(alerts) != 1 || alerts[0].Signal != "near-duplicate-tool-call" {
		t.Fatalf("zero-value literal alerts = %+v, want 1 near-duplicate-tool-call", alerts)
	}

	sInvalid := &NearDuplicateToolCallSignal{Window: 1, Threshold: 1, Similarity: math.NaN()}
	for i := 1; i <= 2; i++ {
		sInvalid.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(`{"cluster":"prod","namespace":"pay","limit":%d}`, i*10)))
	}
	if sInvalid.Window != 2 || sInvalid.Threshold != 2 || sInvalid.Similarity != DefaultNearDuplicateSimilarity {
		t.Errorf("invalid literal clamped = (%d, %d, %v), want (2, 2, %v)",
			sInvalid.Window, sInvalid.Threshold, sInvalid.Similarity, DefaultNearDuplicateSimilarity)
	}
}

func TestNearDuplicateToolCallSignal_UnscopedCallsDoNotBridgeAlphaLatchIntoBeta(t *testing.T) {
	t.Parallel()

	// Window=20, Threshold=7: 7 calls on namespace "alpha" trip and lock the
	// latch to namespace="alpha"; 5 unscoped calls (omitting namespace, with
	// cross-group similarity >= 0.75) follow; then 7 calls on namespace "beta".
	// The unscoped calls must NOT bridge the "alpha" latch into absorbing "beta":
	// both "alpha" and "beta" must emit alerts.
	s := NewNearDuplicateToolCallSignal(20, 7, DefaultNearDuplicateSimilarity)
	var calls []ToolCall
	for i := 1; i <= 7; i++ {
		calls = append(calls, call("gke_list_pods", fmt.Sprintf(
			`{"project":"p","location":"us-central1","cluster":"prod","kind":"Pod","label_selector":"app=api","output":"json","namespace":"alpha","limit":%d}`, i*10,
		)))
	}
	for i := 8; i <= 12; i++ {
		calls = append(calls, call("gke_list_pods", fmt.Sprintf(
			`{"project":"p","location":"us-central1","cluster":"prod","kind":"Pod","label_selector":"app=api","output":"json","limit":%d}`, i*10,
		)))
	}
	for i := 13; i <= 19; i++ {
		calls = append(calls, call("gke_list_pods", fmt.Sprintf(
			`{"project":"p","location":"us-central1","cluster":"prod","kind":"Pod","label_selector":"app=api","output":"json","namespace":"beta","limit":%d}`, i*10,
		)))
	}
	if sim := nearDupSimilarityParsed(parseNearDupArgs(calls[0].Args), parseNearDupArgs(calls[7].Args)); sim < DefaultNearDuplicateSimilarity {
		t.Fatalf("test setup error: alpha/unscoped similarity = %.3f, want >= %.2f", sim, DefaultNearDuplicateSimilarity)
	}
	if sim := nearDupSimilarityParsed(parseNearDupArgs(calls[7].Args), parseNearDupArgs(calls[12].Args)); sim < DefaultNearDuplicateSimilarity {
		t.Fatalf("test setup error: unscoped/beta similarity = %.3f, want >= %.2f", sim, DefaultNearDuplicateSimilarity)
	}
	var alphaAlerts, unscopedAlerts, betaAlerts []Alert
	for i, c := range calls {
		a := s.ObserveToolCall(c)
		if a == nil {
			continue
		}
		switch {
		case i < 7:
			alphaAlerts = append(alphaAlerts, *a)
		case i < 12:
			unscopedAlerts = append(unscopedAlerts, *a)
		default:
			betaAlerts = append(betaAlerts, *a)
		}
	}
	if len(alphaAlerts) != 1 || alphaAlerts[0].Signal != "near-duplicate-tool-call" {
		t.Fatalf("alpha phase alerts = %+v, want 1 near-duplicate-tool-call alert", alphaAlerts)
	}
	if len(unscopedAlerts) != 0 {
		t.Fatalf("unscoped phase alerts = %+v, want 0", unscopedAlerts)
	}
	if len(betaAlerts) != 1 || betaAlerts[0].Signal != "near-duplicate-tool-call" {
		t.Fatalf("beta phase alerts = %+v, want 1 alert on distinct beta burst", betaAlerts)
	}
}

func TestNearDuplicateToolCallSignal_LatchedBurstSurvivesExactRepeatTransition(t *testing.T) {
	t.Parallel()

	// Window=12, Threshold=7, DeferRun=5:
	//   Calls 1..3: varied (limit=10,20,30)
	//   Calls 4..7: 4 identical calls (limit=70) -> call 7 alerts and latches!
	//   Call 8: 5th identical call (limit=70) -> deferred=true! Latch must stay alive.
	//   Calls 9..16: varied (limit=80..150) -> call 16 ages out call 4, dropping
	//   longestExactRun back to 4 (deferred=false). Must NOT re-alert on the same burst.
	s := defaultNearDup()
	var calls []ToolCall
	for _, lim := range []int{10, 20, 30, 70, 70, 70, 70, 70, 80, 90, 100, 110, 120, 130, 140, 150} {
		calls = append(calls, call("gke_list_pods", fmt.Sprintf(`{"cluster":"prod","namespace":"pay","limit":%d}`, lim)))
	}
	alerts := feed(s, calls...)
	if len(alerts) != 1 {
		t.Fatalf("latched burst re-alerted after transitioning through exact-repeat run: got %d alerts: %+v", len(alerts), alerts)
	}
}

func TestNearDuplicateToolCallSignal_UnscopedLatchAcquiresFirstTargetAndSeparatesSecond(t *testing.T) {
	t.Parallel()

	// Window=20, Threshold=7: 7 unscoped calls alert (no namespace constraint),
	// 7 calls on namespace="alpha" absorb and lock the latch to namespace="alpha"
	// (no re-alert), then 7 calls on namespace="beta" MUST emit their own alert
	// instead of being absorbed through the unscoped members.
	s := NewNearDuplicateToolCallSignal(20, 7, DefaultNearDuplicateSimilarity)
	var unscopedAlerts, alphaAlerts, betaAlerts []Alert
	for i := 1; i <= 7; i++ {
		if a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(
			`{"project":"p","location":"us-central1","cluster":"prod","kind":"Pod","label_selector":"app=api","output":"json","limit":%d}`, i*10,
		))); a != nil {
			unscopedAlerts = append(unscopedAlerts, *a)
		}
	}
	for i := 8; i <= 14; i++ {
		if a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(
			`{"project":"p","location":"us-central1","cluster":"prod","kind":"Pod","label_selector":"app=api","output":"json","namespace":"alpha","limit":%d}`, i*10,
		))); a != nil {
			alphaAlerts = append(alphaAlerts, *a)
		}
	}
	for i := 15; i <= 21; i++ {
		if a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(
			`{"project":"p","location":"us-central1","cluster":"prod","kind":"Pod","label_selector":"app=api","output":"json","namespace":"beta","limit":%d}`, i*10,
		))); a != nil {
			betaAlerts = append(betaAlerts, *a)
		}
	}
	if len(unscopedAlerts) != 1 {
		t.Fatalf("unscoped alerts = %+v, want 1", unscopedAlerts)
	}
	if len(alphaAlerts) != 0 {
		t.Fatalf("alpha continuation alerts = %+v, want 0 (absorbed into unscoped latch)", alphaAlerts)
	}
	if len(betaAlerts) != 1 {
		t.Fatalf("beta burst alerts = %+v, want 1 (distinct target must not be swallowed)", betaAlerts)
	}

	// Single one-off calls on distinct namespaces after an unscoped burst must
	// not prematurely lock the latch and spam alerts on singletons.
	s2 := NewNearDuplicateToolCallSignal(20, 7, DefaultNearDuplicateSimilarity)
	var oneOffAlerts []Alert
	for i := 1; i <= 7; i++ {
		if a := s2.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(
			`{"project":"p","location":"us-central1","cluster":"prod","kind":"Pod","label_selector":"app=api","output":"json","limit":%d}`, i*10,
		))); a != nil {
			oneOffAlerts = append(oneOffAlerts, *a)
		}
	}
	for i, ns := range []string{"alpha", "beta", "gamma"} {
		if a := s2.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(
			`{"project":"p","location":"us-central1","cluster":"prod","kind":"Pod","label_selector":"app=api","output":"json","namespace":%q,"limit":%d}`, ns, (i+8)*10,
		))); a != nil {
			oneOffAlerts = append(oneOffAlerts, *a)
		}
	}
	if len(oneOffAlerts) != 1 {
		t.Fatalf("one-off namespace checks after unscoped burst emitted %d alerts, want 1: %+v", len(oneOffAlerts), oneOffAlerts)
	}
}

func TestNearDuplicateToolCallSignal_SameToolExactRepeatOnOtherTargetDoesNotSuppressVariedCluster(t *testing.T) {
	t.Parallel()

	// Window=64, Threshold=7: 5 consecutive identical calls on namespace "alpha"
	// (owned by repeated-tool-call) followed by 7 varied calls on namespace "beta"
	// using the SAME tool name. Scoping deference to candidate cluster indices
	// ensures "alpha"'s exact run never suppresses "beta"'s varied burst.
	s := NewNearDuplicateToolCallSignal(64, 7, DefaultNearDuplicateSimilarity)
	var alphaAlerts, betaAlerts []Alert
	for i := 0; i < 5; i++ {
		if a := s.ObserveToolCall(call("gke_list_pods", `{"cluster":"prod","namespace":"alpha","limit":10}`)); a != nil {
			alphaAlerts = append(alphaAlerts, *a)
		}
	}
	for i := 1; i <= 7; i++ {
		if a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(`{"cluster":"prod","namespace":"beta","limit":%d}`, i*10))); a != nil {
			betaAlerts = append(betaAlerts, *a)
		}
	}
	if len(alphaAlerts) != 0 {
		t.Fatalf("alpha exact repeat should defer; got %+v", alphaAlerts)
	}
	if len(betaAlerts) != 1 || !strings.Contains(betaAlerts[0].Reason, "gke_list_pods") {
		t.Fatalf("got %d alerts on beta, want 1 near-duplicate alert: %+v", len(betaAlerts), betaAlerts)
	}
}

func TestNearDuplicateToolCallSignal_AlertRedactsRawArgumentValues(t *testing.T) {
	t.Parallel()

	t.Run("bash curl bearer token never echoed in Reason or Guidance", func(t *testing.T) {
		t.Parallel()
		s := defaultNearDup()
		var alerts []Alert
		for i := 1; i <= DefaultNearDuplicateThreshold; i++ {
			cmd := fmt.Sprintf(`curl -H "Authorization: Bearer super-secret-token-123" https://api.internal/v1/items?page=%d`, i)
			if a := s.ObserveToolCall(call("bash", fmt.Sprintf(`{"command":%q}`, cmd))); a != nil {
				alerts = append(alerts, *a)
			}
		}
		if len(alerts) != 1 {
			t.Fatalf("got %d alerts, want 1: %+v", len(alerts), alerts)
		}
		al := alerts[0]
		if !strings.Contains(al.Reason, "bash") || !strings.Contains(al.Reason, "command") {
			t.Errorf("Reason should retain tool name and safe key name: %q", al.Reason)
		}
		for _, secret := range []string{"Bearer", "super-secret-token-123", "Authorization", "api.internal"} {
			if strings.Contains(al.Reason, secret) {
				t.Errorf("Reason leaked raw argument text %q: %q", secret, al.Reason)
			}
			if strings.Contains(al.Guidance, secret) {
				t.Errorf("Guidance leaked raw argument text %q: %q", secret, al.Guidance)
			}
		}
	})

	t.Run("standalone exact-repeat alert also omits secret values", func(t *testing.T) {
		t.Parallel()
		s := NewNearDuplicateToolCallSignal(DefaultNearDuplicateWindow, DefaultNearDuplicateThreshold, DefaultNearDuplicateSimilarity)
		s.DeferRun = 0
		s.DeferCyclePeriod = 0
		s.DeferDominant = 0
		var alerts []Alert
		for i := 1; i <= DefaultNearDuplicateThreshold; i++ {
			if a := s.ObserveToolCall(call("api_call", `{"cluster":"prod","api_key":"sk-live-secret-999","limit":50}`)); a != nil {
				alerts = append(alerts, *a)
			}
		}
		if len(alerts) != 1 {
			t.Fatalf("got %d alerts, want 1: %+v", len(alerts), alerts)
		}
		al := alerts[0]
		if !strings.Contains(al.Reason, "api_key, cluster, limit") {
			t.Errorf("Reason should list sorted safe key names: %q", al.Reason)
		}
		for _, secret := range []string{"sk-live-secret-999", "prod"} {
			if strings.Contains(al.Reason, secret) || strings.Contains(al.Guidance, secret) {
				t.Errorf("exact-repeat alert leaked raw value %q: reason=%q guidance=%q", secret, al.Reason, al.Guidance)
			}
		}
	})
}

func TestNearDuplicateToolCallSignal_AbsorbedBarePathAndUnscopedCallsNeverRecycleIntoSingletonAlerts(t *testing.T) {
	t.Parallel()

	t.Run("bare filename continuations after foo/main.go never trigger singleton alerts on distinct files", func(t *testing.T) {
		t.Parallel()
		s := defaultNearDup() // Window=12, Threshold=7, Similarity=0.75
		// Calls 1..7: foo/main.go alerts once.
		var initAlerts []Alert
		for i := 1; i <= 7; i++ {
			if a := s.ObserveToolCall(call("read_file", fmt.Sprintf(`{"path":"foo/main.go","limit":%d}`, i*10))); a != nil {
				initAlerts = append(initAlerts, *a)
			}
		}
		if len(initAlerts) != 1 {
			t.Fatalf("foo/main.go burst alerts = %d, want 1", len(initAlerts))
		}
		// Calls 8..13: 6 bare main.go calls absorbed into foo/main.go's tripped cluster.
		for i := 8; i <= 13; i++ {
			if a := s.ObserveToolCall(call("read_file", fmt.Sprintf(`{"path":"main.go","limit":%d}`, i*10))); a != nil {
				t.Fatalf("bare main.go continuation call %d unexpectedly alerted: %+v", i, a)
			}
		}
		// Calls 14..19: 1 call each to distinct files must NOT recycle calls 8..13.
		for i, dir := range []string{"bar", "baz", "qux", "quux", "corge", "grault"} {
			if a := s.ObserveToolCall(call("read_file", fmt.Sprintf(`{"path":"%s/main.go","limit":10}`, dir))); a != nil {
				t.Fatalf("single call %d to %s/main.go recycled absorbed calls into spurious alert: %+v", 14+i, dir, a)
			}
		}
		// A genuine 7-call burst on a new target must still alert once.
		var realBurstAlerts []Alert
		for i := 1; i <= 7; i++ {
			if a := s.ObserveToolCall(call("read_file", fmt.Sprintf(`{"path":"newdir/main.go","limit":%d}`, i*10))); a != nil {
				realBurstAlerts = append(realBurstAlerts, *a)
			}
		}
		if len(realBurstAlerts) != 1 {
			t.Fatalf("genuine newdir/main.go burst alerts = %d, want 1", len(realBurstAlerts))
		}
	})

	t.Run("target-omitting continuations after namespace=alpha never trigger singleton alerts on distinct namespaces", func(t *testing.T) {
		t.Parallel()
		s := defaultNearDup()
		for i := 1; i <= 7; i++ {
			a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(
				`{"project":"p","location":"us-central1","cluster":"prod","kind":"Pod","label_selector":"app=api","output":"json","namespace":"alpha","limit":%d}`, i*10,
			)))
			if i == 7 && a == nil {
				t.Fatal("expected alert on call 7 for namespace=alpha")
			}
		}
		for i := 8; i <= 13; i++ {
			if a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(
				`{"project":"p","location":"us-central1","cluster":"prod","kind":"Pod","label_selector":"app=api","output":"json","limit":%d}`, i*10,
			))); a != nil {
				t.Fatalf("unscoped continuation call %d unexpectedly alerted: %+v", i, a)
			}
		}
		for i, ns := range []string{"beta", "gamma", "delta", "epsilon", "zeta", "eta"} {
			if a := s.ObserveToolCall(call("gke_list_pods", fmt.Sprintf(
				`{"project":"p","location":"us-central1","cluster":"prod","kind":"Pod","label_selector":"app=api","output":"json","namespace":%q,"limit":10}`, ns,
			))); a != nil {
				t.Fatalf("single call %d to namespace=%s recycled absorbed unscoped calls: %+v", 14+i, ns, a)
			}
		}
	})
}
