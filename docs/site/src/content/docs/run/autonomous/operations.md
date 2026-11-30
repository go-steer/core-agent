---
title: Autonomous runs
---


`autonomous.Run` is the multi-turn driver for unattended workers — batch jobs, CI tasks, scheduled scripts, anything that needs to keep working after a single `agent.Run` turn would have ended. It loops `agent.Run` against a goal, enforces run-level budgets, and stops when the model signals "done" via an internal lifecycle tool.

Two senses of "autonomous" matter here:

| Sense | Driver | When to reach for it |
|---|---|---|
| **Within one turn** | `agent.Run` already loops the model through tool-call cycles until a final response | Single self-contained tasks: "find every TODO in the repo and write a list" |
| **Across turns** | `autonomous.Run` loops `agent.Run` against a goal | Long-running work the model decomposes into multiple turns |

This page covers across-turn autonomy. For the within-turn case, see [Library API → Streaming events](/embed/api/#streaming-events-to-a-chat-like-ui).

---

## Quick example

```go
import (
    adktool "google.golang.org/adk/v2/tool"
    "github.com/go-steer/core-agent/v3/pkg/agent"
    "github.com/go-steer/core-agent/v3/pkg/agent/autonomous"
)

build := func(extras []adktool.Tool) (*agent.Agent, error) {
    return agent.New(m,
        agent.WithInstruction(
            "You are an autonomous worker. Complete the user's goal end-to-end "+
                "without asking clarifying questions. When finished, call "+
                "report_done with state=\"done\" and put your findings in "+
                "detail — the answer and the evidence behind it, not a "+
                "description of what you did.",
        ),
        agent.WithTools(append(extras, myTools...)),
    )
}

res, err := autonomous.Run(ctx, build,
    "find every TODO comment and write a tracking doc",
    autonomous.WithMaxTurns(20),
    autonomous.WithMaxWallclock(10*time.Minute),
    autonomous.WithPerTurnTimeout(2*time.Minute),
)
```

The driver returns a structured `RunResult{Reason, Turns, InputTokens, OutputTokens, CostUSD, Duration, FinalText, DoneDetail}` plus any error.

`FinalText` is the text of the last **substantive** turn — the last one that both produced output and called a tool (v2.9+; before that, simply the last turn that produced any output). It is the fallback return value wherever `DoneDetail` is absent, which is every path where the model never got to signal completion: a budget cap, a watchdog halt, a provider failure. Under a re-drive loop the trailing turns are the model narrating that it has nothing left to do, so last-wins reliably surfaced the *worst* thing the run said. A run that never calls a tool at all keeps last-wins, since for a pure-reasoning loop the newest text really is the best one.

---

## Constructor pattern

`build` is a constructor — `func(extras []tool.Tool) (*agent.Agent, error)` — not an `*Agent` instance. The driver registers an internal `report_done` tool and passes it to your build function via `extras`; you compose it with your own tools and return a fresh agent.

This shape avoids two problems: mutating a caller-supplied agent across runs (which would race), and polluting `agent.New`'s public surface with "extra tools" plumbing only the autonomous driver needs.

---

## Termination signal

The driver registers a single-purpose `tools.LifecycleTool` named `report_done`. The model calls it to end the run. Override the name with `WithDoneToolName` if it collides with one of your own tools; override the description with `WithDoneToolDescription` to teach the model when "done" really means done (e.g. "only after writing a summary file").

Marker-phrase detection ("look for TASK_COMPLETE in the text") is **not** supported and not recommended — the model can hallucinate the marker. Tool-based termination is unambiguous.

**`WithStopOnNaturalEnd` — the other termination rule (v2.9+).** `agent.Run` is already a terminating loop: it drives model → tool → model until the model stops asking for tools. The driver's contribution on top is to inject the continuation prompt and run it again, which is right for a worker that watches something — a turn with no tool calls means *idle*, not *finished* — and wrong for a task with a deliverable, which then runs past its own answer.

Set `WithStopOnNaturalEnd()` and the run ends at the first turn whose last model response asks for no tool, reporting `completed` with that turn's text as `DoneDetail`. On its own it registers **no** done or return tool: one termination path, nothing for the model to choose between and nothing it can forget to call.

Pair it with `WithReturnTool` and the tool **is** registered (v2.9+). The two are not alternatives but a preference order: a model that calls the tool hands back a curated result and ends; a model that just stops still ends, with its last message as the result. Nothing can hang, because the natural end never stops being a termination path — so the pairing is the better default whenever the model has a name it might reach for.

This is what `pkg/agent/background` uses for a bounded delegation; see [Subagents](/agent-design/subagents-and-wrappers/#how-a-delegation-ends-v29).

---

## Budgets

| Option | Caps |
|---|---|
| `WithMaxTurns(n)` | Number of `agent.Run` invocations. Default 50. |
| `WithMaxTokens(in, out)` | Cumulative input / output token totals across all turns. |
| `WithMaxCost(usd)` | Cumulative dollar cost. Requires `WithPricing`, `WithTracker`, or `WithSideTracker`. |
| `WithMaxWallclock(d)` | Total wall-clock duration (enforced between turns and mid-turn). |
| `WithPerTurnTimeout(d)` | Per-turn `context.WithTimeout`; one rogue turn can't stall the run. |
| `WithFinalReport(enabled)` | Grants one tool-withdrawn final synthesis call when a budget cap fires after work has started. |
| `WithSoftBudgetNotice(threshold)` | Injects one wrap-up notice at `threshold` of `WithMaxCost` (e.g. `0.80`) or within the final 2 turns of `WithMaxTurns`. |

Budgets are evaluated between turns, and `WithMaxCost` and `WithMaxWallclock` are also enforced **inside** a turn. A single turn is an unbounded tool loop, so between-turn-only caps sit idle through the runaway they exist to stop. Without `WithFinalReport(true)`, crossing the bound mid-turn stops draining the turn and ends the run with `max_cost_exceeded` or `wallclock_exceeded` carrying whatever text the model had produced up to that point. With `WithFinalReport(true)`, hitting any budget cap after work has started grants one tool-withdrawn synthesis call (with only the return/done tool or `finish_task` callable, and a short detached window on wall-clock expiry) while keeping the honest budget stop reason. Pair it with `WithSoftBudgetNotice(autonomous.DefaultSoftBudgetThreshold)` to nudge long-running workers to wrap up cleanly around 80% spend or in their final two turns without softening the 100% hard ceiling.

### Surviving the context wall on long runs

A long autonomous run that doesn't manage its context will eventually outgrow the model's window. The autonomous driver respects the same context-management mechanisms documented in [Context management](/concepts/context-management/) — if the agent was constructed with `WithCompactor(NewDefaultCompactor())` the post-turn threshold check fires between autonomous turns and the next turn drains a pending compaction before its actual work. Same for `WithCheckpointer` when the model calls `mark_task_done` between subgoals.

For runs that do heavy file reads or web fetches, also wire the agentic wrappers (`tools/agentic.AgenticReadFile`, `AgenticGrep`, etc.) so the bulk of tool output never lands in the parent's context to begin with. The combination keeps prompt-cache hit rates high and bounds per-turn cost on runs that otherwise grow unboundedly.

---

## Failure policy

By default any turn-level error aborts the run. Install `WithRetryPolicy` for transient-error recovery:

```go
autonomous.WithRetryPolicy(func(err error, attempt int) autonomous.RetryDecision {
    if attempt > 3 { return agent.AbortRun }
    if isTransient(err) { return agent.RetryTurn }
    return agent.SkipTurn
})
```

`AbortRun` returns `RunResult{Reason: StopReasonRetryAborted}` plus the underlying error. `RetryTurn` re-runs the same prompt. `SkipTurn` advances to `WithContinuationPrompt` (default `"continue"`) and treats the failed turn as if it had completed without a done signal.

---

## Permission modes

For unattended runs, use `permissions.ModeYolo` (or `ModeAllow` with an explicit allowlist) — `ModeAsk` would deadlock waiting for a human who isn't there. If you do use `ModeAsk`, wire a `permissions.Prompter` that fails fast (e.g. `tools.RefusePrompter`).

When your `build` function constructs gated tools, pass the gate to the driver via `WithPermissionsGate(g)`. The driver does a single startup check — `Mode==ask && !HasPrompter` errors out before invoking `build`, so you don't burn an LLM round-trip discovering the misconfiguration. Runtime gating is still enforced by the tools themselves; `WithPermissionsGate` only enables the deadlock guard.

See [Permissions](/concepts/permissions/) for the underlying gate semantics.

---

## Asking the user during autonomous runs

A real tension: the agent's instructions might say *"always ask before any cluster modification"* but there's no human staring at a REPL prompt. Two patterns work depending on how long the wait might be.

**In-turn (the agent waits inside one turn).** The agent calls an `ask_user` tool whose handler blocks until the answer arrives, then returns the answer as the tool result. `tools.NewAskUserTool` ships this; the bundled CLI exposes it as `--ask=stdin|auto|off`. Best fit for short clarifications inside a working turn.

**Status + new turn (the agent yields between turns).** For long waits — human is on lunch, another agent has to finish first — the agent emits a status (a `tools.LifecycleTool` call that returns immediately) and ends its turn. A driver loop on the consumer side reads the next input from wherever and starts a fresh `agent.Run`.

The bundled prompters cover the common shapes:

| Prompter | When to use |
|---|---|
| `tools.StdinPrompter(in, out)` | Interactive CLI; Scion-style stdin-fed adapters |
| `tools.RefusePrompter(reason)` | Headless / batch / CI runs where no human is reachable. The agent gets the refusal as the tool result and adapts ("running unattended; proceed with reasonable defaults") instead of blocking forever |
| `tools.StaticPrompter(answer)` | Test fixture |

---

## Crash-resume

When the agent is wired with `WithEventLog`, `autonomous.Run` emits a checkpoint event after every turn (and a final checkpoint with `stop_reason` on loop exit). A later `autonomous.Resume` call against the same session walks the event log, re-derives the run totals from the latest checkpoint, and continues from the next turn.

```go
import (
    "github.com/glebarez/sqlite"
    "github.com/go-steer/core-agent/v3/pkg/agent"
    "github.com/go-steer/core-agent/v3/pkg/agent/autonomous"
    "github.com/go-steer/core-agent/v3/pkg/eventlog"
)

handle, _ := eventlog.Open(ctx, sqlite.Open("/path/to/sessions.db"))
defer handle.Close()

// Phase 1: original run, capped at 5 turns.
res1, _ := autonomous.Run(ctx, build, "the goal",
    autonomous.WithMaxTurns(5))
// ... process exits, machine reboots, whatever ...

// Phase 2: pick up where Phase 1 left off.
res2, _ := autonomous.Resume(ctx, resumeBuild,
    autonomous.SessionRef{
        Handle:    handle,
        AppName:   "my-app",
        UserID:    "alice",
        SessionID: "long-running-task",
    },
    autonomous.WithMaxTurns(20))
```

`ResumeBuildFunc` differs from `autonomous.Run`'s `BuildFunc` in one detail — it receives the resumed session ID so the constructed agent rejoins the same session via `agent.WithSession`:

```go
resumeBuild := func(extras []adktool.Tool, sess string) (*agent.Agent, error) {
    return agent.New(m,
        agent.WithAppName("my-app"),
        agent.WithSession("alice", sess),
        agent.WithEventLog(handle),
        agent.WithTools(extras),
    )
}
```

Behavior worth knowing:

- **Terminal short-circuit only on `Completed`.** A checkpoint with `stop_reason == "completed"` (the model called `report_done`) returns the stored `RunResult` immediately. Other stop reasons (`max_turns_exceeded`, `wallclock_exceeded`, `context_cancelled`, `retry_aborted`) are interruptions, not terminations — those resume normally with carried-forward totals.
- **No-checkpoint = turn-0 start.** A session with no `/autonomous`-suffix checkpoints is treated as a fresh start. "Take this existing conversation and make it autonomous from here" is a valid use.
- **Cross-binary resume.** Checkpoints carry `Author = "<binary>/autonomous"` (from `os.Executable()`). Discovery filters by the `/autonomous` suffix so a run started under `core-agent` can be resumed under `scion-agent` or `ax-agent` without losing its trail.
- **Budgets carry forward.** `WithMaxTurns(3)` on resume against a session that already used 3 turns fires the pre-turn budget check immediately. Pass a higher budget to extend.
- **Session lock and lease-loss abort.** `autonomous.Resume` takes an exclusive lease on `(AppName, UserID, SessionID)` for its lifetime; concurrent attempts return `eventlog.ErrSessionLocked` with the holder identifier in the error message. If the lease is stolen while `Resume` is running (or if database errors prevent heartbeat refreshes for the loss window — one heartbeat interval short of the steal threshold), `SessionLock.Lost()` fires, `Resume` cancels the in-flight turn or scheduled-wake wait and returns `eventlog.ErrLeaseLost` (`StopReasonContextCancelled`); a stolen lease gets no final checkpoint, a stalled-but-still-held one does. A database outage longer than the loss window therefore ends the run even on a single replica — the supervisor restarts it and `Resume` picks up from the last checkpoint. The supported HA posture is **single-replica with safe restart** (one active worker per session at a time, with safe crash/rolling-restart handoff). See [Sessions → Session lock](/concepts/sessions/#session-lock).

`examples/autonomous-resume/` runs end-to-end with no credentials — uses the scripted mock provider, drives a Phase 1 run capped at 2 turns, then a Phase 2 resume that completes the task.

---

## Lifecycle tool for state emission

`tools.NewLifecycleTool` is the generic state-emission primitive the autonomous driver uses internally for its `report_done` signal. It's also exported for direct use — orchestrator adapters (Scion, AX) wire it for "I'm thinking / blocked / done" emission to their UI even though they have their own loops.

```go
import "github.com/go-steer/core-agent/v3/pkg/tools"

statusTool, _ := tools.NewLifecycleTool(tools.LifecycleOptions{
    Handler: func(ctx context.Context, ev tools.LifecycleEvent) error {
        log.Printf("agent status: %s — %s", ev.State, ev.Detail)
        return nil
    },
})
```

`AllowedStates` constrains what state labels the model can emit; the autonomous driver uses `[]string{"done"}` to scope its internal instance. Consumer-supplied handlers route emissions wherever they need to go — stderr, a status file, a websocket, an orchestrator's event log.

---

## Subagents

For tasks where the model should delegate focused work to a specialized agent (research, planning, summarizing), wire one or more subagents via `agent.WithSubagents([]*Agent)`:

```go
research, _ := agent.New(researchModel,
    agent.WithName("research"),
    agent.WithEventLog(handle),
    agent.WithInstruction("you are a researcher; answer concisely"),
)
parent, _ := agent.New(parentModel,
    agent.WithEventLog(handle),
    agent.WithSubagents([]*agent.Agent{research}),
    agent.WithInstruction("delegate fact-finding to the research subagent"),
)
```

The parent's model sees a `research` tool it can call with a `request` string. The handler dispatches the inner agent's runner; the joined final text comes back as the tool result. Subagent events stream live into the parent's audit log under `Branch="<parent_branch>.research"`.

See [Library API → Subagents](/embed/api/#subagents) for the full API surface — depth caps, custom branch labels, per-subagent options. `examples/with-subagent/` runs end-to-end with no credentials.

---

## Composition with recording and mock providers

Both layers compose transparently. To record a run for offline replay, wrap the model before passing it into `build`:

```go
m = recording.NewRecorder(m, recordFile)
build := func(extras []adktool.Tool) (*agent.Agent, error) {
    return agent.New(m, agent.WithTools(extras))
}
```

To test the loop without burning quota, drive `autonomous.Run` against a `mock.NewScripted(...)` model. `examples/autonomous/` runs end-to-end this way with no credentials.

---

## What's deferred

- **Pause / resume mid-run.** The orchestrator-driven pattern (Scion, AX) covers this naturally; standalone needs more design.
- **Streaming structured results.** `WithProgress(callback)` covers per-event observation today; richer shapes will land when a consumer asks.
- **`--autonomous` CLI flag.** The bundled `cmd/core-agent` is a REPL / one-shot tool. Long-running autonomous use is a library / script concern.
