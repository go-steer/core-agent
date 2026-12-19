---
title: Examples
description: Working code — every recipe and library quickstart under examples/ in the repo, with a one-line "use when" summary.
---

Every example in this list lives under [`examples/`](https://github.com/go-steer/core-agent/tree/main/examples) in the repo. Two shapes:

- **Config-only recipes** — a self-contained `.agents/` directory. Drop in, run `core-agent`, done. No Go code, no custom binary.
- **Library examples** — a single `main.go` you `go run`. Shows how to wire core-agent into your own Go program.

Pick by what you're building.

---

## Config-only recipes

Run with the bundled binary; no Go code on your side.

> Looking for full production GKE operational recipes (triage, chat, watchboard, `k8s-lookout` pin management, and Terraform WIF/RBAC modules)? Those now live in [go-steer/shipmind](https://github.com/go-steer/shipmind).

### [`plan-first`](https://github.com/go-steer/core-agent/tree/main/examples/plan-first)

Substrate-enforced plan-before-action. The agent must call `record_plan` before any `write_file`/`bash`/etc. tool call succeeds — read tools stay open during research. Ships four `config.json` variants: `ask` / `acceptEdits` / `yolo` × `plan_mode: "required"` so you pick the post-plan friction level, plus a `plan_mode: "advisory"` one that records the plan artifact without arming the gate (for unattended runs with nobody to approve). Use when you want the safety of a written plan before the agent touches anything.

**Highlights:** gate-level enforcement (not just AGENTS.md convention) · advisory mode for audit-without-blocking · plan artifacts on disk under `.agents/plans/` · `/replan` slash to revoke + redraft · composes with every existing mode

### [`kode-gopher`](https://github.com/go-steer/core-agent/tree/main/examples/kode-gopher)

Pairs `core-agent` with [`gke-demos/kode-gopher`](https://github.com/gke-demos/kode-gopher) for **Code Mode over MCP** ([#1391](https://github.com/go-steer/core-agent/issues/1391)). Mounts `kode-gopher serve` over `stdio` for local use (with the Streamable HTTP `/mcp` stanza documented for in-cluster deployments), pre-allows the read-only `lookup_package_docs` and `gcp_auth_status` tools via `tools` + `permissions.allow` while keeping `execute_go_code` gated in `ask` mode, and attaches the `func run(ctx context.Context) (any, error)` snippet contract via `tool_notes`. See the [kode-gopher reference page](/reference/kode-gopher/).

**Highlights:** Code Mode over MCP (`stdio` + Streamable HTTP `/mcp`) · per-server `tools` allowlist + `mcp:<tool>*` policy allow · `execute_go_code` gated in `ask` mode · `tool_notes` snippet contract (`phase=build` diagnostics)

### [`gke-deploy`](https://github.com/go-steer/core-agent/tree/main/examples/gke-deploy)

Deploy `core-agent` as a long-lived pod in a GKE cluster, reachable by operators over an **internal** HTTP LoadBalancer. Uses **Workload Identity Federation for GKE direct binding** (no Google Service Account in the middle — IAM roles bind directly to the KSA's `principal://...` identifier) for credential-free Vertex AI inference + GKE read-only MCP access. Publishes an A2A AgentCard at `/.well-known/agent-card.json` for [Google Cloud Agent Registry](https://docs.cloud.google.com/agent-registry/register-agents) discovery, and opts into [GKE Managed Workload Identity](https://docs.cloud.google.com/iam/docs/create-managed-workload-identities-gke) for auto-rotated SPIFFE certs (mTLS-ready; on-ramp to Google Cloud Agent Identity when GA). No Dockerfile in the recipe — uses the published `ghcr.io/go-steer/core-agent:2.9.0` image. Use when you want a managed-runtime deployment of core-agent for a platform team or a long-running fleet auditor.

**Highlights:** WIF-for-GKE direct binding (no GSA / no key files) · internal LoadBalancer (VPC-only) · Agent Registry registration + A2A AgentCard discovery · GKE Managed Workload Identity (SPIFFE certs) · GKE read-only MCP wired · agentic small-model cost routing (Pro orchestrator + Flash tool subagents) · 10Gi PVC for session DB + plans · variant configs for Anthropic-on-Vertex + plan-first + slim image · operator attach via Cloud Workstations / IAP / VPN

---

## Library quickstarts

Embedding core-agent in your own Go binary. Each is one `main.go` you `go run`.

### [`basic`](https://github.com/go-steer/core-agent/tree/main/examples/basic)

Minimal multi-turn agent — `agent.New` + a single `Run` loop. Gemini by default; `GOOGLE_API_KEY` required. Start here if you want the simplest "how do I drive the agent" answer.

### [`with-tools`](https://github.com/go-steer/core-agent/tree/main/examples/with-tools)

One custom tool plus MCP servers from `.agents/mcp.json` and skills from `.agents/skills/`. Shows how operator-defined and library-defined tools coexist.

### [`with-subagent`](https://github.com/go-steer/core-agent/tree/main/examples/with-subagent)

Parent + subagent end-to-end with no LLM credentials — two scripted-mock providers drive both sides deterministically. The shape to copy when you want a fan-out structure in your own binary.

### [`streaming`](https://github.com/go-steer/core-agent/tree/main/examples/streaming)

The standard built-in tools (`read_file`, `list_dir`, `bash`, …) wired into an interactive chat. Closest to "what the CLI does, but you own the binary."

### [`bouncer-preflight`](https://github.com/go-steer/core-agent/tree/main/examples/bouncer-preflight)

Ports the generator + checker pair of [gke-demos/bouncer](https://github.com/gke-demos/bouncer) — a Python `google-adk` system that derives verified single-slice TPU preflight smoke tests from completed GKE production workloads — onto core-agent as a **library**, with the upstream prompts copied verbatim. Shows the four things a config recipe can't express: a **jail** for model-authored shell (`bwrap` + `sudo -u agent-runner` registered as the *only* shell, with the built-in `bash` never wired in), **structured output inverted into a tool** (`output_schema=CheckerResult` becomes `report_verdict(success, details)`, fail-closed when never called), an **agent calling an agent synchronously** for a typed result (replacing `subprocess.Popen(["adk","run","checker"])` + a `"success: True"` stdout grep), and a **model decorator** (the upstream `BaseApiClient.async_request` retry monkeypatch becomes an `adkmodel.LLM` wrapper). Hermetic end-to-end: two scripted transcripts plus a fake `kubectl`, no credentials. Use as the reference for porting a foreign Python agent framework onto the Go substrate, or for any agent that must contain the shell it hands the model.

**Highlights:** verbatim upstream prompts (a test fails if one names a tool the port doesn't register) · bwrap jail asserted flag-by-flag · structured-output-as-tool with fail-closed default · in-process typed hand-off between two agents · `pkg/`-only imports · `autonomous.Run` turn/wallclock/cost budgets · one event log across both agents

---

## Autonomous (headless) patterns

Long-running agents driven by a goal rather than turn-by-turn operator prompts. All use `autonomous.Run`.

### [`autonomous`](https://github.com/go-steer/core-agent/tree/main/examples/autonomous)

End-to-end `autonomous.Run` against the mock "scripted" provider. No LLM credentials needed. Shows the full Goal → cost-bounded loop → terminal-report shape.

### [`autonomous-handle`](https://github.com/go-steer/core-agent/tree/main/examples/autonomous-handle)

Same as above plus the `autonomous.Handle` API — `Pause` / `Resume` / `Inject` / `Stop` an in-flight run from another goroutine. Pattern for "long task + operator can steer mid-run."

### [`autonomous-resume`](https://github.com/go-steer/core-agent/tree/main/examples/autonomous-resume)

Drive a run, hit a tight `max_turns` budget (simulated crash), then continue from the eventlog. Shows the crash-resume contract.

### [`background-monitor`](https://github.com/go-steer/core-agent/tree/main/examples/background-monitor)

Wire `BackgroundAgentManager` and demonstrate in-process spawn end-to-end with no LLM credentials. Use as the template for "parent agent + background subagent workers."

### [`parallel-spawn`](https://github.com/go-steer/core-agent/tree/main/examples/parallel-spawn)

One assistant turn fans out three independent background subagents via the `spawn_agent` tool family; their reports drain back into the parent's next turn automatically. The Claude-Code-style parallel dispatch pattern, hermetic on the scripted mock.

### [`embed/slim`](https://github.com/go-steer/core-agent/tree/main/examples/embed/slim)

The reference **slim embed**: core-agent's governance slice (`pkg/agent`, `pkg/models.Adapt` over a `core-models` `llm.LLM`, `pkg/permissions` in `ModeAllow`, `pkg/tools.GateToolset`, `pkg/usage`) in a host binary with none of the TUI, MCP SDK, Prometheus, OTel SDK/exporters, SQLite drivers or daemon composition packages in the import graph. CI's `verify-slim-deps` gate checks that graph against a denylist on every PR, so the slice stays embeddable; the example asserts on gate denial, gated tool execution and two-turn token/cost accounting. Hermetic — scripted model, no credentials. Start here if you are adding an agent to an existing service and want to know what you are pulling in.

### [`embed/recipe`](https://github.com/go-steer/core-agent/tree/main/examples/embed/recipe)

The **one-call recipe embed** (`agent.RunRecipe` / `agent.RunOneShot` / `agent.RunWorkload`): loads a recipe directory (`AGENTS.md`, `.agents/config.json`, `.agents/subagents/*.md`), gates caller-supplied `adktool.Tool` values through `permissions.Gate`, executes a Markdown-authored `single_turn` subagent with `output_schema`, and returns `OneShotResult` (`Text`, parsed `Output`, and rolled-up `Usage`) in a single call. Also checked by `verify-slim-deps` so the one-call entry point stays inside the slim dependency boundary. Hermetic — scripted model, no credentials.

### [`scheduled-monitor`](https://github.com/go-steer/core-agent/tree/main/examples/scheduled-monitor)

The supervision-tree topology from [`docs/scheduled-monitoring-design.md`](https://github.com/go-steer/core-agent/blob/main/docs/scheduled-monitoring-design.md) — periodic health sweeps with a scheduler + supervisor + worker layout. Pattern for cron-style monitoring agents.

---

## Serving & deployment

Running core-agent as a long-lived daemon — from the library or from the published binary.

### [`attach-daemon`](https://github.com/go-steer/core-agent/tree/main/examples/attach-daemon)

The canonical library embedding of a headless daemon: `agent.New` → `attachadapter.New` → session registry → `attach.NewServer` → `runner.WakeLoop`. Self-demonstrates over real HTTP (list, status, inject, SSE tail with the `capabilities` boot frame). Hermetic — echo model, loopback listener, no credentials.

### [`compose-multi-session`](https://github.com/go-steer/core-agent/tree/main/examples/compose-multi-session)

A multi-session daemon built from `pkg/compose` instead of re-implementing the binary's wiring: bearer-table auth (`BuildMultiSessionAuthn`), per-caller session factory + resumer, and `ConfigGrantStore` persisting "allow always" grants to `.agents/config.json`. Demonstrates per-identity session isolation (bob can't see alice's session) over real HTTP. Hermetic.

### [`multi-session-bearer`](https://github.com/go-steer/core-agent/tree/main/examples/multi-session-bearer)

Config-only counterpart: the published binary serving two bearer-token users from a static table, with per-caller instruction overlays. Pairs with the [multi-session concepts page](/concepts/multi-session/).

### [`cloud-run-deploy`](https://github.com/go-steer/core-agent/tree/main/examples/cloud-run-deploy)

core-agent as a long-lived Cloud Run service: IAM-gated HTTPS, Vertex runtime service account, Dockerfile + prebuilt-image path.

> Looking for AX / Agent Substrate deployment or full GKE operational triage recipes? Those now live in [go-steer/shipmind](https://github.com/go-steer/shipmind) (using core-agent's `CORE_AGENT_GOOGLE_AUTH=injected` and `attach.allowed_hosts` runtime support).

## Testing & debugging

### [`replay`](https://github.com/go-steer/core-agent/tree/main/examples/replay)

Drive the agent loop offline by replaying a recorded JSONL transcript through the mock "scripted" provider. Useful for regression tests, reproducing bugs from production captures, and CI runs that don't need real LLM calls.

---

## Composing recipes

The config-only recipes are designed to layer. With the [v2 instruction loader](/reference/configuration/#multi-file-instructions-v23), you can drop a recipe's `AGENTS.md` into your existing project's `AGENTS.d/` and merge their `config.json` settings:

```bash
# Layer plan-first into an existing GKE-triage setup
mkdir -p <your-project>/.agents/AGENTS.d
cp examples/plan-first/.agents/AGENTS.md \
   <your-project>/.agents/AGENTS.d/00-plan-first.md

# Merge plan-first's permissions into the existing config.json
# (plan_mode: "required" + read-tool allowlist)
```

The recipe READMEs (`examples/<name>/README.md`) each cover their own composition + tuning notes — read those before forking.

---

## Don't see what you need?

- **Want help picking?** [Getting started](/run/getting-started/) walks the same decision tree end-to-end.
- **Building something new?** The patterns in [Agent design](/agent-design/) generalize across these examples — start there for prompt + tool-description guidance.
- **Idea for a recipe?** Open a [GitHub discussion](https://github.com/go-steer/core-agent/discussions). Recipes ship as PRs against `examples/`. CI discovers every recipe automatically and fails the build if the skill content names a tool or a CLI the recipe's own config can't produce — a `kubectl` runbook in a recipe that disables `bash` is a build break, not a runtime surprise. See [Contributing](https://github.com/go-steer/core-agent/blob/main/CONTRIBUTING.md#config-only-recipes).
