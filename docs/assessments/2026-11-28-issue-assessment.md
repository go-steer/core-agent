# Open-issue assessment & execution plan — 2026-11-28

**Status:** applied 2026-11-28. Closed milestone `v3.2` (`#16`), created `Track: Transcript & Retention` (`#20`), `Track: Subagent Roster & Coordination` (`#21`), and `Track: Repo, CI & Recipe Hygiene` (`#22`), closed `#1591` (→ `#1590`) and `#1281`/`#1564` (→ `#1555`), reassigned all open issues (0 unmilestoned), and posted scope-refresh notes on `#885`, `#1116`, and `#555`. Between initial audit (`1b7a41ce`) and apply (`5a87725b`), PR `#1601` merged (closing `#1598` under `v3.3`), `#1619` was opened (triaged into `Track: Repo, CI & Recipe Hygiene`), and PRs `#1599` (`#1597`) and `#1615` (`#1600`) received `CHANGES_REQUESTED` reviews so `#1597` and `#1600` stay open in `v3.3` until review feedback is addressed.

Scope: all 84 open issues and 4 open milestones on `go-steer/core-agent` at `origin/main` `1b7a41ce`, reconciled to `5a87725b` at apply (`v3.2.0` GA shipped at `0222deb4`; `Version` fallback bumped to `v3.3.0-dev` at `e3090556`). Every untriaged, recently filed, or potentially fixed issue was checked against `origin/main`, open PRs (`#1599`, `#1601`, `#1615`), and upstream trackers (`core-tui`, `switchboard`, `adk-go`).

## TL;DR

1. **Applied cleanup reduced untriaged sprawl and closed 4 issues + 1 stale milestone (84 initial + `#1619` opened − 4 closed = 81 open, 0 unmilestoned).**
   - Closed the `v3.2` milestone (`#16`, 0 open / 35 closed; `v3.2.0` GA already shipped).
   - Closed 3 duplicate/overlapping issues: `#1591` (duplicate of `#1590`, unique items folded in), plus `#1281` and `#1564` (folded into `#1555`, with `v3.3` milestone cleared before closing).
   - PR `#1601` merged (`5a87725b`), closing `#1598` under `v3.3`. PRs `#1599` (`#1597`) and `#1615` (`#1600`) both have `CHANGES_REQUESTED` reviews, so `#1597` and `#1600` stay open in `v3.3` until those review comments are addressed (dropping `v3.3` from 22 to 20 once they land).
2. **Stopped stuffing everything into `v3.3`.** `v3.3` had bloated to **42 open issues** across eight unrelated domains, plus 9 untriaged issues piled up with no milestone. Adopted a **hybrid milestone model**: two tight, shippable release milestones (`v3.3` at 22 open [20 core + `#1597`/`#1600`] / 1 closed, `v3.4` at 7 open) plus **three non-release theme tracks** (`Track: Transcript & Retention`, `Track: Subagent Roster & Coordination`, `Track: Repo, CI & Recipe Hygiene`) and `Backlog` (26 open).
3. **Fix two live trust/correctness gaps first (Wave 0).** `#1593` (durable write gate `pkg/approval` and effect outbox `internal/effects` are not wired into any shipped binary) and `#1271` (`ci-docs.yml` no-op jobs still satisfy required checks on mixed Go+docs PRs) undermine both product claims and merge safety.
4. **Execute in four ordered waves** so `v3.3.0` ships in ~2–3 focused weeks without waiting on transcript design refreshes, multi-phase subagent steering, or `v3.4` external-state work.

## Headline numbers

| Bucket | Initial (`1b7a41ce`) | Applied (`5a87725b`) | Notes |
|---|---:|---:|---|
| Closed via dedup / fold | — | 3 | `#1591` → `#1590`; `#1281`, `#1564` → `#1555` |
| Closed via merged PR | — | 1 | `#1598` closed by PR `#1601` (`5a87725b`, credited to `v3.3`) |
| `v3.2` milestone (`#16`) | 0 open | **closed** | `v3.2.0` GA shipped `0222deb4` (35 closed) |
| `v3.3` (`#17`, release milestone) | 42 | **22 open** | 20 core + `#1597`/`#1600` (PRs `#1599`/`#1615` have `CHANGES_REQUESTED`); 1 closed (`#1598`) |
| `Track: Transcript & Retention` (`#20`, non-release) | — | **6 open** | `#887` + `#881`–`#885` (gated on design refresh) |
| `Track: Subagent Roster & Coordination` (`#21`, non-release) | — | **11 open** | Epics `#1559`, `#1560` + P1–P4 children |
| `Track: Repo, CI & Recipe Hygiene` (`#22`, non-release) | — | **9 open** | CI gates, surveyor baseline, dev scripts, recipes, rolling pins, plus newly filed `#1619` (`changelog.d/`) |
| `v3.4` (`#18`, release milestone) | 7 | **7 open** | Unchanged: external state, K8s install, workload identity |
| `Backlog` (`#19`) | 26 | **26 open** | Valid, no active consumer or `blocked: upstream` |
| `(no milestone)` | 9 | **0 open** | Every open issue has an explicit home |
| **Total open** | **84** | **81** | 84 initial + `#1619` opened − 4 closed = 81 open (all 85 issues accounted for) |

