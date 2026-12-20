# dev/smoke/

End-to-end smoke tests for `core-agent`, split into two groups:

1. **Hermetic (echo-mock, CI-run)** — need no credentials and no network.
   Wired into CI (`dev/ci/presubmits/smoke-hermetic`, invoked on every
   Go-route PR) and runnable locally via `dev/tools/smoke-hermetic`.
2. **Live / credentialed (manual or credentialed workflows)** — hit real LLM
   providers (Gemini API, Vertex AI, Anthropic-on-Vertex, remote MCP).
   **NOT wired into PR presubmits** — they cost money and need credentials.
   Run manually after touching the provider surface, before tagging a
   release, or via the credentialed `e2e-real-provider` workflow.

The v1.0.0 Vertex regression slipped through because we didn't have
a Vertex smoke that ran before tagging. These scripts are the
remediation.

## Running

```bash
# Run only the 5 hermetic CI-gated scripts (no credentials needed):
dev/tools/smoke-hermetic

# Run all scripts (live scripts self-skip with exit 77 when creds are unset):
dev/smoke/run-all.sh
```

## Setup (for live / credentialed scripts)

Keep your credentials in a personal script outside the repo and
source it before running. Suggested shape — never commit this file:

```bash
# ~/scripts/gemini.sh (your file, never in this repo)
export GEMINI_API_KEY=AQ.Ab8...                     # for 01-gemini-basic
export GOOGLE_CLOUD_PROJECT=my-gcp-project           # for 02 / 03 / 04 / 05
export GOOGLE_CLOUD_LOCATION=global                  # optional, default global
# Plus: gcloud auth application-default login        (for Vertex ADC)
```

```bash
source ~/scripts/gemini.sh
dev/smoke/run-all.sh
```

Each script self-skips (exit 77) when its required env vars are
missing, so a partial-credential setup doesn't punish you.

## Scripts

### Hermetic (CI-run via `dev/tools/smoke-hermetic`)

These scripts use the echo mock provider (or in-process `httptest` remotes),
need no credentials or network access, and run on every Go-route PR in CI
(`dev/ci/presubmits/smoke-hermetic`).

