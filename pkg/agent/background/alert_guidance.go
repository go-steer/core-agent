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

package background

import "strings"

// Concise parent-facing guidance appended to terminal [Background reports]
// alerts whose next move is non-obvious (#1053).
//
// The sync path (spawn_agent {wait: true} and named-tool subagents) pairs
// stop_reason with a prose guidance field because #710 established that an
// enum alone does not steer a language model. Async alerts previously only
// appended AbsorbDisclosure for StopError and StopNoReturn (#1036), leaving
// partial, deferred, and banked-then-failed outcomes as bare enums.
//
// Benign outcomes (StopNatural, StopStopped, and mid-run "alert" messages)
// intentionally receive no guidance: a caveat on every outcome is a caveat
// on none.
const (
	asyncPartialGuidance = "Partial result: the subagent hit a step or budget cap before finishing. " +
		"Do not treat this as complete; re-delegate what is still missing with specifics, raise its cap, or finish the remainder yourself."
	asyncDeferredGuidance = "Not finished: the subagent paused (scheduled for a later turn or awaiting approval) and is not done yet. " +
		"Do not treat this as final or absorb the work; no later report is pushed automatically for this run."
	asyncReturnedThenFailedGuidance = "Returned before failure: the deliverable was handed back before the error in run_error — " +
		"use it rather than starting over, check that it covers the goal, and re-delegate only what is missing."
)

// asyncStopGuidance returns the concise prose guidance attached to a
// terminal [Background reports] alert for class, or "" for benign classes
// (StopNatural, StopStopped) that require no caveat (#1053).
//
// StopError and StopNoReturn preserve AbsorbDisclosure verbatim (#1036).
// StopMaxSteps and StopBudget share asyncPartialGuidance so mixed partial
// blocks coalesce to a single note in formatAlertsForPrompt.
func asyncStopGuidance(class StopClass) string {
	switch class {
	case StopMaxSteps, StopBudget:
		return asyncPartialGuidance
	case StopDeferred:
		return asyncDeferredGuidance
	case StopReturnedThenFailed:
		return asyncReturnedThenFailedGuidance
	case StopError, StopNoReturn:
		return AbsorbDisclosure
	default:
		return ""
	}
}

// asyncGuidedClasses lists every StopClass that asyncStopGuidance annotates,
// in canonical order. Used by splitAlertGuidance to recognize trailing
// guidance attached by terminalAlertText (or remote stream-close failure).
var asyncGuidedClasses = []StopClass{
	StopMaxSteps,
	StopBudget,
	StopDeferred,
	StopReturnedThenFailed,
	StopError,
	StopNoReturn,
}

// classMatchesAlertKind guards against false matches on non-terminal alerts
// (mid-run "alert", "dropped", "stopped") and on natural "completed"
// payloads quoting other stop classes. Because StopNatural and StopNoReturn
// share Kind=="completed" (and Alert's exported struct stays unchanged for
// API compatibility), Kind=="completed" accepts only StopNoReturn; a natural
// completion whose text ends verbatim with a stop_reason: no_return +
// AbsorbDisclosure suffix is the narrow remaining boundary and is harmless
// (the disclosure still appears once in the block footer).
func classMatchesAlertKind(kind string, class StopClass) bool {
	switch kind {
	case "completed":
		return class == StopNoReturn
	case "deferred":
		return class == StopMaxSteps || class == StopBudget || class == StopDeferred || class == StopError
	case "failed":
		return class == StopError || class == StopReturnedThenFailed
	default:
		return false
	}
}

// splitAlertGuidance checks whether a terminal alert's text ends with a
// stop_reason trailer followed by its matching asyncStopGuidance line.
// When it matches, trimmed is text with only the trailing "\n" + guidance
// removed (keeping "\n\nstop_reason: <class>" intact on the bullet).
func splitAlertGuidance(kind, text string) (trimmed string, class StopClass, guidance string, ok bool) {
	for _, c := range asyncGuidedClasses {
		if !classMatchesAlertKind(kind, c) {
			continue
		}
		g := asyncStopGuidance(c)
		if g == "" {
			continue
		}
		suffix := "\n\nstop_reason: " + string(c) + "\n" + g
		if strings.HasSuffix(text, suffix) {
			return text[:len(text)-len("\n"+g)], c, g, true
		}
	}
	return text, "", "", false
}

// blockGuidanceNote is one deduplicated block-level guidance line emitted
// after the bullets in a [Background reports] block when multiple alerts
// share the same guidance text (#1053).
type blockGuidanceNote struct {
	classes  []StopClass
	guidance string
}

// compactAlertGuidance deduplicates repeated trailing guidance lines across
// a drained [Background reports] block (#1053).
//
// When no guidance string appears more than once in the block (including
// single-alert blocks and blocks whose guided alerts all belong to distinct
// guidance groups), alerts render verbatim with their guidance inline next
// to each bullet.
//
// When any guidance string would repeat across two or more alerts (e.g.
// three max_steps/budget partials or multiple failed subagents drained
// together), trailing guidance is stripped from every guided bullet in the
// block (leaving stop_reason on each bullet) and emitted once per distinct
// guidance group in first-seen order at the bottom of the block.
func compactAlertGuidance(alerts []Alert) (texts []string, notes []blockGuidanceNote) {
	texts = make([]string, len(alerts))
	if len(alerts) < 2 {
		for i, a := range alerts {
			texts[i] = a.Text
		}
		return texts, nil
	}

	type parsed struct {
		trimmed  string
		class    StopClass
		guidance string
		ok       bool
	}
	parts := make([]parsed, len(alerts))
	counts := make(map[string]int, len(alerts))
	hasDup := false
	for i, a := range alerts {
		texts[i] = a.Text
		trimmed, class, g, ok := splitAlertGuidance(a.Kind, a.Text)
		if !ok {
			continue
		}
		parts[i] = parsed{trimmed: trimmed, class: class, guidance: g, ok: true}
		counts[g]++
		if counts[g] > 1 {
			hasDup = true
		}
	}
	if !hasDup {
		return texts, nil
	}

	noteIdx := make(map[string]int, len(counts))
	seenClass := make(map[StopClass]bool, len(asyncGuidedClasses))
	for i, p := range parts {
		if !p.ok {
			continue
		}
		texts[i] = p.trimmed
		idx, exists := noteIdx[p.guidance]
		if !exists {
			idx = len(notes)
			noteIdx[p.guidance] = idx
			notes = append(notes, blockGuidanceNote{guidance: p.guidance})
		}
		if !seenClass[p.class] {
			seenClass[p.class] = true
			notes[idx].classes = append(notes[idx].classes, p.class)
		}
	}
	return texts, notes
}
