# Flow: one turn, end to end

**Sign-off (draft — awaiting maintainer verification):** checked against `bb7822c4` (replace with `**Signed off:** @mastersingh24, YYYY-MM-DD, <short-sha>` on review).

This walkthrough traces a single user or operator turn from driver entry through `pkg/agent`, the ADK runner, model invocation, tool execution, guardrails, event persistence, and usage accounting.

## 1. Driver entry

Every surface converges on `agent.Agent.Run`, which returns a streaming `iter.Seq2` of ADK events:

- **Headless (`-p`):** `runner.Headless` constructs the agent via `agent.New`, stamps the operator task with `agent.WithOperatorTask`, calls `agent.Agent.Run`, wraps the iterator in `usage.TurnTap`, and renders events with `runner.WriteEvents`.
- **Interactive REPL:** `runner.Run` (configured with `runner.RunOptions`) selects between stdin input and `agent.Agent.WakeRequested`, calling `agent.Agent.Run` per turn.
- **Attach daemon (`--no-repl` or multi-session):** Remote `POST /sessions/.../inject` calls `attachadapter.Adapter.InjectAsContextWithID` (or `attachadapter.Adapter.QueueAsContextWithID`), which enqueues the message on `agent.Agent` and signals `agent.Agent.RequestWake`. `runner.WakeLoop` (configured with `runner.WakeLoopOptions`) wakes on `agent.Agent.WakeRequested` and calls `agent.Agent.Run` with an empty prompt to drain the inbox.
- **Special entries:** `agent.Agent.RunContent` resumes with a pre-built content payload (such as a durable write-gate confirmation), and `agent.Agent.RunWithContents` runs against caller-supplied history.

## 2. Pre-turn pipeline and pause-hold

`agent.Agent.Run` runs an ordered pre-turn pipeline before touching the model:

1. **Pause-hold:** Blocks if the operator closed the pause gate via `agent.Agent.Pause` or `agent.Agent.InterruptAndHold`, resuming when `agent.Agent.Resume`, `agent.Agent.ResumeWithMode`, `agent.Agent.ResumeWith`, or `agent.Agent.ResumeWithContext` opens it (or refusing if the context cancels).
2. **Guardrail restore and preflight:** Restores durable guardrail state from `eventlog.GuardrailStore`, settles late-billed spend against `agent.CostCeiling` and `watchdog.Watchdog`, and refuses immediately if a prior turn tripped the cost ceiling or enforce-mode watchdog (classified for callers by `agent.IsCostCeilingExceeded` and `agent.IsWatchdogTripped`).
3. **Turn boundary and history maintenance:** Notifies `watchdog.Watchdog` and `permissions.Gate` of the turn boundary, repairs dangling tool calls, and drains any pending checkpoint (`agent.WithCheckpointer`) or compaction (`agent.WithCompactor`, `agent.DefaultCompactor.ShouldCompact`).
4. **Prompt assembly:** Prepends pending background subagent alerts via `agent.SubagentManager`, drains the queued inbox, captures the operator task for `auto`-mode approval, triggers session titling, preloads memory, and prepends watchdog feedback (`agent.WithWatchdogFeedback`).

## 3. Context stamping and ADK dispatch

`agent.Agent.Run` stamps per-turn values onto the turn context before calling ADK's `google.golang.org/adk/v2/runner.Runner.Run` with `StreamingModeSSE`:

- Caller identity (`auth.WithCaller`) and per-session permission sub-gate (`permissions.WithSessionGate`).
- Running agent handle (`agent.WithRunningAgent` / `agent.FromContext`) and isolated worktree path (`permissions.WithIsolatedWorktree`).
- Auto-mode approver context (`permissions.WithApproverContext`), retry state (`models.WithPriorSuccess`), and step ceiling (`agent.WithMaxSteps` / `agent.WithFinalReport`).
- Emits `wire.EventStatusUpdate` with `wire.TurnStateStreaming` through `agent.Agent.SetOperatorEventEmitter` / `agent.Agent.Emit`.

When `agent.WithCompactor` is configured, the session service wrapper slices history at the latest `agent.CompactionMetadataKey` summary event before ADK builds the model request.

