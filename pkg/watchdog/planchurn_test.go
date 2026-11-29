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

package watchdog_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-steer/core-agent/v3/pkg/watchdog"
)

func planUpdated(path string) watchdog.ToolResult {
	return watchdog.ToolResult{
		Name:            "record_plan",
		UpdatedArtifact: path,
		Digest:          "same-update-payload",
	}
}

func planRecorded() watchdog.ToolResult {
	return watchdog.ToolResult{Name: "record_plan", Digest: "recorded-payload"}
}

// TestPlanChurnSignal_Replays1300Loop replays session 01a100e7-7ea0 (#1300):
// an initial record_plan (recorded) followed by 104 distinct in-place
// updates to the same plan artifact with no other tool call in between.
//
// Every args-keyed Critical detector stays silent because every plan
// argument is distinct, and NoOpStreakSignal stays silent because
// updated != unchanged. PlanChurnSignal must trip turn-scoped Critical
// by call 15 (1 recorded + DefaultPlanChurnThreshold updates = call 13).
func TestPlanChurnSignal_Replays1300Loop(t *testing.T) {
	t.Parallel()

	w := watchdog.NewDefaultWatchdog()
	w.ObserveTurnStart()

	const artifact = "/workspace/.agents/plans/plan-1.md"
	var firstCriticalCall int
	var criticalAlerts []watchdog.Alert

	// Call 1: initial recorded plan.
	w.ObserveToolCall(watchdog.ToolCall{Name: "record_plan", Args: `{"plan":"## Plan 1\nInitial plan"}`})
	w.ObserveToolResult(planRecorded())
	for _, a := range w.Check() {
		if a.Severity == watchdog.SeverityCritical {
			t.Fatalf("unexpected Critical on initial recorded plan: %+v", a)
		}
	}

	// Calls 2..105: 104 distinct in-place updates on the same artifact.
	for i := 2; i <= 105; i++ {
		w.ObserveToolCall(watchdog.ToolCall{
			Name: "record_plan",
			Args: fmt.Sprintf(`{"plan":"## Revision %d\nDistinct plan text for step %d"}`, i, i),
		})
		w.ObserveToolResult(planUpdated(artifact))
		for _, a := range w.Check() {
			if a.Severity == watchdog.SeverityCritical {
				if firstCriticalCall == 0 {
					firstCriticalCall = i
				}
				criticalAlerts = append(criticalAlerts, a)
			}
		}
	}

	wantCall := 1 + watchdog.DefaultPlanChurnThreshold
	if firstCriticalCall == 0 {
		t.Fatalf("105-call #1300 replay raised zero Critical alerts; want plan-churn by call %d", wantCall)
	}
	if firstCriticalCall > 15 {
		t.Fatalf("first Critical alert fired on call %d, want <= 15 (DefaultPlanChurnThreshold=%d)",
			firstCriticalCall, watchdog.DefaultPlanChurnThreshold)
	}
	if firstCriticalCall != wantCall {
		t.Errorf("first Critical alert fired on call %d, want call %d (1 recorded + %d updates)",
			firstCriticalCall, wantCall, watchdog.DefaultPlanChurnThreshold)
	}
	if len(criticalAlerts) != 1 {
		t.Fatalf("got %d Critical alerts across 104 updates, want exactly 1 (one alert per streak): %+v",
			len(criticalAlerts), criticalAlerts)
	}

	got := criticalAlerts[0]
	if got.Signal != "plan-churn" {
		t.Errorf("Signal = %q, want %q", got.Signal, "plan-churn")
	}
	if got.Severity != watchdog.SeverityCritical {
		t.Errorf("Severity = %q, want %q", got.Severity, watchdog.SeverityCritical)
	}
	if got.Scope != watchdog.ScopeTurn {
		t.Errorf("Scope = %v, want %v (must cut the turn, not halt the session)", got.Scope, watchdog.ScopeTurn)
	}
	if !strings.Contains(got.Reason, "record_plan") || !strings.Contains(got.Reason, artifact) {
		t.Errorf("Reason should name tool and artifact: %q", got.Reason)
	}
	if !strings.Contains(got.Guidance, "record_plan") {
		t.Errorf("Guidance should name tool: %q", got.Guidance)
	}
}

