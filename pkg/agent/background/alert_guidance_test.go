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

// #1053: terminal [Background reports] alerts previously carried a bare
// stop_reason enum without parent-facing guidance for partial, deferred,
// and banked-then-failed outcomes, while multi-alert blocks risk turning
// repeated guidance into walls of prose the model learns to skip.

package background

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-steer/core-agent/v3/pkg/agent/autonomous"
)

func TestTerminalAlertText_GuidanceByStopClass(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name               string
		status             Status
		result             autonomous.RunResult
		runErr             error
		wantKind           string
		wantStopReason     StopClass
		wantGuidance       string
		wantNoStopReason   bool
		wantNoGuidanceText []string
	}{
		{
			name:             "completed_natural_is_benign",
			status:           StatusCompleted,
			result:           autonomous.RunResult{DoneDetail: "cluster is healthy", Returned: true},
			wantKind:         "completed",
			wantNoStopReason: true,
			wantNoGuidanceText: []string{
				asyncPartialGuidance,
				asyncDeferredGuidance,
				asyncReturnedThenFailedGuidance,
				AbsorbDisclosure,
			},
		},
		{
			name:             "stopped_by_parent_is_benign",
			status:           StatusStopped,
			result:           autonomous.RunResult{FinalText: "half a sentence"},
			wantKind:         "stopped",
			wantNoStopReason: true,
			wantNoGuidanceText: []string{
				asyncPartialGuidance,
				asyncDeferredGuidance,
				asyncReturnedThenFailedGuidance,
				AbsorbDisclosure,
			},
		},
		{
			name:               "max_steps_carries_partial_guidance_only",
			status:             StatusDeferred,
			result:             autonomous.RunResult{Reason: autonomous.StopReasonMaxTurns, FinalText: "checked namespace A"},
			wantKind:           "deferred",
			wantStopReason:     StopMaxSteps,
			wantGuidance:       asyncPartialGuidance,
			wantNoGuidanceText: []string{AbsorbDisclosure, asyncDeferredGuidance},
		},
		{
			name:               "budget_max_cost_carries_partial_guidance_only",
			status:             StatusDeferred,
			result:             autonomous.RunResult{Reason: autonomous.StopReasonMaxCost, FinalText: "checked namespace B"},
			wantKind:           "deferred",
			wantStopReason:     StopBudget,
			wantGuidance:       asyncPartialGuidance,
			wantNoGuidanceText: []string{AbsorbDisclosure, asyncDeferredGuidance},
		},
		{
			name:               "budget_wallclock_carries_partial_guidance_only",
			status:             StatusDeferred,
			result:             autonomous.RunResult{Reason: autonomous.StopReasonWallclockExceeded, FinalText: "checked namespace C"},
			wantKind:           "deferred",
			wantStopReason:     StopBudget,
			wantGuidance:       asyncPartialGuidance,
			wantNoGuidanceText: []string{AbsorbDisclosure, asyncDeferredGuidance},
		},
		{
			name:               "budget_max_tokens_carries_partial_guidance_only",
			status:             StatusDeferred,
			result:             autonomous.RunResult{Reason: autonomous.StopReasonMaxTokens, FinalText: "checked namespace D"},
			wantKind:           "deferred",
			wantStopReason:     StopBudget,
			wantGuidance:       asyncPartialGuidance,
			wantNoGuidanceText: []string{AbsorbDisclosure, asyncDeferredGuidance},
		},
		{
			name:               "deferred_fallback_reason_maps_to_error_disclosure",
			status:             StatusDeferred,
			result:             autonomous.RunResult{Reason: autonomous.StopReasonContextCancelled, FinalText: "interrupted"},
			wantKind:           "deferred",
			wantStopReason:     StopError,
			wantGuidance:       AbsorbDisclosure,
			wantNoGuidanceText: []string{asyncPartialGuidance, asyncDeferredGuidance},
		},
		{
			name:               "deferred_carries_paused_guidance_only",
			status:             StatusDeferred,
			result:             autonomous.RunResult{Reason: autonomous.StopReasonDeferred, FinalText: "scheduled next poll"},
			wantKind:           "deferred",
			wantStopReason:     StopDeferred,
			wantGuidance:       asyncDeferredGuidance,
			wantNoGuidanceText: []string{AbsorbDisclosure, asyncPartialGuidance},
		},
		{
			name:               "returned_then_failed_carries_banked_guidance_not_disclosure",
			status:             StatusFailed,
			result:             autonomous.RunResult{DoneDetail: "RCA: OOMKilled at 8Mi", Returned: true},
			runErr:             errors.New("Error 429 RESOURCE_EXHAUSTED"),
			wantKind:           "failed",
			wantStopReason:     StopReturnedThenFailed,
			wantGuidance:       asyncReturnedThenFailedGuidance,
			wantNoGuidanceText: []string{AbsorbDisclosure, asyncPartialGuidance},
		},
		{
			name:               "error_preserves_absorb_disclosure",
			status:             StatusFailed,
			result:             autonomous.RunResult{FinalText: "saw one pod"},
			runErr:             errors.New("Error 429 RESOURCE_EXHAUSTED"),
			wantKind:           "failed",
			wantStopReason:     StopError,
			wantGuidance:       AbsorbDisclosure,
			wantNoGuidanceText: []string{asyncPartialGuidance, asyncDeferredGuidance},
		},
		{
			name:               "no_return_preserves_absorb_disclosure",
			status:             StatusCompleted,
			result:             autonomous.RunResult{FinalText: "Would you like me to continue?"},
			wantKind:           "completed",
			wantStopReason:     StopNoReturn,
			wantGuidance:       AbsorbDisclosure,
			wantNoGuidanceText: []string{asyncPartialGuidance, asyncDeferredGuidance},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			kind, text := terminalAlertText(tc.status, tc.result, tc.runErr)
			if kind != tc.wantKind {
				t.Errorf("kind = %q, want %q", kind, tc.wantKind)
			}
			if tc.wantNoStopReason {
				if strings.Contains(text, "stop_reason:") {
					t.Errorf("alert text unexpectedly carries stop_reason: %q", text)
				}
			} else {
				wantTrailer := "\n\nstop_reason: " + string(tc.wantStopReason) + "\n" + tc.wantGuidance
				if !strings.HasSuffix(text, wantTrailer) {
					t.Errorf("alert text does not end with expected trailer\ngot:  %q\nwant suffix: %q", text, wantTrailer)
				}
			}
			for _, unwanted := range tc.wantNoGuidanceText {
				if strings.Contains(text, unwanted) {
					t.Errorf("alert text unexpectedly contains %q:\n%s", unwanted, text)
				}
			}
		})
	}
}

