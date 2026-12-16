# Flow: session persistence and resume

**Sign-off (draft — awaiting maintainer verification):** checked against `bb7822c4` (replace with `**Signed off:** @mastersingh24, YYYY-MM-DD, <short-sha>` on review).

This walkthrough traces how sessions are persisted to durable storage, tailed live, lazily resumed after a daemon restart or idle eviction, auto-continued after an interrupted turn, and exported to JSON transcripts on exit.

## 1. Opening durable storage and wiring into `agent.Agent`

`cmd/core-agent` enables durable storage when `--session-db`, `--session-db-path`, `--continue`, `--resume`, an attach listener, or a non-SQL transcript backend is configured:

- **SQL path (`eventlog.Open`):** Opens one shared `*gorm.io/gorm.DB` pool (tuning SQLite `busy_timeout`, `_txlock=immediate`, and WAL mode unless `eventlog.WithSkipWAL` is set), constructs ADK's database `google.golang.org/adk/v2/session.Service` on that same pool, runs migrations for ADK's tables and `agent_eventlog`, and initializes `eventlog.NewGuardrailStore`, `eventlog.NewSpendStore`, and `eventlog.NewDecisionStore`.
- **External transcript path (`eventlog.OpenTranscript`):** Binds a pluggable `statestore.Transcript` (alias for `eventlog.Transcript`, e.g. `agentengine.Open`) for the event stream while keeping control/index/state stores (`eventlog.GuardrailStore`, `eventlog.SpendStore`, `eventlog.DecisionStore`, run lock, continuation claims, boot log) on the local SQL DB, optionally fenced across replicas via `eventlog.WithResidencyLease`.
- **Atomic overlay callback:** On SQL, `eventlog.Open` registers a GORM after-create callback on the shared `*gorm.io/gorm.DB`. When `eventlog.Handle.Service` appends an event, it stamps `eventlog.FinishReasonMetadataKey` and `eventlog.ModelVersionMetadataKey` and delegates to ADK's `AppendEvent`; inside ADK's transaction, the callback inserts the `agent_eventlog` overlay row (assigning monotonic `Seq` and sidecar metadata from `eventlog.WithMetadataExtractor`) in the same commit, with an idempotent `ON CONFLICT (event_id) DO NOTHING` fallback.
- **Agent wiring:** `agent.WithEventLog` installs `eventlog.Handle.Service` as the ADK runner's session service and exposes the handle via `agent.Agent.EventLog`.

## 2. Live writes, stream reads, and spend ledger

- **Writes:** ADK calls `google.golang.org/adk/v2/session.Service.AppendEvent` on `eventlog.Handle.Service` (skipping partial chunks). Each committed event receives a monotonic `Seq` and wakes in-process waiters via `eventlog.Subscribers.Notify`. Deleting a session cascades across ADK events, `:sub:` child sessions, overlay rows, guardrail/decision rows, and scrubs spend rows.
- **Reads (`eventlog.Stream`):**
  - `eventlog.Stream.Since` queries `agent_eventlog` (`seq > fromSeq`, filtered by `eventlog.ForSession`, `eventlog.WithSessionTree`, `eventlog.WithBranchPrefix`, `eventlog.WithAuthor`, `eventlog.WithLimit`) and hydrates ADK events via `google.golang.org/adk/v2/session.Service.Get` on `eventlog.Handle.Service`.
  - `eventlog.Stream.Watch` polls SQL at `eventlog.WithWatchInterval` (default 200ms) or subscribes via `eventlog.Transcript.Subscribe` on external backends without polling.
  - `pkg/attach` type-asserts optional stream extensions (`eventlog.BranchLister.Branches` and `NthNewestSeq`) to bound replay tails and enforce terminal-frame ordering barriers (`LatestSeq` is used internally by `pkg/eventlog` for external transcripts).