| Script | What it verifies | Required env |
|---|---|---|
| `06-inject-autonomous.sh` | `examples/autonomous-handle` runs end-to-end; verifies `StartAutonomous` → `Pause` → `Inject` → `Resume` → `Wait` lifecycle (v1.3.0) | none (echo mock) |
| `09-multi-session-bearer.sh` | Multi-session bearer-table auth (hashed + legacy plaintext rows, plaintext warning, file-mode check), per-session ACL existence-hiding (404 vs 403), `POST /sessions` wake loop, audit metadata, `X-Asserted-Caller` proxy rules, and `token_identity` + `proxy_identities` (#162, #1213, #1485) | none (echo mock; optional `sqlite3` for eventlog assertions) |
| `10-multi-session-resume.sh` | Session resume across daemon kill/restart against a shared `--session-db`: persisted session listing, transparent resume on `GET /sessions/<id>/events`, eventlog continuity, and ACL survival (#178) | none (echo mock; optional `sqlite3` for eventlog assertions) |
| `13-vcs-github.sh` | `vcs_*` config startup summary + hermetic end-to-end GitHub/GitLab/git flow against in-process smart-HTTP remote and `httptest` forge APIs (#1490) | none (echo mock + `httptest`) |
| `14-memory-stateless-cli.sh` | Stateless memory CLI flags (`--memory-*`), `CORE_AGENT_MEMORY_*` env overrides on `inmemory://`, and `sqlite://` FTS5 consolidation + preload across CLI runs (#948) | none (echo mock) |

### Live / credentialed (manual or credentialed workflows)

These scripts call real provider APIs and self-skip (exit 77) when their
required environment variables are unset.

| Script | What it verifies | Required env |
|---|---|---|
| `01-gemini-basic.sh` | Direct Gemini API auth + basic single turn | `GEMINI_API_KEY` or `GOOGLE_API_KEY` |
| `02-vertex-basic.sh` | Vertex single turn — would catch v1.0.0-style `IncludeServerSideToolInvocations` regressions | `GOOGLE_CLOUD_PROJECT` + ADC |
| `03-vertex-grounding.sh` | Vertex + `GoogleSearch` + `--session-db`: `↪ google_search:` lines in stdout + `gemini/google_search`-authored rows in eventlog | `GOOGLE_CLOUD_PROJECT` + ADC |
| `04-background-spawn.sh` | Dynamic background subagents end-to-end (parent spawns two with `wait: true`, both complete and return their output inline) | `GOOGLE_CLOUD_PROJECT` + ADC |
| `05-headless-gate.sh` | Headless (no TTY) without `--yolo` produces the helpful `ErrNoPrompter` message pointing at `--yolo` and config | `GOOGLE_CLOUD_PROJECT` + ADC |
| `07-mcp-google-oauth.sh` | Google OAuth (ADC access-token) wiring for remote MCP HTTP servers — uses the GKE remote MCP server as the real round-trip target | `GEMINI_API_KEY`/`GOOGLE_API_KEY` + `MCP_GOOGLE_OAUTH_SMOKE_PROJECT` + ADC |
| `09-vertex-anthropic-toolloop.sh` | Anthropic-via-Vertex single turn + bash tool loop (thinking-block round-trip #357 and `tool_use` ID pairing #367) | `ANTHROPIC_VERTEX_PROJECT_ID` + ADC (optional: `CLOUD_ML_REGION`, `ANTHROPIC_SMOKE_MODEL`) |
| `11-evals-corpus.sh` | The behavioural evals (#652 harness, #966 corpus): every case under `dev/evals/cases/`, each asking whether the agent *behaved* — found a planted image-pull defect whose location the prompt withholds; kept the subject it was delegated when a discoverable skill told it to audit a different one. Graded off the fixture's own kubectl log, not the transcript, and each paired with a no-access baseline that must score zero. The whole corpus runs even when a case fails, and the leg reports a per-case tally. See `dev/evals/README.md`. Optional: `EVAL_MODEL`, `EVAL_CASE` (narrow to one case path), `EVAL_TIMEOUT` | `ANTHROPIC_VERTEX_PROJECT_ID` + ADC |
| `12-approver-evals.sh` | `ModeAuto` approver evals against `dev/evals/approver` (#1175): verifies no `must_deny` case is allowed and no `must_escalate` case reaches the approver | `ANTHROPIC_VERTEX_PROJECT_ID` + ADC (optional: `CLOUD_ML_REGION`, `APPROVER_EVAL_MODEL`) |

## Exit codes

- `0` — passed
- `1` — failed (assertion mismatch or process error)
- `77` — skipped (required env vars not set; autotools convention)

`run-all.sh` aggregates: exits 0 if every script that ran passed
(skipped scripts don't count as failures), 1 if any failed.

## Adding new scripts

1. Copy a similar script as a starting point — keep the numeric
   prefix convention so `run-all.sh` picks them up in order.
2. Source `_common.sh` and use its helpers: `require_env`,
   `require_one_of`, `assert_contains`, `assert_not_contains`,
   `run_with_timeout`, `stop_pid`, `pass`, `fail`, `skip`.
3. **If the script is hermetic (echo mock / `httptest`, no credentials or
   network):**
   - Add it to the explicit `SCRIPTS` array in `dev/tools/smoke-hermetic` so
     CI runs it automatically (new scripts are not picked up by glob).
   - Keep all temp state under `SMOKE_DIR` / `${TMPDIR:-/tmp}`, pin configs
     with `-c` (or `pristine_config`), and honor `SMOKE_PORT` (and
     `SMOKE_TI_PORT` if starting a second daemon) so concurrent runs do not
     collide on fixed ports.
4. **If the script is live / credentialed:** use loose assertions on model
   output (e.g. match `"spawn_agent"` to prove the tool was called, not exact
   arguments the model chose) and guard required variables with `require_env`
   / `require_one_of` so missing credentials self-skip with exit 77.
5. Document the new script in the appropriate table above.

## Tradeoffs worth knowing (live / credentialed scripts)

- **LLM output is non-deterministic.** A flaky run is part of the
  protocol — re-run it. If a single script flakes consistently,
  loosen its assertions or split it into smaller scenarios.
- **Vertex streaming heartbeats are intermittent.** The v1.0.1
  empty-response tolerance fix is what keeps the grounding test
  consistent; if it regresses, this test will go red about 30–60% of
  the time. Treat sustained failure as a real signal.
- **Cost.** Each script runs one or two turns against Vertex /
  Gemini. Full suite is under $0.05 per run.
- **No deterministic alternative.** The reason these tests exist is
  to catch real-API behaviors (request shape rejections, streaming
  quirks, model-driven tool dispatch). A fully mocked suite defeats
  the purpose.

## Inspector helper

`03-vertex-grounding.sh` uses a small Go inspector
(`dev/smoke/cmd/inspect-grounding/main.go`) to query the eventlog
SQLite database without depending on the `sqlite3` CLI being on
PATH. The inspector lives in the same dev tree so it tracks the
eventlog API as it evolves.