## What changed since 2026-11-16

The [2026-11-16 triage](2026-11-16-issue-triage.md) cut the backlog from 103 to 77 and got `v3.2.0` GA out the door. Over the next 12 days, focus shifted to getting `shipmind` ship-shape, and three forms of drift crept back in:

1. **Untriaged intake (9 issues at audit, plus `#1619` during apply).** Two subagent epics (`#1559`, `#1560`) were filed without milestones while their children were split between `v3.3` and `Backlog`. Seven more issues arrived before audit (`#1591`, `#1593`, `#1595`, `#1597`, `#1598`, `#1600`, `#1613`), including one exact duplicate (`#1591` vs `#1590`) and three bugs with open PRs (`#1599`, `#1601`, `#1615`), followed by `#1619` (`changelog.d/` fragments to stop `CHANGELOG.md` rebase conflicts).
2. **An unshippable `v3.3` milestone (42 issues).** Putting every non-`v3.4` active item into `v3.3` mixed P0 autonomy bugs with upstream-blocked TUI chips (`#1178`, `#1321`), a rolling bot issue (`#1424`), a 6-issue transcript subsystem (`#881`–`#887`), recipes (`#1555`), and CI hygiene.
3. **Stale issue text and an unclosed milestone.** `v3.2` still showed as open at 0/35. `#885` still advertised Defect 2 (one-shot transcript missing answer), which shipped in `#1553` / PR `#1578`. `#1116` still linked to `docs/self-development-design.md` (moved to `docs/archive/`). `#555` still cited `google/adk-go#479` as open, though upstream closed `#479` on 2026-08-12 (part 1, deferred `gen_ai` histogram semantics, remains upstream-blocked).

## Applied cleanup & in-flight PR status

### 1. Closed via dedup / fold (3 — applied)

| # | Action | Evidence & migration notes |
|---|---|---|
| `#1591` | Folded into `#1590`, closed | Both filed 2026-11-20 for live Gemini Platform UAT of v3.2 Agent Engine Sessions + Memory Bank. Commented `#1591`'s unique items onto `#1590`: (a) unify `CORE_AGENT_TEST_REASONING_ENGINE` / `CORE_AGENT_TEST_AGENT_ENGINE`, (b) CLI `--continue`/`--resume <sid>` across SQLite wipe, and (c) ~100 KB payload & parallel `:sub:` burst ceilings. |
| `#1281` | Folded into `#1555`, closed | BackOff routing bug in `examples/gke-platform-agent/cluster/skills/gke-workload-troubleshooting/SKILL.md`. Cleared `v3.3` milestone, added details to `#1555`, closed as `not planned`. |
| `#1564` | Folded into `#1555`, closed | `examples/gke-parallel-triage` doc/code drift (MCP inheritance, budget defaults, `--no-repl`). Cleared `v3.3` milestone, added details to `#1555` (note: `#1565` solves `--no-repl` properly), closed as `not planned`. |

### 2. In-flight fix PRs (1 merged, 2 awaiting review fixes)

| # | PR | Live state (`2026-11-28`) | Next step |
|---|---|---|---|
| `#1598` | `#1601` | **MERGED** (`5a87725b`) | Done — `#1598` closed and credited to `v3.3`. |
| `#1597` | `#1599` | `CHANGES_REQUESTED` | Kept open in `v3.3`. Address blocking regression & edge-case review comments before merging (bash process-group kill on cancel). |
| `#1600` | `#1615` | `CHANGES_REQUESTED` | Kept open in `v3.3`. Underlying bug is fixed on `main` by `#1614` (`core-models v0.16.0` / `genai v1.79.1`); address review comments on regression-test PR `#1615` before merging. |

