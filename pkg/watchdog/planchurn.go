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

// The plan-churn signal (#1300).
//
// In session 01a100e7-7ea0 (2026-10-03 A1 soak), an agent made 109
// record_plan calls: 4 returned outcome "recorded" and 104 returned
// outcome "updated", rewriting the same plan artifact in place over and
// over without calling any other tool in between. All 109 plan arguments
// were distinct (median consecutive text similarity 0.33), so every
// args-keyed Critical detector stayed silent. NoOpStreakSignal (#907)
// correctly stayed silent too: record_plan sets no_op only for
// unchanged, because an in-place revision is legitimate work after
// gathering new evidence. Three Warn detectors fired (no-new-state,
// tools-without-text, repeated-tool-name), none of which cut the turn
// under --watchdog=enforce.
//
// This signal closes that gap deterministically, without a model and
// without weakening the updated/unchanged split #906/#918 exist to
// protect. A tool opts in by putting `updated_artifact: <target>` in its
// response when it overwrites an existing artifact in place — a fact
// about its own call, matching NoOpStreakSignal's reserved-key pattern.
// Revising a plan once, twice, or after doing real work with other tools
// is completely normal; overwriting the SAME artifact a dozen times in a
// row within one turn with NO other tool call in between means the agent
// is rewriting its plan and carrying out none of it.
//
// Any call or result for a different tool resets the streak immediately
// — including a failed call (e.g. a failing test run that justifies
// revising the plan) — so the legitimate `record_plan -> do work ->
// record_plan(updated)` cycle never accumulates toward a trip.
//
// Severity is Critical with Scope: ScopeTurn (#1090): like NoOpStreak,
// the evidence is a loop confined to one turn, so cutting the turn ends
// it without permanently halting the session for the next operator
// prompt. Consecutive turns cut this way escalate to a session halt via
// maxConsecutiveWatchdogTurnCuts, and auto-continue stands down on a
// watchdog-cut tail rather than re-driving the loop (#1300).

package watchdog

import "fmt"

// DefaultPlanChurnThreshold is the number of consecutive in-place
// artifact updates (from the same tool, targeting the same artifact,
// within one turn, with no other tool call in between) that trips
// PlanChurnSignal.
//
// Twelve: one initial "recorded" call plus twelve consecutive "updated"
// calls trips on the 13th call — well below #1300's "roughly the 15th
// call" target, aligned with DefaultToolsWithoutText (12) and cutting
// cleanly before Warn-only RepeatedToolNameSignal (15), while giving a
// genuinely revising agent wide margin for a handful of back-to-back
// edits without ever approaching a false positive.
const DefaultPlanChurnThreshold = 12

// PlanChurnSignal trips when Threshold consecutive tool results within
// one turn report in-place updates to the same artifact with no
// intervening call to any other tool.
type PlanChurnSignal struct {
	Threshold int

	tool     string
	artifact string
	streak   int
	tripped  bool // one alert per streak, not one per update past it
}

// NewPlanChurnSignal constructs the signal. Threshold below 2 is
// clamped to 2: a single in-place revision is ordinary and explicitly
// encouraged by #906.
func NewPlanChurnSignal(threshold int) *PlanChurnSignal {
	if threshold < 2 {
		threshold = 2
	}
	return &PlanChurnSignal{Threshold: threshold}
}

// Name implements Signal.
func (s *PlanChurnSignal) Name() string { return "plan-churn" }

// Reset implements Signal.
func (s *PlanChurnSignal) Reset() {
	s.tool = ""
	s.artifact = ""
	s.streak = 0
	s.tripped = false
}

// ObserveTurnStart implements SignalTurnObserver. Plan churn is scoped
// to a single turn: a fresh turn revising an artifact starts from zero.
func (s *PlanChurnSignal) ObserveTurnStart() { s.Reset() }

// ObserveToolCall implements Signal. Like NoOpStreakSignal and
// NoNewStateSignal, this signal reads outcomes rather than calls;
// resetting eagerly on another tool's call before seeing its result
// would let a model alternate record_plan(updated) with a no-op call
// to another tool (such as mark_task_done) and reset both PlanChurn
// and NoOpStreak indefinitely.
func (s *PlanChurnSignal) ObserveToolCall(ToolCall) *Alert { return nil }

// ObserveToolResult implements SignalResultObserver.
func (s *PlanChurnSignal) ObserveToolResult(tr ToolResult) *Alert {
	// A self-declared no-op from ANY tool (e.g. an unchanged
	// record_plan or a redundant mark_task_done) is not productive
	// work: skip without advancing or resetting so alternating
	// updated/no-op calls cannot evade both NoOpStreakSignal and
	// PlanChurnSignal.
	if tr.NoOp {
		return nil
	}
	// Any non-no-op result from a DIFFERENT tool means the agent
	// attempted real work outside the plan artifact (including a
	// failed test run that justifies revising the plan). Reset the
	// streak; fall through in case the other tool itself reported an
	// in-place update.
	if s.streak > 0 && tr.Name != s.tool {
		s.Reset()
	}
	// A failure on the SAME tool (e.g. empty record_plan) is owned by
	// ToolFailureStreakSignal and does not count as progress; fail
	// open if a tool also populated UpdatedArtifact on an error.
	if tr.Failed() {
		return nil
	}
	if tr.UpdatedArtifact == "" {
		// A productive non-update (e.g. recording a fresh plan after
		// /replan) resets the streak.
		s.Reset()
		return nil
	}
	if s.streak > 0 && tr.Name == s.tool && tr.UpdatedArtifact == s.artifact {
		s.streak++
	} else {
		s.tool = tr.Name
		s.artifact = tr.UpdatedArtifact
		s.streak = 1
		s.tripped = false
	}
	if s.streak < s.Threshold || s.tripped {
		return nil
	}
	s.tripped = true
	toolName := s.tool
	if toolName == "" {
		toolName = "unnamed tool"
	}
	return &Alert{
		Signal:   s.Name(),
		Severity: SeverityCritical,
		Scope:    ScopeTurn,
		Reason: fmt.Sprintf(
			"%s updated the same artifact (%s) in place %d times in a row within one turn with no other tool call in between. The agent is rewriting its plan without carrying any of it out.",
			toolName, truncate(s.artifact, 200), s.streak,
		),
		Guidance: fmt.Sprintf(
			"Your last %d calls to %s all overwrote the same artifact (%s) in place with no other tool call in between. Stop revising the plan — either start carrying out the steps you already wrote, or tell the person you are working for what is blocking you and end the turn.",
			s.streak, toolName, truncate(s.artifact, 200),
		),
	}
}