// Pin the semantic obligations of the new async guidance strings, just as
// TestAbsorbDisclosure_SaysWhatToDoAndWhy pins AbsorbDisclosure: the whole
// value of these strings is what they tell the parent model to do and avoid.
func TestAsyncGuidance_WordingObligations(t *testing.T) {
	t.Parallel()
	t.Run("partial", func(t *testing.T) {
		t.Parallel()
		for _, want := range []string{"Partial", "complete", "re-delegate", "cap", "yourself"} {
			if !strings.Contains(asyncPartialGuidance, want) {
				t.Errorf("asyncPartialGuidance missing %q: %q", want, asyncPartialGuidance)
			}
		}
	})
	t.Run("deferred", func(t *testing.T) {
		t.Parallel()
		for _, want := range []string{"Not finished", "paused", "final", "absorb", "no later report"} {
			if !strings.Contains(asyncDeferredGuidance, want) {
				t.Errorf("asyncDeferredGuidance missing %q: %q", want, asyncDeferredGuidance)
			}
		}
		if strings.Contains(asyncDeferredGuidance, "arrives later") {
			t.Errorf("asyncDeferredGuidance must not promise a later pushed report that no goroutine delivers: %q", asyncDeferredGuidance)
		}
	})
	t.Run("returned_then_failed", func(t *testing.T) {
		t.Parallel()
		for _, want := range []string{"run_error", "use it", "starting over", "re-delegate"} {
			if !strings.Contains(asyncReturnedThenFailedGuidance, want) {
				t.Errorf("asyncReturnedThenFailedGuidance missing %q: %q", want, asyncReturnedThenFailedGuidance)
			}
		}
	})
}

