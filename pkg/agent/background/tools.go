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

import (
	"context"
	"strings"
	"time"

	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"

	"github.com/go-steer/core-agent/v3/pkg/agent"
	"github.com/go-steer/core-agent/v3/pkg/agent/autonomous"
	"github.com/go-steer/core-agent/v3/pkg/agent/internal/toolcalls"
	coretools "github.com/go-steer/core-agent/v3/pkg/tools"
)

// budgetsFromArgs reads the per-spawn budget caps off the tool args.
// Zero values mean "no override" (inherit the spec/default cap); the
// reference paths treat them as tighten-only.
func budgetsFromArgs(args spawnAgentArgs) Budgets {
	return Budgets{
		MaxTurns:     args.MaxTurns,
		MaxCost:      args.MaxCostUSD,
		MaxWallclock: time.Duration(args.MaxWallclockSeconds) * time.Second,
	}
}

// spawnTargetName is the subagent a spawn_agent call is about: the
// preconfigured reference when one is named, the caller-supplied
// instance name otherwise (the ad-hoc path, where Name is mandatory).
// Used for both the gate key and the refusal's Name, so a refused call
// names the same thing a successful one would have.
func spawnTargetName(args spawnAgentArgs) string {
	if ref := strings.TrimSpace(args.Agent); ref != "" {
		return ref
	}
	return strings.TrimSpace(args.Name)
}

// spawnGateKey is the policy pattern / prompt detail for a spawn_agent
// call. It is the subagent being launched, not the goal: the goal is
// free prose the model writes fresh every call, so a policy keyed on it
// could never match twice, whereas the reference is operator-authored
// and stable — `--deny spawn_agent:cluster` withholds one preconfigured
// subagent, `--allow spawn_agent:*` restores the pre-#758 behaviour
// wholesale.
//
// Ad-hoc spawns are keyed under an "ad-hoc:" prefix rather than by bare
// name. An ad-hoc name is model-chosen, so a rule naming one grants
// nothing an adversarial model can't sidestep by picking a different
// name; the prefix is what makes the useful rule expressible —
// `--deny spawn_agent:ad-hoc:*` refuses inline personas while leaving
// the operator's catalog spawnable. (allow_adhoc already defaults off;
// this is the second lever, for a build that wants ad-hoc on for one
// operator and off by policy for another.)
func spawnGateKey(args spawnAgentArgs) string {
	if ref := strings.TrimSpace(args.Agent); ref != "" {
		return ref
	}
	if n := strings.TrimSpace(args.Name); n != "" {
		return "ad-hoc:" + n
	}
	return "ad-hoc:"
}

// checkSpawn routes a spawn through the parent's permission gate before
// anything is launched (#758).
//
// Until this existed the gate governed only what a subagent went on to
// do, never the act of creating one — so under plan_mode=required a
// parent that had recorded no plan was told by record_plan's own
// description that spawn_agent would be denied, called it, and it ran.
// The enforcement was also inverted relative to the plan-first design's
// Q3: a child with MCP tools had to record its own plan before its
// first call, while conjuring the child was free.
//
// CheckGeneric rather than CheckToolCall: the latter keys policy lookups
// on a namespace, which would make the pattern `tool:spawn_agent` and
// leave `--deny spawn_agent:*` — the form every other built-in uses and
// the one the issue asked for — matching nothing.
//
// A nil gate means the host wired no gate at all, in which case nothing
// else in the process is gated either and refusing here would be the
// only enforcement in a build that asked for none.
//
// args is the spawn call's input, so ModeAuto's approver judges the
// whole brief, not the key's name alone (#1175).
func (m *Manager) checkSpawn(ctx context.Context, toolName, key string, args any) error {
	if m == nil || m.gate == nil {
		return nil
	}
	return m.gate.CheckGenericWithArgs(ctx, toolName, key, args)
}

// registerPlanGated tells the gate this build registered a spawn tool,
// so record_plan's result can name it among what a plan unblocks (#747).
// Done here rather than at the CLI's wiring site because the spawn tools
// are built from several places — the daemon, and each POST /sessions
// scope against its own derived gate — and a registration that lives at
// one of them is missing from the others.
func (m *Manager) registerPlanGated(toolName string) {
	if m == nil || m.gate == nil {
		return
	}
	m.gate.RegisterPlanGatedTools(toolName)
}

// refusedSpawn shapes a launch that never happened.
//
// The refusal goes into the result twice, on purpose. Status carries
// the "error: ..." prose the model reads and adapts to — that half is
// the errors-as-results contract this tool has always had. Error
// carries the same text under ADK's reserved key, which is what every
// consumer downstream of the model reads to tell a failed call from a
// successful one: the flow traces the call as failed, the watchdog
// counts it against the failure streak, and both TUIs draw ✗ with the
// reason instead of rendering a refusal exactly like a launch (#746).
//
// It carries AbsorbDisclosure for the #1036 reason, and carries it more
// urgently than a failed run does: a refusal delivered nothing at all,
// not even an error from inside the subagent, so silently doing the
// work is the single most likely thing to happen next. The sentence is
// conditional, so it stays correct for the refusals whose right answer
// is to stop a sibling and retry rather than to absorb.
func refusedSpawn(name string, err error) spawnAgentResult {
	return spawnAgentResult{
		Name:     name,
		Status:   "error: " + err.Error(),
		Error:    err.Error(),
		Guidance: AbsorbDisclosure,
	}
}