// TestPlanChurnSignal_LegitimateInterleavedWorkNeverTrips pins the exact
// workload the updated/unchanged split exists to protect: recording a
// plan, doing work with other tools (including a failed bash check that
// motivates a revision), and revising the plan in place — repeated 25
// times in one turn — must never trip PlanChurnSignal.
func TestPlanChurnSignal_LegitimateInterleavedWorkNeverTrips(t *testing.T) {
	t.Parallel()

	s := watchdog.NewPlanChurnSignal(watchdog.DefaultPlanChurnThreshold)
	s.ObserveTurnStart()
	const artifact = "/workspace/.agents/plans/plan-1.md"

	if a := s.ObserveToolResult(planRecorded()); a != nil {
		t.Fatalf("initial record alerted: %+v", a)
	}

	workTools := []watchdog.ToolResult{
		{Name: "read_file", Digest: "file-a"},
		{Name: "edit_file", Digest: "edit-a"},
		{Name: "bash", Error: "exit status 1: test failed"},
		{Name: "grep", Digest: "grep-a"},
	}

	for i := range 25 {
		work := workTools[i%len(workTools)]
		if a := s.ObserveToolCall(watchdog.ToolCall{Name: work.Name}); a != nil {
			t.Fatalf("iter %d call alerted: %+v", i, a)
		}
		if a := s.ObserveToolResult(work); a != nil {
			t.Fatalf("iter %d work result alerted: %+v", i, a)
		}
		// Even a pair of back-to-back revisions after doing work stays
		// well below the threshold.
		for rev := range 2 {
			if a := s.ObserveToolCall(watchdog.ToolCall{Name: "record_plan"}); a != nil {
				t.Fatalf("iter %d rev %d call alerted: %+v", i, rev, a)
			}
			if a := s.ObserveToolResult(planUpdated(artifact)); a != nil {
				t.Fatalf("iter %d rev %d: legitimate work+revise pattern tripped plan-churn: %+v", i, rev, a)
			}
		}
	}
}