func TestPrependPendingAlerts_SingleAlertPreservesInlineGuidanceAndBenignSilence(t *testing.T) {
	t.Parallel()
	t.Run("benign_completed_and_midrun_alert_get_no_guidance", func(t *testing.T) {
		t.Parallel()
		mgr, _ := newFakeManager(t)
		kDone, tDone := terminalAlertText(StatusCompleted, autonomous.RunResult{DoneDetail: "all clear", Returned: true}, nil)
		kStop, tStop := terminalAlertText(StatusStopped, autonomous.RunResult{FinalText: "cut off"}, nil)
		mgr.pushAlert(Alert{From: "watch-1", Kind: "alert", Text: "checked 3 pods"})
		mgr.pushAlert(Alert{From: "cluster-1", Kind: kDone, Text: tDone})
		mgr.pushAlert(Alert{From: "cluster-2", Kind: kStop, Text: tStop})

		got := mgr.PrependPendingAlerts("next turn")
		for _, unwanted := range []string{
			"stop_reason:",
			"Guidance (",
			asyncPartialGuidance,
			asyncDeferredGuidance,
			asyncReturnedThenFailedGuidance,
			AbsorbDisclosure,
		} {
			if strings.Contains(got, unwanted) {
				t.Errorf("benign block unexpectedly contains %q:\n%s", unwanted, got)
			}
		}
	})

	t.Run("single_max_steps_keeps_guidance_inline", func(t *testing.T) {
		t.Parallel()
		mgr, _ := newFakeManager(t)
		kind, text := terminalAlertText(StatusDeferred, autonomous.RunResult{
			Reason:    autonomous.StopReasonMaxTurns,
			FinalText: "checked pods in ns-a",
		}, nil)
		mgr.pushAlert(Alert{From: "cluster-1", Kind: kind, Text: text})

		got := mgr.PrependPendingAlerts("next turn")
		if strings.Count(got, asyncPartialGuidance) != 1 {
			t.Errorf("expected asyncPartialGuidance once, got:\n%s", got)
		}
		if strings.Contains(got, "Guidance (") {
			t.Errorf("single-alert block should keep guidance inline without a block footer:\n%s", got)
		}
	})
}

// Multi-alert block with 3+ partials (max_steps + budget) must NOT repeat
// the partial guidance sentence on every bullet; it keeps each bullet's
// findings and stop_reason, and emits the shared guidance once at the
// bottom labeled with the matching stop reasons.
func TestPrependPendingAlerts_DeduplicatesRepeatedPartialGuidance(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	k1, t1 := terminalAlertText(StatusDeferred, autonomous.RunResult{
		Reason:    autonomous.StopReasonMaxTurns,
		FinalText: "checked namespace A",
	}, nil)
	k2, t2 := terminalAlertText(StatusDeferred, autonomous.RunResult{
		Reason:    autonomous.StopReasonMaxTurns,
		FinalText: "checked namespace B",
	}, nil)
	k3, t3 := terminalAlertText(StatusDeferred, autonomous.RunResult{
		Reason:    autonomous.StopReasonMaxCost,
		FinalText: "checked namespace C",
	}, nil)

	mgr.pushAlert(Alert{From: "cluster-1", Kind: k1, Text: t1})
	mgr.pushAlert(Alert{From: "cluster-2", Kind: k2, Text: t2})
	mgr.pushAlert(Alert{From: "cluster-3", Kind: k3, Text: t3})

	got := mgr.PrependPendingAlerts("continue")

	if n := strings.Count(got, asyncPartialGuidance); n != 1 {
		t.Errorf("partial guidance repeated %d times, want 1:\n%s", n, got)
	}
	for _, want := range []string{
		"checked namespace A",
		"checked namespace B",
		"checked namespace C",
		"stop_reason: max_steps",
		"stop_reason: budget",
		"\n\nGuidance (max_steps, budget): " + asyncPartialGuidance,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("block missing %q:\n%s", want, got)
		}
	}
	if n := strings.Count(got, "stop_reason: max_steps"); n != 2 {
		t.Errorf("expected 2 stop_reason: max_steps trailers, got %d:\n%s", n, got)
	}
	if !strings.HasSuffix(got, "\n\n---\n\ncontinue") {
		t.Errorf("prompt tail corrupted:\n%s", got)
	}
}