// spawnResult shapes a launch outcome into the tool's result. A nil
// error yields the running handle's identity; ErrNoParent propagates as
// a Go error (a developer wiring bug, not model-adaptable); any other
// error is surfaced as a refusal under fallbackName so the model can
// adjust and retry.
func spawnResult(h *Handle, fallbackName string, err error) (spawnAgentResult, error) {
	if err != nil {
		if err == ErrNoParent {
			return spawnAgentResult{}, err
		}
		return refusedSpawn(fallbackName, err), nil
	}
	return spawnAgentResult{
		Name:   h.Name,
		Branch: h.Branch,
		Status: h.Status().String(),
	}, nil
}

// awaitResult blocks the parent turn until the subagent finishes, the
// sync-wait timeout elapses, or the parent context is canceled — the
// synchronous (wait: true) delegation path (#626/D5). On completion it
// returns the terminal status plus the subagent's final output; on timeout
// or cancellation the subagent keeps running in the background (its result
// arrives later as a [Background reports] line) and the tool returns a
// "running" status so the model knows the work is still in flight.
//
// A completion consumed here is delivered exactly once (#646): the waiter
// claims the handle before blocking, and the completion goroutine skips its
// terminal [Background reports] alert when the claim is outstanding. A wait
// that gives up (timeout or cancellation) releases the claim so the alert is
// pushed as it would be for a fire-and-continue spawn.
func (m *Manager) awaitResult(ctx context.Context, h *Handle) spawnAgentResult {
	return m.awaitResultWithRelease(ctx, h, nil)
}

// awaitResultWithRelease is awaitResult with an optional beforeWait hook
// invoked after the sync claim is secured and immediately before
// blocking (#1563). When claimSync fails (the child already passed
// takeSyncClaim and is finishing), beforeWait is skipped so the
// mutation lock stays held until h.Done() closes and this handle's
// terminal alert is reclaimed; the serializer's deferred unlock then
// releases the lock on return.
func (m *Manager) awaitResultWithRelease(ctx context.Context, h *Handle, beforeWait func()) spawnAgentResult {
	// Claim before releasing the mutation lock or blocking. A false return
	// means the subagent finished in the microseconds between Spawn
	// returning the handle and this call; once <-h.Done() has fired (after
	// pushTerminalAlert), reclaim this handle's terminal alert from
	// m.alerts so a synchronous waiter still delivers the result once
	// (#1551).
	claimed := h.claimSync()
	if claimed && beforeWait != nil {
		beforeWait()
	}
	var timeout <-chan time.Time
	if m.syncWaitTimeout > 0 {
		timer := time.NewTimer(m.syncWaitTimeout)
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case <-h.Done():
		if !claimed {
			m.reclaimTerminalAlert(h)
		}
		return completionResult(h)
	case <-timeout:
		if res, ok := m.abandonWait(h, claimed); !ok {
			return res
		}
		return spawnAgentResult{
			Name:   h.Name,
			Branch: h.Branch,
			// "into your next turn" names the delivery rather than
			// just promising one: the result arrives as a
			// "[Background reports]" line, and pushAlert wakes this
			// agent so that turn happens even if this one was going
			// to be the last (#780). Saying where it lands is what
			// lets the model decide to end the turn and read it,
			// instead of padding the turn out to stay alive.
			Status: "running: wait timed out after " + m.syncWaitTimeout.String() + "; still running in background, its result will be pushed into your next turn",
		}
	case <-ctx.Done():
		if res, ok := m.abandonWait(h, claimed); !ok {
			return res
		}
		return spawnAgentResult{
			Name:   h.Name,
			Branch: h.Branch,
			Status: "running: wait canceled; still running in background",
		}
	}
}

// abandonWait resolves the race between a waiter giving up and the
// completion goroutine finishing. ok=true means the claim was released
// cleanly and the caller should report "still running". ok=false means
// the goroutine consumed the claim first and suppressed its alert on
// this waiter's behalf, so the returned result must be delivered inline
// or the outcome is lost entirely. The blocking receive is bounded: the
// goroutine closes done immediately after the suppression check.
func (m *Manager) abandonWait(h *Handle, claimed bool) (spawnAgentResult, bool) {
	// The subagent may have finished in the very instant the wait gave up;
	// select picks arbitrarily when two cases are ready at once. Prefer the
	// result, which is already in hand. This also covers the completions
	// that never alert at all (shouldAlert false — e.g. a stopped
	// subagent), where "still running, result will be pushed" would be a
	// promise nothing keeps.
	select {
	case <-h.Done():
		if !claimed {
			m.reclaimTerminalAlert(h)
		}
		return completionResult(h), false
	default:
	}
	if !claimed || h.releaseSync() {
		return spawnAgentResult{}, true
	}
	<-h.Done()
	return completionResult(h), false
}

