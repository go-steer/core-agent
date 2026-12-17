# Flow: startup wiring (`cmd/core-agent` and `pkg/compose`)

**Sign-off (draft — awaiting maintainer verification):** checked against `bb7822c4` (replace with `**Signed off:** @mastersingh24, YYYY-MM-DD, <short-sha>` on review).

This walkthrough traces how `cmd/core-agent` boots from `main` to a running driver, which reusable builders live in `pkg/compose` for external embedders (such as `kube-agents`), and why every pre-driver wiring site must pass lazy getters rather than reading `*agent.Agent` eagerly.

## 1. Ordered startup pipeline in `cmd/core-agent`

`cmd/core-agent` parses CLI flags (or dispatches `attach` / `ls` / `auth` / `config`), installs `compose.NewFilteredLogWriter`, and runs a fixed, order-verified sequence of startup steps with LIFO cleanup before handing off to the driver:

1. **Validate flags:** Rejects conflicting `-p`/`-i`/`--no-repl` combinations and determines whether the run is unattended.
2. **Load config and env:** Loads explicit `-c` via `config.LoadFileWithAgentsDir` or walks up for `.agents/` via `config.LoadOrDefault` (`config.Find` -> `config.Load` -> `config.Config.ApplyAgentsDir` -> `config.Config.Validate`), applies workspace trust clamping, and loads `.agents/env.yaml` via `agentenv.LoadManifest` + `agentenv.NewResolver`.
3. **CLI overrides and task profile:** Expands `config.Config.Attach` via `compose.BuildAttachOptions` (overlaying CLI `--attach-*` flags into `compose.AttachOptions`), withholds daemon credentials from child processes (`pkg/childenv`), applies CLI overrides, resolves `--task` via `taskclass.Resolve` + `models.AutoDetectProvider` + `taskclass.ModelForTier`, resolves provider-profile defaults via `profiles.DefaultModel`, and applies `plan_mode`.
4. **Telemetry:** Initializes global OTel trace and meter providers via `telemetry.Setup` and `telemetry.SetupMetrics` before constructing any agent or tool instrumenter.
5. **Model provider and caching:** Calls `models.Resolve`, sets the billing backend via `usage.SetBackend` (`models.BackendOf`), wires Vertex context caching (`compose.MaybeWireContextCache`) and Anthropic prompt caching (`compose.MaybeWirePromptCacheTTL`) *before* calling `models.Provider.Model`, and optionally wraps the LLM in `recording.NewRecorder`.
   - *Embedder note:* Provider packages register in `init()` via `models.Register` (`pkg/models/gemini`, `pkg/models/anthropic`, `pkg/models/mock`) or `models.RegisterProfiles` (`pkg/models/profiles`). `cmd/core-agent` links `gemini` and `anthropic` transitively via `pkg/compose`; an embedder that does not import `pkg/compose` must blank-import the providers it needs.
6. **Permission gate and approver:** Resolves guardrails (`compose.ResolveGuardrails`), builds the daemon template gate via `permissions.FromConfig`, installs `permissions.ConfigGrantStore` and `approval.MutatingModeForConfig`, wires the `auto`-mode approver (`approver.FromConfig` -> `permissions.Gate.SetApprover`) on the template gate *before* derivation, and derives the primary session sub-gate via `permissions.Gate.DeriveForSession`.
7. **Instructions:** Loads `AGENTS.md`/`CLAUDE.md`/`GEMINI.md` via `instruction.LoadForSession` (`instruction.WithHomeAgentsRoot`, `instruction.WithContentRoots`, `instruction.WithInterpolator`).
8. **Core metrics and MCP:** Creates `usage.NewTracker`, registers metrics (`usage.RegisterMetrics`, `digest.RegisterMetrics`, `agent.RegisterMetrics`), creates `digest.LazyStore` and optional LLM digest fallback (`compose.BuildMCPDigestLLMFallback`), and starts MCP servers via `mcp.Build` (cleanup via `mcp.CloseAll`).
9. **Skills and tool catalog:** Applies `tools.Default` disables, loads `SKILL.md` bundles via `skills.LoadAll`, logs `compose.FormatStartupSummary` and `compose.FormatVCSStartupLine`, builds built-ins via `tools.Build`, optional VCS tools (`compose.BuildVCSTools` + `compose.VCSEventSink`), `tools.NewAskUserTool`, and optional `compose.BuildCallPeerTool`.
10. **Pricing, subagent tools, and digesters:** Refreshes pricing (`pricing.Refresh`, `compose.DescribeRefresh`), installs `pricing.NewCatalog` (`compose.CfgToCatalogOverride`) into `usage.SetCatalog` and `usage.SetDeclaredContextWindows`, builds `background.NewManager` + `background.NewSpawnTools`, adds `tools.NewRetrieveRawTool`, wires `agentic_*` wrappers via `compose.BuildAgenticTools` (`models.ResolveSmallModel`), and wraps survey built-ins in `tools.NewDigester`.
11. **Declarative subagents and memory:** Opens long-term memory via `agent.OpenConfigMemoryRouter` (blank-importing `pkg/memory/memorybank` and `pkg/memory/sqlfts`), materializes declarative subagents into sync `*agent.Agent`s and `background.SubagentTemplate`s (`background.Manager.SetSubagentTemplates`), and registers `mcp.RegisterMetrics`.
12. **Agent options, event log, and durable write gate:** Collects `[]agent.Option` (`agent.WithCompactor` via `compose.BuildCompactor`, `compose.AppendCostAndWallclockOpts`, `compose.AppendWatchdogOpts`, `agent.WithCheckpointer` via `agent.NewDefaultCheckpointer`, `agent.WithEventHook` via `hooks.New`, and `agent.WithPostConstruct`). Opens `eventlog.Open` (SQL) or `agentengine.Open` + `eventlog.OpenTranscript` (external transcript), installs `compose.NewDailySpendLedger`, wires `compose.BuildDurableGateOptions`, and resolves `compose.ResolveAutoContinue`.
13. **Attach server and peer hub:** Opens `attach.NewSessionACLStore` + `attach.NewSessionRegistryWithStore`, wires `attach.NewPromptBroker`, builds multi-session auth (`compose.BuildMultiSessionAuthnWithToken`), constructs `compose.BuildSessionFactory` and `compose.BuildSessionResumer` from `compose.SessionFactoryDeps`, and starts `attach.NewServer` (`attach.RegisterMetrics`) plus optional `attach.NewPeerClient`.
14. **Driver dispatch:** Runs `-p` (`runner.Headless` + `transcript.Save`), `--no-repl` (`runner.WakeLoop`), in-process TUI, or line REPL (`runner.Run`). `agent.New` runs inside the driver (or per-session inside `compose.ReproduceAgent`), firing `agent.WithPostConstruct`.