### 3. Scope-refresh notes posted (no closure)

- **`#885`:** Posted triage note: Defect 2 (one-shot transcript missing answer) shipped in `#1553` / PR `#1578`; remaining scope is Defect 1 only (`.agents/sessions/` dual-writer schema reconciliation).
- **`#1116`:** Posted triage note: T0–T3 ladder shipped (`docs/archive/self-development-design.md`); remaining scope is the historical-replay corpus (`docs/selfdev-historical-replay-design.md`).
- **`#555`:** Posted triage note: `google/adk-go#479` closed 2026-08-12; keeping `blocked: upstream` in `Backlog` for deferred `gen_ai` histogram semantics.
- **`#1321`:** Moved to `Backlog` (`blocked: upstream` on `core-tui#378`, still open); cheap W2 README clarification can land independently anytime.

## Milestone structure (applied)

Keep **release milestones small and time-bounded** so minor releases actually ship. Move cohesive multi-PR initiatives and ongoing maintenance into **non-release track milestones** so they stay visible and organized without bloating or blocking a release cut.

| Milestone | ID | Kind | Open | Purpose |
|---|---|---|---:|---|
| **`v3.3`** | `#17` | Release | 22 | Autonomy correctness, active shipmind/consumer unblockers, v3.2 live UAT, config ergonomics (+ `#1597`/`#1600` awaiting PR fixes; 1 closed `#1598`) |
| **`v3.4`** | `#18` | Release | 7 | Platform: external state failover, first-party K8s install, workload identity |
| **`Track: Transcript & Retention`** | `#20` | Non-release | 6 | End-to-end transcript export, CLI sessions, retention sweep (ships in `v3.3` or `v3.4` once design refreshes) |
| **`Track: Subagent Roster & Coordination`** | `#21` | Non-release | 11 | Builtin roster (`#1559`) and fan-out/steering (`#1560`) across P1–P4 (P1 bug `#1563` ships with `v3.3`) |
| **`Track: Repo, CI & Recipe Hygiene`** | `#22` | Non-release | 9 | CI gate integrity, `changelog.d/` fragments, surveyor baseline, dev scripts, rolling pins, K8s/GKE recipes |
| **`Backlog`** | `#19` | Parking lot | 26 | Valid work with no active consumer yet, plus `blocked: upstream` items |

### `v3.3` — Autonomy Correctness, Shipmind Unblockers & v3.2 Verification (22 open, 1 closed)

- **In-flight PRs awaiting review fixes (2 open; 1 closed):**
  - `#1597` (PR `#1599`, `CHANGES_REQUESTED`), `#1600` (PR `#1615`, `CHANGES_REQUESTED`). Closed: `#1598` (PR `#1601`, `5a87725b`).
- **P0 wiring bug (1):**
  - `#1593` — Wire durable write gate (`pkg/approval`) and recorded-effect outbox (`internal/effects`) into `pkg/compose` / `cmd/core-agent` and subagent runners, with a binary-level integration test so it cannot regress silently.
- **Autonomy & cost correctness — A1-soak family + pricing (9):**
  - `#1203` — Subagent turns still overwrite parent `Tracker.Last()`.
  - `#1298` — Subagents get no compaction; single-turn context bounded only by window.
  - `#1300` — Watchdog `record_plan` revise loop never cuts.
  - `#713` — No-progress / near-duplicate-args limit (gap 2 only; per-subagent budget shipped in `#850`).
  - `#1234` — Summarizer empty text (~1 in 4 on `gemini-3.7-flash`) + mechanical fallback for short sessions.
  - `#1275` — Per-day / process-wide cost cap (cheap over `#1359` spend ledger).
  - `#1304` — Soft budget wrap-up notice / `FinalReport` on async spawn.
  - `#1053` — Per-class guidance on terminal async subagent alerts.
  - `#1548` — Price each call on served `ModelVersion`, consistent between live and rebuild.
- **Active consumer / shipmind unblockers & v3.2 live verification (8):**
  - `#1613` — Attach MCP elicitation relay (`elicitation/create`) with fast-decline when unwatched (unblocks `shipmind#144`, `switchboard#207`, `mast-web#153`).
  - `#1590` — Live Gemini Platform `ReasoningEngine` UAT + Starlight memory docs + archive `docs/memory-service-design.md` (absorbed `#1591`).
  - `#865` — Auto-generate enforced constraints preamble from startup summary (`priority: high`).
  - `#866` — Caller-supplied correlation token on inbox inject (`priority: high`).
  - `#939` — `StatusInfo` `time.Time` fields: `omitempty` → `omitzero` (protocol minor bump).
  - `#943` — `turn-complete` `prompt_id` matches drained inject batch.
  - `#860` — Preserve transport identity alongside proxy-asserted sender label.
  - `#868` — Drop inbox dedup branches at N=1.