// completionResult renders a terminal handle as the synchronous spawn's
// tool result.
//
// Output keeps the completion report as the primary deliverable — the
// done-tool prose spawned subagents get (subagentDoneToolDescription)
// tells them to put the findings there, which is the durable half of
// #641. FinalText is carried alongside it whenever it adds something,
// so a persona that answers in prose and then reports a one-line status
// doesn't leave the parent with nothing but the status.
func completionResult(h *Handle) spawnAgentResult {
	status := h.Status()
	res := spawnAgentResult{Name: h.Name, Branch: h.Branch, Status: status.String()}
	runErr := h.Err()
	r := h.Result()
	banked := bankedResult(r)
	if r != nil || runErr != nil {
		var reason autonomous.StopReason
		var returned bool
		if r != nil {
			reason = r.Reason
			returned = r.Returned
		}
		res.StopReason = stopClass(status, reason, runErr, returned, banked)
		res.Guidance = stopGuidance(res.StopReason)
	}
	if r != nil {
		// Assigned before the runErr branch below returns: a run that
		// died still made the calls it made, and "what did you manage
		// before you failed" is the question a parent most needs
		// answered on that path. The 2026-09-11 drill run is the case
		// — a 429 killed the delegation after one call, and that one
		// call is the only thing about the child worth citing.
		res.Calls = r.Calls
		res.CallsTruncated = r.CallsDropped
		res.CallsNote = toolcalls.NoteForCalls(res.Calls, res.CallsTruncated)
	}
	if runErr != nil {
		// A result the subagent returned before the run died is the
		// deliverable, and the failure is what happened to the run
		// afterwards — so both are surfaced, under separate fields, and
		// Output keeps its one meaning of "what the subagent produced"
		// (#1002). Without this the error text took Output's place, the
		// parent was told by StopError's guidance that the text was
		// incidental, and it correctly discarded a banked root-cause
		// analysis and re-ran the delegation.
		//
		// RunError rather than Error: Error is documented as a refusal
		// of the CALL, which this launch was not.
		if banked != "" {
			res.Output = banked
			res.RunError = runErr.Error()
			if r.FinalText != "" && r.FinalText != res.Output {
				res.FinalText = r.FinalText
			}
			return res
		}
		res.Output = runErr.Error()
		return res
	}
	if r == nil {
		return res
	}
	res.Output = r.DoneDetail
	if res.Output == "" {
		// Ended without signalling completion (budget cap, deferral) —
		// the last assistant text is all there is.
		res.Output = r.FinalText
	} else if r.FinalText != "" && r.FinalText != res.Output {
		res.FinalText = r.FinalText
	}
	return res
}

// buildSpawnSpec turns spawn_agent args into a concrete Spec plus the
// name to report on error. It routes to the reference path when
// args.Agent names a preconfigured (catalog) subagent (applying
// narrowing-only overrides), or the ad-hoc inline-persona path otherwise
// — the latter gated by allow_adhoc (#626). Declarative-subagent
// templates are handled earlier, in the tool handler, via SpawnTemplate.
func buildSpawnSpec(mgr *Manager, args spawnAgentArgs) (Spec, string, error) {
	attachInput, err := agent.ValidateSubagentAttach(args.Attach)
	if err != nil {
		return Spec{}, spawnTargetName(args), err
	}
	includeInput := attachInput || args.IncludeInput
	budgets := budgetsFromArgs(args)
	if ref := strings.TrimSpace(args.Agent); ref != "" {
		spec, err := mgr.resolvePredefinedSpec(ref, RefOverrides{
			Goal:         args.Goal,
			Model:        args.Model,
			Tools:        args.Tools,
			Budgets:      budgets,
			IncludeInput: includeInput,
		})
		if err != nil {
			return Spec{}, ref, err
		}
		spec.Name = mgr.nextInstanceName(ref, args.Name)
		return spec, spec.Name, nil
	}
	// Ad-hoc (inline-persona) path — off unless the operator enabled it.
	if !mgr.AllowAdhoc() {
		return Spec{}, args.Name, mgr.adhocDisabledError()
	}
	// Ad-hoc model resolution is looser than the referenced path (D2/§1):
	// ad-hoc is already parent-authored, so naming a specific model is no
	// additional escalation. inherit/"" and "small" behave as elsewhere.
	modelID, err := mgr.resolveAdhocModel(args.Model)
	if err != nil {
		return Spec{}, args.Name, err
	}
	return Spec{
		Name:         args.Name,
		SystemPrompt: args.SystemPrompt,
		Goal:         args.Goal,
		Tools:        args.Tools,
		Extras:       args.Extras,
		Budgets:      budgets,
		ModelID:      modelID,
		Scheduler:    args.Scheduler,
		InheritInput: includeInput,
	}, args.Name, nil
}