// Multi-alert block mixing repeated classes, distinct classes, and benign
// alerts deduplicates every guidance group to once while retaining distinct
// guidance for each class present (e.g. partial + error) and leaving benign
// alerts unannotated.
func TestPrependPendingAlerts_MixedBlockDeduplicatesAndRetainsDistinctClasses(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	kDone, tDone := terminalAlertText(StatusCompleted, autonomous.RunResult{DoneDetail: "pool A healthy", Returned: true}, nil)
	kStep, tStep := terminalAlertText(StatusDeferred, autonomous.RunResult{Reason: autonomous.StopReasonMaxTurns, FinalText: "partial B"}, nil)
	kBudget, tBudget := terminalAlertText(StatusDeferred, autonomous.RunResult{Reason: autonomous.StopReasonMaxCost, FinalText: "partial C"}, nil)
	kErr, tErr := terminalAlertText(StatusFailed, autonomous.RunResult{FinalText: "saw 429"}, errors.New("provider 429"))
	kDef, tDef := terminalAlertText(StatusDeferred, autonomous.RunResult{Reason: autonomous.StopReasonDeferred, FinalText: "waking in 5m"}, nil)

	mgr.pushAlert(Alert{From: "pool-a", Kind: kDone, Text: tDone})
	mgr.pushAlert(Alert{From: "pool-b", Kind: kStep, Text: tStep})
	mgr.pushAlert(Alert{From: "pool-c", Kind: kBudget, Text: tBudget})
	mgr.pushAlert(Alert{From: "auth-1", Kind: kErr, Text: tErr})
	mgr.pushAlert(Alert{From: "watch-1", Kind: kDef, Text: tDef})
	mgr.pushAlert(Alert{From: "monitor", Kind: "alert", Text: "cpu nominal"})

	got := mgr.PrependPendingAlerts("next")

	if n := strings.Count(got, asyncPartialGuidance); n != 1 {
		t.Errorf("partial guidance count = %d, want 1:\n%s", n, got)
	}
	if n := strings.Count(got, AbsorbDisclosure); n != 1 {
		t.Errorf("AbsorbDisclosure count = %d, want 1:\n%s", n, got)
	}
	if n := strings.Count(got, asyncDeferredGuidance); n != 1 {
		t.Errorf("deferred guidance count = %d, want 1:\n%s", n, got)
	}
	for _, want := range []string{
		"Guidance (max_steps, budget): " + asyncPartialGuidance,
		"Guidance (error): " + AbsorbDisclosure,
		"Guidance (deferred): " + asyncDeferredGuidance,
		"- [pool-a] (completed) pool A healthy\n",
		"- [monitor] cpu nominal\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("block missing %q:\n%s", want, got)
		}
	}
}

// Distinct classes with no duplicate guidance (e.g. one budget + one error)
// retain guidance for each inline without adding a redundant footer.
func TestPrependPendingAlerts_DistinctClassesWithoutDuplicatesStayInline(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	kBudget, tBudget := terminalAlertText(StatusDeferred, autonomous.RunResult{Reason: autonomous.StopReasonMaxCost, FinalText: "partial X"}, nil)
	kErr, tErr := terminalAlertText(StatusFailed, autonomous.RunResult{}, errors.New("provider 429"))

	mgr.pushAlert(Alert{From: "cluster-1", Kind: kBudget, Text: tBudget})
	mgr.pushAlert(Alert{From: "auth-1", Kind: kErr, Text: tErr})

	got := mgr.PrependPendingAlerts("next")

	if n := strings.Count(got, asyncPartialGuidance); n != 1 {
		t.Errorf("partial guidance count = %d, want 1:\n%s", n, got)
	}
	if n := strings.Count(got, AbsorbDisclosure); n != 1 {
		t.Errorf("AbsorbDisclosure count = %d, want 1:\n%s", n, got)
	}
	if strings.Contains(got, "Guidance (") {
		t.Errorf("non-duplicated block should keep guidance inline on each bullet:\n%s", got)
	}
}

