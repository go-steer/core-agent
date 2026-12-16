# Flow: subagent spawn

**Sign-off (draft — awaiting maintainer verification):** checked against `bb7822c4` (replace with `**Signed off:** @mastersingh24, YYYY-MM-DD, <short-sha>` on review).

This walkthrough traces both subagent doors—declarative synchronous tools in `pkg/agent` and runtime background subagents (local and remote A2A) in `pkg/agent/background`—from config loading through child isolation, bounded execution, and report routing back to the parent.

## 1. Declarative loading and dual-door wiring at startup

1. **Config discovery (`pkg/config`):** `config.LoadOrDefault` / `config.LoadFileWithAgentsDir` decodes `config.Config.Subagents` (`config.SubagentSpec`) and `config.Config.ApplyAgentsDir` loads `<agentsDir>/subagents/*.md`, binding `config.SubagentSpec.SetBaseDir` and validating names, `Mode`, `Tier` vs `Model`, `Capability`, `Budgets`, `Scheduler`, `Inherit`, `Memory`, `MCPTools`, and `Remote` via `config.Config.Validate`.
2. **Tier and thinking resolution:** `config.Config.ResolveTierModel` resolves `modeltier.Tier` (`taskclass.ModelForTier` or provider profile tiers) onto the parent's provider, and `config.Config.SubagentThinkingLevel` inherits the parent's thinking level unless overridden.
3. **Dual materialization (`cmd/core-agent`):** For each `config.SubagentSpec`, startup builds:
   - **Remote A2A (`Remote != nil`):** Calls `background.NewA2AClient` (`background.A2AConfig`) to produce an async-only `background.SubagentTemplate`.
   - **In-process:** Resolves memory (`agent.ResolveSubagentMemory`), strips `background.SpawnToolNames` on inheritance, loads dedicated `<root>/{AGENTS.md,mcp.json,skills/}` or filters the parent's surface, enforces `config.CapabilityReadOnly`, and builds both a synchronous `*agent.Agent` (`agent.New` with `agent.WithSubagentDescription`, `agent.WithMode`, `agent.WithSubagentMode`, `agent.WithSubagentInheritInput`, `agent.WithOutputSchema`, `agent.WithSubagentMaxDepth`, `agent.WithSubagentBudgets`, and `agent.SubagentReturnContract`) and a `background.SubagentTemplate`.
4. **Manager and parent wiring (`pkg/agent/background` + `pkg/agent`):**
   - `background.NewManager` (with `background.WithProvider`, `background.WithGate`, `background.WithCatalog`, `background.WithAllowAdhoc`, `background.WithSmallModelID`, `background.WithSpawnPricingCheck`, `background.WithSyncWaitTimeout`, `background.WithParallelWritePolicy`, `background.WithFinalReport`, `background.WithSoftBudgetNotice`) builds the parent's `*background.Manager`.
   - `background.NewSpawnTools` registers `spawn_agent` (`background.NewSpawnAgentTool`) and `stop_agent` (`background.NewStopAgentTool`); `background.Manager.SetSubagentTemplates` installs the templates and rebinds any template spawn tools to this manager.
   - `agent.WithSubagents` wraps each declarative `*agent.Agent` via `agent.NewSubagentTool`; `agent.WithBackgroundManager` accepts the `agent.SubagentManager` interface (implemented by `*background.Manager` to avoid a `pkg/agent` ↔ `pkg/agent/background` import cycle) and calls `AttachParent` at the end of `agent.New`.

## 2. Synchronous subagent invocation (`pkg/agent`)

When the parent calls a declarative subagent tool created by `agent.NewSubagentTool`:

1. **Depth and permission gate:** Rejects calls at or above `maxDepth` (default 2), then gates via `permissions.Gate.CheckToolCallWithArgs` under namespace `"spawn_agent"` (sharing one policy bucket with `spawn_agent`).
2. **Branch and session isolation:** Wraps the parent's session service in a branch-injecting service (`<parent>.<name>`) with an invocation-unique derived session ID so concurrent calls never collide.
3. **Bounded execution and billing:** Runs a fresh ADK runner inheriting parent plugins (`agent.SubagentPluginConfig`), applies `permissions.WithIsolatedWorktree` when configured, enforces `MaxWallclock`/`MaxTurns`/`MaxCostUSD` (with optional `finish_task` final-report synthesis via `agent.FinishTaskToolName`), bills child turns to the parent via `agent.SideUsageSettler.AppendSideUsage`, and bubbles durable write-gate confirmations back to the parent.
4. **Return contract:** Returns the result (validated against `OutputSchema` in task/single-turn modes) plus runtime-observed tool calls.