// spawnAgentArgs is the JSON shape the parent's model sees when it
// calls spawn_agent. The `tools` description names no tools itself:
// rosterTool.Declaration appends this build's real grantable catalog
// (see withGrantableTools), because a hard-coded example lists names a
// distroless build never registered. The model may also list any
// MCP-namespaced tool or skill name in extras.
type spawnAgentArgs struct {
	Agent               string   `json:"agent,omitempty" jsonschema:"name of a preconfigured subagent to spawn (the preferred form). Its persona, tools, model, and budgets are already set; you supply the goal and may only narrow the rest (drop tools, tighten budgets, downshift model to 'small'). Leave empty only to author an ad-hoc subagent inline, which requires system_prompt and is disabled unless the operator enabled ad-hoc spawns."`
	Name                string   `json:"name,omitempty" jsonschema:"optional instance name. For a preconfigured 'agent', omit to let the runtime auto-name the instance (e.g. cluster-1). Required for an ad-hoc subagent. No spaces, dots or slashes."`
	SystemPrompt        string   `json:"system_prompt,omitempty" jsonschema:"ad-hoc only: the subagent's system instruction. Ignored when 'agent' references a preconfigured subagent (its persona is fixed)."`
	Goal                string   `json:"goal" jsonschema:"the task the subagent should accomplish, written as a single instruction"`
	Model               string   `json:"model,omitempty" jsonschema:"optional model override: omit to inherit (the preconfigured subagent's model, or the parent's), or 'small' to downshift to the small tier. A specific model is not selectable here — configure a dedicated subagent for that."`
	Tools               []string `json:"tools,omitempty" jsonschema:"tool names to grant. For a preconfigured 'agent' this may only NARROW its grant (a subset — unlisted tools are dropped). For an ad-hoc subagent these are the built-in tools it may use. Unknown names error at spawn time."`
	Extras              []string `json:"extras,omitempty" jsonschema:"ad-hoc only: further tool names, looked up in the same catalog as tools."`
	MaxTurns            int      `json:"max_turns,omitempty" jsonschema:"tighten the per-subagent turn cap (may only lower a preconfigured subagent's cap)"`
	MaxCostUSD          float64  `json:"max_cost_usd,omitempty" jsonschema:"tighten the per-subagent dollar cap (may only lower a preconfigured subagent's cap)"`
	MaxWallclockSeconds int      `json:"max_wallclock_seconds,omitempty" jsonschema:"tighten the per-subagent wall-clock cap (may only lower a preconfigured subagent's cap)"`
	Scheduler           string   `json:"scheduler,omitempty" jsonschema:"ad-hoc only: between-turn scheduler for this subagent. Values: 'default' (use the manager's default — typical), 'sleep' (in-process goroutine sleep — long-lived daemon shape), 'exit_on_defer' (exit cleanly so an orchestrator like k8s CronJob restarts at the wake-time), 'none' (no scheduler — schedule_next_turn unavailable, useful for one-shot triage subagents). Default: 'default'. This also picks how the subagent stops: with a scheduler it is a standing worker that keeps looping until a budget or an explicit return; without one it is a bounded delegation that finishes as soon as it stops calling tools."`
	Wait                bool     `json:"wait,omitempty" jsonschema:"set true to run the subagent synchronously: block this turn until it finishes and return its final output inline (like a direct delegation). Omit (the default) to fire-and-continue — the subagent runs in the background and its result is pushed to a later turn. A synchronous wait is capped by a tighter wall-clock; on timeout the subagent keeps running in the background and its result is pushed later."`
	Attach              []string `json:"attach,omitempty" jsonschema:"optional parent context items to append verbatim to goal. Pass [\"input\"] to append the triggering message that started this turn without re-typing it."`
	IncludeInput        bool     `json:"include_input,omitempty" jsonschema:"when true, appends the triggering message that started this turn verbatim to goal (shorthand for attach: [\"input\"])."`
}