- **Spend ledger (`eventlog.SpendStore`):** `compose.DailySpendLedger.InstallOnTracker` appends priced turns via `eventlog.SpendStore.Append` / `eventlog.SpendStore.AppendBatch`. Queries include `eventlog.SpendStore.Fold`, `eventlog.SpendStore.FoldTree`, `eventlog.SpendStore.FoldSince` (process-wide rolling 24h cap for `--max-daily-cost-usd`), `eventlog.SpendStore.History`, and `eventlog.SpendStore.HistoryTree` (restoring a resumed session's `usage.Tracker` without re-pricing).

## 3. ACL persistence and lazy resume on daemon restart

1. **ACL store:** `attach.NewSessionACLStore` migrates `agent_session_acl` on `eventlog.Handle.DB`. `attach.NewSessionRegistryWithStore` persists ACL rows on `attach.SessionRegistry.RegisterOwned`, `attach.SessionRegistry.RegisterOwnedWithCancel`, and `attach.SessionRegistry.RegisterOwnedWithACL`, updates them via `attach.SessionRegistry.AmendACL` / `attach.SessionRegistry.PersistTitle`, and deletes them only on `attach.SessionRegistry.HardDelete`. Idle eviction (`attach.SessionRegistry.SweepIdle` / `attach.SessionRegistry.EvictBefore`) drops only the in-memory entry and cancels its wake loop, keeping the durable ACL row on disk.
2. **Pre-resume ACL gate and singleflight:** On a cache miss in `attach.SessionRegistry.Lookup` / `attach.SessionRegistry.LookupSingle`, the registry checks authorization against `attach.SessionACLStore.FindByAppSID` *before* entering `singleflight` (so unauthorized callers receive 404 without instantiating an agent), then collapses concurrent misses and invokes `attach.SessionResumer.Resume`.
3. **Reproducing the agent (`compose.BuildSessionResumer` -> `compose.ReproduceAgent`):**
   - Loads the ACL row, materializes `auth.Caller`, and calls `compose.ReproduceAgent`.
   - Derives a per-session permission sub-gate (`permissions.Gate.DeriveForSession`), loads per-caller instructions (`instruction.LoadForSession`), restores a fresh `usage.Tracker` from `eventlog.SpendStore.HistoryTree` (`compose.RestoreResumedTracker`), wires `agent.WithEventLog` and `agent.WithSession` to reattach ADK history, wraps the agent in `attachadapter.New`, runs optional auto-continue, and starts `runner.WakeLoop`.

## 4. Auto-continuation of restart-interrupted turns

Three triggers share one classify/claim/inject pipeline: lazy resume inside `compose.ReproduceAgent`, multi-session boot/retry scans (`compose.AutoContinueBootScan`, `compose.AutoContinueRetryScan`), and headless single-session startup (`compose.AutoContinueStartupSession`, `compose.AutoContinueStartupSessionWithConfig`, `compose.AutoContinueStartupRetry`), driven by `compose.AutoContinueRetryLoop`:

1. **Boot & lock guards:** `eventlog.Handle.RecentBoots`, `eventlog.Handle.RecordBoot`, and `eventlog.Handle.UpdateBootAttempted` enforce the crash-loop breaker; `eventlog.Handle.AcquireLock` enforces fleet mutual exclusion.
2. **Tail classification:** `agent.ClassifyInterruptedTailVerdict` (and `agent.ClassifyInterruptedTail` / `agent.ClassifyInterruptedTailWithCalls`) inspects the bounded event tail, standing down on operator interrupts, watchdog cuts, paused/in-flight state, or unacknowledged ambiguous mutating effects (`eventlog.Handle.EffectsAckedAt`).
3. **Claim and inject:** `eventlog.Handle.ClaimContinuation` deduplicates across daemons (released via `eventlog.Handle.ReleaseContinuationClaim` on failure), and `agent.Agent.InjectAs` queues `agent.AutoContinueNoteFor` under `agent.AutoContinueOriginator` for `runner.WakeLoop` to drain.

## 5. Transcript export on exit

When a CLI run finishes, `cmd/core-agent` calls `transcript.Save`, atomically writing a `transcript.Transcript` (`transcript.SchemaVersion`, `transcript.Message`, value-copied `transcript.Usage`) under `<agentsDir>/sessions/<timestamp>.json` (`transcript.SessionsDirName`). `pkg/session` remains a deprecated alias (`session.Save`, `session.Transcript`) until v4.0 so `pkg/transcript` does not collide with ADK's `session` package.