## 3. Runtime background spawn (`pkg/agent/background`)

1. **Tool entry (`background.NewSpawnAgentTool`):** Validates input/attachment splicing (`agent.ValidateSubagentAttach`, `agent.SpliceParentInput`), gates via `permissions.Gate.CheckGenericWithArgs` (`background.SpawnAgentToolName`, plan-gated via `permissions.Gate.RegisterPlanGatedTools`), and dispatches to `background.Manager.SpawnTemplate` (declarative ref: allows `"small"` downshift and budget tightening only) or `background.Manager.Spawn` (predefined `background.Spec` via `background.WithPredefinedSpecs` or ad-hoc persona when `background.WithAllowAdhoc` is enabled). Operator surfaces call `background.Manager.SpawnRef` / `background.Manager.SpawnSubagent` and inspect via `background.Manager.List`, `background.Manager.Get`, and `background.Manager.Catalog`.
2. **Preflight and isolation (`background.Manager`):** Enforces pricing checks (`background.SpawnPricing`), `background.ErrDepthExceeded`, `background.ErrSelfSpawn`, unique running name (`background.ErrSubagentExists`), concurrency cap (`background.ErrTooManyConcurrent`), and parallel-write policy (`refuse` | `worktree` | `warn` | `allow`; `"worktree"` provisions an isolated git worktree, attaches `permissions.WithIsolatedWorktree`, and records `agent.IsolatedWorktreeStateKey`). Detaches the child context with `context.WithoutCancel`, stamps `permissions.WithSubagentSource`, registers `background.Handle` before model construction, and derives a `<parent>.bg.<name>` branch session.
3. **Autonomous child loop (`pkg/agent/autonomous`):** Spawns a goroutine running `autonomous.Run` with a fresh child `*agent.Agent` (`agent.ModeAutonomous`, own `usage.Tracker`, `agent.WithSideUsageTracker` pointing to the parent's tracker, inherited gate/compactor/plugins/memory, and auto-wired `report_alert`). Configures `autonomous.WithoutCheckpoints`, `autonomous.WithReturnTool` (`autonomous.DefaultReturnToolName` = `return_result`), `autonomous.WithStopOnNaturalEnd` when bounded (`background.ModeBounded` vs `background.ModeStanding` with a scheduler), budgets (`autonomous.WithMaxTurns`, `autonomous.WithMaxCost`, `autonomous.WithMaxWallclock`, `autonomous.WithPerTurnTimeout`, `autonomous.WithFinalReport`, `autonomous.WithSoftBudgetNotice`), `autonomous.WithPermissionsGate`, `autonomous.WithDurableWriteGate`, and `autonomous.WithProgress`.

## 4. Report routing and cancellation

- **Synchronous wait (`wait: true`):** `background.NewSpawnAgentTool` releases the parent's mutation lock (`tools.ReleaseMutationLock`) when safe and blocks up to `syncWaitTimeout`. A single-delivery claim state machine ensures a completion returned inline is not re-delivered as a duplicate alert; if the wait times out, the child keeps running and delivers its completion asynchronously later.
- **Asynchronous push:** When a child calls `report_alert` or finishes, `background.Manager` enqueues an alert onto its bounded alert queue and wakes the parent via `agent.Agent.RequestWake`. At the start of the parent's next turn, `agent.Agent.Run` drains pending alerts through `agent.SubagentManager.PrependPendingAlerts`.
- **Cancellation:** The parent model calls `stop_agent` (`background.NewStopAgentTool` -> `background.Manager.StopAndReport`, ungated); operators call `background.Manager.Stop` / `background.Manager.StopSubagent`; daemon shutdown calls `background.Manager.Close`.

## 5. Remote out-of-process spawn (A2A and pluggable spawners)

- **Declarative A2A:** `background.Manager.SpawnTemplate` routes remote templates to `background.A2AClient.Spawn` (implementing `background.RemoteAgentSpawner`), which lazily fetches `/.well-known/agent-card.json` (`background.A2AClient.Card`), runs JSON-RPC `message/stream` or `message/send` + `tasks/get`, and fans `background.RemoteAgentEvent`s into the same `background.Handle` and alert pipeline (`tasks/cancel` on stop).
- **Consumer-pluggable spawner:** Embedders implementing `background.RemoteAgentSpawner` and `background.RemoteAgentHandle` wire `background.NewSpawnRemoteAgentTool` (or `background.RefuseRemoteAgentSpawner`), unifying remote and local handles under `stop_agent` and `[Background reports]`.
- **Named peer delegation:** Separate from `background.Manager`, `compose.BuildCallPeerTool` (`peer.New`) delegates to peer daemons registered in `attach.PeerRegistry`.