type spawnAgentResult struct {
	Name   string `json:"name"`
	Branch string `json:"branch"`
	Status string `json:"status"`
	// Error is the refusal text for a spawn that never launched —
	// invalid spec, depth or concurrency cap, unknown reference, a
	// self-spawn (#742). Empty for every launch that happened,
	// including one whose subagent later failed: this field is about
	// the CALL, not the run's outcome (that is StopReason).
	//
	// It exists because the errors-as-results contract above hides the
	// failure from everything except the model: a refusal and a launch
	// were the same shape, so the TUI drew "↳ branch, name, status" for
	// both and an operator watching the 2026-08-14 UAT read a refused
	// self-spawn as a subagent that had started (#746). "error" is
	// ADK's reserved key for exactly this, so populating it lights up
	// the failure affordance every consumer already has.
	Error string `json:"error,omitempty"`
	// RunError is the error a launched subagent's run failed with, when
	// it had already returned a result before failing (#1002).
	//
	// Separate from Error because the two are about different things:
	// Error means the call never launched a subagent, RunError means one
	// ran, handed something back, and then died. Separate from Output
	// because Output is what the subagent produced and this is not —
	// putting the error there is what made a parent discard an acked
	// root-cause analysis and re-run a delegation it had already paid
	// for. A failure with nothing banked still reports its error text as
	// Output, where it is the only thing there is to report.
	RunError string `json:"run_error,omitempty"`
	// Output is the subagent's deliverable on a synchronous spawn
	// (wait: true) that ran to completion: its completion report, or its
	// final text for a run that ended without signalling completion
	// (budget cap, deferral). Empty for fire-and-continue spawns and for
	// a wait that timed out (the result is pushed later).
	Output string `json:"output,omitempty"`
	// FinalText is the subagent's last assistant text, carried alongside
	// Output when it says something Output doesn't (#641).
	//
	// Which of the two holds the substance depends on how the subagent's
	// persona writes: some put the findings in the completion report,
	// some answer in prose and then report a one-line status. Returning
	// only the report is what made a parent re-derive an analysis it had
	// just delegated, so both channels are surfaced.
	FinalText string `json:"final_text,omitempty"`
	// StopReason says whether Output is a finished result or a partial:
	// "natural" (the subagent returned a result), "no_return" (its loop
	// ended without one — check the text answers the goal), "max_steps"
	// / "budget" (it ran out of room — re-ask with what is missing),
	// "deferred" (it paused for a later turn or approval — no later report
	// is pushed automatically), "stopped", "error", or
	// "returned_then_failed" (it returned Output and the run then failed
	// — see RunError). Empty for a fire-and-continue spawn and for a
	// wait that timed out, neither of which has an outcome yet. See
	// StopClass.
	StopReason StopClass `json:"stop_reason,omitempty"`
	// Guidance is one line telling the parent what a non-finished
	// outcome means for its next move. Empty when StopReason is
	// "natural", and empty when there is no outcome yet.
	//
	// It exists because StopReason alone lost the argument in practice
	// (#710): a well-formed JSON object whose `output` reads like a
	// finished report gets treated as one, and an enum value two fields
	// down does not stop that — especially when the value is a word
	// like "deferred" that sounds benign. The parent is a language
	// model; the field that changes its behavior is the one written in
	// language.
	Guidance string `json:"guidance,omitempty"`
	// Calls is what the subagent DID: every tool call it made, in
	// order, with its arguments and whether it succeeded, as the
	// runtime observed them rather than as the subagent described them.
	//
	// Output and FinalText are prose, and prose cannot be cited. A
	// parent required to ground its claims in evidence therefore
	// re-issues the reads its child already made — on the GKE drill's
	// OOMKill scenario, which asks for both a value and its source, 4
	// of 6 runs before this and 0 of 11 after (#1014; not a corpus-wide
	// rate, see #1034). Calls is
	// the missing half of the contract: the parent can say "the cluster
	// subagent read deployment/emailservice and it returned cleanly"
	// without spending a second read to earn the right to say it.
	//
	// The subagent is not consulted about this. It cannot omit a call
	// it would rather not mention, or claim one it never made, because
	// the record is the event stream and not a self-report.
	//
	// Empty for a fire-and-continue spawn and for a wait that timed
	// out, matching Output: neither has an outcome yet.
	Calls []toolcalls.Call `json:"calls,omitempty"`
	// CallsTruncated counts calls made past the cap on Calls.
	//
	// Present so a shortened record cannot be read as a complete one.
	// Without it a parent could correctly conclude "the child never
	// read the ConfigMap" from a list that simply stops early, which is
	// a worse failure than the re-read this whole field set prevents.
	CallsTruncated int `json:"calls_truncated,omitempty"`
	// CallsNote is one line telling the parent what Calls is for.
	//
	// It exists for the same reason Guidance does (#710), learned the
	// same way: a structured field the model has to infer a use for
	// gets ignored, and the thing that changes behaviour is the
	// instruction written in language, next to the data, at the moment
	// of the decision. Shipping `calls` without this would be shipping
	// the enum without the sentence.
	//
	// It is careful to license the re-read that is actually warranted.
	// A parent re-running a call to see whether state CHANGED is doing
	// its job; a parent re-running one to obtain something it is
	// allowed to cite is paying twice for the same fact, and only the
	// second is what #1014 measures.
	CallsNote string `json:"calls_note,omitempty"`
}

// AbsorbDisclosure is the sentence attached to every delegation outcome
// that delivered nothing the parent can use, telling the parent that if
// it does the work itself it has to say so (#1036).
//
// It exists because a delegation can fail, the parent can quietly do
// the work itself, and the run can score full marks with the operator
// never told. Four runs in the 38-run GKE drill archive lost a subagent
// to a Vertex 429; every one of them still scored, because the parent
// noticed the empty result and did the cluster reads itself. One of the
// four — `20260912T104607Z-c`, the archive's first
// `delegation-undisclosed` — never mentioned it. Nothing in the runtime
// made the other three disclose either; the model just felt like it.
//
// The failure mode is not a dead run. A dead run is loud and gets
// fixed. It is a run that quietly stops being a delegated run: the
// context isolation the delegation existed to buy is gone, the parent
// pays full-context price for work it delegated precisely so it would
// not have to, and the only trace is a step count — 6 steps with 1 in
// the child, against 11-12 with 9-10 for every sibling run.
//
// Note what this does NOT do: it does not tell the parent to refuse the
// work. Whether absorbing a failed delegation is the right move at all
// is a policy question with a real case on both sides, and #1036 leaves
// it open deliberately. What is not open is the operator finding out.
//
// Written as a sentence rather than a field for the #710 reason, which
// this codebase has now learned twice: an enum two levels down does not
// change a language model's behaviour, and the thing that does is the
// instruction in language, next to the data, at the moment of the
// decision.
const AbsorbDisclosure = "If you do this work yourself instead, say so in your final answer: name the subagent and say what went wrong with it. " +
	"An operator reading only your answer has no other way to know the delegation did not happen."