- **Config ergonomics (2):**
  - `#958` — `core-agent config validate` CLI subcommand (`priority: high`).
  - `#959` — Generated JSON Schema for `.agents/config.json` + CI drift gate.

### `Track: Transcript & Retention` (6)

All six issues depend on refreshing `docs/transcript-archival-design.md` for `eventlog.Transcript`, Agent Engine Sessions, and `--resume` first:
- `#887` (tracker), `#881` (attach transcript export), `#882` (CLI sessions ls/export), `#883` (eventlog retention sweep, `priority: high`), `#884` (replay truncation frame), `#885` (dual-schema reconciliation, Defect 1 only).

### `Track: Subagent Roster & Coordination` (11)

Keeps both merged designs (`docs/subagent-roster-design.md`, `docs/subagent-coordination-design.md`) and their phased children together instead of splitting them across `v3.3`, `Backlog`, and unmilestoned epics:
- **Roster (`#1559`):** `#1561` (P1: builtin `explore`/`plan`/`general` + `extends:`), `#1562` (P2: measure `builtin:explore` on T1 replay rig).
- **Coordination (`#1560`):** `#1563` (P1 bug: waiting `spawn_agent` holds mutation lock — **pull into Wave 1 alongside `v3.3`**), `#1220` (configurable concurrency cap), `#867` (invocation mode on spec; rename key since `mode` is taken by `#1401`), `#1565` (P2: `spawn_agents` batch fan-out with join), `#1566` (P3: steering `send_message`/`list_agents`), `#1567` (P4: A2A budget caps), `#1305` (`--record-to` into child models).

### `Track: Repo, CI & Recipe Hygiene` (9)

Continuous engineering hygiene that should not inflate or block a minor release:
- **Gate integrity, release workflow & governance:** `#1271` (`ci-docs.yml` no-op check leak — **fix in Wave 0**), `#1619` (`changelog.d/` per-PR fragments to eliminate `CHANGELOG.md` rebase conflicts — **high leverage early win**), `#1595` (surveyor baseline: CODEOWNERS, CodeQL, secret scanning, rulesets), `#1554` (run `dev/smoke` in CI).
- **Dev scripts, pins & model UAT:** `#1160` + `#1276` (go-format worktree walk + `repo_root()` relative path — bundle in one PR), `#1424` (rolling `ax-pin-check` bot report; consider auto-close in workflow), `#936` (next Gemini frontier default UAT).
- **Recipes:** `#1555` (refine, update and prune K8s/GKE recipes; absorbed `#1281` and `#1564`).

### `v3.4` — Platform: External State, K8s Install & Workload Identity (7)

Unchanged scope from 2026-11-16:
- `#1192` — External-state failover tracker (P1 control/index, P2 residency lease, P4 K8s Lease, P5 Redis, P7 UAT).
- `#1313` — Purser phase 2 (mTLS/OIDC on attach; `switchboard#155` and `switchboard#159` are still open and waiting).
- `#590` — Per-caller MCP credential resolution (including `vcs_*` credentials).
- `#965`, `#957`, `#955`, `#951` — First-party K8s kustomize base, deployment posture in `DESIGN.md`, and outer-layer sandbox hardening page.

*(Pull `#1313` and `#590` forward into `v3.3` only if `shipmind`/`switchboard` blocks on them before `v3.3.0` cuts.)*

### `Backlog` (26)

Valid items with no active consumer or blocked upstream:
- **Upstream-blocked (`blocked: upstream`):** `#555` (already in `Backlog`; ADK `gen_ai` histogram semantics), `#1178` (moved from `v3.3`; `core-tui#347` still open), `#1321` (moved from `v3.3`; `core-tui#378` still open).
- **Moved out of `v3.3` (no active consumer blocking `v3.3`):** `#1116` (self-dev historical-replay corpus; pick up after `v3.3` Wave 1), `#1132` (headless operator-event emitter).
- **Agent & subagents:** `#521`, `#709`, `#934`, `#950`, `#952`, `#1034`, `#1253`, `#1306`.
- **Attach & streaming:** `#330`, `#995`, `#1308`, `#1309`, `#1310`, `#1311`.
- **Replay, observability, dev, install, security:** `#949`, `#554`, `#1097`, `#1265`, `#960`, `#961`, `#1219`.