// Multiple error + no_return alerts (including the remote stream-close
// shape in remote.go) coalesce AbsorbDisclosure into a single footer line.
func TestPrependPendingAlerts_DeduplicatesAbsorbDisclosureAcrossErrorAndNoReturn(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	kErr, tErr := terminalAlertText(StatusFailed, autonomous.RunResult{}, errors.New("429"))
	kNoRet, tNoRet := terminalAlertText(StatusCompleted, autonomous.RunResult{FinalText: "Want me to continue?"}, nil)
	remoteClosedText := "remote subagent stream closed without a terminal event\n\nstop_reason: " + string(StopError) + "\n" + AbsorbDisclosure

	mgr.pushAlert(Alert{From: "local-1", Kind: kErr, Text: tErr})
	mgr.pushAlert(Alert{From: "local-2", Kind: kNoRet, Text: tNoRet})
	mgr.pushAlert(Alert{From: "remote-1", Kind: "failed", Text: remoteClosedText})

	got := mgr.PrependPendingAlerts("next")

	if n := strings.Count(got, AbsorbDisclosure); n != 1 {
		t.Errorf("AbsorbDisclosure repeated %d times, want 1:\n%s", n, got)
	}
	wantNote := "Guidance (error, no_return): " + AbsorbDisclosure
	if !strings.Contains(got, wantNote) {
		t.Errorf("block missing %q:\n%s", wantNote, got)
	}
}

// A mid-run "alert" or a natural "completed" alert whose payload quotes
// another stop class's trailer + guidance block must never be stripped or
// rewritten.
func TestPrependPendingAlerts_DoesNotStripQuotedGuidance(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	quotedPartial := "saw log line:\n\nstop_reason: max_steps\n" + asyncPartialGuidance
	quotedError := "audit log:\n\nstop_reason: error\n" + AbsorbDisclosure
	mgr.pushAlert(Alert{From: "log-reader-1", Kind: "alert", Text: quotedPartial})
	mgr.pushAlert(Alert{From: "log-reader-2", Kind: "alert", Text: quotedPartial})
	mgr.pushAlert(Alert{From: "auditor-1", Kind: "completed", Text: quotedError})
	mgr.pushAlert(Alert{From: "auditor-2", Kind: "completed", Text: quotedError})

	got := mgr.PrependPendingAlerts("next")
	if strings.Contains(got, "Guidance (") {
		t.Errorf("quoted guidance in alert or natural completed payloads must not trigger compaction:\n%s", got)
	}
	if n := strings.Count(got, quotedPartial); n != 2 {
		t.Errorf("mid-run alert payload altered; expected 2 verbatim quotes, got %d:\n%s", n, got)
	}
	if n := strings.Count(got, quotedError); n != 2 {
		t.Errorf("natural completed payload altered; expected 2 verbatim quotes, got %d:\n%s", n, got)
	}
}

// Multiple returned_then_failed alerts deduplicate their banked-return
// guidance cleanly and never carry AbsorbDisclosure.
func TestPrependPendingAlerts_DeduplicatesReturnedThenFailedGuidance(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	k1, t1 := terminalAlertText(StatusFailed, autonomous.RunResult{DoneDetail: "RCA 1", Returned: true}, errors.New("429 A"))
	k2, t2 := terminalAlertText(StatusFailed, autonomous.RunResult{DoneDetail: "RCA 2", Returned: true}, errors.New("429 B"))
	mgr.pushAlert(Alert{From: "cluster-1", Kind: k1, Text: t1})
	mgr.pushAlert(Alert{From: "cluster-2", Kind: k2, Text: t2})

	got := mgr.PrependPendingAlerts("next")
	if n := strings.Count(got, asyncReturnedThenFailedGuidance); n != 1 {
		t.Errorf("returned_then_failed guidance repeated %d times, want 1:\n%s", n, got)
	}
	if !strings.Contains(got, "Guidance (returned_then_failed): "+asyncReturnedThenFailedGuidance) {
		t.Errorf("missing block-level returned_then_failed guidance:\n%s", got)
	}
	if strings.Contains(got, AbsorbDisclosure) {
		t.Errorf("returned_then_failed must not carry AbsorbDisclosure:\n%s", got)
	}
}