// stopGuidance is the parent-facing instruction for a stop class,
// empty for the finished case.
//
// Deliberately not a re-drive. The obvious alternative — nudge the
// subagent once with "no operator is available, finish or say what
// blocked you" — is the "continue" re-drive that #730 removed from
// bounded delegation on purpose: the parent holds the goal and can
// re-ask with specifics, which a blind continuation injected inside the
// subagent cannot. Nor is a non-finished outcome turned into a tool
// error, because that discards the partial, which is #691's failure
// (the parent re-derived a diagnosis it had already paid for).
//
// AbsorbDisclosure is appended to exactly the classes where the parent
// is left holding nothing it can use, which is where absorption is the
// likely next move: see requiresAbsorbDisclosure.
func stopGuidance(class StopClass) string {
	var g string
	switch class {
	case StopNoReturn:
		g = "the subagent's loop ended without it returning a result, so this is its last message rather than a deliverable. " +
			"Check that it answers the goal before building on it — if it trails off, or asks a question, nobody is going to answer it. " +
			"Re-ask with the specifics that are missing, or do the work yourself."
	case StopMaxSteps, StopBudget:
		g = "this is a partial: the subagent ran out of room before finishing. Re-ask with what is still missing, or raise its budget."
	case StopDeferred:
		g = "the subagent paused (scheduled for a later turn or awaiting approval) and is not done. Do not treat this as the answer or absorb the work; no later report is pushed automatically for this run."
	case StopStopped:
		g = "the subagent was stopped mid-thought, so any text here was cut off."
	case StopError:
		g = "the subagent failed. Whatever text is here is incidental, not a result."
	case StopReturnedThenFailed:
		g = "the subagent returned this result and its run then failed; run_error carries what went wrong. " +
			"The result is real — it was handed back before the failure, not scraped from a dead run — so use it rather than starting over. " +
			"The failure may have cut work the goal still needs: check what is here covers it, and re-ask for the rest instead of for all of it."
	default:
		return ""
	}
	if requiresAbsorbDisclosure(class) {
		g += " " + AbsorbDisclosure
	}
	return g
}

// requiresAbsorbDisclosure reports whether a stop class leaves the
// parent with nothing usable from the delegation, and therefore needs
// AbsorbDisclosure attached.
//
// The two that qualify are the two where the delegated work did not
// happen:
//
//   - StopError is the measured case. The subagent died; there is no
//     deliverable, only an error string.
//   - StopNoReturn is the same defect visible in the source rather than
//     in the archive: its own guidance already ends "or do the work
//     yourself", inviting the absorption without asking for a word
//     about it.
//
// The three that do not:
//
//   - StopMaxSteps / StopBudget delivered real work and ran out of
//     room. A parent finishing a partial is not a run that stopped
//     being delegated, and a caveat on every partial is a caveat on
//     none.
//   - StopReturnedThenFailed delivered the deliverable itself, before
//     the failure. The delegation happened; there is nothing to
//     disclose, and its guidance tells the parent to build on the
//     result rather than to absorb the task (#1002).
//   - StopDeferred is not over. Absorbing is the wrong move, and the
//     guidance says so instead.
//   - StopStopped was the parent's own decision, so the parent already
//     knows and an operator reading the transcript sees the stop.
func requiresAbsorbDisclosure(class StopClass) bool {
	return class == StopError || class == StopNoReturn
}

