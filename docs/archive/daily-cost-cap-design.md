# Process-wide rolling 24-hour cost cap (`agent.max_daily_cost_usd`)

**Status:** shipped ([#1275](https://github.com/go-steer/core-agent/issues/1275)).

## Motivation

`docs/archive/selfdev-soak-design.md` decision 14 bounds unattended soak spend with a $50/day cap across sessions, because a single long turn or a sequence of fresh sessions can each stay inside per-turn and per-session ceilings while accumulating an unbounded daily bill (#1235). Before this change, `core-agent` enforced only per-turn (`agent.max_turn_cost_usd`) and per-session (`agent.max_session_cost_usd`) ceilings — each scoped to a single session's `usage.Tracker`. Starting a new session over `POST /sessions` or a cron/dispatcher trigger reset the budget back to $0.

Issue #1275 chose **Option 1**: a reusable process-wide rolling 24-hour cost ceiling in `core-agent` itself (`agent.max_daily_cost_usd` / `--max-daily-cost-usd`) that enforces one aggregate dollar cap across every session in a daemon (and across standalone CLI runs sharing a session database), rather than a soak-local dispatcher check.

## Settled decisions (do not relitigate)

1. **Rolling 24-hour window (`now - 24h`), not a calendar day.** A rolling window is timezone-free, requires no midnight-rollover state, and eliminates the boundary double-spend attack where an unattended loop spends $50 at 23:55 and another $50 at 00:05.
2. **Durable spend-ledger source with in-memory fallback.**
   - When a durable `eventlog.SpendStore` is configured (`--session-db`, default for attach/daemon mode), rolling 24-hour spend is computed by an indexed aggregate query (`SpendStore.FoldSince(ctx, app, now-24h)`) across all sessions of `app` in `agent_budget_spend`. Because `agent_budget_spend` is persisted on the shared database, the daily cap survives daemon restarts, pod rolls, and session evictions, and counts subagent, subtask, approver, and digest side calls recorded by `compose.InstallSpendLedger`.
   - To keep SQL range comparisons exact across SQLite, Postgres, and MySQL regardless of host timezone or fractional-second text formatting (the `pkg/eventlog/claim.go` lesson), `budgetSpendRow` stores `at_unix_nano` indexed under `idx_budget_spend_app_at (app_name, at_unix_nano)`. `NewSpendStore` backfills any pre-existing `at_unix_nano = 0` rows in bounded `seq`-paginated batches on startup, and `FoldSince` filters any remaining unbackfilled `at_unix_nano = 0` rows by exact UTC instant in Go during rolling upgrades.
   - When no durable `SpendStore` is configured (in-memory CLI runs or non-SQL test setups), `compose.DailySpendLedger` maintains a thread-safe in-memory rolling 24-hour ledger fed via `usage.Tracker.SetOnTurn` and pruned on read/write.
   - **Session deletion (`DELETE /sessions/{id}` / `Service.Delete`):** Deleting a session scrubs `(user_id, session_id, event_id)` on its `agent_budget_spend` rows rather than erasing the spend totals, so per-session queries (`Fold`, `FoldTree`, `History`, `HistoryTree`) return empty and recreating the same session ID cannot collide on `idx_budget_spend_event`, while `FoldSince` keeps counting that spend toward the rolling 24-hour cap until it ages out of the window. Normal session completion and idle eviction keep rows intact as before.
3. **Enforcement at all four ceiling seams, including pre-request preflight.**
   - `agent.CostCeiling` gains an additive `MaxDailyUSD float64` field (SemVer-compatible with `v3.2.0`), paired with `agent.WithDailySpendSource(fn func(context.Context) (float64, error))`. When `WithDailySpendSource` is omitted, `Agent` falls back to summing turns within the last 24 hours from its own `usage.Tracker` so a direct library caller setting `MaxDailyUSD` never gets a silently inert bound.
   - **Pre-turn preflight (`preturn.go`):** before any inbox drain, compaction, or model call, `preflight-cost-ceiling` refuses the turn with `*costCeilingError` (`IsCostCeilingExceeded(err) == true`, `TurnErrorCostCeiling`, non-retryable) when rolling 24h spend `>= MaxDailyUSD`. Refusing an unborn sibling session at preflight does **not** write a permanent halt row onto that session, so once older spend rolls out of the 24h window new sessions resume naturally.
   - **Pre-request input estimation (`preflightTurnRequest`):** before sending each LLM request (including child subagent calls), `Agent` projects `dailySpend + pendingEstimate + reservedUSD + estimatedInputCost` against `MaxDailyUSD` and refuses the request before it is sent if it would meet or exceed the daily cap. When actual settled rolling spend is still below `MaxDailyUSD` and only the estimate pushed the projection over, the refusal cuts only the active turn without latching a permanent session halt; when actual rolling spend has already reached `MaxDailyUSD`, the refusal latches the durable session halt. Output tokens remain unknowable before the call, so the preflight check is a floor, matching #1299.
   - **In-turn tap and post-turn boundary:** `maybeEnforceCostCeiling` checks `MaxDailyUSD` on non-partial / usage-bearing events (or whenever the tracker's turn count changes — avoiding redundant SQL queries on streaming text deltas) and at the post-turn boundary, routing trips through the unified turn-outcome reducer (`signalCostCeilingDaily` -> `turnActionHalt`) so the tripping session cuts its turn in flight, emits `guardrail-trip`, logs `[session <id>]`, and persists its durable halt row.
4. **Fail closed on transient spend-store query errors without permanent halt.** If `dailySpendSource(ctx)` returns a database error during `preflightCostCeiling` or `preflightTurnRequest`, the turn or request is refused to protect the daily budget, without setting `costCeilingExceeded = true`. Once the database recovers, the session resumes cleanly without requiring a manual reset. `costCeilingReached()` (consulted by the auto-mode approver) likewise fails closed. Read-only projections (`GET /guardrails`) log and degrade without panicking.
5. **Guardrail inspection, reset, and budget extension.**
   - `attach.CostCeilingInfo` exposes additive `max_daily_usd` and `daily_cost_usd` fields, rendered by `/guardrail` (`attach.RenderGuardrails`) and reflected in the `cost_ceiling` capability flag.
   - `WouldRetrip` considers both session and daily ceilings: when this session's cost ceiling is tripped (`ccTripped`) and rolling 24h spend is still `>= MaxDailyUSD`, a bare `/guardrail reset` or `POST /sessions/{id}/guardrails/reset` is refused with `409 Conflict` (`attach.ErrGuardrailRetrip`). Once older spend ages past 24 hours, a bare reset succeeds. When `ccTripped` is false (for example, resetting an unrelated watchdog halt or issuing a defensive no-op reset on a healthy sibling while other sessions keep the shared daily cap exhausted), a bare reset clears the watchdog or succeeds as a no-op rather than returning `409`.
   - Supplying `+<usd>` / `additional_budget_usd` raises the tripped ceiling(s) — calling `Agent.AddDailyCostBudget` when the daily cap is exceeded, when the session's cost halt was latched by the daily cap, or when only a daily cap is configured — and persists `daily_budget_added_usd` / `GuardrailState.DailyBudgetExtensionUSD` so an operator-granted extension survives restarts. Raising via a session reset applies only to that session's `Agent` rather than loosening the daemon-wide cap for other tenants.
6. **Auto-continue, `AutoResumer`, unpriced models, and `recipecheck` gate.**
   - `Agent.GuardrailHalted()` reports a live daily-cap breach so `compose` auto-continue stands down with `acSkippedGuardrailHalt` (refundable; does not burn hourly attempts). `compose.AutoContinueBootScan` / `AutoContinueRetryScan`, `AutoContinueStartupSession` (the daemon's built-in boot-time drivers), and `compose.AutoResumer` (for external embedders) compare rolling 24h spend against each candidate session's effective ceiling (`MaxDailyCostUSD + DailyBudgetExtensionUSD`), standing down sessions whose effective ceiling is exhausted before waking them or writing boot-intent rows while still resuming sessions whose operator explicitly granted daily runway.
   - `compose.CeilingPricing` treats `MaxDailyUSD > 0` as an operator-set ceiling, refusing unpriced models at startup, `/model`, and background spawns.
   - Because `pkg/config` does not set `DisallowUnknownFields`, `agent.max_daily_cost_usd` is registered in `examples/internal/recipecheck.GatedFeatures` (minimum release `3.3.0-dev.2`) so recipes asserting a daily cap fail CI if pinned to an older daemon image.

## Implementation milestones

### Indexed rolling-window spend store {#DC-1}

- Add `at_unix_nano` and composite index `idx_budget_spend_app_at (app_name, at_unix_nano)` to `eventlog.budgetSpendRow` with one-time legacy backfill in `NewSpendStore`.
- Add `SpendStore.FoldSince(ctx, app, since)` summing spend across all sessions of `app` in `[since, now]`, with rolling-upgrade fallback for `at_unix_nano = 0` rows.
- Add `GuardrailState.DailyBudgetExtensionUSD` and `wire.NewGuardrailResetAuditEventWithDaily` for durable daily budget extensions.

### Agent daily cost ceiling & preflight enforcement {#DC-2}

- Add `CostCeiling.MaxDailyUSD`, `WithDailySpendSource`, `DailyCostUSD`, `AddDailyCostBudget`, and `WouldRetripDailyCostCeiling` in `pkg/agent`.
- Enforce `MaxDailyUSD` in `preflightCostCeiling`, `preflightTurnRequest`, `enforceCostCeilingInTurn`, `maybeEnforceCostCeiling`, `costCeilingReached`, and `GuardrailHalted` through `signalCostCeilingDaily`.
- Thread `MaxDailyCostUSD` through `pkg/agent/run_facade.go`.

### Shared daemon ledger, attach surfaces, and auto-resume stand-down {#DC-3}

- Add `compose.DailySpendLedger` supporting durable `SpendStore` queries and an injectable-clock in-memory rolling 24h fallback.
- Wire `DailySpendLedger` across single-session, multi-session (`SessionFactoryDeps` / `ReproduceAgent`), A2A, and scheduled sessions, plus `compose.CeilingPricing` and `compose.AutoResumer`.
- Surface `max_daily_usd` / `daily_cost_usd`, retrip checks, and budget raises in `pkg/attach` and `pkg/attachadapter`.

### Config, CLI flag, recipecheck gate, and docs {#DC-4}

- Add `agent.max_daily_cost_usd` (`*float64`) in `pkg/config` with non-negative/finite validation and `recipecheck.GatedFeatures` entry (`3.3.0-dev.2`).
- Add `--max-daily-cost-usd` in `cmd/core-agent` (`main.go`, `cli_help.go`, `guardrails.go`, `run_steps.go`).
- Update published docs (`docs/site/src/content/docs/reference/configuration.md`, `docs/site/src/content/docs/concepts/context-management.md`) and add `changelog.d/1275.feat.md`.

## Out of scope

- **Distributed multi-pod budget coordination (Redis / cluster-wide shared atomic budget):** belongs in the v3.4 external-state track (`docs/external-state-design.md`, #1192). Daemons sharing a SQL eventlog already share `agent_budget_spend` reads/writes, but distributed cross-pod pre-call reservation locking is out of scope here.
- **Timezone-specific calendar-day resets (e.g., midnight `America/New_York`):** rolling 24h avoids calendar boundary bursts and timezone configuration.
- **Cross-session in-flight preflight reservations across concurrent HTTP sessions:** per-session concurrent reservations (`turnPreflightReservedUSD`) are accounted for, while cross-session in-flight calls settle as each call commits to the ledger (preflight remains a floor for output spend regardless).
- **Per-tenant / per-user daily caps:** `agent.max_daily_cost_usd` is a process/app-wide spending backstop; per-caller quotas are a separate feature.