## 2. What external embedders call in `pkg/compose` vs what stays in `cmd/core-agent`

External consumers (such as `kube-agents`) import `pkg/compose` directly for reusable wiring and write only their own binary glue:

| Concern | Reusable in `pkg/compose` | Binary-only in `cmd/core-agent` |
|---|---|---|
| **LLM caches, compaction, subtasks, tools** | `compose.MaybeWireContextCache`, `compose.MaybeWirePromptCacheTTL`, `compose.BuildCompactor`, `compose.BuildAgenticTools`, `compose.BuildMCPDigestLLMFallback`, `compose.BuildVCSTools`, `compose.BuildCallPeerTool`, `compose.NewFilteredLogWriter` | CLI flag parsing, `--log-file` tee, workspace trust prompt |
| **Guardrails, spend, durable write gate** | `compose.ResolveGuardrails`, `compose.ResolveGuardrailsFromConfig`, `compose.ResolveProgressGuard`, `compose.AppendCostAndWallclockOpts`, `compose.AppendWatchdogOpts`, `compose.NewDailySpendLedger`, `compose.BuildDurableGateOptions`, `compose.BuildEffectPredicate`, `compose.ResolveAutoContinue`, `compose.RestoreResumedTracker` | CLI flag binding for cost/watchdog flags, SQLite vs Agent Engine selection |
| **Multi-session daemon factory & resume** | `compose.BuildMultiSessionAuthnWithToken`, `compose.SessionFactoryDeps` (`SessionCustomizer`, `SessionBackgroundFactory`), `compose.BuildSessionFactory`, `compose.BuildSessionResumer`, `compose.ReproduceAgent`, `compose.WakeLoopGroup`, `compose.RegistryTrackerProvider`, `compose.RegistryAgents` | Background-manager recipe hook (keeps `pkg/compose` free of `pkg/agent/background`), declarative subagent builder, TUI/REPL/headless driver dispatch |
| **Pricing & operator summaries** | `compose.RefreshPricing`, `compose.SetPricing`, `compose.RebuildPricingCatalog`, `compose.CfgToCatalogOverride`, `compose.FormatStartupSummary`, `compose.FormatVCSStartupLine`, `compose.BuildAttachOptions` | Subcommands (`attach`, `ls`, `auth`, `config`), `--ui-dir` static SPA mount (and deprecated `--ui`) |

## 3. The lazy getter rule for pre-driver wiring

`agent.New` does not run until driver execution—and in multi-session daemons, a primary `agentRef` stays `nil` forever while `compose.ReproduceAgent` creates per-session agents on demand. Any wiring site before driver start that eagerly reads fields off `agentRef` will panic at startup. Every late-bound consumer takes a getter closure or pointer instead:

- `agent.WithPostConstruct`: assigns `agentRef` right before `agent.New` returns and binds `digest.NewEventlogStore` into `digest.LazyStore` once the session ID exists.
- `compose.BuildAgenticTools`: takes `func() *agent.Agent` (falling back to `agent.FromContext` on multi-session turns).
- `compose.BuildMCPDigestLLMFallback`: takes `**agent.Agent` so MCP tools built early can run subtasks on whichever agent owns the turn.
- `attachadapter.ReplanHandler`: takes a lazy `tools.PlanOwner` getter so `/replan` never dereferences a nil agent at boot.
- Later-step resources follow the same pattern: `compose.VCSEventSink` takes `func() *eventlog.Handle` and `compose.BuildCallPeerTool` takes `func() *attach.PeerRegistry`.
- Inside `agent.New` itself, `agent.NewMarkTaskDoneTool` captures a local `func() *agent.Agent` because ADK snapshots the tool slice before `*agent.Agent` is allocated.