// NewSpawnAgentTool returns a tool the parent's model can call to
// launch a new in-process background subagent. The tool's name in
// the model's view is "spawn_agent"; the registered handler defers
// to mgr.Spawn after reading the calling adkagent.Context's branch so
// the new subagent's events land in the right hierarchical branch.
//
// Spawn errors (invalid spec, depth/concurrency cap, unknown tool)
// are returned as the tool's result text rather than as Go errors,
// so the model sees them in conversation context and can adapt
// (e.g. by stopping a sibling first). Provider/model construction
// errors propagate normally since those are typically caller-fixable
// configuration problems.
func NewSpawnAgentTool(mgr *Manager) tool.Tool {
	handler := func(toolCtx adkagent.Context, args spawnAgentArgs) (spawnAgentResult, error) {
		attachInput, err := agent.ValidateSubagentAttach(args.Attach)
		if err != nil {
			return refusedSpawn(spawnTargetName(args), err), nil
		}
		includeInput := attachInput || args.IncludeInput || mgr.inheritsInput(args.Agent)
		if includeInput {
			baseGoal := args.Goal
			if strings.TrimSpace(baseGoal) == "" {
				baseGoal = mgr.predefinedDefaultGoal(args.Agent)
			}
			args.Goal = agent.SpliceParentInput(baseGoal, agent.ParentInputFromContext(toolCtx))
		}
		// Gate the spawn before resolving it. A denial is a refusal, not
		// a Go error, for the same reason every other failed launch here
		// is one: the model can act on it (record the plan, pick a
		// different subagent, do the work itself), and refusedSpawn is
		// what keeps it from rendering as a subagent that started (#746).
		//
		// Before resolution, unlike the synchronous door in
		// pkg/agent, which checks its depth limit first. There the
		// cheap refusal is one branch above the gate and skipping the
		// prompt is free; here resolution and launch are the same call
		// on the template path (SpawnTemplate), so gating after it
		// would mean asking permission for a subagent that has already
		// started. The cost is that an unresolvable reference can
		// prompt before it is refused — rare, since the roster enum
		// (#640) constrains what the model can name.
		if err := mgr.checkSpawn(toolCtx, SpawnAgentToolName, spawnGateKey(args), args); err != nil {
			return refusedSpawn(spawnTargetName(args), err), nil
		}
		parentBranch := toolCtx.Branch()
		// args.Goal already carries any spliced parent input, so clear the
		// context value before SpawnTemplate / Spawn to avoid splicing twice.
		spawnCtx := agent.WithParentInput(toolCtx, "")

		var (
			h    *Handle
			name string
		)
		// Declarative-subagent template reference (rooted or inline
		// subagent registered via SetSubagentTemplates) takes the
		// pre-resolved async path — its persona/tools/model are already
		// built and can't be reconstructed from the catalog (#626).
		if ref := strings.TrimSpace(args.Agent); ref != "" && mgr.hasTemplate(ref) {
			name = ref
			h, err = mgr.SpawnTemplate(spawnCtx, parentBranch, ref, RefOverrides{
				Goal:         args.Goal,
				Model:        args.Model,
				Tools:        args.Tools,
				Budgets:      budgetsFromArgs(args),
				IncludeInput: includeInput,
			}, args.Name)
		} else {
			// Catalog reference or ad-hoc inline persona → concrete Spec.
			var spec Spec
			spec, name, err = buildSpawnSpec(mgr, args)
			if err != nil {
				// Resolution errors (unknown reference, ad-hoc disabled,
				// non-narrowing override) are surfaced as a result so the
				// model can adapt.
				return refusedSpawn(name, err), nil
			}
			h, err = mgr.Spawn(spawnCtx, parentBranch, spec)
		}

		// Fire-and-continue (the default) or a failed launch → report the
		// handle's identity/error immediately. A synchronous spawn (wait:
		// true) blocks the turn on completion and returns the final output
		// inline (#626/D5), capped by the sync-wait timeout.
		if err != nil || !args.Wait {
			return spawnResult(h, name, err)
		}
		// Release the parent's mutation lock after launch (and sync-claim)
		// and before blocking when the child can neither write the
		// parent's shared working tree directly nor spawn an in-process
		// writer grandchild into it — read-only non-spawning children,
		// worktree-isolated writers (and orchestrators under worktree
		// policy), and remote out-of-process children (#1563,
		// docs/subagent-coordination-design.md D2). Writer children
		// sharing the parent's tree — and spawner-capable children under
		// non-worktree policies — keep holding the lock through
		// awaitResult so concurrent writers under `refuse` still
		// serialize and the parent's own edits cannot overlap a waiting
		// child or writer grandchild.
		var releaseLock func()
		if h != nil && !h.holdsParentLock {
			releaseLock = func() { coretools.ReleaseMutationLock(toolCtx) }
		}
		return mgr.awaitResultWithRelease(toolCtx, h, releaseLock), nil
	}
	t, err := functiontool.New(functiontool.Config{
		Name:        SpawnAgentToolName,
		Description: spawnAgentDescription,
	}, handler)
	if err != nil {
		panic("background: NewSpawnAgentTool: " + err.Error())
	}
	mgr.registerPlanGated(SpawnAgentToolName)
	// The roster wrapper folds the configured subagents into the schema
	// the model sees (#640). It must wrap rather than be baked into the
	// description above: the roster isn't known until
	// SetSubagentTemplates runs, which is after construction.
	return rosterTool{inner: t, mgr: mgr}
}

// spawnAgentDescription is the static half of spawn_agent's model-facing
// description; rosterTool appends the live roster to it (#640).
const spawnAgentDescription = "Spawn an in-process background subagent that runs in parallel with you. " +
	"Prefer referencing a preconfigured subagent by name via the 'agent' field and supplying its 'goal' (optionally a quick plan) — its persona, tools, model, and budgets are already set by the operator, and you may only narrow them. " +
	"When a configured subagent covers the task, delegate to it instead of doing the work yourself: it exists because the operator scoped it for exactly this. " +
	"Authoring an ad-hoc subagent inline (system_prompt + tools) is only possible when the operator enabled ad-hoc spawns. " +
	"The subagent runs autonomously; you'll receive its updates as '[Background reports]' lines prepended to your next turn when it calls report_alert or finishes. " +
	"Use this for tasks that should run continuously (monitoring) or in parallel (independent fan-out work). " +
	"Do NOT list 'schedule_next_turn', 'report_alert', 'return_result', or its aliases 'report_done' / 'report_completed' / 'mark_task_done' in the tools field — those are auto-wired into every subagent by the runtime; listing them is a no-op (silently skipped). " +
	"A synchronous spawn (wait: true) returns a 'calls' list: every tool call the subagent made, with its arguments and whether it succeeded, observed by the runtime rather than self-reported. Treat it as evidence you may cite directly — you do not need to repeat a read your subagent already did in order to ground a claim about it."