## Phased execution plan

Work through the backlog in **four explicit waves**. Do not start Wave N+1 work until Wave N's exit criteria are met (except parallel hygiene PRs in `Track: Repo, CI & Recipe Hygiene`).

### Wave 0 — Unblock in-flight PRs, close gate leaks & wire the durable write gate (Days 1–2)

1. ~~Apply this assessment on GitHub~~ (**done 2026-11-28**).
2. ~~Merge `#1601` (`#1598`)~~ (**merged at `5a87725b`**). Address review feedback on `#1599` (`#1597`) and `#1615` (`#1600`) before merging, plus land `#1596` (lookout pin bump) once ready.
3. Fix `#1271` (`ci-docs.yml` no-op check leak on mixed PRs), land `#1619` (`changelog.d/` fragments so Wave 1 parallel worktrees stop conflicting on `CHANGELOG.md`), and bundle `#1160` + `#1276` in one dev-script PR.
4. Land `#1593` (wire `pkg/approval` + `internal/effects` into `pkg/compose`/`cmd/core-agent` and subagent runners, with a binary-level refusal test).

**Exit gate:** `#1599`/`#1615` review items resolved, CI gate integrity restored, `changelog.d/` in place (or rebase pain controlled), durable write gate actually wired and tested in `cmd/core-agent`.

### Wave 1 — Autonomy & cost correctness (`v3.3` core, Days 3–8)

Parallelizable across isolated worktrees:
- **Subagent safety & accounting:** `#1563` (waiting `spawn_agent` mutation lock — P1 bug from Subagent track), `#1203` (`Tracker.Last()`), `#1298` (subagent compaction), `#1304` (soft wrap-up / `FinalReport`), `#1053` (terminal alert guidance).
- **Loop & spend guardrails:** `#1300` (watchdog `record_plan` revise loop), `#713` (no-progress detector), `#1234` (summarizer empty text + fallback), `#1275` (per-day cost cap), `#1548` (price on served `ModelVersion`).

**Exit gate:** Every A1-soak autonomy defect is closed with a pre-fix-verified regression test.

### Wave 2 — Active consumers, v3.2 verification & `v3.3.0` cut (Days 9–14)

- **Shipmind / switchboard unblockers:** `#1613` (attach MCP elicitation relay), `#865` (constraints preamble), `#866` (correlation token), `#939` (`omitzero`), `#943` (`prompt_id`), `#860`, `#868`.
- **v3.2 live verification & docs:** `#1590` (run live Gemini Platform ReasoningEngine UAT for Agent Engine Sessions + Memory Bank, publish Starlight memory docs, archive `docs/memory-service-design.md`).
- **Config ergonomics:** `#958` (`config validate`), `#959` (JSON Schema + drift gate).
- **Cut `v3.3.0-rc.1` → `v3.3.0` GA**, then immediately close the `v3.3` milestone and bump `internal/version.Version` to `v3.4.0-dev`.

**Exit gate:** `v3.3.0` GA tagged, `v3.3` milestone closed, `shipmind#144` / `switchboard#207` / `mast-web#153` unblocked.

### Wave 3 — Parallel tracks & `v3.4` platform (Post-`v3.3.0`)

Pick two concurrent tracks based on immediate consumer pull:
1. **`Track: Transcript & Retention`:** Refresh `docs/transcript-archival-design.md` (`#887`), then land `#883` (retention sweep — highest operational urgency), `#881`, `#882`, `#884`, `#885`.
2. **`Track: Subagent Roster & Coordination`:** Land P1 (`#1561`, `#1220`, `#867`), run T1 measurement (`#1562`), then P2–P4 (`#1565`, `#1566`, `#1567`, `#1305`).
3. **`v3.4` Platform:** Start with `#1313` (purser phase 2, unblocking `switchboard#155`/`#159`) and `#590` (per-caller MCP creds), then `#1192` external-state phases (P1/P2/P4/P5) and `#957`/`#965` K8s kustomize base.
4. **Hygiene (background):** `#1595` (surveyor baseline), `#1554` (`dev/smoke` in CI), `#1555` (GKE/K8s recipe refine/prune), `#936` (Gemini frontier default UAT).
