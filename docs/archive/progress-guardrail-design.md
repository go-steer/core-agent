# Progress-based cost and loop guardrails

**Status:** shipped, 2026-11-30 ([#713](https://github.com/go-steer/core-agent/issues/713)).

## Motivation

`core-agent`'s cost guardrails (`agent.max_turn_cost_usd`, `agent.max_session_cost_usd`, and `subagents[].budgets` from #849/#850) all bound *totals*. None models the runaway shape observed on live unattended GKE incident sessions (`019ffc06`: 22 turns / $0.73; `019ffc11`: 46 turns / $1.29, against $0.50 per-turn and $5.00–$10.00 session ceilings):

- Every individual turn was cheap (~$0.07), so `max_turn_cost_usd` stayed silent.
- Arguments changed slightly between calls (broadening queries, tweaking filters/limits/pagination, rewording commands) or interleaved occasional other reads, so exact-arg Critical loop detectors (`repeated-tool-call`, `alternating-tool-cycle`, `dominant-tool-call`) stayed silent, `repeated-tool-name` (15 consecutive) reset on interleaves, `no-new-state` reset on slightly differing payloads or turn boundaries, and `tools-without-text` reset on brief narration.
- The session burned a multiple of a healthy run (~$0.15–$0.30) without writing a file, artifact, alert, or checkpoint, long before the $5.00–$10.00 session ceiling would ever fire.

Gap 1 of #713 (per-subagent budgets) shipped in #849/#850. This design closes Gap 2: near-duplicate tool-argument detection and progress-based cost alerting/enforcement.

## Settled decisions (do not relitigate)

### 1. Near-duplicate tool-argument signal (`near-duplicate-tool-call`) {#PG-1}

- **Signal:** `watchdog.NearDuplicateToolCallSignal`, wired into `watchdog.NewDefaultWatchdog()`.
- **Window & threshold:** sliding window of `DefaultNearDuplicateWindow = 12` calls, firing when a connected component of at least `DefaultNearDuplicateThreshold = 7` calls in the window targets the same tool name with pairwise structural/token similarity `>= DefaultNearDuplicateSimilarity = 0.75` and at least 2 distinct non-equivalent argument forms (connected-component clustering catches gradual broadening progressions where each step is similar to the previous one even as the first and last calls drift apart).
- **Similarity function (pure stdlib, deterministic, O(Window) per call):**
  - Exact equivalents (`argsEquivalent`) score `1.0`, but pure exact-match clusters (`< 2` distinct non-equivalent forms) **defer** to `repeated-tool-call`, `alternating-tool-cycle`, and `dominant-tool-call` ("one behavior, one alert"). The signal also defers when a consecutive exact run (`DeferRun = 5`), dominant exact count (`DeferDominant = 8`), or short exact cycle (`DeferCyclePeriod = 4`) already owns the window.
  - **Target-identity guard:** if two JSON argument objects both specify a non-empty identifying target key (`path`, `file_path`, `file`, `filename`, `target`, `source`, `destination`, `name`, `resource_name`, `pod`, `pod_name`, `container`, `deployment`, `service`, `node`, `id`, `resource_id`, `session_id`, `kind`, `resource_type`, `namespace`, `cluster`, `cluster_name`, `project`, `project_id`) and their canonical values differ (or `url`/`uri`/`endpoint` base URLs ignoring query/fragment differ), similarity is `0.0`. Cluster growth enforces pairwise target-identity compatibility across all admitted members so a single target-omitting call (or bare relative filename) cannot bridge distinct targets into one cluster. This guarantees zero false positives when sweeping distinct files, pods, resources, namespaces, clusters, projects, or URLs even when pagination/option keys repeat. (Known Warn-only tradeoff: 7+ single-key `bash` commands sharing a long CLI flag prefix can still cross `0.75` and emit an advisory Warn, never a halt.)
  - **Weighted key-value + camelCase/snake_case token Jaccard:** pagination/window/formatting modifier keys (`limit`, `page`, `page_size`, `page_token`, `cursor`, `since`, `until`, `start_time`, `end_time`, `timeout`, `tail`, `max_results`, `format`, `sort`, `order`, `verbose`, `glob`, `include`, `exclude`, `context`, …) carry weight `0.25`; query-filter keys (`label_selector`, `field_selector`, `filter`) carry weight `0.50`; substantive keys (including file slice coordinates `offset`/`start_line`/`end_line`, `pattern`, `command`, `old_str`, `new_str`, `content`) carry weight `1.0`.
  - Non-JSON single-token opaque strings (such as the 16-char hex hashes in `testdata/corpus/gke-drill.jsonl`) require `>= 2` tokens and otherwise score `0.0`.
  - `wait_and_verify` is exempt, matching `no-new-state`.
- **Progress reset:** implements `SignalResultObserver`; any substantive progress result (see §2) resets the sliding window and re-arms the signal.
- **Severity:** `SeverityWarn` (never halts under `--watchdog=enforce`). Preserves `TestNewDefaultWatchdog_OnlyProvableLoopsHalt`: heuristic similarity is not a provable exact loop, so it surfaces to operators (`watchdog-alert` SSE event, stderr log, OTel counter) and injects `[watchdog]` model feedback under `feedback`/`enforce`.

### 2. Spend-without-progress alerting and opt-in turn enforcement (`spend-without-progress`) {#PG-2}

- **SemVer-safe spend feed (`pkg/watchdog`):** add optional `SpendObserver` / `SignalSpendObserver` interfaces and `SpendObservation{SessionCostUSD, Turns, Baseline}` alongside `ToolResultObserver`, `TurnObserver`, and `AssistantTextObserver`. `Watchdog` and `Signal` interfaces are unchanged, keeping `pkg/watchdog` strictly SemVer-additive against `v3.2.0` (`verify-apidiff`) and zero non-stdlib dependencies.
- **What counts as substantive progress (`ToolResult.Progress`):**
  - Any successful (`!Failed()`), non-no-op (`!NoOp`), non-rewrite (`UpdatedArtifact == ""`) result where either the tool explicitly opted in via the reserved response key `agent.ToolResultProgressKey` (`"progress": true`), or the tool is a built-in artifact/mutation/report/checkpoint tool (`write_file`, `edit_file`, `delete_file`, `vcs_commit`, `vcs_publish`, `vcs_propose`, `alert`, `mark_task_done`, fresh `record_plan`, `finish_task`, `return_result`, `persist_memory`).
  - `bash`, `spawn_agent`, and read-only/MCP query tools do **not** reset progress on their own (failing safe for GKE read loops and deferred subagent loops like #710). Failed calls, `no_op: true` repeats (#907), and `updated_artifact` rewrites (#1300) never count as progress.
  - On progress, the baseline advances to the latest observed `(SessionCostUSD, Turns)` and both alert stages re-arm.
- **Resumed-session and post-reset baseline seeding:** `Agent` seeds `SpendObservation{..., Baseline: true}` from `tracker.Totals()` before the first turn of a process and after any watchdog reset/scrub, so a resumed session's historical spend or a post-reset turn never immediately re-trips.
- **Two-stage thresholds:**
  - **Stage 1 (early cost-rate alert, default on):** `DefaultNoProgressWarnCostUSD = 0.50` across at least `DefaultNoProgressMinTurns = 8` billed model turns since the last progress milestone. Emits `SeverityWarn` (operator log, `watchdog-alert` SSE frame, `core_agent.watchdog.alerts` OTel counter, and `[watchdog]` model feedback under `feedback`/`enforce`). Requiring both spend and turn count prevents a single expensive frontier request (owned by `max_turn_cost_usd`) from misclassifying as a no-progress spin.
  - **Stage 2 (opt-in enforcement):** when `MaxCostUSD > 0` is configured and no-progress spend reaches `MaxCostUSD` (with `deltaTurns >= MinTurns`), emits `SeverityCritical` with `Scope: ScopeTurn`. Under `--watchdog=enforce`, this cuts the runaway turn in flight, emits `guardrail-trip` (`guardrail: "watchdog"`, `halted_turn: true`), writes a durable `guardrail-turn-trip` eventlog row, stands down auto-continue and boot `AutoResumer` (reusing #1300's exact durable stand-down contract), leaves the session unhalted for the next human prompt, and escalates to a durable session halt after 3 consecutive cut turns (`maxConsecutiveWatchdogTurnCuts`). Under `warn`/`feedback`, it observes/injects feedback without cutting the turn.
- **Zero stays zero for hard cuts:** `NewDefaultWatchdog()` ships with `MaxCostUSD = 0` (warn-only by default), so existing deployments that do not configure a hard no-progress cap are never unexpectedly halted.

### 3. Structured operator event (`watchdog-alert`) and config wiring {#PG-3}

- **Operator SSE event (protocol `1.21.0`):** add non-terminal `wire.EventWatchdogAlert` (`"watchdog-alert"`) carrying `{signal, severity, scope, reason, cleared}` in `pkg/attach/wire` (aliased in `pkg/attach`, parsed in `internal/attachclient`). `Agent.drainWatchdogAlerts` emits it alongside the OTel counter and `onWatchdogAlert` callback so attached operators and headless event subscribers receive early cost-rate and near-duplicate alerts well before any ceiling or halt.
- **Config (`safety.progress_guard`):** optional `config.ProgressGuardConfig` block under `safety` with pointer fields `warn_cost_usd`, `max_cost_usd`, and `min_turns` (distinguishing unset/default from explicit `0`/disabled). Validated in `Config.Validate()`, version-gated in `examples/internal/recipecheck` (`GatedFeatures` at `3.3.0-dev.2`), and wired identically across single-session CLI (`pkg/compose.ResolveGuardrails` + `AppendWatchdogOpts`), multi-session daemon (`pkg/compose.ReproduceAgent`), and facade (`pkg/agent.RunOneShot`).
- **Unpriced models:** like `subagents[].budgets.max_cost_usd` (#850), spend thresholds do not bind for unpriced models ($0/token); behavioral loop signals (including `near-duplicate-tool-call`) remain active regardless, and unpriced models do not fail startup on `progress_guard`.

### 4. Healthy-corpus false-positive gate {#PG-4}

- Every recorded healthy session in `pkg/watchdog/testdata/corpus/gke-drill.jsonl` (64 sessions) must remain 100% silent under `NewDefaultWatchdog()`.
- Dedicated progress-guardrail corpus tests verify zero false positives on realistic healthy iterative coding (multi-file reads, sequential file pagination, distinct edits + tests) and healthy multi-pod/multi-namespace Kubernetes triage, alongside positive replay cases covering #713's broadening-query and high-spend-without-progress shapes.

## Out of scope

- **LLM-as-judge or semantic embedding progress grading:** watchdog signals remain pure, deterministic, zero-LLM-call heuristics.
- **Per-subagent budgets (`subagents[].budgets`):** already shipped in #849/#850 (Gap 1 of #713).
- **Prompt caching / per-turn cost reduction:** tracked separately in #714 (shipped for Anthropic) and provider caching work.
- **Automatic model escalation (`prompt` / `auto` watchdog modes) or `/escalate`:** deferred per `docs/archive/model-selection-design.md`.
- **Self-introspection / wrap-up prompts:** tracked separately in #950 and #1304.