// Multiple deferred alerts as the sole duplicate trigger coalesce cleanly.
func TestPrependPendingAlerts_DeduplicatesRepeatedDeferredGuidance(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	k1, t1 := terminalAlertText(StatusDeferred, autonomous.RunResult{Reason: autonomous.StopReasonDeferred, FinalText: "sleeping 5m"}, nil)
	k2, t2 := terminalAlertText(StatusDeferred, autonomous.RunResult{Reason: autonomous.StopReasonDeferred, FinalText: "awaiting approval"}, nil)
	mgr.pushAlert(Alert{From: "watch-1", Kind: k1, Text: t1})
	mgr.pushAlert(Alert{From: "watch-2", Kind: k2, Text: t2})

	got := mgr.PrependPendingAlerts("next")
	if n := strings.Count(got, asyncDeferredGuidance); n != 1 {
		t.Errorf("deferred guidance repeated %d times, want 1:\n%s", n, got)
	}
	if !strings.Contains(got, "Guidance (deferred): "+asyncDeferredGuidance) {
		t.Errorf("missing block-level deferred guidance:\n%s", got)
	}
}

// Every StopClass with non-empty asyncStopGuidance must be registered in
// asyncGuidedClasses and round-trip through terminalAlertText ->
// splitAlertGuidance so no class can silently skip compaction.
func TestAsyncGuidedClasses_ExhaustiveAndRoundTrips(t *testing.T) {
	t.Parallel()
	allClasses := []struct {
		class  StopClass
		status Status
		result autonomous.RunResult
		runErr error
	}{
		{StopNatural, StatusCompleted, autonomous.RunResult{DoneDetail: "ok", Returned: true}, nil},
		{StopStopped, StatusStopped, autonomous.RunResult{FinalText: "cut"}, nil},
		{StopMaxSteps, StatusDeferred, autonomous.RunResult{Reason: autonomous.StopReasonMaxTurns, FinalText: "p"}, nil},
		{StopBudget, StatusDeferred, autonomous.RunResult{Reason: autonomous.StopReasonMaxCost, FinalText: "p"}, nil},
		{StopDeferred, StatusDeferred, autonomous.RunResult{Reason: autonomous.StopReasonDeferred, FinalText: "p"}, nil},
		{StopReturnedThenFailed, StatusFailed, autonomous.RunResult{DoneDetail: "rca", Returned: true}, errors.New("429")},
		{StopError, StatusFailed, autonomous.RunResult{FinalText: "err"}, errors.New("500")},
		{StopNoReturn, StatusCompleted, autonomous.RunResult{FinalText: "question?"}, nil},
	}

	inList := make(map[StopClass]bool, len(asyncGuidedClasses))
	for _, c := range asyncGuidedClasses {
		if asyncStopGuidance(c) == "" {
			t.Errorf("asyncGuidedClasses contains %q which has empty guidance", c)
		}
		inList[c] = true
	}
	for _, tc := range allClasses {
		g := asyncStopGuidance(tc.class)
		kind, text := terminalAlertText(tc.status, tc.result, tc.runErr)
		trimmed, gotClass, gotGuidance, ok := splitAlertGuidance(kind, text)
		if g == "" {
			if inList[tc.class] {
				t.Errorf("benign class %q unexpectedly in asyncGuidedClasses", tc.class)
			}
			if ok {
				t.Errorf("benign class %q matched splitAlertGuidance: class=%q guidance=%q", tc.class, gotClass, gotGuidance)
			}
			continue
		}
		if !inList[tc.class] {
			t.Errorf("guided class %q missing from asyncGuidedClasses", tc.class)
		}
		if !ok || gotClass != tc.class || gotGuidance != g {
			t.Errorf("class %q failed splitAlertGuidance round-trip: ok=%v gotClass=%q gotGuidance=%q", tc.class, ok, gotClass, gotGuidance)
		}
		if !strings.HasSuffix(trimmed, "\n\nstop_reason: "+string(tc.class)) {
			t.Errorf("class %q trimmed text lost stop_reason trailer: %q", tc.class, trimmed)
		}
	}
}