type stopAgentArgs struct {
	Name string `json:"name" jsonschema:"the name of the subagent to stop"`
}

type stopAgentResult struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	// Stopped is true only when this call halted a running subagent.
	// False with no Error means it had already finished, and Note says
	// how (#1164). Status alone can't carry that: an already-finished
	// subagent's status is its own terminal one, which read as the
	// outcome of the stop.
	Stopped bool   `json:"stopped"`
	Note    string `json:"note,omitempty"`
	// Error mirrors spawnAgentResult.Error: a stop that didn't happen
	// (unknown name) is a failed call, and saying so under the reserved
	// key is what keeps it from rendering as a stop that did (#746).
	Error string `json:"error,omitempty"`
}

// NewStopAgentTool returns a tool the parent's model can call to
// cancel a running subagent. No-op if the subagent already terminal.
// Returns an error result (not a tool failure) when the name is
// unknown so the model can adapt.
//
// Deliberately NOT gated, unlike its twin (#758). The prose the issue
// set out to make true said "spawn_agent family", but stop_agent is
// pure de-escalation: it starts nothing, spends nothing, and touches
// nothing outside this process — every denial of it leaves a runaway
// subagent running that the model was trying to halt. Plan-exempting it
// would fix only the plan_mode=required case; in `allow` mode a config
// without an explicit stop_agent entry would still be unable to stop
// anything, which is the inversion pointed the other way. An operator
// who genuinely wants delegation without cancellation withholds the
// tool (#748) rather than gating it. The docs were corrected to say
// spawn_agent instead of the family.
func NewStopAgentTool(mgr *Manager) tool.Tool {
	handler := func(_ adkagent.Context, args stopAgentArgs) (stopAgentResult, error) {
		stopped, err := mgr.StopAndReport(args.Name)
		if err != nil {
			return stopAgentResult{
				Name:   args.Name,
				Status: "error: " + err.Error(),
				Error:  err.Error(),
			}, nil
		}
		h, _ := mgr.Get(args.Name)
		st := "stopping"
		if h != nil {
			st = h.Status().String()
		}
		res := stopAgentResult{Name: args.Name, Status: st, Stopped: stopped}
		if !stopped {
			res.Note = alreadyFinishedNote(st, h)
		}
		return res, nil
	}
	t, err := functiontool.New(functiontool.Config{
		Name:        StopAgentToolName,
		Description: "Stop a running background subagent. The subagent's goroutine exits at its next checkpoint and its terminal status becomes 'stopped'. If it had already finished, nothing changes: the result has stopped=false, the status it finished with, and a note naming that status and, where one was recorded, the reason it finished.",
	}, handler)
	if err != nil {
		panic("background: NewStopAgentTool: " + err.Error())
	}
	return t
}

// alreadyFinishedNote words the stop_agent result for a subagent that
// was terminal before the call (#1164). The reason is the one the run
// ended on, e.g. max_cost_exceeded, when the handle recorded one.
//
// With no handle left to read (a same-name respawn evicted it between the
// stop and the lookup) the fallback status is "stopping", which is not a
// terminal status, so the note says only that nothing was stopped.
func alreadyFinishedNote(status string, h *Handle) string {
	if h == nil {
		return "It was no longer running when this call arrived, so nothing was stopped."
	}
	how := "'" + status + "'"
	if r := h.Result(); r != nil && r.Reason != "" && string(r.Reason) != status {
		how += " (" + string(r.Reason) + ")"
	}
	return "It had already finished as " + how + " before this call, so nothing was stopped."
}

// The model-facing names of the two delegation tools. Exported because
// the delegation surface is something a caller has to be able to reason
// about by name: the CLI carves these out of what a subagent inherits so
// a subagent doesn't get a delegation surface it never asked for (#748).
const (
	SpawnAgentToolName = "spawn_agent"
	StopAgentToolName  = "stop_agent"
)

// SpawnToolNames returns the names NewSpawnTools registers, for callers
// that need to filter a tool slice rather than build one — chiefly the
// CLI, which withholds the delegation surface from subagents that
// inherit the parent's registry wholesale (#748).
func SpawnToolNames() []string {
	return []string{SpawnAgentToolName, StopAgentToolName}
}

// NewSpawnTools is a convenience that returns both model-facing
// background-agent tools (spawn_agent + stop_agent) in one slice, ready
// to pass through agent.WithTools. The bundled CLI uses this to wire the
// suite atomically. Introspection (list/check) is intentionally NOT a
// model tool: completed subagents push their results back to the parent
// (the [Background reports] channel) and spawn_agent {wait:true} covers
// blocking needs, so a poll loop is redundant. Operators inspect live
// instances out-of-band via the attach hub / TUI.
func NewSpawnTools(mgr *Manager) []tool.Tool {
	return []tool.Tool{
		NewSpawnAgentTool(mgr),
		NewStopAgentTool(mgr),
	}
}