## 4. Model provider invocation

At startup, `models.Resolve` picks the `models.Provider` (registered via `models.Register` or `models.RegisterProfiles`, with fallback to `models.AutoDetectProvider`). Calling `models.Provider.Model` produces the ADK LLM:

- `anthropic.Provider.Model` adapts `core-models` via `models.Adapt` with prompt caching (`anthropic.CacheOptions`) and server-side tools.
- `gemini.Provider.Model` adapts `core-models` via `models.Adapt` and wraps it with `models.RetryPolicy` (`models.RetryPolicy.IsTransient`, `models.RetryPolicy.IsTransientAfterSuccess`).

`agent.New` wraps the LLM outermost to strip invalid-role audit events and run per-request cost-ceiling preflight checks before each `GenerateContent` call.

## 5. Tool dispatch and plugins

When the model emits a tool call, ADK runs plugins wired via `agent.WithPlugins` (durable effect outbox first, then `approval.New` write gate) and invokes the tool:

- `agent.New` wraps registered tools with `tools.SerializeMutating` / `tools.SerializeMutatingToolset` (`tools.MutationSerializer`) so read-only calls run concurrently while mutating calls serialize, and with `tools.DurationInstrumenter.Instrument` / `tools.DurationInstrumenter.InstrumentToolset` (`tools.NewDurationInstrumenter`) for OTel latency metrics.
- Built-in tools (`tools.Build`) and external toolsets (`tools.GateToolset` / `tools.GateTool`) enforce `permissions.Gate` before execution (see [permission-decision.md](./permission-decision.md)).

## 6. In-turn streaming tap: guardrails, hooks, and event log

`agent.Agent.Run` taps every event yielded by the ADK runner:

- **Guardrails:** Enforces `agent.CostCeiling` (`MaxTurnUSD`, `MaxSessionUSD`, `MaxDailyUSD`), feeds `watchdog.Watchdog.ObserveToolCall` (`agent.WithWatchdog`, `agent.WithWatchdogEnforce`), and cuts the turn (`watchdog.ScopeTurn`) or halts the session (`watchdog.ScopeSession`) on `watchdog.SeverityCritical`.
- **Hooks:** Invokes the `agent.WithEventHook` callback—wired by `cmd/core-agent` to `hooks.Dispatcher.OnEvent` (constructed via `hooks.New`), which runs shell hooks gated by `hooks.CommandGate` (`permissions.Gate.CheckBash`).
- **Persistence:** Every committed ADK event passes through `eventlog.Handle.Service` (wired via `agent.WithEventLog`), stamping `eventlog.FinishReasonMetadataKey` and `eventlog.ModelVersionMetadataKey` and writing the ADK row plus the monotonic-seq `agent_eventlog` overlay row in one transaction.
- **Usage:** The caller's `usage.TurnTap` calls `usage.TurnTap.Observe` per event and `usage.TurnTap.Commit` on `TurnComplete`, recording `usage.TurnUsage` in `usage.Tracker.AppendUsage`. Callbacks installed via `usage.Tracker.SetOnAppend` and `usage.Tracker.SetOnTurn` emit `wire.EventUsageUpdate` and persist spend to `eventlog.SpendStore` and `compose.DailySpendLedger`.

## 7. Post-turn cleanup and terminal events

When the iterator finishes (normally, on error, or on caller break), `agent.Agent.Run` runs post-turn cleanup:

1. Cancels the turn context and closes the OTel turn span.
2. Evaluates `agent.Compactor.ShouldCompact` to arm compaction for the next turn.
3. Drains boundary `agent.CostCeiling` / `watchdog.Watchdog.Check` alerts and queues interrupt, refusal-storm, approver, and `wire.TurnError` (`wire.ClassifyTurnError`) audit rows.
4. Clears `agent.Agent.TurnInFlight`, flushes queued audit rows to `pkg/eventlog`, runs `hooks.Dispatcher.OnTurnEnd`, and emits `wire.EventTurnComplete` or `wire.EventTurnError` followed by `wire.EventStatusUpdate` (`wire.TurnStateIdle`).