// OnAlert receives each terminal alert with its inline guidance intact
// even when PrependPendingAlerts compacts repeated lines across a block;
// and reclaimTerminalAlert still removes a guided terminal alert cleanly.
func TestGuidedAlerts_PreserveOnAlertAndReclaimInvariants(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	var (
		mu   sync.Mutex
		seen []Alert
	)
	mgr.OnAlert(func(a Alert) {
		mu.Lock()
		seen = append(seen, a)
		mu.Unlock()
	})

	k1, t1 := terminalAlertText(StatusDeferred, autonomous.RunResult{Reason: autonomous.StopReasonMaxTurns, FinalText: "p1"}, nil)
	k2, t2 := terminalAlertText(StatusDeferred, autonomous.RunResult{Reason: autonomous.StopReasonMaxTurns, FinalText: "p2"}, nil)
	hReclaim := &Handle{Name: "sync-partial", done: make(chan struct{})}
	mgr.pushTerminalAlert(hReclaim, Alert{From: "sync-partial", Kind: k1, Text: t1, Timestamp: time.Now()})
	mgr.pushAlert(Alert{From: "async-1", Kind: k1, Text: t1, Timestamp: time.Now()})
	mgr.pushAlert(Alert{From: "async-2", Kind: k2, Text: t2, Timestamp: time.Now()})

	mu.Lock()
	gotSeen := append([]Alert(nil), seen...)
	mu.Unlock()
	if len(gotSeen) != 3 {
		t.Fatalf("OnAlert saw %d alerts, want 3", len(gotSeen))
	}
	for _, a := range gotSeen {
		if !strings.Contains(a.Text, asyncPartialGuidance) {
			t.Errorf("OnAlert entry %q missing inline partial guidance: %q", a.From, a.Text)
		}
	}

	mgr.reclaimTerminalAlert(hReclaim)
	got := mgr.PrependPendingAlerts("next")
	if strings.Contains(got, "[sync-partial]") {
		t.Errorf("reclaimTerminalAlert failed to remove guided terminal alert:\n%s", got)
	}
	if n := strings.Count(got, asyncPartialGuidance); n != 1 {
		t.Errorf("remaining async partial alerts should dedup to 1 guidance line, got %d:\n%s", n, got)
	}
}

// Remote subagent failures through fanInRemote carry stop_reason: error
// and AbsorbDisclosure (falling back to errText when ev.Text is empty),
// avoid double-appending if already annotated, and coalesce with other
// error alerts in PrependPendingAlerts (#1053).
func TestFanInRemote_FailedAlertsCarryGuidanceAndCoalesce(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t)
	spawner := &fakeRemoteSpawner{}

	spawnRemote := func(name string, evText string) {
		rh := must(spawner.Spawn(context.Background(), RemoteAgentSpec{ID: name, Name: name}))
		fh := spawner.handles[len(spawner.handles)-1]
		mgr.registerRemote(rh, RemoteAgentSpec{ID: name, Name: name})
		fh.events <- RemoteAgentEvent{Kind: "failed", Text: evText}
		close(fh.events)
		bh, _ := mgr.Get(name)
		select {
		case <-bh.Done():
		case <-time.After(time.Second):
			t.Fatalf("remote handle %q did not close", name)
		}
	}

	spawnRemote("r-err", "HTTP 500 backend error")
	spawnRemote("r-empty", "")
	spawnRemote("r-pre", "already tagged\n\nstop_reason: error\n"+AbsorbDisclosure)
	// A remote failure whose payload ends with a non-error stop_reason trailer
	// (such as returned_then_failed) must still receive stop_reason: error +
	// AbsorbDisclosure because fanInRemote has not established any banked
	// deliverable.
	spawnRemote("r-spoof", "unverified\n\nstop_reason: returned_then_failed\n"+asyncReturnedThenFailedGuidance)

	got := mgr.PrependPendingAlerts("next")
	for _, want := range []string{
		"HTTP 500 backend error",
		"remote subagent failed",
		"already tagged",
		"unverified",
		"Guidance (error): " + AbsorbDisclosure,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("block missing %q:\n%s", want, got)
		}
	}
	if n := strings.Count(got, "stop_reason: error"); n != 4 {
		t.Errorf("expected 4 stop_reason: error trailers (no double-append on r-pre, appended on r-spoof), got %d:\n%s", n, got)
	}
	if n := strings.Count(got, AbsorbDisclosure); n != 1 {
		t.Errorf("expected AbsorbDisclosure deduplicated to 1, got %d:\n%s", n, got)
	}
}