func TestPlanChurnSignal_EdgeCases(t *testing.T) {
	t.Parallel()

	const artifactA = "/workspace/.agents/plans/plan-1.md"
	const artifactB = "/workspace/.agents/plans/plan-2.md"

	t.Run("one short of threshold stays silent", func(t *testing.T) {
		t.Parallel()
		s := watchdog.NewPlanChurnSignal(5)
		for range 4 {
			if a := s.ObserveToolResult(planUpdated(artifactA)); a != nil {
				t.Fatalf("tripped before threshold: %+v", a)
			}
		}
		if a := s.ObserveToolResult(planUpdated(artifactA)); a == nil {
			t.Fatal("did not trip at threshold")
		}
	})

	t.Run("different artifact resets streak", func(t *testing.T) {
		t.Parallel()
		s := watchdog.NewPlanChurnSignal(4)
		for range 3 {
			if a := s.ObserveToolResult(planUpdated(artifactA)); a != nil {
				t.Fatalf("premature alert: %+v", a)
			}
		}
		// Switching to a different artifact starts a fresh streak of 1.
		for range 3 {
			if a := s.ObserveToolResult(planUpdated(artifactB)); a != nil {
				t.Fatalf("switching artifact carried streak over: %+v", a)
			}
		}
		if a := s.ObserveToolResult(planUpdated(artifactB)); a == nil {
			t.Fatal("4th update on artifactB did not trip")
		}
	})

	t.Run("interleaved unchanged no-op on same tool does not reset streak", func(t *testing.T) {
		t.Parallel()
		s := watchdog.NewPlanChurnSignal(4)
		for i := range 4 {
			a := s.ObserveToolResult(planUpdated(artifactA))
			if i < 3 {
				if a != nil {
					t.Fatalf("premature alert on update %d: %+v", i+1, a)
				}
				// Interleave a no-op from the same tool (would reset NoOpStreak on next update).
				if a := s.ObserveToolResult(watchdog.ToolResult{Name: "record_plan", NoOp: true}); a != nil {
					t.Fatalf("no-op alerted plan-churn: %+v", a)
				}
			} else if a == nil {
				t.Fatal("alternating updated/unchanged evaded plan-churn")
			}
		}
	})

	t.Run("turn boundary resets streak", func(t *testing.T) {
		t.Parallel()
		s := watchdog.NewPlanChurnSignal(4)
		for range 3 {
			s.ObserveToolResult(planUpdated(artifactA))
		}
		s.ObserveTurnStart()
		for range 3 {
			if a := s.ObserveToolResult(planUpdated(artifactA)); a != nil {
				t.Fatalf("streak leaked across ObserveTurnStart: %+v", a)
			}
		}
	})

	t.Run("cross-tool no-op (mark_task_done) does not evade plan-churn", func(t *testing.T) {
		t.Parallel()
		s := watchdog.NewPlanChurnSignal(4)
		for i := range 4 {
			s.ObserveToolCall(watchdog.ToolCall{Name: "record_plan"})
			a := s.ObserveToolResult(planUpdated(artifactA))
			if i < 3 {
				if a != nil {
					t.Fatalf("premature alert on update %d: %+v", i+1, a)
				}
				// Interleave a redundant mark_task_done (no_op: true). Neither
				// ObserveToolCall nor ObserveToolResult may reset plan-churn.
				s.ObserveToolCall(watchdog.ToolCall{Name: "mark_task_done"})
				if a := s.ObserveToolResult(watchdog.ToolResult{Name: "mark_task_done", NoOp: true}); a != nil {
					t.Fatalf("cross-tool no-op alerted plan-churn: %+v", a)
				}
			} else if a == nil {
				t.Fatal("alternating record_plan(updated) and mark_task_done(no_op) evaded plan-churn")
			}
		}
	})

	t.Run("combined UpdatedArtifact with Failed or NoOp fails open", func(t *testing.T) {
		t.Parallel()
		s := watchdog.NewPlanChurnSignal(2)
		for range 3 {
			if a := s.ObserveToolResult(watchdog.ToolResult{
				Name:            "record_plan",
				Error:           "write failed",
				UpdatedArtifact: artifactA,
			}); a != nil {
				t.Fatalf("failed result with UpdatedArtifact should fail open: %+v", a)
			}
			if a := s.ObserveToolResult(watchdog.ToolResult{
				Name:            "record_plan",
				NoOp:            true,
				UpdatedArtifact: artifactA,
			}); a != nil {
				t.Fatalf("no-op result with UpdatedArtifact should fail open: %+v", a)
			}
		}
	})

	t.Run("unnamed tool falls back cleanly", func(t *testing.T) {
		t.Parallel()
		s := watchdog.NewPlanChurnSignal(2)
		s.ObserveToolResult(watchdog.ToolResult{UpdatedArtifact: artifactA})
		a := s.ObserveToolResult(watchdog.ToolResult{UpdatedArtifact: artifactA})
		if a == nil {
			t.Fatal("expected alert for unnamed tool at threshold")
		}
		if !strings.Contains(a.Reason, "unnamed tool") || !strings.Contains(a.Guidance, "unnamed tool") {
			t.Errorf("unnamed tool alert = %+v, want fallback label", a)
		}
	})

	t.Run("productive non-update on same tool resets streak", func(t *testing.T) {
		t.Parallel()
		s := watchdog.NewPlanChurnSignal(4)
		for range 3 {
			s.ObserveToolResult(planUpdated(artifactA))
		}
		// e.g. /replan happened and a fresh plan was recorded.
		s.ObserveToolResult(planRecorded())
		for range 3 {
			if a := s.ObserveToolResult(planUpdated(artifactA)); a != nil {
				t.Fatalf("recorded did not reset streak: %+v", a)
			}
		}
	})

	t.Run("threshold floor clamps below 2", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct{ in, want int }{{0, 2}, {1, 2}, {-5, 2}, {2, 2}, {12, 12}} {
			if s := watchdog.NewPlanChurnSignal(tc.in); s.Threshold != tc.want {
				t.Errorf("NewPlanChurnSignal(%d).Threshold = %d, want %d", tc.in, s.Threshold, tc.want)
			}
		}
	})

	t.Run("reset clears tripped state and re-arms", func(t *testing.T) {
		t.Parallel()
		s := watchdog.NewPlanChurnSignal(3)
		for range 3 {
			s.ObserveToolResult(planUpdated(artifactA))
		}
		s.Reset()
		var alerts int
		for range 3 {
			if s.ObserveToolResult(planUpdated(artifactA)) != nil {
				alerts++
			}
		}
		if alerts != 1 {
			t.Fatalf("after Reset got %d alerts, want 1", alerts)
		}
	})
}

// TestPlanChurnSignal_GuidanceIsModelFacing pins the #159 two-reader split:
// Guidance is injected into the model's next turn, so it must not name
// operator-only controls or falsely claim arguments were identical.
func TestPlanChurnSignal_GuidanceIsModelFacing(t *testing.T) {
	t.Parallel()
	s := watchdog.NewPlanChurnSignal(3)
	var alert *watchdog.Alert
	for range 3 {
		if a := s.ObserveToolResult(planUpdated("/workspace/.agents/plans/plan-1.md")); a != nil {
			alert = a
		}
	}
	if alert == nil {
		t.Fatal("expected alert")
	}
	for _, forbidden := range []string{"/interrupt", "/replan", "/guardrail", "--watchdog", "threshold", "operator", "identical"} {
		if strings.Contains(alert.Guidance, forbidden) {
			t.Errorf("Guidance contains forbidden term %q: %q", forbidden, alert.Guidance)
		}
	}
}