// Dropped-alert notice must stay first when paired with deduplicated
// terminal alerts (#780 + #1053).
func TestPrependPendingAlerts_DroppedNoticeStaysFirstWithDedupedGuidance(t *testing.T) {
	t.Parallel()
	mgr, _ := newFakeManager(t, WithAlertBuffer(2))
	k1, t1 := terminalAlertText(StatusDeferred, autonomous.RunResult{Reason: autonomous.StopReasonMaxTurns, FinalText: "p1"}, nil)
	k2, t2 := terminalAlertText(StatusDeferred, autonomous.RunResult{Reason: autonomous.StopReasonMaxTurns, FinalText: "p2"}, nil)
	k3, t3 := terminalAlertText(StatusDeferred, autonomous.RunResult{Reason: autonomous.StopReasonMaxCost, FinalText: "p3"}, nil)

	mgr.pushAlert(Alert{From: "w1", Kind: k1, Text: t1})
	mgr.pushAlert(Alert{From: "w2", Kind: k2, Text: t2})
	mgr.pushAlert(Alert{From: "w3", Kind: k3, Text: t3}) // evicts w1

	got := mgr.PrependPendingAlerts("next")
	lines := strings.SplitN(got, "\n", 3)
	if len(lines) < 2 || !strings.Contains(lines[1], "1 earlier background report was discarded") {
		t.Errorf("expected dropped notice as first bullet, got:\n%s", got)
	}
	if n := strings.Count(got, asyncPartialGuidance); n != 1 {
		t.Errorf("expected deduped partial guidance once, got %d:\n%s", n, got)
	}
}

// End-to-end check through the real SpawnTemplate -> launch ->
// terminalAlertText -> pushTerminalAlert -> PrependPendingAlerts path:
// two fire-and-continue subagents that hit MaxTurns both keep their
// findings and stop_reason: max_steps while sharing a single block-level
// guidance note.
func TestSpawnAsync_MaxTurnsAlertsCarryDedupedPartialGuidance(t *testing.T) {
	t.Parallel()
	prov := &recordingProvider{llm: &answerThenDegradeLLM{}}
	mgr := newTemplateManager(t, prov, []SubagentTemplate{{
		Name:         "cluster",
		Instruction:  "triage",
		ModelFactory: tmplFactory(prov, "cluster-model"),
		ModelID:      "cluster-model",
		Mode:         ModeStanding,
	}}, WithDefaultBudgets(Budgets{MaxTurns: 1}))
	attachEchoParent(t, mgr)
	defer mgr.Close()

	h1, err := mgr.SpawnTemplate(context.Background(), "", "cluster", RefOverrides{Goal: "pool A"}, "cluster-1")
	if err != nil {
		t.Fatalf("SpawnTemplate 1: %v", err)
	}
	h2, err := mgr.SpawnTemplate(context.Background(), "", "cluster", RefOverrides{Goal: "pool B"}, "cluster-2")
	if err != nil {
		t.Fatalf("SpawnTemplate 2: %v", err)
	}
	waitDone(t, h1)
	waitDone(t, h2)

	got := mgr.PrependPendingAlerts("next turn")
	if n := strings.Count(got, "stop_reason: max_steps"); n != 2 {
		t.Errorf("expected 2 stop_reason: max_steps trailers, got %d:\n%s", n, got)
	}
	if n := strings.Count(got, asyncPartialGuidance); n != 1 {
		t.Errorf("expected asyncPartialGuidance once across both alerts, got %d:\n%s", n, got)
	}
	if !strings.Contains(got, "Guidance (max_steps): "+asyncPartialGuidance) {
		t.Errorf("expected block-level Guidance (max_steps) footer:\n%s", got)
	}
	if strings.Contains(got, AbsorbDisclosure) {
		t.Errorf("partial alerts must not carry AbsorbDisclosure:\n%s", got)
	}
}
